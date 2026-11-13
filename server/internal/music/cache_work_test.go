package music

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Done 的调用表明请求已经加入等待；实际取消仍使用标准库 context。
type observedPlaybackWait struct {
	context.Context
	entered chan struct{}
	once    sync.Once
}

func (ctx *observedPlaybackWait) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.entered) })
	return ctx.Context.Done()
}

func observePlaybackWait(ctx context.Context) *observedPlaybackWait {
	return &observedPlaybackWait{Context: ctx, entered: make(chan struct{})}
}

type playbackWorkResult struct {
	value string
	err   error
}

func awaitPlaybackSignal(t *testing.T, signal <-chan struct{}) {
	t.Helper()
	select {
	case <-signal:
	case <-time.After(2 * time.Second):
		t.Fatal("等待播放工作同步事件超时")
	}
}

func awaitPlaybackWork(t *testing.T, done <-chan playbackWorkResult) playbackWorkResult {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("等待播放加载结果超时")
		return playbackWorkResult{}
	}
}

func TestPlaybackCacheOneWaiterCanCancelWithoutCancelingAnother(t *testing.T) {
	cache := newTTLCache(8)
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var calls atomic.Int32
	var work context.Context
	load := func(ctx context.Context) (string, error) {
		calls.Add(1)
		work = ctx
		close(started)
		select {
		case <-release:
			return "shared", nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	ttl := func(string) time.Duration { return time.Minute }
	first, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	firstWait := observePlaybackWait(first)
	firstDone := make(chan playbackWorkResult, 1)
	go func() {
		value, err := cachedPlaybackContext(firstWait, cache, "shared", ttl, load)
		firstDone <- playbackWorkResult{value, err}
	}()
	awaitPlaybackSignal(t, started)
	awaitPlaybackSignal(t, firstWait.entered)
	secondWait := observePlaybackWait(context.Background())
	secondDone := make(chan playbackWorkResult, 1)
	go func() {
		value, err := cachedPlaybackContext(secondWait, cache, "shared", ttl, load)
		secondDone <- playbackWorkResult{value, err}
	}()
	awaitPlaybackSignal(t, secondWait.entered)
	cancel()
	if result := awaitPlaybackWork(t, firstDone); !errors.Is(result.err, context.Canceled) {
		t.Fatalf("取消者应立即结束等待: %+v", result)
	}
	select {
	case <-work.Done():
		t.Fatal("其它等待者仍在时不能取消共享加载")
	case <-time.After(2 * playbackWorkGrace):
	}
	unblock()
	if result := awaitPlaybackWork(t, secondDone); result.err != nil || result.value != "shared" {
		t.Fatalf("剩余等待者未取得共享结果: %+v", result)
	}
	value, err := cachedPlaybackContext(context.Background(), cache, "shared", ttl, load)
	if err != nil || value != "shared" || calls.Load() != 1 {
		t.Fatalf("成功结果应被缓存且只加载一次: value=%s err=%v calls=%d", value, err, calls.Load())
	}
}

func TestPlaybackCacheLastWaiterCancelsWorkWithoutCachingFailure(t *testing.T) {
	cache := newTTLCache(8)
	started, exited := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan playbackWorkResult, 1)
	ttl := func(string) time.Duration { return time.Minute }
	go func() {
		value, err := cachedPlaybackContext(ctx, cache, "abandoned", ttl, func(work context.Context) (string, error) {
			calls.Add(1)
			close(started)
			<-work.Done()
			close(exited)
			return "", work.Err()
		})
		done <- playbackWorkResult{value, err}
	}()
	awaitPlaybackSignal(t, started)
	cancel()
	if result := awaitPlaybackWork(t, done); !errors.Is(result.err, context.Canceled) {
		t.Fatalf("调用者取消未返回: %+v", result)
	}
	awaitPlaybackSignal(t, exited)
	if _, ok := cache.Get("abandoned"); ok {
		t.Fatal("取消的工作不能生成负缓存")
	}
	value, err := cachedPlaybackContext(context.Background(), cache, "abandoned", ttl, func(context.Context) (string, error) {
		calls.Add(1)
		return "fresh", nil
	})
	if err != nil || value != "fresh" || calls.Load() != 2 {
		t.Fatalf("取消后应立即允许重新加载: value=%s err=%v calls=%d", value, err, calls.Load())
	}
}

func TestPlaybackCacheGraceHandoffAndDeleteCannotRestoreStaleResult(t *testing.T) {
	cache := newTTLCache(8)
	started, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)
	var calls atomic.Int32
	var work context.Context
	load := func(ctx context.Context) (string, error) {
		calls.Add(1)
		work = ctx
		close(started)
		<-release // 模拟忽略 context 的旧上游，完成后也不能恢复失效地址。
		return "stale", nil
	}
	ttl := func(string) time.Duration { return time.Minute }
	first, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	firstDone := make(chan playbackWorkResult, 1)
	go func() {
		value, err := cachedPlaybackContext(first, cache, "url", ttl, load)
		firstDone <- playbackWorkResult{value, err}
	}()
	awaitPlaybackSignal(t, started)
	cancel()
	if result := awaitPlaybackWork(t, firstDone); !errors.Is(result.err, context.Canceled) {
		t.Fatalf("预取取消未返回: %+v", result)
	}
	secondWait := observePlaybackWait(context.Background())
	secondDone := make(chan playbackWorkResult, 1)
	go func() {
		value, err := cachedPlaybackContext(secondWait, cache, "url", ttl, load)
		secondDone <- playbackWorkResult{value, err}
	}()
	awaitPlaybackSignal(t, secondWait.entered)
	select {
	case <-work.Done():
		t.Fatal("宽限期内归来的播放请求应继续复用预取")
	case <-time.After(2 * playbackWorkGrace):
	}
	if calls.Load() != 1 {
		t.Fatal("预取与点击之间不应重复加载")
	}
	cache.Delete("url")
	if !errors.Is(work.Err(), context.Canceled) {
		t.Fatal("Delete 必须同步取消旧加载")
	}
	value, err := cachedPlaybackContext(context.Background(), cache, "url", ttl, func(context.Context) (string, error) {
		calls.Add(1)
		return "fresh", nil
	})
	if err != nil || value != "fresh" {
		t.Fatalf("Delete 后的新请求应独立取得新结果: %s %v", value, err)
	}
	unblock()
	if result := awaitPlaybackWork(t, secondDone); !errors.Is(result.err, context.Canceled) || result.value != "" {
		t.Fatalf("旧上游忽略取消也不能将旧地址交回: %+v", result)
	}
	if value, ok := cache.Get("url"); !ok || value != "fresh" || calls.Load() != 2 {
		t.Fatalf("旧结果覆盖新缓存: value=%v present=%v calls=%d", value, ok, calls.Load())
	}
}

func TestPlaybackCacheDoesNotSaveErrorsOrNonpositiveTTL(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		ttl  time.Duration
	}{
		{"canceled", context.Canceled, time.Minute},
		{"deadline", context.DeadlineExceeded, time.Minute},
		{"zero TTL", nil, 0},
		{"negative TTL", nil, -time.Second},
	} {
		t.Run(test.name, func(t *testing.T) {
			cache := newTTLCache(8)
			var calls int
			for range 2 {
				_, err := cachedPlaybackContext(context.Background(), cache, "key", func(string) time.Duration { return test.ttl }, func(context.Context) (string, error) {
					calls++
					return "value", test.err
				})
				if !errors.Is(err, test.err) {
					t.Fatalf("加载错误发生变化: %v", err)
				}
			}
			if _, ok := cache.Get("key"); ok || calls != 2 {
				t.Fatalf("取消、超时或非正 TTL 不应缓存: present=%v calls=%d", ok, calls)
			}
		})
	}
}
