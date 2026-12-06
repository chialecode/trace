package ui

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/chialecode/trace/internal/subscription"
	"github.com/chialecode/trace/internal/uistate"
	"github.com/egoist/mygo/ui"
)

func seedPolicyFilterSubs(t *testing.T, app *App) [5]subscription.Subscription {
	t.Helper()
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()

	legacySix := []string{
		subscription.TagScheduledCheck,
		subscription.TagCacheVideo,
		subscription.TagCacheDraw,
		subscription.TagCacheWord,
		subscription.TagCacheForward,
		subscription.TagFullCache,
	}
	specs := []struct {
		name     string
		site     string
		uid      string
		acctName string
		tags     []string
	}{
		{"全档UP", "bilibili", "71001", "FullArchiveBili", subscription.DefaultNewSubTags()},
		{"老六标UP", "bilibili", "71002", "LegacySixBili", legacySix},
		{"追更UP", "douyin", "71003", "FollowDouyin", []string{subscription.TagScheduledCheck, subscription.TagCacheVideo, subscription.TagCacheDraw}},
		{"纯看UP", "weibo", "71004", "CheckOnlyWeibo", []string{subscription.TagScheduledCheck}},
		{"手动UP", "x", "71005", "ManualX", nil},
	}

	var subs [5]subscription.Subscription
	for i, sp := range specs {
		created, err := app.backend.CreateSubscription(
			sp.name,
			"",
			[]subscription.AccountRef{{Site: sp.site, UID: sp.uid, Name: sp.acctName}},
			subscription.EmptySubRules(),
		)
		if err != nil {
			t.Fatal(err)
		}
		if len(sp.tags) > 0 {
			created, err = app.backend.SetSubscriptionTags(created.ID, sp.tags)
			if err != nil {
				t.Fatal(err)
			}
		}
		subs[i] = created
	}
	app.RefreshData()
	return subs
}

func TestSubscriptionsPolicyFilterBarActionBarAndNonPollution(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	subs := seedPolicyFilterSubs(t, app)
	uiStatePath := filepath.Join(app.backend.Locations().DataDir, "ui-state.json")

	app.Navigate(RouteSubscriptions)
	tt := ui.NewTester(app.View, 1280, 860)
	tt.Frame()
	beforeUIState, beforeErr := os.ReadFile(uiStatePath)

	// Collapsed by default; all 5 subscriptions visible.
	if hasLabel(tt, "订阅策略筛选栏") {
		t.Fatal("policy filter panel should be collapsed by default")
	}
	if !tt.HasText("策略筛选") {
		t.Fatalf("expected collapsed policy toggle button text; texts=%v", tt.Texts())
	}

	// Expand policy filter bar: defaults to 未开启 mode with live counts.
	if err := tt.Click("订阅策略筛选开关"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !hasLabel(tt, "订阅策略筛选栏") {
		t.Fatal("policy filter panel did not expand on click")
	}
	if !tt.HasText("开播录制 · 4") || !tt.HasText("定时检查 · 1") || !tt.HasText("全部缓存 · 3") {
		t.Fatalf("missing live missing-tag counts in 未开启 mode; texts=%v", tt.Texts())
	}

	gridHas := func(sub subscription.Subscription) bool {
		return hasLabel(tt, "选择订阅 "+sub.ID)
	}

	// Filter by missing auto_record -> matches 4 subs, hides 全档UP, shows action bar.
	if err := tt.Click("策略筛选标签：" + subscription.TagAutoRecord); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if gridHas(subs[0]) || !gridHas(subs[1]) || !gridHas(subs[2]) || !gridHas(subs[3]) || !gridHas(subs[4]) {
		t.Fatalf("missing auto_record filter mismatch; texts=%v", tt.Texts())
	}
	if !hasLabel(tt, "策略筛选结果动作条") || !tt.HasText("共 4 个订阅未开启「开播录制」") || !tt.HasText("批量开启所选策略…") || !tt.HasText("策略：缺 开播录制 · 4") {
		t.Fatalf("expected missing-mode action bar and toggle count; texts=%v", tt.Texts())
	}

	// Regression: editing the search box while policy filter is active must update the toggle button count
	// on the very same frame (no 1-keystroke lag vs action bar and grid).
	if err := tt.Click("订阅搜索过滤框"); err != nil {
		t.Fatal(err)
	}
	tt.Type("追更")
	if !tt.HasText("策略：缺 开播录制 · 1") || !tt.HasText("共 1 个订阅未开启「开播录制」") || !gridHas(subs[2]) || gridHas(subs[1]) {
		t.Fatalf("toggle button count lagged behind search edit: texts=%v", tt.Texts())
	}
	if err := tt.Click("清除订阅搜索"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("策略：缺 开播录制 · 4") || !tt.HasText("共 4 个订阅未开启「开播录制」") {
		t.Fatalf("toggle button count did not restore after clearing search: texts=%v", tt.Texts())
	}

	// Multi-select in 未开启 mode = missing ANY selected tag.
	if err := tt.Click("策略筛选标签：" + subscription.TagAutoRecord); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("策略筛选标签：" + subscription.TagScheduledCheck); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("策略筛选标签：" + subscription.TagCacheDraw); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if gridHas(subs[0]) || gridHas(subs[1]) || gridHas(subs[2]) || !gridHas(subs[3]) || !gridHas(subs[4]) {
		t.Fatalf("multi-select 未开启 (missing ANY) filter mismatch; texts=%v", tt.Texts())
	}

	// Switch to 已开启 mode keeping selected tags -> multi-select intersection (has ALL selected).
	if err := tt.Click("策略筛选模式：已开启"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !gridHas(subs[0]) || !gridHas(subs[1]) || !gridHas(subs[2]) || gridHas(subs[3]) || gridHas(subs[4]) {
		t.Fatalf("multi-select 已开启 (has ALL) filter mismatch; texts=%v", tt.Texts())
	}
	if !tt.HasText("批量移除所选策略…") {
		t.Fatalf("expected remove action bar in 已开启 mode; texts=%v", tt.Texts())
	}

	// Clicking action bar in 已开启 mode opens MultiTagBatchDialog pre-filled with remove + selected tags + 3 matched subs.
	if err := tt.Click("策略筛选批量操作"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !app.MultiTagBatch.Open ||
		app.MultiTagBatch.Mode != subscription.TagBatchRemove ||
		app.MultiTagBatch.Filter != multiBatchFilterContext ||
		!app.MultiTagBatch.SelectedTags[subscription.TagScheduledCheck] ||
		!app.MultiTagBatch.SelectedTags[subscription.TagCacheDraw] ||
		len(app.MultiTagBatch.SelectedSubs) != 3 ||
		!app.MultiTagBatch.SelectedSubs[subs[0].ID] ||
		!app.MultiTagBatch.SelectedSubs[subs[1].ID] ||
		!app.MultiTagBatch.SelectedSubs[subs[2].ID] {
		t.Fatalf("已开启 action bar prefill mismatch: mode=%q filter=%q tags=%v subs=%v",
			app.MultiTagBatch.Mode, app.MultiTagBatch.Filter, app.MultiTagBatch.SelectedTags, app.MultiTagBatch.SelectedSubs)
	}
	app.closeMultiTagBatchDialog()
	tt.Frame()

	// Switch back to 未开启 -> reset -> select auto_record -> open batch dialog -> apply to all 4 matched subs.
	if err := tt.Click("重置策略筛选"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("策略筛选模式：未开启"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("策略筛选标签：" + subscription.TagAutoRecord); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("策略筛选批量操作"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !app.MultiTagBatch.Open ||
		app.MultiTagBatch.Mode != subscription.TagBatchAdd ||
		app.MultiTagBatch.Filter != multiBatchFilterContext ||
		!app.MultiTagBatch.SelectedTags[subscription.TagAutoRecord] ||
		len(app.MultiTagBatch.SelectedSubs) != 4 {
		t.Fatalf("未开启 action bar prefill mismatch: mode=%q filter=%q tags=%v subs=%v",
			app.MultiTagBatch.Mode, app.MultiTagBatch.Filter, app.MultiTagBatch.SelectedTags, app.MultiTagBatch.SelectedSubs)
	}
	if err := tt.Click("确认批量设置标签"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()

	// All 5 subs now have auto_record, so 未开启 -> auto_record shows empty state with reset action.
	if !tt.HasText("没有符合当前筛选条件的订阅") || !hasLabel(tt, "空态重置策略筛选") {
		t.Fatalf("expected policy filter empty state after batch adding auto_record; texts=%v", tt.Texts())
	}
	if err := tt.Click("空态重置策略筛选"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !gridHas(subs[0]) || !gridHas(subs[4]) {
		t.Fatalf("reset did not restore full list; texts=%v", tt.Texts())
	}

	// 按预设 -> 自定义 now matches 追更UP, 纯看UP, 手动UP (3 subs); 老六标UP graduated to full_archive!
	if err := tt.Click("策略筛选模式：按预设"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("完整存档 · 2") || !tt.HasText("自定义 · 3") {
		t.Fatalf("preset counts after batch add mismatch; texts=%v", tt.Texts())
	}
	if err := tt.Click("策略筛选预设：" + subscription.PresetCustom); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if gridHas(subs[0]) || gridHas(subs[1]) || !gridHas(subs[2]) || !gridHas(subs[3]) || !gridHas(subs[4]) {
		t.Fatalf("preset=custom filter mismatch; texts=%v", tt.Texts())
	}

	// Active policy filter MUST NOT pollute SubscribePicker (which uses filteredSubscriptions).
	app.OpenSubscribePicker(subscription.AccountRef{Site: "bilibili", UID: "99999", Name: "新UP"})
	tt.Frame()
	if !hasLabel(tt, "加入现有订阅："+subs[0].ID) || !hasLabel(tt, "加入现有订阅："+subs[1].ID) {
		t.Fatalf("active /subscriptions policy filter leaked into SubscribePicker; texts=%v", tt.Texts())
	}
	app.closeSubscribePicker()
	tt.Frame()

	// In-place tag mutation without subsRev bump must invalidate subscriptionsAccountsFingerprint cache.
	_, beforeMut := app.filteredSubscriptionItems("", uistate.SubSortDefault)
	if len(beforeMut) != 3 {
		t.Fatalf("expected 3 custom subs before in-place tag mutation, got %d", len(beforeMut))
	}
	for i := range app.Subscriptions {
		if app.Subscriptions[i].Name == "手动UP" {
			app.Subscriptions[i].Tags = subscription.DefaultNewSubTags()
			break
		}
	}
	_, afterMut := app.filteredSubscriptionItems("", uistate.SubSortDefault)
	if len(afterMut) != 2 {
		t.Fatalf("subscriptionsAccountsFingerprint failed to invalidate cache on sub.Tags change: got %d want 2", len(afterMut))
	}

	// Policy filter must remain session-only and never write to ui-state.json.
	afterUIState, afterErr := os.ReadFile(uiStatePath)
	if (beforeErr == nil) != (afterErr == nil) || string(beforeUIState) != string(afterUIState) {
		t.Fatalf("session-only policy filter mutated ui-state.json: before=%q (%v) after=%q (%v)", beforeUIState, beforeErr, afterUIState, afterErr)
	}

	// Empty-subscriptions guard: when 0 subscriptions exist, toggle button renders neutral "策略筛选" without stale active summary.
	app.Subscriptions = nil
	app.subsRev++
	tt.Frame()
	if !tt.HasText("策略筛选") || tt.HasText("策略：自定义") {
		t.Fatalf("empty subscription list should not show active policy toggle text; texts=%v", tt.Texts())
	}
}

func TestSettingsCacheTagsCountsShortcutsAndCustomPresetJump(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()

	legacySix := []string{
		subscription.TagScheduledCheck,
		subscription.TagCacheVideo,
		subscription.TagCacheDraw,
		subscription.TagCacheWord,
		subscription.TagCacheForward,
		subscription.TagFullCache,
	}
	seed := []struct {
		name string
		uid  string
		tags []string
	}{
		{"全档A", "72001", subscription.DefaultNewSubTags()},
		{"自定义B", "72002", legacySix},
		{"追更C", "72003", []string{subscription.TagScheduledCheck, subscription.TagCacheVideo, subscription.TagCacheDraw}},
	}
	var seeded [3]subscription.Subscription
	for i, s := range seed {
		created, err := app.backend.CreateSubscription(s.name, "", []subscription.AccountRef{{Site: "bilibili", UID: s.uid, Name: s.name}}, subscription.EmptySubRules())
		if err != nil {
			t.Fatal(err)
		}
		created, err = app.backend.SetSubscriptionTags(created.ID, s.tags)
		if err != nil {
			t.Fatal(err)
		}
		seeded[i] = created
	}
	app.RefreshData()

	app.SettingsCategory = "rules"
	app.Navigate(RouteSettings)
	tt := ui.NewTester(app.View, 1280, 860)
	tt.Frame()

	// All 3 have scheduled_check -> "全部 3 个订阅已开启" and NO 看未开启 shortcut.
	if !tt.HasText("全部 3 个订阅已开启") {
		t.Fatalf("expected '全部 3 个订阅已开启' for scheduled_check; texts=%v", tt.Texts())
	}
	if hasLabel(tt, "查看未开启标签订阅："+subscription.TagScheduledCheck) {
		t.Fatal("should not render 看未开启 button when missing == 0")
	}

	// auto_record has 1 enabled, 2 missing -> "已开启 1 · 未开启 2" + 看未开启 (2) to the LEFT of 管理订阅….
	if !tt.HasText("已开启 1 · 未开启 2") || !tt.HasText("看未开启 (2)") {
		t.Fatalf("expected enabled/missing count & shortcut for auto_record; texts=%v", tt.Texts())
	}
	missingRect, okM := tt.Find("查看未开启标签订阅：" + subscription.TagAutoRecord)
	manageRect, okG := tt.Find("管理标签订阅：" + subscription.TagAutoRecord)
	batchRect, okB := tt.Find("打开批量设置订阅标签")
	if !okM || !okG || !okB {
		t.Fatalf("missing expected action buttons: missing=%v manage=%v batch=%v", okM, okG, okB)
	}
	if missingRect.X+missingRect.W >= manageRect.X {
		t.Fatalf("看未开启 button should sit to the left of 管理订阅…: missing=%+v manage=%+v", missingRect, manageRect)
	}
	diffRight := (manageRect.X + manageRect.W) - (batchRect.X + batchRect.W)
	if diffRight < -2 || diffRight > 2 {
		t.Fatalf("管理订阅… right edge drifted from 批量设置标签…: diff=%.1fpx", diffRight)
	}

	// Quick presets show 自定义 · 1 pill.
	if !hasLabel(tt, "查看自定义预设订阅") || !tt.HasText("自定义 · 1") {
		t.Fatalf("expected 自定义 · 1 pill in Quick Presets; texts=%v", tt.Texts())
	}

	// Click 看未开启 (2) -> opens RuleBatchDialog directly on 当前未开启 (2), hiding 全档A while preserving its selection count.
	if err := tt.Click("查看未开启标签订阅：" + subscription.TagAutoRecord); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !app.RuleBatch.Open || app.RuleBatch.Filter != ruleBatchFilterUnchecked {
		t.Fatalf("看未开启 did not open RuleBatch on unchecked filter: open=%v filter=%q", app.RuleBatch.Open, app.RuleBatch.Filter)
	}
	if tt.HasText("全档A") || !tt.HasText("自定义B") || !tt.HasText("追更C") || !tt.HasText("已选 1 个") {
		t.Fatalf("RuleBatch unchecked view mismatch; texts=%v", tt.Texts())
	}
	app.closeRuleBatchDialog()
	tt.Frame()

	// Click 自定义 · 1 -> clears any stale /subscriptions search query and jumps to /subscriptions filtered by PresetCustom.
	app.SubSearchQuery = "不存在的旧关键词"
	app.fs().subSearchApplied = "不存在的旧关键词"
	if err := tt.Click("查看自定义预设订阅"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.CurrentRoute != RouteSubscriptions || app.SubSearchQuery != "" || app.fs().subSearchApplied != "" || !hasLabel(tt, "订阅策略筛选栏") ||
		hasLabel(tt, "选择订阅 "+seeded[0].ID) || hasLabel(tt, "选择订阅 "+seeded[2].ID) || !hasLabel(tt, "选择订阅 "+seeded[1].ID) {
		t.Fatalf("自定义 · 1 did not clear stale search or jump to /subscriptions filtered by PresetCustom: route=%v query=%q applied=%q texts=%v",
			app.CurrentRoute, app.SubSearchQuery, app.fs().subSearchApplied, tt.Texts())
	}

	// Return to Settings › 缓存标签 and click 完整存档 Quick Preset -> pre-fills all 7 tags incl. auto_record.
	app.SettingsCategory = "rules"
	app.Navigate(RouteSettings)
	tt.Frame()
	if err := tt.Click("快速应用预设：" + subscription.PresetFullArchive); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !app.MultiTagBatch.Open || app.MultiTagBatch.Mode != subscription.TagBatchReplace || len(app.MultiTagBatch.SelectedTags) != 7 || !app.MultiTagBatch.SelectedTags[subscription.TagAutoRecord] {
		t.Fatalf("完整存档 quick preset did not prefill all 7 tags: mode=%q tags=%v", app.MultiTagBatch.Mode, app.MultiTagBatch.SelectedTags)
	}
}

func TestBatchDialogsSavedStateNonJumpingFilterAndAtomicApply(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	spy := &tagBatchSpyBackend{BackendAPI: app.backend}
	app.backend = spy

	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()

	legacySix := []string{
		subscription.TagScheduledCheck,
		subscription.TagCacheVideo,
		subscription.TagCacheDraw,
		subscription.TagCacheWord,
		subscription.TagCacheForward,
		subscription.TagFullCache,
	}
	seed := []struct {
		name string
		uid  string
		tags []string
	}{
		{"甲全档", "73001", subscription.DefaultNewSubTags()},
		{"乙六标", "73002", legacySix},
		{"丙纯看", "73003", []string{subscription.TagScheduledCheck}},
		{"丁手动", "73004", nil},
	}
	var subs [4]subscription.Subscription
	for i, s := range seed {
		created, err := app.backend.CreateSubscription(s.name, "", []subscription.AccountRef{{Site: "bilibili", UID: s.uid, Name: s.name}}, subscription.EmptySubRules())
		if err != nil {
			t.Fatal(err)
		}
		if len(s.tags) > 0 {
			created, err = app.backend.SetSubscriptionTags(created.ID, s.tags)
			if err != nil {
				t.Fatal(err)
			}
		}
		subs[i] = created
	}
	app.RefreshData()

	app.SettingsCategory = "rules"
	app.Navigate(RouteSettings)
	tt := ui.NewTester(app.View, 1280, 860)
	tt.Frame()

	// Part A: RuleBatchDialog saved-state non-jumping filter.
	if err := tt.Click("管理标签订阅：" + subscription.TagAutoRecord); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("全部 (4)") || !tt.HasText("当前未开启 (3)") || !tt.HasText("当前已开启 (1)") {
		t.Fatalf("expected RuleBatch saved-state filter pills; texts=%v", tt.Texts())
	}

	if err := tt.Click("单标签筛选：未开启"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.HasText("甲全档") || !tt.HasText("乙六标") || !tt.HasText("丙纯看") || !tt.HasText("丁手动") {
		t.Fatalf("RuleBatch unchecked filter list mismatch; texts=%v", tt.Texts())
	}

	// Checking 乙六标 MUST NOT hide/jump it out of 当前未开启, and saved counts stay fixed.
	if err := tt.Click("勾选规则订阅：乙六标"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("乙六标") || !tt.HasText("当前未开启 (3)") || !tt.HasText("已选 2 个") {
		t.Fatalf("checking row in 当前未开启 jumped or broke saved-state count; texts=%v", tt.Texts())
	}

	// Unchecking immediately works without hunting for the row elsewhere.
	if err := tt.Click("勾选规则订阅：乙六标"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("乙六标") || !tt.HasText("已选 1 个") {
		t.Fatalf("unchecking row in 当前未开启 failed; texts=%v", tt.Texts())
	}

	// 全选 / 全不选 affect ONLY visible rows while preserving hidden saved-enabled 甲全档.
	if err := tt.Click("全选"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("已选 4 个") {
		t.Fatalf("全选 on visible 3 + hidden 1 should select 4; texts=%v", tt.Texts())
	}
	if err := tt.Click("全不选"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("已选 1 个") || !app.RuleBatch.Selected[subs[0].ID] {
		t.Fatalf("全不选 should only clear visible rows and preserve hidden 甲全档; texts=%v selected=%v", tt.Texts(), app.RuleBatch.Selected)
	}

	// Check 乙六标 and apply -> 1 atomic write enabling auto_record on 甲全档 + 乙六标.
	if err := tt.Click("勾选规则订阅：乙六标"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("应用到 2 个订阅"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if spy.perTagCalls != 1 {
		t.Fatalf("expected 1 atomic SetTagSubscriptions call, got %d", spy.perTagCalls)
	}
	gotYi := findSubByName(t, app, "乙六标")
	if !slices.Equal(gotYi.Tags, subscription.DefaultNewSubTags()) {
		t.Fatalf("乙六标 should now have all 7 tags, got %v", gotYi.Tags)
	}

	// Part B: MultiTagBatchDialog context filter across add / remove / replace + Quick Preset clean overwrite.
	if err := tt.Click("打开批量设置订阅标签"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("批量选择标签：自动缓存转发"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("仅看缺少所选 (2)") {
		t.Fatalf("expected add-mode context filter count 2; texts=%v", tt.Texts())
	}
	if err := tt.Click("批量订阅筛选：情境"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.HasText("甲全档") || tt.HasText("乙六标") || !tt.HasText("丙纯看") || !tt.HasText("丁手动") {
		t.Fatalf("MultiTagBatch add context filter mismatch; texts=%v", tt.Texts())
	}
	// Checking 丙纯看 MUST NOT jump/hide it!
	if err := tt.Click("勾选批量订阅：丙纯看"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("丙纯看") {
		t.Fatal("checking row in MultiTagBatch context filter jumped out of view")
	}

	// Switch to remove mode -> context pill updates to 仅看已含所选 (2) showing 甲全档, 乙六标.
	if err := tt.Click("批量模式：remove"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("仅看已含所选 (2)") || !tt.HasText("甲全档") || !tt.HasText("乙六标") || tt.HasText("丙纯看") {
		t.Fatalf("MultiTagBatch remove context filter mismatch; texts=%v", tt.Texts())
	}

	// Switch to replace mode and click Quick Preset follow_cache -> replaces tags cleanly (no stale auto_record or cache_forward).
	if err := tt.Click("批量模式：replace"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if err := tt.Click("批量选择预设：" + subscription.PresetFollowCache); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.MultiTagBatch.SelectedTags[subscription.TagAutoRecord] || app.MultiTagBatch.SelectedTags[subscription.TagCacheForward] || !tt.HasText("仅看与目标不同 (4)") {
		t.Fatalf("follow_cache quick preset leaked tags or stale count: tags=%v texts=%v", app.MultiTagBatch.SelectedTags, tt.Texts())
	}

	// Click Quick Preset full_archive -> all 7 tags selected, count immediately reflects 2 differing subs (丙纯看, 丁手动).
	if err := tt.Click("批量选择预设：" + subscription.PresetFullArchive); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !app.MultiTagBatch.SelectedTags[subscription.TagAutoRecord] || len(app.MultiTagBatch.SelectedTags) != 7 || !tt.HasText("仅看与目标不同 (2)") {
		t.Fatalf("full_archive quick preset mismatch: tags=%v texts=%v", app.MultiTagBatch.SelectedTags, tt.Texts())
	}
	// 丙纯看 is still checked from earlier; apply replaces 丙纯看 to all 7 tags in 1 atomic write.
	if err := tt.Click("确认批量设置标签"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if spy.multiCalls != 1 {
		t.Fatalf("expected 1 atomic BatchUpdateSubscriptionsTags call, got %d", spy.multiCalls)
	}
	gotBing := findSubByName(t, app, "丙纯看")
	gotDing := findSubByName(t, app, "丁手动")
	if !slices.Equal(gotBing.Tags, subscription.DefaultNewSubTags()) || len(gotDing.Tags) != 0 {
		t.Fatalf("replace apply mismatch: 丙=%v 丁=%v", gotBing.Tags, gotDing.Tags)
	}
}

func TestPolicyFilterSurfacesNoHorizontalOverflowAcrossWidths(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	seedPolicyFilterSubs(t, app)

	for _, width := range []int{1280, 1000, 720} {
		// 1. /subscriptions with expanded policy filter + active action bar.
		app.ResetSubPolicyFilter()
		app.Navigate(RouteSubscriptions)
		tt := ui.NewTester(app.View, width, 860)
		tt.Frame()
		if err := tt.Click("订阅策略筛选开关"); err != nil {
			t.Fatalf("width=%d: %v", width, err)
		}
		tt.Frame()
		if err := tt.Click("策略筛选标签：" + subscription.TagAutoRecord); err != nil {
			t.Fatalf("width=%d: %v", width, err)
		}
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, width, []string{
			"订阅搜索与排序栏",
			"订阅策略筛选开关",
			"订阅策略筛选栏",
			"策略筛选条件选项行",
			"策略筛选结果动作条",
			"策略筛选批量操作",
		})

		// 2. Settings › 缓存标签 with 自定义 · K + 看未开启 (Y) + 管理订阅….
		app.SettingsCategory = "rules"
		app.Navigate(RouteSettings)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, width, []string{
			"缓存标签快速预设栏",
			"查看自定义预设订阅",
			"缓存标签行：" + subscription.TagAutoRecord,
			"查看未开启标签订阅：" + subscription.TagAutoRecord,
			"管理标签订阅：" + subscription.TagAutoRecord,
		})

		// 3. RuleBatchDialog with 3-segment saved-state filter bar.
		if err := tt.Click("查看未开启标签订阅：" + subscription.TagAutoRecord); err != nil {
			t.Fatalf("width=%d: %v", width, err)
		}
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, width, []string{
			"单标签状态筛选栏",
			"单标签筛选：全部",
			"单标签筛选：未开启",
			"单标签筛选：已开启",
		})
		app.closeRuleBatchDialog()
		tt.Frame()

		// 4. MultiTagBatchDialog with Quick Presets + 2-segment context filter bar.
		if err := tt.Click("打开批量设置订阅标签"); err != nil {
			t.Fatalf("width=%d: %v", width, err)
		}
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, width, []string{
			"批量快速预设栏",
			"批量订阅状态筛选栏",
			"批量订阅筛选：全部",
			"批量订阅筛选：情境",
		})
		app.closeMultiTagBatchDialog()
		tt.Frame()
	}

	// 5. Check Plan keeps global Weibo/X unsupported note in top summary and omits redundant per-card gray lines.
	app.ResetSubPolicyFilter()
	app.Navigate(RouteSubscriptions)
	app.SubChecksOpen = true
	tt := ui.NewTester(app.View, 1280, 860)
	tt.Frame()
	if !tt.HasText("微博与 X 暂不支持直播录制") {
		t.Fatalf("Check Plan top summary missing global Weibo/X note; texts=%v", tt.Texts())
	}
	if tt.HasText("微博直播暂不支持录制") || tt.HasText("X 直播与 Spaces 暂不支持录制") {
		t.Fatalf("Check Plan should omit redundant per-card Weibo/X unsupported live lines; texts=%v", tt.Texts())
	}
}
