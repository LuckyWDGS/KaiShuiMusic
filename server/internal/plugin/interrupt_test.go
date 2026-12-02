package plugin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/LuckyWDGS/KaiShuiMusic/server/internal/provider"
	"github.com/dop251/goja"
)

const spinStreamPlugin = `module.exports = {
	platform: "Spin",
	getMediaSource: function (item) {
		var end = Date.now() + 600;
		while (Date.now() < end) {}
		return { url: "https://cdn.example/" + item.id + ".mp3" };
	}
};`

func extTrack() provider.Track {
	return provider.Track{ID: "s1", Title: "t", Artist: "a", Ext: map[string]string{ExtItem: `{"id":"s1","title":"t"}`}}
}

// goja 抛出中断时会清掉中断标记；解析参数时被中断后若再重试解析并调用插件函数，
// 插件代码就没有任何时限了。中断不能当作“存档条目坏了”去重试。
func TestItemValueDoesNotRetryAfterInterrupt(t *testing.T) {
	p := mustLoad(t, spinStreamPlugin, testOptions(t))
	p.lock <- struct{}{}
	defer func() { p.vm.ClearInterrupt(); <-p.lock }()

	p.vm.Interrupt("stop")
	v, err := p.itemValue(extTrack())
	if err == nil || v != nil {
		t.Fatalf("itemValue after an interrupt = %v, %v; want the interrupt reported", v, err)
	}
	// 中断已被消耗，正常解析不受影响。
	if v, err := p.itemValue(extTrack()); err != nil || v == nil {
		t.Fatalf("itemValue = %v, %v", v, err)
	}
}

// 参数准备期间中断已触发并被消耗：插件函数不能再在无时限的状态下开始运行。
func TestCallStopsWhenCancelledDuringArguments(t *testing.T) {
	p := mustLoad(t, spinStreamPlugin, testOptions(t))
	ran := false
	fn, ok := goja.AssertFunction(p.vm.ToValue(func(goja.FunctionCall) goja.Value {
		ran = true
		return goja.Undefined()
	}))
	if !ok {
		t.Fatal("not a function")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	consumed := false
	_, err := p.call(ctx, "getMediaSource", fn, func() ([]goja.Value, error) {
		cancel()
		// 等中断送达并被一次 JS 调用消耗（如同 itemValue 内的解析）。
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
			_, err := p.h.parse(goja.Undefined(), p.vm.ToValue(`{}`))
			var ie *goja.InterruptedError
			if errors.As(err, &ie) {
				consumed = true
				break
			}
		}
		return []goja.Value{goja.Undefined()}, nil
	})
	if !consumed {
		t.Fatal("interrupt never delivered")
	}
	if ran {
		t.Fatal("plugin function ran after the call was cancelled")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want cancelled", err)
	}
}

// 换源时落选的候选、被中止的解析都可能带着已取消的 ctx 调用插件。原先约三分之一
// 的调用会在没有中断的情况下跑完插件函数，超过宽限期后插件被永久停用。
func TestCancelledStreamCallsNeverMarkPluginBroken(t *testing.T) {
	opts := testOptions(t)
	opts.callTimeout = 2 * time.Second
	opts.stuckGrace = 150 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 40; i++ {
		p := mustLoad(t, spinStreamPlugin, opts)
		_, err := p.stream(ctx, extTrack(), "")
		if err == nil || !(errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "超时")) {
			t.Fatalf("call %d: err = %v, want cancelled", i, err)
		}
		if broken := p.brokenErr(); broken != nil {
			t.Fatalf("call %d: a cancelled call marked the plugin broken: %v", i, broken)
		}
	}
}

const oddThrowPlugin = `module.exports = {
	platform: "Odd",
	search: function (q) {
		if (q === "null-proto") throw Object.create(null);
		if (q === "bad-tostring") throw { toString: function () { throw new Error("x"); } };
		if (q === "loop-tostring") throw { toString: function () { for (;;) {} } };
		if (q === "loop-error") { var le = new Error(); le.message = 0; le.toString = function () { for (;;) {} }; throw le; }
		if (q === "named") { var e = Object.create(null); e.message = "m"; throw e; }
		if (q === "bad-json") return { toJSON: function () { throw Object.create(null); } };
		if (q === "primitive") throw "plain";
		if (q === "changing-message") throw changing("getter-read");
		if (q === "proxy-message") { var c = changing("proxy-read"); throw new Proxy({}, { get: function (t, k) { return k === "message" ? c.message : undefined; } }); }
		if (q === "rejected-changing") return Promise.reject(changing("rejected-read"));
		return { data: [{ id: q, title: q }] };
	}
};
// changing(s).message is s for the first two reads, then an object whose
// toString throws: a helper that checks and then reads again returns the object.
var reads = 0;
function changing(s) {
	reads = 0;
	return { get message() { return ++reads < 3 ? s : { toString: function () { throw new Error("boom"); } }; } };
}`

// 抛出的值转成字符串时原先在 goja 入口之外调用插件自己的 toString：Object.create(null)
// 或 toString 抛错时变成 Go panic，被当成引擎异常永久停用插件；toString 死循环时
// 超时中断也落在这段代码里，同样停用插件。现在只有这一次调用失败，插件照常可用。
func TestOddThrownValuesFailOnlyThatCall(t *testing.T) {
	opts := testOptions(t)
	opts.callTimeout = 300 * time.Millisecond
	p := mustLoad(t, oddThrowPlugin, opts)
	for q, want := range map[string]string{
		"null-proto":    "{}",
		"bad-tostring":  "{}",
		"loop-tostring": "{}",
		"loop-error":    "超时",
		"named":         "m",
		"bad-json":      "JSON",
		"primitive":     "plain",
		// message 只读一次：getter 或 Proxy 两次读到字符串、第三次读到对象时，原先
		// 把对象交给 Go 转字符串，toString 抛出的错误变成 Go panic，插件被停用。
		"changing-message":  "getter-read",
		"proxy-message":     "proxy-read",
		"rejected-changing": "rejected-read",
	} {
		_, err := p.search(context.Background(), q, 1, provider.SearchMusic)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: err = %v, want it to mention %q", q, err, want)
		}
		if broken := p.brokenErr(); broken != nil {
			t.Fatalf("%s: a thrown value marked the plugin broken: %v", q, broken)
		}
		res, err := p.search(context.Background(), "ok", 1, provider.SearchMusic)
		if err != nil || len(res.Tracks) != 1 {
			t.Fatalf("%s: next call = %+v, %v", q, res, err)
		}
	}
}

// messageOf 只接受原始字符串；辅助函数即使返回对象，也不在 Go 侧调用它的 toString。
func TestMessageOfIgnoresObjectHelperResult(t *testing.T) {
	p := mustLoad(t, oddThrowPlugin, testOptions(t))
	v, err := p.vm.RunString(`({ toString: function () { throw new Error("boom"); } })`)
	if err != nil {
		t.Fatal(err)
	}
	p.h.message = func(goja.Value, ...goja.Value) (goja.Value, error) { return v, nil }
	if got := p.messageOf(v, "fallback"); got != "fallback" {
		t.Fatalf("messageOf = %q, want the fallback", got)
	}
}
