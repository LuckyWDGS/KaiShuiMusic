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
	"strings"
	"time"

	"github.com/guohuiyuan/music-lib/model"
)

const (
	neteaseCatalogBaseURL          = "https://music.163.com/api/cloudsearch/pc"
	neteaseCatalogTimeout          = 3 * time.Second
	neteaseCatalogMaxResponseBytes = 1 << 20
	neteaseCatalogResultLimit      = 20
)

var neteaseCatalogDefaultSlots = make(chan struct{}, 2)

// neteaseCatalog keeps anonymous directory records independently of playback
// entitlement. A returned ID must still pass the resolver's identity and audio
// checks; privilege.fl and fee are not evidence of complete playable audio.
type neteaseCatalog struct {
	baseURL string
	client  *http.Client
	slots   chan struct{}
}

func newNeteaseCatalog() *neteaseCatalog {
	return newNeteaseCatalogClient(neteaseCatalogBaseURL, nil)
}

// An injected client supplies its transport and shorter timeout, never its jar
// or redirect policy. Default-endpoint instances share the same admission gate.
func newNeteaseCatalogClient(baseURL string, client *http.Client) *neteaseCatalog {
	configured := http.Client{}
	if client != nil {
		configured = *client
	}
	configured.Jar = nil
	if configured.Transport == nil {
		configured.Transport = PlaybackTransport
	}
	if configured.Timeout <= 0 || configured.Timeout > neteaseCatalogTimeout {
		configured.Timeout = neteaseCatalogTimeout
	}
	configured.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	slots := make(chan struct{}, 2)
	if endpoint, err := url.Parse(baseURL); err == nil && strings.EqualFold(endpoint.Hostname(), "music.163.com") {
		slots = neteaseCatalogDefaultSlots
	}
	return &neteaseCatalog{baseURL: baseURL, client: &configured, slots: slots}
}

func (n *neteaseCatalog) search(ctx context.Context, query string) ([]model.Song, error) {
	query = strings.TrimSpace(query)
	if query == "" || len(query) > 1024 {
		return nil, errors.New("网易目录搜索参数无效")
	}
	endpoint, err := url.Parse(n.baseURL)
	if err != nil || endpoint == nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Hostname() == "" || endpoint.User != nil {
		return nil, playbackFailure(errors.New("网易目录接口地址无效"))
	}
	// Only declared form parameters are sent, even when a test/configuration URL
	// contains a query string. No user credentials or forwarding headers are used.
	endpoint.RawQuery, endpoint.Fragment = "", ""
	work, cancel := context.WithTimeout(ctx, neteaseCatalogTimeout)
	defer cancel()
	if err := work.Err(); err != nil {
		return nil, err
	}
	select {
	case <-work.Done():
		return nil, work.Err()
	case n.slots <- struct{}{}:
	}
	defer func() { <-n.slots }()
	if err := work.Err(); err != nil {
		return nil, err
	}
	form := url.Values{"s": {query}, "type": {"1"}, "offset": {"0"}, "limit": {"20"}}
	request, err := http.NewRequestWithContext(work, http.MethodPost, endpoint.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, playbackFailure(err)
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded; charset=utf-8")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Referer", "https://music.163.com/")
	request.Header.Set("User-Agent", "Mozilla/5.0 KaiShuiMusic")
	response, err := n.client.Do(request)
	if err != nil {
		return nil, playbackFailure(fmt.Errorf("网易目录请求失败: %w", err))
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, playbackFailure(fmt.Errorf("网易目录返回 HTTP %d", response.StatusCode))
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, neteaseCatalogMaxResponseBytes+1))
	if err != nil {
		return nil, playbackFailure(fmt.Errorf("读取网易目录响应失败: %w", err))
	}
	if len(data) == 0 || len(data) > neteaseCatalogMaxResponseBytes {
		return nil, playbackFailure(errors.New("网易目录响应为空或超过大小限制"))
	}
	songs, err := parseNeteaseCatalog(data)
	if err != nil {
		return nil, playbackFailure(err)
	}
	return songs, nil
}

func parseNeteaseCatalog(data []byte) ([]model.Song, error) {
	var response struct {
		Code   *int `json:"code"`
		Result *struct {
			Songs json.RawMessage `json:"songs"`
		} `json:"result"`
	}
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("网易目录 JSON 无效: %w", err)
	}
	if response.Code == nil {
		return nil, errors.New("网易目录缺少业务状态码")
	}
	if *response.Code != http.StatusOK {
		return nil, fmt.Errorf("网易目录返回业务状态 %d", *response.Code)
	}
	if response.Result == nil {
		return nil, errors.New("网易目录缺少结果结构")
	}
	raw := bytes.TrimSpace(response.Result.Songs)
	if len(raw) == 0 || raw[0] != '[' {
		return nil, errors.New("网易目录歌曲列表无效")
	}
	var records []json.RawMessage
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, fmt.Errorf("网易目录歌曲列表无效: %w", err)
	}
	songs := make([]model.Song, 0, min(len(records), neteaseCatalogResultLimit))
	for _, record := range records[:min(len(records), neteaseCatalogResultLimit)] {
		var item struct {
			ID   json.RawMessage `json:"id"`
			Name string          `json:"name"`
			Ar   []struct {
				Name string `json:"name"`
			} `json:"ar"`
			Al struct {
				ID     json.RawMessage `json:"id"`
				Name   string          `json:"name"`
				PicURL string          `json:"picUrl"`
			} `json:"al"`
			DT  *int64 `json:"dt"`
			Fee int    `json:"fee"`
		}
		if json.Unmarshal(record, &item) != nil {
			continue
		}
		id, ok := neteaseCatalogID(item.ID)
		if !ok || strings.TrimSpace(item.Name) == "" || len(item.Ar) == 0 || item.DT == nil || *item.DT <= 0 || *item.DT/1000 > int64(^uint(0)>>1) {
			continue
		}
		artists := make([]string, 0, len(item.Ar))
		for _, artist := range item.Ar {
			if name := strings.TrimSpace(artist.Name); name != "" {
				artists = append(artists, name)
			}
		}
		// Do not silently drop an unknown collaborator from a candidate's identity.
		if len(artists) != len(item.Ar) {
			continue
		}
		albumID, _ := neteaseCatalogID(item.Al.ID)
		songs = append(songs, model.Song{
			Source: "netease", ID: id, Name: strings.TrimSpace(item.Name),
			Artist: strings.Join(artists, " / "), Album: item.Al.Name, AlbumID: albumID,
			Cover: item.Al.PicURL, Duration: int(*item.DT / 1000), IsVIP: item.Fee == 1 || item.Fee == 4,
			Link:  "https://music.163.com/#/song?id=" + id,
			Extra: map[string]string{"playback_provider": "gdstudio", "gdstudio_url_id": id},
		})
	}
	if len(records) > 0 && len(songs) == 0 {
		return nil, errors.New("网易目录未返回有效歌曲信息")
	}
	return songs, nil
}

// IDs are decimal identifiers, not floating-point values. String and integer
// forms preserve all digits; fractional/exponent forms are not song IDs.
func neteaseCatalogID(raw json.RawMessage) (string, bool) {
	value := strings.TrimSpace(string(raw))
	if strings.HasPrefix(value, `"`) {
		if json.Unmarshal(raw, &value) != nil {
			return "", false
		}
	}
	if value == "" || len(value) > 32 || strings.Trim(value, "0") == "" {
		return "", false
	}
	for _, character := range value {
		if character < '0' || character > '9' {
			return "", false
		}
	}
	return value, true
}
