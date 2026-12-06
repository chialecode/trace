package library

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
)

func TestCheckUpgradeKeysProbesAllPartsAndRespectsTargetQn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(dir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cacheDir := filepath.Join(dir, "cache")
	store, err := OpenWithDataDir(db, cacheDir, dir)
	if err != nil {
		t.Fatal(err)
	}

	itemDir := filepath.Join(store.CacheDir(), "bilibili", "1001", "videos", "BV1upAllParts")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p1Path := filepath.Join(itemDir, "P01.mp4")
	p2Path := filepath.Join(itemDir, "P02.mp4")
	if err := os.WriteFile(p1Path, []byte("synthetic-p1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2Path, []byte("synthetic-p2"), 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err := store.SaveItem(itemDir, ItemMetadata{
		Version: 1, ID: "video:BV1upAllParts", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "多P升级探测", URL: "https://www.bilibili.com/video/BV1upAllParts",
		Author: ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "UP"},
		Media: []MediaFile{
			{Role: "video", Path: "P01.mp4", Bytes: 12},
			{Role: "video", Path: "P02.mp4", Bytes: 12},
		},
		Parts: []VideoPartRecord{
			{CID: 7001, Page: 1, Title: "P1", File: "P01.mp4", Video: PartVideoInfo{Quality: 116, QualityName: "1080P 60帧"}, Audio: PartAudioInfo{Quality: 30280, Name: "192K 高音质"}},
			{CID: 7002, Page: 2, Title: "P2", File: "P02.mp4", Video: PartVideoInfo{Quality: 80, QualityName: "1080P 高清"}, Audio: PartAudioInfo{Quality: 30280, Name: "192K 高音质"}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	var probedCIDs []int64
	offered := []site.SelectedVideoStream{
		{Quality: 120, QualityName: site.BilibiliQualityName(120), CodecID: 12, Codecs: "hev1", Bandwidth: 12000000, URLs: []string{"https://upos-sz-mirrorcos.bilivideo.com/v120.m4s"}},
		{Quality: 116, QualityName: site.BilibiliQualityName(116), CodecID: 7, Codecs: "avc1", Bandwidth: 6000000, URLs: []string{"https://upos-sz-mirrorcos.bilivideo.com/v116.m4s"}},
		{Quality: 80, QualityName: site.BilibiliQualityName(80), CodecID: 7, Codecs: "avc1", Bandwidth: 3000000, URLs: []string{"https://upos-sz-mirrorcos.bilivideo.com/v80.m4s"}},
	}
	client := fakePlayURLProvider{
		playURL: func(_ context.Context, _ string, cid int64, opts site.PlaySelectionOptions) (site.PlayPlan, error) {
			probedCIDs = append(probedCIDs, cid)
			selected := offered[len(offered)-1]
			for _, v := range offered {
				if site.BilibiliVideoAllowedByTargetQn(v.Quality, v.Width, v.Height, opts.TargetQn) {
					selected = v
					break
				}
			}
			return site.PlayPlan{
				Mode:  "dash",
				Video: selected,
				Audio: &site.SelectedAudioStream{
					Quality:   30280,
					Name:      "192K 高音质",
					Codecs:    "mp4a.40.2",
					Bandwidth: 192000,
					URLs:      []string{"https://upos-sz-mirrorcos.bilivideo.com/a192.m4s"},
				},
				Available: site.AvailableStreams{
					AcceptQuality: []int{120, 116, 80},
					Returned:      []int{120, 116, 80},
					BestVideo:     120,
					BestAudio:     30280,
				},
			}, nil
		},
	}

	// Cap at "1080" (TargetQn=116): P1 (already 116) must NOT trigger upgrade to 4K (120),
	// while P2 (80) MUST be probed and flagged upgradeable to 116!
	upgradable, err := store.CheckUpgradeKeys(context.Background(), client, []string{saved.ItemKey}, true, site.PlaySelectionOptions{
		TargetQn: site.BilibiliTargetQnForSetting("1080"),
	})
	if err != nil {
		t.Fatalf("CheckUpgradeKeys: %v", err)
	}
	if len(probedCIDs) != 2 || probedCIDs[0] != 7001 || probedCIDs[1] != 7002 {
		t.Fatalf("expected both P1 and P2 to be probed, got cids=%v", probedCIDs)
	}
	if len(upgradable) != 1 || !upgradable[0].UpgradeAvailable {
		t.Fatalf("expected video flagged upgradeable for P2, got %+v", upgradable)
	}
	if strings.Contains(upgradable[0].UpgradeHint, "P01") || !strings.Contains(upgradable[0].UpgradeHint, "P02") {
		t.Fatalf("expected hint for P02 only (respecting 1080 cap on P01), got %q", upgradable[0].UpgradeHint)
	}

	// Now verify non-forced CheckUpgradeKeys (UpgradeCheckOnOpen) skips parts already
	// at stream ceiling with 0 PlayURL calls once older than 14 days.
	ceilingDir := filepath.Join(store.CacheDir(), "bilibili", "1001", "videos", "BV1upCeiling1")
	if err := os.MkdirAll(ceilingDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ceilingDir, "P01.mp4"), []byte("synthetic-ceil"), 0o600); err != nil {
		t.Fatal(err)
	}
	ceilItem, err := store.SaveItem(ceilingDir, ItemMetadata{
		Version: 1, ID: "video:BV1upCeiling1", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "已达上限视频", URL: "https://www.bilibili.com/video/BV1upCeiling1",
		PubTs:  1700000000, // well older than 14d
		Author: ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "UP"},
		Media:  []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: 14}},
		Parts: []VideoPartRecord{
			{
				CID: 7099, Page: 1, Title: "P1", File: "P01.mp4",
				Video: PartVideoInfo{Quality: 120, Width: 3840, Height: 2160, QualityName: "4K 超清"},
				Audio: PartAudioInfo{Quality: 30280, Name: "192K 高音质"},
				Available: PartAvailableInfo{
					AcceptQuality: []int{120, 116, 80},
					Returned:      []int{120, 116, 80},
					BestVideo:     120,
					BestAudio:     30280,
					ProbedAt:      "2026-01-01T00:00:00Z",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	probedBefore := len(probedCIDs)
	ceilUp, err := store.CheckUpgradeKeys(context.Background(), client, []string{ceilItem.ItemKey}, false, site.PlaySelectionOptions{
		TargetQn: site.BilibiliTargetQnForSetting("best"),
	})
	if err != nil {
		t.Fatalf("CheckUpgradeKeys(ceiling, force=false): %v", err)
	}
	if len(ceilUp) != 0 || len(probedCIDs) != probedBefore {
		t.Fatalf("expected 0 PlayURL probes on ceiling item with force=false, got up=%+v probedDelta=%d", ceilUp, len(probedCIDs)-probedBefore)
	}
}

func TestRecheckedStandardVersionSanitizeMergeAndPortableManifest(t *testing.T) {
	t.Parallel()
	// 1. Negative RecheckedStandardVersion is scrubbed to 0 while valid positive values survive.
	neg := ItemMetadata{
		Version:                  1,
		Site:                     "bilibili",
		Kind:                     "video",
		ID:                       "video:BV1san0000001",
		Status:                   "complete",
		RecheckedAt:              "2026-09-10T00:00:00Z",
		RecheckedStandardVersion: -5,
	}
	SanitizeItemMetadata(&neg)
	if neg.RecheckedStandardVersion != 0 {
		t.Fatalf("negative RecheckedStandardVersion was not zeroed: got %d", neg.RecheckedStandardVersion)
	}

	// 2. MergeItemMetadata advances RecheckedStandardVersion and paired RecheckedAt when imported is newer.
	localMeta := ItemMetadata{
		Version:                  1,
		Site:                     "bilibili",
		Kind:                     "video",
		ID:                       "video:BV1san0000001",
		Status:                   "complete",
		CacheStandardVersion:     3,
		RecheckedAt:              "2026-09-01T00:00:00Z",
		RecheckedStandardVersion: 3,
	}
	importedMeta := ItemMetadata{
		Version:                  1,
		Site:                     "bilibili",
		Kind:                     "video",
		ID:                       "video:BV1san0000001",
		Status:                   "complete",
		CacheStandardVersion:     3,
		RecheckedAt:              "2026-09-12T00:00:00Z",
		RecheckedStandardVersion: BilibiliVideoStandardVersion,
	}
	merged, _ := MergeItemMetadata(localMeta, importedMeta, MergeKeepLocal, nil)
	if merged.RecheckedStandardVersion != BilibiliVideoStandardVersion || merged.RecheckedAt != "2026-09-12T00:00:00Z" {
		t.Fatalf("MergeItemMetadata did not advance RecheckedStandardVersion/RecheckedAt: %+v", merged)
	}

	// 3. PortableManifest preserves RecheckedStandardVersion cleanly across export/import round-trip.
	raw, err := PortableManifest(merged)
	if err != nil {
		t.Fatalf("PortableManifest: %v", err)
	}
	reparsed, err := ParseItemMetadata(raw)
	if err != nil {
		t.Fatalf("ParseItemMetadata: %v", err)
	}
	if reparsed.RecheckedStandardVersion != BilibiliVideoStandardVersion || reparsed.RecheckedAt != "2026-09-12T00:00:00Z" {
		t.Fatalf("PortableManifest round-trip lost RecheckedStandardVersion: %+v", reparsed)
	}
}

func TestCheckUpgradeKeysRequiresPost72hProbedAtForCeiling(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(dir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	cacheDir := filepath.Join(dir, "cache")
	store, err := OpenWithDataDir(db, cacheDir, dir)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	pubDay15 := now.Add(-15 * 24 * time.Hour)
	pubDay5 := now.Add(-5 * 24 * time.Hour)

	saveVid := func(bvid string, cid int64, pubAt time.Time, probedAt string, qn int) ItemMetadata {
		t.Helper()
		itemDir := filepath.Join(store.CacheDir(), "bilibili", "1002", "videos", bvid)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), []byte("synthetic-mp4"), 0o600); err != nil {
			t.Fatal(err)
		}
		saved, sErr := store.SaveItem(itemDir, ItemMetadata{
			Version: 1, ID: "video:" + bvid, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "探测窗口测试 " + bvid, URL: "https://www.bilibili.com/video/" + bvid,
			PubTs:  pubAt.Unix(),
			Author: ItemAuthor{Site: "bilibili", Mid: 1002, UID: "1002", Name: "UP"},
			Media:  []MediaFile{{Role: "video", Path: "P01.mp4", Bytes: 13}},
			Parts: []VideoPartRecord{{
				CID: cid, Page: 1, Title: "P1", File: "P01.mp4",
				Video: PartVideoInfo{Quality: qn, Width: 1920, Height: 1080, QualityName: site.BilibiliQualityName(qn)},
				Audio: PartAudioInfo{Quality: 30280, Name: "192K 高音质"},
				Available: PartAvailableInfo{
					AcceptQuality: []int{qn},
					Returned:      []int{qn},
					BestVideo:     qn,
					BestAudio:     30280,
					ProbedAt:      probedAt,
				},
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		return saved
	}

	// 1. Probed 1h after publish (15 days ago) -> NOT at ceiling, MUST probe once even beyond day 14!
	earlyProbed := saveVid("BV1win2980001", 8101, pubDay15, pubDay15.Add(1*time.Hour).Format(time.RFC3339), 80)
	// 2. Missing ProbedAt (15 days ago) -> NOT at ceiling, MUST probe once!
	missingProbed := saveVid("BV1win2980002", 8102, pubDay15, "", 80)
	// 3. Probed exactly 72h after publish (only 5 days ago!) -> AT ceiling, 0 PlayURL calls!
	post72hDay5 := saveVid("BV1win2980003", 8103, pubDay5, pubDay5.Add(72*time.Hour).Format(time.RFC3339), 80)
	// 4. Probed 80h after publish (15 days ago) -> AT ceiling, 0 PlayURL calls!
	post72hDay15 := saveVid("BV1win2980004", 8104, pubDay15, pubDay15.Add(80*time.Hour).Format(time.RFC3339), 80)

	var probedCIDs []int64
	client := fakePlayURLProvider{
		playURL: func(_ context.Context, _ string, cid int64, _ site.PlaySelectionOptions) (site.PlayPlan, error) {
			probedCIDs = append(probedCIDs, cid)
			return site.PlayPlan{
				Mode: "dash",
				Video: site.SelectedVideoStream{
					Quality:     120,
					QualityName: site.BilibiliQualityName(120),
					CodecID:     12,
					Codecs:      "hev1",
					Width:       3840,
					Height:      2160,
					Bandwidth:   12000000,
					URLs:        []string{"https://upos-sz-mirrorcos.bilivideo.com/v120.m4s"},
				},
				Audio: &site.SelectedAudioStream{
					Quality:   30280,
					Name:      "192K 高音质",
					Codecs:    "mp4a.40.2",
					Bandwidth: 192000,
					URLs:      []string{"https://upos-sz-mirrorcos.bilivideo.com/a192.m4s"},
				},
				Available: site.AvailableStreams{
					AcceptQuality: []int{120, 80},
					Returned:      []int{120, 80},
					BestVideo:     120,
					BestAudio:     30280,
				},
			}, nil
		},
	}

	upgradable, err := store.CheckUpgradeKeys(context.Background(), client, []string{
		earlyProbed.ItemKey,
		missingProbed.ItemKey,
		post72hDay5.ItemKey,
		post72hDay15.ItemKey,
	}, false, site.PlaySelectionOptions{TargetQn: site.BilibiliTargetQnForSetting("best")})
	if err != nil {
		t.Fatalf("CheckUpgradeKeys: %v", err)
	}
	if len(probedCIDs) != 2 || probedCIDs[0] != 8101 || probedCIDs[1] != 8102 {
		t.Fatalf("expected only pre-72h (8101) and missing-ProbedAt (8102) to be probed, got cids=%v", probedCIDs)
	}
	if len(upgradable) != 2 {
		t.Fatalf("expected 2 upgradable items discovered after post-72h probe, got %d", len(upgradable))
	}
}
