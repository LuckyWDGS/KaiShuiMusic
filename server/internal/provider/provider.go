// Package provider defines the seam between the player core and music
// sources. A source (a user-installed JS plugin today; local files, Subsonic
// and the legacy go-music-dl adapter later) implements Provider plus any of
// the optional capability interfaces, and registers itself in a Registry.
//
// The core never trusts a provider's claims about completeness: stream URLs
// returned here still go through the full-track verification in package music.
package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"sync"
)

// Quality names follow the MusicFree plugin protocol.
type Quality string

const (
	QualityLow      Quality = "low"
	QualityStandard Quality = "standard"
	QualityHigh     Quality = "high"
	QualitySuper    Quality = "super"
)

// SearchType names follow the MusicFree plugin protocol.
type SearchType string

const (
	SearchMusic SearchType = "music"
	SearchAlbum SearchType = "album"
	SearchSheet SearchType = "sheet"
)

// Capability names reported in Info.Capabilities.
const (
	CapSearch = "search"
	CapStream = "stream"
	CapLyric  = "lyric"
)

// Track is a song as described by its provider.
type Track struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Title    string `json:"title"`
	Artist   string `json:"artist"`
	Album    string `json:"album,omitempty"`
	Cover    string `json:"cover,omitempty"`
	Duration int    `json:"duration,omitempty"` // seconds; 0 when unknown
	// Ext is opaque data the provider needs to address the track again (a
	// plugin's original item, platform hashes). It is round-tripped to the
	// provider and may come back from the web client, so providers must treat
	// it as untrusted input. The core never derives cache keys or playback
	// proofs from it.
	Ext map[string]string `json:"ext,omitempty"`
}

// SearchResult is one page of results.
type SearchResult struct {
	Tracks []Track
	End    bool // no further pages
}

// Stream is a playable address with the request headers the source requires.
type Stream struct {
	URL    string
	Header http.Header
}

// Lyric holds LRC text.
type Lyric struct {
	LRC         string
	Translation string
}

// Info describes a provider.
type Info struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Version      string   `json:"version,omitempty"`
	Author       string   `json:"author,omitempty"`
	Homepage     string   `json:"homepage,omitempty"`
	Kind         string   `json:"kind"` // "plugin" | "builtin"
	Capabilities []string `json:"capabilities"`
}

// Provider is implemented by every source.
type Provider interface {
	Info() Info
}

// Searcher finds tracks. page starts at 1.
type Searcher interface {
	Search(ctx context.Context, query string, page int, typ SearchType) (SearchResult, error)
}

// Streamer returns a playable address for a track it produced.
type Streamer interface {
	Stream(ctx context.Context, track Track, quality Quality) (Stream, error)
}

// Lyricist returns lyrics for a track it produced.
type Lyricist interface {
	Lyric(ctx context.Context, track Track) (Lyric, error)
}

// ErrUnsupported is returned when a provider lacks a capability.
var ErrUnsupported = errors.New("provider does not support this operation")

// ErrNoStream is returned (possibly wrapped) by Streamer.Stream when the
// provider ran to completion but gave no usable playback address, e.g. for a
// VIP-only or removed track. Unlike a timeout it is a definitive answer.
var ErrNoStream = errors.New("provider returned no playback address")

// Registry holds the active providers. It is safe for concurrent use.
type Registry struct {
	mu        sync.RWMutex
	providers map[string]Provider
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{providers: map[string]Provider{}}
}

// Put registers p, replacing any provider with the same ID (plugin upgrade).
func (r *Registry) Put(p Provider) error {
	id := p.Info().ID
	if id == "" {
		return fmt.Errorf("provider without id")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.providers[id] = p
	return nil
}

// Remove unregisters the provider with the given ID, if present.
func (r *Registry) Remove(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.providers, id)
}

// Get returns the provider with the given ID.
func (r *Registry) Get(id string) (Provider, bool) {
	if r == nil {
		return nil, false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	p, ok := r.providers[id]
	return p, ok
}

// List returns all providers sorted by ID.
func (r *Registry) List() []Provider {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]Provider, 0, len(r.providers))
	for _, p := range r.providers {
		out = append(out, p)
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Info().ID < out[j].Info().ID })
	return out
}

// Searcher returns the provider with id if it can search.
func (r *Registry) Searcher(id string) (Searcher, bool) {
	p, ok := r.Get(id)
	if !ok {
		return nil, false
	}
	s, ok := p.(Searcher)
	return s, ok
}

// Streamer returns the provider with id if it can stream.
func (r *Registry) Streamer(id string) (Streamer, bool) {
	p, ok := r.Get(id)
	if !ok {
		return nil, false
	}
	s, ok := p.(Streamer)
	return s, ok
}

// Lyricist returns the provider with id if it can provide lyrics.
func (r *Registry) Lyricist(id string) (Lyricist, bool) {
	p, ok := r.Get(id)
	if !ok {
		return nil, false
	}
	l, ok := p.(Lyricist)
	return l, ok
}

// SearchStreamers lists IDs of providers that can both search and stream,
// i.e. that can take part in cross-source matching.
func (r *Registry) SearchStreamers() []string {
	var ids []string
	for _, p := range r.List() {
		_, search := p.(Searcher)
		_, stream := p.(Streamer)
		if search && stream {
			ids = append(ids, p.Info().ID)
		}
	}
	return ids
}

// Searchers lists IDs of providers that can search.
func (r *Registry) Searchers() []string {
	var ids []string
	for _, p := range r.List() {
		if _, ok := p.(Searcher); ok {
			ids = append(ids, p.Info().ID)
		}
	}
	return ids
}
