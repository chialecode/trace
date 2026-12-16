package service

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/weibo"
)

func (b *Backend) buildWeiboWorkPlanForEval(post weibo.Post, fallbackRawID string) download.WorkDownloadPlan {
	var adapter *weibo.Adapter
	if b != nil {
		adapter = b.weiboAdapter
	}
	return buildWeiboWorkPlanForEvalWithAdapter(adapter, post, fallbackRawID)
}

func buildWeiboWorkPlanForEvalWithAdapter(adapter *weibo.Adapter, post weibo.Post, fallbackRawID string) download.WorkDownloadPlan {
	cp := post
	cp.Author.AvatarURL = ""
	if strings.TrimSpace(cp.Mid) == "" {
		cp.Mid = firstNonEmpty(fallbackRawID, "eval")
	}
	if cp.Retweeted != nil {
		rt := *cp.Retweeted
		rt.Author.AvatarURL = ""
		cp.Retweeted = &rt
	}
	if adapter == nil {
		adapter = evalFallbackWeiboAdapter()
	}
	plan, err := buildWeiboWorkPlanWithAdapter(adapter, &cp)
	if err != nil {
		plan = download.WorkDownloadPlan{
			Site:       site.Weibo,
			Kind:       "dynamic",
			TargetID:   cp.Mid,
			Title:      trimQueueSummaryTitle(cp.Text),
			Desc:       cp.Text,
			AuthorUID:  cp.Author.UID,
			AuthorName: cp.Author.ScreenName,
			EditCount:  max(0, cp.EditCount),
		}
	}
	images, video := cp.EffectiveMedia()
	if len(images) == 0 && video != nil {
		if oid := library.SanitizeMediaToken(video.ObjectID); oid != "" && plan.MediaID == "" {
			plan.MediaID = oid
			plan.AssetIDs = []string{oid}
		}
		if video.DurationSec > 0 && plan.DurationSec == 0 {
			plan.DurationSec = video.DurationSec
		}
		if len(plan.CoverURLs) == 0 && strings.TrimSpace(video.CoverURL) != "" {
			plan.CoverURLs = []string{strings.TrimSpace(video.CoverURL)}
		}
		if video.Selected != nil && plan.QualityName == "" && plan.VideoGear == "" && video.Selected.ShortEdge > 0 {
			plan.QualityName = fmt.Sprintf("%dP", video.Selected.ShortEdge)
		}
	}
	for i := 0; i < len(plan.Pages) && i < len(images); i++ {
		if vs := images[i].VideoStream; vs != nil {
			if plan.Pages[i].VideoWidth == 0 {
				plan.Pages[i].VideoWidth = vs.Width
			}
			if plan.Pages[i].VideoHeight == 0 {
				plan.Pages[i].VideoHeight = vs.Height
			}
			if len(plan.Pages[i].VideoURLs) == 0 && strings.TrimSpace(vs.URL) != "" {
				plan.Pages[i].VideoURLs = []string{strings.TrimSpace(vs.URL)}
			}
			if plan.Pages[i].DurationSec == 0 {
				plan.Pages[i].DurationSec = vs.DurationSec
			}
			if plan.Pages[i].ExpectedSize == 0 {
				plan.Pages[i].ExpectedSize = vs.Size
			}
			if plan.Pages[i].QualityName == "" && plan.Pages[i].Gear == "" && vs.ShortEdge > 0 {
				plan.Pages[i].QualityName = fmt.Sprintf("%dP", vs.ShortEdge)
			}
		}
	}
	if len(images) == 0 && video == nil && len(plan.CoverURLs) == 0 {
		if cardCover := weiboRemoteCardCoverURL(cp); cardCover != "" {
			plan.CoverURLs = []string{cardCover}
		}
	}
	return plan
}

// 2. Weibo posts 0-call list inspection.
func (b *Backend) inspectWeiboCachedPost(post weibo.Post, meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
	dec := b.inspectWeiboCachedPostDeferred(post, meta, queueOrigin)
	if dec.postInspect != nil {
		dec.postInspect()
		dec.postInspect = nil
	}
	return dec
}

// inspectWeiboCachedPostDeferred performs the pure read-only comparison of a
// cached Weibo item while deferring any metadata write / synchronous event
// publication into dec.postInspect so callers holding cacheQueueManager.mu
// never perform disk/SQLite writes or publish events under the queue lock.
func (b *Backend) inspectWeiboCachedPostDeferred(post weibo.Post, meta library.ItemMetadata, queueOrigin string) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked := false
	defer func() {
		result.qualityChecked = qualityChecked
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
		result = b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, qualityChecked, result)
	}()
	if post.Unavailable {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	if post.Retweeted != nil && post.Retweeted.Unavailable && meta.Origin != nil && !meta.Origin.Unavailable {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}

	images, singleVideo := post.EffectiveMedia()
	remoteSingleVid := singleVideo != nil && !singleVideo.AudioOnly && len(images) == 0
	mediaAbbreviated := post.MediaIncomplete || post.OriginIncomplete || (post.Retweeted != nil && post.Retweeted.MediaIncomplete)
	legacyListVideo := remoteSingleVid && singleVideo != nil && singleVideo.LegacyFallback && !singleVideo.TVComponentChecked
	qualityChecked = !mediaAbbreviated && !legacyListVideo

	originTag := firstNonEmpty(queueOrigin, "cache_queue")
	removeWM := b.weiboRemoveWatermarkEnabled()
	saveCover := b == nil || b.settings == nil || b.GetSettings().Download.SaveCover
	now := b.currentQualityRecheckNow()
	plan := b.buildWeiboWorkPlanForEval(post, meta.RawID)

	var pi postInspectQueue
	reconcileLegacyText := func() {
		fullRemoteTextAvailable := !post.IsLongText || post.LongTextFetched
		if !hasValidLocalCache(meta) || !fullRemoteTextAvailable || substantiveTextChanged(library.EffectiveBodyText(meta), post.Text) {
			return
		}
		remoteLinks := MapSiteTextLinks(post.Links)
		hasPendingTextConflict := b.conflicts != nil && b.conflicts.hasPendingTextConflictForItem(meta.ItemKey)
		if cleanedMeta, hadLegacy := cleanLegacyTextInItem(meta, remoteLinks); hadLegacy {
			itemKeyCopy := meta.ItemKey
			linksCopy := append([]TextLinkDTO(nil), remoteLinks...)
			meta = cleanedMeta
			pi.add(func() {
				if hasPendingTextConflict {
					_, _ = b.reconcileLiveLegacyTextConflict(itemKeyCopy, linksCopy)
					return
				}
				b.cleanLocalLegacyTextMetadata(string(site.Weibo), itemKeyCopy, linksCopy)
			})
		} else if hasPendingTextConflict {
			itemKeyCopy := meta.ItemKey
			linksCopy := append([]TextLinkDTO(nil), remoteLinks...)
			postTextCopy := firstNonEmpty(post.Text, post.TextRaw)
			pi.add(func() {
				if _, ok := b.reconcileLiveLegacyTextConflict(itemKeyCopy, linksCopy); !ok {
					b.reconcileLiveEmptyBodyTextConflict(itemKeyCopy, postTextCopy)
				}
			})
		}
	}

	// If list payload is abbreviated (MediaIncomplete / OriginIncomplete), never
	// raise false ConflictReasonMedia; still run text/edit conflict evaluation
	// via EvaluateWorkPlan, then enqueue when upgrade/backfill is needed, else skip.
	if mediaAbbreviated {
		if hasValidLocalCache(meta) {
			textMeta := meta
			textMeta.Media = nil
			textMeta.NotePages = nil
			textMeta.DouyinVideo = nil
			textMeta.AssetIDs = nil
			textMeta.Status = "complete"
			textPlan := plan
			textPlan.Pages = nil
			textPlan.VideoURLs = nil
			textPlan.OriginalURLs = nil
			textPlan.CoverURLs = nil
			textPlan.MediaID = ""
			textPlan.AssetIDs = nil
			textReport := download.EvaluateWorkPlan(textMeta, textPlan, download.WorkEvalOptions{
				ItemKey:             meta.ItemKey,
				RawID:               post.Mid,
				Origin:              originTag,
				TrustManifestMedia:  true,
				DisableWeiboNoWM:    true,
				RemoteTextTruncated: post.IsLongText && !post.LongTextFetched,
				RemoteIsLongText:    post.IsLongText,
				Now:                 now,
			})
			if textReport.IsConflict() {
				return b.conflictDecisionFromWorkReport(
					site.Weibo, meta, textReport, originTag, post.Mid,
					firstNonEmpty(post.Author.UID, itemAuthorUIDString(meta)),
					firstNonEmpty(post.Author.ScreenName, meta.Author.Name),
					firstNonEmpty(trimQueueSummaryTitle(post.Text), meta.Title, post.Mid),
					nil,
				)
			}
			reconcileLegacyText()
		}
		needCompletion := library.NeedsCompletion(meta) && !allMissingAreWeiboUnavailable(meta.Missing)
		needNoWM := removeWM && library.WeiboNeedsNoWMBackfill(meta, true)
		needEditHist := post.EditCount > 0 && len(meta.EditHistory) == 0 && meta.CacheStandardVersion < library.WeiboCacheStandardVersion
		needLongText := post.IsLongText && weiboTextLooksTruncated(firstNonEmpty(meta.Text, meta.Desc), post.Text, post.LongTextFetched)
		needStandardUpgrade := meta.CacheStandardVersion < library.WeiboCacheStandardVersion &&
			(!allMissingAreWeiboUnavailable(meta.Missing) || weiboNeedsQualityBackfill(meta, removeWM))
		if needCompletion || needNoWM || needEditHist || needLongText || weiboHasPlaceholderGIFOnDisk(meta) || needStandardUpgrade {
			return pi.apply(cachedInspectDecision{action: inspectEnqueue})
		}
		return pi.apply(cachedInspectDecision{action: inspectSkipNoOp})
	}

	evalPlan := plan
	if legacyListVideo {
		// WB-4: List-cache (mymblog) LegacyFallback video has NOT run /tv/api/component
		// and omits playback_list size/bitrate metadata.
		// Strip fallback stream quality metrics so EvaluateWorkPlan checks conflicts and
		// pure-deletion cleanly without falsely classifying 360p fallback as downgrade/upgrade.
		evalPlan.Width = 0
		evalPlan.Height = 0
		evalPlan.FPS = 0
		evalPlan.Bitrate = 0
		evalPlan.QualityName = ""
		evalPlan.VideoGear = ""
		evalPlan.DynamicRange = ""
		// Corroborated stale-metadata videos (cached with real MP4 duration < stale
		// Weibo API duration) cannot re-run size+bitrate corroboration during list-only
		// LegacyFallback polls because ExpectedSize/Bitrate are absent. When the same
		// MediaID matches and local.Duration falls inside corroborable bounds (<= stale
		// remote duration, >= 10s, >= 50% of remote), avoid raising a false duration
		// conflict on list polls while still flagging MediaID changes, shorter remote
		// durations, and full statuses/show checks.
		if evalPlan.ExpectedSize == 0 && meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "" &&
			meta.Duration >= 10 && evalPlan.DurationSec > meta.Duration &&
			float64(meta.Duration) >= float64(evalPlan.DurationSec)*0.50 {
			lMediaID := library.SingleVideoMediaID(meta)
			pMediaID := library.SanitizeMediaToken(evalPlan.MediaID)
			if pMediaID == "" && len(evalPlan.AssetIDs) > 0 {
				pMediaID = library.SanitizeMediaToken(evalPlan.AssetIDs[0])
			}
			if lMediaID != "" && pMediaID != "" && !library.MediaIDsConflict(string(site.Weibo), lMediaID, pMediaID) {
				evalPlan.DurationSec = meta.Duration
			}
		}
	}
	report := download.EvaluateWorkPlan(meta, evalPlan, download.WorkEvalOptions{
		ItemKey:             meta.ItemKey,
		RawID:               post.Mid,
		Origin:              originTag,
		DownloadSettings:    settings.DownloadSettings{SaveCover: saveCover},
		TrustManifestMedia:  true,
		DisableWeiboNoWM:    !removeWM || !library.WeiboNeedsNoWMBackfill(meta, true),
		RemoteTextTruncated: post.IsLongText && !post.LongTextFetched,
		RemoteIsLongText:    post.IsLongText,
		Now:                 now,
	})

	if report.IsConflict() {
		dec := b.conflictDecisionFromWorkReport(
			site.Weibo, meta, report, originTag, post.Mid,
			firstNonEmpty(post.Author.UID, itemAuthorUIDString(meta)),
			firstNonEmpty(post.Author.ScreenName, meta.Author.Name),
			firstNonEmpty(trimQueueSummaryTitle(post.Text), meta.Title, post.Mid),
			nil,
		)
		if !post.IsLongText && !post.MediaIncomplete && !post.OriginIncomplete && post.EditCount == 0 && !legacyListVideo {
			planCopy := plan
			b.stashConflictPrefetch(dec.conflict.ItemKey, sanitizeConflictFingerprint(dec.conflict.RemoteFingerprint), conflictPrefetchedPayload{
				Site:     site.Weibo,
				WorkPlan: &planCopy,
			})
		}
		return dec
	}
	reconcileLegacyText()

	if legacyListVideo {
		if meta.CacheStandardVersion < library.WeiboCacheStandardVersion ||
			(!report.IsPureDeletion && meta.DouyinVideo == nil) ||
			(library.NeedsCompletion(meta) && !allMissingAreWeiboUnavailable(meta.Missing)) ||
			weiboHasPlaceholderGIFOnDisk(meta) {
			return pi.apply(cachedInspectDecision{action: inspectEnqueue})
		}
		return pi.apply(cachedInspectDecision{action: inspectSkipNoOp})
	}

	if report.IsDegraded() {
		return pi.apply(cachedInspectDecision{action: inspectSkipNoOp})
	}
	if report.Verdict == download.WorkVerdictSafeSuperset ||
		report.Verdict == download.WorkVerdictSafeUpgrade ||
		(report.Verdict == download.WorkVerdictSafePureDeletion && report.HasSafeWork()) {
		return pi.apply(cachedInspectDecision{action: inspectEnqueue})
	}
	if post.IsLongText && !post.LongTextFetched {
		if localBody := strings.TrimSpace(firstNonEmpty(meta.Text, meta.Desc)); localBody != "" &&
			weiboTextLooksTruncated(localBody, post.Text, false) {
			return pi.apply(cachedInspectDecision{action: inspectEnqueue})
		}
	}

	// Tier 0 lock-free metadata backfill: structured Links / Origin.Links, EditCount sync,
	// MediaID/AssetIDs backfill (#295), GIF:true flag repair on valid non-placeholder
	// local .gif slots, disk media metric sync, and uniform WeiboCacheStandardVersion (v6).
	remoteAssets := plan.AssetIDs
	remoteItemLinks := siteLinksToLibraryLinks(post.Links)
	var remoteOrigLinks []library.ItemLink
	if post.Retweeted != nil && len(post.Retweeted.Links) > 0 {
		remoteOrigLinks = siteLinksToLibraryLinks(post.Retweeted.Links)
	}
	needGIFFlagTier0 := weiboNeedsGIFFlagRepair(meta, images, report.PureDeletionMatches)
	needMediaIDTier0 := report.DerivedLocalMediaIDs || ((meta.NeedsMediaIDBackfill || library.ItemHasMissingMediaIDs(meta)) && len(remoteAssets) > 0)
	if !report.IsPureDeletion {
		if remoteSingleVid && meta.DouyinVideo != nil && meta.DouyinVideo.MediaID == "" && len(remoteAssets) > 0 {
			needMediaIDTier0 = true
		}
		if !remoteSingleVid {
			for i := 0; i < len(meta.NotePages) && i < len(plan.Pages); i++ {
				if meta.NotePages[i].MediaID == "" && plan.Pages[i].MediaID != "" {
					needMediaIDTier0 = true
					break
				}
			}
		}
	}
	needTier0 := (len(meta.Links) == 0 && len(remoteItemLinks) > 0) ||
		(meta.Origin != nil && len(meta.Origin.Links) == 0 && len(remoteOrigLinks) > 0) ||
		(post.EditCount > 0 && meta.EditCount == 0) ||
		needGIFFlagTier0 ||
		needMediaIDTier0 ||
		weiboCanStampV4Tier0(meta, removeWM, post.EditCount)
	if needTier0 && b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" {
		itemKeyCopy := meta.ItemKey
		editCountCopy := post.EditCount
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
			if !pureDelCopy {
				if len(fresh.AssetIDs) == 0 && len(assetsCopy) > 0 {
					fresh.AssetIDs = assetsCopy
					changed = true
				}
				if remoteSingleVid && fresh.DouyinVideo != nil && fresh.DouyinVideo.MediaID == "" && len(assetsCopy) > 0 {
					fresh.DouyinVideo.MediaID = assetsCopy[0]
					changed = true
				}
				if !remoteSingleVid {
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
			}
			if fresh.NeedsMediaIDBackfill && !library.ItemHasMissingMediaIDs(fresh) {
				fresh.NeedsMediaIDBackfill = false
				changed = true
			}
			if len(fresh.Links) == 0 && len(remoteItemLinks) > 0 {
				fresh.Links = append([]library.ItemLink(nil), remoteItemLinks...)
				changed = true
			}
			if fresh.Origin != nil && len(fresh.Origin.Links) == 0 && len(remoteOrigLinks) > 0 {
				fresh.Origin.Links = append([]library.ItemLink(nil), remoteOrigLinks...)
				changed = true
			}
			if editCountCopy > 0 && fresh.EditCount == 0 {
				fresh.EditCount = editCountCopy
				changed = true
			}
			if repairWeiboGIFFlagsInMeta(&fresh) {
				changed = true
			}
			if syncWeiboLocalMediaMetricsInMeta(&fresh) {
				changed = true
			}
			if weiboCanStampV4Tier0(fresh, removeWM, editCountCopy) {
				stampWeiboStandardAndNoWMState(&fresh)
				changed = true
			}
			if !changed {
				return
			}
			if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
				b.events.PublishSite(EventLibraryChanged, string(site.Weibo), itemKeyCopy)
			}
		})
	}

	return pi.apply(cachedInspectDecision{action: inspectSkipNoOp})
}

func weiboNeedsGIFFlagRepair(meta library.ItemMetadata, images []weibo.ImageAsset, pureDelMatches []int) bool {
	if len(images) == 0 || len(meta.NotePages) == 0 {
		return false
	}
	for i, img := range images {
		if img.Kind != weibo.MediaKindGIF {
			continue
		}
		li := i
		if len(pureDelMatches) > 0 {
			if i >= len(pureDelMatches) {
				break
			}
			li = pureDelMatches[i]
		}
		if li < 0 || li >= len(meta.NotePages) {
			continue
		}
		pg := meta.NotePages[li]
		if !pg.GIF && weiboRelPathIsGIF(pg.Image) {
			return true
		}
	}
	return false
}

func compareWeiboVideoQuality(local *library.DouyinVideoInfo, remote *weibo.VideoStream) (upgraded bool, downgraded bool) {
	return compareWeiboVideoQualityInDirAt("", local, remote, time.Now().UTC())
}

func compareWeiboVideoQualityInDir(itemDir string, local *library.DouyinVideoInfo, remote *weibo.VideoStream) (upgraded bool, downgraded bool) {
	return compareWeiboVideoQualityInDirAt(itemDir, local, remote, time.Now().UTC())
}

// compareWeiboVideoQualityInDirAt delegates Weibo video quality comparison
// directly to download.CompareWeiboVideoQuality so on-disk probing,
// checked-ceiling anti-loop guards, dynamic-range ranking, and bitrate/FPS
// hysteresis stay single-sourced without fabricating synthetic plans.
func compareWeiboVideoQualityInDirAt(itemDir string, local *library.DouyinVideoInfo, remote *weibo.VideoStream, now time.Time) (upgraded bool, downgraded bool) {
	if local == nil || remote == nil {
		return false, false
	}
	qualityName := firstNonEmpty(remote.QualityLabel, remote.Label)
	videoGear := firstNonEmpty(remote.Label, remote.QualityLabel)
	if qualityName == "" && videoGear == "" && remote.ShortEdge > 0 {
		qualityName = fmt.Sprintf("%dP", remote.ShortEdge)
	}
	return download.CompareWeiboVideoQuality(itemDir, local, download.VideoStreamMetrics{
		Width:        remote.Width,
		Height:       remote.Height,
		FPS:          remote.FPS,
		Bitrate:      remote.Bitrate,
		Bytes:        remote.Size,
		QualityName:  qualityName,
		Gear:         videoGear,
		Codec:        remote.Codec,
		DynamicRange: remote.DynamicRange,
	}, now)
}

func weiboFindMediaFileByRole(media []library.MediaFile, role string) (library.MediaFile, bool) {
	for _, mf := range media {
		if mf.Role == role {
			return mf, true
		}
	}
	return library.MediaFile{}, false
}

func weiboEffectiveLocalImageDimsWithDir(dirCache *verifiedItemDirCache, relPath string, manifestW, manifestH int) (w, h int, decoded bool) {
	if dirCache != nil && strings.TrimSpace(relPath) != "" {
		if full, err := dirCache.resolveRead(relPath); err == nil {
			if dw, dh, ok := download.DecodeImageDimensions(full); ok {
				return dw, dh, true
			}
		}
	}
	return manifestW, manifestH, false
}

func weiboRelPathIsGIF(relPath string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(relPath)), ".gif")
}

func weiboSlotUnavailableInMissing(missing []library.MissingRecord, slotItem string) bool {
	want := strings.ToLower(strings.TrimSpace(slotItem))
	if want == "" || len(missing) == 0 {
		return false
	}
	for _, m := range missing {
		if strings.ToLower(strings.TrimSpace(m.Item)) == want &&
			strings.Contains(m.Reason, download.WeiboImageUnavailableReason) {
			return true
		}
	}
	return false
}

func weiboMediaSlotMissingKey(role, relPath string) string {
	clean := strings.ToLower(strings.TrimSpace(filepath.ToSlash(relPath)))
	if role == "cover" {
		if strings.HasPrefix(clean, "images/") {
			if idx, ok := parseLeadingPositiveDecimal(strings.TrimPrefix(clean, "images/")); ok {
				return fmt.Sprintf("page_%02d.cover", idx)
			}
		}
		return "cover"
	}
	if role == "image" && strings.HasPrefix(clean, "images/") {
		if idx, ok := parseLeadingPositiveDecimal(strings.TrimPrefix(clean, "images/")); ok {
			return fmt.Sprintf("page_%02d", idx)
		}
	}
	return ""
}

func parseLeadingPositiveDecimal(s string) (int, bool) {
	n := 0
	digits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
		digits++
		if digits > 6 {
			return 0, false
		}
	}
	return n, digits > 0 && n > 0
}

func weiboHasPlaceholderGIFOnDisk(meta library.ItemMetadata) bool {
	return download.WeiboHasLocalPlaceholderGIF(meta)
}

func weiboHasPlaceholderGIFOnDiskWithDir(meta library.ItemMetadata, dirCache *verifiedItemDirCache) bool {
	if dirCache == nil {
		return false
	}
	return download.WeiboHasLocalPlaceholderGIFWithVerifier(meta, dirCache.ensureVerified)
}

func weiboURLPathLooksCompressed(rawURL string) bool {
	return site.WeiboImageURLLooksCompressed(rawURL)
}

func weiboRemoteCardCoverURL(post weibo.Post) string {
	if post.Card != nil && strings.TrimSpace(post.Card.CoverURL) != "" {
		return strings.TrimSpace(post.Card.CoverURL)
	}
	if post.Retweeted != nil && post.Retweeted.Card != nil && strings.TrimSpace(post.Retweeted.Card.CoverURL) != "" {
		return strings.TrimSpace(post.Retweeted.Card.CoverURL)
	}
	return ""
}

// weiboInspectNeedsQualityUpgrade delegates Weibo media-quality upgrade
// detection directly to download.EvaluateWorkPlan (excluding NoWM/EditHistory/
// LongText/superset/missing triggers handled separately by Tier C2 backfill).
func weiboInspectNeedsQualityUpgrade(
	meta library.ItemMetadata,
	post weibo.Post,
	images []weibo.ImageAsset,
	_ *weibo.VideoAsset,
	_ bool,
	saveCover bool,
) (needUpgrade bool, needGIFFlagTier0 bool) {
	if weiboHasPlaceholderGIFOnDisk(meta) {
		return true, false
	}
	evalMeta := meta
	if evalMeta.Status == "" {
		evalMeta.Status = "complete"
	}
	plan := buildWeiboWorkPlanForEvalWithAdapter(nil, post, evalMeta.RawID)
	plan.Desc = library.EffectiveBodyText(evalMeta)
	plan.EditCount = evalMeta.EditCount
	report := download.EvaluateWorkPlan(evalMeta, plan, download.WorkEvalOptions{
		DownloadSettings:   settings.DownloadSettings{SaveCover: saveCover},
		TrustManifestMedia: true,
		DisableWeiboNoWM:   true,
	})
	if report.IsDegraded() || report.IsConflict() {
		return false, false
	}
	for _, reason := range report.SafeWorkReasons {
		switch reason {
		case "unprotected_local", "superset_enrichment", "incomplete_or_missing",
			"long_text_expansion", "weibo_nowm", "weibo_edit_history":
			continue
		default:
			return true, false
		}
	}
	return false, weiboNeedsGIFFlagRepair(meta, images, report.PureDeletionMatches)
}

func repairWeiboGIFFlagsInMeta(meta *library.ItemMetadata) bool {
	if meta == nil {
		return false
	}
	mediaByPath := make(map[string]library.MediaFile, len(meta.Media))
	for _, mf := range meta.Media {
		if mf.Path != "" {
			mediaByPath[mf.Path] = mf
		}
	}
	changed := false
	for i := range meta.NotePages {
		rel := strings.TrimSpace(meta.NotePages[i].Image)
		if !meta.NotePages[i].GIF && strings.HasSuffix(strings.ToLower(rel), ".gif") {
			mf := mediaByPath[meta.NotePages[i].Image]
			if download.IsWeiboLocalPlaceholderImage(meta.ItemDir, meta.NotePages[i].Image, mf.Source, firstPositiveInt(mf.Width, meta.NotePages[i].Width), firstPositiveInt(mf.Height, meta.NotePages[i].Height), false) {
				continue
			}
			meta.NotePages[i].GIF = true
			changed = true
		}
	}
	for i := range meta.Media {
		rel := strings.TrimSpace(meta.Media[i].Path)
		if !meta.Media[i].GIF && strings.HasSuffix(strings.ToLower(rel), ".gif") {
			if download.IsWeiboLocalPlaceholderImage(meta.ItemDir, meta.Media[i].Path, meta.Media[i].Source, meta.Media[i].Width, meta.Media[i].Height, false) {
				continue
			}
			meta.Media[i].GIF = true
			changed = true
		}
	}
	return changed
}

// syncWeiboLocalMediaMetricsInMeta updates manifest image/cover dimensions and
// probed MP4 video metrics (width/height/FPS/bitrate/codec) from actual files on
// disk prior to stamping WeiboCacheStandardVersion (v6). Watermark-free
// companions (role "image_nowm") are untouched.
func syncWeiboLocalMediaMetricsInMeta(meta *library.ItemMetadata) bool {
	if meta == nil || strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	changed := false
	dimsByPath := make(map[string][2]int, len(meta.Media))
	for i := range meta.Media {
		mf := &meta.Media[i]
		if (mf.Role != "image" && mf.Role != "cover") || strings.TrimSpace(mf.Path) == "" {
			continue
		}
		if full, err := library.ResolveItemPath(meta.ItemDir, mf.Path); err == nil {
			if dw, dh, ok := download.DecodeImageDimensions(full); ok {
				dimsByPath[mf.Path] = [2]int{dw, dh}
				if mf.Width != dw || mf.Height != dh {
					mf.Width = dw
					mf.Height = dh
					changed = true
				}
			}
		}
	}
	for i := range meta.NotePages {
		pg := &meta.NotePages[i]
		if pg.Image != "" {
			if d, ok := dimsByPath[pg.Image]; ok {
				if pg.Width != d[0] || pg.Height != d[1] {
					pg.Width = d[0]
					pg.Height = d[1]
					changed = true
				}
			}
		}
		if pg.VideoInfo != nil {
			eff, _, probed := download.ProbeWeiboLocalVideoInfo(meta.ItemDir, *pg.VideoInfo)
			if probed && weiboVideoMetricsDiffer(*pg.VideoInfo, eff) {
				*pg.VideoInfo = eff
				if eff.Width > 0 {
					pg.Width = eff.Width
				}
				if eff.Height > 0 {
					pg.Height = eff.Height
				}
				changed = true
			}
		}
	}
	if meta.DouyinVideo != nil {
		eff, _, probed := download.ProbeWeiboLocalVideoInfo(meta.ItemDir, *meta.DouyinVideo)
		if probed && weiboVideoMetricsDiffer(*meta.DouyinVideo, eff) {
			*meta.DouyinVideo = eff
			for i := range meta.Media {
				if meta.Media[i].Role == "video" && (meta.Media[i].Path == eff.File || eff.File == "") {
					if eff.Width > 0 && eff.Height > 0 {
						meta.Media[i].Width = eff.Width
						meta.Media[i].Height = eff.Height
					}
				}
			}
			changed = true
		}
	}
	return changed
}

func weiboVideoMetricsDiffer(a, b library.DouyinVideoInfo) bool {
	return a.Width != b.Width || a.Height != b.Height || a.FPS != b.FPS ||
		a.Bitrate != b.Bitrate || a.Codec != b.Codec || a.DynamicRange != b.DynamicRange
}

func weiboCanStampV4Tier0(meta library.ItemMetadata, removeWM bool, remoteEditCount int) bool {
	if library.IsAutoRecheckSkipped(meta) || meta.Status != "complete" || len(meta.Missing) > 0 || meta.CacheStandardVersion >= library.WeiboCacheStandardVersion {
		return false
	}
	if weiboHasPlaceholderGIFOnDisk(meta) {
		return false
	}
	if remoteEditCount > 0 && len(meta.EditHistory) == 0 {
		return false
	}
	if meta.EditCount > 0 && len(meta.EditHistory) == 0 {
		return false
	}
	if removeWM && library.WeiboNeedsNoWMBackfill(meta, true) {
		return false
	}
	return true
}

// stampWeiboStandardAndNoWMState records WeiboNoWMState based on the item's
// pre-stamp evaluation state and advances CacheStandardVersion to
// WeiboCacheStandardVersion (v6). Pure offline Tier 0 / Tier A paths never
// probe /oslarge/, so missing static slots are marked "checked" ONLY when
// WeiboNoWMAlreadyEvaluated was already true prior to stamping; otherwise they
// become "pending" so enabling WeiboRemoveWatermark later still backfills them.
func stampWeiboStandardAndNoWMState(meta *library.ItemMetadata) {
	if meta == nil {
		return
	}
	alreadyEval := library.WeiboNoWMAlreadyEvaluated(*meta)
	missingNoWM := len(library.WeiboStaticImageSlotsMissingNoWM(*meta)) > 0
	if missingNoWM {
		if alreadyEval {
			meta.WeiboNoWMState = library.WeiboNoWMStateChecked
		} else {
			meta.WeiboNoWMState = library.WeiboNoWMStatePending
		}
	} else if library.WeiboHasStaticImageSlots(*meta) {
		meta.WeiboNoWMState = library.WeiboNoWMStateChecked
	}
	meta.CacheStandardVersion = library.WeiboCacheStandardVersion
}

func weiboTextLooksTruncated(localBody, remoteText string, remoteLongFetched bool) bool {
	trimmed := strings.TrimSpace(localBody)
	if trimmed == "" {
		return false
	}
	for _, suf := range []string{
		"...展开", "…展开",
		"...全文", "…全文",
		"展开全文", "查看全文",
	} {
		if strings.HasSuffix(trimmed, suf) {
			return true
		}
	}
	if download.LooksLikeTruncatedTextPrefix(trimmed, remoteText) {
		return true
	}
	if remoteLongFetched && utf8.RuneCountInString(strings.TrimSpace(remoteText)) > utf8.RuneCountInString(trimmed)+10 {
		if strings.HasSuffix(trimmed, "...") || strings.HasSuffix(trimmed, "…") {
			return true
		}
		if download.LooksLikeTruncatedTextPrefix(trimmed, remoteText) {
			return true
		}
	}
	return false
}

func allMissingAreWeiboUnavailable(missing []library.MissingRecord) bool {
	if len(missing) == 0 {
		return false
	}
	for _, m := range missing {
		if !strings.Contains(m.Reason, download.WeiboImageUnavailableReason) &&
			!strings.Contains(m.Reason, download.WeiboHLSOnlyMissingReason) {
			return false
		}
	}
	return true
}

// isSafeWeiboSupersetEnrichment delegates Weibo superset-enrichment detection
// directly to download.EvaluateWorkPlan without allocating a dummy Backend.
func isSafeWeiboSupersetEnrichment(meta library.ItemMetadata, post weibo.Post, _ []weibo.ImageAsset, _ *weibo.VideoAsset, _ bool) bool {
	evalMeta := meta
	evalMeta.Status = "complete"
	plan := buildWeiboWorkPlanForEvalWithAdapter(nil, post, evalMeta.RawID)
	plan.Desc = library.EffectiveBodyText(evalMeta)
	plan.EditCount = evalMeta.EditCount
	report := download.EvaluateWorkPlan(evalMeta, plan, download.WorkEvalOptions{
		TrustManifestMedia: true,
		DisableWeiboNoWM:   true,
	})
	return report.IsSuperset
}
