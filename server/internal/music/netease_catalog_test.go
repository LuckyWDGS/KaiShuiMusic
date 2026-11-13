package music

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type catalogTransportFunc func(*http.Request) (*http.Response, error)

func (f catalogTransportFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func catalogResponse(request *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: request}
}

// Public cloudsearch fields observed for 毒药 on 2026-11-06; fl=0 must not
// remove this directory record before independent playback verification.
const catalogPoisonRecord = `{"id":2066654616,"name":"毒药","ar":[{"id":12157330,"name":"周星星"}],"al":{"id":123,"name":"毒药","picUrl":"https://cover.example.test/poison.jpg"},"dt":215535,"fee":1,"privilege":{"fl":0,"pl":0}}`

func TestNeteaseCatalogAnonymousPOSTAndMetadata(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		calls.Add(1)
		if err := request.ParseForm(); err != nil {
			t.Error(err)
		}
		if request.Method != http.MethodPost || request.URL.RawQuery != "" || len(request.PostForm) != 4 || request.PostForm.Get("s") != "毒药 Zealot周星星" || request.PostForm.Get("type") != "1" || request.PostForm.Get("offset") != "0" || request.PostForm.Get("limit") != "20" {
			t.Errorf("匿名目录请求不符: %s %s form=%v", request.Method, request.URL, request.PostForm)
		}
		for _, header := range []string{"Cookie", "Authorization", "Proxy-Authorization", "X-API-Key", "X-Real-IP", "X-Forwarded-For", "Forwarded", "Client-IP"} {
			if request.Header.Get(header) != "" {
				t.Errorf("匿名目录不得发送 %s", header)
			}
		}
		if request.Header.Get("Referer") != "https://music.163.com/" || request.Header.Get("Accept") != "application/json" || request.Header.Get("User-Agent") != "Mozilla/5.0 KaiShuiMusic" || request.Header.Get("Content-Type") != "application/x-www-form-urlencoded; charset=utf-8" {
			t.Errorf("普通公开请求头不符: %v", request.Header)
		}
		_, _ = io.WriteString(w, `{"code":200,"result":{"songs":[`+catalogPoisonRecord+`,{"id":9007199254740993,"name":"合作歌曲","ar":[{"name":"甲"},{"name":"乙"}],"al":{"id":"9007199254740995","name":"合作专辑"},"dt":301123,"fee":4,"privilege":{"fl":0}}]}}`)
	}))
	defer server.Close()
	jar, _ := cookiejar.New(nil)
	endpoint, _ := url.Parse(server.URL)
	jar.SetCookies(endpoint, []*http.Cookie{{Name: "session", Value: "private-cookie"}})
	redirectErr := errors.New("original redirect policy")
	original := &http.Client{Jar: jar, Timeout: time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return redirectErr }}
	catalog := newNeteaseCatalogClient(server.URL+"?api_key=private-key#private-fragment", original)
	songs, err := catalog.search(context.Background(), "  毒药 Zealot周星星  ")
	if err != nil || len(songs) != 2 {
		t.Fatalf("目录搜索失败: %+v %v", songs, err)
	}
	poison := songs[0]
	if poison.Source != "netease" || poison.ID != "2066654616" || poison.Name != "毒药" || poison.Artist != "周星星" || poison.Album != "毒药" || poison.AlbumID != "123" || poison.Cover != "https://cover.example.test/poison.jpg" || poison.Duration != 215 || !poison.IsVIP || poison.Link != "https://music.163.com/#/song?id=2066654616" {
		t.Fatalf("VIP 目录原始身份或真实时长丢失: %+v", poison)
	}
	cooperation := songs[1]
	if cooperation.ID != "9007199254740993" || cooperation.Artist != "甲 / 乙" || cooperation.AlbumID != "9007199254740995" || cooperation.Duration != 301 || !cooperation.IsVIP {
		t.Fatalf("大整数 ID 或合作歌手丢失: %+v", cooperation)
	}
	for _, song := range songs {
		if song.URL != "" || song.Ext != "" || song.Bitrate != 0 || song.Size != 0 || len(song.Extra) != 2 || song.Extra["playback_provider"] != "gdstudio" || song.Extra["gdstudio_url_id"] != song.ID {
			t.Fatalf("目录只提供取流 ID，不得伪造音频地址或完整性证据: %+v", song)
		}
	}
	if calls.Load() != 1 || original.Jar != jar || original.Timeout != time.Minute || !errors.Is(original.CheckRedirect(nil, nil), redirectErr) || catalog.client.Jar != nil || catalog.client.Timeout != neteaseCatalogTimeout {
		t.Fatal("构造目录客户端不应修改传入客户端，且应移除凭据与限制预算")
	}
	shorter := newNeteaseCatalogClient(server.URL, &http.Client{Timeout: 25 * time.Millisecond})
	if shorter.client.Timeout != 25*time.Millisecond || shorter.client.Transport != PlaybackTransport || newNeteaseCatalog().client.Transport != PlaybackTransport {
		t.Fatal("应保留较短 timeout 并共用播放连接池")
	}
}

func TestNeteaseCatalogDoesNotFollowRedirects(t *testing.T) {
	var destinationCalls atomic.Int32
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		destinationCalls.Add(1)
		_, _ = io.WriteString(w, `{"code":200,"result":{"songs":[]}}`)
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		http.Redirect(w, request, destination.URL, http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	catalog := newNeteaseCatalogClient(source.URL, source.Client())
	_, err := catalog.search(context.Background(), "毒药")
	if err == nil || !IsPlaybackTransient(err) || destinationCalls.Load() != 0 {
		t.Fatalf("重定向必须保持可重试失败且不向目标发送请求: %v calls=%d", err, destinationCalls.Load())
	}
}

func TestNeteaseCatalogFailuresRemainRetryable(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"business failure", `{"code":-462,"result":{"songs":[]}}`, 200},
		{"missing code", `{"result":{"songs":[]}}`, 200},
		{"bad code", `{"code":"200","result":{"songs":[]}}`, 200},
		{"missing result", `{"code":200}`, 200},
		{"null result", `{"code":200,"result":null}`, 200},
		{"missing songs", `{"code":200,"result":{}}`, 200},
		{"null songs", `{"code":200,"result":{"songs":null}}`, 200},
		{"object songs", `{"code":200,"result":{"songs":{}}}`, 200},
		{"bad JSON", `<html>upstream error</html>`, 200},
		{"trailing JSON", `{"code":200,"result":{"songs":[]}} {}`, 200},
		{"empty body", ``, 200},
		{"oversize", strings.Repeat(" ", neteaseCatalogMaxResponseBytes+1), 200},
		{"HTTP forbidden", `{"code":200,"result":{"songs":[]}}`, 403},
		{"bad record", `{"code":200,"result":{"songs":[{}]}}`, 200},
		{"fractional id", `{"code":200,"result":{"songs":[{"id":1.5,"name":"歌","ar":[{"name":"人"}],"dt":200000}]}}`, 200},
		{"missing collaborator", `{"code":200,"result":{"songs":[{"id":1,"name":"歌","ar":[{"name":"人"},{}],"dt":200000}]}}`, 200},
		{"missing duration", `{"code":200,"result":{"songs":[{"id":1,"name":"歌","ar":[{"name":"人"}]}]}}`, 200},
		{"bad duration", `{"code":200,"result":{"songs":[{"id":1,"name":"歌","ar":[{"name":"人"}],"dt":200.5}]}}`, 200},
		{"negative duration", `{"code":200,"result":{"songs":[{"id":1,"name":"歌","ar":[{"name":"人"}],"dt":-1}]}}`, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := newNeteaseCatalogClient("https://catalog.example.test/search", &http.Client{Transport: catalogTransportFunc(func(request *http.Request) (*http.Response, error) {
				response := catalogResponse(request, tc.body)
				response.StatusCode = tc.status
				return response, nil
			})})
			songs, err := catalog.search(context.Background(), "毒药")
			if err == nil || !IsPlaybackTransient(err) || songs != nil {
				t.Fatalf("不完整响应不得变成成功空目录: %+v %v", songs, err)
			}
		})
	}
	for _, tc := range []struct {
		name string
		body string
		want int
	}{
		{"empty success", `{"code":200,"result":{"songs":[]}}`, 0},
		{"skip malformed records", `{"code":200,"result":{"songs":[{},` + catalogPoisonRecord + `,null]}}`, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := newNeteaseCatalogClient("https://catalog.example.test/search", &http.Client{Transport: catalogTransportFunc(func(request *http.Request) (*http.Response, error) {
				return catalogResponse(request, tc.body), nil
			})})
			songs, err := catalog.search(context.Background(), "毒药")
			if err != nil || songs == nil || len(songs) != tc.want {
				t.Fatalf("合法目录应保留明确空结果与有效记录: %+v %v", songs, err)
			}
		})
	}
}

type catalogFailingBody struct{ closed bool }

func (*catalogFailingBody) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }
func (body *catalogFailingBody) Close() error        { body.closed = true; return nil }

func TestNeteaseCatalogNetworkAndReadFailures(t *testing.T) {
	networkFailure := errors.New("network disconnected")
	body := &catalogFailingBody{}
	for _, tc := range []struct {
		name      string
		transport catalogTransportFunc
		cause     error
	}{
		{"network", func(*http.Request) (*http.Response, error) { return nil, networkFailure }, networkFailure},
		{"read", func(request *http.Request) (*http.Response, error) {
			response := catalogResponse(request, "")
			response.Body = body
			return response, nil
		}, io.ErrUnexpectedEOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := newNeteaseCatalogClient("https://catalog.example.test/search", &http.Client{Transport: tc.transport})
			_, err := catalog.search(context.Background(), "毒药")
			if !errors.Is(err, tc.cause) || !IsPlaybackTransient(err) || len(catalog.slots) != 0 {
				t.Fatalf("应保留失败原因、可重试分类并释放槽位: %v", err)
			}
		})
	}
	if !body.closed {
		t.Fatal("读取失败仍应关闭响应体")
	}
}

func TestNeteaseCatalogPreservesIntegerIDsAndLimitsResults(t *testing.T) {
	for _, tc := range []struct {
		raw, want string
	}{
		{`2066654616`, "2066654616"},
		{`9007199254740993`, "9007199254740993"},
		{`9223372036854775808`, "9223372036854775808"},
		{`"9007199254740993"`, "9007199254740993"},
		{`0`, ""}, {`"000"`, ""}, {`-1`, ""}, {`1.5`, ""}, {`1e3`, ""},
		{`null`, ""}, {`true`, ""}, {`"12 3"`, ""}, {`"12\n3"`, ""},
		{`"https://music.163.com/song?id=1"`, ""}, {`"` + strings.Repeat("1", 33) + `"`, ""},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			got, ok := neteaseCatalogID(json.RawMessage(tc.raw))
			if got != tc.want || ok != (tc.want != "") {
				t.Fatalf("ID 不得经 float 截断或接受非整数: got=%q ok=%t want=%q", got, ok, tc.want)
			}
		})
	}
	records := make([]string, 25)
	for index := range records {
		records[index] = `{"id":"` + strconv.Itoa(index+1) + `","name":"歌曲","ar":[{"name":"原唱"}],"dt":200123,"fee":8,"privilege":{"fl":0}}`
	}
	songs, err := parseNeteaseCatalog([]byte(`{"code":200,"result":{"songs":[` + strings.Join(records, ",") + `]}}`))
	if err != nil || len(songs) != 20 || songs[0].ID != "1" || songs[19].ID != "20" || songs[0].IsVIP {
		t.Fatalf("结果最多保留 20 条且不能按 fl/fee 过滤目录: %+v %v", songs, err)
	}
}

func TestNeteaseCatalogInvalidInputsDoNotSendRequests(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: catalogTransportFunc(func(request *http.Request) (*http.Response, error) {
		calls.Add(1)
		return catalogResponse(request, `{"code":200,"result":{"songs":[]}}`), nil
	})}
	for _, endpoint := range []string{"javascript:alert(1)", "/relative", "https://user:password@catalog.example.test/search", "https://", "%"} {
		_, err := newNeteaseCatalogClient(endpoint, client).search(context.Background(), "毒药")
		if err == nil || !IsPlaybackTransient(err) {
			t.Errorf("非法接口地址应拒绝且保留可重试配置失败: %s %v", endpoint, err)
		}
	}
	catalog := newNeteaseCatalogClient("https://catalog.example.test/search", client)
	for _, query := range []string{" ", strings.Repeat("a", 1025)} {
		if _, err := catalog.search(context.Background(), query); err == nil {
			t.Error("无效 query 应拒绝")
		}
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := catalog.search(canceled, "毒药"); !errors.Is(err, context.Canceled) {
		t.Fatalf("已取消的调用不得发送请求: %v", err)
	}
	if calls.Load() != 0 {
		t.Fatalf("无效输入不应发出 HTTP: %d", calls.Load())
	}
}

func TestNeteaseCatalogDefaultInstancesShareTwoSlots(t *testing.T) {
	var calls, active, peak atomic.Int32
	started := make(chan struct{}, 3)
	release := make(chan struct{})
	transport := catalogTransportFunc(func(request *http.Request) (*http.Response, error) {
		calls.Add(1)
		count := active.Add(1)
		defer active.Add(-1)
		for previous := peak.Load(); count > previous && !peak.CompareAndSwap(previous, count); previous = peak.Load() {
		}
		started <- struct{}{}
		select {
		case <-request.Context().Done():
			return nil, request.Context().Err()
		case <-release:
			return catalogResponse(request, `{"code":200,"result":{"songs":[]}}`), nil
		}
	})
	first := newNeteaseCatalogClient(neteaseCatalogBaseURL, &http.Client{Transport: transport})
	second := newNeteaseCatalogClient("https://MUSIC.163.COM/api/cloudsearch/pc", &http.Client{Transport: transport})
	third := newNeteaseCatalogClient(neteaseCatalogBaseURL, &http.Client{Transport: transport})
	if first.slots != second.slots || second.slots != third.slots || third.slots != newNeteaseCatalog().slots {
		t.Fatal("官方默认端点的独立实例必须共用两槽")
	}
	done := make(chan error, 2)
	for _, catalog := range []*neteaseCatalog{first, second} {
		go func() { _, err := catalog.search(context.Background(), "毒药"); done <- err }()
	}
	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("前两个请求没有入槽")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := third.search(ctx, "第三个请求")
	if !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 2 || active.Load() != 2 {
		close(release)
		t.Fatalf("第三个调用必须在槽外取消: %v calls=%d active=%d", err, calls.Load(), active.Load())
	}
	close(release)
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := third.search(context.Background(), "释放后继续"); err != nil || calls.Load() != 3 || peak.Load() != 2 || len(first.slots) != 0 {
		t.Fatalf("两槽应及时释放并允许后续请求: %v calls=%d peak=%d queued=%d", err, calls.Load(), peak.Load(), len(first.slots))
	}
}

func TestNeteaseCatalogGateWaitConsumesThreeSecondBudget(t *testing.T) {
	deadlineObserved := make(chan time.Time, 1)
	catalog := newNeteaseCatalogClient("https://catalog.example.test/search", &http.Client{Transport: catalogTransportFunc(func(request *http.Request) (*http.Response, error) {
		deadline, _ := request.Context().Deadline()
		deadlineObserved <- deadline
		return catalogResponse(request, `{"code":200,"result":{"songs":[]}}`), nil
	})})
	catalog.slots <- struct{}{}
	catalog.slots <- struct{}{}
	defer func() { <-catalog.slots }()
	started := make(chan time.Time, 1)
	done := make(chan error, 1)
	go func() {
		started <- time.Now()
		_, err := catalog.search(context.Background(), "毒药")
		done <- err
	}()
	start := <-started
	select {
	case err := <-done:
		<-catalog.slots
		t.Fatalf("槽满时应排队: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	releasedAt := time.Now()
	<-catalog.slots
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	deadline := <-deadlineObserved
	if total := deadline.Sub(start); total < 2900*time.Millisecond || total > 3100*time.Millisecond {
		t.Fatalf("排队和 HTTP 必须共用调用起始的 3 秒预算: %v", total)
	}
	if remaining := deadline.Sub(releasedAt); remaining > 2950*time.Millisecond {
		t.Fatalf("排队 100ms 后不得重新获得 3 秒预算: %v", remaining)
	}
}

func TestNeteaseCatalogCancellationReleasesActiveSlot(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{}, 1)
	catalog := newNeteaseCatalogClient("https://catalog.example.test/search", &http.Client{Transport: catalogTransportFunc(func(request *http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			started <- struct{}{}
			<-request.Context().Done()
			return nil, request.Context().Err()
		}
		return catalogResponse(request, `{"code":200,"result":{"songs":[]}}`), nil
	})})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := catalog.search(ctx, "毒药"); done <- err }()
	<-started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) || !IsPlaybackTransient(err) || len(catalog.slots) != 0 {
		t.Fatalf("取消必须保留 context 错误并释放在途槽: %v slots=%d", err, len(catalog.slots))
	}
	if _, err := catalog.search(context.Background(), "后续调用"); err != nil || calls.Load() != 2 {
		t.Fatalf("取消不得损坏后续请求: %v calls=%d", err, calls.Load())
	}
}
