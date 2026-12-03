package provider

import (
	"context"
	"reflect"
	"sync"
	"testing"
)

type fake struct{ id string }

func (f fake) Info() Info { return Info{ID: f.id, Name: f.id, Kind: "plugin"} }

type fakeSearcher struct{ fake }

func (fakeSearcher) Search(context.Context, string, int, SearchType) (SearchResult, error) {
	return SearchResult{}, nil
}

type fakeFull struct{ fakeSearcher }

func (fakeFull) Stream(context.Context, Track, Quality) (Stream, error) { return Stream{}, nil }
func (fakeFull) Lyric(context.Context, Track) (Lyric, error)            { return Lyric{}, nil }

func TestRegistry(t *testing.T) {
	r := NewRegistry()
	if err := r.Put(fake{""}); err == nil {
		t.Fatal("provider without id accepted")
	}
	for _, p := range []Provider{fakeFull{fakeSearcher{fake{"plugin-b"}}}, fakeSearcher{fake{"plugin-a"}}, fake{"plugin-c"}} {
		if err := r.Put(p); err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	for _, p := range r.List() {
		ids = append(ids, p.Info().ID)
	}
	if !reflect.DeepEqual(ids, []string{"plugin-a", "plugin-b", "plugin-c"}) {
		t.Fatalf("List = %v", ids)
	}
	if got := r.Searchers(); !reflect.DeepEqual(got, []string{"plugin-a", "plugin-b"}) {
		t.Fatalf("Searchers = %v", got)
	}
	if got := r.SearchStreamers(); !reflect.DeepEqual(got, []string{"plugin-b"}) {
		t.Fatalf("SearchStreamers = %v", got)
	}
	if _, ok := r.Streamer("plugin-a"); ok {
		t.Fatal("searcher reported as streamer")
	}
	if _, ok := r.Lyricist("plugin-b"); !ok {
		t.Fatal("full provider missing lyric capability")
	}
	// 同 ID 替换（插件升级）。
	if err := r.Put(fake{"plugin-b"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.Searcher("plugin-b"); ok {
		t.Fatal("replaced provider still searchable")
	}
	r.Remove("plugin-b")
	if _, ok := r.Get("plugin-b"); ok {
		t.Fatal("removed provider still present")
	}
	var nilRegistry *Registry
	if _, ok := nilRegistry.Get("x"); ok || nilRegistry.List() != nil {
		t.Fatal("nil registry must be empty")
	}
}

func TestRegistryConcurrentUse(t *testing.T) {
	r := NewRegistry()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = r.Put(fakeFull{fakeSearcher{fake{"plugin-x"}}})
				r.Remove("plugin-x")
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = r.SearchStreamers()
				_, _ = r.Streamer("plugin-x")
			}
		}()
	}
	wg.Wait()
}
