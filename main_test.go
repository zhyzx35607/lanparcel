package main

import (
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
)

func TestCLIHelpExplainsFileAndTextTransfer(t *testing.T) {
	output, err := captureCLIOutput(t, "--help")
	if err != nil {
		t.Fatalf("显示帮助失败：%v", err)
	}
	for _, phrase := range []string{"上传文件/文件夹", "发送文字", "接收方打开链接或扫码", "限时上传请求"} {
		if !strings.Contains(output, phrase) {
			t.Errorf("帮助缺少 %q：\n%s", phrase, output)
		}
	}
}

func TestRequestCLIHelpExplainsVisitorUploadFlow(t *testing.T) {
	output, err := captureCLIOutput(t, "request", "--help")
	if err != nil {
		t.Fatalf("显示 request 帮助失败：%v", err)
	}
	for _, phrase := range []string{"访客链接", "指定目录上传文件", "request create", "request show", "LANPARCEL_URL", "LANPARCEL_TOKEN"} {
		if !strings.Contains(output, phrase) {
			t.Errorf("request 帮助缺少 %q：\n%s", phrase, output)
		}
	}
}

func TestRequestSubcommandHelp(t *testing.T) {
	for _, args := range [][]string{
		{"request", "list", "--help"},
		{"request", "show", "--help"},
		{"request", "close", "--help"},
		{"request", "create", "--help"},
	} {
		output, err := captureCLIOutput(t, args...)
		if err != nil {
			t.Errorf("%v 显示帮助失败：%v", args, err)
			continue
		}
		if !strings.Contains(output, "用法：lanparcel request") {
			t.Errorf("%v 没有显示中文命令用法：\n%s", args, output)
		}
	}
}

func captureCLIOutput(t *testing.T, args ...string) (string, error) {
	t.Helper()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatalf("创建帮助输出管道失败：%v", err)
	}
	previousStdout, previousStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = writer, writer
	runErr := run(args)
	os.Stdout, os.Stderr = previousStdout, previousStderr
	if err := writer.Close(); err != nil {
		t.Fatalf("关闭帮助输出管道失败：%v", err)
	}
	output, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("读取帮助输出失败：%v", err)
	}
	if err := reader.Close(); err != nil {
		t.Fatalf("关闭帮助输出读取端失败：%v", err)
	}
	return string(output), runErr
}

func TestSetVisitorURLUsesConfiguredHost(t *testing.T) {
	t.Setenv("LANPARCEL_URL", "https://files.example.test:9443/?token=secret")
	t.Setenv("LANPARCEL_TOKEN", "")
	request := uploadRequest{ID: "abc123"}

	setVisitorURL(&request)

	parsed, err := url.Parse(request.VisitorURL)
	if err != nil {
		t.Fatalf("解析访客链接失败：%v", err)
	}
	if parsed.Scheme != "https" || parsed.Host != "files.example.test:9443" || parsed.Path != "/request/abc123" {
		t.Fatalf("访客链接没有沿用配置的服务地址：%s", request.VisitorURL)
	}
}

func TestSetVisitorURLReplacesLoopbackWithLANAddress(t *testing.T) {
	lanIP, err := selectLANIP("", "")
	if err != nil {
		t.Skipf("当前环境没有可用局域网 IPv4 地址：%v", err)
	}
	t.Setenv("LANPARCEL_URL", "http://127.0.0.1:8080?token=secret")
	t.Setenv("LANPARCEL_TOKEN", "")
	request := uploadRequest{ID: "abc123"}

	setVisitorURL(&request)

	parsed, err := url.Parse(request.VisitorURL)
	if err != nil {
		t.Fatalf("解析访客链接失败：%v", err)
	}
	wantHost := net.JoinHostPort(lanIP.String(), "8080")
	if parsed.Host != wantHost || parsed.Path != "/request/abc123" {
		t.Fatalf("访客链接应使用局域网地址 %s，实际为 %s", wantHost, request.VisitorURL)
	}
}
