package library

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/chialecode/trace/internal/storage"
)

func readRootsLedgerFixture(t *testing.T, dataDir string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(dataDir, "library-roots.json"))
	if err != nil {
		t.Fatalf("read library-roots.json: %v", err)
	}
	var payload struct {
		Version int      `json:"version"`
		Roots   []string `json:"roots"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatalf("unmarshal library-roots.json: %v", err)
	}
	if payload.Version != 1 {
		t.Fatalf("library-roots.json version = %d, want 1", payload.Version)
	}
	return payload.Roots
}

func writeRootsLedgerFixture(t *testing.T, dataDir string, roots []string) {
	t.Helper()
	payload := struct {
		Version int      `json:"version"`
		Roots   []string `json:"roots"`
	}{
		Version: 1,
		Roots:   roots,
	}
	raw, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		t.Fatalf("marshal library-roots.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "library-roots.json"), raw, 0o600); err != nil {
		t.Fatalf("write library-roots.json: %v", err)
	}
}

func containsRootPath(roots []string, target string) bool {
	for _, r := range roots {
		if samePath(r, target) {
			return true
		}
	}
	return false
}

func seedAllFourSitesItems(t *testing.T, store *Store, rootDir string) []ItemMetadata {
	t.Helper()

	biliDir := filepath.Join(rootDir, "bilibili", "1001", "videos", "BV1pruneAll01")
	if err := os.MkdirAll(biliDir, 0o700); err != nil {
		t.Fatal(err)
	}
	biliBytes := []byte("synthetic-bili-mp4-prune")
	if err := os.WriteFile(filepath.Join(biliDir, "P01.mp4"), biliBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	biliItem, err := store.SaveItem(biliDir, ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "video",
		ID:           "BV1pruneAll01",
		Title:        "合成B站视频",
		Status:       "complete",
		PubTs:        1710000101,
		DirectCached: true,
		Author:       ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成UP"},
		Media:        []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(biliBytes)), SHA256: testSHA256Hex(biliBytes)}},
		Parts:        []VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
	})
	if err != nil {
		t.Fatalf("SaveItem bilibili: %v", err)
	}

	dyDir := filepath.Join(rootDir, "douyin", "aabbcc112233", "works", "73001001")
	if err := os.MkdirAll(dyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dyBytes := []byte("synthetic-douyin-mp4-prune")
	if err := os.WriteFile(filepath.Join(dyDir, "video.mp4"), dyBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	dyItem, err := store.SaveItem(dyDir, ItemMetadata{
		Version:     1,
		Site:        "douyin",
		Kind:        "video",
		ID:          "73001001",
		Title:       "合成抖音视频",
		Status:      "complete",
		PubTs:       1710000102,
		Author:      ItemAuthor{Site: "douyin", UID: "sec_prune_01", Name: "合成抖音作者"},
		Media:       []MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(dyBytes)), SHA256: testSHA256Hex(dyBytes)}},
		DouyinVideo: &DouyinVideoInfo{File: "video.mp4"},
	})
	if err != nil {
		t.Fatalf("SaveItem douyin: %v", err)
	}

	wbDir := filepath.Join(rootDir, "weibo", "50001", "posts", "51000001")
	if err := os.MkdirAll(filepath.Join(wbDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	wbBytes := []byte("synthetic-weibo-img-prune")
	if err := os.WriteFile(filepath.Join(wbDir, "images", "01.jpg"), wbBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	wbItem, err := store.SaveItem(wbDir, ItemMetadata{
		Version: 1,
		Site:    "weibo",
		Kind:    "dynamic",
		ID:      "51000001",
		Title:   "合成微博图文",
		Status:  "complete",
		PubTs:   1710000103,
		Author:  ItemAuthor{Site: "weibo", UID: "50001", Name: "合成微博博主"},
		Media:   []MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(wbBytes)), SHA256: testSHA256Hex(wbBytes)}},
	})
	if err != nil {
		t.Fatalf("SaveItem weibo: %v", err)
	}

	xDir := filepath.Join(rootDir, "x", "80001", "posts", "180000001")
	if err := os.MkdirAll(filepath.Join(xDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	xBytes := []byte("synthetic-x-img-prune")
	if err := os.WriteFile(filepath.Join(xDir, "images", "01.jpg"), xBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	xItem, err := store.SaveItem(xDir, ItemMetadata{
		Version: 1,
		Site:    "x",
		Kind:    "dynamic",
		ID:      "180000001",
		Title:   "合成X图文",
		Status:  "complete",
		PubTs:   1710000104,
		Author:  ItemAuthor{Site: "x", UID: "80001", Name: "合成X作者"},
		Media:   []MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(xBytes)), SHA256: testSHA256Hex(xBytes)}},
	})
	if err != nil {
		t.Fatalf("SaveItem x: %v", err)
	}

	return []ItemMetadata{biliItem, dyItem, wbItem, xItem}
}

func TestMigrateCacheDirPrunesEmptyOldRootAndAllSiteDirs(t *testing.T) {
	t.Parallel()
	store := regressionStore(t)
	oldRoot := store.CacheDir()
	dataDir := store.dataDir
	items := seedAllFourSitesItems(t, store, oldRoot)

	newRoot := filepath.Join(t.TempDir(), "migrated-clean-root")
	rep, err := store.MigrateCacheDirContext(context.Background(), newRoot, true, CacheMigrationOptions{
		Persist: func() error { return nil },
	})
	if err != nil {
		t.Fatalf("MigrateCacheDirContext: %v", err)
	}
	if rep.Indexed != len(items) {
		t.Fatalf("RebuildReport.Indexed = %d, want %d", rep.Indexed, len(items))
	}

	// oldRoot must be removed from both in-memory LibraryRoots and on-disk library-roots.json.
	roots := store.LibraryRoots()
	if len(roots) != 1 || !samePath(roots[0], newRoot) {
		t.Fatalf("LibraryRoots() = %v, want only [%s]", roots, newRoot)
	}
	diskRoots := readRootsLedgerFixture(t, dataDir)
	if len(diskRoots) != 1 || !samePath(diskRoots[0], newRoot) {
		t.Fatalf("library-roots.json roots = %v, want only [%s]", diskRoots, newRoot)
	}

	// All 4 known site dirs and oldRoot itself must be removed from disk.
	for _, siteName := range knownSiteDirNames {
		sitePath := filepath.Join(oldRoot, siteName)
		if _, statErr := os.Lstat(sitePath); !os.IsNotExist(statErr) {
			t.Fatalf("expected empty site dir %s removed, stat err=%v", sitePath, statErr)
		}
	}
	if _, statErr := os.Lstat(oldRoot); !os.IsNotExist(statErr) {
		t.Fatalf("expected empty oldRoot %s removed from disk, stat err=%v", oldRoot, statErr)
	}

	// RefreshIndex and RebuildIndex must both pass cleanly on newRoot.
	refRep, err := store.RefreshIndex()
	if err != nil || refRep.Indexed != len(items) {
		t.Fatalf("RefreshIndex after migration = %+v err=%v, want Indexed=%d", refRep, err, len(items))
	}
	rebRep, err := store.RebuildIndex()
	if err != nil || rebRep.Indexed != len(items) {
		t.Fatalf("RebuildIndex after migration = %+v err=%v, want Indexed=%d", rebRep, err, len(items))
	}
	for _, it := range items {
		got, ok, gErr := store.GetItem(it.ItemKey)
		if gErr != nil || !ok || !pathWithinRoot(newRoot, got.ItemDir) || got.Status != "complete" {
			t.Fatalf("GetItem(%s) = %+v ok=%v err=%v, want complete under %s", it.ItemKey, got, ok, gErr, newRoot)
		}
	}
}

func TestMigrateCacheDirPreservesUserFilesWhilePruningOldRootFromLedger(t *testing.T) {
	t.Parallel()
	t.Run("user_files_in_old_root_and_site_dir_are_preserved", func(t *testing.T) {
		store := regressionStore(t)
		oldRoot := store.CacheDir()
		dataDir := store.dataDir
		_ = seedAllFourSitesItems(t, store, oldRoot)

		rootUserFile := filepath.Join(oldRoot, "user-root-note.txt")
		siteUserFile := filepath.Join(oldRoot, "bilibili", "user-site-note.txt")
		if err := os.WriteFile(rootUserFile, []byte("keep-root-user-file"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(siteUserFile, []byte("keep-site-user-file"), 0o600); err != nil {
			t.Fatal(err)
		}

		newRoot := filepath.Join(t.TempDir(), "migrated-with-user-files")
		if _, err := store.MigrateCacheDirContext(context.Background(), newRoot, true, CacheMigrationOptions{}); err != nil {
			t.Fatalf("MigrateCacheDirContext: %v", err)
		}

		// User files and their parent folders must be 100% preserved (INV-09).
		if raw, err := os.ReadFile(rootUserFile); err != nil || string(raw) != "keep-root-user-file" {
			t.Fatalf("root user file lost or altered: raw=%q err=%v", string(raw), err)
		}
		if raw, err := os.ReadFile(siteUserFile); err != nil || string(raw) != "keep-site-user-file" {
			t.Fatalf("site user file lost or altered: raw=%q err=%v", string(raw), err)
		}
		// Empty sibling site dirs (douyin, weibo, x) were cleaned cleanly.
		for _, emptySite := range []string{"douyin", "weibo", "x"} {
			if _, statErr := os.Lstat(filepath.Join(oldRoot, emptySite)); !os.IsNotExist(statErr) {
				t.Fatalf("expected empty site dir %s removed, stat err=%v", emptySite, statErr)
			}
		}

		// Because zero TRACE items remain in oldRoot, oldRoot is removed from library-roots.json.
		if containsRootPath(store.LibraryRoots(), oldRoot) {
			t.Fatalf("expected oldRoot removed from LibraryRoots, got %v", store.LibraryRoots())
		}
		if containsRootPath(readRootsLedgerFixture(t, dataDir), oldRoot) {
			t.Fatalf("expected oldRoot removed from library-roots.json")
		}

		// RefreshIndex and RebuildIndex succeed both before and after user later removes oldRoot.
		if rep, err := store.RefreshIndex(); err != nil || rep.Indexed != 4 {
			t.Fatalf("RefreshIndex = %+v err=%v, want Indexed=4", rep, err)
		}
		if err := os.RemoveAll(oldRoot); err != nil {
			t.Fatalf("simulate user deleting oldRoot later: %v", err)
		}
		if rep, err := store.RefreshIndex(); err != nil || rep.Indexed != 4 {
			t.Fatalf("RefreshIndex after user removed oldRoot = %+v err=%v, want Indexed=4", rep, err)
		}
	})

	t.Run("user_file_inside_migrated_item_folder_is_preserved", func(t *testing.T) {
		store := regressionStore(t)
		oldRoot := store.CacheDir()
		item := regressionItem(t, store, "BV1userItem01")
		userNote := filepath.Join(item.ItemDir, "my-clip-notes.txt")
		if err := os.WriteFile(userNote, []byte("personal-item-note"), 0o600); err != nil {
			t.Fatal(err)
		}

		newRoot := filepath.Join(t.TempDir(), "migrated-item-user-file")
		if _, err := store.MigrateCacheDirContext(context.Background(), newRoot, true, CacheMigrationOptions{}); err != nil {
			t.Fatalf("MigrateCacheDirContext: %v", err)
		}

		if raw, err := os.ReadFile(userNote); err != nil || string(raw) != "personal-item-note" {
			t.Fatalf("item-dir user file lost or altered: raw=%q err=%v", string(raw), err)
		}
		if containsRootPath(store.LibraryRoots(), oldRoot) {
			t.Fatalf("expected oldRoot pruned from LibraryRoots when 0 TRACE items remain, got %v", store.LibraryRoots())
		}
		if rep, err := store.RefreshIndex(); err != nil || rep.Indexed != 1 {
			t.Fatalf("RefreshIndex = %+v err=%v, want Indexed=1", rep, err)
		}
	})
}

func TestMigrateCacheDirSaveRootsFailureDoesNotDeleteOldDirOnDisk(t *testing.T) {
	t.Parallel()
	store := regressionStore(t)
	oldRoot := store.CacheDir()
	_ = regressionItem(t, store, "BV1saveFail01")

	// After ChangeCacheDir succeeds and during post-commit RefreshIndex, swap
	// rootsFilePath to a directory so cleanupMigratedOldRoot's saveRootsLocked fails.
	unwritableRootsPath := t.TempDir()
	store.onRebuildWalk = func() {
		store.mu.Lock()
		store.rootsFilePath = unwritableRootsPath
		store.mu.Unlock()
	}

	newRoot := filepath.Join(t.TempDir(), "migrated-save-fail-dest")
	if _, err := store.MigrateCacheDirContext(context.Background(), newRoot, true, CacheMigrationOptions{}); err != nil {
		t.Fatalf("MigrateCacheDirContext: %v", err)
	}

	if !containsRootPath(store.LibraryRoots(), oldRoot) {
		t.Fatalf("expected oldRoot retained in extraRoots when saveRootsLocked fails, got %v", store.LibraryRoots())
	}
	if _, statErr := os.Lstat(oldRoot); statErr != nil {
		t.Fatalf("oldRoot must NOT be deleted on disk when saveRootsLocked fails: %v", statErr)
	}
	if rep, err := store.RefreshIndex(); err != nil || rep.Indexed != 1 {
		t.Fatalf("RefreshIndex after saveRootsLocked rollback = %+v err=%v", rep, err)
	}
}

func TestMigrateCacheDirDeferredCleanupKeepsOldRootUntilNextStartupPrunes(t *testing.T) {
	tmp := t.TempDir()
	oldRoot := filepath.Join(tmp, "cache-old")
	newRoot := filepath.Join(tmp, "cache-new")
	dbPath := filepath.Join(tmp, "library.db")

	db, _, _, err := storage.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	store, err := OpenWithDataDir(db, oldRoot, tmp)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	items := seedAllFourSitesItems(t, store, oldRoot)
	lockedOrig := filepath.Join(items[0].ItemDir, "P01.mp4")

	restoreRemove := SetCacheMigrationRemoveHookForTest(func(path string) error {
		if samePath(path, lockedOrig) {
			return os.ErrPermission
		}
		return os.Remove(path)
	})
	defer restoreRemove()

	_, err = store.MigrateCacheDirContext(context.Background(), newRoot, true, CacheMigrationOptions{})
	var committedErr *CacheMigrationCommittedError
	if !errors.As(err, &committedErr) || committedErr == nil || committedErr.DeferredCleanupFiles != 1 {
		_ = db.Close()
		t.Fatalf("expected CacheMigrationCommittedError(DeferredCleanupFiles=1), got %v", err)
	}

	// While pending-deletes remain, oldRoot must stay registered AND on disk.
	if !containsRootPath(store.LibraryRoots(), oldRoot) {
		_ = db.Close()
		t.Fatalf("expected oldRoot kept in LibraryRoots during deferred cleanup, got %v", store.LibraryRoots())
	}
	if !containsRootPath(readRootsLedgerFixture(t, tmp), oldRoot) {
		_ = db.Close()
		t.Fatalf("expected oldRoot kept in library-roots.json during deferred cleanup")
	}
	if _, statErr := os.Stat(lockedOrig); statErr != nil {
		_ = db.Close()
		t.Fatalf("expected locked original file still present: %v", statErr)
	}
	// Running startup prune while pending delete still exists must keep oldRoot.
	if pruned, pErr := store.PruneEmptyMigratedExtraRoots(); pErr != nil || pruned != 0 {
		_ = db.Close()
		t.Fatalf("PruneEmptyMigratedExtraRoots while pending delete exists = (%d, %v), want (0, nil)", pruned, pErr)
	}

	_ = db.Close()
	restoreRemove()

	// Next startup: OpenWithDataDir runs cleanupPendingDeletesLocked, which deletes
	// the last :migrated deferred file and empty author/kind dirs, leaving only empty site dirs.
	db2, _, _, err := storage.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	store2, err := OpenWithDataDir(db2, newRoot, tmp)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	if _, statErr := os.Stat(lockedOrig); !os.IsNotExist(statErr) {
		t.Fatalf("expected locked original cleaned on next startup, stat err=%v", statErr)
	}
	if rem, exists := readPendingDeletesFixture(t, tmp); exists || len(rem) > 0 {
		t.Fatalf("expected pending-deletes.json cleared, got exists=%v rem=%+v", exists, rem)
	}

	// Startup self-heal automatically cleans the now-empty migrated old root and removes it from extraRoots.
	pruned, err := store2.PruneEmptyMigratedExtraRoots()
	if err != nil || pruned != 1 {
		t.Fatalf("PruneEmptyMigratedExtraRoots = (%d, %v), want (1, nil)", pruned, err)
	}
	if containsRootPath(store2.LibraryRoots(), oldRoot) || containsRootPath(readRootsLedgerFixture(t, tmp), oldRoot) {
		t.Fatalf("expected oldRoot removed from roots ledger, got %v", store2.LibraryRoots())
	}
	if _, statErr := os.Lstat(oldRoot); !os.IsNotExist(statErr) {
		t.Fatalf("expected oldRoot removed from disk, stat err=%v", statErr)
	}

	// Idempotent second call + clean index refresh/rebuild.
	if prunedAgain, err := store2.PruneEmptyMigratedExtraRoots(); err != nil || prunedAgain != 0 {
		t.Fatalf("second PruneEmptyMigratedExtraRoots = (%d, %v), want (0, nil)", prunedAgain, err)
	}
	if rep, err := store2.RefreshIndex(); err != nil || rep.Indexed != len(items) {
		t.Fatalf("RefreshIndex = %+v err=%v, want Indexed=%d", rep, err, len(items))
	}
	if rep, err := store2.RebuildIndex(); err != nil || rep.Indexed != len(items) {
		t.Fatalf("RebuildIndex = %+v err=%v, want Indexed=%d", rep, err, len(items))
	}
}

func TestChangeCacheDirWithoutMovingKeepsOldRootUntouched(t *testing.T) {
	t.Parallel()
	t.Run("with_indexed_item", func(t *testing.T) {
		store := regressionStore(t)
		oldRoot := store.CacheDir()
		dataDir := store.dataDir
		item := regressionItem(t, store, "BV1noMove001")

		newRoot := filepath.Join(t.TempDir(), "switched-no-move")
		if _, err := store.MigrateCacheDirContext(context.Background(), newRoot, false, CacheMigrationOptions{}); err != nil {
			t.Fatalf("MigrateCacheDirContext(moveExisting=false): %v", err)
		}
		if !containsRootPath(store.LibraryRoots(), oldRoot) || !containsRootPath(readRootsLedgerFixture(t, dataDir), oldRoot) {
			t.Fatalf("expected oldRoot kept in roots ledger when moveExisting=false, got %v", store.LibraryRoots())
		}
		if _, statErr := os.Stat(filepath.Join(item.ItemDir, "P01.mp4")); statErr != nil {
			t.Fatalf("expected original file untouched: %v", statErr)
		}
		if pruned, err := store.PruneEmptyMigratedExtraRoots(); err != nil || pruned != 0 {
			t.Fatalf("PruneEmptyMigratedExtraRoots = (%d, %v), want (0, nil)", pruned, err)
		}
	})

	t.Run("blank_old_root_with_zero_subdirs", func(t *testing.T) {
		store := regressionStore(t)
		oldRoot := store.CacheDir()
		dataDir := store.dataDir
		if err := os.MkdirAll(oldRoot, 0o700); err != nil {
			t.Fatal(err)
		}

		newRoot := filepath.Join(t.TempDir(), "switched-from-blank")
		if err := store.ChangeCacheDir(newRoot, nil); err != nil {
			t.Fatalf("ChangeCacheDir: %v", err)
		}
		if !containsRootPath(store.LibraryRoots(), oldRoot) || !containsRootPath(readRootsLedgerFixture(t, dataDir), oldRoot) {
			t.Fatalf("expected blank oldRoot kept in roots ledger, got %v", store.LibraryRoots())
		}
		// Blank directory with 0 subdirs must NOT be pruned by startup self-heal.
		if pruned, err := store.PruneEmptyMigratedExtraRoots(); err != nil || pruned != 0 {
			t.Fatalf("PruneEmptyMigratedExtraRoots on blank root = (%d, %v), want (0, nil)", pruned, err)
		}
		if _, statErr := os.Lstat(oldRoot); statErr != nil {
			t.Fatalf("blank oldRoot should remain untouched on disk: %v", statErr)
		}
	})
}

func TestPruneEmptyMigratedExtraRootsStartupSelfHeal(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	activeDir := filepath.Join(tmp, "active-cache")
	// Active cacheDir itself contains ONLY an empty bilibili/ dir; it must NEVER be touched!
	if err := os.MkdirAll(filepath.Join(activeDir, "bilibili"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Pre-existing empty 4-site-dir shell -> MUST be pruned from disk & ledger.
	shell4 := filepath.Join(tmp, "shell-4-sites")
	for _, sName := range knownSiteDirNames {
		if err := os.MkdirAll(filepath.Join(shell4, sName), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// 2. Pre-existing empty 1-site-dir shell -> MUST be pruned from disk & ledger.
	shell1 := filepath.Join(tmp, "shell-1-site")
	if err := os.MkdirAll(filepath.Join(shell1, "weibo"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 3. Vanished empty extraRoot (manually deleted, 0 indexed, 0 pending) -> MUST be pruned from ledger.
	vanishedEmpty := filepath.Join(tmp, "vanished-empty-root")

	// 4. Vanished extraRoot that STILL has an indexed item (e.g. disconnected drive) -> MUST stay in ledger.
	vanishedIndexed := filepath.Join(tmp, "vanished-indexed-drive")

	// 5. Root with empty site dir + user file directly in root -> MUST stay intact.
	rootWithUserFile := filepath.Join(tmp, "root-with-user-file")
	if err := os.MkdirAll(filepath.Join(rootWithUserFile, "bilibili"), 0o700); err != nil {
		t.Fatal(err)
	}
	userInRoot := filepath.Join(rootWithUserFile, "readme.txt")
	if err := os.WriteFile(userInRoot, []byte("keep-me"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 6. Root with user file inside a site dir -> MUST stay intact.
	rootWithSiteUserFile := filepath.Join(tmp, "root-with-site-user-file")
	if err := os.MkdirAll(filepath.Join(rootWithSiteUserFile, "douyin"), 0o700); err != nil {
		t.Fatal(err)
	}
	userInSite := filepath.Join(rootWithSiteUserFile, "douyin", "notes.txt")
	if err := os.WriteFile(userInSite, []byte("keep-site-me"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 7. Root with empty site dir + unknown subdirectory -> MUST stay intact.
	rootWithUnknownDir := filepath.Join(tmp, "root-with-unknown-subdir")
	if err := os.MkdirAll(filepath.Join(rootWithUnknownDir, "bilibili"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(rootWithUnknownDir, "my-archive"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 8. Root with an unindexed item.json inside site dir -> MUST stay intact.
	rootWithManifest := filepath.Join(tmp, "root-with-unindexed-manifest")
	manifestDir := filepath.Join(rootWithManifest, "x", "9001", "posts", "180009")
	writeDiskManifestFixture(t, manifestDir, ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "180009", Status: "complete",
		Author: ItemAuthor{Site: "x", UID: "9001", Name: "合成X"},
	}, nil)

	// 9. Completely blank extraRoot (0 subdirs) -> MUST stay intact.
	blankRoot := filepath.Join(tmp, "blank-extra-root")
	if err := os.MkdirAll(blankRoot, 0o700); err != nil {
		t.Fatal(err)
	}

	// 10. Empty 4-site shell that still has a pending-deletes record pointing under it -> MUST stay intact.
	pendingShell := filepath.Join(tmp, "pending-delete-shell")
	if err := os.MkdirAll(filepath.Join(pendingShell, "bilibili"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Put an uncertain corrupt item.json in a second pending root? Here test pending record with un-removable/outside path
	// so OpenWithDataDir retains the pending record under pendingShell.
	pendingEscapingDir := filepath.Join(pendingShell, "bilibili", "1009", "videos", "BV1pendKeep")
	writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
		{
			ItemKey:         "bilibili:video:BV1pendKeep",
			ItemDir:         pendingEscapingDir,
			RegisteredFiles: []string{filepath.Join(tmp, "outside-guard.txt")},
		},
	})

	allRoots := []string{
		activeDir,
		shell4,
		shell1,
		vanishedEmpty,
		vanishedIndexed,
		rootWithUserFile,
		rootWithSiteUserFile,
		rootWithUnknownDir,
		rootWithManifest,
		blankRoot,
		pendingShell,
	}

	// 11. On Unix, also test a symlink extraRoot pointing to a real empty migration shell.
	var symlinkRoot, symlinkTarget string
	if runtime.GOOS != "windows" {
		symlinkTarget = filepath.Join(tmp, "symlink-target-shell")
		if err := os.MkdirAll(filepath.Join(symlinkTarget, "bilibili"), 0o700); err != nil {
			t.Fatal(err)
		}
		symlinkRoot = filepath.Join(tmp, "symlink-extra-root")
		if err := os.Symlink(symlinkTarget, symlinkRoot); err != nil {
			t.Fatalf("os.Symlink: %v", err)
		}
		allRoots = append(allRoots, symlinkRoot)
	}

	writeRootsLedgerFixture(t, tmp, allRoots)

	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store, err := OpenWithDataDir(db, activeDir, tmp)
	if err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}

	// Insert an indexed item under vanishedIndexed directly in SQLite (simulating disconnected external drive).
	offlineItemDir := filepath.Join(vanishedIndexed, "bilibili", "7001", "videos", "BV1offline01")
	if err := store.upsertItemRowLocked(ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1offline01", RawID: "BV1offline01",
		ItemKey: "bilibili:video:BV1offline01", Status: "complete", ItemDir: offlineItemDir,
		Author: ItemAuthor{Site: "bilibili", Mid: 7001, UID: "7001", Name: "离线作者"},
	}); err != nil {
		t.Fatalf("upsertItemRowLocked offline item: %v", err)
	}

	pruned, err := store.PruneEmptyMigratedExtraRoots()
	if err != nil {
		t.Fatalf("PruneEmptyMigratedExtraRoots: %v", err)
	}
	if pruned != 3 {
		t.Fatalf("PruneEmptyMigratedExtraRoots pruned = %d, want 3 (shell4, shell1, vanishedEmpty)", pruned)
	}

	gotRoots := store.LibraryRoots()
	diskRoots := readRootsLedgerFixture(t, tmp)

	// Verify the 3 pruned roots are gone from both ledger and disk.
	for _, gone := range []string{shell4, shell1, vanishedEmpty} {
		if containsRootPath(gotRoots, gone) || containsRootPath(diskRoots, gone) {
			t.Fatalf("expected %s pruned from roots ledger, got mem=%v disk=%v", gone, gotRoots, diskRoots)
		}
		if _, statErr := os.Lstat(gone); !os.IsNotExist(statErr) {
			t.Fatalf("expected %s absent on disk, stat err=%v", gone, statErr)
		}
	}

	// Verify active cacheDir and all protected extra roots are preserved intact.
	mustKeep := []string{
		activeDir,
		vanishedIndexed,
		rootWithUserFile,
		rootWithSiteUserFile,
		rootWithUnknownDir,
		rootWithManifest,
		blankRoot,
		pendingShell,
	}
	if symlinkRoot != "" {
		mustKeep = append(mustKeep, symlinkRoot)
	}
	for _, keep := range mustKeep {
		if !containsRootPath(gotRoots, keep) || !containsRootPath(diskRoots, keep) {
			t.Fatalf("expected %s preserved in roots ledger, got mem=%v disk=%v", keep, gotRoots, diskRoots)
		}
	}
	if _, err := os.Stat(filepath.Join(activeDir, "bilibili")); err != nil {
		t.Fatalf("active cacheDir site folder was touched: %v", err)
	}
	if raw, err := os.ReadFile(userInRoot); err != nil || string(raw) != "keep-me" {
		t.Fatalf("user file in root damaged: raw=%q err=%v", string(raw), err)
	}
	if raw, err := os.ReadFile(userInSite); err != nil || string(raw) != "keep-site-me" {
		t.Fatalf("user file in site dir damaged: raw=%q err=%v", string(raw), err)
	}
	if _, err := os.Stat(filepath.Join(rootWithUnknownDir, "my-archive")); err != nil {
		t.Fatalf("unknown subdir was touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(manifestDir, "item.json")); err != nil {
		t.Fatalf("unindexed item.json was touched: %v", err)
	}
	if _, err := os.Stat(blankRoot); err != nil {
		t.Fatalf("blank root was touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(pendingShell, "bilibili")); err != nil {
		t.Fatalf("pending-delete shell was touched: %v", err)
	}
	if symlinkTarget != "" {
		if _, err := os.Stat(filepath.Join(symlinkTarget, "bilibili")); err != nil {
			t.Fatalf("symlink target shell was touched: %v", err)
		}
	}

	// Idempotency: a second call changes nothing.
	if pruned2, err := store.PruneEmptyMigratedExtraRoots(); err != nil || pruned2 != 0 {
		t.Fatalf("second PruneEmptyMigratedExtraRoots = (%d, %v), want (0, nil)", pruned2, err)
	}
}

func TestPruneEmptyMigratedExtraRootsDeferredSkipsUntilRebuildSucceeds(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	activeDir := filepath.Join(tmp, "active-cache")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(tmp, "legacy-shell")
	if err := os.MkdirAll(filepath.Join(shell, "bilibili"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeRootsLedgerFixture(t, tmp, []string{activeDir, shell})

	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store, err := OpenWithOptions(db, activeDir, tmp, OpenOptions{DeferPendingDeletes: true})
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}

	// Before RebuildIndex clears pendingDeletesDeferred, startup prune is a no-op.
	if pruned, err := store.PruneEmptyMigratedExtraRoots(); err != nil || pruned != 0 {
		t.Fatalf("PruneEmptyMigratedExtraRoots while deferred = (%d, %v), want (0, nil)", pruned, err)
	}
	if _, statErr := os.Stat(shell); statErr != nil {
		t.Fatalf("shell touched prematurely while deferred: %v", statErr)
	}

	// Once RebuildIndex succeeds, pendingDeletesDeferred is cleared and prune cleans shell.
	if _, err := store.RebuildIndex(); err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	if pruned, err := store.PruneEmptyMigratedExtraRoots(); err != nil || pruned != 1 {
		t.Fatalf("PruneEmptyMigratedExtraRoots after RebuildIndex = (%d, %v), want (1, nil)", pruned, err)
	}
	if _, statErr := os.Lstat(shell); !os.IsNotExist(statErr) {
		t.Fatalf("expected shell removed after RebuildIndex, stat err=%v", statErr)
	}
}

func TestPruneEmptyMigratedExtraRootsSaveFailurePreservesRootOnDisk(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	activeDir := filepath.Join(tmp, "active-cache")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	shell := filepath.Join(tmp, "save-fail-shell")
	if err := os.MkdirAll(filepath.Join(shell, "bilibili"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeRootsLedgerFixture(t, tmp, []string{activeDir, shell})

	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store, err := OpenWithDataDir(db, activeDir, tmp)
	if err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}
	store.rootsFilePath = t.TempDir()

	pruned, err := store.PruneEmptyMigratedExtraRoots()
	if err == nil || pruned != 0 {
		t.Fatalf("PruneEmptyMigratedExtraRoots with unwritable rootsFilePath = (%d, %v), want (0, non-nil err)", pruned, err)
	}
	if !containsRootPath(store.LibraryRoots(), shell) {
		t.Fatalf("expected shell restored in extraRoots on save failure, got %v", store.LibraryRoots())
	}
	if _, statErr := os.Lstat(shell); statErr != nil {
		t.Fatalf("shell must NOT be deleted on disk when saveRootsLocked fails: %v", statErr)
	}
	if _, statErr := os.Lstat(filepath.Join(shell, "bilibili")); statErr != nil {
		t.Fatalf("shell/bilibili must NOT be deleted on disk when saveRootsLocked fails: %v", statErr)
	}
}

func TestMigrateCacheDirPrunesEmptyNestedKindShells(t *testing.T) {
	t.Parallel()
	store := regressionStore(t)
	oldRoot := store.CacheDir()
	dataDir := store.dataDir
	items := seedAllFourSitesItems(t, store, oldRoot)

	// Plant leftover empty <site>/<author>/<kind> shells across all 4 sites.
	nestedShells := []string{
		filepath.Join(oldRoot, "bilibili", "90001", "lives"),
		filepath.Join(oldRoot, "bilibili", "90002", "dynamics"),
		filepath.Join(oldRoot, "bilibili", "90002", "videos"),
		filepath.Join(oldRoot, "bilibili", "90002", "forwards"),
		filepath.Join(oldRoot, "douyin", "deadbeef0001", "works"),
		filepath.Join(oldRoot, "douyin", "deadbeef0001", "lives"),
		filepath.Join(oldRoot, "weibo", "50099", "posts"),
		filepath.Join(oldRoot, "weibo", "50099", "forwards"),
		filepath.Join(oldRoot, "x", "80099", "posts"),
		filepath.Join(oldRoot, "x", "80099", "forwards"),
	}
	for _, dir := range nestedShells {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	newRoot := filepath.Join(t.TempDir(), "migrated-nested-kind-dest")
	rep, err := store.MigrateCacheDirContext(context.Background(), newRoot, true, CacheMigrationOptions{
		Persist: func() error { return nil },
	})
	if err != nil {
		t.Fatalf("MigrateCacheDirContext: %v", err)
	}
	if rep.Indexed != len(items) {
		t.Fatalf("RebuildReport.Indexed = %d, want %d", rep.Indexed, len(items))
	}

	roots := store.LibraryRoots()
	if len(roots) != 1 || !samePath(roots[0], newRoot) {
		t.Fatalf("LibraryRoots() = %v, want only [%s]", roots, newRoot)
	}
	diskRoots := readRootsLedgerFixture(t, dataDir)
	if len(diskRoots) != 1 || !samePath(diskRoots[0], newRoot) {
		t.Fatalf("library-roots.json = %v, want only [%s]", diskRoots, newRoot)
	}
	if _, statErr := os.Lstat(oldRoot); !os.IsNotExist(statErr) {
		t.Fatalf("expected oldRoot %s completely removed, stat err=%v", oldRoot, statErr)
	}
	if refRep, err := store.RefreshIndex(); err != nil || refRep.Indexed != len(items) {
		t.Fatalf("RefreshIndex = %+v err=%v, want Indexed=%d", refRep, err, len(items))
	}
	if rebRep, err := store.RebuildIndex(); err != nil || rebRep.Indexed != len(items) {
		t.Fatalf("RebuildIndex = %+v err=%v, want Indexed=%d", rebRep, err, len(items))
	}
}

func TestMigrateCacheDirPreservesCustomEmptyAndUserFilesWithNestedKindShells(t *testing.T) {
	t.Parallel()
	store := regressionStore(t)
	oldRoot := store.CacheDir()
	dataDir := store.dataDir
	_ = regressionItem(t, store, "BV1nestedKeep1")

	// Empty known shell that SHOULD be removed cleanly:
	emptyLives := filepath.Join(oldRoot, "bilibili", "90001", "lives")
	if err := os.MkdirAll(emptyLives, 0o700); err != nil {
		t.Fatal(err)
	}
	// Empty user folder directly inside <site>/ with NO known <kind> subdir -> MUST be preserved!
	customEmpty := filepath.Join(oldRoot, "bilibili", "custom_empty")
	if err := os.MkdirAll(customEmpty, 0o700); err != nil {
		t.Fatal(err)
	}
	// File inside <site>/<author>/lives/ -> MUST be preserved!
	livesNoteDir := filepath.Join(oldRoot, "bilibili", "90002", "lives")
	if err := os.MkdirAll(livesNoteDir, 0o700); err != nil {
		t.Fatal(err)
	}
	livesNote := filepath.Join(livesNoteDir, "note.txt")
	if err := os.WriteFile(livesNote, []byte("keep-live-note"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Unknown kind folder inside <site>/<author>/ -> MUST be preserved!
	unknownKind := filepath.Join(oldRoot, "bilibili", "90003", "custom_kind")
	if err := os.MkdirAll(unknownKind, 0o700); err != nil {
		t.Fatal(err)
	}

	newRoot := filepath.Join(t.TempDir(), "migrated-preserve-custom-dest")
	if _, err := store.MigrateCacheDirContext(context.Background(), newRoot, true, CacheMigrationOptions{}); err != nil {
		t.Fatalf("MigrateCacheDirContext: %v", err)
	}

	// Empty <author>/lives shell was cleaned cleanly.
	if _, statErr := os.Lstat(filepath.Join(oldRoot, "bilibili", "90001")); !os.IsNotExist(statErr) {
		t.Fatalf("expected empty bilibili/90001/lives shell removed, stat err=%v", statErr)
	}
	// User-created empty dir, file inside lives/, and unknown kind dir are 100% preserved.
	if _, statErr := os.Lstat(customEmpty); statErr != nil {
		t.Fatalf("custom_empty folder must be preserved: %v", statErr)
	}
	if raw, err := os.ReadFile(livesNote); err != nil || string(raw) != "keep-live-note" {
		t.Fatalf("lives/note.txt must be preserved: raw=%q err=%v", string(raw), err)
	}
	if _, statErr := os.Lstat(unknownKind); statErr != nil {
		t.Fatalf("unknown kind folder must be preserved: %v", statErr)
	}
	// oldRoot has 0 TRACE items left so it was removed from library-roots.json.
	if containsRootPath(store.LibraryRoots(), oldRoot) || containsRootPath(readRootsLedgerFixture(t, dataDir), oldRoot) {
		t.Fatalf("expected oldRoot removed from roots ledger, got %v", store.LibraryRoots())
	}
	if rep, err := store.RefreshIndex(); err != nil || rep.Indexed != 1 {
		t.Fatalf("RefreshIndex = %+v err=%v, want Indexed=1", rep, err)
	}
}

func TestPruneEmptyMigratedExtraRootsNestedKindShellsAndProtections(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	activeDir := filepath.Join(tmp, "active-cache")
	// Active cacheDir has an empty bilibili/<author>/lives/ shell -> MUST NEVER be touched!
	if err := os.MkdirAll(filepath.Join(activeDir, "bilibili", "90001", "lives"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Empty 4-site shell with nested bilibili/<author>/lives/ -> MUST be pruned.
	nestedLivesShell := filepath.Join(tmp, "nested-lives-shell")
	for _, sName := range knownSiteDirNames {
		if err := os.MkdirAll(filepath.Join(nestedLivesShell, sName), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(nestedLivesShell, "bilibili", "90001", "lives"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 2. Empty nested shells across all 4 sites and all known <kind> dirs -> MUST be pruned.
	nestedAllSitesShell := filepath.Join(tmp, "nested-all-sites-shell")
	for _, rel := range []string{
		"bilibili/91001/dynamics",
		"bilibili/91001/videos",
		"bilibili/91001/lives",
		"bilibili/91001/forwards",
		"douyin/aabbccddeeff/works",
		"douyin/aabbccddeeff/lives",
		"weibo/51001/posts",
		"weibo/51001/forwards",
		"x/81001/posts",
		"x/81001/forwards",
	} {
		if err := os.MkdirAll(filepath.Join(nestedAllSitesShell, filepath.FromSlash(rel)), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	// 3. Empty custom folder directly under <site>/ (no <kind> subdir) -> MUST be preserved!
	customEmptyRoot := filepath.Join(tmp, "custom-empty-under-site")
	if err := os.MkdirAll(filepath.Join(customEmptyRoot, "bilibili", "custom_empty"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 4. File inside <site>/<author>/lives/note.txt -> MUST be preserved!
	livesNoteRoot := filepath.Join(tmp, "lives-note-root")
	livesNotePath := filepath.Join(livesNoteRoot, "bilibili", "92001", "lives", "note.txt")
	if err := os.MkdirAll(filepath.Dir(livesNotePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(livesNotePath, []byte("keep-nested-note"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 5. Empty subdir inside <kind> (depth 4, e.g. empty item folder) -> MUST be preserved!
	livesSubdirRoot := filepath.Join(tmp, "lives-subdir-root")
	if err := os.MkdirAll(filepath.Join(livesSubdirRoot, "bilibili", "92002", "lives", "empty_room"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 6. Unknown kind directory / mismatched site-kind -> MUST be preserved!
	unknownKindRoot := filepath.Join(tmp, "unknown-kind-root")
	if err := os.MkdirAll(filepath.Join(unknownKindRoot, "bilibili", "92003", "my_custom_dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	wrongSiteKindRoot := filepath.Join(tmp, "wrong-site-kind-root")
	if err := os.MkdirAll(filepath.Join(wrongSiteKindRoot, "weibo", "52001", "lives"), 0o700); err != nil {
		t.Fatal(err)
	}

	// 7. Author dir containing empty lives/ PLUS a user file directly in author dir -> MUST be preserved!
	mixedAuthorRoot := filepath.Join(tmp, "mixed-author-root")
	if err := os.MkdirAll(filepath.Join(mixedAuthorRoot, "bilibili", "92004", "lives"), 0o700); err != nil {
		t.Fatal(err)
	}
	mixedAuthorNote := filepath.Join(mixedAuthorRoot, "bilibili", "92004", "author-note.txt")
	if err := os.WriteFile(mixedAuthorNote, []byte("keep-author-note"), 0o600); err != nil {
		t.Fatal(err)
	}

	allRoots := []string{
		activeDir,
		nestedLivesShell,
		nestedAllSitesShell,
		customEmptyRoot,
		livesNoteRoot,
		livesSubdirRoot,
		unknownKindRoot,
		wrongSiteKindRoot,
		mixedAuthorRoot,
	}

	// 8. On Unix, test symlinks at <author> and <kind> levels -> MUST be skipped and targets untouched!
	var symAuthorRoot, symAuthorTarget, symKindRoot, symKindTarget string
	if runtime.GOOS != "windows" {
		symAuthorTarget = filepath.Join(tmp, "sym-author-target")
		if err := os.MkdirAll(filepath.Join(symAuthorTarget, "lives"), 0o700); err != nil {
			t.Fatal(err)
		}
		symAuthorRoot = filepath.Join(tmp, "sym-author-root")
		if err := os.MkdirAll(filepath.Join(symAuthorRoot, "bilibili"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(symAuthorTarget, filepath.Join(symAuthorRoot, "bilibili", "93001")); err != nil {
			t.Fatalf("os.Symlink author: %v", err)
		}

		symKindTarget = filepath.Join(tmp, "sym-kind-target")
		if err := os.MkdirAll(symKindTarget, 0o700); err != nil {
			t.Fatal(err)
		}
		symKindRoot = filepath.Join(tmp, "sym-kind-root")
		if err := os.MkdirAll(filepath.Join(symKindRoot, "bilibili", "93002"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(symKindTarget, filepath.Join(symKindRoot, "bilibili", "93002", "lives")); err != nil {
			t.Fatalf("os.Symlink kind: %v", err)
		}
		allRoots = append(allRoots, symAuthorRoot, symKindRoot)
	}

	writeRootsLedgerFixture(t, tmp, allRoots)

	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store, err := OpenWithDataDir(db, activeDir, tmp)
	if err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}

	pruned, err := store.PruneEmptyMigratedExtraRoots()
	if err != nil {
		t.Fatalf("PruneEmptyMigratedExtraRoots: %v", err)
	}
	if pruned != 2 {
		t.Fatalf("PruneEmptyMigratedExtraRoots pruned = %d, want 2 (nestedLivesShell, nestedAllSitesShell)", pruned)
	}

	gotRoots := store.LibraryRoots()
	diskRoots := readRootsLedgerFixture(t, tmp)
	for _, gone := range []string{nestedLivesShell, nestedAllSitesShell} {
		if containsRootPath(gotRoots, gone) || containsRootPath(diskRoots, gone) {
			t.Fatalf("expected %s pruned from roots ledger, got mem=%v disk=%v", gone, gotRoots, diskRoots)
		}
		if _, statErr := os.Lstat(gone); !os.IsNotExist(statErr) {
			t.Fatalf("expected %s removed from disk, stat err=%v", gone, statErr)
		}
	}

	mustKeep := []string{
		activeDir,
		customEmptyRoot,
		livesNoteRoot,
		livesSubdirRoot,
		unknownKindRoot,
		wrongSiteKindRoot,
		mixedAuthorRoot,
	}
	if symAuthorRoot != "" {
		mustKeep = append(mustKeep, symAuthorRoot, symKindRoot)
	}
	for _, keep := range mustKeep {
		if !containsRootPath(gotRoots, keep) || !containsRootPath(diskRoots, keep) {
			t.Fatalf("expected %s preserved in roots ledger, got mem=%v disk=%v", keep, gotRoots, diskRoots)
		}
	}
	if _, err := os.Stat(filepath.Join(activeDir, "bilibili", "90001", "lives")); err != nil {
		t.Fatalf("active cacheDir nested dir was touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(customEmptyRoot, "bilibili", "custom_empty")); err != nil {
		t.Fatalf("custom_empty folder was touched: %v", err)
	}
	if raw, err := os.ReadFile(livesNotePath); err != nil || string(raw) != "keep-nested-note" {
		t.Fatalf("lives/note.txt damaged: raw=%q err=%v", string(raw), err)
	}
	if _, err := os.Stat(filepath.Join(livesSubdirRoot, "bilibili", "92002", "lives", "empty_room")); err != nil {
		t.Fatalf("empty_room inside lives/ was touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(unknownKindRoot, "bilibili", "92003", "my_custom_dir")); err != nil {
		t.Fatalf("my_custom_dir was touched: %v", err)
	}
	if _, err := os.Stat(filepath.Join(wrongSiteKindRoot, "weibo", "52001", "lives")); err != nil {
		t.Fatalf("wrong-site kind dir was touched: %v", err)
	}
	if raw, err := os.ReadFile(mixedAuthorNote); err != nil || string(raw) != "keep-author-note" {
		t.Fatalf("mixed author note damaged: raw=%q err=%v", string(raw), err)
	}
	if symAuthorTarget != "" {
		if _, err := os.Stat(filepath.Join(symAuthorTarget, "lives")); err != nil {
			t.Fatalf("symlink author target was touched: %v", err)
		}
		if _, err := os.Stat(symKindTarget); err != nil {
			t.Fatalf("symlink kind target was touched: %v", err)
		}
	}

	// Idempotent second call.
	if pruned2, err := store.PruneEmptyMigratedExtraRoots(); err != nil || pruned2 != 0 {
		t.Fatalf("second PruneEmptyMigratedExtraRoots = (%d, %v), want (0, nil)", pruned2, err)
	}

	// Save failure on a nested shell must leave ALL nested dirs completely untouched on disk.
	saveFailNested := filepath.Join(tmp, "save-fail-nested-shell")
	saveFailLives := filepath.Join(saveFailNested, "bilibili", "94001", "lives")
	if err := os.MkdirAll(saveFailLives, 0o700); err != nil {
		t.Fatal(err)
	}
	store.mu.Lock()
	store.extraRoots = append(store.extraRoots, saveFailNested)
	store.rootsFilePath = t.TempDir()
	store.mu.Unlock()

	if pFail, fErr := store.PruneEmptyMigratedExtraRoots(); fErr == nil || pFail != 0 {
		t.Fatalf("PruneEmptyMigratedExtraRoots with unwritable rootsFilePath = (%d, %v), want (0, non-nil err)", pFail, fErr)
	}
	if _, statErr := os.Lstat(saveFailLives); statErr != nil {
		t.Fatalf("nested lives dir must NOT be deleted when saveRootsLocked fails: %v", statErr)
	}
}
