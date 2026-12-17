package library

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/storage"
)

func TestWatchLaterTripleIsolationAndSkipDir(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dataDir := filepath.Join(root, "data")
	cacheDir := filepath.Join(root, "cache")
	wlDir := filepath.Join(cacheDir, WatchLaterRootDirName)
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wlDir, 0o700); err != nil {
		t.Fatal(err)
	}

	mainDB, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mainDB.Close() })
	mainStore, err := OpenWithDataDir(mainDB, cacheDir, dataDir)
	if err != nil {
		t.Fatal(err)
	}

	wlDB, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "watchlater.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = wlDB.Close() })
	wlStore, err := OpenWithOptions(wlDB, wlDir, dataDir, OpenOptions{
		ManifestFileName:       WatchLaterManifestName,
		RootsFileName:          "watchlater-roots.json",
		PendingDeletesFileName: "watchlater-pending-deletes.json",
		SchemaDBName:           "watchlater.db",
		SchemaVersion:          1,
		SkipSchemaVersionStamp: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := storage.StampSQLiteSchema(wlDB, 1); err != nil {
		t.Fatalf("StampSQLiteSchema watchlater.db: %v", err)
	}

	// Verify watchlater.db user_version stayed at 1 (not stamped to library.db's v2).
	var ver int
	if err := wlDB.QueryRow(`PRAGMA user_version`).Scan(&ver); err != nil {
		t.Fatal(err)
	}
	if ver != 1 {
		t.Fatalf("watchlater.db user_version = %d, want 1", ver)
	}

	// Save a real Watch-Later item: must write wl-item.json, NOT item.json.
	wlItemDir := filepath.Join(wlDir, "bilibili", "1001", "videos", "BV1wlIso0001")
	if err := os.MkdirAll(wlItemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte("synthetic-wl-video-bytes")
	if err := os.WriteFile(filepath.Join(wlItemDir, "P01.mp4"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	savedWL, err := wlStore.SaveItem(wlItemDir, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1wlIso0001",
		Title:   "合成稍后再看视频",
		Status:  "complete",
		Author:  ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成UP"},
		Media:   []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(payload)), SHA256: testSHA256Hex(payload)}},
		Parts:   []VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
	})
	if err != nil {
		t.Fatalf("wlStore.SaveItem: %v", err)
	}
	if savedWL.ItemKey != "bilibili:video:BV1wlIso0001" {
		t.Fatalf("savedWL.ItemKey = %q", savedWL.ItemKey)
	}
	if _, err := os.Stat(filepath.Join(wlItemDir, WatchLaterManifestName)); err != nil {
		t.Fatalf("expected %s to exist: %v", WatchLaterManifestName, err)
	}
	if _, err := os.Stat(filepath.Join(wlItemDir, DefaultManifestFileName)); !os.IsNotExist(err) {
		t.Fatalf("Watch-Later store must NOT write %s", DefaultManifestFileName)
	}

	// Even if a rogue item.json exists inside <cacheDir>/watchlater/, mainStore MUST skip it.
	rogueDir := filepath.Join(wlDir, "bilibili", "1001", "videos", "BV1wlRogue02")
	if err := os.MkdirAll(rogueDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rogueDir, "P01.mp4"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	rawRogue, _ := json.Marshal(ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1wlRogue02",
		Title:   "潜伏条目",
		Status:  "complete",
		Author:  ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成UP"},
		Media:   []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(payload)), SHA256: testSHA256Hex(payload)}},
	})
	if err := os.WriteFile(filepath.Join(rogueDir, DefaultManifestFileName), rawRogue, 0o600); err != nil {
		t.Fatal(err)
	}

	// Save one legitimate main library item.
	mainItemDir := filepath.Join(cacheDir, "bilibili", "2002", "videos", "BV1mainLib01")
	if err := os.MkdirAll(mainItemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mainItemDir, "P01.mp4"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := mainStore.SaveItem(mainItemDir, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1mainLib01",
		Title:   "主媒体库条目",
		Status:  "complete",
		Author:  ItemAuthor{Site: "bilibili", Mid: 2002, UID: "2002", Name: "主库UP"},
		Media:   []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(payload)), SHA256: testSHA256Hex(payload)}},
	}); err != nil {
		t.Fatalf("mainStore.SaveItem: %v", err)
	}

	// RebuildIndex on mainStore must find ONLY the 1 main item and NEVER touch watchlater/.
	rep, err := mainStore.RebuildIndex()
	if err != nil {
		t.Fatalf("mainStore.RebuildIndex: %v", err)
	}
	if rep.Indexed != 1 {
		t.Fatalf("mainStore.RebuildIndex indexed = %d, want 1 (rep=%+v)", rep.Indexed, rep)
	}
	if _, ok, _ := mainStore.GetItem("bilibili:video:BV1wlIso0001"); ok {
		t.Fatal("mainStore indexed wl-item.json from watchlater/")
	}
	if _, ok, _ := mainStore.GetItem("bilibili:video:BV1wlRogue02"); ok {
		t.Fatal("mainStore indexed rogue item.json from watchlater/ (SkipDir failed)")
	}

	// RebuildIndex on wlStore must find its wl-item.json and ignore rogue item.json.
	wlRep, err := wlStore.RebuildIndex()
	if err != nil {
		t.Fatalf("wlStore.RebuildIndex: %v", err)
	}
	if wlRep.Indexed != 1 {
		t.Fatalf("wlStore.RebuildIndex indexed = %d, want 1", wlRep.Indexed)
	}
	if _, ok, _ := wlStore.GetItem("bilibili:video:BV1wlIso0001"); !ok {
		t.Fatal("wlStore lost its own wl-item.json after RebuildIndex")
	}

	// Verify dirHasAnyManifestNonLinkWithName skips <cacheDir>/watchlater/.
	emptyCache := filepath.Join(root, "empty-cache-with-wl")
	emptyWLItem := filepath.Join(emptyCache, WatchLaterRootDirName, "bilibili", "1001", "videos", "BV1onlyWL")
	if err := os.MkdirAll(emptyWLItem, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyWLItem, DefaultManifestFileName), rawRogue, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(emptyWLItem, WatchLaterManifestName), rawRogue, 0o600); err != nil {
		t.Fatal(err)
	}
	if hasM, err := dirHasAnyManifestNonLinkWithName(emptyCache, DefaultManifestFileName); err != nil || hasM {
		t.Fatalf("dirHasAnyManifestNonLinkWithName = (%v, %v), want (false, nil)", hasM, err)
	}

	// Verify MigrateCacheDir moves main library items without moving or destroying <oldDir>/watchlater/.
	newMainCache := filepath.Join(root, "new-cache")
	migRep, err := mainStore.MigrateCacheDir(newMainCache, true)
	if err != nil {
		t.Fatalf("MigrateCacheDir: %v", err)
	}
	if migRep.Indexed != 1 {
		t.Fatalf("MigrateCacheDir indexed = %d, want 1", migRep.Indexed)
	}
	if _, err := os.Stat(filepath.Join(wlItemDir, WatchLaterManifestName)); err != nil {
		t.Fatalf("MigrateCacheDir must NOT move or delete watchlater/ files: %v", err)
	}
	if _, err := os.Stat(filepath.Join(newMainCache, WatchLaterRootDirName)); !os.IsNotExist(err) {
		t.Fatal("MigrateCacheDir must NOT copy watchlater/ into new main cache root")
	}
}
