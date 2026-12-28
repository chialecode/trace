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
	sub      *subscription.Subscription
	tab      string
	preview  []subscription.RuleChange
	err      string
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

func (a *App) renderPresetEditor(c *ui.Context, w, h float32) {
	ed := a.presetEditor
	open := true
	closeEditor := func() { a.presetEditor = nil }
	height := min(float32(626), h-48)
	if ed.removing {
		height = 0
	}
	renderDialog(c, &open, "关闭方案编辑", "编辑缓存方案", min(float32(570), w-40), height, closeEditor, func() {
		if ed.preview != nil {
			a.renderRulePreview(c, ed.preview, &ed.err, func() { ed.preview = nil }, closeEditor)
			return
		}
		title := "新建方案"
		if ed.sub != nil {
			title = subDisplayName(*ed.sub)
		} else if ed.removing {
			title = "删除方案"
		} else if ed.draft.ID != "" {
			title = "编辑方案"
		}
		ui.Text(c, title).Label("方案编辑标题").FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine().ClipX()
		if ed.sub != nil {
			ui.Row(c).FillWidth().Gap(12).AlignItems(ui.Center).Wrap().Children(func() {
				ui.Text(c, "当前方案 · "+a.presetName(subscriptionPresetID(*ed.sub))).FontSize(13).TextColor(ColorTextMuted).SingleLine().MaxWidth(240)
				renderFeatureIcons(c, "当前", effectiveSubTags(*ed.sub), 7)
			})
			renderSegmentedPills(c, ed.tab, []segmentedChoice{{Key: "preset", Text: "切换方案", Label: "切换方案"}, {Key: "features", Text: "调整功能", Label: "调整功能"}}, func(next string) { ed.tab = next; ed.err = "" })
		} else if !ed.removing {
			ui.TextInput(c, &ed.draft.Name).Label("订阅标签名称").Placeholder("方案名称（最多 32 字）").FillWidth()
		}
		if ed.removing {
			ui.Text(c, "删除「"+ed.draft.Name+"」后，成员会保留当前功能设置。").FontSize(14).TextColor(ColorTextMain).MaxLines(3)
		} else {
			ui.Scroll(c).FillWidth().Grow(1).ClipX().Children(func() {
				ui.Column(c).FillWidth().Gap(4).Children(func() {
					if ed.tab == "preset" {
						for _, p := range a.backend.TrackingPresets() {
							choice := ui.ButtonBase(c).Label("切换到方案："+p.ID).FillWidth().Padding(13, 12).Radius(9).AlignItems(ui.Center).Gap(10)
							if p.ID == ed.draft.ID {
								choice.Background(ColorAccentBg).Border(1, ColorAccent)
							} else {
								choice.Border(1, ColorBorder)
								if choice.Hovered() {
									choice.Background(ColorHover)
								}
							}
							choice.Children(func() {
								renderRuleBatchCheckIndicator(c, p.ID == ed.draft.ID, false)
								ui.Text(c, p.Name).FontSize(14).FontWeight(500).TextColor(ColorTextMain).SingleLine().Grow(1).ClipX()
								renderFeatureIcons(c, "选择/"+p.ID, p.Tags, 7)
							})
							if choice.Clicked() {
								ed.draft = p
								ed.err = ""
							}
						}
					} else {
						for _, tag := range subscription.AllCapabilityTags() {
							ed.renderFeature(c, tag)
						}
						if subscription.HasAutoCacheWithoutScheduledCheck(ed.draft.Tags) {
							renderAutoCacheDependencyWarning(c, "方案缺少定时检查提示", "", func() {
								if OutlinePillButton(c, "开启定时检查", "方案开启定时检查").Clicked() {
									ed.toggleFeature(subscription.TagScheduledCheck)
								}
							})
						}
					}
				})
			})
		}
		if ed.err != "" {
			renderErrorBanner(c, "", ed.err, nil)
		}
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			if ed.sub == nil && ed.draft.ID != "" && !ed.removing {
				if DangerOutlinePillButton(c, "删除方案", "删除标签："+ed.draft.ID).Clicked() {
					ed.removing = true
					ed.err = ""
				}
				count := 0
				for _, sub := range a.Subscriptions {
					if sub.Rules.PresetID == ed.draft.ID {
						count++
					}
				}
				ui.Text(c, fmt.Sprintf("同步更新 %d 个订阅", count)).FontSize(12).TextColor(ColorTextMuted)
			}
			ui.Box(c).Grow(1)
			if OutlinePillButton(c, "取消", "取消编辑标签").Clicked() {
				closeEditor()
				return
			}
			if ed.sub != nil {
				change := ruleChange(*ed.sub, ed.draft)
				if AccentPillButton(c, "预览修改", "预览订阅调整").Disabled(!choiceChanged(change)).Clicked() {
					ed.preview = []subscription.RuleChange{change}
					ed.err = ""
				}
				return
			}
			button, label := "保存方案", "保存标签"
			if ed.removing {
				button, label = "确认删除", "确认删除标签"
			}
			if AccentPillButton(c, button, label).Clicked() {
				if err := a.backend.SavePreset(ed.draft, ed.removing); err != nil {
					ed.err = userErrorText(err)
					return
				}
				if ed.removing && a.fs().subPolicyPreset == ed.draft.ID {
					a.fs().subPolicyPreset = ""
				}
				a.cacheGroups = cacheGroupState{}
				closeEditor()
				a.syncSelectedSubAfterTagBatch()
			}
		})
	})
}

func (ed *presetEditor) toggleFeature(id string) {
	tags := slices.Clone(ed.draft.Tags)
	if i := slices.Index(tags, id); i >= 0 {
		tags = slices.Delete(tags, i, i+1)
	} else {
		tags = append(tags, id)
	}
	ed.draft.Tags = subscription.NormalizeTags(tags)
	if ed.sub != nil {
		ed.draft.ID = subscription.MatchTrackingPreset(ed.draft.Tags)
		if slices.Equal(ed.draft.Tags, effectiveSubTags(*ed.sub)) {
			ed.draft.ID = subscriptionPresetID(*ed.sub)
		}
	}
	ed.err = ""
}

func (ed *presetEditor) renderFeature(c *ui.Context, tag subscription.CapabilityTag) {
	enabled := slices.Contains(ed.draft.Tags, tag.ID)
	row := ui.CheckboxBase(c, &enabled).Label("标签能力："+tag.ID).Tooltip(tag.Description).Height(48).FillWidth().AlignItems(ui.Center).Padding(0, 10).Gap(14).Radius(8)
	if row.Hovered() {
		row.Background(ColorHover)
	}
	row.Children(func() {
		capabilityIcon(c, tag.ID)
		ui.Text(c, tag.Name).FontSize(15).TextColor(ColorTextMain).Grow(1)
		renderRuleBatchCheckIndicator(c, enabled, false)
	})
	if row.Changed() {
		ed.toggleFeature(tag.ID)
	}
}
