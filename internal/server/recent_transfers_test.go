package server

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zhyzx35607/lanparcel/webui"
)

func TestRecentTransferDownload(t *testing.T) {
	root := t.TempDir()
	fileContents := []byte("直接下载的源文件")
	if err := os.WriteFile(filepath.Join(root, "资料.txt"), fileContents, 0600); err != nil {
		t.Fatal(err)
	}
	folderContents := map[string][]byte{
		"资料夹/a.txt":     []byte("第一份文件"),
		"资料夹/子目录/b.bin": {0, 1, 2, 255},
	}
	for relativePath, contents := range folderContents {
		fullPath := filepath.Join(root, filepath.FromSlash(relativePath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, contents, 0600); err != nil {
			t.Fatal(err)
		}
	}

	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	created := call(handler, http.MethodPost, "/api/share-links", strings.NewReader(`{"paths":["资料.txt","资料夹"]}`), "application/json", true)
	if created.Code != http.StatusCreated {
		t.Fatalf("创建初始分享失败：HTTP %d，%s", created.Code, created.Body.String())
	}
	listed := call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
	if listed.Code != http.StatusOK {
		t.Fatalf("读取最近传输失败：HTTP %d，%s", listed.Code, listed.Body.String())
	}
	var history struct {
		Items []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			IsDir bool   `json:"isDir"`
		} `json:"items"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	var fileID, folderID string
	for _, item := range history.Items {
		switch item.Name {
		case "资料.txt":
			fileID = item.ID
			if item.IsDir {
				t.Fatalf("文件历史被错误标记为文件夹：%+v", item)
			}
		case "资料夹":
			folderID = item.ID
			if !item.IsDir {
				t.Fatalf("文件夹历史未标记为文件夹：%+v", item)
			}
		}
	}
	if fileID == "" || folderID == "" {
		t.Fatalf("历史记录缺少文件或文件夹：%s", listed.Body.String())
	}

	fileURL := "/api/recent-transfers/" + fileID + "/download"
	unauthorized := call(handler, http.MethodGet, fileURL, nil, "", false)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("下载最近文件必须鉴权：HTTP %d，%s", unauthorized.Code, unauthorized.Body.String())
	}
	download := call(handler, http.MethodGet, fileURL, nil, "", true)
	if download.Code != http.StatusOK || !bytes.Equal(download.Body.Bytes(), fileContents) {
		t.Fatalf("最近文件下载内容错误：HTTP %d，%q", download.Code, download.Body.Bytes())
	}
	fileDisposition, fileParameters, err := mime.ParseMediaType(download.Header().Get("Content-Disposition"))
	if err != nil || fileDisposition != "attachment" || fileParameters["filename"] != "资料.txt" {
		t.Fatalf("文件下载响应未包含正确文件名：%q；解析错误：%v", download.Header().Get("Content-Disposition"), err)
	}

	folderURL := "/api/recent-transfers/" + folderID + "/download"
	folderDownload := call(handler, http.MethodGet, folderURL, nil, "", true)
	if folderDownload.Code != http.StatusOK || folderDownload.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("最近文件夹未返回 ZIP：HTTP %d，类型 %q，%s", folderDownload.Code, folderDownload.Header().Get("Content-Type"), folderDownload.Body.String())
	}
	archiveDisposition, archiveParameters, err := mime.ParseMediaType(folderDownload.Header().Get("Content-Disposition"))
	if err != nil || archiveDisposition != "attachment" || archiveParameters["filename"] != "资料夹.zip" {
		t.Fatalf("文件夹下载响应未包含正确 ZIP 文件名：%q；解析错误：%v", folderDownload.Header().Get("Content-Disposition"), err)
	}
	archive, err := zip.NewReader(bytes.NewReader(folderDownload.Body.Bytes()), int64(folderDownload.Body.Len()))
	if err != nil {
		t.Fatalf("解析文件夹下载 ZIP 失败：%v", err)
	}
	archiveContents := make(map[string][]byte, len(archive.File))
	for _, entry := range archive.File {
		file, err := entry.Open()
		if err != nil {
			t.Fatalf("打开 ZIP 条目 %q 失败：%v", entry.Name, err)
		}
		contents, readErr := io.ReadAll(file)
		closeErr := file.Close()
		if readErr != nil || closeErr != nil {
			t.Fatalf("读取 ZIP 条目 %q 失败：读取=%v，关闭=%v", entry.Name, readErr, closeErr)
		}
		archiveContents[entry.Name] = contents
	}
	if len(archiveContents) != len(folderContents) {
		t.Fatalf("ZIP 条目数量错误：期望 %d，实际 %d", len(folderContents), len(archiveContents))
	}
	for name, want := range folderContents {
		if got, ok := archiveContents[name]; !ok || !bytes.Equal(got, want) {
			t.Fatalf("ZIP 条目 %q 内容错误：存在=%v，内容=%q", name, ok, got)
		}
	}

	if err := os.Remove(filepath.Join(root, "资料.txt")); err != nil {
		t.Fatal(err)
	}
	stale := call(handler, http.MethodGet, fileURL, nil, "", true)
	if stale.Code != http.StatusGone || !strings.Contains(stale.Body.String(), "已移动或删除") {
		t.Fatalf("源文件失效时应返回中文提示：HTTP %d，%s", stale.Code, stale.Body.String())
	}
}

func TestRecentTransferDownloadAvailability(t *testing.T) {
	root := t.TempDir()
	files := map[string][]byte{
		"过期.txt":       []byte("过期文件"),
		"资料夹/有效.txt":   []byte("有效文件"),
		"资料夹/即将过期.txt": []byte("即将过期"),
	}
	for relativePath, contents := range files {
		fullPath := filepath.Join(root, filepath.FromSlash(relativePath))
		if err := os.MkdirAll(filepath.Dir(fullPath), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, contents, 0600); err != nil {
			t.Fatal(err)
		}
	}

	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	created := call(handler, http.MethodPost, "/api/share-links", strings.NewReader(`{"paths":["过期.txt","资料夹"]}`), "application/json", true)
	if created.Code != http.StatusCreated {
		t.Fatalf("创建初始分享失败：HTTP %d，%s", created.Code, created.Body.String())
	}
	server := handler.(*server)
	type transferStatus struct {
		Name                      string `json:"name"`
		Exists                    bool   `json:"exists"`
		Downloadable              bool   `json:"downloadable"`
		DownloadUnavailableReason string `json:"downloadUnavailableReason"`
	}
	readStatuses := func() map[string]transferStatus {
		t.Helper()
		listed := call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
		if listed.Code != http.StatusOK {
			t.Fatalf("读取最近传输失败：HTTP %d，%s", listed.Code, listed.Body.String())
		}
		var history struct {
			Items []transferStatus `json:"items"`
		}
		if err := json.Unmarshal(listed.Body.Bytes(), &history); err != nil {
			t.Fatal(err)
		}
		statuses := make(map[string]transferStatus, len(history.Items))
		for _, item := range history.Items {
			statuses[item.Name] = item
		}
		return statuses
	}
	assertStatus := func(status transferStatus, exists, downloadable bool, reason string) {
		t.Helper()
		if status.Exists != exists || status.Downloadable != downloadable || status.DownloadUnavailableReason != reason {
			t.Fatalf("最近传输下载状态错误：期望 exists=%v、downloadable=%v、reason=%q，实际 %+v", exists, downloadable, reason, status)
		}
	}

	statuses := readStatuses()
	assertStatus(statuses["过期.txt"], true, true, "")
	assertStatus(statuses["资料夹"], true, true, "")

	expiredAt := time.Now().Add(-time.Minute)
	if err := server.expiration.Set([]string{"过期.txt", "资料夹/即将过期.txt"}, expiredAt); err != nil {
		t.Fatal(err)
	}
	statuses = readStatuses()
	assertStatus(statuses["过期.txt"], true, false, "源文件有效期已过，无法下载")
	assertStatus(statuses["资料夹"], true, false, "文件夹内的文件已过期，无法下载")

	if err := server.expiration.Clear([]string{"资料夹/即将过期.txt"}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "资料夹", "即将过期.txt")); err != nil {
		t.Fatal(err)
	}
	statuses = readStatuses()
	assertStatus(statuses["过期.txt"], true, false, "源文件有效期已过，无法下载")
	assertStatus(statuses["资料夹"], true, false, "文件夹中的文件已移动或删除，无法下载")
}

func TestRecentTransfersSurviveRestartAndReshare(t *testing.T) {
	root := t.TempDir()
	want := []byte("重启后仍可快速再次分享")
	if err := os.WriteFile(filepath.Join(root, "资料.txt"), want, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "文件夹", "子目录"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "文件夹", "a.txt"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "文件夹", "子目录", "b.txt"), []byte("1234"), 0600); err != nil {
		t.Fatal(err)
	}

	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	created := call(handler, http.MethodPost, "/api/share-links", strings.NewReader(`{"paths":["资料.txt","文件夹"]}`), "application/json", true)
	if created.Code != http.StatusCreated {
		t.Fatalf("创建初始分享失败：HTTP %d，%s", created.Code, created.Body.String())
	}

	// Reopening the real stores simulates a program restart.
	handler, err = New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	listed := call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
	if listed.Code != http.StatusOK {
		t.Fatalf("读取最近传输失败：HTTP %d，%s", listed.Code, listed.Body.String())
	}
	var history struct {
		Items []struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Size     int64  `json:"size"`
			IsDir    bool   `json:"isDir"`
			Exists   bool   `json:"exists"`
			SharedAt string `json:"sharedAt"`
		} `json:"items"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	if len(history.Items) != 2 {
		t.Fatalf("最近传输未持久化选择项：%s", listed.Body.String())
	}
	var fileID, folderID string
	for _, item := range history.Items {
		switch item.Name {
		case "资料.txt":
			fileID = item.ID
			if item.Size != int64(len(want)) || item.IsDir || !item.Exists || item.SharedAt == "" {
				t.Fatalf("文件历史信息错误：%+v", item)
			}
		case "文件夹":
			folderID = item.ID
			if item.Size != 7 || !item.IsDir || !item.Exists {
				t.Fatalf("文件夹历史信息错误：%+v", item)
			}
		}
	}
	if fileID == "" || folderID == "" {
		t.Fatalf("历史记录缺少文件或文件夹：%s", listed.Body.String())
	}
	if bytes.Contains(listed.Body.Bytes(), []byte(`"path"`)) {
		t.Fatalf("最近传输接口不应暴露服务端本地路径：%s", listed.Body.String())
	}

	reshared := call(handler, http.MethodPost, "/api/recent-transfers/"+fileID+"/share", nil, "", true)
	if reshared.Code != http.StatusCreated {
		t.Fatalf("从历史再次分享失败：HTTP %d，%s", reshared.Code, reshared.Body.String())
	}
	var share struct {
		ID        string     `json:"id"`
		ExpiresAt *time.Time `json:"expiresAt"`
		Files     []struct {
			DownloadURL string `json:"downloadURL"`
		} `json:"files"`
	}
	if err := json.Unmarshal(reshared.Body.Bytes(), &share); err != nil || share.ID == "" || len(share.Files) != 1 {
		t.Fatalf("再次分享没有返回标准分享详情：%v；%s", err, reshared.Body.String())
	}
	download := call(handler, http.MethodGet, share.Files[0].DownloadURL, nil, "", false)
	if download.Code != http.StatusOK || !bytes.Equal(download.Body.Bytes(), want) {
		t.Fatalf("再次分享下载内容错误：HTTP %d，%q", download.Code, download.Body.Bytes())
	}
	limited := call(handler, http.MethodPost, "/api/recent-transfers/"+fileID+"/share", strings.NewReader(`{"shareExpiresIn":"1h"}`), "application/json", true)
	if limited.Code != http.StatusCreated {
		t.Fatalf("带有效期的再次分享失败：HTTP %d，%s", limited.Code, limited.Body.String())
	}
	if err := json.Unmarshal(limited.Body.Bytes(), &share); err != nil || share.ExpiresAt == nil || time.Until(*share.ExpiresAt) < 59*time.Minute || time.Until(*share.ExpiresAt) > time.Hour {
		t.Fatalf("再次分享未应用选定有效期：%v；%s", err, limited.Body.String())
	}

	if err := os.RemoveAll(filepath.Join(root, "文件夹")); err != nil {
		t.Fatal(err)
	}
	stale := call(handler, http.MethodPost, "/api/recent-transfers/"+folderID+"/share", nil, "", true)
	if stale.Code != http.StatusGone || !strings.Contains(stale.Body.String(), "已移动或删除") {
		t.Fatalf("源目录失效时应返回中文提示：HTTP %d，%s", stale.Code, stale.Body.String())
	}
	if err := os.Remove(filepath.Join(root, "资料.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "资料.txt"), 0700); err != nil {
		t.Fatal(err)
	}
	listed = call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
	if err := json.Unmarshal(listed.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	for _, item := range history.Items {
		if item.Exists {
			t.Fatalf("源已删除或类型已改变时不应标记为存在：%+v", item)
		}
	}
	replaced := call(handler, http.MethodPost, "/api/recent-transfers/"+fileID+"/share", nil, "", true)
	if replaced.Code != http.StatusGone {
		t.Fatalf("同路径源类型改变后不应创建分享：HTTP %d，%s", replaced.Code, replaced.Body.String())
	}
	deleted := call(handler, http.MethodDelete, "/api/recent-transfers/"+fileID, nil, "", true)
	if deleted.Code != http.StatusOK {
		t.Fatalf("删除单条历史失败：HTTP %d，%s", deleted.Code, deleted.Body.String())
	}
	listed = call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
	if err := json.Unmarshal(listed.Body.Bytes(), &history); err != nil || len(history.Items) != 1 || history.Items[0].ID != folderID {
		t.Fatalf("删除单条后应仅保留其余记录：%v；%s", err, listed.Body.String())
	}
	cleared := call(handler, http.MethodDelete, "/api/recent-transfers", nil, "", true)
	if cleared.Code != http.StatusOK {
		t.Fatalf("清空历史失败：HTTP %d，%s", cleared.Code, cleared.Body.String())
	}
	listed = call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
	if err := json.Unmarshal(listed.Body.Bytes(), &history); err != nil || len(history.Items) != 0 {
		t.Fatalf("清空后仍有历史记录：%v；%s", err, listed.Body.String())
	}
}

func TestFolderUploadRecordsUploadedDirectory(t *testing.T) {
	root := t.TempDir()
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"导入包/说明.txt":     []byte("中文说明"),
		"导入包/子目录/数据.bin": {0, 1, 2},
	}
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
	uploaded := call(handler, http.MethodPost, "/api/folder-upload?"+query.Encode(), &body, writer.FormDataContentType(), true)
	if uploaded.Code != http.StatusOK {
		t.Fatalf("文件夹上传失败：HTTP %d，%s", uploaded.Code, uploaded.Body.String())
	}
	var upload folderUploadResponse
	if err := json.Unmarshal(uploaded.Body.Bytes(), &upload); err != nil || upload.ShareID == "" {
		t.Fatalf("解析文件夹分享失败：%v；%s", err, uploaded.Body.String())
	}

	listed := call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
	if listed.Code != http.StatusOK {
		t.Fatalf("读取最近传输失败：HTTP %d，%s", listed.Code, listed.Body.String())
	}
	var history struct {
		Items []struct {
			Name     string    `json:"name"`
			Size     int64     `json:"size"`
			IsDir    bool      `json:"isDir"`
			Exists   bool      `json:"exists"`
			SharedAt time.Time `json:"sharedAt"`
		} `json:"items"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	wantSize := int64(len(files["导入包/说明.txt"]) + len(files["导入包/子目录/数据.bin"]))
	var folderFound bool
	var folderSharedAt time.Time
	for _, item := range history.Items {
		if item.Name != "导入包" {
			continue
		}
		if item.Size != wantSize || !item.IsDir || !item.Exists {
			t.Fatalf("上传目录历史信息错误：%+v", item)
		}
		folderFound = true
		folderSharedAt = item.SharedAt
	}
	if !folderFound {
		t.Fatalf("成功上传的目录应记录为最近传输：%s", listed.Body.String())
	}
	share, ok := handler.(*server).shares.Get(upload.ShareID)
	if !ok || !folderSharedAt.Equal(share.CreatedAt) {
		t.Fatalf("目录历史时间应与实际分享创建时间一致：历史=%s，分享=%s", folderSharedAt, share.CreatedAt)
	}
}
