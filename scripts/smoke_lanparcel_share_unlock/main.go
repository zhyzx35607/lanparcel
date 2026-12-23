package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	startupTimeout = 15 * time.Second
	requestTimeout = 15 * time.Second
	shareExpiresIn = "10m"
	sharePassword  = "lanparcel-smoke-password-42"
	wrongPassword  = "lanparcel-smoke-wrong-password"
)

type publicShareFile struct {
	Name         string `json:"name"`
	RelativePath string `json:"relativePath"`
	Size         int64  `json:"size"`
	DownloadURL  string `json:"downloadURL"`
	PreviewURL   string `json:"previewURL"`
}

type publicShareMetadata struct {
	ID               string            `json:"id"`
	ShareID          string            `json:"shareId"`
	Name             string            `json:"name"`
	Type             string            `json:"type"`
	Text             string            `json:"text"`
	Content          string            `json:"content"`
	URL              string            `json:"url"`
	ShareURL         string            `json:"shareURL"`
	ShortURL         string            `json:"shortURL"`
	QRURL            string            `json:"qrURL"`
	ZipURL           string            `json:"zipURL"`
	Expired          bool              `json:"expired"`
	Closed           bool              `json:"closed"`
	ItemCount        int               `json:"itemCount"`
	Files            []publicShareFile `json:"files"`
	Locked           bool              `json:"locked"`
	PasswordRequired bool              `json:"passwordRequired"`
}

type shareCreateResponse struct {
	publicShareMetadata
	OwnerToken string `json:"ownerToken"`
}

type httpResult struct {
	status  int
	header  http.Header
	body    []byte
	cookies []*http.Cookie
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "share unlock smoke failed:", err)
		os.Exit(1)
	}
	fmt.Println("share unlock smoke passed: protected metadata/download denial, Chinese wrong-password retry, cookie unlock, public download, and source immutability verified")
}

func run() error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	tempRoot, err := os.MkdirTemp("", "lanparcel-share-unlock-smoke-")
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tempRoot)

	shareDir := filepath.Join(tempRoot, "share")
	if err := os.MkdirAll(shareDir, 0o755); err != nil {
		return fmt.Errorf("create share directory: %w", err)
	}

	protectedName := "受保护分享.txt"
	protectedContents := []byte("LanParcel protected-share unlock smoke test.\n第二行保留原始字节。\x00\xff\n")
	protectedPath := filepath.Join(shareDir, protectedName)
	if err := os.WriteFile(protectedPath, protectedContents, 0o640); err != nil {
		return fmt.Errorf("write protected fixture: %w", err)
	}
	publicName := "public-share.txt"
	publicContents := []byte("LanParcel ordinary public-share smoke test.\n")
	publicPath := filepath.Join(shareDir, publicName)
	if err := os.WriteFile(publicPath, publicContents, 0o644); err != nil {
		return fmt.Errorf("write public fixture: %w", err)
	}
	protectedSnapshot, err := snapshotFile(protectedPath)
	if err != nil {
		return fmt.Errorf("snapshot protected fixture: %w", err)
	}
	publicSnapshot, err := snapshotFile(publicPath)
	if err != nil {
		return fmt.Errorf("snapshot public fixture: %w", err)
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

	unauthenticated := &http.Client{Timeout: requestTimeout}
	if result, err := requestJSON(unauthenticated, http.MethodPost, baseURL+"/api/share-links", map[string]any{
		"paths":          []string{publicName},
		"shareExpiresIn": shareExpiresIn,
	}, ""); err != nil {
		return fmt.Errorf("request share creation without access token: %w", err)
	} else if result.status != http.StatusUnauthorized {
		return fmt.Errorf("share creation without access token returned HTTP %d, want %d", result.status, http.StatusUnauthorized)
	}

	ownerClient := &http.Client{Timeout: requestTimeout}
	protected, err := createShare(ownerClient, baseURL, token, protectedName, sharePassword)
	if err != nil {
		return fmt.Errorf("create protected share: %w", err)
	}
	if protected.id() == "" {
		return errors.New("protected share creation response omitted shareId")
	}
	protectedID := protected.id()
	protectedURL := baseURL + "/api/public-share/" + url.PathEscape(protectedID)
	protectedDownloadURL := protectedURL + "/download/0"

	jar, err := cookiejar.New(nil)
	if err != nil {
		return fmt.Errorf("create protected-share cookie jar: %w", err)
	}
	visitor := &http.Client{Timeout: requestTimeout, Jar: jar}
	lockedResult, err := fetch(visitor, protectedURL)
	if err != nil {
		return fmt.Errorf("fetch protected metadata before unlock: %w", err)
	}
	if lockedResult.status != http.StatusOK {
		return fmt.Errorf("protected metadata before unlock returned HTTP %d, want %d: %s", lockedResult.status, http.StatusOK, trimBody(lockedResult.body))
	}
	locked, err := decodeMetadata(lockedResult.body)
	if err != nil {
		return fmt.Errorf("decode protected metadata before unlock: %w", err)
	}
	if err := verifyLockedMetadata(locked, lockedResult.body, protectedID, protectedName, protectedContents); err != nil {
		return err
	}

	unlockMethodResult, err := fetch(visitor, protectedURL+"/unlock")
	if err != nil {
		return fmt.Errorf("request protected-share unlock with GET: %w", err)
	}
	if unlockMethodResult.status != http.StatusMethodNotAllowed {
		return fmt.Errorf("protected-share unlock accepted GET with HTTP %d, want %d", unlockMethodResult.status, http.StatusMethodNotAllowed)
	}

	lockedDownload, err := fetch(visitor, protectedDownloadURL)
	if err != nil {
		return fmt.Errorf("request protected download before unlock: %w", err)
	}
	if err := verifyAccessDenied(lockedDownload, "protected download before unlock", protectedContents); err != nil {
		return err
	}

	lockedPreview, err := fetch(visitor, protectedURL+"/preview/0")
	if err != nil {
		return fmt.Errorf("request protected preview before unlock: %w", err)
	}
	if err := verifyAccessDenied(lockedPreview, "protected preview before unlock", protectedContents); err != nil {
		return err
	}

	lockedChecksums, err := requestJSON(visitor, http.MethodPost, protectedURL+"/checksums", map[string]any{
		"indices": []int{0},
	}, "")
	if err != nil {
		return fmt.Errorf("request protected checksums before unlock: %w", err)
	}
	if err := verifyAccessDenied(lockedChecksums, "protected checksums before unlock", protectedContents); err != nil {
		return err
	}

	lockedZIP, err := fetch(visitor, protectedURL+"/zip")
	if err != nil {
		return fmt.Errorf("request protected ZIP before unlock: %w", err)
	}
	if err := verifyAccessDenied(lockedZIP, "protected ZIP before unlock", protectedContents); err != nil {
		return err
	}

	lockedShortURLZIP, err := fetch(visitor, baseURL+"/s/"+url.PathEscape(protectedID)+"/zip")
	if err != nil {
		return fmt.Errorf("request protected short-link ZIP before unlock: %w", err)
	}
	if err := verifyAccessDenied(lockedShortURLZIP, "protected short-link ZIP before unlock", protectedContents); err != nil {
		return err
	}

	wrong, err := unlockShare(visitor, protectedURL+"/unlock", wrongPassword)
	if err != nil {
		return fmt.Errorf("submit wrong protected-share password: %w", err)
	}
	if wrong.status != http.StatusUnauthorized {
		return fmt.Errorf("wrong protected-share password returned HTTP %d, want %d: %s", wrong.status, http.StatusUnauthorized, trimBody(wrong.body))
	}
	if !containsChinese(wrong.body) || !containsPasswordErrorWord(wrong.body) {
		return fmt.Errorf("wrong protected-share password response lacks Chinese password error feedback: %q", trimBody(wrong.body))
	}
	stillLockedResult, err := fetch(visitor, protectedURL)
	if err != nil {
		return fmt.Errorf("fetch protected metadata after wrong password: %w", err)
	}
	if stillLockedResult.status != http.StatusOK {
		return fmt.Errorf("protected metadata after wrong password returned HTTP %d, want %d: %s", stillLockedResult.status, http.StatusOK, trimBody(stillLockedResult.body))
	}
	stillLocked, err := decodeMetadata(stillLockedResult.body)
	if err != nil {
		return fmt.Errorf("decode protected metadata after wrong password: %w", err)
	}
	if err := verifyLockedMetadata(stillLocked, stillLockedResult.body, protectedID, protectedName, protectedContents); err != nil {
		return fmt.Errorf("wrong password unlocked protected share: %w", err)
	}
	stillDenied, err := fetch(visitor, protectedDownloadURL)
	if err != nil {
		return fmt.Errorf("request protected download after wrong password: %w", err)
	}
	if err := verifyAccessDenied(stillDenied, "protected download after wrong password", protectedContents); err != nil {
		return err
	}

	unlocked, err := unlockShare(visitor, protectedURL+"/unlock", sharePassword)
	if err != nil {
		return fmt.Errorf("submit correct protected-share password: %w", err)
	}
	if unlocked.status != http.StatusOK {
		return fmt.Errorf("correct protected-share password returned HTTP %d, want %d: %s", unlocked.status, http.StatusOK, trimBody(unlocked.body))
	}
	if err := verifyUnlockCookie(unlocked, protectedID, visitor, protectedURL); err != nil {
		return err
	}
	unlockedMetadata, err := decodeMetadata(unlocked.body)
	if err != nil {
		return fmt.Errorf("decode metadata returned by correct unlock: %w", err)
	}
	if err := verifyUnlockedMetadata(unlockedMetadata, protectedID, protectedName, int64(len(protectedContents))); err != nil {
		return err
	}

	protectedDownload, err := fetch(visitor, protectedDownloadURL)
	if err != nil {
		return fmt.Errorf("download protected share after unlock: %w", err)
	}
	if protectedDownload.status != http.StatusOK {
		return fmt.Errorf("protected download after unlock returned HTTP %d: %s", protectedDownload.status, trimBody(protectedDownload.body))
	}
	if !bytes.Equal(protectedDownload.body, protectedContents) {
		return fmt.Errorf("protected download differs from source: got %d bytes, want %d", len(protectedDownload.body), len(protectedContents))
	}

	// A successful unlock is bound to this share. A second protected share must
	// remain locked when requested through the same visitor client.
	second, err := createShare(ownerClient, baseURL, token, protectedName, sharePassword)
	if err != nil {
		return fmt.Errorf("create second protected share: %w", err)
	}
	secondID := second.id()
	if secondID == "" || secondID == protectedID {
		return fmt.Errorf("second protected share returned invalid or duplicate id %q", secondID)
	}
	secondURL := baseURL + "/api/public-share/" + url.PathEscape(secondID)
	secondMetadata, err := fetch(visitor, secondURL)
	if err != nil {
		return fmt.Errorf("fetch second protected metadata with first share unlock: %w", err)
	}
	if secondMetadata.status != http.StatusOK {
		return fmt.Errorf("second protected metadata returned HTTP %d, want %d: %s", secondMetadata.status, http.StatusOK, trimBody(secondMetadata.body))
	}
	secondLocked, err := decodeMetadata(secondMetadata.body)
	if err != nil {
		return fmt.Errorf("decode second protected metadata: %w", err)
	}
	if err := verifyLockedMetadata(secondLocked, secondMetadata.body, secondID, protectedName, protectedContents); err != nil {
		return fmt.Errorf("first-share unlock leaked into second share: %w", err)
	}
	secondDownload, err := fetch(visitor, secondURL+"/download/0")
	if err != nil {
		return fmt.Errorf("request second protected download with first share unlock: %w", err)
	}
	if err := verifyAccessDenied(secondDownload, "second protected download with first share unlock", protectedContents); err != nil {
		return err
	}

	public, err := createShare(ownerClient, baseURL, token, publicName, "")
	if err != nil {
		return fmt.Errorf("create ordinary public share: %w", err)
	}
	publicID := public.id()
	if publicID == "" {
		return errors.New("ordinary public share creation response omitted shareId")
	}
	publicURL := baseURL + "/api/public-share/" + url.PathEscape(publicID)
	publicVisitor := &http.Client{Timeout: requestTimeout}
	publicMetadataResult, err := fetch(publicVisitor, publicURL)
	if err != nil {
		return fmt.Errorf("fetch ordinary public metadata: %w", err)
	}
	if publicMetadataResult.status != http.StatusOK {
		return fmt.Errorf("ordinary public metadata returned HTTP %d: %s", publicMetadataResult.status, trimBody(publicMetadataResult.body))
	}
	publicMetadata, err := decodeMetadata(publicMetadataResult.body)
	if err != nil {
		return fmt.Errorf("decode ordinary public metadata: %w", err)
	}
	if err := verifyPublicMetadata(publicMetadata, publicID, publicName, int64(len(publicContents))); err != nil {
		return err
	}
	publicDownload, err := fetch(publicVisitor, publicURL+"/download/0")
	if err != nil {
		return fmt.Errorf("download ordinary public share: %w", err)
	}
	if publicDownload.status != http.StatusOK {
		return fmt.Errorf("ordinary public download returned HTTP %d: %s", publicDownload.status, trimBody(publicDownload.body))
	}
	if !bytes.Equal(publicDownload.body, publicContents) {
		return fmt.Errorf("ordinary public download differs from source: got %d bytes, want %d", len(publicDownload.body), len(publicContents))
	}

	if err := verifySnapshot(protectedPath, protectedSnapshot); err != nil {
		return fmt.Errorf("protected source changed during share/unlock/download: %w", err)
	}
	if err := verifySnapshot(publicPath, publicSnapshot); err != nil {
		return fmt.Errorf("public source changed during share/download: %w", err)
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

func createShare(client *http.Client, baseURL, token, fileName, password string) (shareCreateResponse, error) {
	input := map[string]any{
		"paths":          []string{fileName},
		"shareExpiresIn": shareExpiresIn,
	}
	if password != "" {
		input["password"] = password
	}
	result, err := requestJSON(client, http.MethodPost, baseURL+"/api/share-links", input, token)
	if err != nil {
		return shareCreateResponse{}, err
	}
	if result.status != http.StatusCreated {
		return shareCreateResponse{}, fmt.Errorf("share creation returned HTTP %d: %s", result.status, trimBody(result.body))
	}
	var response shareCreateResponse
	if err := json.Unmarshal(result.body, &response); err != nil {
		return shareCreateResponse{}, fmt.Errorf("decode share creation response: %w", err)
	}
	return response, nil
}

func (s shareCreateResponse) id() string {
	if s.ShareID != "" {
		return s.ShareID
	}
	return s.ID
}

func unlockShare(client *http.Client, endpoint, password string) (httpResult, error) {
	return requestJSON(client, http.MethodPost, endpoint, map[string]string{"password": password}, "")
}

func requestJSON(client *http.Client, method, requestURL string, value any, token string) (httpResult, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return httpResult{}, fmt.Errorf("encode JSON request: %w", err)
	}
	request, err := http.NewRequest(method, requestURL, bytes.NewReader(body))
	if err != nil {
		return httpResult{}, fmt.Errorf("create HTTP request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	if token != "" {
		request.Header.Set("X-Lanparcel-Token", token)
	}
	return doRequest(client, request)
}

func fetch(client *http.Client, requestURL string) (httpResult, error) {
	request, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return httpResult{}, fmt.Errorf("create GET request: %w", err)
	}
	return doRequest(client, request)
}

func doRequest(client *http.Client, request *http.Request) (httpResult, error) {
	response, err := client.Do(request)
	if err != nil {
		return httpResult{}, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return httpResult{}, fmt.Errorf("read HTTP response: %w", err)
	}
	return httpResult{status: response.StatusCode, header: response.Header, body: body, cookies: response.Cookies()}, nil
}

func decodeMetadata(body []byte) (publicShareMetadata, error) {
	var metadata publicShareMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		return publicShareMetadata{}, err
	}
	return metadata, nil
}

func verifyLockedMetadata(metadata publicShareMetadata, raw []byte, id, fileName string, contents []byte) error {
	if metadata.id() != id {
		return fmt.Errorf("locked metadata has share id %q, want %q", metadata.id(), id)
	}
	if !metadata.Locked || !metadata.PasswordRequired {
		return fmt.Errorf("locked metadata did not advertise locked/passwordRequired state: locked=%t passwordRequired=%t", metadata.Locked, metadata.PasswordRequired)
	}
	if metadata.Expired || metadata.Closed {
		return fmt.Errorf("locked metadata unexpectedly reports unavailable share: expired=%t closed=%t", metadata.Expired, metadata.Closed)
	}
	if metadata.Name != "" || metadata.Type != "" || metadata.Text != "" || metadata.Content != "" || metadata.ItemCount != 0 || len(metadata.Files) != 0 {
		return fmt.Errorf("locked metadata exposed share contents: %+v", metadata)
	}
	if bytes.Contains(raw, []byte(fileName)) || bytes.Contains(raw, contents) {
		return errors.New("locked metadata body contains protected source name or bytes")
	}
	return nil
}

func verifyUnlockedMetadata(metadata publicShareMetadata, id, fileName string, size int64) error {
	if metadata.id() != id {
		return fmt.Errorf("unlocked metadata has share id %q, want %q", metadata.id(), id)
	}
	if metadata.Locked || metadata.PasswordRequired {
		return fmt.Errorf("unlocked metadata remains locked: locked=%t passwordRequired=%t", metadata.Locked, metadata.PasswordRequired)
	}
	if metadata.Expired || metadata.ItemCount != 1 || len(metadata.Files) != 1 {
		return fmt.Errorf("unlocked metadata has unexpected availability: expired=%t itemCount=%d files=%d", metadata.Expired, metadata.ItemCount, len(metadata.Files))
	}
	file := metadata.Files[0]
	if file.Name != fileName || file.Size != size || file.DownloadURL != "/api/public-share/"+id+"/download/0" {
		return fmt.Errorf("unlocked metadata file does not match source: %+v", file)
	}
	return nil
}

func verifyPublicMetadata(metadata publicShareMetadata, id, fileName string, size int64) error {
	if metadata.id() != id {
		return fmt.Errorf("public metadata has share id %q, want %q", metadata.id(), id)
	}
	if metadata.Locked || metadata.PasswordRequired {
		return fmt.Errorf("ordinary public metadata unexpectedly requires a password: locked=%t passwordRequired=%t", metadata.Locked, metadata.PasswordRequired)
	}
	if metadata.Expired || metadata.ItemCount != 1 || len(metadata.Files) != 1 {
		return fmt.Errorf("ordinary public metadata has unexpected availability: expired=%t itemCount=%d files=%d", metadata.Expired, metadata.ItemCount, len(metadata.Files))
	}
	file := metadata.Files[0]
	if file.Name != fileName || file.Size != size || file.DownloadURL != "/api/public-share/"+id+"/download/0" {
		return fmt.Errorf("ordinary public metadata file does not match source: %+v", file)
	}
	return nil
}

func (m publicShareMetadata) id() string {
	if m.ShareID != "" {
		return m.ShareID
	}
	return m.ID
}

func verifyUnlockCookie(result httpResult, id string, client *http.Client, metadataURL string) error {
	if len(result.cookies) == 0 {
		return errors.New("correct unlock response did not set an unlock cookie")
	}
	cookieName := "lanparcel_share_unlock_" + id
	foundPolicyCookie := false
	for _, cookie := range result.cookies {
		if cookie.Name == cookieName && cookie.HttpOnly && cookie.SameSite == http.SameSiteLaxMode {
			foundPolicyCookie = true
			break
		}
	}
	if !foundPolicyCookie {
		return fmt.Errorf("unlock response cookies omit the share-specific %q cookie with HttpOnly and SameSite=Lax policy: %q", cookieName, result.header.Values("Set-Cookie"))
	}
	if client.Jar == nil {
		return errors.New("unlock client has no cookie jar")
	}
	cookies := client.Jar.Cookies(mustParseURL(metadataURL))
	for _, cookie := range cookies {
		if cookie.Name == cookieName {
			return nil
		}
	}
	return fmt.Errorf("share-specific unlock cookie %q was not retained by the visitor cookie jar", cookieName)
}

func verifyAccessDenied(result httpResult, description string, contents []byte) error {
	if result.status == http.StatusOK || bytes.Equal(result.body, contents) {
		return fmt.Errorf("%s exposed protected fixture with HTTP %d", description, result.status)
	}
	if result.status != http.StatusUnauthorized && result.status != http.StatusForbidden && result.status != http.StatusLocked {
		return fmt.Errorf("%s returned HTTP %d, want an access-denied response", description, result.status)
	}
	return nil
}

func mustParseURL(raw string) *url.URL {
	parsed, _ := url.Parse(raw)
	return parsed
}

func containsChinese(body []byte) bool {
	text := string(body)
	for _, r := range text {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

func containsPasswordErrorWord(body []byte) bool {
	text := string(body)
	return strings.Contains(text, "密码") || strings.Contains(text, "口令")
}

type fileSnapshot struct {
	Digest  string
	Size    int64
	Mode    os.FileMode
	ModTime time.Time
}

func snapshotFile(path string) (fileSnapshot, error) {
	info, err := os.Stat(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return fileSnapshot{}, err
	}
	digest := sha256.Sum256(contents)
	return fileSnapshot{Digest: hex.EncodeToString(digest[:]), Size: info.Size(), Mode: info.Mode(), ModTime: info.ModTime()}, nil
}

func verifySnapshot(path string, want fileSnapshot) error {
	got, err := snapshotFile(path)
	if err != nil {
		return err
	}
	if got.Digest != want.Digest || got.Size != want.Size || got.Mode != want.Mode || !got.ModTime.Equal(want.ModTime) {
		return fmt.Errorf("snapshot mismatch: before=%+v after=%+v", want, got)
	}
	return nil
}

func trimBody(body []byte) string {
	text := strings.TrimSpace(string(body))
	if !utf8.ValidString(text) {
		return fmt.Sprintf("%q", body)
	}
	if len(text) > 512 {
		return text[:512] + "…"
	}
	return text
}
