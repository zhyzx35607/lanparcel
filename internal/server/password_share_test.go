package server

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zhyzx35607/lanparcel/webui"
)

func TestPasswordProtectedMultipartUploads(t *testing.T) {
	tests := []struct {
		name     string
		upload   func(t *testing.T, handler http.Handler) string
		fileBody []byte
	}{
		{
			name: "single file",
			upload: func(t *testing.T, handler http.Handler) string {
				return uploadPasswordProtectedFile(t, handler, "private.txt", []byte("private file content"))
			},
			fileBody: []byte("private file content"),
		},
		{
			name: "folder",
			upload: func(t *testing.T, handler http.Handler) string {
				return uploadPasswordProtectedFolder(t, handler, "folder/private.txt", []byte("private folder content"))
			},
			fileBody: []byte("private folder content"),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			handler, err := New(t.TempDir(), "owner-secret", webui.FS())
			if err != nil {
				t.Fatal(err)
			}
			shareID := test.upload(t, handler)
			basePath := "/api/public-share/" + url.PathEscape(shareID)

			metadataResponse := call(handler, http.MethodGet, basePath, nil, "", false)
			if metadataResponse.Code != http.StatusOK {
				t.Fatalf("读取锁定分享元数据失败：HTTP %d，%s", metadataResponse.Code, metadataResponse.Body.String())
			}
			var metadata struct {
				ID               string            `json:"id"`
				Name             string            `json:"name"`
				Locked           bool              `json:"locked"`
				PasswordRequired bool              `json:"passwordRequired"`
				ItemCount        int               `json:"itemCount"`
				Files            []publicShareFile `json:"files"`
				Text             string            `json:"text"`
				Content          string            `json:"content"`
			}
			if err := json.Unmarshal(metadataResponse.Body.Bytes(), &metadata); err != nil {
				t.Fatalf("解析锁定分享元数据失败：%v；内容=%s", err, metadataResponse.Body.String())
			}
			if metadata.ID != shareID || !metadata.Locked || !metadata.PasswordRequired || metadata.Name != "" || metadata.ItemCount != 0 || len(metadata.Files) != 0 || metadata.Text != "" || metadata.Content != "" {
				t.Fatalf("锁定分享泄露文件元数据或未标记密码要求：%+v", metadata)
			}

			protectedRoutes := []struct {
				method string
				path   string
				body   io.Reader
				kind   string
			}{
				{method: http.MethodGet, path: basePath + "/download/0"},
				{method: http.MethodGet, path: basePath + "/preview/0"},
				{method: http.MethodPost, path: basePath + "/checksums", body: strings.NewReader(`{"indices":[0]}`), kind: "application/json"},
				{method: http.MethodGet, path: basePath + "/zip"},
			}
			for _, route := range protectedRoutes {
				response := call(handler, route.method, route.path, route.body, route.kind, false)
				if response.Code != http.StatusUnauthorized {
					t.Errorf("锁定分享路由 %s %s 应要求解锁：HTTP %d，%s", route.method, route.path, response.Code, response.Body.String())
				}
			}

			wrongUnlock := call(handler, http.MethodPost, basePath+"/unlock", strings.NewReader(`{"password":"wrong"}`), "application/json", false)
			if wrongUnlock.Code != http.StatusUnauthorized || len(wrongUnlock.Result().Cookies()) != 0 {
				t.Fatalf("错误密码不应解锁分享或设置 cookie：HTTP %d，cookies=%v", wrongUnlock.Code, wrongUnlock.Result().Cookies())
			}

			request := httptest.NewRequest(http.MethodPost, basePath+"/unlock", strings.NewReader(`{"password":"correct horse"}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("X-Forwarded-Proto", "https")
			unlockResponse := httptest.NewRecorder()
			handler.ServeHTTP(unlockResponse, request)
			if unlockResponse.Code != http.StatusOK {
				t.Fatalf("正确密码未能解锁分享：HTTP %d，%s", unlockResponse.Code, unlockResponse.Body.String())
			}
			cookies := unlockResponse.Result().Cookies()
			if len(cookies) != 1 {
				t.Fatalf("解锁响应应设置单个 share cookie：%v", cookies)
			}
			cookie := cookies[0]
			if cookie.Name != shareUnlockCookiePrefix+shareID || !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode || cookie.Path != "/" {
				t.Fatalf("share cookie 属性错误：%+v", cookie)
			}

			var unlocked struct {
				ID        string            `json:"id"`
				Name      string            `json:"name"`
				Locked    bool              `json:"locked"`
				ItemCount int               `json:"itemCount"`
				Files     []publicShareFile `json:"files"`
			}
			if err := json.Unmarshal(unlockResponse.Body.Bytes(), &unlocked); err != nil {
				t.Fatalf("解析解锁响应失败：%v；内容=%s", err, unlockResponse.Body.String())
			}
			if unlocked.ID != shareID || unlocked.Locked || unlocked.Name == "" || unlocked.ItemCount != 1 || len(unlocked.Files) != 1 {
				t.Fatalf("解锁响应未返回完整分享元数据：%+v", unlocked)
			}

			file := callWithShareCookie(handler, http.MethodGet, basePath+"/download/0", nil, "", cookie)
			if file.Code != http.StatusOK || !bytes.Equal(file.Body.Bytes(), test.fileBody) {
				t.Errorf("解锁后下载失败：HTTP %d，内容=%q", file.Code, file.Body.Bytes())
			}
			preview := callWithShareCookie(handler, http.MethodGet, basePath+"/preview/0", nil, "", cookie)
			if preview.Code != http.StatusOK || !bytes.Equal(preview.Body.Bytes(), test.fileBody) {
				t.Errorf("解锁后预览失败：HTTP %d，内容=%q", preview.Code, preview.Body.Bytes())
			}
			checksums := callWithShareCookie(handler, http.MethodPost, basePath+"/checksums", strings.NewReader(`{"indices":[0]}`), "application/json", cookie)
			if checksums.Code != http.StatusOK {
				t.Errorf("解锁后校验和请求失败：HTTP %d，%s", checksums.Code, checksums.Body.String())
			}
			archive := callWithShareCookie(handler, http.MethodGet, basePath+"/zip", nil, "", cookie)
			if archive.Code != http.StatusOK || !strings.HasPrefix(archive.Header().Get("Content-Type"), "application/zip") {
				t.Errorf("解锁后 ZIP 请求失败：HTTP %d，Content-Type=%q", archive.Code, archive.Header().Get("Content-Type"))
			}
		})
	}
}

func TestShareUnlockCookieIsolatedByShare(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	firstID := uploadPasswordProtectedFile(t, handler, "first.txt", []byte("first"))
	secondID := uploadPasswordProtectedFile(t, handler, "second.txt", []byte("second"))
	firstCookie := unlockPasswordShare(t, handler, firstID, "correct horse")
	secondPath := "/api/public-share/" + url.PathEscape(secondID) + "/download/0"

	firstCookieForSecond := &http.Cookie{Name: shareUnlockCookiePrefix + secondID, Value: firstCookie.Value}
	response := callWithShareCookie(handler, http.MethodGet, secondPath, nil, "", firstCookieForSecond)
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("第一份分享的解锁凭据不应解锁第二份分享：HTTP %d，%s", response.Code, response.Body.String())
	}

	secondCookie := unlockPasswordShare(t, handler, secondID, "correct horse")
	response = callWithShareCookie(handler, http.MethodGet, secondPath, nil, "", secondCookie)
	if response.Code != http.StatusOK || response.Body.String() != "second" {
		t.Fatalf("第二份分享的凭据未解锁第二份分享：HTTP %d，内容=%q", response.Code, response.Body.String())
	}
}

func uploadPasswordProtectedFile(t *testing.T, handler http.Handler, name string, contents []byte) string {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("password", "correct horse"); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("files", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(contents); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, "/api/upload?expiresIn=24h", &body, writer.FormDataContentType(), true)
	if response.Code != http.StatusCreated {
		t.Fatalf("带密码上传失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	var result uploadResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("解析带密码上传响应失败：%v；内容=%s", err, response.Body.String())
	}
	if result.ShareID == "" {
		t.Fatalf("带密码上传响应缺少分享 ID：%+v", result)
	}
	return result.ShareID
}

func uploadPasswordProtectedFolder(t *testing.T, handler http.Handler, relativePath string, contents []byte) string {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("password", "correct horse"); err != nil {
		t.Fatal(err)
	}
	if err := writer.WriteField("paths", relativePath); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("files", filepath.Base(relativePath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(contents); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, "/api/folder-upload?conflict=rename", &body, writer.FormDataContentType(), true)
	if response.Code != http.StatusOK {
		t.Fatalf("带密码文件夹上传失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	var result struct {
		ShareID string `json:"shareId"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("解析带密码文件夹上传响应失败：%v；内容=%s", err, response.Body.String())
	}
	if result.ShareID == "" {
		t.Fatalf("带密码文件夹上传响应缺少分享 ID：%s", response.Body.String())
	}
	return result.ShareID
}

func unlockPasswordShare(t *testing.T, handler http.Handler, shareID, password string) *http.Cookie {
	t.Helper()
	path := "/api/public-share/" + url.PathEscape(shareID) + "/unlock"
	body, err := json.Marshal(map[string]string{"password": password})
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, path, bytes.NewReader(body), "application/json", false)
	if response.Code != http.StatusOK {
		t.Fatalf("解锁分享失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	cookies := response.Result().Cookies()
	if len(cookies) != 1 {
		t.Fatalf("解锁响应应设置单个 cookie：%v", cookies)
	}
	return cookies[0]
}

func callWithShareCookie(handler http.Handler, method, path string, body io.Reader, contentType string, cookie *http.Cookie) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, body)
	if contentType != "" {
		request.Header.Set("Content-Type", contentType)
	}
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
