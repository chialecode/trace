package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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

	// 1. Douyin single video: resolution downgrade + original-tier loss, plus full local/remote params.
	dy4KLocal := makeSingleLocal(site.Douyin, library.DouyinVideoInfo{
		MediaID: "v_dy_01", Gear: douyinOriginalGear, QualityName: douyinOriginalQuality,
		Codec: "hevc", DynamicRange: "HDR", Width: 2160, Height: 3840, FPS: 60, Bitrate: 24_000_000,
	})
	errDyRes := checkWorkPlanDegradedVsLocal(dy4KLocal, WorkDownloadPlan{
		Site: site.Douyin, Kind: "video", MediaID: "v_dy_01", DurationSec: 10,
		VideoGear: "normal_1080_0", QualityName: "1080P", Codec: "avc",
		Width: 1080, Height: 1920, FPS: 30, Bitrate: 3_800_000, ExpectedSize: 5 << 20,
		VideoURLs: []string{"https://v26-web.douyinvod.com/synth/1080.mp4"},
	})
	if !errors.Is(errDyRes, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for Douyin resolution drop, got %v", errDyRes)
	}
	for _, want := range []string{
		"分辨率低于本地", "原画 2160×3840（24 Mbps）", "1080P 1080×1920（3.8 Mbps）", "无原画流",
		"[更低] 分辨率：本地 2160×3840 → 源站 1080×1920",
		"[更低] 原画流：本地 有 → 源站 无",
		"[更低] 档位：本地 原画 → 源站 1080P",
		"[更低] 动态范围：本地 HDR → 源站 SDR",
		"[更低] 帧率：本地 60fps → 源站 30fps",
		"[更低] 码率：本地 24 Mbps → 源站 3.8 Mbps",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"[不同] 文件大小：本地 ", "→ 源站 预计 5 MB",
	} {
		if !strings.Contains(errDyRes.Error(), want) {
			t.Fatalf("Douyin resolution error missing %q: %s", want, errDyRes.Error())
		}
	}
	// Triggering dimension (分辨率) must be at index 0 of diff lines even when 原画流 also dropped.
	_, dyResLines := TrimRemoteDegradedPrefix(errDyRes.Error())
	if len(dyResLines) == 0 || dyResLines[0] != "[更低] 分辨率：本地 2160×3840 → 源站 1080×1920" {
		t.Fatalf("Douyin resolution diffLines[0] = %v, want triggering 分辨率 first", dyResLines)
	}

	// Douyin single-sided bitrate + MediaFile.Width/Height fallback when dv.Width==0 + OriginalURLs present.
	dyFallbackLocal := makeSingleLocal(site.Douyin, library.DouyinVideoInfo{
		MediaID: "v_dy_fb", Gear: douyinOriginalGear, QualityName: douyinOriginalQuality,
		Codec: "hevc", Width: 0, Height: 0, Bitrate: 12_000_000,
	})
	dyFallbackLocal.Media[0].Width = 2160
	dyFallbackLocal.Media[0].Height = 3840
	errDyFallback := checkWorkPlanDegradedVsLocal(dyFallbackLocal, WorkDownloadPlan{
		Site: site.Douyin, Kind: "video", MediaID: "v_dy_fb", DurationSec: 10,
		VideoGear: "normal_1080_0", QualityName: "1080P", Codec: "avc",
		Width: 1080, Height: 1920, Bitrate: 0,
		OriginalURLs: []string{"https://v26-web.douyinvod.com/synth/orig.mp4"},
		VideoURLs:    []string{"https://v26-web.douyinvod.com/synth/1080.mp4"},
	})
	if !errors.Is(errDyFallback, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for Douyin fallback dims drop, got %v", errDyFallback)
	}
	for _, want := range []string{
		"[更低] 分辨率：本地 2160×3840 → 源站 1080×1920",
		"[更低] 档位：本地 原画 → 源站 1080P",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"相同参数：原画流 有",
		"补充参数：本地 码率 12 Mbps",
	} {
		if !strings.Contains(errDyFallback.Error(), want) {
			t.Fatalf("Douyin fallback/one-sided bitrate error missing %q: %s", want, errDyFallback.Error())
		}
	}

	dy1080Local := makeSingleLocal(site.Douyin, library.DouyinVideoInfo{
		MediaID: "v_dy_02", Gear: douyinOriginalGear, QualityName: douyinOriginalQuality,
		Codec: "hevc", Width: 1080, Height: 1920, Bitrate: 6_900_000,
	})
	errDyOrig := checkWorkPlanDegradedVsLocal(dy1080Local, WorkDownloadPlan{
		Site: site.Douyin, Kind: "video", MediaID: "v_dy_02", DurationSec: 10,
		VideoGear: "normal_1080_0", QualityName: "1080P", Codec: "avc", Width: 1080, Height: 1920, FPS: 30, Bitrate: 3_500_000,
		VideoURLs: []string{"https://v26-web.douyinvod.com/synth/1080_no_orig.mp4"},
	})
	if !errors.Is(errDyOrig, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for Douyin missing OriginalURLs, got %v", errDyOrig)
	}
	for _, want := range []string{
		"原画档位缺失", "原画 1080×1920（6.9 Mbps）", "1080P 1080×1920（3.5 Mbps）（无原画流）",
		"[更低] 原画流：本地 有 → 源站 无",
		"[更低] 档位：本地 原画 → 源站 1080P",
		"[更低] 码率：本地 6.9 Mbps → 源站 3.5 Mbps",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"相同参数：分辨率 1080×1920",
		"补充参数：源站 帧率 30fps",
	} {
		if !strings.Contains(errDyOrig.Error(), want) {
			t.Fatalf("Douyin original-loss error missing %q: %s", want, errDyOrig.Error())
		}
	}
	_, dyOrigLines := TrimRemoteDegradedPrefix(errDyOrig.Error())
	if len(dyOrigLines) == 0 || dyOrigLines[0] != "[更低] 原画流：本地 有 → 源站 无" {
		t.Fatalf("Douyin original-loss diffLines[0] = %v, want 原画流 first", dyOrigLines)
	}

	// 2. Weibo single video: resolution, dimensionless tier, HDR, FPS, bitrate, [更高] secondary dim, and 5% non-triggering tolerance.
	wbResReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		QualityName: "1080P", Gear: "1080p", Codec: "hevc", Width: 1920, Height: 1080, FPS: 60, Bitrate: 4_500_000,
	}, 12<<20, 1280, 720, 30, 1_800_000, "720P", "720p", "avc", "", 4<<20)
	if !ok || wbResReason.Dimension != "分辨率" || !strings.Contains(wbResReason.LocalSpec, "1920×1080") || !strings.Contains(wbResReason.RemoteSpec, "1280×720") {
		t.Fatalf("unexpected Weibo resolution reason: ok=%v %+v", ok, wbResReason)
	}
	wbResMsg := formatQualityDowngradesMessage([]qualityDowngradeReason{wbResReason}, "已保留本地原文件")
	for _, want := range []string{
		"[更低] 分辨率：本地 1920×1080 → 源站 1280×720",
		"[更低] 档位：本地 1080P → 源站 720P",
		"[更低] 帧率：本地 60fps → 源站 30fps",
		"[更低] 码率：本地 4.5 Mbps → 源站 1.8 Mbps",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"[不同] 文件大小：本地 12 MB → 源站 预计 4 MB",
	} {
		if !strings.Contains(wbResMsg, want) {
			t.Fatalf("Weibo resolution msg missing %q: %s", want, wbResMsg)
		}
	}

	// Weibo secondary [更高] FPS (local 4K 30fps vs remote 1080P 60fps) + 5% non-triggering bitrate tolerance (4.0 Mbps vs 3.85 Mbps -> [不同], not [更低]).
	wbHigherFPS, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		QualityName: "4K", Gear: "4k", Codec: "hevc", Width: 3840, Height: 2160, FPS: 30, Bitrate: 4_000_000,
	}, 0, 1920, 1080, 60, 3_850_000, "1080P 60帧", "1080p60", "hevc", "", 0)
	if !ok || wbHigherFPS.Dimension != "分辨率" {
		t.Fatalf("unexpected Weibo higher-FPS reason: ok=%v %+v", ok, wbHigherFPS)
	}
	wbHigherMsg := formatQualityDowngradesMessage([]qualityDowngradeReason{wbHigherFPS}, "已保留本地原文件")
	for _, want := range []string{
		"[更低] 分辨率：本地 3840×2160 → 源站 1920×1080",
		"[更低] 档位：本地 4K → 源站 1080P 60帧",
		"[不同] 码率：本地 4 Mbps → 源站 3.9 Mbps",
		"[更高] 帧率：本地 30fps → 源站 60fps",
		"相同参数：编码 HEVC/H.265",
	} {
		if !strings.Contains(wbHigherMsg, want) {
			t.Fatalf("Weibo higher-FPS / 5%% tolerance msg missing %q:\n%s", want, wbHigherMsg)
		}
	}
	if strings.Contains(wbHigherMsg, "[更低] 码率") {
		t.Fatalf("Weibo non-triggering bitrate within 5%% tolerance must NOT be labeled [更低]:\n%s", wbHigherMsg)
	}

	wbTierReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		QualityName: "1080P", Gear: "1080p", Codec: "hevc", FPS: 60, Bitrate: 5_000_000,
	}, 10<<20, 0, 0, 30, 2_000_000, "720P", "720p", "avc", "", 0)
	if !ok || wbTierReason.Dimension != "分辨率档位" || wbTierReason.LocalSpec != "1080P" || wbTierReason.RemoteSpec != "720P" {
		t.Fatalf("unexpected Weibo tier reason: ok=%v %+v", ok, wbTierReason)
	}
	if len(wbTierReason.DiffLines) == 0 || wbTierReason.DiffLines[0] != "[更低] 分辨率档位：本地 1080P → 源站 720P" {
		t.Fatalf("Weibo tier diffLines[0] = %v, want 分辨率档位 first", wbTierReason.DiffLines)
	}
	wbTierMsg := strings.Join(wbTierReason.DiffLines, "\n")
	for _, want := range []string{
		"[更低] 帧率：本地 60fps → 源站 30fps",
		"[更低] 码率：本地 5 Mbps → 源站 2 Mbps",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"补充参数：本地 文件大小 10 MB",
	} {
		if !strings.Contains(wbTierMsg, want) {
			t.Fatalf("Weibo tier diffLines missing %q:\n%s", want, wbTierMsg)
		}
	}

	wbDRReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		QualityName: "1080P HDR", Width: 1920, Height: 1080, Codec: "hevc", FPS: 60, Bitrate: 6_000_000, DynamicRange: "HDR10",
	}, 0, 1920, 1080, 30, 3_000_000, "1080P", "1080p", "avc", "", 0)
	if !ok || wbDRReason.Dimension != "动态范围" || wbDRReason.LocalSpec != "1920×1080 HDR10" || wbDRReason.RemoteSpec != "1920×1080 SDR" {
		t.Fatalf("unexpected Weibo HDR reason: ok=%v %+v", ok, wbDRReason)
	}
	if len(wbDRReason.DiffLines) == 0 || wbDRReason.DiffLines[0] != "[更低] 动态范围：本地 HDR10 → 源站 SDR" {
		t.Fatalf("Weibo HDR diffLines[0] = %v, want 动态范围 first", wbDRReason.DiffLines)
	}
	wbDRJoined := strings.Join(wbDRReason.DiffLines, "\n")
	for _, want := range []string{
		"[更低] 帧率：本地 60fps → 源站 30fps",
		"[更低] 码率：本地 6 Mbps → 源站 3 Mbps",
		"[不同] 档位：本地 1080P HDR → 源站 1080P",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"相同参数：分辨率 1920×1080",
	} {
		if !strings.Contains(wbDRJoined, want) {
			t.Fatalf("Weibo HDR diffLines missing %q:\n%s", want, wbDRJoined)
		}
	}

	wbFPSReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		QualityName: "1080P 60帧", Width: 1920, Height: 1080, Codec: "hevc", FPS: 60, Bitrate: 5_200_000,
	}, 0, 1920, 1080, 30, 3_000_000, "1080P", "1080p", "avc", "", 0)
	if !ok || wbFPSReason.Dimension != "帧率" || wbFPSReason.LocalSpec != "1920×1080 60fps" || wbFPSReason.RemoteSpec != "1920×1080 30fps" {
		t.Fatalf("unexpected Weibo FPS reason: ok=%v %+v", ok, wbFPSReason)
	}
	if len(wbFPSReason.DiffLines) == 0 || wbFPSReason.DiffLines[0] != "[更低] 帧率：本地 60fps → 源站 30fps" {
		t.Fatalf("Weibo FPS diffLines[0] = %v, want 帧率 first", wbFPSReason.DiffLines)
	}
	wbFPSJoined := strings.Join(wbFPSReason.DiffLines, "\n")
	for _, want := range []string{
		"[更低] 码率：本地 5.2 Mbps → 源站 3 Mbps",
		"[不同] 档位：本地 1080P 60帧 → 源站 1080P",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"相同参数：分辨率 1920×1080",
	} {
		if !strings.Contains(wbFPSJoined, want) {
			t.Fatalf("Weibo FPS diffLines missing %q:\n%s", want, wbFPSJoined)
		}
	}

	wbBRReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		Width: 1920, Height: 1080, Codec: "avc", FPS: 30, Bitrate: 4_500_000,
	}, 0, 1920, 1080, 30, 2_000_000, "1080P", "1080p", "avc", "", 0)
	if !ok || wbBRReason.Dimension != "码率" || wbBRReason.LocalSpec != "1920×1080 4.5 Mbps" || wbBRReason.RemoteSpec != "1920×1080 2 Mbps" {
		t.Fatalf("unexpected Weibo bitrate reason: ok=%v %+v", ok, wbBRReason)
	}
	if len(wbBRReason.DiffLines) != 2 ||
		wbBRReason.DiffLines[0] != "[更低] 码率：本地 4.5 Mbps → 源站 2 Mbps" ||
		wbBRReason.DiffLines[1] != "相同参数：分辨率 1920×1080 · 档位 1080P · 编码 AVC/H.264 · 帧率 30fps" {
		t.Fatalf("unexpected Weibo bitrate diffLines: %v", wbBRReason.DiffLines)
	}
	if _, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		Width: 1920, Height: 1080, FPS: 30, Bitrate: 4_000_000,
	}, 0, 1920, 1080, 30, 3_850_000, "1080P", "1080p", "avc", "", 0); ok {
		t.Fatal("Weibo bitrate within 5% tolerance must not report downgrade")
	}

	// 3. X single video: HLS-only, resolution, and bitrate (collapsing 5 identical fields cleanly).
	xLocal := makeSingleLocal(site.X, library.DouyinVideoInfo{
		MediaID: "x_vid_01", QualityName: "720P", Codec: "avc", Width: 1280, Height: 720, FPS: 30, Bitrate: 2_200_000,
	})
	errXHLS := checkWorkPlanDegradedVsLocal(xLocal, WorkDownloadPlan{
		Site: site.X, Kind: "dynamic", MediaID: "x_vid_01", DurationSec: 10, Width: 1280, Height: 720,
		HLSOnly: true, VideoURLs: []string{"https://video.twimg.com/synth/master.m3u8"},
	})
	if !errors.Is(errXHLS, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for X HLS-only, got %v", errXHLS)
	}
	for _, want := range []string{
		"传输格式降级", "MP4（1280×720）", "仅 HLS 分段流", "已保留本地 MP4",
		"[更低] 传输格式：本地 MP4 → 源站 仅 HLS 分段流",
		"相同参数：分辨率 1280×720 · 时长 10s",
		"补充参数：本地 档位 720P · 本地 编码 AVC/H.264 · 本地 帧率 30fps · 本地 码率 2.2 Mbps",
	} {
		if !strings.Contains(errXHLS.Error(), want) {
			t.Fatalf("X HLS-only error missing %q: %s", want, errXHLS.Error())
		}
	}

	errXBitrate := checkWorkPlanDegradedVsLocal(xLocal, WorkDownloadPlan{
		Site: site.X, Kind: "dynamic", MediaID: "x_vid_01", DurationSec: 10,
		QualityName: "720P", Codec: "avc", Width: 1280, Height: 720, FPS: 30, Bitrate: 800_000,
		VideoURLs: []string{"https://video.twimg.com/synth/720_low.mp4"},
	})
	if !errors.Is(errXBitrate, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for X bitrate drop, got %v", errXBitrate)
	}
	_, xBRLines := TrimRemoteDegradedPrefix(errXBitrate.Error())
	if len(xBRLines) < 2 ||
		xBRLines[0] != "[更低] 码率：本地 2.2 Mbps → 源站 800 kbps" ||
		xBRLines[1] != "相同参数：传输格式 MP4 · 分辨率 1280×720 · 档位 720P · 编码 AVC/H.264 · 帧率 30fps" {
		t.Fatalf("X bitrate drop should collapse 5 identical fields into 相同参数; got: %v", xBRLines)
	}

	// 4. Bilibili part video/audio downgrade reasons with equal-audio-tier normalization & [更高] audio.
	biliRes := bilibiliPartDowngradeReason(
		2,
		library.PartVideoInfo{Quality: 120, QualityName: "4K 超清", CodecID: 12, Codecs: "hev1.1.6.L150.90", Width: 3840, Height: 2160, FrameRate: "60.000", Bitrate: 14_500_000},
		library.PartAudioInfo{Quality: 30280, Name: "192K 高音质"},
		128<<20,
		"dash",
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", CodecID: 7, CodecName: "avc", Codecs: "avc1.640032", Width: 1920, Height: 1080, FrameRate: "30.000", Bandwidth: 2_400_000},
		30280,
		&site.SelectedAudioStream{Quality: 30280, Name: "192K 高音质", Codecs: "mp4a.40.2", Bandwidth: 192_000},
		true, false,
	)
	biliResMsg := formatQualityDowngradesMessage([]qualityDowngradeReason{biliRes}, "旧文件已保留")
	for _, want := range []string{
		"分P 2 分辨率低于本地", "4K 超清 3840×2160", "1080P 高清 1920×1080",
		"[更低] 分辨率：本地 3840×2160 → 源站 1920×1080",
		"[更低] 画质档位：本地 4K 超清 → 源站 1080P 高清",
		"[更低] 帧率：本地 60fps → 源站 30fps",
		"[更低] 码率：本地 14.5 Mbps → 源站 2.4 Mbps",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"相同参数：动态范围 SDR · 音质 192K 高音质",
		"补充参数：源站 传输格式 DASH · 本地 文件大小 128 MB",
	} {
		if !strings.Contains(biliResMsg, want) {
			t.Fatalf("Bilibili video resolution msg missing %q:\n%s", want, biliResMsg)
		}
	}
	if strings.Contains(biliResMsg, "[不同] 音质") || strings.Contains(biliResMsg, "[更低] 音质") {
		t.Fatalf("Bilibili equal-audio-tier 30280 must land in 相同参数, not diffed:\n%s", biliResMsg)
	}

	biliDR := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 126, QualityName: "杜比视界", CodecID: 12, Width: 1920, Height: 1080, FrameRate: "60"},
		library.PartAudioInfo{}, 0,
		"dash",
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", CodecID: 7, Width: 1920, Height: 1080, FrameRate: "30"},
		0, nil, true, false,
	)
	if biliDR.Dimension != "动态范围" {
		t.Fatalf("Bilibili Dolby Vision -> SDR dimension = %q, want 动态范围", biliDR.Dimension)
	}
	if len(biliDR.DiffLines) == 0 || biliDR.DiffLines[0] != "[更低] 动态范围：本地 杜比视界 → 源站 SDR" {
		t.Fatalf("Bilibili DR diffLines[0] = %v, want 动态范围 first", biliDR.DiffLines)
	}
	if strings.Contains(biliDR.LocalDetail, "杜比视界 · 杜比视界") || !strings.Contains(biliDR.RemoteDetail, "SDR") {
		t.Fatalf("unexpected Bilibili DR detail: local=%q remote=%q", biliDR.LocalDetail, biliDR.RemoteDetail)
	}

	biliAudio := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 80, QualityName: "1080P 高清", CodecID: 13, Width: 1920, Height: 1080, FrameRate: "30.000", Bitrate: 3_000_000},
		library.PartAudioInfo{Quality: 30251}, 50<<20,
		"dash",
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", CodecID: 13, Width: 1920, Height: 1080, FrameRate: "30.000", Bandwidth: 3_000_000},
		30280,
		&site.SelectedAudioStream{Quality: 30232, Codecs: "mp4a.40.2", Bandwidth: 132_000},
		false, true,
	)
	biliAudioMsg := formatQualityDowngradesMessage([]qualityDowngradeReason{biliAudio}, "旧文件已保留")
	for _, want := range []string{
		"分P 1 音质低于本地", "Hi-Res 无损（最低要求 192K 高音质）", "132K 标准",
		"[更低] 音质：本地 Hi-Res 无损（最低要求 192K 高音质） → 源站 132K 标准（AAC · 132 kbps）",
		"相同参数：分辨率 1920×1080 · 画质档位 1080P 高清 · 动态范围 SDR · 编码 AV1 · 帧率 30fps · 码率 3 Mbps",
		"补充参数：源站 传输格式 DASH · 本地 文件大小 50 MB",
	} {
		if !strings.Contains(biliAudioMsg, want) {
			t.Fatalf("Bilibili audio msg missing %q:\n%s", want, biliAudioMsg)
		}
	}

	biliBoth := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 120, QualityName: "4K 超清", Width: 3840, Height: 2160},
		library.PartAudioInfo{Quality: 30251}, 0,
		"durl",
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", Width: 1920, Height: 1080},
		30251,
		nil,
		true, true,
	)
	biliBothMsg := formatQualityDowngradesMessage([]qualityDowngradeReason{biliBoth}, "旧文件已保留")
	for _, want := range []string{
		"分P 1 画质与音质低于本地", "4K 超清 3840×2160", "1080P 高清 1920×1080", "Hi-Res 无损", "无独立音轨",
		"[更低] 分辨率：本地 3840×2160 → 源站 1920×1080",
		"[更低] 画质档位：本地 4K 超清 → 源站 1080P 高清",
		"[更低] 音质：本地 Hi-Res 无损 → 源站 无独立音轨",
		"相同参数：动态范围 SDR",
		"补充参数：源站 传输格式 DURL",
	} {
		if !strings.Contains(biliBothMsg, want) {
			t.Fatalf("Bilibili combined msg missing %q:\n%s", want, biliBothMsg)
		}
	}

	// Bilibili video downgraded while audio upgraded -> [更高] 音质.
	biliHigherAudio := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 120, QualityName: "4K 超清", Width: 3840, Height: 2160},
		library.PartAudioInfo{Quality: 30280, Name: "192K 高音质"}, 0,
		"dash",
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", Width: 1920, Height: 1080},
		30280,
		&site.SelectedAudioStream{Quality: 30251, Codecs: "fLaC", Bandwidth: 960_000},
		true, false,
	)
	biliHigherAudioJoined := strings.Join(biliHigherAudio.DiffLines, "\n")
	if !strings.Contains(biliHigherAudioJoined, "[更高] 音质：本地 192K 高音质 → 源站 Hi-Res 无损（FLAC · 960 kbps）") {
		t.Fatalf("Bilibili higher audio missing [更高] row:\n%s", biliHigherAudioJoined)
	}

	// 5. Multi-slot summary & cap (>12 items: 12 slots * (1 header + 2 diff lines) + 1 overflow tail = 37 detail lines).
	var many []qualityDowngradeReason
	for i := 1; i <= 15; i++ {
		many = append(many, qualityDowngradeReason{
			Slot:       fmt.Sprintf("第 %d 页实况视频", i),
			Dimension:  "分辨率",
			LocalSpec:  "原画 1080×1920",
			RemoteSpec: "720P 720×1280",
			DiffLines: []string{
				"[更低] 分辨率：本地 1080×1920 → 源站 720×1280",
				"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
			},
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
	wantDetailLines := maxQualityDowngradeDetailLines*3 + 1
	if len(detailLines) != wantDetailLines {
		t.Fatalf("detailLines count = %d, want %d (12 slots * 3 lines + overflow tail): %v", len(detailLines), wantDetailLines, detailLines)
	}
	if detailLines[0] != "· 第 1 页实况视频（分辨率）" ||
		detailLines[1] != "[更低] 分辨率：本地 1080×1920 → 源站 720×1280" ||
		detailLines[2] != "[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264" {
		t.Fatalf("unexpected first multi-slot block: %v", detailLines[:3])
	}
	if detailLines[len(detailLines)-1] != "· … 另有 3 项低于本地" {
		t.Fatalf("unexpected overflow tail line: %q", detailLines[len(detailLines)-1])
	}

	// Sanitization guard: external strings carrying URLs/tokens/any control chars must be stripped before matching.
	sanitized := formatWeiboDetailSpec("https://evil.invalid/?token=secret", "bad\x1bgear", 1080, 1920, 1080, "https://cdn.invalid/hevc?token=secret", 30, "", false, 0, 0, true)
	if strings.Contains(sanitized, "http") || strings.Contains(sanitized, "secret") || strings.Contains(sanitized, "\x1b") || strings.Contains(sanitized, "HEVC") {
		t.Fatalf("external URL/control chars leaked into detail spec: %q", sanitized)
	}
	dirtyWeiboReason, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		QualityName: "1080P", Width: 1920, Height: 1080, Codec: "avc",
	}, 0, 1280, 720, 30, 0, "https://evil.invalid/?token=secret", "bad\x1bgear", "https://cdn.invalid/hevc?token=secret", "", 0)
	if !ok {
		t.Fatal("expected dirtyWeiboReason downgrade")
	}
	dirtyWeiboMsg := strings.Join(dirtyWeiboReason.DiffLines, "\n")
	if strings.Contains(dirtyWeiboMsg, "http") || strings.Contains(dirtyWeiboMsg, "secret") || strings.Contains(dirtyWeiboMsg, "\x1b") || strings.Contains(dirtyWeiboMsg, "HEVC") {
		t.Fatalf("external URL/control chars leaked into Weibo diffLines: %q", dirtyWeiboMsg)
	}
	for _, dirty := range []string{"1080P\x00", "1080P\x1b[31m", "1080P\x0b", "1080P\x7f", "https://cdn.invalid/hevc?k=v"} {
		if got := sanitizeQualityLabel(dirty); got != "" {
			t.Fatalf("sanitizeQualityLabel(%q) = %q, want empty", dirty, got)
		}
		if got := formatQualityCodecLabel(0, dirty, dirty); got != "" {
			t.Fatalf("formatQualityCodecLabel(%q) = %q, want empty", dirty, got)
		}
	}
	for _, dirtyAudio := range []string{"https://cdn.invalid/flac?token=secret", "mp4a\x00.40.2", "aac\x1b[0m"} {
		if got := formatQualityAudioCodecLabel(dirtyAudio); got != "" {
			t.Fatalf("formatQualityAudioCodecLabel(%q) = %q, want empty", dirtyAudio, got)
		}
	}

	// X multi-page HLS-only with adapter placeholder Codec="hls" must NOT emit "· hls" as video codec.
	p1Size, p1SHA := seedValidLocalFile(t, dir, "images/01.mp4", vidBytes)
	xPageHLSLocal := library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", Status: "complete", ItemDir: dir,
		Media: []library.MediaFile{{Role: "video", Path: "images/01.mp4", Bytes: p1Size, SHA256: p1SHA, Width: 1280, Height: 720, Duration: 10}},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", MediaID: "x_p1", Video: "images/01.mp4", Width: 1280, Height: 720, Duration: 10,
			VideoInfo: &library.DouyinVideoInfo{MediaID: "x_p1", File: "images/01.mp4", Codec: "avc", Width: 1280, Height: 720, Bitrate: 2_200_000},
		}},
	}
	errXPageHLS := checkWorkPlanDegradedVsLocal(xPageHLSLocal, WorkDownloadPlan{
		Site: site.X, Kind: "dynamic",
		Pages: []PlannedNotePage{{
			Index: 1, Kind: "video", MediaID: "x_p1", HLSOnly: true, Codec: "hls", Width: 1280, Height: 720, DurationSec: 10,
			VideoURLs: []string{"https://video.twimg.com/synth/master.m3u8"},
		}},
	})
	if !errors.Is(errXPageHLS, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for X multi-page HLS-only, got %v", errXPageHLS)
	}
	if strings.Contains(errXPageHLS.Error(), "· hls") ||
		strings.Contains(errXPageHLS.Error(), "编码 hls") ||
		!strings.Contains(errXPageHLS.Error(), "[更低] 传输格式：本地 MP4 → 源站 仅 HLS 分段流") ||
		!strings.Contains(errXPageHLS.Error(), "相同参数：分辨率 1280×720 · 时长 10s") {
		t.Fatalf("X multi-page HLS-only leaked transport marker or malformed diffLines:\n%s", errXPageHLS.Error())
	}

	// Bilibili Quality<=0 with empty QualityName must never leak "QN-0" and must still emit fallback [更低] row.
	biliZero := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 0, QualityName: ""},
		library.PartAudioInfo{}, 0,
		"dash",
		site.SelectedVideoStream{Quality: 0, QualityName: ""},
		0, nil, true, false,
	)
	biliZeroJoined := strings.Join(biliZero.DiffLines, "\n")
	if strings.Contains(biliZero.LocalSpec, "QN-0") || strings.Contains(biliZero.RemoteSpec, "QN-0") ||
		strings.Contains(biliZero.LocalDetail, "QN-0") || strings.Contains(biliZero.RemoteDetail, "QN-0") ||
		strings.Contains(biliZeroJoined, "QN-0") {
		t.Fatalf("Bilibili Quality=0 leaked QN-0: %+v", biliZero)
	}
	if len(biliZero.DiffLines) == 0 || biliZero.DiffLines[0] != "[更低] 画质档位：本地 未知画质 → 源站 未知画质" {
		t.Fatalf("Bilibili Quality=0 fallback diffLines = %v, want [更低] fallback first", biliZero.DiffLines)
	}
	if biliZero.LocalDetail != "未知规格" {
		t.Fatalf("Bilibili empty LocalDetail = %q, want 未知规格", biliZero.LocalDetail)
	}

	// Fallback [更低] row MUST still be emitted at index 0 even when neutral [不同] rows exist (e.g. codec/size differ while no dimension fell into lowers).
	biliZeroWithCodecDiff := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 0, QualityName: "", CodecID: 12},
		library.PartAudioInfo{}, 10<<20,
		"durl",
		site.SelectedVideoStream{Quality: 0, QualityName: "", CodecID: 7},
		0, nil, true, false,
	)
	if len(biliZeroWithCodecDiff.DiffLines) < 2 ||
		biliZeroWithCodecDiff.DiffLines[0] != "[更低] 画质档位：本地 未知画质 → 源站 未知画质" ||
		biliZeroWithCodecDiff.DiffLines[1] != "[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264" {
		t.Fatalf("fallback [更低] must sit at index 0 even with non-empty [不同] rows: %v", biliZeroWithCodecDiff.DiffLines)
	}

	// Bilibili unknown future audio ID (Quality > 0, AudioRank == 0, audioDowngraded == false) must be labeled [不同], not [更低].
	biliFutureAudio := bilibiliPartDowngradeReason(
		1,
		library.PartVideoInfo{Quality: 120, QualityName: "4K 超清", Width: 3840, Height: 2160},
		library.PartAudioInfo{Quality: 30280, Name: "192K 高音质"}, 0,
		"dash",
		site.SelectedVideoStream{Quality: 80, QualityName: "1080P 高清", Width: 1920, Height: 1080},
		30280,
		&site.SelectedAudioStream{Quality: 30999, Name: "未来音质"},
		true, false,
	)
	biliFutureAudioJoined := strings.Join(biliFutureAudio.DiffLines, "\n")
	if !strings.Contains(biliFutureAudioJoined, "[不同] 音质：本地 192K 高音质 → 源站 未来音质") ||
		strings.Contains(biliFutureAudioJoined, "[更低] 音质") {
		t.Fatalf("unknown future Bilibili audio ID must be [不同], not [更低]:\n%s", biliFutureAudioJoined)
	}

	// Weibo 分辨率档位 when local lacks dims and remote QualityName duplicates dims ("1280x720") must still fall back to gear/720P and emit [更低] 分辨率档位.
	wbDimDupTier, ok := weiboVideoSpecDowngradeReason("视频", library.DouyinVideoInfo{
		QualityName: "1080P", Gear: "1080p", Codec: "hevc",
	}, 0, 1280, 720, 30, 0, "1280x720", "", "avc", "", 0)
	if !ok || wbDimDupTier.Dimension != "分辨率档位" {
		t.Fatalf("unexpected Weibo dim-dup tier reason: ok=%v %+v", ok, wbDimDupTier)
	}
	if len(wbDimDupTier.DiffLines) == 0 || wbDimDupTier.DiffLines[0] != "[更低] 分辨率档位：本地 1080P → 源站 720P" {
		t.Fatalf("Weibo dim-dup tier diffLines[0] = %v, want [更低] 分辨率档位：本地 1080P → 源站 720P", wbDimDupTier.DiffLines)
	}

	// Douyin remote lacking OriginalURLs whose QualityName mentions "原画" must still report [更低] 原画流：本地 有 → 源站 无 and never contradict summary with 相同参数：原画流 有.
	for _, remoteQual := range []string{"原画", "1080P 原画"} {
		dyFakeOrigReason, ok := workVideoDowngradeReason(
			site.Douyin, "视频",
			library.DouyinVideoInfo{Gear: douyinOriginalGear, QualityName: douyinOriginalQuality, Codec: "hevc", Width: 1080, Height: 1920, Bitrate: 6_000_000},
			1080, 1920, 0,
			1080, 1920, 30, 3_000_000, 0,
			remoteQual, "normal_1080_0", "avc", "", false,
		)
		if !ok || dyFakeOrigReason.Dimension != "原画档位" {
			t.Fatalf("remoteQual=%q: expected 原画档位 downgrade, got ok=%v %+v", remoteQual, ok, dyFakeOrigReason)
		}
		joined := strings.Join(dyFakeOrigReason.DiffLines, "\n")
		if len(dyFakeOrigReason.DiffLines) == 0 || dyFakeOrigReason.DiffLines[0] != "[更低] 原画流：本地 有 → 源站 无" {
			t.Fatalf("remoteQual=%q: diffLines[0] must be [更低] 原画流：本地 有 → 源站 无, got %v", remoteQual, dyFakeOrigReason.DiffLines)
		}
		if strings.Contains(joined, "原画流 有") || strings.Contains(joined, "档位 原画") {
			t.Fatalf("remoteQual=%q: diffLines contradicted missing original stream:\n%s", remoteQual, joined)
		}
		if remoteQual == "原画" && !strings.Contains(joined, "[更低] 档位：本地 原画 → 源站 转码流") {
			t.Fatalf("remoteQual=%q: expected tier fallback to 转码流:\n%s", remoteQual, joined)
		}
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
		gotA.NotePages[2].VideoInfo.Width != 1920 || gotA.NotePages[2].VideoInfo.Height != 1080 ||
		gotA.NotePages[2].VideoInfo.FPS <= 0 {
		t.Fatalf("expected Page 3 upgraded to original 1920x1080 with probed FPS > 0, got %+v", gotA.NotePages[2].VideoInfo)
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
	for _, want := range []string{
		"第 2 页实况视频等 2 项分辨率低于本地",
		"原画 1080×1920",
		"720P 720×1280",
		"· 第 2 页实况视频（分辨率）",
		"[更低] 分辨率：本地 1080×1920 → 源站 720×1280",
		"[更低] 档位：本地 原画 → 源站 720P",
		"[更低] 码率：本地 6.8 Mbps → 源站 1.2 Mbps",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"相同参数：原画流 有",
		"· 第 3 页实况视频（分辨率）",
	} {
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
	if !strings.Contains(waitErrE.Error(), "无原画流") ||
		!strings.Contains(waitErrE.Error(), "第 2 页实况视频") ||
		!strings.Contains(waitErrE.Error(), "[更低] 原画流：本地 有 → 源站 无") {
		t.Fatalf("lost-OriginalURLs error missing concrete Page 2 / 原画流 diff: %v", waitErrE)
	}
}

func TestLegacyBareDegradedDetectionAndLocalCachedQualityLines(t *testing.T) {
	t.Parallel()

	// Legacy bare quality/HLS downgrade messages must be detected, while non-quality degraded errors must NOT!
	for _, tc := range []struct {
		name    string
		summary string
		details []string
		want    bool
	}{
		{"legacy_douyin_weibo_x_quality", "源站流清晰度低于本地已缓存版本，已保留本地原文件", nil, true},
		{"legacy_bili_replace_quality", "源站返回画质低于本地已缓存版本", nil, true},
		{"legacy_bili_upgrade_quality", "站点当前无法提供不低于旧缓存的画质与音质，旧文件已保留", nil, true},
		{"legacy_x_single_hls", "源站当前仅剩 HLS 分段流，已保留本地 MP4", nil, true},
		{"legacy_x_page_hls", "源站媒体降级为 HLS 分段流，已保留本地 MP4", nil, true},
		{"legacy_below_cached", "源站清晰度低于已缓存版本，已保留本地", nil, true},
		{"gen4_lower_diff_only_in_details", "源站流清晰度低于本地已缓存版本，已保留本地原文件", []string{"[更低] 分辨率：本地 1920×1080 → 源站 1280×720"}, false},
		{"gen4_diff_only_in_details", "源站流清晰度低于本地已缓存版本，已保留本地原文件", []string{"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264"}, false},
		{"gen4_higher_only_in_details", "源站流清晰度低于本地已缓存版本，已保留本地原文件", []string{"[更高] 帧率：本地 30fps → 源站 60fps"}, false},
		{"gen4_same_only_in_details", "源站流清晰度低于本地已缓存版本，已保留本地原文件", []string{"相同参数：分辨率 1920×1080"}, false},
		{"gen4_extra_only_in_details", "源站流清晰度低于本地已缓存版本，已保留本地原文件", []string{"补充参数：源站 传输格式 DASH"}, false},
		{"gen3_full_params", "视频分辨率低于本地：本地 1920×1080 → 源站 1280×720，已保留本地原文件", []string{"本地参数：1080P · 1920×1080", "源站参数：720P · 1280×720"}, false},
		{"gen2_summary_only", "视频分辨率低于本地：本地 原画 1080×1920 → 源站 720P 720×1280，已保留本地原文件", nil, false},
		{"bare_sentinel_not_quality", ErrRemoteDegradedRefused.Error(), nil, false},
		{"deleted_404", "远端视频已删除或不可见，已拒绝覆盖本地缓存", nil, false},
		{"placeholder_refusal", "源站返回失效占位图，已保留本地缓存", nil, false},
		{"empty_media_refusal", "源站当前无可用媒体，已拒绝覆盖本地缓存", nil, false},
		{"resume_video_quality_drift", "续传地址画质变化", nil, false},
		{"resume_audio_quality_drift", "续传地址音质变化", nil, false},
		{"resume_gear_drift", "续传地址的清晰度档位发生变化，已保留断点", nil, false},
		{"partial_media_failed_with_orig_err", "新版部分媒体已失效，已保留本地原文件 (原画地址已不可用)", nil, false},
	} {
		if got := IsLegacyBareDegradedQualityMessage(tc.summary, tc.details); got != tc.want {
			t.Fatalf("case %s: IsLegacyBareDegradedQualityMessage = %v, want %v", tc.name, got, tc.want)
		}
	}

	// Bilibili PartVideoInfo with Quality==0 & empty QualityName must never leak "QN-0".
	biliZeroMeta := library.ItemMetadata{
		Site:  "bilibili",
		Kind:  "video",
		Parts: []library.VideoPartRecord{{Page: 1, Video: library.PartVideoInfo{Quality: 0, QualityName: ""}}},
	}
	biliZeroLines := FormatLocalCachedQualityLines(biliZeroMeta)
	if len(biliZeroLines) != 1 || strings.Contains(biliZeroLines[0], "QN-0") || biliZeroLines[0] != "· 分P 1：未知规格" {
		t.Fatalf("unexpected biliZeroLines: %v", biliZeroLines)
	}

	// Bilibili multi-part local snapshot (capped at 6 + summary tail).
	biliMeta := library.ItemMetadata{Site: "bilibili", Kind: "video"}
	for i := 1; i <= 8; i++ {
		rel := fmt.Sprintf("P%02d.mp4", i)
		biliMeta.Parts = append(biliMeta.Parts, library.VideoPartRecord{
			Page: i, File: rel,
			Video: library.PartVideoInfo{Quality: 120, QualityName: "4K 超清", CodecID: 12, Width: 3840, Height: 2160, FrameRate: "60.000", Bitrate: 15_000_000},
			Audio: library.PartAudioInfo{Quality: 30280, Name: "192K 高音质"},
		})
		biliMeta.Media = append(biliMeta.Media, library.MediaFile{Role: "video", Path: rel, Bytes: 100 << 20})
	}
	biliLines := FormatLocalCachedQualityLines(biliMeta)
	if len(biliLines) != maxLegacyLocalParamLines+1 {
		t.Fatalf("biliLines len = %d, want %d: %v", len(biliLines), maxLegacyLocalParamLines+1, biliLines)
	}
	if !strings.Contains(biliLines[0], "分P 1：4K 超清 · 3840×2160 · HEVC/H.265 · 60fps · SDR · 15 Mbps · 音轨：192K 高音质 · 100 MB") {
		t.Fatalf("unexpected biliLines[0]: %q", biliLines[0])
	}
	if biliLines[len(biliLines)-1] != "· … 共 8 个分P" {
		t.Fatalf("unexpected biliLines tail: %q", biliLines[len(biliLines)-1])
	}

	// Douyin multi-page mixed video + motion snapshot (capped at 6 + summary tail).
	dyMeta := library.ItemMetadata{Site: "douyin", Kind: "dynamic"}
	for i := 1; i <= 8; i++ {
		rel := fmt.Sprintf("images/%02d_live.mp4", i)
		dyMeta.NotePages = append(dyMeta.NotePages, library.NotePageRecord{
			Index: i, Kind: "motion", Motion: rel, Width: 1080, Height: 1920,
			VideoInfo: &library.DouyinVideoInfo{
				File: rel, Gear: douyinOriginalGear, QualityName: douyinOriginalQuality,
				Codec: "hevc", Width: 1080, Height: 1920, FPS: 30, Bitrate: 6_800_000,
			},
		})
		dyMeta.Media = append(dyMeta.Media, library.MediaFile{Role: "motion", Path: rel, Bytes: 2 << 20})
	}
	dyLines := FormatLocalCachedQualityLines(dyMeta)
	if len(dyLines) != maxLegacyLocalParamLines+1 {
		t.Fatalf("dyLines len = %d, want %d: %v", len(dyLines), maxLegacyLocalParamLines+1, dyLines)
	}
	if !strings.Contains(dyLines[0], "第 1 页实况视频：原画 · 1080×1920 · HEVC/H.265 · 30fps · 6.8 Mbps · 2 MB") {
		t.Fatalf("unexpected dyLines[0]: %q", dyLines[0])
	}
	if dyLines[len(dyLines)-1] != "· … 共 8 个实况页" {
		t.Fatalf("unexpected dyLines tail: %q", dyLines[len(dyLines)-1])
	}

	// Single video (X) snapshot.
	xSingleMeta := library.ItemMetadata{
		Site: "x", Kind: "dynamic",
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", QualityName: "720P", Codec: "avc", Width: 1280, Height: 720, FPS: 30, Bitrate: 2_200_000},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: 3 << 20}},
	}
	xLines := FormatLocalCachedQualityLines(xSingleMeta)
	if len(xLines) != 1 || !strings.Contains(xLines[0], "视频：MP4 · 720P · 1280×720 · AVC/H.264 · 30fps · 2.2 Mbps · 3 MB") {
		t.Fatalf("unexpected xLines: %v", xLines)
	}
}

func TestBilibiliDegradedPreservesQualityHintAndPartBitrate(t *testing.T) {
	t.Parallel()

	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(64)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	covBytes := makeTestJPEGBytesForRetry(t, 64, 36, color.RGBA{R: 40, G: 90, B: 180, A: 255})

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     bvid,
				"aid":      90123,
				"title":    "合成 B 站降级提示测试",
				"pic":      srvURL + "/media/cover.jpg",
				"pubdate":  1700000000,
				"duration": 2,
				"owner":    map[string]any{"mid": 901, "name": "Creator901"},
				"pages": []map[string]any{
					{"cid": 901231, "page": 1, "part": "P1", "duration": 2, "dimension": map[string]any{"width": 1920, "height": 1080}},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        80,
				"accept_quality": []int{120, 80},
				"dash": map[string]any{
					"duration": 2,
					"video": []map[string]any{
						{
							"id":        80,
							"baseUrl":   srvURL + "/media/video.m4s",
							"codecid":   7,
							"codecs":    "avc1.640032",
							"width":     1920,
							"height":    1080,
							"frameRate": "30.000",
							"bandwidth": 2400000,
						},
					},
					"audio": []map[string]any{
						{
							"id":        30280,
							"baseUrl":   srvURL + "/media/audio.m4s",
							"codecs":    "mp4a.40.2",
							"bandwidth": 192000,
						},
					},
				},
			},
		})
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testEncodeDmSegMobileReply([]testDanmakuElem{{ID: 1, IDStr: "1", Progress: 100, Content: "ok"}}))
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": r.URL.Query().Get("bvid"), "cid": 901231, "subtitle": map[string]any{"subtitles": []any{}}}})
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "video.m4s", time.Unix(0, 0), bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "audio.m4s", time.Unix(0, 0), bytes.NewReader(aBytes))
	})
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "cover.jpg", time.Unix(0, 0), bytes.NewReader(covBytes))
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL
	ctx := context.Background()

	// 1. Fresh download saves chosenVideo.Bandwidth into PartVideoInfo.Bitrate.
	freshTask := Task{TaskID: "bili-fresh-1", Site: "bilibili", Kind: "video", TargetID: "BV1HINTDEG01", CID: 901231, Page: 1, Source: "manual"}
	if err := mgr.cacheVideoPart(ctx, &freshTask, false, true, nil); err != nil {
		t.Fatalf("cacheVideoPart fresh: %v", err)
	}
	saved, ok, err := libStore.GetItem(library.CanonicalItemKey("bilibili", "video", "BV1HINTDEG01"))
	if err != nil || !ok || len(saved.Parts) != 1 {
		t.Fatalf("GetItem fresh: ok=%v err=%v parts=%d", ok, err, len(saved.Parts))
	}
	if saved.Parts[0].Video.Bitrate != 2_400_000 {
		t.Fatalf("PartVideoInfo.Bitrate = %d, want 2400000", saved.Parts[0].Video.Bitrate)
	}

	// 2. Bump local manifest to 4K so upgrade check refuses as degraded -> MUST preserve QualityHint & full params!
	saved.Parts[0].Video.Quality = 120
	saved.Parts[0].Video.QualityName = "4K 超清"
	saved.Parts[0].Video.CodecID = 12
	saved.Parts[0].Video.Codecs = "hev1.1.6.L150.90"
	saved.Parts[0].Video.Width = 3840
	saved.Parts[0].Video.Height = 2160
	saved.Parts[0].Video.FrameRate = "60.000"
	saved.Parts[0].Video.Bitrate = 14_500_000
	saved, err = libStore.SaveItem(saved.ItemDir, saved)
	if err != nil {
		t.Fatalf("SaveItem upgraded manifest: %v", err)
	}

	degTask := Task{
		TaskID: "bili-deg-1", Site: "bilibili", Kind: "video", TargetID: "BV1HINTDEG01",
		CID: 901231, Page: 1, Source: "queue",
	}
	errDeg := mgr.cacheVideoPart(ctx, &degTask, true, true, nil)
	if !errors.Is(errDeg, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused, got %v", errDeg)
	}
	if degTask.QualityHint == "" || !strings.Contains(degTask.QualityHint, "4K") {
		t.Fatalf("cacheVideoPart degraded QualityHint = %q, want non-empty downgrade hint mentioning 4K", degTask.QualityHint)
	}
	for _, want := range []string{
		"分P 1 分辨率低于本地",
		"[更低] 分辨率：本地 3840×2160 → 源站 1920×1080",
		"[更低] 画质档位：本地 4K 超清 → 源站 1080P 高清",
		"[更低] 帧率：本地 60fps → 源站 30fps",
		"[更低] 码率：本地 14.5 Mbps → 源站 2.4 Mbps",
		"[不同] 编码：本地 HEVC/H.265 → 源站 AVC/H.264",
		"相同参数：动态范围 SDR · 音质 192K 高音质",
		"补充参数：源站 传输格式 DASH",
	} {
		if !strings.Contains(errDeg.Error(), want) {
			t.Fatalf("Bilibili degraded error missing %q:\n%s", want, errDeg.Error())
		}
	}

	// 3. Multi-part executeUpgradeTask also propagates child.QualityHint to parent Task.QualityHint!
	parentTask := Task{TaskID: "bili-deg-parent", Site: "bilibili", Kind: "upgrade", TargetID: saved.ItemKey, Source: "queue"}
	errParent := mgr.executeUpgradeTask(ctx, &parentTask)
	if !errors.Is(errParent, ErrRemoteDegradedRefused) {
		t.Fatalf("executeUpgradeTask err = %v, want ErrRemoteDegradedRefused", errParent)
	}
	if parentTask.QualityHint == "" || !strings.Contains(parentTask.QualityHint, "4K") {
		t.Fatalf("executeUpgradeTask parent QualityHint = %q, want non-empty downgrade hint mentioning 4K", parentTask.QualityHint)
	}

	// 4. Replace stageSingleBilibiliPart also sets parentTask.QualityHint and emits field-by-field diffs!
	stageTask := Task{TaskID: "bili-deg-stage", Site: "bilibili", Kind: "video", TargetID: "BV1HINTDEG01", Source: "manual"}
	_, _, errStage := mgr.stageSingleBilibiliPart(
		ctx, &stageTask, "BV1HINTDEG01", 90123,
		site.VideoPage{CID: 901231, Page: 1, Title: "P1", Duration: 2},
		site.PlaySelectionOptions{}, mgr.dlSettings, t.TempDir(), true, saved.Parts[0], saved.ItemDir, saved,
	)
	if !errors.Is(errStage, ErrRemoteDegradedRefused) {
		t.Fatalf("stageSingleBilibiliPart err = %v, want ErrRemoteDegradedRefused", errStage)
	}
	if stageTask.QualityHint == "" || !strings.Contains(stageTask.QualityHint, "4K") {
		t.Fatalf("stageSingleBilibiliPart parent QualityHint = %q, want non-empty downgrade hint mentioning 4K", stageTask.QualityHint)
	}
	if !strings.Contains(errStage.Error(), "[更低] 分辨率：本地 3840×2160 → 源站 1920×1080") ||
		!strings.Contains(errStage.Error(), "补充参数：源站 传输格式 DASH") {
		t.Fatalf("stageSingleBilibiliPart degraded error missing field-by-field diffs:\n%s", errStage.Error())
	}
}
