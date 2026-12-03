package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestLocalHost(t *testing.T) {
	for host, want := range map[string]bool{
		"127.0.0.1:37618":    true,
		"localhost:5173":     true,
		"192.168.1.10:8686":  true,
		"[::1]:8686":         true,
		"my-pc:8686":         true,
		"my-pc.local:8686":   true,
		"evil.example.com":   false,
		"8.8.8.8:80":         false,
		"rebind.attacker.cn": false,
		// Origin: null、file:// 等解析后没有主机名，不能当作"不带点的局域网主机名"。
		"":      false,
		":8686": false,
		"[]:80": false,
	} {
		if got := localHost(host); got != want {
			t.Errorf("localHost(%q) = %v, want %v", host, got, want)
		}
	}
}

func TestWebsitesCannotCallLocalAPI(t *testing.T) {
	h := withCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	send := func(method, host, origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/api/settings", nil)
		r.Host = host
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if c := send(http.MethodPost, "127.0.0.1:37618", "").Code; c != http.StatusOK {
		t.Errorf("同源请求被拒绝: %d", c)
	}
	if c := send(http.MethodPost, "127.0.0.1:37618", "http://127.0.0.1:37618").Code; c != http.StatusOK {
		t.Errorf("本机来源被拒绝: %d", c)
	}
	if c := send(http.MethodPost, "127.0.0.1:37618", "https://evil.example.com").Code; c != http.StatusForbidden {
		t.Errorf("外部网页未被拒绝: %d", c)
	}
	if c := send(http.MethodPost, "rebind.example.com:37618", "http://rebind.example.com:37618").Code; c != http.StatusForbidden {
		t.Errorf("DNS 重绑定未被拒绝: %d", c)
	}
	// 沙箱 iframe、file:// / data: 页面和跨站重定向后，浏览器发送不透明的来源。
	for _, origin := range []string{"null", "file://", "data:text/html,x", "chrome-extension://abcdef", "ws://127.0.0.1:37618"} {
		for _, method := range []string{http.MethodPost, http.MethodOptions} {
			w := send(method, "127.0.0.1:37618", origin)
			if w.Code != http.StatusForbidden || w.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Errorf("%s Origin %q: status = %d ACAO = %q, want 403 without ACAO", method, origin, w.Code, w.Header().Get("Access-Control-Allow-Origin"))
			}
		}
	}
}
