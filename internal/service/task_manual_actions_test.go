package service

import (
	"context"
	"database/sql"
	"errors"
	"image/color"
	"net/http"
	"net/http/httptest"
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
	t.Parallel()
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
	if !gotComplete.SkipAutoRecheck || gotComplete.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion || gotComplete.RecheckedAt == "" || gotComplete.Status != "complete" {
		t.Fatalf("updated complete item = %+v, want SkipAutoRecheck=true SkipAutoRecheckVersion=%d RecheckedAt!='' Status=complete", gotComplete, library.WeiboCacheStandardVersion)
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
	if gotPartial.Status != "complete" || !gotPartial.SkipAutoRecheck || gotPartial.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion || len(gotPartial.Missing) != 0 || len(gotPartial.IgnoredMissing) != 1 || gotPartial.IgnoredMissing[0].Item != "images/02.jpg" {
		t.Fatalf("updated partial item = %+v", gotPartial)
	}
	if dot := b.States([]string{partialItem.ItemKey})[partialItem.ItemKey]; dot.Dot != "green" {
		t.Fatalf("dot state after KeepLocalAndDismissTask = %+v, want green", dot)
	}
}

func TestKeepLocalAllDegradedTasksCoalescesEventsAndSkipsMissingLocal(t *testing.T) {
	t.Parallel()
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
	if m1, ok, _ := b.GetLibraryItem(item1.ItemKey); !ok || !m1.SkipAutoRecheck || m1.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("item1 after batch = %+v, want SkipAutoRecheckVersion=%d", m1, library.WeiboCacheStandardVersion)
	}
	if m2, ok, _ := b.GetLibraryItem(item2.ItemKey); !ok || m2.Status != "complete" || !m2.SkipAutoRecheck || m2.SkipAutoRecheckVersion != library.XCacheStandardVersion || len(m2.IgnoredMissing) != 1 || len(m2.Missing) != 0 {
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
	t.Parallel()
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
	if gotMulti.Status != "complete" || !gotMulti.SkipAutoRecheck || gotMulti.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion || len(gotMulti.Missing) != 0 || len(gotMulti.IgnoredMissing) != 1 {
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
	if gotZero.Status != "complete" || !gotZero.SkipAutoRecheck || gotZero.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion || len(gotZero.Missing) != 0 || len(gotZero.IgnoredMissing) != 2 {
		t.Fatalf("zero-media item after accept = %+v", gotZero)
	}
	if dot := b.States([]string{zeroItem.ItemKey})[zeroItem.ItemKey]; dot.Dot != "green" {
		t.Fatalf("dot state after AcceptPartialTask(zero) = %+v, want green", dot)
	}
}

func TestIgnoreTaskAndExcludeAutoCacheAndManualClear(t *testing.T) {
	t.Parallel()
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
			seenKeys: map[string]bool{},
		},
		strategy: &creatorListJob{
			state: creatorListState{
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

	// Cached-item branch of IgnoreTaskAndExcludeAutoCache also stamps SkipAutoRecheck + SkipAutoRecheckVersion
	// and publishes EventLibraryChanged alongside EventTaskUpdated.
	cachedImg := []byte("synth-cached-excl")
	cachedItem := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000004055", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000004055", Status: "complete", Title: "已缓存被忽略条目",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(cachedImg))}},
	}, map[string][]byte{"images/01.jpg": cachedImg})
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-excl-cached", "weibo", "dynamic", "queue", "5000000000004055",
		"failed", "", "forbidden", "权限不足", cachedItem.ItemKey, cachedItem.ItemDir)
	mu.Lock()
	libEvents, taskEvents = 0, 0
	mu.Unlock()
	if err := b.IgnoreTaskAndExcludeAutoCache("dl-excl-cached"); err != nil {
		t.Fatalf("IgnoreTaskAndExcludeAutoCache(cached): %v", err)
	}
	gotCached, ok, err := b.GetLibraryItem(cachedItem.ItemKey)
	if err != nil || !ok || !gotCached.SkipAutoRecheck || gotCached.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("cached item after IgnoreTaskAndExcludeAutoCache = ok=%v err=%v skip=%v ver=%d", ok, err, gotCached.SkipAutoRecheck, gotCached.SkipAutoRecheckVersion)
	}
	mu.Lock()
	gotLib2, gotTask2 := libEvents, taskEvents
	mu.Unlock()
	if gotLib2 != 1 || gotTask2 != 1 {
		t.Fatalf("IgnoreTaskAndExcludeAutoCache(cached) events lib=%d task=%d, want 1, 1", gotLib2, gotTask2)
	}
}

func TestDeleteLibraryItemAndBatchCleanUpNonActiveTasksOnly(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_SKIP_1; DedeUserID=778899; bili_jct=SYNTH_JCT_SKIP", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	// 1. All 5 inspect*Cached* functions must return inspectSkipNoOp when actively paused
	// at the current site standard version (SkipAutoRecheck == true && SkipAutoRecheckVersion >= targetStd),
	// including every Weibo fall-through trigger (mediaAbbreviated && std<4, NeedsCompletion, empty Motion, NoWM, EditHistory).
	wbMeta := library.ItemMetadata{
		Site:                   "weibo",
		Kind:                   "dynamic",
		ID:                     "dynamic:5000000000006001",
		ItemKey:                "weibo:dynamic:5000000000006001",
		Status:                 "partial",
		CacheStandardVersion:   1,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("weibo", "dynamic"),
		Missing:                []library.MissingRecord{{Item: "images/02.jpg", Reason: "forbidden"}},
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
		Site:                   "douyin",
		Kind:                   "dynamic",
		ID:                     "dynamic:7300000000006002",
		ItemKey:                "douyin:dynamic:7300000000006002",
		Status:                 "partial",
		CacheStandardVersion:   1,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("douyin", "dynamic"),
		Missing:                []library.MissingRecord{{Item: "images/01_live.mp4", Reason: "unavailable"}},
		NotePages:              []library.NotePageRecord{{Index: 1, Kind: "motion", Image: "images/01.jpg", Motion: ""}},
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
		Site:                   "x",
		Kind:                   "dynamic",
		ID:                     "dynamic:1900000000000006003",
		ItemKey:                "x:dynamic:1900000000000006003",
		Status:                 "partial",
		CacheStandardVersion:   1,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("x", "dynamic"),
		Missing:                []library.MissingRecord{{Item: "images/01.jpg", Reason: "unavailable"}},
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
		Site:                   "bilibili",
		Kind:                   "dynamic",
		ID:                     "dynamic:9000000000006004",
		ItemKey:                "bilibili:dynamic:9000000000006004",
		Status:                 "partial",
		CacheStandardVersion:   1,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "dynamic"),
		Missing:                []library.MissingRecord{{Item: "images/01_live.mp4", Reason: "unavailable"}},
	}
	biliDyn := bilibili.DynamicItem{
		ID:   "9000000000006004",
		Text: "Updated Bili dynamic",
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(biliDyn, biliDynMeta, "full_cache"); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectBilibiliCachedDynamicDeferred(SkipAutoRecheck) = %v, want inspectSkipNoOp", dec.action)
	}

	biliVidMeta := library.ItemMetadata{
		Site:                   "bilibili",
		Kind:                   "video",
		ID:                     "video:BV1SkipVid001",
		ItemKey:                "bilibili:video:BV1SkipVid001",
		Status:                 "partial",
		CacheStandardVersion:   1,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "video"),
		Missing:                []library.MissingRecord{{Item: "P01.danmaku.xml", Reason: "network"}},
	}
	biliVid := bilibili.UserVideoItem{BVID: "BV1SkipVid001", Title: "Changed Title", DurationSec: 999}
	if dec := b.inspectBilibiliCachedVideo(biliVid, biliVidMeta, "full_cache", 1001); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectBilibiliCachedVideo(SkipAutoRecheck) = %v, want inspectSkipNoOp", dec.action)
	}

	// 2. Backfill scans & BackfillSummary must skip actively-paused items across all 4 sites and count PausedAutoRecheckItems.
	img := []byte("synth-backfill-skip")
	savedWB := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000006010", library.ItemMetadata{
		Site:                   "weibo",
		Kind:                   "dynamic",
		ID:                     "dynamic:5000000000006010",
		Status:                 "complete",
		Title:                  "Weibo skip backfill",
		Text:                   "看这个 https://t.cn/A6SynthLink",
		CacheStandardVersion:   1,
		EditCount:              2,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("weibo", "dynamic"),
		Author:                 library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:                  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
		NotePages:              []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "pic10", Image: "images/01.jpg"}},
	}, map[string][]byte{"images/01.jpg": img})
	savedBili := saveSynthMediaItem(t, b, "bilibili/1001/videos/BV1SkipBF0001", library.ItemMetadata{
		Site:                   "bilibili",
		Kind:                   "video",
		ID:                     "video:BV1SkipBF0001",
		Status:                 "complete",
		Title:                  "Bili skip backfill",
		CacheStandardVersion:   1,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "video"),
		Author:                 library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "SynthUP"},
		Media:                  []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(img))}, {Role: "danmaku", Path: "P01.danmaku.xml", Bytes: int64(len(img))}},
		Parts:                  []library.VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4", Danmaku: "P01.danmaku.xml", DanmakuState: "saved", SubtitleState: "skipped"}},
		IgnoredMissing: []library.MissingRecord{
			{Item: "P01.danmaku.xml", Reason: "network"},
			{Item: "P02.mp4", Reason: "unavailable"},
		},
	}, map[string][]byte{"P01.mp4": img, "P01.danmaku.xml": img})

	if sum, err := b.BackfillSummary(); err != nil || sum.TotalItems != 0 || sum.PausedAutoRecheckItems != 2 {
		t.Fatalf("BackfillSummary with only actively paused items = (%+v, %v), want TotalItems=0 PausedAutoRecheckItems=2", sum, err)
	}
	if _, err := b.StartBackfill(ctx); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("StartBackfill with only SkipAutoRecheck items err = %v, want bad_request", err)
	}
	if b.queueShouldCache(savedWB.ItemKey, library.DotState{Key: savedWB.ItemKey, Dot: "red"}) {
		t.Fatalf("queueShouldCache should skip SkipAutoRecheck item")
	}

	// 3. Explicit manual re-cache completion clears SkipAutoRecheck & SkipAutoRecheckVersion and prunes recovered IgnoredMissing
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
	if afterManual.SkipAutoRecheck || afterManual.SkipAutoRecheckVersion != 0 {
		t.Fatalf("expected SkipAutoRecheck & SkipAutoRecheckVersion cleared after manual completion, got (%v, %d)", afterManual.SkipAutoRecheck, afterManual.SkipAutoRecheckVersion)
	}
	if len(afterManual.IgnoredMissing) != 1 || afterManual.IgnoredMissing[0].Item != "P02.mp4" {
		t.Fatalf("expected recovered P01.danmaku.xml pruned and P02.mp4 kept, got %+v", afterManual.IgnoredMissing)
	}

	// Automatic task completion on same-version paused item must NOT clear SkipAutoRecheck.
	b.reconcileManualTaskCompletion(download.Task{
		TaskID:  "dl-auto-task",
		Site:    "weibo",
		Kind:    "dynamic",
		Source:  "queue",
		ItemKey: savedWB.ItemKey,
		Status:  "completed",
	})
	afterAuto, _, _ := b.GetLibraryItem(savedWB.ItemKey)
	if !afterAuto.SkipAutoRecheck || afterAuto.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("same-version automatic task must NOT clear SkipAutoRecheck, got (%v, %d)", afterAuto.SkipAutoRecheck, afterAuto.SkipAutoRecheckVersion)
	}
}

func TestCanReuseWeiboPostPlanRejectsEmptyLivePhotoMotionURL(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	if gotAccept.Status != "complete" || !gotAccept.SkipAutoRecheck || gotAccept.SkipAutoRecheckVersion != library.BilibiliVideoStandardVersion || library.NeedsCompletion(gotAccept) {
		t.Fatalf("AcceptPartialTask multi-part state = status=%q skip=%v ver=%d needsCompletion=%v", gotAccept.Status, gotAccept.SkipAutoRecheck, gotAccept.SkipAutoRecheckVersion, library.NeedsCompletion(gotAccept))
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
	if gotKeep.Status != "complete" || !gotKeep.SkipAutoRecheck || gotKeep.SkipAutoRecheckVersion != library.BilibiliVideoStandardVersion || library.NeedsCompletion(gotKeep) {
		t.Fatalf("KeepLocal multi-part state = status=%q skip=%v ver=%d needsCompletion=%v", gotKeep.Status, gotKeep.SkipAutoRecheck, gotKeep.SkipAutoRecheckVersion, library.NeedsCompletion(gotKeep))
	}
	if dot := library.ComputeDotState(gotKeep); dot.Dot != "green" {
		t.Fatalf("KeepLocal multi-part dot = %+v, want green", dot)
	}
	if len(gotKeep.IgnoredMissing) != 1 || gotKeep.IgnoredMissing[0].Item != "page_02" {
		t.Fatalf("KeepLocal multi-part IgnoredMissing = %+v, want synthesized page_02", gotKeep.IgnoredMissing)
	}
}

func TestVersionedSkipAutoRecheckReleaseAntiLoopAndResumeAPI(t *testing.T) {
	t.Parallel()
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_VER_1; DedeUserID=778899; bili_jct=SYNTH_JCT_VER", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	// Part A: Version-released items (legacy version 0 AND targetStd-1) are auto-released across all 5 inspect*Cached* functions.
	for _, olderVer := range []int{0, 1} {
		wbRel := library.ItemMetadata{
			Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000008001", ItemKey: "weibo:dynamic:5000000000008001",
			Status: "partial", CacheStandardVersion: 1, SkipAutoRecheck: true, SkipAutoRecheckVersion: olderVer,
			Missing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "forbidden"}},
		}
		wbPost := weibo.Post{
			Mid: "5000000000008001", Text: "正文",
			Images: []weibo.ImageAsset{{Index: 1, PicID: "pic01", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic01.jpg"}},
		}
		if dec := b.inspectWeiboCachedPostDeferred(wbPost, wbRel, "full_cache"); dec.action == inspectSkipNoOp {
			t.Fatalf("ver=%d: inspectWeiboCachedPostDeferred did not release version-bumped item", olderVer)
		}

		dyRel := library.ItemMetadata{
			Site: "douyin", Kind: "dynamic", ID: "dynamic:7300000000008002", ItemKey: "douyin:dynamic:7300000000008002",
			Status: "partial", CacheStandardVersion: 1, SkipAutoRecheck: true, SkipAutoRecheckVersion: olderVer,
			Missing:   []library.MissingRecord{{Item: "images/01_live.mp4", Reason: "unavailable"}},
			NotePages: []library.NotePageRecord{{Index: 1, Kind: "motion", Image: "images/01.jpg", Motion: ""}},
		}
		dyDetail := douyin.WorkDetail{
			ID: "7300000000008002", Kind: douyin.WorkKindNote,
			Pages: []douyin.NotePage{{
				Index: 1, Kind: douyin.NotePageLivePhoto,
				VideoStream: &douyin.SelectedVODStream{URLs: []string{"https://example.invalid/live.mp4"}},
			}},
		}
		if dec := b.inspectDouyinCachedWorkDeferred(dyDetail, dyRel, "full_cache", "MS4w_SYNTH", "SynthDY"); dec.action == inspectSkipNoOp {
			t.Fatalf("ver=%d: inspectDouyinCachedWorkDeferred did not release version-bumped item", olderVer)
		}

		xRel := library.ItemMetadata{
			Site: "x", Kind: "dynamic", ID: "dynamic:1900000000000008003", ItemKey: "x:dynamic:1900000000000008003",
			Status: "partial", CacheStandardVersion: 1, SkipAutoRecheck: true, SkipAutoRecheckVersion: olderVer,
			Missing: []library.MissingRecord{{Item: "images/01.jpg", Reason: "unavailable"}},
		}
		xPost := x.Post{
			ID: "1900000000000008003", Text: "Updated X",
			Media: []x.MediaItem{{Kind: x.MediaKindPhoto, MediaKey: "3_8003", ImageURL: "https://example.invalid/p.jpg"}},
		}
		if dec := b.inspectXCachedPostDeferred(xPost, xRel, "full_cache"); dec.action == inspectSkipNoOp {
			t.Fatalf("ver=%d: inspectXCachedPostDeferred did not release version-bumped item", olderVer)
		}

		biliDynRel := library.ItemMetadata{
			Site: "bilibili", Kind: "dynamic", ID: "dynamic:9000000000008004", ItemKey: "bilibili:dynamic:9000000000008004",
			Status: "partial", CacheStandardVersion: 1, SkipAutoRecheck: true, SkipAutoRecheckVersion: olderVer,
			Missing: []library.MissingRecord{{Item: "images/01_live.mp4", Reason: "unavailable"}},
		}
		if dec := b.inspectBilibiliCachedDynamicDeferred(bilibili.DynamicItem{ID: "9000000000008004", Text: "Updated"}, biliDynRel, "full_cache"); dec.action == inspectSkipNoOp {
			t.Fatalf("ver=%d: inspectBilibiliCachedDynamicDeferred did not release version-bumped item", olderVer)
		}

		biliVidRel := library.ItemMetadata{
			Site: "bilibili", Kind: "video", ID: "video:BV1RelVid0001", ItemKey: "bilibili:video:BV1RelVid0001",
			Status: "partial", CacheStandardVersion: 1, SkipAutoRecheck: true, SkipAutoRecheckVersion: olderVer,
			Missing: []library.MissingRecord{{Item: "P01.danmaku.xml", Reason: "network"}},
		}
		if dec := b.inspectBilibiliCachedVideo(bilibili.UserVideoItem{BVID: "BV1RelVid0001", Title: "New Title"}, biliVidRel, "full_cache", 1001); dec.action == inspectSkipNoOp {
			t.Fatalf("ver=%d: inspectBilibiliCachedVideo did not release version-bumped item", olderVer)
		}
	}

	// Part B: Anti-loop on version-released inspectSkipNoOp -> postInspectRefreezeOnly silently advances
	// SkipAutoRecheckVersion to targetStd (preserving SkipAutoRecheck=true and IgnoredMissing) so BackfillSummary drops to 0.
	img := []byte("synth-version-recheck-img")
	wbRefreeze := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000008010", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000008010", Status: "complete",
		Title: "Weibo refreeze test", Text: "相同正文", CacheStandardVersion: 2,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
		Author:         library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:          []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
		NotePages:      []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "pic8010", Image: "images/01.jpg"}},
		IgnoredMissing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "源站已失效"}},
	}, map[string][]byte{"images/01.jpg": img})

	if sum, err := b.BackfillSummary(); err != nil || sum.TotalItems != 1 || sum.PausedAutoRecheckItems != 0 {
		t.Fatalf("BackfillSummary before refreeze = (%+v, %v), want TotalItems=1 PausedAutoRecheckItems=0", sum, err)
	}
	if !b.queueShouldCache(wbRefreeze.ItemKey, library.DotState{Key: wbRefreeze.ItemKey, Dot: "red"}) {
		t.Fatalf("queueShouldCache should allow version-released item")
	}
	// Remote post has identical text and no better media -> inspectSkipNoOp wraps refreeze postInspect!
	decNoOp := b.inspectWeiboCachedPostDeferred(weibo.Post{
		Mid:             "5000000000008010",
		Text:            "相同正文",
		LongTextFetched: true,
		Images: []weibo.ImageAsset{{
			Index: 1, PicID: "pic8010", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic8010.jpg",
		}},
	}, wbRefreeze, "full_cache")
	if decNoOp.postInspect == nil {
		t.Fatalf("expected postInspect hook to re-freeze version-released item on inspect action=%v", decNoOp.action)
	}
	decNoOp.postInspect()
	afterRefreeze, ok, err := b.GetLibraryItem(wbRefreeze.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem after refreeze: ok=%v err=%v", ok, err)
	}
	if !afterRefreeze.SkipAutoRecheck || afterRefreeze.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("after refreeze = (skip=%v, ver=%d), want (true, %d)", afterRefreeze.SkipAutoRecheck, afterRefreeze.SkipAutoRecheckVersion, library.WeiboCacheStandardVersion)
	}
	if len(afterRefreeze.IgnoredMissing) != 1 || afterRefreeze.IgnoredMissing[0].Item != "images/02.jpg" {
		t.Fatalf("refreeze must preserve IgnoredMissing, got %+v", afterRefreeze.IgnoredMissing)
	}
	if sum, err := b.BackfillSummary(); err != nil || sum.TotalItems != 0 || sum.PausedAutoRecheckItems != 1 {
		t.Fatalf("BackfillSummary after refreeze = (%+v, %v), want TotalItems=0 PausedAutoRecheckItems=1 (zero infinite loop)", sum, err)
	}

	// Direct advanceVersionReleasedSkipAutoRecheck (used when remote fetch returns unavailable/forbidden).
	xUnavailable := saveSynthMediaItem(t, b, "x/900000001/posts/1900000000000008011", library.ItemMetadata{
		Site: "x", Kind: "dynamic", ID: "dynamic:1900000000000008011", Status: "complete",
		Title: "X unavailable refreeze", CacheStandardVersion: 2,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: library.XCacheStandardVersion - 1,
		Author:         library.ItemAuthor{Site: "x", UID: "900000001", Name: "SynthX"},
		Media:          []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
		IgnoredMissing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "forbidden"}},
	}, map[string][]byte{"images/01.jpg": img})
	if !b.advanceVersionReleasedSkipAutoRecheck(xUnavailable.ItemKey) {
		t.Fatalf("advanceVersionReleasedSkipAutoRecheck returned false for version-released X item")
	}
	gotXRefreeze, _, _ := b.GetLibraryItem(xUnavailable.ItemKey)
	if !gotXRefreeze.SkipAutoRecheck || gotXRefreeze.SkipAutoRecheckVersion != library.XCacheStandardVersion || len(gotXRefreeze.IgnoredMissing) != 1 {
		t.Fatalf("X item after unavailable refreeze = %+v", gotXRefreeze)
	}
	// Second call is a no-op (already at targetStd).
	if b.advanceVersionReleasedSkipAutoRecheck(xUnavailable.ItemKey) {
		t.Fatalf("second advanceVersionReleasedSkipAutoRecheck should return false")
	}

	// Part C: Version-released automatic task completion / degraded-failure / partial reconciliation.
	// C1: Automatic upgrade task succeeds -> clears SkipAutoRecheck + SkipAutoRecheckVersion and prunes recovered IgnoredMissing.
	biliUpgrade := saveSynthMediaItem(t, b, "bilibili/1001/videos/BV1RelUp00001", library.ItemMetadata{
		Site: "bilibili", Kind: "video", ID: "video:BV1RelUp00001", Status: "complete",
		Title: "Version-released upgrade success", CacheStandardVersion: library.BilibiliVideoStandardVersion,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: library.BilibiliVideoStandardVersion - 1,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "SynthUP"},
		Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(img))}, {Role: "danmaku", Path: "P01.danmaku.xml", Bytes: int64(len(img))}},
		Parts:  []library.VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4", Danmaku: "P01.danmaku.xml", DanmakuState: "saved", SubtitleState: "skipped"}},
		IgnoredMissing: []library.MissingRecord{
			{Item: "P01.danmaku.xml", Reason: "network"},
			{Item: "P02.mp4", Reason: "unavailable"},
		},
	}, map[string][]byte{"P01.mp4": img, "P01.danmaku.xml": img})
	b.reconcileManualTaskCompletion(download.Task{
		TaskID: "dl-rel-ok", Site: "bilibili", Kind: "video", Source: "queue", ItemKey: biliUpgrade.ItemKey, Status: "completed",
	})
	gotUp, _, _ := b.GetLibraryItem(biliUpgrade.ItemKey)
	if gotUp.SkipAutoRecheck || gotUp.SkipAutoRecheckVersion != 0 {
		t.Fatalf("version-released completed task should clear pause, got skip=%v ver=%d", gotUp.SkipAutoRecheck, gotUp.SkipAutoRecheckVersion)
	}
	if len(gotUp.IgnoredMissing) != 1 || gotUp.IgnoredMissing[0].Item != "P02.mp4" {
		t.Fatalf("version-released completed task should prune recovered P01.danmaku.xml and keep P02.mp4, got %+v", gotUp.IgnoredMissing)
	}

	// C2: Automatic upgrade fails with degraded -> silently advances SkipAutoRecheckVersion and marks task for silent dismissal.
	wbDeg := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000008020", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000008020", Status: "complete",
		Title: "Version-released degraded fail", CacheStandardVersion: 2,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
		Author:         library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:          []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
		IgnoredMissing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "expired"}},
	}, map[string][]byte{"images/01.jpg": img})
	// Transient network error must NOT refreeze or mark silent dismiss.
	b.reconcileManualTaskCompletion(download.Task{
		TaskID: "dl-rel-net", Site: "weibo", Kind: "dynamic", Source: "queue", ItemKey: wbDeg.ItemKey, Status: "failed", ErrorKind: "network",
	})
	if b.consumeSilentDismissTask("dl-rel-net") {
		t.Fatalf("transient network error must not mark silent dismiss")
	}
	if afterNet, _, _ := b.GetLibraryItem(wbDeg.ItemKey); afterNet.SkipAutoRecheckVersion != 0 {
		t.Fatalf("transient network error must not advance SkipAutoRecheckVersion, got %d", afterNet.SkipAutoRecheckVersion)
	}
	// Degraded error refreezes and marks silent dismiss.
	b.reconcileManualTaskCompletion(download.Task{
		TaskID: "dl-rel-deg", Site: "weibo", Kind: "dynamic", Source: "queue", ItemKey: wbDeg.ItemKey, Status: "failed", ErrorKind: "degraded",
	})
	if !b.consumeSilentDismissTask("dl-rel-deg") {
		t.Fatalf("degraded failure on version-released item must mark silent dismiss")
	}
	if afterDeg, _, _ := b.GetLibraryItem(wbDeg.ItemKey); !afterDeg.SkipAutoRecheck || afterDeg.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion || len(afterDeg.IgnoredMissing) != 1 {
		t.Fatalf("after degraded refreeze = %+v", afterDeg)
	}

	// C3: Automatic upgrade ends partial where all active Missing are already in IgnoredMissing ->
	// restores complete status, clears Missing, advances SkipAutoRecheckVersion, and marks silent dismiss.
	wbPart := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000008021", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000008021", Status: "partial",
		Title: "Version-released partial covered by IgnoredMissing", CacheStandardVersion: 2,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
		Author:         library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:          []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
		Missing:        []library.MissingRecord{{Item: "images/02.jpg", Reason: "unavailable"}},
		IgnoredMissing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "unavailable"}},
	}, map[string][]byte{"images/01.jpg": img})
	b.reconcileManualTaskCompletion(download.Task{
		TaskID: "dl-rel-part", Site: "weibo", Kind: "dynamic", Source: "queue", ItemKey: wbPart.ItemKey, Status: "partial",
	})
	if !b.consumeSilentDismissTask("dl-rel-part") {
		t.Fatalf("partial covered by IgnoredMissing on version-released item must mark silent dismiss")
	}
	if afterPart, _, _ := b.GetLibraryItem(wbPart.ItemKey); afterPart.Status != "complete" || len(afterPart.Missing) != 0 || !afterPart.SkipAutoRecheck || afterPart.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("after partial refreeze = %+v", afterPart)
	}

	// Part D: ResumeItemAutoRecheck & ResumeAllAutoRecheck service APIs + event coalescing + archived snapshot preservation.
	if _, err := b.ResumeItemAutoRecheck("   "); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("ResumeItemAutoRecheck(empty) err = %v, want bad_request", err)
	}
	if _, err := b.ResumeItemAutoRecheck("weibo:dynamic:nonexistent9999"); !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("ResumeItemAutoRecheck(missing) err = %v, want unavailable", err)
	}

	// Currently actively paused live items: wbRefreeze, xUnavailable, wbDeg, wbPart (4 items).
	// Archive a snapshot of wbRefreeze -> archived snapshot must NOT be counted or modified by ResumeAllAutoRecheck!
	archivedSnap, err := b.lib.ArchiveItemSnapshot(wbRefreeze.ItemKey, time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("ArchiveItemSnapshot: %v", err)
	}
	if err := b.subs.AddCacheExclusion(wbRefreeze.ItemKey, "weibo", "test"); err != nil {
		t.Fatalf("AddCacheExclusion: %v", err)
	}
	if sum, err := b.BackfillSummary(); err != nil || sum.PausedAutoRecheckItems != 4 {
		t.Fatalf("BackfillSummary before Resume APIs = (%+v, %v), want PausedAutoRecheckItems=4", sum, err)
	}

	var mu sync.Mutex
	libEvents := 0
	unsub := b.SubscribeEvents(func(ev Event) {
		if ev.Type == EventLibraryChanged {
			mu.Lock()
			libEvents++
			mu.Unlock()
		}
	})
	defer unsub()

	resumedOne, err := b.ResumeItemAutoRecheck(wbRefreeze.ItemKey)
	if err != nil {
		t.Fatalf("ResumeItemAutoRecheck: %v", err)
	}
	if resumedOne.SkipAutoRecheck || resumedOne.SkipAutoRecheckVersion != 0 || len(resumedOne.IgnoredMissing) != 1 {
		t.Fatalf("resumedOne = %+v, want SkipAutoRecheck=false Version=0 IgnoredMissing preserved", resumedOne)
	}
	if excl, err := b.subs.IsCacheExcluded(wbRefreeze.ItemKey); err != nil || excl {
		t.Fatalf("ResumeItemAutoRecheck should clear cache_exclusions, got (%v, %v)", excl, err)
	}
	mu.Lock()
	evAfterOne := libEvents
	libEvents = 0
	mu.Unlock()
	if evAfterOne != 1 {
		t.Fatalf("ResumeItemAutoRecheck libEvents = %d, want 1", evAfterOne)
	}
	// Idempotent second call emits 0 events.
	if _, err := b.ResumeItemAutoRecheck(wbRefreeze.ItemKey); err != nil {
		t.Fatalf("second ResumeItemAutoRecheck: %v", err)
	}
	mu.Lock()
	evIdemp := libEvents
	mu.Unlock()
	if evIdemp != 0 {
		t.Fatalf("idempotent ResumeItemAutoRecheck emitted %d events, want 0", evIdemp)
	}

	// ResumeAllAutoRecheck resumes the remaining 3 items with ONE coalesced EventLibraryChanged.
	resumedCount, err := b.ResumeAllAutoRecheck()
	if err != nil {
		t.Fatalf("ResumeAllAutoRecheck: %v", err)
	}
	if resumedCount != 3 {
		t.Fatalf("ResumeAllAutoRecheck count = %d, want 3", resumedCount)
	}
	mu.Lock()
	evAfterAll := libEvents
	libEvents = 0
	mu.Unlock()
	if evAfterAll != 1 {
		t.Fatalf("ResumeAllAutoRecheck coalesced libEvents = %d, want 1", evAfterAll)
	}
	if sum, err := b.BackfillSummary(); err != nil || sum.PausedAutoRecheckItems != 0 {
		t.Fatalf("BackfillSummary after ResumeAllAutoRecheck = (%+v, %v), want PausedAutoRecheckItems=0", sum, err)
	}
	// Archived snapshot remains untouched.
	gotSnap, ok, err := b.GetLibraryItem(archivedSnap.ItemKey)
	if err != nil || !ok || !gotSnap.SkipAutoRecheck {
		t.Fatalf("archived snapshot should remain untouched: ok=%v err=%v skip=%v", ok, err, gotSnap.SkipAutoRecheck)
	}
	// Second ResumeAllAutoRecheck returns 0 and emits 0 events.
	if count2, err := b.ResumeAllAutoRecheck(); err != nil || count2 != 0 {
		t.Fatalf("second ResumeAllAutoRecheck = (%d, %v), want (0, nil)", count2, err)
	}
	mu.Lock()
	evSecondAll := libEvents
	mu.Unlock()
	if evSecondAll != 0 {
		t.Fatalf("second ResumeAllAutoRecheck emitted %d events, want 0", evSecondAll)
	}
}

func TestVersionedSkipAutoRecheckTransientErrorsPauseCancelAndRequireDesktop(t *testing.T) {
	t.Parallel()
	// 1. Classifier contract: cancellation, timeout, network, auth, rate-limit, and storage errors
	// must NEVER trigger silent re-freeze; only remote degraded/conflict/unavailable/forbidden/blocked do.
	for _, nonRefreeze := range []error{
		nil,
		context.Canceled,
		context.DeadlineExceeded,
		&site.Error{Site: site.Weibo, Kind: site.ErrKindNetwork, Message: "transient dial timeout"},
		&site.Error{Site: site.Weibo, Kind: site.ErrKindRateLimited, Message: "429"},
		&site.Error{Site: site.Weibo, Kind: site.ErrKindAuthRequired, Message: "expired"},
		&site.Error{Site: site.Weibo, Kind: site.ErrKindStorage, Message: "disk full"},
	} {
		if isRemoteDegradedOrUnavailableError(nonRefreeze) {
			t.Fatalf("isRemoteDegradedOrUnavailableError(%v) = true, want false", nonRefreeze)
		}
	}
	for _, refreeze := range []error{
		download.ErrRemoteDegradedRefused,
		download.ErrConflictDetected,
		&site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "deleted"},
		&site.Error{Site: site.X, Kind: site.ErrKindForbidden, Message: "protected"},
		&site.Error{Site: site.Douyin, Kind: site.ErrKindBlocked, Message: "blocked"},
		&bilibili.SiteError{Site: site.Bilibili, Kind: bilibili.ErrKindUnavailable, Message: "gone"},
		&bilibili.SiteError{Site: site.Bilibili, Kind: bilibili.ErrKindForbidden, Message: "vip"},
	} {
		if !isRemoteDegradedOrUnavailableError(refreeze) {
			t.Fatalf("isRemoteDegradedOrUnavailableError(%v) = false, want true", refreeze)
		}
	}

	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_P2_1; DedeUserID=778899; bili_jct=SYNTH_JCT_P2", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	// 2. advanceCandidateStep Phase C: transient network / timeout / cancel errors must NOT re-freeze
	// a version-released item; remote unavailable DOES silently re-freeze it.
	img := []byte("synth-p2-img")
	candItem := saveSynthMediaItem(t, b, "bilibili/1001/dynamics/9000000000009101", library.ItemMetadata{
		Site: "bilibili", Kind: "dynamic", ID: "dynamic:9000000000009101", Status: "complete",
		Title: "Phase C transient error item", CacheStandardVersion: 1,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
		Author:         library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "SynthUP"},
		Media:          []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
		IgnoredMissing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "unavailable"}},
	}, map[string][]byte{"images/01.jpg": img})

	runPhaseCWithErr := func(stepCtx context.Context, enqErr error) {
		enqCalled := 0
		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID:     "q-p2-cand",
				Site:   string(site.Bilibili),
				User:   "1001",
				List:   "dynamics",
				Origin: QueueOriginFullCache,
				Status: CacheQueueRunning,
			},
			rt: cacheQueueRuntime{
				seenKeys: map[string]bool{},
			},
			strategy: &creatorListJob{
				state: creatorListState{
					pageLoaded: true,
					pageItems: []queueCandidate{{
						key:   candItem.ItemKey,
						title: candItem.Title,
						inspectCached: func(library.ItemMetadata, string) cachedInspectDecision {
							return cachedInspectDecision{action: inspectEnqueue}
						},
						enqueue: func(context.Context) (queueEnqueued, error) {
							enqCalled++
							return queueEnqueued{}, enqErr
						},
					}},
				},
			},
		}
		b.queue.mu.Lock()
		b.queue.advanceCandidateStep(stepCtx, site.Bilibili, entry)
		if enqCalled != 1 {
			t.Fatalf("expected enqueue to be invoked once for %v, got %d", enqErr, enqCalled)
		}
	}

	for _, transientErr := range []error{
		&site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "temporary reset"},
		context.DeadlineExceeded,
		context.Canceled,
	} {
		runPhaseCWithErr(ctx, transientErr)
		got, ok, err := b.GetLibraryItem(candItem.ItemKey)
		if err != nil || !ok {
			t.Fatalf("GetLibraryItem after %v: ok=%v err=%v", transientErr, ok, err)
		}
		if got.SkipAutoRecheckVersion != 0 {
			t.Fatalf("Phase C error %v prematurely re-froze SkipAutoRecheckVersion=%d, want 0", transientErr, got.SkipAutoRecheckVersion)
		}
	}
	// Remote unavailable DOES re-freeze while keeping SkipAutoRecheck=true and IgnoredMissing intact.
	runPhaseCWithErr(ctx, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "deleted"})
	gotUnavail, ok, err := b.GetLibraryItem(candItem.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem after unavailable: ok=%v err=%v", ok, err)
	}
	if !gotUnavail.SkipAutoRecheck || gotUnavail.SkipAutoRecheckVersion != library.BilibiliDynamicStandardVersion || len(gotUnavail.IgnoredMissing) != 1 {
		t.Fatalf("after remote unavailable = (skip=%v, ver=%d, ignored=%d), want (true, %d, 1)",
			gotUnavail.SkipAutoRecheck, gotUnavail.SkipAutoRecheckVersion, len(gotUnavail.IgnoredMissing), library.BilibiliDynamicStandardVersion)
	}

	// 3. advanceWeiboBackfillStep Tier C1 (backfillMatched) mid-step pause & Tier B (fastCDN) transient network error
	// must NOT re-freeze a version-released Weibo item.
	hiResJPG := makeServiceTestJPEG(t, 1200, 800, color.RGBA{R: 40, G: 120, B: 200, A: 255})
	wbItem := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000009102", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000009102", Status: "complete",
		Title: "Weibo pause/network test", Text: "正文", CacheStandardVersion: 2,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
		Author:         library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:          []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 1200, Height: 800, Bytes: int64(len(hiResJPG))}},
		NotePages:      []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "pic9102", Image: "images/01.jpg", Width: 1200, Height: 800}},
		IgnoredMissing: []library.MissingRecord{{Item: "images/02.jpg", Reason: "expired"}},
	}, map[string][]byte{"images/01.jpg": hiResJPG})

	// 3a. Tier C1 mid-step pause: RoundTrip pauses entry and returns context.Canceled -> item restored to weiboBackfillJob state.matched and NOT re-frozen.
	wbJobC1 := &weiboBackfillJob{
		state: weiboBackfillState{
			matched: []backfillMatchedItem{{
				itemKey: wbItem.ItemKey,
				title:   wbItem.Title,
			}},
		},
	}
	entryC1 := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:     "q-p2-wb-c1",
			Kind:   CacheQueueKindWeiboBackfill,
			Site:   string(site.Weibo),
			User:   CacheQueueBackfillUser,
			List:   CacheQueueListWeiboBackfill,
			Origin: CacheQueueOriginBackfill,
			Status: CacheQueueRunning,
		},
		rt: cacheQueueRuntime{
			seenKeys: map[string]bool{},
		},
		strategy: wbJobC1,
	}
	b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			b.queue.mu.Lock()
			entryC1.rec.Status = CacheQueuePaused
			cancel := entryC1.rt.stepCancel
			b.queue.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			return nil, context.Canceled
		})
	})
	b.queue.mu.Lock()
	b.queue.advanceWeiboBackfillStep(ctx, entryC1)
	if len(wbJobC1.state.matched) != 1 || wbJobC1.state.matched[0].itemKey != wbItem.ItemKey {
		t.Fatalf("paused Tier C1 should restore match to weiboBackfillJob state.matched, got %+v", wbJobC1.state.matched)
	}
	if afterPause, _, _ := b.GetLibraryItem(wbItem.ItemKey); afterPause.SkipAutoRecheckVersion != 0 {
		t.Fatalf("paused Tier C1 prematurely re-froze SkipAutoRecheckVersion=%d, want 0", afterPause.SkipAutoRecheckVersion)
	}

	// 3b. Tier B transient network error: must NOT re-freeze SkipAutoRecheckVersion.
	b.dl.SetBackoffScale(time.Millisecond)
	var tierBHits int
	b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(_ *http.Request) (*http.Response, error) {
			tierBHits++
			return nil, errors.New("synthetic transient tcp reset")
		})
	})
	entryB := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:     "q-p2-wb-b",
			Kind:   CacheQueueKindWeiboBackfill,
			Site:   string(site.Weibo),
			User:   CacheQueueBackfillUser,
			List:   CacheQueueListWeiboBackfill,
			Origin: CacheQueueOriginBackfill,
			Status: CacheQueueRunning,
		},
		rt: cacheQueueRuntime{seenKeys: map[string]bool{}},
	}
	b.queue.mu.Lock()
	b.queue.advanceWeiboBackfillStep(ctx, entryB)
	if tierBHits == 0 {
		t.Fatal("expected Tier B fastCDN to attempt media request")
	}
	if afterNetB, _, _ := b.GetLibraryItem(wbItem.ItemKey); afterNetB.SkipAutoRecheckVersion != 0 {
		t.Fatalf("Tier B transient network error prematurely re-froze SkipAutoRecheckVersion=%d, want 0", afterNetB.SkipAutoRecheckVersion)
	}

	// 3c. Tier C2 GetPost canceled context & transient network failure must NOT re-freeze SkipAutoRecheckVersion.
	var dropHitsMu sync.Mutex
	dropHitsByPath := map[string]int{}
	dropSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":1,"data":{"uid":500000001,"screen_name":"SynthWB"}}`))
			return
		case "/ajax/profile/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":1,"data":{"user":{"id":500000001,"idstr":"500000001","screen_name":"SynthWB"}}}`))
			return
		}
		dropHitsMu.Lock()
		dropHitsByPath[r.URL.Path]++
		dropHitsMu.Unlock()
		hj, ok := w.(http.Hijacker)
		if ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_ = conn.Close()
				return
			}
		}
		http.Error(w, "bad gateway", http.StatusBadGateway)
	}))
	defer dropSrv.Close()
	wbNoPic := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000009103", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000009103", Status: "complete",
		Title: "Weibo C2 transient test", Text: "正文", CacheStandardVersion: 2, EditCount: 1,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
	}, map[string][]byte{"images/01.jpg": img})
	origWeibo := b.weibo
	b.weibo = weibo.NewClient(weibo.ClientOptions{
		CredStore: b.weiboCred,
		Endpoints: weibo.Endpoints{
			PCBasicInfo:  dropSrv.URL + "/ajax/setting/getBasicInfo",
			ProfileInfo:  dropSrv.URL + "/ajax/profile/info",
			StatusesShow: dropSrv.URL + "/ajax/statuses/show",
		},
		MinInterval:    -1,
		JitterMax:      -1,
		AllowLocalhost: true,
	})
	if st, err := b.LoginWithCookie(ctx, "weibo", "SUB=SYNTH_WB_P2; SUBP=0033", ""); err != nil || !st.LoggedIn {
		b.weibo = origWeibo
		t.Fatalf("LoginWithCookie(weibo): st=%+v err=%v", st, err)
	}

	canceledCtx, cancelNow := context.WithCancel(ctx)
	cancelNow()
	entryC2Cancel := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID: "q-p2-wb-c2-cancel", Kind: CacheQueueKindWeiboBackfill, Site: string(site.Weibo),
			User: CacheQueueBackfillUser, List: CacheQueueListWeiboBackfill, Origin: CacheQueueOriginBackfill, Status: CacheQueueRunning,
		},
		rt: cacheQueueRuntime{seenKeys: map[string]bool{wbItem.ItemKey: true}},
	}
	b.queue.mu.Lock()
	b.queue.advanceWeiboBackfillStep(canceledCtx, entryC2Cancel)
	if afterC2Cancel, _, _ := b.GetLibraryItem(wbNoPic.ItemKey); afterC2Cancel.SkipAutoRecheckVersion != 0 {
		b.weibo = origWeibo
		t.Fatalf("Tier C2 canceled ctx prematurely re-froze SkipAutoRecheckVersion=%d, want 0", afterC2Cancel.SkipAutoRecheckVersion)
	}

	entryC2Net := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID: "q-p2-wb-c2-net", Kind: CacheQueueKindWeiboBackfill, Site: string(site.Weibo),
			User: CacheQueueBackfillUser, List: CacheQueueListWeiboBackfill, Origin: CacheQueueOriginBackfill, Status: CacheQueueRunning,
		},
		rt: cacheQueueRuntime{seenKeys: map[string]bool{wbItem.ItemKey: true}},
	}
	b.queue.mu.Lock()
	b.queue.advanceWeiboBackfillStep(ctx, entryC2Net)
	b.weibo = origWeibo
	dropHitsMu.Lock()
	wbShowHits := dropHitsByPath["/ajax/statuses/show"]
	dropHitsMu.Unlock()
	if wbShowHits == 0 {
		t.Fatal("expected Tier C2 to invoke Weibo /ajax/statuses/show")
	}
	if afterC2Net, _, _ := b.GetLibraryItem(wbNoPic.ItemKey); afterC2Net.SkipAutoRecheckVersion != 0 {
		t.Fatalf("Tier C2 transient network error prematurely re-froze SkipAutoRecheckVersion=%d, want 0", afterC2Net.SkipAutoRecheckVersion)
	}

	// 4. advanceSiteBackfillStep transient network error on Bilibili dynamic must NOT re-freeze SkipAutoRecheckVersion.
	biliNetDyn := saveSynthMediaItem(t, b, "bilibili/1001/dynamics/9000000000009104", library.ItemMetadata{
		Site: "bilibili", Kind: "dynamic", ID: "dynamic:9000000000009104", Status: "complete",
		Title: "Bili site backfill network test", CacheStandardVersion: 1,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "SynthUP"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}},
	}, map[string][]byte{"images/01.jpg": img})
	origBili := b.bili
	b.bili = bilibili.NewClient(bilibili.ClientOptions{
		CredStore: b.cred,
		Endpoints: bilibili.Endpoints{
			APIBase:     dropSrv.URL,
			DynamicBase: dropSrv.URL,
		},
		PacingInterval: time.Millisecond,
		AllowLocalhost: true,
	})
	entrySiteBF := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID: "q-p2-site-bf", Kind: CacheQueueKindSiteBackfill, Site: string(site.Bilibili),
			User: CacheQueueBackfillUser, List: CacheQueueListSiteBackfill, Origin: CacheQueueOriginBackfill, Status: CacheQueueRunning,
		},
		rt: cacheQueueRuntime{seenKeys: map[string]bool{candItem.ItemKey: true}},
	}
	b.queue.mu.Lock()
	b.queue.advanceSiteBackfillStep(ctx, entrySiteBF)
	b.bili = origBili
	dropHitsMu.Lock()
	biliTotalDropHits := 0
	for p, n := range dropHitsByPath {
		if p != "/ajax/statuses/show" {
			biliTotalDropHits += n
		}
	}
	dropHitsMu.Unlock()
	if biliTotalDropHits == 0 {
		t.Fatal("expected advanceSiteBackfillStep to attempt Bilibili API request")
	}
	if afterSiteBFNet, _, _ := b.GetLibraryItem(biliNetDyn.ItemKey); afterSiteBFNet.SkipAutoRecheckVersion != 0 {
		t.Fatalf("advanceSiteBackfillStep transient network error prematurely re-froze SkipAutoRecheckVersion=%d, want 0", afterSiteBFNet.SkipAutoRecheckVersion)
	}

	// 5. Phase B (runSiteLoop): WaitTasks precedes consumeSilentDismissTask -> removes silent-dismiss failed task cleanly
	// without leaking silentDismissTasks entries.
	phaseBTaskID := "dl-phaseb-silent-dismiss"
	insertSynthDownloadTaskRow(t, h.loc.DataDir, phaseBTaskID, "bilibili", "dynamic", "queue", "9000000000009104",
		"failed", "", "degraded", "远端降级保护", biliNetDyn.ItemKey, biliNetDyn.ItemDir)
	b.markSilentDismissTask(phaseBTaskID)

	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()
	phaseBEntry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:                "q-p2-phaseb",
			Site:              string(site.Bilibili),
			User:              "1001",
			List:              "dynamics",
			Origin:            QueueOriginFullCache,
			Status:            CacheQueueRunning,
			ActiveDownloadIDs: []string{phaseBTaskID},
			ActiveItemKey:     biliNetDyn.ItemKey,
		},
		rt: cacheQueueRuntime{
			seenKeys: map[string]bool{},
		},
		strategy: &creatorListJob{
			state: creatorListState{
				pageLoaded: true,
			},
		},
	}
	b.queue.Start(loopCtx)
	defer b.queue.Stop()
	b.queue.mu.Lock()
	b.queue.tasks = append(b.queue.tasks, phaseBEntry)
	b.queue.mu.Unlock()
	b.queue.wakeSite(site.Bilibili)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, exists, _ := b.TaskDetail(phaseBTaskID); !exists {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	b.queue.Stop()
	loopCancel()
	if _, exists, _ := b.TaskDetail(phaseBTaskID); exists {
		t.Fatalf("Phase B runSiteLoop did not remove silent-dismiss task %s", phaseBTaskID)
	}
	b.manualRecacheMu.Lock()
	leaked := len(b.silentDismissTasks)
	b.manualRecacheMu.Unlock()
	if leaked != 0 {
		t.Fatalf("silentDismissTasks leaked %d entries, want 0", leaked)
	}

	// 6. requireDesktop() boundary: ResumeItemAutoRecheck and ResumeAllAutoRecheck reject ProfileRemote.
	prevProfile := b.profile
	b.profile = ProfileRemote
	if _, err := b.ResumeItemAutoRecheck(wbItem.ItemKey); err == nil {
		b.profile = prevProfile
		t.Fatal("ResumeItemAutoRecheck should reject ProfileRemote via requireDesktop")
	}
	if _, err := b.ResumeAllAutoRecheck(); err == nil {
		b.profile = prevProfile
		t.Fatal("ResumeAllAutoRecheck should reject ProfileRemote via requireDesktop")
	}
	b.profile = prevProfile
}

func TestKeepLocalAndAcceptPartialRejectZeroMP4VideoStubs(t *testing.T) {
	t.Parallel()
	h := newDualSiteTestHarness(t)
	b := h.backend
	ctx := context.Background()
	if st, err := b.LoginWithCookie(ctx, "bilibili", "SESSDATA=SYNTH_ZERO_MP4; DedeUserID=778899; bili_jct=SYNTH_JCT_ZM", ""); err != nil || !st.LoggedIn {
		t.Fatalf("LoginWithCookie: st=%+v err=%v", st, err)
	}

	coverBytes := []byte("synth-cover-jpeg")
	m4sBytes := []byte("synth-m4s-staging")
	mp4Bytes := []byte("synth-verified-mp4")

	// 1. Bilibili partial video with ONLY cover.jpg + .trace-P01.video-64-7.m4s (0 verified MP4s).
	biliZeroMP4 := saveSynthMediaItem(t, b, "bilibili/20001/videos/BV1ZeroMP4001", library.ItemMetadata{
		Site:          "bilibili",
		Kind:          "video",
		ID:            "video:BV1ZeroMP4001",
		Status:        "partial",
		Title:         "零视频文件残缺投稿",
		Author:        library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "SynthUP"},
		ExpectedPages: []int{1},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg", Bytes: int64(len(coverBytes))},
			{Role: "video_stream", Path: ".trace-P01.video-64-7.m4s", Bytes: int64(len(m4sBytes))},
		},
		Missing: []library.MissingRecord{{Item: "P01.media", Reason: "分 P 尚未完成 (schema_changed)"}},
	}, map[string][]byte{
		"cover.jpg":                 coverBytes,
		".trace-P01.video-64-7.m4s": m4sBytes,
	})
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-bili-zero-fail", "bilibili", "video", "manual", "BV1ZeroMP4001",
		"failed", "", "schema_changed", "download: MP4 校验失败", biliZeroMP4.ItemKey, biliZeroMP4.ItemDir)
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-bili-zero-part", "bilibili", "video", "manual", "BV1ZeroMP4001",
		"partial", "", "unavailable", "源站分 P 不可用", biliZeroMP4.ItemKey, biliZeroMP4.ItemDir)
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-bili-zero-deg", "bilibili", "video", "queue", "BV1ZeroMP4001",
		"failed", "", "degraded", "远端降级", biliZeroMP4.ItemKey, biliZeroMP4.ItemDir)

	// 2. Douyin partial video with ONLY cover.jpg (0 verified MP4s).
	dyZeroMP4 := saveSynthMediaItem(t, b, "douyin/synthhash001/works/7300000000000099", library.ItemMetadata{
		Site:    "douyin",
		Kind:    "video",
		ID:      "video:7300000000000099",
		Status:  "partial",
		Title:   "零视频抖音残缺作品",
		Author:  library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_SYNTH_ZM", Name: "SynthDY"},
		Media:   []library.MediaFile{{Role: "cover", Path: "cover.jpg", Bytes: int64(len(coverBytes))}},
		Missing: []library.MissingRecord{{Item: "video.mp4", Reason: "视频尚未完成 (schema_changed)"}},
	}, map[string][]byte{"cover.jpg": coverBytes})
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-dy-zero-fail", "douyin", "video", "queue", "7300000000000099",
		"failed", "", "schema_changed", "单文件 MP4 校验失败", dyZeroMP4.ItemKey, dyZeroMP4.ItemDir)

	// 3. Bilibili video whose P01.mp4 is registered in item.json but deleted from disk.
	biliDeletedMP4 := saveSynthMediaItem(t, b, "bilibili/20001/videos/BV1DelMP40002", library.ItemMetadata{
		Site:          "bilibili",
		Kind:          "video",
		ID:            "video:BV1DelMP40002",
		Status:        "partial",
		Title:         "视频文件已丢失条目",
		Author:        library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "SynthUP"},
		ExpectedPages: []int{1},
		Parts:         []library.VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4"}},
		Media:         []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4Bytes))}},
	}, map[string][]byte{"P01.mp4": mp4Bytes})
	if err := os.Remove(filepath.Join(biliDeletedMP4.ItemDir, "P01.mp4")); err != nil {
		t.Fatalf("remove P01.mp4: %v", err)
	}
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-bili-del-mp4", "bilibili", "video", "manual", "BV1DelMP40002",
		"failed", "", "network", "网络中断", biliDeletedMP4.ItemKey, biliDeletedMP4.ItemDir)

	// 4. Genuine upgrade-failed Bilibili video with an older verified P01.mp4 on disk -> MUST stay keepable!
	biliVerifiedMP4 := saveSynthMediaItem(t, b, "bilibili/20001/videos/BV1GoodMP4003", library.ItemMetadata{
		Site:          "bilibili",
		Kind:          "video",
		ID:            "video:BV1GoodMP4003",
		Status:        "complete",
		Title:         "已有旧版视频的画质升级失败条目",
		Author:        library.ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "SynthUP"},
		ExpectedPages: []int{1},
		Parts:         []library.VideoPartRecord{{Page: 1, CID: 201, File: "P01.mp4"}},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg", Bytes: int64(len(coverBytes))},
			{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4Bytes))},
		},
	}, map[string][]byte{
		"cover.jpg": coverBytes,
		"P01.mp4":   mp4Bytes,
	})
	insertSynthDownloadTaskRow(t, h.loc.DataDir, "dl-bili-good-deg", "bilibili", "upgrade", "queue", "BV1GoodMP4003",
		"failed", "", "degraded", "源站画质低于本地已缓存版本", biliVerifiedMP4.ItemKey, biliVerifiedMP4.ItemDir)

	// KeepLocalAndDismissTask must refuse all 3 unplayable zero-MP4 video tasks!
	for _, tid := range []string{"dl-bili-zero-fail", "dl-dy-zero-fail", "dl-bili-del-mp4"} {
		err := b.KeepLocalAndDismissTask(tid)
		if !site.IsKind(err, site.ErrKindBadRequest) {
			t.Fatalf("KeepLocalAndDismissTask(%s) err = %v, want bad_request", tid, err)
		}
		if _, exists, _ := b.TaskDetail(tid); !exists {
			t.Fatalf("rejected task %s must not be removed", tid)
		}
	}
	// AcceptPartialTask must also refuse zero-MP4 partial video!
	if err := b.AcceptPartialTask("dl-bili-zero-part"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("AcceptPartialTask(dl-bili-zero-part) err = %v, want bad_request", err)
	}
	// Verify zero-MP4 item.json stayed partial with SkipAutoRecheck=false.
	if got, ok, err := b.GetLibraryItem(biliZeroMP4.ItemKey); err != nil || !ok || got.Status != "partial" || got.SkipAutoRecheck {
		t.Fatalf("biliZeroMP4 mutated after rejected KeepLocal/AcceptPartial: status=%q skip=%v ok=%v err=%v", got.Status, got.SkipAutoRecheck, ok, err)
	}

	// KeepLocalAllDegradedTasks skips zero-MP4 degraded video and resolves only the verified-MP4 degraded video!
	resolved, err := b.KeepLocalAllDegradedTasks()
	if err != nil {
		t.Fatalf("KeepLocalAllDegradedTasks: %v", err)
	}
	if resolved != 1 {
		t.Fatalf("KeepLocalAllDegradedTasks resolved = %d, want 1 (only dl-bili-good-deg)", resolved)
	}
	if _, exists, _ := b.TaskDetail("dl-bili-zero-deg"); !exists {
		t.Fatal("dl-bili-zero-deg (zero-MP4) must not be resolved by KeepLocalAllDegradedTasks")
	}
	if _, exists, _ := b.TaskDetail("dl-bili-good-deg"); exists {
		t.Fatal("dl-bili-good-deg (verified P01.mp4) should be resolved and removed")
	}
	if got, ok, _ := b.GetLibraryItem(biliVerifiedMP4.ItemKey); !ok || !got.SkipAutoRecheck || got.Status != "complete" {
		t.Fatalf("biliVerifiedMP4 after KeepLocalAllDegradedTasks = %+v", got)
	}

	// IgnoreTaskAndExcludeAutoCache on zero-MP4 video excludes it in updates.db WITHOUT promoting item.json to complete!
	if err := b.IgnoreTaskAndExcludeAutoCache("dl-bili-zero-fail"); err != nil {
		t.Fatalf("IgnoreTaskAndExcludeAutoCache(zero-MP4): %v", err)
	}
	if excl, err := b.subs.IsCacheExcluded(biliZeroMP4.ItemKey); err != nil || !excl {
		t.Fatalf("expected biliZeroMP4 excluded in updates.db, got (%v, %v)", excl, err)
	}
	if got, ok, _ := b.GetLibraryItem(biliZeroMP4.ItemKey); !ok || got.Status != "partial" || got.SkipAutoRecheck {
		t.Fatalf("IgnoreTaskAndExcludeAutoCache must NOT promote zero-MP4 video to complete: status=%q skip=%v", got.Status, got.SkipAutoRecheck)
	}
}
