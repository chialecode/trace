package library

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func seedHashedVideoItem(t *testing.T, store *Store, rootDir, bvid string, mp4Bytes, coverBytes []byte, directCached bool) ItemMetadata {
	t.Helper()
	itemDir := filepath.Join(rootDir, "bilibili", "1001", "videos", bvid)
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	media := []MediaFile{{
		Role:   "video",
		Path:   "P01.mp4",
		Bytes:  int64(len(mp4Bytes)),
		SHA256: testSHA256Hex(mp4Bytes),
	}}
	if len(coverBytes) > 0 {
		if err := os.WriteFile(filepath.Join(itemDir, "cover.jpg"), coverBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		media = append(media, MediaFile{
			Role:   "cover",
			Path:   "cover.jpg",
			Bytes:  int64(len(coverBytes)),
			SHA256: testSHA256Hex(coverBytes),
		})
	}
	meta, err := store.SaveItem(itemDir, ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "video",
		ID:           bvid,
		Title:        "合成视频 " + bvid,
		Status:       "complete",
		PubTs:        1710000100,
		DirectCached: directCached,
		Author:       ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成作者"},
		Media:        media,
		Parts:        []VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
	})
	if err != nil {
		t.Fatalf("SaveItem(%s): %v", bvid, err)
	}
	return meta
}

func TestMigrateCacheDirContextCopyStrictlyVerifiesSHA256AndRollsBack(t *testing.T) {
	t.Parallel()
	store := regressionStore(t)
	oldRoot := store.CacheDir()

	okBytes := []byte("synthetic-intact-video-payload-01")
	coverBytes := []byte("synthetic-cover-jpg-01")
	itemOK := seedHashedVideoItem(t, store, oldRoot, "BV1migShaOK01", okBytes, coverBytes, true)

	origBadBytes := []byte("synthetic-corrupt-source-payload!")
	itemBad := seedHashedVideoItem(t, store, oldRoot, "BV1migShaBad2", origBadBytes, nil, true)

	// Corrupt itemBad's P01.mp4 in place with the EXACT SAME byte length so a
	// size-only check could not detect it; copy-time SHA-256 verification must.
	corrupted := []byte("SYNTHETIC-CORRUPT-SOURCE-PAYLOAD!")
	if len(corrupted) != len(origBadBytes) {
		t.Fatalf("fixture length mismatch: %d vs %d", len(corrupted), len(origBadBytes))
	}
	badMP4 := filepath.Join(itemBad.ItemDir, "P01.mp4")
	if err := os.WriteFile(badMP4, corrupted, 0o600); err != nil {
		t.Fatal(err)
	}

	dest := filepath.Join(t.TempDir(), "corrupt-rollback-dest")
	persistCalled := false
	_, err := store.MigrateCacheDirContext(context.Background(), dest, true, CacheMigrationOptions{
		Persist: func() error {
			persistCalled = true
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "迁移校验和不一致") {
		t.Fatalf("MigrateCacheDirContext err = %v, want checksum mismatch error", err)
	}
	if persistCalled {
		t.Fatal("Persist must not be called when copy-time SHA-256 verification fails")
	}
	if !samePath(store.CacheDir(), oldRoot) {
		t.Fatalf("active cache root changed after SHA-256 failure: got %q, want %q", store.CacheDir(), oldRoot)
	}

	// All original files for both items must remain untouched in oldRoot.
	for _, path := range []string{
		filepath.Join(itemOK.ItemDir, "P01.mp4"),
		filepath.Join(itemOK.ItemDir, "cover.jpg"),
		filepath.Join(itemOK.ItemDir, "item.json"),
		filepath.Join(itemBad.ItemDir, "P01.mp4"),
		filepath.Join(itemBad.ItemDir, "item.json"),
	} {
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("original file %s lost after checksum rollback: %v", path, statErr)
		}
	}

	// Destination must be rolled back completely (no leftover copied files or empty subdirs).
	entries, readErr := os.ReadDir(dest)
	if readErr != nil {
		t.Fatalf("ReadDir(dest): %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("expected rolled-back destination to be empty, found %d entries", len(entries))
	}
	if got, ok, gErr := store.GetItem(itemOK.ItemKey); gErr != nil || !ok || !samePath(got.ItemDir, itemOK.ItemDir) {
		t.Fatalf("itemOK index mutated on rollback: got=%+v ok=%v err=%v", got, ok, gErr)
	}
}

func TestMigrateCacheDirContextPostCommitRefreshIndexSkipsRehashAndUpdatesAllTables(t *testing.T) {
	store := regressionStore(t)
	oldRoot := store.CacheDir()

	// 1. Seed video item + dynamic item referencing that video (populates item_refs).
	vidBytes := []byte("synthetic-video-for-refresh-migration")
	coverBytes := []byte("synthetic-cover-bytes-for-migration")
	vidItem := seedHashedVideoItem(t, store, oldRoot, "BV1migFast001", vidBytes, coverBytes, false)

	dynDir := filepath.Join(oldRoot, "bilibili", "1001", "dynamics", "77001122")
	if err := os.MkdirAll(filepath.Join(dynDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	imgBytes := []byte("synthetic-dynamic-image-01")
	if err := os.WriteFile(filepath.Join(dynDir, "images", "01.jpg"), imgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	dynItem, err := store.SaveItem(dynDir, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "dynamic",
		ID:      "77001122",
		Title:   "合成引用动态",
		Text:    "正文内容",
		Status:  "complete",
		PubTs:   1710000200,
		Author:  ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成作者"},
		Videos:  []string{"BV1migFast001"},
		Media: []MediaFile{{
			Role:   "image",
			Path:   "images/01.jpg",
			Bytes:  int64(len(imgBytes)),
			SHA256: testSHA256Hex(imgBytes),
		}},
	})
	if err != nil {
		t.Fatalf("SaveItem dynamic: %v", err)
	}

	// 2. Seed a previously missing_files item whose media file was restored before migration.
	dyDir := filepath.Join(oldRoot, "douyin", "sec001", "works", "88001122")
	if err := os.MkdirAll(dyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dyBytes := []byte("synthetic-douyin-restored-video")
	dyFile := filepath.Join(dyDir, "video.mp4")
	if err := os.WriteFile(dyFile, dyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	dyItem, err := store.SaveItem(dyDir, ItemMetadata{
		Version: 1,
		Site:    "douyin",
		Kind:    "video",
		ID:      "88001122",
		Title:   "恢复后迁移作品",
		Status:  "complete",
		PubTs:   1710000300,
		Author:  ItemAuthor{Site: "douyin", UID: "sec001", Name: "抖音作者"},
		Media: []MediaFile{{
			Role:   "video",
			Path:   "video.mp4",
			Bytes:  int64(len(dyBytes)),
			SHA256: testSHA256Hex(dyBytes),
		}},
		DouyinVideo: &DouyinVideoInfo{File: "video.mp4"},
	})
	if err != nil {
		t.Fatalf("SaveItem douyin: %v", err)
	}
	if err := os.Remove(dyFile); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RefreshIndex(); err != nil {
		t.Fatalf("RefreshIndex mark missing: %v", err)
	}
	if err := os.WriteFile(dyFile, dyBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Seed an untouched extra library root item to confirm it stays indexed without re-hashing.
	extraRoot := filepath.Join(t.TempDir(), "extra-root")
	extraItemDir := filepath.Join(extraRoot, "weibo", "51001", "posts", "99001122")
	if err := os.MkdirAll(filepath.Join(extraItemDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	extraBytes := []byte("synthetic-extra-root-image")
	if err := os.WriteFile(filepath.Join(extraItemDir, "images", "01.jpg"), extraBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	extraManifest := `{
  "version": 1,
  "site": "weibo",
  "kind": "dynamic",
  "id": "99001122",
  "title": "附加根目录帖子",
  "status": "complete",
  "pubTs": 1710000400,
  "author": {"site": "weibo", "uid": "51001", "name": "微博作者"},
  "media": [{"role": "image", "path": "images/01.jpg", "bytes": 26, "sha256": "` + testSHA256Hex(extraBytes) + `"}]
}`
	if err := os.WriteFile(filepath.Join(extraItemDir, "item.json"), []byte(extraManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if addRep, err := store.AddLibraryRoot(extraRoot); err != nil || addRep.Added != 1 {
		t.Fatalf("AddLibraryRoot = %+v err=%v", addRep, err)
	}
	extraKey := CanonicalItemKey("weibo", "dynamic", "99001122")

	// 4. Plant a corrupt item.json in oldRoot to confirm post-commit RefreshIndex still backs it up.
	corruptDir := filepath.Join(oldRoot, "bilibili", "1001", "dynamics", "corrupt_mig")
	if err := os.MkdirAll(corruptDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corruptDir, "item.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Count all verifyFileSHA256 disk-hash calls during migration.
	var hashCalls atomic.Int32
	restoreHashHook := SetVerifySHA256HookForTest(func(full string) {
		hashCalls.Add(1)
	})
	t.Cleanup(restoreHashHook)

	newDir := filepath.Join(t.TempDir(), "migrated-fast-dest")
	persistCalled := false
	rep, err := store.MigrateCacheDirContext(context.Background(), newDir, true, CacheMigrationOptions{
		Persist: func() error {
			persistCalled = true
			return nil
		},
	})
	if err != nil {
		t.Fatalf("MigrateCacheDirContext: %v", err)
	}
	if !persistCalled {
		t.Fatal("expected Persist to be called")
	}
	if got := hashCalls.Load(); got != 0 {
		t.Fatalf("MigrateCacheDirContext triggered %d post-commit verifyFileSHA256 calls, want 0", got)
	}
	if rep.Indexed != 4 {
		t.Fatalf("RebuildReport.Indexed = %d, want 4", rep.Indexed)
	}
	if len(rep.CorruptBackedUp) != 1 {
		t.Fatalf("RebuildReport.CorruptBackedUp = %v, want 1 backup", rep.CorruptBackedUp)
	}

	// Verify SQLite library_items, feed_items, and item_refs switched cleanly to newDir.
	wantVidDir := filepath.Join(newDir, "bilibili", "1001", "videos", "BV1migFast001")
	wantDynDir := filepath.Join(newDir, "bilibili", "1001", "dynamics", "77001122")
	wantDyDir := filepath.Join(newDir, "douyin", "sec001", "works", "88001122")

	for _, tc := range []struct {
		key       string
		wantDir   string
		wantCover string
		wantBytes int64
	}{
		{vidItem.ItemKey, wantVidDir, filepath.Join(wantVidDir, "cover.jpg"), int64(len(vidBytes) + len(coverBytes))},
		{dynItem.ItemKey, wantDynDir, filepath.Join(wantDynDir, "images", "01.jpg"), int64(len(imgBytes))},
		{dyItem.ItemKey, wantDyDir, "", int64(len(dyBytes))},
		{extraKey, extraItemDir, filepath.Join(extraItemDir, "images", "01.jpg"), int64(len(extraBytes))},
	} {
		var dbItemDir, dbCoverPath, dbStatus, dbJSON string
		var dbTotalBytes int64
		if err := store.db.QueryRow(
			`SELECT item_dir, cover_path, status, total_bytes, json_data FROM library_items WHERE item_key = ?`,
			tc.key,
		).Scan(&dbItemDir, &dbCoverPath, &dbStatus, &dbTotalBytes, &dbJSON); err != nil {
			t.Fatalf("query library_items(%s): %v", tc.key, err)
		}
		if !samePath(dbItemDir, tc.wantDir) {
			t.Fatalf("library_items[%s].item_dir = %q, want %q", tc.key, dbItemDir, tc.wantDir)
		}
		if tc.wantCover != "" && !samePath(dbCoverPath, tc.wantCover) {
			t.Fatalf("library_items[%s].cover_path = %q, want %q", tc.key, dbCoverPath, tc.wantCover)
		}
		if dbStatus != "complete" || dbTotalBytes != tc.wantBytes {
			t.Fatalf("library_items[%s] status=%q total_bytes=%d, want complete/%d", tc.key, dbStatus, dbTotalBytes, tc.wantBytes)
		}
		parsed, pErr := ParseItemMetadata([]byte(dbJSON))
		if pErr != nil || !samePath(parsed.ItemDir, tc.wantDir) {
			t.Fatalf("library_items[%s].json_data itemDir=%q err=%v, want %q", tc.key, parsed.ItemDir, pErr, tc.wantDir)
		}

		var feedCached int
		var feedStatus, feedItemKey string
		if err := store.db.QueryRow(
			`SELECT cached, cache_status, item_key FROM feed_items WHERE feed_key = ?`,
			tc.key,
		).Scan(&feedCached, &feedStatus, &feedItemKey); err != nil {
			t.Fatalf("query feed_items(%s): %v", tc.key, err)
		}
		if feedCached != 1 || feedStatus != "complete" || feedItemKey != tc.key {
			t.Fatalf("feed_items[%s] = cached:%d status:%q key:%q, want 1/complete/%s", tc.key, feedCached, feedStatus, feedItemKey, tc.key)
		}
	}

	// Verify restored douyin item's on-disk item.json flipped back to complete.
	rawDyManifest, err := os.ReadFile(filepath.Join(wantDyDir, "item.json"))
	if err != nil {
		t.Fatalf("read migrated douyin item.json: %v", err)
	}
	if parsedDy, err := ParseItemMetadata(rawDyManifest); err != nil || parsedDy.Status != "complete" {
		t.Fatalf("migrated douyin on-disk item.json = status:%q err:%v, want complete", parsedDy.Status, err)
	}

	// Verify item_refs preserved dynamic -> video reference and FeedPage hides referenced video.
	var refCount int
	if err := store.db.QueryRow(
		`SELECT COUNT(*) FROM item_refs WHERE from_key = ? AND to_key = ?`,
		dynItem.ItemKey, vidItem.ItemKey,
	).Scan(&refCount); err != nil || refCount != 1 {
		t.Fatalf("item_refs(%s -> %s) count = %d err=%v, want 1", dynItem.ItemKey, vidItem.ItemKey, refCount, err)
	}
	feedPage, err := store.FeedPage(FeedPageRequest{Order: "newest", Direction: "older", Limit: 10, CachedOnly: true})
	if err != nil {
		t.Fatalf("FeedPage: %v", err)
	}
	if len(feedPage.Items) != 3 {
		t.Fatalf("FeedPage cached items = %d (want 3: dyn + douyin + extra; referenced video hidden)", len(feedPage.Items))
	}
	for _, fe := range feedPage.Items {
		if fe.FeedKey == vidItem.ItemKey {
			t.Fatalf("referenced video %s leaked into FeedPage after migration", vidItem.ItemKey)
		}
		if fe.FeedKey == dynItem.ItemKey && !samePath(fe.ItemDir, wantDynDir) {
			t.Fatalf("FeedPage dynamic ItemDir = %q, want %q", fe.ItemDir, wantDynDir)
		}
	}

	// Verify GetItem, MediaPath, and PlanDelete all resolve inside newDir.
	gotVid, ok, err := store.GetItem(vidItem.ItemKey)
	if err != nil || !ok || !samePath(gotVid.ItemDir, wantVidDir) || gotVid.Status != "complete" {
		t.Fatalf("GetItem(vid) = %+v ok=%v err=%v", gotVid, ok, err)
	}
	gotMP4Path, err := store.MediaPath(vidItem.ItemKey, "P01.mp4")
	if err != nil || !samePath(gotMP4Path, filepath.Join(wantVidDir, "P01.mp4")) {
		t.Fatalf("MediaPath(vid, P01.mp4) = %q err=%v", gotMP4Path, err)
	}
	if raw, err := os.ReadFile(gotMP4Path); err != nil || string(raw) != string(vidBytes) {
		t.Fatalf("migrated P01.mp4 content mismatch: raw=%q err=%v", string(raw), err)
	}
	gotImgPath, err := store.MediaPath(dynItem.ItemKey, "images/01.jpg")
	if err != nil || !samePath(gotImgPath, filepath.Join(wantDynDir, "images", "01.jpg")) {
		t.Fatalf("MediaPath(dyn, images/01.jpg) = %q err=%v", gotImgPath, err)
	}
	plan, err := store.PlanDelete(dynItem.ItemKey)
	if err != nil || len(plan.ItemKeys) != 2 {
		t.Fatalf("PlanDelete(dyn) = %+v err=%v, want 2 items (dyn + referenced vid)", plan, err)
	}
	for _, f := range plan.RegisteredFiles {
		if _, withinErr := EnsureWithinRoot(newDir, f); withinErr != nil {
			t.Fatalf("PlanDelete file %q not under newDir %q: %v", f, newDir, withinErr)
		}
	}

	// Original migrated media files in oldRoot must have been cleaned up.
	for _, oldFile := range []string{
		filepath.Join(vidItem.ItemDir, "P01.mp4"),
		filepath.Join(dynItem.ItemDir, "images", "01.jpg"),
		filepath.Join(dyItem.ItemDir, "video.mp4"),
	} {
		if _, statErr := os.Stat(oldFile); !os.IsNotExist(statErr) {
			t.Fatalf("expected original file %s removed after migration, statErr=%v", oldFile, statErr)
		}
	}

	// Explicit Store.RebuildIndex() must STILL strictly execute full SHA-256 verification!
	rebuildRep, err := store.RebuildIndex()
	if err != nil || rebuildRep.Indexed != 4 {
		t.Fatalf("explicit RebuildIndex = %+v err=%v, want Indexed=4", rebuildRep, err)
	}
	afterExplicit := hashCalls.Load()
	if afterExplicit < 5 {
		t.Fatalf("explicit RebuildIndex invoked verifyFileSHA256 %d times, want >= 5 (all hashed media files)", afterExplicit)
	}

	// Corrupt 1 byte in newDir's P01.mp4 keeping exact byte length:
	// RefreshIndex skips content hash (stays complete), whereas explicit RebuildIndex detects mismatch!
	tampered := append([]byte(nil), vidBytes...)
	tampered[0] ^= 0xff
	if err := os.WriteFile(filepath.Join(wantVidDir, "P01.mp4"), tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RefreshIndex(); err != nil {
		t.Fatalf("RefreshIndex after same-size tamper: %v", err)
	}
	if hashCalls.Load() != afterExplicit {
		t.Fatalf("RefreshIndex unexpectedly called verifyFileSHA256: before=%d after=%d", afterExplicit, hashCalls.Load())
	}
	corruptRep, err := store.RebuildIndex()
	if err != nil {
		t.Fatalf("RebuildIndex after same-size tamper: %v", err)
	}
	if hashCalls.Load() <= afterExplicit {
		t.Fatal("explicit RebuildIndex did not hash files on second call")
	}
	if corruptRep.MissingFiles != 1 {
		t.Fatalf("RebuildIndex after same-size tamper MissingFiles = %d, want 1", corruptRep.MissingFiles)
	}
	gotCorrupt, ok, err := store.GetItem(vidItem.ItemKey)
	if err != nil || !ok || gotCorrupt.Status != "missing_files" {
		t.Fatalf("expected RebuildIndex to mark tampered item missing_files, got %+v ok=%v err=%v", gotCorrupt, ok, err)
	}
}

func TestMigrateCacheDirContextSamePathAndMoveFalseSkipRehash(t *testing.T) {
	t.Run("samePath", func(t *testing.T) {
		store := regressionStore(t)
		oldRoot := store.CacheDir()
		payload := []byte("synthetic-same-path-payload")
		item := seedHashedVideoItem(t, store, oldRoot, "BV1migSame001", payload, nil, true)

		var hashCalls atomic.Int32
		restore := SetVerifySHA256HookForTest(func(full string) {
			hashCalls.Add(1)
		})
		t.Cleanup(restore)

		persistCalled := false
		rep, err := store.MigrateCacheDirContext(context.Background(), oldRoot, true, CacheMigrationOptions{
			Persist: func() error {
				persistCalled = true
				return nil
			},
		})
		if err != nil {
			t.Fatalf("MigrateCacheDirContext(samePath): %v", err)
		}
		if !persistCalled {
			t.Fatal("expected Persist called on samePath migration")
		}
		if hashCalls.Load() != 0 {
			t.Fatalf("samePath migration triggered %d verifyFileSHA256 calls, want 0", hashCalls.Load())
		}
		if rep.Indexed != 1 {
			t.Fatalf("samePath RebuildReport.Indexed = %d, want 1", rep.Indexed)
		}
		got, ok, err := store.GetItem(item.ItemKey)
		if err != nil || !ok || !samePath(got.ItemDir, item.ItemDir) || got.Status != "complete" {
			t.Fatalf("GetItem after samePath = %+v ok=%v err=%v", got, ok, err)
		}
	})

	t.Run("moveExistingFalse", func(t *testing.T) {
		store := regressionStore(t)
		oldRoot := store.CacheDir()
		payload := []byte("synthetic-no-move-payload")
		item := seedHashedVideoItem(t, store, oldRoot, "BV1migNoMov01", payload, nil, true)

		var hashCalls atomic.Int32
		restore := SetVerifySHA256HookForTest(func(full string) {
			hashCalls.Add(1)
		})
		t.Cleanup(restore)

		newDir := filepath.Join(t.TempDir(), "no-move-root")
		persistCalled := false
		_, err := store.MigrateCacheDirContext(context.Background(), newDir, false, CacheMigrationOptions{
			Persist: func() error {
				persistCalled = true
				return nil
			},
		})
		if err != nil {
			t.Fatalf("MigrateCacheDirContext(moveExisting=false): %v", err)
		}
		if !persistCalled {
			t.Fatal("expected Persist called on moveExisting=false")
		}
		if hashCalls.Load() != 0 {
			t.Fatalf("moveExisting=false triggered %d verifyFileSHA256 calls, want 0", hashCalls.Load())
		}
		if !samePath(store.CacheDir(), newDir) {
			t.Fatalf("store.CacheDir() = %q, want %q", store.CacheDir(), newDir)
		}
		// Original item remains indexed and browsable at oldRoot.
		got, ok, err := store.GetItem(item.ItemKey)
		if err != nil || !ok || !samePath(got.ItemDir, item.ItemDir) || got.Status != "complete" {
			t.Fatalf("GetItem after moveExisting=false = %+v ok=%v err=%v", got, ok, err)
		}
		gotPath, err := store.MediaPath(item.ItemKey, "P01.mp4")
		if err != nil || !samePath(gotPath, filepath.Join(item.ItemDir, "P01.mp4")) {
			t.Fatalf("MediaPath after moveExisting=false = %q err=%v", gotPath, err)
		}
	})
}
