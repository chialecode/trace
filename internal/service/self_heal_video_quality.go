package service

import (
	"context"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin"
)

var reExplicitVideoTier = regexp.MustCompile(`(?i)(?:^|[^0-9a-z])((?:2160|1440|1080|720|540|480|360)(?:p(?:50|60|120)?)?|4k|2k)(?:$|[^0-9a-z])`)

// videoQualityMetadataBackfillPass is a one-time Phase 2A offline stock
// self-heal pass: it lazily probes on-disk MP4 headers (read-only, zero
// network, zero media file rewrites) to backfill strictly missing quality
// metadata (X/Douyin FPS, Bilibili/Weibo Bitrate, Douyin notePages[].VideoInfo)
// and releases confirmed historical quality-recheck traps (Douyin gear/quality
// contradiction, Douyin legacy unknown-reason originalState, and Bilibili
// premature QualityRecheckedAt before PubTs+72h).
type videoQualityMetadataBackfillPass struct {
	fpsBackfilled       int
	bitrateBackfilled   int
	videoInfoBackfilled int
	douyinReleased      int
	biliReleased        int
	saveFailed          int
	recheckCands        map[site.ID][]library.ItemMetadata
}

func (p *videoQualityMetadataBackfillPass) Marker() string {
	return selfHealMarkerVideoQualityMetadataBackfillV1
}

func (p *videoQualityMetadataBackfillPass) Enabled(*Backend) bool {
	return true
}

func (p *videoQualityMetadataBackfillPass) Prepare(context.Context, *Backend) error {
	p.recheckCands = make(map[site.ID][]library.ItemMetadata, 2)
	return nil
}

func (p *videoQualityMetadataBackfillPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	return itemEligibleForVideoQualityMetadataBackfill(meta)
}

func (p *videoQualityMetadataBackfillPass) Apply(
	ctx context.Context,
	b *Backend,
	meta *library.ItemMetadata,
	itemCtx stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	if meta == nil || !isEligibleBaseForVideoQualitySelfHeal(*meta) {
		return stockMetadataHealApplyResult{}
	}
	if ctx != nil && ctx.Err() != nil {
		return stockMetadataHealApplyResult{}
	}

	type cachedMP4Probe struct {
		summary download.MuxTrackSummary
		ok      bool
	}
	probeCache := make(map[string]cachedMP4Probe, 4)
	probeMP4 := func(rel string) (download.MuxTrackSummary, bool) {
		if ctx != nil && ctx.Err() != nil {
			return download.MuxTrackSummary{}, false
		}
		if !isLocalMP4RelPath(rel) {
			return download.MuxTrackSummary{}, false
		}
		cleanRel := normalizeSlashRel(rel)
		if cleanRel == "" {
			return download.MuxTrackSummary{}, false
		}
		if cached, hit := probeCache[cleanRel]; hit {
			return cached.summary, cached.ok
		}
		fullPath, err := library.ResolveItemPath(meta.ItemDir, cleanRel)
		if err != nil {
			probeCache[cleanRel] = cachedMP4Probe{}
			return download.MuxTrackSummary{}, false
		}
		sum, err := download.InspectMP4StructureContext(ctx, fullPath)
		if err != nil {
			probeCache[cleanRel] = cachedMP4Probe{}
			return download.MuxTrackSummary{}, false
		}
		probeCache[cleanRel] = cachedMP4Probe{summary: sum, ok: true}
		return sum, true
	}

	var (
		changed       bool
		fpsFilled     bool
		bitrateFilled bool
		vidInfoFilled bool
		dyReleased    bool
		biliReleased  bool
		seedSite      site.ID
	)

	allowRelease := !library.IsAutoRecheckSkipped(*meta) &&
		(b == nil || (b.profile != ProfileRemote && (b.lib == nil || !b.lib.AllowMovedFiles())))
	canSeedStatus := meta.Status == "complete" || meta.Status == "partial"

	switch strings.ToLower(strings.TrimSpace(meta.Site)) {
	case string(site.X):
		if meta.DouyinVideo != nil && meta.DouyinVideo.FPS <= 0 && isLocalMP4RelPath(meta.DouyinVideo.File) {
			if sum, ok := probeMP4(meta.DouyinVideo.File); ok {
				if backfillMissingVideoInfoFields(meta.DouyinVideo, sum, false) {
					changed = true
					if meta.DouyinVideo.FPS > 0 {
						fpsFilled = true
					}
				}
			}
		}
		for i := range meta.NotePages {
			if ctx != nil && ctx.Err() != nil {
				return stockMetadataHealApplyResult{}
			}
			pg := &meta.NotePages[i]
			if pg.VideoInfo == nil || pg.VideoInfo.FPS > 0 {
				continue
			}
			rel := notePageMP4RelPath(*pg)
			if !isLocalMP4RelPath(rel) {
				continue
			}
			if sum, ok := probeMP4(rel); ok {
				if pg.VideoInfo.File == "" {
					pg.VideoInfo.File = rel
					changed = true
				}
				if backfillMissingVideoInfoFields(pg.VideoInfo, sum, false) {
					changed = true
					if pg.VideoInfo.FPS > 0 {
						fpsFilled = true
					}
				}
			}
		}

	case string(site.Douyin):
		if meta.DouyinVideo != nil {
			vi := meta.DouyinVideo
			needBug1 := allowRelease && douyinGearContradictsQualityName(vi)
			needLegacy := allowRelease && douyinVideoHasLegacyEmptyOriginalReason(vi)
			confirmedBug1 := needBug1
			if (vi.FPS <= 0 || needBug1) && isLocalMP4RelPath(vi.File) {
				if sum, ok := probeMP4(vi.File); ok {
					if needBug1 {
						if douyinBug1DisprovedByProbe(vi, sum) {
							confirmedBug1 = false
						} else if repairDouyinBug1VideoInfo(vi, sum) {
							changed = true
						}
					}
					hadZeroFPS := vi.FPS <= 0
					if backfillMissingVideoInfoFields(vi, sum, true) {
						changed = true
						if hadZeroFPS && vi.FPS > 0 {
							fpsFilled = true
						}
					}
				}
			}
			if confirmedBug1 || needLegacy {
				if resetDouyinOriginalState(vi) {
					changed = true
				}
				if clearQualityRecheckedAt(meta) {
					changed = true
				}
				dyReleased = true
				if canSeedStatus {
					seedSite = site.Douyin
				}
			}
		}
		for i := range meta.NotePages {
			if ctx != nil && ctx.Err() != nil {
				return stockMetadataHealApplyResult{}
			}
			pg := &meta.NotePages[i]
			rel := notePageMP4RelPath(*pg)
			if pg.VideoInfo == nil {
				if isDouyinNoteVideoOrMotionPage(*pg) && isLocalMP4RelPath(rel) {
					if sum, ok := probeMP4(rel); ok {
						if built := buildProbedDouyinVideoInfo(rel, sum); built != nil {
							pg.VideoInfo = built
							changed = true
							vidInfoFilled = true
							if built.FPS > 0 {
								fpsFilled = true
							}
							// Only backfill page dimensions on pure video pages, never
							// overwrite a motion page's still-image dimensions.
							if strings.EqualFold(strings.TrimSpace(pg.Kind), "video") && pg.Width <= 0 && pg.Height <= 0 && sum.Width > 0 && sum.Height > 0 {
								pg.Width = sum.Width
								pg.Height = sum.Height
							}
						}
					}
				}
				continue
			}
			vi := pg.VideoInfo
			needBug1 := allowRelease && douyinGearContradictsQualityName(vi)
			needLegacy := allowRelease && douyinVideoHasLegacyEmptyOriginalReason(vi)
			confirmedBug1 := needBug1
			if (vi.FPS <= 0 || needBug1) && isLocalMP4RelPath(rel) {
				if sum, ok := probeMP4(rel); ok {
					if vi.File == "" {
						vi.File = rel
						changed = true
					}
					if needBug1 {
						if douyinBug1DisprovedByProbe(vi, sum) {
							confirmedBug1 = false
						} else if repairDouyinBug1VideoInfo(vi, sum) {
							changed = true
						}
					}
					hadZeroFPS := vi.FPS <= 0
					if backfillMissingVideoInfoFields(vi, sum, true) {
						changed = true
						if hadZeroFPS && vi.FPS > 0 {
							fpsFilled = true
						}
					}
				}
			}
			if confirmedBug1 || needLegacy {
				if resetDouyinOriginalState(vi) {
					changed = true
				}
				if clearQualityRecheckedAt(meta) {
					changed = true
				}
				dyReleased = true
				if canSeedStatus {
					seedSite = site.Douyin
				}
			}
		}

	case string(site.Bilibili):
		if strings.EqualFold(strings.TrimSpace(meta.Kind), "video") && len(meta.Parts) > 0 {
			for i := range meta.Parts {
				if ctx != nil && ctx.Err() != nil {
					return stockMetadataHealApplyResult{}
				}
				part := &meta.Parts[i]
				if part.Video.Bitrate > 0 || !isLocalMP4RelPath(part.File) {
					continue
				}
				if sum, ok := probeMP4(part.File); ok {
					if backfillMissingBilibiliPartVideo(&part.Video, sum) {
						changed = true
						if part.Video.Bitrate > 0 {
							bitrateFilled = true
						}
					}
				}
			}
			if allowRelease && bilibiliNeedsPrematureQualityRecheckRelease(*meta) {
				if clearQualityRecheckedAt(meta) {
					changed = true
				}
				if clearStaleBilibiliRecheckCooldown(meta) {
					changed = true
				}
				biliReleased = true
				if canSeedStatus && meta.PubTs > 0 {
					cutoff := time.Unix(meta.PubTs, 0).UTC().Add(library.BilibiliCeilingMinProbeAge)
					if !itemCtx.Now.UTC().Before(cutoff) {
						seedSite = site.Bilibili
					}
				}
			}
		}

	case string(site.Weibo):
		if meta.DouyinVideo != nil && meta.DouyinVideo.Bitrate <= 0 && isLocalMP4RelPath(meta.DouyinVideo.File) {
			if sum, ok := probeMP4(meta.DouyinVideo.File); ok {
				hadZeroBitrate := meta.DouyinVideo.Bitrate <= 0
				if backfillMissingVideoInfoFields(meta.DouyinVideo, sum, true) {
					changed = true
					if hadZeroBitrate && meta.DouyinVideo.Bitrate > 0 {
						bitrateFilled = true
					}
				}
			}
		}
		for i := range meta.NotePages {
			if ctx != nil && ctx.Err() != nil {
				return stockMetadataHealApplyResult{}
			}
			pg := &meta.NotePages[i]
			if pg.VideoInfo == nil || pg.VideoInfo.Bitrate > 0 {
				continue
			}
			rel := notePageMP4RelPath(*pg)
			if !isLocalMP4RelPath(rel) {
				continue
			}
			if sum, ok := probeMP4(rel); ok {
				if pg.VideoInfo.File == "" {
					pg.VideoInfo.File = rel
					changed = true
				}
				hadZeroBitrate := pg.VideoInfo.Bitrate <= 0
				if backfillMissingVideoInfoFields(pg.VideoInfo, sum, true) {
					changed = true
					if hadZeroBitrate && pg.VideoInfo.Bitrate > 0 {
						bitrateFilled = true
					}
				}
			}
		}
	}

	if ctx != nil && ctx.Err() != nil {
		return stockMetadataHealApplyResult{}
	}
	if !changed && seedSite == "" {
		return stockMetadataHealApplyResult{}
	}
	if changed {
		meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
			At:     itemCtx.NowRFC3339,
			Action: "backfilled_video_quality_metadata",
			Reason: "启动自愈已离线补齐本地视频画质元数据或释放受阻画质复查",
		})
	}
	return stockMetadataHealApplyResult{
		Changed: changed,
		OnCommitted: func(_ context.Context, _ *Backend, saved library.ItemMetadata) {
			if fpsFilled {
				p.fpsBackfilled++
			}
			if bitrateFilled {
				p.bitrateBackfilled++
			}
			if vidInfoFilled {
				p.videoInfoBackfilled++
			}
			if dyReleased {
				p.douyinReleased++
			}
			if biliReleased {
				p.biliReleased++
			}
			if seedSite != "" {
				p.recheckCands[seedSite] = append(p.recheckCands[seedSite], saved)
			}
		},
		OnSaveFailed: func(context.Context, *Backend) {
			p.saveFailed++
		},
	}
}

func (p *videoQualityMetadataBackfillPass) Finalize(ctx context.Context, b *Backend) stockMetadataHealOutcome {
	if ctx != nil && ctx.Err() != nil {
		return stockMetadataHealOutcome{MarkDone: false}
	}
	var (
		recheckSeeded int
		enqueueFailed bool
	)
	if b != nil && b.profile != ProfileRemote && !b.lib.AllowMovedFiles() && b.queue != nil && len(p.recheckCands) > 0 {
		seeded, failed := enqueueSortedStockRecheckCandidates(
			b,
			p.Marker(),
			[]site.ID{site.Bilibili, site.Douyin},
			p.recheckCands,
		)
		recheckSeeded = seeded[site.Bilibili] + seeded[site.Douyin]
		enqueueFailed = failed
	}
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		!enqueueFailed,
		map[string]int{
			"fpsBackfilled":       p.fpsBackfilled,
			"bitrateBackfilled":   p.bitrateBackfilled,
			"videoInfoBackfilled": p.videoInfoBackfilled,
			"douyinReleased":      p.douyinReleased,
			"biliReleased":        p.biliReleased,
			"recheckSeeded":       recheckSeeded,
		},
		fmt.Sprintf(
			"fpsBackfilled=%d bitrateBackfilled=%d videoInfoBackfilled=%d douyinReleased=%d biliReleased=%d recheckSeeded=%d",
			p.fpsBackfilled, p.bitrateBackfilled, p.videoInfoBackfilled, p.douyinReleased, p.biliReleased, recheckSeeded,
		),
		p.saveFailed,
	)
}

func isEligibleBaseForVideoQualitySelfHeal(meta library.ItemMetadata) bool {
	if isLiveSelfHealItem(meta) ||
		meta.Status == "recording" ||
		meta.IsArchivedSnapshot() ||
		meta.IsSyntheticLocal() ||
		strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	return true
}

func itemEligibleForVideoQualityMetadataBackfill(meta library.ItemMetadata) bool {
	if !isEligibleBaseForVideoQualitySelfHeal(meta) {
		return false
	}
	allowRelease := !library.IsAutoRecheckSkipped(meta)
	switch strings.ToLower(strings.TrimSpace(meta.Site)) {
	case string(site.X):
		if meta.DouyinVideo != nil && meta.DouyinVideo.FPS <= 0 && isLocalMP4RelPath(meta.DouyinVideo.File) {
			return true
		}
		for _, pg := range meta.NotePages {
			if pg.VideoInfo != nil && pg.VideoInfo.FPS <= 0 && isLocalMP4RelPath(notePageMP4RelPath(pg)) {
				return true
			}
		}
		return false

	case string(site.Douyin):
		if meta.DouyinVideo != nil {
			if meta.DouyinVideo.FPS <= 0 && isLocalMP4RelPath(meta.DouyinVideo.File) {
				return true
			}
			if allowRelease && (douyinGearContradictsQualityName(meta.DouyinVideo) || douyinVideoHasLegacyEmptyOriginalReason(meta.DouyinVideo)) {
				return true
			}
		}
		for _, pg := range meta.NotePages {
			rel := notePageMP4RelPath(pg)
			if pg.VideoInfo == nil {
				if isDouyinNoteVideoOrMotionPage(pg) && isLocalMP4RelPath(rel) {
					return true
				}
				continue
			}
			if pg.VideoInfo.FPS <= 0 && isLocalMP4RelPath(rel) {
				return true
			}
			if allowRelease && (douyinGearContradictsQualityName(pg.VideoInfo) || douyinVideoHasLegacyEmptyOriginalReason(pg.VideoInfo)) {
				return true
			}
		}
		return false

	case string(site.Bilibili):
		if !strings.EqualFold(strings.TrimSpace(meta.Kind), "video") || len(meta.Parts) == 0 {
			return false
		}
		for _, part := range meta.Parts {
			if part.Video.Bitrate <= 0 && isLocalMP4RelPath(part.File) {
				return true
			}
		}
		return bilibiliNeedsPrematureQualityRecheckRelease(meta)

	case string(site.Weibo):
		if meta.DouyinVideo != nil && meta.DouyinVideo.Bitrate <= 0 && isLocalMP4RelPath(meta.DouyinVideo.File) {
			return true
		}
		for _, pg := range meta.NotePages {
			if pg.VideoInfo != nil && pg.VideoInfo.Bitrate <= 0 && isLocalMP4RelPath(notePageMP4RelPath(pg)) {
				return true
			}
		}
		return false

	default:
		return false
	}
}

func isLocalMP4RelPath(rel string) bool {
	trimmed := strings.TrimSpace(rel)
	if trimmed == "" {
		return false
	}
	switch strings.ToLower(path.Ext(trimmed)) {
	case ".mp4", ".m4v", ".mov":
		return true
	default:
		return false
	}
}

func notePageMP4RelPath(pg library.NotePageRecord) string {
	if pg.VideoInfo != nil && strings.TrimSpace(pg.VideoInfo.File) != "" {
		return strings.TrimSpace(pg.VideoInfo.File)
	}
	switch strings.ToLower(strings.TrimSpace(pg.Kind)) {
	case "video":
		return strings.TrimSpace(pg.Video)
	case "motion":
		return strings.TrimSpace(pg.Motion)
	}
	if v := strings.TrimSpace(pg.Video); v != "" {
		return v
	}
	return strings.TrimSpace(pg.Motion)
}

func isDouyinNoteVideoOrMotionPage(pg library.NotePageRecord) bool {
	switch strings.ToLower(strings.TrimSpace(pg.Kind)) {
	case "video", "motion":
		return true
	}
	return strings.TrimSpace(pg.Video) != "" || strings.TrimSpace(pg.Motion) != ""
}

func parseExplicitVideoTierToken(raw string) int {
	matches := reExplicitVideoTier.FindAllStringSubmatch(strings.ToLower(strings.TrimSpace(raw)), -1)
	best := 0
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		token := strings.ToLower(m[1])
		if idx := strings.IndexByte(token, 'p'); idx >= 0 {
			token = token[:idx]
		}
		tier := 0
		switch token {
		case "2160", "4k":
			tier = 2160
		case "1440", "2k":
			tier = 1440
		case "1080":
			tier = 1080
		case "720":
			tier = 720
		case "540":
			tier = 540
		case "480":
			tier = 480
		case "360":
			tier = 360
		}
		if tier > best {
			best = tier
		}
	}
	return best
}

func douyinGearContradictsQualityName(vi *library.DouyinVideoInfo) bool {
	if vi == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(vi.Gear), "original") ||
		strings.Contains(strings.TrimSpace(vi.QualityName), "原画") {
		return false
	}
	gearTier := parseExplicitVideoTierToken(vi.Gear)
	qualityTier := parseExplicitVideoTierToken(vi.QualityName)
	return gearTier > 0 && qualityTier > 0 && gearTier < qualityTier
}

func douyinVideoHasLegacyEmptyOriginalReason(vi *library.DouyinVideoInfo) bool {
	return vi != nil &&
		strings.EqualFold(strings.TrimSpace(vi.OriginalState), "unavailable") &&
		strings.TrimSpace(vi.OriginalStateReason) == ""
}

func bilibiliNeedsPrematureQualityRecheckRelease(meta library.ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Bilibili)) ||
		!strings.EqualFold(strings.TrimSpace(meta.Kind), "video") {
		return false
	}
	if len(meta.Parts) == 0 || meta.PubTs <= 0 || meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsAutoRecheckSkipped(meta) {
		return false
	}
	if strings.TrimSpace(meta.QualityRecheckedAt) == "" {
		return false
	}
	return !library.BilibiliAllPartsProbedAfterPublishWindow(meta)
}

func resetDouyinOriginalState(vi *library.DouyinVideoInfo) bool {
	if vi == nil {
		return false
	}
	changed := false
	if strings.TrimSpace(vi.OriginalState) != "" {
		vi.OriginalState = ""
		changed = true
	}
	if strings.TrimSpace(vi.OriginalStateReason) != "" {
		vi.OriginalStateReason = ""
		changed = true
	}
	if strings.TrimSpace(vi.OriginalStateAt) != "" {
		vi.OriginalStateAt = ""
		changed = true
	}
	if vi.OriginalRetryCount != 0 {
		vi.OriginalRetryCount = 0
		changed = true
	}
	return changed
}

func clearQualityRecheckedAt(meta *library.ItemMetadata) bool {
	if meta == nil || strings.TrimSpace(meta.QualityRecheckedAt) == "" {
		return false
	}
	meta.QualityRecheckedAt = ""
	return true
}

func douyinBug1DisprovedByProbe(vi *library.DouyinVideoInfo, sum download.MuxTrackSummary) bool {
	if vi == nil || sum.Width <= 0 || sum.Height <= 0 {
		return false
	}
	qualityTier := parseExplicitVideoTierToken(vi.QualityName)
	if qualityTier <= 0 {
		return false
	}
	probedTier, _ := douyin.ClassifyResolutionTier(sum.Width, sum.Height, vi.Gear, 0)
	return probedTier >= qualityTier
}

func repairDouyinBug1VideoInfo(vi *library.DouyinVideoInfo, sum download.MuxTrackSummary) bool {
	if vi == nil || sum.Width <= 0 || sum.Height <= 0 {
		return false
	}
	qualityTier := parseExplicitVideoTierToken(vi.QualityName)
	probedTier, probedLabel := douyin.ClassifyResolutionTier(sum.Width, sum.Height, vi.Gear, 0)
	if probedTier <= 0 || (qualityTier > 0 && probedTier >= qualityTier) {
		return false
	}
	changed := false
	if vi.Width != sum.Width || vi.Height != sum.Height {
		vi.Width = sum.Width
		vi.Height = sum.Height
		changed = true
	}
	if probedLabel != "" && vi.QualityName != probedLabel {
		vi.QualityName = probedLabel
		changed = true
	}
	return changed
}

func backfillMissingVideoInfoFields(vi *library.DouyinVideoInfo, sum download.MuxTrackSummary, fillBitrate bool) bool {
	if vi == nil {
		return false
	}
	changed := false
	if (vi.Width <= 0 || vi.Height <= 0) && sum.Width > 0 && sum.Height > 0 {
		vi.Width = sum.Width
		vi.Height = sum.Height
		changed = true
	}
	if vi.FPS <= 0 && sum.FPS > 0 {
		vi.FPS = sum.FPS
		changed = true
	}
	if fillBitrate && vi.Bitrate <= 0 && sum.Bitrate > 0 {
		vi.Bitrate = sum.Bitrate
		changed = true
	}
	if strings.TrimSpace(vi.Codec) == "" {
		if codec := normalizedVideoCodecFromMP4Summary(sum); codec != "" {
			vi.Codec = codec
			changed = true
		}
	}
	return changed
}

func buildProbedDouyinVideoInfo(rel string, sum download.MuxTrackSummary) *library.DouyinVideoInfo {
	codec := normalizedVideoCodecFromMP4Summary(sum)
	if sum.Width <= 0 && sum.Height <= 0 && sum.FPS <= 0 && sum.Bitrate <= 0 && codec == "" {
		return nil
	}
	return &library.DouyinVideoInfo{
		File:    strings.TrimSpace(rel),
		Width:   sum.Width,
		Height:  sum.Height,
		FPS:     sum.FPS,
		Bitrate: sum.Bitrate,
		Codec:   codec,
	}
}

func backfillMissingBilibiliPartVideo(pv *library.PartVideoInfo, sum download.MuxTrackSummary) bool {
	if pv == nil {
		return false
	}
	changed := false
	if pv.Bitrate <= 0 && sum.Bitrate > 0 {
		pv.Bitrate = sum.Bitrate
		changed = true
	}
	if (pv.Width <= 0 || pv.Height <= 0) && sum.Width > 0 && sum.Height > 0 {
		pv.Width = sum.Width
		pv.Height = sum.Height
		changed = true
	}
	if strings.TrimSpace(pv.FrameRate) == "" && sum.FPS > 0 {
		pv.FrameRate = strconv.Itoa(sum.FPS)
		changed = true
	}
	if strings.TrimSpace(pv.Codecs) == "" {
		if rawCodec := rawVideoCodecFromMP4Summary(sum); rawCodec != "" {
			pv.Codecs = rawCodec
			changed = true
		}
	}
	return changed
}

func rawVideoCodecFromMP4Summary(sum download.MuxTrackSummary) string {
	for i, h := range sum.Handlers {
		if h == "vide" && i < len(sum.Codecs) {
			if c := strings.TrimSpace(sum.Codecs[i]); c != "" {
				return c
			}
		}
	}
	for _, raw := range sum.Codecs {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "avc1", "avc3", "hvc1", "hev1", "av01", "vp09":
			return strings.TrimSpace(raw)
		}
	}
	return ""
}

func normalizedVideoCodecFromMP4Summary(sum download.MuxTrackSummary) string {
	raw := strings.ToLower(rawVideoCodecFromMP4Summary(sum))
	switch raw {
	case "avc1", "avc3":
		return "avc"
	case "hvc1", "hev1":
		return "hevc"
	case "av01":
		return "av1"
	default:
		return raw
	}
}
