package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
	"github.com/chialecode/trace/internal/subscription"
)

func seedEarlierSelfHealMarkersBeforeStory25(t *testing.T, dataDir string) {
	t.Helper()
	doc := map[string]any{
		"version": 1,
		"markers": map[string]map[string]any{
			selfHealMarkerSwapV1:                         {"completedAt": "2026-12-09T00:00:00Z"},
			selfHealMarkerHashMismatchLocalModifiedV1:    {"completedAt": "2026-12-09T00:00:00Z"},
			selfHealMarkerMediaIDOfflineBackfillV2:       {"completedAt": "2026-12-09T00:00:00Z"},
			selfHealMarkerBiliVideoTextHistoryBackfillV1: {"completedAt": "2026-12-09T00:00:00Z"},
			selfHealMarkerStockQualityRecheckSeedV1:      {"completedAt": "2026-12-09T00:00:00Z"},
			selfHealMarkerStockBiliProbedRecheckSeedV1:   {"completedAt": "2026-12-09T00:00:00Z"},
			selfHealMarkerStockDyWbRetryRecheckSeedV1:    {"completedAt": "2026-12-09T00:00:00Z"},
			selfHealMarkerWeiboBlockedCardCoverV1:        {"completedAt": "2026-12-09T00:00:00Z"},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal earlier markers: %v", err)
	}
	writeTestBytes(t, filepath.Join(dataDir, selfHealFileName), raw)
}

func TestDouyinStory25BackfillPassSeedingExclusionsAndIdempotency(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cacheDir := filepath.Join(tmp, "cache")
	loc := appdirs.Locations{
		AppName:         "trace-test",
		Channel:         "test",
		Mode:            "test",
		DataDir:         dataDir,
		DefaultCacheDir: cacheDir,
		CredentialsDir:  filepath.Join(dataDir, "credentials"),
		LogsDir:         filepath.Join(dataDir, "logs"),
	}
	if err := appdirs.EnsureDirectories(loc); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := settings.Open(filepath.Join(dataDir, "settings.json"), cacheDir); err != nil {
		t.Fatal(err)
	}
	seedEarlierSelfHealMarkersBeforeStory25(t, dataDir)

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := download.NewManager(db, libStore, nil, settings.Default(cacheDir).Download, nil); err != nil {
		db.Close()
		t.Fatal(err)
	}

	const (
		secUIDAuto     = "MS4wLjABAAAA_SYNTHETIC_STORY25_SUB_AUTO"
		secUIDNoAuto   = "MS4wLjABAAAA_SYNTHETIC_STORY25_SUB_MANUAL"
		idPartialSeed  = "7300000000000001001"
		idPartialSkip  = "7300000000000001002"
		idPartialExcl  = "7300000000000001003"
		idTaskRequeue  = "7300000000000001004"
		idTaskExcl     = "7300000000000001005"
		idTaskSkipRec  = "7300000000000001006"
		idTaskOtherErr = "7300000000000001007"
		idTaskDegraded = "7300000000000001008"
		idUpdReset     = "7300000000000001009"
		idUpdExcl      = "7300000000000001010"
		idUpdCached    = "7300000000000001011"
		idUpdNoAuto    = "7300000000000001012"
	)

	saveDouyinItem := func(id, status string, skipAuto bool, missing []library.MissingRecord) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, "douyin", secUIDAuto, "videos", id)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		skipVer := 0
		if skipAuto {
			skipVer = library.DouyinCacheStandardVersion
		}
		meta := library.ItemMetadata{
			Version:                1,
			ID:                     "video:" + id,
			Site:                   "douyin",
			Kind:                   "video",
			Status:                 status,
			Title:                  "合成日常 " + id,
			PubTs:                  1764300000,
			CachedAt:               "2026-12-08T00:00:00Z",
			SkipAutoRecheck:        skipAuto,
			SkipAutoRecheckVersion: skipVer,
			Author:                 library.ItemAuthor{UID: secUIDAuto, Name: "合成博主"},
			Missing:                missing,
		}
		saved, sErr := libStore.SaveItemMetadataOnly(dir, meta)
		if sErr != nil {
			t.Fatalf("SaveItemMetadataOnly(%s): %v", id, sErr)
		}
		return saved
	}

	storyMissing := []library.MissingRecord{{Item: "detail", Reason: "该抖音作品当前不可见或已被删除（story_25_filter）"}}
	itemPartialSeed := saveDouyinItem(idPartialSeed, "partial", false, storyMissing)
	_ = saveDouyinItem(idPartialSkip, "partial", true, storyMissing)
	itemPartialExcl := saveDouyinItem(idPartialExcl, "partial", false, storyMissing)
	_ = saveDouyinItem(idTaskSkipRec, "complete", true, nil)
	_ = saveDouyinItem(idUpdCached, "complete", false, nil)

	insertTask := func(taskID, source, targetID, status, errKind, errMsg string) {
		t.Helper()
		if _, err := db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, 'douyin', 'video', ?, ?, 0, 1, '合成日常任务', '',
				0, ?, '合成博主', '', '', 0,
				?, '', ?, ?, '',
				0, 0, 0, '', '',
				'[]', '[]', '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', '')
		`, taskID, source, targetID, secUIDAuto, status, errKind, errMsg); err != nil {
			t.Fatalf("insert task %s: %v", taskID, err)
		}
	}

	insertTask("dl-s25-requeue", "manual", idTaskRequeue, "failed", "unavailable", "该抖音作品当前不可见或已被删除（story_25_filter）")
	insertTask("dl-s25-excl", "auto", idTaskExcl, "failed", "unavailable", "该抖音作品当前不可见或已被删除（story_25_filter）")
	insertTask("dl-s25-skiprec", "auto", idTaskSkipRec, "failed", "unavailable", "该抖音作品当前不可见或已被删除（story_25_filter）")
	insertTask("dl-other-err", "auto", idTaskOtherErr, "failed", "network", "请求抖音接口失败，请检查网络连接")
	insertTask("dl-degraded", "auto", idTaskDegraded, "failed", "degraded", "本地已有更高画质（story_25_filter）")

	// Seed subscriptions, cache_exclusions, and update_item rows in updates.db.
	updatesDB, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "updates.db"))
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	subMgr, err := subscription.NewManagerWithUpdatesDB(db, updatesDB, filepath.Join(dataDir, "subscriptions.json"), libStore, nil, nil, settings.Default(cacheDir).Subscription, nil)
	if err != nil {
		updatesDB.Close()
		db.Close()
		t.Fatal(err)
	}
	if _, err := subMgr.Create("自动缓存博主", "", []subscription.AccountRef{{
		Site: "douyin", UID: secUIDAuto, Name: "自动缓存博主",
	}}, subscription.SubRules{
		AutoCache: subscription.AutoCacheRule{
			Enabled: true,
			Since:   "2026-11-01T00:00:00Z",
			Types:   []string{"video", "draw"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := subMgr.Create("不自动缓存博主", "", []subscription.AccountRef{{
		Site: "douyin", UID: secUIDNoAuto, Name: "不自动缓存博主",
	}}, subscription.SubRules{}); err != nil {
		t.Fatal(err)
	}

	// Exclude itemPartialExcl, idTaskExcl (using alternate dynamic alias to verify alias handling), and idUpdExcl.
	for _, key := range []string{
		itemPartialExcl.ItemKey,
		"douyin:dynamic:" + idTaskExcl,
		"douyin:video:" + idUpdExcl,
	} {
		if err := subMgr.AddCacheExclusion(key, "douyin", "user_ignored"); err != nil {
			t.Fatalf("AddCacheExclusion(%s): %v", key, err)
		}
	}

	pubTsInWindow := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC).Unix()
	insertUpdate := func(uid, dynID string, pubTs int64) {
		t.Helper()
		if _, err := updatesDB.Exec(`
			INSERT INTO update_item (site, uid, dyn_id, pub_ts, type, snapshot, discovered_at, seen_at, baseline_snapshot, auto_task_id)
			VALUES ('douyin', ?, ?, ?, 'video', '{}', '2026-12-08T00:00:00Z', '', 0, 'unavailable')
		`, uid, dynID, pubTs); err != nil {
			t.Fatalf("insert update_item %s: %v", dynID, err)
		}
	}
	insertUpdate(secUIDAuto, idUpdReset, pubTsInWindow)
	insertUpdate(secUIDAuto, idUpdExcl, pubTsInWindow)
	insertUpdate(secUIDAuto, idUpdCached, pubTsInWindow)
	insertUpdate(secUIDNoAuto, idUpdNoAuto, pubTsInWindow)

	updatesDB.Close()
	db.Close()

	clockTime := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: clockTime},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	bClosed := false
	defer func() {
		if !bClosed {
			_ = b.Close()
		}
	}()
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	// 1. Partial library item seeded into quality_recheck (SkipAutoRecheck & cache_exclusions skipped).
	var foundRecheckKeys []string
	b.queue.mu.Lock()
	for _, e := range b.queue.tasks {
		if isQualityRecheckRecord(e.rec) && e.rec.Site == string(site.Douyin) {
			foundRecheckKeys = append(foundRecheckKeys, e.rec.RecheckItemKeys...)
		}
	}
	b.queue.mu.Unlock()
	if len(foundRecheckKeys) != 1 || foundRecheckKeys[0] != itemPartialSeed.ItemKey {
		t.Fatalf("seeded Douyin quality_recheck keys = %v, want [%s]", foundRecheckKeys, itemPartialSeed.ItemKey)
	}

	// 2. Download tasks: ONLY dl-s25-requeue transitioned to queued + source="auto".
	checkTask := func(taskID, wantStatus, wantSource string) {
		t.Helper()
		task, ok, err := b.dl.GetTask(taskID)
		if err != nil || !ok {
			t.Fatalf("GetTask(%s): ok=%v err=%v", taskID, ok, err)
		}
		if task.Status != wantStatus {
			t.Errorf("task %s status = %q, want %q", taskID, task.Status, wantStatus)
		}
		if wantSource != "" && task.Source != wantSource {
			t.Errorf("task %s source = %q, want %q", taskID, task.Source, wantSource)
		}
	}
	checkTask("dl-s25-requeue", "queued", "auto")
	checkTask("dl-s25-excl", "failed", "")
	checkTask("dl-s25-skiprec", "failed", "")
	checkTask("dl-other-err", "failed", "")
	checkTask("dl-degraded", "failed", "")

	// 3. Self-heal marker stamped with exact counts and sanitized log summary.
	rec, ok := b.selfHeal.marker(selfHealMarkerDouyinStory25BackfillV1)
	if !ok {
		t.Fatalf("expected marker %q to be stamped", selfHealMarkerDouyinStory25BackfillV1)
	}
	if rec.Stats["recheckSeeded"] != 1 || rec.Stats["requeuedTasks"] != 1 || rec.Stats["resetUpdates"] != 1 {
		t.Fatalf("unexpected marker stats: %+v", rec.Stats)
	}

	if err := b.Close(); err != nil {
		t.Fatalf("b.Close: %v", err)
	}
	bClosed = true

	// Verify updates.db auto_task_id state directly.
	uDB2, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "updates.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer uDB2.Close()
	checkUpdateTaskID := func(uid, dynID, want string) {
		t.Helper()
		var got string
		if err := uDB2.QueryRow(`SELECT auto_task_id FROM update_item WHERE site='douyin' AND uid=? AND dyn_id=?`, uid, dynID).Scan(&got); err != nil {
			t.Fatalf("query update_item %s: %v", dynID, err)
		}
		if got != want {
			t.Errorf("update_item %s auto_task_id = %q, want %q", dynID, got, want)
		}
	}
	checkUpdateTaskID(secUIDAuto, idUpdReset, "")
	checkUpdateTaskID(secUIDAuto, idUpdExcl, "unavailable")
	checkUpdateTaskID(secUIDAuto, idUpdCached, "unavailable")
	checkUpdateTaskID(secUIDNoAuto, idUpdNoAuto, "unavailable")

	// Verify trace.log summary is sanitized (counts only, no IDs or paths).
	rawLog, err := os.ReadFile(filepath.Join(loc.LogsDir, "trace.log"))
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	logStr := string(rawLog)
	const wantSummary = "self-heal douyin_story25_backfill_v1 summary: recheckSeeded=1 requeuedTasks=1 resetUpdates=1"
	if !strings.Contains(logStr, wantSummary) {
		t.Fatalf("trace.log missing %q:\n%s", wantSummary, logStr)
	}
	for _, line := range strings.Split(logStr, "\n") {
		if strings.Contains(line, "self-heal douyin_story25_backfill_v1") {
			if strings.Contains(line, idTaskRequeue) || strings.Contains(line, idPartialSeed) || strings.Contains(line, secUIDAuto) || strings.Contains(line, cacheDir) {
				t.Fatalf("self-heal log line leaked ID or path: %s", line)
			}
		}
	}
	if strings.Contains(logStr, secUIDAuto) || strings.Contains(logStr, cacheDir) {
		t.Fatalf("trace.log leaked sec_uid or cache path:\n%s", logStr)
	}

	// 4. Second startup must NOT re-run one-time pass (even if a new failed task is added later).
	db2, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db2.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-s25-late', 'douyin', 'video', 'auto', '7300000000000001999', 0, 1, '晚到的任务', '',
			0, ?, '合成博主', '', '', 0,
			'failed', '', 'unavailable', 'story_25_filter', '',
			0, 0, 0, '', '',
			'[]', '[]', '2026-12-09T00:00:00Z', '2026-12-09T00:00:00Z', '')
	`, secUIDAuto); err != nil {
		db2.Close()
		t.Fatal(err)
	}
	db2.Close()

	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: clockTime.Add(time.Hour)},
	})
	if err != nil {
		t.Fatalf("second NewBackend: %v", err)
	}
	defer func() { _ = b2.Close() }()
	waitCtx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := b2.WaitBackgroundSelfHeal(waitCtx2); err != nil {
		t.Fatalf("second WaitBackgroundSelfHeal: %v", err)
	}
	if lateTask, ok, err := b2.dl.GetTask("dl-s25-late"); err != nil || !ok || lateTask.Status != "failed" {
		t.Fatalf("one-time pass unexpectedly re-ran on second startup: ok=%v err=%v status=%q", ok, err, lateTask.Status)
	}
}

func TestDouyinStory25BackfillPassCancelSafeAndNonBlockingStartup(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cacheDir := filepath.Join(tmp, "cache")
	loc := appdirs.Locations{
		AppName:         "trace-test",
		Channel:         "test",
		Mode:            "test",
		DataDir:         dataDir,
		DefaultCacheDir: cacheDir,
		CredentialsDir:  filepath.Join(dataDir, "credentials"),
		LogsDir:         filepath.Join(dataDir, "logs"),
	}
	if err := appdirs.EnsureDirectories(loc); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := settings.Open(filepath.Join(dataDir, "settings.json"), cacheDir); err != nil {
		t.Fatal(err)
	}
	seedEarlierSelfHealMarkersBeforeStory25(t, dataDir)

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := download.NewManager(db, libStore, nil, settings.Default(cacheDir).Download, nil); err != nil {
		db.Close()
		t.Fatal(err)
	}

	const secUID = "MS4wLjABAAAA_SYNTHETIC_STORY25_CANCEL"
	const partialID = "7300000000000002001"
	const failedID = "7300000000000002002"
	dir := filepath.Join(cacheDir, "douyin", secUID, "videos", partialID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItemMetadataOnly(dir, library.ItemMetadata{
		Version:  1,
		ID:       "video:" + partialID,
		Site:     "douyin",
		Kind:     "video",
		Status:   "partial",
		Title:    "取消安全测试",
		PubTs:    1764300000,
		CachedAt: "2026-12-08T00:00:00Z",
		Author:   library.ItemAuthor{UID: secUID, Name: "合成博主"},
		Missing:  []library.MissingRecord{{Item: "detail", Reason: "story_25_filter"}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-s25-cancel', 'douyin', 'video', 'auto', ?, 0, 1, '取消测试任务', '',
			0, ?, '合成博主', '', '', 0,
			'failed', '', 'unavailable', 'story_25_filter', '',
			0, 0, 0, '', '',
			'[]', '[]', '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', '')
	`, failedID, secUID); err != nil {
		t.Fatal(err)
	}
	db.Close()

	entered := make(chan struct{}, 1)
	restoreHook := setSelfHealMetaItemHookForTest(func(ctx context.Context, _ string) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	})

	start := time.Now()
	b1, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	elapsed := time.Since(start)
	if err != nil {
		restoreHook()
		t.Fatalf("NewBackend: %v", err)
	}
	if elapsed > 3*time.Second {
		restoreHook()
		_ = b1.Close()
		t.Fatalf("NewBackend blocked for %v while douyin_story25_backfill_v1 was held", elapsed)
	}

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		restoreHook()
		_ = b1.Close()
		t.Fatal("timed out waiting for Phase 2A meta hook")
	}

	// Close cancels Phase 2A before Finalize runs.
	if err := b1.Close(); err != nil {
		restoreHook()
		t.Fatalf("b1.Close: %v", err)
	}
	restoreHook()

	// Verify marker was NOT prematurely stamped on cancel.
	rawSH, err := os.ReadFile(filepath.Join(dataDir, selfHealFileName))
	if err != nil {
		t.Fatal(err)
	}
	var shDoc selfHealFile
	if err := json.Unmarshal(rawSH, &shDoc); err != nil {
		t.Fatal(err)
	}
	if _, ok := shDoc.Markers[selfHealMarkerDouyinStory25BackfillV1]; ok {
		t.Fatalf("marker %q prematurely stamped after cancel", selfHealMarkerDouyinStory25BackfillV1)
	}

	// Second startup without hook completes cleanly and stamps marker.
	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("b2 NewBackend: %v", err)
	}
	defer func() { _ = b2.Close() }()
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b2.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("b2 WaitBackgroundSelfHeal: %v", err)
	}
	if !b2.selfHeal.hasMarker(selfHealMarkerDouyinStory25BackfillV1) {
		t.Fatalf("expected marker %q stamped after resumed completion", selfHealMarkerDouyinStory25BackfillV1)
	}
	task, ok, err := b2.dl.GetTask("dl-s25-cancel")
	if err != nil || !ok || task.Status != "queued" || task.Source != "auto" {
		t.Fatalf("resumed pass did not requeue dl-s25-cancel: ok=%v err=%v status=%q source=%q", ok, err, task.Status, task.Source)
	}
}

func TestDouyinStory25BackfillPassCapsTaskRequeues(t *testing.T) {
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cacheDir := filepath.Join(tmp, "cache")
	loc := appdirs.Locations{
		AppName:         "trace-test",
		Channel:         "test",
		Mode:            "test",
		DataDir:         dataDir,
		DefaultCacheDir: cacheDir,
		CredentialsDir:  filepath.Join(dataDir, "credentials"),
		LogsDir:         filepath.Join(dataDir, "logs"),
	}
	if err := appdirs.EnsureDirectories(loc); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := settings.Open(filepath.Join(dataDir, "settings.json"), cacheDir); err != nil {
		t.Fatal(err)
	}
	seedEarlierSelfHealMarkersBeforeStory25(t, dataDir)

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if _, err := download.NewManager(db, libStore, nil, settings.Default(cacheDir).Download, nil); err != nil {
		db.Close()
		t.Fatal(err)
	}

	const totalSeeded = douyinStory25MaxTaskRequeues + 5
	for i := 0; i < totalSeeded; i++ {
		if _, err := db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, 'douyin', 'video', 'auto', ?, 0, 1, '批量日常', '',
				0, 'MS4wLjABAAAA_SYNTHETIC_CAP', '合成博主', '', '', 0,
				'failed', '', 'unavailable', '该抖音作品当前不可见或已被删除（story_25_filter）', '',
				0, 0, 0, '', '',
				'[]', '[]', ?, ?, '')
		`, fmt.Sprintf("dl-cap-%02d", i), fmt.Sprintf("7300000000000003%03d", i),
			fmt.Sprintf("2026-12-08T00:%02d:00Z", i), fmt.Sprintf("2026-12-08T00:%02d:00Z", i)); err != nil {
			db.Close()
			t.Fatal(err)
		}
	}
	db.Close()

	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatal(err)
	}

	rec, ok := b.selfHeal.marker(selfHealMarkerDouyinStory25BackfillV1)
	if !ok {
		t.Fatalf("missing marker %q", selfHealMarkerDouyinStory25BackfillV1)
	}
	if rec.Stats["requeuedTasks"] != douyinStory25MaxTaskRequeues {
		t.Fatalf("requeuedTasks = %d, want cap %d", rec.Stats["requeuedTasks"], douyinStory25MaxTaskRequeues)
	}
}
