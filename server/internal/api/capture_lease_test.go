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
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/music"
	"github.com/guohuiyuan/music-lib/model"
)

// Real 30-second FLAC silence: 8 kHz mono, 8-bit constant subframes with CRCs.
func captureFLACFixture() []byte {
	data := make([]byte, 42)
	copy(data, "fLaC")
	data[4] = 0x80
	data[7] = 34
	binary.BigEndian.PutUint16(data[8:10], 192)
	binary.BigEndian.PutUint16(data[10:12], 192)
	binary.BigEndian.PutUint64(data[18:26], uint64(8000)<<44|uint64(7)<<36|240000)
	for number := 0; number < 1250; number++ {
		frame := []byte{0xff, 0xf8, 0x14, 0x02}
		if number < 128 {
			frame = append(frame, byte(number))
		} else {
			frame = append(frame, 0xc0|byte(number>>6), 0x80|byte(number&63))
		}
		var crc8 byte
		for _, b := range frame {
			crc8 ^= b
			for range 8 {
				if crc8&0x80 != 0 {
					crc8 = crc8<<1 ^ 7
				} else {
					crc8 <<= 1
				}
			}
		}
		frame = append(frame, crc8, 0, 0)
		var crc16 uint16
		for _, b := range frame {
			crc16 ^= uint16(b) << 8
			for range 8 {
				if crc16&0x8000 != 0 {
					crc16 = crc16<<1 ^ 0x8005
				} else {
					crc16 <<= 1
				}
			}
		}
		frame = append(frame, byte(crc16>>8), byte(crc16))
		data = append(data, frame...)
	}
	return data
}

func newLeaseStreamFixture(t *testing.T, stream func(http.ResponseWriter, *http.Request, []byte)) (*Server, model.Song, []byte) {
	t.Helper()
	data := captureFLACFixture()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-16383" || stream == nil {
			w.Header().Set("Content-Type", "audio/flac")
			http.ServeContent(w, r, "song.flac", time.Time{}, bytes.NewReader(data))
			return
		}
		stream(w, r, data)
	}))
	t.Cleanup(upstream.Close)
	svc := music.NewService("")
	song, err := svc.VerifyPlaybackContext(context.Background(), model.Song{ID: "capture", Source: "fixture", Duration: 30, URL: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	return &Server{music: svc, audio: newAudioCache(1), diskAudio: newAudioFileCache(t.TempDir())}, song, data
}

func awaitCaptureWriter(t *testing.T, cache *audioFileCache) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		cache.mu.Lock()
		ready := len(cache.writing) == 1
		cache.mu.Unlock()
		if ready {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("capture writer did not begin")
		}
		time.Sleep(time.Millisecond)
	}
}

func assertCaptureReleased(t *testing.T, cache *audioFileCache) {
	t.Helper()
	if len(cache.captures) != 0 || len(cache.writing) != 0 || cache.reserved != 0 {
		t.Fatalf("capture leaked slots/reservations: captures=%d writers=%d reserved=%d", len(cache.captures), len(cache.writing), cache.reserved)
	}
}

func TestProxyPlaybackLeaseCommitsCompleteResponseAndRestart(t *testing.T) {
	server, song, data := newLeaseStreamFixture(t, nil)
	finished := make(chan struct{})
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { server.handleStream(w, r); close(finished) }))
	defer proxy.Close()
	response, err := http.Get(proxy.URL + "/api/stream?source=fixture&id=capture&duration=30")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(response.Body)
	response.Body.Close()
	<-finished
	if err != nil || !bytes.Equal(got, data) || response.StatusCode != 200 {
		t.Fatalf("real proxy failed: status=%d bytes=%d err=%v", response.StatusCode, len(got), err)
	}
	assertCaptureReleased(t, server.diskAudio)
	if !server.diskAudio.has(streamCacheKey(song)) {
		t.Fatal("complete verified response was not captured")
	}
	restarted := &Server{diskAudio: newAudioFileCache(server.diskAudio.dir)}
	request := httptest.NewRequest(http.MethodGet, "/api/stream?source=fixture&id=capture", nil)
	request.Header.Set("Range", "bytes=3-8")
	replay := httptest.NewRecorder()
	restarted.handleStream(replay, request)
	if replay.Code != 206 || replay.Header().Get("X-Audio-Cache") != "HIT" || !bytes.Equal(replay.Body.Bytes(), data[3:9]) {
		t.Fatal("restarted cache did not serve the verified Range without music service")
	}
}

type captureFlushGate struct {
	*httptest.ResponseRecorder
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (w *captureFlushGate) Flush() {
	w.ResponseRecorder.Flush()
	if w.Body.Len() > 0 {
		w.once.Do(func() { close(w.entered); <-w.release })
	}
}

func TestProxyPlaybackCaptureRevocationWindows(t *testing.T) {
	for _, phase := range []string{"before-first-byte", "flush-before-writer", "during-body", "before-commit"} {
		for _, revoke := range []string{"proof", "disk"} {
			t.Run(phase+"/"+revoke, func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				server, song, data := newLeaseStreamFixture(t, func(w http.ResponseWriter, r *http.Request, data []byte) {
					w.Header().Set("Content-Type", "audio/wav")
					w.Header().Set("Content-Length", strconv.Itoa(len(data)))
					w.WriteHeader(http.StatusOK)
					w.(http.Flusher).Flush()
					if phase == "before-first-byte" {
						close(entered)
						<-release
					}
					if phase == "during-body" {
						_, _ = w.Write(data[:44])
						w.(http.Flusher).Flush()
						close(entered)
						<-release
						data = data[44:]
					}
					_, _ = w.Write(data)
				})
				capture, cleanup := server.captureAudio(song, streamCacheKey(song))
				if capture == nil {
					t.Fatal("capture lease missing")
				}
				response := httptest.NewRecorder()
				var writer http.ResponseWriter = response
				if phase == "flush-before-writer" {
					writer = &captureFlushGate{ResponseRecorder: response, entered: entered, release: release}
				}
				if phase == "before-commit" {
					guard := capture.guard
					capture.guard = func(commit func()) bool { close(entered); <-release; return guard(commit) }
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					defer cleanup()
					proxyAudioCaptured(writer, httptest.NewRequest(http.MethodGet, "/stream", nil), server.music, song.URL, song.Source, capture)
				}()
				awaitAudio(t, entered)
				if phase == "during-body" {
					awaitCaptureWriter(t, server.diskAudio)
				}
				if phase == "flush-before-writer" {
					files, err := os.ReadDir(server.diskAudio.dir)
					if err != nil || len(files) != 0 {
						t.Fatalf("disk IO preceded the first audio flush: %v %v", files, err)
					}
				}
				if revoke == "proof" {
					server.music.RevokePlaybackProof(song)
				} else {
					server.diskAudio.invalidate(streamCacheKey(song))
				}
				close(release)
				awaitAudio(t, done)
				if response.Code != 200 || !bytes.Equal(response.Body.Bytes(), data) {
					t.Fatal("revocation corrupted the already-open HTTP response")
				}
				if server.diskAudio.has(streamCacheKey(song)) {
					t.Fatal("revoked capture recreated disk audio")
				}
				assertCaptureReleased(t, server.diskAudio)
			})
		}
	}
}

func TestProxyPlaybackCaptureDiscardsCanceledTruncatedAndPartialResponses(t *testing.T) {
	for _, kind := range []string{"cancel", "truncated", "partial"} {
		t.Run(kind, func(t *testing.T) {
			started := make(chan struct{})
			server, song, data := newLeaseStreamFixture(t, func(w http.ResponseWriter, r *http.Request, data []byte) {
				w.Header().Set("Content-Type", "audio/wav")
				if kind == "partial" {
					http.ServeContent(w, r, "song.wav", time.Time{}, bytes.NewReader(data))
					return
				}
				w.Header().Set("Content-Length", strconv.Itoa(len(data)))
				_, _ = w.Write(data[:44])
				w.(http.Flusher).Flush()
				if kind == "cancel" {
					close(started)
					<-r.Context().Done()
				}
			})
			capture, cleanup := server.captureAudio(song, streamCacheKey(song))
			if capture == nil {
				t.Fatal("capture missing")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			request := httptest.NewRequest(http.MethodGet, "/stream", nil).WithContext(ctx)
			if kind == "partial" {
				request.Header.Set("Range", "bytes=3-8")
			}
			response := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer cleanup()
				proxyAudioCaptured(response, request, server.music, song.URL, song.Source, capture)
			}()
			if kind == "cancel" {
				awaitAudio(t, started)
				awaitCaptureWriter(t, server.diskAudio)
				cancel()
			}
			awaitAudio(t, done)
			if kind == "partial" && (response.Code != 206 || !bytes.Equal(response.Body.Bytes(), data[3:9])) {
				t.Fatal("partial response was not preserved")
			}
			if server.diskAudio.has(streamCacheKey(song)) {
				t.Fatal("incomplete response was committed")
			}
			assertCaptureReleased(t, server.diskAudio)
		})
	}
}

func TestAudioCaptureSlotsAndPendingInvalidation(t *testing.T) {
	cache := newAudioFileCache(t.TempDir())
	a, b := cache.capture("a", "https://cdn.invalid/a"), cache.capture("b", "https://cdn.invalid/b")
	if a == nil || b == nil || cache.capture("c", "https://cdn.invalid/c") != nil || cache.begin("other", "audio/mpeg", 8) != nil {
		t.Fatal("pending captures bypassed two-writer bound")
	}
	for _, capture := range []*audioCapture{a, b} {
		capture.valid = func() bool { return true }
		capture.guard = func(commit func()) bool { commit(); return true }
	}
	cache.invalidate("a")
	if a.begin("audio/mpeg", 8) != nil {
		t.Fatal("invalidated pending capture registered a writer")
	}
	a.release()
	writer := b.begin("audio/mpeg", 8)
	if writer == nil {
		t.Fatal("pending capture could not become writer")
	}
	c := cache.capture("c", "https://cdn.invalid/c")
	if c == nil || cache.capture("d", "https://cdn.invalid/d") != nil {
		t.Fatal("writer and pending capture did not share bound")
	}
	_, _ = writer.Write([]byte("ID3audio"))
	cache.invalidate("b")
	writer.finish(true)
	b.release()
	c.release()
	assertCaptureReleased(t, cache)
	if cache.has("b") {
		t.Fatal("writer escaped invalidation")
	}
	files, _ := os.ReadDir(cache.dir)
	if len(files) != 0 {
		t.Fatal("discarded captures retained temporary files")
	}
}

func TestPlaybackFailureRevokesProofBeforeDiskInvalidation(t *testing.T) {
	server, song, _ := newLeaseStreamFixture(t, nil)
	capture, cleanup := server.captureAudio(song, streamCacheKey(song))
	if capture == nil {
		t.Fatal("fixture capture missing")
	}
	defer cleanup()
	body, _ := json.Marshal(struct {
		model.Song
		Failed *model.Song `json:"failed"`
	}{Song: song, Failed: &song})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	request := httptest.NewRequest(http.MethodPost, "/api/resolve", bytes.NewReader(body)).WithContext(ctx)
	response := httptest.NewRecorder()
	done := make(chan struct{})
	server.diskAudio.mu.Lock()
	go func() { defer close(done); server.handleResolve(response, request) }()
	deadline := time.Now().Add(time.Second)
	for server.music.IsVerifiedFull(song) && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	valid := server.music.IsVerifiedFull(song)
	lease := server.music.AcquirePlaybackLease(song)
	cancel() // The resumed resolver must stay offline in this scheduling test.
	server.diskAudio.mu.Unlock()
	awaitAudio(t, done)
	if lease != nil {
		lease.Release()
	}
	if valid || lease != nil || capture.authorized() || capture.begin("audio/flac", 42) != nil {
		t.Fatal("failure's intermediate window reused the old proof")
	}
	cleanup()
	assertCaptureReleased(t, server.diskAudio)
}
