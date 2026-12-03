package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/netguard"
	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
)

const (
	codeFile     = "index.js"
	recordFile   = "plugin.json"
	loadWorkers  = 4
	maxOriginLen = 2048
	// crashMarker exists in a plugin's directory while its code is being
	// loaded from disk. Some inputs kill the whole process in ways recover()
	// cannot catch (a Go stack overflow inside a runtime compile, an
	// out-of-memory allocation; goja has no memory cap). Without the marker a
	// plugin that does this at load time would crash every startup, before the
	// user can reach Settings to remove it.
	crashMarker = ".loading"
)

// errCrashedLoad is listed for a plugin whose previous load did not finish.
const errCrashedLoad = "上次加载这个插件时程序意外退出或加载未完成，已跳过加载并停用，以免再次崩溃。重新启用会再次尝试加载。"

// ErrNotFound is returned for unknown (or malformed) plugin IDs.
var ErrNotFound = errors.New("插件不存在")

// Status describes an installed plugin (spec §11.7).
type Status struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Version      string   `json:"version,omitempty"`
	Author       string   `json:"author,omitempty"`
	Homepage     string   `json:"homepage,omitempty"`
	Description  string   `json:"description,omitempty"`
	Enabled      bool     `json:"enabled"`
	Capabilities []string `json:"capabilities"`
	Origin       string   `json:"origin,omitempty"`
	InstalledAt  int64    `json:"installed_at"`
	Error        string   `json:"error,omitempty"`
}

// record is plugin.json.
type record struct {
	Enabled bool `json:"enabled"`
	// Platform is the installed plugin's platform name. IDs are slugs that
	// drop non-ASCII characters ("猫耳FM" and "蜻蜓FM" are both plugin-fm), so
	// Install compares platforms to tell an upgrade from a collision even when
	// the installed code no longer loads.
	Platform    string `json:"platform,omitempty"`
	Origin      string `json:"origin"`
	InstalledAt int64  `json:"installed_at"`
}

type entry struct {
	id       string
	name     string    // shown when inst is nil but the platform is known
	inst     *instance // nil when loading failed
	rec      record
	recKnown bool // false when plugin.json was unreadable
	err      string
}

// platform returns the installed plugin's platform name, or "" when unknown.
func (e *entry) platform() string {
	if e.inst != nil {
		return e.inst.platform
	}
	return e.rec.Platform
}

func (e *entry) status() Status {
	s := Status{
		ID:           e.id,
		Name:         e.id,
		Enabled:      e.rec.Enabled,
		Capabilities: []string{},
		Origin:       e.rec.Origin,
		InstalledAt:  e.rec.InstalledAt,
		Error:        e.err,
	}
	if e.name != "" {
		s.Name = e.name
	}
	if e.inst != nil {
		info := e.inst.info
		s.Name = info.Name
		s.Version = info.Version
		s.Author = info.Author
		s.Homepage = info.Homepage
		s.Description = e.inst.description
		s.Capabilities = append(s.Capabilities, info.Capabilities...)
		if err := e.inst.brokenErr(); err != nil && s.Error == "" {
			// 运行时异常或调用超时后仍未停止：插件已不可用，需要重新加载。
			s.Error = err.Error()
		}
	}
	return s
}

// Manager installs, persists and loads plugins, and keeps the registry in sync:
// a plugin is registered exactly when it is enabled and loaded successfully.
//
// Storage layout (spec §11.6): <dir>/<id>/index.js and <dir>/<id>/plugin.json.
type Manager struct {
	dir      string
	registry *provider.Registry

	mu      sync.Mutex
	opts    options
	entries map[string]*entry
	// loadOne loads one plugin directory during LoadAll; tests replace it.
	loadOne func(ctx context.Context, id string, opts options) *entry
}

// NewManager returns a manager storing plugins under dir. registry may be nil.
func NewManager(dir string, registry *provider.Registry) *Manager {
	m := &Manager{dir: dir, registry: registry, opts: defaultOptions(), entries: map[string]*entry{}}
	m.loadOne = m.loadEntry
	return m
}

// SetAppVersion sets env.appVersion for plugins loaded afterwards; call it
// before LoadAll.
func (m *Manager) SetAppVersion(v string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.opts.appVersion = v
}

// LoadAll (re)loads every plugin found on disk. Plugins that fail to load are
// listed with Error and not registered. It only fails when dir is unreadable.
func (m *Manager) LoadAll() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	dirents, err := os.ReadDir(m.dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	var ids []string
	for _, d := range dirents {
		if d.IsDir() && validID(d.Name()) {
			ids = append(ids, d.Name())
		}
	}

	loaded := make([]*entry, len(ids))
	var wg sync.WaitGroup
	sem := make(chan struct{}, loadWorkers)
	for i, id := range ids {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			loaded[i] = m.loadBounded(id, m.opts)
		}()
	}
	wg.Wait()

	for id, e := range m.entries {
		m.unregister(id)
		if e.inst != nil {
			e.inst.close()
		}
	}
	m.entries = make(map[string]*entry, len(loaded))
	for _, e := range loaded {
		m.entries[e.id] = e
		if e.err != "" {
			m.opts.logf("[plugin %s] 加载失败：%s", e.id, e.err)
		}
		m.sync(e)
	}
	return nil
}

// errLoadTimeout is recorded for a plugin whose load did not finish in time.
const errLoadTimeout = "加载插件失败：加载超时"

var errLoadTimedOut = errors.New(errLoadTimeout)

// loadBound is how long one whole load may take: protect already returns by
// loadTimeout + stuckGrace, and loadSlack covers reading the files, waiting
// for a compile slot and compiling the source.
func loadBound(opts options) time.Duration {
	grace := opts.stuckGrace
	if grace <= 0 {
		grace = defaultStuckGrace
	}
	return opts.loadTimeout + grace + max(opts.loadSlack, 0)
}

// runBounded runs f on its own goroutine and stops waiting for it when
// loadBound(opts) passes (errLoadTimedOut) or ctx ends; either way f's context
// is cancelled at that moment. Compiling and some built-ins are native code
// that observes neither the context nor vm.Interrupt, so this is what keeps
// startup and install requests bounded. LoadAll and Install use the same
// bound, so Install never keeps a plugin that every startup would reject as
// timed out. An abandoned f keeps running until it returns (a compile holds
// one of the few compile slots meanwhile); its result is then passed to
// discard.
//
// The timer below is the only deadline. f's context deliberately carries none:
// with the same deadline on both, f could notice it first (say while waiting
// for a compile slot) and return its own timeout error before the timer fired,
// so the outcome of a timed-out load depended on scheduling.
func runBounded[T any](ctx context.Context, opts options, f func(context.Context) T, discard func(T)) (T, error) {
	bound := loadBound(opts)
	work, cancel := context.WithCancel(ctx)
	ch := make(chan T, 1)
	go func() { ch <- f(work) }()
	timer := time.NewTimer(bound)
	defer timer.Stop()
	var err error
	select {
	case v := <-ch:
		cancel()
		return v, nil
	case <-timer.C:
		err = errLoadTimedOut
	case <-ctx.Done():
		err = fmt.Errorf("加载插件失败：%w", interruptedError(ctx, "插件加载", bound))
	}
	cancel()
	go func() { discard(<-ch) }()
	var zero T
	return zero, err
}

// loadBounded runs loadOne under runBounded, so one plugin can never hold up
// startup: app.Start calls LoadAll before it starts listening. A plugin that
// runs out of time is listed with errLoadTimeout and its saved record.
func (m *Manager) loadBounded(id string, opts options) *entry {
	e, err := runBounded(context.Background(), opts, func(ctx context.Context) *entry {
		return m.loadOne(ctx, id, opts)
	}, func(e *entry) {
		if e != nil && e.inst != nil {
			e.inst.close()
		}
	})
	if err == nil {
		return e
	}
	e = &entry{id: id, err: errLoadTimeout}
	if rec, found, err := readRecord(filepath.Join(m.dir, id)); err == nil {
		e.rec, e.recKnown = record{Enabled: true}, true
		if found {
			e.rec = rec
		}
	}
	return e
}

// loadEntry reads and loads one plugin directory.
func (m *Manager) loadEntry(ctx context.Context, id string, opts options) *entry {
	e := &entry{id: id, rec: record{Enabled: true}}
	dir := filepath.Join(m.dir, id)
	cleanTemp(dir)
	rec, found, err := readRecord(dir)
	if err != nil {
		e.rec = record{}
		e.err = err.Error()
		return e
	}
	e.recKnown = true
	if found {
		e.rec = rec
	}
	code, info, err := readCode(filepath.Join(dir, codeFile))
	if err != nil {
		e.err = err.Error()
		return e
	}
	if e.rec.InstalledAt == 0 && info != nil {
		e.rec.InstalledAt = info.ModTime().Unix()
	}
	marker := filepath.Join(dir, crashMarker)
	if _, err := os.Lstat(marker); err == nil {
		// The last load of this code never returned: skip it, and show it
		// disabled so that enabling it is the explicit retry (SetEnabled).
		// The marker stays until then, so every startup keeps skipping it.
		e.name = e.rec.Platform
		e.rec.Enabled = false
		e.err = errCrashedLoad
		return e
	}
	if err := os.WriteFile(marker, nil, 0o644); err == nil {
		// Removed when the load returns, including an abandoned (timed out)
		// load that finishes later; a load still running at exit leaves it.
		defer os.Remove(marker)
	}
	inst, err := load(ctx, code, opts, id)
	if err != nil {
		e.err = err.Error()
		return e
	}
	if inst.id != id {
		inst.close()
		e.name = inst.info.Name
		e.err = fmt.Sprintf("插件 ID（%s）与目录名不一致", inst.id)
		return e
	}
	if e.rec.Platform == "" {
		// plugin.json written before the platform was recorded: the next
		// write (enable/disable) saves it.
		e.rec.Platform = inst.platform
	}
	e.inst = inst
	return e
}

// List returns every installed plugin sorted by name.
func (m *Manager) List() []Status {
	m.mu.Lock()
	out := make([]Status, 0, len(m.entries))
	for _, e := range m.entries {
		out = append(out, e.status())
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Get returns the status of one plugin.
func (m *Manager) Get(id string) (Status, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok {
		return Status{}, false
	}
	return e.status(), true
}

// Install validates and stores a plugin. Installing a platform that is already
// installed upgrades it and keeps its enabled flag; a different platform whose
// ID collides with an installed plugin is refused. The load is bounded like
// LoadAll's (runBounded) and stops when ctx ends; nothing is written unless it
// succeeds.
func (m *Manager) Install(ctx context.Context, code, origin string) (Status, error) {
	if len(code) > MaxCodeSize {
		return Status{}, fmt.Errorf("插件代码超过 %d MiB", MaxCodeSize>>20)
	}
	m.mu.Lock()
	opts := m.opts
	m.mu.Unlock()
	type loaded struct {
		inst *instance
		err  error
	}
	res, err := runBounded(ctx, opts, func(ctx context.Context) loaded {
		inst, err := load(ctx, code, opts, "")
		return loaded{inst, err}
	}, func(res loaded) {
		if res.inst != nil {
			res.inst.close()
		}
	})
	if err == nil {
		err = res.err
	}
	if err != nil {
		return Status{}, err
	}
	inst := res.inst
	id := inst.id
	dir, err := m.pluginDir(id)
	if err != nil {
		inst.close()
		return Status{}, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	rec := record{Enabled: true, Platform: inst.platform, Origin: clip(strings.TrimSpace(origin), maxOriginLen), InstalledAt: m.opts.now().Unix()}
	installed := ""
	if old, ok := m.entries[id]; ok {
		installed = old.platform()
		if old.recKnown {
			rec.Enabled = old.rec.Enabled
		}
	} else if prev, found, err := readRecord(dir); err == nil && found {
		installed = prev.Platform
		rec.Enabled = prev.Enabled
	}
	if installed != "" && installed != inst.platform {
		inst.close()
		return Status{}, fmt.Errorf("已安装的插件“%s”与“%s”的插件 ID 相同（%s），不能同时安装；如需替换，请先删除已安装的插件",
			clip(installed, 100), clip(inst.platform, 100), id)
	}
	recJSON, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		inst.close()
		return Status{}, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		inst.close()
		return Status{}, fmt.Errorf("保存插件失败：%w", err)
	}
	if err := writeAtomic(filepath.Join(dir, codeFile), []byte(code)); err != nil {
		inst.close()
		return Status{}, fmt.Errorf("保存插件失败：%w", err)
	}
	if err := writeAtomic(filepath.Join(dir, recordFile), recJSON); err != nil {
		inst.close()
		return Status{}, fmt.Errorf("保存插件失败：%w", err)
	}
	// The new code just loaded fine; a crash marker left by the old code no
	// longer applies.
	_ = os.Remove(filepath.Join(dir, crashMarker))
	if old, ok := m.entries[id]; ok && old.inst != nil {
		old.inst.close()
	}
	e := &entry{id: id, inst: inst, rec: rec, recKnown: true}
	m.entries[id] = e
	m.sync(e)
	return e.status(), nil
}

// InstallFromURL downloads a plugin (http(s) only, through netguard, at most
// MaxCodeSize bytes) and installs it with the URL as origin.
func (m *Manager) InstallFromURL(ctx context.Context, rawURL string) (Status, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return Status{}, errors.New("插件地址必须是 http(s) URL")
	}
	m.mu.Lock()
	guard, timeout := m.opts.guard, m.opts.fetchTimeout
	m.mu.Unlock()
	if err := guard.CheckURL(ctx, u); err != nil {
		return Status{}, fmt.Errorf("不允许访问插件地址：%w", err)
	}
	code, err := fetchCode(ctx, guard, u, timeout)
	if err != nil {
		return Status{}, err
	}
	return m.Install(ctx, code, u.String())
}

func fetchCode(ctx context.Context, guard *netguard.Guard, u *url.URL, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	client := guard.Client(netguard.ClientOptions{MaxRedirects: maxRedirects})
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("下载插件失败：%w", err)
	}
	req.Header.Set("Accept", "application/javascript, text/javascript, text/plain, */*")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("下载插件失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", fmt.Errorf("下载插件失败：HTTP %d", resp.StatusCode)
	}
	tooLarge := fmt.Errorf("插件代码超过 %d MiB", MaxCodeSize>>20)
	if resp.ContentLength > MaxCodeSize {
		return "", tooLarge
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxCodeSize+1))
	if err != nil {
		return "", fmt.Errorf("下载插件失败：%w", err)
	}
	if len(body) > MaxCodeSize {
		return "", tooLarge
	}
	return string(body), nil
}

// Remove unregisters a plugin and deletes its directory.
func (m *Manager) Remove(id string) error {
	dir, err := m.pluginDir(id)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok {
		return fmt.Errorf("%w：%s", ErrNotFound, id)
	}
	m.unregister(id)
	if e.inst != nil {
		e.inst.close()
	}
	delete(m.entries, id)
	if err := os.RemoveAll(dir); err != nil {
		return fmt.Errorf("删除插件文件失败：%w", err)
	}
	return nil
}

// SetEnabled persists the enabled flag and (un)registers the plugin. Enabling
// a plugin that is not loaded (it failed, timed out or was skipped after a
// crash, see crashMarker) loads it from disk again.
func (m *Manager) SetEnabled(id string, enabled bool) (Status, error) {
	dir, err := m.pluginDir(id)
	if err != nil {
		return Status{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[id]
	if !ok {
		return Status{}, fmt.Errorf("%w：%s", ErrNotFound, id)
	}
	rec := e.rec
	rec.Enabled = enabled
	if rec.InstalledAt == 0 {
		rec.InstalledAt = m.opts.now().Unix()
	}
	recJSON, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return Status{}, err
	}
	if err := writeAtomic(filepath.Join(dir, recordFile), recJSON); err != nil {
		return Status{}, fmt.Errorf("保存插件状态失败：%w", err)
	}
	if enabled && e.inst == nil {
		// Explicit retry: clear a crash marker so the load runs (and sets a
		// fresh one), then keep the record just written.
		_ = os.Remove(filepath.Join(dir, crashMarker))
		e = m.loadBounded(id, m.opts)
		m.entries[id] = e
	}
	e.rec, e.recKnown = rec, true
	m.sync(e)
	return e.status(), nil
}

// sync registers e when it is enabled and loaded, and unregisters it otherwise.
func (m *Manager) sync(e *entry) {
	if m.registry == nil {
		return
	}
	if e.rec.Enabled && e.inst != nil && e.err == "" {
		_ = m.registry.Put(e.inst.providerValue())
		return
	}
	m.registry.Remove(e.id)
}

func (m *Manager) unregister(id string) {
	if m.registry != nil {
		m.registry.Remove(id)
	}
}

// pluginDir maps an ID to its directory, rejecting anything that is not a
// well-formed plugin ID (and therefore could escape dir).
func (m *Manager) pluginDir(id string) (string, error) {
	if !validID(id) {
		return "", fmt.Errorf("%w：%s", ErrNotFound, clip(id, 64))
	}
	root := filepath.Clean(m.dir)
	dir := filepath.Join(root, id)
	if filepath.Dir(dir) != root {
		return "", fmt.Errorf("%w：%s", ErrNotFound, id)
	}
	return dir, nil
}

func readRecord(dir string) (record, bool, error) {
	b, err := os.ReadFile(filepath.Join(dir, recordFile))
	if errors.Is(err, fs.ErrNotExist) {
		return record{}, false, nil
	}
	if err != nil {
		return record{}, false, fmt.Errorf("读取 plugin.json 失败：%w", err)
	}
	var rec record
	if err := json.Unmarshal(b, &rec); err != nil {
		return record{}, false, fmt.Errorf("plugin.json 已损坏：%v", err)
	}
	return rec, true, nil
}

func readCode(path string) (string, fs.FileInfo, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, errors.New("缺少 index.js")
		}
		return "", nil, fmt.Errorf("读取 index.js 失败：%w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", nil, fmt.Errorf("读取 index.js 失败：%w", err)
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxCodeSize+1))
	if err != nil {
		return "", nil, fmt.Errorf("读取 index.js 失败：%w", err)
	}
	if len(b) > MaxCodeSize {
		return "", nil, fmt.Errorf("插件代码超过 %d MiB", MaxCodeSize>>20)
	}
	return string(b), info, nil
}

// writeAtomic replaces path with data via a synced temporary file and rename,
// so a crash never leaves a half-written file behind.
func writeAtomic(path string, data []byte) (err error) {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, tempPrefix+"*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}

const tempPrefix = ".tmp-"

// cleanTemp removes temporary files left by an interrupted writeAtomic.
func cleanTemp(dir string) {
	dirents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, d := range dirents {
		if !d.IsDir() && strings.HasPrefix(d.Name(), tempPrefix) {
			_ = os.Remove(filepath.Join(dir, d.Name()))
		}
	}
}

// syncDir flushes a directory entry after rename where the OS supports it.
func syncDir(dir string) {
	if runtime.GOOS == "windows" {
		return
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
}
