package app

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionclient"
)

var githubReleasesURL string // Set by the publisher at build time.

// renderConnectionGate renders the full-screen connection status/error page
// covering every reason in docs/design/mobile.md §8. No stale content is shown.
func (a *App) renderConnectionGate(c *ui.Context) {
	rec, hasPairing := a.store.LoadPairing()
	computerName := rec.Name
	if computerName == "" {
		computerName = "我的电脑"
	}
	connState, tryingAddr, lastErr := a.snapshotGateError()
	isErrVisual := connState == pagekit.ConnError && lastErr != nil && lastErr.Kind != companionclient.KindDesktopLoggedOut
	isMobileProtoMismatch := connState == pagekit.ConnError && lastErr != nil &&
		lastErr.Kind == companionclient.KindProtocolMismatch &&
		(lastErr.UpdateSide == "mobile" || lastErr.UpdateSide == "")

	theme.Scroll(c).Fill().Gradient(theme.ColorCanvasTop, theme.ColorCanvas, 165).Children(func() {
		ui.Column(c).
			FillWidth().
			Padding(28, 22).
			Justify(ui.Center).
			AlignItems(ui.Center).
			Children(func() {
				ui.Column(c).
					FillWidth().
					MaxWidth(420).
					Gap(18).
					AlignItems(ui.Center).
					ClipX().
					Children(func() {
						// Elevated Liquid Glass hero emblem
						iconTint := ui.RGBA(255, 255, 255, 0.78)
						iconCol := theme.ColorAccent
						shadowCol := theme.ColorAccent.Alpha(0.16)
						if isErrVisual {
							iconTint = ui.RGBA(255, 245, 246, 0.84)
							iconCol = theme.ColorError
							shadowCol = theme.ColorError.Alpha(0.14)
						}
						ui.Box(c).
							Size(76, 76).
							Radius(24).
							Material(glass.Glass{Style: glass.Regular, Tint: iconTint}).
							Border(1, theme.ColorGlassRim).
							Shadow(0, 10, 26, -4, shadowCol).
							Center().
							Children(func() {
								theme.DrawIcon(c, "computer", 34, iconCol, 1.9)
							})

						if hasPairing {
							ui.Text(c, computerName).FontSize(22).FontWeight(700).TextColor(theme.ColorTextMain).TextAlign(ui.Center)
						}

						a.renderPendingShareBanner(c, false)

						if connState == pagekit.ConnConnecting {
							addr := tryingAddr
							if addr == "" && len(rec.Addrs) > 0 {
								addr = rec.Addrs[0]
							}
							msg := "正在连接电脑…"
							if addr != "" {
								msg = fmt.Sprintf("正在连接 %s…", addr)
							}
							theme.GlassCard(c).
								Padding(16, 18).
								Gap(14).
								AlignItems(ui.Center).
								Children(func() {
									ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
										ui.Box(c).Size(8, 8).Radius(4).Background(theme.ColorAccent)
										ui.Text(c, msg).
											FontSize(14).
											FontWeight(500).
											LineHeight(theme.LineHeightBody).
											TextColor(theme.ColorTextMuted).
											TextAlign(ui.Center)
									})
									if theme.SecondaryPillButton(c, "取消", "取消连接").MinWidth(156).Clicked() {
										a.cancelConnect()
									}
								})
							return
						}

						// Error state (every reason in design §8)
						errMsg := "无法连接到电脑"
						var actions []companionclient.ErrorAction
						if lastErr != nil {
							errMsg = lastErr.UserMessage()
							actions = lastErr.Actions()
						} else {
							actions = []companionclient.ErrorAction{companionclient.ActionRetry, companionclient.ActionRescan}
						}

						ui.Column(c).
							FillWidth().
							Padding(18, 18).
							Radius(theme.CardRadius).
							Material(glass.Glass{Style: glass.Regular, Tint: ui.RGBA(255, 246, 247, 0.86)}).
							Border(1, theme.ColorErrorBorder).
							Shadow(0, 6, 20, -4, ui.RGBA(196, 24, 46, 0.10)).
							Gap(10).
							AlignItems(ui.Center).
							Children(func() {
								ui.Box(c).Size(36, 36).Radius(18).Background(theme.ColorErrorBg).Center().Children(func() {
									theme.DrawIcon(c, "alert-circle", 20, theme.ColorError, 1.9)
								})
								ui.Text(c, errMsg).
									FontSize(14).
									FontWeight(500).
									LineHeight(theme.LineHeightBody).
									TextColor(theme.ColorError).
									TextAlign(ui.Center)
							})

						// Protocol mismatch mobile self-rescue flow (DEC-110):
						// Embed full desktop APK download/verify/install card directly on the gate.
						hasDesktopRescue := false
						if isMobileProtoMismatch {
							updSnap := a.AppUpdateSnapshot()
							hasDesktopRescue = a.renderProtocolRescueCard(c, updSnap)
						}

						if len(actions) > 0 {
							ui.Column(c).FillWidth().Gap(10).Padding(4, 0, 0, 0).Children(func() {
								for _, act := range actions {
									switch act {
									case companionclient.ActionRetry:
										if theme.PrimaryPillButton(c, "重试", "重试连接").FillWidth().Clicked() {
											a.RetryNow()
										}
									case companionclient.ActionRescan:
										btn := func() ui.Element {
											if len(actions) == 1 {
												return theme.PrimaryPillButton(c, "重新扫码", "重新扫码")
											}
											return theme.SecondaryPillButton(c, "重新扫码", "重新扫码")
										}()
										if btn.FillWidth().Clicked() {
											a.StartRescan()
										}
									case companionclient.ActionOpenDownload:
										if githubReleasesURL == "" {
											continue
										}
										if hasDesktopRescue {
											if theme.SecondaryPillButton(c, "打开下载页", "打开下载页").FillWidth().Clicked() {
												_ = a.OpenExternal(githubReleasesURL)
											}
										} else {
											if theme.PrimaryPillButton(c, "打开下载页", "打开下载页").FillWidth().Clicked() {
												_ = a.OpenExternal(githubReleasesURL)
											}
										}
									}
								}
							})
						}
					})
			})
	})
}

// renderProtocolRescueCard renders the embedded LAN self-rescue update card on
// the protocol_mismatch gate. Returns true when an active/compatible desktop
// update CTA is presented so the fallback external download button can demote
// to secondary styling.
func (a *App) renderProtocolRescueCard(c *ui.Context, u pagekit.AppUpdateSnapshot) bool {
	switch u.State {
	case pagekit.UpdateChecking:
		theme.GlassCard(c).Padding(16, 16).Gap(8).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				ui.Box(c).Size(8, 8).Radius(4).Background(theme.ColorAccent).Shrink(0)
				ui.Text(c, "正在检查电脑端是否有兼容的新版安装包…").
					FontSize(13.5).FontWeight(500).TextColor(theme.ColorTextMuted).LineHeight(theme.LineHeightCompact).Grow(1).Shrink(1)
			})
		})
		return false

	case pagekit.UpdateAvailable:
		verLabel := pagekit.DisplayVersion(u.Remote.VersionName)
		theme.GlassCard(c).Padding(16, 16).Gap(10).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Text(c, "从电脑直接更新手机端").FontSize(14).FontWeight(700).TextColor(theme.ColorTextMain).SingleLine().Grow(1).Shrink(1)
				ui.Box(c).Padding(2, 8).Radius(999).Background(theme.ColorAccentBg).Shrink(0).Children(func() {
					ui.Text(c, verLabel).FontSize(11.5).FontWeight(600).TextColor(theme.ColorAccent).SingleLine()
				})
			})
			var meta []string
			if u.Remote.SizeBytes > 0 {
				meta = append(meta, formatUpdateBytes(u.Remote.SizeBytes))
			}
			if len(u.Remote.ABIs) > 0 {
				meta = append(meta, strings.Join(u.Remote.ABIs, " / "))
			}
			if len(meta) > 0 {
				ui.Text(c, strings.Join(meta, " · ")).FontSize(12.5).TextColor(theme.ColorTextMuted).SingleLine()
			}
			if !u.Compatible {
				reason := strings.TrimSpace(u.IncompatReason)
				if reason == "" {
					reason = "电脑端安装包与当前手机不兼容，无法覆盖安装"
				}
				ui.Row(c).FillWidth().Padding(10, 12).Radius(theme.InnerRadius).Background(theme.ColorWarnBg).Border(1, theme.ColorWarnBorder).AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
					theme.DrawIcon(c, "alert-circle", 16, theme.ColorWarnText, 1.9)
					ui.Text(c, reason).FontSize(12.5).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorWarnText).Grow(1).Shrink(1)
				})
				if theme.SecondaryPillButton(c, "重新检查电脑端安装包", "重新检查电脑端安装包").FillWidth().Clicked() {
					a.CheckAppUpdate(true)
				}
				return
			}
			btnText := "从电脑下载并安装更新"
			btnLabel := "从电脑下载并安装更新"
			if u.HasPartial || u.PausedByCancel {
				btnText = "继续下载更新"
				btnLabel = "继续下载更新"
				ui.Text(c, "已保留未完成断点，点击继续断点续传。").FontSize(12).TextColor(theme.ColorTextMuted)
			}
			if theme.PrimaryPillButton(c, btnText, btnLabel).FillWidth().Clicked() {
				a.StartAppUpdateDownload()
			}
		})
		return u.Compatible

	case pagekit.UpdateDownloading:
		verLabel := pagekit.DisplayVersion(u.Remote.VersionName)
		theme.GlassCard(c).Padding(16, 16).Gap(10).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Text(c, fmt.Sprintf("正在下载 %s", verLabel)).FontSize(14).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine().Grow(1).Shrink(1)
				ui.Text(c, fmt.Sprintf("%.0f%%", u.Progress*100)).FontSize(12.5).FontWeight(600).TextColor(theme.ColorAccent).SingleLine().Shrink(0)
			})
			ui.Box(c).FillWidth().Height(6).Radius(3).Background(theme.ColorBorder).Clip().Draw(func(painter *ui.Painter, r ui.Rect) {
				frac := float32(u.Progress)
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
			var stats []string
			if u.TotalBytes > 0 {
				stats = append(stats, fmt.Sprintf("%s / %s", formatUpdateBytes(u.DownloadedBytes), formatUpdateBytes(u.TotalBytes)))
			}
			if u.SpeedBps > 0 {
				stats = append(stats, formatUpdateBytes(u.SpeedBps)+"/s")
			}
			if len(stats) > 0 {
				ui.Text(c, strings.Join(stats, " · ")).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine()
			}
			if theme.SecondaryPillButton(c, "取消", "取消下载更新").FillWidth().Clicked() {
				a.CancelAppUpdateDownload()
			}
		})
		return true

	case pagekit.UpdateVerifying:
		theme.GlassCard(c).Padding(16, 16).Gap(8).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				ui.Box(c).Size(8, 8).Radius(4).Background(theme.ColorAccent).Shrink(0)
				ui.Text(c, "正在校验安装包完整性与签名…").FontSize(13.5).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine().Grow(1).Shrink(1)
			})
		})
		return true

	case pagekit.UpdateNeedPermission:
		theme.GlassCard(c).Padding(16, 16).Gap(10).Children(func() {
			ui.Row(c).FillWidth().Padding(10, 12).Radius(theme.InnerRadius).Background(theme.ColorWarnBg).Border(1, theme.ColorWarnBorder).AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				theme.DrawIcon(c, "alert-circle", 16, theme.ColorWarnText, 1.9)
				ui.Text(c, "安装包已就绪，请先开启“允许安装未知应用”权限；开启后返回 TRACE 将自动继续安装。").
					FontSize(12.5).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorWarnText).Grow(1).Shrink(1)
			})
			if theme.PrimaryPillButton(c, "前往系统设置", "前往开启未知来源安装权限").FillWidth().Clicked() {
				a.OpenUnknownSourcesSettings()
			}
			if theme.SecondaryPillButton(c, "我已开启，立即安装", "复查权限并安装更新").FillWidth().Clicked() {
				a.InstallDownloadedUpdate()
			}
		})
		return true

	case pagekit.UpdateReadyToInstall:
		verLabel := pagekit.DisplayVersion(u.Remote.VersionName)
		theme.GlassCard(c).Padding(16, 16).Gap(10).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				ui.Box(c).Padding(2, 8).Radius(999).Background(theme.ColorSuccessBg).Border(1, theme.ColorSuccessBorder).Shrink(0).Children(func() {
					ui.Text(c, "已校验就绪").FontSize(11).FontWeight(600).TextColor(theme.ColorSuccessText).SingleLine()
				})
				ui.Text(c, verLabel).FontSize(14).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine().Grow(1).Shrink(1)
			})
			if theme.PrimaryPillButton(c, "立即安装", "安装手机端更新").FillWidth().Clicked() {
				a.InstallDownloadedUpdate()
			}
		})
		return true

	case pagekit.UpdateError:
		theme.GlassCard(c).Padding(16, 16).Gap(10).Children(func() {
			msg := strings.TrimSpace(u.ErrorMessage)
			if msg == "" {
				msg = "检查或下载电脑端更新失败"
			}
			ui.Text(c, msg).FontSize(13).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorError)
			if theme.PrimaryPillButton(c, "重试更新", "重试手机端更新").FillWidth().Clicked() {
				a.RetryAppUpdate()
			}
		})
		return true

	default: // UpdateUpToDate
		if u.Checked {
			theme.GlassCard(c).Padding(14, 16).Gap(10).Children(func() {
				ui.Text(c, "电脑端暂未提供可用的新版手机安装包；可在电脑「设置 › 移动端」导入 APK 后点击重新检查。").
					FontSize(12.5).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorTextMuted)
				if theme.SecondaryPillButton(c, "重新检查电脑端安装包", "重新检查电脑端安装包").FillWidth().Clicked() {
					a.CheckAppUpdate(true)
				}
			})
		}
		return false
	}
}

func formatUpdateBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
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

func (a *App) renderPendingShareBanner(c *ui.Context, unpaired bool) {
	pending := a.pendingShareSnapshot()
	if pending == "" {
		return
	}
	preview := pending
	if runes := []rune(preview); len(runes) > 64 {
		preview = string(runes[:64]) + "…"
	}
	title := "已收到分享链接，连接电脑后将自动发送缓存"
	if unpaired {
		title = "已收到分享链接，配对并连接电脑后将自动发送缓存"
	}
	ui.Column(c).
		Label("待发送分享链接提示").
		FillWidth().
		Padding(12, 14).
		Radius(16).
		Material(glass.Glass{Style: glass.Regular, Tint: theme.ColorAccentGlassTint(0.88)}).
		Border(1, theme.ColorAccent.Alpha(0.24)).
		Shadow(0, 4, 14, -2, theme.ColorAccent.Alpha(0.10)).
		Gap(6).
		ClipX().
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
				ui.Text(c, title).FontSize(12).FontWeight(600).LineHeight(theme.LineHeightCompact).TextColor(theme.ColorAccent).MaxLines(2).Grow(1).Shrink(1)
				dismissBtn := ui.ButtonBase(c).Label("取消待发送的分享链接").Padding(5, 10).MinHeight(32).Radius(999).Background(theme.ColorBgMain).Border(1, theme.ColorBorder).Shrink(0).Center()
				dismissBtn.Children(func() {
					ui.Text(c, "取消").FontSize(12).FontWeight(500).TextColor(theme.ColorTextMuted).SingleLine()
				})
				if dismissBtn.Clicked() {
					a.clearPendingShare()
				}
			})
			ui.Text(c, preview).FontSize(12).TextColor(theme.ColorTextMuted).MaxLines(2)
		})
}

func (a *App) renderOfflineBanner(c *ui.Context, reconnecting bool) {
	ui.Box(c).Label("离线提示").FillWidth().Padding(6, 12).Shrink(0).Background(theme.ColorWarnBg).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			ui.Text(c, "无连接").FontSize(12).FontWeight(600).TextColor(theme.ColorWarnText).Grow(1)
			label := "重试"
			if reconnecting {
				label = "重连中…"
			}
			if theme.SecondaryPillButton(c, label, "重试连接").Disabled(reconnecting).Clicked() {
				go a.RetryNow()
			}
		})
	})
}
