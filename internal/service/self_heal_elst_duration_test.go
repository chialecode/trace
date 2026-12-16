package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

func makeSelfHealPreRollElstMP4(t *testing.T, playableSec, preRollSec, audioDurSec float64) []byte {
	t.Helper()
	raw := makeSelfHealMP4(t, 60)
	parsed, err := mp4.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile base MP4: %v", err)
	}
	origMoovSize := parsed.Moov.Size()
	mvhdScale := uint32(1000)
	if parsed.Moov.Mvhd != nil && parsed.Moov.Mvhd.Timescale > 0 {
		mvhdScale = parsed.Moov.Mvhd.Timescale
		parsed.Moov.Mvhd.Duration = uint64(math.Round(math.Max(playableSec, audioDurSec) * float64(mvhdScale)))
	}
	for _, trak := range parsed.Moov.Traks {
		if trak.Edts != nil {
			filtered := make([]mp4.Box, 0, len(trak.Children))
			for _, ch := range trak.Children {
				if ch.Type() != "edts" {
					filtered = append(filtered, ch)
				}
			}
			trak.Children = filtered
			trak.Edts = nil
		}
		handler := ""
		if trak.Mdia != nil && trak.Mdia.Hdlr != nil {
			handler = trak.Mdia.Hdlr.HandlerType
		}
		switch handler {
		case "vide":
			ts := uint32(90000)
			if trak.Mdia != nil && trak.Mdia.Mdhd != nil {
				if trak.Mdia.Mdhd.Timescale > 0 {
					ts = trak.Mdia.Mdhd.Timescale
				}
				trak.Mdia.Mdhd.Duration = uint64(math.Round((playableSec + preRollSec) * float64(ts)))
			}
			if trak.Tkhd != nil {
				trak.Tkhd.Duration = uint64(math.Round(playableSec * float64(mvhdScale)))
			}
			elst := &mp4.ElstBox{
				Version: 0,
				Entries: []mp4.ElstEntry{{
					SegmentDuration:   uint64(math.Round(playableSec * float64(mvhdScale))),
					MediaTime:         int64(math.Round(preRollSec * float64(ts))),
					MediaRateInteger:  1,
					MediaRateFraction: 0,
				}},
			}
			edts := &mp4.EdtsBox{Elst: []*mp4.ElstBox{elst}}
			edts.AddChild(elst)
			filtered := make([]mp4.Box, 0, len(trak.Children)+1)
			inserted := false
			for _, ch := range trak.Children {
				filtered = append(filtered, ch)
				if ch.Type() == "tkhd" && !inserted {
					filtered = append(filtered, edts)
					inserted = true
				}
			}
			if !inserted {
				filtered = append([]mp4.Box{edts}, filtered...)
			}
			trak.Children = filtered
			trak.Edts = edts
		case "soun":
			if trak.Mdia != nil && trak.Mdia.Mdhd != nil && trak.Mdia.Mdhd.Timescale > 0 {
				trak.Mdia.Mdhd.Duration = uint64(math.Round(audioDurSec * float64(trak.Mdia.Mdhd.Timescale)))
			}
			if trak.Tkhd != nil {
				trak.Tkhd.Duration = uint64(math.Round(audioDurSec * float64(mvhdScale)))
			}
		}
	}
	delta := int64(parsed.Moov.Size()) - int64(origMoovSize)
	if delta != 0 {
		for _, trak := range parsed.Moov.Traks {
			stbl := trak.Mdia.Minf.Stbl
			if stbl.Stco != nil {
				for i := range stbl.Stco.ChunkOffset {
					stbl.Stco.ChunkOffset[i] = uint32(int64(stbl.Stco.ChunkOffset[i]) + delta)
				}
			}
			if stbl.Co64 != nil {
				for i := range stbl.Co64.ChunkOffset {
					stbl.Co64.ChunkOffset[i] = uint64(int64(stbl.Co64.ChunkOffset[i]) + delta)
				}
			}
		}
	}
	var out bytes.Buffer
	if err := parsed.Encode(&out); err != nil {
		t.Fatalf("Encode elst MP4: %v", err)
	}
	return out.Bytes()
}

func makeSelfHealPlainDurationMP4(t *testing.T, durSec float64) []byte {
	t.Helper()
	raw := makeSelfHealMP4(t, 60)
	parsed, err := mp4.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile base MP4: %v", err)
	}
	origMoovSize := parsed.Moov.Size()
	mvhdScale := uint32(1000)
	if parsed.Moov.Mvhd != nil && parsed.Moov.Mvhd.Timescale > 0 {
		mvhdScale = parsed.Moov.Mvhd.Timescale
		parsed.Moov.Mvhd.Duration = uint64(math.Round(durSec * float64(mvhdScale)))
	}
	for _, trak := range parsed.Moov.Traks {
		if trak.Edts != nil {
			filtered := make([]mp4.Box, 0, len(trak.Children))
			for _, ch := range trak.Children {
				if ch.Type() != "edts" {
					filtered = append(filtered, ch)
				}
			}
			trak.Children = filtered
			trak.Edts = nil
		}
		if trak.Mdia != nil && trak.Mdia.Mdhd != nil && trak.Mdia.Mdhd.Timescale > 0 {
			trak.Mdia.Mdhd.Duration = uint64(math.Round(durSec * float64(trak.Mdia.Mdhd.Timescale)))
		}
		if trak.Tkhd != nil {
			trak.Tkhd.Duration = uint64(math.Round(durSec * float64(mvhdScale)))
		}
	}
	delta := int64(parsed.Moov.Size()) - int64(origMoovSize)
	if delta != 0 {
		for _, trak := range parsed.Moov.Traks {
			stbl := trak.Mdia.Minf.Stbl
			if stbl.Stco != nil {
				for i := range stbl.Stco.ChunkOffset {
					stbl.Stco.ChunkOffset[i] = uint32(int64(stbl.Stco.ChunkOffset[i]) + delta)
				}
			}
			if stbl.Co64 != nil {
				for i := range stbl.Co64.ChunkOffset {
					stbl.Co64.ChunkOffset[i] = uint64(int64(stbl.Co64.ChunkOffset[i]) + delta)
				}
			}
		}
	}
	var out bytes.Buffer
	if err := parsed.Encode(&out); err != nil {
		t.Fatalf("Encode plain MP4: %v", err)
	}
	return out.Bytes()
}

func seedConflictStageDirForTest(t *testing.T, meta library.ItemMetadata, conflictID, fp string) string {
	t.Helper()
	fp8 := fp
	if len(fp8) > 8 {
		fp8 = fp8[:8]
	}
	stageName := library.ConflictStageDirPrefix + conflictID + "-" + fp8
	stagePath := filepath.Join(meta.ItemDir, stageName)
	stagedBytes := []byte("synthetic-staged-video")
	writeTestBytes(t, filepath.Join(stagePath, "video.mp4.part"), stagedBytes)
	stagedMeta := meta
	stagedMeta.ItemDir = ""
	stagedMeta.Media = []library.MediaFile{
		{
			Role:   "video",
			Path:   "video.mp4",
			Bytes:  int64(len(stagedBytes)),
			SHA256: sha256HexSelfHealTest(stagedBytes),
		},
	}
	manifest := download.ConflictStageManifest{
		Version:           1,
		ConflictID:        conflictID,
		ItemKey:           meta.ItemKey,
		RemoteFingerprint: fp,
		StagedAt:          "2026-12-15T12:00:00Z",
		Status:            ConflictStageStateReady,
		Meta:              stagedMeta,
	}
	rawManifest, err := json.Marshal(manifest)
	if err != nil {
		t.Fatalf("marshal stage-manifest: %v", err)
	}
	writeTestBytes(t, filepath.Join(stagePath, "stage-manifest.json"), rawManifest)
	return stageName
}

func TestStartupMP4ElstDurationSelfHealAndConflictDismissal(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dataDir := filepath.Join(tmp, "data")
	cacheDir := filepath.Join(tmp, "cache")
	loc := appdirs.Locations{
		AppName: "trace-test", Channel: "test", Mode: "test",
		DataDir: dataDir, DefaultCacheDir: cacheDir,
		CredentialsDir: filepath.Join(dataDir, "credentials"), LogsDir: filepath.Join(dataDir, "logs"),
	}
	if err := appdirs.EnsureDirectories(loc); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := settings.Open(filepath.Join(dataDir, "settings.json"), cacheDir); err != nil {
		t.Fatal(err)
	}
	// Pre-seed all other Phase 1/2 markers so only mp4_elst_duration_backfill_v1 runs.
	preMarkers := selfHealFile{
		Version: selfHealSchemaVersion,
		Markers: map[string]SelfHealMarkerRecord{
			selfHealMarkerSwapV1:                               {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerHashMismatchLocalModifiedV1:          {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerMediaIDOfflineBackfillV2:             {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerBiliVideoTextHistoryBackfillV1:       {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerStockQualityRecheckSeedV1:            {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerStockBiliProbedRecheckSeedV1:         {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerStockDyWbRetryRecheckSeedV1:          {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerWeiboBlockedCardCoverV1:              {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerDouyinStory25BackfillV1:              {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerWeiboVideoValidationBackfillV1:       {CompletedAt: "2026-12-10T00:00:00Z"},
			selfHealMarkerStockXUnidentifiedQuoteRecheckSeedV1: {CompletedAt: "2026-12-10T00:00:00Z"},
		},
	}
	if err := storage.WriteJSONAtomic(filepath.Join(dataDir, selfHealFileName), preMarkers, 0o600); err != nil {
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

	mp4_3s := makeSelfHealPreRollElstMP4(t, 3.065, 3.0, 3.065)
	mp4_31s := makeSelfHealPreRollElstMP4(t, 31.480, 3.0, 31.533)
	mp4_78s := makeSelfHealPreRollElstMP4(t, 77.857, 3.0, 77.899)
	mp4_plain30s := makeSelfHealPlainDurationMP4(t, 30.0)

	seedXSingleVideo := func(rawID, mediaID, text string, storedDur int, payload []byte) library.ItemMetadata {
		t.Helper()
		itemDir := filepath.Join(cacheDir, "x", "3001", "posts", rawID)
		writeTestBytes(t, filepath.Join(itemDir, "video.mp4"), payload)
		meta := library.ItemMetadata{
			Version: 1, Site: "x", Kind: "dynamic", ID: "x:dynamic:" + rawID, RawID: rawID,
			Status: "complete", Title: text, Text: text, Desc: text, Duration: storedDur, PubTs: 1700000300,
			Author:      library.ItemAuthor{Site: "x", UID: "3001", Name: "合成X作者"},
			AssetIDs:    []string{mediaID},
			DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", MediaID: mediaID, Width: 1280, Height: 720, QualityName: "1080P"},
			Media: []library.MediaFile{
				{Role: "video", Path: "video.mp4", Bytes: int64(len(payload)), SHA256: sha256HexSelfHealTest(payload), Duration: storedDur, Width: 1280, Height: 720},
			},
		}
		saved, sErr := libStore.SaveItem(itemDir, meta)
		if sErr != nil {
			db.Close()
			t.Fatalf("SaveItem %s: %v", rawID, sErr)
		}
		return saved
	}

	// False-positive elst cases mirroring real +3s bugs (incl. 34->32 vs 31 rounding case).
	fp3 := seedXSingleVideo("479001", "7_479001", "合成短片正文一", 6, mp4_3s)
	fp31 := seedXSingleVideo("479002", "7_479002", "合成中片正文二", 34, mp4_31s)
	fp78 := seedXSingleVideo("479003", "7_479003", "合成长片正文三", 81, mp4_78s)

	// Multi-page NotePages video with elst pre-roll (no conflict, duration must still repair).
	npDir := filepath.Join(cacheDir, "x", "3001", "posts", "479004")
	writeTestBytes(t, filepath.Join(npDir, "images", "01.mp4"), mp4_78s)
	npSaved, err := libStore.SaveItem(npDir, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "x:dynamic:479004", RawID: "479004",
		Status: "complete", Title: "合成多页视频", Text: "合成多页视频", Desc: "合成多页视频", PubTs: 1700000304,
		Author:   library.ItemAuthor{Site: "x", UID: "3001", Name: "合成X作者"},
		AssetIDs: []string{"7_479004"},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "video", Video: "images/01.mp4", MediaID: "7_479004", Duration: 81},
		},
		Media: []library.MediaFile{
			{Role: "video", Path: "images/01.mp4", Bytes: int64(len(mp4_78s)), SHA256: sha256HexSelfHealTest(mp4_78s), Duration: 81},
		},
	})
	if err != nil {
		db.Close()
		t.Fatalf("SaveItem notePages: %v", err)
	}

	// 4 genuine conflicts that MUST stay pending with stage dirs intact:
	realDiffMediaID := seedXSingleVideo("479101", "7_479101_v1", "同正文但换源视频", 81, mp4_78s)
	realDiffText := seedXSingleVideo("479102", "7_479102", "原始正文未被编辑", 81, mp4_78s)
	realDiffEditCount := seedXSingleVideo("479103", "7_479103", "同正文有新编辑计数", 81, mp4_78s)
	realDurChange := seedXSingleVideo("479104", "7_479104", "普通非elst真实时长变更", 30, mp4_plain30s)

	// Seed a failed [conflict] download task for fp78 so we verify task cleanup too.
	_, err = db.Exec(`INSERT INTO download_tasks (task_id, site, kind, source, target_id, title, status, error_kind, error_message, item_key, item_dir, created_at, updated_at)
		VALUES (?, 'x', 'dynamic', 'queue', ?, ?, 'failed', 'conflict', 'conflict detected', ?, ?, '2026-12-15T10:00:00Z', '2026-12-15T10:00:00Z')`,
		"task-elst-cf-479003", fp78.RawID, fp78.Title, fp78.ItemKey, fp78.ItemDir)
	if err != nil {
		db.Close()
		t.Fatalf("seed conflict task: %v", err)
	}
	_ = db.Close()

	makeDurationConflict := func(meta library.ItemMetadata, remMediaID string, remEditCount, oldDur, remDur int, remText string) (cacheConflictRecord, string) {
		cid := makeConflictID(meta.ItemKey)
		fp := download.WorkConflictFingerprint("x", "video", meta.RawID, []string{remMediaID}, remEditCount, 0, remDur, remText)
		stageDir := seedConflictStageDirForTest(t, meta, cid, fp)
		return cacheConflictRecord{
			ID:                cid,
			ItemKey:           meta.ItemKey,
			Site:              "x",
			Kind:              "dynamic",
			TargetID:          meta.RawID,
			Title:             meta.Title,
			DetectedAt:        "2026-12-15T12:00:00Z",
			Origin:            "full_cache",
			ReasonKind:        ConflictReasonMedia,
			LocalSummary:      fmt.Sprintf("单段视频（1080P，时长 %d 秒）", oldDur),
			RemoteSummary:     fmt.Sprintf("源站当前视频 1080P（视频时长变更（%ds -> %ds））", oldDur, remDur),
			RemoteFingerprint: fp,
			State:             ConflictStatePending,
			StageState:        ConflictStageStateReady,
			StageDirName:      stageDir,
			StagedFingerprint: fp,
		}, filepath.Join(meta.ItemDir, stageDir)
	}

	cFP3, stageFP3 := makeDurationConflict(fp3, "7_479001", 0, 6, 3, fp3.Text)
	cFP31, stageFP31 := makeDurationConflict(fp31, "7_479002", 0, 34, 31, fp31.Text)
	cFP78, stageFP78 := makeDurationConflict(fp78, "7_479003", 0, 81, 78, fp78.Text)
	cRealID, stageRealID := makeDurationConflict(realDiffMediaID, "7_479101_v2", 0, 81, 78, realDiffMediaID.Text)
	cRealText, stageRealText := makeDurationConflict(realDiffText, "7_479102", 0, 81, 78, "远端作者改写后的新正文")
	cRealEdit, stageRealEdit := makeDurationConflict(realDiffEditCount, "7_479103", 1, 81, 78, realDiffEditCount.Text)
	cRealDur, stageRealDur := makeDurationConflict(realDurChange, "7_479104", 0, 30, 60, realDurChange.Text)

	conflictsDoc, _ := json.Marshal(cacheConflictsFile{
		Version:   cacheConflictsSchemaVersion,
		Conflicts: []cacheConflictRecord{cFP3, cFP31, cFP78, cRealID, cRealText, cRealEdit, cRealDur},
	})
	writeTestBytes(t, filepath.Join(dataDir, cacheConflictsFileName), conflictsDoc)

	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: now},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	bClosed := false
	defer func() {
		if !bClosed {
			_ = b.Close()
		}
	}()
	waitCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := b.WaitBackgroundSelfHeal(waitCtx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	// 1. Verify durations repaired on elst items (including NotePages) and untouched on plain 30s item.
	for _, tc := range []struct {
		key      string
		wantDur  int
		repaired bool
	}{
		{fp3.ItemKey, 3, true},
		{fp31.ItemKey, 32, true},
		{fp78.ItemKey, 78, true},
		{realDiffMediaID.ItemKey, 78, true},
		{realDiffText.ItemKey, 78, true},
		{realDiffEditCount.ItemKey, 78, true},
		{realDurChange.ItemKey, 30, false},
	} {
		got, ok, gErr := b.lib.GetItem(tc.key)
		if gErr != nil || !ok {
			t.Fatalf("GetItem(%s): ok=%v err=%v", tc.key, ok, gErr)
		}
		if got.Duration != tc.wantDur {
			t.Fatalf("%s: Duration = %d, want %d", tc.key, got.Duration, tc.wantDur)
		}
		if got.Media[0].Duration != tc.wantDur {
			t.Fatalf("%s: Media[0].Duration = %d, want %d", tc.key, got.Media[0].Duration, tc.wantDur)
		}
		hasRec := false
		for _, rr := range got.RepairRecords {
			if rr.Action == "fixed_elst_duration" {
				hasRec = true
			}
		}
		if hasRec != tc.repaired {
			t.Fatalf("%s: has fixed_elst_duration = %v, want %v", tc.key, hasRec, tc.repaired)
		}
	}
	gotNP, ok, err := b.lib.GetItem(npSaved.ItemKey)
	if err != nil || !ok || len(gotNP.NotePages) != 1 || gotNP.NotePages[0].Duration != 78 || gotNP.Media[0].Duration != 78 {
		t.Fatalf("NotePages elst repair failed: ok=%v err=%v pages=%+v media=%+v", ok, err, gotNP.NotePages, gotNP.Media)
	}

	// 2. Verify ONLY the 3 exact-match false conflicts were dismissed and all 4 genuine conflicts remain.
	remaining, err := b.ListCacheConflicts()
	if err != nil {
		t.Fatalf("ListCacheConflicts: %v", err)
	}
	var remKeys []string
	for _, c := range remaining {
		remKeys = append(remKeys, c.ItemKey)
	}
	slices.Sort(remKeys)
	wantKeys := []string{realDiffMediaID.ItemKey, realDiffText.ItemKey, realDiffEditCount.ItemKey, realDurChange.ItemKey}
	slices.Sort(wantKeys)
	if !slices.Equal(remKeys, wantKeys) {
		t.Fatalf("remaining conflicts = %v, want %v", remKeys, wantKeys)
	}

	// 3. Verify dismissed stage dirs were deleted while genuine conflict stage dirs remain intact.
	for _, removedDir := range []string{stageFP3, stageFP31, stageFP78} {
		if _, statErr := os.Stat(removedDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected dismissed conflict stage dir to be removed: %s (err=%v)", removedDir, statErr)
		}
	}
	for _, keptDir := range []string{stageRealID, stageRealText, stageRealEdit, stageRealDur} {
		if _, statErr := os.Stat(keptDir); statErr != nil {
			t.Fatalf("expected genuine conflict stage dir to remain intact: %s (err=%v)", keptDir, statErr)
		}
	}

	// 4. Verify conflict download task for dismissed conflict was cleaned up.
	tasks, err := b.dl.ListTasksSummary()
	if err != nil {
		t.Fatalf("ListTasksSummary: %v", err)
	}
	for _, tk := range tasks {
		if tk.TaskID == "task-elst-cf-479003" {
			t.Fatalf("expected dismissed conflict task to be cleaned up, still present: %+v", tk)
		}
	}

	// 5. Verify marker and stats persisted cleanly, and trace.log is sanitized.
	rec, ok := b.selfHeal.marker(selfHealMarkerMP4ElstDurationBackfillV1)
	if !ok {
		t.Fatal("missing mp4_elst_duration_backfill_v1 marker")
	}
	if rec.Stats["repaired"] != 7 || rec.Stats["conflictsResolved"] != 3 {
		t.Fatalf("unexpected marker stats: %+v (want repaired=7 conflictsResolved=3)", rec.Stats)
	}
	rawLog, err := os.ReadFile(filepath.Join(loc.LogsDir, "trace.log"))
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	logStr := string(rawLog)
	for _, want := range []string{
		"self-heal mp4_elst_duration_backfill_v1 summary: repaired=7 conflictsResolved=3",
		"conflicts.dismissed_elst count=3",
	} {
		if !strings.Contains(logStr, want) {
			t.Fatalf("trace.log missing %q:\n%s", want, logStr)
		}
	}
	for _, forbidden := range []string{cacheDir, fp78.Title, fp78.RawID, "REDACTED_LOG_LINE"} {
		if strings.Contains(logStr, forbidden) {
			t.Fatalf("trace.log contained forbidden string %q:\n%s", forbidden, logStr)
		}
	}
	if err := b.Close(); err != nil {
		t.Fatalf("Close first backend: %v", err)
	}
	bClosed = true

	// 6. Restart second backend to verify idempotency (marker skips pass, no duplicate RepairRecords).
	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: now.Add(time.Hour)},
	})
	if err != nil {
		t.Fatalf("NewBackend restart: %v", err)
	}
	defer b2.Close()
	if err := b2.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal restart: %v", err)
	}
	gotAgain, ok, err := b2.lib.GetItem(fp78.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem after restart: ok=%v err=%v", ok, err)
	}
	elstRecCount := 0
	for _, rr := range gotAgain.RepairRecords {
		if rr.Action == "fixed_elst_duration" {
			elstRecCount++
		}
	}
	if elstRecCount != 1 {
		t.Fatalf("expected exactly 1 fixed_elst_duration repair record after restart, got %d", elstRecCount)
	}
}

func TestAutoReconcileConflictDismissalsCleanStageDirs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	b, _, cacheDir := newIdleSelfHealTestBackend(t, now)

	// 1. reconcileLiveNonConflictMedia
	dir1 := filepath.Join(cacheDir, "x", "4001", "posts", "479201")
	item1, err := b.lib.SaveItem(dir1, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "x:dynamic:479201", RawID: "479201",
		Status: "complete", Title: "非冲突媒体", Text: "非冲突媒体", PubTs: 1700000401,
		Author: library.ItemAuthor{Site: "x", UID: "4001", Name: "作者1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fp1 := download.WorkConflictFingerprint("x", "dynamic", "479201", []string{"3_a"}, 0, 1, 0, "非冲突媒体")
	stage1Name := seedConflictStageDirForTest(t, item1, makeConflictID(item1.ItemKey), fp1)
	rec1, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: item1.ItemKey, Site: "x", Kind: "dynamic", TargetID: "479201", Title: item1.Title,
		ReasonKind: ConflictReasonMedia, LocalSummary: "local", RemoteSummary: "remote",
		RemoteFingerprint: fp1, StageState: ConflictStageStateReady, StageDirName: stage1Name, StagedFingerprint: fp1,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.stashConflictPrefetch(item1.ItemKey, fp1, conflictPrefetchedPayload{Site: site.X})
	if !b.reconcileLiveNonConflictMedia(rec1) {
		t.Fatal("reconcileLiveNonConflictMedia returned false")
	}
	if _, statErr := os.Stat(filepath.Join(item1.ItemDir, stage1Name)); !os.IsNotExist(statErr) {
		t.Fatalf("reconcileLiveNonConflictMedia leaked stage dir %s (err=%v)", stage1Name, statErr)
	}
	if _, stillPrefetched := b.conflictPrefetch.Take(item1.ItemKey, fp1); stillPrefetched {
		t.Fatal("reconcileLiveNonConflictMedia did not clear conflictPrefetch")
	}

	// 2. dismissMediaConflictsExplainedByLocalIDs
	dir2 := filepath.Join(cacheDir, "weibo", "4002", "posts", "479202")
	mp4 := makeSelfHealMP4(t, 60)
	writeTestBytes(t, filepath.Join(dir2, "video.mp4"), mp4)
	item2, err := b.lib.SaveItem(dir2, library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "weibo:dynamic:479202", RawID: "479202",
		Status: "complete", Title: "缺ID媒体", Text: "缺ID媒体正文", Duration: 2, PubTs: 1700000402,
		Author:      library.ItemAuthor{Site: "weibo", UID: "4002", Name: "作者2"},
		AssetIDs:    []string{"1034:4792020000000001"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", MediaID: "1034:4792020000000001"},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4)), SHA256: sha256HexSelfHealTest(mp4)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fp2 := download.WorkConflictFingerprint("weibo", "video", "479202", []string{"1034:4792020000000001"}, 0, 0, 2, "缺ID媒体正文")
	stage2Name := seedConflictStageDirForTest(t, item2, makeConflictID(item2.ItemKey), fp2)
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: item2.ItemKey, Site: "weibo", Kind: "dynamic", TargetID: "479202", Title: item2.Title,
		ReasonKind: ConflictReasonMedia, LocalSummary: "local",
		RemoteSummary:     "源站当前视频 1080p（旧清单缺少媒体标识，无法确认视频是否同源，已保护本地原文件）",
		RemoteFingerprint: fp2, StageState: ConflictStageStateReady, StageDirName: stage2Name, StagedFingerprint: fp2,
	}); err != nil {
		t.Fatal(err)
	}
	b.stashConflictPrefetch(item2.ItemKey, fp2, conflictPrefetchedPayload{Site: site.Weibo})
	if n := b.dismissMediaConflictsExplainedByLocalIDs(); n != 1 {
		t.Fatalf("dismissMediaConflictsExplainedByLocalIDs = %d, want 1", n)
	}
	if _, statErr := os.Stat(filepath.Join(item2.ItemDir, stage2Name)); !os.IsNotExist(statErr) {
		t.Fatalf("dismissMediaConflictsExplainedByLocalIDs leaked stage dir %s (err=%v)", stage2Name, statErr)
	}
	if _, stillPrefetched := b.conflictPrefetch.Take(item2.ItemKey, fp2); stillPrefetched {
		t.Fatal("dismissMediaConflictsExplainedByLocalIDs did not clear conflictPrefetch")
	}

	// 3. reconcileLiveLegacyTextConflict
	dir3 := filepath.Join(cacheDir, "weibo", "4003", "posts", "479203")
	item3, err := b.lib.SaveItem(dir3, library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "weibo:dynamic:479203", RawID: "479203",
		Status: "complete", Title: "旧超链正文", Text: "合成超话 (https://example.invalid/topic) 测试文本", PubTs: 1700000403,
		Author: library.ItemAuthor{Site: "weibo", UID: "4003", Name: "作者3"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fp3 := download.WorkConflictFingerprint("weibo", "dynamic", "479203", nil, 0, 0, 0, "合成超话 测试文本")
	stage3Name := seedConflictStageDirForTest(t, item3, makeConflictID(item3.ItemKey), fp3)
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: item3.ItemKey, Site: "weibo", Kind: "dynamic", TargetID: "479203", Title: item3.Title,
		ReasonKind: ConflictReasonText, LocalSummary: "local", RemoteSummary: "remote",
		RemoteFingerprint: fp3, StageState: ConflictStageStateReady, StageDirName: stage3Name, StagedFingerprint: fp3,
	}); err != nil {
		t.Fatal(err)
	}
	b.stashConflictPrefetch(item3.ItemKey, fp3, conflictPrefetchedPayload{Site: site.Weibo})
	if _, ok := b.reconcileLiveLegacyTextConflict(item3.ItemKey, nil); !ok {
		t.Fatal("reconcileLiveLegacyTextConflict returned false")
	}
	if _, statErr := os.Stat(filepath.Join(item3.ItemDir, stage3Name)); !os.IsNotExist(statErr) {
		t.Fatalf("reconcileLiveLegacyTextConflict leaked stage dir %s (err=%v)", stage3Name, statErr)
	}
	if _, stillPrefetched := b.conflictPrefetch.Take(item3.ItemKey, fp3); stillPrefetched {
		t.Fatal("reconcileLiveLegacyTextConflict did not clear conflictPrefetch")
	}

	// 4. reconcileLiveBilibiliDupVideosConflict
	dir4 := filepath.Join(cacheDir, "bilibili", "4004", "dynamics", "479204")
	item4, err := b.lib.SaveItem(dir4, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "dynamic:479204", RawID: "479204",
		Status: "complete", Title: "B站重复视频引用", Text: "B站重复视频引用", PubTs: 1700000404,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 4004, UID: "4004", Name: "作者4"},
		Videos: []string{"video:BV1SynthDup001", "video:BV1SynthDup001"},
	})
	if err != nil {
		t.Fatal(err)
	}
	fp4 := download.BilibiliDynamicConflictFingerprint("479204", nil, []string{"video:BV1SynthDup001"}, item4.Title, item4.Text)
	stage4Name := seedConflictStageDirForTest(t, item4, makeConflictID(item4.ItemKey), fp4)
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: item4.ItemKey, Site: "bilibili", Kind: "dynamic", TargetID: "479204", Title: item4.Title,
		ReasonKind: ConflictReasonMedia, LocalSummary: "local", RemoteSummary: "remote",
		RemoteFingerprint: fp4, StageState: ConflictStageStateReady, StageDirName: stage4Name, StagedFingerprint: fp4,
	}); err != nil {
		t.Fatal(err)
	}
	b.stashConflictPrefetch(item4.ItemKey, fp4, conflictPrefetchedPayload{Site: site.Bilibili})
	if _, ok := b.reconcileLiveBilibiliDupVideosConflict(item4.ItemKey); !ok {
		t.Fatal("reconcileLiveBilibiliDupVideosConflict returned false")
	}
	if _, statErr := os.Stat(filepath.Join(item4.ItemDir, stage4Name)); !os.IsNotExist(statErr) {
		t.Fatalf("reconcileLiveBilibiliDupVideosConflict leaked stage dir %s (err=%v)", stage4Name, statErr)
	}
	if _, stillPrefetched := b.conflictPrefetch.Take(item4.ItemKey, fp4); stillPrefetched {
		t.Fatal("reconcileLiveBilibiliDupVideosConflict did not clear conflictPrefetch")
	}
}

func TestConflictObservabilityLogsSanitized(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	b, _, _ := newIdleSelfHealTestBackend(t, now)

	const secretTitle = "私密敏感标题不应进日志"
	rec, changed, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "x:dynamic:479301",
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          "479301",
		Title:             secretTitle,
		Origin:            "full_cache",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "单段视频（1080P，时长 81 秒）",
		RemoteSummary:     "源站当前视频 1080P（视频时长变更（81s -> 78s））",
		RemoteFingerprint: "fp_elst_obs_01",
	})
	if err != nil || !changed {
		t.Fatalf("recordOrUpdate create: changed=%v err=%v", changed, err)
	}

	// Update with newer fingerprint to exercise action=updated.
	rec2, changed2, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           rec.ItemKey,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          "479301",
		Title:             secretTitle,
		Origin:            "full_cache",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "单段视频（1080P，时长 81 秒）",
		RemoteSummary:     "源站当前视频 1080P（视频时长变更（81s -> 70s））",
		RemoteFingerprint: "fp_elst_obs_02",
	})
	if err != nil || !changed2 {
		t.Fatalf("recordOrUpdate update: changed=%v err=%v", changed2, err)
	}

	// Exercise deferred and failed stage error logging.
	_, _, _ = b.conflicts.markStageDownloading(rec2.ID)
	_ = b.handleConflictStageError(context.Background(), rec2, site.X, false, "", false, &site.Error{
		Kind:    site.ErrKindRateLimited,
		Message: "rate limited https://api.x.com/secret?auth_token=TOPSECRET",
	})
	_, _, _ = b.conflicts.markStageDownloading(rec2.ID)
	_ = b.handleConflictStageError(context.Background(), rec2, site.X, true, "", false, &site.Error{
		Kind:    site.ErrKindUnavailable,
		Message: "deleted https://x.com/private/status/479301?token=TOPSECRET",
	})

	// Verify stage_ready format line survives sanitizeLogLine unmodified too.
	readyLine := fmt.Sprintf("conflicts.stage_ready site=%s id=%s status=%s degraded=%v files=%d bytes=%d missing=%d manual=%v",
		"x", rec2.ID, ConflictStageStateReady, false, 2, int64(123456), 0, false)
	if got := b.sanitizeLogLine(readyLine); got != readyLine {
		t.Fatalf("sanitizeLogLine altered stage_ready line:\ngot:  %q\nwant: %q", got, readyLine)
	}

	rawLog, err := os.ReadFile(filepath.Join(b.loc.LogsDir, "trace.log"))
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	logStr := string(rawLog)
	for _, want := range []string{
		fmt.Sprintf("conflicts.recorded action=created site=x id=%s kind=dynamic reason=media_changed origin=full_cache stage=pending", rec.ID),
		fmt.Sprintf("conflicts.recorded action=updated site=x id=%s kind=dynamic reason=media_changed origin=full_cache stage=pending", rec2.ID),
		fmt.Sprintf("conflicts.stage_deferred site=x id=%s errKind=rate_limited manual=false", rec2.ID),
		fmt.Sprintf("conflicts.stage_failed site=x id=%s errKind=unavailable degraded=true fallback=false manual=true", rec2.ID),
	} {
		if !strings.Contains(logStr, want) {
			t.Fatalf("trace.log missing %q:\n%s", want, logStr)
		}
	}
	for _, forbidden := range []string{secretTitle, "TOPSECRET", "https://", "479301", "REDACTED_LOG_LINE"} {
		if strings.Contains(logStr, forbidden) {
			t.Fatalf("trace.log leaked forbidden text %q:\n%s", forbidden, logStr)
		}
	}
}
