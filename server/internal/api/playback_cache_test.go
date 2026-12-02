package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/music"
	"github.com/guohuiyuan/music-lib/model"
)

func TestResolveUsesPersistedFullAudioWithoutNetwork(t *testing.T) {
	dir := t.TempDir()
	cache := newAudioFileCache(dir)
	cache.store("qq:ready", "audio/mpeg", []byte("ID3complete-audio-fixture"))
	server := &Server{diskAudio: newAudioFileCache(dir)} // 无 music：命中不能访问 SDK。
	request := httptest.NewRequest(http.MethodPost, "/api/resolve", bytes.NewBufferString(`{"id":"ready","source":"qq","name":"Song","url":"https://expired.invalid/audio"}`))
	response := httptest.NewRecorder()
	server.handleResolve(response, request)
	var result music.Resolved
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || result.Preview || result.Song.ID != "ready" || result.Song.URL != "" || result.ExpiresAt <= time.Now().UnixMilli() || response.Header().Get("X-Audio-Cache") != "HIT" {
		t.Fatalf("完整缓存应直接复用，无签名地址: %d %+v", response.Code, result)
	}
}

func TestResolveFailureInvalidatesPersistedAudio(t *testing.T) {
	cache := newAudioFileCache(t.TempDir())
	cache.store("not-a-source:broken", "audio/mpeg", []byte("ID3complete-audio-fixture"))
	memory := newAudioCache(2)
	_, _ = memory.load(context.Background(), "not-a-source:broken:url:old", func(context.Context) ([]byte, error) { return []byte("broken"), nil })
	server := &Server{music: music.NewService(""), diskAudio: cache, audio: memory}
	request := httptest.NewRequest(http.MethodPost, "/api/resolve", bytes.NewBufferString(`{"id":"broken","source":"not-a-source","failed":{"id":"broken","source":"not-a-source"}}`))
	server.handleResolve(httptest.NewRecorder(), request)
	if cache.has("not-a-source:broken") {
		t.Fatal("播放器失败恢复必须先删除破损音频，再重新解析")
	}
	if len(memory.items) != 0 || memory.size != 0 || len(memory.order) != 0 {
		t.Fatal("failed recovery left decrypted audio in memory")
	}
}

func TestFeedPrioritizesLocalFullAudio(t *testing.T) {
	cache := newAudioFileCache(t.TempDir())
	cache.store("qq:ready", "audio/mpeg", []byte("ID3complete-audio-fixture"))
	server := &Server{diskAudio: cache}
	songs := []model.Song{{ID: "uncached", Source: "qq"}, {ID: "ready", Source: "qq"}}
	server.prioritizeCachedAudio(songs)
	if songs[0].ID != "ready" || songs[1].ID != "uncached" {
		t.Fatal("自动推荐首曲应优先已有完整缓存，其余曲目仍然保留")
	}
}

func TestStreamCacheKeySeparatesSupplementalProvider(t *testing.T) {
	native := model.Song{Source: "netease", ID: "same-id"}
	supplemental := model.Song{Source: "netease", ID: "same-id", Extra: map[string]string{"playback_provider": "gdstudio"}}
	if streamCacheKey(native) == streamCacheKey(supplemental) {
		t.Fatal("原生与补充提供方不能共享同一个音频缓存键")
	}
}

func TestServerUsesFreshFullAudioCacheVersion(t *testing.T) {
	dir := t.TempDir()
	server := New(music.NewService(""), nil, nil, dir, nil)
	if server.diskAudio.dir != filepath.Join(dir, "data", "cache", "audio-v2") {
		t.Fatal("old audio cache must not bypass stricter verification")
	}
}
