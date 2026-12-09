package e2e

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestTransferE2E builds and starts the real executable, then exercises its HTTP API.
func TestTransferE2E(t *testing.T) {
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../.."))
	work := t.TempDir()
	share := filepath.Join(work, "share")
	if err := os.MkdirAll(filepath.Join(share, "资料"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share, "重复.txt"), []byte("电脑原文件"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share, "资料", "子目录文件.txt"), []byte("目录内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "目录外机密.txt"), []byte("不得读取"), 0o644); err != nil {
		t.Fatal(err)
	}
	largeSource := filepath.Join(work, "大文件源.bin")
	largeFile, err := os.Create(largeSource)
	if err != nil {
		t.Fatal(err)
	}
	const largeSize = 5 << 20
	if _, err := io.CopyN(largeFile, &repeatingReader{pattern: []byte("lanparcel-streaming-test-block-")}, largeSize); err != nil {
		t.Fatal(err)
	}
	if err := largeFile.Close(); err != nil {
		t.Fatal(err)
	}

	binary := filepath.Join(work, "lanparcel")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.Command("go", "build", "-o", binary, ".")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("构建真实命令行程序失败：%v\n%s", err, output)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "serve", "--dir", share, "--port", "0")
	output := &capturedOutput{notify: make(chan struct{}, 1)}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动命令行程序失败：%v", err)
	}
	processDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(processDone)
	}()
	t.Cleanup(func() {
		cancel()
		<-processDone
	})

	base, err := waitForURL(t, ctx, processDone, output)
	if err != nil {
		t.Fatalf("等待服务地址失败：%v\n程序输出：%s", err, output.String())
	}
	client := &http.Client{Timeout: 15 * time.Second}
	withoutToken := *base
	withoutToken.RawQuery = ""
	if response, requestErr := client.Get(apiURL(&withoutToken, "/api/list", nil)); requestErr != nil {
		t.Fatalf("验证访问口令时请求失败：%v", requestErr)
	} else {
		response.Body.Close()
		if response.StatusCode == http.StatusOK {
			t.Fatal("没有访问口令也能浏览分享目录")
		}
	}
	if _, pathErr := getFile(client, base, "../目录外机密.txt"); pathErr == nil {
		t.Fatal("通过目录穿越读取了分享目录之外的文件")
	}

	rootEntries := listDirectory(t, client, base, "")
	if !hasEntry(rootEntries, "资料", true) || !hasEntry(rootEntries, "重复.txt", false) {
		t.Fatalf("根目录没有返回预置文件和子目录：%+v", rootEntries)
	}
	childEntries := listDirectory(t, client, base, "资料")
	if !hasEntry(childEntries, "子目录文件.txt", false) {
		t.Fatalf("子目录浏览失败：%+v", childEntries)
	}

	// Upload two files in one multipart request, including a name already on disk.
	uploadFiles(t, client, base, "", map[string][]byte{
		"重复.txt":   []byte("手机上传的新文件"),
		"手机照片.jpg": []byte("照片字节内容"),
	})
	if got := downloadFile(t, client, base, "重复.txt"); string(got) != "电脑原文件" {
		t.Fatalf("重名上传覆盖了原文件：%q", got)
	}
	if got := downloadFile(t, client, base, "手机照片.jpg"); string(got) != "照片字节内容" {
		t.Fatalf("上传文件内容不匹配：%q", got)
	}
	uploadFileStream(t, client, base, "", "大文件.bin", largeSource)
	assertDownloadMatches(t, client, base, "大文件.bin", largeSource)

	rootEntries = listDirectory(t, client, base, "")
	var renamedPath string
	for _, entry := range rootEntries {
		if entry.IsDir || entry.Name == "重复.txt" || entry.Name == "手机照片.jpg" {
			continue
		}
		contents, downloadErr := getFile(client, base, entry.Path)
		if downloadErr == nil && string(contents) == "手机上传的新文件" {
			renamedPath = entry.Path
			break
		}
	}
	if renamedPath == "" {
		t.Fatalf("重名上传没有保留为另一个文件：%+v", rootEntries)
	}

	zipContents := downloadZip(t, client, base, []string{"重复.txt", "手机照片.jpg", "资料/子目录文件.txt", renamedPath})
	wantZip := map[string]string{
		"重复.txt":       "电脑原文件",
		"手机照片.jpg":     "照片字节内容",
		"资料/子目录文件.txt": "目录内容",
		renamedPath:    "手机上传的新文件",
	}
	for name, want := range wantZip {
		if got, exists := zipContents[name]; !exists || got != want {
			t.Fatalf("ZIP 条目 %q 内容错误：存在=%v，内容=%q", name, exists, got)
		}
	}
}

type entry struct {
	Name  string `json:"name"`
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
}

type listResponse struct {
	Entries []entry `json:"entries"`
}

func listDirectory(t *testing.T, client *http.Client, base *url.URL, path string) []entry {
	t.Helper()
	requestURL := apiURL(base, "/api/list", url.Values{"path": []string{path}})
	response, err := client.Get(requestURL)
	if err != nil {
		t.Fatalf("浏览目录 %q 失败：%v", path, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("浏览目录 %q 返回 %s：%s", path, response.Status, body)
	}
	var result listResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("解析目录 %q 响应失败：%v", path, err)
	}
	return result.Entries
}

func hasEntry(entries []entry, name string, directory bool) bool {
	for _, item := range entries {
		if item.Name == name && item.IsDir == directory {
			return true
		}
	}
	return false
}

func uploadFiles(t *testing.T, client *http.Client, base *url.URL, directory string, files map[string][]byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, contents := range files {
		part, err := writer.CreateFormFile("files", name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(contents); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	u := apiURL(base, "/api/upload", url.Values{"path": []string{directory}})
	request, err := http.NewRequest(http.MethodPost, u, &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("上传文件失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		result, _ := io.ReadAll(response.Body)
		t.Fatalf("上传文件返回 %s：%s", response.Status, result)
	}
}

func downloadFile(t *testing.T, client *http.Client, base *url.URL, path string) []byte {
	t.Helper()
	contents, err := getFile(client, base, path)
	if err != nil {
		t.Fatalf("下载文件 %q 失败：%v", path, err)
	}
	return contents
}

func getFile(client *http.Client, base *url.URL, path string) ([]byte, error) {
	response, err := client.Get(apiURL(base, "/api/download", url.Values{"path": []string{path}}))
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", response.Status)
	}
	return io.ReadAll(response.Body)
}

func downloadZip(t *testing.T, client *http.Client, base *url.URL, paths []string) map[string]string {
	t.Helper()
	form := make(url.Values)
	for _, path := range paths {
		form.Add("path", path)
	}
	request, err := http.NewRequest(http.MethodPost, apiURL(base, "/api/zip", nil), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("打包下载失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("打包下载返回 %s：%s", response.Status, body)
	}
	archive, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读取 ZIP 响应失败：%v", err)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatalf("响应不是有效 ZIP：%v", err)
	}
	result := make(map[string]string)
	for _, file := range reader.File {
		contents, err := file.Open()
		if err != nil {
			t.Fatalf("打开 ZIP 条目 %q 失败：%v", file.Name, err)
		}
		data, readErr := io.ReadAll(contents)
		closeErr := contents.Close()
		if readErr != nil {
			t.Fatalf("读取 ZIP 条目 %q 失败：%v", file.Name, readErr)
		}
		if closeErr != nil {
			t.Fatalf("关闭 ZIP 条目 %q 失败：%v", file.Name, closeErr)
		}
		result[file.Name] = string(data)
	}
	return result
}

func uploadFileStream(t *testing.T, client *http.Client, base *url.URL, directory, name, sourcePath string) {
	t.Helper()
	reader, writer := io.Pipe()
	multipartWriter := multipart.NewWriter(writer)
	request, err := http.NewRequest(http.MethodPost, apiURL(base, "/api/upload", url.Values{"path": []string{directory}}), reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", multipartWriter.FormDataContentType())
	writerDone := make(chan error, 1)
	go func() {
		part, writeErr := multipartWriter.CreateFormFile("files", name)
		if writeErr == nil {
			var source *os.File
			source, writeErr = os.Open(sourcePath)
			if writeErr == nil {
				_, writeErr = io.Copy(part, source)
				if closeErr := source.Close(); writeErr == nil {
					writeErr = closeErr
				}
			}
		}
		if closeErr := multipartWriter.Close(); writeErr == nil {
			writeErr = closeErr
		}
		_ = writer.CloseWithError(writeErr)
		writerDone <- writeErr
	}()
	response, requestErr := client.Do(request)
	if requestErr != nil {
		_ = reader.CloseWithError(requestErr)
		<-writerDone
		t.Fatalf("流式上传大文件失败：%v", requestErr)
	}
	defer response.Body.Close()
	writeErr := <-writerDone
	if writeErr != nil {
		t.Fatalf("读取大文件并写入上传流失败：%v", writeErr)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("流式上传大文件返回 %s：%s", response.Status, body)
	}
}

func assertDownloadMatches(t *testing.T, client *http.Client, base *url.URL, path, sourcePath string) {
	t.Helper()
	source, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.New()
	wantSize, hashErr := io.Copy(wantHash, source)
	closeErr := source.Close()
	if hashErr != nil || closeErr != nil {
		t.Fatalf("计算本地文件摘要失败：%v %v", hashErr, closeErr)
	}
	response, err := client.Get(apiURL(base, "/api/download", url.Values{"path": []string{path}}))
	if err != nil {
		t.Fatalf("流式下载大文件失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("流式下载大文件返回 %s", response.Status)
	}
	gotHash := sha256.New()
	gotSize, err := io.Copy(gotHash, response.Body)
	if err != nil {
		t.Fatalf("读取下载流失败：%v", err)
	}
	if gotSize != wantSize || !bytes.Equal(gotHash.Sum(nil), wantHash.Sum(nil)) {
		t.Fatalf("大文件下载内容不匹配：大小 %d，预期 %d", gotSize, wantSize)
	}
}

type repeatingReader struct {
	pattern  []byte
	position int
}

func (reader *repeatingReader) Read(buffer []byte) (int, error) {
	for index := range buffer {
		buffer[index] = reader.pattern[reader.position]
		reader.position = (reader.position + 1) % len(reader.pattern)
	}
	return len(buffer), nil
}

func apiURL(base *url.URL, path string, values url.Values) string {
	copy := *base
	copy.Path, copy.RawPath = path, ""
	query := copy.Query()
	for key, items := range values {
		query.Del(key)
		for _, item := range items {
			query.Add(key, item)
		}
	}
	copy.RawQuery = query.Encode()
	return copy.String()
}

var addressPattern = regexp.MustCompile(`https?://[^\s\x1b]+`)

func waitForURL(t *testing.T, ctx context.Context, processDone <-chan struct{}, output *capturedOutput) (*url.URL, error) {
	t.Helper()
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	for {
		for _, match := range addressPattern.FindAllString(output.String(), -1) {
			match = strings.TrimRight(match, ",.;)")
			parsed, err := url.Parse(match)
			if err == nil && parsed.Host != "" && parsed.Query().Get("token") != "" {
				return parsed, nil
			}
		}
		select {
		case <-output.notify:
		case <-deadline.C:
			return nil, fmt.Errorf("20 秒内没有打印带访问口令的地址")
		case <-ctx.Done():
			return nil, fmt.Errorf("服务进程已退出")
		case <-processDone:
			return nil, fmt.Errorf("服务进程已提前退出")
		}
	}
}

type capturedOutput struct {
	mu     sync.Mutex
	data   bytes.Buffer
	notify chan struct{}
}

func (output *capturedOutput) Write(data []byte) (int, error) {
	output.mu.Lock()
	n, err := output.data.Write(data)
	output.mu.Unlock()
	select {
	case output.notify <- struct{}{}:
	default:
	}
	return n, err
}

func (output *capturedOutput) String() string {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.data.String()
}
