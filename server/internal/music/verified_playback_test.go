package music

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
)

func TestSDKCannotReplaceExpectedDurationWithPreview(t *testing.T) {
	svc, base := testPlayback(t)
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(song *model.Song) (string, error) { song.Duration = 60; return base + "/short", nil }
	}
	song := sampleSong("qq", "hidden-preview")
	if result, err := svc.Resolve(song); err == nil || result != nil {
		t.Fatalf("SDK覆盖期望时长后不能接受试听: %+v %v", result, err)
	}
}

func TestStreamRevalidatesRefreshedURLAndRejectsPreview(t *testing.T) {
	svc, base := testPlayback(t)
	var calls atomic.Int32
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) {
			if calls.Add(1) == 1 {
				return base + "/full", nil
			}
			return base + "/short", nil
		}
	}
	song := sampleSong("qq", "expires")
	if _, err := svc.Resolve(song); err != nil {
		t.Fatal(err)
	}
	svc.playback.cache.Delete("full:" + playbackCandidateKey(song))
	svc.playback.cache.Delete(playbackURLKey(song))
	if got, err := svc.VerifyPlaybackContext(context.Background(), song); err == nil || got.URL != "" {
		t.Fatalf("地址过期后取到试听必须在发出音频前拒绝: %+v %v", got, err)
	}
}

func TestVerificationKeepsTransientFailureRetryable(t *testing.T) {
	svc, address := testPlayback(t)
	var calls atomic.Int32
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) {
			if calls.Add(1) == 1 {
				return "", context.DeadlineExceeded
			}
			return address, nil
		}
	}
	song := sampleSong("qq", "transient-verification")
	if got, err := svc.VerifyPlaybackContext(context.Background(), song); !IsPlaybackTransient(err) || got.URL != "" {
		t.Fatalf("temporary validation failure must not become a missing track: %+v %v", got, err)
	}
	if got, err := svc.VerifyPlaybackContext(context.Background(), song); err != nil || !svc.IsVerifiedFull(got) || calls.Load() != 2 {
		t.Fatalf("temporary failure must permit immediate revalidation: %+v %v calls=%d", got, err, calls.Load())
	}
}

func TestFullProofIsolatedByProvider(t *testing.T) {
	svc, base := testPlayback(t)
	native := sampleSong("netease", "same")
	supplemental := copySong(native)
	supplemental.Extra = map[string]string{"playback_provider": "gdstudio"}
	testRecordFull(t, svc, native, base+"/native")
	testRecordFull(t, svc, supplemental, base+"/supplemental")
	for _, song := range []model.Song{native, supplemental} {
		got, err := svc.VerifyPlaybackContext(context.Background(), song)
		if err != nil || !svc.IsVerifiedFull(got) {
			t.Fatalf("提供方证明被其它提供方覆盖: %+v %v", got, err)
		}
		if song.Extra["playback_provider"] == "gdstudio" && got.URL != base+"/supplemental" {
			t.Fatal(got.URL)
		}
		if song.Extra["playback_provider"] == "" && got.URL != base+"/native" {
			t.Fatal(got.URL)
		}
	}
}

func TestKnownNeteaseIDUsesSupplementalWithoutSearch(t *testing.T) {
	svc, base := testPlayback(t)
	svc.playback.hedge = time.Second
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { return "", errors.New("native restricted") }
	}
	var searches atomic.Int32
	svc.playback.search = func(string) core.SearchFunc { return nil }
	svc.playback.supplemental = testSupplemental{
		find: func(context.Context, string, string) ([]model.Song, error) { searches.Add(1); return nil, nil },
		url:  func(_ context.Context, song model.Song) (model.Song, string, error) { return song, base, nil },
	}
	song := sampleSong("netease", "known")
	got, err := svc.Resolve(song)
	if err != nil || got.Song.Extra["playback_provider"] != "gdstudio" {
		t.Fatalf("不能直接取已知ID: %+v %v", got, err)
	}
	if searches.Load() != 0 {
		t.Fatal("已知ID不应先搜索同一首")
	}
}
