// Package computer implements the 我的电脑 tab for TRACE mobile (FR-MOB-017, FR-MOB-031, ui.md §3.12).
package computer

import (
	"fmt"
	"strings"

	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionclient"
	"github.com/egoist/mygo/ui"
)

// Page implements pagekit.TabPage for 我的电脑.
type Page struct {
	confirmUnpair bool
	viewport      ui.Handle
	content       ui.Handle
	offset        float32
	lastFocus     uint64
}

// New returns the 我的电脑 tab page.
func New() *Page { return &Page{} }

func (p *Page) ID() pagekit.TabID { return pagekit.TabComputer }
func (p *Page) Title() string     { return "我的电脑" }

func (p *Page) OnConnected(pagekit.Host)                         { p.confirmUnpair = false }
func (p *Page) OnEvent(pagekit.Host, companionclient.EventFrame) {}

func (p *Page) OnDisconnected() {
	p.confirmUnpair = false
	p.offset = 0
}

// MyGo delivers both finger deltas and fling steps as InputScroll. Clip and
// move one column so Android cannot stretch the cards or accumulate travel
// past either end. Returning false at rest also stops a fling at the edge.
func (p *Page) scrollViewport(c *ui.Context) ui.Element {
	limit := func() float32 {
		return max(0, p.content.Bounds(c).H-p.viewport.Bounds(c).H)
	}
	switch {
	case c.Shortcut(0, ui.KeyHome):
		p.offset = 0
	case c.Shortcut(0, ui.KeyEnd):
		p.offset = limit()
	case c.Shortcut(0, ui.KeyPageDown):
		p.offset += p.viewport.Bounds(c).H - theme.FloatingTabBarClearance
	case c.Shortcut(0, ui.KeyPageUp):
		p.offset -= p.viewport.Bounds(c).H - theme.FloatingTabBarClearance
	case c.Shortcut(0, ui.KeyUp):
		p.offset -= 40
	case c.Shortcut(0, ui.KeyDown):
		p.offset += 40
	}
	p.offset = min(max(0, p.offset), limit())
	view := ui.Column(c).Fill().Clip().Bind(&p.viewport)
	return view.HandleInput(func(ev ui.InputEvent) bool {
		if ev.Kind != ui.InputScroll || ev.DY == 0 {
			return false
		}
		prev := p.offset
		p.offset = min(max(0, prev+ev.DY), limit())
		return prev != p.offset
	})
}

// Reveal newly keyboard-focused controls above the floating navigation bar.
// A subsequent manual scroll must be able to move away from the same focus.
func (p *Page) clicked(c *ui.Context, button ui.Element) bool {
	if button.FocusVisible() && button.ID() != p.lastFocus {
		p.lastFocus = button.ID()
		view, b := p.viewport.Bounds(c), button.Bounds()
		top, bottom := view.Y+6, view.Y+view.H-theme.FloatingTabBarClearance-6
		if b.Y < top {
			p.offset = max(0, p.offset+b.Y-top)
		} else if b.Y+b.H > bottom {
			p.offset += b.Y + b.H - bottom
		}
	}
	return button.Clicked()
}

func (p *Page) View(c *ui.Context, h pagekit.Host) {
	r := h.Router()
	snap := h.Desktop()

	ui.Column(c).Fill().Background(theme.ColorCanvas).Children(func() {
		theme.GlassTopBar(c, theme.GlassTopBarOptions{
			Title: p.Title(),
		})
		r.View(c, func(route *ui.Route) {
			route.Title(p.Title())
			p.scrollViewport(c).Children(func() {
				if !p.content.FocusWithin(c) {
					p.lastFocus = 0
				}
				column := ui.Column(c).Bind(&p.content).FillWidth().Shrink(0)
				column.Padding(14, 16, theme.FloatingTabBarClearance+16, 16).Gap(16).ClipX().Children(func() {
					// Hero online computer status card
					computerCard(c).Padding(16, 16).Gap(12).Children(func() {
						ui.Row(c).FillWidth().Gap(14).AlignItems(ui.Center).ClipX().Children(func() {
							ui.Box(c).
								Size(52, 52).
								Radius(16).
								Background(theme.ColorAccentBg).
								Center().
								Shrink(0).
								Children(func() {
									theme.DrawIcon(c, "computer", 26, theme.ColorAccent, 1.9)
								})
							ui.Column(c).Grow(1).Basis(0).Gap(4).ClipX().Children(func() {
								ui.Text(c, firstNonEmpty(snap.ComputerName, "未命名电脑")).
									FontSize(17).FontWeight(700).TextColor(theme.ColorTextMain).SingleLine()
								ui.Row(c).AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
									if h.ConnState() != pagekit.ConnConnected {
										ui.Text(c, "离线").FontSize(11).TextColor(theme.ColorWarnText)
										return
									}
									ui.Row(c).Padding(2, 8).Radius(999).Background(theme.ColorSuccessBg).AlignItems(ui.Center).Gap(5).Shrink(0).Children(func() {
										ui.Box(c).Size(6, 6).Radius(3).Background(theme.ColorDotGreen)
										ui.Text(c, "已连接").FontSize(11).FontWeight(600).TextColor(theme.ColorSuccessText).SingleLine()
									})
									if snap.CurrentAddr != "" {
										ui.Text(c, snap.CurrentAddr).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine().Shrink(1)
									}
								})
							})
						})
					})

					// Computer details card
					renderSectionCard(c, "电脑端信息", func() {
						renderKVRow(c, "电脑名称", firstNonEmpty(snap.ComputerName, "未命名电脑"))
						theme.GlassInsetDivider(c)
						verText := firstNonEmpty(snap.Version, "未知")
						if snap.ChannelLabel != "" {
							verText = fmt.Sprintf("%s（%s）", verText, snap.ChannelLabel)
						}
						renderKVRow(c, "TRACE 版本与通道", verText)
						theme.GlassInsetDivider(c)
						renderKVRow(c, "运行时长", firstNonEmpty(snap.UptimeText, "—"))
						theme.GlassInsetDivider(c)
						renderKVRow(c, "当前连接地址", firstNonEmpty(snap.CurrentAddr, "—"))
						theme.GlassInsetDivider(c)
						renderKVRow(c, "缓存位置剩余空间", formatDiskSpace(snap.DiskFree, snap.DiskTotal))
						if snap.MDNSActive || snap.PreventSleep {
							if snap.MDNSActive {
								theme.GlassInsetDivider(c)
								renderKVRow(c, "局域网自动发现", "已启用")
							}
							if snap.PreventSleep {
								theme.GlassInsetDivider(c)
								renderKVRow(c, "连接时防电脑睡眠", "已开启（电脑端设置）")
							}
						}
					})

					// Mobile app version & LAN update card (DEC-110, ui.md §3.12)
					if uh, ok := h.(pagekit.AppUpdateHost); ok {
						renderSectionCard(c, "手机端应用与更新", func() {
							p.renderAppUpdateCard(c, uh)
						})
					}

					// Read-only site login statuses (FR-MOB-017 / FR-MOB-025)
					renderSectionCard(c, "站点登录状态（仅电脑端管理）", func() {
						sites := snap.Sites
						if len(sites) == 0 {
							sites = defaultSiteList()
						}
						for i, s := range sites {
							if i > 0 {
								theme.GlassInsetDivider(c)
							}
							renderSiteStatusRow(c, s)
						}
					})

					// Unpair action at bottom (ui.md §3.12)
					ui.Column(c).FillWidth().Padding(4, 0, 0, 0).Gap(10).Children(func() {
						if !p.confirmUnpair {
							if p.clicked(c, theme.DangerOutlinePillButton(c, "解除配对", "解除配对").FillWidth()) {
								p.confirmUnpair = true
							}
						} else {
							ui.Column(c).
								FillWidth().
								Padding(16, 16).
								Gap(12).
								Radius(theme.CardRadius).
								Background(ui.RGB(255, 246, 247)).
								Border(1, theme.ColorErrorBorder).
								Children(func() {
									ui.Text(c, "解除后将清除本机保存的配对记录与令牌，之后需要重新扫码连接。").
										FontSize(13).
										LineHeight(theme.LineHeightCompact).
										TextColor(theme.ColorError)
									ui.Row(c).FillWidth().Gap(10).Children(func() {
										if p.clicked(c, theme.SecondaryPillButton(c, "取消", "取消解除配对").Grow(1).Basis(0)) {
											p.confirmUnpair = false
										}
										if p.clicked(c, theme.DangerOutlinePillButton(c, "确认解除", "确认解除配对").Grow(1).Basis(0)) {
											p.confirmUnpair = false
											h.Unpair()
										}
									})
								})
						}
					})
				})
				column.Translate(0, -p.offset)
			})
		}).Grow(1).Basis(0).FillWidth()
	})
}

// Keep scrolling surfaces opaque and avoid re-blurring large card shadows.
func computerCard(c *ui.Context) ui.Element {
	return ui.Column(c).FillWidth().Radius(theme.CardRadius).Background(theme.ColorBgMain).ClipX()
}

func (p *Page) renderAppUpdateCard(c *ui.Context, uh pagekit.AppUpdateHost) {
	u := uh.AppUpdateSnapshot()

	curVer := firstNonEmpty(u.InstalledVersion, "未知")
	if u.ChannelLabel != "" {
		curVer = fmt.Sprintf("%s（%s）", curVer, u.ChannelLabel)
	}
	renderKVRow(c, "当前版本", curVer)
	if u.InstalledVersionCode > 0 {
		theme.GlassInsetDivider(c)
		renderKVRow(c, "版本代码", fmt.Sprintf("%d", u.InstalledVersionCode))
	}

	theme.GlassInsetDivider(c)

	ui.Column(c).FillWidth().Padding(14, 16).Gap(10).ClipX().Children(func() {
		switch u.State {
		case pagekit.UpdateChecking:
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				ui.Box(c).Size(8, 8).Radius(4).Background(theme.ColorAccent).Shrink(0)
				ui.Text(c, "正在检查电脑端更新…").FontSize(13.5).FontWeight(500).TextColor(theme.ColorTextMuted).SingleLine().Grow(1).Shrink(1)
			})

		case pagekit.UpdateAvailable:
			verLabel := pagekit.DisplayVersion(u.Remote.VersionName)
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Grow(1).Shrink(1).ClipX().Children(func() {
					if u.Compatible {
						ui.Box(c).Padding(2, 8).Radius(999).Background(theme.ColorAccentBg).Shrink(0).Children(func() {
							ui.Text(c, "发现新版本").FontSize(11).FontWeight(600).TextColor(theme.ColorAccent).SingleLine()
						})
					} else {
						ui.Box(c).Padding(2, 8).Radius(999).Background(theme.ColorWarnBg).Shrink(0).Children(func() {
							ui.Text(c, "不兼容").FontSize(11).FontWeight(600).TextColor(theme.ColorWarnText).SingleLine()
						})
					}
					ui.Text(c, verLabel).FontSize(14).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine().Grow(1).Shrink(1)
				})
				if u.Remote.VersionCode > 0 {
					ui.Text(c, fmt.Sprintf("#%d", u.Remote.VersionCode)).FontSize(12).TextColor(theme.ColorTextFaint).SingleLine().Shrink(0)
				}
			})

			var meta []string
			if u.Remote.SizeBytes > 0 {
				meta = append(meta, formatBytes(uint64(u.Remote.SizeBytes)))
			}
			if len(u.Remote.ABIs) > 0 {
				meta = append(meta, strings.Join(u.Remote.ABIs, " / "))
			}
			if len(meta) > 0 {
				ui.Text(c, strings.Join(meta, " · ")).FontSize(12.5).TextColor(theme.ColorTextMuted).SingleLine()
			}
			if notes := strings.TrimSpace(u.Remote.Notes); notes != "" {
				ui.Text(c, notes).FontSize(12.5).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorTextMuted).MaxLines(3)
			}

			if !u.Compatible {
				reason := firstNonEmpty(u.IncompatReason, "该安装包与当前手机不兼容，无法覆盖安装")
				ui.Row(c).
					FillWidth().
					Padding(10, 12).
					Radius(theme.InnerRadius).
					Background(theme.ColorWarnBg).
					Border(1, theme.ColorWarnBorder).
					AlignItems(ui.Center).
					Gap(8).
					ClipX().
					Children(func() {
						theme.DrawIcon(c, "alert-circle", 16, theme.ColorWarnText, 1.9)
						ui.Text(c, reason).FontSize(12.5).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorWarnText).Grow(1).Shrink(1)
					})
				if p.clicked(c, theme.SecondaryPillButton(c, "重新检查", "检查手机端更新").FillWidth()) {
					uh.CheckAppUpdate(true)
				}
			} else {
				btnText := "下载并安装更新"
				btnLabel := "下载并安装更新"
				if u.HasPartial || u.PausedByCancel {
					btnText = "继续下载"
					btnLabel = "继续下载更新"
					hint := "已暂停下载，点击继续断点续传"
					if u.DownloadedBytes > 0 && u.TotalBytes > 0 {
						hint = fmt.Sprintf("已保留断点缓存（%s / %s），点击继续续传", formatBytes(uint64(u.DownloadedBytes)), formatBytes(uint64(u.TotalBytes)))
					}
					ui.Text(c, hint).FontSize(12).TextColor(theme.ColorTextMuted).LineHeight(theme.LineHeightCompact)
				}
				if p.clicked(c, theme.PrimaryPillButton(c, btnText, btnLabel).FillWidth()) {
					uh.StartAppUpdateDownload()
				}
			}

		case pagekit.UpdateDownloading:
			verLabel := pagekit.DisplayVersion(u.Remote.VersionName)
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Text(c, fmt.Sprintf("正在下载 %s", verLabel)).FontSize(13.5).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine().Grow(1).Shrink(1)
				ui.Text(c, fmt.Sprintf("%.0f%%", u.Progress*100)).FontSize(12.5).FontWeight(600).TextColor(theme.ColorAccent).SingleLine().Shrink(0)
			})
			renderProgressBar(c, u.Progress)
			var stats []string
			if u.TotalBytes > 0 {
				stats = append(stats, fmt.Sprintf("%s / %s", formatBytes(uint64(u.DownloadedBytes)), formatBytes(uint64(u.TotalBytes))))
			} else if u.DownloadedBytes > 0 {
				stats = append(stats, formatBytes(uint64(u.DownloadedBytes)))
			}
			if u.SpeedBps > 0 {
				stats = append(stats, formatSpeed(u.SpeedBps))
			}
			if len(stats) > 0 {
				ui.Text(c, strings.Join(stats, " · ")).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine()
			}
			if p.clicked(c, theme.SecondaryPillButton(c, "取消", "取消下载更新").FillWidth()) {
				uh.CancelAppUpdateDownload()
			}

		case pagekit.UpdateVerifying:
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				ui.Box(c).Size(8, 8).Radius(4).Background(theme.ColorAccent).Shrink(0)
				ui.Text(c, "正在校验安装包完整性与签名…").FontSize(13.5).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine().Grow(1).Shrink(1)
			})
			ui.Text(c, "正在核验 SHA-256 摘要与签名证书，请稍候。").FontSize(12).TextColor(theme.ColorTextMuted).LineHeight(theme.LineHeightCompact)

		case pagekit.UpdateNeedPermission:
			ui.Row(c).
				FillWidth().
				Padding(10, 12).
				Radius(theme.InnerRadius).
				Background(theme.ColorWarnBg).
				Border(1, theme.ColorWarnBorder).
				AlignItems(ui.Center).
				Gap(8).
				ClipX().
				Children(func() {
					theme.DrawIcon(c, "alert-circle", 16, theme.ColorWarnText, 1.9)
					ui.Text(c, "安装包已就绪，请先开启“允许安装未知应用”权限；开启后返回 TRACE 将自动继续安装。").
						FontSize(12.5).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorWarnText).Grow(1).Shrink(1)
				})
			if p.clicked(c, theme.PrimaryPillButton(c, "前往系统设置", "前往开启未知来源安装权限").FillWidth()) {
				uh.OpenUnknownSourcesSettings()
			}
			if p.clicked(c, theme.SecondaryPillButton(c, "我已开启，立即安装", "复查权限并安装更新").FillWidth()) {
				uh.InstallDownloadedUpdate()
			}

		case pagekit.UpdateReadyToInstall:
			verLabel := pagekit.DisplayVersion(u.Remote.VersionName)
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				ui.Box(c).Padding(2, 8).Radius(999).Background(theme.ColorSuccessBg).Border(1, theme.ColorSuccessBorder).Shrink(0).Children(func() {
					ui.Text(c, "已校验就绪").FontSize(11).FontWeight(600).TextColor(theme.ColorSuccessText).SingleLine()
				})
				ui.Text(c, verLabel).FontSize(14).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine().Grow(1).Shrink(1)
			})
			if p.clicked(c, theme.PrimaryPillButton(c, "立即安装", "安装手机端更新").FillWidth()) {
				uh.InstallDownloadedUpdate()
			}

		case pagekit.UpdateError:
			ui.Row(c).
				FillWidth().
				Padding(10, 12).
				Radius(theme.InnerRadius).
				Background(theme.ColorErrorBg).
				Border(1, theme.ColorErrorBorder).
				AlignItems(ui.Center).
				Gap(8).
				ClipX().
				Children(func() {
					theme.DrawIcon(c, "alert-circle", 16, theme.ColorError, 1.9)
					ui.Text(c, firstNonEmpty(u.ErrorMessage, "更新失败，请重试")).
						FontSize(12.5).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorError).Grow(1).Shrink(1)
				})
			if u.HasPartial {
				ui.Text(c, "已保留未完成断点，点击重试将自动断点续传。").FontSize(12).TextColor(theme.ColorTextMuted)
			}
			ui.Row(c).FillWidth().Gap(10).Children(func() {
				if p.clicked(c, theme.PrimaryPillButton(c, "重试", "重试手机端更新").Grow(1).Basis(0)) {
					uh.RetryAppUpdate()
				}
				if p.clicked(c, theme.SecondaryPillButton(c, "检查更新", "检查手机端更新").Grow(1).Basis(0)) {
					uh.CheckAppUpdate(true)
				}
			})

		default: // UpdateUpToDate
			statusText := "连接电脑后可检查局域网更新"
			dotCol := theme.ColorTextFaint
			if u.Checked {
				if !u.Remote.Available {
					statusText = "电脑端暂未提供手机端安装包"
					dotCol = theme.ColorTextFaint
				} else {
					statusText = "当前已是最新版本"
					dotCol = theme.ColorDotGreen
				}
			}
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).ClipX().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(7).Grow(1).Shrink(1).ClipX().Children(func() {
					ui.Box(c).Size(7, 7).Radius(3.5).Background(dotCol).Shrink(0)
					ui.Text(c, statusText).FontSize(13).TextColor(theme.ColorTextMuted).SingleLine().Grow(1).Shrink(1)
				})
				btn := ui.ButtonBase(c).Label("检查手机端更新").MinHeight(44).
					Padding(6, 13).Radius(999).Background(theme.ColorAccentBg).Center().Shrink(0)
				if btn.Pressed() {
					btn.Background(theme.ColorAccent.Alpha(0.20))
				}
				btn.Children(func() {
					ui.Text(c, "检查更新").FontSize(12.5).FontWeight(600).TextColor(theme.ColorAccent).SingleLine()
				})
				if p.clicked(c, btn) {
					uh.CheckAppUpdate(true)
				}
			})
		}
	})
}

func renderProgressBar(c *ui.Context, progress float64) {
	ui.Box(c).FillWidth().Height(6).Radius(3).Background(theme.ColorBorder).Clip().Draw(func(painter *ui.Painter, r ui.Rect) {
		frac := float32(progress)
		if frac < 0 {
			frac = 0
		}
		if frac > 1 {
			frac = 1
		}
		if frac > 0 {
			painter.Fill(ui.Rect{X: r.X, Y: r.Y, W: r.W * frac, H: r.H}, theme.ColorAccent, 3)
		}
	})
}

func renderSectionCard(c *ui.Context, title string, content func()) {
	ui.Column(c).FillWidth().Gap(8).Children(func() {
		theme.GlassSectionTitle(c, title)
		computerCard(c).Children(content)
	})
}

func renderKVRow(c *ui.Context, key, val string) {
	valSize := float32(14)
	if len(val) > 22 {
		valSize = 13
	}
	ui.Row(c).
		FillWidth().
		Padding(13, 16).
		Gap(10).
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		ClipX().
		Children(func() {
			ui.Text(c, key).FontSize(14).TextColor(theme.ColorTextMuted).Shrink(0)
			ui.Text(c, val).FontSize(valSize).FontWeight(500).TextColor(theme.ColorTextMain).TextAlign(ui.End).SingleLine().Grow(1).Basis(0).Shrink(1)
		})
}

func renderSiteStatusRow(c *ui.Context, s pagekit.SiteAuthStatus) {
	label := s.Label
	if label == "" {
		label = siteDisplayLabel(s.Site)
	}
	statusText, dotColor, pillBg, pillFg := formatSiteState(s.State, s.Nickname)
	ui.Row(c).
		FillWidth().
		Padding(13, 16).
		Gap(10).
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		ClipX().
		Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(9).Shrink(0).Children(func() {
				ui.Box(c).Size(8, 8).Radius(4).Background(dotColor)
				ui.Text(c, label).FontSize(14).FontWeight(600).TextColor(theme.ColorTextMain)
			})
			if pillBg.A > 0 {
				ui.Box(c).Padding(3, 10).Radius(999).Background(pillBg).Shrink(1).ClipX().Children(func() {
					ui.Text(c, statusText).FontSize(12).FontWeight(600).TextColor(pillFg).SingleLine()
				})
			} else {
				ui.Text(c, statusText).FontSize(13).TextColor(pillFg).TextAlign(ui.End).Grow(1).Shrink(1)
			}
		})
}

func formatSiteState(state, nickname string) (text string, dot, pillBg, pillFg ui.Color) {
	switch strings.ToLower(strings.TrimSpace(state)) {
	case "logged_in", "valid":
		if nickname != "" {
			return "已登录 · " + nickname, theme.ColorDotGreen, theme.ColorSuccessBg, theme.ColorSuccessText
		}
		return "已登录", theme.ColorDotGreen, theme.ColorSuccessBg, theme.ColorSuccessText
	case "expired", "resync":
		if nickname != "" {
			return "已失效 · " + nickname, theme.ColorDotYellow, theme.ColorWarnBg, theme.ColorWarnText
		}
		return "已失效", theme.ColorDotYellow, theme.ColorWarnBg, theme.ColorWarnText
	case "unknown":
		return "无法确认", theme.ColorTextFaint, ui.Color{}, theme.ColorTextMuted
	default:
		return "未登录", theme.ColorTextFaint, ui.Color{}, theme.ColorTextMuted
	}
}

func siteDisplayLabel(site string) string {
	switch strings.ToLower(strings.TrimSpace(site)) {
	case "bilibili":
		return "B 站"
	case "douyin":
		return "抖音"
	case "weibo":
		return "微博"
	case "x":
		return "X"
	default:
		return site
	}
}

func defaultSiteList() []pagekit.SiteAuthStatus {
	return []pagekit.SiteAuthStatus{
		{Site: "bilibili", Label: "B 站", State: "logged_out"},
		{Site: "douyin", Label: "抖音", State: "logged_out"},
		{Site: "weibo", Label: "微博", State: "logged_out"},
		{Site: "x", Label: "X", State: "logged_out"},
	}
}

func formatDiskSpace(free, total uint64) string {
	if free == 0 && total == 0 {
		return "—"
	}
	if total == 0 {
		return "可用 " + formatBytes(free)
	}
	return fmt.Sprintf("%s / %s 可用", formatBytes(free), formatBytes(total))
}

func formatBytes(n uint64) string {
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
		tb = 1024 * gb
	)
	switch {
	case n >= tb:
		return fmt.Sprintf("%.1f TB", float64(n)/float64(tb))
	case n >= gb:
		return fmt.Sprintf("%.1f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.1f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func formatSpeed(bps int64) string {
	if bps <= 0 {
		return ""
	}
	return formatBytes(uint64(bps)) + "/s"
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
