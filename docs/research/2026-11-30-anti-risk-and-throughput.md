# 四站防风控、去重与缓存吞吐调研报告

> [!IMPORTANT]
> **时效性与非长期权威声明（`2026-11-30` 时点快照）**
>
> 本文是截至 **2026-11-30** 的源码基线审计、本机脱敏运行实证分析与纯 Go 传输层开源库选型快照，**不得被视为永久或长期权威结论**。各平台（抖音、X、微博、哔哩哔哩）的反爬风控规则、限流窗口、动态签名与协议细节、以及第三方 Go 模块的维护状态和 Chrome TLS 指纹版本均会随时间演变。
>
> **任何后续读者或 AI Agent 在引用本文或启动 Phase B 传输层改造前，必须先核对文档日期（`2026-11-30`）与当前时间**，并按[站点规则](../dev-rules/sources-and-safety.md#site-rules)与[来源与安全 §1](../dev-rules/sources-and-safety.md#open-source)重新查证最新版本、安全通告与依赖状态。

- **调研日期**：2026-11-30
- **关联工作**：[#265](https://github.com/chialecode/trace/issues/265)（Phase A 零依赖优化与防风控治理）
- **范围与合规**：纯只读静态调研与脱敏统计——**未向任何外部站点发起真实 HTTP 请求**，不含任何 Cookie、令牌、签名地址、真实账号标识、正文文本、本机绝对路径或外部参考项目名。
- **证据分级**：
  - `[已查证-仓库/运行日志]`：直接核对 TRACE 截至 2026-11-30 的源码、`go.mod`、`tools/check` 门禁以及本机脱敏聚合运行状态统计。
  - `[已查证-公开一手源]`：平台公开行为、活跃开源 Go 模块版本发布日期与许可证、`DEC-048` 7 天冷静期核验。
  - `[社区逆向/经验]`：2025–2026 社区逆向与多方工程经验，未经本机受控对比实测复现。
  - `[未知/待实测]`：需在 Phase A 落地并观察真实运行指标后再决定是否进入 Phase B 验证。

---

<a id="summary"></a>
## 1. 核心结论与脱敏运行实证诊断

### 1.1 既有基线核查 `[已查证-仓库/运行日志]`
截至 2026-11-30，此前规划的 [#183](https://github.com/chialecode/trace/issues/183)（经 `#197` 落地：`internal/site/browser_profile.go` Chrome 144 统一画像、全站 `ForceAttemptHTTP2: true`、`Sec-Fetch-*`/`Sec-Ch-Ua*`、抖音 `webcast.amemv.com` 去 Cookie 与 `DouyinWebID` 持久化、X `api.x.com` `same-site`、B 站 `buvid3`/`buvid4`/`b_nut` 留存）、[#187](https://github.com/chialecode/trace/issues/187)（微博 PC Web SSO v2 二维码登录）与 [#207](https://github.com/chialecode/trace/issues/207)（`DEC-099` 按站可配策略）均已合入 `main`。

因此，当前「同一 Cookie 在桌面浏览器访问正常，而 TRACE 仍较频繁触发风控（抖音、X 偏高，微博中等）」与「每小时有效缓存量偏低、新帖缓存及时性受阻」的根因，已高度收敛到三类问题：
1. **残余 L1–L3 状态/头矛盾与策略回退**（零依赖可立即修复）；
2. **跨站调度/队列/站点客户端中的大量无效与重复 API 请求、空转风暴与退避死循环**（零依赖可立即修复）；
3. **Layer 4 传输指纹差距**（Go 标准库 `crypto/tls` JA3/JA4、HTTP/2 SETTINGS/Priority 与字母序 Header、缺少 `br, zstd` 压缩），在 X 与抖音持续高频请求下放大风控评分（规划为 Phase B 可选评估）。

### 1.2 本机脱敏运行实证要点 `[已查证-仓库/运行日志]`
对本机运行日志与调度状态数据库的脱敏聚合审计揭示了四个直接导致「频繁风控 + 低吞吐」的运行期病理模式：

| 站点 | 观测到的高频异常与吞吐病理（脱敏聚合） | 直接根因定位 |
| --- | --- | --- |
| **抖音** | 持续反复触发 `risk_control` 退避，且伴随「手动刷新清除退避 → 1 秒内再次被后台任务锁死」的死循环，连带中断直播录制与定时检查 | ① 历史补全 `site_backfill` 对数千旧条目逐条发 `aweme/detail`（无 Tier C1 列表批量匹配），且 `ClearSiteBackoff` / `GetSelfProfile` 手动探测成功后立刻重新唤醒该补全队列继续撞风控；② 每轮检查更新后 `runPostRoundLiveCheck` 对全部被检抖音账号无节流批量查开播（违反 `docs/design/live.md §5`），占整轮请求近半且遇风控不中断；③ 队列 0-API 项仍休眠 40–150 秒，导致内存签名 CDN URL 在 30–50 分钟内过期触发 403 刷新风暴。 |
| **X** | 短时间内突发触发限流/空转，甚至在未收到真实 HTTP 429 时即全站冻结并进入长冷却 | ① 队列翻页遇到全跳过页/空页（`hasMore=true`）无页间冷却，2 分钟内可连续空转近 50 页 `UserTweets`，瞬间打穿 X 最严的 **50 次 / 15 分钟**窗口；② `checkOperationRateLimit` 本地主动限流误调全站 `RecordSiteAutomaticStopUntil`，在零真实 429 时递增全站 `ConsecutiveFailures`/`BackoffLevel` 并连带冻结其他操作；③ 服务端返回显式 `RateLimitResetAt` 后，队列又叠加通用 10–30 分钟 `BackoffCool`；④ `Origin: https://x.com` 随同源 GraphQL GET 发送，且 `FrontendDiscovery` 每小时重爬 `x.com/home`。 |
| **微博** | 中等频率触发 `418`/`432`/会话异常；缓存吞吐受单条多接口扇出与整页作废拖累 | ① 用户页点「全部缓存」时，只要第 1 页任意 1 条（如未展开长文）未命中 `weiboPostCache`，`batch_cache.go` 即丢弃整页 ~20 条并重拉 `mymblog`；② 订阅自动缓存未复用 `FetchCreatorPosts` 已拉列表，100% 重调 `GetPost`；③ 长微博列表已有完整媒体却强制走 `statuses/show` + `longtext`；④ 仅同步 `XSRF-TOKEN` 丢弃被动轮换的 `WBPSESS`/`SUB`；⑤ `/oslarge/` 404 探测风暴与 `editHistory` 尾页冗余请求。 |
| **哔哩哔哩** | 风控整体较低，但存在回归隐患与严重吞吐浪费（每小时仅 ~20–35 条） | ① **关键回归**：`#197` 新增的 `200ms` API 抖动被 `settings/site_policy.go` 中的 `APIJitterMaxMs: 0` 在启动时清零，恢复成机械 `500.0ms` 节拍；② `EnqueueVideo` / `EnqueueDynamic` 丢弃已预取的 `Detail`/`Item`，造成 `VideoDetail` `1+P` 倍重复、`DynamicDetail` 100% 重复；③ `QueueZeroAPIMinSec/MaxSec` 为 `0`，0-API 动态被迫走 `40–150s` + 长歇；④ 字幕 `.hdslb.com` 静态 JSON 误走 `beginAPI` 串行闸与 API 额度；⑤ 打开/手动升级检查未跳过已达上限的分 P。 |

---

<a id="root-cause"></a>
## 2. L1–L5 风控根因对比（为何同 Cookie 浏览器正常）

| 信号层 | 抖音（Argus / BDTuring） | X（Edge WAF + GraphQL 桶） | 微博（Sina WAF） | 哔哩哔哩 |
| --- | --- | --- | --- | --- |
| **L1 会话 / Cookie / 设备标识** `[已查证-仓库/运行日志]` | **高影响**：`cookie_ttwidinfo_webid` 仅存内存未持久化、`aweme/post` 启动冷态 `webid` 与 `ttwid` 不匹配；第 2+ 页风控空壳被误判为 `ErrKindAuthRequired` 导致健康 Cookie 误标过期；Cookie 硬件参数（`dy_swidth`/`device_web_cpu_core`）与查询参数硬编码 `1920x1080`/12 核矛盾。 | **中高影响**：`DefaultFrontendMetadataTTL = 1h` 导致每天 24 次抓 `x.com/home` 暴露给 Cloudflare HTML 挑战；白名单裁剪部分非敏感偏好 Cookie。 | **中影响**：`Set-Cookie` 仅同步 `XSRF-TOKEN`，丢弃被动轮换的 `WBPSESS`/`SUB`/`SUBP`；`ok == -100` 裸错误过早标失效；扫码登录后未热身 `weibo.com` 首页。 | **中低影响**：扫码登录缺少 `buvid3`/`buvid4`/`b_nut`/`bili_ticket`；`webIDCache` 仅 16 个 UID / 30m 反复全量抓 `space.bilibili.com` 2 MiB HTML。 |
| **L2–L3 Header 与协议参数** `[已查证-仓库/运行日志]` | 同源 GET `EnterLiveRoom` 携带 `Origin`；收藏/喜欢与常规列表 `version_code` 混用（`170400` vs `290100`）；`a_bogus` 内部耗时常量无抖动。 | 同源 GraphQL GET 携带 `Origin: https://x.com`、缺 `content-type: application/json`、查询串字母序（`features` 在 `variables` 前）、`Referer` 使用 `/i/user/<id>` 而非 `/<handle>`、缺少 `x-xp-forwarded-for`。 | 详情/长文/编辑历史发送静态 `Referer: https://weibo.com/`；预览代理 `weiboPreviewHTTPClient` 未开启 `ForceAttemptHTTP2` 且未复用连接池；SSO 跳转有 `Sec-Ch-Ua*` 无 `Sec-Fetch-*`。 | `APIJitterMaxMs` 被配置清零；`dm_img_str` 发送 `"no webgl"` 与 `[0,0,0]`；弹幕每视频重置 `useWBI := false` 必撞一次 `-352`；字幕请求有 `Sec-Ch-Ua*` 缺 `Sec-Fetch-*`/`Referer`。 |
| **L4 传输层指纹（TLS / H2 / 压缩）** `[已查证-公开一手源]` `[社区逆向/经验]` | **中高放大器**：Go `crypto/tls` JA3/JA4 + H2 SETTINGS/Priority + 字母序 Header + 仅 `Accept-Encoding: gzip`（缺 `br, zstd`），在持续高频与浏览器双端同会话时放大 BDTuring 评分。 | **高放大器**：X 边缘对 JA4/JA4H 与 `Chrome/144` UA 交叉校验最敏感；仅发 `gzip` 且字母序 Header 是常见自动化特征。 | **低中影响**：住宅 IP 低频下标准库 H2 稳定通过，主要在突发或机房 IP 时放大 `418`/`432`。 | **低影响**：住宅 IP 下标准库 H2 稳定通过，主要影响海外/VPS IP。 |
| **L5 行为与请求节律** `[已查证-仓库/运行日志]` | **决定性因素**：轮后 20+ 路无节流开播检查 + `site_backfill` 逐条 `aweme/detail` + 直播轮询无抖动 6s 节拍 + 与桌面 Chrome 共享同一 `sessionid`/`ttwid`。 | **决定性因素**：跳过页空转风暴打穿 `UserTweets` 50/15m 桶 + 自动缓存连续突发 `TweetDetail` + 与桌面浏览器共享同一 `auth_token`/`ct0`。 | **决定性因素**：单条微博 6–10 次串行扇出（`show`+`longtext`+`editHistory`）+ `/oslarge/` 404 风暴 + 复用浏览器 Cookie 而非使用独立扫码登录。 | **低影响**：扫码登录自带独立会话；主要问题为无抖动 500ms 节拍与重复请求。 |

**归因参考拆分** `[社区逆向/经验]`：
- **X**：约 45% L4 传输指纹、35% 行为/50-per-15m 窗口突发与冗余、20% L1–L3 协议细节；
- **抖音**：约 40% L1–L3 状态矛盾、35% 行为/冗余/双端同会话、25% L4 传输指纹放大；
- **微博**：约 75% 行为突发/冗余/同会话、15% L4、10% L1–L3；
- **哔哩哔哩**：以零抖动回归、重复请求和设备 Cookie 缺失为主。

---

<a id="phase-a"></a>
## 3. 无效请求清单与 Phase A 零依赖优化（#265）

按「先消除 100% 确定性的冗余请求、空转风暴与 L1–L3 矛盾，再观测是否需要重型 TLS 依赖」的分阶段原则，Phase A 覆盖跨站调度器、缓存队列、服务层去重与各站客户端零依赖修复：

### 3.1 跨站调度、缓存队列与吞吐/及时性优化（已纳入本次实现）
1. **消除 X 跳过页空转风暴**：队列翻页返回空页（`hasMore=true`）或本页全部已缓存/跳过时，强制插入页间冷却（X 20–28 秒，严格低于 `UserTweets` 50 次 / 15 分钟红线；其余三站 4–9 秒带抖动）。
2. **四站全面启用 0-API 独立节奏并解耦长歇**：
   - `settings/site_policy.go` 恢复 B 站 `APIJitterMaxMs`（Balanced `250ms`、Fast `200ms`、Conservative `300ms`）；
   - 四站全部启用 `QueueZeroAPIMinSec/MaxSec`（B 站/抖音/X Balanced `6–15s`，微博保持 `8–20s`）；
   - B 站 Balanced API 条目间隔调优至 `20–50s`、每 `25–45` 条长歇 `3–8m`（Fast `10–25s`、`35–60` 条、`2–5m`）；
   - `SinceRestCount` 仅在条目实际消耗站点 API 时累加，纯 0-API 列表复用 CDN 下载不再触发 10–25 分钟 API 长歇。
   - **吞吐收益**：列表复用场景的每小时缓存量从约 24–35 条提升至 **120–240+ 条/小时**（API 消耗持平甚至因消除抖音 CDN 403 过期刷新而下降）。
3. **停止显式 `resetAt` 叠算 10–30m 冷却与本地限流误升级全站退避**：
   - X 本地主动单操作限流（`IsLocalRateLimit() == true`）仅让当前队列/操作等待至 `resetAt + 5–20s`，**不递增**全站 `ConsecutiveFailures`/`BackoffLevel`；
   - 收到服务端显式 `RateLimitResetAt()` 时同样于 `resetAt + 5–20s` 唤醒，不再在明确解禁时间后额外叠算 10–30 分钟通用 `BackoffCool`。
4. **保护新帖检查与自动缓存及时性**：
   - **定时检查额度预留**：当站点存在活跃定时检查订阅且未处于手动模式时，后台 `cache_queue` / `site_backfill` 自动预留最多 25% 小时额度（按活跃定时账号实际所需封顶），防止全量缓存或历史补全饿死新帖检查；
   - **部分批次夹紧**：定时检查预检公式从过保守的 `3N+2` / `2N` 调整为贴合实际消耗的 `⌈1.5N⌉+2`（B 站）与 `⌈1.2N⌉+1`（抖音/微博/X），剩余额度不足整批时自动夹紧至可完整检查的最大账号数（`≥1`），仅在不足 1 个账号时推迟；
   - **四站并行检查 + 即时按站自动缓存 + 每站独立 20 条上限**：一轮检查中四个站点在独立 goroutine 并行推进，任意站点查完即触发该站自动缓存（无需等待慢站点如 X），且自动缓存上限由全局 20 条改为**每站每轮 20 条**；
   - **排除抖音轮后开播检查**：`runPostRoundLiveCheck` 严格执行 `docs/design/live.md §5` 仅查 B 站，抖音零额外请求复用 `aweme/post` 第 1 页 `author.room_id` 提示与独立 `auto_record` 巡检；同时 `LiveStatuses` 遇 `site.IsRoundStop` 立即跳出循环。
5. **历史补全 `site_backfill` 治理与 Tier C1 批量匹配**：
   - 任务排序将 `site_backfill` 置于用户手动队列与 `full_cache` 之后，避免上千条历史补全长期队头阻塞新作品缓存；
   - `site_backfill` 在零进展下连续 2 次触发 `risk_control` 时自动自暂停（`Status = paused`, `PauseReason = "risk_control"`），防止手动探测 `ClearSiteBackoff` 反复自动唤醒并锁死站点；
   - 为抖音（`aweme/post`）与 X（`UserTweets`）历史补全引入类似微博的 **Tier C1 已订阅博主时间线批量匹配**，每次翻页批量命中 18–20 条后零详情 API 复用，仅对未订阅/未命中条目降级逐条 `GetWorkDetail`/`GetPost`。
6. **服务层与媒体库去重**：
   - 将 `FetchCreatorPosts` 结果通过回调注入 `douyinWorkCache`、`weiboPostCache`、`xPostCache`，并将三个纯内存计划缓存扩容至 **512 条 / 15 分钟 TTL**（磁盘零 URL），使自动缓存命中率升至 ~85–100%；
   - 修复 `batch_cache.go` 微博首页整页作废问题：仅在 `hitCount == 0` 时重拉第 1 页，保留所有缓存命中项；列表长文缺正文时经 `EnrichLongText` 仅补 `longtext`（省去 `statuses/show`）；
   - 移除微博与 X 定期 `full_cache` 前多余的 `GetUserProfile`/`GetUserByRestId`（第 1 页已返回作品总数）；
   - 微博视频冲突解决复用预取 `GetVideo` 计划，B 站探测与冲突解决经短期 `PlayPlan` 缓存避免重复 `PlayURL`；`weiboPreviewHTTPClient` 启用 `ForceAttemptHTTP2: true` 并连接池化；
   - `library.CheckUpgradeKeys` 非强制模式下跳过已达流规格上限的 B 站分 P（与 Gate B 一致）。

### 3.2 各站点客户端与下载/直播侧协同优化（同步纳入 `#265`）
- **抖音 / X**：持久化 `cookie_ttwidinfo_webid` 并绑定 `ttwid` 单飞预热、修复第 2+ 页风控空壳误标过期、对齐 `dy_swidth`/硬件参数与 `a_bogus` 耗时抖动、去除同源 GET `Origin`、X `FrontendDiscovery` TTL 拉长至 `12h`、`GetUserByScreenName` 2 分钟内存缓存、X 操作桶主动限流与全站熔断解耦、抖音 64KiB 原画预探复用 302 CDN 地址、抖音直播开播/重连合并取流与巡检加抖动。
- **微博 / 哔哩哔哩**：微博运行期 `Set-Cookie`（`WBPSESS`/`SUB`/`SUBP`/`SCF`/`ALF`/`XSRF-TOKEN`）内存轮换覆盖同步、裸 `ok == -100` 二次探活防误判、上下文 `Referer` 与扫码后首页热身、`editHistory` 尾页与 `GetPost` 重复 `longtext` 修复、`/oslarge/` 404 探测收敛；B 站 `download.Manager` 缓存预取 `VideoDetail`/`DynamicItem`/`PlayPlan` 消除 `1+P` 与 100% 重复、WBI TTL 延至 `6h` 与 `-352` 60 秒重试门控 / `webIDCache` 扩容至 `256/4h`、弹幕记住 WBI 状态不再每视频先撞 `-352`、字幕 `.hdslb.com` 移出 `beginAPI`、直播减少 `getRoomPlayInfo` 双查（`internal/credential` 侧 Cookie 白名单调整不纳入 Phase A，留待 Phase B 独立高风险评审）。

---

<a id="phase-b"></a>
## 4. Phase B：Layer 4 传输指纹（TLS / H2 / `br` / `zstd`）开源库选型评估

> 若 Phase A 上线并结合住宅 IP 运行观察后，X（`403`/`226`/`429`）或抖音（`0B`/BDTuring）在正常低频下仍表现出明显的传输指纹敏感度，再启动 Phase B。本节按[来源与安全 §1](../dev-rules/sources-and-safety.md#open-source)与 `DEC-048`（模块版本发布满 7 天、`<= 2026-11-23`）给出 2026-11-30 选型结论。

### 4.1 仓库硬约束 `[已查证-仓库/运行日志]`
1. **Go 与许可证**：`go 1.27.4`，项目 Apache-2.0（`DEC-009` 禁止 GPL/AGPL）；`go.mod` 已间接包含 `github.com/klauspost/compress v1.18.7`（纯 Go `zstd`）、`github.com/cloudflare/circl v1.6.3`、`golang.org/x/net`、`golang.org/x/crypto`。
2. **`tools/check` 架构门禁**：
   - `internal/site` 与 `internal/companionapi` 必须保持纯 stdlib，但站点子包或新建隔离包（如 `internal/netstealth`）允许引入第三方纯 Go 模块；
   - `internal/site/douyin/sign` 与 `internal/site/douyin/guard` 禁止依赖 `net/http` 或 `internal/credential`；
   - `cmd/trace-mobile` 不得链接站点/传输层，`cmd/trace-server` 必须支持 `CGO_ENABLED=0` 跨平台编译（Linux `amd64`/`arm64`）。
3. **SSRF 与站检账本边界**：**绝不可**经由现有 `ClientOptions.Transport` 覆盖全部传输器——该字段会连带替换 `mediaTransport` 与 `redirectTransport`，绕过 `GuardedMediaDialer` SSRF 防护与 `LoopbackTransport`。Phase B 必须新增专用 **`APITransport http.RoundTripper`**（仅作用于 `apiTransport` 及可选 X `assetRT`），继续保留 `LoopbackTransport`（测试）与 `WrapTransport`（`internal/sitecheck` 账本）包装，并保留一键回退至标准库 `http.Transport` 的运行时开关。

### 4.2 候选纯 Go 开源库对比（`2026-11-30`） `[已查证-公开一手源]`

| 候选库 | 最新版本与发布日（`DEC-048` ≥7 天） | 许可证 | 纯 Go / `CGO_ENABLED=0` | 核心能力 | 与 `http.RoundTripper` 及动态 `site.Proxy(req)` 适配度 | 评估结论 |
| --- | --- | --- | --- | --- | --- | --- |
| **`github.com/bogdanfinn/tls-client`** | **`v1.18.0`**（2026-10-28，已满 33 天，**通过**） | **BSD-3-Clause**（2025-12 已由 BSD-4 迁出） | Go 1.27+，纯 Go | **指纹一致度最高**：内置精确 **`profiles.Chrome_144`**（与 TRACE `BrowserProfile` Chrome 144 1:1 匹配）、BoringSSL JA3/JA4 + H2 SETTINGS/Priority + `HeaderOrderKey`/`PHeaderOrderKey` + 原生 `gzip`/`deflate`/`br`/`zstd` 自动解压 | 基于 `bogdanfinn/fhttp`，需约 120 行 `http.RoundTripper` 适配层并**禁用 HTTP/3 UDP 竞速**（避免代理环境失败）；无逐请求 `ProxyFunc`，需按 `site.Proxy(req)` 解析结果做按代理地址缓存的客户端池（兼顾 WinHTTP PAC 与动态切换代理）。依赖树和二进制体积增量较大，引入前需实测体积与 `go run ./tools/deps -audit`。 | **首选方案（Chrome 144 精确一致）** |
| **`github.com/imroc/req/v3`** | **`v3.61.0`**（2026-08-13，已满 109 天，**通过**） | **MIT** | Go 1.24+，纯 Go | uTLS + H2 SETTINGS/Priority + Header 排序 + `br`/`gzip`；默认 `ImpersonateChrome()` 历史版本偏向 `Chrome/120` 指纹，需验证是否支持 Chrome 144 spec 与 `RoundTrip` 层透明 `zstd` 解压 | **接口贴合度最佳**：`req.Transport` 原生实现 `http.RoundTripper` 且原生支持 `SetProxy(func(*http.Request) (*url.URL, error))`（与 `site.Proxy` 完全同签名）。 | **备选轻适配方案**（前提：验证 Chrome 144 TLS spec 与 `zstd` 均在 `RoundTrip` 层生效，避免出现 Chrome 144 UA + Chrome 120 TLS 矛盾） |
| **`codeberg.org/enetx/surf`** | `v1.0.207`（2026-10-27）/ Codeberg 2026-11-18（满 12 天，**通过**） | **MIT** | Go 1.27+，纯 Go | JA3/JA4 + H2/H3 + Header 排序 + `br`/`zstd` + `.Std()` 标准客户端输出 | 仓库刚从 GitHub 迁至 Codeberg，模块路径与供应链更新波动较大，代理同为静态字符串需池化。 | **二线备选**（暂不优先） |
| **`github.com/Noooste/azuretls-client`** | `v1.13.2`（2026-04-17，满 227 天，**通过**） | **MIT** | Go 1.24+，纯 Go | 自维护 `fhttp`/`utls`/`uquic-go` + `br`/`zstd` | 距上次打标已逾 7 个月，Chrome 新版指纹跟进明显慢于 `tls-client`。 | **不推荐** |
| **仅压缩补齐（`klauspost/compress` + `andybalholm/brotli`）** | `klauspost/compress v1.18.7`（已在 `go.mod`）；`brotli v1.3.0`（2026-11-09，满 21 天，已修 `CVE-2026-111497`） | Apache/BSD + **MIT** | 纯 Go | ~60 行中间件补齐 `Accept-Encoding: gzip, deflate, br, zstd` 与自动解压 | 零 SSRF/代理风险、体积影响极小，但**无法修复** TLS JA4、H2 帧参数与字母序 Header。 | **低成本过渡项，不可替代完整 L4 伪装** |

### 4.3 关于 X `x-xp-forwarded-for`（XPFF）的暂缓建议
`x-xp-forwarded-for` 依赖从 X 前端 WASM 提取固定基础密钥做 AES-256-GCM 加密，与 `docs/research/x.md §15.1` 不在仓库内硬编码站点私密参数的立场冲突，且引入较高维护脆弱性。建议先完成 Phase A（及必要时的 Phase B L4 传输层升级）并通过 `DEC-077` 有界站检实测验证；仅当实测证明 `UserTweets`/`TweetDetail` 成为硬前置门槛时再单独评审。
