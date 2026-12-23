package main

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	startupTimeout      = 15 * time.Second
	requestTimeout      = 30 * time.Second
	interruptedAfter    = 733_123
	fixtureSize         = 3*1024*1024 + 257
	serverReadyLineMark = "访问地址："
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "LanParcel resumable download smoke failed:", err)
		os.Exit(1)
	}
	fmt.Println("LanParcel resumable download smoke passed: interrupted HTTP download resumed at the exact byte offset and matched the source SHA-256.")
}

func run() error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}

	tempRoot, err := os.MkdirTemp("", "lanparcel-resumable-download-smoke-")
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tempRoot)

	shareDir := filepath.Join(tempRoot, "share")
	if err := os.MkdirAll(shareDir, 0o755); err != nil {
		return fmt.Errorf("create share directory: %w", err)
	}
	fixtureName := "resumable-download-fixture.bin"
	fixturePath := filepath.Join(shareDir, fixtureName)
	fixture := makeFixture(fixtureSize)
	if err := os.WriteFile(fixturePath, fixture, 0o644); err != nil {
		return fmt.Errorf("write source fixture: %w", err)
	}
	sourceHash := sha256.Sum256(fixture)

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
	downloadURL, err := makeDownloadURL(baseURL, fixtureName)
	if err != nil {
		return err
	}
	outputPath := filepath.Join(tempRoot, "resumed-download.bin")
	if err := downloadInterruptedFile(client, downloadURL, token, outputPath, int64(len(fixture))); err != nil {
		return err
	}
	if err := verifyDownloadedFile(outputPath, sourceHash[:], int64(len(fixture))); err != nil {
		return err
	}
	if err := verifySourceUnchanged(fixturePath, fixture, sourceHash[:]); err != nil {
		return err
	}
	return nil
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("read current directory: %w", err)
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

func makeFixture(size int) []byte {
	contents := make([]byte, size)
	for index := range contents {
		contents[index] = byte((index*31 + index/257) % 251)
	}
	return contents
}

func startServer(binaryPath, shareDir string) (string, string, func(), error) {
	cmd := exec.Command(binaryPath, "serve", "--dir", shareDir, "--port", "0")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return "", "", nil, fmt.Errorf("read server output: %w", err)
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
			if strings.HasPrefix(line, serverReadyLineMark) {
				select {
				case ready <- strings.TrimSpace(strings.TrimPrefix(line, serverReadyLineMark)):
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
		if err != nil || parsed.Scheme != "http" || parsed.Host == "" {
			stop()
			return "", "", nil, errors.New("server printed an invalid access URL")
		}
		token := parsed.Query().Get("token")
		if token == "" {
			stop()
			return "", "", nil, errors.New("server access URL did not include a token")
		}
		baseURL := (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host}).String()
		return baseURL, token, stop, nil
	case scanErr := <-scanDone:
		stop()
		return "", "", nil, fmt.Errorf("server exited before printing an access URL (stdout error: %v, stderr: %s)", scanErr, strings.TrimSpace(stderr.String()))
	case <-done:
		return "", "", nil, fmt.Errorf("server exited before becoming ready: %s", strings.TrimSpace(stderr.String()))
	case <-timer.C:
		stop()
		return "", "", nil, fmt.Errorf("server did not print an access URL within %s: %s", startupTimeout, strings.TrimSpace(stderr.String()))
	}
}

func makeDownloadURL(baseURL, fixtureName string) (string, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("parse server URL: %w", err)
	}
	parsed.Path = "/api/download"
	parsed.RawPath = ""
	parsed.RawQuery = url.Values{"path": []string{fixtureName}}.Encode()
	return parsed.String(), nil
}

func downloadInterruptedFile(client *http.Client, downloadURL, token, outputPath string, totalSize int64) error {
	request, err := http.NewRequest(http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("create initial download request: %w", err)
	}
	request.Header.Set("X-Lanparcel-Token", token)
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("start initial download: %w", err)
	}
	if response.StatusCode != http.StatusOK {
		return responseError("initial download", response)
	}
	if response.ContentLength != totalSize {
		_ = response.Body.Close()
		return fmt.Errorf("initial download declared length %d, expected %d", response.ContentLength, totalSize)
	}
	etag := response.Header.Get("ETag")
	if etag == "" {
		_ = response.Body.Close()
		return errors.New("initial download did not include an ETag")
	}

	firstPart := make([]byte, interruptedAfter)
	if _, err := io.ReadFull(response.Body, firstPart); err != nil {
		_ = response.Body.Close()
		return fmt.Errorf("read initial download prefix: %w", err)
	}
	if err := response.Body.Close(); err != nil {
		return fmt.Errorf("close interrupted download response: %w", err)
	}
	if err := os.WriteFile(outputPath, firstPart, 0o644); err != nil {
		return fmt.Errorf("save interrupted download prefix: %w", err)
	}

	resumeOffset := int64(len(firstPart))
	request, err = http.NewRequest(http.MethodGet, downloadURL, nil)
	if err != nil {
		return fmt.Errorf("create resumed download request: %w", err)
	}
	request.Header.Set("X-Lanparcel-Token", token)
	request.Header.Set("Range", "bytes="+strconv.FormatInt(resumeOffset, 10)+"-")
	request.Header.Set("If-Range", etag)
	response, err = client.Do(request)
	if err != nil {
		return fmt.Errorf("resume download: %w", err)
	}
	if response.StatusCode != http.StatusPartialContent {
		return responseError("resumed download", response)
	}
	wantContentRange := fmt.Sprintf("bytes %d-%d/%d", resumeOffset, totalSize-1, totalSize)
	if got := response.Header.Get("Content-Range"); got != wantContentRange {
		_ = response.Body.Close()
		return fmt.Errorf("resumed download returned Content-Range %q, expected %q", got, wantContentRange)
	}
	if response.ContentLength != totalSize-resumeOffset {
		_ = response.Body.Close()
		return fmt.Errorf("resumed download declared length %d, expected %d", response.ContentLength, totalSize-resumeOffset)
	}
	if got := response.Header.Get("ETag"); got != etag {
		_ = response.Body.Close()
		return fmt.Errorf("resumed download ETag %q changed from %q", got, etag)
	}

	output, err := os.OpenFile(outputPath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		_ = response.Body.Close()
		return fmt.Errorf("open partial download for append: %w", err)
	}
	written, copyErr := io.Copy(output, response.Body)
	closeBodyErr := response.Body.Close()
	closeFileErr := output.Close()
	if copyErr != nil {
		return fmt.Errorf("append resumed download chunk: %w", copyErr)
	}
	if closeBodyErr != nil {
		return fmt.Errorf("close resumed download response: %w", closeBodyErr)
	}
	if closeFileErr != nil {
		return fmt.Errorf("close assembled download: %w", closeFileErr)
	}
	if written != totalSize-resumeOffset {
		return fmt.Errorf("appended %d resumed bytes, expected %d", written, totalSize-resumeOffset)
	}
	return nil
}

func responseError(operation string, response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	_ = response.Body.Close()
	return fmt.Errorf("%s returned HTTP %d: %s", operation, response.StatusCode, strings.TrimSpace(string(body)))
}

func verifyDownloadedFile(path string, expectedHash []byte, expectedSize int64) error {
	contents, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read assembled download: %w", err)
	}
	if int64(len(contents)) != expectedSize {
		return fmt.Errorf("assembled download has %d bytes, expected %d", len(contents), expectedSize)
	}
	actualHash := sha256.Sum256(contents)
	if !bytes.Equal(actualHash[:], expectedHash) {
		return fmt.Errorf("assembled download SHA-256 is %s, expected %s", hex.EncodeToString(actualHash[:]), hex.EncodeToString(expectedHash))
	}
	return nil
}

func verifySourceUnchanged(path string, original, expectedHash []byte) error {
	contents, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("re-read source fixture: %w", err)
	}
	if !bytes.Equal(contents, original) {
		return errors.New("source fixture contents changed during download")
	}
	actualHash := sha256.Sum256(contents)
	if !bytes.Equal(actualHash[:], expectedHash) {
		return fmt.Errorf("source fixture SHA-256 changed to %s, expected %s", hex.EncodeToString(actualHash[:]), hex.EncodeToString(expectedHash))
	}
	return nil
}
