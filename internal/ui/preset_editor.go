package ui

import (
	"fmt"
	"slices"
	"strings"

	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

type presetEditor struct {
	draft    subscription.TrackingPreset
	removing bool
}

func isUserPreset(id string) bool { return strings.HasPrefix(id, "user-") }

func subscriptionPresetID(sub subscription.Subscription) string {
	if sub.Rules.PresetID != "" {
		return sub.Rules.PresetID
	}
	return subscription.MatchTrackingPreset(effectiveSubTags(sub))
}

func (a *App) presetByID(id string) (subscription.TrackingPreset, bool) {
	for _, p := range a.backend.TrackingPresets() {
		if p.ID == id {
			return p, true
		}
	}
	return subscription.TrackingPreset{}, false
}

func (a *App) presetName(id string) string {
	if id == subscription.PresetManual {
		return "未设置"
	}
	if p, ok := a.presetByID(id); ok {
		return p.Name
	}
	return "单独设置"
}

func (a *App) renderPresetManager(c *ui.Context, presets []subscription.TrackingPreset, counts map[string]int) {
	for _, p := range presets {
		if !isUserPreset(p.ID) {
			continue
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Padding(6, 0).Wrap().Children(func() {
			if OutlinePillButton(c, fmt.Sprintf("%s · %d", p.Name, counts[p.ID]), "查看标签订阅："+p.ID).Border(1, ColorAccent).Clicked() {
				a.openSubscriptionsWithPolicyPreset(p.ID)
			}
			ui.Text(c, p.Description).FontSize(12).TextColor(ColorTextMuted).Grow(1).MaxLines(2)
			if OutlinePillButton(c, "批量应用", "快速应用预设："+p.ID).Clicked() {
				a.openMultiTagBatchDialogWithPreset(p.ID)
			}
			if OutlinePillButton(c, "编辑", "编辑标签："+p.ID).Clicked() {
				a.presetEditor = &presetEditor{draft: p}
			}
			if DangerOutlinePillButton(c, "删除", "删除标签："+p.ID).Clicked() {
				a.presetEditor = &presetEditor{draft: p, removing: true}
			}
		})
	}
	ed := a.presetEditor
	if ed == nil {
		return
	}
	ui.Column(c).FillWidth().Padding(10).Gap(8).Background(ColorBgMain).Radius(10).Children(func() {
		if ed.removing {
			ui.Text(c, fmt.Sprintf("删除「%s」？关联的 %d 个订阅会保留当前规则。", ed.draft.Name, counts[ed.draft.ID])).FontSize(13).TextColor(ColorTextMain)
		} else {
			ui.TextInput(c, &ed.draft.Name).Label("订阅标签名称").Placeholder("标签名称（最多 32 字）").FillWidth()
			ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
				for _, tag := range subscription.AllCapabilityTags() {
					i := slices.Index(ed.draft.Tags, tag.ID)
					if ToggleChip(c, tag.Name, "标签能力："+tag.ID, i >= 0).Tooltip(tag.Description).Clicked() {
						if i >= 0 {
							ed.draft.Tags = slices.Delete(ed.draft.Tags, i, i+1)
						} else {
							ed.draft.Tags = append(ed.draft.Tags, tag.ID)
						}
					}
				}
			})
			if ed.draft.ID != "" {
				ui.Text(c, fmt.Sprintf("保存后同步更新 %d 个订阅", counts[ed.draft.ID])).TextColor(ColorTextMuted).FontSize(12)
			}
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			if OutlinePillButton(c, "取消", "取消编辑标签").Clicked() {
				a.presetEditor = nil
				return
			}
			confirm := "保存标签"
			if ed.removing {
				confirm = "确认删除标签"
			}
			if AccentPillButton(c, confirm, confirm).Clicked() {
				if err := a.backend.SavePreset(ed.draft, ed.removing); err != nil {
					a.showError(err)
					return
				}
				if ed.removing && a.fs().subPolicyPreset == ed.draft.ID {
					a.fs().subPolicyPreset = ""
				}
				a.presetEditor = nil
				a.syncSelectedSubAfterTagBatch()
			}
		})
	})
}
