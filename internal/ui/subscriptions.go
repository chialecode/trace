package ui

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/live"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/subscription"
	"github.com/chialecode/trace/internal/uistate"
	"github.com/egoist/mygo/ui"
)

var subSortOptions = []settingChoice{
	{value: uistate.SubSortDefault, name: "默认顺序"},
	{value: uistate.SubSortRecent, name: "按最近更新"},
}

var subSortOptionLabels = []string{"默认顺序", "按最近更新"}

func subSortOptionName(value string) string {
	norm := uistate.NormalizeSubSort(value)
	for _, opt := range subSortOptions {
		if opt.value == norm {
			return opt.name
		}
	}
	return subSortOptions[0].name
}

func subSortOptionValue(label string) string {
	for _, opt := range subSortOptions {
		if opt.name == label {
			return opt.value
		}
	}
	return uistate.SubSortDefault
}

func (a *App) effectiveSubSort() string {
	return uistate.NormalizeSubSort(a.SubSort)
}

func (a *App) setSubSort(next string) {
	norm := uistate.NormalizeSubSort(next)
	if a.effectiveSubSort() == norm && a.SubSort == norm {
		return
	}
	a.SubSort = norm
	a.SubListState.ScrollTo(0, ui.Start)
	a.subListSort = norm
	if a.backend != nil {
		if _, err := a.backend.MutateUIState(func(st *uistate.State) {
			st.SubSort = norm
		}); err != nil {
			a.showError(err)
		}
	}
}

func (a *App) subscriptionGridCols(c *ui.Context) int {
	winW, _ := c.Size()
	if winW <= 0 {
		winW = 1280
	}
	availW := max(winW-railWidth-a.contextPanelWidth(winW)-32, 320)
	cols := int(availW / 160)
	return max(3, min(5, cols))
}

func (a *App) libraryAuthorsLatestFingerprint() uint64 {
	h := newFNV64a()
	authors := a.libraryStatistics.Authors
	for i := range authors {
		au := &authors[i]
		if au.LatestPubTs <= 0 {
			continue
		}
		fnvWriteStr(h, au.Site)
		fnvWriteStr(h, au.UID)
		fnvWriteInt64(h, au.Mid)
		fnvWriteInt64(h, au.LatestPubTs)
	}
	return h.Sum64()
}

const (
	subPolicyFilterMissing = "missing"
	subPolicyFilterHas     = "has"
	subPolicyFilterPreset  = "preset"
)

func (a *App) subPolicyMode() string {
	switch a.fs().subPolicyMode {
	case subPolicyFilterHas, subPolicyFilterPreset:
		return a.fs().subPolicyMode
	default:
		return subPolicyFilterMissing
	}
}

func (a *App) subPolicySelectedTags() []string {
	st := a.fs()
	if len(st.subPolicyTags) == 0 {
		return nil
	}
	var out []string
	for _, def := range subscription.AllCapabilityTags() {
		if st.subPolicyTags[def.ID] {
			out = append(out, def.ID)
		}
	}
	return out
}

func (a *App) subPolicyFilterActive() bool {
	st := a.fs()
	switch a.subPolicyMode() {
	case subPolicyFilterPreset:
		return strings.TrimSpace(st.subPolicyPreset) != ""
	default:
		return len(a.subPolicySelectedTags()) > 0
	}
}

func (a *App) subPolicyMatches(sub subscription.Subscription) bool {
	if !a.subPolicyFilterActive() {
		return true
	}
	tags := effectiveSubTags(sub)
	switch a.subPolicyMode() {
	case subPolicyFilterHas:
		for _, tid := range a.subPolicySelectedTags() {
			if !subscription.HasTag(tags, tid) {
				return false
			}
		}
		return true
	case subPolicyFilterPreset:
		return subscription.MatchTrackingPreset(tags) == strings.TrimSpace(a.fs().subPolicyPreset)
	default: // subPolicyFilterMissing: missing ANY selected tag
		for _, tid := range a.subPolicySelectedTags() {
			if !subscription.HasTag(tags, tid) {
				return true
			}
		}
		return false
	}
}

func (a *App) subPolicyFilterFingerprint() uint64 {
	if !a.subPolicyFilterActive() {
		return 0
	}
	st := a.fs()
	h := newFNV64a()
	mode := a.subPolicyMode()
	fnvWriteStr(h, mode)
	if mode == subPolicyFilterPreset {
		fnvWriteStr(h, strings.TrimSpace(st.subPolicyPreset))
	} else {
		for _, tid := range a.subPolicySelectedTags() {
			fnvWriteStr(h, tid)
		}
	}
	return h.Sum64()
}

func (a *App) resetSubPolicyFilter() {
	st := a.fs()
	st.subPolicyTags = nil
	st.subPolicyPreset = ""
}

// ResetSubPolicyFilter clears and collapses the session-only /subscriptions
// policy filter (used by tests and uishots scene setup).
func (a *App) ResetSubPolicyFilter() {
	st := a.fs()
	st.subPolicyOpen = false
	st.subPolicyMode = subPolicyFilterMissing
	st.subPolicyTags = nil
	st.subPolicyPreset = ""
}

func (a *App) openSubscriptionsWithPolicyPreset(presetID string) {
	st := a.fs()
	a.SubSearchQuery = ""
	st.subSearchApplied = ""
	st.subPolicyOpen = true
	st.subPolicyMode = subPolicyFilterPreset
	st.subPolicyTags = nil
	st.subPolicyPreset = strings.TrimSpace(presetID)
	a.SubDetailOpen = false
	a.SubAccountsOpen = false
	a.SubChecksOpen = false
	a.SubManageMenuOpen = false
	a.SubManageModalMode = ""
	a.Navigate(RouteSubscriptions)
}

func formatQuotedTagNames(tagIDs []string) string {
	names := make([]string, 0, len(tagIDs))
	for _, id := range tagIDs {
		if def, ok := subscription.CapabilityTagByID(id); ok {
			names = append(names, "「"+def.Name+"」")
		} else {
			names = append(names, "「"+id+"」")
		}
	}
	return strings.Join(names, "")
}

func (a *App) subPolicyToggleButtonText(matchedCount int) string {
	if !a.subPolicyFilterActive() {
		return "策略筛选"
	}
	switch a.subPolicyMode() {
	case subPolicyFilterPreset:
		return fmt.Sprintf("策略：%s · %d", subscription.TrackingPresetName(a.fs().subPolicyPreset), matchedCount)
	case subPolicyFilterHas:
		sel := a.subPolicySelectedTags()
		if len(sel) == 1 {
			def, _ := subscription.CapabilityTagByID(sel[0])
			return fmt.Sprintf("策略：含 %s · %d", firstNonEmptyStrUI(def.Name, sel[0]), matchedCount)
		}
		return fmt.Sprintf("策略：含 %d 项 · %d", len(sel), matchedCount)
	default:
		sel := a.subPolicySelectedTags()
		if len(sel) == 1 {
			def, _ := subscription.CapabilityTagByID(sel[0])
			return fmt.Sprintf("策略：缺 %s · %d", firstNonEmptyStrUI(def.Name, sel[0]), matchedCount)
		}
		return fmt.Sprintf("策略：缺 %d 项 · %d", len(sel), matchedCount)
	}
}

func (a *App) renderSubPolicyFilterPanel(c *ui.Context, searchBase []subscription.Subscription) {
	st := a.fs()
	mode := a.subPolicyMode()
	active := a.subPolicyFilterActive()
	allTags := subscription.AllCapabilityTags()
	presets := subscription.AllTrackingPresets()

	ui.Column(c).
		Label("订阅策略筛选栏").
		FillWidth().
		Padding(10, 12).
		Radius(12).
		Background(ColorBgMain).
		Border(1, ColorBorder).
		Gap(8).
		Shrink(0).
		ClipX().
		Children(func() {
			ui.Row(c).
				FillWidth().
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Gap(8).
				Wrap().
				ClipX().
				Children(func() {
					renderSegmentedPills(c, mode, []segmentedChoice{
						{Key: subPolicyFilterMissing, Text: "未开启", Label: "策略筛选模式：未开启"},
						{Key: subPolicyFilterHas, Text: "已开启", Label: "策略筛选模式：已开启"},
						{Key: subPolicyFilterPreset, Text: "按预设", Label: "策略筛选模式：按预设"},
					}, func(next string) {
						st.subPolicyMode = next
						if next == subPolicyFilterPreset {
							st.subPolicyTags = nil
						} else {
							st.subPolicyPreset = ""
						}
					})
					ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
						if active {
							if OutlinePillButton(c, "重置", "重置策略筛选").Clicked() {
								a.resetSubPolicyFilter()
							}
						}
						if OutlinePillButton(c, "收起", "收起策略筛选").Clicked() {
							st.subPolicyOpen = false
						}
					})
				})

			ui.Row(c).
				Label("策略筛选条件选项行").
				FillWidth().
				Gap(6).
				AlignItems(ui.Center).
				Wrap().
				ClipX().
				Children(func() {
					if mode == subPolicyFilterPreset {
						presetCounts := make(map[string]int, len(presets)+1)
						for _, sub := range searchBase {
							presetCounts[subscription.MatchTrackingPreset(effectiveSubTags(sub))]++
						}
						for _, item := range presets {
							p := item
							on := st.subPolicyPreset == p.ID
							text := fmt.Sprintf("%s · %d", p.Name, presetCounts[p.ID])
							if toggleChipSized(c, text, "策略筛选预设："+p.ID, on, 4, 10, 12).Tooltip(p.Description).Clicked() {
								if on {
									st.subPolicyPreset = ""
								} else {
									st.subPolicyPreset = p.ID
								}
							}
						}
						customOn := st.subPolicyPreset == subscription.PresetCustom
						customText := fmt.Sprintf("自定义 · %d", presetCounts[subscription.PresetCustom])
						if toggleChipSized(c, customText, "策略筛选预设："+subscription.PresetCustom, customOn, 4, 10, 12).
							Tooltip("使用非内置预设的任意 7 项标签组合").Clicked() {
							if customOn {
								st.subPolicyPreset = ""
							} else {
								st.subPolicyPreset = subscription.PresetCustom
							}
						}
						return
					}

					tagHasCount := make(map[string]int, len(allTags))
					for _, sub := range searchBase {
						tags := effectiveSubTags(sub)
						for _, tid := range tags {
							tagHasCount[tid]++
						}
					}
					totalBase := len(searchBase)
					for _, item := range allTags {
						tag := item
						on := st.subPolicyTags[tag.ID]
						cnt := tagHasCount[tag.ID]
						if mode == subPolicyFilterMissing {
							cnt = max(0, totalBase-cnt)
						}
						text := fmt.Sprintf("%s · %d", tag.Name, cnt)
						if toggleChipSized(c, text, "策略筛选标签："+tag.ID, on, 4, 10, 12).Tooltip(tag.Description).Clicked() {
							if st.subPolicyTags == nil {
								st.subPolicyTags = make(map[string]bool)
							}
							if on {
								delete(st.subPolicyTags, tag.ID)
							} else {
								st.subPolicyTags[tag.ID] = true
							}
						}
					}
				})
		})
}

func (a *App) renderSubPolicyActionBar(c *ui.Context, matched []subscription.Subscription) {
	if !a.subPolicyFilterActive() || len(matched) == 0 {
		return
	}
	st := a.fs()
	mode := a.subPolicyMode()
	selTags := a.subPolicySelectedTags()

	var summary, actionText string
	switch mode {
	case subPolicyFilterHas:
		if len(selTags) == 1 {
			summary = fmt.Sprintf("共 %d 个订阅已开启%s", len(matched), formatQuotedTagNames(selTags))
		} else {
			summary = fmt.Sprintf("共 %d 个订阅已同时开启%s", len(matched), formatQuotedTagNames(selTags))
		}
		actionText = "批量移除所选策略…"
	case subPolicyFilterPreset:
		summary = fmt.Sprintf("共 %d 个订阅处于「%s」模式", len(matched), subscription.TrackingPresetName(st.subPolicyPreset))
		actionText = fmt.Sprintf("批量修改这 %d 个订阅…", len(matched))
	default:
		if len(selTags) == 1 {
			summary = fmt.Sprintf("共 %d 个订阅未开启%s", len(matched), formatQuotedTagNames(selTags))
		} else {
			summary = fmt.Sprintf("共 %d 个订阅未开启%s（缺任一项）", len(matched), formatQuotedTagNames(selTags))
		}
		actionText = "批量开启所选策略…"
	}

	ui.Row(c).
		Label("策略筛选结果动作条").
		FillWidth().
		Padding(8, 12).
		Radius(10).
		Background(ColorBgSecondary).
		Border(1, ColorBorder).
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Gap(8).
		Wrap().
		Shrink(0).
		ClipX().
		Children(func() {
			ui.Text(c, summary).FontSize(12).FontWeight(500).TextColor(ColorTextMain).MaxLines(2).Shrink(1)
			ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
				if !st.subPolicyOpen {
					if OutlinePillButton(c, "重置", "动作条重置策略筛选").Clicked() {
						a.resetSubPolicyFilter()
					}
				}
				if AccentOutlinePillButton(c, actionText, "策略筛选批量操作").Clicked() {
					subIDs := make([]string, 0, len(matched))
					for _, sub := range matched {
						if key := ruleBatchSubKey(sub); key != "" {
							subIDs = append(subIDs, key)
						}
					}
					switch mode {
					case subPolicyFilterHas:
						a.openMultiTagBatchDialogPrefilled(subscription.TagBatchRemove, selTags, subIDs, multiBatchFilterContext)
					case subPolicyFilterPreset:
						a.openMultiTagBatchDialogPrefilled(subscription.TagBatchAdd, nil, subIDs, multiBatchFilterAll)
					default:
						a.openMultiTagBatchDialogPrefilled(subscription.TagBatchAdd, selTags, subIDs, multiBatchFilterContext)
					}
				}
			})
		})
}

func (a *App) filteredSubscriptionItems(query, sortMode string) ([]subGridItem, []subscription.Subscription) {
	sortMode = uistate.NormalizeSubSort(sortMode)
	authors := a.libraryStatistics.Authors
	var authorsFirst *library.ItemAuthor
	if len(authors) > 0 {
		authorsFirst = &authors[0]
	}
	policyHash := a.subPolicyFilterFingerprint()
	sig := subGridItemsSig{
		subsRev:      a.subsRev,
		subsN:        len(a.Subscriptions),
		statsRev:     a.statsRev,
		authorsN:     len(authors),
		authorsFirst: authorsFirst,
		authorsHash:  a.libraryAuthorsLatestFingerprint(),
		search:       query,
		sort:         sortMode,
		hash:         a.subscriptionsAccountsFingerprint(),
		policyHash:   policyHash,
	}
	st := a.fs()
	if st.subGridItems != nil && st.subGridSubs != nil && st.subGridSig == sig {
		return st.subGridItems, st.subGridSubs
	}

	latestByAcc := make(map[string]int64, len(authors))
	for _, au := range authors {
		normSite, normUID := library.NormalizeAuthorUID(au.Site, au.UID, au.Mid)
		if normUID == "" || au.LatestPubTs <= 0 {
			continue
		}
		k := normSite + ":" + normUID
		if au.LatestPubTs > latestByAcc[k] {
			latestByAcc[k] = au.LatestPubTs
		}
	}

	base := a.filteredSubscriptions(query)
	policyActive := a.subPolicyFilterActive()
	items := make([]subGridItem, 0, len(base))
	for _, s := range base {
		if policyActive && !a.subPolicyMatches(s) {
			continue
		}
		latestTs := s.LatestUpdateTs
		if latestTs < 0 {
			latestTs = 0
		}
		for _, ref := range subscriptionAuthorRefs(s) {
			if ts := latestByAcc[ref.Site+":"+ref.UID]; ts > latestTs {
				latestTs = ts
			}
		}
		items = append(items, subGridItem{
			sub:      s,
			latestTs: latestTs,
		})
	}

	if sortMode == uistate.SubSortRecent && len(items) > 1 {
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].latestTs != items[j].latestTs {
				return items[i].latestTs > items[j].latestTs
			}
			return false
		})
	}

	subs := make([]subscription.Subscription, len(items))
	for i := range items {
		subs[i] = items[i].sub
	}
	st.subGridSig = sig
	st.subGridItems = items
	st.subGridSubs = subs
	return items, subs
}

func (a *App) filteredSubscriptions(query string) []subscription.Subscription {
	sig := filteredSubsSig{
		subsRev: a.subsRev,
		subsN:   len(a.Subscriptions),
		search:  query,
		hash:    a.subscriptionsAccountsFingerprint(),
	}
	st := a.fs()
	if st.filteredSubs != nil && st.filteredSubsSig == sig {
		return st.filteredSubs
	}
	filtered := make([]subscription.Subscription, 0, len(a.Subscriptions))
	for _, s := range a.Subscriptions {
		if query != "" {
			matched := strings.Contains(strings.ToLower(s.Name), query) ||
				strings.Contains(strings.ToLower(s.Uname), query) ||
				strings.Contains(strings.ToLower(s.Note), query)
			for _, acc := range s.Accounts {
				if strings.Contains(strings.ToLower(acc.Name), query) ||
					strings.Contains(strings.ToLower(acc.UID), query) ||
					strings.Contains(strings.ToLower(acc.UniqueID), query) {
					matched = true
					break
				}
			}
			if !matched {
				for _, lnk := range s.Links {
					if strings.Contains(strings.ToLower(lnk.Label), query) ||
						strings.Contains(strings.ToLower(lnk.URL), query) {
						matched = true
						break
					}
				}
			}
			if !matched {
				continue
			}
		}
		filtered = append(filtered, s)
	}
	st.filteredSubsSig = sig
	st.filteredSubs = filtered
	return filtered
}

func (a *App) renderSubscriptionsNarrowSelector(c *ui.Context) {
	activeKey := "all"
	if a.SubAccountsOpen {
		activeKey = "accounts"
	} else if a.SubChecksOpen {
		activeKey = "checks"
	}
	opts := []struct {
		key   string
		text  string
		label string
	}{
		{"all", "全部订阅", "订阅页全部订阅"},
		{"accounts", "全部账号", "订阅页全部账号"},
		{"checks", "检查计划", "订阅页检查计划"},
	}
	ui.Row(c).
		Label("订阅窄窗切换栏").
		FillWidth().
		Padding(8, 12).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		Background(ColorBgMain).
		Gap(6).
		Wrap().
		Shrink(0).
		ClipX().
		Children(func() {
			for _, opt := range opts {
				o := opt
				active := activeKey == o.key
				btn := ui.ButtonBase(c).Label(o.label).Padding(5, 10).Radius(999).Center().Shrink(0)
				if active {
					btn.Background(ColorAccentBg).Border(1, ColorAccent)
				} else {
					btn.Background(ColorBgSecondary).Border(1, ColorBorder)
					if btn.Hovered() {
						btn.Background(ColorHover)
					}
				}
				btn.Children(func() {
					t := ui.Text(c, o.text).FontSize(12).SingleLine()
					if active {
						t.FontWeight(600).TextColor(ColorAccent)
					} else {
						t.FontWeight(500).TextColor(ColorTextMuted)
					}
				})
				if btn.Clicked() {
					switch o.key {
					case "all":
						a.SubDetailOpen = false
						a.SubAccountsOpen = false
						a.SubChecksOpen = false
						a.SubManageMenuOpen = false
						a.SubManageModalMode = ""
					case "accounts":
						a.openSubscriptionAccounts()
					case "checks":
						a.openSubscriptionChecks()
					}
				}
			}
		})
}

func (a *App) renderSubscriptionsRoute(c *ui.Context) {
	if a.SubDetailOpen && a.SelectedSubID != "" {
		for i := range a.Subscriptions {
			if a.Subscriptions[i].ID == a.SelectedSubID {
				sub := a.Subscriptions[i]
				a.renderSubscriptionDetailView(c, &sub)
				return
			}
		}
		a.SubDetailOpen = false
	}
	if !a.panelShown {
		a.renderSubscriptionsNarrowSelector(c)
	}
	if a.SubAccountsOpen {
		a.renderSubscriptionAccountsView(c)
		return
	}
	if a.SubChecksOpen {
		a.renderSubscriptionsChecksView(c)
		return
	}

	a.ensureLibraryStatisticsFresh()

	ui.Column(c).Grow(1).FillWidth().Padding(16).Gap(14).ClipX().Children(func() {
		st := a.fs()
		sortMode := a.effectiveSubSort()
		// Search filter bar + policy filter toggle + sort selector (docs/ui.md §3.9)
		ui.Row(c).
			Label("订阅搜索与排序栏").
			FillWidth().
			AlignItems(ui.Center).
			Gap(8).
			Shrink(0).
			ClipX().
			Children(func() {
				ui.Row(c).
					Grow(1).
					Shrink(1).
					Padding(4, 12).
					Radius(999).
					Background(ColorBgMain).
					Border(1, ColorBorder).
					AlignItems(ui.Center).
					Gap(8).
					ClipX().
					Children(func() {
						DrawIcon(c, "search", 16, ColorTextMuted, 1.75)
						inp := ui.TextInputBase(c, &a.SubSearchQuery).
							Placeholder("搜索订阅名称、备注或关联账号昵称…").
							Label("订阅搜索过滤框").
							Padding(6, 4).
							Grow(1).
							Shrink(1)
						if !inp.Composing() {
							st.subSearchApplied = a.SubSearchQuery
						}
						if a.SubSearchQuery != "" {
							if OutlinePillButton(c, "清除", "清除订阅搜索").Clicked() {
								a.SubSearchQuery = ""
								st.subSearchApplied = ""
							}
						}
					})

				policyActive := len(a.Subscriptions) > 0 && a.subPolicyFilterActive()
				filterBtnText := "策略筛选"
				if policyActive {
					previewQuery := strings.ToLower(strings.TrimSpace(st.subSearchApplied))
					_, previewMatched := a.filteredSubscriptionItems(previewQuery, sortMode)
					filterBtnText = a.subPolicyToggleButtonText(len(previewMatched))
				}
				filterBtn := ui.ButtonBase(c).
					Label("订阅策略筛选开关").
					Tooltip("按未开启/已开启缓存标签或追踪预设筛选订阅").
					Padding(7, 12).
					Radius(999).
					AlignItems(ui.Center).
					Shrink(0).
					Disabled(len(a.Subscriptions) == 0)
				if policyActive {
					filterBtn.Background(ColorAccentBg).Border(1, ColorAccent)
				} else if len(a.Subscriptions) > 0 && st.subPolicyOpen {
					filterBtn.Background(ColorBgSecondary).Border(1, ColorBorderStrong)
				} else {
					filterBtn.Background(ColorBgMain).Border(1, ColorBorderStrong)
					if filterBtn.Hovered() {
						filterBtn.Background(ColorHover)
					}
				}
				filterBtn.Children(func() {
					col := ColorTextMain
					weight := 500
					if policyActive {
						col = ColorAccent
						weight = 600
					}
					ui.Text(c, filterBtnText).FontSize(12).FontWeight(weight).TextColor(col).SingleLine()
				})
				if filterBtn.Clicked() && len(a.Subscriptions) > 0 {
					st.subPolicyOpen = !st.subPolicyOpen
				}

				shown := subSortOptionName(sortMode)
				if ui.Select(c, &shown, subSortOptionLabels).Label("订阅排序方式").Shrink(0).Changed() {
					a.setSubSort(subSortOptionValue(shown))
					sortMode = a.effectiveSubSort()
				}
			})

		if len(a.Subscriptions) == 0 {
			ui.Column(c).FillWidth().Padding(36, 16).Radius(16).Background(ColorBgMain).Border(1, ColorBorder).AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Text(c, "还没有订阅").FontSize(16).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				ui.Text(c, "把你关心的人建成订阅，一个人可以关联他的多个账号。").FontSize(13).TextColor(ColorTextMuted).MaxLines(2)
				ui.Row(c).Gap(10).Children(func() {
					if OutlinePillButton(c, "从关注列表导入", "空状态导入关注").Clicked() {
						a.openImportFollowingsModal()
					}
				})
			})
			return
		}

		query := strings.ToLower(strings.TrimSpace(st.subSearchApplied))
		searchBase := a.filteredSubscriptions(query)
		if st.subPolicyOpen {
			a.renderSubPolicyFilterPanel(c, searchBase)
		}

		policyHash := a.subPolicyFilterFingerprint()
		if query != a.subListQuery || sortMode != a.subListSort || policyHash != st.subListPolicyHash {
			a.SubListState.ScrollTo(0, ui.Start)
			a.subListQuery = query
			a.subListSort = sortMode
			st.subListPolicyHash = policyHash
		}
		items, filtered := a.filteredSubscriptionItems(query, sortMode)

		a.renderSubPolicyActionBar(c, filtered)

		if len(items) == 0 {
			ui.Column(c).FillWidth().Padding(28, 16).Radius(16).Background(ColorBgMain).Border(1, ColorBorder).AlignItems(ui.Center).Gap(8).Children(func() {
				if a.subPolicyFilterActive() {
					ui.Text(c, "没有符合当前筛选条件的订阅").FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, "所有订阅均已满足条件，或可调整关键词与策略筛选。").FontSize(12).TextColor(ColorTextMuted).SingleLine()
					if OutlinePillButton(c, "重置策略筛选", "空态重置策略筛选").Clicked() {
						a.resetSubPolicyFilter()
					}
				} else {
					ui.Text(c, "没有匹配的订阅").FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, "请尝试其他关键词或清除搜索条件。").FontSize(12).TextColor(ColorTextMuted).SingleLine()
				}
			})
			return
		}

		cols := a.subscriptionGridCols(c)
		rowCount := (len(items) + cols - 1) / cols
		now := time.Now()
		a.SubListState.Key = func(rowIdx int) any {
			start := rowIdx * cols
			if start >= 0 && start < len(items) {
				return "row:" + sortMode + ":" + items[start].sub.ID
			}
			return rowIdx
		}
		ui.List(c, &a.SubListState, rowCount, func(rowIdx int) {
			start := rowIdx * cols
			end := min(start+cols, len(items))
			ui.Row(c).
				FillWidth().
				Padding(10, 4).
				Gap(12).
				AlignItems(ui.Start).
				Justify(ui.Start).
				ClipX().
				Children(func() {
					for idx := start; idx < end; idx++ {
						a.renderSubscriptionGridCell(c, items[idx], now)
					}
					for pad := end - start; pad < cols; pad++ {
						ui.Box(c).Grow(1).Height(1)
					}
				})
		}).Label("订阅列表").Grow(1).FillWidth()
		a.refreshGridLive(c, filtered, cols)
	})
}

func renderSubGridLiveBadge(c *ui.Context, label string, recording bool, onClick func()) {
	badgeBtn := ui.ButtonBase(c).
		Absolute().
		Bottom(0).
		Left(16).
		Right(16).
		Height(22).
		Radius(999).
		Label(label).
		Background(ColorLive).
		Border(1.5, ColorWhite).
		Justify(ui.Center).
		AlignItems(ui.Center)
	badgeBtn.Children(func() {
		ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
			if recording {
				ui.Box(c).Size(7, 7).Radius(3.5).Background(ColorDotRed)
				ui.Text(c, "录制中").FontSize(10).FontWeight(600).TextColor(ColorWhite).SingleLine()
			} else {
				ui.Text(c, "直播").FontSize(10).FontWeight(600).TextColor(ColorWhite).SingleLine()
			}
		})
	})
	if badgeBtn.Clicked() && onClick != nil {
		onClick()
	}
}

func (a *App) renderSubscriptionGridCell(c *ui.Context, item subGridItem, now time.Time) {
	s := item.sub
	liveRoom := a.findSubscriptionLiveRoom(s)
	liveAcct := a.findSubscriptionLiveAccount(s)
	roomActive := liveRoom != nil && (liveRoom.LiveStatus == 1 || liveRoom.Recording)
	acctActive := liveAcct != nil && (liveAcct.LiveStatus == 1 || liveAcct.Recording)
	isLive := roomActive || acctActive

	updatedText := formatSubGridUpdatedAt(item.latestTs, now)
	updatedColor := ColorTextMuted
	updatedTip := "暂无本机缓存或更新记录"
	if item.latestTs > 0 {
		updatedTip = "本机最近更新：" + FormatTimestamp(item.latestTs)
	} else {
		updatedColor = ColorTextFaint
	}

	// Subscription grid cell: 92px circular avatar + name + subtle offline last-updated caption;
	// NEVER render a site badge here (docs/ui.md §3.4, §3.9).
	ui.Column(c).
		Grow(1).
		Padding(8, 6).
		Radius(16).
		AlignItems(ui.Center).
		Gap(6).
		ClipX().
		Children(func() {
			ui.Box(c).Size(98, 98).Shrink(0).Children(func() {
				pSite, pUID := subscriptionPrimarySiteAndUID(s)
				a.renderAccountAvatar(c, pSite, s.Name, pUID, s.Mid, 92, isLive, "选择订阅 "+s.ID, func() {
					a.OpenSubscriptionDetail(s)
				}, s.Face)

				// Prefer whichever active account is recording, then whichever is live.
				useRoom := false
				if roomActive && acctActive {
					useRoom = liveRoom.Recording || !liveAcct.Recording
				} else {
					useRoom = roomActive
				}
				if useRoom {
					rm := *liveRoom
					badgeLabel := fmt.Sprintf("网格开始录制 %d", rm.RoomID)
					if rm.Recording {
						badgeLabel = fmt.Sprintf("网格停止录制 %d", rm.RoomID)
					}
					renderSubGridLiveBadge(c, badgeLabel, rm.Recording, func() {
						if rm.Recording {
							a.stopLiveRecording(rm.RoomID)
						} else {
							a.startLiveRecording(rm.RoomID)
						}
					})
				} else if acctActive {
					st := *liveAcct
					badgeLabel := "网格开始录制 " + st.AccountKey
					if st.Recording {
						badgeLabel = "网格停止录制 " + st.AccountKey
					}
					renderSubGridLiveBadge(c, badgeLabel, st.Recording, func() {
						if st.Recording {
							a.stopAccountLiveRecording(firstNonEmptyStrUI(st.RecordingKey, st.AccountKey))
						} else {
							a.startAccountLiveRecording(st.Site, st.UID, firstNonEmptyStrUI(st.WebRID, st.RoomID))
						}
					})
				}
			})

			nameBtn := ui.ButtonBase(c).
				FillWidth().
				Padding(2, 4).
				Justify(ui.Center).
				AlignItems(ui.Center).
				ClipX()
			nameBtn.Children(func() {
				ui.Column(c).
					FillWidth().
					AlignItems(ui.Center).
					Gap(2).
					ClipX().
					Children(func() {
						ui.Text(c, s.Name).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
						ui.Box(c).Label("订阅最近更新：" + s.ID).Tooltip(updatedTip).Children(func() {
							ui.Text(c, updatedText).
								FontSize(11).
								TextColor(updatedColor).
								SingleLine()
						})
					})
			})
			if nameBtn.Clicked() {
				a.OpenSubscriptionDetail(s)
			}
		})
}

func (a *App) refreshSingleAccountLive(siteID, uid string) {
	normSite := normalizeSiteIDUI(siteID)
	uid = strings.TrimSpace(uid)
	if uid == "" || a.backend == nil || normSite == "weibo" {
		return
	}
	backend := a.backend
	if normSite == "bilibili" {
		if mid, err := strconv.ParseInt(uid, 10, 64); err == nil && mid > 0 {
			a.visibleLiveStopped = false
			requestGuarded(a, "visible-live:"+normSite+":"+uid, func() bool {
				return a.CurrentRoute == RouteSubscriptions && backend.StatusOf("bilibili").LoggedIn
			}, func(ctx context.Context) ([]live.RoomState, error) {
				return backend.LiveStatus(ctx, []int64{mid})
			}, a.mergeLiveRooms, a.handleVisibleLiveError)
			return
		}
	}
	key := normSite + ":" + uid
	requestGuarded(a, "visible-live:"+key, func() bool {
		return a.CurrentRoute == RouteSubscriptions && backend.StatusOf(normSite).LoggedIn
	}, func(ctx context.Context) ([]service.LiveAccountState, error) {
		return backend.LiveStatuses(ctx, []string{key})
	}, func(states []service.LiveAccountState) {
		a.LiveRooms = bilibiliLiveRooms(backend.ListLiveRooms())
		a.mergeLiveAccountStates(states)
	}, a.showError)
}

// subscriptionForAuthor finds the subscription that owns (siteID, uid) or mid in O(1).
func (a *App) subscriptionForAuthor(siteID, uid string, mid int64) (subscription.Subscription, bool) {
	return a.ownerOfAccountInMemory(siteID, uid, mid)
}

func roomMatchesSubscription(sub subscription.Subscription, rm *live.RoomState) bool {
	if sub.Mid > 0 && rm.UID == sub.Mid {
		return true
	}
	uidStr := strconv.FormatInt(rm.UID, 10)
	for _, acc := range sub.Accounts {
		if normalizeSiteIDUI(acc.Site) == "bilibili" && strings.TrimSpace(acc.UID) == uidStr {
			return true
		}
	}
	return false
}

// findSubscriptionLiveRoom finds the best matching Bilibili room for sub,
// prioritizing recording rooms, then live rooms, then any matching room.
func (a *App) findSubscriptionLiveRoom(sub subscription.Subscription) *live.RoomState {
	var liveMatch, anyMatch *live.RoomState
	for i := range a.LiveRooms {
		rm := &a.LiveRooms[i]
		if !roomMatchesSubscription(sub, rm) {
			continue
		}
		if rm.Recording {
			return rm
		}
		if rm.LiveStatus == 1 && liveMatch == nil {
			liveMatch = rm
		}
		if anyMatch == nil {
			anyMatch = rm
		}
	}
	if liveMatch != nil {
		return liveMatch
	}
	return anyMatch
}

// findSubscriptionLiveAccount finds the best active (recording or live) account
// for sub, prioritizing recording accounts over merely live accounts.
func (a *App) findSubscriptionLiveAccount(sub subscription.Subscription) *service.LiveAccountState {
	var liveMatch *service.LiveAccountState
	for i := range a.LiveAccounts {
		st := &a.LiveAccounts[i]
		if st.LiveStatus != 1 && !st.Recording {
			continue
		}
		matched := false
		for _, acc := range sub.Accounts {
			if strings.EqualFold(st.Site, acc.Site) && st.UID == acc.UID {
				matched = true
				break
			}
		}
		if !matched && len(sub.Accounts) == 0 && strings.EqualFold(st.Site, sub.Site) && st.UID != "" && st.UID == subscriptionPrimaryUID(sub) {
			matched = true
		}
		if !matched {
			continue
		}
		if st.Recording {
			return st
		}
		if liveMatch == nil {
			liveMatch = st
		}
	}
	return liveMatch
}

func (a *App) isSubscriptionLive(sub subscription.Subscription) bool {
	if rm := a.findSubscriptionLiveRoom(sub); rm != nil && (rm.LiveStatus == 1 || rm.Recording) {
		return true
	}
	if st := a.findSubscriptionLiveAccount(sub); st != nil && (st.LiveStatus == 1 || st.Recording) {
		return true
	}
	return false
}

// settingChoice is one option of a setting: the value kept and the name shown.
type settingChoice struct{ value, name string }

func numberChoices(values ...string) []settingChoice {
	out := make([]settingChoice, len(values))
	for i, v := range values {
		out[i] = settingChoice{v, v}
	}
	return out
}

// settingChoiceRow is a setting chosen from named options (enabled wrapper).
func settingChoiceRow(c *ui.Context, title, note, label string, value *string, options []settingChoice) bool {
	return settingChoiceRowDisabled(c, title, note, label, value, options, false)
}

func settingSwitchRow(c *ui.Context, title, desc, switchLabel string, value *bool) bool {
	return settingSwitchRowDisabled(c, title, desc, switchLabel, value, false)
}

func firstNonEmptyStrUI(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
