package service

import (
	"context"
	"fmt"
	"strings"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin"
)

func (b *Backend) buildDouyinWorkPlanForEval(detail douyin.WorkDetail, opts download.WorkPlanOptions) download.WorkDownloadPlan {
	cp := detail
	cp.Author.AvatarURL = ""
	if plan, err := b.buildDouyinWorkPlanFromDetail(context.Background(), &cp, opts); err == nil {
		return plan
	}
	kind := "video"
	if detail.Kind == douyin.WorkKindNote || len(detail.Pages) > 0 {
		kind = "dynamic"
	}
	dur := detail.DurationSec
	if dur <= 0 && detail.Video != nil && detail.Video.DurationSec > 0 {
		dur = detail.Video.DurationSec
	}
	mid := douyinDetailMediaID(&detail)
	var assets []string
	if mid != "" {
		assets = []string{mid}
	}
	return download.WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         kind,
		TargetID:     detail.ID,
		Title:        detail.Title,
		Desc:         detail.Desc,
		Links:        append([]site.TextLink(nil), detail.Links...),
		CanonicalURL: detail.CanonicalURL,
		PubTs:        detail.CreateTime,
		DurationSec:  dur,
		AuthorUID:    detail.Author.SecUID,
		AuthorName:   detail.Author.Nickname,
		CoverURLs:    append([]string(nil), detail.CoverURLs...),
		MediaID:      mid,
		AssetIDs:     assets,
	}
}

// 1. Douyin works 0-call list inspection.
func (b *Backend) inspectDouyinCachedWork(detail douyin.WorkDetail, meta library.ItemMetadata, queueOrigin, forUID, forName string) cachedInspectDecision {
	dec := b.inspectDouyinCachedWorkDeferred(detail, meta, queueOrigin, forUID, forName)
	if dec.postInspect != nil {
		dec.postInspect()
		dec.postInspect = nil
	}
	return dec
}

func (b *Backend) inspectDouyinCachedWorkDeferred(detail douyin.WorkDetail, meta library.ItemMetadata, queueOrigin, forUID, forName string) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked := false
	defer func() {
		result.qualityChecked = qualityChecked
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
		result = b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, qualityChecked, result)
	}()
	if detail.Uncacheable || detail.Kind == douyin.WorkKindUnsupported {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked = true

	var dlCfg settings.DownloadSettings
	if b != nil && b.settings != nil {
		dlCfg = b.settings.Get().Download
	}
	originTag := firstNonEmpty(queueOrigin, "cache_queue")
	plan := b.buildDouyinWorkPlanForEval(detail, b.currentWorkPlanOptions())
	report := download.EvaluateWorkPlan(meta, plan, download.WorkEvalOptions{
		ItemKey:            meta.ItemKey,
		RawID:              detail.ID,
		Origin:             originTag,
		DownloadSettings:   dlCfg,
		TrustManifestMedia: true,
		Now:                b.currentQualityRecheckNow(),
	})

	if report.IsConflict() {
		var via *library.ItemVia
		if meta.Via != nil {
			cp := *meta.Via
			via = &cp
		} else if normFor, err := site.NormalizeUID(site.Douyin, forUID); err == nil && detail.Author.SecUID != "" && normFor != detail.Author.SecUID {
			via = &library.ItemVia{Reason: library.ViaCollab, Site: string(site.Douyin), UID: normFor, Name: strings.TrimSpace(forName)}
		}
		dec := b.conflictDecisionFromWorkReport(
			site.Douyin, meta, report, originTag, detail.ID,
			firstNonEmpty(detail.Author.SecUID, itemAuthorUIDString(meta)),
			firstNonEmpty(detail.Author.Nickname, meta.Author.Name),
			firstNonEmpty(detail.Title, detail.Desc, meta.Title),
			via,
		)
		if (detail.Kind == douyin.WorkKindNote && len(plan.Pages) > 0) ||
			(detail.Kind == douyin.WorkKindVideo && (len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0)) {
			planCopy := plan
			b.stashConflictPrefetch(dec.conflict.ItemKey, sanitizeConflictFingerprint(dec.conflict.RemoteFingerprint), conflictPrefetchedPayload{
				Site:     site.Douyin,
				WorkPlan: &planCopy,
			})
		}
		return dec
	}

	var pi postInspectQueue
	if hasValidLocalCache(meta) && !substantiveTextChanged(meta.Desc, detail.Desc) {
		if b.conflicts != nil && b.conflicts.hasPendingTextConflictForItem(meta.ItemKey) {
			itemKeyCopy := meta.ItemKey
			remoteLinks := extractSafeLinksFromDiffText(detail.Desc, "douyin")
			pi.add(func() {
				b.reconcileLiveLegacyTextConflict(itemKeyCopy, remoteLinks)
			})
		} else if _, hadPlaceholder := library.StripSyntheticPlaceholderBody(meta); hadPlaceholder && strings.TrimSpace(detail.Desc) == "" {
			itemKeyCopy := meta.ItemKey
			pi.add(func() {
				b.cleanLocalLegacyTextMetadata(string(site.Douyin), itemKeyCopy, nil)
			})
		}
	}

	if report.IsDegraded() {
		return pi.apply(cachedInspectDecision{action: inspectSkipNoOp})
	}
	if report.Verdict == download.WorkVerdictSafeSuperset ||
		report.Verdict == download.WorkVerdictSafeUpgrade ||
		(report.Verdict == download.WorkVerdictSafePureDeletion && report.HasSafeWork()) {
		return pi.apply(cachedInspectDecision{action: inspectEnqueue})
	}

	// Tier 0 lock-free metadata backfill: AssetIDs, MediaID, real on-disk image dimensions, and DouyinCacheStandardVersion.
	remoteKind := plan.Kind
	remoteAssets := plan.AssetIDs
	needTier0 := report.DerivedLocalMediaIDs || meta.NeedsMediaIDBackfill
	if !report.IsPureDeletion {
		if len(meta.AssetIDs) == 0 && len(remoteAssets) > 0 {
			needTier0 = true
		}
		if remoteKind == "video" && meta.DouyinVideo != nil && meta.DouyinVideo.MediaID == "" && len(remoteAssets) > 0 {
			needTier0 = true
		}
		if remoteKind == "dynamic" {
			for i := 0; i < len(meta.NotePages) && i < len(plan.Pages); i++ {
				if meta.NotePages[i].MediaID == "" && plan.Pages[i].MediaID != "" {
					needTier0 = true
					break
				}
			}
		}
	}
	if meta.Status == "complete" && len(meta.Missing) == 0 && meta.CacheStandardVersion < library.DouyinCacheStandardVersion {
		needTier0 = true
	}
	if needTier0 && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
		itemKeyCopy := meta.ItemKey
		assetsCopy := append([]string(nil), remoteAssets...)
		pageMediaIDs := make([]string, len(plan.Pages))
		for i, pg := range plan.Pages {
			pageMediaIDs[i] = pg.MediaID
		}
		pureDelCopy := report.IsPureDeletion
		pi.add(func() {
			fresh, ok, gErr := b.lib.GetItem(itemKeyCopy)
			if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
				return
			}
			changed, _ := library.DeriveMissingMediaIDsFromDiskIfMissing(&fresh)
			if !pureDelCopy && len(fresh.AssetIDs) == 0 && len(assetsCopy) > 0 {
				fresh.AssetIDs = assetsCopy
				changed = true
			}
			if remoteKind == "video" && fresh.DouyinVideo != nil && fresh.DouyinVideo.MediaID == "" && len(assetsCopy) > 0 {
				fresh.DouyinVideo.MediaID = assetsCopy[0]
				changed = true
			}
			if remoteKind == "dynamic" && !pureDelCopy {
				for i := 0; i < len(fresh.NotePages) && i < len(pageMediaIDs); i++ {
					if fresh.NotePages[i].MediaID == "" && pageMediaIDs[i] != "" {
						fresh.NotePages[i].MediaID = pageMediaIDs[i]
						if fresh.NotePages[i].VideoInfo != nil && fresh.NotePages[i].VideoInfo.MediaID == "" {
							fresh.NotePages[i].VideoInfo.MediaID = pageMediaIDs[i]
						}
						changed = true
					}
				}
			}
			if fresh.NeedsMediaIDBackfill && !library.ItemHasMissingMediaIDs(fresh) {
				fresh.NeedsMediaIDBackfill = false
				changed = true
			}
			// Sync stale manifest image dimensions (e.g. Douyin Live Photo API-advisory
			// 1080x1920 vs real 2160x3840 still image on disk) when upgrading below v5.
			if fresh.CacheStandardVersion < library.DouyinCacheStandardVersion {
				decodedByPath := make(map[string][2]int)
				for i := range fresh.Media {
					mf := &fresh.Media[i]
					if mf.Role != "image" && mf.Role != "cover" {
						continue
					}
					if full, rErr := library.ResolveItemPath(fresh.ItemDir, mf.Path); rErr == nil {
						if dw, dh, dOK := download.DecodeImageDimensions(full); dOK {
							decodedByPath[mf.Path] = [2]int{dw, dh}
							if mf.Width != dw || mf.Height != dh {
								mf.Width = dw
								mf.Height = dh
								changed = true
							}
						}
					}
				}
				if remoteKind == "dynamic" {
					for i := range fresh.NotePages {
						pg := &fresh.NotePages[i]
						if pg.Kind == "video" || pg.Image == "" {
							continue
						}
						if dims, ok := decodedByPath[pg.Image]; ok {
							if pg.Width != dims[0] || pg.Height != dims[1] {
								pg.Width = dims[0]
								pg.Height = dims[1]
								changed = true
							}
						}
					}
				}
			}
			if fresh.Status == "complete" && len(fresh.Missing) == 0 && fresh.CacheStandardVersion < library.DouyinCacheStandardVersion {
				fresh.CacheStandardVersion = library.DouyinCacheStandardVersion
				changed = true
			}
			if !changed {
				return
			}
			if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
				b.events.PublishSite(EventLibraryChanged, string(site.Douyin), itemKeyCopy)
			}
		})
	}

	return pi.apply(cachedInspectDecision{action: inspectSkipNoOp})
}

// compareDouyinVideoResolution delegates single-video resolution comparison
// directly to download.EvaluateWorkPlan so tiering and pixel-area rules stay
// single-sourced.
func compareDouyinVideoResolution(localW, localH int, localGear string, remoteW, remoteH int, remoteTier int, remoteGear string) int {
	if localW <= 0 || localH <= 0 || remoteW <= 0 || remoteH <= 0 {
		return 0
	}
	local := library.ItemMetadata{
		Site:                 "douyin",
		Kind:                 "video",
		Status:               "complete",
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Media:                []library.MediaFile{{Role: "video", Path: "video.mp4"}},
		DouyinVideo: &library.DouyinVideoInfo{
			File:    "video.mp4",
			MediaID: "eval",
			Width:   localW,
			Height:  localH,
			Gear:    localGear,
		},
	}
	plan := download.WorkDownloadPlan{
		Site:      site.Douyin,
		Kind:      "video",
		TargetID:  "eval",
		MediaID:   "eval",
		VideoURLs: []string{"https://example.invalid/v.mp4"},
		Width:     remoteW,
		Height:    remoteH,
		VideoGear: remoteGear,
	}
	if plan.VideoGear == "" && remoteTier > 0 {
		plan.QualityName = fmt.Sprintf("%dP", remoteTier)
	}
	report := download.EvaluateWorkPlan(local, plan, download.WorkEvalOptions{TrustManifestMedia: true})
	switch report.Verdict {
	case download.WorkVerdictDegraded:
		return -1
	case download.WorkVerdictSafeUpgrade:
		return 1
	default:
		return 0
	}
}
