package ui

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

type watchLaterGroupSpec struct {
	Key   string
	Icon  string
	Label string
}

var watchLaterGroups = []watchLaterGroupSpec{
	{Key: service.WatchLaterGroupTodo, Icon: "inbox", Label: "待整理"},
	{Key: service.WatchLaterGroupRescued, Icon: "shield", Label: "仅本地可用"},
	{Key: service.WatchLaterGroupRemoved, Icon: "alert-circle", Label: "账号已取消收藏"},
	{Key: service.WatchLaterGroupCaching, Icon: "download", Label: "缓存中 / 失败"},
}

var (
	watchLaterSortChoices = []settingChoice{
		{"bookmarked_desc", "收藏时间"},
		{"size_desc", "占用空间降序"},
		{"duration_desc", "视频时长（长到短）"},
		{"duration_asc", "视频时长（短到长）"},
	}
	watchLaterDurationChoices = []settingChoice{
		{"", "全部时长"},
		{"short", "5 分钟以内"},
		{"medium", "5–30 分钟"},
		{"long", "30 分钟以上"},
	}
	watchLaterMediaKindChoices = []settingChoice{
		{"", "全部类型"},
		{"video", "视频"},
		{"image", "图文"},
		{"text", "纯文字"},
	}
)

func watchLaterGroupCount(stats service.WatchLaterStatsDTO, group string) int {
	switch group {
	case service.WatchLaterGroupTodo:
		return stats.TodoCount
	case service.WatchLaterGroupRescued:
		return stats.RescuedOrphanCount
	case service.WatchLaterGroupRemoved:
		return stats.RemovedFromAccountCount
	case service.WatchLaterGroupCaching:
		return stats.CachingCount + stats.FailedCount
	default:
		return stats.TotalActive
	}
}

func watchLaterGroupLabel(group string) string {
	for _, g := range watchLaterGroups {
		if g.Key == group {
			return g.Label
		}
	}
	return "全部"
}

// ============================================================================
// Context Sidebar (w >= 1000px)
// ============================================================================

func (a *App) renderWatchLaterPanel(c *ui.Context) {
	stats := a.WatchLater.Stats
	viewMode := normalizeWatchLaterViewMode(a.WatchLater.ViewMode)
	activeGroup := normalizeWatchLaterGroup(a.WatchLater.Group)

	ui.Column(c).Fill().ClipX().Children(func() {
		panelTitle(c, "稍后再看")

		ui.Column(c).FillWidth().Shrink(0).Padding(0, 8, 4, 8).Gap(2).ClipX().Children(func() {
			for _, g := range watchLaterGroups {
				grp := g
				count := watchLaterGroupCount(stats, grp.Key)
				active := viewMode == WatchLaterViewTime && a.WatchLater.AuthorFilter == "" && activeGroup == grp.Key
				clicked := panelItem(c, "稍后再看分组："+grp.Label, active, func() {
					col := ColorTextMuted
					if active {
						col = ColorAccent
					} else if grp.Key == service.WatchLaterGroupRescued && count > 0 {
						col = ColorWarnText
					}
					DrawIcon(c, grp.Icon, 17, col, 1.65)
					panelItemText(c, grp.Label, active)
					if count > 0 {
						cntBg := ColorBgSecondary
						cntCol := ColorTextMuted
						if active {
							cntBg = ColorAccent.Alpha(0.14)
							cntCol = ColorAccent
						} else if grp.Key == service.WatchLaterGroupRescued {
							cntBg = ColorWarnBg
							cntCol = ColorWarnText
						}
						ui.Box(c).Padding(1, 7).Radius(999).Background(cntBg).Shrink(0).Children(func() {
							ui.Text(c, strconv.Itoa(count)).FontSize(11).FontWeight(600).TextColor(cntCol).SingleLine()
						})
					}
				})
				if clicked {
					a.setWatchLaterGroup(grp.Key)
				}
			}

			ui.Box(c).FillWidth().Height(1).Margin(6, 4).Background(ColorBorder)

			a.renderWatchLaterSiteControls(c, true)
			if a.WatchLater.AuthorFilter != "" {
				if panelIconItem(c, "users", "全部作者", "稍后再看全部作者", false) {
					a.setWatchLaterViewMode(WatchLaterViewAuthors)
				}
			}
		})
		if a.WatchLater.showAuthorPanel() && len(a.WatchLater.Authors) > 0 {
			a.renderWatchLaterPanelAuthors(c)
		} else {
			ui.Box(c).Grow(1)
		}

		// Independent Watch-Later disk usage summary.
		ui.Column(c).
			Label("稍后再看独立存储区").
			FillWidth().
			Padding(10, 12).
			BorderWidth(1, 0, 0, 0).
			BorderColor(ColorBorder).
			Background(ColorBgPanel).
			Gap(8).
			Shrink(0).
			ClipX().
			Children(func() {
				usageText := "独立缓存：" + FormatBytes(stats.TotalBytes)
				if stats.SoftLimitGB > 0 {
					usageText += fmt.Sprintf(" / %d GB", stats.SoftLimitGB)
				}
				usageColor := ColorTextMuted
				if stats.SoftLimitReached {
					usageColor = ColorWarnText
				}
				ui.Text(c, usageText).Label("稍后再看占用空间").FontSize(12).FontWeight(600).TextColor(usageColor).SingleLine()

				if stats.SoftLimitGB > 0 {
					limitBytes := float64(stats.SoftLimitGB) * float64(1<<30)
					ratio := float32(0)
					if limitBytes > 0 {
						ratio = float32(min(1.0, max(0.0, float64(stats.TotalBytes)/limitBytes)))
					}
					barCol := ColorAccent
					if stats.SoftLimitReached {
						barCol = ColorDotYellow
					}
					ui.Box(c).FillWidth().Height(4).Radius(2).Background(ColorBorder).Clip().Draw(func(p *ui.Painter, r ui.Rect) {
						if ratio > 0 {
							p.Fill(ui.Rect{X: r.X, Y: r.Y, W: max(4, r.W*ratio), H: r.H}, barCol, 2)
						}
					})
				}
				if stats.SoftLimitReached {
					ui.Text(c, "已达软上限，已暂停自动缓存（绝不自动删文件）").
						FontSize(11).LineHeight(LineHeightCompact).TextColor(ColorWarnText).MaxLines(2)
				}
			})
	})
}

// ============================================================================
// Page Top Bar Actions
// ============================================================================

func (a *App) renderWatchLaterHeaderActions(c *ui.Context) {
	syncing := a.isPending("wl-sync")
	ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
		if a.panelShown {
			if OutlinePillButton(c, "添加链接", "稍后再看添加链接").Shrink(0).Clicked() {
				a.openWatchLaterAddLinkModal()
			}
			pullText := "拉取新收藏"
			if syncing {
				pullText = "同步中…"
			}
			if OutlinePillButton(c, pullText, "拉取新收藏").Shrink(0).Disabled(syncing).Clicked() && !syncing {
				a.syncWatchLaterNow(false)
			}
		} else {
			if OutlinePillButton(c, "添加链接", "稍后再看添加链接").Padding(5, 10).Shrink(0).Clicked() {
				a.openWatchLaterAddLinkModal()
			}
		}

		syncText := "同步最新状态"
		if syncing {
			syncText = "正在同步…"
		}
		if AccentPillButton(c, syncText, "同步最新状态").Shrink(0).Disabled(syncing).Clicked() && !syncing {
			a.syncWatchLaterNow(true)
		}

		open := a.WatchLater.HeaderMenuOpen
		MoreMenuButton(c, "稍后再看更多菜单", 32, &open, func(m *ui.Menu) {
			if m.Item("拉取新收藏（增量）").Disabled(syncing).Chosen() {
				a.syncWatchLaterNow(false)
			}
			if m.Item("添加链接到稍后再看…").Chosen() {
				a.openWatchLaterAddLinkModal()
			}
			m.Separator()
			if m.Item("稍后再看设置…").Chosen() {
				a.SettingsCategory = "watchlater"
				a.Navigate(RouteSettings)
			}
		})
		a.WatchLater.HeaderMenuOpen = open
	})
}

// ============================================================================
// Main Route Body
// ============================================================================

func (a *App) renderWatchLaterRoute(c *ui.Context, width float32) {
	ui.Column(c).Fill().Background(ColorBgMain).ClipX().Children(func() {
		// Narrow window fallback (< 1000px): surface buckets, author view entry, 5-site filter, and disk usage cleanly.
		if !a.panelShown {
			a.renderWatchLaterNarrowControls(c)
		}

		// Live background paced verification task progress banner.
		a.renderWatchLaterVerifyBanner(c)

		// Dedicated caching progress view for "缓存中 / 失败" (no time/author/duration/media/sort toolbar).
		if a.isWatchLaterCachingView() {
			a.renderWatchLaterProgressView(c, width)
			return
		}

		// Sort/filters & search bar (or compact header in author-grouped view).
		a.renderWatchLaterToolbar(c)

		// Contextual batch-cleanup action bar inside the "账号已取消收藏" bucket.
		a.renderWatchLaterRemovedActionBar(c)

		if a.WatchLater.LoadError != "" {
			ui.Box(c).FillWidth().Padding(8, 16, 0, 16).Shrink(0).Children(func() {
				renderErrorBanner(c, "稍后再看加载错误", a.WatchLater.LoadError, func() {
					if OutlinePillButton(c, "重试", "重试加载稍后再看").Clicked() {
						a.scheduleWatchLaterRefresh()
					}
				})
			})
		}

		if normalizeWatchLaterViewMode(a.WatchLater.ViewMode) == WatchLaterViewAuthors {
			a.renderWatchLaterAuthorsView(c, width)
			return
		}
		a.renderWatchLaterTimeList(c, width)
	})
}

func (a *App) renderWatchLaterSiteControls(c *ui.Context, sidebar bool) {
	mode := WatchLaterViewTime
	if a.WatchLater.showAuthorPanel() {
		mode = WatchLaterViewAuthors
	}
	toggle := func() {
		renderSegmentedPills(c, mode, []segmentedChoice{
			{WatchLaterViewTime, "时间线", "稍后再看切换：时间线"},
			{WatchLaterViewAuthors, "按作者", "稍后再看切换：按作者"},
		}, a.setWatchLaterViewMode)
	}
	sites := func() {
		renderThreeSegmentSiteFilter(c, "稍后再看站点筛选：", a.WatchLater.SiteFilter, a.setWatchLaterSiteFilter)
	}
	if sidebar {
		ui.Row(c).FillWidth().Padding(2, 2, 2, 10).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, "站点筛选").FontSize(12).TextColor(ColorTextMuted).SingleLine()
			toggle()
		})
		sites()
		return
	}
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Box(c).Grow(1).Basis(0).Children(sites)
		toggle()
	})
}

func (a *App) renderWatchLaterPanelAuthors(c *ui.Context) {
	authors := a.WatchLater.Authors
	if a.WatchLater.PanelAuthorsListState == nil {
		a.WatchLater.PanelAuthorsListState = &ui.ListState{}
	}
	state := a.WatchLater.PanelAuthorsListState
	state.Key = func(i int) any {
		if i < 0 || i >= len(authors) {
			return i
		}
		return watchLaterAuthorCacheKey(authors[i].Site, authors[i].AuthorUID)
	}
	ui.List(c, state, len(authors), func(i int) {
		if i < 0 || i >= len(authors) {
			return
		}
		author := authors[i]
		name := firstNonEmptyStrUI(author.AuthorName, author.AuthorUniqueID, author.AuthorUID)
		key := watchLaterAuthorCacheKey(author.Site, author.AuthorUID)
		active := a.WatchLater.AuthorFilterSite == author.Site && a.WatchLater.AuthorFilter == author.AuthorUID
		ui.Column(c).FillWidth().Padding(1, 8).Children(func() {
			if panelItem(c, "稍后再看侧栏作者："+key, active, func() {
				mid := parseBilibiliMidUI(author.Site, author.AuthorUID)
				a.renderOfflineAccountAvatar(c, author.Site, name, author.AuthorUID, mid, 24, "", nil)
				ui.Column(c).Grow(1).Gap(1).ClipX().Children(func() {
					col := ColorTextMain
					if active {
						col = ColorAccent
					}
					ui.Text(c, name).FontSize(13).FontWeight(500).TextColor(col).SingleLine()
					ui.Text(c, librarySourceUsageText(author.TotalCount, author.TotalBytes)).FontSize(11).TextColor(ColorTextMuted).SingleLine()
				})
			}) && !active {
				a.filterWatchLaterByAuthor(author.Site, author.AuthorUID, name)
			}
		})
	}).Label("稍后再看侧栏作者列表").Grow(1).FillWidth()
}

func (a *App) renderWatchLaterNarrowControls(c *ui.Context) {
	stats := a.WatchLater.Stats
	viewMode := normalizeWatchLaterViewMode(a.WatchLater.ViewMode)
	activeGroup := normalizeWatchLaterGroup(a.WatchLater.Group)

	ui.Column(c).
		Label("稍后再看窄窗筛选区").
		FillWidth().
		Padding(8, 16).
		Gap(6).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		Background(ColorBgMain).
		Shrink(0).
		ClipX().
		Children(func() {
			a.renderWatchLaterSiteControls(c, false)

			ui.Row(c).FillWidth().Gap(6).Wrap().AlignItems(ui.Center).ClipX().Children(func() {
				for _, g := range watchLaterGroups {
					grp := g
					count := watchLaterGroupCount(stats, grp.Key)
					active := viewMode == WatchLaterViewTime && a.WatchLater.AuthorFilter == "" && activeGroup == grp.Key
					txt := grp.Label
					if count > 0 {
						txt = fmt.Sprintf("%s (%d)", grp.Label, count)
					}
					var btn ui.Element
					if active {
						btn = AccentOutlinePillButton(c, txt, "稍后再看分组："+grp.Label).Padding(4, 10)
					} else {
						btn = OutlinePillButton(c, txt, "稍后再看分组："+grp.Label).Padding(4, 10)
					}
					if btn.Clicked() {
						a.setWatchLaterGroup(grp.Key)
					}
				}
			})

			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
				usageText := "独立缓存：" + FormatBytes(stats.TotalBytes)
				if stats.SoftLimitGB > 0 {
					usageText += fmt.Sprintf(" / %d GB", stats.SoftLimitGB)
				}
				col := ColorTextMuted
				if stats.SoftLimitReached {
					col = ColorWarnText
				}
				ui.Text(c, usageText).Label("稍后再看占用空间").FontSize(12).FontWeight(500).TextColor(col).SingleLine()
				ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().Children(func() {
					if OutlinePillButton(c, "拉取新收藏", "拉取新收藏").Padding(4, 10).Disabled(a.isPending("wl-sync")).Clicked() && !a.isPending("wl-sync") {
						a.syncWatchLaterNow(false)
					}
				})
			})
		})
}

func (a *App) renderWatchLaterVerifyBanner(c *ui.Context) {
	v := a.WatchLater.VerifyStatus
	switch v.State {
	case service.WatchLaterVerifyRunning, service.WatchLaterVerifyPaused:
	case service.WatchLaterVerifyCompleted:
		if v.TaskID == "" || v.TaskID == a.WatchLater.VerifyDismissedTaskID || v.Total == 0 {
			return
		}
	default:
		return
	}

	isRunning := v.State == service.WatchLaterVerifyRunning
	isPaused := v.State == service.WatchLaterVerifyPaused
	ctlBusy := a.isPending("wl-verify-ctl")

	bg := ColorInfoBlueBg
	borderCol := ColorAccent.Alpha(0.28)
	titleCol := ColorAccent
	if isPaused {
		bg = ColorWarnBg
		borderCol = ColorWarnBorder
		titleCol = ColorWarnText
	} else if !isRunning {
		bg = ColorSuccessBg
		borderCol = ColorSuccessBorder
		titleCol = ColorSuccessText
	}

	ui.Box(c).FillWidth().Padding(10, 16, 0, 16).Shrink(0).ClipX().Children(func() {
		ui.Column(c).
			Label("稍后再看逐条核验横幅").
			FillWidth().
			Padding(10, 14).
			Radius(10).
			Background(bg).
			Border(1, borderCol).
			Gap(6).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Grow(1).Shrink(1).ClipX().Children(func() {
						if isRunning {
							ui.Spinner(c).Size(14, 14)
						} else if isPaused {
							DrawIcon(c, "pause", 15, titleCol, 1.8)
						} else {
							DrawIcon(c, "check-circle", 15, titleCol, 1.8)
						}
						var headline string
						switch {
						case isRunning:
							headline = fmt.Sprintf("正在逐条核验失效状态 (%d/%d)", v.Checked, v.Total)
						case isPaused:
							headline = fmt.Sprintf("逐条核验已暂停 (%d/%d)", v.Checked, v.Total)
						default:
							headline = fmt.Sprintf("逐条核验已完成 (%d/%d)", v.Checked, v.Total)
						}
						ui.Text(c, headline).FontSize(13).FontWeight(600).TextColor(titleCol).SingleLine().Shrink(1)
					})
					ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
						if isRunning {
							if OutlinePillButton(c, "暂停", "暂停逐条核验").Padding(4, 12).Disabled(ctlBusy).Clicked() && !ctlBusy {
								a.pauseWatchLaterVerify()
							}
							if DangerOutlinePillButton(c, "取消", "取消逐条核验").Padding(4, 12).Disabled(ctlBusy).Clicked() && !ctlBusy {
								a.cancelWatchLaterVerify()
							}
						} else if isPaused {
							if AccentPillButton(c, "继续", "继续逐条核验").Padding(4, 12).Disabled(ctlBusy).Clicked() && !ctlBusy {
								a.resumeWatchLaterVerify()
							}
							if DangerOutlinePillButton(c, "取消", "取消逐条核验").Padding(4, 12).Disabled(ctlBusy).Clicked() && !ctlBusy {
								a.cancelWatchLaterVerify()
							}
						} else {
							if OutlinePillButton(c, "知道了", "关闭逐条核验完成提示").Padding(4, 12).Clicked() {
								a.WatchLater.VerifyDismissedTaskID = v.TaskID
							}
						}
					})
				})

				var detailParts []string
				if isRunning && strings.TrimSpace(v.CurrentTitle) != "" {
					cur := clampRunes(strings.TrimSpace(v.CurrentTitle), 40)
					if v.CurrentSite != "" {
						cur = siteDisplayNameUI(v.CurrentSite) + " · " + cur
					}
					detailParts = append(detailParts, "当前："+cur)
				}
				if isPaused && strings.TrimSpace(v.PauseReason) != "" {
					detailParts = append(detailParts, "暂停原因："+strings.TrimSpace(v.PauseReason))
				}
				detailParts = append(detailParts, fmt.Sprintf("已取消收藏 %d · 源站已删 %d · 不可访问 %d",
					v.RemovedFromAccount, v.UpstreamDeleted, v.UpstreamUnavailable))
				ui.Text(c, strings.Join(detailParts, " · ")).
					FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)

				if v.Total > 0 && (isRunning || isPaused) {
					frac := float32(min(1.0, max(0.0, float64(v.Checked)/float64(v.Total))))
					barCol := ColorAccent
					if isPaused {
						barCol = ColorDotYellow
					}
					ui.Box(c).FillWidth().Height(4).Radius(2).Background(ColorBgMain).Clip().Draw(func(p *ui.Painter, r ui.Rect) {
						if frac > 0 {
							p.Fill(ui.Rect{X: r.X, Y: r.Y, W: max(4, r.W*frac), H: r.H}, barCol, 2)
						}
					})
				}
			})
	})
}

func (a *App) renderWatchLaterToolbar(c *ui.Context) {
	viewMode := normalizeWatchLaterViewMode(a.WatchLater.ViewMode)
	if viewMode == WatchLaterViewAuthors {
		ui.Row(c).
			Label("稍后再看工具栏").
			FillWidth().
			Padding(10, 16).
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(8).
			BorderWidth(0, 0, 1, 0).
			BorderColor(ColorBorder).
			Background(ColorBgMain).
			Shrink(0).
			ClipX().
			Children(func() {
				ui.Text(c, "按作者聚合").FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				ui.Text(c, fmt.Sprintf("共 %d 位创作者", len(a.WatchLater.Authors))).
					FontSize(12).TextColor(ColorTextMuted).SingleLine()
			})
		return
	}

	ui.Column(c).
		Label("稍后再看工具栏").
		FillWidth().
		Padding(10, 16).
		Gap(8).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		Background(ColorBgMain).
		Shrink(0).
		ClipX().
		Children(func() {
			// Row 1: Optional author filter chip + Sort & Filters.
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
				if a.WatchLater.AuthorFilter != "" {
					chip := ui.ButtonBase(c).
						Label("清除作者筛选").
						Padding(4, 10).
						Radius(999).
						Background(ColorAccentBg).
						Border(1, ColorAccent.Alpha(0.35)).
						Gap(4).
						AlignItems(ui.Center)
					chip.Children(func() {
						ui.Text(c, "作者："+firstNonEmptyStrUI(a.WatchLater.AuthorFilterName, a.WatchLater.AuthorFilter)).
							FontSize(12).FontWeight(600).TextColor(ColorAccent).SingleLine()
						DrawIcon(c, "close", 12, ColorAccent, 1.8)
					})
					if chip.Clicked() {
						a.setWatchLaterViewMode(WatchLaterViewAuthors)
					}
				}

				ui.Row(c).AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
					sortVal := normalizeWatchLaterSort(a.WatchLater.Sort)
					if renderCompactChoiceSelect(c, "稍后再看排序", &sortVal, watchLaterSortChoices) {
						a.setWatchLaterSort(sortVal)
					}
					durVal := a.WatchLater.DurationBucket
					if renderCompactChoiceSelect(c, "稍后再看时长筛选", &durVal, watchLaterDurationChoices) {
						a.setWatchLaterDurationBucket(durVal)
					}
					kindVal := a.WatchLater.MediaKind
					if renderCompactChoiceSelect(c, "稍后再看类型筛选", &kindVal, watchLaterMediaKindChoices) {
						a.setWatchLaterMediaKind(kindVal)
					}
				})
			})

			// Row 2: Search input + total count.
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				inp := ui.TextInput(c, &a.WatchLater.SearchInput).
					Placeholder("搜索标题、作者或备注…").
					Label("稍后再看搜索框").
					Grow(1)
				a.WatchLater.SearchComposing = inp.Composing()
				if !a.WatchLater.SearchComposing && a.WatchLater.CommittedQuery != a.WatchLater.SearchInput {
					a.WatchLater.CommittedQuery = a.WatchLater.SearchInput
					a.reloadWatchLaterForFilterChange()
				}
				if a.WatchLater.SearchInput != "" {
					if OutlinePillButton(c, "清空", "清空稍后再看搜索").Padding(5, 10).Shrink(0).Clicked() {
						a.WatchLater.SearchInput = ""
						a.WatchLater.CommittedQuery = ""
						a.WatchLater.SearchComposing = false
						a.reloadWatchLaterForFilterChange()
					}
				}
				summary := fmt.Sprintf("%s · %d 条", watchLaterGroupLabel(normalizeWatchLaterGroup(a.WatchLater.Group)), a.WatchLater.Total)
				if a.WatchLater.AuthorFilter != "" {
					summary = fmt.Sprintf("共 %d 条", a.WatchLater.Total)
				}
				ui.Text(c, summary).FontSize(12).TextColor(ColorTextMuted).SingleLine().Shrink(0)
			})
		})
}

func (a *App) renderWatchLaterRemovedActionBar(c *ui.Context) {
	if normalizeWatchLaterViewMode(a.WatchLater.ViewMode) != WatchLaterViewTime ||
		normalizeWatchLaterGroup(a.WatchLater.Group) != service.WatchLaterGroupRemoved ||
		a.WatchLater.AuthorFilter != "" {
		return
	}
	scopeText := "全部站点"
	if siteParam := watchLaterSiteParam(a.WatchLater.SiteFilter); siteParam != "" {
		scopeText = siteDisplayNameUI(siteParam)
	}
	canClean := a.WatchLater.Total > 0 || a.WatchLater.Stats.RemovedFromAccountCount > 0
	ui.Row(c).
		Label("账号已取消收藏操作栏").
		FillWidth().
		Padding(8, 16).
		Gap(8).
		Wrap().
		Shrink(0).
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Background(ColorBgPanel).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		ClipX().
		Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(6).Grow(1).Shrink(1).ClipX().Children(func() {
				DrawIcon(c, "alert-circle", 15, ColorTextMuted, 1.8)
				ui.Text(c, fmt.Sprintf("仅清理本机已取消收藏的缓存副本（范围：%s），默认跳过孤本，不改动原平台收藏。", scopeText)).
					FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2).Grow(1).Shrink(1)
			})
			if DangerOutlinePillButton(c, "一键清理账号已取消收藏", "一键清理账号已取消收藏").Padding(5, 12).Shrink(0).Disabled(!canClean).Clicked() && canClean {
				a.openWatchLaterCleanModal(service.WatchLaterCleanModeRemovedFromAccount)
			}
		})
}

func renderCompactChoiceSelect(c *ui.Context, label string, value *string, options []settingChoice) bool {
	names := make([]string, len(options))
	shown := ""
	for i, o := range options {
		names[i] = o.name
		if o.value == *value {
			shown = o.name
		}
	}
	if shown == "" && len(options) > 0 {
		shown = options[0].name
	}
	if ui.Select(c, &shown, names).Label(label).Changed() {
		for _, o := range options {
			if o.name == shown && o.value != *value {
				*value = o.value
				return true
			}
		}
	}
	return false
}

// ============================================================================
// Time View (Virtualized List)
// ============================================================================

func (a *App) renderWatchLaterTimeList(c *ui.Context, width float32) {
	items := a.WatchLater.Items
	if len(items) == 0 {
		ui.Column(c).Grow(1).FillWidth().Center().Padding(32, 20).Gap(10).ClipX().Children(func() {
			if a.WatchLater.Loading {
				ui.Spinner(c).Size(20, 20)
				ui.Text(c, "正在加载稍后再看…").FontSize(13).TextColor(ColorTextMuted).SingleLine()
				return
			}
			DrawIcon(c, "watchlater", 34, ColorTextFaint, 1.5)
			emptyTitle, emptyDesc := watchLaterEmptyStateCopy(normalizeWatchLaterGroup(a.WatchLater.Group), a.WatchLater.CommittedQuery != "" || a.WatchLater.AuthorFilter != "")
			ui.Text(c, emptyTitle).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			ui.Text(c, emptyDesc).FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(3)
			ui.Row(c).Gap(8).Wrap().Justify(ui.Center).Children(func() {
				if OutlinePillButton(c, "添加链接", "空状态添加稍后再看链接").Clicked() {
					a.openWatchLaterAddLinkModal()
				}
				if OutlinePillButton(c, "拉取新收藏", "空状态拉取新收藏").Disabled(a.isPending("wl-sync")).Clicked() && !a.isPending("wl-sync") {
					a.syncWatchLaterNow(false)
				}
			})
		})
		return
	}

	listState := a.WatchLater.ensureListState()
	_, last := listState.Visible()
	if len(items) > 0 && last > 0 && last >= len(items)-4 && a.WatchLater.HasMore && !a.isPending("wl-load-more") {
		a.loadMoreWatchLaterItems()
	}

	listState.Key = func(i int) any {
		if i >= 0 && i < len(items) {
			return items[i].ItemKey
		}
		return "wl-footer"
	}

	totalRows := len(items) + 1
	compact := width < 720
	ui.List(c, listState, totalRows, func(i int) {
		if i < len(items) {
			a.renderWatchLaterItemRow(c, items[i], compact)
			return
		}
		ui.Row(c).FillWidth().Padding(14, 16).Justify(ui.Center).Children(func() {
			if a.WatchLater.HasMore {
				if OutlinePillButton(c, "加载更多", "加载更多稍后再看").Disabled(a.isPending("wl-load-more")).Clicked() {
					a.loadMoreWatchLaterItems()
				}
			} else {
				ui.Text(c, fmt.Sprintf("已显示全部 %d 条", len(items))).FontSize(12).TextColor(ColorTextFaint).SingleLine()
			}
		})
	}).Label("稍后再看条目列表").Grow(1).FillWidth()
}

func watchLaterEmptyStateCopy(group string, filtered bool) (string, string) {
	if filtered {
		return "没有符合当前筛选条件的条目", "可以尝试清空搜索词、切换站点或选择其他状态分组。"
	}
	switch group {
	case service.WatchLaterGroupRescued:
		return "暂无仅本地可用的内容", "原平台已删除或设为私密、但本机仍有缓存的收藏会显示在这里。"
	case service.WatchLaterGroupRemoved:
		return "暂无账号已取消收藏的条目", "点击右上角「同步最新状态」进行全量对账后，在原平台取消收藏的条目会出现在这里方便批量清理。"
	case service.WatchLaterGroupCaching:
		return "当前没有缓存中或失败的条目", "新同步或手动添加的收藏会在后台低优先级自动缓存到本地。"
	default:
		return "待整理的稍后再看收件箱是空的", "可点击「拉取新收藏」同步四站只读收藏源（B 站默认收藏夹 / 抖音收藏 / 微博收藏 / X 书签），或点「添加链接」手动加入。"
	}
}

func (a *App) renderWatchLaterItemRow(c *ui.Context, item service.WatchLaterItemDTO, compact bool) {
	selected := a.WatchLater.SelectedKey == item.ItemKey
	canPlay := item.CacheState == service.WatchLaterCacheCached ||
		item.CacheState == service.WatchLaterCachePartial ||
		item.CacheState == service.WatchLaterCacheLibraryRef
	canPromote := item.CacheState == service.WatchLaterCacheCached || item.CacheState == service.WatchLaterCachePartial
	isVideo := item.MediaKind == "video" || item.Kind == "video" || item.DurationSec > 0
	displayTitle := firstNonEmptyStrUI(item.Title, item.RawID, item.ItemKey)
	authorName := firstNonEmptyStrUI(item.AuthorName, item.AuthorUniqueID, item.AuthorUID, "未知作者")

	thumbW := float32(144)
	thumbH := float32(81)
	if compact {
		thumbW = 104
		thumbH = 60
	}

	bg := ColorBgMain
	borderCol := ColorBorder
	if selected {
		bg = ColorAccentBg.Alpha(0.55)
		borderCol = ColorAccent
	} else if item.RescuedOffline {
		borderCol = ColorWarnBorder
	}

	ui.Box(c).FillWidth().Padding(5, 16).ClipX().Children(func() {
		ui.Row(c).
			Label("稍后再看条目："+item.ItemKey).
			FillWidth().
			Padding(10, 12).
			Radius(12).
			Background(bg).
			Border(1, borderCol).
			Gap(12).
			AlignItems(ui.Start).
			ClipX().
			Children(func() {
				// Left: 16:9 cover thumbnail + duration + bottom resume progress bar.
				bmp := a.lookupWatchLaterBitmapEdge(item.ItemKey, item.CoverRel, gridThumbEdge)
				durText := ""
				if item.DurationSec > 0 {
					durText = FormatDuration(item.DurationSec)
				}
				thumbBtn := ui.ButtonBase(c).
					Label("播放稍后再看："+item.ItemKey).
					Tooltip("播放或查看本机离线内容").
					Size(thumbW, thumbH).
					Radius(10).
					Shrink(0).
					Clip()
				thumbBtn.Children(func() {
					a.renderMediaThumbWithBitmap(c, bmp, item.ItemKey, "", displayTitle, durText, "", isVideo && canPlay, thumbW, thumbH)
					if item.DurationSec > 0 && item.ResumeSec > 0 {
						frac := float32(min(1.0, max(0.03, item.ResumeSec/float64(item.DurationSec))))
						ui.Box(c).Absolute().Left(0).Right(0).Bottom(0).Height(3).Background(ui.RGBA(0, 0, 0, 0.35)).Draw(func(p *ui.Painter, r ui.Rect) {
							p.Fill(ui.Rect{X: r.X, Y: r.Y, W: r.W * frac, H: r.H}, ColorAccent, 0)
						})
					}
				})
				if thumbBtn.Clicked() {
					a.WatchLater.SelectedKey = item.ItemKey
					a.openWatchLaterMedia(item)
				}

				// Center: Title, semantic badges, author/meta line, note/error.
				ui.Column(c).Grow(1).Shrink(1).Gap(5).ClipX().Children(func() {
					titleRow := ui.ButtonBase(c).
						Label("稍后再看标题：" + item.ItemKey).
						FillWidth().
						Justify(ui.Start).
						AlignItems(ui.Start).
						ClipX()
					titleRow.Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
							if item.Pinned {
								ui.Box(c).Padding(1, 6).Radius(999).Background(ColorAccentBg).Shrink(0).Children(func() {
									ui.Text(c, "置顶").FontSize(10).FontWeight(600).TextColor(ColorAccent).SingleLine()
								})
							}
							ui.Text(c, displayTitle).FontSize(14).LineHeight(LineHeightHeading).FontWeight(600).TextColor(ColorTextMain).MaxLines(2).Grow(1).Shrink(1)
						})
					})
					if titleRow.Clicked() {
						a.WatchLater.SelectedKey = item.ItemKey
						a.openWatchLaterMedia(item)
					}

					// Semantic status badges (orphan, removed, library_ref, caching, failed).
					a.renderWatchLaterItemBadges(c, item)

					// Meta line: Author + Site badge + Bookmarked time + Size + Resume status.
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
						authorBtn := ui.ButtonBase(c).Label("稍后再看作者："+item.ItemKey).Padding(1, 4).Radius(4)
						if authorBtn.Hovered() {
							authorBtn.Background(ColorHover)
						}
						authorBtn.Children(func() {
							ui.Text(c, authorName).FontSize(12).FontWeight(500).TextColor(ColorTextMain).SingleLine()
						})
						if authorBtn.Clicked() && item.AuthorUID != "" {
							a.filterWatchLaterByAuthor(item.Site, item.AuthorUID, authorName)
						}
						renderSiteSmallBadgeWithDot(c, item.Site, "稍后再看站点："+item.ItemKey)
						if item.SubscribedOwnerName != "" {
							ui.Text(c, "· 订阅："+item.SubscribedOwnerName).FontSize(11).FontWeight(500).TextColor(ColorAccent).SingleLine()
						}
						if item.BookmarkedAt > 0 {
							ui.Text(c, "· "+FormatRelativeTime(item.BookmarkedAt)).FontSize(12).TextColor(ColorTextMuted).SingleLine()
						}
						if item.SizeBytes > 0 {
							ui.Text(c, "· "+FormatBytes(item.SizeBytes)).FontSize(12).TextColor(ColorTextMuted).SingleLine()
						}
						if resumeTxt := formatWatchLaterResume(item); resumeTxt != "" {
							ui.Text(c, "· "+resumeTxt).FontSize(12).FontWeight(500).TextColor(ColorAccent).SingleLine()
						}
					})

					if strings.TrimSpace(item.Note) != "" {
						ui.Text(c, "备注："+strings.TrimSpace(item.Note)).FontSize(12).TextColor(ColorTextMuted).MaxLines(1)
					}
					if item.CacheState == service.WatchLaterCacheFailed && strings.TrimSpace(item.LastError) != "" {
						ui.Text(c, "缓存失败："+strings.TrimSpace(item.LastError)).FontSize(11).TextColor(ColorError).MaxLines(1)
					}
				})

				// Right: Quick safe action + "⋯" popover menu.
				ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(4).Children(func() {
					if item.CacheState == service.WatchLaterCacheFailed {
						if OutlinePillButton(c, "重试", "重试稍后再看缓存："+item.ItemKey).Padding(4, 10).Clicked() {
							a.retryWatchLaterCache([]string{item.ItemKey})
						}
					} else if item.RescuedOffline && canPromote && !compact {
						if AccentOutlinePillButton(c, "归档媒体库", "孤本快捷归档："+item.ItemKey).Padding(4, 10).Clicked() {
							a.promoteWatchLaterItems([]string{item.ItemKey}, displayTitle)
						}
					}

					open := a.WatchLater.ItemMenuKey == item.ItemKey
					MoreMenuButton(c, "稍后再看条目更多："+item.ItemKey, 30, &open, func(m *ui.Menu) {
						if m.Item("播放 / 查看").Disabled(!canPlay).Chosen() {
							a.openWatchLaterMedia(item)
						}
						if m.Item("移入媒体库（免重下）").Disabled(!canPromote).Chosen() {
							a.promoteWatchLaterItems([]string{item.ItemKey}, displayTitle)
						}
						if item.AuthorUID != "" {
							if item.SubscribedOwnerID != "" {
								if m.Item("打开所属订阅").Chosen() {
									a.openWatchLaterSubscribeForAuthor(item.Site, item.AuthorUID, item.AuthorUniqueID, authorName, nil)
								}
							} else {
								if m.Item("订阅作者并转入").Chosen() {
									a.openWatchLaterSubscribeForAuthor(item.Site, item.AuthorUID, item.AuthorUniqueID, authorName, nil)
								}
							}
							if m.Item("查看作者主页").Chosen() {
								a.openWatchLaterAuthorProfile(item.Site, item.AuthorUID, item.AuthorUniqueID, authorName)
							}
						}
						m.Separator()
						pinLabel := "置顶"
						if item.Pinned {
							pinLabel = "取消置顶"
						}
						if m.Item(pinLabel).Chosen() {
							a.toggleWatchLaterPinned(item)
						}
						if m.Item("编辑备注…").Chosen() {
							a.openWatchLaterNoteModal(item)
						}
						if item.CacheState == service.WatchLaterCacheFailed || item.CacheState == service.WatchLaterCachePartial || item.CacheState == service.WatchLaterCacheQueued {
							if m.Item("重试缓存").Chosen() {
								a.retryWatchLaterCache([]string{item.ItemKey})
							}
						}
						if strings.TrimSpace(item.CanonicalURL) != "" {
							if m.Item("打开原链接").Chosen() {
								a.openExternalURL(item.CanonicalURL)
							}
						}
						m.Separator()
						if m.Item("移出删除").Danger().Chosen() {
							a.requestDeleteWatchLaterItem(item)
						}
					})
					keyedMenuOpen(&a.WatchLater.ItemMenuKey, item.ItemKey, open)
				})
			})
	})
}

func (a *App) renderWatchLaterItemBadges(c *ui.Context, item service.WatchLaterItemDTO) {
	hasAny := item.RescuedOffline ||
		item.RemoteState == service.WatchLaterRemoteRemovedFromAccount ||
		item.RemoteState == service.WatchLaterRemoteMissingUnconfirmed ||
		item.RemoteState == service.WatchLaterRemoteBeyondWindow ||
		item.CacheState == service.WatchLaterCacheLibraryRef ||
		item.CacheState == service.WatchLaterCacheQueued ||
		item.CacheState == service.WatchLaterCacheDownloading ||
		item.CacheState == service.WatchLaterCachePartial ||
		item.CacheState == service.WatchLaterCacheFailed ||
		item.CacheState == service.WatchLaterCacheNeverCachedDead
	if !hasAny {
		return
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
		if item.RescuedOffline {
			ui.Row(c).
				Label("稍后再看孤本标记："+item.ItemKey).
				Padding(2, 8).
				Radius(999).
				Background(ColorWarnBg).
				Border(1, ColorWarnBorder).
				AlignItems(ui.Center).
				Gap(4).
				Shrink(0).
				Children(func() {
					DrawIcon(c, "shield", 12, ColorWarnText, 1.9)
					ui.Text(c, "源站已失效 · 仅本地可用").FontSize(11).FontWeight(600).TextColor(ColorWarnText).SingleLine()
				})
		}
		if item.RemoteState == service.WatchLaterRemoteRemovedFromAccount {
			renderWatchLaterPillBadge(c, "账号已取消收藏", ColorBgSecondary, ColorBorderStrong, ColorTextMuted)
		}
		if item.RemoteState == service.WatchLaterRemoteMissingUnconfirmed {
			renderWatchLaterPillBadge(c, "待逐条核验", ColorInfoBlueBg, ColorAccent.Alpha(0.25), ColorAccent)
		}
		if item.RemoteState == service.WatchLaterRemoteBeyondWindow {
			renderWatchLaterPillBadge(c, "超出列表窗口", ColorBgSecondary, ColorBorder, ColorTextMuted)
		}
		switch item.CacheState {
		case service.WatchLaterCacheLibraryRef:
			renderWatchLaterPillBadge(c, "已在媒体库", ColorSuccessBg, ColorSuccessBorder, ColorSuccessText)
		case service.WatchLaterCacheDownloading:
			pct := int(math.Round(item.CacheProgress * 100))
			renderWatchLaterPillBadge(c, fmt.Sprintf("缓存中 %d%%", pct), ColorInfoBlueBg, ColorAccent.Alpha(0.25), ColorAccent)
		case service.WatchLaterCacheQueued:
			renderWatchLaterPillBadge(c, "排队缓存", ColorBgSecondary, ColorBorder, ColorTextMuted)
		case service.WatchLaterCachePartial:
			renderWatchLaterPillBadge(c, "部分缓存", ColorWarnBg, ColorWarnBorder, ColorWarnText)
		case service.WatchLaterCacheFailed:
			renderWatchLaterPillBadge(c, "缓存失败", ColorErrorBg, ColorErrorBorder, ColorError)
		case service.WatchLaterCacheNeverCachedDead:
			renderWatchLaterPillBadge(c, "源站已失效（未缓存）", ColorErrorBg, ColorErrorBorder, ColorError)
		}
	})
}

func renderWatchLaterPillBadge(c *ui.Context, text string, bg, border, fg ui.Color) {
	ui.Box(c).Padding(2, 8).Radius(999).Background(bg).Border(1, border).Shrink(0).Children(func() {
		ui.Text(c, text).FontSize(11).FontWeight(600).TextColor(fg).SingleLine()
	})
}

func formatWatchLaterResume(item service.WatchLaterItemDTO) string {
	if item.ResumeSec > 1 {
		txt := "看到 " + FormatDuration(int(item.ResumeSec))
		if item.ResumePart > 1 {
			txt = fmt.Sprintf("P%d %s", item.ResumePart, txt)
		}
		return txt
	}
	if item.ResumePage > 1 {
		return fmt.Sprintf("看到第 %d 页", item.ResumePage)
	}
	return ""
}

// ============================================================================
// Author-Grouped Discovery Triage View ("按作者聚合")
// ============================================================================

func (a *App) renderWatchLaterAuthorsView(c *ui.Context, _ float32) {
	authors := a.WatchLater.Authors
	if len(authors) == 0 {
		ui.Column(c).Grow(1).FillWidth().Center().Padding(32, 20).Gap(10).ClipX().Children(func() {
			if a.WatchLater.Loading {
				ui.Spinner(c).Size(20, 20)
				ui.Text(c, "正在按作者聚合稍后再看…").FontSize(13).TextColor(ColorTextMuted).SingleLine()
				return
			}
			DrawIcon(c, "users", 34, ColorTextFaint, 1.5)
			ui.Text(c, "暂无可聚合的创作者").FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			ui.Text(c, "同步收藏或添加内容后，这里会按作者自动汇总条数、体积与孤本，帮你决定是否一键订阅并转入媒体库。").
				FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(3)
		})
		return
	}

	authorsListState := a.WatchLater.ensureAuthorsListState()
	authorsListState.Key = func(i int) any {
		if i >= 0 && i < len(authors) {
			return watchLaterAuthorCacheKey(authors[i].Site, authors[i].AuthorUID)
		}
		return i
	}

	ui.List(c, authorsListState, len(authors), func(i int) {
		if i < 0 || i >= len(authors) {
			return
		}
		a.renderWatchLaterAuthorCard(c, authors[i])
	}).Label("稍后再看作者聚合列表").Grow(1).FillWidth()
}

func (a *App) renderWatchLaterAuthorCard(c *ui.Context, author service.WatchLaterAuthorDTO) {
	authorKey := watchLaterAuthorCacheKey(author.Site, author.AuthorUID)
	name := firstNonEmptyStrUI(author.AuthorName, author.AuthorUniqueID, author.AuthorUID, "未知作者")
	mid := parseBilibiliMidUI(author.Site, author.AuthorUID)
	previews := a.watchLaterAuthorPreviewItems(author.Site, author.AuthorUID)

	borderCol := ColorBorder
	if author.RescuedCount > 0 {
		borderCol = ColorWarnBorder
	}

	ui.Box(c).FillWidth().Padding(6, 16).ClipX().Children(func() {
		ui.Column(c).
			Label("稍后再看作者卡片："+authorKey).
			FillWidth().
			Padding(14).
			Radius(12).
			Background(ColorBgMain).
			Border(1, borderCol).
			Gap(10).
			ClipX().
			Children(func() {
				// Header: Avatar, Name, Site badge, counts & disk usage.
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Wrap().ClipX().Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(10).Grow(1).Shrink(1).ClipX().Children(func() {
						a.renderOfflineAccountAvatar(c, author.Site, name, author.AuthorUID, mid, 42, "", nil)
						ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
								ui.Text(c, name).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine().Shrink(1)
								renderSiteSmallBadgeWithDot(c, author.Site, "")
								if author.Subscribed {
									subTag := "已订阅"
									if author.OwnerSubName != "" {
										subTag = "订阅：" + author.OwnerSubName
									}
									renderWatchLaterPillBadge(c, subTag, ColorAccentBg, ColorAccent.Alpha(0.25), ColorAccent)
								}
								if author.RescuedCount > 0 {
									renderWatchLaterPillBadge(c, fmt.Sprintf("%d 条仅本地可用", author.RescuedCount), ColorWarnBg, ColorWarnBorder, ColorWarnText)
								}
							})
							meta := fmt.Sprintf("共 %d 条（已缓存 %d 条）· 占用 %s", author.TotalCount, author.CachedCount, FormatBytes(author.TotalBytes))
							if author.LatestBookmarkedAt > 0 {
								meta += " · 最近收藏 " + FormatRelativeTime(author.LatestBookmarkedAt)
							}
							ui.Text(c, meta).FontSize(12).TextColor(ColorTextMuted).SingleLine()
						})
					})
					if OutlinePillButton(c, fmt.Sprintf("查看全部 %d 条", author.TotalCount), "按作者筛选查看："+authorKey).Padding(4, 10).Shrink(0).Clicked() {
						a.filterWatchLaterByAuthor(author.Site, author.AuthorUID, name)
					}
				})

				// Preview thumbnails strip (up to 3 items).
				if len(previews) > 0 {
					ui.Row(c).FillWidth().Gap(8).Wrap().ClipX().Children(func() {
						for _, pv := range previews {
							item := pv
							pTitle := firstNonEmptyStrUI(item.Title, item.RawID)
							bmp := a.lookupWatchLaterBitmapEdge(item.ItemKey, item.CoverRel, avatarThumbEdge)
							durText := ""
							if item.DurationSec > 0 {
								durText = FormatDuration(item.DurationSec)
							}
							card := ui.ButtonBase(c).
								Label("作者预览条目："+item.ItemKey).
								Tooltip(pTitle).
								Width(180).
								Padding(6).
								Radius(8).
								Background(ColorBgPanel).
								Border(1, ColorBorder).
								Column().
								Gap(4).
								ClipX()
							if card.Hovered() {
								card.Border(1, ColorAccent)
							}
							card.Children(func() {
								a.renderMediaThumbWithBitmap(c, bmp, item.ItemKey, "", pTitle, durText, "", item.DurationSec > 0, 166, 92)
								ui.Text(c, pTitle).FontSize(12).FontWeight(500).TextColor(ColorTextMain).SingleLine()
							})
							if card.Clicked() {
								a.openWatchLaterMedia(item)
							}
						}
					})
				}

				// 3 crisp Discovery Triage actions (max 1 accent button per card).
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.End).Gap(8).Wrap().ClipX().Children(func() {
					if OutlinePillButton(c, "查看作者主页", "查看作者主页："+authorKey).Clicked() {
						a.openWatchLaterAuthorProfile(author.Site, author.AuthorUID, author.AuthorUniqueID, name)
					}
					if DangerOutlinePillButton(c, "清空该作者", "清空该作者："+authorKey).Clicked() {
						a.openWatchLaterAuthorCleanModal(author)
					}
					if author.Subscribed {
						promoteLabel := "暂无可转入缓存"
						if author.CachedCount > 0 {
							promoteLabel = fmt.Sprintf("转入媒体库全部 %d 条", author.CachedCount)
						}
						if AccentPillButton(c, promoteLabel, "转入作者全部缓存："+authorKey).Disabled(author.CachedCount == 0).Clicked() && author.CachedCount > 0 {
							a.promoteWatchLaterByAuthor(author)
						}
					} else {
						adoptCount := author.CachedCount
						if adoptCount <= 0 {
							adoptCount = author.TotalCount
						}
						subLabel := fmt.Sprintf("订阅并转入全部 %d 条", adoptCount)
						if AccentPillButton(c, subLabel, "订阅并转入作者："+authorKey).Clicked() {
							preset := service.WatchLaterAuthorCountDTO{
								Site:         author.Site,
								AuthorUID:    author.AuthorUID,
								TotalCount:   author.TotalCount,
								CachedCount:  author.CachedCount,
								RescuedCount: author.RescuedCount,
								TotalBytes:   author.TotalBytes,
							}
							a.openWatchLaterSubscribeForAuthor(author.Site, author.AuthorUID, author.AuthorUniqueID, name, &preset)
						}
					}
				})
			})
	})
}
