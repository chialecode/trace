package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/storage"
	"github.com/chialecode/trace/internal/subscription"
)

func seedEarlierSelfHealMarkersBeforeWeiboValidation(t *testing.T, dataDir string) {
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
			selfHealMarkerDouyinStory25BackfillV1:        {"completedAt": "2026-12-09T00:00:00Z"},
		},
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("marshal earlier markers: %v", err)
	}
	writeTestBytes(t, filepath.Join(dataDir, selfHealFileName), raw)
}

func TestWeiboVideoValidationBackfillPassSeedingExclusionsAndIdempotency(t *testing.T) {
	t.Parallel()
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
	seedEarlierSelfHealMarkersBeforeWeiboValidation(t, dataDir)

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
		uid                 = "1000000099"
		idPartialDur        = "5000000000009201"
		idPartialAudio      = "5000000000009202"
		idPartialBlockedExt = "5000000000009203"
		idPartialSkipAuto   = "5000000000009204"
		idPartialExcluded   = "5000000000009205"
		idUncachedRequeue   = "5000000000009206"
		idUncachedExcl      = "5000000000009207"
		idUnrelated404      = "5000000000009208"
		idDegradedTask      = "5000000000009209"
	)

	saveWeiboPartial := func(mid string, skipAuto bool, missingReason string) library.ItemMetadata {
		t.Helper()
		dir, err := library.WeiboPostDir(cacheDir, uid, mid, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		skipVer := 0
		if skipAuto {
			skipVer = library.WeiboCacheStandardVersion
		}
		saved, sErr := libStore.SaveItemMetadataOnly(dir, library.ItemMetadata{
			Version:                1,
			ID:                     "dynamic:" + mid,
			Site:                   "weibo",
			Kind:                   "dynamic",
			Status:                 "partial",
			Title:                  "合成微博 " + mid,
			PubTs:                  1764300000,
			CachedAt:               "2026-12-08T00:00:00Z",
			SkipAutoRecheck:        skipAuto,
			SkipAutoRecheckVersion: skipVer,
			Author:                 library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
			Missing:                []library.MissingRecord{{Item: "video.mp4", Reason: missingReason}},
		})
		if sErr != nil {
			t.Fatalf("SaveItemMetadataOnly(%s): %v", mid, sErr)
		}
		return saved
	}

	itemDur := saveWeiboPartial(idPartialDur, false, "视频尚未完成 (schema_changed)")
	itemAudio := saveWeiboPartial(idPartialAudio, false, "视频尚未完成 (schema_changed)")
	itemBlocked := saveWeiboPartial(idPartialBlockedExt, false, "视频尚未完成 (blocked)")
	_ = saveWeiboPartial(idPartialSkipAuto, true, "视频尚未完成 (blocked)")
	itemExcl := saveWeiboPartial(idPartialExcluded, false, "视频尚未完成 (schema_changed)")

	insertWeiboTask := func(taskID, targetID, status, errKind, errMsg string) {
		t.Helper()
		itemKey := library.CanonicalItemKey("weibo", "dynamic", targetID)
		if _, err := db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, 'weibo', 'dynamic', 'manual', ?, 0, 1, '合成微博任务', '',
				0, ?, '合成博主', '', '', 0,
				?, '', ?, ?, '',
				0, 0, 0, ?, '',
				'[]', '[]', '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', '')
		`, taskID, targetID, uid, status, errKind, errMsg, itemKey); err != nil {
			t.Fatalf("insert task %s: %v", taskID, err)
		}
	}

	insertWeiboTask("dl-wb-dur", idPartialDur, "failed", "schema_changed", "download: 单文件 MP4 校验失败：MP4 时长 122.0 秒与站点给的 156.0 秒相差 34.0 秒，超过允许容差 4.7 秒")
	insertWeiboTask("dl-wb-audio", idPartialAudio, "failed", "schema_changed", "download: 单文件 MP4 校验失败：MP4 缺少有效视频轨")
	insertWeiboTask("dl-wb-blocked-ext", idPartialBlockedExt, "failed", "blocked", "媒体域名不在允许列表中: v.iask.com")
	insertWeiboTask("dl-wb-skipauto", idPartialSkipAuto, "failed", "blocked", "媒体域名不在允许列表中: v.iask.com")
	insertWeiboTask("dl-wb-excl", idPartialExcluded, "failed", "schema_changed", "download: 单文件 MP4 校验失败：MP4 缺少有效视频轨")
	insertWeiboTask("dl-wb-uncached", idUncachedRequeue, "failed", "blocked", "媒体域名不在允许列表中: gslb.miaopai.com")
	insertWeiboTask("dl-wb-uncached-excl", idUncachedExcl, "failed", "blocked", "媒体域名不在允许列表中: ask.ivideo.sina.com.cn")
	insertWeiboTask("dl-wb-404", idUnrelated404, "failed", "unavailable", "微博内容不存在")
	insertWeiboTask("dl-wb-degraded", idDegradedTask, "failed", "degraded", "本地已有有效缓存（媒体域名不在允许列表中）")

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
	for _, key := range []string{
		itemExcl.ItemKey,
		library.CanonicalItemKey("weibo", "dynamic", idUncachedExcl),
	} {
		if err := subMgr.AddCacheExclusion(key, "weibo", "user_ignored"); err != nil {
			t.Fatalf("AddCacheExclusion(%s): %v", key, err)
		}
	}
	updatesDB.Close()
	db.Close()

	clockTime := time.Date(2026, 12, 10, 2, 0, 0, 0, time.UTC)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: clockTime},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.WaitBackgroundSelfHeal(waitCtx); err != nil {
		_ = b.Close()
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	// 1. Exactly the 3 eligible partial Weibo items are seeded into quality_recheck.
	var seededKeys []string
	b.queue.mu.Lock()
	for _, e := range b.queue.tasks {
		if isQualityRecheckRecord(e.rec) && e.rec.Site == string(site.Weibo) {
			seededKeys = append(seededKeys, e.rec.RecheckItemKeys...)
		}
	}
	b.queue.mu.Unlock()
	wantKeys := []string{itemDur.ItemKey, itemAudio.ItemKey, itemBlocked.ItemKey}
	slices.Sort(seededKeys)
	slices.Sort(wantKeys)
	if !slices.Equal(seededKeys, wantKeys) {
		_ = b.Close()
		t.Fatalf("seeded Weibo quality_recheck keys = %v, want %v", seededKeys, wantKeys)
	}

	// 2. Only the uncached non-excluded matching task was requeued via RequeueSelfHealTask.
	checkTask := func(taskID, wantStatus, wantSource string) {
		t.Helper()
		tk, ok, err := b.dl.GetTask(taskID)
		if err != nil || !ok {
			t.Fatalf("GetTask(%s): ok=%v err=%v", taskID, ok, err)
		}
		if tk.Status != wantStatus {
			t.Errorf("task %s status = %q, want %q", taskID, tk.Status, wantStatus)
		}
		if wantSource != "" && tk.Source != wantSource {
			t.Errorf("task %s source = %q, want %q", taskID, tk.Source, wantSource)
		}
	}
	checkTask("dl-wb-uncached", "queued", "auto")
	checkTask("dl-wb-dur", "failed", "")
	checkTask("dl-wb-audio", "failed", "")
	checkTask("dl-wb-blocked-ext", "failed", "")
	checkTask("dl-wb-skipauto", "failed", "")
	checkTask("dl-wb-excl", "failed", "")
	checkTask("dl-wb-uncached-excl", "failed", "")
	checkTask("dl-wb-404", "failed", "")
	checkTask("dl-wb-degraded", "failed", "")

	// 3. Marker stamped with exact counts and zero schema bump.
	rec, ok := b.selfHeal.marker(selfHealMarkerWeiboVideoValidationBackfillV1)
	if !ok {
		_ = b.Close()
		t.Fatalf("missing marker %q", selfHealMarkerWeiboVideoValidationBackfillV1)
	}
	if rec.Stats["recheckSeeded"] != 3 || rec.Stats["requeuedTasks"] != 1 {
		_ = b.Close()
		t.Fatalf("unexpected marker stats: %+v", rec.Stats)
	}
	if err := b.Close(); err != nil {
		t.Fatalf("b.Close: %v", err)
	}

	// 4. Restart idempotency: second NewBackend does not re-seed or re-requeue.
	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: clockTime.Add(time.Hour)},
	})
	if err != nil {
		t.Fatalf("NewBackend(restart): %v", err)
	}
	defer func() { _ = b2.Close() }()
	waitCtx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	if err := b2.WaitBackgroundSelfHeal(waitCtx2); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal(restart): %v", err)
	}
	rec2, ok2 := b2.selfHeal.marker(selfHealMarkerWeiboVideoValidationBackfillV1)
	if !ok2 || rec2.CompletedAt != rec.CompletedAt {
		t.Fatalf("marker should remain idempotent across restart: before=%+v after=%+v", rec, rec2)
	}
}

func TestWeiboQualityRecheckResolvesLegacyBlockedExternalVideoTask(t *testing.T) {
	t.Parallel()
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
	seedEarlierSelfHealMarkersBeforeWeiboValidation(t, dataDir)

	const (
		uid = "1000000088"
		mid = "5000000000009301"
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "/ajax/statuses/show"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"idstr": "` + mid + `",
				"mblogid": "O00000931",
				"created_at": "Sat Nov 04 12:00:00 +0800 2017",
				"text_raw": "老旧外链视频恢复测试",
				"user": {"idstr": "` + uid + `", "screen_name": "合成测试博主"},
				"page_info": {
					"object_type": "video",
					"object_id": "1038003:syn_recheck_ext",
					"page_title": "合成外部视频标题",
					"media_info": {
						"duration": 135,
						"h5_url": "http://video.sina.com.cn/v/b/synthetic_recheck.html",
						"stream_url": "http://v.iask.com/v_play_ipad.php?vid=999999",
						"mp4_sd_url": "http://ask.ivideo.sina.com.cn/v_play_ipad.php?vid=999999"
					}
				}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		WeiboOpts: weibo.ClientOptions{
			AllowLocalhost: true,
			MinInterval:    -1,
			JitterMax:      -1,
			Endpoints: weibo.Endpoints{
				StatusesShow: srv.URL + "/ajax/statuses/show",
			},
		},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() { _ = b.Close() }()
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}
	if _, err := b.credMgr.Weibo().SaveWeiboManual("SUB=synth_wb_sub_01; XSRF-TOKEN=synth_wb_xsrf_01"); err != nil {
		t.Fatalf("SaveWeiboManual: %v", err)
	}

	// Seed a partial Weibo item + failed(blocked) download task matching #2/#3/#4/#7/#8.
	itemDir, err := library.WeiboPostDir(cacheDir, uid, mid, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(itemDir, 0o755); err != nil {
		t.Fatal(err)
	}
	saved, err := b.lib.SaveItemMetadataOnly(itemDir, library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:" + mid,
		Site:        "weibo",
		Kind:        "dynamic",
		Status:      "partial",
		Title:       "老旧外链视频恢复测试",
		Desc:        "老旧外链视频恢复测试",
		DynamicType: "video",
		Duration:    135,
		Author:      library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成测试博主"},
		Missing:     []library.MissingRecord{{Item: "video.mp4", Reason: "视频尚未完成 (blocked)"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-old-blocked', 'weibo', 'dynamic', 'manual', ?, 0, 1, '老旧外链视频恢复测试', '',
			0, ?, '合成测试博主', '', '', 0,
			'failed', '', 'blocked', '媒体域名不在允许列表中: v.iask.com', '',
			0, 0, 0, ?, ?,
			'[]', '[]', '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', '')
	`, mid, uid, saved.ItemKey, itemDir); err != nil {
		t.Fatalf("insert failed task: %v", err)
	}

	b.dl.Start(context.Background())

	// Execute one quality_recheck step -> fetches external card, supersedes old failed task, completes cleanly.
	enq, postInspect, conflict, err := b.executeOneQualityRecheckItem(context.Background(), site.Weibo, CacheQueueOriginStockRecheck, saved)
	if err != nil {
		t.Fatalf("executeOneQualityRecheckItem: %v", err)
	}
	if postInspect != nil {
		postInspect()
	}
	if conflict != nil {
		t.Fatalf("unexpected conflict: %+v", conflict)
	}
	if len(enq.taskIDs) != 1 {
		t.Fatalf("expected 1 enqueued recovery task, got %+v", enq)
	}

	// Wait for the enqueued recovery task to finish.
	deadline := time.Now().Add(10 * time.Second)
	var finalTask download.Task
	for time.Now().Before(deadline) {
		tk, ok, gErr := b.dl.GetTask(enq.taskIDs[0])
		if gErr == nil && ok && (tk.Status == "completed" || tk.Status == "failed" || tk.Status == "partial") {
			finalTask = tk
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if finalTask.Status != "completed" {
		t.Fatalf("recovery task status=%q err=%q, want completed", finalTask.Status, finalTask.ErrorMessage)
	}

	// Old failed(blocked) task must have been superseded.
	if _, stillThere, _ := b.dl.GetTask("dl-old-blocked"); stillThere {
		t.Fatalf("old failed(blocked) task dl-old-blocked should be superseded")
	}

	// Library item is now cleanly complete with honest external video RichCard and zero missing items.
	healed, ok, err := b.lib.GetItem(saved.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(healed): ok=%v err=%v", ok, err)
	}
	if healed.Status != "complete" || len(healed.Missing) != 0 || healed.Duration != 0 || healed.Card == nil || healed.Card.Label != "外部视频链接" {
		t.Fatalf("unexpected healed item: status=%q missing=%+v dur=%d card=%+v", healed.Status, healed.Missing, healed.Duration, healed.Card)
	}
}

func TestWeiboLegacyListPollCorroboratedStaleDurationNoFalseConflict(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	loc := appdirs.Locations{
		DataDir:         filepath.Join(dir, "data"),
		DefaultCacheDir: filepath.Join(dir, "cache"),
		CredentialsDir:  filepath.Join(dir, "data", "credentials"),
		LogsDir:         filepath.Join(dir, "data", "logs"),
	}
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() { _ = b.Close() }()
	waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	const (
		uid = "1000000011"
		mid = "5000000000009501"
		oid = "2017607:syn_stale_list_001"
	)
	cachedMeta := library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + mid,
		ItemKey:              "weibo:dynamic:" + mid,
		RawID:                mid,
		Site:                 "weibo",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "合成历史过时时长视频",
		Desc:                 "合成历史过时时长视频",
		Text:                 "合成历史过时时长视频",
		DynamicType:          "video",
		Duration:             122,
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		AssetIDs:             []string{oid},
		Author:               library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", Width: 1280, Height: 720, Bitrate: 794654},
		Media:                []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: 12114506, Duration: 122}},
	}

	makeLegacyPost := func(postOID string, durSec int, legacyFallback bool) weibo.Post {
		sel := weibo.VideoStream{
			URL:         "https://f.video.weibocdn.com/syn_list_fallback.mp4",
			DurationSec: durSec,
			Width:       853,
			Height:      480,
		}
		return weibo.Post{
			Mid:      mid,
			Author:   weibo.AuthorSummary{UID: uid, ScreenName: "合成博主"},
			Text:     "合成历史过时时长视频",
			RuleType: weibo.RuleTypeVideo,
			Video: &weibo.VideoAsset{
				ObjectID:       postOID,
				DurationSec:    durSec,
				Selected:       &sel,
				Streams:        []weibo.VideoStream{sel},
				LegacyFallback: legacyFallback,
			},
		}
	}

	// 1. mymblog LegacyFallback poll (same MediaID, ExpectedSize==0, local 122s < remote stale 156s):
	// must NOT raise a false duration conflict.
	dec1 := b.inspectWeiboCachedPostDeferred(makeLegacyPost(oid, 156, true), cachedMeta, "cache_queue")
	if dec1.action == inspectConflict {
		t.Fatalf("LegacyFallback poll with same MediaID and corroborable stale duration must NOT conflict, got %+v", dec1)
	}

	// 2. Different MediaID under LegacyFallback MUST STILL raise ConflictReasonMedia.
	dec2 := b.inspectWeiboCachedPostDeferred(makeLegacyPost("2017607:syn_replaced_vid_002", 156, true), cachedMeta, "cache_queue")
	if dec2.action != inspectConflict {
		t.Fatalf("LegacyFallback poll with replaced MediaID MUST raise conflict, got action=%v", dec2.action)
	}

	// 3. Remote shorter than local (e.g. 90s < 122s) under LegacyFallback MUST STILL raise conflict.
	dec3 := b.inspectWeiboCachedPostDeferred(makeLegacyPost(oid, 90, true), cachedMeta, "cache_queue")
	if dec3.action != inspectConflict {
		t.Fatalf("LegacyFallback poll with shorter remote duration (90s < 122s) MUST raise conflict, got action=%v", dec3.action)
	}

	// 4. Full statuses/show (LegacyFallback=false) without matching ExpectedSize+Bitrate MUST STILL raise conflict.
	dec4 := b.inspectWeiboCachedPostDeferred(makeLegacyPost(oid, 156, false), cachedMeta, "cache_queue")
	if dec4.action != inspectConflict {
		t.Fatalf("full statuses/show without size+bitrate corroboration MUST raise conflict, got action=%v", dec4.action)
	}
}
