# 开水音乐技术规格书（重构目标版）

版本：1.0 草案，2026-12-02。现状与问题见 [评估报告](assessment.md)。本文描述重构完成后的目标形态，并标出每一部分对应的实施阶段。

## 1. 范围

### 1.1 产品目标

- 打开即听：不需要账号，本机保存喜欢、历史和歌单。
- 一套后端服务三端：Windows 桌面、局域网服务版（浏览器/电视）、Android APP。
- 音源可扩展：新增或替换来源不需要修改播放核心。
- 只播放经过验证的完整音频；验证不通过就明确告诉用户，而不是播放试听片段。

### 1.2 非目标

- 不做账号体系或云同步（后续可通过 WebDAV 导出导入实现）。
- 宿主程序不承诺任何在线平台的会员内容可用（见第 11 节插件化）。

### 1.3 支持平台

| 端 | 要求 |
|---|---|
| Windows 桌面 | Windows 10 1809+ / 11，WebView2 运行时 |
| 服务版 | Windows / Linux / macOS，单二进制 |
| Android | 7.0+（minSdk 24），targetSdk 35 |
| Android TV | 复用 Android APP，补 Leanback 入口（后续） |

## 2. 总体架构

```
┌──────────────────────── web/（Vue 3 + Vite + TS）────────────────────────┐
│ views / components / layouts（PC、Mobile、TV）                            │
│ stores：player（状态机外观）· queue（纯函数）· library · settings         │
│ engine：AudioEngine 接口 ─┬─ HtmlAudioEngine（双音轨，桌面/浏览器）        │
│                           └─ NativeAudioEngine（Android JS 桥 → Media3）  │
│ platform：desktop（窗口控制、托盘）· android · web                        │
└──────────────────────────────┬───────────────────────────────────────────┘
                               │ HTTP JSON /api/v1，搜索为 NDJSON 流
┌──────────────────────────────┴──── server/（Go）─────────────────────────┐
│ internal/api        仅做传输：路由、参数校验、错误码、鉴权                 │
│ internal/app        组装、配置、生命周期、日志                             │
│ internal/catalog    聚合搜索、推荐流、歌单/专辑/榜单详情                   │
│ internal/playback   Resolver（候选与换源）· Verifier · StreamSession       │
│ internal/library    喜欢 / 历史 / 歌单（SQLite）                           │
│ internal/store      SQLite 连接、迁移、元数据缓存、音频缓存索引            │
│ internal/provider   Provider 接口与注册表                                  │
│   ├─ local          本地音乐目录                                           │
│   ├─ subsonic       Subsonic / Navidrome                                   │
│   ├─ plugin         JS 插件运行时（goja）                                  │
│   └─ legacy/…       go-music-dl、GD 音乐台适配器（build tag 控制）          │
│ internal/audioprobe 容器时长探测（纯函数，已完成）                         │
│ internal/match      同曲匹配规则（纯函数，已完成）                         │
│ cmd/kaishui-desktop · cmd/kaishui · mobile（gomobile）                     │
└──────────────────────────────────────────────────────────────────────────┘
```

依赖方向只能自上而下：`api → catalog/playback/library → provider/store → audioprobe/match`。`provider` 以外的包不得 import `go-music-dl` 或 `music-lib`。

## 3. 领域模型（阶段 1）

```go
// TrackRef 是曲目在某个来源中的身份。
type TrackRef struct {
    Provider string `json:"provider"` // "netease"、"local"、"plugin:xxx"
    ID       string `json:"id"`
}

type Track struct {
    Ref        TrackRef  `json:"ref"`
    Title      string    `json:"title"`
    Artists    []string  `json:"artists"`
    Album      string    `json:"album,omitempty"`
    AlbumRef   *TrackRef `json:"album_ref,omitempty"`
    DurationMs int       `json:"duration_ms"`
    CoverURL   string    `json:"cover_url,omitempty"`
    Flags      Flags     `json:"flags"` // VIP、Explicit、Preview 等布尔位
}

// StreamCandidate 是 Provider 给出的一个可尝试的播放地址，尚未验证。
type StreamCandidate struct {
    Track       Track
    URL         string
    Header      http.Header
    ExpiresAt   time.Time
    Quality     Quality // standard | high | lossless
    Encrypted   bool    // 需要整段下载后解密（汽水）
}

// VerifiedStream 是通过验证的不可变记录，播放和缓存只认它。
type VerifiedStream struct {
    Token      string    // 服务端签发的随机 ID，客户端只拿到它
    Origin     TrackRef  // 用户点的那首
    Source     TrackRef  // 实际播放的那首（换源后不同）
    URL        string
    Header     http.Header
    DurationMs int       // 来自 audioprobe 的实际时长
    Format     string
    ExpiresAt  time.Time // min(地址过期时间, 验证时间 + 3 分钟)
}
```

- Provider 回调自己所需的数据（插件原始条目、平台哈希）放在 `Track.Ext`，原样回传给该 Provider，并视为不可信输入。**解析器内部状态（换源标记、实际取流 ID 等）不得放进 `Ext`**，缓存键和播放证明也不得由 `Ext` 推导。代码实现见 `server/internal/provider`。
- 旧 API 期间由 `legacy` 适配器在 `model.Song` 与 `Track` 之间转换。

## 4. Provider 接口（阶段 1 定义，阶段 6 扩展）

```go
type Provider interface {
    Info() Info // ID、名称、版本、能力列表
}

// 以下能力按需实现，宿主通过类型断言发现。
type Searcher   interface { Search(ctx context.Context, q Query) (Page[Track], error) }
type Streamer   interface { Streams(ctx context.Context, ref TrackRef, q Quality) ([]StreamCandidate, error) }
type Lyricist   interface { Lyric(ctx context.Context, ref TrackRef) (Lyric, error) }
type Collector  interface {
    Playlist(ctx context.Context, id string, page int) (Collection, error)
    Album(ctx context.Context, id string) (Collection, error)
    Charts(ctx context.Context) ([]CollectionInfo, error)
}
type LinkParser interface { ParseLink(ctx context.Context, link string) (LinkResult, error) }
```

约束：

- 所有方法接收 `context.Context`。包装不支持 context 的旧 SDK 时，适配器必须用有界工作池执行，并在超时后返回 `context.DeadlineExceeded`，池大小即协程上限。
- 注册表记录每个 Provider 最近 100 次调用的成功率和 p50/p95 延迟；连续失败超过阈值时熔断 60 秒，`/api/v1/diagnostics` 可查看。
- 平台特判（汽水解密、GD 限流、网易目录 ID）全部留在各自适配器里。

## 5. 播放链路（阶段 2）

### 5.1 流程

```
POST /api/v1/play {ref, failed_token?}
  │
  ├─ 1. 音频缓存命中（按 Origin 查索引）→ 直接签发本地令牌
  ├─ 2. 单飞：同一 Origin 同时只有一次解析
  ├─ 3. 候选：原平台 Streams()；600 ms 后对冲启动跨平台匹配（match 包打分，每平台最多 3 个）
  ├─ 4. 验证：audioprobe 读首 16 KiB（必要时加尾部 64 KiB）→ 实际时长与目录时长在容差内 → 非试听
  └─ 5. 生成 VerifiedStream，存入内存表，返回 {token, track, switched, expires_at}

GET /api/v1/stream/{token}   （支持 Range）
  ├─ 令牌有效 → 代理上游；完整 200 或从 0 开始的 Range 同时写入缓存临时文件
  └─ 令牌过期 → 410，客户端重新调用 /play
```

### 5.2 音频缓存提交规则

取代现有的证明票据、播放租约和捕获许可：

1. 只有响应从第 0 字节开始、且声明了总长度时才写临时文件。
2. 收到 EOF 后检查：已写字节数等于总长度，且 `audioprobe` 对完整文件给出的时长与 `VerifiedStream.DurationMs` 一致。
3. 两项都满足才原子改名并写入 SQLite 索引；否则删除临时文件。
4. 提交只取决于"实际收到了什么"，与令牌是否过期无关，所以不需要任何租约。
5. 容量上限默认 512 MiB，按最后访问时间淘汰；同时进行的写入最多 2 个。

### 5.3 失败处理

- 客户端解码失败时调用 `/play` 并带上 `failed_token`：服务端把该 Source 加入 10 分钟黑名单、删除对应缓存文件，再排除它重新解析。
- 错误码：

| code | HTTP | 可重试 | 含义 |
|---|---|---|---|
| `no_full_source` | 404 | 否 | 所有候选都已确认是试听、截断或不存在 |
| `source_unavailable` | 503 | 是 | 超时、网络错误、熔断 |
| `rate_limited` | 429 | 是 | 带 `retry_after_ms` |
| `invalid_request` | 400 | 否 | 参数错误 |

### 5.4 时间预算

| 阶段 | 上限 |
|---|---|
| 整次解析 | 12 s |
| 单平台取地址 | 5 s |
| 匹配用搜索 | 3 s |
| 单次探测 | 2 s |
| 对冲延迟 | 600 ms（VIP 曲目或失败重试时为 0） |

## 6. HTTP API v1（阶段 2 起）

约定：JSON 请求和响应；错误统一为 `{"error":{"code","message","retryable"}}`；分页用 `cursor`；旧 `/api/*` 保留一个次版本周期后删除。

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/v1/ping` | 版本、构建信息 |
| GET | `/api/v1/providers` | 已注册来源及能力、健康状态 |
| GET | `/api/v1/search?q=&type=&providers=` | NDJSON，每行一个来源的结果 |
| GET | `/api/v1/feed?cursor=` | 推荐流 |
| GET | `/api/v1/stations`、`/api/v1/stations/{id}` | 听歌模式 |
| GET | `/api/v1/collections/{kind}/{provider}/{id}` | 歌单 / 专辑 / 榜单详情 |
| POST | `/api/v1/play` | 解析并签发播放令牌 |
| GET | `/api/v1/stream/{token}` | 音频流，支持 Range |
| GET | `/api/v1/lyric/{provider}/{id}` | 歌词 |
| GET | `/api/v1/cover?u=` | 封面代理（已加 SSRF 防护） |
| GET/PUT/DELETE | `/api/v1/library/...` | 喜欢、历史、歌单 |
| GET/PUT | `/api/v1/settings` | 设置（仅本机或已配对设备） |
| GET | `/api/v1/diagnostics` | 来源健康、缓存占用、最近错误 |

接口用 OpenAPI 3.1 描述，放在 `server/api/openapi.yaml`，前端类型由它生成，替代手写的 `web/src/types.ts`。

## 7. 存储（阶段 3）

使用 `modernc.org/sqlite`（纯 Go，已是间接依赖，gomobile 可用），开启 WAL。

```sql
CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY);
CREATE TABLE tracks (provider TEXT, id TEXT, data JSON, updated_at INTEGER, PRIMARY KEY (provider, id));
CREATE TABLE likes (provider TEXT, id TEXT, liked_at INTEGER, PRIMARY KEY (provider, id));
CREATE TABLE history (seq INTEGER PRIMARY KEY AUTOINCREMENT, provider TEXT, id TEXT, played_at INTEGER);
CREATE TABLE playlists (id TEXT PRIMARY KEY, name TEXT, created_at INTEGER, updated_at INTEGER);
CREATE TABLE playlist_items (playlist_id TEXT, position INTEGER, provider TEXT, id TEXT, PRIMARY KEY (playlist_id, position));
CREATE TABLE saved_collections (kind TEXT, provider TEXT, id TEXT, data JSON, saved_at INTEGER, PRIMARY KEY (kind, provider, id));
CREATE TABLE settings (key TEXT PRIMARY KEY, value JSON);
CREATE TABLE meta_cache (key TEXT PRIMARY KEY, value BLOB, expires_at INTEGER);
CREATE TABLE audio_cache (origin TEXT, source TEXT, path TEXT, size INTEGER, duration_ms INTEGER, format TEXT,
                          created_at INTEGER, accessed_at INTEGER, PRIMARY KEY (origin, source));
```

- 历史保留最近 1,000 条，超出部分在写入时清理。
- 首次启动检测到 `library.json` 时导入，原文件改名为 `library.json.migrated` 保留。
- 设置不再写入 go-music-dl 的配置文件；`legacy` 适配器需要的下载目录由宿主传入。

数据目录：

```
%AppData%\KaiShuiMusic\          （Android 为 APP 私有目录）
├─ kaishui.db
├─ cache\audio\<sha256>.audio
├─ plugins\<id>\{manifest.json, index.js}
├─ logs\kaishui-YYYYMMDD.log    （保留 7 天）
└─ downloads\
```

## 8. 前端（阶段 4）

### 8.1 播放器状态机

替代现有的多个令牌计数器。状态只有一个来源，所有异步结果都带上发起时的 `requestId`，不匹配就丢弃。

| 状态 | 进入条件 | 可接收事件 |
|---|---|---|
| `idle` | 启动或清空队列 | `PLAY(index)` |
| `resolving` | 调用 `/play` | `RESOLVED`、`FAILED`、`PLAY`、`STOP` |
| `buffering` | 拿到令牌、音轨加载中 | `CAN_PLAY`、`MEDIA_ERROR`、`STALL_TIMEOUT` |
| `playing` | 音轨开始播放 | `PAUSE`、`ENDED`、`MEDIA_ERROR`、`SEEK`、`PLAY` |
| `paused` | 用户暂停 | `RESUME`、`PLAY`、`SEEK` |
| `recovering` | 媒体错误，带 `failed_token` 重新解析（每首最多 1 次） | `RESOLVED`、`FAILED` |
| `error` | 恢复失败 | 自动按方向跳下一首（连续 5 首失败则停下并提示） |

### 8.2 模块划分

- `engine/AudioEngine.ts`：`load(url)`、`preload(url)`、`play()`、`pause()`、`seek(t)`、`swap()` 和事件。HTML 实现保持双音轨预缓冲；Android 实现走 JS 桥。
- `player/queue.ts`：纯函数（下一首、上一首、随机、单曲循环、播放历史游标），不碰 DOM，可直接单元测试。
- `player/prefetch.ts`：当前曲目进入 `playing` 后才预取下一首；页面预热只占一个解析位。
- `stores/player.ts`：只做状态机与 Pinia 的胶水，目标 300 行以内。

### 8.3 依赖

- `lucide-vue-next` 换成 `@lucide/vue`。
- 测试继续用 `node:test`；新增纯函数模块直接测试，不需要启动 Vite。

## 9. Android（阶段 5）

- 播放器移到原生：Media3 ExoPlayer，运行在 `MediaSessionService`（`foregroundServiceType="mediaPlayback"`）。
- WebView 只负责界面，通过 `addJavascriptInterface` 暴露 `KaiShuiNative.load/play/pause/seek/preload`；播放状态通过 `evaluateJavascript` 派发 `kaishui:media` 事件回页面。
- 前端检测到 `KaiShuiNative` 时使用 `NativeAudioEngine`，其余逻辑不变。
- Go 服务继续以 gomobile 方式在进程内运行，流地址仍是 `http://127.0.0.1:<port>/api/v1/stream/{token}`。
- 开启播放恢复：声明媒体按钮接收器，实现 `onPlaybackResumption()`。

## 10. Windows 桌面（阶段 7）

- 保留 go-webview2；Win32 代码收进 `internal/desktop/win`，`cmd/kaishui-desktop` 只做组装。
- 迷你播放器：评估改用任务栏缩略图工具栏（`ITaskbarList3::ThumbBarAddButtons`）和系统媒体控制（SMTC），减少对 Explorer 窗口结构的依赖；现有悬浮实现保留为可选项。
- Wails v3 正式版发布后再评估迁移（单语言、自动生成 TS 绑定）。

## 11. 插件（方案 B，2026-12-02 选定，提前实施）

宿主不内置插件，也不内置插件仓库地址；用户从本地文件或 URL 安装。现有 go-music-dl / GD 音乐台能力暂时保留为"遗留来源"，两者通过同一个 `provider.Registry` 并存。

### 11.1 运行时

- 引擎：goja（纯 Go，gomobile 可用）。每个插件一个独立 VM，调用用互斥锁串行。
- 模块格式：CommonJS。支持 `module.exports = {...}` 与 `exports.x = ...`，ESM 编译产物的 `exports.default` 也接受。
- `require(name)`：仅 `"axios"` 返回宿主提供的精简实现（见 11.5），其它名字抛出 `Error("插件运行时不提供模块 <name>")`。
- 全局对象：`console.log/info/warn/error`（写入服务日志，带插件 ID 前缀，单条截断到 500 字符，每次调用最多 200 条）；`env = { appVersion, os: "kaishui", lang: "zh-CN", getUserVariables: () => ({}) }`。不提供 `setTimeout`、`fetch`、文件系统。
- 加载：脚本须在 3 秒内执行完；`platform` 必须是非空字符串；`search` 与 `getMediaSource` 至少导出一个函数。加载阶段（顶层代码）不能发起网络请求，因为此时还没读到 `hosts` 白名单。`LoadAll` 并行加载（最多 4 个），每个插件单独限时；超时的记为"加载超时"、不注册，不会卡住启动。`Install` 用同样的时限，超时或请求取消时不写任何文件。
- 编译：goja 编译某些结构（如超长的 `1+1+…+1` 链或 `a?.b?.b…` 可选链）是平方复杂度，且编译阶段无法中断；过深的左递归链（如连续的带标签模板）会让编译器递归到 Go 栈溢出，直接杀死进程。因此先线性解析，再估算编译代价并检查语法树深度（上限 10000，与 goja 解析器的嵌套上限一致；实测常见打包产物只有 30–100 层），超限直接拒绝；全进程同时最多 2 个编译，等待名额时响应取消。
- 异常：插件抛出的对象不在 Go 侧转成字符串（它的 `toString` 可能再抛错或死循环），只在受保护的 JS 环境里取 `message`，取不到时显示"未知错误"；这类异常只让本次调用失败，不标记插件损坏。
- 调用：每次调用 10 秒上限，超时同时中断 VM（`Interrupt`）并取消进行中的 HTTP 请求；调用栈上限 1024。函数可返回普通值或 Promise；HTTP 是同步执行、返回已完成的 Promise，所以调用返回时 Promise 应已结束，仍为 pending 视为错误（插件依赖了不提供的定时器）。
- 正则：`regexp2.DefaultMatchTimeout = 2s`（进程级），灾难性回溯在 JS 里抛出可捕获的 `RangeError`，而不是绕过 `Interrupt` 卡死。
- 卡死保护：调用在独立协程里执行；超时后再等 3 秒仍未返回（原生函数不响应中断），该插件标记为损坏，之后的调用立即返回错误，直到重新加载或重装。Go panic 同样标记损坏。
- 正则字面量：嵌套超过 1000 层的正则在编译前拒绝（regexp2 的前缀分析按嵌套层数递归，过深会栈溢出）。
- 已知限制（威胁模型边界）：goja 无内存上限，运行时 `eval` / `Function` / `new RegExp` 编译的代码也不经过上面的编译检查。所以**恶意插件可以让整个程序崩溃**（如 `"x".repeat(2**40)` 直接内存耗尽），沙箱防的是"插件访问本机与局域网、读写本机文件、跨站操纵管理接口"，不防"插件让程序退出"。界面要求用户只安装信任的插件。崩溃发生在加载阶段时由 11.6 的崩溃标记兜底，避免每次启动都崩溃。

### 11.2 导出字段（MusicFree 协议子集）

| 字段 | 类型 | 说明 |
|---|---|---|
| `platform` | string | 显示名，决定插件 ID |
| `version` / `author` / `srcUrl` / `description` | string，可选 | 展示；`srcUrl` 作为主页 |
| `hosts` | string[]，可选（开水扩展） | 限定可访问的域名，含子域；不声明或为 `null` 则可访问任意公网地址；声明为空数组 `[]` 表示不能联网 |
| `supportedSearchType` | string[]，可选 | 本阶段只使用 `"music"`。声明了列表但不含 `"music"` 时不把 `search` 用于单曲搜索和换源；此时若也没有 `getMediaSource`，加载失败 |
| `search(query, page, type)` | → `{ isEnd, data: MusicItem[] }` | page 从 1 开始 |
| `getMediaSource(musicItem, quality)` | → `{ url, headers?, userAgent? }` | quality 传 `"standard"` |
| `getLyric(musicItem)` | → `{ rawLrc?, translation? }` | |

`MusicItem` 至少含 `id`（字符串或数字）、`title`、`artist`，可选 `album`、`artwork`、`duration`（秒），其它字段原样保留。歌单、专辑、榜单、导入等其余 MusicFree 函数本阶段忽略。

### 11.3 ID 与数据映射

- 插件 ID：`plugin-` + platform 的 slug。slug 取小写 ASCII 字母和数字，其余字符折叠成单个 `-` 并去掉首尾 `-`；结果短于 2 个字符时改用 `sha256(platform)` 前 10 位十六进制；总长不超过 48。同一 platform 再次安装即升级，保留原启用状态。platform 不同但 slug 相同（如"猫耳FM"和"蜻蜓FM"都得到 `plugin-fm`）时拒绝安装并说明冲突，不覆盖已装插件；为此 `plugin.json` 记录 `platform`。
- `MusicItem → provider.Track`：`ID = String(id)`，`Title/Artist/Album`，`Cover = artwork`，`Duration = round(duration)`（不在 1–86400 秒之间则为 0），`Ext["item"] = JSON.stringify(item)`（超过 16 KiB 时只保留 id、title、artist、album、artwork、duration）。
- 回调插件时，`musicItem` 取 `JSON.parse(Ext.item)`；解析失败、缺失、超过 16 KiB 或其中的 `id` 与 Track.ID 不一致时，由 Track 字段重建（`Ext` 来自客户端，不能让它把调用指向缓存键之外的另一首歌）。
- 展示字段裁剪：name 100、version 50、author 100、description 1000 字符；只有 http(s) 的 `srcUrl` 才作为主页。ID 仍由完整的 platform 推导。
- 进入旧链路时转换为 `model.Song`：`Source = 插件 ID`，`Extra["plugin_item"] = Ext["item"]`。

### 11.4 沙箱

- 网络只能经 axios 实现发出：每个请求都经过 `netguard`（只允许公网地址，DNS 解析后检查并直连检查过的 IP，重定向逐跳检查），再叠加 `hosts` 白名单；每次调用最多 20 个请求；响应体上限 8 MiB。
- `getMediaSource` 返回的地址必须是 http(s)。服务端探测和代理这个地址时**同样走 netguard 客户端**，插件不能借播放地址让服务端访问本机或局域网。
- 插件给的请求头只保留 `User-Agent`、`Referer`、`Origin`、`Cookie`、`Authorization` 和 `X-` 开头的头，含控制字符的值丢弃；`Host`、`Range`、`Connection` 等由服务端设置。不附加任何平台 Cookie。插件没给 User-Agent 时使用通用浏览器 UA（`core.UA_Common`），因为不少 CDN 拒绝 Go 默认 UA。
- axios 请求丢弃插件设置的 `Host`、`Content-Length`、`Connection`、`Accept-Encoding`，插件无法借 Host 头绕过白名单；重定向最多 5 次，逐跳检查 `hosts` 与 netguard。
- netguard 客户端**不使用任何代理**（包括 `HTTP_PROXY`/`HTTPS_PROXY`）：代理会自己再解析一次域名，重绑定的域名可以先通过本地检查、再经代理连到回环或局域网。
- "公网地址"还要排除本机所在的公网网段：双栈家庭网络里每台设备都有全球 IPv6 地址，不排除的话插件能经这些地址访问本机和路由器。网段来自本机网卡地址（30 秒缓存，掩码过宽时收窄到 /16 或 /64）；读不到网卡列表（如 Android 11+ 限制 netlink）时跳过这项检查。
- 假 IP（fake-IP）：Clash/Mihomo/sing-box 的 TUN 模式把所有域名解析到 198.18.0.0/15，由代理连接真实地址。域名解析到这个网段时放行，否则这些用户的封面和插件全部不可用；字面量地址和 TUN 网卡自身地址仍拒绝。所有 IPv4 答案都是假 IP 时，同时返回的 `fc00::/7` 假 IPv6 地址被丢弃而不是拒绝整个域名（sing-box 的 `inet6_range`）。**残留风险**：此模式下代理会重新解析域名，重绑定的域名仍可能被代理直连到局域网，这只能由代理规则限制。
- 连接：检查通过的地址按 Happy Eyeballs 方式连接（首选地址族先连，300 ms 后或首选族失败时并行连另一族，先成功者胜出），IPv6 不通的网络不会让每个地址各等 5 秒。
- 流代理不转发上游的 `Content-Type`：只接受白名单里的单个音频类型，否则按扩展名推断；所有 `/api/stream` 响应带 `nosniff` 和 `Content-Security-Policy: sandbox; default-src 'none'`。否则插件的 CDN 可以返回 `audio/mpeg, text/html`，让浏览器在应用自己的源上执行脚本。磁盘缓存里类型不在白名单的旧条目在启动时丢弃。

### 11.5 axios 精简实现

- 形式：`axios(config)`、`axios.request(config)`、`axios.get(url, config)`、`axios.post(url, data, config)`、`axios.create(defaults)`，并且 `axios.default === axios`。
- config：`url`、`baseURL`、`method`（默认 GET）、`params`（对象，追加到查询串）、`headers`、`data`（字符串原样发送；对象默认序列化为 JSON，若 Content-Type 是 `application/x-www-form-urlencoded` 则按表单编码）、`timeout`（毫秒，不超过本次调用剩余时间）、`responseType`（`"text"` 时不解析 JSON）。
- 响应：`{ data, status, statusText, headers, config }`，headers 键名小写。data 默认尝试 `JSON.parse`，失败则为字符串。
- 状态码不在 200–299 时返回被拒绝的 Promise，错误信息为 `Request failed with status code <n>`，并带 `.response`。

### 11.6 存储

```
<dataDir>/data/plugins/<id>/index.js       插件源码（≤ 2 MiB）
<dataDir>/data/plugins/<id>/plugin.json    {"enabled": true, "origin": "<URL 或 file>", "installed_at": <unix 秒>}
```

启动时加载全部插件：启用且加载成功的注册进 Registry；加载失败的保留在列表里并显示错误，不注册。

崩溃标记：从磁盘加载插件前写 `<id>/.loading`，加载返回后删除。启动时发现标记，说明上次加载没有返回（进程崩溃或退出时仍卡在加载），这次跳过它，列表里显示为已停用并说明原因，标记保留。用户重新启用即重试（先删标记再加载），重新安装也会清除标记。代价：几个插件并行加载时一个崩溃，其它同时在加载的也会被跳过一次，需要逐个重新启用。

删除插件、或安装一个之前不存在的插件 ID 时，清掉该来源的全部缓存：搜索、歌词、解析、地址、全曲证明、请求头，以及磁盘音频缓存（磁盘条目的元数据记录来源）。否则 slug 相同的另一个插件会拿到旧插件的录音和歌词。旧版本写入、没有来源字段的磁盘条目都来自内置来源，保持不动。

### 11.7 管理器（`internal/plugin`）

```go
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

func NewManager(dir string, registry *provider.Registry) *Manager
func (m *Manager) LoadAll() error
func (m *Manager) List() []Status                                         // 按名称排序
func (m *Manager) Install(ctx context.Context, code, origin string) (Status, error)
func (m *Manager) InstallFromURL(ctx context.Context, rawURL string) (Status, error) // netguard，≤ 2 MiB
func (m *Manager) Remove(id string) error
func (m *Manager) SetEnabled(id string, enabled bool) (Status, error)
```

插件对象实现 `provider.Provider`，并按导出函数实现 `Searcher` / `Streamer` / `Lyricist`。

### 11.8 HTTP 接口

| 方法 | 路径 | 说明 |
|---|---|---|
| GET | `/api/plugins` | `{ "plugins": Status[] }` |
| POST | `/api/plugins` | `{ "code": "..." }` 或 `{ "url": "https://..." }`，仅本机；返回 Status |
| DELETE | `/api/plugins/{id}` | 仅本机；返回 `{ "plugins": Status[] }` |
| POST | `/api/plugins/{id}/enabled` | `{ "enabled": bool }`，仅本机；返回 Status |
| GET | `/api/sources` | 新增 `plugins: [{id, name}]`（已启用、可搜索的插件）；`song` 列表同样包含它们 |

"仅本机"的判定：TCP 对端是回环地址；请求带 `Origin` 时，它必须是 http(s) 且主机为 `localhost` 或回环 IP（拦住局域网页面和 `Origin: null` 的沙箱页面）；POST 的 `Content-Type` 必须是 `application/json`，否则 415（跨站"简单请求"无法不经预检就打到这些接口）。安装请求体上限 8 MiB（超出 413），源码上限 2 MiB（400）；未配置管理器时安装返回 503。所有错误为 `{"error": "..."}`。同一规则也用于 `POST /api/settings` 和 `POST /api/downloads/open`。

### 11.9 接入现有链路

- **搜索**：未指定来源时，歌曲搜索包含所有已启用且可搜索的插件；插件来源按同样的 8 秒超时和先到先显示规则返回。歌单 / 专辑搜索暂不包含插件。
- **歌词**：插件来源的歌曲调用插件的 `getLyric`。`translation` 暂不合并（`/api/lyric` 只返回一段 LRC），待前端支持双语歌词时补上。
- **直接播放**：插件歌曲取流走 `getMediaSource`，地址和请求头记录在解析器内（按地址索引，比地址缓存多存 10 秒，最多 512 条），探测与验证规则不变。客户端传回的 `Song.URL`、`playback_provider` 等字段对插件歌曲一律忽略，只回传 `plugin_item`。目录时长未知时，插件来源要求实测时长 ≥ 65 秒（拒绝 30/60 秒试听），实测时长随后写回歌曲；其它来源维持原规则。
- **失败分类**：插件明确没给播放地址（返回空、`{}`、非 http(s) 地址，或没有 `getMediaSource`）视为确定失败，和内置来源一样进入换源并做负缓存；超时、插件抛错、HTTP 错误和"插件正忙"仍视为暂时失败（503，可重试）。
- **自动换源**：已启用且同时能搜索和取流的插件加入跨平台候选；候选目录未给时长时以原曲时长为期望值，再用实测音频核对。
- **下载**：插件来源暂不支持下载，接口返回明确错误。
- **请求构造**：`music` 包导出按来源构造上游请求和选择 HTTP 客户端的函数；插件来源使用记录的请求头和 netguard 客户端，内置来源保持 `core.BuildSourceRequest` 与原有连接池。是否插件来源只看 `plugin-` 前缀，不查 Registry：插件被禁用或删除后，它的歌曲也不会退回内置请求路径、带上平台 Cookie。

### 11.10 前端

- 设置页"音源插件"卡片：从 URL 或本地文件安装（本地文件先在前端检查非空且 ≤ 2 MiB），启用/停用开关，删除前确认，能力标签，错误提示；任何请求进行中时禁用全部插件控件。局域网访问时提示"需在运行服务的电脑上管理"，最终由服务端拒绝。
- 插件字段都是不可信输入：主页只渲染 http(s) 链接；名称裁剪到 40 字符，和内置平台同名时加"（插件）"后缀；`SOURCE_NAMES` 冻结，插件不能覆盖内置名称。
- 安卓壳只设置了 `WebViewClient`，`confirm()` 和文件选择器不可用：APP 内删除改为"4 秒内再点一次"，隐藏本地文件安装，只保留 URL 安装。阶段 5 给壳加 `WebChromeClient` 后去掉这两个分支。

## 12. 安全

| 项 | 规则 | 阶段 |
|---|---|---|
| 监听地址 | 默认 `127.0.0.1`；服务版显式传 `--addr 0.0.0.0:…` 才开放局域网 | 现状 |
| Host / Origin | 只接受 `localhost`、不带点的局域网主机名、`*.local`、回环与私有 IP（单标签主机名保留，供电视/手机按计算机名访问）；空主机名不算本机；`Origin` 必须是带主机名的 http(s)，`null`、`file://` 等不透明来源一律 403 | 现状，1.5 收紧 |
| 设置与本机操作 | `POST /api/settings`、打开文件夹、插件管理只接受本机请求（规则见 11.8：回环对端 + 回环 Origin + JSON 请求体） | 0 / 1.5（已完成） |
| 封面代理 | 仅 http/https；连接时拒绝回环、私有、链路本地、CGNAT、组播和未指定地址，不经代理；只返回栅格图片（JPEG/PNG/GIF/WebP/AVIF/BMP/ICO，**不含 SVG**），响应带 `nosniff` 和 `Content-Security-Policy: default-src 'none'; …; sandbox`；≤10 MiB；≤3 次重定向 | 0 / 1.5（已完成） |
| 出站请求（封面、插件） | 统一经 netguard：公网地址且不在本机公网网段；不经代理；假 IP 网段按 11.4 处理 | 1.5（已完成） |
| 流代理响应 | 只返回白名单音频类型，带 `nosniff` 与沙箱 CSP | 1.5（已完成） |
| 局域网配对 | 首次启动生成 128 位访问令牌；局域网设备扫码或输入一次后以 Cookie 保存；未配对设备只能访问 `/api/v1/ping` | 2 |
| 下载目录 | 必须是绝对路径，自动创建 | 0（已完成） |
| 插件 | 见第 11.4 节沙箱 | 1.5 |
| 前端 | SPA 返回 CSP 头：`default-src 'self'`，图片和媒体只允许 `self` | 2 |

## 13. 非功能指标

测量条件：Windows 11、家用宽带、冷启动指进程首次启动。

| 指标 | 目标 |
|---|---|
| 桌面冷启动到首屏 | ≤ 1.5 s |
| 搜索首批结果 | p50 ≤ 1.5 s |
| 已缓存曲目起播 | ≤ 200 ms |
| 未缓存曲目起播 | p50 ≤ 3 s，p95 ≤ 8 s |
| 桌面常驻内存 | ≤ 150 MB（含 WebView2） |
| Android 后台连续播放 | 息屏 1 小时不中断 |
| 安装包 | 桌面 exe ≤ 30 MB，APK ≤ 25 MB |

## 14. 工程规范

- **Go**：日志统一用 `log/slog`，输出到数据目录 `logs/`；错误用 `%w` 包装；全链路传 context；CI 运行 `go vet`、`staticcheck`，Linux 上跑 `go test -race`。
- **前端**：`vue-tsc` 零错误；新增模块必须带单元测试。
- **提交**：一个提交只做一件事，用 Conventional Commits（`feat:`、`fix:`、`refactor:`）；维护 `CHANGELOG.md`。
- **版本**：`VERSION` 是唯一来源，构建时写入 Go、`package.json` 和 Android。
- **文档**：`docs/architecture.md`（架构）、`docs/adr/`（架构决策记录）、`server/api/openapi.yaml`（接口）。性能测量记录放 `docs/benchmarks/`，不写进 README。
- **发布**：打 tag 后由 GitHub Actions 构建 Windows exe 和 APK 并上传 Release。

## 15. 里程碑与验收

| 阶段 | 验收标准 |
|---|---|
| 0 止血 | 第 12 节标为阶段 0 的项全部有测试；CI 绿 |
| 1 拆分纯逻辑 | `audioprobe`、`match` 独立且有表驱动测试（已完成）；`Provider` 接口落地，go-music-dl 适配器通过契约测试；`provider` 以外的包不再 import 上游 |
| 2 播放链路 | `proof_lease.go`、`playback_hints.go` 删除；`resolve.go` ≤ 400 行；流接口只接受令牌；现有播放回归测试改写后全部通过 |
| 3 存储 | `library.json` 自动迁移有测试；断电模拟（写入中途终止）后数据库可正常打开 |
| 4 前端播放器 | `stores/player.ts` ≤ 300 行；队列与状态机单元测试覆盖所有状态转换 |
| 5 Android | 息屏 1 小时、切换应用、拔耳机、蓝牙按键四项手工验收通过 |
| 1.5 插件运行时 | MusicFree 风格示例插件可搜索、取流、取歌词并通过验证；沙箱测试覆盖本机/局域网访问、hosts 白名单、超时与死循环（**已完成**） |
| 6 合规来源 | 本地音乐与 Subsonic Provider 通过与插件相同的契约测试 |
| 7 桌面壳 | 迁移评估报告形成 ADR |
