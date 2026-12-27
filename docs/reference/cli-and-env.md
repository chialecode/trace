# 命令行与环境变量参考

本文汇总 TRACE Windows 桌面端、Linux 远程服务端 `trace-server`、安装包静默参数、运行时环境变量及仓库工程工具命令的完整参考。

## 1. Windows 桌面端（`TRACE.exe`）启动参数

| 参数 | 作用 |
| --- | --- |
| `--local-install` | 本机打包工具传入，版本变更时记录为“本机打包安装”。 |
| `--background` | 启动后直接驻留系统托盘，不自动弹出主窗口（Windows 开机自启与本机更新重开均使用此参数）。 |
| `--quit-for-update` | 通过单实例控制通道通知同通道正在运行的 TRACE 优雅退出：自动暂停进行中的缓存任务、收尾直播录制并保存界面状态，无确认弹窗，供安装器与更新流程使用。 |

### Windows NSIS 安装包静默参数

| 参数 | 作用 |
| --- | --- |
| `/S` | 静默安装（无交互界面；首次安装自动创建开始菜单与桌面快捷方式，覆盖安装保留用户开始菜单快捷方式现状）。 |
| `/NODESKTOP` | 与 `/S` 配合使用时跳过创建桌面快捷方式。 |
| `/RELAUNCH` | 静默安装完成后自动拉起当前通道的 `TRACE.exe`。 |
| `/D=<目标目录>` | 指定安装目录（按 NSIS 规则必须置于命令行末尾且不加引号）。 |

## 2. Linux 远程服务端（`trace-server`）子命令

完整部署流程与 systemd / rclone 配置请见 [TRACE 远程版部署说明](../../cmd/trace-server/deploy/README.md)。

| 命令 | 说明与参数 |
| --- | --- |
| `trace-server init` | 初始化远程数据目录、生成自签名 TLS 1.3 证书与访问令牌并打印一次性连接码。<br>参数：`--data <数据目录>`（必填）、`--export <导出目录>`（必填）、`--listen :47380`（可选）、`--public-address <公网地址[:端口]>`（可选）、`--name <节点名称>`（可选）。 |
| `trace-server run --data <数据目录>` | 前台启动远程服务（监听 HTTPS 接口、按同步的订阅检查新内容、缓存与录播、调用内置 rclone 上传）；收到 `SIGTERM` / `SIGINT` 时优雅收尾（最多 30 秒）。 |
| `trace-server token --data <数据目录>` | 轮换访问令牌并打印新的连接码，旧令牌立即失效。 |
| `trace-server upload-test --data <数据目录>` | 按 `server.json` 的 `upload` 配置向远端网盘执行一次写入与删除测试。 |
| `trace-server rclone-filter` | 打印外部定时 `rclone move` 所需的未完成文件排除规则（`--exclude "*.part" --exclude ".trace-*" --min-age 2m`）。 |
| `trace-server version` | 输出版本号、Git 提交哈希与构建时间（亦接受 `-v` / `--version`）。 |
| `trace-server help` | 打印命令行用法摘要（亦接受 `-h` / `--help`）。 |

## 3. 环境变量

### 桌面端运行时路径与模式

路径解析优先级遵循：`环境变量` > `安装目录 portable.flag` > `系统通道默认目录`。

| 环境变量 | 取值 | 说明 |
| --- | --- | --- |
| `TRACE_DATA_DIR` | 目录路径 | 强制指定数据目录（存放 `settings.json`、`library.db`、`updates.db`、`credentials/`、`logs/` 等）。 |
| `TRACE_CACHE_DIR` | 目录路径 | 强制指定默认媒体缓存目录（优先级高于便携模式与“文档”目录推算）。 |
| `TRACE_DOCUMENTS_DIR` | 目录路径 | 覆盖系统“文档”目录推算路径（测试与隔离冒烟常用）。 |
| `TRACE_PORTABLE` | `1` / `0` | `1` 强制便携模式（数据落 `<安装目录>/trace-data`）；`0` 强制安装模式（忽略 `portable.flag`）。 |
| `TRACE_CHANNEL` | `stable` / `test` | 冒烟使用 `test` 隔离目录和锁，编译为演练身份的程序始终使用 `test`。 |
| `TRACE_UI_ACCENT` | `blue` / `green` | 切换界面强调色主题（默认 `blue`）。 |
| `HTTP_PROXY` / `HTTPS_PROXY` | 代理 URL | 当“设置 › 网络”处于“跟随系统”模式时生效，且优先级高于 Windows 系统代理设置。 |

### 安静测试、开发与运维变量

| 环境变量 | 取值 | 说明 |
| --- | --- | --- |
| `TRACE_QUIET` | `1` / `hidden` | 启用全局安静模式（仅 `TRACE_CHANNEL=test` 生效）：窗口隐藏或不抢焦点、静音空音频输出、禁用 mDNS 广播与防睡眠系统调用、禁止子进程闪黑框。 |
| `TRACE_AUTO_INSTALL` | `0` | 设为 `0` 时跳过 `go run ./tools/package -install` 的本机静默安装步骤（`CI=true` 时同样自动跳过）。 |
| `TRACE_REFERENCE_DIR` | 目录路径 | 显式指定本机只读参考索引目录，供 `tools/checkdocs` 检查参考项目名泄漏。 |
| `TRACE_RUN_INSTALLER_TEST` | `1` | 在 Windows 本地显式启用真实 NSIS 安装器与 `trace-test` 通道集成测试。 |
| `RCLONE_CONFIG` | 文件路径 | `trace-server` 未在 `server.json` 显式填写 `upload.config` 时读取的 rclone 配置文件路径。 |
| `JAVA_HOME` | JDK 17 目录 | 构建 Android 伴侣端（`cmd/trace-mobile`）时指定 JDK 17，避免 Gradle 8.14.3 与高版本 JBR 冲突。 |

## 4. 仓库工程工具命令（开发者参考）

全部工具均位于 `tools/` 下，由纯 Go 编写（安静调试使用独立终端，设置 `$env:TRACE_CHANNEL='test'; $env:TRACE_QUIET='1'`）：

| 命令 | 用途 |
| --- | --- |
| `$env:TRACE_CHANNEL='test'; $env:TRACE_DATA_DIR='tmp/dev-data'; $env:TRACE_CACHE_DIR='tmp/dev-cache'; go tool mygo dev` | 隔离数据目录启动热重载桌面开发环境。 |
| `go run ./tools/check` | 全量质量门禁：`gofmt`、`go vet ./...`、全量依赖方向、Linux `trace-server` 双架构构建、`tools/checkdocs`、`git diff --check HEAD` 与全量 `go test ./...`。 |
| `go run ./tools/check -fast` | 本地增量快速门禁：纯文档与 `docs/assets/*.{png,svg}` 仅跑文档与空白检查；源码改动按变更包与反向依赖跑 `-short`。 |
| `go run ./tools/check -skip-test` | 仅运行全部静态门禁与跨平台构建（供 CI 与单趟 `-race` 拆分复用）。 |
| `go run ./tools/check -ci-scope` | CI 变更范围分类器：按 `GITHUB_EVENT_NAME` / `BASE_SHA` / `BEFORE_SHA` 判定 `docs_only=true\|false` 并写入 `GITHUB_OUTPUT`。 |
| `go run ./tools/checkdocs` | 工作区与 Git Index 双快照校验 Markdown 相对链接/锚点、本机绝对路径、四站点凭据/签名 URL、参考索引词、动态同级仓库名防泄漏及文档新鲜度。 |
| `go run ./tools/uicheck -out artifacts/uicheck` | 全部界面场景与三档宽度的控件矩形、布局和交互检查，输出 `assertions.json`。 |
| `go run ./tools/uicheck -scene home -width 720` | 只检查主页窄窗，可指定 720、1000 或 1280。 |
| `go run ./tools/package [-install \| -install-only]` | 构建正式版 Windows 安装包。`-install` 自动导入旧版数据并安装，`-install-only` 安装已构建的包。`TRACE_AUTO_INSTALL=0` 可跳过本机安装。 |
| `go run ./tools/package -mobile` | 构建 Android 正式包名 APK，默认同步到电脑端。`-stage=false` 仅打包。 |
| `go run ./tools/package -server` | 交叉编译 `linux/amd64` 与 `linux/arm64` 的 `trace-server` 发布归档（输出至 `dist/trace-server/`）。 |
| `go run ./tools/smoke -pkg dist/trace-local -out artifacts/smoke` | 隔离临时目录端到端桌面冒烟（校验单实例、零 WebView2、零杂散目录、托盘重建与脱敏日志）。 |
| `go run ./tools/smoke -server` | 无外网 `trace-server` 端到端冒烟（含假 `rclone` 上传与信号优雅退出校验）。 |
| `go run ./tools/deps [-audit \| -check-notices]` | 依赖最新稳定版本盘点（无发布冷却期限制）；`-audit` 调用固定版本 `govulncheck` 检查被调用路径漏洞；`-check-notices` 校验宽松许可白名单与 `THIRD-PARTY-NOTICES.txt` 覆盖。 |
| `go run ./tools/companiondev` | 在临时目录启动合成媒体库的桌面伴侣服务，方便 Android 端快速联调。 |
| `go run ./tools/icons` | 按 `internal/brandicon` 重新生成 `assets/icon.png` 与 `assets/icon-test.png`。 |

<a id="mygo-automation"></a>
### MyGo Automation

用项目锁定版本的 `go tool mygo-automation skills` 查阅操作指南。在 PowerShell 中为每次调试创建独立的本地测试目录与套接字。`e2e` 构建自动选择 `test` 身份。以下命令使用隐藏窗口和独立的退出控制目录。

```powershell
$traceDebug = Join-Path $env:TEMP ("trace-ui-" + [guid]::NewGuid().ToString('N').Substring(0,8))
$env:TRACE_DATA_DIR = "$traceDebug/data"
$env:TRACE_CACHE_DIR = "$traceDebug/cache"
$env:TRACE_QUIET = 'hidden'
$env:TRACE_SMOKE_DIR = "$traceDebug/control"
$env:MYGO_AUTOMATION = "$traceDebug/ui.sock"
go build -tags e2e -o "$traceDebug/trace-test.exe" .
$traceDebug
& "$traceDebug/trace-test.exe"
```

在另一个终端将 `$traceDebug` 设为上面输出的路径。每次从 `snapshot` 中读取本次会话的控件引用，按需执行 `click`、`press` 或 `fill`。操作后用 `wait` 等待预期元素，重新读取控件树验证结果。隐藏状态下若窗口不重绘，用对应 `ui.Tester` 用例复验状态转换。

```powershell
$traceSession = Split-Path $traceDebug -Leaf
go tool mygo-automation open --session $traceSession --socket "$traceDebug/ui.sock"
go tool mygo-automation snapshot -i --session $traceSession
go tool mygo-automation close --session $traceSession
Set-Content -LiteralPath "$traceDebug/control/command.txt" -Value quit -Encoding ascii
```
