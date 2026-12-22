package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	startupTimeout = 15 * time.Second
	requestTimeout = 15 * time.Second
	shareLifetime  = 6 * time.Second
)

type publicShareFile struct {
	Name         string `json:"name"`
	RelativePath string `json:"relativePath"`
	Size         int64  `json:"size"`
	DownloadURL  string `json:"downloadURL"`
	PreviewURL   string `json:"previewURL"`
}

type publicShareMetadata struct {
	ShareID   string            `json:"shareId"`
	Name      string            `json:"name"`
	ItemCount int               `json:"itemCount"`
	Expired   bool              `json:"expired"`
	Files     []publicShareFile `json:"files"`
}

type uploadResponse struct {
	ShareID        string `json:"shareId"`
	ShortURL       string `json:"shortURL"`
	ShareExpiresAt string `json:"shareExpiresAt"`
	Files          []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	} `json:"files"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "share expiry smoke failed:", err)
		os.Exit(1)
	}
	fmt.Println("share expiry smoke passed: active page, preview, download, and post-expiry preview/download/ZIP rejection with Chinese expiry text verified")
}

func run() error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	tempRoot, err := os.MkdirTemp("", "lanparcel-share-expiry-smoke-")
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tempRoot)

	shareDir := filepath.Join(tempRoot, "share")
	if err := os.MkdirAll(shareDir, 0o755); err != nil {
		return fmt.Errorf("create share directory: %w", err)
	}
	fileName := "expiring-share.txt"
	fixturePath := filepath.Join(tempRoot, fileName)
	wantContents := []byte("LanParcel expiring share smoke test.\n")
	if err := os.WriteFile(fixturePath, wantContents, 0o644); err != nil {
		return fmt.Errorf("write fixture file: %w", err)
	}
	contents, err := os.ReadFile(fixturePath)
	if err != nil {
		return fmt.Errorf("read fixture file: %w", err)
	}

	binaryPath := filepath.Join(tempRoot, "lanparcel")
	build := exec.Command("go", "build", "-o", binaryPath, ".")
	build.Dir = repoRoot
	if output, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("build LanParcel: %w\n%s", err, strings.TrimSpace(string(output)))
	}

	baseURL, token, stopServer, err := startServer(binaryPath, shareDir)
	if err != nil {
		return err
	}
	defer stopServer()

	expiresAt := time.Now().UTC().Add(shareLifetime).Truncate(time.Second)
	client := &http.Client{Timeout: requestTimeout}
	upload, err := uploadShare(client, baseURL, token, fileName, contents, expiresAt)
	if err != nil {
		return err
	}
	if upload.ShareID == "" {
		return errors.New("upload response omitted shareId")
	}
	if len(upload.Files) != 1 || upload.Files[0].Name != fileName || upload.Files[0].Size != int64(len(contents)) {
		return fmt.Errorf("upload response file metadata does not match fixture: %+v", upload.Files)
	}
	parsedShortURL, err := url.Parse(upload.ShortURL)
	if err != nil || parsedShortURL.Path != "/s/"+upload.ShareID {
		return fmt.Errorf("upload response shortURL does not point to the share page: %q", upload.ShortURL)
	}
	serverExpiry, err := time.Parse(time.RFC3339, upload.ShareExpiresAt)
	if err != nil {
		return fmt.Errorf("parse upload response shareExpiresAt %q: %w", upload.ShareExpiresAt, err)
	}

	metadataURL := baseURL + "/api/public-share/" + url.PathEscape(upload.ShareID)
	metadata, err := fetchMetadata(client, metadataURL)
	if err != nil {
		return err
	}
	if err := verifyActiveShare(client, baseURL, upload.ShareID, metadata, fileName, contents); err != nil {
		return err
	}

	metadata, err = waitForExpiry(client, metadataURL, serverExpiry.Add(5*time.Second))
	if err != nil {
		return err
	}
	if metadata.Name != "" || metadata.ItemCount != 0 || len(metadata.Files) != 0 {
		return fmt.Errorf("expired metadata still exposes share contents: %+v", metadata)
	}
	previewURL := baseURL + "/api/public-share/" + url.PathEscape(upload.ShareID) + "/preview/0"
	downloadURL := baseURL + "/api/public-share/" + url.PathEscape(upload.ShareID) + "/download/0"
	if err := expectStatusBody(client, http.MethodGet, previewURL, http.StatusGone, "文件已到期"); err != nil {
		return fmt.Errorf("expired preview: %w", err)
	}
	if err := expectStatusBody(client, http.MethodGet, downloadURL, http.StatusGone, "文件已到期"); err != nil {
		return fmt.Errorf("expired download: %w", err)
	}
	zipURL := baseURL + "/api/public-share/" + url.PathEscape(upload.ShareID) + "/zip"
	if err := expectStatusBody(client, http.MethodGet, zipURL, http.StatusGone, "文件已到期"); err != nil {
		return fmt.Errorf("expired ZIP: %w", err)
	}
	return nil
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get working directory: %w", err)
	}
	for {
		if fileExists(filepath.Join(dir, "go.mod")) && fileExists(filepath.Join(dir, "main.go")) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("could not find repository root containing go.mod and main.go")
		}
		dir = parent
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func startServer(binaryPath, shareDir string) (string, string, func(), error) {
	cmd := exec.Command(binaryPath, "serve", "--dir", shareDir, "--port", "0")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", nil, fmt.Errorf("capture server output: %w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", "", nil, fmt.Errorf("start LanParcel: %w", err)
	}

	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	ready := make(chan string, 1)
	scanDone := make(chan error, 1)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			line := scanner.Text()
			if strings.HasPrefix(line, "访问地址：") {
				select {
				case ready <- strings.TrimSpace(strings.TrimPrefix(line, "访问地址：")):
				default:
				}
			}
		}
		scanDone <- scanner.Err()
	}()

	stop := func() {
		select {
		case <-done:
			return
		default:
		}
		_ = cmd.Process.Signal(os.Interrupt)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}

	timer := time.NewTimer(startupTimeout)
	defer timer.Stop()
	select {
	case address := <-ready:
		parsed, err := url.Parse(address)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			stop()
			return "", "", nil, fmt.Errorf("server output an invalid access URL %q (%v)", address, err)
		}
		token := parsed.Query().Get("token")
		if token == "" {
			stop()
			return "", "", nil, errors.New("server access URL omitted token")
		}
		return parsed.Scheme + "://" + parsed.Host, token, stop, nil
	case err := <-scanDone:
		stop()
		return "", "", nil, fmt.Errorf("server exited before startup (stderr: %s; output error: %v)", strings.TrimSpace(stderr.String()), err)
	case <-done:
		return "", "", nil, fmt.Errorf("server exited before startup (stderr: %s)", strings.TrimSpace(stderr.String()))
	case <-timer.C:
		stop()
		return "", "", nil, fmt.Errorf("server did not print an access URL within %s (stderr: %s)", startupTimeout, strings.TrimSpace(stderr.String()))
	}
}

func uploadShare(client *http.Client, baseURL, token, fileName string, contents []byte, expiresAt time.Time) (uploadResponse, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("shareExpiresIn", "custom"); err != nil {
		return uploadResponse{}, fmt.Errorf("write share expiration choice: %w", err)
	}
	if err := writer.WriteField("shareExpiresAt", expiresAt.Format(time.RFC3339)); err != nil {
		return uploadResponse{}, fmt.Errorf("write share expiration timestamp: %w", err)
	}
	part, err := writer.CreateFormFile("files", fileName)
	if err != nil {
		return uploadResponse{}, fmt.Errorf("create upload file part: %w", err)
	}
	if _, err := part.Write(contents); err != nil {
		return uploadResponse{}, fmt.Errorf("write upload file part: %w", err)
	}
	if err := writer.Close(); err != nil {
		return uploadResponse{}, fmt.Errorf("close upload multipart body: %w", err)
	}

	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/upload", bytes.NewReader(body.Bytes()))
	if err != nil {
		return uploadResponse{}, fmt.Errorf("create upload request: %w", err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("X-Lanparcel-Token", token)
	status, _, responseBody, err := doRequest(client, request, token)
	if err != nil {
		return uploadResponse{}, fmt.Errorf("upload expiring share: %w", err)
	}
	if status != http.StatusCreated {
		return uploadResponse{}, fmt.Errorf("upload expiring share returned HTTP %d: %s", status, strings.TrimSpace(string(responseBody)))
	}
	var response uploadResponse
	if err := json.Unmarshal(responseBody, &response); err != nil {
		return uploadResponse{}, fmt.Errorf("decode upload response: %w", err)
	}
	return response, nil
}

func fetchMetadata(client *http.Client, metadataURL string) (publicShareMetadata, error) {
	request, err := http.NewRequest(http.MethodGet, metadataURL, nil)
	if err != nil {
		return publicShareMetadata{}, fmt.Errorf("create share metadata request: %w", err)
	}
	status, _, body, err := doRequest(client, request, "")
	if err != nil {
		return publicShareMetadata{}, fmt.Errorf("read share metadata: %w", err)
	}
	if status != http.StatusOK {
		return publicShareMetadata{}, fmt.Errorf("share metadata returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	var metadata publicShareMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		return publicShareMetadata{}, fmt.Errorf("decode share metadata: %w", err)
	}
	return metadata, nil
}

func verifyActiveShare(client *http.Client, baseURL, shareID string, metadata publicShareMetadata, fileName string, contents []byte) error {
	if metadata.ShareID != shareID {
		return fmt.Errorf("active metadata shareId mismatch: %q != %q", metadata.ShareID, shareID)
	}
	if metadata.Expired {
		return errors.New("share expired before the active checks completed")
	}
	if metadata.Name != fileName || metadata.ItemCount != 1 || len(metadata.Files) != 1 {
		return fmt.Errorf("active metadata does not expose the uploaded file: %+v", metadata)
	}
	file := metadata.Files[0]
	wantPreviewURL := "/api/public-share/" + shareID + "/preview/0"
	wantDownloadURL := "/api/public-share/" + shareID + "/download/0"
	if file.Name != fileName || file.RelativePath != fileName || file.Size != int64(len(contents)) || file.PreviewURL != wantPreviewURL || file.DownloadURL != wantDownloadURL {
		return fmt.Errorf("active file metadata is incorrect: %+v", file)
	}

	pageRequest, err := http.NewRequest(http.MethodGet, baseURL+"/s/"+url.PathEscape(shareID), nil)
	if err != nil {
		return fmt.Errorf("create active share page request: %w", err)
	}
	status, _, pageBody, err := doRequest(client, pageRequest, "")
	if err != nil {
		return fmt.Errorf("read active share page: %w", err)
	}
	if status != http.StatusOK || !bytes.Contains(pageBody, []byte("/share.js")) {
		return fmt.Errorf("active share page returned HTTP %d or an incomplete HTML shell", status)
	}

	previewURL := baseURL + file.PreviewURL
	previewRequest, err := http.NewRequest(http.MethodGet, previewURL, nil)
	if err != nil {
		return fmt.Errorf("create active preview request: %w", err)
	}
	status, headers, previewBody, err := doRequest(client, previewRequest, "")
	if err != nil {
		return fmt.Errorf("read active preview: %w", err)
	}
	if status != http.StatusOK || headers.Get("Content-Type") != "text/plain; charset=utf-8" || !bytes.Equal(previewBody, contents) {
		return fmt.Errorf("active preview returned HTTP %d, Content-Type %q, or unexpected contents", status, headers.Get("Content-Type"))
	}

	downloadURL := baseURL + file.DownloadURL
	downloadRequest, err := http.NewRequest(http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("create active download request: %w", err)
	}
	status, _, downloadBody, err := doRequest(client, downloadRequest, "")
	if err != nil {
		return fmt.Errorf("download active share: %w", err)
	}
	if status != http.StatusOK || !bytes.Equal(downloadBody, contents) {
		return fmt.Errorf("active download returned HTTP %d or unexpected contents", status)
	}
	return nil
}

func waitForExpiry(client *http.Client, metadataURL string, deadline time.Time) (publicShareMetadata, error) {
	for {
		metadata, err := fetchMetadata(client, metadataURL)
		if err != nil {
			return publicShareMetadata{}, err
		}
		if metadata.Expired {
			return metadata, nil
		}
		if !time.Now().Before(deadline) {
			return publicShareMetadata{}, fmt.Errorf("share did not expire by %s", deadline.Format(time.RFC3339))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func expectStatus(client *http.Client, method, requestURL string, expected int) error {
	request, err := http.NewRequest(method, requestURL, nil)
	if err != nil {
		return err
	}
	status, _, body, err := doRequest(client, request, "")
	if err != nil {
		return err
	}
	if status != expected {
		return fmt.Errorf("returned HTTP %d, want %d: %s", status, expected, strings.TrimSpace(string(body)))
	}
	return nil
}

func expectStatusBody(client *http.Client, method, requestURL string, expected int, expectedText string) error {
	request, err := http.NewRequest(method, requestURL, nil)
	if err != nil {
		return err
	}
	status, _, body, err := doRequest(client, request, "")
	if err != nil {
		return err
	}
	if status != expected {
		return fmt.Errorf("returned HTTP %d, want %d: %s", status, expected, strings.TrimSpace(string(body)))
	}
	if !bytes.Contains(body, []byte(expectedText)) {
		return fmt.Errorf("returned HTTP %d without expected body text %q: %s", status, expectedText, strings.TrimSpace(string(body)))
	}
	return nil
}

func doRequest(client *http.Client, request *http.Request, token string) (int, http.Header, []byte, error) {
	response, err := client.Do(request)
	if err != nil {
		message := err.Error()
		if token != "" {
			message = strings.ReplaceAll(message, token, "[redacted]")
		}
		return 0, nil, nil, errors.New(message)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return response.StatusCode, response.Header, nil, err
	}
	return response.StatusCode, response.Header, body, nil
}
