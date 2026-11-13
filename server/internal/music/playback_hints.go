package music

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/guohuiyuan/go-music-dl/core"
	"github.com/guohuiyuan/music-lib/model"
)

const (
	playbackHintLimit = 256
	playbackHintTTL   = 7 * 24 * time.Hour
)

// 只持久化歌曲身份与取流需要的静态 ID，不保存播放 URL、签名或账号信息。
type hintTrack struct {
	ID       string            `json:"id"`
	Source   string            `json:"source"`
	Name     string            `json:"name"`
	Artist   string            `json:"artist"`
	AlbumID  string            `json:"album_id,omitempty"`
	Duration int               `json:"duration"`
	Ext      string            `json:"ext,omitempty"`
	Bitrate  int               `json:"bitrate,omitempty"`
	Extra    map[string]string `json:"extra,omitempty"`
}

type playbackHint struct {
	Original   hintTrack `json:"original"`
	Candidate  hintTrack `json:"candidate"`
	VerifiedAt time.Time `json:"verified_at"`
}

type playbackHints struct {
	mu      sync.Mutex
	writeMu sync.Mutex
	path    string
	items   map[string]playbackHint
}

var hintExtraFields = map[string][]string{
	"netease":  {"song_id", "playback_provider", "gdstudio_url_id"},
	"qq":       {"song_id", "songmid"},
	"kugou":    {"hash", "file_hash", "hq_hash", "sq_hash", "res_hash", "ogg_128_hash", "ogg_320_hash", "album_audio_id", "audio_id", "album_id"},
	"kuwo":     {"rid"},
	"migu":     {"content_id", "copyright_id", "resource_type", "format_type"},
	"qianqian": {"tsid", "album_id"},
	"soda":     {"track_id", "album_id"},
}

func newPlaybackHints(path string) *playbackHints {
	return &playbackHints{path: path, items: make(map[string]playbackHint)}
}

// loadHints 在 Service 构造期间调用；加载失败只影响加速，不影响正常搜索。
func (p *playbackResolver) loadHints(cacheDir string) {
	path := ""
	if cacheDir != "" {
		path = filepath.Join(cacheDir, "playback-hints.json")
	}
	h := newPlaybackHints(path)
	p.hints = h
	if path == "" {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var disk struct {
		Version int            `json:"version"`
		Entries []playbackHint `json:"entries"`
	}
	if json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&disk) != nil || disk.Version != 1 {
		return
	}
	now := time.Now()
	for _, item := range disk.Entries {
		if !validHint(item, now) {
			continue
		}
		item.Original = hintMetadata(item.Original.song())
		item.Candidate = hintMetadata(item.Candidate.song())
		key := trackKey(item.Original.song())
		if old, ok := h.items[key]; !ok || item.VerifiedAt.After(old.VerifiedAt) {
			h.items[key] = item
		}
	}
	h.prune(now)
}

func (s *Service) CachedCandidate(original model.Song) (model.Song, bool) {
	return s.playback.hints.lookup(original)
}

func hintMetadata(song model.Song) hintTrack {
	h := hintTrack{ID: song.ID, Source: song.Source, Name: song.Name, Artist: song.Artist, AlbumID: song.AlbumID, Duration: song.Duration, Ext: song.Ext, Bitrate: song.Bitrate}
	if !staticHintID(h.AlbumID) {
		h.AlbumID = ""
	}
	for _, key := range hintExtraFields[song.Source] {
		value := song.Extra[key]
		if staticHintID(value) {
			if h.Extra == nil {
				h.Extra = make(map[string]string)
			}
			h.Extra[key] = value
		}
	}
	return h
}

func staticHintID(value string) bool {
	return value != "" && len(value) <= 256 && strings.IndexFunc(value, func(c rune) bool {
		return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("_|.-", c))
	}) < 0
}

func (h hintTrack) song() model.Song {
	return copySong(model.Song{ID: h.ID, Source: h.Source, Name: h.Name, Artist: h.Artist, AlbumID: h.AlbumID, Duration: h.Duration, Ext: h.Ext, Bitrate: h.Bitrate, Extra: h.Extra})
}

func validHint(item playbackHint, now time.Time) bool {
	if item.VerifiedAt.IsZero() || item.VerifiedAt.After(now.Add(time.Minute)) || !now.Before(item.VerifiedAt.Add(playbackHintTTL)) {
		return false
	}
	for _, song := range []hintTrack{item.Original, item.Candidate} {
		if !staticHintID(song.ID) || len(song.Name) > 512 || len(song.Artist) > 512 || strings.TrimSpace(song.Name) == "" || strings.TrimSpace(song.Artist) == "" || song.Duration < 0 || song.Duration > 24*60*60 {
			return false
		}
		if _, ok := hintExtraFields[song.Source]; !ok {
			return false
		}
	}
	return len(searchCandidates([]model.Song{item.Candidate.song()}, item.Candidate.Source, item.Original.song())) == 1
}

func sameHintIdentity(original hintTrack, current model.Song) bool {
	return trackKey(original.song()) == trackKey(current) && core.NormalizeText(original.Name) == core.NormalizeText(current.Name) && core.NormalizeText(original.Artist) == core.NormalizeText(current.Artist) && (original.Duration == 0 || current.Duration == 0 || core.IntAbs(original.Duration-current.Duration) <= max(5, min(12, original.Duration/25)))
}

func (h *playbackHints) lookup(original model.Song) (model.Song, bool) {
	if h == nil {
		return model.Song{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	item, ok := h.items[trackKey(original)]
	if !ok || !validHint(item, time.Now()) || !sameHintIdentity(item.Original, original) {
		return model.Song{}, false
	}
	return item.Candidate.song(), true
}

func (h *playbackHints) remember(original, candidate model.Song) {
	if h == nil {
		return
	}
	item := playbackHint{Original: hintMetadata(original), Candidate: hintMetadata(candidate), VerifiedAt: time.Now()}
	if !validHint(item, item.VerifiedAt) {
		return
	}
	h.mu.Lock()
	h.items[trackKey(original)] = item
	h.prune(item.VerifiedAt)
	h.mu.Unlock()
	if h.path != "" {
		go h.persist()
	}
}

func (h *playbackHints) forget(original model.Song) {
	if h == nil {
		return
	}
	h.mu.Lock()
	delete(h.items, trackKey(original))
	h.mu.Unlock()
	if h.path != "" {
		go h.persist()
	}
}

// 调用时持有 mu；按最近验证时间淘汰，重启后也遵守相同上限。
func (h *playbackHints) prune(now time.Time) {
	for key, item := range h.items {
		if !validHint(item, now) {
			delete(h.items, key)
		}
	}
	if len(h.items) <= playbackHintLimit {
		return
	}
	keys := make([]string, 0, len(h.items))
	for key := range h.items {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool { return h.items[keys[i]].VerifiedAt.Before(h.items[keys[j]].VerifiedAt) })
	for _, key := range keys[:len(keys)-playbackHintLimit] {
		delete(h.items, key)
	}
}

func (h *playbackHints) persist() {
	h.writeMu.Lock()
	defer h.writeMu.Unlock()
	h.mu.Lock()
	h.prune(time.Now())
	entries := make([]playbackHint, 0, len(h.items))
	for _, item := range h.items {
		entries = append(entries, item)
	}
	h.mu.Unlock()
	data, err := json.Marshal(struct {
		Version int            `json:"version"`
		Entries []playbackHint `json:"entries"`
	}{1, entries})
	if err != nil || os.MkdirAll(filepath.Dir(h.path), 0o755) != nil {
		return
	}
	f, err := os.CreateTemp(filepath.Dir(h.path), ".playback-hints-*")
	if err != nil {
		return
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr == nil && closeErr == nil {
		_ = os.Rename(f.Name(), h.path)
	}
}
