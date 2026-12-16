package download

import (
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	_ "golang.org/x/image/webp"
)

// WeiboImageUnavailableReason is recorded when all candidate URLs for a non-GIF Weibo image
// return Sina CDN's HTTP-200 deleted-image placeholder GIF (or 404/410).
const WeiboImageUnavailableReason = "图片已在源站失效"

// WeiboHLSOnlyMissingReason is the manifest missing-item notice recorded when a Weibo video
// (such as a wblive replay) only exposes non-progressive HLS/FLV streams without an MP4.
const WeiboHLSOnlyMissingReason = "这条视频只有分段流，暂不支持缓存"

type weiboPlaceholderGIFError struct{}

func (e *weiboPlaceholderGIFError) Error() string { return WeiboImageUnavailableReason }

func (e *weiboPlaceholderGIFError) Unwrap() error {
	return &site.Error{
		Site:    site.Weibo,
		Kind:    site.ErrKindUnavailable,
		Message: WeiboImageUnavailableReason,
	}
}

func isWeiboPlaceholderError(err error) bool {
	var target *weiboPlaceholderGIFError
	return errors.As(err, &target)
}

// WeiboWorkEnqueueRequest specifies a Weibo post (mid) or standalone video object (1034:<id>)
// to enqueue for local caching.
type WeiboWorkEnqueueRequest struct {
	TargetID string             `json:"targetId"`
	Kind     string             `json:"kind,omitempty"`   // optional hint: "dynamic" (posts, default) or "video" (standalone 1034: without host post)
	Source   string             `json:"source,omitempty"` // "manual" or "auto"
	Plan     *WorkDownloadPlan  `json:"-"`
	SitePlan *site.DownloadPlan `json:"-"`
	// Via optionally supplies forwarding context (DEC-056) when caching a retweet or
	// fast-retweet under the forwarder's forwards/ folder.
	Via *library.ItemVia `json:"via,omitempty"`
}

// EnqueueWeiboWork resolves (or accepts an in-memory plan for) a Weibo post or standalone video
// and enqueues a persistent download task.
func (m *Manager) EnqueueWeiboWork(ctx context.Context, req WeiboWorkEnqueueRequest) (Task, error) {
	rawTarget := strings.TrimSpace(req.TargetID)
	if rawTarget == "" && req.Plan != nil {
		rawTarget = strings.TrimSpace(req.Plan.TargetID)
	}
	if rawTarget == "" && req.SitePlan != nil {
		rawTarget = strings.TrimSpace(req.SitePlan.TargetID)
	}
	if rawTarget == "" {
		return Task{}, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的微博目标 ID",
		}
	}

	return m.enqueueWorkPlan(ctx, workEnqueueSpec{
		Site:             site.Weibo,
		AuthAction:       "download:weibo",
		RawTarget:        rawTarget,
		Source:           req.Source,
		Plan:             req.Plan,
		SitePlan:         req.SitePlan,
		NoPlannerMessage: "微博下载规划器尚未初始化",
		FallbackDegradedItemKey: func(target string) string {
			_, _, candKey, _, kErr := resolveWeiboIdentity(req.Kind, "", target)
			if kErr != nil {
				return "weibo:dynamic:" + target
			}
			return candKey
		},
		PrepareTask: func(_ context.Context, plan *WorkDownloadPlan, _ string, _ bool, source string) (Task, error) {
			itemKind, rawID, itemKey, plannerTarget, err := resolveWeiboIdentity(req.Kind, plan.ItemKey, plan.TargetID)
			if err != nil {
				return Task{}, err
			}
			plan.Kind = itemKind
			plan.ItemKey = itemKey
			plan.TargetID = plannerTarget

			normUID, err := site.NormalizeUID(site.Weibo, plan.AuthorUID)
			if err != nil {
				return Task{}, &site.Error{
					Site:    site.Weibo,
					Kind:    site.ErrKindSchemaChanged,
					Message: "微博内容缺少有效作者 UID",
				}
			}
			plan.AuthorUID = normUID
			plan.Transport = normalizeWeiboMediaTransport(plan.Transport)

			forward, via, folderUID, err := resolveWeiboPlacement(*plan, req.Via, rawID)
			if err != nil {
				return Task{}, err
			}

			itemDir, err := library.WeiboPostDir(m.lib.CacheDir(), folderUID, rawID, forward)
			if err != nil {
				return Task{}, err
			}
			itemDir, via = m.preserveExistingWorkDirAndVia(itemKey, itemDir, via)

			coverDisplay := ""
			displayCovers := plan.CoverURLs
			if len(plan.Pages) == 0 && len(plan.VideoURLs) == 0 && len(plan.AudioURLs) == 0 {
				displayCovers = filterAllowedWeiboCoverURLs(plan.CoverURLs, plan.Transport)
			}
			if len(displayCovers) > 0 {
				coverDisplay = sanitizeWeiboTaskURL(displayCovers[0])
			}
			title := firstNonEmptyStr(plan.Title, plan.Desc, "微博 "+rawID)

			return Task{
				Site:        string(site.Weibo),
				Kind:        itemKind,
				Source:      source,
				TargetID:    plannerTarget,
				Page:        1,
				Title:       title,
				AuthorUID:   normUID,
				AuthorName:  plan.AuthorName,
				AuthorFace:  sanitizeWeiboTaskURL(plan.AuthorFace),
				CoverURL:    coverDisplay,
				QualityHint: plan.DowngradeHint,
				ItemKey:     itemKey,
				ItemDir:     itemDir,
				Via:         via,
			}, nil
		},
	})
}

func weiboWorkPlanFetchSpec(taskID, targetID, source string) workPlanFetchSpec {
	return workPlanFetchSpec{
		Site:             site.Weibo,
		AuthAction:       "download:weibo",
		TaskID:           taskID,
		TargetID:         targetID,
		Source:           source,
		NoPlannerMessage: "微博下载规划器尚未初始化",
		NormalizePlan: func(plan *WorkDownloadPlan, _ bool) {
			plan.Site = site.Weibo
			plan.Transport = normalizeWeiboMediaTransport(plan.Transport)
		},
	}
}

func (m *Manager) executeWeiboTask(ctx context.Context, t *Task) error {
	lockTarget := strings.ReplaceAll(strings.TrimSpace(t.TargetID), ":", "_")
	unlock, err := m.lockItem(ctx, "weibo:"+lockTarget)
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
		weiboWorkPlanFetchSpec(t.TaskID, t.TargetID, t.Source),
		firstNonEmptyStr(t.ItemKey, "weibo:dynamic:"+lockTarget),
	)
	if err != nil {
		return err
	}
	normUID, err := site.NormalizeUID(site.Weibo, firstNonEmptyStr(plan.AuthorUID, t.AuthorUID))
	if err != nil {
		return &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindSchemaChanged,
			Message: "微博内容缺少有效作者 UID",
		}
	}
	plan.AuthorUID = normUID
	t.AuthorUID = normUID
	plan.Transport = normalizeWeiboMediaTransport(plan.Transport)

	itemKind, rawID, itemKey, plannerTarget, err := resolveWeiboIdentity(t.Kind, firstNonEmptyStr(plan.ItemKey, t.ItemKey), firstNonEmptyStr(plan.TargetID, t.TargetID))
	if err != nil {
		return err
	}
	t.Kind = itemKind
	t.ItemKey = itemKey
	t.TargetID = plannerTarget
	plan.Kind = itemKind
	plan.ItemKey = itemKey
	plan.TargetID = plannerTarget

	forward, via, folderUID, err := resolveWeiboPlacement(plan, t.Via, rawID)
	if err != nil {
		return err
	}
	defaultDir, err := library.WeiboPostDir(m.lib.CacheDir(), folderUID, rawID, forward)
	if err != nil {
		return err
	}
	previous, exists, itemDir, resolvedForward, resolvedVia, err := m.resolveWorkItemDirWithForward(t, itemKey, defaultDir, forward, via)
	if err != nil {
		return err
	}

	if len(plan.Pages) == 0 && plan.AudioOnly && len(plan.AudioURLs) > 0 {
		return m.executeWeiboSingleAudioTask(ctx, t, plan, planner, itemKind, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
	}
	if len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || isWeiboPlanHLSOnly(plan)) {
		// DEC-102: When local had mixed NotePages and author removed the other media
		// leaving only an existing local video page, stay on the post writer so
		// author-removed local pages remain preserved losslessly.
		if exists && !plan.ForceOverwrite && plan.ConflictResolution == "" && len(previous.NotePages) > 1 {
			if _, ok := matchWorkPlanPureDeletion(previous, plan); ok {
				plan = promoteSingleVideoPlanToSinglePage(plan)
				return m.executeWeiboPostTask(ctx, t, plan, planner, itemKind, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
			}
		}
		return m.executeWeiboSingleVideoTask(ctx, t, plan, planner, itemKind, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
	}
	return m.executeWeiboPostTask(ctx, t, plan, planner, itemKind, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
}

func (m *Manager) stageOrUpgradeWeiboCoverSlot(
	ctx context.Context,
	sess *workSwapSession,
	dstStem string,
	localRel string,
	canReuseLocal bool,
	allowUpgrade bool,
	candidateURLs []string,
	videoW, videoH int,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, error) {
	prev := sess.Previous()
	res, err := sess.StageOrUpgradeImageSlotDetailed(ctx, workImageSlotRequest{
		Site:          site.Weibo,
		Role:          "cover",
		DstStem:       dstStem,
		CanReuseLocal: canReuseLocal,
		AllowUpgrade:  allowUpgrade,
		LocalRel:      localRel,
		CandidateURLs: candidateURLs,
		Transport:     transport,
		RefreshURLs:   refreshURLs,
		FetchImage: func(fctx context.Context, t *Task, dir string, p library.ItemMetadata, exists bool) (*library.MediaFile, error) {
			return m.cacheWeiboStillImage(fctx, t, dir, p, exists, "cover", dstStem, candidateURLs, 0, 0, transport, refreshURLs)
		},
		ShouldUpgrade: func(localFull string, localMF library.MediaFile, _, _ int) bool {
			return !weiboSamePrimaryImageURL(localMF.Source, candidateURLs) &&
				ShouldUpgradeLocalImageSlot(
					localFull, localRel, localMF.Source, localMF.Width, localMF.Height, candidateURLs, 0, 0,
					ImageSlotUpgradeOptions{
						LocalCacheStandardVersion:  prev.CacheStandardVersion,
						TargetCacheStandardVersion: library.WeiboCacheStandardVersion,
						UpgradeCandidate:           weiboCoverUpgradeCandidateForLocal(prev.ItemDir, videoW, videoH),
					},
				)
		},
	})
	return res.Media, err
}

func (m *Manager) stageOrUpgradeWeiboPageImageSlot(
	ctx context.Context,
	sess *workSwapSession,
	dstStem string,
	reusableLP library.NotePageRecord,
	hasValidLocalSlot bool,
	allowUpgrade bool,
	page PlannedNotePage,
	respectChecked bool,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (workImageSlotResult, error) {
	prev := sess.Previous()
	return sess.StageOrUpgradeImageSlotDetailed(ctx, workImageSlotRequest{
		Site:          site.Weibo,
		Role:          "image",
		DstStem:       dstStem,
		CanReuseLocal: hasValidLocalSlot,
		AllowUpgrade:  allowUpgrade,
		LocalRel:      reusableLP.Image,
		LocalW:        reusableLP.Width,
		LocalH:        reusableLP.Height,
		CandidateURLs: page.ImageURLs,
		PlannedW:      page.Width,
		PlannedH:      page.Height,
		Transport:     transport,
		RefreshURLs:   refreshURLs,
		FetchImage: func(fctx context.Context, t *Task, dir string, p library.ItemMetadata, exists bool) (*library.MediaFile, error) {
			return m.cacheWeiboStillImage(fctx, t, dir, p, exists, "image", dstStem, page.ImageURLs, page.Width, page.Height, transport, refreshURLs)
		},
		ShouldUpgrade: func(_ string, localMF library.MediaFile, _, _ int) bool {
			return weiboImageSlotShouldAttemptUpgradeOpts(
				prev, localMF, reusableLP.Image, reusableLP.Width, reusableLP.Height,
				reusableLP.CheckedWidth, reusableLP.CheckedHeight, reusableLP.CheckedReason, reusableLP.CheckedAt, reusableLP.CheckedRetryCount,
				page.ImageURLs, page.Width, page.Height, false, respectChecked, m.nowUTC(),
			)
		},
	})
}

func (m *Manager) executeWeiboSingleVideoTask(
	ctx context.Context,
	t *Task,
	plan WorkDownloadPlan,
	planner WorkPlanner,
	itemKind, rawID string,
	previous library.ItemMetadata,
	exists bool,
	itemDir string,
	forward bool,
	via *library.ItemVia,
) (result error) {
	resolvedKey := firstNonEmptyStr(plan.ItemKey, t.ItemKey, library.CanonicalItemKey(string(site.Weibo), itemKind, rawID))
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
	desc := sess.PreserveBodyText(plan.Desc, editAdvanced)
	title := firstNonEmptyStr(plan.Title, desc, t.Title, "微博视频 "+rawID)
	canonicalURL := firstNonEmptyStr(sanitizeStoredURL(plan.CanonicalURL), weiboFallbackCanonicalURL(itemKind, rawID))
	t.Title = title
	t.AuthorName = firstNonEmptyStr(plan.AuthorName, t.AuthorName)
	t.AuthorFace = sanitizeWeiboTaskURL(firstNonEmptyStr(plan.AuthorFace, t.AuthorFace))
	if len(plan.CoverURLs) > 0 {
		t.CoverURL = sanitizeWeiboTaskURL(plan.CoverURLs[0])
	}
	if plan.DowngradeHint != "" {
		t.QualityHint = plan.DowngradeHint
	}

	dynType := "video"
	typeLabel := "视频"
	if forward {
		dynType = "forward"
		typeLabel = "转发"
	} else if itemKind == "video" {
		dynType = ""
	}

	originMeta, _ := preserveValidLocalOrigin(buildWeiboItemOrigin(plan, prev), prev, sess.IsConflict())
	cardMeta := buildWeiboItemRichCard(plan.Card, prev.Card)

	progressiveURLs, sawHLS := filterProgressiveWeiboVideoURLs(plan.VideoURLs)
	planHLSOnly := len(progressiveURLs) == 0 && (plan.HLSOnly || sawHLS || isWeiboPlanHLSOnly(plan))
	if sess.HasProtectedLocal() && planHLSOnly {
		if mediaIsValidOrLocallyModified(prev, "video.mp4") {
			reason := buildSingleHLSOnlyReason(site.Weibo, prev, plan)
			return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
		}
		if localHasValidMedia(prev) {
			return wrapRemoteDegradedMsg("源站视频仅提供分段流，已拒绝覆盖本地有效媒体")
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
	editHistory := library.SanitizeItemEditHistory(prev.EditHistory)

	buildMeta := func(status string, mfs []library.MediaFile, miss []library.MissingRecord, eh []library.ItemEditRevision) library.ItemMetadata {
		return library.ItemMetadata{
			Version:     1,
			ID:          itemKind + ":" + rawID,
			Site:        string(site.Weibo),
			Kind:        itemKind,
			Status:      status,
			Title:       title,
			Desc:        desc,
			Text:        desc,
			DynamicType: dynType,
			TypeLabel:   typeLabel,
			URL:         canonicalURL,
			PubTs:       plan.PubTs,
			CachedAt:    prev.CachedAt,
			Duration:    durSec,
			Author: library.ItemAuthor{
				Site: string(site.Weibo),
				UID:  plan.AuthorUID,
				Name: t.AuthorName,
				Face: t.AuthorFace,
			},
			Media:        mfs,
			DouyinVideo:  dvInfo,
			Missing:      miss,
			DirectCached: true,
			Via:          via,
			Origin:       originMeta,
			Card:         cardMeta,
			Links:        buildWeiboItemLinks(plan.Links, prev.Links),
			EditHistory:  eh,
		}
	}

	sess.SetPartialMetaBuilder(func(runErr error) library.ItemMetadata {
		partialMeta := buildMeta(
			"partial",
			append([]library.MediaFile(nil), mediaFiles...),
			append([]library.MissingRecord(nil), missing...),
			editHistory,
		)
		if !isSiteStopError(runErr) && !mediaIsValid(partialMeta, "video.mp4") {
			addMissing(&partialMeta, "video.mp4", "视频尚未完成 ("+classifyDownloadError(runErr)+")")
		}
		return partialMeta
	})

	refreshOncePlan := m.makeSinglePlanRefresherForSite(ctx, site.Weibo, t.TargetID, planner)
	unverifiedLocalVideo := sess.IsAutoPreserve() &&
		library.SingleVideoMediaID(prev) == "" && mediaIsValidOrLocallyModified(prev, "video.mp4")

	// 1. Save, upgrade, or reuse cover.<ext> when enabled (with placeholder quarantine preservation).
	const videoRel = "video.mp4"
	localVideoID := library.SingleVideoMediaID(prev)
	sameMediaID := localVideoID != "" &&
		library.MediaIDsMatch("weibo", localVideoID, plan.MediaID, planSingleVideoRemoteURLs(plan)...)
	canReuseSingleMedia := sess.ShouldPreserveMonotonic() || (sess.HasProtectedLocal() && !sess.ForceOverwrite() && sameMediaID)

	localCoverRel := ""
	var suspectedPrevCover library.MediaFile
	hasSuspectedPrevCover := false
	if canReuseSingleMedia {
		firstCoverURL := ""
		if len(plan.CoverURLs) > 0 {
			firstCoverURL = plan.CoverURLs[0]
		}
		for _, mf := range prev.Media {
			if mf.Role == "cover" && mediaIsValid(prev, mf.Path) {
				if IsWeiboLocalPlaceholderImage(prev.ItemDir, mf.Path, firstNonEmptyStr(firstCoverURL, mf.Source), 0, 0, mf.GIF || site.URLExplicitlyNamesGIFImage(mf.Source)) {
					suspectedPrevCover = mf
					hasSuspectedPrevCover = true
				} else {
					localCoverRel = mf.Path
				}
				break
			}
		}
	}
	if cfg.SaveCover && len(plan.CoverURLs) > 0 {
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return fresh.CoverURLs, nil
		})
		coverMedia, cErr := m.stageOrUpgradeWeiboCoverSlot(
			ctx, sess, "cover", localCoverRel, localCoverRel != "", !unverifiedLocalVideo,
			plan.CoverURLs, plan.Width, plan.Height, plan.Transport, refreshCover,
		)
		if cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			coverReason := "封面保存失败 (" + classifyDownloadError(cErr) + ")"
			if isWeiboPlaceholderError(cErr) {
				coverReason = "封面" + WeiboImageUnavailableReason
			}
			if !sess.HasProtectedLocal() {
				missing = addMissingRecord(missing, "cover", coverReason)
			} else if hasSuspectedPrevCover {
				m.setFileError(workTask, "cover", "cover", coverReason)
				missing = append(missing, library.MissingRecord{Item: "cover", Reason: coverReason})
				if copied, rErr := copyLocalMediaToStageAs(prev, suspectedPrevCover.Path, suspectedPrevCover.Path, "cover", workDir); rErr == nil {
					copied.FromOrigin = suspectedPrevCover.FromOrigin
					mediaFiles = append(mediaFiles, *copied)
				}
			}
		} else if coverMedia != nil {
			coverMedia.FromOrigin = plan.VideoFromOrigin
			mediaFiles = replaceRoleMedia(mediaFiles, "cover", *coverMedia)
			missing = clearMissingRecord(missing, "cover")
		}
	} else if sess.ShouldPreserveMonotonic() && localCoverRel != "" {
		if copied, rErr := copyLocalMediaToStageAs(prev, localCoverRel, localCoverRel, "cover", workDir); rErr == nil {
			m.setFileProgress(workTask, "cover", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
			mediaFiles = append(mediaFiles, *copied)
		}
	} else if hasSuspectedPrevCover {
		if copied, rErr := copyLocalMediaToStageAs(prev, suspectedPrevCover.Path, suspectedPrevCover.Path, "cover", workDir); rErr == nil {
			copied.FromOrigin = suspectedPrevCover.FromOrigin
			mediaFiles = append(mediaFiles, *copied)
		}
	}

	// 2. Download, upgrade, or reuse single-file video.mp4 (streaming moov relocation, no elst required).
	respectChecked := t.Source != "manual"
	now := m.nowUTC()

	switch {
	case !sess.HasProtectedLocal() && sess.Exists() && mediaIsValid(prev, videoRel):
		for _, mf := range prev.Media {
			if mf.Path == videoRel {
				if plan.VideoFromOrigin {
					mf.FromOrigin = true
				}
				m.setFileProgress(workTask, "video", videoRel, "completed", mf.Bytes, mf.Bytes, 0)
				mediaFiles = mergeMediaFiles(mediaFiles, []library.MediaFile{mf})
				missing = clearMissingRecord(missing, videoRel)
				break
			}
		}
	case planHLSOnly:
		// Skip non-progressive HLS-only streams (e.g. wblive replays) before issuing any CDN request;
		// cover, metadata, and editHistory are preserved and committed as partial.
		missing = addMissingRecord(missing, videoRel, WeiboHLSOnlyMissingReason)
	case canReuseSingleMedia && ((unverifiedLocalVideo && mediaIsValidOrLocallyModified(prev, videoRel)) || ((!planUpgradesSingleVideoOptsAt(prev, plan, respectChecked, now) || len(progressiveURLs) == 0) && mediaIsValid(prev, videoRel))):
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
		m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
		mediaFiles = append(mediaFiles, *copied)
		if prev.DouyinVideo != nil {
			cp := *prev.DouyinVideo
			if cp.MediaID == "" {
				cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
			}
			syncWeiboVideoInfoFromDisk(prev.ItemDir, &cp)
			dvInfo = &cp
		}
		if prev.Duration > 0 {
			durSec = prev.Duration
		}
	default:
		refreshVideoURLs := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			if !sess.HasProtectedLocal() {
				if plan.Codec != "" && fresh.Codec != "" && !strings.EqualFold(plan.Codec, fresh.Codec) {
					return nil, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "续传地址的视频编码发生变化，已保留断点"}
				}
				if plan.QualityName != "" && fresh.QualityName != "" && !strings.EqualFold(plan.QualityName, fresh.QualityName) {
					return nil, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "续传地址的清晰度档位发生变化，已保留断点"}
				}
			}
			mp4s, _ := filterProgressiveWeiboVideoURLs(fresh.VideoURLs)
			return mp4s, nil
		})
		vidMedia, vidSummary, vErr := m.cacheWeiboSingleMP4WithSummaryCore(
			ctx, workTask, workDir, prev, false, "video", videoRel, progressiveURLs,
			plan.DurationSec, plan.Width, plan.Height, plan.Transport, refreshVideoURLs, false, !sess.HasProtectedLocal(),
			SingleMP4Options{ExpectedSize: plan.ExpectedSize, ExpectedBitrateBps: plan.Bitrate},
		)
		if vErr != nil {
			if sess.HasProtectedLocal() {
				if !sess.ForceOverwrite() && (!sess.IsConflict() || sameMediaID) && mediaIsValidOrLocallyModified(prev, videoRel) && ctx.Err() == nil && !isStorageError(vErr) && !isSiteStopError(vErr) {
					if copied, cErr := copyLocalMediaToStageAllowModified(prev, videoRel, videoRel, "video", workDir); cErr == nil {
						mediaFiles = append(mediaFiles, *copied)
						if prev.DouyinVideo != nil {
							cp := *prev.DouyinVideo
							if cp.MediaID == "" {
								cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
							}
							syncWeiboVideoInfoFromDisk(prev.ItemDir, &cp)
							planDR := firstNonEmptyStr(DetectVideoDynamicRange(plan.DynamicRange), DetectVideoDynamicRange(plan.VideoGear+" "+plan.QualityName))
							applyWeiboVideoCheckedCeiling(
								&cp, plan.Width, plan.Height,
								normalizedVideoResolutionTier(plan.Width, plan.Height, plan.QualityName, plan.VideoGear),
								plan.FPS, plan.Bitrate, planDR,
								library.WeiboCheckedReasonFetchFailed, m.nowUTC(),
							)
							dvInfo = &cp
						}
						if prev.Duration > 0 {
							durSec = prev.Duration
						}
						break
					}
					return vErr
				}
				if isDegradedSiteError(vErr) && (!IsHLSPlaylistStreamError(vErr) || localHasValidMedia(prev) || mediaIsValidOrLocallyModified(prev, videoRel)) {
					return wrapRemoteDegraded(vErr)
				}
			}
			if IsHLSPlaylistStreamError(vErr) {
				m.setFileError(workTask, "video", videoRel, WeiboHLSOnlyMissingReason)
				missing = addMissingRecord(missing, videoRel, WeiboHLSOnlyMissingReason)
				break
			}
			return vErr
		}
		planDR := firstNonEmptyStr(DetectVideoDynamicRange(plan.DynamicRange), DetectVideoDynamicRange(plan.VideoGear+" "+plan.QualityName))
		newW := firstPositiveInt(vidSummary.Width, vidMedia.Width, plan.Width)
		newH := firstPositiveInt(vidSummary.Height, vidMedia.Height, plan.Height)
		newFPS := firstPositiveInt(vidSummary.FPS, plan.FPS)
		newBitrate := firstPositiveInt64(vidSummary.Bitrate, plan.Bitrate)
		downgraded := false
		var effPrev library.DouyinVideoInfo
		if sess.ShouldPreserveMonotonic() && prev.DouyinVideo != nil && mediaIsValid(prev, videoRel) {
			effPrev, _, _ = ProbeWeiboLocalVideoInfo(prev.ItemDir, *prev.DouyinVideo)
			downgraded = weiboDownloadedVideoIsDowngraded(effPrev, newW, newH, planDR, newFPS, newBitrate)
		}
		if downgraded {
			// Post-download non-downgrade guard (prevents inflated component labels / FPS / bitrate from downgrading local V1).
			if stagedNewFull, rErr := resolveStageOrItemPath(workDir, videoRel); rErr == nil {
				_ = os.Remove(stagedNewFull)
			}
			copied, cErr := copyLocalMediaToStageAs(prev, videoRel, videoRel, "video", workDir)
			if cErr != nil {
				return cErr
			}
			m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
			mediaFiles = append(mediaFiles, *copied)
			cp := effPrev
			if cp.MediaID == "" {
				cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
			}
			applyWeiboVideoCheckedCeiling(
				&cp, plan.Width, plan.Height,
				normalizedVideoResolutionTier(plan.Width, plan.Height, plan.QualityName, plan.VideoGear),
				plan.FPS, plan.Bitrate, planDR,
				library.WeiboCheckedReasonVerifiedCeiling, m.nowUTC(),
			)
			dvInfo = &cp
			if prev.Duration > 0 {
				durSec = prev.Duration
			}
		} else {
			vidMedia.FromOrigin = plan.VideoFromOrigin
			mediaFiles = mergeMediaFiles(mediaFiles, []library.MediaFile{*vidMedia})
			missing = clearMissingRecord(missing, videoRel)
			durSec = vidMedia.Duration
			dvInfo = buildWeiboVideoInfoFromProbe(
				plan.MediaID, videoRel, plan.VideoGear, plan.QualityName, plan.Codec, plan.DynamicRange,
				plan.Width, plan.Height, plan.FPS, plan.Bitrate, plan.AvailableGears,
				vidSummary, vidMedia.Width, vidMedia.Height, m.nowUTC(),
			)
		}
	}

	if dvInfo == nil && prev.DouyinVideo != nil && !sess.HasProtectedLocal() {
		cp := *prev.DouyinVideo
		if cp.MediaID == "" {
			cp.MediaID = library.SanitizeMediaToken(plan.MediaID)
		}
		syncWeiboVideoInfoFromDisk(prev.ItemDir, &cp)
		dvInfo = &cp
	}

	var ehErr error
	editHistory, ehErr = m.materializeWeiboEditHistory(ctx, sess, plan, nil, &mediaFiles)
	if ehErr != nil {
		return ehErr
	}

	status := "complete"
	if len(missing) > 0 {
		status = "partial"
	}
	meta := buildMeta(status, mediaFiles, missing, editHistory)
	stampCacheStandardAndAssets(&meta, plan.EditTs, plan.EditCount, buildPlanAssetIDs(plan))
	if meta.Status == "complete" && len(meta.Missing) == 0 && weiboQualifiesForStandardV4(plan, false) {
		meta.CacheStandardVersion = library.WeiboCacheStandardVersion
	}
	if err := sess.Commit(meta); err != nil {
		return err
	}
	if status == "partial" {
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(missing)
	}
	return nil
}

func (m *Manager) executeWeiboSingleAudioTask(
	ctx context.Context,
	t *Task,
	plan WorkDownloadPlan,
	planner WorkPlanner,
	itemKind, rawID string,
	previous library.ItemMetadata,
	exists bool,
	itemDir string,
	forward bool,
	via *library.ItemVia,
) (result error) {
	resolvedKey := firstNonEmptyStr(plan.ItemKey, t.ItemKey, library.CanonicalItemKey(string(site.Weibo), itemKind, rawID))
	sess, err := m.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:     t,
		Plan:     plan,
		Previous: previous,
		Exists:   exists,
		ItemDir:  itemDir,
		ItemKey:  resolvedKey,
		RawID:    rawID,
		SkipPreCheck: func(prev library.ItemMetadata, p WorkDownloadPlan, mode string, force bool) bool {
			return mode == "" && !force && prev.Origin != nil && !prev.Origin.Unavailable && p.OriginUnavailable && mediaIsValid(prev, "audio.m4a")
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
	desc := sess.PreserveBodyText(plan.Desc, editAdvanced)
	title := firstNonEmptyStr(plan.Title, desc, t.Title, "微博音频 "+rawID)
	canonicalURL := firstNonEmptyStr(sanitizeStoredURL(plan.CanonicalURL), weiboFallbackCanonicalURL(itemKind, rawID))
	t.Title = title
	t.AuthorName = firstNonEmptyStr(plan.AuthorName, t.AuthorName)
	t.AuthorFace = sanitizeWeiboTaskURL(firstNonEmptyStr(plan.AuthorFace, t.AuthorFace))
	if len(plan.CoverURLs) > 0 {
		t.CoverURL = sanitizeWeiboTaskURL(plan.CoverURLs[0])
	}

	dynType := "audio"
	typeLabel := "音频"
	if forward {
		dynType = "forward"
		typeLabel = "转发"
	} else if itemKind == "video" {
		dynType = ""
	}

	originMeta, _ := preserveValidLocalOrigin(buildWeiboItemOrigin(plan, prev), prev, sess.IsConflict())
	cardMeta := buildWeiboItemRichCard(plan.Card, prev.Card)

	var mediaFiles []library.MediaFile
	var missing []library.MissingRecord
	if !sess.HasProtectedLocal() {
		mediaFiles = append([]library.MediaFile(nil), prev.Media...)
		missing = append([]library.MissingRecord(nil), prev.Missing...)
	}
	durSec := plan.DurationSec
	var musicMeta *library.MusicInfo
	editHistory := library.SanitizeItemEditHistory(prev.EditHistory)

	const audioRel = "audio.m4a"
	buildMeta := func(status string, mfs []library.MediaFile, miss []library.MissingRecord, eh []library.ItemEditRevision) library.ItemMetadata {
		return library.ItemMetadata{
			Version:     1,
			ID:          itemKind + ":" + rawID,
			Site:        string(site.Weibo),
			Kind:        itemKind,
			Status:      status,
			Title:       title,
			Desc:        desc,
			Text:        desc,
			DynamicType: dynType,
			TypeLabel:   typeLabel,
			URL:         canonicalURL,
			PubTs:       plan.PubTs,
			CachedAt:    prev.CachedAt,
			Duration:    durSec,
			Author: library.ItemAuthor{
				Site: string(site.Weibo),
				UID:  plan.AuthorUID,
				Name: t.AuthorName,
				Face: t.AuthorFace,
			},
			Media:        mfs,
			Music:        musicMeta,
			Missing:      miss,
			DirectCached: true,
			Via:          via,
			Origin:       originMeta,
			Card:         cardMeta,
			Links:        buildWeiboItemLinks(plan.Links, prev.Links),
			EditHistory:  eh,
		}
	}

	sess.SetPartialMetaBuilder(func(runErr error) library.ItemMetadata {
		partialMeta := buildMeta(
			"partial",
			append([]library.MediaFile(nil), mediaFiles...),
			append([]library.MissingRecord(nil), missing...),
			editHistory,
		)
		if !isSiteStopError(runErr) && !mediaIsValid(partialMeta, audioRel) {
			addMissing(&partialMeta, audioRel, "音频尚未完成 ("+classifyDownloadError(runErr)+")")
		}
		return partialMeta
	})

	refreshOncePlan := m.makeSinglePlanRefresherForSite(ctx, site.Weibo, t.TargetID, planner)

	// 1. Save, upgrade, or reuse optional cover.<ext> when enabled.
	localCoverRel := ""
	var suspectedPrevCover library.MediaFile
	hasSuspectedPrevCover := false
	if sess.ShouldPreserveMonotonic() {
		firstCoverURL := ""
		if len(plan.CoverURLs) > 0 {
			firstCoverURL = plan.CoverURLs[0]
		}
		for _, mf := range prev.Media {
			if mf.Role == "cover" && mediaIsValid(prev, mf.Path) {
				if IsWeiboLocalPlaceholderImage(prev.ItemDir, mf.Path, firstNonEmptyStr(firstCoverURL, mf.Source), 0, 0, mf.GIF || site.URLExplicitlyNamesGIFImage(mf.Source)) {
					suspectedPrevCover = mf
					hasSuspectedPrevCover = true
				} else {
					localCoverRel = mf.Path
				}
				break
			}
		}
	}
	if cfg.SaveCover && len(plan.CoverURLs) > 0 {
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return fresh.CoverURLs, nil
		})
		coverMedia, cErr := m.stageOrUpgradeWeiboCoverSlot(
			ctx, sess, "cover", localCoverRel, localCoverRel != "", true,
			plan.CoverURLs, 0, 0, plan.Transport, refreshCover,
		)
		if cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			coverReason := "封面保存失败 (" + classifyDownloadError(cErr) + ")"
			if isWeiboPlaceholderError(cErr) {
				coverReason = "封面" + WeiboImageUnavailableReason
			}
			if !sess.HasProtectedLocal() {
				missing = addMissingRecord(missing, "cover", coverReason)
			} else if hasSuspectedPrevCover {
				m.setFileError(workTask, "cover", "cover", coverReason)
				missing = append(missing, library.MissingRecord{Item: "cover", Reason: coverReason})
				if copied, rErr := copyLocalMediaToStageAs(prev, suspectedPrevCover.Path, suspectedPrevCover.Path, "cover", workDir); rErr == nil {
					copied.FromOrigin = suspectedPrevCover.FromOrigin
					mediaFiles = append(mediaFiles, *copied)
				}
			}
		} else if coverMedia != nil {
			coverMedia.FromOrigin = plan.VideoFromOrigin
			mediaFiles = replaceRoleMedia(mediaFiles, "cover", *coverMedia)
			missing = clearMissingRecord(missing, "cover")
		}
	} else if sess.ShouldPreserveMonotonic() && localCoverRel != "" {
		if copied, rErr := copyLocalMediaToStageAs(prev, localCoverRel, localCoverRel, "cover", workDir); rErr == nil {
			m.setFileProgress(workTask, "cover", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
			mediaFiles = append(mediaFiles, *copied)
		}
	} else if hasSuspectedPrevCover {
		if copied, rErr := copyLocalMediaToStageAs(prev, suspectedPrevCover.Path, suspectedPrevCover.Path, "cover", workDir); rErr == nil {
			copied.FromOrigin = suspectedPrevCover.FromOrigin
			mediaFiles = append(mediaFiles, *copied)
		}
	}

	// 2. Download or reuse validated audio-only MP4 stored as audio.m4a (role: "audio").
	switch {
	case !sess.HasProtectedLocal() && sess.Exists() && mediaIsValid(prev, audioRel):
		for _, mf := range prev.Media {
			if mf.Path == audioRel {
				if plan.VideoFromOrigin {
					mf.FromOrigin = true
				}
				m.setFileProgress(workTask, "audio", audioRel, "completed", mf.Bytes, mf.Bytes, 0)
				mediaFiles = mergeMediaFiles(mediaFiles, []library.MediaFile{mf})
				missing = clearMissingRecord(missing, audioRel)
				missing = clearMissingRecord(missing, "video.mp4")
				if mf.Duration > 0 {
					durSec = mf.Duration
				}
				break
			}
		}
	case sess.ShouldPreserveMonotonic() && mediaIsValidOrLocallyModified(prev, audioRel):
		copied, cErr := copyLocalMediaToStageAllowModified(prev, audioRel, audioRel, "audio", workDir)
		if cErr != nil {
			return cErr
		}
		m.setFileProgress(workTask, "audio", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
		mediaFiles = append(mediaFiles, *copied)
		missing = clearMissingRecord(missing, audioRel)
		missing = clearMissingRecord(missing, "video.mp4")
		if prev.Duration > 0 {
			durSec = prev.Duration
		} else if copied.Duration > 0 {
			durSec = copied.Duration
		}
	default:
		refreshAudioURLs := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return fresh.AudioURLs, nil
		})
		audioMedia, _, aErr := m.cacheWeiboSingleAudioMP4(
			ctx, workTask, workDir, prev, false, audioRel, plan.AudioURLs,
			plan.DurationSec, plan.Transport, refreshAudioURLs, !sess.HasProtectedLocal(),
			SingleMP4Options{ExpectedSize: plan.ExpectedSize, ExpectedBitrateBps: plan.Bitrate},
		)
		if aErr != nil {
			if sess.HasProtectedLocal() {
				if !sess.ForceOverwrite() && !sess.IsConflict() && mediaIsValidOrLocallyModified(prev, audioRel) && ctx.Err() == nil && !isStorageError(aErr) && !isSiteStopError(aErr) {
					if copied, cErr := copyLocalMediaToStageAllowModified(prev, audioRel, audioRel, "audio", workDir); cErr == nil {
						mediaFiles = append(mediaFiles, *copied)
						if prev.Duration > 0 {
							durSec = prev.Duration
						}
						break
					}
					return aErr
				}
				if isDegradedSiteError(aErr) {
					return wrapRemoteDegraded(aErr)
				}
			}
			return aErr
		}
		audioMedia.FromOrigin = plan.VideoFromOrigin
		mediaFiles = mergeMediaFiles(mediaFiles, []library.MediaFile{*audioMedia})
		missing = clearMissingRecord(missing, audioRel)
		missing = clearMissingRecord(missing, "video.mp4")
		if audioMedia.Duration > 0 {
			durSec = audioMedia.Duration
		}
	}

	audioTitle := firstNonEmptyStr(plan.OriginVideoTitle, title, "微博音频")
	audioAuthor := firstNonEmptyStr(plan.AuthorName, t.AuthorName)
	if plan.VideoFromOrigin && strings.TrimSpace(plan.OriginAuthorName) != "" {
		audioAuthor = strings.TrimSpace(plan.OriginAuthorName)
	}
	musicMeta = &library.MusicInfo{
		Title:    audioTitle,
		Author:   audioAuthor,
		Duration: durSec,
		File:     audioRel,
	}

	var ehErr error
	editHistory, ehErr = m.materializeWeiboEditHistory(ctx, sess, plan, nil, &mediaFiles)
	if ehErr != nil {
		return ehErr
	}

	status := "complete"
	if len(missing) > 0 {
		status = "partial"
	}
	meta := buildMeta(status, mediaFiles, missing, editHistory)
	stampCacheStandardAndAssets(&meta, plan.EditTs, plan.EditCount, buildPlanAssetIDs(plan))
	if meta.Status == "complete" && len(meta.Missing) == 0 && weiboQualifiesForStandardV4(plan, false) {
		meta.CacheStandardVersion = library.WeiboCacheStandardVersion
	}
	if err := sess.Commit(meta); err != nil {
		return err
	}
	if status == "partial" {
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(missing)
	}
	return nil
}

func (m *Manager) executeWeiboPostTask(
	ctx context.Context,
	t *Task,
	plan WorkDownloadPlan,
	planner WorkPlanner,
	itemKind, rawID string,
	previous library.ItemMetadata,
	exists bool,
	itemDir string,
	forward bool,
	via *library.ItemVia,
) (result error) {
	resolvedKey := firstNonEmptyStr(plan.ItemKey, t.ItemKey, library.CanonicalItemKey(string(site.Weibo), itemKind, rawID))
	sess, err := m.beginWorkSwapSession(ctx, workSwapSessionConfig{
		Task:     t,
		Plan:     plan,
		Previous: previous,
		Exists:   exists,
		ItemDir:  itemDir,
		ItemKey:  resolvedKey,
		RawID:    rawID,
		SkipPreCheck: func(prev library.ItemMetadata, p WorkDownloadPlan, mode string, force bool) bool {
			// Monotonic Origin protection (Invariant #4): if a forwarded post's Origin later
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
	desc := sess.PreserveBodyText(plan.Desc, editAdvanced)
	title := firstNonEmptyStr(plan.Title, desc, t.Title, "微博 "+rawID)
	canonicalURL := firstNonEmptyStr(sanitizeStoredURL(plan.CanonicalURL), weiboFallbackCanonicalURL(itemKind, rawID))
	t.Title = title
	t.AuthorName = firstNonEmptyStr(plan.AuthorName, t.AuthorName)
	t.AuthorFace = sanitizeWeiboTaskURL(firstNonEmptyStr(plan.AuthorFace, t.AuthorFace))
	coverURLs := plan.CoverURLs
	if len(plan.Pages) == 0 {
		coverURLs = filterAllowedWeiboCoverURLs(plan.CoverURLs, plan.Transport)
	}
	if len(coverURLs) > 0 {
		t.CoverURL = sanitizeWeiboTaskURL(coverURLs[0])
	} else if len(plan.Pages) == 0 && strings.TrimSpace(t.CoverURL) != "" && plan.Transport.ValidateURL(t.CoverURL) != nil {
		t.CoverURL = ""
	}

	dynType := "word"
	typeLabel := "文字"
	if len(plan.Pages) > 0 || (preserveOriginFiles && len(prev.NotePages) > 0) {
		dynType = "draw"
		typeLabel = "图文"
	}
	if forward {
		dynType = "forward"
		typeLabel = "转发"
	}

	originMeta, preservedOrigin := preserveValidLocalOrigin(buildWeiboItemOrigin(plan, prev), prev, sess.IsConflict())
	if preservedOrigin {
		preserveOriginFiles = true
	}
	cardMeta := buildWeiboItemRichCard(plan.Card, prev.Card)

	var mediaFiles []library.MediaFile
	var notePages []library.NotePageRecord
	var missing []library.MissingRecord
	var partialErrors []string

	sess.SetPartialMetaBuilder(func(runErr error) library.ItemMetadata {
		partialMissing := append([]library.MissingRecord(nil), missing...)
		if !isSiteStopError(runErr) {
			partialMissing = append(partialMissing, library.MissingRecord{
				Item:   "post",
				Reason: "微博缓存尚未完成 (" + classifyDownloadError(runErr) + ")",
			})
		}
		return library.ItemMetadata{
			Version:     1,
			ID:          itemKind + ":" + rawID,
			Site:        string(site.Weibo),
			Kind:        itemKind,
			Status:      "partial",
			Title:       title,
			Desc:        plan.Desc,
			Text:        plan.Desc,
			DynamicType: dynType,
			TypeLabel:   typeLabel,
			URL:         canonicalURL,
			PubTs:       plan.PubTs,
			CachedAt:    prev.CachedAt,
			Author: library.ItemAuthor{
				Site: string(site.Weibo),
				UID:  plan.AuthorUID,
				Name: t.AuthorName,
				Face: t.AuthorFace,
			},
			Media:        mergeMediaFiles(prev.Media, mediaFiles),
			NotePages:    notePages,
			Missing:      partialMissing,
			DirectCached: true,
			Via:          via,
			Origin:       originMeta,
			Card:         cardMeta,
			Links:        buildWeiboItemLinks(plan.Links, prev.Links),
			EditHistory:  library.SanitizeItemEditHistory(prev.EditHistory),
		}
	})

	refreshOncePlan := m.makeSinglePlanRefresherForSite(ctx, site.Weibo, t.TargetID, planner)
	livePhotoTransport := weiboLivePhotoTransport(plan.Transport)

	if cfg.SaveCover && len(coverURLs) > 0 && len(plan.Pages) == 0 {
		localCoverRel := ""
		if sess.ShouldPreserveMonotonic() {
			firstCoverURL := coverURLs[0]
			for _, mf := range prev.Media {
				if mf.Role == "cover" && mediaIsValid(prev, mf.Path) {
					if !IsWeiboLocalPlaceholderImage(prev.ItemDir, mf.Path, firstNonEmptyStr(firstCoverURL, mf.Source), 0, 0, mf.GIF || site.URLExplicitlyNamesGIFImage(mf.Source)) {
						localCoverRel = mf.Path
					}
					break
				}
			}
		}
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return filterAllowedWeiboCoverURLs(fresh.CoverURLs, plan.Transport), nil
		})
		coverMedia, cErr := m.stageOrUpgradeWeiboCoverSlot(
			ctx, sess, "cover", localCoverRel, localCoverRel != "", true,
			coverURLs, 0, 0, plan.Transport, refreshCover,
		)
		if cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			if (site.IsKind(cErr, site.ErrKindBlocked) || isRedirectBlockedUnavailable(cErr)) && (plan.Card != nil || plan.OriginCard != nil) {
				// Optional card cover blocked or redirected to an off-allowlist host:
				// keep strict redirect/dialer enforcement, skip the blocked cover cleanly
				// instead of marking a card-only post partial.
				t.CoverURL = ""
				coverMedia = nil
				cErr = nil
			}
		}
		if cErr != nil {
			coverReason := "封面保存失败 (" + classifyDownloadError(cErr) + ")"
			if isWeiboPlaceholderError(cErr) {
				coverReason = "封面" + WeiboImageUnavailableReason
			}
			m.setFileError(workTask, "cover", "cover", coverReason)
			missing = append(missing, library.MissingRecord{
				Item:   "cover",
				Reason: coverReason,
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
				if copied, rErr := copyLocalMediaToStageAs(prev, mf.Path, mf.Path, mf.Role, workDir); rErr == nil {
					copied.FromOrigin = true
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

	isLegacyLocalPlaceholderImage := func(rel string, pageGIF bool, urls []string, width, height int, isGIFSlot bool) bool {
		firstURL := ""
		if len(urls) > 0 {
			firstURL = urls[0]
		}
		prevMF, hasPrev := findMediaFileByPath(prev.Media, rel)
		checkURL := firstNonEmptyStr(firstURL, prevMF.Source)
		slotGIF := isGIFSlot || pageGIF || (hasPrev && (prevMF.GIF || site.URLExplicitlyNamesGIFImage(prevMF.Source)))
		return IsWeiboLocalPlaceholderImage(prev.ItemDir, rel, checkURL, width, height, slotGIF)
	}
	respectChecked := t.Source != "manual"

	anyNoWMDeferred := false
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
		if pageKind == "" {
			if len(page.VideoURLs) > 0 {
				pageKind = "live_photo"
			} else {
				pageKind = "image"
			}
		}

		switch pageKind {
		case "gif":
			var imgMedia *library.MediaFile
			var gifVidMedia *library.MediaFile
			var gifCoverMedia *library.MediaFile
			var imgErr error
			var prevGIFImgMF library.MediaFile
			hasPrevGIFImg := false
			wantGIFImgUpgrade := false
			fetchedFreshGIF := false
			fetchFailedGIF := false
			isLegacyPlaceholder := false
			if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Image != "" {
				// Signal 3 does not apply to GIF slots; only static-URL mismatches can flag a slot.
				isLegacyPlaceholder = isLegacyLocalPlaceholderImage(reusableLP.Image, reusableLP.GIF, page.ImageURLs, page.Width, page.Height, true)
			}
			hasValidLocalSlot := sess.HasProtectedLocal() && canReuseLocal && reusableLP.Image != "" && !isLegacyPlaceholder
			if sess.HasProtectedLocal() && !sess.ForceOverwrite() && canReuseLocal {
				if hasValidLocalSlot && strings.EqualFold(filepath.Ext(reusableLP.Image), ".gif") {
					prevGIFImgMF, hasPrevGIFImg = findMediaFileByPath(prev.Media, reusableLP.Image)
					wantGIFImgUpgrade = !unverifiedLocalSlot && weiboImageSlotShouldAttemptUpgradeOpts(prev, prevGIFImgMF, reusableLP.Image, reusableLP.Width, reusableLP.Height, reusableLP.CheckedWidth, reusableLP.CheckedHeight, reusableLP.CheckedReason, reusableLP.CheckedAt, reusableLP.CheckedRetryCount, page.ImageURLs, page.Width, page.Height, false, respectChecked, m.nowUTC())
					if !wantGIFImgUpgrade {
						if copied, rErr := copyLocalMediaToStageAs(prev, reusableLP.Image, prefix, "image", workDir); rErr == nil {
							m.setFileProgress(workTask, "image", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
							imgMedia = copied
						}
					}
				} else if reusableLP.Video != "" && reusableLP.GIF && (unverifiedLocalSlot || !hasWeiboGIFCandidateURL(page.ImageURLs)) {
					videoRel := fmt.Sprintf("images/%02d.mp4", pageIdx)
					var copied *library.MediaFile
					var rErr error
					if unverifiedLocalSlot {
						copied, rErr = copyLocalMediaToStageAllowModified(prev, reusableLP.Video, videoRel, "video", workDir)
					} else {
						copied, rErr = copyLocalMediaToStageAs(prev, reusableLP.Video, videoRel, "video", workDir)
					}
					if rErr == nil {
						m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
						gifVidMedia = copied
						if reusableLP.Cover != "" {
							var copiedCov *library.MediaFile
							var cErr error
							if unverifiedLocalSlot {
								copiedCov, cErr = copyLocalMediaToStageAllowModified(prev, reusableLP.Cover, prefix, "cover", workDir)
							} else {
								copiedCov, cErr = copyLocalMediaToStageAs(prev, reusableLP.Cover, prefix, "cover", workDir)
							}
							if cErr == nil {
								m.setFileProgress(workTask, "cover", copiedCov.Path, "completed", copiedCov.Bytes, copiedCov.Bytes, 0)
								gifCoverMedia = copiedCov
							}
						}
					}
				}
			}
			if imgMedia == nil && gifVidMedia == nil {
				fetchedFreshGIF = true
				if len(page.ImageURLs) > 0 {
					refreshImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
						if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
							return p.ImageURLs, nil
						}
						return nil, nil
					})
					imgMedia, imgErr = m.cacheWeiboStillImageOpts(ctx, workTask, workDir, prev, sess.ExistsUnprotected(), "image", prefix, page.ImageURLs, page.Width, page.Height, true, plan.Transport, refreshImg)
					if imgErr == nil && imgMedia != nil && wantGIFImgUpgrade && hasPrevGIFImg {
						imgMedia = m.verifyOrFallbackWeiboUpgradedImage(prev, prevGIFImgMF, prefix, "image", workDir, imgMedia, page.ImageURLs, page.Width, page.Height, true)
					}
				}
				// If .gif failed OR image URL only yielded a static non-.gif poster, fall back to GIFVideoURL MP4 when available.
				needVideoFallback := len(page.VideoURLs) > 0 && (imgErr != nil || imgMedia == nil || !strings.EqualFold(filepath.Ext(imgMedia.Path), ".gif"))
				if needVideoFallback && (imgErr == nil || (!isSiteStopError(imgErr) && !isStorageError(imgErr) && ctx.Err() == nil)) {
					videoRel := fmt.Sprintf("images/%02d.mp4", pageIdx)
					gifVidTransport := plan.Transport
					for _, vu := range page.VideoURLs {
						if site.IsWeiboLivePhotoInitialURL(vu) {
							gifVidTransport = livePhotoTransport
							break
						}
					}
					refreshGifVid := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
						if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
							return p.VideoURLs, nil
						}
						return nil, nil
					})
					vidMedia, vErr := m.cacheWeiboSingleMP4(ctx, workTask, workDir, prev, sess.ExistsUnprotected(), "video", videoRel, page.VideoURLs, page.DurationSec, page.Width, page.Height, gifVidTransport, refreshGifVid, false)
					if vErr != nil {
						if isSiteStopError(vErr) || isStorageError(vErr) || ctx.Err() != nil {
							return vErr
						}
						if imgMedia == nil && imgErr == nil {
							imgErr = vErr
						}
					} else if vidMedia != nil {
						gifVidMedia = vidMedia
						if imgMedia != nil {
							imgMedia.Role = "cover"
							gifCoverMedia = imgMedia
							imgMedia = nil
						}
						imgErr = nil
					}
				}
				if imgMedia == nil && gifVidMedia == nil && imgErr != nil && sess.HasProtectedLocal() && canReuseLocal && ctx.Err() == nil && !isStorageError(imgErr) && !isSiteStopError(imgErr) {
					if hasValidLocalSlot {
						if copied, rErr := copyLocalMediaToStageAllowModified(prev, reusableLP.Image, prefix, "image", workDir); rErr == nil {
							m.setFileProgress(workTask, "image", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
							imgMedia, imgErr = copied, nil
							fetchFailedGIF = true
						}
					} else if reusableLP.Video != "" {
						videoRel := fmt.Sprintf("images/%02d.mp4", pageIdx)
						if copied, rErr := copyLocalMediaToStageAllowModified(prev, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
							m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
							gifVidMedia, imgErr = copied, nil
							fetchFailedGIF = true
						}
					}
				}
			}
			if gifVidMedia != nil {
				gifVidMedia.FromOrigin = page.FromOrigin
				gifVidMedia.GIF = true
				recW := firstPositiveInt(gifVidMedia.Width, page.Width)
				recH := firstPositiveInt(gifVidMedia.Height, page.Height)
				recDur := firstPositiveInt(gifVidMedia.Duration, page.DurationSec)
				var coverRel string
				if gifCoverMedia != nil {
					gifCoverMedia.FromOrigin = page.FromOrigin
					gifCoverMedia.GIF = true
					coverRel = gifCoverMedia.Path
					mediaFiles = append(mediaFiles, *gifCoverMedia)
				}
				mediaFiles = append(mediaFiles, *gifVidMedia)
				notePages = append(notePages, library.NotePageRecord{
					Index:      pageIdx,
					Kind:       "video",
					GIF:        true,
					MediaID:    cleanPageMediaID,
					FromOrigin: page.FromOrigin,
					Cover:      coverRel,
					Video:      gifVidMedia.Path,
					Width:      recW,
					Height:     recH,
					Duration:   recDur,
				})
				continue
			}
			if imgErr != nil || imgMedia == nil {
				if imgErr == nil {
					imgErr = &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "动图下载地址列表为空"}
				}
				if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
					return imgErr
				}
				reason := fmt.Sprintf("第 %02d 张动图下载失败 (%s)", pageIdx, classifyDownloadError(imgErr))
				if isWeiboPlaceholderError(imgErr) {
					reason = fmt.Sprintf("第 %02d 张%s", pageIdx, WeiboImageUnavailableReason)
				}
				m.setFileError(workTask, "image", prefix, reason)
				hasValidLocalGIF := hasValidLocalSlot || (sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValid(prev, reusableLP.Video))
				degErr, recDeg := sess.HandleProtectedSlotFailure(hasValidLocalGIF, canReuseLocal, imgErr, reason)
				if degErr != nil {
					return degErr
				}
				missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: reason})
				if recDeg || !sess.IsConflict() {
					partialErrors = append(partialErrors, reason)
				}
				notePages = append(notePages, library.NotePageRecord{Index: pageIdx, Kind: "image", GIF: true, MediaID: cleanPageMediaID, FromOrigin: page.FromOrigin, Width: page.Width, Height: page.Height})
				continue
			}
			imgMedia.FromOrigin = page.FromOrigin
			imgMedia.GIF = true
			mediaFiles = append(mediaFiles, *imgMedia)
			gifRecW := firstPositiveInt(imgMedia.Width, page.Width)
			gifRecH := firstPositiveInt(imgMedia.Height, page.Height)
			gifCheckedW, gifCheckedH, gifCheckedReason, gifCheckedAt, gifCheckedRetry := resolveWeiboCheckedImageState(
				fetchedFreshGIF, fetchFailedGIF, canReuseLocal,
				reusableLP.CheckedWidth, reusableLP.CheckedHeight,
				reusableLP.CheckedReason, reusableLP.CheckedAt, reusableLP.CheckedRetryCount,
				gifRecW, gifRecH, page.Width, page.Height, m.nowUTC(),
			)
			notePages = append(notePages, library.NotePageRecord{
				Index:             pageIdx,
				Kind:              "image",
				GIF:               true,
				MediaID:           cleanPageMediaID,
				FromOrigin:        page.FromOrigin,
				Image:             imgMedia.Path,
				Width:             gifRecW,
				Height:            gifRecH,
				CheckedWidth:      gifCheckedW,
				CheckedHeight:     gifCheckedH,
				CheckedReason:     gifCheckedReason,
				CheckedAt:         gifCheckedAt,
				CheckedRetryCount: gifCheckedRetry,
			})

		case "image":
			isLegacyPlaceholder := false
			if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Image != "" {
				// Never reuse a legacy placeholder GIF that slipped into an old build!
				isLegacyPlaceholder = isLegacyLocalPlaceholderImage(reusableLP.Image, reusableLP.GIF, page.ImageURLs, page.Width, page.Height, false)
			}
			hasValidLocalSlot := sess.HasProtectedLocal() && canReuseLocal && reusableLP.Image != "" && !isLegacyPlaceholder
			refreshImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
				if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
					return p.ImageURLs, nil
				}
				return nil, nil
			})
			imgRes, imgErr := m.stageOrUpgradeWeiboPageImageSlot(
				ctx, sess, prefix, reusableLP, hasValidLocalSlot, !unverifiedLocalSlot,
				page, respectChecked, plan.Transport, refreshImg,
			)
			imgMedia := imgRes.Media
			if imgErr != nil {
				if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
					return imgErr
				}
				reason := fmt.Sprintf("第 %02d 张图片下载失败 (%s)", pageIdx, classifyDownloadError(imgErr))
				if isWeiboPlaceholderError(imgErr) {
					reason = fmt.Sprintf("第 %02d 张%s", pageIdx, WeiboImageUnavailableReason)
				}
				m.setFileError(workTask, "image", prefix, reason)
				// DEC-108 non-regression guard: only treat as degraded when overwriting/replacing
				// a changed/new slot or a slot with valid local V1 media; an unchanged-ID slot
				// already missing or a legacy placeholder in V1 records MissingRecord cleanly.
				degErr, recDeg := sess.HandleProtectedSlotFailure(hasValidLocalSlot, canReuseLocal, imgErr, reason)
				if degErr != nil {
					return degErr
				}
				missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: reason})
				if recDeg || !sess.IsConflict() {
					partialErrors = append(partialErrors, reason)
				}
				notePages = append(notePages, library.NotePageRecord{Index: pageIdx, Kind: "image", MediaID: cleanPageMediaID, FromOrigin: page.FromOrigin, Width: page.Width, Height: page.Height})
				continue
			}
			imgMedia.FromOrigin = page.FromOrigin
			mediaFiles = append(mediaFiles, *imgMedia)
			var noWMPath string
			nowmMedia, nowmDeferred, nowmErr := m.cacheWeiboWatermarkFreeCompanion(ctx, sess, canReuseLocal, reusableLP, pageIdx, page, imgMedia, plan.Transport)
			if nowmErr != nil {
				return nowmErr
			}
			if nowmDeferred {
				anyNoWMDeferred = true
			}
			if nowmMedia != nil {
				nowmMedia.FromOrigin = page.FromOrigin
				noWMPath = nowmMedia.Path
				mediaFiles = append(mediaFiles, *nowmMedia)
			}
			imgRecW := firstPositiveInt(imgMedia.Width, page.Width)
			imgRecH := firstPositiveInt(imgMedia.Height, page.Height)
			imgCheckedW, imgCheckedH, imgCheckedReason, imgCheckedAt, imgCheckedRetry := resolveWeiboCheckedImageState(
				imgRes.FetchedFresh, imgRes.FetchFailed, canReuseLocal,
				reusableLP.CheckedWidth, reusableLP.CheckedHeight,
				reusableLP.CheckedReason, reusableLP.CheckedAt, reusableLP.CheckedRetryCount,
				imgRecW, imgRecH, page.Width, page.Height, m.nowUTC(),
			)
			notePages = append(notePages, library.NotePageRecord{
				Index:             pageIdx,
				Kind:              "image",
				MediaID:           cleanPageMediaID,
				FromOrigin:        page.FromOrigin,
				Image:             imgMedia.Path,
				NoWatermark:       noWMPath,
				Width:             imgRecW,
				Height:            imgRecH,
				CheckedWidth:      imgCheckedW,
				CheckedHeight:     imgCheckedH,
				CheckedReason:     imgCheckedReason,
				CheckedAt:         imgCheckedAt,
				CheckedRetryCount: imgCheckedRetry,
			})

		case "live_photo", "motion":
			isLegacyPlaceholder := false
			if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Image != "" {
				isLegacyPlaceholder = isLegacyLocalPlaceholderImage(reusableLP.Image, reusableLP.GIF, page.ImageURLs, page.Width, page.Height, false)
			}
			hasValidLocalSlot := sess.HasProtectedLocal() && canReuseLocal && reusableLP.Image != "" && !isLegacyPlaceholder
			refreshImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
				if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
					return p.ImageURLs, nil
				}
				return nil, nil
			})
			imgRes, imgErr := m.stageOrUpgradeWeiboPageImageSlot(
				ctx, sess, prefix, reusableLP, hasValidLocalSlot, !unverifiedLocalSlot,
				page, respectChecked, plan.Transport, refreshImg,
			)
			imgMedia := imgRes.Media
			if imgErr != nil {
				if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
					return imgErr
				}
				reason := fmt.Sprintf("第 %02d 张实况静帧下载失败 (%s)", pageIdx, classifyDownloadError(imgErr))
				if isWeiboPlaceholderError(imgErr) {
					reason = fmt.Sprintf("第 %02d 张实况静帧：%s", pageIdx, WeiboImageUnavailableReason)
				}
				m.setFileError(workTask, "image", prefix, reason)
				degErr, recDeg := sess.HandleProtectedSlotFailure(hasValidLocalSlot, canReuseLocal, imgErr, reason)
				if degErr != nil {
					return degErr
				}
				missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: reason})
				if recDeg || !sess.IsConflict() {
					partialErrors = append(partialErrors, reason)
				}
			}

			motionRel := fmt.Sprintf("images/%02d_live.mp4", pageIdx)
			var motionMedia *library.MediaFile
			var mErr error
			if sess.HasProtectedLocal() && !sess.ForceOverwrite() && canReuseLocal && reusableLP.Motion != "" {
				if copied, rErr := copyLocalMediaToStageAs(prev, reusableLP.Motion, motionRel, "motion", workDir); rErr == nil {
					m.setFileProgress(workTask, "motion", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
					motionMedia = copied
				}
			}
			if motionMedia == nil {
				refreshMotion := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return p.VideoURLs, nil
					}
					return nil, nil
				})
				motionMedia, mErr = m.cacheWeiboLivePhotoClip(ctx, workTask, workDir, prev, sess.ExistsUnprotected(), motionRel, page.VideoURLs, page.DurationSec, page.Width, page.Height, livePhotoTransport, refreshMotion)
				if mErr != nil && sess.HasProtectedLocal() && canReuseLocal && reusableLP.Motion != "" && ctx.Err() == nil && !isStorageError(mErr) && !isSiteStopError(mErr) {
					if copied, rErr := copyLocalMediaToStageAllowModified(prev, reusableLP.Motion, motionRel, "motion", workDir); rErr == nil {
						m.setFileProgress(workTask, "motion", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
						motionMedia, mErr = copied, nil
					}
				}
			}
			rec := library.NotePageRecord{
				Index:      pageIdx,
				Kind:       "motion",
				MediaID:    cleanPageMediaID,
				FromOrigin: page.FromOrigin,
				Width:      page.Width,
				Height:     page.Height,
				Duration:   page.DurationSec,
			}
			if imgMedia != nil {
				rec.Image = imgMedia.Path
				rec.Width = firstPositiveInt(imgMedia.Width, page.Width)
				rec.Height = firstPositiveInt(imgMedia.Height, page.Height)
				rec.CheckedWidth, rec.CheckedHeight, rec.CheckedReason, rec.CheckedAt, rec.CheckedRetryCount = resolveWeiboCheckedImageState(
					imgRes.FetchedFresh, imgRes.FetchFailed, canReuseLocal,
					reusableLP.CheckedWidth, reusableLP.CheckedHeight,
					reusableLP.CheckedReason, reusableLP.CheckedAt, reusableLP.CheckedRetryCount,
					rec.Width, rec.Height, page.Width, page.Height, m.nowUTC(),
				)
				nowmMedia, nowmDeferred, nowmErr := m.cacheWeiboWatermarkFreeCompanion(ctx, sess, canReuseLocal, reusableLP, pageIdx, page, imgMedia, plan.Transport)
				if nowmErr != nil {
					return nowmErr
				}
				if nowmDeferred {
					anyNoWMDeferred = true
				}
				if nowmMedia != nil {
					nowmMedia.FromOrigin = page.FromOrigin
					rec.NoWatermark = nowmMedia.Path
					mediaFiles = append(mediaFiles, *nowmMedia)
				}
			}
			if mErr != nil {
				if isSiteStopError(mErr) || isStorageError(mErr) || ctx.Err() != nil {
					return mErr
				}
				reason := fmt.Sprintf("第 %02d 张实况片段下载失败 (%s)", pageIdx, classifyDownloadError(mErr))
				m.setFileError(workTask, "motion", motionRel, reason)
				hasValidLocalMotion := sess.HasProtectedLocal() && canReuseLocal && reusableLP.Motion != "" && mediaIsValid(prev, reusableLP.Motion)
				degErr, recDeg := sess.HandleProtectedSlotFailure(hasValidLocalMotion, canReuseLocal, mErr, reason)
				if degErr != nil {
					return degErr
				}
				missing = append(missing, library.MissingRecord{Item: motionRel, Reason: reason})
				if recDeg || !sess.IsConflict() {
					partialErrors = append(partialErrors, reason)
				}
			} else if motionMedia != nil {
				motionMedia.FromOrigin = page.FromOrigin
				if imgMedia != nil {
					imgMedia.Motion = motionMedia.Path
				}
				rec.Motion = motionMedia.Path
				if motionMedia.Duration > 0 {
					rec.Duration = motionMedia.Duration
				}
				mediaFiles = append(mediaFiles, *motionMedia)
			}
			if imgMedia != nil {
				imgMedia.FromOrigin = page.FromOrigin
				mediaFiles = append(mediaFiles, *imgMedia)
			}
			notePages = append(notePages, rec)

		case "video":
			var coverRel string
			if len(page.ImageURLs) > 0 {
				isLegacyCoverPlaceholder := false
				if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Cover != "" {
					isLegacyCoverPlaceholder = isLegacyLocalPlaceholderImage(reusableLP.Cover, false, page.ImageURLs, 0, 0, false)
				}
				hasValidLocalCover := sess.HasProtectedLocal() && canReuseLocal && reusableLP.Cover != "" && !isLegacyCoverPlaceholder
				refreshPageCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return p.ImageURLs, nil
					}
					return nil, nil
				})
				coverMedia, cErr := m.stageOrUpgradeWeiboCoverSlot(
					ctx, sess, prefix, reusableLP.Cover, hasValidLocalCover, !unverifiedLocalSlot,
					page.ImageURLs, page.Width, page.Height, plan.Transport, refreshPageCover,
				)
				if cErr != nil {
					if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
						return cErr
					}
					reason := fmt.Sprintf("第 %02d 项视频封面下载失败 (%s)", pageIdx, classifyDownloadError(cErr))
					if isWeiboPlaceholderError(cErr) {
						reason = fmt.Sprintf("第 %02d 项视频封面：%s", pageIdx, WeiboImageUnavailableReason)
					}
					m.setFileError(workTask, "cover", prefix, reason)
					degErr, recDeg := sess.HandleProtectedSlotFailure(hasValidLocalCover, canReuseLocal, cErr, reason)
					if degErr != nil {
						return degErr
					}
					missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d.cover", pageIdx), Reason: reason})
					if recDeg || !sess.IsConflict() {
						partialErrors = append(partialErrors, reason)
					}
				} else if coverMedia != nil {
					coverMedia.FromOrigin = page.FromOrigin
					coverRel = coverMedia.Path
					mediaFiles = append(mediaFiles, *coverMedia)
				}
			}

			videoRel := fmt.Sprintf("images/%02d.mp4", pageIdx)
			rec := library.NotePageRecord{
				Index:      pageIdx,
				Kind:       "video",
				MediaID:    cleanPageMediaID,
				FromOrigin: page.FromOrigin,
				Cover:      coverRel,
				Width:      page.Width,
				Height:     page.Height,
				Duration:   page.DurationSec,
			}
			progressiveURLs, sawHLS := filterProgressiveWeiboVideoURLs(page.VideoURLs)
			if len(progressiveURLs) == 0 && (page.HLSOnly || sawHLS || isWeiboPageHLSOnly(page)) {
				if sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && mediaIsValidOrLocallyModified(prev, reusableLP.Video) {
					reason := buildPageHLSOnlyReason(site.Weibo, prev, reusableLP, page, pageIdx, false)
					return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
				}
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: WeiboHLSOnlyMissingReason})
				if !(sess.IsConflict() && canReuseLocal && reusableLP.Video == "") {
					partialErrors = append(partialErrors, WeiboHLSOnlyMissingReason)
				}
				notePages = append(notePages, rec)
				continue
			}

			var vidMedia *library.MediaFile
			var vidSummary MuxTrackSummary
			var vErr error
			reusedLocalVideo := false
			rejectedVideoUpgrade := false
			fetchFailedVideoUpgrade := false
			var rejectedPrevDV library.DouyinVideoInfo
			if sess.HasProtectedLocal() && !sess.ForceOverwrite() && canReuseLocal && reusableLP.Video != "" &&
				(unverifiedLocalSlot || !notePageVideoNeedsUpgradeAt(site.Weibo, prev.ItemDir, reusableLP.VideoInfo, page, respectChecked, m.nowUTC())) {
				if copied, rErr := copyLocalMediaToStageAs(prev, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
					m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
					vidMedia = copied
					reusedLocalVideo = true
				}
			}
			if vidMedia == nil {
				refreshPageVideo := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						mp4s, _ := filterProgressiveWeiboVideoURLs(p.VideoURLs)
						return mp4s, nil
					}
					return nil, nil
				})
				vidMedia, vidSummary, vErr = m.cacheWeiboSingleMP4WithSummaryCore(
					ctx, workTask, workDir, prev, sess.ExistsUnprotected(), "video", videoRel, progressiveURLs,
					page.DurationSec, page.Width, page.Height, plan.Transport, refreshPageVideo, false, false,
					SingleMP4Options{ExpectedSize: page.ExpectedSize, ExpectedBitrateBps: page.Bitrate},
				)
				if vErr == nil && vidMedia != nil && sess.ShouldPreserveMonotonic() && canReuseLocal &&
					reusableLP.Video != "" && reusableLP.VideoInfo != nil {
					effPrev, _, _ := ProbeWeiboLocalVideoInfo(prev.ItemDir, *reusableLP.VideoInfo)
					pageDR := firstNonEmptyStr(DetectVideoDynamicRange(page.DynamicRange), DetectVideoDynamicRange(page.Gear+" "+page.QualityName))
					newW := firstPositiveInt(vidSummary.Width, vidMedia.Width, page.Width)
					newH := firstPositiveInt(vidSummary.Height, vidMedia.Height, page.Height)
					newFPS := firstPositiveInt(vidSummary.FPS, page.FPS)
					newBitrate := firstPositiveInt64(vidSummary.Bitrate, page.Bitrate)
					if weiboDownloadedVideoIsDowngraded(effPrev, newW, newH, pageDR, newFPS, newBitrate) {
						// Post-download non-downgrade guard for mixed-post video page upgrades.
						if stagedNewFull, rErr := resolveStageOrItemPath(workDir, videoRel); rErr == nil {
							_ = os.Remove(stagedNewFull)
						}
						if copied, rErr := copyLocalMediaToStageAs(prev, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
							m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
							vidMedia = copied
							reusedLocalVideo = true
							rejectedVideoUpgrade = true
							rejectedPrevDV = effPrev
						}
					}
				}
				if vErr != nil && sess.HasProtectedLocal() && canReuseLocal && reusableLP.Video != "" && ctx.Err() == nil && !isStorageError(vErr) && !isSiteStopError(vErr) {
					if copied, rErr := copyLocalMediaToStageAllowModified(prev, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
						m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
						vidMedia, vErr = copied, nil
						reusedLocalVideo = true
						fetchFailedVideoUpgrade = true
					}
				}
			}
			if vErr != nil {
				if isSiteStopError(vErr) || isStorageError(vErr) || ctx.Err() != nil {
					return vErr
				}
				reason := fmt.Sprintf("第 %02d 项视频下载失败 (%s)", pageIdx, classifyDownloadError(vErr))
				if IsHLSPlaylistStreamError(vErr) {
					reason = WeiboHLSOnlyMissingReason
				}
				m.setFileError(workTask, "video", videoRel, reason)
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
					var cp library.DouyinVideoInfo
					if rejectedVideoUpgrade {
						cp = rejectedPrevDV
						pageW, pageH := page.effectiveVideoDims()
						pageDR := firstNonEmptyStr(DetectVideoDynamicRange(page.DynamicRange), DetectVideoDynamicRange(page.Gear+" "+page.QualityName))
						applyWeiboVideoCheckedCeiling(&cp, pageW, pageH, normalizedVideoResolutionTier(pageW, pageH, page.QualityName, page.Gear), page.FPS, page.Bitrate, pageDR, library.WeiboCheckedReasonVerifiedCeiling, m.nowUTC())
					} else {
						cp = *reusableLP.VideoInfo
						syncWeiboVideoInfoFromDisk(prev.ItemDir, &cp)
						if fetchFailedVideoUpgrade {
							pageW, pageH := page.effectiveVideoDims()
							pageDR := firstNonEmptyStr(DetectVideoDynamicRange(page.DynamicRange), DetectVideoDynamicRange(page.Gear+" "+page.QualityName))
							applyWeiboVideoCheckedCeiling(&cp, pageW, pageH, normalizedVideoResolutionTier(pageW, pageH, page.QualityName, page.Gear), page.FPS, page.Bitrate, pageDR, library.WeiboCheckedReasonFetchFailed, m.nowUTC())
						}
					}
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
				} else {
					pageW, pageH := page.effectiveVideoDims()
					rec.VideoInfo = buildWeiboVideoInfoFromProbe(
						cleanPageMediaID, vidMedia.Path, page.Gear, page.QualityName, page.Codec, page.DynamicRange,
						pageW, pageH, page.FPS, page.Bitrate, nil,
						vidSummary, rec.Width, rec.Height, m.nowUTC(),
					)
					if rec.VideoInfo.Width > 0 {
						rec.Width = rec.VideoInfo.Width
					}
					if rec.VideoInfo.Height > 0 {
						rec.Height = rec.VideoInfo.Height
					}
				}
				mediaFiles = append(mediaFiles, *vidMedia)
			}
			notePages = append(notePages, rec)

		default:
			var savedImg string
			if len(page.ImageURLs) > 0 {
				refreshUnknownImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return p.ImageURLs, nil
					}
					return nil, nil
				})
				if imgMedia, imgErr := m.cacheWeiboStillImage(ctx, workTask, workDir, prev, sess.ExistsUnprotected(), "image", prefix, page.ImageURLs, page.Width, page.Height, plan.Transport, refreshUnknownImg); imgErr != nil {
					if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
						return imgErr
					}
				} else if imgMedia != nil {
					imgMedia.FromOrigin = page.FromOrigin
					savedImg = imgMedia.Path
					mediaFiles = append(mediaFiles, *imgMedia)
				}
			}
			unkTag := firstNonEmptyStr(page.UnknownKind, pageKind, "unknown")
			reason := firstNonEmptyStr(page.UnknownReason, fmt.Sprintf("第 %02d 项包含暂不支持的媒体类型 (%s)", pageIdx, unkTag))
			missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: reason})
			notePages = append(notePages, library.NotePageRecord{
				Index:       pageIdx,
				Kind:        "unknown",
				MediaID:     cleanPageMediaID,
				FromOrigin:  page.FromOrigin,
				UnknownKind: unkTag,
				Image:       savedImg,
				Width:       page.Width,
				Height:      page.Height,
			})
		}
	}

	if err := sess.CheckProtectedPartialErrors(partialErrors, "新版部分媒体已失效，已保留本地原文件"); err != nil {
		return err
	}

	mediaFiles, notePages = sess.FinalizeNotePages(mediaFiles, notePages, nil)

	editHistory, ehErr := m.materializeWeiboEditHistory(ctx, sess, plan, notePages, &mediaFiles)
	if ehErr != nil {
		return ehErr
	}

	status := "complete"
	if len(missing) > 0 || len(partialErrors) > 0 {
		status = "partial"
	}

	meta := library.ItemMetadata{
		Version:     1,
		ID:          itemKind + ":" + rawID,
		Site:        string(site.Weibo),
		Kind:        itemKind,
		Status:      status,
		Title:       title,
		Desc:        desc,
		Text:        desc,
		DynamicType: dynType,
		TypeLabel:   typeLabel,
		URL:         canonicalURL,
		PubTs:       plan.PubTs,
		CachedAt:    prev.CachedAt,
		Author: library.ItemAuthor{
			Site: string(site.Weibo),
			UID:  plan.AuthorUID,
			Name: t.AuthorName,
			Face: t.AuthorFace,
		},
		Media:        mediaFiles,
		DouyinVideo:  preservedVideo,
		NotePages:    notePages,
		Missing:      missing,
		DirectCached: true,
		Via:          via,
		Origin:       originMeta,
		Card:         cardMeta,
		Links:        buildWeiboItemLinks(plan.Links, prev.Links),
		EditHistory:  editHistory,
	}
	stampCacheStandardAndAssets(&meta, plan.EditTs, plan.EditCount, buildMergedAssetIDsFromPages(plan, notePages))
	applyWeiboPostStandardAndNoWMState(&meta, plan, prev, sess.Exists() && !sess.IsConflict() && !sess.ForceOverwrite(), anyNoWMDeferred)
	if err := sess.Commit(meta); err != nil {
		return err
	}
	if status == "partial" {
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(missing)
	}
	return nil
}

func (m *Manager) cacheWeiboStillImage(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relStem string,
	urls []string,
	width, height int,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, error) {
	return m.cacheWeiboStillImageOpts(ctx, t, itemDir, previous, exists, role, relStem, urls, width, height, false, transport, refreshURLs)
}

func (m *Manager) cacheWeiboStillImageOpts(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relStem string,
	urls []string,
	width, height int,
	isGIFSlot bool,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, error) {
	inSwapStage := isSwapStageDir(itemDir)
	siteID := transport.Site
	if siteID == "" {
		siteID = site.Weibo
	}
	firstURL := ""
	if len(urls) > 0 {
		firstURL = urls[0]
	}
	var quarantined *quarantinedImageSlot
	committed := false
	defer func() {
		if quarantined != nil && !committed {
			quarantined.Restore()
		}
	}()
	if !inSwapStage {
		kept, suspected, ok := m.findExistingValidImageSlotWithSuspected(t, itemDir, previous, exists, role, relStem, firstURL, width, height, isGIFSlot)
		if ok {
			m.setFileProgress(t, role, kept.Path, "completed", kept.Bytes, kept.Bytes, 0)
			return kept, nil
		}
		if suspected != nil {
			q, qErr := quarantineSuspectedPlaceholderFile(itemDir, suspected)
			if qErr != nil {
				return nil, qErr
			}
			quarantined = q
		}
	}

	tempRel := relStem + imgSuffix
	if !inSwapStage {
		m.adoptLegacyStaging(t, itemDir, relStem, ".imgtmp", imgSuffix)
	}
	tempFull, err := library.ResolveItemPath(itemDir, tempRel)
	if err != nil {
		return nil, err
	}
	if err := m.claimTaskFile(t, itemDir, tempRel, tempFull); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(tempFull), 0o700); err != nil {
		return nil, err
	}

	spec := m.transportRangeSpec(transport, role, false)
	tried := make(map[string]bool)
	fallbackURLPool := appendWeiboFallbackCandidates(nil, urls)
	sawPlaceholder := false
	var lastErr error
	var blockedErr error

	tryCandidates := func(cands []string, allowAlreadyTriedExact bool) (int64, string, string, string, bool, error) {
		for _, cand := range cands {
			cand = strings.TrimSpace(cand)
			if cand == "" {
				continue
			}
			if !allowAlreadyTriedExact && tried[cand] {
				continue
			}
			tried[cand] = true
			// Clear any stale temp file before trying the next candidate URL.
			_ = os.Remove(tempFull)
			_ = os.Remove(tempFull + ".part")
			m.resetFileProgress(t, tempRel)

			n, sha, ct, dlErr := m.downloadRange(ctx, spec, []string{cand}, tempFull, t)
			if dlErr != nil {
				if ctx.Err() != nil {
					return 0, "", "", "", false, ctx.Err()
				}
				_ = os.Remove(tempFull)
				if isSiteStopError(dlErr) || isStorageError(dlErr) {
					return 0, "", "", "", false, dlErr
				}
				if blockedErr == nil && (site.IsKind(dlErr, site.ErrKindBlocked) || isRedirectBlockedUnavailable(dlErr)) {
					blockedErr = dlErr
				}
				lastErr = dlErr
				continue
			}
			if site.LooksLikeExpiredPlaceholderImageFileForSite(siteID, tempFull, cand, width, height, isGIFSlot) {
				_ = os.Remove(tempFull)
				m.resetFileProgress(t, tempRel)
				sawPlaceholder = true
				lastErr = &weiboPlaceholderGIFError{}
				continue
			}
			ext, sErr := sniffImageExtension(tempFull, ct)
			if sErr != nil {
				_ = os.Remove(tempFull)
				m.resetFileProgress(t, tempRel)
				lastErr = &site.Error{Site: transport.Site, Kind: site.ErrKindSchemaChanged, Message: sErr.Error()}
				continue
			}
			if isWeiboOSLargeURL(cand) {
				if vErr := validateWeiboOSLargeImageFile(tempFull, ext); vErr != nil {
					_ = os.Remove(tempFull)
					m.resetFileProgress(t, tempRel)
					lastErr = &site.Error{Site: transport.Site, Kind: site.ErrKindSchemaChanged, Message: vErr.Error()}
					continue
				}
			}
			return n, sha, ext, cand, true, nil
		}
		return 0, "", "", "", false, nil
	}

	initialCands := expandWeiboImageCandidates(urls)
	n, sha, ext, usedURL, ok, fatalErr := tryCandidates(initialCands, false)
	if fatalErr != nil {
		if ctx.Err() == nil && !fileOrPartExists(tempFull) {
			m.removeTempTaskProgress(t, tempRel)
		}
		return nil, fatalErr
	}
	if !ok && refreshURLs != nil && (sawPlaceholder || lastErr == nil || site.IsKind(lastErr, site.ErrKindForbidden) || site.IsKind(lastErr, site.ErrKindUnavailable)) {
		freshURLs, rErr := refreshURLs()
		if rErr != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if isSiteStopError(rErr) || isStorageError(rErr) {
				if !fileOrPartExists(tempFull) {
					m.removeTempTaskProgress(t, tempRel)
				}
				return nil, rErr
			}
		} else if len(freshURLs) > 0 {
			fallbackURLPool = appendWeiboFallbackCandidates(fallbackURLPool, freshURLs)
			// Try any exact refreshed URLs first, then newly derived fallbacks not yet attempted.
			n, sha, ext, usedURL, ok, fatalErr = tryCandidates(freshURLs, true)
			if fatalErr != nil {
				if ctx.Err() == nil && !fileOrPartExists(tempFull) {
					m.removeTempTaskProgress(t, tempRel)
				}
				return nil, fatalErr
			}
			if !ok {
				n, sha, ext, usedURL, ok, fatalErr = tryCandidates(expandWeiboImageCandidates(freshURLs), false)
				if fatalErr != nil {
					if ctx.Err() == nil && !fileOrPartExists(tempFull) {
						m.removeTempTaskProgress(t, tempRel)
					}
					return nil, fatalErr
				}
			}
		}
	}
	if !ok && role != "edit_image" && site.ShouldAttemptImageCDNFallback(lastErr, sawPlaceholder) {
		fallbackCands := preparePublicImageCDNFallbackCandidates(fallbackURLPool, transport.AllowLocalhost)
		if fbN, fbSHA, fbExt, fbOK := m.tryPublicImageCDNFallbackToFile(ctx, siteID, fallbackCands, width, height, isGIFSlot, tempFull, transport.AllowLocalhost, transport.UserAgent); fbOK {
			n, sha, ext, ok = fbN, fbSHA, fbExt, true
			if len(fallbackCands) > 0 {
				usedURL = fallbackCands[0]
			}
		}
	}
	if !ok {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			_ = os.Remove(tempFull + ".part")
			m.removeTempTaskProgress(t, tempRel)
		}
		if sawPlaceholder {
			return nil, &weiboPlaceholderGIFError{}
		}
		if blockedErr != nil {
			return nil, blockedErr
		}
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "图片下载地址列表为空"}
	}

	finalRel := relStem + ext
	writeFinalRel := finalRel
	if inSwapStage {
		writeFinalRel = stagedRelPath(finalRel)
	}
	finalFull, err := library.ResolveItemPath(itemDir, writeFinalRel)
	if err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			m.removeTempTaskProgress(t, tempRel)
		}
		return nil, err
	}
	if err := m.claimTaskFile(t, itemDir, writeFinalRel, finalFull); err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			m.removeTempTaskProgress(t, tempRel)
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.Rename(tempFull, finalFull); err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			m.removeTempTaskProgress(t, tempRel)
		}
		return nil, err
	}
	committed = true
	if quarantined != nil {
		quarantined.CommitReplaced()
	}
	if dw, dh, dOK := DecodeImageDimensions(finalFull); dOK {
		// Always persist actual decoded on-disk pixels so inflated API dimensions
		// never mask a degraded preview (WB-1) or video cover dimensions (WB-3).
		width = dw
		height = dh
	}
	m.removeTempTaskProgress(t, tempRel)
	m.setFileProgress(t, role, finalRel, "completed", n, n, 0)
	return &library.MediaFile{
		Role:   role,
		Path:   finalRel,
		Bytes:  n,
		SHA256: sha,
		Source: sanitizeStoredURL(usedURL),
		Width:  width,
		Height: height,
		GIF:    isGIFSlot || strings.EqualFold(ext, ".gif"),
	}, nil
}

// appendWeiboFallbackCandidates collects canonical origin URLs (and at most
// same-host /large/ tier upgrades for non-/large/ unsigned Weibo photo CDN URLs)
// without expanding mirror hosts (wx/ww/ws/wt[1-4].sinaimg.cn), so public CDN
// fallback queries each distinct image path once instead of multiplying by 4 mirrors.
func appendWeiboFallbackCandidates(dst []string, urls []string) []string {
	knownTiers := []string{"/oslarge/", "/large/", "/mw2000/", "/orj1080/", "/orj960/", "/bmiddle/", "/mw690/", "/mw1024/", "/orj360/", "/orj480/"}
	for _, raw := range urls {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" {
			dst = append(dst, trimmed)
		}
	}
	for _, raw := range urls {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
			continue
		}
		if strings.TrimSpace(u.RawQuery) != "" || u.ForceQuery || hasWeiboSignedQueryMarker(raw) {
			continue
		}
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if !isRewritableWeiboSinaimgPhotoHost(host) {
			continue
		}
		if port := u.Port(); port != "" && port != "443" {
			continue
		}
		for _, tier := range knownTiers {
			if strings.HasPrefix(u.Path, tier) {
				if tier != "/large/" {
					cp := *u
					cp.Path = "/large/" + strings.TrimPrefix(u.Path, tier)
					dst = append(dst, cp.String())
				}
				break
			}
		}
	}
	return dst
}

// expandWeiboImageCandidates preserves the caller's ordered URLs first and appends
// deduplicated same-family edge hosts (wx/ww/ws/wt[1-4].sinaimg.cn) and /large/
// size-tier upgrades ONLY for unsigned URLs on explicit Weibo photo CDN hosts, so
// non-photo sinaimg.cn hosts (e.g. Sina Blog s1..s16.sinaimg.cn, portal hosts
// n/k/p/r*.sinaimg.cn, zzx.sinaimg.cn, *.us.sinaimg.cn, avatar hosts) and signed
// URLs are never path- or host-rewritten.
func expandWeiboImageCandidates(urls []string) []string {
	var out []string
	seen := make(map[string]bool, len(urls)*4)
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	for _, raw := range urls {
		add(raw)
	}
	// Only upgrade to the original-size /large/ tier; never downgrade to
	// recompressed /mw2000/, /orj1080/, /orj960/ or /bmiddle/ copies (originals only,
	// user request 2026-11-24).
	knownTiers := []string{"/oslarge/", "/large/", "/mw2000/", "/orj1080/", "/orj960/", "/bmiddle/", "/mw690/", "/mw1024/", "/orj360/", "/orj480/"}
	for _, raw := range urls {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Host == "" {
			continue
		}
		if strings.TrimSpace(u.RawQuery) != "" || u.ForceQuery || hasWeiboSignedQueryMarker(raw) {
			// Never rewrite path segments or CDN hosts on query-signed/parameterized
			// sinaimg URLs (e.g. KID/Expires/ssig), because Sina's HMAC signature
			// binds the original path and rewriting causes guaranteed HTTP 403.
			continue
		}
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if !isRewritableWeiboSinaimgPhotoHost(host) {
			continue
		}
		if port := u.Port(); port != "" && port != "443" {
			continue
		}
		prefix := host[:2]
		for d := byte('1'); d <= '4'; d++ {
			h := prefix + string(d) + ".sinaimg.cn"
			if h == host {
				continue
			}
			cp := *u
			cp.Host = h
			add(cp.String())
		}
		for _, tier := range knownTiers {
			if strings.HasPrefix(u.Path, tier) {
				if tier != "/large/" {
					cp := *u
					cp.Path = "/large/" + strings.TrimPrefix(u.Path, tier)
					add(cp.String())
				}
				break
			}
		}
	}
	return out
}

func hasWeiboSignedQueryMarker(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return false
	}
	for _, marker := range []string{
		"ssig=", "expires=", "kid=",
		"ssig%3d", "expires%3d", "kid%3d",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// isRewritableWeiboSinaimgPhotoHost reports whether host is an explicit Weibo photo
// CDN host (wx[1-4], ww[1-4], ws[1-4], wt[1-4] under .sinaimg.cn). Non-photo
// sinaimg.cn subdomains (Sina Blog s1..s16, portal n/k/p/r*, zzx, *.us, avatar
// tva*/tvax*/eva*) return false and must never be path- or host-rewritten.
func isRewritableWeiboSinaimgPhotoHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	const suffix = ".sinaimg.cn"
	if !strings.HasSuffix(h, suffix) {
		return false
	}
	sub := strings.TrimSuffix(h, suffix)
	if len(sub) != 3 || sub[0] != 'w' {
		return false
	}
	switch sub[1] {
	case 'x', 'w', 's', 't':
	default:
		return false
	}
	return sub[2] >= '1' && sub[2] <= '4'
}

func isWeiboOSLargeURL(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !site.MatchDomainSuffix(strings.ToLower(u.Hostname()), []string{"sinaimg.cn"}) {
		return false
	}
	segs := site.SplitCleanPath(u.Path)
	return len(segs) >= 2 && strings.EqualFold(segs[0], "oslarge")
}

func hasWeiboGIFCandidateURL(urls []string) bool {
	for _, raw := range urls {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err == nil && strings.HasSuffix(strings.ToLower(strings.TrimSpace(u.Path)), ".gif") {
			return true
		}
	}
	return false
}

func weiboImageSourceLooksCompressed(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if !site.MatchDomainSuffix(host, []string{"sinaimg.cn"}) && !site.IsLoopbackHost(host) {
		return false
	}
	segs := site.SplitCleanPath(u.Path)
	if len(segs) < 2 {
		return false
	}
	seg := strings.ToLower(segs[0])
	if strings.HasPrefix(seg, "crop.") {
		return true
	}
	switch seg {
	case "thumbnail", "thumb150", "thumb180", "thumb300",
		"wap180", "wap360", "wap720",
		"bmiddle", "orj360", "orj480", "orj960", "orj1080",
		"mw600", "mw690", "mw1024",
		"small", "square":
		return true
	default:
		return false
	}
}

func weiboSamePrimaryImageURL(localSource string, candidateURLs []string) bool {
	ls := sanitizeStoredURL(localSource)
	if ls == "" || len(candidateURLs) == 0 {
		return false
	}
	cs := sanitizeStoredURL(candidateURLs[0])
	return cs != "" && ls == cs
}

func weiboImageSlotShouldAttemptUpgrade(
	previous library.ItemMetadata,
	prevMF library.MediaFile,
	localRel string,
	pageW, pageH int,
	candidateURLs []string,
	plannedW, plannedH int,
	isCardCover bool,
) bool {
	return weiboImageSlotShouldAttemptUpgradeOpts(previous, prevMF, localRel, pageW, pageH, 0, 0, "", "", 0, candidateURLs, plannedW, plannedH, isCardCover, true, time.Now().UTC())
}

func weiboImageSlotShouldAttemptUpgradeOpts(
	previous library.ItemMetadata,
	prevMF library.MediaFile,
	localRel string,
	pageW, pageH int,
	checkedW, checkedH int,
	checkedReason, checkedAt string,
	checkedRetryCount int,
	candidateURLs []string,
	plannedW, plannedH int,
	isCardCover bool,
	respectChecked bool,
	now time.Time,
) bool {
	manifestW := firstPositiveInt(prevMF.Width, pageW)
	manifestH := firstPositiveInt(prevMF.Height, pageH)
	localFull, _ := library.ResolveItemPath(previous.ItemDir, localRel)
	diskW, diskH, diskDecoded := DecodeImageDimensions(localFull)

	diskSmallerThanPlanned := false
	if plannedW > 0 && plannedH > 0 {
		ceilingBlocks := checkedW > 0 && checkedH > 0 &&
			int64(checkedW)*int64(checkedH) >= int64(plannedW)*int64(plannedH) &&
			(strings.EqualFold(strings.TrimSpace(checkedReason), library.WeiboCheckedReasonVerifiedCeiling) ||
				(respectChecked && !library.WeiboCheckedShouldRetry(checkedReason, checkedAt, checkedRetryCount, now)))
		if !weiboImageSourceLooksCompressed(prevMF.Source) && ceilingBlocks {
			return false
		}
		if diskDecoded && int64(diskW)*int64(diskH) < int64(plannedW)*int64(plannedH) {
			diskSmallerThanPlanned = true
		}
	}
	if !diskSmallerThanPlanned && weiboSamePrimaryImageURL(prevMF.Source, candidateURLs) {
		return false
	}
	upgradeCand := func(_, src string) bool { return weiboImageSourceLooksCompressed(src) }
	if isCardCover {
		upgradeCand = weiboCoverUpgradeCandidateForLocal(previous.ItemDir, 0, 0)
	}
	return ShouldUpgradeLocalImageSlot(
		localFull, localRel, prevMF.Source, manifestW, manifestH, candidateURLs, plannedW, plannedH,
		ImageSlotUpgradeOptions{
			LocalCacheStandardVersion:  previous.CacheStandardVersion,
			TargetCacheStandardVersion: library.WeiboCacheStandardVersion,
			UpgradeCandidate:           upgradeCand,
		},
	)
}

func resolveWeiboCheckedImageState(
	fetchedFresh, fetchFailed, canReuseLocal bool,
	prevCheckedW, prevCheckedH int,
	prevReason, prevAt string,
	prevRetryCount int,
	actualW, actualH int,
	plannedW, plannedH int,
	now time.Time,
) (int, int, string, string, int) {
	nowStr := now.UTC().Format(time.RFC3339)
	if fetchedFresh {
		if fetchFailed {
			if actualW > 0 && actualH > 0 && plannedW > 0 && plannedH > 0 &&
				int64(actualW)*int64(actualH) < int64(plannedW)*int64(plannedH) {
				cw, ch := plannedW, plannedH
				raised := int64(plannedW)*int64(plannedH) > int64(prevCheckedW)*int64(prevCheckedH)
				if int64(prevCheckedW)*int64(prevCheckedH) > int64(plannedW)*int64(plannedH) {
					cw, ch = prevCheckedW, prevCheckedH
				}
				if strings.EqualFold(strings.TrimSpace(prevReason), library.WeiboCheckedReasonVerifiedCeiling) && !raised {
					return cw, ch, library.WeiboCheckedReasonVerifiedCeiling, prevAt, 0
				}
				return cw, ch, library.WeiboCheckedReasonFetchFailed, nowStr, prevRetryCount + 1
			}
			if canReuseLocal && prevCheckedW > 0 && prevCheckedH > 0 {
				if actualW > 0 && actualH > 0 && int64(actualW)*int64(actualH) >= int64(prevCheckedW)*int64(prevCheckedH) {
					return 0, 0, "", "", 0
				}
				if strings.EqualFold(strings.TrimSpace(prevReason), library.WeiboCheckedReasonVerifiedCeiling) {
					return prevCheckedW, prevCheckedH, library.WeiboCheckedReasonVerifiedCeiling, prevAt, 0
				}
				return prevCheckedW, prevCheckedH, library.WeiboCheckedReasonFetchFailed, nowStr, prevRetryCount + 1
			}
			return 0, 0, "", "", 0
		}
		if actualW > 0 && actualH > 0 && plannedW > 0 && plannedH > 0 &&
			int64(actualW)*int64(actualH) < int64(plannedW)*int64(plannedH) {
			cw, ch := plannedW, plannedH
			if int64(prevCheckedW)*int64(prevCheckedH) > int64(plannedW)*int64(plannedH) {
				cw, ch = prevCheckedW, prevCheckedH
			}
			return cw, ch, library.WeiboCheckedReasonVerifiedCeiling, nowStr, 0
		}
		return 0, 0, "", "", 0
	}
	if canReuseLocal && prevCheckedW > 0 && prevCheckedH > 0 {
		if actualW > 0 && actualH > 0 && int64(actualW)*int64(actualH) >= int64(prevCheckedW)*int64(prevCheckedH) {
			return 0, 0, "", "", 0
		}
		return prevCheckedW, prevCheckedH, prevReason, prevAt, prevRetryCount
	}
	return 0, 0, "", "", 0
}

func weiboCoverUpgradeCandidate(_, localSource string) bool {
	if strings.TrimSpace(localSource) == "" {
		return true
	}
	return weiboImageSourceLooksCompressed(localSource)
}

func weiboCoverUpgradeCandidateForLocal(itemDir string, videoW, videoH int) func(localRel, localSource string) bool {
	videoShort := minPositiveInt(videoW, videoH)
	return func(localRel, localSource string) bool {
		if weiboCoverUpgradeCandidate(localRel, localSource) {
			return true
		}
		if strings.TrimSpace(itemDir) == "" || strings.TrimSpace(localRel) == "" {
			return false
		}
		full, err := library.ResolveItemPath(itemDir, localRel)
		if err != nil {
			return false
		}
		dw, dh, ok := DecodeImageDimensions(full)
		if !ok {
			return true
		}
		coverShort := minPositiveInt(dw, dh)
		if coverShort <= 480 {
			return true
		}
		if videoShort > 0 && coverShort < videoShort {
			return true
		}
		return false
	}
}

func minPositiveInt(a, b int) int {
	if a <= 0 {
		return b
	}
	if b <= 0 || a < b {
		return a
	}
	return b
}

func resolveStageOrItemPath(workDir, rel string) (string, error) {
	if isSwapStageDir(workDir) {
		return stagedFullPath(workDir, rel)
	}
	return library.ResolveItemPath(workDir, rel)
}

func (m *Manager) verifyOrFallbackWeiboUpgradedImage(
	previous library.ItemMetadata,
	prevMF library.MediaFile,
	destPrefix string,
	role string,
	workDir string,
	newMedia *library.MediaFile,
	candidateURLs []string,
	expectedW, expectedH int,
	isGIFSlot bool,
) *library.MediaFile {
	if newMedia == nil {
		return nil
	}
	localFull, lErr := library.ResolveItemPath(previous.ItemDir, prevMF.Path)
	newFull, nErr := resolveStageOrItemPath(workDir, newMedia.Path)
	candURL := ""
	if len(candidateURLs) > 0 {
		candURL = candidateURLs[0]
	}
	if lErr == nil && nErr == nil {
		if _, _, _, nw, nh, ok := VerifyUpgradedImageNotDowngradedForSite(site.Weibo, localFull, prevMF.Width, prevMF.Height, newFull, candURL, expectedW, expectedH, isGIFSlot); ok {
			if nw > 0 && nh > 0 {
				newMedia.Width = nw
				newMedia.Height = nh
			}
			return newMedia
		}
		// Replacement failed non-downgrade verification: discard staged replacement and keep local V1.
		_ = os.Remove(newFull)
		if copied, cErr := copyLocalMediaToStageAs(previous, prevMF.Path, destPrefix, role, workDir); cErr == nil && copied != nil {
			return copied
		}
	}
	return newMedia
}

// validateWeiboOSLargeImageFile enforces strict binary magic-byte and image-header validation
// on /oslarge/ responses so corrupt or fake-image payloads are rejected instead of being saved
// as broken files.
func validateWeiboOSLargeImageFile(filePath, ext string) error {
	_, _, err := validateWeiboOSLargeImageFileWithSize(filePath, ext)
	return err
}

func validateWeiboOSLargeImageFileWithSize(filePath, ext string) (int, int, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	var head [64]byte
	n, _ := f.Read(head[:])
	magicExt, ok := site.SniffImageMagicBytes(head[:n])
	if !ok {
		return 0, 0, site.ErrUnsupportedImageHeader
	}
	if magicExt == ".avif" || magicExt == ".heic" {
		return 0, 0, nil
	}
	if _, err := f.Seek(0, 0); err != nil {
		return 0, 0, err
	}
	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, errors.New("去水印伴侣图头部损坏或无法解码")
	}
	_ = ext
	return cfg.Width, cfg.Height, nil
}

// cacheWeiboWatermarkFreeCompanion saves the optional /oslarge/ watermark-free companion image
// (images/NN_nowm.<ext>, role "image_nowm") alongside the official original primary image (DEC-078).
// Reuse of verified local companions, SHA-256 deduplication against the primary image, and silent
// skip on non-fatal /oslarge/ errors ensure primary caching is never degraded or turned yellow.
func (m *Manager) cacheWeiboWatermarkFreeCompanion(
	ctx context.Context,
	sess *workSwapSession,
	canReuseLocal bool,
	reusableLP library.NotePageRecord,
	pageIdx int,
	page PlannedNotePage,
	primaryMedia *library.MediaFile,
	transport site.MediaTransportSpec,
) (*library.MediaFile, bool, error) {
	if primaryMedia == nil {
		return nil, false, nil
	}
	workTask := sess.WorkTask()
	workDir := sess.WorkDir()
	previous := sess.Previous()
	inPlaceExists := sess.ExistsUnprotected()
	hasProtectedLocal := sess.HasProtectedLocal()
	isConflict := sess.IsConflict()
	forceOverwrite := sess.ForceOverwrite()
	nowmStem := fmt.Sprintf("images/%02d_nowm", pageIdx)
	findPrevNoWMRel := func() string {
		if strings.TrimSpace(reusableLP.NoWatermark) != "" && mediaIsValid(previous, reusableLP.NoWatermark) {
			return reusableLP.NoWatermark
		}
		var prevNoWMStem string
		if imgRel := strings.TrimSpace(filepath.ToSlash(reusableLP.Image)); imgRel != "" {
			if stem := trimKnownImageExt(imgRel); stem != "" {
				prevNoWMStem = stem + "_nowm"
			}
		} else if !isConflict {
			prevNoWMStem = nowmStem
		}
		if prevNoWMStem == "" {
			return ""
		}
		for _, mf := range previous.Media {
			if mf.Role == "image_nowm" && strings.HasPrefix(filepath.ToSlash(mf.Path), prevNoWMStem+".") && mediaIsValid(previous, mf.Path) {
				return mf.Path
			}
		}
		return ""
	}
	tryCopyPrevNoWM := func() *library.MediaFile {
		srcRel := findPrevNoWMRel()
		if srcRel == "" {
			return nil
		}
		if strings.EqualFold(filepath.Ext(srcRel), ".gif") {
			if full, rErr := library.ResolveItemPath(previous.ItemDir, srcRel); rErr == nil {
				if looksLikeWeiboPlaceholderGIF(full, page.WatermarkFreeURL, 0, 0) {
					return nil
				}
			}
		}
		copied, err := copyLocalMediaToStageAs(previous, srcRel, nowmStem, "image_nowm", workDir)
		if err != nil || copied == nil {
			return nil
		}
		if primaryMedia.SHA256 != "" && strings.EqualFold(copied.SHA256, primaryMedia.SHA256) {
			if stFull, sErr := stagedFullPath(workDir, copied.Path); sErr == nil {
				_ = os.Remove(stFull)
			}
			return nil
		}
		copied.FromOrigin = page.FromOrigin
		m.setFileProgress(workTask, "image_nowm", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
		return copied
	}

	inSwapStage := isSwapStageDir(workDir)
	var quarantined *quarantinedImageSlot
	committed := false
	defer func() {
		if quarantined != nil && !committed {
			quarantined.Restore()
		}
	}()
	if !forceOverwrite && hasProtectedLocal && canReuseLocal {
		if reused := tryCopyPrevNoWM(); reused != nil {
			return reused, false, nil
		}
	} else if !forceOverwrite && !inSwapStage {
		kept, suspected, ok := m.findExistingValidImageSlotWithSuspected(workTask, workDir, previous, inPlaceExists, "image_nowm", nowmStem, page.WatermarkFreeURL, 0, 0, false)
		if ok {
			if primaryMedia.SHA256 == "" || !strings.EqualFold(kept.SHA256, primaryMedia.SHA256) {
				m.setFileProgress(workTask, "image_nowm", kept.Path, "completed", kept.Bytes, kept.Bytes, 0)
				kept.FromOrigin = page.FromOrigin
				return kept, false, nil
			}
		} else if suspected != nil {
			q, qErr := quarantineSuspectedPlaceholderFile(workDir, suspected)
			if qErr != nil {
				return nil, false, qErr
			}
			quarantined = q
		}
	}

	cand := strings.TrimSpace(page.WatermarkFreeURL)
	if cand == "" {
		return nil, false, nil
	}

	tempRel := nowmStem + imgSuffix
	tempFull, err := library.ResolveItemPath(workDir, tempRel)
	if err != nil {
		return nil, false, err
	}
	if err := m.claimTaskFile(workTask, workDir, tempRel, tempFull); err != nil {
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(filepath.Dir(tempFull), 0o700); err != nil {
		return nil, false, err
	}
	_ = os.Remove(tempFull)
	_ = os.Remove(tempFull + ".part")
	m.resetFileProgress(workTask, tempRel)

	discardTemp := func() {
		_ = os.Remove(tempFull)
		_ = os.Remove(tempFull + ".part")
		m.removeTempTaskProgress(workTask, tempRel)
	}
	fallbackPrevOrSkip := func(deferred bool) (*library.MediaFile, bool, error) {
		if !forceOverwrite && hasProtectedLocal && canReuseLocal {
			if reused := tryCopyPrevNoWM(); reused != nil {
				return reused, false, nil
			}
		}
		return nil, deferred, nil
	}

	spec := m.transportRangeSpec(transport, "image_nowm", false)
	n, sha, ct, dlErr := m.downloadRange(ctx, spec, []string{cand}, tempFull, workTask)
	if dlErr != nil {
		if ctx.Err() != nil {
			return nil, false, ctx.Err()
		}
		discardTemp()
		if isStorageError(dlErr) || site.KindOf(dlErr) == site.ErrKindAuthRequired {
			return nil, false, dlErr
		}
		// Optional /oslarge/ companion CDN errors (including 418/429) skip only the
		// companion without failing the official primary image or tripping site backoff,
		// while marking deferred=true on retryable 418/429/network errors so the item
		// stays eligible for future historical backfill rather than being stamped v3 (DEC-089).
		deferred := isSiteStopError(dlErr) || site.KindOf(dlErr) == site.ErrKindNetwork
		return fallbackPrevOrSkip(deferred)
	}

	if site.LooksLikeExpiredPlaceholderImageFileForSite(site.Weibo, tempFull, cand, 0, 0, false) {
		discardTemp()
		return fallbackPrevOrSkip(false)
	}
	ext, sErr := sniffImageExtension(tempFull, ct)
	if sErr != nil {
		discardTemp()
		return fallbackPrevOrSkip(false)
	}
	w, h, vErr := validateWeiboOSLargeImageFileWithSize(tempFull, ext)
	if vErr != nil {
		discardTemp()
		return fallbackPrevOrSkip(false)
	}
	// Deduplicate when /oslarge/ bytes are identical to the official original primary image.
	if primaryMedia.SHA256 != "" && strings.EqualFold(sha, primaryMedia.SHA256) {
		discardTemp()
		return nil, false, nil
	}

	finalRel := nowmStem + ext
	writeFinalRel := finalRel
	if inSwapStage {
		writeFinalRel = stagedRelPath(finalRel)
	}
	finalFull, err := library.ResolveItemPath(workDir, writeFinalRel)
	if err != nil {
		if ctx.Err() == nil {
			discardTemp()
		}
		return nil, false, err
	}
	if err := m.claimTaskFile(workTask, workDir, writeFinalRel, finalFull); err != nil {
		if ctx.Err() == nil {
			discardTemp()
		}
		return nil, false, err
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	if err := os.Rename(tempFull, finalFull); err != nil {
		if ctx.Err() == nil {
			discardTemp()
		}
		return nil, false, err
	}
	committed = true
	if quarantined != nil {
		quarantined.CommitReplaced()
	}
	m.removeTempTaskProgress(workTask, tempRel)
	m.setFileProgress(workTask, "image_nowm", finalRel, "completed", n, n, 0)
	return &library.MediaFile{
		Role:       "image_nowm",
		Path:       finalRel,
		FromOrigin: page.FromOrigin,
		Bytes:      n,
		SHA256:     sha,
		Width:      w,
		Height:     h,
	}, false, nil
}

// materializeWeiboEditHistory persists planned historical revisions into
// library.ItemEditRevision entries and best-effort caches unique historical
// public images under images/edit_vNN_MM.<ext> (role: "edit_image", DEC-094).
// Any image download error other than context cancellation or storage failure
// is gracefully skipped so historical media never blocks or degrades the main post.
func (m *Manager) materializeWeiboEditHistory(
	ctx context.Context,
	sess *workSwapSession,
	plan WorkDownloadPlan,
	currentNotePages []library.NotePageRecord,
	mediaFiles *[]library.MediaFile,
) ([]library.ItemEditRevision, error) {
	workTask := sess.WorkTask()
	workDir := sess.WorkDir()
	previous := sess.Previous()
	inPlaceExists := sess.ExistsUnprotected()
	hasProtectedLocal := sess.HasProtectedLocal()
	forceOverwrite := sess.ForceOverwrite()
	hasMediaPath := func(rel string) bool {
		key := strings.ToLower(strings.TrimSpace(filepath.ToSlash(rel)))
		if key == "" || mediaFiles == nil {
			return false
		}
		for _, mf := range *mediaFiles {
			if strings.ToLower(strings.TrimSpace(filepath.ToSlash(mf.Path))) == key {
				return true
			}
		}
		return false
	}
	appendUniqueMedia := func(mf library.MediaFile) {
		if mediaFiles == nil || strings.TrimSpace(mf.Path) == "" {
			return
		}
		if hasMediaPath(mf.Path) {
			return
		}
		*mediaFiles = append(*mediaFiles, mf)
	}

	// If remote edit history was not provided (e.g. degraded/offline/unavailable),
	// preserve previously cached EditHistory and any valid local edit_image files
	// when not forcing overwrite.
	if len(plan.EditHistory) == 0 {
		if forceOverwrite || len(previous.EditHistory) == 0 {
			return nil, nil
		}
		for _, mf := range previous.Media {
			if mf.Role != "edit_image" || !mediaIsValid(previous, mf.Path) {
				continue
			}
			if hasProtectedLocal {
				stem := trimKnownImageExt(filepath.ToSlash(mf.Path))
				if stem == "" {
					stem = strings.TrimSuffix(filepath.ToSlash(mf.Path), filepath.Ext(mf.Path))
				}
				if copied, err := copyLocalMediaToStageAs(previous, mf.Path, stem, "edit_image", workDir); err == nil && copied != nil {
					appendUniqueMedia(*copied)
				}
			} else {
				appendUniqueMedia(mf)
			}
		}
		out := make([]library.ItemEditRevision, 0, len(previous.EditHistory))
		for _, rev := range previous.EditHistory {
			cp := rev
			cp.Links = append([]library.ItemLink(nil), rev.Links...)
			var keptPaths []string
			for _, p := range rev.MediaPaths {
				if hasMediaPath(p) {
					keptPaths = append(keptPaths, p)
				}
			}
			cp.MediaPaths = keptPaths
			out = append(out, cp)
		}
		return library.SanitizeItemEditHistory(out), nil
	}

	// Map already-cached current post images by pic_id so historical revisions
	// referencing the same photo reuse the existing local file with zero extra traffic,
	// and seed failed pic_ids / canonical URLs from failed main-post image slots so
	// editHistory never retries already-failed images across revisions.
	currentByPicID := make(map[string]string, len(currentNotePages))
	for _, np := range currentNotePages {
		pid := library.SanitizeMediaToken(np.MediaID)
		if pid != "" && strings.TrimSpace(np.Image) != "" {
			currentByPicID[pid] = np.Image
		}
	}

	succeededByURL := make(map[string]bool)
	for _, pp := range plan.Pages {
		pid := library.SanitizeMediaToken(pp.MediaID)
		if pid != "" && currentByPicID[pid] != "" {
			for _, u := range pp.ImageURLs {
				if k := weiboCanonicalImageDedupKey(u); k != "" {
					succeededByURL[k] = true
				}
			}
		}
	}

	failedByPicID := make(map[string]bool)
	failedByURL := make(map[string]bool)
	for i, np := range currentNotePages {
		if strings.TrimSpace(np.Image) != "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(np.Kind)) {
		case "image", "motion", "live_photo", "gif":
		default:
			continue
		}
		pid := library.SanitizeMediaToken(np.MediaID)
		if pid != "" {
			if _, ok := currentByPicID[pid]; ok {
				continue
			}
			failedByPicID[pid] = true
			for _, pp := range plan.Pages {
				if library.SanitizeMediaToken(pp.MediaID) == pid {
					for _, u := range pp.ImageURLs {
						if k := weiboCanonicalImageDedupKey(u); k != "" && !succeededByURL[k] {
							failedByURL[k] = true
						}
					}
				}
			}
			continue
		}
		if pp, ok := findPlannedPage(plan.Pages, np.Index, i); ok && library.SanitizeMediaToken(pp.MediaID) == "" {
			for _, u := range pp.ImageURLs {
				if k := weiboCanonicalImageDedupKey(u); k != "" && !succeededByURL[k] {
					failedByURL[k] = true
				}
			}
		}
	}

	prevEditByStem := make(map[string]library.MediaFile)
	if !forceOverwrite {
		for _, mf := range previous.Media {
			if mf.Role != "edit_image" || !mediaIsValid(previous, mf.Path) {
				continue
			}
			norm := filepath.ToSlash(strings.TrimSpace(mf.Path))
			stem := trimKnownImageExt(norm)
			if stem == "" {
				stem = strings.TrimSuffix(norm, filepath.Ext(norm))
			}
			if stem != "" {
				prevEditByStem[strings.ToLower(stem)] = mf
			}
		}
	}

	downloadedByPicID := make(map[string]string)
	out := make([]library.ItemEditRevision, 0, len(plan.EditHistory))

	for revIdx, rev := range plan.EditHistory {
		ver := rev.Version
		if ver <= 0 {
			ver = len(plan.EditHistory) - revIdx
			if ver < 1 {
				ver = 1
			}
		}

		var mediaPaths []string
		seenRel := make(map[string]bool)
		addRel := func(rel string) {
			norm := filepath.ToSlash(strings.TrimSpace(rel))
			if norm == "" {
				return
			}
			key := strings.ToLower(norm)
			if seenRel[key] {
				return
			}
			seenRel[key] = true
			mediaPaths = append(mediaPaths, norm)
		}

		for imgIdx, img := range rev.Images {
			cleanPicID := library.SanitizeMediaToken(img.PicID)
			if cleanPicID != "" {
				if curRel, ok := currentByPicID[cleanPicID]; ok {
					addRel(curRel)
					continue
				}
				if cachedRel, ok := downloadedByPicID[cleanPicID]; ok {
					addRel(cachedRel)
					continue
				}
			}

			relStem := fmt.Sprintf("images/edit_v%02d_%02d", ver, imgIdx+1)
			var savedMedia *library.MediaFile
			if !forceOverwrite {
				if prevMF, ok := prevEditByStem[strings.ToLower(relStem)]; ok {
					if hasProtectedLocal {
						if copied, cErr := copyLocalMediaToStageAs(previous, prevMF.Path, relStem, "edit_image", workDir); cErr == nil && copied != nil {
							savedMedia = copied
						}
					} else {
						cp := prevMF
						savedMedia = &cp
					}
				}
			}

			if savedMedia == nil && len(img.ImageURLs) > 0 {
				if cleanPicID != "" && failedByPicID[cleanPicID] {
					continue
				}
				attemptURLs := make([]string, 0, len(img.ImageURLs))
				for _, rawU := range img.ImageURLs {
					u := strings.TrimSpace(rawU)
					if u == "" {
						continue
					}
					if k := weiboCanonicalImageDedupKey(u); k != "" && failedByURL[k] {
						continue
					}
					attemptURLs = append(attemptURLs, u)
				}
				if len(attemptURLs) == 0 {
					continue
				}
				isGIF := strings.EqualFold(strings.TrimSpace(img.Kind), "gif")
				dlMedia, dlErr := m.cacheWeiboStillImageOpts(ctx, workTask, workDir, previous, inPlaceExists, "edit_image", relStem, attemptURLs, img.Width, img.Height, isGIF, plan.Transport, nil)
				if dlErr != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					if isStorageError(dlErr) {
						return nil, dlErr
					}
					if cleanPicID != "" {
						failedByPicID[cleanPicID] = true
					}
					for _, u := range attemptURLs {
						if k := weiboCanonicalImageDedupKey(u); k != "" {
							failedByURL[k] = true
						}
					}
					// Gracefully skip expired/unavailable/rate-limited historical images
					// without degrading the main post to partial.
					continue
				}
				savedMedia = dlMedia
			}

			if savedMedia != nil && strings.TrimSpace(savedMedia.Path) != "" {
				savedMedia.Role = "edit_image"
				appendUniqueMedia(*savedMedia)
				addRel(savedMedia.Path)
				if cleanPicID != "" {
					downloadedByPicID[cleanPicID] = savedMedia.Path
				}
			}
		}

		out = append(out, library.ItemEditRevision{
			Version:    ver,
			EditTs:     rev.EditTs,
			Text:       strings.TrimSpace(rev.Text),
			Links:      buildWeiboItemLinks(rev.Links, nil),
			MediaPaths: mediaPaths,
		})
	}

	return library.SanitizeItemEditHistory(out), nil
}

// weiboPlanRanNoWMStandard reports whether this Weibo post plan includes at least
// one static (non-GIF, non-video) page whose /oslarge/ watermark-free companion
// URL was evaluated during this cache run (DEC-079).
func weiboPlanRanNoWMStandard(plan WorkDownloadPlan) bool {
	for _, p := range plan.Pages {
		k := strings.ToLower(strings.TrimSpace(p.Kind))
		if k == "gif" || k == "video" {
			continue
		}
		if strings.TrimSpace(p.WatermarkFreeURL) != "" {
			return true
		}
	}
	return false
}

// weiboQualifiesForStandardV4 reports whether a completed Weibo item qualifies
// for WeiboCacheStandardVersion (v6, DEC-096). Static-image NoWM evaluation is
// tracked independently via ItemMetadata.WeiboNoWMState, so removeWM == false
// never blocks CacheStandardVersion; only retryable /oslarge/ 418/429 deferrals
// hold back stamping on fresh/<v6 runs.
func weiboQualifiesForStandardV4(_ WorkDownloadPlan, anyNoWMDeferred bool) bool {
	return !anyNoWMDeferred
}

func applyWeiboPostStandardAndNoWMState(
	meta *library.ItemMetadata,
	plan WorkDownloadPlan,
	previous library.ItemMetadata,
	canCarryPrevNoWM bool,
	anyNoWMDeferred bool,
) {
	if meta == nil {
		return
	}
	hasLocalStatic := library.WeiboHasStaticImageSlots(*meta)
	isComplete := meta.Status == "complete" && len(meta.Missing) == 0
	ranNoWM := weiboPlanRanNoWMStandard(plan)
	missingSlots := library.WeiboStaticImageSlotsMissingNoWM(*meta)

	if anyNoWMDeferred {
		if hasLocalStatic || len(missingSlots) > 0 {
			meta.WeiboNoWMState = library.WeiboNoWMStatePending
		}
		if canCarryPrevNoWM && isComplete &&
			previous.CacheStandardVersion >= library.WeiboCacheStandardVersion {
			meta.CacheStandardVersion = library.WeiboCacheStandardVersion
		}
		return
	}

	if isComplete {
		meta.CacheStandardVersion = library.WeiboCacheStandardVersion
	}

	if !hasLocalStatic {
		// Zero static images on disk (pure text/video/GIF, or a partial stub where
		// every planned static image failed to download): never fabricate "checked".
		return
	}
	if ranNoWM {
		// Only mark "checked" when all non-permanently-unavailable planned static
		// pages were saved and evaluated; transient partial failures stay "" so they
		// never override another node's "pending" state during MergeItemMetadata.
		if isComplete || weiboAllNonDeadPlannedStaticPagesSaved(plan, *meta) {
			meta.WeiboNoWMState = library.WeiboNoWMStateChecked
		}
		return
	}
	if len(missingSlots) == 0 {
		// All static slots already have companions; only mark "checked" when all
		// non-permanently-unavailable planned static pages were saved so a transient
		// partial failure never suppresses later merges.
		if isComplete || weiboAllNonDeadPlannedStaticPagesSaved(plan, *meta) {
			meta.WeiboNoWMState = library.WeiboNoWMStateChecked
		}
		return
	}
	if canCarryPrevNoWM && (isComplete || weiboAllNonDeadPlannedStaticPagesSaved(plan, *meta)) &&
		weiboPrevEvaluatedAllMissingNoWMSlots(previous, missingSlots) {
		meta.WeiboNoWMState = library.WeiboNoWMStateChecked
		return
	}
	meta.WeiboNoWMState = library.WeiboNoWMStatePending
}

func weiboAllNonDeadPlannedStaticPagesSaved(plan WorkDownloadPlan, meta library.ItemMetadata) bool {
	if len(plan.Pages) == 0 {
		return true
	}
	savedByIdx := make(map[int]string, len(meta.NotePages))
	for i, pg := range meta.NotePages {
		idx := pg.Index
		if idx <= 0 {
			idx = i + 1
		}
		savedByIdx[idx] = strings.TrimSpace(pg.Image)
	}
	deadByItem := make(map[string]bool, len(meta.Missing))
	anyMissingByItem := make(map[string]bool, len(meta.Missing))
	for _, m := range meta.Missing {
		key := strings.ToLower(strings.TrimSpace(m.Item))
		if key == "" {
			continue
		}
		anyMissingByItem[key] = true
		if strings.Contains(m.Reason, WeiboImageUnavailableReason) {
			deadByItem[key] = true
		}
	}
	for i, p := range plan.Pages {
		k := strings.ToLower(strings.TrimSpace(p.Kind))
		if k == "gif" || k == "video" {
			continue
		}
		if len(p.ImageURLs) == 0 && strings.TrimSpace(p.WatermarkFreeURL) == "" {
			continue
		}
		idx := p.Index
		if idx <= 0 {
			idx = i + 1
		}
		slotKey := fmt.Sprintf("page_%02d", idx)
		if deadByItem[slotKey] {
			continue
		}
		if anyMissingByItem[slotKey] {
			return false
		}
		if savedByIdx[idx] != "" {
			continue
		}
		return false
	}
	return true
}

func weiboPrevEvaluatedAllMissingNoWMSlots(previous library.ItemMetadata, missingSlots []library.WeiboStaticImageSlot) bool {
	if !library.WeiboNoWMAlreadyEvaluated(previous) || len(missingSlots) == 0 {
		return false
	}
	prevPicIDs := make(map[string]bool)
	prevPaths := make(map[string]bool)
	if len(previous.NotePages) > 0 {
		for i, pg := range previous.NotePages {
			imgPath := strings.ToLower(strings.TrimSpace(pg.Image))
			if imgPath == "" || pg.GIF {
				continue
			}
			kind := strings.ToLower(strings.TrimSpace(pg.Kind))
			if kind == "video" || kind == "gif" || strings.HasSuffix(imgPath, ".gif") {
				continue
			}
			prevPaths[imgPath] = true
			pid := library.SanitizeMediaToken(pg.MediaID)
			if pid == "" && len(previous.AssetIDs) == len(previous.NotePages) {
				pid = library.SanitizeMediaToken(previous.AssetIDs[i])
			}
			if pid != "" {
				prevPicIDs[pid] = true
			}
		}
	} else {
		var imgMedias []library.MediaFile
		for _, mf := range previous.Media {
			if mf.Role == "image" && strings.TrimSpace(mf.Path) != "" && !mf.GIF && !strings.HasSuffix(strings.ToLower(mf.Path), ".gif") {
				imgMedias = append(imgMedias, mf)
			}
		}
		for i, mf := range imgMedias {
			prevPaths[strings.ToLower(strings.TrimSpace(mf.Path))] = true
			if len(previous.AssetIDs) == len(imgMedias) {
				if pid := library.SanitizeMediaToken(previous.AssetIDs[i]); pid != "" {
					prevPicIDs[pid] = true
				}
			}
		}
	}
	for _, slot := range missingSlots {
		if slot.PicID != "" && len(prevPicIDs) > 0 {
			if !prevPicIDs[slot.PicID] {
				return false
			}
			continue
		}
		if !prevPaths[strings.ToLower(strings.TrimSpace(slot.PrimaryPath))] {
			return false
		}
	}
	return true
}

func (m *Manager) cacheWeiboLivePhotoClip(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	relPath string,
	urls []string,
	expectedDuration int,
	fallbackW, fallbackH int,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, error) {
	// Reuse any existing valid motion clip (either .mp4 or legacy .mov) for this page.
	inSwapStage := isSwapStageDir(itemDir)
	if !inSwapStage && exists {
		stem := strings.TrimSuffix(relPath, filepath.Ext(relPath))
		for _, mf := range previous.Media {
			if mf.Role == "motion" && strings.HasPrefix(mf.Path, stem+".") && mediaIsValid(previous, mf.Path) {
				m.setFileProgress(t, "motion", mf.Path, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				return &cp, nil
			}
		}
	}
	return m.cacheWeiboSingleMP4(ctx, t, itemDir, previous, exists, "motion", relPath, urls, expectedDuration, fallbackW, fallbackH, transport, refreshURLs, true)
}

func firstPositiveInt64(vals ...int64) int64 {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func weiboDownloadedVideoIsDowngraded(
	local library.DouyinVideoInfo,
	newW, newH int,
	newDR string,
	newFPS int,
	newBitrate int64,
) bool {
	return weiboVideoSpecDowngrades(local, newW, newH, newFPS, newBitrate, "", "", newDR)
}

func applyWeiboVideoCheckedCeiling(
	dst *library.DouyinVideoInfo,
	planW, planH, planTier, planFPS int,
	planBitrate int64,
	planDR string,
	reason string,
	now time.Time,
) {
	if dst == nil {
		return
	}
	raised := false
	actualPixels := int64(dst.Width) * int64(dst.Height)
	planPixels := int64(planW) * int64(planH)
	if planPixels > actualPixels && planPixels > int64(dst.CheckedWidth)*int64(dst.CheckedHeight) {
		dst.CheckedWidth = planW
		dst.CheckedHeight = planH
		raised = true
	}
	actualTier := normalizedVideoResolutionTier(dst.Width, dst.Height, dst.QualityName, dst.Gear)
	if planTier > actualTier && planTier > dst.CheckedTier {
		dst.CheckedTier = planTier
		raised = true
	}
	if planFPS > dst.FPS && planFPS > dst.CheckedFPS {
		dst.CheckedFPS = planFPS
		raised = true
	}
	if planBitrate > dst.Bitrate && planBitrate > dst.CheckedBitrate {
		dst.CheckedBitrate = planBitrate
		raised = true
	}
	normDR := DetectVideoDynamicRange(planDR)
	if normDR != "" && VideoDynamicRangeRank(normDR) > VideoDynamicRangeRank(dst.DynamicRange, dst.Gear, dst.QualityName) &&
		VideoDynamicRangeRank(normDR) > VideoDynamicRangeRank(dst.CheckedDynamicRange) {
		dst.CheckedDynamicRange = normDR
		raised = true
	}
	if !library.DouyinVideoHasCheckedCeiling(dst) {
		dst.CheckedReason = ""
		dst.CheckedAt = ""
		dst.CheckedRetryCount = 0
		return
	}
	nowStr := now.UTC().Format(time.RFC3339)
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case library.WeiboCheckedReasonVerifiedCeiling:
		dst.CheckedReason = library.WeiboCheckedReasonVerifiedCeiling
		dst.CheckedAt = nowStr
		dst.CheckedRetryCount = 0
	case library.WeiboCheckedReasonFetchFailed:
		if strings.EqualFold(strings.TrimSpace(dst.CheckedReason), library.WeiboCheckedReasonVerifiedCeiling) && !raised {
			return
		}
		dst.CheckedReason = library.WeiboCheckedReasonFetchFailed
		dst.CheckedAt = nowStr
		dst.CheckedRetryCount++
	}
}

func buildWeiboVideoInfoFromProbe(
	mediaID, fileRel, gear, qualityName, planCodec, planDR string,
	planW, planH, planFPS int,
	planBitrate int64,
	availGears []string,
	summary MuxTrackSummary,
	mediaW, mediaH int,
	now time.Time,
) *library.DouyinVideoInfo {
	w := firstPositiveInt(summary.Width, mediaW, planW)
	h := firstPositiveInt(summary.Height, mediaH, planH)
	fps := firstPositiveInt(summary.FPS, planFPS)
	br := firstPositiveInt64(summary.Bitrate, planBitrate)
	codec := firstNonEmptyStr(summaryPrimaryVideoCodec(summary), planCodec)
	dr := firstNonEmptyStr(DetectVideoDynamicRange(planDR), DetectVideoDynamicRange(gear+" "+qualityName))
	info := &library.DouyinVideoInfo{
		MediaID:        library.SanitizeMediaToken(mediaID),
		File:           fileRel,
		Gear:           gear,
		QualityName:    qualityName,
		Codec:          codec,
		DynamicRange:   dr,
		Width:          w,
		Height:         h,
		FPS:            fps,
		Bitrate:        br,
		AvailableGears: append([]string(nil), availGears...),
	}
	if videoStreamSpecsNeedUpgrade(
		info.Width, info.Height, info.FPS, info.Bitrate, info.QualityName, info.Gear, info.DynamicRange,
		planW, planH, planFPS, planBitrate, qualityName, gear, dr,
		true,
	) {
		applyWeiboVideoCheckedCeiling(
			info,
			planW, planH,
			normalizedVideoResolutionTier(planW, planH, qualityName, gear),
			planFPS, planBitrate, dr,
			library.WeiboCheckedReasonVerifiedCeiling, now,
		)
	}
	return info
}

func syncWeiboVideoInfoFromDisk(itemDir string, dv *library.DouyinVideoInfo) {
	if dv == nil || strings.TrimSpace(itemDir) == "" {
		return
	}
	eff, _, probed := ProbeWeiboLocalVideoInfo(itemDir, *dv)
	if !probed {
		return
	}
	*dv = eff
}

func (m *Manager) cacheWeiboSingleMP4(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relPath string,
	urls []string,
	expectedDuration int,
	fallbackW, fallbackH int,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
	allowQuickTimeRepackage bool,
) (*library.MediaFile, error) {
	mf, _, err := m.cacheWeiboSingleMP4WithSummary(ctx, t, itemDir, previous, exists, role, relPath, urls, expectedDuration, fallbackW, fallbackH, transport, refreshURLs, allowQuickTimeRepackage)
	return mf, err
}

func (m *Manager) cacheWeiboSingleMP4WithSummary(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relPath string,
	urls []string,
	expectedDuration int,
	fallbackW, fallbackH int,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
	allowQuickTimeRepackage bool,
) (*library.MediaFile, MuxTrackSummary, error) {
	return m.cacheWeiboSingleMP4WithSummaryCore(ctx, t, itemDir, previous, exists, role, relPath, urls, expectedDuration, fallbackW, fallbackH, transport, refreshURLs, allowQuickTimeRepackage, false, SingleMP4Options{})
}

func (m *Manager) cacheWeiboSingleMP4WithSummaryCore(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relPath string,
	urls []string,
	expectedDuration int,
	fallbackW, fallbackH int,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
	allowQuickTimeRepackage bool,
	markInterrupted bool,
	mp4Opts SingleMP4Options,
) (*library.MediaFile, MuxTrackSummary, error) {
	inSwapStage := isSwapStageDir(itemDir)
	if !inSwapStage && exists && mediaIsValid(previous, relPath) {
		for _, mf := range previous.Media {
			if mf.Path == relPath {
				m.setFileProgress(t, role, relPath, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				var sum MuxTrackSummary
				if full, rErr := library.ResolveItemPath(previous.ItemDir, relPath); rErr == nil {
					if probed, pErr := InspectMP4StructureContext(ctx, full); pErr == nil {
						sum = probed
					}
				}
				return &cp, sum, nil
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
	m.setFileProgress(t, role, relPath, "downloading", 0, 0, 0)
	rawRel := writeRel + stageSuffix
	stagingPath := fullPath + stageSuffix
	if _, _, err := m.downloadWithTransportRefresh(ctx, transport, urls, stagingPath, role, t, refreshURLs); err != nil {
		if ctx.Err() == nil && !fileOrPartExists(stagingPath) {
			m.removeTempTaskProgress(t, rawRel)
		}
		if markInterrupted {
			m.markVideoDownloadInterrupted(ctx, t, role, relPath, err)
		} else {
			m.setFileError(t, role, relPath, classifyDownloadError(err))
		}
		return nil, MuxTrackSummary{}, err
	}
	var verifyDownloaded, verifyTotal int64
	if markInterrupted && t != nil {
		verifyDownloaded, verifyTotal = t.BytesDownloaded, t.TotalBytes
	}
	m.setFileProgress(t, role, relPath, "verifying", verifyDownloaded, verifyTotal, 0)
	var summary MuxTrackSummary
	var vErr error
	if allowQuickTimeRepackage {
		summary, _, vErr = EnsureLivePhotoMP4Context(ctx, stagingPath, float64(expectedDuration))
	} else {
		summary, vErr = EnsureSingleMP4WithOptionsContext(ctx, stagingPath, float64(expectedDuration), mp4Opts)
	}
	if vErr != nil {
		if ctx.Err() == nil {
			_ = os.Remove(stagingPath)
			m.removeTempTaskProgress(t, rawRel)
			if markInterrupted {
				m.setFileProgress(t, role, relPath, "failed", 0, 0, 0)
			} else {
				m.setFileError(t, role, relPath, vErr.Error())
			}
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

func (m *Manager) cacheWeiboSingleAudioMP4(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	relPath string,
	urls []string,
	expectedDuration int,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
	markInterrupted bool,
	mp4Opts SingleMP4Options,
) (*library.MediaFile, MuxTrackSummary, error) {
	const role = "audio"
	inSwapStage := isSwapStageDir(itemDir)
	if !inSwapStage && exists && mediaIsValid(previous, relPath) {
		for _, mf := range previous.Media {
			if mf.Path == relPath {
				m.setFileProgress(t, role, relPath, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				var sum MuxTrackSummary
				if full, rErr := library.ResolveItemPath(previous.ItemDir, relPath); rErr == nil {
					if probed, pErr := InspectMP4StructureContext(ctx, full); pErr == nil {
						sum = probed
					}
				}
				return &cp, sum, nil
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
	m.setFileProgress(t, role, relPath, "downloading", 0, 0, 0)
	rawRel := writeRel + stageSuffix
	stagingPath := fullPath + stageSuffix
	if _, _, err := m.downloadWithTransportRefresh(ctx, transport, urls, stagingPath, role, t, refreshURLs); err != nil {
		if ctx.Err() == nil && !fileOrPartExists(stagingPath) {
			m.removeTempTaskProgress(t, rawRel)
		}
		if markInterrupted {
			m.markVideoDownloadInterrupted(ctx, t, role, relPath, err)
		} else {
			m.setFileError(t, role, relPath, classifyDownloadError(err))
		}
		return nil, MuxTrackSummary{}, err
	}
	var verifyDownloaded, verifyTotal int64
	if markInterrupted && t != nil {
		verifyDownloaded, verifyTotal = t.BytesDownloaded, t.TotalBytes
	}
	m.setFileProgress(t, role, relPath, "verifying", verifyDownloaded, verifyTotal, 0)
	summary, vErr := EnsureSingleAudioMP4Context(ctx, stagingPath, float64(expectedDuration), mp4Opts)
	if vErr != nil {
		if ctx.Err() == nil {
			_ = os.Remove(stagingPath)
			m.removeTempTaskProgress(t, rawRel)
			if markInterrupted {
				m.setFileProgress(t, role, relPath, "failed", 0, 0, 0)
			} else {
				m.setFileError(t, role, relPath, vErr.Error())
			}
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
	m.setFileProgress(t, role, relPath, "completed", summary.FileBytes, summary.FileBytes, 0)
	return &library.MediaFile{
		Role:     role,
		Path:     relPath,
		Bytes:    summary.FileBytes,
		SHA256:   summary.SHA256,
		Duration: dur,
	}, summary, nil
}

func resolveWeiboIdentity(reqKind, planItemKey, targetID string) (itemKind, rawID, itemKey, plannerTarget string, err error) {
	reqKind = strings.ToLower(strings.TrimSpace(reqKind))
	planItemKey = strings.TrimSpace(planItemKey)
	targetID = strings.TrimSpace(targetID)

	stripped := library.NormalizeRawID("", targetID)
	lowerKey := strings.ToLower(planItemKey)
	isStandaloneVideo := strings.HasPrefix(lowerKey, "weibo:video:") ||
		(!strings.HasPrefix(lowerKey, "weibo:dynamic:") &&
			(reqKind == "video" ||
				strings.HasPrefix(stripped, "1034:") ||
				strings.HasPrefix(stripped, "1034_")))

	if isStandaloneVideo {
		cand := stripped
		if strings.HasPrefix(lowerKey, "weibo:video:") && cand == "" {
			cand = planItemKey[len("weibo:video:"):]
		}
		rawID = strings.ReplaceAll(cand, ":", "_")
		if err := library.ValidateSafeIDSegment(rawID); err != nil {
			return "", "", "", "", &site.Error{
				Site:    site.Weibo,
				Kind:    site.ErrKindBadRequest,
				Message: "无效的微博视频对象 ID",
			}
		}
		plannerTarget = cand
		if strings.HasPrefix(rawID, "1034_") && !strings.Contains(plannerTarget, ":") {
			plannerTarget = "1034:" + strings.TrimPrefix(rawID, "1034_")
		}
		return "video", rawID, library.CanonicalItemKey(string(site.Weibo), "video", rawID), plannerTarget, nil
	}

	cand := stripped
	if strings.HasPrefix(lowerKey, "weibo:dynamic:") {
		if keyID := strings.TrimSpace(planItemKey[len("weibo:dynamic:"):]); keyID != "" {
			cand = keyID
		}
	}
	if err := library.ValidateSafeIDSegment(cand); err != nil {
		return "", "", "", "", &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindBadRequest,
			Message: "无效的微博 ID",
		}
	}
	return "dynamic", cand, library.CanonicalItemKey(string(site.Weibo), "dynamic", cand), cand, nil
}

func resolveWeiboPlacement(plan WorkDownloadPlan, reqVia *library.ItemVia, rawID string) (forward bool, via *library.ItemVia, folderUID string, err error) {
	forward = plan.IsForward || plan.IsFastRetweet || (reqVia != nil && reqVia.Reason == library.ViaForward)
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
	fwdUID, uErr := site.NormalizeUID(site.Weibo, rawFwdUID)
	if uErr != nil {
		return false, nil, "", &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindSchemaChanged,
			Message: "转发微博缺少有效的转发者 UID",
		}
	}
	return true, &library.ItemVia{
		Reason:    library.ViaForward,
		Site:      string(site.Weibo),
		UID:       fwdUID,
		Name:      fwdName,
		DynamicID: dynID,
	}, fwdUID, nil
}

func buildWeiboItemOrigin(plan WorkDownloadPlan, previous library.ItemMetadata) *library.ItemOrigin {
	hasOriginContent := strings.TrimSpace(plan.OriginAuthorUID) != "" ||
		strings.TrimSpace(plan.OriginAuthorName) != "" ||
		strings.TrimSpace(plan.OriginText) != "" ||
		len(plan.OriginLinks) > 0 ||
		plan.OriginUnavailable ||
		plan.OriginCard != nil ||
		plan.VideoFromOrigin ||
		strings.TrimSpace(plan.OriginMblogID) != "" ||
		strings.TrimSpace(plan.OriginVideoTitle) != "" ||
		plan.OriginPubTs > 0
	if !hasOriginContent {
		if previous.Origin != nil {
			cp := *previous.Origin
			cp.Links = append([]library.ItemLink(nil), cp.Links...)
			if cp.Card != nil {
				cc := *cp.Card
				cp.Card = &cc
			}
			return &cp
		}
		return nil
	}
	if plan.OriginUnavailable && previous.Origin != nil && !previous.Origin.Unavailable &&
		(strings.TrimSpace(previous.Origin.Text) != "" || strings.TrimSpace(previous.Origin.Author.Name) != "") {
		cp := *previous.Origin
		if cp.Card != nil {
			cc := *cp.Card
			cp.Card = &cc
		}
		return &cp
	}
	originUID := strings.TrimSpace(plan.OriginAuthorUID)
	if norm, err := site.NormalizeUID(site.Weibo, originUID); err == nil {
		originUID = norm
	}
	var prevOriginLinks []library.ItemLink
	if previous.Origin != nil {
		prevOriginLinks = previous.Origin.Links
	}
	return &library.ItemOrigin{
		Site:         string(site.Weibo),
		ID:           strings.TrimSpace(plan.OriginID),
		MblogID:      strings.TrimSpace(plan.OriginMblogID),
		CanonicalURL: sanitizeStoredURL(plan.OriginCanonicalURL),
		Author: library.ItemAuthor{
			Site: string(site.Weibo),
			UID:  originUID,
			Name: strings.TrimSpace(plan.OriginAuthorName),
			Face: sanitizeWeiboTaskURL(plan.OriginAuthorFace),
		},
		PubTs:             plan.OriginPubTs,
		Title:             strings.TrimSpace(plan.OriginVideoTitle),
		Text:              strings.TrimSpace(plan.OriginText),
		Links:             buildWeiboItemLinks(plan.OriginLinks, prevOriginLinks),
		Card:              buildWeiboItemRichCard(plan.OriginCard, nil),
		Unavailable:       plan.OriginUnavailable,
		UnavailableReason: strings.TrimSpace(plan.OriginUnavailableReason),
		VideoFromOrigin:   plan.VideoFromOrigin,
	}
}

func buildSiteItemLinks(links []site.TextLink, prev []library.ItemLink) []library.ItemLink {
	if len(links) == 0 {
		if len(prev) == 0 {
			return nil
		}
		return append([]library.ItemLink(nil), prev...)
	}
	out := make([]library.ItemLink, 0, len(links))
	for _, l := range links {
		lbl := strings.TrimSpace(l.Label)
		u := strings.TrimSpace(l.URL)
		if lbl == "" || u == "" {
			continue
		}
		out = append(out, library.ItemLink{
			Label: lbl,
			URL:   u,
		})
	}
	if len(out) == 0 {
		if len(prev) == 0 {
			return nil
		}
		return append([]library.ItemLink(nil), prev...)
	}
	return out
}

func buildWeiboItemLinks(links []site.TextLink, prev []library.ItemLink) []library.ItemLink {
	return buildSiteItemLinks(links, prev)
}

func buildSiteItemRichCard(card *site.RichCardSummary, prev *library.ItemRichCard) *library.ItemRichCard {
	if card == nil {
		if prev == nil {
			return nil
		}
		cp := *prev
		return &cp
	}
	out := &library.ItemRichCard{
		Kind:  strings.TrimSpace(card.Kind),
		Label: strings.TrimSpace(card.Label),
		Title: strings.TrimSpace(card.Title),
		Desc:  strings.TrimSpace(card.Desc),
		URL:   strings.TrimSpace(card.URL),
	}
	if out.Kind == "" && out.Label == "" && out.Title == "" && out.Desc == "" && out.URL == "" {
		return nil
	}
	return out
}

func buildWeiboItemRichCard(card *site.RichCardSummary, prev *library.ItemRichCard) *library.ItemRichCard {
	return buildSiteItemRichCard(card, prev)
}

func normalizeWeiboMediaTransport(in site.MediaTransportSpec) site.MediaTransportSpec {
	base := site.WeiboMediaTransport(in.UserAgent, in.AllowLocalhost)
	if len(in.AllowedDomains) > 0 {
		base.AllowedDomains = append([]string(nil), in.AllowedDomains...)
	}
	if strings.TrimSpace(in.Referer) != "" {
		base.Referer = in.Referer
	}
	// Weibo CDN redirects must stay within the explicit Weibo CDN allowlist.
	base.PublicRedirects = false
	// Never inherit AllowedInitialHostPaths onto regular images/videos/covers.
	base.AllowedInitialHostPaths = nil
	return base
}

func filterAllowedWeiboCoverURLs(urls []string, transport site.MediaTransportSpec) []string {
	if len(urls) == 0 {
		return nil
	}
	out := make([]string, 0, len(urls))
	for _, raw := range urls {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		if transport.ValidateURL(u) == nil {
			out = append(out, u)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func weiboLivePhotoTransport(in site.MediaTransportSpec) site.MediaTransportSpec {
	spec := normalizeWeiboMediaTransport(in)
	live := site.WeiboLivePhotoMediaTransport(spec.UserAgent, spec.AllowLocalhost)
	spec.AllowedInitialHostPaths = append([]site.ExactInitialURLRule(nil), live.AllowedInitialHostPaths...)
	return spec
}

func weiboFallbackCanonicalURL(itemKind, rawID string) string {
	if itemKind == "video" {
		return "https://weibo.com/tv/show/" + strings.Replace(rawID, "1034_", "1034:", 1)
	}
	return "https://weibo.com/detail/" + rawID
}

func sanitizeWeiboTaskURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	for _, marker := range []string{
		"ssig=", "expires=", "kid=",
		"ssig%3d", "expires%3d", "kid%3d",
		"sub=", "subp=", "xsrf-token=", "wbpsess=",
		"sub%3d", "subp%3d", "xsrf-token%3d", "wbpsess%3d",
	} {
		if strings.Contains(lower, marker) {
			return ""
		}
	}
	clean := sanitizeStoredURL(trimmed)
	if clean == "" {
		return ""
	}
	if u, err := url.Parse(clean); err == nil {
		host := strings.ToLower(u.Hostname())
		if host == "weibocdn.com" || strings.HasSuffix(host, ".weibocdn.com") || host == "video.weibo.com" {
			return ""
		}
	}
	return clean
}

func isNonProgressiveWeiboVideoURL(raw string) bool {
	if isHLSPlaylistURL(raw) {
		return true
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	if u, err := url.Parse(trimmed); err == nil {
		lp := strings.ToLower(strings.TrimSpace(u.Path))
		if strings.HasSuffix(lp, ".flv") {
			return true
		}
		q := u.Query()
		for _, key := range []string{"format", "protocol", "ext", "stream_type", "play_type"} {
			for _, val := range q[key] {
				switch strings.ToLower(strings.TrimSpace(val)) {
				case "m3u8", "m3u", "hls", "flv":
					return true
				}
			}
		}
	}
	return strings.HasSuffix(strings.ToLower(trimmed), ".flv")
}

func filterProgressiveWeiboVideoURLs(urls []string) (mp4URLs []string, sawHLS bool) {
	for _, raw := range urls {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		if isNonProgressiveWeiboVideoURL(trimmed) {
			sawHLS = true
			continue
		}
		mp4URLs = append(mp4URLs, trimmed)
	}
	return mp4URLs, sawHLS
}

func isWeiboPlanHLSOnly(plan WorkDownloadPlan) bool {
	if plan.HLSOnly {
		return true
	}
	mp4s, sawHLS := filterProgressiveWeiboVideoURLs(plan.VideoURLs)
	if len(mp4s) > 0 {
		return false
	}
	if sawHLS {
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

func isWeiboPageHLSOnly(page PlannedNotePage) bool {
	if page.HLSOnly {
		return true
	}
	mp4s, sawHLS := filterProgressiveWeiboVideoURLs(page.VideoURLs)
	if len(mp4s) > 0 {
		return false
	}
	return sawHLS ||
		strings.EqualFold(strings.TrimSpace(page.Codec), "hls") ||
		strings.EqualFold(strings.TrimSpace(page.QualityName), "hls") ||
		strings.EqualFold(strings.TrimSpace(page.QualityName), "hls_only")
}
