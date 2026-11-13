package music

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

func TestGDStudioSearchMetadataAndNoCredentials(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		q := r.URL.Query()
		if r.Method != http.MethodGet || q.Get("types") != "search" || q.Get("source") != "netease" || q.Get("name") != "毒药 Zealot周星星" || q.Get("count") != "10" || q.Get("pages") != "1" {
			t.Errorf("搜索请求不符: %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("X-API-Key") != "" || q.Get("api_key") != "" {
			t.Error("公开接口不得发送客户端Cookie、Key或配置地址中的凭据")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":9007199254740993,"name":"毒药","artist":["周星星"],"album":"毒药","url_id":"2066654616","source":"netease"}]`))
	}))
	defer server.Close()
	jar, _ := cookiejar.New(nil)
	serverURL, _ := url.Parse(server.URL)
	jar.SetCookies(serverURL, []*http.Cookie{{Name: "session", Value: "test-cookie"}})
	originalClient := &http.Client{Jar: jar, Timeout: time.Minute}
	g := newGDStudioClient(server.URL+"?api_key=test-key", originalClient)
	songs, err := g.search(context.Background(), "netease", "  毒药 Zealot周星星  ")
	if err != nil || len(songs) != 1 {
		t.Fatalf("搜索失败: %+v %v", songs, err)
	}
	song := songs[0]
	if song.ID != "9007199254740993" || song.Name != "毒药" || song.Artist != "周星星" || song.Album != "毒药" || song.Source != "netease" || song.Duration != 0 || song.URL != "" || song.Extra["playback_provider"] != "gdstudio" || song.Extra["gdstudio_url_id"] != "2066654616" {
		t.Fatalf("真实元数据或整数ID丢失: %+v", song)
	}
	if calls.Load() != 1 || originalClient.Jar != jar || originalClient.Timeout != time.Minute || g.client.Timeout != gdStudioTimeout {
		t.Fatal("客户端配置或请求次数错误")
	}
}

func TestGDStudioPlayURLPreservesRawUnitsAndInput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("types") != "url" || q.Get("source") != "joox" || q.Get("id") != "sUOLMobyVlNHziIbfYirjA==" || q.Get("br") != "128" {
			t.Errorf("取流参数不符: %s", r.URL)
		}
		_, _ = w.Write([]byte(`{"url":"https://cdn.example.test/song.mp3?token=provider-signed","br":128000,"size":3449517}`))
	}))
	defer server.Close()
	g := newGDStudioClient(server.URL, server.Client())
	song := model.Song{ID: "track", Source: "joox", Name: "毒药", Artist: "周星星", Album: "毒药", Extra: map[string]string{"gdstudio_url_id": "sUOLMobyVlNHziIbfYirjA==", "retained": "value"}}
	got, address, err := g.playURL(context.Background(), song)
	if err != nil || address != "https://cdn.example.test/song.mp3?token=provider-signed" || got.URL != address {
		t.Fatalf("取流失败: %+v %s %v", got, address, err)
	}
	if got.Name != song.Name || got.Artist != song.Artist || got.Album != song.Album || got.Source != song.Source || got.Duration != 0 || got.Size != 0 || got.Bitrate != 0 || got.Extra["gdstudio_br"] != "128000" || got.Extra["gdstudio_size"] != "3449517" || got.Extra["playback_provider"] != "gdstudio" || got.Extra["retained"] != "value" {
		t.Fatalf("不能推断br/size的单位或改变歌曲身份: %+v", got)
	}
	if song.URL != "" || song.Extra["playback_provider"] != "" || song.Extra["gdstudio_br"] != "" {
		t.Fatal("客户端污染了调用者的元数据")
	}
}

func TestGDStudioRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name, action, body string
		status             int
	}{
		{"search object error", "search", `{"error":"rate limited"}`, 200},
		{"search null", "search", `null`, 200},
		{"search bad title type", "search", `[{"id":"1","name":2,"artist":["A"]}]`, 200},
		{"search fractional id", "search", `[{"id":1.25,"name":"Song","artist":["A"]}]`, 200},
		{"search bad artist type", "search", `[{"id":"1","name":"Song","artist":[1]}]`, 200},
		{"search missing artist", "search", `[{"id":"1","name":"Song","artist":[]}]`, 200},
		{"search wrong source", "search", `[{"id":"1","name":"Song","artist":["A"],"source":"joox"}]`, 200},
		{"search html", "search", `<html>upstream error</html>`, 200},
		{"search forbidden", "search", `[]`, 403},
		{"search too large", "search", strings.Repeat(" ", gdStudioMaxResponseBytes+1), 200},
		{"url empty", "url", `{"url":"","br":0,"size":0}`, 200},
		{"url missing", "url", `{"code":0}`, 200},
		{"url array", "url", `[]`, 200},
		{"url null", "url", `null`, 200},
		{"url invalid protocol", "url", `{"url":"javascript:alert(1)"}`, 200},
		{"url relative", "url", `{"url":"/audio.mp3"}`, 200},
		{"url credentials", "url", `{"url":"https://user:password@example.test/audio.mp3"}`, 200},
		{"url wrong type", "url", `{"url":123}`, 200},
		{"url error code", "url", `{"code":500,"url":"https://example.test/audio.mp3"}`, 200},
		{"url error field", "url", `{"error":"not found","url":"https://example.test/audio.mp3"}`, 200},
		{"url bad size type", "url", `{"url":"https://example.test/audio.mp3","size":{}}`, 200},
		{"url server error", "url", `{"url":"https://example.test/audio.mp3"}`, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			g := newGDStudioClient(server.URL, server.Client())
			var err error
			if tc.action == "search" {
				_, err = g.search(context.Background(), "netease", "Song")
			} else {
				_, _, err = g.playURL(context.Background(), model.Song{ID: "1", Source: "netease"})
			}
			if err == nil {
				t.Fatal("错误结构或无效音频地址必须拒绝")
			}
		})
	}
}

func TestGDStudioEmptySearchAndStringArtist(t *testing.T) {
	var calls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_, _ = w.Write([]byte(`[{"id":"opaque==","name":"Song","artist":"A / B","album":""}]`))
	}))
	defer server.Close()
	g := newGDStudioClient(server.URL, server.Client())
	if songs, err := g.search(context.Background(), "joox", "empty"); err != nil || len(songs) != 0 {
		t.Fatalf("空搜索结果应正常返回: %+v %v", songs, err)
	}
	if songs, err := g.search(context.Background(), "joox", "Song"); err != nil || len(songs) != 1 || songs[0].Artist != "A / B" || songs[0].Album != "" {
		t.Fatalf("字符串歌手及空专辑不能被伪造: %+v %v", songs, err)
	}
}

func TestGDStudioHTTPStatusPreservesRetryableFailures(t *testing.T) {
	for _, status := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) }))
			defer server.Close()
			g := newGDStudioClient(server.URL, server.Client())
			_, err := g.search(context.Background(), "netease", "Song")
			if err == nil || IsPlaybackTransient(err) != (status != http.StatusForbidden) {
				t.Fatalf("HTTP 状态的可重试语义丢失: status=%d err=%v", status, err)
			}
			cause := err
			for errors.Unwrap(cause) != nil {
				cause = errors.Unwrap(cause)
			}
			if !strings.Contains(cause.Error(), strconv.Itoa(status)) {
				t.Fatalf("错误链必须保留真实 HTTP 状态: %v", cause)
			}
		})
	}
}

func TestGDStudioSlidingWindowLimitWithoutQueueing(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	g := newGDStudioClient(server.URL, server.Client())
	now := time.Unix(1000, 0)
	g.gate.now = func() time.Time { return now }
	for range gdStudioRequestLimit {
		if _, err := g.search(context.Background(), "netease", "Song"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := g.search(context.Background(), "netease", "Song"); !errors.Is(err, errGDStudioRateLimit) || calls.Load() != gdStudioRequestLimit {
		t.Fatalf("超限应立即失败且不再发送HTTP: %v calls=%d", err, calls.Load())
	}
	now = now.Add(gdStudioWindow - time.Nanosecond)
	if _, err := g.search(context.Background(), "netease", "Song"); !errors.Is(err, errGDStudioRateLimit) {
		t.Fatalf("不足5分钟不能重置配额: %v", err)
	}
	now = now.Add(time.Nanosecond)
	if _, err := g.search(context.Background(), "netease", "Song"); err != nil || calls.Load() != gdStudioRequestLimit+1 {
		t.Fatalf("滑动窗口过期后应恢复: %v calls=%d", err, calls.Load())
	}
}

func TestGDStudioConcurrencyWaitsForSlotWithinDeadline(t *testing.T) {
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-release
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	g := newGDStudioClient(server.URL, server.Client())
	done := make(chan error, 2)
	for range 2 {
		go func() { _, err := g.search(context.Background(), "netease", "Song"); done <- err }()
	}
	for range 2 {
		<-started
	}
	third := make(chan error, 1)
	go func() { _, err := g.search(context.Background(), "netease", "Song"); third <- err }()
	select {
	case err := <-third:
		t.Fatalf("不能因本机两个预取而把新歌曲误判为不可用: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if err := <-third; err != nil {
		t.Fatalf("连接释放后排队请求应成功: %v", err)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestGDStudioCanceledQueueDoesNotConsumeQuota(t *testing.T) {
	gate := newGDStudioGate()
	first, _ := gate.acquire(context.Background())
	defer first()
	second, _ := gate.acquire(context.Background())
	defer second()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := gate.acquire(ctx); !errors.Is(err, context.DeadlineExceeded) || len(gate.requests) != 2 {
		t.Fatalf("取消排队不能占配额或返回歌曲不可用: err=%v requests=%d", err, len(gate.requests))
	}
}

func TestGDStudioCancellationReleasesSlot(t *testing.T) {
	started := make(chan struct{})
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-r.Context().Done()
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	g := newGDStudioClient(server.URL, server.Client())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.search(ctx, "netease", "Song"); !errors.Is(err, context.Canceled) || calls.Load() != 0 || len(g.gate.requests) != 0 {
		t.Fatalf("已取消的请求不能发送或占用额度: %v", err)
	}
	ctx, cancel = context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { _, err := g.search(ctx, "netease", "Song"); done <- err }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || len(g.gate.slots) != 0 {
		t.Fatalf("进行中取消必须释放槽位并保持取消语义: %v", err)
	}
	if _, err := g.search(context.Background(), "netease", "Song"); err != nil || calls.Load() != 2 {
		t.Fatalf("取消后客户端仍应可用: %v calls=%d", err, calls.Load())
	}
}

func TestGDStudioOnlyWhitelistedSourcesAndNoRedirect(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/redirect-target", http.StatusFound)
	}))
	defer server.Close()
	g := newGDStudioClient(server.URL, server.Client())
	for _, source := range []string{"qq", "bilibili", "soda", ""} {
		if _, err := g.search(context.Background(), source, "Song"); err == nil {
			t.Fatalf("不支持的平台被接受: %s", source)
		}
		if _, _, err := g.playURL(context.Background(), model.Song{ID: "1", Source: source}); err == nil {
			t.Fatalf("不支持的平台取流被接受: %s", source)
		}
	}
	if calls.Load() != 0 {
		t.Fatal("无效参数不应消耗HTTP额度")
	}
	if _, err := g.search(context.Background(), "netease", "Song"); err == nil || calls.Load() != 1 {
		t.Fatalf("不能自动跟随重定向并产生未计数请求: %v calls=%d", err, calls.Load())
	}
	first, second := newGDStudio(), newGDStudio()
	if first.gate != second.gate || cap(first.gate.slots) != 2 {
		t.Fatal("正式服务的多个客户端必须共享本机配额")
	}
}

func TestGDStudioRawScalarDoesNotRoundIDs(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{{`9007199254740993`, "9007199254740993"}, {`"128k"`, "128k"}, {`"3449517"`, "3449517"}, {`null`, ""}} {
		got, err := gdStudioScalar(json.RawMessage(tc.raw))
		if err != nil || got != tc.want {
			t.Fatalf("原始值被更改: %s => %s %v", tc.raw, got, err)
		}
	}
}
