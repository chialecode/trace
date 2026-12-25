package bilibili

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/site"
)

// QualityNameMap maps Bilibili qn codes to human-readable descriptions.
var QualityNameMap = site.BilibiliQualityNameMap

// QualityName returns the label for a Bilibili video quality code.
func QualityName(qn int) string {
	return site.BilibiliQualityName(qn)
}

// QualityRank returns a strictly monotonic rank for comparing video quality codes.
// Future quality tiers above 127 receive a strictly monotonic positive rank > QualityRank(127).
func QualityRank(qn int) int {
	return site.BilibiliQualityRank(qn)
}

// PixelTier maps actual video pixel dimensions (with landscape cinema-widescreen
// handling consistent with TRACE's pixel-tier conventions) to a normalized pixel tier:
// 4320 (8K), 2160 (4K), 1440 (2K), 1080, 720, 540, 480, 360.
// Returns 0 when width or height is unavailable (<= 0).
func PixelTier(width, height int) int {
	return site.BilibiliPixelTier(width, height)
}

// DynamicRangeRank returns the dynamic-range priority for a Bilibili qn code:
// Dolby Vision (126) = 2 > HDR (125) = 1 > SDR = 0.
func DynamicRangeRank(qn int) int {
	return site.BilibiliDynamicRangeRank(qn)
}

// PixelCapForTargetQn maps a capped Bilibili TargetQn to its normalized pixel-tier cap.
// Returns 0 when targetQn is uncapped (<= 0 or >= 127) or denotes a resolution-agnostic
// dynamic-range code (125/126) that falls back to QualityRank.
func PixelCapForTargetQn(targetQn int) int {
	return site.BilibiliPixelCapForTargetQn(targetQn)
}

// VideoAllowedByTargetQn reports whether a candidate video track satisfies targetQn.
// Uncapped targetQn (<= 0 or 127) allows all tracks (including future qn > 127).
// When width > 0 && height > 0 and targetQn maps to a pixel-tier cap (e.g. 120 -> 2160,
// 116 -> 1080, 74 -> 720), tracks are evaluated by actual pixel tier so 4K DoVi/HDR
// remain eligible under "2160" and 1080p DoVi/HDR remain eligible under "1080".
// Falls back to QualityRank(qn) <= QualityRank(targetQn) when dimensions are unavailable.
func VideoAllowedByTargetQn(qn, width, height, targetQn int) bool {
	return site.BilibiliVideoAllowedByTargetQn(qn, width, height, targetQn)
}

// TargetQnForVideo returns the exact TargetQn hint for an already-cached video
// (preserving exact non-bucket qn codes such as 80/112/64 so callers preserving a
// cached tier above the user's VideoQuality cap do not widen into higher tiers).
func TargetQnForVideo(qn, width, height int) int {
	return site.BilibiliTargetQnForVideo(qn, width, height)
}

type videoRankKey = site.BilibiliVideoRankKey

func videoTrackRankKey(qn, w, h int) videoRankKey {
	return site.BilibiliTrackRankKey(qn, w, h)
}

func compareVideoRankKey(a, b videoRankKey) int {
	return site.CompareBilibiliVideoRankKey(a, b)
}

// CompareVideoQuality compares two video streams by actual resolution tier first
// when both have valid dimensions, then dynamic range (Dolby Vision > HDR > SDR),
// then QualityRank (1080P60 > 1080P+ > 1080P, etc.). Falls back to QualityRank
// when either stream lacks pixel dimensions.
func CompareVideoQuality(aQn, aW, aH, bQn, bW, bH int) int {
	return site.BilibiliCompareVideoQuality(aQn, aW, aH, bQn, bW, bH)
}

func advertisedQnAllowedByCap(qn int, siblingQns []int, targetQn int) bool {
	return site.BilibiliAdvertisedQnAllowedByCap(qn, siblingQns, targetQn)
}

func compareAdvertisedQn(aQn, bQn int, siblingQns []int) int {
	return site.BilibiliCompareAdvertisedQn(aQn, bQn, siblingQns)
}

// BestReturnedQnForCap returns the highest target qn allowed under capQn given a
// part's recorded BestVideo and Returned quality list.
func BestReturnedQnForCap(bestQn int, returned []int, capQn int) int {
	return site.BilibiliBestReturnedQnForCap(bestQn, returned, capQn)
}

// CompareVideoQualityToTarget compares a cached local stream (with optional pixel dimensions)
// against an advertised target qn (from Available.BestVideo / BestReturnedQnForCap) using
// sibling returned qns to disambiguate 125 (HDR) and 126 (Dolby Vision) resolution tiers.
func CompareVideoQualityToTarget(localQn, localW, localH, targetQn int, returned []int) int {
	return site.BilibiliCompareVideoQualityToTarget(localQn, localW, localH, targetQn, returned)
}

// VideoAtUnprobedCapCeiling reports whether a cached video part has unconditionally
// reached the user's configured capQn without needing a remote PlayURL probe.
func VideoAtUnprobedCapCeiling(qn, width, height, capQn int) bool {
	return site.BilibiliVideoAtUnprobedCapCeiling(qn, width, height, capQn)
}

// AdvertisedQualityExceedsLocal reports whether acceptQuality advertises a higher
// video quality than the cached local stream within capQn, without falsely flagging
// lower-resolution returned HDR/DoVi tiers that were outranked by a higher resolution.
func AdvertisedQualityExceedsLocal(acceptQuality, returned []int, localQn, localW, localH, capQn int) bool {
	return site.BilibiliAdvertisedQualityExceedsLocal(acceptQuality, returned, localQn, localW, localH, capQn)
}

// IsPreviewDuration reports whether a playurl stream duration appears to be a
// truncated preview relative to the video part's expected duration
// (docs/research/bilibili.md §14: expected > 60s, returned > 0, < 50%, and <= 390s).
func IsPreviewDuration(planDurationSec float64, expectedDurationSec int) bool {
	return site.BilibiliIsPreviewDuration(planDurationSec, expectedDurationSec)
}

// TargetQnForSetting maps a user VideoQuality setting ("best", "2160", "1080", "720")
// or explicit qn string to the maximum Bilibili video qn allowed.
func TargetQnForSetting(setting string) int {
	return site.BilibiliTargetQnForSetting(setting)
}

// AudioQualityInfo returns the label and file extension for a Bilibili DASH audio stream ID.
func AudioQualityInfo(id int) (name string, ext string) {
	return site.BilibiliAudioQualityInfo(id)
}

// VideoQualityCeiling aliases site.VideoQualityCeiling.
type VideoQualityCeiling = site.VideoQualityCeiling

// PlaySelectionOptions aliases site.PlaySelectionOptions.
type PlaySelectionOptions = site.PlaySelectionOptions

// SelectedVideoStream aliases site.SelectedVideoStream.
type SelectedVideoStream = site.SelectedVideoStream

// SelectedAudioStream aliases site.SelectedAudioStream.
type SelectedAudioStream = site.SelectedAudioStream

// AvailableStreams aliases site.AvailableStreams.
type AvailableStreams = site.AvailableStreams

// PlayPlan aliases site.PlayPlan.
type PlayPlan = site.PlayPlan

type rawDashTrack struct {
	ID        int      `json:"id"`
	BaseURL   string   `json:"baseUrl"`
	BaseURL2  string   `json:"base_url"`
	BackupURL []string `json:"backupUrl"`
	Backup2   []string `json:"backup_url"`
	Bandwidth int      `json:"bandwidth"`
	MimeType  string   `json:"mimeType"`
	Codecs    string   `json:"codecs"`
	Width     int      `json:"width"`
	Height    int      `json:"height"`
	FrameRate string   `json:"frameRate"`
	Frame2    string   `json:"frame_rate"`
	CodecID   int      `json:"codecid"`
}

type rawSupportFormat struct {
	Quality        int      `json:"quality"`
	Format         string   `json:"format"`
	NewDescription string   `json:"new_description"`
	DisplayDesc    string   `json:"display_desc"`
	Codecs         []string `json:"codecs"`
	NeedLogin      flexBool `json:"need_login"`
	NeedVIP        flexBool `json:"need_vip"`
}

// PlayURL fetches /x/player/wbi/playurl and builds a PlayPlan according to opts.
func (c *Client) PlayURL(ctx context.Context, bvid string, cid int64, opts PlaySelectionOptions) (PlayPlan, error) {
	if err := c.RequireAuth("/x/player/wbi/playurl"); err != nil {
		return PlayPlan{}, err
	}
	if bvid == "" || cid <= 0 {
		return PlayPlan{}, &SiteError{
			Site:    site.Bilibili,
			Kind:    ErrKindBadRequest,
			Message: "获取播放地址需要有效的 bvid 与 cid",
		}
	}

	targetQn := opts.TargetQn
	if targetQn <= 0 {
		targetQn = 127
	}

	params := url.Values{}
	params.Set("bvid", bvid)
	params.Set("cid", strconv.FormatInt(cid, 10))
	params.Set("qn", strconv.Itoa(targetQn))
	params.Set("fnval", "4048")
	params.Set("fnver", "0")
	params.Set("fourk", "1")

	var raw struct {
		IsPreview         bool               `json:"is_preview"`
		TimeLength        int64              `json:"timelength"`
		Quality           int                `json:"quality"`
		Format            string             `json:"format"`
		AcceptFormat      string             `json:"accept_format"`
		AcceptDescription []string           `json:"accept_description"`
		AcceptQuality     []int              `json:"accept_quality"`
		SupportFormats    []rawSupportFormat `json:"support_formats"`
		Dash              *struct {
			Duration int            `json:"duration"`
			Video    []rawDashTrack `json:"video"`
			Audio    []rawDashTrack `json:"audio"`
			Dolby    *struct {
				Type  int            `json:"type"`
				Audio []rawDashTrack `json:"audio"`
			} `json:"dolby"`
			Flac *struct {
				Display bool          `json:"display"`
				Audio   *rawDashTrack `json:"audio"`
			} `json:"flac"`
		} `json:"dash"`
		Durl []struct {
			Order     int      `json:"order"`
			Length    int      `json:"length"`
			Size      int64    `json:"size"`
			URL       string   `json:"url"`
			BackupURL []string `json:"backup_url"`
		} `json:"durl"`
	}

	if err := c.doWBIGetWithReferer(ctx, "/x/player/wbi/playurl", params, &raw, c.videoReferer(bvid)); err != nil {
		return PlayPlan{}, err
	}
	if raw.IsPreview {
		return PlayPlan{}, &SiteError{Site: site.Bilibili, Kind: ErrKindUnavailable, Endpoint: "/x/player/wbi/playurl", Message: "当前账号只能获得试看，不缓存试看片段"}
	}

	formats := []string{}
	if raw.AcceptFormat != "" {
		formats = strings.Split(raw.AcceptFormat, ",")
	} else if len(raw.SupportFormats) > 0 {
		seenFmt := make(map[string]bool, len(raw.SupportFormats))
		for _, sf := range raw.SupportFormats {
			f := strings.TrimSpace(sf.Format)
			if f != "" && !seenFmt[f] {
				seenFmt[f] = true
				formats = append(formats, f)
			}
		}
	}

	avail := AvailableStreams{
		AcceptQuality: raw.AcceptQuality,
		Formats:       formats,
		ProbedAt:      c.nowFunc().UTC().Format(time.RFC3339),
	}

	// Prefer DASH tracks when present.
	if raw.Dash != nil && len(raw.Dash.Video) > 0 {
		durationSec := float64(raw.Dash.Duration)
		if raw.TimeLength > 0 {
			durationSec = float64(raw.TimeLength) / 1000.0
		}
		if IsPreviewDuration(durationSec, opts.ExpectedDurationSec) {
			return PlayPlan{}, &SiteError{
				Site:     site.Bilibili,
				Kind:     ErrKindUnavailable,
				Endpoint: "/x/player/wbi/playurl",
				Message:  fmt.Sprintf("接口返回的流时长（%.0f 秒）远短于稿件分 P 时长（%d 秒），疑似试看片段，不缓存试看片段", durationSec, opts.ExpectedDurationSec),
			}
		}

		returnedSet := make(map[int]bool)
		bestVideoQn := 0
		var bestVideoRank videoRankKey
		for _, vt := range raw.Dash.Video {
			if trackPrimaryURL(vt) == "" {
				continue
			}
			if !returnedSet[vt.ID] {
				returnedSet[vt.ID] = true
				avail.Returned = append(avail.Returned, vt.ID)
			}
			rk := videoTrackRankKey(vt.ID, vt.Width, vt.Height)
			if bestVideoQn == 0 || compareVideoRankKey(rk, bestVideoRank) > 0 {
				bestVideoQn = vt.ID
				bestVideoRank = rk
			}
		}
		sort.Sort(sort.Reverse(sort.IntSlice(avail.Returned)))
		avail.BestVideo = bestVideoQn

		hasFlac := raw.Dash.Flac != nil && raw.Dash.Flac.Audio != nil && trackPrimaryURL(*raw.Dash.Flac.Audio) != ""
		hasDolby := false
		if raw.Dash.Dolby != nil {
			for _, dt := range raw.Dash.Dolby.Audio {
				if trackPrimaryURL(dt) != "" {
					hasDolby = true
					break
				}
			}
		}
		avail.HasFlac = hasFlac
		avail.HasDolby = hasDolby

		selectedVideo, fallbackVideos := selectDashVideosOrder(raw.Dash.Video, opts.PreferredCodec, opts.TargetQn, opts.CodecOrder, opts.PreserveVideoCeiling)
		if len(selectedVideo.URLs) == 0 {
			return PlayPlan{}, &SiteError{Site: site.Bilibili, Kind: ErrKindUnavailable, Message: "接口未返回可用的视频流"}
		}
		selectedAudio, bestAudioID := selectDashAudio(raw.Dash.Audio, raw.Dash.Flac, raw.Dash.Dolby, opts)
		normalAudios := selectDashNormalAudios(raw.Dash.Audio)
		var fallbackAudio *SelectedAudioStream
		var fallbackAudios []SelectedAudioStream
		if selectedAudio != nil && (selectedAudio.Quality == 30250 || selectedAudio.Quality == 30251) {
			if len(normalAudios) > 0 {
				cp := normalAudios[0]
				fallbackAudio = &cp
				if len(normalAudios) > 1 {
					fallbackAudios = append(fallbackAudios, normalAudios[1:]...)
				}
			}
		} else if selectedAudio != nil {
			for _, cand := range normalAudios {
				if cand.Quality != selectedAudio.Quality {
					fallbackAudios = append(fallbackAudios, cand)
				}
			}
		}
		avail.BestAudio = bestAudioID

		applyPlayURLDowngrade(&avail, raw.AcceptQuality, raw.SupportFormats, returnedSet, opts.TargetQn, opts.PreserveVideoCeiling, selectedVideo)

		return PlayPlan{
			Mode:           "dash",
			Duration:       durationSec,
			Video:          selectedVideo,
			FallbackVideos: fallbackVideos,
			Audio:          selectedAudio,
			FallbackAudio:  fallbackAudio,
			FallbackAudios: fallbackAudios,
			Available:      avail,
		}, nil
	}

	// Fallback to legacy single-file DURL stream.
	if len(raw.Durl) > 0 {
		if len(raw.Durl) != 1 {
			return PlayPlan{}, &SiteError{Site: site.Bilibili, Kind: ErrKindBlocked, Message: "站点只返回了分段旧格式，无法保存为完整 MP4"}
		}
		durationSec := float64(raw.TimeLength) / 1000.0
		if durationSec <= 0 && raw.Durl[0].Length > 0 {
			durationSec = float64(raw.Durl[0].Length) / 1000.0
		}
		if IsPreviewDuration(durationSec, opts.ExpectedDurationSec) {
			return PlayPlan{}, &SiteError{
				Site:     site.Bilibili,
				Kind:     ErrKindUnavailable,
				Endpoint: "/x/player/wbi/playurl",
				Message:  fmt.Sprintf("接口返回的流时长（%.0f 秒）远短于稿件分 P 时长（%d 秒），疑似试看片段，不缓存试看片段", durationSec, opts.ExpectedDurationSec),
			}
		}
		var urls []string
		for _, d := range raw.Durl {
			if d.URL != "" {
				urls = append(urls, d.URL)
			}
			urls = append(urls, d.BackupURL...)
		}
		urls = prioritizeCDNURLs(urls)
		if len(urls) == 0 {
			return PlayPlan{}, &SiteError{
				Site:     site.Bilibili,
				Kind:     ErrKindUnavailable,
				Endpoint: "/x/player/wbi/playurl",
				Message:  "接口未返回可用的视频流地址",
			}
		}
		qn := raw.Quality
		if qn <= 0 {
			qn = 64
		}
		qnName := QualityName(qn)
		avail.Returned = []int{qn}
		avail.BestVideo = qn
		durlVideo := SelectedVideoStream{
			Quality:     qn,
			QualityName: qnName,
			CodecID:     7,
			CodecName:   "avc",
			Codecs:      "avc1",
			URLs:        urls,
		}
		applyPlayURLDowngrade(&avail, raw.AcceptQuality, raw.SupportFormats, map[int]bool{qn: true}, opts.TargetQn, opts.PreserveVideoCeiling, durlVideo)
		return PlayPlan{
			Mode:      "durl",
			Duration:  durationSec,
			Video:     durlVideo,
			Available: avail,
		}, nil
	}

	return PlayPlan{}, &SiteError{
		Site:     site.Bilibili,
		Kind:     ErrKindUnavailable,
		Endpoint: "/x/player/wbi/playurl",
		Message:  "接口未返回可用的视频流地址",
	}
}

func formatDowngradeHint(maxAccept int, selected SelectedVideoStream, supportByQn map[int]rawSupportFormat) string {
	label := QualityName(maxAccept)
	if sf, ok := supportByQn[maxAccept]; ok {
		if desc := strings.TrimSpace(sf.NewDescription); desc != "" {
			label = desc
		} else if desc := strings.TrimSpace(sf.DisplayDesc); desc != "" {
			label = desc
		}
		switch {
		case bool(sf.NeedVIP):
			return fmt.Sprintf(
				"站点列表最高画质为 %s (%d)（需要大会员），当前账号实际可获取最高画质为 %s (%d)",
				label, maxAccept,
				selected.QualityName, selected.Quality,
			)
		case bool(sf.NeedLogin):
			return fmt.Sprintf(
				"站点列表最高画质为 %s (%d)（需要登录），当前账号实际可获取最高画质为 %s (%d)",
				label, maxAccept,
				selected.QualityName, selected.Quality,
			)
		default:
			return fmt.Sprintf(
				"站点列表最高画质为 %s (%d)（当前账号暂不可获取），当前账号实际可获取最高画质为 %s (%d)",
				label, maxAccept,
				selected.QualityName, selected.Quality,
			)
		}
	}
	return fmt.Sprintf(
		"站点列表最高画质为 %s (%d)，当前账号权限实际可获取最高画质为 %s (%d)",
		label, maxAccept,
		selected.QualityName, selected.Quality,
	)
}

func buildSelectedVideoStream(chosen rawDashTrack) SelectedVideoStream {
	fr := chosen.FrameRate
	if fr == "" {
		fr = chosen.Frame2
	}
	return SelectedVideoStream{
		Quality:     chosen.ID,
		QualityName: QualityName(chosen.ID),
		CodecID:     chosen.CodecID,
		CodecName:   codecNameFromTrack(chosen),
		Codecs:      chosen.Codecs,
		Width:       chosen.Width,
		Height:      chosen.Height,
		FrameRate:   fr,
		Bandwidth:   chosen.Bandwidth,
		URLs:        collectTrackURLs(chosen),
	}
}

func selectDashVideoOrder(tracks []rawDashTrack, preferredCodec string, targetQn int, order []string, preserveCeiling *VideoQualityCeiling) SelectedVideoStream {
	primary, _ := selectDashVideosOrder(tracks, preferredCodec, targetQn, order, preserveCeiling)
	return primary
}

func selectDashVideosOrder(tracks []rawDashTrack, preferredCodec string, targetQn int, order []string, preserveCeiling *VideoQualityCeiling) (SelectedVideoStream, []SelectedVideoStream) {
	preferredCodec = strings.ToLower(strings.TrimSpace(preferredCodec))
	if preferredCodec == "" {
		preferredCodec = "avc"
	}

	var candidates []rawDashTrack
	for _, t := range tracks {
		if trackPrimaryURL(t) == "" {
			continue
		}
		if preserveCeiling != nil && preserveCeiling.Quality > 0 {
			if CompareVideoQuality(t.ID, t.Width, t.Height, preserveCeiling.Quality, preserveCeiling.Width, preserveCeiling.Height) <= 0 {
				candidates = append(candidates, t)
			}
			continue
		}
		if VideoAllowedByTargetQn(t.ID, t.Width, t.Height, targetQn) {
			candidates = append(candidates, t)
		}
	}
	if len(candidates) == 0 {
		for _, t := range tracks {
			if trackPrimaryURL(t) != "" {
				candidates = append(candidates, t)
			}
		}
	}
	if len(candidates) == 0 {
		return SelectedVideoStream{}, nil
	}

	// Sort candidates by (pixelTier, dynamicRange, QualityRank), then codec preference, then bandwidth descending.
	sort.SliceStable(candidates, func(i, j int) bool {
		ki := videoTrackRankKey(candidates[i].ID, candidates[i].Width, candidates[i].Height)
		kj := videoTrackRankKey(candidates[j].ID, candidates[j].Width, candidates[j].Height)
		if cmp := compareVideoRankKey(ki, kj); cmp != 0 {
			return cmp > 0
		}
		ci := codecOrderScore(candidates[i], preferredCodec, order)
		cj := codecOrderScore(candidates[j], preferredCodec, order)
		if ci != cj {
			return ci > cj
		}
		return candidates[i].Bandwidth > candidates[j].Bandwidth
	})

	chosen := candidates[0]
	primary := buildSelectedVideoStream(chosen)
	chosenKey := videoTrackRankKey(chosen.ID, chosen.Width, chosen.Height)

	// Keep remaining distinct-codec streams at the exact same quality rank (zero
	// resolution/dynamic-range downgrade) ordered by codec preference as fallbacks
	// when the primary fails at zero bytes or proves too short for the page.
	seenCodecs := map[string]bool{codecNameFromTrack(chosen): true}
	var fallbacks []SelectedVideoStream
	for _, cand := range candidates[1:] {
		if compareVideoRankKey(videoTrackRankKey(cand.ID, cand.Width, cand.Height), chosenKey) != 0 {
			break
		}
		cname := codecNameFromTrack(cand)
		if seenCodecs[cname] {
			continue
		}
		seenCodecs[cname] = true
		if stream := buildSelectedVideoStream(cand); len(stream.URLs) > 0 {
			fallbacks = append(fallbacks, stream)
		}
	}
	return primary, fallbacks
}

func selectDashAudio(
	normal []rawDashTrack,
	flac *struct {
		Display bool          `json:"display"`
		Audio   *rawDashTrack `json:"audio"`
	},
	dolby *struct {
		Type  int            `json:"type"`
		Audio []rawDashTrack `json:"audio"`
	},
	opts PlaySelectionOptions,
) (*SelectedAudioStream, int) {
	bestID := 0
	if opts.PreferLosslessAudio && flac != nil && flac.Audio != nil && trackPrimaryURL(*flac.Audio) != "" {
		bestID = 30251
		t := *flac.Audio
		if t.ID == 0 {
			t.ID = 30251
		}
		name, ext := AudioQualityInfo(t.ID)
		return &SelectedAudioStream{
			Quality:   t.ID,
			Name:      name,
			Codecs:    firstNonEmpty(t.Codecs, "flac"),
			SavedExt:  ext,
			Bandwidth: t.Bandwidth,
			URLs:      collectTrackURLs(t),
		}, bestID
	}

	if opts.PreferDolbyAudio && dolby != nil {
		var dolbyTracks []rawDashTrack
		for _, t := range dolby.Audio {
			if trackPrimaryURL(t) != "" {
				dolbyTracks = append(dolbyTracks, t)
			}
		}
		if len(dolbyTracks) > 0 {
			sort.SliceStable(dolbyTracks, func(i, j int) bool {
				return dolbyTracks[i].Bandwidth > dolbyTracks[j].Bandwidth
			})
			t := dolbyTracks[0]
			if t.ID == 0 {
				t.ID = 30250
			}
			bestID = t.ID
			name, ext := AudioQualityInfo(t.ID)
			return &SelectedAudioStream{
				Quality:   t.ID,
				Name:      name,
				Codecs:    firstNonEmpty(t.Codecs, "ec-3"),
				SavedExt:  ext,
				Bandwidth: t.Bandwidth,
				URLs:      collectTrackURLs(t),
			}, bestID
		}
	}

	var sorted []rawDashTrack
	for _, t := range normal {
		if trackPrimaryURL(t) != "" {
			sorted = append(sorted, t)
		}
	}
	if len(sorted) == 0 {
		return nil, bestID
	}

	sort.SliceStable(sorted, func(i, j int) bool {
		if AudioRank(sorted[i].ID) != AudioRank(sorted[j].ID) {
			return AudioRank(sorted[i].ID) > AudioRank(sorted[j].ID)
		}
		return sorted[i].Bandwidth > sorted[j].Bandwidth
	})

	chosen := sorted[0]
	if bestID == 0 {
		bestID = chosen.ID
	}
	name, ext := AudioQualityInfo(chosen.ID)
	return &SelectedAudioStream{
		Quality:   chosen.ID,
		Name:      name,
		Codecs:    firstNonEmpty(chosen.Codecs, "mp4a.40.2"),
		SavedExt:  ext,
		Bandwidth: chosen.Bandwidth,
		URLs:      collectTrackURLs(chosen),
	}, bestID
}

// selectDashNormalAudios returns all distinct standard DASH AAC audio tracks
// ordered by descending quality rank and bandwidth (keeping the highest-bitrate
// track per quality ID) so downloaders can fall back when the top bitrate's CDN
// candidates are unavailable or blocked by off-allowlist redirects.
func selectDashNormalAudios(normal []rawDashTrack) []SelectedAudioStream {
	var sorted []rawDashTrack
	for _, t := range normal {
		if trackPrimaryURL(t) != "" {
			sorted = append(sorted, t)
		}
	}
	if len(sorted) == 0 {
		return nil
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		if AudioRank(sorted[i].ID) != AudioRank(sorted[j].ID) {
			return AudioRank(sorted[i].ID) > AudioRank(sorted[j].ID)
		}
		return sorted[i].Bandwidth > sorted[j].Bandwidth
	})
	seenIDs := make(map[int]bool, len(sorted))
	out := make([]SelectedAudioStream, 0, len(sorted))
	for _, t := range sorted {
		if seenIDs[t.ID] {
			continue
		}
		urls := collectTrackURLs(t)
		if len(urls) == 0 {
			continue
		}
		seenIDs[t.ID] = true
		name, ext := AudioQualityInfo(t.ID)
		out = append(out, SelectedAudioStream{
			Quality:   t.ID,
			Name:      name,
			Codecs:    firstNonEmpty(t.Codecs, "mp4a.40.2"),
			SavedExt:  ext,
			Bandwidth: t.Bandwidth,
			URLs:      urls,
		})
	}
	return out
}

func applyPlayURLDowngrade(
	avail *AvailableStreams,
	acceptQuality []int,
	supportFormats []rawSupportFormat,
	returnedSet map[int]bool,
	targetQn int,
	preserveCeiling *VideoQualityCeiling,
	selected SelectedVideoStream,
) {
	if avail == nil {
		return
	}
	supportByQn := make(map[int]rawSupportFormat, len(supportFormats))
	advertisedQns := make([]int, 0, len(acceptQuality)+len(supportFormats))
	seenAdv := make(map[int]bool, len(acceptQuality)+len(supportFormats))
	for _, q := range acceptQuality {
		if q > 0 && !seenAdv[q] {
			seenAdv[q] = true
			advertisedQns = append(advertisedQns, q)
		}
	}
	for _, sf := range supportFormats {
		if sf.Quality > 0 {
			supportByQn[sf.Quality] = sf
			if !seenAdv[sf.Quality] {
				seenAdv[sf.Quality] = true
				advertisedQns = append(advertisedQns, sf.Quality)
			}
		}
	}

	maxAccept := 0
	for _, q := range advertisedQns {
		if returnedSet[q] {
			continue
		}
		if preserveCeiling != nil && preserveCeiling.Quality > 0 {
			if CompareVideoQualityToTarget(preserveCeiling.Quality, preserveCeiling.Width, preserveCeiling.Height, q, advertisedQns) < 0 {
				continue
			}
		} else if !advertisedQnAllowedByCap(q, advertisedQns, targetQn) {
			continue
		}
		if CompareVideoQualityToTarget(selected.Quality, selected.Width, selected.Height, q, advertisedQns) >= 0 {
			continue
		}
		if maxAccept == 0 || compareAdvertisedQn(q, maxAccept, advertisedQns) > 0 {
			maxAccept = q
		}
	}
	if maxAccept > 0 {
		avail.Downgraded = true
		avail.DowngradeHint = formatDowngradeHint(maxAccept, selected, supportByQn)
	}
}

// AudioRank returns a strictly monotonic rank for comparing Bilibili DASH audio stream IDs.
func AudioRank(id int) int {
	return site.BilibiliAudioRank(id)
}

// EffectiveAudioFloor returns the minimum acceptable Bilibili audio quality ID
// when comparing a newly planned stream against a locally cached part whose
// audio quality is localAudioID, respecting lowered user audio preferences.
func EffectiveAudioFloor(localAudioID int, opts PlaySelectionOptions, avail AvailableStreams) int {
	return site.BilibiliEffectiveAudioFloor(localAudioID, opts, avail)
}

func codecNameFromTrack(t rawDashTrack) string {
	switch t.CodecID {
	case 7:
		return "avc"
	case 12:
		return "hevc"
	case 13:
		return "av1"
	}
	cl := strings.ToLower(t.Codecs)
	switch {
	case strings.HasPrefix(cl, "avc"):
		return "avc"
	case strings.HasPrefix(cl, "hev"), strings.HasPrefix(cl, "hvc"):
		return "hevc"
	case strings.HasPrefix(cl, "av01"):
		return "av1"
	default:
		return "avc"
	}
}

func codecOrderScore(t rawDashTrack, preferred string, order []string) int {
	if len(order) == 0 {
		order = []string{preferred, "avc", "av1", "hevc"}
	}
	for i, codec := range order {
		if codecNameFromTrack(t) == codec {
			return len(order) - i
		}
	}
	return 0
}

func trackPrimaryURL(t rawDashTrack) string {
	if t.BaseURL != "" {
		return t.BaseURL
	}
	return t.BaseURL2
}

func collectTrackURLs(t rawDashTrack) []string {
	var raw []string
	if t.BaseURL != "" {
		raw = append(raw, t.BaseURL)
	}
	if t.BaseURL2 != "" && t.BaseURL2 != t.BaseURL {
		raw = append(raw, t.BaseURL2)
	}
	raw = append(raw, t.BackupURL...)
	raw = append(raw, t.Backup2...)
	return prioritizeCDNURLs(raw)
}

// prioritizeCDNURLs deduplicates URLs and puts official CDN hosts before *.mcdn.* P2P/edge nodes.
func prioritizeCDNURLs(urls []string) []string {
	seen := make(map[string]bool, len(urls))
	var official []string
	var mcdn []string
	for _, u := range urls {
		u = strings.TrimSpace(u)
		if u == "" || seen[u] {
			continue
		}
		seen[u] = true
		if isMCDNHost(u) {
			mcdn = append(mcdn, u)
		} else {
			official = append(official, u)
		}
	}
	return append(official, mcdn...)
}

func isMCDNHost(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	return strings.Contains(host, ".mcdn.") || strings.HasPrefix(host, "mcdn.")
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
