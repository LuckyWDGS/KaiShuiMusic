package music

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/plugin"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
)

const testPluginID = "plugin-demo"

// fakePlugin 是不依赖 goja 的插件替身，实现全部能力接口。
type fakePlugin struct {
	id     string
	search func(ctx context.Context, query string, page int, typ provider.SearchType) (provider.SearchResult, error)
	stream func(ctx context.Context, track provider.Track, quality provider.Quality) (provider.Stream, error)
	lyric  func(ctx context.Context, track provider.Track) (provider.Lyric, error)
}

func (f *fakePlugin) Info() provider.Info {
	return provider.Info{ID: f.id, Name: "演示插件", Kind: "plugin", Capabilities: []string{provider.CapSearch, provider.CapStream, provider.CapLyric}}
}

func (f *fakePlugin) Search(ctx context.Context, query string, page int, typ provider.SearchType) (provider.SearchResult, error) {
	if f.search == nil {
		return provider.SearchResult{}, provider.ErrUnsupported
	}
	return f.search(ctx, query, page, typ)
}

func (f *fakePlugin) Stream(ctx context.Context, track provider.Track, quality provider.Quality) (provider.Stream, error) {
	if f.stream == nil {
		return provider.Stream{}, provider.ErrUnsupported
	}
	return f.stream(ctx, track, quality)
}

func (f *fakePlugin) Lyric(ctx context.Context, track provider.Track) (provider.Lyric, error) {
	if f.lyric == nil {
		return provider.Lyric{}, provider.ErrUnsupported
	}
	return f.lyric(ctx, track)
}

func usePlugins(t *testing.T, svc *Service, plugins ...provider.Provider) *provider.Registry {
	t.Helper()
	registry := provider.NewRegistry()
	for _, p := range plugins {
		if err := registry.Put(p); err != nil {
			t.Fatal(err)
		}
	}
	svc.SetProviders(registry)
	return registry
}

// allowPluginLoopback 放宽插件客户端的地址检查，让测试能连 127.0.0.1 上的 httptest。
func allowPluginLoopback(svc *Service) {
	svc.playback.pluginNet.guard.Allowed = func(ip net.IP) bool { return ip.IsLoopback() }
}

type recordedRequest struct {
	path   string
	header http.Header
}

// pluginAudio 提供 /full（180 秒）与 /short（60 秒）音频并记录收到的请求。
func pluginAudio(t *testing.T) (*httptest.Server, func() []recordedRequest) {
	t.Helper()
	full, short := testWAV(180), testWAV(60)
	var mu sync.Mutex
	var seen []recordedRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, recordedRequest{r.URL.Path, r.Header.Clone()})
		mu.Unlock()
		data := full
		if r.URL.Path == "/short" {
			data = short
		}
		w.Header().Set("Content-Type", "audio/wav")
		http.ServeContent(w, r, "song.wav", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(server.Close)
	return server, func() []recordedRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedRequest(nil), seen...)
	}
}

func TestPluginExtKeyMatchesPluginPackage(t *testing.T) {
	if providerExtItem != plugin.ExtItem {
		t.Fatalf("Ext 键不一致: %q != %q", providerExtItem, plugin.ExtItem)
	}
	if !IsPluginSource(plugin.IDFor("演示 Demo")) || IsPluginSource("netease") {
		t.Fatal("插件来源判断与插件 ID 规则不一致")
	}
}

func TestPluginSongsJoinDefaultSongSearch(t *testing.T) {
	svc := NewService("")
	svc.songSearch = sourceSearch("qq", func(string) ([]model.Song, error) {
		return []model.Song{{ID: "q1", Name: "晴天"}}, nil
	})
	item := `{"id":42,"title":"晴天","artist":"周杰伦","custom":{"keep":true}}`
	var calls atomic.Int32
	var gotQuery, gotType atomic.Value
	var gotPage atomic.Int32
	registry := usePlugins(t, svc, &fakePlugin{id: testPluginID, search: func(_ context.Context, query string, page int, typ provider.SearchType) (provider.SearchResult, error) {
		calls.Add(1)
		gotQuery.Store(query)
		gotType.Store(typ)
		gotPage.Store(int32(page))
		return provider.SearchResult{Tracks: []provider.Track{
			{ID: "42", Provider: testPluginID, Title: "晴天", Artist: "周杰伦", Album: "叶惠美", Cover: "https://img.example/42.jpg", Duration: 269, Ext: map[string]string{"item": item}},
			{ID: "", Title: "无 ID 的条目"},
		}, End: true}, nil
	}})

	collect := func(keyword, searchType string, sources []string) map[string]SearchChunk {
		chunks := map[string]SearchChunk{}
		if err := svc.Search(context.Background(), keyword, searchType, sources, func(c SearchChunk) { chunks[c.Source] = c }); err != nil {
			t.Fatal(err)
		}
		return chunks
	}
	chunks := collect(" 晴天 ", "song", nil)
	if len(chunks) != 2 || len(chunks["qq"].Songs) != 1 {
		t.Fatalf("默认歌曲搜索应同时包含内置平台与插件: %+v", chunks)
	}
	songs := chunks[testPluginID].Songs
	if len(songs) != 1 {
		t.Fatalf("插件结果转换错误: %+v", songs)
	}
	want := model.Song{ID: "42", Source: testPluginID, Name: "晴天", Artist: "周杰伦", Album: "叶惠美", Cover: "https://img.example/42.jpg", Duration: 269}
	got := songs[0]
	if got.ID != want.ID || got.Source != want.Source || got.Name != want.Name || got.Artist != want.Artist || got.Album != want.Album || got.Cover != want.Cover || got.Duration != want.Duration {
		t.Fatalf("插件歌曲字段错误: %+v", got)
	}
	if len(got.Extra) != 1 || got.Extra[PluginItemExtra] != item {
		t.Fatalf("插件原始条目应原样放进 Extra: %+v", got.Extra)
	}
	if gotQuery.Load() != "晴天" || gotPage.Load() != 1 || gotType.Load() != provider.SearchMusic {
		t.Fatalf("插件搜索参数错误: %v %v %v", gotQuery.Load(), gotPage.Load(), gotType.Load())
	}

	// 结果按 search:<type>:<source>:<keyword> 缓存，重复搜索不再调用插件。
	collect("晴天", "song", nil)
	if calls.Load() != 1 {
		t.Fatalf("插件搜索结果未缓存: %d", calls.Load())
	}
	// 歌单 / 专辑搜索不包含插件，即使显式指定插件来源。
	if chunks := collect("晴天", "playlist", []string{testPluginID}); len(chunks) != 0 || calls.Load() != 1 {
		t.Fatalf("歌单搜索不应调用插件: %+v", chunks)
	}
	// 停用（从注册表移除）后默认搜索不再包含它。
	registry.Remove(testPluginID)
	if chunks := collect("七里香", "song", nil); len(chunks) != 1 || calls.Load() != 1 {
		t.Fatalf("已停用的插件仍参与搜索: %+v", chunks)
	}
	// 未设置注册表时保持原有行为。
	plain := NewService("")
	plain.songSearch = svc.songSearch
	var sources []string
	if err := plain.Search(context.Background(), "晴天", "song", nil, func(c SearchChunk) { sources = append(sources, c.Source) }); err != nil || len(sources) != 1 || sources[0] != "qq" {
		t.Fatalf("没有注册表时搜索行为改变: %v %v", sources, err)
	}
}

func TestPluginSearchErrorIsNotCached(t *testing.T) {
	svc := NewService("")
	svc.songSearch = func(string) core.SearchFunc { return nil }
	var calls atomic.Int32
	usePlugins(t, svc, &fakePlugin{id: testPluginID, search: func(context.Context, string, int, provider.SearchType) (provider.SearchResult, error) {
		if calls.Add(1) == 1 {
			return provider.SearchResult{}, errors.New("search: Request failed with status code 500")
		}
		return provider.SearchResult{Tracks: []provider.Track{{ID: "1", Title: "歌"}}}, nil
	}})
	var got []SearchChunk
	emit := func(c SearchChunk) { got = append(got, c) }
	_ = svc.Search(context.Background(), "歌", "song", []string{testPluginID}, emit)
	_ = svc.Search(context.Background(), "歌", "song", []string{testPluginID}, emit)
	if calls.Load() != 2 || len(got) != 1 || got[0].Songs[0].ID != "1" {
		t.Fatalf("失败的插件搜索不应缓存: calls=%d %+v", calls.Load(), got)
	}
}

func TestPluginLyricUsesLyricist(t *testing.T) {
	svc := NewService("")
	var ext atomic.Value
	usePlugins(t, svc, &fakePlugin{id: testPluginID, lyric: func(_ context.Context, track provider.Track) (provider.Lyric, error) {
		ext.Store(track.Ext)
		return provider.Lyric{LRC: "[00:01.00]晴天", Translation: "[00:01.00]Sunny"}, nil
	}})
	song := model.Song{ID: "42", Source: testPluginID, Name: "晴天", Extra: map[string]string{PluginItemExtra: `{"id":"42"}`, "playback_provider": "gdstudio"}}
	if got := svc.Lyric(&song); got != "[00:01.00]晴天" {
		t.Fatalf("插件歌词错误: %q", got)
	}
	if got, _ := ext.Load().(map[string]string); len(got) != 1 || got["item"] != `{"id":"42"}` {
		t.Fatalf("回传给插件的 Ext 只能含原始条目: %v", got)
	}
}

func TestPluginStreamHeadersReachProbeAndProxyRequest(t *testing.T) {
	svc, _ := testPlayback(t)
	audio, requests := pluginAudio(t)
	allowPluginLoopback(svc)
	item := `{"id":"42","title":"晴天","artist":"周杰伦"}`
	var tracks []provider.Track
	var mu sync.Mutex
	usePlugins(t, svc, &fakePlugin{id: testPluginID, stream: func(_ context.Context, track provider.Track, quality provider.Quality) (provider.Stream, error) {
		mu.Lock()
		tracks = append(tracks, track)
		mu.Unlock()
		if quality != provider.QualityStandard {
			t.Errorf("取流音质应为 standard: %q", quality)
		}
		return provider.Stream{URL: audio.URL + "/full?sig=1", Header: http.Header{
			"X-Token":    {"secret"},
			"Referer":    {"https://plugin.example/"},
			"Range":      {"bytes=5-"},
			"Connection": {"close"},
		}}, nil
	}})
	song := model.Song{ID: "42", Source: testPluginID, Name: "晴天", Artist: "周杰伦", Duration: 180, URL: audio.URL + "/client",
		Extra: map[string]string{PluginItemExtra: item, "playback_provider": "gdstudio", "gdstudio_url_id": "999"}}
	res, err := svc.Resolve(song)
	if err != nil || res.Switched || res.Preview || res.Song.Source != testPluginID || res.Song.URL != audio.URL+"/full?sig=1" || !svc.IsVerifiedFull(res.Song) {
		t.Fatalf("插件取流解析失败: %+v %v", res, err)
	}
	mu.Lock()
	if len(tracks) != 1 || tracks[0].ID != "42" || len(tracks[0].Ext) != 1 || tracks[0].Ext["item"] != item {
		t.Fatalf("插件应收到原始条目且不含解析器内部标记: %+v", tracks)
	}
	mu.Unlock()
	seen := requests()
	if len(seen) == 0 {
		t.Fatal("未探测插件地址")
	}
	for _, r := range seen {
		if r.path == "/client" {
			t.Fatal("插件来源不能复用客户端带来的地址")
		}
		if r.header.Get("X-Token") != "secret" || r.header.Get("Referer") != "https://plugin.example/" || r.header.Get("Cookie") != "" {
			t.Fatalf("探测请求头错误: %v", r.header)
		}
		if !strings.HasPrefix(r.header.Get("Range"), "bytes=0-") && !strings.HasPrefix(r.header.Get("Range"), "bytes=-") {
			t.Fatalf("Range 应由服务端设置: %q", r.header.Get("Range"))
		}
	}

	// /api/stream 用同一组函数构造代理请求。
	req, err := svc.NewSourceRequest(http.MethodGet, res.Song.URL, testPluginID, "bytes=10-19")
	if err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("X-Token") != "secret" || req.Header.Get("Range") != "bytes=10-19" || req.Header.Get("Connection") != "" || req.Header.Get("User-Agent") == "" {
		t.Fatalf("代理请求头错误: %v", req.Header)
	}
	resp, err := svc.SourceClient(testPluginID, true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("代理请求失败: %d", resp.StatusCode)
	}
	// 其它来源请求同一地址不带插件的请求头。
	other, _ := svc.NewSourceRequest(http.MethodGet, res.Song.URL, "plugin-other", "")
	if other.Header.Get("X-Token") != "" {
		t.Fatal("请求头只能用于记录它的插件")
	}
}

func TestPluginUnknownDurationNeedsSixtyFiveSeconds(t *testing.T) {
	for path, want := range map[string]bool{"/short": false, "/full": true} {
		t.Run(path, func(t *testing.T) {
			svc, _ := testPlayback(t)
			audio, _ := pluginAudio(t)
			allowPluginLoopback(svc)
			usePlugins(t, svc, &fakePlugin{id: testPluginID, stream: func(context.Context, provider.Track, provider.Quality) (provider.Stream, error) {
				return provider.Stream{URL: audio.URL + path}, nil
			}})
			res, err := svc.Resolve(model.Song{ID: "unknown" + path, Source: testPluginID, Duration: 0})
			if !want {
				if err == nil || res != nil {
					t.Fatalf("目录时长未知时 60 秒试听不能当整曲: %+v", res)
				}
				return
			}
			if err != nil || res.Song.Duration != 180 || !svc.IsVerifiedFull(res.Song) {
				t.Fatalf("实测 180 秒的插件音源应通过，并以实测时长作为期望: %+v %v", res, err)
			}
			if verified, err := svc.VerifyPlaybackContext(context.Background(), res.Song); err != nil || verified.URL != audio.URL+path {
				t.Fatalf("播放验证应命中证明: %+v %v", verified, err)
			}
		})
	}
	// 内置来源维持原规则：目录时长未知时不接受。
	svc, _ := testPlayback(t)
	if res, err := svc.Resolve(model.Song{ID: "unknown", Source: "qq"}); err == nil || res != nil {
		t.Fatalf("内置来源的规则不应改变: %+v", res)
	}
}

func TestPluginCandidateParticipatesInSwitching(t *testing.T) {
	for path, want := range map[string]bool{"/full": true, "/short": false} {
		t.Run(path, func(t *testing.T) {
			svc, _ := testPlayback(t)
			audio, _ := pluginAudio(t)
			allowPluginLoopback(svc)
			svc.playback.download = func(string) func(*model.Song) (string, error) {
				return func(*model.Song) (string, error) { return "", errors.New("native unavailable") }
			}
			var queries atomic.Int32
			usePlugins(t, svc, &fakePlugin{id: testPluginID,
				search: func(context.Context, string, int, provider.SearchType) (provider.SearchResult, error) {
					queries.Add(1)
					// 目录未给时长：以原曲时长为期望值，再用实测音频核对。
					return provider.SearchResult{Tracks: []provider.Track{{ID: "p1", Title: "测试歌曲", Artist: "原唱歌手", Ext: map[string]string{"item": `{"id":"p1"}`}}}}, nil
				},
				stream: func(_ context.Context, track provider.Track, _ provider.Quality) (provider.Stream, error) {
					if track.Ext["item"] != `{"id":"p1"}` {
						t.Errorf("换源候选应回传插件条目: %v", track.Ext)
					}
					return provider.Stream{URL: audio.URL + path}, nil
				},
			})
			res, err := svc.Resolve(sampleSong("qq", "orig"))
			if queries.Load() == 0 {
				t.Fatal("插件没有参与换源搜索")
			}
			if !want {
				if err == nil || res != nil {
					t.Fatalf("短于原曲的插件候选不能通过: %+v", res)
				}
				return
			}
			if err != nil || !res.Switched || res.Song.Source != testPluginID || res.Song.ID != "p1" || res.Song.Duration != 180 || !svc.IsVerifiedFull(res.Song) {
				t.Fatalf("插件候选未参与换源: %+v %v", res, err)
			}
		})
	}
}

func TestPluginStreamToPrivateAddressIsRefused(t *testing.T) {
	svc, _ := testPlayback(t)
	audio, requests := pluginAudio(t)
	usePlugins(t, svc, &fakePlugin{id: testPluginID, stream: func(context.Context, provider.Track, provider.Quality) (provider.Stream, error) {
		return provider.Stream{URL: audio.URL + "/full"}, nil
	}})
	if res, err := svc.Resolve(model.Song{ID: "lan", Source: testPluginID, Duration: 180}); err == nil || res != nil {
		t.Fatalf("插件地址指向本机时不能解析成功: %+v", res)
	}
	for _, s := range []*Service{svc, nil} {
		req, err := s.NewSourceRequest(http.MethodGet, audio.URL+"/full", testPluginID, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SourceClient(testPluginID, true).Do(req); !errors.Is(err, netguard.ErrBlocked) {
			t.Fatalf("插件客户端应拒绝本机地址: %v", err)
		}
	}
	if len(requests()) != 0 {
		t.Fatalf("插件请求到达了本机服务: %+v", requests())
	}
	// 内置来源保持原有连接池，不受影响。
	req, err := svc.NewSourceRequest(http.MethodGet, audio.URL+"/full", "qq", "bytes=0-9")
	if err != nil {
		t.Fatal(err)
	}
	resp, err := svc.SourceClient("qq", true).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent || svc.SourceClient("qq", true).Transport != PlaybackTransport || svc.SourceClient("qq", false) != svc.playback.client {
		t.Fatalf("内置来源客户端改变: %d", resp.StatusCode)
	}
	if _, err := svc.NewSourceRequest(http.MethodGet, "file:///etc/passwd", testPluginID, ""); err == nil {
		t.Fatal("插件地址必须是 http(s)")
	}
}

func TestPluginWithoutStreamerFallsBack(t *testing.T) {
	svc, _ := testPlayback(t)
	// 插件被停用（不在注册表中）后，它的歌曲只能换源，不能退回内置取流。
	usePlugins(t, svc)
	var downloads atomic.Int32
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { downloads.Add(1); return "", errors.New("unexpected") }
	}
	if res, err := svc.Resolve(model.Song{ID: "gone", Source: testPluginID, Duration: 180}); err == nil || res != nil || downloads.Load() != 0 {
		t.Fatalf("已停用插件的歌曲不能走内置取流: %+v %v downloads=%d", res, err, downloads.Load())
	}
}

// 真实插件（goja）经 Manager 注册后走完搜索、歌词和播放验证。插件本身不发请求，
// 只拼出指向 httptest 的地址，测试不联网。
func TestInstalledPluginEndToEnd(t *testing.T) {
	svc, _ := testPlayback(t)
	audio, requests := pluginAudio(t)
	allowPluginLoopback(svc)
	registry := provider.NewRegistry()
	svc.SetProviders(registry)
	code := `const BASE = ` + strconv.Quote(audio.URL) + `;
module.exports = {
  platform: "演示 Demo",
  search: async (query, page, type) => ({ isEnd: true, data: [{ id: 42, title: query, artist: "歌手", quality: { hq: true } }] }),
  getMediaSource: async (item, quality) => ({
    url: BASE + "/full?id=" + item.id + "&q=" + quality + "&hq=" + (item.quality && item.quality.hq),
    headers: { "X-Token": "t-" + item.id, Host: "evil.example" },
    userAgent: "DemoUA/1.0",
  }),
  getLyric: async (item) => ({ rawLrc: "[00:00.00]" + item.title }),
};`
	manager := plugin.NewManager(t.TempDir(), registry)
	status, err := manager.Install(context.Background(), code, "file")
	if err != nil || status.ID != testPluginID {
		t.Fatalf("安装插件失败: %+v %v", status, err)
	}
	if infos := svc.PluginSearchSources(); len(infos) != 1 || infos[0].ID != testPluginID || infos[0].Name != "演示 Demo" {
		t.Fatalf("可搜索插件列表错误: %+v", infos)
	}

	var songs []model.Song
	if err := svc.Search(context.Background(), "晴天", "song", []string{testPluginID}, func(c SearchChunk) { songs = append(songs, c.Songs...) }); err != nil || len(songs) != 1 {
		t.Fatalf("插件搜索失败: %+v %v", songs, err)
	}
	song := songs[0]
	if song.ID != "42" || song.Source != testPluginID || song.Duration != 0 || !strings.Contains(song.Extra[PluginItemExtra], `"hq":true`) {
		t.Fatalf("插件歌曲转换错误: %+v", song)
	}
	if lrc := svc.Lyric(&song); lrc != "[00:00.00]晴天" {
		t.Fatalf("插件歌词错误: %q", lrc)
	}
	res, err := svc.Resolve(song)
	if err != nil || res.Song.Duration != 180 || res.Song.URL != audio.URL+"/full?id=42&q=standard&hq=true" || !svc.IsVerifiedFull(res.Song) {
		t.Fatalf("插件歌曲播放验证失败: %+v %v", res, err)
	}
	seen := requests()
	if len(seen) == 0 || seen[0].header.Get("X-Token") != "t-42" || seen[0].header.Get("User-Agent") != "DemoUA/1.0" {
		t.Fatalf("插件请求头未用于探测: %+v", seen)
	}

	// 停用后插件歌曲不再取流，也不参与默认搜索。
	if _, err := manager.SetEnabled(testPluginID, false); err != nil {
		t.Fatal(err)
	}
	if len(svc.PluginSearchSources()) != 0 {
		t.Fatal("停用的插件仍参与搜索")
	}
}

func TestStreamHeaderStoreFiltersAndExpires(t *testing.T) {
	store := newStreamHeaderStore()
	store.put(testPluginID, "https://cdn.example/a", http.Header{
		"x-sign": {"1"}, "Cookie": {"k=v"}, "Host": {"evil"}, "Range": {"bytes=1-"}, "Bad Name": {"x"}, "X-Line": {"a\r\nInjected: 1"}, "X-": {"empty"},
	})
	got := store.get(testPluginID, "https://cdn.example/a")
	if len(got) != 2 || got.Get("X-Sign") != "1" || got.Get("Cookie") != "k=v" {
		t.Fatalf("请求头白名单错误: %v", got)
	}
	got.Set("X-Sign", "changed")
	if store.get(testPluginID, "https://cdn.example/a").Get("X-Sign") != "1" {
		t.Fatal("取出的请求头必须是副本")
	}
	store.put(testPluginID, "https://cdn.example/a", nil)
	if store.get(testPluginID, "https://cdn.example/a") != nil {
		t.Fatal("同一地址不再需要请求头时应清除旧记录")
	}
	store.put(testPluginID, "https://cdn.example/b", http.Header{"X-A": {"1"}})
	store.mu.Lock()
	item := store.items[streamHeaderKey(testPluginID, "https://cdn.example/b")]
	item.expires = time.Now().Add(-time.Second)
	store.items[streamHeaderKey(testPluginID, "https://cdn.example/b")] = item
	store.mu.Unlock()
	if store.get(testPluginID, "https://cdn.example/b") != nil {
		t.Fatal("过期的请求头不能继续使用")
	}
	for i := range streamHeaderLimit + 10 {
		store.put(testPluginID, "https://cdn.example/"+strings.Repeat("x", i), http.Header{"X-A": {"1"}})
	}
	if len(store.items) > streamHeaderLimit {
		t.Fatalf("请求头记录超过上限: %d", len(store.items))
	}
}

// 插件的 getMediaSource 正常结束但没给地址（会员曲目、已下架）与内置来源返回空
// 地址一样是确定的失败：地址结果缓存 5 秒，解析以"暂未找到完整音源"结束并缓存，
// 不当作可重试的暂时失败反复调用插件。
func TestPluginWithoutStreamAddressIsDefinitive(t *testing.T) {
	svc, _ := testPlayback(t)
	var calls atomic.Int32
	usePlugins(t, svc, &fakePlugin{id: testPluginID, stream: func(context.Context, provider.Track, provider.Quality) (provider.Stream, error) {
		calls.Add(1)
		return provider.Stream{}, fmt.Errorf("getMediaSource: 没有返回播放地址: %w", provider.ErrNoStream)
	}})
	// 歌名为空：没有换源候选，结果只取决于插件自己。
	song := model.Song{ID: "vip", Source: testPluginID, Duration: 180}
	for i := 0; i < 2; i++ {
		if _, _, err := svc.playback.playURL(context.Background(), song); !errors.Is(err, errNoPlaybackURL) || IsPlaybackTransient(err) {
			t.Fatalf("playURL #%d err = %v, want errNoPlaybackURL", i+1, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("5 秒内重复取流仍调用插件: %d", calls.Load())
	}
	for i := 0; i < 2; i++ {
		res, err := svc.Resolve(song)
		if res != nil || !errors.Is(err, errNoCompleteAudio) || IsPlaybackTransient(err) {
			t.Fatalf("Resolve #%d = %+v, %v; want definitive errNoCompleteAudio", i+1, res, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("确定的失败应被缓存: getMediaSource 调用 %d 次", calls.Load())
	}

	// 对照：脚本异常、HTTP 失败仍是暂时失败，不缓存。
	var flaky atomic.Int32
	usePlugins(t, svc, &fakePlugin{id: testPluginID, stream: func(context.Context, provider.Track, provider.Quality) (provider.Stream, error) {
		flaky.Add(1)
		return provider.Stream{}, errors.New("getMediaSource: Request failed with status code 500")
	}})
	other := model.Song{ID: "flaky", Source: testPluginID, Duration: 180}
	for i := 0; i < 2; i++ {
		if _, err := svc.Resolve(other); !IsPlaybackTransient(err) {
			t.Fatalf("Resolve #%d err = %v, want transient", i+1, err)
		}
	}
	if flaky.Load() != 2 {
		t.Fatalf("暂时失败不应缓存: getMediaSource 调用 %d 次", flaky.Load())
	}
}

// 真实插件（goja）返回 null / {} 时，provider.ErrNoStream 经插件包传到播放链路。
func TestInstalledPluginWithoutAddressIsDefinitive(t *testing.T) {
	svc, _ := testPlayback(t)
	registry := provider.NewRegistry()
	svc.SetProviders(registry)
	manager := plugin.NewManager(t.TempDir(), registry)
	code := `module.exports = {
  platform: "演示 Demo",
  getMediaSource: async (item) => (item.id === "empty" ? {} : null),
};`
	if _, err := manager.Install(context.Background(), code, "file"); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"null", "empty"} {
		res, err := svc.Resolve(model.Song{ID: id, Source: testPluginID, Duration: 180})
		if res != nil || !errors.Is(err, errNoCompleteAudio) || IsPlaybackTransient(err) {
			t.Fatalf("%s: Resolve = %+v, %v; want definitive errNoCompleteAudio", id, res, err)
		}
	}
}

// 换源时插件候选借用原曲时长（240 秒）验证失败后，同一地址连同借来的时长被缓存。
// 之后直接播放这首插件歌曲（目录时长未知）不能沿用别人的期望，应按未知时长规则
// （实测 ≥ 65 秒）通过。
func TestFailedSwitchDoesNotLendDurationToDirectPluginPlay(t *testing.T) {
	svc, _ := testPlayback(t)
	audio, _ := pluginAudio(t)
	allowPluginLoopback(svc)
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { return "", errors.New("native unavailable") }
	}
	usePlugins(t, svc, &fakePlugin{id: testPluginID,
		search: func(context.Context, string, int, provider.SearchType) (provider.SearchResult, error) {
			return provider.SearchResult{Tracks: []provider.Track{{ID: "p1", Title: "测试歌曲", Artist: "原唱歌手", Ext: map[string]string{"item": `{"id":"p1"}`}}}}, nil
		},
		stream: func(context.Context, provider.Track, provider.Quality) (provider.Stream, error) {
			return provider.Stream{URL: audio.URL + "/full"}, nil // 完整的 180 秒录音
		},
	})
	orig := sampleSong("qq", "orig")
	orig.Duration = 240
	if res, err := svc.Resolve(orig); err == nil || res != nil {
		t.Fatalf("180 秒的插件候选不能替代 240 秒的原曲: %+v", res)
	}
	res, err := svc.Resolve(model.Song{ID: "p1", Source: testPluginID, Name: "测试歌曲", Artist: "原唱歌手"})
	if err != nil || res.Song.Duration != 180 || !svc.IsVerifiedFull(res.Song) {
		t.Fatalf("直接播放完整的插件歌曲应通过: %+v %v", res, err)
	}
}

// 删除插件后同一个 ID 可能分给另一个平台。它留下的搜索结果、歌词、解析结果
// （包括其他歌曲换源到它的结果）、整曲证明与请求头都要忘掉，正在使用旧证明的
// 响应也随之失效；其他来源的缓存不受影响。
func TestForgetSourceDropsEverythingOfThatSource(t *testing.T) {
	svc := NewService("")
	gone, kept := "plugin-fm", "plugin-fm2"
	song := testRecordFull(t, svc, model.Song{ID: "1001", Source: gone, Name: "晴天", Artist: "周杰伦", Duration: 180}, "https://cdn.example/a.mp3")
	other := testRecordFull(t, svc, model.Song{ID: "1001", Source: kept, Name: "晴天", Artist: "周杰伦", Duration: 180}, "https://cdn.example/b.mp3")
	lease := svc.AcquirePlaybackLease(song)
	if lease == nil {
		t.Fatal("no lease for the fixture proof")
	}
	defer lease.Release()
	svc.cache.Set("search:music:"+gone+":晴天", SearchChunk{Source: gone}, time.Minute)
	svc.cache.Set("search:music:"+kept+":晴天", SearchChunk{Source: kept}, time.Minute)
	svc.cache.Set("lyric:"+gone+":1001", "old lyric", time.Minute)
	svc.cache.Set("lyric:qq:1001", "qq lyric", time.Minute)
	svc.playback.cache.Set("resolve:qq:1001", resolutionOutcome{resolved: &Resolved{Song: song, Switched: true}}, time.Minute)
	svc.playback.cache.Set("resolve:qq:1002", resolutionOutcome{resolved: &Resolved{Song: other, Switched: true}}, time.Minute)
	svc.playback.cache.Set("probe:"+gone+":https://cdn.example/a.mp3", audioProbe{duration: 180}, time.Minute)
	svc.playback.streamHeaders.put(gone, "https://cdn.example/a.mp3", http.Header{"Referer": {"https://a.example/"}})
	svc.playback.streamHeaders.put(kept, "https://cdn.example/b.mp3", http.Header{"Referer": {"https://b.example/"}})

	svc.ForgetSource(gone)

	for _, key := range []string{"search:music:" + gone + ":晴天", "lyric:" + gone + ":1001"} {
		if _, ok := svc.cache.Get(key); ok {
			t.Errorf("%s is still cached", key)
		}
	}
	for _, key := range []string{"resolve:qq:1001", "probe:" + gone + ":https://cdn.example/a.mp3", "full:" + gone + ":1001"} {
		if _, ok := svc.playback.cache.Get(key); ok {
			t.Errorf("%s is still cached", key)
		}
	}
	if svc.IsVerifiedFull(song) || lease.Valid(song) {
		t.Error("the forgotten source's playback proof still authorizes streaming")
	}
	if h := svc.playback.streamHeaders.get(gone, "https://cdn.example/a.mp3"); h != nil {
		t.Errorf("headers of the forgotten source: %v", h)
	}

	for _, key := range []string{"search:music:" + kept + ":晴天", "lyric:qq:1001"} {
		if _, ok := svc.cache.Get(key); !ok {
			t.Errorf("%s of another source was dropped", key)
		}
	}
	if _, ok := svc.playback.cache.Get("resolve:qq:1002"); !ok || !svc.IsVerifiedFull(other) {
		t.Error("another source's resolution or proof was dropped")
	}
	if h := svc.playback.streamHeaders.get(kept, "https://cdn.example/b.mp3"); h == nil {
		t.Error("another source's headers were dropped")
	}
}
