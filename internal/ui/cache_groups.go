package ui

import (
	"fmt"
	"slices"
	"strings"

	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

type cacheGroupState struct {
	search, query, feature string
	undo                   []subscription.RuleChange
	expanded               map[string]bool
}

type cacheGroup struct {
	preset  subscription.TrackingPreset
	members []subscription.Subscription
}

func capabilityIcon(c *ui.Context, id string) ui.Element {
	var name string
	color := ColorAccent
	switch id {
	case subscription.TagScheduledCheck:
		name, color = "clock", ColorTextMuted
	case subscription.TagCacheVideo:
		name = "video"
	case subscription.TagCacheDraw:
		name, color = "image", ui.Hex("#16856f")
	case subscription.TagCacheWord:
		name, color = "text-only", ui.Hex("#8853cc")
	case subscription.TagCacheForward:
		name, color = "share", ui.Hex("#1387a6")
	case subscription.TagFullCache:
		name, color = "layers", ui.Hex("#ba731c")
	case subscription.TagAutoRecord:
		name, color = "live", ui.Hex("#db4369")
	}
	return DrawIcon(c, name, 18, color, 1.6)
}

func renderFeatureIcons(c *ui.Context, key string, tags []string, gap float32) {
	ui.Row(c).Label("已开启功能：" + key).Gap(gap).AlignItems(ui.Center).Wrap().Children(func() {
		for _, id := range tags {
			if tag, ok := subscription.CapabilityTagByID(id); ok {
				capabilityIcon(c, id).Label("功能图标：" + key + "/" + id).Tooltip(tag.Name)
			}
		}
	})
}

func subDisplayName(s subscription.Subscription) string {
	return firstNonEmptyStrUI(s.Name, s.Uname, ruleBatchSubKey(s))
}

func (a *App) renderCacheRulesSettings(c *ui.Context) {
	tags := a.backend.ListCapabilityTags()
	presets := a.backend.TrackingPresets()
	counts := map[string]int{}
	for _, s := range a.Subscriptions {
		for _, tag := range effectiveSubTags(s) {
			counts[tag]++
		}
	}
	a.renderCacheGroupTitle(c)
	groups, matched := a.cacheGroupList(presets)
	a.renderCacheFilters(c, tags, counts, matched, len(groups))
	if len(groups) == 0 {
		ui.Text(c, "没有匹配的订阅").TextColor(ColorTextMuted).FontSize(14)
		return
	}
	w, _ := c.Size()
	available := a.pageWidth(w-railWidth-a.contextPanelWidth(w)) - 40
	columns := max(1, min(3, int((available+16)/324)))
	for len(groups) > 0 {
		n := 1
		if groups[0].compact() {
			for n < min(columns, len(groups)) && groups[n].compact() {
				n++
			}
		}
		cardWidth := (available - 16*float32(n-1)) / float32(n)
		ui.Row(c).FillWidth().Gap(16).AlignItems(ui.Stretch).Children(func() {
			for _, g := range groups[:n] {
				a.renderCacheGroup(c, g, cardWidth)
			}
		})
		groups = groups[n:]
	}
}

func (a *App) renderCacheGroupTitle(c *ui.Context) {
	ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Wrap().Children(func() {
		ui.Text(c, "按方案分组").FontSize(22).FontWeight(700).TextColor(ColorTextMain)
		ui.Box(c).Background(ColorBgSecondary).Radius(6).Padding(5, 9).Children(func() {
			ui.Text(c, fmt.Sprintf("%d 个订阅", len(a.Subscriptions))).FontSize(13).TextColor(ColorTextMuted)
		})
		ui.Box(c).Grow(1)
		if len(a.cacheGroups.undo) > 0 && cacheAction(c, "撤销上次调整", "撤销订阅方案") {
			if _, err := a.backend.ApplyRuleChanges(a.cacheGroups.undo); err != nil {
				a.showError(err)
			} else {
				a.cacheGroups.undo = nil
				a.syncSelectedSubAfterTagBatch()
				a.notifyInfo("已撤销上次调整")
			}
		}
		if cacheAction(c, "批量设置…", "打开批量设置订阅标签") {
			a.openMultiTagBatchDialog()
		}
		create := ui.PrimaryButton(c, "").Label("新建订阅标签").Radius(8).Padding(8, 14).Height(36).Gap(7).Background(ColorAccent)
		create.Children(func() {
			DrawIcon(c, "plus", 16, ColorWhite, 1.6)
			ui.Text(c, "新建方案").FontSize(14).FontWeight(600).TextColor(ColorWhite)
		})
		if create.Clicked() {
			a.presetEditor = &presetEditor{draft: subscription.TrackingPreset{Tags: []string{subscription.TagScheduledCheck}}}
		}
	})
}

func cacheAction(c *ui.Context, text, label string) bool {
	button := ui.ButtonBase(c).Label(label).Padding(7, 2).Radius(6)
	if button.Hovered() {
		button.Background(ColorAccentBg)
	}
	button.Children(func() { ui.Text(c, text).FontSize(13).FontWeight(500).TextColor(ColorAccent).SingleLine() })
	return button.Clicked()
}

func (a *App) renderCacheFilters(c *ui.Context, tags []subscription.CapabilityTag, counts map[string]int, matched, groups int) {
	st := &a.cacheGroups
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Wrap().Children(func() {
		ui.Row(c).Width(224).Height(36).AlignItems(ui.Center).Border(1, ColorBorder).Radius(8).Padding(0, 10).Gap(6).Children(func() {
			DrawIcon(c, "search", 17, ColorTextMuted, 1.5)
			input := ui.TextInput(c, &st.search).Label("搜索缓存订阅").Placeholder("搜索订阅名称").Border(0, ColorBorder).Padding(2).Grow(1)
			if !input.Composing() {
				st.query = strings.ToLower(strings.TrimSpace(st.search))
			}
		})
		title := "全部功能"
		if tag, ok := subscription.CapabilityTagByID(st.feature); ok {
			title = tag.Name
		}
		filter := ui.ButtonBase(c).Label("按功能筛选").Width(136).Height(36).Padding(0, 12).Border(1, ColorBorder).Radius(8).AlignItems(ui.Center)
		filter.Children(func() {
			ui.Text(c, title).FontSize(14).TextColor(ColorTextMain).Grow(1).SingleLine()
			DrawIcon(c, "chevron-down", 14, ColorTextMain, 1.5)
		})
		filter.PopoverMenuButton(func(m *ui.Menu) {
			if m.Item("全部功能").Checked(st.feature == "").Chosen() {
				st.feature = ""
			}
			for _, tag := range tags {
				subtitle := fmt.Sprintf("已开启 %d · 未开启 %d", counts[tag.ID], len(a.Subscriptions)-counts[tag.ID])
				if m.Item(tag.Name).Subtitle(subtitle).Checked(tag.ID == st.feature).Chosen() {
					st.feature = tag.ID
				}
			}
		})
		if st.feature != "" || st.search != "" {
			if OutlinePillButton(c, "重置", "重置缓存筛选").Clicked() {
				st.search, st.query, st.feature = "", "", ""
			}
		}
		ui.Box(c).Grow(1)
		ui.Text(c, fmt.Sprintf("%d 个订阅 · %d 个分组", matched, groups)).Label("缓存订阅结果数").FontSize(13).TextColor(ColorTextMuted)
	})
	if tag, ok := subscription.CapabilityTagByID(st.feature); ok {
		enabled := counts[tag.ID]
		missing := len(a.Subscriptions) - enabled
		ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Wrap().Children(func() {
			capabilityIcon(c, tag.ID)
			ui.Row(c).Label("标签订阅数：" + tag.ID).Grow(1).Children(func() {
				ui.Text(c, fmt.Sprintf("已开启 %d · 未开启 %d", enabled, missing)).TextColor(ColorTextMuted).FontSize(13)
			})
			if missing > 0 && OutlinePillButton(c, fmt.Sprintf("看未开启 (%d)", missing), "查看未开启标签订阅："+tag.ID).Clicked() {
				a.openRuleBatchDialogWithFilter(tag.ID, tag.Name, tag.Description, ruleBatchFilterUnchecked)
			}
			if OutlinePillButton(c, "管理此功能", "管理标签订阅："+tag.ID).Clicked() {
				a.openRuleBatchDialog(tag.ID, tag.Name, tag.Description)
			}
		})
	}
}

func (g cacheGroup) compact() bool {
	switch g.preset.ID {
	case subscription.PresetLiveOnly, subscription.PresetWorksArchive, subscription.PresetRecordOnly:
		return len(g.members) <= 4
	}
	return false
}

func (a *App) cacheGroupList(presets []subscription.TrackingPreset) ([]cacheGroup, int) {
	st := &a.cacheGroups
	byID := make(map[string][]subscription.Subscription)
	matched := 0
	for _, s := range a.Subscriptions {
		if st.feature != "" && !subscription.HasTag(effectiveSubTags(s), st.feature) {
			continue
		}
		if st.query != "" && !strings.Contains(strings.ToLower(subDisplayName(s)), st.query) {
			continue
		}
		id := subscriptionPresetID(s)
		byID[id] = append(byID[id], s)
		matched++
	}
	filtering := st.query != "" || st.feature != ""
	presets = append(presets,
		subscription.TrackingPreset{ID: subscription.PresetCustom, Name: "单独设置"},
		subscription.TrackingPreset{ID: subscription.PresetManual, Name: "未设置"},
	)
	var small, large []cacheGroup
	for _, p := range presets {
		g := cacheGroup{preset: p, members: byID[p.ID]}
		individual := p.ID == subscription.PresetCustom || p.ID == subscription.PresetManual
		if len(g.members) == 0 && (filtering || individual) {
			continue
		}
		if !g.compact() {
			large = append(large, g)
		} else {
			small = append(small, g)
		}
	}
	// Put the shorter live-only header first. Keep the relative order stable as filters change.
	slices.SortStableFunc(small, func(a, b cacheGroup) int { return presetOrder(a.preset.ID) - presetOrder(b.preset.ID) })
	return append(small, large...), matched
}

func presetOrder(id string) int {
	switch id {
	case subscription.PresetLiveOnly:
		return 0
	case subscription.PresetWorksArchive:
		return 1
	case subscription.PresetRecordOnly:
		return 2
	}
	return 3
}

func (a *App) renderCacheGroup(c *ui.Context, g cacheGroup, width float32) {
	p := g.preset
	individual := p.ID == subscription.PresetCustom || p.ID == subscription.PresetManual
	tint, countColor := ColorAccentBg, ColorAccent
	switch p.ID {
	case subscription.PresetLiveOnly:
		tint, countColor = ui.Hex("#ffedf2"), ui.Hex("#cb355c")
	case subscription.PresetWorksArchive:
		tint, countColor = ui.Hex("#e4f7f2"), ui.Hex("#157964")
	case subscription.PresetRecordOnly:
		tint, countColor = ui.Hex("#fff4de"), ui.Hex("#965b10")
	case subscription.PresetCustom, subscription.PresetManual:
		tint = ColorBgSecondary
	}
	gap := float32(8)
	if width < 344 {
		gap = 2
	}
	ui.Column(c).Label("缓存方案："+p.ID).Grow(1).Basis(0).Border(1, ColorBorder).Radius(12).ClipX().Children(func() {
		ui.Row(c).FillWidth().MinHeight(60).Padding(14, 16).Gap(gap).AlignItems(ui.Center).Wrap().
			Gradient(tint, ui.Hex("#fafbfd"), 90).Radius(11, 11, 0, 0).BorderWidth(0, 0, 1, 0).BorderColor(ColorBorder).Children(func() {
			label := fmt.Sprintf("%s · %d", p.Name, len(g.members))
			if individual {
				ui.Text(c, label).FontSize(16).FontWeight(700).TextColor(ColorTextMain)
			} else {
				// Leave room for all icons and the three actions even with a 32-character name.
				titleWidth := max(120, width-236-25*float32(len(p.Tags)))
				title := ui.ButtonBase(c).Label("打开方案："+p.ID).Tooltip(label).
					MaxWidth(titleWidth).Padding(4, 0).Gap(4).AlignItems(ui.Center)
				title.Children(func() {
					ui.Text(c, p.Name).FontSize(16).FontWeight(700).TextColor(ColorTextMain).SingleLine().Shrink(1).ClipX()
					ui.Text(c, fmt.Sprintf("· %d", len(g.members))).FontSize(13).FontWeight(600).TextColor(countColor).SingleLine()
				})
				if title.Clicked() {
					a.openGroupMembers(p)
				}
				renderFeatureIcons(c, p.ID, p.Tags, min(gap, 7))
			}
			ui.Box(c).Grow(1)
			if isUserPreset(p.ID) {
				if cacheAction(c, "查看订阅", "查看标签订阅："+p.ID) {
					a.openSubscriptionsWithPolicyPreset(p.ID)
				}
				if cacheAction(c, "编辑", "编辑标签："+p.ID) {
					a.presetEditor = &presetEditor{draft: p}
				}
			}
			if !individual && cacheAction(c, "管理成员", "管理方案成员："+p.ID) {
				a.openGroupMembers(p)
			}
		})
		cols := max(1, int((width-20)/174))
		if g.compact() {
			cols = 1
		}
		if p.ID == subscription.PresetCustom {
			cols = max(1, int((width-20)/350))
		}
		visible := len(g.members)
		if !a.cacheGroups.expanded[p.ID] {
			visible = min(visible, 48)
		}
		ui.Column(c).FillWidth().Padding(8, 9).Gap(4).Children(func() {
			if visible == 0 {
				ui.Row(c).FillWidth().Height(54).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
					if cacheAction(c, "＋ 添加成员", "添加方案成员："+p.ID) {
						a.openGroupMembers(p)
					}
				})
			}
			for line := range slices.Chunk(g.members[:visible], cols) {
				ui.Row(c).FillWidth().Gap(6).Children(func() {
					for _, sub := range line {
						a.renderCacheMember(c, sub, p.ID == subscription.PresetCustom)
					}
					for i := len(line); i < cols; i++ {
						ui.Box(c).Grow(1).Basis(0)
					}
				})
			}
			if visible < len(g.members) && OutlinePillButton(c, fmt.Sprintf("展开其余 %d 个订阅", len(g.members)-visible), "展开方案："+p.ID).Clicked() {
				if a.cacheGroups.expanded == nil {
					a.cacheGroups.expanded = map[string]bool{}
				}
				a.cacheGroups.expanded[p.ID] = true
			}
		})
	})
}

func (a *App) renderCacheMember(c *ui.Context, sub subscription.Subscription, custom bool) {
	name, id := subDisplayName(sub), ruleBatchSubKey(sub)
	btn := ui.ButtonBase(c).Label("调整缓存订阅："+id).Tooltip(name).Grow(1).Basis(0).Padding(10, 8).Gap(10).AlignItems(ui.Center).Radius(8).ClipX()
	if btn.Hovered() {
		btn.Background(ColorHover)
	}
	btn.Children(func() {
		site, uid := subscriptionPrimarySiteAndUID(sub)
		a.renderOfflineAccountAvatar(c, site, name, uid, sub.Mid, 34, "", nil)
		ui.Text(c, name).Label("方案成员名称：" + id).FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine().Grow(1).Shrink(1).ClipX()
		if custom {
			renderFeatureIcons(c, id, effectiveSubTags(sub), 7)
		}
	})
	if btn.Clicked() {
		tab := "preset"
		if custom || len(effectiveSubTags(sub)) == 0 {
			tab = "features"
		}
		a.presetEditor = &presetEditor{sub: &sub, tab: tab, draft: subscription.TrackingPreset{ID: subscriptionPresetID(sub), Tags: effectiveSubTags(sub)}}
	}
}
