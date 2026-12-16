package server

import (
	"bytes"
	"encoding/json"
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

func TestRecentTransferDirectDownload(t *testing.T) {
	root := t.TempDir()
	want := []byte("本地历史记录直接下载")
	if err := os.WriteFile(filepath.Join(root, "direct.txt"), want, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "folder"), 0700); err != nil {
		t.Fatal(err)
	}
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}
	app := handler.(*server)
	created := call(handler, http.MethodPost, "/api/share-links", strings.NewReader(`{"paths":["direct.txt","folder"]}`), "application/json", true)
	if created.Code != http.StatusCreated {
		t.Fatalf("创建历史记录失败：HTTP %d，%s", created.Code, created.Body.String())
	}
	listed := call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
	if listed.Code != http.StatusOK {
		t.Fatalf("读取最近传输失败：HTTP %d，%s", listed.Code, listed.Body.String())
	}
	var history struct {
		Items []struct {
			ID          string `json:"id"`
			Name        string `json:"name"`
			IsDir       bool   `json:"isDir"`
			CanDownload bool   `json:"canDownload"`
		} `json:"items"`
	}
	if err := json.Unmarshal(listed.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	var fileID, folderID string
	for _, item := range history.Items {
		if item.Name == "direct.txt" {
			fileID = item.ID
		}
		if item.Name == "folder" && item.IsDir {
			folderID = item.ID
		}
	}
	if fileID == "" || folderID == "" {
		t.Fatalf("历史记录缺少文件或文件夹：%s", listed.Body.String())
	}
	for _, item := range history.Items {
		if item.ID == fileID && !item.CanDownload {
			t.Fatalf("可用文件应标记为可下载：%s", listed.Body.String())
		}
		if item.ID == folderID && item.CanDownload {
			t.Fatalf("文件夹不应标记为可下载：%s", listed.Body.String())
		}
	}
	if strings.Contains(listed.Body.String(), root) || bytes.Contains(listed.Body.Bytes(), []byte(`"path"`)) {
		t.Fatalf("最近传输 JSON 不应暴露服务端路径：%s", listed.Body.String())
	}

	endpoint := "/api/recent-transfers/" + fileID + "/download"
	unauthorized := call(handler, http.MethodGet, endpoint, nil, "", false)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("未认证的直接下载应拒绝访问：HTTP %d", unauthorized.Code)
	}
	download := call(handler, http.MethodGet, endpoint, nil, "", true)
	if download.Code != http.StatusOK || !bytes.Equal(download.Body.Bytes(), want) {
		t.Fatalf("直接下载内容错误：HTTP %d，%q", download.Code, download.Body.Bytes())
	}
	if !strings.Contains(download.Header().Get("Content-Disposition"), `filename=direct.txt`) {
		t.Fatalf("直接下载缺少文件名附件头：%q", download.Header().Get("Content-Disposition"))
	}
	if download.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("直接下载应禁止共享缓存：%q", download.Header().Get("Cache-Control"))
	}
	if err := app.expiration.Set([]string{"direct.txt"}, time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	expired := call(handler, http.MethodGet, endpoint, nil, "", true)
	if expired.Code != http.StatusGone {
		t.Fatalf("到期文件应停止直接下载：HTTP %d，%s", expired.Code, expired.Body.String())
	}
	listed = call(handler, http.MethodGet, "/api/recent-transfers", nil, "", true)
	if err := json.Unmarshal(listed.Body.Bytes(), &history); err != nil {
		t.Fatal(err)
	}
	for _, item := range history.Items {
		if item.ID == fileID && item.CanDownload {
			t.Fatalf("到期文件不应标记为可下载：%s", listed.Body.String())
		}
	}
	if err := app.expiration.Clear([]string{"direct.txt"}); err != nil {
		t.Fatal(err)
	}

	folder := call(handler, http.MethodGet, "/api/recent-transfers/"+folderID+"/download", nil, "", true)
	if folder.Code != http.StatusBadRequest {
		t.Fatalf("文件夹直接下载应被拒绝：HTTP %d，%s", folder.Code, folder.Body.String())
	}
	if err := os.Remove(filepath.Join(root, "direct.txt")); err != nil {
		t.Fatal(err)
	}
	deleted := call(handler, http.MethodGet, endpoint, nil, "", true)
	if deleted.Code != http.StatusGone || strings.Contains(deleted.Body.String(), root) {
		t.Fatalf("已删除文件应安全拒绝下载且不泄露路径：HTTP %d，%s", deleted.Code, deleted.Body.String())
	}
	wrongMethod := call(handler, http.MethodPost, endpoint, nil, "", true)
	if wrongMethod.Code != http.StatusMethodNotAllowed {
		t.Fatalf("直接下载应仅允许 GET：HTTP %d", wrongMethod.Code)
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
