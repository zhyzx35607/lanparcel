package server

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/zhyzx35607/lanparcel/webui"
)

func TestShareAddressesRequireAuthenticationAndDisableLoopback(t *testing.T) {
	handler, err := NewWithListenAddress(t.TempDir(), "owner-secret", webui.FS(), "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	app := handler.(*server)
	share, err := app.shares.CreateText("手机分享测试", "text", "用于测试局域网地址", nil)
	if err != nil {
		t.Fatal(err)
	}

	unauthorized := call(handler, http.MethodGet, "/api/share-addresses", nil, "", false)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("未认证请求应被拒绝：HTTP %d，%s", unauthorized.Code, unauthorized.Body.String())
	}

	request := httptest.NewRequest(http.MethodGet, "http://lanparcel.test:8123/api/share-addresses?shareId="+share.ID, nil)
	request.Header.Set("X-Lanparcel-Token", "owner-secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("读取局域网地址失败：HTTP %d，%s", response.Code, response.Body.String())
	}

	var result shareAddressesResponse
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("局域网地址响应无效：%v", err)
	}
	if result.ListenAddress != "127.0.0.1" || result.MobileAvailable || len(result.Addresses) != 0 {
		t.Fatalf("回环监听不应提供手机地址：%+v", result)
	}
}

func TestLocalAddressURLUsesRequestSchemePortAndShareID(t *testing.T) {
	app := &server{}
	request := httptest.NewRequest(http.MethodGet, "http://lanparcel.test:8123/api/share-addresses", nil)
	request.Header.Set("X-Forwarded-Proto", "https")
	got := app.localAddressURL(request, net.ParseIP("192.168.1.23").To4(), "share123")
	parsed, err := url.Parse(got)
	if err != nil {
		t.Fatalf("生成的局域网 URL 无效：%q：%v", got, err)
	}
	if parsed.Scheme != "https" || parsed.Host != "192.168.1.23:8123" || parsed.Path != "/s/share123" || parsed.RawQuery != "" {
		t.Fatalf("局域网 URL 未保留协议、端口或分享路径：%q", got)
	}
}

func TestConfiguredListenIPv4(t *testing.T) {
	tests := []struct {
		address  string
		wantIP   string
		wildcard bool
	}{
		{address: "", wildcard: true},
		{address: "0.0.0.0", wildcard: true},
		{address: "::", wildcard: true},
		{address: "192.168.1.23", wantIP: "192.168.1.23"},
		{address: "127.0.0.1", wantIP: "127.0.0.1"},
		{address: "localhost"},
	}
	for _, test := range tests {
		t.Run(test.address, func(t *testing.T) {
			ip, wildcard := configuredListenIPv4(test.address)
			if wildcard != test.wildcard {
				t.Fatalf("wildcard = %t，期望 %t", wildcard, test.wildcard)
			}
			gotIP := ""
			if ip != nil {
				gotIP = ip.String()
			}
			if gotIP != test.wantIP {
				t.Fatalf("IP = %q，期望 %q", gotIP, test.wantIP)
			}
		})
	}
}
