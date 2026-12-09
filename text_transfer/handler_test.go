package text_transfer

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestNotesSurviveRestartAndCanBeDeleted(t *testing.T) {
	storage := filepath.Join(t.TempDir(), "share")
	handler, err := New(storage)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/text-transfer", bytes.NewBufferString(`{"text":"你好\nfmt.Println(\"ok\")","deviceName":"手机"}`))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("发送便签返回 %d：%s", response.Code, response.Body.String())
	}
	var created struct {
		Note Note `json:"note"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Note.Text != "你好\nfmt.Println(\"ok\")" || created.Note.DeviceName != "手机" || created.Note.ID == "" {
		t.Fatalf("发送响应内容错误：%+v", created.Note)
	}

	handler, err = New(storage)
	if err != nil {
		t.Fatal(err)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/text-transfer", nil))
	var listed struct {
		Notes []Note `json:"notes"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &listed); err != nil || len(listed.Notes) != 1 || listed.Notes[0].ID != created.Note.ID {
		t.Fatalf("重启后未保留便签：%s，解析错误：%v", response.Body.String(), err)
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodDelete, "/api/text-transfer/"+created.Note.ID, nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("删除便签返回 %d：%s", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/text-transfer", nil))
	body, _ := io.ReadAll(response.Body)
	if response.Code != http.StatusOK || string(body) != "{\"notes\":[]}\n" {
		t.Fatalf("删除后列表不为空：%s", body)
	}
}

func TestNewRejectsSymlinkedStore(t *testing.T) {
	storage := filepath.Join(t.TempDir(), "share")
	stateDir := filepath.Join(storage, storeDirectory)
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	externalFile := filepath.Join(t.TempDir(), "notes.json")
	if err := os.WriteFile(externalFile, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	storePath := filepath.Join(stateDir, storeFilename)
	if err := os.Symlink(externalFile, storePath); err != nil {
		t.Skipf("当前平台无法创建符号链接：%v", err)
	}

	if _, err := New(storage); err == nil {
		t.Fatal("符号链接便签文件未被拒绝")
	}
}

func TestNewRestrictsExistingStoreDirectoryPermissions(t *testing.T) {
	storage := filepath.Join(t.TempDir(), "share")
	stateDir := filepath.Join(storage, storeDirectory)
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := New(storage); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0700 {
		t.Fatalf("文字便签目录权限为 %04o，期望 0700", got)
	}
}
