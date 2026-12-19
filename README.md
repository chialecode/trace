<div align="center">

<img src="assets/icon.png" width="96" alt="TRACE">

# TRACE

### 关注的人，离线留一份。

**把哔哩哔哩、抖音、微博与 X 的视频、图文、长文和直播，统一收进你自己的本地时间线。**<br>
不用在四个网页和零散脚本之间来回切换，也不怕原帖被删、画质降级或错过直播。<br>
全本地原生运行，可选配 Linux 无人值守服务端与 Android 局域网伴侣。

[![License](https://img.shields.io/badge/license-MIT-111111)](LICENSE) [![CI](https://img.shields.io/github/actions/workflow/status/trace/ci.yml?label=CI&color=111111)](本地工程记录)<br>
![Windows](https://img.shields.io/badge/Windows-0078D4?logo=windows&logoColor=white) ![Linux](https://img.shields.io/badge/Linux-FCC624?logo=linux&logoColor=black) ![Android](https://img.shields.io/badge/Android-3DDC84?logo=android&logoColor=111111)

**[快速开始](#快速开始)** &nbsp;·&nbsp; **[上手指南](docs/guides/quick-start.md)** &nbsp;·&nbsp; **[VPS 部署](cmd/trace-server/deploy/README.md)** &nbsp;·&nbsp; **[参考文档](docs/reference/site-capabilities.md)** &nbsp;·&nbsp; **[更新日志](CHANGELOG.md)** &nbsp;·&nbsp; **讨论区** &nbsp;·&nbsp; **简体中文** · [English](README.en.md)

<br>

<img src="docs/assets/trace-home.png" width="900" alt="TRACE 主页信息流：按创作者与站点筛选哔哩哔哩、抖音、微博和 X 的本地离线内容">

</div>

<br>

## TRACE 适合你吗？

在不同平台追更同一批创作者，往往要开好几个网页来回刷，收藏夹里攒的内容哪天被删、画质被压，或者错过了直播，就再也找不回来了。TRACE 把跨站订阅、离线存档和直播录制收进一个轻快的本地桌面应用：

- **四站汇成一条时间线**：把哔哩哔哩、抖音、微博与 X 的视频、动态、图文、实况、长文和直播录像按时间排在一起，断网也能照常看。
- **按“人”而不是按“平台”追踪**：把同一位创作者在不同站点的账号归到同一个订阅下，定好规则后自动追更、补齐旧作。
- **不限路数并发录播**：同时录制多场 B 站与抖音直播，断流自动续录，录制时直接预览本机画面，不再多占一路连接。
- **克制请求，数据归你**：按站点隔离限流，遇风控立刻停手不乱重试；原文件完整落在你的硬盘里，没有遥测，也不绑死在软件里。

如果你长期追更多个平台的创作者，想在本地留一份干净的离线备份，TRACE 适合你。如果你只是偶尔下载单个视频链接，用 `yt-dlp` 这类单次下载工具会更轻便。

支持 Windows 10/11 桌面端，可选配 Linux 远程服务端与 Android 局域网伴侣。

## 快速开始

**1 · 获取并启动**。当前项目尚未发布公开安装包，在单独的 PowerShell 会话中从源码启动，使用临时数据和缓存目录：

```powershell
git clone 本地工程记录
cd trace
$env:TRACE_CHANNEL='test'; $env:TRACE_DATA_DIR='tmp/dev-data'; $env:TRACE_CACHE_DIR='tmp/dev-cache'; go tool mygo dev
```

<sub>需要 Windows 10/11（x64）与 Go 1.27.5（`go.mod` 自动锁定，基于 MyGo v0.11 原生渲染，无需 Node.js、CGO 或 WebView2）。如需构建本机每用户安装包，可运行 `go run ./tools/package -install`；在程序旁放置空白 `portable.flag` 或设 `TRACE_PORTABLE=1` 即可启用便携模式；通过系统“已安装的应用”卸载时，默认完整保留你的数据与媒体缓存。Linux 服务器与 Android 手机端安装步骤见下方[文档](#文档)。</sub>

**2 · 登录站点**。打开 TRACE，进入 **设置 → 账号**，只登录你要归档的平台。哔哩哔哩支持扫码并自动续期，抖音、微博与 X 按界面指引粘贴浏览器 Cookie；未登录的站点不会发出任何请求。

**3 · 添加订阅或粘贴链接**。在 **订阅** 页直接导入你在各站点的关注列表并选择一套追踪预设；或者打开 **解析**，粘贴视频、图文、长文或直播间链接，立即离线缓存。

## 功能

### 跨站订阅与离线归档

同一个创作者在不同平台的账号可以归进同一个订阅，一键从已有关注列表导入。你可以直接选 **完整存档**、**追更并保存**、**只看新动态** 或 **仅手动** 四套预设，也可以按内容类型微调每项自动缓存规则。

<img src="docs/assets/trace-subscriptions.png" width="900" alt="TRACE 订阅页：集中管理跨平台创作者头像、最近更新时间、录制中状态与策略筛选">

| | |
| :-- | :-- |
| **哔哩哔哩** | 扫码登录并自动续期；多 P 最高画质视频、动态原图与实况、弹幕、字幕与章节看点，支持并发录播与关注分组导入 |
| **抖音** | 粘贴 Cookie；无水印最高画质视频、图文/实况混排与配乐、短视频临时预览，支持并发录播与关注导入 |
| **微博** | 粘贴 Cookie；长微博、超 9 图原图与无水印伴侣图、GIF、实况、视频与历史补全，不含直播 |
| **X (Twitter)** | 粘贴 Cookie；单帖、长帖、作者线程、Articles 长文、转引、原图/GIF/视频与公开列表，支持常见镜像链接，不含直播 |

### 原生播放与无损留存

在本地媒体库里直接播放离线视频、翻看原图与实况照片。内置原生播放器支持 `0.5x`–`3.0x` 保音高倍速、长按右键或 `→` 临时 3 倍速，以及离线弹幕、字幕和章节跳转。

<img src="docs/assets/trace-player.png" width="900" alt="TRACE 内置原生播放器：支持倍速、弹幕、字幕、音量与全屏控制">

| | |
| :-- | :-- |
| **保护已存内容** | 原帖被删或画质降级时自动拦截，绝不覆盖本地高清文件；原帖内容改写时默认“保留两版”无损归档 |
| **画质延迟复查** | 新缓存条目会在 72 小时内延迟复查一次，有更高画质版本时自动补齐；微博支持历史缓存一键补全 |
| **随时脱离软件** | 每条内容都以普通媒体文件与独立清单存放在磁盘上，移动删改后可一键重建索引；删除绝不误碰你自放的文件 |
| **静默驻留后台** | 关闭窗口默认退入系统托盘并释放界面内存，后台安静继续下载、追更与录播，支持按需开机自启 |

### 并发录播与实时预览

同时录制任意路数的哔哩哔哩与抖音直播，支持开播自动开录和手动开录。网络波动导致断流时自动续录并分段归档，异常明细直接展开在任务行内；点一下 **实时预览** 就能直接播放正在写入的本机画面，不向平台多开一路连接。

<img src="docs/assets/trace-tasks-live.png" width="900" alt="TRACE 任务页直播视图：同时录制多场 B 站与抖音直播，行内展示异常明细并支持本机画面实时预览">

### 远程服务端与手机伴侣

不想让电脑整天开机，或者想躺在沙发上翻看电脑里的离线库？按需搭配无头服务端与手机伴侣即可：

<table>
<tr>
<td valign="top">

**Linux 无人值守服务端（`trace-server`）**

部署在 Debian / Ubuntu 等服务器（amd64 / arm64）上，同步桌面端的订阅与登录状态后，自动缓存启动之后的新内容并录制直播；完成后通过内置 `rclone` 上传到你的网盘并清理本地空间，桌面端随时增量导入。详见 **[Linux VPS 部署指南](cmd/trace-server/deploy/README.md)**。

<br>

**Android 零落盘伴侣**

与运行中的电脑在同一局域网或 VPN 下扫码配对，即可在手机上刷统一时间线、看原图、流式播片（含弹幕、字幕与章节）、调整订阅规则、控制任务与预览直播，还能通过系统“分享”让电脑端把链接加入缓存。手机不登录站点、不发站点请求，也不把媒体落盘到手机存储。详见 **[Android 伴侣端指南](docs/guides/android-companion.md)**。

</td>
<td width="280" align="center" valign="middle">
<img src="docs/assets/trace-mobile.png" width="240" alt="TRACE Android 伴侣端主页信息流：支持五项站点筛选与订阅头像条，流式浏览电脑端离线内容">
</td>
</tr>
</table>

```sh
trace-server init --data /var/lib/trace/data --export /srv/trace/export --public-address <VPS>  # 生成连接码
trace-server upload-test --data /var/lib/trace/data                                             # 测试网盘上传
sudo systemctl enable --now trace-server                                                        # 启动后台服务
```

### 还有

- **“我的”只读浏览**：在应用内直接翻看各站点的关注、收藏夹、书签、喜欢与历史记录，看到想留的顺手点一下缓存。
- **慢速防风控队列**：全量回溯旧作时按站点排队限速，随时暂停、重启续跑；遇风控或限流立刻停手，不盲目重试，也不绕过验证码。
- **便携导入导出**：订阅规则可导出为单文件备份，从网盘或外置硬盘拷回的归档目录可增量导入并合并。
- **离线开播提醒**：关机期间关注的 B 站或抖音主播如果开过播，下次打开时会纯离线提示你可能错过的场次。
- **开发中**：完整在线流式播放、直播弹幕录制、同站多账号登录、iOS 伴侣端与更多站点仍在规划中，详见[路线图与验收基线](docs/delivery/roadmap.md)。

## 文档

| | |
| :-- | :-- |
| **[上手指南](docs/guides/quick-start.md)** | 安装通道、便携模式、四站点登录、订阅追踪与常见排障 |
| **[Linux VPS 部署](cmd/trace-server/deploy/README.md)** | `trace-server` 初始化、systemd 服务、防火墙与 `rclone` 网盘归档 |
| **[Android 伴侣端指南](docs/guides/android-companion.md)** | 局域网与 VPN 启用、扫码配对、防火墙放行与手机端构建 |
| **[站点能力、CLI 与快捷键](docs/reference/site-capabilities.md)** | 四站点支持的链接与边界，以及[命令行与环境变量](docs/reference/cli-and-env.md)、[设置与快捷键](docs/reference/settings-and-shortcuts.md) |
| **[文档总索引](docs/README.md)** | 全部指南、需求与[路线图](docs/delivery/roadmap.md) |
| **[架构与参与贡献](docs/design/architecture.md)** | 面向开发者的架构设计、模块边界与[贡献指南](CONTRIBUTING.md) |

## 隐私与数据

TRACE 不收集、不上传任何使用遥测，只会连接你主动操作或已开启规则的目标站点、你自己部署的 `trace-server`，以及同一局域网下已配对的手机。媒体默认保存在系统“文档”下的 `trace` 文件夹（便携模式下跟随程序目录），登录凭据由 Windows 按站点独立加密保存，下载媒体与展开短链时不携带站点 Cookie，日志与错误提示均经过脱敏处理；与远程服务端和手机伴侣的通信默认强制加密并校验设备证书指纹。发现安全问题请通过 [`SECURITY.md`](SECURITY.md) 私密上报。

## 社区与许可证

有问题、想法或使用反馈，欢迎到 **GitHub Discussions** 交流；协作者提交改动请参考 [`CONTRIBUTING.md`](CONTRIBUTING.md)。

自有源码与文档采用 **[MIT](LICENSE)** 许可证，第三方开源许可与声明见 [`THIRD-PARTY-NOTICES.txt`](THIRD-PARTY-NOTICES.txt)。
