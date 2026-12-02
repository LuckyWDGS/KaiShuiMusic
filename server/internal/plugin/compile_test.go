package plugin

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
)

// chainPlugin is a valid plugin followed by "var x = 1+1+…+1" with n terms.
// goja's compiler is quadratic in n: 40 000 terms take seconds, 1 000 000
// (2 MiB) take hours.
func chainPlugin(platform string, n int) string {
	return `module.exports = { platform: "` + platform + `", search: function () { return { data: [] }; } };
var x = 1` + strings.Repeat("+1", n) + ";\n"
}

// waitSlotsFree waits until abandoned compiles have released slots, so a slow
// compile left behind by one test does not burn CPU under the next one.
func waitSlotsFree(t *testing.T, slots chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for len(slots) > 0 {
		if time.Now().After(deadline) {
			t.Fatal("abandoned compile never finished")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func noPluginDirs(t *testing.T, dir string) {
	t.Helper()
	dirents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	if len(dirents) != 0 {
		t.Fatalf("nothing may be written for a refused plugin, found %v", dirents)
	}
}

// 160 KB 的 "1+1+…" 原本要编译约 35 秒（2 MiB 要几小时），安装请求一直挂着；装上后
// 每次启动又都按加载超时拒绝。现在编译前按语法树估算编译量，立即拒绝。
func TestPathologicalSourceRefusedBeforeCompiling(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	m := newTestManager(t, dir, provider.NewRegistry())
	for _, n := range []int{80_000, 1_000_000} {
		start := time.Now()
		_, err := m.Install(context.Background(), chainPlugin("Chain", n), "file")
		if !errors.Is(err, errTooComplex) {
			t.Fatalf("n=%d: Install err = %v, want errTooComplex", n, err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("n=%d: refusing took %v", n, elapsed)
		}
	}
	noPluginDirs(t, dir)

	// 已在磁盘上的同类插件在启动时同样立即失败，而不是等到加载超时。
	if err := os.MkdirAll(filepath.Join(dir, "plugin-chain"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin-chain", codeFile), []byte(chainPlugin("Chain", 80_000)), 0o644); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("LoadAll took %v", elapsed)
	}
	if st, _ := m.Get("plugin-chain"); !strings.Contains(st.Error, errTooComplex.Error()) {
		t.Fatalf("status = %+v, want the complexity error", st)
	}

	// 正常长度的表达式链不受影响。
	if _, err := m.Install(context.Background(), chainPlugin("Normal", 2_000), "file"); err != nil {
		t.Fatalf("a 2 000-term chain must still install: %v", err)
	}
}

// 带标签模板 g`````` 与 a.b.c、f()() 一样在解析时循环构造，不受解析器的嵌套层数
// 限制，起始位置也不经过子节点，原先估算为 0。编译器却每层递归一次：1.8 MB 的
// 90 万层链让 goja.CompileAST 栈溢出，这是 recover 接不住的致命错误，整个进程
// （桌面服务、安卓 App）直接退出。现在按语法树深度在编译前拒绝。
func TestDeepChainsRefusedBeforeCompiling(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	m := newTestManager(t, dir, provider.NewRegistry())
	head := `module.exports = { platform: "Deep", search: function () { return { data: [] }; } };
function g() { return g; }
var a = null;
`
	for name, src := range map[string]string{
		"tagged 20k":   head + "var x = g" + strings.Repeat("``", 20_000) + ";\n",
		"tagged 900k":  head + "var x = g" + strings.Repeat("``", 900_000) + ";\n",
		"tagged calls": head + "var x = g" + strings.Repeat("``()", 400_000) + ";\n",
	} {
		if len(src) > MaxCodeSize {
			t.Fatalf("%s: %d bytes exceeds MaxCodeSize", name, len(src))
		}
		start := time.Now()
		_, err := m.Install(context.Background(), src, "file")
		if !errors.Is(err, errTooDeep) {
			t.Fatalf("%s: Install err = %v, want errTooDeep", name, err)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("%s: refusing took %v", name, elapsed)
		}
	}
	noPluginDirs(t, dir)

	// 正常深度的链不受影响。
	if _, err := m.Install(context.Background(), head+"var x = g"+strings.Repeat("``", 2_000)+";\n", "file"); err != nil {
		t.Fatalf("a 2 000-level tagged template chain must still install: %v", err)
	}
}

// 正则字面量在语法树里只是一个节点，深度检查看不到其中的分组嵌套，但 CompileAST
// 会用 regexp2 编译它，其前缀分析按分组逐层递归：60 万层嵌套的捕获组（1.2 MB）
// 让 Go 栈溢出，整个进程崩溃。现在编译前按分组嵌套层数拒绝；转义的括号和字符类
// 里的括号不算嵌套。
func TestDeeplyNestedRegexpLiteralRefusedBeforeCompiling(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	m := newTestManager(t, dir, provider.NewRegistry())
	plugin := func(pattern string) string {
		return `module.exports = { platform: "Regexp", search: function () { var r = /` + pattern + `/; return { data: [] }; } };` + "\n"
	}
	nested := func(open string, n int) string {
		return strings.Repeat(open, n) + "a" + strings.Repeat(")", n)
	}
	for name, pattern := range map[string]string{
		"capture 1001":     nested("(", maxRegexpNesting+1),
		"capture 600k":     nested("(", 600_000),
		"non-capture 1001": nested("(?:", maxRegexpNesting+1),
		"lookahead 1001":   nested("(?=", maxRegexpNesting+1),
	} {
		src := plugin(pattern)
		if len(src) > MaxCodeSize {
			t.Fatalf("%s: %d bytes exceeds MaxCodeSize", name, len(src))
		}
		if _, err := m.Install(context.Background(), src, "file"); !errors.Is(err, errTooDeep) {
			t.Fatalf("%s: Install err = %v, want errTooDeep", name, err)
		}
	}
	noPluginDirs(t, dir)

	for name, pattern := range map[string]string{
		"nesting 50":       nested("(", 50),
		"escaped parens":   strings.Repeat(`\(`, 5_000) + "a",
		"parens in class":  "[" + strings.Repeat("(", 5_000) + `\]` + "]a",
		"class then group": "[]" + nested("(", 50),
	} {
		if regexpNesting(pattern) > maxRegexpNesting {
			t.Fatalf("%s: nesting %d counted over the bound", name, regexpNesting(pattern))
		}
		p, err := load(context.Background(), plugin(pattern), testOptions(t), "")
		if err != nil {
			t.Fatalf("%s: load err = %v", name, err)
		}
		p.close()
	}
}

// 可选链 a?.b?.c 的每个 ?. 节点在编译时都向下走到链首取起始位置，与 1+1+1 一样
// 是平方级，原先估算却每到一个 ?. 就从零重新计数。60 条各 4000 节的可选链
// （约 700 KB，每条都在深度上限内）在桌面上编译约 1.5 秒、手机上更久，照样
// 通过估算；现在立即拒绝。
func TestOptionalChainsCountTowardsCompileCost(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	m := newTestManager(t, dir, provider.NewRegistry())
	head := `module.exports = { platform: "Optional", search: function () { return { data: [] }; } };
var a = null;
`
	chains := func(link string, count, n int) string {
		var b strings.Builder
		b.WriteString(head)
		for i := 0; i < count; i++ {
			b.WriteString("var x = a" + strings.Repeat(link, n) + ";\n")
		}
		return b.String()
	}
	for _, link := range []string{"?.b", "?.[0]"} {
		src := chains(link, 60, 4_000)
		start := time.Now()
		_, err := m.Install(context.Background(), src, "file")
		if !errors.Is(err, errTooComplex) {
			t.Fatalf("%q x 4000 x 60: Install err = %v, want errTooComplex", link, err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("%q: refusing took %v", link, elapsed)
		}
	}
	noPluginDirs(t, dir)

	// 普通长度的可选链不受影响。
	if _, err := m.Install(context.Background(), chains("?.b", 60, 100), "file"); err != nil {
		t.Fatalf("short optional chains must still install: %v", err)
	}
}

// 估算之外仍可能有编译很慢的源码：安装与启动用同一个时间上限，超时就不保存，
// 不会留下一个每次启动都被判为加载超时的插件。
func TestInstallIsBoundedLikeLoadAll(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	m := newTestManager(t, dir, provider.NewRegistry())
	slots := make(chan struct{}, maxConcurrentCompiles)
	t.Cleanup(func() { waitSlotsFree(t, slots) })
	m.opts.compileSlots = slots
	m.opts.maxCompileCost = 1 << 62 // 让慢编译通过估算，验证时间上限本身
	m.opts.maxCompileDepth = 1 << 30
	m.opts.loadTimeout = 50 * time.Millisecond
	m.opts.stuckGrace = 50 * time.Millisecond
	m.opts.loadSlack = 50 * time.Millisecond

	start := time.Now()
	_, err := m.Install(context.Background(), chainPlugin("Slow", 20_000), "file")
	if !errors.Is(err, errLoadTimedOut) {
		t.Fatalf("Install err = %v, want the load timeout", err)
	}
	if elapsed := time.Since(start); elapsed > 700*time.Millisecond {
		t.Fatalf("Install waited %v for a slow compile", elapsed)
	}
	noPluginDirs(t, dir)
	if len(m.List()) != 0 {
		t.Fatalf("List = %+v", m.List())
	}
}

// 关闭设置页或中止请求（ctx 取消）时安装立即返回，即使还在编译。
func TestInstallCancelledDuringCompile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	m := newTestManager(t, dir, provider.NewRegistry())
	slots := make(chan struct{}, maxConcurrentCompiles)
	t.Cleanup(func() { waitSlotsFree(t, slots) })
	m.opts.compileSlots = slots
	m.opts.maxCompileCost = 1 << 62
	m.opts.maxCompileDepth = 1 << 30

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	start := time.Now()
	_, err := m.Install(ctx, chainPlugin("Slow", 20_000), "file")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Install err = %v, want cancelled", err)
	}
	if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
		t.Fatalf("cancelled Install returned after %v", elapsed)
	}
	noPluginDirs(t, dir)
}

// 编译槽位全局有限：被放弃的编译占着槽位时，新的加载只等到自己的时限，
// 时限过后也不再去抢槽位编译。
func TestCompileSlotsBoundConcurrentCompiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	m := newTestManager(t, dir, provider.NewRegistry())
	slots := make(chan struct{}, 1)
	m.opts.compileSlots = slots
	m.opts.loadTimeout = 50 * time.Millisecond
	m.opts.stuckGrace = 50 * time.Millisecond
	m.opts.loadSlack = 50 * time.Millisecond
	tiny := `module.exports = { platform: "Tiny", search: () => ({ data: [] }) };`

	slots <- struct{}{} // 一个仍在运行的被放弃编译
	if _, err := m.Install(context.Background(), tiny, "file"); !errors.Is(err, errLoadTimedOut) {
		t.Fatalf("Install while the only slot is busy = %v, want the load timeout", err)
	}
	noPluginDirs(t, dir)

	if err := os.MkdirAll(filepath.Join(dir, "plugin-tiny"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin-tiny", codeFile), []byte(tiny), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.LoadAll(); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.Get("plugin-tiny"); st.Error != errLoadTimeout {
		t.Fatalf("status = %+v, want the load timeout", st)
	}

	<-slots // 被放弃的编译结束
	time.Sleep(100 * time.Millisecond)
	if len(slots) != 0 {
		t.Fatal("a load abandoned at its deadline still took a compile slot")
	}
	st, err := m.Install(context.Background(), tiny, "file")
	if err != nil || st.Error != "" {
		t.Fatalf("Install with a free slot = %+v, %v", st, err)
	}
}
