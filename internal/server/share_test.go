package server

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image/png"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/makiuchi-d/gozxing"
	qrreader "github.com/makiuchi-d/gozxing/qrcode"
	"github.com/zhyzx35607/lanparcel/qr_share"
	"github.com/zhyzx35607/lanparcel/text_transfer"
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

func TestRepeatedSingleFileUploadsPreserveSameNamedFiles(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}

	postUpload := func(contents []byte) uploadResponse {
		t.Helper()
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("files", "same.txt")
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
			t.Fatalf("上传失败：HTTP %d，%s", response.Code, response.Body.String())
		}
		var result uploadResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatalf("解析上传响应失败：%v；内容=%s", err, response.Body.String())
		}
		if len(result.Files) != 1 || result.CreatedAt.IsZero() {
			t.Fatalf("上传响应文件数错误：%+v", result.Files)
		}
		return result
	}

	wants := [][]byte{[]byte("first upload"), []byte("second upload")}
	first, second := postUpload(wants[0]), postUpload(wants[1])
	if first.Files[0].Name != "same.txt" || second.Files[0].Name != "same (1).txt" || first.Files[0].Path == second.Files[0].Path {
		t.Fatalf("重名上传应分配不同路径且递增重命名：first=%+v second=%+v", first.Files[0], second.Files[0])
	}
	if first.ShareID == "" || second.ShareID == "" || first.ShareID == second.ShareID {
		t.Fatalf("每次上传应创建独立分享：first=%q second=%q", first.ShareID, second.ShareID)
	}

	for index, result := range []uploadResponse{first, second} {
		file := result.Files[0]
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file.Path)))
		if err != nil || !bytes.Equal(got, wants[index]) {
			t.Fatalf("上传文件内容被覆盖：path=%q err=%v content=%q", file.Path, err, got)
		}
		metadata := call(handler, http.MethodGet, "/api/public-share/"+result.ShareID, nil, "", false)
		if metadata.Code != http.StatusOK {
			t.Fatalf("读取上传分享失败：HTTP %d，%s", metadata.Code, metadata.Body.String())
		}
		var share publicShareMetadata
		if err := json.Unmarshal(metadata.Body.Bytes(), &share); err != nil || len(share.Files) != 1 {
			t.Fatalf("分享应仅包含本次上传文件：err=%v share=%+v", err, share)
		}
		download := call(handler, http.MethodGet, routePath(t, share.Files[0].DownloadURL), nil, "", false)
		if download.Code != http.StatusOK || !bytes.Equal(download.Body.Bytes(), wants[index]) {
			t.Fatalf("本次上传分享下载内容错误：HTTP %d 内容=%q", download.Code, download.Body.Bytes())
		}
	}

	history := call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
	var listed struct {
		Items []struct {
			Name string `json:"name"`
		} `json:"items"`
	}
	if history.Code != http.StatusOK || json.Unmarshal(history.Body.Bytes(), &listed) != nil || len(listed.Items) != 2 {
		t.Fatalf("两次成功上传应各自产生最近传输记录：HTTP %d，%s", history.Code, history.Body.String())
	}
}

func TestPublicMediaAndTextPreviews(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}

	media := []struct {
		name        string
		contentType string
		content     []byte
	}{
		{name: "照片.jpg", contentType: "image/jpeg", content: []byte{0xff, 0xd8, 0xff, 0x10, 0x20, 0x30, 0xff, 0xd9}},
		{name: "照片.JPEG", contentType: "image/jpeg", content: []byte{0xff, 0xd8, 0xff, 0x40, 0x50, 0x60, 0xff, 0xd9}},
		{name: "图片.png", contentType: "image/png", content: []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a, 1, 2, 3, 4}},
		{name: "图片.webp", contentType: "image/webp", content: []byte("RIFF\x10\x00\x00\x00WEBPVP8L\x04\x00\x00\x00\x00\x01\x02\x03")},
		{name: "图片.WEBP", contentType: "image/webp", content: []byte("RIFF\x10\x00\x00\x00WEBPVP8L\x04\x00\x00\x00\x00\x04\x05\x06")},
		{name: "试听.mp3", contentType: "audio/mpeg", content: []byte("ID3\x04\x00\x00\x00\x00\x00\x00\x10\x11\x12\x13\x14\x15\x16\x17")},
	}
	for _, sample := range media {
		t.Run(sample.name, func(t *testing.T) {
			share := uploadForShare(t, handler, sample.name, sample.content, "24h")
			metadata := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID), nil, "", false)
			if metadata.Code != http.StatusOK {
				t.Fatalf("分享详情读取失败：HTTP %d，%s", metadata.Code, metadata.Body.String())
			}
			var detail publicShareMetadata
			if err := json.Unmarshal(metadata.Body.Bytes(), &detail); err != nil {
				t.Fatal(err)
			}
			if len(detail.Files) != 1 || detail.Files[0].PreviewURL == "" {
				t.Fatalf("%s 缺少预览地址：%+v", sample.name, detail.Files)
			}

			previewPath := routePath(t, detail.Files[0].PreviewURL)
			preview := call(handler, http.MethodGet, previewPath, nil, "", false)
			if preview.Code != http.StatusOK || preview.Header().Get("Content-Type") != sample.contentType || !strings.HasPrefix(preview.Header().Get("Content-Disposition"), "inline") || preview.Header().Get("X-Content-Type-Options") != "nosniff" || !bytes.Equal(preview.Body.Bytes(), sample.content) {
				t.Fatalf("%s 预览响应不匹配：HTTP %d，头=%v，内容=%x", sample.name, preview.Code, preview.Header(), preview.Body.Bytes())
			}

			head := call(handler, http.MethodHead, previewPath, nil, "", false)
			if head.Code != http.StatusOK || head.Header().Get("Content-Type") != sample.contentType || head.Header().Get("Content-Length") != strconv.Itoa(len(sample.content)) || head.Header().Get("Content-Disposition") != preview.Header().Get("Content-Disposition") || head.Body.Len() != 0 {
				t.Fatalf("%s HEAD 预览响应不匹配：HTTP %d，头=%v，内容=%x", sample.name, head.Code, head.Header(), head.Body.Bytes())
			}

			download := call(handler, http.MethodGet, routePath(t, detail.Files[0].DownloadURL), nil, "", false)
			if download.Code != http.StatusOK || !strings.HasPrefix(download.Header().Get("Content-Disposition"), "attachment") || !bytes.Equal(download.Body.Bytes(), sample.content) {
				t.Fatalf("%s 下载应返回完整源文件：HTTP %d，头=%v，内容=%x", sample.name, download.Code, download.Header(), download.Body.Bytes())
			}

			request := httptest.NewRequest(http.MethodGet, previewPath, nil)
			rangeHeader := "bytes=2-5"
			rangeStart, rangeEnd := 2, 6
			if strings.HasSuffix(sample.name, ".mp3") {
				// 浏览器跳播音频时会请求目标偏移到文件末尾的字节范围。
				rangeHeader = "bytes=8-"
				rangeStart, rangeEnd = 8, len(sample.content)
			}
			request.Header.Set("Range", rangeHeader)
			ranged := httptest.NewRecorder()
			handler.ServeHTTP(ranged, request)
			wantContentRange := "bytes " + strconv.Itoa(rangeStart) + "-" + strconv.Itoa(rangeEnd-1) + "/" + strconv.Itoa(len(sample.content))
			if ranged.Code != http.StatusPartialContent || ranged.Header().Get("Content-Range") != wantContentRange || !bytes.Equal(ranged.Body.Bytes(), sample.content[rangeStart:rangeEnd]) {
				t.Fatalf("%s Range 响应不匹配：HTTP %d，Content-Range=%q，内容=%x", sample.name, ranged.Code, ranged.Header().Get("Content-Range"), ranged.Body.Bytes())
			}
		})
	}

	textFiles := []struct {
		name    string
		content []byte
	}{
		{name: "说明.txt", content: []byte("文本内容保持原样。\n")},
		{name: "说明.md", content: []byte("<script>alert(1)</script>\n# 标题\n")},
		{name: "数据.json", content: []byte(`{"message":"纯文本预览"}`)},
		{name: "表格.csv", content: []byte("姓名,备注\r\n小明,\"<script>alert(1)</script>\"\r\n")},
		{name: "表格.CSV", content: []byte("名称,数量\n资料,2\n")},
		{name: "服务.log", content: []byte("2026-12-22 服务启动\nINFO <b>纯文本</b>\n")},
		{name: "服务.LOG", content: []byte("INFO 大写扩展名日志\n")},
	}
	for _, sample := range textFiles {
		t.Run(sample.name, func(t *testing.T) {
			textShare := uploadForShare(t, handler, sample.name, sample.content, "24h")
			metadata := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(textShare.ShareID), nil, "", false)
			if metadata.Code != http.StatusOK {
				t.Fatalf("文本分享详情读取失败：HTTP %d，%s", metadata.Code, metadata.Body.String())
			}
			var detail publicShareMetadata
			if err := json.Unmarshal(metadata.Body.Bytes(), &detail); err != nil {
				t.Fatal(err)
			}
			if len(detail.Files) != 1 || detail.Files[0].PreviewURL == "" {
				t.Fatalf("%s 缺少预览地址：%+v", sample.name, detail.Files)
			}
			previewPath := routePath(t, detail.Files[0].PreviewURL)
			preview := call(handler, http.MethodGet, previewPath, nil, "", false)
			if preview.Code != http.StatusOK || preview.Header().Get("Content-Type") != "text/plain; charset=utf-8" || preview.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(preview.Header().Get("Content-Disposition"), "inline") || !bytes.Equal(preview.Body.Bytes(), sample.content) {
				t.Fatalf("%s 文本预览响应不匹配：HTTP %d，头=%v，内容=%q", sample.name, preview.Code, preview.Header(), preview.Body.Bytes())
			}
			if preview.Header().Get("X-Preview-Truncated") != "" {
				t.Fatalf("未截断的文本预览不应标记截断：头=%v", preview.Header())
			}
			head := call(handler, http.MethodHead, previewPath, nil, "", false)
			if head.Code != http.StatusOK || head.Header().Get("Content-Type") != preview.Header().Get("Content-Type") || head.Header().Get("Content-Length") != strconv.Itoa(len(sample.content)) || head.Header().Get("Content-Disposition") != preview.Header().Get("Content-Disposition") || head.Header().Get("X-Content-Type-Options") != "nosniff" || head.Body.Len() != 0 {
				t.Fatalf("%s HEAD 文本预览响应不匹配：HTTP %d，头=%v，内容=%q", sample.name, head.Code, head.Header(), head.Body.Bytes())
			}

			download := call(handler, http.MethodGet, routePath(t, detail.Files[0].DownloadURL), nil, "", false)
			if download.Code != http.StatusOK || !strings.HasPrefix(download.Header().Get("Content-Disposition"), "attachment") || !bytes.Equal(download.Body.Bytes(), sample.content) {
				t.Fatalf("文本文件应保持原下载行为：HTTP %d，头=%v，内容=%q", download.Code, download.Header(), download.Body.Bytes())
			}
		})
	}

	for _, name := range []string{"page.html", "archive.zip"} {
		t.Run(name, func(t *testing.T) {
			unsupportedShare := uploadForShare(t, handler, name, []byte("not previewable"), "24h")
			metadata := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(unsupportedShare.ShareID), nil, "", false)
			var detail publicShareMetadata
			if metadata.Code != http.StatusOK || json.Unmarshal(metadata.Body.Bytes(), &detail) != nil || len(detail.Files) != 1 || detail.Files[0].PreviewURL != "" {
				t.Fatalf("不支持的扩展名不应提供预览地址：HTTP %d，%s", metadata.Code, metadata.Body.String())
			}
			preview := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(unsupportedShare.ShareID)+"/preview/0", nil, "", false)
			if preview.Code != http.StatusNotFound {
				t.Fatalf("不支持的扩展名不应通过预览接口返回：HTTP %d，%s", preview.Code, preview.Body.String())
			}
		})
	}
}

func TestPublicShareWebPPreviewAvailability(t *testing.T) {
	testPublicSharePreviewAvailability(t, "photo.webp")
}

func TestPublicShareTextPreviewAvailability(t *testing.T) {
	for _, name := range []string{"note.txt", "table.csv", "service.LOG"} {
		t.Run(name, func(t *testing.T) {
			testPublicSharePreviewAvailability(t, name)
		})
	}
}

func testPublicSharePreviewAvailability(t *testing.T, name string) {
	t.Helper()
	expiredAt := time.Now().Add(-time.Minute)
	tests := []struct {
		name           string
		expiresAt      *time.Time
		prepare        func(*server, qr_share.Share) error
		wantStatusCode int
	}{
		{name: "expired share", expiresAt: &expiredAt, wantStatusCode: http.StatusGone},
		{
			name: "closed share",
			prepare: func(app *server, share qr_share.Share) error {
				_, err := app.shares.Close(share.ID)
				return err
			},
			wantStatusCode: http.StatusGone,
		},
		{
			name: "expired file",
			prepare: func(app *server, share qr_share.Share) error {
				return app.expiration.Set([]string{share.Files[0].Path}, expiredAt)
			},
			wantStatusCode: http.StatusGone,
		},
		{
			name: "missing file",
			prepare: func(app *server, share qr_share.Share) error {
				return os.Remove(filepath.Join(app.root, share.Files[0].Path))
			},
			wantStatusCode: http.StatusNoContent,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			root := t.TempDir()
			handler, err := New(root, "owner-secret", webui.FS())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(root, name), []byte("source preview bytes"), 0600); err != nil {
				t.Fatal(err)
			}
			app := handler.(*server)
			share, err := app.shares.Create(name, []qr_share.File{{Path: name, Name: name}}, test.expiresAt)
			if err != nil {
				t.Fatal(err)
			}
			if test.prepare != nil {
				if err := test.prepare(app, share); err != nil {
					t.Fatal(err)
				}
			}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				response := call(handler, method, "/api/public-share/"+url.PathEscape(share.ID)+"/preview/0", nil, "", false)
				if response.Code != test.wantStatusCode || bytes.Contains(response.Body.Bytes(), []byte("source preview bytes")) {
					t.Fatalf("%s 不可用文件预览响应错误：HTTP %d，头=%v，内容=%q", method, response.Code, response.Header(), response.Body.Bytes())
				}
				if test.wantStatusCode == http.StatusNoContent && (response.Header().Get("X-Preview-Error") != "unavailable" || response.Body.Len() != 0) {
					t.Fatalf("%s 缺失文件应报告 unavailable：头=%v，内容=%q", method, response.Header(), response.Body.Bytes())
				}
			}
		})
	}
}

func TestPublicShareTextPreviewTruncatesAtUTF8Boundary(t *testing.T) {
	for _, extension := range []string{".txt", ".md", ".json", ".csv", ".log"} {
		t.Run(extension, func(t *testing.T) {
			handler, err := New(t.TempDir(), "owner-secret", webui.FS())
			if err != nil {
				t.Fatal(err)
			}
			contents := append(bytes.Repeat([]byte("a"), shareTextPreviewLimit-1), []byte("中remaining")...)
			share := uploadForShare(t, handler, "large"+extension, contents, "24h")
			metadata := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID), nil, "", false)
			var detail publicShareMetadata
			if metadata.Code != http.StatusOK || json.Unmarshal(metadata.Body.Bytes(), &detail) != nil || len(detail.Files) != 1 || detail.Files[0].PreviewURL == "" {
				t.Fatalf("大文本分享详情不可用：HTTP %d，%s", metadata.Code, metadata.Body.String())
			}
			previewPath := routePath(t, detail.Files[0].PreviewURL)
			preview := call(handler, http.MethodGet, previewPath, nil, "", false)
			wantPreview := bytes.Repeat([]byte("a"), shareTextPreviewLimit-1)
			if preview.Code != http.StatusOK || preview.Header().Get("Content-Type") != "text/plain; charset=utf-8" || preview.Header().Get("X-Preview-Truncated") != "true" || preview.Header().Get("Content-Length") != strconv.Itoa(len(wantPreview)) || len(preview.Body.Bytes()) > shareTextPreviewLimit || !utf8.Valid(preview.Body.Bytes()) || !bytes.Equal(preview.Body.Bytes(), wantPreview) {
				t.Fatalf("大文本预览应在 UTF-8 边界截断：HTTP %d，头=%v，内容长度=%d", preview.Code, preview.Header(), preview.Body.Len())
			}
			head := call(handler, http.MethodHead, previewPath, nil, "", false)
			if head.Code != http.StatusOK || head.Header().Get("Content-Length") != strconv.Itoa(len(wantPreview)) || head.Header().Get("X-Preview-Truncated") != "true" || head.Body.Len() != 0 {
				t.Fatalf("大文本 HEAD 预览应返回截断元数据而不含正文：HTTP %d，头=%v，内容长度=%d", head.Code, head.Header(), head.Body.Len())
			}
			download := call(handler, http.MethodGet, routePath(t, detail.Files[0].DownloadURL), nil, "", false)
			if download.Code != http.StatusOK || !bytes.Equal(download.Body.Bytes(), contents) {
				t.Fatalf("截断预览不应改变下载内容：HTTP %d，内容长度=%d/%d", download.Code, download.Body.Len(), len(contents))
			}
		})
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
	metadataResponse := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID), nil, "", false)
	if metadataResponse.Code != http.StatusOK {
		t.Fatalf("到期后的分享详情不可用：HTTP %d，%s", metadataResponse.Code, metadataResponse.Body.String())
	}
	var metadata struct {
		Expired   bool              `json:"expired"`
		Name      string            `json:"name"`
		ItemCount int               `json:"itemCount"`
		Files     []publicShareFile `json:"files"`
	}
	if err := json.Unmarshal(metadataResponse.Body.Bytes(), &metadata); err != nil {
		t.Fatal(err)
	}
	if !metadata.Expired || metadata.Name != "" || metadata.ItemCount != 0 || len(metadata.Files) != 0 || strings.Contains(metadataResponse.Body.String(), "限时.txt") {
		t.Fatalf("到期后的详情仍暴露文件或下载地址：%s", metadataResponse.Body.String())
	}
	download := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID)+"/download/0", nil, "", false)
	if download.Code != http.StatusGone {
		t.Fatalf("到期后的文件下载应停止提供：HTTP %d，%s", download.Code, download.Body.String())
	}
	preview := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID)+"/preview/0", nil, "", false)
	if preview.Code != http.StatusGone {
		t.Fatalf("到期后的文件预览应停止提供：HTTP %d，%s", preview.Code, preview.Body.String())
	}
	qr := call(handler, http.MethodGet, "/api/share/"+url.PathEscape(share.ShareID)+"/qr.png", nil, "", false)
	if qr.Code != http.StatusGone {
		t.Fatalf("到期后的二维码应停止提供：HTTP %d，%s", qr.Code, qr.Body.String())
	}
}

func TestPublicShareDownloadStopsWhenFileExpiresMidTransfer(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	app := handler.(*server)
	want := bytes.Repeat([]byte("文件内容"), 64*1024)
	share := uploadForShare(t, handler, "传输中到期.bin", want, "24h")

	recorder := httptest.NewRecorder()
	writer := &expireAfterFirstWrite{ResponseWriter: recorder, expire: func() {
		if err := app.expiration.Set([]string{"传输中到期.bin"}, time.Now().Add(-time.Second)); err != nil {
			t.Errorf("设置文件到期时间失败：%v", err)
		}
	}}
	request := httptest.NewRequest(http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID)+"/download/0", nil)
	handler.ServeHTTP(writer, request)
	if recorder.Code != http.StatusOK || recorder.Body.Len() == 0 || recorder.Body.Len() >= len(want) {
		t.Fatalf("传输中到期后应截断响应正文：HTTP %d，已发送 %d/%d 字节", recorder.Code, recorder.Body.Len(), len(want))
	}
}

type expireAfterFirstWrite struct {
	http.ResponseWriter
	expire func()
	done   bool
}

func (w *expireAfterFirstWrite) Write(contents []byte) (int, error) {
	written, err := w.ResponseWriter.Write(contents)
	if written > 0 && !w.done {
		w.done = true
		w.expire()
	}
	return written, err
}

func TestExpiredTextShareHidesContentsAndRejectsDownloads(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	app := handler.(*server)

	created := callJSON[struct {
		ID        string    `json:"id"`
		Type      string    `json:"type"`
		Text      string    `json:"text"`
		ExpiresAt time.Time `json:"expiresAt"`
	}](t, handler, http.MethodPost, "/api/share-links", `{"text":"临时文字内容","shareExpiresIn":"10m"}`, true)
	if created.ID == "" || created.Type != "text" || created.Text != "临时文字内容" || time.Until(created.ExpiresAt) < 9*time.Minute {
		t.Fatalf("文字分享创建结果无效：%+v", created)
	}

	expiredAt := time.Now().Add(-time.Second)
	expired, err := app.shares.CreateText("已过期文字", "text", "不可再读取的文字", &expiredAt)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/public-share/" + url.PathEscape(expired.ID)
	response := call(handler, http.MethodGet, path, nil, "", false)
	if response.Code != http.StatusOK || strings.Contains(response.Body.String(), "不可再读取的文字") {
		t.Fatalf("过期详情应保留失效状态但隐藏文字：HTTP %d，%s", response.Code, response.Body.String())
	}
	var metadata struct {
		Expired bool              `json:"expired"`
		Text    string            `json:"text"`
		Files   []publicShareFile `json:"files"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &metadata); err != nil {
		t.Fatal(err)
	}
	if !metadata.Expired || metadata.Text != "" || len(metadata.Files) != 0 {
		t.Fatalf("过期分享仍暴露了内容：%+v", metadata)
	}
	downloading := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(expired.ID)+"/download/0", nil, "", false)
	if downloading.Code != http.StatusGone {
		t.Fatalf("过期分享下载应被拒绝：HTTP %d，%s", downloading.Code, downloading.Body.String())
	}
	qr := call(handler, http.MethodGet, "/api/share/"+url.PathEscape(expired.ID)+"/qr.png", nil, "", false)
	if qr.Code != http.StatusGone {
		t.Fatalf("过期分享二维码应停止提供：HTTP %d，%s", qr.Code, qr.Body.String())
	}
}

func TestTextShareRejectsContentOverLimit(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(struct {
		Text string `json:"text"`
	}{Text: strings.Repeat("x", text_transfer.MaxTextBytes+1)})
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, "/api/share-links", bytes.NewReader(body), "application/json", true)
	if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "256 KiB") {
		t.Fatalf("超出 256 KiB 的文字分享应被拒绝：HTTP %d，%s", response.Code, response.Body.String())
	}
}

func TestParseShareExpirationKeepsExistingChoices(t *testing.T) {
	now := time.Date(2026, time.December, 10, 12, 30, 0, 0, time.Local)
	today := now.In(time.Local)
	year, month, day := today.Date()
	cases := []struct {
		name      string
		choice    string
		customAt  string
		want      *time.Time
		specified bool
	}{
		{name: "默认不限期"},
		{name: "新增十分钟", choice: "10m", want: ptrTime(now.Add(10 * time.Minute)), specified: true},
		{name: "原有一小时", choice: "1h", want: ptrTime(now.Add(time.Hour)), specified: true},
		{name: "原有今天结束前", choice: "today", want: ptrTime(time.Date(year, month, day+1, 0, 0, 0, 0, time.Local)), specified: true},
		{name: "原有二十四小时", choice: "24h", want: ptrTime(now.Add(24 * time.Hour)), specified: true},
		{name: "原有不限期", choice: "never", specified: true},
		{name: "原有自定义时间", choice: "custom", customAt: "2026-12-12T00:00:00Z", want: ptrTime(time.Date(2026, time.December, 12, 0, 0, 0, 0, time.UTC)), specified: true},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			got, specified, err := parseShareExpiration(test.choice, test.customAt, now)
			if err != nil || specified != test.specified {
				t.Fatalf("有效期解析结果不匹配：specified=%v err=%v", specified, err)
			}
			if (got == nil) != (test.want == nil) || got != nil && !got.Equal(*test.want) {
				t.Fatalf("到期时间不匹配：got=%v want=%v", got, test.want)
			}
		})
	}
}

func ptrTime(value time.Time) *time.Time { return &value }

func TestUnlimitedShareRemainsAvailable(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("不过期文件内容")
	if err := os.WriteFile(filepath.Join(root, "不限期.txt"), want, 0600); err != nil {
		t.Fatal(err)
	}
	share := callJSON[struct {
		ID        string     `json:"id"`
		ExpiresAt *time.Time `json:"expiresAt"`
		Files     []struct {
			DownloadURL string `json:"downloadURL"`
		} `json:"files"`
	}](t, handler, http.MethodPost, "/api/share-links", `{"paths":["不限期.txt"],"shareExpiresIn":"never"}`, true)
	if share.ID == "" || share.ExpiresAt != nil || len(share.Files) != 1 {
		t.Fatalf("不限期分享创建结果无效：%+v", share)
	}
	downloading := call(handler, http.MethodGet, routePath(t, share.Files[0].DownloadURL), nil, "", false)
	if downloading.Code != http.StatusOK || !bytes.Equal(downloading.Body.Bytes(), want) {
		t.Fatalf("不限期分享未能下载：HTTP %d，%q", downloading.Code, downloading.Body.Bytes())
	}
}

func TestTextShareCreateReadRecentAndExpiration(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	content := "fmt.Println(\"局域网分享\")"
	created := callJSON[struct {
		ID        string    `json:"id"`
		URL       string    `json:"url"`
		QRURL     string    `json:"qrURL"`
		Type      string    `json:"type"`
		Content   string    `json:"content"`
		CreatedAt time.Time `json:"createdAt"`
		ExpiresAt string    `json:"expiresAt"`
	}](t, handler, http.MethodPost, "/api/text-shares", `{"kind":"code","text":"fmt.Println(\"局域网分享\")"}`, true)
	if created.ID == "" || created.URL == "" || created.QRURL == "" || created.Type != "code" || created.Content != content || created.CreatedAt.IsZero() || created.ExpiresAt == "" {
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
	if response.Code != http.StatusOK {
		t.Fatalf("到期文字分享状态不可用：HTTP %d，%s", response.Code, response.Body.String())
	}
	var expiredShare publicShareResponse
	if err := json.Unmarshal(response.Body.Bytes(), &expiredShare); err != nil {
		t.Fatalf("到期文字分享响应无效：%v；内容=%s", err, response.Body.String())
	}
	if !expiredShare.Expired || expiredShare.Name != "" || expiredShare.Content != "" || strings.Contains(response.Body.String(), "不应公开") {
		t.Fatalf("到期文字分享仍暴露了内容：%s", response.Body.String())
	}
}

func TestFolderUploadCreatesOneShareWithBatchDownload(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{"资料/说明.txt": []byte("说明"), "照片/原图.bin": {0, 1, 2, 255}}
	share := uploadFolderShare(t, handler, want)
	if share.ShareID == "" || share.ShareURL == "" || share.QRURL == "" || share.CreatedAt.IsZero() {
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
	for index, file := range metadata.Files {
		contents, ok := want[file.Name]
		if !ok {
			t.Fatalf("分享元数据包含未知文件：%q", file.Name)
		}
		expectedDownloadURL := "/api/public-share/" + share.ShareID + "/download/" + strconv.Itoa(index)
		if file.DownloadURL != expectedDownloadURL {
			t.Fatalf("文件下载地址与元数据索引不一致：got=%q want=%q", file.DownloadURL, expectedDownloadURL)
		}
		download := call(handler, http.MethodGet, routePath(t, file.DownloadURL), nil, "", false)
		if download.Code != http.StatusOK || !bytes.Equal(download.Body.Bytes(), contents) {
			t.Fatalf("文件 %q 下载内容不匹配：HTTP %d，内容=%q", file.Name, download.Code, download.Body.Bytes())
		}
		disposition, params, err := mime.ParseMediaType(download.Header().Get("Content-Disposition"))
		if err != nil || disposition != "attachment" || params["filename"] != filepath.Base(file.Name) {
			t.Fatalf("文件 %q 未作为附件返回：Content-Disposition=%q，err=%v", file.Name, download.Header().Get("Content-Disposition"), err)
		}
	}

	aliasResponse := call(handler, http.MethodGet, "/api/share/"+url.PathEscape(share.ShareID), nil, "", false)
	if aliasResponse.Code != http.StatusOK {
		t.Fatalf("分享元数据兼容地址不可用：HTTP %d，%s", aliasResponse.Code, aliasResponse.Body.String())
	}
	var alias publicShareResponse
	if err := json.Unmarshal(aliasResponse.Body.Bytes(), &alias); err != nil {
		t.Fatalf("分享元数据兼容地址响应无效：%v", err)
	}
	var canonical publicShareResponse
	if err := json.Unmarshal(metadataResponse.Body.Bytes(), &canonical); err != nil {
		t.Fatalf("分享元数据响应无效：%v", err)
	}
	if !reflect.DeepEqual(alias, canonical) {
		t.Fatalf("分享元数据兼容地址与公开地址不一致：canonical=%+v alias=%+v", canonical, alias)
	}

	qr := call(handler, http.MethodGet, routePath(t, metadata.QRURL), nil, "", false)
	if qr.Code != http.StatusOK || !strings.HasPrefix(qr.Header().Get("Content-Type"), "image/png") {
		t.Fatalf("文件夹分享二维码不可用：HTTP %d，Content-Type=%q", qr.Code, qr.Header().Get("Content-Type"))
	}
	if got := decodeQRCodeText(t, qr.Body.Bytes()); got != metadata.URL {
		t.Fatalf("二维码内容与分享地址不一致：got=%q want=%q", got, metadata.URL)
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

	selectedIndices := make([]int, 0, len(want))
	wantSelected := make(map[string][]byte, len(want))
	for i, file := range metadata.Files {
		if contents, ok := want[file.Name]; ok {
			selectedIndices = append(selectedIndices, i)
			wantSelected[file.Name] = contents
		}
	}
	if len(selectedIndices) != 2 {
		t.Fatalf("分享元数据中未找到两个待选文件：indices=%v files=%+v", selectedIndices, metadata.Files)
	}
	requestBody, err := json.Marshal(struct {
		Indices []int  `json:"indices"`
		Name    string `json:"name"`
	}{Indices: selectedIndices, Name: "挑选内容包"})
	if err != nil {
		t.Fatal(err)
	}
	selected := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ShareID)+"/zip", bytes.NewReader(requestBody), "application/json", false)
	if selected.Code != http.StatusOK {
		t.Fatalf("下载选中分享文件失败：HTTP %d，%s", selected.Code, selected.Body.String())
	}
	_, disposition, err := mime.ParseMediaType(selected.Header().Get("Content-Disposition"))
	if err != nil || disposition["filename"] != "挑选内容包.zip" {
		t.Fatalf("选中项压缩包名称错误：filename=%q，err=%v", disposition["filename"], err)
	}
	selectedZIP, err := zip.NewReader(bytes.NewReader(selected.Body.Bytes()), int64(selected.Body.Len()))
	if err != nil {
		t.Fatalf("选中项不是有效 ZIP：%v", err)
	}
	if len(selectedZIP.File) != len(wantSelected) {
		t.Fatalf("选中项压缩包文件数错误：entries=%d want=%d", len(selectedZIP.File), len(wantSelected))
	}
	gotSelected := make(map[string][]byte, len(selectedZIP.File))
	for _, item := range selectedZIP.File {
		selectedFile, err := item.Open()
		if err != nil {
			t.Fatal(err)
		}
		contents, readErr := io.ReadAll(selectedFile)
		closeErr := selectedFile.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("读取选中项 %q 失败：read err=%v，close err=%v", item.Name, readErr, closeErr)
		}
		gotSelected[item.Name] = contents
	}
	if !reflect.DeepEqual(gotSelected, wantSelected) {
		t.Fatalf("选中项压缩内容不匹配：got=%q want=%q", gotSelected, wantSelected)
	}
}

func TestPublicShareURLsHonorForwardedHTTPS(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", "代理.txt")
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("代理后的分享地址")
	if _, err := part.Write(want); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/api/upload?expiresIn=24h", &body)
	request.Host = "lanparcel.internal:8080"
	request.Header.Set("Content-Type", writer.FormDataContentType())
	request.Header.Set("X-Lanparcel-Token", "owner-secret")
	request.Header.Set("X-Forwarded-Proto", "https")
	request.Header.Set("X-Forwarded-Host", "lan.example.test:8443")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("代理 HTTPS 上传失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	var uploaded uploadResponse
	if err := json.Unmarshal(response.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("解析代理 HTTPS 上传响应失败：%v", err)
	}
	expectedShareURL := "https://lan.example.test:8443/s/" + uploaded.ShareID
	expectedQRURL := "https://lan.example.test:8443/api/share/" + uploaded.ShareID + "/qr.png"
	if uploaded.ShareURL != expectedShareURL || uploaded.QRURL != expectedQRURL {
		t.Fatalf("代理 HTTPS 上传地址错误：shareURL=%q qrURL=%q", uploaded.ShareURL, uploaded.QRURL)
	}

	metadataRequest := httptest.NewRequest(http.MethodGet, "/api/public-share/"+url.PathEscape(uploaded.ShareID), nil)
	metadataRequest.Host = "lanparcel.internal:8080"
	metadataRequest.Header.Set("X-Forwarded-Proto", "https")
	metadataRequest.Header.Set("X-Forwarded-Host", "lan.example.test:8443")
	metadataResponse := httptest.NewRecorder()
	handler.ServeHTTP(metadataResponse, metadataRequest)
	if metadataResponse.Code != http.StatusOK {
		t.Fatalf("代理 HTTPS 分享详情读取失败：HTTP %d，%s", metadataResponse.Code, metadataResponse.Body.String())
	}
	var metadata publicShareResponse
	if err := json.Unmarshal(metadataResponse.Body.Bytes(), &metadata); err != nil {
		t.Fatalf("解析代理 HTTPS 分享详情失败：%v", err)
	}
	if metadata.URL != expectedShareURL || metadata.ShareURL != expectedShareURL || metadata.QRURL != expectedQRURL || metadata.ZipURL != "https://lan.example.test:8443/s/"+uploaded.ShareID+"/zip" {
		t.Fatalf("代理 HTTPS 分享详情地址错误：%+v", metadata)
	}
}

func TestPublicShareSelectedZIPRejectsInvalidIndices(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share := uploadForShare(t, handler, "selected.txt", []byte("selected"), "24h")
	path := "/api/public-share/" + url.PathEscape(share.ShareID) + "/zip"
	tests := []struct {
		name    string
		indices []int
	}{
		{name: "empty"},
		{name: "negative", indices: []int{-1}},
		{name: "out of range", indices: []int{1}},
		{name: "duplicate", indices: []int{0, 0}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body, err := json.Marshal(struct {
				Indices []int `json:"indices"`
			}{Indices: test.indices})
			if err != nil {
				t.Fatal(err)
			}
			response := call(handler, http.MethodPost, path, bytes.NewReader(body), "application/json", false)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("无效文件索引应被拒绝：HTTP %d，%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestPublicShareSelectedZIPRejectsClosedShare(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share := uploadForShare(t, handler, "selected.txt", []byte("selected"), "24h")
	if _, err := handler.(*server).shares.Close(share.ShareID); err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ShareID)+"/zip", bytes.NewBufferString(`{"indices":[0]}`), "application/json", false)
	if response.Code != http.StatusGone {
		t.Fatalf("已结束分享不能打包下载：HTTP %d，%s", response.Code, response.Body.String())
	}
	preview := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID)+"/preview/0", nil, "", false)
	if preview.Code != http.StatusGone {
		t.Fatalf("已结束分享不能读取文件预览：HTTP %d，%s", preview.Code, preview.Body.String())
	}
}

func TestPublicShareSelectedZIPContainsOnlySelectedNestedPaths(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{
		"docs/report.txt":   []byte("document report"),
		"images/report.txt": []byte("image report"),
		"notes/report.txt":  []byte("unselected report"),
	}
	share := uploadFolderShare(t, handler, want)
	metadataResponse := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID), nil, "", false)
	if metadataResponse.Code != http.StatusOK {
		t.Fatalf("分享详情不可用：HTTP %d，%s", metadataResponse.Code, metadataResponse.Body.String())
	}
	var metadata publicShareMetadata
	if err := json.Unmarshal(metadataResponse.Body.Bytes(), &metadata); err != nil {
		t.Fatal(err)
	}

	selectedNames := map[string]bool{"docs/report.txt": true, "images/report.txt": true}
	indices := make([]int, 0, len(selectedNames))
	wantSelected := make(map[string][]byte, len(selectedNames))
	for index, file := range metadata.Files {
		if selectedNames[file.Name] {
			indices = append(indices, index)
			wantSelected[file.Name] = want[file.Name]
		}
	}
	if len(indices) != len(selectedNames) {
		t.Fatalf("未找到全部待选文件：indices=%v files=%+v", indices, metadata.Files)
	}
	requestBody, err := json.Marshal(struct {
		Indices []int `json:"indices"`
	}{Indices: indices})
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ShareID)+"/zip", bytes.NewReader(requestBody), "application/json", false)
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "application/zip") {
		t.Fatalf("选中文件打包失败：HTTP %d，头=%v，%s", response.Code, response.Header(), response.Body.String())
	}
	gotSelected := readZIPEntries(t, response.Body.Bytes())
	if !reflect.DeepEqual(gotSelected, wantSelected) {
		t.Fatalf("压缩包应仅包含所选嵌套路径且保留完整路径：got=%q want=%q", gotSelected, wantSelected)
	}
}

func TestPublicShareMetadataExposesOnlyCleanRelativePaths(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share, err := handler.(*server).shares.Create("路径验证", []qr_share.File{
		{Path: "docs/报告.txt", Name: "报告.txt"},
		{Path: filepath.Join(root, "private.txt"), Name: "外部文件.txt"},
		{Path: "../outside.txt", Name: "上级文件.txt"},
		{Path: `windows\\private.txt`, Name: "反斜杠路径.txt"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ID), nil, "", false)
	if response.Code != http.StatusOK {
		t.Fatalf("读取分享详情失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	var metadata publicShareMetadata
	if err := json.Unmarshal(response.Body.Bytes(), &metadata); err != nil {
		t.Fatal(err)
	}
	wantPaths := []string{"docs/报告.txt", "", "", ""}
	if len(metadata.Files) != len(wantPaths) {
		t.Fatalf("分享文件数量错误：%+v", metadata.Files)
	}
	for index, want := range wantPaths {
		if metadata.Files[index].RelativePath != want {
			t.Errorf("第 %d 个文件相对路径错误：got=%q want=%q", index, metadata.Files[index].RelativePath, want)
		}
	}
	if strings.Contains(response.Body.String(), root) {
		t.Fatalf("公开分享详情暴露了服务端绝对路径：%s", response.Body.String())
	}
}

func TestPublicShareSelectedZIPRejectsMissingFileBeforeResponse(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "present.txt"), []byte("present content"), 0600); err != nil {
		t.Fatal(err)
	}
	share, err := handler.(*server).shares.Create("partial", []qr_share.File{
		{Path: "present.txt", Name: "present.txt"},
		{Path: "missing.txt", Name: "missing.txt"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ID)+"/zip", bytes.NewBufferString(`{"indices":[0,1]}`), "application/json", false)
	if response.Code != http.StatusNotFound {
		t.Fatalf("缺失的分享文件应在开始打包前被拒绝：HTTP %d，%s", response.Code, response.Body.String())
	}
	if strings.HasPrefix(response.Header().Get("Content-Type"), "application/zip") || bytes.HasPrefix(response.Body.Bytes(), []byte("PK\x03\x04")) || bytes.Contains(response.Body.Bytes(), []byte("present content")) {
		t.Fatalf("缺失文件响应不应包含部分 ZIP：头=%v，内容=%q", response.Header(), response.Body.Bytes())
	}
}

func TestPublicShareTextPreviewReportsUnavailableForMissingFile(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share, err := handler.(*server).shares.Create("missing preview", []qr_share.File{{Path: "missing.txt", Name: "missing.txt"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ID)+"/preview/0", nil, "", false)
	if response.Code != http.StatusNoContent || response.Header().Get("X-Preview-Error") != "unavailable" || response.Body.Len() != 0 {
		t.Fatalf("缺失文本文件的预览应标记 unavailable：HTTP %d，头=%v，内容=%q", response.Code, response.Header(), response.Body.Bytes())
	}
}

func TestPublicShareSelectedZIPRejectsExpiredShareBeforeResponse(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "expired.txt"), []byte("expired content"), 0600); err != nil {
		t.Fatal(err)
	}
	expiresAt := time.Date(2020, time.January, 1, 0, 0, 0, 0, time.UTC)
	share, err := handler.(*server).shares.Create("expired", []qr_share.File{{Path: "expired.txt", Name: "expired.txt"}}, &expiresAt)
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ID)+"/zip", bytes.NewBufferString(`{"indices":[0]}`), "application/json", false)
	if response.Code != http.StatusGone {
		t.Fatalf("已到期分享不能创建选中文件压缩包：HTTP %d，%s", response.Code, response.Body.String())
	}
	if strings.HasPrefix(response.Header().Get("Content-Type"), "application/zip") || bytes.HasPrefix(response.Body.Bytes(), []byte("PK\x03\x04")) || bytes.Contains(response.Body.Bytes(), []byte("expired content")) {
		t.Fatalf("到期分享响应不应包含 ZIP 内容：头=%v，内容=%q", response.Header(), response.Body.Bytes())
	}
}

func TestPublicShareChecksumsMatchSelectedDownloadNames(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	contents := map[string][]byte{
		"资料/第一份.txt":     []byte("first checksum content"),
		"资料/子目录/第二份.txt": []byte("second checksum content"),
	}
	uploaded := uploadFolderShare(t, handler, contents)
	stored, ok := handler.(*server).shares.Get(uploaded.ShareID)
	if !ok || len(stored.Files) != len(contents) {
		t.Fatalf("上传分享文件列表不匹配：ok=%t files=%+v", ok, stored.Files)
	}
	checksumsPath := "/api/public-share/" + url.PathEscape(uploaded.ShareID) + "/checksums"
	indices := []int{1, 0}
	requestBody, err := json.Marshal(struct {
		Indices []int `json:"indices"`
	}{Indices: indices})
	if err != nil {
		t.Fatal(err)
	}
	multi := call(handler, http.MethodPost, checksumsPath, bytes.NewReader(requestBody), "application/json", false)
	if multi.Code != http.StatusOK || multi.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatalf("所选文件校验清单下载失败：HTTP %d，头=%v，内容=%s", multi.Code, multi.Header(), multi.Body.String())
	}
	var expected strings.Builder
	for _, index := range indices {
		member := stored.Files[index]
		digest := sha256.Sum256(contents[filepath.ToSlash(member.Path)])
		expected.WriteString(hex.EncodeToString(digest[:]))
		expected.WriteString("  ")
		expected.WriteString(member.Name)
		expected.WriteByte('\n')
	}
	if multi.Body.String() != expected.String() || strings.Contains(multi.Body.String(), root) {
		t.Fatalf("多文件校验清单应按 ZIP 相对路径输出：got=%q want=%q", multi.Body.String(), expected.String())
	}
	_, disposition, err := mime.ParseMediaType(multi.Header().Get("Content-Disposition"))
	if err != nil || disposition["filename"] != "SHA256SUMS" {
		t.Fatalf("校验清单下载名称错误：filename=%q err=%v", disposition["filename"], err)
	}

	index := indices[0]
	member := stored.Files[index]
	requestBody, err = json.Marshal(struct {
		Indices []int `json:"indices"`
	}{Indices: []int{index}})
	if err != nil {
		t.Fatal(err)
	}
	single := call(handler, http.MethodPost, checksumsPath, bytes.NewReader(requestBody), "application/json", false)
	digest := sha256.Sum256(contents[filepath.ToSlash(member.Path)])
	wantSingle := hex.EncodeToString(digest[:]) + "  " + filepath.Base(filepath.FromSlash(member.Path)) + "\n"
	if single.Code != http.StatusOK || single.Body.String() != wantSingle {
		t.Fatalf("单文件校验清单应使用下载文件名：HTTP %d got=%q want=%q", single.Code, single.Body.String(), wantSingle)
	}
}

func TestPublicShareChecksumsRejectsInvalidIndices(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share := uploadForShare(t, handler, "selected.txt", []byte("selected"), "24h")
	path := "/api/public-share/" + url.PathEscape(share.ShareID) + "/checksums"
	tests := []struct {
		name    string
		indices []int
	}{
		{name: "empty"},
		{name: "negative", indices: []int{-1}},
		{name: "out of range", indices: []int{1}},
		{name: "duplicate", indices: []int{0, 0}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			body, err := json.Marshal(struct {
				Indices []int `json:"indices"`
			}{Indices: test.indices})
			if err != nil {
				t.Fatal(err)
			}
			response := call(handler, http.MethodPost, path, bytes.NewReader(body), "application/json", false)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("无效文件索引应被拒绝：HTTP %d，%s", response.Code, response.Body.String())
			}
		})
	}
}

func TestPublicShareChecksumsRejectsUnavailableShares(t *testing.T) {
	t.Run("closed share", func(t *testing.T) {
		handler, err := New(t.TempDir(), "owner-secret", webui.FS())
		if err != nil {
			t.Fatal(err)
		}
		share := uploadForShare(t, handler, "closed.txt", []byte("content"), "24h")
		if _, err := handler.(*server).shares.Close(share.ShareID); err != nil {
			t.Fatal(err)
		}
		response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ShareID)+"/checksums", bytes.NewBufferString(`{"indices":[0]}`), "application/json", false)
		if response.Code != http.StatusGone {
			t.Fatalf("已结束分享不能下载校验清单：HTTP %d，%s", response.Code, response.Body.String())
		}
	})

	t.Run("expired share", func(t *testing.T) {
		root := t.TempDir()
		handler, err := New(root, "owner-secret", webui.FS())
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, "expired.txt"), []byte("content"), 0600); err != nil {
			t.Fatal(err)
		}
		expiresAt := time.Now().Add(-time.Minute)
		share, err := handler.(*server).shares.Create("expired.txt", []qr_share.File{{Path: "expired.txt", Name: "expired.txt"}}, &expiresAt)
		if err != nil {
			t.Fatal(err)
		}
		response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ID)+"/checksums", bytes.NewBufferString(`{"indices":[0]}`), "application/json", false)
		if response.Code != http.StatusGone {
			t.Fatalf("已到期分享不能下载校验清单：HTTP %d，%s", response.Code, response.Body.String())
		}
	})

	t.Run("expired file", func(t *testing.T) {
		handler, err := New(t.TempDir(), "owner-secret", webui.FS())
		if err != nil {
			t.Fatal(err)
		}
		share := uploadForShare(t, handler, "expired-file.txt", []byte("content"), "24h")
		stored, ok := handler.(*server).shares.Get(share.ShareID)
		if !ok || len(stored.Files) != 1 {
			t.Fatalf("分享文件列表不可用：ok=%t files=%+v", ok, stored.Files)
		}
		if err := handler.(*server).expiration.Set([]string{stored.Files[0].Path}, time.Now().Add(-time.Minute)); err != nil {
			t.Fatal(err)
		}
		response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ShareID)+"/checksums", bytes.NewBufferString(`{"indices":[0]}`), "application/json", false)
		if response.Code != http.StatusGone {
			t.Fatalf("已到期文件不能下载校验清单：HTTP %d，%s", response.Code, response.Body.String())
		}
		preview := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID)+"/preview/0", nil, "", false)
		if preview.Code != http.StatusGone {
			t.Fatalf("已到期文件不能读取预览：HTTP %d，%s", preview.Code, preview.Body.String())
		}
	})
}

func TestPublicShareChecksumsRejectsUnsafeNamesAndNonRegularFiles(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "safe.txt"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	unsafe, err := handler.(*server).shares.Create("unsafe", []qr_share.File{{Path: "safe.txt", Name: "../escape.txt"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	nonRegular, err := handler.(*server).shares.Create("folder", []qr_share.File{{Path: "folder", Name: "folder"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name    string
		shareID string
	}{
		{name: "unsafe name", shareID: unsafe.ID},
		{name: "non-regular file", shareID: nonRegular.ID},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(test.shareID)+"/checksums", bytes.NewBufferString(`{"indices":[0]}`), "application/json", false)
			if response.Code != http.StatusNotFound || response.Header().Get("Content-Disposition") != "" {
				t.Fatalf("不安全名称或非普通文件应在输出前拒绝：HTTP %d，头=%v，内容=%s", response.Code, response.Header(), response.Body.String())
			}
		})
	}
}

func TestPublicShareChecksumsEscapesNewlineNames(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	firstContent := []byte("first")
	secondContent := []byte("second")
	if err := os.WriteFile(filepath.Join(root, "first.txt"), firstContent, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "second.txt"), secondContent, 0600); err != nil {
		t.Fatal(err)
	}
	share, err := handler.(*server).shares.Create("checksums", []qr_share.File{
		{Path: "first.txt", Name: "dir/line\nbreak.txt"},
		{Path: "second.txt", Name: "other.txt"},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ID)+"/checksums", bytes.NewBufferString(`{"indices":[0,1]}`), "application/json", false)
	firstDigest := sha256.Sum256(firstContent)
	secondDigest := sha256.Sum256(secondContent)
	want := "\\" + hex.EncodeToString(firstDigest[:]) + "  dir/line\\nbreak.txt\n" + hex.EncodeToString(secondDigest[:]) + "  other.txt\n"
	if response.Code != http.StatusOK || response.Body.String() != want {
		t.Fatalf("换行文件名应按 sha256sum 格式转义：HTTP %d got=%q want=%q", response.Code, response.Body.String(), want)
	}
}

func TestPublicShareZIPRejectsUnsafeStoredArchiveNameBeforeResponse(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "safe.txt"), []byte("content"), 0600); err != nil {
		t.Fatal(err)
	}
	share, err := handler.(*server).shares.Create("unsafe", []qr_share.File{{Path: "safe.txt", Name: "../escape.txt"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	response := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ID)+"/zip", bytes.NewBufferString(`{"indices":[0]}`), "application/json", false)
	if response.Code != http.StatusNotFound {
		t.Fatalf("不安全归档名称应在开始响应前被拒绝：HTTP %d，%s", response.Code, response.Body.String())
	}
	if strings.HasPrefix(response.Header().Get("Content-Type"), "application/zip") {
		t.Fatalf("无效分享名称不应启动 ZIP 响应：Content-Type=%q", response.Header().Get("Content-Type"))
	}
}

type uploadedShare struct {
	ShareID   string    `json:"shareId"`
	ShareURL  string    `json:"shareURL"`
	QRURL     string    `json:"qrURL"`
	CreatedAt time.Time `json:"createdAt"`
	ExpiresAt string    `json:"expiresAt"`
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

func readZIPEntries(t *testing.T, contents []byte) map[string][]byte {
	t.Helper()
	reader, err := zip.NewReader(bytes.NewReader(contents), int64(len(contents)))
	if err != nil {
		t.Fatalf("响应不是有效 ZIP：%v", err)
	}
	entries := make(map[string][]byte, len(reader.File))
	for _, item := range reader.File {
		if _, exists := entries[item.Name]; exists {
			t.Fatalf("ZIP 包含重复路径：%q", item.Name)
		}
		stream, err := item.Open()
		if err != nil {
			t.Fatalf("打开 ZIP 项 %q 失败：%v", item.Name, err)
		}
		data, readErr := io.ReadAll(stream)
		closeErr := stream.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("读取 ZIP 项 %q 失败：read err=%v close err=%v", item.Name, readErr, closeErr)
		}
		entries[item.Name] = data
	}
	return entries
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
		Name         string `json:"name"`
		RelativePath string `json:"relativePath"`
		Size         int64  `json:"size"`
		DownloadURL  string `json:"downloadURL"`
		PreviewURL   string `json:"previewURL"`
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

func decodeQRCodeText(t *testing.T, data []byte) string {
	t.Helper()
	decodedImage, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("二维码不是有效 PNG：%v", err)
	}
	bounds := decodedImage.Bounds()
	width, height := bounds.Dx(), bounds.Dy()
	pixels := make([]int, width*height)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			r, g, b, _ := decodedImage.At(x+bounds.Min.X, y+bounds.Min.Y).RGBA()
			pixels[y*width+x] = int((r>>8)<<16 | (g>>8)<<8 | b>>8)
		}
	}
	bitmap, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(gozxing.NewRGBLuminanceSource(width, height, pixels)))
	if err != nil {
		t.Fatalf("读取二维码图像失败：%v", err)
	}
	decoded, err := qrreader.NewQRCodeReader().Decode(bitmap, nil)
	if err != nil {
		t.Fatalf("二维码无法解码：%v", err)
	}
	return decoded.GetText()
}
