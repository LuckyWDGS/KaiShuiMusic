package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
)

func TestMain(m *testing.M) {
	// 测试只连 httptest 服务器；环境里的代理会让假域名请求绕到真实代理上。
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		os.Unsetenv(k)
	}
	os.Exit(m.Run())
}

// fakeResolver maps host names to fixed addresses; unknown names fail.
type fakeResolver map[string][]string

func (r fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	var out []net.IPAddr
	for _, raw := range r[strings.ToLower(host)] {
		out = append(out, net.IPAddr{IP: net.ParseIP(raw)})
	}
	if len(out) == 0 {
		return nil, errors.New("no such host")
	}
	return out, nil
}

// testGuard permits loopback (httptest) and resolves the fake *.test names to it.
func testGuard() *netguard.Guard {
	g := netguard.New()
	g.Resolver = fakeResolver{
		"api.demo.test": {"127.0.0.1"},
		"cdn.demo.test": {"127.0.0.1"},
		"other.test":    {"127.0.0.1"},
	}
	g.Allowed = func(ip net.IP) bool { return ip.IsLoopback() }
	return g
}

// logSink collects console output.
type logSink struct {
	mu    sync.Mutex
	lines []string
}

func (s *logSink) logf(format string, args ...any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, fmt.Sprintf(format, args...))
}

func (s *logSink) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.lines...)
}

func testOptions(t *testing.T) options {
	t.Helper()
	o := defaultOptions()
	o.guard = testGuard()
	o.logf = t.Logf
	o.loadTimeout = 2 * time.Second
	o.callTimeout = 5 * time.Second
	o.fetchTimeout = 5 * time.Second
	o.now = func() time.Time { return time.Unix(1_800_000_000, 0) }
	return o
}

func mustLoad(t *testing.T, code string, opts options) *instance {
	t.Helper()
	p, err := load(context.Background(), code, opts, "test")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	t.Cleanup(p.close)
	return p
}

// hostURL rewrites an httptest URL to use a fake host name on the same port.
func hostURL(t *testing.T, srv *httptest.Server, host string) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return "http://" + host + ":" + u.Port()
}

func demoCode(t *testing.T, api, version string) string {
	t.Helper()
	b, err := os.ReadFile("testdata/demo.js")
	if err != nil {
		t.Fatal(err)
	}
	code := strings.ReplaceAll(string(b), "__API__", api)
	return strings.ReplaceAll(code, "__VERSION__", version)
}

// demoAPI is a fake music API for testdata/demo.js.
type demoAPI struct {
	srv       *httptest.Server
	hits      atomic.Int64
	mu        sync.Mutex
	lastURL   map[string]any // decoded body of the last /song/url request
	lastLyric url.Values
	lastHdr   http.Header
}

func newDemoAPI(t *testing.T) *demoAPI {
	t.Helper()
	a := &demoAPI{}
	songs := []map[string]any{
		{"songId": 1001, "name": "晴天", "singers": []map[string]any{{"name": "周杰伦"}}, "album": map[string]any{"name": "叶惠美", "cover": "https://img.example/1001.jpg"}, "interval": 269500, "hash": "h-1001"},
		{"songId": 1002, "name": "七里香", "singers": []map[string]any{{"name": "周杰伦"}, {"name": "Guest"}}, "album": nil, "interval": 0, "hash": "h-1002", "vip": true},
		{"songId": 1003, "name": "稻香", "singers": []map[string]any{{"name": "周杰伦"}}, "album": map[string]any{"name": "魔杰座", "cover": ""}, "interval": 223000, "hash": "h-1003"},
	}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.hits.Add(1)
		a.mu.Lock()
		a.lastHdr = r.Header.Clone()
		a.mu.Unlock()
		if r.Header.Get("User-Agent") != "KaiShuiTest/Agent" || !strings.HasSuffix(r.Header.Get("Referer"), "/") {
			http.Error(w, "missing client headers", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/search":
			q := r.URL.Query()
			if q.Get("pagesize") != "2" || q.Get("keyword") == "" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			page := 1
			fmt.Sscan(q.Get("page"), &page)
			start := (page - 1) * 2
			list := []map[string]any{}
			for i := start; i < start+2 && i < len(songs); i++ {
				list = append(list, songs[i])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "total": len(songs), "list": list})
		case "/song/url":
			var body map[string]any
			if r.Method != http.MethodPost || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || json.NewDecoder(r.Body).Decode(&body) != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			a.mu.Lock()
			a.lastURL = body
			a.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"url": fmt.Sprintf("https://cdn.example/%v.mp3", body["id"]), "token": "tok-" + fmt.Sprint(body["id"])})
		case "/lyric":
			b, _ := io.ReadAll(r.Body)
			form, err := url.ParseQuery(string(b))
			if err != nil || !strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			a.mu.Lock()
			a.lastLyric = form
			a.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"lrc": "[00:01.00]" + form.Get("id"), "trans": "[00:01.00]译"})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(a.srv.Close)
	return a
}
