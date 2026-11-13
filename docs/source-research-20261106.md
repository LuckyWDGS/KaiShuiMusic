# 免登录音源方案核查：2026-11-06

用户确认继续保持免登录。本轮没有找到可默认加入、已验证为目标歌曲同版完整录音的新独立音源。继续使用已有完整音源和缓存；没有把账号池、个人 API Key 或仅返回歌曲目录的接口接入播放器。

核查读取了固定版本的开源实现，再用少量匿名请求检查有实际差异的路径。源码阅读、HTTP 200、返回 URL、目录标注全曲时长都不单独作为成功标准；最终要检查歌手、版本与实际音频时长。本机网络和服务状态会变化，以下失败结论限于记录的路径与样本。

## 实测结果

| 方案 | 本轮实际结果 | 处理 |
| --- | --- | --- |
| 汽水分享页 SSR / `audioWithLyricsOption` | 《落了白》目录 180.822 秒、《起风了》目录 325.868 秒；两个实际 MP4 都只有 60.001 秒 | 拒绝试听，不能把目录时长当成音频时长 |
| 汽水匿名车机 API | 匿名 token 与 `media/mget` 均成功；返回的 `full` 只有目录与码率信息，播放信息只出现在 60 秒 `preview` 中 | 未获得完整播放地址，未接入 |
| 酷我另一移动端接口 | 精确 RID 请求返回业务码 407，地区版权限制，无 URL | 停止该通道 |
| 酷我另一车载接口 | `bitrate=6` 试听标志，返回 RID 与请求 RID 不同 | 拒绝，未下载返回的音频 |
| bugpk 网易接口 | `type=song` 约 4.5 秒返回业务错误；`type=url` 15 秒超时 | 不加入首次播放阻塞路径 |
| GD Bilibili 目录 | 《毒药 周星星》返回空列表 | 无可验证候选 |

汽水分享页请求本身约 2.7 秒，音频首段约 2.8–2.9 秒；匿名车机 token 与媒体请求约 2.9 / 1.7 秒。这些路径既没有提供该样本的完整音频，也没有证据支持 1 秒冷播放。

原始请求记录、固定 commit、测量条件：

- [其它来源报告](../dist/playback-qa/alternatives-next-20261106/sources/report.md)
- [汽水接口报告](../dist/playback-qa/alternatives-next-20261106/qishui/report.md)
- [汽水请求索引](../dist/playback-qa/alternatives-next-20261106/qishui/probe-ledger.json)

上述 `dist` 记录是本机研究产物，不进入 Git；下表保留可独立核对的源码链接。

## 开源实现如何处理

| 固定版本源码 | 与本项目有关的事实 |
| --- | --- |
| [qishui-dl](https://github.com/zqf1314/qishui-dl/tree/cd82d7aa150ca491e0d48f5edd18e02179b01b12) | 分享页面提供明文 AAC；对本轮 VIP 样本实际仍是 60 秒。其无损路线读取 Android 私有播放数据库，需要已授权的 App 播放，不能当成新的匿名来源 |
| [汽水车机 API](https://github.com/GSQZ/qishui-music-api/tree/924add376cadf8a2268f11999051eb976e3b8e0d) | 匿名客户端身份和歌曲目录请求可用，不等于取得完整歌曲的播放权限；本轮只得到试听播放信息 |
| [AlgerMusicPlayer](https://github.com/algerkong/AlgerMusicPlayer/tree/f57204d4205769a4457f5975796a35e41785f1d8) | GD 与 UNM `pyncmd` 仍使用现有 GD 上游，不能算两个新增独立源 |
| [Meting_Api_Kugou](https://github.com/thekfjie/Meting_Api_Kugou/tree/55f102bc0b2bf4afdb5fa7c79151e35f31b974be) | 完整会员路线依赖 Cookie 账号池，不能作为本项目的默认免登录来源 |
| [EvenBetterNeteaseResolver](https://github.com/XiYang6666/EvenBetterNeteaseResolver/tree/e0893726e53b68d29c1212c741d64a929fe513ef) / [ML-Netease_url](https://github.com/midairlogn/ML-Netease_url/tree/a1b654bc61e090d2f51005b8657e97802abd483f) | 公开示例不支持 VIP，或要求用户自己的会员 `MUSIC_U`；未测试登录路线 |
| [AR-MusicAPI](https://github.com/iyiyus/AR-MusicAPI/tree/7b835139947ec42e98d383d5e1a0224feadde82d) | 多个平台依赖登录 Cookie；汽水分享分支提取 URL，却没有本项目要求的实际时长和试听验证 |
| [ChKSz 插件](https://github.com/HSJ-BanFan/splayer-chksz-plugin/tree/9a5fc005b0a96c862d42b22c0c706791515e829d4) | 需要个人 API Key；远端独立性和目标歌曲覆盖未实测，按用户免登录方向不集成 |
| [bugpk 封装](https://github.com/Oceanli1587/bugpk-API/tree/4f8ebfaec1c12d13ca0b6a1a98603ed8b8da6904) | 只封装远端服务，本仓库并未公开音乐后端；实测没有完整音频 |
| [cdyUuu/music-api](https://github.com/cdyUuu/music-api/tree/56410545f62f11934db9787a82c0cf16cf7e96bd) | 可找到不同酷我请求方式，但本轮精确歌曲请求分别受限或返回错误候选 |

## 延迟优化的依据

- 当前已并发搜索与验证，通过同一传输连接池复用 CDN 连接。离线实验中，正常 Range 206 的探测与取流已经复用连接；简单把探测多读一个字节没有收益，见 [连接实验](../dist/playback-qa/probe-eof-diagnostic.json)。
- 重复目录确实可能争抢 GD 请求槽位：另一路正在验证同一 ID 时，备用目录可能继续纯歌名搜索。本地人为阻塞 80 毫秒的实验中，另一首的 URL 请求多排队约 80.6 毫秒；对照也证明纯歌名搜索能够找到独有的完整新 ID。短暂等待可以省掉部分重复搜索，但也会推迟备用路径，目前没有线上收益分布，暂不修改调度或删除补漏。见 [调度实验](../dist/playback-qa/catalog-scheduling-review-20261106/report.md)。
- 已确认并在 v0.2.8 修复一个问题：完整响应恰好跨过三分钟证明 TTL，旧实现会在 EOF 丢弃已经收齐的缓存。新版保留正在捕获的已验证响应，同时在显式播放失败时撤销；新请求仍必须重新验证过期证明。没有放宽试听和时长规则。
- 缓存速度与新歌首次联网是两种条件。已有完整缓存能省去搜索、取地址和远程下载；未知歌曲仍受目录、取流和音频校验的网络往返影响，当前没有稳定 1 秒首次播放的实测证据。

具体发布实现、验证结果与限制见 [播放链路说明](playback.md)。
