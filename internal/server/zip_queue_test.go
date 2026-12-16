package server

import (
	"archive/zip"
	"bytes"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestZipQueueFormDownloadKeepsOriginalFiles(t *testing.T) {
	root := t.TempDir()
	want := map[string]string{"说明.txt": "队列中的说明", "photo.bin": "\x00\x01\xff"}
	for name, contents := range want {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	handler, err := New(root, "owner-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	form := url.Values{"path": {"说明.txt", "photo.bin"}, "name": {"跨设备文件包"}}
	archive := call(handler, http.MethodPost, "/api/zip", bytes.NewBufferString(form.Encode()), "application/x-www-form-urlencoded", true)
	if archive.Code != http.StatusOK {
		t.Fatalf("打包队列失败：HTTP %d，%s", archive.Code, archive.Body.String())
	}
	_, disposition, err := mime.ParseMediaType(archive.Header().Get("Content-Disposition"))
	if err != nil || disposition["filename"] != "跨设备文件包.zip" {
		t.Fatalf("压缩包名称错误：filename=%q，err=%v", disposition["filename"], err)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive.Body.Bytes()), int64(archive.Body.Len()))
	if err != nil {
		t.Fatalf("下载内容不是有效 ZIP：%v", err)
	}
	if len(reader.File) != len(want) {
		t.Fatalf("ZIP 文件数不符：得到 %d，期望 %d", len(reader.File), len(want))
	}
	for _, item := range reader.File {
		file, err := item.Open()
		if err != nil {
			t.Fatal(err)
		}
		contents, readErr := io.ReadAll(file)
		_ = file.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		if got, ok := want[item.Name]; !ok || !bytes.Equal(contents, []byte(got)) {
			t.Errorf("ZIP 项 %q 内容不符：%q", item.Name, contents)
		}
	}
	for name, contents := range want {
		response := call(handler, http.MethodGet, "/api/download?path="+url.QueryEscape(name), nil, "", true)
		if response.Code != http.StatusOK || response.Body.String() != contents {
			t.Errorf("原文件 %q 在打包后无法下载：HTTP %d，内容 %q", name, response.Code, response.Body.String())
		}
	}
}

func TestZipDownloadRequiresAuthentication(t *testing.T) {
	root := t.TempDir()
	for name, contents := range map[string]string{"one.txt": "one", "two.txt": "two"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	handler, err := New(root, "owner-secret", nil)
	if err != nil {
		t.Fatal(err)
	}

	form := url.Values{"path": {"one.txt", "two.txt"}}
	response := call(handler, http.MethodPost, "/api/zip", bytes.NewBufferString(form.Encode()), "application/x-www-form-urlencoded", false)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("匿名 ZIP 下载应返回 401，实际 HTTP %d", response.Code)
	}
}
