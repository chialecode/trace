package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/site/bilibili"
)

type backfillAndForceStub struct {
	service.BackendAPI
	mu                sync.Mutex
	summary           service.BackfillSummaryDTO
	queue             []service.CacheQueueTask
	startedCalls      int
	startedWeiboCalls int
	forcedKeys        []string
	cachedByKey       map[string]library.ItemMetadata
}

func (s *backfillAndForceStub) BackfillSummary() (service.BackfillSummaryDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.summary, nil
}

func (s *backfillAndForceStub) ListCacheQueue() []service.CacheQueueTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]service.CacheQueueTask, len(s.queue))
	copy(out, s.queue)
	return out
}

func (s *backfillAndForceStub) StartBackfill(_ context.Context) ([]service.CacheQueueTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startedCalls++
	var tasks []service.CacheQueueTask
	if s.summary.WeiboMissingNoWM > 0 || s.summary.WeiboLegacyLinks > 0 || s.summary.WeiboMissingEditHistory > 0 {
		tasks = append(tasks, service.CacheQueueTask{
			ID:            "cq_bf_1",
			Kind:          service.CacheQueueKindWeiboBackfill,
			Site:          "weibo",
			User:          service.CacheQueueBackfillUser,
			UserName:      "历史缓存补全",
			List:          service.CacheQueueListWeiboBackfill,
			ListLabel:     "历史缓存补全",
			Status:        service.CacheQueueRunning,
			StatusText:    "正在补全微博无水印伴侣图",
			BackfillPhase: "fast_cdn",
			BackfillTotal: s.summary.WeiboMissingNoWM + s.summary.WeiboLegacyLinks + s.summary.WeiboMissingEditHistory,
			CachedCount:   1,
		})
	}
	if s.summary.BilibiliItems > 0 {
		tasks = append(tasks, service.CacheQueueTask{
			ID:            "cq_bf_bili",
			Kind:          service.CacheQueueKindSiteBackfill,
			Site:          "bilibili",
			User:          service.CacheQueueBackfillUser,
			UserName:      "历史缓存补全",
			List:          service.CacheQueueListSiteBackfill,
			ListLabel:     "历史缓存补全",
			Status:        service.CacheQueueRunning,
			StatusText:    "正在按最新标准补全历史缓存",
			BackfillPhase: "site_standard",
			BackfillTotal: s.summary.BilibiliItems,
			CachedCount:   1,
		})
	}
	s.queue = tasks
	return tasks, nil
}

func (s *backfillAndForceStub) StartWeiboBackfill(_ context.Context) (service.CacheQueueTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startedWeiboCalls++
	task := service.CacheQueueTask{
		ID:            "cq_bf_1",
		Kind:          service.CacheQueueKindWeiboBackfill,
		Site:          "weibo",
		User:          service.CacheQueueBackfillUser,
		UserName:      "历史缓存补全",
		List:          service.CacheQueueListWeiboBackfill,
		ListLabel:     "历史缓存补全",
		Status:        service.CacheQueueRunning,
		StatusText:    "正在补全微博无水印伴侣图",
		BackfillPhase: "fast_cdn",
		BackfillTotal: s.summary.TotalItems,
		CachedCount:   1,
	}
	s.queue = []service.CacheQueueTask{task}
	return task, nil
}

func (s *backfillAndForceStub) ForceRecacheItem(_ context.Context, itemKey string) (download.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forcedKeys = append(s.forcedKeys, itemKey)
	return download.Task{TaskID: "force_" + itemKey, Status: "queued"}, nil
}

func (s *backfillAndForceStub) lastForcedKey() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.forcedKeys) == 0 {
		return "", false
	}
	return s.forcedKeys[len(s.forcedKeys)-1], true
}

func (s *backfillAndForceStub) forcedKeysSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.forcedKeys...)
}

func (s *backfillAndForceStub) GetLibraryItem(itemKey string) (library.ItemMetadata, bool, error) {
	s.mu.Lock()
	it, ok := s.cachedByKey[itemKey]
	s.mu.Unlock()
	if ok {
		return it, true, nil
	}
	return s.BackendAPI.GetLibraryItem(itemKey)
}

func (s *backfillAndForceStub) States(keys []string) map[string]library.DotState {
	out := s.BackendAPI.States(keys)
	if out == nil {
		out = make(map[string]library.DotState)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		if _, ok := s.cachedByKey[k]; ok {
			out[k] = library.DotState{Dot: "green", Label: "已完整缓存"}
		}
	}
	return out
}

func TestSettingsStorageAndTasksQueueBackfillUI(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	posted := make(chan func(), 32)
	app.dispatch = func(fn func()) { posted <- fn }
	drainUntil := func(timeout time.Duration, done func() bool) bool {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for !done() {
			select {
			case fn := <-posted:
				fn()
			case <-timer.C:
				return done()
			}
		}
		return true
	}

	seedUIFeed(t, app, 0)
	stub := &backfillAndForceStub{
		BackendAPI: app.backend,
		summary:    service.BackfillSummaryDTO{TotalItems: 0},
	}
	app.backend = stub
	app.BackfillSummary = stub.summary
	app.CacheQueue = nil

	// 1. Settings › 存储 with TotalItems == 0 shows up-to-date copy and no action button.
	app.Navigate(RouteSettings)
	app.SettingsCategory = "storage"
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	if !tt.HasText("历史缓存已全部符合最新标准") {
		t.Fatal("Settings › 存储 should show up-to-date message when TotalItems == 0")
	}
	if _, ok := tt.Find("补全历史缓存"); ok {
		t.Fatal("Settings › 存储 must not show 补全历史缓存 button when TotalItems == 0")
	}

	// 2. Settings › 存储 with TotalItems == 3 shows count + 补全历史缓存 button; clicking starts backfill & opens Tasks queue!
	sum2 := service.BackfillSummaryDTO{
		WeiboMissingNoWM:       2,
		WeiboLegacyLinks:       1,
		WeiboFastCDNCandidates: 2,
		TotalItems:             3,
	}
	stub.mu.Lock()
	stub.summary = sum2
	stub.mu.Unlock()
	app.BackfillSummary = sum2
	tt.Frame()
	if !tt.HasText("发现 3 条历史缓存可补全") {
		t.Fatal("Settings › 存储 should show pending backfill count")
	}
	if err := tt.Click("补全历史缓存"); err != nil {
		t.Fatalf("failed to click 补全历史缓存 button: %v", err)
	}
	// Wait for async requestGuarded goroutine and drain UI dispatch.
	if !drainUntil(2*time.Second, func() bool {
		return app.CurrentRoute == RouteTasks && len(app.CacheQueue) == 1
	}) {
		t.Fatalf("timed out waiting for StartBackfill dispatch; route=%s queue=%d", app.CurrentRoute, len(app.CacheQueue))
	}
	stub.mu.Lock()
	started := stub.startedCalls
	weiboOnlyStarted := stub.startedWeiboCalls
	stub.mu.Unlock()
	if started != 1 || weiboOnlyStarted != 0 || app.CurrentRoute != RouteTasks || app.effectiveTasksSection() != TasksSectionActive || app.effectiveTasksActiveTab() != "queue" {
		t.Fatalf("expected StartBackfill (not StartWeiboBackfill) + navigation to /tasks active/queue; started=%d weiboOnly=%d route=%s sec=%s tab=%s", started, weiboOnlyStarted, app.CurrentRoute, app.effectiveTasksSection(), app.effectiveTasksActiveTab())
	}

	// 3. Tasks › 缓存队列 renders card titled "历史缓存补全 · 微博" and hides the top prompt bar while active.
	tt.Frame()
	if !tt.HasText("历史缓存补全 · 微博") {
		t.Fatal("Tasks › 缓存队列 must render backfill queue card titled 历史缓存补全 · 微博")
	}
	if _, ok := tt.Find("队列详情计数：cq_bf_1"); !ok {
		t.Fatal("Tasks › 缓存队列 must render backfill progress count element 队列详情计数：cq_bf_1")
	}
	if _, ok := tt.Find("历史缓存补全提示条"); ok {
		t.Fatal("top backfill action bar must be hidden while backfill queue is active")
	}

	// 4. Settings › 存储 switches to "查看补全队列" while active.
	app.Navigate(RouteSettings)
	app.SettingsCategory = "storage"
	tt.Frame()
	if _, ok := tt.Find("查看历史缓存补全队列"); !ok {
		t.Fatal("Settings › 存储 should show 查看补全队列 button when backfill is active")
	}

	// 5. Tasks › 缓存队列 with empty CacheQueue & TotalItems == 3 renders top bar "发现 3 条历史缓存可补全" + "一键补全".
	stub.mu.Lock()
	stub.queue = nil
	stub.mu.Unlock()
	app.CacheQueue = nil
	app.Navigate(RouteTasks)
	app.TasksSection = "queue"
	tt.Frame()
	if !tt.HasText("发现 3 条历史缓存可补全") {
		t.Fatal("Tasks › 缓存队列 should show 发现 3 条历史缓存可补全 top bar even when queue list is empty")
	}
	if _, ok := tt.Find("一键补全历史缓存"); !ok {
		t.Fatal("Tasks › 缓存队列 missing 一键补全 button")
	}

	// 6. Cross-site (Bilibili-only) backfill: shows accurate non-Weibo copy, starts site_backfill via StartBackfill,
	// renders "历史缓存补全 · B站" (no duplicated "历史缓存补全 · 历史缓存补全"), and hides prompt bar while active.
	sum6 := service.BackfillSummaryDTO{
		BilibiliItems: 4,
		TotalItems:    4,
	}
	stub.mu.Lock()
	stub.summary = sum6
	stub.queue = nil
	stub.mu.Unlock()
	app.BackfillSummary = sum6
	app.CacheQueue = nil
	app.Navigate(RouteTasks)
	app.TasksSection = "queue"
	tt.Frame()
	if !tt.HasText("发现 4 条历史缓存可补全") || !tt.HasText("B站 4 条") {
		t.Fatal("Tasks › 缓存队列 must show B站 4 条 breakdown when only Bilibili has pending backfill")
	}
	if tt.HasText("历史微博") {
		t.Fatal("Tasks › 缓存队列 must NOT say 历史微博 when only Bilibili items need backfill")
	}
	if err := tt.Click("一键补全历史缓存"); err != nil {
		t.Fatalf("failed to click 一键补全历史缓存: %v", err)
	}
	if !drainUntil(2*time.Second, func() bool {
		return len(app.CacheQueue) == 1 && app.CacheQueue[0].ID == "cq_bf_bili"
	}) {
		t.Fatalf("timed out waiting for Bilibili backfill dispatch; queue=%+v", app.CacheQueue)
	}
	tt.Frame()
	if !tt.HasText("历史缓存补全 · B站") {
		t.Fatal("site_backfill card must display 历史缓存补全 · B站")
	}
	if tt.HasText("历史缓存补全 · 历史缓存补全") {
		t.Fatal("site_backfill card must NOT duplicate 历史缓存补全 · 历史缓存补全")
	}
	if _, ok := tt.Find("历史缓存补全提示条"); ok {
		t.Fatal("top backfill prompt bar must hide while site_backfill queue is active")
	}
	app.Navigate(RouteSettings)
	app.SettingsCategory = "storage"
	tt.Frame()
	if !tt.HasText("正在补全B站历史缓存") {
		t.Fatal("Settings › 存储 must display 正在补全B站历史缓存 for active Bilibili site_backfill")
	}
	if _, ok := tt.Find("查看历史缓存补全队列"); !ok {
		t.Fatal("Settings › 存储 must show 查看补全队列 when site_backfill is active")
	}
}

func TestBackfillSummaryFormatsWeiboQualityItems(t *testing.T) {
	t.Parallel()
	sum := service.BackfillSummaryDTO{
		WeiboQualityItems: 3,
		TotalItems:        3,
	}
	if got := formatBackfillSummaryBreakdown(sum); got != "微博画质与完整度 3 条" {
		t.Fatalf("formatBackfillSummaryBreakdown = %q, want %q", got, "微博画质与完整度 3 条")
	}
	if got := formatBackfillSummaryDetail(sum); got != "发现 3 条历史缓存可补全（微博画质与完整度 3 条）" {
		t.Fatalf("formatBackfillSummaryDetail = %q", got)
	}
}

func TestDetailMenusForceRecacheConfirmModalAllFourSites(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	posted := make(chan func(), 32)
	app.dispatch = func(fn func()) { posted <- fn }
	drainUntil := func(timeout time.Duration, done func() bool) bool {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		for !done() {
			select {
			case fn := <-posted:
				fn()
			case <-timer.C:
				return done()
			}
		}
		return true
	}

	seedUIFeed(t, app, 0)
	cacheDir := app.backend.GetSettings().CacheDir
	dummyDir := filepath.Join(cacheDir, "dummy")
	if err := os.MkdirAll(dummyDir, 0o700); err != nil {
		t.Fatal(err)
	}

	items := map[string]library.ItemMetadata{
		"weibo:dynamic:5098000000000001": {
			ItemKey: "weibo:dynamic:5098000000000001", Site: "weibo", Kind: "dynamic", ID: "5098000000000001", RawID: "5098000000000001",
			Title: "微博详情测试", Text: "微博详情测试", Status: "complete", ItemDir: dummyDir,
		},
		"weibo:video:1034:5098000000000002": {
			ItemKey: "weibo:video:1034:5098000000000002", Site: "weibo", Kind: "video", ID: "1034:5098000000000002", RawID: "1034:5098000000000002",
			Title: "微博视频测试", Status: "complete", ItemDir: dummyDir,
		},
		"x:dynamic:1898000000000000001": {
			ItemKey: "x:dynamic:1898000000000000001", Site: "x", Kind: "dynamic", ID: "1898000000000000001", RawID: "1898000000000000001",
			Title: "X详情测试", Text: "X详情测试", Status: "complete", ItemDir: dummyDir,
		},
		"douyin:video:7398000000000000001": {
			ItemKey: "douyin:video:7398000000000000001", Site: "douyin", Kind: "video", ID: "7398000000000000001", RawID: "7398000000000000001",
			Title: "抖音详情测试", Status: "complete", ItemDir: dummyDir,
		},
		"bilibili:video:BV1force00001": {
			ItemKey: "bilibili:video:BV1force00001", Site: "bilibili", Kind: "video", ID: "BV1force00001", RawID: "BV1force00001",
			Title: "B站视频测试", Status: "complete", ItemDir: dummyDir,
		},
	}

	stub := &backfillAndForceStub{
		BackendAPI:  app.backend,
		cachedByKey: items,
	}
	app.backend = stub

	tt := newTestTester(app.View, 1280, 860)

	cases := []struct {
		name      string
		setup     func()
		menuLabel string
		wantKey   string
	}{
		{
			name: "weibo_post",
			setup: func() {
				it := items["weibo:dynamic:5098000000000001"]
				app.CurrentRoute = RouteWeiboPost
				app.CurrentWeiboVideo = nil
				app.CurrentWeiboPost = &service.WeiboPostView{
					Mid: "5098000000000001", Text: "微博详情测试", CacheKey: it.ItemKey,
					Author: service.WeiboAuthorDTO{UID: "100001", ScreenName: "微博作者"}, CachedItem: &it,
				}
			},
			menuLabel: "微博详情更多",
			wantKey:   "weibo:dynamic:5098000000000001",
		},
		{
			name: "weibo_video",
			setup: func() {
				it := items["weibo:video:1034:5098000000000002"]
				app.CurrentRoute = RouteWeiboPost
				app.CurrentWeiboPost = nil
				app.CurrentWeiboVideo = &service.WeiboVideoView{
					ObjectID: "1034:5098000000000002", Title: "微博视频测试", AuthorUID: "100001", AuthorName: "微博作者",
					CacheKey: it.ItemKey, CachedItem: &it,
				}
			},
			menuLabel: "微博视频详情更多",
			wantKey:   "weibo:video:1034:5098000000000002",
		},
		{
			name: "x_post",
			setup: func() {
				it := items["x:dynamic:1898000000000000001"]
				app.CurrentRoute = RouteXPost
				app.CurrentXPost = &service.XPostDTO{
					ID: "1898000000000000001", Text: "X详情测试", CacheKey: it.ItemKey,
					Author: service.XAuthorDTO{RestID: "190001", Name: "X作者", ScreenName: "xauthor"}, CachedItem: &it,
				}
			},
			menuLabel: "X详情更多",
			wantKey:   "x:dynamic:1898000000000000001",
		},
		{
			name: "douyin_work",
			setup: func() {
				it := items["douyin:video:7398000000000000001"]
				app.CurrentRoute = RouteDouyinWork
				app.CurrentDouyinWork = &service.DouyinWorkView{
					ID: "7398000000000000001", Kind: "video", Title: "抖音详情测试", CacheKey: it.ItemKey,
					Author: service.DouyinAuthorDTO{SecUID: "MS4w_1", Nickname: "抖音作者"},
				}
				app.CurrentLibraryDetail = nil
				_ = it
			},
			menuLabel: "抖音作品更多",
			wantKey:   "douyin:video:7398000000000000001",
		},
		{
			name: "bilibili_video",
			setup: func() {
				app.CurrentRoute = RouteVideo
				app.CurrentLibraryDetail = nil
				app.CurrentVideoItemKey = "bilibili:video:BV1force00001"
				app.CurrentVideo = &bilibili.VideoDetail{
					BVID: "BV1force00001", Title: "B站视频测试",
					Author: bilibili.AuthorInfo{Mid: 20001, Name: "UP主"},
				}
			},
			menuLabel: "视频详情更多",
			wantKey:   "bilibili:video:BV1force00001",
		},
	}

	const expectedModalCopy = "将从源站重新完整下载并覆盖本机已有文件；若源站已删除或失效，仍会保留本机原文件不覆盖。"

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app.PostMenuKey = ""
			app.ForceRecacheConfirm = ForceRecacheConfirmState{}
			app.cacheStateRev++
			tc.setup()
			tt.Frame()

			if err := tt.Click(tc.menuLabel); err != nil {
				t.Fatalf("failed to open menu %q: %v", tc.menuLabel, err)
			}
			tt.Frame()
			if err := tt.Click("强制重新下载"); err != nil {
				t.Fatalf("menu %q missing 强制重新下载 item: %v", tc.menuLabel, err)
			}
			tt.Frame()

			if !app.ForceRecacheConfirm.Open || app.ForceRecacheConfirm.ItemKey != tc.wantKey {
				t.Fatalf("confirm dialog not opened for %q: %+v", tc.wantKey, app.ForceRecacheConfirm)
			}
			if !tt.HasText(expectedModalCopy) {
				t.Fatalf("confirm modal missing expected warning copy %q", expectedModalCopy)
			}
			if err := tt.Click("确认强制重新下载"); err != nil {
				t.Fatalf("failed to click confirm button 确认强制重新下载: %v", err)
			}
			pendingKey := "force-recache:" + tc.wantKey
			found := drainUntil(2*time.Second, func() bool {
				last, ok := stub.lastForcedKey()
				return ok && last == tc.wantKey && !app.isPending(pendingKey)
			})
			if !found {
				t.Fatalf("ForceRecacheItem not called with %q; got %v", tc.wantKey, stub.forcedKeysSnapshot())
			}
		})
	}

	// Verify TriggerAuthExpired closes ForceRecacheConfirm.Open.
	app.ForceRecacheConfirm = ForceRecacheConfirmState{Open: true, ItemKey: "weibo:dynamic:5098000000000001"}
	app.TriggerAuthExpired("expired")
	if app.ForceRecacheConfirm.Open {
		t.Fatal("TriggerAuthExpired must close ForceRecacheConfirm modal")
	}
}

type pausedListCountingBackend struct {
	service.BackendAPI
	pausedQueryCalls atomic.Int32
}

func (b *pausedListCountingBackend) ListLibraryItems(f library.FeedFilter) ([]library.ItemMetadata, error) {
	if f.PausedAutoRecheckOnly {
		b.pausedQueryCalls.Add(1)
	}
	return b.BackendAPI.ListLibraryItems(f)
}

func TestPausedAutoRecheckTasksQueueViewerAndSettingsJumpUI(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	rawBackend := app.backend.(*service.Backend)
	_, _ = rawBackend.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", "")
	cacheRoot := rawBackend.GetSettings().CacheDir

	counting := &pausedListCountingBackend{BackendAPI: rawBackend}
	app.backend = counting

	saveItem := func(subPath string, meta library.ItemMetadata, files map[string][]byte) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheRoot, filepath.FromSlash(subPath))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for rel, data := range files {
			full := filepath.Join(dir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		saved, err := rawBackend.LibraryStore().SaveItem(dir, meta)
		if err != nil {
			t.Fatalf("SaveItem(%s): %v", subPath, err)
		}
		return saved
	}

	// 1. Seed 2 actively paused items (1 with image, 1 zero-media accepted partial with RawID fallback),
	//    1 version-released Bilibili video (shows up in TotalItems, NOT PausedAutoRecheckItems),
	//    and 1 normal non-paused X item.
	pausedImg := saveItem("weibo/5001/posts/58000001", library.ItemMetadata{
		Version: 1, ID: "dynamic:58000001", RawID: "58000001", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "已暂停微博配图条目", Text: "微博图文正文", PubTs: 1763801004, CachedAt: "2026-11-29T10:00:00Z",
		CacheStandardVersion: 2,
		Author:               library.ItemAuthor{Site: "weibo", UID: "5001", Name: "合成博主"},
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 12}},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg"}},
		SkipAutoRecheck:      true, SkipAutoRecheckVersion: library.WeiboCacheStandardVersion,
	}, map[string][]byte{"images/01.jpg": []byte("synth-img-01")})

	pausedZero := saveItem("weibo/5001/posts/58000002", library.ItemMetadata{
		Version: 1, ID: "dynamic:58000002", RawID: "58000002", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "", Text: "", PubTs: 1763801003, CachedAt: "2026-11-29T10:01:00Z",
		Author:          library.ItemAuthor{Site: "weibo", UID: "5001", Name: "合成博主"},
		IgnoredMissing:  []library.MissingRecord{{Item: "images/01.jpg", Reason: "图片已在源站失效"}},
		SkipAutoRecheck: true, SkipAutoRecheckVersion: library.WeiboCacheStandardVersion,
	}, nil)

	releasedBili := saveItem("bilibili/20001/videos/BV1relUI0001", library.ItemMetadata{
		Version: 1, ID: "video:BV1relUI0001", RawID: "BV1relUI0001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "旧标准已释放B站视频", PubTs: 1763801002, CachedAt: "2026-11-29T10:02:00Z",
		CacheStandardVersion: 1,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "合成UP"},
		Parts:                []library.VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4"}},
		Media:                []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: 10}},
		SkipAutoRecheck:      true, SkipAutoRecheckVersion: 0,
	}, map[string][]byte{"P01.mp4": []byte("synth-mp4!")})

	normalX := saveItem("x/9001/posts/198000001", library.ItemMetadata{
		Version: 1, ID: "dynamic:198000001", RawID: "198000001", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "普通未暂停X条目", Text: "普通内容", PubTs: 1763801001, CachedAt: "2026-11-29T10:03:00Z",
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "9001", UniqueID: "synth_x", Name: "合成X"},
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 12}},
	}, map[string][]byte{"images/01.jpg": []byte("synth-img-02")})

	app.RefreshData()
	app.refreshBackfillSummary()
	if app.BackfillSummary.PausedAutoRecheckItems != 2 {
		t.Fatalf("BackfillSummary.PausedAutoRecheckItems = %d, want 2", app.BackfillSummary.PausedAutoRecheckItems)
	}
	if app.BackfillSummary.TotalItems < 1 {
		t.Fatalf("BackfillSummary.TotalItems = %d, want >= 1 (released Bilibili video)", app.BackfillSummary.TotalItems)
	}
	if got := counting.pausedQueryCalls.Load(); got != 0 {
		t.Fatalf("startup RefreshData queried PausedAutoRecheckOnly %d times, want 0", got)
	}

	// 2. Library has ZERO caching/backfill filters at both 1280px and 720px.
	app.Navigate(RouteLibrary)
	ttWide := newTestTester(app.View, 1280, 900)
	for _, w := range []int{720, 1280} {
		ttWide.SetSize(w, 900)
		if _, ok := ttWide.Find("筛选：已暂停自动补全"); ok {
			t.Fatalf("Library width=%d must NOT render 筛选：已暂停自动补全", w)
		}
		if _, ok := ttWide.Find("媒体库已暂停自动补全筛选栏"); ok {
			t.Fatalf("Library width=%d must NOT render 媒体库已暂停自动补全筛选栏", w)
		}
	}
	if got := counting.pausedQueryCalls.Load(); got != 0 {
		t.Fatalf("visiting Library queried PausedAutoRecheckOnly %d times, want 0", got)
	}

	// 3. Tasks › 缓存队列 (TotalItems > 0 && PausedAutoRecheckItems == 2):
	//    collapsed by default (0 PausedAutoRecheckOnly queries), shows 查看（2） and 全部恢复 with zero overflow.
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionActive
	app.TasksActiveTab = "queue"
	for _, w := range []int{720, 1000, 1280} {
		ttWide.SetSize(w, 900)
		for _, lbl := range []string{"历史缓存补全提示条", "已暂停自动补全提示行", "查看已暂停自动补全条目", "全部恢复自动补全"} {
			r, ok := ttWide.Find(lbl)
			if !ok {
				t.Fatalf("Tasks>Queue width=%d missing %q", w, lbl)
			}
			if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
				t.Fatalf("Tasks>Queue width=%d control %q overflowed: %+v", w, lbl, r)
			}
		}
		if !ttWide.HasText("另有 2 条已暂停自动补全") || !ttWide.HasText("查看（2）") {
			t.Fatalf("Tasks>Queue width=%d missing paused count copy or 查看（2）", w)
		}
		if _, ok := ttWide.Find("已暂停自动补全条目列表"); ok {
			t.Fatalf("Tasks>Queue width=%d paused list must stay collapsed before clicking 查看", w)
		}
	}
	if got := counting.pausedQueryCalls.Load(); got != 0 {
		t.Fatalf("collapsed Tasks>Queue queried PausedAutoRecheckOnly %d times, want 0", got)
	}

	// 4. Clicking 查看（2） expands inline list lazily ONCE (not per frame!) and shows both paused items.
	ttWide.SetSize(1280, 900)
	if err := ttWide.Click("查看已暂停自动补全条目"); err != nil {
		t.Fatalf("click 查看已暂停自动补全条目: %v", err)
	}
	for i := 0; i < 5; i++ {
		ttWide.Frame()
	}
	if got := counting.pausedQueryCalls.Load(); got != 1 {
		t.Fatalf("expanding paused list + 5 frames queried PausedAutoRecheckOnly %d times, want 1", got)
	}
	if !ttWide.HasText("收起") {
		t.Fatal("expanded toggle button should switch text to 收起")
	}
	if _, ok := ttWide.Find("已暂停自动补全条目列表"); !ok {
		t.Fatal("expected inline 已暂停自动补全条目列表 after clicking 查看（2）")
	}
	for _, wantText := range []string{"已暂停微博配图条目", pausedZero.RawID, "合成博主", "已忽略 1 项缺失", "微博"} {
		if !ttWide.HasText(wantText) {
			t.Fatalf("expanded paused list missing text %q", wantText)
		}
	}
	if _, ok := ttWide.Find("已暂停自动补全条目：" + releasedBili.ItemKey); ok {
		t.Fatalf("version-released item %s must not appear in paused list", releasedBili.ItemKey)
	}
	if _, ok := ttWide.Find("已暂停自动补全条目：" + normalX.ItemKey); ok {
		t.Fatalf("normal item %s must not appear in paused list", normalX.ItemKey)
	}
	// Verify zero horizontal overflow across 720, 1000, 1280px when expanded.
	for _, w := range []int{720, 1000, 1280} {
		ttWide.SetSize(w, 900)
		for _, lbl := range []string{
			"已暂停自动补全条目列表",
			"已暂停自动补全条目：" + pausedImg.ItemKey,
			"打开已暂停条目：" + pausedImg.ItemKey,
			"恢复自动补全：" + pausedImg.ItemKey,
			"已暂停自动补全条目：" + pausedZero.ItemKey,
			"打开已暂停条目：" + pausedZero.ItemKey,
			"恢复自动补全：" + pausedZero.ItemKey,
		} {
			r, ok := ttWide.Find(lbl)
			if !ok {
				t.Fatalf("expanded Tasks>Queue width=%d missing %q", w, lbl)
			}
			if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
				t.Fatalf("expanded Tasks>Queue width=%d control %q overflowed: %+v", w, lbl, r)
			}
		}
	}

	// 5. Clicking 打开 on zero-media paused row opens offline /library/item detail with quiet notice strip,
	//    and NavigateBack returns cleanly to Tasks › Queue.
	if err := ttWide.Click("打开已暂停条目：" + pausedZero.ItemKey); err != nil {
		t.Fatalf("click 打开已暂停条目: %v", err)
	}
	ttWide.Frame()
	if app.CurrentRoute != RouteLibraryItem || app.CurrentLibraryDetail == nil || app.CurrentLibraryDetail.ItemKey != pausedZero.ItemKey {
		t.Fatalf("clicking 打开 opened route=%s detail=%+v", app.CurrentRoute, app.CurrentLibraryDetail)
	}
	if _, ok := ttWide.Find("离线缓存忽略与自动补全提示"); !ok {
		t.Fatal("offline detail must keep quiet decision strip")
	}
	if _, ok := ttWide.Find("恢复自动补全：" + pausedZero.ItemKey); !ok {
		t.Fatal("offline detail missing direct 恢复自动补全 button")
	}
	app.NavigateBack()
	ttWide.Frame()
	if app.CurrentRoute != RouteTasks || !app.isTasksQueueVisible() {
		t.Fatalf("NavigateBack from offline detail landed on route=%s sec=%s tab=%s, want Tasks>Queue", app.CurrentRoute, app.effectiveTasksSection(), app.effectiveTasksActiveTab())
	}

	// 6. Single-item 恢复 inside Tasks › Queue resumes pausedImg and refreshes list + BackfillSummary.
	if err := ttWide.Click("恢复自动补全：" + pausedImg.ItemKey); err != nil {
		t.Fatalf("click 恢复自动补全 for pausedImg: %v", err)
	}
	ttWide.Frame()
	if app.BackfillSummary.PausedAutoRecheckItems != 1 {
		t.Fatalf("PausedAutoRecheckItems after single resume = %d, want 1", app.BackfillSummary.PausedAutoRecheckItems)
	}
	if _, ok := ttWide.Find("已暂停自动补全条目：" + pausedImg.ItemKey); ok {
		t.Fatal("resumed item pausedImg should disappear from expanded paused list")
	}
	if _, ok := ttWide.Find("已暂停自动补全条目：" + pausedZero.ItemKey); !ok {
		t.Fatal("remaining paused item pausedZero should stay visible in expanded paused list")
	}
	gotResumed, ok, err := rawBackend.GetLibraryItem(pausedImg.ItemKey)
	if err != nil || !ok || gotResumed.SkipAutoRecheck || gotResumed.SkipAutoRecheckVersion != 0 {
		t.Fatalf("pausedImg after single resume: ok=%v err=%v skip=%v ver=%d", ok, err, gotResumed.SkipAutoRecheck, gotResumed.SkipAutoRecheckVersion)
	}

	// 7. Collapsing via 收起 hides the list; EventLibraryChanged while collapsed performs 0 paused queries.
	if err := ttWide.Click("查看已暂停自动补全条目"); err != nil {
		t.Fatalf("click 收起: %v", err)
	}
	ttWide.Frame()
	if _, ok := ttWide.Find("已暂停自动补全条目列表"); ok {
		t.Fatal("paused list should collapse after clicking 收起")
	}
	callsBeforeCollapsedEvt := counting.pausedQueryCalls.Load()
	app.handleBackendEvent(service.Event{Type: service.EventLibraryChanged})
	if got := counting.pausedQueryCalls.Load(); got != callsBeforeCollapsedEvt {
		t.Fatalf("EventLibraryChanged while collapsed triggered %d paused queries, want 0", got-callsBeforeCollapsedEvt)
	}

	// 8. Settings › 存储: shows flat 存储已暂停自动补全行; clicking 查看 jumps to Tasks › Queue with list expanded!
	app.Navigate(RouteSettings)
	app.SettingsCategory = "storage"
	for _, w := range []int{720, 1280} {
		ttWide.SetSize(w, 900)
		for _, lbl := range []string{"存储已暂停自动补全行", "设置查看已暂停自动补全", "设置全部恢复自动补全"} {
			r, ok := ttWide.Find(lbl)
			if !ok {
				t.Fatalf("Settings>Storage width=%d missing %q", w, lbl)
			}
			if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
				t.Fatalf("Settings>Storage width=%d control %q overflowed: %+v", w, lbl, r)
			}
		}
		if !ttWide.HasText("另有 1 条已暂停自动补全") {
			t.Fatalf("Settings>Storage width=%d missing 另有 1 条已暂停自动补全", w)
		}
	}
	ttWide.Frame()
	if err := ttWide.Click("设置查看已暂停自动补全"); err != nil {
		t.Fatalf("click 设置查看已暂停自动补全: %v", err)
	}
	ttWide.Frame()
	if app.CurrentRoute != RouteTasks || app.effectiveTasksSection() != TasksSectionActive || app.effectiveTasksActiveTab() != "queue" {
		t.Fatalf("Settings 查看 landed on route=%s sec=%s tab=%s, want Tasks>Queue", app.CurrentRoute, app.effectiveTasksSection(), app.effectiveTasksActiveTab())
	}
	if _, ok := ttWide.Find("已暂停自动补全条目列表"); !ok {
		t.Fatal("Settings 查看 must jump to Tasks>Queue with 已暂停自动补全条目列表 expanded")
	}
	if _, ok := ttWide.Find("已暂停自动补全条目：" + pausedZero.ItemKey); !ok {
		t.Fatal("Settings 查看 expanded list missing pausedZero")
	}

	// 9. EventLibraryChanged while expanded on Tasks › Queue refreshes the list when another item becomes paused.
	pausedImg.SkipAutoRecheck = true
	pausedImg.SkipAutoRecheckVersion = library.WeiboCacheStandardVersion
	if _, err := rawBackend.LibraryStore().SaveItemMetadataOnly(pausedImg.ItemDir, pausedImg); err != nil {
		t.Fatalf("re-pause pausedImg: %v", err)
	}
	app.handleBackendEvent(service.Event{Type: service.EventLibraryChanged})
	ttWide.Frame()
	if app.BackfillSummary.PausedAutoRecheckItems != 2 {
		t.Fatalf("PausedAutoRecheckItems after EventLibraryChanged = %d, want 2", app.BackfillSummary.PausedAutoRecheckItems)
	}
	if _, ok := ttWide.Find("已暂停自动补全条目：" + pausedImg.ItemKey); !ok {
		t.Fatal("expanded paused list should refresh on EventLibraryChanged and show re-paused pausedImg")
	}

	// 10. Standalone paused banner when TotalItems == 0 and queue is empty:
	//     update releasedBili to current standard so TotalItems becomes 0 while PausedAutoRecheckItems remains 2.
	releasedBili.CacheStandardVersion = library.BilibiliVideoStandardVersion
	releasedBili.SkipAutoRecheck = false
	releasedBili.SkipAutoRecheckVersion = 0
	if _, err := rawBackend.LibraryStore().SaveItemMetadataOnly(releasedBili.ItemDir, releasedBili); err != nil {
		t.Fatalf("update releasedBili: %v", err)
	}
	app.refreshBackfillSummary()
	if app.BackfillSummary.TotalItems != 0 || app.BackfillSummary.PausedAutoRecheckItems != 2 {
		t.Fatalf("BackfillSummary after clearing releasedBili = %+v, want TotalItems=0 PausedAutoRecheckItems=2", app.BackfillSummary)
	}
	app.Navigate(RouteSettings)
	app.SettingsCategory = "storage"
	ttWide.Frame()
	if !ttWide.HasText("已暂停自动补全 2 条") {
		t.Fatal("Settings>Storage with TotalItems==0 should show 已暂停自动补全 2 条")
	}

	app.CacheQueue = nil
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionActive
	app.TasksActiveTab = "queue"
	for _, w := range []int{720, 1280} {
		ttWide.SetSize(w, 900)
		for _, lbl := range []string{"已暂停自动补全提示条", "查看已暂停自动补全条目", "全部恢复自动补全", "已暂停自动补全条目列表"} {
			r, ok := ttWide.Find(lbl)
			if !ok {
				t.Fatalf("Tasks>Queue (TotalItems==0) width=%d missing %q", w, lbl)
			}
			if r.X < -0.5 || r.X+r.W > float32(w)+0.5 || r.W <= 0 || r.H <= 0 {
				t.Fatalf("Tasks>Queue (TotalItems==0) width=%d control %q overflowed: %+v", w, lbl, r)
			}
		}
		if !ttWide.HasText("已暂停自动补全 2 条") {
			t.Fatalf("Tasks>Queue (TotalItems==0) width=%d missing 已暂停自动补全 2 条", w)
		}
	}

	// 11. Clicking 全部恢复 clears pause on all items, collapses list, and hides banner in both Tasks>Queue and Settings>Storage.
	ttWide.Frame()
	if err := ttWide.Click("全部恢复自动补全"); err != nil {
		t.Fatalf("click 全部恢复自动补全: %v", err)
	}
	ttWide.Frame()
	if app.BackfillSummary.PausedAutoRecheckItems != 0 {
		t.Fatalf("PausedAutoRecheckItems after 全部恢复 = %d, want 0", app.BackfillSummary.PausedAutoRecheckItems)
	}
	if _, ok := ttWide.Find("已暂停自动补全提示条"); ok {
		t.Fatal("已暂停自动补全提示条 should disappear after 全部恢复")
	}
	if _, ok := ttWide.Find("已暂停自动补全条目列表"); ok {
		t.Fatal("已暂停自动补全条目列表 should disappear after 全部恢复")
	}
	app.Navigate(RouteSettings)
	app.SettingsCategory = "storage"
	ttWide.Frame()
	if _, ok := ttWide.Find("存储已暂停自动补全行"); ok {
		t.Fatal("存储已暂停自动补全行 must render nothing when PausedAutoRecheckItems == 0")
	}
	for _, key := range []string{pausedImg.ItemKey, pausedZero.ItemKey} {
		got, ok, err := rawBackend.GetLibraryItem(key)
		if err != nil || !ok || got.SkipAutoRecheck || got.SkipAutoRecheckVersion != 0 {
			t.Fatalf("item %s after 全部恢复: ok=%v err=%v skip=%v ver=%d", key, ok, err, got.SkipAutoRecheck, got.SkipAutoRecheckVersion)
		}
	}
}

type asyncPausedListStub struct {
	service.BackendAPI
	mu         sync.Mutex
	calls      int
	failNext   bool
	gate       chan struct{}
	entered    chan struct{}
	items      []library.ItemMetadata
	summaryDTO service.BackfillSummaryDTO
}

func (s *asyncPausedListStub) BackfillSummary() (service.BackfillSummaryDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.summaryDTO, nil
}

func (s *asyncPausedListStub) ListLibraryItems(f library.FeedFilter) ([]library.ItemMetadata, error) {
	if !f.PausedAutoRecheckOnly {
		return s.BackendAPI.ListLibraryItems(f)
	}
	s.mu.Lock()
	s.calls++
	gate := s.gate
	entered := s.entered
	fail := s.failNext
	s.failNext = false
	items := append([]library.ItemMetadata(nil), s.items...)
	s.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
	}
	if gate != nil {
		<-gate
	}
	if fail {
		return nil, errors.New("synth paused list io error")
	}
	return items, nil
}

func TestPausedAutoRecheckAsyncLoadAndErrorRetryUI(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	posted := make(chan func(), 32)
	app.dispatch = func(fn func()) { posted <- fn }
	drainUntil := func(timeout time.Duration, done func() bool) bool {
		deadline := time.After(timeout)
		for !done() {
			select {
			case fn := <-posted:
				fn()
			case <-deadline:
				return done()
			}
		}
		return true
	}

	seedUIFeed(t, app, 0)
	gate := make(chan struct{})
	var gateClosed sync.Once
	closeGate := func() { gateClosed.Do(func() { close(gate) }) }
	t.Cleanup(closeGate)

	entered := make(chan struct{}, 4)
	stub := &asyncPausedListStub{
		BackendAPI: app.backend,
		failNext:   true,
		gate:       gate,
		entered:    entered,
		summaryDTO: service.BackfillSummaryDTO{PausedAutoRecheckItems: 1},
		items: []library.ItemMetadata{{
			ItemKey: "weibo:dynamic:59000001", Site: "weibo", Kind: "dynamic", RawID: "59000001",
			Title:  "异步加载暂停条目",
			Author: library.ItemAuthor{Site: "weibo", UID: "5001", Name: "合成作者"},
		}},
	}
	app.backend = stub
	app.BackfillSummary = stub.summaryDTO
	app.CacheQueue = nil
	app.Navigate(RouteTasks)
	app.TasksSection = TasksSectionActive
	app.TasksActiveTab = "queue"

	tt := newTestTester(app.View, 1280, 900)
	tt.Frame()
	if err := tt.Click("查看已暂停自动补全条目"); err != nil {
		t.Fatalf("click 查看: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async paused list goroutine to start")
	}

	// While in-flight: shows inline loading copy, does not trigger global foreground loading, and does NOT re-query across frames.
	for i := 0; i < 4; i++ {
		tt.Frame()
	}
	if !tt.HasText("正在加载已暂停自动补全条目…") {
		t.Fatal("expected inline loading text while paused list query is in flight")
	}
	if app.hasForegroundPending() {
		t.Fatal("paused-recheck-list must be a background pending key so it does not trigger global loading banner")
	}
	stub.mu.Lock()
	inFlightCalls := stub.calls
	stub.mu.Unlock()
	if inFlightCalls != 1 {
		t.Fatalf("in-flight frames issued %d queries, want 1", inFlightCalls)
	}

	// Release first call -> returns error; subsequent frames must NOT hammer backend until user clicks 重试.
	closeGate()
	if !drainUntil(2*time.Second, func() bool { return !app.isPending("paused-recheck-list") }) {
		t.Fatal("timed out waiting for error dispatch")
	}
	for i := 0; i < 4; i++ {
		tt.Frame()
	}
	if !tt.HasText("加载失败：") {
		t.Fatal("expected error message after failed paused list query")
	}
	stub.mu.Lock()
	errCalls := stub.calls
	stub.mu.Unlock()
	if errCalls != 1 {
		t.Fatalf("error state hammered backend (%d calls), want 1", errCalls)
	}

	// Clicking 重试 reloads cleanly and renders the item.
	if err := tt.Click("重试加载已暂停自动补全列表"); err != nil {
		t.Fatalf("click 重试: %v", err)
	}
	if !drainUntil(2*time.Second, func() bool {
		return !app.isPending("paused-recheck-list") && app.fs().pausedRecheckErr == "" && len(app.fs().pausedRecheckItems) == 1
	}) {
		t.Fatal("timed out waiting for retry dispatch")
	}
	tt.Frame()
	if !tt.HasText("异步加载暂停条目") {
		t.Fatal("retry should render loaded paused item 异步加载暂停条目")
	}
	stub.mu.Lock()
	totalCalls := stub.calls
	stub.mu.Unlock()
	if totalCalls != 2 {
		t.Fatalf("total paused list queries = %d, want 2", totalCalls)
	}
}
