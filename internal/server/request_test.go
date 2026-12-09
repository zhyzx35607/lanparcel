package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhyzx35607/lanparcel/webui"
)

func TestUploadRequestLifecycle(t *testing.T) {
	root := t.TempDir()
	receiveDir := filepath.Join(root, "inbox")
	if err := os.Mkdir(receiveDir, 0o755); err != nil {
		t.Fatal(err)
	}
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}

	created := callJSON[uploadRequest](t, handler, http.MethodPost, "/api/requests", `{"expiresIn":"24h","dir":"inbox"}`, true)
	if created.ID == "" || created.Dir != "inbox" || created.ExpiresAt == "" {
		t.Fatalf("创建响应缺少请求信息：%+v", created)
	}
	visitorPage := call(handler, http.MethodGet, "/request/"+created.ID, nil, "", false)
	if visitorPage.Code != http.StatusOK || !strings.Contains(visitorPage.Body.String(), `src="/request.js"`) {
		t.Fatalf("匿名访客无法打开上传页面：HTTP %d，%s", visitorPage.Code, visitorPage.Body.String())
	}
	visitorScript := call(handler, http.MethodGet, "/request.js", nil, "", false)
	if visitorScript.Code != http.StatusOK || !strings.Contains(visitorScript.Body.String(), "/api/request-upload/") {
		t.Fatalf("匿名访客无法读取上传页面脚本：HTTP %d", visitorScript.Code)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	wantFiles := map[string][]byte{"说明.txt": []byte("第一份内容"), "照片.bin": {0, 1, 2, 255}}
	for name, contents := range wantFiles {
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
	response := call(handler, http.MethodPost, "/api/request-upload/"+created.ID, &body, writer.FormDataContentType(), false)
	if response.Code != http.StatusCreated {
		t.Fatalf("匿名批量上传失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	var uploaded struct {
		Files []requestFileResult `json:"files"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("解析上传响应失败：%v", err)
	}
	if len(uploaded.Files) != len(wantFiles) {
		t.Fatalf("上传文件数量错误：%+v", uploaded.Files)
	}
	for _, file := range uploaded.Files {
		want, ok := wantFiles[file.Name]
		if !ok || file.Size != int64(len(want)) || file.UploadedAt == "" {
			t.Fatalf("上传元数据不匹配：%+v", file)
		}
		onDisk, err := os.ReadFile(filepath.Join(receiveDir, file.Name))
		if err != nil || !bytes.Equal(onDisk, want) {
			t.Fatalf("文件未正确落盘 %q：err=%v 内容=%v", file.Name, err, onDisk)
		}
	}

	detail := callJSON[uploadRequest](t, handler, http.MethodGet, "/api/requests/"+created.ID, "", true)
	if len(detail.Files) != len(wantFiles) {
		t.Fatalf("请求详情没有列出全部文件：%+v", detail.Files)
	}
	query := url.Values{"name": []string{uploaded.Files[0].Name}}
	fileResponse := call(handler, http.MethodGet, "/api/request-file/"+created.ID+"?"+query.Encode(), nil, "", true)
	if fileResponse.Code != http.StatusOK {
		t.Fatalf("发起者下载文件失败：HTTP %d，%s", fileResponse.Code, fileResponse.Body.String())
	}
	got, _ := io.ReadAll(fileResponse.Body)
	if !bytes.Equal(got, wantFiles[uploaded.Files[0].Name]) {
		t.Fatalf("下载内容不一致：%v", got)
	}

	closed := call(handler, http.MethodDelete, "/api/requests/"+created.ID, nil, "", true)
	if closed.Code < 200 || closed.Code >= 300 {
		t.Fatalf("关闭请求失败：HTTP %d，%s", closed.Code, closed.Body.String())
	}
	var afterClose bytes.Buffer
	closedWriter := multipart.NewWriter(&afterClose)
	part, err := closedWriter.CreateFormFile("files", "关闭后.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("不应保存"))
	_ = closedWriter.Close()
	denied := call(handler, http.MethodPost, "/api/request-upload/"+created.ID, &afterClose, closedWriter.FormDataContentType(), false)
	if denied.Code >= 200 && denied.Code < 300 {
		t.Fatalf("关闭后仍接受匿名上传：HTTP %d", denied.Code)
	}
	unauthorized := call(handler, http.MethodGet, "/api/requests", nil, "", false)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("无口令管理 API 应返回 401，实际为 %d", unauthorized.Code)
	}
}

func TestCloseDoesNotWaitForVisitorUpload(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "inbox"), 0o755); err != nil {
		t.Fatal(err)
	}
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	created := callJSON[uploadRequest](t, handler, http.MethodPost, "/api/requests", `{"expiresIn":"24h","dir":"inbox"}`, true)

	reader, writer := io.Pipe()
	multipartWriter := multipart.NewWriter(writer)
	uploadResponse := httptest.NewRecorder()
	uploadRequest := httptest.NewRequest(http.MethodPost, "/api/request-upload/"+created.ID, reader)
	uploadRequest.Header.Set("Content-Type", multipartWriter.FormDataContentType())
	uploadDone := make(chan struct{})
	go func() {
		handler.ServeHTTP(uploadResponse, uploadRequest)
		close(uploadDone)
	}()
	part, err := multipartWriter.CreateFormFile("files", "正在上传.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("上传中的内容")); err != nil {
		t.Fatal(err)
	}

	closeDone := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		closeDone <- call(handler, http.MethodDelete, "/api/requests/"+created.ID, nil, "", true)
	}()
	var closed *httptest.ResponseRecorder
	select {
	case closed = <-closeDone:
	case <-time.After(2 * time.Second):
		_ = multipartWriter.Close()
		_ = writer.Close()
		<-uploadDone
		t.Fatal("关闭请求被正在上传的文件阻塞")
	}
	if closed.Code != http.StatusOK {
		t.Fatalf("关闭上传请求失败：HTTP %d，%s", closed.Code, closed.Body.String())
	}

	_ = multipartWriter.Close()
	_ = writer.Close()
	select {
	case <-uploadDone:
	case <-time.After(2 * time.Second):
		t.Fatal("关闭后的上传没有结束")
	}
	if uploadResponse.Code != http.StatusGone {
		t.Fatalf("关闭期间的上传应被拒绝：HTTP %d，%s", uploadResponse.Code, uploadResponse.Body.String())
	}
	entries, err := os.ReadDir(filepath.Join(root, "inbox"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("关闭期间上传的临时文件未清理：%v", entries)
	}
}

type uploadRequest struct {
	ID         string              `json:"id"`
	ExpiresAt  string              `json:"expiresAt"`
	VisitorURL string              `json:"visitorURL"`
	Dir        string              `json:"dir"`
	Files      []requestFileResult `json:"files"`
}

type requestFileResult struct {
	Name       string `json:"name"`
	Size       int64  `json:"size"`
	UploadedAt string `json:"uploadedAt"`
}

func callJSON[T any](t *testing.T, handler http.Handler, method, path, body string, owner bool) T {
	t.Helper()
	response := call(handler, method, path, strings.NewReader(body), "application/json", owner)
	if response.Code < 200 || response.Code >= 300 {
		t.Fatalf("%s %s 失败：HTTP %d，%s", method, path, response.Code, response.Body.String())
	}
	var value T
	if err := json.Unmarshal(response.Body.Bytes(), &value); err != nil {
		t.Fatalf("解析 %s 响应失败：%v；内容：%s", path, err, response.Body.String())
	}
	return value
}

func call(handler http.Handler, method, path string, body io.Reader, contentType string, owner bool) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, body)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	if owner {
		request.Header.Set("X-Lanparcel-Token", "owner-secret")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
