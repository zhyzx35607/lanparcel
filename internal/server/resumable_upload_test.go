package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zhyzx35607/lanparcel/webui"
)

func TestConcurrentResumableUploadsPersistWithoutDeadlock(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}

	const sessionCount = 12
	sessions := make([]resumableUploadResponse, sessionCount)
	for i := range sessions {
		body := fmt.Sprintf(`{"name":"file-%d.bin","size":1}`, i)
		sessions[i] = callJSON[resumableUploadResponse](t, handler, http.MethodPost, "/api/uploads", body, true)
	}

	start := make(chan struct{})
	type result struct {
		index int
		code  int
	}
	results := make(chan result, len(sessions))
	var workers sync.WaitGroup
	for i, session := range sessions {
		workers.Add(1)
		go func(index int, id string) {
			defer workers.Done()
			<-start
			response := patchResumableTestRequest(handler, id, strings.NewReader("x"))
			results <- result{index: index, code: response.Code}
		}(i, session.ID)
	}
	close(start)

	done := make(chan struct{})
	go func() {
		workers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("并发断点上传没有完成")
	}
	close(results)
	for result := range results {
		if result.code != http.StatusNoContent {
			t.Errorf("第 %d 个上传分块返回 HTTP %d", result.index, result.code)
		}
	}

	data, err := os.ReadFile(filepath.Join(root, ".lanparcel", "uploads.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]resumableUpload
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	for _, session := range sessions {
		if got := stored[session.ID].Offset; got != 1 {
			t.Errorf("上传会话 %s 持久化偏移为 %d，期望 1", session.ID, got)
		}
	}

	restarted, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	for _, session := range sessions {
		response := call(restarted, http.MethodHead, "/api/uploads/"+session.ID, nil, "", true)
		if response.Code != http.StatusOK || response.Header().Get("Upload-Offset") != "1" {
			t.Errorf("重启后会话 %s 偏移恢复错误：HTTP %d，偏移 %q", session.ID, response.Code, response.Header().Get("Upload-Offset"))
		}
	}
}

func TestSlowResumableUploadBodyDoesNotBlockOtherPatches(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	first := callJSON[resumableUploadResponse](t, handler, http.MethodPost, "/api/uploads", `{"name":"first.bin","size":1}`, true)
	second := callJSON[resumableUploadResponse](t, handler, http.MethodPost, "/api/uploads", `{"name":"second.bin","size":1}`, true)

	body := &gatedUploadBody{started: make(chan struct{}), release: make(chan struct{})}
	firstResult := make(chan int, 1)
	go func() {
		firstResult <- patchResumableTestRequest(handler, first.ID, body).Code
	}()
	select {
	case <-body.started:
	case <-time.After(5 * time.Second):
		t.Fatal("首个上传没有开始读取分块")
	}

	var releaseOnce sync.Once
	releaseBody := func() { releaseOnce.Do(func() { close(body.release) }) }
	defer releaseBody()
	secondResult := make(chan int, 1)
	go func() {
		secondResult <- patchResumableTestRequest(handler, second.ID, strings.NewReader("x")).Code
	}()
	select {
	case code := <-secondResult:
		if code != http.StatusNoContent {
			t.Fatalf("第二个上传返回 HTTP %d", code)
		}
	case <-time.After(5 * time.Second):
		releaseBody()
		t.Fatal("首个上传等待分块内容时阻塞了其他会话")
	}

	releaseBody()
	select {
	case code := <-firstResult:
		if code != http.StatusNoContent {
			t.Errorf("首个上传返回 HTTP %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("释放分块读取后首个上传没有完成")
	}
}

func TestDeletedResumableUploadRejectsInFlightPatch(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	session := callJSON[resumableUploadResponse](t, handler, http.MethodPost, "/api/uploads", `{"name":"file.bin","size":1}`, true)
	body := &gatedUploadBody{started: make(chan struct{}), release: make(chan struct{})}
	patchResult := make(chan int, 1)
	go func() {
		patchResult <- patchResumableTestRequest(handler, session.ID, body).Code
	}()
	select {
	case <-body.started:
	case <-time.After(5 * time.Second):
		t.Fatal("上传没有开始读取分块")
	}

	deleteRequest := httptest.NewRequest(http.MethodDelete, "/api/uploads/"+session.ID, nil)
	deleteRequest.Header.Set("X-Lanparcel-Token", "owner-secret")
	deleteResponse := httptest.NewRecorder()
	handler.ServeHTTP(deleteResponse, deleteRequest)
	if deleteResponse.Code != http.StatusNoContent {
		close(body.release)
		t.Fatalf("删除上传会话返回 HTTP %d", deleteResponse.Code)
	}
	close(body.release)

	select {
	case code := <-patchResult:
		if code != http.StatusNotFound {
			t.Fatalf("已删除会话的分块返回 HTTP %d，期望 404", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("已删除会话的分块没有结束")
	}
	if _, err := os.Stat(filepath.Join(root, ".lanparcel", "uploads", session.ID+".part")); !os.IsNotExist(err) {
		t.Fatalf("删除后仍存在分块文件：%v", err)
	}
}

func patchResumableTestRequest(handler http.Handler, id string, body io.Reader) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPatch, "/api/uploads/"+id, body)
	request.Header.Set("Content-Type", "application/offset+octet-stream")
	request.Header.Set("Upload-Offset", "0")
	request.Header.Set("X-Lanparcel-Token", "owner-secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

type gatedUploadBody struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
	sent    bool
}

func (body *gatedUploadBody) Read(buffer []byte) (int, error) {
	body.once.Do(func() {
		close(body.started)
		<-body.release
	})
	if body.sent {
		return 0, io.EOF
	}
	body.sent = true
	return copy(buffer, []byte("x")), nil
}
