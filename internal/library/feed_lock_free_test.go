package library

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/storage"
)

// TestLibraryReadQueriesReleaseRLockBeforeJSONUnmarshal deterministically
// proves that library read queries close their SQLite rows and release
// Store.mu.RLock() BEFORE running ParseItemMetadata (json.Unmarshal), so a
// concurrent live SaveRecordingCheckpointIndexOnly (which requires Store.mu.Lock()
// and the single SQLite connection) completes immediately without stalling.
func TestLibraryReadQueriesReleaseRLockBeforeJSONUnmarshal(t *testing.T) {
	// Serial (no t.Parallel): installs package-level parseItemRowHook.
	store, cacheDir := openSavePerfStore(t)

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	pubAt := now.Add(-48 * time.Hour)

	// Seed an active live recording item so SaveRecordingCheckpointIndexOnly
	// exercises the real SQLite write-transaction fast path under Store.mu.Lock().
	liveDir := filepath.Join(cacheDir, "bilibili", "8101", "lives", "8101-1796400000")
	if err := os.MkdirAll(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	part1Data := []byte("synthetic-live-part-lock-free-test")
	if err := os.WriteFile(filepath.Join(liveDir, "part-001.mp4"), part1Data, 0o600); err != nil {
		t.Fatal(err)
	}
	liveInit, err := store.SaveLiveItem(liveDir, ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "live",
		ID:           "live:8101:1796400000",
		Status:       "recording",
		Title:        "Live Recording Lock-Free Read Test",
		PubTs:        pubAt.Unix(),
		CachedAt:     pubAt.Add(time.Hour).Format(time.RFC3339),
		Author:       ItemAuthor{Site: "bilibili", Mid: 8101, Name: "SyntheticStreamer"},
		PendingParts: []string{"part-002.mp4.part"},
		Media: []MediaFile{{
			Role:     "live_segment",
			Path:     "part-001.mp4",
			Bytes:    int64(len(part1Data)),
			SHA256:   testSHA256Hex(part1Data),
			Duration: 10,
		}},
		Live: &LiveRecordingInfo{
			RoomID:       8101,
			LiveSince:    1796400000,
			Codec:        "avc",
			PendingFile:  "part-002.mp4.part",
			PendingBytes: 1024,
			Segments: []LiveSegmentInfo{{
				File:        "part-001.mp4",
				Bytes:       int64(len(part1Data)),
				SHA256:      testSHA256Hex(part1Data),
				DurationSec: 10.0,
			}},
		},
	})
	if err != nil {
		t.Fatalf("SaveLiveItem: %v", err)
	}

	saveSimple := func(subPath string, meta ItemMetadata) ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, filepath.FromSlash(subPath))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if len(meta.Media) > 0 {
			for _, mf := range meta.Media {
				full := filepath.Join(dir, filepath.FromSlash(mf.Path))
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte("synthetic-"+meta.ID), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		saved, sErr := store.SaveItem(dir, meta)
		if sErr != nil {
			t.Fatalf("SaveItem(%s): %v", meta.ID, sErr)
		}
		return saved
	}

	wb1 := saveSimple("weibo/510001/posts/5090000000000001", ItemMetadata{
		Version:  1,
		Site:     "weibo",
		Kind:     "dynamic",
		ID:       "5090000000000001",
		Title:    "微博合成条目一",
		PubTs:    pubAt.Unix(),
		CachedAt: pubAt.Add(2 * time.Hour).Format(time.RFC3339),
		Status:   "complete",
		Author:   ItemAuthor{Site: "weibo", UID: "510001", Name: "合成博主"},
		Media:    []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	wb2 := saveSimple("weibo/510001/posts/5090000000000002", ItemMetadata{
		Version:  1,
		Site:     "weibo",
		Kind:     "dynamic",
		ID:       "5090000000000002",
		Title:    "微博合成条目二",
		PubTs:    pubAt.Add(time.Hour).Unix(),
		CachedAt: pubAt.Add(3 * time.Hour).Format(time.RFC3339),
		Status:   "complete",
		Author:   ItemAuthor{Site: "weibo", UID: "510001", Name: "合成博主"},
		Media:    []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	biliVid := saveSimple("bilibili/8101/videos/BV1lockfree01", ItemMetadata{
		Version:  1,
		Site:     "bilibili",
		Kind:     "video",
		ID:       "BV1lockfree01",
		Title:    "B站合成视频",
		PubTs:    pubAt.Add(-48 * time.Hour).Unix(),
		CachedAt: pubAt.Add(-47 * time.Hour).Format(time.RFC3339),
		Status:   "complete",
		Author:   ItemAuthor{Site: "bilibili", Mid: 8101, Name: "SyntheticStreamer"},
		Media:    []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	biliDyn := saveSimple("bilibili/8101/dynamics/910000000001", ItemMetadata{
		Version:  1,
		Site:     "bilibili",
		Kind:     "dynamic",
		ID:       "910000000001",
		Title:    "B站关联视频动态",
		PubTs:    pubAt.Unix(),
		CachedAt: pubAt.Add(time.Hour).Format(time.RFC3339),
		Status:   "complete",
		Author:   ItemAuthor{Site: "bilibili", Mid: 8101, Name: "SyntheticStreamer"},
		Videos:   []string{"BV1lockfree01"},
	})

	type testCase struct {
		op  string
		run func() error
	}
	cases := []testCase{
		{
			op: "ListItemsMetaOnlyBySite",
			run: func() error {
				got, err := store.ListItemsMetaOnlyBySite("weibo")
				if err != nil {
					return err
				}
				if len(got) != 2 || got[0].ItemKey != wb2.ItemKey || got[1].ItemKey != wb1.ItemKey {
					return fmt.Errorf("unexpected ListItemsMetaOnlyBySite result: %+v", got)
				}
				return nil
			},
		},
		{
			op: "ListItems",
			run: func() error {
				got, err := store.ListItems(FeedFilter{Site: "weibo", Sort: "newest", Limit: 50})
				if err != nil {
					return err
				}
				if len(got) != 2 || got[0].ItemKey != wb2.ItemKey || got[1].ItemKey != wb1.ItemKey {
					return fmt.Errorf("unexpected ListItems result: %+v", got)
				}
				return nil
			},
		},
		{
			op: "ListDelayedQualityRecheckCandidatesBySite",
			run: func() error {
				got, err := store.ListDelayedQualityRecheckCandidatesBySite(DelayedQualityRecheckFilter{
					Site:                   "weibo",
					Now:                    now,
					MaxCacheDelay:          72 * time.Hour,
					MinPublishAge:          24 * time.Hour,
					IncludeRetryCandidates: true,
				})
				if err != nil {
					return err
				}
				if len(got) != 2 || got[0].ItemKey != wb1.ItemKey || got[1].ItemKey != wb2.ItemKey {
					return fmt.Errorf("unexpected ListDelayedQualityRecheckCandidatesBySite result: %+v", got)
				}
				return nil
			},
		},
		{
			op: "ListAllItemsMetaOnly",
			run: func() error {
				got, err := store.ListAllItemsMetaOnly()
				if err != nil {
					return err
				}
				if len(got) != 5 {
					return fmt.Errorf("ListAllItemsMetaOnly len = %d, want 5", len(got))
				}
				return nil
			},
		},
		{
			op: "UpgradeCandidates",
			run: func() error {
				got, err := store.UpgradeCandidates(50)
				if err != nil {
					return err
				}
				if len(got) != 1 || got[0].ItemKey != biliVid.ItemKey {
					return fmt.Errorf("unexpected UpgradeCandidates result: %+v", got)
				}
				return nil
			},
		},
		{
			op: "ListLiveStagingRefs",
			run: func() error {
				got, err := store.ListLiveStagingRefs()
				if err != nil {
					return err
				}
				if len(got) != 1 || got[0].ItemKey != liveInit.ItemKey {
					return fmt.Errorf("unexpected ListLiveStagingRefs result: %+v", got)
				}
				return nil
			},
		},
		{
			op: "States",
			run: func() error {
				got := store.States([]string{biliDyn.ItemKey, wb1.ItemKey})
				if got[biliDyn.ItemKey].Dot != "green" || got[wb1.ItemKey].Dot != "green" {
					return fmt.Errorf("unexpected States result: %+v", got)
				}
				return nil
			},
		},
		{
			op: "GetItem",
			run: func() error {
				got, ok, err := store.GetItem(wb1.ItemKey)
				if err != nil || !ok || got.ItemKey != wb1.ItemKey {
					return fmt.Errorf("GetItem: ok=%v err=%v", ok, err)
				}
				return nil
			},
		},
		{
			op: "GetItemMetaOnly",
			run: func() error {
				got, ok, err := store.GetItemMetaOnly(wb2.ItemKey)
				if err != nil || !ok || got.ItemKey != wb2.ItemKey {
					return fmt.Errorf("GetItemMetaOnly: ok=%v err=%v", ok, err)
				}
				return nil
			},
		},
	}

	var seqCounter atomic.Int64
	seqCounter.Store(100)

	for _, tc := range cases {
		t.Run(tc.op, func(t *testing.T) {
			entered := make(chan struct{})
			release := make(chan struct{})
			var enterOnce, releaseOnce sync.Once
			parseItemRowHookMu.Lock()
			parseItemRowHook = func(op string) {
				if op != tc.op {
					return
				}
				enterOnce.Do(func() { close(entered) })
				<-release
			}
			parseItemRowHookMu.Unlock()
			t.Cleanup(func() {
				releaseOnce.Do(func() { close(release) })
				parseItemRowHookMu.Lock()
				parseItemRowHook = nil
				parseItemRowHookMu.Unlock()
			})

			readDone := make(chan error, 1)
			go func() {
				readDone <- tc.run()
			}()

			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatalf("%s never entered lock-free ParseItemMetadata phase", tc.op)
			}

			// While the reader is paused inside ParseItemMetadata, a live
			// SaveRecordingCheckpointIndexOnly MUST acquire Store.mu.Lock() and
			// commit its SQLite transaction immediately without stalling.
			nextSeq := seqCounter.Add(1)
			nextBytes := nextSeq * 1024
			cpDone := make(chan error, 1)
			go func() {
				cpMeta := liveInit
				cpLive := *liveInit.Live
				cpLive.PendingFile = "part-002.mp4.part"
				cpLive.PendingBytes = nextBytes
				cpLive.HasSequence = true
				cpLive.LastSequence = nextSeq
				cpLive.LastSequenceAt = now.Format(time.RFC3339)
				cpMeta.Live = &cpLive
				_, cErr := store.SaveRecordingCheckpointIndexOnly(liveDir, cpMeta)
				cpDone <- cErr
			}()

			select {
			case cErr := <-cpDone:
				if cErr != nil {
					t.Fatalf("SaveRecordingCheckpointIndexOnly while %s paused in JSON unmarshal: %v", tc.op, cErr)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("SaveRecordingCheckpointIndexOnly stalled while %s was decoding JSON (Store.mu.RLock or SQLite rows still held)", tc.op)
			}

			releaseOnce.Do(func() { close(release) })
			select {
			case rErr := <-readDone:
				if rErr != nil {
					t.Fatalf("%s failed after release: %v", tc.op, rErr)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("%s timed out after releasing hook", tc.op)
			}

			// Verify checkpoint write actually committed to SQLite.
			parseItemRowHookMu.Lock()
			parseItemRowHook = nil
			parseItemRowHookMu.Unlock()
			cur, ok, err := store.GetItemMetaOnly(liveInit.ItemKey)
			if err != nil || !ok || cur.Live == nil {
				t.Fatalf("GetItemMetaOnly(live): ok=%v err=%v", ok, err)
			}
			if cur.Live.PendingBytes != nextBytes || cur.Live.LastSequence != nextSeq {
				t.Fatalf("checkpoint lost: got bytes=%d seq=%d, want bytes=%d seq=%d", cur.Live.PendingBytes, cur.Live.LastSequence, nextBytes, nextSeq)
			}
		})
	}
}

// TestListItemsAndMetaOnlySortingFilteringParity verifies that releasing
// Store.mu.RLock before ParseItemMetadata preserves exact sorting, filtering,
// runtime field hydration, nil-on-empty semantics, and corrupt-row skipping.
func TestListItemsAndMetaOnlySortingFilteringParity(t *testing.T) {
	t.Parallel()
	store, cacheDir := openSavePerfStore(t)

	save := func(subPath string, meta ItemMetadata) ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, filepath.FromSlash(subPath))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, mf := range meta.Media {
			full := filepath.Join(dir, filepath.FromSlash(mf.Path))
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("payload-"+meta.ID+"-"+mf.Path), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		saved, err := store.SaveItem(dir, meta)
		if err != nil {
			t.Fatalf("SaveItem(%s): %v", meta.ID, err)
		}
		return saved
	}

	// Empty site returns nil without error.
	if got, err := store.ListItemsMetaOnlyBySite("   "); err != nil || got != nil {
		t.Fatalf("ListItemsMetaOnlyBySite(empty) = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := store.ListItemsMetaOnlyBySite("weibo"); err != nil || got != nil {
		t.Fatalf("ListItemsMetaOnlyBySite(no rows) = (%v, %v), want (nil, nil)", got, err)
	}

	// Seed items with tied pub_ts (to test item_key tie-breaker), different
	// cached_at, paused auto-recheck, archived snapshot, and LIKE metacharacters.
	itemA := save("weibo/510002/posts/5090000000001001", ItemMetadata{
		Version:          1,
		Site:             "weibo",
		Kind:             "dynamic",
		ID:               "5090000000001001",
		Title:            "100%_测试\\标题A",
		PubTs:            1700000100,
		CachedAt:         "2026-12-01T10:00:00Z",
		Status:           "complete",
		UpgradeAvailable: true,
		UpgradeHint:      "可升级测试提示",
		Author:           ItemAuthor{Site: "weibo", UID: "510002", Name: "作者甲"},
		Media:            []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	itemB := save("weibo/510002/posts/5090000000001002", ItemMetadata{
		Version:                1,
		Site:                   "weibo",
		Kind:                   "dynamic",
		ID:                     "5090000000001002",
		Title:                  "普通标题B",
		PubTs:                  1700000100, // same PubTs as itemA -> item_key tie-breaker
		CachedAt:               "2026-12-02T10:00:00Z",
		Status:                 "partial",
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: WeiboCacheStandardVersion,
		Author:                 ItemAuthor{Site: "weibo", UID: "510002", Name: "作者甲"},
		Media:                  []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	itemFwd := save("weibo/510002/forwards/5090000000001003", ItemMetadata{
		Version:  1,
		Site:     "weibo",
		Kind:     "dynamic",
		ID:       "5090000000001003",
		Title:    "转发条目C",
		PubTs:    1700000200,
		CachedAt: "2026-12-01T09:00:00Z",
		Status:   "complete",
		Author:   ItemAuthor{Site: "weibo", UID: "510099", Name: "原作者"},
		Via:      &ItemVia{Reason: ViaForward, Site: "weibo", UID: "510002", Name: "作者甲", DynamicID: "5090000000001003"},
		Media:    []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	// Archived paused item must NOT match PausedAutoRecheckOnly.
	save("weibo/510002/posts/5090000000001001__v1-1700000100", ItemMetadata{
		Version:                1,
		Site:                   "weibo",
		Kind:                   "dynamic",
		ID:                     "5090000000001001__v1-1700000100",
		Title:                  "归档快照",
		PubTs:                  1700000050,
		CachedAt:               "2026-12-01T08:00:00Z",
		Status:                 "complete",
		ArchivedOf:             itemA.ItemKey,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: WeiboCacheStandardVersion,
		Author:                 ItemAuthor{Site: "weibo", UID: "510002", Name: "作者甲"},
		Media:                  []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})

	// Inject one syntactically valid JSON row missing required kind/id fields
	// so ParseItemMetadata fails and we verify ListItems / ListItemsMetaOnlyBySite
	// skip invalid manifests safely.
	if _, err := store.db.Exec(
		`INSERT INTO library_items (item_key, site, kind, raw_id, pub_ts, cached_at, status, item_dir, json_data)
		 VALUES ('weibo:dynamic:invalid999', 'weibo', 'dynamic', 'invalid999', 1700000300, '2026-12-03T00:00:00Z', 'complete', '', '{}')`,
	); err != nil {
		t.Fatalf("insert invalid manifest row: %v", err)
	}

	// 1. ListItemsMetaOnlyBySite: DESC by (pub_ts, item_key), corrupt row skipped, runtime columns hydrated.
	metaOnly, err := store.ListItemsMetaOnlyBySite("weibo")
	if err != nil {
		t.Fatalf("ListItemsMetaOnlyBySite: %v", err)
	}
	wantMetaOrder := []string{
		itemFwd.ItemKey,
		itemB.ItemKey,
		itemA.ItemKey,
		"weibo:dynamic:5090000000001001__v1-1700000100",
	}
	gotMetaOrder := make([]string, len(metaOnly))
	for i, it := range metaOnly {
		gotMetaOrder[i] = it.ItemKey
	}
	if !slices.Equal(gotMetaOrder, wantMetaOrder) {
		t.Fatalf("ListItemsMetaOnlyBySite order = %v, want %v", gotMetaOrder, wantMetaOrder)
	}
	if !metaOnly[2].UpgradeAvailable || metaOnly[2].UpgradeHint != "可升级测试提示" || metaOnly[2].TotalBytes <= 0 {
		t.Fatalf("runtime fields not hydrated on itemA: %+v", metaOnly[2])
	}

	// 2. ListItems: oldest sort + ExcludeForward + Keyword escaping.
	kwItems, err := store.ListItems(FeedFilter{
		Site:           "weibo",
		Kind:           "image",
		ExcludeForward: true,
		Keyword:        "100%_测试\\标题",
		Sort:           "oldest",
	})
	if err != nil {
		t.Fatalf("ListItems(keyword): %v", err)
	}
	if len(kwItems) != 1 || kwItems[0].ItemKey != itemA.ItemKey {
		t.Fatalf("ListItems(keyword) = %+v, want [%s]", kwItems, itemA.ItemKey)
	}

	// 3. ListItems: cached_at sort with Limit/Offset.
	byCached, err := store.ListItems(FeedFilter{
		Site:   "weibo",
		Sort:   "cached_at",
		Limit:  2,
		Offset: 1, // skips corrupt999 (cached_at 12-03) -> returns itemB (12-02), itemA (12-01T10)
	})
	if err != nil {
		t.Fatalf("ListItems(cached_at): %v", err)
	}
	if len(byCached) != 2 || byCached[0].ItemKey != itemB.ItemKey || byCached[1].ItemKey != itemA.ItemKey {
		t.Fatalf("ListItems(cached_at) = %+v, want [%s, %s]", byCached, itemB.ItemKey, itemA.ItemKey)
	}

	// 4. ListItems: PausedAutoRecheckOnly excludes archived snapshots and invalid rows.
	pausedItems, err := store.ListItems(FeedFilter{
		Site:                  "weibo",
		PausedAutoRecheckOnly: true,
	})
	if err != nil {
		t.Fatalf("ListItems(PausedAutoRecheckOnly): %v", err)
	}
	if len(pausedItems) != 1 || pausedItems[0].ItemKey != itemB.ItemKey {
		t.Fatalf("ListItems(PausedAutoRecheckOnly) = %+v, want [%s]", pausedItems, itemB.ItemKey)
	}

	// Text posts and cover-only records must not consume slots in a media page.
	for id, media := range map[string][]MediaFile{"5090000000001101": nil, "5090000000001102": {{Role: "cover", Path: "cover.jpg"}}} {
		save("weibo/510002/posts/"+id, ItemMetadata{
			Version: 1, Site: "weibo", Kind: "dynamic", ID: id, Text: "text",
			PubTs: 1700000400, CachedAt: "2026-12-03T12:00:00Z", Status: "complete",
			Author: itemA.Author, Media: media,
		})
	}
	for offset, want := range []string{itemFwd.ItemKey, itemB.ItemKey} {
		page, err := store.ListItems(FeedFilter{MediaOnly: true, MetaOnly: true, Limit: 1, Offset: offset})
		if err != nil || len(page) != 1 || page[0].ItemKey != want {
			t.Fatalf("media page %d = %+v, %v, want %s", offset, page, err, want)
		}
	}
}

// TestListDelayedQualityRecheckCandidatesBySitePreFilter verifies every SQL
// pre-filter boundary condition across all four sites so no eligible delayed
// recheck or bounded Douyin/Weibo retry item can ever be missed while old stock
// items are pruned in SQL without JSON deserialization.
func TestListDelayedQualityRecheckCandidatesBySitePreFilter(t *testing.T) {
	t.Parallel()
	store, cacheDir := openSavePerfStore(t)

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	save := func(subPath string, meta ItemMetadata) ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, filepath.FromSlash(subPath))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, mf := range meta.Media {
			full := filepath.Join(dir, filepath.FromSlash(mf.Path))
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("x-"+meta.ID), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		saved, err := store.SaveItem(dir, meta)
		if err != nil {
			t.Fatalf("SaveItem(%s): %v", meta.ID, err)
		}
		return saved
	}

	// --- Bilibili ---
	biliDue := save("bilibili/1001/videos/BV1due0000001", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1due0000001", Status: "complete",
		PubTs:    now.Add(-80 * time.Hour).Unix(),
		CachedAt: now.Add(-78 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:    []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	// Exact 72h cache delay boundary + non-UTC timezone offset (+08:00) + fractional seconds.
	biliTz := time.FixedZone("UTC+8", 8*3600)
	biliExact72hPub := now.Add(-96 * time.Hour)
	biliExact72h := save("bilibili/1001/videos/BV1due0000002", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1due0000002", Status: "partial",
		PubTs:    biliExact72hPub.Unix(),
		CachedAt: biliExact72hPub.Add(72 * time.Hour).In(biliTz).Format(time.RFC3339Nano),
		Author:   ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:    []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	// Negative clock skew (cachedAt < pubAt) must still be retained.
	biliClockSkewPub := now.Add(-48 * time.Hour)
	biliClockSkew := save("bilibili/1001/dynamics/700000001", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "700000001", Status: "complete",
		PubTs:    biliClockSkewPub.Unix(),
		CachedAt: biliClockSkewPub.Add(-5 * time.Minute).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:    []MediaFile{{Role: "image", Path: "01.jpg"}},
	})
	// Older-standard paused item (released) MUST be included.
	biliReleasedPause := save("bilibili/1001/videos/BV1due0000003", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1due0000003", Status: "complete",
		PubTs:                  now.Add(-80 * time.Hour).Unix(),
		CachedAt:               now.Add(-79 * time.Hour).Format(time.RFC3339),
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: BilibiliVideoStandardVersion - 1,
		Author:                 ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:                  []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	// Excluded Bilibili rows:
	// 1. Cached > 72h after publish (old stock).
	save("bilibili/1001/videos/BV1old0000001", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1old0000001", Status: "complete",
		PubTs:    now.Add(-30 * 24 * time.Hour).Unix(),
		CachedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:    []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	// 2. Already stamped QualityRecheckedAt.
	save("bilibili/1001/videos/BV1done000001", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1done000001", Status: "complete",
		PubTs:              now.Add(-80 * time.Hour).Unix(),
		CachedAt:           now.Add(-79 * time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: now.Add(-2 * time.Hour).Format(time.RFC3339),
		Author:             ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:              []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	// 3. Published < 24h ago (not due yet).
	save("bilibili/1001/dynamics/700000002", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "700000002", Status: "complete",
		PubTs:    now.Add(-24*time.Hour + time.Second).Unix(),
		CachedAt: now.Add(-23 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:    []MediaFile{{Role: "image", Path: "01.jpg"}},
	})
	// 4. Live recording, archived snapshot, synthetic local, actively paused, failed status.
	save("bilibili/1001/lives/1001-1796500000", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "live", ID: "live:1001:1796500000", Status: "complete",
		PubTs:    now.Add(-80 * time.Hour).Unix(),
		CachedAt: now.Add(-79 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Live:     &LiveRecordingInfo{RoomID: 1001, LiveSince: 1796500000},
	})
	save("bilibili/1001/videos/BV1due0000001__v1-1796500000", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1due0000001__v1-1796500000", Status: "complete",
		PubTs:      now.Add(-80 * time.Hour).Unix(),
		CachedAt:   now.Add(-79 * time.Hour).Format(time.RFC3339),
		ArchivedOf: biliDue.ItemKey,
		Author:     ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:      []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	save("bilibili/1001/videos/legacy_local01", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "legacy_local01", Status: "complete",
		PubTs:    now.Add(-80 * time.Hour).Unix(),
		CachedAt: now.Add(-79 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:    []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	save("bilibili/1001/videos/BV1skip000001", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1skip000001", Status: "complete",
		PubTs:                  now.Add(-80 * time.Hour).Unix(),
		CachedAt:               now.Add(-79 * time.Hour).Format(time.RFC3339),
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: BilibiliVideoStandardVersion,
		Author:                 ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:                  []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	save("bilibili/1001/videos/BV1fail000001", ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1fail000001", Status: "failed",
		PubTs:    now.Add(-80 * time.Hour).Unix(),
		CachedAt: now.Add(-79 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UP"},
		Media:    []MediaFile{{Role: "video", Path: "P01.mp4"}},
	})

	biliGot, err := store.ListDelayedQualityRecheckCandidatesBySite(DelayedQualityRecheckFilter{
		Site:          "bilibili",
		Now:           now,
		MaxCacheDelay: 72 * time.Hour,
		MinPublishAge: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("ListDelayedQualityRecheckCandidatesBySite(bilibili): %v", err)
	}
	biliGotKeys := make([]string, len(biliGot))
	for i, m := range biliGot {
		biliGotKeys[i] = m.ItemKey
	}
	slices.Sort(biliGotKeys)
	biliWantKeys := []string{biliDue.ItemKey, biliExact72h.ItemKey, biliClockSkew.ItemKey, biliReleasedPause.ItemKey}
	slices.Sort(biliWantKeys)
	if !slices.Equal(biliGotKeys, biliWantKeys) {
		t.Fatalf("bilibili candidates = %v, want %v", biliGotKeys, biliWantKeys)
	}

	// --- Douyin: delayed + top-level retry + notePage retry + excluded permanent/maxed ---
	dyRetryTop := save("douyin/sec1/works/7500000000000001", ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7500000000000001", Status: "complete",
		PubTs:              now.Add(-60 * 24 * time.Hour).Unix(),
		CachedAt:           now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: now.Add(-9 * 24 * time.Hour).Format(time.RFC3339),
		Author:             ItemAuthor{Site: "douyin", UID: "sec1", Name: "D1"},
		DouyinVideo: &DouyinVideoInfo{
			OriginalState:       "UNAVAILABLE",
			OriginalStateReason: " HTTP_403 ",
			OriginalStateAt:     now.Add(-8 * 24 * time.Hour).Format(time.RFC3339),
			OriginalRetryCount:  1,
		},
		Media: []MediaFile{{Role: "video", Path: "video.mp4"}},
	})
	dyRetryNote := save("douyin/sec1/works/7500000000000002", ItemMetadata{
		Version: 1, Site: "douyin", Kind: "dynamic", ID: "7500000000000002", Status: "complete",
		PubTs:    now.Add(-60 * 24 * time.Hour).Unix(),
		CachedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "douyin", UID: "sec1", Name: "D1"},
		NotePages: []NotePageRecord{{
			Index: 1, Kind: "video", Video: "images/01.mp4",
			VideoInfo: &DouyinVideoInfo{
				OriginalState:       "unavailable",
				OriginalStateReason: DouyinOriginalReasonSchema,
				OriginalStateAt:     now.Add(-8 * 24 * time.Hour).Format(time.RFC3339),
				OriginalRetryCount:  2,
			},
		}},
		Media: []MediaFile{{Role: "video", Path: "images/01.mp4"}},
	})
	// Excluded Douyin: preflight_not_better (permanent) & retryCount == 3 (capped).
	save("douyin/sec1/works/7500000000000003", ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7500000000000003", Status: "complete",
		PubTs:    now.Add(-60 * 24 * time.Hour).Unix(),
		CachedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "douyin", UID: "sec1", Name: "D1"},
		DouyinVideo: &DouyinVideoInfo{
			OriginalState:       "unavailable",
			OriginalStateReason: DouyinOriginalReasonPreflightNotBetter,
		},
		Media: []MediaFile{{Role: "video", Path: "video.mp4"}},
	})
	save("douyin/sec1/works/7500000000000004", ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7500000000000004", Status: "complete",
		PubTs:    now.Add(-60 * 24 * time.Hour).Unix(),
		CachedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "douyin", UID: "sec1", Name: "D1"},
		DouyinVideo: &DouyinVideoInfo{
			OriginalState:       "unavailable",
			OriginalStateReason: DouyinOriginalReasonHTTP404,
			OriginalRetryCount:  RecheckRetryMaxCount,
		},
		Media: []MediaFile{{Role: "video", Path: "video.mp4"}},
	})

	// IncludeRetryCandidates=true -> finds both retry items.
	dyWithRetry, err := store.ListDelayedQualityRecheckCandidatesBySite(DelayedQualityRecheckFilter{
		Site:                   "douyin",
		Now:                    now,
		MaxCacheDelay:          72 * time.Hour,
		MinPublishAge:          24 * time.Hour,
		IncludeRetryCandidates: true,
	})
	if err != nil {
		t.Fatalf("ListDelayedQualityRecheckCandidatesBySite(douyin+retry): %v", err)
	}
	dyGotKeys := make([]string, len(dyWithRetry))
	for i, m := range dyWithRetry {
		dyGotKeys[i] = m.ItemKey
	}
	slices.Sort(dyGotKeys)
	dyWantKeys := []string{dyRetryTop.ItemKey, dyRetryNote.ItemKey}
	slices.Sort(dyWantKeys)
	if !slices.Equal(dyGotKeys, dyWantKeys) {
		t.Fatalf("douyin+retry candidates = %v, want %v", dyGotKeys, dyWantKeys)
	}

	// IncludeRetryCandidates=false -> excludes retry-only items.
	dyNoRetry, err := store.ListDelayedQualityRecheckCandidatesBySite(DelayedQualityRecheckFilter{
		Site:                   "douyin",
		Now:                    now,
		MaxCacheDelay:          72 * time.Hour,
		MinPublishAge:          24 * time.Hour,
		IncludeRetryCandidates: false,
	})
	if err != nil {
		t.Fatalf("ListDelayedQualityRecheckCandidatesBySite(douyin no-retry): %v", err)
	}
	if len(dyNoRetry) != 0 {
		t.Fatalf("douyin no-retry candidates = %+v, want empty", dyNoRetry)
	}

	// --- Weibo: top-level checkedReason, notePage checkedReason, notePage.VideoInfo checkedReason ---
	wbRetryVid := save("weibo/510003/posts/5090000000002001", ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5090000000002001", Status: "complete",
		PubTs:              now.Add(-90 * 24 * time.Hour).Unix(),
		CachedAt:           now.Add(-20 * 24 * time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: now.Add(-19 * 24 * time.Hour).Format(time.RFC3339),
		Author:             ItemAuthor{Site: "weibo", UID: "510003", Name: "W1"},
		DouyinVideo: &DouyinVideoInfo{
			CheckedWidth: 1920, CheckedHeight: 1080,
			CheckedReason:     "FETCH_FAILED",
			CheckedAt:         now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
			CheckedRetryCount: 1,
		},
		Media: []MediaFile{{Role: "video", Path: "video.mp4"}},
	})
	wbRetryPage := save("weibo/510003/posts/5090000000002002", ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5090000000002002", Status: "complete",
		PubTs:    now.Add(-90 * 24 * time.Hour).Unix(),
		CachedAt: now.Add(-20 * 24 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "weibo", UID: "510003", Name: "W1"},
		NotePages: []NotePageRecord{{
			Index: 1, Kind: "image", Image: "images/01.jpg",
			CheckedWidth: 2048, CheckedHeight: 1536,
			CheckedReason:     WeiboCheckedReasonFetchFailed,
			CheckedAt:         now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
			CheckedRetryCount: 0,
		}},
		Media: []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	wbRetryPageVid := save("weibo/510003/posts/5090000000002003", ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5090000000002003", Status: "complete",
		PubTs:    now.Add(-90 * 24 * time.Hour).Unix(),
		CachedAt: now.Add(-20 * 24 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "weibo", UID: "510003", Name: "W1"},
		NotePages: []NotePageRecord{{
			Index: 1, Kind: "video", Video: "images/01.mp4",
			VideoInfo: &DouyinVideoInfo{
				CheckedWidth: 1080, CheckedHeight: 1920,
				CheckedReason:     WeiboCheckedReasonFetchFailed,
				CheckedAt:         now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
				CheckedRetryCount: 2,
			},
		}},
		Media: []MediaFile{{Role: "video", Path: "images/01.mp4"}},
	})
	// Excluded Weibo: verified_ceiling (permanent) & retryCount == 3 (capped).
	save("weibo/510003/posts/5090000000002004", ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5090000000002004", Status: "complete",
		PubTs:    now.Add(-90 * 24 * time.Hour).Unix(),
		CachedAt: now.Add(-20 * 24 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "weibo", UID: "510003", Name: "W1"},
		NotePages: []NotePageRecord{{
			Index: 1, Kind: "image", Image: "images/01.jpg",
			CheckedWidth: 2048, CheckedHeight: 1536,
			CheckedReason: WeiboCheckedReasonVerifiedCeiling,
		}},
		Media: []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	save("weibo/510003/posts/5090000000002005", ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5090000000002005", Status: "complete",
		PubTs:    now.Add(-90 * 24 * time.Hour).Unix(),
		CachedAt: now.Add(-20 * 24 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "weibo", UID: "510003", Name: "W1"},
		DouyinVideo: &DouyinVideoInfo{
			CheckedWidth: 1920, CheckedHeight: 1080,
			CheckedReason:     WeiboCheckedReasonFetchFailed,
			CheckedRetryCount: RecheckRetryMaxCount,
		},
		Media: []MediaFile{{Role: "video", Path: "video.mp4"}},
	})

	// Unparseable cached_at falls through SQL conservatively via unixepoch(...) IS NULL.
	unparseableCached := save("weibo/510003/posts/5090000000002006", ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5090000000002006", Status: "complete",
		PubTs:    now.Add(-48 * time.Hour).Unix(),
		CachedAt: "not-a-valid-rfc3339-timestamp",
		Author:   ItemAuthor{Site: "weibo", UID: "510003", Name: "W1"},
		Media:    []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})

	wbGot, err := store.ListDelayedQualityRecheckCandidatesBySite(DelayedQualityRecheckFilter{
		Site:                   "weibo",
		Now:                    now,
		MaxCacheDelay:          72 * time.Hour,
		MinPublishAge:          24 * time.Hour,
		IncludeRetryCandidates: true,
	})
	if err != nil {
		t.Fatalf("ListDelayedQualityRecheckCandidatesBySite(weibo): %v", err)
	}
	wbGotKeys := make([]string, len(wbGot))
	for i, m := range wbGot {
		wbGotKeys[i] = m.ItemKey
	}
	slices.Sort(wbGotKeys)
	wbWantKeys := []string{wbRetryVid.ItemKey, wbRetryPage.ItemKey, wbRetryPageVid.ItemKey, unparseableCached.ItemKey}
	slices.Sort(wbWantKeys)
	if !slices.Equal(wbGotKeys, wbWantKeys) {
		t.Fatalf("weibo candidates = %v, want %v", wbGotKeys, wbWantKeys)
	}

	// --- X: exact 24h publish-age boundary ---
	xDueExact24h := save("x/9001001/posts/1890000000000000001", ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "1890000000000000001", Status: "complete",
		PubTs:    now.Add(-24 * time.Hour).Unix(),
		CachedAt: now.Add(-23 * time.Hour).Format(time.RFC3339),
		Author:   ItemAuthor{Site: "x", UID: "9001001", Name: "X1"},
		Media:    []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	xGot, err := store.ListDelayedQualityRecheckCandidatesBySite(DelayedQualityRecheckFilter{
		Site:          "x",
		Now:           now,
		MaxCacheDelay: 72 * time.Hour,
		MinPublishAge: 24 * time.Hour,
	})
	if err != nil {
		t.Fatalf("ListDelayedQualityRecheckCandidatesBySite(x): %v", err)
	}
	if len(xGot) != 1 || xGot[0].ItemKey != xDueExact24h.ItemKey {
		t.Fatalf("x candidates = %+v, want [%s]", xGot, xDueExact24h.ItemKey)
	}
}

// TestChunkedScanYieldsLockBetweenChunksAndDeduplicates verifies that
// multi-chunk rowid scans release Store.mu.RLock() between chunks (allowing
// concurrent SaveRecordingCheckpointIndexOnly writes without waiting for the
// full scan) and deduplicate cleanly if an item is deleted and re-inserted
// across chunk boundaries (keeping the latest version, zero duplicates).
func TestChunkedScanYieldsLockBetweenChunksAndDeduplicates(t *testing.T) {
	// Serial (no t.Parallel): installs package-level chunkScanBoundaryHook.
	store, cacheDir := openSavePerfStore(t)
	store.rawScanChunkOverride = 2

	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	pubBase := now.Add(-72 * time.Hour)

	liveDir := filepath.Join(cacheDir, "bilibili", "8201", "lives", "8201-1796600000")
	if err := os.MkdirAll(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	liveInit, err := store.SaveLiveItem(liveDir, ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "live",
		ID:           "live:8201:1796600000",
		Status:       "recording",
		Title:        "Chunk Yield Live Recording",
		PubTs:        pubBase.Unix(),
		CachedAt:     pubBase.Format(time.RFC3339),
		Author:       ItemAuthor{Site: "bilibili", Mid: 8201, Name: "Streamer"},
		PendingParts: []string{"part-001.mp4.part"},
		Live:         &LiveRecordingInfo{RoomID: 8201, LiveSince: 1796600000, PendingFile: "part-001.mp4.part", PendingBytes: 512},
	})
	if err != nil {
		t.Fatalf("SaveLiveItem: %v", err)
	}

	var dirs []string
	var metas []ItemMetadata
	for i := 1; i <= 5; i++ {
		mid := fmt.Sprintf("509000000000500%d", i)
		dir := filepath.Join(cacheDir, "weibo", "510005", "posts", mid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "01.jpg"), []byte("img-"+mid), 0o600); err != nil {
			t.Fatal(err)
		}
		saved, sErr := store.SaveItem(dir, ItemMetadata{
			Version:  1,
			Site:     "weibo",
			Kind:     "dynamic",
			ID:       mid,
			Title:    fmt.Sprintf("原标题-%d", i),
			PubTs:    pubBase.Add(time.Duration(i) * time.Hour).Unix(),
			CachedAt: pubBase.Add(time.Duration(i+1) * time.Hour).Format(time.RFC3339),
			Status:   "complete",
			Author:   ItemAuthor{Site: "weibo", UID: "510005", Name: "博主五"},
			Media:    []MediaFile{{Role: "image", Path: "01.jpg"}},
		})
		if sErr != nil {
			t.Fatalf("SaveItem(%d): %v", i, sErr)
		}
		dirs = append(dirs, dir)
		metas = append(metas, saved)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	var chunksSeen atomic.Int32
	chunkScanBoundaryHookMu.Lock()
	chunkScanBoundaryHook = func(op string, chunk int) {
		if op != "ListItemsMetaOnlyBySite" {
			return
		}
		chunksSeen.Add(1)
		if chunk == 1 {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
	}
	chunkScanBoundaryHookMu.Unlock()
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		chunkScanBoundaryHookMu.Lock()
		chunkScanBoundaryHook = nil
		chunkScanBoundaryHookMu.Unlock()
	})

	type listRes struct {
		items []ItemMetadata
		err   error
	}
	done := make(chan listRes, 1)
	go func() {
		items, lErr := store.ListItemsMetaOnlyBySite("weibo")
		done <- listRes{items: items, err: lErr}
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("ListItemsMetaOnlyBySite never reached chunk boundary 1")
	}

	// Between chunk 1 and chunk 2:
	// 1. Live SaveRecordingCheckpointIndexOnly MUST commit immediately.
	cpMeta := liveInit
	cpLive := *liveInit.Live
	cpLive.PendingBytes = 8192
	cpLive.HasSequence = true
	cpLive.LastSequence = 77
	cpMeta.Live = &cpLive
	cpDone := make(chan error, 1)
	go func() {
		_, cErr := store.SaveRecordingCheckpointIndexOnly(liveDir, cpMeta)
		cpDone <- cErr
	}()
	select {
	case cErr := <-cpDone:
		if cErr != nil {
			t.Fatalf("SaveRecordingCheckpointIndexOnly between chunks: %v", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SaveRecordingCheckpointIndexOnly stalled between rowid scan chunks")
	}

	// 2. Delete and re-insert metas[0] (already scanned in chunk 1!) so it gets a
	// brand-new higher rowid scanned again in the final chunk with an updated Title.
	if err := store.DeleteItem(metas[0].ItemKey, false); err != nil {
		t.Fatalf("DeleteItem(metas[0]): %v", err)
	}
	updated0 := metas[0]
	updated0.Title = "新标题-1"
	if _, err := store.SaveItem(dirs[0], updated0); err != nil {
		t.Fatalf("re-SaveItem(metas[0]): %v", err)
	}

	releaseOnce.Do(func() { close(release) })
	var res listRes
	select {
	case res = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("ListItemsMetaOnlyBySite timed out after chunk boundary release")
	}
	if res.err != nil {
		t.Fatalf("ListItemsMetaOnlyBySite: %v", res.err)
	}
	if chunksSeen.Load() < 2 {
		t.Fatalf("expected multi-chunk scan, observed %d boundary callbacks", chunksSeen.Load())
	}
	if len(res.items) != 5 {
		t.Fatalf("ListItemsMetaOnlyBySite returned %d items after delete+reinsert dedup, want 5", len(res.items))
	}
	// Verify DESC order and that metas[0] (oldest pub_ts, index 4) kept the newer Title with zero duplicates.
	for i := 1; i < len(res.items); i++ {
		if res.items[i-1].PubTs < res.items[i].PubTs {
			t.Fatalf("results not sorted DESC by PubTs: %+v", res.items)
		}
	}
	if res.items[4].ItemKey != metas[0].ItemKey || res.items[4].Title != "新标题-1" {
		t.Fatalf("deduplicated item mismatch: got key=%q title=%q, want key=%q title=%q", res.items[4].ItemKey, res.items[4].Title, metas[0].ItemKey, "新标题-1")
	}

	// Verify sparse rowid gaps (after deleting middle items) still return all remaining items.
	if err := store.DeleteItem(metas[1].ItemKey, false); err != nil {
		t.Fatalf("DeleteItem(metas[1]): %v", err)
	}
	if err := store.DeleteItem(metas[2].ItemKey, false); err != nil {
		t.Fatalf("DeleteItem(metas[2]): %v", err)
	}
	remaining, err := store.ListItemsMetaOnlyBySite("weibo")
	if err != nil {
		t.Fatalf("ListItemsMetaOnlyBySite after sparse deletes: %v", err)
	}
	if len(remaining) != 3 {
		t.Fatalf("remaining len = %d, want 3", len(remaining))
	}
}

func seedBenchmarkWeiboItems(b *testing.B, count int) (*Store, time.Time) {
	b.Helper()
	tmp := b.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = db.Close() })
	cacheDir := filepath.Join(tmp, "cache")
	store, err := OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		b.Fatal(err)
	}
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	tx, err := db.Begin()
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.Prepare(`
		INSERT INTO library_items (
			item_key, site, kind, raw_id, mid, author_uid, author_name, author_face,
			title, summary, cover_path, canonical_url, pub_ts, cached_at,
			status, item_dir, total_bytes, upgrade_available, upgrade_hint, json_data
		) VALUES (?, 'weibo', 'dynamic', ?, 0, '5100001', '合成博主', '', ?, ?, '', '', ?, ?, 'complete', '', 102400, 0, '', ?)
	`)
	if err != nil {
		b.Fatal(err)
	}
	for i := 0; i < count; i++ {
		rawID := fmt.Sprintf("5090000000%06d", i)
		itemKey := "weibo:dynamic:" + rawID
		pubAt := now.Add(-time.Duration(30+i/10) * 24 * time.Hour)
		cachedAt := now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)
		if i < 3 {
			// 3 genuinely due recent items cached within 72h.
			pubAt = now.Add(-48 * time.Hour)
			cachedAt = pubAt.Add(2 * time.Hour).Format(time.RFC3339)
		}
		meta := ItemMetadata{
			Version:  1,
			Site:     "weibo",
			Kind:     "dynamic",
			ID:       rawID,
			RawID:    rawID,
			ItemKey:  itemKey,
			Status:   "complete",
			Title:    "合成微博正文标题示例，用于评估大规模媒体库列表查询和 JSON 反序列化耗时",
			Text:     "合成微博正文内容示例，包含多图与常规文本字段以模拟真实 2KB 左右的 item.json 大小。",
			PubTs:    pubAt.Unix(),
			CachedAt: cachedAt,
			Author:   ItemAuthor{Site: "weibo", UID: "5100001", Name: "合成博主"},
			Media: []MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: 51200, Width: 1080, Height: 1440},
				{Role: "image", Path: "images/02.jpg", Bytes: 51200, Width: 1080, Height: 1440},
			},
			NotePages: []NotePageRecord{
				{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 1080, Height: 1440, CheckedWidth: 1080, CheckedHeight: 1440, CheckedReason: WeiboCheckedReasonVerifiedCeiling},
				{Index: 2, Kind: "image", Image: "images/02.jpg", Width: 1080, Height: 1440, CheckedWidth: 1080, CheckedHeight: 1440, CheckedReason: WeiboCheckedReasonVerifiedCeiling},
			},
		}
		if i == 3 {
			meta.NotePages[0].CheckedReason = WeiboCheckedReasonFetchFailed
			meta.NotePages[0].CheckedAt = now.Add(-10 * 24 * time.Hour).Format(time.RFC3339)
			meta.NotePages[0].CheckedRetryCount = 1
		}
		rawJSON, mErr := json.Marshal(meta)
		if mErr != nil {
			b.Fatal(mErr)
		}
		if _, err := stmt.Exec(itemKey, rawID, meta.Title, meta.Text, meta.PubTs, meta.CachedAt, string(rawJSON)); err != nil {
			b.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	return store, now
}

func BenchmarkListItemsMetaOnlyBySite20k(b *testing.B) {
	store, _ := seedBenchmarkWeiboItems(b, 20000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := store.ListItemsMetaOnlyBySite("weibo")
		if err != nil || len(got) != 20000 {
			b.Fatalf("ListItemsMetaOnlyBySite: len=%d err=%v", len(got), err)
		}
	}
}

func BenchmarkListDelayedQualityRecheckCandidatesWeibo20k(b *testing.B) {
	store, now := seedBenchmarkWeiboItems(b, 20000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := store.ListDelayedQualityRecheckCandidatesBySite(DelayedQualityRecheckFilter{
			Site:                   "weibo",
			Now:                    now,
			MaxCacheDelay:          72 * time.Hour,
			MinPublishAge:          24 * time.Hour,
			IncludeRetryCandidates: true,
		})
		if err != nil || len(got) != 4 {
			b.Fatalf("ListDelayedQualityRecheckCandidatesBySite: len=%d err=%v", len(got), err)
		}
	}
}

func BenchmarkListDelayedQualityRecheckCandidatesNoRetry20k(b *testing.B) {
	store, now := seedBenchmarkWeiboItems(b, 20000)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		got, err := store.ListDelayedQualityRecheckCandidatesBySite(DelayedQualityRecheckFilter{
			Site:                   "weibo",
			Now:                    now,
			MaxCacheDelay:          72 * time.Hour,
			MinPublishAge:          24 * time.Hour,
			IncludeRetryCandidates: false,
		})
		if err != nil || len(got) != 3 {
			b.Fatalf("ListDelayedQualityRecheckCandidatesBySite(no-retry): len=%d err=%v", len(got), err)
		}
	}
}
