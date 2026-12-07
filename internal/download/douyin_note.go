package download

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func (m *Manager) executeDouyinNoteTask(ctx context.Context, t *Task, plan WorkDownloadPlan, planner WorkPlanner) (result error) {
	previous, exists, itemDir, err := m.resolveDouyinItemDir(t, "dynamic", plan.AuthorUID, t.TargetID)
	if err != nil {
		return err
	}
	if exists {
		previous = withDerivedLocalMediaIDs(previous)
	}

	m.mu.Lock()
	cfg := m.dlSettings
	m.mu.Unlock()

	hasProtectedLocal := exists && localHasProtectedContent(previous)
	mode := effectiveConflictResolution(ctx, t.ConflictResolution, plan.ConflictResolution)
	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, plan.ForceOverwrite)
	isConflict := false
	if hasProtectedLocal {
		notice, conflict, degErr := classifyWorkPlanVsLocalWithMode(previous, plan, t.ItemKey, t.TargetID, t, mode, forceOverwrite, cfg, m.nowUTC())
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

	title := firstNonEmptyStr(plan.Title, plan.Desc, t.Title, "抖音图文 "+t.TargetID)
	desc := plan.Desc
	if hasProtectedLocal && !isConflict && !forceOverwrite {
		title = preserveMonotonicText(previous.Title, title, false)
		prevDesc := previous.Desc
		if library.IsSyntheticPlaceholderText("douyin", t.TargetID, prevDesc) {
			prevDesc = ""
		}
		desc = preserveMonotonicText(prevDesc, desc, false)
	}
	canonicalURL := firstNonEmptyStr(sanitizeStoredURL(plan.CanonicalURL), "https://www.douyin.com/note/"+t.TargetID)
	t.Title = title
	t.AuthorName = firstNonEmptyStr(plan.AuthorName, t.AuthorName)
	t.AuthorFace = sanitizeStoredURL(firstNonEmptyStr(plan.AuthorFace, t.AuthorFace))
	if len(plan.CoverURLs) > 0 {
		t.CoverURL = sanitizeStoredURL(plan.CoverURLs[0])
	}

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
	finalSaved := false

	defer func() {
		if result == nil || finalSaved || hasProtectedLocal {
			return
		}
		if !isSiteStopError(result) {
			missing = append(missing, library.MissingRecord{
				Item:   "note",
				Reason: "图文缓存尚未完成 (" + classifyDownloadError(result) + ")",
			})
		}
		partialMeta := library.ItemMetadata{
			Version:     1,
			ID:          "dynamic:" + t.TargetID,
			Site:        "douyin",
			Kind:        "dynamic",
			Status:      "partial",
			Title:       title,
			Desc:        plan.Desc,
			Text:        plan.Desc,
			Links:       buildSiteItemLinks(plan.Links, previous.Links),
			DynamicType: "draw",
			TypeLabel:   "图文",
			URL:         canonicalURL,
			PubTs:       plan.PubTs,
			CachedAt:    previous.CachedAt,
			Author: library.ItemAuthor{
				Site:     "douyin",
				UID:      plan.AuthorUID,
				UniqueID: plan.AuthorUniqueID,
				Name:     t.AuthorName,
				Face:     t.AuthorFace,
			},
			Media:     mergeMediaFiles(previous.Media, mediaFiles),
			NotePages: notePages,
			Missing:   missing,
			Via:       m.douyinItemVia(t, previous, exists, itemDir),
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

	// Share a single plan refresh across every file in this note so expiring URLs
	// trigger at most one PlanWorkDownload API call for the whole note.
	refreshOncePlan := m.makeSinglePlanRefresher(ctx, t.TargetID, planner)

	// Optional cover.<ext> when explicitly provided.
	allowNoteCoverUpgrade := !(hasProtectedLocal && !isConflict && !forceOverwrite && mode == "" && library.ItemHasMissingMediaIDs(previous))
	if cfg.SaveCover && len(plan.CoverURLs) > 0 {
		localCoverPath := ""
		for _, mf := range previous.Media {
			if mf.Role == "cover" && mediaIsValid(previous, mf.Path) {
				localCoverPath = mf.Path
				break
			}
		}
		refreshCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			return fresh.CoverURLs, nil
		})
		if coverMedia, cErr := m.stageOrUpgradeDouyinImageSlotGuarded(
			ctx, workTask, workDir, previous, exists, hasProtectedLocal, localCoverPath != "", isConflict, forceOverwrite, allowNoteCoverUpgrade,
			"cover", "cover", localCoverPath, 0, 0, plan.CoverURLs, 0, 0, plan.Transport, refreshCover,
		); cErr != nil {
			if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
				return cErr
			}
			missing = append(missing, library.MissingRecord{
				Item:   "cover",
				Reason: "封面保存失败 (" + classifyDownloadError(cErr) + ")",
			})
		} else if coverMedia != nil {
			mediaFiles = append(mediaFiles, *coverMedia)
		}
	}

	// DEC-102: When remote deleted some pages while leaving remaining pages unchanged
	// in order, keep each matched remote page at its original local slot index so
	// shifted pages never overwrite author-deleted local files.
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

	// Process ordered pages 1..N.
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
		if pageKind == "" {
			if len(page.VideoURLs) > 0 || len(page.OriginalURLs) > 0 {
				pageKind = "live_photo"
			} else {
				pageKind = "image"
			}
		}

		switch pageKind {
		case "image":
			refreshImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
				if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
					return p.ImageURLs, nil
				}
				return nil, nil
			})
			imgMedia, imgErr := m.stageOrUpgradeDouyinImageSlotGuarded(
				ctx, workTask, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, !unverifiedLocalSlot,
				"image", prefix, reusableLP.Image, reusableLP.Width, reusableLP.Height, page.ImageURLs, page.Width, page.Height, plan.Transport, refreshImg,
			)
			if imgErr != nil {
				if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
					return imgErr
				}
				if hasProtectedLocal && (isConflict || forceOverwrite) && isDegradedSiteError(imgErr) {
					return wrapRemoteDegraded(imgErr)
				}
				reason := fmt.Sprintf("第 %02d 页图片下载失败 (%s)", pageIdx, classifyDownloadError(imgErr))
				missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: reason})
				partialErrors = append(partialErrors, reason)
				notePages = append(notePages, library.NotePageRecord{Index: pageIdx, Kind: "image", MediaID: cleanPageMediaID, Width: page.Width, Height: page.Height})
				continue
			}
			mediaFiles = append(mediaFiles, *imgMedia)
			notePages = append(notePages, library.NotePageRecord{
				Index:   pageIdx,
				Kind:    "image",
				MediaID: cleanPageMediaID,
				Image:   imgMedia.Path,
				Width:   firstPositiveInt(imgMedia.Width, page.Width),
				Height:  firstPositiveInt(imgMedia.Height, page.Height),
			})

		case "live_photo", "motion":
			refreshImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
				if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
					return p.ImageURLs, nil
				}
				return nil, nil
			})
			imgMedia, imgErr := m.stageOrUpgradeDouyinImageSlotGuarded(
				ctx, workTask, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, !unverifiedLocalSlot,
				"image", prefix, reusableLP.Image, reusableLP.Width, reusableLP.Height, page.ImageURLs, page.Width, page.Height, plan.Transport, refreshImg,
			)
			if imgErr != nil {
				if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
					return imgErr
				}
				if hasProtectedLocal && (isConflict || forceOverwrite) && isDegradedSiteError(imgErr) {
					return wrapRemoteDegraded(imgErr)
				}
				reason := fmt.Sprintf("第 %02d 页实况静帧下载失败 (%s)", pageIdx, classifyDownloadError(imgErr))
				missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d", pageIdx), Reason: reason})
				partialErrors = append(partialErrors, reason)
				notePages = append(notePages, library.NotePageRecord{Index: pageIdx, Kind: "motion", MediaID: cleanPageMediaID, Width: page.Width, Height: page.Height, Duration: page.DurationSec})
				continue
			}

			motionRel := fmt.Sprintf("images/%02d_live.mp4", pageIdx)
			motionMedia, motionInfo, mErr := m.cacheDouyinNotePageVideoGuarded(
				ctx, workTask, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, !unverifiedLocalSlot,
				"motion", motionRel, reusableLP.Motion, reusableLP, page, pageIdx, i, cleanPageMediaID, plan.Transport, planner, refreshOncePlan,
			)
			rec := library.NotePageRecord{
				Index:    pageIdx,
				Kind:     "motion",
				MediaID:  cleanPageMediaID,
				Image:    imgMedia.Path,
				Width:    firstPositiveInt(imgMedia.Width, page.Width),
				Height:   firstPositiveInt(imgMedia.Height, page.Height),
				Duration: page.DurationSec,
			}
			if mErr != nil {
				if isSiteStopError(mErr) || isStorageError(mErr) || ctx.Err() != nil {
					return mErr
				}
				if hasProtectedLocal && (isConflict || forceOverwrite) && isDegradedSiteError(mErr) {
					return wrapRemoteDegraded(mErr)
				}
				reason := fmt.Sprintf("第 %02d 页实况视频下载失败 (%s)", pageIdx, classifyDownloadError(mErr))
				missing = append(missing, library.MissingRecord{Item: motionRel, Reason: reason})
				partialErrors = append(partialErrors, reason)
			} else if motionMedia != nil {
				imgMedia.Motion = motionMedia.Path
				rec.Motion = motionMedia.Path
				if motionMedia.Duration > 0 {
					rec.Duration = motionMedia.Duration
				}
				rec.VideoInfo = motionInfo
				mediaFiles = append(mediaFiles, *motionMedia)
			}
			mediaFiles = append(mediaFiles, *imgMedia)
			notePages = append(notePages, rec)

		case "video":
			var coverRel string
			if len(page.ImageURLs) > 0 {
				refreshPageCover := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return p.ImageURLs, nil
					}
					return nil, nil
				})
				// Video-page covers use 0,0 fallback/planned dims (matching single-video
				// covers) so reusableLP.Width/Height (video dims) never pollutes cover
				// upgrade checks or triggers pixel-mismatch loops on smaller covers.
				coverMedia, cErr := m.stageOrUpgradeDouyinImageSlotGuarded(
					ctx, workTask, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, !unverifiedLocalSlot,
					"image", prefix, reusableLP.Cover, 0, 0, page.ImageURLs, 0, 0, plan.Transport, refreshPageCover,
				)
				if cErr != nil {
					if isSiteStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
						return cErr
					}
					reason := fmt.Sprintf("第 %02d 页视频封面下载失败 (%s)", pageIdx, classifyDownloadError(cErr))
					missing = append(missing, library.MissingRecord{Item: fmt.Sprintf("page_%02d.cover", pageIdx), Reason: reason})
					partialErrors = append(partialErrors, reason)
				} else if coverMedia != nil {
					coverRel = coverMedia.Path
					mediaFiles = append(mediaFiles, *coverMedia)
				}
			}

			videoRel := fmt.Sprintf("images/%02d.mp4", pageIdx)
			vidMedia, vidInfo, vErr := m.cacheDouyinNotePageVideoGuarded(
				ctx, workTask, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, !unverifiedLocalSlot,
				"video", videoRel, reusableLP.Video, reusableLP, page, pageIdx, i, cleanPageMediaID, plan.Transport, planner, refreshOncePlan,
			)
			vidW, vidH := page.effectiveVideoDims()
			rec := library.NotePageRecord{
				Index:    pageIdx,
				Kind:     "video",
				MediaID:  cleanPageMediaID,
				Cover:    coverRel,
				Width:    vidW,
				Height:   vidH,
				Duration: page.DurationSec,
			}
			if vErr != nil {
				if isSiteStopError(vErr) || isStorageError(vErr) || ctx.Err() != nil {
					return vErr
				}
				if hasProtectedLocal && (isConflict || forceOverwrite) && isDegradedSiteError(vErr) {
					return wrapRemoteDegraded(vErr)
				}
				reason := fmt.Sprintf("第 %02d 页视频下载失败 (%s)", pageIdx, classifyDownloadError(vErr))
				missing = append(missing, library.MissingRecord{Item: videoRel, Reason: reason})
				partialErrors = append(partialErrors, reason)
			} else if vidMedia != nil {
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
				if vidInfo != nil {
					if vidInfo.Width > 0 {
						rec.Width = vidInfo.Width
					}
					if vidInfo.Height > 0 {
						rec.Height = vidInfo.Height
					}
					rec.VideoInfo = vidInfo
				}
				mediaFiles = append(mediaFiles, *vidMedia)
			}
			notePages = append(notePages, rec)

		default:
			// Unrecognized page kind ("unknown"): keep available image, record unknownKind + missing, never fail whole item.
			var savedImg string
			var savedW, savedH int
			if len(page.ImageURLs) > 0 {
				refreshUnknownImg := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
					if p, ok := findPlannedPage(fresh.Pages, remotePageIdx, i); ok {
						return p.ImageURLs, nil
					}
					return nil, nil
				})
				if imgMedia, imgErr := m.cacheDouyinSniffedImage(ctx, workTask, workDir, previous, exists && !hasProtectedLocal, "image", prefix, page.ImageURLs, page.Width, page.Height, plan.Transport, refreshUnknownImg); imgErr != nil {
					if isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil {
						return imgErr
					}
				} else if imgMedia != nil {
					savedImg = imgMedia.Path
					savedW, savedH = imgMedia.Width, imgMedia.Height
					mediaFiles = append(mediaFiles, *imgMedia)
				}
			}
			unkTag := firstNonEmptyStr(page.UnknownKind, pageKind, "unknown")
			reason := firstNonEmptyStr(page.UnknownReason, fmt.Sprintf("第 %02d 页包含暂未识别的页面类型 (%s)，已保留可用图片", pageIdx, unkTag))
			missing = append(missing, library.MissingRecord{
				Item:   fmt.Sprintf("page_%02d", pageIdx),
				Reason: reason,
			})
			notePages = append(notePages, library.NotePageRecord{
				Index:       pageIdx,
				Kind:        "unknown",
				MediaID:     cleanPageMediaID,
				UnknownKind: unkTag,
				Image:       savedImg,
				Width:       firstPositiveInt(savedW, page.Width),
				Height:      firstPositiveInt(savedH, page.Height),
			})
		}
	}

	// Process background music if present on the note (preserving verified local music monotonically when same ID!).
	var musicInfo *library.MusicInfo
	if plan.Music != nil {
		musicCover := ""
		if len(plan.Music.CoverURLs) > 0 {
			musicCover = sanitizeStoredURL(plan.Music.CoverURLs[0])
		}
		musicInfo = &library.MusicInfo{
			ID:       plan.Music.ID,
			Title:    plan.Music.Title,
			Author:   plan.Music.Author,
			Duration: plan.Music.DurationSec,
			Cover:    musicCover,
			Original: plan.Music.Original,
		}
		sameMusic := !forceOverwrite && previous.Music != nil && previous.Music.File != "" && mediaIsValid(previous, previous.Music.File) &&
			(!isConflict || (previous.Music.ID != "" && plan.Music.ID == previous.Music.ID))
		if len(plan.Music.PlayURLs) == 0 {
			if hasProtectedLocal && sameMusic {
				if copied, rErr := copyLocalMediaToStageAs(previous, previous.Music.File, previous.Music.File, "audio", workDir); rErr == nil {
					musicInfo.File = copied.Path
					mediaFiles = append(mediaFiles, *copied)
				}
			}
			if musicInfo.File == "" {
				missing = append(missing, library.MissingRecord{
					Item:   "music",
					Reason: "配乐无可用地址（版权或地区限制）",
				})
			}
		} else if hasProtectedLocal && !isConflict && sameMusic {
			if copied, rErr := copyLocalMediaToStageAs(previous, previous.Music.File, previous.Music.File, "audio", workDir); rErr == nil {
				musicInfo.File = copied.Path
				mediaFiles = append(mediaFiles, *copied)
			}
		} else {
			refreshMusic := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
				if fresh.Music != nil {
					return fresh.Music.PlayURLs, nil
				}
				return nil, nil
			})
			musicTransport := plan.Transport
			musicTransport.PublicRedirects = true
			musicMedia, mErr := m.cacheDouyinSniffedAudio(ctx, workTask, workDir, previous, exists && !hasProtectedLocal, "music", plan.Music.PlayURLs, plan.Music.DurationSec, musicTransport, refreshMusic)
			if mErr != nil && hasProtectedLocal && !forceOverwrite && previous.Music != nil && previous.Music.File != "" &&
				(!isConflict || (previous.Music.ID != "" && plan.Music.ID == previous.Music.ID)) &&
				mediaIsValidOrLocallyModified(previous, previous.Music.File) && ctx.Err() == nil && !isStorageError(mErr) {
				if copied, rErr := copyLocalMediaToStageAllowModified(previous, previous.Music.File, previous.Music.File, "audio", workDir); rErr == nil {
					musicMedia, mErr = copied, nil
				}
			}
			if mErr != nil {
				if isSiteStopError(mErr) || isStorageError(mErr) || ctx.Err() != nil {
					return mErr
				}
				reason := musicFailureReason(mErr)
				missing = append(missing, library.MissingRecord{
					Item:   "music",
					Reason: reason,
				})
				partialErrors = append(partialErrors, reason)
			} else if musicMedia != nil {
				musicInfo.File = musicMedia.Path
				mediaFiles = append(mediaFiles, *musicMedia)
			}
		}
	} else if hasProtectedLocal && !isConflict && !forceOverwrite && previous.Music != nil && previous.Music.File != "" && mediaIsValid(previous, previous.Music.File) {
		cp := *previous.Music
		if copied, rErr := copyLocalMediaToStageAs(previous, previous.Music.File, previous.Music.File, "audio", workDir); rErr == nil {
			cp.File = copied.Path
			musicInfo = &cp
			mediaFiles = append(mediaFiles, *copied)
		}
	}

	if hasProtectedLocal && (isConflict || forceOverwrite) && len(partialErrors) > 0 {
		return wrapRemoteDegradedMsg(fmt.Sprintf("新版部分媒体下载失败，已保留本地原文件 (%s)", strings.Join(partialErrors, "; ")))
	}

	status := "complete"
	if len(missing) > 0 || len(partialErrors) > 0 {
		status = "partial"
		t.Status = "partial"
		t.ErrorMessage = summarizeMissingReasons(missing)
	}

	if isPureMediaDeletion {
		mediaFiles, notePages = preserveUnmatchedLocalPagesForPureDeletion(itemDir, workDir, previous, matchedLocalIdxSet, mediaFiles, notePages)
	}
	mediaFiles, notePages = preserveValidPreviousImagesForStage(itemDir, workDir, previous, exists && !isConflict && !forceOverwrite && mode == "", mediaFiles, notePages)

	var prevLinks []library.ItemLink
	if exists && !isConflict && !forceOverwrite {
		prevLinks = previous.Links
	}
	meta := library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:" + t.TargetID,
		Site:        "douyin",
		Kind:        "dynamic",
		Status:      status,
		Title:       title,
		Desc:        desc,
		Text:        desc,
		Links:       buildSiteItemLinks(plan.Links, prevLinks),
		DynamicType: "draw",
		TypeLabel:   "图文",
		URL:         canonicalURL,
		PubTs:       plan.PubTs,
		CachedAt:    previous.CachedAt,
		Author: library.ItemAuthor{
			Site:     "douyin",
			UID:      plan.AuthorUID,
			UniqueID: plan.AuthorUniqueID,
			Name:     t.AuthorName,
			Face:     t.AuthorFace,
		},
		Media:        mediaFiles,
		NotePages:    notePages,
		Music:        musicInfo,
		Missing:      missing,
		DirectCached: true,
		Via:          m.douyinItemVia(t, previous, exists, itemDir),
	}
	stampCacheStandardAndAssets(&meta, plan.EditTs, plan.EditCount, buildMergedAssetIDsFromPages(plan, notePages))
	preserveUserRecheckDecisions(&meta, previous, exists, mode)

	if hasProtectedLocal {
		saved, sErr := m.commitStagedItemSwap(itemDir, previous, true, meta, workDir, mode, forceOverwrite)
		if sErr != nil {
			return sErr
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

func findMediaFileByPath(media []library.MediaFile, rel string) (library.MediaFile, bool) {
	for _, mf := range media {
		if mf.Path == rel {
			return mf, true
		}
	}
	return library.MediaFile{}, false
}

func firstPositiveInt(vals ...int) int {
	for _, v := range vals {
		if v > 0 {
			return v
		}
	}
	return 0
}

func douyinImageSlotUpgradeOptions(localStd int, candidateURLs []string) ImageSlotUpgradeOptions {
	return ImageSlotUpgradeOptions{
		LocalCacheStandardVersion:  localStd,
		TargetCacheStandardVersion: library.DouyinCacheStandardVersion,
		UpgradeCandidate: func(localPath, localSource string) bool {
			return site.DouyinImageSlotHasUpgrade(localPath, localSource, candidateURLs)
		},
	}
}

// stageOrUpgradeDouyinImageSlot reuses a verified local Douyin image/cover when
// no quality upgrade applies, or upgrades it safely using ShouldUpgradeLocalImageSlot
// and VerifyUpgradedImageNotDowngraded (falling back to the verified local file
// on network error or resolution downgrade).
func (m *Manager) stageOrUpgradeDouyinImageSlot(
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
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, error) {
	return m.stageOrUpgradeDouyinImageSlotGuarded(
		ctx, t, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, true,
		role, dstStem, localRel, localW, localH, candidateURLs, plannedW, plannedH, transport, refreshURLs,
	)
}

func (m *Manager) stageOrUpgradeDouyinImageSlotGuarded(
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
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, error) {
	if !hasProtectedLocal {
		return m.cacheDouyinSniffedImage(ctx, t, workDir, previous, exists, role, dstStem, candidateURLs, plannedW, plannedH, transport, refreshURLs)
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
			douyinImageSlotUpgradeOptions(previous.CacheStandardVersion, candidateURLs),
		)
		if !shouldUpgrade {
			if copied, rErr := copyLocalMediaToStageAs(previous, localRel, dstStem, role, workDir); rErr == nil {
				return copied, nil
			}
		} else {
			imgMedia, imgErr := m.cacheDouyinSniffedImage(ctx, t, workDir, previous, false, role, dstStem, candidateURLs, plannedW, plannedH, transport, refreshURLs)
			if imgErr == nil && imgMedia != nil {
				firstURL := ""
				if len(candidateURLs) > 0 {
					firstURL = candidateURLs[0]
				}
				newStagedFull, sErr := stagedFullPath(workDir, imgMedia.Path)
				if sErr == nil {
					if _, sz, sha, newW, newH, ok := VerifyUpgradedImageNotDowngradedForSite(site.Douyin, localFull, effLocalW, effLocalH, newStagedFull, firstURL, plannedW, plannedH, false); ok {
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
				if copied, rErr := copyLocalMediaToStageAs(previous, localRel, dstStem, role, workDir); rErr == nil {
					m.setFileProgress(t, role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
					return copied, nil
				}
			}
			if imgErr != nil && (isSiteStopError(imgErr) || isStorageError(imgErr) || ctx.Err() != nil) {
				return nil, imgErr
			}
			if copied, rErr := copyLocalMediaToStageAs(previous, localRel, dstStem, role, workDir); rErr == nil {
				m.setFileProgress(t, role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
				return copied, nil
			}
			if imgErr != nil {
				return nil, imgErr
			}
		}
	}

	imgMedia, imgErr := m.cacheDouyinSniffedImage(ctx, t, workDir, previous, false, role, dstStem, candidateURLs, plannedW, plannedH, transport, refreshURLs)
	if imgErr != nil && !forceOverwrite && canReuseLocal && localRel != "" && mediaIsValidOrLocallyModified(previous, localRel) && ctx.Err() == nil && !isStorageError(imgErr) && !isSiteStopError(imgErr) {
		if copied, rErr := copyLocalMediaToStageAllowModified(previous, localRel, dstStem, role, workDir); rErr == nil {
			m.setFileProgress(t, role, copied.Path, "completed", copied.Bytes, copied.Bytes, 0)
			return copied, nil
		}
	}
	return imgMedia, imgErr
}

// cacheDouyinNotePageVideo handles both Live Photo motion clips (role="motion")
// and mixed-note video pages (role="video"), attempting guarded OriginalURLs
// before VideoURLs, applying unified notePageVideoNeedsUpgrade, and always
// populating NotePageRecord.VideoInfo (including OriginalState anti-loop tracking).
func (m *Manager) cacheDouyinNotePageVideo(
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
	relPath string,
	reusablePath string,
	reusableLP library.NotePageRecord,
	page PlannedNotePage,
	pageIdx int,
	sliceIdx int,
	cleanPageMediaID string,
	transport site.MediaTransportSpec,
	planner WorkPlanner,
	refreshOncePlan func() (WorkDownloadPlan, error),
) (*library.MediaFile, *library.DouyinVideoInfo, error) {
	return m.cacheDouyinNotePageVideoGuarded(
		ctx, t, workDir, previous, exists, hasProtectedLocal, canReuseLocal, isConflict, forceOverwrite, true,
		role, relPath, reusablePath, reusableLP, page, pageIdx, sliceIdx, cleanPageMediaID, transport, planner, refreshOncePlan,
	)
}

func (m *Manager) cacheDouyinNotePageVideoGuarded(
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
	relPath string,
	reusablePath string,
	reusableLP library.NotePageRecord,
	page PlannedNotePage,
	pageIdx int,
	sliceIdx int,
	cleanPageMediaID string,
	transport site.MediaTransportSpec,
	planner WorkPlanner,
	refreshOncePlan func() (WorkDownloadPlan, error),
) (*library.MediaFile, *library.DouyinVideoInfo, error) {
	inSwapStage := isSwapStageDir(workDir)
	hasValidLocal := hasProtectedLocal && canReuseLocal && reusablePath != "" && mediaIsValid(previous, reusablePath)
	vidW, vidH := page.effectiveVideoDims()

	now := m.nowUTC()
	needsUpgrade := false
	if hasValidLocal && allowUpgrade {
		if reusableLP.VideoInfo != nil {
			needsUpgrade = notePageVideoNeedsUpgradeAt("", "", reusableLP.VideoInfo, page, true, now)
		} else if previous.CacheStandardVersion < library.DouyinCacheStandardVersion {
			var localPixels int64
			if role == "video" {
				localPixels = int64(reusableLP.Width) * int64(reusableLP.Height)
			} else if mf, ok := findMediaFileByPath(previous.Media, reusablePath); ok {
				localPixels = int64(mf.Width) * int64(mf.Height)
			}
			remotePixels := int64(vidW) * int64(vidH)
			needsUpgrade = len(page.OriginalURLs) > 0 ||
				(role == "motion" && len(page.VideoURLs) > 0) ||
				(localPixels > 0 && remotePixels > localPixels)
		}
	}

	buildReusedInfo := func(copied *library.MediaFile, origFailReason string, origTransientFailed bool) *library.DouyinVideoInfo {
		if reusableLP.VideoInfo != nil {
			cp := *reusableLP.VideoInfo
			cp.File = copied.Path
			if cleanPageMediaID != "" {
				cp.MediaID = cleanPageMediaID
			}
			if origFailReason != "" {
				applyDouyinOriginalUnavailable(&cp, reusableLP.VideoInfo, origFailReason, m.nowUTC())
			} else if origTransientFailed {
				refreshDouyinOriginalRetryBackoffOnTransientFailure(&cp, reusableLP.VideoInfo, m.nowUTC())
			}
			return &cp
		}
		var fallbackLPW, fallbackLPH int
		if role == "video" {
			fallbackLPW, fallbackLPH = reusableLP.Width, reusableLP.Height
		}
		vi := &library.DouyinVideoInfo{
			MediaID:      cleanPageMediaID,
			File:         copied.Path,
			Gear:         page.Gear,
			QualityName:  page.QualityName,
			Codec:        page.Codec,
			DynamicRange: page.DynamicRange,
			Width:        firstPositiveInt(copied.Width, fallbackLPW, vidW),
			Height:       firstPositiveInt(copied.Height, fallbackLPH, vidH),
			FPS:          page.FPS,
			Bitrate:      page.Bitrate,
		}
		if origFailReason != "" {
			applyDouyinOriginalUnavailable(vi, nil, origFailReason, m.nowUTC())
		}
		return vi
	}

	if hasValidLocal && !isConflict && !forceOverwrite && !needsUpgrade {
		if copied, rErr := copyLocalMediaToStageAs(previous, reusablePath, relPath, role, workDir); rErr == nil {
			m.setFileProgress(t, role, relPath, "completed", copied.Bytes, copied.Bytes, 0)
			return copied, buildReusedInfo(copied, "", false), nil
		}
	}

	// Non-swap-stage existing local valid file reuse when no upgrade applies.
	if !inSwapStage && !forceOverwrite && exists && mediaIsValid(previous, relPath) {
		var prevVI *library.DouyinVideoInfo
		for _, lp := range previous.NotePages {
			if (role == "motion" && lp.Motion == relPath) || (role == "video" && lp.Video == relPath) {
				prevVI = lp.VideoInfo
				break
			}
		}
		if prevVI == nil || !notePageVideoNeedsUpgradeAt("", "", prevVI, page, true, now) {
			for _, mf := range previous.Media {
				if mf.Path == relPath {
					m.setFileProgress(t, role, relPath, "completed", mf.Bytes, mf.Bytes, 0)
					cp := mf
					var vi *library.DouyinVideoInfo
					if prevVI != nil {
						vcp := *prevVI
						vi = &vcp
					} else {
						vi = &library.DouyinVideoInfo{
							MediaID:      cleanPageMediaID,
							File:         relPath,
							Gear:         page.Gear,
							QualityName:  page.QualityName,
							Codec:        page.Codec,
							DynamicRange: page.DynamicRange,
							Width:        firstPositiveInt(cp.Width, vidW),
							Height:       firstPositiveInt(cp.Height, vidH),
							FPS:          page.FPS,
							Bitrate:      page.Bitrate,
						}
					}
					return &cp, vi, nil
				}
			}
		}
	}

	original := false
	originalFailReason := ""
	originalTransientFailed := false
	var origSummary MuxTrackSummary
	if len(page.OriginalURLs) > 0 {
		writeRel := relPath
		if inSwapStage {
			writeRel = stagedRelPath(relPath)
		}
		dstFull, pErr := library.ResolveItemPath(workDir, writeRel)
		if pErr != nil {
			return nil, nil, pErr
		}
		if err := m.claimTaskFile(t, workDir, writeRel, dstFull); err != nil {
			return nil, nil, err
		}
		refreshOrig := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
			remoteIdx := page.Index
			if remoteIdx <= 0 {
				remoteIdx = sliceIdx + 1
			}
			if p, ok := findPlannedPage(fresh.Pages, remoteIdx, sliceIdx); ok && len(p.OriginalURLs) > 0 {
				return p.OriginalURLs, nil
			}
			return nil, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "原画地址已不可用"}
		})
		s, oErr := m.cacheDouyinOriginalFile(
			ctx, t, role, page.OriginalURLs, len(page.VideoURLs) > 0,
			page.DurationSec, vidW, vidH, page.ExpectedSize, page.Bitrate,
			transport, refreshOrig, writeRel, dstFull,
		)
		switch {
		case oErr == nil:
			origSummary, original = s, true
		case ctx.Err() != nil || site.IsRoundStop(oErr) || isStorageError(oErr):
			m.setFileProgress(t, role, relPath, "failed", 0, 0, 0)
			return nil, nil, oErr
		default:
			originalFailReason = classifyDouyinOriginalError(oErr)
			if originalFailReason == "" {
				originalTransientFailed = true
			}
		}
	}

	if original {
		dur := int(math.Round(origSummary.DurationSec))
		if dur <= 0 {
			dur = page.DurationSec
		}
		w := firstPositiveInt(origSummary.Width, vidW)
		h := firstPositiveInt(origSummary.Height, vidH)
		var br int64
		if origSummary.DurationSec > 0 {
			br = int64(float64(origSummary.FileBytes*8) / origSummary.DurationSec)
		}
		mf := &library.MediaFile{
			Role:     role,
			Path:     relPath,
			Bytes:    origSummary.FileBytes,
			SHA256:   origSummary.SHA256,
			Width:    w,
			Height:   h,
			Duration: dur,
		}
		vi := &library.DouyinVideoInfo{
			MediaID:      cleanPageMediaID,
			File:         relPath,
			Gear:         douyinOriginalGear,
			QualityName:  douyinOriginalQuality,
			Codec:        firstNonEmptyStr(summaryPrimaryVideoCodec(origSummary), page.Codec),
			DynamicRange: page.DynamicRange,
			Width:        w,
			Height:       h,
			FPS:          origSummary.FPS,
			Bitrate:      br,
		}
		m.setFileProgress(t, role, relPath, "completed", origSummary.FileBytes, origSummary.FileBytes, 0)
		return mf, vi, nil
	}

	// If OriginalURLs failed/regressed and local already has the same or better transcoded tier,
	// reuse the verified local clip and record OriginalState="unavailable" to prevent retry loops.
	if hasValidLocal && !isConflict && !forceOverwrite && reusableLP.VideoInfo != nil {
		localPixels := int64(reusableLP.VideoInfo.Width) * int64(reusableLP.VideoInfo.Height)
		pagePixels := int64(vidW) * int64(vidH)
		sameOrLower := pagePixels <= localPixels &&
			!(pagePixels == localPixels && reusableLP.VideoInfo.Bitrate > 0 && page.Bitrate > reusableLP.VideoInfo.Bitrate) &&
			!(pagePixels == localPixels && reusableLP.VideoInfo.FPS > 0 && page.FPS > reusableLP.VideoInfo.FPS)
		if sameOrLower {
			if copied, rErr := copyLocalMediaToStageAs(previous, reusablePath, relPath, role, workDir); rErr == nil {
				m.setFileProgress(t, role, relPath, "completed", copied.Bytes, copied.Bytes, 0)
				return copied, buildReusedInfo(copied, originalFailReason, originalTransientFailed), nil
			}
		}
	}

	refreshPageVideo := makeOnceURLRefresher(refreshOncePlan, func(fresh WorkDownloadPlan) ([]string, error) {
		remoteIdx := page.Index
		if remoteIdx <= 0 {
			remoteIdx = sliceIdx + 1
		}
		if p, ok := findPlannedPage(fresh.Pages, remoteIdx, sliceIdx); ok {
			return p.VideoURLs, nil
		}
		return nil, nil
	})
	media, vErr := m.cacheDouyinSingleMP4(ctx, t, workDir, previous, exists && !hasProtectedLocal, role, relPath, page.VideoURLs, page.NeedSetToken, page.DurationSec, vidW, vidH, transport, planner, refreshPageVideo)
	if vErr != nil {
		if hasProtectedLocal && canReuseLocal && reusablePath != "" && mediaIsValidOrLocallyModified(previous, reusablePath) && !forceOverwrite && ctx.Err() == nil && !isStorageError(vErr) && !isSiteStopError(vErr) {
			if copied, rErr := copyLocalMediaToStageAllowModified(previous, reusablePath, relPath, role, workDir); rErr == nil {
				m.setFileProgress(t, role, relPath, "completed", copied.Bytes, copied.Bytes, 0)
				return copied, buildReusedInfo(copied, originalFailReason, originalTransientFailed), nil
			}
		}
		return nil, nil, vErr
	}

	vi := &library.DouyinVideoInfo{
		MediaID:      cleanPageMediaID,
		File:         media.Path,
		Gear:         page.Gear,
		QualityName:  page.QualityName,
		Codec:        page.Codec,
		DynamicRange: page.DynamicRange,
		Width:        firstPositiveInt(media.Width, vidW),
		Height:       firstPositiveInt(media.Height, vidH),
		FPS:          page.FPS,
		Bitrate:      page.Bitrate,
	}
	if originalFailReason != "" {
		applyDouyinOriginalUnavailable(vi, reusableLP.VideoInfo, originalFailReason, m.nowUTC())
	} else if originalTransientFailed {
		refreshDouyinOriginalRetryBackoffOnTransientFailure(vi, reusableLP.VideoInfo, m.nowUTC())
	} else if reusableLP.VideoInfo != nil && len(page.OriginalURLs) == 0 {
		copyDouyinOriginalState(vi, reusableLP.VideoInfo)
	}
	return media, vi, nil
}

func (m *Manager) cacheDouyinSniffedImage(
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
	return m.cacheSniffedImageWithUpgradeOpts(
		ctx, t, itemDir, previous, exists, role, relStem, urls, width, height, transport, refreshURLs,
		douyinImageSlotUpgradeOptions(previous.CacheStandardVersion, urls),
	)
}

func (m *Manager) cacheSniffedImageWithUpgradeOpts(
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
	upgradeOpts ImageSlotUpgradeOptions,
) (*library.MediaFile, error) {
	inSwapStage := isSwapStageDir(itemDir)
	siteID := transport.Site
	if siteID == "" {
		siteID = effectiveImageSiteID(t, previous)
	}
	firstURL := ""
	if len(urls) > 0 {
		firstURL = urls[0]
	}
	var upgradeFrom *library.MediaFile
	var upgradeFromFull string
	var quarantined *quarantinedImageSlot
	committed := false
	defer func() {
		if quarantined != nil && !committed {
			quarantined.Restore()
		}
	}()
	if !inSwapStage {
		kept, suspected, ok := m.findExistingValidImageSlotWithSuspected(t, itemDir, previous, exists, role, relStem, firstURL, width, height, false)
		if ok {
			keptFull, _ := library.ResolveItemPath(itemDir, kept.Path)
			if dw, dh, dOK := DecodeImageDimensions(keptFull); dOK {
				kept.Width = dw
				kept.Height = dh
			}
			if !ShouldUpgradeLocalImageSlot(
				keptFull,
				kept.Path,
				kept.Source,
				kept.Width,
				kept.Height,
				urls,
				width,
				height,
				upgradeOpts,
			) {
				m.setFileProgress(t, role, kept.Path, "completed", kept.Bytes, kept.Bytes, 0)
				return kept, nil
			}
			upgradeFrom = kept
			upgradeFromFull = keptFull
		} else if suspected != nil {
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
	n, sha, ct, err := m.downloadWithTransportRefreshCT(ctx, transport, urls, tempFull, role, t, refreshURLs)
	var ext string
	if err == nil {
		if site.LooksLikeExpiredPlaceholderImageFileForSite(siteID, tempFull, firstURL, width, height, false) {
			_ = os.Remove(tempFull)
			err = &site.Error{Site: transport.Site, Kind: site.ErrKindUnavailable, Message: WeiboImageUnavailableReason}
			if fbN, fbSHA, fbExt, fbOK := m.tryPublicImageCDNFallbackToFile(ctx, siteID, urls, width, height, false, tempFull, transport.AllowLocalhost, transport.UserAgent); fbOK {
				n, sha, ext, err = fbN, fbSHA, fbExt, nil
			}
		} else {
			var sErr error
			ext, sErr = sniffImageExtension(tempFull, ct)
			if sErr != nil {
				_ = os.Remove(tempFull)
				err = &site.Error{Site: transport.Site, Kind: site.ErrKindSchemaChanged, Message: sErr.Error()}
			}
		}
	} else if !isSiteStopError(err) && !isStorageError(err) && ctx.Err() == nil && site.ShouldAttemptImageCDNFallback(err, false) {
		_ = os.Remove(tempFull)
		_ = os.Remove(tempFull + ".part")
		if fbN, fbSHA, fbExt, fbOK := m.tryPublicImageCDNFallbackToFile(ctx, siteID, urls, width, height, false, tempFull, transport.AllowLocalhost, transport.UserAgent); fbOK {
			n, sha, ext, err = fbN, fbSHA, fbExt, nil
		}
	}
	if err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			if !fileOrPartExists(tempFull) {
				m.removeTempTaskProgress(t, tempRel)
			}
		}
		if upgradeFrom != nil && !isSiteStopError(err) && !isStorageError(err) && ctx.Err() == nil {
			m.setFileProgress(t, role, upgradeFrom.Path, "completed", upgradeFrom.Bytes, upgradeFrom.Bytes, 0)
			return upgradeFrom, nil
		}
		return nil, err
	}
	actualW, actualH := width, height
	if upgradeFrom != nil {
		vExt, vSz, vSHA, newW, newH, ok := VerifyUpgradedImageNotDowngradedForSite(siteID, upgradeFromFull, upgradeFrom.Width, upgradeFrom.Height, tempFull, firstURL, width, height, false)
		if !ok {
			_ = os.Remove(tempFull)
			m.removeTempTaskProgress(t, tempRel)
			m.setFileProgress(t, role, upgradeFrom.Path, "completed", upgradeFrom.Bytes, upgradeFrom.Bytes, 0)
			return upgradeFrom, nil
		}
		ext, n, sha = vExt, vSz, vSHA
		if newW > 0 {
			actualW = newW
		}
		if newH > 0 {
			actualH = newH
		}
	} else if dw, dh, ok := DecodeImageDimensions(tempFull); ok {
		actualW, actualH = dw, dh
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
	if upgradeFrom != nil && upgradeFromFull != "" && !strings.EqualFold(upgradeFrom.Path, finalRel) {
		_ = os.Remove(upgradeFromFull)
	}
	m.removeTempTaskProgress(t, tempRel)
	m.setFileProgress(t, role, finalRel, "completed", n, n, 0)
	return &library.MediaFile{
		Role:   role,
		Path:   finalRel,
		Bytes:  n,
		SHA256: sha,
		Width:  actualW,
		Height: actualH,
	}, nil
}

func (m *Manager) cacheDouyinSniffedAudio(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	relStem string,
	urls []string,
	durationSec int,
	transport site.MediaTransportSpec,
	refreshURLs func() ([]string, error),
) (*library.MediaFile, error) {
	inSwapStage := isSwapStageDir(itemDir)
	if !inSwapStage && exists {
		for _, mf := range previous.Media {
			if mf.Role == "audio" && strings.HasPrefix(mf.Path, relStem+".") && m.mediaAlreadyCompleted(previous, mf) {
				m.setFileProgress(t, "audio", mf.Path, "completed", mf.Bytes, mf.Bytes, 0)
				cp := mf
				return &cp, nil
			}
		}
	}

	tempRel := relStem + audSuffix
	if !inSwapStage {
		m.adoptLegacyStaging(t, itemDir, relStem, ".audtmp", audSuffix)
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
	n, sha, ct, err := m.downloadWithTransportRefreshCT(ctx, transport, urls, tempFull, "audio", t, refreshURLs)
	if err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			if !fileOrPartExists(tempFull) {
				m.removeTempTaskProgress(t, tempRel)
			}
		}
		return nil, err
	}
	ext, err := sniffAudioExtension(tempFull, ct)
	if err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			m.removeTempTaskProgress(t, tempRel)
		}
		return nil, &site.Error{Site: transport.Site, Kind: site.ErrKindSchemaChanged, Message: err.Error()}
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
	m.removeTempTaskProgress(t, tempRel)
	m.setFileProgress(t, "audio", finalRel, "completed", n, n, 0)
	return &library.MediaFile{
		Role:     "audio",
		Path:     finalRel,
		Bytes:    n,
		SHA256:   sha,
		Duration: durationSec,
	}, nil
}

func findPlannedPage(pages []PlannedNotePage, index, fallbackPos int) (PlannedNotePage, bool) {
	for _, p := range pages {
		if p.Index == index {
			return p, true
		}
	}
	if fallbackPos >= 0 && fallbackPos < len(pages) {
		return pages[fallbackPos], true
	}
	return PlannedNotePage{}, false
}

func replaceRoleMedia(existing []library.MediaFile, role string, added library.MediaFile) []library.MediaFile {
	var filtered []library.MediaFile
	for _, mf := range existing {
		if mf.Role != role {
			filtered = append(filtered, mf)
		}
	}
	return append(filtered, added)
}
