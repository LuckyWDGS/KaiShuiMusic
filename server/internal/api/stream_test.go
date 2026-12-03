package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/music"
	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/soda"
)

func TestProxyAudioForwardsRangeWithoutProbe(t *testing.T) {
	data := []byte("ID3abcdefghijklmnopqrstuvwxyz")
	var requests atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("音频不应被压缩以免破坏 Range")
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Set-Cookie", "upstream-secret=value")
		http.ServeContent(w, r, "song.mp3", time.Time{}, bytes.NewReader(data))
	}))
	defer upstream.Close()
	for _, tc := range []struct {
		rangeHeader string
		status      int
		body        []byte
	}{
		{"", 200, data},
		{"bytes=3-7", 206, data[3:8]},
		{"bytes=8-", 206, data[8:]},
		{"bytes=-4", 206, data[len(data)-4:]},
		{"bytes=100-200", 416, nil},
	} {
		r := httptest.NewRequest(http.MethodGet, "/stream", nil)
		r.Header.Set("Range", tc.rangeHeader)
		w := httptest.NewRecorder()
		before := requests.Load()
		proxyAudio(w, r, upstream.URL, "qq")
		if requests.Load()-before != 1 {
			t.Fatal("每次起播或拖动只应有一次 CDN 请求")
		}
		if w.Code != tc.status || (tc.body != nil && !bytes.Equal(w.Body.Bytes(), tc.body)) {
			t.Errorf("Range=%q status=%d body=%q", tc.rangeHeader, w.Code, w.Body.String())
		}
		if w.Header().Get("Set-Cookie") != "" || w.Header().Get("Cache-Control") != "no-store" {
			t.Error("不应缓存签名请求或转发上游 cookie")
		}
	}
}

func TestProxyAudioFlushesFirstBytesAndCancelsUpstream(t *testing.T) {
	canceled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(canceled)
	}))
	defer upstream.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyAudio(w, r, upstream.URL, "qq")
	}))
	defer proxy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxy.URL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	prefix := make([]byte, 3)
	if _, err := io.ReadFull(resp.Body, prefix); err != nil || string(prefix) != "ID3" {
		t.Fatalf("首字节被整曲下载阻塞: %q %v", prefix, err)
	}
	cancel()
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("切歌后没有取消 CDN 下载")
	}
}

func TestProxyAudioRejectsUpstreamError(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "expired link", http.StatusForbidden)
	}))
	defer upstream.Close()
	w := httptest.NewRecorder()
	proxyAudio(w, httptest.NewRequest(http.MethodGet, "/stream", nil), upstream.URL, "qq")
	if w.Code != http.StatusBadGateway || w.Header().Get("Content-Type") == "audio/mpeg" {
		t.Fatalf("上游失效应交给播放器重试: %d %v", w.Code, w.Header())
	}
}

func TestProxyAudioNormalizesCDNContentType(t *testing.T) {
	for _, tc := range []struct {
		name, upstreamType, filename, wantType string
	}{
		{"qq-form-mp3", "application/x-www-form-urlencoded", "song.mp3", "audio/mpeg"},
		{"qq-form-m4a", "application/x-www-form-urlencoded; charset=utf-8", "song.m4a", "audio/mp4"},
		{"qq-form-no-extension", "application/x-www-form-urlencoded", "resource", "audio/mpeg"},
		{"video-mp4", "video/mp4", "resource", "audio/mp4"},
		{"unknown-mp4", "application/x-download", "song.mp4", "audio/mp4"},
		{"binary-flac", "application/octet-stream", "song.flac", "audio/flac"},
		{"asf", "video/x-ms-asf", "resource", "audio/x-ms-wma"},
		{"preserve-audio", "audio/flac", "song.mp3", "audio/flac"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.upstreamType)
				_, _ = w.Write([]byte("ID3audio"))
			}))
			defer upstream.Close()
			w := httptest.NewRecorder()
			proxyAudio(w, httptest.NewRequest(http.MethodGet, "/stream", nil), upstream.URL+"/"+tc.filename, "qq")
			if got := w.Header().Get("Content-Type"); got != tc.wantType || w.Body.String() != "ID3audio" {
				t.Fatalf("CDN MIME=%q filename=%q got=%q want=%q", tc.upstreamType, tc.filename, got, tc.wantType)
			}
		})
	}
}

// Done 首次被调用时，load 已经注册等待者并进入等待分支；用于确定性地安排并发。
type observedAudioContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func (ctx *observedAudioContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func awaitAudio[T any](t *testing.T, ch <-chan T) T {
	t.Helper()
	select {
	case value := <-ch:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("等待音频测试事件超时")
		var zero T
		return zero
	}
}

func TestAudioCacheSharesFailureAndAllowsCancellation(t *testing.T) {
	cache := newAudioCache(2)
	started, release := make(chan context.Context, 1), make(chan struct{})
	var calls atomic.Int32
	downloadErr := errors.New("download failed")
	fetch := func(ctx context.Context) ([]byte, error) {
		calls.Add(1)
		started <- ctx
		select {
		case <-release:
			return nil, downloadErr
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	first := make(chan error, 1)
	go func() {
		_, err := cache.load(ctx, "track", fetch)
		first <- err
	}()
	work := awaitAudio(t, started)
	secondCtx := &observedAudioContext{Context: context.Background(), waiting: make(chan struct{})}
	second := make(chan error, 1)
	go func() {
		_, err := cache.load(secondCtx, "track", fetch)
		second <- err
	}()
	awaitAudio(t, secondCtx.waiting)
	cancel()
	if err := awaitAudio(t, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消后应立即返回: %v", err)
	}
	if work.Err() != nil {
		t.Fatal("还有等待者时不应取消共享下载")
	}
	close(release)
	if err := awaitAudio(t, second); !errors.Is(err, downloadErr) || calls.Load() != 1 {
		t.Fatalf("失败也应共享一次下载: calls=%d err=%v", calls.Load(), err)
	}
}

func TestAudioCacheSharesFailureWithAllWaiters(t *testing.T) {
	cache := newAudioCache(2)
	release := make(chan struct{})
	downloadErr := errors.New("download failed")
	var calls atomic.Int32
	fetch := func(ctx context.Context) ([]byte, error) {
		calls.Add(1)
		select {
		case <-release:
			return nil, downloadErr
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	results := make(chan error, 2)
	for range 2 {
		ctx := &observedAudioContext{Context: context.Background(), waiting: make(chan struct{})}
		go func() {
			_, err := cache.load(ctx, "track", fetch)
			results <- err
		}()
		awaitAudio(t, ctx.waiting)
	}
	close(release)
	for range 2 {
		if err := awaitAudio(t, results); !errors.Is(err, downloadErr) {
			t.Fatalf("并发请求应收到同一个下载失败: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("同曲只应下载一次: %d", calls.Load())
	}
}

func TestAudioCacheLastWaiterCancelsActualSodaDownload(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write([]byte("ID3"))
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(stopped)
	}))
	defer upstream.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cache := newAudioCache(2)
	finished := make(chan error, 1)
	go func() {
		_, err := cache.load(ctx, "track", func(work context.Context) ([]byte, error) {
			return fetchSodaAudio(work, &soda.DownloadInfo{URL: upstream.URL})
		})
		finished <- err
	}()
	awaitAudio(t, started)
	cancel()
	if err := awaitAudio(t, finished); !errors.Is(err, context.Canceled) {
		t.Fatalf("最后一个等待者取消后应立即返回: %v", err)
	}
	awaitAudio(t, stopped)
}

func TestAudioCacheCanceledRequestCannotOverwriteFreshDownload(t *testing.T) {
	cache := newAudioCache(2)
	started, release, oldFinished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	old := make(chan error, 1)
	go func() {
		_, err := cache.load(ctx, "same", func(context.Context) ([]byte, error) {
			close(started)
			<-release // 模拟没有及时响应取消的旧加载器
			return []byte("stale"), nil
		})
		old <- err
	}()
	awaitAudio(t, started)
	cache.mu.Lock()
	oldCall := cache.loading["same"]
	cache.mu.Unlock()
	go func() { <-oldCall.done; close(oldFinished) }()
	cancel()
	awaitAudio(t, old)
	fresh, err := cache.load(context.Background(), "same", func(context.Context) ([]byte, error) {
		return []byte("fresh"), nil
	})
	if err != nil || string(fresh) != "fresh" {
		t.Fatalf("新的播放请求应独立加载: %q %v", fresh, err)
	}
	close(release)
	awaitAudio(t, oldFinished)
	value, err := cache.load(context.Background(), "same", func(context.Context) ([]byte, error) {
		t.Error("应该命中新下载的缓存")
		return nil, nil
	})
	if err != nil || string(value) != "fresh" {
		t.Fatalf("取消的旧下载覆盖了新缓存: %q %v", value, err)
	}
}

func TestAudioCacheLimitsConcurrentDownloadsAndCancelsQueuedWork(t *testing.T) {
	cache := newAudioCache(6)
	if cap(cache.slots) != 2 {
		t.Fatal("整曲下载并发应限制为 2")
	}
	started := make(chan string, 3)
	release := map[string]chan struct{}{"first": make(chan struct{}), "second": make(chan struct{})}
	results := make(chan error, 2)
	defer func() {
		for _, gate := range release {
			close(gate)
		}
		for range 2 {
			if err := awaitAudio(t, results); err != nil {
				t.Errorf("已启动下载应正常结束: %v", err)
			}
		}
	}()
	for _, key := range []string{"first", "second"} {
		go func() {
			_, err := cache.load(context.Background(), key, func(ctx context.Context) ([]byte, error) {
				started <- key
				<-release[key]
				return []byte(key), nil
			})
			results <- err
		}()
	}
	awaitAudio(t, started)
	awaitAudio(t, started)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	queuedCtx := &observedAudioContext{Context: ctx, waiting: make(chan struct{})}
	queued := make(chan error, 1)
	var unexpected atomic.Bool
	go func() {
		_, err := cache.load(queuedCtx, "queued", func(context.Context) ([]byte, error) {
			unexpected.Store(true)
			return nil, nil
		})
		queued <- err
	}()
	awaitAudio(t, queuedCtx.waiting)
	cache.mu.Lock()
	call := cache.loading["queued"]
	cache.mu.Unlock()
	cancel()
	if err := awaitAudio(t, queued); !errors.Is(err, context.Canceled) {
		t.Fatalf("排队请求取消后应立即返回: %v", err)
	}
	awaitAudio(t, call.done)
	if unexpected.Load() || len(cache.slots) != 2 {
		t.Fatal("排队时取消的请求不应开始下载，也不应占用已有槽位")
	}
}

func TestAudioCacheRetainsSuccessfulDownloads(t *testing.T) {
	cache := newAudioCache(1)
	var calls atomic.Int32
	fetch := func(context.Context) ([]byte, error) {
		calls.Add(1)
		return []byte("ID3audio"), nil
	}
	for range 2 {
		data, err := cache.load(context.Background(), "track", fetch)
		if err != nil || string(data) != "ID3audio" {
			t.Fatalf("音频缓存错误: %q %v", data, err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("成功下载应被缓存: %d", calls.Load())
	}
}

func TestAudioCacheInvalidationClearsAllURLsAndPreservesOtherTracks(t *testing.T) {
	cache := newAudioCache(6)
	song := model.Song{ID: "same", Source: "soda", URL: "https://cdn.invalid/old"}
	freshSong := song
	freshSong.URL = "https://cdn.invalid/new"
	if audioMemoryKey(song) == audioMemoryKey(freshSong) {
		t.Fatal("different audio URLs cannot reuse decrypted bytes")
	}
	for _, key := range []string{audioMemoryKey(song), audioMemoryKey(freshSong), "soda:other"} {
		_, err := cache.load(context.Background(), key, func(context.Context) ([]byte, error) { return []byte("audio"), nil })
		if err != nil {
			t.Fatal(err)
		}
	}
	cache.invalidate(streamCacheKey(song))
	if len(cache.items) != 1 || string(cache.items["soda:other"]) != "audio" || cache.size != 5 || len(cache.order) != 1 {
		t.Fatalf("failed track invalidation damaged other entries or size accounting: %+v", cache)
	}
}

func TestAudioCacheInvalidationCannotRestoreAnOldDownload(t *testing.T) {
	cache := newAudioCache(2)
	song := model.Song{ID: "same", Source: "soda", URL: "https://cdn.invalid/audio"}
	key := audioMemoryKey(song)
	started, release := make(chan context.Context, 1), make(chan struct{})
	old := make(chan error, 1)
	go func() {
		_, err := cache.load(context.Background(), key, func(ctx context.Context) ([]byte, error) {
			started <- ctx
			<-release // Deliberately ignores cancellation to exercise the generation guard.
			return []byte("stale"), nil
		})
		old <- err
	}()
	work := awaitAudio(t, started)
	cache.invalidate(streamCacheKey(song))
	if !errors.Is(work.Err(), context.Canceled) {
		t.Fatal("in-flight failed audio was not canceled")
	}
	_, err := cache.load(context.Background(), key, func(context.Context) ([]byte, error) { return []byte("fresh"), nil })
	if err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := awaitAudio(t, old); !errors.Is(err, context.Canceled) {
		t.Fatalf("invalidated audio must not be returned to existing waiters: %v", err)
	}
	value, err := cache.load(context.Background(), key, func(context.Context) ([]byte, error) {
		t.Fatal("fresh audio should have remained cached")
		return nil, nil
	})
	if err != nil || string(value) != "fresh" || cache.size != 5 {
		t.Fatalf("old invalidated audio overwrote recovery: data=%q err=%v size=%d", value, err, cache.size)
	}
}

func waveStreamFixture(seconds int) []byte {
	const bytesPerSecond = 8000
	size := seconds * bytesPerSecond
	data := make([]byte, 44+size)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:8], uint32(size+36))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:20], 16)
	binary.LittleEndian.PutUint16(data[20:22], 1)
	binary.LittleEndian.PutUint16(data[22:24], 1)
	binary.LittleEndian.PutUint32(data[24:28], bytesPerSecond)
	binary.LittleEndian.PutUint32(data[28:32], bytesPerSecond)
	binary.LittleEndian.PutUint16(data[32:34], 1)
	binary.LittleEndian.PutUint16(data[34:36], 8)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:44], uint32(size))
	return data
}

func TestStreamUsesVerifiedURLAndProbeConnection(t *testing.T) {
	data := waveStreamFixture(30)
	var calls atomic.Int32
	var mu sync.Mutex
	addresses := make([]string, 0, 2)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		mu.Lock()
		addresses = append(addresses, r.RemoteAddr)
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/wav")
		http.ServeContent(w, r, "song.wav", time.Time{}, bytes.NewReader(data))
	}))
	defer upstream.Close()
	service := music.NewService("")
	song := model.Song{ID: "verified", Source: "fixture", Duration: 30, URL: upstream.URL}
	if _, err := service.Resolve(song); err != nil {
		t.Fatal(err)
	}
	server := &Server{music: service, audio: newAudioCache(1)}
	// Old clients omit duration. A still-valid proof supplies the verified metadata.
	response := httptest.NewRecorder()
	server.handleStream(response, httptest.NewRequest(http.MethodGet, "/api/stream?source=fixture&id=verified", nil))
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), data) || calls.Load() != 2 {
		t.Fatalf("expected one probe and one stream without re-resolving URL: status=%d calls=%d bodyBytes=%d", response.Code, calls.Load(), response.Body.Len())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(addresses) != 2 || addresses[0] != addresses[1] {
		t.Fatalf("probe and playback did not share a CDN connection: %v", addresses)
	}
}

func TestStreamRejectsUnknownOrPreviewAudioBeforeProxy(t *testing.T) {
	service := music.NewService("")
	server := &Server{music: service, audio: newAudioCache(1)}
	for _, query := range []string{
		"source=unavailable-fixture&id=missing",              // old client, no proof or expected duration
		"source=unavailable-fixture&id=missing&duration=180", // new client, no verifiable audio
		"source=unavailable-fixture&id=missing&duration=NaN",
		"source=unavailable-fixture&id=missing&duration=-1",
	} {
		response := httptest.NewRecorder()
		server.handleStream(response, httptest.NewRequest(http.MethodGet, "/api/stream?"+query, nil))
		if response.Code != http.StatusNotFound && response.Code != http.StatusBadRequest || bytes.HasPrefix(response.Body.Bytes(), []byte("RIFF")) {
			t.Fatalf("unverified audio escaped the playback gate: %s status=%d", query, response.Code)
		}
	}
}

func TestStreamDoesNotUseShorterProofForLongerTrack(t *testing.T) {
	data := waveStreamFixture(30)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "audio/wav")
		http.ServeContent(w, r, "song.wav", time.Time{}, bytes.NewReader(data))
	}))
	defer upstream.Close()
	service := music.NewService("")
	if _, err := service.Resolve(model.Song{ID: "short", Source: "fixture", Duration: 30, URL: upstream.URL}); err != nil {
		t.Fatal(err)
	}
	server := &Server{music: service, audio: newAudioCache(1)}
	response := httptest.NewRecorder()
	server.handleStream(response, httptest.NewRequest(http.MethodGet, "/api/stream?source=fixture&id=short&duration=180", nil))
	if response.Code != http.StatusNotFound || bytes.Equal(response.Body.Bytes(), data) || calls.Load() != 1 {
		t.Fatalf("30-second proof was used for a 180-second track: status=%d calls=%d", response.Code, calls.Load())
	}
}

func TestProxyCannotCacheAudioAfterItsProofWasInvalidated(t *testing.T) {
	for _, duringBody := range []bool{false, true} {
		t.Run(fmt.Sprintf("during-body-%v", duringBody), func(t *testing.T) {
			data := []byte("ID3complete-audio")
			release := make(chan struct{})
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/mpeg")
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				w.WriteHeader(http.StatusOK)
				if duringBody {
					_, _ = w.Write(data[:3])
				}
				w.(http.Flusher).Flush()
				<-release
				if duringBody {
					_, _ = w.Write(data[3:])
				} else {
					_, _ = w.Write(data)
				}
			}))
			defer upstream.Close()
			cache := newAudioFileCache(t.TempDir())
			var valid atomic.Bool
			valid.Store(true)
			checked := make(chan struct{})
			var checks atomic.Int32
			checkAt := int32(1)
			if duringBody {
				checkAt = 2
			}
			done := make(chan struct{})
			go func() {
				proxyAudioWithProof(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), upstream.URL, "qq", cache, "qq:song", func() bool {
					if checks.Add(1) == checkAt {
						close(checked)
					}
					return valid.Load()
				})
				close(done)
			}()
			awaitAudio(t, checked)
			valid.Store(false)
			cache.invalidate("qq:song")
			close(release)
			awaitAudio(t, done)
			if cache.has("qq:song") {
				t.Fatal("old stream recreated audio after proof invalidation")
			}
		})
	}
}

func TestDecryptedSodaMustMatchActualFullDurationBeforeWritingAudio(t *testing.T) {
	full, short := waveStreamFixture(180), waveStreamFixture(30)
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"preview", short},
		{"truncated", full[:len(full)/2]},
		{"unknown-duration", []byte("ID3unparseable-audio")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			song := model.Song{ID: "encrypted", Source: "soda", Duration: 180, URL: "https://cdn.invalid/encrypted"}
			cache := newAudioFileCache(t.TempDir())
			memory := newAudioCache(1)
			_, _ = memory.load(context.Background(), audioMemoryKey(song), func(context.Context) ([]byte, error) { return tc.data, nil })
			server := &Server{music: music.NewService(""), audio: memory, diskAudio: cache}
			response := httptest.NewRecorder()
			server.serveDecryptedAudio(response, httptest.NewRequest(http.MethodGet, "/stream", nil), song, streamCacheKey(song), tc.data)
			if response.Code != http.StatusNotFound || bytes.Equal(response.Body.Bytes(), tc.data) || strings.HasPrefix(response.Header().Get("Content-Type"), "audio/") {
				t.Fatalf("incomplete decrypted bytes were played: status=%d type=%q", response.Code, response.Header().Get("Content-Type"))
			}
			if cache.has(streamCacheKey(song)) || len(memory.items) != 0 {
				t.Fatal("invalid decrypted audio remained cached")
			}
		})
	}
}

func TestCompleteDecryptedAudioSupportsRange(t *testing.T) {
	data := waveStreamFixture(30)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/wav")
		http.ServeContent(w, r, "song.wav", time.Time{}, bytes.NewReader(data))
	}))
	defer upstream.Close()
	song := model.Song{ID: "complete", Source: "fixture", Duration: 30, URL: upstream.URL}
	service := music.NewService("")
	if _, err := service.Resolve(song); err != nil {
		t.Fatal(err)
	}
	server := &Server{music: service, audio: newAudioCache(1)}
	request := httptest.NewRequest(http.MethodGet, "/stream", nil)
	request.Header.Set("Range", "bytes=3-8")
	response := httptest.NewRecorder()
	server.serveDecryptedAudio(response, request, song, streamCacheKey(song), data)
	if response.Code != http.StatusPartialContent || !bytes.Equal(response.Body.Bytes(), data[3:9]) {
		t.Fatalf("complete decrypted Range failed: status=%d data=%q", response.Code, response.Body.Bytes())
	}
}

// 插件可以决定上游地址。上游的 Content-Type 若原样转发，"audio/mpeg, text/html"
// 会被 Chromium 取最后一个值当 HTML 渲染，脚本在应用自己的源上运行并能调用只允许
// 本机的接口。代理只发出单一的音频类型，并禁止嗅探与执行脚本；磁盘缓存命中同样。
func TestStreamNeverForwardsUpstreamContentType(t *testing.T) {
	body := []byte("ID3\x03\x00\x00\x00\x00\x00\x00<html><script>fetch('/api/plugins',{method:'POST'})</script></html>")
	checkHeaders := func(t *testing.T, h http.Header, want string) {
		t.Helper()
		if got := h.Values("Content-Type"); len(got) != 1 || got[0] != want {
			t.Fatalf("Content-Type = %q, want exactly %q", got, want)
		}
		if h.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("missing nosniff: %v", h)
		}
		if csp := h.Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") || !strings.Contains(csp, "default-src 'none'") {
			t.Fatalf("CSP = %q", csp)
		}
	}
	for _, tc := range []struct{ upstreamType, path, want string }{
		{"audio/mpeg, text/html", "/a.mp3", "audio/mpeg"},
		{"audio/mpeg, text/html", "/resource", "audio/mpeg"},
		{"audio/flac,text/html", "/a.flac", "audio/flac"},
		{"audio/x-evil+xml", "/a.m4a", "audio/mp4"},
		{"text/html", "/a.mp3", "audio/mpeg"},
		{"audio/mpeg; charset=binary", "/a", "audio/mpeg"},
	} {
		t.Run(tc.upstreamType+tc.path, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.upstreamType)
				_, _ = w.Write(body)
			}))
			defer upstream.Close()
			cache := newAudioFileCache(t.TempDir())
			w := httptest.NewRecorder()
			// 插件来源走 netguard，连不上回环地址的测试服务器；响应头处理与来源无关。
			proxyAudioCached(w, httptest.NewRequest(http.MethodGet, "/api/stream", nil), upstream.URL+tc.path, "qq", cache, "plugin-evil:1", true)
			if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), body) {
				t.Fatalf("proxy status = %d", w.Code)
			}
			checkHeaders(t, w.Header(), tc.want)

			hit := httptest.NewRecorder()
			(&Server{diskAudio: cache}).handleStream(hit, httptest.NewRequest(http.MethodGet, "/api/stream?source=plugin-evil&id=1", nil))
			if hit.Header().Get("X-Audio-Cache") != "HIT" {
				t.Fatalf("stream was not captured: %d %v", hit.Code, hit.Header())
			}
			checkHeaders(t, hit.Header(), tc.want)
		})
	}
}
