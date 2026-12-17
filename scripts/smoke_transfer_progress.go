package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const uploadChunkSize = 4 * 1024 * 1024

type uploadSession struct {
	ID        string `json:"id"`
	Size      int64  `json:"size"`
	Offset    int64  `json:"offset"`
	ChunkSize int64  `json:"chunkSize"`
}

type cliTransferState struct {
	ID      string `json:"id"`
	Kind    string `json:"kind"`
	Service string `json:"service"`
	Token   string `json:"token"`
	Source  string `json:"source"`
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	Offset  int64  `json:"offset"`
	SHA256  string `json:"sha256"`
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type runningServer struct {
	command *exec.Cmd
	output  *lockedBuffer
	done    chan error
	baseURL string
	token   string
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "传输进度冒烟验证失败：", err)
		os.Exit(1)
	}
}

func run() error {
	repositoryRoot, err := findRepositoryRoot()
	if err != nil {
		return err
	}
	temporaryDirectory, err := os.MkdirTemp("", "lanparcel-transfer-progress-*")
	if err != nil {
		return fmt.Errorf("创建临时目录失败：%w", err)
	}
	defer os.RemoveAll(temporaryDirectory)

	shareDirectory := filepath.Join(temporaryDirectory, "receiver")
	if err := os.MkdirAll(shareDirectory, 0o755); err != nil {
		return fmt.Errorf("创建接收目录失败：%w", err)
	}

	binaryPath := filepath.Join(temporaryDirectory, "lanparcel")
	if runtime.GOOS == "windows" {
		binaryPath += ".exe"
	}
	build := exec.Command("go", "build", "-o", binaryPath, ".")
	build.Dir = repositoryRoot
	if output, err := build.CombinedOutput(); err != nil {
		return fmt.Errorf("构建 Lanparcel 失败：%w\n%s", err, strings.TrimSpace(string(output)))
	}

	sourcePath := filepath.Join(temporaryDirectory, "重启后续传的文件.bin")
	sourceSize := int64(uploadChunkSize + 768*1024 + 17)
	if err := writeSampleFile(sourcePath, sourceSize); err != nil {
		return err
	}
	sourceHash, err := hashFile(sourcePath)
	if err != nil {
		return fmt.Errorf("计算发送文件 SHA-256 失败：%w", err)
	}

	server, err := startServer(binaryPath, shareDirectory)
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 20 * time.Second}
	session, err := createUpload(client, server, filepath.Base(sourcePath), sourceSize, sourceHash)
	if err != nil {
		stopErr := server.stop()
		return errors.Join(err, stopErr)
	}
	if err := uploadFirstChunk(client, server, session.ID, sourcePath, session.Offset); err != nil {
		stopErr := server.stop()
		return errors.Join(err, stopErr)
	}
	if err := server.stop(); err != nil {
		return fmt.Errorf("停止首个接收服务失败：%w", err)
	}

	server, err = startServer(binaryPath, shareDirectory)
	if err != nil {
		return err
	}
	defer server.stop()

	serverOffset, err := server.readUploadOffset(client, session.ID, sourceSize)
	if err != nil {
		return err
	}
	if serverOffset != uploadChunkSize {
		return fmt.Errorf("重启后服务端偏移为 %d，预期为 %d", serverOffset, uploadChunkSize)
	}

	stateDirectory := filepath.Join(temporaryDirectory, "client-state")
	if err := writeCLIState(stateDirectory, cliTransferState{
		ID:      session.ID,
		Kind:    "upload",
		Service: server.baseURL,
		Token:   server.token,
		Source:  sourcePath,
		Name:    filepath.Base(sourcePath),
		Size:    sourceSize,
		Offset:  uploadChunkSize,
		SHA256:  sourceHash,
	}); err != nil {
		return err
	}

	resume := exec.Command(binaryPath, "transfer", "resume", "upload", session.ID, "--state-dir", stateDirectory)
	resume.Dir = repositoryRoot
	output, err := resume.CombinedOutput()
	if err != nil {
		return fmt.Errorf("CLI 恢复上传失败：%w\n%s", err, strings.TrimSpace(string(output)))
	}
	outputText := string(output)
	expectedProgress := fmt.Sprintf("上传 %s：%d/%d 字节", session.ID, sourceSize, sourceSize)
	expectedCompletion := fmt.Sprintf("上传完成：%s", session.ID)
	if !strings.Contains(outputText, expectedProgress) {
		return fmt.Errorf("CLI 恢复上传未输出预期进度 %q\n%s", expectedProgress, strings.TrimSpace(outputText))
	}
	if !strings.Contains(outputText, expectedCompletion) {
		return fmt.Errorf("CLI 恢复上传未输出完成状态 %q\n%s", expectedCompletion, strings.TrimSpace(outputText))
	}

	receivedPath := filepath.Join(shareDirectory, filepath.Base(sourcePath))
	receivedHash, err := hashFile(receivedPath)
	if err != nil {
		return fmt.Errorf("读取接收文件失败：%w", err)
	}
	if receivedHash != sourceHash {
		return fmt.Errorf("接收文件 SHA-256 不匹配：发送端 %s，接收端 %s", sourceHash, receivedHash)
	}

	fmt.Printf("传输进度恢复冒烟验证通过：重启前 %d/%d 字节，重启后 CLI 续传完成，SHA-256 %s\n", uploadChunkSize, sourceSize, sourceHash)
	return nil
}

func findRepositoryRoot() (string, error) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		return "", errors.New("无法定位 smoke 脚本")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(sourceFile), ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return "", fmt.Errorf("脚本所在目录没有 go.mod：%w", err)
	}
	return root, nil
}

func writeSampleFile(path string, size int64) error {
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("创建发送文件失败：%w", err)
	}
	defer file.Close()

	pattern := []byte("Lanparcel transfer progress recovery smoke.\n")
	reader := &repeatingReader{pattern: pattern}
	if _, err := io.CopyN(file, reader, size); err != nil {
		return fmt.Errorf("写入发送文件失败：%w", err)
	}
	return nil
}

type repeatingReader struct {
	pattern []byte
	offset  int
}

func (r *repeatingReader) Read(destination []byte) (int, error) {
	for index := range destination {
		destination[index] = r.pattern[r.offset]
		r.offset = (r.offset + 1) % len(r.pattern)
	}
	return len(destination), nil
}

func hashFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func startServer(binaryPath, shareDirectory string) (*runningServer, error) {
	server := &runningServer{
		command: exec.Command(binaryPath, "serve", "--dir", shareDirectory, "--port", "0"),
		output:  &lockedBuffer{},
		done:    make(chan error, 1),
	}
	server.command.Stdout = server.output
	server.command.Stderr = server.output
	if err := server.command.Start(); err != nil {
		return nil, fmt.Errorf("启动接收服务失败：%w", err)
	}
	go func() {
		server.done <- server.command.Wait()
	}()

	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if baseURL, token := parseServerAddress(server.output.String()); baseURL != "" {
			server.baseURL = baseURL
			server.token = token
			return server, nil
		}
		select {
		case err := <-server.done:
			return nil, fmt.Errorf("接收服务提前退出：%v\n%s", err, strings.TrimSpace(server.output.String()))
		default:
			time.Sleep(50 * time.Millisecond)
		}
	}
	_ = server.stop()
	return nil, fmt.Errorf("等待接收服务地址超时\n%s", strings.TrimSpace(server.output.String()))
}

func parseServerAddress(output string) (string, string) {
	for _, line := range strings.Split(output, "\n") {
		address, ok := strings.CutPrefix(strings.TrimSpace(line), "访问地址：")
		if !ok {
			continue
		}
		parsed, err := url.Parse(strings.TrimSpace(address))
		if err != nil {
			continue
		}
		token := parsed.Query().Get("token")
		if token == "" || parsed.Scheme == "" || parsed.Host == "" {
			continue
		}
		return parsed.Scheme + "://" + parsed.Host, token
	}
	return "", ""
}

func (server *runningServer) stop() error {
	if server == nil || server.command.Process == nil {
		return nil
	}
	_ = server.command.Process.Kill()
	select {
	case err := <-server.done:
		if err != nil {
			var exitError *exec.ExitError
			if errors.As(err, &exitError) && exitError.ExitCode() == -1 {
				return nil
			}
		}
		return nil
	case <-time.After(10 * time.Second):
		return errors.New("等待接收服务退出超时")
	}
}

func createUpload(client *http.Client, server *runningServer, name string, size int64, digest string) (uploadSession, error) {
	body, err := json.Marshal(map[string]any{"name": name, "size": size, "sha256": digest, "path": ""})
	if err != nil {
		return uploadSession{}, err
	}
	request, err := http.NewRequest(http.MethodPost, server.baseURL+"/api/uploads", bytes.NewReader(body))
	if err != nil {
		return uploadSession{}, err
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Lanparcel-Token", server.token)
	response, err := client.Do(request)
	if err != nil {
		return uploadSession{}, fmt.Errorf("创建上传会话失败：%w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusCreated {
		return uploadSession{}, responseError("创建上传会话", response)
	}
	var session uploadSession
	if err := json.NewDecoder(response.Body).Decode(&session); err != nil {
		return uploadSession{}, fmt.Errorf("解析上传会话失败：%w", err)
	}
	if session.ID == "" || session.Size != size {
		return uploadSession{}, fmt.Errorf("服务端返回的上传会话无效：编号 %q，大小 %d", session.ID, session.Size)
	}
	return session, nil
}

func uploadFirstChunk(client *http.Client, server *runningServer, id, sourcePath string, offset int64) error {
	file, err := os.Open(sourcePath)
	if err != nil {
		return fmt.Errorf("打开发送文件失败：%w", err)
	}
	defer file.Close()
	chunk := make([]byte, uploadChunkSize)
	if _, err := io.ReadFull(file, chunk); err != nil {
		return fmt.Errorf("读取首个上传分块失败：%w", err)
	}
	request, err := http.NewRequest(http.MethodPatch, server.baseURL+"/api/uploads/"+url.PathEscape(id), bytes.NewReader(chunk))
	if err != nil {
		return err
	}
	request.Header.Set("Content-Type", "application/offset+octet-stream")
	request.Header.Set("Upload-Offset", fmt.Sprintf("%d", offset))
	request.Header.Set("X-Lanparcel-Token", server.token)
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("发送首个上传分块失败：%w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return responseError("发送首个上传分块", response)
	}
	if got := response.Header.Get("Upload-Offset"); got != fmt.Sprintf("%d", uploadChunkSize) {
		return fmt.Errorf("首个分块完成后服务端偏移为 %q", got)
	}
	return nil
}

func (server *runningServer) readUploadOffset(client *http.Client, id string, size int64) (int64, error) {
	request, err := http.NewRequest(http.MethodHead, server.baseURL+"/api/uploads/"+url.PathEscape(id), nil)
	if err != nil {
		return 0, err
	}
	request.Header.Set("X-Lanparcel-Token", server.token)
	response, err := client.Do(request)
	if err != nil {
		return 0, fmt.Errorf("查询重启后上传进度失败：%w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return 0, responseError("查询重启后上传进度", response)
	}
	if got := response.Header.Get("Upload-Length"); got != fmt.Sprintf("%d", size) {
		return 0, fmt.Errorf("重启后服务端文件大小为 %q，预期为 %d", got, size)
	}
	var offset int64
	if _, err := fmt.Sscan(response.Header.Get("Upload-Offset"), &offset); err != nil {
		return 0, fmt.Errorf("解析重启后上传偏移失败：%w", err)
	}
	return offset, nil
}

func writeCLIState(directory string, state cliTransferState) error {
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return fmt.Errorf("创建 CLI 状态目录失败：%w", err)
	}
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 CLI 续传状态失败：%w", err)
	}
	statePath := filepath.Join(directory, state.ID+".json")
	if err := os.WriteFile(statePath, encoded, 0o600); err != nil {
		return fmt.Errorf("保存 CLI 续传状态失败：%w", err)
	}
	return nil
}

func responseError(action string, response *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	message := strings.TrimSpace(string(body))
	if message == "" {
		message = response.Status
	}
	return fmt.Errorf("%s失败：HTTP %s：%s", action, response.Status, message)
}
