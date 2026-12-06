package library

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/chialecode/trace/internal/storage"
)

func writePendingDeletesFixture(t *testing.T, dataDir string, records []pendingDeleteRecord) string {
	t.Helper()
	path := filepath.Join(dataDir, "pending-deletes.json")
	raw, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		t.Fatalf("marshal pending-deletes.json: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write pending-deletes.json: %v", err)
	}
	return path
}

func readPendingDeletesFixture(t *testing.T, dataDir string) ([]pendingDeleteRecord, bool) {
	t.Helper()
	path := filepath.Join(dataDir, "pending-deletes.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false
		}
		t.Fatalf("read pending-deletes.json: %v", err)
	}
	var out []pendingDeleteRecord
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal pending-deletes.json: %v (raw=%q)", err, string(raw))
	}
	return out, true
}

func writeDiskManifestFixture(t *testing.T, itemDir string, meta ItemMetadata, files map[string][]byte) {
	t.Helper()
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", itemDir, err)
	}
	for rel, content := range files {
		full := filepath.Join(itemDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatalf("mkdir parent for %s: %v", full, err)
		}
		if err := os.WriteFile(full, content, 0o600); err != nil {
			t.Fatalf("write %s: %v", full, err)
		}
	}
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		t.Fatalf("marshal item.json: %v", err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "item.json"), raw, 0o600); err != nil {
		t.Fatalf("write item.json: %v", err)
	}
}

func TestPendingDeleteRecachedOnDiskSurvivesEmptyDB(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")

	// 1. Canonical Bilibili video re-cached in the exact same directory.
	vidDir := filepath.Join(cacheDir, "bilibili", "10001", "videos", "BV1recached01")
	writeDiskManifestFixture(t, vidDir, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1recached01",
		Status:  "complete",
		Title:   "合成重缓存视频",
		PubTs:   1700000100,
		Author:  ItemAuthor{Site: "bilibili", UID: "10001", Mid: 10001, Name: "合成UP"},
		Media: []MediaFile{
			{Role: "cover", Path: "cover.jpg"},
			{Role: "video", Path: "P01.mp4"},
		},
		Parts: []VideoPartRecord{{CID: 101, Page: 1, File: "P01.mp4"}},
	}, map[string][]byte{
		"cover.jpg": []byte("recached-cover-bytes"),
		"P01.mp4":   []byte("recached-mp4-bytes"),
	})

	// 2. Pure-text dynamic (only item.json registered).
	textDir := filepath.Join(cacheDir, "bilibili", "10001", "dynamics", "990001")
	writeDiskManifestFixture(t, textDir, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "dynamic",
		ID:      "990001",
		Status:  "complete",
		Title:   "合成纯文字动态",
		Text:    "正文内容",
		PubTs:   1700000200,
		Author:  ItemAuthor{Site: "bilibili", UID: "10001", Mid: 10001, Name: "合成UP"},
	}, nil)

	// 3. Legacy key format ("video:BV1legacy01" matching "bilibili:video:BV1legacy01") and Douyin legacy "douyin:note:*".
	legacyVidDir := filepath.Join(cacheDir, "bilibili", "10001", "videos", "BV1legacy01")
	writeDiskManifestFixture(t, legacyVidDir, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1legacy01",
		Status:  "complete",
		Title:   "旧键格式视频",
		PubTs:   1700000300,
		Author:  ItemAuthor{Site: "bilibili", UID: "10001", Mid: 10001, Name: "合成UP"},
		Media:   []MediaFile{{Role: "video", Path: "P01.mp4"}},
	}, map[string][]byte{
		"P01.mp4": []byte("legacy-key-video"),
	})

	dyDir := filepath.Join(cacheDir, "douyin", "aabbcc112233", "works", "7300001")
	writeDiskManifestFixture(t, dyDir, ItemMetadata{
		Version: 1,
		Site:    "douyin",
		Kind:    "dynamic",
		ID:      "7300001",
		Status:  "complete",
		Title:   "合成抖音图文",
		PubTs:   1700000400,
		Author:  ItemAuthor{Site: "douyin", UID: "sec_uid_synth", Name: "合成作者"},
		Media:   []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	}, map[string][]byte{
		"images/01.jpg": []byte("douyin-img-bytes"),
	})

	writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
		{
			ItemKey: "bilibili:video:BV1recached01",
			ItemDir: vidDir,
			RegisteredFiles: []string{
				filepath.Join(vidDir, "cover.jpg"),
				filepath.Join(vidDir, "P01.mp4"),
				filepath.Join(vidDir, "item.json"),
			},
		},
		{
			ItemKey:         "bilibili:dynamic:990001",
			ItemDir:         textDir,
			RegisteredFiles: []string{filepath.Join(textDir, "item.json")},
		},
		{
			ItemKey: "video:BV1legacy01",
			ItemDir: legacyVidDir,
			RegisteredFiles: []string{
				filepath.Join(legacyVidDir, "P01.mp4"),
				filepath.Join(legacyVidDir, "item.json"),
			},
		},
		{
			ItemKey: "douyin:note:7300001",
			ItemDir: dyDir,
			RegisteredFiles: []string{
				filepath.Join(dyDir, "images", "01.jpg"),
				filepath.Join(dyDir, "item.json"),
			},
		},
	})

	// Open with a brand-new completely EMPTY library.db (0 rows in library_items).
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	if _, err := OpenWithDataDir(db, cacheDir, tmp); err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}

	// All re-cached files and manifests must survive intact.
	mustFileBytes := map[string]string{
		filepath.Join(vidDir, "cover.jpg"):       "recached-cover-bytes",
		filepath.Join(vidDir, "P01.mp4"):         "recached-mp4-bytes",
		filepath.Join(legacyVidDir, "P01.mp4"):   "legacy-key-video",
		filepath.Join(dyDir, "images", "01.jpg"): "douyin-img-bytes",
	}
	for path, want := range mustFileBytes {
		got, rErr := os.ReadFile(path)
		if rErr != nil || string(got) != want {
			t.Fatalf("expected re-cached file %s = %q, got %q err=%v", path, want, string(got), rErr)
		}
	}
	for _, dir := range []string{vidDir, textDir, legacyVidDir, dyDir} {
		if _, statErr := os.Stat(filepath.Join(dir, "item.json")); statErr != nil {
			t.Fatalf("expected re-cached item.json in %s to survive: %v", dir, statErr)
		}
	}

	// All stale pending-delete records must be discarded.
	if rem, exists := readPendingDeletesFixture(t, tmp); exists || len(rem) > 0 {
		t.Fatalf("expected pending-deletes.json removed after discarding re-cached records, got exists=%v rem=%+v", exists, rem)
	}
}

func TestPendingDeleteSubsetRegisteredProtectsManifestFilesAndCleansStale(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")

	// Case 1: Re-cached video registers P01.mp4 but NOT old.srt; folder also has user file notes.txt.
	vidDir := filepath.Join(cacheDir, "bilibili", "10002", "videos", "BV1subset01")
	writeDiskManifestFixture(t, vidDir, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1subset01",
		Status:  "complete",
		Title:   "子集登记视频",
		PubTs:   1700000500,
		Author:  ItemAuthor{Site: "bilibili", UID: "10002", Mid: 10002, Name: "合成UP"},
		Media:   []MediaFile{{Role: "video", Path: "P01.mp4"}},
		Parts:   []VideoPartRecord{{CID: 201, Page: 1, File: "P01.mp4"}},
	}, map[string][]byte{
		"P01.mp4":   []byte("new-recached-p01"),
		"old.srt":   []byte("stale-subtitle-leftover"),
		"notes.txt": []byte("user-owned-note"),
	})

	// Case 2: Re-cached dynamic upgraded image extension from images/01.webp to images/01.jpg.
	dynDir := filepath.Join(cacheDir, "bilibili", "10002", "dynamics", "880001")
	writeDiskManifestFixture(t, dynDir, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "dynamic",
		ID:      "880001",
		Status:  "complete",
		Title:   "换扩展名重缓存动态",
		PubTs:   1700000600,
		Author:  ItemAuthor{Site: "bilibili", UID: "10002", Mid: 10002, Name: "合成UP"},
		Media:   []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	}, map[string][]byte{
		"images/01.jpg":  []byte("new-jpg-image"),
		"images/01.webp": []byte("old-stale-webp"),
	})

	writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
		{
			ItemKey: "bilibili:video:BV1subset01",
			ItemDir: vidDir,
			RegisteredFiles: []string{
				filepath.Join(vidDir, "P01.mp4"),
				filepath.Join(vidDir, "old.srt"),
				filepath.Join(vidDir, "item.json"),
			},
		},
		{
			ItemKey: "bilibili:dynamic:880001",
			ItemDir: dynDir,
			RegisteredFiles: []string{
				filepath.Join(dynDir, "images", "01.webp"),
				filepath.Join(dynDir, "item.json"),
			},
		},
	})

	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	if _, err := OpenWithDataDir(db, cacheDir, tmp); err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}

	// Registered files, item.json, and user files must NEVER be deleted.
	for path, want := range map[string]string{
		filepath.Join(vidDir, "P01.mp4"):          "new-recached-p01",
		filepath.Join(vidDir, "notes.txt"):        "user-owned-note",
		filepath.Join(dynDir, "images", "01.jpg"): "new-jpg-image",
	} {
		got, rErr := os.ReadFile(path)
		if rErr != nil || string(got) != want {
			t.Fatalf("expected protected file %s = %q, got %q err=%v", path, want, string(got), rErr)
		}
	}
	for _, dir := range []string{vidDir, dynDir} {
		if _, statErr := os.Stat(filepath.Join(dir, "item.json")); statErr != nil {
			t.Fatalf("expected item.json in %s preserved: %v", dir, statErr)
		}
	}

	// Stale unregistered leftovers from the old pending-delete record should be cleaned.
	for _, stalePath := range []string{
		filepath.Join(vidDir, "old.srt"),
		filepath.Join(dynDir, "images", "01.webp"),
	} {
		if _, statErr := os.Stat(stalePath); !os.IsNotExist(statErr) {
			t.Fatalf("expected stale unregistered file %s deleted, stat err=%v", stalePath, statErr)
		}
	}

	if rem, exists := readPendingDeletesFixture(t, tmp); exists || len(rem) > 0 {
		t.Fatalf("expected pending-deletes.json cleaned, got exists=%v rem=%+v", exists, rem)
	}
}

func TestPendingDeleteDeferredUntilAfterRebuildOnRecoveredDB(t *testing.T) {
	t.Parallel()
	t.Run("defers_on_corrupted_db_then_reconciles_mixed_stock_ledger_after_rebuild", func(t *testing.T) {
		tmp := t.TempDir()
		cacheDir := filepath.Join(tmp, "cache")
		dbPath := filepath.Join(tmp, "library.db")

		// Seed a corrupt library.db so storage.OpenSQLite takes the recovered=true branch.
		if err := os.WriteFile(dbPath, []byte("not-a-valid-sqlite-database"), 0o600); err != nil {
			t.Fatalf("write corrupt db: %v", err)
		}

		// Record A: re-cached item in same dir -> must survive, be indexed, and be discarded from ledger.
		dirA := filepath.Join(cacheDir, "bilibili", "20001", "videos", "BV1recA")
		writeDiskManifestFixture(t, dirA, ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "video",
			ID:      "BV1recA",
			Status:  "complete",
			Title:   "重建后存活的重缓存视频",
			PubTs:   1700001000,
			Author:  ItemAuthor{Site: "bilibili", UID: "20001", Mid: 20001, Name: "合成UP"},
			Media:   []MediaFile{{Role: "video", Path: "P01.mp4"}},
			Parts:   []VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
		}, map[string][]byte{
			"P01.mp4": []byte("recached-A-bytes"),
		})

		// Record B: genuinely pending delete (no item.json) -> must stay untouched before RebuildIndex,
		// then be deleted along with its empty parent folders once RebuildIndex completes.
		dirB := filepath.Join(cacheDir, "bilibili", "20002", "videos", "BV1staleB")
		if err := os.MkdirAll(dirB, 0o700); err != nil {
			t.Fatal(err)
		}
		staleBFile := filepath.Join(dirB, "P01.mp4")
		if err := os.WriteFile(staleBFile, []byte("stale-B-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Record C: uncertain item.json (corrupt JSON) -> RebuildIndex must NOT rename it away,
		// and deferred cleanup must retain Record C without deleting P01.mp4 or item.json.
		dirC := filepath.Join(cacheDir, "bilibili", "20003", "videos", "BV1uncertainC")
		if err := os.MkdirAll(dirC, 0o700); err != nil {
			t.Fatal(err)
		}
		uncertainMedia := filepath.Join(dirC, "P01.mp4")
		uncertainManifest := filepath.Join(dirC, "item.json")
		if err := os.WriteFile(uncertainMedia, []byte("uncertain-C-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(uncertainManifest, []byte("{truncated-manifest"), 0o600); err != nil {
			t.Fatal(err)
		}

		writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
			{
				ItemKey: "bilibili:video:BV1recA",
				ItemDir: dirA,
				RegisteredFiles: []string{
					filepath.Join(dirA, "P01.mp4"),
					filepath.Join(dirA, "item.json"),
				},
			},
			{
				ItemKey: "bilibili:video:BV1staleB",
				ItemDir: dirB,
				RegisteredFiles: []string{
					staleBFile,
					filepath.Join(dirB, "item.json"),
				},
			},
			{
				ItemKey: "bilibili:video:BV1uncertainC",
				ItemDir: dirC,
				RegisteredFiles: []string{
					uncertainMedia,
					uncertainManifest,
				},
			},
		})

		db, recovered, backup, err := storage.OpenSQLite(dbPath)
		if err != nil {
			t.Fatalf("OpenSQLite corrupt db: %v", err)
		}
		defer db.Close()
		if !recovered || backup == "" {
			t.Fatalf("expected OpenSQLite recovered=true with backup, got recovered=%v backup=%q", recovered, backup)
		}

		store, err := OpenWithOptions(db, cacheDir, tmp, OpenOptions{DeferPendingDeletes: recovered})
		if err != nil {
			t.Fatalf("OpenWithOptions deferred: %v", err)
		}

		// BEFORE RebuildIndex: pending-delete cleanup must NOT have executed yet.
		if _, err := os.Stat(staleBFile); err != nil {
			t.Fatalf("staleBFile was deleted prematurely before RebuildIndex: %v", err)
		}
		preLedger, preExists := readPendingDeletesFixture(t, tmp)
		if !preExists || len(preLedger) != 3 {
			t.Fatalf("expected all 3 pending records deferred before RebuildIndex, got exists=%v len=%d", preExists, len(preLedger))
		}

		// Run RebuildIndex: must index A, skip renaming C's corrupt item.json, then run deferred cleanup.
		rep, err := store.RebuildIndex()
		if err != nil {
			t.Fatalf("RebuildIndex: %v", err)
		}
		if rep.Indexed != 1 {
			t.Fatalf("RebuildIndex Indexed = %d, want 1 (BV1recA); rep=%+v", rep.Indexed, rep)
		}
		if len(rep.CorruptBackedUp) != 0 {
			t.Fatalf("RebuildIndex must not back up corrupt item.json inside pending-delete dir: %v", rep.CorruptBackedUp)
		}

		// Verify A is indexed AND its files survived.
		gotA, ok, err := store.GetItem("bilibili:video:BV1recA")
		if err != nil || !ok || gotA.Status != "complete" {
			t.Fatalf("expected BV1recA indexed and complete after rebuild, got %+v ok=%v err=%v", gotA, ok, err)
		}
		if raw, err := os.ReadFile(filepath.Join(dirA, "P01.mp4")); err != nil || string(raw) != "recached-A-bytes" {
			t.Fatalf("BV1recA P01.mp4 corrupted or lost: err=%v data=%q", err, string(raw))
		}

		// Verify B was deleted along with empty item/kind/author dirs (site dir bilibili kept).
		if _, err := os.Stat(staleBFile); !os.IsNotExist(err) {
			t.Fatalf("expected staleBFile deleted after RebuildIndex, stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(cacheDir, "bilibili", "20002")); !os.IsNotExist(err) {
			t.Fatalf("expected empty author dir 20002 removed, stat err=%v", err)
		}

		// Verify C was conservatively retained and untouched.
		if raw, err := os.ReadFile(uncertainMedia); err != nil || string(raw) != "uncertain-C-bytes" {
			t.Fatalf("uncertain C media lost or modified: err=%v data=%q", err, string(raw))
		}
		if raw, err := os.ReadFile(uncertainManifest); err != nil || string(raw) != "{truncated-manifest" {
			t.Fatalf("uncertain C item.json lost or renamed: err=%v data=%q", err, string(raw))
		}

		// Stock self-heal ledger result: only C remains.
		postLedger, postExists := readPendingDeletesFixture(t, tmp)
		if !postExists || len(postLedger) != 1 || postLedger[0].ItemKey != "bilibili:video:BV1uncertainC" {
			t.Fatalf("post-rebuild pending-deletes.json = exists:%v records:%+v, want only BV1uncertainC", postExists, postLedger)
		}
	})

	t.Run("zero_items_rebuild_still_executes_deferred_cleanup", func(t *testing.T) {
		tmp := t.TempDir()
		cacheDir := filepath.Join(tmp, "cache")
		staleDir := filepath.Join(cacheDir, "bilibili", "20010", "videos", "BV1onlyStale")
		if err := os.MkdirAll(staleDir, 0o700); err != nil {
			t.Fatal(err)
		}
		staleFile := filepath.Join(staleDir, "P01.mp4")
		if err := os.WriteFile(staleFile, []byte("stale-only"), 0o600); err != nil {
			t.Fatal(err)
		}
		writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
			{
				ItemKey:         "bilibili:video:BV1onlyStale",
				ItemDir:         staleDir,
				RegisteredFiles: []string{staleFile},
			},
		})

		db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store, err := OpenWithOptions(db, cacheDir, tmp, OpenOptions{DeferPendingDeletes: true})
		if err != nil {
			t.Fatalf("OpenWithOptions: %v", err)
		}
		if _, err := os.Stat(staleFile); err != nil {
			t.Fatalf("expected staleFile preserved before rebuild: %v", err)
		}

		// Rebuild finds 0 valid item.json files (toUpsert == 0 && toDelete == 0)
		// and must still run the deferred pending-delete cleanup.
		if _, err := store.RebuildIndex(); err != nil {
			t.Fatalf("RebuildIndex: %v", err)
		}
		if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
			t.Fatalf("expected staleFile removed after zero-item RebuildIndex, stat err=%v", err)
		}
		if rem, exists := readPendingDeletesFixture(t, tmp); exists || len(rem) > 0 {
			t.Fatalf("expected pending-deletes.json removed, got exists=%v rem=%+v", exists, rem)
		}
	})

	t.Run("failed_rebuild_keeps_cleanup_deferred", func(t *testing.T) {
		tmp := t.TempDir()
		cacheDir := filepath.Join(tmp, "cache")
		staleDir := filepath.Join(cacheDir, "bilibili", "20011", "videos", "BV1deferFail")
		if err := os.MkdirAll(staleDir, 0o700); err != nil {
			t.Fatal(err)
		}
		staleFile := filepath.Join(staleDir, "P01.mp4")
		if err := os.WriteFile(staleFile, []byte("keep-until-rebuild-ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
			{
				ItemKey:         "bilibili:video:BV1deferFail",
				ItemDir:         staleDir,
				RegisteredFiles: []string{staleFile},
			},
		})

		// Register a missing extra root so the first RebuildIndex fails.
		missingRoot := filepath.Join(tmp, "offline-drive-root")
		rootsRaw, _ := json.Marshal(struct {
			Version int      `json:"version"`
			Roots   []string `json:"roots"`
		}{Version: 1, Roots: []string{cacheDir, missingRoot}})
		if err := os.WriteFile(filepath.Join(tmp, "library-roots.json"), rootsRaw, 0o600); err != nil {
			t.Fatal(err)
		}

		db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store, err := OpenWithOptions(db, cacheDir, tmp, OpenOptions{DeferPendingDeletes: true})
		if err != nil {
			t.Fatalf("OpenWithOptions: %v", err)
		}

		if _, err := store.RebuildIndex(); err == nil {
			t.Fatal("expected RebuildIndex to fail when extra root is missing")
		}
		// Deferred cleanup must NOT have run on failed rebuild.
		if _, err := os.Stat(staleFile); err != nil {
			t.Fatalf("deferred cleanup ran despite failed RebuildIndex: %v", err)
		}

		// Once missingRoot is back online, RebuildIndex succeeds and runs deferred cleanup.
		if err := os.MkdirAll(missingRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := store.RebuildIndex(); err != nil {
			t.Fatalf("second RebuildIndex: %v", err)
		}
		if _, err := os.Stat(staleFile); !os.IsNotExist(err) {
			t.Fatalf("expected staleFile removed after successful RebuildIndex, stat err=%v", err)
		}
	})
}

func TestPendingDeleteNormalCleanupRemovesStaleFilesAndEmptyDirsPreservingUserFiles(t *testing.T) {
	t.Parallel()
	t.Run("removes_stale_files_and_empty_author_dirs_keeping_site_root", func(t *testing.T) {
		tmp := t.TempDir()
		cacheDir := filepath.Join(tmp, "cache")
		itemDir := filepath.Join(cacheDir, "bilibili", "30001", "dynamics", "550001")
		if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		imgPath := filepath.Join(itemDir, "images", "01.jpg")
		if err := os.WriteFile(imgPath, []byte("stale-img"), 0o600); err != nil {
			t.Fatal(err)
		}
		writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
			{
				ItemKey: "bilibili:dynamic:550001",
				ItemDir: itemDir,
				RegisteredFiles: []string{
					imgPath,
					filepath.Join(itemDir, "item.json"),
				},
			},
		})

		db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		if _, err := OpenWithDataDir(db, cacheDir, tmp); err != nil {
			t.Fatalf("OpenWithDataDir: %v", err)
		}
		if _, err := os.Stat(itemDir); !os.IsNotExist(err) {
			t.Fatalf("expected itemDir removed, stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(cacheDir, "bilibili", "30001")); !os.IsNotExist(err) {
			t.Fatalf("expected empty author dir removed, stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(cacheDir, "bilibili")); err != nil {
			t.Fatalf("site root folder bilibili must be preserved: %v", err)
		}
		if rem, exists := readPendingDeletesFixture(t, tmp); exists || len(rem) > 0 {
			t.Fatalf("expected pending-deletes.json removed, got exists=%v rem=%+v", exists, rem)
		}
	})

	t.Run("preserves_user_file_when_cleaning_stale_registered_file", func(t *testing.T) {
		tmp := t.TempDir()
		cacheDir := filepath.Join(tmp, "cache")
		itemDir := filepath.Join(cacheDir, "bilibili", "30002", "videos", "BV1userKeep")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		staleMP4 := filepath.Join(itemDir, "P01.mp4")
		userNote := filepath.Join(itemDir, "personal.txt")
		if err := os.WriteFile(staleMP4, []byte("stale-mp4"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(userNote, []byte("keep-user-file"), 0o600); err != nil {
			t.Fatal(err)
		}
		writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
			{
				ItemKey:         "bilibili:video:BV1userKeep",
				ItemDir:         itemDir,
				RegisteredFiles: []string{staleMP4},
			},
		})

		db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		if _, err := OpenWithDataDir(db, cacheDir, tmp); err != nil {
			t.Fatalf("OpenWithDataDir: %v", err)
		}
		if _, err := os.Stat(staleMP4); !os.IsNotExist(err) {
			t.Fatalf("expected staleMP4 deleted, stat err=%v", err)
		}
		if raw, err := os.ReadFile(userNote); err != nil || string(raw) != "keep-user-file" {
			t.Fatalf("user file was not preserved: err=%v data=%q", err, string(raw))
		}
		if rem, exists := readPendingDeletesFixture(t, tmp); exists || len(rem) > 0 {
			t.Fatalf("expected pending-deletes.json removed, got exists=%v rem=%+v", exists, rem)
		}
	})

	t.Run("discards_record_when_item_dir_already_gone_and_rejects_escaping_paths", func(t *testing.T) {
		tmp := t.TempDir()
		cacheDir := filepath.Join(tmp, "cache")
		goneAuthor := filepath.Join(cacheDir, "bilibili", "30003")
		goneKind := filepath.Join(goneAuthor, "videos")
		goneDir := filepath.Join(goneKind, "BV1alreadyGone")
		if err := os.MkdirAll(goneKind, 0o700); err != nil {
			t.Fatal(err)
		}

		outside := filepath.Join(tmp, "outside-secret.txt")
		if err := os.WriteFile(outside, []byte("must-not-delete"), 0o600); err != nil {
			t.Fatal(err)
		}
		unsafeDir := filepath.Join(cacheDir, "bilibili", "30004", "videos", "BV1unsafe")
		if err := os.MkdirAll(unsafeDir, 0o700); err != nil {
			t.Fatal(err)
		}

		writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
			{
				ItemKey:         "bilibili:video:BV1alreadyGone",
				ItemDir:         goneDir,
				RegisteredFiles: []string{filepath.Join(goneDir, "P01.mp4")},
			},
			{
				ItemKey:         "bilibili:video:BV1unsafe",
				ItemDir:         unsafeDir,
				RegisteredFiles: []string{outside},
			},
		})

		db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		if _, err := OpenWithDataDir(db, cacheDir, tmp); err != nil {
			t.Fatalf("OpenWithDataDir: %v", err)
		}
		if _, err := os.Stat(goneAuthor); !os.IsNotExist(err) {
			t.Fatalf("expected empty parent dirs of already-gone item cleaned, stat err=%v", err)
		}
		if raw, err := os.ReadFile(outside); err != nil || string(raw) != "must-not-delete" {
			t.Fatalf("outside file was touched: err=%v data=%q", err, string(raw))
		}
		rem, exists := readPendingDeletesFixture(t, tmp)
		if !exists || len(rem) != 1 || rem[0].ItemKey != "bilibili:video:BV1unsafe" {
			t.Fatalf("expected only unsafe record retained, got exists=%v rem=%+v", exists, rem)
		}
	})
}

func TestPendingDeleteUncertainItemJSONRetainedWithoutDeletingFiles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(t *testing.T, itemDir string)
	}{
		{
			name: "corrupt_json",
			setup: func(t *testing.T, itemDir string) {
				if err := os.WriteFile(filepath.Join(itemDir, "item.json"), []byte("{corrupt"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "empty_item_json",
			setup: func(t *testing.T, itemDir string) {
				if err := os.WriteFile(filepath.Join(itemDir, "item.json"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "missing_required_kind_and_id",
			setup: func(t *testing.T, itemDir string) {
				if err := os.WriteFile(filepath.Join(itemDir, "item.json"), []byte(`{"version":1}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "item_json_is_directory",
			setup: func(t *testing.T, itemDir string) {
				if err := os.MkdirAll(filepath.Join(itemDir, "item.json"), 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "mismatched_canonical_item_key",
			setup: func(t *testing.T, itemDir string) {
				writeDiskManifestFixture(t, itemDir, ItemMetadata{
					Version: 1,
					Site:    "bilibili",
					Kind:    "video",
					ID:      "BV1DIFFERENT",
					Status:  "complete",
					Title:   "其他条目的清单",
					PubTs:   1700002000,
					Author:  ItemAuthor{Site: "bilibili", UID: "40001", Mid: 40001, Name: "其他UP"},
					Media:   []MediaFile{{Role: "video", Path: "P01.mp4"}},
				}, nil)
			},
		},
	}

	if runtime.GOOS != "windows" && os.Geteuid() != 0 {
		cases = append(cases, struct {
			name  string
			setup func(t *testing.T, itemDir string)
		}{
			name: "unreadable_permissions_unix",
			setup: func(t *testing.T, itemDir string) {
				p := filepath.Join(itemDir, "item.json")
				if err := os.WriteFile(p, []byte(`{"version":1,"site":"bilibili","kind":"video","id":"BV1uncertain"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(p, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(p, 0o600) })
			},
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tmp := t.TempDir()
			cacheDir := filepath.Join(tmp, "cache")
			itemDir := filepath.Join(cacheDir, "bilibili", "40001", "videos", "BV1uncertain")
			if err := os.MkdirAll(itemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			mediaPath := filepath.Join(itemDir, "P01.mp4")
			if err := os.WriteFile(mediaPath, []byte("must-survive"), 0o600); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, itemDir)

			writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
				{
					ItemKey: "bilibili:video:BV1uncertain",
					ItemDir: itemDir,
					RegisteredFiles: []string{
						mediaPath,
						filepath.Join(itemDir, "item.json"),
					},
				},
			})

			db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			if _, err := OpenWithDataDir(db, cacheDir, tmp); err != nil {
				t.Fatalf("OpenWithDataDir: %v", err)
			}

			if raw, err := os.ReadFile(mediaPath); err != nil || string(raw) != "must-survive" {
				t.Fatalf("media file was deleted or modified on uncertain item.json: err=%v data=%q", err, string(raw))
			}
			if _, err := os.Lstat(filepath.Join(itemDir, "item.json")); err != nil {
				t.Fatalf("item.json was deleted on uncertain state: %v", err)
			}
			rem, exists := readPendingDeletesFixture(t, tmp)
			if !exists || len(rem) != 1 || rem[0].ItemKey != "bilibili:video:BV1uncertain" {
				t.Fatalf("expected uncertain pending-delete record retained, got exists=%v rem=%+v", exists, rem)
			}
		})
	}
}

func TestPendingDeleteCorruptLedgerRefusesOpenAndPreservesFiles(t *testing.T) {
	t.Parallel()
	for _, deferCleanup := range []bool{false, true} {
		name := "immediate"
		if deferCleanup {
			name = "deferred"
		}
		t.Run(name, func(t *testing.T) {
			tmp := t.TempDir()
			cacheDir := filepath.Join(tmp, "cache")
			itemDir := filepath.Join(cacheDir, "bilibili", "50001", "videos", "BV1corruptLedger")
			if err := os.MkdirAll(itemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			mediaPath := filepath.Join(itemDir, "P01.mp4")
			if err := os.WriteFile(mediaPath, []byte("keep-media"), 0o600); err != nil {
				t.Fatal(err)
			}
			ledgerPath := filepath.Join(tmp, "pending-deletes.json")
			broken := []byte("{not-valid-pending-deletes-json")
			if err := os.WriteFile(ledgerPath, broken, 0o600); err != nil {
				t.Fatal(err)
			}

			db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()

			store, err := OpenWithOptions(db, cacheDir, tmp, OpenOptions{DeferPendingDeletes: deferCleanup})
			if err == nil || store != nil {
				t.Fatalf("expected error opening store with corrupt pending-deletes.json, got store=%v err=%v", store, err)
			}
			if raw, rErr := os.ReadFile(ledgerPath); rErr != nil || string(raw) != string(broken) {
				t.Fatalf("corrupt pending-deletes.json was overwritten or deleted: err=%v raw=%q", rErr, string(raw))
			}
			if raw, rErr := os.ReadFile(mediaPath); rErr != nil || string(raw) != "keep-media" {
				t.Fatalf("media file was touched despite corrupt ledger: err=%v raw=%q", rErr, string(raw))
			}
		})
	}
}

func TestPendingDeleteMigratedLeftoverProtection(t *testing.T) {
	t.Parallel()
	t.Run("cleans_old_dir_only_after_new_dir_is_confirmed_on_rebuild", func(t *testing.T) {
		tmp := t.TempDir()
		oldRoot := filepath.Join(tmp, "cache-old")
		newRoot := filepath.Join(tmp, "cache-new")

		meta := ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "video",
			ID:      "BV1mig01",
			Status:  "complete",
			Title:   "迁移测试视频",
			PubTs:   1700003000,
			Author:  ItemAuthor{Site: "bilibili", UID: "60001", Mid: 60001, Name: "合成UP"},
			Media:   []MediaFile{{Role: "video", Path: "P01.mp4"}},
		}
		oldDir := filepath.Join(oldRoot, "bilibili", "60001", "videos", "BV1mig01")
		newDir := filepath.Join(newRoot, "bilibili", "60001", "videos", "BV1mig01")
		writeDiskManifestFixture(t, oldDir, meta, map[string][]byte{"P01.mp4": []byte("migrated-video")})
		writeDiskManifestFixture(t, newDir, meta, map[string][]byte{"P01.mp4": []byte("migrated-video")})

		rootsRaw, _ := json.Marshal(struct {
			Version int      `json:"version"`
			Roots   []string `json:"roots"`
		}{Version: 1, Roots: []string{newRoot, oldRoot}})
		if err := os.WriteFile(filepath.Join(tmp, "library-roots.json"), rootsRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
			{
				ItemKey: "bilibili:video:BV1mig01:migrated",
				ItemDir: oldDir,
				RegisteredFiles: []string{
					filepath.Join(oldDir, "P01.mp4"),
					filepath.Join(oldDir, "item.json"),
				},
			},
		})

		db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		store, err := OpenWithOptions(db, newRoot, tmp, OpenOptions{DeferPendingDeletes: true})
		if err != nil {
			t.Fatalf("OpenWithOptions: %v", err)
		}
		if _, err := store.RebuildIndex(); err != nil {
			t.Fatalf("RebuildIndex: %v", err)
		}

		// New copy is indexed and intact; old leftover dir is removed.
		got, ok, err := store.GetItem("bilibili:video:BV1mig01")
		if err != nil || !ok || !samePath(got.ItemDir, newDir) {
			t.Fatalf("expected item indexed at newDir %s, got %+v ok=%v err=%v", newDir, got, ok, err)
		}
		if _, err := os.Stat(filepath.Join(newDir, "P01.mp4")); err != nil {
			t.Fatalf("newDir media missing: %v", err)
		}
		if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
			t.Fatalf("expected old migrated dir removed, stat err=%v", err)
		}
		if rem, exists := readPendingDeletesFixture(t, tmp); exists || len(rem) > 0 {
			t.Fatalf("expected pending-deletes.json removed, got exists=%v rem=%+v", exists, rem)
		}
	})

	t.Run("retains_old_dir_when_new_copy_missing_on_empty_db", func(t *testing.T) {
		tmp := t.TempDir()
		oldRoot := filepath.Join(tmp, "cache-old")
		newRoot := filepath.Join(tmp, "cache-new")
		if err := os.MkdirAll(newRoot, 0o700); err != nil {
			t.Fatal(err)
		}

		oldDir := filepath.Join(oldRoot, "bilibili", "60002", "videos", "BV1migOnlyOld")
		writeDiskManifestFixture(t, oldDir, ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "video",
			ID:      "BV1migOnlyOld",
			Status:  "complete",
			Title:   "仅存旧副本",
			PubTs:   1700003100,
			Author:  ItemAuthor{Site: "bilibili", UID: "60002", Mid: 60002, Name: "合成UP"},
			Media:   []MediaFile{{Role: "video", Path: "P01.mp4"}},
		}, map[string][]byte{"P01.mp4": []byte("only-surviving-copy")})

		rootsRaw, _ := json.Marshal(struct {
			Version int      `json:"version"`
			Roots   []string `json:"roots"`
		}{Version: 1, Roots: []string{newRoot, oldRoot}})
		if err := os.WriteFile(filepath.Join(tmp, "library-roots.json"), rootsRaw, 0o600); err != nil {
			t.Fatal(err)
		}
		writePendingDeletesFixture(t, tmp, []pendingDeleteRecord{
			{
				ItemKey: "bilibili:video:BV1migOnlyOld:migrated",
				ItemDir: oldDir,
				RegisteredFiles: []string{
					filepath.Join(oldDir, "P01.mp4"),
					filepath.Join(oldDir, "item.json"),
				},
			},
		})

		db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		if _, err := OpenWithDataDir(db, newRoot, tmp); err != nil {
			t.Fatalf("OpenWithDataDir: %v", err)
		}
		// Because newRoot does not hold a confirmed copy, oldDir must NOT be deleted.
		if raw, err := os.ReadFile(filepath.Join(oldDir, "P01.mp4")); err != nil || string(raw) != "only-surviving-copy" {
			t.Fatalf("only surviving migrated copy was deleted: err=%v data=%q", err, string(raw))
		}
		rem, exists := readPendingDeletesFixture(t, tmp)
		if !exists || len(rem) != 1 {
			t.Fatalf("expected unconfirmed migrated record retained, got exists=%v rem=%+v", exists, rem)
		}
	})
}
