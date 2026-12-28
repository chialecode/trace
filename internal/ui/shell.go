package ui

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"trace.invalid/trace/internal/brandicon"
	"trace.invalid/trace/internal/credential"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/uistate"
	"github.com/egoist/mygo/ui"
)

// The window is an icon rail, a context panel for the page, and the page
// (docs/ui.md §1): the rail and the panel never scroll with the page.
const railWidth = 52

// contextPanelWidth is the width of the panel beside the rail on the current
// route, or 0 when the route has none or the window is too narrow for one.
// Settings keeps its categories at any width, as icons when narrow.
func (a *App) contextPanelWidth(w float32) float32 {
	switch a.CurrentRoute {
	case RouteSettings:
		if w >= 1000 {
			return 232
		}
		return 72
	case RouteHome, RouteSubscriptions, RouteMine, RouteLibrary, RouteLibraryItem, RouteTasks, RouteWatchLater, RouteParse, RouteVideo, RouteUser, RouteDouyinWork, RouteDouyinUser, RouteWeiboPost, RouteWeiboUser, RouteXPost, RouteXUser, RouteXList:
		if w >= 1280 {
			return 272
		}
		if w >= 1000 {
			return 240
		}
	}
	return 0
}

// pageWidth keeps posts and details at a readable width in a wide window;
// grids and lists of rows use the whole width.
func (a *App) pageWidth(contentW float32) float32 {
	switch a.CurrentRoute {
	case RouteHome, RouteVideo, RouteUser, RouteDouyinWork, RouteWeiboPost, RouteWeiboUser, RouteXPost, RouteXUser, RouteXList, RouteLibraryItem, RouteLogin:
		return min(contentW, 680)
	case RouteSubscriptions:
		if a.SubDetailOpen {
			return min(contentW, 680)
		}
	case RouteSettings:
		if a.SettingsCategory == "rules" {
			return min(contentW, 1280)
		}
		return min(contentW, 860)
	case RouteLibrary:
		if a.Transfer.ImportPage {
			return min(contentW, 760)
		}
	case RouteMine:
		// Rows read like the user page's uploads; the Douyin grid uses the width.
		if !mineIsWorkGrid(a.Mine.Site, a.Mine.Kind) || !a.mineShowsList() {
			return min(contentW, 680)
		}
	}
	return contentW
}

// primaryAccountSummary picks the primary signed-in account (Bilibili first,
// then Douyin, then Weibo, then X), falling back to an expired account when none is signed in.
func (a *App) primaryAccountSummary() (acct credential.Status, acctSite, uid, name, tip string) {
	order := []string{"bilibili", "douyin", "weibo", "x"}
	statuses := make([]credential.Status, len(order))
	for i, s := range order {
		statuses[i] = a.backend.StatusOf(s)
	}
	acct, acctSite = statuses[0], order[0]
	found := false
	for i, st := range statuses {
		if st.LoggedIn {
			acct, acctSite = st, order[i]
			found = true
			break
		}
	}
	if !found {
		for i, st := range statuses {
			if st.State == "expired" {
				acct, acctSite = st, order[i]
				break
			}
		}
	}
	uid = firstNonEmptyStrUI(acct.SecUID, acct.UID)
	name = acct.Uname
	switch {
	case name != "":
	case acct.LoggedIn && acctSite == "bilibili":
		name = fmt.Sprintf("UID %d", acct.Mid)
	case acct.LoggedIn && acctSite == "douyin":
		name = firstNonEmptyStrUI(acct.UniqueID, acct.UID, "抖音账号")
	case acct.LoggedIn && acctSite == "weibo":
		name = firstNonEmptyStrUI(acct.UID, "微博账号")
	case acct.LoggedIn && acctSite == "x":
		if h := strings.TrimPrefix(strings.TrimSpace(acct.UniqueID), "@"); h != "" {
			name = "@" + h
		} else {
			name = firstNonEmptyStrUI(acct.UID, "X 账号")
		}
	case acct.State == "expired":
		name = "登录已过期"
	default:
		name = "未登录"
	}
	tip = name
	if acctSite == "bilibili" && acct.Mid > 0 {
		tip = fmt.Sprintf("%s (UID %d)", name, acct.Mid)
	} else if acctSite == "douyin" && acct.UniqueID != "" {
		tip = fmt.Sprintf("%s (抖音号 %s)", name, acct.UniqueID)
	} else if acctSite == "weibo" && acct.UID != "" {
		tip = fmt.Sprintf("%s (UID %s)", name, acct.UID)
	} else if acctSite == "x" {
		if h := strings.TrimPrefix(strings.TrimSpace(acct.UniqueID), "@"); h != "" {
			tip = fmt.Sprintf("%s (@%s)", name, h)
		} else if acct.UID != "" {
			tip = fmt.Sprintf("%s (ID %s)", name, acct.UID)
		}
	}
	return acct, acctSite, uid, name, tip
}

// Use a 2x bitmap for high-DPI displays and share it across frames.
var railLogo = sync.OnceValue(func() *ui.Bitmap {
	return ui.NewBitmap(brandicon.Draw(64, brandicon.Options{}))
})

type navDrag string

func orderedNavItems(routes []string) []navItem {
	remaining := slices.Clone(mainNavItems)
	result := make([]navItem, 0, len(remaining))
	for _, route := range routes {
		i := slices.IndexFunc(remaining, func(n navItem) bool { return n.Route == route })
		if i >= 0 {
			result = append(result, remaining[i])
			remaining = slices.Delete(remaining, i, i+1)
		}
	}
	return append(result, remaining...)
}

func (a *App) saveNavOrder(items []navItem) {
	var routes []string
	for _, n := range items {
		routes = append(routes, n.Route)
	}
	if _, err := a.backend.MutateUIState(func(st *uistate.State) { st.NavOrder = routes }); err != nil {
		a.showError(err)
		return
	}
	a.navItems = orderedNavItems(routes)
}

// renderRail draws the icon rail: the pages, then the account and Settings
// at the bottom. Every entry is an icon with its name as tooltip and label.
func (a *App) renderRail(c *ui.Context) {
	workCount := a.activeWorkCount()
	// The mark sits level with the panel's title, in the strip that moves
	// the window under a hidden title bar (it is not a button), so the
	// first page button lines up with the panel's first row.
	ui.Column(c).Fill().Padding(12, 0, 12, 0).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
		ui.Column(c).AlignItems(ui.Center).Gap(6).Children(func() {
			ui.Image(c, railLogo()).Label("TRACE 标志").Size(40, 32).Fit(ui.Contain)
			items := a.navItems
			if len(items) == 0 {
				items = mainNavItems
			}
			for i, item := range items {
				nav := item
				active := a.CurrentRoute == nav.Route ||
					(nav.Route == RouteLibrary && a.CurrentRoute == RouteLibraryItem) ||
					(nav.Route == RouteParse && (a.CurrentRoute == RouteVideo || a.CurrentRoute == RouteUser || a.CurrentRoute == RouteDouyinWork || a.CurrentRoute == RouteDouyinUser || a.CurrentRoute == RouteWeiboPost || a.CurrentRoute == RouteWeiboUser || a.CurrentRoute == RouteXPost || a.CurrentRoute == RouteXUser || a.CurrentRoute == RouteXList))
				badge := 0
				tip := nav.Label
				if nav.Route == RouteTasks {
					badge = workCount
					if badge > 0 {
						tip = fmt.Sprintf("任务 · %d 个下载排队或进行中", badge)
					}
				}
				button := railButtonTip(c.Key(nav.Route), nav.Icon, nav.Label, tip, active, badge).Drag(navDrag(nav.Route))
				if drag, ok := ui.DragOver[navDrag](button); ok && string(drag) != nav.Route {
					button.Background(ColorAccentBg).Border(2, ColorAccent)
				}
				if drag, ok := ui.Drop[navDrag](button); ok {
					from := slices.IndexFunc(items, func(n navItem) bool { return n.Route == string(drag) })
					if from >= 0 && from != i {
						next := slices.Delete(slices.Clone(items), from, from+1)
						a.saveNavOrder(slices.Insert(next, i, items[from]))
					}
				} else if button.Clicked() {
					a.Navigate(nav.Route)
				}
			}
		})

		acct, acctSite, acctUID, name, tip := a.primaryAccountSummary()
		expiredSites := a.expiredAccountSites()
		avatarLabel := "账号：" + tip
		avatarTooltip := avatarLabel
		if len(expiredSites) > 0 {
			avatarTooltip = accountExpiryTooltip(expiredSites)
		}
		openAccountTarget := func() {
			if a.backend.HasAnyLogin() || len(expiredSites) > 0 {
				a.SettingsCategory = "account"
				a.Navigate(RouteSettings)
			} else {
				a.Navigate(RouteLogin)
			}
		}
		ui.Column(c).AlignItems(ui.Center).Gap(10).Children(func() {
			ui.Box(c).Size(36, 36).Center().Children(func() {
				el := a.renderAccountAvatar(c, acctSite, name, acctUID, acct.Mid, 32, false, avatarLabel, openAccountTarget, acct.Face)
				if len(expiredSites) > 0 {
					el.Tooltip(avatarTooltip)
					badgeBtn := ui.ButtonBase(c).
						Label("账号失效提示").
						Tooltip(avatarTooltip).
						Absolute().
						Top(0).
						Right(0).
						Size(14, 14).
						Radius(7).
						Background(ColorDotRed).
						Border(1.5, ColorBgRail).
						Center()
					badgeBtn.Children(func() {
						ui.Text(c, "!").FontSize(9).FontWeight(700).TextColor(ColorWhite).SingleLine()
					})
					if badgeBtn.Clicked() {
						openAccountTarget()
					}
				}
			})
			if railButton(c, "settings", "设置", a.CurrentRoute == RouteSettings, 0) {
				a.Navigate(RouteSettings)
			}
		})
	})
}

func railButton(c *ui.Context, icon, label string, active bool, badge int) bool {
	return railButtonTip(c, icon, label, label, active, badge).Clicked()
}

// railButtonTip is railButton with a tooltip that can explain the mark.
func railButtonTip(c *ui.Context, icon, label, tooltip string, active bool, badge int) ui.Element {
	btn := ui.ButtonBase(c).Label(label).Tooltip(tooltip).Size(40, 40).Radius(10).Center()
	if active {
		btn.Background(ColorAccentBg)
	} else if btn.Hovered() {
		btn.Background(ColorHover)
	}
	btn.Children(func() {
		DrawNavIcon(c, icon, active)
		if badge > 0 {
			text := strconv.Itoa(badge)
			if badge > 99 {
				text = "99+"
			}
			ui.Box(c).Absolute().Top(3).Right(1).Padding(1, 5).Radius(999).Background(ColorAccent).Children(func() {
				ui.Text(c, text).FontSize(10).FontWeight(600).TextColor(ColorWhite).SingleLine()
			})
		}
	})
	return btn
}

// renderContextPanel draws the panel beside the rail: what to look at
// within the page, as the folders of a library or a chat list.
func (a *App) renderContextPanel(c *ui.Context, width float32) {
	switch a.CurrentRoute {
	case RouteSettings:
		a.renderSettingsSidebar(c, width < 100)
	case RouteHome:
		a.renderHomePanel(c)
	case RouteSubscriptions:
		a.renderSubscriptionsPanel(c)
	case RouteLibrary, RouteLibraryItem:
		a.renderLibraryPanel(c)
	case RouteTasks:
		a.renderTasksPanel(c)
	case RouteWatchLater:
		a.renderWatchLaterPanel(c)
	case RouteMine:
		a.renderMinePanel(c)
	case RouteParse, RouteVideo, RouteUser, RouteDouyinWork, RouteDouyinUser, RouteWeiboPost, RouteWeiboUser, RouteXPost, RouteXUser, RouteXList:
		a.renderHistoryPanel(c)
	}
}

func panelTitle(c *ui.Context, text string) {
	ui.Row(c).FillWidth().Padding(18, 18, 10, 18).Shrink(0).Children(func() {
		ui.Text(c, text).FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine()
	})
}

func panelSection(c *ui.Context, text string) {
	ui.Row(c).FillWidth().Padding(14, 10, 4, 10).Children(func() {
		ui.Text(c, text).FontSize(12).FontWeight(500).TextColor(ColorTextMuted).SingleLine()
	})
}

// panelItem is one row of the panel: an icon or avatar and a name, the
// chosen one tinted with the accent.
func panelItem(c *ui.Context, label string, active bool, content func()) bool {
	btn := ui.ButtonBase(c).Label(label).FillWidth().Radius(8).Padding(7, 10).Gap(10).AlignItems(ui.Center).Justify(ui.Start).ClipX()
	if active {
		btn.Background(ColorAccentBg)
	} else if btn.Hovered() {
		btn.Background(ColorHover)
	}
	btn.Children(content)
	return btn.Clicked()
}

func panelItemText(c *ui.Context, text string, active bool) {
	t := ui.Text(c, text).FontSize(14).FontWeight(500).SingleLine().Grow(1)
	if active {
		t.TextColor(ColorAccent)
	} else {
		t.TextColor(ColorTextMain)
	}
}

func panelIconItem(c *ui.Context, icon, text, label string, active bool) bool {
	return panelItem(c, label, active, func() {
		col := ColorTextMuted
		if active {
			col = ColorAccent
		}
		DrawIcon(c, icon, 18, col, 1.6)
		panelItemText(c, text, active)
	})
}

// renderHomePanel: the whole timeline, the 3-segment site filter right below
// "全部动态", then the subscriptions without any section title:
// live first (ringed), then unread (a dot), then read. The list is
// virtualized for a thousand subscriptions.
func (a *App) renderHomePanel(c *ui.Context) {
	ui.Column(c).Fill().ClipX().Children(func() {
		panelTitle(c, "主页")
		ui.Column(c).FillWidth().Padding(0, 8, 4, 8).Gap(2).Shrink(0).ClipX().Children(func() {
			if panelIconItem(c, "home", "全部动态", "主页全部动态", a.HomeActorFilter == nil) && a.HomeActorFilter != nil {
				a.closeHomeActorFeed()
			}
			ui.Row(c).FillWidth().Padding(4, 2, 2, 2).Children(func() {
				renderThreeSegmentSiteFilter(c, "主页站点筛选：", a.FeedSiteFilter, func(next string) {
					a.setFeedSiteFilter(next)
				})
			})
		})
		rows := a.homeSubscriptionRows()
		if len(rows) == 0 {
			return
		}
		a.HomeSubListState.Key = func(i int) any {
			if i >= 0 && i < len(rows) {
				return rows[i].Key
			}
			return i
		}
		ui.List(c, &a.HomeSubListState, len(rows), func(i int) {
			if i < 0 || i >= len(rows) {
				return
			}
			actor := rows[i]
			ui.Column(c).FillWidth().Padding(1, 8).Children(func() {
				active := a.HomeActorFilter != nil && a.HomeActorFilter.Key == actor.Key
				if panelItem(c, "主页订阅："+actor.Name, active, func() {
					a.renderHomeSubAvatar(c, actor, 26, ColorBgPanel, nil)
					panelItemText(c, actor.Name, active)
				}) && !active {
					a.openHomeActorFeed(actor)
				}
			})
		}).Label("主页订阅列表").Grow(1).FillWidth()
	})
}

// renderSubscriptionsPanel lists the subscriptions, virtualized for a
// thousand of them; "全部订阅" is the avatar grid.
func (a *App) renderSubscriptionsPanel(c *ui.Context) {
	ui.Column(c).Fill().ClipX().Children(func() {
		panelTitle(c, "订阅")
		ui.Column(c).FillWidth().Padding(0, 8, 4, 8).Shrink(0).Children(func() {
			if panelIconItem(c, "grid", "全部订阅", "订阅侧栏：全部订阅", !a.SubDetailOpen && !a.SubAccountsOpen && !a.SubChecksOpen) {
				a.SubDetailOpen = false
				a.SubAccountsOpen = false
				a.SubChecksOpen = false
				a.SubManageMenuOpen = false
				a.SubManageModalMode = ""
			}
			if panelIconItem(c, "user", "全部账号", "订阅侧栏：全部账号", !a.SubDetailOpen && a.SubAccountsOpen) {
				a.openSubscriptionAccounts()
			}
			if panelIconItem(c, "clock", "检查计划", "订阅侧栏：检查计划", !a.SubDetailOpen && a.SubChecksOpen) {
				a.openSubscriptionChecks()
			}
			if len(a.Subscriptions) > 0 {
				panelSection(c, fmt.Sprintf("订阅 · %d", len(a.Subscriptions)))
			}
		})
		subs := a.Subscriptions
		a.SubPanelListState.Key = func(i int) any {
			if i >= 0 && i < len(subs) {
				return subs[i].ID
			}
			return i
		}
		ui.List(c, &a.SubPanelListState, len(subs), func(i int) {
			if i < 0 || i >= len(subs) {
				return
			}
			s := subs[i]
			ui.Column(c).FillWidth().Padding(1, 8).Children(func() {
				active := a.SubDetailOpen && a.SelectedSubID == s.ID
				if panelItem(c, "订阅侧栏："+s.ID, active, func() {
					pSite, pUID := subscriptionPrimarySiteAndUID(s)
					a.renderAccountAvatar(c, pSite, s.Name, pUID, s.Mid, 26, a.isSubscriptionLive(s), "", nil, s.Face)
					panelItemText(c, s.Name, active)
				}) {
					a.OpenSubscriptionDetail(s)
				}
			})
		}).Label("订阅侧栏列表").Grow(1).FillWidth()
	})
}

func librarySourceUsageText(itemCount int, totalBytes int64) string {
	if itemCount == 0 && totalBytes == 0 {
		return "0 项"
	}
	return fmt.Sprintf("%d 项 · %s", itemCount, FormatBytes(totalBytes))
}

func (a *App) renderOfflineAccountAvatar(c *ui.Context, siteID, name, uid string, mid int64, size float32, label string, onClick func()) ui.Element {
	normSite := normalizeSiteIDUI(siteID)
	seed := mid
	if seed <= 0 {
		seed = accountSeedHash(normSite, firstNonEmptyStrUI(uid, name))
	}
	lookupUID := strings.TrimSpace(uid)
	if lookupUID == "" && normSite == "bilibili" && mid > 0 {
		lookupUID = strconv.FormatInt(mid, 10)
	}
	bmp := a.lookupAccountAvatarBitmap(normSite, lookupUID)
	// Pure-offline Library views never fall back to remote URLs.
	a.pendingLocalAvatar = true
	return a.renderAvatarWithBitmap(c, name, seed, size, false, label, onClick, bmp)
}

func (a *App) libraryPanelRows() []libraryPanelRow {
	stats := a.libraryStatistics
	siteFilter := normalizeSiteFilter(a.LibrarySiteFilter)
	var subsFirst *subscription.Subscription
	if len(a.Subscriptions) > 0 {
		subsFirst = &a.Subscriptions[0]
	}
	var authorsFirst *library.ItemAuthor
	if len(stats.Authors) > 0 {
		authorsFirst = &stats.Authors[0]
	}
	sig := libraryPanelSig{
		subsRev:      a.subsRev,
		subsN:        len(a.Subscriptions),
		subsFirst:    subsFirst,
		statsRev:     a.statsRev,
		authorsN:     len(stats.Authors),
		authorsFirst: authorsFirst,
		siteFilter:   siteFilter,
		subFilter:    a.LibrarySubFilter,
		sortBySize:   a.LibrarySourceSortBySize,
	}
	if a.libraryPanelValid && a.libraryPanelSig == sig {
		return a.libraryPanelRowsCache
	}

	type authorUsage struct {
		count int
		bytes int64
	}
	usageByKey := make(map[string]authorUsage, len(stats.Authors))
	for _, author := range stats.Authors {
		aSite := normalizeSiteIDUI(author.Site)
		if siteFilter != "all" && aSite != siteFilter {
			continue
		}
		aUID := strings.TrimSpace(author.UID)
		if aUID == "" && author.Mid > 0 {
			aUID = strconv.FormatInt(author.Mid, 10)
		}
		if aUID == "" {
			continue
		}
		k := aSite + ":" + aUID
		u := usageByKey[k]
		u.count += author.ItemCount
		u.bytes += author.TotalBytes
		usageByKey[k] = u
	}

	ownedKeys := make(map[string]bool, len(a.Subscriptions)*2)
	ownedMids := make(map[int64]bool, len(a.Subscriptions))
	rows := make([]libraryPanelRow, 0, len(a.Subscriptions)+len(stats.Authors))
	for _, sub := range a.Subscriptions {
		seenSubKeys := make(map[string]bool, len(sub.Accounts))
		var subCount int
		var subBytes int64
		hasSiteAccount := siteFilter == "all"
		for _, account := range sub.Accounts {
			normSite := normalizeSiteIDUI(account.Site)
			uid := strings.TrimSpace(account.UID)
			if uid != "" {
				k := normSite + ":" + uid
				ownedKeys[k] = true
				if siteFilter == "all" || normSite == siteFilter {
					hasSiteAccount = true
					if !seenSubKeys[k] {
						seenSubKeys[k] = true
						if u, ok := usageByKey[k]; ok {
							subCount += u.count
							subBytes += u.bytes
						}
					}
				}
			}
			if normSite == "bilibili" {
				if id, err := strconv.ParseInt(uid, 10, 64); err == nil && id > 0 {
					ownedMids[id] = true
				}
			}
		}
		if len(sub.Accounts) == 0 && sub.Mid > 0 {
			ownedMids[sub.Mid] = true
			k := "bilibili:" + strconv.FormatInt(sub.Mid, 10)
			ownedKeys[k] = true
			if siteFilter == "all" || siteFilter == "bilibili" {
				hasSiteAccount = true
				if u, ok := usageByKey[k]; ok {
					subCount += u.count
					subBytes += u.bytes
				}
			}
		}
		if hasSiteAccount || subCount > 0 || a.LibrarySubFilter == sub.ID {
			rows = append(rows, libraryPanelRow{
				isSub:      true,
				sub:        sub,
				itemCount:  subCount,
				totalBytes: subBytes,
			})
		}
	}
	for _, author := range stats.Authors {
		aSite := normalizeSiteIDUI(author.Site)
		if siteFilter != "all" && aSite != siteFilter {
			continue
		}
		aUID := strings.TrimSpace(author.UID)
		if aUID == "" && author.Mid > 0 {
			aUID = strconv.FormatInt(author.Mid, 10)
		}
		aKey := aSite + ":" + aUID
		if ownedKeys[aKey] || (aSite == "bilibili" && author.Mid > 0 && ownedMids[author.Mid]) {
			continue
		}
		rows = append(rows, libraryPanelRow{
			author:     author,
			site:       aSite,
			uid:        aUID,
			authorKey:  aKey,
			itemCount:  author.ItemCount,
			totalBytes: author.TotalBytes,
		})
	}
	if a.LibrarySourceSortBySize {
		rowName := func(r libraryPanelRow) string {
			if r.isSub {
				return r.sub.Name
			}
			return r.author.Name
		}
		rowID := func(r libraryPanelRow) string {
			if r.isSub {
				return "sub:" + r.sub.ID
			}
			return "author:" + r.authorKey
		}
		sort.SliceStable(rows, func(i, j int) bool {
			if rows[i].totalBytes != rows[j].totalBytes {
				return rows[i].totalBytes > rows[j].totalBytes
			}
			if rows[i].itemCount != rows[j].itemCount {
				return rows[i].itemCount > rows[j].itemCount
			}
			if rows[i].isSub != rows[j].isSub {
				return rows[i].isSub
			}
			ni, nj := rowName(rows[i]), rowName(rows[j])
			if ni != nj {
				return ni < nj
			}
			return rowID(rows[i]) < rowID(rows[j])
		})
	}
	a.libraryPanelRowsCache = rows
	a.libraryPanelSig = sig
	a.libraryPanelValid = true
	return rows
}

var libraryPanelKinds = [5]struct{ key, icon, text, label string }{
	{"", "grid", "全部", "筛选类型：全部类型"},
	{"video", "video", "视频", "筛选类型：视频"},
	{"image", "image", "图片", "筛选类型：图片"},
	{"live", "live", "直播录像", "筛选类型：直播录制"},
	{"forward", "share", "转发", "筛选类型：转发"},
}

func (a *App) renderLibrarySourceSortToggle(c *ui.Context) {
	if toolIcon(c, "sort", "媒体库来源按占用空间排序", "按来源占用空间排序", a.LibrarySourceSortBySize).Clicked() {
		a.LibrarySourceSortBySize = !a.LibrarySourceSortBySize
	}
}

// renderLibraryPanel holds the library's filters: the kind, then the 来源
// section (site 5-segment switcher + virtualized subscriptions and creators
// with per-source item counts and storage usage).
func (a *App) renderLibraryPanel(c *ui.Context) {
	stats := a.libraryStatistics
	rows := a.libraryPanelRows()
	showSources := len(rows) > 0 || a.LibraryCreatorMid != 0 || a.LibraryAuthorKey != "" || a.LibrarySubFilter != ""

	ui.Column(c).Fill().ClipX().Children(func() {
		panelTitle(c, "媒体库")
		ui.Column(c).FillWidth().Padding(0, 8, 4, 8).Gap(2).Shrink(0).ClipX().Children(func() {
			a.renderLibraryKinds(c)
			ui.Row(c).FillWidth().Padding(14, 10, 4, 10).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).ClipX().Children(func() {
				ui.Text(c, "来源").FontSize(12).FontWeight(500).TextColor(ColorTextMuted).SingleLine()
				a.renderLibrarySourceSortToggle(c)
			})
			ui.Row(c).FillWidth().Padding(2, 2, 4, 2).Children(func() {
				renderThreeSegmentSiteFilter(c, "媒体库站点筛选：", a.LibrarySiteFilter, func(next string) {
					a.LibrarySiteFilter = normalizeSiteFilter(next)
					a.selectLibraryFilter()
				})
			})

			if showSources {
				if panelIconItem(c, "subscriptions", "全部来源", "清除UP主筛选", a.LibraryCreatorMid == 0 && a.LibraryAuthorKey == "" && a.LibrarySubFilter == "") {
					a.LibraryCreatorMid, a.LibraryAuthorKey, a.LibrarySubFilter = 0, "", ""
					a.selectLibraryFilter()
				}
			}
		})

		if len(rows) > 0 {
			a.LibraryPanelListState.Key = func(i int) any {
				if i < 0 || i >= len(rows) {
					return i
				}
				if rows[i].isSub {
					return "sub:" + rows[i].sub.ID
				}
				return "author:" + rows[i].authorKey
			}
			ui.List(c, &a.LibraryPanelListState, len(rows), func(i int) {
				if i < 0 || i >= len(rows) {
					return
				}
				row := rows[i]
				usageText := librarySourceUsageText(row.itemCount, row.totalBytes)
				ui.Column(c).FillWidth().Padding(1, 8).Children(func() {
					if row.isSub {
						sub := row.sub
						active := a.LibrarySubFilter == sub.ID
						if panelItem(c, "媒体库订阅筛选："+sub.ID, active, func() {
							pSite, pUID := subscriptionPrimarySiteAndUID(sub)
							a.renderOfflineAccountAvatar(c, pSite, sub.Name, pUID, sub.Mid, 24, "", nil)
							ui.Column(c).Grow(1).Gap(1).ClipX().Children(func() {
								nameCol := ColorTextMain
								if active {
									nameCol = ColorAccent
								}
								ui.Text(c, sub.Name).FontSize(13).FontWeight(500).TextColor(nameCol).SingleLine()
								ui.Text(c, usageText).FontSize(11).TextColor(ColorTextMuted).SingleLine()
							})
						}) {
							a.LibrarySubFilter, a.LibraryCreatorMid, a.LibraryAuthorKey = sub.ID, 0, ""
							a.selectLibraryFilter()
						}
						return
					}
					author := row.author
					aSite := row.site
					aKey := row.authorKey
					label := fmt.Sprintf("按UP主筛选 %d", author.Mid)
					active := aSite == "bilibili" && author.Mid > 0 && a.LibraryCreatorMid == author.Mid && a.LibraryAuthorKey == ""
					if aSite != "bilibili" || author.Mid <= 0 {
						label = "按作者筛选 " + aKey
						active = a.LibraryAuthorKey == aKey
					} else if a.LibraryAuthorKey == aKey {
						active = true
					}
					if panelItem(c, label, active, func() {
						a.renderOfflineAccountAvatar(c, aSite, author.Name, row.uid, author.Mid, 24, "", nil)
						ui.Column(c).Grow(1).Gap(1).ClipX().Children(func() {
							nameCol := ColorTextMain
							if active {
								nameCol = ColorAccent
							}
							ui.Text(c, author.Name).FontSize(13).FontWeight(500).TextColor(nameCol).SingleLine()
							ui.Text(c, usageText).FontSize(11).TextColor(ColorTextMuted).SingleLine()
						})
					}) {
						if aSite == "bilibili" && author.Mid > 0 {
							a.LibraryCreatorMid, a.LibraryAuthorKey, a.LibrarySubFilter = author.Mid, "", ""
						} else {
							a.LibraryCreatorMid, a.LibraryAuthorKey, a.LibrarySubFilter = 0, aKey, ""
						}
						a.selectLibraryFilter()
					}
				})
			}).Label("媒体库来源列表").Grow(1).FillWidth()
		} else {
			ui.Box(c).Grow(1).FillWidth()
		}

		ui.Row(c).FillWidth().Padding(10, 18, 14, 18).Shrink(0).BorderWidth(1, 0, 0, 0).BorderColor(ColorBorder).Children(func() {
			ui.Text(c, fmt.Sprintf("%d 项 · %s", stats.Items, FormatBytes(stats.Bytes))).FontSize(12).TextColor(ColorTextMuted).SingleLine()
		})
	})
}

// renderHistoryPanel lists recent parses on /parse and beside video, work, or creator pages.
func (a *App) renderHistoryPanel(c *ui.Context) {
	ui.Column(c).Fill().ClipX().Children(func() {
		ui.Row(c).FillWidth().Padding(14, 12, 8, 18).Shrink(0).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).ClipX().Children(func() {
			ui.Text(c, "最近解析").FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			if len(a.HistoryItems) > 0 {
				open := a.HistoryHeaderMenuOpen
				MoreMenuButton(c, "最近解析更多", 28, &open, func(m *ui.Menu) {
					if m.Item("全部清空").Danger().Chosen() {
						a.HistoryClearConfirmOpen = true
					}
				})
				a.HistoryHeaderMenuOpen = open
			}
		})

		if len(a.HistoryItems) > 0 && a.HistoryClearConfirmOpen {
			ui.Column(c).
				Label("确认清空最近解析栏").
				FillWidth().
				Padding(8, 12).
				Background(ColorWarnBg).
				BorderWidth(1, 0, 1, 0).
				BorderColor(ColorDotYellow).
				Gap(8).
				Shrink(0).
				ClipX().
				Children(func() {
					ui.Text(c, "确认清空全部最近解析记录？同时清理缓存的缩略图。").
						FontSize(12).FontWeight(600).TextColor(ColorTextMain).MaxLines(2)
					ui.Row(c).FillWidth().Justify(ui.End).Gap(6).AlignItems(ui.Center).Children(func() {
						if OutlinePillButton(c, "取消", "取消清空历史").Clicked() {
							a.HistoryClearConfirmOpen = false
							a.HistoryHeaderMenuOpen = false
						}
						if DangerOutlinePillButton(c, "确认清空", "确认清空历史").Clicked() {
							if err := a.backend.ClearHistory(); err != nil {
								a.showError(err)
								a.HistoryItems = a.backend.ListHistory()
								return
							}
							a.HistoryItems = a.backend.ListHistory()
							a.HistoryClearConfirmOpen = false
							a.HistoryHeaderMenuOpen = false
							a.HistoryItemMenuID = ""
						}
					})
				})
		}

		ui.Scroll(c).Grow(1).FillWidth().Children(func() {
			ui.Column(c).FillWidth().Padding(2, 8, 12, 8).Gap(2).ClipX().Children(func() {
				if len(a.HistoryItems) == 0 {
					ui.Text(c, "还没有解析过链接").FontSize(13).TextColor(ColorTextMuted).Padding(8, 10)
				}
				for i, h := range a.HistoryItems {
					if i >= 50 {
						break
					}
					entry := h
					entrySite := normalizeSiteIDUI(entry.Site)
					var mid int64
					if entrySite == "bilibili" {
						_, _ = fmt.Sscanf(entry.ID, "%d", &mid)
					} else {
						mid = accountSeedHash(entrySite, entry.ID)
					}
					author := entry.Subtitle
					if entry.Kind == "user" || entry.Kind == "x_list" || author == "" {
						author = entry.Title
					}
					title := firstNonEmptyStrUI(entry.Title, entry.Subtitle, entry.ID)
					kindLabel := "视频"
					switch entry.Kind {
					case "user":
						if entrySite == "x" {
							kindLabel = "X 用户"
						} else {
							kindLabel = "用户"
						}
					case "note":
						kindLabel = "图文"
					case "post":
						kindLabel = "帖子"
					case "dynamic":
						if entrySite == "douyin" {
							kindLabel = "图文"
						} else if entrySite == "weibo" {
							kindLabel = "微博"
						} else if entrySite == "x" {
							kindLabel = "帖子"
						} else {
							kindLabel = "动态"
						}
					case "live":
						kindLabel = "直播"
					case "x_list", "list":
						kindLabel = "列表"
					}

					active := a.isCurrentHistoryEntry(entrySite, entry.Kind, entry.ID)
					itemMenuKey := entrySite + ":" + entry.Kind + ":" + entry.ID
					legacyMenuKey := entry.Kind + ":" + entry.ID
					itemMenuOpen := a.HistoryItemMenuID == itemMenuKey || a.HistoryItemMenuID == legacyMenuKey || a.HistoryItemMenuID == entry.ID
					showAvatar := entry.Kind == "user" || (entry.CoverThumb == "" && entry.Kind != "video" && entry.Kind != "note" && entry.Kind != "live")
					var avatarBmp, coverBmp *ui.Bitmap
					if showAvatar {
						avatarBmp = a.lookupHistoryThumbBitmap(entry.AvatarThumb)
					} else {
						coverBmp = a.lookupHistoryThumbBitmap(entry.CoverThumb)
						if coverBmp == nil {
							avatarBmp = a.lookupHistoryThumbBitmap(entry.AvatarThumb)
						}
					}

					row := ui.Row(c).FillWidth().Radius(8).Padding(5, 6, 5, 8).Gap(6).AlignItems(ui.Center).ClipX()
					if active {
						row.Background(ColorAccentBg)
					} else if row.Hovered() {
						row.Background(ColorHover)
					}
					rowHovered := row.Hovered()
					row.Children(func() {
						bodyBtn := ui.ButtonBase(c).
							Label("历史打开：" + entry.ID).
							Grow(1).
							Padding(0).
							Gap(8).
							AlignItems(ui.Center).
							Justify(ui.Start).
							ClipX()
						bodyBtn.Children(func() {
							if showAvatar {
								a.renderAvatarWithBitmap(c, author, mid, 32, false, "", nil, avatarBmp)
							} else {
								ui.Box(c).Size(44, 30).Radius(5).Background(ColorBgMain).Border(1, ColorBorder).Clip().Shrink(0).Center().Children(func() {
									if coverBmp != nil {
										ui.Image(c, coverBmp).Size(44, 30).Fit(ui.Cover)
									} else if avatarBmp != nil {
										ui.Image(c, avatarBmp).Size(44, 30).Fit(ui.Cover)
									} else {
										iconName := "video"
										if entry.Kind == "note" || entry.Kind == "dynamic" {
											iconName = "image"
										} else if entry.Kind == "live" {
											iconName = "live"
										}
										DrawIcon(c, iconName, 14, ColorTextMuted, 1.7)
									}
								})
							}
							ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
								titleCol := ColorTextMain
								weight := 500
								if active {
									titleCol = ColorAccent
									weight = 600
								}
								ui.Text(c, title).FontSize(13).FontWeight(weight).TextColor(titleCol).SingleLine()
								ui.Row(c).AlignItems(ui.Center).Gap(4).ClipX().Children(func() {
									ui.Text(c, kindLabel).FontSize(11).TextColor(ColorTextMuted).SingleLine().Shrink(0)
									renderSiteSmallBadgeWithDot(c, entrySite, "历史站点："+entrySite+":"+entry.ID)
								})
							})
						})
						if bodyBtn.Clicked() {
							preview := &OpeningPreview{Site: entrySite, Kind: entry.Kind, Title: title, AuthorName: author}
							if entry.Kind == "user" {
								preview.Title = ""
								if entrySite == "bilibili" {
									preview.Mid = mid
								} else {
									preview.AuthorUID = entry.ID
								}
							}
							a.openLink(entry.CanonicalURL, preview)
						}

						open := itemMenuOpen
						moreBtn := ui.ButtonBase(c).
							Label("历史更多："+entry.ID).
							Tooltip("更多操作").
							Size(26, 26).
							Radius(13).
							Shrink(0).
							Center()
						showDots := rowHovered || open || moreBtn.Hovered() || moreBtn.Focused()
						if moreBtn.Hovered() || open {
							moreBtn.Background(ColorHover)
						}
						moreBtn.Children(func() {
							if showDots {
								DrawIcon(c, "more", 15, ColorTextMuted, 1.8)
							}
						})
						moreBtn.PopoverMenuButton(func(m *ui.Menu) {
							if entry.CanonicalURL != "" && m.Item("在浏览器中打开").Chosen() {
								a.openExternalURL(entry.CanonicalURL)
							}
							if m.Item("删除").Danger().Chosen() {
								a.showError(a.backend.RemoveHistoryForSite(entrySite, entry.Kind, entry.ID))
								a.HistoryItems = a.backend.ListHistory()
							}
						}, ui.PopoverMenuButtonOptions{At: ui.AnchorBottomEnd, Self: ui.AnchorTopEnd, Open: &open})
						if open {
							a.HistoryItemMenuID = itemMenuKey
						} else if itemMenuOpen {
							a.HistoryItemMenuID = ""
						}
					})
				}
			})
		})
	})
}

// isCurrentHistoryEntry reports whether the page shows this history entry.
func (a *App) isCurrentHistoryEntry(siteID, kind, id string) bool {
	switch normalizeSiteIDUI(siteID) {
	case "douyin":
		switch kind {
		case "video", "note", "dynamic":
			return a.CurrentRoute == RouteDouyinWork && a.CurrentDouyinWork != nil && a.CurrentDouyinWork.ID == id
		case "user", "live":
			return a.CurrentRoute == RouteDouyinUser && a.CurrentDouyinUser != nil && (a.CurrentDouyinUser.SecUID == id || a.CurrentDouyinUser.WebRID == id)
		}
		return false
	case "weibo":
		switch kind {
		case "dynamic", "note":
			return a.CurrentRoute == RouteWeiboPost && a.CurrentWeiboPost != nil && a.CurrentWeiboPost.Mid == id
		case "video":
			return a.CurrentRoute == RouteWeiboPost && ((a.CurrentWeiboVideo != nil && a.CurrentWeiboVideo.ObjectID == id) || (a.CurrentWeiboPost != nil && a.CurrentWeiboPost.Mid == id))
		case "user":
			return a.CurrentRoute == RouteWeiboUser && a.CurrentWeiboUser != nil && a.CurrentWeiboUser.UID == id
		}
		return false
	case "x":
		switch kind {
		case "dynamic", "post", "note":
			return a.CurrentRoute == RouteXPost && a.CurrentXPost != nil && a.CurrentXPost.ID == id
		case "user":
			return a.CurrentRoute == RouteXUser && a.CurrentXUser != nil && (a.CurrentXUser.RestID == id || strings.EqualFold(a.CurrentXUser.ScreenName, id))
		case "x_list", "list":
			return a.CurrentRoute == RouteXList && a.XList.List != nil && a.XList.List.ID == id
		}
		return false
	}
	switch kind {
	case "video":
		return a.CurrentRoute == RouteVideo && a.CurrentVideo != nil && a.CurrentVideo.BVID == id
	case "dynamic":
		return a.CurrentRoute == RouteVideo && a.CurrentDynamic != nil && a.CurrentDynamic.ID == id
	case "user", "live":
		return a.CurrentRoute == RouteUser && a.CurrentUser != nil && strconv.FormatInt(a.CurrentUser.Mid, 10) == id
	}
	return false
}
