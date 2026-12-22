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
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	startupTimeout = 15 * time.Second
	requestTimeout = 15 * time.Second
	sharePassword  = "smoke-password-2026"
)

var fixtures = []fixture{
	{path: "password-secret.txt", contents: []byte("password protected preview fixture\n")},
	{path: "nested/second.bin", contents: []byte("password protected second fixture\x00\xff")},
}

type fixture struct {
	path     string
	contents []byte
}

type shareMetadata struct {
	ID               string      `json:"id"`
	ShareID          string      `json:"shareId"`
	Name             string      `json:"name"`
	Type             string      `json:"type"`
	Text             string      `json:"text"`
	Content          string      `json:"content"`
	ItemCount        int         `json:"itemCount"`
	Files            []shareFile `json:"files"`
	PasswordRequired bool        `json:"passwordRequired"`
}

type shareFile struct {
	Name         string `json:"name"`
	RelativePath string `json:"relativePath"`
	Size         int64  `json:"size"`
	DownloadURL  string `json:"downloadURL"`
	PreviewURL   string `json:"previewURL"`
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "分享密码 smoke 失败：", err)
		os.Exit(1)
	}
	fmt.Println("分享密码 smoke 通过：未验证访问受阻、错误密码失败、正确密码解锁预览/下载/ZIP，且无密码分享仍可公开读取。")
}

func run() error {
	root, err := os.MkdirTemp("", "lanparcel-share-password-smoke-")
	if err != nil {
		return fmt.Errorf("创建临时目录：%w", err)
	}
	defer os.RemoveAll(root)

	shareDir := filepath.Join(root, "share")
	for _, item := range fixtures {
		fullPath := filepath.Join(shareDir, filepath.FromSlash(item.path))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return fmt.Errorf("创建测试文件目录 %q：%w", item.path, err)
		}
		if err := os.WriteFile(fullPath, item.contents, 0o644); err != nil {
			return fmt.Errorf("写入测试文件 %q：%w", item.path, err)
		}
	}

	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	binaryName := "lanparcel"
	if runtime.GOOS == "windows" {
		binaryName += ".exe"
	}
	binaryPath := filepath.Join(root, binaryName)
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

	paths := make([]string, 0, len(fixtures))
	for _, item := range fixtures {
		paths = append(paths, item.path)
	}

	passwordShareID, err := createShare(baseURL, token, paths, sharePassword)
	if err != nil {
		return fmt.Errorf("创建有密码分享：%w", err)
	}
	passwordClient, err := newClient(true)
	if err != nil {
		return err
	}
	if err := verifyShareIsProtected(passwordClient, baseURL, passwordShareID); err != nil {
		return fmt.Errorf("密码验证前：%w", err)
	}
	if err := rejectWrongPassword(passwordClient, baseURL, passwordShareID); err != nil {
		return err
	}
	if err := verifyShareIsProtected(passwordClient, baseURL, passwordShareID); err != nil {
		return fmt.Errorf("错误密码之后：%w", err)
	}
	if err := verifyPassword(passwordClient, baseURL, passwordShareID, sharePassword); err != nil {
		return err
	}
	lockedClient, err := newClient(true)
	if err != nil {
		return err
	}
	if err := verifyShareIsProtected(lockedClient, baseURL, passwordShareID); err != nil {
		return fmt.Errorf("没有解锁 cookie 的客户端：%w", err)
	}
	passwordMetadata, err := fetchMetadata(passwordClient, baseURL, passwordShareID)
	if err != nil {
		return fmt.Errorf("验证密码后读取元数据：%w", err)
	}
	if err := verifyMetadata(passwordMetadata, passwordShareID); err != nil {
		return err
	}
	if err := verifyFilePreviewAndDownload(passwordClient, baseURL, passwordMetadata); err != nil {
		return err
	}
	if err := verifyZIP(passwordClient, baseURL, passwordShareID); err != nil {
		return err
	}

	publicShareID, err := createShare(baseURL, token, paths, "")
	if err != nil {
		return fmt.Errorf("创建无密码分享：%w", err)
	}
	publicClient, err := newClient(true)
	if err != nil {
		return err
	}
	publicMetadata, err := fetchMetadata(publicClient, baseURL, publicShareID)
	if err != nil {
		return fmt.Errorf("公开读取无密码分享元数据：%w", err)
	}
	if err := verifyMetadata(publicMetadata, publicShareID); err != nil {
		return fmt.Errorf("无密码分享元数据：%w", err)
	}
	if err := verifyFilePreviewAndDownload(publicClient, baseURL, publicMetadata); err != nil {
		return fmt.Errorf("无密码分享公开读取：%w", err)
	}
	if err := verifyZIP(publicClient, baseURL, publicShareID); err != nil {
		return fmt.Errorf("无密码分享公开 ZIP：%w", err)
	}
	return nil
}

func findRepoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("获取当前工作目录：%w", err)
	}
	for {
		if fileExists(filepath.Join(dir, "go.mod")) && fileExists(filepath.Join(dir, "main.go")) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("找不到同时包含 go.mod 和 main.go 的仓库根目录")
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
		return "", "", nil, fmt.Errorf("捕获服务输出：%w", err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return "", "", nil, fmt.Errorf("启动 LanParcel：%w", err)
	}

	done := make(chan struct{})
	var processErr error
	go func() {
		processErr = cmd.Wait()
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

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			select {
			case <-done:
				return
			default:
			}
			_ = cmd.Process.Signal(os.Interrupt)
			shutdownTimer := time.NewTimer(5 * time.Second)
			defer shutdownTimer.Stop()
			select {
			case <-done:
			case <-shutdownTimer.C:
				_ = cmd.Process.Kill()
				<-done
			}
		})
	}

	startupTimer := time.NewTimer(startupTimeout)
	defer startupTimer.Stop()
	var address string
	select {
	case address = <-ready:
	case scanErr := <-scanDone:
		stop()
		return "", "", nil, fmt.Errorf("服务启动前已关闭输出（进程错误：%v；stderr：%s；输出错误：%v）", processErr, strings.TrimSpace(stderr.String()), scanErr)
	case <-done:
		return "", "", nil, fmt.Errorf("服务启动前已退出（进程错误：%v；stderr：%s）", processErr, strings.TrimSpace(stderr.String()))
	case <-startupTimer.C:
		stop()
		return "", "", nil, fmt.Errorf("服务在 %s 内未输出访问地址（stderr：%s）", startupTimeout, strings.TrimSpace(stderr.String()))
	}

	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "http" || parsed.Host == "" {
		stop()
		return "", "", nil, fmt.Errorf("服务输出了无效访问地址 %q：%v", address, err)
	}
	token := parsed.Query().Get("token")
	if token == "" {
		stop()
		return "", "", nil, errors.New("服务输出的访问地址缺少 token")
	}
	baseURL := parsed.Scheme + "://" + parsed.Host

	client := &http.Client{Timeout: time.Second}
	probeURL := baseURL + "/"
	probeTicker := time.NewTicker(50 * time.Millisecond)
	defer probeTicker.Stop()
	for {
		request, requestErr := http.NewRequest(http.MethodGet, probeURL, nil)
		if requestErr == nil {
			response, requestErr := client.Do(request)
			if requestErr == nil {
				_ = response.Body.Close()
				return baseURL, token, stop, nil
			}
		}
		select {
		case <-done:
			return "", "", nil, fmt.Errorf("服务在 HTTP 就绪前已退出（进程错误：%v；stderr：%s）", processErr, strings.TrimSpace(stderr.String()))
		case <-startupTimer.C:
			stop()
			return "", "", nil, fmt.Errorf("服务在 %s 内未能通过 HTTP 就绪检查（stderr：%s）", startupTimeout, strings.TrimSpace(stderr.String()))
		case <-probeTicker.C:
		}
	}
}

func newClient(withJar bool) (*http.Client, error) {
	client := &http.Client{Timeout: requestTimeout}
	if withJar {
		jar, err := cookiejar.New(nil)
		if err != nil {
			return nil, fmt.Errorf("创建 HTTP cookie jar：%w", err)
		}
		client.Jar = jar
	}
	return client, nil
}

func createShare(baseURL, token string, paths []string, password string) (string, error) {
	client, err := newClient(false)
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(struct {
		Paths    []string `json:"paths"`
		Password string   `json:"password,omitempty"`
	}{Paths: paths, Password: password})
	if err != nil {
		return "", fmt.Errorf("编码创建分享请求：%w", err)
	}
	response, err := doRequest(client, http.MethodPost, baseURL+"/api/share-links", body, "application/json", token)
	if err != nil {
		return "", fmt.Errorf("请求创建分享：%w", err)
	}
	if response.status != http.StatusCreated {
		return "", fmt.Errorf("创建分享返回 HTTP %d：%s", response.status, strings.TrimSpace(string(response.body)))
	}
	var result shareMetadata
	if err := json.Unmarshal(response.body, &result); err != nil {
		return "", fmt.Errorf("解析创建分享响应：%w；响应=%s", err, response.body)
	}
	id := result.ShareID
	if id == "" {
		id = result.ID
	}
	if id == "" {
		return "", errors.New("创建分享响应缺少 id/shareId")
	}
	return id, nil
}

func verifyShareIsProtected(client *http.Client, baseURL, shareID string) error {
	basePath := publicSharePath(baseURL, shareID)
	for _, target := range []struct {
		name string
		path string
	}{
		{name: "公开分享元数据", path: basePath},
		{name: "分享 API 别名元数据", path: strings.TrimRight(baseURL, "/") + "/api/share/" + url.PathEscape(shareID)},
	} {
		metadata, err := doRequest(client, http.MethodGet, target.path, nil, "", "")
		if err != nil {
			return fmt.Errorf("读取未验证%s：%w", target.name, err)
		}
		if metadata.status != http.StatusUnauthorized {
			return fmt.Errorf("未验证%s应返回 HTTP %d，实际 HTTP %d：%s", target.name, http.StatusUnauthorized, metadata.status, strings.TrimSpace(string(metadata.body)))
		}
		var response shareMetadata
		if err := json.Unmarshal(metadata.body, &response); err != nil {
			return fmt.Errorf("解析未验证%s：%w；响应=%s", target.name, err, metadata.body)
		}
		if !response.PasswordRequired || !metadataIsRedacted(metadata.body) {
			return fmt.Errorf("未验证%s没有明确要求密码或仍暴露分享内容：%s", target.name, metadata.body)
		}
		if err := assertResponseDoesNotLeak(metadata.body); err != nil {
			return fmt.Errorf("未验证%s：%w", target.name, err)
		}
	}

	for _, target := range []struct {
		name string
		path string
	}{
		{name: "预览", path: basePath + "/preview/0"},
		{name: "下载", path: basePath + "/download/0"},
		{name: "ZIP", path: basePath + "/zip"},
	} {
		response, err := doRequest(client, http.MethodGet, target.path, nil, "", "")
		if err != nil {
			return fmt.Errorf("读取未验证%s：%w", target.name, err)
		}
		if response.status != http.StatusUnauthorized {
			return fmt.Errorf("未验证%s应返回 HTTP %d，实际 HTTP %d：%s", target.name, http.StatusUnauthorized, response.status, strings.TrimSpace(string(response.body)))
		}
		if err := assertResponseDoesNotLeak(response.body); err != nil {
			return fmt.Errorf("未验证%s：%w", target.name, err)
		}
		if target.name == "ZIP" && strings.HasPrefix(response.header.Get("Content-Type"), "application/zip") {
			return errors.New("未验证 ZIP 响应仍声明为 ZIP")
		}
	}
	return nil
}

func rejectWrongPassword(client *http.Client, baseURL, shareID string) error {
	body, err := json.Marshal(struct {
		Password string `json:"password"`
	}{Password: "definitely-wrong-password"})
	if err != nil {
		return fmt.Errorf("编码错误密码请求：%w", err)
	}
	response, err := doRequest(client, http.MethodPost, publicSharePath(baseURL, shareID)+"/verify-password", body, "application/json", "")
	if err != nil {
		return fmt.Errorf("提交错误密码：%w", err)
	}
	if response.status < http.StatusBadRequest || response.status >= http.StatusInternalServerError {
		return fmt.Errorf("错误密码应明确返回 4xx，实际 HTTP %d：%s", response.status, strings.TrimSpace(string(response.body)))
	}
	if len(bytes.TrimSpace(response.body)) == 0 {
		return errors.New("错误密码响应没有提供失败信息")
	}
	return nil
}

func verifyPassword(client *http.Client, baseURL, shareID, password string) error {
	body, err := json.Marshal(struct {
		Password string `json:"password"`
	}{Password: password})
	if err != nil {
		return fmt.Errorf("编码密码验证请求：%w", err)
	}
	response, err := doRequest(client, http.MethodPost, publicSharePath(baseURL, shareID)+"/verify-password", body, "application/json", "")
	if err != nil {
		return fmt.Errorf("提交正确密码：%w", err)
	}
	if !isSuccessful(response.status) {
		return fmt.Errorf("正确密码未能解锁分享：HTTP %d，%s", response.status, strings.TrimSpace(string(response.body)))
	}
	return nil
}

func fetchMetadata(client *http.Client, baseURL, shareID string) (shareMetadata, error) {
	response, err := doRequest(client, http.MethodGet, publicSharePath(baseURL, shareID), nil, "", "")
	if err != nil {
		return shareMetadata{}, err
	}
	if response.status != http.StatusOK {
		return shareMetadata{}, fmt.Errorf("读取分享元数据返回 HTTP %d：%s", response.status, strings.TrimSpace(string(response.body)))
	}
	var metadata shareMetadata
	if err := json.Unmarshal(response.body, &metadata); err != nil {
		return shareMetadata{}, fmt.Errorf("解析分享元数据：%w；响应=%s", err, response.body)
	}
	return metadata, nil
}

func verifyMetadata(metadata shareMetadata, shareID string) error {
	id := metadata.ShareID
	if id == "" {
		id = metadata.ID
	}
	if id != shareID || metadata.ItemCount != len(fixtures) || len(metadata.Files) != len(fixtures) {
		return fmt.Errorf("分享元数据与 fixture 不匹配：id=%q count=%d files=%d", id, metadata.ItemCount, len(metadata.Files))
	}
	for _, item := range fixtures {
		matched := false
		for _, file := range metadata.Files {
			if file.RelativePath == item.path || file.Name == filepath.Base(item.path) {
				if file.Size != int64(len(item.contents)) || file.DownloadURL == "" {
					return fmt.Errorf("文件元数据不匹配：path=%q file=%+v", item.path, file)
				}
				if item.path == "password-secret.txt" && file.PreviewURL == "" {
					return errors.New("文本文件元数据缺少预览 URL")
				}
				matched = true
				break
			}
		}
		if !matched {
			return fmt.Errorf("元数据缺少分享文件 %q：%+v", item.path, metadata.Files)
		}
	}
	return nil
}

func verifyFilePreviewAndDownload(client *http.Client, baseURL string, metadata shareMetadata) error {
	filesByPath := make(map[string]shareFile, len(metadata.Files))
	for _, file := range metadata.Files {
		filesByPath[file.RelativePath] = file
		if file.RelativePath == "" {
			filesByPath[file.Name] = file
		}
	}
	for _, item := range fixtures {
		file, ok := filesByPath[item.path]
		if !ok {
			file, ok = filesByPath[filepath.Base(item.path)]
		}
		if !ok {
			return fmt.Errorf("找不到文件 %q 的公开 URL", item.path)
		}
		if item.path == "password-secret.txt" {
			preview, err := doRequest(client, http.MethodGet, absoluteURL(baseURL, file.PreviewURL), nil, "", "")
			if err != nil {
				return fmt.Errorf("读取 %q 预览：%w", item.path, err)
			}
			if preview.status != http.StatusOK || !bytes.Equal(preview.body, item.contents) {
				return fmt.Errorf("预览内容不匹配：HTTP %d，body=%q", preview.status, preview.body)
			}
		}
		download, err := doRequest(client, http.MethodGet, absoluteURL(baseURL, file.DownloadURL), nil, "", "")
		if err != nil {
			return fmt.Errorf("下载 %q：%w", item.path, err)
		}
		if download.status != http.StatusOK || !bytes.Equal(download.body, item.contents) {
			return fmt.Errorf("下载内容不匹配：path=%q HTTP %d body=%q", item.path, download.status, download.body)
		}
	}
	return nil
}

func verifyZIP(client *http.Client, baseURL, shareID string) error {
	response, err := doRequest(client, http.MethodGet, publicSharePath(baseURL, shareID)+"/zip", nil, "", "")
	if err != nil {
		return fmt.Errorf("读取 ZIP：%w", err)
	}
	if response.status != http.StatusOK || !strings.HasPrefix(response.header.Get("Content-Type"), "application/zip") {
		return fmt.Errorf("ZIP 响应无效：HTTP %d Content-Type=%q", response.status, response.header.Get("Content-Type"))
	}
	archive, err := zip.NewReader(bytes.NewReader(response.body), int64(len(response.body)))
	if err != nil {
		return fmt.Errorf("解析 ZIP：%w", err)
	}
	entries := make(map[string][]byte, len(archive.File))
	for _, file := range archive.File {
		reader, err := file.Open()
		if err != nil {
			return fmt.Errorf("打开 ZIP 条目 %q：%w", file.Name, err)
		}
		contents, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil {
			return fmt.Errorf("读取 ZIP 条目 %q：%w", file.Name, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("关闭 ZIP 条目 %q：%w", file.Name, closeErr)
		}
		entries[filepath.ToSlash(file.Name)] = contents
	}
	for _, item := range fixtures {
		if !bytes.Equal(entries[item.path], item.contents) {
			return fmt.Errorf("ZIP 条目 %q 内容不匹配：%q", item.path, entries[item.path])
		}
	}
	return nil
}

func metadataIsRedacted(body []byte) bool {
	var metadata shareMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		return false
	}
	return metadata.Name == "" && metadata.Type == "" && metadata.Text == "" && metadata.Content == "" && metadata.ItemCount == 0 && len(metadata.Files) == 0
}

func assertResponseDoesNotLeak(body []byte) error {
	for _, item := range fixtures {
		if bytes.Contains(body, item.contents) || bytes.Contains(body, []byte(filepath.Base(item.path))) || bytes.Contains(body, []byte(item.path)) {
			return errors.New("响应包含受保护文件的名称或内容")
		}
	}
	return nil
}

func doRequest(client *http.Client, method, target string, body []byte, contentType, token string) (responseData, error) {
	request, err := http.NewRequest(method, target, bytes.NewReader(body))
	if err != nil {
		return responseData{}, fmt.Errorf("构造 HTTP 请求：%w", err)
	}
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if token != "" {
		request.Header.Set("X-Lanparcel-Token", token)
	}
	response, err := client.Do(request)
	if err != nil {
		return responseData{}, err
	}
	defer response.Body.Close()
	contents, err := io.ReadAll(response.Body)
	if err != nil {
		return responseData{}, fmt.Errorf("读取 HTTP 响应：%w", err)
	}
	return responseData{status: response.StatusCode, header: response.Header.Clone(), body: contents}, nil
}

type responseData struct {
	status int
	header http.Header
	body   []byte
}

func publicSharePath(baseURL, shareID string) string {
	return strings.TrimRight(baseURL, "/") + "/api/public-share/" + url.PathEscape(shareID)
}

func absoluteURL(baseURL, route string) string {
	parsed, err := url.Parse(route)
	if err != nil {
		return strings.TrimRight(baseURL, "/") + "/"
	}
	if parsed.IsAbs() {
		return parsed.String()
	}
	return strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(parsed.String(), "/")
}

func isSuccessful(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices
}
