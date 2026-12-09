package ui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

type manualTaskBackendStub struct {
	service.BackendAPI

	mu               sync.Mutex
	tasks            []download.Task
	metaByKey        map[string]library.ItemMetadata
	taskDetails      map[string]download.TaskDetail
	conflicts        []service.CacheConflictDTO
	keepLocalCalls   []string
	keepAllDegCalls  int
	keepAllDegCount  int
	acceptPartCalls  []string
	excludeAutoCalls []string
	retryCalls       []string
	removeCalls      []string
	batchRetryCalls  int
	openedFolders    []string
	openedExtURLs    []string
}

func (s *manualTaskBackendStub) HasAnyLogin() bool { return true }

func (s *manualTaskBackendStub) ListDownloadTasks() ([]download.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]download.Task(nil), s.tasks...), nil
}

func (s *manualTaskBackendStub) TaskDetail(taskID string) (download.TaskDetail, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskDetails != nil {
		if d, ok := s.taskDetails[taskID]; ok {
			return d, true, nil
		}
	}
	for _, t := range s.tasks {
		if t.TaskID == taskID {
			return download.TaskDetail{Task: t, Files: t.Files, Attempts: t.Attempts}, true, nil
		}
	}
	return download.TaskDetail{}, false, nil
}

func (s *manualTaskBackendStub) GetLibraryItemMetaOnly(keyOrID string) (library.ItemMetadata, bool, error) {
	s.mu.Lock()
	if s.metaByKey != nil {
		if m, ok := s.metaByKey[keyOrID]; ok {
			s.mu.Unlock()
			return m, true, nil
		}
	}
	s.mu.Unlock()
	return s.BackendAPI.GetLibraryItemMetaOnly(keyOrID)
}

func (s *manualTaskBackendStub) GetLibraryItem(keyOrID string) (library.ItemMetadata, bool, error) {
	s.mu.Lock()
	if s.metaByKey != nil {
		if m, ok := s.metaByKey[keyOrID]; ok {
			s.mu.Unlock()
			return m, true, nil
		}
	}
	s.mu.Unlock()
	return s.BackendAPI.GetLibraryItem(keyOrID)
}

func (s *manualTaskBackendStub) ListCacheConflicts() ([]service.CacheConflictDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]service.CacheConflictDTO(nil), s.conflicts...), nil
}

func (s *manualTaskBackendStub) PendingCacheConflictCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.conflicts)
}

func (s *manualTaskBackendStub) KeepLocalAndDismissTask(taskID string) error {
	s.mu.Lock()
	s.keepLocalCalls = append(s.keepLocalCalls, taskID)
	s.removeLocked(taskID)
	s.mu.Unlock()
	return nil
}

func (s *manualTaskBackendStub) KeepLocalAllDegradedTasks() (int, error) {
	s.mu.Lock()
	s.keepAllDegCalls++
	var kept []download.Task
	resolved := 0
	for _, t := range s.tasks {
		if download.IsDegradedTask(t) {
			if _, ok := s.metaByKey[t.ItemKey]; ok {
				resolved++
				continue
			}
		}
		kept = append(kept, t)
	}
	s.tasks = kept
	if s.keepAllDegCount > 0 {
		resolved = s.keepAllDegCount
	}
	s.mu.Unlock()
	return resolved, nil
}

func (s *manualTaskBackendStub) AcceptPartialTask(taskID string) error {
	s.mu.Lock()
	s.acceptPartCalls = append(s.acceptPartCalls, taskID)
	s.removeLocked(taskID)
	s.mu.Unlock()
	return nil
}

func (s *manualTaskBackendStub) IgnoreTaskAndExcludeAutoCache(taskID string) error {
	s.mu.Lock()
	s.excludeAutoCalls = append(s.excludeAutoCalls, taskID)
	s.removeLocked(taskID)
	s.mu.Unlock()
	return nil
}

func (s *manualTaskBackendStub) RetryTask(taskID string) (download.Task, error) {
	s.mu.Lock()
	s.retryCalls = append(s.retryCalls, taskID)
	var out download.Task
	for i := range s.tasks {
		if s.tasks[i].TaskID == taskID {
			s.tasks[i].Status = "queued"
			out = s.tasks[i]
		}
	}
	s.mu.Unlock()
	return out, nil
}

func (s *manualTaskBackendStub) RetryAllTasks() (download.BatchRetryResult, error) {
	s.mu.Lock()
	s.batchRetryCalls++
	retried := 0
	for i := range s.tasks {
		if download.IsBatchRetryableTask(s.tasks[i]) {
			s.tasks[i].Status = "queued"
			retried++
		}
	}
	s.mu.Unlock()
	return download.BatchRetryResult{Retried: retried}, nil
}

func (s *manualTaskBackendStub) RemoveTask(taskID string) error {
	s.mu.Lock()
	s.removeCalls = append(s.removeCalls, taskID)
	s.removeLocked(taskID)
	s.mu.Unlock()
	return nil
}

func (s *manualTaskBackendStub) OpenItemFolder(itemKey string) error {
	s.mu.Lock()
	s.openedFolders = append(s.openedFolders, itemKey)
	s.mu.Unlock()
	return nil
}

func (s *manualTaskBackendStub) OpenExternalLink(rawURL string) error {
	s.mu.Lock()
	s.openedExtURLs = append(s.openedExtURLs, rawURL)
	s.mu.Unlock()
	return nil
}

func (s *manualTaskBackendStub) removeLocked(taskID string) {
	out := s.tasks[:0]
	for _, t := range s.tasks {
		if t.TaskID != taskID {
			out = append(out, t)
		}
	}
	s.tasks = out
}

func TestTasksAttentionHeaderBatchCountsAndKeepLocalAllDegraded(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	wbMeta := library.ItemMetadata{
		Version: 1,
		ItemKey: "weibo:dynamic:51000001",
		Site:    "weibo",
		Kind:    "dynamic",
		ID:      "51000001",
		RawID:   "51000001",
		Status:  "complete",
		Title:   "合成微博原图缓存",
		Text:    "合成微博本地完好正文",
		Author:  library.ItemAuthor{Site: "weibo", UID: "5001", Name: "合成博主"},
		Media:   []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	}
	biliMeta := library.ItemMetadata{
		Version: 1,
		ItemKey: "bilibili:video:BV1part0001",
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1part0001",
		RawID:   "BV1part0001",
		Status:  "partial",
		Title:   "合成部分完成视频",
		Author:  library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "合成UP"},
		Media:   []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
		Missing: []library.MissingRecord{{Item: "P02.mp4", Reason: "分P 2 暂不可用"}},
	}

	stub := &manualTaskBackendStub{
		BackendAPI: app.backend,
		metaByKey: map[string]library.ItemMetadata{
			wbMeta.ItemKey:   wbMeta,
			biliMeta.ItemKey: biliMeta,
		},
		tasks: []download.Task{
			{TaskID: "tk-deg-local", Site: "weibo", Kind: "dynamic", TargetID: "51000001", ItemKey: wbMeta.ItemKey, Title: "降级保护任务", Status: "failed", ErrorKind: "degraded", LastError: "源站返回失效占位图"},
			{TaskID: "tk-deg-orphan", Site: "weibo", Kind: "dynamic", TargetID: "51000099", ItemKey: "weibo:dynamic:51000099", Title: "无本地降级任务", Status: "failed", ErrorKind: "degraded", LastError: "源站失效"},
			{TaskID: "tk-conflict", Site: "bilibili", Kind: "video", TargetID: "BV1conf001", ItemKey: "bilibili:video:BV1conf001", Title: "冲突任务", Status: "failed", ErrorKind: "conflict", LastError: "检测到内容变更"},
			{TaskID: "tk-partial", Site: "bilibili", Kind: "video", TargetID: "BV1part0001", ItemKey: biliMeta.ItemKey, Title: "部分完成任务", Status: "partial", LastError: "等 1 项未完成"},
			{TaskID: "tk-net-fail", Site: "x", Kind: "dynamic", TargetID: "1900000001", ItemKey: "x:dynamic:1900000001", Title: "网络失败任务", Status: "failed", ErrorKind: "network", LastError: "连接超时"},
		},
	}
	app.backend = stub
	app.Tasks = append([]download.Task(nil), stub.tasks...)
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionAttention

	tt := newTestTester(app.View, 1280, 960)
	tt.Frame()

	// Total attention download tasks = 5, but batch retryable excludes both degraded and conflict -> M = 2.
	if !tt.HasText("失败 / 未完成的下载任务（5）") {
		t.Fatal("expected attention download section count 5")
	}
	if !tt.HasText("批量重试（2）") {
		t.Fatal("expected 批量重试（2） excluding degraded and conflict tasks")
	}
	// Only tk-deg-local has a local item -> K = 1.
	if !tt.HasText("全部保留本地（1）") {
		t.Fatal("expected 全部保留本地（1） for degraded tasks with local items")
	}
	// Degraded with local item shows calm badge & primary 保留本地缓存.
	if _, ok := tt.Find("任务本地已保留标记：tk-deg-local"); !ok || !tt.HasText("本地缓存已保留") {
		t.Fatal("expected calm 本地缓存已保留 badge on degraded task with local item")
	}
	if _, ok := tt.Find("保留本地缓存：tk-deg-local"); !ok {
		t.Fatal("expected primary 保留本地缓存 button on degraded task with local item")
	}
	// Orphan degraded task (no local item) must fall back to standard failed actions.
	if _, ok := tt.Find("任务本地已保留标记：tk-deg-orphan"); ok {
		t.Fatal("orphan degraded task must not show 本地缓存已保留 badge")
	}
	if _, ok := tt.Find("重试任务：tk-deg-orphan"); !ok {
		t.Fatal("orphan degraded task must fall back to standard 重试 action")
	}

	// Click 全部保留本地（1） -> invokes KeepLocalAllDegradedTasks with calm toast.
	if err := tt.Click("待处理：全部保留本地"); err != nil {
		t.Fatalf("click 全部保留本地: %v", err)
	}
	tt.Frame()
	if stub.keepAllDegCalls != 1 {
		t.Fatalf("KeepLocalAllDegradedTasks calls = %d, want 1", stub.keepAllDegCalls)
	}
	if app.BannerInfo != "已保留 1 项本地缓存并移除失败记录" {
		t.Fatalf("BannerInfo = %q, want 已保留 1 项本地缓存并移除失败记录", app.BannerInfo)
	}

	// When only conflict/degraded tasks remain (M == 0), 批量重试（0） stays disabled and clicking does not invoke RetryAllTasks.
	stub.tasks = []download.Task{
		{TaskID: "tk-deg-only", Site: "weibo", Kind: "dynamic", TargetID: "51000001", ItemKey: wbMeta.ItemKey, Title: "仅降级任务", Status: "failed", ErrorKind: "degraded", LastError: "源站占位图"},
	}
	app.Tasks = append([]download.Task(nil), stub.tasks...)
	tt.Frame()
	if !tt.HasText("批量重试（0）") {
		t.Fatal("expected 批量重试（0） when no batch-retryable tasks exist")
	}
	_ = tt.Click("待处理：批量重试")
	tt.Frame()
	if stub.batchRetryCalls != 0 {
		t.Fatalf("disabled 批量重试（0） must not call RetryAllTasks, got %d calls", stub.batchRetryCalls)
	}
}

func TestTasksManualCardActionsDetailsAndMenus(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")

	// Seed real local items so PlanDelete / GetLibraryItem / OpenLibraryItemDetail work end-to-end.
	wbItem := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1,
		ID:      "52000001",
		RawID:   "52000001",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "微博降级保护示例",
		Text:    "微博本地完好图文正文",
		URL:     "https://weibo.com/50001/52000001",
		Author:  library.ItemAuthor{Site: "weibo", UID: "50001", Name: "合成微博博主"},
		Media:   []library.MediaFile{{Role: "image", Path: "img_01.jpg"}},
	})
	partialWithMedia := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1,
		ID:      "52000002",
		RawID:   "52000002",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "partial",
		Title:   "微博部分完成含图示例",
		Text:    "保留已下载图片，缺失 2 项附件",
		URL:     "https://weibo.com/50001/52000002",
		Author:  library.ItemAuthor{Site: "weibo", UID: "50001", Name: "合成微博博主"},
		Media:   []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
		Missing: []library.MissingRecord{
			{Item: "images/03_live.mp4", Reason: "第 3 张实况片段下载失败 (unavailable)"},
			{Item: "images/09.jpg", Reason: "第 9 张图片访问受限 (forbidden)"},
		},
	})
	partialTextOnly := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1,
		ID:      "52000003",
		RawID:   "52000003",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "partial",
		Title:   "微博纯正文存根部分完成",
		Text:    "源站图片全部失效，但正文已保存",
		URL:     "https://weibo.com/50001/52000003",
		Author:  library.ItemAuthor{Site: "weibo", UID: "50001", Name: "合成微博博主"},
		Missing: []library.MissingRecord{
			{Item: "images/01.jpg", Reason: "图片已在源站失效"},
		},
	})

	conflictDTO := service.CacheConflictDTO{
		ID:            "conf_manual_1",
		ItemKey:       wbItem.ItemKey,
		Site:          "weibo",
		Kind:          "dynamic",
		TargetID:      wbItem.RawID,
		Title:         wbItem.Title,
		ReasonKind:    "media_changed",
		ReasonLabel:   "媒体替换",
		LocalSummary:  "本地已缓存 1 张原图",
		RemoteSummary: "源站已修改配图",
		State:         service.ConflictStatePending,
	}

	stub := &manualTaskBackendStub{
		BackendAPI: rawBackend,
		conflicts:  []service.CacheConflictDTO{conflictDTO},
		taskDetails: map[string]download.TaskDetail{
			"tk-partial-media": {
				Files: []download.TaskFileProgress{
					{Role: "image", Path: "images/01.jpg", Status: "completed", DownloadedBytes: 4096, TotalBytes: 4096},
					{Role: "image_nowm", Path: "images/01_nowm.jpg", Status: "completed", DownloadedBytes: 4096, TotalBytes: 4096},
					{Role: "motion", Path: "images/03_live.mp4", Status: "failed", Error: "实况片段返回 404 (unavailable)"},
					{Role: "edit_image", Path: "edits/v1_01.jpg", Status: "completed", DownloadedBytes: 2048, TotalBytes: 2048},
					{Role: "video_stream", Path: "video.m4s", Status: "completed", DownloadedBytes: 8192, TotalBytes: 8192},
					{Role: "audio_stream", Path: "audio.m4s", Status: "completed", DownloadedBytes: 1024, TotalBytes: 1024},
				},
			},
		},
		tasks: []download.Task{
			{
				TaskID:       "tk-degraded",
				Site:         "weibo",
				Kind:         "dynamic",
				TargetID:     wbItem.RawID,
				ItemKey:      wbItem.ItemKey,
				Title:        wbItem.Title,
				Status:       "failed",
				ErrorKind:    "degraded",
				LastError:    "源站返回失效占位图，已保护本地缓存",
				ErrorMessage: "源站返回失效占位图，已保护本地缓存",
			},
			{
				TaskID:          "tk-partial-media",
				Site:            "weibo",
				Kind:            "dynamic",
				TargetID:        partialWithMedia.RawID,
				ItemKey:         partialWithMedia.ItemKey,
				Title:           partialWithMedia.Title,
				Status:          "partial",
				ErrorKind:       "unavailable",
				LastError:       "实况静帧：图片已在源站失效 等 2 项未完成",
				BytesDownloaded: 4096,
				TotalBytes:      8192,
				Progress:        0.5,
			},
			{
				TaskID:    "tk-partial-text",
				Site:      "weibo",
				Kind:      "dynamic",
				TargetID:  partialTextOnly.RawID,
				ItemKey:   partialTextOnly.ItemKey,
				Title:     partialTextOnly.Title,
				Status:    "partial",
				LastError: "图片已在源站失效",
			},
			{
				TaskID:    "tk-conflict",
				Site:      "weibo",
				Kind:      "dynamic",
				TargetID:  wbItem.RawID,
				ItemKey:   wbItem.ItemKey,
				Title:     "冲突失败记录",
				Status:    "failed",
				ErrorKind: "conflict",
				LastError: "源站内容已修改，请在内容冲突中处理",
			},
			{
				TaskID:    "tk-uncached-fail",
				Site:      "x",
				Kind:      "dynamic",
				TargetID:  "1999900001",
				ItemKey:   "x:dynamic:1999900001",
				Title:     "未缓存失败帖子",
				Status:    "failed",
				ErrorKind: "not_found",
				LastError: "源站帖子已删除或受保护",
			},
		},
	}

	app.backend = stub
	app.Tasks = append([]download.Task(nil), stub.tasks...)
	app.CacheConflicts = []service.CacheConflictDTO{conflictDTO}
	app.CacheConflictPendingCount = 1
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionAttention

	tt := newTestTester(app.View, 1280, 1400)
	tt.Frame()

	// 1. Clicking thumbnail or title on degraded local task opens offline /library/item, Back returns to Tasks › 待处理.
	if err := tt.Click("查看任务本地标题：tk-degraded"); err != nil {
		t.Fatalf("click local title on degraded card: %v", err)
	}
	tt.Frame()
	if app.CurrentRoute != RouteLibraryItem || app.CurrentLibraryDetail == nil || app.CurrentLibraryDetail.ItemKey != wbItem.ItemKey {
		t.Fatalf("expected offline /library/item for %q, got route=%q detail=%+v", wbItem.ItemKey, app.CurrentRoute, app.CurrentLibraryDetail)
	}
	if err := tt.Click("返回"); err != nil {
		t.Fatalf("click Back from /library/item: %v", err)
	}
	tt.Frame()
	if app.CurrentRoute != RouteTasks || app.effectiveTasksSection() != TasksSectionAttention {
		t.Fatalf("expected Back to return to Tasks attention, got route=%q sec=%q", app.CurrentRoute, app.effectiveTasksSection())
	}

	// 2. Partial card: expand details reveals 缺失项明细（2 项）, file.Error, and all 5 new taskFileRoleLabel labels.
	if err := tt.Click("展开任务详情：tk-partial-media"); err != nil {
		t.Fatalf("click expand on partial card: %v", err)
	}
	tt.Frame()
	for _, want := range []string{
		"缺失项明细（2 项）",
		"第 3 张实况片段下载失败 (unavailable)",
		"第 9 张图片访问受限 (forbidden)",
		"[实况片段] images/03_live.mp4",
		"失败原因：实况片段返回 404 (unavailable)",
		"[无水印图] images/01_nowm.jpg",
		"[编辑历史图] edits/v1_01.jpg",
		"[视频流] video.m4s",
		"[音频流] audio.m4s",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expanded partial detail missing %q", want)
		}
	}
	// Collapse again to keep viewport compact for subsequent clicks.
	if err := tt.Click("展开任务详情：tk-partial-media"); err != nil {
		t.Fatalf("collapse partial card: %v", err)
	}
	tt.Frame()

	// 3. Partial with media files: click 保留已下载 -> media inline confirm copy -> confirm invokes AcceptPartialTask.
	if err := tt.Click("保留已下载：tk-partial-media"); err != nil {
		t.Fatalf("click 保留已下载 on partial media card: %v", err)
	}
	tt.Frame()
	wantMediaConfirm := "确认接受当前已下载内容？将忽略 2 项缺失附件并标记为已完成，后续全部缓存不再自动重试。已下载文件会保留。"
	if !tt.HasText(wantMediaConfirm) {
		t.Fatalf("missing media accept-partial confirm copy %q", wantMediaConfirm)
	}
	if err := tt.Click("确认保留已下载：tk-partial-media"); err != nil {
		t.Fatalf("confirm 保留已下载: %v", err)
	}
	tt.Frame()
	if len(stub.acceptPartCalls) != 1 || stub.acceptPartCalls[0] != "tk-partial-media" {
		t.Fatalf("AcceptPartialTask calls = %v, want [tk-partial-media]", stub.acceptPartCalls)
	}

	// 4. Partial text-only stub (0 media files): inline confirm uses text-only wording!
	if err := tt.Click("保留已下载：tk-partial-text"); err != nil {
		t.Fatalf("click 保留已下载 on text-only partial card: %v", err)
	}
	tt.Frame()
	wantTextConfirm := "确认保留已保存的正文与信息？将忽略 1 项缺失附件并标记为已完成，后续全部缓存不再自动重试。"
	if !tt.HasText(wantTextConfirm) {
		t.Fatalf("missing text-only accept-partial confirm copy %q", wantTextConfirm)
	}
	if err := tt.Click("取消保留已下载：tk-partial-text"); err != nil {
		t.Fatalf("cancel text-only confirm: %v", err)
	}
	tt.Frame()

	// 5. Partial ⋯ menu: verify 强制重新下载 opens DEC-079 modal & 删除本地缓存 opens PlanDelete modal.
	if err := tt.Click("任务更多：tk-partial-text"); err != nil {
		t.Fatalf("open more menu on partial card: %v", err)
	}
	tt.Frame()
	if err := tt.Click("强制重新下载"); err != nil {
		t.Fatalf("choose 强制重新下载 from partial menu: %v", err)
	}
	tt.Frame()
	if !app.ForceRecacheConfirm.Open || app.ForceRecacheConfirm.ItemKey != partialTextOnly.ItemKey {
		t.Fatalf("expected ForceRecacheConfirm open for %q, got %+v", partialTextOnly.ItemKey, app.ForceRecacheConfirm)
	}
	app.ForceRecacheConfirm.Open = false
	tt.Frame()

	if err := tt.Click("任务更多：tk-partial-text"); err != nil {
		t.Fatalf("re-open more menu on partial card: %v", err)
	}
	tt.Frame()
	if err := tt.Click("删除本地缓存"); err != nil {
		t.Fatalf("choose 删除本地缓存 from partial menu: %v", err)
	}
	tt.Frame()
	if !app.DeleteConfirm.Open || app.DeleteConfirm.Item.ItemKey != partialTextOnly.ItemKey {
		t.Fatalf("expected safe PlanDelete modal open for %q, got %+v", partialTextOnly.ItemKey, app.DeleteConfirm)
	}
	app.DeleteConfirm.Open = false
	tt.Frame()

	// 6. Conflict task card: click 查看内容冲突 opens ConflictDiff modal for matching conflict.
	if err := tt.Click("查看内容冲突：tk-conflict"); err != nil {
		t.Fatalf("click 查看内容冲突: %v", err)
	}
	tt.Frame()
	if !app.ConflictDiff.Open || app.ConflictDiff.ConflictID != conflictDTO.ID {
		t.Fatalf("expected ConflictDiff modal open for %q, got %+v", conflictDTO.ID, app.ConflictDiff)
	}
	app.closeConflictDiffModal()
	tt.Frame()

	// 7. Uncached failed card: ⋯ -> 不再自动缓存并移除 -> inline confirm -> calls IgnoreTaskAndExcludeAutoCache.
	if err := tt.Click("任务更多：tk-uncached-fail"); err != nil {
		t.Fatalf("open more menu on uncached failed card: %v", err)
	}
	tt.Frame()
	if err := tt.Click("不再自动缓存并移除"); err != nil {
		t.Fatalf("choose 不再自动缓存并移除: %v", err)
	}
	tt.Frame()
	wantExcludeConfirm := "确认不再自动缓存该条目并移除任务记录？后续定时/全部缓存将跳过此条目，手动缓存仍可恢复。"
	if !tt.HasText(wantExcludeConfirm) {
		t.Fatalf("missing exclude-auto-cache inline confirm copy %q", wantExcludeConfirm)
	}
	if err := tt.Click("确认排除自动缓存：tk-uncached-fail"); err != nil {
		t.Fatalf("confirm 不再自动缓存并移除: %v", err)
	}
	tt.Frame()
	if len(stub.excludeAutoCalls) != 1 || stub.excludeAutoCalls[0] != "tk-uncached-fail" {
		t.Fatalf("IgnoreTaskAndExcludeAutoCache calls = %v, want [tk-uncached-fail]", stub.excludeAutoCalls)
	}

	// 8. Degraded card: ⋯ menu open folder / browser works, and primary 保留本地缓存 calls KeepLocalAndDismissTask immediately.
	if err := tt.Click("任务更多：tk-degraded"); err != nil {
		t.Fatalf("open more menu on degraded card: %v", err)
	}
	tt.Frame()
	if err := tt.Click("在资源管理器中显示"); err != nil {
		t.Fatalf("choose 在资源管理器中显示: %v", err)
	}
	tt.Frame()
	if len(stub.openedFolders) != 1 || stub.openedFolders[0] != wbItem.ItemKey {
		t.Fatalf("openedFolders = %v, want [%s]", stub.openedFolders, wbItem.ItemKey)
	}

	if err := tt.Click("任务更多：tk-degraded"); err != nil {
		t.Fatalf("re-open more menu on degraded card: %v", err)
	}
	tt.Frame()
	if err := tt.Click("在浏览器中打开"); err != nil {
		t.Fatalf("choose 在浏览器中打开: %v", err)
	}
	tt.Frame()
	if len(stub.openedExtURLs) != 1 || stub.openedExtURLs[0] != wbItem.URL {
		t.Fatalf("openedExtURLs = %v, want [%s]", stub.openedExtURLs, wbItem.URL)
	}

	if err := tt.Click("保留本地缓存：tk-degraded"); err != nil {
		t.Fatalf("click 保留本地缓存 on degraded card: %v", err)
	}
	tt.Frame()
	if len(stub.keepLocalCalls) != 1 || stub.keepLocalCalls[0] != "tk-degraded" {
		t.Fatalf("KeepLocalAndDismissTask calls = %v, want [tk-degraded]", stub.keepLocalCalls)
	}
	if app.BannerInfo != "已保留本地缓存并移除失败记录" {
		t.Fatalf("BannerInfo = %q, want 已保留本地缓存并移除失败记录", app.BannerInfo)
	}
}

func TestOfflineDetailQuietIgnoredMissingAndSkipAutoRecheckNotice(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")
	cacheRoot := rawBackend.Locations().DefaultCacheDir

	// Seed a Weibo offline item with IgnoredMissing + SkipAutoRecheck.
	wbDir := filepath.Join(cacheRoot, "weibo", "5001_synth", "posts", "53000001")
	if err := os.MkdirAll(wbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbDir, "img_01.jpg"), []byte("synth-img"), 0o600); err != nil {
		t.Fatal(err)
	}
	wbSaved, err := rawBackend.LibraryStore().SaveItem(wbDir, library.ItemMetadata{
		Version:                1,
		ID:                     "53000001",
		RawID:                  "53000001",
		Site:                   "weibo",
		Kind:                   "dynamic",
		Status:                 "complete",
		Title:                  "已忽略缺失的微博离线条目",
		Text:                   "正文完整保留，部分源站失效附件已被用户手动忽略。",
		PubTs:                  1710010000,
		CachedAt:               "2026-11-29T10:00:00Z",
		Author:                 library.ItemAuthor{Site: "weibo", UID: "5001", Name: "合成微博作者"},
		Media:                  []library.MediaFile{{Role: "image", Path: "img_01.jpg"}},
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("weibo", "dynamic"),
		IgnoredMissing: []library.MissingRecord{
			{Item: "images/02_live.mp4", Reason: "第 2 张实况片段源站失效 (unavailable)"},
			{Item: "images/05.jpg", Reason: "V+ 专属原图受限 (forbidden)"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed a X offline item with SkipAutoRecheck only (kept local cache without ignored missing).
	xDir := filepath.Join(cacheRoot, "x", "9001_synth", "posts", "1900005001")
	if err := os.MkdirAll(xDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xDir, "img_01.jpg"), []byte("synth-img"), 0o600); err != nil {
		t.Fatal(err)
	}
	xSaved, err := rawBackend.LibraryStore().SaveItem(xDir, library.ItemMetadata{
		Version:                1,
		ID:                     "1900005001",
		RawID:                  "1900005001",
		Site:                   "x",
		Kind:                   "dynamic",
		Status:                 "complete",
		Title:                  "仅暂停自动补全的 X 离线条目",
		Text:                   "已保留本地完好缓存，暂停自动补全检查。",
		PubTs:                  1710010500,
		CachedAt:               "2026-11-29T10:05:00Z",
		Author:                 library.ItemAuthor{Site: "x", UID: "9001", UniqueID: "synth_x", Name: "合成X作者"},
		Media:                  []library.MediaFile{{Role: "image", Path: "img_01.jpg"}},
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("x", "dynamic"),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed version-released items (legacy version 0 < current standard):
	// (a) without IgnoredMissing -> must NOT falsely claim paused;
	// (b) with IgnoredMissing -> shows quiet pending-recheck hint without resume button.
	relCleanDir := filepath.Join(cacheRoot, "x", "9001_synth", "posts", "1900005002")
	if err := os.MkdirAll(relCleanDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relCleanDir, "img_01.jpg"), []byte("synth-img"), 0o600); err != nil {
		t.Fatal(err)
	}
	xReleasedClean, err := rawBackend.LibraryStore().SaveItem(relCleanDir, library.ItemMetadata{
		Version:                1,
		ID:                     "1900005002",
		RawID:                  "1900005002",
		Site:                   "x",
		Kind:                   "dynamic",
		Status:                 "complete",
		Title:                  "旧标准已释放的 X 离线条目",
		Text:                   "缓存标准已更新，等待自动复查一次。",
		PubTs:                  1710010600,
		CachedAt:               "2026-11-29T10:06:00Z",
		Author:                 library.ItemAuthor{Site: "x", UID: "9001", UniqueID: "synth_x", Name: "合成X作者"},
		Media:                  []library.MediaFile{{Role: "image", Path: "img_01.jpg"}},
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: 0,
	})
	if err != nil {
		t.Fatal(err)
	}
	relIgnDir := filepath.Join(cacheRoot, "weibo", "5001_synth", "posts", "53000002")
	if err := os.MkdirAll(relIgnDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(relIgnDir, "img_01.jpg"), []byte("synth-img"), 0o600); err != nil {
		t.Fatal(err)
	}
	wbReleasedIgnored, err := rawBackend.LibraryStore().SaveItem(relIgnDir, library.ItemMetadata{
		Version:                1,
		ID:                     "53000002",
		RawID:                  "53000002",
		Site:                   "weibo",
		Kind:                   "dynamic",
		Status:                 "complete",
		Title:                  "旧标准已释放且含忽略项的微博",
		Text:                   "等待新标准自动复查。",
		PubTs:                  1710010700,
		CachedAt:               "2026-11-29T10:07:00Z",
		Author:                 library.ItemAuthor{Site: "weibo", UID: "5001", Name: "合成微博作者"},
		Media:                  []library.MediaFile{{Role: "image", Path: "img_01.jpg"}},
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: 0,
		IgnoredMissing:         []library.MissingRecord{{Item: "images/03.jpg", Reason: "原图已失效"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Weibo offline /library/item shows quiet muted strip, resume button, and expands IgnoredMissing list.
	app.OpenLibraryItemDetail(wbSaved)
	tt := newTestTester(app.View, 1280, 900)
	tt.Frame()
	if _, ok := tt.Find("离线缓存忽略与自动补全提示"); !ok {
		t.Fatal("expected quiet offline cache decision strip on Weibo /library/item")
	}
	if !tt.HasText("已忽略 2 项失效/受限附件 · 已暂停自动补全") {
		t.Fatal("missing IgnoredMissing + SkipAutoRecheck headline on Weibo /library/item")
	}
	if !tt.HasText("当前缓存标准下将跳过自动补全") {
		t.Fatal("missing versioned standard-pause explanation subtitle on Weibo /library/item")
	}
	if _, ok := tt.Find("恢复自动补全：" + wbSaved.ItemKey); !ok {
		t.Fatal("missing direct 恢复自动补全 button on paused Weibo /library/item")
	}
	if err := tt.Click("展开已忽略缺失明细：" + wbSaved.ItemKey); err != nil {
		t.Fatalf("click expand ignored missing list: %v", err)
	}
	tt.Frame()
	if !tt.HasText("第 2 张实况片段源站失效 (unavailable)") || !tt.HasText("V+ 专属原图受限 (forbidden)") {
		t.Fatal("expanded IgnoredMissing list must show every ignored target and reason")
	}

	// 2. X offline /library/item with SkipAutoRecheck only shows calm retention notice + one-click resume.
	app.refreshBackfillSummary()
	if app.BackfillSummary.PausedAutoRecheckItems != 2 {
		t.Fatalf("initial PausedAutoRecheckItems = %d, want 2 (only actively paused wbSaved and xSaved)", app.BackfillSummary.PausedAutoRecheckItems)
	}
	app.OpenLibraryItemDetail(xSaved)
	tt.Frame()
	if !tt.HasText("已保留本地缓存 · 已暂停自动补全") {
		t.Fatal("missing SkipAutoRecheck-only headline on X /library/item")
	}
	if err := tt.Click("恢复自动补全：" + xSaved.ItemKey); err != nil {
		t.Fatalf("click 恢复自动补全 on X /library/item: %v", err)
	}
	tt.Frame()
	if app.CurrentLibraryDetail == nil || app.CurrentLibraryDetail.SkipAutoRecheck || app.CurrentLibraryDetail.SkipAutoRecheckVersion != 0 {
		t.Fatalf("CurrentLibraryDetail after resume = %+v, want SkipAutoRecheck=false Version=0", app.CurrentLibraryDetail)
	}
	if _, ok := tt.Find("离线缓存忽略与自动补全提示"); ok {
		t.Fatal("offline strip should disappear after resuming auto-recheck on item without IgnoredMissing")
	}
	if app.BackfillSummary.PausedAutoRecheckItems != 1 {
		t.Fatalf("BackfillSummary.PausedAutoRecheckItems after resume = %d, want 1", app.BackfillSummary.PausedAutoRecheckItems)
	}

	// 2b. Version-released items must not falsely claim paused.
	app.OpenLibraryItemDetail(xReleasedClean)
	tt.Frame()
	if _, ok := tt.Find("离线缓存忽略与自动补全提示"); ok {
		t.Fatal("version-released item without IgnoredMissing must not falsely show paused strip")
	}
	app.OpenLibraryItemDetail(wbReleasedIgnored)
	tt.Frame()
	if !tt.HasText("已忽略 1 项失效/受限附件 · 等待新标准复查") {
		t.Fatal("version-released item with IgnoredMissing should show 等待新标准复查 headline")
	}
	if _, ok := tt.Find("恢复自动补全：" + wbReleasedIgnored.ItemKey); ok {
		t.Fatal("version-released item must not show 恢复自动补全 button")
	}

	// 3. Home feed PostCard MUST stay clean (zero extra offline cache strip noise),
	//    and Library grid MUST NOT expose caching/backfill filters.
	app.RefreshData()
	app.Navigate(RouteHome)
	tt.Frame()
	if _, ok := tt.Find("离线缓存忽略与自动补全提示"); ok {
		t.Fatal("Home feed PostCard must NOT show offline cache decision strip")
	}
	app.Navigate(RouteLibrary)
	tt.Frame()
	if _, ok := tt.Find("筛选：已暂停自动补全"); ok {
		t.Fatal("Library must NOT expose 筛选：已暂停自动补全 filter")
	}

	// 4. Verify Douyin & Bilibili (video + dynamic) offline routes also render the quiet strip cleanly with zero 720px overflow.
	extraItems := []library.ItemMetadata{
		{
			Version:                1,
			ItemKey:                "douyin:video:7388009001",
			ID:                     "7388009001",
			RawID:                  "7388009001",
			Site:                   "douyin",
			Kind:                   "video",
			Status:                 "complete",
			Title:                  "抖音离线保留本地示例",
			Author:                 library.ItemAuthor{Site: "douyin", UID: "sec_synth_1", Name: "合成抖音作者"},
			SkipAutoRecheck:        true,
			SkipAutoRecheckVersion: library.SiteCacheStandardVersion("douyin", "video"),
		},
		{
			Version:                1,
			ItemKey:                "bilibili:video:BV1skip0001",
			ID:                     "BV1skip0001",
			RawID:                  "BV1skip0001",
			Site:                   "bilibili",
			Kind:                   "video",
			Status:                 "complete",
			Title:                  "B站视频离线忽略缺失示例",
			Author:                 library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "合成UP"},
			Parts:                  []library.VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4", Title: "P1", Duration: 60}},
			SkipAutoRecheck:        true,
			SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "video"),
			IgnoredMissing:         []library.MissingRecord{{Item: "P02.mp4", Reason: "分P 2 暂不可用"}},
		},
		{
			Version:                1,
			ItemKey:                "bilibili:dynamic:99000001",
			ID:                     "99000001",
			RawID:                  "99000001",
			Site:                   "bilibili",
			Kind:                   "dynamic",
			Status:                 "complete",
			Title:                  "B站动态离线保留本地示例",
			Text:                   "动态本地正文已保留",
			Author:                 library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "合成UP"},
			SkipAutoRecheck:        true,
			SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "dynamic"),
		},
	}
	stub := &manualTaskBackendStub{
		BackendAPI: rawBackend,
		metaByKey:  map[string]library.ItemMetadata{},
	}
	for _, it := range extraItems {
		stub.metaByKey[it.ItemKey] = it
	}
	app.backend = stub
	for _, it := range extraItems {
		app.OpenLibraryItemDetail(it)
		ttNarrow := newTestTester(app.View, 720, 900)
		ttNarrow.Frame()
		r, ok := ttNarrow.Find("离线缓存忽略与自动补全提示")
		if !ok {
			t.Fatalf("site=%s kind=%s offline /library/item missing quiet strip", it.Site, it.Kind)
		}
		if r.X < -0.5 || r.X+r.W > 720.5 || r.W <= 0 || r.H <= 0 {
			t.Fatalf("site=%s kind=%s offline strip overflowed 720px: %+v", it.Site, it.Kind, r)
		}
	}
}

func TestTasksCachedNonDegradedFailedCardActionsAndParseLink(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")
	localItem := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1,
		ID:      "55000001",
		RawID:   "55000001",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "已缓存但刷新失败任务",
		Text:    "本地完好内容",
		URL:     "https://weibo.com/50001/55000001",
		Author:  library.ItemAuthor{Site: "weibo", UID: "50001", Name: "合成博主"},
		Media:   []library.MediaFile{{Role: "image", Path: "img_01.jpg"}},
	})
	stub := &manualTaskBackendStub{
		BackendAPI: rawBackend,
		tasks: []download.Task{
			{
				TaskID:    "tk-cached-net-fail",
				Site:      "weibo",
				Kind:      "dynamic",
				TargetID:  localItem.RawID,
				ItemKey:   localItem.ItemKey,
				Title:     localItem.Title,
				Status:    "failed",
				ErrorKind: "network",
				LastError: "网络超时",
			},
		},
	}
	app.backend = stub
	app.Tasks = append([]download.Task(nil), stub.tasks...)
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionAttention

	tt := newTestTester(app.View, 1280, 900)
	tt.Frame()

	// Primary 重试 + secondary 保留本地缓存 (when local item exists on non-degraded failed task).
	if _, ok := tt.Find("重试任务：tk-cached-net-fail"); !ok {
		t.Fatal("expected primary 重试 button on cached non-degraded failed task")
	}
	if _, ok := tt.Find("保留本地缓存：tk-cached-net-fail"); !ok {
		t.Fatal("expected secondary 保留本地缓存 button on cached non-degraded failed task")
	}
	// Clicking ⋯ -> 仅移除任务记录 opens remove confirm.
	if err := tt.Click("任务更多：tk-cached-net-fail"); err != nil {
		t.Fatalf("open more menu: %v", err)
	}
	tt.Frame()
	if err := tt.Click("仅移除任务记录"); err != nil {
		t.Fatalf("click 仅移除任务记录: %v", err)
	}
	tt.Frame()
	if app.TaskRemoveConfirmID != "tk-cached-net-fail" {
		t.Fatalf("TaskRemoveConfirmID = %q, want tk-cached-net-fail", app.TaskRemoveConfirmID)
	}
	// Clicking 保留本地缓存 invokes KeepLocalAndDismissTask immediately.
	if err := tt.Click("保留本地缓存：tk-cached-net-fail"); err != nil {
		t.Fatalf("click 保留本地缓存: %v", err)
	}
	tt.Frame()
	if len(stub.keepLocalCalls) != 1 || stub.keepLocalCalls[0] != "tk-cached-net-fail" {
		t.Fatalf("KeepLocalAndDismissTask calls = %v, want [tk-cached-net-fail]", stub.keepLocalCalls)
	}
}

func TestTasksManualHandlingZeroOverflowAt720_1000_1280(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")

	wbItem := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1,
		ID:      "54000001",
		RawID:   "54000001",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "很长的合成微博降级标题用于验证窄窗下标题按钮与徽章不会横向溢出视图区域",
		Text:    "合成正文",
		Author:  library.ItemAuthor{Site: "weibo", UID: "5001", Name: "合成博主"},
		Media:   []library.MediaFile{{Role: "image", Path: "img_01.jpg"}},
	})
	partialItem := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1,
		ID:      "54000002",
		RawID:   "54000002",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "partial",
		Title:   "很长的合成部分完成标题用于验证窄窗下展开详情与行内确认栏不会横向溢出",
		Text:    "合成正文",
		Author:  library.ItemAuthor{Site: "weibo", UID: "5001", Name: "合成博主"},
		Media:   []library.MediaFile{{Role: "image", Path: "img_01.jpg"}},
		Missing: []library.MissingRecord{
			{Item: "images/03_live.mp4", Reason: "第 3 张实况片段源站失效 (unavailable)"},
			{Item: "images/09.jpg", Reason: "第 9 张图片访问受限 (forbidden)"},
		},
	})

	app.Tasks = []download.Task{
		{
			TaskID:    "tk_ov_deg",
			Site:      "weibo",
			Kind:      "dynamic",
			TargetID:  wbItem.RawID,
			ItemKey:   wbItem.ItemKey,
			Title:     wbItem.Title,
			Status:    "failed",
			ErrorKind: "degraded",
			LastError: "源站返回失效占位图，已保护本地缓存",
		},
		{
			TaskID:    "tk_ov_part",
			Site:      "weibo",
			Kind:      "dynamic",
			TargetID:  partialItem.RawID,
			ItemKey:   partialItem.ItemKey,
			Title:     partialItem.Title,
			Status:    "partial",
			LastError: "实况静帧：图片已在源站失效 等 2 项未完成",
			Files: []download.TaskFileProgress{
				{Role: "motion", Path: "images/03_live.mp4", Status: "failed", Error: "实况片段下载失败 (unavailable)"},
			},
		},
		{
			TaskID:    "tk_ov_fail",
			Site:      "x",
			Kind:      "dynamic",
			TargetID:  "1900009999",
			ItemKey:   "x:dynamic:1900009999",
			Title:     strings.Repeat("未缓存失败超长标题", 6),
			Status:    "failed",
			ErrorKind: "network",
			LastError: "远端连接超时",
		},
	}
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionAttention
	app.ExpandedTaskID = "tk_ov_part"
	app.TaskAcceptConfirmID = "tk_ov_part"

	checkLabels := []string{
		"待处理：全部保留本地",
		"待处理：批量重试",
		"待处理下载卡片：tk_ov_deg",
		"保留本地缓存：tk_ov_deg",
		"查看本地：tk_ov_deg",
		"任务更多：tk_ov_deg",
		"待处理下载卡片：tk_ov_part",
		"确认保留已下载栏：tk_ov_part",
		"任务缺失项明细：tk_ov_part",
		"重试任务：tk_ov_part",
		"保留已下载：tk_ov_part",
		"任务更多：tk_ov_part",
		"待处理下载卡片：tk_ov_fail",
		"重试任务：tk_ov_fail",
		"移除任务：tk_ov_fail",
		"任务更多：tk_ov_fail",
	}

	tt := newTestTester(app.View, 720, 1400)
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1400)
		for _, lbl := range checkLabels {
			r, ok := tt.Find(lbl)
			if !ok {
				t.Fatalf("width=%d missing control %q", w, lbl)
			}
			if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
				t.Fatalf("width=%d control %q overflowed viewport: rect=%+v", w, lbl, r)
			}
		}
	}

	// Leaving RouteTasks and closeAllModalsAndOverlays must clear inline task confirmations.
	app.TaskAcceptConfirmID = "tk_ov_part"
	app.TaskRemoveConfirmID = "tk_ov_fail"
	app.Navigate(RouteHome)
	if app.TaskAcceptConfirmID != "" || app.TaskRemoveConfirmID != "" {
		t.Fatalf("leaving RouteTasks left stale inline confirms: accept=%q remove=%q", app.TaskAcceptConfirmID, app.TaskRemoveConfirmID)
	}
	app.Navigate(RouteTasks)
	app.TaskAcceptConfirmID = "tk_ov_part"
	app.TaskRemoveConfirmID = "tk_ov_fail"
	app.closeAllModalsAndOverlays()
	if app.TaskAcceptConfirmID != "" || app.TaskRemoveConfirmID != "" {
		t.Fatalf("closeAllModalsAndOverlays left stale inline confirms: accept=%q remove=%q", app.TaskAcceptConfirmID, app.TaskRemoveConfirmID)
	}
}

func TestTasksDegradedBannerPrefixTrimAndExpandedQualityDiffDetails(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")
	dyItem := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1,
		ID:      "7690000010",
		RawID:   "7690000010",
		Site:    "douyin",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "合成多页实况降级展示",
		Text:    "合成多页实况降级展示",
		Author:  library.ItemAuthor{Site: "douyin", UID: "sec_synth_01", Name: "合成作者"},
		Media:   []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})

	fullErr := download.ErrRemoteDegradedRefused.Error() +
		": 第 2 页实况视频等 2 项分辨率低于本地（如 第 2 页实况视频：本地 原画 1080×1920 → 源站 720P 720×1280），已保留本地原文件\n" +
		"· 第 2 页实况视频（分辨率）：本地 原画 1080×1920 → 源站 720P 720×1280\n" +
		"· 第 4 页实况视频（分辨率）：本地 原画 1920×1080 → 源站 720P 1280×720"

	app.Tasks = []download.Task{
		{
			TaskID:       "tk_deg_diff",
			Site:         "douyin",
			Kind:         "dynamic",
			TargetID:     dyItem.RawID,
			ItemKey:      dyItem.ItemKey,
			Title:        dyItem.Title,
			Status:       "failed",
			ErrorKind:    "degraded",
			ErrorMessage: fullErr,
			LastError:    fullErr,
		},
	}
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionAttention

	tt := newTestTester(app.View, 1000, 900)
	tt.Frame()

	// Compact card banner trims boilerplate sentinel prefix and shows concrete diff summary directly.
	if tt.HasText(download.ErrRemoteDegradedRefused.Error()) {
		t.Fatalf("collapsed degraded card banner must trim redundant boilerplate prefix; texts=%v", tt.Texts())
	}
	wantBanner := "原因 [degraded]：第 2 页实况视频等 2 项分辨率低于本地（如 第 2 页实况视频：本地 原画 1080×1920 → 源站 720P 720×1280），已保留本地原文件"
	if !tt.HasText(wantBanner) {
		t.Fatalf("collapsed degraded banner missing concrete summary %q; texts=%v", wantBanner, tt.Texts())
	}

	// Click 展开详情 -> renders 任务原因详情 box with full summary + per-slot breakdown even with 0 files.
	if err := tt.Click("展开任务详情：tk_deg_diff"); err != nil {
		t.Fatalf("click 展开详情: %v", err)
	}
	tt.Frame()

	if _, ok := tt.Find("任务原因详情：tk_deg_diff"); !ok {
		t.Fatal("expanded degraded task must render 任务原因详情 box")
	}
	for _, want := range []string{
		"降级保护原因详情",
		"第 2 页实况视频等 2 项分辨率低于本地（如 第 2 页实况视频：本地 原画 1080×1920 → 源站 720P 720×1280），已保留本地原文件",
		"· 第 2 页实况视频（分辨率）：本地 原画 1080×1920 → 源站 720P 720×1280",
		"· 第 4 页实况视频（分辨率）：本地 原画 1920×1080 → 源站 720P 1280×720",
	} {
		if !tt.HasText(want) {
			t.Fatalf("expanded detail missing %q; texts=%v", want, tt.Texts())
		}
	}

	// Zero horizontal overflow at 720 / 1000 / 1280 widths while expanded.
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1000)
		r, ok := tt.Find("任务原因详情：tk_deg_diff")
		if !ok {
			t.Fatalf("width=%d missing 任务原因详情：tk_deg_diff", w)
		}
		if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
			t.Fatalf("width=%d 任务原因详情 overflowed viewport: rect=%+v", w, r)
		}
	}
}

func TestTasksDegradedFullParamsAndLegacyFallbackDisplay(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")

	var legacyPages []library.NotePageRecord
	var legacyMedia []library.MediaFile
	for i := 1; i <= 8; i++ {
		rel := fmt.Sprintf("images/%02d_live.mp4", i)
		legacyPages = append(legacyPages, library.NotePageRecord{
			Index: i, Kind: "motion", Motion: rel, Width: 1080, Height: 1920,
			VideoInfo: &library.DouyinVideoInfo{
				File: rel, Gear: "original", QualityName: "原画",
				Codec: "hevc", Width: 1080, Height: 1920, FPS: 30, Bitrate: 6_800_000,
			},
		})
		legacyMedia = append(legacyMedia, library.MediaFile{Role: "motion", Path: rel, Bytes: 2 << 20, Width: 1080, Height: 1920})
	}
	dyLegacyItem := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version:   1,
		ID:        "7690000020",
		RawID:     "7690000020",
		Site:      "douyin",
		Kind:      "dynamic",
		Status:    "complete",
		Title:     "合成旧版裸降级记录条目",
		Text:      "合成旧版裸降级记录条目",
		Author:    library.ItemAuthor{Site: "douyin", UID: "sec_synth_02", Name: "合成作者"},
		Media:     legacyMedia,
		NotePages: legacyPages,
	})
	wbAvailItem := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1,
		ID:      "5100000022",
		RawID:   "5100000022",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "合成微博占位图拦截条目",
		Text:    "合成微博占位图拦截条目",
		Author:  library.ItemAuthor{Site: "weibo", UID: "wb_synth_02", Name: "合成微博作者"},
		Media:   []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 120 << 10}},
	})

	gen4DiffErr := download.ErrRemoteDegradedRefused.Error() +
		": 视频分辨率低于本地：本地 3840×2160 → 源站 1920×1080，已保留本地原文件\n" +
		"[更低] 分辨率：本地 3840×2160 → 源站 1920×1080\n" +
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264\n" +
		"[更高] 帧率：本地 30fps → 源站 60fps\n" +
		"相同参数：动态范围 SDR · 音质 192K 高音质\n" +
		"补充参数：源站 传输格式 DASH · 本地 文件大小 128 MB"
	fullParamsErr := download.ErrRemoteDegradedRefused.Error() +
		": 视频分辨率低于本地：本地 原画 2160×3840（24 Mbps） → 源站 1080P 1080×1920（3.8 Mbps）（无原画流），已保留本地原文件\n" +
		"本地参数：原画 · 2160×3840 · HEVC/H.265 · 60fps · HDR · 24 Mbps · 30 MB\n" +
		"源站参数：1080P · 1080×1920 · AVC/H.264 · 30fps · SDR · 3.8 Mbps · 预计 5 MB · 原画流：无"
	legacyBareErr := download.ErrRemoteDegradedRefused.Error() + ": 源站流清晰度低于本地已缓存版本，已保留本地原文件"
	placeholderErr := download.ErrRemoteDegradedRefused.Error() + ": 源站返回失效占位图，已保留本地缓存"

	stub := &manualTaskBackendStub{
		BackendAPI: rawBackend,
		tasks: []download.Task{
			{
				TaskID:       "tk_gen4_diff",
				Site:         "bilibili",
				Kind:         "video",
				TargetID:     dyLegacyItem.RawID,
				ItemKey:      dyLegacyItem.ItemKey,
				Title:        "逐项差异对比降级任务",
				Status:       "failed",
				ErrorKind:    "degraded",
				ErrorMessage: gen4DiffErr,
				LastError:    gen4DiffErr,
			},
			{
				TaskID:       "tk_full_params",
				Site:         "douyin",
				Kind:         "video",
				TargetID:     dyLegacyItem.RawID,
				ItemKey:      dyLegacyItem.ItemKey,
				Title:        "完整本地与源站参数对比任务",
				Status:       "failed",
				ErrorKind:    "degraded",
				ErrorMessage: fullParamsErr,
				LastError:    fullParamsErr,
			},
			{
				TaskID:       "tk_legacy_bare",
				Site:         "douyin",
				Kind:         "dynamic",
				TargetID:     dyLegacyItem.RawID,
				ItemKey:      dyLegacyItem.ItemKey,
				Title:        dyLegacyItem.Title,
				Status:       "failed",
				ErrorKind:    "degraded",
				ErrorMessage: legacyBareErr,
				LastError:    legacyBareErr,
			},
			{
				TaskID:       "tk_placeholder_deg",
				Site:         "weibo",
				Kind:         "dynamic",
				TargetID:     wbAvailItem.RawID,
				ItemKey:      wbAvailItem.ItemKey,
				Title:        wbAvailItem.Title,
				Status:       "failed",
				ErrorKind:    "degraded",
				ErrorMessage: placeholderErr,
				LastError:    placeholderErr,
			},
		},
	}
	app.backend = stub
	app.Tasks = append([]download.Task(nil), stub.tasks...)
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionAttention

	// 0. Expand Gen 4 field-by-field diff task: renders all 5 semantic badge rows, NO legacy hint, zero overflow at 720/1000/1280.
	app.ExpandedTaskID = "tk_gen4_diff"
	wTT := newTestTester(app.View, 720, 1400)
	for _, w := range []int{720, 1000, 1280} {
		wTT.SetSize(w, 1400)
		for _, want := range []string{
			"降级保护原因详情",
			"更低", "分辨率：本地 3840×2160 → 源站 1920×1080",
			"不同", "编码：本地 HEVC/H.265 → 源站 AVC/H.264",
			"更高", "帧率：本地 30fps → 源站 60fps",
			"相同", "动态范围 SDR · 音质 192K 高音质",
			"补充", "源站 传输格式 DASH · 本地 文件大小 128 MB",
		} {
			if !wTT.HasText(want) {
				t.Fatalf("width=%d gen4-diff missing %q; texts=%v", w, want, wTT.Texts())
			}
		}
		if _, hasLegacy := wTT.Find("旧版降级记录提示：tk_gen4_diff"); hasLegacy {
			t.Fatalf("width=%d gen4-diff task must NOT render legacy hint", w)
		}
		r, ok := wTT.Find("任务原因详情：tk_gen4_diff")
		if !ok || r.X < -0.5 || r.X+r.W > float32(w)+0.5 {
			t.Fatalf("width=%d gen4-diff overflowed viewport: ok=%v rect=%+v", w, ok, r)
		}
	}

	// 1. Expand Gen 3 full-params task: backward-compat 本地参数 / 源站参数 lines, NO legacy hint, zero overflow at 720/1000/1280.
	app.ExpandedTaskID = "tk_full_params"
	for _, w := range []int{720, 1000, 1280} {
		wTT.SetSize(w, 1400)
		for _, want := range []string{
			"降级保护原因详情",
			"本地参数：原画 · 2160×3840 · HEVC/H.265 · 60fps · HDR · 24 Mbps · 30 MB",
			"源站参数：1080P · 1080×1920 · AVC/H.264 · 30fps · SDR · 3.8 Mbps · 预计 5 MB · 原画流：无",
		} {
			if !wTT.HasText(want) {
				t.Fatalf("width=%d full-params missing %q; texts=%v", w, want, wTT.Texts())
			}
		}
		if _, hasLegacy := wTT.Find("旧版降级记录提示：tk_full_params"); hasLegacy {
			t.Fatalf("width=%d full-params task must NOT render legacy hint", w)
		}
		r, ok := wTT.Find("任务原因详情：tk_full_params")
		if !ok || r.X < -0.5 || r.X+r.W > float32(w)+0.5 {
			t.Fatalf("width=%d full-params overflowed viewport: ok=%v rect=%+v", w, ok, r)
		}
	}

	// 2. Expand legacy bare degraded task: collapsed banner suffix, top-placed amber notice strictly ABOVE muted local snapshot, inline 重新检查 triggers RetryTask, card button budget preserved, zero overflow at 720/1000/1280.
	app.ExpandedTaskID = "tk_legacy_bare"
	for _, w := range []int{720, 1000, 1280} {
		wTT.SetSize(w, 1600)
		for _, want := range []string{
			"原因 [degraded]：源站流清晰度低于本地已缓存版本，已保留本地原文件（旧版记录未保存源站参数，展开可重新检查）",
			"降级保护原因详情",
			"旧版本记录未保存源站参数，暂无可对比的源站差异；点击「重新检查」将向源站重新拉取参数并生成逐项对比（不会覆盖本地缓存）。",
			"重新检查",
			"源站流清晰度低于本地已缓存版本，已保留本地原文件",
			"仅本地已缓存参数（未记录当时源站值，无法直接对比）",
			"· 第 1 页实况视频：原画 · 1080×1920 · HEVC/H.265 · 30fps · 6.8 Mbps · 2 MB",
			"· … 共 8 个实况页",
		} {
			if !wTT.HasText(want) {
				t.Fatalf("width=%d legacy-bare missing %q; texts=%v", w, want, wTT.Texts())
			}
		}
		// Card button row budget strictly preserved (1 primary + 2 secondary + ⋯).
		for _, cardBtn := range []string{"保留本地缓存：tk_legacy_bare", "查看本地：tk_legacy_bare", "展开任务详情：tk_legacy_bare", "任务更多：tk_legacy_bare"} {
			if _, ok := wTT.Find(cardBtn); !ok {
				t.Fatalf("width=%d legacy-bare missing card button %q", w, cardBtn)
			}
		}
		noticeRect, okNotice := wTT.Find("旧版降级记录提示：tk_legacy_bare")
		recheckRect, okRecheck := wTT.Find("旧版降级重新检查：tk_legacy_bare")
		localRect, okLocal := wTT.Find("任务本地已缓存参数：tk_legacy_bare")
		detailRect, okDetail := wTT.Find("任务原因详情：tk_legacy_bare")
		if !okNotice || !okRecheck || !okLocal || !okDetail {
			t.Fatalf("width=%d legacy-bare missing rects: notice=%v recheck=%v local=%v detail=%v", w, okNotice, okRecheck, okLocal, okDetail)
		}
		if noticeRect.Y+noticeRect.H > localRect.Y+1 {
			t.Fatalf("width=%d amber legacy notice must sit strictly ABOVE local snapshot: notice=%+v local=%+v", w, noticeRect, localRect)
		}
		for name, r := range map[string]ui.Rect{
			"detail":  detailRect,
			"notice":  noticeRect,
			"recheck": recheckRect,
			"local":   localRect,
		} {
			if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
				t.Fatalf("width=%d %s overflowed viewport: rect=%+v", w, name, r)
			}
		}
	}

	// Clicking inline 重新检查 inside legacy amber notice calls RetryTask(task.TaskID).
	clickTT := newTestTester(app.View, 1000, 1600)
	clickTT.Frame()
	if err := clickTT.Click("旧版降级重新检查：tk_legacy_bare"); err != nil {
		t.Fatalf("click inline 重新检查: %v", err)
	}
	clickTT.Frame()
	if len(stub.retryCalls) != 1 || stub.retryCalls[0] != "tk_legacy_bare" {
		t.Fatalf("inline 重新检查 RetryTask calls = %v, want [tk_legacy_bare]", stub.retryCalls)
	}

	// 3. Expand non-quality availability/resume/bare-sentinel degraded tasks: must NOT falsely show legacy quality hint or collapsed suffix.
	for _, nonQual := range []struct {
		id  string
		msg string
	}{
		{"tk_placeholder_deg", placeholderErr},
		{"tk_bare_sentinel", download.ErrRemoteDegradedRefused.Error()},
		{"tk_resume_drift", download.ErrRemoteDegradedRefused.Error() + ": 续传地址的清晰度档位发生变化，已保留断点"},
		{"tk_partial_orig_err", download.ErrRemoteDegradedRefused.Error() + ": 新版部分媒体已失效，已保留本地原文件 (原画地址已不可用)"},
	} {
		app.Tasks = []download.Task{{
			TaskID: nonQual.id, Site: "weibo", Kind: "dynamic",
			TargetID: wbAvailItem.RawID, ItemKey: wbAvailItem.ItemKey, Title: wbAvailItem.Title,
			Status: "failed", ErrorKind: "degraded", ErrorMessage: nonQual.msg, LastError: nonQual.msg,
		}}
		app.ExpandedTaskID = nonQual.id
		pTT := newTestTester(app.View, 1000, 1200)
		pTT.Frame()
		if _, hasLegacy := pTT.Find("旧版降级记录提示：" + nonQual.id); hasLegacy {
			t.Fatalf("non-quality degraded task %s (%q) must NOT show legacy quality hint", nonQual.id, nonQual.msg)
		}
		if pTT.HasText("旧版记录未保存源站参数") {
			t.Fatalf("non-quality degraded task %s (%q) must NOT show legacy banner suffix", nonQual.id, nonQual.msg)
		}
	}
}

func TestTasksHideKeepLocalForZeroMP4PartialVideoAndShowForVerifiedMP4(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")

	// 1. Bilibili partial video with ONLY cover.jpg + .trace-P01.video-64-7.m4s (zero verified MP4s).
	zeroMP4Meta := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version:       1,
		ID:            "BV1ZeroUI0001",
		RawID:         "BV1ZeroUI0001",
		Site:          "bilibili",
		Kind:          "video",
		Status:        "partial",
		Title:         "零视频文件残缺投稿（不应出现保留本地缓存）",
		Author:        library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "合成UP"},
		ExpectedPages: []int{1},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg"},
			{Role: "video_stream", Path: ".trace-P01.video-64-7.m4s"},
		},
		Missing: []library.MissingRecord{{Item: "P01.media", Reason: "分 P 尚未完成 (schema_changed)"}},
	})

	// 2. Bilibili multi-P partial video with verified P01.mp4 on disk (P02 missing).
	verifiedMP4Meta := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version:       1,
		ID:            "BV1GoodUI0002",
		RawID:         "BV1GoodUI0002",
		Site:          "bilibili",
		Kind:          "video",
		Status:        "partial",
		Title:         "已有已验证视频文件的多P投稿（应保留入口）",
		Author:        library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "合成UP"},
		ExpectedPages: []int{1, 2},
		Parts:         []library.VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4"}},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg"},
			{Role: "video", Path: "P01.mp4"},
		},
		Missing: []library.MissingRecord{{Item: "P02.media", Reason: "分 P 2 暂不可用"}},
	})

	stub := &manualTaskBackendStub{
		BackendAPI: rawBackend,
		tasks: []download.Task{
			{
				TaskID:       "tk-zero-mp4-fail",
				Site:         "bilibili",
				Kind:         "video",
				TargetID:     zeroMP4Meta.RawID,
				ItemKey:      zeroMP4Meta.ItemKey,
				Title:        zeroMP4Meta.Title,
				Status:       "failed",
				ErrorKind:    "schema_changed",
				LastError:    "download: DASH 音频源流疑似截断或时长不完整",
				ErrorMessage: "download: DASH 音频源流疑似截断或时长不完整",
			},
			{
				TaskID:    "tk-zero-mp4-partial",
				Site:      "bilibili",
				Kind:      "video",
				TargetID:  zeroMP4Meta.RawID,
				ItemKey:   zeroMP4Meta.ItemKey,
				Title:     "零视频部分完成任务",
				Status:    "partial",
				ErrorKind: "unavailable",
				LastError: "分 P 暂不可用",
			},
			{
				TaskID:    "tk-verified-mp4-fail",
				Site:      "bilibili",
				Kind:      "video",
				TargetID:  verifiedMP4Meta.RawID,
				ItemKey:   verifiedMP4Meta.ItemKey,
				Title:     verifiedMP4Meta.Title,
				Status:    "failed",
				ErrorKind: "network",
				LastError: "分 P 2 网络超时",
			},
		},
	}
	app.backend = stub
	app.Tasks = append([]download.Task(nil), stub.tasks...)
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionAttention

	tt := newTestTester(app.View, 1280, 1200)
	for _, w := range []int{1280, 1000, 720} {
		tt.SetSize(w, 1200)

		// Zero-MP4 failed video: MUST hide 保留本地缓存 and show 重试 + 移除.
		if _, ok := tt.Find("保留本地缓存：tk-zero-mp4-fail"); ok {
			t.Fatalf("width=%d: zero-MP4 failed video must hide 保留本地缓存", w)
		}
		if _, ok := tt.Find("重试任务：tk-zero-mp4-fail"); !ok {
			t.Fatalf("width=%d: zero-MP4 failed video missing 重试", w)
		}
		if _, ok := tt.Find("移除任务：tk-zero-mp4-fail"); !ok {
			t.Fatalf("width=%d: zero-MP4 failed video missing 移除", w)
		}

		// Zero-MP4 partial video: MUST hide 保留已下载 and show 重试 + 移除.
		if _, ok := tt.Find("保留已下载：tk-zero-mp4-partial"); ok {
			t.Fatalf("width=%d: zero-MP4 partial video must hide 保留已下载", w)
		}
		if _, ok := tt.Find("移除任务：tk-zero-mp4-partial"); !ok {
			t.Fatalf("width=%d: zero-MP4 partial video missing 移除", w)
		}

		// Verified-MP4 failed video: MUST keep 保留本地缓存 visible!
		if _, ok := tt.Find("保留本地缓存：tk-verified-mp4-fail"); !ok {
			t.Fatalf("width=%d: verified-MP4 failed video must still show 保留本地缓存", w)
		}
	}

	// Open ⋯ on zero-MP4 failed video: must expose 不再自动缓存并移除 and 删除本地缓存.
	tt.SetSize(1280, 1200)
	if err := tt.Click("任务更多：tk-zero-mp4-fail"); err != nil {
		t.Fatalf("open more menu on zero-MP4 task: %v", err)
	}
	tt.Frame()
	if !tt.HasText("不再自动缓存并移除") || !tt.HasText("删除本地缓存") {
		t.Fatalf("zero-MP4 failed video more menu should offer 不再自动缓存并移除 and 删除本地缓存")
	}

	// Clicking 保留本地缓存 on verified-MP4 failed video invokes KeepLocalAndDismissTask.
	if err := tt.Click("保留本地缓存：tk-verified-mp4-fail"); err != nil {
		t.Fatalf("click 保留本地缓存 on verified-MP4 video: %v", err)
	}
	tt.Frame()
	if len(stub.keepLocalCalls) != 1 || stub.keepLocalCalls[0] != "tk-verified-mp4-fail" {
		t.Fatalf("KeepLocalAndDismissTask calls = %v, want [tk-verified-mp4-fail]", stub.keepLocalCalls)
	}
}
