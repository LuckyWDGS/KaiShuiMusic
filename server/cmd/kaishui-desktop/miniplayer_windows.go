//go:build windows

package main

import (
	"fmt"
	"log"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/jchv/go-webview2"
	"github.com/jchv/go-webview2/pkg/edge"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// 任务栏播放器使用本进程的独立无边框窗口。不要 SetParent 到 Explorer：
// WebView2 的真实鼠标输入、焦点和消息循环必须留在自己的顶层窗口内。
// 页面仍是 /?platform=mini，与主窗口共用默认数据目录及 BroadcastChannel。
var (
	procFindWindow         = user32.NewProc("FindWindowW")
	procFindWindowEx       = user32.NewProc("FindWindowExW")
	procGetWindowRect      = user32.NewProc("GetWindowRect")
	procGetWindowLongW     = user32.NewProc("GetWindowLongPtrW")
	procIsWindow           = user32.NewProc("IsWindow")
	procIsWindowVisible    = user32.NewProc("IsWindowVisible")
	procIsIconic           = user32.NewProc("IsIconic")
	procSetForeground      = user32.NewProc("SetForegroundWindow")
	procGetForeground      = user32.NewProc("GetForegroundWindow")
	procGetClassName       = user32.NewProc("GetClassNameW")
	procDefWindowProc      = user32.NewProc("DefWindowProcW")
	procGetDC              = user32.NewProc("GetDC")
	procReleaseDC          = user32.NewProc("ReleaseDC")
	procGetDpiForWindow    = user32.NewProc("GetDpiForWindow")
	procGetPixel           = syscall.NewLazyDLL("gdi32.dll").NewProc("GetPixel")
	procMonitorFromWindow  = user32.NewProc("MonitorFromWindow")
	procGetMonitorInfo     = user32.NewProc("GetMonitorInfoW")
	procCreateMiniWindow   = user32.NewProc("CreateWindowExW")
	procDestroyMiniWindow  = user32.NewProc("DestroyWindow")
	procMiniBlurBehind     = syscall.NewLazyDLL("dwmapi.dll").NewProc("DwmEnableBlurBehindWindow")
	procMiniCreateRegion   = syscall.NewLazyDLL("gdi32.dll").NewProc("CreateRectRgn")
	procMiniDeleteObject   = syscall.NewLazyDLL("gdi32.dll").NewProc("DeleteObject")
	miniClassOnce          sync.Once
	miniClassErr           error
	miniClassName, _       = windows.UTF16PtrFromString("KaiShuiMusic.TaskbarMini")
	miniHostWindows        = make(map[uintptr]*miniPlayer) // 仅 UI 线程访问。
	miniWindowProcCallback = syscall.NewCallback(miniWindowProc)
)

const (
	gwlStyle        = ^uintptr(15) // -16
	gwlExStyle      = ^uintptr(19) // -20
	wsChild         = 0x40000000
	wsPopup         = 0x80000000
	wsMaximize      = 0x01000000
	wsCaption       = 0x00C00000
	wsClipSibling   = 0x04000000
	wsClipChildren  = 0x02000000
	wsExToolWin     = 0x00000080
	wsExAppWin      = 0x00040000
	wsExNoActivate  = 0x08000000
	swHide          = 0
	swShowNA        = 8
	wmDestroy       = 0x0002
	wmMove          = 0x0003
	wmSize          = 0x0005
	wmActivate      = 0x0006
	wmSetFocus      = 0x0007
	wmMouseActivate = 0x0021
	wmNCDestroy     = 0x0082
	wmMoving        = 0x0216
	wmDWMChanged    = 0x031E
	maActivate      = 1
	swpNoActivate   = 0x0010
	hwndTopmost     = ^uintptr(0) // HWND_TOPMOST (-1)

	miniWidth        = 300 // 逻辑像素
	miniLeft         = 110 // 居中任务栏时放在左侧小组件（天气）之后
	miniMargin       = 8
	miniPollInterval = 250 * time.Millisecond
	miniColorPeriod  = 3 * time.Second
)

type miniWindowClass struct {
	Style      uint32
	WindowProc uintptr
	ClassExtra int32
	WndExtra   int32
	Instance   windows.Handle
	Icon       windows.Handle
	Cursor     windows.Handle
	Background windows.Handle
	MenuName   *uint16
	ClassName  *uint16
}

type miniMonitorInfo struct {
	Size    uint32
	Monitor rect
	Work    rect
	Flags   uint32
}

type miniBlurBehind struct {
	Flags      uint32
	Enable     int32
	Region     uintptr
	Transition int32
}

// 普通 HWND 也需要 DWM 参与 alpha 合成，否则 WebView2 的透明区域会显示黑色。
// 空 blur region 仅启用透明合成，不给控件加模糊或色键，也不改变鼠标命中区域。
// 与 tao 的 Windows 透明窗口采用相同方式；不使用会使透明按钮穿透的 layered 样式。
func enableMiniTransparency(hwnd uintptr) error {
	region, _, err := procMiniCreateRegion.Call(0, 0, ^uintptr(0), ^uintptr(0))
	if region == 0 {
		return fmt.Errorf("创建任务栏播放器透明区域: %w", err)
	}
	defer procMiniDeleteObject.Call(region)
	bb := miniBlurBehind{Flags: 3, Enable: 1, Region: region} // DWM_BB_ENABLE | DWM_BB_BLURREGION
	hr, _, _ := procMiniBlurBehind.Call(hwnd, uintptr(unsafe.Pointer(&bb)))
	if int32(hr) < 0 {
		return fmt.Errorf("启用任务栏播放器透明合成: HRESULT %#x", uint32(hr))
	}
	return nil
}

type miniPlayer struct {
	main     webview2.WebView
	mainHwnd uintptr
	url      string

	w          *edge.Chromium
	background *edge.ICoreWebView2Controller2
	hwnd       uintptr
	tray       uintptr
	visible    bool // 用户开关；临时全屏或任务栏隐藏不改变偏好。
	destroyed  bool
	bg         uint32
	lastColor  time.Time
	ticker     *time.Ticker
	stop       chan struct{}
}

func newMiniPlayer(main webview2.WebView, mainHwnd uintptr, url string) *miniPlayer {
	return &miniPlayer{main: main, mainHwnd: mainHwnd, url: url, bg: 0x1C1C1C}
}

// 所有窗口与 Chromium 操作都由主窗口 UI 线程调用。
func (m *miniPlayer) SetVisible(on bool) {
	if m.destroyed {
		return
	}
	m.visible = on
	if !on {
		m.hide()
		return
	}
	m.refresh()
	if m.ticker == nil && m.main != nil {
		m.ticker = time.NewTicker(miniPollInterval)
		m.stop = make(chan struct{})
		ticker, stop := m.ticker, m.stop
		go func() {
			for {
				select {
				case <-ticker.C:
					m.main.Dispatch(m.refresh)
				case <-stop:
					return
				}
			}
		}()
	}
}

func registerMiniWindowClass() error {
	miniClassOnce.Do(func() {
		var instance windows.Handle
		if err := windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, nil, &instance); err != nil {
			miniClassErr = err
			return
		}
		cursor, _, _ := user32.NewProc("LoadCursorW").Call(0, 32512) // IDC_ARROW
		class := miniWindowClass{
			WindowProc: miniWindowProcCallback,
			Instance:   instance,
			Cursor:     windows.Handle(cursor),
			ClassName:  miniClassName,
		}
		if atom, _, err := user32.NewProc("RegisterClassW").Call(uintptr(unsafe.Pointer(&class))); atom == 0 {
			miniClassErr = fmt.Errorf("注册任务栏播放器窗口: %w", err)
		}
	})
	return miniClassErr
}

// 创建时不显示、不设置 owner/parent，也不设置 WS_EX_NOACTIVATE；正常的用户点击可以激活 WebView2。
func (m *miniPlayer) createHost() error {
	if err := registerMiniWindowClass(); err != nil {
		return err
	}
	var instance windows.Handle
	if err := windows.GetModuleHandleEx(windows.GET_MODULE_HANDLE_EX_FLAG_UNCHANGED_REFCOUNT, nil, &instance); err != nil {
		return err
	}
	title, _ := windows.UTF16PtrFromString("开水音乐 任务栏播放器")
	hwnd, _, err := procCreateMiniWindow.Call(
		wsExToolWin, uintptr(unsafe.Pointer(miniClassName)), uintptr(unsafe.Pointer(title)),
		wsPopup|wsClipChildren|wsClipSibling, 0, 0, 1, 1, 0, 0, uintptr(instance), 0,
	)
	if hwnd == 0 {
		return fmt.Errorf("创建任务栏播放器窗口: %w", err)
	}
	m.hwnd = hwnd
	miniHostWindows[hwnd] = m
	if err := enableMiniTransparency(hwnd); err != nil {
		log.Print(err)
	}
	return nil
}

func (m *miniPlayer) create() {
	if err := m.createHost(); err != nil {
		return
	}
	w := edge.NewChromium()
	// DataPath 留空，与主 WebView2 采用同一 AppData/exe 数据目录。
	w.MessageCallback = func(message string) {
		if message == "kaishuiMini:show" && !m.destroyed {
			m.main.Dispatch(func() { showMain(m.mainHwnd) })
		}
	}
	if !w.Embed(m.hwnd) {
		procDestroyMiniWindow.Call(m.hwnd)
		return
	}
	m.w = w
	m.background = w.GetController().GetICoreWebView2Controller2()
	m.applyColors()
	w.Init(m.bridgeScript())
	w.Navigate(m.url + "/?platform=mini")
	w.Resize()
}

func (m *miniPlayer) bridgeScript() string {
	bg, fg := m.colors()
	return fmt.Sprintf(`(() => {
  window.__kaishuiMiniColors = [%q, %q];
  window.kaishuiMini = action => {
    if (action === 'colors') return Promise.resolve(window.__kaishuiMiniColors);
    if (action === 'show') window.chrome.webview.postMessage('kaishuiMini:show');
    return Promise.resolve(null);
  };
})();`, bg, fg)
}

func miniWindowProc(hwnd, msg, wp, lp uintptr) uintptr {
	m := miniHostWindows[hwnd]
	if m != nil {
		switch msg {
		case wmMouseActivate:
			return maActivate
		case wmActivate, wmSetFocus:
			if m.w != nil && (msg == wmSetFocus || wp&0xFFFF != 0) {
				m.w.Focus()
			}
		case wmSize:
			if m.w != nil {
				m.w.Resize()
			}
		case wmMove, wmMoving:
			if m.w != nil {
				_ = m.w.NotifyParentWindowPositionChanged()
			}
		case wmDWMChanged:
			if err := enableMiniTransparency(hwnd); err != nil {
				log.Print(err)
			}
		case wmClose:
			procDestroyMiniWindow.Call(hwnd)
			return 0
		case wmDestroy:
			if m.hwnd == hwnd {
				m.closeBrowser()
				m.hwnd = 0
			}
			return 0 // 不调用 PostQuitMessage，不终止主窗口消息循环。
		case wmNCDestroy:
			delete(miniHostWindows, hwnd)
		}
	}
	r, _, _ := procDefWindowProc.Call(hwnd, msg, wp, lp)
	return r
}

// 当前依赖未导出 Controller.Close；仅使用其公开 COM ABI 的 Close(24)、IUnknown.Release(2)。
func miniCOMCall(object unsafe.Pointer, slot uintptr) {
	if object == nil {
		return
	}
	vtable := *(*unsafe.Pointer)(object)
	method := *(*uintptr)(unsafe.Add(vtable, slot*unsafe.Sizeof(uintptr(0))))
	syscall.SyscallN(method, uintptr(object))
}

func (m *miniPlayer) closeBrowser() {
	w := m.w
	m.w = nil
	if m.background != nil {
		miniCOMCall(unsafe.Pointer(m.background), 2)
		m.background = nil
	}
	if w != nil && w.GetController() != nil {
		controller := unsafe.Pointer(w.GetController())
		miniCOMCall(controller, 24)
		miniCOMCall(controller, 2)
	}
}

func (m *miniPlayer) Destroy() {
	if m.destroyed {
		return
	}
	m.destroyed, m.visible = true, false
	if m.ticker != nil {
		m.ticker.Stop()
		close(m.stop)
		m.ticker = nil
	}
	m.closeBrowser()
	if isWindow(m.hwnd) {
		procDestroyMiniWindow.Call(m.hwnd)
	}
	m.hwnd = 0
}

func (m *miniPlayer) hide() {
	if m.w != nil {
		_ = m.w.Hide()
	}
	if m.hwnd != 0 {
		procShowWindow.Call(m.hwnd, swHide)
	}
}

func (m *miniPlayer) refresh() {
	if !m.visible || m.destroyed {
		return
	}
	if !isWindow(m.tray) {
		m.tray = findWindow("Shell_TrayWnd")
	}
	var tr rect
	var monitor miniMonitorInfo
	monitor.Size = uint32(unsafe.Sizeof(monitor))
	mon, _, _ := procMonitorFromWindow.Call(m.tray, 2) // MONITOR_DEFAULTTONEAREST
	trayVisible, _, _ := procIsWindowVisible.Call(m.tray)
	gotTray, _, _ := procGetWindowRect.Call(m.tray, uintptr(unsafe.Pointer(&tr)))
	gotMonitor, _, _ := procGetMonitorInfo.Call(mon, uintptr(unsafe.Pointer(&monitor)))
	if m.tray == 0 || trayVisible == 0 || gotTray == 0 || gotMonitor == 0 || !miniTaskbarVisible(tr, monitor.Monitor) || m.fullscreenOver(monitor.Monitor) {
		m.hide()
		return
	}
	if time.Since(m.lastColor) >= miniColorPeriod {
		m.lastColor = time.Now()
		if c := m.sampleTaskbarColor(); c != m.bg {
			m.bg = c
			m.applyColors()
		}
	}
	if !isWindow(m.hwnd) {
		m.create()
	}
	if m.hwnd == 0 {
		return
	}
	dpi, _, _ := procGetDpiForWindow.Call(m.tray)
	var notify rect
	if n := findChild(m.tray, "TrayNotifyWnd"); n != 0 {
		procGetWindowRect.Call(n, uintptr(unsafe.Pointer(&notify)))
	}
	m.place(miniBounds(tr, notify, uint32(dpi), taskbarCentered()))
	m.showWithoutActivation()
}

func (m *miniPlayer) showWithoutActivation() {
	if shown, _, _ := procIsWindowVisible.Call(m.hwnd); shown == 0 {
		procShowWindow.Call(m.hwnd, swShowNA)
	}
	// Controller 创建时宿主仍隐藏；只 ShowWindow 不会恢复 WebView2 自身的可见性。
	if m.w != nil {
		_ = m.w.Show()
	}
}

// Explorer 重启只更换定位目标；独立宿主和 WebView2 保持不变。
func (m *miniPlayer) place(bounds rect) {
	procSetWindowPos.Call(m.hwnd, hwndTopmost,
		uintptr(bounds.Left), uintptr(bounds.Top), uintptr(bounds.Right-bounds.Left), uintptr(bounds.Bottom-bounds.Top), swpNoActivate)
}

func miniBounds(tray, notify rect, dpi uint32, centered bool) rect {
	if dpi == 0 {
		dpi = 96
	}
	scale := float64(dpi) / 96
	width := int32(miniWidth * scale)
	x := tray.Left + int32(miniLeft*scale)
	if !centered && notify.Right > notify.Left {
		x = notify.Left - width - int32(miniMargin*scale)
	}
	if x+width > tray.Right {
		x = tray.Right - width
	}
	if x < tray.Left {
		x = tray.Left
	}
	return rect{Left: x, Top: tray.Top, Right: x + width, Bottom: tray.Bottom}
}

func miniTaskbarVisible(tray, monitor rect) bool {
	width, height := tray.Right-tray.Left, tray.Bottom-tray.Top
	if width <= 0 || height <= 0 || width < height {
		return false // 无效、隐藏或不支持的垂直任务栏。
	}
	visibleWidth := min(tray.Right, monitor.Right) - max(tray.Left, monitor.Left)
	visibleHeight := min(tray.Bottom, monitor.Bottom) - max(tray.Top, monitor.Top)
	// 自动隐藏时只留下屏幕边缘一两像素，不能用其完整矩形放置悬浮窗。
	return visibleWidth > 0 && visibleHeight >= max(int32(4), height/2)
}

func miniCoversMonitor(foreground, monitor rect) bool {
	return foreground.Right > foreground.Left && foreground.Bottom > foreground.Top &&
		foreground.Left <= monitor.Left && foreground.Top <= monitor.Top &&
		foreground.Right >= monitor.Right && foreground.Bottom >= monitor.Bottom
}

func miniFullscreenWindow(style uintptr, foreground, monitor rect) bool {
	// 自动隐藏任务栏时，普通最大化窗口也可能铺满显示器；展开任务栏后仍应显示 mini。
	return !(style&wsMaximize != 0 && style&wsCaption != 0) && miniCoversMonitor(foreground, monitor)
}

func (m *miniPlayer) fullscreenOver(monitor rect) bool {
	foreground, _, _ := procGetForeground.Call()
	if foreground == 0 || foreground == m.hwnd || foreground == m.tray {
		return false
	}
	var class [128]uint16
	procGetClassName.Call(foreground, uintptr(unsafe.Pointer(&class[0])), uintptr(len(class)))
	switch windows.UTF16ToString(class[:]) {
	case "Progman", "WorkerW", "Shell_TrayWnd", "Shell_SecondaryTrayWnd":
		return false // 桌面本身铺满显示器，不属于全屏应用。
	}
	if iconic, _, _ := procIsIconic.Call(foreground); iconic != 0 {
		return false
	}
	var bounds rect
	if ok, _, _ := procGetWindowRect.Call(foreground, uintptr(unsafe.Pointer(&bounds))); ok == 0 {
		return false
	}
	style, _, _ := procGetWindowLongW.Call(foreground, gwlStyle)
	return miniFullscreenWindow(style, bounds, monitor)
}

func (m *miniPlayer) sampleTaskbarColor() uint32 {
	if m.tray == 0 {
		return 0x1C1C1C
	}
	var tr rect
	procGetWindowRect.Call(m.tray, uintptr(unsafe.Pointer(&tr)))
	dpi, _, _ := procGetDpiForWindow.Call(m.tray)
	if dpi == 0 {
		dpi = 96
	}
	scale := float64(dpi) / 96
	x := tr.Left + int32((miniLeft+miniWidth+6)*scale)
	y := tr.Bottom - int32(4*scale)
	dc, _, _ := procGetDC.Call(0)
	c, _, _ := procGetPixel.Call(dc, uintptr(x), uintptr(y))
	procReleaseDC.Call(0, dc)
	if c == 0xFFFFFFFF {
		return 0x1C1C1C
	}
	return uint32(c)
}

func (m *miniPlayer) applyColors() {
	if m.w == nil {
		return
	}
	if m.background != nil {
		// 采样颜色只决定文字明暗；背景始终透出真实任务栏。
		_ = m.background.PutDefaultBackgroundColor(edge.COREWEBVIEW2_COLOR{})
	}
	bg, fg := m.colors()
	m.w.Eval(fmt.Sprintf(`window.__kaishuiMiniColors = [%q, %q]; window.__kaishuiTaskbar && window.__kaishuiTaskbar(%q, %q)`, bg, fg, bg, fg))
}

func (m *miniPlayer) colors() (string, string) {
	r, g, b := m.bg&0xFF, (m.bg>>8)&0xFF, (m.bg>>16)&0xFF
	fg := "#ffffff"
	if (r*299+g*587+b*114)/1000 > 150 {
		fg = "#111111"
	}
	return fmt.Sprintf("rgb(%d,%d,%d)", r, g, b), fg
}

func taskbarCentered() bool {
	if k, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows NT\CurrentVersion`, registry.QUERY_VALUE); err == nil {
		build, _, _ := k.GetStringValue("CurrentBuildNumber")
		k.Close()
		var n int
		fmt.Sscan(build, &n)
		if n > 0 && n < 22000 {
			return false
		}
	}
	k, err := registry.OpenKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Explorer\Advanced`, registry.QUERY_VALUE)
	if err != nil {
		return true
	}
	defer k.Close()
	v, _, err := k.GetIntegerValue("TaskbarAl")
	return err != nil || v == 1
}

func findWindow(class string) uintptr {
	c, _ := syscall.UTF16PtrFromString(class)
	h, _, _ := procFindWindow.Call(uintptr(unsafe.Pointer(c)), 0)
	return h
}

func findChild(parent uintptr, class string) uintptr {
	c, _ := syscall.UTF16PtrFromString(class)
	h, _, _ := procFindWindowEx.Call(parent, 0, uintptr(unsafe.Pointer(c)), 0)
	return h
}

func isWindow(h uintptr) bool {
	if h == 0 {
		return false
	}
	r, _, _ := procIsWindow.Call(h)
	return r != 0
}
