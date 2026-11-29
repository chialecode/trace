package tasks

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/cmd/trace-mobile/internal/theme"
	"github.com/chialecode/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
)

func TestManualHandlingClientEndpointsProtocolV1(t *testing.T) {
	var (
		mu       sync.Mutex
		requests []string
		protos   []string
	)

	cli, cleanup := startFakeCompanionServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		protos = append(protos, r.Header.Get(companionapi.HeaderProtocol))
		mu.Unlock()

		switch r.URL.Path {
		case companionapi.DownloadTaskActionPath("t-deg", companionapi.TaskActionKeepLocal):
			_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true})
		case companionapi.DownloadTaskActionPath("t-part", companionapi.TaskActionAcceptPartial):
			_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true})
		case companionapi.DownloadTaskActionPath("t-exc", companionapi.TaskActionExclude):
			_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true})
		case companionapi.PathTasksDownloadsKeepLocalDegraded:
			_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true, Count: 3})
		default:
			http.NotFound(w, r)
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Guard nil client & empty ID.
	if _, err := KeepLocalTask(ctx, nil, "t-deg"); err == nil {
		t.Fatal("expected error for nil client")
	}
	if _, err := KeepLocalAllDegradedTasks(ctx, nil); err == nil {
		t.Fatal("expected error for nil client on batch keep-local-degraded")
	}
	if _, err := AcceptPartialTask(ctx, cli, "   "); err == nil {
		t.Fatal("expected error for empty taskID")
	}

	r1, err := KeepLocalTask(ctx, cli, "t-deg")
	if err != nil || !r1.OK {
		t.Fatalf("KeepLocalTask failed: resp=%+v err=%v", r1, err)
	}
	r2, err := AcceptPartialTask(ctx, cli, "t-part")
	if err != nil || !r2.OK {
		t.Fatalf("AcceptPartialTask failed: resp=%+v err=%v", r2, err)
	}
	r3, err := ExcludeTask(ctx, cli, "t-exc")
	if err != nil || !r3.OK {
		t.Fatalf("ExcludeTask failed: resp=%+v err=%v", r3, err)
	}
	r4, err := KeepLocalAllDegradedTasks(ctx, cli)
	if err != nil || !r4.OK || r4.Count != 3 {
		t.Fatalf("KeepLocalAllDegradedTasks failed: resp=%+v err=%v", r4, err)
	}

	wantReqs := []string{
		"POST /api/v1/tasks/downloads/t-deg/keep-local",
		"POST /api/v1/tasks/downloads/t-part/accept-partial",
		"POST /api/v1/tasks/downloads/t-exc/exclude",
		"POST /api/v1/tasks/downloads/keep-local-degraded",
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != len(wantReqs) {
		t.Fatalf("requests = %v, want %v", requests, wantReqs)
	}
	for i, want := range wantReqs {
		if requests[i] != want {
			t.Fatalf("request[%d] = %q, want %q", i, requests[i], want)
		}
		if protos[i] != companionapi.ProtocolVersion {
			t.Fatalf("protocol header[%d] = %q, want %q", i, protos[i], companionapi.ProtocolVersion)
		}
	}
}

func TestPendingDownloadsManualHandlingDegradedPartialUncachedAndDetail(t *testing.T) {
	downloads := []companionapi.DownloadTaskDTO{
		{
			TaskID:          "dl-deg-1",
			Site:            "weibo",
			Kind:            "dynamic",
			TargetID:        "5000000000000001",
			ItemKey:         "weibo:dynamic:5000000000000001",
			Title:           "源站已失效但本地有图的微博",
			Status:          "failed",
			ErrorKind:       "degraded",
			ErrorMessage:    "源站返回失效占位图，已保留本地缓存",
			HasLocalItem:    true,
			BytesDownloaded: 0,
			TotalBytes:      0,
			Progress:        0,
		},
		{
			TaskID:          "dl-deg-2",
			Site:            "bilibili",
			Kind:            "video",
			TargetID:        "BV1DEGRADED2",
			ItemKey:         "bilibili:video:BV1DEGRADED2",
			Title:           "源站清晰度降级的视频",
			Status:          "failed",
			ErrorKind:       "degraded",
			ErrorMessage:    "源站当前档位低于本地已缓存版本，已保留本地",
			HasLocalItem:    true,
			BytesDownloaded: 0,
			TotalBytes:      0,
			Progress:        0,
		},
		{
			TaskID:          "dl-partial-1",
			Site:            "weibo",
			Kind:            "dynamic",
			TargetID:        "5000000000000002",
			ItemKey:         "weibo:dynamic:5000000000000002",
			Title:           "部分实况图片失效的合成微博",
			Status:          "partial",
			ErrorMessage:    "第 02 张图片已在源站失效 等 2 项未完成",
			HasLocalItem:    true,
			MissingCount:    2,
			BytesDownloaded: 3 << 20,
			TotalBytes:      4 << 20,
			Progress:        0.75,
		},
		{
			TaskID:          "dl-uncached-1",
			Site:            "x",
			Kind:            "dynamic",
			TargetID:        "1900000000000000001",
			Title:           "从未落盘且已失效的合成帖子",
			Status:          "failed",
			ErrorKind:       "unavailable",
			ErrorMessage:    "内容不可见或已删除",
			HasLocalItem:    false,
			BytesDownloaded: 0,
			TotalBytes:      0,
			Progress:        0,
		},
		{
			TaskID:       "dl-conflict-1",
			Site:         "bilibili",
			Kind:         "video",
			TargetID:     "BV1CONFLICT1",
			ItemKey:      "bilibili:video:BV1CONFLICT1",
			Title:        "分P变更冲突的视频",
			Status:       "failed",
			ErrorKind:    "conflict",
			ErrorMessage: "检测到源站内容与本地版本不一致",
			HasLocalItem: true,
		},
	}

	partialDetail := companionapi.DownloadTaskDetailResponse{
		Task: downloads[2],
		Files: []companionapi.DownloadTaskFileDTO{
			{Role: "image", Path: "images/01.jpg", Status: "completed", DownloadedBytes: 2 << 20, TotalBytes: 2 << 20},
			{Role: "image_nowm", Path: "images/01_nowm.jpg", Status: "completed", DownloadedBytes: 1 << 20, TotalBytes: 1 << 20},
			{Role: "motion", Path: "images/02_live.mp4", Status: "failed", DownloadedBytes: 0, TotalBytes: 0, Error: "第 02 张实况片段下载失败 (unavailable)"},
		},
		Missing: []companionapi.MissingItemDTO{
			{Item: "images/02.jpg", Reason: "图片已在源站失效"},
			{Item: "images/02_live.mp4", Reason: "第 02 张实况片段下载失败 (unavailable)"},
		},
	}

	var (
		mu             sync.Mutex
		actionCalls    []string
		batchKeepCalls int
	)

	cli, cleanup := startFakeCompanionServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == companionapi.PathTasksDownloads:
			_ = json.NewEncoder(w).Encode(companionapi.DownloadTasksResponse{Items: downloads})
		case r.Method == http.MethodGet && r.URL.Path == companionapi.DownloadTaskPath("dl-partial-1"):
			_ = json.NewEncoder(w).Encode(partialDetail)
		case r.Method == http.MethodPost && r.URL.Path == companionapi.PathTasksDownloadsKeepLocalDegraded:
			mu.Lock()
			batchKeepCalls++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true, Count: 2})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, companionapi.PathTasksDownloadsPrefix):
			rest := strings.TrimPrefix(r.URL.Path, companionapi.PathTasksDownloadsPrefix)
			mu.Lock()
			actionCalls = append(actionCalls, rest)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
		}
	})
	defer cleanup()

	host := newFakeHost(cli)
	pg := New()
	pg.RefreshThrottle = 20 * time.Millisecond

	notify := make(chan struct{}, 64)
	host.invalidate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	viewFn := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		pg.View(c, host)
	}
	// Start directly at 360dp narrow phone width so every pending card and banner is verified at 360dp!
	tt := ui.NewTester(viewFn, 360, 1400)
	pumpUntil := func(cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			host.drainUpdates()
			tt.Frame()
			if cond() {
				host.drainUpdates()
				tt.Frame()
				return
			}
			select {
			case <-notify:
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatalf("condition timed out; texts=%v", tt.Texts())
	}

	pg.OnConnected(host)
	pumpUntil(func() bool { return pg.downloadsLoaded })

	// Switch to 待处理 segment.
	pg.activeSeg = segPending
	tt.Frame()

	for _, want := range []string{
		"失败 / 未完成的下载任务（5）",
		"全部保留本地（2）",
		"本地缓存已保留",
		"保留本地",
		"保留已下载",
		"不再自动缓存",
		"缺失 2 项",
		"请在上方「内容冲突」",
	} {
		if !tt.HasText(want) {
			t.Fatalf("待处理 missing %q; texts=%v", want, tt.Texts())
		}
	}
	assertNoHorizontalOverflow(t, tt, 360)
	assertNoForbiddenEntries(t, tt)

	// Conflict card must NOT expose 保留本地 or 不再自动缓存.
	if _, found := tt.Find("待处理保留本地：dl-conflict-1"); found {
		t.Fatal("conflict task must not expose 保留本地 button")
	}
	if _, found := tt.Find("待处理不再自动缓存：dl-conflict-1"); found {
		t.Fatal("conflict task must not expose 不再自动缓存 button")
	}

	// 1. Batch action: 全部保留本地（2） -> POST /api/v1/tasks/downloads/keep-local-degraded.
	if err := tt.Click("全部保留本地降级任务"); err != nil {
		t.Fatalf("click 全部保留本地降级任务: %v", err)
	}
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return batchKeepCalls == 1 && pg.busyActionKey == ""
	})
	if !tt.HasText("已为 2 个降级/失效任务保留本地缓存") {
		t.Fatalf("expected batch keep-local info banner; texts=%v", tt.Texts())
	}

	// 2. Per-card degraded task: primary 保留本地 -> POST .../dl-deg-1/keep-local, retry still accessible.
	if _, found := tt.Find("待处理重试任务：dl-deg-1"); !found {
		t.Fatal("degraded task must keep 重试 accessible")
	}
	if _, found := tt.Find("待处理移除任务：dl-deg-1"); !found {
		t.Fatal("degraded task must keep 移除 accessible")
	}
	if err := tt.Click("待处理保留本地：dl-deg-1"); err != nil {
		t.Fatalf("click 待处理保留本地：dl-deg-1: %v", err)
	}
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return containsStr(actionCalls, "dl-deg-1/keep-local") && pg.busyActionKey == ""
	})

	// 3. Per-card partial task: 保留已下载 MUST show inline confirmation first before calling accept-partial!
	if err := tt.Click("待处理保留已下载：dl-partial-1"); err != nil {
		t.Fatalf("click 待处理保留已下载：dl-partial-1: %v", err)
	}
	tt.Frame()
	if !tt.HasText("确认保留当前已下载内容") || !tt.HasText("忽略 2 项缺失附件") {
		t.Fatalf("expected inline confirmation for accept-partial; texts=%v", tt.Texts())
	}
	assertNoHorizontalOverflow(t, tt, 360)
	mu.Lock()
	preAccept := containsStr(actionCalls, "dl-partial-1/accept-partial")
	mu.Unlock()
	if preAccept {
		t.Fatal("accept-partial must NOT execute before inline confirmation")
	}
	if err := tt.Click("待处理确认保留已下载：dl-partial-1"); err != nil {
		t.Fatalf("click 待处理确认保留已下载：dl-partial-1: %v", err)
	}
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return containsStr(actionCalls, "dl-partial-1/accept-partial") && pg.busyActionKey == ""
	})

	// 4. Per-card uncached failed task: 不再自动缓存 -> POST .../dl-uncached-1/exclude.
	if err := tt.Click("待处理不再自动缓存：dl-uncached-1"); err != nil {
		t.Fatalf("click 待处理不再自动缓存：dl-uncached-1: %v", err)
	}
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return containsStr(actionCalls, "dl-uncached-1/exclude") && pg.busyActionKey == ""
	})

	// 5. Open /download/dl-partial-1 detail view from 待处理 -> verify Missing reasons & File.Error at 360dp!
	if err := tt.Click("待处理查看下载详情：dl-partial-1"); err != nil {
		t.Fatalf("open partial detail: %v", err)
	}
	pumpUntil(func() bool { return pg.detailResp != nil })
	settleAnim(tt)
	for _, want := range []string{
		"缺失项明细（2 项）",
		"images/02.jpg：图片已在源站失效",
		"images/02_live.mp4：第 02 张实况片段下载失败 (unavailable)",
		"[无水印图] images/01_nowm.jpg",
		"[实况] images/02_live.mp4",
		"失败原因：第 02 张实况片段下载失败 (unavailable)",
	} {
		if !tt.HasText(want) {
			t.Fatalf("download detail missing %q; texts=%v", want, tt.Texts())
		}
	}
	assertNoHorizontalOverflow(t, tt, 360)
	assertNoForbiddenEntries(t, tt)

	// 5b. Trigger 保留已下载 directly inside /download/dl-partial-1 -> inline confirm -> accept-partial -> navigates back to "/".
	if err := tt.Click("详情保留已下载"); err != nil {
		t.Fatalf("click 详情保留已下载: %v", err)
	}
	tt.Frame()
	if !tt.HasText("确认保留当前已下载内容") {
		t.Fatalf("expected inline confirm inside detail view; texts=%v", tt.Texts())
	}
	assertNoHorizontalOverflow(t, tt, 360)
	if err := tt.Click("详情确认保留已下载：dl-partial-1"); err != nil {
		t.Fatalf("click 详情确认保留已下载：dl-partial-1: %v", err)
	}
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return countStr(actionCalls, "dl-partial-1/accept-partial") == 2 && pg.busyActionKey == "" && host.router.Path() == "/"
	})

	// 6. Verify 进行中 ActionSheet exposes 保留本地 / 不再自动缓存 and renders zero overflow at 360dp.
	pg.activeSeg = segActive
	settleAnim(tt)
	assertNoHorizontalOverflow(t, tt, 360)
	if err := tt.Click("下载任务更多操作：dl-deg-2"); err != nil {
		t.Fatalf("open degraded action sheet: %v", err)
	}
	settleAnim(tt)
	clickLastByName(t, tt, "保留本地")
	settleAnim(tt)
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return containsStr(actionCalls, "dl-deg-2/keep-local") && pg.busyActionKey == ""
	})

	// 7. Verify 360x800, 412x915, 800x1280 layout zero overflow on 待处理 & 进行中 with all new cards.
	for _, sz := range [][2]int{{360, 800}, {412, 915}, {800, 1280}} {
		for _, seg := range []int{segActive, segPending} {
			pg.activeSeg = seg
			rTT := ui.NewTester(viewFn, sz[0], sz[1])
			settleAnim(rTT)
			assertNoHorizontalOverflow(t, rTT, sz[0])
			assertNoForbiddenEntries(t, rTT)
		}
	}
	pg.OnDisconnected()
}
