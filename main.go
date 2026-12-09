package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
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
	if args[0] != "serve" {
		return fmt.Errorf("未知命令 %q；运行 lanparcel --help 查看用法", args[0])
	}
	return serve(args[1:])
}

func printUsage() {
	fmt.Print(`lanparcel：通过局域网在电脑与手机之间传输文件

用法：
  lanparcel serve --dir ./share [选项]

命令：
  serve                 启动文件传输工作台

运行 "lanparcel serve --help" 查看启动选项。
`)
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
	handler, err := server.New(absDir, token, webui.FS())
	if err != nil {
		return fmt.Errorf("初始化服务失败：%w", err)
	}

	listener, err := net.Listen("tcp", net.JoinHostPort("", strconv.Itoa(*port)))
	if err != nil {
		return fmt.Errorf("监听端口失败：%w", err)
	}
	actualPort := listener.Addr().(*net.TCPAddr).Port
	loopbackURL := fmt.Sprintf("http://127.0.0.1:%d?token=%s", actualPort, token)
	lanURL := fmt.Sprintf("http://%s?token=%s", net.JoinHostPort(advertiseIP.String(), strconv.Itoa(actualPort)), token)

	fmt.Printf("分享目录：%s\n", absDir)
	fmt.Printf("访问口令：%s\n", token)
	fmt.Printf("访问地址：%s\n", loopbackURL)
	fmt.Printf("局域网地址：%s\n", lanURL)
	fmt.Println("请在同一局域网内用手机扫描下方二维码，或打开局域网地址：")
	if err := printQR(lanURL); err != nil {
		_ = listener.Close()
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
