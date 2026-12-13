<div align="center">

<img src="assets/icon.png" width="88" alt="TRACE">

# TRACE

### 零 WebView 纯 Go 原生多平台媒体订阅、离线归档与并发录播套件

**以“订阅（被追踪的人）”为中心，将哔哩哔哩、抖音、微博与 X 的视频、动态、图文、长文与直播统一收拢为本地离线时间线。**<br>
桌面端采用纯 Go 与 MyGo（Direct3D 11 / DirectWrite / Windows Media Foundation）原生渲染，不依赖系统 WebView2 与 Node.js。<br>
可选配 Linux 无头服务端 `trace-server`（rclone 云端归档）与 Android 零落盘伴侣端 `trace-mobile`（局域网 TLS 1.3 指纹固定直连）。

[![License](https://img.shields.io/badge/license-MIT-111111)](LICENSE) [![CI](https://img.shields.io/github/actions/workflow/status/trace/ci.yml?label=CI&color=111111)](本地工程记录) [![Go](https://img.shields.io/badge/Go-1.27.4%20%2B%20MyGo%20v0.10-111111)](#三端整体架构) [![Stage](https://img.shields.io/badge/stage-v0.1.x%20%E9%A2%84%E5%8F%91%E5%B8%83-111111)](#支持平台与三端能力矩阵)<br>
![Windows](https://img.shields.io/badge/Windows_10%2F11_x64-0078D4?logo=windows&logoColor=white) ![Linux](https://img.shields.io/badge/Linux_VPS_amd64%2Farm64-111111?logo=linux&logoColor=white) ![Android](https://img.shields.io/badge/Android_Companion-3DDC84?logo=android&logoColor=111111)

**[快速开始](#快速开始)** &nbsp;·&nbsp; **[上手指南](docs/guides/quick-start.md)** &nbsp;·&nbsp; **[VPS 部署](cmd/trace-server/deploy/README.md)** &nbsp;·&nbsp; **[Android 伴侣](docs/guides/android-companion.md)** &nbsp;·&nbsp; **[CLI 与参考](docs/reference/cli-and-env.md)** &nbsp;·&nbsp; **[文档索引](docs/README.md)** &nbsp;·&nbsp; **[变更日志](CHANGELOG.md)** &nbsp;·&nbsp; **讨论区**<br>
**简体中文** · [English](README.en.md)

<br>

<img src="docs/assets/trace-home.png" width="880" alt="TRACE Windows 桌面端主页信息流界面：左侧图标栏与上下文订阅侧栏，支持全部、B 站、抖音、微博与 X 五项筛选，主栏展示统一离线媒体时间线">

</div>

<br>

## 是否适合你？

跨平台追更和长期收藏创作者内容往往要在多个网页与脚本之间切换，一旦原帖删除、画质降级或错过直播便难以找回。TRACE 将多站点订阅、最高画质缓存、并发录播与纯离线浏览整合进同一个原生桌面应用：

- **统一离线时间线与媒体库**：把四站点的视频、动态、图文、实况、长文与直播录像按发布时间汇聚到主页信息流与纯离线媒体库，不依赖原站存活。
- **零 WebView 原生架构**：单个 Go 二进制直接驱动 D3D11 渲染与 Media Foundation 硬件解码，关闭窗口退入托盘后释放界面纹理内存，后台继续下载、巡检与录播。
- **不限路数并发录播与页内预览**：支持哔哩哔哩（HLS fMP4 / HTTP-FLV）与抖音（HTTP-FLV）并发录制、断流续录、异常明细追踪及基于本机 `.part` 文件的零额外连接实时预览。
- **三端数据主权与克制请求**：所有凭证由 Windows DPAPI 按站点分熵加密，四站点请求额度、退避与熔断严格隔离；可选自托管 Linux `trace-server` 与不落盘的 Android 伴侣端。

**适合人群**：希望长期本地归档多平台关注创作者、需要无人值守追更或并发录播的桌面用户。如果你只需要偶发下载单个视频链接，`yt-dlp` 等单次命令行工具会更轻量。

## 支持平台与三端能力矩阵

> 本仓库处于积极开发期（当前版本线 `0.1.x`，尚未发布首个公开 GitHub Release）。下表严格反映当前 `main` 已实现能力；详细状态与实机验收基线见 [需求正本](docs/requirements.md) 与 [路线与验收](docs/delivery/roadmap.md)。

| 站点 | 登录方式 | 链接解析与离线缓存 | 订阅追踪与全部缓存 | 并发直播录制与 `.part` 预览 | “我的”只读浏览 | 远程服务端 (`trace-server`) |
| --- | --- | --- | --- | :---: | --- | :---: |
| **哔哩哔哩** | 扫码（支持自动续期） / 粘贴 Cookie | 多 P 最高画质音质、动态、原图、实况、弹幕、CC/AI 字幕、章节看点 | 支持（含关注分组导入） | 支持（HLS fMP4 主路线 + FLV 后备） | 关注、收藏夹、稍后再看、历史记录 | 支持 |
| **抖音** | 粘贴 Cookie（不续期） | 分享文本、短链、最高档无水印单文件 MP4、图文/实况/配乐、短视频临时预览 | 支持（含关注导入） | 支持（HTTP-FLV 原画优先） | 关注、喜欢、收藏、观看历史 | 支持 |
| **微博** | 粘贴 Cookie（PC 两步严格确认，不续期） | 分享文本、`t.cn` 短链、长文、超过 9 图、无水印伴侣图、GIF、实况、视频、历史补全 | 支持（含关注导入） | 不支持（明确排除，零请求） | 关注、收藏 | 支持 |
| **X (Twitter)** | 粘贴 Cookie（含风险披露，不续期） | 分享文本、`t.co` 短链、镜像改写、长帖、线程、Articles、转引、图/GIF/视频、公开列表 | 支持（含关注导入） | 不支持（明确排除，零请求） | 关注、书签、喜欢 | 支持（需确认机房 IP 风险） |

**三端覆盖与边界**：

- **Windows 原生桌面端（`TRACE`）**：完整核心功能（登录、解析、下载与冲突保护、主页、媒体库、内置播放器与弹幕/字幕/倍速/快捷键、订阅管理、并发录播、托盘常驻、Ed25519 签名更新）。
- **Linux 无头远程服务端（`trace-server`）**：支持 `linux/amd64` 与 `linux/arm64`，按本地同步的订阅缓存启动后新内容与录制直播，内置 `rclone` 上传网盘并在确认后清理本地文件，桌面端可增量导入资源库。详见 [`cmd/trace-server/deploy/README.md`](cmd/trace-server/deploy/README.md)。
- **Android 伴侣端（`cmd/trace-mobile`）**：局域网 / VPN（如 Tailscale `100.64.0.0/10`）扫码配对并固定 TLS 1.3 证书指纹，提供主页、媒体库、看图与弹幕/字幕/章节流式播放、订阅标签管理、任务与录制控制、内容冲突处理、直播实时预览及系统“分享到 TRACE”缓存；手机端零站点请求、零本地媒体落盘。
- **规划中（尚未实现）**：完整流式在线播放（含 B 站 DASH）、直播弹幕录制、专栏全文/合集、同站多账号登录、iOS 伴侣端、外网直连伴侣服务及更多站点。

## 三端整体架构

桌面端承担全部站点协议、凭证保管、SQLite WAL 索引与媒体落盘；`trace-server` 与 `trace-mobile` 均复用纯 Go 共享协议层，且通过编译期依赖方向门禁（`tools/check`）保证 `trace-server` 零界面依赖、`trace-mobile` 零站点与凭证依赖。

```mermaid
flowchart LR
  Sites["四站点平台<br/>哔哩哔哩 / 抖音 / 微博 / X"]
  Desktop["Windows 桌面端 TRACE<br/>MyGo D3D11 + Media Foundation<br/>DPAPI 凭证 + SQLite WAL"]
  Library["本地离线媒体库<br/>library.db + item.json + 媒体文件"]
  Server["Linux 远程端 trace-server<br/>TLS 1.3 指纹固定 :47380<br/>新内容缓存 + 录播 + rclone 上传"]
  Cloud["网盘归档<br/>rclone Remote"]
  Mobile["Android 伴侣端 trace-mobile<br/>TLS 1.3 + WebSocket + mDNS :47381<br/>零站点请求 / 零媒体落盘"]

  Desktop <-->|"按站隔离限流 / 只读 API"| Sites
  Desktop --> Library
  Desktop <-->|"连接码同步订阅与 Cookie"| Server
  Server -->|"启动后新内容与直播"| Sites
  Server -->|"内置 rclone 上传"| Cloud
  Cloud -.->|"媒体库增量导入"| Desktop
  Mobile <-->|"局域网 / VPN 直连与 Range 流式播放"| Desktop
```

## 快速开始

**1 · 源码隔离运行与本地验证**

```powershell
git clone 本地工程记录
cd trace
$env:TRACE_DATA_DIR='tmp/dev-data'; go tool mygo dev              # 隔离数据目录热重载启动桌面端
```

<sub>前置条件：Windows 10/11 x64 与 Go `1.27.4`（`go.mod` 自动锁定，支持 `GOTOOLCHAIN=auto`），无需 Node.js、CGO 或 WebView2。开启便携模式只需在可执行文件旁放置 `portable.flag` 或设置 `TRACE_PORTABLE=1`（数据写入 `<安装目录>/trace-data`）。Linux VPS 部署请直接阅读完整运维文档 [`cmd/trace-server/deploy/README.md`](cmd/trace-server/deploy/README.md)；Android 伴侣端构建需 JDK 17 与 Android SDK 36，步骤见 [`docs/guides/android-companion.md`](docs/guides/android-companion.md)。</sub>

**2 · 常用工程与打包命令**

```powershell
go run ./tools/check -fast                                        # 本地快速质量门禁（文档/格式/vet/依赖方向/受影响单测）
go run ./tools/package -install                                   # 构建 NSIS 3.13 每用户包并静默安装至 trace-dev 通道
go run ./tools/package -server                                    # 交叉编译 Linux amd64/arm64 trace-server 发布归档
go run ./tools/uishots -readme-out docs/assets                    # 无头合成渲染并刷新 README 4 张精选桌面截图（TRACE_QUIET=1）
```

<sub>安装通道严格隔离：正式版安装至 `%LOCALAPPDATA%\Programs\trace`（数据 `%LOCALAPPDATA%\trace`，缓存 `文档\trace`），开发版使用独立 `trace-dev` 目录、卸载项与单实例锁；卸载通过系统“已安装的应用”完成，默认完整保留用户数据与缓存目录。</sub>

## 界面与核心功能导览

<table>
<tr>
<td width="50%" valign="top">
<img src="docs/assets/trace-player.png" alt="TRACE 原生媒体播放层：通栏透明渐变控制栏、倍速、弹幕、字幕、音量与全屏控制">
<br><sub><b>内置原生播放器</b>：Media Foundation 解码、保音高 0.5x–3.0x 倍速与长按右键临时 3.0x、纯 Go 弹幕/字幕/章节跳转。</sub>
</td>
<td width="50%" valign="top">
<img src="docs/assets/trace-subscriptions.png" alt="TRACE 订阅管理页：圆形头像网格、搜索与策略筛选、录制中状态标记及全部账号与检查计划入口">
<br><sub><b>跨站订阅与原子能力标签</b>：同一订阅可关联四站点多个账号，支持 4 套意图预设、7 项原子标签与批量策略筛选。</sub>
</td>
</tr>
<tr>
<td width="50%" valign="top">
<img src="docs/assets/trace-tasks-live.png" alt="TRACE 任务页直播录制视图：B 站与抖音并发录制、行内异常明细及本机 .part 实时预览面板">
<br><sub><b>并发录播与零连接实时预览</b>：不限同时录制路数，行内展示分片/码率异常明细，直接读取本机 `.part` 文件预览。</sub>
</td>
<td width="50%" valign="top">
<img src="docs/assets/trace-mobile.png" width="260" alt="TRACE Android 伴侣端主页信息流界面：412x915 竖屏布局、五项站点筛选与订阅头像条">
<br><sub><b>Android 零落盘伴侣端</b>：局域网扫码直连电脑端，共享已读状态、流式看图播片、控制任务并支持系统分享缓存。</sub>
</td>
</tr>
</table>

| | |
| :-- | :-- |
| **四分类内容冲突保护与原子替换** | 定期与手动全部缓存先在 `.trace-stage-*` 完成校验，遇到源站删除/降级硬拦截保护本地缓存；内容改写时默认“保留两版”无损归档。 |
| **慢速防风控队列与独立退避** | 四站点各自维护串行 API 间隔、每小时自动请求额度、阶梯/翻倍退避与下载熔断；慢速全部缓存队列可随时暂停、重启续跑。 |
| **无锁增量索引与安全删除** | 每个缓存条目自带独立 `item.json` 清单，SQLite 索引随时可从磁盘重建；删除仅清理 TRACE 登记文件，绝不误删用户自放文件。 |
| **多端协同与便携导入导出** | 支持订阅规则导入导出（`trace-subscriptions.json`）、网盘目录增量导入与冲突合并，以及多节点分段直播录像自动合并。 |

### 三端协同工作流

- **Linux VPS 无人值守归档（`trace-server`）**：部署在 Debian / Ubuntu 等 Linux 服务器上，仅同步订阅与凭证后缓存启动之后的新内容与直播，并在每条目或直播分段落盘后调用内置 `rclone` 上传网盘并自动清理本机空间（完整步骤见 [`cmd/trace-server/deploy/README.md`](cmd/trace-server/deploy/README.md)）：

```sh
sudo -u trace /opt/trace/trace-server init --data /var/lib/trace/data --export /srv/trace/export --public-address <VPS地址>
sudo -u trace /opt/trace/trace-server upload-test --data /var/lib/trace/data
sudo systemctl enable --now trace-server
```

- **Android 局域网零落盘伴侣（`trace-mobile`）**：在桌面端 **设置 › 移动端** 开启监听（默认正式版 `:47381`、开发版 `:47382`）后，使用 Android 手机扫码或核对 16 位电脑身份码完成一次配对，即可在同一 Wi-Fi 或 VPN（如 Tailscale）下流式看图播片、管理订阅标签、控制任务/冲突并通过系统分享菜单让电脑端入队缓存（完整步骤见 [`docs/guides/android-companion.md`](docs/guides/android-companion.md)）。

<details>
<summary><b>展开查看：默认目录布局、端口与快捷操作摘要</b></summary>
<br>

- **桌面数据与缓存目录**：默认数据位于 `%LOCALAPPDATA%\trace`（开发版 `trace-dev`），媒体缓存位于 `文档\trace`（便携模式位于 `<安装目录>/trace-data`），绝不写入 `%APPDATA%` 或用户主目录。
- **默认网络端口**：Linux 远程服务端 `trace-server` 默认 `:47380`；桌面端移动伴侣服务正式版 `:47381`、开发版 `:47382`（默认关闭，仅监听局域网私有网段与 VPN 虚拟网卡）。
- **常用播放与看图快捷键**：播放层 `Space`/`K` 播放暂停、`←`/`→` 快退快进 5 秒（长按 `→` 或鼠标右键临时 `3.0x`）、`↑`/`↓` 音量、`M` 静音、`D` 弹幕、`F` 全屏、`,`/`. ` 调速、`[`/`]` 切换分 P 或录像分段、`Esc` 关闭；完整列表见 [设置与快捷键参考](docs/reference/settings-and-shortcuts.md)。

</details>

### 其他特性

- **原生自适应布局与无头视觉回归**：支持沉浸式标题栏与 1280 / 1000 / 720 三档无横向溢出布局，由 `tools/uishots`（150 场景 / 450 张 PNG）持续校验布局与无障碍断言。
- **画质复查、历史补全与短视频临时预览**：发布 72 小时内新缓存条目支持延迟自动复查更高画质；微博支持离线统计与一键历史补全；抖音、微博与 X 支持 ≤ 128 MiB 单文件 MP4 零入库临时预览。
- **签名应用内更新与安静工程模式**：正式版支持 Ed25519 签名与版本绑定证明（`traceAttestation`）更新校验；开发与自动化门禁全程遵循 `TRACE_QUIET=1` 零弹窗、零音频、零焦点干扰契约。
- **Windows 按通道开机自启与离线开播提示**：支持按通道隔离写入当前用户开机自启（以 `--background` 静默进托盘），卸载时仅清理当前通道项；重新启动时纯离线提示关机空档内可能错过的开播。

## 文档导航

| | |
| :-- | :-- |
| **[快速上手指南](docs/guides/quick-start.md)** | 安装通道、便携模式、四站点登录、订阅追踪与日常排障 |
| **[Linux VPS 远程部署](cmd/trace-server/deploy/README.md)** | `trace-server` 初始化、systemd 服务、防火墙与 `rclone` 网盘归档正本 |
| **[Android 伴侣端指南](docs/guides/android-companion.md)** | 局域网/VPN 开启、扫码与手动身份码配对、Windows 防火墙与排障 |
| **[CLI 与环境变量参考](docs/reference/cli-and-env.md)** | 桌面启动参数、`trace-server` 子命令、`TRACE_*` 环境变量与工程工具命令 |
| **[设置与快捷键参考](docs/reference/settings-and-shortcuts.md)** | `settings.json` 配置项、默认站点策略、播放层与看图层全套快捷键 |
| **[四站点能力与链接参考](docs/reference/site-capabilities.md)** | 支持的链接与短链格式、登录要求、缓存范围与默认限流护栏 |
| **[架构与子系统设计](docs/design/architecture.md)** | 进程边界、依赖方向不变量、代码目录与六份专题设计入口 |
| **[路线图与验收基线](docs/delivery/roadmap.md)** | 能力范围、MVP 基线与自动化/实机验收场景（完整索引见 [`docs/README.md`](docs/README.md)） |
| **[开发者与 Agent 入口](AGENTS.md)** | 开发流程、代码规范、质量门禁、审查口径与教训沉淀 |

## 数据、安全与隐私

- **零遥测与本地优先**：TRACE 不收集、不上传任何使用遥测，仅向用户主动操作或明确开启规则的目标站点、用户配置的 `trace-server` 或局域网配对设备通信。
- **按站点加密凭证隔离**：桌面端登录凭证以 Windows DPAPI 按站点分文件、分熵加密保存于 `<DataDir>/credentials/{bilibili,douyin,weibo,x}.bin`；媒体 CDN 与短链请求均不携带站点 Cookie，日志、错误消息、历史记录与缓存清单全面脱敏。
- **证书指纹固定与零落盘伴侣**：`trace-server` 与 `trace-mobile` 均强制 TLS 1.3 并校验自签名证书 SHA-256 指纹防中间人劫持；移动端响应带 `Cache-Control: no-store`，仅在内存中浏览，不在手机存储缓存内容。
- **防风控与安全合规**：全站保持串行 API 请求与每小时自动额度护栏，遇风控或限流立即停止不自动重试，绝不尝试破解验证码。安全漏洞请通过 [`SECURITY.md`](SECURITY.md) 私密上报。

## 参与贡献与许可证

- 问题交流、使用反馈与功能建议请前往 **GitHub Discussions**；协作者提交 PR 请遵循 [`CONTRIBUTING.md`](CONTRIBUTING.md)（小 PR、Conventional Commits、DCO `git commit -s`、通过 `go run ./tools/check`）与 [`REVIEW.md`](REVIEW.md)。
- 仓库每周一在 `main` 上执行只读 `Release Build Check`（空闲周跳过重型构建并保留文档与漏洞审计，绝不自动发布公开 GitHub Release）。
- 自有源码与文档采用 **[MIT](LICENSE)** 许可证；完整第三方开源许可与通知见 [`THIRD-PARTY-NOTICES.txt`](THIRD-PARTY-NOTICES.txt)。
