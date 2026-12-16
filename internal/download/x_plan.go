package download

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// XHLSOnlyMissingReason is the manifest missing-item notice recorded when an X video
// only provides HLS (.m3u8) streams without a progressive video/mp4 variant (x.md §15.1 #15).
const XHLSOnlyMissingReason = "这条视频只有分段流，暂不支持缓存"

// XWorkEnqueueRequest specifies an X post (status_id) to enqueue for local caching.
type XWorkEnqueueRequest struct {
	TargetID string             `json:"targetId"`
	Source   string             `json:"source,omitempty"` // "manual" or "auto"
	Plan     *WorkDownloadPlan  `json:"-"`
	SitePlan *site.DownloadPlan `json:"-"`
	// Via optionally supplies forwarding context (DEC-056) when caching a retweet or
	// quote post under the forwarder's forwards/ folder.
	Via *library.ItemVia `json:"via,omitempty"`
}

// EnqueueXWork resolves (or accepts an in-memory plan for) an X post and enqueues
// a persistent download task.
func (m *Manager) EnqueueXWork(ctx context.Context, req XWorkEnqueueRequest) (Task, error) {
	rawTarget := strings.TrimSpace(req.TargetID)
	if rawTarget == "" && req.Plan != nil {
		rawTarget = strings.TrimSpace(req.Plan.TargetID)
	}
	if rawTarget == "" && req.SitePlan != nil {
		rawTarget = strings.TrimSpace(req.SitePlan.TargetID)
	}
	if rawTarget == "" {
		return Task{}, &site.Error{
			Site:    site.X,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的 X 帖子 ID",
		}
	}

	return m.enqueueWorkPlan(ctx, workEnqueueSpec{
		Site:             site.X,
		AuthAction:       "download:x",
		RawTarget:        rawTarget,
		Source:           req.Source,
		Plan:             req.Plan,
		SitePlan:         req.SitePlan,
		NoPlannerMessage: "X 下载规划器尚未初始化",
		FallbackDegradedItemKey: func(target string) string {
			_, _, candKey, _, kErr := resolveXIdentity("", target)
			if kErr != nil {
				return "x:dynamic:" + target
			}
			return candKey
		},
		PrepareTask: func(_ context.Context, plan *WorkDownloadPlan, _ string, _ bool, source string) (Task, error) {
			itemKind, rawID, itemKey, plannerTarget, err := resolveXIdentity(plan.ItemKey, plan.TargetID)
			if err != nil {
				return Task{}, err
			}
			plan.Kind = itemKind
			plan.ItemKey = itemKey
			plan.TargetID = plannerTarget

			normUID, err := site.NormalizeUID(site.X, plan.AuthorUID)
			if err != nil {
				return Task{}, &site.Error{
					Site:    site.X,
					Kind:    site.ErrKindSchemaChanged,
					Message: "X 帖子缺少有效作者 ID",
				}
			}
			plan.AuthorUID = normUID
			plan.Transport = normalizeXMediaTransport(plan.Transport)

			forward, via, folderUID, err := resolveXPlacement(*plan, req.Via, rawID)
			if err != nil {
				return Task{}, err
			}

			itemDir, err := library.XPostDir(m.lib.CacheDir(), folderUID, rawID, forward)
			if err != nil {
				return Task{}, err
			}
			itemDir, via = m.preserveExistingWorkDirAndVia(itemKey, itemDir, via)

			coverDisplay := ""
			if len(plan.CoverURLs) > 0 {
				coverDisplay = sanitizeXTaskURL(plan.CoverURLs[0])
			}
			title := firstNonEmptyStr(plan.Title, plan.Desc, "X 帖子 "+rawID)

			return Task{
				Site:        string(site.X),
				Kind:        itemKind,
				Source:      source,
				TargetID:    plannerTarget,
				Page:        1,
				Title:       title,
				AuthorUID:   normUID,
				AuthorName:  plan.AuthorName,
				AuthorFace:  sanitizeXTaskURL(plan.AuthorFace),
				CoverURL:    coverDisplay,
				QualityHint: plan.DowngradeHint,
				ItemKey:     itemKey,
				ItemDir:     itemDir,
				Via:         via,
			}, nil
		},
	})
}

func xWorkPlanFetchSpec(taskID, targetID, source string) workPlanFetchSpec {
	return workPlanFetchSpec{
		Site:             site.X,
		AuthAction:       "download:x",
		TaskID:           taskID,
		TargetID:         targetID,
		Source:           source,
		NoPlannerMessage: "X 下载规划器尚未初始化",
		NormalizePlan: func(plan *WorkDownloadPlan, fetchedFresh bool) {
			plan.Site = site.X
			if fetchedFresh {
				plan.Kind = "dynamic"
			}
			plan.Transport = normalizeXMediaTransport(plan.Transport)
		},
	}
}

func (m *Manager) executeXTask(ctx context.Context, t *Task) error {
	unlock, err := m.lockItem(ctx, "x:"+strings.TrimSpace(t.TargetID))
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	ctx, plan, planner, err := m.prepareWorkTaskPlan(
		ctx,
		t,
		xWorkPlanFetchSpec(t.TaskID, t.TargetID, t.Source),
		firstNonEmptyStr(t.ItemKey, "x:dynamic:"+strings.TrimSpace(t.TargetID)),
	)
	if err != nil {
		return err
	}

	normUID, err := site.NormalizeUID(site.X, firstNonEmptyStr(plan.AuthorUID, t.AuthorUID))
	if err != nil {
		return &site.Error{
			Site:    site.X,
			Kind:    site.ErrKindSchemaChanged,
			Message: "X 帖子缺少有效作者 ID",
		}
	}
	plan.AuthorUID = normUID
	t.AuthorUID = normUID
	plan.Transport = normalizeXMediaTransport(plan.Transport)

	itemKind, rawID, itemKey, plannerTarget, err := resolveXIdentity(firstNonEmptyStr(plan.ItemKey, t.ItemKey), firstNonEmptyStr(plan.TargetID, t.TargetID))
	if err != nil {
		return err
	}
	t.Kind = itemKind
	t.ItemKey = itemKey
	t.TargetID = plannerTarget
	plan.Kind = itemKind
	plan.ItemKey = itemKey
	plan.TargetID = plannerTarget

	forward, via, folderUID, err := resolveXPlacement(plan, t.Via, rawID)
	if err != nil {
		return err
	}
	defaultDir, err := library.XPostDir(m.lib.CacheDir(), folderUID, rawID, forward)
	if err != nil {
		return err
	}
	previous, exists, itemDir, resolvedForward, resolvedVia, err := m.resolveWorkItemDirWithForward(t, itemKey, defaultDir, forward, via)
	if err != nil {
		return err
	}

	if len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || isXPlanHLSOnly(plan)) {
		if exists && !plan.ForceOverwrite && plan.ConflictResolution == "" && len(previous.NotePages) > 1 {
			if _, ok := matchWorkPlanPureDeletion(previous, plan); ok {
				plan = promoteSingleVideoPlanToSinglePage(plan)
				return m.executeXPostTask(ctx, t, plan, planner, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
			}
		}
		return m.executeXSingleVideoTask(ctx, t, plan, planner, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
	}
	return m.executeXPostTask(ctx, t, plan, planner, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
}

func (m *Manager) executeXSingleVideoTask(
	ctx context.Context,
	t *Task,
	plan WorkDownloadPlan,
	planner WorkPlanner,
	rawID string,
	previous library.ItemMetadata,
	exists bool,
	itemDir string,
	forward bool,
	via *library.ItemVia,
) (result error) {
	resolvedKey := firstNonEmptyStr(plan.ItemKey, t.ItemKey, library.CanonicalItemKey(string(site.X), "dynamic", rawID))
	sess, err := m.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:     t,
		Plan:     plan,
		Previous: previous,
		Exists:   exists,
		ItemDir:  itemDir,
		ItemKey:  resolvedKey,
		RawID:    rawID,
		SkipPreCheck: func(prev library.ItemMetadata, p WorkDownloadPlan, mode string, force bool) bool {
			// Monotonic Origin protection before degraded check: if local had valid fromOrigin video
			// and remote origin vanished on a safe re-check (mode == "" && !forceOverwrite), preserve local without error.
			return mode == "" && !force && prev.Origin != nil && !prev.Origin.Unavailable && p.OriginUnavailable && mediaIsValid(prev, "video.mp4")
		},
	})
	if err != nil {
		return err
	}
	defer sess.Close(ctx, &result)

	prev := sess.Previous()
	cfg := sess.Settings()
	workDir := sess.WorkDir()
	workTask := sess.WorkTask()

	editAdvanced := (plan.EditCount > 0 && plan.EditCount > prev.EditCount) ||
		(plan.EditTs > 0 && prev.EditTs > 0 && plan.EditTs > prev.EditTs)
	fullText, threadParts := buildXTextAndThread(rawID, plan, prev, sess.IsConflict(), sess.ForceOverwrite())
	fullText = sess.PreserveBodyText(fullText, editAdvanced)
	title := firstNonEmptyStr(plan.Title, plan.Desc, fullText, t.Title, "X 视频 "+rawID)
	canonicalURL := firstNonEmptyStr(sanitizeXCanonicalPageURL(plan.CanonicalURL), xFallbackCanonicalURL(rawID))
	t.Title = title
	t.AuthorName = firstNonEmptyStr(plan.AuthorName, t.AuthorName)
	t.AuthorFace = sanitizeXTaskURL(firstNonEmptyStr(plan.AuthorFace, t.AuthorFace))
	if len(plan.CoverURLs) > 0 {
		t.CoverURL = sanitizeXTaskURL(plan.CoverURLs[0])
	}
	if plan.DowngradeHint != "" {
		t.QualityHint = plan.DowngradeHint
	}

	dynType := "video"
	typeLabel := "视频"
	if forward {
		dynType = "forward"
		typeLabel = resolveXForwardTypeLabel(plan, prev)
	}

	originMeta, _ := sess.PreserveOrigin(buildXItemOrigin(plan, prev), 0)
	inReplyToMeta := buildXItemReplyTarget(plan.InReplyTo, prev.InReplyTo)
	cardMeta := buildWeiboItemRichCard(plan.Card, prev.Card)

	progressiveURLs, sawHLS := filterProgressiveXVideoURLs(plan.VideoURLs)
	planHLSOnly := len(progressiveURLs) == 0 && (plan.HLSOnly || sawHLS || isXPlanHLSOnly(plan))
	if sess.HasProtectedLocal() && planHLSOnly {
		if mediaIsValid(prev, "video.mp4") && !isLocalVideoCachedFromHLS(prev.DouyinVideo) {
			reason := buildXSingleHLSOnlyReason(prev, plan)
			return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
		}
	}

	var mediaFiles []library.MediaFile
	var missing []library.MissingRecord
	if !sess.HasProtectedLocal() {
		mediaFiles = append([]library.MediaFile(nil), prev.Media...)
		missing = append([]library.MissingRecord(nil), prev.Missing...)
	}
	durSec := plan.DurationSec
	var dvInfo *library.DouyinVideoInfo

	buildMeta := func(status string, mfs []library.MediaFile, miss []library.MissingRecord) library.ItemMetadata {
		return library.ItemMetadata{
			Version:     1,
			ID:          "dynamic:" + rawID,
			Site:        string(site.X),
			Kind:        "dynamic",
			Status:      status,
			Title:       title,
			Desc:        plan.Desc,
			Text:        fullText,
			DynamicType: dynType,
			TypeLabel:   typeLabel,
			URL:         canonicalURL,
			PubTs:       plan.PubTs,
			CachedAt:    prev.CachedAt,
			Duration:    durSec,
			Author: library.ItemAuthor{
				Site:     string(site.X),
				UID:      plan.AuthorUID,
				UniqueID: strings.TrimSpace(plan.AuthorUniqueID),
				Name:     t.AuthorName,
				Face:     t.AuthorFace,
			},
			Media:        mfs,
			DouyinVideo:  dvInfo,
			Missing:      miss,
			DirectCached: true,
			Via:          via,
			Origin:       originMeta,
			InReplyTo:    inReplyToMeta,
			Card:         cardMeta,
			Thread:       threadParts,
			Links:        buildWeiboItemLinks(plan.Links, prev.Links),
		}
	}

	sess.SetPartialMetaBuilder(func(runErr error) library.ItemMetadata {
		partialMeta := buildMeta(
			"partial",
			append([]library.MediaFile(nil), mediaFiles...),
			append([]library.MissingRecord(nil), missing...),
		)
		if !isSiteStopError(runErr) && !mediaIsValid(partialMeta, "video.mp4") {
			addMissing(&partialMeta, "video.mp4", "视频尚未完成 ("+classifyDownloadError(runErr)+")")
		}
		return partialMeta
	})

	refreshOncePlan := m.makeSinglePlanRefresherForSite(ctx, site.X, t.TargetID, planner)
	refreshFreshPlan := m.makeFreshPlanRefresherForSite(ctx, site.X, t.TargetID, planner)
	unverifiedLocalVideo := sess.IsAutoPreserve() &&
		library.SingleVideoMediaID(prev) == "" && mediaIsValidOrLocallyModified(prev, "video.mp4")

	// 1. Save, upgrade, or reuse cover.<ext> when enabled (no Cookie, no Referer).
	const videoRel = "video.mp4"
	localVideoID := library.SingleVideoMediaID(prev)
	sameMediaID := localVideoID != "" &&
		library.MediaIDsMatch("x", localVideoID, plan.MediaID, planSingleVideoRemoteURLs(plan)...)
	canReuseSingleVideo := sess.ShouldPreserveMonotonic() || (sess.HasProtectedLocal() && !sess.ForceOverwrite() && sameMediaID)

	localCoverPath := ""
	if sess.HasProtectedLocal() {
		for _, mf := range prev.Media {
			if mf.Role == "cover" && mediaIsValid(prev, mf.Path) {
				localCoverPath = mf.Path
				break
			}
		}
	}
	if cfg.SaveCover && len(plan.CoverURLs) > 0 {
		coverCandidates := buildXImageCandidateURLs(plan.CoverURLs)
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return buildXImageCandidateURLs(fresh.CoverURLs), nil
		})
		if coverMedia, cErr := sess.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
			Site:            site.X,
			Role:            "cover",
			DstStem:         "cover",
			CanReuseLocal:   (!sess.IsConflict() || sameMediaID) && localCoverPath != "",
			AllowUpgrade:    !unverifiedLocalVideo,
			LocalRel:        localCoverPath,
			CandidateURLs:   coverCandidates,
			Transport:       plan.Transport,
			RefreshURLs:     refreshCover,
			UpgradeOpts:     XImageSlotUpgradeOptions(prev.CacheStandardVersion, coverCandidates, true),
			DecodeLocalDims: true,
		}); cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			if !sess.HasProtectedLocal() {
				missing = addMissingRecord(missing, "cover", "封面保存失败 ("+classifyDownloadError(cErr)+")")
			}
		} else if coverMedia != nil {
			applyXPlanVideoOriginFlags(coverMedia, plan)
			mediaFiles = replaceRoleMedia(mediaFiles, "cover", *coverMedia)
			missing = clearMissingRecord(missing, "cover")
		}
	} else if sess.ShouldPreserveMonotonic() && localCoverPath != "" {
		if copied, rErr := copyXLocalImageToStage(prev, localCoverPath, localCoverPath, "cover", workDir); rErr == nil {
			applyXPlanVideoOriginFlags(copied, plan)
			mediaFiles = append(mediaFiles, *copied)
		}
	}

	// 2. Handle uncacheable HLS-only videos (without downloadable .m3u8 URLs) before issuing any CDN request.
	if !sess.HasProtectedLocal() && planHLSOnly && len(plan.HLSURLs) == 0 {
		m.setFileError(workTask, "video", videoRel, XHLSOnlyMissingReason)
		missing = addMissingRecord(missing, videoRel, XHLSOnlyMissingReason)
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(missing)
		return sess.Commit(buildMeta("partial", mediaFiles, missing))
	}

	// 3. Download, upgrade, or reuse single-file video.mp4 (streaming tail-moov reorder, duration/track verification).
	prevVidW, prevVidH := 0, 0
	if prev.DouyinVideo != nil {
		prevVidW, prevVidH = prev.DouyinVideo.Width, prev.DouyinVideo.Height
	}
	if prevVidW <= 0 || prevVidH <= 0 {
		if prevMF, ok := findMediaFileByPath(prev.Media, videoRel); ok {
			prevVidW = firstPositiveInt(prevVidW, prevMF.Width)
			prevVidH = firstPositiveInt(prevVidH, prevMF.Height)
		}
	}

	switch {
	case !sess.HasProtectedLocal() && sess.Exists() && mediaIsValid(prev, videoRel):
		for _, mf := range prev.Media {
			if mf.Path == videoRel {
				applyXPlanVideoOriginFlags(&mf, plan)
				m.setFileProgress(workTask, "video", videoRel, "completed", mf.Bytes, mf.Bytes, 0)
				mediaFiles = mergeMediaFiles(mediaFiles, []library.MediaFile{mf})
				missing = clearMissingRecord(missing, videoRel)
				break
			}
		}
	case canReuseSingleVideo && ((unverifiedLocalVideo && mediaIsValidOrLocallyModified(prev, videoRel)) || ((!xSingleVideoNeedsUpgrade(prev, plan) || (len(progressiveURLs) == 0 && len(plan.HLSURLs) == 0)) && mediaIsValid(prev, videoRel))):
		var copied *library.MediaFile
		var cErr error
		if unverifiedLocalVideo {
			copied, cErr = copyLocalMediaToStageAllowModified(prev, videoRel, videoRel, "video", workDir)
		} else {
			copied, cErr = copyLocalMediaToStageAs(prev, videoRel, videoRel, "video", workDir)
		}
		if cErr != nil {
			return cErr
		}
		applyXPlanVideoOriginFlags(copied, plan)
		mediaFiles = append(mediaFiles, *copied)
		if prev.DouyinVideo != nil {
			cp := *prev.DouyinVideo
			if cleanPlanID := library.SanitizeMediaToken(plan.MediaID); cleanPlanID != "" && (cp.MediaID == "" || library.IsDerivedXURLMediaID(cp.MediaID)) {
				cp.MediaID = cleanPlanID
			}
			dvInfo = &cp
		}
		if prev.Duration > 0 {
			durSec = prev.Duration
		}
	case sess.HasProtectedLocal() && planHLSOnly && len(plan.HLSURLs) == 0:
		if mediaIsValidOrLocallyModified(prev, videoRel) {
			return wrapRemoteDegradedMsg("源站视频仅提供不可缓存的分段流，已保留本地视频")
		}
		m.setFileError(workTask, "video", videoRel, XHLSOnlyMissingReason)
		missing = append(missing, library.MissingRecord{Item: videoRel, Reason: XHLSOnlyMissingReason})
	case planHLSOnly && len(plan.HLSURLs) > 0:
		refreshXVideoHLS := func() ([]string, error) {
			fresh, err := refreshFreshPlan()
			if err != nil {
				return nil, err
			}
			return fresh.HLSURLs, nil
		}
		vidMedia, vidSummary, vErr := m.cacheHLSVODMediaFile(
			ctx, workTask, workDir, prev, false, "video", videoRel, plan.HLSURLs,
			plan.DurationSec, plan.Width, plan.Height, false, plan.Transport, refreshXVideoHLS, !sess.HasProtectedLocal(),
		)
		if vErr != nil {
			if isSiteStopError(vErr) || isStorageError(vErr) || ctx.Err() != nil {
				return vErr
			}
			if isHLSUnsupportedForPartial(vErr) {
				if sess.HasProtectedLocal() && mediaIsValidOrLocallyModified(prev, videoRel) {
					return wrapRemoteDegraded(vErr)
				}
				reason := hlsUnsupportedReason(vErr, XHLSOnlyMissingReason)
				m.setFileError(workTask, "video", videoRel, reason)
				missing = addMissingRecord(missing, videoRel, reason)
				break
			}
			return vErr
		}
		applyXPlanVideoOriginFlags(vidMedia, plan)
		mediaFiles = mergeMediaFiles(mediaFiles, []library.MediaFile{*vidMedia})
		missing = clearMissingRecord(missing, videoRel)
		durSec = vidMedia.Duration
		dvInfo = &library.DouyinVideoInfo{
			MediaID:     library.SanitizeMediaToken(plan.MediaID),
			File:        videoRel,
			Gear:        hlsCachedGear,
			QualityName: firstNonEmptyStr(plan.QualityName, hlsQualityLabel(vidSummary)),
			Codec:       firstNonEmptyStr(summaryPrimaryVideoCodec(vidSummary), plan.Codec),
			Width:       vidMedia.Width,
			Height:      vidMedia.Height,
			FPS:         firstPositiveInt(vidSummary.FPS, plan.FPS),
			Bitrate:     firstPositiveInt64(vidSummary.Bitrate, plan.Bitrate),
		}
	default:
		refreshVideoURLs := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			if plan.Codec != "" && fresh.Codec != "" && !strings.EqualFold(plan.Codec, fresh.Codec) {
				return nil, &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: "续传地址的视频编码发生变化，已保留断点"}
			}
			if plan.QualityName != "" && fresh.QualityName != "" && !strings.EqualFold(plan.QualityName, fresh.QualityName) {
				return nil, &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: "续传地址的清晰度档位发生变化，已保留断点"}
			}
			mp4s, _ := filterProgressiveXVideoURLs(fresh.VideoURLs)
			return mp4s, nil
		})
		vidMedia, vidSummary, vErr := m.cacheXSingleMP4Core(
			ctx, workTask, workDir, prev, false, videoRel, progressiveURLs,
			plan.DurationSec, plan.Width, plan.Height, false, plan.Transport, refreshVideoURLs, !sess.HasProtectedLocal(),
		)
		if vErr != nil {
			if sess.HasProtectedLocal() {
				if !sess.ForceOverwrite() && (!sess.IsConflict() || sameMediaID) && mediaIsValidOrLocallyModified(prev, videoRel) && ctx.Err() == nil && !isStorageError(vErr) && !isSiteStopError(vErr) {
					if copied, cErr := copyLocalMediaToStageAllowModified(prev, videoRel, videoRel, "video", workDir); cErr == nil {
						applyXPlanVideoOriginFlags(copied, plan)
						mediaFiles = append(mediaFiles, *copied)
						if prev.DouyinVideo != nil {
							cp := *prev.DouyinVideo
							dvInfo = &cp
						}
						if prev.Duration > 0 {
							durSec = prev.Duration
						}
						break
					}
					return vErr
				}
				if isDegradedSiteError(vErr) {
					return wrapRemoteDegraded(vErr)
				}
			}
			return vErr
		}
		if sess.ShouldPreserveMonotonic() &&
			prevVidW > 0 && prevVidH > 0 &&
			vidMedia.Width > 0 && vidMedia.Height > 0 &&
			int64(vidMedia.Width)*int64(vidMedia.Height) < int64(prevVidW)*int64(prevVidH) &&
			mediaIsValid(prev, videoRel) {
			// Post-download video pixel non-downgrade guard: discard downgraded remote MP4 and retain local V1.
			if stagedNewFull, rErr := resolveStageOrItemPath(workDir, videoRel); rErr == nil {
				_ = os.Remove(stagedNewFull)
			}
			copied, cErr := copyLocalMediaToStageAs(prev, videoRel, videoRel, "video", workDir)
			if cErr != nil {
				return cErr
			}
			applyXPlanVideoOriginFlags(copied, plan)
			m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
			mediaFiles = append(mediaFiles, *copied)
			if prev.DouyinVideo != nil {
				cp := *prev.DouyinVideo
				if cp.MediaID == "" {
					cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
				}
				dvInfo = &cp
			}
			if prev.Duration > 0 {
				durSec = prev.Duration
			}
		} else {
			applyXPlanVideoOriginFlags(vidMedia, plan)
			mediaFiles = mergeMediaFiles(mediaFiles, []library.MediaFile{*vidMedia})
			missing = clearMissingRecord(missing, videoRel)
			durSec = vidMedia.Duration
			// Preserve X API nominal tier-cap Bitrate (never overwrite with measured disk VBR),
			// while persisting probed MP4 FPS when the X API omits frame rate.
			dvInfo = &library.DouyinVideoInfo{
				MediaID:        library.SanitizeMediaToken(plan.MediaID),
				File:           videoRel,
				Gear:           plan.VideoGear,
				QualityName:    plan.QualityName,
				Codec:          firstNonEmptyStr(summaryPrimaryVideoCodec(vidSummary), plan.Codec),
				Width:          vidMedia.Width,
				Height:         vidMedia.Height,
				FPS:            firstPositiveInt(plan.FPS, vidSummary.FPS),
				Bitrate:        plan.Bitrate,
				AvailableGears: append([]string(nil), plan.AvailableGears...),
			}
		}
	}

	if dvInfo == nil && prev.DouyinVideo != nil && !sess.HasProtectedLocal() {
		cp := *prev.DouyinVideo
		if cp.MediaID == "" {
			cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
		}
		dvInfo = &cp
	}

	status := "complete"
	if len(missing) > 0 {
		status = "partial"
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(missing)
	}
	meta := buildMeta(status, mediaFiles, missing)
	stampCacheStandardAndAssets(&meta, plan.EditTs, plan.EditCount, buildPlanAssetIDs(plan))
	return sess.Commit(meta)
}

// applyXPlanVideoOriginFlags monotonically propagates origin and nested-origin
// ownership flags from an X single-video plan onto a staged or reused cover/video
// MediaFile so reuse, fallback, and fresh-download branches stay aligned.
func applyXPlanVideoOriginFlags(mf *library.MediaFile, plan WorkDownloadPlan) {
	if mf == nil {
		return
	}
	if plan.VideoFromOrigin {
		mf.FromOrigin = true
	}
	if plan.VideoFromNestedOrigin {
		mf.FromOrigin = true
		mf.FromNestedOrigin = true
	}
}

func (m *Manager) executeXPostTask(
	ctx context.Context,
	t *Task,
	plan WorkDownloadPlan,
	planner WorkPlanner,
	rawID string,
	previous library.ItemMetadata,
	exists bool,
	itemDir string,
	forward bool,
	via *library.ItemVia,
) (result error) {
	resolvedKey := firstNonEmptyStr(plan.ItemKey, t.ItemKey, library.CanonicalItemKey(string(site.X), "dynamic", rawID))
	sess, err := m.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:     t,
		Plan:     plan,
		Previous: previous,
		Exists:   exists,
		ItemDir:  itemDir,
		ItemKey:  resolvedKey,
		RawID:    rawID,
		SkipPreCheck: func(prev library.ItemMetadata, p WorkDownloadPlan, mode string, force bool) bool {
			// Monotonic Origin protection (Invariant #4): if a forwarded/quoted post's Origin later
			// became Unavailable while local V1 has valid Origin + media, keep local Origin on mode=="" && !forceOverwrite!
			return mode == "" && !force && prev.Origin != nil && !prev.Origin.Unavailable && p.OriginUnavailable
		},
	})
	if err != nil {
		return err
	}
	defer sess.Close(ctx, &result)

	prev := sess.Previous()
	cfg := sess.Settings()
	workDir := sess.WorkDir()
	workTask := sess.WorkTask()
	preserveOriginFiles := sess.SkippedPreCheck()

	editAdvanced := (plan.EditCount > 0 && plan.EditCount > prev.EditCount) ||
		(plan.EditTs > 0 && prev.EditTs > 0 && plan.EditTs > prev.EditTs)
	fullText, threadParts := buildXTextAndThread(rawID, plan, prev, sess.IsConflict(), sess.ForceOverwrite())
	if plan.Article != nil && (!plan.IsQuote || strings.TrimSpace(fullText) == "" || isOnlyHTTPURLs(fullText)) {
		fullText = mergeXArticleFallbackText(fullText, plan.Article)
	}
	fullText = sess.PreserveBodyText(fullText, editAdvanced)
	articleTitle := ""
	if plan.Article != nil {
		articleTitle = strings.TrimSpace(plan.Article.Title)
	}
	var title string
	if plan.IsQuote && strings.TrimSpace(plan.Title) != "" {
		title = firstNonEmptyStr(plan.Title, articleTitle, plan.Desc, fullText, t.Title, "X 帖子 "+rawID)
	} else {
		title = firstNonEmptyStr(articleTitle, plan.Title, plan.Desc, fullText, t.Title, "X 帖子 "+rawID)
	}
	canonicalURL := firstNonEmptyStr(sanitizeXCanonicalPageURL(plan.CanonicalURL), xFallbackCanonicalURL(rawID))
	t.Title = title
	t.AuthorName = firstNonEmptyStr(plan.AuthorName, t.AuthorName)
	t.AuthorFace = sanitizeXTaskURL(firstNonEmptyStr(plan.AuthorFace, t.AuthorFace))
	if len(plan.CoverURLs) > 0 {
		t.CoverURL = sanitizeXTaskURL(plan.CoverURLs[0])
	} else if plan.Article != nil && len(plan.Article.CoverURLs) > 0 {
		t.CoverURL = sanitizeXTaskURL(plan.Article.CoverURLs[0])
	}

	dynType := "word"
	typeLabel := "文字"
	if len(plan.Pages) > 0 || (preserveOriginFiles && len(prev.NotePages) > 0) {
		dynType = "draw"
		typeLabel = "图文"
	}
	if plan.Article != nil {
		dynType = "article"
		typeLabel = "文章"
	}
	if forward {
		dynType = "forward"
		typeLabel = resolveXForwardTypeLabel(plan, prev)
	}

	originMeta, preservedOrigin := sess.PreserveOrigin(buildXItemOrigin(plan, prev), 0)
	if preservedOrigin {
		preserveOriginFiles = true
	}
	inReplyToMeta := buildXItemReplyTarget(plan.InReplyTo, prev.InReplyTo)
	cardMeta := buildWeiboItemRichCard(plan.Card, prev.Card)

	var mediaFiles []library.MediaFile
	var notePages []library.NotePageRecord
	var missing []library.MissingRecord
	var partialErrors []string
	var articleMeta *library.ItemArticle

	sess.SetPartialMetaBuilder(func(runErr error) library.ItemMetadata {
		partialMissing := append([]library.MissingRecord(nil), missing...)
		if !isSiteStopError(runErr) {
			partialMissing = append(partialMissing, library.MissingRecord{
				Item:   "post",
				Reason: "X 帖子缓存尚未完成 (" + classifyDownloadError(runErr) + ")",
			})
		}
		return library.ItemMetadata{
			Version:     1,
			ID:          "dynamic:" + rawID,
			Site:        string(site.X),
			Kind:        "dynamic",
			Status:      "partial",
			Title:       title,
			Desc:        plan.Desc,
			Text:        fullText,
			DynamicType: dynType,
			TypeLabel:   typeLabel,
			URL:         canonicalURL,
			PubTs:       plan.PubTs,
			CachedAt:    prev.CachedAt,
			Author: library.ItemAuthor{
				Site:     string(site.X),
				UID:      plan.AuthorUID,
				UniqueID: strings.TrimSpace(plan.AuthorUniqueID),
				Name:     t.AuthorName,
				Face:     t.AuthorFace,
			},
			Media:        mergeMediaFiles(prev.Media, mediaFiles),
			NotePages:    notePages,
			Missing:      partialMissing,
			DirectCached: true,
			Via:          via,
			Origin:       originMeta,
			InReplyTo:    inReplyToMeta,
			Card:         cardMeta,
			Article:      articleMeta,
			Thread:       threadParts,
			Links:        buildWeiboItemLinks(plan.Links, prev.Links),
		}
	})

	refreshOncePlan := m.makeSinglePlanRefresherForSite(ctx, site.X, t.TargetID, planner)
	refreshFreshPlan := m.makeFreshPlanRefresherForSite(ctx, site.X, t.TargetID, planner)

	if plan.Article == nil && cfg.SaveCover && len(plan.CoverURLs) > 0 && len(plan.Pages) == 0 {
		localCoverPath := ""
		if sess.ShouldPreserveMonotonic() {
			for _, mf := range prev.Media {
				if mf.Role == "cover" && mediaIsValid(prev, mf.Path) {
					localCoverPath = mf.Path
					break
				}
			}
		}
		coverCandidates := buildXImageCandidateURLs(plan.CoverURLs)
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return buildXImageCandidateURLs(fresh.CoverURLs), nil
		})
		coverMedia, cErr := sess.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
			Site:            site.X,
			Role:            "cover",
			DstStem:         "cover",
			CanReuseLocal:   localCoverPath != "",
			AllowUpgrade:    true,
			LocalRel:        localCoverPath,
			CandidateURLs:   coverCandidates,
			Transport:       plan.Transport,
			RefreshURLs:     refreshCover,
			UpgradeOpts:     XImageSlotUpgradeOptions(prev.CacheStandardVersion, coverCandidates, true),
			DecodeLocalDims: true,
		})
		if cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			missing = append(missing, library.MissingRecord{
				Item:   "cover",
				Reason: "封面保存失败 (" + classifyDownloadError(cErr) + ")",
			})
		} else if coverMedia != nil {
			if plan.Card == nil && plan.OriginCard != nil {
				coverMedia.FromOrigin = true
			}
			mediaFiles = append(mediaFiles, *coverMedia)
		}
	}

	// Monotonic fromOrigin media preservation when remote Origin became unavailable!
	var preservedVideo *library.DouyinVideoInfo
	if sess.ShouldPreserveMonotonic() && preserveOriginFiles && len(plan.Pages) == 0 {
		for _, mf := range prev.Media {
			if mf.FromOrigin && mediaIsValid(prev, mf.Path) {
				var copied *library.MediaFile
				var rErr error
				if mf.Role == "image" || mf.Role == "cover" {
					copied, rErr = copyXLocalImageToStage(prev, mf.Path, mf.Path, mf.Role, workDir)
				} else {
					copied, rErr = copyLocalMediaToStageAs(prev, mf.Path, mf.Path, mf.Role, workDir)
				}
				if rErr == nil {
					copied.FromOrigin = true
					copied.FromNestedOrigin = mf.FromNestedOrigin
					mediaFiles = append(mediaFiles, *copied)
				}
			}
		}
		for _, np := range prev.NotePages {
			if np.FromOrigin {
				notePages = append(notePages, np)
			}
		}
		if prev.DouyinVideo != nil && prev.Origin != nil && prev.Origin.VideoFromOrigin && mediaIsValid(prev, prev.DouyinVideo.File) {
			cp := *prev.DouyinVideo
			preservedVideo = &cp
		}
	}

	for i, page := range plan.Pages {
		slot := sess.ResolvePageSlot(i, page)
		remotePageIdx := slot.RemotePageIdx
		pageIdx := slot.PageIdx
		prefix := slot.Prefix
		reusableLP := slot.ReusableLocal
		canReuseLocal := slot.CanReuseLocal
		cleanPageMediaID := slot.CleanMediaID
		unverifiedLocalSlot := slot.UnverifiedLocalSlot
		pageKind := strings.ToLower(strings.TrimSpace(page.Kind))
		if pageKind == "animated_gif" {
			pageKind = "gif"
		}
		if pageKind == "" {
			if len(page.VideoURLs) > 0 || page.HLSOnly {
				pageKind = "video"
			} else {
				pageKind = "image"
			}
		}

		switch pageKind {
		case "image":
			if len(page.ImageURLs) == 0 && strings.TrimSpace(page.UnavailableReason) != "" {
				if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Image != "" && mediaIsValid(prev, reusableLP.Image) {
					return wrapRemoteDegradedMsg(page.UnavailableReason)
				}
				missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: page.UnavailableReason})
				partialErrors = append(partialErrors, page.UnavailableReason)
				notePages = append(notePages, library.NotePageRecord{Index: pageIdx, Kind: "image", MediaID: cleanPageMediaID, FromOrigin: page.FromOrigin, FromNestedOrigin: page.FromNestedOrigin, Width: page.Width, Height: page.Height})
				continue
			}
			imgCandidates := buildXImageCandidateURLs(page.ImageURLs)
			refreshImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
				if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
					return buildXImageCandidateURLs(p.ImageURLs), nil
				}
				return nil, nil
			})
			imgMedia, imgErr := sess.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
				Site:            site.X,
				Role:            "image",
				DstStem:         prefix,
				CanReuseLocal:   canReuseLocal,
				AllowUpgrade:    !unverifiedLocalSlot,
				LocalRel:        reusableLP.Image,
				LocalW:          reusableLP.Width,
				LocalH:          reusableLP.Height,
				CandidateURLs:   imgCandidates,
				PlannedW:        page.Width,
				PlannedH:        page.Height,
				Transport:       plan.Transport,
				RefreshURLs:     refreshImg,
				UpgradeOpts:     XImageSlotUpgradeOptions(prev.CacheStandardVersion, imgCandidates, false),
				DecodeLocalDims: true,
			})
			if imgErr != nil {
				if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
					return imgErr
				}
				reason := fmt.Sprintf("第 %02d 张图片下载失败 (%s)", pageIdx, classifyDownloadError(imgErr))
				hasValidLocalSlot := sess.HasProtectedLocal() && canReuseLocal && reusableLP.Image != "" && mediaIsValid(prev, reusableLP.Image)
				degErr, recDeg := sess.HandleProtectedSlotFailure(hasValidLocalSlot, canReuseLocal, imgErr, reason)
				if degErr != nil {
					return degErr
				}
				missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: reason})
				if recDeg || !sess.IsConflict() {
					partialErrors = append(partialErrors, reason)
				}
				notePages = append(notePages, library.NotePageRecord{Index: pageIdx, Kind: "image", MediaID: cleanPageMediaID, FromOrigin: page.FromOrigin, FromNestedOrigin: page.FromNestedOrigin, Width: page.Width, Height: page.Height})
				continue
			}
			imgMedia.FromOrigin = page.FromOrigin
			imgMedia.FromNestedOrigin = page.FromNestedOrigin
			mediaFiles = append(mediaFiles, *imgMedia)
			notePages = append(notePages, library.NotePageRecord{
				Index:            pageIdx,
				Kind:             "image",
				MediaID:          cleanPageMediaID,
				FromOrigin:       page.FromOrigin,
				FromNestedOrigin: page.FromNestedOrigin,
				Image:            imgMedia.Path,
				Width:            firstPositiveInt(imgMedia.Width, page.Width),
				Height:           firstPositiveInt(imgMedia.Height, page.Height),
			})

		case "gif":
			// X serves animated GIFs as muted looping progressive MP4s (images/NN.mp4, role "video", gif: true) plus poster image.
			var coverRel string
			if len(page.ImageURLs) > 0 {
				coverCandidates := buildXImageCandidateURLs(page.ImageURLs)
				refreshPageCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return buildXImageCandidateURLs(p.ImageURLs), nil
					}
					return nil, nil
				})
				// GIF poster covers pass 0,0 (never video/GIF dims) so cover manifest dims reflect real cover pixels.
				coverMedia, cErr := sess.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
					Site:            site.X,
					Role:            "cover",
					DstStem:         prefix,
					CanReuseLocal:   canReuseLocal,
					AllowUpgrade:    !unverifiedLocalSlot,
					LocalRel:        reusableLP.Cover,
					CandidateURLs:   coverCandidates,
					Transport:       plan.Transport,
					RefreshURLs:     refreshPageCover,
					UpgradeOpts:     XImageSlotUpgradeOptions(prev.CacheStandardVersion, coverCandidates, true),
					DecodeLocalDims: true,
				})
				if cErr != nil {
					if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
						return cErr
					}
					reason := fmt.Sprintf("第 %02d 项动图封面下载失败 (%s)", pageIdx, classifyDownloadError(cErr))
					missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d.cover", pageIdx), Reason: reason})
					partialErrors = append(partialErrors, reason)
				} else if coverMedia != nil {
					coverMedia.FromOrigin = page.FromOrigin
					coverMedia.FromNestedOrigin = page.FromNestedOrigin
					coverRel = coverMedia.Path
					mediaFiles = append(mediaFiles, *coverMedia)
				}
			}

			videoRel := fmt.Sprintf("images/%02d.mp4", pageIdx)
			rec := library.NotePageRecord{
				Index:            pageIdx,
				Kind:             "video",
				MediaID:          cleanPageMediaID,
				GIF:              true,
				FromOrigin:       page.FromOrigin,
				FromNestedOrigin: page.FromNestedOrigin,
				Cover:            coverRel,
				Width:            page.Width,
				Height:           page.Height,
				Duration:         page.DurationSec,
			}
			gifURLs, sawHLS := filterProgressiveXVideoURLs(page.VideoURLs)
			gifHLSOnly := len(gifURLs) == 0 && (page.HLSOnly || sawHLS || isXPageHLSOnly(page))
			if gifHLSOnly && len(page.HLSURLs) == 0 {
				if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video) {
					if !isLocalVideoCachedFromHLS(reusableLP.VideoInfo) {
						reason := buildXPageHLSOnlyReason(prev, reusableLP, page, pageIdx, true)
						return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
					}
				} else {
					m.setFileError(workTask, "video", videoRel, XHLSOnlyMissingReason)
					missing = append(missing, library.MissingRecord{Item: videoRel, Reason: XHLSOnlyMissingReason})
					partialErrors = append(partialErrors, XHLSOnlyMissingReason)
					notePages = append(notePages, rec)
					continue
				}
			}
			if gifHLSOnly && sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video) && !isLocalVideoCachedFromHLS(reusableLP.VideoInfo) {
				reason := buildXPageHLSOnlyReason(prev, reusableLP, page, pageIdx, true)
				return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
			}
			if len(gifURLs) == 0 && !gifHLSOnly && strings.TrimSpace(page.UnavailableReason) != "" {
				if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video) {
					return wrapRemoteDegradedMsg(page.UnavailableReason)
				}
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: page.UnavailableReason})
				partialErrors = append(partialErrors, page.UnavailableReason)
				notePages = append(notePages, rec)
				continue
			}

			var vidMedia *library.MediaFile
			var detectedCodec string
			var detectedFPS int
			var gifDownloadedViaHLS bool
			var vErr error
			if sess.HasProtectedLocal() && !sess.ForceOverwrite() && canReuseLocal && reusableLP.Video != "" &&
				(!isLocalVideoCachedFromHLS(reusableLP.VideoInfo) || gifHLSOnly) {
				if copied, rErr := copyLocalMediaToStageAs(prev, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
					copied.GIF = true
					vidMedia = copied
					if reusableLP.VideoInfo != nil {
						detectedCodec = reusableLP.VideoInfo.Codec
						detectedFPS = reusableLP.VideoInfo.FPS
					}
				}
			}
			if vidMedia == nil && gifHLSOnly && len(page.HLSURLs) == 0 {
				return wrapRemoteDegradedMsg("源站视频仅提供不可缓存的分段流，已保留本地视频")
			}
			if vidMedia == nil && gifHLSOnly && len(page.HLSURLs) > 0 {
				refreshGIFHLS := func() ([]string, error) {
					fresh, err := refreshFreshPlan()
					if err != nil {
						return nil, err
					}
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return p.HLSURLs, nil
					}
					return nil, nil
				}
				var vidSummary MuxTrackSummary
				vidMedia, vidSummary, vErr = m.cacheHLSVODMediaFile(
					ctx, workTask, workDir, prev, sess.ExistsUnprotected(), "video", videoRel, page.HLSURLs,
					page.DurationSec, page.Width, page.Height, true, plan.Transport, refreshGIFHLS, false,
				)
				detectedCodec = summaryPrimaryVideoCodec(vidSummary)
				detectedFPS = vidSummary.FPS
				if vErr == nil && vidMedia != nil {
					gifDownloadedViaHLS = true
				}
			} else if vidMedia == nil {
				refreshGIFVideo := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						mp4s, _ := filterProgressiveXVideoURLs(p.VideoURLs)
						return mp4s, nil
					}
					return nil, nil
				})
				var vidSummary MuxTrackSummary
				vidMedia, vidSummary, vErr = m.cacheXSingleMP4(ctx, workTask, workDir, prev, sess.ExistsUnprotected(), videoRel, gifURLs, page.DurationSec, page.Width, page.Height, true, plan.Transport, refreshGIFVideo)
				detectedCodec = summaryPrimaryVideoCodec(vidSummary)
				detectedFPS = vidSummary.FPS
				if vErr != nil && sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && ctx.Err() == nil && !isStorageError(vErr) {
					if copied, rErr := copyLocalMediaToStageAllowModified(prev, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
						copied.GIF = true
						vidMedia, vErr = copied, nil
						if reusableLP.VideoInfo != nil {
							detectedCodec = reusableLP.VideoInfo.Codec
							detectedFPS = reusableLP.VideoInfo.FPS
						}
					}
				}
			}
			if vErr != nil {
				if isSiteStopError(vErr) || isStorageError(vErr) || ctx.Err() != nil {
					return vErr
				}
				reason := fmt.Sprintf("第 %02d 项动图视频下载失败 (%s)", pageIdx, classifyDownloadError(vErr))
				if isHLSUnsupportedForPartial(vErr) {
					if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValidOrLocallyModified(prev, reusableLP.Video) {
						return wrapRemoteDegraded(vErr)
					}
					reason = hlsUnsupportedReason(vErr, XHLSOnlyMissingReason)
				}
				hasValidLocalVid := sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video)
				degErr, recDeg := sess.HandleProtectedSlotFailure(hasValidLocalVid, canReuseLocal, vErr, reason)
				if degErr != nil {
					return degErr
				}
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: reason})
				if recDeg || !sess.IsConflict() {
					partialErrors = append(partialErrors, reason)
				}
			} else if vidMedia != nil {
				vidMedia.GIF = true
				vidMedia.FromOrigin = page.FromOrigin
				vidMedia.FromNestedOrigin = page.FromNestedOrigin
				rec.Video = vidMedia.Path
				if vidMedia.Duration > 0 {
					rec.Duration = vidMedia.Duration
				}
				if vidMedia.Width > 0 {
					rec.Width = vidMedia.Width
				}
				if vidMedia.Height > 0 {
					rec.Height = vidMedia.Height
				}
				gifGear := page.Gear
				if gifDownloadedViaHLS {
					gifGear = hlsCachedGear
				}
				rec.VideoInfo = &library.DouyinVideoInfo{
					MediaID:     cleanPageMediaID,
					File:        vidMedia.Path,
					Gear:        gifGear,
					QualityName: page.QualityName,
					Codec:       firstNonEmptyStr(detectedCodec, page.Codec),
					Width:       rec.Width,
					Height:      rec.Height,
					FPS:         firstPositiveInt(page.FPS, detectedFPS),
					Bitrate:     page.Bitrate,
				}
				mediaFiles = append(mediaFiles, *vidMedia)
			}
			notePages = append(notePages, rec)

		case "video":
			var coverRel string
			if len(page.ImageURLs) > 0 {
				coverCandidates := buildXImageCandidateURLs(page.ImageURLs)
				refreshPageCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return buildXImageCandidateURLs(p.ImageURLs), nil
					}
					return nil, nil
				})
				// Video poster covers pass 0,0 (never video dims) so cover manifest dims reflect real cover pixels.
				coverMedia, cErr := sess.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
					Site:            site.X,
					Role:            "cover",
					DstStem:         prefix,
					CanReuseLocal:   canReuseLocal,
					AllowUpgrade:    !unverifiedLocalSlot,
					LocalRel:        reusableLP.Cover,
					CandidateURLs:   coverCandidates,
					Transport:       plan.Transport,
					RefreshURLs:     refreshPageCover,
					UpgradeOpts:     XImageSlotUpgradeOptions(prev.CacheStandardVersion, coverCandidates, true),
					DecodeLocalDims: true,
				})
				if cErr != nil {
					if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
						return cErr
					}
					reason := fmt.Sprintf("第 %02d 项视频封面下载失败 (%s)", pageIdx, classifyDownloadError(cErr))
					missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d.cover", pageIdx), Reason: reason})
					partialErrors = append(partialErrors, reason)
				} else if coverMedia != nil {
					coverMedia.FromOrigin = page.FromOrigin
					coverMedia.FromNestedOrigin = page.FromNestedOrigin
					coverRel = coverMedia.Path
					mediaFiles = append(mediaFiles, *coverMedia)
				}
			}

			videoRel := fmt.Sprintf("images/%02d.mp4", pageIdx)
			rec := library.NotePageRecord{
				Index:            pageIdx,
				Kind:             "video",
				MediaID:          cleanPageMediaID,
				FromOrigin:       page.FromOrigin,
				FromNestedOrigin: page.FromNestedOrigin,
				Cover:            coverRel,
				Width:            page.Width,
				Height:           page.Height,
				Duration:         page.DurationSec,
			}
			progressiveURLs, sawHLS := filterProgressiveXVideoURLs(page.VideoURLs)
			pageHLSOnly := len(progressiveURLs) == 0 && (page.HLSOnly || sawHLS || isXPageHLSOnly(page))
			if pageHLSOnly && len(page.HLSURLs) == 0 {
				if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video) {
					if !isLocalVideoCachedFromHLS(reusableLP.VideoInfo) {
						reason := buildXPageHLSOnlyReason(prev, reusableLP, page, pageIdx, false)
						return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
					}
				} else {
					m.setFileError(workTask, "video", videoRel, XHLSOnlyMissingReason)
					missing = append(missing, library.MissingRecord{Item: videoRel, Reason: XHLSOnlyMissingReason})
					partialErrors = append(partialErrors, XHLSOnlyMissingReason)
					notePages = append(notePages, rec)
					continue
				}
			}
			if pageHLSOnly && sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video) && !isLocalVideoCachedFromHLS(reusableLP.VideoInfo) {
				reason := buildXPageHLSOnlyReason(prev, reusableLP, page, pageIdx, false)
				return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
			}
			if len(progressiveURLs) == 0 && !pageHLSOnly && strings.TrimSpace(page.UnavailableReason) != "" {
				if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video) {
					return wrapRemoteDegradedMsg(page.UnavailableReason)
				}
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: page.UnavailableReason})
				partialErrors = append(partialErrors, page.UnavailableReason)
				notePages = append(notePages, rec)
				continue
			}

			var vidMedia *library.MediaFile
			var vidSummary MuxTrackSummary
			var vErr error
			reusedLocalVideo := false
			pageDownloadedViaHLS := false
			prevPageW, prevPageH := 0, 0
			if reusableLP.VideoInfo != nil {
				prevPageW, prevPageH = reusableLP.VideoInfo.Width, reusableLP.VideoInfo.Height
			}
			if prevPageW <= 0 || prevPageH <= 0 {
				prevPageW = firstPositiveInt(prevPageW, reusableLP.Width)
				prevPageH = firstPositiveInt(prevPageH, reusableLP.Height)
			}
			if (prevPageW <= 0 || prevPageH <= 0) && reusableLP.Video != "" {
				if prevMF, ok := findMediaFileByPath(prev.Media, reusableLP.Video); ok {
					prevPageW = firstPositiveInt(prevPageW, prevMF.Width)
					prevPageH = firstPositiveInt(prevPageH, prevMF.Height)
				}
			}
			pageUpgradesLocal := !unverifiedLocalSlot && (reusableLP.VideoInfo == nil || xNotePageVideoNeedsUpgrade(reusableLP.VideoInfo, page))
			if sess.HasProtectedLocal() && !sess.ForceOverwrite() && canReuseLocal && reusableLP.Video != "" && !pageUpgradesLocal {
				vidMedia, _ = copyLocalMediaToStageAs(prev, reusableLP.Video, videoRel, "video", workDir)
				if vidMedia != nil {
					reusedLocalVideo = true
				}
			}
			if vidMedia == nil && pageHLSOnly && len(page.HLSURLs) == 0 {
				return wrapRemoteDegradedMsg("源站视频仅提供不可缓存的分段流，已保留本地视频")
			}
			if vidMedia == nil && pageHLSOnly && len(page.HLSURLs) > 0 {
				refreshPageHLS := func() ([]string, error) {
					fresh, err := refreshFreshPlan()
					if err != nil {
						return nil, err
					}
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return p.HLSURLs, nil
					}
					return nil, nil
				}
				vidMedia, vidSummary, vErr = m.cacheHLSVODMediaFile(
					ctx, workTask, workDir, prev, sess.ExistsUnprotected(), "video", videoRel, page.HLSURLs,
					page.DurationSec, page.Width, page.Height, false, plan.Transport, refreshPageHLS, false,
				)
				if vErr == nil && vidMedia != nil {
					pageDownloadedViaHLS = true
				}
			} else if vidMedia == nil {
				refreshPageVideo := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						mp4s, _ := filterProgressiveXVideoURLs(p.VideoURLs)
						return mp4s, nil
					}
					return nil, nil
				})
				vidMedia, vidSummary, vErr = m.cacheXSingleMP4(ctx, workTask, workDir, prev, sess.ExistsUnprotected(), videoRel, progressiveURLs, page.DurationSec, page.Width, page.Height, false, plan.Transport, refreshPageVideo)
				if vErr == nil && vidMedia != nil && sess.ShouldPreserveMonotonic() && canReuseLocal &&
					reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video) &&
					prevPageW > 0 && prevPageH > 0 &&
					vidMedia.Width > 0 && vidMedia.Height > 0 &&
					int64(vidMedia.Width)*int64(vidMedia.Height) < int64(prevPageW)*int64(prevPageH) {
					// Post-download video pixel non-downgrade guard for mixed-post video page upgrades.
					if stagedNewFull, rErr := resolveStageOrItemPath(workDir, videoRel); rErr == nil {
						_ = os.Remove(stagedNewFull)
					}
					if copied, rErr := copyLocalMediaToStageAs(prev, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
						m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
						vidMedia = copied
						reusedLocalVideo = true
					}
				}
				if vErr != nil && sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && ctx.Err() == nil && !isStorageError(vErr) && !isSiteStopError(vErr) {
					if copied, rErr := copyLocalMediaToStageAllowModified(prev, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
						vidMedia, vErr = copied, nil
						reusedLocalVideo = true
					}
				}
			}
			if vErr != nil {
				if isSiteStopError(vErr) || isStorageError(vErr) || ctx.Err() != nil {
					return vErr
				}
				reason := fmt.Sprintf("第 %02d 项视频下载失败 (%s)", pageIdx, classifyDownloadError(vErr))
				if isHLSUnsupportedForPartial(vErr) {
					if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValidOrLocallyModified(prev, reusableLP.Video) {
						return wrapRemoteDegraded(vErr)
					}
					reason = hlsUnsupportedReason(vErr, XHLSOnlyMissingReason)
				}
				hasValidLocalVid := sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video)
				degErr, recDeg := sess.HandleProtectedSlotFailure(hasValidLocalVid, canReuseLocal, vErr, reason)
				if degErr != nil {
					return degErr
				}
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: reason})
				if recDeg || !sess.IsConflict() {
					partialErrors = append(partialErrors, reason)
				}
			} else if vidMedia != nil {
				vidMedia.FromOrigin = page.FromOrigin
				vidMedia.FromNestedOrigin = page.FromNestedOrigin
				rec.Video = vidMedia.Path
				if vidMedia.Duration > 0 {
					rec.Duration = vidMedia.Duration
				}
				if vidMedia.Width > 0 {
					rec.Width = vidMedia.Width
				}
				if vidMedia.Height > 0 {
					rec.Height = vidMedia.Height
				}
				if reusedLocalVideo && reusableLP.VideoInfo != nil {
					cp := *reusableLP.VideoInfo
					cp.File = vidMedia.Path
					if cleanPageMediaID != "" {
						cp.MediaID = cleanPageMediaID
					}
					if cp.Width > 0 {
						rec.Width = cp.Width
					}
					if cp.Height > 0 {
						rec.Height = cp.Height
					}
					rec.VideoInfo = &cp
				} else if reusedLocalVideo {
					rec.VideoInfo = &library.DouyinVideoInfo{
						MediaID: cleanPageMediaID,
						File:    vidMedia.Path,
						Width:   rec.Width,
						Height:  rec.Height,
					}
				} else {
					// Preserve X API nominal tier-cap Bitrate (never overwrite with measured disk VBR),
					// while persisting probed MP4 FPS when the X API omits frame rate.
					pageGear := page.Gear
					pageQName := page.QualityName
					pageBitrate := page.Bitrate
					if pageDownloadedViaHLS {
						pageGear = hlsCachedGear
						pageQName = firstNonEmptyStr(pageQName, hlsQualityLabel(vidSummary))
						pageBitrate = firstPositiveInt64(vidSummary.Bitrate, page.Bitrate)
					}
					rec.VideoInfo = &library.DouyinVideoInfo{
						MediaID:     cleanPageMediaID,
						File:        vidMedia.Path,
						Gear:        pageGear,
						QualityName: pageQName,
						Codec:       firstNonEmptyStr(summaryPrimaryVideoCodec(vidSummary), page.Codec),
						Width:       rec.Width,
						Height:      rec.Height,
						FPS:         firstPositiveInt(page.FPS, vidSummary.FPS),
						Bitrate:     pageBitrate,
					}
				}
				mediaFiles = append(mediaFiles, *vidMedia)
			}
			notePages = append(notePages, rec)

		default:
			var savedImg string
			var savedW, savedH int
			if len(page.ImageURLs) > 0 {
				imgCandidates := buildXImageCandidateURLs(page.ImageURLs)
				refreshUnknownImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return buildXImageCandidateURLs(p.ImageURLs), nil
					}
					return nil, nil
				})
				if imgMedia, imgErr := m.cacheSniffedImageWithUpgradeOpts(
					ctx, workTask, workDir, prev, sess.ExistsUnprotected(), "image", prefix, imgCandidates, page.Width, page.Height, plan.Transport, refreshUnknownImg,
					XImageSlotUpgradeOptions(prev.CacheStandardVersion, imgCandidates, false),
				); imgErr != nil {
					if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
						return imgErr
					}
				} else if imgMedia != nil {
					imgMedia.FromOrigin = page.FromOrigin
					imgMedia.FromNestedOrigin = page.FromNestedOrigin
					savedImg = imgMedia.Path
					savedW, savedH = imgMedia.Width, imgMedia.Height
					mediaFiles = append(mediaFiles, *imgMedia)
				}
			}
			unkTag := firstNonEmptyStr(page.UnknownKind, pageKind, "unknown")
			reason := firstNonEmptyStr(page.UnknownReason, fmt.Sprintf("第 %02d 项包含暂不支持的媒体类型 (%s)", pageIdx, unkTag))
			missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: reason})
			notePages = append(notePages, library.NotePageRecord{
				Index:            pageIdx,
				Kind:             "unknown",
				MediaID:          cleanPageMediaID,
				FromOrigin:       page.FromOrigin,
				FromNestedOrigin: page.FromNestedOrigin,
				UnknownKind:      unkTag,
				Image:            savedImg,
				Width:            firstPositiveInt(savedW, page.Width),
				Height:           firstPositiveInt(savedH, page.Height),
			})
		}
	}

	var relocatedPrevArtRels map[string]bool
	if plan.Article != nil {
		artMeta, artMedia, artMissing, artPartialErrs, relocatedRels, artErr := m.downloadXArticleAssets(
			ctx, sess, plan, title, fullText, len(plan.Pages), refreshOncePlan,
		)
		if artErr != nil {
			return artErr
		}
		articleMeta = artMeta
		mediaFiles = append(mediaFiles, artMedia...)
		missing = append(missing, artMissing...)
		partialErrors = append(partialErrors, artPartialErrs...)
		relocatedPrevArtRels = relocatedRels
	} else if prev.Article != nil && !sess.IsConflict() && !sess.ForceOverwrite() {
		articleMeta = library.SanitizeItemArticle(prev.Article, string(site.X))
		if sess.HasProtectedLocal() && articleMeta != nil {
			havePath := make(map[string]bool, len(mediaFiles))
			for _, mf := range mediaFiles {
				havePath[mf.Path] = true
			}
			copyPrevArtFile := func(rel, role string) {
				if rel == "" || havePath[rel] || !mediaIsValid(prev, rel) {
					return
				}
				if copied, rErr := copyXLocalImageToStage(prev, rel, rel, role, workDir); rErr == nil {
					mediaFiles = append(mediaFiles, *copied)
					havePath[rel] = true
				}
			}
			copyPrevArtFile(articleMeta.CoverRel, "cover")
			for _, blk := range articleMeta.Blocks {
				copyPrevArtFile(blk.MediaRel, "image")
			}
		}
	}

	if err := sess.CheckProtectedPartialErrors(partialErrors, "新版部分媒体已失效，已保留本地原文件"); err != nil {
		return err
	}

	status := "complete"
	if len(missing) > 0 || len(partialErrors) > 0 {
		status = "partial"
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(missing)
	}

	var prevOverride *library.ItemMetadata
	if len(relocatedPrevArtRels) > 0 && len(prev.Media) > 0 {
		cp := prev
		filtered := make([]library.MediaFile, 0, len(prev.Media))
		for _, mf := range prev.Media {
			if relocatedPrevArtRels[mf.Path] {
				continue
			}
			filtered = append(filtered, mf)
		}
		cp.Media = filtered
		prevOverride = &cp
	}
	mediaFiles, notePages = sess.FinalizeNotePages(mediaFiles, notePages, prevOverride)

	meta := library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:" + rawID,
		Site:        string(site.X),
		Kind:        "dynamic",
		Status:      status,
		Title:       title,
		Desc:        plan.Desc,
		Text:        fullText,
		DynamicType: dynType,
		TypeLabel:   typeLabel,
		URL:         canonicalURL,
		PubTs:       plan.PubTs,
		CachedAt:    prev.CachedAt,
		Author: library.ItemAuthor{
			Site:     string(site.X),
			UID:      plan.AuthorUID,
			UniqueID: strings.TrimSpace(plan.AuthorUniqueID),
			Name:     t.AuthorName,
			Face:     t.AuthorFace,
		},
		Media:        mediaFiles,
		DouyinVideo:  preservedVideo,
		NotePages:    notePages,
		Missing:      missing,
		DirectCached: true,
		Via:          via,
		Origin:       originMeta,
		InReplyTo:    inReplyToMeta,
		Card:         cardMeta,
		Article:      articleMeta,
		Thread:       threadParts,
		Links:        buildWeiboItemLinks(plan.Links, prev.Links),
	}
	stampCacheStandardAndAssets(&meta, plan.EditTs, plan.EditCount, buildMergedAssetIDsFromPages(plan, notePages))
	return sess.Commit(meta, relocatedPrevArtRels)
}

func isOnlyHTTPURLs(s string) bool {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return false
	}
	for _, f := range fields {
		lf := strings.ToLower(f)
		if !strings.HasPrefix(lf, "http://") && !strings.HasPrefix(lf, "https://") {
			return false
		}
	}
	return true
}

func mergeXArticleFallbackText(hostText string, art *PlannedArticle) string {
	host := strings.TrimSpace(hostText)
	if art == nil {
		return host
	}
	artPlain := firstNonEmptyStr(strings.TrimSpace(art.PlainText), strings.TrimSpace(art.Title))
	if artPlain == "" {
		return host
	}
	if host == "" || isOnlyHTTPURLs(host) {
		return artPlain
	}
	if strings.Contains(host, artPlain) {
		return host
	}
	if strings.Contains(artPlain, host) {
		return artPlain
	}
	return host + "\n\n" + artPlain
}

func (m *Manager) downloadXArticleAssets(
	ctx context.Context,
	sess *workSwapSession,
	plan WorkDownloadPlan,
	fallbackTitle string,
	fallbackPlainText string,
	imageIndexOffset int,
	refreshOncePlan func() (WorkDownloadPlan, error),
) (*library.ItemArticle, []library.MediaFile, []library.MissingRecord, []string, map[string]bool, error) {
	if plan.Article == nil {
		return nil, nil, nil, nil, nil, nil
	}
	previous := sess.Previous()
	isConflict := sess.IsConflict()
	forceOverwrite := sess.ForceOverwrite()

	art := &library.ItemArticle{
		Title:     firstNonEmptyStr(strings.TrimSpace(plan.Article.Title), fallbackTitle),
		PlainText: firstNonEmptyStr(strings.TrimSpace(plan.Article.PlainText), fallbackPlainText),
	}
	var mediaFiles []library.MediaFile
	var missing []library.MissingRecord
	var partialErrors []string

	findPrevCoverRel := func() string {
		if previous.Article != nil && previous.Article.CoverRel != "" && mediaIsValid(previous, previous.Article.CoverRel) {
			return previous.Article.CoverRel
		}
		for _, mf := range previous.Media {
			if mf.Role == "cover" && mediaIsValid(previous, mf.Path) {
				return mf.Path
			}
		}
		return ""
	}
	// Map previous valid inline article images by their 0-based image ordinal
	// (derived from saved slot index minus len(previous.NotePages)) instead of raw
	// block index so prepended/removed non-image blocks (e.g. embedded video captions)
	// or partial-download gaps never shift local image reuse across slots.
	prevArtImgByOrd := make(map[int]string)
	var prevArtImgSeq []string
	allPrevNumbered := true
	if previous.Article != nil && len(previous.Article.Blocks) > 0 {
		prevOffset := len(previous.NotePages)
		for _, pblk := range previous.Article.Blocks {
			rel := strings.TrimSpace(pblk.MediaRel)
			if rel == "" || !mediaIsValid(previous, rel) {
				continue
			}
			prevArtImgSeq = append(prevArtImgSeq, rel)
			if slotIdx, ok := parseXArticleImageSlotIndex(rel); ok && slotIdx > prevOffset {
				ord := slotIdx - prevOffset - 1
				if _, seen := prevArtImgByOrd[ord]; !seen {
					prevArtImgByOrd[ord] = rel
				}
			} else {
				allPrevNumbered = false
			}
		}
	}
	usedPrevArtRels := make(map[string]bool)
	relocatedPrevArtRels := make(map[string]bool)
	findPrevBlockImgRel := func(imgOrd int) string {
		if imgOrd < 0 {
			return ""
		}
		if rel, ok := prevArtImgByOrd[imgOrd]; ok && !usedPrevArtRels[rel] {
			return rel
		}
		if !allPrevNumbered && imgOrd < len(prevArtImgSeq) {
			if rel := prevArtImgSeq[imgOrd]; rel != "" && !usedPrevArtRels[rel] {
				return rel
			}
		}
		return ""
	}

	coverURLs := plan.Article.CoverURLs
	if len(coverURLs) == 0 {
		coverURLs = plan.CoverURLs
	}
	if len(coverURLs) > 0 {
		prevCover := findPrevCoverRel()
		coverCandidates := buildXImageCandidateURLs(coverURLs)
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			if fresh.Article != nil && len(fresh.Article.CoverURLs) > 0 {
				return buildXImageCandidateURLs(fresh.Article.CoverURLs), nil
			}
			return buildXImageCandidateURLs(fresh.CoverURLs), nil
		})
		coverIsDimensionless := plan.Article.CoverWidth <= 0 || plan.Article.CoverHeight <= 0
		coverMedia, cErr := sess.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
			Site:            site.X,
			Role:            "cover",
			DstStem:         "cover",
			CanReuseLocal:   !isConflict && prevCover != "",
			AllowUpgrade:    true,
			LocalRel:        prevCover,
			CandidateURLs:   coverCandidates,
			PlannedW:        plan.Article.CoverWidth,
			PlannedH:        plan.Article.CoverHeight,
			Transport:       plan.Transport,
			RefreshURLs:     refreshCover,
			UpgradeOpts:     XImageSlotUpgradeOptions(previous.CacheStandardVersion, coverCandidates, coverIsDimensionless),
			DecodeLocalDims: true,
		})
		if cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return nil, nil, nil, nil, nil, cErr
			}
			reason := "文章封面下载失败 (" + classifyDownloadError(cErr) + ")"
			degErr, recDeg := sess.HandleProtectedSlotFailure(prevCover != "", !isConflict && prevCover != "", cErr, reason)
			if degErr != nil {
				return nil, nil, nil, nil, nil, degErr
			}
			missing = append(missing, library.MissingRecord{Item: "cover", Reason: reason})
			if recDeg || !isConflict {
				partialErrors = append(partialErrors, reason)
			}
		} else if coverMedia != nil {
			art.CoverRel = coverMedia.Path
			mediaFiles = append(mediaFiles, *coverMedia)
		}
	}

	nextImgIdx := imageIndexOffset
	articleImgOrd := 0
	if len(plan.Article.Blocks) > 0 {
		art.Blocks = make([]library.ItemArticleBlock, 0, len(plan.Article.Blocks))
		for _, blk := range plan.Article.Blocks {
			itemBlk := library.ItemArticleBlock{
				Type:    blk.Type,
				Text:    strings.TrimSpace(blk.Text),
				Links:   buildWeiboItemLinks(blk.Links, nil),
				TweetID: strings.TrimSpace(blk.TweetID),
			}
			if len(blk.ImageURLs) > 0 {
				imgOrd := articleImgOrd
				articleImgOrd++
				nextImgIdx++
				imgIdx := nextImgIdx
				prefix := fmt.Sprintf("images/%02d", imgIdx)
				prevRel := findPrevBlockImgRel(imgOrd)
				imgCandidates := buildXImageCandidateURLs(blk.ImageURLs)
				refreshImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if fresh.Article != nil {
						freshOrd := 0
						for _, fblk := range fresh.Article.Blocks {
							if len(fblk.ImageURLs) == 0 {
								continue
							}
							if freshOrd == imgOrd {
								return buildXImageCandidateURLs(fblk.ImageURLs), nil
							}
							freshOrd++
						}
					}
					return nil, nil
				})
				imgMedia, imgErr := sess.StageOrUpgradeImageSlot(ctx, workImageSlotRequest{
					Site:            site.X,
					Role:            "image",
					DstStem:         prefix,
					CanReuseLocal:   !isConflict && prevRel != "",
					AllowUpgrade:    true,
					LocalRel:        prevRel,
					CandidateURLs:   imgCandidates,
					PlannedW:        blk.Width,
					PlannedH:        blk.Height,
					Transport:       plan.Transport,
					RefreshURLs:     refreshImg,
					UpgradeOpts:     XImageSlotUpgradeOptions(previous.CacheStandardVersion, imgCandidates, false),
					DecodeLocalDims: true,
				})
				if imgErr != nil {
					if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
						return nil, nil, nil, nil, nil, imgErr
					}
					reason := fmt.Sprintf("文章第 %02d 张内嵌图下载失败 (%s)", imgIdx, classifyDownloadError(imgErr))
					degErr, recDeg := sess.HandleProtectedSlotFailure(prevRel != "", !isConflict && prevRel != "", imgErr, reason)
					if degErr != nil {
						return nil, nil, nil, nil, nil, degErr
					}
					missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("article_image_%02d", imgIdx), Reason: reason})
					if recDeg || !isConflict {
						partialErrors = append(partialErrors, reason)
					}
				} else if imgMedia != nil {
					if !isConflict && !forceOverwrite && prevRel != "" {
						usedPrevArtRels[prevRel] = true
						if imgMedia.Path != prevRel {
							relocatedPrevArtRels[prevRel] = true
						}
					}
					itemBlk.MediaRel = imgMedia.Path
					mediaFiles = append(mediaFiles, *imgMedia)
				}
			}
			art.Blocks = append(art.Blocks, itemBlk)
		}
	}

	return library.SanitizeItemArticle(art, string(site.X)), mediaFiles, missing, partialErrors, relocatedPrevArtRels, nil
}

func parseXArticleImageSlotIndex(rel string) (int, bool) {
	clean := strings.TrimSpace(rel)
	if !strings.HasPrefix(clean, "images/") {
		return 0, false
	}
	base := strings.TrimPrefix(clean, "images/")
	if strings.Contains(base, "/") {
		return 0, false
	}
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" {
		return 0, false
	}
	for i := 0; i < len(stem); i++ {
		if stem[i] < '0' || stem[i] > '9' {
			return 0, false
		}
	}
	idx, err := strconv.Atoi(stem)
	if err != nil || idx <= 0 {
		return 0, false
	}
	return idx, true
}

func xImageSourceLooksNonOrig(rawURL string) bool {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	lowerPath := strings.ToLower(u.Path)
	if slash := strings.LastIndexByte(lowerPath, '/'); slash >= 0 {
		seg := lowerPath[slash+1:]
		if !strings.Contains(seg, "~") {
			if colon := strings.LastIndexByte(seg, ':'); colon > 0 {
				prefix := seg[:colon]
				suffix := seg[colon+1:]
				switch path.Ext(prefix) {
				case ".jpg", ".jpeg", ".png", ".webp":
					if suffix != "" && suffix != "orig" && suffix != "4096x4096" {
						return true
					}
				}
			}
		}
	}
	if name := strings.ToLower(strings.TrimSpace(u.Query().Get("name"))); name != "" {
		if name != "orig" && name != "4096x4096" {
			return true
		}
	}
	return false
}

func xPreferredCandidateImageExt(candidateURLs []string) string {
	for _, raw := range candidateURLs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		u, err := url.Parse(s)
		if err != nil {
			continue
		}
		if fmtParam := strings.ToLower(strings.TrimSpace(u.Query().Get("format"))); fmtParam != "" {
			switch fmtParam {
			case "png":
				return ".png"
			case "jpg", "jpeg":
				return ".jpg"
			case "webp":
				return ".webp"
			}
		}
		p := u.Path
		if slash := strings.LastIndexByte(p, '/'); slash >= 0 {
			seg := p[slash+1:]
			if !strings.Contains(seg, "~") {
				if colon := strings.LastIndexByte(seg, ':'); colon > 0 {
					prefix := seg[:colon]
					switch strings.ToLower(path.Ext(prefix)) {
					case ".jpg", ".jpeg", ".png", ".webp":
						p = p[:slash+1+colon]
					}
				}
			}
		}
		switch strings.ToLower(path.Ext(p)) {
		case ".png":
			return ".png"
		case ".jpg", ".jpeg":
			return ".jpg"
		case ".webp":
			return ".webp"
		}
	}
	return ""
}

// XImageSlotHasUpgrade reports whether a cached X image or cover slot is eligible
// for a site-specific quality upgrade (non-orig source URL, lossy-to-lossless
// format promotion, or dimensionless cover verification below XCacheStandardVersion).
func XImageSlotHasUpgrade(localPath, localSource string, candidateURLs []string, isCover bool) bool {
	firstCand := ""
	for _, raw := range candidateURLs {
		if s := strings.TrimSpace(raw); s != "" {
			firstCand = s
			break
		}
	}
	if firstCand == "" {
		return false
	}
	src := strings.TrimSpace(localSource)
	if src != "" {
		if xImageSourceLooksNonOrig(src) {
			return true
		}
		if isCover && src != firstCand {
			return true
		}
	}
	localExt := strings.ToLower(path.Ext(strings.TrimSpace(localPath)))
	if localExt == ".jpeg" {
		localExt = ".jpg"
	}
	candExt := xPreferredCandidateImageExt(candidateURLs)
	if candExt == ".png" && localExt != "" && localExt != ".png" {
		return true
	}
	if (candExt == ".jpg" || candExt == ".png") && (localExt == ".webp" || localExt == ".heic" || localExt == ".avif") {
		return true
	}
	// SanitizeItemMetadata clears MediaFile.Source on X; for dimensionless covers
	// (card/video/GIF covers) below XCacheStandardVersion, permit one pixel-guarded
	// upgrade probe (bounded by TargetCacheStandardVersion).
	if isCover && src == "" {
		return true
	}
	return false
}

// XImageSlotUpgradeOptions builds X-specific ImageSlotUpgradeOptions bounded by
// library.XCacheStandardVersion so X callers never inherit Douyin's upgrade rules.
func XImageSlotUpgradeOptions(localStd int, candidateURLs []string, isCover bool) ImageSlotUpgradeOptions {
	return ImageSlotUpgradeOptions{
		LocalCacheStandardVersion:  localStd,
		TargetCacheStandardVersion: library.XCacheStandardVersion,
		UpgradeCandidate: func(localPath, localSource string) bool {
			return XImageSlotHasUpgrade(localPath, localSource, candidateURLs, isCover)
		},
	}
}

func copyXLocalImageToStage(previous library.ItemMetadata, srcRel, dstStem, role, stageDir string) (*library.MediaFile, error) {
	copied, err := copyLocalMediaToStageAs(previous, srcRel, dstStem, role, stageDir)
	if err != nil {
		return nil, err
	}
	if srcFull, rErr := library.ResolveItemPath(previous.ItemDir, srcRel); rErr == nil {
		if dw, dh, ok := DecodeImageDimensions(srcFull); ok {
			copied.Width = dw
			copied.Height = dh
		}
	}
	return copied, nil
}

// xExtraVideoBitrateNeedsUpgrade covers X-specific bitrate upgrade cases not handled
// by generic videoStreamSpecsNeedUpgrade:
//  1. Legacy local X metadata with Bitrate == 0 at equal pixel dimensions.
//  2. Dimensionless remote X variants (remotePixels == 0 && remoteTier == 0) with a
//     strictly higher nominal bitrate than a dimensioned local video (protected by
//     the post-download pixel non-downgrade guard in cacheXSingleVideo/cacheXMixedPost).
func xExtraVideoBitrateNeedsUpgrade(
	localW, localH int,
	localBitrate int64,
	remoteW, remoteH int,
	remoteBitrate int64,
	remoteQuality, remoteGear string,
) bool {
	if remoteBitrate <= 0 {
		return false
	}
	localPixels := int64(localW) * int64(localH)
	remotePixels := int64(remoteW) * int64(remoteH)
	if localBitrate == 0 && localPixels == remotePixels {
		return true
	}
	if localPixels > 0 && remotePixels == 0 &&
		normalizedVideoResolutionTier(remoteW, remoteH, remoteQuality, remoteGear) == 0 &&
		remoteBitrate > localBitrate {
		return true
	}
	return false
}

// xSingleVideoNeedsUpgrade checks whether a planned X single-video stream upgrades
// local video.mp4, additionally allowing same-resolution bitrate upgrades when
// legacy local.DouyinVideo.Bitrate == 0 and dimensionless high-bitrate X variants
// (while preserving X nominal tier-cap bitrate).
func xSingleVideoNeedsUpgrade(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	if planUpgradesSingleVideo(local, plan) {
		return true
	}
	if local.DouyinVideo == nil || !mediaIsValid(local, "video.mp4") {
		return true
	}
	dv := local.DouyinVideo
	if isLocalVideoCachedFromHLS(dv) {
		return len(plan.VideoURLs) > 0 && !plan.HLSOnly
	}
	return xExtraVideoBitrateNeedsUpgrade(
		dv.Width, dv.Height, dv.Bitrate,
		plan.Width, plan.Height, plan.Bitrate,
		plan.QualityName, plan.VideoGear,
	)
}

// xNotePageVideoNeedsUpgrade checks whether a planned X mixed-post video page
// upgrades local NotePageRecord.VideoInfo, allowing legacy VideoInfo == nil,
// same-resolution upgrades when local.Bitrate == 0, and dimensionless high-bitrate
// X variants.
func xNotePageVideoNeedsUpgrade(local *library.DouyinVideoInfo, remote PlannedNotePage) bool {
	if local == nil {
		return true
	}
	if isLocalVideoCachedFromHLS(local) {
		return len(remote.VideoURLs) > 0 && !remote.HLSOnly
	}
	if notePageVideoNeedsUpgrade(local, remote) {
		return true
	}
	remoteW, remoteH := remote.effectiveVideoDims()
	return xExtraVideoBitrateNeedsUpgrade(
		local.Width, local.Height, local.Bitrate,
		remoteW, remoteH, remote.Bitrate,
		remote.QualityName, remote.Gear,
	)
}

func (m *Manager) cacheXSingleMP4(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	relPath string,
	urls []string,
	expectedDuration int,
	fallbackW, fallbackH int,
	isGIF bool,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, MuxTrackSummary, error) {
	return m.cacheXSingleMP4Core(ctx, t, itemDir, previous, exists, relPath, urls, expectedDuration, fallbackW, fallbackH, isGIF, transport, refreshURLs, false)
}

func (m *Manager) cacheXSingleMP4Core(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	relPath string,
	urls []string,
	expectedDuration int,
	fallbackW, fallbackH int,
	isGIF bool,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
	markInterrupted bool,
) (*library.MediaFile, MuxTrackSummary, error) {
	inSwapStage := isSwapStageDir(itemDir)
	if exists && !inSwapStage && mediaIsValid(previous, relPath) {
		for _, mf := range previous.Media {
			if mf.Path == relPath {
				if isGIF {
					mf.GIF = true
				}
				m.setFileProgress(t, "video", relPath, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				return &cp, MuxTrackSummary{}, nil
			}
		}
	}
	targetRel := relPath
	if inSwapStage {
		targetRel = stagedRelPath(relPath)
	}
	fullPath, err := library.ResolveItemPath(itemDir, targetRel)
	if err != nil {
		return nil, MuxTrackSummary{}, err
	}
	if !inSwapStage {
		if err := m.claimTaskFile(t, itemDir, relPath, fullPath); err != nil {
			return nil, MuxTrackSummary{}, err
		}
	} else if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		return nil, MuxTrackSummary{}, err
	}
	m.setFileProgress(t, "video", relPath, "downloading", 0, 0, 0)
	rawRel := targetRel + stageSuffix
	stagingPath := fullPath + stageSuffix
	if _, _, err := m.downloadWithTransportRefresh(ctx, transport, urls, stagingPath, "video", t, refreshURLs); err != nil {
		if ctx.Err() == nil && !fileOrPartExists(stagingPath) {
			m.removeTempTaskProgress(t, rawRel)
		}
		if markInterrupted {
			m.markVideoDownloadInterrupted(ctx, t, "video", relPath, err)
		} else {
			m.setFileProgress(t, "video", relPath, "failed", 0, 0, 0)
		}
		return nil, MuxTrackSummary{}, err
	}
	var verifyDownloaded, verifyTotal int64
	if markInterrupted && t != nil {
		verifyDownloaded, verifyTotal = t.BytesDownloaded, t.TotalBytes
	}
	m.setFileProgress(t, "video", relPath, "verifying", verifyDownloaded, verifyTotal, 0)
	summary, vErr := EnsureSingleMP4Context(ctx, stagingPath, float64(expectedDuration))
	if vErr != nil {
		if ctx.Err() == nil {
			_ = os.Remove(stagingPath)
			m.removeTempTaskProgress(t, rawRel)
			m.setFileProgress(t, "video", relPath, "failed", 0, 0, 0)
		}
		return nil, MuxTrackSummary{}, vErr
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
	m.setFileProgress(t, "video", relPath, "completed", summary.FileBytes, summary.FileBytes, 0)
	return &library.MediaFile{
		Role:     "video",
		Path:     relPath,
		GIF:      isGIF,
		Bytes:    summary.FileBytes,
		SHA256:   summary.SHA256,
		Width:    w,
		Height:   h,
		Duration: dur,
	}, summary, nil
}

func resolveXIdentity(planItemKey, targetID string) (itemKind, rawID, itemKey, plannerTarget string, err error) {
	planItemKey = strings.TrimSpace(planItemKey)
	targetID = strings.TrimSpace(targetID)

	cand := library.NormalizeRawID("dynamic", targetID)
	lowerKey := strings.ToLower(planItemKey)
	if strings.HasPrefix(lowerKey, "x:dynamic:") {
		if keyID := strings.TrimSpace(planItemKey[len("x:dynamic:"):]); keyID != "" {
			cand = keyID
		}
	}
	normID, normErr := site.NormalizeUID(site.X, cand)
	if normErr != nil {
		return "", "", "", "", &site.Error{
			Site:    site.X,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的 X 帖子 ID",
		}
	}
	return "dynamic", normID, library.CanonicalItemKey(string(site.X), "dynamic", normID), normID, nil
}

func hasXOriginSignal(plan WorkDownloadPlan) bool {
	return strings.TrimSpace(plan.OriginID) != "" ||
		strings.TrimSpace(plan.OriginAuthorUID) != "" ||
		strings.TrimSpace(plan.OriginAuthorName) != "" ||
		strings.TrimSpace(plan.OriginText) != "" ||
		len(plan.OriginLinks) > 0 ||
		plan.OriginUnavailable ||
		plan.OriginCard != nil ||
		plan.VideoFromOrigin ||
		plan.VideoFromNestedOrigin ||
		plan.OriginPubTs > 0
}

func resolveXPlacement(plan WorkDownloadPlan, reqVia *library.ItemVia, rawID string) (forward bool, via *library.ItemVia, folderUID string, err error) {
	forward = plan.IsForward || plan.IsFastRetweet || (reqVia != nil && reqVia.Reason == library.ViaForward) || hasXOriginSignal(plan)
	if !forward {
		return false, nil, plan.AuthorUID, nil
	}
	rawFwdUID := plan.AuthorUID
	fwdName := strings.TrimSpace(plan.AuthorName)
	dynID := rawID
	if reqVia != nil {
		if strings.TrimSpace(reqVia.UID) != "" {
			rawFwdUID = reqVia.UID
		}
		if strings.TrimSpace(reqVia.Name) != "" {
			fwdName = strings.TrimSpace(reqVia.Name)
		}
		if strings.TrimSpace(reqVia.DynamicID) != "" {
			dynID = strings.TrimSpace(reqVia.DynamicID)
		}
	}
	fwdUID, uErr := site.NormalizeUID(site.X, rawFwdUID)
	if uErr != nil {
		return false, nil, "", &site.Error{
			Site:    site.X,
			Kind:    site.ErrKindSchemaChanged,
			Message: "转发或引用帖缺少有效的转发者 ID",
		}
	}
	return true, &library.ItemVia{
		Reason:    library.ViaForward,
		Site:      string(site.X),
		UID:       fwdUID,
		Name:      fwdName,
		DynamicID: dynID,
	}, fwdUID, nil
}

func resolveXForwardTypeLabel(plan WorkDownloadPlan, previous library.ItemMetadata) string {
	if plan.IsQuote {
		return "引用帖子"
	}
	if !plan.IsForward && !plan.IsFastRetweet && previous.TypeLabel == "引用帖子" {
		return "引用帖子"
	}
	return "转发帖子"
}

func buildXItemReplyTarget(in *site.ReplyTarget, fallback *library.ItemReplyTarget) *library.ItemReplyTarget {
	if in != nil {
		san := library.SanitizeItemReplyTarget(&library.ItemReplyTarget{
			StatusID:   in.StatusID,
			UserID:     in.UserID,
			ScreenName: in.ScreenName,
		}, string(site.X))
		if san != nil {
			return san
		}
	}
	if fallback != nil {
		return library.SanitizeItemReplyTarget(&library.ItemReplyTarget{
			StatusID:   fallback.StatusID,
			UserID:     fallback.UserID,
			ScreenName: fallback.ScreenName,
		}, string(site.X))
	}
	return nil
}

func buildXNestedItemOrigin(in *site.NestedOriginSummary, fallback *library.ItemOrigin) *library.ItemOrigin {
	if in == nil {
		if fallback != nil {
			return cloneLibraryOriginDepth(fallback, 1)
		}
		return nil
	}
	originUID := strings.TrimSpace(in.AuthorUID)
	if norm, err := site.NormalizeUID(site.X, originUID); err == nil {
		originUID = norm
	}
	originID := strings.TrimSpace(in.ID)
	originCanonical := sanitizeXCanonicalPageURL(in.CanonicalURL)
	if originCanonical == "" && originID != "" {
		originCanonical = xFallbackCanonicalURL(originID)
	}
	var prevLinks []library.ItemLink
	var prevReply *library.ItemReplyTarget
	if fallback != nil {
		prevLinks = fallback.Links
		prevReply = fallback.InReplyTo
	}
	return &library.ItemOrigin{
		Site:         string(site.X),
		ID:           originID,
		CanonicalURL: originCanonical,
		Author: library.ItemAuthor{
			Site:     string(site.X),
			UID:      originUID,
			UniqueID: strings.TrimSpace(in.AuthorUniqueID),
			Name:     strings.TrimSpace(in.AuthorName),
			Face:     sanitizeXTaskURL(in.AuthorFace),
		},
		PubTs:             in.PubTs,
		Text:              strings.TrimSpace(in.Text),
		Links:             buildWeiboItemLinks(in.Links, prevLinks),
		Card:              buildWeiboItemRichCard(in.Card, nil),
		InReplyTo:         buildXItemReplyTarget(in.InReplyTo, prevReply),
		Unavailable:       in.Unavailable,
		UnavailableReason: strings.TrimSpace(in.UnavailableReason),
	}
}

func buildXThreadPartOrigin(in *PlannedOrigin) *library.ItemOrigin {
	if in == nil {
		return nil
	}
	originUID := strings.TrimSpace(in.AuthorUID)
	if norm, err := site.NormalizeUID(site.X, originUID); err == nil {
		originUID = norm
	}
	originID := strings.TrimSpace(in.ID)
	originCanonical := sanitizeXCanonicalPageURL(in.CanonicalURL)
	if originCanonical == "" && originID != "" {
		originCanonical = xFallbackCanonicalURL(originID)
	}
	return &library.ItemOrigin{
		Site:         string(site.X),
		ID:           originID,
		CanonicalURL: originCanonical,
		Author: library.ItemAuthor{
			Site:     string(site.X),
			UID:      originUID,
			UniqueID: strings.TrimSpace(in.AuthorUniqueID),
			Name:     strings.TrimSpace(in.AuthorName),
			Face:     sanitizeXTaskURL(in.AuthorFace),
		},
		PubTs:             in.PubTs,
		Text:              strings.TrimSpace(in.Text),
		Links:             buildWeiboItemLinks(in.Links, nil),
		Card:              buildWeiboItemRichCard(in.Card, nil),
		InReplyTo:         buildXItemReplyTarget(in.InReplyTo, nil),
		Origin:            buildXNestedItemOrigin(in.Origin, nil),
		Unavailable:       in.Unavailable,
		UnavailableReason: strings.TrimSpace(in.UnavailableReason),
	}
}

func buildXTextAndThread(rawID string, plan WorkDownloadPlan, previous library.ItemMetadata, isConflict, forceOverwrite bool) (string, []library.ItemThreadPart) {
	var thread []library.ItemThreadPart
	if len(plan.Thread) > 0 {
		prevOriginByID := make(map[string]*library.ItemOrigin, len(previous.Thread))
		for _, prevSeg := range previous.Thread {
			if id := strings.TrimSpace(prevSeg.ID); id != "" && prevSeg.Origin != nil {
				prevOriginByID[id] = prevSeg.Origin
			}
		}
		thread = make([]library.ItemThreadPart, 0, len(plan.Thread))
		for _, seg := range plan.Thread {
			id := strings.TrimSpace(seg.ID)
			txt := strings.TrimSpace(seg.Text)
			links := buildWeiboItemLinks(seg.Links, nil)
			partOrigin := buildXThreadPartOrigin(seg.Origin)
			if id != "" {
				if prevOrigin := prevOriginByID[id]; prevOrigin != nil {
					partOrigin, _ = preserveValidOriginSnapshot(partOrigin, prevOrigin, isConflict, forceOverwrite, 0)
				}
			}
			if id == "" && txt == "" && len(links) == 0 && len(seg.MediaIndexes) == 0 && partOrigin == nil {
				continue
			}
			thread = append(thread, library.ItemThreadPart{
				ID:           id,
				PubTs:        seg.PubTs,
				Text:         txt,
				Links:        links,
				MediaIndexes: append([]int(nil), seg.MediaIndexes...),
				Origin:       partOrigin,
			})
		}
	} else if len(previous.Thread) > 0 {
		thread = make([]library.ItemThreadPart, len(previous.Thread))
		for i, seg := range previous.Thread {
			seg.Links = append([]library.ItemLink(nil), seg.Links...)
			seg.MediaIndexes = append([]int(nil), seg.MediaIndexes...)
			seg.Origin = cloneLibraryOriginDepth(seg.Origin, 0)
			thread[i] = seg
		}
	}

	fullText := strings.TrimSpace(plan.Desc)
	for _, seg := range thread {
		if seg.Text == "" {
			continue
		}
		if seg.ID == rawID && fullText != "" {
			continue
		}
		if fullText == "" {
			fullText = seg.Text
		} else if !strings.Contains(fullText, seg.Text) {
			fullText += "\n\n" + seg.Text
		}
	}
	return fullText, thread
}

func buildXItemOrigin(plan WorkDownloadPlan, previous library.ItemMetadata) *library.ItemOrigin {
	if !hasXOriginSignal(plan) {
		if previous.Origin != nil {
			return cloneLibraryOriginDepth(previous.Origin, 0)
		}
		return nil
	}
	originUID := strings.TrimSpace(plan.OriginAuthorUID)
	if norm, err := site.NormalizeUID(site.X, originUID); err == nil {
		originUID = norm
	}
	originID := strings.TrimSpace(plan.OriginID)
	originCanonical := sanitizeXCanonicalPageURL(plan.OriginCanonicalURL)
	if originCanonical == "" && originID != "" {
		originCanonical = xFallbackCanonicalURL(originID)
	}
	var prevOriginLinks []library.ItemLink
	var prevOriginReply *library.ItemReplyTarget
	var prevOriginNested *library.ItemOrigin
	if previous.Origin != nil {
		prevOriginLinks = previous.Origin.Links
		prevOriginReply = previous.Origin.InReplyTo
		prevOriginNested = previous.Origin.Origin
	}
	return &library.ItemOrigin{
		Site:         string(site.X),
		ID:           originID,
		CanonicalURL: originCanonical,
		Author: library.ItemAuthor{
			Site:     string(site.X),
			UID:      originUID,
			UniqueID: strings.TrimSpace(plan.OriginAuthorUniqueID),
			Name:     strings.TrimSpace(plan.OriginAuthorName),
			Face:     sanitizeXTaskURL(plan.OriginAuthorFace),
		},
		PubTs:             plan.OriginPubTs,
		Title:             strings.TrimSpace(plan.OriginVideoTitle),
		Text:              strings.TrimSpace(plan.OriginText),
		Links:             buildWeiboItemLinks(plan.OriginLinks, prevOriginLinks),
		Card:              buildWeiboItemRichCard(plan.OriginCard, nil),
		InReplyTo:         buildXItemReplyTarget(plan.OriginInReplyTo, prevOriginReply),
		Origin:            buildXNestedItemOrigin(plan.OriginOrigin, prevOriginNested),
		Unavailable:       plan.OriginUnavailable,
		UnavailableReason: strings.TrimSpace(plan.OriginUnavailableReason),
		VideoFromOrigin:   plan.VideoFromOrigin,
	}
}

func normalizeXMediaTransport(in site.MediaTransportSpec) site.MediaTransportSpec {
	base := site.XMediaTransport(in.UserAgent, in.AllowLocalhost)
	if len(in.AllowedDomains) > 0 {
		base.AllowedDomains = append([]string(nil), in.AllowedDomains...)
	}
	// Per x.md §6.2 & §15.1 #15: never send Cookie, Referer, or Origin to X CDN,
	// and keep redirects strictly within the explicit X CDN allowlist.
	base.Referer = ""
	base.Origin = ""
	base.PublicRedirects = false
	base.AllowedInitialHostPaths = nil
	return base
}

func isHLSPlaylistURL(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if u, err := url.Parse(trimmed); err == nil {
		lp := strings.ToLower(u.Path)
		if strings.HasSuffix(lp, ".m3u8") || strings.HasSuffix(lp, ".m3u") {
			return true
		}
	}
	lower := strings.ToLower(trimmed)
	return strings.Contains(lower, ".m3u8")
}

func filterProgressiveXVideoURLs(urls []string) (mp4URLs []string, sawHLS bool) {
	for _, raw := range urls {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if isHLSPlaylistURL(trimmed) {
			sawHLS = true
			continue
		}
		mp4URLs = append(mp4URLs, trimmed)
	}
	return mp4URLs, sawHLS
}

func isXPlanHLSOnly(plan WorkDownloadPlan) bool {
	if plan.HLSOnly {
		return true
	}
	mp4s, sawHLS := filterProgressiveXVideoURLs(plan.VideoURLs)
	if len(mp4s) > 0 {
		return false
	}
	if sawHLS || len(plan.HLSURLs) > 0 {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(plan.Codec), "hls") ||
		strings.EqualFold(strings.TrimSpace(plan.QualityName), "hls") ||
		strings.EqualFold(strings.TrimSpace(plan.QualityName), "hls_only") ||
		strings.Contains(strings.ToLower(plan.DowngradeHint), "分段流") {
		return true
	}
	return false
}

func isXPageHLSOnly(page PlannedNotePage) bool {
	if page.HLSOnly {
		return true
	}
	mp4s, sawHLS := filterProgressiveXVideoURLs(page.VideoURLs)
	if len(mp4s) > 0 {
		return false
	}
	if sawHLS || len(page.HLSURLs) > 0 {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(page.Codec), "hls") ||
		strings.EqualFold(strings.TrimSpace(page.QualityName), "hls") ||
		strings.EqualFold(strings.TrimSpace(page.QualityName), "hls_only")
}

// buildXImageCandidateURLs normalizes pbs.twimg.com/media/ URLs to ?format=<ext>&name=orig
// (per x.md §5.4 #1). Recompressed ?name=large copies are never used as fallbacks.
// Non-media or non-allowlisted URLs pass through unchanged for host allowlist enforcement.
func buildXImageCandidateURLs(rawURLs []string) []string {
	var primaries []string
	seen := make(map[string]bool, len(rawURLs))
	addPrimary := func(s string) {
		if s != "" && !seen[s] {
			seen[s] = true
			primaries = append(primaries, s)
		}
	}
	for _, raw := range rawURLs {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		origURL, _, normalized := normalizeXMediaImageOrigAndLarge(trimmed)
		if normalized {
			// Originals only: never fall back to the recompressed name=large copy.
			addPrimary(origURL)
		} else {
			addPrimary(trimmed)
		}
	}
	return primaries
}

func normalizeXMediaImageOrigAndLarge(raw string) (origURL, largeURL string, normalized bool) {
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return raw, "", false
	}
	if !strings.EqualFold(u.Hostname(), "pbs.twimg.com") || !strings.HasPrefix(u.Path, "/media/") {
		return raw, "", false
	}

	p := u.Path
	// Strip legacy Twitter colon size suffix (e.g. /media/ID.jpg:large).
	if slash := strings.LastIndexByte(p, '/'); slash >= 0 {
		if colon := strings.IndexByte(p[slash+1:], ':'); colon >= 0 {
			p = p[:slash+1+colon]
		}
	}

	q := u.Query()
	ext := strings.ToLower(path.Ext(p))
	switch ext {
	case ".jpg", ".jpeg", ".png", ".webp":
		p = strings.TrimSuffix(p, ext)
		fmtVal := strings.TrimPrefix(ext, ".")
		if fmtVal == "jpeg" {
			fmtVal = "jpg"
		}
		if strings.TrimSpace(q.Get("format")) == "" {
			q.Set("format", fmtVal)
		}
	}
	if strings.EqualFold(strings.TrimSpace(q.Get("format")), "jpeg") {
		q.Set("format", "jpg")
	}

	origU := *u
	origU.Path = p
	origQ := cloneValues(q)
	origQ.Set("name", "orig")
	origU.RawQuery = origQ.Encode()
	origU.Fragment = ""

	largeU := *u
	largeU.Path = p
	largeQ := cloneValues(q)
	largeQ.Set("name", "large")
	largeU.RawQuery = largeQ.Encode()
	largeU.Fragment = ""

	return origU.String(), largeU.String(), true
}

func cloneValues(in url.Values) url.Values {
	out := make(url.Values, len(in))
	for k, v := range in {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func xFallbackCanonicalURL(rawID string) string {
	return "https://x.com/i/web/status/" + rawID
}

func sanitizeXCanonicalPageURL(raw string) string {
	clean := sanitizeStoredURL(raw)
	if clean == "" {
		return ""
	}
	if u, err := url.Parse(clean); err == nil {
		host := strings.ToLower(u.Hostname())
		if host == "pbs.twimg.com" || host == "video.twimg.com" || host == "video-s.twimg.com" ||
			host == "ton.x.com" || host == "ton.twitter.com" {
			return ""
		}
	}
	return clean
}

// sanitizeXTaskURL allows only clean public pbs.twimg.com image/avatar URLs
// (optionally with public format/name parameters) and strips all video/private/signed URLs.
func sanitizeXTaskURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	for _, marker := range []string{
		"auth_token=", "auth_token%3d",
		"ct0=", "ct0%3d",
		"kdt=", "kdt%3d",
		"twid=", "twid%3d",
		"guest_id=", "guest_id%3d",
		"x-csrf-token", "authorization", "bearer",
		"sig=", "signature=", "token=", "expires=", "policy=", "hmac=",
	} {
		if strings.Contains(lower, marker) {
			return ""
		}
	}
	u, err := url.Parse(trimmed)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" || u.User != nil {
		return ""
	}
	if port := u.Port(); port != "" && port != "443" {
		return ""
	}
	if !strings.EqualFold(u.Hostname(), "pbs.twimg.com") {
		return ""
	}
	if u.RawQuery != "" {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return ""
		}
		cleanQ := url.Values{}
		for k, vals := range q {
			if len(vals) != 1 {
				return ""
			}
			v := strings.TrimSpace(vals[0])
			switch k {
			case "format":
				if len(v) == 0 || len(v) > 8 || !isASCIIAlphaNum(v, false) {
					return ""
				}
				cleanQ.Set("format", v)
			case "name":
				if len(v) == 0 || len(v) > 16 || !isASCIIAlphaNum(v, true) {
					return ""
				}
				cleanQ.Set("name", v)
			default:
				return ""
			}
		}
		u.RawQuery = cleanQ.Encode()
	}
	u.Fragment = ""
	return u.String()
}

func isASCIIAlphaNum(s string, allowUnderscore bool) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || (allowUnderscore && c == '_')
		if !ok {
			return false
		}
	}
	return len(s) > 0
}
