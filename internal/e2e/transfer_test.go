package e2e

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/makiuchi-d/gozxing"
	qrreader "github.com/makiuchi-d/gozxing/qrcode"
)

// TestTransferE2E builds and starts the real executable, then exercises its HTTP API.
func TestTransferE2E(t *testing.T) {
	_, source, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("无法定位测试文件")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(source), "../.."))
	work := t.TempDir()
	share := filepath.Join(work, "share")
	if err := os.MkdirAll(filepath.Join(share, "资料"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share, "重复.txt"), []byte("电脑原文件"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(share, "资料", "子目录文件.txt"), []byte("目录内容"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "目录外机密.txt"), []byte("不得读取"), 0o644); err != nil {
		t.Fatal(err)
	}
	largeSource := filepath.Join(work, "大文件源.bin")
	largeFile, err := os.Create(largeSource)
	if err != nil {
		t.Fatal(err)
	}
	const largeSize = 5 << 20
	if _, err := io.CopyN(largeFile, &repeatingReader{pattern: []byte("lanparcel-streaming-test-block-")}, largeSize); err != nil {
		t.Fatal(err)
	}
	if err := largeFile.Close(); err != nil {
		t.Fatal(err)
	}

	binary := filepath.Join(work, "lanparcel")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.Command("go", "build", "-o", binary, ".")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("构建真实命令行程序失败：%v\n%s", err, output)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "serve", "--dir", share, "--port", "0")
	output := &capturedOutput{notify: make(chan struct{}, 1)}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动命令行程序失败：%v", err)
	}
	processDone := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(processDone)
	}()
	t.Cleanup(func() {
		cancel()
		<-processDone
	})

	base, err := waitForURL(t, ctx, processDone, output)
	if err != nil {
		t.Fatalf("等待服务地址失败：%v\n程序输出：%s", err, output.String())
	}
	client := &http.Client{Timeout: 15 * time.Second}
	verifyExpirationUploadPage(t, client, base)
	withoutToken := *base
	withoutToken.RawQuery = ""
	if response, requestErr := client.Get(apiURL(&withoutToken, "/api/list", nil)); requestErr != nil {
		t.Fatalf("验证访问口令时请求失败：%v", requestErr)
	} else {
		response.Body.Close()
		if response.StatusCode == http.StatusOK {
			t.Fatal("没有访问口令也能浏览分享目录")
		}
	}
	if _, pathErr := getFile(client, base, "../目录外机密.txt"); pathErr == nil {
		t.Fatal("通过目录穿越读取了分享目录之外的文件")
	}

	rootEntries := listDirectory(t, client, base, "")
	if !hasEntry(rootEntries, "资料", true) || !hasEntry(rootEntries, "重复.txt", false) {
		t.Fatalf("根目录没有返回预置文件和子目录：%+v", rootEntries)
	}
	childEntries := listDirectory(t, client, base, "资料")
	if !hasEntry(childEntries, "子目录文件.txt", false) {
		t.Fatalf("子目录浏览失败：%+v", childEntries)
	}

	// Upload two files in one multipart request, including a name already on disk.
	uploadFiles(t, client, base, "", map[string][]byte{
		"重复.txt":   []byte("手机上传的新文件"),
		"手机照片.jpg": []byte("照片字节内容"),
	})
	if got := downloadFile(t, client, base, "重复.txt"); string(got) != "电脑原文件" {
		t.Fatalf("重名上传覆盖了原文件：%q", got)
	}
	if got := downloadFile(t, client, base, "手机照片.jpg"); string(got) != "照片字节内容" {
		t.Fatalf("上传文件内容不匹配：%q", got)
	}
	verifyShareE2E(t, client, base)
	verifyFolderUpload(t, client, base, share)
	uploadFileStream(t, client, base, "", "大文件.bin", largeSource)
	assertDownloadMatches(t, client, base, "大文件.bin", largeSource)

	rootEntries = listDirectory(t, client, base, "")
	var renamedPath string
	for _, entry := range rootEntries {
		if entry.IsDir || entry.Name == "重复.txt" || entry.Name == "手机照片.jpg" {
			continue
		}
		contents, downloadErr := getFile(client, base, entry.Path)
		if downloadErr == nil && string(contents) == "手机上传的新文件" {
			renamedPath = entry.Path
			break
		}
	}
	if renamedPath == "" {
		t.Fatalf("重名上传没有保留为另一个文件：%+v", rootEntries)
	}

	zipContents := downloadZip(t, client, base, []string{"重复.txt", "手机照片.jpg", "资料/子目录文件.txt", renamedPath})
	wantZip := map[string]string{
		"重复.txt":       "电脑原文件",
		"手机照片.jpg":     "照片字节内容",
		"资料/子目录文件.txt": "目录内容",
		renamedPath:    "手机上传的新文件",
	}
	for name, want := range wantZip {
		if got, exists := zipContents[name]; !exists || got != want {
			t.Fatalf("ZIP 条目 %q 内容错误：存在=%v，内容=%q", name, exists, got)
		}
	}

	// Each device uses its own cookie jar, just as two independent browsers do.
	deviceA, deviceABase := newTextSession(t, base)
	deviceB, deviceBBase := newTextSession(t, base)
	inputs := []struct {
		client *http.Client
		base   *url.URL
		text   string
		device string
	}{
		{deviceA, deviceABase, "电脑：这是一条中文便签。", "电脑"},
		{deviceA, deviceABase, "func greet() {\n\tfmt.Println(\"你好，世界\")\n}", "电脑"},
		{deviceA, deviceABase, "https://example.com/电脑与手机?text=hello", "电脑"},
		{deviceB, deviceBBase, "手机：收到中文文字，可以直接复制。", "手机"},
		{deviceB, deviceBBase, "const greet = () => {\n  return '你好，世界';\n};", "手机"},
		{deviceB, deviceBBase, "https://example.org/notes?from=phone", "手机"},
	}
	wantTexts := make(map[string]bool, len(inputs))
	var firstNoteID string
	for _, input := range inputs {
		note := createTextNote(t, input.client, input.base, input.text, input.device)
		if note.Text != input.text || note.Device != input.device || note.CreatedAt.IsZero() {
			t.Fatalf("便签发送响应内容错误：%+v", note)
		}
		if firstNoteID == "" {
			firstNoteID = note.ID
		}
		wantTexts[input.text] = true
	}
	verifyFileExpiration(t, deviceA, deviceABase)
	rootEntries = listDirectory(t, deviceA, deviceABase, "")
	if hasEntry(rootEntries, ".lanparcel", true) {
		t.Fatalf("根目录意外显示了便签私有目录：%+v", rootEntries)
	}
	if _, err := getFile(deviceA, deviceABase, ".lanparcel/texts.json"); err == nil {
		t.Fatal("通过文件下载接口读取了便签私有存储")
	}
	assertTextNotes(t, deviceA, deviceABase, wantTexts)
	assertTextNotes(t, deviceB, deviceBBase, wantTexts)

	deleteTextNote(t, deviceB, deviceBBase, firstNoteID)
	delete(wantTexts, inputs[0].text)
	assertTextNotes(t, deviceA, deviceABase, wantTexts)
	assertTextNotes(t, deviceB, deviceBBase, wantTexts)

	// Restart the actual executable against the same share directory to prove
	// that notes survive beyond the process that accepted them.
	cancel()
	<-processDone
	restartCtx, restartCancel := context.WithCancel(context.Background())
	restartCmd := exec.CommandContext(restartCtx, binary, "serve", "--dir", share, "--port", "0")
	restartOutput := &capturedOutput{notify: make(chan struct{}, 1)}
	restartCmd.Stdout, restartCmd.Stderr = restartOutput, restartOutput
	if err := restartCmd.Start(); err != nil {
		restartCancel()
		t.Fatalf("重启命令行程序失败：%v", err)
	}
	restartDone := make(chan struct{})
	go func() {
		_ = restartCmd.Wait()
		close(restartDone)
	}()
	t.Cleanup(func() {
		restartCancel()
		<-restartDone
	})
	restartedBase, err := waitForURL(t, restartCtx, restartDone, restartOutput)
	if err != nil {
		t.Fatalf("等待重启服务地址失败：%v\n程序输出：%s", err, restartOutput.String())
	}
	restartedClient, restartedBase := newTextSession(t, restartedBase)
	assertTextNotes(t, restartedClient, restartedBase, wantTexts)
	assertExpiredDownload(t, restartedClient, restartedBase, "限时分享.txt")
}

type textNote struct {
	ID        string    `json:"id"`
	Text      string    `json:"text"`
	Device    string    `json:"device"`
	CreatedAt time.Time `json:"createdAt"`
}

type folderUploadInput struct {
	path    string
	content []byte
}

type folderUploadResult struct {
	RelativePath     string     `json:"relativePath"`
	Size             int64      `json:"size"`
	Status           string     `json:"status"`
	Name             string     `json:"name"`
	Error            string     `json:"error"`
	ExpiresAt        *time.Time `json:"expiresAt"`
	RemainingSeconds int64      `json:"remainingSeconds"`
}

type folderUploadResponse struct {
	Files    []folderUploadResult `json:"files"`
	ShareID  string               `json:"shareId"`
	ShareURL string               `json:"shareURL"`
	ShortURL string               `json:"shortURL"`
	QRURL    string               `json:"qrURL"`
}

func verifyFolderUpload(t *testing.T, client *http.Client, base *url.URL, share string) {
	t.Helper()
	files := []folderUploadInput{
		{path: "项目资料/第一层/第二层/第三层/介绍.txt", content: []byte("项目资料的中文内容")},
		{path: "相册/旅行/北京/第一天/照片.jpg", content: []byte{0, 1, 2, 255}},
		{path: "相册/家庭/照片集/精选/照片.jpg", content: []byte("另一目录中的同名照片")},
		{path: "资料/子目录文件.txt", content: []byte("重名文件的新内容")},
	}

	first := postFolderUpload(t, client, base, "rename", files, "")
	firstNames := map[string]string{"资料/子目录文件.txt": "子目录文件 (1).txt"}
	assertFolderUploadResults(t, first.Files, files, "uploaded", firstNames)
	assertFolderUploadShare(t, first, base)
	assertFolderUploadFiles(t, client, base, share, files, firstNames)
	if got := readShareFile(t, share, "资料/子目录文件.txt"); string(got) != "目录内容" {
		t.Fatalf("另存时覆盖了原有文件：%q", got)
	}

	skipped := postFolderUpload(t, client, base, "skip", files, "")
	assertFolderUploadResults(t, skipped.Files, files, "skipped", nil)
	assertFolderUploadFiles(t, client, base, share, files, firstNames)
	if got := readShareFile(t, share, "资料/子目录文件.txt"); string(got) != "目录内容" {
		t.Fatalf("跳过重名文件时改动了原有文件：%q", got)
	}

	renamed := postFolderUpload(t, client, base, "rename", files, "")
	secondNames := map[string]string{
		"项目资料/第一层/第二层/第三层/介绍.txt": "介绍 (1).txt",
		"相册/旅行/北京/第一天/照片.jpg":     "照片 (1).jpg",
		"相册/家庭/照片集/精选/照片.jpg":     "照片 (1).jpg",
		"资料/子目录文件.txt":            "子目录文件 (2).txt",
	}
	assertFolderUploadResults(t, renamed.Files, files, "uploaded", secondNames)
	assertFolderUploadFiles(t, client, base, share, files, firstNames)
	assertFolderUploadFiles(t, client, base, share, files, secondNames)
}

func postFolderUpload(t *testing.T, client *http.Client, base *url.URL, conflict string, files []folderUploadInput, expiresIn string) folderUploadResponse {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for _, file := range files {
		if err := writer.WriteField("paths", file.path); err != nil {
			t.Fatal(err)
		}
		part, err := writer.CreateFormFile("files", filepath.Base(file.path))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(file.content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	query := url.Values{"conflict": []string{conflict}}
	if expiresIn != "" {
		query.Set("expiresIn", expiresIn)
	}
	u := apiURL(base, "/api/folder-upload", query)
	request, err := http.NewRequest(http.MethodPost, u, &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("上传文件夹失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		result, _ := io.ReadAll(response.Body)
		t.Fatalf("上传文件夹返回 %s：%s", response.Status, result)
	}
	var result folderUploadResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("解析文件夹上传结果失败：%v", err)
	}
	return result
}

func assertFolderUploadShare(t *testing.T, result folderUploadResponse, base *url.URL) {
	t.Helper()
	if result.ShareID == "" || result.ShareURL == "" || result.ShortURL != result.ShareURL || result.QRURL == "" {
		t.Fatalf("文件夹上传结果缺少分享短链接或二维码地址：%+v", result)
	}
	if got, want := result.ShortURL, base.ResolveReference(&url.URL{Path: "/s/" + result.ShareID}).String(); got != want {
		t.Fatalf("文件夹短链接错误：得到 %q，预期 %q", got, want)
	}
	if got, want := result.QRURL, base.ResolveReference(&url.URL{Path: "/api/share/" + result.ShareID + "/qr.png"}).String(); got != want {
		t.Fatalf("文件夹二维码地址错误：得到 %q，预期 %q", got, want)
	}
}

func assertFolderUploadResults(t *testing.T, results []folderUploadResult, files []folderUploadInput, status string, names map[string]string) {
	t.Helper()
	if len(results) != len(files) {
		t.Fatalf("文件夹上传结果数量错误：得到 %d 个，预期 %d 个：%+v", len(results), len(files), results)
	}
	byPath := make(map[string]folderUploadResult, len(results))
	for _, result := range results {
		if _, exists := byPath[result.RelativePath]; exists {
			t.Fatalf("文件夹上传结果包含重复路径 %q", result.RelativePath)
		}
		byPath[result.RelativePath] = result
	}
	for _, file := range files {
		result, exists := byPath[file.path]
		if !exists || result.Status != status || result.Error != "" {
			t.Fatalf("文件 %q 上传结果错误：存在=%v，结果=%+v", file.path, exists, result)
		}
		if status == "uploaded" && result.Size != int64(len(file.content)) {
			t.Fatalf("文件 %q 报告大小 %d，预期 %d", file.path, result.Size, len(file.content))
		}
		if status == "skipped" && result.Size != 0 {
			t.Fatalf("跳过文件 %q 的大小应为 0，得到 %d", file.path, result.Size)
		}
		if result.Name != names[file.path] {
			t.Fatalf("文件 %q 的另存名称为 %q，预期 %q", file.path, result.Name, names[file.path])
		}
	}
}

func assertFolderUploadFiles(t *testing.T, client *http.Client, base *url.URL, share string, files []folderUploadInput, names map[string]string) {
	t.Helper()
	for _, file := range files {
		actualPath := file.path
		if renamed, exists := names[file.path]; exists {
			actualPath = filepath.ToSlash(filepath.Join(filepath.Dir(filepath.FromSlash(file.path)), renamed))
		}
		got := readShareFile(t, share, actualPath)
		if !bytes.Equal(got, file.content) {
			t.Fatalf("接收文件 %q 内容不匹配：得到 %q，预期 %q", actualPath, got, file.content)
		}
		if int64(len(got)) != int64(len(file.content)) {
			t.Fatalf("接收文件 %q 大小为 %d，预期 %d", actualPath, len(got), len(file.content))
		}
		if got := downloadFile(t, client, base, actualPath); !bytes.Equal(got, file.content) {
			t.Fatalf("通过服务下载接收文件 %q 时内容不匹配", actualPath)
		}
	}
}

func readShareFile(t *testing.T, share, relativePath string) []byte {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(share, filepath.FromSlash(relativePath)))
	if err != nil {
		t.Fatalf("读取接收文件 %q 失败：%v", relativePath, err)
	}
	return contents
}

func newTextSession(t *testing.T, tokenBase *url.URL) (*http.Client, *url.URL) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("创建便签会话失败：%v", err)
	}
	client := &http.Client{Timeout: 15 * time.Second, Jar: jar}
	response, err := client.Get(apiURL(tokenBase, "/api/text-notes", nil))
	if err != nil {
		t.Fatalf("初始化便签会话失败：%v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("初始化便签会话返回 %s", response.Status)
	}
	base := *tokenBase
	base.RawQuery = ""
	return client, &base
}

func createTextNote(t *testing.T, client *http.Client, base *url.URL, text, device string) textNote {
	t.Helper()
	body, err := json.Marshal(map[string]string{"text": text, "device": device})
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(http.MethodPost, apiURL(base, "/api/text-notes", nil), bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("发送便签失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		result, _ := io.ReadAll(response.Body)
		t.Fatalf("发送便签返回 %s：%s", response.Status, result)
	}
	var result struct {
		Note textNote `json:"note"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("解析发送便签响应失败：%v", err)
	}
	return result.Note
}

func assertTextNotes(t *testing.T, client *http.Client, base *url.URL, want map[string]bool) {
	t.Helper()
	response, err := client.Get(apiURL(base, "/api/text-notes", nil))
	if err != nil {
		t.Fatalf("读取便签失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("读取便签返回 %s", response.Status)
	}
	var result struct {
		Notes []textNote `json:"notes"`
	}
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("解析便签列表失败：%v", err)
	}
	if len(result.Notes) != len(want) {
		t.Fatalf("便签数量错误：得到 %d 条，预期 %d 条：%+v", len(result.Notes), len(want), result.Notes)
	}
	for _, note := range result.Notes {
		if !want[note.Text] {
			t.Errorf("收到未预期的便签：%q", note.Text)
		}
	}
}

func deleteTextNote(t *testing.T, client *http.Client, base *url.URL, id string) {
	t.Helper()
	request, err := http.NewRequest(http.MethodDelete, apiURL(base, "/api/text-notes/"+url.PathEscape(id), nil), nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("删除便签失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("删除便签返回 %s：%s", response.Status, body)
	}
}

type entry struct {
	Name             string     `json:"name"`
	Path             string     `json:"path"`
	IsDir            bool       `json:"isDir"`
	ExpiresAt        *time.Time `json:"expiresAt"`
	RemainingSeconds int64      `json:"remainingSeconds"`
}

type listResponse struct {
	Entries []entry `json:"entries"`
}

func listDirectory(t *testing.T, client *http.Client, base *url.URL, path string) []entry {
	t.Helper()
	requestURL := apiURL(base, "/api/list", url.Values{"path": []string{path}})
	response, err := client.Get(requestURL)
	if err != nil {
		t.Fatalf("浏览目录 %q 失败：%v", path, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("浏览目录 %q 返回 %s：%s", path, response.Status, body)
	}
	var result listResponse
	if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
		t.Fatalf("解析目录 %q 响应失败：%v", path, err)
	}
	return result.Entries
}

func hasEntry(entries []entry, name string, directory bool) bool {
	for _, item := range entries {
		if item.Name == name && item.IsDir == directory {
			return true
		}
	}
	return false
}

func verifyFileExpiration(t *testing.T, client *http.Client, base *url.URL) {
	t.Helper()
	const name = "限时分享.txt"
	const expirationWindow = 5 * time.Second
	verifyFolderExpiration(t, client, base)

	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write([]byte("到期后应停止下载")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	u := apiURL(base, "/api/upload", url.Values{"expiresIn": []string{expirationWindow.String()}})
	request, err := http.NewRequest(http.MethodPost, u, &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("上传限时文件失败：%v", err)
	}
	if response.StatusCode != http.StatusCreated {
		result, _ := io.ReadAll(response.Body)
		response.Body.Close()
		t.Fatalf("上传限时文件返回 %s：%s", response.Status, result)
	}
	var uploaded struct {
		Files []struct {
			Name             string     `json:"name"`
			ExpiresAt        *time.Time `json:"expiresAt"`
			RemainingSeconds int64      `json:"remainingSeconds"`
		} `json:"files"`
	}
	if err := json.NewDecoder(response.Body).Decode(&uploaded); err != nil {
		response.Body.Close()
		t.Fatalf("解析限时上传结果失败：%v", err)
	}
	response.Body.Close()
	if len(uploaded.Files) != 1 || uploaded.Files[0].Name != name || uploaded.Files[0].ExpiresAt == nil || uploaded.Files[0].RemainingSeconds <= 0 {
		t.Fatalf("限时上传结果缺少到期时间或剩余时长：%+v", uploaded.Files)
	}
	expiresAt := *uploaded.Files[0].ExpiresAt
	if got := downloadFile(t, client, base, name); string(got) != "到期后应停止下载" {
		t.Fatalf("到期前的限时文件下载内容错误：%q", got)
	}
	entries := listDirectory(t, client, base, "")
	var listed *entry
	for i := range entries {
		if entries[i].Name == name {
			listed = &entries[i]
			break
		}
	}
	if listed == nil || listed.ExpiresAt == nil || !listed.ExpiresAt.Equal(expiresAt) || listed.RemainingSeconds <= 0 {
		t.Fatalf("文件列表没有展示有效期和剩余时间：%+v", entries)
	}
	if wait := time.Until(expiresAt.Add(25 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}
	assertExpiredDownload(t, client, base, name)
}

func verifyExpirationUploadPage(t *testing.T, client *http.Client, base *url.URL) {
	t.Helper()
	response, err := client.Get(base.String())
	if err != nil {
		t.Fatalf("打开真实分享首页失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("打开真实分享首页返回 %s", response.Status)
	}
	page, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读取真实分享首页失败：%v", err)
	}
	if !strings.Contains(string(page), `id="file-expiry"`) || !strings.Contains(string(page), "分享有效期") {
		t.Fatalf("真实分享首页没有显示有效期选择：%s", page)
	}
}

func verifyFolderExpiration(t *testing.T, client *http.Client, base *url.URL) {
	t.Helper()
	const relativePath = "资料/限时目录上传.txt"
	const content = "文件夹上传也应支持有效期"
	const expirationWindow = 10 * time.Second
	result := postFolderUpload(t, client, base, "rename", []folderUploadInput{{path: relativePath, content: []byte(content)}}, expirationWindow.String())
	if len(result.Files) != 1 || result.Files[0].RelativePath != relativePath || result.Files[0].Status != "uploaded" || result.Files[0].ExpiresAt == nil || result.Files[0].RemainingSeconds <= 0 {
		t.Fatalf("文件夹上传结果缺少到期时间或剩余时长：%+v", result)
	}
	assertFolderUploadShare(t, result, base)
	if got := downloadFile(t, client, base, relativePath); string(got) != content {
		t.Fatalf("到期前的限时目录文件下载内容错误：%q", got)
	}
	entries := listDirectory(t, client, base, "资料")
	listed := false
	for _, item := range entries {
		if item.Name == filepath.Base(relativePath) {
			if item.ExpiresAt == nil || !item.ExpiresAt.Equal(*result.Files[0].ExpiresAt) || item.RemainingSeconds <= 0 {
				t.Fatalf("文件夹上传文件列表没有展示有效期：%+v", item)
			}
			listed = true
			break
		}
	}
	if !listed {
		t.Fatalf("文件列表没有找到限时文件夹上传结果：%+v", entries)
	}
	if wait := time.Until(result.Files[0].ExpiresAt.Add(25 * time.Millisecond)); wait > 0 {
		time.Sleep(wait)
	}
	assertExpiredDownload(t, client, base, relativePath)
}

func assertExpiredDownload(t *testing.T, client *http.Client, base *url.URL, name string) {
	t.Helper()
	expiredURL := apiURL(base, "/api/download", url.Values{"path": []string{name}})
	expiredResponse, err := client.Get(expiredURL)
	if err != nil {
		t.Fatalf("访问已到期分享链接失败：%v", err)
	}
	defer expiredResponse.Body.Close()
	message, err := io.ReadAll(expiredResponse.Body)
	if err != nil {
		t.Fatalf("读取到期提示失败：%v", err)
	}
	contentType := expiredResponse.Header.Get("Content-Type")
	if expiredResponse.StatusCode != http.StatusGone || !strings.Contains(contentType, "text/html; charset=utf-8") || !strings.Contains(string(message), `<html lang="zh-CN">`) || !strings.Contains(string(message), "文件已到期") {
		t.Fatalf("到期分享链接应返回简体中文 HTML 到期页面和 410，得到 %s（%s）：%s", expiredResponse.Status, contentType, message)
	}
}

func uploadFiles(t *testing.T, client *http.Client, base *url.URL, directory string, files map[string][]byte) {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	for name, contents := range files {
		part, err := writer.CreateFormFile("files", name)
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
	u := apiURL(base, "/api/upload", url.Values{"path": []string{directory}})
	request, err := http.NewRequest(http.MethodPost, u, &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("上传文件失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		result, _ := io.ReadAll(response.Body)
		t.Fatalf("上传文件返回 %s：%s", response.Status, result)
	}
}

func verifyShareE2E(t *testing.T, client *http.Client, base *url.URL) {
	t.Helper()
	const fileName = "手机分享.txt"
	wantContents := []byte("由真实上传生成二维码和短链接")
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	part, err := writer.CreateFormFile("files", fileName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(wantContents); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	uploadURL := apiURL(base, "/api/upload", url.Values{"expiresIn": []string{"24h"}})
	request, err := http.NewRequest(http.MethodPost, uploadURL, &body)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", writer.FormDataContentType())
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("上传分享冒烟文件失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		contents, _ := io.ReadAll(response.Body)
		t.Fatalf("上传分享冒烟文件返回 %s：%s", response.Status, contents)
	}
	var uploaded struct {
		ID        string     `json:"shareId"`
		ShareURL  string     `json:"shareURL"`
		ShortURL  string     `json:"shortURL"`
		QRURL     string     `json:"qrURL"`
		ExpiresAt *time.Time `json:"expiresAt"`
		Files     []struct {
			Name string `json:"name"`
			Path string `json:"path"`
			Size int64  `json:"size"`
		} `json:"files"`
	}
	if err := json.NewDecoder(response.Body).Decode(&uploaded); err != nil {
		t.Fatalf("解析上传分享结果失败：%v", err)
	}
	if uploaded.ID == "" || uploaded.ShareURL == "" || uploaded.ShortURL == "" || uploaded.QRURL == "" || len(uploaded.Files) != 1 || uploaded.Files[0].Name != fileName || uploaded.Files[0].Size != int64(len(wantContents)) {
		t.Fatalf("上传没有返回完整的分享链接和二维码：%+v", uploaded)
	}
	if uploaded.ExpiresAt == nil || !uploaded.ExpiresAt.After(time.Now()) {
		t.Fatalf("分享结果未保留上传文件的有效期：%+v", uploaded.ExpiresAt)
	}

	shortURL := resolveShareURL(t, base, uploaded.ShortURL)
	if shortURL.Path != "/s/"+uploaded.ID {
		t.Fatalf("短链接没有指向分享详情页：%s", shortURL)
	}
	anonymous := &http.Client{Timeout: 15 * time.Second}
	pageResponse, err := anonymous.Get(shortURL.String())
	if err != nil {
		t.Fatalf("匿名访问短链接失败：%v", err)
	}
	page, readErr := io.ReadAll(pageResponse.Body)
	pageResponse.Body.Close()
	if readErr != nil || pageResponse.StatusCode != http.StatusOK || !strings.Contains(pageResponse.Header.Get("Content-Type"), "text/html") || !strings.Contains(string(page), "lang=\"zh-CN\"") {
		t.Fatalf("短链接没有打开简体中文分享页：HTTP %s，读取错误 %v", pageResponse.Status, readErr)
	}

	shareResponse, err := anonymous.Get(apiURL(base, "/api/share/"+uploaded.ID, nil))
	if err != nil {
		t.Fatalf("读取公开分享详情失败：%v", err)
	}
	var shared struct {
		ID        string     `json:"shareId"`
		ExpiresAt *time.Time `json:"expiresAt"`
		Files     []struct {
			Name        string `json:"name"`
			DownloadURL string `json:"downloadURL"`
		} `json:"files"`
	}
	if shareResponse.StatusCode != http.StatusOK {
		contents, _ := io.ReadAll(shareResponse.Body)
		shareResponse.Body.Close()
		t.Fatalf("公开分享详情返回 %s：%s", shareResponse.Status, contents)
	}
	if err := json.NewDecoder(shareResponse.Body).Decode(&shared); err != nil {
		shareResponse.Body.Close()
		t.Fatalf("解析公开分享详情失败：%v", err)
	}
	shareResponse.Body.Close()
	if shared.ID != uploaded.ID || shared.ExpiresAt == nil || len(shared.Files) != 1 || shared.Files[0].Name != fileName || shared.Files[0].DownloadURL == "" {
		t.Fatalf("分享详情没有保留文件和有效期：%+v", shared)
	}
	fileResponse, err := anonymous.Get(resolveShareURL(t, base, shared.Files[0].DownloadURL).String())
	if err != nil {
		t.Fatalf("通过分享详情下载文件失败：%v", err)
	}
	gotContents, readErr := io.ReadAll(fileResponse.Body)
	fileResponse.Body.Close()
	if readErr != nil || fileResponse.StatusCode != http.StatusOK || !bytes.Equal(gotContents, wantContents) {
		t.Fatalf("分享下载内容不匹配：HTTP %s，读取错误 %v，内容 %q", fileResponse.Status, readErr, gotContents)
	}

	qrResponse, err := anonymous.Get(resolveShareURL(t, base, uploaded.QRURL).String())
	if err != nil {
		t.Fatalf("下载分享二维码失败：%v", err)
	}
	qrImage, readErr := png.Decode(qrResponse.Body)
	qrResponse.Body.Close()
	if readErr != nil || qrResponse.StatusCode != http.StatusOK || !strings.HasPrefix(qrResponse.Header.Get("Content-Type"), "image/png") {
		t.Fatalf("分享二维码不是有效 PNG：HTTP %s，读取错误 %v", qrResponse.Status, readErr)
	}
	width, height := qrImage.Bounds().Dx(), qrImage.Bounds().Dy()
	pixels := make([]int, width*height)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			r, g, b, _ := qrImage.At(x+qrImage.Bounds().Min.X, y+qrImage.Bounds().Min.Y).RGBA()
			pixels[y*width+x] = int((r>>8)<<16 | (g>>8)<<8 | b>>8)
		}
	}
	bitmap, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(gozxing.NewRGBLuminanceSource(width, height, pixels)))
	if err != nil {
		t.Fatalf("读取二维码图像失败：%v", err)
	}
	decoded, err := qrreader.NewQRCodeReader().Decode(bitmap, nil)
	if err != nil {
		t.Fatalf("二维码图片无法被扫码器识别：%v", err)
	}
	if decoded.GetText() != uploaded.ShortURL {
		t.Fatalf("二维码内容没有指向短链接：得到 %q，预期 %q", decoded.GetText(), uploaded.ShortURL)
	}
}

func resolveShareURL(t *testing.T, base *url.URL, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("分享地址格式无效 %q：%v", raw, err)
	}
	return base.ResolveReference(parsed)
}

func downloadFile(t *testing.T, client *http.Client, base *url.URL, path string) []byte {
	t.Helper()
	contents, err := getFile(client, base, path)
	if err != nil {
		t.Fatalf("下载文件 %q 失败：%v", path, err)
	}
	return contents
}

func getFile(client *http.Client, base *url.URL, path string) ([]byte, error) {
	response, err := client.Get(apiURL(base, "/api/download", url.Values{"path": []string{path}}))
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", response.Status)
	}
	return io.ReadAll(response.Body)
}

func downloadZip(t *testing.T, client *http.Client, base *url.URL, paths []string) map[string]string {
	t.Helper()
	form := make(url.Values)
	for _, path := range paths {
		form.Add("path", path)
	}
	request, err := http.NewRequest(http.MethodPost, apiURL(base, "/api/zip", nil), strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := client.Do(request)
	if err != nil {
		t.Fatalf("打包下载失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("打包下载返回 %s：%s", response.Status, body)
	}
	archive, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("读取 ZIP 响应失败：%v", err)
	}
	reader, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
	if err != nil {
		t.Fatalf("响应不是有效 ZIP：%v", err)
	}
	result := make(map[string]string)
	for _, file := range reader.File {
		contents, err := file.Open()
		if err != nil {
			t.Fatalf("打开 ZIP 条目 %q 失败：%v", file.Name, err)
		}
		data, readErr := io.ReadAll(contents)
		closeErr := contents.Close()
		if readErr != nil {
			t.Fatalf("读取 ZIP 条目 %q 失败：%v", file.Name, readErr)
		}
		if closeErr != nil {
			t.Fatalf("关闭 ZIP 条目 %q 失败：%v", file.Name, closeErr)
		}
		result[file.Name] = string(data)
	}
	return result
}

func uploadFileStream(t *testing.T, client *http.Client, base *url.URL, directory, name, sourcePath string) {
	t.Helper()
	reader, writer := io.Pipe()
	multipartWriter := multipart.NewWriter(writer)
	request, err := http.NewRequest(http.MethodPost, apiURL(base, "/api/upload", url.Values{"path": []string{directory}}), reader)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", multipartWriter.FormDataContentType())
	writerDone := make(chan error, 1)
	go func() {
		part, writeErr := multipartWriter.CreateFormFile("files", name)
		if writeErr == nil {
			var source *os.File
			source, writeErr = os.Open(sourcePath)
			if writeErr == nil {
				_, writeErr = io.Copy(part, source)
				if closeErr := source.Close(); writeErr == nil {
					writeErr = closeErr
				}
			}
		}
		if closeErr := multipartWriter.Close(); writeErr == nil {
			writeErr = closeErr
		}
		_ = writer.CloseWithError(writeErr)
		writerDone <- writeErr
	}()
	response, requestErr := client.Do(request)
	if requestErr != nil {
		_ = reader.CloseWithError(requestErr)
		<-writerDone
		t.Fatalf("流式上传大文件失败：%v", requestErr)
	}
	defer response.Body.Close()
	writeErr := <-writerDone
	if writeErr != nil {
		t.Fatalf("读取大文件并写入上传流失败：%v", writeErr)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		body, _ := io.ReadAll(response.Body)
		t.Fatalf("流式上传大文件返回 %s：%s", response.Status, body)
	}
}

func assertDownloadMatches(t *testing.T, client *http.Client, base *url.URL, path, sourcePath string) {
	t.Helper()
	source, err := os.Open(sourcePath)
	if err != nil {
		t.Fatal(err)
	}
	wantHash := sha256.New()
	wantSize, hashErr := io.Copy(wantHash, source)
	closeErr := source.Close()
	if hashErr != nil || closeErr != nil {
		t.Fatalf("计算本地文件摘要失败：%v %v", hashErr, closeErr)
	}
	response, err := client.Get(apiURL(base, "/api/download", url.Values{"path": []string{path}}))
	if err != nil {
		t.Fatalf("流式下载大文件失败：%v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("流式下载大文件返回 %s", response.Status)
	}
	gotHash := sha256.New()
	gotSize, err := io.Copy(gotHash, response.Body)
	if err != nil {
		t.Fatalf("读取下载流失败：%v", err)
	}
	if gotSize != wantSize || !bytes.Equal(gotHash.Sum(nil), wantHash.Sum(nil)) {
		t.Fatalf("大文件下载内容不匹配：大小 %d，预期 %d", gotSize, wantSize)
	}
}

type repeatingReader struct {
	pattern  []byte
	position int
}

func (reader *repeatingReader) Read(buffer []byte) (int, error) {
	for index := range buffer {
		buffer[index] = reader.pattern[reader.position]
		reader.position = (reader.position + 1) % len(reader.pattern)
	}
	return len(buffer), nil
}

func apiURL(base *url.URL, path string, values url.Values) string {
	copy := *base
	copy.Path, copy.RawPath = path, ""
	query := copy.Query()
	for key, items := range values {
		query.Del(key)
		for _, item := range items {
			query.Add(key, item)
		}
	}
	copy.RawQuery = query.Encode()
	return copy.String()
}

var addressPattern = regexp.MustCompile(`https?://[^\s\x1b]+`)

func waitForURL(t *testing.T, ctx context.Context, processDone <-chan struct{}, output *capturedOutput) (*url.URL, error) {
	t.Helper()
	deadline := time.NewTimer(20 * time.Second)
	defer deadline.Stop()
	for {
		for _, match := range addressPattern.FindAllString(output.String(), -1) {
			match = strings.TrimRight(match, ",.;)")
			parsed, err := url.Parse(match)
			if err == nil && parsed.Host != "" && parsed.Query().Get("token") != "" {
				return parsed, nil
			}
		}
		select {
		case <-output.notify:
		case <-deadline.C:
			return nil, fmt.Errorf("20 秒内没有打印带访问口令的地址")
		case <-ctx.Done():
			return nil, fmt.Errorf("服务进程已退出")
		case <-processDone:
			return nil, fmt.Errorf("服务进程已提前退出")
		}
	}
}

type capturedOutput struct {
	mu     sync.Mutex
	data   bytes.Buffer
	notify chan struct{}
}

func (output *capturedOutput) Write(data []byte) (int, error) {
	output.mu.Lock()
	n, err := output.data.Write(data)
	output.mu.Unlock()
	select {
	case output.notify <- struct{}{}:
	default:
	}
	return n, err
}

func (output *capturedOutput) String() string {
	output.mu.Lock()
	defer output.mu.Unlock()
	return output.data.String()
}
