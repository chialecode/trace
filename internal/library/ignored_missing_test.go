package library

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

func openTestLibraryStore(t *testing.T) (*Store, string) {
	t.Helper()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "library.db")
	cacheDir := filepath.Join(tmp, "cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		t.Fatal(err)
	}
	return store, cacheDir
}

func TestIgnoredMissingAndSkipAutoRecheckSanitizeMergeAndPortable(t *testing.T) {
	t.Parallel()
	if CurrentSchemaVersion != 2 {
		t.Fatalf("CurrentSchemaVersion = %d, want 2", CurrentSchemaVersion)
	}

	meta := ItemMetadata{
		Version:                1,
		ID:                     "dynamic:5900000000000001",
		Site:                   "weibo",
		Kind:                   "dynamic",
		Status:                 "complete",
		Title:                  "Synthetic Weibo Post",
		PubTs:                  1763800000,
		CachedAt:               "2026-11-29T10:00:00Z",
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: SiteCacheStandardVersion("weibo", "dynamic"),
		IgnoredMissing: []MissingRecord{
			{Item: "page_05", Reason: "第 05 张图片已在源站失效"},
			{Item: "page_05", Reason: "第 05 张图片已在源站失效"}, // duplicate
			{Item: "images/03_live.mp4", Reason: "第 03 张实况片段下载失败 (unavailable) https://video.weibo.com/media/play?ssig=secret123&expires=999"},
			{Item: "https://wx1.sinaimg.cn/large/bad.jpg?ssig=abc", Reason: "SUB=cookie_secret 下载失败 zzx.sinaimg.cn/large/abc.jpg"},
			{Item: "..\\escape\\secret", Reason: "Authorization: Bearer tok12345 合法说明"},
			{Item: "C:\\Users\\demo\\file.jpg", Reason: ""},
		},
	}

	SanitizeItemMetadata(&meta)

	if meta.Version != 1 {
		t.Fatalf("item.json version bumped: got %d, want 1", meta.Version)
	}
	if !meta.SkipAutoRecheck || meta.SkipAutoRecheckVersion != WeiboCacheStandardVersion {
		t.Fatalf("SkipAutoRecheck=(%v,%d), want (true,%d)", meta.SkipAutoRecheck, meta.SkipAutoRecheckVersion, WeiboCacheStandardVersion)
	}
	// Sanitize clamping: negative version -> 0; SkipAutoRecheck=false zeroes version.
	negMeta := ItemMetadata{Version: 1, ID: "dynamic:5900000000000099", Site: "weibo", Kind: "dynamic", SkipAutoRecheck: true, SkipAutoRecheckVersion: -7}
	SanitizeItemMetadata(&negMeta)
	if negMeta.SkipAutoRecheckVersion != 0 {
		t.Fatalf("negative SkipAutoRecheckVersion clamped to %d, want 0", negMeta.SkipAutoRecheckVersion)
	}
	unpausedMeta := ItemMetadata{Version: 1, ID: "dynamic:5900000000000098", Site: "weibo", Kind: "dynamic", SkipAutoRecheck: false, SkipAutoRecheckVersion: 6}
	SanitizeItemMetadata(&unpausedMeta)
	if unpausedMeta.SkipAutoRecheckVersion != 0 {
		t.Fatalf("unpaused SkipAutoRecheckVersion = %d, want 0", unpausedMeta.SkipAutoRecheckVersion)
	}
	if len(meta.IgnoredMissing) != 4 {
		t.Fatalf("IgnoredMissing len = %d, want 4: %+v", len(meta.IgnoredMissing), meta.IgnoredMissing)
	}
	if meta.IgnoredMissing[0] != (MissingRecord{Item: "page_05", Reason: "第 05 张图片已在源站失效"}) {
		t.Fatalf("IgnoredMissing[0] = %+v", meta.IgnoredMissing[0])
	}
	if meta.IgnoredMissing[1].Item != "images/03_live.mp4" || meta.IgnoredMissing[1].Reason != "第 03 张实况片段下载失败 (unavailable)" {
		t.Fatalf("IgnoredMissing[1] = %+v", meta.IgnoredMissing[1])
	}
	// Ensure zero remote URLs, CDN hostnames, or credentials leaked into any record.
	rawCheck, _ := json.Marshal(meta.IgnoredMissing)
	rawStr := strings.ToLower(string(rawCheck))
	for _, forbidden := range []string{"http://", "https://", "sinaimg", "video.weibo.com", "ssig=", "sub=", "bearer", "tok12345", "escape", "c:\\"} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("IgnoredMissing leaked forbidden token %q in %s", forbidden, rawStr)
		}
	}

	// Completeness & DotState must ignore IgnoredMissing and only inspect active Missing.
	if NeedsCompletion(meta) {
		t.Fatal("NeedsCompletion must return false when Missing is empty even if IgnoredMissing is non-empty")
	}
	dot := ComputeDotState(meta)
	if dot.Dot != "green" || len(dot.Missing) != 0 {
		t.Fatalf("ComputeDotState = %+v, want green with empty Missing", dot)
	}

	// Backfill helpers must respect versioned SkipAutoRecheck:
	// same-version skips, while legacy 0 or older version auto-releases.
	metaWithStatic := meta
	metaWithStatic.CacheStandardVersion = 2
	metaWithStatic.EditCount = 1
	metaWithStatic.Media = []MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 128}}
	metaWithStatic.NotePages = []NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg"}}
	if WeiboNeedsNoWMBackfill(metaWithStatic, true) {
		t.Fatal("WeiboNeedsNoWMBackfill must return false when SkipAutoRecheck is active for current standard")
	}
	if WeiboNeedsEditHistoryBackfill(metaWithStatic) {
		t.Fatal("WeiboNeedsEditHistoryBackfill must return false when SkipAutoRecheck is active for current standard")
	}
	for _, olderVer := range []int{0, WeiboCacheStandardVersion - 1} {
		released := metaWithStatic
		released.SkipAutoRecheckVersion = olderVer
		if !WeiboNeedsNoWMBackfill(released, true) {
			t.Fatalf("WeiboNeedsNoWMBackfill(skipVer=%d) = false, want true (auto-released on standard bump)", olderVer)
		}
		if !WeiboNeedsEditHistoryBackfill(released) {
			t.Fatalf("WeiboNeedsEditHistoryBackfill(skipVer=%d) = false, want true (auto-released on standard bump)", olderVer)
		}
	}

	// Multi-part video with accepted missing page shows green and NeedsCompletion=false.
	multiPartAccepted := ItemMetadata{
		Version:         1,
		ID:              "video:BV1acceptPart1",
		Site:            "bilibili",
		Kind:            "video",
		Status:          "complete",
		ExpectedPages:   []int{1, 2},
		Parts:           []VideoPartRecord{{Page: 1, CID: 101, File: "P01.mp4"}},
		IgnoredMissing:  []MissingRecord{{Item: "P02", Reason: "第 2 P 源站不可用"}},
		SkipAutoRecheck: true,
	}
	if NeedsCompletion(multiPartAccepted) {
		t.Fatal("NeedsCompletion must return false for accepted-partial multi-part item")
	}
	if d := ComputeDotState(multiPartAccepted); d.Dot != "green" {
		t.Fatalf("ComputeDotState(multiPartAccepted) = %+v, want green", d)
	}

	// Multi-part video with empty Missing AND empty IgnoredMissing still resolves green when SkipAutoRecheck=true.
	multiPartEmptyMissing := ItemMetadata{
		Version:         1,
		ID:              "video:BV1acceptPart2",
		Site:            "bilibili",
		Kind:            "video",
		Status:          "complete",
		ExpectedPages:   []int{1, 2},
		Parts:           []VideoPartRecord{{Page: 1, CID: 102, File: "P01.mp4"}},
		SkipAutoRecheck: true,
	}
	if NeedsCompletion(multiPartEmptyMissing) {
		t.Fatal("NeedsCompletion must return false for SkipAutoRecheck multi-part item with empty Missing")
	}
	if d := ComputeDotState(multiPartEmptyMissing); d.Dot != "green" {
		t.Fatalf("ComputeDotState(multiPartEmptyMissing) = %+v, want green", d)
	}

	// MergeItemMetadata: supplements IgnoredMissing/SkipAutoRecheck and prunes recovered file paths.
	localBare := ItemMetadata{
		Version: 1,
		ID:      meta.ID,
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "complete",
		Media:   []MediaFile{{Role: "motion", Path: "images/03_live.mp4", Bytes: 2048}},
	}
	merged, _ := MergeItemMetadata(localBare, meta, MergeKeepLocal, nil)
	if !merged.SkipAutoRecheck || merged.SkipAutoRecheckVersion != WeiboCacheStandardVersion {
		t.Fatalf("MergeKeepLocal should adopt SkipAutoRecheck=(true,%d), got (%v,%d)", WeiboCacheStandardVersion, merged.SkipAutoRecheck, merged.SkipAutoRecheckVersion)
	}
	// MergeKeepLocal keeps max SkipAutoRecheckVersion when both sides are paused.
	localOlderPause := localBare
	localOlderPause.SkipAutoRecheck = true
	localOlderPause.SkipAutoRecheckVersion = 2
	mergedMax, _ := MergeItemMetadata(localOlderPause, meta, MergeKeepLocal, nil)
	if mergedMax.SkipAutoRecheckVersion != WeiboCacheStandardVersion {
		t.Fatalf("MergeKeepLocal max SkipAutoRecheckVersion = %d, want %d", mergedMax.SkipAutoRecheckVersion, WeiboCacheStandardVersion)
	}
	for _, rec := range merged.IgnoredMissing {
		if rec.Item == "images/03_live.mp4" {
			t.Fatalf("MergeItemMetadata should prune IgnoredMissing path recovered by merged media: %+v", merged.IgnoredMissing)
		}
	}
	if len(merged.IgnoredMissing) == 0 || merged.IgnoredMissing[0].Item != "page_05" {
		t.Fatalf("MergeItemMetadata lost unrecovered IgnoredMissing: %+v", merged.IgnoredMissing)
	}

	// Clone independence: mutating merged.IgnoredMissing does not mutate meta.IgnoredMissing.
	origFirst := meta.IgnoredMissing[0]
	merged.IgnoredMissing[0].Reason = "mutated"
	if meta.IgnoredMissing[0] != origFirst {
		t.Fatal("MergeItemMetadata shared IgnoredMissing slice backing array")
	}
	merged.IgnoredMissing[0] = origFirst

	// MergeUseImported preserves imported IgnoredMissing & SkipAutoRecheckVersion.
	useImp, _ := MergeItemMetadata(localBare, meta, MergeUseImported, nil)
	if !useImp.SkipAutoRecheck || useImp.SkipAutoRecheckVersion != WeiboCacheStandardVersion || !reflect.DeepEqual(useImp.IgnoredMissing, meta.IgnoredMissing) {
		t.Fatalf("MergeUseImported mismatch: skip=%v ver=%d ignored=%+v", useImp.SkipAutoRecheck, useImp.SkipAutoRecheckVersion, useImp.IgnoredMissing)
	}

	// PortableManifest round-trip preserves IgnoredMissing & SkipAutoRecheckVersion without runtime fields.
	portRaw, err := PortableManifest(merged)
	if err != nil {
		t.Fatalf("PortableManifest: %v", err)
	}
	reparsed, err := ParseItemMetadata(portRaw)
	if err != nil {
		t.Fatalf("ParseItemMetadata(PortableManifest): %v", err)
	}
	if !reparsed.SkipAutoRecheck || reparsed.SkipAutoRecheckVersion != WeiboCacheStandardVersion || !reflect.DeepEqual(reparsed.IgnoredMissing, merged.IgnoredMissing) {
		t.Fatalf("PortableManifest round-trip mismatch: skip=%v ver=%d ignored=%+v", reparsed.SkipAutoRecheck, reparsed.SkipAutoRecheckVersion, reparsed.IgnoredMissing)
	}

	// Zero-value omitempty check: clean item.json does not emit ignoredMissing, skipAutoRecheck, or skipAutoRecheckVersion.
	cleanPort, err := PortableManifest(ItemMetadata{
		Version: 1, ID: "dynamic:5900000000000002", Site: "weibo", Kind: "dynamic", Status: "complete",
	})
	if err != nil {
		t.Fatalf("PortableManifest(clean): %v", err)
	}
	if strings.Contains(string(cleanPort), "ignoredMissing") || strings.Contains(string(cleanPort), "skipAutoRecheck") || strings.Contains(string(cleanPort), "skipAutoRecheckVersion") {
		t.Fatalf("clean PortableManifest should omit zero fields: %s", string(cleanPort))
	}
}

func TestSaveItemMetadataOnlyMultiFileAndZeroMediaAndUpgradeCandidatesSkip(t *testing.T) {
	t.Parallel()
	store, cacheDir := openTestLibraryStore(t)

	// 1. Multi-file Weibo item: 2 valid local images + 1 expired page accepted via SaveItemMetadataOnly.
	multiDir := filepath.Join(cacheDir, "weibo", "100001", "posts", "5900000000000010")
	if err := os.MkdirAll(filepath.Join(multiDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	img1Bytes := []byte("synthetic-jpeg-1-payload")
	img2Bytes := []byte("synthetic-jpeg-2-payload-longer")
	if err := os.WriteFile(filepath.Join(multiDir, "images", "01.jpg"), img1Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(multiDir, "images", "02.jpg"), img2Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	initialMulti := ItemMetadata{
		Version:  1,
		ID:       "dynamic:5900000000000010",
		Site:     "weibo",
		Kind:     "dynamic",
		Status:   "partial",
		Title:    "Multi-file partial item",
		Text:     "Synthetic body",
		PubTs:    1763800001,
		CachedAt: "2026-11-29T10:00:00Z",
		Author:   ItemAuthor{Site: "weibo", UID: "100001", Name: "SynthAuthor"},
		Media: []MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img1Bytes))},
			{Role: "image", Path: "images/02.jpg", Bytes: int64(len(img2Bytes))},
		},
		NotePages: []NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg"},
			{Index: 2, Kind: "image", Image: "images/02.jpg"},
			{Index: 3, Kind: "image"},
		},
		Missing: []MissingRecord{{Item: "page_03", Reason: "第 03 张图片已在源站失效"}},
	}
	savedMulti, err := store.SaveItem(multiDir, initialMulti)
	if err != nil {
		t.Fatalf("SaveItem multi: %v", err)
	}
	updatedMulti := savedMulti
	updatedMulti.IgnoredMissing = MergeMissingRecords(updatedMulti.IgnoredMissing, updatedMulti.Missing)
	updatedMulti.Missing = nil
	updatedMulti.Status = "complete"
	updatedMulti.SkipAutoRecheck = true
	savedMulti2, err := store.SaveItemMetadataOnly(multiDir, updatedMulti)
	if err != nil {
		t.Fatalf("SaveItemMetadataOnly multi: %v", err)
	}
	if savedMulti2.Status != "complete" || len(savedMulti2.Missing) != 0 || len(savedMulti2.IgnoredMissing) != 1 || !savedMulti2.SkipAutoRecheck {
		t.Fatalf("savedMulti2 unexpected state: %+v", savedMulti2)
	}
	if savedMulti2.TotalBytes != int64(len(img1Bytes)+len(img2Bytes)) {
		t.Fatalf("savedMulti2.TotalBytes = %d, want %d", savedMulti2.TotalBytes, len(img1Bytes)+len(img2Bytes))
	}
	gotMulti, ok, err := store.GetItem(savedMulti2.ItemKey)
	if err != nil || !ok || gotMulti.Status != "complete" || !gotMulti.SkipAutoRecheck || len(gotMulti.IgnoredMissing) != 1 {
		t.Fatalf("GetItem multi = ok=%v err=%v meta=%+v", ok, err, gotMulti)
	}

	// 2. Zero-media text-only post (sole image expired on source; only item.json exists on disk).
	zeroDir := filepath.Join(cacheDir, "weibo", "100001", "posts", "5900000000000011")
	if err := os.MkdirAll(zeroDir, 0o700); err != nil {
		t.Fatal(err)
	}
	initialZero := ItemMetadata{
		Version:  1,
		ID:       "dynamic:5900000000000011",
		Site:     "weibo",
		Kind:     "dynamic",
		Status:   "partial",
		Title:    "Zero-media expired post",
		Text:     "Text preserved after sole image expired",
		PubTs:    1763800002,
		CachedAt: "2026-11-29T10:00:00Z",
		Author:   ItemAuthor{Site: "weibo", UID: "100001", Name: "SynthAuthor"},
		NotePages: []NotePageRecord{
			{Index: 1, Kind: "image"},
		},
		Missing: []MissingRecord{{Item: "page_01", Reason: "第 01 张图片已在源站失效"}},
	}
	savedZero, err := store.SaveItem(zeroDir, initialZero)
	if err != nil {
		t.Fatalf("SaveItem zero-media: %v", err)
	}
	updatedZero := savedZero
	updatedZero.IgnoredMissing = MergeMissingRecords(updatedZero.IgnoredMissing, updatedZero.Missing)
	updatedZero.Missing = nil
	updatedZero.Status = "complete"
	updatedZero.SkipAutoRecheck = true
	savedZero2, err := store.SaveItemMetadataOnly(zeroDir, updatedZero)
	if err != nil {
		t.Fatalf("SaveItemMetadataOnly zero-media: %v", err)
	}
	if savedZero2.Status != "complete" || savedZero2.TotalBytes != 0 || !savedZero2.SkipAutoRecheck || len(savedZero2.IgnoredMissing) != 1 {
		t.Fatalf("savedZero2 unexpected state: %+v", savedZero2)
	}
	gotZero, ok, err := store.GetItem(savedZero2.ItemKey)
	if err != nil || !ok || gotZero.Status != "complete" || NeedsCompletion(gotZero) {
		t.Fatalf("GetItem zero-media = ok=%v err=%v status=%q needsCompletion=%v", ok, err, gotZero.Status, NeedsCompletion(gotZero))
	}

	// 3. Zero-media standalone video item whose video expired and user accepted partial: must NOT demote to missing_files.
	zeroVidDir := filepath.Join(cacheDir, "weibo", "100001", "posts", "1034_5900000000000012")
	if err := os.MkdirAll(zeroVidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	savedZeroVid, err := store.SaveItem(zeroVidDir, ItemMetadata{
		Version:  1,
		ID:       "video:1034_5900000000000012",
		Site:     "weibo",
		Kind:     "video",
		Status:   "partial",
		Title:    "Expired standalone video",
		PubTs:    1763800003,
		CachedAt: "2026-11-29T10:00:00Z",
		Author:   ItemAuthor{Site: "weibo", UID: "100001", Name: "SynthAuthor"},
		Missing:  []MissingRecord{{Item: "video.mp4", Reason: "视频已在源站失效"}},
	})
	if err != nil {
		t.Fatalf("SaveItem zero-video: %v", err)
	}
	savedZeroVid.IgnoredMissing = MergeMissingRecords(nil, savedZeroVid.Missing)
	savedZeroVid.Missing = nil
	savedZeroVid.Status = "complete"
	savedZeroVid.SkipAutoRecheck = true
	savedZeroVid2, err := store.SaveItemMetadataOnly(zeroVidDir, savedZeroVid)
	if err != nil {
		t.Fatalf("SaveItemMetadataOnly zero-video: %v", err)
	}
	if savedZeroVid2.Status != "complete" {
		t.Fatalf("zero-media video with IgnoredMissing demoted to %q, want complete", savedZeroVid2.Status)
	}

	// 3b. Zero-media standalone video accepted with empty Missing & empty IgnoredMissing (SkipAutoRecheck=true) must NOT demote to missing_files.
	zeroVidEmptyDir := filepath.Join(cacheDir, "weibo", "100001", "posts", "1034_5900000000000013")
	if err := os.MkdirAll(zeroVidEmptyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	savedZeroVidEmpty, err := store.SaveItem(zeroVidEmptyDir, ItemMetadata{
		Version:  1,
		ID:       "video:1034_5900000000000013",
		Site:     "weibo",
		Kind:     "video",
		Status:   "partial",
		Title:    "Empty missing standalone video",
		PubTs:    1763800004,
		CachedAt: "2026-11-29T10:00:00Z",
		Author:   ItemAuthor{Site: "weibo", UID: "100001", Name: "SynthAuthor"},
	})
	if err != nil {
		t.Fatalf("SaveItem zero-video empty-missing: %v", err)
	}
	savedZeroVidEmpty.Status = "complete"
	savedZeroVidEmpty.SkipAutoRecheck = true
	savedZeroVidEmpty2, err := store.SaveItemMetadataOnly(zeroVidEmptyDir, savedZeroVidEmpty)
	if err != nil {
		t.Fatalf("SaveItemMetadataOnly zero-video empty-missing: %v", err)
	}
	if savedZeroVidEmpty2.Status != "complete" {
		t.Fatalf("zero-media video with SkipAutoRecheck=true demoted to %q, want complete", savedZeroVidEmpty2.Status)
	}

	// 4. UpgradeCandidates must exclude Bilibili videos actively paused at the current standard
	// while releasing legacy (version=0) and older-version pauses for one recheck.
	saveBiliVid := func(bvid string, skip bool, skipVer int) ItemMetadata {
		dir := filepath.Join(cacheDir, "bilibili", "20001", "videos", bvid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		mp4 := []byte("synthetic-mp4-data")
		if err := os.WriteFile(filepath.Join(dir, "P01.mp4"), mp4, 0o600); err != nil {
			t.Fatal(err)
		}
		m, err := store.SaveItem(dir, ItemMetadata{
			Version:                1,
			ID:                     "video:" + bvid,
			Site:                   "bilibili",
			Kind:                   "video",
			Status:                 "complete",
			Title:                  "Video " + bvid,
			PubTs:                  1763800010,
			CachedAt:               "2026-11-29T10:00:00Z",
			Author:                 ItemAuthor{Site: "bilibili", Mid: 20001, UID: "20001", Name: "UP"},
			Parts:                  []VideoPartRecord{{Page: 1, CID: 501, File: "P01.mp4"}},
			Media:                  []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4))}},
			SkipAutoRecheck:        skip,
			SkipAutoRecheckVersion: skipVer,
		})
		if err != nil {
			t.Fatalf("SaveItem %s: %v", bvid, err)
		}
		return m
	}
	keepVid := saveBiliVid("BV1keepAuto01", false, 0)
	_ = saveBiliVid("BV1skipAuto02", true, BilibiliVideoStandardVersion)
	relOldVid := saveBiliVid("BV1relOld0003", true, BilibiliVideoStandardVersion-1)
	relLegacyVid := saveBiliVid("BV1relLeg0004", true, 0)

	cands, err := store.UpgradeCandidates(50)
	if err != nil {
		t.Fatalf("UpgradeCandidates: %v", err)
	}
	gotKeys := make(map[string]bool, len(cands))
	for _, c := range cands {
		gotKeys[c.ItemKey] = true
	}
	if len(cands) != 3 || !gotKeys[keepVid.ItemKey] || !gotKeys[relOldVid.ItemKey] || !gotKeys[relLegacyVid.ItemKey] {
		t.Fatalf("UpgradeCandidates = %+v, want [%s, %s, %s]", cands, keepVid.ItemKey, relOldVid.ItemKey, relLegacyVid.ItemKey)
	}
}

func TestVersionedSkipAutoRecheckHelpersAndPausedFeedFilter(t *testing.T) {
	t.Parallel()
	// 1. Unit checks for IsAutoRecheckSkippedForStandard / IsAutoRecheckSkipped / IsAutoRecheckVersionReleased.
	cases := []struct {
		name      string
		meta      ItemMetadata
		targetStd int
		want      bool
	}{
		{"unpaused_ignored_version", ItemMetadata{SkipAutoRecheck: false, SkipAutoRecheckVersion: 99}, 4, false},
		{"target_zero_paused", ItemMetadata{SkipAutoRecheck: true, SkipAutoRecheckVersion: 0}, 0, true},
		{"target_zero_unpaused", ItemMetadata{SkipAutoRecheck: false, SkipAutoRecheckVersion: 0}, 0, false},
		{"legacy_zero_released", ItemMetadata{SkipAutoRecheck: true, SkipAutoRecheckVersion: 0}, 4, false},
		{"older_version_released", ItemMetadata{SkipAutoRecheck: true, SkipAutoRecheckVersion: 3}, 4, false},
		{"equal_version_paused", ItemMetadata{SkipAutoRecheck: true, SkipAutoRecheckVersion: 4}, 4, true},
		{"future_version_paused", ItemMetadata{SkipAutoRecheck: true, SkipAutoRecheckVersion: 5}, 4, true},
	}
	for _, tc := range cases {
		if got := IsAutoRecheckSkippedForStandard(tc.meta, tc.targetStd); got != tc.want {
			t.Errorf("%s: IsAutoRecheckSkippedForStandard(%+v, %d) = %v, want %v", tc.name, tc.meta, tc.targetStd, got, tc.want)
		}
	}

	siteKinds := []struct {
		site string
		kind string
		std  int
	}{
		{"bilibili", "video", BilibiliVideoStandardVersion},
		{"bilibili", "dynamic", BilibiliDynamicStandardVersion},
		{"douyin", "video", DouyinCacheStandardVersion},
		{"weibo", "dynamic", WeiboCacheStandardVersion},
		{"x", "dynamic", XCacheStandardVersion},
	}
	for _, sk := range siteKinds {
		paused := ItemMetadata{Site: sk.site, Kind: sk.kind, SkipAutoRecheck: true, SkipAutoRecheckVersion: sk.std}
		if !IsAutoRecheckSkipped(paused) || IsAutoRecheckVersionReleased(paused) {
			t.Errorf("%s/%s paused at v%d: skipped=%v released=%v", sk.site, sk.kind, sk.std, IsAutoRecheckSkipped(paused), IsAutoRecheckVersionReleased(paused))
		}
		released := ItemMetadata{Site: sk.site, Kind: sk.kind, SkipAutoRecheck: true, SkipAutoRecheckVersion: sk.std - 1}
		if IsAutoRecheckSkipped(released) || !IsAutoRecheckVersionReleased(released) {
			t.Errorf("%s/%s released at v%d: skipped=%v released=%v", sk.site, sk.kind, sk.std-1, IsAutoRecheckSkipped(released), IsAutoRecheckVersionReleased(released))
		}
	}

	// 2. Store.ListItems(FeedFilter{PausedAutoRecheckOnly: true}) must match IsAutoRecheckSkipped
	// across all 4 sites, distinguish Bilibili video vs dynamic standards, exclude archived snapshots,
	// and paginate accurately in SQLite.
	store, cacheDir := openTestLibraryStore(t)
	saveOne := func(subDir string, m ItemMetadata) ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, filepath.FromSlash(subDir))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if len(m.Media) > 0 {
			for _, f := range m.Media {
				full := filepath.Join(dir, filepath.FromSlash(f.Path))
				if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(full, []byte("synth"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
		}
		saved, err := store.SaveItem(dir, m)
		if err != nil {
			t.Fatalf("SaveItem %s: %v", subDir, err)
		}
		return saved
	}

	pBiliVid := saveOne("bilibili/1001/videos/BV1paused0001", ItemMetadata{
		Version: 1, ID: "video:BV1paused0001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "Paused Bili Video", PubTs: 1763800105, CachedAt: "2026-11-29T10:00:00Z",
		Author:          ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "UP"},
		Parts:           []VideoPartRecord{{Page: 1, CID: 1, File: "P01.mp4"}},
		Media:           []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: 5}},
		SkipAutoRecheck: true, SkipAutoRecheckVersion: BilibiliVideoStandardVersion,
	})
	pBiliDyn := saveOne("bilibili/1001/dynamics/900001", ItemMetadata{
		Version: 1, ID: "dynamic:900001", Site: "bilibili", Kind: "dynamic", Status: "complete",
		Title: "Paused Bili Dyn", PubTs: 1763800104, CachedAt: "2026-11-29T10:00:00Z",
		Author:          ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "UP"},
		Media:           []MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 5}},
		SkipAutoRecheck: true, SkipAutoRecheckVersion: BilibiliDynamicStandardVersion,
	})
	pDouyin := saveOne("douyin/sec1/videos/730001", ItemMetadata{
		Version: 1, ID: "video:730001", Site: "douyin", Kind: "video", Status: "complete",
		Title: "Paused Douyin", PubTs: 1763800103, CachedAt: "2026-11-29T10:00:00Z",
		Author:          ItemAuthor{Site: "douyin", UID: "sec1", Name: "DY"},
		Media:           []MediaFile{{Role: "video", Path: "video.mp4", Bytes: 5}},
		SkipAutoRecheck: true, SkipAutoRecheckVersion: DouyinCacheStandardVersion,
	})
	pWeibo := saveOne("weibo/5001/posts/590001", ItemMetadata{
		Version: 1, ID: "dynamic:590001", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "Paused Weibo", PubTs: 1763800102, CachedAt: "2026-11-29T10:00:00Z",
		Author:          ItemAuthor{Site: "weibo", UID: "5001", Name: "WB"},
		Media:           []MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 5}},
		SkipAutoRecheck: true, SkipAutoRecheckVersion: WeiboCacheStandardVersion,
	})
	pX := saveOne("x/9001/posts/190001", ItemMetadata{
		Version: 1, ID: "dynamic:190001", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Paused X", PubTs: 1763800101, CachedAt: "2026-11-29T10:00:00Z",
		Author:          ItemAuthor{Site: "x", UID: "9001", Name: "X"},
		Media:           []MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 5}},
		SkipAutoRecheck: true, SkipAutoRecheckVersion: XCacheStandardVersion,
	})

	// Non-matching items: version-released Bilibili video (v3 < v4), legacy 0 Weibo, unpaused X, and archived snapshot.
	_ = saveOne("bilibili/1001/videos/BV1rel0000001", ItemMetadata{
		Version: 1, ID: "video:BV1rel0000001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "Released Bili Video", PubTs: 1763800200, CachedAt: "2026-11-29T10:00:00Z",
		Author:          ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "UP"},
		Parts:           []VideoPartRecord{{Page: 1, CID: 2, File: "P01.mp4"}},
		Media:           []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: 5}},
		SkipAutoRecheck: true, SkipAutoRecheckVersion: BilibiliVideoStandardVersion - 1,
	})
	_ = saveOne("weibo/5001/posts/590002", ItemMetadata{
		Version: 1, ID: "dynamic:590002", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "Legacy Zero Weibo", PubTs: 1763800201, CachedAt: "2026-11-29T10:00:00Z",
		Author:          ItemAuthor{Site: "weibo", UID: "5001", Name: "WB"},
		Media:           []MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 5}},
		SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
	})
	_ = saveOne("x/9001/posts/190002", ItemMetadata{
		Version: 1, ID: "dynamic:190002", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Normal X", PubTs: 1763800202, CachedAt: "2026-11-29T10:00:00Z",
		Author: ItemAuthor{Site: "x", UID: "9001", Name: "X"},
		Media:  []MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 5}},
	})
	// Archived snapshot of an actively paused item must NOT appear in paused filter.
	if _, err := store.ArchiveItemSnapshot(pWeibo.ItemKey, time.Date(2026, 11, 29, 10, 5, 0, 0, time.UTC)); err != nil {
		t.Fatalf("ArchiveItemSnapshot: %v", err)
	}

	allPaused, err := store.ListItems(FeedFilter{PausedAutoRecheckOnly: true, Limit: 50})
	if err != nil {
		t.Fatalf("ListItems(PausedAutoRecheckOnly): %v", err)
	}
	wantOrder := []string{pBiliVid.ItemKey, pBiliDyn.ItemKey, pDouyin.ItemKey, pWeibo.ItemKey, pX.ItemKey}
	if len(allPaused) != len(wantOrder) {
		t.Fatalf("ListItems(PausedAutoRecheckOnly) len=%d, want %d: %+v", len(allPaused), len(wantOrder), allPaused)
	}
	for i, wantKey := range wantOrder {
		if allPaused[i].ItemKey != wantKey {
			t.Fatalf("allPaused[%d] = %s, want %s", i, allPaused[i].ItemKey, wantKey)
		}
	}

	// Verify pagination (LIMIT/OFFSET in SQL matches exact filtered set).
	page2, err := store.ListItems(FeedFilter{PausedAutoRecheckOnly: true, Limit: 2, Offset: 2})
	if err != nil {
		t.Fatalf("ListItems(PausedAutoRecheckOnly page2): %v", err)
	}
	if len(page2) != 2 || page2[0].ItemKey != pDouyin.ItemKey || page2[1].ItemKey != pWeibo.ItemKey {
		t.Fatalf("page2 = %+v, want [%s, %s]", page2, pDouyin.ItemKey, pWeibo.ItemKey)
	}

	// Verify site filter composes with PausedAutoRecheckOnly.
	wbOnly, err := store.ListItems(FeedFilter{Site: "weibo", PausedAutoRecheckOnly: true, Limit: 50})
	if err != nil {
		t.Fatalf("ListItems(weibo + PausedAutoRecheckOnly): %v", err)
	}
	if len(wbOnly) != 1 || wbOnly[0].ItemKey != pWeibo.ItemKey {
		t.Fatalf("wbOnly = %+v, want [%s]", wbOnly, pWeibo.ItemKey)
	}
}
