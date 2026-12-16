package download

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

const (
	douyinOriginalGear          = "original"
	douyinOriginalQuality       = "原画"
	douyinOriginalPreProbeBytes = 64 * 1024
)

func (m *Manager) executeDouyinVideoTask(ctx context.Context, t *Task, plan WorkDownloadPlan, planner WorkPlanner) (result error) {
	previous, exists, itemDir, err := m.resolveDouyinItemDir(t, "video", plan.AuthorUID, t.TargetID)
	if err != nil {
		return err
	}

	sess, err := m.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:     t,
		Plan:     plan,
		Previous: previous,
		Exists:   exists,
		ItemDir:  itemDir,
		ItemKey:  t.ItemKey,
		RawID:    t.TargetID,
	})
	if err != nil {
		return err
	}
	defer sess.Close(ctx, &result)

	prev := sess.Previous()
	cfg := sess.Settings()
	workDir := sess.WorkDir()

	title := sess.PreserveText(prev.Title, firstNonEmptyStr(plan.Title, plan.Desc, t.Title, "抖音视频 "+t.TargetID), false)
	desc := sess.PreserveText(prev.Desc, plan.Desc, false)
	canonicalURL := firstNonEmptyStr(sanitizeStoredURL(plan.CanonicalURL), "https://www.douyin.com/video/"+t.TargetID)
	t.Title = title
	t.AuthorName = firstNonEmptyStr(plan.AuthorName, t.AuthorName)
	t.AuthorFace = sanitizeStoredURL(firstNonEmptyStr(plan.AuthorFace, t.AuthorFace))
	if len(plan.CoverURLs) > 0 {
		t.CoverURL = sanitizeStoredURL(plan.CoverURLs[0])
	}
	if plan.DowngradeHint != "" {
		t.QualityHint = plan.DowngradeHint
	}

	var mediaFiles []library.MediaFile
	var missing []library.MissingRecord
	if !sess.HasProtectedLocal() {
		mediaFiles = append([]library.MediaFile(nil), prev.Media...)
		missing = append([]library.MissingRecord(nil), prev.Missing...)
	}
	durSec := plan.DurationSec
	var dvInfo *library.DouyinVideoInfo

	buildMeta := func(status string, links []library.ItemLink, mfs []library.MediaFile, miss []library.MissingRecord) library.ItemMetadata {
		return library.ItemMetadata{
			Version:  1,
			ID:       "video:" + t.TargetID,
			Site:     "douyin",
			Kind:     "video",
			Status:   status,
			Title:    title,
			Desc:     desc,
			Links:    links,
			URL:      canonicalURL,
			PubTs:    plan.PubTs,
			CachedAt: prev.CachedAt,
			Duration: durSec,
			Author: library.ItemAuthor{
				Site:     "douyin",
				UID:      plan.AuthorUID,
				UniqueID: plan.AuthorUniqueID,
				Name:     t.AuthorName,
				Face:     t.AuthorFace,
			},
			Media:        mfs,
			DouyinVideo:  dvInfo,
			Missing:      miss,
			DirectCached: true,
			Via:          m.douyinItemVia(t, prev, exists, itemDir),
		}
	}

	sess.SetPartialMetaBuilder(func(runErr error) library.ItemMetadata {
		partialMeta := buildMeta(
			"partial",
			buildSiteItemLinks(plan.Links, prev.Links),
			append([]library.MediaFile(nil), mediaFiles...),
			append([]library.MissingRecord(nil), missing...),
		)
		if !isSiteStopError(runErr) && !mediaIsValid(partialMeta, "video.mp4") {
			addMissing(&partialMeta, "video.mp4", "视频尚未完成 ("+classifyDownloadError(runErr)+")")
		}
		return partialMeta
	})

	refreshOncePlan := m.makeSinglePlanRefresher(ctx, t.TargetID, planner)

	unverifiedLocalVideo := sess.IsAutoPreserve() &&
		library.SingleVideoMediaID(prev) == "" && mediaIsValidOrLocallyModified(prev, "video.mp4")

	// 1. Cover: upgrade local .webp/.heic or lower-res cover when eligible; otherwise reuse verified local cover.
	localVideoID := library.SingleVideoMediaID(prev)
	sameVideoMediaID := localVideoID != "" &&
		library.MediaIDsMatch("douyin", localVideoID, plan.MediaID, planSingleVideoRemoteURLs(plan)...)
	localCoverPath := ""
	if sess.HasProtectedLocal() {
		for _, mf := range prev.Media {
			if mf.Role == "cover" && mediaIsValidOrLocallyModified(prev, mf.Path) {
				localCoverPath = mf.Path
				break
			}
		}
	}
	if cfg.SaveCover && len(plan.CoverURLs) > 0 {
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return fresh.CoverURLs, nil
		})
		coverMedia, cErr := sess.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
			Site:          site.Douyin,
			Role:          "cover",
			DstStem:       "cover",
			CanReuseLocal: (!sess.IsConflict() || sameVideoMediaID) && localCoverPath != "",
			AllowUpgrade:  !unverifiedLocalVideo,
			LocalRel:      localCoverPath,
			CandidateURLs: plan.CoverURLs,
			Transport:     plan.Transport,
			RefreshURLs:   refreshCover,
			UpgradeOpts:   douyinImageSlotUpgradeOptions(prev.CacheStandardVersion, plan.CoverURLs),
		})
		if cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			missing = addMissingRecord(missing, "cover", "封面保存失败 ("+classifyDownloadError(cErr)+")")
		} else if coverMedia != nil {
			mediaFiles = replaceRoleMedia(mediaFiles, "cover", *coverMedia)
			missing = clearMissingRecord(missing, "cover")
		}
	} else if sess.ShouldPreserveMonotonic() && localCoverPath != "" {
		if copied, cErr := copyLocalMediaToStageAllowModified(prev, localCoverPath, localCoverPath, "cover", workDir); cErr == nil {
			mediaFiles = append(mediaFiles, *copied)
		}
	}

	// 2. Download, upgrade, or reuse single-file video.mp4 (including bounded-memory moov relocation).
	videoMedia, vidInfo, vidDur, vErr := m.cacheDouyinVideoSlot(ctx, sess, plan, planner, unverifiedLocalVideo, refreshOncePlan)
	if vErr != nil {
		return vErr
	}
	durSec = vidDur
	dvInfo = vidInfo
	mediaFiles = mergeMediaFiles(mediaFiles, []library.MediaFile{videoMedia})
	missing = clearMissingRecord(missing, "video.mp4")

	status := "complete"
	if len(missing) > 0 {
		status = "partial"
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(missing)
	}
	meta := buildMeta(status, buildSiteItemLinks(plan.Links, sess.PreviousLinks()), mediaFiles, missing)
	stampCacheStandardAndAssets(&meta, plan.EditTs, plan.EditCount, buildPlanAssetIDs(plan))
	return sess.Commit(meta)
}

func addMissingRecord(missing []library.MissingRecord, item, reason string) []library.MissingRecord {
	missing = clearMissingRecord(missing, item)
	return append(missing, library.MissingRecord{Item: item, Reason: reason})
}

func clearMissingRecord(missing []library.MissingRecord, item string) []library.MissingRecord {
	var keep []library.MissingRecord
	for _, rec := range missing {
		if rec.Item != item {
			keep = append(keep, rec)
		}
	}
	return keep
}

func douyinTranscodeIsSameOrLower(
	prev *library.DouyinVideoInfo,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate int64,
	remoteQuality, remoteGear, remoteDR string,
) bool {
	if prev == nil {
		return false
	}
	if strings.EqualFold(prev.Gear, douyinOriginalGear) || strings.Contains(prev.QualityName, douyinOriginalQuality) {
		return !originalVideoResolutionNeedsUpgrade(
			prev.Width, prev.Height, prev.QualityName, prev.Gear,
			remoteW, remoteH, remoteQuality, remoteGear,
		)
	}
	return !videoStreamSpecsNeedUpgrade(
		prev.Width, prev.Height, prev.FPS, prev.Bitrate, prev.QualityName, prev.Gear, prev.DynamicRange,
		remoteW, remoteH, remoteFPS, remoteBitrate, remoteQuality, remoteGear, remoteDR,
		false,
	)
}

func douyinVideoIsSameOrLowerTranscode(prev *library.DouyinVideoInfo, plan WorkDownloadPlan) bool {
	return douyinTranscodeIsSameOrLower(
		prev,
		plan.Width, plan.Height, plan.FPS, plan.Bitrate,
		plan.QualityName, plan.VideoGear, plan.DynamicRange,
	)
}

func (m *Manager) cacheDouyinVideoSlot(
	ctx context.Context,
	sess *workSwapSession,
	plan WorkDownloadPlan,
	planner WorkPlanner,
	unverifiedLocalVideo bool,
	refreshOncePlan func() (WorkDownloadPlan, error),
) (library.MediaFile, *library.DouyinVideoInfo, int, error) {
	const videoRel = "video.mp4"
	prev := sess.Previous()
	workTask := sess.WorkTask()
	workDir := sess.WorkDir()
	durSec := plan.DurationSec

	reusePrevInfo := func(originalFailReason string, origTransientFailed bool) *library.DouyinVideoInfo {
		if prev.DouyinVideo == nil {
			return nil
		}
		cp := *prev.DouyinVideo
		if cp.MediaID == "" {
			cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
		}
		if originalFailReason != "" {
			applyDouyinOriginalUnavailable(&cp, prev.DouyinVideo, originalFailReason, m.nowUTC())
		} else if origTransientFailed {
			refreshDouyinOriginalRetryBackoffOnTransientFailure(&cp, prev.DouyinVideo, m.nowUTC())
		}
		return &cp
	}

	if !sess.HasProtectedLocal() && sess.Exists() && mediaIsValid(prev, videoRel) {
		for _, mf := range prev.Media {
			if mf.Path == videoRel {
				m.setFileProgress(workTask, "video", videoRel, "completed", mf.Bytes, mf.Bytes, 0)
				return mf, reusePrevInfo("", false), durSec, nil
			}
		}
	}

	localVideoID := library.SingleVideoMediaID(prev)
	sameMediaID := localVideoID != "" &&
		library.MediaIDsMatch("douyin", localVideoID, plan.MediaID, planSingleVideoRemoteURLs(plan)...)
	canReuseSingleVideo := sess.ShouldPreserveMonotonic() || (sess.HasProtectedLocal() && !sess.ForceOverwrite() && sameMediaID)

	if canReuseSingleVideo && ((unverifiedLocalVideo && mediaIsValidOrLocallyModified(prev, videoRel)) ||
		(!planUpgradesSingleVideoOptsAt(prev, plan, true, m.nowUTC()) && mediaIsValid(prev, videoRel))) {
		var (
			copied *library.MediaFile
			err    error
		)
		if unverifiedLocalVideo {
			copied, err = copyLocalMediaToStageAllowModified(prev, videoRel, videoRel, "video", workDir)
		} else {
			copied, err = copyLocalMediaToStageAs(prev, videoRel, videoRel, "video", workDir)
		}
		if err != nil {
			return library.MediaFile{}, nil, durSec, err
		}
		m.setFileProgress(workTask, "video", videoRel, "completed", copied.Bytes, copied.Bytes, 0)
		if prev.Duration > 0 {
			durSec = prev.Duration
		}
		return *copied, reusePrevInfo("", false), durSec, nil
	}

	writeRel := videoRel
	var (
		videoPath string
		err       error
	)
	if sess.HasProtectedLocal() {
		writeRel = stagedRelPath(videoRel)
		videoPath, err = stagedFullPath(workDir, videoRel)
	} else {
		videoPath, err = library.ResolveItemPath(workDir, videoRel)
	}
	if err != nil {
		return library.MediaFile{}, nil, durSec, err
	}

	rawRel := writeRel + stageSuffix
	stagingPath := videoPath + stageSuffix
	if !sess.HasProtectedLocal() {
		if err := m.claimTaskFile(workTask, workDir, videoRel, videoPath); err != nil {
			return library.MediaFile{}, nil, durSec, err
		}
		m.adoptLegacyStaging(workTask, workDir, videoRel, ".raw", stageSuffix)
		origPath := videoPath + origSuffix
		m.adoptLegacyStaging(workTask, workDir, videoRel, ".orig.raw", origSuffix)
		if !fileOrPartExists(stagingPath) && !fileOrPartExists(origPath) {
			workTask.BytesDownloaded = 0
			workTask.TotalBytes = 0
			workTask.Progress = 0
			m.resetFileProgress(workTask, videoRel)
		}
		m.setFileProgress(workTask, "video", videoRel, "downloading", 0, 0, 0)
	}

	var (
		origSummary        MuxTrackSummary
		original           bool
		origErr            error
		originalFailReason string
	)
	if len(plan.OriginalURLs) > 0 {
		s, oErr := m.cacheDouyinOriginal(ctx, workTask, plan, refreshOncePlan, writeRel, videoPath)
		switch {
		case oErr == nil:
			origSummary, original = s, true
			if !sess.HasProtectedLocal() {
				// A transcoded attempt from an earlier run is no longer needed.
				_ = os.Remove(stagingPath)
				_ = os.Remove(stagingPath + ".part")
				m.removeTempTaskProgress(workTask, rawRel)
			}
		case ctx.Err() != nil || site.IsRoundStop(oErr) || isStorageError(oErr):
			if !sess.HasProtectedLocal() {
				m.markVideoDownloadInterrupted(ctx, workTask, "video", videoRel, oErr)
			}
			return library.MediaFile{}, nil, durSec, oErr
		default:
			origErr = oErr
			originalFailReason = classifyDouyinOriginalError(oErr)
		}
	}

	if original {
		if d := int(math.Round(origSummary.DurationSec)); d > 0 {
			durSec = d
		}
		w := firstPositiveInt(origSummary.Width, plan.Width)
		h := firstPositiveInt(origSummary.Height, plan.Height)
		videoMedia := library.MediaFile{
			Role:     "video",
			Path:     videoRel,
			Bytes:    origSummary.FileBytes,
			SHA256:   origSummary.SHA256,
			Width:    w,
			Height:   h,
			Duration: durSec,
		}
		m.setFileProgress(workTask, "video", videoRel, "completed", origSummary.FileBytes, origSummary.FileBytes, 0)
		var br int64
		if origSummary.DurationSec > 0 {
			br = int64(float64(origSummary.FileBytes*8) / origSummary.DurationSec)
		}
		dvInfo := &library.DouyinVideoInfo{
			MediaID:        library.SanitizeMediaToken(plan.MediaID),
			File:           videoRel,
			Gear:           douyinOriginalGear,
			QualityName:    douyinOriginalQuality,
			Codec:          firstNonEmptyStr(summaryPrimaryVideoCodec(origSummary), plan.Codec),
			Width:          w,
			Height:         h,
			FPS:            origSummary.FPS,
			Bitrate:        br,
			AvailableGears: append([]string{douyinOriginalQuality}, plan.AvailableGears...),
		}
		clearDouyinOriginalUnavailable(dvInfo)
		return videoMedia, dvInfo, durSec, nil
	}

	// On safe upgrade or unchanged-ID conflict staging where local already had the transcoded tier
	// and only OriginalURLs was new, reuse verified local video if OriginalURLs failed instead of
	// re-downloading the same tier (never on ForceOverwrite).
	if canReuseSingleVideo && mediaIsValid(prev, videoRel) && douyinVideoIsSameOrLowerTranscode(prev.DouyinVideo, plan) {
		if copied, cErr := copyLocalMediaToStageAs(prev, videoRel, videoRel, "video", workDir); cErr == nil {
			m.setFileProgress(workTask, "video", videoRel, "completed", copied.Bytes, copied.Bytes, 0)
			if prev.Duration > 0 {
				durSec = prev.Duration
			}
			return *copied, reusePrevInfo(originalFailReason, origErr != nil), durSec, nil
		}
	}

	refreshVideoURLs := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
		if !sess.HasProtectedLocal() {
			if plan.Codec != "" && fresh.Codec != "" && !strings.EqualFold(plan.Codec, fresh.Codec) {
				return nil, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "续传地址的视频编码发生变化，已保留断点"}
			}
			if plan.VideoGear != "" && fresh.VideoGear != "" && plan.VideoGear != fresh.VideoGear {
				return nil, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "续传地址的清晰度档位发生变化，已保留断点"}
			}
		}
		return fresh.VideoURLs, nil
	})

	vidMedia, summary, vErr := m.cacheDouyinSingleMP4Core(
		ctx, workTask, workDir, prev, false, "video", videoRel,
		plan.VideoURLs, plan.NeedSetToken, plan.DurationSec, plan.Width, plan.Height,
		plan.Transport, planner, refreshVideoURLs, !sess.HasProtectedLocal(),
	)
	if vErr != nil {
		if sess.HasProtectedLocal() {
			localVideoID := library.SingleVideoMediaID(prev)
			sameMediaID := localVideoID != "" &&
				library.MediaIDsMatch("douyin", localVideoID, plan.MediaID, planSingleVideoRemoteURLs(plan)...)
			if !sess.ForceOverwrite() && (!sess.IsConflict() || sameMediaID) &&
				mediaIsValidOrLocallyModified(prev, videoRel) && ctx.Err() == nil && !isStorageError(vErr) && !isSiteStopError(vErr) {
				if copied, cErr := copyLocalMediaToStageAllowModified(prev, videoRel, videoRel, "video", workDir); cErr == nil {
					var fallbackDV *library.DouyinVideoInfo
					if prev.DouyinVideo != nil {
						cp := *prev.DouyinVideo
						if originalFailReason != "" {
							applyDouyinOriginalUnavailable(&cp, prev.DouyinVideo, originalFailReason, m.nowUTC())
						} else if origErr != nil {
							refreshDouyinOriginalRetryBackoffOnTransientFailure(&cp, prev.DouyinVideo, m.nowUTC())
						}
						fallbackDV = &cp
					}
					return *copied, fallbackDV, durSec, nil
				}
			}
			if isDegradedSiteError(vErr) {
				return library.MediaFile{}, nil, durSec, wrapRemoteDegraded(vErr)
			}
			if origErr != nil && isDegradedSiteError(origErr) {
				return library.MediaFile{}, nil, durSec, wrapRemoteDegraded(origErr)
			}
		}
		return library.MediaFile{}, nil, durSec, vErr
	}

	dvInfo := &library.DouyinVideoInfo{
		MediaID:        library.SanitizeMediaToken(plan.MediaID),
		File:           videoRel,
		Gear:           plan.VideoGear,
		QualityName:    plan.QualityName,
		Codec:          firstNonEmptyStr(plan.Codec, summaryPrimaryVideoCodec(summary)),
		DynamicRange:   plan.DynamicRange,
		Width:          vidMedia.Width,
		Height:         vidMedia.Height,
		FPS:            firstPositiveInt(plan.FPS, summary.FPS),
		Bitrate:        firstPositiveInt64(plan.Bitrate, summary.Bitrate),
		AvailableGears: append([]string(nil), plan.AvailableGears...),
	}
	if originalFailReason != "" {
		applyDouyinOriginalUnavailable(dvInfo, prev.DouyinVideo, originalFailReason, m.nowUTC())
	} else if origErr != nil {
		refreshDouyinOriginalRetryBackoffOnTransientFailure(dvInfo, prev.DouyinVideo, m.nowUTC())
	} else if prev.DouyinVideo != nil && len(plan.OriginalURLs) == 0 {
		copyDouyinOriginalState(dvInfo, prev.DouyinVideo)
	}
	return *vidMedia, dvInfo, vidMedia.Duration, nil
}

// cacheDouyinOriginal downloads the untranscoded source (原画) into its own staging
// file and validates it as a single progressive MP4, then moves it to videoPath.
// On a failure or quality regression against the best bit_rate[] stream, the caller
// falls back to the transcoded stream and the staging file is removed unless the
// task was cancelled or paused (kept for resume).
func (m *Manager) cacheDouyinOriginal(
	ctx context.Context,
	t *Task,
	plan WorkDownloadPlan,
	refreshPlan func() (WorkDownloadPlan, error),
	videoRel, videoPath string,
) (MuxTrackSummary, error) {
	refresh := makeOnceURLRefresher(refreshPlan, func(fresh WorkDownloadPlan) ([]string, error) {
		if len(fresh.OriginalURLs) == 0 {
			return nil, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "原画地址已不可用"}
		}
		return fresh.OriginalURLs, nil
	})
	return m.cacheDouyinOriginalFile(
		ctx,
		t,
		"video",
		plan.OriginalURLs,
		len(plan.VideoURLs) > 0,
		plan.DurationSec,
		douyinOriginalFallbackSpec{
			width:   plan.Width,
			height:  plan.Height,
			fps:     plan.FPS,
			codec:   plan.Codec,
			size:    plan.ExpectedSize,
			bitrate: plan.Bitrate,
		},
		plan.Transport,
		refresh,
		videoRel,
		videoPath,
	)
}

type mp4PrefixProbe struct {
	hasMoov     bool
	width       int
	height      int
	fps         int
	codec       string
	durationSec float64
}

type douyinOriginalFallbackSpec struct {
	width   int
	height  int
	fps     int
	codec   string
	size    int64
	bitrate int64
}

type douyinOriginalPreProbeResult struct {
	buf         []byte
	totalBytes  int64
	complete    bool
	matchedIdx  int
	resolvedURL string
}

// parseMP4PrefixFromBytes scans top-level ISO BMFF boxes in a prefix buffer
// (typically the first 64 KiB of a progressive MP4) and decodes a fast-start
// moov box via mp4ff without touching any truncated trailing mdat payload.
// When moov is at EOF or extends past buf, hasMoov is false.
func parseMP4PrefixFromBytes(buf []byte, complete bool) mp4PrefixProbe {
	var pos uint64
	bufLen := uint64(len(buf))
	for pos+8 <= bufLen {
		rawSize := uint64(binary.BigEndian.Uint32(buf[pos : pos+4]))
		boxType := string(buf[pos+4 : pos+8])
		hdrSize := uint64(8)
		boxSize := rawSize
		switch rawSize {
		case 1:
			if pos+16 > bufLen {
				return mp4PrefixProbe{}
			}
			boxSize = binary.BigEndian.Uint64(buf[pos+8 : pos+16])
			hdrSize = 16
		case 0:
			if !complete {
				return mp4PrefixProbe{}
			}
			boxSize = bufLen - pos
		}
		if boxSize < hdrSize {
			return mp4PrefixProbe{}
		}
		if boxType == "moov" {
			if boxSize > bufLen-pos {
				return mp4PrefixProbe{}
			}
			box, err := mp4.DecodeBox(pos, bytes.NewReader(buf[pos:pos+boxSize]))
			if err != nil {
				return mp4PrefixProbe{}
			}
			moov, ok := box.(*mp4.MoovBox)
			if !ok || moov == nil {
				return mp4PrefixProbe{}
			}
			return extractMP4PrefixProbeFromMoov(moov)
		}
		if boxSize > bufLen-pos {
			return mp4PrefixProbe{}
		}
		pos += boxSize
	}
	return mp4PrefixProbe{}
}

func normalizeMP4VideoCodec(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "avc", "avc1", "avc3", "h264":
		return "avc"
	case "hevc", "hvc1", "hev1", "h265", "bytevc1":
		return "hevc"
	case "av1", "av01":
		return "av1"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func douyinVideoCodecEfficiencyRank(codec string) int {
	switch normalizeMP4VideoCodec(codec) {
	case "avc":
		return 1
	case "hevc":
		return 2
	case "av1":
		return 3
	default:
		return 0
	}
}

func extractVideoTrackCodec(trak *mp4.TrakBox) string {
	if trak == nil || trak.Mdia == nil || trak.Mdia.Minf == nil ||
		trak.Mdia.Minf.Stbl == nil || trak.Mdia.Minf.Stbl.Stsd == nil {
		return ""
	}
	for _, ch := range trak.Mdia.Minf.Stbl.Stsd.Children {
		if c := normalizeMP4VideoCodec(ch.Type()); c != "" {
			return c
		}
	}
	return ""
}

func extractMP4PrefixProbeFromMoov(moov *mp4.MoovBox) mp4PrefixProbe {
	var mvhdScale float64
	var durationSec float64
	if moov.Mvhd != nil && moov.Mvhd.Timescale > 0 {
		mvhdScale = float64(moov.Mvhd.Timescale)
		durationSec = float64(moov.Mvhd.Duration) / mvhdScale
	}
	var bestW, bestH, bestFPS int
	var bestCodec string
	var bestPixels int64
	var maxVideoDur float64
	usedElst := false
	for _, trak := range moov.Traks {
		if trak == nil || trak.Mdia == nil || trak.Mdia.Hdlr == nil || trak.Mdia.Hdlr.HandlerType != "vide" {
			continue
		}
		w, h := extractVideoTrackDimensions(trak)
		fps := probeVideoTrackFPS(trak)
		codec := extractVideoTrackCodec(trak)
		if w > 0 && h > 0 {
			if px := int64(w) * int64(h); px > bestPixels {
				bestPixels = px
				bestW, bestH = w, h
				bestFPS = fps
				bestCodec = codec
			}
		} else if bestPixels == 0 {
			if bestFPS == 0 {
				bestFPS = fps
			}
			if bestCodec == "" {
				bestCodec = codec
			}
		}
		effDur, _, trackElst := trackPresentationDurationSec(trak, mvhdScale)
		if effDur > maxVideoDur {
			maxVideoDur = effDur
		}
		if trackElst {
			usedElst = true
		}
	}
	if usedElst && maxVideoDur > 0 {
		durationSec = maxVideoDur
	} else if maxVideoDur > durationSec {
		durationSec = maxVideoDur
	}
	return mp4PrefixProbe{
		hasMoov:     true,
		width:       bestW,
		height:      bestH,
		fps:         bestFPS,
		codec:       bestCodec,
		durationSec: durationSec,
	}
}

func douyinOriginalMetricsRegressFallback(
	origW, origH, origFPS int,
	origCodec string,
	origBytes int64,
	origDurationSec float64,
	hasFallback bool,
	fb douyinOriginalFallbackSpec,
) bool {
	if !hasFallback {
		return false
	}
	origPixels := int64(origW) * int64(origH)
	fallbackPixels := int64(fb.width) * int64(fb.height)
	if origPixels <= 0 || fallbackPixels <= 0 {
		return false
	}
	if origPixels < fallbackPixels {
		return true
	}
	if origPixels > fallbackPixels {
		return false
	}
	// Equal pixel area: never permanently reject a higher-FPS original or a
	// more efficient codec (e.g. HEVC/AV1 vs AVC) solely because raw bytes or
	// bitrate are smaller than an AVC fallback stream.
	if origFPS > 0 && fb.fps > 0 && origFPS > fb.fps {
		return false
	}
	origRank := douyinVideoCodecEfficiencyRank(origCodec)
	fbRank := douyinVideoCodecEfficiencyRank(fb.codec)
	if origRank > 0 && fbRank > 0 && origRank > fbRank {
		return false
	}
	if fb.size > 0 && origBytes > 0 && origBytes <= fb.size {
		return true
	}
	if (fb.size == 0 || origBytes <= fb.size) &&
		fb.bitrate > 0 && origDurationSec > 0 && origBytes > 0 {
		origBitrate := int64(float64(origBytes*8) / origDurationSec)
		if origBitrate > 0 && origBitrate < fb.bitrate {
			return true
		}
	}
	return false
}

// douyinOriginalPreProbeRegresses reports whether a 64 KiB pre-probe confirmed
// that the OriginalURLs stream regresses below the best bit_rate[] fallback.
// When moov is NOT present in the first 64 KiB (e.g. moov-at-EOF 4K HEVC whose
// totalBytes can be smaller than 1080P AVC), it returns false so the full
// download and post-download EnsureSingleMP4Context guard make the final call.
func douyinOriginalPreProbeRegresses(
	probe mp4PrefixProbe,
	totalBytes int64,
	hasFallback bool,
	fb douyinOriginalFallbackSpec,
) bool {
	if !hasFallback || !probe.hasMoov {
		return false
	}
	return douyinOriginalMetricsRegressFallback(
		probe.width, probe.height, probe.fps, probe.codec,
		totalBytes, probe.durationSec, hasFallback, fb,
	)
}

func validateDouyinOriginalPreProbeContentType(rawCT string, statusCode int) error {
	if err := rejectDisguisedMediaContentType(site.Douyin, rawCT, "video", statusCode); err != nil {
		return err
	}
	trimmed := strings.TrimSpace(rawCT)
	if trimmed == "" {
		return nil
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(trimmed, ";", 2)[0]))
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || strings.HasPrefix(mediaType, "video/") ||
		mediaType == "application/octet-stream" || mediaType == "binary/octet-stream" {
		return nil
	}
	return &site.Error{
		Site:       site.Douyin,
		Kind:       site.ErrKindSchemaChanged,
		HTTPStatus: statusCode,
		Message:    fmt.Sprintf("原画响应不是有效的视频类型 (%s)", mediaType),
	}
}

func (m *Manager) probeDouyinOriginalHeader(
	ctx context.Context,
	transport site.MediaTransportSpec,
	origURLs []string,
	fb douyinOriginalFallbackSpec,
) (douyinOriginalPreProbeResult, error) {
	type validCandidate struct {
		rawURL  string
		origIdx int
	}
	var cands []validCandidate
	for idx, raw := range origURLs {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		if transport.ValidateURL(u) != nil {
			continue
		}
		cands = append(cands, validCandidate{rawURL: u, origIdx: idx})
	}
	if len(cands) == 0 {
		return douyinOriginalPreProbeResult{}, nil
	}

	httpClient := m.transportHTTPClient(transport)
	probeOne := func(cand validCandidate) (res douyinOriginalPreProbeResult, err error, stop bool) {
		if ctx.Err() != nil {
			return douyinOriginalPreProbeResult{}, ctx.Err(), true
		}
		safeEndpoint := site.SanitizeEndpoint(cand.rawURL)
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, cand.rawURL, nil)
		if reqErr != nil {
			return douyinOriginalPreProbeResult{}, nil, true
		}
		transport.ApplyHeaders(req)
		req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", douyinOriginalPreProbeBytes-1))

		resp, doErr := httpClient.Do(req)
		if doErr != nil {
			if resp != nil && resp.Body != nil {
				_ = resp.Body.Close()
			}
			if ctx.Err() != nil {
				return douyinOriginalPreProbeResult{}, ctx.Err(), true
			}
			var se *site.Error
			if errors.As(doErr, &se) && (site.IsRoundStop(se) || se.Kind == site.ErrKindBlocked) {
				return douyinOriginalPreProbeResult{}, se, true
			}
			// Transient network failure: fall through to downloadWithTransportRefresh retries.
			return douyinOriginalPreProbeResult{}, nil, true
		}
		defer resp.Body.Close()

		if strings.TrimSpace(resp.Header.Get("x-vc-bdturing-parameters")) != "" ||
			strings.TrimSpace(resp.Header.Get("bdturing-verify")) != "" {
			return douyinOriginalPreProbeResult{}, &site.Error{
				Site:       site.Douyin,
				Kind:       site.ErrKindRiskControl,
				HTTPStatus: resp.StatusCode,
				Endpoint:   safeEndpoint,
				Message:    "原画预检触发抖音动态校验拦截，已立即停止",
			}, true
		}
		if resp.StatusCode == 444 {
			return douyinOriginalPreProbeResult{}, &site.Error{
				Site:       site.Douyin,
				Kind:       site.ErrKindRiskControl,
				HTTPStatus: resp.StatusCode,
				Endpoint:   safeEndpoint,
				Message:    "原画预检触发风控 (444)，已立即停止",
			}, true
		}
		if resp.StatusCode >= 400 {
			mapped := mapMediaHTTPStatus(site.Douyin, resp.StatusCode, safeEndpoint)
			if site.IsRoundStop(mapped) {
				return douyinOriginalPreProbeResult{}, mapped, true
			}
			if mapped.Kind == site.ErrKindForbidden || mapped.Kind == site.ErrKindUnavailable {
				// Zero retries on 403/404/410 for this URL; advance only if another candidate exists.
				return douyinOriginalPreProbeResult{}, mapped, false
			}
			// 416 or 5xx: fall through to full downloader retry policy.
			return douyinOriginalPreProbeResult{}, nil, true
		}

		if ctErr := validateDouyinOriginalPreProbeContentType(resp.Header.Get("Content-Type"), resp.StatusCode); ctErr != nil {
			return douyinOriginalPreProbeResult{}, ctErr, true
		}

		resolvedURL := ""
		if resp.Request != nil && resp.Request.URL != nil {
			finalStr := strings.TrimSpace(resp.Request.URL.String())
			if finalStr != "" && finalStr != cand.rawURL {
				resolvedURL = finalStr
			}
		}

		wrapped := site.WrapIdleReadCloser(resp.Body, 20*time.Second, func() error {
			return errors.New("media read idle timeout")
		})
		defer wrapped.Close()

		switch resp.StatusCode {
		case http.StatusPartialContent:
			cr := strings.TrimSpace(resp.Header.Get("Content-Range"))
			start, end, total, ok := parseContentRange(cr)
			if !ok || start != 0 || end < 0 || end >= douyinOriginalPreProbeBytes || (total > 0 && total <= end) {
				return douyinOriginalPreProbeResult{}, nil, true
			}
			expectedLen := end - start + 1
			if resp.ContentLength >= 0 && resp.ContentLength != expectedLen {
				return douyinOriginalPreProbeResult{}, nil, true
			}
			buf, rErr := io.ReadAll(io.LimitReader(wrapped, expectedLen+1))
			if rErr != nil {
				if ctx.Err() != nil {
					return douyinOriginalPreProbeResult{}, ctx.Err(), true
				}
				return douyinOriginalPreProbeResult{}, nil, true
			}
			if int64(len(buf)) != expectedLen {
				return douyinOriginalPreProbeResult{}, nil, true
			}
			if looksLikeDisguisedTextBody(buf) {
				return douyinOriginalPreProbeResult{}, &site.Error{
					Site:       site.Douyin,
					Kind:       site.ErrKindSchemaChanged,
					HTTPStatus: resp.StatusCode,
					Endpoint:   safeEndpoint,
					Message:    "媒体响应正文为 HTML 或 JSON 文本，已拒绝写入",
				}, true
			}
			complete := total > 0 && int64(len(buf)) == total
			mp4Probe := parseMP4PrefixFromBytes(buf, complete)
			if douyinOriginalPreProbeRegresses(mp4Probe, total, true, fb) {
				return douyinOriginalPreProbeResult{}, &douyinOriginalPreflightNotBetterError{
					inner: &site.Error{
						Site:     site.Douyin,
						Kind:     site.ErrKindUnavailable,
						Endpoint: safeEndpoint,
						Message:  "原画流清晰度或码率低于最高档位，已改用最高档位",
					},
				}, true
			}
			return douyinOriginalPreProbeResult{
				buf:         buf,
				totalBytes:  total,
				complete:    complete,
				matchedIdx:  cand.origIdx,
				resolvedURL: resolvedURL,
			}, nil, true

		case http.StatusOK:
			buf, rErr := io.ReadAll(io.LimitReader(wrapped, douyinOriginalPreProbeBytes+1))
			if rErr != nil {
				if ctx.Err() != nil {
					return douyinOriginalPreProbeResult{}, ctx.Err(), true
				}
				return douyinOriginalPreProbeResult{}, nil, true
			}
			if len(buf) == 0 {
				return douyinOriginalPreProbeResult{}, nil, true
			}
			if looksLikeDisguisedTextBody(buf) {
				return douyinOriginalPreProbeResult{}, &site.Error{
					Site:       site.Douyin,
					Kind:       site.ErrKindSchemaChanged,
					HTTPStatus: resp.StatusCode,
					Endpoint:   safeEndpoint,
					Message:    "媒体响应正文为 HTML 或 JSON 文本，已拒绝写入",
				}, true
			}
			complete := int64(len(buf)) <= douyinOriginalPreProbeBytes && (resp.ContentLength < 0 || int64(len(buf)) == resp.ContentLength)
			total := resp.ContentLength
			if complete && total <= 0 {
				total = int64(len(buf))
			}
			prefix := buf
			if len(prefix) > douyinOriginalPreProbeBytes {
				prefix = prefix[:douyinOriginalPreProbeBytes]
			}
			mp4Probe := parseMP4PrefixFromBytes(prefix, complete)
			if douyinOriginalPreProbeRegresses(mp4Probe, total, true, fb) {
				return douyinOriginalPreProbeResult{}, &douyinOriginalPreflightNotBetterError{
					inner: &site.Error{
						Site:     site.Douyin,
						Kind:     site.ErrKindUnavailable,
						Endpoint: safeEndpoint,
						Message:  "原画流清晰度或码率低于最高档位，已改用最高档位",
					},
				}, true
			}
			if complete {
				return douyinOriginalPreProbeResult{
					buf:         buf,
					totalBytes:  total,
					complete:    true,
					matchedIdx:  cand.origIdx,
					resolvedURL: resolvedURL,
				}, nil, true
			}
			// Server ignored Range and started sending a >64 KiB body; proceed cleanly with full download.
			return douyinOriginalPreProbeResult{matchedIdx: cand.origIdx, resolvedURL: resolvedURL}, nil, true

		default:
			return douyinOriginalPreProbeResult{}, nil, true
		}
	}

	var lastPermErr error
	for _, cand := range cands {
		res, err, stop := probeOne(cand)
		if stop {
			return res, err
		}
		lastPermErr = err
	}
	return douyinOriginalPreProbeResult{}, lastPermErr
}

func douyinOriginalRegressesFallback(summary MuxTrackSummary, hasFallback bool, fb douyinOriginalFallbackSpec) bool {
	return douyinOriginalMetricsRegressFallback(
		summary.Width, summary.Height, summary.FPS, summaryPrimaryVideoCodec(summary),
		summary.FileBytes, summary.DurationSec, hasFallback, fb,
	)
}

func (m *Manager) cacheDouyinOriginalFile(
	ctx context.Context,
	t *Task,
	role string,
	origURLs []string,
	hasFallback bool,
	expectedDuration int,
	fb douyinOriginalFallbackSpec,
	transport site.MediaTransportSpec,
	refreshOrig func() ([]string, error),
	relPath, dstPath string,
) (MuxTrackSummary, error) {
	if role == "" {
		role = "video"
	}
	origRel := relPath + origSuffix
	origPath := dstPath + origSuffix
	m.adoptLegacyStaging(t, filepath.Dir(dstPath), relPath, ".orig.raw", origSuffix)
	discard := func() {
		if ctx.Err() == nil {
			_ = os.Remove(origPath)
			_ = os.Remove(origPath + ".part")
			m.removeTempTaskProgress(t, origRel)
			if role == "video" && strings.TrimSuffix(relPath, ".part") == "video.mp4" {
				t.BytesDownloaded = 0
				t.TotalBytes = 0
				t.Progress = 0
			}
			m.resetFileProgress(t, relPath)
			m.persistTaskProgress(*t)
		}
	}
	writeSeededOrigFile := func(complete bool, buf []byte, totalBytes int64) error {
		root, rel := filepath.Dir(origPath), filepath.Base(origPath)
		if t.ItemDir != "" {
			root = t.ItemDir
			r, err := filepath.Rel(root, origPath)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(r)
		}
		if _, err := library.ResolveItemPath(root, rel); err != nil {
			return err
		}
		if _, err := library.ResolveItemPath(root, rel+".part"); err != nil {
			return err
		}
		if err := m.claimTaskFile(t, root, rel, origPath); err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(origPath), 0o700); err != nil {
			return err
		}
		partPath := origPath + ".part"
		f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		if _, err := f.Write(buf); err != nil {
			_ = f.Close()
			_ = os.Remove(partPath)
			return err
		}
		if err := f.Sync(); err != nil {
			_ = f.Close()
			_ = os.Remove(partPath)
			return err
		}
		if err := f.Close(); err != nil {
			_ = os.Remove(partPath)
			return err
		}
		relID := taskFileIdentity(rel)
		if complete {
			if err := os.Rename(partPath, origPath); err != nil {
				_ = os.Remove(partPath)
				return err
			}
			t.BytesDownloaded = int64(len(buf))
			t.TotalBytes = int64(len(buf))
			t.Progress = 0.99
			for i := range t.Files {
				if taskFileIdentity(t.Files[i].Path) == relID {
					t.Files[i].DownloadedBytes = int64(len(buf))
					t.Files[i].TotalBytes = int64(len(buf))
				}
			}
			return nil
		}
		t.BytesDownloaded = int64(len(buf))
		if totalBytes > 0 {
			t.TotalBytes = totalBytes
			t.Progress = float64(len(buf)) / float64(totalBytes)
			if t.Progress > 0.99 {
				t.Progress = 0.99
			}
		}
		for i := range t.Files {
			if taskFileIdentity(t.Files[i].Path) == relID {
				t.Files[i].DownloadedBytes = int64(len(buf))
				if totalBytes > 0 {
					t.Files[i].TotalBytes = totalBytes
				}
			}
		}
		return nil
	}
	// aweme.snssdk.com/aweme/v1/play/ 302-redirects each Range segment to a
	// scheduled public HTTPS 443 CDN edge (docs/research/douyin.md §6.5).
	// ValidateRedirectURL still enforces HTTPS:443, public DNS name (no IP/local),
	// GuardedMediaDialer, 5-hop cap, and Cookie stripping.
	origTransport := transport
	origTransport.PublicRedirects = true

	dlURLs := origURLs
	downloadedComplete := false
	if hasFallback && fb.width > 0 && fb.height > 0 && !fileOrPartExists(origPath) {
		probeRes, pErr := m.probeDouyinOriginalHeader(ctx, origTransport, origURLs, fb)
		if pErr != nil {
			discard()
			return MuxTrackSummary{}, pErr
		}
		if probeRes.complete && len(probeRes.buf) > 0 {
			if err := writeSeededOrigFile(true, probeRes.buf, probeRes.totalBytes); err != nil {
				discard()
				return MuxTrackSummary{}, err
			}
			downloadedComplete = true
		} else {
			if len(probeRes.buf) > 0 && probeRes.totalBytes > int64(len(probeRes.buf)) {
				if err := writeSeededOrigFile(false, probeRes.buf, probeRes.totalBytes); err != nil {
					discard()
					return MuxTrackSummary{}, err
				}
			}
			ordered := origURLs
			if probeRes.matchedIdx > 0 && probeRes.matchedIdx < len(origURLs) {
				ordered = make([]string, 0, len(origURLs))
				ordered = append(ordered, origURLs[probeRes.matchedIdx:]...)
				ordered = append(ordered, origURLs[:probeRes.matchedIdx]...)
			}
			// Reuse the 302-resolved CDN URL directly for the byte-65536 continuation
			// so aweme.snssdk.com/aweme/v1/play/ is not hit a second time, while keeping
			// the original redirector URLs right behind it as automatic fallback.
			if resolved := strings.TrimSpace(probeRes.resolvedURL); resolved != "" {
				canReuse := origTransport.ValidateURL(resolved) == nil
				if !canReuse && origTransport.ValidateRedirectURL(resolved) == nil {
					if ru, uErr := url.Parse(resolved); uErr == nil && ru.Hostname() != "" && ru.Path != "" && ru.Path == ru.EscapedPath() {
						origTransport.AllowedInitialHostPaths = append(
							append([]site.ExactInitialURLRule(nil), origTransport.AllowedInitialHostPaths...),
							site.ExactInitialURLRule{Host: ru.Hostname(), Path: ru.Path},
						)
						canReuse = origTransport.ValidateURL(resolved) == nil
					}
				}
				if canReuse {
					withResolved := make([]string, 0, len(ordered)+1)
					withResolved = append(withResolved, resolved)
					for _, u := range ordered {
						if strings.TrimSpace(u) != resolved {
							withResolved = append(withResolved, u)
						}
					}
					ordered = withResolved
				}
			}
			dlURLs = ordered
		}
	}

	if !downloadedComplete {
		if _, _, err := m.downloadWithTransportRefresh(ctx, origTransport, dlURLs, origPath, role, t, refreshOrig); err != nil {
			discard()
			return MuxTrackSummary{}, err
		}
	}
	m.setFileProgress(t, role, relPath, "verifying", t.BytesDownloaded, t.TotalBytes, 0)
	var (
		summary MuxTrackSummary
		err     error
	)
	if role == "motion" {
		summary, _, err = EnsureLivePhotoMP4Context(ctx, origPath, float64(expectedDuration))
	} else {
		summary, err = EnsureSingleMP4Context(ctx, origPath, float64(expectedDuration))
	}
	if err == nil && summaryPrimaryVideoCodec(summary) == "" {
		err = &site.Error{Site: site.Douyin, Kind: site.ErrKindSchemaChanged, Message: "原画文件没有视频轨"}
	}
	if err == nil && douyinOriginalRegressesFallback(summary, hasFallback, fb) {
		err = &douyinOriginalPreflightNotBetterError{
			inner: &site.Error{
				Site:    site.Douyin,
				Kind:    site.ErrKindUnavailable,
				Message: "原画流清晰度或码率低于最高档位，已改用最高档位",
			},
		}
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = os.Rename(origPath, dstPath)
	}
	if err != nil {
		discard()
		return MuxTrackSummary{}, err
	}
	m.removeTempTaskProgress(t, origRel)
	return summary, nil
}

func (m *Manager) cacheDouyinSingleMP4(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relPath string,
	urls []string,
	needSetToken bool,
	expectedDuration int,
	fallbackW, fallbackH int,
	transport site.MediaTransportSpec,
	planner WorkPlanner,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, MuxTrackSummary, error) {
	return m.cacheDouyinSingleMP4Core(
		ctx, t, itemDir, previous, exists, role, relPath,
		urls, needSetToken, expectedDuration, fallbackW, fallbackH,
		transport, planner, refreshURLs, false,
	)
}

func (m *Manager) cacheDouyinSingleMP4Core(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relPath string,
	urls []string,
	needSetToken bool,
	expectedDuration int,
	fallbackW, fallbackH int,
	transport site.MediaTransportSpec,
	planner WorkPlanner,
	refreshURLs func() ([]string, error),
	useInterruptGuard bool,
) (*library.MediaFile, MuxTrackSummary, error) {
	inSwapStage := isSwapStageDir(itemDir)
	if !inSwapStage && exists && mediaIsValid(previous, relPath) {
		for _, mf := range previous.Media {
			if mf.Path == relPath {
				m.setFileProgress(t, role, relPath, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				return &cp, MuxTrackSummary{}, nil
			}
		}
	}
	writeRel := relPath
	if inSwapStage {
		writeRel = stagedRelPath(relPath)
	}
	fullPath, err := library.ResolveItemPath(itemDir, writeRel)
	if err != nil {
		return nil, MuxTrackSummary{}, err
	}
	if err := m.claimTaskFile(t, itemDir, writeRel, fullPath); err != nil {
		return nil, MuxTrackSummary{}, err
	}
	rawRel := writeRel + stageSuffix
	stagingPath := fullPath + stageSuffix
	if !inSwapStage {
		m.adoptLegacyStaging(t, itemDir, relPath, ".raw", stageSuffix)
	}
	if !fileOrPartExists(stagingPath) {
		m.resetFileProgress(t, relPath)
	}
	m.setFileProgress(t, role, relPath, "downloading", 0, 0, 0)
	if _, _, err := m.downloadDouyinMP4WithFallback(ctx, transport, urls, needSetToken, stagingPath, role, t, planner, refreshURLs); err != nil {
		if ctx.Err() == nil && !fileOrPartExists(stagingPath) {
			m.removeTempTaskProgress(t, rawRel)
		}
		if useInterruptGuard {
			m.markVideoDownloadInterrupted(ctx, t, role, relPath, err)
		} else {
			m.setFileProgress(t, role, relPath, "failed", 0, 0, 0)
		}
		return nil, MuxTrackSummary{}, err
	}
	if useInterruptGuard {
		m.setFileProgress(t, role, relPath, "verifying", t.BytesDownloaded, t.TotalBytes, 0)
	} else {
		m.setFileProgress(t, role, relPath, "verifying", 0, 0, 0)
	}
	var summary MuxTrackSummary
	if role == "motion" {
		summary, _, err = EnsureLivePhotoMP4Context(ctx, stagingPath, float64(expectedDuration))
	} else {
		summary, err = EnsureSingleMP4Context(ctx, stagingPath, float64(expectedDuration))
	}
	if err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(stagingPath)
			m.removeTempTaskProgress(t, rawRel)
			m.setFileProgress(t, role, relPath, "failed", 0, 0, 0)
		}
		return nil, MuxTrackSummary{}, err
	}
	if err := ctx.Err(); err != nil {
		return nil, MuxTrackSummary{}, err
	}
	if err := os.Rename(stagingPath, fullPath); err != nil {
		return nil, MuxTrackSummary{}, err
	}
	m.removeTempTaskProgress(t, rawRel)
	dur := int(math.Round(summary.DurationSec))
	if dur <= 0 {
		dur = expectedDuration
	}
	w, h := summary.Width, summary.Height
	if w <= 0 {
		w = fallbackW
	}
	if h <= 0 {
		h = fallbackH
	}
	m.setFileProgress(t, role, relPath, "completed", summary.FileBytes, summary.FileBytes, 0)
	return &library.MediaFile{
		Role:     role,
		Path:     relPath,
		Bytes:    summary.FileBytes,
		SHA256:   summary.SHA256,
		Width:    w,
		Height:   h,
		Duration: dur,
	}, summary, nil
}

func playURLResolverOf(planner WorkPlanner) PlayURLResolver {
	if planner == nil {
		return nil
	}
	if bsa, ok := planner.(*basicSitePlannerAdapter); ok {
		r, _ := bsa.inner.(PlayURLResolver)
		return r
	}
	r, _ := planner.(PlayURLResolver)
	return r
}

func splitDouyinPlayRedirectURLs(urls []string, allowLocalhost bool) (direct, play []string) {
	for _, raw := range urls {
		uStr := strings.TrimSpace(raw)
		if uStr == "" {
			continue
		}
		u, err := url.Parse(uStr)
		if err != nil || u.Host == "" {
			direct = append(direct, uStr)
			continue
		}
		host := strings.ToLower(u.Hostname())
		cleanPath := strings.TrimSuffix(strings.ToLower(u.Path), "/")
		isPlayHost := site.MatchDomainSuffix(host, []string{"douyin.com", "iesdouyin.com", "amemv.com"}) ||
			(allowLocalhost && site.IsLoopbackHost(host))
		if isPlayHost && cleanPath == "/aweme/v1/play" {
			play = append(play, uStr)
		} else {
			direct = append(direct, uStr)
		}
	}
	return direct, play
}

func (m *Manager) resolveAndDownloadPlayRedirect(
	ctx context.Context,
	transport site.MediaTransportSpec,
	playURLs []string,
	stagingPath string,
	role string,
	t *Task,
	resolver PlayURLResolver,
) (int64, string, error) {
	if resolver == nil || len(playURLs) == 0 {
		return 0, "", &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "无可用播放跳转地址"}
	}
	const maxDraws = 2
	var lastErr error
	for draw := 0; draw < maxDraws; draw++ {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		playURL := playURLs[draw%len(playURLs)]
		resolvedURL, rErr := resolver.ResolvePlayRedirect(ctx, playURL)
		if rErr != nil {
			if ctx.Err() != nil || isSiteStopError(rErr) || isStorageError(rErr) {
				return 0, "", rErr
			}
			lastErr = rErr
			if draw+1 >= len(playURLs) {
				break
			}
			continue
		}

		// The authenticated first hop on www.douyin.com already resolved into a
		// cookieless CDN URL; allow subsequent public HTTPS 443 edge redirects
		// (matching live FLV and music policies) while blocking IP/local/non-443.
		playTransport := transport
		playTransport.PublicRedirects = true
		if playTransport.ValidateURL(resolvedURL) != nil && playTransport.ValidateRedirectURL(resolvedURL) == nil {
			if parsed, pErr := url.Parse(resolvedURL); pErr == nil && parsed.Hostname() != "" {
				allowed := append([]string(nil), playTransport.AllowedDomains...)
				allowed = append(allowed, strings.ToLower(parsed.Hostname()))
				playTransport.AllowedDomains = allowed
			}
		}

		n, sha, _, dlErr := m.downloadRange(ctx, m.transportRangeSpec(playTransport, role, true), []string{resolvedURL}, stagingPath, t)
		if dlErr == nil {
			return n, sha, nil
		}
		if ctx.Err() != nil || isSiteStopError(dlErr) || isStorageError(dlErr) {
			return 0, "", dlErr
		}
		lastErr = dlErr
	}
	return 0, "", lastErr
}

// downloadDouyinMP4WithFallback downloads a Douyin single-file MP4 (video, note
// video page, or live-photo motion clip). When needSetToken is true (e.g. direct
// v26-web CDN links require a session token and answer HTTP 403), it resolves the
// authenticated www.douyin.com/aweme/v1/play/ redirector first into a cookieless
// CDN URL. For normal works it tries direct CDN URLs first and only uses the play
// redirector if direct CDN URLs still fail with 403/404 after refresh.
func (m *Manager) downloadDouyinMP4WithFallback(
	ctx context.Context,
	transport site.MediaTransportSpec,
	urls []string,
	needSetToken bool,
	stagingPath string,
	role string,
	t *Task,
	planner WorkPlanner,
	refreshURLs func() ([]string, error),
) (int64, string, error) {
	resolver := playURLResolverOf(planner)
	directURLs, playURLs := splitDouyinPlayRedirectURLs(urls, transport.AllowLocalhost)

	var (
		refreshed    bool
		freshDirect  []string
		freshPlay    []string
		refreshError error
	)
	refreshOnce := func() ([]string, []string, error) {
		if refreshed {
			return freshDirect, freshPlay, refreshError
		}
		refreshed = true
		if refreshURLs == nil {
			return nil, nil, nil
		}
		freshAll, rErr := refreshURLs()
		refreshError = rErr
		if rErr != nil {
			return nil, nil, rErr
		}
		freshDirect, freshPlay = splitDouyinPlayRedirectURLs(freshAll, transport.AllowLocalhost)
		return freshDirect, freshPlay, nil
	}
	refreshDirectOnly := func() ([]string, error) {
		d, _, rErr := refreshOnce()
		return d, rErr
	}

	if needSetToken && len(playURLs) > 0 && resolver != nil {
		n, sha, err := m.resolveAndDownloadPlayRedirect(ctx, transport, playURLs, stagingPath, role, t, resolver)
		if err == nil || ctx.Err() != nil || isSiteStopError(err) || isStorageError(err) {
			return n, sha, err
		}
		if refreshURLs != nil && (site.IsKind(err, site.ErrKindForbidden) || site.IsKind(err, site.ErrKindUnavailable)) {
			fDirect, fPlay, rErr := refreshOnce()
			if rErr != nil {
				if ctx.Err() != nil || isSiteStopError(rErr) || isStorageError(rErr) || site.IsKind(rErr, site.ErrKindUnavailable) {
					return 0, "", rErr
				}
			} else {
				if len(fPlay) > 0 {
					n2, sha2, err2 := m.resolveAndDownloadPlayRedirect(ctx, transport, fPlay, stagingPath, role, t, resolver)
					if err2 == nil || ctx.Err() != nil || isSiteStopError(err2) || isStorageError(err2) {
						return n2, sha2, err2
					}
					err = err2
				}
				if len(fDirect) > 0 {
					n3, sha3, _, err3 := m.downloadRange(ctx, m.transportRangeSpec(transport, role, true), fDirect, stagingPath, t)
					if err3 == nil || ctx.Err() != nil || isSiteStopError(err3) || isStorageError(err3) {
						return n3, sha3, err3
					}
					return 0, "", err3
				}
			}
		}
		if len(directURLs) > 0 && !refreshed {
			if n2, sha2, _, err2 := m.downloadRange(ctx, m.transportRangeSpec(transport, role, true), directURLs, stagingPath, t); err2 == nil || ctx.Err() != nil || isSiteStopError(err2) || isStorageError(err2) {
				return n2, sha2, err2
			}
		}
		return 0, "", err
	}

	if len(directURLs) > 0 {
		n, sha, err := m.downloadWithTransportRefresh(ctx, transport, directURLs, stagingPath, role, t, refreshDirectOnly)
		if err == nil || ctx.Err() != nil || isSiteStopError(err) || isStorageError(err) {
			return n, sha, err
		}
		if resolver != nil && (site.IsKind(err, site.ErrKindForbidden) || site.IsKind(err, site.ErrKindUnavailable)) {
			candPlay := playURLs
			if len(freshPlay) > 0 {
				candPlay = freshPlay
			}
			if len(candPlay) > 0 {
				n2, sha2, err2 := m.resolveAndDownloadPlayRedirect(ctx, transport, candPlay, stagingPath, role, t, resolver)
				if err2 == nil || ctx.Err() != nil || isSiteStopError(err2) || isStorageError(err2) {
					return n2, sha2, err2
				}
			}
		}
		return 0, "", err
	}

	if len(playURLs) > 0 && resolver != nil {
		n, sha, err := m.resolveAndDownloadPlayRedirect(ctx, transport, playURLs, stagingPath, role, t, resolver)
		if err == nil || ctx.Err() != nil || isSiteStopError(err) || isStorageError(err) {
			return n, sha, err
		}
		if refreshURLs != nil && (site.IsKind(err, site.ErrKindForbidden) || site.IsKind(err, site.ErrKindUnavailable)) {
			_, fPlay, rErr := refreshOnce()
			if rErr == nil && len(fPlay) > 0 {
				return m.resolveAndDownloadPlayRedirect(ctx, transport, fPlay, stagingPath, role, t, resolver)
			}
		}
		return 0, "", err
	}

	return m.downloadWithTransportRefresh(ctx, transport, urls, stagingPath, role, t, refreshURLs)
}

type douyinOriginalPreflightNotBetterError struct {
	inner error
}

func (e *douyinOriginalPreflightNotBetterError) Error() string {
	if e == nil || e.inner == nil {
		return "原画流清晰度或码率低于最高档位，已改用最高档位"
	}
	return e.inner.Error()
}

func (e *douyinOriginalPreflightNotBetterError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.inner
}

// classifyDouyinOriginalError maps a Douyin OriginalURLs download failure to a
// persisted OriginalStateReason ("preflight_not_better", "http_403", "http_404",
// or "schema"), or "" for transient/context/round-stop/storage errors that must
// not mark OriginalState="unavailable" (#299).
func classifyDouyinOriginalError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return ""
	}
	var netPause *networkPauseError
	if errors.As(err, &netPause) {
		return ""
	}
	if site.IsRoundStop(err) || isStorageError(err) {
		return ""
	}
	var preflightErr *douyinOriginalPreflightNotBetterError
	if errors.As(err, &preflightErr) {
		return library.DouyinOriginalReasonPreflightNotBetter
	}
	var se *site.Error
	if errors.As(err, &se) {
		switch se.HTTPStatus {
		case http.StatusForbidden:
			return library.DouyinOriginalReasonHTTP403
		case http.StatusNotFound, http.StatusGone:
			return library.DouyinOriginalReasonHTTP404
		}
		switch se.Kind {
		case site.ErrKindForbidden:
			return library.DouyinOriginalReasonHTTP403
		case site.ErrKindUnavailable:
			return library.DouyinOriginalReasonHTTP404
		case site.ErrKindSchemaChanged:
			return library.DouyinOriginalReasonSchema
		}
	}
	if site.IsKind(err, site.ErrKindForbidden) {
		return library.DouyinOriginalReasonHTTP403
	}
	if site.IsKind(err, site.ErrKindUnavailable) {
		return library.DouyinOriginalReasonHTTP404
	}
	if site.IsKind(err, site.ErrKindSchemaChanged) {
		return library.DouyinOriginalReasonSchema
	}
	return ""
}

func applyDouyinOriginalUnavailable(dst, prev *library.DouyinVideoInfo, reason string, now time.Time) {
	if dst == nil || strings.TrimSpace(reason) == "" {
		return
	}
	dst.OriginalState = "unavailable"
	dst.OriginalStateReason = reason
	dst.OriginalStateAt = now.UTC().Format(time.RFC3339)
	if reason == library.DouyinOriginalReasonPreflightNotBetter {
		dst.OriginalRetryCount = 0
		return
	}
	priorCount := 0
	if prev != nil && prev.OriginalRetryCount > 0 {
		priorCount = prev.OriginalRetryCount
	}
	dst.OriginalRetryCount = priorCount + 1
}

func refreshDouyinOriginalRetryBackoffOnTransientFailure(dst, prev *library.DouyinVideoInfo, now time.Time) {
	if dst == nil || prev == nil {
		return
	}
	if !library.IsRetryableDouyinOriginalReason(prev.OriginalStateReason) {
		return
	}
	if !library.DouyinOriginalShouldRetry(prev, now) {
		return
	}
	dst.OriginalState = prev.OriginalState
	dst.OriginalStateReason = prev.OriginalStateReason
	dst.OriginalStateAt = now.UTC().Format(time.RFC3339)
	dst.OriginalRetryCount = prev.OriginalRetryCount
}

func clearDouyinOriginalUnavailable(dst *library.DouyinVideoInfo) {
	if dst == nil {
		return
	}
	dst.OriginalState = ""
	dst.OriginalStateReason = ""
	dst.OriginalStateAt = ""
	dst.OriginalRetryCount = 0
}

func copyDouyinOriginalState(dst, prev *library.DouyinVideoInfo) {
	if dst == nil || prev == nil {
		return
	}
	dst.OriginalState = prev.OriginalState
	dst.OriginalStateReason = prev.OriginalStateReason
	dst.OriginalStateAt = prev.OriginalStateAt
	dst.OriginalRetryCount = prev.OriginalRetryCount
}
