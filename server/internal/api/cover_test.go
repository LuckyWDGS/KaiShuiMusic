package api

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
)

// 测试服务器在 127.0.0.1 上，用放行回环的判定验证其余行为：只返回图片、
// 不转发平台 Cookie、重定向到被禁止的地址时失败。
func TestCoverFetcherServesImagesOnly(t *testing.T) {
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	var sawCookie bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			sawCookie = true
		}
		switch r.URL.Path {
		case "/a.png":
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte(png))
		case "/octet.png":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte(png))
		case "/page":
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>secret</html>"))
		case "/redirect":
			http.Redirect(w, r, "http://10.0.0.1/a.png", http.StatusFound)
		}
	}))
	defer upstream.Close()

	f := newCoverFetcher()
	f.guard.Allowed = func(ip net.IP) bool { return ip.IsLoopback() || netguard.PublicIP(ip) }

	data, contentType, err := f.fetch(context.Background(), upstream.URL+"/a.png", "netease")
	if err != nil || contentType != "image/png" || string(data) != png {
		t.Fatalf("fetch image = %q, %q, %v", data, contentType, err)
	}
	if _, contentType, err := f.fetch(context.Background(), upstream.URL+"/octet.png", ""); err != nil || contentType != "image/png" {
		t.Fatalf("octet-stream image = %q, %v", contentType, err)
	}
	if _, _, err := f.fetch(context.Background(), upstream.URL+"/page", ""); err == nil {
		t.Fatal("HTML response must not be proxied")
	}
	if _, _, err := f.fetch(context.Background(), upstream.URL+"/redirect", ""); err == nil || !strings.Contains(err.Error(), errCoverBlocked.Error()) {
		t.Fatalf("redirect to private address = %v, want blocked", err)
	}
	if sawCookie {
		t.Fatal("platform cookie was forwarded to the cover host")
	}
}

func TestCoverHandlerForbidsLocalTargets(t *testing.T) {
	s := &Server{covers: newCoverFetcher()}
	req := httptest.NewRequest(http.MethodGet, "/api/cover?url="+url.QueryEscape("http://127.0.0.1:8686/api/library"), nil)
	rec := httptest.NewRecorder()
	s.handleCover(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", rec.Code)
	}
}

func TestSettingsRequireLoopback(t *testing.T) {
	s := &Server{dataDir: t.TempDir()}
	for _, tc := range []struct {
		remote string
		want   int
	}{
		{"192.168.1.20:51000", http.StatusForbidden},
		{"[fe80::1]:51000", http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"downloadDir":"C:\\\\Windows"}`))
		req.RemoteAddr = tc.remote
		rec := httptest.NewRecorder()
		s.handleSaveSettings(rec, req)
		if rec.Code != tc.want {
			t.Errorf("remote %s: status = %d, want %d", tc.remote, rec.Code, tc.want)
		}
		req = httptest.NewRequest(http.MethodPost, "/api/downloads/open", nil)
		req.RemoteAddr = tc.remote
		rec = httptest.NewRecorder()
		s.handleOpenFolder(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("open folder from %s: status = %d, want 403", tc.remote, rec.Code)
		}
	}
	// 以下请求都在保存设置之前被拒绝，测试不会写入用户的真实配置。
	for _, tc := range []struct {
		name, origin, contentType string
		want                      int
	}{
		{"relative download dir", "", "application/json", http.StatusBadRequest},
		{"LAN page in the local browser", "http://192.168.1.5:8686", "application/json", http.StatusForbidden},
		{"opaque origin", "null", "application/json", http.StatusForbidden},
		{"text/plain simple request", "", "text/plain;charset=UTF-8", http.StatusUnsupportedMediaType},
		{"no content type", "", "", http.StatusUnsupportedMediaType},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/settings", strings.NewReader(`{"downloadDir":"relative/dir"}`))
		req.RemoteAddr = "127.0.0.1:51000"
		if tc.origin != "" {
			req.Header.Set("Origin", tc.origin)
		}
		if tc.contentType != "" {
			req.Header.Set("Content-Type", tc.contentType)
		}
		rec := httptest.NewRecorder()
		s.handleSaveSettings(rec, req)
		if rec.Code != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, rec.Code, tc.want)
		}
	}
	req := httptest.NewRequest(http.MethodPost, "/api/downloads/open", strings.NewReader(`{}`))
	req.RemoteAddr = "127.0.0.1:51000"
	req.Header.Set("Origin", "http://192.168.1.5:8686")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.handleOpenFolder(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("open folder from a LAN page: status = %d, want 403", rec.Code)
	}
}

// 上游把 SVG 标成图片时不能经封面代理返回：代理与应用同源，直接打开的 SVG 会在
// 本机源上执行脚本，进而调用只允许本机的接口。
func TestCoverProxyRejectsSVG(t *testing.T) {
	svg := `<svg xmlns="http://www.w3.org/2000/svg"><script>fetch('/api/plugins',{method:'POST',body:'{}'})</script></svg>`
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	jpeg := "\xff\xd8\xff\xe0\x00\x10JFIF\x00"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x.svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte(svg))
		case "/x-octet.svg":
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte(svg))
		case "/a.png":
			w.Header().Set("Content-Type", "image/png; charset=binary")
			_, _ = w.Write([]byte(png))
		case "/a.jpg":
			w.Header().Set("Content-Type", "image/jpg")
			_, _ = w.Write([]byte(jpeg))
		case "/png-as-svg":
			w.Header().Set("Content-Type", "image/svg+xml")
			_, _ = w.Write([]byte(png))
		}
	}))
	defer upstream.Close()

	f := newCoverFetcher()
	f.guard.Allowed = func(ip net.IP) bool { return ip.IsLoopback() || netguard.PublicIP(ip) }
	for _, path := range []string{"/x.svg", "/x-octet.svg"} {
		if data, contentType, err := f.fetch(context.Background(), upstream.URL+path, ""); err == nil {
			t.Fatalf("%s: SVG accepted as %q (%d bytes)", path, contentType, len(data))
		}
	}
	if _, contentType, err := f.fetch(context.Background(), upstream.URL+"/a.jpg", ""); err != nil || contentType != "image/jpeg" {
		t.Fatalf("image/jpg = %q, %v; want image/jpeg", contentType, err)
	}
	// 声明为 SVG、实际是 PNG 的字节按嗅探结果返回为 image/png。
	if _, contentType, err := f.fetch(context.Background(), upstream.URL+"/png-as-svg", ""); err != nil || contentType != "image/png" {
		t.Fatalf("PNG labelled SVG = %q, %v; want image/png", contentType, err)
	}

	s := &Server{covers: f}
	serve := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/cover?url="+url.QueryEscape(upstream.URL+path), nil)
		rec := httptest.NewRecorder()
		s.handleCover(rec, req)
		return rec
	}
	if rec := serve("/x.svg"); rec.Code != http.StatusBadGateway || rec.Body.Len() != 0 {
		t.Fatalf("SVG cover: status = %d body = %q, want empty 502", rec.Code, rec.Body.String())
	}
	rec := serve("/a.png")
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" || rec.Body.String() != png {
		t.Fatalf("PNG cover: status = %d type = %q", rec.Code, rec.Header().Get("Content-Type"))
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "sandbox") {
		t.Fatalf("cover CSP = %q", csp)
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" || !strings.HasPrefix(rec.Header().Get("Content-Disposition"), "inline") {
		t.Fatalf("cover headers = %v", rec.Header())
	}
}

// fixedResolver answers every listed name with one address.
type fixedResolver map[string]string

func (r fixedResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	if ip, ok := r[host]; ok {
		return []net.IPAddr{{IP: net.ParseIP(ip)}}, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

// TUN 假 IP 模式（Clash/Mihomo/sing-box）下封面域名解析到 198.18.0.0/15。封面代理
// 原先对此一律返回 403：主题取色、安卓通知封面和防盗链封面的兜底全部失效。
func TestCoverProxyAllowsFakeIPAnswers(t *testing.T) {
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte(png))
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(upstream.Listener.Addr().String())

	f := newCoverFetcher() // 默认地址规则
	f.guard.InterfaceAddrs = func() ([]net.Addr, error) { return nil, nil }
	f.guard.Resolver = fixedResolver{"p1.music.126.net": "198.18.1.2"}
	// 测试机上没有 TUN 代理：连接仍先经过 guard 检查，再交给 httptest 服务器，如同代理转发。
	f.client = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if _, err := f.guard.Lookup(ctx, host); err != nil {
			return nil, err
		}
		return (&net.Dialer{}).DialContext(ctx, network, upstream.Listener.Addr().String())
	}}}

	s := &Server{covers: f}
	req := httptest.NewRequest(http.MethodGet, "/api/cover?source=netease&url="+url.QueryEscape("http://p1.music.126.net:"+port+"/x.png"), nil)
	rec := httptest.NewRecorder()
	s.handleCover(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != png {
		t.Fatalf("cover behind a fake-IP proxy: status = %d", rec.Code)
	}
}
