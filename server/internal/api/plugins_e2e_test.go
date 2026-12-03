package api

// End-to-end tests of the plugin system through the public HTTP API: a real
// plugin.Manager running a MusicFree-style goja plugin, a real music.Service
// and library.Store behind api.New, a fake music API the plugin talks to with
// its own axios, and a fake CDN serving a CBR MP3. Every request goes over
// real TCP connections; nothing reaches the internet.
//
// The plugin sandbox and the plugin stream client both refuse loopback
// (netguard), and music.Service reaches the built-in platforms' public APIs.
// Neither package exports a test seam visible to this package (their
// export_test.go files are not compiled into other packages' tests), so
// e2eField reaches the few unexported fields by reflection: the two netguard
// guards (pointed at fake *.e2e.test names resolving to 127.0.0.1) and the
// built-in search/download functions (made to answer "nothing" offline). If
// a field is renamed the tests fail with "e2e hook" in the message.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/audioprobe"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/library"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/music"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/plugin"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/soda"
)

// ---------- fixtures ----------

// e2eMP3 builds an MP3 the way a CDN serves one: an ID3v2.4 tag with a UTF-8
// title frame and padding, then MPEG-1 Layer III joint-stereo frames at a
// constant 64 kbps / 44.1 kHz (208-byte frames) with a pseudo-random payload
// seeded by the title, so every recording has distinct bytes. Like a real CBR
// file without a Xing header, its duration is estimated from its size.
func e2eMP3(title string, seconds int) []byte {
	text := append([]byte{3}, title...) // encoding 3 = UTF-8
	frame := append([]byte("TIT2"), syncsafe(len(text))...)
	frame = append(append(frame, 0, 0), text...)
	body := append(frame, make([]byte, 512)...) // padding
	data := append([]byte{'I', 'D', '3', 4, 0, 0}, syncsafe(len(body))...)
	data = append(data, body...)

	const frameSize = 208 // 1152 * 64000 / (8 * 44100), no padding bit
	frames := (seconds*8000 + frameSize - 1) / frameSize
	seed := uint32(2166136261)
	for _, c := range []byte(title) {
		seed = (seed ^ uint32(c)) * 16777619
	}
	for i := 0; i < frames; i++ {
		start := len(data)
		data = append(data, 0xff, 0xfb, 0x50, 0x44)
		for j := 4; j < frameSize; j++ {
			seed = seed*1664525 + 1013904223
			data = append(data, byte(seed>>24))
		}
		// Keep the Xing/VBRI slot (offset 36) clear so the file reads as CBR.
		copy(data[start+36:start+40], []byte{0, 0, 0, 0})
	}
	return data
}

func syncsafe(n int) []byte {
	return []byte{byte(n >> 21 & 0x7f), byte(n >> 14 & 0x7f), byte(n >> 7 & 0x7f), byte(n & 0x7f)}
}

type e2eTrack struct {
	ID       int
	Name     string
	Singers  []string
	Album    string
	Interval int  // catalog duration in ms; 0 = unknown
	Seconds  int  // real length of the CDN recording; 0 = no audio
	VIP      bool // /song/url returns no address
	Redirect bool // /song/url returns an API address that 302s to the CDN
}

// e2eCatalogs are the fake platforms. "main" and "other" deliberately reuse
// song ID 1001 for different recordings, as numeric IDs of unrelated
// platforms do.
var e2eCatalogs = map[string][]e2eTrack{
	"main": {
		{ID: 1001, Name: "晴天", Singers: []string{"周杰伦"}, Album: "叶惠美", Interval: 180000, Seconds: 180},
		{ID: 1002, Name: "七里香", Singers: []string{"周杰伦"}, Album: "七里香", VIP: true},
		{ID: 1003, Name: "稻香", Singers: []string{"周杰伦"}, Album: "魔杰座", Interval: 200000, Seconds: 200},
		{ID: 1004, Name: "简单爱", Singers: []string{"周杰伦"}, Album: "范特西", Interval: 150000, Seconds: 150},
		{ID: 1005, Name: "告白气球", Singers: []string{"周杰伦"}, Album: "周杰伦的床边故事", Interval: 215000, Seconds: 215, Redirect: true},
	},
	"alt": {
		{ID: 2002, Name: "七里香", Singers: []string{"周杰伦"}, Album: "七里香", Seconds: 240},
	},
	"other": {
		{ID: 1001, Name: "另一首歌", Singers: []string{"别的歌手"}, Album: "别的专辑", Interval: 150000, Seconds: 150},
	},
}

func e2eHash(catalog string, id any) string  { return fmt.Sprintf("h-%s-%v", catalog, id) }
func e2eToken(catalog string, id any) string { return fmt.Sprintf("tok-%s-%v", catalog, id) }
func e2eSig(catalog string, id any) string   { return fmt.Sprintf("s-%s-%v", catalog, id) }

func e2eFind(catalog, id string) (e2eTrack, bool) {
	for _, track := range e2eCatalogs[catalog] {
		if strconv.Itoa(track.ID) == id {
			return track, true
		}
	}
	return e2eTrack{}, false
}

const e2eAPIHost, e2eCDNHost = "api.e2e.test", "cdn.e2e.test"

// e2eResolver answers the fake names with 127.0.0.1, where the httptest
// servers listen.
type e2eResolver struct{}

func (e2eResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	switch strings.ToLower(host) {
	case e2eAPIHost, e2eCDNHost:
		return []net.IPAddr{{IP: net.IPv4(127, 0, 0, 1)}}, nil
	}
	return nil, fmt.Errorf("e2e: unknown host %s", host)
}

// relaxGuard lets a netguard guard reach the fake hosts (and nothing else
// that is not loopback).
func relaxGuard(g *netguard.Guard) {
	g.Resolver = e2eResolver{}
	g.Allowed = func(ip net.IP) bool { return ip.IsLoopback() }
}

func fakeHostURL(t *testing.T, srv *httptest.Server, host string) string {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return "http://" + host + ":" + u.Port()
}

type e2eRequest struct {
	Path   string
	Host   string
	Query  url.Values
	Header http.Header
	Body   map[string]any
}

// e2eMusicAPI is the platform API the plugin calls with axios. It insists on
// the plugin's own client headers, and /song/url only accepts the hash that
// came with the search result, so a plugin item that lost its fields on the
// way through the app (client, library, restart) fails visibly.
type e2eMusicAPI struct {
	srv  *httptest.Server
	base string
	cdn  string
	mu   sync.Mutex
	seen []e2eRequest
	// scripts are plugin files served at /plugins/<name> for URL installs.
	scripts map[string]string
}

func newE2EMusicAPI(t *testing.T, cdnBase string) *e2eMusicAPI {
	t.Helper()
	a := &e2eMusicAPI{cdn: cdnBase, scripts: map[string]string{}}
	a.srv = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.srv.Close)
	a.base = fakeHostURL(t, a.srv, e2eAPIHost)
	return a
}

func (a *e2eMusicAPI) serve(w http.ResponseWriter, r *http.Request) {
	rec := e2eRequest{Path: r.URL.Path, Host: r.Host, Query: r.URL.Query(), Header: r.Header.Clone()}
	if r.Method == http.MethodPost {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&rec.Body)
	}
	a.mu.Lock()
	a.seen = append(a.seen, rec)
	script, isScript := a.scripts[strings.TrimPrefix(r.URL.Path, "/plugins/")]
	a.mu.Unlock()
	if isScript && strings.HasPrefix(r.URL.Path, "/plugins/") {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		_, _ = io.WriteString(w, script)
		return
	}
	if rest, ok := strings.CutPrefix(r.URL.Path, "/go/"); ok {
		// A redirector in front of the CDN, as many platforms use.
		catalog, id, _ := strings.Cut(rest, "/")
		http.Redirect(w, r, fmt.Sprintf("%s/audio/%s/%s.mp3?sig=%s", a.cdn, catalog, id, e2eSig(catalog, id)), http.StatusFound)
		return
	}
	if r.Header.Get("User-Agent") != "E2E/Plugin" || r.Header.Get("Referer") != a.base+"/" {
		http.Error(w, "missing client headers", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	switch r.URL.Path {
	case "/search":
		catalog := rec.Query.Get("catalog")
		terms := strings.Fields(rec.Query.Get("keyword"))
		list := []map[string]any{}
		for _, track := range e2eCatalogs[catalog] {
			hit := false
			for _, term := range terms {
				hit = hit || strings.Contains(track.Name, term) || strings.Contains(strings.Join(track.Singers, "/"), term)
			}
			if hit {
				list = append(list, map[string]any{
					"songId": track.ID, "name": track.Name, "singers": track.Singers, "album": track.Album,
					"cover": fmt.Sprintf("https://img.e2e.test/%s/%d.jpg", catalog, track.ID), "interval": track.Interval,
					"hash": e2eHash(catalog, track.ID), "vip": track.VIP,
				})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "list": list})
	case "/song/url":
		catalog, _ := rec.Body["catalog"].(string)
		id := fmt.Sprint(rec.Body["id"])
		track, ok := e2eFind(catalog, id)
		if !ok || rec.Body["hash"] != e2eHash(catalog, id) || rec.Body["quality"] != "standard" {
			http.Error(w, `{"code":400,"msg":"bad song request"}`, http.StatusBadRequest)
			return
		}
		if track.VIP || track.Seconds == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "url": ""})
			return
		}
		address := fmt.Sprintf("%s/audio/%s/%s.mp3?sig=%s", a.cdn, catalog, id, e2eSig(catalog, id))
		if track.Redirect {
			address = fmt.Sprintf("%s/go/%s/%s", a.base, catalog, id)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "url": address, "token": e2eToken(catalog, id)})
	case "/lyric":
		catalog, id := rec.Query.Get("catalog"), rec.Query.Get("id")
		track, ok := e2eFind(catalog, id)
		if !ok || rec.Query.Get("hash") != e2eHash(catalog, id) {
			http.Error(w, `{"code":400}`, http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"lrc": fmt.Sprintf("[00:00.00]%s - %s\n[00:05.00]%s", track.Name, strings.Join(track.Singers, "/"), catalog)})
	default:
		http.NotFound(w, r)
	}
}

func (a *e2eMusicAPI) requests(path string) []e2eRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []e2eRequest
	for _, r := range a.seen {
		if path == "" || r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

// e2eCDN serves the recordings. Like a signed CDN it refuses requests without
// the play token the plugin returned, and it labels audio with a generic
// application/octet-stream type.
type e2eCDN struct {
	srv   *httptest.Server
	base  string
	audio map[string][]byte // "<catalog>/<id>"
	mu    sync.Mutex
	seen  []e2eRequest
}

func newE2ECDN(t *testing.T) *e2eCDN {
	t.Helper()
	c := &e2eCDN{audio: map[string][]byte{}}
	for catalog, tracks := range e2eCatalogs {
		for _, track := range tracks {
			if track.Seconds > 0 {
				c.audio[fmt.Sprintf("%s/%d", catalog, track.ID)] = e2eMP3(catalog+":"+track.Name, track.Seconds)
			}
		}
	}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.seen = append(c.seen, e2eRequest{Path: r.URL.Path, Host: r.Host, Query: r.URL.Query(), Header: r.Header.Clone()})
		c.mu.Unlock()
		rest, ok := strings.CutPrefix(r.URL.Path, "/audio/")
		catalog, file, _ := strings.Cut(rest, "/")
		id := strings.TrimSuffix(file, ".mp3")
		data, found := c.audio[catalog+"/"+id]
		if !ok || !found {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("sig") != e2eSig(catalog, id) || r.Header.Get("X-Play-Token") != e2eToken(catalog, id) {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(c.srv.Close)
	c.base = fakeHostURL(t, c.srv, e2eCDNHost)
	return c
}

func (c *e2eCDN) recording(catalog string, id any) []byte {
	return c.audio[fmt.Sprintf("%s/%v", catalog, id)]
}

func (c *e2eCDN) requests(catalog string, id any) []e2eRequest {
	path := fmt.Sprintf("/audio/%s/%v.mp3", catalog, id)
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []e2eRequest
	for _, r := range c.seen {
		if r.Path == path {
			out = append(out, r)
		}
	}
	return out
}

func (c *e2eCDN) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.seen)
}

// e2ePluginCode is a MusicFree-style plugin as tsc emits it: CommonJS,
// require("axios").default, async functions, numeric IDs, extra item fields.
// It searches catalog on the fake API and returns CDN addresses with a play
// token, its own player User-Agent and headers the server must drop.
func e2ePluginCode(apiBase, platform, catalog string) string {
	return strings.NewReplacer("__API__", apiBase, "__PLATFORM__", platform, "__CATALOG__", catalog).Replace(`"use strict";
Object.defineProperty(exports, "__esModule", { value: true });
const axios_1 = require("axios");
const API = "__API__";
const CATALOG = "__CATALOG__";
const http = axios_1.default.create({
    baseURL: API,
    timeout: 5000,
    headers: { "User-Agent": "E2E/Plugin", Referer: API + "/" },
});
function formatMusicItem(raw) {
    return {
        id: raw.songId,
        title: raw.name,
        artist: raw.singers.join("/"),
        album: raw.album,
        artwork: raw.cover,
        duration: raw.interval / 1000,
        hash: raw.hash,
        vip: !!raw.vip,
        _meta: { catalog: CATALOG, tags: ["e2e", 1, null] },
    };
}
async function search(query, page, type) {
    if (type !== "music") {
        return { isEnd: true, data: [] };
    }
    const { data } = await http.get("/search", { params: { keyword: query, page, catalog: CATALOG } });
    if (data.code !== 0) {
        throw new Error("search failed");
    }
    return { isEnd: true, data: data.list.map(formatMusicItem) };
}
async function getMediaSource(musicItem, quality) {
    const res = await http.post("/song/url", { id: musicItem.id, hash: musicItem.hash, quality, catalog: CATALOG });
    if (!res.data.url) {
        return null;
    }
    return {
        url: res.data.url,
        headers: {
            Referer: API + "/",
            "X-Play-Token": res.data.token,
            Host: "evil.example",
            Range: "bytes=0-",
            Connection: "close",
        },
        userAgent: "E2E/Player",
    };
}
async function getLyric(musicItem) {
    const { data } = await http.get("/lyric", { params: { id: musicItem.id, hash: musicItem.hash, catalog: CATALOG } });
    return { rawLrc: data.lrc };
}
module.exports = {
    platform: "__PLATFORM__",
    version: "1.0.0",
    author: "KaiShui",
    description: "e2e plugin",
    hosts: ["e2e.test"],
    supportedSearchType: ["music"],
    search,
    getMediaSource,
    getLyric,
};`)
}

// ---------- reflection hooks ----------

// e2eField walks unexported struct fields from a pointer and returns a
// settable value for the last one.
func e2eField(t *testing.T, v reflect.Value, path ...string) reflect.Value {
	t.Helper()
	for _, name := range path {
		for v.Kind() == reflect.Pointer {
			if v.IsNil() {
				t.Fatalf("e2e hook: nil pointer before field %q", name)
			}
			v = v.Elem()
		}
		f := v.FieldByName(name)
		if !f.IsValid() {
			t.Fatalf("e2e hook: %s has no field %q", v.Type(), name)
		}
		v = reflect.NewAt(f.Type(), f.Addr().UnsafePointer()).Elem()
	}
	return v
}

func e2eGuard(t *testing.T, owner any, path ...string) *netguard.Guard {
	t.Helper()
	g, ok := e2eField(t, reflect.ValueOf(owner), path...).Interface().(*netguard.Guard)
	if !ok || g == nil {
		t.Fatalf("e2e hook: %v is not a *netguard.Guard", path)
	}
	return g
}

// offlineService keeps svc off the internet: built-in platforms find nothing
// and return no address (counted in native), the supplemental resolver and
// the NetEase catalog are off, and the plugin stream client may reach the
// fake hosts.
func offlineService(t *testing.T, svc *music.Service, native *atomic.Int32) {
	t.Helper()
	root := reflect.ValueOf(svc)
	none := func(string) core.SearchFunc { return nil }
	e2eField(t, root, "songSearch").Set(reflect.ValueOf(none))
	e2eField(t, root, "playback", "search").Set(reflect.ValueOf(none))
	e2eField(t, root, "playback", "download").Set(reflect.ValueOf(func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { native.Add(1); return "", nil }
	}))
	e2eField(t, root, "playback", "soda").Set(reflect.ValueOf(func(*model.Song) (*soda.DownloadInfo, error) {
		native.Add(1)
		return nil, errors.New("e2e: built-in platforms are offline")
	}))
	for _, name := range []string{"supplemental", "catalog"} {
		f := e2eField(t, root, "playback", name)
		f.Set(reflect.Zero(f.Type()))
	}
	relaxGuard(e2eGuard(t, svc, "playback", "pluginNet", "guard"))
}

// ---------- app harness ----------

type e2eApp struct {
	t         *testing.T
	api       *e2eMusicAPI
	cdn       *e2eCDN
	pluginDir string
	dataDir   string
	libPath   string
	native    atomic.Int32

	registry *provider.Registry
	manager  *plugin.Manager
	svc      *music.Service
	server   *Server
	http     *httptest.Server
	client   *http.Client
}

func newE2EApp(t *testing.T) *e2eApp {
	t.Helper()
	cdn := newE2ECDN(t)
	root := t.TempDir()
	e := &e2eApp{t: t, cdn: cdn, api: newE2EMusicAPI(t, cdn.base),
		pluginDir: filepath.Join(root, "data", "plugins"), dataDir: root, libPath: filepath.Join(root, "data", "library.json"),
		client: &http.Client{Transport: &http.Transport{Proxy: nil}, Timeout: 30 * time.Second}}
	// Platform cookies must never reach a plugin's CDN, including one stored
	// under the plugin's own source ID.
	cookies := map[string]string{"qq": "qq_session=secret", "netease": "MUSIC_U=secret", "plugin-e2e": "plugin_session=secret"}
	previous := map[string]string{}
	for k := range cookies {
		previous[k] = core.CM.Get(k)
	}
	core.CM.SetAll(cookies)
	t.Cleanup(func() { core.CM.SetAll(previous) })
	e.boot()
	return e
}

// boot starts the app as app.Start does (registry, manager.LoadAll, service,
// library, api.New) on a fresh process state over the same data directory.
func (e *e2eApp) boot() {
	t := e.t
	t.Helper()
	if e.http != nil {
		e.http.Close()
	}
	e.registry = provider.NewRegistry()
	e.manager = plugin.NewManager(e.pluginDir, e.registry)
	relaxGuard(e2eGuard(t, e.manager, "opts", "guard"))
	e.manager.SetAppVersion("e2e")
	if err := e.manager.LoadAll(); err != nil {
		t.Fatal(err)
	}
	e.svc = music.NewService(filepath.Join(e.dataDir, "data", "cache"))
	offlineService(t, e.svc, &e.native)
	e.svc.SetProviders(e.registry)
	lib, err := library.Open(e.libPath)
	if err != nil {
		t.Fatal(err)
	}
	e.server = New(e.svc, lib, nil, e.dataDir, e.manager)
	e.http = httptest.NewServer(e.server.Handler())
	t.Cleanup(e.http.Close)
}

// do sends a request as the app's own page does: JSON bodies with the page's
// Origin (the app is served from the same loopback address).
func (e *e2eApp) do(method, path string, body any, header http.Header) *http.Response {
	e.t.Helper()
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, e.http.URL+path, reader)
	if err != nil {
		e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method != http.MethodGet {
		req.Header.Set("Origin", e.http.URL)
	}
	for k, v := range header {
		req.Header[k] = v
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp
}

// call sends a request and returns the status and body.
func (e *e2eApp) call(method, path string, body any) (int, []byte) {
	e.t.Helper()
	resp := e.do(method, path, body, nil)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp.StatusCode, data
}

func e2eDecode[T any](t *testing.T, status int, data []byte, want int) T {
	t.Helper()
	var v T
	if status != want {
		t.Fatalf("status = %d, want %d: %s", status, want, data)
	}
	if err := json.Unmarshal(data, &v); err != nil {
		t.Fatalf("response is not JSON: %v: %s", err, data)
	}
	return v
}

func (e *e2eApp) install(code string) plugin.Status {
	e.t.Helper()
	status, data := e.call(http.MethodPost, "/api/plugins", map[string]string{"code": code})
	return e2eDecode[plugin.Status](e.t, status, data, http.StatusOK)
}

func (e *e2eApp) sources() sourceList {
	e.t.Helper()
	status, data := e.call(http.MethodGet, "/api/sources", nil)
	return e2eDecode[sourceList](e.t, status, data, http.StatusOK)
}

// search reads the NDJSON stream of /api/search into chunks by source.
func (e *e2eApp) search(query string, sources ...string) map[string]music.SearchChunk {
	e.t.Helper()
	params := url.Values{"q": {query}}
	if len(sources) > 0 {
		params.Set("sources", strings.Join(sources, ","))
	}
	resp := e.do(http.MethodGet, "/api/search?"+params.Encode(), nil, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/x-ndjson") {
		data, _ := io.ReadAll(resp.Body)
		e.t.Fatalf("search %q: status=%d type=%q %s", query, resp.StatusCode, resp.Header.Get("Content-Type"), data)
	}
	chunks := map[string]music.SearchChunk{}
	dec := json.NewDecoder(resp.Body)
	for {
		var chunk music.SearchChunk
		if err := dec.Decode(&chunk); errors.Is(err, io.EOF) {
			return chunks
		} else if err != nil {
			e.t.Fatalf("search %q: bad NDJSON line: %v", query, err)
		}
		if _, dup := chunks[chunk.Source]; dup {
			e.t.Fatalf("search %q: source %s sent twice", query, chunk.Source)
		}
		chunks[chunk.Source] = chunk
	}
}

func (e *e2eApp) searchSong(query, source, id string) model.Song {
	e.t.Helper()
	for _, song := range e.search(query)[source].Songs {
		if song.ID == id {
			return song
		}
	}
	e.t.Fatalf("search %q: %s:%s not found", query, source, id)
	return model.Song{}
}

type e2eResolved struct {
	music.Resolved
	Error     string `json:"error"`
	Retryable bool   `json:"retryable"`
	cache     string
	status    int
}

// resolve posts the song as api.resolve does ({...song, failed}).
func (e *e2eApp) resolve(song model.Song, failed *model.Song) e2eResolved {
	e.t.Helper()
	body := map[string]any{}
	raw, _ := json.Marshal(song)
	_ = json.Unmarshal(raw, &body)
	if failed != nil {
		body["failed"] = failed
	}
	resp := e.do(http.MethodPost, "/api/resolve", body, nil)
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out e2eResolved
	if err := json.Unmarshal(data, &out); err != nil {
		e.t.Fatalf("resolve: response is not JSON (%d): %s", resp.StatusCode, data)
	}
	out.status, out.cache = resp.StatusCode, resp.Header.Get("X-Audio-Cache")
	return out
}

// streamPath builds /api/stream exactly as streamUrl() in web/src/api does.
func streamPath(song model.Song) string {
	params := url.Values{}
	for k, v := range map[string]string{"id": song.ID, "source": song.Source, "name": song.Name, "artist": song.Artist, "album": song.Album} {
		if v != "" {
			params.Set(k, v)
		}
	}
	params.Set("duration", strconv.Itoa(song.Duration))
	if song.Extra != nil {
		extra, _ := json.Marshal(song.Extra)
		params.Set("extra", string(extra))
	}
	return "/api/stream?" + params.Encode()
}

func (e *e2eApp) stream(song model.Song, byteRange string) (*http.Response, []byte) {
	e.t.Helper()
	header := http.Header{}
	if byteRange != "" {
		header.Set("Range", byteRange)
	}
	resp := e.do(http.MethodGet, streamPath(song), nil, header)
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		e.t.Fatal(err)
	}
	return resp, data
}

func (e *e2eApp) library() library.Data {
	e.t.Helper()
	status, data := e.call(http.MethodGet, "/api/library", nil)
	return e2eDecode[library.Data](e.t, status, data, http.StatusOK)
}

// awaitDiskAudio waits for the capture of a complete stream to be committed:
// the client can finish reading before the handler renames the file.
func (e *e2eApp) awaitDiskAudio(song model.Song) {
	e.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !e.server.diskAudio.has(streamCacheKey(song)) {
		if time.Now().After(deadline) {
			e.t.Fatalf("complete stream of %s:%s was not cached", song.Source, song.ID)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// checkStreamHeaders verifies what the app's stream responses must carry.
func checkStreamHeaders(t *testing.T, resp *http.Response) {
	t.Helper()
	if got := resp.Header.Get("Content-Type"); got != "audio/mpeg" {
		t.Errorf("Content-Type = %q, want audio/mpeg (the CDN said application/octet-stream)", got)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("stream response lacks nosniff/sandbox: %v", resp.Header)
	}
}

// checkCDNRequest verifies an upstream audio request made for a plugin song:
// the plugin's play token, player UA and Referer, a server-chosen Range and
// Host, and no platform cookie.
func checkCDNRequest(t *testing.T, r e2eRequest, apiBase, catalog string, id any, wantRange string) {
	t.Helper()
	if got := r.Header.Get("X-Play-Token"); got != e2eToken(catalog, id) {
		t.Errorf("CDN X-Play-Token = %q", got)
	}
	if got := r.Header.Get("User-Agent"); got != "E2E/Player" {
		t.Errorf("CDN User-Agent = %q, want the plugin's userAgent", got)
	}
	if got := r.Header.Get("Referer"); got != apiBase+"/" {
		t.Errorf("CDN Referer = %q", got)
	}
	if cookie := r.Header.Values("Cookie"); len(cookie) != 0 {
		t.Errorf("a platform cookie reached the plugin CDN: %q", cookie)
	}
	if !strings.HasPrefix(r.Host, e2eCDNHost+":") {
		t.Errorf("CDN Host = %q; the plugin's Host header must be dropped", r.Host)
	}
	if r.Header.Get("Connection") == "close" {
		t.Error("the plugin's Connection header reached the CDN")
	}
	if got := r.Header.Get("Range"); wantRange != "" && got != wantRange {
		t.Errorf("CDN Range = %q, want %q (the plugin's bytes=0- must be dropped)", got, wantRange)
	}
}

func itemField(t *testing.T, song model.Song, key string) any {
	t.Helper()
	var item map[string]any
	if err := json.Unmarshal([]byte(song.Extra[music.PluginItemExtra]), &item); err != nil {
		t.Fatalf("%s:%s has no plugin_item: %v (%v)", song.Source, song.ID, err, song.Extra)
	}
	return item[key]
}

// ---------- tests ----------

func TestE2EMP3FixtureReadsAsFullTrack(t *testing.T) {
	data := e2eMP3("晴天", 180)
	if got := audioprobe.Duration(data[:16384], int64(len(data)), 0); math.Abs(got-180) > 0.5 {
		t.Fatalf("fixture duration = %.3f s, want 180", got)
	}
	if !bytes.HasPrefix(data, []byte("ID3\x04")) || core.DetectAudioExtBySignature(data) != "mp3" {
		t.Fatal("fixture does not look like an MP3")
	}
}

// One plugin through its whole life, driven only through the HTTP API.
func TestPluginE2ELifecycle(t *testing.T) {
	e := newE2EApp(t)
	const id = "plugin-e2e"
	step := func(name string, f func(t *testing.T)) {
		if !t.Run(name, f) {
			t.FailNow()
		}
	}
	var qingtian, daoxiang, jiandan, gaobai model.Song

	step("install", func(t *testing.T) {
		status := e.install(e2ePluginCode(e.api.base, "E2E 演示", "main"))
		if status.ID != id || status.Name != "E2E 演示" || !status.Enabled || status.Origin != "file" || status.Error != "" ||
			strings.Join(status.Capabilities, ",") != "search,stream,lyric" {
			t.Fatalf("installed status: %+v", status)
		}
		if n := len(e.api.requests("")); n != 0 {
			t.Fatalf("loading the plugin made %d network requests", n)
		}
		for _, name := range []string{"index.js", "plugin.json"} {
			if _, err := os.Stat(filepath.Join(e.pluginDir, id, name)); err != nil {
				t.Fatalf("plugin not stored: %v", err)
			}
		}
		status2, data := e.call(http.MethodGet, "/api/plugins", nil)
		if list := e2eDecode[pluginList](t, status2, data, http.StatusOK); len(list.Plugins) != 1 || list.Plugins[0].ID != id {
			t.Fatalf("plugin list: %s", data)
		}
	})

	step("sources", func(t *testing.T) {
		src := e.sources()
		last := src.Song[len(src.Song)-1]
		if len(src.Plugins) != 1 || src.Plugins[0].ID != id || src.Plugins[0].Name != "E2E 演示" || last.ID != id ||
			len(src.Song) != len(music.DefaultSongSources)+1 {
			t.Fatalf("sources: %+v", src)
		}
	})

	step("search", func(t *testing.T) {
		chunks := e.search("周杰伦")
		if len(chunks) != 1 {
			t.Fatalf("default search should return only the plugin chunk (built-ins are offline): %+v", chunks)
		}
		songs := chunks[id].Songs
		if len(songs) != 5 {
			t.Fatalf("plugin chunk: %+v", chunks[id])
		}
		qingtian, daoxiang, jiandan, gaobai = songs[0], songs[2], songs[3], songs[4]
		want := model.Song{ID: "1001", Source: id, Name: "晴天", Artist: "周杰伦", Album: "叶惠美", Cover: "https://img.e2e.test/main/1001.jpg", Duration: 180}
		if qingtian.ID != want.ID || qingtian.Source != want.Source || qingtian.Name != want.Name || qingtian.Artist != want.Artist ||
			qingtian.Album != want.Album || qingtian.Cover != want.Cover || qingtian.Duration != want.Duration || qingtian.URL != "" {
			t.Fatalf("plugin song = %+v, want %+v", qingtian, want)
		}
		if songs[1].ID != "1002" || songs[1].Duration != 0 {
			t.Fatalf("unknown catalog duration must stay 0: %+v", songs[1])
		}
		if itemField(t, qingtian, "hash") != e2eHash("main", 1001) || itemField(t, qingtian, "id") != float64(1001) {
			t.Fatalf("plugin_item lost fields: %s", qingtian.Extra[music.PluginItemExtra])
		}
		meta, _ := itemField(t, qingtian, "_meta").(map[string]any)
		if meta["catalog"] != "main" {
			t.Fatalf("plugin_item lost nested fields: %s", qingtian.Extra[music.PluginItemExtra])
		}
		// The explicit source list reaches the same plugin.
		if chunk := e.search("稻香", id)[id]; len(chunk.Songs) != 1 || chunk.Songs[0].ID != "1003" {
			t.Fatalf("explicit plugin search: %+v", chunk)
		}
		if e.native.Load() != 0 {
			t.Fatal("search touched a built-in download")
		}
	})

	step("resolve", func(t *testing.T) {
		// A client may echo back an address and supplemental markers; for a
		// plugin song both are ignored.
		song := qingtian
		song.URL = "http://127.0.0.1:1/client-chosen.mp3"
		song.Extra = map[string]string{music.PluginItemExtra: qingtian.Extra[music.PluginItemExtra], "playback_provider": "gdstudio"}
		res := e.resolve(song, nil)
		if res.status != http.StatusOK || res.Switched || res.Preview || res.Song.Source != id || res.Song.ID != "1001" || res.Song.Duration != 180 || res.cache != "" {
			t.Fatalf("resolve: %d %+v", res.status, res)
		}
		if want := e.cdn.base + "/audio/main/1001.mp3?sig=" + e2eSig("main", 1001); res.Song.URL != want {
			t.Fatalf("resolved URL = %q, want the plugin's %q", res.Song.URL, want)
		}
		if res.Song.Extra[music.PluginItemExtra] != qingtian.Extra[music.PluginItemExtra] {
			t.Fatalf("resolved song lost plugin_item: %v", res.Song.Extra)
		}
		urls := e.api.requests("/song/url")
		if len(urls) != 1 || urls[0].Body["hash"] != e2eHash("main", 1001) || urls[0].Body["quality"] != "standard" {
			t.Fatalf("getMediaSource requests: %+v", urls)
		}
		probes := e.cdn.requests("main", 1001)
		if len(probes) == 0 {
			t.Fatal("the plugin address was not probed")
		}
		for _, r := range probes {
			checkCDNRequest(t, r, e.api.base, "main", 1001, "")
			if !strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				t.Errorf("probe Range = %q", r.Header.Get("Range"))
			}
		}
		if e.native.Load() != 0 {
			t.Fatal("a plugin song used a built-in download")
		}
	})

	step("stream range", func(t *testing.T) {
		before := len(e.cdn.requests("main", 1001))
		urlCalls := len(e.api.requests("/song/url"))
		resp, body := e.stream(qingtian, "bytes=4096-8191")
		data := e.cdn.recording("main", 1001)
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, data[4096:8192]) ||
			resp.Header.Get("Content-Range") != fmt.Sprintf("bytes 4096-8191/%d", len(data)) || resp.Header.Get("X-Audio-Cache") != "" {
			t.Fatalf("ranged stream: %d %v (%d bytes)", resp.StatusCode, resp.Header, len(body))
		}
		checkStreamHeaders(t, resp)
		seen := e.cdn.requests("main", 1001)
		if len(seen) != before+1 {
			t.Fatalf("ranged stream made %d CDN requests, want 1", len(seen)-before)
		}
		checkCDNRequest(t, seen[len(seen)-1], e.api.base, "main", 1001, "bytes=4096-8191")
		if len(e.api.requests("/song/url")) != urlCalls {
			t.Fatal("streaming a verified song called getMediaSource again")
		}
	})

	step("stream full and replay from disk", func(t *testing.T) {
		data := e.cdn.recording("main", 1001)
		resp, body := e.stream(qingtian, "")
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, data) || resp.Header.Get("Content-Length") != strconv.Itoa(len(data)) {
			t.Fatalf("full stream: %d (%d of %d bytes)", resp.StatusCode, len(body), len(data))
		}
		checkStreamHeaders(t, resp)
		e.awaitDiskAudio(qingtian)
		before := e.cdn.count()
		resp, body = e.stream(qingtian, "bytes=100000-100999")
		if resp.StatusCode != http.StatusPartialContent || resp.Header.Get("X-Audio-Cache") != "HIT" || !bytes.Equal(body, data[100000:101000]) {
			t.Fatalf("cached ranged stream: %d %v", resp.StatusCode, resp.Header)
		}
		checkStreamHeaders(t, resp)
		if e.cdn.count() != before {
			t.Fatal("a cached stream went to the CDN")
		}
		if res := e.resolve(qingtian, nil); res.status != http.StatusOK || res.cache != "HIT" || res.Song.Source != id || res.Song.ID != "1001" {
			t.Fatalf("resolve of a cached song: %d %q %+v", res.status, res.cache, res)
		}
	})

	step("redirected address", func(t *testing.T) {
		res := e.resolve(gaobai, nil)
		if res.status != http.StatusOK || res.Song.ID != "1005" || res.Song.Duration != 215 || res.Song.URL != e.api.base+"/go/main/1005" {
			t.Fatalf("resolve redirected song: %d %+v", res.status, res)
		}
		resp, body := e.stream(gaobai, "bytes=30000-30999")
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, e.cdn.recording("main", 1005)[30000:31000]) {
			t.Fatalf("stream redirected song: %d", resp.StatusCode)
		}
		checkStreamHeaders(t, resp)
		hops := e.api.requests("/go/main/1005")
		seen := e.cdn.requests("main", 1005)
		if len(hops) == 0 || len(seen) != len(hops) {
			t.Fatalf("redirect hops=%d CDN requests=%d", len(hops), len(seen))
		}
		for _, hop := range hops {
			if hop.Header.Get("X-Play-Token") != e2eToken("main", 1005) || hop.Header.Get("Cookie") != "" {
				t.Fatalf("first hop headers: %v", hop.Header)
			}
		}
		checkCDNRequest(t, seen[len(seen)-1], e.api.base, "main", 1005, "bytes=30000-30999")
	})

	step("download is refused", func(t *testing.T) {
		status, data := e.call(http.MethodPost, "/api/download", qingtian)
		if status != http.StatusBadRequest || !strings.Contains(string(data), "插件来源暂不支持下载") {
			t.Fatalf("download of a plugin song: %d %s", status, data)
		}
	})

	step("lyric", func(t *testing.T) {
		status, data := e.call(http.MethodPost, "/api/lyric", qingtian)
		lyric := e2eDecode[map[string]string](t, status, data, http.StatusOK)
		if lyric["lyric"] != "[00:00.00]晴天 - 周杰伦\n[00:05.00]main" {
			t.Fatalf("lyric = %q", lyric["lyric"])
		}
		reqs := e.api.requests("/lyric")
		if len(reqs) != 1 || reqs[0].Query.Get("id") != "1001" || reqs[0].Query.Get("hash") != e2eHash("main", 1001) {
			t.Fatalf("getLyric requests: %+v", reqs)
		}
	})

	step("playback failure recovers through the plugin", func(t *testing.T) {
		urlCalls := len(e.api.requests("/song/url"))
		failed := qingtian
		res := e.resolve(qingtian, &failed)
		if res.status != http.StatusOK || res.cache != "" || res.Song.Source != id || res.Song.ID != "1001" || res.Song.Duration != 180 {
			t.Fatalf("recovery resolve: %d %+v", res.status, res)
		}
		if len(e.api.requests("/song/url")) != urlCalls+1 {
			t.Fatal("a reported failure must fetch a fresh address from the plugin")
		}
		if e.server.diskAudio.has(streamCacheKey(qingtian)) {
			t.Fatal("the failed file is still cached")
		}
		resp, body := e.stream(res.Song, "bytes=0-1023")
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, e.cdn.recording("main", 1001)[:1024]) {
			t.Fatalf("stream after recovery: %d", resp.StatusCode)
		}
	})

	step("library keeps plugin_item", func(t *testing.T) {
		for _, song := range []model.Song{qingtian, daoxiang} {
			status, data := e.call(http.MethodPost, "/api/library/like", map[string]any{"song": song, "liked": true})
			e2eDecode[library.Data](t, status, data, http.StatusOK)
		}
		status, data := e.call(http.MethodPost, "/api/library/history", jiandan)
		e2eDecode[library.Data](t, status, data, http.StatusOK)
		lib := e.library()
		if len(lib.Likes) != 2 || len(lib.History) != 1 {
			t.Fatalf("library: %+v", lib)
		}
		for _, pair := range [][2]model.Song{{lib.Likes[0], daoxiang}, {lib.Likes[1], qingtian}, {lib.History[0], jiandan}} {
			got, want := pair[0], pair[1]
			if got.Source != id || got.ID != want.ID || got.Duration != want.Duration || got.Extra[music.PluginItemExtra] != want.Extra[music.PluginItemExtra] {
				t.Fatalf("library song %s = %+v, want plugin_item %s", want.ID, got, want.Extra[music.PluginItemExtra])
			}
		}
		raw, err := os.ReadFile(e.libPath)
		if err != nil || !bytes.Contains(raw, []byte(`"plugin_item"`)) {
			t.Fatalf("library.json does not keep plugin_item: %v", err)
		}
	})

	step("restart and play from the library", func(t *testing.T) {
		e.boot()
		status, data := e.call(http.MethodGet, "/api/plugins", nil)
		if list := e2eDecode[pluginList](t, status, data, http.StatusOK); len(list.Plugins) != 1 || !list.Plugins[0].Enabled || list.Plugins[0].Error != "" {
			t.Fatalf("plugin after restart: %s", data)
		}
		var liked model.Song
		for _, song := range e.library().Likes {
			if song.ID == "1003" {
				liked = song
			}
		}
		if liked.ID == "" {
			t.Fatal("liked song missing after restart")
		}
		res := e.resolve(liked, nil)
		if res.status != http.StatusOK || res.Song.Source != id || res.Song.ID != "1003" || res.Song.Duration != 200 {
			t.Fatalf("resolve liked song after restart: %d %+v", res.status, res)
		}
		urls := e.api.requests("/song/url")
		if last := urls[len(urls)-1]; last.Body["hash"] != e2eHash("main", 1003) {
			t.Fatalf("the plugin did not get its stored item back: %+v", last.Body)
		}
		resp, body := e.stream(liked, "bytes=2000-2999")
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, e.cdn.recording("main", 1003)[2000:3000]) {
			t.Fatalf("stream liked song: %d", resp.StatusCode)
		}
		checkStreamHeaders(t, resp)
		seen := e.cdn.requests("main", 1003)
		checkCDNRequest(t, seen[len(seen)-1], e.api.base, "main", 1003, "bytes=2000-2999")
	})

	step("disable", func(t *testing.T) {
		status, data := e.call(http.MethodPost, "/api/plugins/"+id+"/enabled", map[string]bool{"enabled": false})
		if st := e2eDecode[plugin.Status](t, status, data, http.StatusOK); st.Enabled {
			t.Fatalf("disable: %+v", st)
		}
		if src := e.sources(); len(src.Plugins) != 0 || len(src.Song) != len(music.DefaultSongSources) {
			t.Fatalf("disabled plugin still listed: %+v", src)
		}
		searches := len(e.api.requests("/search"))
		for _, q := range []string{"周杰伦", "七里香"} {
			if chunks := e.search(q); len(chunks) != 0 {
				t.Fatalf("search %q still includes the disabled plugin: %+v", q, chunks)
			}
		}
		if len(e.api.requests("/search")) != searches {
			t.Fatal("a disabled plugin was asked to search")
		}

		urlCalls, cdnCalls := len(e.api.requests("/song/url")), e.cdn.count()
		res := e.resolve(jiandan, nil)
		if res.status != http.StatusBadGateway || res.Retryable || res.Error == "" {
			t.Fatalf("resolve of a disabled plugin's song should fail definitively: %d %+v", res.status, res)
		}
		resp, _ := e.stream(jiandan, "bytes=0-1023")
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("stream of a disabled plugin's unverified song: %d", resp.StatusCode)
		}
		if len(e.api.requests("/song/url")) != urlCalls || e.cdn.count() != cdnCalls || e.native.Load() != 0 {
			t.Fatal("a disabled plugin's song reached the plugin, its CDN or a built-in download")
		}
		status, data = e.call(http.MethodPost, "/api/lyric", jiandan)
		if lyric := e2eDecode[map[string]string](t, status, data, http.StatusOK); lyric["lyric"] != "" {
			t.Fatalf("lyric from a disabled plugin: %q", lyric["lyric"])
		}

		// A song verified before the plugin was disabled may finish from the
		// short-lived proof; that request still carries only the plugin's own
		// headers, never a platform cookie (spec §11.9).
		resp, body := e.stream(daoxiang, "bytes=0-1023")
		t.Logf("stream of a song verified before disabling: %d", resp.StatusCode)
		if resp.StatusCode == http.StatusPartialContent {
			if !bytes.Equal(body, e.cdn.recording("main", 1003)[:1024]) {
				t.Fatal("wrong bytes for a verified song")
			}
			seen := e.cdn.requests("main", 1003)
			checkCDNRequest(t, seen[len(seen)-1], e.api.base, "main", 1003, "bytes=0-1023")
		}

		// The flag survives a restart, and upgrading a disabled plugin keeps it off.
		e.boot()
		if src := e.sources(); len(src.Plugins) != 0 {
			t.Fatalf("disabled plugin enabled again by a restart: %+v", src)
		}
		upgraded := strings.Replace(e2ePluginCode(e.api.base, "E2E 演示", "main"), `version: "1.0.0"`, `version: "1.1.0"`, 1)
		if st := e.install(upgraded); st.ID != id || st.Enabled || st.Version != "1.1.0" {
			t.Fatalf("upgrade of a disabled plugin: %+v", st)
		}
		if _, ok := e.registry.Get(id); ok {
			t.Fatal("upgrading registered a disabled plugin")
		}

		// Enabling again restores it.
		status, data = e.call(http.MethodPost, "/api/plugins/"+id+"/enabled", map[string]bool{"enabled": true})
		if st := e2eDecode[plugin.Status](t, status, data, http.StatusOK); !st.Enabled {
			t.Fatalf("enable: %+v", st)
		}
		if chunk := e.search("晴天")[id]; len(chunk.Songs) != 1 {
			t.Fatalf("re-enabled plugin does not search: %+v", chunk)
		}
		if res := e.resolve(jiandan, nil); res.status != http.StatusOK || res.Song.Source != id || res.Song.Duration != 150 {
			t.Fatalf("re-enabled plugin does not play: %d %+v", res.status, res)
		}
	})

	step("delete", func(t *testing.T) {
		status, data := e.call(http.MethodDelete, "/api/plugins/"+id, nil)
		if list := e2eDecode[pluginList](t, status, data, http.StatusOK); len(list.Plugins) != 0 {
			t.Fatalf("delete: %s", data)
		}
		if _, err := os.Stat(filepath.Join(e.pluginDir, id)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("plugin directory left behind: %v", err)
		}
		if src := e.sources(); len(src.Plugins) != 0 {
			t.Fatalf("deleted plugin still listed: %+v", src)
		}
		if chunks := e.search("简单爱"); len(chunks) != 0 {
			t.Fatalf("deleted plugin still searches: %+v", chunks)
		}
		if lib := e.library(); len(lib.Likes) != 2 || lib.Likes[0].Extra[music.PluginItemExtra] == "" {
			t.Fatalf("deleting a plugin must keep the user's library: %+v", lib)
		}
		e.boot()
		if status, data := e.call(http.MethodGet, "/api/plugins", nil); !strings.Contains(string(data), `"plugins":[]`) || status != http.StatusOK {
			t.Fatalf("deleted plugin came back after restart: %s", data)
		}
		// A liked song of the deleted plugin fails cleanly and touches nothing.
		apiCalls, cdnCalls := len(e.api.requests("")), e.cdn.count()
		if res := e.resolve(daoxiang, nil); res.status != http.StatusBadGateway || res.Retryable || res.Error == "" {
			t.Fatalf("resolve of a deleted plugin's song: %d %+v", res.status, res)
		}
		if resp, _ := e.stream(daoxiang, "bytes=0-1023"); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("stream of a deleted plugin's song: %d", resp.StatusCode)
		}
		if len(e.api.requests("")) != apiCalls || e.cdn.count() != cdnCalls || e.native.Load() != 0 {
			t.Fatal("a deleted plugin's song reached its API, its CDN or a built-in download")
		}
	})
}

// Automatic switching to plugin candidates, from a built-in source and from
// another plugin, through /api/resolve and /api/stream.
func TestPluginE2ECrossSourceSwitching(t *testing.T) {
	e := newE2EApp(t)
	if st := e.install(e2ePluginCode(e.api.base, "E2E 演示", "main")); st.ID != "plugin-e2e" {
		t.Fatalf("install main: %+v", st)
	}
	// The second plugin is installed from a URL, as from a plugin repository.
	e.api.mu.Lock()
	e.api.scripts["alt.js"] = e2ePluginCode(e.api.base, "E2E Alt", "alt")
	e.api.mu.Unlock()
	status, data := e.call(http.MethodPost, "/api/plugins", map[string]string{"url": e.api.base + "/plugins/alt.js"})
	if st := e2eDecode[plugin.Status](t, status, data, http.StatusOK); st.ID != "plugin-e2e-alt" || st.Origin != e.api.base+"/plugins/alt.js" {
		t.Fatalf("install alt from URL: %+v", st)
	}

	t.Run("built-in to plugin", func(t *testing.T) {
		orig := model.Song{ID: "q-qingtian", Source: "qq", Name: "晴天", Artist: "周杰伦", Album: "叶惠美", Duration: 180, Cover: "https://y.qq.example/c.jpg"}
		res := e.resolve(orig, nil)
		if res.status != http.StatusOK || !res.Switched || res.Preview || res.Song.Source != "plugin-e2e" || res.Song.ID != "1001" || res.Song.Duration != 180 {
			t.Fatalf("switch from qq: %d %+v", res.status, res)
		}
		if e.native.Load() == 0 {
			t.Fatal("the built-in source was not tried first")
		}
		if itemField(t, res.Song, "hash") != e2eHash("main", 1001) {
			t.Fatalf("switched song lost plugin_item: %v", res.Song.Extra)
		}
		resp, body := e.stream(res.Song, "bytes=0-16383")
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, e.cdn.recording("main", 1001)[:16384]) {
			t.Fatalf("stream switched song: %d", resp.StatusCode)
		}
		checkStreamHeaders(t, resp)
		for _, r := range e.cdn.requests("main", 1001) {
			checkCDNRequest(t, r, e.api.base, "main", 1001, "")
		}
	})

	t.Run("plugin to plugin", func(t *testing.T) {
		chunks := e.search("七里香")
		if len(chunks["plugin-e2e"].Songs) != 1 || len(chunks["plugin-e2e-alt"].Songs) != 1 {
			t.Fatalf("both plugins should find the song: %+v", chunks)
		}
		vip := chunks["plugin-e2e"].Songs[0]
		res := e.resolve(vip, nil)
		if res.status != http.StatusOK || !res.Switched || res.Song.Source != "plugin-e2e-alt" || res.Song.ID != "2002" {
			t.Fatalf("switch from a VIP plugin song: %d %+v", res.status, res)
		}
		// Neither catalog knows the duration: the measured 240 s is kept.
		if res.Song.Duration != 240 {
			t.Fatalf("switched duration = %d, want the measured 240", res.Song.Duration)
		}
		var vipCalls int
		for _, r := range e.api.requests("/song/url") {
			if r.Body["catalog"] == "main" && fmt.Sprint(r.Body["id"]) == "1002" {
				vipCalls++
			}
		}
		if vipCalls != 1 {
			t.Fatalf("the VIP song's getMediaSource ran %d times", vipCalls)
		}
		resp, body := e.stream(res.Song, "bytes=50000-50999")
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, e.cdn.recording("alt", 2002)[50000:51000]) {
			t.Fatalf("stream switched plugin song: %d", resp.StatusCode)
		}
		seen := e.cdn.requests("alt", 2002)
		checkCDNRequest(t, seen[len(seen)-1], e.api.base, "alt", 2002, "bytes=50000-50999")
	})
}

// Plugin IDs are ASCII slugs, so unrelated platforms can share one ("E2E 演示"
// and "E2E 测试" are both plugin-e2e). Install refuses the second while the
// first is installed; after the first is deleted, the replacement must not be
// served the deleted platform's cached recordings, addresses, search results
// or lyrics for its own songs, with or without a restart in between.
func TestPluginE2EReplacedPlatformDoesNotReuseAudio(t *testing.T) {
	for _, restart := range []bool{true, false} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			e := newE2EApp(t)
			if st := e.install(e2ePluginCode(e.api.base, "E2E 演示", "main")); st.ID != "plugin-e2e" {
				t.Fatalf("install: %+v", st)
			}
			old := e.searchSong("晴天", "plugin-e2e", "1001")
			if res := e.resolve(old, nil); res.status != http.StatusOK {
				t.Fatalf("resolve: %d %+v", res.status, res)
			}
			if resp, body := e.stream(old, ""); resp.StatusCode != http.StatusOK || !bytes.Equal(body, e.cdn.recording("main", 1001)) {
				t.Fatalf("full stream: %d", resp.StatusCode)
			}
			e.awaitDiskAudio(old)
			if status, data := e.call(http.MethodPost, "/api/lyric", old); status != http.StatusOK || !strings.Contains(string(data), "晴天") {
				t.Fatalf("lyric: %d %s", status, data)
			}

			replacement := e2ePluginCode(e.api.base, "E2E 测试", "other")
			if status, data := e.call(http.MethodPost, "/api/plugins", map[string]string{"code": replacement}); status != http.StatusBadRequest {
				t.Fatalf("a colliding platform must be refused while the first is installed: %d %s", status, data)
			}
			if status, data := e.call(http.MethodDelete, "/api/plugins/plugin-e2e", nil); status != http.StatusOK {
				t.Fatalf("delete: %d %s", status, data)
			}
			if restart {
				// Only state that outlives the process is involved.
				e.boot()
			}
			if st := e.install(replacement); st.ID != "plugin-e2e" || st.Name != "E2E 测试" {
				t.Fatalf("install replacement: %+v", st)
			}

			if stale, ok := e.search("晴天")["plugin-e2e"]; ok {
				t.Fatalf("the replacement platform has no 晴天, but search returned the deleted platform's results: %+v", stale.Songs)
			}
			song := e.searchSong("另一首歌", "plugin-e2e", "1001")
			if song.Name != "另一首歌" || song.Duration != 150 {
				t.Fatalf("replacement search: %+v", song)
			}
			res := e.resolve(song, nil)
			if res.cache == "HIT" {
				t.Fatalf("the replacement platform's song %q resolved from the deleted platform's audio cached under %q", song.Name, streamCacheKey(song))
			}
			if res.status != http.StatusOK || res.Song.Name != "另一首歌" || res.Song.Duration != 150 {
				t.Fatalf("resolve replacement song: %d %+v", res.status, res)
			}
			resp, body := e.stream(song, "")
			if want := e.cdn.recording("other", 1001); resp.StatusCode != http.StatusOK || !bytes.Equal(body, want) {
				t.Fatalf("stream replacement song: %d (%d bytes, the deleted platform's recording is %d bytes)",
					resp.StatusCode, len(body), len(e.cdn.recording("main", 1001)))
			}
			status, data := e.call(http.MethodPost, "/api/lyric", song)
			if lyric := e2eDecode[map[string]string](t, status, data, http.StatusOK); lyric["lyric"] != "[00:00.00]另一首歌 - 别的歌手\n[00:05.00]other" {
				t.Fatalf("replacement lyric = %q", lyric["lyric"])
			}
		})
	}
}

// What the player does around a track change: prefetches, parallel seeks and
// a search typed meanwhile, all against one plugin VM.
func TestPluginE2EConcurrentPlayback(t *testing.T) {
	e := newE2EApp(t)
	if st := e.install(e2ePluginCode(e.api.base, "E2E 演示", "main")); st.ID != "plugin-e2e" {
		t.Fatalf("install: %+v", st)
	}
	songs := e.search("周杰伦")["plugin-e2e"].Songs
	if len(songs) != 5 {
		t.Fatalf("search: %+v", songs)
	}
	daoxiang, jiandan := songs[2], songs[3]

	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for i := 0; i < 6; i++ {
		for _, song := range []model.Song{daoxiang, jiandan} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				body, _ := json.Marshal(song)
				resp, err := e.client.Post(e.http.URL+"/api/resolve", "application/json", bytes.NewReader(body))
				if err != nil {
					errs <- err.Error()
					return
				}
				defer resp.Body.Close()
				var res music.Resolved
				if json.NewDecoder(resp.Body).Decode(&res) != nil || resp.StatusCode != http.StatusOK || res.Song.ID != song.ID {
					errs <- fmt.Sprintf("resolve %s: %d %+v", song.ID, resp.StatusCode, res)
				}
			}()
		}
	}
	for _, q := range []string{"晴天", "稻香"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := e.client.Get(e.http.URL + "/api/search?q=" + url.QueryEscape(q))
			if err != nil {
				errs <- err.Error()
				return
			}
			defer resp.Body.Close()
			if data, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || !bytes.Contains(data, []byte(`"plugin-e2e"`)) {
				errs <- fmt.Sprintf("search %s: %d %s", q, resp.StatusCode, data)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for _, id := range []int{1003, 1004} {
		calls := 0
		for _, r := range e.api.requests("/song/url") {
			if fmt.Sprint(r.Body["id"]) == strconv.Itoa(id) {
				calls++
			}
		}
		if calls != 1 {
			t.Errorf("getMediaSource for %d ran %d times for 6 concurrent resolves", id, calls)
		}
	}

	data := e.cdn.recording("main", 1003)
	results := make(chan string, 8)
	for i := 0; i < 8; i++ {
		go func() {
			start := i * 150000
			req, _ := http.NewRequest(http.MethodGet, e.http.URL+streamPath(daoxiang), nil)
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+4095))
			resp, err := e.client.Do(req)
			if err != nil {
				results <- err.Error()
				return
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, data[start:start+4096]) {
				results <- fmt.Sprintf("seek to %d: %d (%d bytes)", start, resp.StatusCode, len(body))
				return
			}
			results <- ""
		}()
	}
	for i := 0; i < 8; i++ {
		if msg := <-results; msg != "" {
			t.Error(msg)
		}
	}
}
