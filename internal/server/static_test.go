package server

import (
	"net/http"
	"testing"

	"github.com/zhyzx35607/lanparcel/webui"
)

func TestFaviconProbeDoesNotReturnNotFound(t *testing.T) {
	handler, err := New(t.TempDir(), "owner-secret", webui.FS())
	if err != nil {
		t.Fatal(err)
	}

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		response := call(handler, method, "/favicon.ico", nil, "", false)
		if response.Code != http.StatusNoContent {
			t.Errorf("未认证的 %s favicon 探测应返回 204，实际 HTTP %d", method, response.Code)
		}
	}

	response := call(handler, http.MethodPost, "/favicon.ico", nil, "", false)
	if response.Code != http.StatusMethodNotAllowed {
		t.Errorf("favicon 不支持 POST，应返回 405，实际 HTTP %d", response.Code)
	}
}
