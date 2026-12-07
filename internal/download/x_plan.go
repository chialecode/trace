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

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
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

	planner, hasPlanner := m.getWorkPlanner(site.X)
	if checker, ok := planner.(SiteAuthChecker); ok {
		if err := checker.RequireAuth("download:x"); err != nil {
			return Task{}, err
		}
	}
	if m.isMigrationBlocked() {
		return Task{}, errCacheMigrationBlocked
	}

	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = "manual"
	}
	if source == "manual" {
		ctx = site.WithManualProbe(ctx)
	} else if (source == "auto" || source == "queue") && !site.IsManualProbe(ctx) && site.AutomaticRequestSource(ctx) == "" {
		ctx = site.WithAutomaticRequests(ctx, "download")
	}
	var reqPlanMode string
	var reqPlanForce bool
	if req.Plan != nil {
		reqPlanMode = req.Plan.ConflictResolution
		reqPlanForce = req.Plan.ForceOverwrite
	}
	mode := effectiveConflictResolution(ctx, reqPlanMode)
	forceOverwrite := effectiveForceOverwrite(ctx, source, reqPlanForce)

	var plan WorkDownloadPlan
	switch {
	case req.Plan != nil:
		plan = *req.Plan
	case req.SitePlan != nil:
		plan = convertSiteDownloadPlan(*req.SitePlan)
	default:
		if !hasPlanner {
			return Task{}, &site.Error{
				Site:    site.X,
				Kind:    site.ErrKindUnavailable,
				Message: "X 下载规划器尚未初始化",
			}
		}
		m.mu.Lock()
		opts := WorkPlanOptions{
			VideoQuality: m.dlSettings.VideoQuality,
			CodecOrder:   append([]string(nil), m.dlSettings.CodecOrder...),
		}
		m.mu.Unlock()
		fetched, err := planner.PlanWorkDownload(ctx, rawTarget, opts)
		if err != nil {
			_, _, candKey, _, kErr := resolveXIdentity("", rawTarget)
			if kErr != nil {
				candKey = "x:dynamic:" + rawTarget
			}
			return Task{}, m.wrapDegradedIfLocalProtected(candKey, mode, err)
		}
		plan = fetched
	}

	plan.Site = site.X
	if strings.TrimSpace(plan.TargetID) == "" {
		plan.TargetID = rawTarget
	}
	if mode != "" {
		plan.ConflictResolution = mode
	}
	plan.ForceOverwrite = forceOverwrite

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

	forward, via, folderUID, err := resolveXPlacement(plan, req.Via, rawID)
	if err != nil {
		return Task{}, err
	}

	cacheRoot := m.lib.CacheDir()
	itemDir, err := library.XPostDir(cacheRoot, folderUID, rawID, forward)
	if err != nil {
		return Task{}, err
	}
	if existing, exists, gErr := m.fetchExistingAnyKind(itemKey); gErr == nil && exists && existing.ItemDir != "" {
		itemDir = existing.ItemDir
		if existing.Via != nil {
			cp := *existing.Via
			via = &cp
		} else {
			via = nil
		}
	}

	coverDisplay := ""
	if len(plan.CoverURLs) > 0 {
		coverDisplay = sanitizeXTaskURL(plan.CoverURLs[0])
	}
	title := firstNonEmptyStr(plan.Title, plan.Desc, "X 帖子 "+rawID)

	t, err := m.enqueueSingleTaskWithPlan(Task{
		Site:               string(site.X),
		Kind:               itemKind,
		Source:             source,
		TargetID:           plannerTarget,
		Page:               1,
		Title:              title,
		AuthorUID:          normUID,
		AuthorName:         plan.AuthorName,
		AuthorFace:         sanitizeXTaskURL(plan.AuthorFace),
		CoverURL:           coverDisplay,
		QualityHint:        plan.DowngradeHint,
		ItemKey:            itemKey,
		ItemDir:            itemDir,
		Via:                via,
		ConflictResolution: mode,
		ForceOverwrite:     forceOverwrite,
	}, &plan)
	if err != nil {
		return Task{}, err
	}
	if mode != "" {
		m.storeTaskResolutionAndPages(t.TaskID, mode, nil)
	}
	if forceOverwrite {
		m.storeTaskForceOverwrite(t.TaskID, true)
	}
	m.markManualProbeIfBackedOff(ctx, t.TaskID, t.Site)

	m.notifyWake()
	return t, nil
}

func (m *Manager) consumeInitialOrFetchXPlan(ctx context.Context, taskID, targetID string) (WorkDownloadPlan, WorkPlanner, error) {
	m.mu.Lock()
	initial, hasInitial := m.initialPlans[taskID]
	if hasInitial {
		delete(m.initialPlans, taskID)
	}
	planner := m.planners[site.X]
	opts := WorkPlanOptions{
		VideoQuality: m.dlSettings.VideoQuality,
		CodecOrder:   append([]string(nil), m.dlSettings.CodecOrder...),
	}
	m.mu.Unlock()

	if hasInitial && (initial.TargetID != "" || initial.AuthorUID != "" || len(initial.VideoURLs) > 0 || len(initial.Pages) > 0 || initial.Article != nil) {
		initial.Site = site.X
		initial.Transport = normalizeXMediaTransport(initial.Transport)
		return initial, planner, nil
	}
	if planner == nil {
		return WorkDownloadPlan{}, nil, &site.Error{
			Site:    site.X,
			Kind:    site.ErrKindUnavailable,
			Message: "X 下载规划器尚未初始化",
		}
	}
	if checker, ok := planner.(SiteAuthChecker); ok {
		if err := checker.RequireAuth("download:x"); err != nil {
			return WorkDownloadPlan{}, planner, err
		}
	}
	plan, err := planner.PlanWorkDownload(ctx, targetID, opts)
	if err != nil {
		return WorkDownloadPlan{}, planner, err
	}
	if hasInitial && initial.ConflictResolution != "" && plan.ConflictResolution == "" {
		plan.ConflictResolution = initial.ConflictResolution
	}
	if hasInitial && initial.ForceOverwrite {
		plan.ForceOverwrite = true
	}
	plan.Site = site.X
	plan.Kind = "dynamic"
	plan.Transport = normalizeXMediaTransport(plan.Transport)
	return plan, planner, nil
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

	storedMode, _ := m.taskResolutionAndPages(t.TaskID)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, storedMode)

	plan, planner, err := m.consumeInitialOrFetchXPlan(ctx, t.TaskID, t.TargetID)
	if err != nil {
		return m.wrapDegradedIfLocalProtected(firstNonEmptyStr(t.ItemKey, "x:dynamic:"+strings.TrimSpace(t.TargetID)), mode, err)
	}
	mode = effectiveConflictResolution(ctx, t.ConflictResolution, storedMode, plan.ConflictResolution)
	plan.ConflictResolution = mode
	t.ConflictResolution = mode
	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, m.taskForceOverwrite(t.TaskID), plan.ForceOverwrite)
	plan.ForceOverwrite = forceOverwrite
	t.ForceOverwrite = forceOverwrite
	if forceOverwrite {
		ctx = WithForceOverwrite(ctx)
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
	previous, exists, itemDir, resolvedForward, resolvedVia, err := m.resolveXItemDir(t, itemKey, folderUID, rawID, forward, via)
	if err != nil {
		return err
	}

	if len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || isXPlanHLSOnly(plan)) {
		if exists && !forceOverwrite && mode == "" && len(previous.NotePages) > 1 {
			if _, ok := matchWorkPlanPureDeletion(previous, plan); ok {
				plan = promoteSingleVideoPlanToSinglePage(plan)
				return m.executeXPostTask(ctx, t, plan, planner, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
			}
		}
		return m.executeXSingleVideoTask(ctx, t, plan, planner, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
	}
	return m.executeXPostTask(ctx, t, plan, planner, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
}

func (m *Manager) resolveXItemDir(
	t *Task,
	itemKey, folderUID, rawID string,
	forward bool,
	via *library.ItemVia,
) (library.ItemMetadata, bool, string, bool, *library.ItemVia, error) {
	previous, exists, err := m.fetchExistingAnyKind(itemKey)
	if err != nil {
		return library.ItemMetadata{}, false, "", false, nil, err
	}
	if exists && previous.ItemDir != "" {
		_, _ = m.recoverItemSwapLocked(previous.ItemDir, previous)
		previous, exists, err = m.fetchExistingAnyKind(itemKey)
		if err != nil {
			return library.ItemMetadata{}, false, "", false, nil, err
		}
	}
	cacheRoot := m.lib.CacheDir()
	itemDir, err := library.XPostDir(cacheRoot, folderUID, rawID, forward)
	if err != nil {
		return library.ItemMetadata{}, false, "", false, nil, err
	}
	resolvedForward := forward
	resolvedVia := via
	if exists && previous.ItemDir != "" {
		// Already-cached items stay in their existing folder and preserve original
		// forward classification and via attribution (never moved).
		itemDir = previous.ItemDir
		if previous.Via != nil {
			cp := *previous.Via
			resolvedVia = &cp
		} else {
			resolvedVia = nil
		}
		resolvedForward = (resolvedVia != nil && resolvedVia.Reason == library.ViaForward) ||
			strings.EqualFold(strings.TrimSpace(previous.DynamicType), "forward")
	} else if t.ItemDir != "" {
		if checked, cErr := library.EnsureWithinRoot(cacheRoot, t.ItemDir); cErr == nil {
			itemDir = checked
		}
	}
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		return library.ItemMetadata{}, false, "", false, nil, err
	}
	t.ItemKey = itemKey
	t.ItemDir = itemDir
	return previous, exists, itemDir, resolvedForward, resolvedVia, nil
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
	m.mu.Lock()
	cfg := m.dlSettings
	m.mu.Unlock()

	if exists {
		previous = withDerivedLocalMediaIDs(previous)
	}

	hasProtectedLocal := exists && localHasProtectedContent(previous)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, plan.ConflictResolution)
	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, plan.ForceOverwrite)
	resolvedKey := firstNonEmptyStr(plan.ItemKey, t.ItemKey, library.CanonicalItemKey(string(site.X), "dynamic", rawID))
	isConflict := false
	if hasProtectedLocal {
		// Monotonic Origin protection before degraded check: if local had valid fromOrigin video
		// and remote origin vanished on a safe re-check (mode == "" && !forceOverwrite), preserve local without error.
		if mode == "" && !forceOverwrite && previous.Origin != nil && !previous.Origin.Unavailable && plan.OriginUnavailable && mediaIsValid(previous, "video.mp4") {
			// Safe monotonic preservation below.
		} else {
			notice, conflict, degErr := classifyWorkPlanVsLocalWithMode(previous, plan, resolvedKey, rawID, t, mode, forceOverwrite, cfg, m.nowUTC())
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
	}

	editAdvanced := (plan.EditCount > 0 && plan.EditCount > previous.EditCount) ||
		(plan.EditTs > 0 && previous.EditTs > 0 && plan.EditTs > previous.EditTs)
	fullText, threadParts := buildXTextAndThread(rawID, plan, previous, isConflict, forceOverwrite)
	if hasProtectedLocal && !isConflict && !forceOverwrite {
		fullText = preserveMonotonicText(library.EffectiveBodyText(previous), fullText, editAdvanced)
	}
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
		typeLabel = resolveXForwardTypeLabel(plan, previous)
	}

	originMeta, _ := preserveValidOriginSnapshot(buildXItemOrigin(plan, previous), previous.Origin, isConflict, forceOverwrite, 0)
	inReplyToMeta := buildXItemReplyTarget(plan.InReplyTo, previous.InReplyTo)
	cardMeta := buildWeiboItemRichCard(plan.Card, previous.Card)

	if hasProtectedLocal {
		progressiveURLs, sawHLS := filterProgressiveXVideoURLs(plan.VideoURLs)
		if len(progressiveURLs) == 0 && (plan.HLSOnly || sawHLS || isXPlanHLSOnly(plan)) {
			if mediaIsValid(previous, "video.mp4") {
				lw, lh := localVideoDimsForDegraded(previous, previous.DouyinVideo, "video.mp4", 0, 0)
				reason := formatXHLSOnlyReason("视频", lw, lh)
				return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
			}
		}

		stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+newSwapToken())
		if err := os.MkdirAll(stageDir, 0o700); err != nil {
			return err
		}
		untrackStage := m.trackActiveStageDir(stageDir)
		defer func() {
			untrackStage()
			_ = library.RemoveTempSubdirSafe(itemDir, stageDir)
		}()
		stageSub := cloneStageSubtask(t, stageDir)
		defer func() {
			syncStageSubtaskToOwner(t, &stageSub, result)
		}()
		refreshOncePlan := m.makeSinglePlanRefresherForSite(ctx, site.X, t.TargetID, planner)

		var v2Media []library.MediaFile
		var v2Missing []library.MissingRecord
		unverifiedLocalVideo := !isConflict && !forceOverwrite && mode == "" &&
			library.SingleVideoMediaID(previous) == "" && mediaIsValidOrLocallyModified(previous, "video.mp4")
		localCoverPath := ""
		for _, mf := range previous.Media {
			if mf.Role == "cover" && mediaIsValid(previous, mf.Path) {
				localCoverPath = mf.Path
				break
			}
		}
		if cfg.SaveCover && len(plan.CoverURLs) > 0 {
			coverCandidates := buildXImageCandidateURLs(plan.CoverURLs)
			refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
				return buildXImageCandidateURLs(fresh.CoverURLs), nil
			})
			if coverMedia, cErr := m.stageOrUpgradeXImageSlotGuarded(
				ctx, &stageSub, stageDir, previous, false, true, !isConflict && localCoverPath != "", isConflict, forceOverwrite, !unverifiedLocalVideo,
				"cover", "cover", localCoverPath, 0, 0, coverCandidates, 0, 0, true, plan.Transport, refreshCover,
			); cErr == nil && coverMedia != nil {
				coverMedia.FromOrigin = plan.VideoFromOrigin
				v2Media = append(v2Media, *coverMedia)
			} else if cErr != nil && (isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil) {
				return cErr
			}
		} else if !isConflict && !forceOverwrite && localCoverPath != "" {
			if copied, rErr := copyXLocalImageToStage(previous, localCoverPath, localCoverPath, "cover", stageDir); rErr == nil {
				v2Media = append(v2Media, *copied)
			}
		}

		videoRel := "video.mp4"
		var dvInfo *library.DouyinVideoInfo
		durSec := plan.DurationSec
		localVideoID := library.SingleVideoMediaID(previous)
		sameMediaID := localVideoID != "" &&
			library.MediaIDsMatch("x", localVideoID, plan.MediaID, planSingleVideoRemoteURLs(plan)...)

		prevVidW, prevVidH := 0, 0
		if previous.DouyinVideo != nil {
			prevVidW, prevVidH = previous.DouyinVideo.Width, previous.DouyinVideo.Height
		}
		if prevVidW <= 0 || prevVidH <= 0 {
			if prevMF, ok := findMediaFileByPath(previous.Media, videoRel); ok {
				prevVidW = firstPositiveInt(prevVidW, prevMF.Width)
				prevVidH = firstPositiveInt(prevVidH, prevMF.Height)
			}
		}

		if !isConflict && !forceOverwrite && ((unverifiedLocalVideo && mediaIsValidOrLocallyModified(previous, videoRel)) || ((!xSingleVideoNeedsUpgrade(previous, plan) || len(progressiveURLs) == 0) && mediaIsValid(previous, videoRel))) {
			var copied *library.MediaFile
			var cErr error
			if unverifiedLocalVideo {
				copied, cErr = copyLocalMediaToStageAllowModified(previous, videoRel, videoRel, "video", stageDir)
			} else {
				copied, cErr = copyLocalMediaToStageAs(previous, videoRel, videoRel, "video", stageDir)
			}
			if cErr != nil {
				return cErr
			}
			v2Media = append(v2Media, *copied)
			if previous.DouyinVideo != nil {
				cp := *previous.DouyinVideo
				if cleanPlanID := library.SanitizeMediaToken(plan.MediaID); cleanPlanID != "" && (cp.MediaID == "" || library.IsDerivedXURLMediaID(cp.MediaID)) {
					cp.MediaID = cleanPlanID
				}
				dvInfo = &cp
			}
			if previous.Duration > 0 {
				durSec = previous.Duration
			}
		} else if len(progressiveURLs) == 0 && (plan.HLSOnly || sawHLS || isXPlanHLSOnly(plan)) {
			v2Missing = append(v2Missing, library.MissingRecord{Item: videoRel, Reason: XHLSOnlyMissingReason})
		} else {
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
			vidMedia, detectedCodec, vErr := m.cacheXSingleMP4(ctx, &stageSub, stageDir, previous, false, videoRel, progressiveURLs, plan.DurationSec, plan.Width, plan.Height, false, plan.Transport, refreshVideoURLs)
			if vErr != nil {
				if !forceOverwrite && (!isConflict || sameMediaID) && mediaIsValidOrLocallyModified(previous, videoRel) && ctx.Err() == nil && !isStorageError(vErr) && !isSiteStopError(vErr) {
					if copied, cErr := copyLocalMediaToStageAllowModified(previous, videoRel, videoRel, "video", stageDir); cErr == nil {
						v2Media = append(v2Media, *copied)
						if previous.DouyinVideo != nil {
							cp := *previous.DouyinVideo
							dvInfo = &cp
						}
						if previous.Duration > 0 {
							durSec = previous.Duration
						}
					} else {
						return vErr
					}
				} else {
					if isDegradedSiteError(vErr) {
						return wrapRemoteDegraded(vErr)
					}
					return vErr
				}
			} else if !isConflict && !forceOverwrite &&
				prevVidW > 0 && prevVidH > 0 &&
				vidMedia.Width > 0 && vidMedia.Height > 0 &&
				int64(vidMedia.Width)*int64(vidMedia.Height) < int64(prevVidW)*int64(prevVidH) &&
				mediaIsValid(previous, videoRel) {
				// Post-download video pixel non-downgrade guard: discard downgraded remote MP4 and retain local V1.
				if stagedNewFull, rErr := resolveStageOrItemPath(stageDir, videoRel); rErr == nil {
					_ = os.Remove(stagedNewFull)
				}
				copied, cErr := copyLocalMediaToStageAs(previous, videoRel, videoRel, "video", stageDir)
				if cErr != nil {
					return cErr
				}
				m.setFileProgress(&stageSub, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
				v2Media = append(v2Media, *copied)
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
				vidMedia.FromOrigin = plan.VideoFromOrigin
				v2Media = append(v2Media, *vidMedia)
				durSec = vidMedia.Duration
				// Preserve X API nominal tier-cap Bitrate (never overwrite with measured disk VBR).
				dvInfo = &library.DouyinVideoInfo{
					MediaID:        library.SanitizeMediaToken(plan.MediaID),
					File:           videoRel,
					Gear:           plan.VideoGear,
					QualityName:    plan.QualityName,
					Codec:          firstNonEmptyStr(detectedCodec, plan.Codec),
					Width:          vidMedia.Width,
					Height:         vidMedia.Height,
					FPS:            plan.FPS,
					Bitrate:        plan.Bitrate,
					AvailableGears: append([]string(nil), plan.AvailableGears...),
				}
			}
		}

		status := "complete"
		if len(v2Missing) > 0 {
			status = "partial"
			t.Status = "partial"
			t.ErrorMessage = summarizeMissingReasons(v2Missing)
		}
		v2Meta := library.ItemMetadata{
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
			CachedAt:    previous.CachedAt,
			Duration:    durSec,
			Author: library.ItemAuthor{
				Site:     string(site.X),
				UID:      plan.AuthorUID,
				UniqueID: strings.TrimSpace(plan.AuthorUniqueID),
				Name:     t.AuthorName,
				Face:     t.AuthorFace,
			},
			Media:        v2Media,
			DouyinVideo:  dvInfo,
			Missing:      v2Missing,
			DirectCached: true,
			Via:          via,
			Origin:       originMeta,
			InReplyTo:    inReplyToMeta,
			Card:         cardMeta,
			Thread:       threadParts,
			Links:        buildWeiboItemLinks(plan.Links, previous.Links),
		}
		stampCacheStandardAndAssets(&v2Meta, plan.EditTs, plan.EditCount, buildPlanAssetIDs(plan))
		saved, err := m.commitStagedItemSwap(itemDir, previous, true, v2Meta, stageDir, mode, forceOverwrite)
		if err != nil {
			return err
		}
		t.ItemKey = saved.ItemKey
		return nil
	}

	meta := library.ItemMetadata{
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
		CachedAt:    previous.CachedAt,
		Duration:    plan.DurationSec,
		Author: library.ItemAuthor{
			Site:     string(site.X),
			UID:      plan.AuthorUID,
			UniqueID: strings.TrimSpace(plan.AuthorUniqueID),
			Name:     t.AuthorName,
			Face:     t.AuthorFace,
		},
		Media:        append([]library.MediaFile(nil), previous.Media...),
		Missing:      append([]library.MissingRecord(nil), previous.Missing...),
		DirectCached: true,
		Via:          via,
		Origin:       originMeta,
		InReplyTo:    inReplyToMeta,
		Card:         cardMeta,
		Thread:       threadParts,
		Links:        buildWeiboItemLinks(plan.Links, previous.Links),
	}
	preserveUserRecheckDecisions(&meta, previous, exists, mode)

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

	refreshOncePlan := m.makeSinglePlanRefresherForSite(ctx, site.X, t.TargetID, planner)

	// 1. Save cover.<ext> when enabled (no Cookie, no Referer).
	if cfg.SaveCover && len(plan.CoverURLs) > 0 {
		coverCandidates := buildXImageCandidateURLs(plan.CoverURLs)
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return buildXImageCandidateURLs(fresh.CoverURLs), nil
		})
		if coverMedia, cErr := m.cacheSniffedImageWithUpgradeOpts(
			ctx, t, itemDir, previous, exists, "cover", "cover", coverCandidates, 0, 0, plan.Transport, refreshCover,
			XImageSlotUpgradeOptions(previous.CacheStandardVersion, coverCandidates, true),
		); cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			addMissing(&meta, "cover", "封面保存失败 ("+classifyDownloadError(cErr)+")")
		} else if coverMedia != nil {
			coverMedia.FromOrigin = plan.VideoFromOrigin
			meta.Media = replaceRoleMedia(meta.Media, "cover", *coverMedia)
			clearMissing(&meta, "cover")
		}
	}

	// 2. Check HLS-only videos before issuing any CDN request (x.md §15.1 #15).
	progressiveURLs, sawHLS := filterProgressiveXVideoURLs(plan.VideoURLs)
	if len(progressiveURLs) == 0 && (plan.HLSOnly || sawHLS || isXPlanHLSOnly(plan)) {
		addMissing(&meta, "video.mp4", XHLSOnlyMissingReason)
		meta.Status = "partial"
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(meta.Missing)
		saved, err := m.lib.SaveItem(itemDir, meta)
		if err != nil {
			return err
		}
		t.ItemKey = saved.ItemKey
		finalSaved = true
		return nil
	}

	// 3. Download & validate single-file video.mp4 (streaming tail-moov reorder, duration/track verification).
	videoRel := "video.mp4"
	videoPath, err := library.ResolveItemPath(itemDir, videoRel)
	if err != nil {
		return err
	}
	if exists && mediaIsValid(previous, videoRel) {
		for _, mf := range previous.Media {
			if mf.Path == videoRel {
				if plan.VideoFromOrigin {
					mf.FromOrigin = true
				}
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
		m.setFileProgress(t, "video", videoRel, "downloading", 0, 0, 0)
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
		rawRel := videoRel + stageSuffix
		stagingPath := videoPath + stageSuffix
		_, _, dlErr := m.downloadWithTransportRefresh(ctx, plan.Transport, progressiveURLs, stagingPath, "video", t, refreshVideoURLs)
		if dlErr != nil {
			if ctx.Err() == nil && !fileOrPartExists(stagingPath) {
				m.removeTempTaskProgress(t, rawRel)
			}
			m.markVideoDownloadInterrupted(ctx, t, "video", videoRel, dlErr)
			return dlErr
		}

		m.setFileProgress(t, "video", videoRel, "verifying", t.BytesDownloaded, t.TotalBytes, 0)
		summary, vErr := EnsureSingleMP4Context(ctx, stagingPath, float64(plan.DurationSec))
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
			Role:       "video",
			Path:       videoRel,
			FromOrigin: plan.VideoFromOrigin,
			Bytes:      summary.FileBytes,
			SHA256:     summary.SHA256,
			Width:      width,
			Height:     height,
			Duration:   durSec,
		}
		m.setFileProgress(t, "video", videoRel, "completed", summary.FileBytes, summary.FileBytes, 0)
		meta.Media = mergeMediaFiles(meta.Media, []library.MediaFile{videoMedia})
		clearMissing(&meta, videoRel)
		meta.DouyinVideo = &library.DouyinVideoInfo{
			MediaID:        library.SanitizeMediaToken(plan.MediaID),
			File:           videoRel,
			Gear:           plan.VideoGear,
			QualityName:    plan.QualityName,
			Codec:          firstNonEmptyStr(summaryPrimaryVideoCodec(summary), plan.Codec),
			Width:          width,
			Height:         height,
			FPS:            plan.FPS,
			Bitrate:        plan.Bitrate,
			AvailableGears: append([]string(nil), plan.AvailableGears...),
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
	m.mu.Lock()
	cfg := m.dlSettings
	m.mu.Unlock()

	if exists {
		previous = withDerivedLocalMediaIDs(previous)
	}

	hasProtectedLocal := exists && localHasProtectedContent(previous)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, plan.ConflictResolution)
	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, plan.ForceOverwrite)
	resolvedKey := firstNonEmptyStr(plan.ItemKey, t.ItemKey, library.CanonicalItemKey(string(site.X), "dynamic", rawID))
	isConflict := false
	preserveOriginFiles := false
	if hasProtectedLocal {
		// Monotonic Origin protection (Invariant #4): if a forwarded/quoted post's Origin later
		// became Unavailable while local V1 has valid Origin + media, keep local Origin on mode=="" && !forceOverwrite!
		if mode == "" && !forceOverwrite && previous.Origin != nil && !previous.Origin.Unavailable && plan.OriginUnavailable {
			preserveOriginFiles = true
		} else {
			notice, conflict, degErr := classifyWorkPlanVsLocalWithMode(previous, plan, resolvedKey, rawID, t, mode, forceOverwrite, cfg, m.nowUTC())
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
	}

	editAdvanced := (plan.EditCount > 0 && plan.EditCount > previous.EditCount) ||
		(plan.EditTs > 0 && previous.EditTs > 0 && plan.EditTs > previous.EditTs)
	fullText, threadParts := buildXTextAndThread(rawID, plan, previous, isConflict, forceOverwrite)
	if plan.Article != nil && (!plan.IsQuote || strings.TrimSpace(fullText) == "" || isOnlyHTTPURLs(fullText)) {
		fullText = mergeXArticleFallbackText(fullText, plan.Article)
	}
	if hasProtectedLocal && !isConflict && !forceOverwrite {
		fullText = preserveMonotonicText(library.EffectiveBodyText(previous), fullText, editAdvanced)
	}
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
	if len(plan.Pages) > 0 || (preserveOriginFiles && len(previous.NotePages) > 0) {
		dynType = "draw"
		typeLabel = "图文"
	}
	if plan.Article != nil {
		dynType = "article"
		typeLabel = "文章"
	}
	if forward {
		dynType = "forward"
		typeLabel = resolveXForwardTypeLabel(plan, previous)
	}

	originMeta, preservedOrigin := preserveValidOriginSnapshot(buildXItemOrigin(plan, previous), previous.Origin, isConflict, forceOverwrite, 0)
	if preservedOrigin {
		preserveOriginFiles = true
	}
	inReplyToMeta := buildXItemReplyTarget(plan.InReplyTo, previous.InReplyTo)
	cardMeta := buildWeiboItemRichCard(plan.Card, previous.Card)

	workDir := itemDir
	workTask := t
	var stageSub Task
	if hasProtectedLocal {
		workDir = filepath.Join(itemDir, library.SwapStageDirPrefix+newSwapToken())
		if err := os.MkdirAll(workDir, 0o700); err != nil {
			return err
		}
		untrackStage := m.trackActiveStageDir(workDir)
		defer func() {
			untrackStage()
			_ = library.RemoveTempSubdirSafe(itemDir, workDir)
		}()
		stageSub = cloneStageSubtask(t, workDir)
		workTask = &stageSub
		defer func() {
			syncStageSubtaskToOwner(t, &stageSub, result)
		}()
	}

	var mediaFiles []library.MediaFile
	var notePages []library.NotePageRecord
	var missing []library.MissingRecord
	var partialErrors []string
	var articleMeta *library.ItemArticle
	finalSaved := false

	defer func() {
		if result == nil || finalSaved || hasProtectedLocal {
			return
		}
		if !isSiteStopError(result) {
			missing = append(missing, library.MissingRecord{
				Item:   "post",
				Reason: "X 帖子缓存尚未完成 (" + classifyDownloadError(result) + ")",
			})
		}
		partialMeta := library.ItemMetadata{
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
			CachedAt:    previous.CachedAt,
			Author: library.ItemAuthor{
				Site:     string(site.X),
				UID:      plan.AuthorUID,
				UniqueID: strings.TrimSpace(plan.AuthorUniqueID),
				Name:     t.AuthorName,
				Face:     t.AuthorFace,
			},
			Media:        mergeMediaFiles(previous.Media, mediaFiles),
			NotePages:    notePages,
			Missing:      missing,
			DirectCached: true,
			Via:          via,
			Origin:       originMeta,
			InReplyTo:    inReplyToMeta,
			Card:         cardMeta,
			Article:      articleMeta,
			Thread:       threadParts,
			Links:        buildWeiboItemLinks(plan.Links, previous.Links),
		}
		saved, sErr := m.lib.SaveItem(itemDir, partialMeta)
		if sErr != nil {
			if !isSiteStopError(result) && ctx.Err() == nil {
				result = sErr
			}
			return
		}
		t.ItemKey = saved.ItemKey
	}()

	refreshOncePlan := m.makeSinglePlanRefresherForSite(ctx, site.X, t.TargetID, planner)

	if plan.Article == nil && cfg.SaveCover && len(plan.CoverURLs) > 0 && len(plan.Pages) == 0 {
		localCoverPath := ""
		if hasProtectedLocal && !isConflict && !forceOverwrite {
			for _, mf := range previous.Media {
				if mf.Role == "cover" && mediaIsValid(previous, mf.Path) {
					localCoverPath = mf.Path
					break
				}
			}
		}
		coverCandidates := buildXImageCandidateURLs(plan.CoverURLs)
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return buildXImageCandidateURLs(fresh.CoverURLs), nil
		})
		coverMedia, cErr := m.stageOrUpgradeXImageSlot(
			ctx, workTask, workDir, previous, exists, hasProtectedLocal, localCoverPath != "", isConflict, forceOverwrite,
			"cover", "cover", localCoverPath, 0, 0, coverCandidates, 0, 0, true, plan.Transport, refreshCover,
		)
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
	if hasProtectedLocal && !isConflict && !forceOverwrite && preserveOriginFiles && len(plan.Pages) == 0 {
		for _, mf := range previous.Media {
			if mf.FromOrigin && mediaIsValid(previous, mf.Path) {
				var copied *library.MediaFile
				var rErr error
				if mf.Role == "image" || mf.Role == "cover" {
					copied, rErr = copyXLocalImageToStage(previous, mf.Path, mf.Path, mf.Role, workDir)
				} else {
					copied, rErr = copyLocalMediaToStageAs(previous, mf.Path, mf.Path, mf.Role, workDir)
				}
				if rErr == nil {
					copied.FromOrigin = true
					mediaFiles = append(mediaFiles, *copied)
				}
			}
		}
		for _, np := range previous.NotePages {
			if np.FromOrigin {
				notePages = append(notePages, np)
			}
		}
		if previous.DouyinVideo != nil && previous.Origin != nil && previous.Origin.VideoFromOrigin && mediaIsValid(previous, previous.DouyinVideo.File) {
			cp := *previous.DouyinVideo
			preservedVideo = &cp
		}
	}

	var pureDelLocalIdxs []int
	isPureMediaDeletion := false
	matchedLocalIdxSet := make(map[int]bool)
	if hasProtectedLocal && !isConflict && !forceOverwrite && mode == "" {
		if idxs, ok := matchWorkPlanPureDeletion(previous, plan); ok {
			pureDelLocalIdxs = idxs
			isPureMediaDeletion = true
			for _, li := range idxs {
				matchedLocalIdxSet[li] = true
			}
		}
	}

	for i, page := range plan.Pages {
		remotePageIdx := page.Index
		if remotePageIdx <= 0 {
			remotePageIdx = i + 1
		}
		pageIdx := remotePageIdx
		if isPureMediaDeletion && i < len(pureDelLocalIdxs) {
			if lpIdx := previous.NotePages[pureDelLocalIdxs[i]].Index; lpIdx > 0 {
				pageIdx = lpIdx
			} else {
				pageIdx = pureDelLocalIdxs[i] + 1
			}
		}
		prefix := fmt.Sprintf("images/%02d", pageIdx)
		reusableLP, canReuseLocal := findReusableLocalPage(previous, plan, page, pageIdx, isConflict)
		if forceOverwrite {
			canReuseLocal = false
		}
		cleanPageMediaID := firstNonEmptyStr(library.SanitizeMediaToken(page.MediaID), library.SanitizeMediaToken(reusableLP.MediaID))
		unverifiedLocalSlot := hasProtectedLocal && !isConflict && !forceOverwrite && mode == "" && canReuseLocal &&
			library.SanitizeMediaToken(reusableLP.MediaID) == ""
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
				if hasProtectedLocal && canReuseLocal && reusableLP.Image != "" && mediaIsValid(previous, reusableLP.Image) {
					return wrapRemoteDegradedMsg(page.UnavailableReason)
				}
				missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: page.UnavailableReason})
				partialErrors = append(partialErrors, page.UnavailableReason)
				notePages = append(notePages, library.NotePageRecord{Index: pageIdx, Kind: "image", MediaID: cleanPageMediaID, FromOrigin: page.FromOrigin, Width: page.Width, Height: page.Height})
				continue
			}
			imgCandidates := buildXImageCandidateURLs(page.ImageURLs)
			refreshImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
				if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
					return buildXImageCandidateURLs(p.ImageURLs), nil
				}
				return nil, nil
			})
			imgMedia, imgErr := m.stageOrUpgradeXImageSlotGuarded(
				ctx, workTask, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, !unverifiedLocalSlot,
				"image", prefix, reusableLP.Image, reusableLP.Width, reusableLP.Height, imgCandidates, page.Width, page.Height, false, plan.Transport, refreshImg,
			)
			if imgErr != nil {
				if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
					return imgErr
				}
				if hasProtectedLocal && (isConflict || forceOverwrite) && isDegradedSiteError(imgErr) {
					return wrapRemoteDegraded(imgErr)
				}
				reason := fmt.Sprintf("第 %02d 张图片下载失败 (%s)", pageIdx, classifyDownloadError(imgErr))
				missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: reason})
				partialErrors = append(partialErrors, reason)
				notePages = append(notePages, library.NotePageRecord{Index: pageIdx, Kind: "image", MediaID: cleanPageMediaID, FromOrigin: page.FromOrigin, Width: page.Width, Height: page.Height})
				continue
			}
			imgMedia.FromOrigin = page.FromOrigin
			mediaFiles = append(mediaFiles, *imgMedia)
			notePages = append(notePages, library.NotePageRecord{
				Index:      pageIdx,
				Kind:       "image",
				MediaID:    cleanPageMediaID,
				FromOrigin: page.FromOrigin,
				Image:      imgMedia.Path,
				Width:      firstPositiveInt(imgMedia.Width, page.Width),
				Height:     firstPositiveInt(imgMedia.Height, page.Height),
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
				coverMedia, cErr := m.stageOrUpgradeXImageSlotGuarded(
					ctx, workTask, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, !unverifiedLocalSlot,
					"cover", prefix, reusableLP.Cover, 0, 0, coverCandidates, 0, 0, true, plan.Transport, refreshPageCover,
				)
				if cErr != nil {
					if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
						return cErr
					}
					reason := fmt.Sprintf("第 %02d 项动图封面下载失败 (%s)", pageIdx, classifyDownloadError(cErr))
					missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d.cover", pageIdx), Reason: reason})
					partialErrors = append(partialErrors, reason)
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
				GIF:        true,
				FromOrigin: page.FromOrigin,
				Cover:      coverRel,
				Width:      page.Width,
				Height:     page.Height,
				Duration:   page.DurationSec,
			}
			gifURLs, sawHLS := filterProgressiveXVideoURLs(page.VideoURLs)
			if len(gifURLs) == 0 && (page.HLSOnly || sawHLS || isXPageHLSOnly(page)) {
				if hasProtectedLocal && canReuseLocal && reusableLP.Video != "" && mediaIsValid(previous, reusableLP.Video) {
					lw, lh := localVideoDimsForDegraded(previous, reusableLP.VideoInfo, reusableLP.Video, reusableLP.Width, reusableLP.Height)
					reason := formatXHLSOnlyReason(formatNotePageSlotLabel(site.X, pageIdx, false, true), lw, lh)
					return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
				}
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: XHLSOnlyMissingReason})
				partialErrors = append(partialErrors, XHLSOnlyMissingReason)
				notePages = append(notePages, rec)
				continue
			}
			if len(gifURLs) == 0 && strings.TrimSpace(page.UnavailableReason) != "" {
				if hasProtectedLocal && canReuseLocal && reusableLP.Video != "" && mediaIsValid(previous, reusableLP.Video) {
					return wrapRemoteDegradedMsg(page.UnavailableReason)
				}
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: page.UnavailableReason})
				partialErrors = append(partialErrors, page.UnavailableReason)
				notePages = append(notePages, rec)
				continue
			}

			var vidMedia *library.MediaFile
			var detectedCodec string
			var vErr error
			if hasProtectedLocal && !isConflict && canReuseLocal && reusableLP.Video != "" {
				if copied, rErr := copyLocalMediaToStageAs(previous, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
					copied.GIF = true
					vidMedia = copied
					if reusableLP.VideoInfo != nil {
						detectedCodec = reusableLP.VideoInfo.Codec
					}
				}
			}
			if vidMedia == nil {
				refreshGIFVideo := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						mp4s, _ := filterProgressiveXVideoURLs(p.VideoURLs)
						return mp4s, nil
					}
					return nil, nil
				})
				vidMedia, detectedCodec, vErr = m.cacheXSingleMP4(ctx, workTask, workDir, previous, exists && !hasProtectedLocal, videoRel, gifURLs, page.DurationSec, page.Width, page.Height, true, plan.Transport, refreshGIFVideo)
				if vErr != nil && hasProtectedLocal && canReuseLocal && reusableLP.Video != "" && ctx.Err() == nil && !isStorageError(vErr) {
					if copied, rErr := copyLocalMediaToStageAllowModified(previous, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
						copied.GIF = true
						vidMedia, vErr = copied, nil
						if reusableLP.VideoInfo != nil {
							detectedCodec = reusableLP.VideoInfo.Codec
						}
					}
				}
			}
			if vErr != nil {
				if isSiteStopError(vErr) || isStorageError(vErr) || ctx.Err() != nil {
					return vErr
				}
				if hasProtectedLocal && (isConflict || forceOverwrite) && isDegradedSiteError(vErr) {
					return wrapRemoteDegraded(vErr)
				}
				reason := fmt.Sprintf("第 %02d 项动图视频下载失败 (%s)", pageIdx, classifyDownloadError(vErr))
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: reason})
				partialErrors = append(partialErrors, reason)
			} else if vidMedia != nil {
				vidMedia.GIF = true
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
				rec.VideoInfo = &library.DouyinVideoInfo{
					MediaID:     cleanPageMediaID,
					File:        vidMedia.Path,
					Gear:        page.Gear,
					QualityName: page.QualityName,
					Codec:       firstNonEmptyStr(detectedCodec, page.Codec),
					Width:       rec.Width,
					Height:      rec.Height,
					FPS:         page.FPS,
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
				coverMedia, cErr := m.stageOrUpgradeXImageSlotGuarded(
					ctx, workTask, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, !unverifiedLocalSlot,
					"cover", prefix, reusableLP.Cover, 0, 0, coverCandidates, 0, 0, true, plan.Transport, refreshPageCover,
				)
				if cErr != nil {
					if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
						return cErr
					}
					reason := fmt.Sprintf("第 %02d 项视频封面下载失败 (%s)", pageIdx, classifyDownloadError(cErr))
					missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d.cover", pageIdx), Reason: reason})
					partialErrors = append(partialErrors, reason)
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
			progressiveURLs, sawHLS := filterProgressiveXVideoURLs(page.VideoURLs)
			if len(progressiveURLs) == 0 && (page.HLSOnly || sawHLS || isXPageHLSOnly(page)) {
				if hasProtectedLocal && canReuseLocal && reusableLP.Video != "" && mediaIsValid(previous, reusableLP.Video) {
					lw, lh := localVideoDimsForDegraded(previous, reusableLP.VideoInfo, reusableLP.Video, reusableLP.Width, reusableLP.Height)
					reason := formatXHLSOnlyReason(formatNotePageSlotLabel(site.X, pageIdx, false, false), lw, lh)
					return wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地 MP4"))
				}
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: XHLSOnlyMissingReason})
				partialErrors = append(partialErrors, XHLSOnlyMissingReason)
				notePages = append(notePages, rec)
				continue
			}
			if len(progressiveURLs) == 0 && strings.TrimSpace(page.UnavailableReason) != "" {
				if hasProtectedLocal && canReuseLocal && reusableLP.Video != "" && mediaIsValid(previous, reusableLP.Video) {
					return wrapRemoteDegradedMsg(page.UnavailableReason)
				}
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: page.UnavailableReason})
				partialErrors = append(partialErrors, page.UnavailableReason)
				notePages = append(notePages, rec)
				continue
			}

			var vidMedia *library.MediaFile
			var detectedCodec string
			var vErr error
			reusedLocalVideo := false
			prevPageW, prevPageH := 0, 0
			if reusableLP.VideoInfo != nil {
				prevPageW, prevPageH = reusableLP.VideoInfo.Width, reusableLP.VideoInfo.Height
			}
			if prevPageW <= 0 || prevPageH <= 0 {
				prevPageW = firstPositiveInt(prevPageW, reusableLP.Width)
				prevPageH = firstPositiveInt(prevPageH, reusableLP.Height)
			}
			if (prevPageW <= 0 || prevPageH <= 0) && reusableLP.Video != "" {
				if prevMF, ok := findMediaFileByPath(previous.Media, reusableLP.Video); ok {
					prevPageW = firstPositiveInt(prevPageW, prevMF.Width)
					prevPageH = firstPositiveInt(prevPageH, prevMF.Height)
				}
			}
			pageUpgradesLocal := !unverifiedLocalSlot && (reusableLP.VideoInfo == nil || xNotePageVideoNeedsUpgrade(reusableLP.VideoInfo, page))
			if hasProtectedLocal && !isConflict && canReuseLocal && reusableLP.Video != "" && !pageUpgradesLocal {
				vidMedia, _ = copyLocalMediaToStageAs(previous, reusableLP.Video, videoRel, "video", workDir)
				if vidMedia != nil {
					reusedLocalVideo = true
				}
			}
			if vidMedia == nil {
				refreshPageVideo := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						mp4s, _ := filterProgressiveXVideoURLs(p.VideoURLs)
						return mp4s, nil
					}
					return nil, nil
				})
				vidMedia, detectedCodec, vErr = m.cacheXSingleMP4(ctx, workTask, workDir, previous, exists && !hasProtectedLocal, videoRel, progressiveURLs, page.DurationSec, page.Width, page.Height, false, plan.Transport, refreshPageVideo)
				if vErr == nil && vidMedia != nil && hasProtectedLocal && !isConflict && !forceOverwrite && canReuseLocal &&
					reusableLP.Video != "" && mediaIsValid(previous, reusableLP.Video) &&
					prevPageW > 0 && prevPageH > 0 &&
					vidMedia.Width > 0 && vidMedia.Height > 0 &&
					int64(vidMedia.Width)*int64(vidMedia.Height) < int64(prevPageW)*int64(prevPageH) {
					// Post-download video pixel non-downgrade guard for mixed-post video page upgrades.
					if stagedNewFull, rErr := resolveStageOrItemPath(workDir, videoRel); rErr == nil {
						_ = os.Remove(stagedNewFull)
					}
					if copied, rErr := copyLocalMediaToStageAs(previous, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
						m.setFileProgress(workTask, "video", copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
						vidMedia = copied
						reusedLocalVideo = true
					}
				}
				if vErr != nil && hasProtectedLocal && canReuseLocal && reusableLP.Video != "" && ctx.Err() == nil && !isStorageError(vErr) && !isSiteStopError(vErr) {
					if copied, rErr := copyLocalMediaToStageAllowModified(previous, reusableLP.Video, videoRel, "video", workDir); rErr == nil {
						vidMedia, vErr = copied, nil
						reusedLocalVideo = true
					}
				}
			}
			if vErr != nil {
				if isSiteStopError(vErr) || isStorageError(vErr) || ctx.Err() != nil {
					return vErr
				}
				if hasProtectedLocal && (isConflict || forceOverwrite) && isDegradedSiteError(vErr) {
					return wrapRemoteDegraded(vErr)
				}
				reason := fmt.Sprintf("第 %02d 项视频下载失败 (%s)", pageIdx, classifyDownloadError(vErr))
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: reason})
				partialErrors = append(partialErrors, reason)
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
					// Preserve X API nominal tier-cap Bitrate (never overwrite with measured disk VBR).
					rec.VideoInfo = &library.DouyinVideoInfo{
						MediaID:     cleanPageMediaID,
						File:        vidMedia.Path,
						Gear:        page.Gear,
						QualityName: page.QualityName,
						Codec:       firstNonEmptyStr(detectedCodec, page.Codec),
						Width:       rec.Width,
						Height:      rec.Height,
						FPS:         page.FPS,
						Bitrate:     page.Bitrate,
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
					ctx, workTask, workDir, previous, exists && !hasProtectedLocal, "image", prefix, imgCandidates, page.Width, page.Height, plan.Transport, refreshUnknownImg,
					XImageSlotUpgradeOptions(previous.CacheStandardVersion, imgCandidates, false),
				); imgErr != nil {
					if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
						return imgErr
					}
				} else if imgMedia != nil {
					imgMedia.FromOrigin = page.FromOrigin
					savedImg = imgMedia.Path
					savedW, savedH = imgMedia.Width, imgMedia.Height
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
				Width:       firstPositiveInt(savedW, page.Width),
				Height:      firstPositiveInt(savedH, page.Height),
			})
		}
	}

	var relocatedPrevArtRels map[string]bool
	if plan.Article != nil {
		artMeta, artMedia, artMissing, artPartialErrs, relocatedRels, artErr := m.downloadXArticleAssets(
			ctx, workTask, workDir, previous, exists, hasProtectedLocal, isConflict, forceOverwrite,
			plan, title, fullText, len(plan.Pages), refreshOncePlan,
		)
		if artErr != nil {
			return artErr
		}
		articleMeta = artMeta
		mediaFiles = append(mediaFiles, artMedia...)
		missing = append(missing, artMissing...)
		partialErrors = append(partialErrors, artPartialErrs...)
		relocatedPrevArtRels = relocatedRels
	} else if previous.Article != nil && !isConflict && !forceOverwrite {
		articleMeta = library.SanitizeItemArticle(previous.Article, string(site.X))
		if hasProtectedLocal && articleMeta != nil {
			havePath := make(map[string]bool, len(mediaFiles))
			for _, mf := range mediaFiles {
				havePath[mf.Path] = true
			}
			copyPrevArtFile := func(rel, role string) {
				if rel == "" || havePath[rel] || !mediaIsValid(previous, rel) {
					return
				}
				if copied, rErr := copyXLocalImageToStage(previous, rel, rel, role, workDir); rErr == nil {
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

	if hasProtectedLocal && (isConflict || forceOverwrite) && len(partialErrors) > 0 {
		return wrapRemoteDegradedMsg(fmt.Sprintf("新版部分媒体已失效，已保留本地原文件 (%s)", strings.Join(partialErrors, "; ")))
	}

	status := "complete"
	if len(missing) > 0 || len(partialErrors) > 0 {
		status = "partial"
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(missing)
	}

	previousForPreserve := previous
	if len(relocatedPrevArtRels) > 0 && len(previous.Media) > 0 {
		filtered := make([]library.MediaFile, 0, len(previous.Media))
		for _, mf := range previous.Media {
			if relocatedPrevArtRels[mf.Path] {
				continue
			}
			filtered = append(filtered, mf)
		}
		previousForPreserve.Media = filtered
	}
	if isPureMediaDeletion {
		mediaFiles, notePages = preserveUnmatchedLocalPagesForPureDeletion(itemDir, workDir, previous, matchedLocalIdxSet, mediaFiles, notePages)
	}
	mediaFiles, notePages = preserveValidPreviousImagesForStage(itemDir, workDir, previousForPreserve, exists && !isConflict && !forceOverwrite && mode == "", mediaFiles, notePages)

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
		CachedAt:    previous.CachedAt,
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
		Links:        buildWeiboItemLinks(plan.Links, previous.Links),
	}
	stampCacheStandardAndAssets(&meta, plan.EditTs, plan.EditCount, buildMergedAssetIDsFromPages(plan, notePages))
	preserveUserRecheckDecisions(&meta, previous, exists, mode)

	if hasProtectedLocal {
		saved, swapErr := m.commitStagedItemSwap(itemDir, previous, true, meta, workDir, mode, forceOverwrite, relocatedPrevArtRels)
		if swapErr != nil {
			return swapErr
		}
		t.ItemKey = saved.ItemKey
		finalSaved = true
		return nil
	}

	saved, saveErr := m.lib.SaveItem(itemDir, meta)
	if saveErr != nil {
		return saveErr
	}
	t.ItemKey = saved.ItemKey
	finalSaved = true
	return nil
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
	workTask *Task,
	workDir string,
	previous library.ItemMetadata,
	exists bool,
	hasProtectedLocal bool,
	isConflict bool,
	forceOverwrite bool,
	plan WorkDownloadPlan,
	fallbackTitle string,
	fallbackPlainText string,
	imageIndexOffset int,
	refreshOncePlan func() (WorkDownloadPlan, error),
) (*library.ItemArticle, []library.MediaFile, []library.MissingRecord, []string, map[string]bool, error) {
	if plan.Article == nil {
		return nil, nil, nil, nil, nil, nil
	}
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
		coverMedia, cErr := m.stageOrUpgradeXImageSlot(
			ctx, workTask, workDir, previous, exists, hasProtectedLocal, !isConflict && prevCover != "", isConflict, forceOverwrite,
			"cover", "cover", prevCover, 0, 0, coverCandidates, plan.Article.CoverWidth, plan.Article.CoverHeight, coverIsDimensionless, plan.Transport, refreshCover,
		)
		if cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return nil, nil, nil, nil, nil, cErr
			}
			if hasProtectedLocal && (isConflict || forceOverwrite) && isDegradedSiteError(cErr) {
				return nil, nil, nil, nil, nil, wrapRemoteDegraded(cErr)
			}
			reason := "文章封面下载失败 (" + classifyDownloadError(cErr) + ")"
			missing = append(missing, library.MissingRecord{Item: "cover", Reason: reason})
			partialErrors = append(partialErrors, reason)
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
				imgMedia, imgErr := m.stageOrUpgradeXImageSlot(
					ctx, workTask, workDir, previous, exists, hasProtectedLocal, !isConflict && prevRel != "", isConflict, forceOverwrite,
					"image", prefix, prevRel, 0, 0, imgCandidates, blk.Width, blk.Height, false, plan.Transport, refreshImg,
				)
				if imgErr != nil {
					if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
						return nil, nil, nil, nil, nil, imgErr
					}
					if hasProtectedLocal && (isConflict || forceOverwrite) && isDegradedSiteError(imgErr) {
						return nil, nil, nil, nil, nil, wrapRemoteDegraded(imgErr)
					}
					reason := fmt.Sprintf("文章第 %02d 张内嵌图下载失败 (%s)", imgIdx, classifyDownloadError(imgErr))
					missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("article_image_%02d", imgIdx), Reason: reason})
					partialErrors = append(partialErrors, reason)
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

// stageOrUpgradeXImageSlot reuses a verified local X image or cover when no
// quality upgrade applies, or upgrades it safely via ShouldUpgradeLocalImageSlot
// and VerifyUpgradedImageNotDowngraded (preserving local V1 with real decoded
// dimensions on downgrade or non-stop network error).
func (m *Manager) stageOrUpgradeXImageSlot(
	ctx context.Context,
	t *Task,
	workDir string,
	previous library.ItemMetadata,
	exists bool,
	hasProtectedLocal bool,
	canReuseLocal bool,
	isConflict bool,
	forceOverwrite bool,
	role string,
	dstStem string,
	localRel string,
	localW, localH int,
	candidateURLs []string,
	plannedW, plannedH int,
	isCover bool,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, error) {
	return m.stageOrUpgradeXImageSlotGuarded(
		ctx, t, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, true,
		role, dstStem, localRel, localW, localH, candidateURLs, plannedW, plannedH, isCover, transport, refreshURLs,
	)
}

func (m *Manager) stageOrUpgradeXImageSlotGuarded(
	ctx context.Context,
	t *Task,
	workDir string,
	previous library.ItemMetadata,
	exists bool,
	hasProtectedLocal bool,
	canReuseLocal bool,
	isConflict bool,
	forceOverwrite bool,
	allowUpgrade bool,
	role string,
	dstStem string,
	localRel string,
	localW, localH int,
	candidateURLs []string,
	plannedW, plannedH int,
	isCover bool,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, error) {
	upgradeOpts := XImageSlotUpgradeOptions(previous.CacheStandardVersion, candidateURLs, isCover)
	if !hasProtectedLocal {
		return m.cacheSniffedImageWithUpgradeOpts(
			ctx, t, workDir, previous, exists, role, dstStem, candidateURLs, plannedW, plannedH, transport, refreshURLs, upgradeOpts,
		)
	}

	hasValidLocal := canReuseLocal && localRel != "" && mediaIsValid(previous, localRel)
	if !isConflict && !forceOverwrite && hasValidLocal {
		localMF, _ := findMediaFileByPath(previous.Media, localRel)
		localFull, _ := library.ResolveItemPath(previous.ItemDir, localRel)
		effLocalW := firstPositiveInt(localMF.Width, localW)
		effLocalH := firstPositiveInt(localMF.Height, localH)
		shouldUpgrade := allowUpgrade && ShouldUpgradeLocalImageSlot(
			localFull,
			localRel,
			localMF.Source,
			effLocalW,
			effLocalH,
			candidateURLs,
			plannedW,
			plannedH,
			upgradeOpts,
		)
		if !shouldUpgrade {
			if copied, rErr := copyXLocalImageToStage(previous, localRel, dstStem, role, workDir); rErr == nil {
				m.setFileProgress(t, role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
				return copied, nil
			}
		} else {
			imgMedia, imgErr := m.cacheSniffedImageWithUpgradeOpts(
				ctx, t, workDir, previous, false, role, dstStem, candidateURLs, plannedW, plannedH, transport, refreshURLs, upgradeOpts,
			)
			if imgErr == nil && imgMedia != nil {
				firstURL := ""
				if len(candidateURLs) > 0 {
					firstURL = candidateURLs[0]
				}
				newStagedFull, sErr := resolveStageOrItemPath(workDir, imgMedia.Path)
				if sErr == nil {
					if _, sz, sha, newW, newH, ok := VerifyUpgradedImageNotDowngradedForSite(
						site.X,
						localFull, effLocalW, effLocalH,
						newStagedFull, firstNonEmptyStr(imgMedia.Source, firstURL),
						plannedW, plannedH, false,
					); ok {
						imgMedia.Bytes = sz
						imgMedia.SHA256 = sha
						if newW > 0 {
							imgMedia.Width = newW
						}
						if newH > 0 {
							imgMedia.Height = newH
						}
						return imgMedia, nil
					}
					_ = os.Remove(newStagedFull)
				}
				if copied, rErr := copyXLocalImageToStage(previous, localRel, dstStem, role, workDir); rErr == nil {
					m.setFileProgress(t, role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
					return copied, nil
				}
			}
			if imgErr != nil && (isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil) {
				return nil, imgErr
			}
			if copied, rErr := copyXLocalImageToStage(previous, localRel, dstStem, role, workDir); rErr == nil {
				m.setFileProgress(t, role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
				return copied, nil
			}
			if imgErr != nil {
				return nil, imgErr
			}
		}
	}

	imgMedia, imgErr := m.cacheSniffedImageWithUpgradeOpts(
		ctx, t, workDir, previous, false, role, dstStem, candidateURLs, plannedW, plannedH, transport, refreshURLs, upgradeOpts,
	)
	if imgErr != nil && !forceOverwrite && canReuseLocal && localRel != "" && mediaIsValidOrLocallyModified(previous, localRel) && ctx.Err() == nil && !isStorageError(imgErr) && !isSiteStopError(imgErr) {
		if copied, rErr := copyLocalMediaToStageAllowModified(previous, localRel, dstStem, role, workDir); rErr == nil {
			if srcFull, sErr := library.ResolveItemPath(previous.ItemDir, localRel); sErr == nil {
				if dw, dh, ok := DecodeImageDimensions(srcFull); ok {
					copied.Width = dw
					copied.Height = dh
				}
			}
			m.setFileProgress(t, role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
			return copied, nil
		}
	}
	return imgMedia, imgErr
}

// xSingleVideoNeedsUpgrade checks whether a planned X single-video stream upgrades
// local video.mp4, additionally allowing same-resolution bitrate upgrades when
// legacy local.DouyinVideo.Bitrate == 0 (while preserving X nominal tier-cap bitrate).
func xSingleVideoNeedsUpgrade(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	if planUpgradesSingleVideo(local, plan) {
		return true
	}
	if local.DouyinVideo == nil || !mediaIsValid(local, "video.mp4") {
		return true
	}
	dv := local.DouyinVideo
	if dv.Bitrate == 0 && plan.Bitrate > 0 {
		localPixels := int64(dv.Width) * int64(dv.Height)
		planPixels := int64(plan.Width) * int64(plan.Height)
		if localPixels == planPixels {
			return true
		}
	}
	return false
}

// xNotePageVideoNeedsUpgrade checks whether a planned X mixed-post video page
// upgrades local NotePageRecord.VideoInfo, allowing legacy VideoInfo == nil and
// same-resolution upgrades when local.Bitrate == 0.
func xNotePageVideoNeedsUpgrade(local *library.DouyinVideoInfo, remote PlannedNotePage) bool {
	if local == nil {
		return true
	}
	if notePageVideoNeedsUpgrade(local, remote) {
		return true
	}
	if local.Bitrate == 0 && remote.Bitrate > 0 {
		remoteW, remoteH := remote.effectiveVideoDims()
		localPixels := int64(local.Width) * int64(local.Height)
		remotePixels := int64(remoteW) * int64(remoteH)
		if localPixels == remotePixels {
			return true
		}
	}
	return false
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
) (*library.MediaFile, string, error) {
	inSwapStage := isSwapStageDir(itemDir)
	if exists && !inSwapStage && mediaIsValid(previous, relPath) {
		for _, mf := range previous.Media {
			if mf.Path == relPath {
				if isGIF {
					mf.GIF = true
				}
				m.setFileProgress(t, "video", relPath, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				return &cp, "", nil
			}
		}
	}
	targetRel := relPath
	if inSwapStage {
		targetRel = stagedRelPath(relPath)
	}
	fullPath, err := library.ResolveItemPath(itemDir, targetRel)
	if err != nil {
		return nil, "", err
	}
	if !inSwapStage {
		if err := m.claimTaskFile(t, itemDir, relPath, fullPath); err != nil {
			return nil, "", err
		}
	} else if err := os.MkdirAll(filepath.Dir(fullPath), 0o700); err != nil {
		return nil, "", err
	}
	m.setFileProgress(t, "video", relPath, "downloading", 0, 0, 0)
	rawRel := targetRel + stageSuffix
	stagingPath := fullPath + stageSuffix
	if _, _, err := m.downloadWithTransportRefresh(ctx, transport, urls, stagingPath, "video", t, refreshURLs); err != nil {
		if ctx.Err() == nil && !fileOrPartExists(stagingPath) {
			m.removeTempTaskProgress(t, rawRel)
		}
		m.setFileProgress(t, "video", relPath, "failed", 0, 0, 0)
		return nil, "", err
	}
	m.setFileProgress(t, "video", relPath, "verifying", 0, 0, 0)
	summary, vErr := EnsureSingleMP4Context(ctx, stagingPath, float64(expectedDuration))
	if vErr != nil {
		if ctx.Err() == nil {
			_ = os.Remove(stagingPath)
			m.removeTempTaskProgress(t, rawRel)
			m.setFileProgress(t, "video", relPath, "failed", 0, 0, 0)
		}
		return nil, "", vErr
	}
	if err := ctx.Err(); err != nil {
		return nil, "", err
	}
	if err := os.Rename(stagingPath, fullPath); err != nil {
		return nil, "", err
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
	}, summaryPrimaryVideoCodec(summary), nil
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

func isXPageHLSOnly(page PlannedNotePage) bool {
	if page.HLSOnly {
		return true
	}
	mp4s, sawHLS := filterProgressiveXVideoURLs(page.VideoURLs)
	if len(mp4s) > 0 {
		return false
	}
	if sawHLS {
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
