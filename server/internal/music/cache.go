package music

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// loadDisk 读取磁盘缓存（超过 maxAge 视为过期），用于程序重启后秒开
func (s *Service) loadDisk(name string, maxAge time.Duration, v any) bool {
	if s.cacheDir == "" {
		return false
	}
	p := filepath.Join(s.cacheDir, name)
	info, err := os.Stat(p)
	if err != nil || time.Since(info.ModTime()) > maxAge {
		return false
	}
	b, err := os.ReadFile(p)
	return err == nil && json.Unmarshal(b, v) == nil
}

func (s *Service) saveDisk(name string, v any) {
	if s.cacheDir == "" {
		return
	}
	b, err := json.Marshal(v)
	if err != nil || os.MkdirAll(s.cacheDir, 0o755) != nil {
		return
	}
	file, err := os.CreateTemp(s.cacheDir, ".cache-*")
	if err != nil {
		return
	}
	tmp := file.Name()
	defer os.Remove(tmp)
	_, writeErr := file.Write(b)
	closeErr := file.Close()
	if writeErr == nil && closeErr == nil {
		_ = os.Rename(tmp, filepath.Join(s.cacheDir, name))
	}
}

// ttlCache 是一个极简的内存缓存，用于缓存首页、榜单、歌单等变化不频繁的数据，
// 避免每次打开页面都去请求上游平台。
type ttlCache struct {
	mu            sync.Mutex
	items         map[string]cacheItem
	calls         map[string]*cacheCall
	playbackCalls map[string]*playbackCacheCall
	proofLeases   map[string]map[*PlaybackLease]struct{} // only active response captures; no expired-key tombstones
	proofWrites   map[string]map[*proofWrite]struct{}    // only in-flight validation attempts
	max           int
}

// cacheCall 是一次进行中的加载，相同 key 的并发请求共用它的结果
type cacheCall struct {
	done  chan struct{}
	value any
	err   error
}

const playbackWorkGrace = 100 * time.Millisecond

// 播放加载随最后一个等待者离开而取消；元数据加载仍沿用 cacheCall 的后台更新语义。
// 除 done 关闭后的结果读取外，字段均由 ttlCache.mu 保护。
type playbackCacheCall struct {
	done     chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	value    any
	err      error
	waiters  int
	timer    *time.Timer
	finished bool
}

type cacheItem struct {
	value   any
	expires time.Time
}

func newTTLCache(max int) *ttlCache {
	return &ttlCache{items: make(map[string]cacheItem), calls: make(map[string]*cacheCall), playbackCalls: make(map[string]*playbackCacheCall), max: max}
}

func (c *ttlCache) Get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[key]
	if !ok {
		return nil, false
	}
	if time.Now().After(it.expires) {
		delete(c.items, key)
		return nil, false
	}
	return it.value, true
}

func (c *ttlCache) Set(key string, value any, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.setLocked(key, value, ttl)
}

func (c *ttlCache) setLocked(key string, value any, ttl time.Duration) {
	_, replacing := c.items[key]
	if !replacing && c.max > 0 && len(c.items) >= c.max {
		now := time.Now()
		for k, it := range c.items {
			if now.After(it.expires) {
				delete(c.items, k)
			}
		}
		// 仍然超限时随机淘汰一项（map 遍历顺序随机）
		if len(c.items) >= c.max {
			for k := range c.items {
				delete(c.items, k)
				break
			}
		}
	}
	c.items[key] = cacheItem{value: value, expires: time.Now().Add(ttl)}
}

// Delete 也忘记正在加载的旧请求，防止刷新后旧地址重新覆盖缓存。
func (c *ttlCache) Delete(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteLocked(key)
}

// DeleteMatching deletes, as Delete does, every key for which match reports
// true. value is the cached value, or nil for a key that is only being loaded
// or only has proof leases or writes.
func (c *ttlCache) DeleteMatching(match func(key string, value any) bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	keys := map[string]bool{}
	for key, item := range c.items {
		keys[key] = match(key, item.value)
	}
	consider := func(key string) {
		if _, seen := keys[key]; !seen {
			keys[key] = match(key, nil)
		}
	}
	for key := range c.calls {
		consider(key)
	}
	for key := range c.playbackCalls {
		consider(key)
	}
	for key := range c.proofLeases {
		consider(key)
	}
	for key := range c.proofWrites {
		consider(key)
	}
	for key, matched := range keys {
		if matched {
			c.deleteLocked(key)
		}
	}
}

func (c *ttlCache) deleteLocked(key string) {
	// Explicit invalidation revokes responses already using this proof. Natural
	// TTL/capacity eviction deliberately leaves their short-lived leases alone.
	for lease := range c.proofLeases[key] {
		lease.revoked.Store(true)
	}
	delete(c.proofLeases, key)
	for ticket := range c.proofWrites[key] {
		ticket.revoked.Store(true)
	}
	delete(c.proofWrites, key)
	delete(c.items, key)
	delete(c.calls, key)
	if call := c.playbackCalls[key]; call != nil {
		delete(c.playbackCalls, key)
		if call.timer != nil {
			call.timer.Stop()
			call.timer = nil
		}
		call.cancel()
	}
}

func cached[T any](c *ttlCache, key string, ttl time.Duration, load func() (T, error)) (T, error) {
	return cachedContext(context.Background(), c, key, ttl, load)
}

func cachedContext[T any](ctx context.Context, c *ttlCache, key string, ttl time.Duration, load func() (T, error)) (T, error) {
	return cachedDynamicContext(ctx, c, key, func(T) time.Duration { return ttl }, load)
}

// 调用者可以独立取消等待；同 key 的预取和实际播放仍共用一次有时限的加载。
func cachedDynamicContext[T any](ctx context.Context, c *ttlCache, key string, ttl func(T) time.Duration, load func() (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	c.mu.Lock()
	if item, ok := c.items[key]; ok && time.Now().Before(item.expires) {
		if v, ok := item.value.(T); ok {
			c.mu.Unlock()
			return v, nil
		}
	}
	call, exists := c.calls[key]
	if !exists {
		call = &cacheCall{done: make(chan struct{})}
		c.calls[key] = call
	}
	c.mu.Unlock()
	if !exists {
		go func() {
			var v T
			var err error
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("加载失败: %v", p)
				}
				c.mu.Lock()
				call.value, call.err = v, err
				if c.calls[key] == call {
					delete(c.calls, key)
					if err == nil {
						c.setLocked(key, v, ttl(v))
					}
				}
				c.mu.Unlock()
				close(call.done)
			}()
			v, err = load()
		}()
	}
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-call.done:
		v, _ := call.value.(T)
		return v, call.err
	}
}

// cachedPlaybackContext 共用播放加载，同时跟踪真实等待者。最后一个等待者离开后
// 留出短暂交接期，让预取取消与点击播放之间仍能复用请求；超期则取消并忘记加载。
// 共享工作不继承单个调用者的 deadline，load 必须自行设置上游请求的时间预算。
func cachedPlaybackContext[T any](ctx context.Context, c *ttlCache, key string, ttl func(T) time.Duration, load func(context.Context) (T, error)) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	c.mu.Lock()
	if item, ok := c.items[key]; ok && time.Now().Before(item.expires) {
		if value, ok := item.value.(T); ok {
			c.mu.Unlock()
			return value, nil
		}
	}
	call, exists := c.playbackCalls[key]
	if !exists {
		work, cancel := context.WithCancel(context.Background())
		call = &playbackCacheCall{done: make(chan struct{}), ctx: work, cancel: cancel}
		c.playbackCalls[key] = call
	}
	if call.timer != nil {
		call.timer.Stop()
		call.timer = nil
	}
	call.waiters++
	c.mu.Unlock()

	defer c.releasePlaybackWaiter(key, call)
	if !exists {
		go func() {
			var value T
			var err error
			var duration time.Duration
			defer func() {
				if recovered := recover(); recovered != nil {
					err = fmt.Errorf("加载失败: %v", recovered)
				}
				c.mu.Lock()
				// 即使上游忽略取消并返回成功，废弃的旧加载也不能返回或缓存旧地址。
				if canceled := call.ctx.Err(); canceled != nil {
					value, err = zero, canceled
				}
				call.value, call.err, call.finished = value, err, true
				if call.timer != nil {
					call.timer.Stop()
					call.timer = nil
				}
				if c.playbackCalls[key] == call {
					delete(c.playbackCalls, key)
					if err == nil && duration > 0 {
						c.setLocked(key, value, duration)
					}
				}
				c.mu.Unlock()
				close(call.done)
				call.cancel()
			}()
			value, err = load(call.ctx)
			if err == nil && call.ctx.Err() == nil {
				duration = ttl(value)
			}
		}()
	}
	select {
	case <-ctx.Done():
		return zero, ctx.Err()
	case <-call.done:
		value, _ := call.value.(T)
		return value, call.err
	}
}

func (c *ttlCache) releasePlaybackWaiter(key string, call *playbackCacheCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	call.waiters--
	if call.waiters != 0 || call.finished || c.playbackCalls[key] != call {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(playbackWorkGrace, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if call.timer == timer && call.waiters == 0 && !call.finished && c.playbackCalls[key] == call {
			delete(c.playbackCalls, key)
			call.timer = nil
			call.cancel()
		}
	})
	call.timer = timer
}
