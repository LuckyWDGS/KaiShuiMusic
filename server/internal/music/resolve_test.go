package music

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/soda"
)

func testPlayback(t *testing.T) (*Service, string) {
	t.Helper()
	full, short := testWAV(180), testWAV(60)
	audio := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/error" {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<html>not audio</html>"))
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		data := full
		if r.URL.Path == "/short" {
			data = short
		}
		http.ServeContent(w, r, "song.wav", time.Time{}, bytes.NewReader(data))
	}))
	t.Cleanup(audio.Close)
	svc := NewService("")
	svc.playback.supplemental = nil // 普通回归测试不连接第三方服务。
	svc.playback.catalog = nil
	svc.playback.search = func(string) core.SearchFunc { return nil }
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { return audio.URL + "/audio", nil }
	}
	svc.playback.soda = func(*model.Song) (*soda.DownloadInfo, error) {
		return &soda.DownloadInfo{URL: audio.URL + "/preview/", Preview: true}, nil
	}
	return svc, audio.URL
}

// 有真实 PCM 长度与容器时长的静音音频，避免 ID3+零字节冒充整曲证明。
func testWAV(seconds int) []byte {
	data := make([]byte, 44+8000*seconds)
	copy(data, "RIFF")
	binary.LittleEndian.PutUint32(data[4:], uint32(len(data)-8))
	copy(data[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(data[16:], 16)
	binary.LittleEndian.PutUint16(data[20:], 1)
	binary.LittleEndian.PutUint16(data[22:], 1)
	binary.LittleEndian.PutUint32(data[24:], 8000)
	binary.LittleEndian.PutUint32(data[28:], 8000)
	binary.LittleEndian.PutUint16(data[32:], 1)
	binary.LittleEndian.PutUint16(data[34:], 8)
	copy(data[36:], "data")
	binary.LittleEndian.PutUint32(data[40:], uint32(len(data)-44))
	for i := 44; i < len(data); i++ {
		data[i] = 128
	}
	return data
}

func sampleSong(source, id string) model.Song {
	return model.Song{ID: id, Source: source, Name: "测试歌曲", Artist: "原唱歌手", Duration: 180}
}

func sourceSearch(source string, search core.SearchFunc) func(string) core.SearchFunc {
	return func(src string) core.SearchFunc {
		if src == source {
			return search
		}
		return nil
	}
}

func TestVIPStartsSwitchBeforeOriginalFinishes(t *testing.T) {
	svc, _ := testPlayback(t)
	release := make(chan struct{})
	defer close(release)
	svc.playback.soda = func(*model.Song) (*soda.DownloadInfo, error) {
		<-release
		return nil, errors.New("slow original")
	}
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) {
		return []model.Song{sampleSong("qq", "full")}, nil
	})
	song := sampleSong("soda", "vip")
	song.IsVIP = true
	start := time.Now()
	res, err := svc.Resolve(song)
	if err != nil || !res.Switched || res.Song.ID != "full" {
		t.Fatalf("未并行取得完整音源: %+v, %v", res, err)
	}
	if time.Since(start) > time.Second {
		t.Fatal("快速结果被原平台阻塞")
	}
	t.Logf("原平台仍被阻塞时，换源耗时 %v", time.Since(start))
}

func TestFastOriginalDoesNotSearchOtherSources(t *testing.T) {
	svc, address := testPlayback(t)
	var searches atomic.Int32
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) {
		searches.Add(1)
		return nil, nil
	})
	svc.playback.soda = func(*model.Song) (*soda.DownloadInfo, error) {
		return &soda.DownloadInfo{URL: address, Duration: 180}, nil
	}
	res, err := svc.Resolve(sampleSong("soda", "free"))
	if err != nil || res.Switched || searches.Load() != 0 {
		t.Fatalf("正常原平台不应发起额外搜索: %+v %v searches=%d", res, err, searches.Load())
	}
}

func TestSwitchDoesNotWaitForSlowCandidateAndReusesMetadataURL(t *testing.T) {
	svc, address := testPlayback(t)
	release := make(chan struct{})
	defer close(release)
	var calls atomic.Int32
	svc.playback.search = sourceSearch("migu", func(string) ([]model.Song, error) {
		fast := sampleSong("migu", "fast")
		fast.Extra = map[string]string{"copyrightId": "required"}
		return []model.Song{sampleSong("migu", "slow"), fast}, nil
	})
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(song *model.Song) (string, error) {
			if song.ID == "slow" {
				<-release
				return "", errors.New("slow")
			}
			calls.Add(1)
			if song.Extra["copyrightId"] != "required" {
				return "", errors.New("元数据丢失")
			}
			song.Ext = "mp3"
			return address, nil
		}
	}
	res, err := svc.Resolve(sampleSong("soda", "vip"))
	if err != nil || res.Song.ID != "fast" || res.Song.Ext != "mp3" {
		t.Fatalf("候选被阻塞或元数据丢失: %+v %v", res, err)
	}
	if _, err := svc.PlayURL(&res.Song); err != nil || calls.Load() != 1 {
		t.Fatalf("取流不应重复解析地址: calls=%d err=%v", calls.Load(), err)
	}
}

func TestNameOnlyFallbackAfterIrrelevantNonemptyResults(t *testing.T) {
	svc, _ := testPlayback(t)
	var queries atomic.Int32
	svc.playback.search = sourceSearch("kuwo", func(query string) ([]model.Song, error) {
		queries.Add(1)
		song := sampleSong("kuwo", "match")
		if query != song.Name {
			song.Name = "完全不相干"
		}
		return []model.Song{song}, nil
	})
	res, err := svc.Resolve(sampleSong("soda", "vip"))
	if err != nil || !res.Switched || queries.Load() != 2 {
		t.Fatalf("应以歌名重搜: %+v %v queries=%d", res, err, queries.Load())
	}
}

func TestRejectsErrorPageAndPreviewCandidate(t *testing.T) {
	svc, address := testPlayback(t)
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) {
		return []model.Song{sampleSong("qq", "html"), sampleSong("qq", "trial"), sampleSong("qq", "full")}, nil
	})
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(song *model.Song) (string, error) {
			switch song.ID {
			case "html":
				return address + "/error", nil
			case "trial":
				return address + "/freeTrial/audio", nil
			default:
				return address + "/full", nil
			}
		}
	}
	res, err := svc.Resolve(sampleSong("soda", "vip"))
	if err != nil || res.Song.ID != "full" || res.Preview {
		t.Fatalf("不应把错误页或试听当作完整版: %+v %v", res, err)
	}
}

func TestPreviewIsRejectedAndFailedResolveExpiresQuickly(t *testing.T) {
	svc, _ := testPlayback(t)
	var searches atomic.Int32
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) { searches.Add(1); return nil, nil })
	song := sampleSong("soda", "vip")
	res, err := svc.Resolve(song)
	if err == nil || res != nil || svc.IsVerifiedFull(song) {
		t.Fatalf("不能返回试听兜底或把试听登记为完整: %+v %v", res, err)
	}
	for _, key := range []string{"resolve:soda:vip", "soda:vip", "match-search:qq:" + song.Name + " " + song.Artist} {
		svc.playback.cache.mu.Lock()
		item, ok := svc.playback.cache.items[key]
		svc.playback.cache.mu.Unlock()
		if !ok || time.Until(item.expires) > previewTTL {
			t.Errorf("%s 未采用短缓存", key)
		}
	}
	before := searches.Load()
	if res, err := svc.Resolve(song); err == nil || res != nil || searches.Load() != before {
		t.Fatalf("真正解析失败后应短期缓存，不重复搜索: %+v %v calls=%d", res, err, searches.Load())
	}
}

func TestRejectsHiddenPreviewByContainerDuration(t *testing.T) {
	svc, address := testPlayback(t)
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { return address + "/short", nil }
	}
	song := sampleSong("qq", "ordinary-address")
	song.URL = address + "/short" // 路径没有 preview/trial 标记。
	song.Extra = map[string]string{"is_preview": "false", "full": "true"}
	if res, err := svc.Resolve(song); err == nil || res != nil || svc.IsVerifiedFull(song) {
		t.Fatalf("180秒元数据不能把实际60秒片段变成完整音源: %+v %v", res, err)
	}
}

func TestReusesProvidedURLAndRetryReallyRefreshesIt(t *testing.T) {
	svc, address := testPlayback(t)
	var calls atomic.Int32
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(song *model.Song) (string, error) {
			calls.Add(1)
			if song.URL != "" {
				t.Error("失败重试必须清除旧URL，防止SDK直接复用")
			}
			return address + "/fresh", nil
		}
	}
	song := sampleSong("qq", "provided")
	song.URL = address + "/existing"
	res, err := svc.Resolve(song)
	if err != nil || calls.Load() != 0 || res.Song.URL != song.URL || !svc.IsVerifiedFull(res.Song) {
		t.Fatalf("已有可验证地址不应重复调用SDK: %+v %v calls=%d", res, err, calls.Load())
	}
	res, err = svc.ResolveContext(context.Background(), song, &song)
	if err != nil || calls.Load() != 1 || res.Song.URL != address+"/fresh" || !svc.IsVerifiedFull(res.Song) {
		t.Fatalf("重试应强制刷新地址: %+v %v calls=%d", res, err, calls.Load())
	}
	wrong := res.Song
	wrong.URL = address + "/short"
	if svc.IsVerifiedFull(wrong) {
		t.Fatal("同ID的未验证地址不能复用旧完整证明")
	}
}

func TestUnknownAudioCannotCreateFullProof(t *testing.T) {
	svc, _ := testPlayback(t)
	audio := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(append([]byte("ID3"), make([]byte, 8192)...))
	}))
	defer audio.Close()
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { return audio.URL, nil }
	}
	song := sampleSong("qq", "unknown-duration")
	song.URL = audio.URL
	if res, err := svc.Resolve(song); err == nil || res != nil || svc.IsVerifiedFull(song) {
		t.Fatalf("仅音频签名无法证明完整时长: %+v %v", res, err)
	}
}

func TestExpiredProvidedURLRefreshesSameTrack(t *testing.T) {
	svc, address := testPlayback(t)
	var calls atomic.Int32
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(song *model.Song) (string, error) {
			calls.Add(1)
			if song.URL != "" {
				t.Error("SDK收到过期地址后仍可能直接返回，必须先清空")
			}
			return address + "/fresh", nil
		}
	}
	song := sampleSong("qq", "saved-track")
	song.URL = address + "/error"
	res, err := svc.Resolve(song)
	if err != nil || calls.Load() != 1 || res.Switched || res.Song.URL != address+"/fresh" {
		t.Fatalf("保存的旧URL过期后应刷新同曲，不必等下一次点击: %+v %v calls=%d", res, err, calls.Load())
	}
}

func TestFullProofDoesNotOutliveOriginalValidation(t *testing.T) {
	svc, _ := testPlayback(t)
	song := sampleSong("qq", "proof")
	res, err := svc.Resolve(song)
	if err != nil {
		t.Fatal(err)
	}
	p := svc.playback
	p.cache.mu.Lock()
	probeKey := "probe:" + song.Source + ":" + res.Song.URL
	item := p.cache.items[probeKey]
	item.expires = time.Now().Add(time.Second)
	p.cache.items[probeKey] = item
	p.cache.mu.Unlock()
	if result := p.checkPlayable(context.Background(), song); !result.playable {
		t.Fatal("缓存验证应仍可复用")
	}
	p.cache.mu.Lock()
	proof := p.cache.items["full:"+trackKey(song)]
	p.cache.mu.Unlock()
	if proof.expires.After(item.expires.Add(time.Millisecond)) {
		t.Fatal("缓存命中不能延长完整证明超过原始验证寿命")
	}
}

func TestAudioDurationParsers(t *testing.T) {
	wave := testWAV(180)
	flac := make([]byte, 42)
	copy(flac, "fLaC")
	flac[4], flac[7] = 0x80, 34
	binary.BigEndian.PutUint64(flac[18:26], uint64(44100)<<44|uint64(44100*180))
	mp4 := func(version byte) []byte {
		data := make([]byte, 148)
		binary.BigEndian.PutUint32(data[:4], 16)
		copy(data[4:8], "ftyp")
		binary.BigEndian.PutUint32(data[16:20], 128)
		copy(data[20:24], "mvhd")
		data[24] = version
		if version == 0 {
			binary.BigEndian.PutUint32(data[36:40], 1000)
			binary.BigEndian.PutUint32(data[40:44], 180000)
		} else {
			binary.BigEndian.PutUint32(data[44:48], 1000)
			binary.BigEndian.PutUint64(data[48:56], 180000)
		}
		return data
	}
	mp3 := make([]byte, 417*12)
	for pos := 0; pos < len(mp3); pos += 417 {
		copy(mp3[pos:], []byte{0xff, 0xfb, 0x90, 0x00})
	}
	xing := bytes.Clone(mp3)
	copy(xing[36:], "Xing")
	binary.BigEndian.PutUint32(xing[40:], 3)
	frames := uint32(6891)
	binary.BigEndian.PutUint32(xing[44:], frames)
	binary.BigEndian.PutUint32(xing[48:], 2880000)
	for _, tc := range []struct {
		name string
		data []byte
		size int64
		want float64
	}{
		{"wav", wave, int64(len(wave)), 180},
		{"flac", flac, 10000000, 180},
		{"m4a v0", mp4(0), 4000000, 180},
		{"m4a v1", mp4(1), 4000000, 180},
		{"mp3 cbr", mp3, 2880000, 180},
		{"mp3 xing", xing, 2880000, float64(frames) * 1152 / 44100},
		{"truncated xing", xing, 500000, 0},
		{"truncated wav", wave[:16384], 500000, 0},
		{"unknown", []byte("ID3broken"), 5000000, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := audioDuration(tc.data, tc.size, 0); math.Abs(got-tc.want) > 0.001 {
				t.Fatalf("duration=%f want=%f", got, tc.want)
			}
		})
	}
}

func TestRetryExcludesFailedTrackButKeepsSamePlatform(t *testing.T) {
	svc, address := testPlayback(t)
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(song *model.Song) (string, error) {
			if song.ID == "failed" {
				return "", errors.New("still unavailable")
			}
			return address, nil
		}
	}
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) {
		return []model.Song{sampleSong("qq", "failed"), sampleSong("qq", "working")}, nil
	})
	failed := sampleSong("qq", "failed")
	res, err := svc.ResolveContext(context.Background(), sampleSong("soda", "vip"), &failed)
	if err != nil || res.Song.ID != "working" {
		t.Fatalf("应保留同平台的其它可用候选: %+v %v", res, err)
	}
}

func TestRetryRefreshesExpiredURLWhenNoOtherSourceExists(t *testing.T) {
	svc, address := testPlayback(t)
	var calls atomic.Int32
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) {
			if calls.Add(1) == 1 {
				return address + "/old", nil
			}
			return address + "/fresh", nil
		}
	}
	song := sampleSong("qq", "only-source")
	if _, err := svc.Resolve(song); err != nil {
		t.Fatal(err)
	}
	res, err := svc.ResolveContext(context.Background(), song, &song)
	if err != nil || res.Song.ID != song.ID || calls.Load() != 2 {
		t.Fatalf("只有原平台可用时也应刷新地址: %+v %v calls=%d", res, err, calls.Load())
	}
	if value, _ := svc.PlayURL(&song); value != address+"/fresh" {
		t.Fatalf("未保存刷新后的地址: %s", value)
	}
}

func TestBlockedSourceCannotConsumeOtherSourceCapacity(t *testing.T) {
	svc, _ := testPlayback(t)
	release := make(chan struct{})
	defer close(release)
	started := make(chan struct{}, 2)
	done := make(chan struct{}, 2)
	for range 2 {
		go func() {
			_, _ = upstreamCall(context.Background(), svc.playback, "blocked", 20*time.Millisecond, func() (bool, error) {
				started <- struct{}{}
				<-release
				return true, nil
			})
			done <- struct{}{}
		}()
	}
	for range 2 {
		<-started
		<-done
	}
	if _, err := upstreamCall(context.Background(), svc.playback, "blocked", 10*time.Millisecond, func() (bool, error) {
		t.Error("故障平台不应再占用槽位")
		return true, nil
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if ok, err := upstreamCall(context.Background(), svc.playback, "healthy", time.Second, func() (bool, error) { return true, nil }); err != nil || !ok {
		t.Fatalf("健康平台被故障平台阻塞: %v", err)
	}
}

func TestResolveBudgetAndRequestCancellation(t *testing.T) {
	svc, _ := testPlayback(t)
	release := make(chan struct{})
	defer close(release)
	svc.playback.budget = 60 * time.Millisecond
	svc.playback.soda = func(*model.Song) (*soda.DownloadInfo, error) {
		<-release
		return nil, errors.New("blocked")
	}
	start := time.Now()
	if _, err := svc.Resolve(sampleSong("soda", "blocked")); err == nil || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("总时限未生效: %v, %v", time.Since(start), err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := svc.ResolveContext(ctx, sampleSong("soda", "other"), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应立即返回: %v", err)
	}
}

func TestMatchIdentityAndVersion(t *testing.T) {
	orig := sampleSong("soda", "original")
	for _, tc := range []struct {
		name, artist string
		duration     int
		want         bool
	}{
		{orig.Name, orig.Artist, 183, true},
		{orig.Name + "（正式版）", orig.Artist, 180, true},
		{orig.Name, "翻唱歌手", 180, false},
		{orig.Name + " (Live)", orig.Artist, 180, false},
		{orig.Name + "（伴奏）", orig.Artist, 180, false},
		{orig.Name + " (DJ Remix)", orig.Artist, 180, false},
		{orig.Name, orig.Artist, 210, false},
		{orig.Name, orig.Artist + " / 合作歌手", 180, true},
	} {
		candidate := model.Song{ID: "candidate", Name: tc.name, Artist: tc.artist, Duration: tc.duration}
		got := len(searchCandidates([]model.Song{candidate}, "qq", orig)) > 0
		if got != tc.want {
			t.Errorf("%s / %s / %d: got=%v want=%v", tc.name, tc.artist, tc.duration, got, tc.want)
		}
	}
}

func TestCacheCancellationDoesNotCancelSharedWork(t *testing.T) {
	cache := newTTLCache(8)
	started, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := cachedContext(ctx, cache, "same", time.Minute, func() (string, error) {
			close(started)
			<-release
			return "shared", nil
		})
		done <- err
	}()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	close(release)
	value, err := cached(cache, "same", time.Minute, func() (string, error) {
		t.Error("重复加载")
		return "", nil
	})
	if err != nil || value != "shared" {
		t.Fatalf("预取取消影响了实际播放: %s %v", value, err)
	}
}

func TestCacheRefreshCannotBeOverwrittenByOldRequest(t *testing.T) {
	cache := newTTLCache(8)
	started, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cached(cache, "url", time.Minute, func() (string, error) {
			close(started)
			<-release
			return "stale", nil
		})
	}()
	<-started
	cache.Delete("url")
	_, _ = cached(cache, "url", time.Minute, func() (string, error) { return "fresh", nil })
	close(release)
	<-done
	if value, _ := cache.Get("url"); value != "fresh" {
		t.Fatalf("旧地址覆盖了刷新结果: %v", value)
	}
}

type testSupplemental struct {
	find func(context.Context, string, string) ([]model.Song, error)
	url  func(context.Context, model.Song) (model.Song, string, error)
}

func (p testSupplemental) search(ctx context.Context, source, query string) ([]model.Song, error) {
	return p.find(ctx, source, query)
}

func (p testSupplemental) playURL(ctx context.Context, song model.Song) (model.Song, string, error) {
	return p.url(ctx, song)
}

func TestSupplementalRecoversTrackFilteredBySDKAndSharesURL(t *testing.T) {
	svc, address := testPlayback(t)
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { return "", errors.New("native unavailable") }
	}
	// 同ID的原生地址失败不能污染补充解析的缓存。
	_, _, _ = svc.playback.playURL(context.Background(), sampleSong("netease", "filtered"))
	var finds, urls atomic.Int32
	svc.playback.supplemental = testSupplemental{
		find: func(_ context.Context, source, _ string) ([]model.Song, error) {
			finds.Add(1)
			if source != "netease" {
				t.Errorf("不应请求未验证的平台: %s", source)
			}
			candidate := sampleSong("netease", "filtered")
			candidate.Duration, candidate.Artist = 0, "周星星"
			candidate.Extra = map[string]string{"playback_provider": "gdstudio"}
			return []model.Song{candidate}, nil
		},
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			urls.Add(1)
			return song, address, nil
		},
	}
	original := sampleSong("soda", "vip")
	original.Artist, original.IsVIP = "Zealot周星星", true
	res, err := svc.Resolve(original)
	if err != nil || res.Song.ID != "filtered" || res.Song.Duration != 180 || res.Song.URL != address || res.Preview || !svc.IsVerifiedFull(res.Song) {
		t.Fatalf("应恢复SDK漏掉的同一原唱且验证真实时长: %+v %v", res, err)
	}
	if finds.Load() != 1 || urls.Load() != 1 {
		t.Fatalf("不应重复请求补充服务: finds=%d urls=%d", finds.Load(), urls.Load())
	}
	streamSong := res.Song
	streamSong.URL, streamSong.Duration = "", 0 // 实际取流请求只带身份与 Extra。
	if u, err := svc.PlayURL(&streamSong); err != nil || u != address || urls.Load() != 1 {
		t.Fatalf("取流应复用补充解析缓存: %s %v calls=%d", u, err, urls.Load())
	}
	hint, ok := svc.CachedCandidate(original)
	if !ok || hint.Extra["playback_provider"] != "gdstudio" || hint.URL != "" {
		t.Fatalf("提示映射应保留服务选择但不保存签名URL: %+v", hint)
	}
}

func TestSupplementalStillRejectsHiddenPreviewAndWrongArtist(t *testing.T) {
	for _, wrongArtist := range []bool{false, true} {
		t.Run(fmt.Sprintf("wrongArtist=%v", wrongArtist), func(t *testing.T) {
			svc, address := testPlayback(t)
			var urls atomic.Int32
			svc.playback.supplemental = testSupplemental{
				find: func(_ context.Context, _, _ string) ([]model.Song, error) {
					candidate := sampleSong("netease", "short")
					candidate.Duration = 0
					candidate.Extra = map[string]string{"playback_provider": "gdstudio"}
					if wrongArtist {
						candidate.Artist = "另一位歌手"
					}
					return []model.Song{candidate}, nil
				},
				url: func(_ context.Context, song model.Song) (model.Song, string, error) {
					urls.Add(1)
					return song, address + "/short", nil
				},
			}
			if res, err := svc.Resolve(sampleSong("soda", "vip")); err == nil || res != nil {
				t.Fatalf("补充来源也不能播放截短片段或不同歌手: %+v %v", res, err)
			}
			if wrongArtist && urls.Load() != 0 {
				t.Fatal("不匹配的歌手不应取流")
			}
			if svc.IsVerifiedFull(sampleSong("netease", "short")) {
				t.Fatal("不能登记完整证明")
			}
		})
	}
}

func TestSupplementalNeedsOriginalDurationAndArtist(t *testing.T) {
	for _, noDuration := range []bool{false, true} {
		svc, _ := testPlayback(t)
		svc.playback.supplemental = testSupplemental{
			find: func(context.Context, string, string) ([]model.Song, error) {
				t.Error("没有身份或时长时不能自动采用无时长的补充目录")
				return nil, nil
			},
		}
		song := sampleSong("soda", "unknown")
		if noDuration {
			song.Duration = 0
		} else {
			song.Artist = ""
		}
		_, _ = svc.Resolve(song)
	}
}

func TestVerifiedArtistAliasesAreExact(t *testing.T) {
	for _, tc := range []struct {
		left, right string
		want        bool
	}{
		{"Zealot周星星", "周星星", true},
		{"周星星", "Zealot周星星", true},
		{"Zealot周星星 / 合作歌手", "周星星", true},
		{"Another周星星", "周星星", false},
		{"Zealot周星星", "星星", false},
		{"周杰伦", "周杰倫", false},
	} {
		if got := artistsMatch(tc.left, tc.right); got != tc.want {
			t.Errorf("%s / %s: got=%v want=%v", tc.left, tc.right, got, tc.want)
		}
	}
}

func TestSupplementalRetryRefreshesProviderURL(t *testing.T) {
	svc, address := testPlayback(t)
	var urls atomic.Int32
	svc.playback.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) { return nil, nil },
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			return song, fmt.Sprintf("%s/audio?revision=%d", address, urls.Add(1)), nil
		},
	}
	song := sampleSong("netease", "retry")
	song.Extra = map[string]string{"playback_provider": "gdstudio"}
	first, err := svc.Resolve(song)
	if err != nil {
		t.Fatal(err)
	}
	second, err := svc.ResolveContext(context.Background(), song, &first.Song)
	if err != nil || urls.Load() != 2 || second.Song.URL == first.Song.URL {
		t.Fatalf("播放失败必须刷新补充服务地址: %+v %v calls=%d", second, err, urls.Load())
	}
}

func TestSlowSupplementalDoesNotDelayWorkingNativeSource(t *testing.T) {
	svc, _ := testPlayback(t)
	release := make(chan struct{})
	defer close(release)
	svc.playback.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) { <-release; return nil, nil },
	}
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) {
		return []model.Song{sampleSong("qq", "native-full")}, nil
	})
	start := time.Now()
	res, err := svc.Resolve(sampleSong("soda", "vip"))
	if err != nil || res.Song.ID != "native-full" || time.Since(start) > time.Second {
		t.Fatalf("补充服务不能阻塞已有完整来源: %+v %v elapsed=%v", res, err, time.Since(start))
	}
}

func TestSameTrackSupplementalHintSurvivesRestartWithoutSearch(t *testing.T) {
	svc, address := testPlayback(t)
	dir := t.TempDir()
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { return "", errors.New("native unavailable") }
	}
	original := sampleSong("netease", "same-track")
	original.IsVIP = true
	candidate := copySong(original)
	candidate.Extra = map[string]string{"playback_provider": "gdstudio"}
	svc.playback.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) { return []model.Song{candidate}, nil },
		url:  func(_ context.Context, song model.Song) (model.Song, string, error) { return song, address, nil },
	}
	res, err := svc.Resolve(original)
	if err != nil || res.Switched || res.Song.Extra["playback_provider"] != "gdstudio" {
		t.Fatalf("同平台同ID应保留真实身份并记住提供方: %+v %v", res, err)
	}
	// 首次解析在内存中完成；同步写入后再模拟重启，避免测试清理目录时
	// 仍有后台持久化协程写入（Windows 会拒绝删除这样的目录）。
	svc.playback.hints.path = filepath.Join(dir, "playback-hints.json")
	svc.playback.hints.persist()
	restarted := NewService(dir)
	restarted.playback.hints.path = "" // 已验证读取，后续验证不再异步写临时目录。
	restarted.playback.search = func(string) core.SearchFunc { return nil }
	release := make(chan struct{})
	defer close(release)
	restarted.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { <-release; return "", errors.New("native blocked") }
	}
	restarted.playback.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) {
			t.Error("已有同ID提供方映射不应重新搜索")
			return nil, nil
		},
		url: func(_ context.Context, song model.Song) (model.Song, string, error) { return song, address, nil },
	}
	start := time.Now()
	res, err = restarted.Resolve(original)
	if err != nil || res.Song.Extra["playback_provider"] != "gdstudio" || time.Since(start) > time.Second {
		t.Fatalf("重启应并行直达已验证提供方: %+v %v elapsed=%v", res, err, time.Since(start))
	}
}

func TestFailedNativeTrackCanRecoverThroughSameIDSupplemental(t *testing.T) {
	svc, address := testPlayback(t)
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { return "", errors.New("native unavailable") }
	}
	original := sampleSong("netease", "same-track")
	candidate := copySong(original)
	candidate.Extra = map[string]string{"playback_provider": "gdstudio"}
	svc.playback.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) { return []model.Song{candidate}, nil },
		url:  func(_ context.Context, song model.Song) (model.Song, string, error) { return song, address, nil },
	}
	res, err := svc.ResolveContext(context.Background(), original, &original)
	if err != nil || res.Song.Extra["playback_provider"] != "gdstudio" || res.Switched {
		t.Fatalf("原生地址失败不能屏蔽另一提供方的同一录音: %+v %v", res, err)
	}
}

func TestSupplementalThirdCandidateWaitsForCapacity(t *testing.T) {
	svc, address := testPlayback(t)
	pairStarted := make(chan struct{})
	var started atomic.Int32
	slots := make(chan struct{}, 2)
	svc.playback.supplemental = testSupplemental{
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			if song.ID == "third-full" {
				<-pairStarted
			}
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			default:
				return song, "", errors.New("provider busy")
			}
			if song.ID == "third-full" {
				return song, address, nil
			}
			if started.Add(1) == 2 {
				close(pairStarted)
			}
			<-pairStarted
			time.Sleep(20 * time.Millisecond)
			return song, address + "/short", nil
		},
	}
	var candidates []switchCandidate
	for _, id := range []string{"first-short", "second-short", "third-full"} {
		song := sampleSong("netease", id)
		song.Extra = map[string]string{"playback_provider": "gdstudio"}
		candidates = append(candidates, switchCandidate{song: song})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := svc.playback.firstPlayable(ctx, candidates)
	if got == nil || got.ID != "third-full" {
		t.Fatalf("不能因内部并发超过提供方容量而漏掉第三个完整候选: %+v %v", got, err)
	}
}
