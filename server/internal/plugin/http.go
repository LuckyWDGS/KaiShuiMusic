package plugin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dop251/goja"
)

// errHostNotAllowed is returned for hosts outside a plugin's declared hosts.
var errHostNotAllowed = errors.New("目标域名不在插件声明的 hosts 内")

var allowedMethods = map[string]bool{
	http.MethodGet: true, http.MethodHead: true, http.MethodPost: true, http.MethodPut: true,
	http.MethodPatch: true, http.MethodDelete: true, http.MethodOptions: true,
}

// skippedRequestHeaders are set by the HTTP client itself. Host in particular
// must not be overridden: it would let a plugin address another virtual host on
// an allowed IP and sidestep its hosts allowlist.
var skippedRequestHeaders = map[string]bool{
	"Host": true, "Content-Length": true, "Connection": true, "Transfer-Encoding": true,
	"Accept-Encoding": true, "Keep-Alive": true, "Upgrade": true, "Te": true, "Trailer": true,
	"Proxy-Connection": true, "Proxy-Authorization": true,
}

// requestError is reported to the axios shell, which rejects with an Error
// whose message and code are these.
type requestError struct {
	msg  string
	code string
}

func (e *requestError) Error() string { return e.msg }

// nativeHTTP performs one request prepared by the prelude's axios shell. It
// runs on the VM goroutine with the plugin lock held and never throws: errors
// are returned as {error, code} so the shell can reject its promise.
func (p *instance) nativeHTTP(call goja.FunctionCall) goja.Value {
	res, err := p.doRequest(call.Argument(0))
	if err != nil {
		out := p.vm.NewObject()
		_ = out.Set("error", err.Error())
		code := "ERR_NETWORK"
		var re *requestError
		if errors.As(err, &re) && re.code != "" {
			code = re.code
		}
		_ = out.Set("code", code)
		return out
	}
	return res
}

func (p *instance) doRequest(arg goja.Value) (*goja.Object, error) {
	ctx := p.callCtx
	if ctx == nil || p.client == nil {
		return nil, &requestError{msg: "插件加载阶段不能发起网络请求", code: "ERR_NOT_ALLOWED"}
	}
	p.requests++
	if p.requests > p.opts.maxRequests {
		return nil, &requestError{msg: fmt.Sprintf("单次调用最多发出 %d 个请求", p.opts.maxRequests), code: "ERR_TOO_MANY_REQUESTS"}
	}
	wire, ok := arg.(*goja.Object)
	if !ok {
		return nil, errors.New("无效的请求配置")
	}
	method := strings.ToUpper(prop(wire, "method").String())
	if !allowedMethods[method] {
		return nil, &requestError{msg: "不支持的请求方法 " + clip(method, 20), code: "ERR_BAD_OPTION_VALUE"}
	}
	u, err := requestURL(prop(wire, "url").String())
	if err != nil {
		return nil, err
	}
	if err := p.checkHost(u); err != nil {
		return nil, &requestError{msg: err.Error(), code: "ERR_NOT_ALLOWED"}
	}
	if err := p.opts.guard.CheckURL(ctx, u); err != nil {
		return nil, &requestError{msg: fmt.Sprintf("不允许访问 %s：%v", u.Host, err), code: "ERR_NOT_ALLOWED"}
	}

	// 单个请求的 timeout 叠加在本次调用的剩余时间之上，派生的 context 自然取两者较小者。
	reqCtx := ctx
	timeoutMs := prop(wire, "timeout").ToFloat()
	if timeoutMs > 0 && timeoutMs < float64(24*time.Hour/time.Millisecond) {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, time.Duration(timeoutMs*float64(time.Millisecond)))
		defer cancel()
	}
	timedOut := func() bool {
		return reqCtx != ctx && errors.Is(reqCtx.Err(), context.DeadlineExceeded) && ctx.Err() == nil
	}

	var body io.Reader
	if bv := prop(wire, "body"); !goja.IsUndefined(bv) && !goja.IsNull(bv) {
		body = strings.NewReader(bv.String())
	}
	req, err := http.NewRequestWithContext(reqCtx, method, u.String(), body)
	if err != nil {
		return nil, &requestError{msg: err.Error(), code: "ERR_BAD_OPTION_VALUE"}
	}
	if hv, ok := prop(wire, "headers").Export().([]any); ok {
		for _, item := range hv {
			pair, ok := item.([]any)
			if !ok || len(pair) != 2 {
				continue
			}
			name, _ := pair[0].(string)
			value, _ := pair[1].(string)
			name = strings.TrimSpace(name)
			if name == "" || skippedRequestHeaders[http.CanonicalHeaderKey(name)] {
				continue
			}
			req.Header.Set(name, value)
		}
	}

	resp, err := p.client.Do(req)
	if err != nil {
		if timedOut() {
			return nil, &requestError{msg: fmt.Sprintf("timeout of %dms exceeded", int64(timeoutMs)), code: "ECONNABORTED"}
		}
		return nil, &requestError{msg: err.Error(), code: "ERR_NETWORK"}
	}
	defer resp.Body.Close()
	tooLarge := &requestError{msg: fmt.Sprintf("响应体超过 %d MiB", p.opts.maxBody>>20), code: "ERR_RESPONSE_TOO_LARGE"}
	if resp.ContentLength > p.opts.maxBody {
		return nil, tooLarge
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, p.opts.maxBody+1))
	if err != nil {
		if timedOut() {
			return nil, &requestError{msg: fmt.Sprintf("timeout of %dms exceeded", int64(timeoutMs)), code: "ECONNABORTED"}
		}
		return nil, &requestError{msg: err.Error(), code: "ERR_NETWORK"}
	}
	if int64(len(data)) > p.opts.maxBody {
		return nil, tooLarge
	}

	vm := p.vm
	headers := vm.NewObject()
	for k, vs := range resp.Header {
		lk := strings.ToLower(k)
		if lk == "set-cookie" {
			items := make([]any, len(vs))
			for i, v := range vs {
				items[i] = v
			}
			_ = headers.Set(lk, vm.NewArray(items...))
			continue
		}
		_ = headers.Set(lk, strings.Join(vs, ", "))
	}
	out := vm.NewObject()
	_ = out.Set("status", resp.StatusCode)
	_ = out.Set("statusText", strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode))))
	_ = out.Set("headers", headers)
	_ = out.Set("body", string(data))
	return out, nil
}

// prop reads a property of an object built by the prelude, never nil.
func prop(o *goja.Object, name string) goja.Value {
	if v := o.Get(name); v != nil {
		return v
	}
	return goja.Undefined()
}

// requestURL parses and normalizes a request URL built by the axios shell.
func requestURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return nil, &requestError{msg: "无效的请求地址：" + clip(raw, 200), code: "ERR_INVALID_URL"}
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, &requestError{msg: "只支持 http(s) 请求：" + clip(raw, 200), code: "ERR_INVALID_URL"}
	}
	u.Fragment, u.RawFragment = "", ""
	u.RawQuery = escapeQuery(u.RawQuery)
	return u, nil
}

// escapeQuery percent-encodes bytes that may not appear raw in a query
// (spaces, non-ASCII, quotes...), leaving existing escapes alone, the way
// browsers and Node do for hand-built URLs.
func escapeQuery(q string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(q); i++ {
		c := q[i]
		if c <= 0x20 || c >= 0x7f || strings.IndexByte("\"<>\\^`{|}", c) >= 0 {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&15])
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}

// checkHost applies the plugin's hosts allowlist (host or any subdomain). It
// also runs on every redirect through netguard.ClientOptions.Check.
func (p *instance) checkHost(u *url.URL) error {
	if !p.restricted {
		return nil
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	isIP := net.ParseIP(host) != nil
	for _, h := range p.hosts {
		if host == h || !isIP && strings.HasSuffix(host, "."+h) {
			return nil
		}
	}
	return fmt.Errorf("%w：%s", errHostNotAllowed, host)
}

// normalizeHost turns a hosts entry ("example.com", "*.example.com",
// "https://api.example.com/", "example.com:443") into a bare lower-case host.
func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSpace(h))
	if strings.Contains(h, "://") {
		u, err := url.Parse(h)
		if err != nil {
			return ""
		}
		h = u.Hostname()
	} else if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	h = strings.TrimPrefix(h, "*.")
	h = strings.Trim(h, ".[]")
	if h == "" || strings.ContainsAny(h, "/*?#@ \\") {
		return ""
	}
	return h
}
