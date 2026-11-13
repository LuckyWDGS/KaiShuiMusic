//go:build windows

package main

import (
	"runtime"
	"testing"
	"unsafe"
)

// 只创建本进程的空宿主；不加载 WebView2、不访问任务栏、不发送桌面输入。
func newHiddenMiniHost(t *testing.T) *miniPlayer {
	t.Helper()
	runtime.LockOSThread()
	t.Cleanup(runtime.UnlockOSThread)
	m := newMiniPlayer(nil, 0, "")
	if err := m.createHost(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Destroy)
	return m
}

func TestMiniHostIsIndependentActivatableToolWindow(t *testing.T) {
	m := newHiddenMiniHost(t)
	style, _, _ := procGetWindowLongW.Call(m.hwnd, gwlStyle)
	ex, _, _ := procGetWindowLongW.Call(m.hwnd, gwlExStyle)
	if style&wsPopup == 0 || style&wsChild != 0 || style&0x00CF0000 != 0 {
		t.Fatalf("mini must be a borderless popup, style=%#x", style)
	}
	if ex&wsExToolWin == 0 || ex&(wsExAppWin|wsExNoActivate) != 0 {
		t.Fatalf("tool window must accept real user activation, exstyle=%#x", ex)
	}
	if parent, _, _ := user32.NewProc("GetParent").Call(m.hwnd); parent != 0 {
		t.Fatalf("mini must not belong to Explorer or the main window: %d", parent)
	}
	if owner, _, _ := user32.NewProc("GetWindow").Call(m.hwnd, 4); owner != 0 {
		t.Fatalf("minimizing the main window must not hide an owned mini: %d", owner)
	}
	if shown, _, _ := procIsWindowVisible.Call(m.hwnd); shown != 0 {
		t.Fatal("host creation must leave the window hidden")
	}
	activation, _, _ := procSendMessage.Call(m.hwnd, wmMouseActivate, 0, uintptr(0x0201<<16|1))
	if activation != maActivate {
		t.Fatalf("a real click must permit normal activation: %d", activation)
	}
}

func TestMiniPlacementUsesScreenCoordinatesWithoutActivation(t *testing.T) {
	m := newHiddenMiniHost(t)
	before, _, _ := procGetForeground.Call()
	want := rect{Left: -1810, Top: -48, Right: -1510, Bottom: 0}
	m.place(want)
	var got rect
	procGetWindowRect.Call(m.hwnd, uintptr(unsafe.Pointer(&got)))
	if got != want {
		t.Fatalf("negative monitor coordinates were changed: got %+v, want %+v", got, want)
	}
	if shown, _, _ := procIsWindowVisible.Call(m.hwnd); shown != 0 {
		t.Fatal("position refresh must not show a hidden host")
	}
	if after, _, _ := procGetForeground.Call(); after != before {
		t.Fatalf("position refresh activated a window: before=%d after=%d", before, after)
	}
}

func TestMiniProgrammaticShowDoesNotActivate(t *testing.T) {
	m := newHiddenMiniHost(t)
	// 完全放在虚拟桌面边界以外后验证 ShowNA；不会在任何显示器上出现 UI。
	virtualLeft, _, _ := procGetSysMetrics.Call(76) // SM_XVIRTUALSCREEN
	virtualTop, _, _ := procGetSysMetrics.Call(77)  // SM_YVIRTUALSCREEN
	x, y := int32(virtualLeft)-400, int32(virtualTop)-100
	m.place(rect{x, y, x + 300, y + 48})
	before, _, _ := procGetForeground.Call()
	m.showWithoutActivation()
	shown, _, _ := procIsWindowVisible.Call(m.hwnd)
	after, _, _ := procGetForeground.Call()
	m.hide()
	if shown == 0 {
		t.Fatal("programmatic show failed")
	}
	if after != before {
		t.Fatalf("ShowNA changed the foreground: before=%d after=%d", before, after)
	}
}

func TestMiniCloseDoesNotQuitMainMessageLoop(t *testing.T) {
	m := newHiddenMiniHost(t)
	hwnd := m.hwnd
	procSendMessage.Call(hwnd, wmClose, 0, 0)
	if m.hwnd != 0 || isWindow(hwnd) {
		t.Fatal("closing mini must destroy only its own host")
	}
	// MSG 的布局覆盖 Win32 x86/x64；仅检查本测试线程的 WM_QUIT，不触及其它窗口。
	var msg struct {
		Hwnd    uintptr
		Message uint32
		WParam  uintptr
		LParam  uintptr
		Time    uint32
		X, Y    int32
		Private uint32
	}
	if quit, _, _ := user32.NewProc("PeekMessageW").Call(uintptr(unsafe.Pointer(&msg)), 0, 0x12, 0x12, 0); quit != 0 {
		t.Fatal("closing mini posted WM_QUIT to the main message loop")
	}
}

func TestMiniOldHostDestructionKeepsReplacement(t *testing.T) {
	m := newHiddenMiniHost(t)
	old := m.hwnd
	if err := m.createHost(); err != nil {
		t.Fatal(err)
	}
	replacement := m.hwnd
	procDestroyMiniWindow.Call(old)
	if m.hwnd != replacement || !isWindow(replacement) {
		t.Fatal("old host destruction cleared the replacement")
	}
}

func TestMiniBoundsFollowTaskbarScreenAndDPI(t *testing.T) {
	tests := []struct {
		name     string
		tray     rect
		notify   rect
		dpi      uint32
		centered bool
		want     rect
	}{
		{"centered", rect{0, 1032, 1920, 1080}, rect{}, 96, true, rect{110, 1032, 410, 1080}},
		{"negative monitor", rect{-1920, -48, 0, 0}, rect{}, 96, true, rect{-1810, -48, -1510, 0}},
		{"175 percent", rect{-3360, 1816, 0, 1900}, rect{}, 168, true, rect{-3168, 1816, -2643, 1900}},
		{"left aligned", rect{0, 1032, 1920, 1080}, rect{1660, 1032, 1920, 1080}, 96, false, rect{1352, 1032, 1652, 1080}},
		{"left aligned negative", rect{-1920, -48, 0, 0}, rect{-220, -48, 0, 0}, 96, false, rect{-528, -48, -228, 0}},
		{"default dpi", rect{0, 1032, 1920, 1080}, rect{}, 0, true, rect{110, 1032, 410, 1080}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := miniBounds(tt.tray, tt.notify, tt.dpi, tt.centered); got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestMiniVisibilityRejectsHiddenTaskbarAndFullscreen(t *testing.T) {
	monitor := rect{0, 0, 1920, 1080}
	for _, tt := range []struct {
		name string
		tray rect
		want bool
	}{
		{"visible bottom", rect{0, 1032, 1920, 1080}, true},
		{"visible top", rect{0, 0, 1920, 48}, true},
		{"auto hidden bottom", rect{0, 1078, 1920, 1126}, false},
		{"auto hidden top", rect{0, -46, 1920, 2}, false},
		{"fully offscreen", rect{0, 1080, 1920, 1128}, false},
		{"invalid", rect{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := miniTaskbarVisible(tt.tray, monitor); got != tt.want {
				t.Fatalf("taskbar visibility=%v, want %v", got, tt.want)
			}
		})
	}
	for _, tt := range []struct {
		name string
		app  rect
		want bool
	}{
		{"fullscreen", monitor, true},
		{"border beyond monitor", rect{-8, -8, 1928, 1088}, true},
		{"maximized above taskbar", rect{-8, -8, 1928, 1040}, false},
		{"other monitor", rect{-1920, 0, 0, 1080}, false},
		{"invalid", rect{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := miniCoversMonitor(tt.app, monitor); got != tt.want {
				t.Fatalf("fullscreen=%v, want %v", got, tt.want)
			}
		})
	}
}

func TestMiniFullscreenDistinguishesNormalMaximizedWindow(t *testing.T) {
	monitor := rect{0, 0, 1920, 1080}
	if miniFullscreenWindow(wsMaximize|wsCaption, monitor, monitor) {
		t.Fatal("ordinary maximized windows must not suppress mini when an auto-hide taskbar expands")
	}
	if !miniFullscreenWindow(wsPopup|wsMaximize, monitor, monitor) {
		t.Fatal("borderless fullscreen windows must suppress mini")
	}
}
