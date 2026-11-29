package service

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
)

func insertSynthDownloadTaskRow(
	t *testing.T,
	dataDir string,
	taskID, siteName, kind, source, targetID, status, pauseReason, errKind, errMsg, itemKey, itemDir string,
) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatalf("open library.db: %v", err)
	}
	defer db.Close()
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES (?, ?, ?, ?, ?, 0, 1, ?, '',
			0, '500000001', 'SynthAuthor', '', '', 0,
			?, ?, ?, ?, '',
			0, 0, 0, ?, ?,
			'[]', '[]', ?, ?, '')
	`, taskID, siteName, kind, source, targetID, "Synth "+taskID, status, pauseReason, errKind, errMsg, itemKey, itemDir, now, now)
	if err != nil {
		t.Fatalf("insert task %s: %v", taskID, err)
	}
}

func saveSynthMediaItem(t *testing.T, b *Backend, subPath string, meta library.ItemMetadata, files map[string][]byte) library.ItemMetadata {
	t.Helper()
	itemDir := filepath.Join(b.GetSettings().CacheDir, subPath)
	for rel, data := range files {
		full := filepath.Join(itemDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("mkdir %s: %v", full, err)
		}
		if err := os.WriteFile(full, data, 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	saved, err := b.lib.SaveItem(itemDir, meta)
	if err != nil {
		t.Fatalf("SaveItem(%s): %v", subPath, err)
	}
	return saved
}

func TestKeepLocalAndDismissTaskCompleteAndPartialAndValidation(t *testing.T) {
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_KL_1; DedeUserID=778899; bili_jct=SYNTH_JCT_1", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	// 1. Intact complete local item with [degraded] failed task.
	imgBytes := []byte("synthetic-jpg-payload-intact")
	completeItem := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000001001", library.ItemMetadata{
		Site:   "weibo",
		Kind:   "dynamic",
		ID:     "dynamic:5000000000001001",
		Status: "complete",
		Title:  "完整本地微博",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes))}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "pic001", Image: "images/01.jpg"},
		},
	}, map[string][]byte{"images/01.jpg": imgBytes})
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-deg-complete", "weibo", "dynamic", "queue", "5000000000001001",
		"failed", "", "degraded", "远端内容已降级", completeItem.ItemKey, completeItem.ItemDir)

	// 2. Partial local item with [degraded] failed task.
	partialItem := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000001002", library.ItemMetadata{
		Site:   "weibo",
		Kind:   "dynamic",
		ID:     "dynamic:5000000000001002",
		Status: "partial",
		Title:  "部分本地微博",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes))}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "pic001", Image: "images/01.jpg"},
			{Index: 2, Kind: "image", MediaID: "pic002", Image: ""},
		},
		Missing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "图片已在源站失效"}},
	}, map[string][]byte{"images/01.jpg": imgBytes})
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-deg-partial", "weibo", "dynamic", "queue", "5000000000001002",
		"failed", "", "degraded", "图片已在源站失效", partialItem.ItemKey, partialItem.ItemDir)

	// 3. Active queued task and failed task without local item -> must reject cleanly.
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-active", "weibo", "dynamic", "queue", "5000000000001003",
		"queued", "", "", "", "weibo:dynamic:5000000000001003", "")
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-no-local", "weibo", "dynamic", "queue", "5000000000001004",
		"failed", "", "degraded", "远端降级", "weibo:dynamic:5000000000001004", "")

	if err := b.KeepLocalAndDismissTask("dl-active"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("KeepLocalAndDismissTask(queued) err = %v, want bad_request", err)
	}
	if err := b.KeepLocalAndDismissTask("dl-no-local"); err == nil || !strings.Contains(err.Error(), "本机没有对应的已缓存条目") {
		t.Fatalf("KeepLocalAndDismissTask(no local) err = %v, want 本机没有对应的已缓存条目", err)
	}
	if err := b.KeepLocalAndDismissTask("dl-missing-id"); !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("KeepLocalAndDismissTask(not found) err = %v, want unavailable", err)
	}

	var mu sync.Mutex
	var events []Event
	unsub := b.SubscribeEvents(func(ev Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	defer unsub()

	// Execute on complete item.
	if err := b.KeepLocalAndDismissTask("dl-deg-complete"); err != nil {
		t.Fatalf("KeepLocalAndDismissTask(complete): %v", err)
	}
	gotComplete, ok, err := b.GetLibraryItem(completeItem.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem(complete): ok=%v err=%v", ok, err)
	}
	if !gotComplete.SkipAutoRecheck || gotComplete.RecheckedAt == "" || gotComplete.Status != "complete" {
		t.Fatalf("updated complete item = %+v, want SkipAutoRecheck=true RecheckedAt!='' Status=complete", gotComplete)
	}
	if raw, err := os.ReadFile(filepath.Join(completeItem.ItemDir, "images", "01.jpg")); err != nil || string(raw) != string(imgBytes) {
		t.Fatalf("media file mutated or missing: err=%v len=%d", err, len(raw))
	}
	if _, exists, _ := b.TaskDetail("dl-deg-complete"); exists {
		t.Fatalf("expected task dl-deg-complete to be removed")
	}

	mu.Lock()
	libCount, taskCount := 0, 0
	for _, ev := range events {
		if ev.Type == EventLibraryChanged {
			libCount++
		}
		if ev.Type == EventTaskUpdated {
			taskCount++
		}
	}
	events = nil
	mu.Unlock()
	if libCount != 1 || taskCount != 1 {
		t.Fatalf("single KeepLocalAndDismissTask events: lib=%d task=%d, want 1, 1", libCount, taskCount)
	}

	// Execute on partial item -> promotes partial to complete, moves Missing -> IgnoredMissing.
	if err := b.KeepLocalAndDismissTask("dl-deg-partial"); err != nil {
		t.Fatalf("KeepLocalAndDismissTask(partial): %v", err)
	}
	gotPartial, ok, err := b.GetLibraryItem(partialItem.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem(partial): ok=%v err=%v", ok, err)
	}
	if gotPartial.Status != "complete" || !gotPartial.SkipAutoRecheck || len(gotPartial.Missing) != 0 || len(gotPartial.IgnoredMissing) != 1 || gotPartial.IgnoredMissing[0].Item != "images/02.jpg" {
		t.Fatalf("updated partial item = %+v", gotPartial)
	}
	if dot := b.States([]string{partialItem.ItemKey})[partialItem.ItemKey]; dot.Dot != "green" {
		t.Fatalf("dot state after KeepLocalAndDismissTask = %+v, want green", dot)
	}
}

func TestKeepLocalAllDegradedTasksCoalescesEventsAndSkipsMissingLocal(t *testing.T) {
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_KL_ALL; DedeUserID=778899; bili_jct=SYNTH_JCT_ALL", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	imgBytes := []byte("synthetic-img-bytes")
	item1 := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000002001", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000002001", Status: "complete", Title: "Degraded 1",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes))}},
	}, map[string][]byte{"images/01.jpg": imgBytes})
	item2 := saveSynthMediaItem(t, b, "x/900000001/posts/1900000000000002002", library.ItemMetadata{
		Site: "x", Kind: "dynamic", ID: "dynamic:1900000000000002002", Status: "partial", Title: "Degraded 2",
		Author:  library.ItemAuthor{Site: "x", UID: "900000001", Name: "SynthX"},
		Media:   []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes))}},
		Missing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "unavailable"}},
	}, map[string][]byte{"images/01.jpg": imgBytes})

	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-deg-1", "weibo", "dynamic", "queue", "5000000000002001", "failed", "", "degraded", "降级 1", item1.ItemKey, item1.ItemDir)
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-deg-2", "x", "dynamic", "queue", "1900000000000002002", "failed", "", "degraded", "降级 2", item2.ItemKey, item2.ItemDir)
	// Degraded task with no local item -> skipped cleanly, does not fail batch.
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-deg-orphan", "weibo", "dynamic", "queue", "5000000000002099", "failed", "", "degraded", "无本地", "weibo:dynamic:5000000000002099", "")
	// Non-degraded failed task -> untouched.
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-net-fail", "weibo", "dynamic", "queue", "5000000000002003", "failed", "", "network", "网络错误", "weibo:dynamic:5000000000002003", "")

	var mu sync.Mutex
	libEvents, taskEvents := 0, 0
	unsub := b.SubscribeEvents(func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		switch ev.Type {
		case EventLibraryChanged:
			libEvents++
		case EventTaskUpdated:
			taskEvents++
		}
	})
	defer unsub()

	n, err := b.KeepLocalAllDegradedTasks()
	if err != nil {
		t.Fatalf("KeepLocalAllDegradedTasks: %v", err)
	}
	if n != 2 {
		t.Fatalf("resolved = %d, want 2", n)
	}
	mu.Lock()
	gotLib, gotTask := libEvents, taskEvents
	mu.Unlock()
	if gotLib != 1 || gotTask != 1 {
		t.Fatalf("coalesced event counts lib=%d task=%d, want 1, 1 (LESSONS #171)", gotLib, gotTask)
	}

	// Both degraded-with-local tasks removed and marked SkipAutoRecheck.
	for _, id := range []string{"dl-deg-1", "dl-deg-2"} {
		if _, ok, _ := b.TaskDetail(id); ok {
			t.Fatalf("expected %s to be removed", id)
		}
	}
	// Orphan degraded and non-degraded tasks remain untouched.
	for _, id := range []string{"dl-deg-orphan", "dl-net-fail"} {
		if _, ok, _ := b.TaskDetail(id); !ok {
			t.Fatalf("expected %s to remain", id)
		}
	}
	if m2, ok, _ := b.GetLibraryItem(item2.ItemKey); !ok || m2.Status != "complete" || !m2.SkipAutoRecheck || len(m2.IgnoredMissing) != 1 || len(m2.Missing) != 0 {
		t.Fatalf("item2 after batch = %+v", m2)
	}

	// Second call resolves 0 and emits 0 additional events.
	n2, err := b.KeepLocalAllDegradedTasks()
	if err != nil || n2 != 0 {
		t.Fatalf("second KeepLocalAllDegradedTasks = (%d, %v), want (0, nil)", n2, err)
	}
	mu.Lock()
	gotLib2, gotTask2 := libEvents, taskEvents
	mu.Unlock()
	if gotLib2 != 1 || gotTask2 != 1 {
		t.Fatalf("expected 0 events when 0 resolved, got lib=%d task=%d", gotLib2, gotTask2)
	}
}

func TestAcceptPartialTaskMultiFileAndZeroMediaStub(t *testing.T) {
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_AP_1; DedeUserID=778899; bili_jct=SYNTH_JCT_AP", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	imgBytes := []byte("synthetic-still-img")
	multiItem := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000003001", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000003001", Status: "partial", Title: "部分实况微博",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes))}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "motion", MediaID: "lp01", Image: "images/01.jpg", Motion: ""},
		},
		Missing: []library.MissingRecord{{Item: "images/01_live.mp4", Reason: "实况片段下载失败 (unavailable)"}},
	}, map[string][]byte{"images/01.jpg": imgBytes})
	// Drop a .part temp file owned by the partial task (dl.Remove cleans owned .part temps only, INV-09).
	partFile := filepath.Join(multiItem.ItemDir, "images", "01_live.mp4.part")
	if err := os.WriteFile(partFile, []byte("incomplete"), 0o600); err != nil {
		t.Fatalf("write .part: %v", err)
	}
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-part-multi", "weibo", "dynamic", "manual", "5000000000003001",
		"partial", "", "", "第 01 张实况片段下载失败 (unavailable)", multiItem.ItemKey, multiItem.ItemDir)
	db, err := sql.Open("sqlite", filepath.Join(h.loc.DataDir, "library.db"))
	if err != nil {
		t.Fatalf("open library.db: %v", err)
	}
	if _, err := db.Exec(`UPDATE download_tasks SET files_json = ? WHERE task_id = 'dl-part-multi'`,
		`[{"owned":true,"role":"motion","path":"images/01_live.mp4","status":"failed","error":"unavailable"}]`); err != nil {
		_ = db.Close()
		t.Fatalf("update files_json: %v", err)
	}
	_ = db.Close()

	// Zero-media partial stub (all media expired upstream, text-only snapshot kept).
	zeroItem := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000003002", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000003002", Status: "partial", Title: "纯文字残缺微博", Text: "正文保留",
		Author:  library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Missing: []library.MissingRecord{{Item: "images/01.jpg", Reason: "图片已在源站失效"}, {Item: "images/01_live.mp4", Reason: "实况片段下载失败 (unavailable)"}},
	}, nil)
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-part-zero", "weibo", "dynamic", "queue", "5000000000003002",
		"partial", "", "", "第 01 张实况静帧：图片已在源站失效 等 2 项未完成", zeroItem.ItemKey, zeroItem.ItemDir)

	if err := b.AcceptPartialTask("dl-part-multi"); err != nil {
		t.Fatalf("AcceptPartialTask(multi): %v", err)
	}
	gotMulti, ok, err := b.GetLibraryItem(multiItem.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem(multi): ok=%v err=%v", ok, err)
	}
	if gotMulti.Status != "complete" || !gotMulti.SkipAutoRecheck || len(gotMulti.Missing) != 0 || len(gotMulti.IgnoredMissing) != 1 {
		t.Fatalf("multi item after accept = %+v", gotMulti)
	}
	if _, exists, _ := b.TaskDetail("dl-part-multi"); exists {
		t.Fatalf("expected dl-part-multi task removed")
	}
	if _, statErr := os.Stat(partFile); !os.IsNotExist(statErr) {
		t.Fatalf("expected .part file cleaned, statErr=%v", statErr)
	}
	if dot := b.States([]string{multiItem.ItemKey})[multiItem.ItemKey]; dot.Dot != "green" {
		t.Fatalf("dot state after AcceptPartialTask(multi) = %+v, want green", dot)
	}

	if err := b.AcceptPartialTask("dl-part-zero"); err != nil {
		t.Fatalf("AcceptPartialTask(zero-media): %v", err)
	}
	gotZero, ok, err := b.GetLibraryItem(zeroItem.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem(zero): ok=%v err=%v", ok, err)
	}
	if gotZero.Status != "complete" || !gotZero.SkipAutoRecheck || len(gotZero.Missing) != 0 || len(gotZero.IgnoredMissing) != 2 {
		t.Fatalf("zero-media item after accept = %+v", gotZero)
	}
	if dot := b.States([]string{zeroItem.ItemKey})[zeroItem.ItemKey]; dot.Dot != "green" {
		t.Fatalf("dot state after AcceptPartialTask(zero) = %+v, want green", dot)
	}
}

func TestIgnoreTaskAndExcludeAutoCacheAndManualClear(t *testing.T) {
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_EX_1; DedeUserID=778899; bili_jct=SYNTH_JCT_EX", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie(bilibili): st=%+v err=%v", st, err)
	}

	itemKey := "bilibili:dynamic:9000000000004001"
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-excl-1", "bilibili", "dynamic", "queue", "9000000000004001",
		"failed", "", "forbidden", "权限不足 https://i0.hdslb.com/synth.jpg?token=SECRET", itemKey, "")
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-excl-running", "bilibili", "dynamic", "queue", "9000000000004002",
		"running", "", "", "", "bilibili:dynamic:9000000000004002", "")

	if err := b.IgnoreTaskAndExcludeAutoCache("dl-excl-running"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("IgnoreTaskAndExcludeAutoCache(running) err = %v, want bad_request", err)
	}

	var mu sync.Mutex
	libEvents, taskEvents := 0, 0
	unsub := b.SubscribeEvents(func(ev Event) {
		mu.Lock()
		defer mu.Unlock()
		switch ev.Type {
		case EventLibraryChanged:
			libEvents++
		case EventTaskUpdated:
			taskEvents++
		}
	})
	defer unsub()

	if err := b.IgnoreTaskAndExcludeAutoCache("dl-excl-1"); err != nil {
		t.Fatalf("IgnoreTaskAndExcludeAutoCache: %v", err)
	}
	if _, exists, _ := b.TaskDetail("dl-excl-1"); exists {
		t.Fatalf("expected dl-excl-1 removed")
	}
	mu.Lock()
	gotLib, gotTask := libEvents, taskEvents
	mu.Unlock()
	if gotLib != 0 || gotTask != 1 {
		t.Fatalf("IgnoreTaskAndExcludeAutoCache events lib=%d task=%d, want 0, 1", gotLib, gotTask)
	}

	// Excluded in updates.db and skipped by queueShouldCache and cacheQueueManager sweeps.
	if excluded, err := b.subs.IsCacheExcluded(itemKey); err != nil || !excluded {
		t.Fatalf("IsCacheExcluded = (%v, %v), want (true, nil)", excluded, err)
	}
	if b.queueShouldCache(itemKey, library.DotState{Key: itemKey, Dot: "none"}) {
		t.Fatalf("queueShouldCache should return false for excluded item %s", itemKey)
	}

	// Verify cacheQueueManager skips excluded candidate during page scan without invoking enqueue.
	var excludedEnqueued, normalEnqueued bool
	normalKey := "bilibili:dynamic:9000000000004099"
	entry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:     "q-excl-test",
			Site:   string(site.Bilibili),
			User:   "1001",
			List:   "dynamics",
			Origin: QueueOriginFullCache,
			Status: CacheQueueRunning,
		},
		rt: cacheQueueRuntime{
			seenKeys:   map[string]bool{},
			pageLoaded: true,
			pageItems: []queueCandidate{
				{
					key:   itemKey,
					title: "excluded item",
					enqueue: func(context.Context) (queueEnqueued, error) {
						excludedEnqueued = true
						return queueEnqueued{itemKey: itemKey}, nil
					},
				},
				{
					key:   normalKey,
					title: "normal item",
					enqueue: func(context.Context) (queueEnqueued, error) {
						normalEnqueued = true
						return queueEnqueued{itemKey: normalKey}, nil
					},
				},
			},
		},
	}
	b.queue.mu.Lock()
	b.queue.advanceCandidateStep(ctx, site.Bilibili, entry)
	if excludedEnqueued {
		t.Fatalf("cacheQueueManager must skip excluded item %s without calling enqueue", itemKey)
	}
	if !normalEnqueued {
		t.Fatalf("cacheQueueManager should still enqueue non-excluded item %s", normalKey)
	}

	// Explicit manual cache clears cache_exclusions so manual caching re-enables the item!
	_, err := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
		DynamicID: "9000000000004001",
		Source:    "manual",
		Item: &bilibili.DynamicItem{
			ID:     "9000000000004001",
			Type:   "DYNAMIC_TYPE_WORD",
			Text:   "手动重新缓存",
			Author: bilibili.AuthorInfo{Mid: 1001, Name: "SynthUP"},
		},
	})
	if err != nil {
		t.Fatalf("EnqueueDynamicCache(manual): %v", err)
	}
	if excluded, err := b.subs.IsCacheExcluded(itemKey); err != nil || excluded {
		t.Fatalf("after manual EnqueueDynamicCache, IsCacheExcluded = (%v, %v), want (false, nil)", excluded, err)
	}
}

func TestDeleteLibraryItemAndBatchCleanUpNonActiveTasksOnly(t *testing.T) {
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_DEL_1; DedeUserID=778899; bili_jct=SYNTH_JCT_DEL", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	img := []byte("synth-del-bytes")
	it1 := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000005001", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000005001", Status: "partial", Title: "Del 1",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
	}, map[string][]byte{"images/01.jpg": img})
	it2 := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000005002", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000005002", Status: "complete", Title: "Del 2",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
	}, map[string][]byte{"images/01.jpg": img})
	it3 := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000005003", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000005003", Status: "complete", Title: "Del 3",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
	}, map[string][]byte{"images/01.jpg": img})

	// Item 1: failed + partial (removed) + queued + completed (preserved).
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-del1-fail", "weibo", "dynamic", "queue", "5000000000005001", "failed", "", "degraded", "err", it1.ItemKey, it1.ItemDir)
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-del1-part", "weibo", "dynamic", "queue", "5000000000005001", "partial", "", "", "part", it1.ItemKey, it1.ItemDir)
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-del1-queued", "weibo", "dynamic", "manual", "5000000000005001", "queued", "", "", "", it1.ItemKey, it1.ItemDir)
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-del1-done", "weibo", "dynamic", "manual", "5000000000005001", "completed", "", "", "", it1.ItemKey, it1.ItemDir)

	// Item 2 & 3: batch delete with non-active tasks -> ONE coalesced EventTaskUpdated.
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-del2-fail", "weibo", "dynamic", "queue", "5000000000005002", "failed", "", "network", "err", it2.ItemKey, it2.ItemDir)
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-del3-cancel", "weibo", "dynamic", "queue", "5000000000005003", "canceled", "", "", "", it3.ItemKey, it3.ItemDir)

	var mu sync.Mutex
	taskEvents := 0
	unsub := b.SubscribeEvents(func(ev Event) {
		if ev.Type == EventTaskUpdated {
			mu.Lock()
			taskEvents++
			mu.Unlock()
		}
	})
	defer unsub()

	if err := b.DeleteLibraryItem(it1.ItemKey, true); err != nil {
		t.Fatalf("DeleteLibraryItem: %v", err)
	}
	if _, ok, _ := b.TaskDetail("dl-del1-fail"); ok {
		t.Fatalf("expected failed orphan task removed on DeleteLibraryItem")
	}
	if _, ok, _ := b.TaskDetail("dl-del1-part"); ok {
		t.Fatalf("expected partial orphan task removed on DeleteLibraryItem")
	}
	if _, ok, _ := b.TaskDetail("dl-del1-queued"); !ok {
		t.Fatalf("active queued task must NOT be removed on DeleteLibraryItem")
	}
	if _, ok, _ := b.TaskDetail("dl-del1-done"); !ok {
		t.Fatalf("completed task must NOT be removed on DeleteLibraryItem")
	}
	mu.Lock()
	ev1 := taskEvents
	taskEvents = 0
	mu.Unlock()
	if ev1 != 1 {
		t.Fatalf("DeleteLibraryItem taskEvents = %d, want 1", ev1)
	}

	if _, err := b.DeleteLibraryItems([]string{it2.ItemKey, it3.ItemKey}, true); err != nil {
		t.Fatalf("DeleteLibraryItems: %v", err)
	}
	if _, ok, _ := b.TaskDetail("dl-del2-fail"); ok {
		t.Fatalf("expected dl-del2-fail removed on batch delete")
	}
	if _, ok, _ := b.TaskDetail("dl-del3-cancel"); ok {
		t.Fatalf("expected dl-del3-cancel removed on batch delete")
	}
	mu.Lock()
	evBatch := taskEvents
	mu.Unlock()
	if evBatch != 1 {
		t.Fatalf("DeleteLibraryItems coalesced taskEvents = %d, want 1", evBatch)
	}
}

func TestSkipAutoRecheckShortCircuitsAllInspectAndBackfillAndClearsOnManualCompletion(t *testing.T) {
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_SKIP_1; DedeUserID=778899; bili_jct=SYNTH_JCT_SKIP", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	// 1. All 5 inspect*Cached* functions must return inspectSkipNoOp when SkipAutoRecheck == true,
	// including every Weibo fall-through trigger (mediaAbbreviated && std<4, NeedsCompletion, empty Motion, NoWM, EditHistory).
	wbMeta := library.ItemMetadata{
		Site:                 "weibo",
		Kind:                 "dynamic",
		ID:                   "dynamic:5000000000006001",
		ItemKey:              "weibo:dynamic:5000000000006001",
		Status:               "partial",
		CacheStandardVersion: 1,
		SkipAutoRecheck:      true,
		Missing:              []library.MissingRecord{{Item: "images/02.jpg", Reason: "forbidden"}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "motion", MediaID: "lp01", Image: "images/01.jpg", Motion: ""},
		},
	}
	wbPostAbbrev := weibo.Post{
		Mid:             "5000000000006001",
		Text:            "正文编辑过",
		EditCount:       2,
		MediaIncomplete: true,
		Images: []weibo.ImageAsset{
			{Index: 1, PicID: "lp01", Kind: weibo.MediaKindLivePhoto, URL: "https://wx1.sinaimg.cn/large/lp01.jpg", MotionURL: "https://video.weibo.com/media/play?livephoto=synth"},
		},
	}
	if dec := b.inspectWeiboCachedPostDeferred(wbPostAbbrev, wbMeta, "full_cache"); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectWeiboCachedPostDeferred(abbreviated, SkipAutoRecheck) = %v, want inspectSkipNoOp", dec.action)
	}
	wbPostFull := wbPostAbbrev
	wbPostFull.MediaIncomplete = false
	if dec := b.inspectWeiboCachedPostDeferred(wbPostFull, wbMeta, "full_cache"); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectWeiboCachedPostDeferred(full, SkipAutoRecheck) = %v, want inspectSkipNoOp", dec.action)
	}

	dyMeta := library.ItemMetadata{
		Site:                 "douyin",
		Kind:                 "dynamic",
		ID:                   "dynamic:7300000000006002",
		ItemKey:              "douyin:dynamic:7300000000006002",
		Status:               "partial",
		CacheStandardVersion: 1,
		SkipAutoRecheck:      true,
		Missing:              []library.MissingRecord{{Item: "images/01_live.mp4", Reason: "unavailable"}},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "motion", Image: "images/01.jpg", Motion: ""}},
	}
	dyDetail := douyin.WorkDetail{
		ID:   "7300000000006002",
		Kind: douyin.WorkKindNote,
		Pages: []douyin.NotePage{{
			Index:       1,
			Kind:        douyin.NotePageLivePhoto,
			VideoStream: &douyin.SelectedVODStream{URLs: []string{"https://example.invalid/live.mp4"}},
		}},
	}
	if dec := b.inspectDouyinCachedWorkDeferred(dyDetail, dyMeta, "full_cache", "MS4w_SYNTH", "SynthDY"); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectDouyinCachedWorkDeferred(SkipAutoRecheck) = %v, want inspectSkipNoOp", dec.action)
	}

	xMeta := library.ItemMetadata{
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:1900000000000006003",
		ItemKey:              "x:dynamic:1900000000000006003",
		Status:               "partial",
		CacheStandardVersion: 1,
		SkipAutoRecheck:      true,
		Missing:              []library.MissingRecord{{Item: "images/01.jpg", Reason: "unavailable"}},
	}
	xPost := x.Post{
		ID:    "1900000000000006003",
		Text:  "Updated X post",
		Media: []x.MediaItem{{Kind: x.MediaKindPhoto, MediaKey: "3_6003", ImageURL: "https://example.invalid/p.jpg"}},
	}
	if dec := b.inspectXCachedPostDeferred(xPost, xMeta, "full_cache"); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectXCachedPostDeferred(SkipAutoRecheck) = %v, want inspectSkipNoOp", dec.action)
	}

	biliDynMeta := library.ItemMetadata{
		Site:                 "bilibili",
		Kind:                 "dynamic",
		ID:                   "dynamic:9000000000006004",
		ItemKey:              "bilibili:dynamic:9000000000006004",
		Status:               "partial",
		CacheStandardVersion: 1,
		SkipAutoRecheck:      true,
		Missing:              []library.MissingRecord{{Item: "images/01_live.mp4", Reason: "unavailable"}},
	}
	biliDyn := bilibili.DynamicItem{
		ID:   "9000000000006004",
		Text: "Updated Bili dynamic",
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(biliDyn, biliDynMeta, "full_cache"); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectBilibiliCachedDynamicDeferred(SkipAutoRecheck) = %v, want inspectSkipNoOp", dec.action)
	}

	biliVidMeta := library.ItemMetadata{
		Site:                 "bilibili",
		Kind:                 "video",
		ID:                   "video:BV1SkipVid001",
		ItemKey:              "bilibili:video:BV1SkipVid001",
		Status:               "partial",
		CacheStandardVersion: 1,
		SkipAutoRecheck:      true,
		Missing:              []library.MissingRecord{{Item: "P01.danmaku.xml", Reason: "network"}},
	}
	biliVid := bilibili.UserVideoItem{BVID: "BV1SkipVid001", Title: "Changed Title", DurationSec: 999}
	if dec := b.inspectBilibiliCachedVideo(biliVid, biliVidMeta, "full_cache", 1001); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectBilibiliCachedVideo(SkipAutoRecheck) = %v, want inspectSkipNoOp", dec.action)
	}

	// 2. Backfill scans & BackfillSummary must skip SkipAutoRecheck items across all 4 sites.
	img := []byte("synth-backfill-skip")
	savedWB := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000006010", library.ItemMetadata{
		Site:                 "weibo",
		Kind:                 "dynamic",
		ID:                   "dynamic:5000000000006010",
		Status:               "complete",
		Title:                "Weibo skip backfill",
		Text:                 "看这个 https://t.cn/A6SynthLink",
		CacheStandardVersion: 1,
		EditCount:            2,
		SkipAutoRecheck:      true,
		Author:               library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "pic10", Image: "images/01.jpg"}},
	}, map[string][]byte{"images/01.jpg": img})
	savedBili := saveSynthMediaItem(t, b, "bilibili/1001/videos/BV1SkipBF0001", library.ItemMetadata{
		Site:                 "bilibili",
		Kind:                 "video",
		ID:                   "video:BV1SkipBF0001",
		Status:               "complete",
		Title:                "Bili skip backfill",
		CacheStandardVersion: 1,
		SkipAutoRecheck:      true,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "SynthUP"},
		Media:                []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(img))}, {Role: "danmaku", Path: "P01.danmaku.xml", Bytes: int64(len(img))}},
		Parts:                []library.VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4", Danmaku: "P01.danmaku.xml", DanmakuState: "saved", SubtitleState: "skipped"}},
		IgnoredMissing: []library.MissingRecord{
			{Item: "P01.danmaku.xml", Reason: "network"},
			{Item: "P02.mp4", Reason: "unavailable"},
		},
	}, map[string][]byte{"P01.mp4": img, "P01.danmaku.xml": img})

	if sum, err := b.BackfillSummary(); err != nil || sum.TotalItems != 0 {
		t.Fatalf("BackfillSummary with only SkipAutoRecheck items = (%+v, %v), want TotalItems=0", sum, err)
	}
	if _, err := b.StartBackfill(ctx); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("StartBackfill with only SkipAutoRecheck items err = %v, want bad_request", err)
	}
	if b.queueShouldCache(savedWB.ItemKey, library.DotState{Key: savedWB.ItemKey, Dot: "red"}) {
		t.Fatalf("queueShouldCache should skip SkipAutoRecheck item")
	}

	// 3. Explicit manual re-cache completion clears SkipAutoRecheck and prunes recovered IgnoredMissing
	// (P01.danmaku.xml is now present -> pruned; P02.mp4 still absent -> preserved).
	b.reconcileManualTaskCompletion(download.Task{
		TaskID:  "dl-manual-recache",
		Site:    "bilibili",
		Kind:    "supplement",
		Source:  "manual",
		ItemKey: savedBili.ItemKey,
		Status:  "completed",
	})
	afterManual, ok, err := b.GetLibraryItem(savedBili.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem after manual completion: ok=%v err=%v", ok, err)
	}
	if afterManual.SkipAutoRecheck {
		t.Fatalf("expected SkipAutoRecheck cleared after manual completion")
	}
	if len(afterManual.IgnoredMissing) != 1 || afterManual.IgnoredMissing[0].Item != "P02.mp4" {
		t.Fatalf("expected recovered P01.danmaku.xml pruned and P02.mp4 kept, got %+v", afterManual.IgnoredMissing)
	}

	// Automatic task completion must NOT clear SkipAutoRecheck.
	b.reconcileManualTaskCompletion(download.Task{
		TaskID:  "dl-auto-task",
		Site:    "weibo",
		Kind:    "dynamic",
		Source:  "queue",
		ItemKey: savedWB.ItemKey,
		Status:  "completed",
	})
	afterAuto, _, _ := b.GetLibraryItem(savedWB.ItemKey)
	if !afterAuto.SkipAutoRecheck {
		t.Fatalf("automatic task must NOT clear SkipAutoRecheck")
	}
}

func TestCanReuseWeiboPostPlanRejectsEmptyLivePhotoMotionURL(t *testing.T) {
	basePost := func() *weibo.Post {
		return &weibo.Post{
			Mid:             "5000000000007001",
			Author:          weibo.AuthorSummary{UID: "500000001"},
			Text:            "实况图测试",
			LongTextFetched: true,
			Images: []weibo.ImageAsset{
				{
					Index:     1,
					PicID:     "synthlp01",
					Kind:      weibo.MediaKindLivePhoto,
					URL:       "https://wx1.sinaimg.cn/large/synthlp01.jpg",
					MotionURL: "https://video.weibo.com/media/play?livephoto=synth01",
				},
			},
		}
	}

	if !canReuseWeiboPostPlan(basePost()) {
		t.Fatalf("expected LivePhoto post with MotionURL to be reusable")
	}

	emptyTop := basePost()
	emptyTop.Images[0].MotionURL = "   "
	if canReuseWeiboPostPlan(emptyTop) {
		t.Fatalf("expected LivePhoto post with empty MotionURL to be rejected by canReuseWeiboPostPlan")
	}

	emptyRT := &weibo.Post{
		Mid:             "5000000000007002",
		Author:          weibo.AuthorSummary{UID: "500000001"},
		IsRetweet:       true,
		LongTextFetched: true,
		Retweeted: &weibo.Post{
			Mid:             "5000000000007001",
			Author:          weibo.AuthorSummary{UID: "500000002"},
			LongTextFetched: true,
			Images: []weibo.ImageAsset{
				{
					Index:     1,
					PicID:     "synthlp02",
					Kind:      weibo.MediaKindLivePhoto,
					URL:       "https://wx1.sinaimg.cn/large/synthlp02.jpg",
					MotionURL: "",
				},
			},
		},
	}
	if canReuseWeiboPostPlan(emptyRT) {
		t.Fatalf("expected retweeted LivePhoto with empty MotionURL to be rejected by canReuseWeiboPostPlan")
	}
}

func TestKeepLocalAndAcceptPartialMultiPartEmptyMissingTurnsGreen(t *testing.T) {
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_MP_1; DedeUserID=778899; bili_jct=SYNTH_JCT_MP", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	mp4 := []byte("synthetic-mp4-part-1")

	// 1. AcceptPartialTask on multi-part Bilibili video with ExpectedPages=[1,2], Parts=[P01], Status="partial", Missing=nil.
	itAccept := saveSynthMediaItem(t, b, "bilibili/20001/videos/BV1mpAccept01", library.ItemMetadata{
		Site:          "bilibili",
		Kind:          "video",
		ID:            "video:BV1mpAccept01",
		Status:        "partial",
		Title:         "Multi-part partial accept empty missing",
		Author:        library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "SynthUP"},
		ExpectedPages: []int{1, 2},
		Parts:         []library.VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4"}},
		Media:         []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4))}},
	}, map[string][]byte{"P01.mp4": mp4})
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-mp-accept", "bilibili", "video", "manual", "BV1mpAccept01", "partial", "", "", "P02 failed", itAccept.ItemKey, itAccept.ItemDir)

	if err := b.AcceptPartialTask("dl-mp-accept"); err != nil {
		t.Fatalf("AcceptPartialTask: %v", err)
	}
	gotAccept, ok, err := b.lib.GetItem(itAccept.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(accept): ok=%v err=%v", ok, err)
	}
	if gotAccept.Status != "complete" || !gotAccept.SkipAutoRecheck || library.NeedsCompletion(gotAccept) {
		t.Fatalf("AcceptPartialTask multi-part state = status=%q skip=%v needsCompletion=%v", gotAccept.Status, gotAccept.SkipAutoRecheck, library.NeedsCompletion(gotAccept))
	}
	if dot := library.ComputeDotState(gotAccept); dot.Dot != "green" {
		t.Fatalf("AcceptPartialTask multi-part dot = %+v, want green", dot)
	}
	if len(gotAccept.IgnoredMissing) != 1 || gotAccept.IgnoredMissing[0].Item != "page_02" {
		t.Fatalf("AcceptPartialTask multi-part IgnoredMissing = %+v, want synthesized page_02", gotAccept.IgnoredMissing)
	}

	// 2. KeepLocalAndDismissTask on multi-part Bilibili video with ExpectedPages=[1,2], Parts=[P01], Status="partial", Missing=nil.
	itKeep := saveSynthMediaItem(t, b, "bilibili/20001/videos/BV1mpKeep0002", library.ItemMetadata{
		Site:          "bilibili",
		Kind:          "video",
		ID:            "video:BV1mpKeep0002",
		Status:        "partial",
		Title:         "Multi-part keep-local empty missing",
		Author:        library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "SynthUP"},
		ExpectedPages: []int{1, 2},
		Parts:         []library.VideoPartRecord{{Page: 1, CID: 201, File: "P01.mp4"}},
		Media:         []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4))}},
	}, map[string][]byte{"P01.mp4": mp4})
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-mp-keep", "bilibili", "video", "manual", "BV1mpKeep0002", "failed", "", "degraded", "degraded", itKeep.ItemKey, itKeep.ItemDir)

	if err := b.KeepLocalAndDismissTask("dl-mp-keep"); err != nil {
		t.Fatalf("KeepLocalAndDismissTask: %v", err)
	}
	gotKeep, ok, err := b.lib.GetItem(itKeep.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(keep): ok=%v err=%v", ok, err)
	}
	if gotKeep.Status != "complete" || !gotKeep.SkipAutoRecheck || library.NeedsCompletion(gotKeep) {
		t.Fatalf("KeepLocal multi-part state = status=%q skip=%v needsCompletion=%v", gotKeep.Status, gotKeep.SkipAutoRecheck, library.NeedsCompletion(gotKeep))
	}
	if dot := library.ComputeDotState(gotKeep); dot.Dot != "green" {
		t.Fatalf("KeepLocal multi-part dot = %+v, want green", dot)
	}
	if len(gotKeep.IgnoredMissing) != 1 || gotKeep.IgnoredMissing[0].Item != "page_02" {
		t.Fatalf("KeepLocal multi-part IgnoredMissing = %+v, want synthesized page_02", gotKeep.IgnoredMissing)
	}
}
