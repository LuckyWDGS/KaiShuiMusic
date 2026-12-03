package library

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/guohuiyuan/music-lib/model"
)

func song(id string) model.Song {
	return model.Song{ID: id, Source: "netease", Name: "歌曲 " + id, URL: "https://cdn.example/" + id}
}

func TestStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "library.json")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetLike(song("1"), true); err != nil {
		t.Fatal(err)
	}
	data, err := store.CreatePlaylist("通勤")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPlaylistSong(data.Created[0].ID, song("2"), true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddHistory(song("3")); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	got := reopened.Snapshot()
	if len(got.Likes) != 1 || got.Likes[0].ID != "1" || got.Likes[0].URL != "" {
		t.Fatalf("likes = %+v, want song 1 without URL", got.Likes)
	}
	if len(got.Created) != 1 || len(got.Created[0].Songs) != 1 || got.Created[0].Songs[0].ID != "2" {
		t.Fatalf("created = %+v", got.Created)
	}
	if len(got.History) != 1 || got.History[0].ID != "3" {
		t.Fatalf("history = %+v", got.History)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temporary file left behind: %v", err)
	}
}

func TestOpenBacksUpCorruptFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "library.json")
	corrupt := []byte(`{"likes": [ {"id": "1"`)
	if err := os.WriteFile(path, corrupt, 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Snapshot(); len(got.Likes) != 0 {
		t.Fatalf("corrupt library should start empty, got %+v", got.Likes)
	}
	entries, _ := os.ReadDir(dir)
	var backup string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "library.json.corrupt-") {
			backup = filepath.Join(dir, entry.Name())
		}
	}
	if backup == "" {
		t.Fatal("corrupt library was not backed up")
	}
	if saved, _ := os.ReadFile(backup); string(saved) != string(corrupt) {
		t.Fatalf("backup content = %q", saved)
	}
	// 之后的写入不能触碰备份。
	if _, err := store.SetLike(song("9"), true); err != nil {
		t.Fatal(err)
	}
	if saved, _ := os.ReadFile(backup); string(saved) != string(corrupt) {
		t.Fatal("backup was modified by a later write")
	}
}

func TestOpenEmptyFileStartsFresh(t *testing.T) {
	path := filepath.Join(t.TempDir(), "library.json")
	if err := os.WriteFile(path, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := store.Snapshot(); got.Likes == nil || got.Created == nil {
		t.Fatalf("lists must be non-nil for JSON clients: %+v", got)
	}
}

// Snapshot 在锁外被序列化；之后的原地修改不能改到已经交出去的副本。
func TestSnapshotIsIndependentOfLaterWrites(t *testing.T) {
	store, err := Open(filepath.Join(t.TempDir(), "library.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"甲", "乙", "丙"} {
		if _, err := store.CreatePlaylist(name); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"a", "b", "c"} {
		if _, err := store.SetPlaylist(SavedPlaylist{Playlist: model.Playlist{ID: id, Source: "qq"}, Kind: "playlist"}, true); err != nil {
			t.Fatal(err)
		}
	}
	before := store.Snapshot()
	if _, err := store.DeletePlaylist(before.Created[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetPlaylist(SavedPlaylist{Playlist: model.Playlist{ID: "c", Source: "qq"}, Kind: "playlist"}, false); err != nil {
		t.Fatal(err)
	}
	if names := []string{before.Created[0].Name, before.Created[1].Name, before.Created[2].Name}; names[0] != "甲" || names[1] != "乙" || names[2] != "丙" {
		t.Fatalf("snapshot created playlists changed: %v", names)
	}
	if ids := []string{before.Playlists[0].ID, before.Playlists[1].ID, before.Playlists[2].ID}; ids[0] != "c" || ids[1] != "b" || ids[2] != "a" {
		t.Fatalf("snapshot saved playlists changed: %v", ids)
	}
}
