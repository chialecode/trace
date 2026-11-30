package ui

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

// sanitizeXHandleUI normalizes a stored X handle/screen_name and accepts only
// valid 1..15 ASCII [A-Za-z0-9_] handles outside reserved x.com root paths.
func sanitizeXHandleUI(raw string) string {
	handle := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "@"))
	if handle == "" || len(handle) > 15 {
		return ""
	}
	for i := 0; i < len(handle); i++ {
		ch := handle[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '_') {
			return ""
		}
	}
	switch strings.ToLower(handle) {
	case "home", "explore", "notifications", "messages", "i", "settings", "search",
		"compose", "intent", "tos", "privacy", "login", "logout", "signup",
		"hashtag", "share", "download", "about", "jobs", "communities", "lists",
		"bookmarks", "grok", "premium", "articles", "article", "spaces",
		"broadcasts", "account", "oauth", "oauth2", "sessions", "who_to_follow":
		return ""
	}
	return handle
}

// xAccountBrowserURL builds a canonical https://x.com profile URL from a cached
// screen_name (if valid) or falls back to https://x.com/i/user/<rest_id>.
func xAccountBrowserURL(screenName, restID string) string {
	if handle := sanitizeXHandleUI(screenName); handle != "" {
		return "https://x.com/" + handle
	}
	if uid, err := site.NormalizeUID(site.X, restID); err == nil {
		return "https://x.com/i/user/" + uid
	}
	return ""
}

// subscriptionAccountBrowserURL constructs a strictly validated https://
// profile URL for a subscribed account purely from locally stored metadata
// (zero live site API requests). Returns "" when the account lacks a usable
// site/identifier so callers can cleanly omit the menu item.
func subscriptionAccountBrowserURL(acc subscription.AccountRef) string {
	rawSite := strings.TrimSpace(acc.Site)
	var siteID site.ID
	if rawSite == "" {
		siteID = site.Bilibili
	} else {
		parsed, ok := site.ParseID(rawSite)
		if !ok {
			return ""
		}
		siteID = parsed
	}

	var candidate string
	switch siteID {
	case site.Bilibili:
		uid, err := site.NormalizeUID(site.Bilibili, acc.UID)
		if err != nil {
			return ""
		}
		candidate = "https://space.bilibili.com/" + uid

	case site.Douyin:
		uid, err := site.NormalizeUID(site.Douyin, acc.UID)
		if err != nil || uid == "." || uid == ".." || strings.ContainsAny(uid, "#%@&") {
			return ""
		}
		candidate = "https://www.douyin.com/user/" + uid

	case site.Weibo:
		uid, err := site.NormalizeUID(site.Weibo, acc.UID)
		if err != nil {
			return ""
		}
		candidate = "https://weibo.com/u/" + uid

	case site.X:
		candidate = xAccountBrowserURL(acc.UniqueID, acc.UID)
		if candidate == "" {
			return ""
		}

	default:
		return ""
	}

	clean, ok := ValidateSafeJumpURL(candidate)
	if !ok || !strings.HasPrefix(clean, "https://") {
		return ""
	}
	return clean
}

// openSubscriptionAccountInBrowser opens a subscribed account's canonical
// profile URL directly in the external browser without triggering any in-app
// parse or site API request.
func (a *App) openSubscriptionAccountInBrowser(acc subscription.AccountRef) {
	targetURL := subscriptionAccountBrowserURL(acc)
	if targetURL == "" {
		a.showError(errors.New("该账号缺少有效的站点标识，无法在浏览器中打开"))
		return
	}
	if a.backend == nil {
		return
	}
	if err := a.backend.OpenExternalLink(targetURL); err != nil {
		a.showError(err)
	}
}

// subAccountRow is one subscribed account and the subscription it belongs to
// (订阅 › 全部账号, DEC-057).
type subAccountRow struct {
	Site, UID, UniqueID, Name, Face string
	Acct                            subscription.AccountRef
	Sub                             subscription.Subscription
}

func (a *App) subscriptionsAccountsFingerprint() uint64 {
	h := newFNV64a()
	for i := range a.Subscriptions {
		sub := &a.Subscriptions[i]
		fnvWriteStr(h, sub.ID)
		fnvWriteStr(h, sub.Name)
		fnvWriteStr(h, sub.Uname)
		fnvWriteStr(h, sub.Note)
		fnvWriteStr(h, sub.Face)
		fnvWriteStr(h, sub.Avatar.Site)
		fnvWriteStr(h, sub.Avatar.UID)
		fnvWriteInt64(h, sub.Mid)
		fnvWriteInt64(h, sub.LatestUpdateTs)
		fnvWriteInt64(h, int64(len(sub.Accounts)))
		for j := range sub.Accounts {
			acc := &sub.Accounts[j]
			fnvWriteStr(h, acc.Site)
			fnvWriteStr(h, acc.UID)
			fnvWriteStr(h, acc.UniqueID)
			fnvWriteStr(h, acc.Name)
			fnvWriteStr(h, acc.Face)
		}
		fnvWriteInt64(h, int64(len(sub.Links)))
		for j := range sub.Links {
			lnk := &sub.Links[j]
			fnvWriteStr(h, lnk.Label)
			fnvWriteStr(h, lnk.URL)
		}
		tags := effectiveSubTags(*sub)
		fnvWriteInt64(h, int64(len(tags)))
		for _, tid := range tags {
			fnvWriteStr(h, tid)
		}
	}
	return h.Sum64()
}

// subscriptionAccountRows lists every account of every subscription under
// the site filter, by site and then name (cached per subscription snapshot + site filter).
func (a *App) subscriptionAccountRows(siteFilter string) []subAccountRow {
	siteFilter = normalizeSiteFilter(siteFilter)
	sig := subAccountRowsSig{
		subsRev: a.subsRev,
		subsN:   len(a.Subscriptions),
		site:    siteFilter,
		hash:    a.subscriptionsAccountsFingerprint(),
	}
	st := a.fs()
	if st.subAccRows != nil && st.subAccRowsSig == sig {
		return st.subAccRows
	}

	rows := make([]subAccountRow, 0, len(a.Subscriptions))
	for _, sub := range a.Subscriptions {
		for _, acc := range sub.Accounts {
			siteID := normalizeSiteIDUI(acc.Site)
			if siteFilter != "all" && siteID != siteFilter {
				continue
			}
			rows = append(rows, subAccountRow{
				Site: siteID, UID: strings.TrimSpace(acc.UID), UniqueID: strings.TrimSpace(acc.UniqueID),
				Name: firstNonEmptyStrUI(acc.Name, acc.UniqueID, acc.UID), Face: acc.Face, Acct: acc, Sub: sub,
			})
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		ri, rj := subscription.AccountSiteOrderRank(rows[i].Site), subscription.AccountSiteOrderRank(rows[j].Site)
		if ri != rj {
			return ri < rj
		}
		if rows[i].Name != rows[j].Name {
			return rows[i].Name < rows[j].Name
		}
		return rows[i].UID < rows[j].UID
	})
	st.subAccRowsSig = sig
	st.subAccRows = rows
	return rows
}

// accountWorksText is the works line of a subscribed account: the total
// from the last parse of the account and how many are cached (DEC-061).
// Showing it sends no request; "" when nothing is known yet.
func (a *App) accountWorksText(siteID, uid string) string {
	normSite := normalizeSiteIDUI(siteID)
	w, ok := a.accountWorks[normSite+":"+strings.TrimSpace(uid)]
	if !ok {
		return ""
	}
	noun := "作品"
	switch normSite {
	case "weibo":
		noun = "微博"
	case "x":
		noun = "帖子"
	}
	if w.Total < 0 {
		return fmt.Sprintf("已缓存 %d · %s总数在打开主页后统计", w.Cached, noun)
	}
	text := fmt.Sprintf("%s %d · 已缓存 %d", noun, w.Total, w.Cached)
	if at := formatPlanTime(w.TotalAt, time.Now()); at != "" {
		text += " · " + at + " 统计"
	}
	return text
}

func (a *App) openSubscriptionAccounts() {
	a.SubDetailOpen = false
	a.SubAccountsOpen = true
	a.SubChecksOpen = false
	a.SubManageMenuOpen = false
	a.SubAccountMenuKey = ""
	a.SubManageModalMode = ""
	if a.hasAsyncRefreshLoop() {
		a.markAccountWorksDirty()
		a.ensureAccountWorksFresh()
	} else {
		a.refreshAccountWorks()
	}
}

// renderSubscriptionAccountsView: every subscribed account under a site
// filter, each with the subscription it belongs to; clicking opens that
// subscription.
func (a *App) renderSubscriptionAccountsView(c *ui.Context) {
	a.ensureAccountWorksFresh()
	rows := a.subscriptionAccountRows(a.SubAccountsSite)
	ui.Column(c).Grow(1).FillWidth().Padding(16, 16, 0, 16).Gap(10).ClipX().Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
			ui.Row(c).Width(330).Shrink(1).Children(func() {
				renderThreeSegmentSiteFilter(c, "订阅账号站点筛选：", normalizeSiteFilter(a.SubAccountsSite), func(next string) {
					a.SubAccountsSite = normalizeSiteFilter(next)
					a.SubAccountsListState.ScrollTo(0, ui.Start)
				})
			})
			ui.Row(c).AlignItems(ui.Center).Gap(8).Shrink(0).Children(func() {
				ui.Text(c, fmt.Sprintf("%d 个账号", len(rows))).FontSize(12).TextColor(ColorTextMuted).SingleLine()
			})
		})
		if len(rows) == 0 {
			ui.Column(c).FillWidth().Padding(40, 16).AlignItems(ui.Center).Gap(8).Children(func() {
				ui.Text(c, "这个站点还没有订阅的账号").FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			})
			return
		}
		a.SubAccountsListState.Key = func(i int) any {
			if i < 0 || i >= len(rows) {
				return i
			}
			return rows[i].Site + ":" + rows[i].UID + ":" + rows[i].Sub.ID
		}
		ui.List(c, &a.SubAccountsListState, len(rows), func(i int) {
			if i < 0 || i >= len(rows) {
				return
			}
			a.renderSubscriptionAccountRow(c, rows[i])
		}).Label("订阅账号列表").Grow(1).FillWidth()
	})
}

func (a *App) renderSubscriptionAccountRow(c *ui.Context, r subAccountRow) {
	label := "订阅账号：" + r.Site + ":" + r.UID
	menuKey := "allacct:" + r.Site + ":" + r.UID
	ui.Row(c).
		FillWidth().
		Padding(2, 4).
		Gap(6).
		AlignItems(ui.Center).
		ClipX().
		Children(func() {
			row := ui.ButtonBase(c).
				Label(label).
				Grow(1).
				Padding(8, 8).
				Radius(12).
				Gap(12).
				AlignItems(ui.Center).
				Justify(ui.Start).
				ClipX()
			if row.Hovered() {
				row.Background(ColorHover)
			}
			row.Children(func() {
				var mid int64
				if r.Site == "bilibili" {
					mid, _ = strconv.ParseInt(r.UID, 10, 64)
				}
				a.renderAccountAvatar(c, r.Site, r.Name, r.UID, mid, 36, false, "", nil, r.Face)
				ui.Column(c).Grow(1).Gap(3).ClipX().Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
						ui.Text(c, r.Name).FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine().Shrink(1)
						renderSiteSmallBadgeWithDot(c, r.Site, "订阅账号站点："+r.Site+":"+r.UID)
					})
					id := "UID " + r.UID
					if r.Site == "douyin" {
						id = "抖音号 " + firstNonEmptyStrUI(r.UniqueID, "未知")
					} else if r.Site == "x" {
						if h := strings.TrimPrefix(strings.TrimSpace(r.UniqueID), "@"); h != "" {
							id = "@" + h
						} else {
							id = "ID " + r.UID
						}
					}
					if works := a.accountWorksText(r.Site, r.UID); works != "" {
						id += " · " + works
					}
					ui.Text(c, id).FontSize(12).TextColor(ColorTextMuted).SingleLine()
				})
				ui.Row(c).Shrink(0).MaxWidth(160).AlignItems(ui.Center).Gap(6).Padding(4, 10).Radius(999).Background(ColorBgSecondary).ClipX().Children(func() {
					ui.Text(c, "订阅").FontSize(11).TextColor(ColorTextMuted).SingleLine().Shrink(0)
					ui.Text(c, r.Sub.Name).Label("所属订阅：" + r.Site + ":" + r.UID).FontSize(12).FontWeight(600).TextColor(ColorTextMain).SingleLine().Shrink(1)
				})
			})
			if row.Clicked() {
				a.OpenSubscriptionDetail(r.Sub)
			}

			browserURL := subscriptionAccountBrowserURL(r.Acct)
			open := a.SubAccountMenuKey == menuKey
			MoreMenuButton(c, "全部账号更多："+r.Site+":"+r.UID, 30, &open, func(m *ui.Menu) {
				if m.Item("更改关联订阅").Chosen() {
					a.OpenMoveAccountPicker(r.Sub, r.Acct)
				}
				if m.Item("打开订阅").Chosen() {
					a.OpenSubscriptionDetail(r.Sub)
				}
				if m.Item("打开账号主页").Chosen() {
					a.openAccountUserPage(r.Site, firstNonEmptyStrUI(r.UID, r.UniqueID), r.Name)
				}
				if browserURL != "" && m.Item("在浏览器中打开").Chosen() {
					a.openSubscriptionAccountInBrowser(r.Acct)
				}
			})
			keyedMenuOpen(&a.SubAccountMenuKey, menuKey, open)
		})
}
