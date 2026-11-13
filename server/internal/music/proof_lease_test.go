package music

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

func testRecordFull(t *testing.T, svc *Service, song model.Song, address string) model.Song {
	t.Helper()
	ticket := svc.playback.beginProofWrite(song)
	defer ticket.release()
	if !ticket.bind(context.Background(), song, address) || !svc.playback.recordFull(context.Background(), ticket, song, address) {
		t.Fatal("failed to create fixture proof")
	}
	song.URL = address
	return song
}

func TestPlaybackLeaseSurvivesNaturalProofExpiryAndEviction(t *testing.T) {
	for _, eviction := range []string{"ttl", "capacity"} {
		t.Run(eviction, func(t *testing.T) {
			svc := NewService("")
			song := testRecordFull(t, svc, sampleSong("fixture", "active"), "https://cdn.invalid/active")
			lease := svc.AcquirePlaybackLease(song)
			if lease == nil {
				t.Fatal("valid proof did not grant lease")
			}
			defer lease.Release()
			c, key := svc.playback.cache, "full:"+playbackCandidateKey(song)
			c.mu.Lock()
			if eviction == "ttl" {
				item := c.items[key]
				item.expires = time.Now().Add(-time.Second)
				c.items[key] = item
			} else {
				c.max = 1
				c.setLocked("directory", "replacement", time.Minute)
			}
			c.mu.Unlock()
			if svc.IsVerifiedFull(song) || svc.AcquirePlaybackLease(song) != nil {
				t.Fatal("expired/evicted proof authorized a new response")
			}
			if !lease.Valid(song) {
				t.Fatal("natural eviction revoked the existing response")
			}
			committed := false
			if !lease.Guard(song, func() { committed = true }) || !committed {
				t.Fatal("existing response could not commit after natural eviction")
			}
			oldClient := model.Song{ID: song.ID, Source: song.Source}
			if _, err := svc.VerifyPlaybackContext(context.Background(), oldClient); err == nil {
				t.Fatal("new request bypassed expired proof")
			}
			svc.RevokePlaybackProof(song)
			if lease.Valid(song) || lease.Guard(song, func() { t.Error("revoked action ran") }) {
				t.Fatal("explicit failure after eviction did not revoke active lease")
			}
			lease.Release()
			if len(c.proofLeases) != 0 || len(c.proofWrites) != 0 {
				t.Fatal("released response retained proof tombstones")
			}
		})
	}
}

func TestPlaybackLeaseBindsCandidateURLAndDuration(t *testing.T) {
	svc := NewService("")
	song := sampleSong("netease", "catalog")
	song.Extra = map[string]string{"playback_provider": "gdstudio", "gdstudio_url_id": "url-one"}
	song = testRecordFull(t, svc, song, "https://cdn.invalid/one")
	lease := svc.AcquirePlaybackLease(song)
	if lease == nil {
		t.Fatal("missing lease")
	}
	defer lease.Release()
	for _, change := range []func(*model.Song){
		func(s *model.Song) { s.URL = "https://cdn.invalid/two" },
		func(s *model.Song) { s.ID = "other" },
		func(s *model.Song) { s.Extra["gdstudio_url_id"] = "url-two" },
		func(s *model.Song) { s.Duration = 300 },
	} {
		changed := copySong(song)
		change(&changed)
		if lease.Valid(changed) || lease.Guard(changed, func() { t.Error("mismatched candidate committed") }) || svc.AcquirePlaybackLease(changed) != nil {
			t.Fatal("lease escaped its verified candidate/URL/duration")
		}
	}
	fresh := testRecordFull(t, svc, song, "https://cdn.invalid/refreshed")
	newLease := svc.AcquirePlaybackLease(fresh)
	if newLease == nil || svc.AcquirePlaybackLease(song) != nil || lease.Valid(fresh) || !lease.Valid(song) {
		t.Fatal("URL refresh reused or corrupted the old response lease")
	}
	defer newLease.Release()
	svc.RevokePlaybackProof(fresh)
	if lease.Valid(song) || newLease.Valid(fresh) {
		t.Fatal("failure did not revoke both active URLs of the candidate")
	}
}

func TestPlaybackLeaseCommitAndExplicitDeleteAreLinearized(t *testing.T) {
	svc := NewService("")
	song := testRecordFull(t, svc, sampleSong("fixture", "commit"), "https://cdn.invalid/commit")
	lease := svc.AcquirePlaybackLease(song)
	defer lease.Release()
	entered, release, committed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() { lease.Guard(song, func() { close(entered); <-release }); close(committed) }()
	<-entered
	deleting, deleted := make(chan struct{}), make(chan struct{})
	go func() {
		close(deleting)
		svc.playback.cache.Delete("full:" + playbackCandidateKey(song))
		close(deleted)
	}()
	<-deleting
	select {
	case <-deleted:
		t.Fatal("explicit deletion crossed an in-progress atomic commit")
	default:
	}
	close(release)
	<-committed
	<-deleted
	if lease.Guard(song, func() { t.Error("commit ran after explicit deletion") }) {
		t.Fatal("deleted proof was still authorized")
	}
}

func TestRevokedLateProbeCannotResurrectProofAndFreshAttemptRecovers(t *testing.T) {
	data := testWAV(180)
	started, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(started); <-release })
		w.Header().Set("Content-Type", "audio/wav")
		http.ServeContent(w, r, "song.wav", time.Time{}, bytes.NewReader(data))
	}))
	defer upstream.Close()
	svc, _ := testPlayback(t)
	svc.playback.download = func(string) func(*model.Song) (string, error) {
		return func(*model.Song) (string, error) { return upstream.URL, nil }
	}
	song := sampleSong("qq", "late-probe")
	old := make(chan playableResult, 1)
	go func() { old <- svc.playback.checkPlayable(context.Background(), song) }()
	<-started
	svc.RevokePlaybackProof(song) // The probe itself remains live and really finishes later.
	close(release)
	result := <-old
	oldSong := copySong(song)
	oldSong.URL = upstream.URL
	if result.playable || svc.IsVerifiedFull(oldSong) || svc.AcquirePlaybackLease(oldSong) != nil {
		t.Fatal("late successful probe resurrected a revoked proof")
	}
	result = svc.playback.checkPlayable(context.Background(), song)
	if !result.playable {
		t.Fatalf("fresh validation could not recover: %v", result.err)
	}
	lease := svc.AcquirePlaybackLease(result.song)
	if lease == nil {
		t.Fatal("fresh attempt did not create a new proof")
	}
	lease.Release()
	if len(svc.playback.cache.proofWrites) != 0 || len(svc.playback.cache.proofLeases) != 0 {
		t.Fatal("finished attempts retained revocation tombstones")
	}
}

func TestProofWriteRejectsChangedCandidateURLAndCanceledContext(t *testing.T) {
	svc := NewService("")
	song := sampleSong("qq", "identity")
	ticket := svc.playback.beginProofWrite(song)
	defer ticket.release()
	if !ticket.bind(context.Background(), song, "https://cdn.invalid/one") {
		t.Fatal("initial binding failed")
	}
	if ticket.bind(context.Background(), song, "https://cdn.invalid/two") {
		t.Fatal("ticket rebound to another URL")
	}
	changed := copySong(song)
	changed.ID = "other"
	if svc.playback.recordFull(context.Background(), ticket, changed, "https://cdn.invalid/one") {
		t.Fatal("changed candidate created proof")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if svc.playback.recordFull(ctx, ticket, song, "https://cdn.invalid/one") {
		t.Fatal("canceled validation created proof")
	}
	svc.playback.cache.Delete("full:" + playbackCandidateKey(song))
	if svc.playback.recordFull(context.Background(), ticket, song, "https://cdn.invalid/one") {
		t.Fatal("revoked ticket recreated proof")
	}
}
