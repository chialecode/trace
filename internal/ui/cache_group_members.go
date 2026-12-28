package ui

import (
	"fmt"
	"slices"
	"strings"

	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

func ruleChange(sub subscription.Subscription, p subscription.TrackingPreset) subscription.RuleChange {
	after := subscription.RuleChoice{Tags: subscription.NormalizeTags(p.Tags)}
	if isUserPreset(p.ID) {
		after.PresetID = p.ID
	}
	return subscription.RuleChange{
		SubID:  ruleBatchSubKey(sub),
		Before: sub.RuleChoice(),
		After:  after,
	}
}

func choiceChanged(change subscription.RuleChange) bool {
	return change.Before.PresetID != change.After.PresetID || !slices.Equal(change.Before.Tags, change.After.Tags)
}

func (a *App) openGroupMembers(p subscription.TrackingPreset) {
	subs, err := a.backend.ListSubscriptions()
	if err != nil {
		a.showError(err)
		return
	}
	a.Subscriptions = subs
	a.subsRev++
	saved := make(map[string]bool)
	selected := make(map[string]bool)
	for _, sub := range subs {
		if subscriptionPresetID(sub) == p.ID {
			key := ruleBatchSubKey(sub)
			saved[key] = true
			selected[key] = true
		}
	}
	a.RuleBatch = RuleBatchDialogState{
		Open: true, Group: &p, Filter: ruleBatchFilterAll,
		SavedTags: a.snapshotSavedTagsMap(), SavedEnabled: saved, Selected: selected,
	}
}

func (a *App) renderGroupActions(c *ui.Context) {
	d := &a.RuleBatch
	var add, remove int
	for key := range d.SavedTags {
		if d.SavedEnabled[key] && !d.Selected[key] {
			remove++
		}
		if !d.SavedEnabled[key] && d.Selected[key] {
			add++
		}
	}
	destination, ok := a.presetByID(d.MoveTo)
	if remove > 0 {
		ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
			ui.Text(c, fmt.Sprintf("移出的 %d 个订阅改用", remove)).FontSize(13).TextColor(ColorTextMain)
			label := "选择移入方案"
			if ok {
				label = destination.Name
			}
			OutlinePillButton(c, label+" ▾", "移出后的方案").MaxWidth(290).PopoverMenuButton(func(m *ui.Menu) {
				for _, p := range a.backend.TrackingPresets() {
					if p.ID != d.Group.ID && m.Item(p.Name).Checked(p.ID == d.MoveTo).Chosen() {
						d.MoveTo = p.ID
						d.Error = ""
					}
				}
			})
		})
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
		ui.Text(c, fmt.Sprintf("加入 %d · 移出 %d", add, remove)).FontSize(13).TextColor(ColorTextMuted).Grow(1)
		if OutlinePillButton(c, "取消", "取消选择规则订阅").Clicked() {
			a.closeRuleBatchDialog()
			return
		}
		if AccentPillButton(c, "预览修改", "预览成员调整").Disabled(add+remove == 0 || remove > 0 && !ok).Clicked() {
			var changes []subscription.RuleChange
			for _, sub := range a.Subscriptions {
				key := ruleBatchSubKey(sub)
				if d.Selected[key] == d.SavedEnabled[key] {
					continue
				}
				to := destination
				if d.Selected[key] {
					to = *d.Group
				}
				change := ruleChange(sub, to)
				saved, exists := d.SavedTags[key]
				if !exists || !saved.Equal(change.Before) {
					d.Error = "订阅有变动，请关闭后重新选择"
					return
				}
				changes = append(changes, change)
			}
			if len(changes) != add+remove {
				d.Error = "订阅有变动，请关闭后重新选择"
				return
			}
			d.Preview = changes
			d.Error = ""
		}
	})
}

func (a *App) renderRulePreview(c *ui.Context, changes []subscription.RuleChange, errText *string, back, closeDialog func()) {
	ui.Text(c, fmt.Sprintf("确认修改 %d 个订阅", len(changes))).FontSize(18).FontWeight(600).TextColor(ColorTextMain)
	names := make(map[string]string, len(a.Subscriptions))
	for _, s := range a.Subscriptions {
		names[ruleBatchSubKey(s)] = subDisplayName(s)
	}
	plans := map[string]string{subscription.PresetManual: "未设置", subscription.PresetCustom: "单独设置"}
	for _, p := range a.backend.TrackingPresets() {
		plans[p.ID] = p.Name
	}
	title := func(choice subscription.RuleChoice) string {
		id := choice.PresetID
		if id == "" {
			id = subscription.MatchTrackingPreset(choice.Tags)
		}
		return firstNonEmptyStrUI(plans[id], "方案已变更")
	}
	ui.Scroll(c).Grow(1).FillWidth().ClipX().Children(func() {
		for _, ch := range changes {
			ui.Column(c).FillWidth().Gap(6).Padding(12, 4).BorderColor(ColorBorder).BorderWidth(0, 0, 1, 0).Children(func() {
				ui.Text(c, firstNonEmptyStrUI(names[ch.SubID], "订阅已移除")).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				ui.Text(c, title(ch.Before)+" → "+title(ch.After)).FontSize(13).TextColor(ColorTextMuted).MaxLines(3)
				var added, removed []string
				for _, tag := range subscription.AllCapabilityTags() {
					had, want := slices.Contains(ch.Before.Tags, tag.ID), slices.Contains(ch.After.Tags, tag.ID)
					if !had && want {
						added = append(added, tag.Name)
					}
					if had && !want {
						removed = append(removed, tag.Name)
					}
				}
				if len(added) > 0 {
					ui.Text(c, "开启 "+strings.Join(added, "、")).FontSize(13).TextColor(ColorAccent).MaxLines(4)
				}
				if len(removed) > 0 {
					ui.Text(c, "关闭 "+strings.Join(removed, "、")).FontSize(13).TextColor(ColorError).MaxLines(4)
				}
				if subscription.HasAutoCacheWithoutScheduledCheck(ch.After.Tags) {
					ui.Text(c, autoCacheWithoutScheduledCheckHint).FontSize(12).TextColor(ColorLive).MaxLines(3)
				}
			})
		}
	})
	if *errText != "" {
		renderErrorBanner(c, "", *errText, nil)
	}
	ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
		if OutlinePillButton(c, "返回修改", "返回调整").Clicked() {
			back()
			*errText = ""
			return
		}
		if AccentPillButton(c, "确认修改", "确认调整订阅").Clicked() {
			undo, err := a.backend.ApplyRuleChanges(changes)
			if err != nil {
				*errText = userErrorText(err)
				return
			}
			a.cacheGroups.undo = undo
			closeDialog()
			a.syncSelectedSubAfterTagBatch()
			a.notifyInfo(fmt.Sprintf("已更新 %d 个订阅", len(changes)))
		}
	})
}
