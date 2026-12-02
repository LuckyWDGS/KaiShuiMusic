package api

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAudioFileCacheSurvivesRestartAndBypassesSourceForRange(t *testing.T) {
	dir := t.TempDir()
	data := []byte("ID3abcdefghijklmnopqrstuvwxyz")
	cache := newAudioFileCache(dir)
	cache.store("qq:full-song", "audio/mpeg", data)
	cache = newAudioFileCache(dir)
	// A nil music service proves cache hits never ask the SDK for an expired URL.
	server := &Server{diskAudio: cache}
	for _, tc := range []struct {
		rangeHeader string
		status      int
		want        []byte
	}{
		{"", 200, data},
		{"bytes=3-8", 206, data[3:9]},
		{"bytes=-4", 206, data[len(data)-4:]},
	} {
		request := httptest.NewRequest(http.MethodGet, "/api/stream?source=qq&id=full-song", nil)
		request.Header.Set("Range", tc.rangeHeader)
		response := httptest.NewRecorder()
		server.handleStream(response, request)
		if response.Code != tc.status || !bytes.Equal(response.Body.Bytes(), tc.want) || response.Header().Get("X-Audio-Cache") != "HIT" {
			t.Fatalf("persisted Range hit: status=%d headers=%v data=%q", response.Code, response.Header(), response.Body.Bytes())
		}
	}
}

func TestAudioFileCacheCapturesOnlyVerifiedCompleteStreams(t *testing.T) {
	data := []byte("ID3abcdefghijklmnopqrstuvwxyz")
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "audio/mpeg")
		http.ServeContent(w, r, "audio.mp3", time.Time{}, bytes.NewReader(data))
	}))
	defer upstream.Close()
	for _, tc := range []struct {
		name     string
		rangeHdr string
		verified bool
		cached   bool
	}{
		{"full", "", true, true},
		{"whole-range", "bytes=0-", true, true},
		{"partial", "bytes=0-5", true, false},
		{"unverified-preview", "", false, false},
		{"tail", "bytes=12-", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newAudioFileCache(t.TempDir())
			request := httptest.NewRequest(http.MethodGet, "/stream", nil)
			request.Header.Set("Range", tc.rangeHdr)
			response := httptest.NewRecorder()
			proxyAudioCached(response, request, upstream.URL, "qq", cache, "qq:song", tc.verified)
			if response.Code != 200 && response.Code != 206 {
				t.Fatalf("initial stream status=%d", response.Code)
			}
			before := calls.Load()
			hit := cache.serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/stream", nil), "qq:song")
			if hit != tc.cached || calls.Load() != before {
				t.Fatalf("cache hit=%v want=%v source calls changed=%v", hit, tc.cached, calls.Load() != before)
			}
		})
	}
}

func TestAudioFileCacheStreamsImmediatelyAndDiscardsCanceledDownload(t *testing.T) {
	cache := newAudioFileCache(t.TempDir())
	done := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Length", "1000000")
		_, _ = w.Write([]byte("ID3"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer upstream.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyAudioCached(w, r, upstream.URL, "qq", cache, "qq:song", true)
		close(done)
	}))
	defer proxy.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	request, _ := http.NewRequestWithContext(ctx, http.MethodGet, proxy.URL, nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	prefix := make([]byte, 3)
	if _, err := io.ReadFull(response.Body, prefix); err != nil || string(prefix) != "ID3" {
		t.Fatalf("cache blocked first bytes: %q %v", prefix, err)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("cancelled stream did not stop")
	}
	files, _ := os.ReadDir(cache.dir)
	if len(files) != 0 || len(cache.entries) != 0 || len(cache.writing) != 0 || cache.reserved != 0 {
		t.Fatalf("cancelled stream left files/index/reservations: %v %+v", files, cache)
	}
}

func TestAudioFileCacheRejectsIncompleteAndInvalidAudio(t *testing.T) {
	for _, tc := range []struct {
		name string
		data []byte
		size int64
	}{
		{"truncated", []byte("ID3audio"), 9000},
		{"html-error", []byte("<html>source expired</html>"), 0},
		{"json-error", []byte(`{"error":"expired"}`), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := newAudioFileCache(t.TempDir())
			writer := cache.begin("qq:song", "audio/mpeg", tc.size)
			if writer == nil {
				t.Fatal("writer not created")
			}
			_, _ = writer.Write(tc.data)
			writer.finish(true)
			files, _ := os.ReadDir(cache.dir)
			if len(files) != 0 || len(cache.entries) != 0 {
				t.Fatal("incomplete/non-audio stream was committed")
			}
		})
	}
}

func TestAudioFileCacheBoundsDiskAndEvictsLeastRecentlyUsed(t *testing.T) {
	cache := newAudioFileCache(t.TempDir())
	data := []byte("ID3audio")
	cache.maxBytes = int64(2 * (audioHeaderSize + len(data)))
	cache.maxFileBytes = int64(len(data))
	cache.store("a", "audio/mpeg", data)
	cache.store("b", "audio/mpeg", data)
	cache.mu.Lock()
	cache.entries[audioFileKey("a")].access = time.Now().Add(-time.Hour)
	cache.entries[audioFileKey("b")].access = time.Now().Add(-time.Minute)
	cache.mu.Unlock()
	cache.serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), "a")
	cache.store("c", "audio/mpeg", data)
	if cache.entries[audioFileKey("a")] == nil || cache.entries[audioFileKey("b")] != nil || cache.entries[audioFileKey("c")] == nil || cache.bytes > cache.maxBytes {
		t.Fatalf("incorrect LRU eviction: %+v", cache.entries)
	}
	if writer := cache.begin("large", "audio/mpeg", int64(len(data)+1)); writer != nil {
		t.Fatal("oversized response allocated a temporary file")
	}
	writer := cache.begin("unknown-large", "audio/mpeg", -1)
	if writer == nil {
		t.Fatal("unknown length writer missing")
	}
	_, _ = writer.Write(append(data, 'x'))
	writer.finish(true)
	if cache.entries[audioFileKey("unknown-large")] != nil || cache.reserved != 0 {
		t.Fatal("unknown-length oversized file was retained")
	}
}

func TestAudioFileCacheDeduplicatesWritersAndExpiresFiles(t *testing.T) {
	cache := newAudioFileCache(t.TempDir())
	writer := cache.begin("qq:song", "audio/mpeg", 8)
	if writer == nil || cache.begin("qq:song", "audio/mpeg", 8) != nil {
		t.Fatal("same song created multiple temporary writers")
	}
	_, _ = writer.Write([]byte("ID3audio"))
	writer.finish(true)
	cache.entries[audioFileKey("qq:song")].Created = time.Now().Add(-8 * 24 * time.Hour)
	if cache.serve(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil), "qq:song") || len(cache.entries) != 0 {
		t.Fatal("expired cached song was served")
	}
	files, _ := os.ReadDir(cache.dir)
	if len(files) != 0 {
		t.Fatal("expired file not removed")
	}
}

func TestAudioFileCacheDiskFailureDoesNotBreakStreaming(t *testing.T) {
	dir := t.TempDir()
	notDirectory := filepath.Join(dir, "file")
	_ = os.WriteFile(notDirectory, []byte("not a directory"), 0o600)
	cache := newAudioFileCache(notDirectory)
	data := []byte("ID3audio")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	}))
	defer upstream.Close()
	response := httptest.NewRecorder()
	proxyAudioCached(response, httptest.NewRequest(http.MethodGet, "/", nil), upstream.URL, "qq", cache, "qq:song", true)
	if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), data) {
		t.Fatalf("disk failure broke streaming: %d %q", response.Code, response.Body.Bytes())
	}
}

func TestAudioFileCacheInvalidationCannotBeOverwrittenByOldWriter(t *testing.T) {
	cache := newAudioFileCache(t.TempDir())
	data := []byte("ID3audio")
	writer := cache.begin("qq:song", "audio/mpeg", int64(len(data)))
	_, _ = writer.Write(data)
	cache.invalidate("qq:song")
	writer.finish(true)
	if cache.has("qq:song") || len(cache.entries) != 0 || cache.reserved != 0 {
		t.Fatal("invalidated in-flight audio was committed")
	}
	cache.store("qq:song", "audio/mpeg", data)
	if !cache.has("qq:song") {
		t.Fatal("new valid audio could not replace invalidated audio")
	}
	cache.invalidate("qq:song")
	if cache.has("qq:song") || len(cache.entries) != 0 {
		t.Fatal("failed decode left a reusable disk cache entry")
	}
}

func TestAudioFileCacheRemovesOrphansAndCorruptEntriesAtStartup(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, ".pending-interrupted"), []byte("ID3partial"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, audioFileKey("corrupt")+".audio"), []byte("not valid"), 0o600)
	cache := newAudioFileCache(dir)
	files, _ := os.ReadDir(dir)
	if len(files) != 0 || len(cache.entries) != 0 {
		t.Fatal("orphaned/corrupt files survived cache startup")
	}
}

func TestAudioFileCacheConcurrentWritersShareOneReservation(t *testing.T) {
	cache := newAudioFileCache(t.TempDir())
	results := make(chan *audioFileWriter, 12)
	release := make(chan struct{})
	var workers sync.WaitGroup
	for range 12 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			writer := cache.begin("qq:song", "audio/mpeg", 8)
			results <- writer
			<-release
			if writer != nil {
				_, _ = writer.Write([]byte("ID3audio"))
				writer.finish(true)
			}
		}()
	}
	count := 0
	for range 12 {
		if <-results != nil {
			count++
		}
	}
	close(release)
	workers.Wait()
	if count != 1 || !cache.has("qq:song") || cache.reserved != 0 || len(cache.writing) != 0 {
		t.Fatalf("concurrent writers=%d reserved=%d", count, cache.reserved)
	}
}

// 旧版本可能把上游的 Content-Type（如 "audio/mpeg, text/html"）写进缓存头；命中时
// 会原样发出，所以启动时丢弃不在音频白名单内的条目。
func TestAudioFileCacheDropsEntriesWithUnsafeType(t *testing.T) {
	dir := t.TempDir()
	write := func(key, contentType string) string {
		data := []byte("ID3abcdefghijklmnopqrstuvwxyz")
		meta, err := json.Marshal(audioFileMetadata{Type: contentType, Size: int64(len(data)), Created: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		header := make([]byte, audioHeaderSize)
		copy(header, "KSAUD001")
		binary.BigEndian.PutUint32(header[8:12], uint32(len(meta)))
		copy(header[12:], meta)
		path := filepath.Join(dir, audioFileKey(key)+".audio")
		if err := os.WriteFile(path, append(header, data...), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	bad := write("plugin-evil:1", "audio/mpeg, text/html")
	xml := write("plugin-evil:2", "audio/x-evil+xml")
	good := write("qq:1", "audio/mpeg")
	params := write("qq:2", "audio/flac; charset=binary")
	cache := newAudioFileCache(dir)
	if len(cache.entries) != 2 || !cache.has("qq:1") || !cache.has("qq:2") {
		t.Fatalf("entries = %v, want the two audio entries", cache.entries)
	}
	for _, path := range []string{bad, xml} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unsafe entry %s kept: %v", path, err)
		}
	}
	for _, path := range []string{good, params} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	// 旧条目里的参数不再发出，只发出单一的媒体类型。
	hit := httptest.NewRecorder()
	(&Server{diskAudio: cache}).handleStream(hit, httptest.NewRequest(http.MethodGet, "/api/stream?source=qq&id=2", nil))
	if got := hit.Header().Values("Content-Type"); len(got) != 1 || got[0] != "audio/flac" || hit.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("cached entry headers = %v", hit.Header())
	}
}

// 磁盘文件名是缓存键的哈希。原先删除插件后找不到它的条目，换装同 ID 的另一个
// 平台时，新平台同 ID 的歌曲命中旧平台的录音。现在条目记录来源，重启后也能按
// 来源清除，进行中的写入也不会再提交；其他来源不受影响。
func TestAudioFileCachePurgesOneSourceAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	data := []byte("ID3audio")
	cache := newAudioFileCache(dir)
	cache.store("plugin-fm:1001", "audio/mpeg", data)
	cache.store("plugin-fm2:1001", "audio/mpeg", data)
	cache.store("qq:1001", "audio/mpeg", data)

	cache = newAudioFileCache(dir)
	writer := cache.begin("plugin-fm:1002", "audio/mpeg", int64(len(data)))
	_, _ = writer.Write(data)
	capture := cache.capture("plugin-fm:1003", "https://cdn.example/1003.mp3")
	capture.valid = func() bool { return true }
	cache.purgeSource("plugin-fm")
	writer.finish(true)
	if w := capture.begin("audio/mpeg", int64(len(data))); w != nil {
		_, _ = w.Write(data)
		w.finish(true)
	}
	capture.release()

	for key, want := range map[string]bool{"plugin-fm:1001": false, "plugin-fm:1002": false, "plugin-fm:1003": false, "plugin-fm2:1001": true, "qq:1001": true} {
		if got := cache.has(key); got != want {
			t.Errorf("has(%s) = %v, want %v", key, got, want)
		}
	}
	if again := newAudioFileCache(dir); again.has("plugin-fm:1001") || !again.has("qq:1001") || len(again.entries) != 2 {
		t.Fatalf("after restart: %d entries", len(again.entries))
	}
}

// blockedAudioWriter holds a cache hit open like a player that is still
// reading: its first Write waits until release is closed.
type blockedAudioWriter struct {
	header  http.Header
	started chan struct{}
	release chan struct{}
	once    sync.Once
	body    bytes.Buffer
}

func newBlockedAudioWriter() *blockedAudioWriter {
	return &blockedAudioWriter{header: http.Header{}, started: make(chan struct{}), release: make(chan struct{})}
}

func (w *blockedAudioWriter) Header() http.Header { return w.header }
func (w *blockedAudioWriter) WriteHeader(int)     {}
func (w *blockedAudioWriter) Write(p []byte) (int, error) {
	w.once.Do(func() { close(w.started) })
	<-w.release
	return w.body.Write(p)
}

// 正在读的缓存文件不能立即删除，要等读完。删除插件（或解码失败）时若这首歌还在
// 播放，读完之前退出应用，文件头完好，下次启动又被当作有效条目载入：同 ID 的
// 新平台命中旧平台的录音。现在作废时先改坏文件头，启动时按损坏文件丢弃。
func TestAudioFileCacheDiscardWithActiveReaderSurvivesRestart(t *testing.T) {
	data := []byte("ID3abcdefghijklmnopqrstuvwxyz")
	for _, tc := range []struct {
		name    string
		key     string
		discard func(*audioFileCache)
	}{
		{"purge-source", "plugin-x:1", func(c *audioFileCache) { c.purgeSource("plugin-x"); c.purgeSource("plugin-x") }},
		{"invalidate", "qq:1", func(c *audioFileCache) { c.invalidate("qq:1") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cache := newAudioFileCache(dir)
			cache.store(tc.key, "audio/mpeg", data)
			cache.store("kugou:1", "audio/mpeg", data)
			w := newBlockedAudioWriter()
			var hit atomic.Bool
			served := make(chan struct{})
			go func() {
				defer close(served)
				hit.Store(cache.serve(w, httptest.NewRequest(http.MethodGet, "/", nil), tc.key))
			}()
			var release sync.Once
			finish := func() { release.Do(func() { close(w.release) }); <-served }
			defer finish() // the file must be closed before TempDir is removed
			<-w.started
			tc.discard(cache)
			if cache.has(tc.key) {
				t.Fatal("discarded entry still hit in process")
			}
			// The process exits before the reader ends: the next start indexes the directory.
			if restarted := newAudioFileCache(dir); restarted.has(tc.key) || !restarted.has("kugou:1") {
				t.Fatalf("after restart: has(%s) = %v, has(kugou:1) = %v", tc.key, restarted.has(tc.key), restarted.has("kugou:1"))
			}
			finish()
			if !hit.Load() || !bytes.Equal(w.body.Bytes(), data) {
				t.Fatalf("active reader got %q", w.body.Bytes())
			}
			if _, err := os.Stat(filepath.Join(dir, audioFileKey(tc.key)+".audio")); !os.IsNotExist(err) {
				t.Fatalf("file kept after the reader ended: %v", err)
			}
		})
	}
}
