package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
	"github.com/guohuiyuan/go-music-dl/core"
)

const (
	coverMaxBytes     = 10 << 20
	coverMaxRedirects = 3
	coverTimeout      = 15 * time.Second
)

// errCoverBlocked is returned when the cover URL points at the machine itself
// or the local network. Neither LAN clients nor web pages that embed
// <img src="http://127.0.0.1:…/api/cover?url=…"> may use the proxy to reach them.
var errCoverBlocked = netguard.ErrBlocked

type coverFetcher struct {
	guard  *netguard.Guard
	client *http.Client
}

func newCoverFetcher() *coverFetcher {
	guard := netguard.New()
	return &coverFetcher{guard: guard, client: guard.Client(netguard.ClientOptions{Timeout: coverTimeout, MaxRedirects: coverMaxRedirects})}
}

// fetch returns the image bytes and content type. Only raster images (see
// coverTypes) are returned, and the platform cookie that BuildSourceRequest would attach is
// dropped: cover URLs come from the client and may point anywhere.
func (f *coverFetcher) fetch(ctx context.Context, raw, source string) ([]byte, string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, "", err
	}
	if err := f.guard.CheckURL(ctx, u); err != nil {
		return nil, "", err
	}
	req, err := core.BuildSourceRequest(http.MethodGet, u.String(), source, "")
	if err != nil {
		return nil, "", err
	}
	req.Header.Del("Cookie")
	req.Header.Set("Accept", "image/*")
	resp, err := f.client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("cover status %d", resp.StatusCode)
	}
	if resp.ContentLength > coverMaxBytes {
		return nil, "", errors.New("cover too large")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, coverMaxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) == 0 || len(data) > coverMaxBytes {
		return nil, "", errors.New("cover empty or too large")
	}
	contentType := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if contentType == "image/jpg" {
		contentType = "image/jpeg"
	}
	if !coverTypes[contentType] {
		// Some CDNs answer application/octet-stream; trust the bytes, not the header.
		contentType = http.DetectContentType(data)
		if !coverTypes[contentType] {
			return nil, "", errors.New("cover is not an image")
		}
	}
	return data, contentType, nil
}

// coverTypes are the raster formats the proxy serves. image/svg+xml in
// particular is excluded: the proxy answers from the app's own origin, and an
// SVG document opened by navigation runs its scripts there, where they could
// call the loopback-only endpoints. A raster type declared for other bytes is
// harmless: browsers render only the declared type and nosniff is set.
var coverTypes = map[string]bool{
	"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true,
	"image/avif": true, "image/bmp": true, "image/x-icon": true, "image/vnd.microsoft.icon": true,
}
