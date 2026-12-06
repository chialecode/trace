package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
)

func makeSelfHealJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((int(c.R) + x*7) & 0xff),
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

func makeSelfHealMP4(t *testing.T, frames int) []byte {
	t.Helper()
	vBytes, err := download.BuildSyntheticVideoM4S(frames, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := download.BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	tmp := t.TempDir()
	vp := filepath.Join(tmp, "v.m4s")
	ap := filepath.Join(tmp, "a.m4s")
	out := filepath.Join(tmp, "out.mp4")
	if err := os.WriteFile(vp, vBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ap, aBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := download.MuxDASHFiles(vp, ap, out); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func sha256HexSelfHealTest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeTestBytes(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStartupStockSelfHealFourScenariosAndOneTimeMarker(t *testing.T) {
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

	// Seed settings.json, library.db, and 6 pre-existing items BEFORE NewBackend runs.
	setStore, _, _, err := settings.Open(filepath.Join(dataDir, "settings.json"), cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	_ = setStore

	db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}

	// Scenario 1: prev has matching V1 file -> restore to formal path.
	imgRestore := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 200, G: 30, B: 30, A: 255})
	dir1 := filepath.Join(cacheDir, "bilibili", "1001", "dynamics", "810001")
	writeTestBytes(t, filepath.Join(dir1, "images", "01.jpg"), imgRestore)
	item1, err := libStore.SaveItem(dir1, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "810001", Status: "complete",
		Title: "Prev Matching Item", PubTs: 1700000001, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "CreatorA"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgRestore)), SHA256: sha256HexSelfHealTest(imgRestore), Width: 32, Height: 32}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	prevDir1 := filepath.Join(dir1, library.SwapPrevDirPrefix+"match1")
	if err := os.MkdirAll(filepath.Join(prevDir1, "images"), 0o700); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir1, "images", "01.jpg"), filepath.Join(prevDir1, "images", "01.jpg.part")); err != nil {
		db.Close()
		t.Fatal(err)
	}

	// Scenario 2: prev has unmatched file -> quarantine (NEVER delete) + notice in self-heal.json.
	imgLive2 := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 30, G: 200, B: 30, A: 255})
	imgUnmatchedPrev := makeSelfHealJPEG(t, 40, 40, color.RGBA{R: 220, G: 180, B: 20, A: 255})
	dir2 := filepath.Join(cacheDir, "bilibili", "1001", "dynamics", "810002")
	writeTestBytes(t, filepath.Join(dir2, "images", "01.jpg"), imgLive2)
	item2, err := libStore.SaveItem(dir2, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "810002", Status: "complete",
		Title: "Prev Unmatched Item", PubTs: 1700000002, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "CreatorA"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgLive2)), SHA256: sha256HexSelfHealTest(imgLive2), Width: 32, Height: 32}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	prevDir2 := filepath.Join(dir2, library.SwapPrevDirPrefix+"unmatch2")
	writeTestBytes(t, filepath.Join(prevDir2, "images", "01.jpg.part"), imgUnmatchedPrev)

	// Scenario 3a: formal-path image mismatches manifest SHA-256, but is valid complete image -> adopt!
	imgV1 := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 40, G: 40, B: 200, A: 255})
	imgV2 := makeSelfHealJPEG(t, 64, 48, color.RGBA{R: 200, G: 40, B: 200, A: 255})
	dir3a := filepath.Join(cacheDir, "bilibili", "1001", "dynamics", "810003")
	writeTestBytes(t, filepath.Join(dir3a, "images", "01.jpg"), imgV1)
	item3a, err := libStore.SaveItem(dir3a, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "810003", Status: "complete",
		Title: "Adopt Valid Image Item", PubTs: 1700000003, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "CreatorA"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgV1)), SHA256: sha256HexSelfHealTest(imgV1), Width: 32, Height: 32}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	// Replace live file with V2 while leaving V1 manifest on disk (exact race aftermath).
	writeTestBytes(t, filepath.Join(dir3a, "images", "01.jpg"), imgV2)

	// Scenario 3b: formal-path MP4 mismatches manifest SHA-256, but is valid complete video -> adopt resolution/bitrate/SHA-256!
	mp4V1 := makeSelfHealMP4(t, 60)
	mp4V2 := makeSelfHealMP4(t, 90)
	dir3b := filepath.Join(cacheDir, "bilibili", "1001", "videos", "BV1selfHeal01")
	writeTestBytes(t, filepath.Join(dir3b, "P01.mp4"), mp4V1)
	item3b, err := libStore.SaveItem(dir3b, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "video:BV1selfHeal01", Status: "complete",
		Title: "Adopt Valid MP4 Item", PubTs: 1700000004, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "CreatorA"},
		Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4V1)), SHA256: sha256HexSelfHealTest(mp4V1), Width: 4, Height: 4}},
		Parts:  []library.VideoPartRecord{{CID: 101, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4", Video: library.PartVideoInfo{Width: 4, Height: 4, Bitrate: 1}}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dir3b, "P01.mp4"), mp4V2)

	// Scenario 3c: formal-path file mismatches SHA-256 AND is corrupt/invalid -> NEVER delete, mark missing!
	img3cV1 := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 120, G: 80, B: 80, A: 255})
	corruptBytes := []byte("corrupt-truncated-not-an-image-payload")
	dir3c := filepath.Join(cacheDir, "bilibili", "1001", "dynamics", "810004")
	writeTestBytes(t, filepath.Join(dir3c, "images", "01.jpg"), img3cV1)
	item3c, err := libStore.SaveItem(dir3c, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "810004", Status: "complete",
		Title: "Invalid Media Preserved Item", PubTs: 1700000005, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "CreatorA"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img3cV1)), SHA256: sha256HexSelfHealTest(img3cV1), Width: 32, Height: 32}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	writeTestBytes(t, filepath.Join(dir3c, "images", "01.jpg"), corruptBytes)

	// Scenario 4: manifest-registered file missing from disk -> mark missing with reason "本地文件在替换中丢失" & NeedsCompletion=true.
	img4 := makeSelfHealJPEG(t, 32, 32, color.RGBA{R: 90, G: 90, B: 90, A: 255})
	dir4 := filepath.Join(cacheDir, "bilibili", "1001", "dynamics", "810005")
	writeTestBytes(t, filepath.Join(dir4, "images", "01.jpg"), img4)
	item4, err := libStore.SaveItem(dir4, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "810005", Status: "complete",
		Title: "Missing Disk File Item", PubTs: 1700000006, CachedAt: "2026-12-01T00:00:00Z",
		Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "CreatorA"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img4)), SHA256: sha256HexSelfHealTest(img4), Width: 32, Height: 32}},
	})
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir4, "images", "01.jpg")); err != nil {
		db.Close()
		t.Fatal(err)
	}

	// Scenario 5: paused download task owns .trace-stage-paused1 -> self-heal MUST NOT touch or delete it!
	stagePausedDir := filepath.Join(dir4, library.SwapStageDirPrefix+"paused1")
	stagePausedFile := filepath.Join(stagePausedDir, "images", "01.jpg.part")
	writeTestBytes(t, stagePausedFile, []byte("paused-in-progress-bytes"))
	// Initialize download_tasks schema via download.NewManager then insert paused task owning stagePausedDir.
	if _, err := download.NewManager(db, libStore, nil, settings.Default(cacheDir).Download, nil); err != nil {
		db.Close()
		t.Fatal(err)
	}
	filesJSON, _ := json.Marshal([]download.TaskFileProgress{
		{Path: "images/01.jpg.part", ItemDir: stagePausedDir, Owned: true, DownloadedBytes: 24, TotalBytes: 100, Status: "paused"},
	})
	_, err = db.Exec(`
		INSERT INTO download_tasks (task_id, site, kind, source, target_id, status, item_key, item_dir, files_json, created_at, updated_at)
		VALUES ('task-paused-291', 'bilibili', 'dynamic', 'manual', '810005', 'paused', ?, ?, ?, '2026-12-05T00:00:00Z', '2026-12-05T00:00:00Z')
	`, item4.ItemKey, dir4, string(filesJSON))
	if err != nil {
		db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	// Boot NewBackend (offline, DisableBgWorkers=true so zero network calls occur).
	desk := NewMockDesktop()
	clock := &fixedClock{t: time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)}
	backend, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          desk,
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatalf("NewBackend startup #1: %v", err)
	}
	backendClosed := false
	defer func() {
		if !backendClosed {
			_ = backend.Close()
		}
	}()
	if err := backend.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal startup #1: %v", err)
	}

	// Assert Scenario 1: restored from .trace-prev-*.
	got1, ok, err := backend.lib.GetItem(item1.ItemKey)
	if err != nil || !ok || got1.Status != "complete" {
		t.Fatalf("Scenario 1 expected complete restored item, got ok=%v err=%v status=%q", ok, err, got1.Status)
	}
	disk1, err := os.ReadFile(filepath.Join(dir1, "images", "01.jpg"))
	if err != nil || !bytes.Equal(disk1, imgRestore) {
		t.Fatalf("Scenario 1 restored file mismatch: err=%v", err)
	}
	if _, err := os.Stat(prevDir1); !os.IsNotExist(err) {
		t.Fatalf("Scenario 1 expected empty prevDir1 removed, stat=%v", err)
	}
	if len(got1.RepairRecords) == 0 || got1.RepairRecords[0].Action != "restored_prev" {
		t.Fatalf("Scenario 1 expected restored_prev repair record, got %+v", got1.RepairRecords)
	}

	// Assert Scenario 2: unmatched prev file quarantined (NOT deleted) + Tasks Attention notice created.
	if _, err := os.Stat(prevDir2); !os.IsNotExist(err) {
		t.Fatalf("Scenario 2 expected emptied prevDir2 removed, stat=%v", err)
	}
	notices, err := backend.ListQuarantineNotices()
	if err != nil || len(notices) != 1 {
		t.Fatalf("Scenario 2 ListQuarantineNotices = (%+v, %v), want 1 notice", notices, err)
	}
	n := notices[0]
	if n.ItemKey != item2.ItemKey || !library.IsQuarantineDirName(n.QuarantineDir) || len(n.Files) != 1 || n.Files[0] != "images/01.jpg" {
		t.Fatalf("Scenario 2 unexpected notice: %+v", n)
	}
	qFileFull := filepath.Join(dir2, n.QuarantineDir, "images", "01.jpg")
	qBytes, err := os.ReadFile(qFileFull)
	if err != nil || !bytes.Equal(qBytes, imgUnmatchedPrev) {
		t.Fatalf("Scenario 2 quarantined bytes missing/corrupted: err=%v", err)
	}
	// Verify self-heal.json contains NO absolute paths or URLs.
	rawSelfHeal, err := os.ReadFile(filepath.Join(dataDir, selfHealFileName))
	if err != nil {
		t.Fatalf("read self-heal.json: %v", err)
	}
	if strings.Contains(string(rawSelfHeal), tmp) || strings.Contains(string(rawSelfHeal), "http://") || strings.Contains(string(rawSelfHeal), "https://") {
		t.Fatalf("self-heal.json leaked forbidden path or URL:\n%s", string(rawSelfHeal))
	}
	// Reveal & dismiss notice: dismissing MUST NOT delete quarantined file!
	if err := backend.RevealQuarantineNoticeDir(n.ID); err != nil {
		t.Fatalf("RevealQuarantineNoticeDir: %v", err)
	}
	actions := desk.Actions()
	if len(actions) != 1 || actions[0].Kind != "reveal_path" || filepath.Clean(actions[0].Target) != filepath.Clean(filepath.Join(dir2, n.QuarantineDir)) {
		t.Fatalf("RevealQuarantineNoticeDir actions = %+v, want reveal_path %s", actions, filepath.Join(dir2, n.QuarantineDir))
	}
	if err := backend.DismissQuarantineNotice(n.ID); err != nil {
		t.Fatalf("DismissQuarantineNotice: %v", err)
	}
	if backend.PendingQuarantineNoticeCount() != 0 {
		t.Fatalf("PendingQuarantineNoticeCount = %d after dismiss, want 0", backend.PendingQuarantineNoticeCount())
	}
	if _, err := os.Stat(qFileFull); err != nil {
		t.Fatalf("DismissQuarantineNotice deleted quarantined file on disk: %v", err)
	}

	// Assert Scenario 3a: valid image mismatch adopted into item.json with updated dimensions/SHA-256 + repair record.
	got3a, ok, err := backend.lib.GetItem(item3a.ItemKey)
	if err != nil || !ok || got3a.Status != "complete" {
		t.Fatalf("Scenario 3a expected complete adopted image item, got ok=%v err=%v status=%q", ok, err, got3a.Status)
	}
	if got3a.Media[0].SHA256 != sha256HexSelfHealTest(imgV2) || got3a.Media[0].Width != 64 || got3a.Media[0].Height != 48 || got3a.Media[0].Bytes != int64(len(imgV2)) {
		t.Fatalf("Scenario 3a manifest not adopted: %+v", got3a.Media[0])
	}
	if len(got3a.RepairRecords) == 0 || got3a.RepairRecords[0].Action != "adopted_media" {
		t.Fatalf("Scenario 3a expected adopted_media repair record, got %+v", got3a.RepairRecords)
	}

	// Assert Scenario 3b: valid MP4 mismatch adopted with probed resolution, bitrate, SHA-256 + repair record.
	got3b, ok, err := backend.lib.GetItem(item3b.ItemKey)
	if err != nil || !ok || got3b.Status != "complete" {
		t.Fatalf("Scenario 3b expected complete adopted video item, got ok=%v err=%v status=%q", ok, err, got3b.Status)
	}
	if got3b.Media[0].SHA256 != sha256HexSelfHealTest(mp4V2) ||
		got3b.Parts[0].Video.Width != 640 ||
		got3b.Parts[0].Video.Height != 360 ||
		got3b.Parts[0].Video.FrameRate != "30" ||
		got3b.Parts[0].Video.Codecs != "avc" ||
		got3b.Parts[0].Video.Bitrate <= 1 {
		t.Fatalf("Scenario 3b video manifest not adopted: media=%+v part=%+v", got3b.Media[0], got3b.Parts[0].Video)
	}
	if len(got3b.RepairRecords) == 0 || got3b.RepairRecords[0].Action != "adopted_media" {
		t.Fatalf("Scenario 3b expected adopted_media repair record, got %+v", got3b.RepairRecords)
	}

	// Assert Scenario 3c: invalid on-disk media NOT deleted, marked missing_files & NeedsCompletion=true.
	got3c, ok, err := backend.lib.GetItem(item3c.ItemKey)
	if err != nil || !ok || got3c.Status != "missing_files" || !library.NeedsCompletion(got3c) || len(got3c.Missing) == 0 {
		t.Fatalf("Scenario 3c expected missing_files + NeedsCompletion=true, got %+v", got3c)
	}
	stillThere3c, err := os.ReadFile(filepath.Join(dir3c, "images", "01.jpg"))
	if err != nil || !bytes.Equal(stillThere3c, corruptBytes) {
		t.Fatalf("Scenario 3c invalid file was modified or deleted: err=%v", err)
	}

	// Assert Scenario 4: missing file recorded with exact reason "本地文件在替换中丢失", NeedsCompletion=true, never faked complete.
	got4, ok, err := backend.lib.GetItem(item4.ItemKey)
	if err != nil || !ok || got4.Status != "missing_files" || !library.NeedsCompletion(got4) {
		t.Fatalf("Scenario 4 expected missing_files + NeedsCompletion=true, got %+v", got4)
	}
	if len(got4.Missing) != 1 || got4.Missing[0].Item != "images/01.jpg" || got4.Missing[0].Reason != library.SwapLostMissingReason {
		t.Fatalf("Scenario 4 Missing = %+v, want [{Item: images/01.jpg, Reason: %q}]", got4.Missing, library.SwapLostMissingReason)
	}

	// Assert Scenario 5: paused task's .trace-stage-* untouched!
	gotPausedStage, err := os.ReadFile(stagePausedFile)
	if err != nil || string(gotPausedStage) != "paused-in-progress-bytes" {
		t.Fatalf("Scenario 5 paused task .trace-stage-* was altered or deleted: err=%v", err)
	}

	// Assert sanitized diagnostic summary logged (counts only, NO URLs, NO real IDs, NO paths).
	logLines, err := backend.RecentLogs(100)
	if err != nil {
		t.Fatalf("RecentLogs: %v", err)
	}
	summaryLine := ""
	for _, line := range logLines {
		if strings.Contains(line, "self-heal swap_recovery_v1 summary:") {
			summaryLine = line
			break
		}
	}
	if summaryLine == "" {
		t.Fatalf("diagnostic summary line missing from logs: %v", logLines)
	}
	for _, want := range []string{"fullScan=true", "repaired=3", "restored=1", "adopted=2", "quarantined=1", "stillMissing=2", "protectedStages=1"} {
		if !strings.Contains(summaryLine, want) {
			t.Fatalf("summary line missing %q: %s", want, summaryLine)
		}
	}
	for _, forbidden := range []string{"810001", "810002", "810003", "810004", "810005", "BV1selfHeal01", "http://", "https://", tmp} {
		if strings.Contains(summaryLine, forbidden) {
			t.Fatalf("diagnostic summary leaked %q: %s", forbidden, summaryLine)
		}
	}

	// Close and reboot: one-time marker prevents repeating the full stock scan!
	backendClosed = true
	if err := backend.Close(); err != nil {
		t.Fatalf("backend.Close #1: %v", err)
	}
	backend2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          desk,
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatalf("NewBackend startup #2: %v", err)
	}
	got4Again, _, _ := backend2.lib.GetItem(item4.ItemKey)
	if len(got4Again.RepairRecords) != 1 {
		t.Fatalf("second startup re-ran stock self-heal scan! RepairRecords=%+v", got4Again.RepairRecords)
	}
	if err := backend2.Close(); err != nil {
		t.Fatalf("backend2.Close: %v", err)
	}

	// Downgrade guard: self-heal.json with version > 1 must be refused before opening DBs.
	writeTestBytes(t, filepath.Join(dataDir, selfHealFileName), []byte(`{"version":99}`))
	if _, err := NewBackend(Options{Locations: loc, Desktop: desk, DisableBgWorkers: true}); !storage.IsNewerData(err) {
		t.Fatalf("expected NewerDataError for self-heal.json v99, got %v", err)
	}

	// Corrupt self-heal.json must be backed up and recovered cleanly.
	writeTestBytes(t, filepath.Join(dataDir, selfHealFileName), []byte(`{corrupt-json`))
	backend3, err := NewBackend(Options{Locations: loc, Desktop: desk, DisableBgWorkers: true, CacheQueueClock: clock})
	if err != nil {
		t.Fatalf("NewBackend with corrupt self-heal.json: %v", err)
	}
	if err := backend3.Close(); err != nil {
		t.Fatalf("backend3.Close: %v", err)
	}
	corruptEntries, _ := os.ReadDir(dataDir)
	sawCorruptBackup := false
	for _, e := range corruptEntries {
		if strings.HasPrefix(e.Name(), selfHealFileName+".corrupt-") {
			sawCorruptBackup = true
			break
		}
	}
	if !sawCorruptBackup {
		t.Fatal("expected corrupt self-heal.json backup file in dataDir")
	}
}

type fixedClock struct {
	realCacheQueueClock
	t time.Time
}

func (c *fixedClock) Now() time.Time { return c.t }

func makeSelfHealGrayscaleGIF(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	pal := color.Palette{
		color.RGBA{R: 0xEE, G: 0xEE, B: 0xEE, A: 0xFF},
		color.RGBA{R: 0x80, G: 0x80, B: 0x80, A: 0xFF},
	}
	anim := &gif.GIF{}
	for i := 0; i < frames; i++ {
		img := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		img.SetColorIndex(i%w, 0, 1)
		anim.Image = append(anim.Image, img)
		anim.Delay = append(anim.Delay, 10)
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	return buf.Bytes()
}

func TestProbeImageForAdoptRejectsExpiredPlaceholderGIFsAndAllowsGenuineGIFs(t *testing.T) {
	t.Parallel()
	placeholderGIF := makeSelfHealGrayscaleGIF(t, 480, 360, 1)
	animatedGIF := makeSelfHealGrayscaleGIF(t, 480, 360, 2)

	tmp := t.TempDir()
	placeholderPath := filepath.Join(tmp, "placeholder.gif")
	animatedPath := filepath.Join(tmp, "animated.gif")
	writeTestBytes(t, placeholderPath, placeholderGIF)
	writeTestBytes(t, animatedPath, animatedGIF)

	placeholderSHA := sha256HexSelfHealTest(placeholderGIF)
	animatedSHA := sha256HexSelfHealTest(animatedGIF)

	t.Run("weibo_non_gif_slot_stored_as_dot_gif_rejected", func(t *testing.T) {
		meta := library.ItemMetadata{
			Site: string(site.Weibo),
			Kind: "dynamic",
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.gif", GIF: false},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", Image: "images/01.gif", GIF: false},
			},
		}
		mf := library.ManifestFile{Role: "image", Path: "images/01.gif"}
		if _, ok := probeImageForAdopt(meta, mf, placeholderPath, int64(len(placeholderGIF)), placeholderSHA); ok {
			t.Fatal("expected Weibo non-GIF slot storing 480x360 grayscale placeholder GIF to be rejected")
		}
	})

	t.Run("non_weibo_jpg_source_returning_static_gif_rejected_signal1", func(t *testing.T) {
		meta := library.ItemMetadata{
			Site: string(site.Bilibili),
			Kind: "dynamic",
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.gif", Source: "https://i0.hdslb.com/bfs/new_dyn/sample.jpg", GIF: false},
			},
		}
		mf := library.ManifestFile{Role: "image", Path: "images/01.gif"}
		if _, ok := probeImageForAdopt(meta, mf, placeholderPath, int64(len(placeholderGIF)), placeholderSHA); ok {
			t.Fatal("expected non-GIF .jpg source URL with static GIF payload on disk to be rejected by Signal 1")
		}
	})

	t.Run("weibo_explicit_gif_slot_adopted", func(t *testing.T) {
		meta := library.ItemMetadata{
			Site: string(site.Weibo),
			Kind: "dynamic",
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.gif", GIF: true},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "gif", Image: "images/01.gif", GIF: true},
			},
		}
		mf := library.ManifestFile{Role: "image", Path: "images/01.gif"}
		probe, ok := probeImageForAdopt(meta, mf, placeholderPath, int64(len(placeholderGIF)), placeholderSHA)
		if !ok || probe.width != 480 || probe.height != 360 {
			t.Fatalf("expected explicit GIF slot to be adopted, got ok=%v probe=%+v", ok, probe)
		}
	})

	t.Run("weibo_multiframe_animated_gif_adopted", func(t *testing.T) {
		meta := library.ItemMetadata{
			Site: string(site.Weibo),
			Kind: "dynamic",
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.gif", GIF: false},
			},
		}
		mf := library.ManifestFile{Role: "image", Path: "images/01.gif"}
		probe, ok := probeImageForAdopt(meta, mf, animatedPath, int64(len(animatedGIF)), animatedSHA)
		if !ok || probe.width != 480 || probe.height != 360 {
			t.Fatalf("expected multi-frame animated GIF to be adopted, got ok=%v probe=%+v", ok, probe)
		}
	})

	t.Run("startup_self_heal_rejects_weibo_placeholder_keeps_file_and_marks_missing", func(t *testing.T) {
		base := t.TempDir()
		dataDir := filepath.Join(base, "data")
		cacheDir := filepath.Join(base, "cache")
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
		setStore, _, _, err := settings.Open(filepath.Join(dataDir, "settings.json"), cacheDir)
		if err != nil {
			t.Fatal(err)
		}
		_ = setStore
		db, _, _, err := storage.OpenSQLite(filepath.Join(dataDir, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		libStore, err := library.OpenWithOptions(db, cacheDir, dataDir, library.OpenOptions{DeferSwapRecovery: true})
		if err != nil {
			db.Close()
			t.Fatal(err)
		}

		origBytes := makeSelfHealJPEG(t, 64, 48, color.RGBA{R: 10, G: 20, B: 30, A: 255})
		itemDir := filepath.Join(cacheDir, "weibo", "u1", "2026-12-05_placeholder")
		writeTestBytes(t, filepath.Join(itemDir, "images", "01.gif"), origBytes)
		meta := library.ItemMetadata{
			Version: 1,
			Site:    string(site.Weibo),
			Kind:    "dynamic",
			ID:      "5000001",
			Title:   "Weibo non-GIF slot",
			Author:  library.ItemAuthor{UID: "70001", Name: "wbuser"},
			Status:  "complete",
			Media: []library.MediaFile{
				{
					Role:   "image",
					Path:   "images/01.gif",
					Bytes:  int64(len(origBytes)),
					SHA256: sha256HexSelfHealTest(origBytes),
					Width:  64,
					Height: 48,
					GIF:    false,
				},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", Image: "images/01.gif", Width: 64, Height: 48, GIF: false},
			},
		}
		saved, err := libStore.SaveItem(itemDir, meta)
		if err != nil {
			db.Close()
			t.Fatal(err)
		}
		// Overwrite on disk with Sina 480x360 grayscale placeholder GIF (mismatched SHA-256).
		writeTestBytes(t, filepath.Join(itemDir, "images", "01.gif"), placeholderGIF)
		db.Close()

		backend, err := NewBackend(Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  &fixedClock{t: time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)},
		})
		if err != nil {
			t.Fatalf("NewBackend: %v", err)
		}
		defer backend.Close()
		if err := backend.WaitBackgroundSelfHeal(context.Background()); err != nil {
			t.Fatalf("WaitBackgroundSelfHeal: %v", err)
		}

		got, ok, err := backend.lib.GetItem(saved.ItemKey)
		if err != nil || !ok {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if got.Status != "missing_files" || !library.NeedsCompletion(got) || len(got.Missing) == 0 {
			t.Fatalf("expected placeholder GIF to be marked missing_files (NOT adopted), got status=%q missing=%+v", got.Status, got.Missing)
		}
		if got.Media[0].SHA256 == placeholderSHA {
			t.Fatal("placeholder GIF SHA-256 was wrongly adopted into manifest")
		}
		stillOnDisk, err := os.ReadFile(filepath.Join(itemDir, "images", "01.gif"))
		if err != nil || !bytes.Equal(stillOnDisk, placeholderGIF) {
			t.Fatalf("placeholder GIF on disk must never be deleted: err=%v", err)
		}
	})
}

func TestApplyAdoptedMediaProbePreservesNotePagePrimaryDimensions(t *testing.T) {
	t.Parallel()
	meta := library.ItemMetadata{
		Site: string(site.Weibo),
		Kind: "dynamic",
		Media: []library.MediaFile{
			{Role: "cover", Path: "images/01_cover.jpg", Width: 320, Height: 180},
			{Role: "video", Path: "images/01.mp4", Width: 1920, Height: 1080},
			{Role: "image", Path: "images/02.jpg", Width: 3024, Height: 4032},
			{Role: "motion", Path: "images/02_live.mp4", Width: 720, Height: 960},
			{Role: "cover", Path: "images/03_cover.jpg", Width: 100, Height: 100},
			{Role: "motion", Path: "images/04_live.mp4", Width: 480, Height: 640},
		},
		NotePages: []library.NotePageRecord{
			{
				Index: 1,
				Kind:  "video",
				Video: "images/01.mp4",
				Cover: "images/01_cover.jpg",
				Width: 1920, Height: 1080,
				VideoInfo: &library.DouyinVideoInfo{File: "images/01.mp4", Width: 1920, Height: 1080},
			},
			{
				Index:  2,
				Kind:   "live",
				Image:  "images/02.jpg",
				Motion: "images/02_live.mp4",
				Width:  3024, Height: 4032,
				VideoInfo: &library.DouyinVideoInfo{File: "images/02_live.mp4", Width: 720, Height: 960},
			},
			{
				Index: 3,
				Kind:  "image",
				Cover: "images/03_cover.jpg",
				Width: 100, Height: 100,
			},
			{
				Index:     4,
				Kind:      "live",
				Motion:    "images/04_live.mp4",
				Width:     480,
				Height:    640,
				VideoInfo: &library.DouyinVideoInfo{File: "images/04_live.mp4", Width: 480, Height: 640},
			},
		},
	}

	// 1. Adopting mixed video cover updates Media[cover], NOT NotePages[0].Width/Height.
	applyAdoptedMediaProbe(&meta, "images/01_cover.jpg", adoptedMediaProbe{
		bytes: 1234, sha256: strings.Repeat("a", 64), width: 640, height: 360,
	})
	if meta.Media[0].Width != 640 || meta.Media[0].Height != 360 {
		t.Fatalf("Media[cover] dims = %dx%d, want 640x360", meta.Media[0].Width, meta.Media[0].Height)
	}
	if meta.NotePages[0].Width != 1920 || meta.NotePages[0].Height != 1080 {
		t.Fatalf("mixed video NotePage dims polluted by cover: got %dx%d, want 1920x1080", meta.NotePages[0].Width, meta.NotePages[0].Height)
	}

	// 2. Adopting live photo motion clip updates Duration & VideoInfo, NOT NotePages[1].Width/Height (still dims).
	applyAdoptedMediaProbe(&meta, "images/02_live.mp4", adoptedMediaProbe{
		bytes: 5678, sha256: strings.Repeat("b", 64), width: 1080, height: 1440,
		durationSec: 2.6, bitrate: 2500000, fps: 30, codec: "avc",
	})
	if meta.NotePages[1].Width != 3024 || meta.NotePages[1].Height != 4032 {
		t.Fatalf("live photo NotePage still dims polluted by motion: got %dx%d, want 3024x4032", meta.NotePages[1].Width, meta.NotePages[1].Height)
	}
	if meta.NotePages[1].Duration != 3 ||
		meta.NotePages[1].VideoInfo.Width != 1080 ||
		meta.NotePages[1].VideoInfo.Height != 1440 ||
		meta.NotePages[1].VideoInfo.Bitrate != 2500000 ||
		meta.NotePages[1].VideoInfo.FPS != 30 ||
		meta.NotePages[1].VideoInfo.Codec != "avc" {
		t.Fatalf("live photo motion VideoInfo/Duration not updated: dur=%d vi=%+v", meta.NotePages[1].Duration, meta.NotePages[1].VideoInfo)
	}

	// 3. Adopting mixed video itself updates NotePages[0].Width/Height and VideoInfo.
	applyAdoptedMediaProbe(&meta, "images/01.mp4", adoptedMediaProbe{
		bytes: 9999, sha256: strings.Repeat("c", 64), width: 1280, height: 720,
		durationSec: 12.2, bitrate: 1800000, fps: 60, codec: "hevc",
	})
	if meta.NotePages[0].Width != 1280 || meta.NotePages[0].Height != 720 || meta.NotePages[0].Duration != 12 ||
		meta.NotePages[0].VideoInfo.Width != 1280 || meta.NotePages[0].VideoInfo.Height != 720 || meta.NotePages[0].VideoInfo.Codec != "hevc" {
		t.Fatalf("mixed video adopt did not update primary dims/VideoInfo: np=%+v vi=%+v", meta.NotePages[0], meta.NotePages[0].VideoInfo)
	}

	// 4. Cover-only page (no Video, no Image) allows Cover to update NotePage dims.
	applyAdoptedMediaProbe(&meta, "images/03_cover.jpg", adoptedMediaProbe{
		bytes: 4321, sha256: strings.Repeat("d", 64), width: 800, height: 600,
	})
	if meta.NotePages[2].Width != 800 || meta.NotePages[2].Height != 600 {
		t.Fatalf("cover-only NotePage dims = %dx%d, want 800x600", meta.NotePages[2].Width, meta.NotePages[2].Height)
	}

	// 5. Motion-only page (no Image) allows Motion to update NotePage dims and VideoInfo.
	applyAdoptedMediaProbe(&meta, "images/04_live.mp4", adoptedMediaProbe{
		bytes: 4322, sha256: strings.Repeat("e", 64), width: 900, height: 1200, durationSec: 1.8, codec: "avc",
	})
	if meta.NotePages[3].Width != 900 || meta.NotePages[3].Height != 1200 || meta.NotePages[3].Duration != 2 ||
		meta.NotePages[3].VideoInfo.Width != 900 || meta.NotePages[3].VideoInfo.Height != 1200 {
		t.Fatalf("motion-only NotePage dims/VideoInfo = %+v / %+v", meta.NotePages[3], meta.NotePages[3].VideoInfo)
	}
}
