<div align="center">

<img src="assets/icon.png" width="96" alt="TRACE">

# TRACE

### Every creator you follow, kept offline.

**Bring videos, posts, galleries, articles, and live streams from Bilibili, Douyin, Weibo, and X into one local offline timeline.**<br>
No more juggling four sites and ad-hoc scripts—or losing a post, its original quality, or a livestream forever.<br>
Runs natively on your desktop, with an optional unattended Linux server and LAN Android companion.

[![License](https://img.shields.io/badge/license-MIT-111111)](LICENSE) [![CI](https://img.shields.io/github/actions/workflow/status/trace/ci.yml?label=CI&color=111111)](本地工程记录)<br>
![Windows](https://img.shields.io/badge/Windows-0078D4?logo=windows&logoColor=white) ![Linux](https://img.shields.io/badge/Linux-FCC624?logo=linux&logoColor=black) ![Android](https://img.shields.io/badge/Android-3DDC84?logo=android&logoColor=111111)

**[Quick Start](#quick-start)** &nbsp;·&nbsp; **[Guide (zh-CN)](docs/guides/quick-start.md)** &nbsp;·&nbsp; **[VPS Deploy (zh-CN)](cmd/trace-server/deploy/README.md)** &nbsp;·&nbsp; **[Reference (zh-CN)](docs/reference/site-capabilities.md)** &nbsp;·&nbsp; **[Changelog (zh-CN)](CHANGELOG.md)** &nbsp;·&nbsp; **Discussions** &nbsp;·&nbsp; [简体中文](README.md) · **English**

<br>

<img src="docs/assets/trace-home.png" width="900" alt="TRACE home feed: filter locally archived videos, posts, galleries, and articles from Bilibili, Douyin, Weibo, and X by creator or platform">

</div>

<br>

## Is TRACE for you?

Following the same creators across platforms means bouncing between browser tabs and ad-hoc scripts—and once a post is deleted, quality is downgraded, or a livestream ends, it is gone for good. TRACE brings multi-platform subscriptions, offline archiving, and live recording into one fast native desktop app:

- **Four platforms, one timeline**: Pull videos, posts, galleries, live photos, long-form articles, and live recordings from Bilibili, Douyin, Weibo, and X into a single feed that works completely offline.
- **Follow people, not silos**: Group one creator's accounts across platforms under a single subscription, then let rules check for updates and backfill past work automatically.
- **Unlimited concurrent live recording**: Record as many Bilibili and Douyin streams at once as you need, auto-resume after drops, and preview directly from the local recording without opening a second stream.
- **Restrained by design, yours to keep**: Per-site rate limits stop immediately on throttling instead of hammering servers; every file lives on your own drive with zero telemetry and no lock-in.

If you follow creators across platforms and want a durable offline archive on your own machine, TRACE is for you. If you only download a standalone video link now and then, a one-off tool like `yt-dlp` is lighter.

Runs on Windows 10/11 desktop, with an optional headless Linux server and a LAN Android companion.

## Quick Start

**1 · Clone and run**. Public installers are not published yet—launch from source on Windows in a separate PowerShell session with isolated data and cache folders:

```powershell
git clone 本地工程记录
cd trace
$env:TRACE_CHANNEL='test'; $env:TRACE_DATA_DIR='tmp/dev-data'; $env:TRACE_CACHE_DIR='tmp/dev-cache'; go tool mygo dev
```

<sub>Requires Windows 10/11 (x64) and Go 1.27.5 (pinned in `go.mod`, native rendering via MyGo v0.11 without Node.js, CGO, or WebView2). To build and install a local per-user package, run `go run ./tools/package -install`. Place an empty `portable.flag` beside the binary or set `TRACE_PORTABLE=1` for portable mode; uninstalling via Windows "Installed apps" keeps all your data and cached media intact. See [Documentation](#documentation) below for Linux server and Android setup.</sub>

**2 · Sign in to platforms**. Open TRACE and go to **Settings → Accounts** to sign in only to the platforms you care about. Bilibili supports QR sign-in with automatic renewal; Douyin, Weibo, and X accept browser cookies following the in-app guide. Platforms you do not sign into receive zero requests.

**3 · Subscribe or paste a link**. Import your existing following lists on the **Subscriptions** page and pick a tracking preset—or open **Parse** and paste any video, post, gallery, article, or livestream URL to cache it offline right away.

## Features

### Cross-site subscriptions & offline archiving

Group all of a creator's accounts across platforms under one subscription, or import your existing following lists in bulk. Start with four built-in presets—**Full Archive**, **Follow & Save**, **Updates Only**, or **Manual**—or fine-tune automatic caching per content type.

<img src="docs/assets/trace-subscriptions.png" width="900" alt="TRACE subscriptions view: manage cross-platform creators, last update times, live recording indicators, and policy filters">

| | |
| :-- | :-- |
| **Bilibili** | QR sign-in with automatic renewal; multi-part max-quality video, posts, original & live photos, danmaku, subtitles, and chapters, plus live recording and follow-group import |
| **Douyin** | Cookie sign-in; highest watermark-free video, photo/live-photo notes with music, temporary short-video preview, plus live recording and following import |
| **Weibo** | Cookie sign-in; long posts, 9+ original and watermark-free companion images, GIFs, live photos, videos, and history backfill; no live recording |
| **X (Twitter)** | Cookie sign-in; posts, long posts, author threads, Articles, reposts/quotes, images/GIFs/videos, public lists, and common mirror links; no live recording |

### Native playback & safe archiving

Play cached videos and browse original photos or live photos straight from your offline library. The built-in native player supports pitch-preserving `0.5x`–`3.0x` speed, hold right-click or `→` for temporary `3.0x`, and offline danmaku, subtitles, and chapter navigation.

<img src="docs/assets/trace-player.png" width="900" alt="TRACE built-in native player: playback speed, danmaku, subtitles, volume, and fullscreen controls">

| | |
| :-- | :-- |
| **Protect saved copies** | Source deletions and quality downgrades are blocked so your local high-quality copy is never overwritten; edits default to keeping both versions |
| **Delayed quality recheck** | Newly archived items are rechecked within 72 hours to pick up higher-quality encodes automatically; Weibo also supports one-click history backfill |
| **Never locked in** | Every item is stored as ordinary media files plus a self-contained manifest, so the index rebuilds cleanly anytime and deletion never touches your own files |
| **Quiet background tray** | Closing the window hides to the system tray and releases UI memory while downloads, polling, and recordings continue quietly; optional launch at sign-in |

### Concurrent live recording & preview

Record as many Bilibili and Douyin streams simultaneously as you want—either automatically when a followed creator goes live or manually on demand. Drops auto-resume into clean segments, any recording glitch is logged inline on the task card, and clicking **Live Preview** plays straight from the growing local file without opening an extra stream connection.

<img src="docs/assets/trace-tasks-live.png" width="900" alt="TRACE live recording tasks view: concurrent Bilibili and Douyin streams with inline incident details and local live preview">

### Headless server & Android companion

Don't want to leave your desktop running all day, or want to browse your archive from the couch? Pair the desktop app with the optional server and phone companion:

<table>
<tr>
<td valign="top">

**Unattended Linux server (`trace-server`)**

Deploy on a Debian or Ubuntu VPS (amd64 / arm64) to sync your subscriptions and sign-in state from desktop, cache new posts and record livestreams after startup, and upload finished archives to your cloud drive via built-in `rclone` before clearing local disk space—ready for incremental import back to desktop. See the **[Linux VPS Deployment Guide (zh-CN)](cmd/trace-server/deploy/README.md)**.

<br>

**Zero-disk-cache Android companion**

Pair over your LAN or VPN via QR code with your running desktop to browse the unified timeline, view original photos, stream videos (with danmaku, subtitles, and chapters), adjust subscription rules, manage tasks, preview live recordings, or send links from Android's share sheet straight to desktop. The phone never signs in, never contacts platforms directly, and never saves media to phone storage. See the **[Android Companion Guide (zh-CN)](docs/guides/android-companion.md)**.

</td>
<td width="280" align="center" valign="middle">
<img src="docs/assets/trace-mobile.png" width="240" alt="TRACE Android companion home feed: platform filters, subscription avatars, and streaming access to your desktop offline archive">
</td>
</tr>
</table>

```sh
trace-server init --data /var/lib/trace/data --export /srv/trace/export --public-address <VPS>  # Generate pairing code
trace-server upload-test --data /var/lib/trace/data                                             # Verify rclone upload
sudo systemctl enable --now trace-server                                                        # Start background service
```

### Also

- **Read-only "Me" browsing**: Browse your following lists, favorites, bookmarks, likes, and watch history across platforms and cache anything worth keeping in one click.
- **Anti-risk backfill queue**: Full history archiving paces requests per platform, pauses and resumes cleanly across restarts, and stops immediately on rate limits without blind retries or CAPTCHA bypassing.
- **Portable import & export**: Export subscription rules to a single file for backup, or incrementally import archives copied from cloud drives and external disks with conflict merging.
- **Missed-stream hints**: If a followed Bilibili or Douyin creator went live while your PC was off, TRACE highlights potentially missed streams offline on next launch.
- **In progress**: Full online streaming playback, live danmaku recording, multiple accounts per platform, an iOS companion, and additional platforms are still planned—see the [Roadmap & Acceptance Baselines (zh-CN)](docs/delivery/roadmap.md).

## Documentation

| | |
| :-- | :-- |
| **[Quick Start Guide (zh-CN)](docs/guides/quick-start.md)** | Channels, portable mode, four-platform sign-in, subscriptions, and troubleshooting |
| **[Linux VPS Deployment (zh-CN)](cmd/trace-server/deploy/README.md)** | `trace-server` setup, systemd service, firewall, and `rclone` cloud archiving |
| **[Android Companion Guide (zh-CN)](docs/guides/android-companion.md)** | LAN and VPN setup, QR pairing, Windows Firewall, and building the Android app |
| **[Platform Capabilities, CLI & Shortcuts (zh-CN)](docs/reference/site-capabilities.md)** | Supported URLs and limits, plus [CLI & env vars (zh-CN)](docs/reference/cli-and-env.md) and [settings & shortcuts (zh-CN)](docs/reference/settings-and-shortcuts.md) |
| **[Docs Index (zh-CN)](docs/README.md)** | Full index of guides, requirements, and the [Roadmap (zh-CN)](docs/delivery/roadmap.md) |
| **[Architecture & Contributing (zh-CN)](docs/design/architecture.md)** | Developer architecture docs, boundaries, and the [Contributing Guide (zh-CN)](CONTRIBUTING.md) |

## Privacy & Data

TRACE collects and transmits zero telemetry—it talks only to platforms you explicitly use or enable rules for, your own `trace-server`, and paired devices on your LAN. Archived media lives in a `trace` folder inside your Documents directory by default (or beside the app in portable mode). Credentials are encrypted per platform by Windows, media downloads and short-link lookups never send site cookies, logs and error messages are redacted, and connections to your server or phone are encrypted with pinned device certificates. Please report security issues privately via [`SECURITY.md` (zh-CN)](SECURITY.md).

## Community & License

Questions, ideas, or feedback? Join **GitHub Discussions**; collaborators submitting changes can check [`CONTRIBUTING.md` (zh-CN)](CONTRIBUTING.md).

Original source code and documentation are licensed under **[MIT](LICENSE)**; third-party notices live in [`THIRD-PARTY-NOTICES.txt`](THIRD-PARTY-NOTICES.txt).
