package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/zhyzx35607/lanparcel/webui"
)

func TestUploadCreatesPublicShareAndQRCode(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("手机可读取的分享内容")
	share := uploadForShare(t, handler, "资料.txt", want, "24h")
	if share.ShareID == "" || share.ShareURL == "" || share.QRURL == "" || share.ExpiresAt == "" {
		t.Fatalf("上传响应缺少分享链接、二维码或有效期：%+v", share)
	}
	if got, err := os.ReadFile(filepath.Join(root, "资料.txt")); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("真实文件未落盘：err=%v 内容=%q", err, got)
	}

	page := call(handler, http.MethodGet, routePath(t, share.ShareURL), nil, "", false)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "/share.js") {
		t.Fatalf("匿名分享页不可用：HTTP %d，%s", page.Code, page.Body.String())
	}

	metadataResponse := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID), nil, "", false)
	if metadataResponse.Code != http.StatusOK {
		t.Fatalf("公开分享信息不可用：HTTP %d，%s", metadataResponse.Code, metadataResponse.Body.String())
	}
	var metadata publicShareMetadata
	if err := json.Unmarshal(metadataResponse.Body.Bytes(), &metadata); err != nil {
		t.Fatalf("公开分享信息无效：%v；内容=%s", err, metadataResponse.Body.String())
	}
	if metadata.ID != share.ShareID || metadata.Name != "资料.txt" || metadata.URL == "" || metadata.QRURL == "" || metadata.ItemCount != 1 || len(metadata.Files) != 1 || metadata.Files[0].Name != "资料.txt" || metadata.Files[0].Size != int64(len(want)) {
		t.Fatalf("公开分享信息不匹配：%+v", metadata)
	}
	file := call(handler, http.MethodGet, routePath(t, metadata.Files[0].DownloadURL), nil, "", false)
	if file.Code != http.StatusOK || !bytes.Equal(file.Body.Bytes(), want) {
		t.Fatalf("匿名下载内容错误：HTTP %d，内容=%q", file.Code, file.Body.Bytes())
	}

	qr := call(handler, http.MethodGet, routePath(t, metadata.QRURL), nil, "", false)
	if qr.Code != http.StatusOK || !strings.HasPrefix(qr.Header().Get("Content-Type"), "image/png") {
		t.Fatalf("二维码图片不可用：HTTP %d，Content-Type=%q", qr.Code, qr.Header().Get("Content-Type"))
	}
	config, err := png.DecodeConfig(bytes.NewReader(qr.Body.Bytes()))
	if err != nil || config.Width < 64 || config.Height < 64 {
		t.Fatalf("二维码响应不是有效 PNG：尺寸=%dx%d err=%v", config.Width, config.Height, err)
	}
}

func TestPublicShareExpiresWithUploadedFile(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share := uploadForShare(t, handler, "限时.txt", []byte("限时内容"), "100ms")
	expiresAt, err := time.Parse(time.RFC3339Nano, share.ExpiresAt)
	if err != nil {
		t.Fatalf("上传响应有效期无法解析：%q：%v", share.ExpiresAt, err)
	}
	if delay := time.Until(expiresAt); delay > 0 {
		time.Sleep(delay + 10*time.Millisecond)
	}
	page := call(handler, http.MethodGet, routePath(t, share.ShareURL), nil, "", false)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), "/share.js") {
		t.Fatalf("到期后的分享页面仍应可打开以展示失效提示：HTTP %d，%s", page.Code, page.Body.String())
	}
	download := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID)+"/download/0", nil, "", false)
	if download.Code != http.StatusGone {
		t.Fatalf("到期后的文件下载应停止提供：HTTP %d，%s", download.Code, download.Body.String())
	}
}

func TestTextShareCreateReadRecentAndExpiration(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	content := "fmt.Println(\"局域网分享\")"
	created := callJSON[struct {
		ID        string `json:"id"`
		URL       string `json:"url"`
		QRURL     string `json:"qrURL"`
		Type      string `json:"type"`
		Content   string `json:"content"`
		ExpiresAt string `json:"expiresAt"`
	}](t, handler, http.MethodPost, "/api/text-shares", `{"kind":"code","text":"fmt.Println(\"局域网分享\")"}`, true)
	if created.ID == "" || created.URL == "" || created.QRURL == "" || created.Type != "code" || created.Content != content || created.ExpiresAt == "" {
		t.Fatalf("文字分享响应缺少内容、地址或默认有效期：%+v", created)
	}

	public := call(handler, http.MethodGet, "/api/public-share/"+created.ID, nil, "", false)
	var publicShare publicShareResponse
	if public.Code != http.StatusOK {
		t.Fatalf("公开文字分享读取失败：HTTP %d，%s", public.Code, public.Body.String())
	}
	if err := json.Unmarshal(public.Body.Bytes(), &publicShare); err != nil {
		t.Fatalf("公开文字分享响应无效：%v；内容=%s", err, public.Body.String())
	}
	if publicShare.ID != created.ID || publicShare.Type != "code" || publicShare.Content != content {
		t.Fatalf("公开文字分享内容不匹配：%+v", publicShare)
	}
	qr := call(handler, http.MethodGet, routePath(t, created.QRURL), nil, "", false)
	if qr.Code != http.StatusOK || !strings.HasPrefix(qr.Header().Get("Content-Type"), "image/png") {
		t.Fatalf("文字分享二维码不可用：HTTP %d，Content-Type=%q", qr.Code, qr.Header().Get("Content-Type"))
	}

	recent := call(handler, http.MethodGet, "/api/text-shares", nil, "", true)
	if recent.Code != http.StatusOK || !strings.Contains(recent.Body.String(), created.ID) || strings.Contains(recent.Body.String(), content) {
		t.Fatalf("最近文字分享应提供元数据且不重复包含正文：HTTP %d，%s", recent.Code, recent.Body.String())
	}

	expiredAt := time.Now().Add(-time.Second)
	expired, err := handler.(*server).shares.CreateText("已失效", "text", "不应公开", &expiredAt)
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodGet, "/api/public-share/"+expired.ID, nil, "", false)
	if response.Code != http.StatusGone {
		t.Fatalf("到期文字分享 API 应返回 410：HTTP %d，%s", response.Code, response.Body.String())
	}
}

func TestFolderUploadCreatesOneShareWithBatchDownload(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{"资料/说明.txt": []byte("说明"), "照片/原图.bin": {0, 1, 2, 255}}
	share := uploadFolderShare(t, handler, want)
	if share.ShareID == "" || share.ShareURL == "" || share.QRURL == "" {
		t.Fatalf("文件夹上传响应缺少分享链接或二维码：%+v", share)
	}
	metadataResponse := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID), nil, "", false)
	if metadataResponse.Code != http.StatusOK {
		t.Fatalf("文件夹分享信息不可用：HTTP %d，%s", metadataResponse.Code, metadataResponse.Body.String())
	}
	var metadata publicShareMetadata
	if err := json.Unmarshal(metadataResponse.Body.Bytes(), &metadata); err != nil {
		t.Fatalf("文件夹分享信息无效：%v", err)
	}
	gotNames := make([]string, 0, len(metadata.Files))
	for _, file := range metadata.Files {
		gotNames = append(gotNames, filepath.Base(file.Name))
	}
	wantNames := []string{"说明.txt", "原图.bin"}
	if metadata.ID != share.ShareID || metadata.ItemCount != len(want) || !sameStrings(gotNames, wantNames) {
		t.Fatalf("文件夹分享未包含全部成员：%+v", metadata)
	}

	archive := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID)+"/zip", nil, "", false)
	if archive.Code != http.StatusOK || !strings.HasPrefix(archive.Header().Get("Content-Type"), "application/zip") {
		t.Fatalf("批量下载不可用：HTTP %d，Content-Type=%q，%s", archive.Code, archive.Header().Get("Content-Type"), archive.Body.String())
	}
	reader, err := zip.NewReader(bytes.NewReader(archive.Body.Bytes()), int64(archive.Body.Len()))
	if err != nil {
		t.Fatalf("批量下载不是有效 ZIP：%v", err)
	}
	gotFiles := make(map[string][]byte, len(reader.File))
	for _, file := range reader.File {
		stream, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		contents, readErr := io.ReadAll(stream)
		closeErr := stream.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("读取压缩文件 %q 失败：%v", file.Name, readErr)
		}
		gotFiles[filepath.Base(file.Name)] = contents
	}
	wantContents := make(map[string][]byte, len(want))
	for name, contents := range want {
		wantContents[filepath.Base(name)] = contents
	}
	if !reflect.DeepEqual(gotFiles, wantContents) {
		t.Fatalf("批量下载内容不匹配：%v", gotFiles)
	}
}

type uploadedShare struct {
	ShareID   string `json:"shareId"`
	ShareURL  string `json:"shareURL"`
	QRURL     string `json:"qrURL"`
	ExpiresAt string `json:"expiresAt"`
}

func uploadFolderShare(t *testing.T, handler http.Handler, files map[string][]byte) uploadedShare {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for relativePath, contents := range files {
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
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	query := url.Values{"conflict": {"rename"}}
	response := call(handler, http.MethodPost, "/api/folder-upload?"+query.Encode(), &body, writer.FormDataContentType(), true)
	if response.Code != http.StatusOK {
		t.Fatalf("文件夹上传失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	var result uploadedShare
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("解析文件夹上传响应失败：%v；内容=%s", err, response.Body.String())
	}
	return result
}

func sameStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	gotCopy := append([]string(nil), got...)
	wantCopy := append([]string(nil), want...)
	sort.Strings(gotCopy)
	sort.Strings(wantCopy)
	return reflect.DeepEqual(gotCopy, wantCopy)
}

type publicShareMetadata struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	URL       string `json:"url"`
	QRURL     string `json:"qrURL"`
	ExpiresAt string `json:"expiresAt"`
	ItemCount int    `json:"itemCount"`
	Files     []struct {
		Name        string `json:"name"`
		Size        int64  `json:"size"`
		DownloadURL string `json:"downloadURL"`
	} `json:"files"`
}

func uploadForShare(t *testing.T, handler http.Handler, name string, content []byte, expiresIn string) uploadedShare {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	query := url.Values{"expiresIn": {expiresIn}}
	response := call(handler, http.MethodPost, "/api/upload?"+query.Encode(), &body, writer.FormDataContentType(), true)
	if response.Code != http.StatusCreated {
		t.Fatalf("上传失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	var result struct {
		Files []uploadedShare `json:"files"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || len(result.Files) != 1 {
		t.Fatalf("上传响应无效：err=%v 内容=%s", err, response.Body.String())
	}
	return result.Files[0]
}

func routePath(t *testing.T, rawURL string) string {
	t.Helper()
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Path == "" {
		t.Fatalf("分享地址无效：%q：%v", rawURL, err)
	}
	return parsed.RequestURI()
}
