package library

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// TestStatisticsAndCountCachedWorksChunkYieldAndCaching verifies that:
//  1. Statistics() and CountCachedWorks() scan library_items in bounded rowid
//     chunks releasing Store.mu between chunks so concurrent live
//     SaveRecordingCheckpointIndexOnly writes commit without waiting for the
//     full scan.
//  2. Cached aggregates stay warm across live index-only progress checkpoints
//     (zero full-table rescans), deduplicate concurrent callers via singleflight,
//     and immediately invalidate on SaveItem, DeleteItem, external SQLite writes,
//     or schema loss (DROP TABLE).
//  3. Multi-chunk aggregation preserves exact parity for collaboration videos,
//     forwarded posts, archived V1 snapshots, and author sorting.
func TestStatisticsAndCountCachedWorksChunkYieldAndCaching(t *testing.T) {
	// Serial (no t.Parallel): installs package-level chunkScanBoundaryHook.
	store, cacheDir := openSavePerfStore(t)
	store.rawScanChunkOverride = 2

	now := time.Date(2026, 12, 16, 11, 30, 0, 0, time.UTC)

	// Seed an active live recording so we can test concurrent checkpoint commits
	// and cache warmth across SaveRecordingCheckpointIndexOnly.
	liveDir := filepath.Join(cacheDir, "bilibili", "9001", "lives", "9001-1797400000")
	if err := os.MkdirAll(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	liveInit, err := store.SaveLiveItem(liveDir, ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "live",
		ID:           "live:9001:1797400000",
		Status:       "recording",
		Title:        "Live Checkpoint Test",
		PubTs:        now.Add(-2 * time.Hour).Unix(),
		CachedAt:     now.Add(-2 * time.Hour).Format(time.RFC3339),
		Author:       ItemAuthor{Site: "bilibili", Mid: 9001, UID: "9001", Name: "StreamerA"},
		PendingParts: []string{"part-001.mp4.part"},
		Live: &LiveRecordingInfo{
			RoomID:       9001,
			LiveSince:    1797400000,
			PendingFile:  "part-001.mp4.part",
			PendingBytes: 1024,
		},
	})
	if err != nil {
		t.Fatalf("SaveLiveItem: %v", err)
	}

	saveSynthetic := func(subDir string, meta ItemMetadata, payload string) ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, subDir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "media.bin"), []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		meta.Media = []MediaFile{{Role: "image", Path: "media.bin"}}
		saved, sErr := store.SaveItem(dir, meta)
		if sErr != nil {
			t.Fatalf("SaveItem(%s): %v", meta.ID, sErr)
		}
		return saved
	}

	// Regular Bilibili videos (2 works for UID 1001).
	for i := 1; i <= 2; i++ {
		saveSynthetic(filepath.Join("bilibili", "1001", "videos", fmt.Sprintf("BV10000%d", i)), ItemMetadata{
			Version:  1,
			Site:     "bilibili",
			Kind:     "video",
			ID:       fmt.Sprintf("BV10000%d", i),
			Title:    fmt.Sprintf("Bili Video %d", i),
			PubTs:    now.Add(-time.Duration(10-i) * time.Hour).Unix(),
			CachedAt: now.Format(time.RFC3339),
			Status:   "complete",
			Author:   ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "AlphaBili"},
		}, "bilibili-video-payload")
	}

	// Collaboration video uploaded by 1001, cached under collaborator 1002 (DEC-056/061).
	saveSynthetic(filepath.Join("bilibili", "1002", "videos", "BV1COLLAB"), ItemMetadata{
		Version:  1,
		Site:     "bilibili",
		Kind:     "video",
		ID:       "BV1COLLAB",
		Title:    "Collab Video",
		PubTs:    now.Add(-3 * time.Hour).Unix(),
		CachedAt: now.Format(time.RFC3339),
		Status:   "complete",
		Author:   ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "AlphaBili"},
		Via:      &ItemVia{Reason: ViaCollab, Site: "bilibili", UID: "1002", Name: "BetaCollab"},
	}, "collab-payload")

	// Archived V1 snapshot of BV100001: included in Statistics total/bytes, excluded from CountCachedWorks.
	saveSynthetic(filepath.Join("bilibili", "1001", "videos", "BV100001__v1-1700000000"), ItemMetadata{
		Version:    1,
		Site:       "bilibili",
		Kind:       "video",
		ID:         "BV100001__v1-1700000000",
		Title:      "Bili Video 1 (V1)",
		PubTs:      now.Add(-11 * time.Hour).Unix(),
		CachedAt:   now.Format(time.RFC3339),
		Status:     "complete",
		ArchivedOf: "bilibili:video:BV100001",
		Author:     ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "AlphaBili"},
	}, "archived-v1-payload")

	// Weibo forward cached under forwarder 2002 (must count under 2002, not original author 2001).
	saveSynthetic(filepath.Join("weibo", "2002", "forwards", "5001001"), ItemMetadata{
		Version:  1,
		Site:     "weibo",
		Kind:     "dynamic",
		ID:       "5001001",
		Title:    "Weibo Forward",
		PubTs:    now.Add(-4 * time.Hour).Unix(),
		CachedAt: now.Format(time.RFC3339),
		Status:   "complete",
		Author:   ItemAuthor{Site: "weibo", UID: "2001", Name: "OrigWeibo"},
		Via:      &ItemVia{Reason: ViaForward, Site: "weibo", UID: "2002", Name: "ForwarderWeibo"},
	}, "weibo-forward-payload")

	// X regular post for 3001.
	saveSynthetic(filepath.Join("x", "3001", "posts", "19000001"), ItemMetadata{
		Version:  1,
		Site:     "x",
		Kind:     "dynamic",
		ID:       "19000001",
		Title:    "X Post",
		PubTs:    now.Add(-5 * time.Hour).Unix(),
		CachedAt: now.Format(time.RFC3339),
		Status:   "complete",
		Author:   ItemAuthor{Site: "x", UID: "3001", Name: "XCreator"},
	}, "x-post-payload")

	refs := []AuthorRef{
		{Site: "bilibili", UID: "1001"},
		{Site: "bilibili", UID: "1002"},
		{Site: "weibo", UID: "2001"},
		{Site: "weibo", UID: "2002"},
		{Site: "x", UID: "3001"},
	}

	// 1. Verify chunked Statistics() yields Store.mu between chunks so
	// SaveRecordingCheckpointIndexOnly commits immediately, and 16 concurrent
	// Statistics() callers collapse into a single scan via singleflight.
	statsEntered := make(chan struct{})
	statsRelease := make(chan struct{})
	var statsEnterOnce, statsReleaseOnce sync.Once
	var statsChunkHooks, worksChunkHooks atomic.Int32

	chunkScanBoundaryHookMu.Lock()
	chunkScanBoundaryHook = func(op string, chunk int) {
		switch op {
		case "Statistics":
			statsChunkHooks.Add(1)
			if chunk == 1 {
				statsEnterOnce.Do(func() { close(statsEntered) })
				<-statsRelease
			}
		case "CountCachedWorks":
			worksChunkHooks.Add(1)
		}
	}
	chunkScanBoundaryHookMu.Unlock()
	t.Cleanup(func() {
		statsReleaseOnce.Do(func() { close(statsRelease) })
		chunkScanBoundaryHookMu.Lock()
		chunkScanBoundaryHook = nil
		chunkScanBoundaryHookMu.Unlock()
	})

	const callers = 16
	statsResCh := make(chan Statistics, callers)
	statsErrCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			st, err := store.Statistics()
			if err != nil {
				statsErrCh <- err
				return
			}
			statsResCh <- st
		}()
	}

	select {
	case <-statsEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("Statistics() never hit chunk boundary 1")
	}

	// While Statistics() is paused between chunk 1 and chunk 2, live index-only
	// checkpoint MUST acquire Store.mu.Lock() and commit immediately.
	cpMeta := liveInit
	cpLive := *liveInit.Live
	cpLive.PendingBytes = 4096
	cpLive.HasSequence = true
	cpLive.LastSequence = 12
	cpMeta.Live = &cpLive
	cpDone := make(chan error, 1)
	go func() {
		_, cErr := store.SaveRecordingCheckpointIndexOnly(liveDir, cpMeta)
		cpDone <- cErr
	}()
	select {
	case cErr := <-cpDone:
		if cErr != nil {
			t.Fatalf("SaveRecordingCheckpointIndexOnly during Statistics chunk gap: %v", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SaveRecordingCheckpointIndexOnly stalled behind Statistics() chunk scan")
	}

	statsReleaseOnce.Do(func() { close(statsRelease) })
	var firstStats Statistics
	for i := 0; i < callers; i++ {
		select {
		case sErr := <-statsErrCh:
			t.Fatalf("Statistics caller %d error: %v", i, sErr)
		case st := <-statsResCh:
			if i == 0 {
				firstStats = st
			} else if st.Items != firstStats.Items || st.Bytes != firstStats.Bytes || len(st.Authors) != len(firstStats.Authors) {
				t.Fatalf("Statistics mismatch across concurrent callers: got %+v vs %+v", st, firstStats)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for Statistics caller %d", i)
		}
	}
	// Total items: 1 live + 2 bili videos + 1 collab + 1 archived V1 + 1 weibo fwd + 1 x post = 7.
	if firstStats.Items != 7 {
		t.Fatalf("Statistics.Items = %d, want 7", firstStats.Items)
	}
	if gotHooks := statsChunkHooks.Load(); gotHooks < 2 || gotHooks > 4 {
		t.Fatalf("expected singleflight multi-chunk Statistics scan (2..4 chunk boundaries), got %d", gotHooks)
	}
	authorByKey := make(map[string]ItemAuthor, len(firstStats.Authors))
	for _, au := range firstStats.Authors {
		authorByKey[au.Site+":"+au.UID] = au
	}
	if authorByKey["bilibili:1001"].ItemCount != 3 || authorByKey["bilibili:1002"].ItemCount != 1 || authorByKey["bilibili:1002"].Mid != 1002 {
		t.Fatalf("unexpected bilibili author stats: 1001=%+v 1002=%+v", authorByKey["bilibili:1001"], authorByKey["bilibili:1002"])
	}
	if _, leakedOrig := authorByKey["weibo:2001"]; leakedOrig {
		t.Fatalf("forwarded weibo item leaked onto original author 2001: %+v", authorByKey["weibo:2001"])
	}
	if authorByKey["weibo:2002"].ItemCount != 1 {
		t.Fatalf("expected weibo forwarder 2002 ItemCount=1, got %+v", authorByKey["weibo:2002"])
	}

	// 2. Subsequent Statistics() calls (including after another live checkpoint)
	// MUST hit the memoized cache with ZERO chunk scans.
	statsChunkHooks.Store(0)
	cpLive2 := cpLive
	cpLive2.PendingBytes = 8192
	cpLive2.LastSequence = 13
	cpMeta.Live = &cpLive2
	if _, err := store.SaveRecordingCheckpointIndexOnly(liveDir, cpMeta); err != nil {
		t.Fatalf("SaveRecordingCheckpointIndexOnly #2: %v", err)
	}
	stWarm, err := store.Statistics()
	if err != nil {
		t.Fatalf("Statistics warm: %v", err)
	}
	if stWarm.Items != 7 {
		t.Fatalf("warm Statistics.Items = %d, want 7", stWarm.Items)
	}
	if got := statsChunkHooks.Load(); got != 0 {
		t.Fatalf("expected Statistics cache hit after index-only live checkpoint (0 chunk scans), got %d", got)
	}

	// 3. Verify CountCachedWorks chunk yield, parity, singleflight, and cache warmth across checkpoints.
	worksEntered := make(chan struct{})
	worksRelease := make(chan struct{})
	var worksEnterOnce, worksReleaseOnce sync.Once
	chunkScanBoundaryHookMu.Lock()
	chunkScanBoundaryHook = func(op string, chunk int) {
		if op == "CountCachedWorks" {
			worksChunkHooks.Add(1)
			if chunk == 1 {
				worksEnterOnce.Do(func() { close(worksEntered) })
				<-worksRelease
			}
		}
	}
	chunkScanBoundaryHookMu.Unlock()
	t.Cleanup(func() {
		worksReleaseOnce.Do(func() { close(worksRelease) })
	})

	worksResCh := make(chan map[string]int, callers)
	worksErrCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		go func() {
			m, wErr := store.CountCachedWorks(refs)
			if wErr != nil {
				worksErrCh <- wErr
				return
			}
			worksResCh <- m
		}()
	}

	select {
	case <-worksEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("CountCachedWorks() never hit chunk boundary 1")
	}

	cpLive3 := cpLive2
	cpLive3.PendingBytes = 12288
	cpLive3.LastSequence = 14
	cpMeta.Live = &cpLive3
	cpDone2 := make(chan error, 1)
	go func() {
		_, cErr := store.SaveRecordingCheckpointIndexOnly(liveDir, cpMeta)
		cpDone2 <- cErr
	}()
	select {
	case cErr := <-cpDone2:
		if cErr != nil {
			t.Fatalf("SaveRecordingCheckpointIndexOnly during CountCachedWorks chunk gap: %v", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SaveRecordingCheckpointIndexOnly stalled behind CountCachedWorks() chunk scan")
	}

	worksReleaseOnce.Do(func() { close(worksRelease) })
	var counts map[string]int
	for i := 0; i < callers; i++ {
		select {
		case wErr := <-worksErrCh:
			t.Fatalf("CountCachedWorks caller %d error: %v", i, wErr)
		case m := <-worksResCh:
			counts = m
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for CountCachedWorks caller %d", i)
		}
	}
	// bilibili:1001 = 2 regular + 1 collab (uploaded by 1001) = 3 (archived V1 excluded).
	// bilibili:1002 = 1 collab cached under 1002.
	// weibo:2001 = 0 (forwarded under 2002), weibo:2002 = 1, x:3001 = 1.
	if counts["bilibili:1001"] != 3 || counts["bilibili:1002"] != 1 || counts["weibo:2001"] != 0 || counts["weibo:2002"] != 1 || counts["x:3001"] != 1 {
		t.Fatalf("unexpected CountCachedWorks parity: %+v", counts)
	}
	if got := worksChunkHooks.Load(); got < 2 || got > 4 {
		t.Fatalf("expected singleflight multi-chunk CountCachedWorks scan (2..4 hooks), got %d", got)
	}

	// Cache stays warm across another live checkpoint.
	worksChunkHooks.Store(0)
	cpLive4 := cpLive3
	cpLive4.PendingBytes = 16384
	cpLive4.LastSequence = 15
	cpMeta.Live = &cpLive4
	if _, err := store.SaveRecordingCheckpointIndexOnly(liveDir, cpMeta); err != nil {
		t.Fatalf("SaveRecordingCheckpointIndexOnly #4: %v", err)
	}
	warmCounts, err := store.CountCachedWorks(refs)
	if err != nil {
		t.Fatalf("CountCachedWorks warm: %v", err)
	}
	if warmCounts["bilibili:1001"] != 3 || warmCounts["weibo:2002"] != 1 {
		t.Fatalf("unexpected warm CountCachedWorks: %+v", warmCounts)
	}
	if got := worksChunkHooks.Load(); got != 0 {
		t.Fatalf("expected CountCachedWorks cache hit after live checkpoint (0 scans), got %d", got)
	}

	// 4. SaveItem invalidates both caches immediately.
	chunkScanBoundaryHookMu.Lock()
	chunkScanBoundaryHook = nil
	chunkScanBoundaryHookMu.Unlock()
	saveSynthetic(filepath.Join("x", "3001", "posts", "19000002"), ItemMetadata{
		Version:  1,
		Site:     "x",
		Kind:     "dynamic",
		ID:       "19000002",
		Title:    "X Post 2",
		PubTs:    now.Add(-1 * time.Hour).Unix(),
		CachedAt: now.Format(time.RFC3339),
		Status:   "complete",
		Author:   ItemAuthor{Site: "x", UID: "3001", Name: "XCreator"},
	}, "x-post-2-payload")
	stAfterSave, err := store.Statistics()
	if err != nil || stAfterSave.Items != 8 {
		t.Fatalf("Statistics after SaveItem = (%d, %v), want (8, nil)", stAfterSave.Items, err)
	}
	cAfterSave, err := store.CountCachedWorks(refs)
	if err != nil || cAfterSave["x:3001"] != 2 {
		t.Fatalf("CountCachedWorks after SaveItem x:3001 = (%d, %v), want (2, nil)", cAfterSave["x:3001"], err)
	}

	// 5. External SQLite connection INSERT invalidates via PRAGMA data_version.
	dbPath := filepath.Join(filepath.Dir(cacheDir), "library.db")
	extDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open external sqlite: %v", err)
	}
	defer extDB.Close()
	if _, err := extDB.Exec(`
		INSERT INTO library_items (item_key, site, kind, raw_id, author_uid, author_name, title, pub_ts, cached_at, status, item_dir, total_bytes, json_data)
		VALUES ('x:dynamic:19000099', 'x', 'dynamic', '19000099', '3001', 'XCreator', 'External Insert', ?, ?, 'complete', '', 123, '{"version":1,"site":"x","kind":"dynamic","id":"19000099"}')
	`, now.Unix(), now.Format(time.RFC3339)); err != nil {
		t.Fatalf("external insert: %v", err)
	}
	stAfterExt, err := store.Statistics()
	if err != nil || stAfterExt.Items != 9 {
		t.Fatalf("Statistics after external SQLite insert = (%d, %v), want (9, nil)", stAfterExt.Items, err)
	}
	cAfterExt, err := store.CountCachedWorks(refs)
	if err != nil || cAfterExt["x:3001"] != 3 {
		t.Fatalf("CountCachedWorks after external insert = (%d, %v), want (3, nil)", cAfterExt["x:3001"], err)
	}

	// 6. DROP TABLE library_items immediately surfaces error instead of stale cache.
	if _, err := store.db.Exec(`DROP TABLE library_items`); err != nil {
		t.Fatalf("DROP TABLE library_items: %v", err)
	}
	if _, err := store.Statistics(); err == nil {
		t.Fatal("expected Statistics() error after DROP TABLE library_items, got nil")
	}
	if _, err := store.CountCachedWorks(refs); err == nil {
		t.Fatal("expected CountCachedWorks() error after DROP TABLE library_items, got nil")
	}
}

// TestListItemsSincePubTsAndMetaOnly verifies that FeedFilter.SincePubTs filters
// by pub_ts in SQL and FeedFilter.MetaOnly skips per-item disk os.Lstat checks.
func TestListItemsSincePubTsAndMetaOnly(t *testing.T) {
	t.Parallel()
	store, cacheDir := openSavePerfStore(t)

	now := time.Date(2026, 12, 16, 11, 30, 0, 0, time.UTC)
	oldTs := now.Add(-14 * 24 * time.Hour).Unix()
	recentTs := now.Add(-2 * time.Hour).Unix()
	cutoff := now.Add(-7 * 24 * time.Hour).Unix()

	saveLive := func(dirName, id string, pubTs int64) (ItemMetadata, string) {
		dir := filepath.Join(cacheDir, "bilibili", "777", "lives", dirName)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		segPath := filepath.Join(dir, "part-001.mp4")
		if err := os.WriteFile(segPath, []byte("synthetic-mp4"), 0o600); err != nil {
			t.Fatal(err)
		}
		saved, err := store.SaveLiveItem(dir, ItemMetadata{
			Version:  1,
			Site:     "bilibili",
			Kind:     "live",
			ID:       id,
			Status:   "complete",
			Title:    "Live " + id,
			PubTs:    pubTs,
			CachedAt: now.Format(time.RFC3339),
			Author:   ItemAuthor{Site: "bilibili", Mid: 777, UID: "777", Name: "LiveTester"},
			Media:    []MediaFile{{Role: "live_segment", Path: "part-001.mp4", Bytes: 13}},
			Live:     &LiveRecordingInfo{RoomID: 777},
		})
		if err != nil {
			t.Fatalf("SaveLiveItem(%s): %v", id, err)
		}
		return saved, segPath
	}

	saveLive("777-old", "live:777:old", oldTs)
	recentItem, recentSeg := saveLive("777-recent", "live:777:recent", recentTs)

	// Remove segment on disk so refreshItemFileState would flip Status to "missing".
	if err := os.Remove(recentSeg); err != nil {
		t.Fatal(err)
	}

	metaOnlyItems, err := store.ListItems(FeedFilter{
		Kind:       "live",
		SincePubTs: cutoff,
		MetaOnly:   true,
		Limit:      20,
	})
	if err != nil {
		t.Fatalf("ListItems(MetaOnly): %v", err)
	}
	if len(metaOnlyItems) != 1 || metaOnlyItems[0].ItemKey != recentItem.ItemKey {
		t.Fatalf("ListItems(SincePubTs) = %d items (%+v), want only %s", len(metaOnlyItems), metaOnlyItems, recentItem.ItemKey)
	}
	if metaOnlyItems[0].Status != "complete" {
		t.Fatalf("MetaOnly status = %q, want indexed 'complete' without disk Lstat", metaOnlyItems[0].Status)
	}

	checkedItems, err := store.ListItems(FeedFilter{
		Kind:       "live",
		SincePubTs: cutoff,
		MetaOnly:   false,
		Limit:      20,
	})
	if err != nil {
		t.Fatalf("ListItems(disk check): %v", err)
	}
	if len(checkedItems) != 1 || checkedItems[0].Status != "missing_files" {
		t.Fatalf("disk-checked ListItems status = %+v, want status='missing_files'", checkedItems)
	}
}
