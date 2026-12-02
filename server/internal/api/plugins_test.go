package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/music"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/plugin"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
	"github.com/guohuiyuan/music-lib/model"
)

// 加载与调用都不联网：search 返回空结果，getMediaSource 只拼地址。
const testPluginCode = `module.exports = {
  platform: "演示 Demo",
  version: "1.0.0",
  search: async function (query, page, type) { return { isEnd: true, data: [] }; },
  getMediaSource: async function (item, quality) { return { url: "https://cdn.example/" + item.id + ".mp3" }; },
};`

const (
	testPluginID  = "plugin-demo"
	loopbackPeer  = "127.0.0.1:50000"
	lanPeer       = "192.168.1.20:50000"
	localhostHost = "127.0.0.1:37618"
)

func newPluginServer(t *testing.T) (*Server, *provider.Registry) {
	t.Helper()
	registry := provider.NewRegistry()
	manager := plugin.NewManager(t.TempDir(), registry)
	if err := manager.LoadAll(); err != nil {
		t.Fatal(err)
	}
	svc := music.NewService("")
	svc.SetProviders(registry)
	return New(svc, nil, nil, t.TempDir(), manager), registry
}

func sendAPI(t *testing.T, h http.Handler, method, path string, body any, peer string) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	switch b := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case string:
		reader = bytes.NewReader([]byte(b))
	default:
		data, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req := httptest.NewRequest(method, path, reader)
	req.Host = localhostHost
	req.RemoteAddr = peer
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func decodeJSON[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("响应不是 JSON（%d）：%s", w.Code, w.Body.String())
	}
	return v
}

type pluginList struct {
	Plugins []plugin.Status `json:"plugins"`
}

type sourceList struct {
	Song    []struct{ ID, Name string } `json:"song"`
	Plugins []struct{ ID, Name string } `json:"plugins"`
}

func TestPluginEndpointsLifecycle(t *testing.T) {
	server, registry := newPluginServer(t)
	h := server.Handler()

	if w := sendAPI(t, h, http.MethodGet, "/api/plugins", nil, lanPeer); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"plugins":[]`) {
		t.Fatalf("空列表应为 []：%d %s", w.Code, w.Body.String())
	}
	sources := decodeJSON[sourceList](t, sendAPI(t, h, http.MethodGet, "/api/sources", nil, lanPeer))
	if sources.Plugins == nil || len(sources.Plugins) != 0 || len(sources.Song) != len(music.DefaultSongSources) {
		t.Fatalf("没有插件时来源列表错误: %+v", sources)
	}

	w := sendAPI(t, h, http.MethodPost, "/api/plugins", map[string]string{"code": testPluginCode}, loopbackPeer)
	status := decodeJSON[plugin.Status](t, w)
	if w.Code != http.StatusOK || status.ID != testPluginID || status.Name != "演示 Demo" || !status.Enabled || status.Origin != "file" || len(status.Capabilities) != 2 {
		t.Fatalf("安装插件失败: %d %+v", w.Code, status)
	}
	if _, ok := registry.Streamer(testPluginID); !ok {
		t.Fatal("已启用的插件未注册")
	}
	if list := decodeJSON[pluginList](t, sendAPI(t, h, http.MethodGet, "/api/plugins", nil, lanPeer)); len(list.Plugins) != 1 || list.Plugins[0].ID != testPluginID {
		t.Fatalf("插件列表错误: %+v", list)
	}
	sources = decodeJSON[sourceList](t, sendAPI(t, h, http.MethodGet, "/api/sources", nil, lanPeer))
	last := sources.Song[len(sources.Song)-1]
	if len(sources.Plugins) != 1 || sources.Plugins[0].ID != testPluginID || sources.Plugins[0].Name != "演示 Demo" ||
		len(sources.Song) != len(music.DefaultSongSources)+1 || last.ID != testPluginID || last.Name != "演示 Demo" {
		t.Fatalf("来源列表应包含已启用的可搜索插件: %+v", sources)
	}

	w = sendAPI(t, h, http.MethodPost, "/api/plugins/"+testPluginID+"/enabled", map[string]bool{"enabled": false}, loopbackPeer)
	if status := decodeJSON[plugin.Status](t, w); w.Code != http.StatusOK || status.Enabled {
		t.Fatalf("停用插件失败: %d %+v", w.Code, status)
	}
	if _, ok := registry.Get(testPluginID); ok {
		t.Fatal("停用后插件仍在注册表中")
	}
	sources = decodeJSON[sourceList](t, sendAPI(t, h, http.MethodGet, "/api/sources", nil, lanPeer))
	if len(sources.Plugins) != 0 || len(sources.Song) != len(music.DefaultSongSources) {
		t.Fatalf("停用的插件不应出现在搜索来源中: %+v", sources)
	}
	if w := sendAPI(t, h, http.MethodPost, "/api/plugins/"+testPluginID+"/enabled", map[string]string{}, loopbackPeer); w.Code != http.StatusBadRequest {
		t.Fatalf("缺少 enabled 应返回 400: %d", w.Code)
	}
	if w := sendAPI(t, h, http.MethodPost, "/api/plugins/plugin-missing/enabled", map[string]bool{"enabled": true}, loopbackPeer); w.Code != http.StatusNotFound || decodeJSON[map[string]string](t, w)["error"] == "" {
		t.Fatalf("未知插件应返回 404: %d %s", w.Code, w.Body.String())
	}
	if w := sendAPI(t, h, http.MethodDelete, "/api/plugins/plugin-missing", nil, loopbackPeer); w.Code != http.StatusNotFound {
		t.Fatalf("删除未知插件应返回 404: %d", w.Code)
	}
	if w := sendAPI(t, h, http.MethodDelete, "/api/plugins/Plugin_Bad", nil, loopbackPeer); w.Code != http.StatusNotFound {
		t.Fatalf("非法插件 ID 应返回 404: %d", w.Code)
	}

	w = sendAPI(t, h, http.MethodDelete, "/api/plugins/"+testPluginID, nil, loopbackPeer)
	if list := decodeJSON[pluginList](t, w); w.Code != http.StatusOK || list.Plugins == nil || len(list.Plugins) != 0 {
		t.Fatalf("删除插件失败: %d %s", w.Code, w.Body.String())
	}
}

func TestPluginManagementRequiresLoopback(t *testing.T) {
	server, registry := newPluginServer(t)
	h := server.Handler()
	for _, tc := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPost, "/api/plugins", map[string]string{"code": testPluginCode}},
		{http.MethodPost, "/api/plugins", map[string]string{"url": "https://plugins.example/demo.js"}},
		{http.MethodPost, "/api/plugins/" + testPluginID + "/enabled", map[string]bool{"enabled": true}},
		{http.MethodDelete, "/api/plugins/" + testPluginID, nil},
	} {
		w := sendAPI(t, h, tc.method, tc.path, tc.body, lanPeer)
		if w.Code != http.StatusForbidden || decodeJSON[map[string]string](t, w)["error"] == "" {
			t.Fatalf("%s %s 应只允许本机：%d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	if len(registry.List()) != 0 || len(server.plugins.List()) != 0 {
		t.Fatal("局域网请求安装了插件")
	}
}

// sendFromBrowser 模拟用户本机浏览器发出的请求：TCP 对端总是 127.0.0.1，
// Origin 与 Content-Type 由发起请求的网页决定。空字符串表示不带该请求头。
func sendFromBrowser(h http.Handler, method, path, body, origin, contentType string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Host = localhostHost
	req.RemoteAddr = loopbackPeer
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

// 任意网页都能让用户的浏览器向 127.0.0.1 发请求（TCP 对端是回环地址），所以插件
// 管理还要求 Origin 是本机页面、请求体声明为 JSON（跨站简单请求不能不经预检发出）。
func TestPluginManagementRejectsCrossSiteRequests(t *testing.T) {
	server, registry := newPluginServer(t)
	h := server.Handler()
	install := `{"code":` + jsonString(testPluginCode) + `}`

	// 沙箱 iframe 发出的 text/plain 简单请求：Origin: null。
	w := sendFromBrowser(h, http.MethodPost, "/api/plugins", install, "null", "text/plain;charset=UTF-8")
	if w.Code != http.StatusForbidden || w.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("Origin: null 安装插件应被拒绝: %d ACAO=%q %s", w.Code, w.Header().Get("Access-Control-Allow-Origin"), w.Body.String())
	}
	for _, origin := range []string{"http://192.168.1.5:8686", "http://my-pc:8686", "http://my-pc.local:8686", "https://evil.example"} {
		for _, tc := range []struct{ method, path, body string }{
			{http.MethodPost, "/api/plugins", install},
			{http.MethodPost, "/api/plugins/" + testPluginID + "/enabled", `{"enabled":true}`},
			{http.MethodDelete, "/api/plugins/" + testPluginID, ""},
		} {
			if w := sendFromBrowser(h, tc.method, tc.path, tc.body, origin, "application/json"); w.Code != http.StatusForbidden {
				t.Errorf("%s %s from page %s: status = %d, want 403", tc.method, tc.path, origin, w.Code)
			}
		}
	}
	for name, contentType := range map[string]string{
		"text/plain": "text/plain",
		"form":       "application/x-www-form-urlencoded",
		"multipart":  "multipart/form-data; boundary=x",
		"no type":    "",
		"jsonp":      "application/jsonp",
	} {
		if w := sendFromBrowser(h, http.MethodPost, "/api/plugins", install, "", contentType); w.Code != http.StatusUnsupportedMediaType {
			t.Errorf("%s install: status = %d, want 415", name, w.Code)
		}
	}
	if len(registry.List()) != 0 || len(server.plugins.List()) != 0 {
		t.Fatal("跨站请求安装了插件")
	}

	// 本机页面（应用自身、Vite 开发服务器）正常管理插件。
	if w := sendFromBrowser(h, http.MethodPost, "/api/plugins", install, "http://127.0.0.1:37618", "application/json; charset=utf-8"); w.Code != http.StatusOK {
		t.Fatalf("本机页面安装插件失败: %d %s", w.Code, w.Body.String())
	}
	if w := sendFromBrowser(h, http.MethodPost, "/api/plugins/"+testPluginID+"/enabled", `{"enabled":false}`, "http://localhost:5173", "text/plain"); w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("text/plain 启停插件应被拒绝: %d", w.Code)
	}
	if w := sendFromBrowser(h, http.MethodPost, "/api/plugins/"+testPluginID+"/enabled", `{"enabled":false}`, "http://localhost:5173", "application/json"); w.Code != http.StatusOK {
		t.Fatalf("本机页面停用插件失败: %d %s", w.Code, w.Body.String())
	}
	if w := sendFromBrowser(h, http.MethodDelete, "/api/plugins/"+testPluginID, "", "http://[::1]:37618", ""); w.Code != http.StatusOK {
		t.Fatalf("本机页面删除插件失败: %d %s", w.Code, w.Body.String())
	}
}

func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestPluginInstallValidation(t *testing.T) {
	server, _ := newPluginServer(t)
	h := server.Handler()
	for name, body := range map[string]any{
		"no platform":   map[string]string{"code": `module.exports = { search() {} };`},
		"syntax error":  map[string]string{"code": `module.exports = {`},
		"empty":         map[string]string{},
		"both":          map[string]string{"code": testPluginCode, "url": "https://plugins.example/demo.js"},
		"private url":   map[string]string{"url": "http://127.0.0.1:1/demo.js"},
		"not http":      map[string]string{"url": "file:///etc/passwd"},
		"invalid json":  `{"code":`,
		"code too long": map[string]string{"code": testPluginCode + "\n//" + strings.Repeat("a", plugin.MaxCodeSize)},
	} {
		w := sendAPI(t, h, http.MethodPost, "/api/plugins", body, loopbackPeer)
		if w.Code != http.StatusBadRequest || decodeJSON[map[string]string](t, w)["error"] == "" {
			t.Fatalf("%s: 应返回 400 和错误信息: %d %s", name, w.Code, w.Body.String())
		}
	}
	if len(server.plugins.List()) != 0 {
		t.Fatal("无效插件不应安装")
	}
	huge := `{"code":"` + strings.Repeat("a", pluginRequestLimit) + `"}`
	if w := sendAPI(t, h, http.MethodPost, "/api/plugins", huge, loopbackPeer); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超大请求体应返回 413: %d", w.Code)
	}
}

func TestPluginInstallAcceptsCodeAboveDefaultBodyLimit(t *testing.T) {
	server, _ := newPluginServer(t)
	// 1.5 MiB：超过其它接口 1 MiB 的请求体上限，但不超过插件代码的 2 MiB。
	code := testPluginCode + "\n//" + strings.Repeat("a", 3<<19)
	w := sendAPI(t, server.Handler(), http.MethodPost, "/api/plugins", map[string]string{"code": code}, loopbackPeer)
	if status := decodeJSON[plugin.Status](t, w); w.Code != http.StatusOK || status.ID != testPluginID {
		t.Fatalf("2 MiB 以内的插件应能安装: %d %s", w.Code, w.Body.String())
	}
}

func TestPluginSongDownloadIsRefused(t *testing.T) {
	// 没有可取流的插件：解析不会联网，也不会换到内置来源（歌名为空不搜索）。
	server := New(music.NewService(""), nil, nil, t.TempDir(), nil)
	request := httptest.NewRequest(http.MethodPost, "/api/download", strings.NewReader(`{"id":"1","source":"plugin-demo"}`))
	w := httptest.NewRecorder()
	server.handleDownload(w, request)
	if w.Code != http.StatusBadRequest || decodeJSON[map[string]string](t, w)["error"] != "插件来源暂不支持下载" {
		t.Fatalf("插件来源下载应返回明确错误: %d %s", w.Code, w.Body.String())
	}
}

func TestPluginWithoutManagerListsNothing(t *testing.T) {
	server := New(music.NewService(""), nil, nil, t.TempDir(), nil)
	h := server.Handler()
	if w := sendAPI(t, h, http.MethodGet, "/api/plugins", nil, loopbackPeer); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"plugins":[]`) {
		t.Fatalf("没有插件管理器时应返回空列表: %d %s", w.Code, w.Body.String())
	}
	if w := sendAPI(t, h, http.MethodPost, "/api/plugins", map[string]string{"code": testPluginCode}, loopbackPeer); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("没有插件管理器时不能安装: %d", w.Code)
	}
}

func TestPluginStreamProxyUsesGuardedClient(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3audio"))
	}))
	defer upstream.Close()
	svc := music.NewService("")
	for _, s := range []*music.Service{svc, nil} {
		w := httptest.NewRecorder()
		proxyAudioCaptured(w, httptest.NewRequest(http.MethodGet, "/api/stream", nil), s, upstream.URL+"/song.mp3", testPluginID, nil)
		if w.Code != http.StatusBadGateway || hits.Load() != 0 {
			t.Fatalf("插件来源代理到本机地址必须被拒绝: %d hits=%d", w.Code, hits.Load())
		}
	}
	w := httptest.NewRecorder()
	proxyAudioCaptured(w, httptest.NewRequest(http.MethodGet, "/api/stream", nil), svc, upstream.URL+"/song.mp3", "qq", nil)
	if w.Code != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("内置来源代理行为不应改变: %d hits=%d", w.Code, hits.Load())
	}
}

func TestStreamCacheKeyIgnoresProviderMarkerForPlugins(t *testing.T) {
	marked := streamCacheKey(model.Song{Source: testPluginID, ID: "1", Extra: map[string]string{"playback_provider": "gdstudio"}})
	if marked != testPluginID+":1" {
		t.Fatalf("插件歌曲的缓存键不能被客户端标记改变: %s", marked)
	}
}
