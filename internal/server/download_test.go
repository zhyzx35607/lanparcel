package server

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zhyzx35607/lanparcel/webui"
)

func TestDownloadSupportsByteRanges(t *testing.T) {
	root := t.TempDir()
	content := []byte("0123456789")
	if err := os.WriteFile(filepath.Join(root, "sample.bin"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share := uploadForShare(t, handler, "public.bin", content, "24h")
	endpoints := []struct {
		name string
		path string
	}{
		{name: "owner", path: "/api/download?" + url.Values{"path": {"sample.bin"}}.Encode()},
		{name: "public", path: "/api/public-share/" + url.PathEscape(share.ShareID) + "/download/0"},
	}

	tests := []struct {
		name              string
		rangeHeader       string
		wantStatus        int
		wantContentRange  string
		wantContentLength string
		wantBody          []byte
		wantAcceptRanges  string
	}{
		{
			name:              "full download",
			wantStatus:        http.StatusOK,
			wantContentLength: "10",
			wantBody:          content,
			wantAcceptRanges:  "bytes",
		},
		{
			name:              "closed range",
			rangeHeader:       "bytes=2-5",
			wantStatus:        http.StatusPartialContent,
			wantContentRange:  "bytes 2-5/10",
			wantContentLength: "4",
			wantBody:          content[2:6],
			wantAcceptRanges:  "bytes",
		},
		{
			name:              "open range",
			rangeHeader:       "bytes=7-",
			wantStatus:        http.StatusPartialContent,
			wantContentRange:  "bytes 7-9/10",
			wantContentLength: "3",
			wantBody:          content[7:],
			wantAcceptRanges:  "bytes",
		},
		{
			name:              "suffix range",
			rangeHeader:       "bytes=-3",
			wantStatus:        http.StatusPartialContent,
			wantContentRange:  "bytes 7-9/10",
			wantContentLength: "3",
			wantBody:          content[7:],
			wantAcceptRanges:  "bytes",
		},
		{
			name:              "unsatisfiable range",
			rangeHeader:       "bytes=10-",
			wantStatus:        http.StatusRequestedRangeNotSatisfiable,
			wantContentRange:  "bytes */10",
			wantContentLength: "",
			wantBody:          []byte("invalid range: failed to overlap\n"),
		},
		{
			name:        "invalid range unit",
			rangeHeader: "items=2-5",
			wantStatus:  http.StatusRequestedRangeNotSatisfiable,
			wantBody:    []byte("invalid range\n"),
		},
	}

	for _, endpoint := range endpoints {
		for _, test := range tests {
			t.Run(endpoint.name+"/"+test.name, func(t *testing.T) {
				request := httptest.NewRequest(http.MethodGet, endpoint.path, nil)
				request.Header.Set("X-Lanparcel-Token", "owner-secret")
				if test.rangeHeader != "" {
					request.Header.Set("Range", test.rangeHeader)
				}
				response := httptest.NewRecorder()
				handler.ServeHTTP(response, request)

				if response.Code != test.wantStatus {
					t.Fatalf("HTTP 状态码为 %d，期望 %d，响应体 %q", response.Code, test.wantStatus, response.Body.Bytes())
				}
				if got := response.Header().Get("Content-Range"); got != test.wantContentRange {
					t.Errorf("Content-Range 为 %q，期望 %q", got, test.wantContentRange)
				}
				if got := response.Header().Get("Content-Length"); got != test.wantContentLength {
					t.Errorf("Content-Length 为 %q，期望 %q", got, test.wantContentLength)
				}
				if got := response.Header().Get("Accept-Ranges"); got != test.wantAcceptRanges {
					t.Errorf("Accept-Ranges 为 %q，期望 %q", got, test.wantAcceptRanges)
				}
				if !bytes.Equal(response.Body.Bytes(), test.wantBody) {
					t.Errorf("响应体为 %q，期望 %q", response.Body.Bytes(), test.wantBody)
				}
			})
		}
	}
}

func TestDownloadsUseETagForIfRange(t *testing.T) {
	root := t.TempDir()
	content := []byte("0123456789")
	if err := os.WriteFile(filepath.Join(root, "private.bin"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share := uploadForShare(t, handler, "public.bin", content, "24h")
	publicPath := "/api/public-share/" + url.PathEscape(share.ShareID) + "/download/0"

	tests := []struct {
		name      string
		path      string
		filePath  string
		ownerOnly bool
	}{
		{
			name:      "owner download",
			path:      "/api/download?" + url.Values{"path": {"private.bin"}}.Encode(),
			filePath:  filepath.Join(root, "private.bin"),
			ownerOnly: true,
		},
		{
			name:     "public share download",
			path:     publicPath,
			filePath: filepath.Join(root, "public.bin"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fullRequest := httptest.NewRequest(http.MethodGet, test.path, nil)
			if test.ownerOnly {
				fullRequest.Header.Set("X-Lanparcel-Token", "owner-secret")
			}
			fullResponse := httptest.NewRecorder()
			handler.ServeHTTP(fullResponse, fullRequest)
			if fullResponse.Code != http.StatusOK || !bytes.Equal(fullResponse.Body.Bytes(), content) {
				t.Fatalf("完整下载不匹配：HTTP %d，内容 %q", fullResponse.Code, fullResponse.Body.Bytes())
			}
			etag := fullResponse.Header().Get("ETag")
			if etag == "" {
				t.Fatal("完整下载缺少 ETag")
			}

			rangeRequest := httptest.NewRequest(http.MethodGet, test.path, nil)
			rangeRequest.Header.Set("Range", "bytes=2-5")
			rangeRequest.Header.Set("If-Range", etag)
			if test.ownerOnly {
				rangeRequest.Header.Set("X-Lanparcel-Token", "owner-secret")
			}
			rangeResponse := httptest.NewRecorder()
			handler.ServeHTTP(rangeResponse, rangeRequest)
			if rangeResponse.Code != http.StatusPartialContent || rangeResponse.Header().Get("Content-Range") != "bytes 2-5/10" || !bytes.Equal(rangeResponse.Body.Bytes(), content[2:6]) {
				t.Fatalf("匹配 ETag 的 Range 响应不匹配：HTTP %d，Content-Range=%q，内容 %q", rangeResponse.Code, rangeResponse.Header().Get("Content-Range"), rangeResponse.Body.Bytes())
			}

			staleRequest := httptest.NewRequest(http.MethodGet, test.path, nil)
			staleRequest.Header.Set("Range", "bytes=2-5")
			staleRequest.Header.Set("If-Range", `"stale-validator"`)
			if test.ownerOnly {
				staleRequest.Header.Set("X-Lanparcel-Token", "owner-secret")
			}
			staleResponse := httptest.NewRecorder()
			handler.ServeHTTP(staleResponse, staleRequest)
			if staleResponse.Code != http.StatusOK || staleResponse.Header().Get("Content-Range") != "" || !bytes.Equal(staleResponse.Body.Bytes(), content) {
				t.Fatalf("不匹配 ETag 的 If-Range 应返回完整文件：HTTP %d，Content-Range=%q，内容 %q", staleResponse.Code, staleResponse.Header().Get("Content-Range"), staleResponse.Body.Bytes())
			}

			changes := []struct {
				name        string
				content     []byte
				restoreTime bool
				replace     bool
			}{
				{name: "same-size rewrite", content: []byte("abcdefghij")},
				{name: "restored modification time", content: []byte("ABCDEFGHIJ"), restoreTime: true},
				{name: "replacement with matching metadata", content: []byte("KLMNOPQRST"), restoreTime: true, replace: true},
				{name: "changed size", content: []byte("a longer replacement file")},
			}
			for _, change := range changes {
				t.Run(change.name, func(t *testing.T) {
					info, err := os.Stat(test.filePath)
					if err != nil {
						t.Fatal(err)
					}
					target := test.filePath
					if change.replace {
						target += ".replacement"
					}
					if err := os.WriteFile(target, change.content, 0o600); err != nil {
						t.Fatal(err)
					}
					modified := info.ModTime().Add(time.Second)
					if change.restoreTime {
						modified = info.ModTime()
					}
					if err := os.Chtimes(target, modified, modified); err != nil {
						t.Fatal(err)
					}
					if change.replace {
						if err := os.Rename(target, test.filePath); err != nil {
							t.Fatal(err)
						}
					}

					request := httptest.NewRequest(http.MethodGet, test.path, nil)
					request.Header.Set("Range", "bytes=2-5")
					request.Header.Set("If-Range", etag)
					if test.ownerOnly {
						request.Header.Set("X-Lanparcel-Token", "owner-secret")
					}
					response := httptest.NewRecorder()
					handler.ServeHTTP(response, request)
					if response.Code != http.StatusOK || response.Header().Get("Content-Range") != "" || !bytes.Equal(response.Body.Bytes(), change.content) {
						t.Fatalf("源文件更改后应返回完整文件：HTTP %d，Content-Range=%q，内容 %q", response.Code, response.Header().Get("Content-Range"), response.Body.Bytes())
					}
					etag = response.Header().Get("ETag")
					if want := fmt.Sprintf(`"%x"`, sha256.Sum256(change.content)); etag != want {
						t.Fatalf("源文件更改后的 ETag 为 %q，期望 SHA-256 %q", etag, want)
					}
				})
			}
		})
	}
}

func TestDownloadHEADPreservesDigestAndLength(t *testing.T) {
	root := t.TempDir()
	content := []byte("download metadata")
	if err := os.WriteFile(filepath.Join(root, "sample.bin"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodHead, "/api/download?path=sample.bin", nil)
	request.Header.Set("X-Lanparcel-Token", "owner-secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Body.Len() != 0 {
		t.Fatalf("HEAD 响应不匹配：HTTP %d，内容 %q", response.Code, response.Body.Bytes())
	}
	if got, want := response.Header().Get("Content-Length"), fmt.Sprint(len(content)); got != want {
		t.Errorf("HEAD Content-Length 为 %q，期望 %q", got, want)
	}
	if got := response.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Errorf("HEAD Accept-Ranges 为 %q，期望 bytes", got)
	}
	etag := fmt.Sprintf(`"%x"`, sha256.Sum256(content))
	if got := response.Header().Get("ETag"); got != etag {
		t.Fatalf("HEAD ETag 为 %q，期望 SHA-256 %q", got, etag)
	}
	request = httptest.NewRequest(http.MethodGet, "/api/download?path=sample.bin", nil)
	request.Header.Set("X-Lanparcel-Token", "owner-secret")
	request.Header.Set("If-None-Match", etag)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotModified || response.Body.Len() != 0 || response.Header().Get("ETag") != etag {
		t.Fatalf("If-None-Match 响应不匹配：HTTP %d，ETag=%q，内容 %q", response.Code, response.Header().Get("ETag"), response.Body.Bytes())
	}
}

func TestDownloadRangeRequestForExpiredFileKeepsExpiredResponse(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "expired.bin"), []byte("expired content"), 0o600); err != nil {
		t.Fatal(err)
	}
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	if err := handler.(*server).expiration.Set([]string{"expired.bin"}, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}

	requestURL := "/api/download?" + url.Values{"path": {"expired.bin"}}.Encode()
	request := httptest.NewRequest(http.MethodGet, requestURL, nil)
	request.Header.Set("X-Lanparcel-Token", "owner-secret")
	request.Header.Set("Range", "bytes=2-5")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusGone {
		t.Fatalf("过期文件的 Range 请求应返回 410，得到 HTTP %d，响应体 %q", response.Code, response.Body.Bytes())
	}
	if got := response.Header().Get("Content-Range"); got != "" {
		t.Errorf("过期文件响应不应包含 Content-Range，得到 %q", got)
	}
	if body := response.Body.Bytes(); !bytes.Contains(body, []byte("文件已到期")) || bytes.Contains(body, []byte("expired content")) {
		t.Errorf("过期文件响应内容不匹配：%q", body)
	}
}
