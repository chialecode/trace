package service

import (
	"context"
	"encoding/json"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/storage"
)

func TestStartupStockSelfHealWeiboBlockedCardCover(t *testing.T) {
	// Not parallel because setSelfHealHashHookForTest uses a package-level hook.
	var hashCalls atomic.Int32
	restoreHash := setSelfHealHashHookForTest(func(_ context.Context, _, _, _ string) (string, error) {
		hashCalls.Add(1)
		return "", nil
	})
	defer restoreHash()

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

	// Pre-seed all earlier markers so ONLY weibo_blocked_card_cover_v1 runs.
	seedSelfHeal := map[string]any{
		"version": 1,
		"markers": map[string]map[string]any{
			selfHealMarkerSwapV1:                         {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerHashMismatchLocalModifiedV1:    {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerMediaIDOfflineBackfillV1:       {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerBiliVideoTextHistoryBackfillV1: {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerStockQualityRecheckSeedV1:      {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerStockBiliProbedRecheckSeedV1:   {"completedAt": "2026-12-07T00:00:00Z"},
			selfHealMarkerStockDyWbRetryRecheckSeedV1:    {"completedAt": "2026-12-07T00:00:00Z"},
		},
	}
	seedSHBytes, _ := json.Marshal(seedSelfHeal)
	writeTestBytes(t, filepath.Join(dataDir, selfHealFileName), seedSHBytes)

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	// Ensure download_tasks schema exists before seeding partial rows.
	if _, err := download.NewManager(db, libStore, nil, settings.Default(cacheDir).Download, nil); err != nil {
		db.Close()
		t.Fatal(err)
	}

	insertPartialTask := func(taskID, siteName, kind, targetID, coverURL, errMsg, itemKey, itemDir string) {
		t.Helper()
		filesJSON, _ := json.Marshal([]download.TaskFileProgress{{
			Role:   "cover",
			Path:   "cover",
			Status: "failed",
			Error:  errMsg,
		}})
		if _, err := db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, ?, ?, 'queue', ?, 0, 1, '合成卡片微博', '',
				0, '1000000001', '合成博主', '', ?, 0,
				'partial', '', '', ?, '',
				0, 0, 0, ?, ?,
				?, '[]', '2026-12-08T00:00:00Z', '2026-12-08T00:00:00Z', '')
		`, taskID, siteName, kind, targetID, coverURL, errMsg, itemKey, itemDir, string(filesJSON)); err != nil {
			db.Close()
			t.Fatalf("insert task %s: %v", taskID, err)
		}
	}

	seedWeiboCardItem := func(mid string, forward bool, card *library.ItemRichCard, origin *library.ItemOrigin, media []library.MediaFile, notePages []library.NotePageRecord, missing []library.MissingRecord) library.ItemMetadata {
		t.Helper()
		dir, err := library.WeiboPostDir(cacheDir, "1000000001", mid, forward)
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		saved, err := libStore.SaveItem(dir, library.ItemMetadata{
			Version:     1,
			ID:          "dynamic:" + mid,
			Site:        "weibo",
			Kind:        "dynamic",
			Status:      "partial",
			Title:       "合成卡片微博 " + mid,
			Desc:        "合成卡片微博正文",
			Text:        "合成卡片微博正文",
			DynamicType: "word",
			TypeLabel:   "文字",
			URL:         "https://weibo.com/1000000001/" + mid,
			PubTs:       1765100100,
			CachedAt:    "2026-12-08T00:00:00Z",
			Author:      library.ItemAuthor{Site: "weibo", UID: "1000000001", Name: "合成博主"},
			Card:        card,
			Origin:      origin,
			Media:       media,
			NotePages:   notePages,
			Missing:     missing,
		})
		if err != nil {
			db.Close()
			t.Fatalf("SaveItem(%s): %v", mid, err)
		}
		return saved
	}

	blockedMissing := []library.MissingRecord{{Item: "cover", Reason: "封面保存失败 (blocked)"}}
	webpageCard := &library.ItemRichCard{Kind: "webpage", Label: "网页链接", Title: "合成外部专栏", URL: "https://example.com/col"}

	// Eligible #1: off-allowlist sinajs placeholder cover_url on outer card.
	itemHeal1 := seedWeiboCardItem("5000000000000601", false, webpageCard, nil, nil, nil, blockedMissing)
	insertPartialTask("dl-heal-601", "weibo", "dynamic", "5000000000000601",
		"https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png",
		"封面保存失败 (blocked)", itemHeal1.ItemKey, itemHeal1.ItemDir)

	// Eligible #2: off-allowlist third-party CDN cover_url on forwarded origin card.
	itemHeal2 := seedWeiboCardItem("5000000000000602", true, nil, &library.ItemOrigin{
		ID:   "5000000000000699",
		Text: "转发原博",
		Card: webpageCard,
	}, nil, nil, blockedMissing)
	insertPartialTask("dl-heal-602", "weibo", "dynamic", "5000000000000602",
		"https://pic1.zhimg.com/v2-synth602.jpg",
		"封面保存失败 (blocked)", itemHeal2.ItemKey, itemHeal2.ItemDir)

	// Eligible #3: empty task cover_url (e.g. stripped query params) on card-only blocked item.
	itemHeal3 := seedWeiboCardItem("5000000000000603", false, webpageCard, nil, nil, nil, blockedMissing)
	insertPartialTask("dl-heal-603", "weibo", "dynamic", "5000000000000603",
		"",
		"封面保存失败 (blocked)", itemHeal3.ItemKey, itemHeal3.ItemDir)

	// Eligible #4: card-only blocked item with no matching download_tasks row.
	itemHeal4 := seedWeiboCardItem("5000000000000604", false, webpageCard, nil, nil, nil, blockedMissing)

	// Untouched #1: valid sinaimg.cn cover_url -> must stay partial (not silently dismissed).
	itemKeepSinaimg := seedWeiboCardItem("5000000000000611", false, webpageCard, nil, nil, nil, blockedMissing)
	insertPartialTask("dl-keep-611", "weibo", "dynamic", "5000000000000611",
		"https://wx1.sinaimg.cn/large/synth_valid.jpg",
		"封面保存失败 (blocked)", itemKeepSinaimg.ItemKey, itemKeepSinaimg.ItemDir)

	// Untouched #2: non-blocked cover failure reason (network).
	itemKeepNet := seedWeiboCardItem("5000000000000612", false, webpageCard, nil, nil, nil,
		[]library.MissingRecord{{Item: "cover", Reason: "封面保存失败 (network)"}})
	insertPartialTask("dl-keep-612", "weibo", "dynamic", "5000000000000612",
		"https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png",
		"封面保存失败 (network)", itemKeepNet.ItemKey, itemKeepNet.ItemDir)

	// Untouched #3: non-cover missing record.
	itemKeepPage := seedWeiboCardItem("5000000000000613", false, webpageCard, nil, nil, nil,
		[]library.MissingRecord{{Item: "page_01", Reason: "第 01 张图片已在源站失效"}})
	insertPartialTask("dl-keep-613", "weibo", "dynamic", "5000000000000613",
		"https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png",
		"第 01 张图片已在源站失效", itemKeepPage.ItemKey, itemKeepPage.ItemDir)

	// Untouched #4: media-bearing Weibo item -> must remain partial AND never be hashed!
	imgBytes := makeSelfHealJPEG(t, 40, 30, color.RGBA{R: 20, G: 140, B: 200, A: 255})
	mediaDir, err := library.WeiboPostDir(cacheDir, "1000000001", "5000000000000614", false)
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(mediaDir, "images", "01.jpg"), imgBytes)
	itemKeepMedia := seedWeiboCardItem("5000000000000614", false, webpageCard, nil,
		[]library.MediaFile{{
			Role:   "image",
			Path:   "images/01.jpg",
			Bytes:  int64(len(imgBytes)),
			SHA256: sha256HexSelfHealTest(imgBytes),
			Width:  40,
			Height: 30,
		}},
		[]library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 40, Height: 30}},
		blockedMissing)
	insertPartialTask("dl-keep-614", "weibo", "dynamic", "5000000000000614",
		"https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png",
		"封面保存失败 (blocked)", itemKeepMedia.ItemKey, itemKeepMedia.ItemDir)

	// Untouched #5: no card present on item.
	itemKeepNoCard := seedWeiboCardItem("5000000000000615", false, nil, nil, nil, nil, blockedMissing)
	insertPartialTask("dl-keep-615", "weibo", "dynamic", "5000000000000615",
		"https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png",
		"封面保存失败 (blocked)", itemKeepNoCard.ItemKey, itemKeepNoCard.ItemDir)

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	desk := NewMockDesktop()
	clock := &fixedClock{t: time.Date(2026, 12, 8, 12, 30, 0, 0, time.UTC)}
	b1, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          desk,
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatalf("NewBackend #1: %v", err)
	}
	if err := b1.WaitBackgroundSelfHeal(context.Background()); err != nil {
		_ = b1.Close()
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}
	if hashCalls.Load() != 0 {
		_ = b1.Close()
		t.Fatalf("metadata-only self-heal must not hash files, got %d hash calls", hashCalls.Load())
	}

	// Verify all 4 eligible items healed to complete + CacheStandardVersion=6 + empty Missing.
	for _, key := range []string{itemHeal1.ItemKey, itemHeal2.ItemKey, itemHeal3.ItemKey, itemHeal4.ItemKey} {
		got, ok, gErr := b1.lib.GetItemMetaOnly(key)
		if gErr != nil || !ok {
			_ = b1.Close()
			t.Fatalf("GetItemMetaOnly(%s): ok=%v err=%v", key, ok, gErr)
		}
		if got.Status != "complete" || len(got.Missing) != 0 || got.CacheStandardVersion != library.WeiboCacheStandardVersion {
			_ = b1.Close()
			t.Fatalf("healed item %s = status=%q missing=%+v std=%d, want complete/empty/%d",
				key, got.Status, got.Missing, got.CacheStandardVersion, library.WeiboCacheStandardVersion)
		}
		if len(got.RepairRecords) != 1 || got.RepairRecords[0].Action != "healed_blocked_card_cover" {
			_ = b1.Close()
			t.Fatalf("healed item %s repair records = %+v, want 1 healed_blocked_card_cover", key, got.RepairRecords)
		}
	}
	// Verify all 3 matching partial tasks transitioned cleanly to completed.
	for _, tid := range []string{"dl-heal-601", "dl-heal-602", "dl-heal-603"} {
		tk, ok, tErr := b1.dl.GetTask(tid)
		if tErr != nil || !ok {
			_ = b1.Close()
			t.Fatalf("GetTask(%s): ok=%v err=%v", tid, ok, tErr)
		}
		if tk.Status != "completed" || tk.Progress != 1.0 || tk.CoverURL != "" || tk.ErrorMessage != "" || len(tk.Files) != 0 {
			_ = b1.Close()
			t.Fatalf("healed task %s = %+v, want completed/1.0/empty cover/empty err/0 files", tid, tk)
		}
		if download.IsBatchRetryableTask(tk) {
			_ = b1.Close()
			t.Fatalf("healed task %s must no longer be batch-retryable", tid)
		}
	}

	// Verify all 5 negative-case items & tasks stayed strictly untouched!
	for _, tc := range []struct {
		key      string
		taskID   string
		wantCov  string
		wantMiss int
	}{
		{itemKeepSinaimg.ItemKey, "dl-keep-611", "https://wx1.sinaimg.cn/large/synth_valid.jpg", 1},
		{itemKeepNet.ItemKey, "dl-keep-612", "https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png", 1},
		{itemKeepPage.ItemKey, "dl-keep-613", "https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png", 1},
		{itemKeepMedia.ItemKey, "dl-keep-614", "https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png", 1},
		{itemKeepNoCard.ItemKey, "dl-keep-615", "https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png", 1},
	} {
		got, ok, gErr := b1.lib.GetItemMetaOnly(tc.key)
		if gErr != nil || !ok {
			_ = b1.Close()
			t.Fatalf("GetItemMetaOnly(%s): ok=%v err=%v", tc.key, ok, gErr)
		}
		if got.Status != "partial" || len(got.Missing) != tc.wantMiss || len(got.RepairRecords) != 0 {
			_ = b1.Close()
			t.Fatalf("untouched item %s mutated: status=%q missing=%+v repairs=%+v", tc.key, got.Status, got.Missing, got.RepairRecords)
		}
		tk, ok, tErr := b1.dl.GetTask(tc.taskID)
		if tErr != nil || !ok {
			_ = b1.Close()
			t.Fatalf("GetTask(%s): ok=%v err=%v", tc.taskID, ok, tErr)
		}
		if tk.Status != "partial" || tk.CoverURL != tc.wantCov {
			_ = b1.Close()
			t.Fatalf("untouched task %s mutated: status=%q cover=%q", tc.taskID, tk.Status, tk.CoverURL)
		}
	}

	// Verify marker written to self-heal.json without bumping schema version.
	rawSH, err := os.ReadFile(filepath.Join(dataDir, selfHealFileName))
	if err != nil {
		_ = b1.Close()
		t.Fatalf("read self-heal.json: %v", err)
	}
	var shDoc selfHealFile
	if err := json.Unmarshal(rawSH, &shDoc); err != nil {
		_ = b1.Close()
		t.Fatalf("unmarshal self-heal.json: %v", err)
	}
	if shDoc.Version != 1 {
		_ = b1.Close()
		t.Fatalf("self-heal.json version = %d, want 1", shDoc.Version)
	}
	rec, ok := shDoc.Markers[selfHealMarkerWeiboBlockedCardCoverV1]
	if !ok {
		_ = b1.Close()
		t.Fatalf("missing marker %q in self-heal.json: %+v", selfHealMarkerWeiboBlockedCardCoverV1, shDoc.Markers)
	}
	if rec.Stats["healedItems"] != 4 || rec.Stats["healedTasks"] != 3 {
		_ = b1.Close()
		t.Fatalf("marker stats = %+v, want healedItems=4 healedTasks=3", rec.Stats)
	}

	// Verify sanitized diagnostic summary in trace.log (counts only, zero URLs/IDs/paths).
	logRaw, err := os.ReadFile(filepath.Join(loc.LogsDir, "trace.log"))
	if err != nil {
		_ = b1.Close()
		t.Fatalf("read trace.log: %v", err)
	}
	const wantLog = "self-heal weibo_blocked_card_cover_v1 summary: healedItems=4 healedTasks=3"
	if !strings.Contains(string(logRaw), wantLog) {
		_ = b1.Close()
		t.Fatalf("trace.log missing %q:\n%s", wantLog, string(logRaw))
	}
	for _, forbidden := range []string{"5000000000000601", "sinajs.cn", "zhimg.com", tmp} {
		if strings.Contains(string(logRaw), forbidden) {
			_ = b1.Close()
			t.Fatalf("trace.log leaked %q:\n%s", forbidden, string(logRaw))
		}
	}

	if err := b1.Close(); err != nil {
		t.Fatalf("Close b1: %v", err)
	}

	// Idempotency: seed a brand-new eligible partial item AFTER marker is stamped and
	// restart Backend — the one-time marker MUST prevent re-running the scan.
	db2, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore2, err := library.OpenWithOptions(db2, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db2.Close()
		t.Fatal(err)
	}
	lateDir, err := library.WeiboPostDir(cacheDir, "1000000001", "5000000000000690", false)
	if err != nil {
		db2.Close()
		t.Fatal(err)
	}
	lateItem, err := libStore2.SaveItem(lateDir, library.ItemMetadata{
		Version:  1,
		ID:       "dynamic:5000000000000690",
		Site:     "weibo",
		Kind:     "dynamic",
		Status:   "partial",
		Title:    "二启后新增条目",
		PubTs:    1765100200,
		CachedAt: "2026-12-08T01:00:00Z",
		Author:   library.ItemAuthor{Site: "weibo", UID: "1000000001", Name: "合成博主"},
		Card:     webpageCard,
		Missing:  blockedMissing,
	})
	if err != nil {
		db2.Close()
		t.Fatal(err)
	}
	if err := db2.Close(); err != nil {
		t.Fatal(err)
	}

	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          desk,
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatalf("NewBackend #2: %v", err)
	}
	defer b2.Close()

	gotLate, ok, err := b2.lib.GetItemMetaOnly(lateItem.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItemMetaOnly(late): ok=%v err=%v", ok, err)
	}
	if gotLate.Status != "partial" {
		t.Fatalf("second startup re-ran one-time weibo_blocked_card_cover_v1 self-heal! status=%q", gotLate.Status)
	}
	gotHeal1Again, ok, err := b2.lib.GetItemMetaOnly(itemHeal1.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItemMetaOnly(heal1 again): ok=%v err=%v", ok, err)
	}
	if len(gotHeal1Again.RepairRecords) != 1 {
		t.Fatalf("repair records duplicated on second startup: %+v", gotHeal1Again.RepairRecords)
	}
}
