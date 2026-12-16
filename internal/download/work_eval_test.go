package download

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
)

func TestEvaluateWorkPlanTableDrivenAllSites(t *testing.T) {
	t.Parallel()

	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	rootDir := t.TempDir()
	imgSmall := buildDistinctSynthJPEG(t, 80, 60, color.RGBA{R: 120, G: 90, B: 60, A: 255})
	mp4Bytes := buildDouyinMP4WithDims(t, 1080, 1920, false, 4096)
	mp4720Bytes := buildDouyinMP4WithDims(t, 1280, 720, false, 4096)

	seedItemDir := func(name string, files map[string][]byte) (string, map[string]library.MediaFile) {
		t.Helper()
		dir := filepath.Join(rootDir, name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll %s: %v", dir, err)
		}
		if err := os.WriteFile(filepath.Join(dir, "item.json"), []byte(`{"version":1}`), 0o600); err != nil {
			t.Fatalf("WriteFile item.json: %v", err)
		}
		mfs := make(map[string]library.MediaFile, len(files))
		for rel, data := range files {
			sz, sha := seedValidLocalFile(t, dir, rel, data)
			mfs[rel] = library.MediaFile{Path: rel, Bytes: sz, SHA256: sha}
		}
		return dir, mfs
	}

	makeSingleVideoLocal := func(name string, siteID site.ID, kind, rawID, mediaID string, stdVer int, dv library.DouyinVideoInfo) library.ItemMetadata {
		t.Helper()
		dir, mfs := seedItemDir(name, map[string][]byte{"video.mp4": mp4Bytes})
		mf := mfs["video.mp4"]
		mf.Role = "video"
		mf.Width = dv.Width
		mf.Height = dv.Height
		mf.Duration = 10
		dv.File = "video.mp4"
		if mediaID != "" {
			dv.MediaID = mediaID
		}
		var assets []string
		if mediaID != "" {
			assets = []string{mediaID}
		}
		return library.ItemMetadata{
			Version:              1,
			Site:                 string(siteID),
			Kind:                 kind,
			ID:                   kind + ":" + rawID,
			RawID:                rawID,
			ItemKey:              library.CanonicalItemKey(string(siteID), kind, rawID),
			Status:               "complete",
			Title:                "测试单视频",
			Desc:                 "测试单视频正文",
			Text:                 "测试单视频正文",
			Duration:             10,
			ItemDir:              dir,
			CacheStandardVersion: stdVer,
			AssetIDs:             assets,
			DouyinVideo:          &dv,
			Media:                []library.MediaFile{mf},
		}
	}

	makeMultiImageLocal := func(name string, siteID site.ID, rawID string, stdVer int, ids []string) library.ItemMetadata {
		t.Helper()
		files := make(map[string][]byte, len(ids))
		for i := range ids {
			files[filepath.ToSlash(filepath.Join("images", formatTwoDigit(i+1)+".jpg"))] = imgSmall
		}
		dir, mfs := seedItemDir(name, files)
		var media []library.MediaFile
		var pages []library.NotePageRecord
		var assets []string
		for i, id := range ids {
			rel := "images/" + formatTwoDigit(i+1) + ".jpg"
			mf := mfs[rel]
			mf.Role = "image"
			mf.Width = 80
			mf.Height = 60
			media = append(media, mf)
			pages = append(pages, library.NotePageRecord{
				Index:   i + 1,
				Kind:    "image",
				MediaID: id,
				Image:   rel,
				Width:   80,
				Height:  60,
			})
			if id != "" {
				assets = append(assets, id)
			}
		}
		return library.ItemMetadata{
			Version:              1,
			Site:                 string(siteID),
			Kind:                 "dynamic",
			ID:                   "dynamic:" + rawID,
			RawID:                rawID,
			ItemKey:              library.CanonicalItemKey(string(siteID), "dynamic", rawID),
			Status:               "complete",
			Title:                "测试多图",
			Desc:                 "测试多图正文",
			Text:                 "测试多图正文",
			ItemDir:              dir,
			CacheStandardVersion: stdVer,
			AssetIDs:             assets,
			Media:                media,
			NotePages:            pages,
		}
	}

	// Build a Douyin multi-page fixture with Page 2 original (1080x1920) and Page 3 transcoded (720x1280).
	dyMultiDir, dyMultiFiles := seedItemDir("dy-multi-reuse", map[string][]byte{
		"images/01.jpg":      imgSmall,
		"images/02.jpg":      imgSmall,
		"images/02_live.mp4": mp4Bytes,
		"images/03.jpg":      imgSmall,
		"images/03_live.mp4": mp4Bytes,
	})
	dyMultiLocal := library.ItemMetadata{
		Version:              1,
		Site:                 "douyin",
		Kind:                 "dynamic",
		ID:                   "dynamic:77001",
		RawID:                "77001",
		ItemKey:              "douyin:dynamic:77001",
		Status:               "complete",
		Title:                "抖音多页实况",
		Desc:                 "抖音多页实况",
		Text:                 "抖音多页实况",
		ItemDir:              dyMultiDir,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		AssetIDs:             []string{"img_1", "img_2:vid_2", "img_3:vid_3"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: dyMultiFiles["images/01.jpg"].Bytes, SHA256: dyMultiFiles["images/01.jpg"].SHA256, Width: 80, Height: 60},
			{Role: "image", Path: "images/02.jpg", Bytes: dyMultiFiles["images/02.jpg"].Bytes, SHA256: dyMultiFiles["images/02.jpg"].SHA256, Width: 80, Height: 60, Motion: "images/02_live.mp4"},
			{Role: "motion", Path: "images/02_live.mp4", Bytes: dyMultiFiles["images/02_live.mp4"].Bytes, SHA256: dyMultiFiles["images/02_live.mp4"].SHA256, Width: 1080, Height: 1920, Duration: 2},
			{Role: "image", Path: "images/03.jpg", Bytes: dyMultiFiles["images/03.jpg"].Bytes, SHA256: dyMultiFiles["images/03.jpg"].SHA256, Width: 80, Height: 60, Motion: "images/03_live.mp4"},
			{Role: "motion", Path: "images/03_live.mp4", Bytes: dyMultiFiles["images/03_live.mp4"].Bytes, SHA256: dyMultiFiles["images/03_live.mp4"].SHA256, Width: 720, Height: 1280, Duration: 2},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "img_1", Image: "images/01.jpg", Width: 80, Height: 60},
			{
				Index: 2, Kind: "motion", MediaID: "img_2:vid_2", Image: "images/02.jpg", Motion: "images/02_live.mp4",
				Width: 80, Height: 60, Duration: 2,
				VideoInfo: &library.DouyinVideoInfo{
					MediaID: "img_2:vid_2", File: "images/02_live.mp4",
					Gear: douyinOriginalGear, QualityName: douyinOriginalQuality,
					Codec: "hevc", Width: 1080, Height: 1920, Bitrate: 6_800_000,
				},
			},
			{
				Index: 3, Kind: "motion", MediaID: "img_3:vid_3", Image: "images/03.jpg", Motion: "images/03_live.mp4",
				Width: 80, Height: 60, Duration: 2,
				VideoInfo: &library.DouyinVideoInfo{
					MediaID: "img_3:vid_3", File: "images/03_live.mp4",
					Gear: "normal_720_0", QualityName: "720P",
					Codec: "avc", Width: 720, Height: 1280, FPS: 30, Bitrate: 1_200_000,
				},
			},
		},
	}
	dyMultiPlan := WorkDownloadPlan{
		Site: site.Douyin, Kind: "dynamic", TargetID: "77001", Desc: "抖音多页实况",
		AssetIDs: []string{"img_1", "img_2:vid_2", "img_3:vid_3"},
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "img_1", Width: 80, Height: 60, ImageURLs: []string{"https://p3.douyinpic.com/1.jpg"}},
			{
				Index: 2, Kind: "live_photo", MediaID: "img_2:vid_2", Width: 80, Height: 60,
				VideoWidth: 720, VideoHeight: 1280, DurationSec: 2,
				ImageURLs:    []string{"https://p3.douyinpic.com/2.jpg"},
				OriginalURLs: []string{"https://v26.douyinvod.com/orig2.mp4"},
				VideoURLs:    []string{"https://v26.douyinvod.com/trans2.mp4"},
				Gear:         "normal_720_0", QualityName: "720P", Codec: "avc", FPS: 30, Bitrate: 1_200_000,
			},
			{
				Index: 3, Kind: "live_photo", MediaID: "img_3:vid_3", Width: 80, Height: 60,
				VideoWidth: 720, VideoHeight: 1280, DurationSec: 2,
				ImageURLs:    []string{"https://p3.douyinpic.com/3.jpg"},
				OriginalURLs: []string{"https://v26.douyinvod.com/orig3.mp4"},
				VideoURLs:    []string{"https://v26.douyinvod.com/trans3.mp4"},
				Gear:         "normal_720_0", QualityName: "720P", Codec: "avc", FPS: 30, Bitrate: 1_200_000,
			},
		},
	}
	dyMultiAllOrig := dyMultiLocal
	dyMultiAllOrig.NotePages = append([]library.NotePageRecord(nil), dyMultiLocal.NotePages...)
	p3Orig := *dyMultiLocal.NotePages[2].VideoInfo
	p3Orig.Gear = douyinOriginalGear
	p3Orig.QualityName = douyinOriginalQuality
	p3Orig.Width = 1080
	p3Orig.Height = 1920
	dyMultiAllOrig.NotePages[2].VideoInfo = &p3Orig

	dyMultiPlanLostOrig := dyMultiPlan
	dyMultiPlanLostOrig.Pages = append([]PlannedNotePage(nil), dyMultiPlan.Pages...)
	dyMultiPlanLostOrig.Pages[1].OriginalURLs = nil

	// Build a Weibo single-video local item with an active checked ceiling on a real 1280x720 MP4.
	wbCeilingDir, wbCeilingFiles := seedItemDir("wb-ceiling", map[string][]byte{"video.mp4": mp4720Bytes})
	wbCeilingProbed, _, _ := ProbeWeiboLocalVideoInfo(wbCeilingDir, library.DouyinVideoInfo{File: "video.mp4"})
	wbCeilingLocal := library.ItemMetadata{
		Version:              1,
		Site:                 string(site.Weibo),
		Kind:                 "dynamic",
		ID:                   "dynamic:50010",
		RawID:                "50010",
		ItemKey:              "weibo:dynamic:50010",
		Status:               "complete",
		Title:                "测试单视频",
		Desc:                 "测试单视频正文",
		Text:                 "测试单视频正文",
		Duration:             10,
		ItemDir:              wbCeilingDir,
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		AssetIDs:             []string{"1034:50010"},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID:        "1034:50010",
			File:           "video.mp4",
			QualityName:    "720P",
			Gear:           "720p",
			Codec:          "avc",
			Width:          1280,
			Height:         720,
			FPS:            30,
			Bitrate:        wbCeilingProbed.Bitrate,
			CheckedWidth:   1920,
			CheckedHeight:  1080,
			CheckedFPS:     30,
			CheckedBitrate: 3_500_000,
			CheckedReason:  library.WeiboCheckedReasonVerifiedCeiling,
			CheckedAt:      fixedNow.Add(-time.Hour).Format(time.RFC3339),
		},
		Media: []library.MediaFile{{
			Role:     "video",
			Path:     "video.mp4",
			Bytes:    wbCeilingFiles["video.mp4"].Bytes,
			SHA256:   wbCeilingFiles["video.mp4"].SHA256,
			Width:    1280,
			Height:   720,
			Duration: 10,
		}},
	}
	wbCeilingPlan := WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", TargetID: "50010", Desc: "测试单视频正文",
		MediaID: "1034:50010", DurationSec: 10,
		Width: 1920, Height: 1080, FPS: 30, Bitrate: 3_500_000,
		QualityName: "1080P", VideoGear: "1080p", Codec: "avc",
		VideoURLs: []string{"https://f.video.weibocdn.com/1080.mp4"},
	}

	// Build an X single-video local item.
	xSingleLocal := makeSingleVideoLocal("x-single", site.X, "dynamic", "190010", "7_190010", library.XCacheStandardVersion, library.DouyinVideoInfo{
		QualityName: "720P",
		Codec:       "avc",
		Width:       1280,
		Height:      720,
		FPS:         30,
		Bitrate:     2_200_000,
	})

	// Build an X mixed NotePages item for pure-deletion Case B (NotePages -> single video).
	xMixedDir, xMixedFiles := seedItemDir("x-mixed-puredel", map[string][]byte{
		"images/01.jpg": imgSmall,
		"images/02.mp4": mp4Bytes,
	})
	xMixedLocal := library.ItemMetadata{
		Version:              1,
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:190020",
		RawID:                "190020",
		ItemKey:              "x:dynamic:190020",
		Status:               "complete",
		Title:                "X 混排",
		Desc:                 "X 混排正文",
		Text:                 "X 混排正文",
		ItemDir:              xMixedDir,
		CacheStandardVersion: library.XCacheStandardVersion,
		AssetIDs:             []string{"3_img1", "7_vid2"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: xMixedFiles["images/01.jpg"].Bytes, SHA256: xMixedFiles["images/01.jpg"].SHA256, Width: 80, Height: 60},
			{Role: "video", Path: "images/02.mp4", Bytes: xMixedFiles["images/02.mp4"].Bytes, SHA256: xMixedFiles["images/02.mp4"].SHA256, Width: 1280, Height: 720, Duration: 10},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "3_img1", Image: "images/01.jpg", Width: 80, Height: 60},
			{
				Index: 2, Kind: "video", MediaID: "7_vid2", Video: "images/02.mp4", Width: 1280, Height: 720, Duration: 10,
				VideoInfo: &library.DouyinVideoInfo{MediaID: "7_vid2", File: "images/02.mp4", Width: 1280, Height: 720, Bitrate: 2_200_000},
			},
		},
	}

	// Build an X degraded Article stub item.
	xArtDir, _ := seedItemDir("x-article-stub", nil)
	xArtLocal := library.ItemMetadata{
		Version:              1,
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:190030",
		RawID:                "190030",
		ItemKey:              "x:dynamic:190030",
		Status:               "complete",
		Text:                 "https://t.co/synthArticleStub",
		ItemDir:              xArtDir,
		CacheStandardVersion: 2,
		Card:                 &library.ItemRichCard{Kind: "article", Title: "旧文章卡片"},
	}

	// Build a Weibo 3-image item for superset, pure deletion, conflict, NoOp, and Tier0.
	wbThreeLocal := makeMultiImageLocal("wb-three", site.Weibo, "50020", library.WeiboCacheStandardVersion, []string{"picA", "picB", "picC"})
	// Set matching large sources on wbThreeLocal so image upgrade does not fire unnecessarily.
	for i := range wbThreeLocal.Media {
		wbThreeLocal.Media[i].Source = "https://wx1.sinaimg.cn/large/" + wbThreeLocal.NotePages[i].MediaID + ".jpg"
	}

	// Build a Douyin 1-video item at std version.
	dyVidLocal := makeSingleVideoLocal("dy-single", site.Douyin, "video", "77002", "v_dy_77002", library.DouyinCacheStandardVersion, library.DouyinVideoInfo{
		Gear:        douyinOriginalGear,
		QualityName: douyinOriginalQuality,
		Codec:       "hevc",
		Width:       1080,
		Height:      1920,
		FPS:         60,
		Bitrate:     8_000_000,
	})

	// Build an unprotected local item (partial, no valid files on disk).
	unprotectedLocal := library.ItemMetadata{
		Version: 1,
		Site:    "douyin",
		Kind:    "video",
		ID:      "video:77099",
		RawID:   "77099",
		ItemKey: "douyin:video:77099",
		Status:  "partial",
		ItemDir: filepath.Join(rootDir, "missing-dir"),
	}

	type testCase struct {
		name             string
		local            library.ItemMetadata
		plan             WorkDownloadPlan
		opts             WorkEvalOptions
		wantVerdict      WorkDiffVerdict
		wantConflictKind string
		wantDowngradeDim string
		wantDowngrades   int
		wantReusedUnt    bool
		wantSuperset     bool
		wantPureDel      bool
		wantPureMatches  []int
		wantHasSafeWork  *bool
		wantTier0Reason  string
		wantSlotAction   SlotAction
		wantSlotTrigger  string
		wantErrContains  []string
	}

	boolPtr := func(v bool) *bool { return &v }

	cases := []testCase{
		{
			name:        "unprotected_local_is_safe_upgrade",
			local:       unprotectedLocal,
			plan:        WorkDownloadPlan{Site: site.Douyin, Kind: "video", TargetID: "77099", VideoURLs: []string{"https://v26.douyinvod.com/v.mp4"}},
			opts:        WorkEvalOptions{Now: fixedNow},
			wantVerdict: WorkVerdictSafeUpgrade,
		},
		{
			name:  "douyin_single_video_noop_at_original",
			local: dyVidLocal,
			plan: WorkDownloadPlan{
				Site: site.Douyin, Kind: "video", TargetID: "77002", Desc: "测试单视频正文",
				MediaID: "v_dy_77002", DurationSec: 10,
				VideoGear: douyinOriginalGear, QualityName: douyinOriginalQuality, Codec: "hevc",
				Width: 1080, Height: 1920, FPS: 60, Bitrate: 8_000_000,
				OriginalURLs: []string{"https://v26.douyinvod.com/orig.mp4"},
				VideoURLs:    []string{"https://v26.douyinvod.com/trans.mp4"},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictNoOp,
			wantHasSafeWork: boolPtr(false),
			wantSlotAction:  SlotActionNoOp,
		},
		{
			name:  "douyin_single_video_degraded_original_lost_and_resolution_drop",
			local: dyVidLocal,
			plan: WorkDownloadPlan{
				Site: site.Douyin, Kind: "video", TargetID: "77002", Desc: "测试单视频正文",
				MediaID: "v_dy_77002", DurationSec: 10,
				VideoGear: "normal_720_0", QualityName: "720P", Codec: "avc",
				Width: 720, Height: 1280, FPS: 30, Bitrate: 2_000_000,
				VideoURLs: []string{"https://v26.douyinvod.com/720.mp4"},
			},
			opts:             WorkEvalOptions{Now: fixedNow},
			wantVerdict:      WorkVerdictDegraded,
			wantDowngradeDim: "分辨率",
			wantDowngrades:   1,
			wantSlotAction:   SlotActionDegraded,
			wantErrContains:  []string{"[更低] 分辨率：本地 1080×1920 → 源站 720×1280", "[更低] 原画流：本地 有 → 源站 无"},
		},
		{
			name:  "douyin_single_video_media_id_swap_conflict",
			local: dyVidLocal,
			plan: WorkDownloadPlan{
				Site: site.Douyin, Kind: "video", TargetID: "77002", Desc: "测试单视频正文",
				MediaID: "v_dy_swapped", DurationSec: 10,
				VideoGear: douyinOriginalGear, QualityName: douyinOriginalQuality,
				Width: 1080, Height: 1920,
				OriginalURLs: []string{"https://v26.douyinvod.com/swap.mp4"},
			},
			opts:             WorkEvalOptions{Origin: "full_cache", Now: fixedNow},
			wantVerdict:      WorkVerdictConflict,
			wantConflictKind: ConflictReasonMedia,
			wantSlotAction:   SlotActionConflict,
		},
		{
			name:            "douyin_multi_page_safe_upgrade_reuses_original_slot_untouched",
			local:           dyMultiLocal,
			plan:            dyMultiPlan,
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafeUpgrade,
			wantDowngrades:  1,
			wantReusedUnt:   true,
			wantHasSafeWork: boolPtr(true),
		},
		{
			name:             "douyin_multi_page_all_original_no_safe_work_refuses_as_degraded",
			local:            dyMultiAllOrig,
			plan:             dyMultiPlan,
			opts:             WorkEvalOptions{Now: fixedNow},
			wantVerdict:      WorkVerdictDegraded,
			wantDowngradeDim: "分辨率",
			wantDowngrades:   2,
			wantErrContains:  []string{"第 2 页实况视频等 2 项分辨率低于本地"},
		},
		{
			name:             "douyin_multi_page_force_overwrite_refuses_original_downgrade",
			local:            dyMultiLocal,
			plan:             dyMultiPlan,
			opts:             WorkEvalOptions{ForceOverwrite: true, Now: fixedNow},
			wantVerdict:      WorkVerdictDegraded,
			wantDowngradeDim: "分辨率",
			wantDowngrades:   1,
		},
		{
			name:             "douyin_multi_page_lost_original_urls_refuses_even_with_pending_upgrade",
			local:            dyMultiLocal,
			plan:             dyMultiPlanLostOrig,
			opts:             WorkEvalOptions{Now: fixedNow},
			wantVerdict:      WorkVerdictDegraded,
			wantDowngradeDim: "分辨率",
			wantDowngrades:   1,
			wantErrContains:  []string{"[更低] 原画流：本地 有 → 源站 无"},
		},
		{
			name:            "weibo_single_video_respects_checked_ceiling_noop",
			local:           wbCeilingLocal,
			plan:            wbCeilingPlan,
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictNoOp,
			wantHasSafeWork: boolPtr(false),
			wantSlotAction:  SlotActionNoOp,
		},
		{
			name:            "weibo_single_video_ignore_checked_ceiling_upgrades",
			local:           wbCeilingLocal,
			plan:            wbCeilingPlan,
			opts:            WorkEvalOptions{IgnoreCheckedCeilings: true, Now: fixedNow},
			wantVerdict:     WorkVerdictSafeUpgrade,
			wantHasSafeWork: boolPtr(true),
			wantSlotAction:  SlotActionUpgrade,
			wantSlotTrigger: "video_quality",
		},
		{
			name:  "weibo_single_video_bitrate_downgrade_beyond_5pct",
			local: wbCeilingLocal,
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50010", Desc: "测试单视频正文",
				MediaID: "1034:50010", DurationSec: 10,
				Width: 1280, Height: 720, FPS: 30, Bitrate: 200_000,
				QualityName: "720P", VideoGear: "720p", Codec: "avc",
				VideoURLs: []string{"https://f.video.weibocdn.com/720_low.mp4"},
			},
			opts:             WorkEvalOptions{Now: fixedNow},
			wantVerdict:      WorkVerdictDegraded,
			wantDowngradeDim: "码率",
			wantDowngrades:   1,
			wantErrContains:  []string{"[更低] 码率：", "→ 源站 200 kbps"},
		},
		{
			name:  "weibo_multi_image_noop",
			local: wbThreeLocal,
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50020", Desc: "测试多图正文",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}, Width: 80, Height: 60},
					{Index: 2, Kind: "image", MediaID: "picB", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picB.jpg"}, Width: 80, Height: 60},
					{Index: 3, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictNoOp,
			wantHasSafeWork: boolPtr(false),
		},
		{
			name:  "weibo_multi_image_tier0_links_only",
			local: wbThreeLocal,
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50020", Desc: "测试多图正文",
				Links: []site.TextLink{{Label: "示例链接", URL: "https://example.invalid/post"}},
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}, Width: 80, Height: 60},
					{Index: 2, Kind: "image", MediaID: "picB", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picB.jpg"}, Width: 80, Height: 60},
					{Index: 3, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictTier0MetaOnly,
			wantTier0Reason: "links",
		},
		{
			name:  "weibo_multi_image_safe_superset_addition",
			local: wbThreeLocal,
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50020", Desc: "测试多图正文",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}, Width: 80, Height: 60},
					{Index: 2, Kind: "image", MediaID: "picB", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picB.jpg"}, Width: 80, Height: 60},
					{Index: 3, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}, Width: 80, Height: 60},
					{Index: 4, Kind: "image", MediaID: "picD", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picD.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafeSuperset,
			wantSuperset:    true,
			wantHasSafeWork: boolPtr(true),
		},
		{
			name:  "weibo_multi_image_safe_pure_deletion_no_upgrade",
			local: wbThreeLocal,
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50020", Desc: "测试多图正文",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}, Width: 80, Height: 60},
					{Index: 2, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafePureDeletion,
			wantPureDel:     true,
			wantPureMatches: []int{0, 2},
			wantHasSafeWork: boolPtr(false),
		},
		{
			name:  "weibo_multi_image_safe_pure_deletion_with_remaining_slot_upgrade",
			local: wbThreeLocal,
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50020", Desc: "测试多图正文",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}, Width: 160, Height: 120},
					{Index: 2, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafePureDeletion,
			wantPureDel:     true,
			wantPureMatches: []int{0, 2},
			wantHasSafeWork: boolPtr(true),
			wantSlotAction:  SlotActionUpgrade,
			wantSlotTrigger: "image_quality",
		},
		{
			name:  "weibo_multi_image_reordered_deletion_conflicts",
			local: wbThreeLocal,
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50020", Desc: "测试多图正文",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}, Width: 80, Height: 60},
					{Index: 2, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:             WorkEvalOptions{Now: fixedNow},
			wantVerdict:      WorkVerdictConflict,
			wantConflictKind: ConflictReasonMedia,
		},
		{
			name:  "weibo_text_edited_conflicts_with_sanitized_notice",
			local: wbThreeLocal,
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50020",
				Title: "含泄漏地址 https://wx1.sinaimg.cn/secret?SUB=abc",
				Desc:  "完全不同的新微博正文内容",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}, Width: 80, Height: 60},
					{Index: 2, Kind: "image", MediaID: "picB", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picB.jpg"}, Width: 80, Height: 60},
					{Index: 3, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:             WorkEvalOptions{Origin: "cache_queue", Now: fixedNow},
			wantVerdict:      WorkVerdictConflict,
			wantConflictKind: ConflictReasonText,
		},
		{
			name:  "x_single_video_hls_only_degraded",
			local: xSingleLocal,
			plan: WorkDownloadPlan{
				Site: site.X, Kind: "dynamic", TargetID: "190010", Desc: "测试单视频正文",
				MediaID: "7_190010", DurationSec: 10, Width: 1280, Height: 720,
				HLSOnly:   true,
				VideoURLs: []string{"https://video.twimg.com/synth/master.m3u8"},
			},
			opts:             WorkEvalOptions{Now: fixedNow},
			wantVerdict:      WorkVerdictDegraded,
			wantDowngradeDim: "传输格式",
			wantDowngrades:   1,
			wantSlotAction:   SlotActionDegraded,
			wantErrContains:  []string{"传输格式降级", "已保留本地 MP4"},
		},
		{
			name:  "x_single_video_bitrate_upgrade",
			local: xSingleLocal,
			plan: WorkDownloadPlan{
				Site: site.X, Kind: "dynamic", TargetID: "190010", Desc: "测试单视频正文",
				MediaID: "7_190010", DurationSec: 10, Width: 1280, Height: 720, FPS: 30, Bitrate: 4_000_000,
				QualityName: "720P", Codec: "avc",
				VideoURLs: []string{"https://video.twimg.com/synth/720_hi.mp4"},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafeUpgrade,
			wantHasSafeWork: boolPtr(true),
			wantSlotAction:  SlotActionUpgrade,
			wantSlotTrigger: "video_quality",
		},
		{
			name:  "x_mixed_pages_pure_deletion_to_single_video",
			local: xMixedLocal,
			plan: WorkDownloadPlan{
				Site: site.X, Kind: "dynamic", TargetID: "190020", Desc: "X 混排正文",
				MediaID: "7_vid2", DurationSec: 10, Width: 1280, Height: 720, Bitrate: 2_200_000,
				VideoURLs: []string{"https://video.twimg.com/synth/v2.mp4"},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafePureDeletion,
			wantPureDel:     true,
			wantPureMatches: []int{1},
			wantHasSafeWork: boolPtr(false),
		},
		{
			name:  "x_article_stub_upgrade",
			local: xArtLocal,
			plan: WorkDownloadPlan{
				Site: site.X, Kind: "dynamic", TargetID: "190030",
				Desc: "完整文章正文内容",
				Article: &PlannedArticle{
					Title:     "长文章完整标题",
					PlainText: "完整文章正文内容",
					Blocks:    []PlannedArticleBlock{{Type: "unstyled", Text: "完整文章正文内容"}},
				},
				CoverURLs: []string{"https://pbs.twimg.com/media/article_cov.jpg"},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafeUpgrade,
			wantHasSafeWork: boolPtr(true),
		},
		{
			name:  "empty_remote_media_hard_degraded",
			local: xSingleLocal,
			plan: WorkDownloadPlan{
				Site: site.X, Kind: "dynamic", TargetID: "190010", Desc: "测试单视频正文",
			},
			opts:            WorkEvalOptions{ConflictResolution: ConflictResolveUseRemote, Now: fixedNow},
			wantVerdict:     WorkVerdictDegraded,
			wantErrContains: []string{"源站当前无可用媒体"},
		},
		{
			name:  "weibo_nowm_companion_backfill_safe_upgrade",
			local: wbThreeLocal,
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50020", Desc: "测试多图正文",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}, WatermarkFreeURL: "https://wx1.sinaimg.cn/oslarge/picA.jpg", Width: 80, Height: 60},
					{Index: 2, Kind: "image", MediaID: "picB", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picB.jpg"}, Width: 80, Height: 60},
					{Index: 3, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafeUpgrade,
			wantHasSafeWork: boolPtr(true),
			wantSlotAction:  SlotActionUpgrade,
			wantSlotTrigger: "weibo_nowm",
		},
		{
			name: "weibo_long_text_expansion_safe_upgrade",
			local: func() library.ItemMetadata {
				cp := wbThreeLocal
				cp.Text = "这是一段被列表接口截断的微博正文前…"
				cp.Desc = cp.Text
				return cp
			}(),
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50020",
				Desc: "这是一段被列表接口截断的微博正文前半部分以及完整展开后的后半部分",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}, Width: 80, Height: 60},
					{Index: 2, Kind: "image", MediaID: "picB", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picB.jpg"}, Width: 80, Height: 60},
					{Index: 3, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafeUpgrade,
			wantHasSafeWork: boolPtr(true),
		},
		{
			name: "douyin_music_changed_conflict",
			local: func() library.ItemMetadata {
				cp := dyMultiLocal
				cp.Music = &library.MusicInfo{ID: "music_old", Title: "旧配乐"}
				return cp
			}(),
			plan: func() WorkDownloadPlan {
				cp := dyMultiPlan
				cp.Pages = append([]PlannedNotePage(nil), dyMultiPlan.Pages...)
				// Keep Page 2 equal quality so downgrade doesn't preempt music conflict.
				cp.Pages[1].VideoWidth = 1080
				cp.Pages[1].VideoHeight = 1920
				cp.Pages[1].Gear = douyinOriginalGear
				cp.Pages[1].QualityName = douyinOriginalQuality
				cp.Music = &PlannedMusic{ID: "music_new", Title: "新配乐"}
				return cp
			}(),
			opts:             WorkEvalOptions{Now: fixedNow},
			wantVerdict:      WorkVerdictConflict,
			wantConflictKind: ConflictReasonMedia,
		},
		{
			name: "x_thread_prepended_ancestors_safe_superset",
			local: func() library.ItemMetadata {
				m := makeMultiImageLocal("x-thread-anc", site.X, "190040", library.XCacheStandardVersion, []string{"3_focal_img"})
				m.Text = "主帖正文"
				m.Desc = "主帖正文"
				m.Thread = []library.ItemThreadPart{{ID: "190040", Text: "主帖正文", MediaIndexes: []int{1}}}
				return m
			}(),
			plan: WorkDownloadPlan{
				Site: site.X, Kind: "dynamic", TargetID: "190040", Desc: "主帖正文",
				Thread: []PlannedThreadPart{
					{ID: "190039", Text: "上文祖先帖", MediaIndexes: []int{1}},
					{ID: "190040", Text: "主帖正文", MediaIndexes: []int{2}},
					{ID: "190041", Text: "续写自回复", MediaIndexes: []int{3}},
				},
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "3_anc_img", ImageURLs: []string{"https://pbs.twimg.com/media/anc.jpg"}, Width: 80, Height: 60},
					{Index: 2, Kind: "image", MediaID: "3_focal_img", ImageURLs: []string{"https://pbs.twimg.com/media/focal.jpg"}, Width: 80, Height: 60},
					{Index: 3, Kind: "image", MediaID: "3_rep_img", ImageURLs: []string{"https://pbs.twimg.com/media/rep.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:            WorkEvalOptions{Now: fixedNow},
			wantVerdict:     WorkVerdictSafeSuperset,
			wantSuperset:    true,
			wantHasSafeWork: boolPtr(true),
		},
		{
			name: "missing_media_id_guard_on_weibo_edit_bump_conflict",
			local: func() library.ItemMetadata {
				m := makeMultiImageLocal("wb-idless-guard", site.Weibo, "50030", library.WeiboCacheStandardVersion, []string{""})
				m.NeedsMediaIDBackfill = true
				return m
			}(),
			plan: WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: "50030", Desc: "测试多图正文", EditCount: 1,
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: "006newpicid", ImageURLs: []string{"https://wx1.sinaimg.cn/large/006newpicid.jpg"}, Width: 80, Height: 60},
				},
			},
			opts:             WorkEvalOptions{Now: fixedNow},
			wantVerdict:      WorkVerdictConflict,
			wantConflictKind: ConflictReasonMedia,
			wantSlotAction:   SlotActionConflict,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			report := EvaluateWorkPlan(tc.local, tc.plan, tc.opts)
			if report.Verdict != tc.wantVerdict {
				t.Fatalf("Verdict = %q, want %q (report=%+v)", report.Verdict, tc.wantVerdict, report)
			}
			if len(report.RemoteFingerprint) != 64 {
				t.Fatalf("RemoteFingerprint len = %d, want 64 (%q)", len(report.RemoteFingerprint), report.RemoteFingerprint)
			}
			if tc.wantConflictKind != "" {
				if !report.IsConflict() || report.Conflict.ReasonKind != tc.wantConflictKind {
					t.Fatalf("Conflict = %+v, want ReasonKind=%q", report.Conflict, tc.wantConflictKind)
				}
				if strings.Contains(report.Conflict.Title, "https://") || strings.Contains(report.Conflict.Title, "SUB=") {
					t.Fatalf("ConflictNotice leaked raw URL/secret in Title: %q", report.Conflict.Title)
				}
			}
			if tc.wantDowngrades > 0 && len(report.Downgrades) != tc.wantDowngrades {
				t.Fatalf("len(Downgrades) = %d, want %d (%+v)", len(report.Downgrades), tc.wantDowngrades, report.Downgrades)
			}
			if tc.wantDowngradeDim != "" && (len(report.Downgrades) == 0 || report.Downgrades[0].Dimension != tc.wantDowngradeDim) {
				t.Fatalf("Downgrades[0].Dimension = %+v, want %q", report.Downgrades, tc.wantDowngradeDim)
			}
			if report.DowngradesReusedUntouched != tc.wantReusedUnt {
				t.Fatalf("DowngradesReusedUntouched = %v, want %v", report.DowngradesReusedUntouched, tc.wantReusedUnt)
			}
			if report.IsSuperset != tc.wantSuperset {
				t.Fatalf("IsSuperset = %v, want %v", report.IsSuperset, tc.wantSuperset)
			}
			if report.IsPureDeletion != tc.wantPureDel {
				t.Fatalf("IsPureDeletion = %v, want %v", report.IsPureDeletion, tc.wantPureDel)
			}
			if tc.wantPureMatches != nil && !reflect.DeepEqual(report.PureDeletionMatches, tc.wantPureMatches) {
				t.Fatalf("PureDeletionMatches = %v, want %v", report.PureDeletionMatches, tc.wantPureMatches)
			}
			if tc.wantHasSafeWork != nil && report.HasSafeWork() != *tc.wantHasSafeWork {
				t.Fatalf("HasSafeWork() = %v (reasons=%v), want %v", report.HasSafeWork(), report.SafeWorkReasons, *tc.wantHasSafeWork)
			}
			if tc.wantTier0Reason != "" {
				found := false
				for _, r := range report.Tier0Reasons {
					if r == tc.wantTier0Reason {
						found = true
						break
					}
				}
				if !found {
					t.Fatalf("Tier0Reasons = %v, want to contain %q", report.Tier0Reasons, tc.wantTier0Reason)
				}
			}
			if tc.wantSlotAction != "" {
				if len(report.Slots) == 0 || report.Slots[0].Action != tc.wantSlotAction {
					t.Fatalf("Slots[0] = %+v, want Action=%q", report.Slots, tc.wantSlotAction)
				}
			}
			if tc.wantSlotTrigger != "" {
				if len(report.Slots) == 0 || report.Slots[0].UpgradeTrigger != tc.wantSlotTrigger {
					t.Fatalf("Slots[0] = %+v, want UpgradeTrigger=%q", report.Slots, tc.wantSlotTrigger)
				}
			}
			if len(tc.wantErrContains) > 0 {
				degErr := report.DegradedError()
				if !errors.Is(degErr, ErrRemoteDegradedRefused) {
					t.Fatalf("DegradedError() = %v, want ErrRemoteDegradedRefused", degErr)
				}
				for _, sub := range tc.wantErrContains {
					if !strings.Contains(degErr.Error(), sub) {
						t.Fatalf("DegradedError() missing %q:\n%s", sub, degErr.Error())
					}
				}
			} else if report.Verdict != WorkVerdictDegraded && report.DegradedError() != nil {
				t.Fatalf("non-degraded verdict %q returned unexpected DegradedError: %v", report.Verdict, report.DegradedError())
			}

			// Verify parity with classifyWorkPlanVsLocalWithMode.
			notice, isConflict, degErr := classifyWorkPlanVsLocalWithMode(
				tc.local, tc.plan, tc.local.ItemKey, tc.local.RawID, nil,
				tc.opts.ConflictResolution, tc.opts.ForceOverwrite, tc.opts.DownloadSettings, fixedNow,
			)
			if (degErr != nil) != report.IsDegraded() {
				t.Fatalf("classifyWorkPlanVsLocalWithMode degErr=%v disagrees with EvaluateWorkPlan IsDegraded=%v", degErr, report.IsDegraded())
			}
			if isConflict != report.IsConflict() {
				t.Fatalf("classifyWorkPlanVsLocalWithMode isConflict=%v disagrees with EvaluateWorkPlan IsConflict=%v", isConflict, report.IsConflict())
			}
			if isConflict && notice.ReasonKind != report.Conflict.ReasonKind {
				t.Fatalf("ReasonKind mismatch: classify=%q eval=%q", notice.ReasonKind, report.Conflict.ReasonKind)
			}
		})
	}
}

func TestEvaluateWorkPlanDerivedLocalMediaIDsAndPurity(t *testing.T) {
	t.Parallel()

	imgSmall := buildDistinctSynthJPEG(t, 80, 60, color.RGBA{R: 50, G: 130, B: 210, A: 255})
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	sites := []struct {
		name      string
		site      site.ID
		stdVer    int
		rawSource string
		sameID    string
		sameURL   string
		swapID    string
		swapURL   string
	}{
		{
			name:      "douyin",
			site:      site.Douyin,
			stdVer:    library.DouyinCacheStandardVersion,
			rawSource: "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/evalOrig123456~tplv-dy-aweme-images:q75.jpeg?x-expires=123",
			sameID:    "tos-cn-i-0813_evalOrig123456",
			sameURL:   "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/evalOrig123456~tplv-dy-aweme-images:q75.jpeg",
			swapID:    "tos-cn-i-0813_evalSwap999999",
			swapURL:   "https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/evalSwap999999~tplv-dy-aweme-images:q75.jpeg",
		},
		{
			name:      "weibo",
			site:      site.Weibo,
			stdVer:    library.WeiboCacheStandardVersion,
			rawSource: "https://wx1.sinaimg.cn/large/006eval12ly1abcdef12345.jpg",
			sameID:    "006eval12ly1abcdef12345",
			sameURL:   "https://wx1.sinaimg.cn/large/006eval12ly1abcdef12345.jpg",
			swapID:    "006swap99ly1zzzzzz99999",
			swapURL:   "https://wx1.sinaimg.cn/large/006swap99ly1zzzzzz99999.jpg",
		},
		{
			name:      "x",
			site:      site.X,
			stdVer:    library.XCacheStandardVersion,
			rawSource: "https://pbs.twimg.com/media/EvalOrigXTok123?format=jpg&name=orig",
			sameID:    "3_1900111222333",
			sameURL:   "https://pbs.twimg.com/media/EvalOrigXTok123?format=jpg&name=orig",
			swapID:    "3_1900999888777",
			swapURL:   "https://pbs.twimg.com/media/EvalSwapXTok999?format=jpg&name=orig",
		},
	}

	for _, tc := range sites {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			itemDir := t.TempDir()
			sz, sha := seedValidLocalFile(t, itemDir, "images/01.jpg", imgSmall)
			rawMeta := map[string]any{
				"version": 1, "site": string(tc.site), "kind": "dynamic",
				"id": string(tc.site) + ":dynamic:36901", "rawId": "36901",
				"status": "complete", "desc": "正文未变", "text": "正文未变",
				"cacheStandardVersion": tc.stdVer,
				"notePages": []map[string]any{
					{"index": 1, "kind": "image", "image": "images/01.jpg", "width": 80, "height": 60},
				},
				"media": []map[string]any{
					{"role": "image", "path": "images/01.jpg", "source": tc.rawSource, "bytes": sz, "sha256": sha, "width": 80, "height": 60},
				},
			}
			rawJSON, err := json.Marshal(rawMeta)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(itemDir, "item.json"), rawJSON, 0o600); err != nil {
				t.Fatal(err)
			}
			local, err := library.ParseItemMetadata(rawJSON)
			if err != nil {
				t.Fatal(err)
			}
			local.ItemDir = itemDir
			local.ItemKey = string(tc.site) + ":dynamic:36901"

			// Verify EvaluateWorkPlan is pure and does not mutate caller's NotePages/AssetIDs.
			samePlan := WorkDownloadPlan{
				Site: tc.site, Kind: "dynamic", TargetID: "36901", Desc: "正文未变",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: tc.sameID, ImageURLs: []string{tc.sameURL}, Width: 80, Height: 60},
				},
			}
			sameReport := EvaluateWorkPlan(local, samePlan, WorkEvalOptions{
				DownloadSettings: settings.DownloadSettings{},
				Now:              fixedNow,
			})
			if !sameReport.DerivedLocalMediaIDs {
				t.Fatalf("%s: expected DerivedLocalMediaIDs=true", tc.name)
			}
			if sameReport.Verdict != WorkVerdictTier0MetaOnly {
				t.Fatalf("%s same plan Verdict = %q, want %q (report=%+v)", tc.name, sameReport.Verdict, WorkVerdictTier0MetaOnly, sameReport)
			}
			if local.NotePages[0].MediaID != "" || len(local.AssetIDs) != 0 {
				t.Fatalf("%s: EvaluateWorkPlan mutated caller local metadata: NotePages=%+v AssetIDs=%v", tc.name, local.NotePages, local.AssetIDs)
			}

			// Swapped image with identical dims must conflict via offline derived media ID.
			swapPlan := WorkDownloadPlan{
				Site: tc.site, Kind: "dynamic", TargetID: "36901", Desc: "正文未变",
				Pages: []PlannedNotePage{
					{Index: 1, Kind: "image", MediaID: tc.swapID, ImageURLs: []string{tc.swapURL}, Width: 80, Height: 60},
				},
			}
			swapReport := EvaluateWorkPlan(local, swapPlan, WorkEvalOptions{Now: fixedNow})
			if !swapReport.DerivedLocalMediaIDs {
				t.Fatalf("%s swap: expected DerivedLocalMediaIDs=true", tc.name)
			}
			if swapReport.Verdict != WorkVerdictConflict || !swapReport.IsConflict() || swapReport.Conflict.ReasonKind != ConflictReasonMedia {
				t.Fatalf("%s swap: expected ConflictReasonMedia, got verdict=%q conflict=%+v", tc.name, swapReport.Verdict, swapReport.Conflict)
			}
			if len(swapReport.Slots) != 1 || swapReport.Slots[0].Action != SlotActionConflict {
				t.Fatalf("%s swap: expected Slots[0].Action=conflict, got %+v", tc.name, swapReport.Slots)
			}
		})
	}
}

func TestEvaluateWorkPlanPureDeletionCaseBPreflightDowngradeSymmetry(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 12, 10, 0, 0, 0, 0, time.UTC)

	tests := []struct {
		name     string
		siteID   site.ID
		stdVer   int
		imgID    string
		vidID    string
		videoURL string
	}{
		{
			name:     "weibo_mixed_to_single_video",
			siteID:   site.Weibo,
			stdVer:   library.WeiboCacheStandardVersion,
			imgID:    "005XpicDelB",
			vidID:    "1034:500999888",
			videoURL: "https://f.video.weibocdn.com/synth/caseb.mp4",
		},
		{
			name:     "x_mixed_to_single_video",
			siteID:   site.X,
			stdVer:   library.XCacheStandardVersion,
			imgID:    "3_19990001",
			vidID:    "7_19990002",
			videoURL: "https://video.twimg.com/ext_tw_video/19990002/pu/vid/caseb.mp4",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			local := library.ItemMetadata{
				ItemKey:              string(tc.siteID) + ":dynamic:99001",
				RawID:                "99001",
				Site:                 string(tc.siteID),
				Kind:                 "dynamic",
				Status:               "complete",
				Text:                 "混排删图留视频",
				CacheStandardVersion: tc.stdVer,
				AssetIDs:             []string{tc.imgID, tc.vidID},
				Media: []library.MediaFile{
					{Role: "image", Path: "images/01.jpg", Width: 1080, Height: 1440},
					{Role: "video", Path: "images/02.mp4", Width: 1920, Height: 1080, Duration: 20},
				},
				NotePages: []library.NotePageRecord{
					{Index: 1, Kind: "image", MediaID: tc.imgID, Image: "images/01.jpg", Width: 1080, Height: 1440},
					{
						Index: 2, Kind: "video", MediaID: tc.vidID, Video: "images/02.mp4",
						Width: 1920, Height: 1080, Duration: 20,
						VideoInfo: &library.DouyinVideoInfo{
							File: "images/02.mp4", MediaID: tc.vidID,
							Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000,
						},
					},
				},
			}

			// Lower-resolution single video on Case B pure deletion must return Degraded (not SafePureDeletion).
			degradedPlan := WorkDownloadPlan{
				Site: tc.siteID, Kind: "dynamic", TargetID: "99001",
				Desc: "混排删图留视频", MediaID: tc.vidID, AssetIDs: []string{tc.vidID},
				DurationSec: 20, Width: 1280, Height: 720, FPS: 30, Bitrate: 1_500_000,
				VideoURLs: []string{tc.videoURL},
			}
			for _, trust := range []bool{false, true} {
				var evalLocal library.ItemMetadata
				if trust {
					evalLocal = local
				} else {
					dir := t.TempDir()
					if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
						t.Fatal(err)
					}
					imgBytes := []byte("synth-img")
					vidBytes := []byte("synth-vid")
					imgSHA := fmt.Sprintf("%x", sha256.Sum256(imgBytes))
					vidSHA := fmt.Sprintf("%x", sha256.Sum256(vidBytes))
					if err := os.WriteFile(filepath.Join(dir, "images", "01.jpg"), imgBytes, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(dir, "images", "02.mp4"), vidBytes, 0o600); err != nil {
						t.Fatal(err)
					}
					evalLocal = local
					evalLocal.ItemDir = dir
					evalLocal.Media = []library.MediaFile{
						{Role: "image", Path: "images/01.jpg", Width: 1080, Height: 1440, Bytes: int64(len(imgBytes)), SHA256: imgSHA},
						{Role: "video", Path: "images/02.mp4", Width: 1920, Height: 1080, Duration: 20, Bytes: int64(len(vidBytes)), SHA256: vidSHA},
					}
				}
				rep := EvaluateWorkPlan(evalLocal, degradedPlan, WorkEvalOptions{
					TrustManifestMedia: trust,
					DisableWeiboNoWM:   true,
					Now:                fixedNow,
				})
				if rep.Verdict != WorkVerdictDegraded || !rep.IsDegraded() {
					t.Fatalf("trust=%v: Case B lower-res video Verdict = %q, want %q (report=%+v)", trust, rep.Verdict, WorkVerdictDegraded, rep)
				}
				if len(rep.Downgrades) != 1 || rep.Downgrades[0].Dimension != "分辨率" {
					t.Fatalf("trust=%v: expected single resolution DowngradeDetail, got %+v", trust, rep.Downgrades)
				}
				if !errors.Is(rep.DegradedError(), ErrRemoteDegradedRefused) {
					t.Fatalf("trust=%v: DegradedError() = %v, want ErrRemoteDegradedRefused", trust, rep.DegradedError())
				}
			}

			// Equal-quality Case B pure deletion -> SafePureDeletion with HasSafeWork() == false.
			equalPlan := degradedPlan
			equalPlan.Width, equalPlan.Height, equalPlan.Bitrate = 1920, 1080, 4_000_000
			equalRep := EvaluateWorkPlan(local, equalPlan, WorkEvalOptions{TrustManifestMedia: true, DisableWeiboNoWM: true, Now: fixedNow})
			if equalRep.Verdict != WorkVerdictSafePureDeletion || equalRep.HasSafeWork() {
				t.Fatalf("equal-quality Case B Verdict = %q HasSafeWork = %v, want SafePureDeletion / false (reasons=%v)", equalRep.Verdict, equalRep.HasSafeWork(), equalRep.SafeWorkReasons)
			}

			// Higher-quality Case B pure deletion -> SafePureDeletion with HasSafeWork() == true.
			upgradePlan := degradedPlan
			upgradePlan.Width, upgradePlan.Height, upgradePlan.Bitrate = 3840, 2160, 12_000_000
			upgradeRep := EvaluateWorkPlan(local, upgradePlan, WorkEvalOptions{TrustManifestMedia: true, DisableWeiboNoWM: true, Now: fixedNow})
			if upgradeRep.Verdict != WorkVerdictSafePureDeletion || !upgradeRep.HasSafeWork() {
				t.Fatalf("higher-quality Case B Verdict = %q HasSafeWork = %v, want SafePureDeletion / true (reasons=%v)", upgradeRep.Verdict, upgradeRep.HasSafeWork(), upgradeRep.SafeWorkReasons)
			}

			// 2-video Case B cover anti-loop: deleting video 1 while keeping video 2
			// with SaveCover=true must NOT compare plan.CoverURLs against deleted video 1's
			// top-level Role:"cover" entry (which would cause an infinite cover_upgrade loop).
			cov1URL := "https://pbs.twimg.com/ext_tw_video_thumb/1/pu/img/thumb1.jpg?name=orig"
			cov2URL := "https://pbs.twimg.com/ext_tw_video_thumb/2/pu/img/thumb2.jpg?name=orig"
			if tc.siteID == site.Weibo {
				cov1URL = "https://wx1.sinaimg.cn/large/thumb1.jpg"
				cov2URL = "https://wx1.sinaimg.cn/large/thumb2.jpg"
			}
			twoVidLocal := library.ItemMetadata{
				ItemKey:              string(tc.siteID) + ":dynamic:99002",
				RawID:                "99002",
				Site:                 string(tc.siteID),
				Kind:                 "dynamic",
				Status:               "complete",
				Text:                 "双视频删首留尾",
				CacheStandardVersion: tc.stdVer,
				AssetIDs:             []string{"vid_del_1", tc.vidID},
				Media: []library.MediaFile{
					{Role: "video", Path: "images/01.mp4", Width: 1920, Height: 1080, Duration: 15},
					{Role: "cover", Path: "images/01_cover.jpg", Source: cov1URL, Width: 1280, Height: 720},
					{Role: "video", Path: "images/02.mp4", Width: 1920, Height: 1080, Duration: 20},
					{Role: "cover", Path: "images/02_cover.jpg", Source: cov2URL, Width: 1280, Height: 720},
				},
				NotePages: []library.NotePageRecord{
					{
						Index: 1, Kind: "video", MediaID: "vid_del_1", Video: "images/01.mp4", Cover: "images/01_cover.jpg",
						Width: 1920, Height: 1080, Duration: 15,
						VideoInfo: &library.DouyinVideoInfo{File: "images/01.mp4", MediaID: "vid_del_1", Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000},
					},
					{
						Index: 2, Kind: "video", MediaID: tc.vidID, Video: "images/02.mp4", Cover: "images/02_cover.jpg",
						Width: 1920, Height: 1080, Duration: 20,
						VideoInfo: &library.DouyinVideoInfo{File: "images/02.mp4", MediaID: tc.vidID, Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000},
					},
				},
			}
			twoVidPlan := equalPlan
			twoVidPlan.TargetID = "99002"
			twoVidPlan.Desc = "双视频删首留尾"
			twoVidPlan.CoverURLs = []string{cov2URL}
			twoVidRep := EvaluateWorkPlan(twoVidLocal, twoVidPlan, WorkEvalOptions{
				DownloadSettings:   settings.DownloadSettings{SaveCover: true},
				TrustManifestMedia: true,
				DisableWeiboNoWM:   true,
				Now:                fixedNow,
			})
			if twoVidRep.Verdict != WorkVerdictSafePureDeletion || twoVidRep.HasSafeWork() {
				t.Fatalf("2-video Case B cover anti-loop Verdict = %q HasSafeWork = %v reasons=%v, want SafePureDeletion / false",
					twoVidRep.Verdict, twoVidRep.HasSafeWork(), twoVidRep.SafeWorkReasons)
			}

			if tc.siteID == site.X {
				// X >= XCacheStandardVersion with missing page cover must not emit spurious missing_cover on Case B.
				noCovLocal := twoVidLocal
				noCovLocal.Media = []library.MediaFile{
					{Role: "video", Path: "images/01.mp4", Width: 1920, Height: 1080, Duration: 15},
					{Role: "video", Path: "images/02.mp4", Width: 1920, Height: 1080, Duration: 20},
				}
				noCovLocal.NotePages = append([]library.NotePageRecord(nil), twoVidLocal.NotePages...)
				noCovLocal.NotePages[0].Cover = ""
				noCovLocal.NotePages[1].Cover = ""
				noCovRep := EvaluateWorkPlan(noCovLocal, twoVidPlan, WorkEvalOptions{
					DownloadSettings:   settings.DownloadSettings{SaveCover: true},
					TrustManifestMedia: true,
					Now:                fixedNow,
				})
				if noCovRep.Verdict != WorkVerdictSafePureDeletion || noCovRep.HasSafeWork() {
					t.Fatalf("X >= std Case B missing page cover Verdict = %q HasSafeWork = %v reasons=%v, want SafePureDeletion / false",
						noCovRep.Verdict, noCovRep.HasSafeWork(), noCovRep.SafeWorkReasons)
				}

				// Legacy Case B page with VideoInfo == nil below XCacheStandardVersion must still detect upgrade.
				legacyNilInfo := noCovLocal
				legacyNilInfo.CacheStandardVersion = 2
				legacyNilInfo.NotePages = append([]library.NotePageRecord(nil), noCovLocal.NotePages...)
				legacyNilInfo.NotePages[1].VideoInfo = nil
				legacyNilRep := EvaluateWorkPlan(legacyNilInfo, twoVidPlan, WorkEvalOptions{
					DownloadSettings:   settings.DownloadSettings{SaveCover: true},
					TrustManifestMedia: true,
					Now:                fixedNow,
				})
				if legacyNilRep.Verdict != WorkVerdictSafePureDeletion || !legacyNilRep.HasSafeWork() {
					t.Fatalf("X < std Case B nil VideoInfo Verdict = %q HasSafeWork = %v reasons=%v, want SafePureDeletion / true",
						legacyNilRep.Verdict, legacyNilRep.HasSafeWork(), legacyNilRep.SafeWorkReasons)
				}
			}
		})
	}
}

func formatTwoDigit(n int) string {
	if n < 10 {
		return "0" + string(rune('0'+n))
	}
	return string(rune('0'+n/10)) + string(rune('0'+n%10))
}

func TestEvaluateWorkPlanEmptyBodyFallbackTitleNoFalseTextConflict(t *testing.T) {
	t.Parallel()
	fixedNow := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)

	// 1. X empty-body quote post whose display Title is borrowed from Quoted.Text:
	//    TrustManifestMedia=true must NOT flag ConflictReasonText, and fingerprint uses focalText="".
	xQuoteAssets := []string{"3_q_own_1", "3_q_own_2", "3_q_orig_3", "3_q_orig_4", "3_q_orig_5"}
	xQuoteLocal := library.ItemMetadata{
		ItemKey:              "x:dynamic:1990000000000001001",
		RawID:                "1990000000000001001",
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Quoted origin summer note",
		Desc:                 "",
		Text:                 "",
		DynamicType:          "forward",
		TypeLabel:            "引用帖子",
		CacheStandardVersion: library.XCacheStandardVersion,
		AssetIDs:             xQuoteAssets,
		Origin: &library.ItemOrigin{
			Site: "x",
			ID:   "1990000000000001000",
			Text: "Quoted origin summer note",
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Width: 946, Height: 2048},
			{Role: "image", Path: "images/02.jpg", Width: 1064, Height: 2048},
			{Role: "image", Path: "images/03.jpg", FromOrigin: true, Width: 946, Height: 2048},
			{Role: "image", Path: "images/04.jpg", FromOrigin: true, Width: 946, Height: 2048},
			{Role: "image", Path: "images/05.jpg", FromOrigin: true, Width: 946, Height: 2048},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: xQuoteAssets[0], Image: "images/01.jpg", Width: 946, Height: 2048},
			{Index: 2, Kind: "image", MediaID: xQuoteAssets[1], Image: "images/02.jpg", Width: 1064, Height: 2048},
			{Index: 3, Kind: "image", MediaID: xQuoteAssets[2], FromOrigin: true, Image: "images/03.jpg", Width: 946, Height: 2048},
			{Index: 4, Kind: "image", MediaID: xQuoteAssets[3], FromOrigin: true, Image: "images/04.jpg", Width: 946, Height: 2048},
			{Index: 5, Kind: "image", MediaID: xQuoteAssets[4], FromOrigin: true, Image: "images/05.jpg", Width: 946, Height: 2048},
		},
	}
	xQuotePlan := WorkDownloadPlan{
		Site:       site.X,
		Kind:       "dynamic",
		TargetID:   "1990000000000001001",
		Title:      "Quoted origin summer note",
		Desc:       "",
		IsForward:  true,
		IsQuote:    true,
		OriginID:   "1990000000000001000",
		OriginText: "Quoted origin summer note",
		AssetIDs:   xQuoteAssets,
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: xQuoteAssets[0], ImageURLs: []string{"https://pbs.twimg.com/media/Q1.jpg?name=orig"}, Width: 946, Height: 2048},
			{Index: 2, Kind: "image", MediaID: xQuoteAssets[1], ImageURLs: []string{"https://pbs.twimg.com/media/Q2.jpg?name=orig"}, Width: 1064, Height: 2048},
			{Index: 3, Kind: "image", MediaID: xQuoteAssets[2], FromOrigin: true, ImageURLs: []string{"https://pbs.twimg.com/media/Q3.jpg?name=orig"}, Width: 946, Height: 2048},
			{Index: 4, Kind: "image", MediaID: xQuoteAssets[3], FromOrigin: true, ImageURLs: []string{"https://pbs.twimg.com/media/Q4.jpg?name=orig"}, Width: 946, Height: 2048},
			{Index: 5, Kind: "image", MediaID: xQuoteAssets[4], FromOrigin: true, ImageURLs: []string{"https://pbs.twimg.com/media/Q5.jpg?name=orig"}, Width: 946, Height: 2048},
		},
	}

	rep := EvaluateWorkPlan(xQuoteLocal, xQuotePlan, WorkEvalOptions{
		ItemKey:            xQuoteLocal.ItemKey,
		RawID:              xQuoteLocal.RawID,
		Origin:             "full_cache",
		TrustManifestMedia: true,
		Now:                fixedNow,
	})
	if rep.Verdict != WorkVerdictNoOp || rep.IsConflict() {
		t.Fatalf("empty-body X quote post Verdict = %q conflict = %+v, want WorkVerdictNoOp", rep.Verdict, rep.Conflict)
	}
	wantEmptyFP := WorkConflictFingerprint("x", "dynamic", xQuoteLocal.RawID, xQuoteAssets, 0, 5, 0, "")
	if rep.RemoteFingerprint != wantEmptyFP {
		t.Fatalf("RemoteFingerprint = %q, want empty-focal-text fingerprint %q", rep.RemoteFingerprint, wantEmptyFP)
	}

	// 2. Genuine addition of quote commentary MUST still trigger ConflictReasonText.
	xQuoteAddedText := xQuotePlan
	xQuoteAddedText.Desc = "Added real commentary"
	xQuoteAddedText.Title = "Added real commentary"
	repAdded := EvaluateWorkPlan(xQuoteLocal, xQuoteAddedText, WorkEvalOptions{
		ItemKey:            xQuoteLocal.ItemKey,
		RawID:              xQuoteLocal.RawID,
		Origin:             "full_cache",
		TrustManifestMedia: true,
		Now:                fixedNow,
	})
	if repAdded.Verdict != WorkVerdictConflict || repAdded.Conflict == nil || repAdded.Conflict.ReasonKind != ConflictReasonText {
		t.Fatalf("genuine text addition Verdict = %q conflict = %+v, want ConflictReasonText", repAdded.Verdict, repAdded.Conflict)
	}

	// 3. X empty-body card post (Title borrowed from Card.Title) must also return WorkVerdictNoOp.
	xCardLocal := library.ItemMetadata{
		ItemKey:              "x:dynamic:1990000000000001002",
		RawID:                "1990000000000001002",
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Card Summary Headline",
		Desc:                 "",
		Text:                 "",
		CacheStandardVersion: library.XCacheStandardVersion,
		Card:                 &library.ItemRichCard{Kind: "url", Title: "Card Summary Headline"},
	}
	xCardPlan := WorkDownloadPlan{
		Site:     site.X,
		Kind:     "dynamic",
		TargetID: xCardLocal.RawID,
		Title:    "Card Summary Headline",
		Desc:     "",
	}
	if repCard := EvaluateWorkPlan(xCardLocal, xCardPlan, WorkEvalOptions{
		ItemKey:            xCardLocal.ItemKey,
		RawID:              xCardLocal.RawID,
		TrustManifestMedia: true,
		Now:                fixedNow,
	}); repCard.Verdict != WorkVerdictNoOp || repCard.IsConflict() {
		t.Fatalf("empty-body X card post Verdict = %q conflict = %+v, want WorkVerdictNoOp", repCard.Verdict, repCard.Conflict)
	}

	// 4. Weibo empty-body forward post (Title borrowed from Retweeted.Text) must return WorkVerdictNoOp,
	//    while clearing previously non-empty local body text MUST still conflict.
	wbLocal := library.ItemMetadata{
		ItemKey:              "weibo:dynamic:5099000000001003",
		RawID:                "5099000000001003",
		Site:                 "weibo",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Origin weibo body",
		Desc:                 "",
		Text:                 "",
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		AssetIDs:             []string{"005XwbOrig01"},
		Origin:               &library.ItemOrigin{Site: "weibo", ID: "5099000000001000", Text: "Origin weibo body"},
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.jpg", FromOrigin: true, Width: 800, Height: 600}},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "005XwbOrig01", FromOrigin: true, Image: "images/01.jpg", Width: 800, Height: 600}},
	}
	wbPlan := WorkDownloadPlan{
		Site:       site.Weibo,
		Kind:       "dynamic",
		TargetID:   wbLocal.RawID,
		Title:      "Origin weibo body",
		Desc:       "",
		IsForward:  true,
		OriginID:   "5099000000001000",
		OriginText: "Origin weibo body",
		AssetIDs:   []string{"005XwbOrig01"},
		Pages:      []PlannedNotePage{{Index: 1, Kind: "image", MediaID: "005XwbOrig01", FromOrigin: true, ImageURLs: []string{"https://wx1.sinaimg.cn/large/005XwbOrig01.jpg"}, Width: 800, Height: 600}},
	}
	if repWB := EvaluateWorkPlan(wbLocal, wbPlan, WorkEvalOptions{
		ItemKey:            wbLocal.ItemKey,
		RawID:              wbLocal.RawID,
		TrustManifestMedia: true,
		DisableWeiboNoWM:   true,
		Now:                fixedNow,
	}); repWB.Verdict != WorkVerdictNoOp || repWB.IsConflict() {
		t.Fatalf("empty-body Weibo forward Verdict = %q conflict = %+v, want WorkVerdictNoOp", repWB.Verdict, repWB.Conflict)
	}

	wbHadBody := wbLocal
	wbHadBody.Desc = "Original commentary"
	wbHadBody.Text = "Original commentary"
	if repCleared := EvaluateWorkPlan(wbHadBody, wbPlan, WorkEvalOptions{
		ItemKey:            wbHadBody.ItemKey,
		RawID:              wbHadBody.RawID,
		TrustManifestMedia: true,
		DisableWeiboNoWM:   true,
		Now:                fixedNow,
	}); repCleared.Verdict != WorkVerdictConflict || repCleared.Conflict == nil || repCleared.Conflict.ReasonKind != ConflictReasonText {
		t.Fatalf("clearing existing body text Verdict = %q conflict = %+v, want ConflictReasonText", repCleared.Verdict, repCleared.Conflict)
	}
}
