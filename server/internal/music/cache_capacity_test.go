package music

import (
	"testing"
	"time"
)

func TestUpdatingFullCachePreservesOtherPlaybackEntries(t *testing.T) {
	cache := newTTLCache(3)
	for _, key := range []string{"full:playing", "url:next", "probe:next"} {
		cache.Set(key, "verified", time.Minute)
	}
	for i := range 32 {
		cache.Set("full:playing", i, time.Minute)
		for _, key := range []string{"url:next", "probe:next"} {
			if _, ok := cache.Get(key); !ok {
				t.Fatalf("refreshing a proof evicted %s from a full cache", key)
			}
		}
	}
	cache.Set("resolve:new", "new", time.Minute)
	if len(cache.items) != 3 {
		t.Fatalf("adding a new key must still respect the capacity: %d", len(cache.items))
	}
	if value, ok := cache.Get("resolve:new"); !ok || value != "new" {
		t.Fatal("new entry was not retained")
	}
}
