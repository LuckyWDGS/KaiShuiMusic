# 开水音乐：项目评估与挽回方案

评估日期：2026-12-02，基于 `1437125`（v0.2.8）。

## 结论

**能救，不需要推倒重写。** 技术骨架是对的：Go 单二进制内嵌前端、gomobile 让安卓复用同一个服务、Vue 3 + Vite + TS 前端、测试基线全绿。项目"烂"的根源有两个：

1. **产品押错了方向。** 核心卖点是"免登录听会员完整歌曲"，依赖逆向接口和一个第三方公开接口。项目自己的调研（`docs/source-research-20261106.md`）已经查了 15 个开源项目，没有找到新的匿名完整音源。这条路只会越走越窄。
2. **为了在这条窄路上打补丁，播放链路变成了迷宫。** 约 3,400 行代码（占 Go 源码 55%）在做同一件事：证明一段音频是全曲，并防止这个证明在过期、撤销、写盘之间出现竞态。手段包括字符串键缓存、证明票据、播放租约、捕获许可。

建议：**分阶段"绞杀式"重构，每个阶段都能单独发布**；同时把定位从"内置换源听 VIP"改为"插件化聚合播放器"，参照 MusicFree 和洛雪的做法。详细规格见 [技术规格书](tech-spec.md)。

## 1. 现状数据

| 项 | 数值 |
|---|---|
| Go 源码 / 测试 | 6,097 行 / 5,026 行 |
| 前端源码 / 测试 | 4,358 行 / 1,374 行 |
| Android（Java） | 451 行 |
| 播放链路（resolve、proof_lease、cache、audio_disk、stream、gdstudio、netease_catalog、catalog_resolver、playback_hints） | 约 3,377 行 |
| `go test ./...` | 全部通过 |
| `go vet ./...` | 1 个警告（`cmd/kaishui-desktop/window_windows.go:65` unsafe.Pointer，Win32 WndProc 常见写法） |
| 前端 `npm test` / `vue-tsc` | 72/72 通过 / 无错误 |
| Git 历史 | 6 个提交走到 v0.2.8，单个提交跨越多个版本 |
| CI | 无 |

## 2. 问题诊断

### P0：产品层，核心卖点不可持续

- **来源脆弱。** 可播放性依赖 go-music-dl / music-lib 的逆向接口，以及 GD 音乐台公开接口（本机限额 45 次/5 分钟，见 `server/internal/music/gdstudio.go:24`）。任何一方改接口、加签名或限流，"自动换源"就失效。
- **投入产出失衡。** 最近几个版本的工作几乎都花在"验证全曲"和缓存竞态上（见 `docs/playback.md` v0.2.7–v0.2.8 部分），没有新增用户能感知的功能。
- **法律风险集中。** 原版 NeteaseCloudMusicApi 已于 2024-04 归档；MusicFree 不内置任何音源，洛雪也改为让用户自行导入音源脚本。本项目在 README 里直接写"会员歌曲自动换源"并内置实现，仓库和安装包都容易成为投诉对象。

### P1：架构层

| # | 问题 | 位置 | 后果 |
|---|---|---|---|
| A1 | **音源没有抽象边界。** `song.Source == "soda"`、`Extra["playback_provider"] == "gdstudio"` 等平台特判散落在解析、流代理和 API 层 | `resolve.go:306,431,521`、`stream.go:65`、`service.go:28-32` | 加一个本地或 Subsonic 源要同时改三层 |
| A2 | **上游模型直接当领域模型。** `music-lib` 的 `model.Song` 贯穿 API、存储和前端；内部状态塞进 `Extra map[string]string`，还会经 `/api/stream?extra=` 从客户端传回来 | `web/src/api/index.ts:147`、`stream.go:44` | 上游一改字段就全链路受影响；客户端能影响服务端的缓存键 |
| A3 | **"全曲证明"是可变共享状态。** `ttlCache` 既是缓存也存证明（`full:` 键），所以要另加 `proofWrite` 票据、`PlaybackLease`、`audioCapture.guard/valid` 闭包来防竞态 | `proof_lease.go`、`resolve.go:628`、`audio_disk.go:253` | 每修一个竞态就多一层锁；新人几乎看不懂 |
| A4 | **字符串拼接的缓存键。** `resolve:`、`url:`、`probe:`、`full:`、`soda:`、`request:`、`match-search:`，再加 `:via:gdstudio:url-id:` 等后缀 | `resolve.go:117-142` | 键拼错不会报错，只会出现静默的缓存串线（v0.2.8 修的就是这类问题） |
| A5 | **超时不取消。** 上游 SDK 不接受 context，`withTimeout` / `upstreamCall` 超时后只是不再等待，协程继续运行 | `service.go:388`、`resolve.go:158` | 只能用槽位数量掩盖协程堆积 |
| A6 | **硬编码特例。** `canonicalArtist` 里写死 `"zealot周星星"` | 原 `resolve.go:1195` | 匹配规则靠个案修补（本次已改为 `internal/match` 的别名表） |
| A7 | **前端播放器靠令牌防竞态。** 867 行的 store 里有 `loadToken`、`bufferToken`、`preparationToken`、`preparationOwner`、`prefetchToken`、`playIntent`、`recoveryAttempt`、`errorStreak`、`preparingOffset` 等计数器，状态是隐式的 | `web/src/stores/player.ts` | 切歌、预取、恢复交织时难以推理，修一处坏一处 |
| A8 | **安卓音频跑在 WebView 里。** `PlaybackService` 只同步通知栏状态，注释里写明音频焦点由 WebView 管理 | `PlaybackService.java:30-34` | 后台节流、Doze 或 WebView 被回收时会断播；不是 Media3 推荐架构 |
| A9 | **任务栏迷你播放器靠 Win32 定位和取色。** 548 行，放置在任务栏区域并用 `GetPixel` 判断明暗 | `miniplayer_windows.go` | 依赖 Explorer 窗口结构，系统更新容易失效 |

### P1：安全

| # | 问题 | 位置 | 风险 |
|---|---|---|---|
| S1 | `/api/cover?url=` 可以代理任意 URL，包括内网和本机地址；而且请求经 `core.BuildSourceRequest` 构造，会带上该平台的 Cookie | `api/server.go` handleCover | 服务版（`--addr 0.0.0.0`）下同网段任何人都能借它读取内网资源；桌面版下任意网页可用 `<img>` 触发对内网的 GET（不带 Origin 头，CORS 检查拦不住）；配置过平台 Cookie 时，`url` 指向任意域名即可把 Cookie 发过去 |
| S2 | 局域网模式没有认证，修改设置也不区分来源 | `POST /api/settings`、`POST /api/downloads/open` | 同网段设备可以把下载目录改到任意路径、触发下载、弹出资源管理器 |
| S3 | `localHost()` 把任何不带点的主机名都当作本机 | `api/server.go` localHost | 低风险：利用它需要控制局域网 DNS。电视/手机按计算机名访问服务版要靠这条规则，**本次保留**，由阶段 2 的局域网配对令牌兜底 |

### P2：数据与工程

- **音乐库可能整体丢失。** `library.Open` 忽略 JSON 解析错误（`library/store.go:51`），文件损坏时以空库启动，下一次写入会覆盖全部喜欢和歌单。写文件前也没有刷盘，断电可能留下空文件。
- **音乐库有数据竞争。** `Snapshot()` 和每次写入返回的数据与内部状态共用切片底层数组，删除歌单、取消收藏时的原地过滤会改到正在锁外序列化的响应。
- 每次记录播放历史都整文件重写（最多 300 条完整歌曲对象）。
- 设置借用 go-music-dl 的 `core.GetWebSettings()` 存储，和上游配置文件耦合。
- 版本号不一致：`VERSION` 是 0.2.8，`web/package.json` 是 0.2.0；README 写 Go 1.25+，`go.mod` 要求 `go 1.27.3`。
- 文档写成了实验日志：README 和 `docs/playback.md` 里是单次测量数据和指向不入库的 `dist/` 文件的链接，没有架构文档和 API 文档。
- `lucide-vue-next` 已废弃（npm 提示改用 `@lucide/vue`）；`music-lib` 依赖的是伪版本号。
- `library` 包没有测试。

## 3. 值得保留的资产

- **三端一套后端。** 桌面内嵌、服务版和 gomobile 共用 `internal/app`，这是项目最有价值的结构决定。
- **先到先显示的聚合搜索。** NDJSON 流式返回（`service.go:265`），体验好。
- **音频容器时长探测。** 覆盖 FLAC、WAV、MP3（Xing/VBRI/CBR）、MP4 mvhd 和 Ogg（原 `resolve.go:740-931`），是纯函数，价值高。本次已拆成 `internal/audioprobe`。
- **跨平台同曲匹配规则。** 版本标记、合作歌手拆分和时长容差（原 `resolve.go:1118-1199`）。本次已拆成 `internal/match`。
- **安全意识。** 用 Host/Origin 校验防 DNS 重绑定，方向正确。
- **界面。** 封面取色、唱盘界面和 PC/手机/电视布局切换。

## 4. 同类项目对照

| 项目 | 技术栈 | 音源策略 | 可借鉴 |
|---|---|---|---|
| [MusicFree](https://github.com/maotoumao/MusicFree) | React Native（安卓/鸿蒙）+ 独立桌面版，AGPL-3.0 | **不内置音源**，全部来自插件（`.js` + `.json` 描述）。插件只负责输入输出，分页和缓存由宿主处理 | 插件协议与宿主职责划分，最接近本项目应走的方向 |
| [洛雪音乐 lx-music-desktop](https://github.com/lyswhut/lx-music-desktop) | Electron + Vue | 用户导入自定义源脚本：脚本注册 `EVENT_NAMES.request` 处理 `musicUrl`，再用 `send(inited)` 声明支持的源和音质 | 只把"取播放地址"交给脚本，搜索、歌词、榜单仍由宿主负责 |
| [SPlayer](https://github.com/imsyy/SPlayer) | Electron + Vue，AGPL-3.0 | 依赖 NeteaseCloudMusicApi，单平台、可登录 | 逐字歌词、桌面/任务栏歌词、本地音乐库 |
| [AlgerMusicPlayer](https://github.com/algerkong/AlgerMusicPlayer) | Electron + Vue 3 + naive-ui + Pinia | 网易云，加 `@unblockneteasemusic/server` 解灰 | 解锁作为可选模块、远程控制 |
| [Listen 1](https://github.com/listen1/listen1_desktop) | Electron，MIT | 内置多平台接口 | **反面教材**：2025-04 后基本停更，AUR 维护者称无人维护，内置多平台接口的维护成本拖垮了项目 |
| [go-music-dl](https://github.com/guohuiyuan/go-music-dl) | Go，AGPL-3.0 | 内置多平台逆向 | 继续作为"遗留适配器"使用，但不能让它的模型渗入领域层 |
| [NeteaseCloudMusicApi](https://github.com/Binaryify/NeteaseCloudMusicApi) / Enhanced | Node | 原仓库 2024-04 归档，社区 Enhanced 分支继续维护 | 法律风险的现实案例 |
| [UnblockNeteaseMusic/server](https://github.com/UnblockNeteaseMusic/server) | Node | 多源匹配解灰 | 匹配思路；Rust 重写版 2024 年后停滞 |

桌面壳：Tauri 2 社区更大、包更小，Wails v3（Go）能保持单语言，但截至 2026 年下半年各方资料对其成熟度说法不一（alpha/beta）。当前 go-webview2 壳能用，**不是瓶颈，不建议现在换**，等 Wails v3 正式版后再评估。

安卓：官方推荐把播放器放进 Media3 `MediaSessionService`，界面通过 `MediaController` 控制（[Android 文档](https://developer.android.com/media/media3/session/background-playback)）。WebView 只负责界面。

## 5. 挽回方案

### 5.1 定位调整（2026-12-02 已选定 B：插件化）

决定：采用方案 B。插件运行时提前到阶段 1 之后实施；go-music-dl 与 GD 音乐台能力暂时继续内置（标为"遗留来源"），等插件生态能覆盖常用场景后再用 build tag 改为可选编入。

| 方案 | 说明 | 维护成本 | 法律风险 |
|---|---|---|---|
| A：维持现状 | 继续内置免登录会员换源 | 高，且持续上升 | 高 |
| **B：插件化（推荐）** | 宿主只内置本地音乐、Subsonic/Navidrome、WebDAV 等合规来源；在线平台以插件形式由用户自行安装。现有 go-music-dl 能力包装成一个可选插件，用 build tag 控制是否编入 | 宿主低，插件可由社区维护 | 低 |
| C：折中 | 保留内置平台的搜索、歌词和榜单，只把"换源取全曲"移入可选插件 | 中 | 中 |

### 5.2 重构路线（绞杀式，每阶段可单独发布）

| 阶段 | 内容 | 产出 | 工作量 |
|---|---|---|---|
| **0 止血** | S1、S2 安全修复，音乐库损坏保护与竞争修复，版本号统一，加 CI | **本次已完成**，见下 | 1 天 |
| **1 拆分纯逻辑** | 拆出 `audioprobe`、`match` 包（**本次已完成**）；定义领域类型 `Track`/`TrackRef` 和 `Provider` 接口；把 go-music-dl 包成第一个 Provider 适配器 | 平台特判集中到适配器 | 3–5 天 |
| 2 重写播放链路 | 用不可变的 `VerifiedStream` 记录替代证明、租约和票据；音频缓存改为"写临时文件 → 提交时校验 → 原子改名"；`/api/stream` 改为服务端签发的不透明令牌，客户端不再回传 `extra` | 删除约 1,500 行 | 1–2 周 |
| 3 存储 | 音乐库和设置迁到 SQLite（`modernc.org/sqlite` 已是间接依赖，纯 Go）；自动从 `library.json` 迁移；摆脱 `core.GetWebSettings` | 可增量写、可迁移 | 3–5 天 |
| 4 前端播放器 | 拆成 `AudioEngine`（双音轨）+ 显式状态机 + 纯函数队列 + 预取器；平台适配层 | 去掉令牌计数器 | 1 周 |
| 5 安卓 | Media3 ExoPlayer + `MediaSessionService`，WebView 经 JS 桥控制 | 后台播放稳定 | 1 周 |
| 6 插件系统 | 用 goja 运行 JS 插件，协议参考 MusicFree（search / getMediaSource / getLyric 等）；内置本地、Subsonic Provider | 方案 B 落地 | 2 周 |
| 7 桌面壳 | Wails v3 正式发布后评估迁移；迷你播放器改用 Windows 缩略图工具栏（ITaskbarList3）或独立悬浮窗 | 降低 Win32 维护量 | 待定 |

选定方案 B 后的调整：阶段 6 的 **JS 插件运行时提前为阶段 1.5**（**本次已完成**），紧接 `provider` 接口落地；阶段 6 只剩本地音乐与 Subsonic 等合规内置来源。go-music-dl 适配器和 build tag 开关并入阶段 2 的播放链路重写。

### 5.3 本次已落地（阶段 0 + 阶段 1 前半 + 阶段 1.5）

- **S1**（`server/internal/api/cover.go`，基于新的 `internal/netguard`）：`/api/cover` 只允许 http/https。解析域名后检查，拒绝回环、私有、链路本地、CGNAT 等地址，并直接连接检查过的 IP（防 DNS 重绑定）；每次重定向重新检查，最多 3 次；只返回栅格图片（不含 SVG，否则 SVG 里的脚本能在应用自己的源上运行），并加 `nosniff` 和沙箱 CSP；上限 10 MiB；不再转发平台 Cookie。受保护的客户端**不使用代理**：代理会再解析一次域名，DNS 重绑定可借此连到本机。
- **S2**：`POST /api/settings` 和 `POST /api/downloads/open` 只接受本机请求：TCP 对端必须是回环地址；带 `Origin` 时也必须是本机页面；请求体必须是 JSON（415），跨站页面无法用不经预检的"简单请求"打到这些接口。下载目录必须是绝对路径，保存时自动创建。`Origin: null`（沙箱 iframe、`file://` 页面）原先能通过 CORS 检查，现已拒绝。
- **音乐库**（`server/internal/library/store.go`）：解析失败时把原文件改名为 `library.json.corrupt-<时间戳>` 留档，再以空库启动并记录日志；写入改为"临时文件 → 刷盘 → 原子改名"；返回给调用方的数据改为独立副本，空列表仍输出 `[]`。新增 4 个测试。
- **拆包**：`internal/audioprobe`（容器时长探测）和 `internal/match`（同曲匹配、时长容差）成为不依赖上游 SDK 的纯函数包。`resolve.go` 从 1,206 行降到 953 行，行为不变；原有测试迁入新包，另补 ID3、VBRI、尾部 mvhd、Opus/Vorbis 和短输入不崩溃等用例。写死在代码里的歌手别名改为别名表。
- **版本号**：`web/package.json` 与 `VERSION` 对齐为 0.2.8；README 和构建脚本的环境要求改为 Node.js 20.19+、Go 1.27+，与 Vite 8 和 `go.mod` 一致。
- **CI**（`.github/workflows/ci.yml`）：Linux 上 `go vet` + `go test -race`，Windows 上 `go test` 并构建桌面版和服务版，前端 `npm test` + `npm run build`（含类型检查）。
- **Provider 接口**（`server/internal/provider`）：统一的 `Track`/`Stream`/`Lyric` 类型，`Searcher`/`Streamer`/`Lyricist` 能力接口和并发安全的 `Registry`。插件已经走这条接缝；go-music-dl 适配器留到阶段 2。
- **插件系统（阶段 1.5，规格见 tech-spec 第 11 节）**：
  - `server/internal/plugin`：goja 运行时，兼容 MusicFree 的 `search` / `getMediaSource` / `getLyric`，内置精简 axios；每个插件独立 VM，加载 3 秒、调用 10 秒上限，正则匹配 2 秒上限，卡死的插件标记为损坏而不是拖住后续请求；网络只经 netguard，加 `hosts` 白名单、每次调用 20 个请求、8 MiB 响应上限。
  - `server/internal/music/plugins.go`：插件结果进入默认单曲搜索（先到先显示）、歌词、直接播放（取流后照常探测和全曲验证；目录没给时长时要求实测 ≥ 65 秒）和自动换源；插件来源的探测与流代理只走 netguard 客户端，不带平台 Cookie；插件来源不支持下载。
  - `server/internal/api/plugins.go`：`GET/POST /api/plugins`、`DELETE /api/plugins/{id}`、`POST /api/plugins/{id}/enabled`，管理操作仅限本机；`/api/sources` 增加 `plugins`。
  - 前端设置页新增"音源插件"卡片（URL / 本地文件安装、启停、删除），插件名称进入来源名称表；关于页把 GD 音乐台和 go-music-dl 标为"遗留内置来源"。
  - 实现后经过多轮"多视角审查 → 每条发现两名核实者尝试推翻 → 修复并补回归测试（先确认不修就失败）"：
    - 第一轮（6 个）：`Origin: null` 绕过 CORS；封面代理返回 SVG 造成同源 XSS；灾难性回溯正则无法中断；环境代理导致 DNS 重绑定；插件"没有播放地址"被当成暂时失败；`supportedSearchType` 未生效。
    - 第二轮（7 个）：流代理原样转发 `audio/mpeg, text/html` 这类类型，插件可在应用源上执行脚本（高危）；本机与局域网的全球 IPv6 地址被当成公网；Clash/sing-box 假 IP 模式下所有封面 403；病态源码让编译卡住数小时且无法取消；超时时机不巧导致插件被误标损坏；不同插件 ID 冲突时静默覆盖；换源失败把原曲时长借给插件歌曲；设置页错误状态不清除。
    - 第三轮（6 个，另新增 API 级端到端测试 `api/plugins_e2e_test.go`）：带标签模板深链让编译器栈溢出、整个进程崩溃（高危）；可选链绕过编译代价估算；特殊抛出对象让插件被误标损坏；sing-box 假 IPv6 答案导致封面 403；逐个地址拨号丢失 Happy Eyeballs，IPv6 不通时封面超时；删除插件后同 ID 的新插件拿到旧插件的缓存录音。
    - 第四轮（只审第三轮改动，3 个）：深度嵌套的正则字面量绕过编译检查、让进程崩溃（高危，仅恶意插件）；仍有读者时被清除的磁盘缓存条目重启后复活；`message` getter 让插件被误标损坏。发现数从 6、7、6 降到 3，且都只涉及恶意构造的输入，审查到此收敛。
  - 威胁模型边界：恶意插件仍能让程序崩溃（goja 无内存上限，运行时 `eval` 不经过编译检查），这一点不再逐个修补，规格书 11.1 已写明。为此加了**崩溃标记**：加载插件时程序崩溃，下次启动会跳过它并显示为已停用，不会每次启动都崩溃。已用真实进程验证（第一次启动内存耗尽退出，第二次正常启动并能在设置里删除）。
  - 本地冒烟测试（离线插件、临时数据目录）：安装、`/api/sources`、只搜插件和默认搜索的 NDJSON 分块、歌词、停用后不再出现在搜索里、删除、拒绝下载（400）、`text/plain` 安装被拒（415）、`Origin: null` 安装被拒（403），全部符合预期。
