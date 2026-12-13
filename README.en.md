<div align="center">

<img src="assets/icon.png" width="88" alt="TRACE">

# TRACE

### Zero-WebView Pure-Go Native Multi-Platform Media Subscription, Offline Archiving & Concurrent Live Recording Suite

**Subscription-centric by design: consolidate videos, posts, galleries, long-form articles, and live streams from Bilibili, Douyin, Weibo, and X into a single local offline timeline.**<br>
The desktop client renders natively in pure Go with MyGo (Direct3D 11 / DirectWrite / Windows Media Foundation), without system WebView2 or Node.js.<br>
Optionally pair with the headless Linux server `trace-server` (rclone cloud archiving) and the zero-disk-cache Android companion `trace-mobile` (LAN TLS 1.3 fingerprint-pinned direct connection).

[![License](https://img.shields.io/badge/license-MIT-111111)](LICENSE) [![CI](https://img.shields.io/github/actions/workflow/status/trace/ci.yml?label=CI&color=111111)](本地工程记录) [![Go](https://img.shields.io/badge/Go-1.27.4%20%2B%20MyGo%20v0.10-111111)](#three-tier-architecture) [![Stage](https://img.shields.io/badge/stage-v0.1.x%20pre--release-111111)](#supported-platforms-and-three-client-matrix)<br>
![Windows](https://img.shields.io/badge/Windows_10%2F11_x64-0078D4?logo=windows&logoColor=white) ![Linux](https://img.shields.io/badge/Linux_VPS_amd64%2Farm64-111111?logo=linux&logoColor=white) ![Android](https://img.shields.io/badge/Android_Companion-3DDC84?logo=android&logoColor=111111)

**[Quick Start](#quick-start)** &nbsp;·&nbsp; **[Quick Start Guide (zh-CN)](docs/guides/quick-start.md)** &nbsp;·&nbsp; **[VPS Deployment (zh-CN)](cmd/trace-server/deploy/README.md)** &nbsp;·&nbsp; **[Android Companion (zh-CN)](docs/guides/android-companion.md)** &nbsp;·&nbsp; **[CLI & Reference (zh-CN)](docs/reference/cli-and-env.md)** &nbsp;·&nbsp; **[Docs Index (zh-CN)](docs/README.md)** &nbsp;·&nbsp; **[Changelog (zh-CN)](CHANGELOG.md)** &nbsp;·&nbsp; **Discussions**<br>
[简体中文](README.md) · **English**

<br>

<img src="docs/assets/trace-home.png" width="880" alt="TRACE Windows desktop home feed: left icon rail and contextual subscription sidebar with All, Bilibili, Douyin, Weibo, and X filters, and a unified offline media timeline in the main pane">

</div>

<br>

## Is TRACE for You?

Following creators across platforms and keeping durable personal archives usually means juggling multiple browser tabs and ad-hoc scripts—and once an original post is deleted, downgraded, or a livestream ends, it is gone. TRACE brings multi-site subscriptions, highest-quality caching, concurrent live recording, and pure-offline browsing into one native desktop application:

- **Unified Offline Timeline & Media Library**: Merge videos, posts, galleries, live photos, long-form articles, and live recordings from four platforms into one chronological feed and offline media library independent of source-site availability.
- **Zero-WebView Native Architecture**: A single Go binary drives D3D11 rendering and Media Foundation hardware decoding directly; closing the window hides to the system tray and frees UI texture memory while downloads, polling, and recordings continue in the background.
- **Unlimited Concurrent Live Recording & In-Page Preview**: Record unlimited simultaneous Bilibili (HLS fMP4 / HTTP-FLV) and Douyin (HTTP-FLV) streams with automatic resume, inline incident tracking, and zero-extra-connection live preview straight from the local `.part` file.
- **Three-Client Data Sovereignty & Restrained Requests**: Credentials are encrypted per site with distinct Windows DPAPI entropy, and request quotas, backoff, and circuit breakers are strictly isolated per site; optionally add a self-hosted Linux `trace-server` and zero-disk-cache Android companion.

**Best for**: desktop users who want long-term local archiving of followed creators across platforms, unattended update polling, or concurrent live recording. If you only occasionally download a single video URL, a one-off CLI tool like `yt-dlp` will be lighter.

## Supported Platforms and Three-Client Matrix

> This repository is under active development (current version line `0.1.x`, no public GitHub Release published yet). The matrix below strictly reflects capabilities already implemented on `main`; see [Requirements (zh-CN)](docs/requirements.md) and [Roadmap & Acceptance (zh-CN)](docs/delivery/roadmap.md) for full status and device-test baselines.

| Platform | Sign-In Method | URL Parsing & Offline Caching | Subscriptions & Full Cache | Concurrent Live Recording & `.part` Preview | "Me" Read-Only Browsing | Remote Server (`trace-server`) |
| --- | --- | --- | --- | :---: | --- | :---: |
| **Bilibili** | QR code (auto-refresh) / Paste Cookie | Multi-part max video/audio quality, posts, original images, live photos, danmaku, CC/AI subtitles, chapters | Supported (with follow-group import) | Supported (HLS fMP4 primary + FLV fallback) | Following, Favorites, Watch Later, History | Supported |
| **Douyin** | Paste Cookie (no auto-refresh) | Share text, short links, highest watermark-free single MP4, photo/live-photo/BGM notes, temporary video preview | Supported (with following import) | Supported (HTTP-FLV source quality first) | Following, Likes, Favorites, Watch History | Supported |
| **Weibo** | Paste Cookie (strict two-step PC check, no refresh) | Share text, `t.cn` short links, long posts, 9+ images, watermark-free companion images, GIFs, live photos, videos, history backfill | Supported (with following import) | Not supported (explicitly excluded, zero requests) | Following, Favorites | Supported |
| **X (Twitter)** | Paste Cookie (with risk disclosure, no refresh) | Share text, `t.co` short links, mirror rewrites, long posts, threads, Articles, reposts/quotes, images/GIFs/videos, public lists | Supported (with following import) | Not supported (explicitly excluded, zero requests) | Following, Bookmarks, Likes | Supported (requires datacenter-IP risk confirmation) |

**Three-Client Scope & Boundaries**:

- **Windows Native Desktop (`TRACE`)**: Full core suite (sign-in, parsing, downloads with conflict protection, home feed, offline library, built-in player with danmaku/subtitles/speed/shortcuts, subscription management, concurrent live recording, tray residency, Ed25519-signed updates).
- **Linux Headless Remote Server (`trace-server`)**: Ships for `linux/amd64` and `linux/arm64`; caches post-startup new items and live streams from synced subscriptions, uploads completed items to cloud storage via built-in `rclone` before pruning local files, and supports incremental library import back to desktop. See [`cmd/trace-server/deploy/README.md` (zh-CN)](cmd/trace-server/deploy/README.md).
- **Android Companion (`cmd/trace-mobile`)**: Pairs over LAN / VPN (e.g. Tailscale `100.64.0.0/10`) via QR code with pinned TLS 1.3 certificate fingerprint; provides home feed, library, image viewer, streaming playback with danmaku/subtitles/chapters, subscription tag editing, task/recording controls, conflict resolution, live preview, and Android "Share to TRACE" caching—with zero site requests and zero local media disk writes on the phone.
- **Planned (Not Yet Implemented)**: Full online streaming playback (including Bilibili DASH), live danmaku recording, full column/collection archiving, multi-account sign-in per site, iOS companion, public-internet direct companion access, and additional platforms.

## Three-Tier Architecture

The desktop client owns all platform protocols, credential storage, SQLite WAL indexing, and local media writes. Both `trace-server` and `trace-mobile` share pure-Go protocol layers, enforced by compile-time dependency direction gates (`tools/check`) so `trace-server` links zero UI packages and `trace-mobile` links zero site or credential packages.

```mermaid
flowchart LR
  Sites["Four Platforms<br/>Bilibili / Douyin / Weibo / X"]
  Desktop["Windows Desktop TRACE<br/>MyGo D3D11 + Media Foundation<br/>DPAPI Credentials + SQLite WAL"]
  Library["Local Offline Media Library<br/>library.db + item.json + Media Files"]
  Server["Linux Remote trace-server<br/>TLS 1.3 Pinning :47380<br/>New Posts + Live + rclone Upload"]
  Cloud["Cloud Archive<br/>rclone Remote"]
  Mobile["Android Companion trace-mobile<br/>TLS 1.3 + WebSocket + mDNS :47381<br/>Zero Site Requests / Zero Disk Cache"]

  Desktop <-->|"Per-site rate limits / read-only API"| Sites
  Desktop --> Library
  Desktop <-->|"Connection code syncs subs & cookies"| Server
  Server -->|"Post-startup new items & live"| Sites
  Server -->|"Built-in rclone upload"| Cloud
  Cloud -.->|"Incremental library import"| Desktop
  Mobile <-->|"LAN / VPN direct & Range streaming"| Desktop
```

## Quick Start

**1 · Isolated Source Run & Local Verification**

```powershell
git clone 本地工程记录
cd trace
$env:TRACE_DATA_DIR='tmp/dev-data'; go tool mygo dev              # Hot-reload desktop app with isolated data dir
```

<sub>Prerequisites: Windows 10/11 x64 and Go `1.27.4` (locked in `go.mod`, `GOTOOLCHAIN=auto` supported)—no Node.js, CGO, or WebView2 required. To enable portable mode, place `portable.flag` beside the executable or set `TRACE_PORTABLE=1` (writes data to `<install-dir>/trace-data`). For Linux VPS deployment, read the full operations guide [`cmd/trace-server/deploy/README.md` (zh-CN)](cmd/trace-server/deploy/README.md); building the Android companion requires JDK 17 and Android SDK 36—see [`docs/guides/android-companion.md` (zh-CN)](docs/guides/android-companion.md).</sub>

**2 · Common Engineering & Packaging Commands**

```powershell
go run ./tools/check -fast                                        # Fast local quality gate (docs/fmt/vet/deps/affected tests)
go run ./tools/package -install                                   # Build NSIS 3.13 per-user installer & silently install trace-dev
go run ./tools/package -server                                    # Cross-compile Linux amd64/arm64 trace-server release archives
go run ./tools/uishots -readme-out docs/assets                    # Headless synthetic render to refresh 4 curated desktop README screenshots (TRACE_QUIET=1)
```

<sub>Channels are strictly isolated: release installs to `%LOCALAPPDATA%\Programs\trace` (data `%LOCALAPPDATA%\trace`, cache `Documents\trace`), while development uses an independent `trace-dev` directory, uninstaller entry, and single-instance lock. Uninstalling via Windows "Installed apps" preserves user data and cache directories by default.</sub>

## Interface & Core Feature Tour

<table>
<tr>
<td width="50%" valign="top">
<img src="docs/assets/trace-player.png" alt="TRACE native media player overlay: edge-to-edge gradient controls, playback speed, danmaku, subtitles, volume, and fullscreen toggle">
<br><sub><b>Built-In Native Player</b>: Media Foundation decoding, pitch-preserving 0.5x–3.0x speed, hold right-click for temporary 3.0x, and pure-Go danmaku, subtitles, and chapter jumping.</sub>
</td>
<td width="50%" valign="top">
<img src="docs/assets/trace-subscriptions.png" alt="TRACE subscriptions page: circular avatar grid, search and policy filters, live recording badges, and All Accounts plus schedule entry points">
<br><sub><b>Cross-Site Subscriptions & Atomic Capability Tags</b>: Bind multiple platform accounts under one subscription with 4 intent presets, 7 atomic tags, and batch policy filtering.</sub>
</td>
</tr>
<tr>
<td width="50%" valign="top">
<img src="docs/assets/trace-tasks-live.png" alt="TRACE tasks live recording view: concurrent Bilibili and Douyin streams, inline incident diagnostics, and local .part live preview pane">
<br><sub><b>Concurrent Live Recording & Zero-Connection Preview</b>: Unlimited concurrent streams with inline segment/bitrate incident diagnostics and direct playback of the local `.part` file.</sub>
</td>
<td width="50%" valign="top">
<img src="docs/assets/trace-mobile.png" width="260" alt="TRACE Android companion home feed: 412x915 portrait layout with five platform filter chips and subscription avatar strip">
<br><sub><b>Zero-Disk-Cache Android Companion</b>: Pair over LAN via QR code to share read state, stream images and video, control tasks, and cache via the Android share sheet.</sub>
</td>
</tr>
</table>

| | |
| :-- | :-- |
| **Four-Class Conflict Protection & Atomic Swaps** | Periodic and manual full-cache runs verify inside `.trace-stage-*` first, hard-blocking source deletions or quality downgrades and defaulting to lossless "keep both versions" on substantive edits. |
| **Slow Anti-Risk Queue & Independent Backoff** | Each of the four sites enforces its own serial API spacing, hourly automatic request budget, tiered/exponential backoff, and download circuit breaker; full-cache queues pause and resume cleanly across restarts. |
| **Lock-Free Incremental Index & Safe Deletion** | Every cached item carries a self-contained `item.json` manifest so the SQLite index can be rebuilt from disk at any time; deletion removes only TRACE-registered files and never touches user-placed files. |
| **Multi-Client Sync & Portable Import/Export** | Export/import subscription rules (`trace-subscriptions.json`), incrementally import cloud-archived folders with conflict merging, and auto-merge multi-node segmented live recordings. |

### Three-Client Workflows

- **Unattended Linux VPS Archiving (`trace-server`)**: Deploy on Debian / Ubuntu to sync subscriptions and credentials, cache new items and live streams after startup, and upload each completed item or live segment via built-in `rclone` before reclaiming VPS disk space (full steps in [`cmd/trace-server/deploy/README.md` (zh-CN)](cmd/trace-server/deploy/README.md)):

```sh
sudo -u trace /opt/trace/trace-server init --data /var/lib/trace/data --export /srv/trace/export --public-address <VPS-address>
sudo -u trace /opt/trace/trace-server upload-test --data /var/lib/trace/data
sudo systemctl enable --now trace-server
```

- **Zero-Disk-Cache LAN Android Companion (`trace-mobile`)**: Enable the listener in desktop **Settings › Mobile** (defaults to `:47381` for release, `:47382` for dev), scan the QR code or verify the 16-char computer identity code once, and stream images/videos, edit subscription tags, control tasks/conflicts, or queue caching from the Android share menu over the same Wi-Fi or VPN such as Tailscale (full steps in [`docs/guides/android-companion.md` (zh-CN)](docs/guides/android-companion.md)).

<details>
<summary><b>Expand: Default Directory Layout, Ports & Shortcut Summary</b></summary>
<br>

- **Desktop Data & Cache Paths**: Default data lives in `%LOCALAPPDATA%\trace` (dev channel `trace-dev`), media cache lives in `Documents\trace` (or `<install-dir>/trace-data` in portable mode); TRACE never writes to `%APPDATA%` or the user home directory.
- **Default Network Ports**: Linux remote server `trace-server` defaults to `:47380`; desktop companion service defaults to `:47381` (release) / `:47382` (dev), disabled by default and bound only to private LAN subnets and VPN virtual adapters.
- **Common Player & Viewer Shortcuts**: `Space`/`K` play/pause, `←`/`→` seek ±5s (hold `→` or right mouse button for temporary `3.0x`), `↑`/`↓` volume, `M` mute, `D` danmaku, `F` fullscreen, `,`/`.` speed, `[`/`]` switch part or recording segment, `Esc` close; see the full list in [Settings & Shortcuts Reference (zh-CN)](docs/reference/settings-and-shortcuts.md).

</details>

### More Capabilities

- **Responsive Native Layout & Headless Visual Regression**: Immersive titlebar and overflow-free layouts at 1280 / 1000 / 720 widths, continuously verified for geometry and accessibility by `tools/uishots` (150 scenarios / 450 PNGs).
- **Delayed Quality Recheck, History Backfill & Temp Preview**: Newly cached items within 72 hours undergo delayed recheck for higher quality; Weibo supports offline statistics and one-click history backfill; Douyin, Weibo, and X support ≤ 128 MiB single-file MP4 zero-library temporary preview.
- **Signed In-App Updates & Quiet Engineering Contract**: Release builds verify Ed25519 signatures and version-bound attestations (`traceAttestation`); local development and automated gates obey the `TRACE_QUIET=1` zero-popup, zero-audio, zero-focus-steal contract.
- **Channel-Isolated Windows Autostart & Offline Live Alerts**: Writes per-channel per-user autostart entries (`--background` straight to tray) and cleans only the active channel on uninstall; on restart, reports potentially missed livestreams completely offline.

## Documentation

| | |
| :-- | :-- |
| **[Quick Start Guide (zh-CN)](docs/guides/quick-start.md)** | Channel installation, portable mode, four-site sign-in, subscriptions, and troubleshooting |
| **[Linux VPS Deployment (zh-CN)](cmd/trace-server/deploy/README.md)** | Canonical `trace-server` setup, systemd service, firewall, and `rclone` cloud archiving guide |
| **[Android Companion Guide (zh-CN)](docs/guides/android-companion.md)** | LAN/VPN setup, QR and manual identity-code pairing, Windows Firewall, and troubleshooting |
| **[CLI & Environment Reference (zh-CN)](docs/reference/cli-and-env.md)** | Desktop flags, `trace-server` subcommands, `TRACE_*` env vars, and engineering tool commands |
| **[Settings & Shortcuts Reference (zh-CN)](docs/reference/settings-and-shortcuts.md)** | `settings.json` fields, default per-site policies, and full player/viewer keyboard shortcuts |
| **[Platform Capabilities & Links Reference (zh-CN)](docs/reference/site-capabilities.md)** | Supported URL/short-link formats, login requirements, caching scope, and rate-limit guardrails |
| **[Architecture & Subsystem Design (zh-CN)](docs/design/architecture.md)** | Process boundaries, dependency direction invariants, code layout, and six design specs |
| **[Roadmap & Acceptance Baselines (zh-CN)](docs/delivery/roadmap.md)** | Capability scope, MVP baseline, and automated/device acceptance scenarios (full index in [`docs/README.md` (zh-CN)](docs/README.md)) |
| **[Developer & Agent Entry (zh-CN)](AGENTS.md)** | Development workflow, engineering rules, quality gates, review standards, and lessons learned |

## Data, Security & Privacy

- **Zero Telemetry & Local-First**: TRACE collects and transmits zero usage telemetry; it communicates only with user-triggered or rule-enabled target sites, your own configured `trace-server`, or paired LAN devices.
- **Per-Site Encrypted Credential Isolation**: Desktop credentials are stored per site with distinct Windows DPAPI entropy under `<DataDir>/credentials/{bilibili,douyin,weibo,x}.bin`; media CDN and short-link requests never carry site cookies, and logs, error messages, history, and manifests are comprehensively redacted.
- **Certificate Fingerprint Pinning & Zero-Disk-Cache Companion**: Both `trace-server` and `trace-mobile` enforce TLS 1.3 and verify self-signed certificate SHA-256 fingerprints against MITM; mobile responses carry `Cache-Control: no-store` so media stays in memory and never persists to phone storage.
- **Anti-Risk Restraint & Security Disclosure**: All platforms use serial API requests and hourly automatic budgets, stopping immediately on risk-control or rate-limit responses without automatic retries or CAPTCHA solving. Report security vulnerabilities privately via [`SECURITY.md` (zh-CN)](SECURITY.md).

## Contributing & License

- Use **GitHub Discussions** for questions, feedback, and feature ideas; collaborators submitting PRs should follow [`CONTRIBUTING.md` (zh-CN)](CONTRIBUTING.md) (small PRs, Conventional Commits, DCO `git commit -s`, passing `go run ./tools/check`) and [`REVIEW.md` (zh-CN)](REVIEW.md).
- Every Monday a read-only `Release Build Check` runs on `main` (skipping heavy builds on idle weeks while retaining docs and vulnerability audits; it never publishes public GitHub Releases automatically).
- Original source code and documentation are licensed under **[MIT](LICENSE)**; full third-party open-source licenses and notices live in [`THIRD-PARTY-NOTICES.txt`](THIRD-PARTY-NOTICES.txt).
