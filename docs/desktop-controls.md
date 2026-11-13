# Windows 任务栏播放器控制

## v0.2.5 透明背景修复

v0.2.4 的独立原生窗口恢复了实际点击，用户已确认按钮可触发，但出现整块黑底。WebView2 的 `DefaultBackgroundColor` 仍为不透明，且新顶层宿主没有开启 alpha 合成。v0.2.5 将浏览器背景设为完全透明，并通过空区域的 `DwmEnableBlurBehindWindow` 开启宿主透明合成，DWM 合成状态变化时重新应用。任务栏采样色只用于文字明暗。

采用与 [tao](https://github.com/tauri-apps/tao/blob/d12848aabf0263b1ed5436fd8dcead054c2ba5d9/src/platform_impl/windows/window.rs#L1218-L1230) / [wry](https://github.com/tauri-apps/wry/blob/5006b49b3a643b5544263ff9863b797a810d549b/src/webview2/mod.rs#L474-L476) 相同的两层透明处理。窗口仍是正常接收输入的普通工具窗口，不使用色键、`WS_EX_LAYERED` 或 `WS_EX_TRANSPARENT`；WebView2 的 Show / Hide 同步保持不变。

本机正式构建前后的任务栏截图确认：不透明矩形已消失，原有任务栏渐变连续透过 mini。只读 `WindowFromPoint` 检查确认各控件区域仍命中可见、启用的 Chromium 输入窗口。桌面端测试、前端类型检查与生产打包通过；运行进程和 `/api/ping` 均确认为 v0.2.5，三个桌面版入口的 SHA-256 一致。本次未重新执行物理鼠标验收，不能把命中窗口检查等同于按钮操作测试。

## v0.2.4 原生输入修复

用户在实际运行 v0.2.3 时仍反馈整组按钮无法点击。运行时检查确认，300 × 48 的迷你窗口是 Explorer `Shell_TrayWnd` 的跨进程子窗口，按钮位置的 `WindowFromPoint` 则指向 WebView2 的 `Chrome_RenderWidgetHostHWND`。此前仅给外层宿主处理 `WM_MOUSEACTIVATE`，没有验证 Chromium 接收真实点击的路径；浏览器页面内的按钮测试也不能替代这项验证。

当前 mini 改为本进程创建的独立无边框工具窗口，保留原来的任务栏位置与布局，直接嵌入 `edge.Chromium`。程序显示、跟随任务栏位置时不激活窗口；用户实际点击时允许正常激活与焦点进入 WebView2。mini 不属于主窗口的 owned window，主窗口最小化时仍能操作。Explorer 重建后只重新定位任务栏，复用现有 mini。隐藏任务栏与前台全屏场景另行判断可见性。

另一个已确认的依赖缺陷是第二个 `go-webview2.WebView` 的 `Bind` 回复进入自身 dispatch 队列，而唯一运行的主窗口消息循环只处理主窗口队列。改用直接 Chromium 宿主后，mini 的 `colors` 在页面内返回完成的 Promise，`show` 通过 WebMessage 回到主 UI 线程，避免依赖第二个未运行的队列。四个播放控件仍通过原来的 BroadcastChannel 连接真实播放器状态。

已准备原生验收工具 `KaiShuiMiniQA.exe`，需要显式编译、单独启动：它运行真实产品主页面和 mini，并读取隔离数据目录里的完整音频缓存；普通 `go test` 不会打开可见窗口。测试专用本地调试端口与播放记录注入只存在于 `_test.go` 构建，不进入交付程序。该工具尚未完成真实鼠标验收；v0.2.4 按钮可触发来自用户的实机反馈。

## v0.2.2 历史修复与验证边界

用户反馈任务栏迷你播放器显示歌曲，但上一首、播放/暂停、下一首、喜欢按钮点击无反应。截图作为故障定位依据，沿用现有布局和图标，无需新的设计参考。

主窗口持有播放队列、实际音频和本地喜欢列表。迷你播放器通过同源 BroadcastChannel 发送指令并接收真实状态，不自行播放或提前假设操作成功。四个按钮及其暂停、播放、喜欢、取消喜欢状态都保留现有行为。

| 入口 | 状态归属与行为 | 验证方式 |
| --- | --- | --- |
| 上一首 / 下一首 | 主播放器切换队列，并同步歌曲与播放状态 | 双页面产品 UI 检查主窗口和迷你窗口的歌曲一致 |
| 播放 / 暂停 | 主播放器改变播放意图与音频状态，再同步图标 | 双页面产品 UI 检查两边图标一致，单击只发一条命令 |
| 喜欢 | 本地音乐库保存后同步喜欢状态 | 隔离测试 API 验证添加及取消喜欢，不修改用户音乐库 |

原生窗口输入和资源管理器重建涉及跨窗口状态，按较高风险检查。原有子窗口没有处理 `WM_MOUSEACTIVATE`，默认会将消息传给父窗口 `Shell_TrayWnd`；父窗口若返回 `MA_NOACTIVATEANDEAT`，该次点击就会被丢弃。现在迷你窗口直接返回 `MA_NOACTIVATE`，保留鼠标消息且不要求激活任务栏或主窗口。

位置刷新使用 `SetWindowPos(HWND_TOP, ..., SWP_NOACTIVATE)`，使迷你窗口保持在任务栏兄弟窗口之前，避免只更新位置却留下被覆盖的输入区域。每次子窗口挂钩独立保存原窗口过程，旧窗口销毁时也只清理自身句柄，防止资源管理器重建期间旧回调影响新窗口。

官方语义依据：[WM_MOUSEACTIVATE](https://learn.microsoft.com/en-us/windows/win32/inputdev/wm-mouseactivate)、[SetWindowPos](https://learn.microsoft.com/en-us/windows/win32/api/winuser/nf-winuser-setwindowpos)。这些语义解释了可导致症状的路径，未采集用户当前 Explorer 的实际返回值，不能据此认定只有这一种原因。

## 验证边界

产品前端使用两个真实无头 Chromium 页面验证六次操作：暂停、播放、下一首、上一首、喜欢、取消喜欢。所有指令都只发送一次，主窗口与迷你窗口状态一致，无页面错误。音频与 API 测试数据仅存在于忽略提交的 `dist/playback-qa/mini-controls.cjs`，不会写入运行时产品或用户音乐库。

原生测试使用专门创建的隐藏 Win32 父子窗口，不操作用户任务栏。它能够核验窗口消息分发和旧窗口过程隔离；真实 Windows 任务栏上的物理点击仍需与此分开记录，不能用浏览器点击代替原生输入验证。

`go test ./cmd/kaishui-desktop -run TestMini -count=1` 的 3 项测试通过，前端类型检查、生产构建与 Windows v0.2.2 打包通过。该次构建的 `KaiShuiMusic.exe`、`KaiShuiMusic-0.2.2.exe` 和 `KaiShuiMusic-full.exe` 内容相同。v0.2.3 保留这些修复，当前文件名与升级步骤见 [README](../README.md#构建-pc-版)；版本化文件不会覆盖仍在运行的进程。
