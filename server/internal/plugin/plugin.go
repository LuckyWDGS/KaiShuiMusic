// Package plugin runs user-installed MusicFree-style JavaScript source plugins
// (spec §11) in goja and exposes them as provider.Provider values.
//
// Each plugin gets its own VM. Calls into a VM are serialized, bounded in time
// (the VM is interrupted and in-flight HTTP requests are cancelled), and the
// only way out of the sandbox is the host's axios implementation, which sends
// every request through netguard and the plugin's optional hosts allowlist.
package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
	"github.com/dlclark/regexp2/v2"
	"github.com/dop251/goja"
)

// regexMatchTimeout bounds one regular-expression match. goja runs patterns
// that need backtracking (lookaround, backreferences) in regexp2, whose default
// timeout is effectively infinite, and native built-ins do not observe
// vm.Interrupt: without a bound, /^(?=a)(a+)+$/ on a short string runs for
// hours. A match that times out throws a catchable JS RangeError. It is kept
// below stuckGrace so a regex alone never marks a plugin as stuck.
const regexMatchTimeout = 2 * time.Second

func init() {
	// Process-wide: goja copies it into every regexp2 pattern it compiles. No
	// other package in the server uses regexp2.
	regexp2.DefaultMatchTimeout = regexMatchTimeout
}

const (
	// ExtItem is the provider.Track.Ext key that holds the plugin's original
	// MusicItem as JSON. It is handed back to the plugin on later calls.
	ExtItem = "item"
	// MaxCodeSize is the largest plugin source accepted, in bytes.
	MaxCodeSize = 2 << 20

	maxItemJSON    = 16 << 10
	maxCallStack   = 1024
	maxSearchItems = 500
	maxResultJSON  = 32 << 20
	maxLogLine     = 500
	maxLogsPerCall = 200
	maxRedirects   = 5
)

// options are the knobs the manager passes to every plugin. Tests shorten the
// timeouts and replace the guard to reach httptest servers.
type options struct {
	guard       *netguard.Guard
	loadTimeout time.Duration
	callTimeout time.Duration
	// stuckGrace is how long a load or call may keep running after its deadline
	// (the VM has been interrupted) before the plugin is marked broken and the
	// caller stops waiting for it.
	stuckGrace time.Duration
	// loadSlack is added to loadTimeout + stuckGrace to bound a whole load
	// (Install and LoadAll alike, see runBounded); it covers reading the
	// files, waiting for a compile slot and compiling the source.
	loadSlack time.Duration
	// compileSlots overrides the process-wide compile semaphore (tests).
	compileSlots chan struct{}
	// maxCompileCost overrides defaultMaxCompileCost when positive (tests).
	maxCompileCost int
	// maxCompileDepth overrides defaultMaxCompileDepth when positive (tests).
	maxCompileDepth int
	fetchTimeout    time.Duration
	maxRequests     int
	maxBody         int64
	appVersion      string
	logf            func(format string, args ...any)
	now             func() time.Time
}

func defaultOptions() options {
	return options{
		guard:        netguard.New(),
		loadTimeout:  3 * time.Second,
		callTimeout:  10 * time.Second,
		stuckGrace:   defaultStuckGrace,
		loadSlack:    2 * time.Second,
		fetchTimeout: 20 * time.Second,
		maxRequests:  20,
		maxBody:      8 << 20,
		appVersion:   "dev",
		logf:         log.Printf,
		now:          time.Now,
	}
}

// helpers are prelude functions captured before the plugin's code runs.
type helpers struct {
	require   goja.Value
	describe  goja.Callable
	stringify goja.Callable
	parse     goja.Callable
	message   goja.Callable
}

// instance is one loaded plugin with its VM.
type instance struct {
	// lock serializes VM access; a channel so that waiting honours ctx.
	lock chan struct{}
	vm   *goja.Runtime
	opts options
	h    helpers

	id          string
	logID       string
	platform    string // module.exports.platform, trimmed
	info        provider.Info
	description string
	restricted  bool     // hosts was declared
	hosts       []string // normalized allowlist when restricted
	client      *http.Client

	self     goja.Value
	fnSearch goja.Callable
	fnStream goja.Callable
	fnLyric  goja.Callable

	// Valid only while lock is held.
	callCtx  context.Context
	requests int
	logs     int

	// broken is set when the engine panicked or a call did not stop after its
	// deadline; every later call fails with it without waiting for the lock.
	// It is read and written without the lock: a stuck call keeps holding it.
	broken atomic.Pointer[brokenState]
}

type brokenState struct{ err error }

// brokenErr returns why the plugin can no longer be used, or nil.
func (p *instance) brokenErr() error {
	if b := p.broken.Load(); b != nil {
		return b.err
	}
	return nil
}

// markBroken records err as the reason the plugin is unusable; the first
// reason wins. It returns the recorded reason.
func (p *instance) markBroken(err error) error {
	p.broken.CompareAndSwap(nil, &brokenState{err: err})
	return p.brokenErr()
}

// metaJSON is what the prelude's describe() reports about module.exports.
type metaJSON struct {
	Platform    *string         `json:"platform"`
	Version     string          `json:"version"`
	Author      string          `json:"author"`
	SrcURL      string          `json:"srcUrl"`
	Description string          `json:"description"`
	Hosts       json.RawMessage `json:"hosts"`
	// SearchTypes is supportedSearchType; nil when it was not declared as an array.
	SearchTypes []string `json:"searchTypes"`
}

// searchesMusic reports whether a declared supportedSearchType list includes
// "music". An undeclared list (nil) means the plugin's search handles music.
func searchesMusic(types []string) bool {
	if types == nil {
		return true
	}
	for _, t := range types {
		if strings.ToLower(strings.TrimSpace(t)) == string(provider.SearchMusic) {
			return true
		}
	}
	return false
}

var (
	errPending = errors.New("插件返回的 Promise 没有完成（插件运行时不提供 setTimeout 等定时器）")
	errBusy    = errors.New("插件正忙，请稍后再试")
)

// timeoutError reports a load or call that ran out of time.
type timeoutError struct {
	what string
	d    time.Duration
}

func (e *timeoutError) Error() string { return fmt.Sprintf("%s超时（%s）", e.what, e.d) }
func (e *timeoutError) Unwrap() error { return context.DeadlineExceeded }
func (e *timeoutError) Timeout() bool { return true }

// load compiles and runs a plugin's source and validates its exports.
// logID labels console output until the plugin's own ID is known.
func load(ctx context.Context, code string, opts options, logID string) (*instance, error) {
	code = strings.TrimPrefix(code, "\uFEFF")
	switch {
	case len(code) > MaxCodeSize:
		return nil, fmt.Errorf("插件代码超过 %d MiB", MaxCodeSize>>20)
	case strings.TrimSpace(code) == "":
		return nil, errors.New("插件代码为空")
	case !utf8.ValidString(code):
		return nil, errors.New("插件代码不是 UTF-8 文本")
	}
	prg, err := compileModule(ctx, code, opts)
	if err != nil {
		if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
			// Timed out or cancelled while waiting for a compile slot.
			return nil, fmt.Errorf("加载插件失败：%w", interruptedError(ctx, "插件加载", opts.loadTimeout))
		}
		return nil, err
	}
	if logID == "" {
		logID = "?"
	}
	p := &instance{lock: make(chan struct{}, 1), vm: goja.New(), opts: opts, logID: logID}
	p.vm.SetMaxCallStackSize(maxCallStack)

	var meta metaJSON
	err = p.protect(ctx, opts.loadTimeout, "插件加载", func() error { return p.init(prg, &meta) })
	if err != nil {
		return nil, fmt.Errorf("加载插件失败：%w", err)
	}
	if meta.Platform == nil || strings.TrimSpace(*meta.Platform) == "" {
		return nil, errors.New("加载插件失败：platform 必须是非空字符串")
	}
	if p.fnSearch == nil && p.fnStream == nil {
		return nil, errors.New("加载插件失败：search 与 getMediaSource 至少要导出一个函数")
	}
	// 声明了 supportedSearchType 却不含 "music" 的插件不做单曲搜索（MusicFree 协议），
	// 不能加入歌曲搜索和自动换源；本阶段只用 music，它的 search 就不再使用。
	if p.fnSearch != nil && !searchesMusic(meta.SearchTypes) {
		p.fnSearch = nil
		if p.fnStream == nil {
			return nil, errors.New("加载插件失败：插件不支持单曲搜索（supportedSearchType 不含 music）且未导出 getMediaSource")
		}
	}
	if string(meta.Hosts) == "false" {
		return nil, errors.New("加载插件失败：hosts 必须是字符串数组")
	}
	if len(meta.Hosts) > 0 && string(meta.Hosts) != "null" {
		var hosts []string
		if err := json.Unmarshal(meta.Hosts, &hosts); err != nil {
			return nil, errors.New("加载插件失败：hosts 必须是字符串数组")
		}
		p.restricted = true
		for _, h := range hosts {
			if h = normalizeHost(h); h != "" {
				p.hosts = append(p.hosts, h)
			}
		}
	}

	platform := strings.TrimSpace(*meta.Platform)
	p.platform = platform
	p.id = IDFor(platform)
	p.logID = p.id
	p.description = clip(strings.TrimSpace(meta.Description), 1000)
	p.info = provider.Info{
		ID:       p.id,
		Name:     clip(platform, 100),
		Version:  clip(strings.TrimSpace(meta.Version), 50),
		Author:   clip(strings.TrimSpace(meta.Author), 100),
		Homepage: homepage(meta.SrcURL),
		Kind:     "plugin",
	}
	if p.fnSearch != nil {
		p.info.Capabilities = append(p.info.Capabilities, provider.CapSearch)
	}
	if p.fnStream != nil {
		p.info.Capabilities = append(p.info.Capabilities, provider.CapStream)
	}
	if p.fnLyric != nil {
		p.info.Capabilities = append(p.info.Capabilities, provider.CapLyric)
	}
	p.client = opts.guard.Client(netguard.ClientOptions{MaxRedirects: maxRedirects, Check: p.checkHost})
	return p, nil
}

// init runs on the VM under protect: prelude, module code, then describe().
func (p *instance) init(prg *goja.Program, meta *metaJSON) error {
	vm := p.vm
	pv, err := vm.RunProgram(preludeProgram)
	if err != nil {
		return p.scriptError(err)
	}
	setup, ok := goja.AssertFunction(pv)
	if !ok {
		return errors.New("插件运行时初始化失败")
	}
	hv, err := setup(goja.Undefined(), vm.ToValue(p.nativeHTTP), vm.ToValue(p.nativeLog), vm.ToValue(p.opts.appVersion))
	if err != nil {
		return p.scriptError(err)
	}
	ho, ok := hv.(*goja.Object)
	if !ok {
		return errors.New("插件运行时初始化失败")
	}
	p.h.require = prop(ho, "require")
	p.h.describe, _ = goja.AssertFunction(prop(ho, "describe"))
	p.h.stringify, _ = goja.AssertFunction(prop(ho, "stringify"))
	p.h.parse, _ = goja.AssertFunction(prop(ho, "parse"))
	p.h.message, _ = goja.AssertFunction(prop(ho, "message"))
	if p.h.describe == nil || p.h.stringify == nil || p.h.parse == nil || p.h.message == nil {
		return errors.New("插件运行时初始化失败")
	}

	wrapper, err := vm.RunProgram(prg)
	if err != nil {
		return p.scriptError(err)
	}
	moduleFn, ok := goja.AssertFunction(wrapper)
	if !ok {
		return errors.New("插件脚本不是有效的 CommonJS 模块")
	}
	module := vm.NewObject()
	exports := vm.NewObject()
	if err := module.Set("exports", exports); err != nil {
		return err
	}
	if _, err := moduleFn(exports, exports, p.h.require, module, vm.ToValue("index.js"), vm.ToValue(".")); err != nil {
		return p.scriptError(err)
	}
	dv, err := p.h.describe(goja.Undefined(), module)
	if err != nil {
		return p.scriptError(err)
	}
	do, ok := dv.(*goja.Object)
	if !ok {
		return errors.New("插件没有导出对象（module.exports）")
	}
	if err := json.Unmarshal([]byte(prop(do, "meta").String()), meta); err != nil {
		return fmt.Errorf("读取插件导出字段失败：%v", err)
	}
	p.self = prop(do, "self")
	p.fnSearch, _ = goja.AssertFunction(prop(do, "search"))
	p.fnStream, _ = goja.AssertFunction(prop(do, "getMediaSource"))
	p.fnLyric, _ = goja.AssertFunction(prop(do, "getLyric"))
	return nil
}

// defaultStuckGrace is used when options.stuckGrace is unset.
const defaultStuckGrace = 3 * time.Second

// protect runs f with exclusive access to the VM and a deadline. When the
// deadline passes (or ctx is cancelled) the VM is interrupted and the
// in-flight HTTP request, which uses the same context, is cancelled. Go panics
// from the engine are turned into errors and mark the plugin broken.
//
// The interrupt is only observed between JS instructions, so f runs on its own
// goroutine: if it is still inside a native built-in stuckGrace after the
// deadline, protect stops waiting, marks the plugin broken and returns. That
// goroutine keeps owning the VM and the lock until f really returns; later
// calls fail at once with the broken error instead of queueing behind it.
func (p *instance) protect(parent context.Context, timeout time.Duration, what string, f func() error) error {
	if err := p.brokenErr(); err != nil {
		return err
	}
	wait := time.NewTimer(timeout)
	select {
	case p.lock <- struct{}{}:
		wait.Stop()
	case <-parent.Done():
		wait.Stop()
		return parent.Err()
	case <-wait.C:
		if err := p.brokenErr(); err != nil {
			return err
		}
		return errBusy
	}
	if err := p.brokenErr(); err != nil {
		<-p.lock
		return err
	}
	if err := parent.Err(); err != nil {
		// The select picks at random when the lock and parent.Done are both
		// ready; a call that is already cancelled must not start.
		<-p.lock
		return err
	}

	limit := timeout
	if dl, ok := parent.Deadline(); ok && time.Until(dl) < limit {
		limit = max(time.Until(dl).Round(time.Millisecond), 0)
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	fired := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		defer close(fired)
		p.vm.Interrupt(context.Cause(ctx))
	})
	p.callCtx, p.requests, p.logs = ctx, 0, 0

	done := make(chan error, 1)
	go func() {
		var err error
		defer func() {
			if r := recover(); r != nil {
				err = p.markBroken(fmt.Errorf("插件运行时异常，请重新加载插件：%v", r))
			}
			// The interrupt must not outlive this call: if the AfterFunc has
			// started, wait until it has finished before clearing the flag.
			if !stop() {
				<-fired
			}
			p.vm.ClearInterrupt()
			p.callCtx = nil
			<-p.lock
			done <- err
		}()
		err = f()
	}()

	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		grace := p.opts.stuckGrace
		if grace <= 0 {
			grace = defaultStuckGrace
		}
		stuck := time.NewTimer(grace)
		select {
		case err = <-done:
			stuck.Stop()
		case <-stuck.C:
			p.markBroken(fmt.Errorf("%s超时后仍未停止，插件已停用，请重新安装插件或重启应用", what))
			p.opts.logf("[plugin %s] %s超时 %s 后仍未停止，已停用该插件", p.logID, what, grace)
			return interruptedError(parent, what, limit)
		}
	}
	if broken := p.brokenErr(); broken != nil && err == broken {
		return err // the engine panicked: report that, not the deadline
	}
	if err != nil && ctx.Err() != nil {
		return interruptedError(parent, what, limit)
	}
	return err
}

// interruptedError describes a load or call that was stopped at its deadline
// or because the caller cancelled it.
func interruptedError(parent context.Context, what string, limit time.Duration) error {
	if perr := parent.Err(); perr != nil && !errors.Is(perr, context.DeadlineExceeded) {
		return fmt.Errorf("%s已取消：%w", what, perr)
	}
	return &timeoutError{what: what, d: limit}
}

// scriptError turns an error returned by goja into a plain error carrying the
// script's message. Interrupts are mapped to timeouts by protect.
func (p *instance) scriptError(err error) error {
	switch e := err.(type) {
	case *goja.InterruptedError:
		return errors.New("插件被中断")
	case *goja.StackOverflowError:
		return fmt.Errorf("插件调用栈超过 %d 层", maxCallStack)
	case *goja.Exception:
		return errors.New(p.messageOf(e.Value(), exceptionFallback(e)))
	}
	return err
}

// exceptionFallback is the message used for e when the guarded prelude helper
// cannot describe its value. Exception.Error converts the value to a string
// from Go, outside any goja entry point: for an object that runs the plugin's
// own toString/valueOf, whose exceptions and interrupts would escape as Go
// panics and mark the plugin broken. It is therefore only used for primitives.
func exceptionFallback(e *goja.Exception) string {
	if _, isObject := e.Value().(*goja.Object); isObject {
		return ""
	}
	return e.Error()
}

// messageOf extracts an error message from a thrown or rejected JS value.
// Only a primitive string result is used: converting an object from Go would
// run the plugin's toString outside any goja entry point (see exceptionFallback).
func (p *instance) messageOf(v goja.Value, fallback string) string {
	if p.h.message != nil && v != nil {
		if m, err := p.h.message(goja.Undefined(), v); err == nil {
			if s, ok := m.(goja.String); ok && s.Length() > 0 {
				return clip(s.String(), 1000)
			}
		}
	}
	if fallback == "" {
		fallback = "未知错误"
	}
	return clip(fallback, 1000)
}

var promiseType = reflect.TypeOf((*goja.Promise)(nil))

// settle unwraps a Promise returned by a plugin function. Network requests are
// synchronous and the job queue is drained before the call returns, so a
// promise that is still pending can only be waiting for a timer.
func (p *instance) settle(v goja.Value) (goja.Value, error) {
	obj, ok := v.(*goja.Object)
	if !ok || obj.ExportType() != promiseType {
		return v, nil
	}
	pr, ok := obj.Export().(*goja.Promise)
	if !ok {
		return v, nil
	}
	switch pr.State() {
	case goja.PromiseStateFulfilled:
		return pr.Result(), nil
	case goja.PromiseStateRejected:
		return nil, errors.New(p.messageOf(pr.Result(), "Promise 被拒绝"))
	default:
		return nil, errPending
	}
}

// call invokes one exported function and returns its settled result as JSON.
// args runs on the VM under the same protection (it may parse JSON there).
func (p *instance) call(ctx context.Context, name string, fn goja.Callable, args func() ([]goja.Value, error)) (string, error) {
	var out string
	err := p.protect(ctx, p.opts.callTimeout, "插件调用", func() error {
		argv, err := args()
		if err != nil {
			return err
		}
		// The interrupt is delivered once. If it already fired while the
		// arguments were prepared, goja cleared it when it threw; the plugin
		// function would then run without any bound.
		if err := p.callCtx.Err(); err != nil {
			return err
		}
		v, err := fn(p.self, argv...)
		if err != nil {
			return p.scriptError(err)
		}
		if v, err = p.settle(v); err != nil {
			return err
		}
		s, err := p.h.stringify(goja.Undefined(), v)
		if err != nil {
			return fmt.Errorf("返回值无法转换为 JSON：%w", p.scriptError(err))
		}
		out = s.String()
		if len(out) > maxResultJSON {
			return errors.New("返回值过大")
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// itemValue builds the musicItem argument for track on the VM.
func (p *instance) itemValue(t provider.Track) (goja.Value, error) {
	raw, fromExt := itemJSON(t)
	v, err := p.h.parse(goja.Undefined(), p.vm.ToValue(raw))
	// Fall back to the rebuilt item only when the stored JSON itself was
	// rejected (a JS exception). An interrupt is not retried: goja clears the
	// interrupt flag when it throws, so running more JS would run unbounded.
	var ex *goja.Exception
	if err != nil && fromExt && errors.As(err, &ex) {
		v, err = p.h.parse(goja.Undefined(), p.vm.ToValue(rebuildItem(t)))
	}
	if err != nil {
		return nil, p.scriptError(err)
	}
	return v, nil
}

func (p *instance) search(ctx context.Context, query string, page int, typ provider.SearchType) (provider.SearchResult, error) {
	if p.fnSearch == nil || (typ != "" && typ != provider.SearchMusic) {
		return provider.SearchResult{}, provider.ErrUnsupported
	}
	if page < 1 {
		page = 1
	}
	raw, err := p.call(ctx, "search", p.fnSearch, func() ([]goja.Value, error) {
		return []goja.Value{p.vm.ToValue(query), p.vm.ToValue(page), p.vm.ToValue(string(provider.SearchMusic))}, nil
	})
	if err != nil {
		return provider.SearchResult{}, err
	}
	return parseSearch(p.id, raw)
}

func (p *instance) stream(ctx context.Context, t provider.Track, quality provider.Quality) (provider.Stream, error) {
	if p.fnStream == nil {
		return provider.Stream{}, provider.ErrUnsupported
	}
	if quality == "" {
		quality = provider.QualityStandard
	}
	raw, err := p.call(ctx, "getMediaSource", p.fnStream, func() ([]goja.Value, error) {
		item, err := p.itemValue(t)
		if err != nil {
			return nil, err
		}
		return []goja.Value{item, p.vm.ToValue(string(quality))}, nil
	})
	if err != nil {
		return provider.Stream{}, err
	}
	return parseStream(raw)
}

func (p *instance) lyric(ctx context.Context, t provider.Track) (provider.Lyric, error) {
	if p.fnLyric == nil {
		return provider.Lyric{}, provider.ErrUnsupported
	}
	raw, err := p.call(ctx, "getLyric", p.fnLyric, func() ([]goja.Value, error) {
		item, err := p.itemValue(t)
		if err != nil {
			return nil, err
		}
		return []goja.Value{item}, nil
	})
	if err != nil {
		return provider.Lyric{}, err
	}
	return parseLyric(raw)
}

// nativeLog backs console.*; it runs on the VM goroutine with lock held.
func (p *instance) nativeLog(call goja.FunctionCall) goja.Value {
	p.logs++
	switch {
	case p.logs == maxLogsPerCall+1:
		p.opts.logf("[plugin %s] 本次调用日志过多，其余已省略", p.logID)
		return goja.Undefined()
	case p.logs > maxLogsPerCall:
		return goja.Undefined()
	}
	level := call.Argument(0).String()
	msg := clip(oneLine(call.Argument(1).String()), maxLogLine)
	if level == "warn" || level == "error" {
		p.opts.logf("[plugin %s] %s: %s", p.logID, level, msg)
	} else {
		p.opts.logf("[plugin %s] %s", p.logID, msg)
	}
	return goja.Undefined()
}

// close releases idle connections. A call that is still running keeps working.
func (p *instance) close() {
	if p.client != nil {
		p.client.CloseIdleConnections()
	}
}

// providerValue returns a provider whose dynamic type implements exactly the
// capability interfaces the plugin exports, so Registry type assertions match.
func (p *instance) providerValue() provider.Provider {
	b := infoCap{p}
	s, t, l := p.fnSearch != nil, p.fnStream != nil, p.fnLyric != nil
	switch {
	case s && t && l:
		return provSTL{b, searchCap{p}, streamCap{p}, lyricCap{p}}
	case s && t:
		return provST{b, searchCap{p}, streamCap{p}}
	case s && l:
		return provSL{b, searchCap{p}, lyricCap{p}}
	case t && l:
		return provTL{b, streamCap{p}, lyricCap{p}}
	case s:
		return provS{b, searchCap{p}}
	case t:
		return provT{b, streamCap{p}}
	}
	return b
}

type infoCap struct{ p *instance }

func (c infoCap) Info() provider.Info {
	info := c.p.info
	info.Capabilities = append([]string{}, info.Capabilities...)
	return info
}

type searchCap struct{ p *instance }

func (c searchCap) Search(ctx context.Context, query string, page int, typ provider.SearchType) (provider.SearchResult, error) {
	return c.p.search(ctx, query, page, typ)
}

type streamCap struct{ p *instance }

func (c streamCap) Stream(ctx context.Context, t provider.Track, q provider.Quality) (provider.Stream, error) {
	return c.p.stream(ctx, t, q)
}

type lyricCap struct{ p *instance }

func (c lyricCap) Lyric(ctx context.Context, t provider.Track) (provider.Lyric, error) {
	return c.p.lyric(ctx, t)
}

type (
	provS struct {
		infoCap
		searchCap
	}
	provT struct {
		infoCap
		streamCap
	}
	provST struct {
		infoCap
		searchCap
		streamCap
	}
	provSL struct {
		infoCap
		searchCap
		lyricCap
	}
	provTL struct {
		infoCap
		streamCap
		lyricCap
	}
	provSTL struct {
		infoCap
		searchCap
		streamCap
		lyricCap
	}
)

// homepage keeps srcUrl only when it is an http(s) URL, so the UI never links
// to javascript: or file: addresses.
func homepage(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	return raw
}

// clip truncates s to at most n runes.
func clip(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "…"
}

// oneLine replaces control characters so a log entry stays on one line.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
}
