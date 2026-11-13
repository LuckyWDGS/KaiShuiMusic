package music

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

func TestSongListRestartReturnsDiskBeforeRefresh(t *testing.T) {
	dir := t.TempDir()
	service := &Service{cache: newTTLCache(16), cacheDir: dir}
	_, err := service.cachedSongs("station:playlist:1", func() ([]model.Song, error) {
		return []model.Song{{ID: "old", Source: "soda", URL: "https://signed.invalid/audio"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	restarted := &Service{cache: newTTLCache(16), cacheDir: dir}
	entered, release := make(chan struct{}, 1), make(chan struct{})
	defer close(release)
	fetch := func() ([]model.Song, error) {
		entered <- struct{}{}
		<-release
		return nil, errors.New("offline")
	}
	done := make(chan []model.Song, 1)
	go func() {
		songs, _ := restarted.cachedSongs("station:playlist:1", fetch)
		done <- songs
	}()
	select {
	case songs := <-done:
		if len(songs) != 1 || songs[0].ID != "old" || songs[0].URL != "" {
			t.Fatalf("重启应复用歌曲元数据，不能保留签名地址: %+v", songs)
		}
	case <-time.After(time.Second):
		t.Fatal("读取磁盘列表被联网刷新阻塞")
	}
	<-entered
	if songs, _ := restarted.cachedSongs("station:playlist:1", fetch); len(songs) != 1 {
		t.Fatal("刷新过程中旧列表应继续可用")
	}
}

func TestSongListRefreshReplacesSnapshotAndKeepsFailure(t *testing.T) {
	dir := t.TempDir()
	service := &Service{cache: newTTLCache(16), cacheDir: dir}
	service.saveSongs("feed-pool", []model.Song{{ID: "old", Source: "soda"}})
	var calls atomic.Int32
	_, err := service.cachedSongs("feed-pool", func() ([]model.Song, error) {
		calls.Add(1)
		return []model.Song{{ID: "new", Source: "qq"}}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		_, refreshing := service.refreshing.Load("feed-pool")
		if calls.Load() > 0 && !refreshing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("后台刷新未完成")
		}
		time.Sleep(time.Millisecond)
	}
	value, _ := service.cache.Get("feed-pool")
	if value.([]model.Song)[0].ID != "new" {
		t.Fatal("磁盘旧快照覆盖了新列表")
	}
	var disk []model.Song
	if !service.loadDisk(songListFile("feed-pool"), time.Hour, &disk) || disk[0].ID != "new" {
		t.Fatal("新列表未原子保存到磁盘")
	}
}

func TestSongListExpiredDiskDoesNotHideFreshData(t *testing.T) {
	dir := t.TempDir()
	service := &Service{cache: newTTLCache(16), cacheDir: dir}
	service.saveSongs("feed-pool", []model.Song{{ID: "old", Source: "soda"}})
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, songListFile("feed-pool")), old, old); err != nil {
		t.Fatal(err)
	}
	songs, err := service.cachedSongs("feed-pool", func() ([]model.Song, error) {
		return []model.Song{{ID: "fresh", Source: "qq"}}, nil
	})
	if err != nil || len(songs) != 1 || songs[0].ID != "fresh" {
		t.Fatalf("过期列表应重新加载: %+v %v", songs, err)
	}
}

func TestFastFirstUsesFullResultWithoutNetwork(t *testing.T) {
	service := &Service{playback: newPlaybackResolver()}
	songs := []model.Song{{ID: "vip", Source: "soda", IsVIP: true}, {ID: "free", Source: "soda"}, {ID: "ready", Source: "soda", IsVIP: true}}
	service.playback.cache.Set("resolve:soda:ready", resolutionOutcome{resolved: &Resolved{Song: songs[2]}}, time.Minute)
	service.putFastFirst(songs, "feed")
	if songs[0].ID != "ready" {
		t.Fatal("首曲应优先复用已确认的完整音源")
	}
	service.playback.cache.Delete("resolve:soda:ready")
	service.playback.cache.Set("resolve:soda:ready", resolutionOutcome{resolved: &Resolved{Song: songs[0], Preview: true}}, time.Minute)
	service.putFastFirst(songs, "feed")
	if songs[0].ID != "free" {
		t.Fatal("没有完整缓存时优先非会员歌曲，试听不能被选为完整缓存")
	}
}
