package site

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// BilibiliDefaultReferer is the standard web Referer header for Bilibili media/API requests.
const BilibiliDefaultReferer = "https://www.bilibili.com/"

// UpowerLockedMessage explains why an unpurchased charging-exclusive video cannot be cached.
const UpowerLockedMessage = "充电专属：当前登录账号未开通该 UP 主充电权益，暂不支持缓存"

// NewUpowerLockedError constructs a structured ErrKindForbidden error before playurl is requested.
func NewUpowerLockedError(endpoint string) *Error {
	return &Error{
		Site:     Bilibili,
		Kind:     ErrKindForbidden,
		Endpoint: SanitizeEndpoint(endpoint),
		Message:  UpowerLockedMessage,
	}
}

// NormalizeBilibiliImageURL upgrades scheme to HTTPS (keeping local test endpoints on http)
// and strips Bilibili CDN processing suffixes such as @100w_100h.webp / @...avif / @...jpg
// from the URL path so downloads always request the original image asset.
func NormalizeBilibiliImageURL(raw string) string {
	norm := normalizeBilibiliHTTPSURL(raw)
	if norm == "" {
		return ""
	}
	u, err := url.Parse(norm)
	if err != nil || u.Path == "" {
		return norm
	}
	lastSlash := strings.LastIndexByte(u.Path, '/')
	seg := u.Path[lastSlash+1:]
	if at := strings.IndexByte(seg, '@'); at > 0 {
		u.Path = u.Path[:lastSlash+1+at]
		u.RawPath = ""
		return u.String()
	}
	return norm
}

// HasBilibiliImageProcessingSuffix reports whether rawURL carries a Bilibili CDN
// image processing suffix (e.g. @100w_100h.webp, @...avif, @...jpg) in its path.
func HasBilibiliImageProcessingSuffix(rawURL string) bool {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return false
	}
	u, err := url.Parse(trimmed)
	if err == nil && u.Path != "" {
		lastSlash := strings.LastIndexByte(u.Path, '/')
		seg := u.Path[lastSlash+1:]
		return strings.IndexByte(seg, '@') > 0
	}
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	lastSlash := strings.LastIndexByte(trimmed, '/')
	return strings.IndexByte(trimmed[lastSlash+1:], '@') > 0
}

func normalizeBilibiliHTTPSURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "//") {
		return "https:" + raw
	}
	if strings.HasPrefix(raw, "http://") && !strings.Contains(raw, "127.0.0.1") && !strings.Contains(raw, "localhost") {
		return "https://" + strings.TrimPrefix(raw, "http://")
	}
	return raw
}

// BilibiliLiveQualityFallbackName returns the canonical Chinese live quality label when g_qn_desc is absent.
func BilibiliLiveQualityFallbackName(qn int) string {
	switch qn {
	case 30000:
		return "杜比"
	case 25000:
		return "原画真彩"
	case 20000:
		return "4K"
	case 15000:
		return "2K"
	case 10000:
		return "原画"
	case 400:
		return "蓝光"
	case 250:
		return "超清"
	case 150:
		return "高清"
	case 80:
		return "流畅"
	default:
		if qn > 0 {
			return strconv.Itoa(qn)
		}
		return ""
	}
}

// BilibiliQualityNameMap maps Bilibili qn codes to human-readable descriptions.
var BilibiliQualityNameMap = map[int]string{
	127: "8K 超高清",
	126: "杜比视界",
	125: "真彩 HDR",
	120: "4K 超清",
	116: "1080P 60帧",
	112: "1080P 高码率",
	80:  "1080P 高清",
	74:  "720P 60帧",
	64:  "720P 高清",
	32:  "480P 清晰",
	16:  "360P 流畅",
}

// BilibiliQualityName returns the label for a Bilibili video quality code.
func BilibiliQualityName(qn int) string {
	if name, ok := BilibiliQualityNameMap[qn]; ok {
		return name
	}
	return fmt.Sprintf("QN-%d", qn)
}

// BilibiliQualityRank returns a strictly monotonic rank for comparing video quality codes.
// Future quality tiers above 127 receive a strictly monotonic positive rank > BilibiliQualityRank(127).
func BilibiliQualityRank(qn int) int {
	for i, quality := range []int{16, 32, 64, 74, 80, 112, 116, 120, 125, 126, 127} {
		if qn == quality {
			return i + 1
		}
	}
	if qn > 127 {
		return 11 + (qn - 127)
	}
	return 0
}

// BilibiliPixelTier maps actual video pixel dimensions (with landscape cinema-widescreen
// handling consistent with TRACE's pixel-tier conventions) to a normalized pixel tier:
// 4320 (8K), 2160 (4K), 1440 (2K), 1080, 720, 540, 480, 360.
// Returns 0 when width or height is unavailable (<= 0).
func BilibiliPixelTier(width, height int) int {
	if width <= 0 || height <= 0 {
		return 0
	}
	shortEdge := min(width, height)
	longEdge := max(width, height)
	isLandscape := width > height
	switch {
	case shortEdge >= 4000 || (isLandscape && longEdge >= 7200 && shortEdge >= 2800):
		return 4320
	case shortEdge >= 2000 || (isLandscape && longEdge >= 3600 && shortEdge >= 1400):
		return 2160
	case shortEdge >= 1350 || (isLandscape && longEdge >= 2500 && shortEdge >= 1000):
		return 1440
	case shortEdge >= 960 || (isLandscape && longEdge >= 1800 && shortEdge >= 640):
		return 1080
	case shortEdge >= 680 || (isLandscape && longEdge >= 1200 && shortEdge >= 480):
		return 720
	case shortEdge >= 500:
		return 540
	case shortEdge >= 400:
		return 480
	default:
		return 360
	}
}

// BilibiliDynamicRangeRank returns the dynamic-range priority for a Bilibili qn code:
// Dolby Vision (126) = 2 > HDR (125) = 1 > SDR = 0.
func BilibiliDynamicRangeRank(qn int) int {
	switch qn {
	case 126:
		return 2
	case 125:
		return 1
	default:
		return 0
	}
}

// BilibiliPixelCapForTargetQn maps a capped Bilibili TargetQn to its normalized pixel-tier cap.
// Returns 0 when targetQn is uncapped (<= 0 or >= 127) or denotes a resolution-agnostic
// dynamic-range code (125/126) that falls back to BilibiliQualityRank.
func BilibiliPixelCapForTargetQn(targetQn int) int {
	switch targetQn {
	case 120:
		return 2160
	case 116, 112, 80:
		return 1080
	case 74, 64:
		return 720
	case 32:
		return 480
	case 16:
		return 360
	default:
		return 0
	}
}

func isBilibiliResolutionBucketCapQn(targetQn int) bool {
	switch targetQn {
	case 120, 116, 74, 32, 16:
		return true
	default:
		return false
	}
}

// BilibiliVideoAllowedByTargetQn reports whether a candidate video track satisfies targetQn.
// Uncapped targetQn (<= 0 or 127) allows all tracks (including future qn > 127).
func BilibiliVideoAllowedByTargetQn(qn, width, height, targetQn int) bool {
	if targetQn <= 0 || targetQn == 127 {
		return true
	}
	pt := BilibiliPixelTier(width, height)
	capPixels := BilibiliPixelCapForTargetQn(targetQn)
	if pt > 0 && capPixels > 0 {
		if pt > capPixels {
			return false
		}
		if !isBilibiliResolutionBucketCapQn(targetQn) && BilibiliQualityRank(qn) > BilibiliQualityRank(targetQn) {
			return false
		}
		return true
	}
	return BilibiliQualityRank(qn) <= BilibiliQualityRank(targetQn)
}

// BilibiliTargetQnForVideo returns the exact TargetQn hint for an already-cached video.
func BilibiliTargetQnForVideo(qn, width, height int) int {
	if qn > 0 {
		switch qn {
		case 16, 32, 64, 74, 80, 112, 116, 120, 125, 126, 127:
			return qn
		default:
			if qn > 127 {
				return qn
			}
		}
	}
	pt := BilibiliPixelTier(width, height)
	switch {
	case pt >= 4320:
		return 127
	case pt >= 1440:
		return 120
	case pt >= 1080:
		return 116
	case pt >= 720:
		return 74
	case pt >= 480:
		return 32
	case pt > 0:
		return 16
	default:
		return 127
	}
}

// BilibiliVideoRankKey is the composite ordering key for comparing Bilibili DASH video streams.
type BilibiliVideoRankKey struct {
	PixelTier    int
	DynamicRange int
	QualityRank  int
}

func inferredBilibiliPixelTierForQn(qn int) int {
	switch {
	case qn >= 127:
		return 4320
	case qn == 126 || qn == 125 || qn == 120:
		return 2160
	case qn == 116 || qn == 112 || qn == 80:
		return 1080
	case qn == 74 || qn == 64:
		return 720
	case qn == 32:
		return 480
	case qn == 16:
		return 360
	default:
		return 0
	}
}

func inferredBilibiliDynamicRangePixelTier(qns []int) int {
	maxSDR := 0
	for _, q := range qns {
		if q == 125 || q == 126 {
			continue
		}
		if pt := inferredBilibiliPixelTierForQn(q); pt > maxSDR {
			maxSDR = pt
		}
	}
	if maxSDR > 0 {
		if maxSDR > 2160 {
			return 2160
		}
		return maxSDR
	}
	return 2160
}

func advertisedBilibiliQnPixelTier(qn int, siblingQns []int) int {
	if qn == 125 || qn == 126 {
		return inferredBilibiliDynamicRangePixelTier(siblingQns)
	}
	return inferredBilibiliPixelTierForQn(qn)
}

// BilibiliTrackRankKey computes the composite rank key for a Bilibili video track.
func BilibiliTrackRankKey(qn, w, h int) BilibiliVideoRankKey {
	pt := BilibiliPixelTier(w, h)
	if pt == 0 {
		pt = inferredBilibiliPixelTierForQn(qn)
	}
	return BilibiliVideoRankKey{
		PixelTier:    pt,
		DynamicRange: BilibiliDynamicRangeRank(qn),
		QualityRank:  BilibiliQualityRank(qn),
	}
}

// CompareBilibiliVideoRankKey compares two BilibiliVideoRankKey values.
func CompareBilibiliVideoRankKey(a, b BilibiliVideoRankKey) int {
	if a.PixelTier != b.PixelTier {
		if a.PixelTier > b.PixelTier {
			return 1
		}
		return -1
	}
	if a.DynamicRange != b.DynamicRange {
		if a.DynamicRange > b.DynamicRange {
			return 1
		}
		return -1
	}
	if a.QualityRank != b.QualityRank {
		if a.QualityRank > b.QualityRank {
			return 1
		}
		return -1
	}
	return 0
}

// BilibiliCompareVideoQuality compares two video streams by actual resolution tier first
// when both have valid dimensions, then dynamic range (Dolby Vision > HDR > SDR),
// then BilibiliQualityRank (1080P60 > 1080P+ > 1080P, etc.). Falls back to BilibiliQualityRank
// when either stream lacks pixel dimensions.
func BilibiliCompareVideoQuality(aQn, aW, aH, bQn, bW, bH int) int {
	pa := BilibiliPixelTier(aW, aH)
	pb := BilibiliPixelTier(bW, bH)
	if pa > 0 && pb > 0 {
		return CompareBilibiliVideoRankKey(
			BilibiliVideoRankKey{PixelTier: pa, DynamicRange: BilibiliDynamicRangeRank(aQn), QualityRank: BilibiliQualityRank(aQn)},
			BilibiliVideoRankKey{PixelTier: pb, DynamicRange: BilibiliDynamicRangeRank(bQn), QualityRank: BilibiliQualityRank(bQn)},
		)
	}
	ra := BilibiliQualityRank(aQn)
	rb := BilibiliQualityRank(bQn)
	if ra > rb {
		return 1
	}
	if ra < rb {
		return -1
	}
	return 0
}

// BilibiliAdvertisedQnAllowedByCap reports whether an advertised qn is permitted under targetQn.
func BilibiliAdvertisedQnAllowedByCap(qn int, siblingQns []int, targetQn int) bool {
	if targetQn <= 0 || targetQn == 127 {
		return true
	}
	capPixels := BilibiliPixelCapForTargetQn(targetQn)
	if capPixels > 0 && isBilibiliResolutionBucketCapQn(targetQn) {
		if qn == 125 || qn == 126 {
			if len(siblingQns) == 0 {
				return capPixels >= 2160
			}
			return advertisedBilibiliQnPixelTier(qn, siblingQns) <= capPixels
		}
		if pt := inferredBilibiliPixelTierForQn(qn); pt > 0 {
			return pt <= capPixels
		}
	}
	return BilibiliQualityRank(qn) <= BilibiliQualityRank(targetQn)
}

// BilibiliCompareAdvertisedQn compares two advertised qn values using sibling qns to infer HDR/DoVi pixel tiers.
func BilibiliCompareAdvertisedQn(aQn, bQn int, siblingQns []int) int {
	ka := BilibiliVideoRankKey{
		PixelTier:    advertisedBilibiliQnPixelTier(aQn, siblingQns),
		DynamicRange: BilibiliDynamicRangeRank(aQn),
		QualityRank:  BilibiliQualityRank(aQn),
	}
	kb := BilibiliVideoRankKey{
		PixelTier:    advertisedBilibiliQnPixelTier(bQn, siblingQns),
		DynamicRange: BilibiliDynamicRangeRank(bQn),
		QualityRank:  BilibiliQualityRank(bQn),
	}
	return CompareBilibiliVideoRankKey(ka, kb)
}

// BilibiliBestReturnedQnForCap returns the highest target qn allowed under capQn given a
// part's recorded BestVideo and Returned quality list.
func BilibiliBestReturnedQnForCap(bestQn int, returned []int, capQn int) int {
	if bestQn <= 0 {
		return 0
	}
	if capQn <= 0 || capQn == 127 {
		return bestQn
	}
	if BilibiliAdvertisedQnAllowedByCap(bestQn, returned, capQn) {
		return bestQn
	}
	bestAllowed := 0
	for _, q := range returned {
		if q <= 0 || !BilibiliAdvertisedQnAllowedByCap(q, returned, capQn) {
			continue
		}
		if bestAllowed == 0 || BilibiliCompareAdvertisedQn(q, bestAllowed, returned) > 0 {
			bestAllowed = q
		}
	}
	if bestAllowed > 0 {
		return bestAllowed
	}
	if len(returned) > 0 {
		return 0
	}
	return capQn
}

// BilibiliCompareVideoQualityToTarget compares a cached local stream (with optional pixel dimensions)
// against an advertised target qn (from Available.BestVideo / BestReturnedQnForCap) using
// sibling returned qns to disambiguate 125 (HDR) and 126 (Dolby Vision) resolution tiers.
func BilibiliCompareVideoQualityToTarget(localQn, localW, localH, targetQn int, returned []int) int {
	if localQn == targetQn {
		return 0
	}
	isDynamicRange := func(qn int) bool {
		return qn == 125 || qn == 126
	}
	if localW > 0 && localH > 0 && (isDynamicRange(localQn) || isDynamicRange(targetQn)) {
		localPT := BilibiliPixelTier(localW, localH)
		targetPT := advertisedBilibiliQnPixelTier(targetQn, returned)
		if localPT > 0 && targetPT > 0 {
			return CompareBilibiliVideoRankKey(
				BilibiliVideoRankKey{PixelTier: localPT, DynamicRange: BilibiliDynamicRangeRank(localQn), QualityRank: BilibiliQualityRank(localQn)},
				BilibiliVideoRankKey{PixelTier: targetPT, DynamicRange: BilibiliDynamicRangeRank(targetQn), QualityRank: BilibiliQualityRank(targetQn)},
			)
		}
	}
	ra := BilibiliQualityRank(localQn)
	rb := BilibiliQualityRank(targetQn)
	if ra > rb {
		return 1
	}
	if ra < rb {
		return -1
	}
	return 0
}

// BilibiliVideoAtUnprobedCapCeiling reports whether a cached video part has unconditionally
// reached the user's configured capQn without needing a remote PlayURL probe.
func BilibiliVideoAtUnprobedCapCeiling(qn, width, height, capQn int) bool {
	if capQn <= 0 || capQn == 127 {
		return BilibiliQualityRank(qn) >= BilibiliQualityRank(127)
	}
	pt := BilibiliPixelTier(width, height)
	capPixels := BilibiliPixelCapForTargetQn(capQn)
	if pt > 0 && capPixels > 0 {
		if pt < capPixels {
			return false
		}
		if pt > capPixels {
			return true
		}
		if isBilibiliResolutionBucketCapQn(capQn) {
			return BilibiliDynamicRangeRank(qn) >= 2
		}
		return BilibiliQualityRank(qn) >= BilibiliQualityRank(capQn)
	}
	if isBilibiliResolutionBucketCapQn(capQn) {
		return BilibiliQualityRank(qn) >= BilibiliQualityRank(126)
	}
	return BilibiliQualityRank(qn) >= BilibiliQualityRank(capQn)
}

// BilibiliAdvertisedQualityExceedsLocal reports whether acceptQuality advertises a higher
// video quality than the cached local stream within capQn, without falsely flagging
// lower-resolution returned HDR/DoVi tiers that were outranked by a higher resolution.
func BilibiliAdvertisedQualityExceedsLocal(acceptQuality, returned []int, localQn, localW, localH, capQn int) bool {
	if len(acceptQuality) == 0 {
		return false
	}
	returnedSet := make(map[int]bool, len(returned))
	for _, q := range returned {
		if q > 0 {
			returnedSet[q] = true
		}
	}
	for _, q := range acceptQuality {
		if q <= 0 || q == localQn {
			continue
		}
		if !BilibiliAdvertisedQnAllowedByCap(q, acceptQuality, capQn) {
			continue
		}
		if returnedSet[q] && (q == 125 || q == 126) && localW > 0 && localH > 0 {
			continue
		}
		if BilibiliCompareVideoQualityToTarget(localQn, localW, localH, q, acceptQuality) < 0 {
			return true
		}
	}
	return false
}

// BilibiliIsPreviewDuration reports whether a playurl stream duration appears to be a
// truncated preview relative to the video part's expected duration.
func BilibiliIsPreviewDuration(planDurationSec float64, expectedDurationSec int) bool {
	return expectedDurationSec > 60 &&
		planDurationSec > 0 &&
		planDurationSec < float64(expectedDurationSec)*0.5 &&
		planDurationSec <= 390
}

// BilibiliTargetQnForSetting maps a user VideoQuality setting ("best", "2160", "1080", "720")
// or explicit qn string to the maximum Bilibili video qn allowed.
func BilibiliTargetQnForSetting(setting string) int {
	switch strings.ToLower(strings.TrimSpace(setting)) {
	case "127", "8k", "best", "":
		return 127
	case "126":
		return 126
	case "125":
		return 125
	case "120", "2160", "2160p", "4k":
		return 120
	case "116", "1080", "1080p", "1080p60":
		return 116
	case "112", "1080p+":
		return 112
	case "80":
		return 80
	case "74", "720", "720p", "720p60":
		return 74
	case "64":
		return 64
	case "32", "480", "480p":
		return 32
	case "16", "360", "360p":
		return 16
	default:
		if n, err := strconv.Atoi(strings.TrimSpace(setting)); err == nil && n > 0 {
			return n
		}
		return 127
	}
}

// BilibiliAudioQualityInfo returns the label and file extension for a Bilibili DASH audio stream ID.
func BilibiliAudioQualityInfo(id int) (name string, ext string) {
	switch id {
	case 30251:
		return "Hi-Res 无损", ".m4a"
	case 30250:
		return "杜比全景声", ".m4a"
	case 30280:
		return "192K 高音质", ".m4a"
	case 30232:
		return "132K 标准", ".m4a"
	case 30216:
		return "64K 流畅", ".m4a"
	default:
		return fmt.Sprintf("Audio-%d", id), ".m4a"
	}
}

// BilibiliAudioRank returns a strictly monotonic rank for comparing Bilibili DASH audio stream IDs.
func BilibiliAudioRank(id int) int {
	switch id {
	case 30251:
		return 5
	case 30250:
		return 4
	case 30280:
		return 3
	case 30232:
		return 2
	case 30216:
		return 1
	default:
		return 0
	}
}

// VideoQualityCeiling bounds video track selection to streams no higher than an
// already-cached local video when local exceeds the user's VideoQuality cap.
type VideoQualityCeiling struct {
	Quality int
	Width   int
	Height  int
}

// PlaySelectionOptions specifies user preferences for selecting DASH video and audio tracks.
type PlaySelectionOptions struct {
	PreferredCodec       string // "avc", "hevc", "av1"
	CodecOrder           []string
	PreferLosslessAudio  bool
	PreferDolbyAudio     bool
	TargetQn             int                  // 0 or 127 means highest available
	ExpectedDurationSec  int                  // optional part duration (seconds) for pre-download preview guard
	PreserveVideoCeiling *VideoQualityCeiling // optional exact ceiling when local already exceeds user's VideoQuality cap
}

// SelectedVideoStream holds the chosen video stream metadata and ordered candidate URLs.
type SelectedVideoStream struct {
	Quality     int      `json:"quality"`
	QualityName string   `json:"qualityName"`
	CodecID     int      `json:"codecid"`
	CodecName   string   `json:"codecName"`
	Codecs      string   `json:"codecs"`
	Width       int      `json:"width"`
	Height      int      `json:"height"`
	FrameRate   string   `json:"frameRate"`
	Bandwidth   int      `json:"bandwidth"`
	URLs        []string `json:"-"`
}

// SelectedAudioStream holds the chosen audio stream metadata and ordered candidate URLs.
type SelectedAudioStream struct {
	Quality   int      `json:"quality"`
	Name      string   `json:"name"`
	Codecs    string   `json:"codecs"`
	SavedExt  string   `json:"savedExt"`
	Bandwidth int      `json:"bandwidth"`
	URLs      []string `json:"-"`
}

// AvailableStreams records all qualities returned vs accepted by the platform for item.json and upgrade checks.
type AvailableStreams struct {
	AcceptQuality []int    `json:"acceptQuality"`
	Formats       []string `json:"formats"`
	Returned      []int    `json:"returned"`
	BestVideo     int      `json:"bestVideo"`
	BestAudio     int      `json:"bestAudio"`
	HasDolby      bool     `json:"hasDolby"`
	HasFlac       bool     `json:"hasFlac"`
	ProbedAt      string   `json:"probedAt"`
	Downgraded    bool     `json:"downgraded,omitempty"`
	DowngradeHint string   `json:"downgradeHint,omitempty"`
}

// PlayPlan contains the selected video/audio streams and full availability diagnostics.
type PlayPlan struct {
	Mode           string                `json:"mode"` // "dash" or "durl"
	Duration       float64               `json:"duration,omitempty"`
	Video          SelectedVideoStream   `json:"video"`
	FallbackVideos []SelectedVideoStream `json:"fallbackVideos,omitempty"`
	Audio          *SelectedAudioStream  `json:"audio,omitempty"`
	FallbackAudio  *SelectedAudioStream  `json:"fallbackAudio,omitempty"`
	FallbackAudios []SelectedAudioStream `json:"fallbackAudios,omitempty"`
	Available      AvailableStreams      `json:"available"`
}

// VideoStreamMatching finds the primary or same-rank fallback video stream
// matching quality, codecID, and codecs (when non-empty).
func (p PlayPlan) VideoStreamMatching(quality, codecID int, codecs string) (SelectedVideoStream, bool) {
	matches := func(v SelectedVideoStream) bool {
		if v.Quality != quality || v.CodecID != codecID {
			return false
		}
		if codecs != "" && v.Codecs != "" && v.Codecs != codecs {
			return false
		}
		return len(v.URLs) > 0
	}
	if matches(p.Video) {
		return p.Video, true
	}
	for _, fb := range p.FallbackVideos {
		if matches(fb) {
			return fb, true
		}
	}
	return SelectedVideoStream{}, false
}

// AudioStreamMatching finds the primary, compatibility AAC fallback, or
// lower-bitrate fallback DASH audio stream matching quality and codecs (when non-empty).
func (p PlayPlan) AudioStreamMatching(quality int, codecs string) (SelectedAudioStream, bool) {
	matches := func(a SelectedAudioStream) bool {
		if a.Quality != quality {
			return false
		}
		if codecs != "" && a.Codecs != "" && a.Codecs != codecs {
			return false
		}
		return len(a.URLs) > 0
	}
	if p.Audio != nil && matches(*p.Audio) {
		return *p.Audio, true
	}
	if p.FallbackAudio != nil && matches(*p.FallbackAudio) {
		return *p.FallbackAudio, true
	}
	for _, fb := range p.FallbackAudios {
		if matches(fb) {
			return fb, true
		}
	}
	return SelectedAudioStream{}, false
}

// BilibiliEffectiveAudioFloor returns the minimum acceptable Bilibili audio quality ID
// when comparing a newly planned stream against a locally cached part whose
// audio quality is localAudioID, respecting lowered user audio preferences.
func BilibiliEffectiveAudioFloor(localAudioID int, opts PlaySelectionOptions, avail AvailableStreams) int {
	if localAudioID <= 0 {
		return 0
	}
	switch localAudioID {
	case 30251:
		if opts.PreferLosslessAudio {
			return 30251
		}
		if opts.PreferDolbyAudio && avail.HasDolby {
			return 30250
		}
		return 30280
	case 30250:
		if opts.PreferDolbyAudio {
			return 30250
		}
		return 30280
	default:
		return localAudioID
	}
}
