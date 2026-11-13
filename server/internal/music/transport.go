package music

import (
	"net"
	"net/http"
	"time"
)

// PlaybackTransport lets the stream reuse the CDN connection opened by the
// full-track probe. Timeouts belong to each request; streaming has no song-wide
// timeout. The transport bounds idle connections across provider races.
var PlaybackTransport = &http.Transport{
	Proxy:             http.ProxyFromEnvironment,
	DialContext:       (&net.Dialer{Timeout: 3 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
	ForceAttemptHTTP2: true, MaxIdleConns: 64, MaxIdleConnsPerHost: 8,
	IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 3 * time.Second,
	ResponseHeaderTimeout: 6 * time.Second, ExpectContinueTimeout: time.Second,
}
