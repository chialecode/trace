package ui

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/egoist/mygo/ui"
)

// SitePolicyDraftState holds the draft inputs for Settings → 网络 › 站点请求额度与策略.
type SitePolicyDraftState struct {
	Site                  string
	AdvancedOpen          bool
	Error                 string
	LoadedSite            string
	SyncedPolicy          settings.SiteRequestPolicy
	BackoffStrategy       string
	HourlyQuota           string
	RoundAccountCap       string
	AccountIntervalMs     string
	APIMinIntervalMs      string
	APIJitterMaxMs        string
	QueueItemMinSec       string
	QueueItemMaxSec       string
	QueueZeroAPIMinSec    string
	QueueZeroAPIMaxSec    string
	QueueLongRestMinItems string
	QueueLongRestMaxItems string
	QueueLongRestMinMin   string
	QueueLongRestMaxMin   string
	BackoffCoolMinSec     string
	BackoffCoolMaxSec     string
	composing             map[string]bool
}

var (
	sitePolicyPresetChoices = []settingChoice{
		{settings.SitePolicyPresetConservative, "保守（护号优先）"},
		{settings.SitePolicyPresetBalanced, "平衡（默认）"},
		{settings.SitePolicyPresetFast, "积极（更快同步）"},
		{settings.SitePolicyPresetCustom, "自定义"},
	}
	siteBackoffStrategyChoices = []settingChoice{
		{settings.BackoffStrategyExponential, "翻倍退避（上限 24 小时）"},
		{settings.BackoffStrategyGentle, "温和阶梯（15 分起，上限 6 小时）"},
		{settings.BackoffStrategyShort, "紧凑阶梯（15 分起，上限 1 小时）"},
	}
)

func sitePolicyPresetDisplayName(preset string) string {
	for _, opt := range sitePolicyPresetChoices {
		if opt.value == preset {
			return opt.name
		}
	}
	return "平衡（默认）"
}

func (a *App) activeSitePolicySite() site.ID {
	sid, ok := site.ParseID(a.SitePolicy.Site)
	if !ok {
		sid = site.Bilibili
		a.SitePolicy.Site = string(sid)
	}
	return sid
}

func (a *App) loadSitePolicyDraft(sid site.ID, p settings.SiteRequestPolicy) {
	a.SitePolicy.LoadedSite = string(sid)
	a.SitePolicy.SyncedPolicy = p
	a.SitePolicy.BackoffStrategy = p.BackoffStrategy
	a.SitePolicy.HourlyQuota = strconv.Itoa(p.HourlyQuota)
	a.SitePolicy.RoundAccountCap = strconv.Itoa(p.RoundAccountCap)
	a.SitePolicy.AccountIntervalMs = strconv.Itoa(p.AccountIntervalMs)
	a.SitePolicy.APIMinIntervalMs = strconv.Itoa(p.APIMinIntervalMs)
	a.SitePolicy.APIJitterMaxMs = strconv.Itoa(p.APIJitterMaxMs)
	a.SitePolicy.QueueItemMinSec = strconv.Itoa(p.QueueItemMinSec)
	a.SitePolicy.QueueItemMaxSec = strconv.Itoa(p.QueueItemMaxSec)
	a.SitePolicy.QueueZeroAPIMinSec = strconv.Itoa(p.QueueZeroAPIMinSec)
	a.SitePolicy.QueueZeroAPIMaxSec = strconv.Itoa(p.QueueZeroAPIMaxSec)
	a.SitePolicy.QueueLongRestMinItems = strconv.Itoa(p.QueueLongRestMinItems)
	a.SitePolicy.QueueLongRestMaxItems = strconv.Itoa(p.QueueLongRestMaxItems)
	a.SitePolicy.QueueLongRestMinMin = strconv.Itoa(p.QueueLongRestMinMin)
	a.SitePolicy.QueueLongRestMaxMin = strconv.Itoa(p.QueueLongRestMaxMin)
	a.SitePolicy.BackoffCoolMinSec = strconv.Itoa(p.BackoffCoolMinSec)
	a.SitePolicy.BackoffCoolMaxSec = strconv.Itoa(p.BackoffCoolMaxSec)
	a.SitePolicy.Error = ""
}

func (a *App) ensureSitePolicyDraft(sid site.ID, saved settings.SiteRequestPolicy) {
	if a.SitePolicy.LoadedSite != string(sid) || a.SitePolicy.SyncedPolicy != saved {
		a.loadSitePolicyDraft(sid, saved)
	}
}

func (a *App) sitePolicyInputsDirty(saved settings.SiteRequestPolicy) bool {
	return strings.TrimSpace(a.SitePolicy.HourlyQuota) != strconv.Itoa(saved.HourlyQuota) ||
		strings.TrimSpace(a.SitePolicy.RoundAccountCap) != strconv.Itoa(saved.RoundAccountCap) ||
		strings.TrimSpace(a.SitePolicy.AccountIntervalMs) != strconv.Itoa(saved.AccountIntervalMs) ||
		strings.TrimSpace(a.SitePolicy.APIMinIntervalMs) != strconv.Itoa(saved.APIMinIntervalMs) ||
		strings.TrimSpace(a.SitePolicy.APIJitterMaxMs) != strconv.Itoa(saved.APIJitterMaxMs) ||
		strings.TrimSpace(a.SitePolicy.QueueItemMinSec) != strconv.Itoa(saved.QueueItemMinSec) ||
		strings.TrimSpace(a.SitePolicy.QueueItemMaxSec) != strconv.Itoa(saved.QueueItemMaxSec) ||
		strings.TrimSpace(a.SitePolicy.QueueZeroAPIMinSec) != strconv.Itoa(saved.QueueZeroAPIMinSec) ||
		strings.TrimSpace(a.SitePolicy.QueueZeroAPIMaxSec) != strconv.Itoa(saved.QueueZeroAPIMaxSec) ||
		strings.TrimSpace(a.SitePolicy.QueueLongRestMinItems) != strconv.Itoa(saved.QueueLongRestMinItems) ||
		strings.TrimSpace(a.SitePolicy.QueueLongRestMaxItems) != strconv.Itoa(saved.QueueLongRestMaxItems) ||
		strings.TrimSpace(a.SitePolicy.QueueLongRestMinMin) != strconv.Itoa(saved.QueueLongRestMinMin) ||
		strings.TrimSpace(a.SitePolicy.QueueLongRestMaxMin) != strconv.Itoa(saved.QueueLongRestMaxMin) ||
		strings.TrimSpace(a.SitePolicy.BackoffCoolMinSec) != strconv.Itoa(saved.BackoffCoolMinSec) ||
		strings.TrimSpace(a.SitePolicy.BackoffCoolMaxSec) != strconv.Itoa(saved.BackoffCoolMaxSec)
}

func (a *App) sitePolicyDraftDirty(saved settings.SiteRequestPolicy) bool {
	return a.sitePolicyInputsDirty(saved) ||
		strings.TrimSpace(a.SitePolicy.BackoffStrategy) != saved.BackoffStrategy
}

func parseSitePolicyInt(name, raw string, minVal, maxVal int) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, fmt.Errorf("请填写「%s」（%d–%d）", name, minVal, maxVal)
	}
	v, err := strconv.Atoi(trimmed)
	if err != nil {
		return 0, fmt.Errorf("「%s」须填写整数", name)
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("「%s」须在 %d 到 %d 之间", name, minVal, maxVal)
	}
	return v, nil
}

func (a *App) parseSitePolicyDraft(sid site.ID) (settings.SiteRequestPolicy, error) {
	hourlyQuota, err := parseSitePolicyInt("每小时自动请求额度", a.SitePolicy.HourlyQuota, settings.MinSiteHourlyQuota, settings.MaxSiteHourlyQuota)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	roundCap, err := parseSitePolicyInt("单轮定时检查上限", a.SitePolicy.RoundAccountCap, settings.MinSiteRoundAccountCap, settings.MaxSiteRoundAccountCap)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	accountIntervalMs, err := parseSitePolicyInt("定时检查账号间隔", a.SitePolicy.AccountIntervalMs, settings.MinSiteAccountIntervalMs, settings.MaxSiteAccountIntervalMs)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	apiMinMs, err := parseSitePolicyInt("API 最小请求间隔", a.SitePolicy.APIMinIntervalMs, settings.MinSiteAPIMinIntervalMs, settings.MaxSiteAPIMinIntervalMs)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	apiJitterMs, err := parseSitePolicyInt("API 随机抖动上限", a.SitePolicy.APIJitterMaxMs, 0, settings.MaxSiteAPIJitterMaxMs)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	qItemMin, err := parseSitePolicyInt("条目最小间隔", a.SitePolicy.QueueItemMinSec, settings.MinSiteQueueItemSec, settings.MaxSiteQueueItemMinSec)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	qItemMax, err := parseSitePolicyInt("条目最大间隔", a.SitePolicy.QueueItemMaxSec, settings.MinSiteQueueItemSec, settings.MaxSiteQueueItemMaxSec)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	if qItemMax < qItemMin {
		return settings.SiteRequestPolicy{}, fmt.Errorf("「条目最大间隔」不能小于最小间隔")
	}
	qZeroMin, err := parseSitePolicyInt("0-API 最小间隔", a.SitePolicy.QueueZeroAPIMinSec, 0, settings.MaxSiteQueueZeroAPIMinSec)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	qZeroMax, err := parseSitePolicyInt("0-API 最大间隔", a.SitePolicy.QueueZeroAPIMaxSec, 0, settings.MaxSiteQueueZeroAPIMaxSec)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	if qZeroMin != 0 || qZeroMax != 0 {
		if qZeroMin < settings.MinSiteQueueItemSec {
			return settings.SiteRequestPolicy{}, fmt.Errorf("「0-API 最小间隔」须为 0 或在 %d 到 %d 之间", settings.MinSiteQueueItemSec, settings.MaxSiteQueueZeroAPIMinSec)
		}
		if qZeroMax < qZeroMin {
			return settings.SiteRequestPolicy{}, fmt.Errorf("「0-API 最大间隔」不能小于最小间隔")
		}
	}
	qRestMinItems, err := parseSitePolicyInt("长歇最小条数", a.SitePolicy.QueueLongRestMinItems, settings.MinSiteQueueLongRestItems, settings.MaxSiteQueueLongRestMinItems)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	qRestMaxItems, err := parseSitePolicyInt("长歇最大条数", a.SitePolicy.QueueLongRestMaxItems, settings.MinSiteQueueLongRestItems, settings.MaxSiteQueueLongRestMaxItems)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	if qRestMaxItems < qRestMinItems {
		return settings.SiteRequestPolicy{}, fmt.Errorf("「长歇最大条数」不能小于最小条数")
	}
	qRestMinMin, err := parseSitePolicyInt("长歇最小时长", a.SitePolicy.QueueLongRestMinMin, settings.MinSiteQueueLongRestMin, settings.MaxSiteQueueLongRestMinMin)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	qRestMaxMin, err := parseSitePolicyInt("长歇最大时长", a.SitePolicy.QueueLongRestMaxMin, settings.MinSiteQueueLongRestMin, settings.MaxSiteQueueLongRestMaxMin)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	if qRestMaxMin < qRestMinMin {
		return settings.SiteRequestPolicy{}, fmt.Errorf("「长歇最大时长」不能小于最小时长")
	}
	coolMin, err := parseSitePolicyInt("退避后最小冷却", a.SitePolicy.BackoffCoolMinSec, settings.MinSiteBackoffCoolSec, settings.MaxSiteBackoffCoolMinSec)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	coolMax, err := parseSitePolicyInt("退避后最大冷却", a.SitePolicy.BackoffCoolMaxSec, settings.MinSiteBackoffCoolSec, settings.MaxSiteBackoffCoolMaxSec)
	if err != nil {
		return settings.SiteRequestPolicy{}, err
	}
	if coolMax < coolMin {
		return settings.SiteRequestPolicy{}, fmt.Errorf("「退避后最大冷却」不能小于最小冷却")
	}

	rawPolicy := settings.SiteRequestPolicy{
		Preset:                settings.SitePolicyPresetCustom,
		HourlyQuota:           hourlyQuota,
		RoundAccountCap:       roundCap,
		AccountIntervalMs:     accountIntervalMs,
		APIMinIntervalMs:      apiMinMs,
		APIJitterMaxMs:        apiJitterMs,
		BackoffStrategy:       strings.TrimSpace(a.SitePolicy.BackoffStrategy),
		QueueItemMinSec:       qItemMin,
		QueueItemMaxSec:       qItemMax,
		QueueZeroAPIMinSec:    qZeroMin,
		QueueZeroAPIMaxSec:    qZeroMax,
		QueueLongRestMinItems: qRestMinItems,
		QueueLongRestMaxItems: qRestMaxItems,
		QueueLongRestMinMin:   qRestMinMin,
		QueueLongRestMaxMin:   qRestMaxMin,
		BackoffCoolMinSec:     coolMin,
		BackoffCoolMaxSec:     coolMax,
	}
	return settings.NormalizeSiteRequestPolicy(sid, rawPolicy)
}

func (a *App) applySitePolicy(sid site.ID, policy settings.SiteRequestPolicy, toast string) bool {
	next := a.DraftSettings
	next.SitePolicies = settings.CloneSitePolicies(a.DraftSettings.SitePolicies)
	if next.SitePolicies == nil {
		next.SitePolicies = settings.DefaultSitePolicies()
	}
	next.SitePolicies[string(sid)] = policy
	updated, err := a.backend.UpdateSettings(next)
	if err != nil {
		a.SitePolicy.Error = userErrorText(err)
		return false
	}
	a.DraftSettings = updated
	a.checkPlanAt = time.Time{}
	a.loadSitePolicyDraft(sid, updated.SitePolicy(sid))
	if toast != "" {
		a.notifyInfo(toast)
	}
	return true
}

func (a *App) saveSitePolicyDraft(sid site.ID) {
	parsed, err := a.parseSitePolicyDraft(sid)
	if err != nil {
		a.SitePolicy.Error = err.Error()
		return
	}
	a.applySitePolicy(sid, parsed, fmt.Sprintf("已保存 %s 请求额度与策略", sid.DisplayName()))
}

func (a *App) resetSitePolicy(sid site.ID) {
	def := settings.DefaultSiteRequestPolicy(sid)
	a.applySitePolicy(sid, def, fmt.Sprintf("已恢复 %s 默认请求策略", sid.DisplayName()))
}

func (a *App) resetAllSitePolicies() {
	next := a.DraftSettings
	next.SitePolicies = settings.DefaultSitePolicies()
	updated, err := a.backend.UpdateSettings(next)
	if err != nil {
		a.SitePolicy.Error = userErrorText(err)
		return
	}
	a.DraftSettings = updated
	a.checkPlanAt = time.Time{}
	sid := a.activeSitePolicySite()
	a.loadSitePolicyDraft(sid, updated.SitePolicy(sid))
	a.notifyInfo("已恢复全部站点默认请求策略")
}

func formatQueuePacingSummary(p settings.SiteRequestPolicy) string {
	parts := []string{
		fmt.Sprintf("条目间隔 %d–%d 秒", p.QueueItemMinSec, p.QueueItemMaxSec),
	}
	if p.QueueZeroAPIMinSec > 0 && p.QueueZeroAPIMaxSec > 0 {
		parts = append(parts, fmt.Sprintf("0-API 复用 %d–%d 秒", p.QueueZeroAPIMinSec, p.QueueZeroAPIMaxSec))
	}
	parts = append(parts,
		fmt.Sprintf("每 %d–%d 条长歇 %d–%d 分钟", p.QueueLongRestMinItems, p.QueueLongRestMaxItems, p.QueueLongRestMinMin, p.QueueLongRestMaxMin),
		fmt.Sprintf("退避后冷却 %d–%d 秒", p.BackoffCoolMinSec, p.BackoffCoolMaxSec),
	)
	return strings.Join(parts, " · ")
}

func (a *App) sitePolicyInputSubmitted(key string, in ui.Element) bool {
	if a.SitePolicy.composing == nil {
		a.SitePolicy.composing = make(map[string]bool)
	}
	wasComposing := a.SitePolicy.composing[key]
	curComposing := in.Composing()
	a.SitePolicy.composing[key] = curComposing
	return in.Submitted() && !curComposing && !wasComposing
}

func (a *App) renderSitePolicyIntRow(c *ui.Context, key, title, note, inputLabel, unit string, value *string) bool {
	submitted := false
	ui.Row(c).
		FillWidth().
		Padding(7, 0).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Gap(12).
		ClipX().
		Children(func() {
			ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
				ui.Text(c, title).FontSize(14).FontWeight(500).TextColor(ColorTextMain).SingleLine()
				if note != "" {
					ui.Text(c, note).FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
				}
			})
			ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(6).Children(func() {
				in := ui.TextInput(c, value).Label(inputLabel).Width(96)
				if a.sitePolicyInputSubmitted(key, in) {
					submitted = true
				}
				ui.Text(c, unit).FontSize(12).TextColor(ColorTextMuted).SingleLine().Width(52)
			})
		})
	return submitted
}

func (a *App) renderSitePolicyRangeRow(c *ui.Context, keyPrefix, title, note, minLabel, maxLabel, unit string, minVal, maxVal *string) bool {
	submitted := false
	ui.Row(c).
		FillWidth().
		Padding(7, 0).
		BorderWidth(0, 0, 1, 0).
		BorderColor(ColorBorder).
		AlignItems(ui.Center).
		Justify(ui.SpaceBetween).
		Gap(12).
		ClipX().
		Children(func() {
			ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
				ui.Text(c, title).FontSize(13).FontWeight(500).TextColor(ColorTextMain).SingleLine()
				if note != "" {
					ui.Text(c, note).FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
				}
			})
			ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(5).Children(func() {
				inMin := ui.TextInput(c, minVal).Label(minLabel).Width(68)
				if a.sitePolicyInputSubmitted(keyPrefix+"_min", inMin) {
					submitted = true
				}
				ui.Text(c, "–").FontSize(12).TextColor(ColorTextMuted).SingleLine()
				inMax := ui.TextInput(c, maxVal).Label(maxLabel).Width(68)
				if a.sitePolicyInputSubmitted(keyPrefix+"_max", inMax) {
					submitted = true
				}
				ui.Text(c, unit).FontSize(12).TextColor(ColorTextMuted).SingleLine().Width(34)
			})
		})
	return submitted
}

func (a *App) renderSitePolicySettings(c *ui.Context) {
	schedStatuses := a.backend.SchedulerStatuses()
	var (
		sid         site.ID
		siteKey     string
		savedPolicy settings.SiteRequestPolicy
		allDefault  bool
		dirty       bool
		isDefault   bool
		st          = schedStatuses[""]
		quotaLimit  int
		quotaUsed   int
	)
	syncView := func(refreshStatuses bool) {
		if refreshStatuses {
			schedStatuses = a.backend.SchedulerStatuses()
		}
		sid = a.activeSitePolicySite()
		siteKey = string(sid)
		savedPolicy = a.DraftSettings.SitePolicy(sid)
		a.ensureSitePolicyDraft(sid, savedPolicy)
		allDefault = a.DraftSettings.AllSitePoliciesDefault()
		dirty = a.sitePolicyDraftDirty(savedPolicy)
		isDefault = savedPolicy.Preset == settings.SitePolicyPresetBalanced
		st = schedStatuses[siteKey]
		quotaLimit = st.HourlyQuotaLimit
		if quotaLimit <= 0 {
			quotaLimit = savedPolicy.HourlyQuota
		}
		quotaUsed = st.HourlyQuotaUsed
	}
	syncView(false)

	ui.Column(c).
		Label("站点请求额度与策略区").
		FillWidth().
		Padding(12, 0, 0, 0).
		BorderWidth(1, 0, 0, 0).
		BorderColor(ColorBorder).
		Gap(6).
		ClipX().
		Children(func() {
			// Section header
			ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
				ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
					ui.Text(c, "站点请求额度与策略").FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, "为各站点分别设置自动请求额度、定时检查与 API 节奏、风控退避策略及后台缓存队列节奏，改动立即生效。").
						FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
				})
				if OutlinePillButton(c, "恢复全部默认", "恢复全部站点默认策略").Shrink(0).Disabled(allDefault).Clicked() && !allDefault {
					a.resetAllSitePolicies()
					syncView(true)
				}
			})

			// 4-site selector pills
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
				for _, optSite := range site.All() {
					key := string(optSite)
					active := optSite == sid
					customized := a.DraftSettings.SitePolicy(optSite).Preset != settings.SitePolicyPresetBalanced
					btn := ui.ButtonBase(c).
						Label("请求策略站点："+key).
						Padding(5, 12).
						Radius(999).
						Gap(5).
						AlignItems(ui.Center).
						Center().
						Shrink(0)
					if active {
						btn.Background(ColorAccentBg).Border(1, ColorAccent)
					} else {
						btn.Background(ColorBgSecondary).Border(1, ColorBorder)
						if btn.Hovered() {
							btn.Background(ColorHover)
						}
					}
					btn.Children(func() {
						if customized {
							ui.Box(c).Size(6, 6).Radius(3).Background(ColorAccent).Shrink(0)
						}
						t := ui.Text(c, optSite.DisplayName()).FontSize(12).SingleLine()
						if active {
							t.FontWeight(600).TextColor(ColorAccent)
						} else {
							t.FontWeight(500).TextColor(ColorTextMuted)
						}
					})
					if btn.Clicked() && !active {
						a.SitePolicy.Site = key
						nextSaved := a.DraftSettings.SitePolicy(optSite)
						a.loadSitePolicyDraft(optSite, nextSaved)
						syncView(false)
					}
				}
			})

			// Live quota usage and current preset summary
			ui.Column(c).
				Label("站点当前额度状态："+siteKey).
				FillWidth().
				Padding(8, 0).
				BorderWidth(0, 0, 1, 0).
				BorderColor(ColorBorder).
				Gap(3).
				ClipX().
				Children(func() {
					ui.Text(c, fmt.Sprintf("%s 当前自动请求额度：已用 %d / %d 次（滚动 1 小时） · 当前策略：%s",
						sid.DisplayName(), quotaUsed, quotaLimit, sitePolicyPresetDisplayName(savedPolicy.Preset))).
						FontSize(12).FontWeight(500).TextColor(ColorTextMain).MaxLines(2)
					if st.BackingOff && strings.TrimSpace(st.BackoffSummary) != "" {
						ui.Text(c, strings.TrimSpace(st.BackoffSummary)).FontSize(12).TextColor(ColorDotYellow).MaxLines(2)
					}
				})

			// Preset selector (immediately fills and saves conservative / balanced / fast)
			shownPreset := savedPolicy.Preset
			if shownPreset == "" {
				shownPreset = settings.SitePolicyPresetBalanced
			}
			if dirty {
				if parsed, err := a.parseSitePolicyDraft(sid); err == nil {
					shownPreset = settings.DetectSitePolicyPreset(sid, parsed)
				} else {
					shownPreset = settings.SitePolicyPresetCustom
				}
			}
			if settingChoiceRow(c, "策略预设", "切换保守、平衡或积极预设会立即填充并保存该站参数；修改下方任一数值自动切为自定义。", "请求策略预设选择："+siteKey, &shownPreset, sitePolicyPresetChoices) {
				if shownPreset != settings.SitePolicyPresetCustom {
					nextPolicy := settings.SiteRequestPolicyForPreset(sid, shownPreset)
					if a.applySitePolicy(sid, nextPolicy, fmt.Sprintf("已将 %s 切换为%s策略", sid.DisplayName(), sitePolicyPresetDisplayName(shownPreset))) {
						syncView(true)
					}
				}
			}

			// Backoff strategy selector (saves immediately when numeric inputs aren't dirty)
			shownBackoff := a.SitePolicy.BackoffStrategy
			if shownBackoff == "" {
				shownBackoff = savedPolicy.BackoffStrategy
			}
			if settingChoiceRow(c, "风控退避策略", "遇到风控或限流后的自动恢复节奏；不会自动重试失败请求，也不会绕过验证。", "退避策略选择："+siteKey, &shownBackoff, siteBackoffStrategyChoices) {
				a.SitePolicy.BackoffStrategy = shownBackoff
				a.SitePolicy.Error = ""
				if !a.sitePolicyInputsDirty(savedPolicy) {
					nextPolicy := savedPolicy
					nextPolicy.BackoffStrategy = shownBackoff
					if norm, err := settings.NormalizeSiteRequestPolicy(sid, nextPolicy); err == nil {
						if a.applySitePolicy(sid, norm, fmt.Sprintf("已更新 %s 风控退避策略", sid.DisplayName())) {
							syncView(true)
						}
					}
				} else {
					dirty = a.sitePolicyDraftDirty(savedPolicy)
				}
			}

			// Core numeric controls
			submitted := false
			if a.renderSitePolicyIntRow(c, "hourly_quota", "每小时自动请求额度",
				fmt.Sprintf("定时检查与后台缓存队列共享，手动操作不扣减（%d–%d）", settings.MinSiteHourlyQuota, settings.MaxSiteHourlyQuota),
				"站点每小时额度输入："+siteKey, "次/小时", &a.SitePolicy.HourlyQuota) {
				submitted = true
			}
			if a.renderSitePolicyIntRow(c, "round_cap", "单轮定时检查上限",
				fmt.Sprintf("每轮定时检查该站最多处理的账号数（%d–%d）", settings.MinSiteRoundAccountCap, settings.MaxSiteRoundAccountCap),
				"站点单轮上限输入："+siteKey, "个/轮", &a.SitePolicy.RoundAccountCap) {
				submitted = true
			}
			if a.renderSitePolicyIntRow(c, "account_interval", "定时检查账号间隔",
				fmt.Sprintf("定时检查依次请求不同账号之间的等待时间（%d–%d）", settings.MinSiteAccountIntervalMs, settings.MaxSiteAccountIntervalMs),
				"站点账号间隔输入："+siteKey, "毫秒", &a.SitePolicy.AccountIntervalMs) {
				submitted = true
			}
			if a.renderSitePolicyIntRow(c, "api_min_interval", "API 最小请求间隔",
				fmt.Sprintf("同站点任意两次 API 请求的最小串行间隔（%d–%d）", settings.MinSiteAPIMinIntervalMs, settings.MaxSiteAPIMinIntervalMs),
				"站点API间隔输入："+siteKey, "毫秒", &a.SitePolicy.APIMinIntervalMs) {
				submitted = true
			}
			if a.renderSitePolicyIntRow(c, "api_jitter", "API 随机抖动上限",
				fmt.Sprintf("在最小间隔上附加的随机等待上限，0 表示不附加抖动（0–%d）", settings.MaxSiteAPIJitterMaxMs),
				"站点API抖动输入："+siteKey, "毫秒", &a.SitePolicy.APIJitterMaxMs) {
				submitted = true
			}

			// Expandable background cache queue pacing (advanced)
			toggleBtn := ui.ButtonBase(c).
				Label("展开队列节奏高级设置："+siteKey).
				FillWidth().
				Padding(10, 0).
				BorderWidth(0, 0, 1, 0).
				BorderColor(ColorBorder).
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Gap(12)
			if toggleBtn.Hovered() {
				toggleBtn.Background(ColorHover)
			}
			toggleBtn.Children(func() {
				ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
					ui.Text(c, "后台缓存队列节奏（高级）").FontSize(14).FontWeight(500).TextColor(ColorTextMain).SingleLine()
					ui.Text(c, formatQueuePacingSummary(savedPolicy)).FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
				})
				ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(4).Children(func() {
					chev := "chevron-down"
					labelTxt := "展开"
					if a.SitePolicy.AdvancedOpen {
						chev = "chevron-up"
						labelTxt = "收起"
					}
					ui.Text(c, labelTxt).FontSize(12).FontWeight(500).TextColor(ColorTextMuted).SingleLine()
					DrawIcon(c, chev, 14, ColorTextMuted, 1.6)
				})
			})
			if toggleBtn.Clicked() {
				a.SitePolicy.AdvancedOpen = !a.SitePolicy.AdvancedOpen
			}

			if a.SitePolicy.AdvancedOpen {
				if a.renderSitePolicyRangeRow(c, "queue_item", "条目间隔",
					fmt.Sprintf("缓存每条内容后的随机等待区间（%d–%d / %d 秒）", settings.MinSiteQueueItemSec, settings.MaxSiteQueueItemMinSec, settings.MaxSiteQueueItemMaxSec),
					"站点队列最小间隔输入："+siteKey, "站点队列最大间隔输入："+siteKey, "秒",
					&a.SitePolicy.QueueItemMinSec, &a.SitePolicy.QueueItemMaxSec) {
					submitted = true
				}
				if a.renderSitePolicyRangeRow(c, "queue_zero_api", "0-API 复用间隔",
					fmt.Sprintf("命中已有元数据免调 API 时的等待区间，均填 0 表示同条目间隔（0 或 %d–%d / %d 秒）", settings.MinSiteQueueItemSec, settings.MaxSiteQueueZeroAPIMinSec, settings.MaxSiteQueueZeroAPIMaxSec),
					"站点队列0API最小间隔输入："+siteKey, "站点队列0API最大间隔输入："+siteKey, "秒",
					&a.SitePolicy.QueueZeroAPIMinSec, &a.SitePolicy.QueueZeroAPIMaxSec) {
					submitted = true
				}
				if a.renderSitePolicyRangeRow(c, "queue_rest_items", "长歇触发条数",
					fmt.Sprintf("连续缓存多少条后进入一次较长休息（%d–%d / %d 条）", settings.MinSiteQueueLongRestItems, settings.MaxSiteQueueLongRestMinItems, settings.MaxSiteQueueLongRestMaxItems),
					"站点队列长歇最小条数输入："+siteKey, "站点队列长歇最大条数输入："+siteKey, "条",
					&a.SitePolicy.QueueLongRestMinItems, &a.SitePolicy.QueueLongRestMaxItems) {
					submitted = true
				}
				if a.renderSitePolicyRangeRow(c, "queue_rest_min", "长歇时长",
					fmt.Sprintf("触发长歇时的随机休息时长（%d–%d / %d 分钟）", settings.MinSiteQueueLongRestMin, settings.MaxSiteQueueLongRestMinMin, settings.MaxSiteQueueLongRestMaxMin),
					"站点队列长歇最小时长输入："+siteKey, "站点队列长歇最大时长输入："+siteKey, "分钟",
					&a.SitePolicy.QueueLongRestMinMin, &a.SitePolicy.QueueLongRestMaxMin) {
					submitted = true
				}
				if a.renderSitePolicyRangeRow(c, "backoff_cool", "退避后冷却",
					fmt.Sprintf("风控退避结束后队列恢复前的额外冷却时间（%d–%d / %d 秒）", settings.MinSiteBackoffCoolSec, settings.MaxSiteBackoffCoolMinSec, settings.MaxSiteBackoffCoolMaxSec),
					"站点队列退避冷却最小输入："+siteKey, "站点队列退避冷却最大输入："+siteKey, "秒",
					&a.SitePolicy.BackoffCoolMinSec, &a.SitePolicy.BackoffCoolMaxSec) {
					submitted = true
				}
			}

			// Safety guardrails note
			ui.Text(c, "安全护栏始终生效：单站点 API 串行并发 = 1、风控/限流零自动重试、X 响应剩余额度 ≤ 1 时主动触发退避。").
				FontSize(12).TextColor(ColorTextMuted).MaxLines(2)

			// Footer actions & validation feedback
			ui.Row(c).FillWidth().Padding(4, 0, 8, 0).AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
				ui.Box(c).Grow(1).Shrink(1).ClipX().Children(func() {
					if a.SitePolicy.Error != "" {
						ui.Text(c, a.SitePolicy.Error).Label("站点策略错误").FontSize(12).TextColor(ColorError).MaxLines(2)
					} else if dirty {
						ui.Text(c, "有未保存修改，点击「保存策略」立即生效。").Label("站点策略未保存提示").FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
					} else {
						ui.Text(c, "当前参数已生效。").FontSize(12).TextColor(ColorTextMuted).SingleLine()
					}
				})
				ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(8).Children(func() {
					resetDisabled := isDefault && !dirty
					if OutlinePillButton(c, "恢复该站默认", "恢复站点默认策略："+siteKey).Shrink(0).Disabled(resetDisabled).Clicked() && !resetDisabled {
						a.resetSitePolicy(sid)
					}
					saveDisabled := !dirty && a.SitePolicy.Error == ""
					if AccentPillButton(c, "保存策略", "保存站点策略："+siteKey).Shrink(0).Disabled(saveDisabled).Clicked() && !saveDisabled {
						submitted = true
					}
				})
			})

			if submitted {
				a.saveSitePolicyDraft(sid)
			}
		})
}
