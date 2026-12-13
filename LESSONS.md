# 教训

开发中踩过、值得后来者避开的坑。每条：**规则** → 原因 → 证据（PR 号或日期）→ 出现次数。出现 3 次的提升进[开发规则](docs/dev-rules/workflow.md#lessons)或 [AGENTS](AGENTS.md)，并从这里删除。对其他项目也适用的教训，去那些仓库开 issue 分享。

## 本机环境

- **从 Agent 命令里启动常驻程序要先脱离作业对象。** Agent 的命令沙箱结束时会结束作业里的全部进程，托盘常驻的开发版会被一起关掉；先经 `explorer.exe` 的 `Shell.Application.ShellExecute` 启动，不行再 `CREATE_BREAKAWAY_FROM_JOB`（已写进[开发版自动安装](docs/dev-rules/engineering.md#dev-install)）。证据：2026-11-22。出现 1 次。
- **在 Windows 上用 Python 或脚本改文本文件要保留原换行符。** Python 的 `Path.write_text` 会把 `\n` 写成 `\r\n`，整个文件被改成 CRLF，文档检查与源码匹配型测试随之失败。读写用字节或 `newline=""`。证据：2026-11-24 另一个项目。出现 1 次。
- **在 `git worktree` 工作树里先单独跑完 `go run ./tools/check`，推送时用 `git push --no-verify` 并在 PR 写明原因。** `git push` 执行 `pre-push` 钩子时会注入当前工作树的 `GIT_DIR` 环境变量，`tools/release` 测试里的 `git init`、`git commit` 与 `git tag` 继承该变量后会直接改写工作树自身的分支引用与标签，导致 `HEAD` 被测试提交覆盖并报 `tag 'v0.1.1' already exists`。证据：2026-11-25（含 旧记录 56）。出现 2 次。
- **Windows 隔离沙箱桌面下不要把 `golang.org/x/sys/windows.EnumWindows` 的 `(r1=0, GetLastError=0)` 当成错误，也不要仅靠 `EnumWindows` 跨桌面判断窗口是否打开。** Agent 沙箱命令运行在零顶层窗口的隔离桌面上，`EnumWindows` 返回 `FALSE` 且 `GetLastError()==0`，`x/sys/windows` 会将其包装成 `syscall.EINVAL`（`invalid argument`），且隔离桌面看不到用户交互桌面上的窗口；应用自身在数据目录写入 `runtime-window.json`（按运行中 PID 核对），再以直接检查 `e1` 的 `EnumWindows` 兜底。证据：旧记录 84（2026-11-25）。出现 1 次。
- **在 Windows 上用 MyGo `v0.10.0` 构建 Android 时须将 `JAVA_HOME` 设为 JDK 17、在 `.mygo/android/` 补放 `gradlew.bat`，并在有代理时经 `GRADLE_OPTS` 与参数转发 `-Dhttp(s).proxyHost/Port`。** MyGo `v0.10.0` 的 `internal/mobile/android/embed.go` 遗漏了 `gradlew.bat` 导致 Windows 报找不到文件；固定 Gradle `8.14.3`（内置 Kotlin DSL `2.0.21`）与 `jvmToolchain(17)` 遇 Android Studio JBR `25.0.4` 会抛 `IllegalArgumentException: 25.0.4`；Java/Gradle 不读取 `HTTP(S)_PROXY` 环境变量会在 10 秒后超时。证据：旧记录 117（2026-11-26）。出现 2 次。

## 解析与站点

- **把外部 JSON 里的数字转成 `int` 前先夹住范围。** 站点返回的计数可能超过 32 位，`int(parseJSONInt64(x))` 在 32 位平台会溢出，CodeQL 也会报“不正确的整数转换”；统一用夹在 `MinInt32`～`MaxInt32` 的 `parseJSONInt`。证据：旧记录 17。出现 1 次。
- **真实站点检查在步骤里遇到本机异常也要写出脱敏回执。** 一次检查的账本只有 1 次运行，程序在中途因本机缺陷崩溃却没写回执，等于白白用掉额度、还要另开编号重新授权；每一步都要有异常恢复，崩溃前先落盘已得结论。证据：ACT-022（2026-11-21）。出现 1 次。
- **脱敏扫描复合格式 Cookie 时要同时登记拆分后的子令牌，并跳过布尔/空值字面量。** 部分站点 Cookie 形如 `1.0.0-<token>` 或 `<token>|<timestamp>|...`，日志或异常若只带出截取后的 `<token>` 会漏过整串匹配；而 `false`、`true` 等字面量直接送入全文秘密扫描会与回执 JSON 布尔值相撞导致拒绝落盘。证据：旧记录 52（ACT-026，2026-11-24）。出现 1 次。
- **多同类整数字面量参数的签名/协议函数须用命名结构体或独立槽位边界测试逐项校验，不能让单测复用同一调用顺序做自循环验证。** `pickCanaryByte(digest, start, sentinel, fallback)` 三处调用把 `start` 与 `sentinel` 全部写反且自检测试复制了同样参数，宽容接口未拦截这 3 字节掩盖了缺陷，导致高敏接口 `aweme/favorite` 持续静默返回 0 字节直至单变量对照实测才定位。证据：旧记录 88（ACT-028，2026-11-25）。出现 1 次。
- **抖音 Web 请求的 `webid` 须同步服务端响应头 `cookie_ttwidinfo_webid` 并绑定到当前 `ttwid` 哈希，高敏接口冷启动前应自动预热同步，且不得漏判 `x-vc-bdturing-parameters` 响应头。** `aweme/favorite` 会校验查询参数 `webid` 与当前 Cookie `ttwid` 绑定值的一致性；在 `NewClient` 随机生成 19 位 `webid` 且忽略响应头 `cookie_ttwidinfo_webid` 会 100% 触发 `HTTP 200 0B` 与 `x-vc-bdturing-parameters` 动态校验拦截，且只查 `bdturing-verify` 会导致诊断漏报。改为按 `ttwid` SHA-256 哈希维护并签名前原地替换 `webid`、`Favorites` 冷启动自动单飞预热 `profile/self`，并在错误文案与安全日志键中明确记录 `x-vc-bdturing-parameters`。证据：旧记录 186（ACT-031，2026-11-28）。出现 1 次。
- **协议检查与合成测试验证带筛选参数的列表接口时，必须同时核对第 1 页之后的翻页游标（`since_id`/`cursor`/`HasMore`）与终止条件，不能只验证第 1 页条目过滤。** 微博 `ACT-023` V-05 仅检查了 `mymblog?feature=1` 第 1 页返回条数与转发过滤，未核查 `feature=1` 响应不返回 `since_id`，且合成测试服务端照搬了 `feature=0` 的 `since_id`，导致默认启用 `feature=1` 后全部微博手动与定期「全部缓存」在 1 页 API 后提前截断，并与用户页 `feature=0` 游标混用跳过中间原创。证据：旧记录 339（2026-12-07，回归自 旧记录 165）。出现 1 次。
- **站点响应里缺字段不等于内容已删除；只有站点明确给出的墓碑或不可见标记才算。** X 引用帖缺 `quoted_status_result` 时，解析器一律标“引用的原帖已被删除或不可见”，但响应里其实还有被引用帖的编号和链接。列表载荷因为“已标不可见”被当成完整载荷直接生成缓存计划，开发版资源库里 64 条引用被存成不可见，而它们的链接里都还留着被引用帖的地址。缺正文时保留编号，缓存前按编号补读，补读结果才决定是否不可见。证据：旧记录 412（2026-12-12）。出现 1 次。
- **为一条内容补读的附属请求失败时，不要把它的错误类型原样当成主内容的结论返回。** X 引用帖补读被引用帖得到 403 `forbidden` 或未识别的业务错误时，原样返回的 `forbidden`/`unavailable` 被调用方当成可见的引用帖本身不可见或无权限：历史补全写 `SkipAutoRecheck`，强制刷新按“远端降级”拒绝，打开帖子提示无权限。整个会话的错误（限流、登录失效、风控）原样返回以便退避；只关乎附属内容的判定（明确墓碑与单帖错误码除外）改成可重试错误，并在测试里断言错误类型，而不只断言 `err != nil`。证据：旧记录 413 第 2 轮审查（2026-12-12）。出现 1 次。
- **一次性存量修复要强制走能真正修好它的读取路径，不能让更便宜的载荷顶替。** X 存量引用复查入队后，订阅作者的条目会先拿作者时间线匹配；时间线载荷带着同样的缺陷时，复查记为“已复查”就结束，从不调用 `GetPost`，而一次性标记不会再入队，条目永远修不好。凡是修复依赖某个读取路径的，用与入队相同的判定让匹配逻辑跳过替代载荷，并用测试锁住。证据：旧记录 416 第 1 轮审查（2026-12-12）。出现 1 次。
- **共享错误类型不要替缺失的站点字段填“兼容默认值”。** `site.Error.Error()` 在 `Site` 为空时默认输出 `bilibili`，哔哩哔哩适配器 121 处错误都靠它显示站点，结果抖音直播的 FLV 格式错误在日志与录制异常里被标成 `bilibili [schema_changed]`，`SiteOf` 又对哔哩哔哩错误返回空串，订阅轮不得不另写“未标站点归给哔哩哔哩”的兜底。适配器错误一律显式填 `Site`（有 AST 守卫测试），不属于任何站点的错误留空、不带前缀。证据：旧记录 406（2026-12-12）。出现 1 次。
- **不要对带查询签名参数或非标准图床（`zzx.sinaimg.cn`、`*.us.sinaimg.cn` 等）的站点图片 URL 改写路径或主机；所有路径/主机候选扩展点与去水印改写都必须与预览升大图保持同一签名守卫。** 微博等图床对私密或受限图片使用路径/主机绑定的查询签名（HMAC），若仅在预览升大图时跳过，而在下载候选扩展、去水印改写（`/oslarge/`、`/large/`）或跨节点主机替换处漏守卫，会破坏签名并引发必然的 HTTP 403。统一在全部路径与主机派生入口复用同一签名及不可改写主机守卫，对带查询串或受限主机的 URL 保持原样请求。证据：旧记录 450（2026-12-13）。出现 1 次。

## CI

- **测试里不要写死会过期的日期。** 固定的 Cookie 过期时间、证书有效期或“未来”日期到期后测试会突然失败；用相对当前时间计算。证据：2026-11-24 另一个项目的 CI。出现 1 次。
- **测试等后台流程时，别把“清单已更新”当成后续文件操作也已完成。** 直播兜底恢复按设计先原子提交清单、再删除 `.part`；用例轮询到清单 `complete` 后立刻断言 `.part` 已删，`-race` 下两步之间的窗口足以让断言先跑，CI 偶发失败。对后续的删除或改名同样做有界轮询，不放宽断言本身。证据：旧记录 410（2026-12-12）。出现 1 次。
- **依赖进程全局 `runtime.ReadMemStats`（或同类进程全局堆/分配统计）断言的测试不要加 `t.Parallel()`。** 同包并行测试的在途堆分配（尤其在 `-race` 下）会拉高进程全局 `HeapAlloc` 增量并触发误报；这类测试保持串行执行，避免与同包并行测试争用全局统计。证据：旧记录 335（2026-12-06，回归自 旧记录 326）。出现 1 次。

## 直播与存储

- **不要把应用退出超时（30 秒）复用到正常收尾或手动停止，也不要在持库全局锁期间哈希大文件。** 大段（GB 级）MP4 重封装常超过 30 秒，固定墙钟超时会直接中断转换并误报 `convert_failed`；在 `Store.SaveItem` 持锁重算大文件 SHA-256 还会阻塞所有并发录制的 checkpoint 写入与界面读写。改为仅对应用关闭钩子施加 30 秒截止时间，正常收尾改用无进展看门狗与单趟流式哈希，并将文件哈希挪出库锁、直播清单写入使用跳过重算哈希的 `SaveLiveItem`。证据：旧记录 69。出现 1 次。
- **直播 HLS 轮询循环不能重复拉取不变的 `EXT-X-MAP`、无视轮询耗时固定整秒休眠，或让单个过期 `.m4s` 404 立刻触发 6 秒整路重连。** 上游滑动窗口通常仅 3～6 秒，叠加耗时休眠、每片 `fsync` 与全量重连会把偶发抖动放大成连片丢段。改为扣除本轮耗时计算休眠、节流落盘、同 URI 初始化段每段只拉一次、对单个过期 `.m4s` 404 先跳过并采用渐进重连退避（500ms 起步）。证据：旧记录 69。出现 1 次。
- **往 `trace.log` 写直播诊断日志时不要输出带查询串的完整 URL 或命中脱敏键名的字段名。** `sanitizeLogLine` 命中 `https?://` 或 `sid`/`token`/`expires`/`sign`/`kid`/`sub` 等键名会把整行替换成 `[REDACTED_LOG_LINE]`，导致故障排查线索全部丢失；只记录安全键名与纯主机名（`host=`），并对错误信息剥离 URL。证据：旧记录 69。出现 1 次。
- **跨平台文件锁与并发队列断路器测试不要依赖隐式时序或裸阻塞通道。** Linux 下 `os.Open` 不会像 Windows 那样阻止同目录 `os.Rename`，平台相关的共享锁断言应标 `runtime.GOOS == "windows"` 并另配确定性故障注入覆盖非 Windows 回滚路径；`httptest.Server` 里用通道阻塞并发工作槽的测试必须同时 `select` `<-r.Context().Done()` 并在 `t.Cleanup`（于 `srv.Close` 之前）关闭所有门控通道，且验证“运行中任务触发 412/429 连带暂停排队任务”时要先等运行中请求进入门控再入队后续任务，否则快机器上首个任务先跑完释放工作槽会导致断言失败并卡死 `srv.Close` 10 分钟超时。证据：旧记录 77。出现 1 次。

- **直播 HLS 不要在首个媒体分片校验通过前就把 `EXT-X-MAP` 初始化头写入 `.part` 磁盘，也不要在已正常产出媒体后遇 1 小时签名过期（HTTP 403）时把健康主 CDN 节点记入失败冷却表。** 切新段时先落盘 `ftyp+moov` 会在首片 `404` 或残片失败时留下 0 样本初始化文件并触发永久 `convert_failed`；而把 1 小时 `403` 误当节点故障拉黑主节点会迫使重连落到 `gotcha` 调度节点，若未放行公网 HTTPS:443 调度厂商域名或未做候选回退就会以 `schema_changed` 直接停录 2～3 分钟。证据：旧记录 156（2026-11-27）。出现 1 次。
- **不要在 `NewBackend()` 启动关键路径同步执行全库文件 SHA-256 哈希，也不要对 `kind == "live"` 直播录像做下载替换存量哈希。** 含多个 GB 级已结束直播录像的媒体库触发一次性存量自愈时，`swap_recovery_v1` 与 `hash_mismatch_local_modified_v1` 先后在 `NewBackend()` 同步全量哈希各耗时约 15 分钟，阻塞托盘、界面与 `liveMgr.Start` 并造成正在录制的直播大段丢片。启动同步路径仅对实际存在 `.trace-prev-*`/`.trace-stage-*` 的非直播条目做快速恢复及纯元数据扫描（使用 `SaveItemMetadataOnly` 避免隐式大文件哈希），全库磁盘 SHA-256 核验合并为单趟并移入可取消的后台协程（跳过 `kind == "live"`、逐条持 `dl.LockItem`、中途取消不提前落盘完成标记）。证据：旧记录 313（2026-12-05，关联 旧记录 291/旧记录 292）。出现 1 次。
- **不要在直播 HLS 拉流循环内同步执行 `f.Sync()` / `SaveRecordingCheckpoint`，也不要让多路并发后台大段转封装无节制争抢同一磁盘或让单分片抖动阻塞播放列表轮询。** 并发多路直播同时断流后多个 GB 级 `finalizeLivePart` 同时读写同一较慢存储卷（或叠加并发下载入库争抢 `Store.mu`），会把同步 `hls_fsync` 与 `checkpoint` 拉长到 4～10 秒，瞬间超出上游 3～6 秒滑动窗口并触发连片丢段与级联 `seq_gap` 换段；同时单协程串行下载也会因单分片抖动错过后续分片，仅会话私有的失败节点冷却表还会让并发重连反复撞上刚超时的节点。改为每段有界异步落盘与合并 checkpoint、首片校验后启用有界顺序分片预取管道、跨会话串行化后台转封装并跳过续录冗余 `saveSession`、按站点共享失败主机冷却表并收紧有备选时的初次探测超时。证据：旧记录 333（2026-12-06）。出现 1 次。
- **不要在 `NewBackend()` 启动关键路径同步执行全库 `os.ReadDir` 或一次性存量元数据自愈，不要在更新重启退出路径（`QuitForUpdate`）同步转封装多路大段 `.part`，也不要让 `recoverOrphanParts` 因目录存在活跃续录会话而整目录跳过既有孤儿分段。** 慢盘（如外接 USB HDD）上同步扫描全库中断替换目录与执行存量元数据修复（如 `weibo_blocked_card_cover_v1`）会阻塞 `liveMgr.Start()` 数十秒；更新重启退出时并发同步 `Defragment` 多路 GB 级 `.part` 会空耗 30 秒超时并丢弃临时文件，合计造成约 2 分钟直播断录空窗；重启后若直播间在启动恢复轮到它前已续录新分段，整目录跳过会使旧 `.part` 长期滞留 `pendingParts`。改为 `NewBackend()` 立即启动 `liveMgr.Start`、仅让 `download.Manager` 派发等待后台快速中断替换恢复、全部存量元数据自愈移入可取消后台阶段，`QuitForUpdate` 走快速刷盘延后转封装交接，普通退出对中等分段串行化并对超大 `.part` 直接延后，启动恢复改为按会话自建分段集合精准跳过并在会话结束兜底触发遗留分段恢复。证据：旧记录 351（2026-12-08）。出现 1 次。
- **使用 `mp4ff` 的 `DecModeLazyMdat` 判定“结构完整但无视频样本的空分片”前，必须同时校验 `moov.Mvex != nil`、`parsed.Size() == uint64(fileSize)` 与每段 `Moof != nil && Mdat != nil`。** `DecModeLazyMdat` 遇截断的 `mdat`/`free` 盒会静默越过 EOF 且可能接受悬空 `moof`，未做文件大小与成对校验会把截断或受损 `.part` 误判为空分片并误删，而非保留现场记录 `convert_failed`。证据：旧记录 437 第 1 轮审查（2026-12-13）。出现 1 次。

## 桌面壳与界面

- **不要在持有 `Shell.mu`（或任何主线程非重入互斥锁）期间调用 `ui.NewApp`、`mygo.NewWindow`、`Show`/`SetWindowButtonsTheme` 等 Win32/MyGo 窗口 API，也不要在首次显示窗口前漏绑 `BindEventLoop`。** Windows 下 `ShowWindow` 会同步发送 `WM_GETOBJECT` 并经 `UiaReturnRawElementProvider` 进入 `combase.dll` COM STA 嵌套消息循环，在当前主线程同一协程上重入派发托盘点击或 `RunOnMain` 回调；若 `openOrRestoreMainWindow` 持锁建窗/显示，二次点击托盘图标或后台回调会立刻自死锁 `Shell.mu` 导致整个界面永久未响应，且在 `BindEventLoop` 前调用 `SetWindowButtonsTheme` 还会触发 `settleShow` 让首帧在 `dispatch == nil` 下同步解码磁盘图片。始终以 `Hidden: true` 建窗、无锁完成绑定与状态发布后再显示，并以 `openingWindow` 防止重入重复建窗。证据：旧记录 130（2026-11-26）。出现 1 次。
- **不要在循环中逐条广播批量 `EventLibraryChanged`/`EventCacheConflictsChanged` 事件，也不要在 `BindEventLoop` 中无合并地直派 `win.Update` 或在 UI 主线程同步执行重型 SQLite 全表扫描（`BackfillSummary`、`LibraryStatistics`、`CountCachedWorks`）。** MyGo `v0.10.0` 的 `mainLoop.drain()` 会同步循环排空全部队列回调后才返回 Win32 消息泵，后台历史补全一次突增数百条事件且每条都在主线程同步扫全表并反序列化 JSON 时，主线程会单核满载 100% 导致窗口完全卡死数分钟。批量更新须在源头合并为单条事件，`BindEventLoop` 须按语义合并并保持最多 1 个在途投递，重型本地统计/摘要/列表查询按可见页面懒刷新并在桌面分发模式下移入单飞异步协程执行。证据：旧记录 171（2026-11-28）。出现 1 次。
- **渲染详情页时先按值拷贝可变状态指针（如 `*a.CurrentLibraryDetail`），并在渲染可触发跳转或删除的子卡片后重新判空，不要跨子组件渲染二次解引用同一字段。** 立即模式 UI 在同一帧内同步触发按钮回调，子卡片里的跳转或删除操作（如“在解析页打开”或进入作者空间）可能清空或替换 `a.CurrentLibraryDetail`，若后续条带渲染仍直接解引用该字段会当帧空指针 panic 崩溃。在分支前先按值快照当前详情，子组件返回后重新校验非空且仍是同一条目再继续渲染。证据：旧记录 434（2026-12-13）。出现 1 次。
