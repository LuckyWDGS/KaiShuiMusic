package music

// 插件来源接入现有链路（技术规格 §11.9）。插件经 provider.Registry 提供搜索、
// 取流和歌词；取到的地址仍走与内置来源相同的探测与整曲验证，但上游请求只
// 带插件声明的请求头，并经过 netguard 客户端，插件不能借播放地址让服务端
// 访问本机或局域网。

import (
	"context"
	"errors"
	"log"
	"math"
	"net/http"
	"net/textproto"
	"strings"
	"sync"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
)

const (
	// pluginSourcePrefix 与 plugin.IDFor 生成的 ID 前缀一致。按前缀而不是注册表
	// 判断来源类型：插件被停用或删除后，它的歌曲也不能退回内置来源的请求方式
	// （平台 Cookie、共用连接池）。
	pluginSourcePrefix = "plugin-"
	// PluginItemExtra 是 model.Song.Extra 中保存插件原始条目（MusicItem JSON）的键。
	PluginItemExtra = "plugin_item"
	// providerExtItem 与 plugin.ExtItem 一致：provider.Track.Ext 中的原始条目。
	providerExtItem = "item"

	// 目录未给时长时，插件来源的实测时长至少 65 秒，拒绝 30/60 秒试听。
	pluginMinUnknownDuration = 65
	pluginMaxRedirects       = 5
	// 请求头比地址缓存晚一点写入、早一点读取；多留一点时间，避免仍有效的
	// 播放证明引用到已过期的请求头。
	streamHeaderTTL   = resolveTTL + 10*time.Second
	streamHeaderLimit = 512
)

// IsPluginSource reports whether source is a user-installed plugin.
func IsPluginSource(source string) bool { return strings.HasPrefix(source, pluginSourcePrefix) }

// SetProviders makes the service (search, lyrics, playback and cross-source
// switching) use the plugins registered in r. A nil registry disables plugins.
func (s *Service) SetProviders(r *provider.Registry) {
	if s == nil || s.playback == nil {
		return
	}
	s.playback.providers.Store(r)
}

// PluginSearchSources lists the enabled plugins that take part in song
// search, in the order they are searched.
func (s *Service) PluginSearchSources() []provider.Info {
	if s == nil {
		return nil
	}
	registry := s.playback.registry()
	var out []provider.Info
	for _, id := range pluginSearchers(registry) {
		if p, ok := registry.Get(id); ok {
			out = append(out, p.Info())
		}
	}
	return out
}

// ForgetSource drops everything the service has cached for source: search
// results, lyrics, resolved songs and addresses (including resolutions of
// other songs that switched to it), probes, playback proofs and the request
// headers recorded with its addresses. Plugin IDs are slugs, so the ID of a
// deleted plugin can later belong to a different platform whose songs reuse
// the same IDs; they must not inherit any of this.
func (s *Service) ForgetSource(source string) {
	if s == nil || source == "" {
		return
	}
	match := func(key string, value any) bool {
		if keyNamesSource(key, source) {
			return true
		}
		switch v := value.(type) {
		case resolutionOutcome:
			return v.resolved != nil && v.resolved.Song.Source == source
		case fullProof:
			return v.song.Source == source
		}
		return false
	}
	s.cache.DeleteMatching(match)
	if s.playback != nil {
		s.playback.cache.DeleteMatching(match)
		s.playback.streamHeaders.forget(source)
	}
}

// keyNamesSource reports whether one of the colon-separated parts of a cache
// key ("search:music:<source>:<keyword>", "resolve:<source>:<id>",
// "probe:<source>:<address>", ...) is source. Matching a keyword that happens
// to equal source only drops one more cache entry.
func keyNamesSource(key, source string) bool {
	for part := range strings.SplitSeq(key, ":") {
		if part == source {
			return true
		}
	}
	return false
}

func (p *playbackResolver) registry() *provider.Registry {
	if p == nil {
		return nil
	}
	return p.providers.Load()
}

func pluginSearchers(r *provider.Registry) []string {
	return pluginIDs(r.Searchers())
}

func pluginIDs(ids []string) []string {
	out := ids[:0:0]
	for _, id := range ids {
		if IsPluginSource(id) {
			out = append(out, id)
		}
	}
	return out
}

// ---------- 搜索与歌词 ----------

func (s *Service) searchPlugin(src, keyword string) ([]model.Song, error) {
	searcher, ok := s.playback.registry().Searcher(src)
	if !ok {
		return nil, nil
	}
	// 搜索在后台完成并写入缓存，不随单个请求取消；上限与内置平台相同。
	ctx, cancel := context.WithTimeout(context.Background(), searchTimeout)
	defer cancel()
	res, err := searcher.Search(ctx, keyword, 1, provider.SearchMusic)
	if err != nil {
		logPluginError(src, "搜索", err)
		return nil, err
	}
	return songsFromTracks(src, res.Tracks), nil
}

func (s *Service) pluginLyric(song model.Song) (string, error) {
	lyricist, ok := s.playback.registry().Lyricist(song.Source)
	if !ok {
		return "", provider.ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(context.Background(), searchTimeout)
	defer cancel()
	lyric, err := lyricist.Lyric(ctx, pluginTrack(song))
	if err != nil {
		logPluginError(song.Source, "获取歌词", err)
		return "", err
	}
	return lyric.LRC, nil
}

// songsFromTracks 把插件结果转换为旧链路的 model.Song（§11.3）。
func songsFromTracks(src string, tracks []provider.Track) []model.Song {
	songs := make([]model.Song, 0, len(tracks))
	for _, t := range tracks {
		if t.ID == "" {
			continue
		}
		song := model.Song{ID: t.ID, Source: src, Name: t.Title, Artist: t.Artist, Album: t.Album, Cover: t.Cover, Duration: max(t.Duration, 0)}
		if item := t.Ext[providerExtItem]; item != "" {
			song.Extra = map[string]string{PluginItemExtra: item}
		}
		songs = append(songs, song)
	}
	return songs
}

// pluginTrack 只回传插件自己的原始条目；解析器内部的 Extra 标记（换源、实际
// 取流 ID 等）不进入 Ext。条目来自客户端，插件按不可信输入处理。
func pluginTrack(song model.Song) provider.Track {
	t := provider.Track{ID: song.ID, Provider: song.Source, Title: song.Name, Artist: song.Artist, Album: song.Album, Cover: song.Cover, Duration: max(song.Duration, 0)}
	if item := song.Extra[PluginItemExtra]; item != "" {
		t.Ext = map[string]string{providerExtItem: item}
	}
	return t
}

func logPluginError(src, what string, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	// 错误信息可能来自插件脚本：截断并去掉控制字符，保持日志单行。
	msg := strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, err.Error())
	log.Printf("[plugin %s] %s失败：%.300s", src, what, msg)
}

// ---------- 取流 ----------

// pluginPlayURL 通过插件的 getMediaSource 取地址，并按地址记录插件给的请求头。
// 客户端带来的 Song.URL 不复用：播放地址只能来自插件本身。
func (p *playbackResolver) pluginPlayURL(ctx context.Context, song model.Song) urlResult {
	streamer, ok := p.registry().Streamer(song.Source)
	if !ok {
		return urlResult{err: errNoPlaybackURL}
	}
	track := pluginTrack(song)
	work, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	stream, err := upstreamCall(work, p, song.Source, sourceTimeout, func() (provider.Stream, error) {
		return streamer.Stream(work, track, provider.QualityStandard)
	})
	if err != nil {
		logPluginError(song.Source, "取流", err)
		// 插件确实执行完、只是没给出地址（MusicFree 插件通常以此表示会员曲目或已下架），
		// 与内置来源返回空地址一样是确定的失败；超时、取消、插件正忙、HTTP 与脚本异常
		// 仍按暂时失败处理。
		if errors.Is(err, provider.ErrNoStream) || errors.Is(err, provider.ErrUnsupported) {
			return urlResult{err: errNoPlaybackURL}
		}
		return urlResult{err: playbackFailure(err)}
	}
	if !validPlaybackURL(stream.URL) {
		return urlResult{err: errNoPlaybackURL}
	}
	p.streamHeaders.put(song.Source, stream.URL, stream.Header)
	song.URL = stream.URL
	return urlResult{song: song, url: stream.URL}
}

// acceptFullDuration 是整曲时长规则：插件来源目录时长未知时要求实测 ≥ 65 秒，
// 其它情况与内置来源相同（目录时长已知时比对容差，未知时不接受）。
func acceptFullDuration(song model.Song, actual float64) bool {
	if IsPluginSource(song.Source) && song.Duration <= 0 {
		return fullDurationMatches(0, actual, true) && actual >= pluginMinUnknownDuration
	}
	return fullDurationMatches(song.Duration, actual, false)
}

func roundedDuration(seconds float64) int {
	return int(math.Round(seconds))
}

// ---------- 上游请求 ----------

// NewSourceRequest builds the upstream request for an audio address of
// source. Built-in sources keep core.BuildSourceRequest (platform Referer,
// User-Agent and cookies). Plugin sources get a plain request carrying only
// the headers the plugin returned with that address, never platform cookies.
// s may be nil; plugin requests then carry no recorded headers.
func (s *Service) NewSourceRequest(method, address, source, rangeHeader string) (*http.Request, error) {
	var p *playbackResolver
	if s != nil {
		p = s.playback
	}
	return p.newSourceRequest(method, address, source, rangeHeader)
}

// SourceClient returns the HTTP client for audio requests of source.
// Built-in sources share PlaybackTransport: a probe client with a short
// overall timeout, or a streaming client without one. Plugin sources always
// get the SSRF-safe netguard client (no overall timeout; callers bound probes
// through the request context). s may be nil.
func (s *Service) SourceClient(source string, streaming bool) *http.Client {
	var p *playbackResolver
	if s != nil {
		p = s.playback
	}
	return p.sourceClient(source, streaming)
}

var (
	builtinProbeClient  = &http.Client{Timeout: 2 * time.Second, Transport: PlaybackTransport}
	builtinStreamClient = &http.Client{Transport: PlaybackTransport}
	defaultPluginNet    = sync.OnceValue(newPluginNet)
)

func (p *playbackResolver) newSourceRequest(method, address, source, rangeHeader string) (*http.Request, error) {
	if !IsPluginSource(source) {
		return core.BuildSourceRequest(method, address, source, rangeHeader)
	}
	if !validPlaybackURL(address) {
		return nil, errors.New("插件播放地址必须是 http(s) URL")
	}
	req, err := http.NewRequest(method, address, nil)
	if err != nil {
		return nil, err
	}
	if p != nil {
		for name, values := range p.streamHeaders.get(source, address) {
			req.Header[name] = append([]string(nil), values...)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", core.UA_Common)
	}
	if rangeHeader != "" {
		req.Header.Set("Range", rangeHeader)
	}
	return req, nil
}

func (p *playbackResolver) sourceClient(source string, streaming bool) *http.Client {
	if IsPluginSource(source) {
		if p != nil && p.pluginNet != nil {
			return p.pluginNet.client
		}
		return defaultPluginNet().client
	}
	if streaming {
		return builtinStreamClient
	}
	if p != nil && p.client != nil {
		return p.client
	}
	return builtinProbeClient
}

// pluginNet 是插件来源的探测与代理客户端：不使用环境代理，连接时检查解析出的
// 地址并直连检查过的 IP，重定向逐跳检查，每次请求前还会再检查目标 URL（协议、
// 账号信息）。探测和播放共用同一个连接池。
type pluginNet struct {
	guard  *netguard.Guard
	client *http.Client
}

func newPluginNet() *pluginNet {
	guard := netguard.New()
	client := guard.Client(netguard.ClientOptions{MaxRedirects: pluginMaxRedirects})
	client.Transport = checkedTransport{guard: guard, next: client.Transport}
	return &pluginNet{guard: guard, client: client}
}

type checkedTransport struct {
	guard *netguard.Guard
	next  http.RoundTripper
}

func (t checkedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.guard.CheckURL(req.Context(), req.URL); err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, err
	}
	return t.next.RoundTrip(req)
}

// streamHeaderStore 记录插件随播放地址返回的请求头，按（来源, 地址）索引，
// 与地址缓存同步过期。
type streamHeaderStore struct {
	mu    sync.Mutex
	items map[string]streamHeaderEntry
}

type streamHeaderEntry struct {
	header  http.Header
	expires time.Time
}

func newStreamHeaderStore() *streamHeaderStore {
	return &streamHeaderStore{items: make(map[string]streamHeaderEntry)}
}

func streamHeaderKey(source, address string) string { return source + "\x00" + address }

func (s *streamHeaderStore) put(source, address string, header http.Header) {
	if s == nil {
		return
	}
	header = pluginStreamHeader(header)
	key := streamHeaderKey(source, address)
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(header) == 0 {
		// 同一地址这次不再需要请求头时，旧记录也不能继续附加。
		delete(s.items, key)
		return
	}
	if _, replacing := s.items[key]; !replacing && len(s.items) >= streamHeaderLimit {
		oldest := ""
		for k, item := range s.items {
			if !now.Before(item.expires) {
				delete(s.items, k)
				continue
			}
			if oldest == "" || item.expires.Before(s.items[oldest].expires) {
				oldest = k
			}
		}
		if len(s.items) >= streamHeaderLimit && oldest != "" {
			delete(s.items, oldest)
		}
	}
	s.items[key] = streamHeaderEntry{header: header, expires: now.Add(streamHeaderTTL)}
}

// forget drops every header recorded for source.
func (s *streamHeaderStore) forget(source string) {
	if s == nil {
		return
	}
	prefix := streamHeaderKey(source, "")
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range s.items {
		if strings.HasPrefix(key, prefix) {
			delete(s.items, key)
		}
	}
}

func (s *streamHeaderStore) get(source, address string) http.Header {
	if s == nil {
		return nil
	}
	key := streamHeaderKey(source, address)
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.items[key]
	if !ok {
		return nil
	}
	if !time.Now().Before(item.expires) {
		delete(s.items, key)
		return nil
	}
	return item.header.Clone()
}

// pluginStreamHeader 再次执行 §11.4 的白名单：只保留 User-Agent、Referer、
// Origin、Cookie、Authorization 和 X- 开头的头；Host、Range、Connection 等由
// 服务端设置。Provider 的输出同样视为不可信。
func pluginStreamHeader(in http.Header) http.Header {
	out := http.Header{}
	for name, values := range in {
		if !validHeaderName(name) {
			continue
		}
		canonical := textproto.CanonicalMIMEHeaderKey(name)
		switch canonical {
		case "User-Agent", "Referer", "Origin", "Cookie", "Authorization":
		default:
			if !strings.HasPrefix(canonical, "X-") || len(canonical) <= 2 {
				continue
			}
		}
		for _, value := range values {
			if validHeaderValue(value) {
				out[canonical] = append(out[canonical], value)
			}
		}
	}
	return out
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0 {
			continue
		}
		return false
	}
	return true
}

func validHeaderValue(value string) bool {
	if len(value) > 8<<10 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if c := value[i]; c < 0x20 && c != '\t' || c == 0x7f {
			return false
		}
	}
	return true
}
