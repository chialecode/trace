# 工程规则：环境、命令、门禁、Git 与生成物

技术栈与选型理由见[技术选型研究](../research/2026-11-05-stack.md)与[媒体与存储选型](../research/2026-11-05-media.md)，代码结构见[技术设计](../design/architecture.md#layout)。

<a id="environment"></a>
## 1. 环境与版本

本节只记**实际**安装和锁定的版本。按 DEC-032，全项目使用纯 Go + MyGo 原生界面（`github.com/egoist/mygo/ui`），不引入 Node.js、npm、Vite、React 或 TypeScript，也不依赖客户机 WebView2 运行时；后续开发持续与 MyGo 最新版本（当前 `v0.11.1`）同步改动。

| 组件 | 版本 | 锁定方式 | 状态（2026-12-16） |
| --- | --- | --- | --- |
| Go | `go1.27.5 windows/amd64` | `go.mod` 的 `go 1.27.5`（2026-12-16 从 1.27.4 升级，修 GO-2026-7038/7049/7051/7052） | `GOTOOLCHAIN=auto` 按 `go` 行自动下载 1.27.5 |
| MyGo 库 / CLI | `v0.11.1` | `go.mod` 的 `tool github.com/egoist/mygo/cmd/mygo` 与 `require github.com/egoist/mygo v0.11.1` | 已锁定并实测（`go tool mygo`、`mygo/ui` 原生窗口/测试器、`mygo.Updater`；2026-12-16 从 `v0.10.0` 升级） |
| Go 依赖 | `github.com/egoist/mygo v0.11.1`、`modernc.org/sqlite v1.64.0`、`github.com/Eyevinn/mp4ff v0.65.0`、`google.golang.org/protobuf v1.36.12`（`protowire`）、`github.com/yeqown/go-qrcode/v2 v2.3.0`（二维码矩阵）及传递 `github.com/yeqown/reedsolomon v1.0.0`（均 MIT）、`golang.org/x/image v0.49.0`（WebP 与图标绘制，BSD-3-Clause）、`golang.org/x/sys v0.51.0`（Windows API 与注册表）；完整版本以 `go.mod` 为准 | `go.mod` 与 `go.sum` 精确版本 | 已实际接入并通过门禁；根目录 [THIRD-PARTY-NOTICES.txt](../../THIRD-PARTY-NOTICES.txt) 与随包通知同步覆盖，二维码传递模块的许可补充见下 |
| NSIS（构建期工具） | `v3.13`（`makensis.exe`） | MyGo 缓存于 `%LOCALAPPDATA%\mygo\nsis-3.13`（zlib/libpng、bzip2、CPL 1.0 许可） | 本机已安装并生成开发版、正式版与 trace-test 安装包 |
| Android 构建链（移动端） | Android SDK（`platforms/android-36`、`android-37.0`，`build-tools/36.0.0`）、NDK `30.0.16248370`、adb `1.0.41`、JDK 17（实测 Eclipse Temurin `17.0.21.1+2`；MyGo `v0.11.1` 上游已补齐 `gradlew.bat` 并将 `jvmToolchain(17)` 改为 `jvmTarget = JVM_17`，待实机/模拟器重新验证） | Android Studio / SDK 按用户安装；构建时通过 `JAVA_HOME` 指定 JDK 17；`go tool mygo doctor` 检查 | **已安装并实测**（2026-11-26 旧记录 116 关闭、旧记录 117 原型在 `v0.10.0` 通过；`v0.11.1` 下尚未重跑 Android 实机/模拟器构建，详见[移动端设计 §9–10](../design/mobile.md#risks)） |
| Windows Media Foundation | Windows 10/11 系统自带（`mfplat.dll`、`mfreadwrite.dll`、`ole32.dll`） | — | 本机已有，经合成样本解码、拖动与静音测试验证 |

<a id="commands"></a>
## 2. 命令

从仓库根执行（全部为纯 Go 命令，无需 Node.js/npm）：

| 命令 | 作用 | 状态 |
| --- | --- | --- |
| `TRACE_DATA_DIR=tmp/dev-data mygo dev` | 开发模式：Go 改动自动重编译并重启原生窗口应用 | 已实测：冷编译 `2.9s`、增量重编译 `0.98s`（NFR-DEV-001，满足 10 秒以内目标） |
| `go run ./tools/check [-full \| -fast \| -skip-test \| -ci-scope]` | 质量门禁（见第 3 节），任一失败就以非零退出：本地默认按变更包及反向依赖跑完整包测试，`-full` 跑全量；`-fast` 用于日常开发与 `pre-push`（纯文档与 `docs/assets/*.{png,svg}` 改动只跑文档与空白检查，代码改动按变更包与反向依赖跑 `-short` 并按需跑 `trace-server` 构建与完整 NSIS 测试）；`-skip-test` 给 CI 单趟 `-race` 复用全部非测试门禁；`-ci-scope` 给 `.github/workflows/ci.yml` 判定 `docs_only` 并写入 `GITHUB_OUTPUT` | 已实现并实测通过（历史阶段基线快照见 历史版本 报告） |
| `go run ./tools/deps [-audit \| -check-notices]` | [依赖盘点](workflow.md#dependency-inventory)：列出直接依赖模块与 `go` 行的最新稳定版本（无发布冷却期限制），只出报告；`-audit` 用固定版本的 `govulncheck` 查代码实际调用到的已知漏洞，未登记在 `tools/deps/exceptions.json` 或例外过了复查日期则退出码 1，跑不起来退出码 2（`not-run`）；`-check-notices` 基于 `go list -m -json all` 核对宽松许可白名单与根目录 `THIRD-PARTY-NOTICES.txt` 覆盖/版本漂移。[每周维护](workflow.md#dependency-inventory)与发布前各跑一次 | 已实现（无发布冷却期，见 [DEC-107](../decisions.md#dec-107)）；2026-11-14 首次运行曾报 2 项更新（`golang.org/x/sys`、`go` 1.27.4），`-audit` 有 1 条被调用的标准库漏洞（升到 Go 1.27.4 可修），7 条在没调用到的依赖模块里 |
| `go run ./tools/package [-install \| -install-only]` | 构建开发版：按[版本号](#versions)算出 `<下一个正式版>-dev.<UTC 时间>`，临时把 `mygo.json` 换成开发版配置（`trace-dev` 身份、开发版图标、发布者、中文目录，不带更新，并在 `resources` 中随安装包附带 `LICENSE` 与 `THIRD-PARTY-NOTICES.txt`），经 `MYGO_LDFLAGS` 注入版本、通道、提交与构建时间，运行 `mygo build -platform windows/amd64`；先在 `dist/.staging-<时间>/` 生成安装包 `trace-dev-setup-<版本>-amd64.exe`、解包的 `trace.exe`、`LICENSE`、`THIRD-PARTY-NOTICES.txt`、`VERSION.txt`、`SHA256SUMS.txt` 并校验，再替换 `dist/trace-dev/` 中登记的文件。只打包，不动本机开发版；`-install` 打包后再[安装到本机](#dev-install)，`-install-only` 只安装 `dist/trace-dev/` 里现有的包。许可文件逐字收录 Go 模块和标准库的 LICENSE/NOTICE；精确版本的官方补充见下，其他缺许可模块会停止打包 | 已实现并实测通过（历史阶段产物与安装快照见 历史版本 报告） |
| `go run ./tools/package -server` | 构建远程版：版本号同开发版，`CGO_ENABLED=0 GOOS=linux`、`-trimpath -ldflags "-s -w …"` 交叉编译 `./cmd/trace-server` 的 `amd64` 与 `arm64`，每个架构打一个 `trace-server-<版本>-linux-<架构>.tar.gz`（顶层一个同名文件夹，含 `trace-server`、`cmd/trace-server/deploy/` 里的 `trace-server.service` 与 `README.md`、`LICENSE`、`THIRD-PARTY-NOTICES.txt`、`VERSION.txt`），以 `SHA256SUMS` 登记，先在 `dist/.staging-server-<时间>/` 生成再替换 `dist/trace-server/` 里登记的文件。不能与 `-install` 同用 | 已实现并实测通过（历史体积与 WSL 解包核对快照见 历史版本 报告） |
| `go run ./tools/release [-allow-dirty] [-offline] [-plan] [-publish]` | [发布正式版](#release)：检查、构建、签名、trace-test 升级演练，产物放进 `dist/trace/` | 已实现；`-allow-dirty -offline` 演练实测通过，没有发布过 |
| `go run ./tools/icons` | 重画 `assets/icon.png`（正式版：深灰底 `#3c4043` 白字 “T”，DEC-046 去掉了点）与 `assets/icon-dev.png`（开发版：同一图标加琥珀色 “DEV” 角标）；两个通道底色、字母高度（250–780）与笔画（110）相同，只差角标（2026-11-14 用户要求），1024×1024；图形在 `internal/brandicon`，托盘图标用同一套图形画 32×32（[界面规范](../ui.md)） | 已实现；图标已入库，只在改图标时运行 |
| `go run ./tools/smoke -pkg dist/trace-dev -out artifacts/smoke` | 包冒烟：在临时的 `LOCALAPPDATA`、`APPDATA`、`USERPROFILE`、“文档”与 `TEMP`/`TMP` 目录下，以[安静模式](#quiet-tests)启动 `trace.exe`，检查进程存活、程序报告的版本、提交与构建时间与 `VERSION.txt` 一致、无 `msedgewebview2.exe` 子进程、`library.db`、`updates.db` 与 `mygo/` 建在数据目录里、临时 `APPDATA` 与用户主目录下没有新文件夹、单实例与数据目录锁生效、托盘关闭与重建正常、日志无凭证；`HTTP(S)_PROXY` 指向本机关闭的端口，保证不访问真实站点 | 已实现并实测通过，`quietMode=hidden`、`webview2=0`（历史内存与用时基线见 历史版本 报告） |
| `go run ./tools/smoke -server [-server-bin <程序>]` | 远程冒烟（[远程 §7](../design/remote.md#status)）：不给 `-server-bin` 时用本机 `go build ./cmd/trace-server`。在临时目录 `init` → `run` → 用连接码读状态 → 同步合成订阅快照 → 冒烟程序自己充当 rclone（`internal/upload/fakerclone`）上传一个合成条目并确认本机文件已删 → 停止；Linux 发 `SIGTERM` 并确认正常退出、数据目录锁已释放，Windows 改为结束进程后再启动一次；检查数据目录文件权限（Linux）与令牌没有出现在任何文件和输出里。`HTTP(S)_PROXY` 指向本机关闭的端口。回执 `artifacts/smoke-server/smoke.json` | 已实现并实测通过（Windows 本机构建；WSL Ubuntu 用 `-server` 包里的 Linux 程序）；CI 在 `tools/check` 之后运行 |
| `go run ./tools/uishots [-out artifacts/uishots \| -readme-out docs/assets]` | 界面截图与断言：用 `mygo/ui` 的 `ui.NewTester` 在 1280、1000、720 三档宽度下渲染全部必测页面与状态，直接将 `tt.Image()` 编码为 PNG 截图并写出结构化布局/无障碍断言回执 `assertions.json`；传入 `-readme-out docs/assets` 时按最佳压缩导出 4 张桌面端 README 精选合成截图（`trace-mobile.png` 由 `cmd/trace-mobile` 合成测试单独导出） | 已实现并实测通过：当前 150 个场景、450 张 PNG（120 核心 + 16 我的 + 10 远程 + 4 移动端设置），覆盖解析页侧栏与居中大输入框（含微博直播、X 直播与 Spaces 链接提示）、主页纯图标离线刷新按钮与五项站点筛选（全部 / B 站 / 抖音 / 微博 / X，720 宽无溢出断言）、主页缓存微博转发（`home-weibo-retweet`）与 X 筛选（`home-x`）、媒体库离线本机详情（`/library/item`）与多选批量操作、任务页四组侧栏（下载任务虚拟化列表、缓存队列详情、内容冲突归档优先、行内确认与并列对比弹窗 `tasks-conflicts-diff`、直播录制行内“⚠ N 处异常”与实时预览、录制异常、含微博与 X 及直播不支持说明的检查计划、导入导出）、“我的”（折叠、哔哩哔哩四项、抖音四项含观看历史、微博关注与收藏、X 关注/书签/喜欢、未登录、风控错误、窄窗选择）、订阅详情（头部缓存能力标签与自定义外部链接、“内容”跨站已缓存信息流、“账号”合并直播状态与微博/X 账号无录制按钮断言）、全部账号（含五项筛选、行尾“⋯”与“更改关联订阅”对话框 `move-account-picker`）、关注导入（哔哩哔哩/抖音/微博/X 站点切换）、设置“缓存标签”（含按标签“管理订阅…”与跨订阅“批量设置缓存标签” `settings-tags-multi-batch`）、“设置 › 账号”四组（含各站“上次验证有效”时间、失效态与图标栏底部账号失效红标 `settings-account-expired`、内联重新粘贴与实时预检 `settings-account-paste` 及微博与 X 不续期与风险说明）、“设置 › 远程”（含微博与 X 行、X 推送机房 IP 风险确认框 `settings-remote-push-x-confirm`、未连接/已连接/无法连接）、“设置 › 移动端”（关闭/活跃监听/扫码配对/配对确认）、“设置 › 更新”及“关于”、绿色强调色预览（Q-011）、播放层倍速/分 P 选集/录像分段/临时预览/选项与音量面板、抖音用户页与作品/图文、登录页四站点分段（含四步纯文字复制指引、抖音实时非阻塞预检 `login-douyin-precheck` 与 X 风险提示位于提交按钮上方断言 `login-x`）、微博用户页与单条微博详情，以及 X 用户页（置顶、可见上限、受保护、假空壳错误）与单条 X 帖子详情（长帖混排含 GIF、线程、转帖原帖已删、引用帖、视频、投票/文章/外链卡片、直播/Spaces 卡片、离线详情、X Articles 与公开列表）、六处“微博”与“X”小字及订阅网格无站点小字断言 |
| `go run ./tools/actcheck -act <编号>` | 真实站点有界检查脚手架：读取 `.local/site-check/` 的检查对象与 `internal/sitecheck` 持久化账本（发出前超额与越权类别即拒），在授权写明的额度内（[真实站点请求](workflow.md#site-requests)）串行执行，遇挑战、限流或未登录立即停止，经脱敏扫描原子输出回执 `artifacts/site-check/<act>.json` | 核心脚手架与合成回归测试（分发骨架、类别白名单、账本门禁、异常恢复步骤执行器、206 Range 守卫与回执脱敏）保留于 `tools/actcheck` 与 `internal/sitecheck`；已完成的一次性历史探针（`act006..act030`）已退役（归档于 Git 历史，结论见 `docs/research/*.md`），未来新站点实测在 `registeredActs` 按需登记 |

`reedsolomon v1.0.0` 模块归档缺少 LICENSE；官方下一提交只增加 MIT LICENSE、源码未变。其固定来源、SHA-256 与精确版本补充（以及移动端 `MobileThirdPartyNotices` 使用的 AndroidX CameraX / `libyuv` / ZXing 许可与通知原文）保存在 [tools/internal/build/licenses/README.md](../../tools/internal/build/licenses/README.md)，由打包工具嵌入通知，升级到自带许可的模块后移除；打包不依赖在线查许可。移动端 APK 发布打包（计划中的 `tools/package -mobile`）直接调用 `tools/internal/build.MobileThirdPartyNotices` 生成移动端 `THIRD-PARTY-NOTICES.txt` 并随 `LICENSE` 一并打包，且 `tools/internal/build/mobile_notices_test.go` 在 `go run ./tools/check -full` 中持续校验 `build.gradle.kts` 依赖不发生未登记漂移。

`tools/package` 与 `tools/release` 共用 `tools/internal/build`（版本号、通道配置、`-ldflags`、`VERSION.txt`、许可通知、登记替换）。登记替换先暂存全部待替换文件，再备份旧登记文件后替换。文件占用或改名失败时恢复旧文件与校验清单；恢复受阻则保留位于包旁的备份并报告位置，不能让构建临时目录清理删掉唯一旧副本。输入、旧清单与文件名先校验，未登记同名文件拒绝覆盖；正常成功或完整回滚后清理临时目录与备份。失败边界由 `tools/internal/build` 的隔离回归覆盖。`VERSION.txt` 与程序里注入的版本必须来自同一次构建，所以不再有只刷新 `VERSION.txt` 的命令。

<a id="versions"></a>
### 2.1 版本号

- **正式版**：`0.1.x`。下一个号是最高的 `v0.1.*` 标签加一，还没有标签时是 `0.1.1`（第一次发布前的开发包都标着 `0.1.0`）。`tools/release` 用 `git ls-remote --tags` 与 `gh release list` 核对，标签与已发布的 Release 不一致时停下说明；`-offline` 只看本机标签。`mygo.json` 的 `version` 只表示版本线 `0.1.0`，不为每次发布改动；升到 `0.2` 或 `1.0` 由用户决定。
- **开发版**：`<下一个正式版号>-dev.<UTC 年月日时分>`，例如 `0.1.1-dev.202611091530`；只看本机已有的标签（`git fetch --tags` 后才知道新发布），不访问 GitHub。开发版与正式版互不比较、互不更新。
- **写进程序**：版本、通道、提交短哈希（工作区有改动时加 `-dirty`）与 UTC 构建时间由 `tools/internal/build` 算出，经 `MYGO_LDFLAGS` 注入 `internal/appdirs`，并写进构建时的 `mygo.json` 副本（MyGo 用它写文件属性、安装包名与卸载项的 `DisplayVersion`）。`go run`、测试等没有注入时为 `0.0.0-dev`。“设置 › 更新”（及“关于”）、诊断信息、日志开头与 `VERSION.txt` 写同样的字段。

<a id="dev-install"></a>
### 2.2 开发版自动安装到本机

**什么时候装**：① **请用户审核 PR 前**：凡是需要用户审核或实测的 PR（尤其是 `risk:high` 或界面/行为改动），在请用户审核之前直接从干净的 PR 分支执行 `go run ./tools/package -install`，让用户先在最新本机 `TRACE Dev` 上验证后再审核，并把 `artifacts/package/install-dev.json` 回执摘要写入 PR 正文或 `Agent：` 评论（[DEC-087](../decisions.md#dec-087)）；② **合并进 `main` 后**（拉取 `main` 后）以及请用户实机检查前，同样执行 `go run ./tools/package -install`，让本机开发版与 `main` 保持同步，不让用户自己打包或安装。只为自动验证的 `go run ./tools/package` 不装。安装只在这个命令里，不在 `go test` 与 `tools/check` 里：

1. `TRACE_DEV_AUTO_INSTALL=0` 或 `CI=true` 时跳过并说明。
2. 读 `HKCU\Software\Microsoft\Windows\CurrentVersion\Uninstall\app.desktop.trace-dev` 的 `InstallLocation` 与 `DisplayVersion`；没有卸载项就是首次安装，同样静默完成（装到默认的 `%LOCALAPPDATA%\Programs\trace-dev`），结果记 `firstInstall=true`（[DEC-076](../decisions.md#dec-076)）。只碰开发版，不读写正式版与 trace-test 的安装。
3. **窗口开着时推迟**：开发版在运行且有用户看得见的窗口（最小化与在别的虚拟桌面上都算，隐藏到托盘不算）时，说明用户正在用，每 2 秒检查一次，等窗口关闭、隐藏到托盘或程序退出；最多等 10 分钟，仍开着就跳过这次安装（跳过不算失败），结果记 `reason=window_open` 并提示关窗或隐藏到托盘后运行 `go run ./tools/package -install-only`。所以 `-install` 最多要等十来分钟：Agent 给这条命令至少 11 分钟或放到后台运行，不要因命令超时把它中途结束（结果文件只在结束时写）。看不到用户桌面的环境（受限的作业或会话）里窗口检测会出错，安装就以 `process_check_failed` 失败而不会当作没有窗口。
4. 开发版在托盘运行时，用它的程序带 `--quit-for-update` 启动一次：作为第二个实例把参数转给运行中的 TRACE Dev，它不弹确认，按托盘“退出”的方式暂停缓存任务、收尾录制、保存界面状态，记下“为更新而退出”与窗口是否打开，然后退出。工具最多等 30 秒，没退出就放弃这次安装、不强杀，说明原因。
5. 用新包静默安装（`/S`），从卸载项核对已装版本等于新版本。安装包也认 `/RELAUNCH`：静默安装完成后启动 TRACE（与作者其他桌面应用一致）；`tools/package` 不用它，而是自己在作业对象外启动（下一步）。
6. 安装成功后**总是**以 `--background` 在托盘打开 TRACE Dev（[DEC-052](../decisions.md#dec-052)，用户常驻运行开发版），不论原来是否在运行、窗口是否打开；TRACE 遇到“为本机安装而退出”的记录且带 `--background` 时留在托盘（正式版应用内更新仍按记录恢复窗口）。工具本身在作业对象里时（Agent 命令沙箱可能禁止子进程脱离作业、命令结束即结束作业里的全部进程），先请桌面外壳启动 TRACE Dev（`build.LaunchInstalledOutsideJob`：explorer.exe 的 `Shell.Application.ShellExecute`，再等它出现并取进程号）：它成为 explorer 的子进程，不在命令的任何作业里，环境变量取 explorer 的（2026-11-22 用户要求）。外壳启动不了，或工具不在作业里时，请求新进程脱离当前命令的作业对象（`CREATE_BREAKAWAY_FROM_JOB`）；作业不允许脱离时照常启动，并在结果里记 `inJob=true`、提示从开始菜单打开一次。发布演练要给程序指定环境变量，仍只用脱离作业的方式启动。
7. 结果写 `artifacts/package/install-dev.json`，字段统一为 camelCase：`identity`、`installed`、`skipped`、`reason`（跳过或失败的原因代码，如 `disabled`、`ci`、`window_open`、`quit_timeout`、`installer_failed`、`version_mismatch`、`package_invalid`）、`error`、`guidance`、`firstInstall`、`oldVersion`、`newVersion`、`installLocation`、`wasRunning`、`windowOpen`、`deferred`、`deferMs`、`quitMs`、`relaunched`、`background`、`inJob`、`gitHeadSha`、`sourceFingerprint`、`dirty`、`elapsedMs`、`at`；其中可选文本字段（`reason`、`error`、`guidance`、`oldVersion`、`newVersion`、`installLocation`、`gitHeadSha`、`sourceFingerprint`）无值时写为 JSON `null`（始终保留键名，不省略、不写空串）。安装失败让命令以非零退出，但不回滚已登记的包；跳过不算失败。

判断逻辑由 `tools/package` 的测试用注入的卸载项、进程、窗口与安装器覆盖（没装时自动首次安装、窗口开着时推迟、窗口 10 分钟不关时跳过、等待中程序退出、未运行时装后在托盘打开、托盘运行时退出后在托盘重开、仍在作业对象里、30 秒不退出、安装失败、版本不符、回执字段、正式版不受影响）。

<a id="release"></a>
### 2.3 发布正式版

`go run ./tools/release`：

1. 要求工作区干净、`HEAD` 就是 `origin/main` 的最新提交（`-allow-dirty` 跳过这两条，只做演练，不能与 `-publish` 同用；`-offline` 不向 GitHub 核对版本，也不能与 `-publish` 同用）。
2. 按[版本号](#versions)算出 `0.1.x`；读更新签名私钥（见下）；读 `CHANGELOG.md` 里这一版的一节，没有时用上次发布以来 `main` 上合并的提交标题生成草稿写进去：本机运行时停下请人检查并提交，CI 上直接使用。这一节写进 `artifacts/release/notes.md`，也是 Release 的说明和 TRACE 里“更新内容”的文字。
3. 运行 `go run ./tools/check -full`。
4. 用正式版配置（`trace` 身份、正式版图标、`updates` 指向 GitHub Releases，并在 `resources` 中附带 `LICENSE` 与 `THIRD-PARTY-NOTICES.txt`）与私钥构建并签名，在更新清单里加上 TRACE 的版本证明 `traceAttestation`（见[架构 §8](../design/architecture.md#updates)）；产物：安装包 `trace-setup-<版本>-amd64.exe`、更新包 `trace-<版本>-windows-amd64.tar.gz`、清单 `update-windows-amd64.json`、差分包（有上一版时，`-offline` 不做）、`install.ps1`、`LICENSE`、`VERSION.txt`、`THIRD-PARTY-NOTICES.txt`、`SHA256SUMS`。
5. 在 trace-test 身份下演练（`TRACE_RUN_INSTALLER_TEST=1` 的测试跑同一段）：发现 trace-test 已装时先退出并卸载、旧数据移到 `%LOCALAPPDATA%\trace-test.previous`；用同一份源码构建 `<版本>-rehearsal.1` 与 `.2`（只在这次演练里生成的临时密钥签名，不带差分包），静默安装 `.1`，以 `--background` 与安静模式启动并让它从本机回环地址上的假发布源（`TRACE_TEST_UPDATE_URL`，只有 trace-test 身份读它）检查、下载、校验并替换；`--quit-for-update` 让它退出后重开，核对运行的版本、卸载项版本与数据；再让它遇到一个改过内容的 `.3` 更新包并核对被拒绝、程序文件不变；最后卸载，核对卸载项与安装目录删除、数据目录保留。全程只读正式版与开发版的卸载项、前后比较不变。结果写 `artifacts/release/rehearsal.json`；演练失败就停下，`dist/trace/` 不变。
6. 校验通过后替换 `dist/trace/` 里登记在 `SHA256SUMS` 中的文件；结果写 `artifacts/release/release.json`。
7. 只有在本机手动带 `-publish` 且用户在当前对话里对这一次发布明确授权（以环境变量 `TRACE_RELEASE_PUBLISH=1` 表示）时，才用 `gh` 创建草稿 Release `v<版本>` 并上传（清单最后上传），核对文件齐全后改为正式的最新 Release。默认只生成文件与演练（GitHub Actions 不执行自动发布，见 [DEC-098](../decisions.md#dec-098)）。

`-plan` 给每周构建检查 workflow 用：输出信息性的 `release=true|false` 与下一个正式版号 `version=`（`release.yml` 仅使用 `version` 命名检查产物，不按 `release=false` 跳过构建检查；空闲周跳过重型构建由工作流内的 `HEAD` 变更门控单独判定，见 [§4.2](#release-workflow)）。

<a id="update-key"></a>
**更新签名密钥**：Ed25519，公钥在 `mygo.json` 的 `updates.publicKey` 与仓库正本 `release-keys/update-signing.pub`，并与 `internal/update.ReleasePublicKey` 保持逐字节一致（由 `internal/update` 单测与 `tools/release` 机械校验）。私钥不入库、不打印：本机放在 `%APPDATA%\trace-release\update-signing.key`（公钥 `update-signing.pub` 在同一目录；用 `mygo keygen` 生成后改名移到这里，私钥备份见 旧记录 20），`tools/release` 读入后先从自己的环境里删掉这个变量（`tools/check` 及其测试、`git`、`gh`、演练里的 TRACE 都不继承），只交给 MyGo 构建子进程的 `MYGO_UPDATER_PRIVATE_KEY` 并在进程内签版本证明；CI 上来自 `release` 环境的 secret `MYGO_UPDATER_PRIVATE_KEY`。缺私钥或私钥与公钥不配对时失败，从不生成新密钥、不打不签名的正式版。目前只用这一把密钥。**换密钥**（私钥泄露或计划轮换时）：① 用 `mygo keygen -o <新目录>` 生成新密钥对（它写出的是 `mygo-update.key` / `mygo-update.pub`，切换时改名为 `update-signing.key` / `update-signing.pub`），保存与备份新私钥；② 发布一个过渡版本：用**旧**私钥签名（已安装的 TRACE 只认旧公钥），程序里内置**新**公钥（MyGo 的校验公钥与 TRACE 的 `internal/update.publicKey` 都换成新的）——MyGo 的构建要求签名私钥与 `updates.publicKey` 配对，所以这一步要先改 `tools/release` 并用 trace-test 演练，单独写计划；③ 过渡版本发布后，把 `mygo.json` 的 `updates.publicKey`、本机密钥文件与 CI secret 换成新密钥，之后的版本用新私钥签名；④ 没更新到过渡版本的旧版本无法再联网更新，在发布说明里请这些用户手动下载安装。私钥丢失时无法做第 ② 步，只能走第 ④ 步。

<a id="quality-gates"></a>
## 3. 质量门禁

`go run ./tools/check` 先并行运行静态门禁，再运行测试，任一失败就以非零退出。本地默认按变更包、反向依赖与测试依赖选择测试包，覆盖范围内运行完整测试。纯文档只查文档和空白，服务端无关的改动省去 Linux 服务端构建，代码改动仍执行 Linux 静态检查。已执行全量 `go vet` 后省去测试阶段重复的 vet。可用 `-base` 指定比较基线，或用本仓 Git 配置 `trace.checkBase` 指定基线分支（取共同祖先）。空差异、无法确定范围、门禁本身或模块依赖变更、CI 默认及 `-full` 运行全量；日常本地循环与 `pre-push` 可用 `go run ./tools/check -fast`（纯文档改动只跑 `tools/checkdocs` 与 `git diff --check HEAD`；代码改动始终运行 `gofmt`、`go vet ./...`、全量依赖方向、`tools/checkdocs` 与空白检查，并仅对变更包及其反向依赖运行 `go test -short`——`-short` 将 50 条缓存队列节奏测试缩为 10 条等价验证并跳过真实 `makensis` 编译，但若改动涉及 `tools/internal/build/` 或 `assets/installer/` 则自动补跑完整 NSIS 测试；仅当变更波及 `cmd/trace-server` 或跨平台文件时交叉编译 `trace-server`）。CI 单趟 `-race` 场景使用 `go run ./tools/check -skip-test` 执行全部非测试门禁。

| 检查 | 内容 |
| --- | --- |
| Go 格式与静态检查 | `gofmt -l main.go cmd internal tools` 输出为空；`go vet ./...` |
| Go 测试 | `go test ./...`：协议夹具与固定向量（含抖音 SM3/`a_bogus`/`x-secsdk-web-signature`/`bd-ticket-guard` ECDSA P-256、微博 Base62 与 PC 两步登录、X 雪花 ID、webpack/Vite 与懒加载分包前端元数据、`x-client-transaction-id` 黄金向量、X 两步登录与 `ct0` 同步）、选流、分段下载与重试、合并与单文件 MP4 `moov` 前置校验（含微博 QuickTime `.mov` 实况片段无损改封装与新浪失效占位图回退、X GIF 与 HLS-only 缺失记录）、数据结构版本迁移（含 `subscriptions.json` v4→v5、`ui-state.json` v3→v4 与 `cache-queue.json` v2→v3）与 `.premigrate-*` 备份、无锁增量索引重建与轻量任务摘要查询、安全删除、信息流分页、媒体路径白名单、四站点凭证与哨兵隔离、混合站点订阅与检查更新、按站点退避/主动刹车与每小时额度、多站点关注导入、登录续期、弹幕与字幕、直播 HLS fMP4（含续录 `lastSequenceAt` 跳号防误判、FLV/HLS 序号隔离与瞬时损坏重连）与 HTTP-FLV（AVC/HEVC `CodecID=12`/Enhanced FLV `hvc1`）录制转换及微博/X 零请求排除、安装与数据位置、托盘与单实例、原生界面 `ui.NewTester` 测试、真实检查器账本门禁与文档检查反例 |
| 依赖方向与内部 DAG | `go list -deps` 与 `go list -json ./internal/...`：严格单向 `internal/` 分层 DAG（禁止底层 `storage`/`credential`/`site`/`library`/`service` 等反向依赖 `player`/`ui`/`shell`，禁止 `ui` 依赖 `shell`）；`internal/...` 与 `tools/...` 中只有 `internal/shell`、`internal/ui`、`internal/player`、`internal/locales`（MyGo 自带字符串与安装界面的中文目录）、`tools/uishots` 以及 `cmd/trace-mobile`（含子包）依赖 `github.com/egoist/mygo/...`（INV-05）；`internal/site` 与 `internal/companionapi` 只用 Go 标准库（零 `internal/...` 与第三方依赖）；`internal/site/bilibili`、`internal/site/douyin`（含子包）、`internal/site/weibo`（含子包）与 `internal/site/x`（含子包）不依赖 `storage`、`library`、`download`、`subscription`、`live`、`service`、`ui`，且四个站点包之间互不引用；`internal/site/douyin/sign` 与 `internal/site/douyin/guard` 不依赖 `internal/credential` 与 `net/http`；`download`、`live`、`subscription`、`library`、`storage`、`settings`、`uistate`（含测试代码）均不依赖 `internal/site/bilibili`、`internal/site/douyin`、`internal/site/weibo` 或 `internal/site/x`；直接引用 `internal/site/bilibili` 的内部包名单锁定（仅剩 `service`、`ui`），不再新增引用者；`internal/ui` 不直接引用 `internal/site/douyin`（及 `sign`/`guard`）、`internal/site/weibo` 或 `internal/site/x`（只用服务层 DTO）；`cmd/trace-server` 不依赖 MyGo、`internal/ui`、`internal/player`、`internal/shell`、`internal/locales`、`internal/companion`；`cmd/trace-mobile`（含子包）不依赖 `internal/site/...`、`internal/credential`、`internal/download`、`internal/live`、`internal/subscription`、`internal/library`、`internal/service`、`internal/companion`（检查范围含 `./cmd/...`） |
| 第三方许可与通知 | `tools/internal/build.AuditThirdPartyNotices`：基于 `go list -m -json all` 与 `go list -deps` 核对全部必需/编译模块均在宽松许可白名单内（零 GPL/AGPL/LGPL/SSPL）且与根 `THIRD-PARTY-NOTICES.txt` 版本一致（无缺失、无过期） |
| 远程版构建 | `CGO_ENABLED=0 GOOS=linux` 下 `GOARCH=amd64` 与 `arm64` 各构建一次 `./cmd/trace-server`，再 `GOOS=linux go vet ./...` |
| 文档与公开内容 | `go run ./tools/checkdocs`：工作区与 Git Index（`git ls-files --stage -z` + 单次批处理 `git cat-file --batch`）双快照校验相对链接与锚点存在；没有本机绝对路径、哔哩哔哩/抖音/微博/X Cookie、Bearer 令牌或签名参数文本（含 `sessionid=`、`sessionid_ss=`、`sid_guard=`、`msToken=`、带 `a_bogus=` 或 `x-signature` 的地址，微博 `SUB=`、`SUBP=`、`XSRF-TOKEN=`、`WBPSESS=`、`ssig=`、`Expires=`、`KID=`，以及 X `auth_token=`、`ct0=`、`kdt=`、`x-csrf-token`、`Authorization: Bearer` 令牌与带签名参数的 `twimg.com`/`pscp.tv`/`periscope.tv` 或私有 `ton.x.com` 地址，且不误报协议文档里的合成占位），没有本机参考索引里登记的项目名，也没有动态发现的父目录同级 `.git` 仓库名提及（运行时读取，名单不进仓库，覆盖 Markdown 与受跟踪文本文件） |
| 空白 | `git diff --check HEAD`（只看已跟踪的文件：新文件先 `git add` 再跑门禁） |

只运行能证明风险边界的检查；不得删除、跳过或削弱有效断言来通过门禁。

<a id="quiet-tests"></a>
### 3.0 安静测试

测试、门禁、截图、冒烟和原型都不能打扰用户的前台工作：

- **不出声**：测试与工具不打开系统音频输出；播放相关的测试注入静音输出，解码测试只读取采样做断言。
- **不弹窗、不抢焦点**：界面测试在内存里运行（`ui.NewTester`）。必须建真实窗口时用安静模式（`TRACE_QUIET`）：窗口隐藏，或只显示不激活；不调用置前、聚焦。安静模式只在 `dev`/`source` 通道生效。
- **不启动外部程序**：浏览器、资源管理器、系统播放器、文件选择框、系统通知都经可替换的接口，测试里只记录调用。
- **不触发系统授权框**：测试服务器只监听 `127.0.0.1`；子进程不闪控制台窗口。
- **不碰用户已装或正在运行的 TRACE**：冒烟把 `LOCALAPPDATA`、`APPDATA`、`USERPROFILE`、“文档”和 `TEMP`/`TMP` 都指向临时目录（单实例锁按应用名放在 `TEMP` 里）。不在测试里安装、卸载或关闭 `trace` / `trace-dev`；安装与更新的演练只用单独的身份 `trace-test`（`TRACE_RUN_INSTALLER_TEST=1` 的测试与 `tools/release`），以 `--background` 与安静模式运行、缓存目录放在临时目录。`tools/package` 关闭并更新本机 TRACE Dev 是用户要求的打包步骤，不属于测试（见 [2.2](#dev-install)）。
- **少占资源**：打包、大文件和解码类测试用低优先级运行；大样本用稀疏文件，并且默认不跑。

<a id="bounded-validation"></a>
### 3.1 有界验证

日常开发和每轮审查都按约 10 分钟预算验证：优先覆盖改动的主流程、关键失败路径、类型与格式和文档检查；复用输入未变的已有证据。记录实际命令、用时、通过范围和未执行项。预计超出预算的长测，先单独请用户授权。短测、超时、中止都不能冒充完整通过。

### 3.2 结果与证据

PR 的“验证”一节记命令、退出码、样本、实际观察、被测版本和局限。`not-run`、`blocked` 不算通过；局部通过只覆盖那个子集。只改文档时，只重跑文档检查和 `git diff --check`；源码变了，旧包和旧结果只证明原来的输入。

<a id="git"></a>
## 4. Git

默认分支 `main`，远端 trace，`main` 只经 PR 集成、squash 合并。

- 一个 issue 一个小 PR，分支 `<type>/<issue号>-<简短描述>`（如 `fix/42-tray-restore`），Conventional Commits，每个提交 `git commit -s`（DCO，用当前提交者的 Git 身份）；PR 合并时 squash 成一个提交，分支里提交几次都可以（[每次改动的流程](workflow.md#change-loop)）。
- 阶段编号（`M1`～，M 表示 Milestone，DEC-034）只用于路线与验收：人读标签大写，机器标识中的阶段部分小写，命令行阶段参数接受大小写并规范化为小写（DEC-035）；阶段编号独立于 GitHub PR 与 issue 编号（DEC-036）。
- 提交前按明确路径暂存，审阅差异，运行相关门禁和 `git diff --check`。消息格式 `type(scope): 具体结果`，正文写最终行为、验证和限制，不写未经验收的“完成”。
- push 与建 PR 长期授权；低风险 PR 由 Agent 在 CI 与独立审查通过后用 `gh pr merge <号> --squash --match-head-commit <头提交>` 合并，[高风险](workflow.md#high-risk) PR 由用户合并；发布正式版、改远端设置与规则集、改写已推送历史需要用户对具体动作授权（改写时用指定旧 SHA 的 `--force-with-lease`）。
- push 只推指定分支，不用 `--all`/`--mirror`，不推备份分支和 `dist/` 包；请求频率见 [4.3](#github-requests)。
- 本仓设置 `core.autocrlf=false`、`pull.ff=only`、`fetch.prune=true`，并执行一次 `git config --local core.hooksPath .githooks` 启用 [`pre-push`](../../.githooks/pre-push)：先清理 Git hook 注入的 `GIT_*` 环境变量，再在每次 `git push` 前自动跑 `go run ./tools/check -fast`（完整回归与发布前仍运行 `go run ./tools/check -full`）。确需跳过时用 `git push --no-verify`，并在 PR 里写明原因；hook 不代替远端规则集。

<a id="remote"></a>
<a id="remote-ci"></a>
### 4.1 远端保护与 CI

GitHub 上 main 的规则集：只能经 PR 写入，禁止强推和删除，保持线性历史，只允许 squash 合并，所有讨论必须解决，必需检查为 `repository-quality`；Actions 只允许 `actions/checkout`、`actions/cache`、`actions/upload-artifact`、`actions/download-artifact` 且远端强制固定完整 SHA，token 只读，来自 fork 的 PR 运行 workflow 前须维护者批准（所有外部贡献者）。仓库开启 Issues（只允许协作者创建）与 Discussions，关闭 Wiki 与 Projects；PR 仅协作者可创建；允许自动合并与更新分支，合并后删除分支；网页提交要求 DCO 签名；安全问题走私密漏洞报告。远端设置的镜像是 [`.github/repository-settings.json`](../../.github/repository-settings.json)、[`.github/rulesets/main.json`](../../.github/rulesets/main.json) 与 [`.github/actions-policy.json`](../../.github/actions-policy.json)，以 GitHub 实际回读为准，改远端设置时同步更新镜像（启用 `actions/cache@*` 需在远端 Actions 允许列表同步放行）。

CI 文件 `.github/workflows/ci.yml` 的 job 名必须是 `repository-quality`，不使用 `on.pull_request.paths`（避免必需检查挂起），配置仅对 PR 生效的 `concurrency` 取消过期运行，并在检出后、路径分叉前机械校验提交的 DCO `Signed-off-by` 声明（覆盖纯文档 PR）。随后在 job 内判断变更范围：仅改 `.github/` 之外的 `*.md` 文档或 `docs/assets/*.{png,svg}` 图片时走快速路径，只运行 `go run ./tools/checkdocs` 与 `git diff --check HEAD`；涉及源码、配置或 `.github/` 时通过固定完整 SHA 的 `actions/cache` 缓存 Go 模块与构建缓存，在 Ubuntu 上默认 `CGO_ENABLED=0` 运行 `go run ./tools/check -skip-test`、`go build ./...`、3 项非 `-race` 性能预算测试（`internal/library`、`internal/ui`、`cmd/trace-mobile/internal/pages/library` 5000 条基准）与远程冒烟 `go run ./tools/smoke -server`（真实 Linux 进程与 `SIGTERM`），再以独立步骤开启 `CGO_ENABLED=1` 单趟运行全量 `go test -race -count=1 -timeout 15m ./...` 做竞态检测（[DEC-097](../decisions.md#dec-097)、[DEC-104](../decisions.md#dec-104)）；Go 用 runner 预装版本或 `GOTOOLCHAIN` 自动下载，不引入未许可的 action。CI 不替代本地的 Windows 构建与界面检查：Linux 上 DPAPI 与 Media Foundation 换成非 Windows 桩或合成后端（`internal/credential/dpapi_other.go`、`internal/player/mf_other.go`），依赖 Windows 文件共享锁的测试段落跳过（`internal/library/lock_other_test.go`）；没有显示器时，托盘测试里打开真实隐藏窗口的段落跳过（`internal/shell/shell_test.go`，Windows 本机照常运行）。Windows 本机开发保持纯 Go（`CGO_ENABLED=0`），不要求安装 cgo 工具链，也不在本地运行 `go test -race`（由 Ubuntu CI 承担常规竞态检测，不再记为本地缺工具链的 `not-run`；仅限 Windows 编译条件的代码路径不在 Linux `-race` 覆盖范围内）。本机交叉编译与 `GOOS=linux go vet` 的退出成功不等于 Linux 测试或 Ubuntu CI 通过。

**Dependabot**（[.github/dependabot.yml](../../.github/dependabot.yml)，[DEC-107](../decisions.md#dec-107)）：Go 模块与 GitHub Actions 均每日检查（Dependabot 支持的最快周期），取消冷却期限制以便上游发布新版本后尽快建 PR 提示；同主版本更新合为一组（`golang.org/x/*` 单独一组），关闭自动 rebase，不自动合并。Go 模块的版本更新 PR 在 CI 通过后按低风险合并；Actions 的会改到 `.github/workflows/`，属于[高风险](workflow.md#high-risk)，加 `risk:high` 等用户合并。Dependabot 告警与自动安全修复 PR 已打开（2026-11-14 用户授权，Agent 经 API 打开并核对），安全修复 PR 随时尽快评审合并。

<a id="release-workflow"></a>
### 4.2 每周发布构建检查（`release.yml`）

`.github/workflows/release.yml`（工作流名 `Release Build Check`）与 `ci.yml` 分开：仅在每周一 00:00 UTC（北京时间 08:00）定时或无输入参数的裸 `workflow_dispatch` 手动触发，并发组 `release-build-check`（`cancel-in-progress: false`），顶层 `permissions: {}`。按 [DEC-098](../decisions.md#dec-098) 与 [DEC-104](../decisions.md#dec-104)，本工作流只做构建检查、每周漏洞审计与 7 天产物保留，不创建 GitHub Release 或标签（零写权限、无 `publish` job）。`check` job 使用只读权限查询上次成功的每周运行提交以实现 `HEAD` 变更门控（空闲周无新提交时仅运行文档检查与 `govulncheck` 漏洞审计，跳过重型构建；有新提交、查询失败或手动 `workflow_dispatch` 时一律 fail-open 跑全量）：

| job | 运行器 | 权限 | 做什么 |
| --- | --- | --- | --- |
| `check` | `ubuntu-24.04` | `contents: read`、`actions: read`，没有 secret | `go run ./tools/release -plan` 与 `HEAD` 变更门控（输出 `version` 与 `run_heavy`）；每周始终运行 `tools/checkdocs` 与 `tools/deps -audit`（漏洞退出码 1 失败，网络故障退出码 2 记告警 `not-run`）；活跃周或手动触发时再运行 `tools/check -skip-test`、`tools/smoke -server` 与全量 `tools/uishots -out artifacts/uishots` |
| `build` | `windows-2025`，`release` 环境 | `contents: read` | 依赖 `check` 且仅在 `refs/heads/main` 与 `run_heavy == 'true'` 时运行；缓存 Go 与 NSIS，运行 `go run ./tools/release` 完成全量 Windows 检查、构建、签名与 `trace-test` 演练；私钥 secret `MYGO_UPDATER_PRIVATE_KEY` 仅出现在这一步；产物（`dist/trace/` 与 `artifacts/release/`）经 `actions/upload-artifact` 保留 7 天（`if-no-files-found: error`） |

Action 一律固定完整 SHA（`actions/checkout` v7.0.1 且 `persist-credentials: false`、`actions/cache` v6.1.0、`actions/upload-artifact` v7.0.2），不使用 `download-artifact`、不加 `setup-go`（Go 用 `GOTOOLCHAIN=auto`），不引入第三方 Action。上述契约由 `tools/release/workflow_test.go` 静态检查（工作流名与并发组、触发器、双 job 与运行器、仅只读权限、`refs/heads/main` 与 `run_heavy` 守卫、每周漏洞审计、7 天产物保留、无 `publish` / `download-artifact` / `gh release` / `TRACE_RELEASE_PUBLISH`、secret 仅在签名步骤，以及 `ci.yml` / `actions-policy.json` / `PULL_REQUEST_TEMPLATE.md` 契约）。仓库侧的设置（`release` 环境只允许 `main` 部署、secret `MYGO_UPDATER_PRIVATE_KEY`、Action 允许列表）已在 2026-11-09 完成（新增 `actions/cache@*` 须同步到远端允许列表）；私钥备份见 旧记录 20。正式版发布仅在本机经用户当次授权后手动执行 `tools/release -publish`。

<a id="github-requests"></a>
### 4.3 GitHub 请求频率

`gh` 命令、GitHub API、网页操作，以及对 GitHub 远端的 `git fetch`、`pull`、`push`，都记在同一个 GitHub 账号上，所有仓库、所有 Agent 共用。为降低被 GitHub 限流、标记或暂停的风险，按下面执行：

- **串行**：同一时间只发一个 GitHub 请求；不并行调用，不用 `&`、`xargs -P` 或并行工具调用批量发。
- **写操作有间隔、有上限**：建、改、关 issue 或 PR，评论、打标签、合并、重跑 CI、发版都算写操作。相邻两次至少间隔 10 秒，一个任务累计不超过 20 次；一次要处理 10 个以上 issue 或 PR 的批量整理，先征得用户同意再分批做。不自动循环开关 PR、刷标签或发相同评论。
- **不轮询**：不运行 `gh pr checks --watch`、`gh run watch` 等长挂命令，不写循环查询，不建定时查询 GitHub 的任务。查同一个 PR 的 CI 状态，相邻至少间隔 5 分钟，等待期间先做别的事；超过 1 小时仍没有结果，停止查询并告知用户。
- **读请求合并、复用**：一次 `--json` 取齐所需字段；本地 Git 或已有输出里有的信息不再查远端；列表查询加 `--limit`，不用 `--paginate` 遍历全部 issue、PR 或 Actions 记录。
- **Git 远端**：`git fetch`、`pull` 只在开工、合并前、合并后按需各做一次；本地验证完再一次性 push 有效进展，不循环 fetch 或 push，不为每个小改动单独 push。
- **出错即停**：遇到 403、429、`rate limit`、`secondary rate limit`、`abuse`，或账号被标记、暂停的提示，立即停止全部 GitHub 请求，不自动重试，不换账号或令牌绕过，把发生时间和错误信息报告给用户。

<a id="generated-outputs"></a>
## 5. 生成物

运行输出只写 Git 忽略的目录：

| 位置 | 内容与去留 |
| --- | --- |
| `build/`、`tmp/` | 构建缓存与开发数据，随时可删，由构建重建 |
| `dist/<通道>/`（`dist/trace-dev/`、`dist/trace/`、`dist/trace-server/`） | 每个通道只有最新一份（DEC-025、DEC-029）。`dist/trace-server/`（`tools/package -server`）：两个架构的 `trace-server-<版本>-linux-<架构>.tar.gz` 与 `SHA256SUMS`。`dist/trace-dev/`（`tools/package`）：安装包 `trace-dev-setup-<版本>-amd64.exe`，以及解包的 `trace.exe`（冒烟用）、`LICENSE`、`THIRD-PARTY-NOTICES.txt`、`VERSION.txt`、`SHA256SUMS.txt`。`dist/trace/`（`tools/release`）：Release 上传的全部文件——安装包 `trace-setup-<版本>-amd64.exe`、更新包与清单、差分包、`install.ps1`、`LICENSE`、`VERSION.txt`、`THIRD-PARTY-NOTICES.txt`，以 `SHA256SUMS` 登记。工具先在 `dist/.staging-<时间>/`（发布为 `dist/.release-*`、演练为 `dist/.rehearsal-*`，用完删除）生成并校验，再替换上一份登记的文件，目录里其他文件不动。数据不在包旁（DEC-029），替换包不会碰到用户数据。安装包由 MyGo 用 NSIS（`v3.13`，见第 1 节）生成，`tools/internal/build.MygoBuild` 经 `tools/internal/nsiswrap` 修补生成的 `installer.nsi`（并校验修补回执），将无条件开始菜单创建改为调用 `customStartMenuShortcut` 并剥离开发/测试通道的跨通道 `trace.lnk` 清理；各通道的 `windows.installerInclude`（`assets/installer/<通道>.nsh` + `shortcuts.nsh`，由 `ChannelConfig` 设置）按 FR-STORE-001 处理快捷方式（静默覆盖重装不创建、不覆盖也不删除开始菜单快捷方式，开发版仍创建桌面快捷方式除非传入 `/NODESKTOP`）；按用户安装到 `%LOCALAPPDATA%\Programs\<目录名>`、首次安装创建开始菜单快捷方式、中文安装界面、可在“设置 > 应用”卸载；卸载只删安装目录、快捷方式与当前通道的 Windows 开机启动项（`customUnInstall` 删除 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run\${TRACE_AUTOSTART_VALUE}`，不碰其他通道），保留数据与缓存。旧的带日期的包目录（`dist/trace-<版本>-windows-x64-<日期>[-序号]/`）里可能有用户数据，工具不删，按 旧记录 27 处理 |
| `artifacts/<类别>/` | 一次性脚本、截图、日志和测量结果，每类只留最近一次（DEC-025）：类别为 `smoke`、`smoke-server`（远程冒烟；WSL 里用 Linux 包跑的那次另放 `smoke-server-linux`）、`uishots`、`package`（`install-dev.json`）、`release`（`release.json`、`rehearsal.json`、`notes.md`）、`site-check`、`mobile-proto`、`review`；写新一次前，工具只清空该类别目录里的内容（确认路径在 `artifacts/<类别>/` 内、不是链接，不跨目录通配）。PR 里引用的证据就是这一份 |
| `.local/site-secrets/`、`.local/site-check/` | 本机 Cookie 与真实检查记录；不删，不入库 |

一次性命令的输出写进所属跑次目录，不散落在仓库根。入库的只有可公开、经审阅的最终摘要，写在 PR 里。
