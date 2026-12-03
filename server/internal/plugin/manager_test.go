package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
)

func newTestManager(t *testing.T, dir string, reg *provider.Registry) *Manager {
	t.Helper()
	m := NewManager(dir, reg)
	m.opts = testOptions(t)
	return m
}

func readRec(t *testing.T, dir, id string) record {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, id, recordFile))
	if err != nil {
		t.Fatal(err)
	}
	var rec record
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestManagerLifecycle(t *testing.T) {
	api := newDemoAPI(t)
	apiURL := hostURL(t, api.srv, "api.demo.test")
	dir := filepath.Join(t.TempDir(), "plugins")
	reg := provider.NewRegistry()
	m := newTestManager(t, dir, reg)
	if err := m.LoadAll(); err != nil {
		t.Fatalf("LoadAll on missing dir: %v", err)
	}
	if got := m.List(); len(got) != 0 {
		t.Fatalf("List = %v", got)
	}

	st, err := m.Install(context.Background(), demoCode(t, apiURL, "1.0.0"), "file")
	if err != nil {
		t.Fatal(err)
	}
	want := Status{
		ID: "plugin-demo", Name: "开水演示 Demo", Version: "1.0.0", Author: "KaiShui",
		Homepage: "https://example.com/demo.js", Description: "测试用插件", Enabled: true,
		Capabilities: []string{"search", "stream", "lyric"}, Origin: "file", InstalledAt: 1_800_000_000,
	}
	if !reflect.DeepEqual(st, want) {
		t.Fatalf("Install = %+v\nwant %+v", st, want)
	}
	if got := m.List(); !reflect.DeepEqual(got, []Status{want}) {
		t.Fatalf("List = %+v", got)
	}
	if code, err := os.ReadFile(filepath.Join(dir, "plugin-demo", codeFile)); err != nil || !strings.Contains(string(code), apiURL) {
		t.Fatalf("index.js not stored: %v", err)
	}
	if rec := readRec(t, dir, "plugin-demo"); rec != (record{Enabled: true, Platform: "开水演示 Demo", Origin: "file", InstalledAt: 1_800_000_000}) {
		t.Fatalf("plugin.json = %+v", rec)
	}
	s, ok := reg.Searcher("plugin-demo")
	if !ok {
		t.Fatal("plugin not registered as searcher")
	}
	if _, ok := reg.Lyricist("plugin-demo"); !ok {
		t.Fatal("plugin not registered as lyricist")
	}
	res, err := s.Search(context.Background(), "q", 1, provider.SearchMusic)
	if err != nil || len(res.Tracks) != 2 {
		t.Fatalf("search through registry = %+v, %v", res, err)
	}

	st, err = m.SetEnabled("plugin-demo", false)
	if err != nil || st.Enabled {
		t.Fatalf("disable = %+v, %v", st, err)
	}
	if _, ok := reg.Get("plugin-demo"); ok {
		t.Fatal("disabled plugin still registered")
	}
	if readRec(t, dir, "plugin-demo").Enabled {
		t.Fatal("disabled flag not persisted")
	}

	// 升级同一 platform：版本更新，保留停用状态。
	m.opts.now = func() time.Time { return time.Unix(1_800_000_100, 0) }
	st, err = m.Install(context.Background(), demoCode(t, apiURL, "2.0.0"), "https://example.com/demo.js")
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != "2.0.0" || st.Enabled || st.InstalledAt != 1_800_000_100 || st.Origin != "https://example.com/demo.js" {
		t.Fatalf("upgrade = %+v", st)
	}
	if _, ok := reg.Get("plugin-demo"); ok {
		t.Fatal("upgrade re-enabled a disabled plugin")
	}
	if len(m.List()) != 1 {
		t.Fatalf("upgrade duplicated the plugin: %+v", m.List())
	}

	st, err = m.SetEnabled("plugin-demo", true)
	if err != nil || !st.Enabled {
		t.Fatalf("enable = %+v, %v", st, err)
	}
	if p, ok := reg.Get("plugin-demo"); !ok || p.Info().Version != "2.0.0" {
		t.Fatalf("enabled plugin not registered with new version: %v", ok)
	}

	// 升级时保持启用。
	if st, err = m.Install(context.Background(), demoCode(t, apiURL, "2.1.0"), "file"); err != nil || !st.Enabled {
		t.Fatalf("upgrade enabled = %+v, %v", st, err)
	}
	if p, _ := reg.Get("plugin-demo"); p == nil || p.Info().Version != "2.1.0" {
		t.Fatal("registry not updated on upgrade")
	}

	// 从磁盘重新加载。
	reg2 := provider.NewRegistry()
	m2 := newTestManager(t, dir, reg2)
	if err := m2.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if got, want := m2.List(), m.List(); !reflect.DeepEqual(got, want) {
		t.Fatalf("reloaded List = %+v\nwant %+v", got, want)
	}
	if _, ok := reg2.Streamer("plugin-demo"); !ok {
		t.Fatal("reloaded plugin not registered")
	}

	// 删除。
	if err := m.Remove("plugin-demo"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugin-demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("plugin directory not removed: %v", err)
	}
	if _, ok := reg.Get("plugin-demo"); ok {
		t.Fatal("removed plugin still registered")
	}
	if len(m.List()) != 0 {
		t.Fatal("removed plugin still listed")
	}
	if err := m.Remove("plugin-demo"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second Remove = %v", err)
	}
	if _, err := m.SetEnabled("plugin-demo", true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetEnabled on removed = %v", err)
	}
}

func TestManagerRejectsInvalidInstall(t *testing.T) {
	dir := t.TempDir()
	reg := provider.NewRegistry()
	m := newTestManager(t, dir, reg)
	if _, err := m.Install(context.Background(), `module.exports = { platform: "x" };`, "file"); err == nil {
		t.Fatal("invalid plugin installed")
	}
	if _, err := m.Install(context.Background(), strings.Repeat("a", MaxCodeSize+1), "file"); err == nil {
		t.Fatal("oversized plugin installed")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 || len(m.List()) != 0 || len(reg.List()) != 0 {
		t.Fatalf("failed install left state behind: %v", entries)
	}
}

func TestManagerLoadAllWithBrokenPlugins(t *testing.T) {
	dir := t.TempDir()
	write := func(id, name, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(dir, id), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, id, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	good := `module.exports = { platform: "Good One", search: () => ({ data: [] }) };`
	write("plugin-good-one", codeFile, good)
	write("plugin-good-one", ".tmp-123", "leftover")
	write("plugin-disabled", codeFile, `module.exports = { platform: "Disabled", getMediaSource: () => ({ url: "http://x.example/a" }) };`)
	write("plugin-disabled", recordFile, `{"enabled": false, "origin": "file", "installed_at": 42}`)
	write("plugin-corrupt", codeFile, `module.exports = {{{`)
	write("plugin-corrupt", recordFile, `{"enabled": true, "origin": "file", "installed_at": 7}`)
	write("plugin-badjson", codeFile, good)
	write("plugin-badjson", recordFile, `{"enabled": tru`)
	write("plugin-renamed", codeFile, `module.exports = { platform: "Something Else", search: () => ({ data: [] }) };`)
	write("plugin-nocode", recordFile, `{"enabled": true}`)
	write("notes", "readme.txt", "ignored: not a plugin id")
	write("Plugin-Upper", codeFile, good)
	if err := os.WriteFile(filepath.Join(dir, "plugin-file"), []byte("not a dir"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg := provider.NewRegistry()
	sink := &logSink{}
	m := newTestManager(t, dir, reg)
	m.opts.logf = sink.logf
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	byID := map[string]Status{}
	var names []string
	for _, s := range m.List() {
		byID[s.ID] = s
		names = append(names, s.Name)
	}
	if len(byID) != 6 {
		t.Fatalf("List = %+v", m.List())
	}
	if !reflect.DeepEqual(names, []string{"Disabled", "Good One", "Something Else", "plugin-badjson", "plugin-corrupt", "plugin-nocode"}) {
		t.Errorf("List not sorted by name: %v", names)
	}
	if s := byID["plugin-good-one"]; s.Error != "" || !s.Enabled || !reflect.DeepEqual(s.Capabilities, []string{"search"}) || s.InstalledAt == 0 {
		t.Errorf("good = %+v", s)
	}
	if _, err := os.Stat(filepath.Join(dir, "plugin-good-one", ".tmp-123")); !errors.Is(err, os.ErrNotExist) {
		t.Error("temporary file not cleaned up")
	}
	if s := byID["plugin-disabled"]; s.Error != "" || s.Enabled || s.InstalledAt != 42 {
		t.Errorf("disabled = %+v", s)
	}
	for _, id := range []string{"plugin-corrupt", "plugin-badjson", "plugin-renamed", "plugin-nocode"} {
		s := byID[id]
		if s.Error == "" || s.Capabilities == nil || len(s.Capabilities) != 0 {
			t.Errorf("%s = %+v, want listed with error", id, s)
		}
		if _, ok := reg.Get(id); ok {
			t.Errorf("%s registered despite load error", id)
		}
	}
	if !strings.Contains(byID["plugin-corrupt"].Error, "语法错误") || !byID["plugin-corrupt"].Enabled || byID["plugin-corrupt"].InstalledAt != 7 {
		t.Errorf("corrupt = %+v", byID["plugin-corrupt"])
	}
	if !strings.Contains(byID["plugin-badjson"].Error, "plugin.json") {
		t.Errorf("badjson = %+v", byID["plugin-badjson"])
	}
	if !strings.Contains(byID["plugin-renamed"].Error, "plugin-something-else") {
		t.Errorf("renamed = %+v", byID["plugin-renamed"])
	}
	if !strings.Contains(byID["plugin-nocode"].Error, "index.js") {
		t.Errorf("nocode = %+v", byID["plugin-nocode"])
	}
	if got := reg.Searchers(); !reflect.DeepEqual(got, []string{"plugin-good-one"}) {
		t.Errorf("registry searchers = %v", got)
	}
	if len(sink.all()) < 4 {
		t.Errorf("load failures not logged: %q", sink.all())
	}

	// Status JSON 字段名与规格一致；失败的插件 capabilities 为 []。
	b, err := json.Marshal(byID["plugin-corrupt"])
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	_ = json.Unmarshal(b, &raw)
	for _, k := range []string{"id", "name", "enabled", "capabilities", "origin", "installed_at", "error"} {
		if _, ok := raw[k]; !ok {
			t.Errorf("status JSON missing %q: %s", k, b)
		}
	}
	if string(mustJSON(t, raw["capabilities"])) != "[]" {
		t.Errorf("capabilities = %v", raw["capabilities"])
	}

	// 重新安装损坏的插件即修复，并保留其启用状态；plugin.json 损坏时默认启用。
	st, err := m.Install(context.Background(), `module.exports = { platform: "corrupt", search: () => ({ data: [] }) };`, "file")
	if err != nil || st.ID != "plugin-corrupt" || st.Error != "" || !st.Enabled {
		t.Fatalf("repair = %+v, %v", st, err)
	}
	if _, ok := reg.Searcher("plugin-corrupt"); !ok {
		t.Fatal("repaired plugin not registered")
	}
	st, err = m.Install(context.Background(), `module.exports = { platform: "badjson", search: () => ({ data: [] }) };`, "file")
	if err != nil || !st.Enabled {
		t.Fatalf("repair badjson = %+v, %v", st, err)
	}

	// LoadAll 再次执行会替换而不是叠加。
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if len(m.List()) != 6 {
		t.Fatalf("second LoadAll = %+v", m.List())
	}
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestManagerRejectsPathEscapes(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "plugins")
	victim := filepath.Join(root, "victim")
	if err := os.MkdirAll(filepath.Join(victim, "plugin-x"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, dir, provider.NewRegistry())
	for _, id := range []string{"", "..", "../victim", `..\victim`, "plugin-../../victim", "plugin-ab/../../victim", "PLUGIN-AB", "plugin-ab ", "/abs", `C:\x`} {
		if err := m.Remove(id); !errors.Is(err, ErrNotFound) {
			t.Errorf("Remove(%q) = %v", id, err)
		}
		if _, err := m.SetEnabled(id, true); !errors.Is(err, ErrNotFound) {
			t.Errorf("SetEnabled(%q) = %v", id, err)
		}
	}
	if _, err := os.Stat(filepath.Join(victim, "plugin-x")); err != nil {
		t.Fatalf("victim touched: %v", err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rejected calls created the plugin dir: %v", err)
	}
}

func TestInstallFromURL(t *testing.T) {
	code := `module.exports = { platform: "Remote", version: "3", search: () => ({ data: [] }) };`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/remote.js":
			_, _ = io.WriteString(w, code)
		case "/huge.js":
			_, _ = io.WriteString(w, strings.Repeat(" ", MaxCodeSize+1))
		case "/moved.js":
			http.Redirect(w, r, "/remote.js", http.StatusFound)
		case "/private.js":
			http.Redirect(w, r, "http://192.168.1.1/x.js", http.StatusFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	reg := provider.NewRegistry()
	m := newTestManager(t, t.TempDir(), reg)
	base := hostURL(t, srv, "cdn.demo.test")

	st, err := m.InstallFromURL(context.Background(), base+"/moved.js")
	if err != nil {
		t.Fatal(err)
	}
	if st.ID != "plugin-remote" || st.Version != "3" || st.Origin != base+"/moved.js" || !st.Enabled {
		t.Fatalf("status = %+v", st)
	}
	if _, ok := reg.Searcher("plugin-remote"); !ok {
		t.Fatal("not registered")
	}
	for name, raw := range map[string]string{
		"too large":  base + "/huge.js",
		"404":        base + "/missing.js",
		"private":    base + "/private.js",
		"not http":   "file:///C:/plugin.js",
		"ftp":        "ftp://cdn.demo.test/a.js",
		"no host":    "http:///a.js",
		"garbage":    "::not a url",
		"unresolved": "http://unknown.test/a.js",
	} {
		if _, err := m.InstallFromURL(context.Background(), raw); err == nil {
			t.Errorf("%s: installed", name)
		}
	}

	// 默认 netguard 规则下不能从本机地址安装。
	m.opts.guard = netguard.New()
	if _, err := m.InstallFromURL(context.Background(), srv.URL+"/remote.js"); err == nil || !errors.Is(err, netguard.ErrBlocked) {
		t.Fatalf("loopback install = %v", err)
	}
}

func TestManagerWithoutRegistry(t *testing.T) {
	m := newTestManager(t, t.TempDir(), nil)
	st, err := m.Install(context.Background(), `module.exports = { platform: "Solo", search: () => ({ data: [] }) };`, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.SetEnabled(st.ID, false); err != nil {
		t.Fatal(err)
	}
	if got, ok := m.Get(st.ID); !ok || got.Enabled || got.Origin != "" {
		t.Fatalf("Get = %+v, %v", got, ok)
	}
	if err := m.Remove(st.ID); err != nil {
		t.Fatal(err)
	}
	m.SetAppVersion("1.0")
}

// 启动时 LoadAll 在开始监听之前同步执行：一个加载卡住的插件只能让它自己失败，
// 不能让应用一直起不来。
func TestLoadAllDoesNotWaitForHungPlugin(t *testing.T) {
	dir := t.TempDir()
	for id, platform := range map[string]string{"plugin-good-one": "Good One", "plugin-hung": "Hung"} {
		if err := os.MkdirAll(filepath.Join(dir, id), 0o755); err != nil {
			t.Fatal(err)
		}
		code := `module.exports = { platform: "` + platform + `", search: () => ({ data: [] }) };`
		if err := os.WriteFile(filepath.Join(dir, id, codeFile), []byte(code), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin-hung", recordFile), []byte(`{"enabled": false, "origin": "file", "installed_at": 9}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := provider.NewRegistry()
	m := newTestManager(t, dir, reg)
	m.opts.loadTimeout = 50 * time.Millisecond
	m.opts.stuckGrace = 50 * time.Millisecond
	m.opts.loadSlack = 50 * time.Millisecond
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	m.loadOne = func(ctx context.Context, id string, opts options) *entry {
		if id == "plugin-hung" {
			<-release
			return &entry{id: id, err: "late"}
		}
		return m.loadEntry(ctx, id, opts)
	}

	start := time.Now()
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("LoadAll waited %v for a hung plugin", elapsed)
	}
	hung, ok := m.Get("plugin-hung")
	if !ok || hung.Error != errLoadTimeout || hung.Enabled || hung.InstalledAt != 9 || len(hung.Capabilities) != 0 {
		t.Fatalf("hung plugin = %+v, want listed as timed out with its saved record", hung)
	}
	if _, ok := reg.Get("plugin-hung"); ok {
		t.Fatal("timed-out plugin registered")
	}
	if good, _ := m.Get("plugin-good-one"); good.Error != "" || !good.Enabled {
		t.Fatalf("good plugin = %+v", good)
	}
	if _, ok := reg.Searcher("plugin-good-one"); !ok {
		t.Fatal("good plugin not registered")
	}
}

// 插件 ID 只保留 ASCII 字母数字："猫耳FM" 与 "蜻蜓FM" 都是 plugin-fm。另一个
// platform 恰好得到同一 ID 时不能当作升级把已安装的插件静默替换掉。
func TestInstallRefusesDifferentPlatformWithSameID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	reg := provider.NewRegistry()
	m := newTestManager(t, dir, reg)
	code := func(platform, version string) string {
		return `module.exports = { platform: "` + platform + `", version: "` + version + `", search: () => ({ data: [] }) };`
	}
	first, err := m.Install(context.Background(), code("猫耳FM", "1"), "file")
	if err != nil || first.ID != "plugin-fm" {
		t.Fatalf("first install = %+v, %v", first, err)
	}
	original, err := os.ReadFile(filepath.Join(dir, "plugin-fm", codeFile))
	if err != nil {
		t.Fatal(err)
	}
	refused := func(stage string) {
		t.Helper()
		_, err := m.Install(context.Background(), code("蜻蜓FM", "1"), "file")
		if err == nil || !strings.Contains(err.Error(), "猫耳FM") || !strings.Contains(err.Error(), "plugin-fm") {
			t.Fatalf("%s: installing another platform with the same ID = %v, want refused", stage, err)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "plugin-fm", codeFile)); string(b) != string(original) {
			t.Fatalf("%s: the installed plugin's code was replaced", stage)
		}
		if list := m.List(); len(list) != 1 || list[0].Name != "猫耳FM" {
			t.Fatalf("%s: List = %+v", stage, list)
		}
	}
	refused("same session")
	if rec := readRec(t, dir, "plugin-fm"); rec.Platform != "猫耳FM" {
		t.Fatalf("record = %+v, want the platform saved", rec)
	}

	// 重启后同样识别；同一 platform 再次安装仍是升级。
	m = newTestManager(t, dir, reg)
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	refused("after restart")
	up, err := m.Install(context.Background(), code("猫耳FM", "2"), "file")
	if err != nil || up.ID != "plugin-fm" || up.Version != "2" || up.Name != "猫耳FM" {
		t.Fatalf("upgrade = %+v, %v", up, err)
	}
	original, _ = os.ReadFile(filepath.Join(dir, "plugin-fm", codeFile))

	// 已安装的代码坏了、加载失败时，仍按记录的 platform 判断。
	if err := os.WriteFile(filepath.Join(dir, "plugin-fm", codeFile), []byte("module.exports = ;"), 0o644); err != nil {
		t.Fatal(err)
	}
	original = []byte("module.exports = ;")
	m = newTestManager(t, dir, reg)
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.Get("plugin-fm"); st.Error == "" {
		t.Fatalf("broken plugin loaded: %+v", st)
	}
	if _, err := m.Install(context.Background(), code("蜻蜓FM", "1"), "file"); err == nil || !strings.Contains(err.Error(), "猫耳FM") {
		t.Fatalf("install over a broken plugin of another platform = %v, want refused", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "plugin-fm", codeFile)); string(b) != string(original) {
		t.Fatal("the broken plugin's code was replaced")
	}
	if st, err := m.Install(context.Background(), code("猫耳FM", "3"), "file"); err != nil || st.Error != "" || st.Version != "3" {
		t.Fatalf("reinstalling the same platform over its broken copy = %+v, %v", st, err)
	}
}
