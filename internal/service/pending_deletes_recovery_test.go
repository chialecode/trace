package service

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/library"
)

func TestNewBackendCorruptLibraryDBDefersPendingDeleteCleanupAndPreservesRecachedItem(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	if err := os.MkdirAll(loc.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Initial startup creates settings.json (with CacheDir) and library.db.
	b1, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("initial NewBackend: %v", err)
	}
	cacheDir := b1.LibraryStore().CacheDir()

	// Save re-cached item A cleanly on disk.
	dirA := filepath.Join(cacheDir, "bilibili", "70001", "videos", "BV1e2eRecached")
	if err := os.MkdirAll(dirA, 0o700); err != nil {
		t.Fatal(err)
	}
	mp4A := filepath.Join(dirA, "P01.mp4")
	if err := os.WriteFile(mp4A, []byte("recached-e2e-video"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b1.LibraryStore().SaveItem(dirA, library.ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1e2eRecached",
		Status:  "complete",
		Title:   "端到端重缓存视频",
		PubTs:   1700004000,
		Author:  library.ItemAuthor{Site: "bilibili", UID: "70001", Mid: 70001, Name: "合成UP"},
		Media:   []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
		Parts:   []library.VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
	}); err != nil {
		t.Fatalf("SaveItem A: %v", err)
	}
	if err := b1.Close(); err != nil {
		t.Fatalf("close b1: %v", err)
	}

	// Create genuinely stale pending-delete item B (no item.json).
	dirB := filepath.Join(cacheDir, "bilibili", "70002", "videos", "BV1e2eStale")
	if err := os.MkdirAll(dirB, 0o700); err != nil {
		t.Fatal(err)
	}
	mp4B := filepath.Join(dirB, "P01.mp4")
	if err := os.WriteFile(mp4B, []byte("stale-e2e-video"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create uncertain pending-delete item C (corrupt item.json).
	dirC := filepath.Join(cacheDir, "bilibili", "70003", "videos", "BV1e2eUncertain")
	if err := os.MkdirAll(dirC, 0o700); err != nil {
		t.Fatal(err)
	}
	mp4C := filepath.Join(dirC, "P01.mp4")
	manifestC := filepath.Join(dirC, "item.json")
	if err := os.WriteFile(mp4C, []byte("uncertain-e2e-video"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestC, []byte("{broken-e2e-manifest"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Write stock pending-deletes.json containing A (re-cached), B (stale), and C (uncertain).
	ledgerPath := filepath.Join(loc.DataDir, "pending-deletes.json")
	type pendingRec struct {
		ItemKey         string   `json:"itemKey"`
		ItemDir         string   `json:"itemDir"`
		RegisteredFiles []string `json:"registeredFiles"`
	}
	ledgerRaw, err := json.Marshal([]pendingRec{
		{
			ItemKey:         "bilibili:video:BV1e2eRecached",
			ItemDir:         dirA,
			RegisteredFiles: []string{mp4A, filepath.Join(dirA, "item.json")},
		},
		{
			ItemKey:         "bilibili:video:BV1e2eStale",
			ItemDir:         dirB,
			RegisteredFiles: []string{mp4B, filepath.Join(dirB, "item.json")},
		},
		{
			ItemKey:         "bilibili:video:BV1e2eUncertain",
			ItemDir:         dirC,
			RegisteredFiles: []string{mp4C, manifestC},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ledgerPath, ledgerRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Corrupt library.db so startup enters OpenSQLite's recovered=true branch.
	dbPath := filepath.Join(loc.DataDir, "library.db")
	if err := os.WriteFile(dbPath, []byte("corrupted-library-db-payload"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 3. Reopen backend: must recover library.db, defer cleanup until after RebuildIndex,
	// keep A indexed & intact, delete stale B, and retain uncertain C untouched.
	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("second NewBackend after corrupt library.db: %v", err)
	}
	defer b2.Close()

	diag := b2.DiagnosticsSnapshot()
	foundDBBackup := false
	for _, p := range diag.CorruptRecovered {
		if strings.Contains(filepath.Base(p), "library.db.corrupt-") {
			foundDBBackup = true
			break
		}
	}
	if !foundDBBackup {
		t.Fatalf("expected library.db.corrupt-* backup recorded in DiagnosticsSnapshot, got %v", diag.CorruptRecovered)
	}

	// Item A survived on disk AND was rebuilt into library.db.
	gotA, ok, err := b2.LibraryStore().GetItem("bilibili:video:BV1e2eRecached")
	if err != nil || !ok || gotA.Status != "complete" {
		t.Fatalf("expected BV1e2eRecached rebuilt and complete, got %+v ok=%v err=%v", gotA, ok, err)
	}
	if raw, err := os.ReadFile(mp4A); err != nil || string(raw) != "recached-e2e-video" {
		t.Fatalf("BV1e2eRecached P01.mp4 missing or modified: err=%v data=%q", err, string(raw))
	}

	// Item B stale file and empty folders cleaned up.
	if _, err := os.Stat(mp4B); !os.IsNotExist(err) {
		t.Fatalf("expected stale BV1e2eStale P01.mp4 deleted, stat err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "bilibili", "70002")); !os.IsNotExist(err) {
		t.Fatalf("expected empty author dir 70002 removed, stat err=%v", err)
	}

	// Item C uncertain files preserved untouched and record retained in ledger.
	if raw, err := os.ReadFile(mp4C); err != nil || string(raw) != "uncertain-e2e-video" {
		t.Fatalf("uncertain BV1e2eUncertain media lost: err=%v data=%q", err, string(raw))
	}
	if raw, err := os.ReadFile(manifestC); err != nil || string(raw) != "{broken-e2e-manifest" {
		t.Fatalf("uncertain BV1e2eUncertain item.json lost or renamed: err=%v data=%q", err, string(raw))
	}
	postRaw, err := os.ReadFile(ledgerPath)
	if err != nil {
		t.Fatalf("read post-recovery pending-deletes.json: %v", err)
	}
	var remaining []pendingRec
	if err := json.Unmarshal(postRaw, &remaining); err != nil {
		t.Fatalf("unmarshal post-recovery ledger: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ItemKey != "bilibili:video:BV1e2eUncertain" {
		t.Fatalf("remaining pending-deletes = %+v, want only BV1e2eUncertain", remaining)
	}
}

func TestNewBackendCorruptLibraryDBAndCorruptPendingDeletesPreservesLedger(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	if err := os.MkdirAll(loc.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	b1, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("initial NewBackend: %v", err)
	}
	cacheDir := b1.LibraryStore().CacheDir()
	_ = b1.Close()

	itemDir := filepath.Join(cacheDir, "bilibili", "70010", "videos", "BV1corruptBoth")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mp4Path := filepath.Join(itemDir, "P01.mp4")
	if err := os.WriteFile(mp4Path, []byte("keep-on-corrupt-ledger"), 0o600); err != nil {
		t.Fatal(err)
	}

	ledgerPath := filepath.Join(loc.DataDir, "pending-deletes.json")
	brokenLedger := []byte("{corrupt-pending-ledger")
	if err := os.WriteFile(ledgerPath, brokenLedger, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(loc.DataDir, "library.db"), []byte("corrupt-db"), 0o600); err != nil {
		t.Fatal(err)
	}

	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err == nil || b2 != nil {
		if b2 != nil {
			_ = b2.Close()
		}
		t.Fatalf("expected NewBackend to fail on corrupt pending-deletes.json, got err=%v", err)
	}
	if raw, rErr := os.ReadFile(ledgerPath); rErr != nil || string(raw) != string(brokenLedger) {
		t.Fatalf("corrupt pending-deletes.json was altered: err=%v raw=%q", rErr, string(raw))
	}
	if raw, rErr := os.ReadFile(mp4Path); rErr != nil || string(raw) != "keep-on-corrupt-ledger" {
		t.Fatalf("media file was touched despite corrupt ledger: err=%v raw=%q", rErr, string(raw))
	}
}
