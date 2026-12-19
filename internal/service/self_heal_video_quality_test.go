package service

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/testutil"
)

func makeSelfHealMP4WithDims(t *testing.T, frames, width, height int) []byte {
	t.Helper()
	raw := makeSelfHealMP4(t, frames)
	parsed, err := mp4.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile base MP4: %v", err)
	}
	for _, trak := range parsed.Moov.Traks {
		if trak.Mdia != nil && trak.Mdia.Hdlr != nil && trak.Mdia.Hdlr.HandlerType == "vide" && trak.Tkhd != nil {
			trak.Tkhd.Width = mp4.Fixed32(uint32(width) << 16)
			trak.Tkhd.Height = mp4.Fixed32(uint32(height) << 16)
		}
	}
	var out bytes.Buffer
	if err := parsed.Encode(&out); err != nil {
		t.Fatalf("Encode dims MP4: %v", err)
	}
	return out.Bytes()
}

func TestVideoQualityMetadataBackfillHelpers(t *testing.T) {
	t.Parallel()

	tierCases := []struct {
		in   string
		want int
	}{
		{"normal_720_0", 720},
		{"lower_540_0", 540},
		{"adapt_lowest_1440_1", 1440},
		{"adapt_lowest_4_1", 0},
		{"1080P", 1080},
		{"1080P60", 1080},
		{"1080P 60fps", 1080},
		{"72060", 0},
		{"2K HDR", 1440},
		{"4K", 2160},
		{"原画", 0},
		{"gear_1234k5", 0},
	}
	for _, tc := range tierCases {
		if got := parseExplicitVideoTierToken(tc.in); got != tc.want {
			t.Errorf("parseExplicitVideoTierToken(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}

	contradictCases := []struct {
		name string
		vi   library.DouyinVideoInfo
		want bool
	}{
		{"normal_720 labeled 1080P", library.DouyinVideoInfo{Gear: "normal_720_0", QualityName: "1080P"}, true},
		{"normal_540 labeled 720P", library.DouyinVideoInfo{Gear: "normal_540_0", QualityName: "720P"}, true},
		{"lower_720 labeled 2K", library.DouyinVideoInfo{Gear: "lower_720_0", QualityName: "2K"}, true},
		{"consistent 720", library.DouyinVideoInfo{Gear: "normal_720_0", QualityName: "720P"}, false},
		{"higher gear lower label", library.DouyinVideoInfo{Gear: "adapt_lowest_1440_1", QualityName: "720P"}, false},
		{"non-tier gear name", library.DouyinVideoInfo{Gear: "adapt_lowest_4_1", QualityName: "1080P"}, false},
		{"original gear", library.DouyinVideoInfo{Gear: "original", QualityName: "原画"}, false},
		{"original quality label", library.DouyinVideoInfo{Gear: "normal_720_0", QualityName: "原画 (1080P)"}, false},
	}
	for _, tc := range contradictCases {
		if got := douyinGearContradictsQualityName(&tc.vi); got != tc.want {
			t.Errorf("%s: douyinGearContradictsQualityName = %v, want %v", tc.name, got, tc.want)
		}
	}

	pubAt := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pre72hPart := library.VideoPartRecord{
		CID: 101, Page: 1, File: "P01.mp4",
		Available: library.PartAvailableInfo{ProbedAt: pubAt.Add(2 * time.Hour).Format(time.RFC3339)},
	}
	post72hPart := library.VideoPartRecord{
		CID: 101, Page: 1, File: "P01.mp4",
		Available: library.PartAvailableInfo{ProbedAt: pubAt.Add(80 * time.Hour).Format(time.RFC3339)},
	}
	baseBili := library.ItemMetadata{
		Site: "bilibili", Kind: "video", ID: "video:BV1SynthTest1", PubTs: pubAt.Unix(),
		QualityRecheckedAt: pubAt.Add(96 * time.Hour).Format(time.RFC3339),
		Parts:              []library.VideoPartRecord{pre72hPart},
	}
	if !bilibiliNeedsPrematureQualityRecheckRelease(baseBili) {
		t.Fatal("expected premature QualityRecheckedAt with ProbedAt<PubTs+72h to trigger release")
	}
	postMeta := baseBili
	postMeta.Parts = []library.VideoPartRecord{post72hPart}
	if bilibiliNeedsPrematureQualityRecheckRelease(postMeta) {
		t.Fatal("valid post-72h ProbedAt must NOT trigger release")
	}
	emptyQR := baseBili
	emptyQR.QualityRecheckedAt = ""
	if bilibiliNeedsPrematureQualityRecheckRelease(emptyQR) {
		t.Fatal("empty QualityRecheckedAt must NOT trigger release")
	}
	skipped := baseBili
	skipped.SkipAutoRecheck = true
	skipped.SkipAutoRecheckVersion = library.BilibiliVideoStandardVersion
	if bilibiliNeedsPrematureQualityRecheckRelease(skipped) {
		t.Fatal("SkipAutoRecheck item must NOT trigger release")
	}
	legacy := baseBili
	legacy.ID = "legacy_synth_1"
	if bilibiliNeedsPrematureQualityRecheckRelease(legacy) {
		t.Fatal("legacy synthetic import must NOT trigger release")
	}
}

func seedSelfHealPreMarkersExceptVideoQuality(t *testing.T, dataDir string, at time.Time) {
	t.Helper()
	ts := at.Format(time.RFC3339)
	f := selfHealFile{
		Version: selfHealSchemaVersion,
		Markers: map[string]SelfHealMarkerRecord{
			selfHealMarkerSwapV1:                               {CompletedAt: ts},
			selfHealMarkerHashMismatchLocalModifiedV1:          {CompletedAt: ts},
			selfHealMarkerMediaIDOfflineBackfillV2:             {CompletedAt: ts},
			selfHealMarkerBiliVideoTextHistoryBackfillV1:       {CompletedAt: ts},
			selfHealMarkerStockQualityRecheckSeedV1:            {CompletedAt: ts},
			selfHealMarkerStockBiliProbedRecheckSeedV1:         {CompletedAt: ts},
			selfHealMarkerStockDyWbRetryRecheckSeedV1:          {CompletedAt: ts},
			selfHealMarkerWeiboBlockedCardCoverV1:              {CompletedAt: ts},
			selfHealMarkerDouyinStory25BackfillV1:              {CompletedAt: ts},
			selfHealMarkerWeiboVideoValidationBackfillV1:       {CompletedAt: ts},
			selfHealMarkerStockXUnidentifiedQuoteRecheckSeedV1: {CompletedAt: ts},
			selfHealMarkerMP4ElstDurationBackfillV1:            {CompletedAt: ts},
		},
	}
	if err := storage.WriteJSONAtomic(filepath.Join(dataDir, selfHealFileName), f, 0o600); err != nil {
		t.Fatalf("write pre-markers self-heal.json: %v", err)
	}
}

func TestVideoQualityMetadataBackfillPassEndToEnd(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	pubOld := now.Add(-10 * 24 * time.Hour)
	loc, _ := newSelfHealTestLocations(t)
	cacheDir := loc.DefaultCacheDir

	mp4HD := makeSelfHealMP4WithDims(t, 60, 1920, 1080)
	mp4HDSha := sha256HexSelfHealTest(mp4HD)
	mp4720 := makeSelfHealMP4WithDims(t, 60, 720, 1280)
	mp4720Sha := sha256HexSelfHealTest(mp4720)
	mp4540 := makeSelfHealMP4WithDims(t, 60, 1152, 576)
	mp4540Sha := sha256HexSelfHealTest(mp4540)

	// Verify baseline probed metrics from the synthetic MP4 fixtures.
	probeDir := t.TempDir()
	probePath := filepath.Join(probeDir, "hd.mp4")
	writeTestBytes(t, probePath, mp4HD)
	hdSum, err := download.InspectMP4StructureContext(context.Background(), probePath)
	if err != nil || hdSum.FPS <= 0 || hdSum.Bitrate <= 0 || hdSum.Width != 1920 || hdSum.Height != 1080 {
		t.Fatalf("unexpected synthetic HD MP4 summary: %+v err=%v", hdSum, err)
	}

	db, _, _, err := storage.OpenSQLite(filepath.Join(loc.DataDir, "library.db"))
	testutil.NoError(t, err)
	libStore, err := library.OpenWithOptions(db, cacheDir, loc.DataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	save := func(dir string, meta library.ItemMetadata) library.ItemMetadata {
		t.Helper()
		saved, sErr := libStore.SaveItem(dir, meta)
		if sErr != nil {
			_ = db.Close()
			t.Fatalf("SaveItem(%s): %v", meta.ID, sErr)
		}
		return saved
	}

	// 1. X single video with fps=0 and nominal bitrate=2176000 (bitrate MUST stay 2176000).
	xSingleDir := filepath.Join(cacheDir, "x", "1001", "videos", "1900000000000000001")
	writeTestBytes(t, filepath.Join(xSingleDir, "video.mp4"), mp4HD)
	xSingle := save(xSingleDir, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "video", ID: "1900000000000000001", Status: "complete",
		Title: "X Single FPS Backfill", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "x", UID: "1001", Name: "XSynth"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 1920, Height: 1080, FPS: 0, Bitrate: 2176000, Codec: "avc"},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	// 1b. X mixed note video page with fps=0 (nominal Bitrate preserved).
	xNoteDir := filepath.Join(cacheDir, "x", "1001", "dynamics", "1900000000000000002")
	writeTestBytes(t, filepath.Join(xNoteDir, "images", "01.mp4"), mp4HD)
	xNote := save(xNoteDir, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "1900000000000000002", Status: "complete",
		Title: "X Note FPS Backfill", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "x", UID: "1001", Name: "XSynth"},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", Video: "images/01.mp4",
			VideoInfo: &library.DouyinVideoInfo{File: "images/01.mp4", Width: 1920, Height: 1080, FPS: 0, Bitrate: 950000, Codec: "avc"},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "images/01.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	// 2. Douyin single video with fps=0 and consistent gear + permanent preflight_not_better (FPS filled; MUST NOT be released!).
	dySingleDir := filepath.Join(cacheDir, "douyin", "sec_synth_1", "works", "7000000000000000101")
	writeTestBytes(t, filepath.Join(dySingleDir, "video.mp4"), mp4HD)
	dySingleQR := pubOld.Add(48 * time.Hour).Format(time.RFC3339)
	dySingle := save(dySingleDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7000000000000000101", Status: "complete",
		Title: "Douyin FPS Backfill", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: dySingleQR,
		Author:             library.ItemAuthor{Site: "douyin", UID: "sec_synth_1", Name: "DySynth"},
		DouyinVideo: &library.DouyinVideoInfo{
			File: "video.mp4", Gear: "normal_1080_0", QualityName: "1080P",
			Width: 1920, Height: 1080, FPS: 0, Bitrate: 3100000, Codec: "avc",
			OriginalState:       "unavailable",
			OriginalStateReason: library.DouyinOriginalReasonPreflightNotBetter,
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	// 3. Douyin mixed note with motion page (VideoInfo==nil, still image 1080x1440) + video page (VideoInfo==nil).
	dyNoteDir := filepath.Join(cacheDir, "douyin", "sec_synth_1", "works", "7000000000000000102")
	writeTestBytes(t, filepath.Join(dyNoteDir, "images", "01_live.mp4"), mp4720)
	writeTestBytes(t, filepath.Join(dyNoteDir, "images", "02.mp4"), mp4HD)
	dyNote := save(dyNoteDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "dynamic", ID: "7000000000000000102", Status: "complete",
		Title: "Douyin Note VideoInfo Nil", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "douyin", UID: "sec_synth_1", Name: "DySynth"},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "motion", Image: "images/01.jpg", Motion: "images/01_live.mp4", Width: 1080, Height: 1440, VideoInfo: nil},
			{Index: 2, Kind: "video", Video: "images/02.mp4", VideoInfo: nil},
		},
		Media: []library.MediaFile{
			{Role: "motion", Path: "images/01_live.mp4", Bytes: int64(len(mp4720)), SHA256: mp4720Sha},
			{Role: "video", Path: "images/02.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha},
		},
	})

	// 4. Douyin Bug #1 videos:
	// (a) normal_720_0 mislabeled 1080P (1080x1920) with permanent preflight_not_better & QualityRecheckedAt.
	dyBug1Dir := filepath.Join(cacheDir, "douyin", "sec_synth_1", "works", "7000000000000000103")
	writeTestBytes(t, filepath.Join(dyBug1Dir, "video.mp4"), mp4720)
	dyBug1 := save(dyBug1Dir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7000000000000000103", Status: "complete",
		Title: "Douyin Bug 1 Trap", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: pubOld.Add(48 * time.Hour).Format(time.RFC3339),
		Author:             library.ItemAuthor{Site: "douyin", UID: "sec_synth_1", Name: "DySynth"},
		DouyinVideo: &library.DouyinVideoInfo{
			File: "video.mp4", Gear: "normal_720_0", QualityName: "1080P",
			Width: 1080, Height: 1920, FPS: 0, Bitrate: 0, Codec: "avc",
			OriginalState:       "unavailable",
			OriginalStateReason: library.DouyinOriginalReasonPreflightNotBetter,
			OriginalStateAt:     pubOld.Add(time.Hour).Format(time.RFC3339),
			OriginalRetryCount:  2,
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4720)), SHA256: mp4720Sha}},
	})

	// (b) normal_540_0 mislabeled 720P with actual 1152x576 MP4 -> repaired to 540P and released.
	dyBug1bDir := filepath.Join(cacheDir, "douyin", "sec_synth_1", "works", "7000000000000000106")
	writeTestBytes(t, filepath.Join(dyBug1bDir, "video.mp4"), mp4540)
	dyBug1b := save(dyBug1bDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7000000000000000106", Status: "complete",
		Title: "Douyin Bug 1 540P Trap", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: pubOld.Add(48 * time.Hour).Format(time.RFC3339),
		Author:             library.ItemAuthor{Site: "douyin", UID: "sec_synth_1", Name: "DySynth"},
		DouyinVideo: &library.DouyinVideoInfo{
			File: "video.mp4", Gear: "normal_540_0", QualityName: "720P",
			Width: 1280, Height: 720, FPS: 30, Bitrate: 1200000, Codec: "avc",
			OriginalState:       "unavailable",
			OriginalStateReason: library.DouyinOriginalReasonPreflightNotBetter,
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4540)), SHA256: mp4540Sha}},
	})

	// (c) normal_720_0 labeled 1080P whose on-disk MP4 is genuinely 1920x1080 -> disproved by probe, NOT released!
	dyBug1FalseDir := filepath.Join(cacheDir, "douyin", "sec_synth_1", "works", "7000000000000000107")
	writeTestBytes(t, filepath.Join(dyBug1FalseDir, "video.mp4"), mp4HD)
	dyBug1FalseQR := pubOld.Add(48 * time.Hour).Format(time.RFC3339)
	dyBug1False := save(dyBug1FalseDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7000000000000000107", Status: "complete",
		Title: "Douyin Gear Mismatch But True 1080P", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: dyBug1FalseQR,
		Author:             library.ItemAuthor{Site: "douyin", UID: "sec_synth_1", Name: "DySynth"},
		DouyinVideo: &library.DouyinVideoInfo{
			File: "video.mp4", Gear: "normal_720_0", QualityName: "1080P",
			Width: 1920, Height: 1080, FPS: 30, Bitrate: 3100000, Codec: "avc",
			OriginalState:       "unavailable",
			OriginalStateReason: library.DouyinOriginalReasonPreflightNotBetter,
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	// 5. Douyin legacy originalState="unavailable" && originalStateReason="" with QualityRecheckedAt set.
	dyLegacyDir := filepath.Join(cacheDir, "douyin", "sec_synth_1", "works", "7000000000000000104")
	writeTestBytes(t, filepath.Join(dyLegacyDir, "video.mp4"), mp4HD)
	dyLegacy := save(dyLegacyDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7000000000000000104", Status: "complete",
		Title: "Douyin Legacy Original Unavailable", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: pubOld.Add(48 * time.Hour).Format(time.RFC3339),
		Author:             library.ItemAuthor{Site: "douyin", UID: "sec_synth_1", Name: "DySynth"},
		DouyinVideo: &library.DouyinVideoInfo{
			File: "video.mp4", Gear: "normal_1080_0", QualityName: "1080P",
			Width: 1920, Height: 1080, FPS: 30, Bitrate: 3100000, Codec: "avc",
			OriginalState:       "unavailable",
			OriginalStateReason: "",
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	// 6. Bilibili real video with bitrate=0 AND Bug #6 premature QualityRecheckedAt while ProbedAt < PubTs+72h.
	biliBug6Dir := filepath.Join(cacheDir, "bilibili", "2001", "videos", "BV1QualHeal01")
	writeTestBytes(t, filepath.Join(biliBug6Dir, "P01.mp4"), mp4HD)
	biliBug6 := save(biliBug6Dir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "video:BV1QualHeal01", RawID: "BV1QualHeal01",
		Status: "complete", Title: "Bili Bitrate + Bug 6", PubTs: pubOld.Unix(),
		CachedAt:           pubOld.Add(time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: pubOld.Add(96 * time.Hour).Format(time.RFC3339),
		RecheckedAt:        pubOld.Add(96 * time.Hour).Format(time.RFC3339),
		Author:             library.ItemAuthor{Site: "bilibili", Mid: 2001, UID: "2001", Name: "BiliSynth"},
		Parts: []library.VideoPartRecord{{
			CID: 200101, Page: 1, File: "P01.mp4",
			Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080, Bitrate: 0, FrameRate: "30", Codecs: "avc1.640032"},
			Audio:     library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{BestVideo: 80, ProbedAt: pubOld.Add(2 * time.Hour).Format(time.RFC3339)},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	// 7. Bilibili healthy post-72h video (ProbedAt >= PubTs+72h, Bitrate > 0) -> MUST stay untouched & not seeded.
	biliHealthyDir := filepath.Join(cacheDir, "bilibili", "2001", "videos", "BV1QualGood02")
	writeTestBytes(t, filepath.Join(biliHealthyDir, "P01.mp4"), mp4HD)
	biliHealthyQR := pubOld.Add(96 * time.Hour).Format(time.RFC3339)
	biliHealthy := save(biliHealthyDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "video:BV1QualGood02", RawID: "BV1QualGood02",
		Status: "complete", Title: "Bili Healthy Post-72h", PubTs: pubOld.Unix(),
		CachedAt:           pubOld.Add(time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: biliHealthyQR,
		Author:             library.ItemAuthor{Site: "bilibili", Mid: 2001, UID: "2001", Name: "BiliSynth"},
		Parts: []library.VideoPartRecord{{
			CID: 200102, Page: 1, File: "P01.mp4",
			Video:     library.PartVideoInfo{Quality: 120, Width: 3840, Height: 2160, Bitrate: 8000000, FrameRate: "60", Codecs: "hev1"},
			Audio:     library.PartAudioInfo{Quality: 30251},
			Available: library.PartAvailableInfo{BestVideo: 120, ProbedAt: pubOld.Add(80 * time.Hour).Format(time.RFC3339)},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	// 7b. Bilibili young (<72h) video with premature QualityRecheckedAt -> clears QualityRecheckedAt, NOT seeded yet.
	pubYoung := now.Add(-12 * time.Hour)
	biliYoungDir := filepath.Join(cacheDir, "bilibili", "2001", "videos", "BV1QualYng03")
	writeTestBytes(t, filepath.Join(biliYoungDir, "P01.mp4"), mp4HD)
	biliYoung := save(biliYoungDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "video:BV1QualYng03", RawID: "BV1QualYng03",
		Status: "complete", Title: "Bili Young Premature QR", PubTs: pubYoung.Unix(),
		CachedAt:           pubYoung.Add(time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: pubYoung.Add(2 * time.Hour).Format(time.RFC3339),
		Author:             library.ItemAuthor{Site: "bilibili", Mid: 2001, UID: "2001", Name: "BiliSynth"},
		Parts: []library.VideoPartRecord{{
			CID: 200103, Page: 1, File: "P01.mp4",
			Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080, Bitrate: 3500000, FrameRate: "30", Codecs: "avc1"},
			Audio:     library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{BestVideo: 80, ProbedAt: pubYoung.Add(time.Hour).Format(time.RFC3339)},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	// 8. Weibo single video + mixed note video with bitrate=0 -> bitrate populated.
	wbDir := filepath.Join(cacheDir, "weibo", "3001", "videos", "5000000000000001")
	writeTestBytes(t, filepath.Join(wbDir, "video.mp4"), mp4HD)
	wbSingle := save(wbDir, library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "video", ID: "5000000000000001", Status: "complete",
		Title: "Weibo Bitrate Backfill", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "weibo", UID: "3001", Name: "WbSynth"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 1920, Height: 1080, FPS: 30, Bitrate: 0, Codec: "avc"},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})
	wbNoteDir := filepath.Join(cacheDir, "weibo", "3001", "dynamics", "5000000000000002")
	writeTestBytes(t, filepath.Join(wbNoteDir, "images", "01.mp4"), mp4HD)
	wbNote := save(wbNoteDir, library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5000000000000002", Status: "complete",
		Title: "Weibo Note Bitrate Backfill", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "weibo", UID: "3001", Name: "WbSynth"},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", Video: "images/01.mp4",
			VideoInfo: &library.DouyinVideoInfo{File: "images/01.mp4", Width: 1920, Height: 1080, FPS: 30, Bitrate: 0, Codec: "avc"},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "images/01.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	// 9. Exclusions: live item, archived snapshot, Bilibili legacy_* synthetic import, and SkipAutoRecheck Douyin Bug #1 item.
	liveDir := filepath.Join(cacheDir, "douyin", "sec_synth_1", "lives", "7000000000000000900")
	writeTestBytes(t, filepath.Join(liveDir, "part-001.mp4"), mp4HD)
	liveItem := save(liveDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "live", ID: "live:7000000000000000900", Status: "complete",
		Title: "Live Excluded", PubTs: pubOld.Unix(),
		Author:      library.ItemAuthor{Site: "douyin", UID: "sec_synth_1", Name: "DySynth"},
		DouyinVideo: &library.DouyinVideoInfo{File: "part-001.mp4", FPS: 0},
		Live:        &library.LiveRecordingInfo{RoomID: 7000000000000000900, RoomIDStr: "7000000000000000900"},
		Media:       []library.MediaFile{{Role: "live_segment", Path: "part-001.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	archDir := filepath.Join(cacheDir, "x", "1001", "videos", "1900000000000000001_v1")
	writeTestBytes(t, filepath.Join(archDir, "video.mp4"), mp4HD)
	archItem := save(archDir, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "video", ID: "1900000000000000001_v1", Status: "complete",
		ArchivedOf: xSingle.ItemKey, Title: "Archived Excluded", PubTs: pubOld.Unix(),
		Author:      library.ItemAuthor{Site: "x", UID: "1001", Name: "XSynth"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", FPS: 0, Bitrate: 1000000},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	biliLegacyDir := filepath.Join(cacheDir, "bilibili", "2001", "videos", "legacy_synth_import")
	writeTestBytes(t, filepath.Join(biliLegacyDir, "P01.mp4"), mp4HD)
	biliLegacy := save(biliLegacyDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "legacy_synth_import", Status: "complete",
		Title: "Legacy Synthetic Excluded", PubTs: pubOld.Unix(),
		QualityRecheckedAt: pubOld.Add(96 * time.Hour).Format(time.RFC3339),
		Author:             library.ItemAuthor{Site: "bilibili", Mid: 2001, UID: "2001", Name: "BiliSynth"},
		Parts: []library.VideoPartRecord{{
			CID: 0, Page: 1, File: "P01.mp4",
			Video:     library.PartVideoInfo{Quality: 0, Width: 1920, Height: 1080, Bitrate: 0},
			Available: library.PartAvailableInfo{ProbedAt: pubOld.Add(time.Hour).Format(time.RFC3339)},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	})

	dySkipDir := filepath.Join(cacheDir, "douyin", "sec_synth_1", "works", "7000000000000000105")
	writeTestBytes(t, filepath.Join(dySkipDir, "video.mp4"), mp4720)
	dySkipQR := pubOld.Add(48 * time.Hour).Format(time.RFC3339)
	dySkip := save(dySkipDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7000000000000000105", Status: "complete",
		Title: "Douyin SkipAutoRecheck", PubTs: pubOld.Unix(), CachedAt: pubOld.Add(time.Hour).Format(time.RFC3339),
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.DouyinCacheStandardVersion,
		QualityRecheckedAt:     dySkipQR,
		Author:                 library.ItemAuthor{Site: "douyin", UID: "sec_synth_1", Name: "DySynth"},
		DouyinVideo: &library.DouyinVideoInfo{
			File: "video.mp4", Gear: "normal_720_0", QualityName: "1080P",
			Width: 1080, Height: 1920, FPS: 0, Bitrate: 1500000, Codec: "avc",
			OriginalState:       "unavailable",
			OriginalStateReason: library.DouyinOriginalReasonPreflightNotBetter,
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4720)), SHA256: mp4720Sha}},
	})

	_ = db.Close()

	// Pre-seed all earlier markers so ONLY video_quality_metadata_backfill_v1 runs.
	seedSelfHealPreMarkersExceptVideoQuality(t, loc.DataDir, now.Add(-24*time.Hour))

	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: now},
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelWait()
	if err := b.WaitBackgroundSelfHeal(waitCtx); err != nil {
		_ = b.Close()
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	mustGet := func(key string) library.ItemMetadata {
		t.Helper()
		got, ok, gErr := b.lib.GetItemMetaOnly(key)
		if gErr != nil || !ok {
			t.Fatalf("GetItemMetaOnly(%s): ok=%v err=%v", key, ok, gErr)
		}
		return got
	}

	// Verify X single video & mixed note video: FPS backfilled, nominal Bitrate preserved.
	gotX := mustGet(xSingle.ItemKey)
	if gotX.DouyinVideo == nil || gotX.DouyinVideo.FPS != hdSum.FPS || gotX.DouyinVideo.Bitrate != 2176000 {
		t.Fatalf("X single video after heal = %+v, want FPS=%d Bitrate=2176000", gotX.DouyinVideo, hdSum.FPS)
	}
	gotXNote := mustGet(xNote.ItemKey)
	if len(gotXNote.NotePages) != 1 || gotXNote.NotePages[0].VideoInfo == nil || gotXNote.NotePages[0].VideoInfo.FPS != hdSum.FPS || gotXNote.NotePages[0].VideoInfo.Bitrate != 950000 {
		t.Fatalf("X note video after heal = %+v, want FPS=%d Bitrate=950000", gotXNote.NotePages, hdSum.FPS)
	}

	// Verify Douyin single video: FPS backfilled, consistent preflight_not_better & QualityRecheckedAt preserved.
	gotDySingle := mustGet(dySingle.ItemKey)
	if gotDySingle.DouyinVideo == nil || gotDySingle.DouyinVideo.FPS != hdSum.FPS || gotDySingle.DouyinVideo.Bitrate != 3100000 ||
		gotDySingle.DouyinVideo.OriginalState != "unavailable" || gotDySingle.DouyinVideo.OriginalStateReason != library.DouyinOriginalReasonPreflightNotBetter ||
		gotDySingle.QualityRecheckedAt != dySingleQR {
		t.Fatalf("Douyin single video after heal = qr=%q vi=%+v", gotDySingle.QualityRecheckedAt, gotDySingle.DouyinVideo)
	}

	// Verify Douyin note motion & video pages: VideoInfo populated; motion still-image dims preserved!
	gotDyNote := mustGet(dyNote.ItemKey)
	if len(gotDyNote.NotePages) != 2 {
		t.Fatalf("Douyin note pages len = %d", len(gotDyNote.NotePages))
	}
	mp := gotDyNote.NotePages[0]
	if mp.Width != 1080 || mp.Height != 1440 {
		t.Fatalf("motion page still-image dims overwritten: %dx%d, want 1080x1440", mp.Width, mp.Height)
	}
	if mp.VideoInfo == nil || mp.VideoInfo.Width != 720 || mp.VideoInfo.Height != 1280 || mp.VideoInfo.FPS <= 0 || mp.VideoInfo.Bitrate <= 0 || mp.VideoInfo.Codec == "" {
		t.Fatalf("motion page VideoInfo not populated: %+v", mp.VideoInfo)
	}
	vp := gotDyNote.NotePages[1]
	if vp.VideoInfo == nil || vp.VideoInfo.Width != 1920 || vp.VideoInfo.Height != 1080 || vp.VideoInfo.FPS != hdSum.FPS || vp.VideoInfo.Bitrate != hdSum.Bitrate {
		t.Fatalf("video page VideoInfo not populated: %+v", vp.VideoInfo)
	}

	// Verify Douyin Bug #1 videos: 720P and 540P traps repaired & released; true-1080P probe disproved & untouched.
	gotDyBug1 := mustGet(dyBug1.ItemKey)
	if gotDyBug1.DouyinVideo == nil ||
		gotDyBug1.DouyinVideo.Width != 720 || gotDyBug1.DouyinVideo.Height != 1280 ||
		gotDyBug1.DouyinVideo.QualityName != "720P" ||
		gotDyBug1.DouyinVideo.FPS <= 0 || gotDyBug1.DouyinVideo.Bitrate <= 0 ||
		gotDyBug1.DouyinVideo.OriginalState != "" || gotDyBug1.DouyinVideo.OriginalStateReason != "" ||
		gotDyBug1.DouyinVideo.OriginalRetryCount != 0 || gotDyBug1.QualityRecheckedAt != "" {
		t.Fatalf("Douyin Bug #1 item not repaired/released: qr=%q vi=%+v", gotDyBug1.QualityRecheckedAt, gotDyBug1.DouyinVideo)
	}
	gotDyBug1b := mustGet(dyBug1b.ItemKey)
	if gotDyBug1b.DouyinVideo == nil ||
		gotDyBug1b.DouyinVideo.Width != 1152 || gotDyBug1b.DouyinVideo.Height != 576 ||
		gotDyBug1b.DouyinVideo.QualityName != "540P" ||
		gotDyBug1b.DouyinVideo.OriginalState != "" || gotDyBug1b.QualityRecheckedAt != "" {
		t.Fatalf("Douyin Bug #1 540P item not repaired/released: qr=%q vi=%+v", gotDyBug1b.QualityRecheckedAt, gotDyBug1b.DouyinVideo)
	}
	gotDyBug1False := mustGet(dyBug1False.ItemKey)
	if gotDyBug1False.DouyinVideo == nil ||
		gotDyBug1False.DouyinVideo.QualityName != "1080P" ||
		gotDyBug1False.DouyinVideo.OriginalState != "unavailable" ||
		gotDyBug1False.DouyinVideo.OriginalStateReason != library.DouyinOriginalReasonPreflightNotBetter ||
		gotDyBug1False.QualityRecheckedAt != dyBug1FalseQR {
		t.Fatalf("Douyin true-1080P item should be disproved by probe and untouched: qr=%q vi=%+v", gotDyBug1False.QualityRecheckedAt, gotDyBug1False.DouyinVideo)
	}

	// Verify Douyin legacy empty-reason item: OriginalState & QualityRecheckedAt cleared.
	gotDyLegacy := mustGet(dyLegacy.ItemKey)
	if gotDyLegacy.DouyinVideo == nil || gotDyLegacy.DouyinVideo.OriginalState != "" || gotDyLegacy.QualityRecheckedAt != "" {
		t.Fatalf("Douyin legacy item not released: qr=%q vi=%+v", gotDyLegacy.QualityRecheckedAt, gotDyLegacy.DouyinVideo)
	}

	// Verify Bilibili Bug #6 + bitrate=0: Bitrate filled, QualityRecheckedAt & Gate C cooldown cleared.
	gotBiliBug6 := mustGet(biliBug6.ItemKey)
	if len(gotBiliBug6.Parts) != 1 || gotBiliBug6.Parts[0].Video.Bitrate != hdSum.Bitrate {
		t.Fatalf("Bilibili bitrate not backfilled: %+v", gotBiliBug6.Parts)
	}
	if gotBiliBug6.QualityRecheckedAt != "" || gotBiliBug6.RecheckedAt != "" {
		t.Fatalf("Bilibili Bug #6 not released: qr=%q rec=%q", gotBiliBug6.QualityRecheckedAt, gotBiliBug6.RecheckedAt)
	}

	// Verify Bilibili healthy post-72h video stayed untouched, and young (<72h) premature QR cleared without seeding.
	gotBiliHealthy := mustGet(biliHealthy.ItemKey)
	if gotBiliHealthy.QualityRecheckedAt != biliHealthyQR || gotBiliHealthy.Parts[0].Video.Bitrate != 8000000 {
		t.Fatalf("healthy Bilibili video unexpectedly mutated: qr=%q parts=%+v", gotBiliHealthy.QualityRecheckedAt, gotBiliHealthy.Parts)
	}
	gotBiliYoung := mustGet(biliYoung.ItemKey)
	if gotBiliYoung.QualityRecheckedAt != "" {
		t.Fatalf("young Bilibili premature QualityRecheckedAt not cleared: %q", gotBiliYoung.QualityRecheckedAt)
	}

	// Verify Weibo single & note bitrate=0 backfilled.
	gotWb := mustGet(wbSingle.ItemKey)
	if gotWb.DouyinVideo == nil || gotWb.DouyinVideo.Bitrate != hdSum.Bitrate {
		t.Fatalf("Weibo bitrate not backfilled: %+v", gotWb.DouyinVideo)
	}
	gotWbNote := mustGet(wbNote.ItemKey)
	if len(gotWbNote.NotePages) != 1 || gotWbNote.NotePages[0].VideoInfo == nil || gotWbNote.NotePages[0].VideoInfo.Bitrate != hdSum.Bitrate {
		t.Fatalf("Weibo note bitrate not backfilled: %+v", gotWbNote.NotePages)
	}

	// Verify exclusions: live, archived, legacy_* untouched; SkipAutoRecheck got FPS backfill only (NOT released).
	if gotLive := mustGet(liveItem.ItemKey); gotLive.DouyinVideo.FPS != 0 {
		t.Fatalf("live item must be skipped, got FPS=%d", gotLive.DouyinVideo.FPS)
	}
	if gotArch := mustGet(archItem.ItemKey); gotArch.DouyinVideo.FPS != 0 {
		t.Fatalf("archived snapshot must be skipped, got FPS=%d", gotArch.DouyinVideo.FPS)
	}
	if gotLeg := mustGet(biliLegacy.ItemKey); gotLeg.Parts[0].Video.Bitrate != 0 || gotLeg.QualityRecheckedAt == "" {
		t.Fatalf("legacy synthetic Bilibili import must be skipped: qr=%q part=%+v", gotLeg.QualityRecheckedAt, gotLeg.Parts[0].Video)
	}
	gotDySkip := mustGet(dySkip.ItemKey)
	if gotDySkip.DouyinVideo.FPS <= 0 {
		t.Fatalf("SkipAutoRecheck Douyin item should still backfill local FPS, got %+v", gotDySkip.DouyinVideo)
	}
	if gotDySkip.QualityRecheckedAt != dySkipQR || gotDySkip.DouyinVideo.OriginalState != "unavailable" || gotDySkip.DouyinVideo.QualityName != "1080P" {
		t.Fatalf("SkipAutoRecheck item must NOT be recheck-released: qr=%q vi=%+v", gotDySkip.QualityRecheckedAt, gotDySkip.DouyinVideo)
	}

	// Verify quality_recheck queue received ONLY dyBug1, dyLegacy, and biliBug6 (never dySkip, biliHealthy, biliLegacy).
	var queuedKeys []string
	b.queue.mu.Lock()
	for _, e := range b.queue.tasks {
		if e.rec.Kind == CacheQueueKindQualityRecheck {
			queuedKeys = append(queuedKeys, e.rec.RecheckItemKeys...)
		}
	}
	b.queue.mu.Unlock()
	for _, wantKey := range []string{dyBug1.ItemKey, dyBug1b.ItemKey, dyLegacy.ItemKey, biliBug6.ItemKey} {
		if !slices.Contains(queuedKeys, wantKey) {
			t.Fatalf("quality_recheck queue missing %s (got %v)", wantKey, queuedKeys)
		}
	}
	for _, forbidKey := range []string{dyBug1False.ItemKey, dySkip.ItemKey, biliHealthy.ItemKey, biliYoung.ItemKey, biliLegacy.ItemKey, dySingle.ItemKey, xSingle.ItemKey, xNote.ItemKey} {
		if slices.Contains(queuedKeys, forbidKey) {
			t.Fatalf("quality_recheck queue unexpectedly contained %s (got %v)", forbidKey, queuedKeys)
		}
	}

	// Verify marker stamped with accurate non-zero stats.
	rec, ok := b.selfHeal.marker(selfHealMarkerVideoQualityMetadataBackfillV1)
	if !ok {
		t.Fatal("missing video_quality_metadata_backfill_v1 marker")
	}
	if rec.Stats["fpsBackfilled"] != 6 || rec.Stats["bitrateBackfilled"] != 3 || rec.Stats["videoInfoBackfilled"] != 1 ||
		rec.Stats["douyinReleased"] != 3 || rec.Stats["biliReleased"] != 2 || rec.Stats["recheckSeeded"] != 4 {
		t.Fatalf("unexpected marker stats: %+v", rec.Stats)
	}

	// Verify sanitized trace.log contains summary and zero leaked paths/IDs.
	_ = b.Close()
	rawLog, err := os.ReadFile(filepath.Join(loc.LogsDir, "trace.log"))
	if err != nil {
		t.Fatalf("read trace.log: %v", err)
	}
	logStr := string(rawLog)
	if !strings.Contains(logStr, "self-heal video_quality_metadata_backfill_v1 summary:") {
		t.Fatalf("trace.log missing video_quality_metadata_backfill_v1 summary:\n%s", logStr)
	}
	if strings.Contains(logStr, "BV1QualHeal01") || strings.Contains(logStr, cacheDir) {
		t.Fatalf("trace.log leaked BVID or path:\n%s", logStr)
	}

	// Idempotency: second Backend launch sees marker and does not re-run.
	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: now.Add(time.Hour)},
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatalf("second NewBackend: %v", err)
	}
	defer func() { _ = b2.Close() }()
	waitCtx2, cancelWait2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait2()
	if err := b2.WaitBackgroundSelfHeal(waitCtx2); err != nil {
		t.Fatalf("second WaitBackgroundSelfHeal: %v", err)
	}
	rec2, ok := b2.selfHeal.marker(selfHealMarkerVideoQualityMetadataBackfillV1)
	if !ok || rec2.CompletedAt != rec.CompletedAt {
		t.Fatalf("second startup unexpectedly overwrote completion marker: %+v vs %+v", rec2, rec)
	}
}

func TestVideoQualityMetadataBackfillCancelDoesNotStampMarker(t *testing.T) {
	// Serial (no t.Parallel): installs package-level selfHealMetaItemHook.
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	loc, _ := newSelfHealTestLocations(t)
	cacheDir := loc.DefaultCacheDir

	mp4HD := makeSelfHealMP4WithDims(t, 60, 1920, 1080)
	mp4HDSha := sha256HexSelfHealTest(mp4HD)

	db, _, _, err := storage.OpenSQLite(filepath.Join(loc.DataDir, "library.db"))
	testutil.NoError(t, err)
	libStore, err := library.OpenWithOptions(db, cacheDir, loc.DataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	xDir := filepath.Join(cacheDir, "x", "1001", "videos", "1900000000000000099")
	writeTestBytes(t, filepath.Join(xDir, "video.mp4"), mp4HD)
	if _, err := libStore.SaveItem(xDir, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "video", ID: "1900000000000000099", Status: "complete",
		Title: "Cancel Test", PubTs: now.Add(-48 * time.Hour).Unix(),
		Author:      library.ItemAuthor{Site: "x", UID: "1001", Name: "XSynth"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 1920, Height: 1080, FPS: 0, Bitrate: 2000000},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4HD)), SHA256: mp4HDSha}},
	}); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	_ = db.Close()

	seedSelfHealPreMarkersExceptVideoQuality(t, loc.DataDir, now.Add(-24*time.Hour))

	enteredCh := make(chan struct{})
	var enterOnce sync.Once
	restoreHook := setSelfHealMetaItemHookForTest(func(ctx context.Context, _ string) error {
		enterOnce.Do(func() { close(enteredCh) })
		<-ctx.Done()
		return ctx.Err()
	})
	defer restoreHook()

	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  &fixedClock{t: now},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}

	select {
	case <-enteredCh:
	case <-time.After(5 * time.Second):
		_ = b.Close()
		t.Fatal("timed out waiting for Phase 2A pass to begin")
	}

	// Closing backend cancels the background self-heal context mid-scan.
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Marker MUST NOT be written to self-heal.json when canceled mid-pass.
	sh, _, err := newSelfHealStore(nil, filepath.Join(loc.DataDir, selfHealFileName), &fixedClock{t: now})
	if err != nil {
		t.Fatalf("reopen self-heal.json: %v", err)
	}
	if sh.hasMarker(selfHealMarkerVideoQualityMetadataBackfillV1) {
		t.Fatal("canceled video_quality_metadata_backfill_v1 pass must NOT stamp completion marker")
	}
}
