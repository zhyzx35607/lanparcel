//go:build ignore

package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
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

var fixtures = map[string][]byte{
	"项目甲/资料/说明.txt":      []byte("选中的中文说明文件。\n保留原始相对目录。\n"),
	"项目甲/资料/不应包含.bin":    {0x00, 0xff, 0x10, 0x80, 0x41},
	"项目乙/数据/records.bin": {0x00, 0x01, 0x7f, 0x80, 0xfe, 0xff},
}

var selectedPaths = []string{
	"项目甲/资料/说明.txt",
	"项目乙/数据/records.bin",
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "选中下载 smoke 失败：", err)
		os.Exit(1)
	}
	fmt.Println("选中下载 smoke 通过：选中 ZIP、分享 ZIP 和单文件下载均已验证。")
}

func run() error {
	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}

	tempRoot, err := os.MkdirTemp("", "lanparcel-selected-download-smoke-")
	if err != nil {
		return fmt.Errorf("创建临时目录：%w", err)
	}
	defer os.RemoveAll(tempRoot)

	shareDir := filepath.Join(tempRoot, "share")
	for relativePath, contents := range fixtures {
		fullPath := filepath.Join(shareDir, filepath.FromSlash(relativePath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return fmt.Errorf("创建测试目录 %q：%w", filepath.Dir(relativePath), err)
		}
		if err := os.WriteFile(fullPath, contents, 0o644); err != nil {
			return fmt.Errorf("写入测试文件 %q：%w", relativePath, err)
		}
	}

	binaryPath := filepath.Join(tempRoot, "lanparcel")
	build := exec.Command("go", "build", "-o", binaryPath, ".")
	build.Dir = repoRoot
	if output, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("构建 LanParcel：%w\n%s", err, strings.TrimSpace(string(output)))
	}

	baseURL, token, stopServer, err := startServer(binaryPath, shareDir)
	if err != nil {
		return err
	}
	defer stopServer()

	client := &http.Client{Timeout: requestTimeout}
	share, err := createShare(client, baseURL, token)
	if err != nil {
		return err
	}

	if err := verifySelectedArchive(client, baseURL, share); err != nil {
		return err
	}
	if err := verifySharedArchive(client, share.ZipURL); err != nil {
		return err
	}
	if err := verifySingleDownload(client, baseURL, token, selectedPaths[0]); err != nil {
		return err
	}
	return nil
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("读取当前目录：%w", err)
	}
	for {
		if fileExists(filepath.Join(dir, "go.mod")) && fileExists(filepath.Join(dir, "main.go")) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("找不到包含 go.mod 和 main.go 的仓库根目录")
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
		return "", "", nil, fmt.Errorf("读取服务输出：%w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", "", nil, fmt.Errorf("启动 LanParcel：%w", err)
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
	case accessURL := <-ready:
		parsed, err := url.Parse(accessURL)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			stop()
			return "", "", nil, errors.New("服务输出的访问地址无效")
		}
		token := parsed.Query().Get("token")
		if token == "" {
			stop()
			return "", "", nil, errors.New("服务访问地址未包含访问口令")
		}
		return parsed.Scheme + "://" + parsed.Host, token, stop, nil
	case err := <-scanDone:
		stop()
		return "", "", nil, fmt.Errorf("服务启动前已退出（错误输出：%s；读取输出错误：%v）", strings.TrimSpace(stderr.String()), err)
	case <-done:
		return "", "", nil, fmt.Errorf("服务未就绪即退出（错误输出：%s）", strings.TrimSpace(stderr.String()))
	case <-timer.C:
		stop()
		return "", "", nil, fmt.Errorf("服务在 %s 内未输出访问地址（错误输出：%s）", startupTimeout, strings.TrimSpace(stderr.String()))
	}
}

type shareResponse struct {
	ShareID string `json:"shareId"`
	ZipURL  string `json:"zipURL"`
	Files   []struct {
		RelativePath string `json:"relativePath"`
	} `json:"files"`
}

func createShare(client *http.Client, baseURL, token string) (shareResponse, error) {
	paths := make([]string, 0, len(fixtures))
	for path := range fixtures {
		paths = append(paths, path)
	}
	requestBody, err := json.Marshal(struct {
		Paths []string `json:"paths"`
	}{Paths: paths})
	if err != nil {
		return shareResponse{}, fmt.Errorf("编码分享请求：%w", err)
	}
	requestURL, err := authenticatedURL(baseURL, "/api/share-links", token, nil)
	if err != nil {
		return shareResponse{}, err
	}
	request, err := http.NewRequest(http.MethodPost, requestURL, bytes.NewReader(requestBody))
	if err != nil {
		return shareResponse{}, fmt.Errorf("创建分享请求：%w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	status, _, body, err := doRequest(client, request, token)
	if err != nil {
		return shareResponse{}, fmt.Errorf("创建分享链接：%w", err)
	}
	if status != http.StatusCreated {
		return shareResponse{}, fmt.Errorf("创建分享链接返回 HTTP %d：%s", status, strings.TrimSpace(string(body)))
	}
	var share shareResponse
	if err := json.Unmarshal(body, &share); err != nil {
		return shareResponse{}, fmt.Errorf("解析分享响应：%w", err)
	}
	if share.ShareID == "" || share.ZipURL == "" {
		return shareResponse{}, errors.New("分享响应缺少 shareId 或 zipURL")
	}
	if err := checkNames(responsePaths(share.Files), fixtures, "分享响应"); err != nil {
		return shareResponse{}, err
	}
	return share, nil
}

func verifySelectedArchive(client *http.Client, baseURL string, share shareResponse) error {
	selected := make(map[string]bool, len(selectedPaths))
	for _, path := range selectedPaths {
		selected[path] = true
	}
	indices := make([]int, 0, len(selectedPaths))
	for index, file := range share.Files {
		if selected[file.RelativePath] {
			indices = append(indices, index)
			delete(selected, file.RelativePath)
		}
	}
	if len(indices) != len(selectedPaths) || len(selected) != 0 {
		return fmt.Errorf("分享清单中未找到全部选中文件：已匹配 %d/%d 项", len(indices), len(selectedPaths))
	}
	requestBody, err := json.Marshal(struct {
		Indices []int  `json:"indices"`
		Name    string `json:"name"`
	}{Indices: indices, Name: "选中项目资料"})
	if err != nil {
		return fmt.Errorf("编码分享 ZIP 请求：%w", err)
	}
	requestURL := strings.TrimRight(baseURL, "/") + "/api/public-share/" + url.PathEscape(share.ShareID) + "/zip"
	request, err := http.NewRequest(http.MethodPost, requestURL, bytes.NewReader(requestBody))
	if err != nil {
		return fmt.Errorf("创建选中 ZIP 下载请求：%w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	status, headers, body, err := doRequest(client, request, "")
	if err != nil {
		return fmt.Errorf("下载选中 ZIP：%w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("选中 ZIP 下载返回 HTTP %d：%s", status, strings.TrimSpace(string(body)))
	}
	if err := verifyDisposition(headers, "选中项目资料.zip"); err != nil {
		return err
	}
	expected := make(map[string][]byte, len(selectedPaths))
	for _, path := range selectedPaths {
		expected[path] = fixtures[path]
	}
	return verifyZIP(body, expected, "选中 ZIP")
}

func verifySharedArchive(client *http.Client, zipURL string) error {
	request, err := http.NewRequest(http.MethodGet, zipURL, nil)
	if err != nil {
		return fmt.Errorf("创建分享 ZIP 下载请求：%w", err)
	}
	status, _, body, err := doRequest(client, request, "")
	if err != nil {
		return fmt.Errorf("下载完整分享 ZIP：%w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("完整分享 ZIP 下载返回 HTTP %d：%s", status, strings.TrimSpace(string(body)))
	}
	return verifyZIP(body, fixtures, "完整分享 ZIP")
}

func verifySingleDownload(client *http.Client, baseURL, token, relativePath string) error {
	query := url.Values{"path": []string{relativePath}}
	requestURL, err := authenticatedURL(baseURL, "/api/download", token, query)
	if err != nil {
		return err
	}
	request, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return fmt.Errorf("创建单文件下载请求：%w", err)
	}
	status, _, body, err := doRequest(client, request, token)
	if err != nil {
		return fmt.Errorf("下载单文件 %q：%w", relativePath, err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("单文件下载 %q 返回 HTTP %d：%s", relativePath, status, strings.TrimSpace(string(body)))
	}
	if !bytes.Equal(body, fixtures[relativePath]) {
		return fmt.Errorf("单文件下载 %q 的内容与源文件不符", relativePath)
	}
	return nil
}

func authenticatedURL(baseURL, path, token string, extra url.Values) (string, error) {
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("解析服务地址：%w", err)
	}
	parsed.Path = path
	query := parsed.Query()
	query.Set("token", token)
	for key, values := range extra {
		query.Del(key)
		for _, value := range values {
			query.Add(key, value)
		}
	}
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

func doRequest(client *http.Client, request *http.Request, token string) (int, http.Header, []byte, error) {
	response, err := client.Do(request)
	if err != nil {
		message := err.Error()
		if token != "" {
			message = strings.ReplaceAll(message, token, "[已隐藏]")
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
		return fmt.Errorf("%s包含 %d 个文件，预期为 %d 个", source, len(names), len(expected))
	}
	seen := make(map[string]bool, len(names))
	for _, name := range names {
		if _, ok := expected[name]; !ok || seen[name] {
			return fmt.Errorf("%s包含意外或重复文件 %q", source, name)
		}
		seen[name] = true
	}
	return nil
}

func verifyZIP(contents []byte, expected map[string][]byte, description string) error {
	archive, err := zip.NewReader(bytes.NewReader(contents), int64(len(contents)))
	if err != nil {
		return fmt.Errorf("打开%s：%w", description, err)
	}
	names := make([]string, 0, len(archive.File))
	for _, file := range archive.File {
		names = append(names, file.Name)
	}
	if err := checkNames(names, expected, description); err != nil {
		return err
	}
	for _, file := range archive.File {
		reader, err := file.Open()
		if err != nil {
			return fmt.Errorf("打开 ZIP 项 %q：%w", file.Name, err)
		}
		actual, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil {
			return fmt.Errorf("读取 ZIP 项 %q：%w", file.Name, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("关闭 ZIP 项 %q：%w", file.Name, closeErr)
		}
		if !bytes.Equal(actual, expected[file.Name]) {
			return fmt.Errorf("ZIP 项 %q 的内容与源文件不符", file.Name)
		}
	}
	return nil
}

func verifyDisposition(header http.Header, expectedName string) error {
	_, params, err := mime.ParseMediaType(header.Get("Content-Disposition"))
	if err != nil {
		return fmt.Errorf("解析 ZIP 下载文件名：%w", err)
	}
	if params["filename"] != expectedName {
		return fmt.Errorf("ZIP 下载文件名为 %q，预期为 %q", params["filename"], expectedName)
	}
	return nil
}
