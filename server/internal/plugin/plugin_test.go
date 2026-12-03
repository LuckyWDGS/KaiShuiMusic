package plugin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
	"github.com/dlclark/regexp2/v2"
)

func TestDemoPluginAgainstAPI(t *testing.T) {
	api := newDemoAPI(t)
	p := mustLoad(t, demoCode(t, hostURL(t, api.srv, "api.demo.test"), "1.2.0"), testOptions(t))

	if p.id != "plugin-demo" {
		t.Fatalf("id = %q", p.id)
	}
	info := p.providerValue().Info()
	want := provider.Info{
		ID: "plugin-demo", Name: "开水演示 Demo", Version: "1.2.0", Author: "KaiShui",
		Homepage: "https://example.com/demo.js", Kind: "plugin",
		Capabilities: []string{provider.CapSearch, provider.CapStream, provider.CapLyric},
	}
	if !reflect.DeepEqual(info, want) {
		t.Fatalf("Info = %+v\nwant %+v", info, want)
	}
	if p.description != "测试用插件" {
		t.Fatalf("description = %q", p.description)
	}

	prov := p.providerValue()
	searcher := prov.(provider.Searcher)
	res, err := searcher.Search(context.Background(), "周杰伦", 1, provider.SearchMusic)
	if err != nil {
		t.Fatal(err)
	}
	if res.End || len(res.Tracks) != 2 {
		t.Fatalf("page 1 = %+v", res)
	}
	first := res.Tracks[0]
	if first.ID != "1001" || first.Provider != "plugin-demo" || first.Title != "晴天" || first.Artist != "周杰伦" ||
		first.Album != "叶惠美" || first.Cover != "https://img.example/1001.jpg" || first.Duration != 270 {
		t.Fatalf("first track = %+v", first)
	}
	var item map[string]any
	if err := json.Unmarshal([]byte(first.Ext[ExtItem]), &item); err != nil {
		t.Fatalf("Ext item: %v", err)
	}
	if item["id"] != float64(1001) || item["hash"] != "h-1001" || item["vip"] != false {
		t.Fatalf("Ext item = %v", item)
	}
	second := res.Tracks[1]
	if second.Artist != "周杰伦/Guest" || second.Album != "" || second.Duration != 0 {
		t.Fatalf("second track = %+v", second)
	}
	api.mu.Lock()
	hdr := api.lastHdr
	api.mu.Unlock()
	if hdr.Get("Accept") != "application/json, text/plain, */*" {
		t.Fatalf("default Accept header = %q", hdr.Get("Accept"))
	}

	res, err = searcher.Search(context.Background(), "周杰伦", 2, provider.SearchMusic)
	if err != nil {
		t.Fatal(err)
	}
	if !res.End || len(res.Tracks) != 1 || res.Tracks[0].ID != "1003" {
		t.Fatalf("page 2 = %+v", res)
	}

	st, err := prov.(provider.Streamer).Stream(context.Background(), first, provider.QualityStandard)
	if err != nil {
		t.Fatal(err)
	}
	if st.URL != "https://cdn.example/1001.mp3" {
		t.Fatalf("stream url = %q", st.URL)
	}
	wantHdr := http.Header{
		"Referer":      {hostURL(t, api.srv, "api.demo.test") + "/"},
		"X-Play-Token": {"tok-1001"},
		"User-Agent":   {"KaiShuiTest/Player"},
	}
	if !reflect.DeepEqual(st.Header, wantHdr) {
		t.Fatalf("stream header = %v\nwant %v", st.Header, wantHdr)
	}
	api.mu.Lock()
	body := api.lastURL
	api.mu.Unlock()
	if body["id"] != float64(1001) || body["hash"] != "h-1001" || body["quality"] != "standard" {
		t.Fatalf("song/url body = %v", body)
	}

	ly, err := prov.(provider.Lyricist).Lyric(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	if ly.LRC != "[00:01.00]1001" || ly.Translation != "[00:01.00]译" {
		t.Fatalf("lyric = %+v", ly)
	}
	api.mu.Lock()
	form := api.lastLyric
	api.mu.Unlock()
	if form.Get("id") != "1001" || form.Get("fmt") != "lrc" {
		t.Fatalf("lyric form = %v", form)
	}
}

func TestExtRoundTrip(t *testing.T) {
	api := newDemoAPI(t)
	p := mustLoad(t, demoCode(t, hostURL(t, api.srv, "api.demo.test"), "1.0.0"), testOptions(t))
	res, err := p.search(context.Background(), "x", 1, provider.SearchMusic)
	if err != nil {
		t.Fatal(err)
	}
	track := res.Tracks[0]

	lastBody := func() map[string]any {
		api.mu.Lock()
		defer api.mu.Unlock()
		return api.lastURL
	}
	cases := []struct {
		name     string
		ext      map[string]string
		wantID   any
		wantHash any
	}{
		{"original ext", track.Ext, float64(1001), "h-1001"},
		{"no ext", nil, "1001", nil},
		{"corrupt ext", map[string]string{ExtItem: "{not json"}, "1001", nil},
		{"ext of another song", map[string]string{ExtItem: `{"id":9999,"hash":"h-9999"}`}, "1001", nil},
		{"ext not an object", map[string]string{ExtItem: `[1001]`}, "1001", nil},
		{"string id matches", map[string]string{ExtItem: `{"id":"1001","hash":"h-s"}`}, "1001", "h-s"},
	}
	for _, c := range cases {
		tr := track
		tr.Ext = c.ext
		if _, err := p.stream(context.Background(), tr, ""); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		body := lastBody()
		if body["id"] != c.wantID || body["hash"] != c.wantHash || body["quality"] != "standard" {
			t.Errorf("%s: body = %v", c.name, body)
		}
	}
}

func TestTrackMapping(t *testing.T) {
	big := strings.Repeat("x", maxItemJSON)
	code := `module.exports = {
		platform: "Mapping",
		search: function () {
			return { isEnd: false, data: [
				{ id: 123, title: "Int", artist: "A", duration: 215.5, extra: { nested: [1, 2] } },
				{ id: 1.5, title: 42, artist: "B", album: "Al", artwork: "https://c/x.jpg", duration: "180" },
				{ id: "abc", title: "Str", artist: "C", duration: 0.4 },
				{ id: "big", title: "T", artist: "D", duration: 90000 },
				{ title: "no id" },
				{ id: "", title: "empty id" },
				{ id: true, title: "bool id" },
				null,
				"junk",
				{ id: 7, title: "Large", artist: "E", album: "F", artwork: "G", duration: 60, payload: "` + big + `" }
			] };
		}
	};`
	p := mustLoad(t, code, testOptions(t))
	res, err := p.search(context.Background(), "q", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if res.End {
		t.Fatal("End = true with isEnd false")
	}
	type row struct {
		ID, Title, Artist, Album, Cover string
		Duration                        int
	}
	var got []row
	for _, tr := range res.Tracks {
		got = append(got, row{tr.ID, tr.Title, tr.Artist, tr.Album, tr.Cover, tr.Duration})
	}
	want := []row{
		{"123", "Int", "A", "", "", 216},
		{"1.5", "42", "B", "Al", "https://c/x.jpg", 180},
		{"abc", "Str", "C", "", "", 0},
		{"big", "T", "D", "", "", 0},
		{"7", "Large", "E", "F", "G", 60},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tracks = %+v\nwant %+v", got, want)
	}
	if ext := res.Tracks[0].Ext[ExtItem]; ext != `{"id":123,"title":"Int","artist":"A","duration":215.5,"extra":{"nested":[1,2]}}` {
		t.Fatalf("Ext item = %s", ext)
	}
	large := res.Tracks[4].Ext[ExtItem]
	var m map[string]any
	if err := json.Unmarshal([]byte(large), &m); err != nil {
		t.Fatal(err)
	}
	if len(large) > maxItemJSON || m["payload"] != nil || m["id"] != float64(7) || m["title"] != "Large" || m["duration"] != float64(60) || len(m) != 6 {
		t.Fatalf("large Ext item = %s", large)
	}

	// 空结果视为最后一页；只支持 music 搜索。
	empty := mustLoad(t, `module.exports = { platform: "Empty", search: () => ({ data: [] }) };`, testOptions(t))
	if res, err := empty.search(context.Background(), "q", 1, provider.SearchMusic); err != nil || !res.End || len(res.Tracks) != 0 {
		t.Fatalf("empty search = %+v, %v", res, err)
	}
	if _, err := empty.search(context.Background(), "q", 1, provider.SearchAlbum); !errors.Is(err, provider.ErrUnsupported) {
		t.Fatalf("album search err = %v", err)
	}
	bad := mustLoad(t, `module.exports = { platform: "Bad", search: () => ({ data: 5 }) };`, testOptions(t))
	if _, err := bad.search(context.Background(), "q", 1, provider.SearchMusic); err == nil {
		t.Fatal("non-array data accepted")
	}
}

func TestModuleFormats(t *testing.T) {
	for name, code := range map[string]string{
		"module.exports": `module.exports = { platform: "Fmt", search: function () { return { isEnd: true, data: [{ id: 1, title: "t", artist: "a" }] }; } };`,
		"exports.x":      `exports.platform = "Fmt"; exports.search = async () => ({ isEnd: true, data: [{ id: 1, title: "t", artist: "a" }] });`,
		"exports.default": `"use strict";
Object.defineProperty(exports, "__esModule", { value: true });
class Plugin { constructor() { this.platform = "Fmt"; } async search() { return { isEnd: true, data: [{ id: 1, title: "t", artist: "a" }] }; } }
exports.default = { platform: "Fmt", search: (...args) => new Plugin().search(...args) };`,
		"this is exports": `this.platform = "Fmt"; this.search = () => ({ isEnd: true, data: [{ id: 1, title: "t", artist: "a" }] });`,
		"bom":             "\uFEFFmodule.exports = { platform: 'Fmt', search: () => ({ isEnd: true, data: [{ id: 1, title: 't', artist: 'a' }] }) };",
	} {
		p, err := load(context.Background(), code, testOptions(t), "")
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		res, err := p.search(context.Background(), "q", 1, provider.SearchMusic)
		if err != nil || len(res.Tracks) != 1 || res.Tracks[0].ID != "1" {
			t.Errorf("%s: search = %+v, %v", name, res, err)
		}
		if p.id != "plugin-fmt" {
			t.Errorf("%s: id = %s", name, p.id)
		}
	}
}

func TestLoadValidation(t *testing.T) {
	for name, c := range map[string]struct{ code, want string }{
		"empty":            {"  \n", "插件代码为空"},
		"syntax":           {"module.exports = {", "语法错误"},
		"no platform":      {`module.exports = { search() {} };`, "platform"},
		"blank platform":   {`module.exports = { platform: "  ", search() {} };`, "platform"},
		"numeric platform": {`module.exports = { platform: 42, search() {} };`, "platform"},
		"no functions":     {`module.exports = { platform: "x", getLyric() {} };`, "search 与 getMediaSource"},
		"not a function":   {`module.exports = { platform: "x", search: "nope" };`, "search 与 getMediaSource"},
		"exports null":     {`module.exports = null;`, "没有导出对象"},
		"bad hosts":        {`module.exports = { platform: "x", search() {}, hosts: 42 };`, "hosts"},
		"throws":           {`throw new Error("boom at load");`, "boom at load"},
		"unknown module":   {`const cheerio = require("cheerio"); module.exports = { platform: "x", search() {} };`, "插件运行时不提供模块 cheerio"},
		"timer at load":    {`setTimeout(() => {}, 1); module.exports = { platform: "x", search() {} };`, "setTimeout"},
		"invalid utf8":     {"module.exports = { platform: \"\xff\", search() {} };", "UTF-8"},
		"too large":        {strings.Repeat(" ", MaxCodeSize+1), "超过"},
	} {
		_, err := load(context.Background(), c.code, testOptions(t), "")
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want containing %q", name, err, c.want)
		}
	}
}

func TestRuntimeGlobals(t *testing.T) {
	sink := &logSink{}
	opts := testOptions(t)
	opts.logf = sink.logf
	opts.appVersion = "9.9.9"
	code := `
const axios = require("axios");
console.log("loaded", { a: 1 });
module.exports = {
	platform: "Globals",
	search: function () {
		const long = "长".repeat(600);
		console.warn(long);
		console.error(new Error("bad thing"));
		console.info("line1\nline2");
		const vars = env.getUserVariables();
		return { isEnd: true, data: [{
			id: [typeof setTimeout, typeof setInterval, typeof fetch, typeof process, typeof require, typeof module].join(","),
			title: [env.appVersion, env.os, env.lang, JSON.stringify(vars)].join("|"),
			artist: String(axios.default === axios && typeof axios.get === "function" && typeof axios.post === "function" &&
				typeof axios.request === "function" && typeof axios.create === "function" && require("axios") === axios),
		}] };
	}
};`
	p := mustLoad(t, code, opts)
	res, err := p.search(context.Background(), "q", 1, provider.SearchMusic)
	if err != nil {
		t.Fatal(err)
	}
	tr := res.Tracks[0]
	if tr.ID != "undefined,undefined,undefined,undefined,function,object" {
		t.Errorf("globals = %s", tr.ID)
	}
	if tr.Title != "9.9.9|kaishui|zh-CN|{}" || tr.Artist != "true" {
		t.Errorf("env = %s, axios = %s", tr.Title, tr.Artist)
	}
	lines := sink.all()
	if len(lines) != 4 {
		t.Fatalf("log lines = %q", lines)
	}
	if lines[0] != `[plugin test] loaded {"a":1}` {
		t.Errorf("load log = %q", lines[0])
	}
	wantWarn := "[plugin plugin-globals] warn: " + strings.Repeat("长", maxLogLine) + "…"
	if lines[1] != wantWarn {
		t.Errorf("warn log not truncated to %d chars: %q", maxLogLine, lines[1])
	}
	if lines[2] != "[plugin plugin-globals] error: Error: bad thing" || lines[3] != "[plugin plugin-globals] line1 line2" {
		t.Errorf("logs = %q", lines[2:])
	}
}

func TestLogFloodCapped(t *testing.T) {
	sink := &logSink{}
	opts := testOptions(t)
	opts.logf = sink.logf
	p := mustLoad(t, `module.exports = { platform: "Flood", search() { for (let i = 0; i < 1000; i++) console.log(i); return { data: [] }; } };`, opts)
	if _, err := p.search(context.Background(), "q", 1, provider.SearchMusic); err != nil {
		t.Fatal(err)
	}
	if n := len(sink.all()); n != maxLogsPerCall+1 {
		t.Fatalf("log lines = %d, want %d", n, maxLogsPerCall+1)
	}
}

func TestPromiseResults(t *testing.T) {
	code := `module.exports = {
		platform: "Promises",
		search: async function (q) {
			switch (q) {
			case "value": return { isEnd: true, data: [{ id: 1, title: "v", artist: "a" }] };
			case "chain": return Promise.resolve(1).then(n => n + 1).then(n => ({ isEnd: true, data: [{ id: n, title: "c", artist: "a" }] }));
			case "reject": throw new Error("upstream said no");
			case "reject-string": return Promise.reject("plain reason");
			case "reject-object": return Promise.reject({ code: 7 });
			case "pending": return new Promise(function () {});
			case "timer": return new Promise(resolve => setTimeout(resolve, 10));
			case "sync-throw": return notDefined.x;
			}
		},
		getMediaSource: function (item) {
			if (item.id === "sync") throw new TypeError("sync failure");
			return { url: "https://cdn.example/" + item.id + ".mp3" };
		}
	};`
	p := mustLoad(t, code, testOptions(t))
	ctx := context.Background()
	if res, err := p.search(ctx, "value", 1, provider.SearchMusic); err != nil || res.Tracks[0].ID != "1" {
		t.Fatalf("value: %+v, %v", res, err)
	}
	if res, err := p.search(ctx, "chain", 1, provider.SearchMusic); err != nil || res.Tracks[0].ID != "2" {
		t.Fatalf("chain: %+v, %v", res, err)
	}
	for q, want := range map[string]string{
		"reject":        "upstream said no",
		"reject-string": "plain reason",
		"reject-object": `{"code":7}`,
		"pending":       "定时器",
		"timer":         "setTimeout is not defined",
		"sync-throw":    "notDefined is not defined",
	} {
		_, err := p.search(ctx, q, 1, provider.SearchMusic)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want containing %q", q, err, want)
		}
	}
	if _, err := p.stream(ctx, provider.Track{ID: "sync"}, ""); err == nil || !strings.Contains(err.Error(), "sync failure") {
		t.Errorf("sync throw: %v", err)
	}
	if st, err := p.stream(ctx, provider.Track{ID: "ok"}, ""); err != nil || st.URL != "https://cdn.example/ok.mp3" {
		t.Errorf("stream after errors = %+v, %v", st, err)
	}
}

const loopPlugin = `module.exports = {
	platform: "Looper",
	search: async function (q) {
		if (q === "loop") { while (true) {} }
		if (q === "recurse") { const f = n => f(n + 1) + 1; return f(0); }
		if (q === "busy") { const end = Date.now() + 3; while (Date.now() < end) {} }
		return { isEnd: true, data: [{ id: q, title: "t", artist: "a" }] };
	}
};`

func TestInfiniteLoopInterrupted(t *testing.T) {
	opts := testOptions(t)
	opts.callTimeout = 200 * time.Millisecond
	p := mustLoad(t, loopPlugin, opts)

	start := time.Now()
	_, err := p.search(context.Background(), "loop", 1, provider.SearchMusic)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("loop err = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("interrupt took %v", elapsed)
	}
	// 下一次调用不受上一次中断影响。
	res, err := p.search(context.Background(), "after", 1, provider.SearchMusic)
	if err != nil || res.Tracks[0].ID != "after" {
		t.Fatalf("call after interrupt = %+v, %v", res, err)
	}

	_, err = p.search(context.Background(), "recurse", 1, provider.SearchMusic)
	if err == nil || !strings.Contains(err.Error(), "调用栈") {
		t.Fatalf("recursion err = %v", err)
	}
	if _, err := p.search(context.Background(), "again", 1, provider.SearchMusic); err != nil {
		t.Fatalf("call after stack overflow: %v", err)
	}

	// 调用方取消 context 同样中断 VM。
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err = p.search(ctx, "loop", 1, provider.SearchMusic)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled loop err = %v", err)
	}
	if _, err := p.search(context.Background(), "again", 1, provider.SearchMusic); err != nil {
		t.Fatalf("call after cancel: %v", err)
	}
}

func TestInterruptDoesNotLeak(t *testing.T) {
	opts := testOptions(t)
	p := mustLoad(t, loopPlugin, opts)
	// 调用在超时附近结束：中断可能在函数返回的同时触发，绝不能遗留到下一次调用。
	for i := 0; i < 60; i++ {
		p.opts.callTimeout = time.Duration(1+i%5) * time.Millisecond
		_, _ = p.search(context.Background(), "busy", 1, provider.SearchMusic)
	}
	p.opts.callTimeout = 5 * time.Second
	for i := 0; i < 20; i++ {
		if _, err := p.search(context.Background(), "ok", 1, provider.SearchMusic); err != nil {
			t.Fatalf("call %d after near-timeout calls: %v", i, err)
		}
	}
}

func TestLoadTimeout(t *testing.T) {
	opts := testOptions(t)
	opts.loadTimeout = 150 * time.Millisecond
	start := time.Now()
	_, err := load(context.Background(), `while (true) {} module.exports = { platform: "x", search() {} };`, opts, "")
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "加载") {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("load timeout not enforced")
	}
}

func TestCallTimeoutCancelsHTTP(t *testing.T) {
	cancelled := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			cancelled <- struct{}{}
		case <-time.After(10 * time.Second):
		}
	}))
	defer srv.Close()
	opts := testOptions(t)
	opts.callTimeout = 300 * time.Millisecond
	p := mustLoad(t, `const axios = require("axios");
module.exports = { platform: "Slow", search: async function () {
	try { await axios.get("`+hostURL(t, srv, "api.demo.test")+`/slow"); } catch (e) { /* 吞掉错误继续跑 */ }
	return { isEnd: true, data: [{ id: 1, title: "late", artist: "a" }] };
} };`, opts)
	start := time.Now()
	_, err := p.search(context.Background(), "q", 1, provider.SearchMusic)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("in-flight request not cancelled")
	}
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("server never saw the request cancelled")
	}
}

func TestStreamResults(t *testing.T) {
	code := `module.exports = {
		platform: "Streams",
		getMediaSource: function (item) {
			switch (item.id) {
			case "file": return { url: "file:///C:/Windows/win.ini" };
			case "js": return { url: "javascript:alert(1)" };
			case "ftp": return { url: "ftp://cdn.example/a.mp3" };
			case "relative": return { url: "//cdn.example/a.mp3" };
			case "nohost": return { url: "http:///a.mp3" };
			case "empty": return { url: "" };
			case "null": return null;
			case "headers": return {
				url: "HTTPS://cdn.example/a.mp3?sig=1",
				userAgent: "UA/1",
				headers: {
					"user-agent": "ignored by userAgent", referer: "https://ref.example/", Origin: "https://ref.example",
					Cookie: "a=1", authorization: "Bearer t", "X-Custom": 5, "x-flag": true,
					Host: "evil", Range: "bytes=0-1", Connection: "close", "Accept-Encoding": "gzip",
					"Content-Type": "text/plain", "Bad Header": "v", "X-Injected": "a\r\nSet-Cookie: x=1",
					"X-": "bare prefix", "X-Obj": { a: 1 }
				}
			};
			}
			return { url: "http://cdn.example/" + item.id + ".mp3" };
		}
	};`
	p := mustLoad(t, code, testOptions(t))
	if _, ok := p.providerValue().(provider.Searcher); ok {
		t.Fatal("stream-only plugin reported as searcher")
	}
	for _, id := range []string{"file", "js", "ftp", "relative", "nohost", "empty", "null"} {
		if st, err := p.stream(context.Background(), provider.Track{ID: id}, ""); err == nil {
			t.Errorf("%s: accepted %+v", id, st)
		}
	}
	st, err := p.stream(context.Background(), provider.Track{ID: "headers"}, "")
	if err != nil {
		t.Fatal(err)
	}
	want := http.Header{
		"User-Agent":    {"UA/1"},
		"Referer":       {"https://ref.example/"},
		"Origin":        {"https://ref.example"},
		"Cookie":        {"a=1"},
		"Authorization": {"Bearer t"},
		"X-Custom":      {"5"},
		"X-Flag":        {"true"},
	}
	if st.URL != "HTTPS://cdn.example/a.mp3?sig=1" || !reflect.DeepEqual(st.Header, want) {
		t.Fatalf("stream = %q %v\nwant headers %v", st.URL, st.Header, want)
	}
	if st, err := p.stream(context.Background(), provider.Track{ID: "ok"}, provider.QualityHigh); err != nil || st.URL != "http://cdn.example/ok.mp3" {
		t.Fatalf("plain stream = %+v, %v", st, err)
	}
}

func TestCapabilitiesAndRegistry(t *testing.T) {
	reg := provider.NewRegistry()
	for _, c := range []struct {
		code                  string
		search, stream, lyric bool
		caps                  []string
	}{
		{`module.exports = { platform: "S only", search() {} };`, true, false, false, []string{"search"}},
		{`module.exports = { platform: "T only", getMediaSource() {} };`, false, true, false, []string{"stream"}},
		{`module.exports = { platform: "S T", search() {}, getMediaSource() {} };`, true, true, false, []string{"search", "stream"}},
		{`module.exports = { platform: "S L", search() {}, getLyric() {} };`, true, false, true, []string{"search", "lyric"}},
		{`module.exports = { platform: "T L", getMediaSource() {}, getLyric() {} };`, false, true, true, []string{"stream", "lyric"}},
		{`module.exports = { platform: "S T L", search() {}, getMediaSource() {}, getLyric() {} };`, true, true, true, []string{"search", "stream", "lyric"}},
	} {
		p := mustLoad(t, c.code, testOptions(t))
		prov := p.providerValue()
		if err := reg.Put(prov); err != nil {
			t.Fatal(err)
		}
		id := prov.Info().ID
		_, s := reg.Searcher(id)
		_, st := reg.Streamer(id)
		_, l := reg.Lyricist(id)
		if s != c.search || st != c.stream || l != c.lyric || !reflect.DeepEqual(prov.Info().Capabilities, c.caps) {
			t.Errorf("%s: search=%v stream=%v lyric=%v caps=%v", id, s, st, l, prov.Info().Capabilities)
		}
		// Info 返回副本，调用方修改不影响插件。
		prov.Info().Capabilities[0] = "mutated"
		if prov.Info().Capabilities[0] == "mutated" {
			t.Errorf("%s: Info shares its capability slice", id)
		}
	}
	if got := reg.SearchStreamers(); !reflect.DeepEqual(got, []string{"plugin-s-t", "plugin-s-t-l"}) {
		t.Fatalf("SearchStreamers = %v", got)
	}
}

func TestConcurrentCallsAreSerialized(t *testing.T) {
	p := mustLoad(t, `let active = 0, maxActive = 0;
module.exports = { platform: "Serial", search: async function (q) {
	active++; maxActive = Math.max(maxActive, active);
	let x = 0; for (let i = 0; i < 20000; i++) x += i;
	active--;
	return { isEnd: true, data: [{ id: q, title: String(maxActive), artist: "a" }] };
} };`, testOptions(t))
	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := p.search(context.Background(), "q", 1, provider.SearchMusic)
			if err == nil && res.Tracks[0].Title != "1" {
				err = errors.New("calls overlapped: " + res.Tracks[0].Title)
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestIDFor(t *testing.T) {
	hash := func(s string) string { return IDFor(s)[len(idPrefix):] }
	for in, want := range map[string]string{
		"QQ音乐":              "plugin-qq",
		"Kuwo--Music_v2":    "plugin-kuwo-music-v2",
		"  Hello, World!! ": "plugin-hello-world",
		"开水演示 Demo":         "plugin-demo",
		"ABC":               "plugin-abc",
	} {
		if got := IDFor(in); got != want {
			t.Errorf("IDFor(%q) = %q, want %q", in, got, want)
		}
	}
	// 短于 2 个字符时用 sha256 前 10 位；Kelvin 符号等非 ASCII 字母不参与 slug。
	for _, in := range []string{"酷狗音乐", "A音乐", "", "-", "\u212Aw"} {
		got := IDFor(in)
		if len(got) != len(idPrefix)+hashChars || !validID(got) {
			t.Errorf("IDFor(%q) = %q, want hash fallback", in, got)
		}
	}
	if hash("酷狗音乐") == hash("网易云") {
		t.Error("different names share a hash ID")
	}
	sum := sha256.Sum256([]byte("酷狗音乐"))
	if want := "plugin-" + hex.EncodeToString(sum[:])[:10]; IDFor("酷狗音乐") != want {
		t.Errorf("IDFor(酷狗音乐) = %s, want %s", IDFor("酷狗音乐"), want)
	}
	long := IDFor(strings.Repeat("ab ", 40))
	if len(long) > maxIDLen || strings.HasSuffix(long, "-") || !validID(long) {
		t.Errorf("long id = %q (%d)", long, len(long))
	}
	if got := IDFor(strings.Repeat("a", 100)); len(got) != maxIDLen {
		t.Errorf("long id length = %d", len(got))
	}
	for _, bad := range []string{"", "plugin-", "plugin-a", "plugin--ab", "plugin-ab-", "plugin-AB", "plugin-a/b", "plugin-..", "../plugin-ab", "plugin-ab\\c", "x-plugin-ab", "plugin-" + strings.Repeat("a", 42)} {
		if validID(bad) {
			t.Errorf("validID(%q) = true", bad)
		}
	}
}

// getMediaSource 正常结束、只是没给出可用地址时（会员曲目、已下架）返回可识别的
// provider.ErrNoStream，播放链路据此按确定的失败处理；脚本异常和超时不属于这种情况。
func TestStreamWithoutAddressIsNoStream(t *testing.T) {
	code := `module.exports = {
		platform: "NoStream",
		getMediaSource: function (item) {
			switch (item.id) {
			case "null": return null;
			case "empty": return {};
			case "blank": return { url: "  " };
			case "number": return 42;
			case "file": return { url: "file:///C:/a.mp3" };
			case "throw": throw new Error("Request failed with status code 500");
			case "loop": while (true) {}
			}
			// 其余情况返回 undefined
		}
	};`
	opts := testOptions(t)
	opts.callTimeout = 200 * time.Millisecond
	p := mustLoad(t, code, opts)
	ctx := context.Background()
	for _, id := range []string{"null", "empty", "blank", "number", "file", "undefined"} {
		_, err := p.stream(ctx, provider.Track{ID: id}, "")
		if !errors.Is(err, provider.ErrNoStream) {
			t.Errorf("%s: err = %v, want provider.ErrNoStream", id, err)
			continue
		}
		if !strings.HasPrefix(err.Error(), "getMediaSource: ") || strings.Contains(err.Error(), provider.ErrNoStream.Error()) {
			t.Errorf("%s: message = %q, want the user-facing text only", id, err.Error())
		}
	}
	for _, id := range []string{"throw", "loop"} {
		if _, err := p.stream(ctx, provider.Track{ID: id}, ""); err == nil || errors.Is(err, provider.ErrNoStream) {
			t.Errorf("%s: err = %v, must not be ErrNoStream", id, err)
		}
	}
}

// supportedSearchType 声明了却不含 "music" 的插件不做单曲搜索：不注册为 Searcher，
// 也就不会加入歌曲搜索和自动换源。
func TestSupportedSearchType(t *testing.T) {
	for _, c := range []struct {
		name, decl string
		search     bool
	}{
		{"sheet only", `supportedSearchType: ["sheet"],`, false},
		{"album and sheet", `supportedSearchType: ["album", "sheet"],`, false},
		{"empty list", `supportedSearchType: [],`, false},
		{"non-string entries", `supportedSearchType: [1, null, {}, "album"],`, false},
		{"music and sheet", `supportedSearchType: ["music", "sheet"],`, true},
		{"case and spaces", `supportedSearchType: [" Music "],`, true},
		{"absent", ``, true},
		{"null", `supportedSearchType: null,`, true},
		{"not an array", `supportedSearchType: "sheet",`, true},
	} {
		code := `module.exports = { platform: "Types", ` + c.decl + `
			search: () => ({ isEnd: true, data: [{ id: 1, title: "t", artist: "a" }] }),
			getMediaSource: () => ({ url: "https://cdn.example/a.mp3" }) };`
		p := mustLoad(t, code, testOptions(t))
		prov := p.providerValue()
		_, isSearcher := prov.(provider.Searcher)
		caps := prov.Info().Capabilities
		wantCaps := []string{"stream"}
		if c.search {
			wantCaps = []string{"search", "stream"}
		}
		if isSearcher != c.search || !reflect.DeepEqual(caps, wantCaps) {
			t.Errorf("%s: searcher = %v caps = %v, want searcher = %v caps = %v", c.name, isSearcher, caps, c.search, wantCaps)
		}
		if _, ok := prov.(provider.Streamer); !ok {
			t.Errorf("%s: getMediaSource no longer used", c.name)
		}
		reg := provider.NewRegistry()
		if err := reg.Put(prov); err != nil {
			t.Fatal(err)
		}
		if got := len(reg.SearchStreamers()); (got == 1) != c.search {
			t.Errorf("%s: switch candidate = %v, want %v", c.name, got == 1, c.search)
		}
		if !c.search {
			if _, err := p.search(context.Background(), "q", 1, provider.SearchMusic); !errors.Is(err, provider.ErrUnsupported) {
				t.Errorf("%s: search err = %v, want ErrUnsupported", c.name, err)
			}
		}
	}
	// 只能搜歌单又不能取流的插件在本阶段没有可用能力，加载时给出明确提示。
	_, err := load(context.Background(), `module.exports = { platform: "Sheets", supportedSearchType: ["sheet"], search() {} };`, testOptions(t), "")
	if err == nil || !strings.Contains(err.Error(), "不支持单曲搜索") {
		t.Fatalf("sheet-only search plugin: err = %v", err)
	}
}

// 需要回溯的正则在 regexp2 里执行，vm.Interrupt 中断不了；匹配超时后抛出可捕获的
// RangeError，调用不会无限期卡住。
func TestCatastrophicRegexIsBounded(t *testing.T) {
	if regexp2.DefaultMatchTimeout != regexMatchTimeout {
		t.Fatalf("regexp2.DefaultMatchTimeout = %v, want %v", regexp2.DefaultMatchTimeout, regexMatchTimeout)
	}
	code := `module.exports = { platform: "Regex", search: function (q) {
		var name = "finished";
		try { /^(?=a)(a+)+$/.test("a".repeat(40) + "b"); } catch (e) { name = e.name; }
		return { isEnd: true, data: [{ id: name, title: "t", artist: "a" }] };
	} };`
	p := mustLoad(t, code, testOptions(t))
	start := time.Now()
	res, err := p.search(context.Background(), "q", 1, provider.SearchMusic)
	if elapsed := time.Since(start); elapsed > regexMatchTimeout+2*time.Second {
		t.Fatalf("regex ran for %v", elapsed)
	}
	if err != nil || len(res.Tracks) != 1 || res.Tracks[0].ID != "RangeError" {
		t.Fatalf("search = %+v, %v; want a caught RangeError", res, err)
	}
	if p.brokenErr() != nil {
		t.Fatalf("a regex timeout must not mark the plugin broken: %v", p.brokenErr())
	}

	// 加载阶段同理：顶层代码卡在正则里也会在有限时间内失败，启动不会一直等。
	opts := testOptions(t)
	opts.loadTimeout = 150 * time.Millisecond
	start = time.Now()
	_, err = load(context.Background(), `/^(?=a)(a+)+$/.test("a".repeat(40) + "b"); module.exports = { platform: "x", search() {} };`, opts, "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("load err = %v, want timeout", err)
	}
	if elapsed := time.Since(start); elapsed > regexMatchTimeout+2*time.Second {
		t.Fatalf("load ran for %v", elapsed)
	}
}

// 调用超时后仍卡在不响应中断的原生代码里：调用方在宽限期后返回，插件标记为损坏，
// 之后的调用立即失败，而不是排队等锁再报"插件正忙"。
func TestStuckCallMarksPluginBroken(t *testing.T) {
	sink := &logSink{}
	opts := testOptions(t)
	opts.logf = sink.logf
	opts.callTimeout = 100 * time.Millisecond
	opts.stuckGrace = 200 * time.Millisecond
	p := mustLoad(t, loopPlugin, opts)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	start := time.Now()
	err := p.protect(context.Background(), p.opts.callTimeout, "插件调用", func() error {
		<-release // 模拟不检查 vm.Interrupt 的原生调用
		return nil
	})
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("stuck call held the caller for %v", elapsed)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("stuck call err = %v, want timeout", err)
	}
	broken := p.brokenErr()
	if broken == nil || !strings.Contains(broken.Error(), "已停用") {
		t.Fatalf("broken = %v", broken)
	}
	start = time.Now()
	_, err = p.search(context.Background(), "after", 1, provider.SearchMusic)
	if err == nil || errors.Is(err, errBusy) || !strings.Contains(err.Error(), "已停用") {
		t.Fatalf("call after stuck = %v, want the broken error", err)
	}
	if elapsed := time.Since(start); elapsed > 50*time.Millisecond {
		t.Fatalf("call after stuck waited %v", elapsed)
	}
	if s := (&entry{id: p.id, inst: p, rec: record{Enabled: true}}).status(); !strings.Contains(s.Error, "已停用") {
		t.Fatalf("status = %+v, want the plugin reported as failed", s)
	}
	if lines := sink.all(); len(lines) == 0 || !strings.Contains(lines[len(lines)-1], "仍未停止") {
		t.Fatalf("stuck call not logged: %q", lines)
	}

	// 宽限期内结束的调用（正常中断）不标记损坏。
	q := mustLoad(t, loopPlugin, opts)
	if _, err := q.search(context.Background(), "loop", 1, provider.SearchMusic); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("loop err = %v", err)
	}
	if q.brokenErr() != nil {
		t.Fatalf("interrupted loop marked broken: %v", q.brokenErr())
	}
}
