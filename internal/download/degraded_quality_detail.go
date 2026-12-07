package download

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
)

const maxQualityDowngradeDetailLines = 12

// qualityDowngradeReason captures one concrete slot/stream where remote media
// quality or transport is lower than the locally cached version.
type qualityDowngradeReason struct {
	Slot       string // e.g. "视频", "第 7 页实况视频", "第 16 页视频", "分P 1", "第 2 项视频"
	Dimension  string // e.g. "分辨率", "分辨率档位", "原画档位", "动态范围", "帧率", "码率", "画质档位", "音质", "传输格式"
	LocalSpec  string
	RemoteSpec string
}

type pageDowngradeCandidate struct {
	reason          qualityDowngradeReason
	reusedUntouched bool
}

// TrimRemoteDegradedPrefix strips the boilerplate ErrRemoteDegradedRefused
// sentinel prefix (and any trailing ":" / "：") when concrete detail follows it,
// and splits the display text into a single-line summary plus any per-slot
// detail lines. Storage still preserves the full ErrorMessage with sentinel.
func TrimRemoteDegradedPrefix(raw string) (summary string, details []string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", nil
	}
	prefix := ErrRemoteDegradedRefused.Error()
	for strings.HasPrefix(text, prefix) {
		rest := strings.TrimSpace(strings.TrimPrefix(text, prefix))
		rest = strings.TrimLeft(rest, ":：")
		rest = strings.TrimSpace(rest)
		if rest == "" {
			break
		}
		text = rest
	}
	rawLines := strings.Split(text, "\n")
	lines := make([]string, 0, len(rawLines))
	for _, ln := range rawLines {
		if trimmed := strings.TrimSpace(ln); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	return lines[0], lines[1:]
}

func formatQualityBitrate(bps int64) string {
	if bps <= 0 {
		return ""
	}
	if bps >= 1_000_000 {
		mbps := float64(bps) / 1_000_000.0
		return strings.TrimSuffix(fmt.Sprintf("%.1f", mbps), ".0") + " Mbps"
	}
	if bps >= 1_000 {
		return fmt.Sprintf("%d kbps", (bps+500)/1000)
	}
	return fmt.Sprintf("%d bps", bps)
}

func sanitizeQualityLabel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") || strings.ContainsAny(s, "?=/\\\r\n\t") {
		return ""
	}
	if utf8.RuneCountInString(s) > 24 {
		runes := []rune(s)
		s = strings.TrimSpace(string(runes[:24]))
	}
	return s
}

func qualityLabelDuplicatesDims(label string, w, h int) bool {
	if label == "" || w <= 0 || h <= 0 {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(label))
	return low == fmt.Sprintf("%dx%d", w, h) || low == fmt.Sprintf("%d×%d", w, h)
}

func formatVideoDims(w, h int) string {
	if w > 0 && h > 0 {
		return fmt.Sprintf("%d×%d", w, h)
	}
	return ""
}

func formatQualityDRLabel(dr, gear, quality string) string {
	if VideoDynamicRangeRank(dr, gear, quality) <= 0 {
		return "SDR"
	}
	for _, cand := range []string{dr, gear, quality} {
		switch DetectVideoDynamicRange(cand) {
		case "DOLBY_VISION":
			return "杜比视界"
		case "HDR10+":
			return "HDR10+"
		case "HDR10":
			return "HDR10"
		case "HLG":
			return "HLG"
		case "HDR":
			return "HDR"
		}
	}
	return "HDR"
}

func formatDouyinVideoSpec(qualityName, gear string, w, h int, bitrate int64, includeBitrate bool, missingOriginal bool) string {
	var parts []string
	isOrig := strings.EqualFold(gear, douyinOriginalGear) || strings.Contains(qualityName, douyinOriginalQuality)
	if isOrig {
		parts = append(parts, douyinOriginalQuality)
	} else if lbl := sanitizeQualityLabel(qualityName); lbl != "" && !qualityLabelDuplicatesDims(lbl, w, h) {
		parts = append(parts, lbl)
	}
	if dims := formatVideoDims(w, h); dims != "" {
		parts = append(parts, dims)
	}
	base := strings.Join(parts, " ")
	if base == "" {
		if missingOriginal {
			base = "转码流"
		} else {
			base = "未知规格"
		}
	}
	if includeBitrate && bitrate > 0 {
		base += fmt.Sprintf("（%s）", formatQualityBitrate(bitrate))
	}
	if missingOriginal {
		base += "（无原画流）"
	}
	return base
}

func formatWeiboVideoSpec(w, h, tier, fps int, bitrate int64, qualityName, gear, dr, dim string, includeBitrate bool) string {
	base := formatVideoDims(w, h)
	if base == "" && tier > 0 {
		base = fmt.Sprintf("%dP", tier)
	}
	if base == "" {
		base = sanitizeQualityLabel(qualityName)
	}
	switch dim {
	case "分辨率档位":
		if tier > 0 {
			return fmt.Sprintf("%dP", tier)
		}
		if base != "" {
			return base
		}
		return "未知档位"
	case "动态范围":
		drLbl := formatQualityDRLabel(dr, gear, qualityName)
		if base != "" {
			return base + " " + drLbl
		}
		return drLbl
	case "帧率":
		fpsStr := fmt.Sprintf("%dfps", fps)
		if base != "" {
			return base + " " + fpsStr
		}
		return fpsStr
	case "码率":
		brStr := formatQualityBitrate(bitrate)
		if base != "" && brStr != "" {
			return base + " " + brStr
		}
		if brStr != "" {
			return brStr
		}
		return firstNonEmptyStr(base, "未知码率")
	default:
		if base == "" {
			base = "未知规格"
		}
		if includeBitrate && bitrate > 0 {
			base += fmt.Sprintf("（%s）", formatQualityBitrate(bitrate))
		}
		return base
	}
}

func formatXVideoSpec(w, h int, bitrate int64, dim string, includeBitrate bool) string {
	base := formatVideoDims(w, h)
	if dim == "码率" {
		brStr := formatQualityBitrate(bitrate)
		if base != "" && brStr != "" {
			return base + " " + brStr
		}
		return firstNonEmptyStr(brStr, base, "未知码率")
	}
	if base == "" {
		base = "未知规格"
	}
	if includeBitrate && bitrate > 0 {
		base += fmt.Sprintf("（%s）", formatQualityBitrate(bitrate))
	}
	return base
}

func formatXHLSOnlyReason(slot string, localW, localH int) qualityDowngradeReason {
	localSpec := "MP4"
	if dims := formatVideoDims(localW, localH); dims != "" {
		localSpec = fmt.Sprintf("MP4（%s）", dims)
	}
	return qualityDowngradeReason{
		Slot:       firstNonEmptyStr(slot, "视频"),
		Dimension:  "传输格式",
		LocalSpec:  localSpec,
		RemoteSpec: "仅 HLS 分段流",
	}
}

func formatNotePageSlotLabel(siteID site.ID, pageIdx int, isMotion, isGIF bool) string {
	if siteID == site.Douyin {
		if isMotion {
			return fmt.Sprintf("第 %d 页实况视频", pageIdx)
		}
		return fmt.Sprintf("第 %d 页视频", pageIdx)
	}
	if isMotion {
		return fmt.Sprintf("第 %d 项实况视频", pageIdx)
	}
	if isGIF {
		return fmt.Sprintf("第 %d 项动图视频", pageIdx)
	}
	return fmt.Sprintf("第 %d 项视频", pageIdx)
}

func formatBilibiliVideoSpec(qn int, name string, w, h int) string {
	lbl := firstNonEmptyStr(sanitizeQualityLabel(name), site.BilibiliQualityName(qn))
	if dims := formatVideoDims(w, h); dims != "" && !qualityLabelDuplicatesDims(lbl, w, h) {
		return lbl + " " + dims
	}
	return firstNonEmptyStr(lbl, formatVideoDims(w, h), "未知画质")
}

func bilibiliVideoDowngradeDimension(remoteQn, remoteW, remoteH, localQn, localW, localH int) string {
	pa := site.BilibiliPixelTier(remoteW, remoteH)
	pb := site.BilibiliPixelTier(localW, localH)
	if pa > 0 && pb > 0 {
		if pa < pb {
			return "分辨率"
		}
		if pa == pb && site.BilibiliDynamicRangeRank(remoteQn) < site.BilibiliDynamicRangeRank(localQn) {
			return "动态范围"
		}
	}
	return "画质档位"
}

func bilibiliPartDowngradeReason(
	pageNum int,
	localVideo library.PartVideoInfo,
	remoteVideo site.SelectedVideoStream,
	localAudio library.PartAudioInfo,
	audioFloor int,
	remoteAudio *site.SelectedAudioStream,
	videoDowngraded bool,
	audioDowngraded bool,
) qualityDowngradeReason {
	if pageNum <= 0 {
		pageNum = 1
	}
	slot := fmt.Sprintf("分P %d", pageNum)
	localVidSpec := formatBilibiliVideoSpec(localVideo.Quality, localVideo.QualityName, localVideo.Width, localVideo.Height)
	remoteVidSpec := formatBilibiliVideoSpec(remoteVideo.Quality, remoteVideo.QualityName, remoteVideo.Width, remoteVideo.Height)

	var localAudioSpec, remoteAudioSpec string
	if audioDowngraded {
		if localAudio.Quality > 0 {
			localName, _ := site.BilibiliAudioQualityInfo(localAudio.Quality)
			localAudioSpec = localName
			if audioFloor > 0 && audioFloor != localAudio.Quality {
				floorName, _ := site.BilibiliAudioQualityInfo(audioFloor)
				localAudioSpec = fmt.Sprintf("%s（最低要求 %s）", localName, floorName)
			}
		} else if audioFloor > 0 {
			floorName, _ := site.BilibiliAudioQualityInfo(audioFloor)
			localAudioSpec = floorName
		} else {
			localAudioSpec = "本地音轨"
		}
		if remoteAudio == nil || remoteAudio.Quality <= 0 {
			remoteAudioSpec = "无独立音轨"
		} else {
			remoteAudioSpec, _ = site.BilibiliAudioQualityInfo(remoteAudio.Quality)
		}
	}

	switch {
	case videoDowngraded && audioDowngraded:
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  "画质与音质",
			LocalSpec:  fmt.Sprintf("画质 %s / 音质 %s", localVidSpec, localAudioSpec),
			RemoteSpec: fmt.Sprintf("画质 %s / 音质 %s", remoteVidSpec, remoteAudioSpec),
		}
	case audioDowngraded:
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  "音质",
			LocalSpec:  localAudioSpec,
			RemoteSpec: remoteAudioSpec,
		}
	default:
		dim := bilibiliVideoDowngradeDimension(
			remoteVideo.Quality, remoteVideo.Width, remoteVideo.Height,
			localVideo.Quality, localVideo.Width, localVideo.Height,
		)
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  dim,
			LocalSpec:  localVidSpec,
			RemoteSpec: remoteVidSpec,
		}
	}
}

func slotDimensionHeadline(slot, dim string) string {
	slot = strings.TrimSpace(slot)
	sep := ""
	if slot != "" {
		lastRune, _ := utf8.DecodeLastRuneInString(slot)
		if lastRune >= '0' && lastRune <= '9' {
			sep = " "
		}
	}
	switch dim {
	case "原画档位":
		return slot + sep + "原画档位缺失"
	case "传输格式":
		return slot + sep + "传输格式降级"
	default:
		if dim == "" {
			dim = "清晰度"
		}
		return slot + sep + dim + "低于本地"
	}
}

func formatQualityDowngradesMessage(reasons []qualityDowngradeReason, keepSuffix string) string {
	if len(reasons) == 0 {
		if keepSuffix == "" {
			keepSuffix = "已保留本地原文件"
		}
		return "源站流清晰度低于本地已缓存版本，" + keepSuffix
	}
	if keepSuffix == "" {
		allHLS := true
		for _, r := range reasons {
			if r.Dimension != "传输格式" {
				allHLS = false
				break
			}
		}
		if allHLS {
			keepSuffix = "已保留本地 MP4"
		} else {
			keepSuffix = "已保留本地原文件"
		}
	}
	if len(reasons) == 1 {
		r := reasons[0]
		return fmt.Sprintf("%s：本地 %s → 源站 %s，%s",
			slotDimensionHeadline(r.Slot, r.Dimension),
			r.LocalSpec,
			r.RemoteSpec,
			keepSuffix,
		)
	}

	first := reasons[0]
	sameDim := first.Dimension != ""
	for _, r := range reasons[1:] {
		if r.Dimension != first.Dimension {
			sameDim = false
			break
		}
	}
	dimPhrase := "清晰度低于本地"
	if sameDim {
		switch first.Dimension {
		case "原画档位":
			dimPhrase = "原画档位缺失"
		case "传输格式":
			dimPhrase = "传输格式降级"
		default:
			dimPhrase = first.Dimension + "低于本地"
		}
	}
	firstSlot := firstNonEmptyStr(first.Slot, "第 1 项")
	summary := fmt.Sprintf("%s等 %d 项%s（如 %s：本地 %s → 源站 %s），%s",
		firstSlot, len(reasons), dimPhrase, firstSlot, first.LocalSpec, first.RemoteSpec, keepSuffix)

	var b strings.Builder
	b.WriteString(summary)
	limit := len(reasons)
	if limit > maxQualityDowngradeDetailLines {
		limit = maxQualityDowngradeDetailLines
	}
	for i := 0; i < limit; i++ {
		r := reasons[i]
		slot := firstNonEmptyStr(r.Slot, fmt.Sprintf("第 %d 项", i+1))
		dim := firstNonEmptyStr(r.Dimension, "清晰度")
		fmt.Fprintf(&b, "\n· %s（%s）：本地 %s → 源站 %s", slot, dim, r.LocalSpec, r.RemoteSpec)
	}
	if len(reasons) > limit {
		fmt.Fprintf(&b, "\n· … 另有 %d 项低于本地", len(reasons)-limit)
	}
	return b.String()
}

func weiboVideoSpecDowngradeReason(
	slot string,
	local library.DouyinVideoInfo,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate int64,
	remoteQuality, remoteGear, remoteDR string,
) (qualityDowngradeReason, bool) {
	slot = firstNonEmptyStr(slot, "视频")
	localPixels := int64(local.Width) * int64(local.Height)
	remotePixels := int64(remoteW) * int64(remoteH)
	localTier := normalizedVideoResolutionTier(local.Width, local.Height, local.QualityName, local.Gear)
	remoteTier := normalizedVideoResolutionTier(remoteW, remoteH, remoteQuality, remoteGear)
	bothBR := local.Bitrate > 0 && remoteBitrate > 0

	if localPixels > 0 && remotePixels > 0 {
		if remotePixels < localPixels {
			return qualityDowngradeReason{
				Slot:       slot,
				Dimension:  "分辨率",
				LocalSpec:  formatWeiboVideoSpec(local.Width, local.Height, localTier, local.FPS, local.Bitrate, local.QualityName, local.Gear, local.DynamicRange, "分辨率", bothBR),
				RemoteSpec: formatWeiboVideoSpec(remoteW, remoteH, remoteTier, remoteFPS, remoteBitrate, remoteQuality, remoteGear, remoteDR, "分辨率", bothBR),
			}, true
		}
		if remotePixels > localPixels {
			return qualityDowngradeReason{}, false
		}
	} else if localTier > 0 && remoteTier > 0 {
		if remoteTier < localTier {
			return qualityDowngradeReason{
				Slot:       slot,
				Dimension:  "分辨率档位",
				LocalSpec:  formatWeiboVideoSpec(local.Width, local.Height, localTier, local.FPS, local.Bitrate, local.QualityName, local.Gear, local.DynamicRange, "分辨率档位", false),
				RemoteSpec: formatWeiboVideoSpec(remoteW, remoteH, remoteTier, remoteFPS, remoteBitrate, remoteQuality, remoteGear, remoteDR, "分辨率档位", false),
			}, true
		}
		if remoteTier > localTier {
			return qualityDowngradeReason{}, false
		}
	}
	localDR := VideoDynamicRangeRank(local.DynamicRange, local.Gear, local.QualityName)
	remoteDRRank := VideoDynamicRangeRank(remoteDR, remoteGear, remoteQuality)
	if remoteDRRank > localDR {
		return qualityDowngradeReason{}, false
	}
	if remoteDRRank < localDR {
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  "动态范围",
			LocalSpec:  formatWeiboVideoSpec(local.Width, local.Height, localTier, local.FPS, local.Bitrate, local.QualityName, local.Gear, local.DynamicRange, "动态范围", false),
			RemoteSpec: formatWeiboVideoSpec(remoteW, remoteH, remoteTier, remoteFPS, remoteBitrate, remoteQuality, remoteGear, remoteDR, "动态范围", false),
		}, true
	}
	if local.FPS > 0 && remoteFPS > 0 {
		if remoteFPS > local.FPS {
			return qualityDowngradeReason{}, false
		}
		if remoteFPS < local.FPS {
			return qualityDowngradeReason{
				Slot:       slot,
				Dimension:  "帧率",
				LocalSpec:  formatWeiboVideoSpec(local.Width, local.Height, localTier, local.FPS, local.Bitrate, local.QualityName, local.Gear, local.DynamicRange, "帧率", false),
				RemoteSpec: formatWeiboVideoSpec(remoteW, remoteH, remoteTier, remoteFPS, remoteBitrate, remoteQuality, remoteGear, remoteDR, "帧率", false),
			}, true
		}
	}
	if local.Bitrate > 0 && remoteBitrate > 0 && remoteBitrate*100 < local.Bitrate*95 {
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  "码率",
			LocalSpec:  formatWeiboVideoSpec(local.Width, local.Height, localTier, local.FPS, local.Bitrate, local.QualityName, local.Gear, local.DynamicRange, "码率", false),
			RemoteSpec: formatWeiboVideoSpec(remoteW, remoteH, remoteTier, remoteFPS, remoteBitrate, remoteQuality, remoteGear, remoteDR, "码率", false),
		}, true
	}
	return qualityDowngradeReason{}, false
}

func singleVideoDowngradeReason(local library.ItemMetadata, plan WorkDownloadPlan) (qualityDowngradeReason, bool) {
	if !mediaIsValid(local, "video.mp4") || local.DouyinVideo == nil {
		return qualityDowngradeReason{}, false
	}
	local = withDerivedLocalMediaIDs(local)
	dv := *local.DouyinVideo
	// Only enforce stream downgrade when referring to the same underlying video identity.
	lID := library.SingleVideoMediaID(local)
	pID := library.SanitizeMediaToken(plan.MediaID)
	if lID != "" && library.MediaIDsConflict(string(plan.Site), lID, pID, planSingleVideoRemoteURLs(plan)...) {
		return qualityDowngradeReason{}, false
	}
	if durationChangedSubstantively(local.Duration, plan.DurationSec) {
		return qualityDowngradeReason{}, false
	}
	if plan.Site == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(local.ItemDir, dv)
		return weiboVideoSpecDowngradeReason("视频", dv, plan.Width, plan.Height, plan.FPS, plan.Bitrate, plan.QualityName, plan.VideoGear, plan.DynamicRange)
	}
	return workVideoDowngradeReason(
		plan.Site, "视频", dv,
		plan.Width, plan.Height, plan.Bitrate,
		plan.QualityName, plan.VideoGear, len(plan.OriginalURLs) > 0,
	)
}

func videoPageDowngradeReasonInDir(
	siteID site.ID,
	itemDir string,
	local *library.DouyinVideoInfo,
	page PlannedNotePage,
	pageIdx int,
	isMotion bool,
	isGIF bool,
) (qualityDowngradeReason, bool) {
	if local == nil {
		return qualityDowngradeReason{}, false
	}
	slot := formatNotePageSlotLabel(siteID, pageIdx, isMotion, isGIF)
	dv := *local
	pageW, pageH := page.effectiveVideoDims()
	if siteID == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(itemDir, dv)
		return weiboVideoSpecDowngradeReason(slot, dv, pageW, pageH, page.FPS, page.Bitrate, page.QualityName, page.Gear, page.DynamicRange)
	}
	return workVideoDowngradeReason(
		siteID, slot, dv,
		pageW, pageH, page.Bitrate,
		page.QualityName, page.Gear, len(page.OriginalURLs) > 0,
	)
}

func workVideoDowngradeReason(
	siteID site.ID,
	slot string,
	dv library.DouyinVideoInfo,
	remoteW, remoteH int,
	remoteBitrate int64,
	remoteQuality, remoteGear string,
	hasRemoteOriginal bool,
) (qualityDowngradeReason, bool) {
	slot = firstNonEmptyStr(slot, "视频")
	localPixels := int64(dv.Width) * int64(dv.Height)
	remotePixels := int64(remoteW) * int64(remoteH)
	bothBR := dv.Bitrate > 0 && remoteBitrate > 0
	isLocalOriginal := strings.EqualFold(dv.Gear, douyinOriginalGear) || strings.Contains(dv.QualityName, douyinOriginalQuality)

	if siteID == site.Douyin && isLocalOriginal &&
		!hasRemoteOriginal && !strings.EqualFold(remoteGear, douyinOriginalGear) &&
		!(localPixels > 0 && remotePixels > localPixels) {
		dim := "原画档位"
		if localPixels > 0 && remotePixels > 0 && remotePixels < localPixels {
			dim = "分辨率"
		}
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  dim,
			LocalSpec:  formatDouyinVideoSpec(dv.QualityName, dv.Gear, dv.Width, dv.Height, dv.Bitrate, bothBR, false),
			RemoteSpec: formatDouyinVideoSpec(remoteQuality, remoteGear, remoteW, remoteH, remoteBitrate, bothBR, true),
		}, true
	}
	if localPixels > 0 && remotePixels > 0 && remotePixels < localPixels {
		if siteID == site.Douyin {
			return qualityDowngradeReason{
				Slot:       slot,
				Dimension:  "分辨率",
				LocalSpec:  formatDouyinVideoSpec(dv.QualityName, dv.Gear, dv.Width, dv.Height, dv.Bitrate, bothBR, false),
				RemoteSpec: formatDouyinVideoSpec(remoteQuality, remoteGear, remoteW, remoteH, remoteBitrate, bothBR, false),
			}, true
		}
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  "分辨率",
			LocalSpec:  formatXVideoSpec(dv.Width, dv.Height, dv.Bitrate, "分辨率", bothBR),
			RemoteSpec: formatXVideoSpec(remoteW, remoteH, remoteBitrate, "分辨率", bothBR),
		}, true
	}
	if siteID == site.X && dv.Bitrate > 0 && remoteBitrate > 0 && remoteBitrate < dv.Bitrate &&
		(remotePixels == 0 || remotePixels <= localPixels) {
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  "码率",
			LocalSpec:  formatXVideoSpec(dv.Width, dv.Height, dv.Bitrate, "码率", false),
			RemoteSpec: formatXVideoSpec(remoteW, remoteH, remoteBitrate, "码率", false),
		}, true
	}
	return qualityDowngradeReason{}, false
}

// pageVideoSlotReusedUntouchedOnSafeUpgrade reports whether a verified local
// Douyin multi-page "original" video or LivePhoto motion clip whose probed
// MP4 dimensions exceed Douyin's transcoded bit_rate[] dimensions while
// OriginalURLs is still present will be copied untouched from local V1 during
// a safe non-conflict, non-forceOverwrite upgrade. Genuine downgrades (such as
// lost OriginalURLs, transcoded-tier drops, single-video-to-multi-page
// downgrades, or X/Weibo quality drops) always return false so they remain
// strictly refused.
func pageVideoSlotReusedUntouchedOnSafeUpgrade(
	local library.ItemMetadata,
	lp library.NotePageRecord,
	siteID site.ID,
	p PlannedNotePage,
	now time.Time,
) bool {
	if siteID != site.Douyin || len(local.NotePages) == 0 || len(p.OriginalURLs) == 0 {
		return false
	}
	localFile := ""
	switch {
	case lp.Video != "" && mediaIsValid(local, lp.Video):
		localFile = lp.Video
	case lp.Motion != "" && mediaIsValid(local, lp.Motion):
		localFile = lp.Motion
	default:
		return false
	}
	if localFile == "" || lp.VideoInfo == nil {
		return false
	}
	isLocalOriginal := strings.EqualFold(lp.VideoInfo.Gear, douyinOriginalGear) ||
		strings.Contains(lp.VideoInfo.QualityName, douyinOriginalQuality)
	if !isLocalOriginal {
		return false
	}
	return !notePageVideoNeedsUpgradeAt("", "", lp.VideoInfo, p, true, now)
}

// multiPagePlanHasSafeWorkToDo reports whether a multi-page work plan has at
// least one legitimate non-destructive upgrade, completion, or enrichment
// target (e.g. another page upgrading to original/higher resolution, a missing
// attachment/music/cover, an image quality upgrade, or newly added pages).
func multiPagePlanHasSafeWorkToDo(local library.ItemMetadata, plan WorkDownloadPlan, cfg settings.DownloadSettings, now time.Time) bool {
	if len(plan.Pages) == 0 {
		return false
	}
	if local.Status != "complete" || len(local.Missing) > 0 {
		return true
	}
	if len(plan.Pages) > len(local.NotePages) {
		return true
	}
	if isSafeXArticleUpgrade(local, plan) {
		return true
	}
	if plan.Site == site.Douyin && plan.Music != nil && len(plan.Music.PlayURLs) > 0 &&
		(local.Music == nil || strings.TrimSpace(local.Music.File) == "" || !mediaIsValid(local, local.Music.File)) {
		return true
	}
	if cfg.SaveCover && len(plan.CoverURLs) > 0 {
		var coverMF library.MediaFile
		hasValidCover := false
		for _, mf := range local.Media {
			if mf.Role == "cover" && mediaIsValid(local, mf.Path) {
				coverMF = mf
				hasValidCover = true
				break
			}
		}
		if !hasValidCover {
			return true
		}
		localFull, _ := library.ResolveItemPathRead(local.ItemDir, coverMF.Path)
		switch plan.Site {
		case site.Douyin:
			if ShouldUpgradeLocalImageSlot(localFull, coverMF.Path, coverMF.Source, 0, 0, plan.CoverURLs, 0, 0, douyinImageSlotUpgradeOptions(local.CacheStandardVersion, plan.CoverURLs)) {
				return true
			}
		case site.X:
			cands := buildXImageCandidateURLs(plan.CoverURLs)
			if ShouldUpgradeLocalImageSlot(localFull, coverMF.Path, coverMF.Source, 0, 0, cands, 0, 0, XImageSlotUpgradeOptions(local.CacheStandardVersion, cands, false)) {
				return true
			}
		}
	}

	for i, p := range plan.Pages {
		pageIdx := p.Index
		if pageIdx <= 0 {
			pageIdx = i + 1
		}
		lp, matched := findReusableLocalPage(local, plan, p, pageIdx, false)
		if !matched {
			return true
		}
		if lp.UnknownKind != "" && p.UnknownKind == "" {
			return true
		}
		pageKind := strings.ToLower(strings.TrimSpace(p.Kind))
		if pageKind == "" {
			if len(p.VideoURLs) > 0 || len(p.OriginalURLs) > 0 {
				pageKind = "live_photo"
			} else {
				pageKind = "image"
			}
		}
		switch pageKind {
		case "image":
			if len(p.ImageURLs) > 0 && (lp.Image == "" || !mediaIsValid(local, lp.Image)) {
				return true
			}
		case "live_photo", "motion":
			if len(p.ImageURLs) > 0 && (lp.Image == "" || !mediaIsValid(local, lp.Image)) {
				return true
			}
			if (len(p.VideoURLs) > 0 || len(p.OriginalURLs) > 0) && (lp.Motion == "" || !mediaIsValid(local, lp.Motion)) {
				return true
			}
		case "video", "gif", "animated_gif":
			if (len(p.VideoURLs) > 0 || len(p.OriginalURLs) > 0) && (lp.Video == "" || !mediaIsValid(local, lp.Video)) {
				return true
			}
		}
		if plan.Site == site.Weibo && strings.TrimSpace(p.WatermarkFreeURL) != "" &&
			strings.TrimSpace(lp.NoWatermark) == "" && !lp.GIF && pageKind != "gif" && pageKind != "animated_gif" && pageKind != "video" {
			return true
		}
		if planPageNeedsSafeUpgradeAt(local, lp, plan.Site, p, now) {
			return true
		}
	}
	return false
}

func planPageNeedsSafeUpgradeAt(local library.ItemMetadata, lp library.NotePageRecord, siteID site.ID, pp PlannedNotePage, now time.Time) bool {
	pageKind := strings.ToLower(strings.TrimSpace(pp.Kind))
	if lp.Video != "" && mediaIsValid(local, lp.Video) {
		switch siteID {
		case site.Douyin:
			if lp.VideoInfo != nil {
				if notePageVideoNeedsUpgradeAt("", "", lp.VideoInfo, pp, true, now) {
					return true
				}
			} else if local.CacheStandardVersion < library.DouyinCacheStandardVersion {
				vidW, vidH := pp.effectiveVideoDims()
				localPixels := int64(lp.Width) * int64(lp.Height)
				remotePixels := int64(vidW) * int64(vidH)
				if len(pp.OriginalURLs) > 0 || (localPixels > 0 && remotePixels > localPixels) {
					return true
				}
			}
		case site.Weibo:
			if lp.GIF && lp.Image == "" && (pageKind == "gif" || pageKind == "animated_gif") && hasWeiboGIFCandidateURL(pp.ImageURLs) {
				return true
			}
			if notePageVideoNeedsUpgradeAt(site.Weibo, local.ItemDir, lp.VideoInfo, pp, true, now) {
				return true
			}
		case site.X:
			if !lp.GIF && pageKind != "gif" && pageKind != "animated_gif" {
				if lp.VideoInfo == nil || xNotePageVideoNeedsUpgrade(lp.VideoInfo, pp) {
					return true
				}
			}
		}
	}
	if lp.Motion != "" && mediaIsValid(local, lp.Motion) && siteID == site.Douyin {
		if lp.VideoInfo != nil {
			if notePageVideoNeedsUpgradeAt("", "", lp.VideoInfo, pp, true, now) {
				return true
			}
		} else if local.CacheStandardVersion < library.DouyinCacheStandardVersion && (len(pp.OriginalURLs) > 0 || len(pp.VideoURLs) > 0) {
			return true
		}
	}
	if lp.Image != "" && mediaIsValid(local, lp.Image) && len(pp.ImageURLs) > 0 {
		mf, _ := findMediaFileByPath(local.Media, lp.Image)
		localFull, _ := library.ResolveItemPathRead(local.ItemDir, lp.Image)
		effW := firstPositiveInt(mf.Width, lp.Width)
		effH := firstPositiveInt(mf.Height, lp.Height)
		switch siteID {
		case site.Weibo:
			firstURL := pp.ImageURLs[0]
			isGIF := lp.GIF || pageKind == "gif" || pageKind == "animated_gif"
			if IsWeiboLocalPlaceholderImage(local.ItemDir, lp.Image, firstURL, pp.Width, pp.Height, isGIF) {
				return true
			}
			if (pageKind == "gif" || pageKind == "animated_gif") && !strings.EqualFold(filepath.Ext(lp.Image), ".gif") {
				return true
			}
			if weiboImageSlotShouldAttemptUpgradeOpts(local, mf, lp.Image, lp.Width, lp.Height, lp.CheckedWidth, lp.CheckedHeight, lp.CheckedReason, lp.CheckedAt, lp.CheckedRetryCount, pp.ImageURLs, pp.Width, pp.Height, false, true, now) {
				return true
			}
		case site.Douyin:
			if ShouldUpgradeLocalImageSlot(
				localFull, lp.Image, mf.Source, effW, effH,
				pp.ImageURLs, pp.Width, pp.Height,
				douyinImageSlotUpgradeOptions(local.CacheStandardVersion, pp.ImageURLs),
			) {
				return true
			}
		case site.X:
			cands := buildXImageCandidateURLs(pp.ImageURLs)
			if ShouldUpgradeLocalImageSlot(
				localFull, lp.Image, mf.Source, effW, effH,
				cands, pp.Width, pp.Height,
				XImageSlotUpgradeOptions(local.CacheStandardVersion, cands, false),
			) {
				return true
			}
		}
	}
	return false
}

func localVideoDimsForDegraded(local library.ItemMetadata, videoInfo *library.DouyinVideoInfo, rel string, fallbackW, fallbackH int) (int, int) {
	w, h := 0, 0
	if videoInfo != nil {
		w, h = videoInfo.Width, videoInfo.Height
	}
	w = firstPositiveInt(w, fallbackW)
	h = firstPositiveInt(h, fallbackH)
	if (w <= 0 || h <= 0) && rel != "" {
		if mf, ok := findMediaFileByPath(local.Media, rel); ok {
			w = firstPositiveInt(w, mf.Width)
			h = firstPositiveInt(h, mf.Height)
		}
	}
	return w, h
}

func allPageDowngradesReusedUntouched(cands []pageDowngradeCandidate) bool {
	if len(cands) == 0 {
		return false
	}
	for _, c := range cands {
		if !c.reusedUntouched {
			return false
		}
	}
	return true
}

func formatQualityDowngradesFromCandidates(cands []pageDowngradeCandidate) error {
	reasons := make([]qualityDowngradeReason, 0, len(cands))
	for _, c := range cands {
		reasons = append(reasons, c.reason)
	}
	return wrapRemoteDegradedMsg(formatQualityDowngradesMessage(reasons, "已保留本地原文件"))
}

func checkWorkPlanDegradedCandidates(local library.ItemMetadata, plan WorkDownloadPlan, now time.Time) (error, []pageDowngradeCandidate) {
	if !localHasProtectedContent(local) {
		return nil, nil
	}
	if localHasValidMedia(local) && !planHasAnyMediaURLs(plan) {
		return wrapRemoteDegradedMsg("源站当前无可用媒体，已拒绝覆盖本地缓存"), nil
	}
	if plan.Site == site.X && len(plan.Pages) == 0 && isXPlanHLSOnly(plan) && mediaIsValidOrLocallyModified(local, "video.mp4") {
		lw, lh := localVideoDimsForDegraded(local, local.DouyinVideo, "video.mp4", 0, 0)
		reason := formatXHLSOnlyReason("视频", lw, lh)
		return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4")), nil
	}
	if len(plan.Pages) == 0 && len(local.NotePages) == 0 {
		if reason, downgraded := singleVideoDowngradeReason(local, plan); downgraded {
			return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地原文件")), nil
		}
	}
	var hlsReasons []qualityDowngradeReason
	var pageDowngrades []pageDowngradeCandidate
	for i, p := range plan.Pages {
		pageIdx := p.Index
		if pageIdx <= 0 {
			pageIdx = i + 1
		}
		lp, matched := findReusableLocalPage(local, plan, p, pageIdx, false)
		if !matched {
			continue
		}
		hasLocalVid := lp.Video != "" && mediaIsValidOrLocallyModified(local, lp.Video)
		hasLocalMotion := lp.Motion != "" && mediaIsValidOrLocallyModified(local, lp.Motion)
		if !hasLocalVid && !hasLocalMotion {
			continue
		}
		isGIF := lp.GIF || strings.EqualFold(p.Kind, "gif") || strings.EqualFold(p.Kind, "animated_gif")
		isMotion := hasLocalMotion && !hasLocalVid
		if hasLocalVid && plan.Site == site.X && (p.HLSOnly || isXPageHLSOnly(p)) {
			lw, lh := localVideoDimsForDegraded(local, lp.VideoInfo, lp.Video, lp.Width, lp.Height)
			slot := formatNotePageSlotLabel(plan.Site, pageIdx, false, isGIF)
			hlsReasons = append(hlsReasons, formatXHLSOnlyReason(slot, lw, lh))
			continue
		}
		if lp.VideoInfo != nil && !durationChangedSubstantively(lp.Duration, p.DurationSec) {
			if reason, downgraded := videoPageDowngradeReasonInDir(plan.Site, local.ItemDir, lp.VideoInfo, p, pageIdx, isMotion, isGIF); downgraded {
				pageDowngrades = append(pageDowngrades, pageDowngradeCandidate{
					reason:          reason,
					reusedUntouched: pageVideoSlotReusedUntouchedOnSafeUpgrade(local, lp, plan.Site, p, now),
				})
			}
		}
	}
	if len(hlsReasons) > 0 {
		return wrapRemoteDegradedMsg(formatQualityDowngradesMessage(hlsReasons, "已保留本地 MP4")), nil
	}
	return nil, pageDowngrades
}
