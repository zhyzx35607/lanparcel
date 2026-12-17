package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/skip2/go-qrcode"
	"github.com/zhyzx35607/lanparcel/internal/server"
	"github.com/zhyzx35607/lanparcel/webui"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "错误：", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printUsage()
		return nil
	}
	switch args[0] {
	case "serve":
		return serve(args[1:])
	case "request":
		return requestCommand(args[1:])
	case "transfer":
		return transferCommand(args[1:])
	default:
		return fmt.Errorf("未知命令 %q；运行 lanparcel --help 查看用法", args[0])
	}
}

func printUsage() {
	fmt.Print(`lanparcel：通过局域网在电脑与手机之间传输文件与文字

快速开始：
  1. 运行 lanparcel serve --dir ./share
  2. 在同一局域网内扫描终端显示的二维码，或在浏览器打开局域网地址。
  3. 在工作台上传文件/文件夹或发送文字，再把生成的短链接或二维码交给接收方。
  4. 接收方打开链接或扫码后即可查看、下载文件，或阅读并复制文字。

文件夹上传会保留目录结构；空目录不会上传。也可创建限时上传请求，让对方
通过独立访客链接向指定目录发送文件，而无需浏览分享目录。

用法：
  lanparcel serve --dir ./share [选项]
  lanparcel request <create|list|show|close> [选项]
  lanparcel transfer <upload|download|resume> [选项]

命令：
  serve                 启动文件与文字传输工作台，终端显示局域网地址和二维码
  request               创建访客上传链接，并查看、下载或关闭收到的文件请求
  transfer              上传、下载并恢复中断的文件传输

运行 "lanparcel serve --help"、"lanparcel request --help" 或 "lanparcel transfer --help" 查看选项。
`)
}

type uploadRequest struct {
	ID         string `json:"id"`
	ExpiresAt  string `json:"expiresAt"`
	VisitorURL string `json:"visitorURL"`
	Dir        string `json:"dir"`
	Closed     bool   `json:"closed"`
	Files      []struct {
		Name       string `json:"name"`
		Size       int64  `json:"size"`
		UploadedAt string `json:"uploadedAt"`
	} `json:"files"`
}

func requestCommand(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(`用法：lanparcel request <create|list|show|close> [选项]

创建者可将访客链接发送给对方，对方打开链接后可以向指定目录上传文件。
收到的文件可用 show 查看下载链接，也可在工作台中打开或下载。

命令：
  create              创建限时上传请求（--expires 24h --dir PATH）并显示访客链接
  list                查看尚未过期的上传请求
  show ID             查看请求详情和文件下载链接
  close ID            关闭上传请求

连接运行中的服务时，默认使用 http://127.0.0.1:8080。可用 LANPARCEL_URL 指定地址，
并通过 LANPARCEL_TOKEN 设置服务启动时显示的访问口令；也可将完整访问地址
（包含 ?token=...）直接设为 LANPARCEL_URL。

示例：
  lanparcel request create --expires 24h --dir 收件箱
  lanparcel request list
  lanparcel request show <请求编号>
  lanparcel request close <请求编号>
`)
		return nil
	}
	switch args[0] {
	case "create":
		return createUploadRequest(args[1:])
	case "list":
		if isHelpRequest(args[1:]) {
			fmt.Print("用法：lanparcel request list\n查看尚未过期的上传请求及其状态。\n")
			return nil
		}
		return listUploadRequests(args[1:])
	case "show":
		if isHelpRequest(args[1:]) {
			fmt.Print("用法：lanparcel request show <请求编号>\n查看请求状态、访客链接和已收到文件的下载链接。\n")
			return nil
		}
		return showUploadRequest(args[1:])
	case "close":
		if isHelpRequest(args[1:]) {
			fmt.Print("用法：lanparcel request close <请求编号>\n关闭请求后，访客链接将不再接受上传。\n")
			return nil
		}
		return closeUploadRequest(args[1:])
	default:
		return fmt.Errorf("未知 request 子命令 %q；运行 lanparcel request --help 查看用法", args[0])
	}
}

func isHelpRequest(args []string) bool {
	return len(args) == 1 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help")
}

func createUploadRequest(args []string) error {
	flags := flag.NewFlagSet("request create", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	expires := flags.String("expires", "24h", "有效期，例如 30m、24h")
	dir := flags.String("dir", "", "接收目录，相对于 serve 的 --dir；默认使用根目录")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), "用法：lanparcel request create [--expires 24h] [--dir PATH]")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("多余参数：%s", strings.Join(flags.Args(), " "))
	}
	duration, err := time.ParseDuration(*expires)
	if err != nil || duration <= 0 {
		return fmt.Errorf("有效期格式无效，请使用正时长，例如 30m 或 24h")
	}
	cleanDir := path.Clean(strings.ReplaceAll(*dir, "\\", "/"))
	if cleanDir == "." {
		cleanDir = ""
	}
	if strings.HasPrefix(cleanDir, "/") || cleanDir == ".." || strings.HasPrefix(cleanDir, "../") {
		return fmt.Errorf("接收目录必须是分享目录下的相对路径")
	}
	var result uploadRequest
	body, _ := json.Marshal(map[string]string{"expiresIn": *expires, "dir": cleanDir})
	if err := requestAPI(http.MethodPost, "/api/requests", bytes.NewReader(body), &result); err != nil {
		return err
	}
	setVisitorURL(&result)
	fmt.Printf("已创建上传请求：%s\n有效期至：%s\n接收目录：%s\n访客链接：%s\n", result.ID, result.ExpiresAt, displayDir(result.Dir), result.VisitorURL)
	return nil
}

func listUploadRequests(args []string) error {
	if len(args) != 0 {
		return fmt.Errorf("list 不接受参数")
	}
	var raw json.RawMessage
	if err := requestAPI(http.MethodGet, "/api/requests", nil, &raw); err != nil {
		return err
	}
	var requests []uploadRequest
	if len(raw) > 0 && raw[0] == '[' {
		if err := json.Unmarshal(raw, &requests); err != nil {
			return fmt.Errorf("解析请求列表失败：%w", err)
		}
	} else {
		var wrapped struct {
			Requests []uploadRequest `json:"requests"`
		}
		if err := json.Unmarshal(raw, &wrapped); err != nil {
			return fmt.Errorf("解析请求列表失败：%w", err)
		}
		requests = wrapped.Requests
	}
	if len(requests) == 0 {
		fmt.Println("当前没有有效的上传请求。")
		return nil
	}
	for _, item := range requests {
		fmt.Printf("%s  %s  目录：%s  文件：%d  %s\n", item.ID, requestStatus(item.Closed), displayDir(item.Dir), len(item.Files), item.ExpiresAt)
	}
	return nil
}

func showUploadRequest(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("用法：lanparcel request show ID")
	}
	var item uploadRequest
	if err := requestAPI(http.MethodGet, "/api/requests/"+url.PathEscape(args[0]), nil, &item); err != nil {
		return err
	}
	setVisitorURL(&item)
	fmt.Printf("请求编号：%s\n状态：%s\n有效期至：%s\n接收目录：%s\n访客链接：%s\n", item.ID, requestStatus(item.Closed), item.ExpiresAt, displayDir(item.Dir), item.VisitorURL)
	if len(item.Files) == 0 {
		fmt.Println("尚未收到文件。")
		return nil
	}
	base, token, err := requestService()
	if err != nil {
		return err
	}
	fmt.Println("收到的文件：")
	for _, file := range item.Files {
		download, _ := url.Parse(strings.TrimRight(base, "/") + "/api/request-file/" + url.PathEscape(item.ID))
		query := download.Query()
		query.Set("name", file.Name)
		query.Set("token", token)
		download.RawQuery = query.Encode()
		fmt.Printf("  %s  %s  %s\n    下载：%s\n", file.Name, humanSize(file.Size), file.UploadedAt, download.String())
	}
	return nil
}

func closeUploadRequest(args []string) error {
	if len(args) != 1 {
		return fmt.Errorf("用法：lanparcel request close ID")
	}
	var item uploadRequest
	if err := requestAPI(http.MethodDelete, "/api/requests/"+url.PathEscape(args[0]), nil, &item); err != nil {
		return err
	}
	fmt.Printf("已关闭上传请求：%s\n", item.ID)
	return nil
}

func requestStatus(closed bool) string {
	if closed {
		return "已关闭"
	}
	return "开放"
}
func displayDir(dir string) string {
	if dir == "" {
		return "."
	}
	return dir
}
func humanSize(size int64) string {
	if size < 1024 {
		return fmt.Sprintf("%d B", size)
	}
	value := float64(size)
	units := []string{"KB", "MB", "GB", "TB"}
	index := -1
	for value >= 1024 && index < len(units)-1 {
		value /= 1024
		index++
	}
	return fmt.Sprintf("%.1f %s", value, units[index])
}

func requestService() (string, string, error) {
	serviceURL := os.Getenv("LANPARCEL_URL")
	if serviceURL == "" {
		serviceURL = "http://127.0.0.1:8080"
	}
	u, err := url.Parse(serviceURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", "", fmt.Errorf("LANPARCEL_URL 必须是有效的 http/https 服务地址")
	}
	token := os.Getenv("LANPARCEL_TOKEN")
	if token == "" {
		token = u.Query().Get("token")
	}
	if token == "" {
		return "", "", fmt.Errorf("缺少访问口令；请设置 LANPARCEL_TOKEN，或在 LANPARCEL_URL 中包含 ?token=...")
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	return strings.TrimRight(u.String(), "/"), token, nil
}

func setVisitorURL(item *uploadRequest) {
	if item.ID == "" {
		return
	}
	base, _, err := requestService()
	if err != nil {
		return
	}
	u, err := url.Parse(base)
	if err != nil {
		return
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() || strings.EqualFold(host, "localhost") {
		if ip, err := selectLANIP("", ""); err == nil {
			if port := u.Port(); port != "" {
				u.Host = net.JoinHostPort(ip.String(), port)
			} else {
				u.Host = ip.String()
			}
		}
	}
	u.Path = "/request/" + item.ID
	u.RawQuery = ""
	u.Fragment = ""
	item.VisitorURL = u.String()
}

func requestAPI(method, endpoint string, body io.Reader, output any) error {
	base, token, err := requestService()
	if err != nil {
		return err
	}
	req, err := http.NewRequest(method, base+endpoint, body)
	if err != nil {
		return fmt.Errorf("构造管理请求失败：%w", err)
	}
	req.Header.Set("X-Lanparcel-Token", token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("连接 Lanparcel 服务失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("服务返回 HTTP %s：%s", resp.Status, strings.TrimSpace(string(message)))
	}
	if output != nil {
		if err := json.NewDecoder(resp.Body).Decode(output); err != nil {
			return fmt.Errorf("解析服务响应失败：%w", err)
		}
	}
	return nil
}

func serve(args []string) error {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	dir := flags.String("dir", "./share", "要共享的目录（不存在时自动创建）")
	port := flags.Int("port", 8080, "监听端口；设为 0 可自动选择空闲端口")
	lanIP := flags.String("lan-ip", "", "指定扫码访问使用的局域网 IPv4 地址")
	iface := flags.String("interface", "", "从指定网卡选择局域网 IPv4 地址")
	flags.Usage = func() {
		fmt.Fprintln(flags.Output(), `用法：lanparcel serve --dir ./share [选项]

启动后在同一局域网内打开终端显示的地址，即可在网页上传文件或文件夹、发送文字。
上传文件后可创建短链接或二维码交给接收方；接收方打开后可下载文件或查看文字。

选项：`)
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("多余参数：%s", strings.Join(flags.Args(), " "))
	}
	if *port < 0 || *port > 65535 {
		return fmt.Errorf("端口必须在 0 到 65535 之间")
	}
	if *lanIP != "" && *iface != "" {
		return fmt.Errorf("--lan-ip 与 --interface 不能同时指定")
	}

	absDir, err := filepath.Abs(*dir)
	if err != nil {
		return fmt.Errorf("解析分享目录失败：%w", err)
	}
	if err := os.MkdirAll(absDir, 0o755); err != nil {
		return fmt.Errorf("创建分享目录失败：%w", err)
	}
	info, err := os.Stat(absDir)
	if err != nil {
		return fmt.Errorf("读取分享目录失败：%w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("分享路径不是目录：%s", absDir)
	}

	advertiseIP, err := selectLANIP(*lanIP, *iface)
	if err != nil {
		return err
	}
	token, err := newToken()
	if err != nil {
		return fmt.Errorf("生成访问口令失败：%w", err)
	}
	listener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(*port)))
	if err != nil {
		return fmt.Errorf("监听端口失败：%w", err)
	}
	defer listener.Close()
	actualPort := listener.Addr().(*net.TCPAddr).Port
	query := url.Values{"token": []string{token}}
	loopbackURL := (&url.URL{Scheme: "http", Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(actualPort)), Path: "/", RawQuery: query.Encode()}).String()
	lanURL := (&url.URL{Scheme: "http", Host: net.JoinHostPort(advertiseIP.String(), strconv.Itoa(actualPort)), Path: "/", RawQuery: query.Encode()}).String()
	handler, err := server.NewWithConfig(absDir, token, webui.FS(), server.Config{ReceiveURL: lanURL})
	if err != nil {
		return fmt.Errorf("初始化服务失败：%w", err)
	}

	fmt.Printf("分享目录：%s\n", absDir)
	fmt.Printf("访问口令：%s\n", token)
	fmt.Printf("访问地址：%s\n", loopbackURL)
	fmt.Printf("局域网地址：%s\n", lanURL)
	fmt.Println("请在同一局域网内用手机扫描下方二维码，或打开局域网地址：")
	if err := printQR(lanURL); err != nil {
		return fmt.Errorf("生成二维码失败：%w", err)
	}
	fmt.Println("按 Ctrl+C 停止服务。")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- srv.Serve(listener)
	}()
	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			return fmt.Errorf("停止服务失败：%w", err)
		}
		return nil
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("服务异常退出：%w", err)
	}
}

func newToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func selectLANIP(explicit, interfaceName string) (net.IP, error) {
	if explicit != "" {
		ip := net.ParseIP(explicit)
		if ip == nil || ip.To4() == nil || ip.IsLoopback() || ip.IsUnspecified() {
			return nil, fmt.Errorf("--lan-ip 必须是非回环的 IPv4 地址")
		}
		return ip.To4(), nil
	}

	var interfaces []net.Interface
	if interfaceName != "" {
		iface, err := net.InterfaceByName(interfaceName)
		if err != nil {
			return nil, fmt.Errorf("找不到网卡 %q：%w", interfaceName, err)
		}
		interfaces = []net.Interface{*iface}
	} else {
		all, err := net.Interfaces()
		if err != nil {
			return nil, fmt.Errorf("读取网络网卡失败：%w", err)
		}
		interfaces = all
	}

	var fallback net.IP
	for _, iface := range interfaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			var ip net.IP
			switch value := addr.(type) {
			case *net.IPNet:
				ip = value.IP
			case *net.IPAddr:
				ip = value.IP
			}
			if ip == nil {
				continue
			}
			ip = ip.To4()
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			if fallback == nil {
				fallback = ip
			}
			if ip.IsPrivate() {
				return ip, nil
			}
		}
	}
	if fallback != nil {
		return fallback, nil
	}
	if interfaceName != "" {
		return nil, fmt.Errorf("网卡 %q 没有可用的 IPv4 地址", interfaceName)
	}
	return nil, fmt.Errorf("未找到局域网 IPv4 地址；请通过 --lan-ip 指定")
}

func printQR(content string) error {
	code, err := qrcode.New(content, qrcode.Medium)
	if err != nil {
		return err
	}
	bitmap := code.Bitmap()
	// 以两行点阵合并成一行终端字符，让二维码在普通终端中保持方正。
	fmt.Println()
	for y := -1; y <= len(bitmap); y += 2 {
		for x := -1; x <= len(bitmap); x++ {
			top := y >= 0 && y < len(bitmap) && x >= 0 && x < len(bitmap) && bitmap[y][x]
			bottomY := y + 1
			bottom := bottomY >= 0 && bottomY < len(bitmap) && x >= 0 && x < len(bitmap) && bitmap[bottomY][x]
			switch {
			case top && bottom:
				fmt.Print("█")
			case top:
				fmt.Print("▀")
			case bottom:
				fmt.Print("▄")
			default:
				fmt.Print(" ")
			}
		}
		fmt.Println()
	}
	return nil
}
