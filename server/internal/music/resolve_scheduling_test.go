package music

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

func TestSupplementalQueueUsesFirstAvailableWorker(t *testing.T) {
	svc, address := testPlayback(t)
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	defer close(releaseFirst)
	var active, peak, calls atomic.Int32
	svc.playback.supplemental = testSupplemental{
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			calls.Add(1)
			current := active.Add(1)
			defer active.Add(-1)
			for recorded := peak.Load(); current > recorded; recorded = peak.Load() {
				if peak.CompareAndSwap(recorded, current) {
					break
				}
			}
			switch song.ID {
			case "first-blocked":
				close(firstStarted)
				<-releaseFirst
				return song, "", errNoPlaybackURL
			case "second-rejected":
				<-firstStarted
				return song, "", errNoPlaybackURL
			default:
				return song, address, nil
			}
		},
	}
	var candidates []switchCandidate
	for _, id := range []string{"first-blocked", "second-rejected", "third-full"} {
		song := sampleSong("netease", id)
		song.Extra = map[string]string{"playback_provider": "gdstudio"}
		candidates = append(candidates, switchCandidate{song: song})
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	got, err := svc.playback.firstPlayable(ctx, candidates)
	if err != nil || got == nil || got.ID != "third-full" || !svc.IsVerifiedFull(*got) {
		t.Fatalf("第一个请求仍被阻塞时，空闲 worker 应验证第三个完整候选: %+v %v elapsed=%v", got, err, time.Since(start))
	}
	if peak.Load() != 2 || calls.Load() != 3 {
		t.Fatalf("共享队列应复用两个 worker，三个候选各请求一次: peak=%d calls=%d", peak.Load(), calls.Load())
	}
	t.Logf("第一个候选仍阻塞时，第三个完整候选耗时 %v，并发峰值 %d", time.Since(start), peak.Load())
}

func TestSupplementalFailureStartsFallbackWithoutHedge(t *testing.T) {
	for _, withHint := range []bool{false, true} {
		name := "direct-only"
		if withHint {
			name = "direct-also-hint"
		}
		t.Run(name, func(t *testing.T) {
			svc, address := testPlayback(t)
			svc.playback.hedge = time.Hour
			original := sampleSong("netease", "preferred-failure")
			original.IsVIP = true
			hint := copySong(original)
			hint.Extra = map[string]string{"playback_provider": "gdstudio"}
			if withHint {
				svc.playback.hints.remember(original, hint)
			}
			nativeStarted := make(chan struct{})
			releaseNative := make(chan struct{})
			defer close(releaseNative)
			var nativeCalls, supplementalCalls, searches atomic.Int32
			svc.playback.download = func(string) func(*model.Song) (string, error) {
				return func(song *model.Song) (string, error) {
					if song.Source == original.Source {
						nativeCalls.Add(1)
						close(nativeStarted)
						<-releaseNative
						return "", errNoPlaybackURL
					}
					return address, nil
				}
			}
			svc.playback.supplemental = testSupplemental{
				find: func(context.Context, string, string) ([]model.Song, error) { return nil, nil },
				url: func(_ context.Context, song model.Song) (model.Song, string, error) {
					supplementalCalls.Add(1)
					<-nativeStarted
					return song, "", errNoPlaybackURL
				},
			}
			svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) {
				searches.Add(1)
				return []model.Song{sampleSong("qq", "fresh-full")}, nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			start := time.Now()
			res, err := svc.ResolveContext(ctx, original, nil)
			if err != nil || res == nil || res.Song.ID != "fresh-full" || !svc.IsVerifiedFull(res.Song) {
				t.Fatalf("优先候选已失败，应在原平台仍阻塞时立即换源，不等待一小时 hedge: %+v %v elapsed=%v", res, err, time.Since(start))
			}
			if nativeCalls.Load() != 1 || supplementalCalls.Load() != 1 || searches.Load() != 1 {
				t.Fatalf("GD 与 hint 重合只能请求和计数一次: native=%d supplemental=%d searches=%d", nativeCalls.Load(), supplementalCalls.Load(), searches.Load())
			}
			t.Logf("hedge 设置为一小时，优先候选失败后换源耗时 %v", time.Since(start))
		})
	}
}
