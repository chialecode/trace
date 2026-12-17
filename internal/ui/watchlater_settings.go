package ui

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

var (
	watchLaterSyncIntervalChoices = []settingChoice{
		{"30", "30 分钟"},
		{"60", "1 小时（推荐）"},
		{"120", "2 小时"},
		{"360", "6 小时"},
		{"720", "12 小时"},
	}
	watchLaterXSyncIntervalChoices = []settingChoice{
		{"120", "2 小时"},
		{"360", "6 小时（推荐）"},
		{"720", "12 小时"},
		{"1440", "24 小时"},
	}
	watchLaterSoftLimitChoices = []settingChoice{
		{"0", "不限制"},
		{"10", "10 GB"},
		{"20", "20 GB（推荐）"},
		{"50", "50 GB"},
		{"100", "100 GB"},
		{"200", "200 GB"},
	}
)

// renderUserWatchLaterHintPill renders a subtle, zero-network offline pill on
// an unsubscribed creator's User Page when Watch Later already holds cached
// items from that creator (DEC-109).
func (a *App) renderUserWatchLaterHintPill(c *ui.Context, siteID, authorUID, authorName, authorUniqueID, avatarURL string) {
	siteID = normalizeSiteIDUI(siteID)
	authorUID = strings.TrimSpace(authorUID)
	if siteID == "" || authorUID == "" {
		return
	}
	cnt, ok := a.watchLaterAuthorCountCached(siteID, authorUID)
	if !ok || cnt.CachedCount <= 0 {
		return
	}
	pillText := fmt.Sprintf("稍后再看已缓存 %d 条（约 %s）· 订阅并免重下转入", cnt.CachedCount, FormatBytes(cnt.TotalBytes))
	if cnt.RescuedCount > 0 {
		pillText = fmt.Sprintf("稍后再看已缓存 %d 条（含 %d 条孤本，约 %s）· 订阅并转入", cnt.CachedCount, cnt.RescuedCount, FormatBytes(cnt.TotalBytes))
	}
	ui.Row(c).FillWidth().ClipX().Children(func() {
		btn := ui.ButtonBase(c).
			Label("用户页稍后再看提示："+siteID+":"+authorUID).
			Padding(5, 10).
			Radius(999).
			Background(ColorAccentBg).
			Border(1, ColorAccent.Alpha(0.28)).
			Gap(6).
			AlignItems(ui.Center).
			Shrink(1).
			ClipX()
		if btn.Hovered() {
			btn.Border(1, ColorAccent)
		}
		btn.Children(func() {
			DrawIcon(c, "watchlater", 13, ColorAccent, 1.8)
			ui.Text(c, pillText).FontSize(12).FontWeight(500).TextColor(ColorAccent).SingleLine().Shrink(1)
		})
		if btn.Clicked() {
			acct := subscription.AccountRef{
				Site:     siteID,
				UID:      authorUID,
				UniqueID: strings.TrimSpace(authorUniqueID),
				Name:     firstNonEmptyStrUI(authorName, authorUniqueID, authorUID),
				Face:     avatarURL,
			}
			a.OpenSubscribePickerWithWatchLater(acct, &cnt)
		}
	})
}

func (a *App) renderWatchLaterSettings(c *ui.Context) {
	a.ensureWatchLaterFresh()
	wl := &a.DraftSettings.WatchLater
	stats := a.WatchLater.Stats
	picking := a.fileDialogBusy()

	ui.Column(c).FillWidth().Gap(4).ClipX().Children(func() {
		if settingSwitchRow(c,
			"启用稍后再看后台自动同步",
			"只读拉取已勾选站点的收藏并自动离线缓存；单站自动请求不超过每小时额度的 20%，主下载或直播繁忙时自动让步。",
			"开关稍后再看后台同步",
			&wl.Enabled,
		) {
			a.saveWatchLaterSettings()
		}

		// Per-site read-only sources section (compact 4 rows)
		ui.Column(c).FillWidth().Padding(8, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Gap(2).ClipX().Children(func() {
			ui.Text(c, "同步来源（100% 只读，绝不取消原平台收藏）").FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()

			compactSiteSwitch := func(title, note, label string, val *bool) {
				ui.Row(c).FillWidth().Padding(5, 0).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).ClipX().Children(func() {
					ui.Row(c).Grow(1).Shrink(1).AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
						ui.Text(c, title).FontSize(13).FontWeight(500).TextColor(ColorTextMain).SingleLine()
						ui.Text(c, note).FontSize(11).TextColor(ColorTextMuted).SingleLine()
					})
					if ui.Switch(c, val).Label(label).Changed() {
						a.saveWatchLaterSettings()
					}
				})
			}
			compactSiteSwitch("哔哩哔哩", "仅默认收藏夹", "稍后再看开关哔哩哔哩", &wl.Sites.Bilibili)
			compactSiteSwitch("抖音", "仅「收藏」，不含「喜欢」", "稍后再看开关抖音", &wl.Sites.Douyin)
			compactSiteSwitch("微博", "账号收藏列表", "稍后再看开关微博", &wl.Sites.Weibo)
			compactSiteSwitch("X", "仅 Bookmarks 书签，默认关闭", "稍后再看开关X", &wl.Sites.X)
		})

		// Sync intervals & playback behavior
		syncMinStr := strconv.Itoa(wl.AutoSyncIntervalMin)
		if syncMinStr == "0" {
			syncMinStr = "60"
		}
		if settingChoiceRow(c,
			"后台增量同步间隔",
			"适用于 B 站、抖音与微博；连续遇到 5 条已知活跃收藏即提前停止翻页。",
			"选择稍后再看同步间隔",
			&syncMinStr,
			watchLaterSyncIntervalChoices,
		) {
			if v, err := strconv.Atoi(syncMinStr); err == nil {
				wl.AutoSyncIntervalMin = v
				a.saveWatchLaterSettings()
			}
		}

		xSyncMinStr := strconv.Itoa(wl.XAutoSyncIntervalMin)
		if xSyncMinStr == "0" {
			xSyncMinStr = "360"
		}
		if settingChoiceRow(c,
			"X 书签后台同步间隔",
			"X 站点独立保守周期，默认 6 小时一次。",
			"选择稍后再看X同步间隔",
			&xSyncMinStr,
			watchLaterXSyncIntervalChoices,
		) {
			if v, err := strconv.Atoi(xSyncMinStr); err == nil {
				wl.XAutoSyncIntervalMin = v
				a.saveWatchLaterSettings()
			}
		}

		softLimitStr := strconv.Itoa(wl.SoftLimitGB)
		if settingChoiceRow(c,
			"独立缓存空间软上限",
			"达到上限后仅暂停自动缓存并温和提醒，绝不静默删除任何已有缓存或孤本。",
			"选择稍后再看软上限",
			&softLimitStr,
			watchLaterSoftLimitChoices,
		) {
			if v, err := strconv.Atoi(softLimitStr); err == nil {
				wl.SoftLimitGB = v
				a.saveWatchLaterSettings()
			}
		}

		// Independent cache directory selector
		ui.Column(c).FillWidth().Padding(10, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Gap(6).ClipX().Children(func() {
			usageLine := fmt.Sprintf("独立缓存目录（当前占用 %s · %d 条）", FormatBytes(stats.TotalBytes), stats.TotalActive)
			ui.Text(c, usageLine).FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			resolvedDir := firstNonEmptyStrUI(stats.Dir, "默认：<缓存目录>/watchlater")
			ui.Text(c, "当前生效："+resolvedDir).FontSize(12).Font(MonoFont).TextColor(ColorTextMuted).SingleLine()
			ui.Text(c, "留空使用默认子目录（与主媒体库同卷可实现免拷贝零重下硬链接转入）；修改目录后新缓存条目立即生效，已有条目保留在原位置可继续访问。").
				FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(3)

			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).ClipX().Children(func() {
				inp := ui.TextInput(c, &a.WatchLater.DirInput).
					Placeholder("留空使用默认 <缓存目录>/watchlater，或输入绝对路径").
					Label("稍后再看缓存目录输入框").
					Grow(1)
				a.WatchLater.DirComposing = inp.Composing()
				if OutlinePillButton(c, "选择文件夹…", "选择稍后再看缓存目录").Shrink(0).Disabled(picking).Clicked() && !picking {
					a.pickWatchLaterDir()
				}
				if AccentPillButton(c, "应用目录", "应用稍后再看缓存目录").Shrink(0).Clicked() {
					a.applyWatchLaterDirSetting()
				}
			})
			if strings.TrimSpace(a.WatchLater.DirInput) != "" {
				ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
					if OutlinePillButton(c, "恢复默认目录", "恢复稍后再看默认目录").Padding(4, 10).Clicked() {
						a.WatchLater.DirInput = ""
						a.WatchLater.DirError = ""
						a.applyWatchLaterDirSetting()
					}
				})
			}
			if a.WatchLater.DirError != "" {
				renderErrorBanner(c, "稍后再看目录错误", a.WatchLater.DirError, nil)
			}
		})
	})
}

func (a *App) saveWatchLaterSettings() {
	updated, err := a.backend.UpdateSettings(a.DraftSettings)
	if err != nil {
		a.DraftSettings = a.backend.GetSettings()
		a.showError(err)
		return
	}
	a.DraftSettings = updated
	a.markWatchLaterDirty()
	a.ensureWatchLaterFresh()
}

func (a *App) applyWatchLaterDirSetting() {
	raw := strings.TrimSpace(a.WatchLater.DirInput)
	if raw != "" && !filepath.IsAbs(raw) {
		a.WatchLater.DirError = "稍后再看独立目录必须是绝对路径，或留空使用默认目录"
		return
	}
	prev := a.DraftSettings.WatchLater.Dir
	a.DraftSettings.WatchLater.Dir = raw
	updated, err := a.backend.UpdateSettings(a.DraftSettings)
	if err != nil {
		a.DraftSettings.WatchLater.Dir = prev
		a.WatchLater.DirError = userErrorText(err)
		return
	}
	a.DraftSettings = updated
	a.WatchLater.DirInput = updated.WatchLater.Dir
	a.WatchLater.DirError = ""
	a.markWatchLaterDirty()
	a.ensureWatchLaterFresh()
	if raw == "" {
		a.notifyInfo("已恢复默认稍后再看独立目录")
	} else {
		a.notifyInfo("已保存稍后再看独立目录：" + updated.WatchLater.Dir)
	}
}
