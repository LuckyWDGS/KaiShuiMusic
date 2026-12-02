package plugin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
)

// echoServer reflects each request as JSON and serves a few special paths.
func echoServer(t *testing.T) (*httptest.Server, *atomic.Int64) {
	t.Helper()
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch {
		case r.URL.Path == "/status":
			code, _ := strconv.Atoi(r.URL.Query().Get("code"))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			_, _ = io.WriteString(w, `{"error":"nope"}`)
			return
		case r.URL.Path == "/text":
			_, _ = io.WriteString(w, "plain text, not json")
			return
		case r.URL.Path == "/redirect-private":
			http.Redirect(w, r, "http://10.0.0.1/secret", http.StatusFound)
			return
		case r.URL.Path == "/redirect-other":
			http.Redirect(w, r, "http://other.test:"+r.URL.Query().Get("port")+"/echo", http.StatusFound)
			return
		case r.URL.Path == "/redirect-same":
			http.Redirect(w, r, "/echo?redirected=1", http.StatusFound)
			return
		case r.URL.Path == "/size":
			n, _ := strconv.Atoi(r.URL.Query().Get("n"))
			if r.URL.Query().Get("cl") == "1" {
				w.Header().Set("Content-Length", strconv.Itoa(n))
			}
			chunk := strings.Repeat("a", 64<<10)
			for n > 0 {
				m := min(n, len(chunk))
				if _, err := io.WriteString(w, chunk[:m]); err != nil {
					return
				}
				n -= m
			}
			return
		case r.URL.Path == "/sleep":
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		body, _ := io.ReadAll(r.Body)
		headers := map[string]string{}
		for k := range r.Header {
			headers[strings.ToLower(k)] = r.Header.Get(k)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Upper-Case", "Yes")
		w.Header().Add("Set-Cookie", "a=1")
		w.Header().Add("Set-Cookie", "b=2")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"method": r.Method, "path": r.URL.Path, "query": r.URL.RawQuery, "host": r.Host,
			"headers": headers, "body": string(body),
		})
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// runScript loads a plugin whose search(q) evaluates body (an async function
// body with `axios` and `base` in scope) and returns its JSON result as the
// first track's title.
func runScript(t *testing.T, opts options, base, hosts, body string) (string, error) {
	t.Helper()
	code := `const axios = require("axios").default;
const base = ` + strconv.Quote(base) + `;
module.exports = {
	platform: "Script",
	` + hosts + `
	search: async function (q) {
		const out = await (async () => {` + body + `})();
		return { isEnd: true, data: [{ id: 1, title: JSON.stringify(out), artist: "a" }] };
	}
};`
	p, err := load(context.Background(), code, opts, "")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	defer p.close()
	res, err := p.search(context.Background(), "q", 1, provider.SearchMusic)
	if err != nil {
		return "", err
	}
	return res.Tracks[0].Title, nil
}

func decode(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}
	return m
}

func TestAxiosRequestShapes(t *testing.T) {
	srv, _ := echoServer(t)
	base := hostURL(t, srv, "api.demo.test")
	opts := testOptions(t)

	out, err := runScript(t, opts, base, "", `
		const r = [];
		const pick = res => ({ m: res.data.method, p: res.data.path, q: res.data.query, b: res.data.body,
			ct: res.data.headers["content-type"], ua: res.data.headers["user-agent"], x: res.data.headers["x-test"],
			accept: res.data.headers["accept"] });
		r.push(pick(await axios({ url: base + "/echo", params: { a: "1 2", b: ["x", "y"], c: null, d: "中文", e: { k: 1 } } })));
		r.push(pick(await axios(base + "/echo?pre=1", { method: "delete", params: { z: 9 } })));
		r.push(pick(await axios.request({ url: "/echo", baseURL: base + "/", method: "PUT", data: "raw=1&b=2" })));
		r.push(pick(await axios.get(base + "/echo", { headers: { "User-Agent": "UA/2", "X-Test": "t", "Accept-Encoding": "br", Host: "evil" } })));
		r.push(pick(await axios.post(base + "/echo", { j: [1, "2"] })));
		r.push(pick(await axios.post(base + "/echo", { f: "a b", g: 2 }, { headers: { "content-type": "application/x-www-form-urlencoded" } })));
		r.push(pick(await axios.post(base + "/echo", "{\"s\":1}", { headers: { "Content-Type": "application/json" } })));
		const inst = axios.create({ baseURL: base, headers: { "X-Test": "inst", common: { "User-Agent": "UA/inst" } }, params: { ignored: 1 } });
		r.push(pick(await inst.get("echo", { params: { p: 1 } })));
		const child = inst.create({ headers: { "X-Test": "child" } });
		r.push(pick(await child.patch("/echo", { k: true })));
		r.push(pick(await axios.get(base + "/echo#frag")));
		return r;
	`)
	if err != nil {
		t.Fatal(err)
	}
	var got []map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatal(err)
	}
	type want struct{ m, p, q, b, ct, ua, x string }
	wants := []want{
		{"GET", "/echo", "a=1+2&b[]=x&b[]=y&d=%E4%B8%AD%E6%96%87&e=%7B%22k%22:1%7D", "", "", "Go-http-client/1.1", ""},
		{"DELETE", "/echo", "pre=1&z=9", "", "", "Go-http-client/1.1", ""},
		{"PUT", "/echo", "", "raw=1&b=2", "application/x-www-form-urlencoded", "Go-http-client/1.1", ""},
		{"GET", "/echo", "", "", "", "UA/2", "t"},
		{"POST", "/echo", "", `{"j":[1,"2"]}`, "application/json", "Go-http-client/1.1", ""},
		{"POST", "/echo", "", "f=a%20b&g=2", "application/x-www-form-urlencoded", "Go-http-client/1.1", ""},
		{"POST", "/echo", "", `{"s":1}`, "application/json", "Go-http-client/1.1", ""},
		{"GET", "/echo", "p=1", "", "", "UA/inst", "inst"},
		{"PATCH", "/echo", "ignored=1", `{"k":true}`, "application/json", "UA/inst", "child"},
		{"GET", "/echo", "", "", "", "Go-http-client/1.1", ""},
	}
	if len(got) != len(wants) {
		t.Fatalf("got %d results: %s", len(got), out)
	}
	str := func(v any) string { s, _ := v.(string); return s }
	for i, w := range wants {
		g := got[i]
		gw := want{str(g["m"]), str(g["p"]), str(g["q"]), str(g["b"]), str(g["ct"]), str(g["ua"]), str(g["x"])}
		if gw != w {
			t.Errorf("request %d = %+v\nwant          %+v", i, gw, w)
		}
		if g["accept"] != "application/json, text/plain, */*" {
			t.Errorf("request %d accept = %v", i, g["accept"])
		}
	}
}

func TestAxiosResponses(t *testing.T) {
	srv, _ := echoServer(t)
	base := hostURL(t, srv, "api.demo.test")
	out, err := runScript(t, testOptions(t), base, "", `
		const echo = await axios.get(base + "/echo", { timeout: 2000, custom: "kept" });
		const text = await axios.get(base + "/echo", { responseType: "text" });
		const plain = await axios.get(base + "/text");
		let failed;
		try { await axios.get(base + "/status?code=404"); } catch (e) {
			failed = { message: e.message, status: e.response.status, data: e.response.data, code: e.code, isAxios: axios.isAxiosError(e) };
		}
		let server;
		try { await axios.post(base + "/status?code=503"); } catch (e) { server = e.message + "|" + e.code; }
		const tolerated = await axios.get(base + "/status?code=500", { validateStatus: () => true });
		const redirected = await axios.get(base + "/redirect-same");
		return {
			status: echo.status, statusText: echo.statusText, ct: echo.headers["content-type"], upper: echo.headers["x-upper-case"],
			cookies: echo.headers["set-cookie"], method: echo.config.method, custom: echo.config.custom, url: echo.config.url,
			textType: typeof text.data, textParses: JSON.parse(text.data).method,
			plain: plain.data, failed, server, tolerated: tolerated.status + ":" + tolerated.data.error,
			redirected: redirected.data.query,
		};
	`)
	if err != nil {
		t.Fatal(err)
	}
	m := decode(t, out)
	checks := map[string]any{
		"status": float64(200), "statusText": "OK", "ct": "application/json", "upper": "Yes",
		"method": "get", "custom": "kept", "url": base + "/echo",
		"textType": "string", "textParses": "GET", "plain": "plain text, not json",
		"server": "Request failed with status code 503|ERR_BAD_RESPONSE", "tolerated": "500:nope",
		"redirected": "redirected=1",
	}
	for k, want := range checks {
		if m[k] != want {
			t.Errorf("%s = %v, want %v", k, m[k], want)
		}
	}
	if cookies, _ := m["cookies"].([]any); len(cookies) != 2 || cookies[0] != "a=1" {
		t.Errorf("set-cookie = %v", m["cookies"])
	}
	failed, _ := m["failed"].(map[string]any)
	if failed["message"] != "Request failed with status code 404" || failed["status"] != float64(404) ||
		failed["code"] != "ERR_BAD_REQUEST" || failed["isAxios"] != true {
		t.Errorf("404 rejection = %v", failed)
	}
	if data, _ := failed["data"].(map[string]any); data["error"] != "nope" {
		t.Errorf("404 response data = %v", failed["data"])
	}
}

func TestAxiosInterceptors(t *testing.T) {
	srv, _ := echoServer(t)
	out, err := runScript(t, testOptions(t), hostURL(t, srv, "api.demo.test"), "", `
		const inst = axios.create({ baseURL: base });
		inst.interceptors.request.use(cfg => { cfg.headers["X-Test"] = "hooked"; return cfg; });
		const id = inst.interceptors.response.use(res => res.data);
		const data = await inst.get("/echo");
		inst.interceptors.response.eject(id);
		const res = await inst.get("/echo");
		return { first: data.headers["x-test"], second: res.status };
	`)
	if err != nil {
		t.Fatal(err)
	}
	if m := decode(t, out); m["first"] != "hooked" || m["second"] != float64(200) {
		t.Fatalf("interceptors = %v", m)
	}
}

func TestLoopbackBlockedByDefault(t *testing.T) {
	srv, hits := echoServer(t)
	opts := testOptions(t)
	opts.guard = netguard.New() // 默认规则：只允许公网地址
	out, err := runScript(t, opts, srv.URL, "", `
		try { await axios.get(base + "/echo"); return "reached"; } catch (e) { return e.message + "|" + e.code; }
	`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, netguard.ErrBlocked.Error()) || !strings.Contains(out, "ERR_NOT_ALLOWED") {
		t.Fatalf("loopback request = %s", out)
	}
	for _, target := range []string{"http://localhost:1/", "http://[::1]:1/", "http://169.254.169.254/latest", "file:///etc/passwd", "ftp://example.com/"} {
		out, err := runScript(t, opts, target, "", `try { await axios.get(base); return "reached"; } catch (e) { return e.message; }`)
		if err != nil || out == `"reached"` {
			t.Errorf("%s: %s, %v", target, out, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("blocked requests reached the server %d times", hits.Load())
	}
}

func TestHostsAllowlist(t *testing.T) {
	srv, hits := echoServer(t)
	port := strings.TrimPrefix(hostURL(t, srv, ""), "http://:")
	opts := testOptions(t)
	hosts := `hosts: ["demo.test", "*.cdn.example", "https://exact.example/path"],`

	out, err := runScript(t, opts, hostURL(t, srv, "api.demo.test"), hosts, `
		const ok = await axios.get(base + "/echo");
		let other, redirect;
		try { await axios.get("http://other.test:`+port+`/echo"); other = "reached"; } catch (e) { other = e.message; }
		try { await axios.get(base + "/redirect-other?port=`+port+`"); redirect = "reached"; } catch (e) { redirect = e.message; }
		return { ok: ok.status, other, redirect };
	`)
	if err != nil {
		t.Fatal(err)
	}
	m := decode(t, out)
	if m["ok"] != float64(200) {
		t.Fatalf("allowed host = %v", m)
	}
	for _, k := range []string{"other", "redirect"} {
		if s, _ := m[k].(string); !strings.Contains(s, errHostNotAllowed.Error()) {
			t.Errorf("%s = %v, want hosts rejection", k, m[k])
		}
	}
	// 只有 api.demo.test 的 /echo 和 /redirect-other 两次真正到达服务器。
	if hits.Load() != 2 {
		t.Errorf("server hits = %d, want 2", hits.Load())
	}

	// 声明了 hosts 但为空：不允许任何请求；IP 主机只能精确匹配。
	out, _ = runScript(t, opts, hostURL(t, srv, "api.demo.test"), `hosts: [],`, `try { await axios.get(base + "/echo"); return "reached"; } catch (e) { return e.message; }`)
	if !strings.Contains(out, errHostNotAllowed.Error()) {
		t.Errorf("empty hosts = %s", out)
	}
	out, _ = runScript(t, opts, srv.URL, `hosts: ["0.0.1"],`, `try { await axios.get(base + "/echo"); return "reached"; } catch (e) { return e.message; }`)
	if !strings.Contains(out, errHostNotAllowed.Error()) {
		t.Errorf("IP suffix match = %s", out)
	}
	out, err = runScript(t, opts, srv.URL, `hosts: ["127.0.0.1"],`, `return (await axios.get(base + "/echo")).status;`)
	if err != nil || out != "200" {
		t.Errorf("exact IP = %s, %v", out, err)
	}

	p := &instance{restricted: true}
	for _, h := range []string{"demo.test", "*.cdn.example", "https://exact.example/path", "  Upper.Example:443 ", "", "bad/host"} {
		if n := normalizeHost(h); n != "" {
			p.hosts = append(p.hosts, n)
		}
	}
	for host, want := range map[string]bool{
		"demo.test": true, "a.b.demo.test": true, "xdemo.test": false, "img.cdn.example": true,
		"cdn.example": true, "exact.example": true, "sub.exact.example": true, "upper.example": true,
		"demo.test.evil.com": false, "evil.com": false,
	} {
		u, _ := http.NewRequest(http.MethodGet, "http://"+host+"/", nil)
		if got := p.checkHost(u.URL) == nil; got != want {
			t.Errorf("checkHost(%s) = %v, want %v (hosts %v)", host, got, want, p.hosts)
		}
	}
}

func TestRedirectToPrivateBlocked(t *testing.T) {
	srv, _ := echoServer(t)
	out, err := runScript(t, testOptions(t), hostURL(t, srv, "api.demo.test"), "", `
		try { await axios.get(base + "/redirect-private"); return "reached"; } catch (e) { return e.message; }
	`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, netguard.ErrBlocked.Error()) {
		t.Fatalf("redirect to 10.0.0.1 = %s", out)
	}
}

func TestRequestCapPerCall(t *testing.T) {
	srv, hits := echoServer(t)
	code := `const axios = require("axios");
module.exports = { platform: "Greedy", search: async function () {
	let ok = 0;
	for (let i = 0; i < 25; i++) {
		try { await axios.get("` + hostURL(t, srv, "api.demo.test") + `/echo"); ok++; }
		catch (e) { if (i === 20) { var first = e.message; } }
	}
	return { isEnd: true, data: [{ id: ok, title: first, artist: "a" }] };
} };`
	p := mustLoad(t, code, testOptions(t))
	for round := 1; round <= 2; round++ {
		res, err := p.search(context.Background(), "q", 1, provider.SearchMusic)
		if err != nil {
			t.Fatal(err)
		}
		if res.Tracks[0].ID != "20" || !strings.Contains(res.Tracks[0].Title, "最多发出 20 个请求") {
			t.Fatalf("round %d: %+v", round, res.Tracks[0])
		}
		if hits.Load() != int64(20*round) {
			t.Fatalf("round %d: server hits = %d", round, hits.Load())
		}
	}
}

func TestResponseBodyCap(t *testing.T) {
	srv, _ := echoServer(t)
	base := hostURL(t, srv, "api.demo.test")
	const limit = 8 << 20
	for _, c := range []struct {
		query string
		ok    bool
	}{
		{"n=" + strconv.Itoa(limit), true},
		{"n=" + strconv.Itoa(limit+1), false},
		{"n=" + strconv.Itoa(limit+1) + "&cl=1", false},
	} {
		out, err := runScript(t, testOptions(t), base, "", `
			try { const r = await axios.get(base + "/size?`+c.query+`", { responseType: "text" }); return r.data.length; }
			catch (e) { return e.message + "|" + e.code; }
		`)
		if err != nil {
			t.Fatal(err)
		}
		if c.ok && out != strconv.Itoa(limit) {
			t.Errorf("%s: %s", c.query, out)
		}
		if !c.ok && !strings.Contains(out, "响应体超过 8 MiB|ERR_RESPONSE_TOO_LARGE") {
			t.Errorf("%s: %s", c.query, out)
		}
	}
}

func TestPerRequestTimeout(t *testing.T) {
	srv, _ := echoServer(t)
	start := time.Now()
	out, err := runScript(t, testOptions(t), hostURL(t, srv, "api.demo.test"), "", `
		try { await axios.get(base + "/sleep", { timeout: 100 }); return "reached"; } catch (e) { return e.message + "|" + e.code; }
	`)
	if err != nil {
		t.Fatal(err)
	}
	if out != `"timeout of 100ms exceeded|ECONNABORTED"` {
		t.Fatalf("timeout = %s", out)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("per-request timeout not applied")
	}
}

func TestNoNetworkDuringLoad(t *testing.T) {
	srv, hits := echoServer(t)
	code := `const axios = require("axios");
let msg;
axios.get("` + hostURL(t, srv, "api.demo.test") + `/echo").catch(e => { msg = e.message; });
module.exports = { platform: "Eager", search: () => ({ isEnd: true, data: [{ id: 1, title: msg, artist: "a" }] }) };`
	p := mustLoad(t, code, testOptions(t))
	res, err := p.search(context.Background(), "q", 1, provider.SearchMusic)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Tracks[0].Title, "加载阶段不能发起网络请求") || hits.Load() != 0 {
		t.Fatalf("load-time request: %q, hits %d", res.Tracks[0].Title, hits.Load())
	}
}
