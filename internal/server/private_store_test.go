package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrivateStoreIsHiddenAndExcludedFromTransfer(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "folder", ".LaNpArCeL"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, contents := range map[string]string{
		filepath.Join(root, ".lanparcel", "text-transfer.json"):   "private note",
		filepath.Join(root, "folder", "visible.txt"):              "visible",
		filepath.Join(root, "folder", ".LaNpArCeL", "secret.txt"): "private",
		filepath.Join(root, "other.txt"):                          "other",
	} {
		if err := os.WriteFile(name, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	rootList := call(handler, http.MethodGet, "/api/list", nil, "", true)
	var listed listResponse
	if err := json.Unmarshal(rootList.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	for _, item := range listed.Entries {
		if strings.EqualFold(item.Name, ".lanparcel") {
			t.Fatal("根目录列表暴露了服务私有目录")
		}
	}

	for _, requestPath := range []string{
		"/api/list?path=.lanparcel",
		"/api/download?path=.lanparcel%2Ftext-transfer.json",
		"/api/upload?path=.lanparcel",
		"/api/requests",
	} {
		response := call(handler, http.MethodGet, requestPath, nil, "", true)
		if requestPath == "/api/upload?path=.lanparcel" {
			response = call(handler, http.MethodPost, requestPath, strings.NewReader(""), "", true)
		}
		if requestPath == "/api/requests" {
			response = call(handler, http.MethodPost, requestPath, strings.NewReader(`{"expiresIn":"1h","dir":".lanparcel"}`), "application/json", true)
		}
		if response.Code < 400 {
			t.Fatalf("私有目录请求 %s 应被拒绝，实际 HTTP %d", requestPath, response.Code)
		}
	}

	values := url.Values{"path": {".lanparcel/text-transfer.json", "other.txt"}}
	privateZip := call(handler, http.MethodGet, "/api/zip?"+values.Encode(), nil, "", true)
	if privateZip.Code < 400 {
		t.Fatalf("直接打包私有目录应被拒绝，实际 HTTP %d", privateZip.Code)
	}

	zipValues := url.Values{"path": {"folder", "other.txt"}}
	archive := call(handler, http.MethodGet, "/api/zip?"+zipValues.Encode(), nil, "", true)
	if archive.Code != http.StatusOK {
		t.Fatalf("打包普通目录失败：HTTP %d，%s", archive.Code, archive.Body.String())
	}
	reader, err := zip.NewReader(bytes.NewReader(archive.Body.Bytes()), int64(archive.Body.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, item := range reader.File {
		names = append(names, item.Name)
	}
	if len(names) != 2 || names[0] != "folder/visible.txt" || names[1] != "other.txt" {
		t.Fatalf("递归 ZIP 内容不符合预期：%v", names)
	}
}

func TestTextTransferRequiresAuthentication(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	created := call(handler, http.MethodPost, "/api/text-transfer", strings.NewReader(`{"text":"便签","deviceName":"电脑"}`), "application/json", true)
	if created.Code != http.StatusCreated {
		t.Fatalf("创建认证测试便签失败：HTTP %d，%s", created.Code, created.Body.String())
	}
	var result struct {
		Note struct {
			ID string `json:"id"`
		} `json:"note"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Note.ID == "" {
		t.Fatal("认证测试便签未返回 ID")
	}

	requests := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/api/text-transfer", ""},
		{http.MethodPost, "/api/text-transfer", `{"text":"匿名内容","deviceName":"访客"}`},
		{http.MethodDelete, "/api/text-transfer/" + result.Note.ID, ""},
	}
	for _, request := range requests {
		response := call(handler, request.method, request.path, strings.NewReader(request.body), "application/json", false)
		if response.Code != http.StatusUnauthorized {
			t.Errorf("匿名 %s %s 应返回 401，实际 HTTP %d", request.method, request.path, response.Code)
		}
	}
}
