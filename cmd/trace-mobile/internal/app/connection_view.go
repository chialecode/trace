package app

import (
	"fmt"

	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionclient"
	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
)

const githubReleasesURL = "https://github.com/release-owner/trace/releases"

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

	ui.Column(c).
		Fill().
		Gradient(theme.ColorCanvasTop, theme.ColorCanvas, 165).
		Padding(28, 22).
		Justify(ui.Center).
		AlignItems(ui.Center).
		Children(func() {
			ui.Column(c).
				FillWidth().
				MaxWidth(420).
				Gap(18).
				AlignItems(ui.Center).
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
									if theme.PrimaryPillButton(c, "打开下载页", "打开下载页").FillWidth().Clicked() {
										_ = a.OpenExternal(githubReleasesURL)
									}
								}
							}
						})
					}
				})
		})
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
