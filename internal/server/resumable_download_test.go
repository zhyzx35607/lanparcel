package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestPublicShareDownloadResumesRangeAndRejectsChangedSource(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	original := []byte("original source version")
	replacement := []byte("replaced source version")
	share := uploadForShare(t, handler, "resumable.bin", original, "24h")
	filePath := filepath.Join(root, "resumable.bin")
	originalModTime := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filePath, originalModTime, originalModTime); err != nil {
		t.Fatal(err)
	}
	downloadPath := "/api/public-share/" + url.PathEscape(share.ShareID) + "/download/0"

	partial := rangeRequest(handler, downloadPath, "bytes=0-7", "")
	if partial.Code != http.StatusPartialContent {
		t.Fatalf("初始 Range 请求应返回 206：HTTP %d，%s", partial.Code, partial.Body.String())
	}
	if !bytes.Equal(partial.Body.Bytes(), original[:8]) {
		t.Fatalf("初始分段内容不匹配：得到 %q，期望 %q", partial.Body.Bytes(), original[:8])
	}
	if got, want := partial.Header().Get("Content-Range"), "bytes 0-7/"+strconv.Itoa(len(original)); got != want {
		t.Fatalf("初始 Content-Range 不匹配：得到 %q，期望 %q", got, want)
	}
	lastModified := partial.Header().Get("Last-Modified")
	if lastModified == "" {
		t.Fatal("初始分段响应缺少 Last-Modified")
	}
	oldETag := partial.Header().Get("ETag")
	if oldETag == "" {
		t.Fatal("初始分段响应缺少 ETag，无法记录来源版本")
	}

	resumed := rangeRequest(handler, downloadPath, "bytes=8-", oldETag)
	if resumed.Code != http.StatusPartialContent {
		t.Fatalf("续传 Range 请求应返回 206：HTTP %d，%s", resumed.Code, resumed.Body.String())
	}
	if !bytes.Equal(resumed.Body.Bytes(), original[8:]) {
		t.Fatalf("续传内容不匹配：得到 %q，期望 %q", resumed.Body.Bytes(), original[8:])
	}
	if got, want := resumed.Header().Get("Content-Range"), "bytes 8-"+strconv.Itoa(len(original)-1)+"/"+strconv.Itoa(len(original)); got != want {
		t.Fatalf("续传 Content-Range 不匹配：得到 %q，期望 %q", got, want)
	}

	if err := os.WriteFile(filePath, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filePath, originalModTime, originalModTime); err != nil {
		t.Fatal(err)
	}
	for _, testCase := range []struct {
		label   string
		ifRange string
	}{
		{label: "旧版本 ETag", ifRange: oldETag},
		{label: "不携带 If-Range"},
	} {
		staleResume := rangeRequest(handler, downloadPath, "bytes=8-", testCase.ifRange)
		if staleResume.Code != http.StatusPreconditionFailed {
			t.Fatalf("%s 请求在来源变化后应被拒绝：HTTP %d，%q", testCase.label, staleResume.Code, staleResume.Body.Bytes())
		}
		if got := staleResume.Header().Get("Content-Range"); got != "" {
			t.Fatalf("%s 请求被拒绝时不应返回 Content-Range，得到 %q", testCase.label, got)
		}
		if bytes.Contains(staleResume.Body.Bytes(), original) || bytes.Contains(staleResume.Body.Bytes(), replacement) {
			t.Fatalf("%s 请求不得返回文件内容：%q", testCase.label, staleResume.Body.Bytes())
		}
		t.Logf("分享直链来源变化回归：%s，HTTP %d，无 Content-Range，正文未包含任一版本内容", testCase.label, staleResume.Code)
	}
	t.Logf("分享直链初始 Range：HTTP %d，Content-Range=%q；携带旧 ETag 续传：HTTP %d", partial.Code, partial.Header().Get("Content-Range"), resumed.Code)
}

func TestPrivateDownloadRangeHasNoVersionValidation(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	original := []byte("ORIGINAL-0123456789")
	replacement := []byte("REPLACED-abcdefghij")
	if len(original) != len(replacement) {
		t.Fatalf("回归样本必须保持文件大小不变：原始 %d，替换 %d", len(original), len(replacement))
	}
	filePath := filepath.Join(root, "workbench.bin")
	if err := os.WriteFile(filePath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	modTime := time.Date(2026, time.December, 10, 12, 0, 0, 0, time.UTC)
	if err := os.Chtimes(filePath, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	downloadPath := "/api/download?path=" + url.QueryEscape("workbench.bin")

	partial := privateRangeRequest(handler, downloadPath, "bytes=0-7", "")
	if partial.Code != http.StatusPartialContent {
		t.Fatalf("原工作台入口初始 Range 请求应返回 206：HTTP %d，%s", partial.Code, partial.Body.String())
	}
	if !bytes.Equal(partial.Body.Bytes(), original[:8]) {
		t.Fatalf("原工作台入口初始分段内容不匹配：得到 %q，期望 %q", partial.Body.Bytes(), original[:8])
	}
	if got, want := partial.Header().Get("Content-Range"), "bytes 0-7/"+strconv.Itoa(len(original)); got != want {
		t.Fatalf("原工作台入口初始 Content-Range 不匹配：得到 %q，期望 %q", got, want)
	}
	lastModified := partial.Header().Get("Last-Modified")
	if lastModified == "" {
		t.Fatal("原工作台入口初始响应缺少 Last-Modified")
	}
	if got := partial.Header().Get("ETag"); got != "" {
		t.Fatalf("原工作台入口不应伪装成带版本快照的 ETag，得到 %q", got)
	}

	if err := os.WriteFile(filePath, replacement, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(filePath, modTime, modTime); err != nil {
		t.Fatal(err)
	}
	staleResume := privateRangeRequest(handler, downloadPath, "bytes=8-", lastModified)
	if staleResume.Code != http.StatusPartialContent {
		t.Fatalf("原工作台入口携带旧 If-Range 时仍应暴露其缺少版本校验的行为：HTTP %d，%s", staleResume.Code, staleResume.Body.String())
	}
	if !bytes.Equal(staleResume.Body.Bytes(), replacement[8:]) {
		t.Fatalf("原工作台入口应返回替换版本的分段以证明未做版本校验：得到 %q，期望 %q", staleResume.Body.Bytes(), replacement[8:])
	}
	if got, want := staleResume.Header().Get("Content-Range"), "bytes 8-"+strconv.Itoa(len(replacement)-1)+"/"+strconv.Itoa(len(replacement)); got != want {
		t.Fatalf("原工作台入口替换版本 Content-Range 不匹配：得到 %q，期望 %q", got, want)
	}
	t.Logf("原工作台入口初始 Range：HTTP %d，Content-Range=%q；文件替换后携带旧 If-Range：HTTP %d，Content-Range=%q，返回替换版本分段", partial.Code, partial.Header().Get("Content-Range"), staleResume.Code, staleResume.Header().Get("Content-Range"))
}

func TestPublicShareDownloadLegacyManifestIgnoresRange(t *testing.T) {
	root := t.TempDir()
	contents := []byte("legacy share content")
	if err := os.WriteFile(filepath.Join(root, "legacy.bin"), contents, 0o600); err != nil {
		t.Fatal(err)
	}
	manifestDir := filepath.Join(root, ".lanparcel")
	if err := os.MkdirAll(manifestDir, 0o700); err != nil {
		t.Fatal(err)
	}
	shareID := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	manifest := `{"` + shareID + `":{"id":"` + shareID + `","name":"legacy.bin","files":[{"path":"legacy.bin","name":"legacy.bin","size":20}],"createdAt":"2025-01-02T03:04:05Z"}}`
	if err := os.WriteFile(filepath.Join(manifestDir, "qr-shares.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	handler, err := New(root, "owner-secret", nil)
	if err != nil {
		t.Fatal(err)
	}

	downloadPath := "/api/public-share/" + shareID + "/download/0"
	response := rangeRequest(handler, downloadPath, "bytes=0-5", "")
	if response.Code != http.StatusOK {
		t.Fatalf("没有来源快照的旧分享应忽略 Range 并提供完整下载：HTTP %d，%s", response.Code, response.Body.String())
	}
	if !bytes.Equal(response.Body.Bytes(), contents) {
		t.Fatalf("旧分享忽略 Range 后应返回完整内容：得到 %q，期望 %q", response.Body.Bytes(), contents)
	}
	if got := response.Header().Get("Content-Range"); got != "" {
		t.Fatalf("旧分享忽略 Range 后不应返回 Content-Range，得到 %q", got)
	}
	metadataResponse := httptest.NewRecorder()
	metadataRequest := httptest.NewRequest(http.MethodGet, "/api/public-share/"+shareID, nil)
	handler.ServeHTTP(metadataResponse, metadataRequest)
	var metadata publicShareResponse
	if err := json.Unmarshal(metadataResponse.Body.Bytes(), &metadata); err != nil {
		t.Fatal(err)
	}
	if len(metadata.Files) != 1 || metadata.Files[0].Resumable {
		t.Fatalf("旧分享的文件元数据应明确标记不支持安全续传：%+v", metadata.Files)
	}
}

func TestPublicShareDownloadRangeDoesNotBypassUnavailableShare(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	app := handler.(*server)
	contents := []byte("unavailable share content")
	share := uploadForShare(t, handler, "unavailable.bin", contents, "24h")
	downloadPath := "/api/public-share/" + url.PathEscape(share.ShareID) + "/download/0"
	if err := app.expiration.Set([]string{"unavailable.bin"}, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}

	expired := rangeRequest(handler, downloadPath, "bytes=0-3", "")
	if expired.Code != http.StatusGone || bytes.Contains(expired.Body.Bytes(), contents) {
		t.Fatalf("过期分享的 Range 请求应保持不可用：HTTP %d，正文 %q", expired.Code, expired.Body.Bytes())
	}

	invalid := rangeRequest(handler, "/api/public-share/not-a-valid-share-id/download/0", "bytes=0-3", "")
	if invalid.Code != http.StatusNotFound || bytes.Contains(invalid.Body.Bytes(), contents) {
		t.Fatalf("无效分享的 Range 请求应保持不可用：HTTP %d，正文 %q", invalid.Code, invalid.Body.Bytes())
	}
}

func rangeRequest(handler http.Handler, path, byteRange, ifRange string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("Range", byteRange)
	if ifRange != "" {
		request.Header.Set("If-Range", ifRange)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func privateRangeRequest(handler http.Handler, path, byteRange, ifRange string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, path, nil)
	request.Header.Set("X-Lanparcel-Token", "owner-secret")
	request.Header.Set("Range", byteRange)
	if ifRange != "" {
		request.Header.Set("If-Range", ifRange)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
