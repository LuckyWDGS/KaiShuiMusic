package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/guohuiyuan/music-lib/model"
)

func gdCacheSong(id string) model.Song {
	return model.Song{Source: "netease", ID: "catalog", Extra: map[string]string{
		"playback_provider": "gdstudio", "gdstudio_url_id": id,
	}}
}

func TestGDFileCacheKeepsActualURLIDsSeparateAfterRestart(t *testing.T) {
	dir := t.TempDir()
	cache := newAudioFileCache(dir)
	first, second := gdCacheSong("audio-a"), gdCacheSong("audio-b")
	firstBytes, secondBytes := []byte("ID3first-route-fixture"), []byte("ID3second-route-fixture")
	cache.store(streamCacheKey(first), "audio/mpeg", firstBytes)
	server := &Server{diskAudio: newAudioFileCache(dir)} // Hits must not call a music service.
	if _, ok := server.cachedPlayback(first); !ok {
		t.Fatal("the completed route should survive restart")
	}
	if _, ok := server.cachedPlayback(second); ok {
		t.Fatal("a different URL-ID inherited the first route's bytes")
	}
	server.diskAudio.store(streamCacheKey(second), "audio/mpeg", secondBytes)
	server.diskAudio = newAudioFileCache(dir)
	for _, test := range []struct {
		song model.Song
		want []byte
	}{{first, firstBytes}, {second, secondBytes}} {
		extra, _ := json.Marshal(test.song.Extra)
		query := url.Values{"source": {test.song.Source}, "id": {test.song.ID}, "extra": {string(extra)}}
		request := httptest.NewRequest(http.MethodGet, "/api/stream?"+query.Encode(), nil)
		request.Header.Set("Range", "bytes=3-8")
		response := httptest.NewRecorder()
		server.handleStream(response, request)
		if response.Code != http.StatusPartialContent || response.Header().Get("X-Audio-Cache") != "HIT" || !bytes.Equal(response.Body.Bytes(), test.want[3:9]) {
			t.Fatalf("wrong cached route: status=%d bytes=%q", response.Code, response.Body.Bytes())
		}
	}
	server.diskAudio.invalidate(streamCacheKey(first))
	if _, ok := server.cachedPlayback(first); ok {
		t.Fatal("failed route remained cached")
	}
	if _, ok := server.cachedPlayback(second); !ok {
		t.Fatal("failure of one URL-ID removed the other verified route")
	}
}

func TestGDLegacyAmbiguousFilesAreNotReused(t *testing.T) {
	cache := newAudioFileCache(t.TempDir())
	cache.store("netease:catalog:via:gdstudio", "audio/mpeg", []byte("ID3unknown-url-id-fixture"))
	native := model.Song{Source: "qq", ID: "unchanged"}
	cache.store(streamCacheKey(native), "audio/mpeg", []byte("ID3native-fixture"))
	server := &Server{diskAudio: cache}
	for _, song := range []model.Song{gdCacheSong(""), gdCacheSong("catalog"), gdCacheSong("different")} {
		if _, ok := server.cachedPlayback(song); ok {
			t.Fatal("an old GD file without an actual URL-ID bypassed validation")
		}
	}
	if _, ok := server.cachedPlayback(native); !ok {
		t.Fatal("migration should preserve other providers' complete files")
	}
	// An omitted URL-ID and the same explicit directory ID make the same request.
	cache.store(streamCacheKey(gdCacheSong("")), "audio/mpeg", []byte("ID3default-route-fixture"))
	if _, ok := server.cachedPlayback(gdCacheSong("catalog")); !ok {
		t.Fatal("equivalent default and explicit URL-IDs did not share their verified file")
	}
}
