package ui

import (
	"testing"

	"github.com/chialecode/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

func TestSettingsDelayedQualityRecheckToggleAndTasksQueueCard(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	app.DraftSettings = app.backend.GetSettings()
	if !app.DraftSettings.DelayedQualityRecheck {
		t.Fatalf("expected DelayedQualityRecheck default true, got false")
	}

	// 1. Settings › 画质与音质 renders toggle below UpgradeCheckOnOpen with 0 overflow across 720/1000/1280.
	app.Navigate(RouteSettings)
	app.SettingsCategory = "quality"
	for _, w := range []int{1280, 1000, 720} {
		tt := ui.NewTester(app.View, w, 860)
		tt.Frame()
		if !tt.HasText("打开已缓存视频时检查画质更新") {
			t.Fatalf("width=%d: missing UpgradeCheckOnOpen label on quality settings page", w)
		}
		if !tt.HasText("新缓存条目延迟复查画质") {
			t.Fatalf("width=%d: missing 新缓存条目延迟复查画质 label on quality settings page", w)
		}
		r, ok := tt.Find("开关新缓存延迟复查画质")
		if !ok || r.W <= 0 || r.H <= 0 || r.X < -0.5 || r.X+r.W > float32(w)+0.5 {
			t.Fatalf("width=%d: toggle 开关新缓存延迟复查画质 missing or overflows viewport: ok=%v rect=%+v", w, ok, r)
		}
	}

	tt := ui.NewTester(app.View, 1280, 860)
	tt.Frame()
	if err := tt.Click("开关新缓存延迟复查画质"); err != nil {
		t.Fatalf("click 开关新缓存延迟复查画质: %v", err)
	}
	tt.Frame()
	if app.DraftSettings.DelayedQualityRecheck || app.backend.GetSettings().DelayedQualityRecheck {
		t.Fatalf("expected DelayedQualityRecheck=false after toggling off, app=%v backend=%v",
			app.DraftSettings.DelayedQualityRecheck, app.backend.GetSettings().DelayedQualityRecheck)
	}
	if err := tt.Click("开关新缓存延迟复查画质"); err != nil {
		t.Fatalf("click 开关新缓存延迟复查画质 again: %v", err)
	}
	tt.Frame()
	if !app.DraftSettings.DelayedQualityRecheck || !app.backend.GetSettings().DelayedQualityRecheck {
		t.Fatalf("expected DelayedQualityRecheck=true after toggling back on, app=%v backend=%v",
			app.DraftSettings.DelayedQualityRecheck, app.backend.GetSettings().DelayedQualityRecheck)
	}
	if app.backend.GetSettings().Version != 1 {
		t.Fatalf("settings version = %d, want 1", app.backend.GetSettings().Version)
	}

	// 2. Tasks › 进行中 › 缓存队列 renders delayed_recheck and stock_recheck cards cleanly across 720/1000/1280.
	stub := &perSiteReorderStub{
		BackendAPI: app.backend,
		queue: []service.CacheQueueTask{
			{
				ID:            "q-delayed-dy",
				Site:          "douyin",
				User:          service.CacheQueueRecheckUser,
				UserName:      "画质延迟复查",
				List:          service.CacheQueueListQualityRecheck,
				Kind:          service.CacheQueueKindQualityRecheck,
				Origin:        service.CacheQueueOriginDelayedRecheck,
				ListLabel:     "画质延迟复查",
				Status:        service.CacheQueueRunning,
				BackfillTotal: 5,
				CachedCount:   2,
				SkippedCount:  1,
				ActiveTitle:   "刚发布的抖音测试视频",
			},
			{
				ID:            "q-stock-bili",
				Site:          "bilibili",
				User:          service.CacheQueueRecheckUser,
				UserName:      "存量画质复查",
				List:          service.CacheQueueListQualityRecheck,
				Kind:          service.CacheQueueKindQualityRecheck,
				Origin:        service.CacheQueueOriginStockRecheck,
				ListLabel:     "存量画质复查",
				Status:        service.CacheQueueWaitingBackoff,
				BackfillTotal: 12,
				CachedCount:   3,
				SkippedCount:  4,
				StopReason:    "等待站点额度恢复",
			},
		},
	}
	app.backend = stub
	app.CacheQueue = stub.ListCacheQueue()
	app.Navigate(RouteTasks)
	app.selectTasksQueue("")

	for _, w := range []int{720, 1000, 1280} {
		qt := ui.NewTester(app.View, w, 860)
		qt.Frame()
		if !qt.HasText("画质延迟复查 · 抖音") {
			t.Fatalf("width=%d: missing delayed quality recheck card title", w)
		}
		if !qt.HasText("存量画质复查 · B站") {
			t.Fatalf("width=%d: missing stock quality recheck card title", w)
		}
		if !qt.HasText("当前正在复查：刚发布的抖音测试视频") {
			t.Fatalf("width=%d: missing active quality recheck label", w)
		}
		for _, elemLabel := range []string{
			"缓存队列卡片：q-delayed-dy",
			"队列详情计数：q-delayed-dy",
			"缓存队列卡片：q-stock-bili",
			"队列详情计数：q-stock-bili",
		} {
			r, ok := qt.Find(elemLabel)
			if !ok || r.W <= 0 || r.X < -0.5 || r.X+r.W > float32(w)+0.5 {
				t.Fatalf("width=%d: element %q missing or overflows viewport: ok=%v rect=%+v", w, elemLabel, ok, r)
			}
		}
	}
}
