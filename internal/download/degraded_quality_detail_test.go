package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func seedValidLocalFile(t *testing.T, dir, rel string, data []byte) (int64, string) {
	t.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		t.Fatalf("MkdirAll %s: %v", full, err)
	}
	if err := os.WriteFile(full, data, 0o600); err != nil {
		t.Fatalf("WriteFile %s: %v", full, err)
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:])
}

func TestDegradedQualityDetailsAllSitesAndDimensions(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vidBytes := buildDouyinMP4WithDims(t, 1080, 1920, false, 4096)
	vidSize, vidSHA := seedValidLocalFile(t, dir, "video.mp4", vidBytes)

	makeSingleLocal := func(siteID site.ID, dv library.DouyinVideoInfo) library.ItemMetadata {
		dv.File = "video.mp4"
		return library.ItemMetadata{
			Version:  1,
			Site:     string(siteID),
			Kind:     "video",
			Status:   "complete",
			ItemDir:  dir,
			Duration: 10,
			Media: []library.MediaFile{
				{Role: "video", Path: "video.mp4", Bytes: vidSize, SHA256: vidSHA, Width: dv.Width, Height: dv.Height, Duration: 10},
			},
			DouyinVideo: &dv,
		}
	}

	// 1. Douyin single video: resolution downgrade + original-tier loss.
	dy4KLocal := makeSingleLocal(site.Douyin, library.DouyinVideoInfo{
		MediaID: "v_dy_01", Gear: douyinOriginalGear, QualityName: douyinOriginalQuality,
		Width: 2160, Height: 3840, Bitrate: 24_000_000,
	})
	errDyRes := checkWorkPlanDegradedVsLocal(dy4KLocal, WorkDownloadPlan{
		Site: site.Douyin, Kind: "video", MediaID: "v_dy_01", DurationSec: 10,
		VideoGear: "normal_1080_0", QualityName: "1080P", Width: 1080, Height: 1920, Bitrate: 3_800_000,
		VideoURLs: []string{"https://v26-web.douyinvod.com/synth/1080.mp4"},
	})
	if !errors.Is(errDyRes, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for Douyin resolution drop, got %v", errDyRes)
	}
	for _, want := range []string{"分辨率低于本地", "原画 2160×3840（24 Mbps）", "1080P 1080×1920（3.8 Mbps）", "无原画流"} {
		if !strings.Contains(errDyRes.Error(), want) {
			t.Fatalf("Douyin resolution error missing %q: %s", want, errDyRes.Error())
		}
	}

	dy1080Local := makeSingleLocal(site.Douyin, library.DouyinVideoInfo{
		MediaID: "v_dy_02", Gear: douyinOriginalGear, QualityName: douyinOriginalQuality,
		Width: 1080, Height: 1920, Bitrate: 6_900_000,
	})
	errDyOrig := checkWorkPlanDegradedVsLocal(dy1080Local, WorkDownloadPlan{
		Site: site.Douyin, Kind: "video", MediaID: "v_dy_02", DurationSec: 10,
		VideoGear: "normal_1080_0", QualityName: "1080P", Width: 1080, Height: 1920, Bitrate: 3_500_000,
		VideoURLs: []string{"https://v26-web.douyinvod.com/synth/1080_no_orig.mp4"},
	})
	if !errors.Is(errDyOrig, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for Douyin missing OriginalURLs, got %v", errDyOrig)
	}
	for _, want := range []string{"原画档位缺失", "原画 1080×1920（6.9 Mbps）", "1080P 1080×1920（3.5 Mbps）（无原画流）"} {
		if !strings.Contains(errDyOrig.Error(), want) {
			t.Fatalf("Douyin original-loss error missing %q: %s", want, errDyOrig.Error())
		}
	}

	// 2. Weibo single video: resolution, dimensionless tier, HDR, FPS, bitrate.
	wbResReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		Width: 1920, Height: 1080, Bitrate: 4_500_000,
	}, 1280, 720, 30, 1_800_000, "720P", "720p", "")
	if !ok || wbResReason.Dimension != "分辨率" || !strings.Contains(wbResReason.LocalSpec, "1920×1080") || !strings.Contains(wbResReason.RemoteSpec, "1280×720") {
		t.Fatalf("unexpected Weibo resolution reason: ok=%v %+v", ok, wbResReason)
	}

	wbTierReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		QualityName: "1080P", Gear: "1080p",
	}, 0, 0, 0, 0, "720P", "720p", "")
	if !ok || wbTierReason.Dimension != "分辨率档位" || wbTierReason.LocalSpec != "1080P" || wbTierReason.RemoteSpec != "720P" {
		t.Fatalf("unexpected Weibo tier reason: ok=%v %+v", ok, wbTierReason)
	}

	wbDRReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		Width: 1920, Height: 1080, DynamicRange: "HDR10",
	}, 1920, 1080, 30, 3_000_000, "1080P", "1080p", "")
	if !ok || wbDRReason.Dimension != "动态范围" || wbDRReason.LocalSpec != "1920×1080 HDR10" || wbDRReason.RemoteSpec != "1920×1080 SDR" {
		t.Fatalf("unexpected Weibo HDR reason: ok=%v %+v", ok, wbDRReason)
	}

	wbFPSReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		Width: 1920, Height: 1080, FPS: 60,
	}, 1920, 1080, 30, 3_000_000, "1080P", "1080p", "")
	if !ok || wbFPSReason.Dimension != "帧率" || wbFPSReason.LocalSpec != "1920×1080 60fps" || wbFPSReason.RemoteSpec != "1920×1080 30fps" {
		t.Fatalf("unexpected Weibo FPS reason: ok=%v %+v", ok, wbFPSReason)
	}

	wbBRReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_500_000,
	}, 1920, 1080, 30, 2_000_000, "1080P", "1080p", "")
	if !ok || wbBRReason.Dimension != "码率" || wbBRReason.LocalSpec != "1920×1080 4.5 Mbps" || wbBRReason.RemoteSpec != "1920×1080 2 Mbps" {
		t.Fatalf("unexpected Weibo bitrate reason: ok=%v %+v", ok, wbBRReason)
	}
	if _, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000,
	}, 1920, 1080, 30, 3_850_000, "1080P", "1080p", ""); ok {
		t.Fatal("Weibo bitrate within 5% tolerance must not report downgrade")
	}

	// 3. X single video: HLS-only, resolution, and bitrate.
	xLocal := makeSingleLocal(site.X, library.DouyinVideoInfo{
		MediaID: "x_vid_01", Width: 1280, Height: 720, Bitrate: 2_200_000,
	})
	errXHLS := checkWorkPlanDegradedVsLocal(xLocal, WorkDownloadPlan{
		Site: site.X, Kind: "dynamic", MediaID: "x_vid_01", DurationSec: 10,
		HLSOnly: true, VideoURLs: []string{"https://video.twimg.com/synth/master.m3u8"},
	})
	if !errors.Is(errXHLS, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for X HLS-only, got %v", errXHLS)
	}
	for _, want := range []string{"传输格式降级", "MP4（1280×720）", "仅 HLS 分段流", "已保留本地 MP4"} {
		if !strings.Contains(errXHLS.Error(), want) {
			t.Fatalf("X HLS-only error missing %q: %s", want, errXHLS.Error())
		}
	}

	errXBitrate := checkWorkPlanDegradedVsLocal(xLocal, WorkDownloadPlan{
		Site: site.X, Kind: "dynamic", MediaID: "x_vid_01", DurationSec: 10,
		Width: 1280, Height: 720, Bitrate: 800_000,
		VideoURLs: []string{"https://video.twimg.com/synth/720_low.mp4"},
	})
	if !errors.Is(errXBitrate, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for X bitrate drop, got %v", errXBitrate)
	}
	for _, want := range []string{"码率低于本地", "1280×720 2.2 Mbps", "1280×720 800 kbps"} {
		if !strings.Contains(errXBitrate.Error(), want) {
			t.Fatalf("X bitrate error missing %q: %s", want, errXBitrate.Error())
		}
	}

	// 4. Bilibili part video/audio downgrade reasons.
	biliRes := bilibiliPartDowngradeReason(
		2,
		library.PartVideoInfo{Quality: 120, QualityName: "4K 超清", Width: 3840, Height: 2160},
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", Width: 1920, Height: 1080},
		library.PartAudioInfo{Quality: 30280}, 30280,
		&site.SelectedAudioStream{Quality: 30280},
		true, false,
	)
	biliResMsg := formatQualityDowngradesMessage([]qualityDowngradeReason{biliRes}, "旧文件已保留")
	for _, want := range []string{"分P 2 分辨率低于本地", "4K 超清 3840×2160", "1080P 高清 1920×1080"} {
		if !strings.Contains(biliResMsg, want) {
			t.Fatalf("Bilibili video resolution msg missing %q: %s", want, biliResMsg)
		}
	}

	biliDR := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 126, QualityName: "杜比视界", Width: 1920, Height: 1080},
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", Width: 1920, Height: 1080},
		library.PartAudioInfo{}, 0, nil, true, false,
	)
	if biliDR.Dimension != "动态范围" {
		t.Fatalf("Bilibili Dolby Vision -> SDR dimension = %q, want 动态范围", biliDR.Dimension)
	}

	biliAudio := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 80, QualityName: "1080P 高清", Width: 1920, Height: 1080},
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", Width: 1920, Height: 1080},
		library.PartAudioInfo{Quality: 30251}, 30280,
		&site.SelectedAudioStream{Quality: 30232},
		false, true,
	)
	biliAudioMsg := formatQualityDowngradesMessage([]qualityDowngradeReason{biliAudio}, "旧文件已保留")
	for _, want := range []string{"分P 1 音质低于本地", "Hi-Res 无损（最低要求 192K 高音质）", "132K 标准"} {
		if !strings.Contains(biliAudioMsg, want) {
			t.Fatalf("Bilibili audio msg missing %q: %s", want, biliAudioMsg)
		}
	}

	biliBoth := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 120, QualityName: "4K 超清", Width: 3840, Height: 2160},
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", Width: 1920, Height: 1080},
		library.PartAudioInfo{Quality: 30251}, 30251,
		nil,
		true, true,
	)
	biliBothMsg := formatQualityDowngradesMessage([]qualityDowngradeReason{biliBoth}, "旧文件已保留")
	for _, want := range []string{"分P 1 画质与音质低于本地", "4K 超清 3840×2160", "1080P 高清 1920×1080", "Hi-Res 无损", "无独立音轨"} {
		if !strings.Contains(biliBothMsg, want) {
			t.Fatalf("Bilibili combined msg missing %q: %s", want, biliBothMsg)
		}
	}

	// 5. Multi-slot summary & cap (>12 items).
	var many []qualityDowngradeReason
	for i := 1; i <= 15; i++ {
		many = append(many, qualityDowngradeReason{
			Slot:       fmt.Sprintf("第 %d 页实况视频", i),
			Dimension:  "分辨率",
			LocalSpec:  "原画 1080×1920",
			RemoteSpec: "720P 720×1280",
		})
	}
	manyMsg := formatQualityDowngradesMessage(many, "已保留本地原文件")
	summary, detailLines := TrimRemoteDegradedPrefix(wrapRemoteDegradedMsg(manyMsg).Error())
	if !strings.Contains(summary, "第 1 页实况视频等 15 项分辨率低于本地") {
		t.Fatalf("unexpected multi-slot summary: %s", summary)
	}
	if strings.Contains(summary, ErrRemoteDegradedRefused.Error()) {
		t.Fatalf("TrimRemoteDegradedPrefix did not strip boilerplate prefix: %s", summary)
	}
	if len(detailLines) != maxQualityDowngradeDetailLines+1 {
		t.Fatalf("detailLines count = %d, want %d (12 items + overflow tail): %v", len(detailLines), maxQualityDowngradeDetailLines+1, detailLines)
	}
	if detailLines[len(detailLines)-1] != "· … 另有 3 项低于本地" {
		t.Fatalf("unexpected overflow tail line: %q", detailLines[len(detailLines)-1])
	}

	// Bare sentinel remains intact when nothing follows it.
	bareSummary, bareDetails := TrimRemoteDegradedPrefix(ErrRemoteDegradedRefused.Error())
	if bareSummary != ErrRemoteDegradedRefused.Error() || len(bareDetails) != 0 {
		t.Fatalf("bare sentinel mismatch: summary=%q details=%v", bareSummary, bareDetails)
	}
}

func TestDouyinMultiPageSafeUpgradeReusesOriginalAndUpgradesPendingPage(t *testing.T) {
	t.Parallel()

	stillBytes := makeTestJPEGBytesForRetry(t, 1080, 1920, color.RGBA{R: 210, G: 180, B: 140, A: 255})
	origPage2MP4 := buildDouyinMP4WithDims(t, 1080, 1920, false, 72<<10)
	trans720MP4 := buildDouyinMP4WithDims(t, 720, 1280, false, 48<<10)
	origPage3MP4 := buildDouyinMP4WithDims(t, 1920, 1080, false, 96<<10)

	var page2OrigHits atomic.Int32
	var page2FallbackHits atomic.Int32
	var page3OrigHits atomic.Int32
	var page3Orig404 atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/img/still.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(stillBytes)
	})
	mux.HandleFunc("/orig/page2.mp4", func(w http.ResponseWriter, r *http.Request) {
		page2OrigHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "page2.mp4", time.Time{}, bytes.NewReader(origPage2MP4))
	})
	mux.HandleFunc("/cdn/page2_720.mp4", func(w http.ResponseWriter, r *http.Request) {
		page2FallbackHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "page2_720.mp4", time.Time{}, bytes.NewReader(trans720MP4))
	})
	mux.HandleFunc("/orig/page3.mp4", func(w http.ResponseWriter, r *http.Request) {
		page3OrigHits.Add(1)
		if page3Orig404.Load() {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "page3.mp4", time.Time{}, bytes.NewReader(origPage3MP4))
	})
	mux.HandleFunc("/cdn/page3_720.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "page3_720.mp4", time.Time{}, bytes.NewReader(trans720MP4))
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_SAFE_MULTI01"
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)

	seedMultiPageItem := func(awemeID string) (library.ItemMetadata, string) {
		itemDir := filepath.Join(libStore.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)
		img1Sz, img1SHA := seedValidLocalFile(t, itemDir, "images/01.jpg", stillBytes)
		img2Sz, img2SHA := seedValidLocalFile(t, itemDir, "images/02.jpg", stillBytes)
		mot2Sz, mot2SHA := seedValidLocalFile(t, itemDir, "images/02_live.mp4", origPage2MP4)
		img3Sz, img3SHA := seedValidLocalFile(t, itemDir, "images/03.jpg", stillBytes)
		mot3Sz, mot3SHA := seedValidLocalFile(t, itemDir, "images/03_live.mp4", trans720MP4)

		meta := library.ItemMetadata{
			Version:              1,
			ID:                   "dynamic:" + awemeID,
			RawID:                awemeID,
			Site:                 "douyin",
			Kind:                 "dynamic",
			Status:               "complete",
			Title:                "合成多页实况作品",
			Desc:                 "合成多页实况作品",
			Text:                 "合成多页实况作品",
			DynamicType:          "draw",
			TypeLabel:            "图文",
			URL:                  "https://www.douyin.com/note/" + awemeID,
			PubTs:                1764000000,
			CacheStandardVersion: library.DouyinCacheStandardVersion,
			Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
			AssetIDs:             []string{"img_01", "img_02:vid_02", "img_03:vid_03"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: img1Sz, SHA256: img1SHA, Width: 1080, Height: 1920},
				{Role: "image", Path: "images/02.jpg", Bytes: img2Sz, SHA256: img2SHA, Width: 1080, Height: 1920, Motion: "images/02_live.mp4"},
				{Role: "motion", Path: "images/02_live.mp4", Bytes: mot2Sz, SHA256: mot2SHA, Width: 1080, Height: 1920, Duration: 2},
				{Role: "image", Path: "images/03.jpg", Bytes: img3Sz, SHA256: img3SHA, Width: 1080, Height: 1920, Motion: "images/03_live.mp4"},
				{Role: "motion", Path: "images/03_live.mp4", Bytes: mot3Sz, SHA256: mot3SHA, Width: 720, Height: 1280, Duration: 2},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "img_01", Image: "images/01.jpg", Width: 1080, Height: 1920},
				{
					Index: 2, Kind: "motion", MediaID: "img_02:vid_02", Image: "images/02.jpg", Motion: "images/02_live.mp4",
					Width: 1080, Height: 1920, Duration: 2,
					VideoInfo: &library.DouyinVideoInfo{
						MediaID: "img_02:vid_02", File: "images/02_live.mp4",
						Gear: douyinOriginalGear, QualityName: douyinOriginalQuality,
						Codec: "hevc", Width: 1080, Height: 1920, Bitrate: 6_800_000,
					},
				},
				{
					Index: 3, Kind: "motion", MediaID: "img_03:vid_03", Image: "images/03.jpg", Motion: "images/03_live.mp4",
					Width: 1080, Height: 1920, Duration: 2,
					VideoInfo: &library.DouyinVideoInfo{
						MediaID: "img_03:vid_03", File: "images/03_live.mp4",
						Gear: "normal_720_0", QualityName: "720P",
						Codec: "avc", Width: 720, Height: 1280, FPS: 30, Bitrate: 1_200_000,
					},
				},
			},
			DirectCached: true,
		}
		saved, err := libStore.SaveItem(itemDir, meta)
		if err != nil {
			t.Fatalf("SaveItem %s: %v", awemeID, err)
		}
		return saved, mot2SHA
	}

	buildPlan := func(awemeID string) WorkDownloadPlan {
		return WorkDownloadPlan{
			Site:         site.Douyin,
			Kind:         "dynamic",
			TargetID:     awemeID,
			Title:        "合成多页实况作品",
			Desc:         "合成多页实况作品",
			CanonicalURL: "https://www.douyin.com/note/" + awemeID,
			PubTs:        1764000000,
			AuthorUID:    secUID,
			AuthorName:   "合成作者",
			AssetIDs:     []string{"img_01", "img_02:vid_02", "img_03:vid_03"},
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "img_01", Width: 1080, Height: 1920, ImageURLs: []string{srv.URL + "/img/still.jpg"}},
				{
					Index: 2, Kind: "live_photo", MediaID: "img_02:vid_02", Width: 1080, Height: 1920,
					VideoWidth: 720, VideoHeight: 1280, DurationSec: 2,
					ImageURLs:    []string{srv.URL + "/img/still.jpg"},
					OriginalURLs: []string{srv.URL + "/orig/page2.mp4"},
					VideoURLs:    []string{srv.URL + "/cdn/page2_720.mp4"},
					Gear:         "normal_720_0", QualityName: "720P", Codec: "avc", FPS: 30, Bitrate: 1_200_000,
				},
				{
					Index: 3, Kind: "live_photo", MediaID: "img_03:vid_03", Width: 1080, Height: 1920,
					VideoWidth: 720, VideoHeight: 1280, DurationSec: 2,
					ImageURLs:    []string{srv.URL + "/img/still.jpg"},
					OriginalURLs: []string{srv.URL + "/orig/page3.mp4"},
					VideoURLs:    []string{srv.URL + "/cdn/page3_720.mp4"},
					Gear:         "normal_720_0", QualityName: "720P", Codec: "avc", FPS: 30, Bitrate: 1_200_000,
				},
			},
			Transport: transport,
		}
	}

	// Subtest A: Safe queue upgrade upgrades Page 3 to original while reusing Page 2 untouched (0 fetches for Page 2).
	idA := "7690000000000000001"
	_, page2OrigSHA := seedMultiPageItem(idA)
	planA := buildPlan(idA)
	tkA, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idA, Source: "queue", Plan: &planA})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork A: %v", err)
	}
	waitForTaskStatus(t, mgr, tkA.TaskID, "completed", 8*time.Second)
	if page2OrigHits.Load() != 0 || page2FallbackHits.Load() != 0 {
		t.Fatalf("expected Page 2 original reused with 0 fetches, got orig=%d fallback=%d", page2OrigHits.Load(), page2FallbackHits.Load())
	}
	if page3OrigHits.Load() == 0 {
		t.Fatal("expected Page 3 OriginalURLs to be fetched")
	}
	gotA, ok, err := libStore.GetItem("douyin:dynamic:" + idA)
	if err != nil || !ok || len(gotA.NotePages) != 3 {
		t.Fatalf("GetItem A: ok=%v err=%v", ok, err)
	}
	if gotA.NotePages[1].VideoInfo == nil || gotA.NotePages[1].VideoInfo.Gear != douyinOriginalGear ||
		gotA.NotePages[1].VideoInfo.Width != 1080 || gotA.NotePages[1].VideoInfo.Height != 1920 {
		t.Fatalf("Page 2 original metadata not preserved: %+v", gotA.NotePages[1].VideoInfo)
	}
	if mf2, ok := findMediaFileByPath(gotA.Media, "images/02_live.mp4"); !ok || mf2.SHA256 != page2OrigSHA {
		t.Fatalf("Page 2 original file SHA changed or missing: %+v", mf2)
	}
	if gotA.NotePages[2].VideoInfo == nil || gotA.NotePages[2].VideoInfo.Gear != douyinOriginalGear ||
		gotA.NotePages[2].VideoInfo.Width != 1920 || gotA.NotePages[2].VideoInfo.Height != 1080 {
		t.Fatalf("expected Page 3 upgraded to original 1920x1080, got %+v", gotA.NotePages[2].VideoInfo)
	}

	// Subtest B: Now all pages are original (nothing left to upgrade); safe re-cache with lower transcoded plan MUST fail with ErrRemoteDegradedRefused and list both downgraded pages!
	planAllOrig := buildPlan(idA)
	tkDone, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idA, Source: "manual", Plan: &planAllOrig})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork all-orig: %v", err)
	}
	waitErr := mgr.WaitTasks(context.Background(), tkDone.TaskID)
	if !errors.Is(waitErr, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused when no page needs upgrade, got %v", waitErr)
	}
	doneTask, _, _ := mgr.GetTask(tkDone.TaskID)
	if doneTask.ErrorKind != "degraded" {
		t.Fatalf("expected degraded ErrorKind, got %q (%s)", doneTask.ErrorKind, doneTask.ErrorMessage)
	}
	for _, want := range []string{"第 2 页实况视频等 2 项分辨率低于本地", "原画 1080×1920", "720P 720×1280", "· 第 2 页实况视频（分辨率）", "· 第 3 页实况视频（分辨率）"} {
		if !strings.Contains(doneTask.ErrorMessage, want) {
			t.Fatalf("multi-page degraded ErrorMessage missing %q:\n%s", want, doneTask.ErrorMessage)
		}
	}

	// Subtest C: Safe queue upgrade when Page 3 OriginalURLs returns 404 still succeeds, preserves Page 2, and stamps retry tracking on Page 3 so recheck converges!
	idC := "7690000000000000002"
	seedMultiPageItem(idC)
	page3Orig404.Store(true)
	planC := buildPlan(idC)
	tkC, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idC, Source: "queue", Plan: &planC})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork C: %v", err)
	}
	waitForTaskStatus(t, mgr, tkC.TaskID, "completed", 8*time.Second)
	gotC, ok, err := libStore.GetItem("douyin:dynamic:" + idC)
	if err != nil || !ok || len(gotC.NotePages) != 3 || gotC.NotePages[2].VideoInfo == nil {
		t.Fatalf("GetItem C: ok=%v err=%v", ok, err)
	}
	vi3 := gotC.NotePages[2].VideoInfo
	if vi3.OriginalState != "unavailable" || vi3.OriginalStateReason != library.DouyinOriginalReasonHTTP404 || vi3.OriginalStateAt == "" || vi3.OriginalRetryCount != 1 {
		t.Fatalf("expected Page 3 unavailable retry tracking stamped, got %+v", vi3)
	}
	if library.DouyinOriginalShouldRetry(vi3, mgr.nowUTC()) {
		t.Fatalf("expected DouyinOriginalShouldRetry false immediately after stamping, got true for %+v", vi3)
	}

	// Subtest D: Manual ForceOverwrite MUST still refuse with concrete Page 2 diff even though Page 3 is pending upgrade!
	idD := "7690000000000000003"
	seedMultiPageItem(idD)
	page3Orig404.Store(false)
	planD := buildPlan(idD)
	planD.ForceOverwrite = true
	tkD, err := mgr.EnqueueDouyinWork(WithForceOverwrite(context.Background()), DouyinWorkEnqueueRequest{AwemeID: idD, Source: "manual", Plan: &planD})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork D: %v", err)
	}
	waitErrD := mgr.WaitTasks(context.Background(), tkD.TaskID)
	if !errors.Is(waitErrD, ErrRemoteDegradedRefused) {
		t.Fatalf("ForceOverwrite must still refuse when Page 2 would be downgraded, got %v", waitErrD)
	}
	if !strings.Contains(waitErrD.Error(), "第 2 页实况视频分辨率低于本地") || !strings.Contains(waitErrD.Error(), "原画 1080×1920") {
		t.Fatalf("ForceOverwrite degraded error missing concrete Page 2 diff: %v", waitErrD)
	}

	// Subtest E: If Page 2 genuinely LOST OriginalURLs (OriginalURLs=nil), even safe queue upgrade MUST still refuse!
	idE := "7690000000000000004"
	seedMultiPageItem(idE)
	planE := buildPlan(idE)
	planE.Pages[1].OriginalURLs = nil
	tkE, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idE, Source: "queue", Plan: &planE})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork E: %v", err)
	}
	waitErrE := mgr.WaitTasks(context.Background(), tkE.TaskID)
	if !errors.Is(waitErrE, ErrRemoteDegradedRefused) {
		t.Fatalf("safe upgrade MUST still refuse when Page 2 genuinely lost OriginalURLs, got %v", waitErrE)
	}
	if !strings.Contains(waitErrE.Error(), "无原画流") || !strings.Contains(waitErrE.Error(), "第 2 页实况视频") {
		t.Fatalf("lost-OriginalURLs error missing concrete Page 2 / 无原画流 diff: %v", waitErrE)
	}
}
