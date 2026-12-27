package ui

import (
	"fmt"

	"github.com/egoist/mygo/ui"
)

type navItem struct {
	Route string
	Icon  string
	Label string
}

// Main navigation has 7 items (DEC-109 adds Watch Later as the 7th item, with
// zero unread badge per DEC-072); Settings is pinned in the bottom-left rail.
var mainNavItems = []navItem{
	{Route: RouteHome, Icon: "home", Label: "主页"},
	{Route: RouteSubscriptions, Icon: "subscriptions", Label: "订阅"},
	{Route: RouteMine, Icon: "mine", Label: "我的"},
	{Route: RouteParse, Icon: "parse", Label: "解析"},
	{Route: RouteLibrary, Icon: "library", Label: "媒体库"},
	{Route: RouteTasks, Icon: "tasks", Label: "任务"},
	{Route: RouteWatchLater, Icon: "watchlater", Label: "稍后再看"},
}

func (a *App) activeWorkCount() int {
	n := 0
	for _, t := range a.Tasks {
		if t.Status == "running" || t.Status == "queued" {
			n++
		}
	}
	for _, e := range a.WatchLater.TasksSnapshot.Active {
		if e.Status == "running" || e.Status == "queued" {
			n++
		}
	}
	return n
}

// renderCenterColumn draws the page: a top bar (back, title, and the
// page's actions) that never scrolls, then the page body.
func (a *App) renderCenterColumn(c *ui.Context, width float32) {
	// Under the hidden title bar the top bar moves the window and keeps its
	// controls clear of the window buttons.
	rightPad := float32(16)
	if a.titleBar.Right > 0 {
		rightPad = max(rightPad, a.titleBar.Right+8-a.pageGapRight)
	}
	ui.Column(c).
		Label("页面顶部栏").
		FillWidth().
		Padding(10, rightPad, 10, 16).
		Gap(8).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		Background(ColorBgMain).
		Shrink(0).
		ClipX().
		DragWindow().
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
				ui.Row(c).AlignItems(ui.Center).Gap(10).Grow(1).ClipX().Children(func() {
					if a.CurrentRoute == RouteVideo || a.CurrentRoute == RouteUser ||
						a.CurrentRoute == RouteDouyinWork || a.CurrentRoute == RouteDouyinUser ||
						a.CurrentRoute == RouteWeiboPost || a.CurrentRoute == RouteWeiboUser ||
						a.CurrentRoute == RouteXPost || a.CurrentRoute == RouteXUser || a.CurrentRoute == RouteXList ||
						a.CurrentRoute == RouteLibraryItem ||
						(a.CurrentRoute == RouteLibrary && a.Transfer.ImportPage) ||
						(a.CurrentRoute == RouteSubscriptions && a.SubDetailOpen) ||
						(a.CurrentRoute == RouteHome && a.HomeActorFilter != nil) ||
						(a.CurrentRoute == RouteMine && !a.panelShown && a.mineShowsList()) ||
						(a.CurrentRoute == RouteLogin && a.backend.HasAnyLogin()) {
						backLabel := "返回"
						if a.CurrentRoute == RouteSubscriptions && a.SubDetailOpen {
							backLabel = "返回订阅列表"
						} else if a.CurrentRoute == RouteHome && a.HomeActorFilter != nil {
							backLabel = "返回主页时间线"
						} else if a.CurrentRoute == RouteMine {
							backLabel = "返回我的功能列表"
						} else if a.CurrentRoute == RouteLibrary {
							backLabel = "返回媒体库"
						}
						backBtn := ui.ButtonBase(c).
							Label(backLabel).
							Tooltip(backLabel).
							Size(34, 34).
							Radius(999).
							Center()
						if backBtn.Hovered() {
							backBtn.Background(ColorHover)
						}
						backBtn.Children(func() {
							DrawIcon(c, "arrow-left", 18, ColorTextMain, 2.0)
						})
						if backBtn.Clicked() {
							if a.CurrentRoute == RouteHome && a.HomeActorFilter != nil {
								a.closeHomeActorFeed()
							} else if a.CurrentRoute == RouteMine {
								a.Mine.Picker = true
							} else if a.CurrentRoute == RouteLibrary {
								a.Transfer.ImportPage = false
							} else if a.CurrentRoute == RouteSubscriptions && a.SubDetailOpen {
								a.SubDetailOpen = false
								a.SubManageMenuOpen = false
								a.SubManageModalMode = ""
								a.SubFeedAccountKey = ""
							} else {
								a.NavigateBack()
							}
						}
					}
					if a.CurrentRoute == RouteHome && a.HomeActorFilter != nil {
						actor := *a.HomeActorFilter
						a.renderAccountAvatar(c, actor.Site, actor.Name, actor.UID, actor.Mid, 28, a.isActorLive(actor), "", nil, actor.Face)
					}
					ui.Text(c, a.routeTitle()).FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine().Shrink(1)
					// Never show unrelated background loading state on RouteParse; keep it inline so the top bar height stays fixed.
					if a.hasForegroundPending() && a.CurrentRoute != RouteParse {
						ui.Text(c, "正在加载…").Label("请求进行中").FontSize(12).TextColor(ColorInfoBlue).SingleLine().Shrink(0)
					}
				})
				a.renderRouteHeaderActions(c)
			})
		})

	// Without the context panel (a narrow window), the site filter and people
	// with updates appear above the timeline.
	if a.CurrentRoute == RouteHome && !a.panelShown && a.backend.HasAnyLogin() {
		if a.HomeActorFilter == nil {
			ui.Row(c).
				FillWidth().
				Padding(8, 16).
				BorderWidth(0, 0, 1, 0).
				BorderColor(ColorBorder).
				Background(ColorBgMain).
				Shrink(0).
				Children(func() {
					renderThreeSegmentSiteFilter(c, "主页站点筛选：", a.FeedSiteFilter, a.setFeedSiteFilter)
				})
		}
		a.renderHomeUpdatedAvatarsRow(c)
	}

	// Center Body (Virtualized list on /home, or scrollable container on other routes)
	switch a.CurrentRoute {
	case RouteHome:
		a.renderHomeRoute(c)
	case RouteSubscriptions:
		a.renderSubscriptionsRoute(c)
	case RouteMine:
		a.renderMineRoute(c, width)
	case RouteParse:
		a.renderParseRoute(c, width)
	case RouteVideo:
		a.renderVideoRoute(c)
	case RouteUser:
		a.renderUserRoute(c)
	case RouteDouyinWork:
		_, winH := c.Size()
		a.renderDouyinWorkRoute(c, winH)
	case RouteDouyinUser:
		a.renderDouyinUserRoute(c, width)
	case RouteWeiboPost:
		_, winH := c.Size()
		a.renderWeiboPostRoute(c, winH)
	case RouteWeiboUser:
		a.renderWeiboUserRoute(c)
	case RouteXPost:
		_, winH := c.Size()
		a.renderXPostRoute(c, winH)
	case RouteXUser:
		a.renderXUserRoute(c)
	case RouteXList:
		a.renderXListRoute(c)
	case RouteLibrary:
		a.renderLibraryRoute(c)
	case RouteLibraryItem:
		_, winH := c.Size()
		a.renderLibraryItemRoute(c, winH)
	case RouteTasks:
		a.renderTasksRoute(c)
	case RouteWatchLater:
		a.renderWatchLaterRoute(c, width)
	case RouteSettings:
		a.renderSettingsRoute(c)
	case RouteLogin:
		a.renderLoginRoute(c)
	default:
		a.renderHomeRoute(c)
	}
}

func (a *App) routeTitle() string {
	switch a.CurrentRoute {
	case RouteHome:
		if a.HomeActorFilter != nil && a.HomeActorFilter.Name != "" {
			return a.HomeActorFilter.Name
		}
		return "主页"
	case RouteSubscriptions:
		if a.SubDetailOpen && a.SelectedSubID != "" {
			for _, s := range a.Subscriptions {
				if s.ID == a.SelectedSubID && s.Name != "" {
					return s.Name
				}
			}
			return "订阅详情"
		}
		if a.SubChecksOpen {
			return "检查计划"
		}
		return "订阅"
	case RouteMine:
		return a.mineTitle()
	case RouteParse:
		return "解析"
	case RouteVideo:
		if a.Opening != nil {
			if a.Opening.Kind == "dynamic" {
				return "动态"
			}
			return "视频"
		}
		if a.CurrentLibraryDetail != nil && a.CurrentLibraryDetail.Kind == "live" {
			return "直播录像"
		}
		if a.CurrentLibraryDetail != nil && a.CurrentLibraryDetail.Kind == "dynamic" {
			return "动态"
		}
		if a.CurrentDynamic != nil && a.CurrentVideo == nil {
			return "动态"
		}
		return "视频"
	case RouteUser:
		if a.Opening != nil {
			return firstNonEmptyStrUI(a.Opening.AuthorName, "UP 主空间")
		}
		if a.CurrentUser != nil && a.CurrentUser.Name != "" {
			return a.CurrentUser.Name
		}
		return "UP 主空间"
	case RouteDouyinWork:
		if a.CurrentLibraryDetail != nil && a.CurrentLibraryDetail.Kind == "live" {
			return "直播录像"
		}
		if (a.Opening != nil && (a.Opening.Kind == "note" || a.Opening.Kind == "dynamic")) ||
			(a.CurrentDouyinWork != nil && a.CurrentDouyinWork.Kind == "note") ||
			(a.CurrentLibraryDetail != nil && a.CurrentLibraryDetail.Kind == "dynamic") {
			return "图文"
		}
		return "视频"
	case RouteDouyinUser:
		if a.Opening != nil {
			return firstNonEmptyStrUI(a.Opening.AuthorName, "抖音作者")
		}
		if a.CurrentDouyinUser != nil && a.CurrentDouyinUser.Nickname != "" {
			return a.CurrentDouyinUser.Nickname
		}
		return "抖音作者"
	case RouteWeiboPost:
		if a.Opening != nil {
			if a.Opening.Kind == "video" {
				return "微博视频"
			}
			return "微博"
		}
		if a.CurrentWeiboPost == nil && a.CurrentWeiboVideo != nil {
			return "微博视频"
		}
		return "微博"
	case RouteWeiboUser:
		if a.Opening != nil {
			return firstNonEmptyStrUI(a.Opening.AuthorName, "微博用户")
		}
		if a.CurrentWeiboUser != nil && a.CurrentWeiboUser.ScreenName != "" {
			return a.CurrentWeiboUser.ScreenName
		}
		return "微博用户"
	case RouteXPost:
		if a.CurrentXPost != nil && a.CurrentXPost.Article != nil && a.CurrentXPost.Article.HasFullContent() {
			return "文章"
		}
		return "帖子"
	case RouteXUser:
		if a.Opening != nil {
			return firstNonEmptyStrUI(a.Opening.AuthorName, "X 用户")
		}
		if a.CurrentXUser != nil {
			return firstNonEmptyStrUI(a.CurrentXUser.Name, a.CurrentXUser.ScreenName, "X 用户")
		}
		return "X 用户"
	case RouteXList:
		if a.Opening != nil {
			return firstNonEmptyStrUI(a.Opening.Title, "X 列表")
		}
		if a.XList.List != nil {
			return firstNonEmptyStrUI(a.XList.List.Name, "X 列表")
		}
		return "X 列表"
	case RouteLibrary:
		if a.Transfer.ImportPage {
			return "导入"
		}
		return "媒体库"
	case RouteLibraryItem:
		if a.CurrentLibraryDetail != nil {
			switch a.CurrentLibraryDetail.Kind {
			case "live":
				return "直播录像"
			case "note":
				return "图文"
			case "dynamic":
				if normalizeSiteIDUI(a.CurrentLibraryDetail.Site) == "x" {
					if a.CurrentLibraryDetail.Article != nil {
						return "文章"
					}
					return "帖子"
				}
				if normalizeSiteIDUI(a.CurrentLibraryDetail.Site) == "weibo" {
					return "微博"
				}
				if normalizeSiteIDUI(a.CurrentLibraryDetail.Site) == "douyin" || len(a.CurrentLibraryDetail.NotePages) > 0 {
					return "图文"
				}
				return "动态"
			}
		}
		return "视频"
	case RouteTasks:
		return "任务"
	case RouteWatchLater:
		return "稍后再看"
	case RouteSettings:
		return settingsCategoryLabel(a.SettingsCategory)
	case RouteLogin:
		switch normalizeSiteIDUI(a.LoginSite) {
		case "douyin":
			return "登录抖音"
		case "weibo":
			return "登录微博"
		case "x":
			return "登录 X"
		default:
			return "登录哔哩哔哩"
		}
	default:
		return "TRACE"
	}
}

func (a *App) renderRouteHeaderActions(c *ui.Context) {
	switch a.CurrentRoute {
	case RouteHome:
		if !a.backend.HasAnyLogin() {
			return
		}
		a.dateButton(c, &a.homeDates, "主页日期筛选")
		running := a.HomeRefreshRunning || a.isPending("home-refresh")
		btn := ui.ButtonBase(c).
			Label("主页刷新").
			Tooltip("刷新").
			Size(34, 34).
			Radius(999).
			Center().
			Shrink(0).
			Disabled(running)
		if btn.Hovered() && !running {
			btn.Background(ColorHover)
		}
		btn.Children(func() {
			if running {
				ui.Spinner(c).Size(15, 15)
				return
			}
			col := ColorTextMuted
			if btn.Hovered() {
				col = ColorTextMain
			}
			DrawIcon(c, "refresh", 16, col, 1.8)
		})
		if btn.Clicked() && !running {
			a.refreshHomeFromDisk()
		}
	case RouteMine:
		a.renderMineHeaderActions(c)
	case RouteSubscriptions:
		if a.SubDetailOpen || a.SubChecksOpen {
			return
		}
		ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
			checkingUpdates := a.isPending("check-updates")
			if checkingUpdates {
				ui.Text(c, fmt.Sprintf("正在检查 %d / %d", a.CheckDone, a.CheckTotal)).FontSize(12).FontWeight(600).TextColor(ColorInfoBlue).SingleLine()
				if OutlinePillButton(c, "取消", "立即检查更新").Clicked() {
					a.backend.CancelSubscriptionCheck()
				}
			}
			if AccentPillButton(c, "添加订阅", "添加订阅").Clicked() {
				a.AddSubPreset.ResetDefault()
				a.AddSubDialogOpen = true
			}
			open := a.SubMoreMenuOpen
			MoreMenuButton(c, "订阅更多菜单", 32, &open, func(m *ui.Menu) {
				if m.Item("检查全部").Disabled(checkingUpdates).Chosen() {
					a.checkAllSubscriptions()
				}
				if m.Item("从关注列表导入").Chosen() {
					a.openImportFollowingsModal()
				}
				if m.Item("批量设置缓存标签…").Chosen() {
					a.openMultiTagBatchDialog()
				}
				m.Separator()
				if m.Item("导出订阅…").Chosen() {
					a.openSubExport()
				}
				if m.Item("导入订阅…").Chosen() {
					a.openSubImport()
				}
			})
			a.SubMoreMenuOpen = open
		})
	case RouteLibrary:
		if !a.Transfer.ImportPage {
			ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
				if a.LibrarySelectMode {
					if AccentOutlinePillButton(c, "多选", "媒体库多选").Clicked() {
						a.exitLibrarySelectMode()
					}
				} else {
					if OutlinePillButton(c, "多选", "媒体库多选").Clicked() {
						a.enterLibrarySelectMode()
					}
				}
				a.renderLibraryMoreMenu(c)
			})
		}
	case RouteTasks:
		if a.effectiveTasksSection() != TasksSectionActive {
			return
		}
		ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
			checkingUpgrades := a.isPending("upgrade-check")
			btnText := "检查画质更新"
			if checkingUpgrades {
				btnText = fmt.Sprintf("检查 %d/%d · 取消", a.UpgradeDone, a.UpgradeTotal)
			}
			if OutlinePillButton(c, btnText, "检查画质升级").Clicked() {
				if checkingUpgrades {
					if a.upgradeCancel != nil {
						a.upgradeCancel()
					}
				} else {
					a.checkQualityUpgrades()
				}
			}
		})
	case RouteWatchLater:
		a.renderWatchLaterHeaderActions(c)
	}
}

// finishTaskAction shows a sanitized failed task action and logs the raw error.
// It refreshes only the task & queue lists rather than triggering a full RefreshData.
func (a *App) finishTaskAction(err error) {
	a.TaskActionError = ""
	if err != nil {
		a.backend.LogUserError(err)
		a.TaskActionError = "操作没有完成：" + userErrorText(err)
	}
	a.cacheStateRev++
	a.refreshTasks()
}

// renderOpening shows the page of a link being opened with what the clicked
// card knew, then the failure and a retry if OpenLink fails.
func (a *App) renderOpening(c *ui.Context) {
	p := a.Opening
	ui.Row(c).Label("正在打开").FillWidth().AlignItems(ui.Center).Gap(10).ClipX().Children(func() {
		if p.Mid > 0 || p.AuthorUID != "" || p.AuthorName != "" {
			a.renderAccountAvatar(c, p.Site, firstNonEmptyStrUI(p.AuthorName, "UP"), p.AuthorUID, p.Mid, 42, false, "", nil)
		}
		ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
			if p.AuthorName != "" {
				ui.Text(c, p.AuthorName).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			}
			if p.Err == "" {
				ui.Row(c).AlignItems(ui.Center).Gap(6).Children(func() {
					ui.Spinner(c).Size(14, 14)
					ui.Text(c, "正在打开…").FontSize(12).TextColor(ColorTextMuted).SingleLine()
				})
			}
		})
	})
	if p.Title != "" {
		ui.Text(c, p.Title).FontSize(18).LineHeight(LineHeightHeading).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
	}
	if p.Kind == "video" {
		a.renderMediaThumb(c, "", "", p.Title, p.Duration, "", false, 0, 300, p.CoverURL)
	}
	if p.Err != "" {
		renderErrorBanner(c, "", p.Err, func() {
			if OutlinePillButton(c, "重试", "重试打开").Clicked() {
				a.RetryOpening()
			}
		})
	}
}
