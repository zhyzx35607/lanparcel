package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/makiuchi-d/gozxing"
	qrreader "github.com/makiuchi-d/gozxing/qrcode"
)

const (
	startupTimeout         = 15 * time.Second
	requestTimeout         = 15 * time.Second
	shareExpirationDelay   = 20 * time.Second
	expirationPollInterval = 250 * time.Millisecond
	expirationPollGrace    = 10 * time.Second
)

type uploadResponse struct {
	ShareID        string `json:"shareId"`
	ShareURL       string `json:"shareURL"`
	ShortURL       string `json:"shortURL"`
	QRURL          string `json:"qrURL"`
	ShareExpiresAt string `json:"shareExpiresAt"`
	Files          []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
	} `json:"files"`
}

type publicShareFile struct {
	Name         string `json:"name"`
	RelativePath string `json:"relativePath"`
	Size         int64  `json:"size"`
	DownloadURL  string `json:"downloadURL"`
	PreviewURL   string `json:"previewURL"`
}

type publicShareMetadata struct {
	ID        string            `json:"id"`
	ShareID   string            `json:"shareId"`
	Name      string            `json:"name"`
	ItemCount int               `json:"itemCount"`
	Expired   bool              `json:"expired"`
	Files     []publicShareFile `json:"files"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "share QR smoke failed:", err)
		os.Exit(1)
	}
	fmt.Println("share QR smoke passed: upload metadata, public page, file download, expiration, and decoded QR verified")
}

func run() error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	tempRoot, err := os.MkdirTemp("", "lanparcel-share-qr-smoke-")
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tempRoot)

	shareDir := filepath.Join(tempRoot, "share")
	if err := os.MkdirAll(shareDir, 0o755); err != nil {
		return fmt.Errorf("create share directory: %w", err)
	}
	fileName := "shared-file.txt"
	contents := []byte("LanParcel share QR smoke test.\n")
	fixturePath := filepath.Join(tempRoot, fileName)
	if err := os.WriteFile(fixturePath, contents, 0o644); err != nil {
		return fmt.Errorf("write fixture file: %w", err)
	}
	contents, err = os.ReadFile(fixturePath)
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

	client := &http.Client{Timeout: requestTimeout}
	expiresAt := time.Now().UTC().Add(shareExpirationDelay).Truncate(time.Second)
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
	wantShareURL := baseURL + "/s/" + url.PathEscape(upload.ShareID)
	wantQRURL := baseURL + "/api/share/" + url.PathEscape(upload.ShareID) + "/qr.png"
	if upload.ShareURL != wantShareURL || upload.ShortURL != wantShareURL {
		return fmt.Errorf("upload response share URLs are incorrect: shareURL=%q shortURL=%q want=%q", upload.ShareURL, upload.ShortURL, wantShareURL)
	}
	if upload.QRURL != wantQRURL {
		return fmt.Errorf("upload response qrURL is incorrect: got %q, want %q", upload.QRURL, wantQRURL)
	}
	serverExpiry, err := time.Parse(time.RFC3339, upload.ShareExpiresAt)
	if err != nil {
		return fmt.Errorf("parse upload response shareExpiresAt %q: %w", upload.ShareExpiresAt, err)
	}
	if !serverExpiry.Equal(expiresAt) {
		return fmt.Errorf("upload response shareExpiresAt is %s, want %s", serverExpiry.Format(time.RFC3339), expiresAt.Format(time.RFC3339))
	}

	page, err := fetch(client, upload.ShortURL)
	if err != nil {
		return fmt.Errorf("fetch public share page: %w", err)
	}
	if page.status != http.StatusOK || !isMediaType(page.header, "text/html") {
		return fmt.Errorf("public share page returned HTTP %d with Content-Type %q", page.status, page.header.Get("Content-Type"))
	}
	for _, marker := range [][]byte{
		[]byte(`id="public-share-url"`),
		[]byte(`id="copy-public-share"`),
		[]byte(`id="public-share-qr"`),
		[]byte("/share.js"),
	} {
		if !bytes.Contains(page.body, marker) {
			return fmt.Errorf("public share page omitted %q", marker)
		}
	}

	metadataURL := baseURL + "/api/public-share/" + url.PathEscape(upload.ShareID)
	metadataResponse, err := fetch(client, metadataURL)
	if err != nil {
		return fmt.Errorf("fetch public share metadata: %w", err)
	}
	if metadataResponse.status != http.StatusOK {
		return fmt.Errorf("public share metadata returned HTTP %d: %s", metadataResponse.status, strings.TrimSpace(string(metadataResponse.body)))
	}
	var metadata publicShareMetadata
	if err := json.Unmarshal(metadataResponse.body, &metadata); err != nil {
		return fmt.Errorf("decode public share metadata: %w", err)
	}
	if metadata.ID != upload.ShareID || metadata.ShareID != upload.ShareID || metadata.Expired || metadata.Name != fileName || metadata.ItemCount != 1 || len(metadata.Files) != 1 {
		return fmt.Errorf("active public share metadata does not match upload: %+v", metadata)
	}
	file := metadata.Files[0]
	wantPreviewURL := "/api/public-share/" + upload.ShareID + "/preview/0"
	wantDownloadURL := "/api/public-share/" + upload.ShareID + "/download/0"
	if file.Name != fileName || file.RelativePath != fileName || file.Size != int64(len(contents)) || file.PreviewURL != wantPreviewURL || file.DownloadURL != wantDownloadURL {
		return fmt.Errorf("public share file metadata does not match fixture and expected endpoints: %+v", file)
	}

	download, err := fetch(client, baseURL+file.DownloadURL)
	if err != nil {
		return fmt.Errorf("download public share file: %w", err)
	}
	if download.status != http.StatusOK {
		return fmt.Errorf("public share file download returned HTTP %d: %s", download.status, strings.TrimSpace(string(download.body)))
	}
	if !bytes.Equal(download.body, contents) {
		return fmt.Errorf("public share file download does not match uploaded fixture: got %d bytes, want %d", len(download.body), len(contents))
	}

	qr, err := fetch(client, upload.QRURL)
	if err != nil {
		return fmt.Errorf("fetch share QR: %w", err)
	}
	if qr.status != http.StatusOK || !isMediaType(qr.header, "image/png") {
		return fmt.Errorf("share QR returned HTTP %d with Content-Type %q", qr.status, qr.header.Get("Content-Type"))
	}
	if !bytes.HasPrefix(qr.body, []byte("\x89PNG\r\n\x1a\n")) {
		return errors.New("share QR response does not have a PNG signature")
	}
	decodedURL, err := decodeQR(qr.body)
	if err != nil {
		return fmt.Errorf("decode share QR: %w", err)
	}
	if decodedURL != upload.ShortURL {
		return fmt.Errorf("decoded QR text does not match shortURL: got %q, want %q", decodedURL, upload.ShortURL)
	}

	expirationDeadline := serverExpiry.Add(expirationPollGrace)
	expirationTicker := time.NewTicker(expirationPollInterval)
	defer expirationTicker.Stop()
	for {
		expiredResponse, err := fetch(client, metadataURL)
		if err != nil {
			return fmt.Errorf("poll public share metadata for expiration: %w", err)
		}
		if expiredResponse.status != http.StatusOK {
			return fmt.Errorf("public share metadata returned HTTP %d while waiting for expiration: %s", expiredResponse.status, strings.TrimSpace(string(expiredResponse.body)))
		}
		if err := json.Unmarshal(expiredResponse.body, &metadata); err != nil {
			return fmt.Errorf("decode public share metadata while waiting for expiration: %w", err)
		}
		if metadata.Expired {
			if metadata.ItemCount != 0 || len(metadata.Files) != 0 {
				return fmt.Errorf("expired public share still exposes files: itemCount=%d files=%d", metadata.ItemCount, len(metadata.Files))
			}
			break
		}
		if !time.Now().Before(expirationDeadline) {
			return fmt.Errorf("public share metadata did not expire by %s", expirationDeadline.Format(time.RFC3339))
		}
		<-expirationTicker.C
	}

	expiredDownload, err := fetch(client, baseURL+file.DownloadURL)
	if err != nil {
		return fmt.Errorf("request expired public share file download: %w", err)
	}
	if expiredDownload.status != http.StatusGone {
		return fmt.Errorf("expired public share file download returned HTTP %d, want %d", expiredDownload.status, http.StatusGone)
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
	response, err := client.Do(request)
	if err != nil {
		message := strings.ReplaceAll(err.Error(), token, "[redacted]")
		return uploadResponse{}, fmt.Errorf("upload share: %s", message)
	}
	defer response.Body.Close()
	responseBody, err := io.ReadAll(response.Body)
	if err != nil {
		return uploadResponse{}, fmt.Errorf("read upload response: %w", err)
	}
	if response.StatusCode != http.StatusCreated {
		return uploadResponse{}, fmt.Errorf("upload returned HTTP %d: %s", response.StatusCode, strings.TrimSpace(string(responseBody)))
	}
	var result uploadResponse
	if err := json.Unmarshal(responseBody, &result); err != nil {
		return uploadResponse{}, fmt.Errorf("decode upload response: %w", err)
	}
	return result, nil
}

type httpResult struct {
	status int
	header http.Header
	body   []byte
}

func fetch(client *http.Client, requestURL string) (httpResult, error) {
	response, err := client.Get(requestURL)
	if err != nil {
		return httpResult{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return httpResult{}, err
	}
	return httpResult{status: response.StatusCode, header: response.Header, body: body}, nil
}

func isMediaType(header http.Header, want string) bool {
	actual, _, err := mime.ParseMediaType(header.Get("Content-Type"))
	return err == nil && actual == want
}

func decodeQR(pngBytes []byte) (string, error) {
	image, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		return "", fmt.Errorf("decode PNG: %w", err)
	}
	bounds := image.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	pixels := make([]int, width*height)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			red, green, blue, _ := image.At(x+bounds.Min.X, y+bounds.Min.Y).RGBA()
			pixels[y*width+x] = int((red>>8)<<16 | (green>>8)<<8 | blue>>8)
		}
	}
	bitmap, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(gozxing.NewRGBLuminanceSource(width, height, pixels)))
	if err != nil {
		return "", fmt.Errorf("create QR bitmap: %w", err)
	}
	decoded, err := qrreader.NewQRCodeReader().Decode(bitmap, nil)
	if err != nil {
		return "", fmt.Errorf("decode QR: %w", err)
	}
	return decoded.GetText(), nil
}
