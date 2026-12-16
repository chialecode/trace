package service

import (
	"reflect"
	"slices"
	"strings"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
)

func cloneXPostWithoutAvatars(post x.Post) x.Post {
	cp := post
	cp.Author.AvatarURL = ""
	if cp.Retweeted != nil {
		rt := cloneXPostWithoutAvatars(*cp.Retweeted)
		cp.Retweeted = &rt
	}
	if cp.Quoted != nil {
		qt := cloneXPostWithoutAvatars(*cp.Quoted)
		cp.Quoted = &qt
	}
	if len(cp.ThreadAncestors) > 0 {
		cp.ThreadAncestors = make([]x.Post, len(post.ThreadAncestors))
		for i, a := range post.ThreadAncestors {
			cp.ThreadAncestors[i] = cloneXPostWithoutAvatars(a)
		}
	}
	if len(cp.Thread) > 0 {
		cp.Thread = make([]x.Post, len(post.Thread))
		for i, t := range post.Thread {
			cp.Thread[i] = cloneXPostWithoutAvatars(t)
		}
	}
	return cp
}

func (b *Backend) buildXWorkPlanForEval(post x.Post, fallbackRawID string, localSingleVid, unstitchedThreadOnList bool) download.WorkDownloadPlan {
	var adapter *x.Adapter
	if b != nil {
		adapter = b.xAdapter
	}
	return buildXWorkPlanForEvalWithAdapter(adapter, post, fallbackRawID, localSingleVid, unstitchedThreadOnList)
}

func buildXWorkPlanForEvalWithAdapter(adapter *x.Adapter, post x.Post, fallbackRawID string, localSingleVid, unstitchedThreadOnList bool) download.WorkDownloadPlan {
	cp := cloneXPostWithoutAvatars(post)
	if strings.TrimSpace(cp.ID) == "" {
		cp.ID = firstNonEmpty(fallbackRawID, "eval")
	}
	if adapter == nil {
		adapter = evalFallbackXAdapter()
	}
	plan, err := buildXWorkPlanWithAdapter(adapter, &cp)
	if err != nil {
		plan = download.WorkDownloadPlan{
			Site:       site.X,
			Kind:       "dynamic",
			TargetID:   cp.ID,
			Title:      trimQueueSummaryTitle(cp.Text),
			Desc:       cp.Text,
			AuthorUID:  cp.Author.RestID,
			AuthorName: formatXDisplayName(cp.Author.Name, cp.Author.ScreenName),
		}
		plan.EditCount, plan.EditTs = xEditMetadata(&cp)
	}
	focalMediaItems, focalSingleVideo, _ := cp.EffectiveMediaWithOrigin()
	if unstitchedThreadOnList && focalSingleVideo != nil && len(plan.Pages) == 0 {
		plan.Pages = []download.PlannedNotePage{buildXPlannedPageFromMedia(*focalSingleVideo, 1)}
		plan.VideoURLs = nil
		plan.HLSOnly = false
	}
	if !unstitchedThreadOnList && plan.Article == nil && len(plan.Thread) == 0 &&
		len(focalMediaItems) == 1 && focalSingleVideo == nil &&
		focalMediaItems[0].Kind == x.MediaKindVideo && !focalMediaItems[0].GIF &&
		!focalMediaItems[0].HLSOnly && strings.TrimSpace(focalMediaItems[0].VideoURL) == "" &&
		localSingleVid {
		m := focalMediaItems[0]
		plan.Pages = nil
		plan.VideoURLs = nil
		plan.DurationSec = m.DurationSec
		plan.Width = m.Width
		plan.Height = m.Height
		plan.Bitrate = m.VideoBitrate
		if mk := library.SanitizeMediaToken(m.MediaKey); mk != "" {
			plan.MediaID = mk
			plan.AssetIDs = []string{mk}
		}
	}
	return plan
}

// 3. X posts 0-call list inspection.
func (b *Backend) inspectXCachedPost(post x.Post, meta library.ItemMetadata, queueOrigin string) cachedInspectDecision {
	dec := b.inspectXCachedPostDeferred(post, meta, queueOrigin)
	if dec.postInspect != nil {
		dec.postInspect()
		dec.postInspect = nil
	}
	return dec
}

func (b *Backend) inspectXCachedPostDeferred(post x.Post, meta library.ItemMetadata, queueOrigin string) (result cachedInspectDecision) {
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked := false
	defer func() {
		result.qualityChecked = qualityChecked
		result = b.finalizeVersionReleasedInspectDecision(meta, result)
		result = b.finalizeDelayedQualityRecheckDecision(meta, queueOrigin, qualityChecked, result)
	}()
	if post.Unavailable || post.IsPreviewDisplay {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	if post.OriginUnavailable && meta.Origin != nil && !meta.Origin.Unavailable {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	if post.IsQuote && post.Quoted == nil && !post.OriginUnavailable && meta.Origin != nil {
		return cachedInspectDecision{action: inspectSkipNoOp}
	}
	qualityChecked = true
	origMissingMediaIDs := library.ItemHasMissingMediaIDs(meta)

	// DEC-093 / DEC-096: Detect older X article posts (direct, retweeted, or
	// quoted) stored only as a degraded CardKindArticle stub (no ItemArticle)
	// so they upgrade via TweetDetail without tripping false text/media conflicts.
	localDegradedArticle := meta.Article == nil &&
		(xPostHasArticleSignal(&post, 0) ||
			(meta.Card != nil && strings.EqualFold(strings.TrimSpace(meta.Card.Kind), "article")) ||
			metaOriginHasArticleCard(meta.Origin, 0))
	if localDegradedArticle && meta.CacheStandardVersion < library.XCacheStandardVersion {
		return cachedInspectDecision{action: inspectEnqueue}
	}

	// Handle multi-tweet threads on UserTweets list where only the focal tweet is present in post,
	// slicing evalMeta down to the focal thread segment so EvaluateWorkPlan compares 1-to-1.
	hasFocalThreadPart := false
	if len(meta.Thread) > 1 && len(post.Thread) == 0 && len(post.ThreadAncestors) == 0 {
		for _, tp := range meta.Thread {
			if strings.TrimSpace(tp.ID) == strings.TrimSpace(post.ID) {
				hasFocalThreadPart = true
				break
			}
		}
	}
	unstitchedThreadOnList := hasFocalThreadPart ||
		(strings.TrimSpace(post.SelfThreadID) != "" && len(post.Thread) == 0 && len(post.ThreadAncestors) == 0 && len(meta.Thread) > 1)

	evalMeta := meta
	if unstitchedThreadOnList {
		evalMeta.Thread = nil
		for _, tp := range meta.Thread {
			if strings.TrimSpace(tp.ID) == strings.TrimSpace(post.ID) {
				evalMeta.DouyinVideo = nil
				if strings.TrimSpace(tp.Text) != "" {
					evalMeta.Text = tp.Text
					evalMeta.Desc = ""
				}
				var focalPages []library.NotePageRecord
				var focalAssets []string
				allFocalHaveID := true
				focalPaths := make(map[string]bool)
				for _, idx := range tp.MediaIndexes {
					if idx >= 1 && idx <= len(meta.NotePages) {
						pg := meta.NotePages[idx-1]
						mid := library.NotePageMediaID(meta, idx-1)
						if pg.MediaID == "" && mid != "" {
							pg.MediaID = mid
						}
						focalPages = append(focalPages, pg)
						if mid != "" {
							focalAssets = append(focalAssets, mid)
						} else {
							allFocalHaveID = false
						}
						for _, p := range []string{pg.Image, pg.Video, pg.Motion, pg.Cover} {
							if strings.TrimSpace(p) != "" {
								focalPaths[p] = true
							}
						}
					}
				}
				evalMeta.NotePages = focalPages
				if allFocalHaveID && len(focalAssets) > 0 {
					evalMeta.AssetIDs = focalAssets
				} else {
					evalMeta.AssetIDs = nil
				}
				if len(meta.Media) > 0 {
					var focalMedia []library.MediaFile
					for _, mf := range meta.Media {
						if focalPaths[mf.Path] {
							focalMedia = append(focalMedia, mf)
						}
					}
					evalMeta.Media = focalMedia
				}
				break
			}
		}
	}

	hasMissingVideoMP4 := slices.ContainsFunc(evalMeta.Missing, func(m library.MissingRecord) bool {
		return m.Item == "video.mp4"
	})
	localSingleVid := (evalMeta.DouyinVideo != nil || hasMissingVideoMP4) && len(evalMeta.NotePages) == 0
	plan := b.buildXWorkPlanForEval(post, meta.RawID, localSingleVid, unstitchedThreadOnList)

	remoteHasNewerEdit := false
	if len(post.EditTweetIDs) > 1 {
		latestID := strings.TrimSpace(post.EditTweetIDs[len(post.EditTweetIDs)-1])
		if latestID != "" && latestID != strings.TrimSpace(post.ID) && latestID != strings.TrimSpace(meta.RawID) {
			remoteHasNewerEdit = true
		}
	}
	if !remoteHasNewerEdit && meta.EditCount == 0 {
		plan.EditTs = 0
	}
	originTag := firstNonEmpty(queueOrigin, "cache_queue")
	saveCover := b == nil || b.settings == nil || b.GetSettings().Download.SaveCover
	report := download.EvaluateWorkPlan(evalMeta, plan, download.WorkEvalOptions{
		ItemKey:                    meta.ItemKey,
		RawID:                      post.ID,
		Origin:                     originTag,
		DownloadSettings:           settings.DownloadSettings{SaveCover: saveCover},
		TrustManifestMedia:         true,
		RemoteHasNewerEditRevision: remoteHasNewerEdit,
		Now:                        b.currentQualityRecheckNow(),
	})

	if report.IsConflict() {
		authorName := firstNonEmpty(formatXDisplayName(post.Author.Name, post.Author.ScreenName), meta.Author.Name)
		dec := b.conflictDecisionFromWorkReport(
			site.X, meta, report, originTag, post.ID,
			firstNonEmpty(post.Author.RestID, itemAuthorUIDString(meta)),
			authorName,
			firstNonEmpty(trimQueueSummaryTitle(post.Text), meta.Title, post.ID),
			nil,
		)
		if !unstitchedThreadOnList && !post.IsLongText && !post.OriginUnavailable && (post.SelfThreadID == "" || len(post.Thread) > 1) &&
			(len(plan.Pages) > 0 || len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0 || len(plan.HLSURLs) > 0 || !xPostHasValidDownloadableMedia(&post)) {
			planCopy := plan
			b.stashConflictPrefetch(dec.conflict.ItemKey, sanitizeConflictFingerprint(dec.conflict.RemoteFingerprint), conflictPrefetchedPayload{
				Site:     site.X,
				WorkPlan: &planCopy,
			})
		}
		return dec
	}

	var pi postInspectQueue
	if hasValidLocalCache(meta) && !unstitchedThreadOnList && !substantiveTextChanged(library.EffectiveBodyText(evalMeta), post.Text) {
		remoteLinks := MapSiteTextLinks(x.BuildPostLinks(&post))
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
				b.cleanLocalLegacyTextMetadata(string(site.X), itemKeyCopy, linksCopy)
			})
		} else if hasPendingTextConflict {
			itemKeyCopy := meta.ItemKey
			linksCopy := append([]TextLinkDTO(nil), remoteLinks...)
			postTextCopy := firstNonEmpty(post.FullThreadText(), post.Text)
			pi.add(func() {
				if _, ok := b.reconcileLiveLegacyTextConflict(itemKeyCopy, linksCopy); !ok {
					b.reconcileLiveEmptyBodyTextConflict(itemKeyCopy, postTextCopy)
				}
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
	// DEC-096: UserTweets only carries SelfThreadID (without stitched Thread);
	// trigger one TweetDetail lookup when below XCacheStandardVersion so new
	// self-reply segments & ThreadAncestors are backfilled and stamped current std.
	if strings.TrimSpace(post.SelfThreadID) != "" && meta.CacheStandardVersion < library.XCacheStandardVersion {
		return pi.apply(cachedInspectDecision{action: inspectEnqueue})
	}

	// DEC-091 / DEC-096 Tier 0 lock-free metadata backfill via postInspect.
	postCopy := post
	remoteSingleVid := len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || plan.HLSOnly || (plan.MediaID != "" && localSingleVid))
	needXMediaIDTier0 := origMissingMediaIDs || meta.NeedsMediaIDBackfill
	if !unstitchedThreadOnList && !report.IsPureDeletion {
		if remoteSingleVid && meta.DouyinVideo != nil {
			remKey := library.SanitizeMediaToken(plan.MediaID)
			curID := library.SanitizeMediaToken(meta.DouyinVideo.MediaID)
			if remKey != "" && (curID == "" || library.IsDerivedXURLMediaID(curID)) {
				needXMediaIDTier0 = true
			}
		} else if !remoteSingleVid {
			for i := 0; i < len(meta.NotePages) && i < len(plan.Pages); i++ {
				remKey := library.SanitizeMediaToken(plan.Pages[i].MediaID)
				curID := library.SanitizeMediaToken(meta.NotePages[i].MediaID)
				if remKey != "" && (curID == "" || library.IsDerivedXURLMediaID(curID)) {
					needXMediaIDTier0 = true
					break
				}
			}
		}
	}
	if b != nil && b.lib != nil && strings.TrimSpace(meta.ItemKey) != "" && (needXMediaIDTier0 || xNeedsTier0MetadataBackfill(meta, &postCopy)) {
		itemKeyCopy := meta.ItemKey
		keysCopy := append([]string(nil), plan.AssetIDs...)
		pageMediaKeys := make([]string, len(plan.Pages))
		for i, pg := range plan.Pages {
			pageMediaKeys[i] = library.SanitizeMediaToken(pg.MediaID)
		}
		canBackfillIDs := !unstitchedThreadOnList && !report.IsPureDeletion
		pi.add(func() {
			fresh, ok, gErr := b.lib.GetItem(itemKeyCopy)
			if gErr != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
				return
			}
			changed := false
			if canBackfillIDs {
				if dChanged, _ := library.DeriveMissingMediaIDsFromDiskIfMissing(&fresh); dChanged {
					changed = true
				}
				if remoteSingleVid && fresh.DouyinVideo != nil && len(keysCopy) > 0 && keysCopy[0] != "" {
					if fresh.DouyinVideo.MediaID == "" || library.IsDerivedXURLMediaID(fresh.DouyinVideo.MediaID) {
						fresh.DouyinVideo.MediaID = keysCopy[0]
						changed = true
					}
					if len(fresh.AssetIDs) == 0 || (len(fresh.AssetIDs) == 1 && library.IsDerivedXURLMediaID(fresh.AssetIDs[0])) {
						fresh.AssetIDs = []string{keysCopy[0]}
						changed = true
					}
				} else if !remoteSingleVid && len(fresh.NotePages) == len(pageMediaKeys) && len(pageMediaKeys) > 0 {
					anyPageUpdated := false
					for i := range fresh.NotePages {
						if pageMediaKeys[i] == "" {
							continue
						}
						if fresh.NotePages[i].MediaID == "" || library.IsDerivedXURLMediaID(fresh.NotePages[i].MediaID) {
							fresh.NotePages[i].MediaID = pageMediaKeys[i]
							if fresh.NotePages[i].VideoInfo != nil && (fresh.NotePages[i].VideoInfo.MediaID == "" || library.IsDerivedXURLMediaID(fresh.NotePages[i].VideoInfo.MediaID)) {
								fresh.NotePages[i].VideoInfo.MediaID = pageMediaKeys[i]
							}
							anyPageUpdated = true
							changed = true
						}
					}
					if fresh.Article == nil && anyPageUpdated && len(keysCopy) == len(fresh.NotePages) {
						fresh.AssetIDs = keysCopy
						changed = true
					}
				}
				if fresh.NeedsMediaIDBackfill && !library.ItemHasMissingMediaIDs(fresh) {
					fresh.NeedsMediaIDBackfill = false
					changed = true
				}
			}
			if fresh.CacheStandardVersion < library.XCacheStandardVersion {
				if syncXDiskImageDimensions(&fresh) {
					changed = true
				}
			}
			if applyXTier0MetadataBackfill(&fresh, &postCopy) {
				changed = true
			}
			if !changed {
				return
			}
			if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
				b.events.PublishSite(EventLibraryChanged, string(site.X), itemKeyCopy)
			}
		})
	}

	return pi.apply(cachedInspectDecision{action: inspectSkipNoOp})
}

func syncXDiskImageDimensions(meta *library.ItemMetadata) bool {
	if meta == nil || strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	changed := false
	decodedByPath := make(map[string][2]int)
	for i := range meta.Media {
		mf := &meta.Media[i]
		if mf.Role != "image" && mf.Role != "cover" {
			continue
		}
		if full, rErr := library.ResolveItemPath(meta.ItemDir, mf.Path); rErr == nil {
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
	for i := range meta.NotePages {
		pg := &meta.NotePages[i]
		if pg.Kind == "video" || pg.GIF || pg.Image == "" {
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
	return changed
}

func buildLibraryOriginFromXPost(post *x.Post) *library.ItemOrigin {
	if post == nil {
		return nil
	}
	var orig *x.Post
	if post.IsRetweet && post.Retweeted != nil {
		orig = post.Retweeted
	} else if post.IsQuote && post.Quoted != nil {
		orig = post.Quoted
	}
	if orig == nil {
		return nil
	}
	var card *library.ItemRichCard
	if orig.Card != nil {
		card = &library.ItemRichCard{
			Kind:  orig.Card.Kind,
			Label: orig.Card.Label,
			Title: orig.Card.Title,
			Desc:  orig.Card.Desc,
			URL:   x.SafePublicWebURL(orig.Card.URL),
		}
	}
	return &library.ItemOrigin{
		Site:         string(site.X),
		ID:           strings.TrimSpace(orig.ID),
		CanonicalURL: x.SafePublicWebURL(orig.CanonicalURL),
		Author: library.ItemAuthor{
			Site:     string(site.X),
			UID:      strings.TrimSpace(orig.Author.RestID),
			UniqueID: strings.TrimSpace(orig.Author.ScreenName),
			Name:     firstNonEmpty(strings.TrimSpace(orig.Author.Name), strings.TrimSpace(orig.Author.ScreenName), strings.TrimSpace(orig.Author.RestID)),
			Face:     x.SafePublicImageURL(orig.Author.AvatarURL),
		},
		PubTs:             orig.CreatedAt,
		Text:              strings.TrimSpace(orig.FullThreadText()),
		Links:             siteLinksToLibraryLinks(x.BuildPostLinks(orig)),
		Card:              card,
		InReplyTo:         buildLibraryReplyTarget(x.BuildPostReplyTarget(orig), string(site.X)),
		Origin:            buildLibraryOriginFromNested(x.BuildNestedOriginSummary(orig)),
		Unavailable:       orig.Unavailable || post.OriginUnavailable,
		UnavailableReason: firstNonEmpty(post.OriginUnavailableReason, orig.UnavailableReason),
	}
}

// xOriginReplacesUnidentified reports whether a remote origin should replace a
// local one that names no post: stored as unavailable without an ID (#412), or
// a bare reference to the same post (download.IsBareOriginReference). The remote origin
// must come from reading that post, so its author is known or it is marked
// unavailable with its ID. A post stored as unavailable under its ID is also
// replaced once it reads as available again.
func xOriginReplacesUnidentified(local, remote *library.ItemOrigin) bool {
	if local == nil || remote == nil {
		return false
	}
	remoteID := strings.TrimSpace(remote.ID)
	if remoteID == "" || (!remote.Unavailable && strings.TrimSpace(remote.Author.UID) == "") {
		return false
	}
	localID := strings.TrimSpace(local.ID)
	if local.Unavailable {
		return localID == "" || (localID == remoteID && !remote.Unavailable)
	}
	return localID == remoteID && download.IsBareOriginReference(local)
}

func xNeedsTier0MetadataBackfill(meta library.ItemMetadata, post *x.Post) bool {
	cp := meta
	if cp.Origin != nil {
		o := *cp.Origin
		cp.Origin = &o
	}
	if len(cp.Thread) > 0 {
		cp.Thread = append([]library.ItemThreadPart(nil), cp.Thread...)
	}
	return applyXTier0MetadataBackfill(&cp, post)
}

func applyXTier0MetadataBackfill(meta *library.ItemMetadata, post *x.Post) bool {
	if meta == nil || post == nil {
		return false
	}
	changed := false
	if meta.InReplyTo == nil {
		if rt := buildLibraryReplyTarget(x.BuildPostReplyTarget(post), string(site.X)); rt != nil {
			meta.InReplyTo = rt
			changed = true
		}
	}
	if len(meta.Links) == 0 {
		if links := siteLinksToLibraryLinks(x.BuildPostLinks(post)); len(links) > 0 {
			meta.Links = links
			changed = true
		}
	}
	if remoteOrigin := buildLibraryOriginFromXPost(post); remoteOrigin != nil {
		if meta.Origin == nil || xOriginReplacesUnidentified(meta.Origin, remoteOrigin) {
			// The stored nested snapshot still outlives a placeholder for it.
			if merged := download.PreserveStoredOrigin(remoteOrigin, meta.Origin); !reflect.DeepEqual(merged, meta.Origin) {
				meta.Origin = merged
				changed = true
			}
		} else {
			if meta.Origin.InReplyTo == nil && remoteOrigin.InReplyTo != nil {
				meta.Origin.InReplyTo = remoteOrigin.InReplyTo
				changed = true
			}
			if meta.Origin.Origin == nil && remoteOrigin.Origin != nil {
				meta.Origin.Origin = remoteOrigin.Origin
				changed = true
			} else if xOriginReplacesUnidentified(meta.Origin.Origin, remoteOrigin.Origin) {
				meta.Origin.Origin = remoteOrigin.Origin
				changed = true
			}
			if len(meta.Origin.Links) == 0 && len(remoteOrigin.Links) > 0 {
				meta.Origin.Links = remoteOrigin.Links
				changed = true
			}
			if meta.Origin.Author.UniqueID == "" && remoteOrigin.Author.UniqueID != "" {
				meta.Origin.Author.UniqueID = remoteOrigin.Author.UniqueID
				changed = true
			}
		}
	}
	if len(meta.Thread) > 0 {
		remoteByID := make(map[string]*x.Post, 1+len(post.Thread)+len(post.ThreadAncestors))
		remoteByID[strings.TrimSpace(post.ID)] = post
		for i := range post.ThreadAncestors {
			tp := &post.ThreadAncestors[i]
			remoteByID[strings.TrimSpace(tp.ID)] = tp
		}
		for i := range post.Thread {
			tp := &post.Thread[i]
			remoteByID[strings.TrimSpace(tp.ID)] = tp
		}
		for i := range meta.Thread {
			tp, ok := remoteByID[strings.TrimSpace(meta.Thread[i].ID)]
			if !ok || tp == nil {
				continue
			}
			if len(meta.Thread[i].Links) == 0 {
				if links := siteLinksToLibraryLinks(x.BuildPostLinks(tp)); len(links) > 0 {
					meta.Thread[i].Links = links
					changed = true
				}
			}
			if meta.Thread[i].Origin == nil && strings.TrimSpace(tp.ID) != strings.TrimSpace(post.ID) {
				if orig := buildLibraryOriginFromXPost(tp); orig != nil {
					meta.Thread[i].Origin = orig
					changed = true
				}
			}
		}
	}
	if normLabel := meta.NormalizeDisplayTypeLabel(); normLabel != "" && normLabel != strings.TrimSpace(meta.TypeLabel) {
		meta.TypeLabel = normLabel
		changed = true
	}
	if meta.Status == "complete" && len(meta.Missing) == 0 && meta.CacheStandardVersion < library.XCacheStandardVersion {
		meta.CacheStandardVersion = library.XCacheStandardVersion
		changed = true
	}
	return changed
}

func xPostHasValidDownloadableMedia(post *x.Post) bool {
	if post == nil {
		return false
	}
	items, singleVid, _ := post.EffectiveMediaWithOrigin()
	if singleVid != nil && ((!singleVid.HLSOnly && strings.TrimSpace(singleVid.VideoURL) != "") || strings.TrimSpace(singleVid.HLSURL) != "") {
		return true
	}
	for _, m := range items {
		switch m.Kind {
		case x.MediaKindPhoto:
			if strings.TrimSpace(m.ImageURL) != "" || strings.TrimSpace(m.PublicPreviewURL) != "" {
				return true
			}
		case x.MediaKindGIF:
			if strings.TrimSpace(m.VideoURL) != "" || strings.TrimSpace(m.HLSURL) != "" {
				return true
			}
		case x.MediaKindVideo:
			if (!m.HLSOnly && strings.TrimSpace(m.VideoURL) != "") || strings.TrimSpace(m.HLSURL) != "" {
				return true
			}
		}
	}
	return false
}

func xPostHasArticleSignal(p *x.Post, depth int) bool {
	if p == nil || depth > 3 {
		return false
	}
	if (p.Card != nil && p.Card.Kind == x.CardKindArticle) ||
		(p.Article != nil && p.Article.HasFullContent()) {
		return true
	}
	return xPostHasArticleSignal(p.Retweeted, depth+1) || xPostHasArticleSignal(p.Quoted, depth+1)
}

func metaOriginHasArticleCard(orig *library.ItemOrigin, depth int) bool {
	if orig == nil || depth > 4 {
		return false
	}
	if orig.Card != nil && strings.EqualFold(strings.TrimSpace(orig.Card.Kind), "article") {
		return true
	}
	return metaOriginHasArticleCard(orig.Origin, depth+1)
}
