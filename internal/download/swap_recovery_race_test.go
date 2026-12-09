package download

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/storage"
)

func makeSyntheticJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((int(c.R) + x*3) & 0xff),
				G: uint8((int(c.G) + y*5) & 0xff),
				B: c.B,
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func writeSwapTestFile(t *testing.T, fullPath string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		t.Fatalf("MkdirAll(%s): %v", fullPath, err)
	}
	if err := os.WriteFile(fullPath, data, 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", fullPath, err)
	}
}

func setupTwoImageBilibiliDynamicItem(t *testing.T, libStore *library.Store, dynID string, v1Img1, v1Img2 []byte) (string, library.ItemMetadata) {
	t.Helper()
	itemDir := filepath.Join(libStore.LibraryRoots()[0], "bilibili", "1001", "dynamics", dynID)
	writeSwapTestFile(t, filepath.Join(itemDir, "images", "01.jpg"), v1Img1)
	writeSwapTestFile(t, filepath.Join(itemDir, "images", "02.jpg"), v1Img2)

	meta := library.ItemMetadata{
		Version:  1,
		Site:     "bilibili",
		Kind:     "dynamic",
		ID:       dynID,
		Status:   "complete",
		Title:    "Two-image dynamic V1",
		Text:     "V1 body text",
		PubTs:    1700000100,
		CachedAt: "2026-12-01T00:00:00Z",
		Author:   library.ItemAuthor{Mid: 1001, UID: "1001", Name: "Creator1001"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(v1Img1)), SHA256: sha256HexBytes(v1Img1), Width: 32, Height: 32},
			{Role: "image", Path: "images/02.jpg", Bytes: int64(len(v1Img2)), SHA256: sha256HexBytes(v1Img2), Width: 32, Height: 32},
		},
	}
	saved, err := libStore.SaveItem(itemDir, meta)
	if err != nil {
		t.Fatalf("SaveItem V1: %v", err)
	}
	return itemDir, saved
}

func stageTwoImageV2(t *testing.T, itemDir string, v1Meta library.ItemMetadata, v2Img1, v2Img2 []byte) (string, library.ItemMetadata) {
	t.Helper()
	stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"test291")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatalf("MkdirAll stageDir: %v", err)
	}
	p1, err := stagedFullPath(stageDir, "images/01.jpg")
	if err != nil {
		t.Fatalf("stagedFullPath 01: %v", err)
	}
	p2, err := stagedFullPath(stageDir, "images/02.jpg")
	if err != nil {
		t.Fatalf("stagedFullPath 02: %v", err)
	}
	writeSwapTestFile(t, p1, v2Img1)
	writeSwapTestFile(t, p2, v2Img2)

	v2Meta := v1Meta
	v2Meta.Title = "Two-image dynamic V2"
	v2Meta.Text = "V2 body text"
	v2Meta.Media = []library.MediaFile{
		{Role: "image", Path: "images/01.jpg", Bytes: int64(len(v2Img1)), SHA256: sha256HexBytes(v2Img1), Width: 48, Height: 48},
		{Role: "image", Path: "images/02.jpg", Bytes: int64(len(v2Img2)), SHA256: sha256HexBytes(v2Img2), Width: 48, Height: 48},
	}
	return stageDir, v2Meta
}

func assertDiskMatchesEitherV1OrV2AndManifest(t *testing.T, itemDir string, libStore *library.Store, key string, v1Img1, v1Img2, v2Img1, v2Img2 []byte) {
	t.Helper()
	rawManifest, err := os.ReadFile(filepath.Join(itemDir, "item.json"))
	if err != nil {
		t.Fatalf("read item.json: %v", err)
	}
	diskMeta, err := library.ParseItemMetadata(rawManifest)
	if err != nil {
		t.Fatalf("ParseItemMetadata: %v", err)
	}
	got1, err1 := os.ReadFile(filepath.Join(itemDir, "images", "01.jpg"))
	got2, err2 := os.ReadFile(filepath.Join(itemDir, "images", "02.jpg"))
	if err1 != nil || err2 != nil {
		t.Fatalf("expected both images/01.jpg and images/02.jpg to exist intact on disk; err1=%v err2=%v", err1, err2)
	}
	isV1 := bytes.Equal(got1, v1Img1) && bytes.Equal(got2, v1Img2)
	isV2 := bytes.Equal(got1, v2Img1) && bytes.Equal(got2, v2Img2)
	if !isV1 && !isV2 {
		t.Fatalf("disk files match neither V1 nor V2 (got1=%s got2=%s; v1=%s/%s v2=%s/%s)",
			sha256HexBytes(got1), sha256HexBytes(got2),
			sha256HexBytes(v1Img1), sha256HexBytes(v1Img2),
			sha256HexBytes(v2Img1), sha256HexBytes(v2Img2))
	}
	for _, mf := range diskMeta.Media {
		full, err := library.ResolveItemPath(itemDir, mf.Path)
		if err != nil {
			t.Fatalf("ResolveItemPath(%s): %v", mf.Path, err)
		}
		data, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("manifest file %s missing from disk: %v", mf.Path, err)
		}
		if int64(len(data)) != mf.Bytes || !strings.EqualFold(sha256HexBytes(data), mf.SHA256) {
			t.Fatalf("manifest mismatch for %s: disk=(%d,%s) manifest=(%d,%s)",
				mf.Path, len(data), sha256HexBytes(data), mf.Bytes, mf.SHA256)
		}
	}
	gotMeta, ok, err := libStore.GetItem(key)
	if err != nil || !ok {
		t.Fatalf("GetItem(%s) failed: ok=%v err=%v", key, ok, err)
	}
	if gotMeta.Status != "complete" {
		t.Fatalf("expected item status complete, got %q", gotMeta.Status)
	}
}

// TestSwapConcurrentReadDuringPlaceV2 reproduces issue #291: calling libStore.GetItem
// during the 2nd file's place_v2 phase in commitStagedItemSwap must NEVER delete V1 or V2 files.
func TestSwapConcurrentReadDuringPlaceV2(t *testing.T) {
	mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)

	v1Img1 := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 200, G: 20, B: 20, A: 255})
	v1Img2 := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 20, G: 200, B: 20, A: 255})
	v2Img1 := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 20, G: 20, B: 220, A: 255})
	v2Img2 := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 220, G: 220, B: 20, A: 255})

	itemDir, v1Meta := setupTwoImageBilibiliDynamicItem(t, libStore, "910001", v1Img1, v1Img2)
	stageDir, v2Meta := stageTwoImageV2(t, itemDir, v1Meta, v2Img1, v2Img2)

	triggered := false
	testSwapHook = func(step, src, dst string) error {
		if step == "place_v2" && strings.HasSuffix(filepath.ToSlash(dst), "/images/02.jpg") && !triggered {
			triggered = true
			// Simulate concurrent UI read while V1 is in .trace-prev-* and images/01.jpg (V2) is already placed.
			_, _, _ = libStore.GetItem(v1Meta.ItemKey)
		}
		return nil
	}
	t.Cleanup(func() { testSwapHook = nil })

	_, swapErr := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, ConflictResolveUseRemote, false)
	testSwapHook = nil

	if !triggered {
		t.Fatal("testSwapHook did not fire on place_v2 for images/02.jpg")
	}
	if swapErr != nil {
		t.Errorf("commitStagedItemSwap failed under concurrent GetItem: %v", swapErr)
	}
	assertDiskMatchesEitherV1OrV2AndManifest(t, itemDir, libStore, v1Meta.ItemKey, v1Img1, v1Img2, v2Img1, v2Img2)
}

// TestSwapConcurrentReadsAllPhases verifies GetItem and ListItems during backup_v1,
// place_v2, and save_manifest on commitStagedItemSwap leave either V1 or V2 intact,
// manifest consistent with disk, and zero files deleted.
func TestSwapConcurrentReadsAllPhases(t *testing.T) {
	phases := []struct {
		name     string
		step     string
		suffix   string
		readList bool
		failHook bool
	}{
		{name: "backup_v1_GetItem", step: "backup_v1", suffix: "/images/02.jpg", readList: false},
		{name: "backup_v1_ListItems", step: "backup_v1", suffix: "/images/02.jpg", readList: true},
		{name: "place_v2_ListItems", step: "place_v2", suffix: "/images/02.jpg", readList: true},
		{name: "save_manifest_GetItem", step: "save_manifest", suffix: "/item.json", readList: false},
		{name: "save_manifest_ListItems", step: "save_manifest", suffix: "/item.json", readList: true},
		{name: "place_v2_GetItem_and_rollback", step: "place_v2", suffix: "/images/02.jpg", readList: false, failHook: true},
		{name: "save_manifest_GetItem_and_rollback", step: "save_manifest", suffix: "/item.json", readList: false, failHook: true},
	}

	for idx, tc := range phases {
		t.Run(tc.name, func(t *testing.T) {
			mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
			v1Img1 := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: uint8(10 + idx*20), G: 40, B: 60, A: 255})
			v1Img2 := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 60, G: uint8(10 + idx*20), B: 40, A: 255})
			v2Img1 := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 40, G: 60, B: uint8(10 + idx*20), A: 255})
			v2Img2 := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 180, G: 120, B: uint8(20 + idx*15), A: 255})

			dynID := fmt.Sprintf("91010%d", idx)
			itemDir, v1Meta := setupTwoImageBilibiliDynamicItem(t, libStore, dynID, v1Img1, v1Img2)
			stageDir, v2Meta := stageTwoImageV2(t, itemDir, v1Meta, v2Img1, v2Img2)

			triggered := false
			testSwapHook = func(step, src, dst string) error {
				target := dst
				if step == "backup_v1" {
					target = src
				}
				if step == tc.step && strings.HasSuffix(filepath.ToSlash(target), tc.suffix) && !triggered {
					triggered = true
					if tc.readList {
						_, _ = libStore.ListItems(library.FeedFilter{Site: "bilibili"})
					} else {
						_, _, _ = libStore.GetItem(v1Meta.ItemKey)
					}
					if tc.failHook {
						return fmt.Errorf("injected swap failure at %s", step)
					}
				}
				return nil
			}
			t.Cleanup(func() { testSwapHook = nil })

			_, swapErr := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, ConflictResolveUseRemote, false)
			testSwapHook = nil

			if !triggered {
				t.Fatalf("testSwapHook did not fire for %s", tc.name)
			}
			if tc.failHook && swapErr == nil {
				t.Fatalf("expected error from injected hook failure")
			}
			if !tc.failHook && swapErr != nil {
				t.Fatalf("unexpected swap error: %v", swapErr)
			}
			assertDiskMatchesEitherV1OrV2AndManifest(t, itemDir, libStore, v1Meta.ItemKey, v1Img1, v1Img2, v2Img1, v2Img2)
		})
	}
}

// TestSwapVerifiedFileInPlaceConcurrentReads tests swapVerifiedFileInPlace (Bilibili
// in-place part swap) against concurrent GetItem/ListItems at backup_v1, place_v2,
// and save_manifest, plus restoreOld SHA-256 identity guard.
func TestSwapVerifiedFileInPlaceConcurrentReads(t *testing.T) {
	cases := []struct {
		name     string
		step     string
		readList bool
		failHook bool
	}{
		{name: "backup_v1_GetItem", step: "backup_v1", readList: false},
		{name: "place_v2_GetItem", step: "place_v2", readList: false},
		{name: "place_v2_ListItems", step: "place_v2", readList: true},
		{name: "place_v2_GetItem_fail", step: "place_v2", readList: false, failHook: true},
		{name: "save_manifest_GetItem_fail", step: "save_manifest", readList: false, failHook: true},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
			v1Bytes := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 150, G: uint8(30 + idx*20), B: 50, A: 255})
			v2Bytes := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 50, G: 150, B: uint8(30 + idx*20), A: 255})

			dynID := fmt.Sprintf("91020%d", idx)
			itemDir := filepath.Join(libStore.LibraryRoots()[0], "bilibili", "1001", "dynamics", dynID)
			writeSwapTestFile(t, filepath.Join(itemDir, "images", "01.jpg"), v1Bytes)
			v1Meta := library.ItemMetadata{
				Version:  1,
				Site:     "bilibili",
				Kind:     "dynamic",
				ID:       dynID,
				Status:   "complete",
				Title:    "In-place swap item",
				PubTs:    1700000200,
				CachedAt: "2026-12-01T00:00:00Z",
				Author:   library.ItemAuthor{Mid: 1001, UID: "1001", Name: "Creator1001"},
				Media: []library.MediaFile{
					{Role: "image", Path: "images/01.jpg", Bytes: int64(len(v1Bytes)), SHA256: sha256HexBytes(v1Bytes), Width: 32, Height: 32},
				},
			}
			savedV1, err := libStore.SaveItem(itemDir, v1Meta)
			if err != nil {
				t.Fatalf("SaveItem: %v", err)
			}

			stagedReady := filepath.Join(itemDir, "images", "01.jpg.part")
			writeSwapTestFile(t, stagedReady, v2Bytes)

			triggered := false
			testSwapHook = func(step, src, dst string) error {
				if step == tc.step && !triggered {
					triggered = true
					if tc.readList {
						_, _ = libStore.ListItems(library.FeedFilter{Site: "bilibili"})
					} else {
						_, _, _ = libStore.GetItem(savedV1.ItemKey)
					}
					if tc.failHook {
						return fmt.Errorf("injected in-place failure at %s", step)
					}
				}
				return nil
			}
			t.Cleanup(func() { testSwapHook = nil })

			err = swapVerifiedFileInPlace(itemDir, "images/01.jpg", stagedReady, func() error {
				v2Meta := savedV1
				v2Meta.Media = []library.MediaFile{
					{Role: "image", Path: "images/01.jpg", Bytes: int64(len(v2Bytes)), SHA256: sha256HexBytes(v2Bytes), Width: 48, Height: 48},
				}
				_, sErr := libStore.SaveItem(itemDir, v2Meta)
				return sErr
			})
			testSwapHook = nil

			if !triggered {
				t.Fatalf("hook did not fire for %s", tc.name)
			}
			if tc.failHook && err == nil {
				t.Fatalf("expected failure for %s", tc.name)
			}
			if !tc.failHook && err != nil {
				t.Fatalf("unexpected swapVerifiedFileInPlace error: %v", err)
			}

			got, readErr := os.ReadFile(filepath.Join(itemDir, "images", "01.jpg"))
			if readErr != nil {
				t.Fatalf("images/01.jpg missing after swapVerifiedFileInPlace: %v", readErr)
			}
			if !bytes.Equal(got, v1Bytes) && !bytes.Equal(got, v2Bytes) {
				t.Fatalf("images/01.jpg matches neither V1 nor V2")
			}
			// Verify manifest matches disk.
			rawManifest, err := os.ReadFile(filepath.Join(itemDir, "item.json"))
			if err != nil {
				t.Fatalf("read item.json: %v", err)
			}
			diskMeta, err := library.ParseItemMetadata(rawManifest)
			if err != nil {
				t.Fatalf("ParseItemMetadata: %v", err)
			}
			if !strings.EqualFold(diskMeta.Media[0].SHA256, sha256HexBytes(got)) {
				t.Fatalf("manifest sha %s != disk sha %s", diskMeta.Media[0].SHA256, sha256HexBytes(got))
			}
		})
	}
}

// TestReadPathsNeverTouchActiveOrPausedStageDir verifies that read paths
// (GetItem, ListItems, UpgradeCandidates, RefreshIndex) are strictly read-only
// and never touch ".trace-stage-*", and that recovery respects #280 task
// staging ownership records for active/paused tasks.
func TestReadPathsNeverTouchActiveOrPausedStageDir(t *testing.T) {
	t.Parallel()
	mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
	v1Img1 := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 100, G: 50, B: 50, A: 255})
	v1Img2 := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 50, G: 100, B: 50, A: 255})
	itemDir, v1Meta := setupTwoImageBilibiliDynamicItem(t, libStore, "910301", v1Img1, v1Img2)

	// Remove images/02.jpg so item looks missing on read (which previously triggered RecoverInterruptedItemSwap).
	if err := os.Remove(filepath.Join(itemDir, "images", "02.jpg")); err != nil {
		t.Fatal(err)
	}

	// Create a ".trace-stage-*" directory belonging to a paused download task (per #280 ownership).
	stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"paused280")
	stageFile := filepath.Join(stageDir, "images", "02.jpg.part")
	stagePayload := []byte("active-paused-stage-bytes")
	writeSwapTestFile(t, stageFile, stagePayload)

	filesJSON, _ := json.Marshal([]TaskFileProgress{
		{Path: "images/02.jpg.part", ItemDir: stageDir, Owned: true, DownloadedBytes: int64(len(stagePayload)), TotalBytes: 1024, Status: "paused"},
	})
	_, err := mgr.db.Exec(`
		INSERT INTO download_tasks (task_id, site, kind, source, target_id, status, item_key, item_dir, files_json, created_at, updated_at)
		VALUES ('task-stage-owner-1', 'bilibili', 'dynamic', 'manual', '910301', 'paused', ?, ?, ?, '2026-12-05T00:00:00Z', '2026-12-05T00:00:00Z')
	`, v1Meta.ItemKey, itemDir, string(filesJSON))
	if err != nil {
		t.Fatalf("insert paused task: %v", err)
	}

	// 1. All read paths must leave stageFile untouched.
	_, _, _ = libStore.GetItem(v1Meta.ItemKey)
	_, _ = libStore.ListItems(library.FeedFilter{Site: "bilibili"})
	_, _ = libStore.UpgradeCandidates(50)
	_, _ = libStore.RefreshIndex()

	got, err := os.ReadFile(stageFile)
	if err != nil || !bytes.Equal(got, stagePayload) {
		t.Fatalf("read paths modified/deleted active/paused .trace-stage-* file: err=%v", err)
	}

	// 2. Explicit recovery holding lock must STILL preserve the paused task's .trace-stage-*.
	recRes, err := mgr.recoverItemSwapLocked(itemDir, v1Meta)
	if err != nil {
		t.Fatalf("recoverItemSwapLocked: %v", err)
	}
	if len(recRes.ProtectedStage) != 1 {
		t.Fatalf("expected 1 protected stage dir, got %+v", recRes)
	}
	got, err = os.ReadFile(stageFile)
	if err != nil || !bytes.Equal(got, stagePayload) {
		t.Fatalf("recoverItemSwapLocked deleted paused task .trace-stage-*: err=%v", err)
	}

	// 3. Once the task is terminal (canceled), recovery quarantines (never deletes) the unowned file and removes the empty stage dir.
	if _, err := mgr.db.Exec(`UPDATE download_tasks SET status = 'canceled' WHERE task_id = 'task-stage-owner-1'`); err != nil {
		t.Fatal(err)
	}
	recRes2, err := mgr.recoverItemSwapLocked(itemDir, v1Meta)
	if err != nil {
		t.Fatalf("recoverItemSwapLocked after cancel: %v", err)
	}
	if recRes2.QuarantineDir == "" || len(recRes2.Quarantined) != 1 {
		t.Fatalf("expected unowned stage file quarantined, got %+v", recRes2)
	}
	if _, err := os.Stat(stageDir); !os.IsNotExist(err) {
		t.Fatalf("expected unowned stageDir removed after quarantining contents, stat=%v", err)
	}
	qBytes, err := os.ReadFile(filepath.Join(itemDir, recRes2.QuarantineDir, recRes2.Quarantined[0]))
	if err != nil || !bytes.Equal(qBytes, stagePayload) {
		t.Fatalf("quarantined unowned stage payload mismatch: err=%v", err)
	}
}

// TestRollbackAndRestoreOldRefuseToDeleteNonMatchingLiveFile verifies that
// neither commitStagedItemSwap's rollback nor swapVerifiedFileInPlace's
// restoreOld deletes a file at a placed V2 path if that path no longer holds
// the V2 file placed by THIS swap.
func TestRollbackAndRestoreOldRefuseToDeleteNonMatchingLiveFile(t *testing.T) {
	t.Run("commitStagedItemSwap_rollback_preserves_non_v2_file", func(t *testing.T) {
		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
		v1Img1 := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 180, G: 20, B: 20, A: 255})
		v1Img2 := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 20, G: 180, B: 20, A: 255})
		v2Img1 := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 20, G: 20, B: 180, A: 255})
		v2Img2 := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 180, G: 180, B: 20, A: 255})
		foreignBytes := makeSyntheticJPEG(t, 40, 40, color.RGBA{R: 99, G: 11, B: 222, A: 255})

		itemDir, v1Meta := setupTwoImageBilibiliDynamicItem(t, libStore, "910401", v1Img1, v1Img2)
		stageDir, v2Meta := stageTwoImageV2(t, itemDir, v1Meta, v2Img1, v2Img2)

		testSwapHook = func(step, _, _ string) error {
			if step == "save_manifest" {
				// Simulate external actor replacing images/01.jpg with different bytes before rollback runs.
				writeSwapTestFile(t, filepath.Join(itemDir, "images", "01.jpg"), foreignBytes)
				return fmt.Errorf("injected save_manifest failure")
			}
			return nil
		}
		t.Cleanup(func() { testSwapHook = nil })

		_, err := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, ConflictResolveUseRemote, false)
		testSwapHook = nil
		if err == nil {
			t.Fatal("expected rollback error")
		}
		got1, rErr := os.ReadFile(filepath.Join(itemDir, "images", "01.jpg"))
		if rErr != nil || !bytes.Equal(got1, foreignBytes) {
			t.Fatalf("rollback deleted or overwrote non-V2 live file images/01.jpg: err=%v", rErr)
		}
		got2, rErr2 := os.ReadFile(filepath.Join(itemDir, "images", "02.jpg"))
		if rErr2 != nil || !bytes.Equal(got2, v1Img2) {
			t.Fatalf("rollback did not restore images/02.jpg V1: err=%v", rErr2)
		}
	})

	t.Run("swapVerifiedFileInPlace_restoreOld_preserves_non_v2_file", func(t *testing.T) {
		_, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
		v1Bytes := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 210, G: 30, B: 30, A: 255})
		v2Bytes := makeSyntheticJPEG(t, 48, 48, color.RGBA{R: 30, G: 210, B: 30, A: 255})
		foreignBytes := makeSyntheticJPEG(t, 40, 40, color.RGBA{R: 30, G: 30, B: 210, A: 255})

		itemDir := filepath.Join(libStore.LibraryRoots()[0], "bilibili", "1001", "dynamics", "910402")
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "01.jpg"), v1Bytes)
		stagedReady := filepath.Join(itemDir, "images", "01.jpg.part")
		writeSwapTestFile(t, stagedReady, v2Bytes)

		testSwapHook = func(step, _, _ string) error {
			if step == "save_manifest" {
				writeSwapTestFile(t, filepath.Join(itemDir, "images", "01.jpg"), foreignBytes)
				return fmt.Errorf("injected in-place save_manifest failure")
			}
			return nil
		}
		t.Cleanup(func() { testSwapHook = nil })

		err := swapVerifiedFileInPlace(itemDir, "images/01.jpg", stagedReady, func() error { return nil })
		testSwapHook = nil
		if err == nil {
			t.Fatal("expected restoreOld error")
		}
		got, rErr := os.ReadFile(filepath.Join(itemDir, "images", "01.jpg"))
		if rErr != nil || !bytes.Equal(got, foreignBytes) {
			t.Fatalf("restoreOld deleted or overwrote non-V2 live file: err=%v", rErr)
		}
	})
}

func TestIsStageDirOwnedInDBStandaloneStartupProtector(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "library.db")
	cacheDir := filepath.Join(tmp, "cache")

	db, _, _, err := storage.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	// Create download_tasks schema via Manager, then drop Manager to simulate
	// cold restart before download.NewManager is attached.
	if _, err := NewManager(db, libStore, nil, settings.Default(cacheDir).Download, nil); err != nil {
		_ = db.Close()
		t.Fatalf("NewManager: %v", err)
	}

	v1Img := makeSyntheticJPEG(t, 32, 32, color.RGBA{R: 90, G: 120, B: 60, A: 255})
	itemDir, v1Meta := setupTwoImageBilibiliDynamicItem(t, libStore, "910501", v1Img, v1Img)

	ownedStage := filepath.Join(itemDir, library.SwapStageDirPrefix+"paused-startup")
	ownedFile := filepath.Join(ownedStage, "images", "01.jpg.part")
	ownedPayload := []byte("paused-startup-stage-payload")
	writeSwapTestFile(t, ownedFile, ownedPayload)

	orphanStage := filepath.Join(itemDir, library.SwapStageDirPrefix+"orphan-startup")
	orphanFile := filepath.Join(orphanStage, "images", "02.jpg.part")
	writeSwapTestFile(t, orphanFile, []byte("orphan-startup-payload"))

	filesJSON, _ := json.Marshal([]TaskFileProgress{
		{Path: "images/01.jpg.part", ItemDir: ownedStage, Owned: true, DownloadedBytes: int64(len(ownedPayload)), TotalBytes: 2048, Status: "paused"},
	})
	if _, err := db.Exec(`
		INSERT INTO download_tasks (task_id, site, kind, source, target_id, status, item_key, item_dir, files_json, created_at, updated_at)
		VALUES ('task-startup-owned', 'bilibili', 'dynamic', 'manual', '910501', 'paused', ?, ?, ?, '2026-12-09T00:00:00Z', '2026-12-09T00:00:00Z')
	`, v1Meta.ItemKey, itemDir, string(filesJSON)); err != nil {
		_ = db.Close()
		t.Fatalf("insert paused task: %v", err)
	}
	_ = db.Close()

	db2, _, _, err := storage.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db2.Close()

	// Reopen library.Store with DeferSwapRecovery=false and injected download.IsStageDirOwnedInDB
	// BEFORE any download.Manager exists.
	_, err = library.OpenWithOptions(db2, cacheDir, tmp, library.OpenOptions{
		StageDirProtector: func(iDir, sDir string) bool {
			return IsStageDirOwnedInDB(db2, iDir, sDir)
		},
	})
	if err != nil {
		t.Fatalf("OpenWithOptions with IsStageDirOwnedInDB: %v", err)
	}
	got, err := os.ReadFile(ownedFile)
	if err != nil || !bytes.Equal(got, ownedPayload) {
		t.Fatalf("standalone startup recovery altered paused task stage file: err=%v", err)
	}
	if _, err := os.Stat(orphanStage); !os.IsNotExist(err) {
		t.Fatalf("standalone startup recovery did not clean unowned orphan stage dir: stat=%v", err)
	}
}
