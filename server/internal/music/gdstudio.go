package music

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

const (
	gdStudioBaseURL          = "https://music-api.gdstudio.xyz/api.php"
	gdStudioTimeout          = 5 * time.Second
	gdStudioWindow           = 5 * time.Minute
	gdStudioRequestLimit     = 45 // 官方上限 50 次/5 分钟，保留余量。
	gdStudioMaxResponseBytes = 1 << 20
)

var (
	errGDStudioRateLimit = errors.New("GD音乐台请求频率已达本机上限")
	gdStudioDefaultGate  = newGDStudioGate()
)

// GD音乐台公开 API，文档及出处：https://music-api.gdstudio.xyz/api.php 。
// 此客户端只负责取得元数据和地址，完整音源仍须由上层核对身份与实际音频时长。
type gdStudio struct {
	baseURL string
	client  *http.Client
	gate    *gdStudioGate
}

type gdStudioGate struct {
	mu       sync.Mutex
	requests []time.Time
	slots    chan struct{}
	now      func() time.Time
}

func newGDStudioGate() *gdStudioGate {
	return &gdStudioGate{slots: make(chan struct{}, 2), now: time.Now}
}

func newGDStudio() *gdStudio {
	g := newGDStudioClient(gdStudioBaseURL, nil)
	// 同进程创建多个 Service 时仍共享正式服务的频率与并发额度。
	g.gate = gdStudioDefaultGate
	return g
}

// 自定义地址/客户端用于 httptest 或显式配置；不沿用客户端的 Cookie Jar。
func newGDStudioClient(baseURL string, client *http.Client) *gdStudio {
	configured := http.Client{}
	if client != nil {
		configured = *client
	}
	configured.Jar = nil
	if configured.Transport == nil {
		configured.Transport = PlaybackTransport
	}
	if configured.Timeout <= 0 || configured.Timeout > gdStudioTimeout {
		configured.Timeout = gdStudioTimeout
	}
	// 重定向也会消耗上游请求额度；接口请求不自动跳转或转发身份信息。
	configured.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	gate := newGDStudioGate()
	if u, err := url.Parse(baseURL); err == nil && strings.EqualFold(u.Hostname(), "music-api.gdstudio.xyz") {
		gate = gdStudioDefaultGate
	}
	return &gdStudio{baseURL: baseURL, client: &configured, gate: gate}
}

func gdStudioSource(source string) bool { return source == "netease" || source == "joox" }

func (g *gdStudioGate) acquire(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case g.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	release := func() { <-g.slots }
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	g.mu.Lock()
	now := g.now()
	cutoff := now.Add(-gdStudioWindow)
	first := 0
	for first < len(g.requests) && !g.requests[first].After(cutoff) {
		first++
	}
	g.requests = g.requests[first:]
	if len(g.requests) >= gdStudioRequestLimit {
		g.mu.Unlock()
		release()
		return nil, errGDStudioRateLimit
	}
	g.requests = append(g.requests, now)
	g.mu.Unlock()
	return release, nil
}

func gdStudioHTTPURL(address string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(address))
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return nil, errors.New("GD音乐台返回的地址无效")
	}
	return u, nil
}

func (g *gdStudio) request(ctx context.Context, params url.Values) ([]byte, error) {
	u, err := gdStudioHTTPURL(g.baseURL)
	if err != nil {
		return nil, err
	}
	// 只发送本客户端声明的参数，防止配置地址夹带 Cookie/Key 等身份信息。
	u.RawQuery, u.Fragment = params.Encode(), ""
	work, cancel := context.WithTimeout(ctx, gdStudioTimeout)
	defer cancel()
	release, err := g.gate.acquire(work)
	if err != nil {
		return nil, err
	}
	defer release()
	req, err := http.NewRequestWithContext(work, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "KaiShuiMusic (GDStudio API client)")
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GD音乐台请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		err := fmt.Errorf("GD音乐台接口返回 HTTP %d", resp.StatusCode)
		if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
			err = playbackFailure(err)
		}
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, gdStudioMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("读取GD音乐台响应失败: %w", err)
	}
	if len(data) == 0 || len(data) > gdStudioMaxResponseBytes {
		return nil, errors.New("GD音乐台响应为空或超过大小限制")
	}
	return bytes.TrimSpace(data), nil
}

func gdStudioScalar(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", nil
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		return strings.TrimSpace(text), nil
	}
	var number json.Number
	if json.Unmarshal(raw, &number) == nil {
		return number.String(), nil
	}
	return "", errors.New("GD音乐台字段类型错误")
}

func gdStudioID(raw json.RawMessage) (string, error) {
	id, err := gdStudioScalar(raw)
	if err != nil || id == "" || len(id) > 512 || strings.ContainsAny(id, "\r\n\x00") {
		return "", errors.New("GD音乐台歌曲ID无效")
	}
	if len(raw) > 0 && raw[0] != '"' && strings.IndexFunc(id, func(c rune) bool { return c < '0' || c > '9' }) >= 0 {
		return "", errors.New("GD音乐台数字ID必须为整数")
	}
	return id, nil
}

func gdStudioArtist(raw json.RawMessage) (string, error) {
	var single string
	if json.Unmarshal(raw, &single) == nil && strings.TrimSpace(single) != "" {
		return strings.TrimSpace(single), nil
	}
	var names []string
	if json.Unmarshal(raw, &names) != nil {
		return "", errors.New("GD音乐台歌手字段无效")
	}
	clean := make([]string, 0, len(names))
	for _, name := range names {
		if name = strings.TrimSpace(name); name != "" {
			clean = append(clean, name)
		}
	}
	if len(clean) == 0 {
		return "", errors.New("GD音乐台缺少歌手信息")
	}
	return strings.Join(clean, " / "), nil
}

func (g *gdStudio) search(ctx context.Context, source, query string) ([]model.Song, error) {
	query = strings.TrimSpace(query)
	if !gdStudioSource(source) || query == "" || len(query) > 1024 {
		return nil, errors.New("GD音乐台搜索参数无效")
	}
	data, err := g.request(ctx, url.Values{"types": {"search"}, "source": {source}, "name": {query}, "count": {"10"}, "pages": {"1"}})
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || data[0] != '[' {
		return nil, errors.New("GD音乐台搜索响应格式错误")
	}
	var tracks []struct {
		ID     json.RawMessage `json:"id"`
		URLID  json.RawMessage `json:"url_id"`
		Name   string          `json:"name"`
		Artist json.RawMessage `json:"artist"`
		Album  string          `json:"album"`
		Source string          `json:"source"`
	}
	if json.Unmarshal(data, &tracks) != nil {
		return nil, errors.New("GD音乐台搜索响应格式错误")
	}
	songs := make([]model.Song, 0, min(len(tracks), 10))
	for _, track := range tracks[:min(len(tracks), 10)] {
		id, idErr := gdStudioID(track.ID)
		artist, artistErr := gdStudioArtist(track.Artist)
		if idErr != nil || artistErr != nil || strings.TrimSpace(track.Name) == "" || track.Source != "" && track.Source != source {
			continue
		}
		song := model.Song{ID: id, Source: source, Name: strings.TrimSpace(track.Name), Artist: artist, Album: track.Album,
			Extra: map[string]string{"playback_provider": "gdstudio"}}
		if urlID, err := gdStudioID(track.URLID); err == nil {
			song.Extra["gdstudio_url_id"] = urlID
		}
		// 此接口没有时长，不能用原曲的时长伪造搜索元数据。
		songs = append(songs, song)
	}
	if len(tracks) > 0 && len(songs) == 0 {
		return nil, errors.New("GD音乐台未返回有效歌曲信息")
	}
	return songs, nil
}

func (g *gdStudio) playURL(ctx context.Context, song model.Song) (model.Song, string, error) {
	if !gdStudioSource(song.Source) || song.ID == "" {
		return song, "", errors.New("GD音乐台取流参数无效")
	}
	id := song.ID
	if song.Extra["gdstudio_url_id"] != "" {
		id = song.Extra["gdstudio_url_id"]
	}
	if len(id) > 512 || strings.ContainsAny(id, "\r\n\x00") {
		return song, "", errors.New("GD音乐台歌曲ID无效")
	}
	data, err := g.request(ctx, url.Values{"types": {"url"}, "source": {song.Source}, "id": {id}, "br": {"128"}})
	if err != nil {
		return song, "", err
	}
	var result struct {
		URL   string          `json:"url"`
		Br    json.RawMessage `json:"br"`
		Size  json.RawMessage `json:"size"`
		Code  json.RawMessage `json:"code"`
		Error json.RawMessage `json:"error"`
	}
	if len(data) == 0 || data[0] != '{' || json.Unmarshal(data, &result) != nil {
		return song, "", errors.New("GD音乐台取流响应格式错误")
	}
	if code, err := gdStudioScalar(result.Code); err != nil || code != "" && code != "0" && code != strconv.Itoa(http.StatusOK) {
		return song, "", errors.New("GD音乐台取流返回错误状态")
	}
	if len(result.Error) > 0 && !bytes.Equal(result.Error, []byte("null")) && !bytes.Equal(result.Error, []byte(`""`)) {
		return song, "", errors.New("GD音乐台取流返回错误信息")
	}
	address, err := gdStudioHTTPURL(result.URL)
	if err != nil {
		return song, "", err
	}
	bitrate, brErr := gdStudioScalar(result.Br)
	size, sizeErr := gdStudioScalar(result.Size)
	if brErr != nil || sizeErr != nil {
		return song, "", errors.New("GD音乐台音频字段类型错误")
	}
	candidate := copySong(song)
	if candidate.Extra == nil {
		candidate.Extra = make(map[string]string)
	}
	candidate.Extra["playback_provider"] = "gdstudio"
	// 服务文档与不同平台对这些字段的单位可能不同；保留原始值供诊断，
	// 不推断 model.Song 的 kbps / bytes，也不把它们当成完整性证明。
	if bitrate != "" {
		candidate.Extra["gdstudio_br"] = bitrate
	}
	if size != "" {
		candidate.Extra["gdstudio_size"] = size
	}
	candidate.URL = address.String()
	return candidate, candidate.URL, nil
}
