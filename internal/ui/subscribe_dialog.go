package ui

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

// SubscribePickerState is the dialog that subscribes to an account
// (DEC-058) or reassigns an already-subscribed account to another
// subscription ("更改关联订阅"): it joins/moves into an existing
// subscription found by search, or starts a new one.
// When FromSubID is empty, it runs in add mode (the user pages' 订阅,
// 我的 › 加入订阅 and the previewed account in 添加订阅).
// When FromSubID is non-empty, it runs in move mode (订阅详情 › 账号 and
// 订阅 › 全部账号).
type SubscribePickerState struct {
	Open                  bool
	Account               subscription.AccountRef
	FromSubID             string
	FromSubName           string
	Preset                TrackingPresetPickerState
	SearchInput           string
	CommittedQuery        string
	SearchComposing       bool
	ListState             ui.ListState
	Error                 string
	WatchLaterCount       service.WatchLaterAuthorCountDTO
	WatchLaterCountLoaded bool
	WatchLaterPromote     bool
}

func (s SubscribePickerState) isMoveMode() bool {
	return strings.TrimSpace(s.FromSubID) != ""
}

// OpenSubscribePicker opens the dialog for an account not in any
// subscription yet, automatically checking cached Watch-Later items by this
// author (0 network requests, <1ms indexed lookup) to offer zero-re-download import.
func (a *App) OpenSubscribePicker(acct subscription.AccountRef) {
	a.OpenSubscribePickerWithWatchLater(acct, nil)
}

// OpenSubscribePickerWithWatchLater opens the subscribe dialog with an optional
// pre-populated Watch-Later author count (e.g. from the Watch-Later author card).
func (a *App) OpenSubscribePickerWithWatchLater(acct subscription.AccountRef, preset *service.WatchLaterAuthorCountDTO) {
	if subs, err := a.backend.ListSubscriptions(); err == nil {
		a.Subscriptions = subs
		a.subsRev++
	}
	acct.Site = normalizeSiteIDUI(acct.Site)
	acct.Name = firstNonEmptyStrUI(acct.Name, acct.UniqueID, acct.UID)
	st := SubscribePickerState{
		Open:              true,
		Account:           acct,
		WatchLaterPromote: true, // checked by default when cached Watch-Later items exist (DEC-109)
	}
	if preset != nil {
		st.WatchLaterCount = *preset
		st.WatchLaterCountLoaded = true
	}
	st.Preset.ResetDefault()
	a.SubscribePicker = st

	// Always refresh exact indexed count (off UI thread when BindEventLoop is
	// active on desktop; inline in headless unit tests).
	if a.backend != nil && acct.Site != "" && acct.UID != "" {
		siteID, uid := acct.Site, acct.UID
		if !a.hasAsyncRefreshLoop() {
			if cnt, err := a.backend.CountWatchLaterByAuthor(siteID, uid); err == nil {
				a.SubscribePicker.WatchLaterCount = cnt
			}
			a.SubscribePicker.WatchLaterCountLoaded = true
			return
		}
		backend := a.backend
		requestGuarded(a, "wl-author-count:picker:"+siteID+":"+uid, func() bool {
			return a.SubscribePicker.Open && !a.SubscribePicker.isMoveMode() &&
				a.SubscribePicker.Account.Site == siteID && a.SubscribePicker.Account.UID == uid
		}, func(context.Context) (service.WatchLaterAuthorCountDTO, error) {
			return backend.CountWatchLaterByAuthor(siteID, uid)
		}, func(cnt service.WatchLaterAuthorCountDTO) {
			a.SubscribePicker.WatchLaterCount = cnt
			a.SubscribePicker.WatchLaterCountLoaded = true
		}, func(error) {
			a.SubscribePicker.WatchLaterCountLoaded = true
		})
	}
}

// OpenMoveAccountPicker opens the dialog in move mode to reassign an
// already-subscribed account from fromSub to another existing subscription
// or a newly created one without manually unlinking first.
func (a *App) OpenMoveAccountPicker(fromSub subscription.Subscription, acct subscription.AccountRef) {
	if subs, err := a.backend.ListSubscriptions(); err == nil {
		a.Subscriptions = subs
		a.subsRev++
	}
	acct.Site = normalizeSiteIDUI(acct.Site)
	acct.Name = firstNonEmptyStrUI(acct.Name, acct.UniqueID, acct.UID)
	fromName := firstNonEmptyStrUI(fromSub.Name, fromSub.Uname, fromSub.ID)
	st := SubscribePickerState{
		Open:        true,
		Account:     acct,
		FromSubID:   fromSub.ID,
		FromSubName: fromName,
	}
	st.Preset.ResetDefault()
	a.SubscribePicker = st
}

// closeSubscribePicker hides the dialog. Its list state stays as it is: the
// list may have been built in this very frame; opening resets it.
func (a *App) closeSubscribePicker() {
	a.SubscribePicker.Open = false
	a.SubscribePicker.Error = ""
	a.SubscribePicker.SearchComposing = false
}

// refreshSelectedSubscriptionFeed immediately reloads the open subscription
// detail content feed from local SQLite (0 network calls) when the current
// subscription's linked accounts may have changed.
func (a *App) refreshSelectedSubscriptionFeed() {
	if !a.SubDetailOpen || a.SelectedSubID == "" {
		return
	}
	for i := range a.Subscriptions {
		if a.Subscriptions[i].ID == a.SelectedSubID {
			sub := a.Subscriptions[i]
			a.SelectedSubMid = sub.Mid
			a.ensureSubscriptionFeedLoaded(&sub)
			return
		}
	}
}

func (a *App) promoteWatchLaterAfterSubscribe(acct subscription.AccountRef, baseMsg string) {
	if a.backend == nil || acct.Site == "" || acct.UID == "" {
		a.notifyInfo(baseMsg)
		a.RefreshData()
		return
	}
	siteID, uid := acct.Site, acct.UID
	backend := a.backend
	requestGuarded(a, "wl-promote-sub:"+siteID+":"+uid, nil, func(ctx context.Context) (service.WatchLaterPromoteResult, error) {
		return backend.PromoteWatchLaterByAuthor(ctx, siteID, uid, service.WatchLaterPromoteOptions{})
	}, func(res service.WatchLaterPromoteResult) {
		a.invalidateWatchLaterCache()
		a.RefreshData()
		a.scheduleWatchLaterRefresh()
		moved := res.Promoted + res.Merged
		archived := moved + res.AlreadyInLibrary
		switch {
		case res.Failed > 0 && archived == 0:
			a.notifyError(fmt.Sprintf("%s，但 %d 条稍后再看缓存转入失败：%s", baseMsg, res.Failed, firstWatchLaterPromoteError(res)), "")
		case res.Failed > 0:
			a.notifyError(fmt.Sprintf("%s，已转入 %d 条缓存，但 %d 条失败：%s", baseMsg, archived, res.Failed, firstWatchLaterPromoteError(res)), "")
		case moved > 0:
			a.notifyInfo(fmt.Sprintf("%s，并免重下转入 %d 条稍后再看缓存（%s）", baseMsg, moved, FormatBytes(res.TotalBytes)))
		default:
			a.notifyInfo(baseMsg)
		}
	}, func(err error) {
		a.RefreshData()
		a.notifyError(fmt.Sprintf("%s，但转入稍后再看缓存失败：%s", baseMsg, userErrorText(err)), "")
	})
}

// subscribeAsNew starts a subscription named after the account (or atomically
// moves the account into a newly created subscription in move mode).
func (a *App) subscribeAsNew() {
	st := &a.SubscribePicker
	acct := st.Account
	shouldPromote := !st.isMoveMode() && st.WatchLaterPromote && st.WatchLaterCount.CachedCount > 0
	subName := clampRunes(firstNonEmptyStrUI(acct.Name, acct.UniqueID, acct.UID), 64)
	rules := st.Preset.SelectedRules()
	if st.isMoveMode() {
		if _, err := a.backend.MoveSubscriptionAccountToNew(acct.Site, acct.UID, subName, "", rules); err != nil {
			a.SubscribePicker.Error = userErrorText(err)
			return
		}
		a.closeSubscribePicker()
		a.notifyInfo("已移到新建订阅：" + subName)
		a.RefreshData()
		a.refreshSelectedSubscriptionFeed()
		return
	}
	if _, err := a.backend.CreateSubscription(subName, "", []subscription.AccountRef{acct}, rules); err != nil {
		a.SubscribePicker.Error = userErrorText(err)
		return
	}
	a.closeSubscribePicker()
	if shouldPromote {
		a.promoteWatchLaterAfterSubscribe(acct, "已新建订阅："+subName)
		return
	}
	a.notifyInfo("已新建订阅：" + subName)
	a.RefreshData()
}

// subscribeInto adds the account to an existing subscription (or atomically
// moves the account to sub in move mode).
func (a *App) subscribeInto(sub subscription.Subscription) {
	st := &a.SubscribePicker
	acct := st.Account
	shouldPromote := !st.isMoveMode() && st.WatchLaterPromote && st.WatchLaterCount.CachedCount > 0
	targetName := firstNonEmptyStrUI(sub.Name, sub.Uname, sub.ID)
	if st.isMoveMode() {
		if _, err := a.backend.MoveSubscriptionAccount(acct.Site, acct.UID, sub.ID); err != nil {
			a.SubscribePicker.Error = userErrorText(err)
			return
		}
		a.closeSubscribePicker()
		a.notifyInfo(fmt.Sprintf("已把 %s 移到订阅“%s”", acct.Name, targetName))
		a.RefreshData()
		a.refreshSelectedSubscriptionFeed()
		return
	}
	if _, err := a.backend.LinkSubscriptionAccountRef(sub.ID, acct); err != nil {
		a.SubscribePicker.Error = userErrorText(err)
		return
	}
	a.closeSubscribePicker()
	baseMsg := fmt.Sprintf("已把 %s 加入订阅“%s”", acct.Name, targetName)
	if shouldPromote {
		a.promoteWatchLaterAfterSubscribe(acct, baseMsg)
		return
	}
	a.notifyInfo(baseMsg)
	a.RefreshData()
}

// subscriptionAccountsSummary is a short line of a subscription's accounts,
// such as "B 站 2 · 抖音 1".
func subscriptionAccountsSummary(sub subscription.Subscription) string {
	counts := map[string]int{}
	for _, acc := range sub.Accounts {
		counts[normalizeSiteIDUI(acc.Site)]++
	}
	var parts []string
	if n := counts["bilibili"]; n > 0 {
		parts = append(parts, "B 站 "+strconv.Itoa(n))
	}
	if n := counts["douyin"]; n > 0 {
		parts = append(parts, "抖音 "+strconv.Itoa(n))
	}
	if n := counts["weibo"]; n > 0 {
		parts = append(parts, "微博 "+strconv.Itoa(n))
	}
	if n := counts["x"]; n > 0 {
		parts = append(parts, "X "+strconv.Itoa(n))
	}
	if len(parts) == 0 {
		return "没有关联账号"
	}
	return strings.Join(parts, " · ")
}

func (a *App) renderSubscribePickerOverlay(c *ui.Context, w, h float32) {
	if !a.SubscribePicker.Open {
		return
	}
	cardW := min(float32(520), max(float32(320), w-40))
	cardH := min(float32(720), max(float32(420), h-48))
	backdropLabel := "关闭加入订阅对话框（点击空白处）"
	panelLabel := "加入订阅对话框"
	if a.SubscribePicker.isMoveMode() {
		backdropLabel = "关闭更改关联订阅对话框（点击空白处）"
		panelLabel = "更改关联订阅对话框"
	}
	renderDialog(c, &a.SubscribePicker.Open,
		backdropLabel, panelLabel,
		cardW, cardH, a.closeSubscribePicker,
		func() {
			a.renderSubscribePickerBody(c)
		})
}

func (a *App) renderSubscribePickerBody(c *ui.Context) {
	st := &a.SubscribePicker
	acct := st.Account
	moveMode := st.isMoveMode()
	var mid int64
	if acct.Site == "bilibili" {
		mid, _ = strconv.ParseInt(acct.UID, 10, 64)
	}

	title := "订阅 " + acct.Name
	siteBadgeLabel := "加入订阅账号站点"
	subtitle := "加入一个现有订阅（同一个人的多个账号放在一起），或者新建一个订阅。"
	newLabel := "新建订阅“" + acct.Name + "”"
	newBtnLabel := "新建订阅"
	sectionTitle := "或加入现有订阅"
	searchLabel := "加入订阅搜索框"
	clearLabel := "清空加入订阅搜索"
	emptyAllText := "还没有订阅，可以新建一个"
	rowLabelPrefix := "加入现有订阅："
	rowActionText := "加入"
	listLabel := "加入订阅列表"
	errLabel := "加入订阅错误"
	cancelLabel := "取消加入订阅"

	if moveMode {
		title = "更改关联：" + acct.Name
		siteBadgeLabel = "更改关联账号站点"
		subtitle = fmt.Sprintf("当前属于订阅“%s”。选择另一个订阅，或移到新建订阅（保留已缓存内容与检查起点）。", st.FromSubName)
		newLabel = "移到新建订阅“" + acct.Name + "”"
		newBtnLabel = "移到新建订阅"
		sectionTitle = "或移到其他订阅"
		searchLabel = "更改关联搜索框"
		clearLabel = "清空更改关联搜索"
		emptyAllText = "还没有其他订阅，可以移到新建订阅"
		rowLabelPrefix = "移到现有订阅："
		rowActionText = "移入"
		listLabel = "更改关联订阅列表"
		errLabel = "更改关联订阅错误"
		cancelLabel = "取消更改关联订阅"
	}

	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).ClipX().Children(func() {
		a.renderAccountAvatar(c, acct.Site, acct.Name, acct.UID, mid, 40, false, "", nil, acct.Face)
		ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
			ui.Row(c).AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
				ui.Text(c, title).FontSize(17).FontWeight(600).TextColor(ColorTextMain).SingleLine().Shrink(1)
				renderSiteSmallBadgeWithDot(c, acct.Site, siteBadgeLabel)
			})
			ui.Text(c, subtitle).FontSize(12).TextColor(ColorTextMuted).MaxLines(3)
		})
	})

	a.renderTrackingPresetPicker(c, &st.Preset, "加入订阅", "新建订阅追踪模式", true)

	// DEC-109: zero-re-download offline adoption of cached Watch-Later items for this author.
	if !moveMode && st.WatchLaterCount.CachedCount > 0 {
		cnt := st.WatchLaterCount
		checkText := fmt.Sprintf("同时导入稍后再看中该作者的 %d 条已缓存内容（免重下，约 %s）",
			cnt.CachedCount, FormatBytes(cnt.TotalBytes))
		ui.Column(c).
			Label("加入订阅稍后再看转入区").
			FillWidth().
			Padding(10, 12).
			Radius(10).
			Background(ColorAccentBg).
			Border(1, ColorAccent.Alpha(0.28)).
			Gap(4).
			ClipX().
			Children(func() {
				ui.Checkbox(c, &st.WatchLaterPromote, checkText).Label("加入订阅同时导入稍后再看复选框")
				if cnt.RescuedCount > 0 {
					ui.Text(c, fmt.Sprintf("含 %d 条源站已失效的本机孤本，将 100%% 离线保全转入媒体库", cnt.RescuedCount)).
						FontSize(11).FontWeight(500).TextColor(ColorWarnText).MaxLines(2)
				}
			})
	}

	if AccentPillButton(c, newLabel, newBtnLabel).Clicked() {
		a.subscribeAsNew()
	}

	ui.Text(c, sectionTitle).FontSize(12).FontWeight(600).TextColor(ColorTextMuted).SingleLine()
	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
		inp := ui.TextInput(c, &st.SearchInput).
			Placeholder("搜索订阅名称、备注或账号昵称…").
			Label(searchLabel).
			Grow(1)
		st.SearchComposing = inp.Composing()
		if !st.SearchComposing && st.CommittedQuery != st.SearchInput {
			st.CommittedQuery = st.SearchInput
			st.ListState = ui.ListState{}
		}
		if st.SearchInput != "" && OutlinePillButton(c, "清空", clearLabel).Clicked() {
			st.SearchInput, st.CommittedQuery, st.SearchComposing = "", "", false
			st.ListState = ui.ListState{}
		}
	})

	rawFiltered := a.filteredSubscriptions(strings.ToLower(strings.TrimSpace(st.CommittedQuery)))
	filtered := rawFiltered
	totalCandidates := len(a.Subscriptions)
	if moveMode {
		totalCandidates = 0
		for _, s := range a.Subscriptions {
			if s.ID != st.FromSubID {
				totalCandidates++
			}
		}
		filtered = make([]subscription.Subscription, 0, len(rawFiltered))
		for _, s := range rawFiltered {
			if s.ID != st.FromSubID {
				filtered = append(filtered, s)
			}
		}
	}

	ui.Column(c).Grow(1).FillWidth().Border(1, ColorBorder).Radius(12).Background(ColorBgMain).Clip().Children(func() {
		switch {
		case totalCandidates == 0:
			ui.Column(c).Grow(1).FillWidth().Center().Padding(24).Children(func() {
				ui.Text(c, emptyAllText).FontSize(13).TextColor(ColorTextMuted).SingleLine()
			})
		case len(filtered) == 0:
			ui.Column(c).Grow(1).FillWidth().Center().Padding(24).Children(func() {
				ui.Text(c, "没有匹配的订阅").FontSize(13).TextColor(ColorTextMuted).SingleLine()
			})
		default:
			st.ListState.Key = func(i int) any {
				if i < 0 || i >= len(filtered) {
					return i
				}
				return filtered[i].ID
			}
			ui.List(c, &st.ListState, len(filtered), func(i int) {
				if i < 0 || i >= len(filtered) {
					return
				}
				sub := filtered[i]
				name := firstNonEmptyStrUI(sub.Name, sub.Uname, sub.ID)
				row := ui.ButtonBase(c).
					Label(rowLabelPrefix+sub.ID).
					FillWidth().
					Padding(9, 12).
					Gap(10).
					AlignItems(ui.Center).
					Justify(ui.Start).
					BorderWidth(0, 0, 1, 0).
					BorderColor(ColorBorder).
					ClipX()
				if row.Hovered() {
					row.Background(ColorHover)
				}
				row.Children(func() {
					pSite, pUID := subscriptionPrimarySiteAndUID(sub)
					a.renderAccountAvatar(c, pSite, name, pUID, sub.Mid, 32, false, "", nil, sub.Face)
					ui.Column(c).Grow(1).Gap(2).ClipX().Children(func() {
						ui.Text(c, name).FontSize(14).FontWeight(500).TextColor(ColorTextMain).SingleLine()
						line := subscriptionAccountsSummary(sub)
						if note := strings.TrimSpace(sub.Note); note != "" {
							line += " · " + note
						}
						ui.Text(c, line).FontSize(12).TextColor(ColorTextMuted).SingleLine()
					})
					ui.Text(c, rowActionText).FontSize(13).FontWeight(600).TextColor(ColorAccent).SingleLine().Shrink(0)
				})
				if row.Clicked() {
					a.subscribeInto(sub)
				}
			}).Label(listLabel).Grow(1).FillWidth()
		}
	})

	if st.Error != "" {
		renderErrorBanner(c, errLabel, st.Error, nil)
	}
	ui.Row(c).FillWidth().Justify(ui.End).Children(func() {
		if OutlinePillButton(c, "取消", cancelLabel).Clicked() {
			a.closeSubscribePicker()
		}
	})
}
