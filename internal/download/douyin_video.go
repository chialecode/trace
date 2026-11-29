package download

import (
	"context"
	"errors"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
)

const (
	douyinOriginalGear    = "original"
	douyinOriginalQuality = "原画"
)

func (m *Manager) executeDouyinVideoTask(ctx context.Context, t *Task, plan WorkDownloadPlan, planner WorkPlanner) (result error) {
	previous, exists, itemDir, err := m.resolveDouyinItemDir(t, "video", plan.AuthorUID, t.TargetID)
	if err != nil {
		return err
	}

	m.mu.Lock()
	cfg := m.dlSettings
	m.mu.Unlock()

	hasProtectedLocal := exists && localHasProtectedContent(previous)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, plan.ConflictResolution)
	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, plan.ForceOverwrite)
	isConflict := false
	if hasProtectedLocal {
		notice, conflict, degErr := classifyWorkPlanVsLocal(previous, plan, t.ItemKey, t.TargetID, t)
		if degErr != nil {
			return degErr
		}
		isConflict = conflict
		if isConflict && !forceOverwrite && mode != ConflictResolveKeepBoth && mode != ConflictResolveUseRemote {
			m.emitConflict(notice)
			return ErrConflictDetected
		}
		if forceOverwrite && mode == "" {
			mode = ConflictResolveUseRemote
		}
	}

	title := firstNonEmptyStr(plan.Title, plan.Desc, t.Title, "抖音视频 "+t.TargetID)
	desc := plan.Desc
	if hasProtectedLocal && !isConflict && !forceOverwrite {
		title = preserveMonotonicText(previous.Title, title, false)
		desc = preserveMonotonicText(previous.Desc, desc, false)
	}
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

	if hasProtectedLocal {
		return m.executeDouyinVideoStaged(ctx, t, plan, planner, cfg, previous, itemDir, title, desc, canonicalURL, mode, isConflict)
	}

	meta := library.ItemMetadata{
		Version:  1,
		ID:       "video:" + t.TargetID,
		Site:     "douyin",
		Kind:     "video",
		Status:   "partial",
		Title:    title,
		Desc:     desc,
		Links:    buildSiteItemLinks(plan.Links, previous.Links),
		URL:      canonicalURL,
		PubTs:    plan.PubTs,
		CachedAt: previous.CachedAt,
		Duration: plan.DurationSec,
		Author: library.ItemAuthor{
			Site:     "douyin",
			UID:      plan.AuthorUID,
			UniqueID: plan.AuthorUniqueID,
			Name:     t.AuthorName,
			Face:     t.AuthorFace,
		},
		Media:        append([]library.MediaFile(nil), previous.Media...),
		Missing:      append([]library.MissingRecord(nil), previous.Missing...),
		DirectCached: true,
		Via:          m.douyinItemVia(t, previous, exists, itemDir),
	}

	finalSaved := false
	defer func() {
		if result == nil || finalSaved {
			return
		}
		if !isSiteStopError(result) && !mediaIsValid(meta, "video.mp4") {
			addMissing(&meta, "video.mp4", "视频尚未完成 ("+classifyDownloadError(result)+")")
		}
		meta.Status = "partial"
		saved, sErr := m.lib.SaveItem(itemDir, meta)
		if sErr != nil {
			if !isSiteStopError(result) && ctx.Err() == nil {
				result = sErr
			}
			return
		}
		t.ItemKey = saved.ItemKey
	}()

	refreshOncePlan := m.makeSinglePlanRefresher(ctx, t.TargetID, planner)

	// 1. Save cover.<ext> when enabled.
	if cfg.SaveCover && len(plan.CoverURLs) > 0 {
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return fresh.CoverURLs, nil
		})
		if coverMedia, cErr := m.cacheDouyinSniffedImage(ctx, t, itemDir, previous, exists, "cover", "cover", plan.CoverURLs, 0, 0, plan.Transport, refreshCover); cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			addMissing(&meta, "cover", "封面保存失败 ("+classifyDownloadError(cErr)+")")
		} else if coverMedia != nil {
			meta.Media = replaceRoleMedia(meta.Media, "cover", *coverMedia)
			clearMissing(&meta, "cover")
		}
	}

	// 2. Download & validate single-file video.mp4 (including bounded-memory moov relocation).
	videoRel := "video.mp4"
	videoPath, err := library.ResolveItemPath(itemDir, videoRel)
	if err != nil {
		return err
	}
	if exists && mediaIsValid(previous, videoRel) {
		for _, mf := range previous.Media {
			if mf.Path == videoRel {
				m.setFileProgress(t, "video", videoRel, "completed", mf.Bytes, mf.Bytes, 0)
				meta.Media = mergeMediaFiles(meta.Media, []library.MediaFile{mf})
				clearMissing(&meta, videoRel)
				break
			}
		}
	} else {
		if err := m.claimTaskFile(t, itemDir, videoRel, videoPath); err != nil {
			return err
		}
		rawRel := videoRel + stageSuffix
		stagingPath := videoPath + stageSuffix
		m.adoptLegacyStaging(t, itemDir, videoRel, ".raw", stageSuffix)
		origPath := videoPath + origSuffix
		m.adoptLegacyStaging(t, itemDir, videoRel, ".orig.raw", origSuffix)
		if !fileOrPartExists(stagingPath) && !fileOrPartExists(origPath) {
			t.BytesDownloaded = 0
			t.TotalBytes = 0
			t.Progress = 0
			m.resetFileProgress(t, videoRel)
		}
		m.setFileProgress(t, "video", videoRel, "downloading", 0, 0, 0)
		refreshVideoURLs := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			if plan.Codec != "" && fresh.Codec != "" && !strings.EqualFold(plan.Codec, fresh.Codec) {
				return nil, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "续传地址的视频编码发生变化，已保留断点"}
			}
			if plan.VideoGear != "" && fresh.VideoGear != "" && plan.VideoGear != fresh.VideoGear {
				return nil, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "续传地址的清晰度档位发生变化，已保留断点"}
			}
			return fresh.VideoURLs, nil
		})
		var summary MuxTrackSummary
		original := false
		originalUnavailable := false
		if len(plan.OriginalURLs) > 0 {
			origSummary, oErr := m.cacheDouyinOriginal(ctx, t, plan, refreshOncePlan, videoRel, videoPath)
			switch {
			case oErr == nil:
				summary, original = origSummary, true
				// A transcoded attempt from an earlier run is no longer needed.
				_ = os.Remove(stagingPath)
				_ = os.Remove(stagingPath + ".part")
				m.removeTempTaskProgress(t, rawRel)
			case ctx.Err() != nil || site.IsRoundStop(oErr) || isStorageError(oErr):
				m.setFileProgress(t, "video", videoRel, "failed", t.BytesDownloaded, t.TotalBytes, 0)
				return oErr
			default:
				if isPermanentDouyinOriginalError(oErr) {
					originalUnavailable = true
				}
			}
			// Any other failure (including networkPauseError on OriginalURLs) falls back to VideoURLs below.
		}
		if !original {
			_, _, dlErr := m.downloadDouyinMP4WithFallback(ctx, plan.Transport, plan.VideoURLs, plan.NeedSetToken, stagingPath, "video", t, planner, refreshVideoURLs)
			if dlErr != nil {
				if ctx.Err() == nil && !fileOrPartExists(stagingPath) {
					m.removeTempTaskProgress(t, rawRel)
				}
				m.setFileProgress(t, "video", videoRel, "failed", t.BytesDownloaded, t.TotalBytes, 0)
				return dlErr
			}

			m.setFileProgress(t, "video", videoRel, "verifying", t.BytesDownloaded, t.TotalBytes, 0)
			var vErr error
			summary, vErr = EnsureSingleMP4Context(ctx, stagingPath, float64(plan.DurationSec))
			if vErr != nil {
				if ctx.Err() == nil {
					_ = os.Remove(stagingPath)
					m.removeTempTaskProgress(t, rawRel)
					m.setFileProgress(t, "video", videoRel, "failed", 0, 0, 0)
				}
				return vErr
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := os.Rename(stagingPath, videoPath); err != nil {
				return err
			}
			m.removeTempTaskProgress(t, rawRel)
		}
		durSec := int(math.Round(summary.DurationSec))
		if durSec <= 0 {
			durSec = plan.DurationSec
		}
		meta.Duration = durSec
		width, height := summary.Width, summary.Height
		if width <= 0 {
			width = plan.Width
		}
		if height <= 0 {
			height = plan.Height
		}
		videoMedia := library.MediaFile{
			Role:     "video",
			Path:     videoRel,
			Bytes:    summary.FileBytes,
			SHA256:   summary.SHA256,
			Width:    width,
			Height:   height,
			Duration: durSec,
		}
		m.setFileProgress(t, "video", videoRel, "completed", summary.FileBytes, summary.FileBytes, 0)
		meta.Media = mergeMediaFiles(meta.Media, []library.MediaFile{videoMedia})
		clearMissing(&meta, videoRel)
		meta.DouyinVideo = &library.DouyinVideoInfo{
			MediaID:        library.SanitizeMediaToken(plan.MediaID),
			File:           videoRel,
			Gear:           plan.VideoGear,
			QualityName:    plan.QualityName,
			Codec:          firstNonEmptyStr(plan.Codec, summaryPrimaryVideoCodec(summary)),
			Width:          width,
			Height:         height,
			FPS:            plan.FPS,
			Bitrate:        plan.Bitrate,
			AvailableGears: append([]string(nil), plan.AvailableGears...),
		}
		if original {
			info := meta.DouyinVideo
			info.Gear, info.QualityName = douyinOriginalGear, douyinOriginalQuality
			info.Codec = firstNonEmptyStr(summaryPrimaryVideoCodec(summary), plan.Codec)
			info.FPS = 0
			info.Bitrate = 0
			if summary.DurationSec > 0 {
				info.Bitrate = int64(float64(summary.FileBytes*8) / summary.DurationSec)
			}
			info.AvailableGears = append([]string{douyinOriginalQuality}, plan.AvailableGears...)
			info.OriginalState = ""
		} else if originalUnavailable {
			meta.DouyinVideo.OriginalState = "unavailable"
		}
	}

	if meta.DouyinVideo == nil && previous.DouyinVideo != nil {
		cp := *previous.DouyinVideo
		if cp.MediaID == "" {
			cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
		}
		meta.DouyinVideo = &cp
	}

	meta.Status = "complete"
	if len(meta.Missing) > 0 {
		meta.Status = "partial"
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(meta.Missing)
	}
	stampCacheStandardAndAssets(&meta, plan.EditTs, plan.EditCount, buildPlanAssetIDs(plan))
	saved, err := m.lib.SaveItem(itemDir, meta)
	if err != nil {
		return err
	}
	t.ItemKey = saved.ItemKey
	finalSaved = true
	return nil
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
		plan.Width,
		plan.Height,
		plan.ExpectedSize,
		plan.Bitrate,
		plan.Transport,
		refresh,
		videoRel,
		videoPath,
	)
}

func douyinOriginalRegressesFallback(summary MuxTrackSummary, hasFallback bool, fallbackW, fallbackH int, fallbackSize, fallbackBitrate int64) bool {
	if !hasFallback {
		return false
	}
	origPixels := int64(summary.Width) * int64(summary.Height)
	fallbackPixels := int64(fallbackW) * int64(fallbackH)
	if origPixels > 0 && fallbackPixels > 0 {
		if origPixels < fallbackPixels {
			return true
		}
		if origPixels == fallbackPixels {
			if fallbackSize > 0 && summary.FileBytes > 0 && summary.FileBytes < fallbackSize {
				return true
			}
			if (fallbackSize == 0 || summary.FileBytes <= fallbackSize) &&
				fallbackBitrate > 0 && summary.DurationSec > 0 && summary.FileBytes > 0 {
				origBitrate := int64(float64(summary.FileBytes*8) / summary.DurationSec)
				if origBitrate > 0 && origBitrate < fallbackBitrate {
					return true
				}
			}
		}
	}
	return false
}

func (m *Manager) cacheDouyinOriginalFile(
	ctx context.Context,
	t *Task,
	role string,
	origURLs []string,
	hasFallback bool,
	expectedDuration int,
	fallbackW, fallbackH int,
	fallbackSize, fallbackBitrate int64,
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
	// aweme.snssdk.com/aweme/v1/play/ 302-redirects each Range segment to a
	// scheduled public HTTPS 443 CDN edge (docs/research/douyin.md §6.5).
	// ValidateRedirectURL still enforces HTTPS:443, public DNS name (no IP/local),
	// GuardedMediaDialer, 5-hop cap, and Cookie stripping.
	origTransport := transport
	origTransport.PublicRedirects = true
	if _, _, err := m.downloadWithTransportRefresh(ctx, origTransport, origURLs, origPath, role, t, refreshOrig); err != nil {
		discard()
		return MuxTrackSummary{}, err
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
	if err == nil && douyinOriginalRegressesFallback(summary, hasFallback, fallbackW, fallbackH, fallbackSize, fallbackBitrate) {
		err = &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "原画流清晰度或码率低于最高档位，已改用最高档位"}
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
) (*library.MediaFile, error) {
	inSwapStage := isSwapStageDir(itemDir)
	if !inSwapStage && exists && mediaIsValid(previous, relPath) {
		for _, mf := range previous.Media {
			if mf.Path == relPath {
				m.setFileProgress(t, role, relPath, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				return &cp, nil
			}
		}
	}
	writeRel := relPath
	if inSwapStage {
		writeRel = stagedRelPath(relPath)
	}
	fullPath, err := library.ResolveItemPath(itemDir, writeRel)
	if err != nil {
		return nil, err
	}
	if err := m.claimTaskFile(t, itemDir, writeRel, fullPath); err != nil {
		return nil, err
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
		m.setFileProgress(t, role, relPath, "failed", 0, 0, 0)
		return nil, err
	}
	m.setFileProgress(t, role, relPath, "verifying", 0, 0, 0)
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
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Rename(stagingPath, fullPath); err != nil {
		return nil, err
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
	}, nil
}

func (m *Manager) executeDouyinVideoStaged(
	ctx context.Context,
	t *Task,
	plan WorkDownloadPlan,
	planner WorkPlanner,
	cfg settings.DownloadSettings,
	previous library.ItemMetadata,
	itemDir string,
	title, desc, canonicalURL string,
	mode string,
	isConflict bool,
) (result error) {
	stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+newSwapToken())
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return err
	}
	defer func() {
		_ = library.RemoveTempSubdirSafe(itemDir, stageDir)
	}()

	subTask := cloneStageSubtask(t, stageDir)
	defer func() {
		syncStageSubtaskToOwner(t, &subTask, result)
	}()

	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, plan.ForceOverwrite)
	refreshOncePlan := m.makeSinglePlanRefresher(ctx, t.TargetID, planner)
	var v2Media []library.MediaFile
	var v2Missing []library.MissingRecord

	// 1. Cover: upgrade local .webp/.heic or lower-res cover when eligible; otherwise reuse verified local cover.
	localCoverPath := ""
	for _, mf := range previous.Media {
		if mf.Role == "cover" && mediaIsValid(previous, mf.Path) {
			localCoverPath = mf.Path
			break
		}
	}
	if cfg.SaveCover && len(plan.CoverURLs) > 0 {
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return fresh.CoverURLs, nil
		})
		coverMedia, cErr := m.stageOrUpgradeDouyinImageSlot(
			ctx,
			&subTask,
			stageDir,
			previous,
			true,
			true,
			localCoverPath != "",
			isConflict,
			forceOverwrite,
			"cover",
			"cover",
			localCoverPath,
			0, 0,
			plan.CoverURLs,
			0, 0,
			plan.Transport,
			refreshCover,
		)
		if cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			v2Missing = append(v2Missing, library.MissingRecord{Item: "cover", Reason: "封面保存失败"})
		} else if coverMedia != nil {
			v2Media = append(v2Media, *coverMedia)
		}
	} else if !isConflict && !forceOverwrite && localCoverPath != "" {
		if copied, cErr := copyLocalMediaToStageAs(previous, localCoverPath, localCoverPath, "cover", stageDir); cErr == nil {
			v2Media = append(v2Media, *copied)
		}
	}

	// 2. Single video.mp4
	videoRel := "video.mp4"
	var dvInfo *library.DouyinVideoInfo
	durSec := plan.DurationSec

	sameMediaID := false
	if previous.DouyinVideo != nil && previous.DouyinVideo.MediaID != "" && plan.MediaID != "" &&
		library.SanitizeMediaToken(previous.DouyinVideo.MediaID) == library.SanitizeMediaToken(plan.MediaID) {
		sameMediaID = true
	}

	if !isConflict && !forceOverwrite && !planUpgradesSingleVideo(previous, plan) && mediaIsValid(previous, videoRel) {
		copied, err := copyLocalMediaToStageAs(previous, videoRel, videoRel, "video", stageDir)
		if err != nil {
			return err
		}
		v2Media = append(v2Media, *copied)
		m.setFileProgress(t, "video", videoRel, "completed", copied.Bytes, copied.Bytes, 0)
		if previous.DouyinVideo != nil {
			cp := *previous.DouyinVideo
			if cp.MediaID == "" {
				cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
			}
			dvInfo = &cp
		}
		if previous.Duration > 0 {
			durSec = previous.Duration
		}
	} else {
		stagedVideoFull, err := stagedFullPath(stageDir, videoRel)
		if err != nil {
			return err
		}
		var summary MuxTrackSummary
		var dlErr error
		original := false
		originalUnavailable := false
		if len(plan.OriginalURLs) > 0 {
			origSummary, oErr := m.cacheDouyinOriginal(ctx, &subTask, plan, refreshOncePlan, stagedRelPath(videoRel), stagedVideoFull)
			if oErr == nil {
				summary, original = origSummary, true
			} else if ctx.Err() != nil || site.IsRoundStop(oErr) || isStorageError(oErr) {
				return oErr
			} else {
				dlErr = oErr
				if isPermanentDouyinOriginalError(oErr) {
					originalUnavailable = true
				}
			}
		}
		if !original {
			// On safe upgrade where local already had the transcoded tier and only OriginalURLs was new,
			// reuse verified local video if OriginalURLs failed instead of re-downloading the same tier (never on ForceOverwrite).
			var localPixels int64
			if previous.DouyinVideo != nil {
				localPixels = int64(previous.DouyinVideo.Width) * int64(previous.DouyinVideo.Height)
			}
			planPixels := int64(plan.Width) * int64(plan.Height)
			sameOrLowerTranscode := previous.DouyinVideo != nil &&
				planPixels <= localPixels &&
				!(planPixels == localPixels && previous.DouyinVideo.Bitrate > 0 && plan.Bitrate > previous.DouyinVideo.Bitrate) &&
				!(planPixels == localPixels && previous.DouyinVideo.FPS > 0 && plan.FPS > previous.DouyinVideo.FPS)
			if !isConflict && !forceOverwrite && mediaIsValid(previous, videoRel) && sameOrLowerTranscode {
				copied, cErr := copyLocalMediaToStageAs(previous, videoRel, videoRel, "video", stageDir)
				if cErr == nil {
					v2Media = append(v2Media, *copied)
					m.setFileProgress(t, "video", videoRel, "completed", copied.Bytes, copied.Bytes, 0)
					cp := *previous.DouyinVideo
					if cp.MediaID == "" {
						cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
					}
					if originalUnavailable {
						cp.OriginalState = "unavailable"
					}
					dvInfo = &cp
					if previous.Duration > 0 {
						durSec = previous.Duration
					}
					goto commitVideoSwap
				}
			}
			refreshVideoURLs := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
				return fresh.VideoURLs, nil
			})
			vidMedia, vErr := m.cacheDouyinSingleMP4(ctx, &subTask, stageDir, previous, false, "video", videoRel, plan.VideoURLs, plan.NeedSetToken, plan.DurationSec, plan.Width, plan.Height, plan.Transport, planner, refreshVideoURLs)
			if vErr != nil {
				if !forceOverwrite && (!isConflict || sameMediaID) && mediaIsValid(previous, videoRel) && ctx.Err() == nil && !isStorageError(vErr) && !isSiteStopError(vErr) {
					if copied, cErr := copyLocalMediaToStageAs(previous, videoRel, videoRel, "video", stageDir); cErr == nil {
						v2Media = append(v2Media, *copied)
						if previous.DouyinVideo != nil {
							cp := *previous.DouyinVideo
							if originalUnavailable {
								cp.OriginalState = "unavailable"
							}
							dvInfo = &cp
						}
						goto commitVideoSwap
					}
				}
				if isDegradedSiteError(vErr) {
					return wrapRemoteDegraded(vErr)
				}
				if dlErr != nil && isDegradedSiteError(dlErr) {
					return wrapRemoteDegraded(dlErr)
				}
				return vErr
			}
			v2Media = append(v2Media, *vidMedia)
			durSec = vidMedia.Duration
			origState := ""
			if originalUnavailable {
				origState = "unavailable"
			} else if previous.DouyinVideo != nil && len(plan.OriginalURLs) == 0 {
				origState = previous.DouyinVideo.OriginalState
			}
			dvInfo = &library.DouyinVideoInfo{
				MediaID:        library.SanitizeMediaToken(plan.MediaID),
				File:           videoRel,
				Gear:           plan.VideoGear,
				QualityName:    plan.QualityName,
				Codec:          plan.Codec,
				Width:          vidMedia.Width,
				Height:         vidMedia.Height,
				FPS:            plan.FPS,
				Bitrate:        plan.Bitrate,
				AvailableGears: append([]string(nil), plan.AvailableGears...),
				OriginalState:  origState,
			}
			goto commitVideoSwap
		}
		if d := int(math.Round(summary.DurationSec)); d > 0 {
			durSec = d
		}
		w, h := summary.Width, summary.Height
		if w <= 0 {
			w = plan.Width
		}
		if h <= 0 {
			h = plan.Height
		}
		v2Media = append(v2Media, library.MediaFile{
			Role:     "video",
			Path:     videoRel,
			Bytes:    summary.FileBytes,
			SHA256:   summary.SHA256,
			Width:    w,
			Height:   h,
			Duration: durSec,
		})
		m.setFileProgress(t, "video", videoRel, "completed", summary.FileBytes, summary.FileBytes, 0)
		var br int64
		if summary.DurationSec > 0 {
			br = int64(float64(summary.FileBytes*8) / summary.DurationSec)
		}
		dvInfo = &library.DouyinVideoInfo{
			MediaID:        library.SanitizeMediaToken(plan.MediaID),
			File:           videoRel,
			Gear:           douyinOriginalGear,
			QualityName:    douyinOriginalQuality,
			Codec:          firstNonEmptyStr(summaryPrimaryVideoCodec(summary), plan.Codec),
			Width:          w,
			Height:         h,
			Bitrate:        br,
			AvailableGears: append([]string{douyinOriginalQuality}, plan.AvailableGears...),
		}
	}

commitVideoSwap:
	status := "complete"
	if len(v2Missing) > 0 {
		status = "partial"
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(v2Missing)
	}
	var prevLinks []library.ItemLink
	if !isConflict && !forceOverwrite {
		prevLinks = previous.Links
	}
	v2Meta := library.ItemMetadata{
		Version:  1,
		ID:       "video:" + t.TargetID,
		Site:     "douyin",
		Kind:     "video",
		Status:   status,
		Title:    title,
		Desc:     desc,
		Links:    buildSiteItemLinks(plan.Links, prevLinks),
		URL:      canonicalURL,
		PubTs:    plan.PubTs,
		CachedAt: previous.CachedAt,
		Duration: durSec,
		Author: library.ItemAuthor{
			Site:     "douyin",
			UID:      plan.AuthorUID,
			UniqueID: plan.AuthorUniqueID,
			Name:     t.AuthorName,
			Face:     t.AuthorFace,
		},
		Media:        v2Media,
		DouyinVideo:  dvInfo,
		Missing:      v2Missing,
		DirectCached: true,
		Via:          m.douyinItemVia(t, previous, true, itemDir),
	}
	stampCacheStandardAndAssets(&v2Meta, plan.EditTs, plan.EditCount, buildPlanAssetIDs(plan))

	saved, err := m.commitStagedItemSwap(itemDir, previous, true, v2Meta, stageDir, mode)
	if err != nil {
		return err
	}
	t.ItemKey = saved.ItemKey
	return nil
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

// isPermanentDouyinOriginalError reports whether a Douyin OriginalURLs download
// failed permanently (HTTP 403/404/410 or invalid/non-video payload) rather than
// due to a transient network/rate-limit/risk-control error (DEC-096).
func isPermanentDouyinOriginalError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var netPause *networkPauseError
	if errors.As(err, &netPause) {
		return false
	}
	if site.IsRoundStop(err) || isStorageError(err) {
		return false
	}
	if site.IsKind(err, site.ErrKindUnavailable) ||
		site.IsKind(err, site.ErrKindForbidden) ||
		site.IsKind(err, site.ErrKindSchemaChanged) {
		return true
	}
	return false
}
