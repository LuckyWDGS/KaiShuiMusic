package music

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

// 先从原平台公开目录取得准确 ID，再使用补充接口取流。目录慢或候选失败时，
// 原有 GD 目录仍并行补漏；两个目录仅共享本轮去重，不缓存临时失败。
func (p *playbackResolver) matchSupplemental(ctx context.Context, orig model.Song, excluded map[string]bool) (*model.Song, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	seen := make(map[string]bool)
	claim := func(key string) bool {
		mu.Lock()
		defer mu.Unlock()
		if seen[key] {
			return false
		}
		seen[key] = true
		return true
	}
	backup := func() (*model.Song, error) {
		return p.matchSearch(ctx, "netease", orig, excluded, claim, "match-search:gdstudio:netease:", func(parent context.Context, query string) ([]model.Song, error) {
			work, cancel := context.WithTimeout(parent, gdStudioTimeout)
			defer cancel()
			return p.supplemental.search(work, "netease", query)
		})
	}
	if p.catalog == nil {
		return backup()
	}
	results := make(chan playbackSearchResult, 2)
	go func() {
		song, err := p.matchSearch(ctx, "netease", orig, excluded, claim, "match-search:netease-catalog:", p.catalog)
		results <- playbackSearchResult{song, err}
	}()
	timer := time.NewTimer(p.catalogHedge)
	defer timer.Stop()
	backupStarted, remaining := false, 1
	startBackup := func() {
		if backupStarted {
			return
		}
		backupStarted = true
		remaining++
		go func() {
			song, err := backup()
			results <- playbackSearchResult{song, err}
		}()
	}
	var failures []error
	for remaining > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			startBackup()
		case result := <-results:
			remaining--
			if result.song != nil {
				return result.song, nil
			}
			failures = append(failures, result.err)
			// 快目录已失败时直接补漏，不再等 hedge 到期。
			startBackup()
		}
	}
	return nil, errors.Join(failures...)
}
