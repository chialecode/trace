package ui

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/testutil"
	"github.com/egoist/mygo/ui"
)

type tagBatchSpyBackend struct {
	service.BackendAPI
	perTagCalls   int
	lastTagID     string
	lastTagSubIDs []string
	multiCalls    int
	lastMultiMode string
	lastMultiTags []string
	lastMultiSubs []string
	forceErr      error
}

func (s *tagBatchSpyBackend) SetTagSubscriptions(tagID string, subIDs []string) error {
	s.perTagCalls++
	s.lastTagID = tagID
	s.lastTagSubIDs = append([]string(nil), subIDs...)
	if s.forceErr != nil {
		return s.forceErr
	}
	return s.BackendAPI.SetTagSubscriptions(tagID, subIDs)
}

func (s *tagBatchSpyBackend) BatchUpdateSubscriptionsTags(subIDs []string, mode string, tags []string) error {
	s.multiCalls++
	s.lastMultiSubs = append([]string(nil), subIDs...)
	s.lastMultiMode = mode
	s.lastMultiTags = append([]string(nil), tags...)
	if s.forceErr != nil {
		return s.forceErr
	}
	return s.BackendAPI.BatchUpdateSubscriptionsTags(subIDs, mode, tags)
}

func seedFiveSubscriptionsForTagBatch(t *testing.T, app *App) [5]subscription.Subscription {
	t.Helper()
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()

	specs := []struct {
		name     string
		note     string
		uid      string
		acctName string
		tags     []string
	}{
		{"阿尔法", "备注日常", "5001", "AlphaOfficial", nil},
		{"贝塔", "备注二创", "5002", "BetaChannel", []string{subscription.TagScheduledCheck, subscription.TagCacheVideo}},
		{"伽马", "备注评测", "5003", "GammaLab", []string{subscription.TagScheduledCheck, subscription.TagCacheVideo}},
		{"德尔塔", "备注歌回", "5004", "DeltaSinger", []string{subscription.TagScheduledCheck, subscription.TagAutoRecord}},
		{"艾普西隆", "备注杂谈", "5005", "EpsilonTalk", []string{subscription.TagScheduledCheck, subscription.TagAutoRecord}},
	}
	var subs [5]subscription.Subscription
	for i, sp := range specs {
		created, err := app.backend.CreateSubscription(
			sp.name,
			sp.note,
			[]subscription.AccountRef{{Site: "bilibili", UID: sp.uid, Name: sp.acctName}},
			subscription.EmptySubRules(),
		)
		testutil.NoError(t, err)
		if len(sp.tags) > 0 {
			created, err = app.backend.SetSubscriptionTags(created.ID, sp.tags)
			testutil.NoError(t, err)
		}
		subs[i] = created
	}
	app.RefreshData()
	return subs
}

// In Settings › 缓存标签, clicking "管理此功能" on a tag opens a searchable
// checklist (with IME composition guard,全选/全不选), applies the tag membership
// in 1 atomic write while preserving each subscription's other tags, and syncs
// tag counts + subscription detail immediately (DEC-051 ⑧, DEC-070).
func TestCapabilityTagBatchManageSubscriptions(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	spy := &tagBatchSpyBackend{BackendAPI: app.backend}
	app.backend = spy

	if err := app.backend.SetTagSubscriptions(subscription.TagCacheVideo, nil); err == nil {
		t.Fatal("expected SetTagSubscriptions before login to require authentication")
	}

	var ruleUpdatedEvents int
	unsub := app.backend.SubscribeEvents(func(ev service.Event) {
		if ev.Type == service.EventSubscriptionChecked && ev.Message == "rules_updated" {
			ruleUpdatedEvents++
		}
	})
	defer unsub()

	subs := seedFiveSubscriptionsForTagBatch(t, app)

	app.SettingsCategory = "rules"
	app.Navigate(RouteSettings)
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	checkCacheGroups(t, app, tt, subs)
	chooseCacheOption(t, tt, "按功能筛选", "自动缓存视频")
	// Retry from the same fixture after a failed write and dismissal.
	testutil.NoError(t, tt.Click("管理标签订阅："+subscription.TagCacheVideo))
	tt.Frame()
	testutil.NoError(t, tt.Click("全选"))
	tt.Frame()
	if !tt.HasText("应用到 5 个订阅") {
		t.Fatalf("expected 全选 to select all 5 subscriptions, texts=%v", tt.Texts())
	}

	spy.forceErr = errors.New("模拟写入失败：磁盘空间不足")
	testutil.NoError(t, tt.Click("应用到 5 个订阅"))
	tt.Frame()
	if !app.RuleBatch.Open || !tt.HasText("模拟写入失败：磁盘空间不足") || !tt.HasText("应用到 5 个订阅") {
		t.Fatalf("expected dialog to stay open, show error, and keep 5 selected; open=%v texts=%v", app.RuleBatch.Open, tt.Texts())
	}
	spy.forceErr = nil

	// Escape closes per-tag modal without applying.
	tt.Key(0, ui.KeyEscape)
	tt.Frame()
	if app.RuleBatch.Open {
		t.Fatal("expected Escape to close the per-tag batch dialog")
	}
	if app.tagUseCount(subscription.TagCacheVideo) != 2 {
		t.Fatal("dismissing dialog should not alter tag membership")
	}

	// Backdrop click outside the centered multi-tag dialog closes it cleanly.
	testutil.NoError(t, tt.Click("打开批量设置订阅标签"))
	tt.Frame()
	if !app.MultiTagBatch.Open {
		t.Fatal("expected multi-tag batch dialog to open")
	}
	tt.ClickAt(12, 12)
	tt.Frame()
	if app.MultiTagBatch.Open {
		t.Fatal("expected clicking backdrop to dismiss multi-tag batch dialog")
	}
	tt.Frame()
	if app.tagUseCount(subscription.TagCacheVideo) != 2 {
		t.Fatalf("expected 2 subscriptions with cache_video initially, got %d", app.tagUseCount(subscription.TagCacheVideo))
	}

	testutil.NoError(t, tt.Click("管理标签订阅："+subscription.TagCacheVideo))
	tt.Frame()
	if !app.RuleBatch.Open || !tt.HasText("管理「自动缓存视频」的订阅") {
		t.Fatalf("per-tag batch dialog did not open with expected title; texts=%v", tt.Texts())
	}
	if !tt.HasText("已选 2 个") || !tt.HasText("应用到 2 个订阅") {
		t.Fatalf("expected 2 pre-selected subscriptions, texts=%v", tt.Texts())
	}
	if tt.HasText("无缓存标签") || tt.HasText("定时检查 · 开播录制") || tt.HasText("定时检查 · 自动缓存视频") {
		t.Fatalf("tag summaries should not render inside per-tag checklist rows, texts=%v", tt.Texts())
	}
	for _, name := range []string{"阿尔法", "贝塔", "伽马", "德尔塔", "艾普西隆"} {
		if !tt.HasText(name) {
			t.Fatalf("expected subscription name %q to be visible, texts=%v", name, tt.Texts())
		}
		if _, ok := tt.Find("规则订阅名称：" + name); !ok {
			t.Fatalf("expected labeled subscription name element for %q", name)
		}
	}

	// Search box: IME preedit must not prematurely filter out Chinese rows,
	// while committed queries filter by note and account nickname.
	testutil.NoError(t, tt.Click("规则订阅搜索框"))
	tt.Compose("gehui", 5)
	tt.Frame()
	if !tt.HasText("阿尔法") || !tt.HasText("艾普西隆") {
		t.Fatal("IME composition preedit should not filter out subscriptions before commit")
	}
	tt.Compose("", 0)
	tt.Type("备注歌回")
	tt.Frame()
	if !tt.HasText("德尔塔") || tt.HasText("阿尔法") {
		t.Fatalf("expected note search to filter to 德尔塔, texts=%v", tt.Texts())
	}
	testutil.NoError(t, tt.Click("清空规则订阅搜索"))
	tt.Frame()

	testutil.NoError(t, tt.Click("规则订阅搜索框"))
	tt.Type("AlphaOfficial")
	tt.Frame()
	if !tt.HasText("阿尔法") || tt.HasText("贝塔") {
		t.Fatalf("expected account nickname search to filter to 阿尔法, texts=%v", tt.Texts())
	}
	testutil.NoError(t, tt.Click("清空规则订阅搜索"))
	tt.Frame()

	// Clear all, then select 阿尔法 (had []), 贝塔 (had [sched, video]), 德尔塔 (had [sched, record]).
	// 伽马 (had [sched, video]) loses ONLY cache_video while keeping scheduled_check!
	testutil.NoError(t, tt.Click("全不选"))
	tt.Frame()
	if !tt.HasText("应用到 0 个订阅") {
		t.Fatalf("expected 0 selected after 全不选, texts=%v", tt.Texts())
	}
	for _, name := range []string{"阿尔法", "贝塔", "德尔塔"} {
		if err := tt.Click("勾选规则订阅：" + name); err != nil {
			t.Fatalf("click %s: %v", name, err)
		}
		tt.Frame()
	}
	if !tt.HasText("应用到 3 个订阅") {
		t.Fatalf("expected 3 selected, texts=%v", tt.Texts())
	}

	subsPath := filepath.Join(app.backend.Locations().DataDir, "subscriptions.json")
	rawBefore, err := os.ReadFile(subsPath)
	testutil.NoError(t, err)
	spy.perTagCalls = 0
	ruleUpdatedEvents = 0

	testutil.NoError(t, tt.Click("应用到 3 个订阅"))
	tt.Frame()

	if app.RuleBatch.Open {
		t.Fatal("expected per-tag batch dialog to close after apply")
	}
	if spy.perTagCalls != 1 || ruleUpdatedEvents != 1 {
		t.Fatalf("expected SetTagSubscriptions once and 1 rules_updated event, got calls=%d events=%d", spy.perTagCalls, ruleUpdatedEvents)
	}
	bakAfter, err := os.ReadFile(subsPath + ".bak")
	if err != nil || !bytes.Equal(bakAfter, rawBefore) {
		t.Fatalf("expected subscriptions.json.bak to match pre-batch file (1 atomic write), err=%v", err)
	}
	if app.tagUseCount(subscription.TagCacheVideo) != 3 {
		t.Fatalf("expected cache_video count to refresh to 3 immediately, got %d", app.tagUseCount(subscription.TagCacheVideo))
	}

	gotTags := make(map[string][]string, 5)
	for _, s := range app.Subscriptions {
		gotTags[s.ID] = s.Tags
	}
	wantTags := map[string][]string{
		subs[0].ID: {subscription.TagCacheVideo},                                                             // 阿尔法 -> gained cache_video
		subs[1].ID: {subscription.TagScheduledCheck, subscription.TagCacheVideo},                             // 贝塔 -> kept both
		subs[2].ID: {subscription.TagScheduledCheck},                                                         // 伽马 -> lost cache_video, kept scheduled_check
		subs[3].ID: {subscription.TagScheduledCheck, subscription.TagCacheVideo, subscription.TagAutoRecord}, // 德尔塔 -> gained cache_video, kept sched+record
		subs[4].ID: {subscription.TagScheduledCheck, subscription.TagAutoRecord},                             // 艾普西隆 -> untouched
	}
	for id, want := range wantTags {
		if !slices.Equal(gotTags[id], want) {
			t.Fatalf("subscription %s tags=%v, want %v", id, gotTags[id], want)
		}
	}

	// Verify Subscription Detail reflects synced capability tags as active chips.
	app.Navigate(RouteSubscriptions)
	tt.Frame()
	testutil.NoError(t, tt.Click("选择订阅 "+subs[0].ID))
	tt.Frame()
	if _, ok := tt.Find("订阅缓存标签：自动缓存视频"); !ok {
		t.Fatalf("subscription detail for 阿尔法 did not sync active tag chip, texts=%v", tt.Texts())
	}
	testutil.NoError(t, tt.Click("订阅侧栏："+subs[3].ID))
	tt.Frame()
	for _, label := range []string{"订阅缓存标签：定时检查", "订阅缓存标签：自动缓存视频", "订阅缓存标签：开播录制"} {
		if _, ok := tt.Find(label); !ok {
			t.Fatalf("subscription detail for 德尔塔 missing active tag chip %s, texts=%v", label, tt.Texts())
		}
	}
}

// Cross-subscription multi-tag batch setup ("批量设置缓存标签") works from both
// Settings › 缓存标签 and Subscriptions › ⋯ menu, supporting add, remove, and
// replace (including clearing all tags) in 1 atomic write per operation.
func TestCapabilityTagMultiBatchAddRemoveReplaceFromSettingsAndSubscriptionsMenu(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	spy := &tagBatchSpyBackend{BackendAPI: app.backend}
	app.backend = spy

	if err := app.backend.BatchUpdateSubscriptionsTags([]string{"x"}, subscription.TagBatchAdd, []string{subscription.TagCacheVideo}); err == nil {
		t.Fatal("expected BatchUpdateSubscriptionsTags before login to require authentication")
	}

	subs := seedFiveSubscriptionsForTagBatch(t, app)

	// 1. Open from Settings › 缓存标签 ("打开批量设置订阅标签") and batch-add [自动缓存图文, 全部缓存] to 阿尔法 & 贝塔.
	app.SettingsCategory = "rules"
	app.Navigate(RouteSettings)
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	testutil.NoError(t, tt.Click("打开批量设置订阅标签"))
	tt.Frame()
	if !app.MultiTagBatch.Open || !tt.HasText("批量设置缓存标签") {
		t.Fatalf("expected multi-tag batch dialog to open, texts=%v", tt.Texts())
	}

	testutil.NoError(t, tt.Click("批量选择标签：自动缓存图文"))
	tt.Frame()
	testutil.NoError(t, tt.Click("批量选择标签：全部缓存"))
	tt.Frame()
	for _, name := range []string{"阿尔法", "贝塔"} {
		testutil.NoError(t, tt.Click("勾选批量订阅："+name))
		tt.Frame()
	}
	if !tt.HasText("为 2 个订阅添加标签") {
		t.Fatalf("expected add button summary for 2 subs, texts=%v", tt.Texts())
	}
	spy.multiCalls = 0
	testutil.NoError(t, tt.Click("确认批量设置标签"))
	tt.Frame()
	if app.MultiTagBatch.Open || spy.multiCalls != 1 || spy.lastMultiMode != subscription.TagBatchAdd {
		t.Fatalf("unexpected multi-batch add result: open=%v calls=%d mode=%q", app.MultiTagBatch.Open, spy.multiCalls, spy.lastMultiMode)
	}

	// 2. Open from Subscriptions › ⋯ ("订阅更多菜单" -> "批量设置缓存标签…") and batch-remove [自动缓存图文], then batch-replace to clear 阿尔法.
	app.Navigate(RouteSubscriptions)
	tt.Frame()
	testutil.NoError(t, tt.Click("订阅更多菜单"))
	tt.Frame()
	testutil.NoError(t, tt.ChooseMenuItem("批量设置缓存标签…"))
	tt.Frame()
	if !app.MultiTagBatch.Open {
		t.Fatal("expected 订阅更多菜单 item to open multi-tag batch dialog")
	}
	testutil.NoError(t, tt.Click("批量模式：remove"))
	tt.Frame()
	testutil.NoError(t, tt.Click("批量选择标签：自动缓存图文"))
	tt.Frame()
	testutil.NoError(t, tt.Click("勾选批量订阅：贝塔"))
	tt.Frame()
	testutil.NoError(t, tt.Click("确认批量设置标签"))
	tt.Frame()

	// Reopen and use replace with 0 tags selected to clear all tags on 阿尔法 while leaving 贝塔 untouched.
	app.openMultiTagBatchDialog()
	tt.Frame()
	testutil.NoError(t, tt.Click("批量模式：replace"))
	tt.Frame()
	testutil.NoError(t, tt.Click("勾选批量订阅：阿尔法"))
	tt.Frame()
	if !tt.HasText("清空 1 个订阅的标签") {
		t.Fatalf("expected replace-empty button text 清空 1 个订阅的标签, texts=%v", tt.Texts())
	}
	testutil.NoError(t, tt.Click("确认批量设置标签"))
	tt.Frame()

	gotTags := make(map[string][]string, 5)
	for _, s := range app.Subscriptions {
		gotTags[s.ID] = s.Tags
	}
	if len(gotTags[subs[0].ID]) != 0 {
		t.Fatalf("expected 阿尔法 cleared to empty tags, got %v", gotTags[subs[0].ID])
	}
	wantBeta := []string{subscription.TagScheduledCheck, subscription.TagCacheVideo, subscription.TagFullCache}
	if !slices.Equal(gotTags[subs[1].ID], wantBeta) {
		t.Fatalf("贝塔 tags = %v, want %v", gotTags[subs[1].ID], wantBeta)
	}
}

// Regression test: both "管理「<标签>」的订阅" and "批量设置缓存标签" subscription
// checklists render only [checkbox] [avatar] subscription name without inline
// configured tag summary strings, giving subscription names ample width across
// 1280 / 1000 / 720 widths while keeping note/account search and hover tooltips.
func TestTagBatchDialogsShowSubscriptionNamesWithoutTagSummaryAcrossWidths(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()

	allSevenTags := []string{
		subscription.TagScheduledCheck,
		subscription.TagCacheVideo,
		subscription.TagCacheDraw,
		subscription.TagCacheWord,
		subscription.TagCacheForward,
		subscription.TagFullCache,
		subscription.TagAutoRecord,
	}

	fullSub, err := app.backend.CreateSubscription(
		"全标签创作者_长名称验证",
		"备注多标签防挤占",
		[]subscription.AccountRef{
			{Site: "bilibili", UID: "6001", Name: "FullTagBili"},
			{Site: "x", UID: "6002", Name: "FullTagX"},
		},
		subscription.EmptySubRules(),
	)
	testutil.NoError(t, err)
	if _, err := app.backend.SetSubscriptionTags(fullSub.ID, allSevenTags); err != nil {
		t.Fatal(err)
	}
	emptySub, err := app.backend.CreateSubscription(
		"无标签订阅示例",
		"",
		[]subscription.AccountRef{{Site: "bilibili", UID: "6003", Name: "无标签订阅示例"}},
		subscription.EmptySubRules(),
	)
	testutil.NoError(t, err)
	app.RefreshData()

	// Tooltip helper keeps note & distinct account names discoverable without cluttering rows.
	fullSubWithTags := fullSub
	fullSubWithTags.Note = "备注多标签防挤占"
	wantTip := "全标签创作者_长名称验证 · 备注：备注多标签防挤占 · 关联账号：FullTagBili、FullTagX"
	if got := ruleBatchSubTooltip(fullSubWithTags, fullSubWithTags.Name); got != wantTip {
		t.Fatalf("ruleBatchSubTooltip(fullSub) = %q, want %q", got, wantTip)
	}
	if got := ruleBatchSubTooltip(emptySub, emptySub.Name); got != "无标签订阅示例" {
		t.Fatalf("ruleBatchSubTooltip(emptySub) = %q, want %q", got, "无标签订阅示例")
	}

	forbiddenSummaries := []string{
		"无缓存标签",
		"定时检查 · 自动缓存视频",
		"自动缓存视频 · 自动缓存图文",
		"自动缓存图文 · 自动缓存文字",
		"自动缓存文字 · 自动缓存转发",
		"全部缓存 · 开播录制",
		"备注多标签防挤占",
	}

	assertChecklistRows := func(tt *ui.Tester, width int, dialogName, rowPrefix, namePrefix string, names []string) {
		t.Helper()
		for _, forbidden := range forbiddenSummaries {
			if tt.HasText(forbidden) {
				t.Fatalf("width=%d %s: unexpected inline summary/note text %q in texts=%v", width, dialogName, forbidden, tt.Texts())
			}
		}
		for _, subName := range names {
			if !tt.HasText(subName) {
				t.Fatalf("width=%d %s: missing subscription name %q in texts=%v", width, dialogName, subName, tt.Texts())
			}
			rowRect, okRow := tt.Find(rowPrefix + subName)
			nameRect, okName := tt.Find(namePrefix + subName)
			if !okRow || !okName {
				t.Fatalf("width=%d %s: missing row/name rect for %q (okRow=%v okName=%v)", width, dialogName, subName, okRow, okName)
			}
			if rowRect.X < -0.5 || rowRect.X+rowRect.W > float32(width)+0.5 {
				t.Fatalf("width=%d %s: row for %q overflows viewport: rect=%+v", width, dialogName, subName, rowRect)
			}
			if nameRect.W < 200 || nameRect.W < rowRect.W*0.60 || nameRect.H <= 0 {
				t.Fatalf("width=%d %s: subscription name %q squeezed or collapsed: nameRect=%+v rowRect=%+v", width, dialogName, subName, nameRect, rowRect)
			}
			if nameRect.X < rowRect.X-0.5 || nameRect.X+nameRect.W > rowRect.X+rowRect.W+0.5 {
				t.Fatalf("width=%d %s: subscription name %q outside row bounds: nameRect=%+v rowRect=%+v", width, dialogName, subName, nameRect, rowRect)
			}
		}
	}

	app.SettingsCategory = "rules"
	app.Navigate(RouteSettings)

	subNames := []string{"全标签创作者_长名称验证", "无标签订阅示例"}
	tt := newTestTester(app.View, 1280, 860)
	for _, width := range []int{1280, 1000, 720} {
		tt.SetSize(width, 860)
		chooseCacheOption(t, tt, "按功能筛选", "定时检查")

		// 1. Per-tag dialog ("管理「定时检查」的订阅")
		if err := tt.Click("管理标签订阅：" + subscription.TagScheduledCheck); err != nil {
			t.Fatalf("width=%d: click manage scheduled_check: %v", width, err)
		}
		tt.Frame()
		assertChecklistRows(tt, width, "RuleBatch", "勾选规则订阅：", "规则订阅名称：", subNames)
		app.closeRuleBatchDialog()
		tt.Frame()

		// 2. Cross-subscription multi-tag batch dialog ("批量设置缓存标签")
		if err := tt.Click("打开批量设置订阅标签"); err != nil {
			t.Fatalf("width=%d: click open multi-tag batch: %v", width, err)
		}
		tt.Frame()
		assertChecklistRows(tt, width, "MultiTagBatch", "勾选批量订阅：", "批量订阅名称：", subNames)

		// Search by note & linked account nickname still works in MultiTagBatch even when note isn't shown inline.
		if width == 1280 {
			testutil.NoError(t, tt.Click("批量订阅搜索框"))
			tt.Type("备注多标签防挤占")
			tt.Frame()
			if !hasLabel(tt, "勾选批量订阅：全标签创作者_长名称验证") || hasLabel(tt, "勾选批量订阅：无标签订阅示例") {
				t.Fatalf("expected note search in MultiTagBatch to match fullSub, texts=%v", tt.Texts())
			}
			testutil.NoError(t, tt.Click("清空批量订阅搜索"))
			tt.Frame()
			testutil.NoError(t, tt.Click("批量订阅搜索框"))
			tt.Type("FullTagX")
			tt.Frame()
			if !hasLabel(tt, "勾选批量订阅：全标签创作者_长名称验证") || hasLabel(tt, "勾选批量订阅：无标签订阅示例") {
				t.Fatalf("expected account nickname search in MultiTagBatch to match fullSub, texts=%v", tt.Texts())
			}
			testutil.NoError(t, tt.Click("清空批量订阅搜索"))
			tt.Frame()
		}

		app.closeMultiTagBatchDialog()
		tt.Frame()
	}
}

func chooseCacheOption(t *testing.T, tt *ui.Tester, label, name string) {
	t.Helper()
	testutil.NoError(t, tt.Click(label))
	tt.Frame()
	testutil.NoError(t, tt.ChooseMenuItem(name))
	tt.Frame()
}

func checkCacheGroups(t *testing.T, app *App, tt *ui.Tester, subs [5]subscription.Subscription) {
	t.Helper()
	for _, width := range []int{720, 1000, 1280, 1600} {
		tt.SetSize(width, 860)
		assertNoHorizontalOverflow(t, tt, width, []string{"打开批量设置订阅标签", "按功能筛选", "新建订阅标签", "管理方案成员：live_only", "调整缓存订阅：" + subs[3].ID})
		for _, text := range []string{"一个标签对应一项缓存能力", "新增订阅默认没有任何标签", "可在订阅详情单独开关", "快速预设：", "DeltaSinger", "备注歌回"} {
			if tt.HasText(text) {
				t.Fatalf("unexpected inline text %q", text)
			}
		}
		if !tt.HasText("直播录制") || !tt.HasText("· 2") || !tt.HasText("作品存档") || !tt.HasText("· 0") || !tt.HasText("单独设置 · 2") || !tt.HasText("未设置 · 1") {
			t.Fatalf("incorrect groups: %v", tt.Texts())
		}
		if width >= 1280 {
			live, _ := tt.Find("缓存方案：live_only")
			for _, id := range []string{"works_archive", "record_only"} {
				card, ok := tt.Find("缓存方案：" + id)
				title, _ := tt.Find("打开方案：" + id)
				action, _ := tt.Find("管理方案成员：" + id)
				delta := title.Y + title.H/2 - action.Y - action.H/2
				if delta > 1 || delta < -1 {
					t.Fatalf("header mismatch at %d: %s title=%v action=%v", width, id, title, action)
				}
				if !ok || live.Y != card.Y || live.H != card.H || live.W-card.W > 1 || card.W-live.W > 1 {
					t.Fatalf("uneven cards %s: live=%v card=%v", id, live, card)
				}
			}
		}
		for _, p := range subscription.AllTrackingPresets() {
			for _, tag := range subscription.AllCapabilityTags() {
				label := "功能图标：" + p.ID + "/" + tag.ID
				if hasLabel(tt, label) != slices.Contains(p.Tags, tag.ID) || tt.HasText(tag.Description) {
					t.Fatalf("%d: incorrect icon or subtitle for %s", width, label)
				}
				if slices.Contains(p.Tags, tag.ID) {
					assertNoHorizontalOverflow(t, tt, width, []string{label})
				}
			}
		}
	}
	tt.SetSize(1280, 860)
	for _, tag := range subscription.AllCapabilityTags() {
		chooseCacheOption(t, tt, "按功能筛选", tag.Name)
		assertNoHorizontalOverflow(t, tt, 1280, []string{"标签订阅数：" + tag.ID, "管理标签订阅：" + tag.ID})
		want := 0
		for _, s := range subs {
			enabled := slices.Contains(s.Tags, tag.ID)
			if enabled {
				want++
			}
			if hasLabel(tt, "调整缓存订阅："+s.ID) != enabled {
				t.Fatalf("%s: wrong membership for %s", tag.Name, s.Name)
			}
		}
		if app.tagUseCount(tag.ID) != want {
			t.Fatalf("bad count %s", tag.ID)
		}
	}
	testutil.NoError(t, tt.Click("重置缓存筛选"))
	tt.Frame()
	testutil.NoError(t, tt.Click("搜索缓存订阅"))
	tt.Compose("de", 2)
	tt.Frame()
	if !hasLabel(tt, "调整缓存订阅："+subs[1].ID) {
		t.Fatal("composition filtered subscriptions")
	}
	tt.Compose("", 0)
	tt.Type("德尔塔")
	tt.Frame()
	if !hasLabel(tt, "调整缓存订阅："+subs[3].ID) || hasLabel(tt, "调整缓存订阅："+subs[4].ID) {
		t.Fatal("name filter")
	}
	testutil.NoError(t, tt.Click("重置缓存筛选"))
	tt.Frame()
	testutil.NoError(t, tt.Click("打开方案：live_only"))
	tt.Frame()
	if !tt.HasText("已选 2 个") || !app.RuleBatch.Selected[subs[3].ID] || !app.RuleBatch.Selected[subs[4].ID] {
		t.Fatal("missing saved members")
	}
	member, ok := tt.Find("勾选规则订阅：艾普西隆")
	other, visible := tt.Find("勾选规则订阅：阿尔法")
	if !ok || !visible || member.Y >= other.Y {
		t.Fatal("saved members should be first")
	}
	for _, name := range []string{"德尔塔", "阿尔法"} {
		testutil.NoError(t, tt.Click("勾选规则订阅："+name))
		tt.Frame()
	}
	chooseCacheOption(t, tt, "移出后的方案", "仅记录")
	testutil.NoError(t, tt.Click("预览成员调整"))
	tt.Frame()
	if !tt.HasText("确认修改 2 个订阅") || app.tagUseCount(subscription.TagAutoRecord) != 2 {
		t.Fatal("wrong preview")
	}
	testutil.NoError(t, tt.Click("确认调整订阅"))
	tt.Frame()
	if subscriptionPresetID(findSubByName(t, app, "德尔塔")) != subscription.PresetRecordOnly || subscriptionPresetID(findSubByName(t, app, "阿尔法")) != subscription.PresetLiveOnly {
		t.Fatalf("group move failed: %v", tt.Texts())
	}
	testutil.NoError(t, tt.Click("撤销订阅方案"))
	tt.Frame()
	if subscriptionPresetID(findSubByName(t, app, "阿尔法")) != subscription.PresetManual {
		t.Fatal("undo did not restore empty tags")
	}
	testutil.NoError(t, tt.Click("调整缓存订阅："+subs[3].ID))
	tt.Frame()
	testutil.NoError(t, tt.Click("调整功能"))
	tt.Frame()
	for _, tag := range subscription.AllCapabilityTags() {
		rect, ok := tt.Find("标签能力：" + tag.ID)
		if !ok || rect.H < 46 {
			t.Fatalf("short checkbox row: %+v", rect)
		}
	}
	testutil.NoError(t, tt.Click("标签能力：auto_record"))
	tt.Frame()
	testutil.NoError(t, tt.Click("预览订阅调整"))
	tt.Frame()
	testutil.NoError(t, tt.Click("确认调整订阅"))
	tt.Frame()
	if app.tagUseCount(subscription.TagAutoRecord) != 1 {
		t.Fatal("single edit")
	}
	testutil.NoError(t, tt.Click("撤销订阅方案"))
	tt.Frame()
}
