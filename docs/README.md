# TRACE 文档索引

[本地待办、设计取舍与流程试验](dev-rules/worklog.md)随代码交接。

先读[根入口](../README.md)；参与开发请先读 [AGENTS](../AGENTS.md)。

## 用户与运维文档

面向最终用户、部署运维者与外部评估者的场景化指南与速查参考：

| 主题 | 文档 | 说明 |
| --- | --- | --- |
| 快速上手 | [快速上手指南](guides/quick-start.md) | Windows 安装通道、便携模式、四站点登录、订阅追踪与日常排障 |
| 远程 VPS 部署 | [TRACE 远程版部署说明](../cmd/trace-server/deploy/README.md) | Linux `trace-server` 初始化、systemd 服务、防火墙、rclone 上传与升级正本 |
| Android 伴侣端 | [Android 伴侣端使用与配对指南](guides/android-companion.md) | 局域网/VPN 连接、扫码与手动身份码配对、Windows 防火墙、Android 构建与排障 |
| CLI 与环境变量 | [命令行与环境变量参考](reference/cli-and-env.md) | 桌面端参数、`trace-server` 子命令、`TRACE_*` 环境变量与工程工具命令 |
| 设置与快捷键 | [设置与快捷键参考](reference/settings-and-shortcuts.md) | `settings.json` 配置字段、站点策略默认值、播放器与看图层全套快捷键 |
| 站点能力与链接 | [四站点能力与链接识别参考](reference/site-capabilities.md) | 哔哩哔哩、抖音、微博与 X 支持的链接格式、登录要求、缓存范围与限流护栏 |
| 变更记录 | [更新日志](../CHANGELOG.md) | 当前预发布能力汇总与未来正式版 Release 说明 |

## 架构与开发正本

文档分层（DEC-028）：产品正本（需求、路线与验收、决定）→ 技术设计与界面 → 研究资料 → 开发规则。

| 问题 | 正本 |
| --- | --- |
| 用户要什么、做到哪 | [需求](requirements.md)（FR/NFR，状态分已实现、本阶段、待实现） |
| 先做什么、做到什么算基本可用、怎样验收、上游事项与已知限制 | [路线与验收](delivery/roadmap.md)（能力范围、MVP 基线、验收场景 AC、`OSS-*`） |
| 用户决定过什么 | [有效决定](decisions.md) |
| 系统怎样工作 | 技术设计：[架构、接口与原生界面](design/architecture.md)、[数据、缓存与信息流](design/data-and-cache.md)、[订阅、检查更新与自动缓存](design/subscriptions.md)、[直播](design/live.md)、[远程版、上传与导入导出](design/remote.md)、[移动端](design/mobile.md) |
| 界面怎样做 | [界面规范](ui.md) |
| 为什么选这套技术 | [技术选型研究](research/2026-11-05-stack.md)、[媒体与存储选型](research/2026-11-05-media.md)、[订阅、弹幕与直播选型](research/2026-11-07-subscriptions-live.md)、[抖音签名与直播录制选型](research/2026-11-12-douyin.md)、[X 开源客户端与协议依赖选型](research/2026-11-22-x.md)、[X 直播（Broadcasts）与 Spaces 录制方案及可行性调研](research/2026-12-27-x-live.md)、[失效静态图片公共 CDN 缓存回退研究](research/2026-11-25-expired-image-cdn.md)、[移动端选型](research/2026-11-26-mobile.md)、[小红书接入可行性与五站防风控伪装调研](research/2026-11-28-xiaohongshu-and-stealth.md)（2026-11-28 时点快照，非长期权威）、[四站防风控、去重与缓存吞吐调研](research/2026-11-30-anti-risk-and-throughput.md)（2026-11-30 时点快照，非长期权威） |
| 站点怎样请求 | [哔哩哔哩协议资料](research/bilibili.md)、[抖音协议资料](research/douyin.md)（静态调研，定稿在 §11）、[微博协议资料](research/weibo.md)（静态调研，定稿在 §13）、[X 协议与官方 API 资料](research/x.md)（静态调研，定稿在 §15） |
| 怎样提需求、开发、审查、合并与每周维护 | [开发流程](dev-rules/workflow.md)、[审查口径](../REVIEW.md)、[教训](../LESSONS.md) |
| 环境、命令、门禁、Git、打包与发布、生成物 | [工程规则](dev-rules/engineering.md) |
| 选型、站点规则、凭证、真实站点请求、公开内容 | [来源与安全](dev-rules/sources-and-safety.md)、[真实站点请求](dev-rules/workflow.md#site-requests) |
| 需要用户做什么 | [工作记录](dev-rules/worklog.md) |
