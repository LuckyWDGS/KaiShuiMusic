package music

import (
	"context"
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/soda"
)

func TestResolveBudgetFailureDoesNotPoisonImmediateRetry(t *testing.T) {
	svc, address := testPlayback(t)
	song := sampleSong("soda", "budget-retry")
	svc.playback.budget = 30 * time.Millisecond
	release, returned := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var calls atomic.Int32
	svc.playback.soda = func(*model.Song) (*soda.DownloadInfo, error) {
		if calls.Add(1) == 1 {
			<-release
			defer close(returned)
		}
		return &soda.DownloadInfo{URL: address, Duration: 180}, nil
	}
	if _, err := svc.Resolve(song); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("预算到期必须保留临时超时原因: %v", err)
	}
	if _, ok := svc.playback.cache.Get("resolve:" + playbackCandidateKey(song)); ok {
		t.Error("预算超时不能把尚未验证的曲目缓存为无完整音源")
	}
	unblock()
	awaitPlaybackSignal(t, returned)
	svc.playback.budget = time.Second
	result, err := svc.Resolve(song)
	if err != nil || result.Song.ID != song.ID || !svc.IsVerifiedFull(result.Song) {
		t.Fatalf("上游恢复后立即返回已验证整曲，不能命中旧失败: %+v %v", result, err)
	}
}

func TestTransientHintFailureKeepsPreviouslyVerifiedID(t *testing.T) {
	svc, address := testPlayback(t)
	original, candidate := sampleSong("soda", "heard-original"), sampleSong("qq", "heard-candidate")
	svc.playback.hints.remember(original, candidate)
	svc.playback.hedge = time.Hour
	var calls atomic.Int32
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) {
			if calls.Add(1) == 1 {
				return "", context.DeadlineExceeded
			}
			return address, nil
		}
	}
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) { return nil, nil })
	if result, err := svc.Resolve(original); err == nil || result != nil {
		t.Fatalf("临时失败仍不能播放未经验证的曲目: %+v %v", result, err)
	}
	if got, ok := svc.CachedCandidate(original); !ok || got.ID != candidate.ID {
		t.Error("一次临时超时不能删除曾成功播放的静态 ID 映射")
	}
	for _, key := range []string{"resolve:" + playbackCandidateKey(original), playbackURLKey(candidate)} {
		if _, ok := svc.playback.cache.Get(key); ok {
			t.Errorf("临时失败不能污染负缓存: %s", key)
		}
	}
	result, err := svc.Resolve(original)
	if err != nil || result.Song.ID != candidate.ID || calls.Load() != 2 || !svc.IsVerifiedFull(result.Song) {
		t.Fatalf("返回已听曲应直达保留的 ID 并重新验证: %+v %v calls=%d", result, err, calls.Load())
	}
}

func TestSupplementalRateLimitDoesNotBecomeMissingSong(t *testing.T) {
	for _, direct := range []bool{true, false} {
		t.Run(map[bool]string{true: "known ID", false: "search"}[direct], func(t *testing.T) {
			svc, address := testPlayback(t)
			original := sampleSong("soda", "limited-original")
			candidate := sampleSong("netease", "limited-candidate")
			candidate.Extra = map[string]string{"playback_provider": "gdstudio"}
			if direct {
				original = candidate
			}
			var available atomic.Bool
			svc.playback.supplemental = testSupplemental{
				find: func(context.Context, string, string) ([]model.Song, error) {
					if direct {
						return nil, nil
					}
					if !available.Load() {
						return nil, errGDStudioRateLimit
					}
					return []model.Song{candidate}, nil
				},
				url: func(_ context.Context, song model.Song) (model.Song, string, error) {
					if !available.Load() {
						return song, "", errGDStudioRateLimit
					}
					return song, address, nil
				},
			}
			if result, err := svc.Resolve(original); err == nil || result != nil {
				t.Fatalf("限流时不能放行未知音频: %+v %v", result, err)
			}
			for _, key := range []string{"resolve:" + playbackCandidateKey(original), playbackURLKey(candidate)} {
				if _, ok := svc.playback.cache.Get(key); ok {
					t.Errorf("服务限流不是曲目不存在，不能写负缓存: %s", key)
				}
			}
			available.Store(true) // 模拟额度恢复，不发送公开请求、不更改生产限额。
			result, err := svc.Resolve(original)
			if err != nil || result.Song.ID != candidate.ID || !svc.IsVerifiedFull(result.Song) {
				t.Fatalf("容量恢复后必须可立即验证同一首: %+v %v", result, err)
			}
		})
	}
}

// 所有搜索都正常返回空结果，且原平台确证试听时，仍保留短暂的无源记忆。
func TestConfirmedPreviewRemainsNegativeCached(t *testing.T) {
	svc, _ := testPlayback(t)
	svc.playback.search = func(string) core.SearchFunc { return nil }
	song := sampleSong("soda", "confirmed-preview")
	if _, err := svc.Resolve(song); err == nil {
		t.Fatal("试听不能播放")
	}
	if _, ok := svc.playback.cache.Get("resolve:" + playbackCandidateKey(song)); !ok {
		t.Fatal("确证试听仍应短期缓存，避免无意义重复请求")
	}
}

func TestTransientHintIsNotFetchedAgainInSameResolve(t *testing.T) {
	svc, _ := testPlayback(t)
	original, candidate := sampleSong("soda", "heard-original"), sampleSong("qq", "heard-candidate")
	svc.playback.hints.remember(original, candidate)
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) { return []model.Song{candidate}, nil })
	var calls atomic.Int32
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) {
			calls.Add(1)
			return "", errors.New("unknown upstream failure")
		}
	}
	if _, err := svc.Resolve(original); !IsPlaybackTransient(err) {
		t.Fatalf("未知上游错误不能当作确证无源: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("允许下一次显式重试，但同轮搜索不能重复取已失败的同一 ID: calls=%d", calls.Load())
	}
}

func TestSameIDSupplementalHintUsesOneDirectRequest(t *testing.T) {
	// 瞬时失败不写 URL 缓存；单核调度覆盖重复分支先后执行、不能依赖
	// singleflight 恰好重叠来避免重复请求的情况。
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)
	svc, _ := testPlayback(t)
	original := sampleSong("netease", "same-id-hint")
	hint := copySong(original)
	hint.Extra = map[string]string{"playback_provider": "gdstudio"}
	svc.playback.hints.remember(original, hint)
	svc.playback.hedge = time.Hour
	var nativeCalls, supplementalCalls atomic.Int32
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) {
			nativeCalls.Add(1)
			return "", errNoPlaybackURL
		}
	}
	svc.playback.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) {
			return []model.Song{hint}, nil
		},
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			supplementalCalls.Add(1)
			return song, "", context.DeadlineExceeded
		},
	}
	if _, err := svc.Resolve(original); !IsPlaybackTransient(err) {
		t.Fatalf("补充接口临时失败应保留重试语义: %v", err)
	}
	if nativeCalls.Load() != 1 || supplementalCalls.Load() != 1 {
		t.Fatalf("原接口与 GD 同 ID 各尝试一次，自动候选不能与 hint 重复: native=%d supplemental=%d", nativeCalls.Load(), supplementalCalls.Load())
	}
	if got, ok := svc.CachedCandidate(original); !ok || playbackCandidateKey(got) != playbackCandidateKey(hint) {
		t.Fatal("合并同 ID 候选后仍须保留曾验证的 GD hint")
	}
}
