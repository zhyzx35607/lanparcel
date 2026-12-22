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

const (
	startupTimeout = 15 * time.Second
	requestTimeout = 15 * time.Second
)

type fixture struct {
	path     string
	contents []byte
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "LanParcel CI recovery smoke failed:", err)
		os.Exit(1)
	}
	fmt.Println("LanParcel CI recovery smoke passed: authenticated page access and selected ZIP contents verified.")
}

func run() error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}

	tempRoot, err := os.MkdirTemp("", "lanparcel-ci-recovery-smoke-")
	if err != nil {
		return fmt.Errorf("create temporary directory: %w", err)
	}
	defer os.RemoveAll(tempRoot)

	shareDir := filepath.Join(tempRoot, "share")
	fixtures := []fixture{
		{path: "selected-a.txt", contents: []byte("selected file A\n")},
		{path: "资料/selected-b.txt", contents: []byte("选中的文件 B\nUTF-8 recovery fixture\n")},
		{path: "unselected.txt", contents: []byte("this file must not be present in the selected archive\n")},
	}
	for _, item := range fixtures {
		fullPath := filepath.Join(shareDir, filepath.FromSlash(item.path))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return fmt.Errorf("create directory for %q: %w", item.path, err)
		}
		if err := os.WriteFile(fullPath, item.contents, 0o644); err != nil {
			return fmt.Errorf("write fixture %q: %w", item.path, err)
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

	client := &http.Client{Timeout: requestTimeout}
	if err := verifyPage(client, baseURL, token); err != nil {
		return err
	}
	if err := verifySelectedZIP(client, baseURL, token, fixtures); err != nil {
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
			const marker = "访问地址："
			if strings.HasPrefix(line, marker) {
				select {
				case ready <- strings.TrimSpace(strings.TrimPrefix(line, marker)):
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
		return "", "", nil, fmt.Errorf("server exited before printing an access URL (stdout error: %v)", scanErr)
	case <-done:
		return "", "", nil, errors.New("server exited before becoming ready")
	case <-timer.C:
		stop()
		return "", "", nil, fmt.Errorf("server did not print an access URL within %s", startupTimeout)
	}
}

func verifyPage(client *http.Client, baseURL, token string) error {
	request, err := http.NewRequest(http.MethodGet, baseURL+"/", nil)
	if err != nil {
		return fmt.Errorf("create page request: %w", err)
	}
	request.Header.Set("X-Lanparcel-Token", token)
	status, _, body, err := doRequest(client, request)
	if err != nil {
		return fmt.Errorf("GET /: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("GET / returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	if !bytes.Contains(body, []byte("<title>Lanparcel")) {
		return errors.New("GET / returned HTTP 200 but not the LanParcel page")
	}
	return nil
}

func verifySelectedZIP(client *http.Client, baseURL, token string, fixtures []fixture) error {
	selected := fixtures[:2]
	paths := make([]string, len(selected))
	for index, item := range selected {
		paths[index] = item.path
	}
	requestBody, err := json.Marshal(struct {
		Paths []string `json:"paths"`
		Name  string   `json:"name"`
	}{Paths: paths, Name: "ci-recovery"})
	if err != nil {
		return fmt.Errorf("encode ZIP request: %w", err)
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/zip", bytes.NewReader(requestBody))
	if err != nil {
		return fmt.Errorf("create ZIP request: %w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Lanparcel-Token", token)
	status, headers, body, err := doRequest(client, request)
	if err != nil {
		return fmt.Errorf("POST /api/zip: %w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("POST /api/zip returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	if headers.Get("Content-Type") != "application/zip" {
		return fmt.Errorf("POST /api/zip returned Content-Type %q", headers.Get("Content-Type"))
	}

	archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return fmt.Errorf("parse ZIP response: %w", err)
	}
	if len(archive.File) != len(selected) {
		return fmt.Errorf("ZIP contained %d files, expected %d", len(archive.File), len(selected))
	}
	expected := make(map[string][]byte, len(selected))
	for _, item := range selected {
		expected[item.path] = item.contents
	}
	seen := make(map[string]bool, len(selected))
	for _, entry := range archive.File {
		contents, err := readZipEntry(entry)
		if err != nil {
			return err
		}
		want, ok := expected[entry.Name]
		if !ok {
			return fmt.Errorf("ZIP included unselected file %q", entry.Name)
		}
		if seen[entry.Name] {
			return fmt.Errorf("ZIP included duplicate file %q", entry.Name)
		}
		seen[entry.Name] = true
		if !bytes.Equal(contents, want) {
			return fmt.Errorf("ZIP entry %q contents differ from the fixture", entry.Name)
		}
	}
	for _, item := range selected {
		if !seen[item.path] {
			return fmt.Errorf("ZIP omitted selected file %q", item.path)
		}
	}
	if seen[fixtures[2].path] {
		return fmt.Errorf("ZIP contained deliberately unselected file %q", fixtures[2].path)
	}
	return nil
}

func readZipEntry(entry *zip.File) ([]byte, error) {
	reader, err := entry.Open()
	if err != nil {
		return nil, fmt.Errorf("open ZIP entry %q: %w", entry.Name, err)
	}
	contents, readErr := io.ReadAll(reader)
	closeErr := reader.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read ZIP entry %q: %w", entry.Name, readErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("close ZIP entry %q: %w", entry.Name, closeErr)
	}
	return contents, nil
}

func doRequest(client *http.Client, request *http.Request) (int, http.Header, []byte, error) {
	response, err := client.Do(request)
	if err != nil {
		return 0, nil, nil, err
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return response.StatusCode, response.Header, nil, err
	}
	return response.StatusCode, response.Header, body, nil
}
