package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const startupTimeout = 15 * time.Second

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "multi-file share smoke failed:", err)
		os.Exit(1)
	}
	fmt.Println("multi-file share smoke passed: 2 files")
}

func run() error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}

	tempRoot, err := os.MkdirTemp("", "lanparcel-multi-share-smoke-")
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tempRoot)

	shareDir := filepath.Join(tempRoot, "share")
	if err := os.MkdirAll(filepath.Join(shareDir, "nested"), 0o755); err != nil {
		return fmt.Errorf("create share directory: %w", err)
	}
	expected := map[string][]byte{
		"报告.txt":          []byte("LanParcel 多文件分享\nUTF-8 内容验证。\n"),
		"nested/data.bin": {0x00, 0xff, 0x10, 0x80, 0x41, 0x0a, 0xc3, 0x28},
	}
	paths := []string{"报告.txt", "nested/data.bin"}
	for _, name := range paths {
		fullPath := filepath.Join(shareDir, filepath.FromSlash(name))
		if err := os.WriteFile(fullPath, expected[name], 0o644); err != nil {
			return fmt.Errorf("write test file %q: %w", name, err)
		}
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

	requestBody, err := json.Marshal(struct {
		Paths []string `json:"paths"`
	}{Paths: paths})
	if err != nil {
		return fmt.Errorf("encode share request: %w", err)
	}
	createRequest, err := http.NewRequest(http.MethodPost, baseURL+"/api/share-links", bytes.NewReader(requestBody))
	if err != nil {
		return fmt.Errorf("create share request: %w", err)
	}
	createRequest.Header.Set("Content-Type", "application/json")
	createRequest.Header.Set("X-Lanparcel-Token", token)

	client := &http.Client{Timeout: 15 * time.Second}
	status, body, err := doRequest(client, createRequest)
	if err != nil {
		return fmt.Errorf("create multi-file share: %w", err)
	}
	if status != http.StatusCreated {
		return fmt.Errorf("create multi-file share returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}

	var share struct {
		ShareID string `json:"shareId"`
		ZipURL  string `json:"zipURL"`
		Files   []struct {
			RelativePath string `json:"relativePath"`
		} `json:"files"`
	}
	if err := json.Unmarshal(body, &share); err != nil {
		return fmt.Errorf("decode share response: %w", err)
	}
	if share.ShareID == "" || share.ZipURL == "" {
		return errors.New("share response omitted shareId or zipURL")
	}
	if err := checkNames(responsePaths(share.Files), expected, "share response"); err != nil {
		return err
	}

	zipRequest, err := http.NewRequest(http.MethodGet, share.ZipURL, nil)
	if err != nil {
		return fmt.Errorf("create ZIP download request: %w", err)
	}
	status, body, err = doRequest(client, zipRequest)
	if err != nil {
		return fmt.Errorf("download shared ZIP: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("download shared ZIP returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	if err := verifyZIP(body, expected); err != nil {
		return err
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
		return "", "", nil, fmt.Errorf("capture service output: %w", err)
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
			return "", "", nil, fmt.Errorf("parse service URL %q: %v", address, err)
		}
		token := parsed.Query().Get("token")
		if token == "" {
			stop()
			return "", "", nil, errors.New("service URL omitted access token")
		}
		return parsed.Scheme + "://" + parsed.Host, token, stop, nil
	case err := <-scanDone:
		stop()
		return "", "", nil, fmt.Errorf("service exited before printing its URL (stderr: %s, scanner error: %v)", strings.TrimSpace(stderr.String()), err)
	case <-done:
		return "", "", nil, fmt.Errorf("service exited before becoming ready (stderr: %s)", strings.TrimSpace(stderr.String()))
	case <-timer.C:
		stop()
		return "", "", nil, fmt.Errorf("service did not print its URL within %s (stderr: %s)", startupTimeout, strings.TrimSpace(stderr.String()))
	}
}

func doRequest(client *http.Client, request *http.Request) (int, []byte, error) {
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return response.StatusCode, nil, err
	}
	return response.StatusCode, body, nil
}

func responsePaths(files []struct {
	RelativePath string `json:"relativePath"`
}) []string {
	paths := make([]string, len(files))
	for i, file := range files {
		paths[i] = file.RelativePath
	}
	return paths
}

func checkNames(names []string, expected map[string][]byte, source string) error {
	if len(names) != len(expected) {
		return fmt.Errorf("%s contains %d files, expected %d", source, len(names), len(expected))
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if _, ok := expected[name]; !ok || seen[name] {
			return fmt.Errorf("%s contains unexpected or duplicate file %q", source, name)
		}
		seen[name] = true
	}
	return nil
}

func verifyZIP(contents []byte, expected map[string][]byte) error {
	archive, err := zip.NewReader(bytes.NewReader(contents), int64(len(contents)))
	if err != nil {
		return fmt.Errorf("open downloaded ZIP: %w", err)
	}
	names := make([]string, 0, len(archive.File))
	for _, file := range archive.File {
		names = append(names, file.Name)
	}
	if err := checkNames(names, expected, "downloaded ZIP"); err != nil {
		return err
	}
	for _, file := range archive.File {
		reader, err := file.Open()
		if err != nil {
			return fmt.Errorf("open ZIP entry %q: %w", file.Name, err)
		}
		contents, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil {
			return fmt.Errorf("read ZIP entry %q: %w", file.Name, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("close ZIP entry %q: %w", file.Name, closeErr)
		}
		if !bytes.Equal(contents, expected[file.Name]) {
			return fmt.Errorf("ZIP entry %q has unexpected contents", file.Name)
		}
	}
	return nil
}
