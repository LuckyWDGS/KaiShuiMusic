package music

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
	"github.com/guohuiyuan/music-lib/soda"
)

func TestPlaybackHintsSurviveRestartWithoutSecrets(t *testing.T) {
	dir := t.TempDir()
	svc, _ := testPlayback(t)
	original, candidate := sampleSong("soda", "original"), sampleSong("migu", "candidate")
	original.URL = "https://example.invalid/audio?token=secret-signature"
	candidate.URL = original.URL
	candidate.Extra = map[string]string{"content_id": "12345", "copyright_id": "6789", "resource_type": "2", "format_type": "HQ", "url": original.URL, "cookie": "secret-cookie", "token": "secret-token"}
	svc.playback.hints.remember(original, candidate)
	svc.playback.hints.path = filepath.Join(dir, "playback-hints.json")
	svc.playback.hints.persist()
	data, err := os.ReadFile(svc.playback.hints.path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "secret") || strings.Contains(string(data), "https://") || strings.Contains(string(data), `"url"`) || strings.Contains(string(data), `"cookie"`) {
		t.Fatalf("映射中不应保存播放地址或凭据: %s", data)
	}
	restarted := NewService(dir)
	got, ok := restarted.CachedCandidate(original)
	if !ok || got.ID != candidate.ID || got.URL != "" || got.Extra["copyright_id"] != "6789" {
		t.Fatalf("重启未恢复必要静态ID: %+v %v", got, ok)
	}
	if restarted.IsVerifiedFull(got) {
		t.Fatal("持久元数据提示不能代替本次真实音频验证")
	}
	got.Extra["copyright_id"] = "modified"
	if next, _ := restarted.CachedCandidate(original); next.Extra["copyright_id"] != "6789" {
		t.Fatal("调用者修改提示污染了共享元数据")
	}
	original.Artist = "另一位歌手"
	if _, ok := restarted.CachedCandidate(original); ok {
		t.Fatal("同平台ID的身份信息已改变时不能套用旧映射")
	}
}

func TestPlaybackHintsRejectExpiredOrMismatchedEntries(t *testing.T) {
	original, candidate := sampleSong("soda", "original"), sampleSong("qq", "candidate")
	for _, tc := range []struct {
		name string
		edit func(*playbackHint)
	}{
		{"expired", func(h *playbackHint) { h.VerifiedAt = time.Now().Add(-playbackHintTTL - time.Hour) }},
		{"future", func(h *playbackHint) { h.VerifiedAt = time.Now().Add(time.Hour) }},
		{"cover", func(h *playbackHint) { h.Candidate.Artist = "翻唱歌手" }},
		{"live", func(h *playbackHint) { h.Candidate.Name += " (Live)" }},
		{"wrong duration", func(h *playbackHint) { h.Candidate.Duration = 60 }},
		{"unsafe id", func(h *playbackHint) { h.Candidate.ID = "https://example.invalid?signature=secret" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			item := playbackHint{hintMetadata(original), hintMetadata(candidate), time.Now()}
			tc.edit(&item)
			data, _ := json.Marshal(struct {
				Version int            `json:"version"`
				Entries []playbackHint `json:"entries"`
			}{1, []playbackHint{item}})
			if err := os.WriteFile(filepath.Join(dir, "playback-hints.json"), data, 0o600); err != nil {
				t.Fatal(err)
			}
			svc := NewService(dir)
			if _, ok := svc.CachedCandidate(original); ok {
				t.Fatal("过期或身份不符的磁盘提示不能使用")
			}
		})
	}
}

func TestPlaybackHintsKeepMostRecent256(t *testing.T) {
	h := newPlaybackHints("")
	base := time.Now().Add(-time.Hour)
	for i := range playbackHintLimit + 1 {
		original, candidate := sampleSong("soda", strconv.Itoa(i)), sampleSong("qq", "candidate")
		h.remember(original, candidate)
		item := h.items[trackKey(original)]
		item.VerifiedAt = base.Add(time.Duration(i) * time.Second)
		h.items[trackKey(original)] = item
	}
	if len(h.items) != playbackHintLimit {
		t.Fatalf("映射数量=%d", len(h.items))
	}
	if _, ok := h.lookup(sampleSong("soda", "0")); ok {
		t.Fatal("最旧的提示应被淘汰")
	}
	if _, ok := h.lookup(sampleSong("soda", strconv.Itoa(playbackHintLimit))); !ok {
		t.Fatal("最近成功的提示应保留")
	}
}

func TestHintCompetesWithOriginalBeforeFreshSearch(t *testing.T) {
	svc, _ := testPlayback(t)
	original, candidate := sampleSong("soda", "original"), sampleSong("qq", "hint")
	original.IsVIP = true
	svc.playback.hints.remember(original, candidate)
	release := make(chan struct{})
	defer close(release)
	svc.playback.soda = func(*model.Song) (*soda.DownloadInfo, error) { <-release; return nil, errors.New("slow") }
	var searches atomic.Int32
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) { searches.Add(1); return nil, nil })
	res, err := svc.Resolve(original)
	if err != nil || res.Song.ID != candidate.ID || !res.Switched || searches.Load() != 0 {
		t.Fatalf("已验证元数据提示应与慢原曲并行，不再重新搜: %+v %v searches=%d", res, err, searches.Load())
	}
}

func TestInvalidHintImmediatelyStartsFreshSearch(t *testing.T) {
	svc, address := testPlayback(t)
	original, candidate := sampleSong("soda", "original"), sampleSong("qq", "stale-hint")
	svc.playback.hints.remember(original, candidate)
	svc.playback.hedge = time.Hour
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(song *model.Song) (string, error) {
			if song.ID == candidate.ID {
				return "", errors.New("stale")
			}
			return address, nil
		}
	}
	svc.playback.search = sourceSearch("qq", func(string) ([]model.Song, error) { return []model.Song{sampleSong("qq", "fresh")}, nil })
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	res, err := svc.ResolveContext(ctx, original, nil)
	if err != nil || res.Song.ID != "fresh" {
		t.Fatalf("失效提示不应等待hedge再搜: %+v %v", res, err)
	}
	if next, _ := svc.CachedCandidate(original); next.ID != "fresh" {
		t.Fatal("应以新成功结果更新旧提示")
	}
}

func TestSlowHintDoesNotBlockFastOriginal(t *testing.T) {
	svc, address := testPlayback(t)
	original, candidate := sampleSong("soda", "original"), sampleSong("qq", "slow-hint")
	svc.playback.hints.remember(original, candidate)
	release := make(chan struct{})
	defer close(release)
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { <-release; return "", errors.New("slow") }
	}
	svc.playback.soda = func(*model.Song) (*soda.DownloadInfo, error) {
		return &soda.DownloadInfo{URL: address, Duration: 180}, nil
	}
	res, err := svc.Resolve(original)
	if err != nil || res.Switched || res.Song.ID != original.ID {
		t.Fatalf("原曲快速成功时不能等旧提示: %+v %v", res, err)
	}
}

func TestCanceledResolverWaitDoesNotCacheFailure(t *testing.T) {
	svc, address := testPlayback(t)
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	svc.playback.soda = func(*model.Song) (*soda.DownloadInfo, error) {
		calls.Add(1)
		close(started)
		<-release
		return &soda.DownloadInfo{URL: address, Duration: 180}, nil
	}
	song := sampleSong("soda", "cancel")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := svc.ResolveContext(ctx, song, nil); done <- err }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("调用者取消应立即返回: %v", err)
	}
	close(release)
	res, err := svc.Resolve(song)
	if err != nil || res.Song.ID != song.ID || calls.Load() != 1 || !svc.IsVerifiedFull(res.Song) {
		t.Fatalf("取消等待不能污染共享解析为负缓存: %+v %v calls=%d", res, err, calls.Load())
	}
}
