package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/music"
	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/soda"
)

// handleStream 代理音频流供 <audio> 播放，支持 Range 拖动。
// 逻辑移植自 go-music-dl 的 /download?stream=1。
func (s *Server) handleStream(w http.ResponseWriter, r *http.Request) {
	setStreamSecurityHeaders(w.Header())
	q := r.URL.Query()
	duration, err := strconv.Atoi(q.Get("duration"))
	if q.Get("duration") != "" && (err != nil || duration < 0 || duration > 24*60*60) {
		http.Error(w, "invalid duration", http.StatusBadRequest)
		return
	}
	song := &model.Song{
		ID:       q.Get("id"),
		Source:   q.Get("source"),
		Name:     q.Get("name"),
		Artist:   q.Get("artist"),
		Album:    q.Get("album"),
		Cover:    q.Get("cover"),
		Duration: duration,
	}
	if raw := q.Get("extra"); raw != "" {
		_ = json.Unmarshal([]byte(raw), &song.Extra)
	}
	if song.ID == "" || song.Source == "" {
		http.Error(w, "missing params", http.StatusBadRequest)
		return
	}
	key := streamCacheKey(*song)
	if s.diskAudio.serve(w, r, key) {
		return
	}
	verified, err := s.music.VerifyPlaybackContext(r.Context(), *song)
	if music.IsPlaybackTransient(err) {
		http.Error(w, "audio source temporarily unavailable", http.StatusServiceUnavailable)
		return
	}
	if err != nil || verified.URL == "" {
		http.Error(w, "no complete audio source", http.StatusNotFound)
		return
	}
	song = &verified
	key = streamCacheKey(verified)
	capture, releaseCapture := s.captureAudio(*song, key)
	defer releaseCapture()

	if song.Source == "soda" {
		info, err := s.music.SodaInfoContext(r.Context(), song)
		if err != nil {
			http.Error(w, "soda info error", http.StatusBadGateway)
			return
		}
		if info.Preview || info.URL != song.URL || !s.music.IsVerifiedFull(*song) {
			http.Error(w, "no complete audio source", http.StatusNotFound)
			return
		}
		if strings.TrimSpace(info.PlayAuth) != "" {
			// 加密音频需要整段下载后解密，缓存最近几首，避免拖动进度时重复下载
			data, err := s.audio.load(r.Context(), audioMemoryKey(*song), func(ctx context.Context) ([]byte, error) { return fetchSodaAudio(ctx, info) })
			if err != nil {
				http.Error(w, "soda stream error", http.StatusBadGateway)
				return
			}
			s.serveDecryptedAudioCaptured(w, r, *song, key, data, capture)
			return
		}
	}

	// 使用刚验证的同一个地址，不能再取一次 URL 而播放未经验证的替代流。
	proxyAudioCaptured(w, r, s.music, song.URL, song.Source, capture)
}

// Reserve the bounded disk capture before acquiring its proof lease. Explicit
// invalidation can then revoke either side of the authorization/begin boundary.
func (s *Server) captureAudio(song model.Song, key string) (*audioCapture, func()) {
	capture := s.diskAudio.capture(key, song.URL)
	if capture == nil {
		return nil, func() {}
	}
	lease := s.music.AcquirePlaybackLease(song)
	if lease == nil {
		capture.release()
		return nil, func() {}
	}
	capture.valid = func() bool { return lease.Valid(song) }
	capture.guard = func(commit func()) bool { return lease.Guard(song, commit) }
	return capture, func() { capture.release(); lease.Release() }
}

// 官方整曲元数据不能代替实际解密结果的容器校验。必须在写出响应头和
// 任何音频字节前检查，隐藏试听、截断与未知格式不能被播放或再次缓存。
func (s *Server) serveDecryptedAudio(w http.ResponseWriter, r *http.Request, song model.Song, key string, data []byte) {
	capture, release := s.captureAudio(song, key)
	defer release()
	s.serveDecryptedAudioCaptured(w, r, song, key, data, capture)
}

func (s *Server) serveDecryptedAudioCaptured(w http.ResponseWriter, r *http.Request, song model.Song, key string, data []byte, capture *audioCapture) {
	if !music.CompleteAudio(song, data) {
		s.music.RevokePlaybackProof(song)
		s.audio.invalidate(streamCacheKey(song))
		s.diskAudio.invalidate(key)
		http.Error(w, "no complete audio source", http.StatusNotFound)
		return
	}
	contentType := core.AudioMimeByExt(core.DetectAudioExt(data))
	if core.DetectAudioExtBySignature(data) == "" {
		if detected := http.DetectContentType(data); streamAudioTypes[detected] {
			contentType = detected
		}
	}
	setStreamSecurityHeaders(w.Header())
	w.Header().Set("Content-Type", contentType)
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	_ = http.NewResponseController(w).Flush()
	if r.Context().Err() == nil && capture.authorized() {
		writer := capture.begin(contentType, int64(len(data)))
		_, _ = writer.Write(data)
		writer.finish(r.Context().Err() == nil)
	}
}

// streamCacheKey keeps a supplemental provider's verified bytes separate from
// the native platform entry. A platform ID can be identical across providers,
// while the signed URLs and returned recordings are independent.
func streamCacheKey(song model.Song) string {
	key := song.Source + ":" + song.ID
	// 插件歌曲的 Extra 来自客户端，补充接口标记对它没有意义，不参与缓存键。
	if provider := strings.TrimSpace(song.Extra["playback_provider"]); provider != "" && !music.IsPluginSource(song.Source) {
		key += ":via:" + provider
		if provider == "gdstudio" {
			id := song.Extra["gdstudio_url_id"]
			if id == "" {
				id = song.ID
			}
			// Always qualify GD bytes, including the default ID. Legacy files
			// lack this identity and may contain another URL-ID's recording.
			key += ":url-id:" + url.QueryEscape(id)
		}
	}
	return key
}

func audioMemoryKey(song model.Song) string {
	return fmt.Sprintf("%s:url:%x", streamCacheKey(song), sha256.Sum256([]byte(song.URL)))
}

// 连接复用、连接/响应头限时；读取音频不设整曲总超时，切歌由请求 context 中止。
var audioHTTPClient = &http.Client{Transport: music.PlaybackTransport}

// 浏览器的 Range 请求直接交给 CDN，省去每次额外探测和 SDK 的 16 路并发分块下载。
func proxyAudio(w http.ResponseWriter, r *http.Request, downloadURL, source string) {
	proxyAudioCached(w, r, downloadURL, source, nil, "", false)
}

func proxyAudioCached(w http.ResponseWriter, r *http.Request, downloadURL, source string, cache *audioFileCache, key string, verified bool) {
	proxyAudioWithProof(w, r, downloadURL, source, cache, key, func() bool { return verified })
}

func proxyAudioWithProof(w http.ResponseWriter, r *http.Request, downloadURL, source string, cache *audioFileCache, key string, verified func() bool) {
	capture := cache.capture(key, downloadURL)
	defer capture.release()
	if capture != nil {
		capture.valid = verified
		capture.guard = func(commit func()) bool {
			if !verified() {
				return false
			}
			commit()
			return true
		}
	}
	proxyAudioCaptured(w, r, nil, downloadURL, source, capture)
}

// svc 提供按来源构造的上游请求与客户端：插件来源只带插件记录的请求头，并走
// netguard 客户端；svc 为 nil 时内置来源行为不变，插件来源不带记录的请求头。
func proxyAudioCaptured(w http.ResponseWriter, r *http.Request, svc *music.Service, downloadURL, source string, capture *audioCapture) {
	req, err := svc.NewSourceRequest(http.MethodGet, downloadURL, source, r.Header.Get("Range"))
	if err != nil {
		http.Error(w, "upstream request error", http.StatusBadGateway)
		return
	}
	req = req.WithContext(r.Context())
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := svc.SourceClient(source, true).Do(req)
	if err != nil {
		http.Error(w, "upstream stream error", http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent && resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		http.Error(w, "audio source unavailable", http.StatusBadGateway)
		return
	}
	for _, key := range []string{"Content-Length", "Content-Range", "Accept-Ranges", "ETag", "Last-Modified"} {
		if value := resp.Header.Get(key); value != "" {
			w.Header().Set(key, value)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	setStreamSecurityHeaders(w.Header())
	w.Header().Set("Content-Type", streamContentType(resp.Header.Get("Content-Type"), downloadURL))
	w.WriteHeader(resp.StatusCode)
	// 立即返回响应头和首批字节，小片段无需等默认响应缓冲区填满。
	_ = http.NewResponseController(w).Flush()
	var writer *audioFileWriter
	var destination io.Writer = flushingWriter{w}
	if size, complete := completeAudioResponse(resp); capture != nil && capture.address == downloadURL && capture.authorized() && complete {
		initialized := false
		destination = io.MultiWriter(destination, audioWriteFunc(func(data []byte) (int, error) {
			// The first audio bytes are already flushed before any disk IO.
			if !initialized {
				initialized = true
				if capture.authorized() {
					writer = capture.begin(w.Header().Get("Content-Type"), size)
				}
			}
			return writer.Write(data)
		}))
	}
	_, copyErr := io.CopyBuffer(destination, resp.Body, make([]byte, 32*1024))
	writer.finish(copyErr == nil && r.Context().Err() == nil)
}

// streamAudioTypes are the media types /api/stream (and the disk cache) send
// as they are. The upstream may be chosen by a plugin and the response comes
// from the app's own origin, so the upstream header is never copied: with
// "audio/mpeg, text/html" Chromium uses the last value and renders HTML, and a
// "+xml" subtype is parsed as XML; a navigation to the stream URL would then
// run script that can call the loopback-only endpoints.
var streamAudioTypes = map[string]bool{
	"audio/mpeg": true, "audio/mp3": true, "audio/mp4": true, "audio/x-m4a": true,
	"audio/aac": true, "audio/aacp": true, "audio/x-aac": true,
	"audio/flac": true, "audio/x-flac": true, "audio/ogg": true, "audio/opus": true,
	"audio/wav": true, "audio/wave": true, "audio/x-wav": true, "audio/webm": true,
	"audio/x-ms-wma": true,
}

// streamContentType returns the single Content-Type sent for an upstream
// Content-Type and the address it came from: a listed audio type as its bare
// media type, otherwise the type for the known media type or file extension.
func streamContentType(upstream, downloadURL string) string {
	mediaType, _, err := mime.ParseMediaType(upstream)
	if err == nil {
		if mediaType == "video/mp4" {
			return "audio/mp4"
		}
		if streamAudioTypes[mediaType] {
			return mediaType
		}
	}
	// 部分 QQ CDN 把真实音频标成 form-urlencoded；未知或无法解析的 MIME 也应按
	// 已知媒体类型或文件扩展名正规化，不能直接交给浏览器。
	ext := ""
	if err == nil {
		ext = core.DetectAudioExtByContentType(mediaType)
	}
	if ext == "" {
		if u, err := url.Parse(downloadURL); err == nil {
			ext = strings.TrimPrefix(strings.ToLower(path.Ext(u.Path)), ".")
		}
	}
	if ext == "" {
		ext = "mp3"
	}
	if ext == "mp4" {
		ext = "m4a"
	}
	return core.AudioMimeByExt(ext)
}

// setStreamSecurityHeaders keeps an audio response from being sniffed or run
// as a document when the stream URL is opened directly.
func setStreamSecurityHeaders(h http.Header) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
}

type audioWriteFunc func([]byte) (int, error)

func (write audioWriteFunc) Write(data []byte) (int, error) { return write(data) }

type flushingWriter struct{ http.ResponseWriter }

func (w flushingWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	if err == nil {
		_ = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, err
}

func fetchSodaAudio(ctx context.Context, info *soda.DownloadInfo) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	req, err := core.BuildSourceRequest(http.MethodGet, info.URL, "soda", "")
	if err != nil {
		return nil, err
	}
	resp, err := audioHTTPClient.Do(req.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("soda audio status: %d", resp.StatusCode)
	}
	// 缓存整曲前限制下载体积，避免异常响应耗尽内存。
	const maxAudioBytes = 64 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAudioBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxAudioBytes {
		return nil, errors.New("音频文件过大")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 公开试听路径返回明文音频（无 play_auth），会员整曲需要解密
	if strings.TrimSpace(info.PlayAuth) == "" {
		return data, nil
	}
	return soda.DecryptAudio(data, info.PlayAuth)
}

// audioCache 缓存最近播放的需要整段下载的音频（如汽水），按插入顺序淘汰。
type audioCache struct {
	mu      sync.Mutex
	max     int
	size    int
	order   []string
	items   map[string][]byte
	loading map[string]*audioCall
	slots   chan struct{}
}

type audioCall struct {
	done        chan struct{}
	ctx         context.Context
	cancel      context.CancelFunc
	waiters     int // 由 audioCache.mu 保护
	finished    bool
	invalidated bool
	data        []byte
	err         error
}

func newAudioCache(max int) *audioCache {
	return &audioCache{max: max, items: map[string][]byte{}, loading: map[string]*audioCall{}, slots: make(chan struct{}, 2)}
}

// 删除完整曲目及其各 URL 的旧解密结果，也中止在途下载。加载器完成时仍需
// 比较 call 身份，因此不响应取消的旧请求也不能重新写回或覆盖恢复后的音频。
func (c *audioCache) invalidate(key string) {
	c.invalidateMatching(func(candidate string) bool { return candidate == key || strings.HasPrefix(candidate, key+":url:") })
}

// invalidateSource drops, like invalidate, every song of source.
func (c *audioCache) invalidateSource(source string) {
	c.invalidateMatching(func(candidate string) bool { return cacheKeySource(candidate) == source })
}

func (c *audioCache) invalidateMatching(matches func(string) bool) {
	if c == nil {
		return
	}
	var cancel []context.CancelFunc
	c.mu.Lock()
	for cached, data := range c.items {
		if matches(cached) {
			delete(c.items, cached)
			c.size -= len(data)
		}
	}
	order := c.order[:0]
	for _, cached := range c.order {
		if !matches(cached) {
			order = append(order, cached)
		}
	}
	c.order = order
	for pending, call := range c.loading {
		if matches(pending) {
			delete(c.loading, pending)
			call.invalidated = true
			cancel = append(cancel, call.cancel)
		}
	}
	c.mu.Unlock()
	for _, stop := range cancel {
		stop()
	}
}

// 同曲共享一次下载；一个 Range 请求结束不会中断其它等待者，最后一个等待者
// 取消时则立即停止真实下载，避免已切走的歌曲继续占带宽、内存和下载槽位。
func (c *audioCache) load(ctx context.Context, key string, fetch func(context.Context) ([]byte, error)) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.mu.Lock()
	if data, ok := c.items[key]; ok {
		c.mu.Unlock()
		return data, nil
	}
	call, exists := c.loading[key]
	if !exists {
		work, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		call = &audioCall{done: make(chan struct{}), ctx: work, cancel: cancel}
		c.loading[key] = call
	}
	call.waiters++
	c.mu.Unlock()
	defer c.releaseWaiter(key, call)
	if !exists {
		go func() {
			defer func() {
				if p := recover(); p != nil {
					call.err = fmt.Errorf("音频加载失败: %v", p)
				}
				c.mu.Lock()
				call.finished = true
				if call.invalidated {
					call.data, call.err = nil, context.Canceled
				}
				// 取消的旧下载不能删除或覆盖重新请求同曲时创建的新下载。
				if c.loading[key] == call {
					delete(c.loading, key)
					if call.err == nil && call.ctx.Err() == nil && c.max > 0 && len(call.data) <= 64<<20 {
						c.items[key] = call.data
						c.size += len(call.data)
						c.order = append(c.order, key)
						for len(c.order) > c.max || c.size > 64<<20 {
							oldest := c.order[0]
							c.size -= len(c.items[oldest])
							delete(c.items, oldest)
							c.order = c.order[1:]
						}
					}
				}
				c.mu.Unlock()
				call.cancel()
				close(call.done)
			}()
			select {
			case <-call.ctx.Done():
				call.err = call.ctx.Err()
				return
			case c.slots <- struct{}{}:
			}
			defer func() { <-c.slots }()
			if err := call.ctx.Err(); err != nil {
				call.err = err
				return
			}
			call.data, call.err = fetch(call.ctx)
		}()
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-call.done:
		return call.data, call.err
	}
}

func (c *audioCache) releaseWaiter(key string, call *audioCall) {
	c.mu.Lock()
	call.waiters--
	stop := call.waiters == 0 && !call.finished
	if stop && c.loading[key] == call {
		delete(c.loading, key)
	}
	c.mu.Unlock()
	if stop {
		call.cancel()
	}
}
