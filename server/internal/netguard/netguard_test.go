package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// FakeResolver maps host names to fixed addresses.
type fakeResolver map[string][]string

func (r fakeResolver) LookupIPAddr(_ context.Context, host string) ([]net.IPAddr, error) {
	var out []net.IPAddr
	for _, raw := range r[host] {
		out = append(out, net.IPAddr{IP: net.ParseIP(raw)})
	}
	if len(out) == 0 {
		return nil, errors.New("no such host")
	}
	return out, nil
}

func TestPublicIP(t *testing.T) {
	for raw, want := range map[string]bool{
		"1.1.1.1":          true,
		"59.111.181.38":    true,
		"2606:4700::1111":  true,
		"127.0.0.1":        false,
		"10.0.0.8":         false,
		"172.16.3.4":       false,
		"192.168.1.1":      false,
		"169.254.169.254":  false,
		"100.64.0.1":       false,
		"198.18.0.1":       true, // 假 IP（TUN 代理），见 TestFakeIPAnswersAreAllowed
		"0.0.0.0":          false,
		"224.0.0.1":        false,
		"::1":              false,
		"fe80::1":          false,
		"fd00::1":          false,
		"::ffff:127.0.0.1": false,
	} {
		if got := PublicIP(net.ParseIP(raw)); got != want {
			t.Errorf("PublicIP(%s) = %v, want %v", raw, got, want)
		}
	}
}

func TestCheckURLRejectsLocalTargets(t *testing.T) {
	g := New()
	g.Resolver = fakeResolver{
		"cdn.example":    {"203.0.113.10"},
		"rebind.example": {"203.0.113.10", "127.0.0.1"},
		"router.example": {"192.168.1.1"},
	}
	for _, raw := range []string{
		"http://127.0.0.1:8686/api/settings",
		"http://[::1]/",
		"http://localhost/",
		"http://app.localhost/",
		"http://192.168.1.1/admin",
		"http://169.254.169.254/latest/meta-data/",
		"http://router.example/",
		"http://rebind.example/cover.jpg",
		"file:///C:/Windows/win.ini",
		"ftp://cdn.example/a.jpg",
		"http://user:pass@cdn.example/a.jpg",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := g.CheckURL(context.Background(), u); !errors.Is(err, ErrBlocked) {
			t.Errorf("CheckURL(%s) = %v, want ErrBlocked", raw, err)
		}
	}
	u, _ := url.Parse("https://cdn.example/a.jpg")
	if err := g.CheckURL(context.Background(), u); err != nil {
		t.Errorf("public URL rejected: %v", err)
	}
}

func TestClientBlocksDialAndRedirects(t *testing.T) {
	var hits int
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte("ok"))
		case "/to-private":
			http.Redirect(w, r, "http://10.0.0.1/", http.StatusFound)
		case "/to-other":
			http.Redirect(w, r, "/ok?other=1", http.StatusFound)
		}
	}))
	defer upstream.Close()

	g := New()
	// 默认规则下连 127.0.0.1 都不行。
	client := g.Client(ClientOptions{Timeout: 5 * time.Second, MaxRedirects: 3})
	if _, err := client.Get(upstream.URL + "/ok"); err == nil || !errors.Is(err, ErrBlocked) {
		t.Fatalf("loopback request = %v, want ErrBlocked", err)
	}
	if hits != 0 {
		t.Fatalf("blocked request reached the server %d times", hits)
	}

	g.Allowed = func(ip net.IP) bool { return ip.IsLoopback() || PublicIP(ip) }
	resp, err := client.Get(upstream.URL + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if _, err := client.Get(upstream.URL + "/to-private"); err == nil || !strings.Contains(err.Error(), ErrBlocked.Error()) {
		t.Fatalf("redirect to private address = %v, want blocked", err)
	}

	denied := errors.New("query not allowed")
	strict := g.Client(ClientOptions{Timeout: 5 * time.Second, MaxRedirects: 3, Check: func(u *url.URL) error {
		if u.RawQuery != "" {
			return denied
		}
		return nil
	}})
	if _, err := strict.Get(upstream.URL + "/to-other"); err == nil || !errors.Is(err, denied) {
		t.Fatalf("redirect rejected by custom check = %v, want %v", err, denied)
	}
}

// sequenceResolver answers each lookup of a name with the next address list,
// repeating the last one: a DNS-rebinding name with TTL 0.
type sequenceResolver struct {
	mu      sync.Mutex
	answers [][]string
	calls   int
}

func (r *sequenceResolver) LookupIPAddr(context.Context, string) ([]net.IPAddr, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	answer := r.answers[min(r.calls, len(r.answers)-1)]
	r.calls++
	var out []net.IPAddr
	for _, raw := range answer {
		out = append(out, net.IPAddr{IP: net.ParseIP(raw)})
	}
	return out, nil
}

// 环境代理会自己再解析一次域名：经代理发出的请求只在本地检查过域名，代理却可能
// 连到重绑定后的回环 / 局域网地址。受保护的客户端因此不使用环境代理。
func TestClientIgnoresEnvironmentProxy(t *testing.T) {
	var proxied, reached atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		_, _ = w.Write([]byte("via proxy"))
	}))
	defer proxy.Close()
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		_, _ = w.Write([]byte("admin page"))
	}))
	defer target.Close()
	for _, key := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy"} {
		t.Setenv(key, proxy.URL)
	}
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")
	_, port, err := net.SplitHostPort(target.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	// 先答公网地址通过检查，再答 127.0.0.1。
	g := New()
	rebinding := &sequenceResolver{answers: [][]string{{"203.0.113.5"}, {"127.0.0.1"}}}
	g.Resolver = rebinding
	u, _ := url.Parse("http://rebind.attacker.example:" + port + "/admin")
	if err := g.CheckURL(context.Background(), u); err != nil {
		t.Fatalf("first answer is public, CheckURL = %v", err)
	}
	client := g.Client(ClientOptions{Timeout: 5 * time.Second, MaxRedirects: 3})
	// net/http 每个进程只读取一次代理环境变量，单看行为会受测试顺序影响；直接检查配置。
	if transport, ok := client.Transport.(*http.Transport); !ok || transport.Proxy != nil {
		t.Fatal("guarded client must not use a proxy")
	}
	if resp, err := client.Get(u.String()); err == nil || !errors.Is(err, ErrBlocked) {
		if resp != nil {
			resp.Body.Close()
		}
		t.Fatalf("rebinding request = %v, want ErrBlocked", err)
	}
	if proxied.Load() != 0 || reached.Load() != 0 {
		t.Fatalf("rebinding request went through: proxy hits = %d, target hits = %d", proxied.Load(), reached.Load())
	}

	// 允许的地址直接连接，同样不经过代理。
	g.Allowed = func(ip net.IP) bool { return ip.IsLoopback() }
	g.Resolver = fakeResolver{"direct.example": {"127.0.0.1"}}
	resp, err := client.Get("http://direct.example:" + port + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if proxied.Load() != 0 || reached.Load() != 1 {
		t.Fatalf("allowed request: proxy hits = %d, target hits = %d, want direct", proxied.Load(), reached.Load())
	}
}

// staticAddrs stands in for net.InterfaceAddrs.
func staticAddrs(cidrs ...string) func() ([]net.Addr, error) {
	return func() ([]net.Addr, error) {
		var out []net.Addr
		for _, c := range cidrs {
			ip, n, err := net.ParseCIDR(c)
			if err != nil {
				panic(err)
			}
			n.IP = ip
			out = append(out, n)
		}
		return out, nil
	}
}

// Clash/Mihomo/sing-box 的 TUN 假 IP 模式下系统 DNS 对每个域名都答 198.18.0.0/15
// 内的地址。原先这些答案全被当成内网拒绝，封面代理一律 403、插件请求全部失败。
func TestFakeIPAnswersAreAllowed(t *testing.T) {
	g := New()
	// TUN 网卡自己的地址（网关）在同一段内；其余地址是假 IP 池，不能整段拒绝。
	g.InterfaceAddrs = staticAddrs("198.18.0.1/16", "192.168.1.5/24")
	g.Resolver = fakeResolver{
		"p1.music.126.net": {"198.18.1.2"},
		"y.qq.com":         {"198.19.0.7"},
		"gateway.example":  {"198.18.0.1"},
	}
	for _, raw := range []string{"https://p1.music.126.net/x.jpg", "https://y.qq.com/a.mp3"} {
		u, _ := url.Parse(raw)
		if err := g.CheckURL(context.Background(), u); err != nil {
			t.Errorf("CheckURL(%s) = %v, want allowed", raw, err)
		}
	}
	// 字面量假 IP 只可能是 TUN 网关或未分配的地址；解析到网关地址本身也拒绝。
	for _, raw := range []string{"http://198.18.1.2/", "http://198.18.0.1:9090/", "http://gateway.example/"} {
		u, _ := url.Parse(raw)
		if err := g.CheckURL(context.Background(), u); !errors.Is(err, ErrBlocked) {
			t.Errorf("CheckURL(%s) = %v, want ErrBlocked", raw, err)
		}
	}
}

// 双栈家庭网络里每台设备都有公网 IPv6（GUA）。本机所在网段（含本机地址）不能被
// 当成公网访问，否则插件能经由 GUA 访问本机服务、路由器管理页或 NAS。
func TestLocalInterfaceNetworksAreBlocked(t *testing.T) {
	g := New()
	g.InterfaceAddrs = staticAddrs("2001:db8:1::5/64", "203.0.113.5/24", "127.0.0.1/8", "fe80::1/64")
	g.Resolver = fakeResolver{
		"nas.example": {"2001:db8:1::77"},
		"cdn.example": {"2001:db8:2::1", "203.0.114.1"},
	}
	for _, host := range []string{"2001:db8:1::1", "2001:db8:1::5", "[2001:db8:1::ffff]", "203.0.113.9", "203.0.113.5", "::ffff:203.0.113.9", "nas.example"} {
		if _, err := g.Lookup(context.Background(), host); !errors.Is(err, ErrBlocked) {
			t.Errorf("Lookup(%s) = %v, want ErrBlocked", host, err)
		}
	}
	for _, host := range []string{"2001:db8:2::1", "203.0.114.1", "cdn.example"} {
		if _, err := g.Lookup(context.Background(), host); err != nil {
			t.Errorf("Lookup(%s) = %v, want allowed", host, err)
		}
	}

	// 网卡列表读不到（如 Android 限制 netlink）时不因此拒绝所有请求。
	g = New()
	g.InterfaceAddrs = func() ([]net.Addr, error) { return nil, errors.New("permission denied") }
	if _, err := g.Lookup(context.Background(), "2001:db8:1::1"); err != nil {
		t.Fatalf("Lookup with no interface list = %v", err)
	}

	// 异常宽的前缀只按本机地址所在的 /64、/16 处理，不会把整个互联网拦掉。
	g = New()
	g.InterfaceAddrs = staticAddrs("2001:db8:1::5/8", "203.0.113.5/4")
	for host, blocked := range map[string]bool{"2001:db8:1::9": true, "2001:db9::1": false, "203.0.200.1": true, "203.1.0.1": false} {
		_, err := g.Lookup(context.Background(), host)
		if blocked != errors.Is(err, ErrBlocked) {
			t.Errorf("wide prefix: Lookup(%s) = %v, blocked want %v", host, err, blocked)
		}
	}
}

// sing-box 的假 IP 示例同时配置 inet4_range 198.18.0.0/15 与 inet6_range fc00::/18，
// TUN 网卡有 IPv6（ULA）地址时系统也查 AAAA，每个域名都得到一个假 IPv4 加一个
// 假 IPv6。原先整个域名因 ULA 答案被拒，封面代理一律 403。现在只丢掉假 IPv6，
// 只连假 IPv4；其他混入的非公网地址仍然整个拒绝。
func TestFakeIPv6AnswersAreDropped(t *testing.T) {
	g := New()
	g.InterfaceAddrs = staticAddrs("198.18.0.1/16", "fdfe:dcba:9876::1/126", "192.168.1.5/24")
	g.Resolver = fakeResolver{
		"p1.music.126.net":      {"198.18.0.5", "fc00::5"},
		"y.gtimg.cn":            {"fdfe:dcba:9876::7", "198.19.0.6"},
		"mixed.example":         {"203.0.113.10", "fc00::5"},
		"fake-loopback.example": {"198.18.0.5", "::1"},
		"fake-private.example":  {"198.18.0.5", "10.0.0.1", "fc00::5"},
		"ula-only.example":      {"fc00::5"},
		"fake-gateway.example":  {"198.18.0.1", "fc00::5"},
	}
	for host, want := range map[string]string{"p1.music.126.net": "198.18.0.5", "y.gtimg.cn": "198.19.0.6"} {
		ips, err := g.Lookup(context.Background(), host)
		if err != nil || len(ips) != 1 || ips[0].String() != want {
			t.Errorf("Lookup(%s) = %v, %v; want only %s", host, ips, err, want)
		}
	}
	for _, host := range []string{"mixed.example", "fake-loopback.example", "fake-private.example", "ula-only.example", "fake-gateway.example"} {
		if ips, err := g.Lookup(context.Background(), host); !errors.Is(err, ErrBlocked) {
			t.Errorf("Lookup(%s) = %v, %v; want ErrBlocked", host, ips, err)
		}
	}
}

// blackholeV6 dials IPv4 addresses for real and lets IPv6 attempts hang until
// they are cancelled, like a network whose IPv6 packets are silently dropped.
type blackholeV6 struct {
	active, attempts atomic.Int32
	failFast         bool
}

func (b *blackholeV6) dial(ctx context.Context, network, address string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if net.ParseIP(host).To4() == nil {
		b.attempts.Add(1)
		if b.failFast {
			return nil, errors.New("network is unreachable")
		}
		b.active.Add(1)
		defer b.active.Add(-1)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return (&net.Dialer{}).DialContext(ctx, network, address)
}

// 系统按 RFC 6724 把 IPv6 排在前面。IPv6 出不去时原先每个 IPv6 地址都要等满
// 5 秒才试下一个，3 个 AAAA 记录就超过封面的 15 秒时限。现在像 net.Dialer 一样
// 300 毫秒后并行尝试 IPv4。
func TestClientFallsBackToIPv4WhenIPv6IsBroken(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("cover"))
	}))
	defer upstream.Close()
	_, port, err := net.SplitHostPort(upstream.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	for _, failFast := range []bool{false, true} {
		g := New()
		g.Allowed = func(ip net.IP) bool { return ip.IsLoopback() || PublicIP(ip) }
		g.Resolver = fakeResolver{"cdn.example": {"2001:db8::1", "2001:db8::2", "2001:db8::3", "127.0.0.1"}}
		hole := &blackholeV6{failFast: failFast}
		g.dial = hole.dial
		client := g.Client(ClientOptions{Timeout: 4 * time.Second})

		start := time.Now()
		resp, err := client.Get("http://cdn.example:" + port + "/a.jpg")
		if err != nil {
			t.Fatalf("failFast=%v: request with broken IPv6 = %v after %v", failFast, err, time.Since(start))
		}
		resp.Body.Close()
		elapsed := time.Since(start)
		if elapsed > 1500*time.Millisecond {
			t.Fatalf("failFast=%v: connecting took %v", failFast, elapsed)
		}
		if failFast && elapsed > fallbackDelay {
			t.Fatalf("IPv6 failed at once, but IPv4 was only tried after %v", elapsed)
		}
		if hole.attempts.Load() == 0 {
			t.Fatalf("failFast=%v: IPv6 was never tried first", failFast)
		}
		// 落选的 IPv6 尝试随即被取消，不会挂到超时。
		deadline := time.Now().Add(time.Second)
		for hole.active.Load() != 0 {
			if time.Now().After(deadline) {
				t.Fatalf("failFast=%v: %d IPv6 attempts still running after the IPv4 connection won", failFast, hole.active.Load())
			}
			time.Sleep(10 * time.Millisecond)
		}
		client.CloseIdleConnections()
	}
}
