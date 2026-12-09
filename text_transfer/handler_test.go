package text_transfer

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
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
