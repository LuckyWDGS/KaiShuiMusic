package music

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

const songListTTL = 30 * time.Minute

func songListFile(key string) string {
	return fmt.Sprintf("songs-%x.json", sha256.Sum256([]byte(key)))
}

// 推荐与频道的元数据保留一天；重启先展示磁盘内容，仅刷新用户实际访问的列表。
// 地址和音频不在这里存储，它们各自遵守播放解析和音频缓存的有效期。
func (s *Service) cachedSongs(key string, fetch func() ([]model.Song, error)) ([]model.Song, error) {
	fromDisk := false
	songs, err := cached(s.cache, key, songListTTL, func() ([]model.Song, error) {
		var disk []model.Song
		if s.loadDisk(songListFile(key), 24*time.Hour, &disk) && len(disk) > 0 {
			fromDisk = true
			return disk, nil
		}
		fresh, err := fetch()
		if err == nil && len(fresh) > 0 {
			s.saveSongs(key, fresh)
		}
		return fresh, err
	})
	// cached 已写入磁盘快照后再刷新，避免旧结果覆盖先完成的新结果。
	if err == nil && fromDisk {
		if _, running := s.refreshing.LoadOrStore(key, true); !running {
			go func() {
				defer s.refreshing.Delete(key)
				fresh, err := fetch()
				if err == nil && len(fresh) > 0 {
					s.saveSongs(key, fresh)
					s.cache.Set(key, fresh, songListTTL)
				}
			}()
		}
	}
	return songs, err
}

func (s *Service) saveSongs(key string, songs []model.Song) {
	if s.cacheDir == "" {
		return
	}
	// 只保存列表所需的歌曲信息，播放签名地址不能跨重启当成永久地址。
	snapshot := make([]model.Song, min(len(songs), 1000))
	for i := range snapshot {
		snapshot[i] = copySong(songs[i])
		snapshot[i].URL = ""
	}
	s.saveDisk(songListFile(key), snapshot)

	// 文件名为本模块生成的散列，最多保留 32 个列表，避免任意频道积累快照。
	entries, _ := os.ReadDir(s.cacheDir)
	type entry struct {
		name string
		time time.Time
	}
	var files []entry
	for _, file := range entries {
		if file.IsDir() || !strings.HasPrefix(file.Name(), "songs-") || !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		if info, err := file.Info(); err == nil {
			files = append(files, entry{file.Name(), info.ModTime()})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].time.After(files[j].time) })
	for _, file := range files[min(32, len(files)):] {
		_ = os.Remove(filepath.Join(s.cacheDir, file.name))
	}
}
