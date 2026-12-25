package service

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
)

const bilibiliRecheckCooldown = 7 * 24 * time.Hour

func localMetaHasVerifiedPartCID(meta library.ItemMetadata, cid int64) bool {
	if cid <= 0 || strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	for _, lp := range meta.Parts {
		if lp.CID != cid || strings.TrimSpace(lp.File) == "" {
			continue
		}
		for _, mf := range meta.Media {
			if strings.EqualFold(mf.Path, lp.File) && library.VerifyMediaFile(meta.ItemDir, mf, true) {
				return true
			}
		}
	}
	return false
}

func (b *Backend) bilibiliPlaySelectionOpts() bilibili.PlaySelectionOptions {
	if b == nil || b.settings == nil {
		return bilibili.PlaySelectionOptions{TargetQn: 127}
	}
	dlCfg := b.settings.Get().Download
	return bilibili.PlaySelectionOptions{
		CodecOrder:          append([]string(nil), dlCfg.CodecOrder...),
		PreferredCodec:      dlCfg.PreferredVideoCodec,
		PreferLosslessAudio: dlCfg.PreferLosslessAudio,
		PreferDolbyAudio:    dlCfg.PreferDolbyAudio,
		TargetQn:            parseBilibiliQualityCap(dlCfg.VideoQuality),
	}
}

func parseBilibiliQualityCap(videoQuality string) int {
	return bilibili.TargetQnForSetting(videoQuality)
}

// 4. Bilibili dynamics 0-call list inspection.
func (b *Backend) inspectBilibiliCachedDynamic(d bilibili.DynamicItem, meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
	dec := b.inspectBilibiliCachedDynamicDeferred(d, meta, queueOrigin)
	if dec.postInspect != nil {
		dec.postInspect()
		dec.postInspect = nil
	}
	return dec
}

func (b *Backend) inspectBilibiliCachedDynamicDeferred(d bilibili.DynamicItem, meta library.ItemMetadata, queueOrigin string) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked := false
	defer func() {
		result.qualityChecked = qualityChecked
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
		result = b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, qualityChecked, result)
	}()
	if d.Degraded {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	if hasSnapshotMedia(meta, "orig.json") && d.Origin == nil {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked = true

	effImgs, effVids := effectiveBiliDynamicMedia(d)
	var remoteImgURLs []string
	var remoteAssets []string
	for _, v := range effVids {
		if tok := library.SanitizeMediaToken(v.BVID); tok != "" {
			remoteAssets = append(remoteAssets, tok)
		}
	}
	for _, img := range effImgs {
		remoteImgURLs = append(remoteImgURLs, img.URL)
		if tok := cleanBiliDynamicImgAssetToken(img.URL); tok != "" {
			remoteAssets = append(remoteAssets, tok)
		}
	}
	var remoteBVIDs []string
	for _, v := range effVids {
		if strings.TrimSpace(v.BVID) != "" {
			remoteBVIDs = append(remoteBVIDs, "video:"+strings.TrimSpace(v.BVID))
		}
	}

	fp := download.BilibiliDynamicConflictFingerprint(d.ID, remoteImgURLs, remoteBVIDs, d.Title, d.Text)
	originTag := firstNonEmpty(queueOrigin, "cache_queue")

	var postInspectActions []func()
	appendPostInspect := func(fn func()) {
		if fn != nil {
			postInspectActions = append(postInspectActions, fn)
		}
	}
	withPostInspect := func(dec cachedInspectDecision) cachedInspectDecision {
		if len(postInspectActions) == 1 {
			dec.postInspect = postInspectActions[0]
		} else if len(postInspectActions) > 1 {
			fns := postInspectActions
			dec.postInspect = func() {
				for _, fn := range fns {
					fn()
				}
			}
		}
		return dec
	}

	var localImgs []library.MediaFile
	for _, m := range meta.Media {
		if m.Role == "image" {
			localImgs = append(localImgs, m)
		}
	}

	if hasValidLocalCache(meta) {
		makeConflict := func(reasonKind, remoteSummary string) cachedInspectDecision {
			if !d.Degraded && !d.Blocked && (len(effImgs) > 0 || len(effVids) > 0 || !hasValidLocalMedia(meta)) && (!hasSnapshotMedia(meta, "orig.json") || d.Origin != nil) {
				dCopy := d
				b.stashConflictPrefetch(meta.ItemKey, sanitizeConflictFingerprint(fp), conflictPrefetchedPayload{
					Site:    site.Bilibili,
					Dynamic: &dCopy,
				})
			}
			return cachedInspectDecision{
				action: inspectConflict,
				conflict: cacheConflictRecord{
					ItemKey:           meta.ItemKey,
					Site:              "bilibili",
					Kind:              "dynamic",
					TargetID:          d.ID,
					AuthorUID:         firstNonEmpty(strconvFormatPosInt64(d.Author.Mid), itemAuthorUIDString(meta)),
					AuthorName:        firstNonEmpty(d.Author.Name, meta.Author.Name),
					Title:             firstNonEmpty(d.Title, trimQueueSummaryTitle(d.Text), meta.Title, d.ID),
					Origin:            originTag,
					ReasonKind:        reasonKind,
					LocalSummary:      summarizeLocalItem(meta),
					RemoteSummary:     remoteSummary,
					RemoteFingerprint: fp,
				},
			}
		}

		localVideos, hadDupVideos := library.DedupeVideoRefs(meta.Videos)
		needSupersetEnrichment := false
		if download.IsSafeBilibiliDynamicSupersetEnrichment(meta.Videos, localImgs, remoteImgURLs, remoteBVIDs) {
			needSupersetEnrichment = true
		} else if _, ok := download.MatchBilibiliDynamicPureDeletion(localImgs, localVideos, remoteImgURLs, remoteBVIDs); ok {
			// DEC-102: Pure deletion (non-empty remote subset in order) keeps author-removed
			// local media intact without raising a conflict.
		} else {
			if len(effImgs) != len(localImgs) {
				return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站动态图片数量变更为 %d 张", len(effImgs)))
			}
			for i := range localImgs {
				if localImgs[i].Source != "" {
					lk := download.BilibiliDynamicImageKey(localImgs[i].Source)
					rk := download.BilibiliDynamicImageKey(effImgs[i].URL)
					if lk != "" && rk != "" && lk != rk {
						return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站动态第 %02d 张图片已替换", i+1))
					}
				}
			}
			if !slices.Equal(localVideos, remoteBVIDs) && (len(localVideos) > 0 || len(remoteBVIDs) > 0) {
				return makeConflict(ConflictReasonMedia, fmt.Sprintf("源站动态关联视频变更为 %d 个", len(remoteBVIDs)))
			}
		}
		titleChanged := strings.TrimSpace(d.Title) != "" && substantiveTextChanged(meta.Title, d.Title)
		if titleChanged && meta.CacheStandardVersion < library.BilibiliDynamicStandardVersion &&
			!substantiveTextChanged(meta.Text, d.Text) &&
			(strings.TrimSpace(meta.Title) == "" ||
				!substantiveTextChanged(meta.Title, meta.Text) ||
				download.LooksLikeTruncatedTextPrefix(meta.Title, meta.Text)) {
			// Legacy < v4 dynamics stored a fallback copy of desc.text in meta.Title when
			// major cards (e.g. MAJOR_TYPE_UGC_SEASON/COMMON/MUSIC/PGC/LIVE) were not parsed.
			// Newly extracting d.Title while d.Text is unchanged is safe enrichment, not an edit.
			titleChanged = false
		}
		if titleChanged || substantiveTextChanged(meta.Text, d.Text) {
			return makeConflict(ConflictReasonText, "源站动态标题或正文已修改")
		}
		if hadDupVideos && !needSupersetEnrichment {
			itemKeyCopy := meta.ItemKey
			hasPendingDup := b.conflicts != nil && b.conflicts.hasPendingBilibiliDupVideoConflictForItem(itemKeyCopy)
			meta.Videos = localVideos
			appendPostInspect(func() {
				if hasPendingDup {
					_, _ = b.reconcileLiveBilibiliDupVideosConflict(itemKeyCopy)
					return
				}
				b.cleanLocalBilibiliDupVideosMetadata(itemKeyCopy)
			})
		}
		if b.conflicts != nil && b.conflicts.hasPendingTextConflictForItem(meta.ItemKey) {
			itemKeyCopy := meta.ItemKey
			remoteLinks := extractSafeLinksFromDiffText(d.Text, "bilibili")
			appendPostInspect(func() {
				b.reconcileLiveLegacyTextConflict(itemKeyCopy, remoteLinks)
			})
		}
		if needSupersetEnrichment {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}

		// (b) Missing orig.json snapshot on forward dynamic (DEC-096).
		if d.Origin != nil && !hasSnapshotMedia(meta, "orig.json") {
			return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
		}

		// (b) Path-aligned LivePhoto motion clip check (DEC-096).
		localByImageKey := make(map[string]library.MediaFile, len(localImgs))
		localBySlot := make(map[int]library.MediaFile, len(localImgs))
		for _, mf := range localImgs {
			if key := download.BilibiliDynamicImageKey(mf.Source); key != "" {
				localByImageKey[key] = mf
			}
			if slot := parseDynamicImageSlotIndex(mf.Path); slot > 0 {
				localBySlot[slot] = mf
			}
		}
		for i, img := range effImgs {
			if strings.TrimSpace(img.LiveURL) == "" {
				continue
			}
			var matched library.MediaFile
			found := false
			if key := download.BilibiliDynamicImageKey(img.URL); key != "" {
				matched, found = localByImageKey[key]
			}
			if !found {
				matched, found = localBySlot[i+1]
			}
			if !found && i < len(localImgs) {
				matched = localImgs[i]
				found = true
			}
			if found && strings.TrimSpace(matched.Motion) == "" {
				return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
			}
		}

		// (b) Upgrade legacy @-suffixed or extension-mismatched dynamic images (< v4).
		if meta.CacheStandardVersion < library.BilibiliDynamicStandardVersion {
			for _, li := range localImgs {
				if download.BilibiliImageSlotNeedsUpgrade(meta.ItemDir, li.Path, li.Source) {
					return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
				}
			}
		}
	}

	if library.NeedsCompletion(meta) {
		return withPostInspect(cachedInspectDecision{action: inspectEnqueue})
	}

	// The dynamic and its linked video complete independently.
	appendDynamicMetadataUpgrade := func() {
		// Tier 0 lock-free metadata backfill: legacy inline links, AssetIDs, and
		// BilibiliDynamicStandardVersion.
		_, hasLegacyInline := cleanLegacyInlineLinksInItem(meta, nil)
		needTier0 := hasLegacyInline ||
			(len(meta.AssetIDs) == 0 && len(remoteAssets) > 0) ||
			(meta.Status == "complete" && len(meta.Missing) == 0 && meta.CacheStandardVersion < library.BilibiliDynamicStandardVersion)
		if needTier0 && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
			itemKeyCopy := meta.ItemKey
			assetsCopy := append([]string(nil), remoteAssets...)
			remoteLinks := extractSafeLinksFromDiffText(d.Text, "bilibili")
			appendPostInspect(func() {
				fresh, ok, gErr := b.lib.GetItem(itemKeyCopy)
				if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
					return
				}
				changed := false
				if cleaned, hadLegacy := cleanLegacyInlineLinksInItem(fresh, remoteLinks); hadLegacy {
					fresh = cleaned
					changed = true
				}
				if len(fresh.AssetIDs) == 0 && len(assetsCopy) > 0 {
					fresh.AssetIDs = assetsCopy
					changed = true
				}
				if fresh.Status == "complete" && len(fresh.Missing) == 0 && fresh.CacheStandardVersion < library.BilibiliDynamicStandardVersion {
					fresh.CacheStandardVersion = library.BilibiliDynamicStandardVersion
					changed = true
				}
				if !changed {
					return
				}
				if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
					b.events.PublishSite(EventLibraryChanged, string(site.Bilibili), itemKeyCopy)
				}
			})
		}

	}

	// (b) Linked video completeness / BilibiliVideoStandardVersion check (DEC-096).
	// Existing cached linked videos reuse probeBilibiliCachedVideo (0-PlayURL when at
	// ceiling, stamps vidMeta.RecheckedAt on deleted/upower-locked videos for Gate C
	// cooldown, and never downgrades an already-complete dynamic). Only uncached linked
	// videos fall back to EnqueueDynamicCache (with reusedListPlan: false).
	if len(effVids) > 0 && b != nil && b.lib != nil {
		now := time.Now().UTC()
		if b.queue != nil && b.queue.clock != nil {
			now = b.queue.clock.Now().UTC()
		}
		var probeVidMeta *library.ItemMetadata
		var probeVidRef bilibili.DynamicVideoRef
		needUncachedLinked := false
		for _, v := range effVids {
			bvid := strings.TrimSpace(v.BVID)
			if bvid == "" {
				continue
			}
			vidKey := library.CanonicalItemKey("bilibili", "video", bvid)
			vidMeta, exists, gErr := b.lib.GetItem(vidKey)
			if gErr != nil {
				continue
			}
			if !exists {
				if meta.CacheStandardVersion < library.BilibiliDynamicStandardVersion {
					needUncachedLinked = true
				}
				continue
			}
			if needsStandardBackfill(vidMeta) && !library.IsAutoRecheckSkipped(vidMeta) && !backfillCoolingDown(vidMeta, now) {
				probeVidMeta = &vidMeta
				probeVidRef = v
				break
			}
		}
		if probeVidMeta != nil {
			appendDynamicMetadataUpgrade()
			vidMetaCopy := *probeVidMeta
			vidBVID := strings.TrimSpace(probeVidRef.BVID)
			vidTitle := firstNonEmpty(probeVidRef.Title, vidMetaCopy.Title, vidBVID)
			forMid := vidMetaCopy.Author.Mid
			if forMid <= 0 {
				forMid = d.Author.Mid
			}
			return withPostInspect(cachedInspectDecision{
				action: inspectProbePaced,
				enqueue: func(ctx context.Context) (queueEnqueued, error) {
					enq, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{
						BVID: vidBVID, Title: vidTitle,
					}, vidMetaCopy, queueOrigin, forMid)
					if err != nil {
						enq.itemKey = vidMetaCopy.ItemKey
					}
					return enq, err
				},
			})
		}
		if needUncachedLinked {
			dynCopy := d
			cleanID := strings.TrimSpace(dynCopy.ID)
			itemKey := library.CanonicalItemKey("bilibili", "dynamic", cleanID)
			title := trimQueueSummaryTitle(firstNonEmpty(dynCopy.Title, dynCopy.Text, cleanID))
			return withPostInspect(cachedInspectDecision{
				action: inspectEnqueue,
				enqueue: func(ctx context.Context) (queueEnqueued, error) {
					t, err := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
						DynamicID:         dynCopy.ID,
						Item:              &dynCopy,
						CacheLinkedVideos: true,
						Source:            "queue",
					})
					if err != nil {
						return queueEnqueued{}, err
					}
					return queueEnqueued{
						taskIDs:        []string{t.TaskID},
						itemKey:        firstNonEmpty(t.ItemKey, itemKey),
						title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, title, cleanID)),
						reusedListPlan: false,
					}, nil
				},
			})
		}
	}

	appendDynamicMetadataUpgrade()
	return withPostInspect(cachedInspectDecision{action: inspectSkipNoOp})
}

func cleanBiliDynamicImgAssetToken(rawURL string) string {
	cleanPath := urlCleanPath(rawURL)
	if cleanPath == "" {
		return ""
	}
	base := path.Base(cleanPath)
	return library.SanitizeMediaToken(strings.TrimSuffix(base, path.Ext(base)))
}

func parseDynamicImageSlotIndex(relPath string) int {
	base := path.Base(strings.ReplaceAll(strings.TrimSpace(relPath), `\`, "/"))
	stem := strings.TrimSuffix(base, path.Ext(base))
	if stem == "" {
		return 0
	}
	digits := 0
	for digits < len(stem) && stem[digits] >= '0' && stem[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return 0
	}
	n, err := strconv.Atoi(stem[:digits])
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func effectiveBiliDynamicMedia(d bilibili.DynamicItem) ([]bilibili.DynamicMedia, []bilibili.DynamicVideoRef) {
	imgs := append([]bilibili.DynamicMedia(nil), d.Images...)
	vids := append([]bilibili.DynamicVideoRef(nil), d.Videos...)
	for orig := d.Origin; orig != nil; orig = orig.Origin {
		imgs = append(imgs, orig.Images...)
		vids = append(vids, orig.Videos...)
	}
	seenImg := make(map[string]int, len(imgs))
	dedupImgs := make([]bilibili.DynamicMedia, 0, len(imgs))
	for _, img := range imgs {
		img.URL = bilibili.NormalizeImageURL(img.URL)
		key := download.BilibiliDynamicImageKey(img.URL)
		if key == "" {
			key = strings.TrimSpace(img.URL)
		}
		if key == "" {
			continue
		}
		if prevIdx, exists := seenImg[key]; exists {
			if dedupImgs[prevIdx].LiveURL == "" && img.LiveURL != "" {
				dedupImgs[prevIdx].LiveURL = img.LiveURL
			}
			if dedupImgs[prevIdx].Width == 0 && img.Width > 0 {
				dedupImgs[prevIdx].Width = img.Width
			}
			if dedupImgs[prevIdx].Height == 0 && img.Height > 0 {
				dedupImgs[prevIdx].Height = img.Height
			}
			if dedupImgs[prevIdx].SizeKB == 0 && img.SizeKB > 0 {
				dedupImgs[prevIdx].SizeKB = img.SizeKB
			}
			continue
		}
		seenImg[key] = len(dedupImgs)
		dedupImgs = append(dedupImgs, img)
	}
	seenVid := make(map[string]bool, len(vids))
	dedupVids := make([]bilibili.DynamicVideoRef, 0, len(vids))
	for _, v := range vids {
		bvid := strings.TrimSpace(v.BVID)
		if bvid != "" && !seenVid[bvid] {
			seenVid[bvid] = true
			dedupVids = append(dedupVids, v)
		}
	}
	return dedupImgs, dedupVids
}

func urlCleanPath(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Path != "" {
		if at := strings.IndexByte(u.Path, '@'); at >= 0 {
			return u.Path[:at]
		}
		return u.Path
	}
	if idx := strings.IndexAny(trimmed, "?#"); idx >= 0 {
		trimmed = trimmed[:idx]
	}
	if at := strings.IndexByte(trimmed, '@'); at >= 0 {
		trimmed = trimmed[:at]
	}
	return trimmed
}

// 5. Bilibili videos 3-Gate Filter (Gate A list diff, Gate B standard/ceiling skip, Gate C 7d cooldown + paced probe).
func (b *Backend) inspectBilibiliCachedVideo(v bilibili.UserVideoItem, meta library.ItemMetadata, queueOrigin string, forMid int64) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	defer func() {
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
	}()
	now := time.Now().UTC()
	if b != nil && b.queue != nil && b.queue.clock != nil {
		now = b.queue.clock.Now().UTC()
	}

	probeFn := func(ctx context.Context) (queueEnqueued, error) {
		return b.probeBilibiliCachedVideo(ctx, v, meta, queueOrigin, forMid)
	}

	if library.NeedsCompletion(meta) {
		return cachedInspectDecision{
			action:  inspectProbePaced,
			enqueue: probeFn,
		}
	}

	// Gate A (0-call list diff): Title, Description, or |DurationSec - meta.Duration| > 2 changed -> probe immediately!
	// If local intentionally retained author-removed parts (DEC-102: RemotePartCount < len(Parts))
	// and has already been rechecked under the current standard, ignore shorter remote total duration
	// so the 7-day Gate C cooldown still governs repeat sweeps.
	titleChanged := strings.TrimSpace(v.Title) != "" &&
		!library.IsPlaceholderMetadataText("bilibili", meta.RawID, v.Title, false) &&
		!library.LooksLikeTruncatedTextPrefix(v.Title, meta.Title) &&
		substantiveTextChanged(meta.Title, v.Title)
	descChanged := strings.TrimSpace(v.Description) != "" &&
		!library.IsPlaceholderMetadataText("bilibili", meta.RawID, v.Description, true) &&
		!library.LooksLikeTruncatedTextPrefix(v.Description, meta.Desc) &&
		substantiveTextChanged(meta.Desc, v.Description)
	hasRetainedRemovedParts := meta.RemotePartCount > 0 && meta.RemotePartCount < len(meta.Parts) &&
		meta.RecheckedStandardVersion >= library.BilibiliVideoStandardVersion
	durChanged := v.DurationSec > 0 && meta.Duration > 0 && absInt(v.DurationSec-meta.Duration) > 2 &&
		!(hasRetainedRemovedParts && v.DurationSec < meta.Duration)
	if titleChanged || descChanged || durChanged {
		return cachedInspectDecision{
			action:  inspectProbePaced,
			enqueue: probeFn,
		}
	}

	// Gate B (site cacheStandardVersion + quality ceiling + extras check): 0 calls!
	var dlCfg settings.DownloadSettings
	if b != nil && b.settings != nil {
		dlCfg = b.settings.Get().Download
	}
	if meta.Status == "complete" &&
		!library.NeedsCompletion(meta) &&
		!meta.UpgradeAvailable &&
		meta.CacheStandardVersion >= library.BilibiliVideoStandardVersion &&
		bilibiliVideoAtCeiling(meta, dlCfg, now) {
		probedAfter72h := meta.PubTs > 0 && library.BilibiliAllPartsProbedAfterPublishWindow(meta)
		return b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, probedAfter72h, cachedInspectDecision{action: inspectSkipNoOp})
	}

	// Gate C (7-day RecheckedAt / UpgradeCheckedAt cooldown + cache-queue pacing):
	// Also prevents infinite re-probing of deleted, unavailable, or downgraded videos.
	// Never hide legacy < targetStd items behind a cooldown recorded under an older standard.
	if !meta.UpgradeAvailable &&
		(meta.CacheStandardVersion >= library.BilibiliVideoStandardVersion ||
			meta.RecheckedStandardVersion >= library.BilibiliVideoStandardVersion) {
		lastChecked := latestCheckedTime(meta.RecheckedAt, meta.UpgradeCheckedAt)
		if !lastChecked.IsZero() && now.Sub(lastChecked) < bilibiliRecheckCooldown {
			return cachedInspectDecision{action: inspectSkipNoOp}
		}
	}

	return cachedInspectDecision{
		action:  inspectProbePaced,
		enqueue: probeFn,
	}
}

func bilibiliVideoAtCeiling(meta library.ItemMetadata, dlCfg settings.DownloadSettings, now time.Time) bool {
	return bilibiliVideoStreamsAtCeiling(meta, dlCfg, now) && bilibiliVideoExtrasSatisfied(meta, dlCfg)
}

func bilibiliPartStreamAtCeiling(part library.VideoPartRecord, dlCfg settings.DownloadSettings) bool {
	return bilibiliPartStreamAtCeilingForPubTs(0, part, dlCfg)
}

func bilibiliPartStreamAtCeilingForPubTs(pubTs int64, part library.VideoPartRecord, dlCfg settings.DownloadSettings) bool {
	if part.Available.Downgraded {
		return false
	}
	if !library.BilibiliPartProbedAfterPublishWindow(pubTs, part) {
		return false
	}
	capQn := parseBilibiliQualityCap(dlCfg.VideoQuality)
	if bilibili.AdvertisedQualityExceedsLocal(
		part.Available.AcceptQuality, part.Available.Returned,
		part.Video.Quality, part.Video.Width, part.Video.Height, capQn,
	) {
		return false
	}
	effectiveTarget := 0
	if part.Available.BestVideo > 0 {
		effectiveTarget = bilibili.BestReturnedQnForCap(part.Available.BestVideo, part.Available.Returned, capQn)
		if effectiveTarget > 0 && bilibili.CompareVideoQualityToTarget(
			part.Video.Quality, part.Video.Width, part.Video.Height,
			effectiveTarget, part.Available.Returned,
		) < 0 {
			return false
		}
	}
	// DEC-096: Never treat 116 (1080P60) as an unconditional ceiling when user
	// configured "best" / 4K / 8K and BestVideo has not been probed.
	atVideoCeiling := bilibili.VideoAtUnprobedCapCeiling(part.Video.Quality, part.Video.Width, part.Video.Height, capQn) ||
		(part.Available.ProbedAt != "" && part.Available.BestVideo > 0 &&
			(effectiveTarget <= 0 || bilibili.CompareVideoQualityToTarget(
				part.Video.Quality, part.Video.Width, part.Video.Height,
				effectiveTarget, part.Available.Returned,
			) >= 0))
	if !atVideoCeiling {
		return false
	}
	// Check audio preferences against probed audio capabilities (Hi-Res 30251 / Dolby 30250).
	if dlCfg.PreferLosslessAudio && part.Available.HasFlac && part.Audio.Quality != 30251 {
		return false
	}
	if dlCfg.PreferDolbyAudio && !(dlCfg.PreferLosslessAudio && part.Available.HasFlac) && part.Available.HasDolby && part.Audio.Quality != 30250 {
		return false
	}
	if part.Available.BestAudio > 0 {
		desiredAudio := part.Available.BestAudio
		if desiredAudio == 30251 && !dlCfg.PreferLosslessAudio {
			if dlCfg.PreferDolbyAudio && part.Available.HasDolby {
				desiredAudio = 30250
			} else {
				desiredAudio = 30280
			}
		} else if desiredAudio == 30250 && !dlCfg.PreferDolbyAudio {
			desiredAudio = 30280
		}
		if biliAudioPriority(part.Audio.Quality) < biliAudioPriority(desiredAudio) {
			return false
		}
	}
	return true
}

func bilibiliVideoStreamsAtCeiling(meta library.ItemMetadata, dlCfg settings.DownloadSettings, _ time.Time) bool {
	if len(meta.Parts) == 0 {
		return false
	}
	for _, part := range meta.Parts {
		if !bilibiliPartStreamAtCeilingForPubTs(meta.PubTs, part, dlCfg) {
			return false
		}
	}
	return true
}

func bilibiliVideoCoverNeedsUpgrade(meta library.ItemMetadata) bool {
	if meta.CacheStandardVersion >= library.BilibiliVideoStandardVersion {
		return false
	}
	for _, mf := range meta.Media {
		if mf.Role != "cover" {
			continue
		}
		if download.BilibiliImageSlotNeedsUpgrade(meta.ItemDir, mf.Path, mf.Source) {
			return true
		}
	}
	return false
}

func bilibiliVideoExtrasSatisfied(meta library.ItemMetadata, dlCfg settings.DownloadSettings) bool {
	if len(meta.Parts) == 0 {
		return false
	}
	if dlCfg.SaveCover && (!hasMediaRole(meta.Media, "cover") || bilibiliVideoCoverNeedsUpgrade(meta)) {
		return false
	}
	if meta.RemotePartCount > 0 && len(meta.Parts) < meta.RemotePartCount {
		return false
	}
	for _, part := range meta.Parts {
		if dlCfg.SaveDanmaku && (strings.TrimSpace(part.Danmaku) == "" || part.DanmakuState != "saved") {
			return false
		}
		if dlCfg.SaveSubtitles {
			if part.SubtitleState != "saved" {
				return false
			}
			if dlCfg.IncludeAI && !part.SubtitleIncludesAI {
				return false
			}
		}
	}
	return true
}

func biliAudioPriority(id int) int {
	switch id {
	case 30251:
		return 50
	case 30250:
		return 40
	case 30280:
		return 30
	case 30232:
		return 20
	case 30216:
		return 10
	default:
		return 0
	}
}

func (b *Backend) probeBilibiliCachedVideo(
	ctx context.Context,
	v bilibili.UserVideoItem,
	meta library.ItemMetadata,
	queueOrigin string,
	forMid int64,
) (queueEnqueued, error) {
	bvid := strings.TrimSpace(firstNonEmpty(v.BVID, meta.RawID))
	itemKey := firstNonEmpty(meta.ItemKey, library.CanonicalItemKey("bilibili", "video", bvid))
	if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsSyntheticLocalID(bvid) || library.IsAutoRecheckSkipped(meta) {
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}
	probeCtx := ctx
	if !site.IsManualProbe(ctx) && site.AutomaticRequestSource(ctx) == "" {
		probeCtx = site.WithAutomaticRequests(ctx, "cache_queue")
	}

	now := time.Now().UTC()
	if b.queue != nil && b.queue.clock != nil {
		now = b.queue.clock.Now().UTC()
	}
	nowStr := now.Format(time.RFC3339)

	// Record RecheckedAt (without touching Status, media, or CacheStandardVersion)
	// when remote is deleted/unavailable/forbidden/downgraded so Gate C 7-day
	// cooldown prevents infinite re-probing loops (DEC-096).
	// When allowQualityStamp is false (e.g. transient VIP/access downgrade,
	// forbidden/blocked response, or upower lock), only Gate C cooldown is armed
	// and QualityRecheckedAt is NOT permanently consumed.
	stampRecheckedOnly := func(allowQualityStamp bool) {
		if b == nil || b.lib == nil {
			return
		}
		fresh, ok, gErr := b.lib.GetItem(itemKey)
		if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
			return
		}
		fresh.RecheckedAt = nowStr
		fresh.UpgradeCheckedAt = nowStr
		if allowQualityStamp && (isQualityRecheckOrigin(queueOrigin) || shouldStampQualityRecheckedAt(fresh, now)) {
			fresh.QualityRecheckedAt = nowStr
		}
		if fresh.RecheckedStandardVersion < library.BilibiliVideoStandardVersion {
			fresh.RecheckedStandardVersion = library.BilibiliVideoStandardVersion
		}
		if library.IsAutoRecheckVersionReleased(fresh) && fresh.SkipAutoRecheckVersion < library.BilibiliVideoStandardVersion {
			fresh.SkipAutoRecheckVersion = library.BilibiliVideoStandardVersion
		}
		_, _ = b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh)
	}

	vd, err := b.bili.VideoDetail(probeCtx, bvid)
	if err != nil {
		isBlockedOrForbidden := bilibili.IsKind(err, bilibili.ErrKindForbidden) ||
			site.IsKind(err, site.ErrKindForbidden) ||
			site.IsKind(err, site.ErrKindBlocked)
		if bilibili.IsKind(err, bilibili.ErrKindUnavailable) ||
			site.IsKind(err, site.ErrKindUnavailable) ||
			isBlockedOrForbidden {
			// (c) Remote deleted / unavailable / forbidden -> preserve local V1 untouched & arm Gate C cooldown;
			// do not consume QualityRecheckedAt on forbidden/blocked responses.
			if queueOrigin == CacheQueueOriginBackfill && !isBlockedOrForbidden {
				b.settleBackfill(probeCtx, itemKey, true)
			} else {
				stampRecheckedOnly(!isBlockedOrForbidden)
			}
			return queueEnqueued{itemKey: itemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil
		}
		return queueEnqueued{}, err
	}
	if len(vd.Pages) == 0 || vd.IsUpowerLocked() {
		stampRecheckedOnly(!vd.IsUpowerLocked())
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	// Build structural fingerprint and compare cached parts' CIDs & ordering (DEC-102).
	remoteByPage := make(map[int]bilibili.VideoPage, len(vd.Pages))
	remoteByCID := make(map[int64]bilibili.VideoPage, len(vd.Pages))
	remoteCIDPage := make(map[int64]int, len(vd.Pages))
	sortedRemote := append([]bilibili.VideoPage(nil), vd.Pages...)
	sort.Slice(sortedRemote, func(i, j int) bool { return sortedRemote[i].Page < sortedRemote[j].Page })
	for _, pg := range sortedRemote {
		remoteByPage[pg.Page] = pg
		if pg.CID > 0 {
			remoteByCID[pg.CID] = pg
			remoteCIDPage[pg.CID] = pg.Page
		}
	}
	fp := download.BilibiliVideoConflictFingerprint(bvid, vd.Pages, vd.Title, vd.Desc)

	cachedPages := make(map[int]bool, len(meta.Parts))
	cachedCIDs := make(map[int64]bool, len(meta.Parts))
	var localWithCID []library.VideoPartRecord
	for _, lp := range meta.Parts {
		if lp.Page > 0 && strings.TrimSpace(lp.File) != "" {
			cachedPages[lp.Page] = true
		}
		if lp.CID > 0 && strings.TrimSpace(lp.File) != "" {
			cachedCIDs[lp.CID] = true
		}
		if lp.CID > 0 {
			localWithCID = append(localWithCID, lp)
		}
	}
	sort.Slice(localWithCID, func(i, j int) bool { return localWithCID[i].Page < localWithCID[j].Page })

	var conflictSummary string
	if len(localWithCID) > 0 {
		// Check pure addition / exact match (Local ⊆ Remote at matching page slots, unchanged durations).
		// Requiring rp.Page == lp.Page prevents a prepended new part from silently shifting existing
		// P01..PN numbers out of order against local Pxx.mp4 / Pxx.danmaku.xml files.
		localSubsetRemote := false
		if len(localWithCID) <= len(sortedRemote) {
			ok := true
			for _, lp := range localWithCID {
				rp, existsAtPage := remoteByPage[lp.Page]
				if !existsAtPage || rp.CID != lp.CID {
					ok = false
					break
				}
				if lp.Duration > 0 && rp.Duration > 0 && durationDiffExceeds(lp.Duration, rp.Duration) {
					conflictSummary = fmt.Sprintf("源站 P%02d 时长变更为 %d 秒（原 %d 秒）", lp.Page, rp.Duration, lp.Duration)
					ok = false
					break
				}
			}
			localSubsetRemote = ok && conflictSummary == ""
		}

		// Check pure deletion (Remote ⊂ Local in order, non-empty remote, unchanged durations).
		remoteSubsetLocal := false
		if !localSubsetRemote && conflictSummary == "" && len(sortedRemote) > 0 && len(sortedRemote) < len(localWithCID) {
			lIdx := 0
			ok := true
			for _, rp := range sortedRemote {
				if rp.CID <= 0 {
					ok = false
					break
				}
				found := false
				for lIdx < len(localWithCID) {
					lp := localWithCID[lIdx]
					lIdx++
					if lp.CID == rp.CID {
						if lp.Duration > 0 && rp.Duration > 0 && durationDiffExceeds(lp.Duration, rp.Duration) {
							conflictSummary = fmt.Sprintf("源站 P%02d 时长变更为 %d 秒（原 %d 秒）", lp.Page, rp.Duration, lp.Duration)
							ok = false
							break
						}
						found = true
						break
					}
				}
				if !found || conflictSummary != "" {
					ok = false
					break
				}
			}
			remoteSubsetLocal = ok && conflictSummary == ""
		}

		if !localSubsetRemote && !remoteSubsetLocal && conflictSummary == "" {
			for _, lp := range localWithCID {
				if rp, ok := remoteByCID[lp.CID]; ok && lp.Duration > 0 && rp.Duration > 0 && durationDiffExceeds(lp.Duration, rp.Duration) {
					conflictSummary = fmt.Sprintf("源站 P%02d 时长变更为 %d 秒（原 %d 秒）", lp.Page, rp.Duration, lp.Duration)
					break
				}
			}
			if conflictSummary == "" {
				for _, lp := range localWithCID {
					rp, ok := remoteByPage[lp.Page]
					if ok && rp.CID != lp.CID {
						if movedPage, existsElsewhere := remoteCIDPage[lp.CID]; existsElsewhere {
							conflictSummary = fmt.Sprintf("源站分P顺序已调整（原 P%02d 移至 P%02d，当前共 %dP）", lp.Page, movedPage, len(vd.Pages))
						} else {
							conflictSummary = fmt.Sprintf("源站 P%02d 视频源已更换（CID 已变更，当前共 %dP）", lp.Page, len(vd.Pages))
						}
						break
					}
				}
			}
			if conflictSummary == "" {
				conflictSummary = fmt.Sprintf("源站分P内容或顺序已变更（当前共 %dP）", len(vd.Pages))
			}
		}
	}

	if conflictSummary != "" {
		// (d) Changed / removed / reordered CID -> record conflict in cache-conflicts.json without touching V1!
		var via *library.ItemVia
		if meta.Via != nil {
			cp := *meta.Via
			via = &cp
		}
		rec := cacheConflictRecord{
			ItemKey:           itemKey,
			Site:              "bilibili",
			Kind:              "video",
			TargetID:          bvid,
			AuthorUID:         firstNonEmpty(strconvFormatPosInt64(vd.Author.Mid), itemAuthorUIDString(meta)),
			AuthorName:        firstNonEmpty(vd.Author.Name, meta.Author.Name),
			Title:             firstNonEmpty(vd.Title, meta.Title, bvid),
			Origin:            firstNonEmpty(queueOrigin, "cache_queue"),
			ReasonKind:        ConflictReasonParts,
			LocalSummary:      summarizeLocalItem(meta),
			RemoteSummary:     conflictSummary,
			RemoteFingerprint: fp,
			Via:               via,
		}
		if b.conflicts != nil {
			vdCopy := vd
			b.stashConflictPrefetch(itemKey, fp, conflictPrefetchedPayload{Site: site.Bilibili, Video: &vdCopy})
			if saved, changed, cErr := b.conflicts.recordOrUpdate(rec); cErr == nil {
				if changed || saved.StageState == ConflictStageStatePending {
					b.notifyConflictPreCache(saved.Site)
				}
				if changed && b.events != nil {
					b.events.PublishSite(EventCacheConflictsChanged, saved.Site, saved.ItemKey)
				}
			}
		}
		b.advanceVersionReleasedSkipAutoRecheck(itemKey)
		if isQualityRecheckOrigin(queueOrigin) || shouldStampQualityRecheckedAt(meta, now) {
			b.stampQualityRecheckedAt(itemKey, now)
		}
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	// Detect missing pages (including newly added CIDs and legacy P1-only caches)
	// while recognizing shifted local CIDs after author removed an earlier part (DEC-102).
	dlCfg := b.GetSettings().Download
	var missingPages []int
	for _, pg := range vd.Pages {
		alreadyCached := false
		if pg.CID > 0 {
			alreadyCached = cachedCIDs[pg.CID]
		} else {
			alreadyCached = cachedPages[pg.Page]
		}
		if !alreadyCached {
			missingPages = append(missingPages, pg.Page)
		}
	}
	if library.NeedsCompletion(meta) || len(missingPages) > 0 {
		var pagesToFetch []int
		if library.NeedsCompletion(meta) {
			for _, pg := range vd.Pages {
				pagesToFetch = append(pagesToFetch, pg.Page)
			}
		} else {
			pagesToFetch = missingPages
		}
		if len(pagesToFetch) > 0 {
			detailCopy := vd
			tasks, enqErr := b.EnqueueVideoCache(probeCtx, download.VideoEnqueueRequest{
				BVID:   bvid,
				Detail: &detailCopy,
				Pages:  []int{pagesToFetch[0]},
				Source: "queue",
				ForMid: forMid,
			})
			if enqErr != nil {
				return queueEnqueued{}, enqErr
			}
			var ids []string
			for _, t := range tasks {
				ids = append(ids, t.TaskID)
			}
			var nextParts []queuePartEnqueuer
			var pendingPages []int
			for _, pNum := range pagesToFetch[1:] {
				pendingPages = append(pendingPages, pNum)
				nextParts = append(nextParts, b.makeBilibiliPartEnqueuer(bvid, &detailCopy, pNum, forMid))
			}
			return queueEnqueued{
				taskIDs:      ids,
				itemKey:      itemKey,
				title:        trimQueueSummaryTitle(firstNonEmpty(vd.Title, v.Title, bvid)),
				nextParts:    nextParts,
				pendingPages: pendingPages,
			}, nil
		}
	}

	// Refresh local metadata from latest GetItem before evaluating streams/extras.
	freshMeta, exists, gErr := b.lib.GetItem(itemKey)
	if gErr != nil || !exists {
		freshMeta = meta
	}
	if len(freshMeta.Parts) == 0 {
		stampRecheckedOnly(true)
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	// Evaluate missing extras across ALL cached parts (P1..PN, DEC-096).
	needChapters := false
	needDanmaku := false
	needSubtitles := false
	for _, lp := range freshMeta.Parts {
		if lp.CID <= 0 {
			continue
		}
		if _, onRemote := remoteCIDPage[lp.CID]; !onRemote {
			continue
		}
		if !lp.ChaptersChecked && len(lp.Chapters) == 0 && freshMeta.CacheStandardVersion < library.BilibiliVideoStandardVersion {
			needChapters = true
		}
		if dlCfg.SaveDanmaku && (strings.TrimSpace(lp.Danmaku) == "" || lp.DanmakuState != "saved") {
			needDanmaku = true
		}
		if dlCfg.SaveSubtitles && (lp.SubtitleState != "saved" || (dlCfg.IncludeAI && !lp.SubtitleIncludesAI)) {
			needSubtitles = true
		}
	}
	needCover := dlCfg.SaveCover && strings.TrimSpace(vd.Cover) != "" && (!hasMediaRole(freshMeta.Media, "cover") || bilibiliVideoCoverNeedsUpgrade(freshMeta))
	needExtras := needChapters || needDanmaku || needSubtitles || needCover

	// DEC-096 Request-saving optimization: when all cached parts' video/audio
	// streams are already at ceiling (requiring Available.ProbedAt >= PubTs + 72h
	// when PubTs > 0, #298), skip PlayURL completely (0 PlayURL calls)
	// and pass pre-fetched VideoDetail directly to CacheSupplementWithDetail!
	probedAfter72h := freshMeta.PubTs > 0 && library.BilibiliAllPartsProbedAfterPublishWindow(freshMeta)
	if bilibiliVideoStreamsAtCeiling(freshMeta, dlCfg, now) {
		freshMeta.RemotePartCount = len(vd.Pages)
		library.RecordTextHistoryOnUpdate(&freshMeta, vd.Title, vd.Desc, "queue_probe", now)
		if needExtras {
			// Persist RemotePartCount/header WITHOUT prematurely stamping CacheStandardVersion!
			if freshMeta.ItemDir != "" {
				_, _ = b.lib.SaveItemMetadataOnly(freshMeta.ItemDir, freshMeta)
			}
			detailCopy := vd
			t, sErr := b.dl.CacheSupplementWithDetail(probeCtx, freshMeta.RawID, "queue", &detailCopy)
			if sErr != nil {
				return queueEnqueued{}, sErr
			}
			b.events.PublishSite(EventTaskUpdated, string(site.Bilibili), "enqueued:supplement:"+freshMeta.RawID)
			return queueEnqueued{
				taskIDs: []string{t.TaskID},
				itemKey: itemKey,
				title:   trimQueueSummaryTitle(firstNonEmpty(vd.Title, freshMeta.Title, bvid)),
			}, nil
		}
		hasPendingSidecarDefrag := download.HasPendingBilibiliAudioSidecarDefrag(freshMeta)
		freshMeta.UpgradeCheckedAt = nowStr
		freshMeta.RecheckedAt = nowStr
		if isQualityRecheckOrigin(queueOrigin) || (probedAfter72h && shouldStampQualityRecheckedAt(freshMeta, now)) {
			freshMeta.QualityRecheckedAt = nowStr
		}
		if !hasPendingSidecarDefrag {
			freshMeta.RecheckedStandardVersion = library.BilibiliVideoStandardVersion
		}
		freshMeta.UpgradeAvailable = false
		freshMeta.UpgradeHint = ""
		if !hasPendingSidecarDefrag && bilibiliVideoCanStampStandardMeta(freshMeta) && freshMeta.CacheStandardVersion < library.BilibiliVideoStandardVersion {
			freshMeta.CacheStandardVersion = library.BilibiliVideoStandardVersion
		}
		if library.IsAutoRecheckVersionReleased(freshMeta) && freshMeta.SkipAutoRecheckVersion < library.BilibiliVideoStandardVersion {
			freshMeta.SkipAutoRecheckVersion = library.BilibiliVideoStandardVersion
		}
		if freshMeta.ItemDir != "" {
			_, _ = b.lib.SaveItemMetadataOnly(freshMeta.ItemDir, freshMeta)
		}
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	// Probe PlayURL across all cached parts not yet at stream ceiling (P1..PN).
	playOpts := b.bilibiliPlaySelectionOpts()
	anyBetter := false
	anyDowngraded := false
	probedAny := false
	for idx := range freshMeta.Parts {
		lp := freshMeta.Parts[idx]
		if lp.CID <= 0 {
			continue
		}
		if _, onRemote := remoteCIDPage[lp.CID]; !onRemote {
			continue
		}
		if bilibiliPartStreamAtCeilingForPubTs(freshMeta.PubTs, lp, dlCfg) {
			continue
		}
		probedAny = true
		partOpts := playOpts
		localExceedsCap := lp.Video.Quality > 0 && !bilibili.VideoAllowedByTargetQn(lp.Video.Quality, lp.Video.Width, lp.Video.Height, partOpts.TargetQn)
		if localExceedsCap {
			partOpts.TargetQn = bilibili.TargetQnForVideo(lp.Video.Quality, lp.Video.Width, lp.Video.Height)
			partOpts.PreserveVideoCeiling = &bilibili.VideoQualityCeiling{
				Quality: lp.Video.Quality,
				Width:   lp.Video.Width,
				Height:  lp.Video.Height,
			}
		}
		expectedDur := lp.Duration
		if rp, ok := remoteByCID[lp.CID]; ok && rp.Duration > 0 {
			expectedDur = rp.Duration
		} else if rp, ok := remoteByPage[lp.Page]; ok && rp.Duration > 0 {
			expectedDur = rp.Duration
		}
		partOpts.ExpectedDurationSec = expectedDur
		playPlan, pErr := b.bili.PlayURL(probeCtx, bvid, lp.CID, partOpts)
		if pErr != nil {
			isBlockedOrForbidden := bilibili.IsKind(pErr, bilibili.ErrKindForbidden) ||
				site.IsKind(pErr, site.ErrKindForbidden) ||
				site.IsKind(pErr, site.ErrKindBlocked)
			if bilibili.IsKind(pErr, bilibili.ErrKindUnavailable) ||
				site.IsKind(pErr, site.ErrKindUnavailable) ||
				isBlockedOrForbidden {
				// (c) Preview-only / restricted -> preserve V1 untouched & arm Gate C cooldown;
				// do not consume QualityRecheckedAt on forbidden/blocked responses.
				if queueOrigin == CacheQueueOriginBackfill && !isBlockedOrForbidden {
					b.settleBackfill(probeCtx, itemKey, true)
				} else {
					stampRecheckedOnly(!isBlockedOrForbidden)
				}
				return queueEnqueued{itemKey: itemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil
			}
			return queueEnqueued{}, pErr
		}
		playPlan.Available.ProbedAt = nowStr
		b.cacheBilibiliPlayPlan(bvid, lp.CID, partOpts, &playPlan)
		audioFloor := bilibili.EffectiveAudioFloor(lp.Audio.Quality, partOpts, playPlan.Available)
		videoCmp := bilibili.CompareVideoQuality(
			playPlan.Video.Quality, playPlan.Video.Width, playPlan.Video.Height,
			lp.Video.Quality, lp.Video.Width, lp.Video.Height,
		)
		videoBetter := !localExceedsCap && videoCmp > 0
		audioBetter := playPlan.Audio != nil && biliAudioPriority(playPlan.Audio.Quality) > biliAudioPriority(lp.Audio.Quality)
		videoDowngraded := videoCmp < 0
		audioDowngraded := audioFloor > 0 && (playPlan.Audio == nil || biliAudioPriority(playPlan.Audio.Quality) < biliAudioPriority(audioFloor))

		if videoDowngraded || audioDowngraded {
			anyDowngraded = true
			continue
		}
		freshMeta.Parts[idx].Available = library.PartAvailableInfo{
			AcceptQuality: playPlan.Available.AcceptQuality,
			Formats:       playPlan.Available.Formats,
			Returned:      playPlan.Available.Returned,
			BestVideo:     playPlan.Available.BestVideo,
			BestAudio:     playPlan.Available.BestAudio,
			HasDolby:      playPlan.Available.HasDolby,
			HasFlac:       playPlan.Available.HasFlac,
			ProbedAt:      nowStr,
			Downgraded:    playPlan.Available.Downgraded,
			DowngradeHint: playPlan.Available.DowngradeHint,
		}
		if videoBetter || audioBetter {
			anyBetter = true
			break
		}
	}

	if !probedAny || (anyDowngraded && !anyBetter) {
		// (c) Remote stream downgraded (e.g. lost VIP) -> preserve V1 untouched & arm Gate C cooldown;
		// do not permanently consume QualityRecheckedAt on downgrade so recheck can run once VIP/access recovers.
		stampRecheckedOnly(!anyDowngraded)
		return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
	}

	freshMeta.RemotePartCount = len(vd.Pages)

	// (b) Same-CID higher quality stream available -> enqueue upgrade!
	if anyBetter {
		freshMeta.UpgradeCheckedAt = nowStr
		freshMeta.RecheckedAt = nowStr
		freshMeta.UpgradeAvailable = true
		if freshMeta.ItemDir != "" {
			_, _ = b.lib.SaveItem(freshMeta.ItemDir, freshMeta)
		}
		t, uErr := b.dl.UpgradeWithSource(probeCtx, itemKey, "queue")
		if uErr != nil {
			return queueEnqueued{}, uErr
		}
		b.events.PublishSite(EventTaskUpdated, string(site.Bilibili), "enqueued:upgrade:"+itemKey)
		return queueEnqueued{
			taskIDs: []string{t.TaskID},
			itemKey: itemKey,
			title:   trimQueueSummaryTitle(firstNonEmpty(vd.Title, freshMeta.Title, bvid)),
		}, nil
	}

	// Check missing chapters / danmaku / subtitles across P1..PN WITHOUT prematurely
	// stamping CacheStandardVersion before CacheSupplement finishes (DEC-096).
	if needExtras {
		library.RecordTextHistoryOnUpdate(&freshMeta, vd.Title, vd.Desc, "queue_probe", now)
		freshMeta.UpgradeCheckedAt = nowStr
		freshMeta.RecheckedAt = nowStr
		if isQualityRecheckOrigin(queueOrigin) || shouldStampQualityRecheckedAt(freshMeta, now) {
			freshMeta.QualityRecheckedAt = nowStr
		}
		freshMeta.UpgradeAvailable = false
		freshMeta.UpgradeHint = ""
		if freshMeta.ItemDir != "" {
			_, _ = b.lib.SaveItem(freshMeta.ItemDir, freshMeta)
		}
		detailCopy := vd
		t, sErr := b.dl.CacheSupplementWithDetail(probeCtx, freshMeta.RawID, "queue", &detailCopy)
		if sErr != nil {
			return queueEnqueued{}, sErr
		}
		b.events.PublishSite(EventTaskUpdated, string(site.Bilibili), "enqueued:supplement:"+freshMeta.RawID)
		return queueEnqueued{
			taskIDs: []string{t.TaskID},
			itemKey: itemKey,
			title:   trimQueueSummaryTitle(firstNonEmpty(vd.Title, freshMeta.Title, bvid)),
		}, nil
	}

	// (a) No-op (already at current standard and streams probed): stamp RecheckedAt so subsequent sweeps skip with 0 calls!
	hasPendingSidecarDefrag := download.HasPendingBilibiliAudioSidecarDefrag(freshMeta)
	library.RecordTextHistoryOnUpdate(&freshMeta, vd.Title, vd.Desc, "queue_probe", now)
	freshMeta.UpgradeCheckedAt = nowStr
	freshMeta.RecheckedAt = nowStr
	if isQualityRecheckOrigin(queueOrigin) || shouldStampQualityRecheckedAt(freshMeta, now) {
		freshMeta.QualityRecheckedAt = nowStr
	}
	if !hasPendingSidecarDefrag {
		freshMeta.RecheckedStandardVersion = library.BilibiliVideoStandardVersion
	}
	freshMeta.UpgradeAvailable = false
	freshMeta.UpgradeHint = ""
	if !hasPendingSidecarDefrag && bilibiliVideoCanStampStandardMeta(freshMeta) && freshMeta.CacheStandardVersion < library.BilibiliVideoStandardVersion {
		freshMeta.CacheStandardVersion = library.BilibiliVideoStandardVersion
	}
	if library.IsAutoRecheckVersionReleased(freshMeta) && freshMeta.SkipAutoRecheckVersion < library.BilibiliVideoStandardVersion {
		freshMeta.SkipAutoRecheckVersion = library.BilibiliVideoStandardVersion
	}
	if freshMeta.ItemDir != "" {
		_, _ = b.lib.SaveItem(freshMeta.ItemDir, freshMeta)
	}
	return queueEnqueued{itemKey: itemKey, probedNoTask: true}, nil
}

func bilibiliVideoCanStampStandardMeta(meta library.ItemMetadata) bool {
	if meta.Status != "complete" || library.NeedsCompletion(meta) || len(meta.Missing) > 0 {
		return false
	}
	for _, part := range meta.Parts {
		if part.Available.Downgraded {
			return false
		}
	}
	return true
}

func (b *Backend) cacheBilibiliPlayPlan(bvid string, cid int64, opts bilibili.PlaySelectionOptions, plan *bilibili.PlayPlan) {
	if b == nil || b.dl == nil || plan == nil || cid <= 0 || strings.TrimSpace(bvid) == "" {
		return
	}
	cp := *plan
	b.dl.CacheBilibiliPlayPlan(bvid, cid, opts, &cp)
}
