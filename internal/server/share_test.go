package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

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
	want := map[string][]byte{
		"资料/说明.txt": []byte("说明"),
		"副本/说明.txt": []byte("另一份说明"),
		"照片/原图.bin": {0, 1, 2, 255},
	}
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
		gotNames = append(gotNames, file.Name)
	}
	wantNames := []string{"资料/说明.txt", "副本/说明.txt", "照片/原图.bin"}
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
		gotFiles[file.Name] = contents
	}
	if !reflect.DeepEqual(gotFiles, want) {
		t.Fatalf("批量下载内容不匹配：%v", gotFiles)
	}
}

func TestPublicShareSelectedZIPKeepsChineseRelativePathsAndDuplicateBasenames(t *testing.T) {
	root := t.TempDir()
	stageDirectory := t.TempDir()
	t.Setenv("TMPDIR", stageDirectory)
	t.Setenv("TMP", stageDirectory)
	t.Setenv("TEMP", stageDirectory)
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{
		"资料/说明.txt": []byte("说明"),
		"副本/说明.txt": []byte("另一份说明"),
		"照片/原图.bin": {0, 1, 2, 255},
	}
	share := uploadFolderShare(t, handler, want)
	metadataResponse := call(handler, http.MethodGet, "/api/public-share/"+url.PathEscape(share.ShareID), nil, "", false)
	if metadataResponse.Code != http.StatusOK {
		t.Fatalf("读取分享文件列表失败：HTTP %d，%s", metadataResponse.Code, metadataResponse.Body.String())
	}
	var metadata publicShareMetadata
	if err := json.Unmarshal(metadataResponse.Body.Bytes(), &metadata); err != nil {
		t.Fatalf("分享文件列表无效：%v", err)
	}
	indexes := make([]int, 0, 2)
	expected := make(map[string][]byte, 2)
	for index, file := range metadata.Files {
		if file.Name == "资料/说明.txt" || file.Name == "副本/说明.txt" {
			indexes = append(indexes, index)
			expected[file.Name] = want[file.Name]
		}
	}
	if len(indexes) != 2 {
		t.Fatalf("分享文件列表缺少相同 basename 的两条中文相对路径：%+v", metadata.Files)
	}
	body, err := json.Marshal(struct {
		Indexes []int `json:"indexes"`
	}{Indexes: indexes})
	if err != nil {
		t.Fatal(err)
	}
	archive := call(handler, http.MethodPost, "/api/public-share/"+url.PathEscape(share.ShareID)+"/zip", bytes.NewReader(body), "application/json", false)
	if archive.Code != http.StatusOK || !strings.HasPrefix(archive.Header().Get("Content-Type"), "application/zip") {
		t.Fatalf("选择文件打包失败：HTTP %d，Content-Type=%q，%s", archive.Code, archive.Header().Get("Content-Type"), archive.Body.String())
	}
	if entries, err := os.ReadDir(stageDirectory); err != nil || len(entries) != 0 {
		t.Fatalf("发送 selected ZIP 后暂存文件未清理：err=%v，文件=%v", err, entries)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive.Body.Bytes()), int64(archive.Body.Len()))
	if err != nil {
		t.Fatalf("选择文件响应不是有效 ZIP：%v", err)
	}
	got := make(map[string][]byte, len(reader.File))
	for _, file := range reader.File {
		stream, err := file.Open()
		if err != nil {
			t.Fatal(err)
		}
		contents, readErr := io.ReadAll(stream)
		closeErr := stream.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("读取 ZIP 文件 %q 失败：%v", file.Name, readErr)
		}
		got[file.Name] = contents
	}
	if !reflect.DeepEqual(got, expected) {
		t.Fatalf("选择文件 ZIP 内容或完整相对路径不匹配：%v", got)
	}
}

func TestPublicShareSelectedZIPRejectsInvalidIndexes(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share := uploadForShare(t, handler, "选择.txt", []byte("内容"), "24h")
	path := "/api/public-share/" + url.PathEscape(share.ShareID) + "/zip"
	tests := []struct {
		name string
		body string
	}{
		{name: "malformed", body: `{"indexes":`},
		{name: "empty", body: `{"indexes":[]}`},
		{name: "duplicate", body: `{"indexes":[0,0]}`},
		{name: "negative", body: `{"indexes":[-1]}`},
		{name: "out of range", body: `{"indexes":[1]}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			response := call(handler, http.MethodPost, path, strings.NewReader(test.body), "application/json", false)
			if response.Code != http.StatusBadRequest {
				t.Fatalf("无效所选文件应返回 400：HTTP %d，%s", response.Code, response.Body.String())
			}
			var result map[string]string
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result["error"] == "" {
				t.Fatalf("无效选择应返回 JSON 错误：err=%v，内容=%s", err, response.Body.String())
			}
		})
	}
}

func TestPublicShareSelectedZIPReportsRemovedFileWithoutZIP(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	share := uploadForShare(t, handler, "已移除.txt", []byte("内容"), "24h")
	if err := os.Remove(filepath.Join(root, "已移除.txt")); err != nil {
		t.Fatal(err)
	}
	path := "/api/public-share/" + url.PathEscape(share.ShareID) + "/zip"
	response := call(handler, http.MethodPost, path, strings.NewReader(`{"indexes":[0]}`), "application/json", false)
	if response.Code != http.StatusNotFound || strings.HasPrefix(response.Header().Get("Content-Type"), "application/zip") {
		t.Fatalf("已移除文件应返回非 ZIP 的 404：HTTP %d，Content-Type=%q，%s", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}
	var result map[string]string
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || !strings.Contains(result["error"], "已不存在") {
		t.Fatalf("已移除文件错误应提示用户重新选择：err=%v，内容=%s", err, response.Body.String())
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
