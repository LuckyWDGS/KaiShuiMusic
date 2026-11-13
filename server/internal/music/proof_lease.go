package music

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

// A validation attempt must be registered before contacting an upstream. This
// prevents a probe that finishes after explicit invalidation from resurrecting
// the deleted proof. Tickets disappear when their attempts finish.
type proofWrite struct {
	cache   *ttlCache
	key     string
	address string // bound once the upstream selects its URL, before probing it
	revoked atomic.Bool
}

func (p *playbackResolver) beginProofWrite(song model.Song) *proofWrite {
	c := p.cache
	key := "full:" + playbackCandidateKey(song)
	ticket := &proofWrite{cache: c, key: key}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.proofWrites == nil {
		c.proofWrites = make(map[string]map[*proofWrite]struct{})
	}
	if c.proofWrites[key] == nil {
		c.proofWrites[key] = make(map[*proofWrite]struct{})
	}
	c.proofWrites[key][ticket] = struct{}{}
	return ticket
}

func (ticket *proofWrite) bind(ctx context.Context, song model.Song, address string) bool {
	c := ticket.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || ticket.revoked.Load() || ticket.key != "full:"+playbackCandidateKey(song) ||
		!validPlaybackURL(address) || (ticket.address != "" && ticket.address != address) {
		return false
	}
	ticket.address = address
	return true
}

func (ticket *proofWrite) release() {
	c := ticket.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	ticket.revoked.Store(true)
	delete(c.proofWrites[ticket.key], ticket)
	if len(c.proofWrites[ticket.key]) == 0 {
		delete(c.proofWrites, ticket.key)
	}
}

// PlaybackLease authorizes only the already-verified candidate and URL of one
// response capture. Its lifetime is independent of the URL cache TTL, but an
// explicit proof invalidation revokes it. Callers must always Release it.
type PlaybackLease struct {
	cache    *ttlCache
	key      string
	address  string
	duration int
	revoked  atomic.Bool
}

func (s *Service) AcquirePlaybackLease(song model.Song) *PlaybackLease {
	if s == nil || s.playback == nil || song.URL == "" {
		return nil
	}
	c := s.playback.cache
	key := "full:" + playbackCandidateKey(song)
	c.mu.Lock()
	defer c.mu.Unlock()
	item, ok := c.items[key]
	proof, valid := item.value.(fullProof)
	if !ok || !valid || !time.Now().Before(item.expires) || proof.address != song.URL ||
		(song.Duration > 0 && !fullDurationMatches(song.Duration, float64(proof.song.Duration), false)) {
		return nil
	}
	lease := &PlaybackLease{cache: c, key: key, address: proof.address, duration: proof.song.Duration}
	if c.proofLeases == nil {
		c.proofLeases = make(map[string]map[*PlaybackLease]struct{})
	}
	if c.proofLeases[key] == nil {
		c.proofLeases[key] = make(map[*PlaybackLease]struct{})
	}
	c.proofLeases[key][lease] = struct{}{}
	return lease
}

func (lease *PlaybackLease) Valid(song model.Song) bool {
	return lease != nil && !lease.revoked.Load() && lease.key == "full:"+playbackCandidateKey(song) &&
		lease.address == song.URL && (song.Duration <= 0 || fullDurationMatches(song.Duration, float64(lease.duration), false))
}

// Guard linearizes the final cache commit with explicit proof revocation.
// The action may acquire the disk cache lock; it must not reenter music caches.
func (lease *PlaybackLease) Guard(song model.Song, action func()) bool {
	if lease == nil {
		return false
	}
	c := lease.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if !lease.Valid(song) {
		return false
	}
	if _, active := c.proofLeases[lease.key][lease]; !active {
		return false
	}
	action()
	return true
}

func (lease *PlaybackLease) Release() {
	if lease == nil {
		return
	}
	c := lease.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	lease.revoked.Store(true)
	delete(c.proofLeases[lease.key], lease)
	if len(c.proofLeases[lease.key]) == 0 {
		delete(c.proofLeases, lease.key)
	}
}

// RevokePlaybackProof must precede byte-cache invalidation in playback failure
// handlers, so a capture cannot obtain the old proof between the two steps.
func (s *Service) RevokePlaybackProof(song model.Song) {
	if s == nil || s.playback == nil {
		return
	}
	for _, key := range []string{trackKey(song), trackKey(song) + ":via:gdstudio", playbackCandidateKey(song)} {
		s.playback.cache.Delete("full:" + key)
	}
}
