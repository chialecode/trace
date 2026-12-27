package ui

import (
	"context"
	"fmt"
	"trace.invalid/trace/internal/appdirs"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/credential"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

// Settings categories rendered in the left sidebar while Settings is open (docs/ui.md §3.7).
var settingsCategories = []struct {
	Key   string
	Icon  string
	Label string
}{
	{"account", "user", "账号"},
	{"download", "download", "缓存与下载"},
	{"quality", "play", "画质与音质"},
	{"rules", "grid", "缓存标签"},
	{"subscription", "refresh", "订阅与直播"},
	{"watchlater", "watchlater", "稍后再看"},
	{"storage", "folder", "存储"},
	{"general", "sliders", "常规"},
	{"network", "link", "网络"},
	{"remote", "upload", "远程"},
	{"mobile", "smartphone", "移动端"},
	{"logs", "logs", "日志"},
	{"update", "refresh", "更新"},
	{"about", "check-circle", "关于"},
}

var (
	concurrencyChoices          = numberChoices("1", "2", "3", "4")
	videoQualityChoices         = []settingChoice{{"best", "能拿到的最高（推荐）"}, {"2160", "不超过 4K"}, {"1080", "不超过 1080P"}, {"720", "不超过 720P"}}
	audioQualityChoices         = []settingChoice{{"best", "能拿到的最高（推荐）"}, {"192k", "192K"}}
	subscriptionIntervalChoices = []settingChoice{{"30", "30 分钟"}, {"60", "1 小时"}, {"120", "2 小时"}, {"360", "6 小时"}}
	liveIntervalChoices         = []settingChoice{{"1", "1 分钟"}, {"3", "3 分钟"}, {"5", "5 分钟"}, {"10", "10 分钟"}}
	liveStagingModeChoices      = []settingChoice{{"auto", "自动（推荐）"}, {"on", "始终启用"}, {"off", "关闭"}}
	closeActionChoices          = []settingChoice{{"tray", "最小化到托盘（推荐）"}, {"quit", "退出"}}
	codecDescriptions           = map[string]string{
		"avc":  "AVC (H.264)",
		"av1":  "AV1",
		"hevc": "HEVC (H.265) · 部分电脑无法在应用内播放",
	}
)

func settingsCategoryLabel(key string) string {
	for _, cat := range settingsCategories {
		if cat.Key == key {
			return cat.Label
		}
	}
	return "设置"
}

func settingChoiceRowDisabled(c *ui.Context, title, note, label string, value *string, options []settingChoice, disabled bool) bool {
	names := make([]string, len(options))
	shown := *value
	for i, o := range options {
		names[i] = o.name
		if o.value == *value {
			shown = o.name
		}
	}
	changed := false
	titleColor := ColorTextMain
	if disabled {
		titleColor = ColorTextMuted
	}
	ui.Row(c).FillWidth().Padding(12, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).ClipX().Children(func() {
		ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
			ui.Text(c, title).FontSize(14).FontWeight(500).TextColor(titleColor).SingleLine()
			if note != "" {
				ui.Text(c, note).FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
			}
		})
		if ui.Select(c, &shown, names).Label(label).Disabled(disabled).Changed() && !disabled {
			for _, o := range options {
				if o.name == shown && o.value != *value {
					*value, changed = o.value, true
				}
			}
		}
	})
	return changed
}

func settingSwitchRowDisabled(c *ui.Context, title, desc, switchLabel string, value *bool, disabled bool) bool {
	changed := false
	titleColor := ColorTextMain
	if disabled {
		titleColor = ColorTextMuted
	}
	ui.Row(c).
		FillWidth().
		Padding(12, 0).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Gap(12).
		ClipX().
		Children(func() {
			ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
				ui.Text(c, title).FontSize(14).FontWeight(500).TextColor(titleColor).SingleLine()
				if desc != "" {
					ui.Text(c, desc).FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
				}
			})
			changed = ui.Switch(c, value).Label(switchLabel).Disabled(disabled).Changed() && !disabled
		})
	return changed
}

// renderSettingsRoute shows the chosen category; the categories themselves
// are the left sidebar while Settings is open (docs/ui.md §3.7).
func (a *App) renderSettingsRoute(c *ui.Context) {
	ui.Scroll(c).Grow(1).FillWidth().ClipX().Children(func() {
		ui.Column(c).FillWidth().Padding(18, 20).Gap(14).ClipX().Children(func() {
			a.renderSettingsCategoryContent(c)
		})
	})
}

// renderSettingsSidebar replaces the main navigation while Settings is open:
// a way back, then one entry per category, each an icon and a name only, as
// the main navigation's entries.
func (a *App) renderSettingsSidebar(c *ui.Context, compact bool) {
	expiredSites := a.expiredAccountSites()
	ui.Column(c).Fill().Padding(max(10, a.titleBar.Height+2), 8, 10, 8).Gap(2).ClipX().Children(func() {
		back := ui.ButtonBase(c).Label("返回").Tooltip("返回").FillWidth().Radius(8).Padding(8, 10).Gap(10).AlignItems(ui.Center)
		if compact {
			back.Justify(ui.Center)
		} else {
			back.Justify(ui.Start)
		}
		if back.Hovered() {
			back.Background(ColorHover)
		}
		back.Children(func() {
			DrawIcon(c, "arrow-left", 18, ColorTextMain, 1.8)
			if !compact {
				ui.Text(c, "设置").FontSize(16).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			}
		})
		if back.Clicked() {
			a.NavigateBack()
		}
		ui.Box(c).Height(8)
		for _, cat := range settingsCategories {
			ct := cat
			active := a.SettingsCategory == ct.Key
			hasExpiredDot := ct.Key == "account" && len(expiredSites) > 0
			var clicked bool
			if compact {
				clicked = panelItem(c, "设置分类："+ct.Label, active, func() {
					col := ColorTextMuted
					if active {
						col = ColorAccent
					}
					ui.Row(c).Grow(1).Justify(ui.Center).AlignItems(ui.Center).Gap(4).Children(func() {
						DrawIcon(c, ct.Icon, 18, col, 1.6)
						if hasExpiredDot {
							ui.Box(c).Label("设置账号失效红点").Tooltip(accountExpiryTooltip(expiredSites)).Size(7, 7).Radius(3.5).Background(ColorDotRed).Shrink(0)
						}
					})
				})
			} else if hasExpiredDot {
				clicked = panelItem(c, "设置分类："+ct.Label, active, func() {
					col := ColorTextMuted
					if active {
						col = ColorAccent
					}
					DrawIcon(c, ct.Icon, 18, col, 1.6)
					panelItemText(c, ct.Label, active)
					ui.Box(c).Label("设置账号失效红点").Tooltip(accountExpiryTooltip(expiredSites)).Size(8, 8).Radius(4).Background(ColorDotRed).Shrink(0)
				})
			} else {
				clicked = panelIconItem(c, ct.Icon, ct.Label, "设置分类："+ct.Label, active)
			}
			if clicked {
				if a.SettingsCategory == "account" && ct.Key != "account" {
					a.clearSettingsPasteState()
				}
				if a.SettingsCategory == "remote" && ct.Key != "remote" {
					a.Remote.CodeInput = ""
					a.Remote.TokenInput = ""
				}
				if a.SettingsCategory == "general" && ct.Key != "general" {
					a.GeneralAutostartError = ""
				}
				a.SettingsCategory = ct.Key
				if ct.Key == "watchlater" || ct.Key == "storage" {
					a.WatchLater.DirInput = strings.TrimSpace(a.DraftSettings.WatchLater.Dir)
					a.WatchLater.DirError = ""
					a.markWatchLaterDirty()
					a.ensureWatchLaterFresh()
				}
			}
		}
	})
}

func (a *App) renderSettingsCategoryContent(c *ui.Context) {
	switch a.SettingsCategory {
	case "rules":
		a.renderCacheRulesSettings(c)
	case "account":
		a.renderAccountSettings(c)
	case "download":
		a.renderDownloadSettings(c)
	case "quality":
		a.renderQualitySettings(c)
	case "subscription":
		a.renderSubscriptionSettings(c)
	case "watchlater":
		a.renderWatchLaterSettings(c)
	case "storage":
		a.renderStorageSettings(c)
	case "general":
		a.renderGeneralSettings(c)
	case "network":
		a.renderNetworkSettings(c)
	case "remote":
		a.renderRemoteSettings(c)
	case "mobile":
		a.renderMobileSettings(c)
	case "logs":
		a.renderLogsSettings(c)
	case "update":
		a.renderUpdateSettings(c)
	case "about":
		a.renderAboutSettings(c)
	}
}

func (a *App) autostartStatusCached() service.AutostartStatus {
	if a.dispatch == nil || a.cachedAutostartAt.IsZero() || time.Since(a.cachedAutostartAt) >= settingsMetaCacheTTL {
		a.cachedAutostart = a.backend.AutostartStatus()
		a.cachedAutostartAt = time.Now()
	}
	return a.cachedAutostart
}

func (a *App) renderGeneralSettings(c *ui.Context) {
	status := a.autostartStatusCached()
	ui.Column(c).FillWidth().Gap(12).ClipX().Children(func() {
		if settingChoiceRow(c, "关闭窗口时", "最小化到托盘时，缓存、定时检查和录制在后台继续，界面占用的内存会释放。", "关闭窗口动作选择", &a.DraftSettings.Window.CloseAction, closeActionChoices) {
			a.DraftSettings.CloseAction = a.DraftSettings.Window.CloseAction
			a.saveSettings()
		}

		displayName := firstNonEmptyStrUI(status.DisplayName, "TRACE")
		desc := "登录 Windows 时在系统托盘静默启动 " + displayName + "，仅作用于当前版本，不影响其他通道。"
		if !status.Supported && strings.TrimSpace(status.Reason) != "" {
			desc = status.Reason
		}
		disabled := !status.Supported && !a.DraftSettings.Window.AutoStart
		autoStart := a.DraftSettings.Window.AutoStart
		if settingSwitchRowDisabled(c, "开机自动启动（默认最小化到托盘）", desc, "开机自动启动开关", &autoStart, disabled) {
			a.toggleAutostart(autoStart)
		}
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			ui.Text(c, "拖动左侧导航图标可调整顺序").FontSize(13).TextColor(ColorTextMuted).Grow(1).Shrink(1)
			if OutlinePillButton(c, "恢复默认顺序", "恢复导航默认顺序").Clicked() {
				a.saveNavOrder(nil)
			}
		})
		if strings.TrimSpace(a.GeneralAutostartError) != "" {
			ui.Box(c).Label("开机自动启动错误").FillWidth().Children(func() {
				ui.Text(c, a.GeneralAutostartError).
					FontSize(12).
					TextColor(ColorError).
					MaxLines(2)
			})
		}
	})
}

func (a *App) toggleAutostart(enable bool) {
	prev := a.DraftSettings.Window.AutoStart
	next := a.DraftSettings
	next.Window.AutoStart = enable
	updated, err := a.backend.UpdateSettings(next)
	a.cachedAutostartAt = time.Time{}
	if err != nil {
		a.DraftSettings.Window.AutoStart = prev
		a.GeneralAutostartError = userErrorText(err)
		a.backend.LogUserError(err)
		return
	}
	a.DraftSettings = updated
	a.GeneralAutostartError = ""
	a.checkPlanAt = time.Time{}
}

func renderAccountStateNote(c *ui.Context, siteID string, st credential.Status) {
	switch st.State {
	case "expired":
		ui.Box(c).Label("账号失效说明：" + normalizeSiteIDUI(siteID)).FillWidth().ClipX().Children(func() {
			ui.Text(c, siteDisplayNameUI(siteID)+"登录态已失效，该站点任务与录制已暂停，请重新登录或重新粘贴 Cookie").
				FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorError).MaxLines(2)
		})
	case "unknown":
		ui.Text(c, "上次状态确认遇到网络或站点波动，凭证仍保留；可稍后再试").
			FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorWarnText).MaxLines(2)
	}
}

func renderAccountVerifiedLine(c *ui.Context, siteID, formatted string) {
	ui.Box(c).Label("账号验证时间：" + normalizeSiteIDUI(siteID)).FillWidth().ClipX().Children(func() {
		ui.Text(c, "上次验证有效："+formatted).
			FontSize(12).TextColor(ColorTextMuted).SingleLine()
	})
}
func (a *App) renderAccountSettings(c *ui.Context) {
	biliAcct := a.backend.StatusOf("bilibili")
	biliRenew := a.backend.Renewal("bilibili")
	dyAcct := a.backend.StatusOf("douyin")
	wbAcct := a.backend.StatusOf("weibo")
	xAcct := a.backend.StatusOf("x")
	uiSt := a.backend.GetUIState()
	now := time.Now()

	ui.Column(c).FillWidth().Gap(0).ClipX().Children(func() {
		// Group 1: 哔哩哔哩 (docs/ui.md §3.7)
		ui.Column(c).
			Label("账号分组：哔哩哔哩").
			FillWidth().
			Padding(0, 0, 14, 0).
			BorderWidth(0, 0, 1, 0).
			BorderColor(ColorBorder).
			Gap(8).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
					ui.Text(c, "哔哩哔哩").FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					renderAccountStatusBadge(c, "bilibili", biliAcct)
				})

				if biliAcct.LoggedIn || biliAcct.State == "expired" || biliAcct.State == "unknown" {
					biliVerified := formatAccountVerifiedTime(siteLastVerifiedAt("bilibili", biliAcct, uiSt), now)
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).ClipX().Children(func() {
						a.renderAccountAvatar(c, "bilibili", firstNonEmptyStrUI(biliAcct.Uname, "未登录"), biliAcct.UID, biliAcct.Mid, 48, false, "", nil, biliAcct.Face)
						ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
							name := firstNonEmptyStrUI(biliAcct.Uname, fmt.Sprintf("UID %d", biliAcct.Mid))
							ui.Text(c, name).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
							sourceText := "手动凭证（粘贴 Cookie）"
							if biliAcct.Source == "qr" {
								sourceText = "扫码登录"
							}
							ui.Text(c, fmt.Sprintf("UID %d · 登录方式：%s", biliAcct.Mid, sourceText)).
								FontSize(13).TextColor(ColorTextMuted).SingleLine()
							renderAccountVerifiedLine(c, "bilibili", biliVerified)
						})
					})

					renderAccountStateNote(c, "bilibili", biliAcct)

					if biliAcct.LoggedIn && biliAcct.Source == "qr" {
						lastChk := firstNonEmptyStrUI(biliRenew.LastRenewedAt, biliAcct.LastCheckedAt, "刚刚")
						renewLine := "自动续期：可用 · 上次续期 " + lastChk
						if biliRenew.LastError != "" {
							renewLine += "（失败：" + biliRenew.LastError + "）"
						}
						ui.Text(c, renewLine).FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
					} else {
						ui.Text(c, "自动续期：不可用：粘贴的 Cookie 与浏览器共用会话，续期会让浏览器那边掉线。过期后请重新粘贴，或改用扫码登录。").
							FontSize(12).TextColor(ColorTextMuted).MaxLines(3)
					}

					ui.Row(c).Gap(8).Wrap().Children(func() {
						if OutlinePillButton(c, "重新登录", "进入登录/更换账号").Clicked() {
							a.OpenLoginForSite("bilibili")
						}
						if biliAcct.LoggedIn && biliAcct.Source == "qr" {
							if OutlinePillButton(c, "检查并续期 Cookie", "检查并续期 Cookie").Clicked() {
								a.refreshAccount()
							}
						}
						if DangerOutlinePillButton(c, "退出登录", "退出登录").Clicked() {
							a.clearSettingsPasteState()
							a.ConfirmLogoutSite = "bilibili"
							a.ConfirmLogoutOpen = true
						}
					})
				} else {
					if biliAcct.State == "decrypt_failed" {
						ui.Text(c, firstNonEmptyStrUI(biliAcct.Message, "本地凭证无法解密，已降级为未登录，请重新登录")).
							FontSize(12).TextColor(ColorError).MaxLines(2)
					}
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).Children(func() {
						ui.Text(c, "未登录哔哩哔哩账号").FontSize(13).TextColor(ColorTextMuted).SingleLine()
						if AccentPillButton(c, "登录哔哩哔哩", "登录哔哩哔哩").Clicked() {
							a.OpenLoginForSite("bilibili")
						}
					})
				}
			})

		// Group 2: 抖音 (docs/ui.md §3.7)
		ui.Column(c).
			Label("账号分组：抖音").
			FillWidth().
			Padding(14, 0, 14, 0).
			BorderWidth(0, 0, 1, 0).
			BorderColor(ColorBorder).
			Gap(8).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
					ui.Text(c, "抖音").FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					renderAccountStatusBadge(c, "douyin", dyAcct)
				})

				if dyAcct.LoggedIn || dyAcct.State == "expired" || dyAcct.State == "unknown" {
					handleLine := firstNonEmptyStrUI(formatDouyinHandle(dyAcct.UniqueID, "", dyAcct.UID), "抖音号：—")
					dyUID := firstNonEmptyStrUI(dyAcct.SecUID, dyAcct.UID)
					dyVerified := formatAccountVerifiedTime(siteLastVerifiedAt("douyin", dyAcct, uiSt), now)
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).ClipX().Children(func() {
						a.renderAccountAvatar(c, "douyin", firstNonEmptyStrUI(dyAcct.Uname, "抖音用户"), dyUID, 0, 48, false, "", nil, dyAcct.Face)
						ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
							ui.Text(c, firstNonEmptyStrUI(dyAcct.Uname, "抖音用户")).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
							ui.Text(c, handleLine+" · 登录方式：粘贴 Cookie").
								FontSize(13).TextColor(ColorTextMuted).SingleLine()
							renderAccountVerifiedLine(c, "douyin", dyVerified)
						})
					})

					renderAccountStateNote(c, "douyin", dyAcct)

					ui.Text(c, "自动续期：不可用，粘贴的 Cookie 与浏览器共用会话；过期后请重新粘贴").
						FontSize(12).TextColor(ColorTextMuted).MaxLines(2)

					ui.Row(c).Gap(8).Wrap().Children(func() {
						pasteBtnText := "重新粘贴"
						if a.SettingsPasteSite == "douyin" {
							pasteBtnText = "收起粘贴"
						}
						if OutlinePillButton(c, pasteBtnText, "重新粘贴抖音Cookie").Clicked() {
							a.toggleSettingsInlinePaste("douyin")
						}
						if DangerOutlinePillButton(c, "退出登录", "退出抖音登录").Clicked() {
							a.clearSettingsPasteState()
							a.ConfirmLogoutSite = "douyin"
							a.ConfirmLogoutOpen = true
						}
					})
					if a.SettingsPasteSite == "douyin" {
						a.renderSettingsInlinePaste(c, "douyin")
					}
				} else {
					if dyAcct.State == "decrypt_failed" {
						ui.Text(c, firstNonEmptyStrUI(dyAcct.Message, "本地凭证无法解密，已降级为未登录，请重新登录")).
							FontSize(12).TextColor(ColorError).MaxLines(2)
					}
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).Children(func() {
						ui.Text(c, "未登录抖音账号").FontSize(13).TextColor(ColorTextMuted).SingleLine()
						if AccentPillButton(c, "登录抖音", "登录抖音").Clicked() {
							a.OpenLoginForSite("douyin")
						}
					})
				}
			})

		// Group 3: 微博 (docs/ui.md §3.7)
		ui.Column(c).
			Label("账号分组：微博").
			FillWidth().
			Padding(14, 0, 14, 0).
			BorderWidth(0, 0, 1, 0).
			BorderColor(ColorBorder).
			Gap(8).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
					ui.Text(c, "微博").FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					renderAccountStatusBadge(c, "weibo", wbAcct)
				})

				if wbAcct.LoggedIn || wbAcct.State == "expired" || wbAcct.State == "unknown" {
					wbUID := strings.TrimSpace(wbAcct.UID)
					uidLine := "UID：—"
					if wbUID != "" {
						uidLine = "UID " + wbUID
					}
					sourceText := "粘贴 Cookie"
					renewText := "自动续期：不可用，粘贴的 Cookie 不续期；过期后请重新粘贴"
					if wbAcct.Source == "qr" {
						sourceText = "扫码登录"
						renewText = "自动续期：不可用，微博扫码登录暂不支持自动续期；过期后请重新扫码或粘贴 Cookie"
					}
					wbVerified := formatAccountVerifiedTime(siteLastVerifiedAt("weibo", wbAcct, uiSt), now)
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).ClipX().Children(func() {
						a.renderAccountAvatar(c, "weibo", firstNonEmptyStrUI(wbAcct.Uname, "微博用户"), wbUID, 0, 48, false, "", nil, wbAcct.Face)
						ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
							ui.Text(c, firstNonEmptyStrUI(wbAcct.Uname, "微博用户")).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
							ui.Text(c, uidLine+" · 登录方式："+sourceText).
								FontSize(13).TextColor(ColorTextMuted).SingleLine()
							renderAccountVerifiedLine(c, "weibo", wbVerified)
						})
					})

					renderAccountStateNote(c, "weibo", wbAcct)

					ui.Text(c, renewText).
						FontSize(12).TextColor(ColorTextMuted).MaxLines(2)

					ui.Row(c).Gap(8).Wrap().Children(func() {
						if OutlinePillButton(c, "扫码重新登录", "扫码重新登录微博").Clicked() {
							a.clearSettingsPasteState()
							a.OpenLoginForSiteTab("weibo", "qr")
						}
						pasteBtnText := "重新粘贴"
						if a.SettingsPasteSite == "weibo" {
							pasteBtnText = "收起粘贴"
						}
						if OutlinePillButton(c, pasteBtnText, "重新粘贴微博Cookie").Clicked() {
							a.toggleSettingsInlinePaste("weibo")
						}
						if DangerOutlinePillButton(c, "退出登录", "退出微博登录").Clicked() {
							a.clearSettingsPasteState()
							a.ConfirmLogoutSite = "weibo"
							a.ConfirmLogoutOpen = true
						}
					})
					if a.SettingsPasteSite == "weibo" {
						a.renderSettingsInlinePaste(c, "weibo")
					}
				} else {
					if wbAcct.State == "decrypt_failed" {
						ui.Text(c, firstNonEmptyStrUI(wbAcct.Message, "本地凭证无法解密，已降级为未登录，请重新登录")).
							FontSize(12).TextColor(ColorError).MaxLines(2)
					}
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).Wrap().Children(func() {
						ui.Text(c, "未登录微博账号").FontSize(13).TextColor(ColorTextMuted).SingleLine()
						ui.Row(c).Gap(8).Wrap().Children(func() {
							if AccentPillButton(c, "扫码登录", "登录微博").Clicked() {
								a.OpenLoginForSiteTab("weibo", "qr")
							}
							if OutlinePillButton(c, "粘贴 Cookie", "粘贴Cookie登录微博").Clicked() {
								a.OpenLoginForSiteTab("weibo", "cookie")
							}
						})
					})
				}
			})

		// Group 4: X（原 Twitter） (x.md §12.3 #1, §15.1 #19)
		ui.Column(c).
			Label("账号分组：X").
			FillWidth().
			Padding(14, 0, 0, 0).
			Gap(8).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
					ui.Text(c, "X（原 Twitter）").FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					renderAccountStatusBadge(c, "x", xAcct)
				})

				if xAcct.LoggedIn || xAcct.State == "expired" || xAcct.State == "unknown" {
					xHandle := strings.TrimPrefix(strings.TrimSpace(xAcct.UniqueID), "@")
					xUID := strings.TrimSpace(xAcct.UID)
					identLine := "ID：—"
					if xHandle != "" && xUID != "" {
						identLine = fmt.Sprintf("@%s · ID %s", xHandle, xUID)
					} else if xHandle != "" {
						identLine = "@" + xHandle
					} else if xUID != "" {
						identLine = "ID " + xUID
					}
					statusTag := ""
					if xAcct.State == "expired" {
						statusTag = " · 已过期"
					}
					xVerified := formatAccountVerifiedTime(siteLastVerifiedAt("x", xAcct, uiSt), now)
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).ClipX().Children(func() {
						a.renderAccountAvatar(c, "x", firstNonEmptyStrUI(xAcct.Uname, xHandle, "X 用户"), xUID, 0, 48, false, "", nil, xAcct.Face)
						ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
							ui.Text(c, firstNonEmptyStrUI(xAcct.Uname, xHandle, "X 用户")).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
							ui.Text(c, identLine+" · 登录方式：粘贴 Cookie"+statusTag).
								FontSize(13).TextColor(ColorTextMuted).SingleLine()
							renderAccountVerifiedLine(c, "x", xVerified)
						})
					})

					renderAccountStateNote(c, "x", xAcct)

					ui.Text(c, "自动续期：不可用，粘贴的 Cookie 不续期；过期后请重新粘贴").
						FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
					ui.Text(c, "风险说明：X 网页接口非官方 API，存在限流、验证、临时锁号或封号风险；TRACE 只读不写，建议使用专门账号。").
						FontSize(12).TextColor(ColorTextMuted).MaxLines(3)

					ui.Row(c).Gap(8).Wrap().Children(func() {
						pasteBtnText := "重新粘贴"
						if a.SettingsPasteSite == "x" {
							pasteBtnText = "收起粘贴"
						}
						if OutlinePillButton(c, pasteBtnText, "重新粘贴XCookie").Clicked() {
							a.toggleSettingsInlinePaste("x")
						}
						if DangerOutlinePillButton(c, "退出登录", "退出X登录").Clicked() {
							a.clearSettingsPasteState()
							a.ConfirmLogoutSite = "x"
							a.ConfirmLogoutOpen = true
						}
					})
					if a.SettingsPasteSite == "x" {
						a.renderSettingsInlinePaste(c, "x")
					}
				} else {
					if xAcct.State == "decrypt_failed" {
						ui.Text(c, firstNonEmptyStrUI(xAcct.Message, "本地凭证无法解密，已降级为未登录，请重新登录")).
							FontSize(12).TextColor(ColorError).MaxLines(2)
					}
					ui.Text(c, "风险说明：X 网页接口非官方 API，存在限流、验证、临时锁号或封号风险；TRACE 只读不写，建议使用专门账号。").
						FontSize(12).TextColor(ColorTextMuted).MaxLines(3)
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(12).Children(func() {
						ui.Text(c, "未登录 X 账号").FontSize(13).TextColor(ColorTextMuted).SingleLine()
						if AccentPillButton(c, "登录 X", "登录X").Clicked() {
							a.OpenLoginForSite("x")
						}
					})
				}
			})
	})
}

func (a *App) renderDownloadSettings(c *ui.Context) {
	ui.Column(c).FillWidth().Gap(12).ClipX().Children(func() {
		concStr := strconv.Itoa(a.DraftSettings.Download.MaxConcurrentTasks)
		if concStr == "0" {
			concStr = "2"
		}
		if settingChoiceRow(c, "同时下载数", "", "选择并发任务数", &concStr, concurrencyChoices) {
			if v, err := strconv.Atoi(concStr); err == nil {
				a.DraftSettings.Download.MaxConcurrentTasks = v
				a.DraftSettings.Concurrency = v
				a.saveSettings()
			}
		}

		if settingSwitchRow(c, "缓存弹幕", "", "开关缓存弹幕", &a.DraftSettings.Download.SaveDanmaku) {
			a.DraftSettings.Danmaku = a.DraftSettings.Download.SaveDanmaku
			a.saveSettings()
		}
		if settingSwitchRow(c, "缓存字幕", "", "开关缓存字幕", &a.DraftSettings.Download.SaveSubtitles) {
			a.DraftSettings.Subtitles = a.DraftSettings.Download.SaveSubtitles
			a.saveSettings()
		}
		if settingSwitchRowDisabled(c, "包括 AI 字幕", "", "开关AI字幕", &a.DraftSettings.AISubtitles, !a.DraftSettings.Download.SaveSubtitles) {
			a.saveSettings()
		}
		if settingSwitchRow(c, "自动保存视频封面", "", "开关保存封面", &a.DraftSettings.Download.SaveCover) {
			a.saveSettings()
		}
		if settingSwitchRow(c, "微博同时保存无水印版", "主图保存官方原图，同时额外保存无水印最大版（oslarge），GIF 跳过。", "开关微博图片去水印", &a.DraftSettings.WeiboRemoveWatermark) {
			a.saveSettings()
		}
	})
}

func (a *App) renderQualitySettings(c *ui.Context) {
	ui.Column(c).FillWidth().Gap(12).ClipX().Children(func() {
		if a.DraftSettings.VideoQuality == "" {
			a.DraftSettings.VideoQuality = "best"
		}
		if settingChoiceRow(c, "视频清晰度", "", "选择首选画质", &a.DraftSettings.VideoQuality, videoQualityChoices) {
			a.saveSettings()
		}

		// Codec Preference Order List (AVC / AV1 / HEVC, docs/ui.md §3.7)
		if len(a.DraftSettings.CodecOrder) == 0 {
			a.DraftSettings.CodecOrder = []string{"avc", "av1", "hevc"}
		}
		ui.Column(c).FillWidth().Padding(14, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Gap(8).Children(func() {
			ui.Text(c, "编码偏好顺序").FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			for idx, cCode := range a.DraftSettings.CodecOrder {
				i := idx
				code := cCode
				label := codecDescriptions[code]
				if label == "" {
					label = strings.ToUpper(code)
				}
				ui.Row(c).FillWidth().Padding(6, 0).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
					ui.Text(c, fmt.Sprintf("%d. %s", i+1, label)).FontSize(13).TextColor(ColorTextMain).SingleLine().Grow(1)
					ui.Row(c).Gap(4).Children(func() {
						if OutlinePillButton(c, "↑ 上移", fmt.Sprintf("编码上移 %s", code)).Disabled(i == 0).Clicked() {
							a.DraftSettings.CodecOrder[i-1], a.DraftSettings.CodecOrder[i] = a.DraftSettings.CodecOrder[i], a.DraftSettings.CodecOrder[i-1]
							a.DraftSettings.Download.PreferredVideoCodec = a.DraftSettings.CodecOrder[0]
							a.saveSettings()
						}
						if OutlinePillButton(c, "↓ 下移", fmt.Sprintf("编码下移 %s", code)).Disabled(i+1 >= len(a.DraftSettings.CodecOrder)).Clicked() {
							a.DraftSettings.CodecOrder[i+1], a.DraftSettings.CodecOrder[i] = a.DraftSettings.CodecOrder[i], a.DraftSettings.CodecOrder[i+1]
							a.DraftSettings.Download.PreferredVideoCodec = a.DraftSettings.CodecOrder[0]
							a.saveSettings()
						}
					})
				})
			}
		})

		if a.DraftSettings.AudioQuality == "" {
			a.DraftSettings.AudioQuality = "best"
		}
		if settingChoiceRow(c, "音质", "", "选择首选音质", &a.DraftSettings.AudioQuality, audioQualityChoices) {
			a.saveSettings()
		}

		if settingSwitchRow(c, "优先 Hi-Res 无损音轨", "", "开关无损音轨", &a.DraftSettings.Download.PreferLosslessAudio) {
			a.saveSettings()
		}
		if settingSwitchRow(c, "优先杜比全景声", "", "开关杜比全景声", &a.DraftSettings.Download.PreferDolbyAudio) {
			a.saveSettings()
		}
		if settingSwitchRow(c, "打开已缓存视频时检查画质更新", "", "开关打开时检查升级", &a.DraftSettings.UpgradeCheckOnOpen) {
			a.saveSettings()
		}
		if settingSwitchRow(c, "新缓存条目延迟复查画质", "发布后 72 小时内缓存的条目，会在延迟窗口到期后按站点额度自动复查一次更高画质版本。", "开关新缓存延迟复查画质", &a.DraftSettings.DelayedQualityRecheck) {
			a.saveSettings()
		}
	})
}

func (a *App) renderSubscriptionSettings(c *ui.Context) {
	now := c.Now()
	schedStatuses := a.backend.SchedulerStatuses()
	planRows := a.checkPlanRowsAt(now)
	scheduledSubs := 0
	scheduledAccounts := 0
	for _, sub := range a.Subscriptions {
		if sub.Rules.ScheduledCheck {
			scheduledSubs++
			scheduledAccounts += len(subscriptionEffectiveAccounts(sub))
		}
	}
	earliestNext := earliestScheduledNextAt(planRows)
	hasPlanOff := false
	hasPlanUnauth := false
	for _, r := range planRows {
		switch r.Plan {
		case subscription.PlanOff:
			hasPlanOff = true
		case subscription.PlanUnauth:
			hasPlanUnauth = true
		}
	}

	ui.Column(c).FillWidth().Gap(12).ClipX().Children(func() {
		chkMinStr := strconv.Itoa(a.DraftSettings.Subscription.IntervalMinutes)
		if chkMinStr == "0" {
			chkMinStr = "60"
		}
		if settingChoiceRow(c, "检查间隔", "启动时先补查已到期的定时订阅账号，之后按此间隔检查。遇到风控会自动放慢", "选择订阅检查间隔", &chkMinStr, subscriptionIntervalChoices) {
			if v, err := strconv.Atoi(chkMinStr); err == nil {
				a.DraftSettings.Subscription.IntervalMinutes = v
				a.DraftSettings.CheckIntervalMin = v
				a.saveSettings()
			}
		}

		// Per-subscription scheduled check summary & next check time (DEC-080)
		ui.Column(c).
			Label("定时检查状态摘要").
			FillWidth().
			Padding(10, 0).
			BorderWidth(0, 0, 1, 0).
			BorderColor(ColorBorder).
			Gap(4).
			ClipX().
			Children(func() {
				if scheduledSubs == 0 {
					ui.Text(c, "当前没有订阅开启定时检查").FontSize(13).TextColor(ColorTextMuted).SingleLine()
				} else {
					ui.Text(c, fmt.Sprintf("已开启定时检查：%d 个订阅（%d 个账号）", scheduledSubs, scheduledAccounts)).
						FontSize(13).FontWeight(500).TextColor(ColorTextMain).SingleLine()
					switch {
					case earliestNext != "":
						ui.Text(c, "下一轮定时检查："+formatPlanTime(earliestNext, now)).FontSize(12).TextColor(ColorTextMuted).SingleLine()
					case scheduledAccounts == 0:
						ui.Text(c, "这些订阅还没有关联站点账号").FontSize(12).TextColor(ColorTextMuted).SingleLine()
					case hasPlanOff || strings.EqualFold(strings.TrimSpace(a.DraftSettings.Subscription.Mode), "manual"):
						ui.Text(c, "定时检查当前处于手动模式，已暂停自动运行").FontSize(12).TextColor(ColorTextMuted).SingleLine()
					case hasPlanUnauth:
						ui.Text(c, "对应站点尚未登录，登录后将按间隔自动检查").FontSize(12).TextColor(ColorTextMuted).SingleLine()
					default:
						ui.Text(c, "定时检查暂未排程").FontSize(12).TextColor(ColorTextMuted).SingleLine()
					}
				}
			})

		// Per-site scheduler schedule & backoff lines (docs/ui.md §3.7)
		if len(schedStatuses) > 0 {
			var backoffLines []struct {
				SiteID string
				Text   string
			}
			var timeLines []string
			for _, siteID := range site.All() {
				st, ok := schedStatuses[string(siteID)]
				if !ok {
					continue
				}
				if strings.TrimSpace(st.BackoffSummary) != "" {
					backoffLines = append(backoffLines, struct {
						SiteID string
						Text   string
					}{SiteID: string(siteID), Text: strings.TrimSpace(st.BackoffSummary)})
				}
				if st.LastCheckAt != "" || st.NextCheckAt != "" {
					siteLabel := site.DisplayName(string(siteID))
					lastTxt := firstNonEmptyStrUI(st.LastCheckAt, "尚未检查")
					nextTxt := firstNonEmptyStrUI(st.NextCheckAt, "未排程")
					timeLines = append(timeLines, fmt.Sprintf("%s：上次检查 %s · 下次检查 %s", siteLabel, lastTxt, nextTxt))
				}
			}
			if len(timeLines) > 0 || len(backoffLines) > 0 {
				ui.Column(c).FillWidth().Padding(10, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Gap(6).ClipX().Children(func() {
					for _, tl := range timeLines {
						line := tl
						ui.Text(c, line).FontSize(12).TextColor(ColorTextMuted).SingleLine()
					}
					for _, bl := range backoffLines {
						item := bl
						probing := a.isPending("probe-backoff-" + item.SiteID)
						btnText := "重试恢复"
						if probing {
							btnText = "探测中…"
						}
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
							ui.Text(c, item.Text).
								Label("退避状态：" + item.SiteID).
								FontSize(12).
								FontWeight(600).
								TextColor(ColorDotYellow).
								MaxLines(2).
								Grow(1).
								Shrink(1)
							if OutlinePillButton(c, btnText, "探测恢复退避："+item.SiteID).Shrink(0).Disabled(probing).Clicked() && !probing {
								a.probeSiteBackoff(item.SiteID)
							}
						})
					}
				})
			}
		}

		// Quick entry to per-site request quota & pacing policies in Settings › 网络
		ui.Row(c).
			FillWidth().
			Padding(12, 0).
			BorderWidth(0, 0, 1, 0).
			BorderColor(ColorBorder).
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(12).
			ClipX().
			Children(func() {
				biliP := a.DraftSettings.SitePolicy(site.Bilibili)
				dyP := a.DraftSettings.SitePolicy(site.Douyin)
				wbP := a.DraftSettings.SitePolicy(site.Weibo)
				xP := a.DraftSettings.SitePolicy(site.X)
				ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
					ui.Text(c, "站点请求额度与策略").FontSize(14).FontWeight(500).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, fmt.Sprintf("每小时共享额度：B 站 %d · 抖音 %d · 微博 %d · X %d 次",
						biliP.HourlyQuota, dyP.HourlyQuota, wbP.HourlyQuota, xP.HourlyQuota)).
						FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
				})
				if OutlinePillButton(c, "调整额度与策略…", "跳转站点请求策略").Shrink(0).Clicked() {
					a.SettingsCategory = "network"
				}
			})

		if settingSwitchRow(c, "开播状态检查", "只在有订阅开启开播自动录制时运行", "开关直播轮询", &a.DraftSettings.Live.PollEnabled) {
			a.saveSettings()
		}

		liveMinStr := strconv.Itoa(a.DraftSettings.LiveCheckIntervalMin)
		if liveMinStr == "0" {
			liveMinStr = "3"
		}
		if settingChoiceRow(c, "开播检查间隔", liveIntervalNote(planRows), "选择直播轮询间隔", &liveMinStr, liveIntervalChoices) {
			if v, err := strconv.Atoi(liveMinStr); err == nil {
				a.DraftSettings.LiveCheckIntervalMin = v
				a.DraftSettings.Live.PollIntervalSeconds = v * 60
				a.saveSettings()
			}
		}
		renderLiveCheckRules(c, a.DraftSettings.Live.PollIntervalSeconds)

		ui.Box(c).FillWidth().Height(1).Background(ColorBorder)
		stagingMode := strings.ToLower(strings.TrimSpace(a.DraftSettings.Live.StagingMode))
		if stagingMode == "" {
			stagingMode = settings.LiveStagingAuto
		}
		if settingChoiceRow(
			c,
			"直播录制固态暂存",
			"自动识别机械硬盘、USB 或网络盘，先写数据盘 SSD 再单趟流式转存目标盘（零双写）；空间不足自动回退。",
			"选择直播录制暂存模式",
			&stagingMode,
			liveStagingModeChoices,
		) {
			a.DraftSettings.Live.StagingMode = stagingMode
			a.saveSettings()
		}
	})
}

func (a *App) probeSiteBackoff(siteID string) {
	if a.backend == nil {
		return
	}
	sid := normalizeSiteIDUI(siteID)
	backend := a.backend
	requestGuarded(a, "probe-backoff-"+sid, nil, func(ctx context.Context) (service.SiteSchedulerStatus, error) {
		return backend.ProbeSiteBackoff(ctx, sid)
	}, func(st service.SiteSchedulerStatus) {
		a.RefreshData()
		label := firstNonEmptyStrUI(st.DisplayName, site.DisplayName(sid))
		a.notifyInfo(label + " 已恢复正常请求，后台任务已重新唤醒")
	}, func(err error) {
		a.RefreshData()
		a.showError(err)
	})
}

func (a *App) renderStorageSettings(c *ui.Context) {
	a.ensureLibraryStatisticsFresh()
	a.ensureBackfillSummaryFresh()
	a.ensureWatchLaterFresh()
	diag := a.diagnosticsSnapshotCached()
	loc := a.backend.Locations()
	stats := a.libraryStatistics
	editionLabel := appdirs.ChannelLabel(diag.Channel)

	rebuilding := a.isPending("storage-rebuild")
	migrating := a.isCacheMigrating()
	addingRoot := a.isPending("storage-add-root")
	picking := a.fileDialogBusy()

	ui.Column(c).FillWidth().Gap(12).ClipX().Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Box(c)
			ui.Box(c).Padding(2, 10).Radius(999).Background(ColorAccentBg).Children(func() {
				ui.Text(c, editionLabel).FontSize(12).FontWeight(600).TextColor(ColorAccent).SingleLine()
			})
		})

		// Directory overview rows (InstallDir, DataDir, CacheDir, Library usage)
		ui.Column(c).FillWidth().Padding(14, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Gap(8).ClipX().Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
					ui.Text(c, "安装位置").FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, firstNonEmptyStrUI(loc.InstallDir, ".")).FontSize(12).Font(MonoFont).TextColor(ColorTextMuted).SingleLine()
				})
				if OutlinePillButton(c, "打开文件夹", "打开安装目录").Clicked() {
					if err := a.backend.Desktop().OpenPath(firstNonEmptyStrUI(loc.InstallDir, ".")); err != nil {
						a.showError(err)
					}
				}
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
					ui.Text(c, "数据目录").FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, diag.DataDir).FontSize(12).Font(MonoFont).TextColor(ColorTextMuted).SingleLine()
				})
				if OutlinePillButton(c, "打开数据文件夹", "打开数据文件夹").Clicked() {
					if err := a.backend.OpenDataFolder("data"); err != nil {
						a.showError(err)
					}
				}
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
					ui.Text(c, fmt.Sprintf("缓存位置（已缓存 %d 项 · %s）", stats.Items, FormatBytes(stats.Bytes))).
						FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, diag.CacheDir).FontSize(12).Font(MonoFont).TextColor(ColorTextMuted).SingleLine()
				})
				ui.Row(c).Gap(6).Wrap().Children(func() {
					if OutlinePillButton(c, "打开缓存文件夹", "打开缓存文件夹").Clicked() {
						if err := a.backend.OpenDataFolder("cache"); err != nil {
							a.showError(err)
						}
					}
					if OutlinePillButton(c, "打开日志文件夹", "打开日志文件夹").Clicked() {
						if err := a.backend.OpenDataFolder("logs"); err != nil {
							a.showError(err)
						}
					}
					rebuildText := "重建索引"
					if rebuilding {
						rebuildText = "正在重建…"
					}
					if OutlinePillButton(c, rebuildText, "重建索引").Disabled(rebuilding || migrating).Clicked() && !rebuilding && !migrating {
						backend := a.backend
						requestGuarded(a, "storage-rebuild", nil, func(context.Context) (library.RebuildReport, error) {
							return backend.RebuildLibraryIndex()
						}, func(rep library.RebuildReport) {
							a.RefreshData()
							a.notifyInfo(fmt.Sprintf("索引重建完成：共 %d 条内容", rep.Indexed))
						}, func(err error) {
							a.showError(err)
						})
					}
				})
			})
			// Independent Watch-Later cache directory & disk usage summary (DEC-109, docs/ui.md §3.13)
			wlStats := a.WatchLater.Stats
			wlUsage := fmt.Sprintf("稍后再看独立存储（%d 条 · %s", wlStats.TotalActive, FormatBytes(wlStats.TotalBytes))
			wlUsage += "）"
			wlDirText := firstNonEmptyStrUI(wlStats.Dir, "默认：<缓存目录>/watchlater")
			ui.Row(c).Label("存储稍后再看独立空间行").FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
					ui.Text(c, wlUsage).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, wlDirText).FontSize(12).Font(MonoFont).TextColor(ColorTextMuted).SingleLine()
				})
				if OutlinePillButton(c, "稍后再看设置…", "存储跳转稍后再看设置").Shrink(0).Clicked() {
					a.WatchLater.DirInput = strings.TrimSpace(a.DraftSettings.WatchLater.Dir)
					a.WatchLater.DirError = ""
					a.SettingsCategory = "watchlater"
					a.markWatchLaterDirty()
					a.ensureWatchLaterFresh()
				}
			})
			// Historical cache standard backfill row (DEC-079, DEC-096)
			activeBackfills := a.activeBackfillQueues()
			activeBackfill, hasActiveBackfill := a.activeBackfillQueue()
			startingBackfill := a.isPending("start-backfill")
			ui.Row(c).Label("存储历史缓存标准行").FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
					ui.Text(c, "历史缓存标准").FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					if hasActiveBackfill {
						totalCached, totalSkipped, totalItems := 0, 0, 0
						for _, bf := range activeBackfills {
							totalCached += bf.CachedCount
							totalSkipped += bf.SkippedCount
							totalItems += bf.BackfillTotal
						}
						scopeLabel := backfillQueueSiteLabel(activeBackfill.Site)
						if len(activeBackfills) > 1 {
							scopeLabel = fmt.Sprintf("%d 个站点", len(activeBackfills))
						}
						progressText := fmt.Sprintf("正在补全%s历史缓存 · 已补全 %d 条 · 跳过 %d 条", scopeLabel, totalCached, totalSkipped)
						if totalItems > 0 {
							progressText = fmt.Sprintf("正在补全%s历史缓存 · 已补全 %d / %d 条 · 跳过 %d 条", scopeLabel, totalCached, totalItems, totalSkipped)
						}
						ui.Text(c, progressText).FontSize(12).TextColor(ColorAccent).SingleLine()
					} else if a.BackfillSummary.TotalItems > 0 {
						ui.Text(c, formatBackfillSummaryDetail(a.BackfillSummary)).FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
					} else {
						ui.Text(c, "历史缓存已全部符合最新标准").FontSize(12).TextColor(ColorTextMuted).SingleLine()
					}
				})
				if hasActiveBackfill {
					if OutlinePillButton(c, "查看补全队列", "查看历史缓存补全队列").Clicked() {
						a.OpenCacheQueueTask(activeBackfill.ID)
					}
				} else if a.BackfillSummary.TotalItems > 0 {
					btnLabel := "补全历史缓存"
					if startingBackfill {
						btnLabel = "正在启动…"
					}
					if AccentPillButton(c, btnLabel, "补全历史缓存").Disabled(startingBackfill || migrating).Clicked() && !startingBackfill && !migrating {
						a.startBackfill()
					}
				}
			})
			if a.BackfillSummary.PausedAutoRecheckItems > 0 {
				resumingAll := a.isPending("resume-all-recheck")
				pausedHeadline := fmt.Sprintf("已暂停自动补全 %d 条", a.BackfillSummary.PausedAutoRecheckItems)
				if a.BackfillSummary.TotalItems > 0 {
					pausedHeadline = fmt.Sprintf("另有 %d 条已暂停自动补全", a.BackfillSummary.PausedAutoRecheckItems)
				}
				ui.Row(c).
					Label("存储已暂停自动补全行").
					FillWidth().
					Padding(8, 0, 0, 0).
					BorderWidth(1, 0, 0, 0).
					BorderColor(ColorBorder).
					AlignItems(ui.Center).
					Justify(ui.SpaceBetween).
					Gap(8).
					Wrap().
					ClipX().
					Children(func() {
						ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
							ui.Text(c, pausedHeadline).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
							ui.Text(c, "当前缓存标准下已跳过自动复查；标准升级时会自动复查一次，也可立即查看或恢复。").
								FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
						})
						ui.Row(c).Gap(6).Wrap().AlignItems(ui.Center).Shrink(0).Children(func() {
							if OutlinePillButton(c, "查看", "设置查看已暂停自动补全").Clicked() {
								a.OpenTasksQueuePausedAutoRecheck()
							}
							btnText := "全部恢复"
							if resumingAll {
								btnText = "正在恢复…"
							}
							if OutlinePillButton(c, btnText, "设置全部恢复自动补全").Disabled(resumingAll || migrating).Clicked() && !resumingAll && !migrating {
								a.resumeAllAutoRecheck()
							}
						})
					})
			}
		})

		// Change Cache Directory
		ui.Column(c).FillWidth().Padding(14, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Gap(8).ClipX().Children(func() {
			ui.Text(c, "缓存保存位置").FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			ui.Text(c, "只影响之后的缓存；开启迁移时会在后台继续，关闭窗口到托盘不会中断。").FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).ClipX().Children(func() {
				ui.TextInput(c, &a.CacheDirInput).Placeholder("新缓存目录路径").Label("缓存目录输入框").Grow(1)
				if OutlinePillButton(c, "选择文件夹…", "选择缓存保存位置").Shrink(0).Disabled(migrating || picking).Clicked() && !migrating && !picking {
					a.pickCacheDir()
				}
				migrateText := "应用缓存目录"
				if migrating {
					migrateText = "正在迁移…"
				}
				if AccentPillButton(c, migrateText, "应用缓存目录").Shrink(0).Disabled(migrating).Clicked() && !migrating {
					a.startCacheRootMigration()
				}
			})
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Text(c, "同时迁移已有缓存文件（关闭则将旧缓存留在原处继续访问）").FontSize(12).TextColor(ColorTextMuted).MaxLines(2).Grow(1).Shrink(1)
				ui.Switch(c, &a.MoveExistingFiles).Label("迁移已有文件开关").Disabled(migrating)
			})
			a.renderCacheMigrationStatusRow(c)
		})

		// Add Existing Cache Folder
		ui.Column(c).FillWidth().Padding(14, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Gap(8).ClipX().Children(func() {
			ui.Text(c, "添加已有的缓存文件夹").FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			ui.Text(c, "扫描后接入媒体库与主页，文件留在原处。").FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).ClipX().Children(func() {
				ui.TextInput(c, &a.AddLibraryRootInput).
					Placeholder("输入已有缓存根目录或 trace-data 文件夹路径").
					Label("添加已有文件夹输入框").
					Grow(1)
				if OutlinePillButton(c, "选择文件夹…", "选择已有缓存文件夹").Shrink(0).Disabled(addingRoot || picking || migrating).Clicked() && !addingRoot && !picking && !migrating {
					a.pickAddLibraryRoot()
				}
				addText := "从已有文件夹添加"
				if addingRoot {
					addText = "正在扫描…"
				}
				if AccentOutlinePillButton(c, addText, "从已有文件夹添加").Shrink(0).Disabled(addingRoot || migrating).Clicked() && !addingRoot && !migrating {
					rootPath := a.AddLibraryRootInput
					backend := a.backend
					requestGuarded(a, "storage-add-root", nil, func(context.Context) (library.AddRootReport, error) {
						return backend.AddLibraryRoot(rootPath)
					}, func(rep library.AddRootReport) {
						a.AddLibraryRootInput = ""
						a.RefreshData()
						a.notifyInfo(fmt.Sprintf("接入了 %d 条，跳过 %d 条（已存在）", rep.Added, rep.Skipped))
					}, func(err error) {
						a.showError(err)
					})
				}
			})
		})
	})
}

func (a *App) renderLogsSettings(c *ui.Context) {
	now := c.Now()
	a.refreshRuntimeLogs(now)
	if wait := a.runtimeLogsNextRead.Sub(now); wait > 0 {
		c.After(wait)
	}
	diag := a.runtimeDiagnostics
	logLines := a.runtimeLogLines

	ui.Column(c).FillWidth().Gap(14).ClipX().Children(func() {
		// Top: Background Status
		ui.Column(c).FillWidth().Padding(14, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Gap(8).ClipX().Children(func() {
			ui.Text(c, "后台状态").FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()

			subStatus := firstNonEmptyStrUI(diag.SubscriptionCheckStatus, "空闲")
			if a.isPending("check-updates") {
				subStatus = fmt.Sprintf("正在检查更新 %d / %d", a.CheckDone, a.CheckTotal)
			}
			statusRows := [4]struct {
				Title string
				Value string
			}{
				{"索引重建", firstNonEmptyStrUI(diag.IndexStatus, "正常")},
				{"检查更新", subStatus},
				{"自动缓存", firstNonEmptyStrUI(diag.AutoCacheStatus, "空闲")},
				{"直播录制", firstNonEmptyStrUI(diag.LiveRecordStatus, "空闲")},
			}
			for _, sr := range statusRows {
				row := sr
				ui.Row(c).FillWidth().Padding(6, 0).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
					ui.Text(c, row.Title).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, row.Value).FontSize(13).TextColor(ColorTextMuted).SingleLine()
				})
			}
		})

		// Bottom: Recent Runtime Logs (up to 500 sanitized lines, virtualized monospace list)
		ui.Column(c).FillWidth().Padding(14, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Gap(10).ClipX().Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().Children(func() {
				ui.Text(c, fmt.Sprintf("最近运行日志（已脱敏 · 共 %d 行）", len(logLines))).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					if OutlinePillButton(c, "打开日志文件夹", "日志页打开日志文件夹").Clicked() {
						if err := a.backend.OpenDataFolder("logs"); err != nil {
							a.showError(err)
						}
					}
					if OutlinePillButton(c, "复制", "复制运行日志").Clicked() {
						c.WriteClipboard(strings.Join(logLines, "\n"))
						a.notifyInfo("已复制运行日志")
					}
				})
			})

			if a.runtimeLogError != "" {
				ui.Text(c, a.runtimeLogError).Label("运行日志读取错误").FontSize(13).TextColor(ColorError).MaxLines(3)
			}
			ui.Box(c).FillWidth().Height(260).Padding(10, 12).Radius(10).Background(ColorBgMain).Border(1, ColorBorder).Clip().Children(func() {
				if len(logLines) == 0 {
					if a.runtimeLogError == "" {
						ui.Text(c, "暂无运行日志记录").FontSize(12).Font(MonoFont).TextColor(ColorTextMuted).SingleLine()
					}
					return
				}
				ui.List(c, &a.RuntimeLogsListState, len(logLines), func(i int) {
					if i < 0 || i >= len(logLines) {
						return
					}
					ui.Box(c).FillWidth().Padding(0, 0, 4, 0).ClipX().Children(func() {
						ui.Text(c, logLines[i]).FontSize(12).Font(MonoFont).TextColor(ColorTextMain).MaxLines(2)
					})
				}).Label("运行日志列表").Fill()
			})
		})
	})
}
