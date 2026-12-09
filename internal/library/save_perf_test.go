package library

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/storage"
)

func openSavePerfStore(t *testing.T) (*Store, string) {
	t.Helper()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cacheDir := filepath.Join(tmp, "cache")
	store, err := OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		t.Fatal(err)
	}
	return store, cacheDir
}

func testSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestSaveItemDoesNotHoldLockDuringSHA256Verification(t *testing.T) {
	store, cacheDir := openSavePerfStore(t)

	videoDir := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1perf00001")
	if err := os.MkdirAll(videoDir, 0o700); err != nil {
		t.Fatal(err)
	}
	videoBytes := []byte("synthetic-video-payload-for-lock-free-hash")
	if err := os.WriteFile(filepath.Join(videoDir, "P01.mp4"), videoBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	liveDir := filepath.Join(cacheDir, "douyin", "2002", "lives", "live_2002_100")
	if err := os.MkdirAll(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var hashCalls atomic.Int32
	verifySHA256Hook = func(full string) {
		hashCalls.Add(1)
		enterOnce.Do(func() { close(entered) })
		<-release
	}
	t.Cleanup(func() { verifySHA256Hook = nil })

	type saveResult struct {
		meta ItemMetadata
		err  error
	}
	done := make(chan saveResult, 1)
	go func() {
		saved, err := store.SaveItem(videoDir, ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "video",
			ID:      "BV1perf00001",
			Title:   "Hash Outside Lock",
			Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "Tester"},
			Media: []MediaFile{{
				Role:   "video",
				Path:   "P01.mp4",
				Bytes:  int64(len(videoBytes)),
				SHA256: testSHA256Hex(videoBytes),
			}},
		})
		done <- saveResult{meta: saved, err: err}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for SaveItem to enter SHA-256 verification")
	}

	// While SaveItem is blocked hashing on disk, concurrent SaveRecordingCheckpoint
	// and GetItem must NOT block waiting on s.mu.
	concurrentDone := make(chan error, 1)
	go func() {
		savedLive, err := store.SaveRecordingCheckpoint(liveDir, ItemMetadata{
			Version: 1,
			Site:    "douyin",
			Kind:    "live",
			ID:      "2002:100",
			Status:  "recording",
			Title:   "Concurrent Live Checkpoint",
			Author:  ItemAuthor{Site: "douyin", UID: "2002", Name: "Streamer"},
			Live:    &LiveRecordingInfo{RoomID: 2002},
		})
		if err != nil {
			concurrentDone <- err
			return
		}
		got, ok, err := store.GetItem(savedLive.ItemKey)
		if err != nil {
			concurrentDone <- err
			return
		}
		if !ok || got.Status != "recording" {
			concurrentDone <- os.ErrInvalid
			return
		}
		concurrentDone <- nil
	}()

	select {
	case err := <-concurrentDone:
		if err != nil {
			close(release)
			t.Fatalf("concurrent SaveRecordingCheckpoint/GetItem failed: %v", err)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("SaveRecordingCheckpoint/GetItem blocked while SaveItem was hashing on disk")
	}

	close(release)
	res := <-done
	if res.err != nil {
		t.Fatalf("SaveItem failed: %v", res.err)
	}
	if res.meta.Status != "complete" || res.meta.TotalBytes != int64(len(videoBytes)) {
		t.Fatalf("SaveItem = status %q bytes %d, want complete/%d", res.meta.Status, res.meta.TotalBytes, len(videoBytes))
	}
	if hashCalls.Load() != 1 {
		t.Fatalf("hashCalls = %d, want 1", hashCalls.Load())
	}
}

func TestSaveLiveItemSkipsSHA256AndValidatesFiles(t *testing.T) {
	store, cacheDir := openSavePerfStore(t)

	var hashCalls atomic.Int32
	verifySHA256Hook = func(full string) {
		hashCalls.Add(1)
	}
	t.Cleanup(func() { verifySHA256Hook = nil })

	// Non-live items must be rejected by SaveLiveItem.
	nonLiveDir := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1notlive01")
	if _, err := store.SaveLiveItem(nonLiveDir, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "video",
		ID:      "BV1notlive01",
	}); err == nil {
		t.Fatal("SaveLiveItem accepted non-live item")
	}

	liveDir := filepath.Join(cacheDir, "douyin", "3003", "lives", "live_3003_200")
	if err := os.MkdirAll(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	segData := []byte("finalized-live-segment-bytes")
	segPath := filepath.Join(liveDir, "part-001.mp4")
	if err := os.WriteFile(segPath, segData, 0o600); err != nil {
		t.Fatal(err)
	}

	baseMeta := ItemMetadata{
		Version: 1,
		Site:    "douyin",
		Kind:    "live",
		ID:      "3003:200",
		Status:  "complete",
		Title:   "Live Recording",
		Author:  ItemAuthor{Site: "douyin", UID: "3003", Name: "Host"},
		Media: []MediaFile{{
			Role:   "live_segment",
			Path:   "part-001.mp4",
			Bytes:  int64(len(segData)),
			SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
		}},
		Live: &LiveRecordingInfo{
			RoomID: 3003,
			Segments: []LiveSegmentInfo{{
				File:   "part-001.mp4",
				Bytes:  int64(len(segData)),
				SHA256: "0000000000000000000000000000000000000000000000000000000000000000",
			}},
		},
	}

	// 1. Valid size & regular file -> complete without SHA-256 disk reread.
	saved, err := store.SaveLiveItem(liveDir, baseMeta)
	if err != nil {
		t.Fatalf("SaveLiveItem valid: %v", err)
	}
	if saved.Status != "complete" || saved.TotalBytes != int64(len(segData)) {
		t.Fatalf("SaveLiveItem valid = status %q bytes %d, want complete/%d", saved.Status, saved.TotalBytes, len(segData))
	}
	if hashCalls.Load() != 0 {
		t.Fatalf("SaveLiveItem triggered %d SHA-256 reads, want 0", hashCalls.Load())
	}

	// 2. Resized file -> missing_files without SHA-256 disk reread.
	if err := os.WriteFile(segPath, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	resized, err := store.SaveLiveItem(liveDir, baseMeta)
	if err != nil {
		t.Fatalf("SaveLiveItem resized: %v", err)
	}
	if resized.Status != "missing_files" {
		t.Fatalf("SaveLiveItem resized status = %q, want missing_files", resized.Status)
	}

	// 3. Path traversal -> missing_files.
	evilMeta := baseMeta
	evilMeta.Media = []MediaFile{{Role: "live_segment", Path: "../escape.mp4", Bytes: 5}}
	evilSaved, err := store.SaveLiveItem(liveDir, evilMeta)
	if err != nil {
		t.Fatalf("SaveLiveItem traversal: %v", err)
	}
	if evilSaved.Status != "missing_files" {
		t.Fatalf("SaveLiveItem traversal status = %q, want missing_files", evilSaved.Status)
	}

	// 4. Non-regular path (directory in place of segment file) -> missing_files.
	if err := os.Remove(segPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(segPath, 0o700); err != nil {
		t.Fatal(err)
	}
	dirSaved, err := store.SaveLiveItem(liveDir, baseMeta)
	if err != nil {
		t.Fatalf("SaveLiveItem non-regular: %v", err)
	}
	if dirSaved.Status != "missing_files" {
		t.Fatalf("SaveLiveItem non-regular status = %q, want missing_files", dirSaved.Status)
	}
	if err := os.Remove(segPath); err != nil {
		t.Fatal(err)
	}

	// 5. Missing file -> missing_files; under allowMovedFiles -> complete with preserved TotalBytes.
	missingSaved, err := store.SaveLiveItem(liveDir, baseMeta)
	if err != nil {
		t.Fatalf("SaveLiveItem missing: %v", err)
	}
	if missingSaved.Status != "missing_files" {
		t.Fatalf("SaveLiveItem missing status = %q, want missing_files", missingSaved.Status)
	}

	store.SetAllowMovedFiles(true)
	movedSaved, err := store.SaveLiveItem(liveDir, baseMeta)
	if err != nil {
		t.Fatalf("SaveLiveItem allowMoved: %v", err)
	}
	if movedSaved.Status != "complete" || movedSaved.TotalBytes != int64(len(segData)) {
		t.Fatalf("SaveLiveItem allowMoved = status %q bytes %d, want complete/%d", movedSaved.Status, movedSaved.TotalBytes, len(segData))
	}
	if hashCalls.Load() != 0 {
		t.Fatalf("SaveLiveItem triggered %d SHA-256 reads across all cases, want 0", hashCalls.Load())
	}
}

func TestSaveItemTOCTOUDriftRetriesAndRehashes(t *testing.T) {
	store, cacheDir := openSavePerfStore(t)

	t.Run("drift to valid file retries and succeeds", func(t *testing.T) {
		itemDir := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1toctou001")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		filePath := filepath.Join(itemDir, "P01.mp4")
		initial := []byte("v1-stale")
		finalData := []byte("v2-valid-replacement-content")
		if err := os.WriteFile(filePath, initial, 0o600); err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		verifySHA256Hook = func(full string) {
			if calls.Add(1) == 1 {
				_ = os.WriteFile(filePath, finalData, 0o600)
				future := time.Now().Add(2 * time.Second)
				_ = os.Chtimes(filePath, future, future)
			}
		}
		t.Cleanup(func() { verifySHA256Hook = nil })

		saved, err := store.SaveItem(itemDir, ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "video",
			ID:      "BV1toctou001",
			Title:   "TOCTOU Retry Valid",
			Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "Tester"},
			Media: []MediaFile{{
				Role:   "video",
				Path:   "P01.mp4",
				SHA256: testSHA256Hex(finalData),
			}},
		})
		if err != nil {
			t.Fatalf("SaveItem: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("hash attempts = %d, want 2 (initial + TOCTOU retry)", calls.Load())
		}
		if saved.Status != "complete" || saved.TotalBytes != int64(len(finalData)) {
			t.Fatalf("saved = status %q bytes %d, want complete/%d", saved.Status, saved.TotalBytes, len(finalData))
		}
	})

	t.Run("drift to corrupt file retries and marks missing_files", func(t *testing.T) {
		itemDir := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1toctou002")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		filePath := filepath.Join(itemDir, "P01.mp4")
		goodData := []byte("v1-good-content")
		corruptData := []byte("v2-corrupt-content-changed")
		if err := os.WriteFile(filePath, goodData, 0o600); err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		verifySHA256Hook = func(full string) {
			if calls.Add(1) == 1 {
				_ = os.WriteFile(filePath, corruptData, 0o600)
				future := time.Now().Add(2 * time.Second)
				_ = os.Chtimes(filePath, future, future)
			}
		}
		t.Cleanup(func() { verifySHA256Hook = nil })

		saved, err := store.SaveItem(itemDir, ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "video",
			ID:      "BV1toctou002",
			Title:   "TOCTOU Retry Corrupt",
			Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "Tester"},
			Media: []MediaFile{{
				Role:   "video",
				Path:   "P01.mp4",
				SHA256: testSHA256Hex(goodData),
			}},
		})
		if err != nil {
			t.Fatalf("SaveItem: %v", err)
		}
		if calls.Load() != 2 {
			t.Fatalf("hash attempts = %d, want 2 (initial + TOCTOU retry)", calls.Load())
		}
		if saved.Status != "missing_files" {
			t.Fatalf("saved status = %q, want missing_files", saved.Status)
		}
	})

	t.Run("stable hash mismatch marks missing_files without retry", func(t *testing.T) {
		itemDir := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1toctou003")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		filePath := filepath.Join(itemDir, "P01.mp4")
		data := []byte("stable-mismatch-content")
		if err := os.WriteFile(filePath, data, 0o600); err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		verifySHA256Hook = func(full string) {
			calls.Add(1)
		}
		t.Cleanup(func() { verifySHA256Hook = nil })

		saved, err := store.SaveItem(itemDir, ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "video",
			ID:      "BV1toctou003",
			Title:   "Stable Mismatch",
			Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "Tester"},
			Media: []MediaFile{{
				Role:   "video",
				Path:   "P01.mp4",
				SHA256: testSHA256Hex([]byte("different-expected-content")),
			}},
		})
		if err != nil {
			t.Fatalf("SaveItem: %v", err)
		}
		if calls.Load() != 1 {
			t.Fatalf("hash attempts = %d, want 1", calls.Load())
		}
		if saved.Status != "missing_files" {
			t.Fatalf("saved status = %q, want missing_files", saved.Status)
		}
	})
}

func TestSaveItemDecoupledAcrossDifferentItemDirs(t *testing.T) {
	store, cacheDir := openSavePerfStore(t)

	dirA := filepath.Join(cacheDir, "bilibili", "1001", "lives", "live_1001_a")
	dirB := filepath.Join(cacheDir, "douyin", "2002", "lives", "live_2002_b")
	if err := os.MkdirAll(dirA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o700); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	writeItemJSONHookMu.Lock()
	writeItemJSONHook = func(itemJSONPath string) {
		if filepath.Clean(filepath.Dir(itemJSONPath)) == filepath.Clean(dirA) {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
	}
	writeItemJSONHookMu.Unlock()
	t.Cleanup(func() {
		writeItemJSONHookMu.Lock()
		writeItemJSONHook = nil
		writeItemJSONHookMu.Unlock()
	})

	saveADone := make(chan error, 1)
	go func() {
		_, err := store.SaveLiveItem(dirA, ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "live",
			ID:      "1001:a",
			Status:  "recording",
			Title:   "Room A Slow Disk",
			Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "HostA"},
			Live:    &LiveRecordingInfo{RoomID: 1001},
		})
		saveADone <- err
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for SaveLiveItem(dirA) to enter WriteJSONAtomic")
	}

	// While dirA is blocked inside WriteJSONAtomic (f.Sync on slow HDD),
	// SaveRecordingCheckpoint(dirB), GetItem, and GetItemMetaOnly must not stall!
	concurrentDone := make(chan error, 1)
	go func() {
		savedB, err := store.SaveRecordingCheckpoint(dirB, ItemMetadata{
			Version: 1,
			Site:    "douyin",
			Kind:    "live",
			ID:      "2002:b",
			Status:  "recording",
			Title:   "Room B Concurrent",
			Author:  ItemAuthor{Site: "douyin", UID: "2002", Name: "HostB"},
			Live:    &LiveRecordingInfo{RoomID: 2002},
		})
		if err != nil {
			concurrentDone <- err
			return
		}
		if got, ok, err := store.GetItem(savedB.ItemKey); err != nil || !ok || got.Title != "Room B Concurrent" {
			concurrentDone <- os.ErrInvalid
			return
		}
		if gotMeta, ok, err := store.GetItemMetaOnly(savedB.ItemKey); err != nil || !ok || gotMeta.Status != "recording" {
			concurrentDone <- os.ErrInvalid
			return
		}
		concurrentDone <- nil
	}()

	select {
	case err := <-concurrentDone:
		if err != nil {
			close(release)
			t.Fatalf("concurrent dirB save/read failed while dirA blocked in WriteJSONAtomic: %v", err)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("concurrent SaveRecordingCheckpoint/GetItem blocked on global Store.mu while dirA was in WriteJSONAtomic")
	}

	close(release)
	if err := <-saveADone; err != nil {
		t.Fatalf("SaveLiveItem(dirA): %v", err)
	}
	if _, ok, err := store.GetItem("bilibili:live:1001:a"); err != nil || !ok {
		t.Fatalf("expected dirA item indexed after release: ok=%v err=%v", ok, err)
	}
}

func TestSaveItemAndDeleteSameItemDirSerializeAndInvokeOnDeleted(t *testing.T) {
	store, cacheDir := openSavePerfStore(t)

	dirA := filepath.Join(cacheDir, "bilibili", "1001", "lives", "live_1001_race")
	if err := os.MkdirAll(dirA, 0o700); err != nil {
		t.Fatal(err)
	}
	initial, err := store.SaveLiveItem(dirA, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "live",
		ID:      "1001:race",
		Status:  "complete",
		Title:   "Live Delete Race",
		Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "HostRace"},
		Live:    &LiveRecordingInfo{RoomID: 1001},
	})
	if err != nil {
		t.Fatalf("initial SaveLiveItem: %v", err)
	}

	var deletedMu sync.Mutex
	var deletedCalls []struct {
		key         string
		deleteFiles bool
	}
	store.OnDeleted(func(meta ItemMetadata, deleteFiles bool) {
		deletedMu.Lock()
		deletedCalls = append(deletedCalls, struct {
			key         string
			deleteFiles bool
		}{key: meta.ItemKey, deleteFiles: deleteFiles})
		deletedMu.Unlock()
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	writeItemJSONHookMu.Lock()
	writeItemJSONHook = func(itemJSONPath string) {
		if filepath.Clean(filepath.Dir(itemJSONPath)) == filepath.Clean(dirA) {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
	}
	writeItemJSONHookMu.Unlock()
	t.Cleanup(func() {
		writeItemJSONHookMu.Lock()
		writeItemJSONHook = nil
		writeItemJSONHookMu.Unlock()
	})

	saveDone := make(chan error, 1)
	go func() {
		_, err := store.SaveLiveItem(dirA, ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "live",
			ID:      "1001:race",
			Status:  "complete",
			Title:   "Live Delete Race Updated",
			Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "HostRace"},
			Live:    &LiveRecordingInfo{RoomID: 1001},
		})
		saveDone <- err
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for SaveLiveItem to enter WriteJSONAtomic")
	}

	delDone := make(chan error, 1)
	go func() {
		delDone <- store.DeleteItem(initial.ItemKey, true)
	}()

	// Give Delete a moment to block on dirA's per-itemDir lock, then release SaveLiveItem.
	time.Sleep(40 * time.Millisecond)
	close(release)

	if err := <-saveDone; err != nil {
		t.Fatalf("SaveLiveItem: %v", err)
	}
	if err := <-delDone; err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, ok, err := store.GetItem(initial.ItemKey); err != nil || ok {
		t.Fatalf("expected item deleted without resurrection, got ok=%v err=%v", ok, err)
	}
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatalf("expected dirA removed on disk, stat err=%v", err)
	}
	deletedMu.Lock()
	defer deletedMu.Unlock()
	if len(deletedCalls) != 1 || deletedCalls[0].key != initial.ItemKey || !deletedCalls[0].deleteFiles {
		t.Fatalf("unexpected OnDeleted calls: %+v", deletedCalls)
	}
}

func TestSaveLiveItemAndRepairPlaceholderAuthorSerializeWithoutClobberingDisk(t *testing.T) {
	store, cacheDir := openSavePerfStore(t)

	dirA := filepath.Join(cacheDir, "bilibili", "1001", "lives", "live_1001_repair_race")
	if err := os.MkdirAll(dirA, 0o700); err != nil {
		t.Fatal(err)
	}
	part1 := []byte("part-001-bytes")
	part2 := []byte("part-002-newly-saved-bytes")
	if err := os.WriteFile(filepath.Join(dirA, "part-001.mp4"), part1, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirA, "part-002.mp4"), part2, 0o600); err != nil {
		t.Fatal(err)
	}

	initial, err := store.SaveLiveItem(dirA, ItemMetadata{
		Version: 1,
		Site:    "bilibili",
		Kind:    "live",
		ID:      "1001:repair",
		Status:  "complete",
		Title:   "Author Repair Race",
		Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UID 1001"},
		Media:   []MediaFile{{Role: "video", Path: "part-001.mp4", Bytes: int64(len(part1))}},
		Live:    &LiveRecordingInfo{RoomID: 1001},
	})
	if err != nil {
		t.Fatalf("initial SaveLiveItem: %v", err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	writeItemJSONHookMu.Lock()
	writeItemJSONHook = func(itemJSONPath string) {
		if filepath.Clean(filepath.Dir(itemJSONPath)) == filepath.Clean(dirA) {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
	}
	writeItemJSONHookMu.Unlock()
	t.Cleanup(func() {
		writeItemJSONHookMu.Lock()
		writeItemJSONHook = nil
		writeItemJSONHookMu.Unlock()
	})

	// Goroutine 1: SaveLiveItem adds part-002.mp4 and stalls right before WriteJSONAtomic.
	saveDone := make(chan error, 1)
	go func() {
		_, err := store.SaveLiveItem(dirA, ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "live",
			ID:      "1001:repair",
			Status:  "complete",
			Title:   "Author Repair Race",
			Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UID 1001"},
			Media: []MediaFile{
				{Role: "video", Path: "part-001.mp4", Bytes: int64(len(part1))},
				{Role: "video", Path: "part-002.mp4", Bytes: int64(len(part2))},
			},
			Live: &LiveRecordingInfo{RoomID: 1001},
		})
		saveDone <- err
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for SaveLiveItem to enter WriteJSONAtomic")
	}

	// Goroutine 2: RepairPlaceholderAuthorNames runs concurrently on the SAME itemDir.
	// It must wait on lockItemDir(dirA) until SaveLiveItem finishes writing part-002.mp4.
	repairDone := make(chan error, 1)
	go func() {
		_, err := store.RepairPlaceholderAuthorNames(func(siteID string, mid int64, authorUID string) (string, string) {
			if siteID == "bilibili" && mid == 1001 {
				return "ResolvedStreamer", ""
			}
			return "", ""
		})
		repairDone <- err
	}()

	select {
	case err := <-repairDone:
		close(release)
		t.Fatalf("RepairPlaceholderAuthorNames finished while SaveLiveItem still held lockItemDir (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	if err := <-saveDone; err != nil {
		t.Fatalf("SaveLiveItem: %v", err)
	}
	if err := <-repairDone; err != nil {
		t.Fatalf("RepairPlaceholderAuthorNames: %v", err)
	}

	// Verify BOTH on-disk item.json AND SQLite preserve BOTH part-002.mp4 AND ResolvedStreamer!
	got, ok, err := store.GetItem(initial.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if got.Author.Name != "ResolvedStreamer" || len(got.Media) != 2 || got.Media[1].Path != "part-002.mp4" {
		t.Fatalf("SQLite item lost fields after concurrent save+repair: author=%q media=%+v", got.Author.Name, got.Media)
	}
	rawDisk, err := os.ReadFile(filepath.Join(dirA, "item.json"))
	if err != nil {
		t.Fatalf("read disk item.json: %v", err)
	}
	diskMeta, err := ParseItemMetadata(rawDisk)
	if err != nil {
		t.Fatalf("ParseItemMetadata: %v", err)
	}
	if diskMeta.Author.Name != "ResolvedStreamer" || len(diskMeta.Media) != 2 || diskMeta.Media[1].Path != "part-002.mp4" {
		t.Fatalf("disk item.json clobbered after concurrent save+repair: author=%q media=%+v", diskMeta.Author.Name, diskMeta.Media)
	}
}

func TestRepairPlaceholderAuthorDoesNotBlockOtherItemDirsAndFiresOnSaved(t *testing.T) {
	store, cacheDir := openSavePerfStore(t)

	dirA := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1repNonBlk1")
	dirB := filepath.Join(cacheDir, "douyin", "2002", "lives", "live_2002_rep")
	if err := os.MkdirAll(dirA, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o700); err != nil {
		t.Fatal(err)
	}
	vidData := []byte("synthetic-video-payload-author-repair")
	if err := os.WriteFile(filepath.Join(dirA, "P01.mp4"), vidData, 0o600); err != nil {
		t.Fatal(err)
	}

	itemA, err := store.SaveItem(dirA, ItemMetadata{
		Version:          1,
		Site:             "bilibili",
		Kind:             "video",
		ID:               "BV1repNonBlk1",
		Status:           "complete",
		Title:            "Author Repair Non-Blocking",
		UpgradeAvailable: true,
		UpgradeHint:      "有更高画质",
		Author:           ItemAuthor{Site: "bilibili", Mid: 1001, Name: "UID 1001"},
		Media:            []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(vidData))}},
	})
	if err != nil {
		t.Fatalf("seed itemA: %v", err)
	}

	var savedMu sync.Mutex
	var savedNames []string
	var callbackDeadlockFree atomic.Bool
	store.OnSaved(func(meta ItemMetadata) {
		if meta.ItemKey == itemA.ItemKey {
			// Verify OnSaved runs outside BOTH s.mu and entry.mu by reading back from Store.
			got, ok, gErr := store.GetItemMetaOnly(meta.ItemKey)
			if gErr == nil && ok && !store.isItemDirLocked(meta.ItemDir) && got.Author.Name == meta.Author.Name {
				callbackDeadlockFree.Store(true)
			}
			savedMu.Lock()
			savedNames = append(savedNames, meta.Author.Name)
			savedMu.Unlock()
		}
	})

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	unlockRelease := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unlockRelease)

	writeItemJSONHookMu.Lock()
	writeItemJSONHook = func(itemJSONPath string) {
		if filepath.Clean(filepath.Dir(itemJSONPath)) == filepath.Clean(dirA) {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
	}
	writeItemJSONHookMu.Unlock()
	t.Cleanup(func() {
		writeItemJSONHookMu.Lock()
		writeItemJSONHook = nil
		writeItemJSONHookMu.Unlock()
	})

	type repairRes struct {
		count int
		err   error
	}
	repairDone := make(chan repairRes, 1)
	go func() {
		n, rErr := store.RepairPlaceholderAuthorNames(func(siteID string, mid int64, _ string) (string, string) {
			if siteID == "bilibili" && mid == 1001 {
				return "ResolvedAuthorNonBlock", "https://i0.hdslb.com/bfs/face/resolved.jpg"
			}
			return "", ""
		})
		repairDone <- repairRes{count: n, err: rErr}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		unlockRelease()
		t.Fatal("timed out waiting for RepairPlaceholderAuthorNames to enter WriteJSONAtomic")
	}

	// While author_repair is stalled in WriteJSONAtomic on dirA, GetItem and
	// SaveLiveItem on dirB must complete immediately without blocking on Store.mu.
	concurrentDone := make(chan error, 1)
	go func() {
		if _, ok, gErr := store.GetItem(itemA.ItemKey); gErr != nil || !ok {
			concurrentDone <- os.ErrInvalid
			return
		}
		savedB, sErr := store.SaveLiveItem(dirB, ItemMetadata{
			Version: 1,
			Site:    "douyin",
			Kind:    "live",
			ID:      "2002:rep",
			Status:  "recording",
			Title:   "Concurrent Live During Repair",
			Author:  ItemAuthor{Site: "douyin", UID: "2002", Name: "LiveHostB"},
			Live:    &LiveRecordingInfo{RoomID: 2002},
		})
		if sErr != nil {
			concurrentDone <- sErr
			return
		}
		if gotB, ok, gErr := store.GetItem(savedB.ItemKey); gErr != nil || !ok || gotB.Title != "Concurrent Live During Repair" {
			concurrentDone <- os.ErrInvalid
			return
		}
		concurrentDone <- nil
	}()

	select {
	case cErr := <-concurrentDone:
		if cErr != nil {
			unlockRelease()
			t.Fatalf("concurrent GetItem/SaveLiveItem failed during author_repair disk write: %v", cErr)
		}
	case <-time.After(2 * time.Second):
		unlockRelease()
		t.Fatal("GetItem/SaveLiveItem blocked on global Store.mu while author_repair was in WriteJSONAtomic")
	}

	unlockRelease()
	res := <-repairDone
	if res.err != nil || res.count != 1 {
		t.Fatalf("RepairPlaceholderAuthorNames = (%d, %v), want (1, nil)", res.count, res.err)
	}

	gotA, ok, err := store.GetItemMetaOnly(itemA.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItemMetaOnly(itemA): ok=%v err=%v", ok, err)
	}
	if gotA.Author.Name != "ResolvedAuthorNonBlock" || !gotA.UpgradeAvailable || gotA.UpgradeHint != "有更高画质" || gotA.TotalBytes != int64(len(vidData)) {
		t.Fatalf("repaired itemA metadata/runtime fields mismatch: %+v", gotA)
	}
	rawDisk, err := os.ReadFile(filepath.Join(dirA, "item.json"))
	if err != nil {
		t.Fatalf("read disk item.json: %v", err)
	}
	diskMeta, err := ParseItemMetadata(rawDisk)
	if err != nil || diskMeta.Author.Name != "ResolvedAuthorNonBlock" {
		t.Fatalf("disk item.json author mismatch: err=%v author=%q", err, diskMeta.Author.Name)
	}
	savedMu.Lock()
	defer savedMu.Unlock()
	if len(savedNames) != 1 || savedNames[0] != "ResolvedAuthorNonBlock" {
		t.Fatalf("OnSaved calls for itemA = %v, want [ResolvedAuthorNonBlock]", savedNames)
	}
	if !callbackDeadlockFree.Load() {
		t.Fatal("OnSaved callback did not observe unlocked Store and itemDir")
	}
}

func TestRebuildIndexDiskWriteDoesNotBlockOtherItemDirs(t *testing.T) {
	for _, tc := range []struct {
		name      string
		checkHash bool
	}{
		{name: "RefreshIndex", checkHash: false},
		{name: "RebuildIndex", checkHash: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, cacheDir := openSavePerfStore(t)

			dirA := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1rebNonBlk1")
			dirB := filepath.Join(cacheDir, "douyin", "2002", "lives", "live_2002_reb")
			if err := os.MkdirAll(dirA, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dirB, 0o700); err != nil {
				t.Fatal(err)
			}
			vidData := []byte("synthetic-video-payload-rebuild")
			if err := os.WriteFile(filepath.Join(dirA, "P01.mp4"), vidData, 0o600); err != nil {
				t.Fatal(err)
			}
			itemA, err := store.SaveItem(dirA, ItemMetadata{
				Version: 1,
				Site:    "bilibili",
				Kind:    "video",
				ID:      "BV1rebNonBlk1",
				Status:  "complete",
				Title:   "Rebuild Non-Blocking Target",
				Author:  ItemAuthor{Site: "bilibili", Mid: 1001, Name: "AuthorA"},
				Media: []MediaFile{{
					Role:   "video",
					Path:   "P01.mp4",
					Bytes:  int64(len(vidData)),
					SHA256: testSHA256Hex(vidData),
				}},
			})
			if err != nil {
				t.Fatalf("seed itemA: %v", err)
			}
			// Remove P01.mp4 so rebuild/refresh must rewrite dirA/item.json (diskWriteNeeded=true).
			if err := os.Remove(filepath.Join(dirA, "P01.mp4")); err != nil {
				t.Fatal(err)
			}

			entered := make(chan struct{})
			release := make(chan struct{})
			var enterOnce, releaseOnce sync.Once
			unlockRelease := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(unlockRelease)

			writeItemJSONHookMu.Lock()
			writeItemJSONHook = func(itemJSONPath string) {
				if filepath.Clean(filepath.Dir(itemJSONPath)) == filepath.Clean(dirA) {
					enterOnce.Do(func() { close(entered) })
					<-release
				}
			}
			writeItemJSONHookMu.Unlock()
			t.Cleanup(func() {
				writeItemJSONHookMu.Lock()
				writeItemJSONHook = nil
				writeItemJSONHookMu.Unlock()
			})

			type rebuildRes struct {
				rep RebuildReport
				err error
			}
			rebDone := make(chan rebuildRes, 1)
			go func() {
				var rep RebuildReport
				var rErr error
				if tc.checkHash {
					rep, rErr = store.RebuildIndex()
				} else {
					rep, rErr = store.RefreshIndex()
				}
				rebDone <- rebuildRes{rep: rep, err: rErr}
			}()

			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				unlockRelease()
				t.Fatalf("timed out waiting for %s to enter WriteJSONAtomic", tc.name)
			}

			// While rebuild/refresh is stalled inside WriteJSONAtomic for dirA,
			// GetItem and SaveLiveItem on dirB must complete without blocking on Store.mu.
			concurrentDone := make(chan error, 1)
			go func() {
				if _, ok, gErr := store.GetItemMetaOnly(itemA.ItemKey); gErr != nil || !ok {
					concurrentDone <- os.ErrInvalid
					return
				}
				savedB, sErr := store.SaveLiveItem(dirB, ItemMetadata{
					Version: 1,
					Site:    "douyin",
					Kind:    "live",
					ID:      "2002:reb",
					Status:  "recording",
					Title:   "Concurrent Live During Rebuild",
					Author:  ItemAuthor{Site: "douyin", UID: "2002", Name: "LiveHostB"},
					Live:    &LiveRecordingInfo{RoomID: 2002},
				})
				if sErr != nil {
					concurrentDone <- sErr
					return
				}
				if gotB, ok, gErr := store.GetItem(savedB.ItemKey); gErr != nil || !ok || gotB.Title != "Concurrent Live During Rebuild" {
					concurrentDone <- os.ErrInvalid
					return
				}
				concurrentDone <- nil
			}()

			select {
			case cErr := <-concurrentDone:
				if cErr != nil {
					unlockRelease()
					t.Fatalf("concurrent GetItem/SaveLiveItem failed during %s disk write: %v", tc.name, cErr)
				}
			case <-time.After(2 * time.Second):
				unlockRelease()
				t.Fatalf("GetItem/SaveLiveItem blocked on global Store.mu while %s was in WriteJSONAtomic", tc.name)
			}

			unlockRelease()
			res := <-rebDone
			if res.err != nil {
				t.Fatalf("%s failed: %v", tc.name, res.err)
			}
			if res.rep.MissingFiles != 1 || len(res.rep.NewlyMissing) != 1 || res.rep.NewlyMissing[0].ItemKey != itemA.ItemKey {
				t.Fatalf("%s report = %+v, want MissingFiles=1 NewlyMissing=[%s]", tc.name, res.rep, itemA.ItemKey)
			}

			gotA, ok, err := store.GetItemMetaOnly(itemA.ItemKey)
			if err != nil || !ok || gotA.Status != "missing_files" {
				t.Fatalf("SQLite itemA after %s: status=%q ok=%v err=%v", tc.name, gotA.Status, ok, err)
			}
			rawDisk, err := os.ReadFile(filepath.Join(dirA, "item.json"))
			if err != nil {
				t.Fatalf("read disk item.json: %v", err)
			}
			if diskA, pErr := ParseItemMetadata(rawDisk); pErr != nil || diskA.Status != "missing_files" {
				t.Fatalf("disk itemA after %s: status=%q err=%v", tc.name, diskA.Status, pErr)
			}
			if gotB, ok, err := store.GetItemMetaOnly("douyin:live:2002:reb"); err != nil || !ok || gotB.Title != "Concurrent Live During Rebuild" {
				t.Fatalf("concurrent live itemB lost after %s: got=%+v ok=%v err=%v", tc.name, gotB, ok, err)
			}
		})
	}
}
