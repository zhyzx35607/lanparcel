package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/base64"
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
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	startupTimeout = 15 * time.Second
	requestTimeout = 15 * time.Second
	previewLimit   = 256 << 10
)

const (
	pngBase64  = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNgYGBgAAAABAAE3w=="
	jpegBase64 = "/9j/4AAQSkZJRgABAQAAAQABAAD/2wBDAP//////////////////////////////////////////////////////////////////////////////////////2wBDAf//////////////////////////////////////////////////////////////////////////////////////wAARCAABAAEDASIAAhEBAxEB/8QAFQABAQAAAAAAAAAAAAAAAAAAAAf/xAAUEAEAAAAAAAAAAAAAAAAAAAAA/9oADAMBAAIQAxAAAAH/AP/EABQQAQAAAAAAAAAAAAAAAAAAABD/2gAIAQEAAQUCf//EABQRAQAAAAAAAAAAAAAAAAAAABD/2gAIAQMBAT8Bf//EABQRAQAAAAAAAAAAAAAAAAAAABD/2gAIAQIBAT8Bf//EABQQAQAAAAAAAAAAAAAAAAAAABD/2gAIAQEABj8Cf//Z"
)

type fixture struct {
	relativePath string
	contents     []byte
}

var fixturePaths = []string{
	"中文说明.txt",
	"literal-script.txt",
	"README.md",
	"数据.csv",
	"服务.log",
	"像素.png",
	"像素.jpg",
	"页面.html",
	"超长文本.txt",
}

var requestPaths = []string{
	"中文说明.txt",
	"literal-script.txt",
	"README.md",
	"数据.csv",
	"服务.log",
	"像素.png",
	"像素.jpg",
	"页面.html",
	"超长文本.txt",
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "文件预览 smoke 失败：", err)
		os.Exit(1)
	}
	fmt.Println("文件预览 smoke 通过：元数据、文本/图片预览、截断、完整下载和选中 ZIP 均已验证。")
}

func run() error {
	if len(fixturePaths) != len(requestPaths) {
		return fmt.Errorf("fixture 与请求路径数量不一致：%d != %d", len(fixturePaths), len(requestPaths))
	}
	fixtures, err := makeFixtures()
	if err != nil {
		return err
	}
	for index := range fixtures {
		if fixtures[index].relativePath != requestPaths[index] {
			return fmt.Errorf("第 %d 个 fixture 与请求路径不一致：%q != %q", index, fixtures[index].relativePath, requestPaths[index])
		}
	}

	repoRoot, err := findRepoRoot()
	if err != nil {
		return err
	}
	tempRoot, err := os.MkdirTemp("", "lanparcel-file-preview-smoke-")
	if err != nil {
		return fmt.Errorf("创建临时目录：%w", err)
	}
	defer os.RemoveAll(tempRoot)

	shareDir := filepath.Join(tempRoot, "share")
	for _, item := range fixtures {
		fullPath := filepath.Join(shareDir, filepath.FromSlash(item.relativePath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
			return fmt.Errorf("创建测试目录 %q：%w", filepath.Dir(item.relativePath), err)
		}
		if err := os.WriteFile(fullPath, item.contents, 0o644); err != nil {
			return fmt.Errorf("写入测试文件 %q：%w", item.relativePath, err)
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
	shareID, err := createShare(client, baseURL, token)
	if err != nil {
		return err
	}
	metadata, err := fetchMetadata(client, baseURL, shareID)
	if err != nil {
		return err
	}
	if err := verifyMetadata(metadata, shareID, fixtures); err != nil {
		return err
	}
	if err := verifyPreviews(client, baseURL, metadata, fixtures); err != nil {
		return err
	}
	if err := verifyDownloads(client, baseURL, metadata, fixtures); err != nil {
		return err
	}
	if err := verifyUnsupportedPreview(client, baseURL, shareID, len(fixtures)-2); err != nil {
		return err
	}
	if err := verifySelectedZIP(client, baseURL, shareID, metadata, fixtures); err != nil {
		return err
	}
	return nil
}

func makeFixtures() ([]fixture, error) {
	png, err := base64.StdEncoding.DecodeString(pngBase64)
	if err != nil {
		return nil, fmt.Errorf("解码 PNG fixture：%w", err)
	}
	jpeg, err := base64.StdEncoding.DecodeString(jpegBase64)
	if err != nil {
		return nil, fmt.Errorf("解码 JPEG fixture：%w", err)
	}
	longText := append(bytes.Repeat([]byte("a"), previewLimit-1), []byte("中文结尾")...)
	contents := [][]byte{
		[]byte("中文说明文件。\n第二行用于验证 UTF-8。\n"),
		[]byte("<script>alert('literal text')</script>\n<div>这仍然是纯文本。</div>\n"),
		[]byte("# Markdown 标题\n\n<script>不应执行</script>\n"),
		[]byte("姓名,备注\r\n小明,\"<script>alert('csv')</script>\"\r\n"),
		[]byte("2026-12-22 INFO 服务启动\nWARN <b>日志仍是纯文本</b>\n"),
		png,
		jpeg,
		[]byte("<html><body>不支持预览</body></html>\n"),
		longText,
	}
	if len(contents) != len(fixturePaths) {
		return nil, fmt.Errorf("fixture 内容数量不一致：%d != %d", len(contents), len(fixturePaths))
	}
	fixtures := make([]fixture, len(fixturePaths))
	for index, path := range fixturePaths {
		fixtures[index] = fixture{relativePath: path, contents: contents[index]}
	}
	return fixtures, nil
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
	case address := <-ready:
		parsed, err := url.Parse(address)
		if err != nil || parsed.Scheme == "" || parsed.Host == "" {
			stop()
			return "", "", nil, fmt.Errorf("服务输出的访问地址无效：%q（%v）", address, err)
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

type publicShareMetadata struct {
	ShareID string `json:"shareId"`
	Files   []struct {
		Name         string `json:"name"`
		RelativePath string `json:"relativePath"`
		Size         int64  `json:"size"`
		DownloadURL  string `json:"downloadURL"`
		PreviewURL   string `json:"previewURL"`
	} `json:"files"`
}

func createShare(client *http.Client, baseURL, token string) (string, error) {
	requestBody, err := json.Marshal(struct {
		Paths          []string `json:"paths"`
		ShareExpiresIn string   `json:"shareExpiresIn"`
	}{Paths: requestPaths, ShareExpiresIn: "never"})
	if err != nil {
		return "", fmt.Errorf("编码分享请求：%w", err)
	}
	request, err := http.NewRequest(http.MethodPost, baseURL+"/api/share-links", bytes.NewReader(requestBody))
	if err != nil {
		return "", fmt.Errorf("创建分享请求：%w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Lanparcel-Token", token)
	status, _, body, err := doRequest(client, request, token)
	if err != nil {
		return "", fmt.Errorf("创建分享链接：%w", err)
	}
	if status != http.StatusCreated {
		return "", fmt.Errorf("创建分享链接返回 HTTP %d：%s", status, strings.TrimSpace(string(body)))
	}
	var response struct {
		ShareID string `json:"shareId"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return "", fmt.Errorf("解析分享响应：%w", err)
	}
	if response.ShareID == "" {
		return "", errors.New("分享响应缺少 shareId")
	}
	return response.ShareID, nil
}

func fetchMetadata(client *http.Client, baseURL, shareID string) (publicShareMetadata, error) {
	requestURL := baseURL + "/api/public-share/" + url.PathEscape(shareID)
	request, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return publicShareMetadata{}, fmt.Errorf("创建分享元数据请求：%w", err)
	}
	status, _, body, err := doRequest(client, request, "")
	if err != nil {
		return publicShareMetadata{}, fmt.Errorf("读取分享元数据：%w", err)
	}
	if status != http.StatusOK {
		return publicShareMetadata{}, fmt.Errorf("读取分享元数据返回 HTTP %d：%s", status, strings.TrimSpace(string(body)))
	}
	var metadata publicShareMetadata
	if err := json.Unmarshal(body, &metadata); err != nil {
		return publicShareMetadata{}, fmt.Errorf("解析分享元数据：%w", err)
	}
	return metadata, nil
}

func verifyMetadata(metadata publicShareMetadata, shareID string, fixtures []fixture) error {
	if metadata.ShareID != shareID {
		return fmt.Errorf("元数据 shareId 不匹配：%q != %q", metadata.ShareID, shareID)
	}
	if len(metadata.Files) != len(fixtures) {
		return fmt.Errorf("元数据文件数量错误：%d != %d", len(metadata.Files), len(fixtures))
	}
	for index, file := range metadata.Files {
		fixture := fixtures[index]
		if file.Name != fixture.relativePath || file.RelativePath != fixture.relativePath {
			return fmt.Errorf("元数据第 %d 个文件顺序或名称错误：got name=%q relativePath=%q want=%q", index, file.Name, file.RelativePath, fixture.relativePath)
		}
		if file.Size != int64(len(fixture.contents)) {
			return fmt.Errorf("元数据文件 %q 大小错误：%d != %d", fixture.relativePath, file.Size, len(fixture.contents))
		}
		wantDownloadURL := "/api/public-share/" + shareID + "/download/" + strconv.Itoa(index)
		if file.DownloadURL != wantDownloadURL {
			return fmt.Errorf("元数据文件 %q downloadURL 错误：%q != %q", fixture.relativePath, file.DownloadURL, wantDownloadURL)
		}
		wantPreviewURL := "/api/public-share/" + shareID + "/preview/" + strconv.Itoa(index)
		if index == 7 {
			if file.PreviewURL != "" {
				return fmt.Errorf("不支持的文件 %q 不应有 previewURL：%q", fixture.relativePath, file.PreviewURL)
			}
		} else if file.PreviewURL != wantPreviewURL {
			return fmt.Errorf("元数据文件 %q previewURL 错误：%q != %q", fixture.relativePath, file.PreviewURL, wantPreviewURL)
		}
	}
	return nil
}

func verifyPreviews(client *http.Client, baseURL string, metadata publicShareMetadata, fixtures []fixture) error {
	for index := range fixtures {
		if index == 7 {
			continue
		}
		requestURL := baseURL + metadata.Files[index].PreviewURL
		request, err := http.NewRequest(http.MethodGet, requestURL, nil)
		if err != nil {
			return fmt.Errorf("创建 %q 预览请求：%w", fixtures[index].relativePath, err)
		}
		status, headers, body, err := doRequest(client, request, "")
		if err != nil {
			return fmt.Errorf("读取 %q 预览：%w", fixtures[index].relativePath, err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("读取 %q 预览返回 HTTP %d：%s", fixtures[index].relativePath, status, strings.TrimSpace(string(body)))
		}
		if headers.Get("X-Content-Type-Options") != "nosniff" {
			return fmt.Errorf("预览 %q 缺少 nosniff：%q", fixtures[index].relativePath, headers.Get("X-Content-Type-Options"))
		}
		if err := verifyInlineDisposition(headers, filepath.Base(fixtures[index].relativePath)); err != nil {
			return fmt.Errorf("预览 %q：%w", fixtures[index].relativePath, err)
		}

		switch index {
		case 0, 1, 2, 3, 4:
			if headers.Get("Content-Type") != "text/plain; charset=utf-8" {
				return fmt.Errorf("文本预览 %q Content-Type 错误：%q", fixtures[index].relativePath, headers.Get("Content-Type"))
			}
			if !bytes.Equal(body, fixtures[index].contents) {
				return fmt.Errorf("文本预览 %q 未保持原始字节", fixtures[index].relativePath)
			}
			if headers.Get("X-Preview-Truncated") != "" {
				return fmt.Errorf("短文本预览 %q 不应被标记为截断", fixtures[index].relativePath)
			}
		case 5:
			if headers.Get("Content-Type") != "image/png" || !bytes.Equal(body, fixtures[index].contents) {
				return fmt.Errorf("PNG 预览响应错误：Content-Type=%q，字节数=%d", headers.Get("Content-Type"), len(body))
			}
		case 6:
			if headers.Get("Content-Type") != "image/jpeg" || !bytes.Equal(body, fixtures[index].contents) {
				return fmt.Errorf("JPEG 预览响应错误：Content-Type=%q，字节数=%d", headers.Get("Content-Type"), len(body))
			}
		case 8:
			want := bytes.Repeat([]byte("a"), previewLimit-1)
			if headers.Get("Content-Type") != "text/plain; charset=utf-8" {
				return fmt.Errorf("长文本预览 Content-Type 错误：%q", headers.Get("Content-Type"))
			}
			if headers.Get("X-Preview-Truncated") != "true" {
				return fmt.Errorf("长文本预览缺少 X-Preview-Truncated=true")
			}
			if len(body) > previewLimit || !utf8.Valid(body) || !bytes.Equal(body, want) || strings.HasSuffix(string(body), "中") {
				return fmt.Errorf("长文本预览截断错误：长度=%d，UTF-8=%t，末尾=%q", len(body), utf8.Valid(body), string(body[maxInt(0, len(body)-12):]))
			}
		}
	}
	return nil
}

func verifyDownloads(client *http.Client, baseURL string, metadata publicShareMetadata, fixtures []fixture) error {
	for index, item := range fixtures {
		requestURL := baseURL + metadata.Files[index].DownloadURL
		request, err := http.NewRequest(http.MethodGet, requestURL, nil)
		if err != nil {
			return fmt.Errorf("创建 %q 下载请求：%w", item.relativePath, err)
		}
		status, headers, body, err := doRequest(client, request, "")
		if err != nil {
			return fmt.Errorf("下载 %q：%w", item.relativePath, err)
		}
		if status != http.StatusOK {
			return fmt.Errorf("下载 %q 返回 HTTP %d：%s", item.relativePath, status, strings.TrimSpace(string(body)))
		}
		if err := verifyDisposition(headers, "attachment", filepath.Base(item.relativePath)); err != nil {
			return fmt.Errorf("下载 %q：%w", item.relativePath, err)
		}
		if !bytes.Equal(body, item.contents) {
			return fmt.Errorf("下载 %q 未保持完整源文件", item.relativePath)
		}
	}
	return nil
}

func verifyUnsupportedPreview(client *http.Client, baseURL, shareID string, index int) error {
	requestURL := baseURL + "/api/public-share/" + url.PathEscape(shareID) + "/preview/" + strconv.Itoa(index)
	request, err := http.NewRequest(http.MethodGet, requestURL, nil)
	if err != nil {
		return fmt.Errorf("创建不支持预览请求：%w", err)
	}
	status, _, body, err := doRequest(client, request, "")
	if err != nil {
		return fmt.Errorf("读取不支持预览文件：%w", err)
	}
	if status != http.StatusNotFound {
		return fmt.Errorf("不支持的预览应返回 HTTP 404，实际为 HTTP %d：%s", status, strings.TrimSpace(string(body)))
	}
	return nil
}

func verifySelectedZIP(client *http.Client, baseURL, shareID string, metadata publicShareMetadata, fixtures []fixture) error {
	selectedIndices := []int{0, 5, 6}
	requestBody, err := json.Marshal(struct {
		Indices []int  `json:"indices"`
		Name    string `json:"name"`
	}{Indices: selectedIndices, Name: "选中文件"})
	if err != nil {
		return fmt.Errorf("编码选中 ZIP 请求：%w", err)
	}
	requestURL := baseURL + "/api/public-share/" + url.PathEscape(shareID) + "/zip"
	request, err := http.NewRequest(http.MethodPost, requestURL, bytes.NewReader(requestBody))
	if err != nil {
		return fmt.Errorf("创建选中 ZIP 请求：%w", err)
	}
	request.Header.Set("Content-Type", "application/json")
	status, headers, body, err := doRequest(client, request, "")
	if err != nil {
		return fmt.Errorf("下载选中 ZIP：%w", err)
	}
	if status != http.StatusOK {
		return fmt.Errorf("选中 ZIP 返回 HTTP %d：%s", status, strings.TrimSpace(string(body)))
	}
	if headers.Get("Content-Type") != "application/zip" {
		return fmt.Errorf("选中 ZIP Content-Type 错误：%q", headers.Get("Content-Type"))
	}
	if err := verifyDisposition(headers, "attachment", "选中文件.zip"); err != nil {
		return fmt.Errorf("选中 ZIP：%w", err)
	}
	archive, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return fmt.Errorf("选中 ZIP 无效：%w", err)
	}
	if len(archive.File) != len(selectedIndices) {
		return fmt.Errorf("选中 ZIP 文件数错误：%d != %d", len(archive.File), len(selectedIndices))
	}
	matched := make([]bool, len(selectedIndices))
	for _, entry := range archive.File {
		matchedIndex := -1
		for selectedIndex, fixtureIndex := range selectedIndices {
			if !matched[selectedIndex] && entry.Name == fixtures[fixtureIndex].relativePath {
				matchedIndex = selectedIndex
				break
			}
		}
		if matchedIndex < 0 {
			return fmt.Errorf("选中 ZIP 包含未选择文件：%q", entry.Name)
		}
		matched[matchedIndex] = true
		reader, err := entry.Open()
		if err != nil {
			return fmt.Errorf("打开选中 ZIP 项 %q：%w", entry.Name, err)
		}
		contents, readErr := io.ReadAll(reader)
		closeErr := reader.Close()
		if readErr != nil {
			return fmt.Errorf("读取选中 ZIP 项 %q：%w", entry.Name, readErr)
		}
		if closeErr != nil {
			return fmt.Errorf("关闭选中 ZIP 项 %q：%w", entry.Name, closeErr)
		}
		if !bytes.Equal(contents, fixtures[selectedIndices[matchedIndex]].contents) {
			return fmt.Errorf("选中 ZIP 项 %q 内容不匹配", entry.Name)
		}
	}
	for index, ok := range matched {
		if !ok {
			return fmt.Errorf("选中 ZIP 缺少索引 %d 对应文件 %q", selectedIndices[index], metadata.Files[selectedIndices[index]].Name)
		}
	}
	return nil
}

func verifyInlineDisposition(headers http.Header, expectedName string) error {
	disposition, params, err := mime.ParseMediaType(headers.Get("Content-Disposition"))
	if err != nil {
		return fmt.Errorf("解析 Content-Disposition 失败：%w", err)
	}
	if disposition != "inline" || params["filename"] != expectedName {
		return fmt.Errorf("Content-Disposition 错误：%q", headers.Get("Content-Disposition"))
	}
	return nil
}

func verifyDisposition(headers http.Header, expectedDisposition, expectedName string) error {
	disposition, params, err := mime.ParseMediaType(headers.Get("Content-Disposition"))
	if err != nil {
		return fmt.Errorf("解析 Content-Disposition 失败：%w", err)
	}
	if disposition != expectedDisposition || params["filename"] != expectedName {
		return fmt.Errorf("Content-Disposition 错误：%q", headers.Get("Content-Disposition"))
	}
	return nil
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

func maxInt(first, second int) int {
	if first > second {
		return first
	}
	return second
}
