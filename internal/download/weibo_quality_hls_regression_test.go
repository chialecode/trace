package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image/color"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

func TestWeiboMixedMediaVideoNilVideoInfoProbesDiskUpgradesAndNeverCorruptsReuse(t *testing.T) {
	t.Parallel()

	mp4720 := buildProgressiveMP4WithSpecs(t, 1280, 720, 30, 8*1024)
	mp41080 := buildProgressiveMP4WithSpecs(t, 1920, 1080, 30, 32*1024)
	coverJPG := makeWatermarkTestJPEG(t, 160, 90, color.RGBA{R: 50, G: 110, B: 200, A: 255})

	var (
		hits1080    atomic.Int32
		hitsFake720 atomic.Int32
	)
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/large/mix_cov.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(coverJPG)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(bytes.NewReader(coverJPG)),
			}, nil
		case "/vid_1080.mp4":
			hits1080.Add(1)
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(mp41080)),
				Header:        http.Header{"Content-Type": []string{"video/mp4"}},
				Body:          io.NopCloser(bytes.NewReader(mp41080)),
			}, nil
		case "/vid_fake_1440_is_720.mp4":
			hitsFake720.Add(1)
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(mp4720)),
				Header:        http.Header{"Content-Type": []string{"video/mp4"}},
				Body:          io.NopCloser(bytes.NewReader(mp4720)),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
		}
	})

	mgr, libStore, _, dbPath, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	cacheDir := filepath.Join(filepath.Dir(dbPath), "cache")
	mgr.SetMediaTransportWrap(func(http.RoundTripper) http.RoundTripper { return rt })
	mgr.SetBackoffScale(time.Millisecond)
	transport := site.WeiboMediaTransport("", false)

	seedMixedPostNilVideoInfo := func(mid string, localMP4 []byte, noteW, noteH int) library.ItemMetadata {
		itemKey := "weibo:dynamic:" + mid
		itemDir := filepath.Join(cacheDir, "weibo", "100001", "posts", mid)
		if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "images", "01.jpg"), coverJPG, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "images", "01.mp4"), localMP4, 0o600); err != nil {
			t.Fatal(err)
		}
		covSum := sha256.Sum256(coverJPG)
		vidSum := sha256.Sum256(localMP4)
		meta := library.ItemMetadata{
			CacheStandardVersion: library.WeiboCacheStandardVersion,
			ItemKey:              itemKey,
			Site:                 string(site.Weibo),
			Kind:                 "dynamic",
			ID:                   mid,
			RawID:                mid,
			Title:                "混排视频VideoInfo为空回归",
			Desc:                 "混排视频VideoInfo为空回归",
			Text:                 "混排视频VideoInfo为空回归",
			Status:               "complete",
			Author:               library.ItemAuthor{Site: string(site.Weibo), UID: "100001", Name: "合成博主"},
			AssetIDs:             []string{"1034_" + mid},
			Media: []library.MediaFile{
				{Role: "cover", Path: "images/01.jpg", Bytes: int64(len(coverJPG)), SHA256: hex.EncodeToString(covSum[:]), Width: 160, Height: 90, Source: "https://wx1.sinaimg.cn/large/mix_cov.jpg"},
				{Role: "video", Path: "images/01.mp4", Bytes: int64(len(localMP4)), SHA256: hex.EncodeToString(vidSum[:]), Width: noteW, Height: noteH},
			},
			NotePages: []library.NotePageRecord{
				{
					Index:     1,
					Kind:      "video",
					MediaID:   "1034_" + mid,
					Cover:     "images/01.jpg",
					Video:     "images/01.mp4",
					Width:     noteW,
					Height:    noteH,
					VideoInfo: nil, // Bug #2 precondition
				},
			},
		}
		saved, err := libStore.SaveItem(itemDir, meta)
		if err != nil {
			t.Fatalf("SaveItem(%s): %v", mid, err)
		}
		return saved
	}

	// 1. Local 720p MP4 with VideoInfo==nil MUST be detected as upgradeable in EvaluateWorkPlan
	//    and downloaded/upgraded to 1080p during execution.
	const midUpgrade = "5099810000000001"
	local720 := seedMixedPostNilVideoInfo(midUpgrade, mp4720, 1280, 720)
	plan1080 := WorkDownloadPlan{
		Site:       site.Weibo,
		ItemKey:    local720.ItemKey,
		TargetID:   midUpgrade,
		Kind:       "dynamic",
		AuthorUID:  "100001",
		AuthorName: "合成博主",
		Title:      local720.Title,
		Desc:       local720.Desc,
		Transport:  transport,
		AssetIDs:   []string{"1034_" + midUpgrade},
		Pages: []PlannedNotePage{
			{
				Index:       1,
				Kind:        "video",
				MediaID:     "1034_" + midUpgrade,
				Width:       1920,
				Height:      1080,
				VideoWidth:  1920,
				VideoHeight: 1080,
				FPS:         30,
				Bitrate:     4000000,
				Gear:        "mp4_1080p",
				QualityName: "1080P",
				Codec:       "avc",
				ImageURLs:   []string{"https://wx1.sinaimg.cn/large/mix_cov.jpg"},
				VideoURLs:   []string{"https://f.video.weibocdn.com/vid_1080.mp4"},
			},
		},
	}
	evalUp := EvaluateWorkPlan(local720, plan1080, WorkEvalOptions{})
	if evalUp.Verdict != WorkVerdictSafeUpgrade {
		t.Fatalf("EvaluateWorkPlan(nil VideoInfo 720p -> 1080p) = %+v, want WorkVerdictSafeUpgrade", evalUp)
	}
	hits1080.Store(0)
	tkUp, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midUpgrade, Plan: &plan1080})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(upgrade): %v", err)
	}
	doneUp := waitForTaskTerminal(t, mgr, tkUp.TaskID, 10*time.Second)
	if doneUp.Status != "completed" {
		t.Fatalf("upgrade task status = %q err=%q", doneUp.Status, doneUp.ErrorMessage)
	}
	if hits1080.Load() == 0 {
		t.Fatal("expected 1080p video download when local VideoInfo==nil MP4 is 720p")
	}
	gotUp, ok, err := libStore.GetItem(local720.ItemKey)
	if err != nil || !ok || len(gotUp.NotePages) != 1 || gotUp.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem(upgraded): ok=%v err=%v pages=%+v", ok, err, gotUp.NotePages)
	}
	if gotUp.NotePages[0].VideoInfo.Width != 1920 || gotUp.NotePages[0].VideoInfo.Height != 1080 {
		t.Fatalf("upgraded NotePages[0].VideoInfo = %+v, want 1920x1080", gotUp.NotePages[0].VideoInfo)
	}

	// 2. Local 1080p MP4 with VideoInfo==nil reused against same-tier remote MUST NOT
	//    download again and MUST populate VideoInfo from disk probe (never copying fake remote specs).
	const midReuse = "5099810000000002"
	local1080 := seedMixedPostNilVideoInfo(midReuse, mp41080, 1920, 1080)
	planSameTier := WorkDownloadPlan{
		Site:       site.Weibo,
		ItemKey:    local1080.ItemKey,
		TargetID:   midReuse,
		Kind:       "dynamic",
		AuthorUID:  "100001",
		AuthorName: "合成博主",
		Title:      local1080.Title,
		Desc:       local1080.Desc,
		Transport:  transport,
		AssetIDs:   []string{"1034_" + midReuse},
		Pages: []PlannedNotePage{
			{
				Index:       1,
				Kind:        "video",
				MediaID:     "1034_" + midReuse,
				Width:       1920,
				Height:      1080,
				VideoWidth:  1920,
				VideoHeight: 1080,
				FPS:         30,
				Bitrate:     1000, // lower/equal so reuse triggers
				Gear:        "fake_remote_gear_should_not_copy",
				QualityName: "虚假远端档位",
				Codec:       "hevc",
				ImageURLs:   []string{"https://wx1.sinaimg.cn/large/mix_cov.jpg"},
				VideoURLs:   []string{"https://f.video.weibocdn.com/vid_1080.mp4"},
			},
		},
	}
	hits1080.Store(0)
	tkReuse, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midReuse, Plan: &planSameTier})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(reuse): %v", err)
	}
	doneReuse := waitForTaskTerminal(t, mgr, tkReuse.TaskID, 10*time.Second)
	if doneReuse.Status != "completed" {
		t.Fatalf("reuse task status = %q err=%q", doneReuse.Status, doneReuse.ErrorMessage)
	}
	if hits1080.Load() != 0 {
		t.Fatalf("expected 0 video downloads on same-tier reuse, got %d", hits1080.Load())
	}
	gotReuse, ok, err := libStore.GetItem(local1080.ItemKey)
	if err != nil || !ok || len(gotReuse.NotePages) != 1 || gotReuse.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem(reuse): ok=%v err=%v pages=%+v", ok, err, gotReuse.NotePages)
	}
	viReuse := gotReuse.NotePages[0].VideoInfo
	if viReuse.Width != 1920 || viReuse.Height != 1080 || viReuse.Gear == "fake_remote_gear_should_not_copy" || viReuse.QualityName == "虚假远端档位" || viReuse.Codec == "hevc" {
		t.Fatalf("reused nil-VideoInfo slot copied fake remote metadata instead of probing disk: %+v", viReuse)
	}

	// 3. Post-download non-downgrade guard protects local 1080p VideoInfo==nil MP4
	//    when inflated remote metadata claims 1440p but delivers a 720p MP4.
	const midGuard = "5099810000000003"
	localGuard := seedMixedPostNilVideoInfo(midGuard, mp41080, 1920, 1080)
	planInflated := WorkDownloadPlan{
		Site:       site.Weibo,
		ItemKey:    localGuard.ItemKey,
		TargetID:   midGuard,
		Kind:       "dynamic",
		AuthorUID:  "100001",
		AuthorName: "合成博主",
		Title:      localGuard.Title,
		Desc:       localGuard.Desc,
		Transport:  transport,
		AssetIDs:   []string{"1034_" + midGuard},
		Pages: []PlannedNotePage{
			{
				Index:       1,
				Kind:        "video",
				MediaID:     "1034_" + midGuard,
				Width:       2560,
				Height:      1440,
				VideoWidth:  2560,
				VideoHeight: 1440,
				FPS:         60,
				Bitrate:     8000000,
				Gear:        "mp4_1440p60",
				QualityName: "2K60",
				Codec:       "avc",
				ImageURLs:   []string{"https://wx1.sinaimg.cn/large/mix_cov.jpg"},
				VideoURLs:   []string{"https://f.video.weibocdn.com/vid_fake_1440_is_720.mp4"},
			},
		},
	}
	hitsFake720.Store(0)
	tkGuard, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midGuard, Plan: &planInflated})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(guard): %v", err)
	}
	doneGuard := waitForTaskTerminal(t, mgr, tkGuard.TaskID, 10*time.Second)
	if doneGuard.Status != "completed" {
		t.Fatalf("guard task status = %q err=%q", doneGuard.Status, doneGuard.ErrorMessage)
	}
	if hitsFake720.Load() == 0 {
		t.Fatal("expected inflated 1440p candidate to be probed via download")
	}
	gotGuard, ok, err := libStore.GetItem(localGuard.ItemKey)
	if err != nil || !ok || len(gotGuard.NotePages) != 1 || gotGuard.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem(guard): ok=%v err=%v", ok, err)
	}
	viGuard := gotGuard.NotePages[0].VideoInfo
	if viGuard.Width != 1920 || viGuard.Height != 1080 || viGuard.CheckedReason != library.WeiboCheckedReasonVerifiedCeiling {
		t.Fatalf("post-download guard failed to restore 1080p local file and record verified_ceiling: %+v", viGuard)
	}
}

func TestWeiboOriginalLabelDoesNotBypassProbingOrHDRFPSBitrateUpgrades(t *testing.T) {
	t.Parallel()

	// 1. originalVideoResolutionNeedsUpgrade must not permanently return false when localPixels==0 && remotePixels>0.
	if !originalVideoResolutionNeedsUpgrade(0, 0, "原画", "original", 1080, 1920, "1080P", "normal_1080_0") {
		t.Fatal("originalVideoResolutionNeedsUpgrade(0x0 -> 1080x1920) = false, want true")
	}
	if originalVideoResolutionNeedsUpgrade(1080, 1920, "原画", "original", 0, 0, "1080P", "normal_1080_0") {
		t.Fatal("originalVideoResolutionNeedsUpgrade(1080x1920 -> 0x0) = true, want false")
	}

	// 2. Weibo single video labeled "原画" / Gear="original" must STILL run HDR/FPS/bitrate upgrades
	//    and on-disk MP4 probing (shortcut is strictly scoped to site.Douyin).
	dir := t.TempDir()
	mp4720 := buildProgressiveMP4WithDims(t, 1280, 720)
	if err := os.WriteFile(filepath.Join(dir, "video.mp4"), mp4720, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(mp4720)
	localWeiboOrig := library.ItemMetadata{
		Site:    string(site.Weibo),
		Kind:    "dynamic",
		ItemDir: dir,
		Media:   []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4720)), SHA256: hex.EncodeToString(sum[:])}},
		DouyinVideo: &library.DouyinVideoInfo{
			File:        "video.mp4",
			Gear:        "original",
			QualityName: "原画",
			Width:       1920,
			Height:      1080,
			FPS:         30,
			Bitrate:     2000000,
		},
	}

	// Disk probe reveals true 720p vs remote 1080p even though manifest claimed 1080p "原画".
	planWeibo1080 := WorkDownloadPlan{
		Site:        site.Weibo,
		Kind:        "video",
		Width:       1920,
		Height:      1080,
		FPS:         30,
		Bitrate:     2000000,
		QualityName: "1080P",
		VideoGear:   "mp4_1080p",
	}
	if !planUpgradesSingleVideoEval(localWeiboOrig, planWeibo1080, true, false, time.Now().UTC()) {
		t.Fatal("Weibo video labeled 原画 must still probe disk MP4 and upgrade 720p disk file to 1080p")
	}

	// Same-resolution HDR, FPS, and bitrate upgrades on Weibo "原画" (manifest-only, no disk discrepancy).
	localWeiboNoDisk := localWeiboOrig
	localWeiboNoDisk.ItemDir = ""
	planWeiboHDR := planWeibo1080
	planWeiboHDR.DynamicRange = "HDR"
	if !planUpgradesSingleVideoEval(localWeiboNoDisk, planWeiboHDR, true, true, time.Now().UTC()) {
		t.Fatal("Weibo video labeled 原画 must upgrade SDR -> HDR")
	}
	planWeibo60 := planWeibo1080
	planWeibo60.FPS = 60
	if !planUpgradesSingleVideoEval(localWeiboNoDisk, planWeibo60, true, true, time.Now().UTC()) {
		t.Fatal("Weibo video labeled 原画 must upgrade 30fps -> 60fps")
	}
	planWeiboHiBR := planWeibo1080
	planWeiboHiBR.Bitrate = 5000000
	if !planUpgradesSingleVideoEval(localWeiboNoDisk, planWeiboHiBR, true, true, time.Now().UTC()) {
		t.Fatal("Weibo video labeled 原画 must upgrade 2Mbps -> 5Mbps")
	}

	// Same check on Weibo mixed-media notePageVideoNeedsUpgradeAt.
	if !notePageVideoNeedsUpgradeAt(site.Weibo, "", localWeiboNoDisk.DouyinVideo, PlannedNotePage{
		VideoWidth: 1920, VideoHeight: 1080, FPS: 60, Bitrate: 2000000, QualityName: "1080P60",
	}, true, time.Now().UTC()) {
		t.Fatal("Weibo mixed-media video labeled 原画 must upgrade 30fps -> 60fps")
	}

	// 3. Douyin "原画" retains the Douyin shortcut (equal-res 1080p original does not loop on nominal bit_rate[] FPS/bitrate).
	planDouyin1080 := planWeibo60
	planDouyin1080.Site = site.Douyin
	planDouyin1080.Bitrate = 5000000
	if planUpgradesSingleVideoEval(localWeiboNoDisk, planDouyin1080, true, true, time.Now().UTC()) {
		t.Fatal("Douyin genuine 1080p 原画 must still use originalVideoResolutionNeedsUpgrade and not loop on nominal FPS/bitrate")
	}
}

func TestWeiboPreDownloadHLSOnlyPartialTaskReportsSub100ProgressAndFileError(t *testing.T) {
	t.Parallel()

	coverJPG := makeWatermarkTestJPEG(t, 120, 80, color.RGBA{R: 30, G: 130, B: 170, A: 255})
	pageImgJPG := makeWatermarkTestJPEG(t, 120, 120, color.RGBA{R: 170, G: 90, B: 40, A: 255})
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/large/hls_cov.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(coverJPG)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(bytes.NewReader(coverJPG)),
			}, nil
		case "/large/mix_img.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(pageImgJPG)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(bytes.NewReader(pageImgJPG)),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
		}
	})

	mgr, _, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(http.RoundTripper) http.RoundTripper { return rt })
	mgr.SetBackoffScale(time.Millisecond)
	transport := site.WeiboMediaTransport("", false)

	// 1. Single-video pre-download HLS-only skip sets failed file row for video.mp4 and Progress < 1.0.
	const midSingle = "5099820000000001"
	planSingle := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midSingle,
		TargetID:     midSingle,
		Kind:         "hls_only",
		CanonicalURL: "https://weibo.com/1000000001/O00082001",
		AuthorUID:    "1000000001",
		AuthorName:   "合成主播",
		Title:        "单视频HLS仅分段流",
		CoverURLs:    []string{"https://wx1.sinaimg.cn/large/hls_cov.jpg"},
		Media:        transport,
	})
	tk1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midSingle, Plan: &planSingle})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(single hls): %v", err)
	}
	done1 := waitForTaskTerminal(t, mgr, tk1.TaskID, 10*time.Second)
	if done1.Status != "partial" {
		t.Fatalf("single HLS-only status = %q, want partial", done1.Status)
	}
	if done1.Progress >= 1.0 {
		t.Fatalf("single HLS-only partial task progress = %v, want < 1.0", done1.Progress)
	}
	foundSingleErr := false
	for _, f := range done1.Files {
		if f.Path == "video.mp4" && f.Status == "failed" && strings.Contains(f.Error, WeiboHLSOnlyMissingReason) {
			foundSingleErr = true
			break
		}
	}
	if !foundSingleErr {
		t.Fatalf("single HLS-only task missing failed video.mp4 file row: %+v", done1.Files)
	}

	// 2. Mixed-media pre-download HLS-only video page sets failed file row for images/02.mp4 and Progress < 1.0.
	const midMixed = "5099820000000002"
	planMixed := WorkDownloadPlan{
		Site:       site.Weibo,
		ItemKey:    "weibo:dynamic:" + midMixed,
		TargetID:   midMixed,
		Kind:       "dynamic",
		AuthorUID:  "100001",
		AuthorName: "合成博主",
		Title:      "混排HLS视频页",
		Desc:       "混排HLS视频页",
		Transport:  transport,
		Pages: []PlannedNotePage{
			{
				Index:     1,
				Kind:      "image",
				MediaID:   "pic_hls_mix_1",
				Width:     120,
				Height:    120,
				ImageURLs: []string{"https://wx1.sinaimg.cn/large/mix_img.jpg"},
			},
			{
				Index:     2,
				Kind:      "video",
				MediaID:   "1034_" + midMixed,
				HLSOnly:   true,
				ImageURLs: []string{"https://wx1.sinaimg.cn/large/hls_cov.jpg"},
			},
		},
	}
	tk2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midMixed, Plan: &planMixed})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(mixed hls): %v", err)
	}
	done2 := waitForTaskTerminal(t, mgr, tk2.TaskID, 10*time.Second)
	if done2.Status != "partial" {
		t.Fatalf("mixed HLS-only status = %q, want partial", done2.Status)
	}
	if done2.Progress >= 1.0 {
		t.Fatalf("mixed HLS-only partial task progress = %v, want < 1.0", done2.Progress)
	}
	foundMixedErr := false
	for _, f := range done2.Files {
		if f.Path == "images/02.mp4" && f.Status == "failed" && strings.Contains(f.Error, WeiboHLSOnlyMissingReason) {
			foundMixedErr = true
			break
		}
	}
	if !foundMixedErr {
		t.Fatalf("mixed HLS-only task missing failed images/02.mp4 file row: %+v", done2.Files)
	}
}
