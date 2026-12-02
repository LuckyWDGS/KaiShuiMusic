// Package netguard builds HTTP clients for requests whose target URL comes from
// outside the program: cover URLs sent by the web UI and requests made by
// user-installed source plugins. Such clients must not be able to reach the
// machine itself or the local network (SSRF), so every connection is checked
// after DNS resolution and dialled to the checked address.
package netguard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// ErrBlocked is returned for URLs whose host is not a public internet address.
var ErrBlocked = errors.New("address is not a public host")

// Resolver is the subset of net.Resolver used by Guard.
type Resolver interface {
	LookupIPAddr(ctx context.Context, host string) ([]net.IPAddr, error)
}

// PublicIP reports whether ip may be contacted as a public internet address.
func PublicIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
		// 100.64.0.0/10 carrier-grade NAT and 0.0.0.0/8 are not covered by
		// net.IP.IsPrivate. 198.18.0.0/15 is allowed, see fakeIP.
		if ip4[0] == 100 && ip4[1]&0xc0 == 64 || ip4[0] == 0 {
			return false
		}
	}
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast()
}

// fakeIP reports whether ip is in 198.18.0.0/15. The range is reserved for
// benchmarking, and proxy apps in TUN mode with fake-IP DNS (Clash/Mihomo,
// sing-box, most Android VPN clients) answer every name from it and carry the
// connection to the real host themselves. Such answers are therefore allowed,
// or every cover and plugin request would fail on those machines. The proxy
// resolves the real name again, so there a rebinding name can still reach what
// the proxy routes DIRECT: the same limit as with an environment proxy, which
// only the proxy can enforce. Literal addresses in the range are refused (only
// the proxy's DNS hands them out; as a literal it is the TUN gateway or an
// unmapped address), and so is the TUN interface's own address.
func fakeIP(ip net.IP) bool {
	ip4 := ip.To4()
	return ip4 != nil && ip4[0] == 198 && ip4[1]&0xfe == 18
}

// fakeIPAnswer reports whether every IPv4 address in addrs (and there is at
// least one) is a fake IP. Such proxies usually hand out fake IPv6 answers as
// well, from a unique-local range (sing-box inet6_range fc00::/18, Mihomo
// fdfe:dcba:9876::/64), so a dual-stack lookup returns one of each.
func fakeIPAnswer(addrs []net.IPAddr) bool {
	v4 := false
	for _, a := range addrs {
		if a.IP.To4() == nil {
			continue
		}
		if !fakeIP(a.IP) {
			return false
		}
		v4 = true
	}
	return v4
}

// uniqueLocal reports whether ip is an IPv6 unique-local address (fc00::/7).
func uniqueLocal(ip net.IP) bool {
	return ip.To4() == nil && len(ip) == net.IPv6len && ip[0]&0xfe == 0xfc
}

// Guard validates destinations. The zero value is not usable; call New.
type Guard struct {
	Resolver Resolver
	// Allowed decides whether a resolved address may be contacted. New allows
	// public addresses that are not on one of this machine's own networks.
	// Tests replace it to permit httptest servers on 127.0.0.1.
	Allowed func(net.IP) bool
	// InterfaceAddrs lists this machine's addresses for the default Allowed;
	// tests replace it before the first lookup.
	InterfaceAddrs func() ([]net.Addr, error)

	local *localNets
	// dial connects to one checked address; nil means a net.Dialer. Tests
	// replace it before calling Client.
	dial dialFunc
}

// New returns a Guard that only allows public addresses that are not on one of
// this machine's own networks.
func New() *Guard {
	g := &Guard{Resolver: net.DefaultResolver, InterfaceAddrs: net.InterfaceAddrs, local: &localNets{}}
	g.Allowed = func(ip net.IP) bool { return PublicIP(ip) && !g.onLocalNetwork(ip) }
	return g
}

// localNetsTTL is how long the list of local networks is reused.
const localNetsTTL = 30 * time.Second

type localNets struct {
	mu      sync.Mutex
	nets    []*net.IPNet
	expires time.Time
}

// onLocalNetwork reports whether ip is on a network this machine is directly
// attached to with a public address. On a dual-stack LAN every device has a
// global IPv6 address that PublicIP allows, so without this a plugin could
// reach this machine and its LAN neighbours (the router's admin page, a NAS)
// through those addresses; likewise on a host with a public IPv4 address.
func (g *Guard) onLocalNetwork(ip net.IP) bool {
	if g.local == nil || g.InterfaceAddrs == nil {
		return false
	}
	g.local.mu.Lock()
	if now := time.Now(); !now.Before(g.local.expires) {
		g.local.nets = localNetworks(g.InterfaceAddrs)
		g.local.expires = now.Add(localNetsTTL)
	}
	nets := g.local.nets
	g.local.mu.Unlock()
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// localNetworks returns the on-link networks of this machine's public
// addresses (private, loopback and link-local ones are refused by PublicIP
// anyway). Listing can fail, e.g. Android 11+ restricts netlink; the check is
// then skipped rather than refusing every request.
func localNetworks(list func() ([]net.Addr, error)) []*net.IPNet {
	addrs, err := list()
	if err != nil {
		return nil
	}
	var out []*net.IPNet
	for _, a := range addrs {
		var n *net.IPNet
		switch a := a.(type) {
		case *net.IPNet:
			n = a
		case *net.IPAddr:
			n = &net.IPNet{IP: a.IP}
		default:
			continue
		}
		if PublicIP(n.IP) {
			out = append(out, onLink(n))
		}
	}
	return out
}

// onLink normalizes an interface address to the network it is on. A fake-IP
// TUN gateway counts as its own address only, since the rest of its network is
// the fake-IP pool; implausibly wide prefixes are narrowed to the address's
// own /16 (IPv4) or /64 (IPv6) so a misreported mask cannot block the internet.
func onLink(n *net.IPNet) *net.IPNet {
	ip, bits := n.IP.To4(), 32
	if ip == nil {
		ip, bits = n.IP.To16(), 128
	}
	ones, maskBits := n.Mask.Size()
	if maskBits == 128 && bits == 32 {
		ones -= 96
	}
	if maskBits == 0 || ones < 0 || ones > bits {
		ones = bits
	}
	switch {
	case fakeIP(ip):
		ones = bits
	case bits == 32 && ones < 16:
		ones = 16
	case bits == 128 && ones < 64:
		ones = 64
	}
	mask := net.CIDRMask(ones, bits)
	return &net.IPNet{IP: ip.Mask(mask), Mask: mask}
}

// Lookup resolves host and returns its addresses only when every one of them
// is allowed; a name that resolves to both a public and a private address is
// rejected outright. The one exception is a fake-IP answer (see fakeIPAnswer):
// its unique-local IPv6 addresses are the proxy's fake IPv6 pool and are left
// out, so only the fake IPv4 addresses are returned and dialled.
func (g *Guard) Lookup(ctx context.Context, host string) ([]net.IP, error) {
	host = strings.Trim(host, "[]")
	if ip := net.ParseIP(host); ip != nil {
		if fakeIP(ip) || !g.Allowed(ip) {
			return nil, ErrBlocked
		}
		return []net.IP{ip}, nil
	}
	lower := strings.ToLower(host)
	if host == "" || lower == "localhost" || strings.HasSuffix(lower, ".localhost") {
		return nil, ErrBlocked
	}
	addrs, err := g.Resolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	if len(addrs) == 0 {
		return nil, fmt.Errorf("no address for %s", host)
	}
	fake := fakeIPAnswer(addrs)
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		if !g.Allowed(addr.IP) {
			if fake && uniqueLocal(addr.IP) {
				continue
			}
			return nil, ErrBlocked
		}
		ips = append(ips, addr.IP)
	}
	if len(ips) == 0 {
		return nil, ErrBlocked
	}
	return ips, nil
}

// CheckURL accepts only http(s) URLs without credentials whose host passes Lookup.
func (g *Guard) CheckURL(ctx context.Context, u *url.URL) error {
	if u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
		return ErrBlocked
	}
	_, err := g.Lookup(ctx, u.Hostname())
	return err
}

// ClientOptions configures Client.
type ClientOptions struct {
	Timeout      time.Duration
	MaxRedirects int
	// Check is an additional rule applied to the first URL by the caller and to
	// every redirect target by the client, e.g. a plugin's host allowlist.
	Check func(*url.URL) error
}

// Client returns an http.Client whose connections and redirects are checked by g.
//
// The client never uses a proxy, including one configured through
// HTTP_PROXY/HTTPS_PROXY: a proxy resolves the target name a second time on its
// own, so a rebinding name could pass the check here and then reach loopback or
// the LAN through the proxy (local proxies usually connect DIRECT to those
// ranges). Every connection therefore goes through DialContext, which resolves,
// checks and dials the checked IP.
func (g *Guard) Client(opts ClientOptions) *http.Client {
	dial := g.dial
	if dial == nil {
		dial = (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext
	}
	transport := &http.Transport{
		Proxy:                 nil,
		MaxIdleConns:          16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := g.Lookup(ctx, host)
			if err != nil {
				return nil, err
			}
			// Dial the checked addresses rather than the name, so a second DNS
			// answer cannot swap in a private address (DNS rebinding).
			return dialParallel(ctx, dial, network, ips, port)
		},
	}
	maxRedirects := opts.MaxRedirects
	return &http.Client{
		Timeout:   opts.Timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return errors.New("too many redirects")
			}
			if opts.Check != nil {
				if err := opts.Check(req.URL); err != nil {
					return err
				}
			}
			return g.CheckURL(req.Context(), req.URL)
		},
	}
}

// attemptTimeout bounds one connection attempt.
const attemptTimeout = 5 * time.Second

// fallbackDelay is how long the first address family is tried alone before
// the other family is tried in parallel (Happy Eyeballs, RFC 8305); net.Dialer
// uses the same delay when it is given a name.
const fallbackDelay = 300 * time.Millisecond

type dialFunc = func(ctx context.Context, network, address string) (net.Conn, error)

// dialParallel connects to one of the checked addresses ips. The addresses of
// the first address's family are tried in order; when the other family is
// present too, it is tried in parallel once fallbackDelay has passed or the
// first family has failed, and the first connection made wins. Without this a
// host with broken IPv6 (the system lists IPv6 first) would wait
// attemptTimeout for every IPv6 address before trying IPv4.
func dialParallel(ctx context.Context, dial dialFunc, network string, ips []net.IP, port string) (net.Conn, error) {
	if len(ips) == 0 {
		return nil, ErrBlocked
	}
	var primaries, fallbacks []net.IP
	firstIs4 := ips[0].To4() != nil
	for _, ip := range ips {
		if (ip.To4() != nil) == firstIs4 {
			primaries = append(primaries, ip)
		} else {
			fallbacks = append(fallbacks, ip)
		}
	}
	if len(fallbacks) == 0 {
		return dialSerial(ctx, dial, network, primaries, port)
	}

	type result struct {
		conn    net.Conn
		err     error
		primary bool
	}
	results := make(chan result)
	returned := make(chan struct{})
	defer close(returned)
	race := func(ctx context.Context, ips []net.IP, primary bool) {
		conn, err := dialSerial(ctx, dial, network, ips, port)
		select {
		case results <- result{conn: conn, err: err, primary: primary}:
		case <-returned:
			if conn != nil {
				conn.Close()
			}
		}
	}

	primaryCtx, cancelPrimary := context.WithCancel(ctx)
	defer cancelPrimary()
	fallbackCtx, cancelFallback := context.WithCancel(ctx)
	defer cancelFallback()
	go race(primaryCtx, primaries, true)
	timer := time.NewTimer(fallbackDelay)
	defer timer.Stop()

	var primaryErr error
	primaryDone, fallbackStarted, fallbackDone := false, false, false
	for {
		select {
		case <-timer.C:
			fallbackStarted = true
			go race(fallbackCtx, fallbacks, false)
		case r := <-results:
			if r.err == nil {
				return r.conn, nil
			}
			if r.primary {
				primaryDone, primaryErr = true, r.err
				if !fallbackStarted && timer.Stop() {
					fallbackStarted = true
					go race(fallbackCtx, fallbacks, false)
				}
			} else {
				fallbackDone = true
			}
			if primaryDone && fallbackDone {
				return nil, primaryErr
			}
		}
	}
}

// dialSerial tries ips in order and returns the first connection made, or the
// first error. Each attempt gets attemptTimeout, or an even share of the time
// left before ctx's deadline (at least 2 s) when that is shorter.
func dialSerial(ctx context.Context, dial dialFunc, network string, ips []net.IP, port string) (net.Conn, error) {
	var firstErr error
	for i, ip := range ips {
		if err := ctx.Err(); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			break
		}
		limit := attemptTimeout
		if dl, ok := ctx.Deadline(); ok {
			share := time.Until(dl) / time.Duration(len(ips)-i)
			limit = min(limit, max(share, 2*time.Second))
		}
		attemptCtx, cancel := context.WithTimeout(ctx, limit)
		conn, err := dial(attemptCtx, network, net.JoinHostPort(ip.String(), port))
		cancel()
		if err == nil {
			return conn, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return nil, firstErr
}
