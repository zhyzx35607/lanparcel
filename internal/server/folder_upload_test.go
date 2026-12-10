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

	"github.com/zhyzx35607/lanparcel/webui"
)

func TestFolderUploadPreservesTreeAndHandlesConflicts(t *testing.T) {
	root := t.TempDir()
	destination := filepath.Join(root, "收件箱")
	if err := os.Mkdir(destination, 0o755); err != nil {
		t.Fatal(err)
	}
	handler, err := New(root, "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}

	wantFiles := map[string][]byte{
		"相册/第一层/第二层/第三层/同名.txt":  {0, 1, 2, 255},
		"相册/另一目录/第二层/第三层/同名.txt": []byte("另一份中文内容"),
	}
	first := postFolderFiles(t, handler, "rename", wantFiles)
	if len(first) != len(wantFiles) {
		t.Fatalf("上传结果数量错误：%+v", first)
	}
	for _, file := range first {
		want, ok := wantFiles[file.RelativePath]
		if !ok || file.Status != "uploaded" || file.Size != int64(len(want)) {
			t.Fatalf("上传结果不匹配：%+v", file)
		}
		got, err := os.ReadFile(filepath.Join(destination, filepath.FromSlash(file.RelativePath)))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("接收内容不匹配 %q：err=%v，内容=%v", file.RelativePath, err, got)
		}
	}

	skipped := postFolderFiles(t, handler, "skip", wantFiles)
	for _, file := range skipped {
		if file.Status != "skipped" {
			t.Fatalf("重名文件应跳过：%+v", file)
		}
	}

	renamed := postFolderFiles(t, handler, "rename", wantFiles)
	for _, file := range renamed {
		if file.Status != "uploaded" || file.Name != "同名 (1).txt" {
			t.Fatalf("重名文件应另存为新文件：%+v", file)
		}
		renamedPath := filepath.Join(destination, filepath.Dir(filepath.FromSlash(file.RelativePath)), file.Name)
		got, err := os.ReadFile(renamedPath)
		if err != nil || !bytes.Equal(got, wantFiles[file.RelativePath]) {
			t.Fatalf("另存文件内容不匹配 %q：err=%v，内容=%v", renamedPath, err, got)
		}
	}

	unsafe := postFolderFiles(t, handler, "rename", map[string][]byte{"../越界.txt": []byte("不应写入")})
	if len(unsafe) != 1 || unsafe[0].Status != "error" {
		t.Fatalf("越界路径应返回逐文件错误：%+v", unsafe)
	}
	if _, err := os.Stat(filepath.Join(root, "越界.txt")); !os.IsNotExist(err) {
		t.Fatalf("越界文件被写入分享目录外：%v", err)
	}
}

func postFolderFiles(t *testing.T, handler http.Handler, conflict string, files map[string][]byte) []folderUploadFile {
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
	query := url.Values{"path": []string{"收件箱"}, "conflict": []string{conflict}}
	response := call(handler, http.MethodPost, "/api/folder-upload?"+query.Encode(), &body, writer.FormDataContentType(), true)
	if response.Code != http.StatusOK {
		t.Fatalf("文件夹上传失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	var uploaded folderUploadResponse
	if err := json.Unmarshal(response.Body.Bytes(), &uploaded); err != nil {
		t.Fatalf("解析文件夹上传响应失败：%v；内容：%s", err, response.Body.String())
	}
	return uploaded.Files
}

func TestCleanFolderFilePathRejectsNonRelativePaths(t *testing.T) {
	for _, input := range []string{"", ".", "../escape", "dir/../../escape", "/absolute", `C:/absolute`, `folder\\file.txt`, "folder/"} {
		if _, err := cleanFolderFilePath(input); err == nil {
			t.Errorf("路径 %q 应拒绝", input)
		}
	}
	for _, input := range []string{"目录/说明.txt", "folder/file.txt"} {
		if clean, err := cleanFolderFilePath(input); err != nil || strings.TrimSpace(clean) != clean {
			t.Errorf("合法路径 %q 未保留：clean=%q err=%v", input, clean, err)
		}
	}
}
