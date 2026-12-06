package service

import (
	"bytes"
	"context"
	"encoding/json"
	"image/color"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/storage"
)

func TestStartupSelfHealHashMismatchLocalModifiedV1(t *testing.T) {
	t.Parallel()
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

	// Pre-populate self-heal.json with swap_recovery_v1 ALREADY completed so we
	// test the standalone #292 hash_mismatch_local_modified_v1 upgrade pass AND
	// its coordination with prior #291 adopted_media repair records!
	preSeedSelfHeal := selfHealFile{
		Version: selfHealSchemaVersion,
		Markers: map[string]SelfHealMarkerRecord{
			selfHealMarkerSwapV1: {
				CompletedAt: "2026-12-04T00:00:00Z",
				Stats:       map[string]int{"repaired": 1},
			},
		},
	}
	if err := storage.WriteJSONAtomic(filepath.Join(dataDir, selfHealFileName), preSeedSelfHeal, 0o600); err != nil {
		t.Fatal(err)
	}

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	// Item A: valid edited JPEG mismatching manifest SHA-256 -> mark LocallyModified=true + actual SHA256/dims.
	imgOrigA := makeSelfHealJPEG(t, 32, 24, color.RGBA{R: 180, G: 30, B: 30, A: 255})
	imgEditedA := makeSelfHealJPEG(t, 72, 54, color.RGBA{R: 30, G: 180, B: 80, A: 255})
	dirA := filepath.Join(cacheDir, "bilibili", "2001", "dynamics", "929201")
	writeTestBytes(t, filepath.Join(dirA, "images", "01.jpg"), imgOrigA)
	itemA, err := libStore.SaveItem(dirA, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "929201", Status: "complete",
		Title: "Edited JPEG 292", PubTs: 1700029201, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 2001, UID: "2001", Name: "Creator292"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgOrigA)), SHA256: sha256HexSelfHealTest(imgOrigA), Width: 32, Height: 24}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dirA, "images", "01.jpg"), imgEditedA)

	// Item B: valid edited MP4 mismatching manifest SHA-256 -> mark LocallyModified=true + actual SHA256/dims.
	mp4OrigB := makeSelfHealMP4(t, 45)
	mp4EditedB := makeSelfHealMP4(t, 75)
	dirB := filepath.Join(cacheDir, "bilibili", "2001", "videos", "BV1localMod292")
	writeTestBytes(t, filepath.Join(dirB, "P01.mp4"), mp4OrigB)
	itemB, err := libStore.SaveItem(dirB, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "video:BV1localMod292", Status: "complete",
		Title: "Edited MP4 292", PubTs: 1700029202, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 2001, UID: "2001", Name: "Creator292"},
		Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4OrigB)), SHA256: sha256HexSelfHealTest(mp4OrigB), Width: 4, Height: 4}},
		Parts:  []library.VideoPartRecord{{CID: 2921, Page: 1, Title: "P1", Duration: 1, File: "P01.mp4", Video: library.PartVideoInfo{Width: 4, Height: 4, Bitrate: 1}}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dirB, "P01.mp4"), mp4EditedB)

	// Item C: already adopted by prior #291 swap_recovery_v1 (SHA256 matches disk, RepairRecords has adopted_media, LocallyModified=false) -> backfill LocallyModified=true!
	imgC := makeSelfHealJPEG(t, 48, 48, color.RGBA{R: 50, G: 90, B: 210, A: 255})
	dirC := filepath.Join(cacheDir, "bilibili", "2001", "dynamics", "929203")
	writeTestBytes(t, filepath.Join(dirC, "images", "01.jpg"), imgC)
	itemC, err := libStore.SaveItem(dirC, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "929203", Status: "complete",
		Title: "Prior 291 Adopted Item", PubTs: 1700029203, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 2001, UID: "2001", Name: "Creator292"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgC)), SHA256: sha256HexSelfHealTest(imgC), Width: 48, Height: 48}},
		RepairRecords: []library.ItemRepairRecord{
			{At: "2026-12-04T00:00:00Z", Action: "adopted_media", Path: "images/01.jpg", Reason: "prior #291 adopt"},
		},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	// Item D: corrupt non-decodable file + missing file -> NEVER delete corrupt file, NEVER fake complete!
	imgD1 := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 120, G: 120, B: 40, A: 255})
	corruptD := []byte("corrupt-not-valid-media-bytes-292")
	dirD := filepath.Join(cacheDir, "bilibili", "2001", "dynamics", "929204")
	writeTestBytes(t, filepath.Join(dirD, "images", "01.jpg"), imgD1)
	itemD, err := libStore.SaveItem(dirD, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "929204", Status: "partial",
		Title: "Corrupt + Missing Item", PubTs: 1700029204, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 2001, UID: "2001", Name: "Creator292"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgD1)), SHA256: sha256HexSelfHealTest(imgD1), Width: 32, Height: 32}},
		Missing: []library.MissingRecord{
			{Item: "images/02.jpg", Reason: "第 02 张图片下载失败"},
		},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dirD, "images", "01.jpg"), corruptD)

	// Item E: one edited valid JPEG + one pre-existing missing slot -> edited JPEG marked LocallyModified, missing slot stays retryable!
	imgOrigE := makeSelfHealJPEG(t, 40, 30, color.RGBA{R: 70, G: 70, B: 190, A: 255})
	imgEditedE := makeSelfHealJPEG(t, 64, 48, color.RGBA{R: 190, G: 70, B: 190, A: 255})
	dirE := filepath.Join(cacheDir, "bilibili", "2001", "dynamics", "929205")
	writeTestBytes(t, filepath.Join(dirE, "images", "01.jpg"), imgOrigE)
	itemE, err := libStore.SaveItem(dirE, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "929205", Status: "partial",
		Title: "Edited + Retryable Missing Item", PubTs: 1700029205, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 2001, UID: "2001", Name: "Creator292"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgOrigE)), SHA256: sha256HexSelfHealTest(imgOrigE), Width: 40, Height: 30}},
		Missing: []library.MissingRecord{
			{Item: "page_02", Reason: "第 02 张图片 404"},
		},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dirE, "images", "01.jpg"), imgEditedE)
	_ = db.Close()

	// Startup #1 (offline: DisableBgWorkers=true, 0 network requests).
	desk := NewMockDesktop()
	clock := &fixedClock{t: time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)}
	backend, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          desk,
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatalf("NewBackend startup #1: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = backend.Close()
		}
	}()
	if err := backend.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal startup #1: %v", err)
	}

	// Assert Item A: LocallyModified=true, real Bytes/SHA256/Width/Height, repair record written.
	gotA, ok, err := backend.lib.GetItem(itemA.ItemKey)
	if err != nil || !ok || gotA.Status != "complete" {
		t.Fatalf("Item A unexpected: ok=%v err=%v status=%q", ok, err, gotA.Status)
	}
	if !gotA.Media[0].LocallyModified ||
		gotA.Media[0].SHA256 != sha256HexSelfHealTest(imgEditedA) ||
		gotA.Media[0].Bytes != int64(len(imgEditedA)) ||
		gotA.Media[0].Width != 72 || gotA.Media[0].Height != 54 {
		t.Fatalf("Item A Media[0] not healed cleanly: %+v", gotA.Media[0])
	}
	if len(gotA.RepairRecords) != 1 || gotA.RepairRecords[0].Action != "marked_locally_modified" {
		t.Fatalf("Item A RepairRecords = %+v", gotA.RepairRecords)
	}

	// Assert Item B: LocallyModified=true, real MP4 SHA256/dims/bitrate/codec.
	gotB, ok, err := backend.lib.GetItem(itemB.ItemKey)
	if err != nil || !ok || gotB.Status != "complete" {
		t.Fatalf("Item B unexpected: ok=%v err=%v status=%q", ok, err, gotB.Status)
	}
	if !gotB.Media[0].LocallyModified ||
		gotB.Media[0].SHA256 != sha256HexSelfHealTest(mp4EditedB) ||
		gotB.Parts[0].Video.Width != 640 || gotB.Parts[0].Video.Height != 360 {
		t.Fatalf("Item B not healed cleanly: media=%+v part=%+v", gotB.Media[0], gotB.Parts[0].Video)
	}

	// Assert Item C: coordinated with prior #291 adopted_media -> LocallyModified=true backfilled.
	gotC, ok, err := backend.lib.GetItem(itemC.ItemKey)
	if err != nil || !ok || !gotC.Media[0].LocallyModified {
		t.Fatalf("Item C failed to backfill LocallyModified from #291 repair record: %+v", gotC.Media)
	}

	// Assert Item D: corrupt file NEVER deleted, item stays missing_files + NeedsCompletion=true.
	gotD, ok, err := backend.lib.GetItem(itemD.ItemKey)
	if err != nil || !ok || gotD.Status != "missing_files" || !library.NeedsCompletion(gotD) {
		t.Fatalf("Item D should remain missing_files + retryable: %+v", gotD)
	}
	stillCorruptD, err := os.ReadFile(filepath.Join(dirD, "images", "01.jpg"))
	if err != nil || !bytes.Equal(stillCorruptD, corruptD) {
		t.Fatalf("Item D corrupt file was deleted or modified: err=%v", err)
	}

	// Assert Item E: edited image marked LocallyModified, pre-existing missing slot preserved & retryable!
	gotE, ok, err := backend.lib.GetItem(itemE.ItemKey)
	if err != nil || !ok || gotE.Status != "partial" || !library.NeedsCompletion(gotE) || len(gotE.Missing) != 1 || gotE.Missing[0].Item != "page_02" {
		t.Fatalf("Item E missing slot was faked complete or altered: %+v", gotE)
	}
	if !gotE.Media[0].LocallyModified || gotE.Media[0].SHA256 != sha256HexSelfHealTest(imgEditedE) || gotE.Media[0].Width != 64 || gotE.Media[0].Height != 48 {
		t.Fatalf("Item E edited image not marked LocallyModified: %+v", gotE.Media[0])
	}

	// Verify marker persisted in self-heal.json with zero absolute paths or URLs.
	rawSelfHeal, err := os.ReadFile(filepath.Join(dataDir, selfHealFileName))
	if err != nil {
		t.Fatalf("read self-heal.json: %v", err)
	}
	if strings.Contains(string(rawSelfHeal), tmp) || strings.Contains(string(rawSelfHeal), "http://") || strings.Contains(string(rawSelfHeal), "https://") {
		t.Fatalf("self-heal.json leaked path or URL:\n%s", string(rawSelfHeal))
	}
	var shDoc selfHealFile
	if err := json.Unmarshal(rawSelfHeal, &shDoc); err != nil {
		t.Fatal(err)
	}
	rec, hasMarker := shDoc.Markers[selfHealMarkerHashMismatchLocalModifiedV1]
	if !hasMarker || rec.Stats["markedLocallyModified"] != 4 || rec.Stats["invalidPreserved"] != 1 {
		t.Fatalf("unexpected hash_mismatch_local_modified_v1 marker: has=%v rec=%+v", hasMarker, rec)
	}

	// Verify download-layer quarantine notice wiring end-to-end into self-heal.json & Tasks Attention API.
	evCh := make(chan Event, 8)
	unsub := backend.events.Subscribe(func(ev Event) {
		evCh <- ev
	})
	defer unsub()
	backend.recordDownloadQuarantineNotice(download.QuarantineNotice{
		ItemKey:       itemA.ItemKey,
		Site:          "bilibili",
		Kind:          "dynamic",
		Title:         "Edited JPEG 292 https://secret.example/token=abc",
		QuarantineDir: ".trace-quarantine-20261205-130000-aabbccdd",
		Files:         []string{"images/01.jpg"},
		Reason:        "自动替换已将原本地文件移入隔离目录",
		Source:        download.QuarantineNoticeSourceAutoSwapFallback,
	})
	notices, err := backend.ListQuarantineNotices()
	if err != nil || len(notices) != 1 {
		t.Fatalf("ListQuarantineNotices = (%+v, %v), want 1", notices, err)
	}
	if notices[0].Source != QuarantineNoticeSourceAutoSwapFallback || strings.Contains(notices[0].Title, "secret.example") {
		t.Fatalf("unexpected or unsanitized quarantine notice: %+v", notices[0])
	}
	select {
	case ev := <-evCh:
		if ev.Type != EventQuarantineNoticesChanged {
			t.Fatalf("event type = %q, want %q", ev.Type, EventQuarantineNoticesChanged)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected EventQuarantineNoticesChanged event")
	}

	// Close & reboot: one-time marker prevents repeating the full stock scan!
	closed = true
	if err := backend.Close(); err != nil {
		t.Fatalf("backend.Close #1: %v", err)
	}
	// Mutate item A again on disk AFTER marker was stamped; second boot must NOT re-scan!
	imgEditedA2 := makeSelfHealJPEG(t, 96, 72, color.RGBA{R: 10, G: 10, B: 10, A: 255})
	writeTestBytes(t, filepath.Join(dirA, "images", "01.jpg"), imgEditedA2)

	backend2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          desk,
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatalf("NewBackend startup #2: %v", err)
	}
	defer backend2.Close()

	gotAAgain, _, _ := backend2.lib.GetItemMetaOnly(itemA.ItemKey)
	if len(gotAAgain.RepairRecords) != 1 || gotAAgain.Media[0].SHA256 != sha256HexSelfHealTest(imgEditedA) {
		t.Fatalf("second startup re-ran one-time hash_mismatch_local_modified_v1 scan! meta=%+v", gotAAgain)
	}
}
