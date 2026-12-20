package server

import (
	"encoding/json"
	"image/png"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/makiuchi-d/gozxing"
	qrreader "github.com/makiuchi-d/gozxing/qrcode"
	"github.com/zhyzx35607/lanparcel/webui"
)

func TestReceiveAddressAndQRRequireAuthentication(t *testing.T) {
	const receiveURL = "http://192.168.1.20:41321/?token=owner-secret"
	handler, err := NewWithConfig(t.TempDir(), "owner-secret", webui.FS(), Config{ReceiveURL: receiveURL})
	if err != nil {
		t.Fatalf("创建服务失败：%v", err)
	}

	for _, path := range []string{"/api/receive-address", "/api/receive-address/qr.png"} {
		response := call(handler, http.MethodGet, path, nil, "", false)
		if response.Code != http.StatusUnauthorized {
			t.Errorf("未认证请求 %s 返回 HTTP %d，预期 %d", path, response.Code, http.StatusUnauthorized)
		}
	}

	response := call(handler, http.MethodGet, "/api/receive-address", nil, "", true)
	if response.Code != http.StatusOK {
		t.Fatalf("获取接收地址失败：HTTP %d，%s", response.Code, response.Body.String())
	}
	var address struct {
		URL   string `json:"url"`
		QRURL string `json:"qrURL"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &address); err != nil {
		t.Fatalf("解析接收地址响应失败：%v", err)
	}
	if address.URL != receiveURL {
		t.Fatalf("接收地址错误：得到 %q，预期 %q", address.URL, receiveURL)
	}
	qrURL, err := url.Parse(address.QRURL)
	if err != nil {
		t.Fatalf("二维码地址无效：%v", err)
	}
	if qrURL.Scheme != "http" || qrURL.Host != "192.168.1.20:41321" || qrURL.Path != "/api/receive-address/qr.png" || qrURL.Query().Get("token") != "owner-secret" {
		t.Fatalf("二维码地址没有可用的 LAN 地址和访问口令：%s", address.QRURL)
	}

	qrResponse := call(handler, http.MethodGet, qrURL.RequestURI(), nil, "", false)
	if qrResponse.Code != http.StatusOK || !strings.HasPrefix(qrResponse.Header().Get("Content-Type"), "image/png") {
		t.Fatalf("获取二维码失败：HTTP %d，Content-Type %q", qrResponse.Code, qrResponse.Header().Get("Content-Type"))
	}
	image, err := png.Decode(qrResponse.Body)
	if err != nil {
		t.Fatalf("二维码不是有效 PNG：%v", err)
	}
	width, height := image.Bounds().Dx(), image.Bounds().Dy()
	pixels := make([]int, width*height)
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			r, g, b, _ := image.At(x+image.Bounds().Min.X, y+image.Bounds().Min.Y).RGBA()
			pixels[y*width+x] = int((r>>8)<<16 | (g>>8)<<8 | b>>8)
		}
	}
	bitmap, err := gozxing.NewBinaryBitmap(gozxing.NewHybridBinarizer(gozxing.NewRGBLuminanceSource(width, height, pixels)))
	if err != nil {
		t.Fatalf("读取二维码图像失败：%v", err)
	}
	decoded, err := qrreader.NewQRCodeReader().Decode(bitmap, nil)
	if err != nil {
		t.Fatalf("二维码无法解码：%v", err)
	}
	if decoded.GetText() != receiveURL {
		t.Fatalf("二维码内容错误：得到 %q，预期 %q", decoded.GetText(), receiveURL)
	}

	root := call(handler, http.MethodGet, "/?token=owner-secret", nil, "", false)
	if root.Code != http.StatusOK {
		t.Fatalf("通过接收地址打开根页面失败：HTTP %d", root.Code)
	}
}

func TestFaviconDoesNotRequireAuthentication(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		response := call(handler, method, "/favicon.ico", nil, "", false)
		if response.Code != http.StatusNoContent || response.Body.Len() != 0 {
			t.Errorf("未认证 favicon 请求应返回空响应：%s 得到 HTTP %d 和 %q", method, response.Code, response.Body.Bytes())
		}
	}

	response := call(handler, http.MethodPost, "/favicon.ico", nil, "", false)
	if response.Code != http.StatusMethodNotAllowed {
		t.Errorf("favicon 不应接受 POST：得到 HTTP %d", response.Code)
	}
}
