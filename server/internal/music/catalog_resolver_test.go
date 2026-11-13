package music

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

func catalogCandidate(id string) model.Song {
	song := sampleSong("netease", id)
	song.Extra = map[string]string{"playback_provider": "gdstudio", "gdstudio_url_id": id}
	return song
}

func TestFastCatalogSkipsSlowSupplementalDirectory(t *testing.T) {
	svc, address := testPlayback(t)
	p := svc.playback
	p.catalogHedge = time.Hour
	p.catalog = func(context.Context, string) ([]model.Song, error) {
		return []model.Song{catalogCandidate("fast-id")}, nil
	}
	var searches, urls atomic.Int32
	p.supplemental = testSupplemental{
		find: func(ctx context.Context, _, _ string) ([]model.Song, error) {
			searches.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		},
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			urls.Add(1)
			return song, address, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := p.findSwitchSong(ctx, sampleSong("soda", "original"), nil)
	if err != nil || got == nil || got.ID != "fast-id" || !svc.IsVerifiedFull(*got) {
		t.Fatalf("公开目录应直接使用准确 ID 并验证完整音频: %+v %v", got, err)
	}
	if searches.Load() != 0 || urls.Load() != 1 {
		t.Fatalf("无需等待慢目录或重复取流: searches=%d urls=%d", searches.Load(), urls.Load())
	}
}

func TestSlowCatalogHedgesAndCancelsLosingSearch(t *testing.T) {
	svc, address := testPlayback(t)
	p := svc.playback
	p.catalogHedge = 10 * time.Millisecond
	started, canceled := make(chan struct{}), make(chan struct{})
	p.catalog = func(ctx context.Context, _ string) ([]model.Song, error) {
		close(started)
		<-ctx.Done()
		close(canceled)
		return nil, ctx.Err()
	}
	p.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) {
			<-started
			return []model.Song{catalogCandidate("backup")}, nil
		},
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			return song, address, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := p.matchSupplemental(ctx, sampleSong("soda", "original"), nil)
	if err != nil || got == nil || got.ID != "backup" {
		t.Fatalf("目录未返回时，补充目录应并行取得完整结果: %+v %v", got, err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("成功后应在共享工作交接期结束时取消失去等待者的目录请求")
	}
}

func TestCatalogFailurePreservesSupplementalCoverage(t *testing.T) {
	for _, reason := range []string{"network", "empty", "wrong-artist", "wrong-version", "preview", "no-url"} {
		t.Run(reason, func(t *testing.T) {
			svc, address := testPlayback(t)
			p := svc.playback
			p.catalogHedge = time.Hour
			var badURLs, backupSearches atomic.Int32
			p.catalog = func(context.Context, string) ([]model.Song, error) {
				bad := catalogCandidate("bad")
				switch reason {
				case "network":
					return nil, errors.New("directory unavailable")
				case "empty":
					return nil, nil
				case "wrong-artist":
					bad.Artist = "另一位歌手"
				case "wrong-version":
					bad.Name += " (Live)"
				}
				return []model.Song{bad}, nil
			}
			p.supplemental = testSupplemental{
				find: func(context.Context, string, string) ([]model.Song, error) {
					backupSearches.Add(1)
					return []model.Song{catalogCandidate("full-backup")}, nil
				},
				url: func(_ context.Context, song model.Song) (model.Song, string, error) {
					if song.ID == "bad" {
						badURLs.Add(1)
						if reason == "preview" {
							return song, address + "/short", nil
						}
						return song, "", errNoPlaybackURL
					}
					return song, address, nil
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			got, err := p.matchSupplemental(ctx, sampleSong("soda", "original"), nil)
			if err != nil || got == nil || got.ID != "full-backup" || !svc.IsVerifiedFull(*got) {
				t.Fatalf("新目录失败或不匹配后应立即补漏且仍拒绝试听: %+v %v", got, err)
			}
			wantBad := int32(0)
			if reason == "preview" || reason == "no-url" {
				wantBad = 1
			}
			if badURLs.Load() != wantBad || backupSearches.Load() != 1 {
				t.Fatalf("错误身份不能取流，其它失败候选同轮只验证一次: bad=%d backup=%d", badURLs.Load(), backupSearches.Load())
			}
		})
	}
}

func TestCatalogsDeduplicateTransientCandidatePerRound(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		name := "sequential"
		if parallel {
			name = "parallel"
		}
		t.Run(name, func(t *testing.T) {
			svc, _ := testPlayback(t)
			p := svc.playback
			p.catalogHedge = time.Hour
			if parallel {
				p.catalogHedge = 0
			}
			catalogReady, backupReady := make(chan struct{}), make(chan struct{})
			var catalogOnce, backupOnce sync.Once
			p.catalog = func(context.Context, string) ([]model.Song, error) {
				catalogOnce.Do(func() { close(catalogReady) })
				if parallel {
					<-backupReady
				}
				return []model.Song{catalogCandidate("same-id")}, nil
			}
			var urls atomic.Int32
			p.supplemental = testSupplemental{
				find: func(context.Context, string, string) ([]model.Song, error) {
					backupOnce.Do(func() { close(backupReady) })
					<-catalogReady
					return []model.Song{catalogCandidate("same-id")}, nil
				},
				url: func(_ context.Context, song model.Song) (model.Song, string, error) {
					urls.Add(1)
					return song, "", context.DeadlineExceeded
				},
			}
			for round := 1; round <= 2; round++ {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				got, err := p.matchSupplemental(ctx, sampleSong("soda", "original"), nil)
				cancel()
				if got != nil || !IsPlaybackTransient(err) || urls.Load() != int32(round) {
					t.Fatalf("两种查询/目录同轮去重，下一轮仍可重试: round=%d urls=%d got=%+v err=%v", round, urls.Load(), got, err)
				}
			}
		})
	}
}

func TestCatalogSupplementalStillChecksDistinctBackupCandidate(t *testing.T) {
	svc, address := testPlayback(t)
	p := svc.playback
	p.catalogHedge = time.Hour
	excluded := catalogCandidate("already-tried")
	p.catalog = func(context.Context, string) ([]model.Song, error) {
		return []model.Song{excluded, catalogCandidate("failed")}, nil
	}
	var failed, full atomic.Int32
	p.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) {
			return []model.Song{excluded, catalogCandidate("failed"), catalogCandidate("full")}, nil
		},
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			switch song.ID {
			case "failed":
				failed.Add(1)
				return song, "", context.DeadlineExceeded
			case "full":
				full.Add(1)
				return song, address, nil
			default:
				t.Error("不应再次验证直接候选")
				return song, "", errNoPlaybackURL
			}
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := p.matchSupplemental(ctx, sampleSong("soda", "original"), map[string]bool{playbackCandidateKey(excluded): true})
	if err != nil || got == nil || got.ID != "full" || failed.Load() != 1 || full.Load() != 1 {
		t.Fatalf("去重不能屏蔽另一个可播ID: got=%+v err=%v failed=%d full=%d", got, err, failed.Load(), full.Load())
	}
}

func TestCatalogRaceHonorsCancellation(t *testing.T) {
	svc, _ := testPlayback(t)
	p := svc.playback
	p.catalogHedge = 0
	started := make(chan struct{}, 2)
	stopped := make(chan struct{}, 2)
	search := func(ctx context.Context) ([]model.Song, error) {
		started <- struct{}{}
		<-ctx.Done()
		stopped <- struct{}{}
		return nil, ctx.Err()
	}
	p.catalog = func(ctx context.Context, _ string) ([]model.Song, error) { return search(ctx) }
	p.supplemental = testSupplemental{
		find: func(ctx context.Context, _, _ string) ([]model.Song, error) { return search(ctx) },
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := p.matchSupplemental(ctx, sampleSong("soda", "original"), nil)
		finished <- err
	}()
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("两个目录应并行开始")
		}
	}
	cancel()
	select {
	case err := <-finished:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("应返回调用方取消: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("解析未响应取消")
	}
	for range 2 {
		select {
		case <-stopped:
		case <-time.After(time.Second):
			t.Fatal("失去等待者的两个目录请求都应取消")
		}
	}
}

func TestCatalogFallbackPreservesDifferentURLID(t *testing.T) {
	svc, address := testPlayback(t)
	p := svc.playback
	p.catalogHedge = time.Hour
	public := catalogCandidate("same-directory-id")
	backup := copySong(public)
	backup.Extra["gdstudio_url_id"] = "different-audio-id"
	p.catalog = func(context.Context, string) ([]model.Song, error) {
		return []model.Song{public}, nil
	}
	var publicCalls, backupCalls atomic.Int32
	p.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) {
			return []model.Song{backup}, nil
		},
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			if song.Extra["gdstudio_url_id"] == public.ID {
				publicCalls.Add(1)
				return song, "", errNoPlaybackURL
			}
			backupCalls.Add(1)
			return song, address, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := p.matchSupplemental(ctx, sampleSong("soda", "original"), nil)
	if err != nil || got == nil || got.Extra["gdstudio_url_id"] != "different-audio-id" || publicCalls.Load() != 1 || backupCalls.Load() != 1 {
		t.Fatalf("同目录 ID 的不同取流 ID 不能互相覆盖或被去重屏蔽: got=%+v err=%v public=%d backup=%d", got, err, publicCalls.Load(), backupCalls.Load())
	}
	if !svc.IsVerifiedFull(*got) || svc.IsVerifiedFull(public) {
		t.Fatal("完整音频证明必须绑定实际取流路线")
	}
}

func TestDifferentURLIDRecoveryRefreshesExactRoute(t *testing.T) {
	svc, address := testPlayback(t)
	p := svc.playback
	song := catalogCandidate("directory-id")
	song.Extra["gdstudio_url_id"] = "audio-id"
	var urls atomic.Int32
	p.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) { return nil, nil },
		url: func(_ context.Context, song model.Song) (model.Song, string, error) {
			if urls.Add(1) == 1 {
				return song, address + "/old", nil
			}
			return song, address + "/fresh", nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	first, err := svc.ResolveContext(ctx, song, nil)
	if err != nil || first == nil || !svc.IsVerifiedFull(first.Song) {
		t.Fatalf("初始路线应完整: %+v %v", first, err)
	}
	got, err := svc.ResolveContext(ctx, song, &first.Song)
	if err != nil || got == nil || got.Song.URL != address+"/fresh" || urls.Load() != 2 || !svc.IsVerifiedFull(got.Song) {
		t.Fatalf("失败刷新必须移除精确取流 ID 的旧地址和证明: got=%+v err=%v urls=%d", got, err, urls.Load())
	}
}

func TestCatalogsShareSameRequestWithDifferentDirectoryIDs(t *testing.T) {
	svc, address := testPlayback(t)
	p := svc.playback
	p.catalogHedge = 0
	public := catalogCandidate("audio-id")
	backup := catalogCandidate("another-directory-id")
	backup.Extra["gdstudio_url_id"] = public.ID
	var urlCalls atomic.Int32
	backupChecked := make(chan struct{})
	var backupOnce sync.Once
	p.catalog = func(context.Context, string) ([]model.Song, error) {
		return []model.Song{public}, nil
	}
	p.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) {
			backupOnce.Do(func() { close(backupChecked) })
			return []model.Song{backup}, nil
		},
		url: func(ctx context.Context, song model.Song) (model.Song, string, error) {
			urlCalls.Add(1)
			select {
			case <-backupChecked:
			case <-ctx.Done():
				return song, "", ctx.Err()
			}
			return song, address, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := p.matchSupplemental(ctx, sampleSong("soda", "original"), nil)
	if err != nil || got == nil || !svc.IsVerifiedFull(*got) || urlCalls.Load() != 1 {
		t.Fatalf("不同目录 ID 指向同一取流 ID 时只应发一次请求: got=%+v err=%v urls=%d", got, err, urlCalls.Load())
	}
}
