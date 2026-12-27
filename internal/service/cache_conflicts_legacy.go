package service

import (
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/weibo"
)

var (
	reConflictEditCountCN     = regexp.MustCompile(`第\s*(\d{1,5})\s*次编辑`)
	reLegacySuperTopicInClean = regexp.MustCompile(`#([^#\r\n\[\]\s]+)\[超话\]#`)
)

// reconcileLegacyInlineURLConflicts inspects pending legacy false-positive
// conflicts and automatically reconciles:
//  1. pre-DEC-073 text_edited conflicts whose only difference is inline
//     parenthesized URLs (e.g. "名称超话 (sinaweibo://...)"),
//  2. synthetic placeholder body text conflicts where meta.Text stored a
//     fallback title (e.g. "X 帖子 <id>") while meta.Desc and remote text are empty,
//  3. empty-body fallback-title text_edited conflicts where an empty-body X/Weibo
//     post's display Title (borrowed from quoted/retweeted Origin, Card, Article,
//     or video title) was mistakenly compared against empty local body text,
//  4. Bilibili dynamic media_changed conflicts caused solely by legacy duplicate
//     entries in meta.Videos,
//  5. X unstitched-thread media_changed conflicts caused by UserTweets list slices.
//
// Offline reconciliation requires an exact SHA-256 match against rec.RemoteFingerprint
// so genuine text edits or media replacements are never dismissed.
func (b *Backend) reconcileLegacyInlineURLConflicts() {
	if b == nil || b.profile == ProfileRemote || b.conflicts == nil || b.lib == nil {
		return
	}
	candidates := b.conflicts.pendingLegacyReconcileCandidates()
	if len(candidates) == 0 {
		return
	}

	var resolvedSites []string
	var resolvedKeys []string
	var libraryChangedKeys []string
	for _, rec := range candidates {
		localMeta, ok, err := b.lib.GetItem(rec.ItemKey)
		if err != nil || !ok {
			b.conflicts.markNonLegacyTextConflict(rec.ID, rec.RemoteFingerprint)
			continue
		}
		if rec.ReasonKind == ConflictReasonMedia && strings.EqualFold(strings.TrimSpace(rec.Site), "x") {
			if matchesXUnstitchedThreadConflictFingerprint(rec, localMeta) {
				b.cancelConflictStageBeforeDismiss(rec.ID)
				if removed, ok := b.conflicts.removePendingByReasonIfMatchingPop(rec.ID, ConflictReasonMedia, rec.RemoteFingerprint); ok {
					b.cleanupDismissedConflictStageAfterRemove(removed, rec.StageDirName)
					resolvedSites = append(resolvedSites, rec.Site)
					resolvedKeys = append(resolvedKeys, rec.ItemKey)
				}
			} else {
				b.conflicts.markNonLegacyTextConflict(rec.ID, rec.RemoteFingerprint)
			}
			continue
		}
		var cleanedMeta library.ItemMetadata
		var hadLegacy bool
		switch rec.ReasonKind {
		case ConflictReasonText:
			cleanedMeta, hadLegacy = cleanLegacyTextInItem(localMeta, nil)
			if strings.EqualFold(rec.Site, "weibo") && rec.StageDirName != "" {
				manifest, stageErr := download.ReadConflictStageManifest(localMeta.ItemDir, rec.StageDirName)
				if stageErr == nil && manifest.RemoteFingerprint == rec.RemoteFingerprint && manifest.ItemKey == rec.ItemKey {
					var fixed bool
					cleanedMeta, fixed = library.RepairWeiboText(cleanedMeta, manifest.Meta)
					hadLegacy = hadLegacy || fixed
				}
			}
		case ConflictReasonMedia:
			if strings.EqualFold(strings.TrimSpace(rec.Site), "bilibili") && strings.EqualFold(strings.TrimSpace(rec.Kind), "dynamic") {
				if deduped, changed := library.DedupeVideoRefs(localMeta.Videos); changed {
					cleanedMeta = localMeta
					cleanedMeta.Videos = deduped
					hadLegacy = true
				}
			}
		}
		matchedLegacy := hadLegacy && conflictFingerprintMatchesLocal(rec, localMeta, cleanedMeta)
		if !matchedLegacy {
			if rec.ReasonKind == ConflictReasonText && matchesEmptyBodyFallbackTitleConflict(rec, localMeta) {
				if hadLegacy && strings.TrimSpace(localMeta.ItemDir) != "" {
					if _, saveErr := b.lib.SaveItemMetadataOnly(localMeta.ItemDir, cleanedMeta); saveErr != nil {
						b.logError("conflicts.reconcile_legacy_save", saveErr)
						continue
					}
					libraryChangedKeys = append(libraryChangedKeys, rec.ItemKey)
				}
				b.cancelConflictStageBeforeDismiss(rec.ID)
				if removed, ok := b.conflicts.removePendingIfUnchangedPop(rec); ok {
					b.cleanupDismissedConflictStageAfterRemove(removed, rec.StageDirName)
					b.logInfo(fmt.Sprintf("conflicts.dismissed_empty_body_title site=%s id=%s", rec.Site, rec.ID))
					resolvedSites = append(resolvedSites, rec.Site)
					resolvedKeys = append(resolvedKeys, rec.ItemKey)
				}
				continue
			}
			b.conflicts.markNonLegacyTextConflict(rec.ID, rec.RemoteFingerprint)
			continue
		}
		if strings.TrimSpace(localMeta.ItemDir) == "" {
			continue
		}
		if _, saveErr := b.lib.SaveItemMetadataOnly(localMeta.ItemDir, cleanedMeta); saveErr != nil {
			b.logError("conflicts.reconcile_legacy_save", saveErr)
			continue
		}
		b.cancelConflictStageBeforeDismiss(rec.ID)
		if removed, ok := b.conflicts.removePendingByReasonIfMatchingPop(rec.ID, rec.ReasonKind, rec.RemoteFingerprint); ok {
			b.cleanupDismissedConflictStageAfterRemove(removed, rec.StageDirName)
			resolvedSites = append(resolvedSites, rec.Site)
			resolvedKeys = append(resolvedKeys, rec.ItemKey)
			libraryChangedKeys = append(libraryChangedKeys, rec.ItemKey)
		}
	}

	if len(resolvedKeys) > 0 {
		b.cleanupConflictDownloadTasks(resolvedKeys)
	}
	if len(resolvedKeys) > 0 && b.events != nil {
		if len(resolvedKeys) == 1 {
			b.events.PublishSite(EventCacheConflictsChanged, resolvedSites[0], resolvedKeys[0])
			if len(libraryChangedKeys) > 0 {
				b.events.PublishSite(EventLibraryChanged, resolvedSites[0], resolvedKeys[0])
			}
		} else {
			batchSite := resolvedSites[0]
			for _, s := range resolvedSites[1:] {
				if s != batchSite {
					batchSite = ""
					break
				}
			}
			msg := fmt.Sprintf("reconciled_legacy:%d", len(resolvedKeys))
			b.events.PublishSite(EventCacheConflictsChanged, batchSite, msg)
			if len(libraryChangedKeys) > 0 {
				b.events.PublishSite(EventLibraryChanged, batchSite, msg)
			}
		}
	}
}

// matchesXUnstitchedThreadConflictFingerprint verifies bit-for-bit via SHA-256
// whether a pending X media_changed conflict was caused solely by comparing an
// unstitched focal tweet from UserTweets (omitting self_thread.id_str) against
// a locally cached multi-tweet self-reply thread.
func matchesXUnstitchedThreadConflictFingerprint(rec cacheConflictRecord, localMeta library.ItemMetadata) bool {
	targetFP := strings.TrimSpace(rec.RemoteFingerprint)
	if targetFP == "" || len(localMeta.Thread) <= 1 || len(localMeta.NotePages) == 0 {
		return false
	}
	targetID := strings.TrimSpace(firstNonEmpty(rec.TargetID, localMeta.RawID))
	if targetID == "" {
		return false
	}
	var focal *library.ItemThreadPart
	for i := range localMeta.Thread {
		if strings.TrimSpace(localMeta.Thread[i].ID) == targetID {
			focal = &localMeta.Thread[i]
			break
		}
	}
	if focal == nil || len(focal.MediaIndexes) == 0 || len(focal.MediaIndexes) >= len(localMeta.NotePages) {
		return false
	}
	var focalPages []library.NotePageRecord
	var focalAssets []string
	for _, idx := range focal.MediaIndexes {
		if idx >= 1 && idx <= len(localMeta.NotePages) {
			pg := localMeta.NotePages[idx-1]
			focalPages = append(focalPages, pg)
			if tok := library.SanitizeMediaToken(pg.MediaID); tok != "" {
				focalAssets = append(focalAssets, tok)
			}
		}
	}
	if len(focalPages) == 0 {
		return false
	}
	fpKind := "dynamic"
	fpPages := len(focalPages)
	fpVidDur := 0
	if len(focalPages) == 1 && strings.EqualFold(strings.TrimSpace(focalPages[0].Kind), "video") && !focalPages[0].GIF {
		fpKind = "video"
		fpPages = 0
		fpVidDur = focalPages[0].Duration
	}
	var texts []string
	seenText := make(map[string]bool)
	addText := func(s string) {
		if !seenText[s] {
			seenText[s] = true
			texts = append(texts, s)
		}
	}
	addText(focal.Text)
	addText(download.StripLegacyInlineURLSuffixes(focal.Text))
	if library.IsSyntheticPlaceholderText("x", targetID, focal.Text) {
		addText("")
	}
	editCounts := []int{max(0, localMeta.EditCount)}
	if localMeta.EditCount != 0 {
		editCounts = append(editCounts, 0)
	}
	for _, txt := range texts {
		for _, ec := range editCounts {
			if download.WorkConflictFingerprint("x", fpKind, targetID, focalAssets, ec, fpPages, fpVidDur, txt) == targetFP {
				return true
			}
		}
	}
	return false
}

// localItemHasEmptyFocalBody reports whether meta carries no real body prose on
// its focal post (treating legacy synthetic placeholder titles as empty).
func localItemHasEmptyFocalBody(meta library.ItemMetadata, targetID string) bool {
	if strings.TrimSpace(library.EffectiveBodyText(meta)) != "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(meta.Site), "x") && len(meta.Thread) > 0 {
		for _, seg := range meta.Thread {
			if strings.TrimSpace(seg.ID) == targetID {
				txt := strings.TrimSpace(seg.Text)
				if txt != "" && !library.IsSyntheticPlaceholderText("x", targetID, txt) {
					return false
				}
			}
		}
	}
	return true
}

func flattenSummaryTitle60(raw string) string {
	text := strings.Join(strings.Fields(strings.TrimSpace(raw)), " ")
	if text == "" {
		return ""
	}
	if utf8.RuneCountInString(text) > 60 {
		runes := []rune(text)
		return string(runes[:60]) + "…"
	}
	return text
}

// emptyBodyFallbackTitleCandidates collects the non-body display title values
// that buildPostSummaryTitle (or standalone video metadata) generates when a
// focal X or Weibo post has empty own body text (quoted/retweeted Origin text,
// Card title, Article title, or Weibo video title).
func emptyBodyFallbackTitleCandidates(meta library.ItemMetadata, siteID, kind, targetID string) []string {
	hasOriginSource := meta.Origin != nil &&
		(strings.TrimSpace(meta.Origin.Text) != "" ||
			strings.TrimSpace(meta.Origin.Title) != "" ||
			(meta.Origin.Card != nil && strings.TrimSpace(meta.Origin.Card.Title) != ""))
	hasCardSource := meta.Card != nil && strings.TrimSpace(meta.Card.Title) != ""
	hasArticleSource := meta.Article != nil && strings.TrimSpace(meta.Article.Title) != ""
	hasWeiboVideoTitle := siteID == "weibo" && (kind == "video" || meta.DouyinVideo != nil)

	if !hasOriginSource && !hasCardSource && !hasArticleSource && !hasWeiboVideoTitle {
		return nil
	}

	var out []string
	seen := make(map[string]bool, 6)
	add := func(raw string) {
		trimmed := strings.TrimSpace(raw)
		if trimmed != "" && !library.IsSyntheticPlaceholderText(siteID, targetID, trimmed) && !seen[trimmed] {
			seen[trimmed] = true
			out = append(out, trimmed)
		}
		if flat := flattenSummaryTitle60(raw); flat != "" && !library.IsSyntheticPlaceholderText(siteID, targetID, flat) && !seen[flat] {
			seen[flat] = true
			out = append(out, flat)
		}
	}

	add(meta.Title)
	if meta.Origin != nil {
		add(meta.Origin.Text)
		add(meta.Origin.Title)
		if meta.Origin.Card != nil {
			add(meta.Origin.Card.Title)
		}
	}
	if meta.Card != nil {
		add(meta.Card.Title)
	}
	if meta.Article != nil {
		add(meta.Article.Title)
	}
	return out
}

// matchesEmptyBodyFallbackTitleConflict verifies bit-for-bit via SHA-256 whether
// a pending text_edited conflict ("正文内容已编辑") was caused solely by comparing
// an empty-body X/Weibo post's non-body fallback display Title (from Origin, Card,
// Article, or video title) against empty local body text.
//
// When a pre-cached stage-manifest.json matching rec.RemoteFingerprint is present
// on disk, it additionally verifies (via metadata-only JSON read, zero media
// hashing) that the staged V2 metadata also has empty focal body text.
func matchesEmptyBodyFallbackTitleConflict(rec cacheConflictRecord, localMeta library.ItemMetadata) bool {
	targetFP := strings.TrimSpace(rec.RemoteFingerprint)
	if targetFP == "" || rec.State != ConflictStatePending || rec.ReasonKind != ConflictReasonText {
		return false
	}
	if !strings.Contains(rec.RemoteSummary, "正文内容已编辑") {
		return false
	}
	siteID := strings.ToLower(strings.TrimSpace(firstNonEmpty(rec.Site, localMeta.Site)))
	if siteID != "x" && siteID != "weibo" {
		return false
	}
	kind := strings.ToLower(strings.TrimSpace(firstNonEmpty(rec.Kind, localMeta.Kind)))
	targetID := strings.TrimSpace(firstNonEmpty(rec.TargetID, localMeta.RawID))
	if targetID == "" {
		return false
	}
	if !localItemHasEmptyFocalBody(localMeta, targetID) {
		return false
	}

	// If a matching pre-cached stage manifest exists on disk, ensure V2 itself
	// also has empty focal body text (never dismiss if V2 actually added text
	// that coincidentally equals the fallback title).
	if strings.TrimSpace(rec.StageDirName) != "" && strings.TrimSpace(localMeta.ItemDir) != "" {
		if manifest, err := download.ReadConflictStageManifest(localMeta.ItemDir, rec.StageDirName); err == nil {
			if strings.EqualFold(strings.TrimSpace(manifest.RemoteFingerprint), targetFP) &&
				!localItemHasEmptyFocalBody(manifest.Meta, targetID) {
				return false
			}
		}
	}

	localCopy := localMeta
	_, _ = library.DeriveMissingMediaIDs(&localCopy)

	cands := emptyBodyFallbackTitleCandidates(localCopy, siteID, kind, targetID)
	if len(cands) == 0 {
		return false
	}

	localSingleVid := localCopy.DouyinVideo != nil && len(localCopy.NotePages) == 0
	fpKind := "dynamic"
	fpPages := len(localCopy.NotePages)
	fpVidDur := 0
	if localSingleVid {
		fpKind = "video"
		fpPages = 0
		fpVidDur = localCopy.Duration
	}
	var assets []string
	if len(localCopy.AssetIDs) > 0 {
		assets = localCopy.AssetIDs
	} else if localSingleVid {
		if mid := metaVideoMediaID(localCopy); mid != "" {
			assets = []string{mid}
		}
	} else if len(localCopy.NotePages) > 0 {
		for _, pg := range localCopy.NotePages {
			if tok := library.SanitizeMediaToken(pg.MediaID); tok != "" {
				assets = append(assets, tok)
			}
		}
	}

	ec := max(0, localCopy.EditCount)
	for _, titleCand := range cands {
		if download.WorkConflictFingerprint(siteID, fpKind, targetID, assets, ec, fpPages, fpVidDur, titleCand) == targetFP {
			return true
		}
		if siteID == "weibo" && kind == "video" && fpKind != "video" {
			if download.WorkConflictFingerprint(siteID, "video", targetID, assets, ec, 0, localCopy.Duration, titleCand) == targetFP {
				return true
			}
		}
		if siteID == "x" && !localSingleVid && len(localCopy.NotePages) == 1 &&
			normalizeStoredNotePageKind(localCopy.NotePages[0].Kind, localCopy.NotePages[0].GIF) == "video" {
			if download.WorkConflictFingerprint(siteID, "video", targetID, assets, ec, 0, localCopy.NotePages[0].Duration, titleCand) == targetFP {
				return true
			}
		}
	}
	return false
}

func (b *Backend) cancelConflictStageBeforeDismiss(conflictID string) {
	if b != nil && b.conflictStager != nil && strings.TrimSpace(conflictID) != "" {
		b.conflictStager.CancelConflictAndWait(conflictID)
	}
}

func (b *Backend) cleanupDismissedConflictStageAfterRemove(removed cacheConflictRecord, fallbackStageDir string) {
	if b == nil {
		return
	}
	if b.conflictPrefetch != nil && strings.TrimSpace(removed.ItemKey) != "" {
		b.conflictPrefetch.DeleteItemKey(removed.ItemKey)
	}
	removedDir := strings.TrimSpace(removed.StageDirName)
	if removedDir != "" {
		b.removeConflictStageDirForItem(removed.ItemKey, removedDir)
	}
	fallbackDir := strings.TrimSpace(fallbackStageDir)
	if fallbackDir != "" && fallbackDir != removedDir {
		b.removeConflictStageDirForItem(removed.ItemKey, fallbackDir)
	}
}

// reconcileLiveNonConflictMedia dismisses a pending media_changed or part_changed
// conflict when live inspection proves there is no substantive text change and
// all media are either unchanged/upgradeable or pure deletion (DEC-102).
func (b *Backend) reconcileLiveNonConflictMedia(rec cacheConflictRecord) bool {
	if b == nil || b.profile == ProfileRemote || b.conflicts == nil {
		return false
	}
	if rec.State != ConflictStatePending || (rec.ReasonKind != ConflictReasonMedia && rec.ReasonKind != ConflictReasonParts) {
		return false
	}
	b.cancelConflictStageBeforeDismiss(rec.ID)
	removed, ok := b.conflicts.removePendingByReasonIfMatchingPop(rec.ID, rec.ReasonKind, rec.RemoteFingerprint)
	if !ok {
		return false
	}
	b.cleanupDismissedConflictStageAfterRemove(removed, rec.StageDirName)
	b.cleanupConflictDownloadTasks([]string{rec.ItemKey})
	if b.events != nil {
		b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
	}
	return true
}

// dismissMediaConflictsExplainedByLocalIDs dismisses pending media conflicts the
// missing local media ID guard raised once the current manifest carries every
// media ID and its fingerprint equals the one recorded at detection, so the
// remote side is the same media, edit count, page count, duration and text.
// It reads the conflict store and the current manifests rather than the items
// one pass touched, so IDs saved by an interrupted pass or a live inspection
// are covered too.
func (b *Backend) dismissMediaConflictsExplainedByLocalIDs() int {
	if b == nil || b.profile == ProfileRemote || b.conflicts == nil || b.lib == nil {
		return 0
	}
	var keys []string
	sites := make(map[string]bool)
	for _, rec := range b.conflicts.pendingByReason(ConflictReasonMedia) {
		if !library.IsMediaIDProtectedSite(rec.Site) || !download.IsMissingMediaIDGuardSummary(rec.RemoteSummary) {
			continue
		}
		// Older guard wording quotes the remote edit ("第 N 次编辑"); that count
		// describes the remote revision and must not stand in for the local one.
		exact := rec
		exact.RemoteSummary = ""
		cur, ok, err := b.lib.GetItem(rec.ItemKey)
		if err != nil || !ok || library.ItemHasMissingMediaIDs(cur) || !conflictFingerprintMatchesLocal(exact, cur, cur) {
			continue
		}
		b.cancelConflictStageBeforeDismiss(rec.ID)
		if removed, removedOK := b.conflicts.removePendingIfUnchangedPop(rec); removedOK {
			b.cleanupDismissedConflictStageAfterRemove(removed, rec.StageDirName)
			keys = append(keys, rec.ItemKey)
			sites[rec.Site] = true
		}
	}
	if len(keys) == 0 {
		return 0
	}
	b.cleanupConflictDownloadTasks(keys)
	if b.events != nil {
		batchSite := ""
		if len(sites) == 1 {
			for s := range sites {
				batchSite = s
			}
		}
		b.events.PublishSite(EventCacheConflictsChanged, batchSite, fmt.Sprintf("media_id_backfill:%d", len(keys)))
	}
	return len(keys)
}

// reconcileLiveLegacyTextConflict reconciles an existing pending text_edited conflict
// when a live comparison (fullCache inspection or ConflictDiff review) confirms that
// media is unchanged and normalized local/remote text are identical, differing only
// by pre-DEC-073 inline URL formatting or legacy synthetic placeholder body text.
func (b *Backend) reconcileLiveLegacyTextConflict(itemKey string, remoteLinks []TextLinkDTO) (library.ItemMetadata, bool) {
	if b == nil || b.profile == ProfileRemote || b.conflicts == nil || b.lib == nil {
		return library.ItemMetadata{}, false
	}
	rec, ok := b.conflicts.pendingTextConflictForItem(itemKey)
	if !ok {
		return library.ItemMetadata{}, false
	}
	localMeta, exists, err := b.lib.GetItem(rec.ItemKey)
	if err != nil || !exists || strings.TrimSpace(localMeta.ItemDir) == "" {
		return library.ItemMetadata{}, false
	}
	cleanedMeta, hadLegacy := cleanLegacyTextInItem(localMeta, remoteLinks)
	if !hadLegacy {
		return library.ItemMetadata{}, false
	}
	saved, saveErr := b.lib.SaveItemMetadataOnly(localMeta.ItemDir, cleanedMeta)
	if saveErr != nil {
		b.logError("conflicts.reconcile_live_legacy_save", saveErr)
		return library.ItemMetadata{}, false
	}
	b.cancelConflictStageBeforeDismiss(rec.ID)
	removed, removedOK := b.conflicts.removePendingIfMatchingPop(rec.ID, rec.RemoteFingerprint)
	if !removedOK {
		return saved, false
	}
	b.cleanupDismissedConflictStageAfterRemove(removed, rec.StageDirName)
	b.cleanupConflictDownloadTasks([]string{rec.ItemKey})
	if b.events != nil {
		b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
		b.events.PublishSite(EventLibraryChanged, rec.Site, rec.ItemKey)
	}
	return saved, true
}

// reconcileLiveEmptyBodyTextConflict dismisses a pending text_edited conflict
// ("正文内容已编辑") when live inspection (fullCache or ConflictDiff refresh)
// confirms both local and remote focal body text are empty and local carries a
// non-body fallback display title (covers legacy items whose offline SHA-256
// lacked MediaIDs/AssetIDs).
func (b *Backend) reconcileLiveEmptyBodyTextConflict(itemKey, remoteText string) bool {
	if b == nil || b.profile == ProfileRemote || b.conflicts == nil || b.lib == nil {
		return false
	}
	if strings.TrimSpace(remoteText) != "" {
		return false
	}
	rec, ok := b.conflicts.pendingTextConflictForItem(itemKey)
	if !ok || !strings.Contains(rec.RemoteSummary, "正文内容已编辑") {
		return false
	}
	siteID := strings.ToLower(strings.TrimSpace(rec.Site))
	if siteID != "x" && siteID != "weibo" {
		return false
	}
	localMeta, exists, err := b.lib.GetItem(rec.ItemKey)
	if err != nil || !exists {
		return false
	}
	kind := strings.ToLower(strings.TrimSpace(firstNonEmpty(rec.Kind, localMeta.Kind)))
	targetID := strings.TrimSpace(firstNonEmpty(rec.TargetID, localMeta.RawID))
	if targetID == "" || !localItemHasEmptyFocalBody(localMeta, targetID) {
		return false
	}
	if len(emptyBodyFallbackTitleCandidates(localMeta, siteID, kind, targetID)) == 0 {
		return false
	}
	b.cancelConflictStageBeforeDismiss(rec.ID)
	removed, removedOK := b.conflicts.removePendingIfUnchangedPop(rec)
	if !removedOK {
		return false
	}
	b.cleanupDismissedConflictStageAfterRemove(removed, rec.StageDirName)
	b.cleanupConflictDownloadTasks([]string{rec.ItemKey})
	b.logInfo(fmt.Sprintf("conflicts.dismissed_empty_body_title site=%s id=%s", rec.Site, rec.ID))
	if b.events != nil {
		b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
	}
	return true
}

// cleanLocalLegacyTextMetadata silently upgrades legacy inline URLs or clears
// synthetic placeholder body text on disk when live inspection confirms remote
// text matches without needing a conflict record.
func (b *Backend) cleanLocalLegacyTextMetadata(siteID, itemKey string, remoteLinks []TextLinkDTO) {
	if b == nil || b.profile == ProfileRemote || b.lib == nil || strings.TrimSpace(itemKey) == "" {
		return
	}
	fresh, ok, err := b.lib.GetItem(itemKey)
	if err != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return
	}
	cleaned, changed := cleanLegacyTextInItem(fresh, remoteLinks)
	if !changed {
		return
	}
	if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, cleaned); sErr == nil && b.events != nil {
		b.events.PublishSite(EventLibraryChanged, siteID, itemKey)
	}
}

// reconcileLiveBilibiliDupVideosConflict reconciles a pending Bilibili dynamic
// media_changed conflict when live inspection confirms that deduplicating legacy
// duplicate meta.Videos entries matches the remote dynamic exactly.
func (b *Backend) reconcileLiveBilibiliDupVideosConflict(itemKey string) (library.ItemMetadata, bool) {
	if b == nil || b.profile == ProfileRemote || b.conflicts == nil || b.lib == nil {
		return library.ItemMetadata{}, false
	}
	rec, ok := b.conflicts.pendingBilibiliDupVideoConflictForItem(itemKey)
	if !ok {
		return library.ItemMetadata{}, false
	}
	localMeta, exists, err := b.lib.GetItem(rec.ItemKey)
	if err != nil || !exists || strings.TrimSpace(localMeta.ItemDir) == "" {
		return library.ItemMetadata{}, false
	}
	deduped, changed := library.DedupeVideoRefs(localMeta.Videos)
	if !changed {
		return library.ItemMetadata{}, false
	}
	cleanedMeta := localMeta
	cleanedMeta.Videos = deduped
	saved, saveErr := b.lib.SaveItemMetadataOnly(localMeta.ItemDir, cleanedMeta)
	if saveErr != nil {
		b.logError("conflicts.reconcile_live_bili_dup_videos_save", saveErr)
		return library.ItemMetadata{}, false
	}
	b.cancelConflictStageBeforeDismiss(rec.ID)
	removed, removedOK := b.conflicts.removePendingByReasonIfMatchingPop(rec.ID, ConflictReasonMedia, rec.RemoteFingerprint)
	if !removedOK {
		return saved, false
	}
	b.cleanupDismissedConflictStageAfterRemove(removed, rec.StageDirName)
	b.cleanupConflictDownloadTasks([]string{rec.ItemKey})
	if b.events != nil {
		b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
		b.events.PublishSite(EventLibraryChanged, rec.Site, rec.ItemKey)
	}
	return saved, true
}

func (b *Backend) cleanLocalBilibiliDupVideosMetadata(itemKey string) {
	if b == nil || b.profile == ProfileRemote || b.lib == nil || strings.TrimSpace(itemKey) == "" {
		return
	}
	fresh, ok, err := b.lib.GetItem(itemKey)
	if err != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return
	}
	deduped, changed := library.DedupeVideoRefs(fresh.Videos)
	if !changed {
		return
	}
	fresh.Videos = deduped
	if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr == nil && b.events != nil {
		b.events.PublishSite(EventLibraryChanged, "bilibili", itemKey)
	}
}

// cleanLegacyTextInItem combines legacy synthetic placeholder body stripping
// and pre-DEC-073 inline parenthesized URL cleanup.
func cleanLegacyTextInItem(meta library.ItemMetadata, extraRemoteLinks []TextLinkDTO) (library.ItemMetadata, bool) {
	cleaned, stripped := library.StripSyntheticPlaceholderBody(meta)
	cleaned, hadInline := cleanLegacyInlineLinksInItem(cleaned, extraRemoteLinks)
	return cleaned, stripped || hadInline
}

func conflictFingerprintMatchesLocal(rec cacheConflictRecord, localMeta, cleanedMeta library.ItemMetadata) bool {
	targetFP := strings.TrimSpace(rec.RemoteFingerprint)
	if targetFP == "" {
		return false
	}
	for _, cand := range computeLocalCandidateFingerprints(rec, localMeta, cleanedMeta) {
		if cand != "" && cand == targetFP {
			return true
		}
	}
	return false
}

func computeLocalCandidateFingerprints(rec cacheConflictRecord, localMeta, cleanedMeta library.ItemMetadata) []string {
	siteID := strings.ToLower(strings.TrimSpace(firstNonEmpty(rec.Site, localMeta.Site)))
	kind := strings.ToLower(strings.TrimSpace(firstNonEmpty(rec.Kind, localMeta.Kind)))
	targetID := strings.TrimSpace(firstNonEmpty(rec.TargetID, localMeta.RawID))
	if siteID == "" || targetID == "" {
		return nil
	}

	switch siteID {
	case "weibo", "douyin", "x":
		localSingleVid := localMeta.DouyinVideo != nil && len(localMeta.NotePages) == 0
		fpKind := "dynamic"
		fpPages := len(localMeta.NotePages)
		fpVidDur := 0
		if localSingleVid {
			fpKind = "video"
			fpPages = 0
			fpVidDur = localMeta.Duration
		}
		var assets []string
		if len(localMeta.AssetIDs) > 0 {
			assets = localMeta.AssetIDs
		} else if localSingleVid {
			if mid := metaVideoMediaID(localMeta); mid != "" {
				assets = []string{mid}
			}
		} else if len(localMeta.NotePages) > 0 {
			for _, pg := range localMeta.NotePages {
				if tok := library.SanitizeMediaToken(pg.MediaID); tok != "" {
					assets = append(assets, tok)
				}
			}
		}

		focalText := firstNonEmpty(cleanedMeta.Text, cleanedMeta.Desc)
		if siteID == "douyin" {
			focalText = firstNonEmpty(cleanedMeta.Desc, cleanedMeta.Text)
		}

		editCounts := []int{max(0, localMeta.EditCount)}
		if localMeta.EditCount == 0 {
			if m := reConflictEditCountCN.FindStringSubmatch(rec.RemoteSummary); len(m) == 2 {
				if parsed, err := strconv.Atoi(m[1]); err == nil && parsed > 0 {
					editCounts = append(editCounts, parsed)
				}
			}
		}

		fps := make([]string, 0, len(editCounts)*2)
		for _, ec := range editCounts {
			fps = append(fps, download.WorkConflictFingerprint(
				siteID, fpKind, targetID, assets, ec, fpPages, fpVidDur, focalText,
			))
			if siteID == "weibo" && kind == "video" && fpKind != "video" {
				fps = append(fps, download.WorkConflictFingerprint(
					siteID, "video", targetID, assets, ec, 0, localMeta.Duration, focalText,
				))
			}
			if siteID == "x" && !localSingleVid && len(localMeta.NotePages) == 1 &&
				normalizeStoredNotePageKind(localMeta.NotePages[0].Kind, localMeta.NotePages[0].GIF) == "video" {
				fps = append(fps, download.WorkConflictFingerprint(
					siteID, "video", targetID, assets, ec, 0, localMeta.NotePages[0].Duration, focalText,
				))
			}
		}
		return fps

	case "bilibili":
		if kind == "video" {
			pages := make([]bilibili.VideoPage, 0, len(localMeta.Parts))
			for _, p := range localMeta.Parts {
				pages = append(pages, bilibili.VideoPage{
					Page:     p.Page,
					CID:      p.CID,
					Duration: p.Duration,
				})
			}
			return []string{
				download.BilibiliVideoConflictFingerprint(targetID, pages, cleanedMeta.Title, cleanedMeta.Desc),
			}
		}
		var imgURLs []string
		for _, mf := range localMeta.Media {
			if mf.Role == "image" && strings.TrimSpace(mf.Source) != "" {
				imgURLs = append(imgURLs, mf.Source)
			}
		}
		return []string{
			download.BilibiliDynamicConflictFingerprint(targetID, imgURLs, cleanedMeta.Videos, cleanedMeta.Title, cleanedMeta.Text),
		}
	}
	return nil
}

// cleanLegacyInlineLinksInItem converts pre-DEC-073 inline parenthesized URLs
// (e.g. "名称超话 (sinaweibo://pageinfo?containerid=...)" or "标题 (https://...)")
// in item text fields into clean readable text plus safe ItemLink records without
// modifying CachedAt, media files, or any other manifest fields.
func cleanLegacyInlineLinksInItem(meta library.ItemMetadata, extraRemoteLinks []TextLinkDTO) (library.ItemMetadata, bool) {
	out := meta
	if len(meta.Links) > 0 {
		out.Links = append([]library.ItemLink(nil), meta.Links...)
	}
	if meta.Origin != nil {
		origCopy := *meta.Origin
		if len(meta.Origin.Links) > 0 {
			origCopy.Links = append([]library.ItemLink(nil), meta.Origin.Links...)
		}
		out.Origin = &origCopy
	}

	siteID := strings.ToLower(strings.TrimSpace(meta.Site))
	var extracted []library.ItemLink
	changed := false

	if out.Text != "" {
		cleanText, links, textChanged := extractLegacyInlineLinksFromText(out.Text, siteID)
		if textChanged {
			out.Text = cleanText
			extracted = append(extracted, links...)
			changed = true
		}
	}
	if out.Desc != "" {
		cleanDesc, links, descChanged := extractLegacyInlineLinksFromText(out.Desc, siteID)
		if descChanged {
			out.Desc = cleanDesc
			extracted = append(extracted, links...)
			changed = true
		}
	}
	if out.Title != "" {
		cleanTitle, links, titleChanged := extractLegacyInlineLinksFromText(out.Title, siteID)
		if titleChanged {
			out.Title = cleanTitle
			extracted = append(extracted, links...)
			changed = true
		}
	}
	if out.Origin != nil && out.Origin.Text != "" {
		cleanOrig, origLinks, origChanged := extractLegacyInlineLinksFromText(out.Origin.Text, firstNonEmpty(out.Origin.Site, siteID))
		if origChanged {
			out.Origin.Text = cleanOrig
			out.Origin.Links = mergeSanitizedItemLinks(out.Origin.Links, origLinks)
			changed = true
		}
	}

	if !changed {
		return meta, false
	}

	// Merge any matching safe remote links (e.g. supertopic links whose local text had "#名称[超话]#").
	bodyForMatch := firstNonEmpty(out.Text, out.Desc)
	for _, rl := range extraRemoteLinks {
		lbl := strings.TrimSpace(rl.Label)
		u := strings.TrimSpace(rl.URL)
		if lbl != "" && u != "" && strings.Contains(bodyForMatch, lbl) {
			extracted = append(extracted, library.ItemLink{Label: lbl, URL: u})
		}
	}
	out.Links = mergeSanitizedItemLinks(out.Links, extracted)
	return out, true
}

func mergeSanitizedItemLinks(existing, extra []library.ItemLink) []library.ItemLink {
	combined := make([]library.ItemLink, 0, len(existing)+len(extra))
	combined = append(combined, existing...)
	combined = append(combined, extra...)
	sanitized := library.SanitizeItemLinks(combined)
	if len(sanitized) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(sanitized))
	out := make([]library.ItemLink, 0, len(sanitized))
	for _, l := range sanitized {
		key := l.Label + "\x00" + l.URL
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, l)
	}
	return out
}

// extractLegacyInlineLinksFromText strips legacy pre-DEC-073 parenthesized URL
// suffixes ("标题 (sinaweibo://...)", "标题 (https://...)", "标题 (http://...)",
// and fullwidth equivalents) and returns cleaned text plus extracted safe links.
func extractLegacyInlineLinksFromText(raw, siteID string) (cleaned string, links []library.ItemLink, changed bool) {
	if raw == "" {
		return "", nil, false
	}
	var sb strings.Builder
	sb.Grow(len(raw))

	for i := 0; i < len(raw); {
		openASCII := raw[i] == '('
		openFull := !openASCII && strings.HasPrefix(raw[i:], "（")
		if !openASCII && !openFull {
			_, w := utf8.DecodeRuneInString(raw[i:])
			sb.WriteString(raw[i : i+w])
			i += w
			continue
		}

		openLen := 1
		if openFull {
			openLen = len("（")
		}
		urlStart := i + openLen
		schemeKind := detectLegacyURLScheme(raw[urlStart:])
		if schemeKind == "" {
			sb.WriteString(raw[i:urlStart])
			i = urlStart
			continue
		}

		curOut := sb.String()
		trimmedOut := strings.TrimRight(curOut, " \t")
		if trimmedOut == "" {
			sb.WriteString(raw[i:urlStart])
			i = urlStart
			continue
		}
		lastRune, _ := utf8.DecodeLastRuneInString(trimmedOut)
		if lastRune == '\n' || lastRune == '\r' || unicode.IsSpace(lastRune) {
			sb.WriteString(raw[i:urlStart])
			i = urlStart
			continue
		}

		urlEnd, closeEnd, ok := scanParenthesizedInlineURL(raw, urlStart, openASCII)
		if !ok {
			sb.WriteString(raw[i:urlStart])
			i = urlStart
			continue
		}

		rawURL := strings.TrimSpace(raw[urlStart:urlEnd])
		label := extractTrailingLegacyLabel(trimmedOut)
		safeURL := normalizeLegacyExtractedURL(rawURL, siteID)
		if safeURL != "" && label != "" {
			links = append(links, library.ItemLink{
				Label: label,
				URL:   safeURL,
			})
		}

		if len(trimmedOut) < len(curOut) {
			sb.Reset()
			sb.WriteString(trimmedOut)
		}
		changed = true
		i = closeEnd
	}

	outText := sb.String()
	if strings.EqualFold(siteID, "weibo") && strings.Contains(outText, "[超话]#") {
		replaced := reLegacySuperTopicInClean.ReplaceAllString(outText, "${1}超话")
		if replaced != outText {
			outText = replaced
			changed = true
		}
	}
	if !changed {
		return raw, nil, false
	}
	return outText, library.SanitizeItemLinks(links), true
}

func detectLegacyURLScheme(rest string) string {
	if len(rest) >= len("sinaweibo://") && strings.EqualFold(rest[:len("sinaweibo://")], "sinaweibo://") {
		return "sinaweibo"
	}
	if len(rest) >= len("https://") && strings.EqualFold(rest[:len("https://")], "https://") {
		return "https"
	}
	if len(rest) >= len("http://") && strings.EqualFold(rest[:len("http://")], "http://") {
		return "http"
	}
	return ""
}

func scanParenthesizedInlineURL(s string, urlStart int, openASCII bool) (urlEnd, closeEnd int, ok bool) {
	sep := strings.Index(s[urlStart:], "://")
	if sep < 0 {
		return 0, 0, false
	}
	bodyStart := urlStart + sep + 3
	i := urlStart
	parenDepth := 0
	for i < len(s) {
		r, w := utf8.DecodeRuneInString(s[i:])
		if r <= 0x1f || r == 0x7f || unicode.IsSpace(r) || r == '<' || r == '>' || r == '"' || r == '\'' || r == '\\' {
			return 0, 0, false
		}
		if openASCII {
			if r == '(' {
				parenDepth++
			} else if r == ')' {
				if parenDepth == 0 {
					if i <= bodyStart {
						return 0, 0, false
					}
					return i, i + w, true
				}
				parenDepth--
			}
		} else if r == '）' {
			if i <= bodyStart {
				return 0, 0, false
			}
			return i, i + w, true
		}
		i += w
	}
	return 0, 0, false
}

func extractTrailingLegacyLabel(prefix string) string {
	end := len(prefix)
	start := end
	runes := 0
	for start > 0 {
		r, w := utf8.DecodeLastRuneInString(prefix[:start])
		if unicode.IsSpace(r) || isLegacyDiffLabelBoundary(r) {
			break
		}
		start -= w
		runes++
		if runes >= 64 {
			break
		}
	}
	cand := strings.TrimSpace(prefix[start:end])
	if cand == "" || strings.Contains(cand, "://") {
		return ""
	}
	return cand
}

func isLegacyDiffLabelBoundary(r rune) bool {
	switch r {
	case '，', '。', '：', '；', '！', '？', '、', '（', '）', '(', ')', '【', '】', '《', '》', '"', '\'', ',', ';', ':':
		return true
	default:
		return false
	}
}

func normalizeLegacyExtractedURL(rawURL, siteID string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(strings.ToLower(trimmed), "sinaweibo://") {
		return weibo.RewriteSafeSinaWeiboAppURL(trimmed)
	}
	if strings.EqualFold(siteID, "weibo") {
		return weibo.NormalizeWeiboJumpURL(trimmed, false)
	}
	sanitized := library.SanitizeItemLinks([]library.ItemLink{{Label: "link", URL: trimmed}})
	if len(sanitized) == 0 {
		return ""
	}
	return sanitized[0].URL
}

// sanitizeConflictDiffLinks filters and deduplicates hyperlinks for the in-memory
// CacheConflictDiffDTO payload so unsafe schemes, credentials, and signed media
// CDN URLs never surface in the diff modal.
func sanitizeConflictDiffLinks(links []TextLinkDTO) []TextLinkDTO {
	if len(links) == 0 {
		return nil
	}
	itemLinks := make([]library.ItemLink, 0, len(links))
	for _, l := range links {
		rawURL := strings.TrimSpace(l.URL)
		if strings.HasPrefix(strings.ToLower(rawURL), "sinaweibo://") {
			rawURL = weibo.RewriteSafeSinaWeiboAppURL(rawURL)
		}
		if rawURL == "" {
			continue
		}
		itemLinks = append(itemLinks, library.ItemLink{
			Label: strings.TrimSpace(l.Label),
			URL:   rawURL,
		})
	}
	clean := library.SanitizeItemLinks(itemLinks)
	if len(clean) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(clean))
	out := make([]TextLinkDTO, 0, len(clean))
	for _, l := range clean {
		key := l.Label + "\x00" + l.URL
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, TextLinkDTO{Label: l.Label, URL: l.URL})
	}
	return out
}

// extractSafeLinksFromDiffText extracts safe external hyperlinks from free text
// (handling legacy "标题 (sinaweibo://...)" / "标题 (http(s)://...)" as well as
// bare http(s):// URLs) for populating ConflictDiff LocalLinks/RemoteLinks when
// structured links are absent or incomplete.
func extractSafeLinksFromDiffText(text, siteID string) []TextLinkDTO {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var out []TextLinkDTO
	seenURL := make(map[string]bool)
	addLink := func(label, targetURL string) {
		if targetURL == "" || seenURL[targetURL] {
			return
		}
		seenURL[targetURL] = true
		if strings.TrimSpace(label) == "" {
			label = conciseDiffLinkLabel(targetURL)
		}
		out = append(out, TextLinkDTO{Label: label, URL: targetURL})
	}

	// 1. Legacy parenthesized "标题 (sinaweibo://...)" / "标题 (http(s)://...)"
	cleaned, legacyLinks, _ := extractLegacyInlineLinksFromText(text, siteID)
	for _, ll := range legacyLinks {
		addLink(ll.Label, ll.URL)
	}

	// 2. Remaining bare http:// / https:// / allowlisted sinaweibo:// tokens
	pos := 0
	for pos < len(cleaned) {
		relIdx, isSina := indexDiffInlineURLScheme(cleaned[pos:])
		if relIdx < 0 {
			break
		}
		start := pos + relIdx
		end := scanBareDiffURLEnd(cleaned, start)
		cand := strings.TrimRight(cleaned[start:end], ".,;:!?)]}\"'")
		safeURL := normalizeLegacyExtractedURL(cand, siteID)
		if safeURL != "" {
			addLink(conciseDiffLinkLabel(safeURL), safeURL)
		}
		if end <= start {
			if isSina {
				pos = start + len("sinaweibo://")
			} else {
				pos = start + 4
			}
		} else {
			pos = end
		}
	}
	return sanitizeConflictDiffLinks(out)
}

func indexDiffInlineURLScheme(s string) (idx int, isSina bool) {
	lower := strings.ToLower(s)
	best := -1
	bestSina := false
	check := func(p int, sina bool) {
		if p >= 0 && (best < 0 || p < best) {
			best = p
			bestSina = sina
		}
	}
	check(strings.Index(lower, "https://"), false)
	check(strings.Index(lower, "http://"), false)
	check(strings.Index(lower, "sinaweibo://"), true)
	return best, bestSina
}

func scanBareDiffURLEnd(s string, start int) int {
	i := start
	for i < len(s) {
		r, w := utf8.DecodeRuneInString(s[i:])
		if r <= 0x20 || r == 0x7f || unicode.IsSpace(r) || r == '"' || r == '\'' || r == '<' || r == '>' || r == '`' || r == '\\' || r > 0x7e {
			break
		}
		i += w
	}
	return i
}

func conciseDiffLinkLabel(cleanURL string) string {
	u, err := url.Parse(cleanURL)
	if err != nil || u.Host == "" {
		return "网页链接"
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	switch host {
	case "t.cn", "t.co":
		return "网页链接"
	case "weibo.com", "m.weibo.cn":
		lp := strings.ToLower(u.Path)
		switch {
		case strings.HasPrefix(lp, "/ttarticle/"):
			return "头条文章"
		case strings.HasPrefix(lp, "/tv/show/"):
			return "微博视频"
		case strings.HasPrefix(lp, "/p/100808"):
			return "微博超话"
		}
	}
	p := strings.TrimRight(u.Path, "/")
	if p == "" {
		return host
	}
	cand := host + p
	if utf8.RuneCountInString(cand) > 30 {
		runes := []rune(cand)
		return string(runes[:29]) + "…"
	}
	return cand
}
