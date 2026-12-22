package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const transferChunkSize int64 = 4 * 1024 * 1024
const transferRetryCount = 5

type transferState struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	Service  string `json:"service,omitempty"`
	Token    string `json:"token,omitempty"`
	URL      string `json:"url,omitempty"`
	Output   string `json:"output,omitempty"`
	Source   string `json:"source,omitempty"`
	Name     string `json:"name,omitempty"`
	Dir      string `json:"dir,omitempty"`
	Size     int64  `json:"size"`
	Offset   int64  `json:"offset"`
	SHA256   string `json:"sha256,omitempty"`
	ETag     string `json:"etag,omitempty"`
	Complete bool   `json:"complete,omitempty"`
	Updated  string `json:"updated,omitempty"`
}

type uploadInitResponse struct {
	ID        string `json:"id"`
	Offset    int64  `json:"offset"`
	Size      int64  `json:"size"`
	ChunkSize int64  `json:"chunkSize"`
	ExpiresAt string `json:"expiresAt"`
}

type transferCommandOptions struct {
	stateDir string
}

func transferCommand(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(`用法：lanparcel transfer <upload|download|resume> [选项]

命令：
  upload FILE [--dir PATH]             分块上传文件
  download URL [--output PATH]         分块下载文件
  resume upload ID                     恢复上传
  resume download ID                   恢复下载

选项：
  --state-dir PATH                     保存恢复状态，默认 $HOME/.lanparcel/transfers

连接服务时使用 LANPARCEL_URL 和 LANPARCEL_TOKEN，也可在 URL 中包含 ?token=...。
`)
		return nil
	}
	switch args[0] {
	case "upload":
		return transferUploadCommand(args[1:])
	case "download":
		return transferDownloadCommand(args[1:])
	case "resume":
		return transferResumeCommand(args[1:])
	default:
		return fmt.Errorf("未知 transfer 子命令 %q；运行 lanparcel transfer --help 查看用法", args[0])
	}
}

func parseStateDir(flagsArgs []string, name string) (string, []string, error) {
	stateDir := ""
	kept := make([]string, 0, len(flagsArgs))
	for i := 0; i < len(flagsArgs); i++ {
		arg := flagsArgs[i]
		if arg == "--state-dir" {
			if i+1 >= len(flagsArgs) {
				return "", nil, fmt.Errorf("--state-dir 需要路径")
			}
			stateDir = flagsArgs[i+1]
			i++
			continue
		}
		if strings.HasPrefix(arg, "--state-dir=") {
			stateDir = strings.TrimPrefix(arg, "--state-dir=")
			continue
		}
		kept = append(kept, arg)
	}
	if stateDir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", nil, fmt.Errorf("无法确定用户目录：%w", err)
		}
		stateDir = filepath.Join(home, ".lanparcel", "transfers")
	}
	if stateDir == "" {
		return "", nil, fmt.Errorf("状态目录不能为空")
	}
	return stateDir, kept, nil
}

func transferUploadCommand(args []string) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Println("用法：lanparcel transfer upload FILE [--dir PATH] [--state-dir PATH]")
		return nil
	}
	stateDir, args, err := parseStateDir(args, "upload")
	if err != nil {
		return err
	}
	dir := ""
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--dir":
			if i+1 >= len(args) {
				return fmt.Errorf("--dir 需要路径")
			}
			dir, i = args[i+1], i+1
		case strings.HasPrefix(args[i], "--dir="):
			dir = strings.TrimPrefix(args[i], "--dir=")
		case strings.HasPrefix(args[i], "-"):
			return fmt.Errorf("未知选项：%s", args[i])
		default:
			positional = append(positional, args[i])
		}
	}
	if len(positional) != 1 {
		return fmt.Errorf("用法：lanparcel transfer upload FILE [--dir PATH] [--state-dir PATH]")
	}
	return uploadTransfer(positional[0], dir, stateDir)
}

func transferDownloadCommand(args []string) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Println("用法：lanparcel transfer download URL [--output PATH] [--state-dir PATH]")
		return nil
	}
	stateDir, args, err := parseStateDir(args, "download")
	if err != nil {
		return err
	}
	output := ""
	positional := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--output", args[i] == "-o":
			if i+1 >= len(args) {
				return fmt.Errorf("--output 需要路径")
			}
			output, i = args[i+1], i+1
		case strings.HasPrefix(args[i], "--output="):
			output = strings.TrimPrefix(args[i], "--output=")
		case strings.HasPrefix(args[i], "-"):
			return fmt.Errorf("未知选项：%s", args[i])
		default:
			positional = append(positional, args[i])
		}
	}
	if len(positional) != 1 {
		return fmt.Errorf("用法：lanparcel transfer download URL [--output PATH] [--state-dir PATH]")
	}
	return downloadTransfer(positional[0], output, stateDir)
}

func transferResumeCommand(args []string) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Println("用法：lanparcel transfer resume <upload|download> ID [--state-dir PATH]")
		return nil
	}
	stateDir, args, err := parseStateDir(args, "resume")
	if err != nil {
		return err
	}
	if len(args) != 2 || (args[0] != "upload" && args[0] != "download") {
		return fmt.Errorf("用法：lanparcel transfer resume <upload|download> ID [--state-dir PATH]")
	}
	state, err := readTransferState(stateDir, args[1])
	if err != nil {
		return err
	}
	if state.Kind != args[0] {
		return fmt.Errorf("恢复类型不匹配：状态 %s 属于 %s", state.ID, state.Kind)
	}
	if state.Complete {
		fmt.Printf("传输 %s 已完成。\n", state.ID)
		return nil
	}
	if args[0] == "upload" {
		return continueUpload(&state, stateDir)
	}
	return continueDownload(&state, stateDir)
}

func uploadTransfer(fileName, dir, stateDir string) error {
	filePath, err := filepath.Abs(fileName)
	if err != nil {
		return fmt.Errorf("解析文件路径失败：%w", err)
	}
	info, err := os.Stat(filePath)
	if err != nil {
		return fmt.Errorf("读取文件失败：%w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("上传路径不是普通文件：%s", fileName)
	}
	hash, err := hashFile(filePath)
	if err != nil {
		return fmt.Errorf("计算 SHA-256 失败：%w", err)
	}
	base, token, err := requestService()
	if err != nil {
		return err
	}
	cleanDir, err := cleanTransferDir(dir)
	if err != nil {
		return err
	}
	body, _ := json.Marshal(map[string]any{"name": filepath.Base(filePath), "size": info.Size(), "sha256": hash, "path": cleanDir})
	req, err := http.NewRequest(http.MethodPost, strings.TrimRight(base, "/")+"/api/uploads", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("构造上传请求失败：%w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Lanparcel-Token", token)
	resp, err := transferHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("初始化上传失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return transferHTTPError("初始化上传", resp)
	}
	var init uploadInitResponse
	if err := json.NewDecoder(resp.Body).Decode(&init); err != nil || init.ID == "" {
		if err == nil {
			err = errors.New("响应缺少 id")
		}
		return fmt.Errorf("解析上传初始化响应失败：%w", err)
	}
	state := transferState{ID: init.ID, Kind: "upload", Service: strings.TrimRight(base, "/"), Token: token, Source: filePath, Name: filepath.Base(filePath), Dir: cleanDir, Size: info.Size(), Offset: init.Offset, SHA256: hash, Updated: time.Now().UTC().Format(time.RFC3339)}
	if init.Size > 0 && init.Size != state.Size {
		return fmt.Errorf("服务端文件大小与本地不一致")
	}
	if err := writeTransferState(stateDir, &state); err != nil {
		return err
	}
	fmt.Printf("上传编号：%s\n", state.ID)
	return continueUpload(&state, stateDir)
}

var transferHTTPClient = &http.Client{Timeout: 45 * time.Second}

func continueUpload(state *transferState, stateDir string) error {
	file, err := os.Open(state.Source)
	if err != nil {
		return fmt.Errorf("打开待上传文件失败：%w", err)
	}
	defer file.Close()
	if info, statErr := file.Stat(); statErr != nil || info.Size() != state.Size {
		return fmt.Errorf("本地文件已改变，无法安全恢复上传")
	}
	if err := syncUploadOffset(state); err != nil {
		return err
	}
	buf := make([]byte, transferChunkSize)
	for state.Offset < state.Size {
		if _, err := file.Seek(state.Offset, io.SeekStart); err != nil {
			return fmt.Errorf("定位上传位置失败：%w", err)
		}
		want := state.Size - state.Offset
		if int64(len(buf)) > want {
			buf = buf[:want]
		}
		n, readErr := io.ReadFull(file, buf)
		if readErr != nil && !(readErr == io.ErrUnexpectedEOF && int64(n) == want) {
			return fmt.Errorf("读取上传文件失败：%w", readErr)
		}
		chunk := append([]byte(nil), buf[:n]...)
		next, err := patchUpload(state, chunk)
		if err != nil {
			return err
		}
		state.Offset = next
		state.Updated = time.Now().UTC().Format(time.RFC3339)
		if err := writeTransferState(stateDir, state); err != nil {
			return err
		}
		fmt.Printf("上传 %s：%d/%d 字节\n", state.ID, state.Offset, state.Size)
	}
	req, err := newTransferRequest(http.MethodPost, state.Service+"/api/uploads/"+url.PathEscape(state.ID)+"/complete", state.Token, nil)
	if err != nil {
		return err
	}
	resp, err := transferHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("完成上传失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return transferHTTPError("完成上传", resp)
	}
	state.Complete = true
	state.Updated = time.Now().UTC().Format(time.RFC3339)
	if err := writeTransferState(stateDir, state); err != nil {
		return err
	}
	fmt.Printf("上传完成：%s\n", state.ID)
	return nil
}

func syncUploadOffset(state *transferState) error {
	req, err := newTransferRequest(http.MethodHead, state.Service+"/api/uploads/"+url.PathEscape(state.ID), state.Token, nil)
	if err != nil {
		return err
	}
	resp, err := transferHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("查询上传进度失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return transferHTTPError("查询上传进度", resp)
	}
	if value := resp.Header.Get("Upload-Length"); value != "" {
		if size, parseErr := strconv.ParseInt(value, 10, 64); parseErr == nil && size != state.Size {
			return fmt.Errorf("服务端文件大小不匹配")
		}
	}
	if value := resp.Header.Get("Upload-Offset"); value != "" {
		offset, parseErr := strconv.ParseInt(value, 10, 64)
		if parseErr != nil || offset < 0 || offset > state.Size {
			return fmt.Errorf("服务端返回无效上传位置")
		}
		state.Offset = offset
	}
	return nil
}

func patchUpload(state *transferState, chunk []byte) (int64, error) {
	var lastErr error
	for attempt := 0; attempt < transferRetryCount; attempt++ {
		req, err := newTransferRequest(http.MethodPatch, state.Service+"/api/uploads/"+url.PathEscape(state.ID), state.Token, bytes.NewReader(chunk))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/offset+octet-stream")
		req.Header.Set("Upload-Offset", strconv.FormatInt(state.Offset, 10))
		resp, err := transferHTTPClient.Do(req)
		if err != nil {
			lastErr = err
			transferRetrySleep(attempt)
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		if resp.StatusCode == http.StatusConflict {
			value := resp.Header.Get("Upload-Offset")
			offset, parseErr := strconv.ParseInt(value, 10, 64)
			if parseErr == nil && offset >= 0 && offset <= state.Size {
				state.Offset = offset
				return offset, nil
			}
			return 0, fmt.Errorf("服务端返回冲突位置无效")
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			value := resp.Header.Get("Upload-Offset")
			offset, parseErr := strconv.ParseInt(value, 10, 64)
			if parseErr != nil {
				offset = state.Offset + int64(len(chunk))
			}
			return offset, nil
		}
		lastErr = fmt.Errorf("服务返回 HTTP %s", resp.Status)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			break
		}
		transferRetrySleep(attempt)
	}
	return 0, fmt.Errorf("上传分块失败：%w", lastErr)
}

func downloadTransfer(source, output, stateDir string) error {
	parsed, err := url.Parse(source)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return fmt.Errorf("下载 URL 必须是有效的 http/https 地址")
	}
	if output == "" {
		output = path.Base(parsed.Path)
		if strings.HasSuffix(strings.TrimRight(parsed.Path, "/"), "/zip") {
			output = "lanparcel.zip"
		}
		if output == "" || output == "." || output == "/" {
			output = "lanparcel-download"
		}
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return fmt.Errorf("解析输出路径失败：%w", err)
	}
	token := parsed.Query().Get("token")
	if token == "" {
		if envToken := os.Getenv("LANPARCEL_TOKEN"); envToken != "" {
			token = envToken
		}
	}
	service := parsed.Scheme + "://" + parsed.Host
	state := transferState{ID: newTransferID(), Kind: "download", Service: service, Token: token, URL: source, Output: output}
	if err := writeTransferState(stateDir, &state); err != nil {
		return err
	}
	fmt.Printf("下载编号：%s\n", state.ID)
	return continueDownload(&state, stateDir)
}

func continueDownload(state *transferState, stateDir string) error {
	if state.URL == "" || state.Output == "" {
		return fmt.Errorf("下载状态缺少源 URL 或输出路径")
	}
	if state.Size < 0 {
		return continueStreamDownload(state, stateDir)
	}
	if state.Offset == 0 {
		if err := loadDownloadMetadata(state); err != nil {
			return err
		}
		if state.Size < 0 {
			return continueStreamDownload(state, stateDir)
		}
		if err := os.MkdirAll(filepath.Dir(state.Output), 0o755); err != nil {
			return fmt.Errorf("创建输出目录失败：%w", err)
		}
		file, err := os.OpenFile(state.Output, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
		if err != nil {
			return fmt.Errorf("创建输出文件失败：%w", err)
		}
		file.Close()
	}
	if state.Size < 0 {
		return fmt.Errorf("下载大小无效")
	}
	if err := os.MkdirAll(filepath.Dir(state.Output), 0o755); err != nil {
		return fmt.Errorf("创建输出目录失败：%w", err)
	}
	file, err := os.OpenFile(state.Output, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("打开输出文件失败：%w", err)
	}
	defer file.Close()
	if info, statErr := file.Stat(); statErr == nil && info.Size() < state.Offset {
		return fmt.Errorf("输出文件长度小于已记录进度")
	}
	if _, err := file.Seek(state.Offset, io.SeekStart); err != nil {
		return fmt.Errorf("定位下载位置失败：%w", err)
	}
	for state.Offset < state.Size {
		if err := downloadRange(state, file, stateDir); err != nil {
			return err
		}
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("保存下载文件失败：%w", err)
	}
	actualHash, err := hashFile(state.Output)
	if err != nil {
		return fmt.Errorf("校验下载文件失败：%w", err)
	}
	if state.SHA256 != "" && !strings.EqualFold(actualHash, state.SHA256) {
		return fmt.Errorf("SHA-256 校验失败：期望 %s，实际 %s", state.SHA256, actualHash)
	}
	state.Complete = true
	state.Updated = time.Now().UTC().Format(time.RFC3339)
	if err := writeTransferState(stateDir, state); err != nil {
		return err
	}
	fmt.Printf("下载完成：%s（SHA-256 %s）\n", state.Output, actualHash)
	return nil
}

func loadDownloadMetadata(state *transferState) error {
	req, err := newTransferRequest(http.MethodHead, state.URL, state.Token, nil)
	if err != nil {
		return err
	}
	resp, err := transferHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("读取下载信息失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		state.Size = -1
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return transferHTTPError("读取下载信息", resp)
	}
	size, err := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
	if err != nil || size < 0 {
		state.Size = -1
		return nil
	}
	state.Size = size
	state.ETag = strings.TrimSpace(resp.Header.Get("ETag"))
	if state.ETag != "" {
		state.SHA256 = etagSHA256(state.ETag)
	}
	if state.SHA256 == "" {
		for _, key := range []string{"X-Content-SHA256", "Content-SHA256", "Digest"} {
			if candidate := resp.Header.Get(key); candidate != "" {
				state.SHA256 = etagSHA256(candidate)
				if state.SHA256 != "" {
					break
				}
			}
		}
	}
	state.Updated = time.Now().UTC().Format(time.RFC3339)
	return nil
}

func continueStreamDownload(state *transferState, stateDir string) error {
	req, err := newTransferRequest(http.MethodGet, state.URL, state.Token, nil)
	if err != nil {
		return err
	}
	resp, err := transferHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("下载失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return transferHTTPError("下载文件", resp)
	}

	if err := os.MkdirAll(filepath.Dir(state.Output), 0o755); err != nil {
		return fmt.Errorf("创建输出目录失败：%w", err)
	}
	file, err := os.OpenFile(state.Output, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("创建输出文件失败：%w", err)
	}
	defer file.Close()

	state.Offset = 0
	state.Size = resp.ContentLength
	state.ETag = strings.TrimSpace(resp.Header.Get("ETag"))
	if checksum := etagSHA256(state.ETag); checksum != "" {
		state.SHA256 = checksum
	}
	if state.SHA256 == "" {
		for _, key := range []string{"X-Content-SHA256", "Content-SHA256", "Digest"} {
			if candidate := resp.Header.Get(key); candidate != "" {
				state.SHA256 = etagSHA256(candidate)
				if state.SHA256 != "" {
					break
				}
			}
		}
	}
	if err := writeTransferState(stateDir, state); err != nil {
		return err
	}

	buf := make([]byte, 1024*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			written, writeErr := file.Write(buf[:n])
			if writeErr != nil || written != n {
				return fmt.Errorf("写入下载文件失败")
			}
			state.Offset += int64(n)
			state.Updated = time.Now().UTC().Format(time.RFC3339)
			if err := writeTransferState(stateDir, state); err != nil {
				return err
			}
			if state.Size < 0 {
				fmt.Printf("下载 %s：%d 字节\n", state.ID, state.Offset)
			} else {
				fmt.Printf("下载 %s：%d/%d 字节\n", state.ID, state.Offset, state.Size)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("读取下载内容失败：%w", readErr)
		}
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("保存下载文件失败：%w", err)
	}
	if state.Size >= 0 && state.Offset != state.Size {
		return fmt.Errorf("下载长度不匹配：已收到 %d/%d 字节", state.Offset, state.Size)
	}
	state.Size = state.Offset
	actualHash, err := hashFile(state.Output)
	if err != nil {
		return fmt.Errorf("校验下载文件失败：%w", err)
	}
	if state.SHA256 != "" && !strings.EqualFold(actualHash, state.SHA256) {
		return fmt.Errorf("SHA-256 校验失败：期望 %s，实际 %s", state.SHA256, actualHash)
	}
	state.Complete = true
	state.Updated = time.Now().UTC().Format(time.RFC3339)
	if err := writeTransferState(stateDir, state); err != nil {
		return err
	}
	fmt.Printf("下载完成：%s（SHA-256 %s）\n", state.Output, actualHash)
	return nil
}

func downloadRange(state *transferState, file *os.File, stateDir string) error {
	req, err := newTransferRequest(http.MethodGet, state.URL, state.Token, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Range", "bytes="+strconv.FormatInt(state.Offset, 10)+"-")
	if state.ETag != "" {
		req.Header.Set("If-Range", state.ETag)
	}
	resp, err := transferHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("下载失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusOK {
		return transferHTTPError("下载文件", resp)
	}
	if state.Offset > 0 && resp.StatusCode == http.StatusOK {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if err := file.Truncate(0); err != nil {
			return err
		}
		state.Offset = 0
	}
	buf := make([]byte, 1024*1024)
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			written, writeErr := file.Write(buf[:n])
			if writeErr != nil || written != n {
				return fmt.Errorf("写入下载文件失败")
			}
			state.Offset += int64(n)
			state.Updated = time.Now().UTC().Format(time.RFC3339)
			if err := writeTransferState(stateDir, state); err != nil {
				return err
			}
			fmt.Printf("下载 %s：%d/%d 字节\n", state.ID, state.Offset, state.Size)
			if state.Offset > state.Size {
				return fmt.Errorf("下载数据超过声明长度")
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("读取下载内容失败：%w", readErr)
		}
	}
	if state.Offset < state.Size {
		return fmt.Errorf("下载提前结束：已收到 %d/%d 字节", state.Offset, state.Size)
	}
	return nil
}

func newTransferRequest(method, rawURL, token string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		return nil, fmt.Errorf("构造传输请求失败：%w", err)
	}
	if token != "" {
		req.Header.Set("X-Lanparcel-Token", token)
	}
	return req, nil
}

func transferHTTPError(action string, resp *http.Response) error {
	message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	text := strings.TrimSpace(string(message))
	if text == "" {
		text = resp.Status
	}
	return fmt.Errorf("%s失败：HTTP %s：%s", action, resp.Status, text)
}

func writeTransferState(dir string, state *transferState) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建状态目录失败：%w", err)
	}
	state.Updated = time.Now().UTC().Format(time.RFC3339)
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("编码传输状态失败：%w", err)
	}
	temp, err := os.CreateTemp(dir, ".transfer-*")
	if err != nil {
		return fmt.Errorf("创建状态临时文件失败：%w", err)
	}
	tempName := temp.Name()
	defer os.Remove(tempName)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return fmt.Errorf("写入传输状态失败：%w", err)
	}
	if err := temp.Close(); err != nil {
		return err
	}
	target := filepath.Join(dir, state.ID+".json")
	if err := os.Rename(tempName, target); err != nil {
		return fmt.Errorf("保存传输状态失败：%w", err)
	}
	return nil
}

func readTransferState(dir, id string) (transferState, error) {
	if id == "" || strings.ContainsAny(id, `/\\`) {
		return transferState{}, fmt.Errorf("传输编号无效")
	}
	data, err := os.ReadFile(filepath.Join(dir, id+".json"))
	if err != nil {
		return transferState{}, fmt.Errorf("读取传输状态失败：%w", err)
	}
	var state transferState
	if err := json.Unmarshal(data, &state); err != nil {
		return transferState{}, fmt.Errorf("解析传输状态失败：%w", err)
	}
	if state.ID != id {
		return transferState{}, fmt.Errorf("传输状态编号不匹配")
	}
	return state, nil
}

func hashFile(name string) (string, error) {
	file, err := os.Open(name)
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

func cleanTransferDir(value string) (string, error) {
	value = path.Clean(strings.ReplaceAll(value, "\\", "/"))
	if value == "." {
		return "", nil
	}
	if strings.HasPrefix(value, "/") || value == ".." || strings.HasPrefix(value, "../") {
		return "", fmt.Errorf("目标目录必须是分享目录下的相对路径")
	}
	return value, nil
}

func newTransferID() string {
	buf := make([]byte, 12)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func transferRetrySleep(attempt int) { time.Sleep(time.Duration(1<<attempt) * 200 * time.Millisecond) }

func etagSHA256(value string) string {
	lower := strings.ToLower(strings.TrimSpace(value))
	if strings.HasPrefix(lower, "w/") {
		lower = strings.TrimSpace(strings.TrimPrefix(lower, "w/"))
	}
	lower = strings.Trim(lower, `"`)
	if strings.HasPrefix(lower, "sha-256=") {
		encoded := strings.Trim(lower[len("sha-256="):], `"`)
		if decoded, err := base64.StdEncoding.DecodeString(encoded); err == nil && len(decoded) == sha256.Size {
			return hex.EncodeToString(decoded)
		}
	}
	for _, prefix := range []string{"sha256:", "sha256-", "sha-256:"} {
		if strings.HasPrefix(lower, prefix) {
			lower = lower[len(prefix):]
		}
	}
	if len(lower) == sha256.Size*2 {
		if _, err := hex.DecodeString(lower); err == nil {
			return lower
		}
	}
	return ""
}
