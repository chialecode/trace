package ui

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/live"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

func TestTasksSectionLegacyNormalization(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	cases := []struct {
		raw       string
		wantSec   string
		wantSub   string
		activeSub string
	}{
		{"", TasksSectionActive, "downloads", ""},
		{"active", TasksSectionActive, "downloads", ""},
		{"active", TasksSectionActive, "queue", "queue"},
		{"downloads", TasksSectionActive, "downloads", "queue"},
		{"queue", TasksSectionActive, "queue", "downloads"},
		{"live", TasksSectionLive, "downloads", ""},
		{"attention", TasksSectionAttention, "downloads", ""},
		{"conflicts", TasksSectionAttention, "downloads", ""},
		{"incidents", TasksSectionAttention, "downloads", ""},
		{"records", TasksSectionRecords, "downloads", ""},
		{"transfers", TasksSectionRecords, "downloads", ""},
		{"checks", TasksSectionActive, "downloads", ""},
		{"unknown-legacy-key", TasksSectionActive, "downloads", ""},
	}
	for _, tc := range cases {
		app.TasksSection = tc.raw
		app.TasksActiveTab = tc.activeSub
		if got := app.effectiveTasksSection(); got != tc.wantSec {
			t.Errorf("effectiveTasksSection(%q) = %q, want %q", tc.raw, got, tc.wantSec)
		}
		if tc.wantSec == TasksSectionActive {
			if got := app.effectiveTasksActiveTab(); got != tc.wantSub {
				t.Errorf("effectiveTasksActiveTab(raw=%q, sub=%q) = %q, want %q", tc.raw, tc.activeSub, got, tc.wantSub)
			}
		}
	}
}

func TestTasksFourSectionsCountsAttentionAggregationAndResponsiveOverflow(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")
	saved := seedSyntheticLocalConflictItem(t, rawBackend)

	now := time.Now().UTC()
	recentStart := now.Add(-1 * time.Hour).Format(time.RFC3339)
	recentEnd := now.Add(-30 * time.Minute).Format(time.RFC3339)
	oldStart := now.Add(-9 * 24 * time.Hour).Format(time.RFC3339)
	oldEnd := now.Add(-9*24*time.Hour + 20*time.Minute).Format(time.RFC3339)

	endedLive := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version:  1,
		ID:       "88101",
		Site:     "bilibili",
		Kind:     "live",
		RawID:    "88101",
		Status:   "partial",
		Title:    "测试近期录制异常场次",
		URL:      "https://live.bilibili.com/88101",
		PubTs:    now.Add(-1 * time.Hour).Unix(),
		CachedAt: recentEnd,
		Duration: 600,
		Author:   library.ItemAuthor{Mid: 20001, UID: "20001", Name: "主播甲"},
		Media:    []library.MediaFile{{Role: "live_segment", Path: "part-001.mp4", Duration: 600}},
		Live: &library.LiveRecordingInfo{
			RoomID:    88101,
			StartedAt: recentStart,
			EndedAt:   recentEnd,
			Incidents: []library.LiveIncident{
				{Kind: library.LiveIncidentReconnect, At: recentStart, DurationSec: 12, Count: 1},
			},
		},
	})
	_ = seedLibraryControlItem(t, app, library.ItemMetadata{
		Version:  1,
		ID:       "88102-old",
		Site:     "bilibili",
		Kind:     "live",
		RawID:    "88102-old",
		Status:   "partial",
		Title:    "超期录制异常",
		PubTs:    now.Add(-9 * 24 * time.Hour).Unix(),
		CachedAt: oldEnd,
		Author:   library.ItemAuthor{Mid: 20002, UID: "20002", Name: "主播乙"},
		Live: &library.LiveRecordingInfo{
			RoomID:    88102,
			StartedAt: oldStart,
			EndedAt:   oldEnd,
			Incidents: []library.LiveIncident{
				{Kind: library.LiveIncidentDisk, At: oldEnd, Reason: "空间不足", Count: 1},
			},
		},
	})

	stub := &conflictsBackendStub{
		BackendAPI: rawBackend,
		raw:        rawBackend,
		tasks: []download.Task{
			{TaskID: "t_run", Site: "bilibili", Kind: "video", TargetID: "BV1R1", Title: "进行中下载", Status: "running", Progress: 0.5, TotalBytes: 4096},
			{TaskID: "t_fail", Site: "bilibili", Kind: "video", TargetID: "BV1F1", Title: "失败下载任务", Status: "failed", ErrorKind: "network", LastError: "分段超时"},
			{TaskID: "t_pause_net", Site: "douyin", Kind: "video", TargetID: "73099", Title: "网络暂停任务", Status: "paused", PauseReason: "network"},
			// User-paused must NOT count toward 待处理!
			{TaskID: "t_pause_user", Site: "bilibili", Kind: "video", TargetID: "BV1U1", Title: "用户手动暂停", Status: "paused", PauseReason: "user"},
		},
		conflicts: sampleConflictFixtures(saved.ItemKey)[:1], // 1 conflict
	}
	app.backend = stub
	app.Tasks = append([]download.Task(nil), stub.tasks...)
	app.CacheQueue = []service.CacheQueueTask{
		{ID: "cq_1", Site: "bilibili", User: "20001", UserName: "测试UP", List: "videos", ListLabel: "投稿", Status: service.CacheQueueRunning, StatusText: "进行中"},
		{ID: "cq_done", Site: "bilibili", User: "20002", UserName: "已完成UP", List: "videos", ListLabel: "投稿", Status: service.CacheQueueCompleted, StatusText: "已完成"},
	}
	app.LiveRooms = []live.RoomState{
		{
			RoomID:      9201,
			UID:         20201,
			Uname:       "正在录制主播",
			Title:       "实时录播",
			LiveStatus:  1,
			Recording:   true,
			QualityName: "原画",
			Codec:       "avc",
			Incidents: []library.LiveIncident{
				{Kind: library.LiveIncidentLostSegments, At: recentStart, LostSegments: 2, DurationSec: 4, Count: 1},
			},
		},
	}
	app.Transfer.Jobs = []service.TransferJob{
		{ID: "tr_run", Kind: "import", Status: service.TransferRunning, Source: `D:\import\a`},
		{ID: "tr_done", Kind: "export", Status: service.TransferDone, Target: `D:\export\b`},
	}
	app.liveLibItemsCacheRev = 0
	app.Navigate(RouteTasks)
	app.refreshCacheConflicts()

	// Verify DEC-072: rail "任务" badge counts ONLY queued/running downloads (1),
	// NOT cache queues, live recordings, conflicts, failed tasks, incidents, or transfers.
	if got := app.activeWorkCount(); got != 1 {
		t.Fatalf("activeWorkCount() = %d, want 1", got)
	}
	// 进行中 = 1 active download + 1 unfinished queue = 2.
	if got := app.activeTasksSectionCount(); got != 2 {
		t.Fatalf("activeTasksSectionCount() = %d, want 2", got)
	}
	// 直播 = 1 active recording.
	if got := app.activeLiveRecordingCount(); got != 1 {
		t.Fatalf("activeLiveRecordingCount() = %d, want 1", got)
	}
	// 待处理 = 1 conflict + 2 retryable tasks (failed + network-paused, excluding user-paused) + 2 recent live incidents (1 active + 1 <7d ended, excluding >7d) = 5.
	if got := app.attentionItemCount(); got != 5 {
		t.Fatalf("attentionItemCount() = %d, want 5 (1 conflict + 2 retryable + 2 recent incidents)", got)
	}
	// 记录 = 1 active transfer.
	if got := app.activeTransferCount(); got != 1 {
		t.Fatalf("activeTransferCount() = %d, want 1", got)
	}

	tt := ui.NewTester(app.View, 1280, 960)
	tt.Frame()

	for _, wantText := range []string{"进行中（2）", "直播（1）", "待处理（5）", "记录（1）"} {
		if !tt.HasText(wantText) {
			t.Fatalf("missing sidebar section %q", wantText)
		}
	}
	// Legacy 7-section sidebar items must not exist.
	for _, gone := range []string{"任务侧栏：下载任务", "任务侧栏：缓存队列", "任务侧栏：内容冲突", "任务侧栏：录制异常", "任务侧栏：检查计划", "任务侧栏：导入导出"} {
		if _, ok := tt.Find(gone); ok {
			t.Fatalf("legacy sidebar item %q must not exist", gone)
		}
	}

	// Header action "检查画质更新" appears on 进行中, hidden on other sections.
	if _, ok := tt.Find("检查画质升级"); !ok {
		t.Fatal("expected 检查画质更新 header action on 进行中")
	}
	// 进行中 › 下载任务 must show only non-attention tasks (t_run, t_pause_user)
	// and never duplicate failed/error-paused tasks (t_fail, t_pause_net) or batch-retry buttons.
	for _, wantOnActive := range []string{"展开任务详情：t_run", "展开任务详情：t_pause_user"} {
		if _, ok := tt.Find(wantOnActive); !ok {
			t.Fatalf("进行中 › 下载任务 missing %q", wantOnActive)
		}
	}
	for _, forbiddenOnActive := range []string{"展开任务详情：t_fail", "展开任务详情：t_pause_net", "批量重试失败或已暂停的任务", "下载任务：全部保留本地"} {
		if _, ok := tt.Find(forbiddenOnActive); ok {
			t.Fatalf("进行中 › 下载任务 must NOT render %q", forbiddenOnActive)
		}
	}

	// Switch to 待处理: opens directly on 失败下载（2） (no scrolling past conflicts),
	// with pinned 3-category sub-tabs 失败下载 / 内容冲突 / 录制异常.
	if err := tt.Click("任务侧栏：待处理"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if _, ok := tt.Find("检查画质升级"); ok {
		t.Fatal("检查画质更新 header action must be hidden on 待处理")
	}
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabDownloads {
		t.Fatalf("default 待处理 tab = %q, want %q", got, TasksAttentionTabDownloads)
	}
	for _, wantText := range []string{"失败下载（2）", "内容冲突（1）", "录制异常（2）"} {
		if !tt.HasText(wantText) {
			t.Fatalf("待处理 sub-tab bar missing %q", wantText)
		}
	}
	for _, wantLabel := range []string{
		"待处理子标签栏",
		"待处理子标签：失败下载",
		"待处理子标签：内容冲突",
		"待处理子标签：录制异常",
		"待处理分节：失败下载",
		"待处理：批量重试",
		"待处理下载卡片：t_fail",
		"待处理下载卡片：t_pause_net",
	} {
		if _, ok := tt.Find(wantLabel); !ok {
			t.Fatalf("待处理 › 失败下载 missing %q", wantLabel)
		}
	}
	for _, hiddenOther := range []string{"待处理分节：内容冲突", "待处理分节：录制异常"} {
		if _, ok := tt.Find(hiddenOther); ok {
			t.Fatalf("待处理 › 失败下载 must NOT stack %q above/below downloads", hiddenOther)
		}
	}
	if _, ok := tt.Find("待处理下载卡片：t_pause_user"); ok {
		t.Fatal("user-paused task must NOT appear in 待处理")
	}
	if !tt.HasText("因网络中断暂停，可继续下载") {
		t.Fatal("error-paused task should explain pause reason")
	}

	// Click inline remove on failed task inside 待处理 › 失败下载 -> shows inline confirm.
	if err := tt.Click("移除任务：t_fail"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if _, ok := tt.Find("确认移除任务：t_fail"); !ok {
		t.Fatal("expected inline remove confirm for failed task in 待处理")
	}
	if err := tt.Click("取消移除任务：t_fail"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()

	// Switch to 内容冲突 sub-tab: shows only conflicts group (hides downloads & incidents).
	if err := tt.Click("待处理子标签：内容冲突"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabConflicts {
		t.Fatalf("after clicking 内容冲突 tab, active tab = %q, want %q", got, TasksAttentionTabConflicts)
	}
	for _, wantLabel := range []string{"待处理分节：内容冲突", "内容冲突卡片：c_bili"} {
		if _, ok := tt.Find(wantLabel); !ok {
			t.Fatalf("待处理 › 内容冲突 missing %q", wantLabel)
		}
	}
	for _, hiddenOther := range []string{"待处理分节：失败下载", "待处理分节：录制异常"} {
		if _, ok := tt.Find(hiddenOther); ok {
			t.Fatalf("待处理 › 内容冲突 must NOT render %q", hiddenOther)
		}
	}

	// Switch to 录制异常 sub-tab: shows recent 7-day incidents only (excludes >7d).
	if err := tt.Click("待处理子标签：录制异常"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabIncidents {
		t.Fatalf("after clicking 录制异常 tab, active tab = %q, want %q", got, TasksAttentionTabIncidents)
	}
	for _, wantLabel := range []string{
		"待处理分节：录制异常",
		"录制异常场次：bilibili:live:9201",
		"录制异常场次：" + endedLive.ItemKey,
	} {
		if _, ok := tt.Find(wantLabel); !ok {
			t.Fatalf("待处理 › 录制异常 missing %q", wantLabel)
		}
	}
	if tt.HasText("超期录制异常") {
		t.Fatal(">7d recording incident must NOT appear in 待处理")
	}

	// Clicking ended incident session header opens /library/item, and Back returns cleanly to 待处理 › 录制异常!
	if err := tt.Click("点击打开异常录像：" + endedLive.ItemKey); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.CurrentRoute != RouteLibraryItem {
		t.Fatalf("expected click on ended incident session to open /library/item, got %q", app.CurrentRoute)
	}
	if err := tt.Click("返回"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.CurrentRoute != RouteTasks || app.effectiveTasksSection() != TasksSectionAttention || app.effectiveTasksAttentionTab() != TasksAttentionTabIncidents {
		t.Fatalf("expected Back from /library/item to return to Tasks attention/incidents, got route=%q sec=%q tab=%q", app.CurrentRoute, app.effectiveTasksSection(), app.effectiveTasksAttentionTab())
	}

	// Clicking "查看正在录制" on active incident session jumps to "直播".
	if err := tt.Click("查看异常正在录制：bilibili:live:9201"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if app.effectiveTasksSection() != TasksSectionLive {
		t.Fatalf("expected 查看正在录制 to jump to live, got %q", app.effectiveTasksSection())
	}

	// selectTasksTransfers routes cleanly to "记录" ("records").
	app.selectTasksTransfers()
	app.Transfer.Jobs = []service.TransferJob{
		{ID: "tr_run", Kind: "import", Status: service.TransferRunning, Source: `D:\import\a`},
		{ID: "tr_done", Kind: "export", Status: service.TransferDone, Target: `D:\export\b`},
	}
	tt.Frame()
	if app.effectiveTasksSection() != TasksSectionRecords {
		t.Fatalf("selectTasksTransfers() sec = %q, want records", app.effectiveTasksSection())
	}
	if _, ok := tt.Find("导入导出任务：tr_run"); !ok {
		t.Fatal("expected transfer job card in 记录 section")
	}

	// Verify 1280 / 1000 / 720 zero horizontal overflow across all 4 sections.
	for _, sec := range []string{TasksSectionActive, TasksSectionLive, TasksSectionAttention, TasksSectionRecords} {
		app.TasksSection = sec
		for _, w := range []int{1280, 1000, 720} {
			tw := ui.NewTester(app.View, w, 860)
			tw.Frame()
			if w < 1000 {
				for _, seg := range []string{"任务分段：进行中", "任务分段：直播", "任务分段：待处理", "任务分段：记录"} {
					r, ok := tw.Find(seg)
					if !ok {
						t.Fatalf("sec=%s width=%d missing %q", sec, w, seg)
					}
					if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
						t.Fatalf("sec=%s width=%d %q overflowed: %+v", sec, w, seg, r)
					}
				}
			} else {
				for _, item := range []string{"任务侧栏：进行中", "任务侧栏：直播", "任务侧栏：待处理", "任务侧栏：记录"} {
					r, ok := tw.Find(item)
					if !ok {
						t.Fatalf("sec=%s width=%d missing %q", sec, w, item)
					}
					if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
						t.Fatalf("sec=%s width=%d %q overflowed: %+v", sec, w, item, r)
					}
				}
			}
			center, ok := tw.Find("中栏内容")
			if !ok || center.X < -0.5 || center.X+center.W > float32(w)+0.5 {
				t.Fatalf("sec=%s width=%d center column overflowed: ok=%v rect=%+v", sec, w, ok, center)
			}
		}
	}
}

func TestSubscriptionsSidebarAndNarrowCheckPlanNavigation(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()
	sub, err := app.backend.CreateSubscription("测试订阅", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "6001", Name: "检查计划测试UP"},
	}, subscription.SubRules{ScheduledCheck: true})
	if err != nil {
		t.Fatal(err)
	}
	app.RefreshData()

	// 1280px sidebar: 全部订阅 -> 全部账号 -> 检查计划 -> 订阅详情 (mutually exclusive).
	app.Navigate(RouteSubscriptions)
	tt := ui.NewTester(app.View, 1280, 860)
	tt.Frame()
	for _, lbl := range []string{"订阅侧栏：全部订阅", "订阅侧栏：全部账号", "订阅侧栏：检查计划"} {
		if _, ok := tt.Find(lbl); !ok {
			t.Fatalf("missing Subscriptions sidebar item %q", lbl)
		}
	}
	if err := tt.Click("订阅侧栏：检查计划"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !app.SubChecksOpen || app.SubAccountsOpen || app.SubDetailOpen {
		t.Fatalf("expected only SubChecksOpen=true, got checks=%v accounts=%v detail=%v", app.SubChecksOpen, app.SubAccountsOpen, app.SubDetailOpen)
	}
	if app.routeTitle() != "检查计划" {
		t.Fatalf("routeTitle() = %q, want 检查计划", app.routeTitle())
	}
	if _, ok := tt.Find("检查计划行 bilibili:6001"); !ok {
		t.Fatal("expected check plan row for subscribed account")
	}

	// Clicking a subscription in sidebar clears SubChecksOpen and opens detail.
	if err := tt.Click("订阅侧栏：" + sub.ID); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !app.SubDetailOpen || app.SubChecksOpen || app.SubAccountsOpen {
		t.Fatalf("expected only SubDetailOpen=true, got detail=%v checks=%v accounts=%v", app.SubDetailOpen, app.SubChecksOpen, app.SubAccountsOpen)
	}

	// Narrow 720px switcher moves cleanly between 全部订阅 / 全部账号 / 检查计划 with zero overflow.
	app.SubDetailOpen = false
	narrow := ui.NewTester(app.View, 720, 860)
	narrow.Frame()
	if err := narrow.Click("订阅页检查计划"); err != nil {
		t.Fatal(err)
	}
	narrow.Frame()
	if !app.SubChecksOpen {
		t.Fatal("narrow 订阅页检查计划 click did not open Check Plan")
	}
	for _, lbl := range []string{"订阅页全部订阅", "订阅页全部账号", "订阅页检查计划", "检查计划列表"} {
		r, ok := narrow.Find(lbl)
		if !ok {
			t.Fatalf("720px Check Plan missing %q", lbl)
		}
		if r.X < -0.5 || r.X+r.W > 720.5 || r.W <= 0 || r.H <= 0 {
			t.Fatalf("720px Check Plan %q overflowed: %+v", lbl, r)
		}
	}
	if err := narrow.Click("订阅页全部账号"); err != nil {
		t.Fatal(err)
	}
	narrow.Frame()
	if !app.SubAccountsOpen || app.SubChecksOpen {
		t.Fatalf("switching narrow 全部账号 failed: accounts=%v checks=%v", app.SubAccountsOpen, app.SubChecksOpen)
	}
	if err := narrow.Click("订阅页全部订阅"); err != nil {
		t.Fatal(err)
	}
	narrow.Frame()
	if app.SubAccountsOpen || app.SubChecksOpen || app.SubDetailOpen {
		t.Fatalf("switching narrow 全部订阅 failed: detail=%v accounts=%v checks=%v", app.SubDetailOpen, app.SubAccountsOpen, app.SubChecksOpen)
	}
}

func TestTasksInProgressAndAttentionStrictMutualExclusionAndEmptyJump(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")

	localDeg := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1,
		ID:      "56000001",
		RawID:   "56000001",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "合成降级保护本地条目",
		Text:    "本地正文已保留",
		Author:  library.ItemAuthor{Site: "weibo", UID: "5001", Name: "合成博主"},
		Media:   []library.MediaFile{{Role: "image", Path: "img_01.jpg"}},
	})

	allTasks := []download.Task{
		// Non-attention tasks (belong exclusively in 进行中 › 下载任务):
		{TaskID: "dl_running", Site: "bilibili", Kind: "video", TargetID: "BV1RUN01", Title: "进行中视频", Status: "running", Progress: 0.4, TotalBytes: 4096},
		{TaskID: "dl_queued", Site: "douyin", Kind: "video", TargetID: "730101", Title: "排队中作品", Status: "queued", TotalBytes: 2048},
		{TaskID: "dl_pause_user", Site: "bilibili", Kind: "video", TargetID: "BV1USR01", Title: "用户手动暂停", Status: "paused", PauseReason: "user", Progress: 0.3},
		{TaskID: "dl_completed", Site: "x", Kind: "dynamic", TargetID: "190001", Title: "已完成帖子", Status: "completed", Progress: 1.0},
		{TaskID: "dl_canceled", Site: "weibo", Kind: "dynamic", TargetID: "560009", Title: "已取消微博", Status: "canceled"},
		// Attention tasks (belong exclusively in 待处理 › 失败 / 未完成的下载任务):
		{TaskID: "dl_pause_net", Site: "bilibili", Kind: "video", TargetID: "BV1NET01", Title: "网络中断暂停", Status: "paused", PauseReason: "network", ErrorKind: "network"},
		{TaskID: "dl_partial", Site: "weibo", Kind: "dynamic", TargetID: "560002", Title: "部分完成微博", Status: "partial", LastError: "第 2 张图片已失效"},
		{TaskID: "dl_fail_net", Site: "x", Kind: "dynamic", TargetID: "190002", Title: "网络超时失败", Status: "failed", ErrorKind: "network", LastError: "连接超时"},
		{TaskID: "dl_fail_deg", Site: "weibo", Kind: "dynamic", TargetID: localDeg.RawID, ItemKey: localDeg.ItemKey, Title: localDeg.Title, Status: "failed", ErrorKind: "degraded", LastError: "源站占位图已保护本地"},
		{TaskID: "dl_fail_conf", Site: "bilibili", Kind: "video", TargetID: "BV1CNF01", Title: "内容冲突失败", Status: "failed", ErrorKind: "conflict", LastError: "源站内容已修改"},
	}

	app.Tasks = append([]download.Task(nil), allTasks...)
	app.CacheQueue = []service.CacheQueueTask{
		{ID: "cq_active_1", Site: "x", User: "9001", UserName: "合成创作者", List: "posts", ListLabel: "帖子", Status: service.CacheQueueWaiting},
	}

	// 1. Mathematical partition check: intersection = empty, union = len(app.Tasks).
	activeList := app.activeDownloadTasks()
	attentionList := app.retryableDownloadTasks()
	seen := make(map[string]bool, len(allTasks))
	for _, tk := range activeList {
		seen[tk.TaskID] = true
	}
	for _, tk := range attentionList {
		if seen[tk.TaskID] {
			t.Fatalf("task %q appeared in BOTH activeDownloadTasks and retryableDownloadTasks", tk.TaskID)
		}
		seen[tk.TaskID] = true
	}
	if len(seen) != len(allTasks) || len(activeList) != 5 || len(attentionList) != 5 {
		t.Fatalf("partition mismatch: active=%d attention=%d union=%d total=%d", len(activeList), len(attentionList), len(seen), len(allTasks))
	}

	// Badge counts stay strictly DEC-072 & DEC-081 compliant.
	if got := app.activeWorkCount(); got != 2 {
		t.Fatalf("activeWorkCount() = %d, want 2 (running + queued only)", got)
	}
	if got := app.activeTasksSectionCount(); got != 3 {
		t.Fatalf("activeTasksSectionCount() = %d, want 3 (2 active downloads + 1 unfinished queue)", got)
	}
	if got := app.attentionItemCount(); got != 5 {
		t.Fatalf("attentionItemCount() = %d, want 5 (all IsAttentionTask downloads)", got)
	}

	// 2. Render 进行中 › 下载任务: only non-attention cards + 清除已结束（2）, zero attention cards/buttons.
	app.Navigate(RouteTasks)
	app.selectTasksDownloads()
	tt := ui.NewTester(app.View, 1280, 1600)
	tt.Frame()

	for _, id := range []string{"dl_running", "dl_queued", "dl_pause_user", "dl_completed", "dl_canceled"} {
		if _, ok := tt.Find("展开任务详情：" + id); !ok {
			t.Fatalf("进行中 › 下载任务 missing non-attention task %q", id)
		}
	}
	for _, id := range []string{"dl_pause_net", "dl_partial", "dl_fail_net", "dl_fail_deg", "dl_fail_conf"} {
		if _, ok := tt.Find("展开任务详情：" + id); ok {
			t.Fatalf("进行中 › 下载任务 leaked attention task %q", id)
		}
	}
	if !tt.HasText("清除已结束（2）") {
		t.Fatal("进行中 › 下载任务 missing 清除已结束（2）")
	}
	for _, dupBtn := range []string{"批量重试失败或已暂停的任务", "待处理：批量重试", "下载任务：全部保留本地"} {
		if _, ok := tt.Find(dupBtn); ok {
			t.Fatalf("进行中 › 下载任务 must NOT show %q", dupBtn)
		}
	}

	// 3. Render 待处理: only attention cards + 全部保留本地（1） + 批量重试（3）, zero non-attention cards.
	app.selectTasksAttention()
	tt.Frame()

	for _, id := range []string{"dl_pause_net", "dl_partial", "dl_fail_net", "dl_fail_deg", "dl_fail_conf"} {
		if _, ok := tt.Find("待处理下载卡片：" + id); !ok {
			t.Fatalf("待处理 missing attention task %q", id)
		}
	}
	for _, id := range []string{"dl_running", "dl_queued", "dl_pause_user", "dl_completed", "dl_canceled"} {
		if _, ok := tt.Find("待处理下载卡片：" + id); ok {
			t.Fatalf("待处理 leaked non-attention task %q", id)
		}
	}
	if !tt.HasText("全部保留本地（1）") || !tt.HasText("批量重试（3）") {
		t.Fatal("待处理 missing expected 全部保留本地（1） / 批量重试（3） toolbar counts")
	}

	// 4. Empty 进行中 › 下载任务 while attention tasks exist: shows calm redirect + jump button, zero overflow at 720/1000/1280.
	app.Tasks = append([]download.Task(nil), allTasks[5:]...)
	app.selectTasksDownloads()
	for _, w := range []int{720, 1000, 1280} {
		tw := ui.NewTester(app.View, w, 860)
		tw.Frame()
		if !tw.HasText("当前没有进行中的下载任务") || !tw.HasText("另有 5 个失败或未完成的下载任务等待处理") {
			t.Fatalf("width=%d missing empty-state attention redirect copy", w)
		}
		if _, ok := tw.Find("清除已结束的任务"); ok {
			t.Fatalf("width=%d must not show 清除已结束 when no finished downloads exist", w)
		}
		for _, lbl := range []string{"下载任务空状态", "下载空态跳转待处理", "下载空态跳转缓存队列"} {
			r, ok := tw.Find(lbl)
			if !ok {
				t.Fatalf("width=%d missing %q", w, lbl)
			}
			if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
				t.Fatalf("width=%d %q overflowed viewport: rect=%+v", w, lbl, r)
			}
		}
	}
	ttJump := ui.NewTester(app.View, 1280, 860)
	ttJump.Frame()
	if err := ttJump.Click("下载空态跳转待处理"); err != nil {
		t.Fatalf("click 下载空态跳转待处理: %v", err)
	}
	ttJump.Frame()
	if app.effectiveTasksSection() != TasksSectionAttention {
		t.Fatalf("clicking 下载空态跳转待处理 landed on section %q, want %q", app.effectiveTasksSection(), TasksSectionAttention)
	}

	// 5. Completely empty state (0 tasks, 0 queues): shows standard empty copy without redirect buttons.
	app.Tasks = nil
	app.CacheQueue = nil
	app.selectTasksDownloads()
	ttJump.Frame()
	if !ttJump.HasText("当前没有缓存任务") {
		t.Fatal("expected 当前没有缓存任务 when both tasks and cache queues are empty")
	}
	if _, ok := ttJump.Find("下载空态跳转待处理"); ok {
		t.Fatal("must not show 下载空态跳转待处理 when attentionDL == 0")
	}
}

func TestTasksAttentionCategorySubTabsAutoLandingScrollIsolationAndEmptyJumps(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")
	saved := seedSyntheticLocalConflictItem(t, rawBackend)

	now := time.Now().UTC()
	recentStart := now.Add(-1 * time.Hour).Format(time.RFC3339)

	stub := &conflictsBackendStub{
		BackendAPI: rawBackend,
		raw:        rawBackend,
		conflicts:  sampleConflictFixtures(saved.ItemKey)[:2],
	}
	app.backend = stub
	app.Navigate(RouteTasks)

	// 1. Legacy TasksSection keys ("conflicts" / "incidents") resolve directly to their sub-tabs.
	app.TasksSection = "conflicts"
	app.TasksAttentionTab = TasksAttentionTabDownloads
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabConflicts {
		t.Fatalf("legacy TasksSection=conflicts resolved tab %q, want %q", got, TasksAttentionTabConflicts)
	}
	app.TasksSection = "incidents"
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabIncidents {
		t.Fatalf("legacy TasksSection=incidents resolved tab %q, want %q", got, TasksAttentionTabIncidents)
	}
	app.TasksSection = TasksSectionAttention
	app.TasksAttentionTab = ""

	// 2. Auto-landing priority:
	// (a) Only conflicts -> lands on conflicts;
	app.Tasks = nil
	app.LiveRooms = nil
	app.selectTasksAttention()
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabConflicts {
		t.Fatalf("conflicts-only selectTasksAttention() = %q, want %q", got, TasksAttentionTabConflicts)
	}
	// (b) Only incidents -> clears empty conflicts tab and lands on incidents;
	stub.conflicts = nil
	app.LiveRooms = []live.RoomState{{
		RoomID:     9301,
		UID:        20301,
		Uname:      "合成异常主播",
		Title:      "异常测试直播",
		LiveStatus: 1,
		Recording:  true,
		Incidents:  []library.LiveIncident{{Kind: library.LiveIncidentReconnect, At: recentStart, DurationSec: 8, Count: 1}},
	}}
	app.selectTasksAttention()
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabIncidents {
		t.Fatalf("incidents-only selectTasksAttention() = %q, want %q", got, TasksAttentionTabIncidents)
	}
	// (c) All 3 populated -> fresh auto-landing picks downloads first;
	stub.conflicts = sampleConflictFixtures(saved.ItemKey)[:2]
	app.Tasks = []download.Task{
		{TaskID: "att_dl_1", Site: "bilibili", Kind: "video", TargetID: "BV1ATT1", Title: "失败下载卡片", Status: "failed", ErrorKind: "network", LastError: "超时"},
	}
	app.TasksAttentionTab = ""
	app.selectTasksAttention()
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabDownloads {
		t.Fatalf("all-3 selectTasksAttention() = %q, want %q", got, TasksAttentionTabDownloads)
	}

	// 3. Independent per-tab ScrollState & clearing inline confirmations on sub-tab switch:
	// render 内容冲突 in a short viewport so the conflict list genuinely overflows ->
	// scroll 内容冲突 -> switch to 失败下载 (Y=0) -> switch back to 内容冲突 (Y preserved).
	app.selectTasksAttentionTab(TasksAttentionTabConflicts)
	app.ConflictReplaceConfirmID = "c_bili"
	tScroll := ui.NewTester(app.View, 1280, 360)
	tScroll.Frame()
	app.attentionConflictsScroll.Y = 120
	tScroll.Frame()
	if app.attentionConflictsScroll.Y < 80 {
		t.Fatalf("expected 内容冲突 scroll container to remain scrolled in 360px viewport, got Y=%v", app.attentionConflictsScroll.Y)
	}
	savedConflictY := app.attentionConflictsScroll.Y
	app.selectTasksAttentionTab(TasksAttentionTabDownloads)
	if app.ConflictReplaceConfirmID != "" {
		t.Fatalf("switching attention sub-tab did not clear ConflictReplaceConfirmID: got %q", app.ConflictReplaceConfirmID)
	}
	app.TaskRemoveConfirmID = "att_dl_1"
	tScroll.Frame()
	if app.attentionDownloadsScroll.Y != 0 {
		t.Fatalf("downloads scroll polluted by conflicts scroll: got %v, want 0", app.attentionDownloadsScroll.Y)
	}
	app.selectTasksAttentionTab(TasksAttentionTabConflicts)
	if app.TaskRemoveConfirmID != "" {
		t.Fatalf("switching attention sub-tab did not clear TaskRemoveConfirmID: got %q", app.TaskRemoveConfirmID)
	}
	tScroll.Frame()
	if app.attentionConflictsScroll.Y != savedConflictY {
		t.Fatalf("conflicts scroll lost after round-trip to downloads: got %v, want %v", app.attentionConflictsScroll.Y, savedConflictY)
	}
	app.selectTasksAttentionTab(TasksAttentionTabDownloads)
	tt := ui.NewTester(app.View, 1280, 900)
	tt.Frame()

	// 3b. openConflictForTask fallback behavior:
	// - When other conflicts exist, unmatched conflict task switches to 内容冲突 and notifies.
	// - When no conflicts exist, unmatched conflict task stays on 失败下载 so user can immediately click 移除.
	unmatchedConflictTask := download.Task{
		TaskID: "att_conf_miss", Site: "x", Kind: "dynamic", TargetID: "999999999",
		ItemKey: "x:dynamic:999999999", Title: "孤儿冲突任务", Status: "failed", ErrorKind: "conflict",
	}
	app.Tasks = []download.Task{unmatchedConflictTask}
	app.CacheConflicts = append([]service.CacheConflictDTO(nil), stub.conflicts...)
	app.openConflictForTask(unmatchedConflictTask)
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabConflicts {
		t.Fatalf("openConflictForTask with other conflicts landed on %q, want %q", got, TasksAttentionTabConflicts)
	}
	if !strings.Contains(app.BannerInfo, "已切换到「内容冲突」") {
		t.Fatalf("expected switch-to-conflicts notice, got %q", app.BannerInfo)
	}
	app.selectTasksAttentionTab(TasksAttentionTabDownloads)
	stub.conflicts = nil
	app.CacheConflicts = nil
	app.BannerInfo = ""
	app.openConflictForTask(unmatchedConflictTask)
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabDownloads {
		t.Fatalf("openConflictForTask with zero conflicts jumped away from 失败下载 to %q", got)
	}
	if !strings.Contains(app.BannerInfo, "可移除该失败记录") {
		t.Fatalf("expected removable hint notice, got %q", app.BannerInfo)
	}
	stub.conflicts = sampleConflictFixtures(saved.ItemKey)[:2]
	app.CacheConflicts = append([]service.CacheConflictDTO(nil), stub.conflicts...)
	app.Tasks = []download.Task{
		{TaskID: "att_dl_1", Site: "bilibili", Kind: "video", TargetID: "BV1ATT1", Title: "失败下载卡片", Status: "failed", ErrorKind: "network", LastError: "超时"},
	}

	// 4. Clearing the last failed download while on 失败下载 stays calmly on 失败下载
	// and displays per-tab empty state with quick-jump pills to 内容冲突 & 录制异常.
	app.Tasks = nil
	tt.Frame()
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabDownloads {
		t.Fatalf("clearing downloads unexpectedly jumped tab to %q", got)
	}
	if _, ok := tt.Find("待处理分类空状态"); !ok || !tt.HasText("当前没有失败或未完成的下载任务") {
		t.Fatal("expected per-tab empty state on 失败下载 when other attention categories still have items")
	}
	if !tt.HasText("另有 2 项内容冲突、1 场近期录制异常 等待处理") {
		t.Fatal("missing remaining attention summary in per-tab empty state")
	}
	if err := tt.Click("待处理空态跳转：内容冲突"); err != nil {
		t.Fatalf("click quick jump to 内容冲突: %v", err)
	}
	tt.Frame()
	if got := app.effectiveTasksAttentionTab(); got != TasksAttentionTabConflicts {
		t.Fatalf("after clicking 待处理空态跳转：内容冲突, tab = %q, want %q", got, TasksAttentionTabConflicts)
	}
	if _, ok := tt.Find("内容冲突卡片：c_bili"); !ok {
		t.Fatal("expected 内容冲突 cards after quick jump")
	}

	// 5. Empty 进行中 › 下载任务 jump button ALWAYS lands directly on 失败下载 even if user was last on 内容冲突.
	app.Tasks = []download.Task{
		{TaskID: "att_dl_2", Site: "x", Kind: "dynamic", TargetID: "190002", Title: "失败X帖子", Status: "failed", ErrorKind: "network", LastError: "超时"},
	}
	app.selectTasksDownloads()
	tt.Frame()
	if err := tt.Click("下载空态跳转待处理"); err != nil {
		t.Fatalf("click 下载空态跳转待处理: %v", err)
	}
	tt.Frame()
	if app.effectiveTasksSection() != TasksSectionAttention || app.effectiveTasksAttentionTab() != TasksAttentionTabDownloads {
		t.Fatalf("下载空态跳转待处理 landed on sec=%q tab=%q, want attention/downloads", app.effectiveTasksSection(), app.effectiveTasksAttentionTab())
	}

	// 6. Zero horizontal overflow at 720 / 1000 / 1280 across all 3 sub-tabs AND per-tab empty state.
	for _, tab := range []string{TasksAttentionTabDownloads, TasksAttentionTabConflicts, TasksAttentionTabIncidents} {
		app.selectTasksAttentionTab(tab)
		for _, w := range []int{720, 1000, 1280} {
			tw := ui.NewTester(app.View, w, 860)
			tw.Frame()
			for _, lbl := range []string{"待处理子标签栏", "待处理子标签：失败下载", "待处理子标签：内容冲突", "待处理子标签：录制异常"} {
				r, ok := tw.Find(lbl)
				if !ok {
					t.Fatalf("tab=%s width=%d missing %q", tab, w, lbl)
				}
				if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
					t.Fatalf("tab=%s width=%d %q overflowed viewport: rect=%+v", tab, w, lbl, r)
				}
			}
		}
	}
	// Per-tab empty state at 720px: quick-jump pills must not overflow.
	app.Tasks = nil
	app.selectTasksAttentionTab(TasksAttentionTabDownloads)
	tw720 := ui.NewTester(app.View, 720, 860)
	tw720.Frame()
	for _, lbl := range []string{"待处理分类空状态", "待处理空态跳转：内容冲突", "待处理空态跳转：录制异常"} {
		r, ok := tw720.Find(lbl)
		if !ok {
			t.Fatalf("720px per-tab empty state missing %q", lbl)
		}
		if r.X < -0.5 || r.X+r.W > 720.5 || r.W <= 0 || r.H <= 0 {
			t.Fatalf("720px per-tab empty state %q overflowed viewport: rect=%+v", lbl, r)
		}
	}
}
