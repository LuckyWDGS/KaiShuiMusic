package music

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

type budgetTransportFunc func(*http.Request) (*http.Response, error)

func (f budgetTransportFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestSupplementalSearchAndURLHaveFiveSecondBudget(t *testing.T) {
	svc, address := testPlayback(t)
	type observation struct {
		action    string
		remaining time.Duration
		hasLimit  bool
	}
	observed := make(chan observation, 4)
	g := newGDStudioClient("https://example.invalid/api.php", &http.Client{
		Transport: budgetTransportFunc(func(request *http.Request) (*http.Response, error) {
			deadline, ok := request.Context().Deadline()
			action := request.URL.Query().Get("types")
			observed <- observation{action, time.Until(deadline), ok}
			body := `[{"id":"budget-full","name":"测试歌曲","artist":["原唱歌手"],"source":"netease"}]`
			if action == "url" {
				encoded, _ := json.Marshal(map[string]string{"url": address})
				body = string(encoded)
			}
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
		}),
	})
	svc.playback.supplemental = g
	result, err := svc.Resolve(sampleSong("soda", "independent-budget"))
	if err != nil || result == nil || result.Song.ID != "budget-full" || !svc.IsVerifiedFull(result.Song) {
		t.Fatalf("补充线路仍须搜索匹配并验证完整音频: %+v %v", result, err)
	}
	if len(observed) != 2 {
		t.Fatalf("补充搜索与取流各请求一次: got=%d", len(observed))
	}
	for range 2 {
		got := <-observed
		if !got.hasLimit || got.remaining < 4500*time.Millisecond || got.remaining > 5*time.Second {
			t.Errorf("GD %s 应获得独立5秒预算，不能被SDK搜索3秒外层提前截断: remaining=%v hasLimit=%t", got.action, got.remaining, got.hasLimit)
		}
	}
}

func TestGDStudioShorterCallerDeadlineStillWins(t *testing.T) {
	transportCalled := make(chan struct{}, 1)
	g := newGDStudioClient("https://example.invalid/api.php", &http.Client{
		Transport: budgetTransportFunc(func(request *http.Request) (*http.Response, error) {
			transportCalled <- struct{}{}
			<-request.Context().Done()
			return nil, request.Context().Err()
		}),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := g.search(ctx, "netease", "测试歌曲 原唱歌手")
	if !errors.Is(err, context.DeadlineExceeded) || len(transportCalled) != 1 {
		t.Fatalf("调用方较短deadline必须中断在途请求: %v calls=%d", err, len(transportCalled))
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("5秒预算不能延长调用方30毫秒的等待: %v", elapsed)
	}
}

func TestSupplementalBudgetDoesNotExtendResolverWaiterDeadline(t *testing.T) {
	svc, _ := testPlayback(t)
	searchStarted := make(chan struct{}, 1)
	svc.playback.supplemental = testSupplemental{
		find: func(ctx context.Context, _, _ string) ([]model.Song, error) {
			searchStarted <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := svc.ResolveContext(ctx, sampleSong("soda", "short-waiter"), nil)
	if !errors.Is(err, context.DeadlineExceeded) || len(searchStarted) != 1 {
		t.Fatalf("共享工作可以保留交接宽限，但调用方必须及时收到超时: %v searches=%d", err, len(searchStarted))
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("GD预算不能把调用方30毫秒的等待延长为5秒: %v", elapsed)
	}
}

func TestGDStudioGateWaitConsumesRequestBudget(t *testing.T) {
	requestDeadline := make(chan time.Time, 1)
	g := newGDStudioClient("https://example.invalid/api.php", &http.Client{
		Transport: budgetTransportFunc(func(request *http.Request) (*http.Response, error) {
			deadline, _ := request.Context().Deadline()
			requestDeadline <- deadline
			return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`[]`)), Request: request}, nil
		}),
	})
	// 先占满两个真实槽位；第三个调用只排队，不能因此多拿一份HTTP预算。
	releaseFirst, _ := g.gate.acquire(context.Background())
	releaseSecond, _ := g.gate.acquire(context.Background())
	defer releaseSecond()
	started := make(chan time.Time, 1)
	done := make(chan error, 1)
	go func() {
		started <- time.Now()
		_, err := g.search(context.Background(), "netease", "测试歌曲")
		done <- err
	}()
	start := <-started
	select {
	case err := <-done:
		releaseFirst()
		t.Fatalf("槽位满时请求应保持排队: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releasedAt := time.Now()
	releaseFirst()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	deadline := <-requestDeadline
	if total := deadline.Sub(start); total < 4900*time.Millisecond || total > 5050*time.Millisecond {
		t.Fatalf("排队与HTTP必须共用从调用开始的5秒预算: total=%v", total)
	}
	if remaining := deadline.Sub(releasedAt); remaining > 4950*time.Millisecond {
		t.Fatalf("排队100毫秒后不能重新获得5秒预算: remaining=%v", remaining)
	}
}
