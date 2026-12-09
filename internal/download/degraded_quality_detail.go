package download

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

const (
	maxQualityDowngradeDetailLines = 12
	maxLegacyLocalParamLines       = 6
)

// qualityDowngradeReason captures one concrete slot/stream where remote media
// quality or transport is lower than the locally cached version.
type qualityDowngradeReason struct {
	Slot         string   // e.g. "视频", "第 7 页实况视频", "第 16 页视频", "分P 1", "第 2 项视频"
	Dimension    string   // e.g. "分辨率", "分辨率档位", "原画档位", "动态范围", "帧率", "码率", "画质档位", "音质", "传输格式"
	LocalSpec    string   // concise local summary for collapsed banner line 1
	RemoteSpec   string   // concise remote summary for collapsed banner line 1
	LocalDetail  string   // full concrete local parameters for fallback/compat
	RemoteDetail string   // full concrete remote parameters for fallback/compat
	DiffLines    []string // structured field-by-field diff lines ([更低]/[不同]/[更高]/相同参数：/补充参数：)
}

// qualityStreamSpec holds normalized, sanitized stream parameters for one side
// (local or remote) so compareQualityStreamSpecs can emit field-by-field diffs.
type qualityStreamSpec struct {
	Transport     string
	TransportRank int

	OriginalLabel string
	OriginalRank  int

	Width         int
	Height        int
	UseBiliPixels bool

	TierDim   string
	TierLabel string
	TierRank  int

	DRLabel string
	DRRank  int

	Codec string

	FPSLabel string
	FPSVal   float64

	Bitrate             int64
	BitrateLabel        string
	BitrateTolerancePct int64

	AudioQuality int
	AudioBase    string
	AudioDisplay string
	AudioRank    int

	Bytes        int64
	BytesLabel   string
	BytesDisplay string

	DurationSec   int
	DurationLabel string

	FallbackSpec string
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

func formatQualityBitrateExact(bps int64) string {
	if bps <= 0 {
		return ""
	}
	if bps >= 1_000 {
		return fmt.Sprintf("%d kbps", (bps+500)/1000)
	}
	return fmt.Sprintf("%d bps", bps)
}

func formatQualityBytes(b int64) string {
	if b <= 0 {
		return ""
	}
	units := [5]string{"B", "KB", "MB", "GB", "TB"}
	val := float64(b)
	idx := 0
	for val >= 1024 && idx < len(units)-1 {
		val /= 1024
		idx++
	}
	if idx == 0 {
		return fmt.Sprintf("%d B", b)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", val), ".0") + " " + units[idx]
}

func formatQualityDuration(sec int) string {
	if sec <= 0 {
		return ""
	}
	if sec < 60 {
		return fmt.Sprintf("%ds", sec)
	}
	if sec < 3600 {
		return fmt.Sprintf("%d:%02d", sec/60, sec%60)
	}
	return fmt.Sprintf("%d:%02d:%02d", sec/3600, (sec%3600)/60, sec%60)
}

func hasUnsafeQualityChars(s string) bool {
	if strings.Contains(s, "://") || strings.ContainsAny(s, "?=/\\") {
		return true
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func formatQualityCodecLabel(codecID int, codecs, codecName string) string {
	for _, raw := range []string{codecName, codecs} {
		if hasUnsafeQualityChars(raw) {
			continue
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		low := strings.ToLower(trimmed)
		// Transport markers (e.g. X HLS-only placeholder codec="hls") are not video codecs.
		if low == "hls" || low == "hls_only" || low == "m3u8" {
			continue
		}
		switch {
		case strings.Contains(low, "av01") || low == "av1" || strings.HasPrefix(low, "av1."):
			return "AV1"
		case strings.Contains(low, "hevc") || strings.Contains(low, "h265") || strings.Contains(low, "h.265") ||
			strings.Contains(low, "hev1") || strings.Contains(low, "hvc1") || strings.Contains(low, "bytevc1") || strings.Contains(low, "x265"):
			return "HEVC/H.265"
		case strings.Contains(low, "avc") || strings.Contains(low, "h264") || strings.Contains(low, "h.264") || strings.Contains(low, "x264"):
			return "AVC/H.264"
		case strings.Contains(low, "vp9") || strings.Contains(low, "vp09"):
			return "VP9"
		}
	}
	switch codecID {
	case 13:
		return "AV1"
	case 12:
		return "HEVC/H.265"
	case 7:
		return "AVC/H.264"
	}
	for _, raw := range []string{codecName, codecs} {
		lbl := sanitizeQualityLabel(raw)
		if lbl == "" {
			continue
		}
		low := strings.ToLower(lbl)
		if low == "hls" || low == "hls_only" || low == "m3u8" {
			continue
		}
		return lbl
	}
	return ""
}

func formatQualityAudioCodecLabel(codecs string) string {
	if hasUnsafeQualityChars(codecs) {
		return ""
	}
	trimmed := strings.TrimSpace(codecs)
	if trimmed == "" {
		return ""
	}
	low := strings.ToLower(trimmed)
	switch {
	case strings.Contains(low, "flac"):
		return "FLAC"
	case strings.Contains(low, "ec-3") || strings.Contains(low, "ec3") || strings.Contains(low, "eac3"):
		return "E-AC-3"
	case strings.Contains(low, "ac-3") || strings.Contains(low, "ac3"):
		return "AC-3"
	case strings.Contains(low, "mp4a") || strings.Contains(low, "aac"):
		return "AAC"
	case strings.Contains(low, "opus"):
		return "Opus"
	default:
		return sanitizeQualityLabel(trimmed)
	}
}

func parseQualityFrameRateValue(fps int, raw string) float64 {
	if fps > 0 {
		return float64(fps)
	}
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0
	}
	low := strings.ToLower(s)
	low = strings.TrimSpace(strings.TrimSuffix(low, "fps"))
	if low == "" {
		return 0
	}
	var val float64
	if parts := strings.SplitN(low, "/", 2); len(parts) == 2 {
		num, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		den, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		if err1 != nil || err2 != nil || num <= 0 || den <= 0 {
			return 0
		}
		val = num / den
	} else {
		parsed, err := strconv.ParseFloat(low, 64)
		if err != nil || parsed <= 0 {
			return 0
		}
		val = parsed
	}
	if math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 || val > 1000 {
		return 0
	}
	return val
}

func formatQualityFrameRate(fps int, raw string) string {
	if fps > 0 {
		return fmt.Sprintf("%dfps", fps)
	}
	val := parseQualityFrameRateValue(0, raw)
	if val <= 0 {
		return ""
	}
	if math.Abs(val-math.Round(val)) < 0.05 {
		return fmt.Sprintf("%dfps", int(math.Round(val)))
	}
	formatted := strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", val), "0"), ".")
	return formatted + "fps"
}

func formatBilibiliDynamicRangeLabel(qn int) string {
	switch qn {
	case 126:
		return "杜比视界"
	case 125:
		return "HDR"
	default:
		if qn > 0 {
			return "SDR"
		}
		return ""
	}
}

func formatWorkDynamicRangeDetail(dr, gear, quality string, forceShowSDR bool) string {
	if VideoDynamicRangeRank(dr, gear, quality) > 0 {
		return formatQualityDRLabel(dr, gear, quality)
	}
	if strings.EqualFold(strings.TrimSpace(dr), "sdr") || forceShowSDR {
		return "SDR"
	}
	return ""
}

func qualityLabelDuplicatesDR(label, dr string) bool {
	if label == "" || dr == "" {
		return false
	}
	if strings.EqualFold(label, dr) {
		return true
	}
	if dr == "杜比视界" && strings.Contains(label, "杜比视界") {
		return true
	}
	if dr == "HDR" && strings.Contains(strings.ToUpper(label), "HDR") {
		return true
	}
	return false
}

// IsLegacyBareDegradedQualityMessage reports whether a degraded task's error
// text matches a historical pre-update bare quality/HLS downgrade message that
// lacks recorded parameter comparison lines (e.g. "源站流清晰度低于本地已缓存版本，已保留本地原文件").
// Availability/404/empty-media/resume-drift/bare-sentinel errors return false.
func IsLegacyBareDegradedQualityMessage(summary string, details []string) bool {
	s := strings.TrimSpace(summary)
	if s == "" {
		return false
	}
	hasComparison := func(line string) bool {
		for _, pfx := range []string{"[更低] ", "[不同] ", "[更高] ", "相同参数：", "补充参数：", "本地参数：", "源站参数："} {
			if strings.HasPrefix(line, pfx) {
				return true
			}
		}
		return strings.Contains(line, "本地 ") && strings.Contains(line, "源站 ")
	}
	if hasComparison(s) {
		return false
	}
	for _, ln := range details {
		if hasComparison(strings.TrimSpace(ln)) {
			return false
		}
	}
	for _, phrase := range []string{"低于本地", "不低于旧缓存", "仅剩 HLS", "降级为 HLS", "低于已缓存"} {
		if strings.Contains(s, phrase) {
			return true
		}
	}
	return false
}

func sanitizeQualityLabel(raw string) string {
	if hasUnsafeQualityChars(raw) {
		return ""
	}
	s := strings.TrimSpace(raw)
	if s == "" {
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

func formatDouyinDetailSpec(
	qualityName, gear string,
	w, h int,
	codec string,
	fps int,
	dr string,
	forceShowSDR bool,
	bitrate, bytes int64,
	isRemote bool,
	hasRemoteOriginal bool,
) string {
	var parts []string
	tierLabel := ""
	isOrig := strings.EqualFold(gear, douyinOriginalGear) || strings.Contains(qualityName, douyinOriginalQuality)
	if isOrig {
		tierLabel = douyinOriginalQuality
	} else if lbl := firstNonEmptyStr(sanitizeQualityLabel(qualityName), sanitizeQualityLabel(gear)); lbl != "" && !qualityLabelDuplicatesDims(lbl, w, h) {
		tierLabel = lbl
	}
	if tierLabel != "" {
		parts = append(parts, tierLabel)
	}
	if dims := formatVideoDims(w, h); dims != "" {
		parts = append(parts, dims)
	}
	if c := formatQualityCodecLabel(0, codec, ""); c != "" {
		parts = append(parts, c)
	}
	if fr := formatQualityFrameRate(fps, ""); fr != "" {
		parts = append(parts, fr)
	}
	if drLbl := formatWorkDynamicRangeDetail(dr, gear, qualityName, forceShowSDR); drLbl != "" && !qualityLabelDuplicatesDR(tierLabel, drLbl) {
		parts = append(parts, drLbl)
	}
	if br := formatQualityBitrate(bitrate); br != "" {
		parts = append(parts, br)
	}
	if sz := formatQualityBytes(bytes); sz != "" {
		if isRemote {
			parts = append(parts, "预计 "+sz)
		} else {
			parts = append(parts, sz)
		}
	}
	if isRemote {
		if hasRemoteOriginal {
			parts = append(parts, "原画流：有")
		} else {
			parts = append(parts, "原画流：无")
		}
	}
	if len(parts) == 0 {
		return "未知规格"
	}
	return strings.Join(parts, " · ")
}

func formatWeiboDetailSpec(
	qualityName, gear string,
	tier, w, h int,
	codec string,
	fps int,
	dr string,
	forceShowSDR bool,
	bitrate, bytes int64,
	isRemote bool,
) string {
	var parts []string
	tierLabel := firstNonEmptyStr(sanitizeQualityLabel(qualityName), sanitizeQualityLabel(gear))
	if tierLabel == "" && tier > 0 {
		tierLabel = fmt.Sprintf("%dP", tier)
	}
	if tierLabel != "" && !qualityLabelDuplicatesDims(tierLabel, w, h) {
		parts = append(parts, tierLabel)
	}
	if dims := formatVideoDims(w, h); dims != "" {
		parts = append(parts, dims)
	}
	if c := formatQualityCodecLabel(0, codec, ""); c != "" {
		parts = append(parts, c)
	}
	if fr := formatQualityFrameRate(fps, ""); fr != "" {
		parts = append(parts, fr)
	}
	if drLbl := formatWorkDynamicRangeDetail(dr, gear, qualityName, forceShowSDR); drLbl != "" && !qualityLabelDuplicatesDR(tierLabel, drLbl) {
		parts = append(parts, drLbl)
	}
	if br := formatQualityBitrate(bitrate); br != "" {
		parts = append(parts, br)
	}
	if sz := formatQualityBytes(bytes); sz != "" {
		if isRemote {
			parts = append(parts, "预计 "+sz)
		} else {
			parts = append(parts, sz)
		}
	}
	if len(parts) == 0 {
		return "未知规格"
	}
	return strings.Join(parts, " · ")
}

func formatXDetailSpec(
	hlsOnly bool,
	qualityName, gear string,
	w, h int,
	codec string,
	fps int,
	bitrate, bytes int64,
	durSec int,
	includeDuration bool,
	isRemote bool,
) string {
	var parts []string
	if hlsOnly {
		parts = append(parts, "仅 HLS 分段流")
	} else {
		parts = append(parts, "MP4")
	}
	if lbl := firstNonEmptyStr(sanitizeQualityLabel(qualityName), sanitizeQualityLabel(gear)); lbl != "" && !qualityLabelDuplicatesDims(lbl, w, h) {
		parts = append(parts, lbl)
	}
	if dims := formatVideoDims(w, h); dims != "" {
		parts = append(parts, dims)
	}
	if c := formatQualityCodecLabel(0, codec, ""); c != "" {
		parts = append(parts, c)
	}
	if fr := formatQualityFrameRate(fps, ""); fr != "" {
		parts = append(parts, fr)
	}
	if br := formatQualityBitrate(bitrate); br != "" {
		parts = append(parts, br)
	}
	if sz := formatQualityBytes(bytes); sz != "" {
		if isRemote {
			parts = append(parts, "预计 "+sz)
		} else {
			parts = append(parts, sz)
		}
	}
	if includeDuration && durSec > 0 {
		if d := formatQualityDuration(durSec); d != "" {
			parts = append(parts, "时长 "+d)
		}
	}
	return strings.Join(parts, " · ")
}

func compareQualityStreamSpecs(primaryDim string, local, remote qualityStreamSpec, videoDowngraded, audioDowngraded bool) []string {
	type diffEntry struct {
		dim  string
		line string
	}
	var lowers, diffs, highers []diffEntry
	var sames, extras []string

	addLower := func(dim, l, r string) {
		lowers = append(lowers, diffEntry{
			dim:  dim,
			line: fmt.Sprintf("[更低] %s：本地 %s → 源站 %s", dim, l, r),
		})
	}
	addDiff := func(dim, l, r string) {
		diffs = append(diffs, diffEntry{
			dim:  dim,
			line: fmt.Sprintf("[不同] %s：本地 %s → 源站 %s", dim, l, r),
		})
	}
	addHigher := func(dim, l, r string) {
		highers = append(highers, diffEntry{
			dim:  dim,
			line: fmt.Sprintf("[更高] %s：本地 %s → 源站 %s", dim, l, r),
		})
	}
	addSame := func(dim, val string) {
		if val != "" {
			sames = append(sames, dim+" "+val)
		}
	}
	addExtra := func(side, dim, val string) {
		if val != "" {
			extras = append(extras, side+" "+dim+" "+val)
		}
	}

	// 1. 传输格式
	switch {
	case local.Transport != "" && remote.Transport != "":
		if local.Transport == remote.Transport {
			addSame("传输格式", local.Transport)
		} else if local.TransportRank > 0 && remote.TransportRank > 0 {
			switch {
			case remote.TransportRank < local.TransportRank:
				addLower("传输格式", local.Transport, remote.Transport)
			case remote.TransportRank > local.TransportRank:
				addHigher("传输格式", local.Transport, remote.Transport)
			default:
				addDiff("传输格式", local.Transport, remote.Transport)
			}
		} else {
			addDiff("传输格式", local.Transport, remote.Transport)
		}
	case local.Transport != "":
		addExtra("本地", "传输格式", local.Transport)
	case remote.Transport != "":
		addExtra("源站", "传输格式", remote.Transport)
	}

	// 2. 原画流 (Douyin)
	switch {
	case local.OriginalLabel != "" && remote.OriginalLabel != "":
		if local.OriginalLabel == remote.OriginalLabel {
			addSame("原画流", local.OriginalLabel)
		} else if local.OriginalRank > 0 && remote.OriginalRank > 0 {
			switch {
			case remote.OriginalRank < local.OriginalRank:
				addLower("原画流", local.OriginalLabel, remote.OriginalLabel)
			case remote.OriginalRank > local.OriginalRank:
				addHigher("原画流", local.OriginalLabel, remote.OriginalLabel)
			default:
				addDiff("原画流", local.OriginalLabel, remote.OriginalLabel)
			}
		} else {
			addDiff("原画流", local.OriginalLabel, remote.OriginalLabel)
		}
	case local.OriginalLabel != "":
		addExtra("本地", "原画流", local.OriginalLabel)
	case remote.OriginalLabel != "":
		addExtra("源站", "原画流", remote.OriginalLabel)
	}

	// 3. 分辨率
	lDims := formatVideoDims(local.Width, local.Height)
	rDims := formatVideoDims(remote.Width, remote.Height)
	switch {
	case lDims != "" && rDims != "":
		if lDims == rDims {
			addSame("分辨率", lDims)
		} else if local.UseBiliPixels || remote.UseBiliPixels {
			lpt := site.BilibiliPixelTier(local.Width, local.Height)
			rpt := site.BilibiliPixelTier(remote.Width, remote.Height)
			switch {
			case lpt > 0 && rpt > 0 && rpt < lpt:
				addLower("分辨率", lDims, rDims)
			case lpt > 0 && rpt > 0 && rpt > lpt:
				addHigher("分辨率", lDims, rDims)
			case lpt > 0 && rpt > 0:
				addDiff("分辨率", lDims, rDims)
			default:
				lpx := int64(local.Width) * int64(local.Height)
				rpx := int64(remote.Width) * int64(remote.Height)
				switch {
				case rpx < lpx:
					addLower("分辨率", lDims, rDims)
				case rpx > lpx:
					addHigher("分辨率", lDims, rDims)
				default:
					addDiff("分辨率", lDims, rDims)
				}
			}
		} else {
			lpx := int64(local.Width) * int64(local.Height)
			rpx := int64(remote.Width) * int64(remote.Height)
			switch {
			case rpx < lpx:
				addLower("分辨率", lDims, rDims)
			case rpx > lpx:
				addHigher("分辨率", lDims, rDims)
			default:
				addDiff("分辨率", lDims, rDims)
			}
		}
	case lDims != "":
		addExtra("本地", "分辨率", lDims)
	case rDims != "":
		addExtra("源站", "分辨率", rDims)
	}

	// 4. 档位 / 画质档位 / 分辨率档位
	tierDim := firstNonEmptyStr(local.TierDim, remote.TierDim, "档位")
	switch {
	case local.TierLabel != "" && remote.TierLabel != "":
		if local.TierLabel == remote.TierLabel {
			addSame(tierDim, local.TierLabel)
		} else if local.TierRank > 0 && remote.TierRank > 0 {
			switch {
			case remote.TierRank < local.TierRank:
				addLower(tierDim, local.TierLabel, remote.TierLabel)
			case remote.TierRank > local.TierRank:
				addHigher(tierDim, local.TierLabel, remote.TierLabel)
			default:
				if videoDowngraded && primaryDim == "画质档位" {
					addLower(tierDim, local.TierLabel, remote.TierLabel)
				} else {
					addDiff(tierDim, local.TierLabel, remote.TierLabel)
				}
			}
		} else if videoDowngraded && (primaryDim == "画质档位" || primaryDim == "分辨率档位" || primaryDim == "原画档位") {
			addLower(tierDim, local.TierLabel, remote.TierLabel)
		} else {
			addDiff(tierDim, local.TierLabel, remote.TierLabel)
		}
	case local.TierLabel != "":
		addExtra("本地", tierDim, local.TierLabel)
	case remote.TierLabel != "":
		addExtra("源站", tierDim, remote.TierLabel)
	}

	// 5. 动态范围
	switch {
	case local.DRLabel != "" && remote.DRLabel != "":
		switch {
		case remote.DRRank < local.DRRank:
			addLower("动态范围", local.DRLabel, remote.DRLabel)
		case remote.DRRank > local.DRRank:
			addHigher("动态范围", local.DRLabel, remote.DRLabel)
		case local.DRLabel == remote.DRLabel:
			addSame("动态范围", local.DRLabel)
		default:
			addDiff("动态范围", local.DRLabel, remote.DRLabel)
		}
	case local.DRLabel != "":
		addExtra("本地", "动态范围", local.DRLabel)
	case remote.DRLabel != "":
		addExtra("源站", "动态范围", remote.DRLabel)
	}

	// 6. 编码 (neutral difference)
	switch {
	case local.Codec != "" && remote.Codec != "":
		if local.Codec == remote.Codec {
			addSame("编码", local.Codec)
		} else {
			addDiff("编码", local.Codec, remote.Codec)
		}
	case local.Codec != "":
		addExtra("本地", "编码", local.Codec)
	case remote.Codec != "":
		addExtra("源站", "编码", remote.Codec)
	}

	// 7. 帧率
	switch {
	case local.FPSLabel != "" && remote.FPSLabel != "":
		if local.FPSLabel == remote.FPSLabel {
			addSame("帧率", local.FPSLabel)
		} else if local.FPSVal > 0 && remote.FPSVal > 0 {
			switch {
			case remote.FPSVal+0.5 < local.FPSVal || (primaryDim == "帧率" && remote.FPSVal < local.FPSVal):
				addLower("帧率", local.FPSLabel, remote.FPSLabel)
			case remote.FPSVal > local.FPSVal+0.5:
				addHigher("帧率", local.FPSLabel, remote.FPSLabel)
			default:
				addDiff("帧率", local.FPSLabel, remote.FPSLabel)
			}
		} else {
			addDiff("帧率", local.FPSLabel, remote.FPSLabel)
		}
	case local.FPSLabel != "":
		addExtra("本地", "帧率", local.FPSLabel)
	case remote.FPSLabel != "":
		addExtra("源站", "帧率", remote.FPSLabel)
	}

	// 8. 码率
	switch {
	case local.BitrateLabel != "" && remote.BitrateLabel != "":
		tolPct := max(local.BitrateTolerancePct, remote.BitrateTolerancePct)
		if local.BitrateLabel == remote.BitrateLabel {
			if primaryDim == "码率" && local.Bitrate > 0 && remote.Bitrate > 0 && remote.Bitrate < local.Bitrate {
				addLower("码率", formatQualityBitrateExact(local.Bitrate), formatQualityBitrateExact(remote.Bitrate))
			} else {
				addSame("码率", local.BitrateLabel)
			}
		} else if local.Bitrate > 0 && remote.Bitrate > 0 {
			switch {
			case remote.Bitrate < local.Bitrate:
				if tolPct > 0 && primaryDim != "码率" && remote.Bitrate*100 >= local.Bitrate*(100-tolPct) {
					addDiff("码率", local.BitrateLabel, remote.BitrateLabel)
				} else {
					addLower("码率", local.BitrateLabel, remote.BitrateLabel)
				}
			case remote.Bitrate > local.Bitrate:
				if tolPct > 0 && local.Bitrate*100 >= remote.Bitrate*(100-tolPct) {
					addDiff("码率", local.BitrateLabel, remote.BitrateLabel)
				} else {
					addHigher("码率", local.BitrateLabel, remote.BitrateLabel)
				}
			default:
				addSame("码率", local.BitrateLabel)
			}
		} else {
			addDiff("码率", local.BitrateLabel, remote.BitrateLabel)
		}
	case local.BitrateLabel != "":
		addExtra("本地", "码率", local.BitrateLabel)
	case remote.BitrateLabel != "":
		addExtra("源站", "码率", remote.BitrateLabel)
	}

	// 9. 音质 (Bilibili)
	switch {
	case local.AudioDisplay != "" && remote.AudioDisplay != "":
		if !audioDowngraded && local.AudioQuality > 0 && remote.AudioQuality > 0 && local.AudioQuality == remote.AudioQuality {
			addSame("音质", firstNonEmptyStr(local.AudioBase, remote.AudioBase, local.AudioDisplay))
		} else if audioDowngraded {
			addLower("音质", local.AudioDisplay, remote.AudioDisplay)
		} else if local.AudioRank > 0 && (remote.AudioRank > 0 || remote.AudioQuality == 0) && remote.AudioRank < local.AudioRank {
			addLower("音质", local.AudioDisplay, remote.AudioDisplay)
		} else if local.AudioRank > 0 && remote.AudioRank > local.AudioRank {
			addHigher("音质", local.AudioDisplay, remote.AudioDisplay)
		} else if local.AudioDisplay == remote.AudioDisplay {
			addSame("音质", local.AudioDisplay)
		} else {
			addDiff("音质", local.AudioDisplay, remote.AudioDisplay)
		}
	case local.AudioDisplay != "":
		addExtra("本地", "音质", local.AudioDisplay)
	case remote.AudioDisplay != "":
		addExtra("源站", "音质", remote.AudioDisplay)
	}

	// 10. 文件大小 (neutral difference)
	switch {
	case local.BytesDisplay != "" && remote.BytesDisplay != "":
		if local.BytesLabel != "" && local.BytesLabel == remote.BytesLabel {
			addSame("文件大小", local.BytesLabel)
		} else {
			addDiff("文件大小", local.BytesDisplay, remote.BytesDisplay)
		}
	case local.BytesDisplay != "":
		addExtra("本地", "文件大小", local.BytesDisplay)
	case remote.BytesDisplay != "":
		addExtra("源站", "文件大小", remote.BytesDisplay)
	}

	// 11. 时长 (neutral difference, X HLS-only)
	switch {
	case local.DurationLabel != "" && remote.DurationLabel != "":
		if local.DurationLabel == remote.DurationLabel {
			addSame("时长", local.DurationLabel)
		} else {
			addDiff("时长", local.DurationLabel, remote.DurationLabel)
		}
	case local.DurationLabel != "":
		addExtra("本地", "时长", local.DurationLabel)
	case remote.DurationLabel != "":
		addExtra("源站", "时长", remote.DurationLabel)
	}

	// Promote the slot's triggering Dimension to index 0 of [更低].
	matchesPrimary := func(entryDim string) bool {
		if primaryDim == "" {
			return false
		}
		if entryDim == primaryDim {
			return true
		}
		switch primaryDim {
		case "原画档位":
			return entryDim == "原画流" || entryDim == "档位"
		case "分辨率档位", "画质档位":
			return entryDim == "档位"
		case "画质与音质":
			return entryDim == "分辨率" || entryDim == "动态范围" || entryDim == "画质档位"
		}
		return false
	}
	if len(lowers) > 1 {
		for i, e := range lowers {
			if matchesPrimary(e.dim) {
				if i > 0 {
					copy(lowers[1:i+1], lowers[0:i])
					lowers[0] = e
				}
				break
			}
		}
	}

	out := make([]string, 0, len(lowers)+len(diffs)+len(highers)+3)
	for _, e := range lowers {
		out = append(out, e.line)
	}
	for _, e := range diffs {
		out = append(out, e.line)
	}
	for _, e := range highers {
		out = append(out, e.line)
	}
	if len(lowers) == 0 {
		dim := firstNonEmptyStr(primaryDim, "清晰度")
		lfb := firstNonEmptyStr(strings.TrimSpace(local.FallbackSpec), "未知规格")
		rfb := firstNonEmptyStr(strings.TrimSpace(remote.FallbackSpec), "未知规格")
		out = append([]string{fmt.Sprintf("[更低] %s：本地 %s → 源站 %s", dim, lfb, rfb)}, out...)
	}
	if len(sames) > 0 {
		out = append(out, "相同参数："+strings.Join(sames, " · "))
	}
	if len(extras) > 0 {
		out = append(out, "补充参数："+strings.Join(extras, " · "))
	}
	return out
}

func firstNonDupQualityLabel(w, h int, candidates ...string) string {
	for _, raw := range candidates {
		if lbl := sanitizeQualityLabel(raw); lbl != "" && !qualityLabelDuplicatesDims(lbl, w, h) {
			return lbl
		}
	}
	return ""
}

func buildDouyinStreamSpec(
	qualityName, gear string,
	w, h int,
	codec string,
	fps int,
	dr string,
	forceShowSDR bool,
	bitrate, bytes int64,
	isRemote bool,
	localIsOriginal bool,
	hasRemoteOriginal bool,
	fallbackSpec string,
) qualityStreamSpec {
	isOrig := strings.EqualFold(gear, douyinOriginalGear) || (!isRemote && strings.Contains(qualityName, douyinOriginalQuality))
	tierLabel := ""
	if isOrig {
		tierLabel = douyinOriginalQuality
	} else {
		tierLabel = firstNonDupQualityLabel(w, h, qualityName, gear)
	}
	if isRemote && localIsOriginal && !hasRemoteOriginal && (tierLabel == "" || tierLabel == douyinOriginalQuality) {
		tierLabel = "转码流"
	}
	tierRank := 0
	if isOrig {
		tierRank = 100000
	} else if t := normalizedVideoResolutionTier(w, h, qualityName, gear); t > 0 {
		tierRank = t
	} else if tierLabel != "" {
		tierRank = 1
	}
	origLabel := ""
	origRank := 0
	if isRemote {
		if hasRemoteOriginal || isOrig {
			origLabel = "有"
			origRank = 2
		} else {
			origLabel = "无"
			origRank = 1
		}
	} else if isOrig {
		origLabel = "有"
		origRank = 2
	}
	sz := formatQualityBytes(bytes)
	szDisp := sz
	if isRemote && sz != "" {
		szDisp = "预计 " + sz
	}
	return qualityStreamSpec{
		OriginalLabel: origLabel,
		OriginalRank:  origRank,
		Width:         w,
		Height:        h,
		TierDim:       "档位",
		TierLabel:     tierLabel,
		TierRank:      tierRank,
		DRLabel:       formatWorkDynamicRangeDetail(dr, gear, qualityName, forceShowSDR),
		DRRank:        VideoDynamicRangeRank(dr, gear, qualityName),
		Codec:         formatQualityCodecLabel(0, codec, ""),
		FPSLabel:      formatQualityFrameRate(fps, ""),
		FPSVal:        parseQualityFrameRateValue(fps, ""),
		Bitrate:       bitrate,
		BitrateLabel:  formatQualityBitrate(bitrate),
		Bytes:         bytes,
		BytesLabel:    sz,
		BytesDisplay:  szDisp,
		FallbackSpec:  fallbackSpec,
	}
}

func buildWeiboStreamSpec(
	qualityName, gear string,
	tier, w, h int,
	codec string,
	fps int,
	dr string,
	forceShowSDR bool,
	bitrate, bytes int64,
	isRemote bool,
	primaryDim string,
	fallbackSpec string,
) qualityStreamSpec {
	tierLabel := firstNonDupQualityLabel(w, h, qualityName, gear)
	if tierLabel == "" && tier > 0 {
		tierLabel = fmt.Sprintf("%dP", tier)
	}
	tierDim := "档位"
	if primaryDim == "分辨率档位" {
		tierDim = "分辨率档位"
	}
	sz := formatQualityBytes(bytes)
	szDisp := sz
	if isRemote && sz != "" {
		szDisp = "预计 " + sz
	}
	return qualityStreamSpec{
		Width:               w,
		Height:              h,
		TierDim:             tierDim,
		TierLabel:           tierLabel,
		TierRank:            tier,
		DRLabel:             formatWorkDynamicRangeDetail(dr, gear, qualityName, forceShowSDR),
		DRRank:              VideoDynamicRangeRank(dr, gear, qualityName),
		Codec:               formatQualityCodecLabel(0, codec, ""),
		FPSLabel:            formatQualityFrameRate(fps, ""),
		FPSVal:              parseQualityFrameRateValue(fps, ""),
		Bitrate:             bitrate,
		BitrateLabel:        formatQualityBitrate(bitrate),
		BitrateTolerancePct: 5,
		Bytes:               bytes,
		BytesLabel:          sz,
		BytesDisplay:        szDisp,
		FallbackSpec:        fallbackSpec,
	}
}

func buildXStreamSpec(
	hlsOnly bool,
	qualityName, gear string,
	w, h int,
	codec string,
	fps int,
	bitrate, bytes int64,
	durSec int,
	includeDuration bool,
	isRemote bool,
	fallbackSpec string,
) qualityStreamSpec {
	transport := "MP4"
	transportRank := 2
	if hlsOnly {
		transport = "仅 HLS 分段流"
		transportRank = 1
	}
	tierLabel := firstNonDupQualityLabel(w, h, qualityName, gear)
	sz := formatQualityBytes(bytes)
	szDisp := sz
	if isRemote && sz != "" {
		szDisp = "预计 " + sz
	}
	durLabel := ""
	if includeDuration && durSec > 0 {
		durLabel = formatQualityDuration(durSec)
	}
	return qualityStreamSpec{
		Transport:     transport,
		TransportRank: transportRank,
		Width:         w,
		Height:        h,
		TierDim:       "档位",
		TierLabel:     tierLabel,
		TierRank:      normalizedVideoResolutionTier(0, 0, qualityName, gear),
		Codec:         formatQualityCodecLabel(0, codec, ""),
		FPSLabel:      formatQualityFrameRate(fps, ""),
		FPSVal:        parseQualityFrameRateValue(fps, ""),
		Bitrate:       bitrate,
		BitrateLabel:  formatQualityBitrate(bitrate),
		Bytes:         bytes,
		BytesLabel:    sz,
		BytesDisplay:  szDisp,
		DurationSec:   durSec,
		DurationLabel: durLabel,
		FallbackSpec:  fallbackSpec,
	}
}

func buildBilibiliLocalStreamSpec(
	localVideo library.PartVideoInfo,
	localAudio library.PartAudioInfo,
	audioFloor int,
	audioDowngraded bool,
	localBytes int64,
	fallbackSpec string,
) qualityStreamSpec {
	tierLabel := bilibiliQualityLabel(localVideo.Quality, localVideo.QualityName)
	if qualityLabelDuplicatesDims(tierLabel, localVideo.Width, localVideo.Height) {
		tierLabel = ""
	}
	var audioQuality, audioRank int
	var audioBase, audioDisp string
	if localAudio.Quality > 0 {
		aName, _ := site.BilibiliAudioQualityInfo(localAudio.Quality)
		audioBase = firstNonEmptyStr(sanitizeQualityLabel(localAudio.Name), aName)
		audioDisp = audioBase
		if audioDowngraded && audioFloor > 0 && audioFloor != localAudio.Quality {
			floorName, _ := site.BilibiliAudioQualityInfo(audioFloor)
			audioDisp = fmt.Sprintf("%s（最低要求 %s）", audioBase, floorName)
		}
		audioQuality = localAudio.Quality
		audioRank = site.BilibiliAudioRank(localAudio.Quality)
	} else if audioDowngraded && audioFloor > 0 {
		floorName, _ := site.BilibiliAudioQualityInfo(audioFloor)
		audioBase = floorName
		audioDisp = "最低要求 " + floorName
		audioRank = site.BilibiliAudioRank(audioFloor)
	}
	sz := formatQualityBytes(localBytes)
	return qualityStreamSpec{
		Width:         localVideo.Width,
		Height:        localVideo.Height,
		UseBiliPixels: true,
		TierDim:       "画质档位",
		TierLabel:     tierLabel,
		TierRank:      site.BilibiliQualityRank(localVideo.Quality),
		DRLabel:       formatBilibiliDynamicRangeLabel(localVideo.Quality),
		DRRank:        site.BilibiliDynamicRangeRank(localVideo.Quality),
		Codec:         formatQualityCodecLabel(localVideo.CodecID, localVideo.Codecs, ""),
		FPSLabel:      formatQualityFrameRate(0, localVideo.FrameRate),
		FPSVal:        parseQualityFrameRateValue(0, localVideo.FrameRate),
		Bitrate:       localVideo.Bitrate,
		BitrateLabel:  formatQualityBitrate(localVideo.Bitrate),
		AudioQuality:  audioQuality,
		AudioBase:     audioBase,
		AudioDisplay:  audioDisp,
		AudioRank:     audioRank,
		Bytes:         localBytes,
		BytesLabel:    sz,
		BytesDisplay:  sz,
		FallbackSpec:  fallbackSpec,
	}
}

func buildBilibiliRemoteStreamSpec(
	mode string,
	remoteVideo site.SelectedVideoStream,
	remoteAudio *site.SelectedAudioStream,
	localAudioQuality int,
	audioDowngraded bool,
	fallbackSpec string,
) qualityStreamSpec {
	transport := ""
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "dash":
		transport = "DASH"
	case "durl":
		transport = "DURL"
	}
	tierLabel := bilibiliQualityLabel(remoteVideo.Quality, remoteVideo.QualityName)
	if qualityLabelDuplicatesDims(tierLabel, remoteVideo.Width, remoteVideo.Height) {
		tierLabel = ""
	}
	var audioQuality, audioRank int
	var audioBase, audioDisp string
	if remoteAudio != nil && remoteAudio.Quality > 0 {
		aName, _ := site.BilibiliAudioQualityInfo(remoteAudio.Quality)
		audioBase = firstNonEmptyStr(sanitizeQualityLabel(remoteAudio.Name), aName)
		audioDisp = audioBase
		var aExtras []string
		if ac := formatQualityAudioCodecLabel(remoteAudio.Codecs); ac != "" {
			aExtras = append(aExtras, ac)
		}
		if ab := formatQualityBitrate(int64(remoteAudio.Bandwidth)); ab != "" {
			aExtras = append(aExtras, ab)
		}
		if len(aExtras) > 0 {
			audioDisp += fmt.Sprintf("（%s）", strings.Join(aExtras, " · "))
		}
		audioQuality = remoteAudio.Quality
		audioRank = site.BilibiliAudioRank(remoteAudio.Quality)
	} else if audioDowngraded || localAudioQuality > 0 {
		audioDisp = "无独立音轨"
	}
	return qualityStreamSpec{
		Transport:     transport,
		Width:         remoteVideo.Width,
		Height:        remoteVideo.Height,
		UseBiliPixels: true,
		TierDim:       "画质档位",
		TierLabel:     tierLabel,
		TierRank:      site.BilibiliQualityRank(remoteVideo.Quality),
		DRLabel:       formatBilibiliDynamicRangeLabel(remoteVideo.Quality),
		DRRank:        site.BilibiliDynamicRangeRank(remoteVideo.Quality),
		Codec:         formatQualityCodecLabel(remoteVideo.CodecID, remoteVideo.Codecs, remoteVideo.CodecName),
		FPSLabel:      formatQualityFrameRate(0, remoteVideo.FrameRate),
		FPSVal:        parseQualityFrameRateValue(0, remoteVideo.FrameRate),
		Bitrate:       int64(remoteVideo.Bandwidth),
		BitrateLabel:  formatQualityBitrate(int64(remoteVideo.Bandwidth)),
		AudioQuality:  audioQuality,
		AudioBase:     audioBase,
		AudioDisplay:  audioDisp,
		AudioRank:     audioRank,
		FallbackSpec:  fallbackSpec,
	}
}

func formatXHLSOnlyReason(
	slot string,
	local library.DouyinVideoInfo,
	localW, localH int,
	localBytes int64,
	localDuration int,
	remoteW, remoteH int,
	remoteQuality, remoteGear, remoteCodec string,
	remoteFPS int,
	remoteBitrate, remoteExpectedSize int64,
	remoteDuration int,
) qualityDowngradeReason {
	localSpec := "MP4"
	if dims := formatVideoDims(localW, localH); dims != "" {
		localSpec = fmt.Sprintf("MP4（%s）", dims)
	}
	remoteSpec := "仅 HLS 分段流"
	localStream := buildXStreamSpec(
		false, local.QualityName, local.Gear,
		localW, localH, local.Codec, local.FPS, local.Bitrate, localBytes,
		localDuration, true, false, localSpec,
	)
	remoteStream := buildXStreamSpec(
		true, remoteQuality, remoteGear,
		remoteW, remoteH, remoteCodec, remoteFPS, remoteBitrate, remoteExpectedSize,
		remoteDuration, true, true, remoteSpec,
	)
	return qualityDowngradeReason{
		Slot:       firstNonEmptyStr(slot, "视频"),
		Dimension:  "传输格式",
		LocalSpec:  localSpec,
		RemoteSpec: remoteSpec,
		LocalDetail: formatXDetailSpec(
			false, local.QualityName, local.Gear,
			localW, localH, local.Codec, local.FPS, local.Bitrate, localBytes,
			localDuration, true, false,
		),
		RemoteDetail: formatXDetailSpec(
			true, remoteQuality, remoteGear,
			remoteW, remoteH, remoteCodec, remoteFPS, remoteBitrate, remoteExpectedSize,
			remoteDuration, true, true,
		),
		DiffLines: compareQualityStreamSpecs("传输格式", localStream, remoteStream, true, false),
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

func bilibiliQualityLabel(qn int, name string) string {
	if lbl := sanitizeQualityLabel(name); lbl != "" {
		return lbl
	}
	if qn > 0 {
		return site.BilibiliQualityName(qn)
	}
	return ""
}

func formatBilibiliVideoSpec(qn int, name string, w, h int) string {
	lbl := bilibiliQualityLabel(qn, name)
	if dims := formatVideoDims(w, h); dims != "" && !qualityLabelDuplicatesDims(lbl, w, h) {
		if lbl != "" {
			return lbl + " " + dims
		}
		return dims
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

func findBilibiliPartLocalBytes(local library.ItemMetadata, part library.VideoPartRecord) int64 {
	var total int64
	if part.File != "" {
		if mf, ok := findMediaFileByPath(local.Media, part.File); ok && mf.Bytes > 0 {
			total += mf.Bytes
		}
	}
	if part.Audio.SavedAs != "" && part.Audio.SavedAs != part.File {
		if amf, ok := findMediaFileByPath(local.Media, part.Audio.SavedAs); ok && amf.Bytes > 0 {
			total += amf.Bytes
		}
	}
	return total
}

func formatBilibiliLocalDetailSpec(
	localVideo library.PartVideoInfo,
	localAudio library.PartAudioInfo,
	audioFloor int,
	audioDowngraded bool,
	localBytes int64,
) string {
	var parts []string
	tierLabel := bilibiliQualityLabel(localVideo.Quality, localVideo.QualityName)
	if tierLabel != "" && !qualityLabelDuplicatesDims(tierLabel, localVideo.Width, localVideo.Height) {
		parts = append(parts, tierLabel)
	}
	if dims := formatVideoDims(localVideo.Width, localVideo.Height); dims != "" {
		parts = append(parts, dims)
	}
	if c := formatQualityCodecLabel(localVideo.CodecID, localVideo.Codecs, ""); c != "" {
		parts = append(parts, c)
	}
	if fr := formatQualityFrameRate(0, localVideo.FrameRate); fr != "" {
		parts = append(parts, fr)
	}
	if dr := formatBilibiliDynamicRangeLabel(localVideo.Quality); dr != "" && !qualityLabelDuplicatesDR(tierLabel, dr) {
		parts = append(parts, dr)
	}
	if br := formatQualityBitrate(localVideo.Bitrate); br != "" {
		parts = append(parts, br)
	}
	if localAudio.Quality > 0 {
		aName, _ := site.BilibiliAudioQualityInfo(localAudio.Quality)
		aLbl := firstNonEmptyStr(sanitizeQualityLabel(localAudio.Name), aName)
		if audioDowngraded && audioFloor > 0 && audioFloor != localAudio.Quality {
			floorName, _ := site.BilibiliAudioQualityInfo(audioFloor)
			aLbl = fmt.Sprintf("%s（最低要求 %s）", aLbl, floorName)
		}
		parts = append(parts, "音轨："+aLbl)
	} else if audioDowngraded && audioFloor > 0 {
		floorName, _ := site.BilibiliAudioQualityInfo(audioFloor)
		parts = append(parts, "音轨：最低要求 "+floorName)
	}
	if sz := formatQualityBytes(localBytes); sz != "" {
		parts = append(parts, sz)
	}
	if len(parts) == 0 {
		return "未知规格"
	}
	return strings.Join(parts, " · ")
}

func formatBilibiliRemoteDetailSpec(
	mode string,
	remoteVideo site.SelectedVideoStream,
	remoteAudio *site.SelectedAudioStream,
	localAudioQuality int,
	audioDowngraded bool,
) string {
	var parts []string
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "dash":
		parts = append(parts, "DASH")
	case "durl":
		parts = append(parts, "DURL")
	}
	tierLabel := bilibiliQualityLabel(remoteVideo.Quality, remoteVideo.QualityName)
	if tierLabel != "" && !qualityLabelDuplicatesDims(tierLabel, remoteVideo.Width, remoteVideo.Height) {
		parts = append(parts, tierLabel)
	}
	if dims := formatVideoDims(remoteVideo.Width, remoteVideo.Height); dims != "" {
		parts = append(parts, dims)
	}
	if c := formatQualityCodecLabel(remoteVideo.CodecID, remoteVideo.Codecs, remoteVideo.CodecName); c != "" {
		parts = append(parts, c)
	}
	if fr := formatQualityFrameRate(0, remoteVideo.FrameRate); fr != "" {
		parts = append(parts, fr)
	}
	if dr := formatBilibiliDynamicRangeLabel(remoteVideo.Quality); dr != "" && !qualityLabelDuplicatesDR(tierLabel, dr) {
		parts = append(parts, dr)
	}
	if br := formatQualityBitrate(int64(remoteVideo.Bandwidth)); br != "" {
		parts = append(parts, br)
	}
	if remoteAudio != nil && remoteAudio.Quality > 0 {
		aName, _ := site.BilibiliAudioQualityInfo(remoteAudio.Quality)
		aLbl := firstNonEmptyStr(sanitizeQualityLabel(remoteAudio.Name), aName)
		var aExtras []string
		if ac := formatQualityAudioCodecLabel(remoteAudio.Codecs); ac != "" {
			aExtras = append(aExtras, ac)
		}
		if ab := formatQualityBitrate(int64(remoteAudio.Bandwidth)); ab != "" {
			aExtras = append(aExtras, ab)
		}
		if len(aExtras) > 0 {
			aLbl += fmt.Sprintf("（%s）", strings.Join(aExtras, " · "))
		}
		parts = append(parts, "音轨："+aLbl)
	} else if strings.EqualFold(strings.TrimSpace(mode), "dash") || audioDowngraded || localAudioQuality > 0 {
		parts = append(parts, "音轨：无独立音轨")
	}
	if len(parts) == 0 {
		return "未知规格"
	}
	return strings.Join(parts, " · ")
}

func bilibiliPartDowngradeReason(
	pageNum int,
	localVideo library.PartVideoInfo,
	localAudio library.PartAudioInfo,
	localBytes int64,
	remoteMode string,
	remoteVideo site.SelectedVideoStream,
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
	localDetail := formatBilibiliLocalDetailSpec(localVideo, localAudio, audioFloor, audioDowngraded, localBytes)
	remoteDetail := formatBilibiliRemoteDetailSpec(remoteMode, remoteVideo, remoteAudio, localAudio.Quality, audioDowngraded)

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
		localSpec := fmt.Sprintf("画质 %s / 音质 %s", localVidSpec, localAudioSpec)
		remoteSpec := fmt.Sprintf("画质 %s / 音质 %s", remoteVidSpec, remoteAudioSpec)
		localStream := buildBilibiliLocalStreamSpec(localVideo, localAudio, audioFloor, audioDowngraded, localBytes, localSpec)
		remoteStream := buildBilibiliRemoteStreamSpec(remoteMode, remoteVideo, remoteAudio, localAudio.Quality, audioDowngraded, remoteSpec)
		return qualityDowngradeReason{
			Slot:         slot,
			Dimension:    "画质与音质",
			LocalSpec:    localSpec,
			RemoteSpec:   remoteSpec,
			LocalDetail:  localDetail,
			RemoteDetail: remoteDetail,
			DiffLines:    compareQualityStreamSpecs("画质与音质", localStream, remoteStream, true, true),
		}
	case audioDowngraded:
		localStream := buildBilibiliLocalStreamSpec(localVideo, localAudio, audioFloor, audioDowngraded, localBytes, localAudioSpec)
		remoteStream := buildBilibiliRemoteStreamSpec(remoteMode, remoteVideo, remoteAudio, localAudio.Quality, audioDowngraded, remoteAudioSpec)
		return qualityDowngradeReason{
			Slot:         slot,
			Dimension:    "音质",
			LocalSpec:    localAudioSpec,
			RemoteSpec:   remoteAudioSpec,
			LocalDetail:  localDetail,
			RemoteDetail: remoteDetail,
			DiffLines:    compareQualityStreamSpecs("音质", localStream, remoteStream, false, true),
		}
	default:
		dim := bilibiliVideoDowngradeDimension(
			remoteVideo.Quality, remoteVideo.Width, remoteVideo.Height,
			localVideo.Quality, localVideo.Width, localVideo.Height,
		)
		localStream := buildBilibiliLocalStreamSpec(localVideo, localAudio, audioFloor, audioDowngraded, localBytes, localVidSpec)
		remoteStream := buildBilibiliRemoteStreamSpec(remoteMode, remoteVideo, remoteAudio, localAudio.Quality, audioDowngraded, remoteVidSpec)
		return qualityDowngradeReason{
			Slot:         slot,
			Dimension:    dim,
			LocalSpec:    localVidSpec,
			RemoteSpec:   remoteVidSpec,
			LocalDetail:  localDetail,
			RemoteDetail: remoteDetail,
			DiffLines:    compareQualityStreamSpecs(dim, localStream, remoteStream, videoDowngraded, false),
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
		summary := fmt.Sprintf("%s：本地 %s → 源站 %s，%s",
			slotDimensionHeadline(r.Slot, r.Dimension),
			r.LocalSpec,
			r.RemoteSpec,
			keepSuffix,
		)
		if len(r.DiffLines) > 0 {
			return summary + "\n" + strings.Join(r.DiffLines, "\n")
		}
		localDetail := firstNonEmptyStr(strings.TrimSpace(r.LocalDetail), strings.TrimSpace(r.LocalSpec), "未知规格")
		remoteDetail := firstNonEmptyStr(strings.TrimSpace(r.RemoteDetail), strings.TrimSpace(r.RemoteSpec), "未知规格")
		return fmt.Sprintf("%s\n本地参数：%s\n源站参数：%s", summary, localDetail, remoteDetail)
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
		if len(r.DiffLines) > 0 {
			fmt.Fprintf(&b, "\n· %s（%s）\n%s", slot, dim, strings.Join(r.DiffLines, "\n"))
			continue
		}
		localDetail := firstNonEmptyStr(strings.TrimSpace(r.LocalDetail), strings.TrimSpace(r.LocalSpec), "未知规格")
		remoteDetail := firstNonEmptyStr(strings.TrimSpace(r.RemoteDetail), strings.TrimSpace(r.RemoteSpec), "未知规格")
		fmt.Fprintf(&b, "\n· %s（%s）\n本地参数：%s\n源站参数：%s", slot, dim, localDetail, remoteDetail)
	}
	if len(reasons) > limit {
		fmt.Fprintf(&b, "\n· … 另有 %d 项低于本地", len(reasons)-limit)
	}
	return b.String()
}

// FormatDowngradeDetail purely renders a structured DowngradeDetail into a
// user-facing qualityDowngradeReason (summary specs, detail specs, and
// field-by-field diff lines) with zero comparison-walk or decision logic.
func formatDowngradeDetail(d DowngradeDetail) qualityDowngradeReason {
	slot := firstNonEmptyStr(d.Slot, "视频")
	if d.HLSOnly {
		localDV := library.DouyinVideoInfo{
			QualityName: d.Local.QualityName,
			Gear:        d.Local.Gear,
			Codec:       d.Local.Codec,
			FPS:         d.Local.FPS,
			Bitrate:     d.Local.Bitrate,
		}
		return formatXHLSOnlyReason(
			slot,
			localDV,
			d.Local.Width, d.Local.Height, d.Local.Bytes, d.Local.DurationSec,
			d.Remote.Width, d.Remote.Height,
			d.Remote.QualityName, d.Remote.Gear, d.Remote.Codec,
			d.Remote.FPS, d.Remote.Bitrate, d.Remote.Bytes, d.Remote.DurationSec,
		)
	}

	bothBR := d.Local.Bitrate > 0 && d.Remote.Bitrate > 0
	if d.Site == site.Weibo {
		localTier := d.Local.Tier
		if localTier <= 0 {
			localTier = normalizedVideoResolutionTier(d.Local.Width, d.Local.Height, d.Local.QualityName, d.Local.Gear)
		}
		remoteTier := d.Remote.Tier
		if remoteTier <= 0 {
			remoteTier = normalizedVideoResolutionTier(d.Remote.Width, d.Remote.Height, d.Remote.QualityName, d.Remote.Gear)
		}
		localDR := VideoDynamicRangeRank(d.Local.DynamicRange, d.Local.Gear, d.Local.QualityName)
		remoteDR := VideoDynamicRangeRank(d.Remote.DynamicRange, d.Remote.Gear, d.Remote.QualityName)
		forceSDR := localDR > 0 || remoteDR > 0 || d.Dimension == "动态范围"
		includeBRInSpec := d.Dimension == "分辨率" && bothBR
		localSpec := formatWeiboVideoSpec(d.Local.Width, d.Local.Height, localTier, d.Local.FPS, d.Local.Bitrate, d.Local.QualityName, d.Local.Gear, d.Local.DynamicRange, d.Dimension, includeBRInSpec)
		remoteSpec := formatWeiboVideoSpec(d.Remote.Width, d.Remote.Height, remoteTier, d.Remote.FPS, d.Remote.Bitrate, d.Remote.QualityName, d.Remote.Gear, d.Remote.DynamicRange, d.Dimension, includeBRInSpec)
		localStream := buildWeiboStreamSpec(
			d.Local.QualityName, d.Local.Gear, localTier, d.Local.Width, d.Local.Height,
			d.Local.Codec, d.Local.FPS, d.Local.DynamicRange, forceSDR,
			d.Local.Bitrate, d.Local.Bytes, false, d.Dimension, localSpec,
		)
		remoteStream := buildWeiboStreamSpec(
			d.Remote.QualityName, d.Remote.Gear, remoteTier, d.Remote.Width, d.Remote.Height,
			d.Remote.Codec, d.Remote.FPS, d.Remote.DynamicRange, forceSDR,
			d.Remote.Bitrate, d.Remote.Bytes, true, d.Dimension, remoteSpec,
		)
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  d.Dimension,
			LocalSpec:  localSpec,
			RemoteSpec: remoteSpec,
			LocalDetail: formatWeiboDetailSpec(
				d.Local.QualityName, d.Local.Gear, localTier, d.Local.Width, d.Local.Height,
				d.Local.Codec, d.Local.FPS, d.Local.DynamicRange, forceSDR,
				d.Local.Bitrate, d.Local.Bytes, false,
			),
			RemoteDetail: formatWeiboDetailSpec(
				d.Remote.QualityName, d.Remote.Gear, remoteTier, d.Remote.Width, d.Remote.Height,
				d.Remote.Codec, d.Remote.FPS, d.Remote.DynamicRange, forceSDR,
				d.Remote.Bitrate, d.Remote.Bytes, true,
			),
			DiffLines: compareQualityStreamSpecs(d.Dimension, localStream, remoteStream, true, false),
		}
	}

	if d.Site == site.Douyin {
		isLocalOriginal := d.Local.HasOriginal || strings.EqualFold(d.Local.Gear, douyinOriginalGear) || strings.Contains(d.Local.QualityName, douyinOriginalQuality)
		missingOriginal := isLocalOriginal && !d.Remote.HasOriginal && !strings.EqualFold(d.Remote.Gear, douyinOriginalGear)
		forceShowSDR := VideoDynamicRangeRank(d.Local.DynamicRange, d.Local.Gear, d.Local.QualityName) > 0 ||
			VideoDynamicRangeRank(d.Remote.DynamicRange, d.Remote.Gear, d.Remote.QualityName) > 0
		localSpec := formatDouyinVideoSpec(d.Local.QualityName, d.Local.Gear, d.Local.Width, d.Local.Height, d.Local.Bitrate, bothBR, false)
		remoteSpec := formatDouyinVideoSpec(d.Remote.QualityName, d.Remote.Gear, d.Remote.Width, d.Remote.Height, d.Remote.Bitrate, bothBR, missingOriginal)
		localStream := buildDouyinStreamSpec(
			d.Local.QualityName, d.Local.Gear, d.Local.Width, d.Local.Height,
			d.Local.Codec, d.Local.FPS, d.Local.DynamicRange, forceShowSDR,
			d.Local.Bitrate, d.Local.Bytes, false, isLocalOriginal, false, localSpec,
		)
		remoteStream := buildDouyinStreamSpec(
			d.Remote.QualityName, d.Remote.Gear, d.Remote.Width, d.Remote.Height,
			d.Remote.Codec, d.Remote.FPS, d.Remote.DynamicRange, forceShowSDR,
			d.Remote.Bitrate, d.Remote.Bytes, true, isLocalOriginal, d.Remote.HasOriginal, remoteSpec,
		)
		return qualityDowngradeReason{
			Slot:       slot,
			Dimension:  d.Dimension,
			LocalSpec:  localSpec,
			RemoteSpec: remoteSpec,
			LocalDetail: formatDouyinDetailSpec(
				d.Local.QualityName, d.Local.Gear, d.Local.Width, d.Local.Height,
				d.Local.Codec, d.Local.FPS, d.Local.DynamicRange, forceShowSDR,
				d.Local.Bitrate, d.Local.Bytes, false, false,
			),
			RemoteDetail: formatDouyinDetailSpec(
				d.Remote.QualityName, d.Remote.Gear, d.Remote.Width, d.Remote.Height,
				d.Remote.Codec, d.Remote.FPS, d.Remote.DynamicRange, forceShowSDR,
				d.Remote.Bitrate, d.Remote.Bytes, true, d.Remote.HasOriginal,
			),
			DiffLines: compareQualityStreamSpecs(d.Dimension, localStream, remoteStream, true, false),
		}
	}

	includeBR := d.Dimension != "码率" && bothBR
	localSpec := formatXVideoSpec(d.Local.Width, d.Local.Height, d.Local.Bitrate, d.Dimension, includeBR)
	remoteSpec := formatXVideoSpec(d.Remote.Width, d.Remote.Height, d.Remote.Bitrate, d.Dimension, includeBR)
	localStream := buildXStreamSpec(
		false, d.Local.QualityName, d.Local.Gear, d.Local.Width, d.Local.Height,
		d.Local.Codec, d.Local.FPS, d.Local.Bitrate, d.Local.Bytes, 0, false, false, localSpec,
	)
	remoteStream := buildXStreamSpec(
		false, d.Remote.QualityName, d.Remote.Gear, d.Remote.Width, d.Remote.Height,
		d.Remote.Codec, d.Remote.FPS, d.Remote.Bitrate, d.Remote.Bytes, 0, false, true, remoteSpec,
	)
	return qualityDowngradeReason{
		Slot:       slot,
		Dimension:  d.Dimension,
		LocalSpec:  localSpec,
		RemoteSpec: remoteSpec,
		LocalDetail: formatXDetailSpec(
			false, d.Local.QualityName, d.Local.Gear, d.Local.Width, d.Local.Height,
			d.Local.Codec, d.Local.FPS, d.Local.Bitrate, d.Local.Bytes, 0, false, false,
		),
		RemoteDetail: formatXDetailSpec(
			false, d.Remote.QualityName, d.Remote.Gear, d.Remote.Width, d.Remote.Height,
			d.Remote.Codec, d.Remote.FPS, d.Remote.Bitrate, d.Remote.Bytes, 0, false, true,
		),
		DiffLines: compareQualityStreamSpecs(d.Dimension, localStream, remoteStream, true, false),
	}
}

// FormatWorkDiffDegradedError purely formats a WorkDiffReport whose Verdict is
// WorkVerdictDegraded into an ErrRemoteDegradedRefused-wrapped error.
func FormatWorkDiffDegradedError(report WorkDiffReport) error {
	if report.Verdict != WorkVerdictDegraded {
		return nil
	}
	if strings.TrimSpace(report.DegradedHardMessage) != "" {
		return wrapRemoteDegradedMsg(report.DegradedHardMessage)
	}
	if len(report.Downgrades) == 0 {
		return nil
	}
	reasons := make([]qualityDowngradeReason, 0, len(report.Downgrades))
	allHLS := true
	for _, d := range report.Downgrades {
		if !d.HLSOnly {
			allHLS = false
		}
		reasons = append(reasons, formatDowngradeDetail(d))
	}
	keepSuffix := "已保留本地原文件"
	if allHLS {
		keepSuffix = "已保留本地 MP4"
	}
	return wrapRemoteDegradedMsg(formatQualityDowngradesMessage(reasons, keepSuffix))
}

func formatLocalCachedWorkVideoSpec(siteID site.ID, dv library.DouyinVideoInfo, w, h int, bytes int64) string {
	switch siteID {
	case site.Douyin:
		return formatDouyinDetailSpec(
			dv.QualityName, dv.Gear, w, h,
			dv.Codec, dv.FPS, dv.DynamicRange, false,
			dv.Bitrate, bytes, false, false,
		)
	case site.Weibo:
		tier := normalizedVideoResolutionTier(w, h, dv.QualityName, dv.Gear)
		return formatWeiboDetailSpec(
			dv.QualityName, dv.Gear, tier, w, h,
			dv.Codec, dv.FPS, dv.DynamicRange, false,
			dv.Bitrate, bytes, false,
		)
	case site.X:
		return formatXDetailSpec(
			false, dv.QualityName, dv.Gear, w, h,
			dv.Codec, dv.FPS, dv.Bitrate, bytes, 0, false, false,
		)
	default:
		return formatDouyinDetailSpec(
			dv.QualityName, dv.Gear, w, h,
			dv.Codec, dv.FPS, dv.DynamicRange, false,
			dv.Bitrate, bytes, false, false,
		)
	}
}

// FormatLocalCachedQualityLines builds a concise read-only snapshot of locally
// cached video/part/page parameters from ItemMetadata for display on historical
// pre-update degraded task records that did not persist remote comparison lines.
func FormatLocalCachedQualityLines(local library.ItemMetadata) []string {
	siteID := site.ID(strings.ToLower(strings.TrimSpace(local.Site)))
	if len(local.Parts) > 0 {
		limit := len(local.Parts)
		if limit > maxLegacyLocalParamLines {
			limit = maxLegacyLocalParamLines
		}
		out := make([]string, 0, limit+1)
		for i := 0; i < limit; i++ {
			part := local.Parts[i]
			pageNum := part.Page
			if pageNum <= 0 {
				pageNum = i + 1
			}
			partBytes := findBilibiliPartLocalBytes(local, part)
			spec := formatBilibiliLocalDetailSpec(part.Video, part.Audio, 0, false, partBytes)
			out = append(out, fmt.Sprintf("· 分P %d：%s", pageNum, spec))
		}
		if len(local.Parts) > limit {
			out = append(out, fmt.Sprintf("· … 共 %d 个分P", len(local.Parts)))
		}
		return out
	}
	if len(local.NotePages) > 0 {
		type pageEntry struct {
			slot string
			spec string
		}
		var (
			entries     []pageEntry
			total       int
			videoCount  int
			motionCount int
		)
		for i, lp := range local.NotePages {
			hasVid := strings.TrimSpace(lp.Video) != ""
			hasMotion := strings.TrimSpace(lp.Motion) != ""
			if !hasVid && !hasMotion && lp.VideoInfo == nil {
				continue
			}
			total++
			isMotion := hasMotion && !hasVid
			if isMotion {
				motionCount++
			} else {
				videoCount++
			}
			if len(entries) >= maxLegacyLocalParamLines {
				continue
			}
			pageIdx := lp.Index
			if pageIdx <= 0 {
				pageIdx = i + 1
			}
			slot := formatNotePageSlotLabel(siteID, pageIdx, isMotion, lp.GIF)
			rel := firstNonEmptyStr(lp.Video, lp.Motion)
			var localBytes int64
			if rel != "" {
				if mf, ok := findMediaFileByPath(local.Media, rel); ok {
					localBytes = mf.Bytes
				}
			}
			fallbackW, fallbackH := lp.Width, lp.Height
			if isMotion {
				fallbackW, fallbackH = 0, 0
			}
			lw, lh := localVideoDimsForDegraded(local, lp.VideoInfo, rel, fallbackW, fallbackH)
			var dv library.DouyinVideoInfo
			if lp.VideoInfo != nil {
				dv = *lp.VideoInfo
			}
			spec := formatLocalCachedWorkVideoSpec(siteID, dv, lw, lh, localBytes)
			entries = append(entries, pageEntry{slot: slot, spec: spec})
		}
		if total > 0 {
			out := make([]string, 0, len(entries)+1)
			for _, e := range entries {
				out = append(out, fmt.Sprintf("· %s：%s", e.slot, e.spec))
			}
			if total > len(entries) {
				kindLabel := "视频/实况页"
				if motionCount == total {
					kindLabel = "实况页"
				} else if videoCount == total {
					kindLabel = "视频页"
				}
				out = append(out, fmt.Sprintf("· … 共 %d 个%s", total, kindLabel))
			}
			return out
		}
	}
	if local.DouyinVideo != nil {
		dv := *local.DouyinVideo
		rel := firstNonEmptyStr(dv.File, "video.mp4")
		var localBytes int64
		if mf, ok := findMediaFileByPath(local.Media, rel); ok {
			localBytes = mf.Bytes
		}
		lw, lh := localVideoDimsForDegraded(local, &dv, rel, 0, 0)
		spec := formatLocalCachedWorkVideoSpec(siteID, dv, lw, lh, localBytes)
		return []string{"· 视频：" + spec}
	}
	for _, mf := range local.Media {
		if mf.Role == "video" && (mf.Width > 0 || mf.Height > 0 || mf.Bytes > 0) {
			spec := formatLocalCachedWorkVideoSpec(siteID, library.DouyinVideoInfo{}, mf.Width, mf.Height, mf.Bytes)
			return []string{"· 视频：" + spec}
		}
	}
	return nil
}
