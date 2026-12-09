package main

import (
	"net"
	"net/url"
	"testing"
)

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
