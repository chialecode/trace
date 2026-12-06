package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
)

type backfillMatchedItem struct {
	itemKey     string
	title       string
	overrides   []download.WeiboBackfillSlotOverride
	remoteLinks []TextLinkDTO
}

type siteBackfillMatchedItem struct {
	itemKey string
	meta    library.ItemMetadata
	douyin  *douyin.WorkDetail
	xPost   *x.Post
}

type weiboBackfillBuckets struct {
	offlineLinkOnly []library.ItemMetadata
	fastCDN         []library.ItemMetadata
	subscribedByUID map[string][]library.ItemMetadata
	subscribedUIDs  []string
	fallbackDetail  []library.ItemMetadata
	summary         BackfillSummaryDTO
}

func weiboNeedsLegacyLinkUpgrade(meta library.ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Weibo)) || meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return false
	}
	if meta.Status != "complete" && meta.Status != "partial" {
		return false
	}
	_, hadLegacy := cleanLegacyInlineLinksInItem(meta, nil)
	return hadLegacy
}

func (b *Backend) subscribedWeiboUIDSet() map[string]bool {
	return b.subscribedSiteUIDSet(site.Weibo)
}

func (b *Backend) subscribedSiteUIDSet(siteID site.ID) map[string]bool {
	out := make(map[string]bool)
	if b == nil || b.subs == nil || !siteID.Valid() {
		return out
	}
	subs, err := b.subs.List()
	if err != nil {
		return out
	}
	for _, sub := range subs {
		for _, acc := range sub.Accounts {
			if strings.EqualFold(strings.TrimSpace(acc.Site), string(siteID)) {
				if norm, uErr := site.NormalizeUID(siteID, acc.UID); uErr == nil && norm != "" {
					out[norm] = true
				}
			}
		}
	}
	return out
}

func (b *Backend) groupSiteBackfillSubscribed(siteID site.ID, cands []library.ItemMetadata) ([]string, map[string][]library.ItemMetadata) {
	byUID := make(map[string][]library.ItemMetadata)
	subSet := b.subscribedSiteUIDSet(siteID)
	if len(subSet) == 0 {
		return nil, byUID
	}
	for _, meta := range cands {
		ownerUID := ""
		if meta.Via != nil && strings.TrimSpace(meta.Via.UID) != "" {
			if norm, err := site.NormalizeUID(siteID, meta.Via.UID); err == nil && subSet[norm] {
				ownerUID = norm
			}
		}
		if ownerUID == "" {
			if norm, err := site.NormalizeUID(siteID, itemAuthorUIDString(meta)); err == nil && subSet[norm] {
				ownerUID = norm
			}
		}
		if ownerUID != "" {
			byUID[ownerUID] = append(byUID[ownerUID], meta)
		}
	}
	if len(byUID) == 0 {
		return nil, byUID
	}
	uids := make([]string, 0, len(byUID))
	for u := range byUID {
		uids = append(uids, u)
	}
	sort.Strings(uids)
	return uids, byUID
}

func (b *Backend) scanWeiboBackfillBuckets(excludeKeys map[string]bool) (weiboBackfillBuckets, error) {
	var out weiboBackfillBuckets
	out.subscribedByUID = make(map[string][]library.ItemMetadata)
	if b == nil || b.profile == ProfileRemote || b.lib == nil {
		return out, nil
	}
	items, err := b.lib.ListItemsMetaOnlyBySite(string(site.Weibo))
	if err != nil {
		return out, err
	}
	removeWM := b.weiboRemoveWatermarkEnabled()
	subUIDs := b.subscribedWeiboUIDSet()

	for _, meta := range items {
		if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() {
			continue
		}
		if library.IsAutoRecheckSkipped(meta) {
			out.summary.PausedAutoRecheckItems++
			continue
		}
		if meta.Status != "complete" && meta.Status != "partial" {
			continue
		}
		if len(excludeKeys) > 0 && excludeKeys[meta.ItemKey] {
			continue
		}
		missingNoWM := library.WeiboNeedsNoWMBackfill(meta, removeWM)
		legacyLinks := weiboNeedsLegacyLinkUpgrade(meta)
		missingEditHistory := library.WeiboNeedsEditHistoryBackfill(meta)
		authorUID, uErr := site.NormalizeUID(site.Weibo, itemAuthorUIDString(meta))
		isSubscribed := uErr == nil && subUIDs[authorUID]
		historicalOther := weiboNeedsHistoricalOtherBackfill(meta, isSubscribed, removeWM)
		qualityBackfill := weiboNeedsQualityBackfill(meta, removeWM)
		if !missingNoWM && !legacyLinks && !missingEditHistory && !historicalOther && !qualityBackfill {
			continue
		}
		out.summary.TotalItems++
		if missingNoWM {
			out.summary.WeiboMissingNoWM++
		}
		if legacyLinks {
			out.summary.WeiboLegacyLinks++
		}
		if missingEditHistory {
			out.summary.WeiboMissingEditHistory++
		}
		if qualityBackfill {
			out.summary.WeiboQualityItems++
		}

		if !missingNoWM && !missingEditHistory && !historicalOther && !qualityBackfill {
			out.offlineLinkOnly = append(out.offlineLinkOnly, meta)
			continue
		}
		if missingNoWM && !missingEditHistory && !historicalOther && !qualityBackfill && library.WeiboHasAllFastCDNPicIDs(meta) {
			out.summary.WeiboFastCDNCandidates++
			out.fastCDN = append(out.fastCDN, meta)
			continue
		}
		if missingNoWM && !missingEditHistory && !historicalOther && !qualityBackfill && !library.WeiboIsForwardItem(meta) && isSubscribed {
			out.summary.WeiboSubscribedCount++
			out.subscribedByUID[authorUID] = append(out.subscribedByUID[authorUID], meta)
		} else {
			out.summary.WeiboFallbackDetailCount++
			out.fallbackDetail = append(out.fallbackDetail, meta)
		}
	}
	if len(out.subscribedByUID) > 0 {
		out.subscribedUIDs = make([]string, 0, len(out.subscribedByUID))
		for uid := range out.subscribedByUID {
			out.subscribedUIDs = append(out.subscribedUIDs, uid)
		}
		sort.Strings(out.subscribedUIDs)
	}
	return out, nil
}

// weiboNeedsHistoricalOtherBackfill catches historical cached Weibo forwards and
// unsubscribed creators' posts below WeiboCacheStandardVersion (v6) that need
// standard backfill beyond NoWM/legacy-links/editHistory (e.g. truncated long
// text, missing Origin metadata/AssetIDs, or non-placeholder partial completion;
// DEC-096). Because WeiboNoWMState tracks /oslarge/ evaluation independently of
// CacheStandardVersion, removeWM == false never blocks historical backfill and
// converges by stamping v6 + WeiboNoWMState="pending".
func weiboNeedsHistoricalOtherBackfill(meta library.ItemMetadata, isSubscribed bool, _ bool) bool {
	if library.IsAutoRecheckSkipped(meta) || meta.CacheStandardVersion >= library.WeiboCacheStandardVersion {
		return false
	}
	isForward := library.WeiboIsForwardItem(meta)
	if !isForward && isSubscribed {
		return false
	}
	if library.NeedsCompletion(meta) && !allMissingAreWeiboUnavailable(meta.Missing) {
		return true
	}
	if weiboTextLooksTruncated(firstNonEmpty(meta.Text, meta.Desc), "", false) {
		return true
	}
	if isForward && meta.Origin != nil {
		if len(meta.Origin.Links) == 0 && strings.Contains(meta.Origin.Text, "http") {
			return true
		}
		if len(meta.AssetIDs) == 0 && (len(meta.NotePages) > 0 || meta.DouyinVideo != nil) {
			return true
		}
		return true
	}
	return false
}

// weiboNeedsQualityBackfill detects cached Weibo items affected by v6 media
// quality / completeness fixes (including subscribed non-forward posts):
// placeholder GIFs on disk (self-clearing even at v6), videos
// (FPS/bitrate/HDR/LegacyFallback/inflated bitrate/covers), GIFs missing
// GIF:true or saved as non-.gif without video, card & video covers, low-res or
// inflated-manifest static primary images (measured from disk pixels, excluding
// DEC-078 image_nowm companions), and inline-pic candidates.
// Because WeiboNoWMState decouples /oslarge/ evaluation from CacheStandardVersion,
// removeWM == false never skips quality backfill.
func weiboNeedsQualityBackfill(meta library.ItemMetadata, _ bool) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Weibo)) || meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return false
	}
	if meta.Status != "complete" && meta.Status != "partial" {
		return false
	}
	dirCache := verifiedItemDirCache{rawDir: meta.ItemDir}
	// WB-2: Deleted-image placeholder GIF on disk is self-clearing (replaced by real
	// image or explicit unavailable MissingRecord, removing the placeholder file).
	if weiboHasPlaceholderGIFOnDiskWithDir(meta, &dirCache) {
		return true
	}
	if meta.CacheStandardVersion >= library.WeiboCacheStandardVersion {
		return false
	}
	if weiboHasSelfClearingGIFFlagDefectWithDir(meta, &dirCache) {
		return true
	}
	if weiboHasNonGIFFormatInGIFSlot(meta) {
		return true
	}
	if weiboHasVideoMedia(meta) {
		return true
	}
	if weiboHasCoverUpgradeCandidateWithDir(meta, &dirCache) {
		return true
	}
	if weiboHasLowResStaticImageCandidateWithDir(meta, &dirCache) {
		return true
	}
	if weiboHasInlinePicCandidate(meta) {
		return true
	}
	return false
}

func weiboHasSelfClearingGIFFlagDefect(meta library.ItemMetadata) bool {
	dirCache := verifiedItemDirCache{rawDir: meta.ItemDir}
	return weiboHasSelfClearingGIFFlagDefectWithDir(meta, &dirCache)
}

func weiboHasSelfClearingGIFFlagDefectWithDir(meta library.ItemMetadata, dirCache *verifiedItemDirCache) bool {
	mediaByPath := make(map[string]library.MediaFile, len(meta.Media))
	for _, mf := range meta.Media {
		if mf.Path != "" {
			mediaByPath[mf.Path] = mf
		}
	}
	isPlaceholder := func(rel, src string, w, h int) bool {
		verified, err := dirCache.ensureVerified()
		if err != nil {
			return false
		}
		return download.IsWeiboLocalPlaceholderImageInVerifiedDir(verified, rel, src, w, h, false)
	}
	if len(meta.NotePages) > 0 {
		for _, pg := range meta.NotePages {
			if strings.HasSuffix(strings.ToLower(strings.TrimSpace(pg.Image)), ".gif") && !pg.GIF {
				mf := mediaByPath[pg.Image]
				if isPlaceholder(pg.Image, mf.Source, firstPositiveInt(mf.Width, pg.Width), firstPositiveInt(mf.Height, pg.Height)) {
					continue
				}
				return true
			}
		}
		return false
	}
	for _, mf := range meta.Media {
		if strings.HasSuffix(strings.ToLower(strings.TrimSpace(mf.Path)), ".gif") && !mf.GIF {
			if isPlaceholder(mf.Path, mf.Source, mf.Width, mf.Height) {
				continue
			}
			return true
		}
	}
	return false
}

func weiboHasNonGIFFormatInGIFSlot(meta library.ItemMetadata) bool {
	for _, pg := range meta.NotePages {
		imgLower := strings.ToLower(strings.TrimSpace(pg.Image))
		isGIFKind := pg.GIF || strings.EqualFold(strings.TrimSpace(pg.Kind), "gif")
		if isGIFKind && strings.TrimSpace(pg.Video) == "" && !strings.HasSuffix(imgLower, ".gif") {
			return true
		}
	}
	return false
}

func weiboHasVideoMedia(meta library.ItemMetadata) bool {
	if meta.DouyinVideo != nil || strings.EqualFold(strings.TrimSpace(meta.Kind), "video") {
		return true
	}
	for _, pg := range meta.NotePages {
		if strings.EqualFold(strings.TrimSpace(pg.Kind), "video") && !pg.GIF {
			return true
		}
	}
	return false
}

func weiboHasCardCover(meta library.ItemMetadata) bool {
	hasCard := meta.Card != nil || (meta.Origin != nil && meta.Origin.Card != nil)
	return hasCard && hasMediaRole(meta.Media, "cover")
}

func weiboHasCoverUpgradeCandidate(meta library.ItemMetadata) bool {
	dirCache := verifiedItemDirCache{rawDir: meta.ItemDir}
	return weiboHasCoverUpgradeCandidateWithDir(meta, &dirCache)
}

func weiboHasCoverUpgradeCandidateWithDir(meta library.ItemMetadata, dirCache *verifiedItemDirCache) bool {
	if weiboHasCardCover(meta) && !weiboSlotUnavailableInMissing(meta.Missing, "cover") {
		return true
	}
	for _, mf := range meta.Media {
		if mf.Role != "cover" || strings.TrimSpace(mf.Path) == "" {
			continue
		}
		if slotKey := weiboMediaSlotMissingKey(mf.Role, mf.Path); slotKey != "" && weiboSlotUnavailableInMissing(meta.Missing, slotKey) {
			continue
		}
		if weiboURLPathLooksCompressed(mf.Source) {
			return true
		}
		cw, ch, decoded := weiboEffectiveLocalImageDimsWithDir(dirCache, mf.Path, mf.Width, mf.Height)
		if !decoded || cw <= 0 || ch <= 0 || minPositiveIntService(cw, ch) <= 480 {
			return true
		}
	}
	return false
}

func weiboHasLowResStaticImageCandidate(meta library.ItemMetadata) bool {
	dirCache := verifiedItemDirCache{rawDir: meta.ItemDir}
	return weiboHasLowResStaticImageCandidateWithDir(meta, &dirCache)
}

func weiboHasLowResStaticImageCandidateWithDir(meta library.ItemMetadata, dirCache *verifiedItemDirCache) bool {
	mediaByPath := make(map[string]library.MediaFile, len(meta.Media))
	for _, mf := range meta.Media {
		if mf.Path != "" {
			mediaByPath[mf.Path] = mf
		}
	}
	checkSlot := func(relPath, src string, manifestW, manifestH int) bool {
		if weiboURLPathLooksCompressed(src) {
			return true
		}
		// Zero-I/O manifest fast triggers: known Weibo compressed/low-res manifest
		// widths qualify immediately without touching disk. When manifest dims are
		// high or zero, decode disk dims so lied-dim files (e.g. 720px marked
		// 2048px in manifest) are still caught 100%.
		switch manifestW {
		case 440, 690, 720, 960, 1080:
			return true
		}
		dw, dh, decoded := weiboEffectiveLocalImageDimsWithDir(dirCache, relPath, manifestW, manifestH)
		if dw == 0 || dh == 0 {
			return true
		}
		switch dw {
		case 440, 690, 720, 960, 1080:
			return true
		}
		if decoded && manifestW > 0 && manifestH > 0 && int64(dw)*int64(dh)*2 <= int64(manifestW)*int64(manifestH) {
			return true
		}
		return false
	}
	if len(meta.NotePages) > 0 {
		for _, pg := range meta.NotePages {
			if pg.GIF || strings.EqualFold(strings.TrimSpace(pg.Kind), "video") || strings.EqualFold(strings.TrimSpace(pg.Kind), "gif") {
				continue
			}
			imgPath := strings.TrimSpace(pg.Image)
			if imgPath == "" || strings.HasSuffix(strings.ToLower(imgPath), ".gif") {
				continue
			}
			mf := mediaByPath[imgPath]
			if checkSlot(imgPath, mf.Source, firstPositiveInt(pg.Width, mf.Width), firstPositiveInt(pg.Height, mf.Height)) {
				return true
			}
		}
		return false
	}
	// Legacy static-image posts without NotePages: check primary images ONLY (never Role == "image_nowm", DEC-078).
	for _, mf := range meta.Media {
		if mf.Role != "image" || mf.GIF || strings.HasSuffix(strings.ToLower(strings.TrimSpace(mf.Path)), ".gif") {
			continue
		}
		if checkSlot(mf.Path, mf.Source, mf.Width, mf.Height) {
			return true
		}
	}
	return false
}

func weiboHasInlinePicCandidate(meta library.ItemMetadata) bool {
	checkText := func(s string) bool {
		return strings.Contains(s, "查看图片") || strings.Contains(strings.ToLower(s), "photo.weibo.com")
	}
	if checkText(meta.Text) || checkText(meta.Desc) {
		return true
	}
	if meta.Origin != nil && checkText(meta.Origin.Text) {
		return true
	}
	checkLinks := func(links []library.ItemLink) bool {
		for _, l := range links {
			if strings.Contains(l.Label, "查看图片") {
				return true
			}
			lowerURL := strings.ToLower(strings.TrimSpace(l.URL))
			if strings.Contains(lowerURL, "photo.weibo.com") || strings.Contains(lowerURL, "sinaimg.cn") {
				return true
			}
		}
		return false
	}
	if checkLinks(meta.Links) {
		return true
	}
	if meta.Origin != nil && checkLinks(meta.Origin.Links) {
		return true
	}
	return false
}

func weiboTierC2NeedsFullReenqueue(
	item library.ItemMetadata,
	post weibo.Post,
	images []weibo.ImageAsset,
	singleVideo *weibo.VideoAsset,
	remoteSingleVid bool,
	saveCover bool,
) bool {
	if weiboHasPlaceholderGIFOnDisk(item) {
		return true
	}
	if post.EditCount > 0 && len(item.EditHistory) == 0 && item.CacheStandardVersion < library.WeiboCacheStandardVersion {
		return true
	}
	if library.NeedsCompletion(item) && !allMissingAreWeiboUnavailable(item.Missing) {
		return true
	}
	if localBody := strings.TrimSpace(firstNonEmpty(item.Text, item.Desc)); localBody != "" {
		if (post.IsLongText && weiboTextLooksTruncated(localBody, post.Text, post.LongTextFetched)) ||
			(!post.IsLongText && weiboTextLooksTruncated(localBody, post.Text, true)) {
			return true
		}
	}
	if isSafeWeiboSupersetEnrichment(item, post, images, singleVideo, remoteSingleVid) {
		return true
	}
	if upgrade, _ := weiboInspectNeedsQualityUpgrade(item, post, images, singleVideo, remoteSingleVid, saveCover); upgrade {
		return true
	}
	return false
}

// scanSiteBackfillCandidates scans local library metadata for one non-Weibo site
// (bilibili, douyin, x) and returns non-archived items whose CacheStandardVersion
// is below SiteCacheStandardVersion (including historical cached forwards and
// items belonging to unsubscribed creators; DEC-096).
func (b *Backend) scanSiteBackfillCandidates(siteID site.ID, excludeKeys map[string]bool) ([]library.ItemMetadata, error) {
	cands, _, err := b.scanSiteBackfillCandidatesWithPaused(siteID, excludeKeys)
	return cands, err
}

func (b *Backend) scanSiteBackfillCandidatesWithPaused(siteID site.ID, excludeKeys map[string]bool) ([]library.ItemMetadata, int, error) {
	if b == nil || b.profile == ProfileRemote || b.lib == nil {
		return nil, 0, nil
	}
	items, err := b.lib.ListItemsMetaOnlyBySite(string(siteID))
	if err != nil {
		return nil, 0, err
	}
	now := time.Now().UTC()
	if b.queue != nil && b.queue.clock != nil {
		now = b.queue.clock.Now().UTC()
	}
	pausedCount := 0
	var out []library.ItemMetadata
	for _, meta := range items {
		if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() {
			continue
		}
		if library.IsAutoRecheckSkipped(meta) {
			pausedCount++
			continue
		}
		if meta.Status != "complete" && meta.Status != "partial" {
			continue
		}
		if len(excludeKeys) > 0 && excludeKeys[meta.ItemKey] {
			continue
		}
		if strings.EqualFold(meta.Kind, "live") {
			continue
		}
		targetStd := library.SiteCacheStandardVersion(meta.Site, meta.Kind)
		if meta.CacheStandardVersion >= targetStd && !library.NeedsCompletion(meta) {
			continue
		}
		if siteID == site.Bilibili && strings.EqualFold(meta.Kind, "video") && !library.NeedsCompletion(meta) {
			// Only enforce the 7-day RecheckedAt cooldown when the item was already
			// probed at the active standard version (or has reached targetStd).
			// Legacy items rechecked under an older standard (< targetStd) must not
			// be hidden from one-click backfill when a new standard is rolled out.
			if meta.CacheStandardVersion >= targetStd || meta.RecheckedStandardVersion >= targetStd {
				lastChecked := latestCheckedTime(meta.RecheckedAt, meta.UpgradeCheckedAt)
				if !lastChecked.IsZero() && now.Sub(lastChecked) < bilibiliRecheckCooldown {
					continue
				}
			}
		}
		out = append(out, meta)
	}
	return out, pausedCount, nil
}

const backfillSummaryCacheTTL = 10 * time.Second

type backfillSummaryCacheKey struct {
	libSeq   uint64
	removeWM bool
	subUIDFP string
}

type backfillSummaryCacheEntry struct {
	valid      bool
	key        backfillSummaryCacheKey
	computedAt time.Time
	summary    BackfillSummaryDTO
}

func subscribedWeiboUIDFingerprint(subUIDs map[string]bool) string {
	if len(subUIDs) == 0 {
		return ""
	}
	uids := make([]string, 0, len(subUIDs))
	for uid := range subUIDs {
		uids = append(uids, uid)
	}
	sort.Strings(uids)
	return strings.Join(uids, ",")
}

func (b *Backend) backfillClockNow() time.Time {
	if b != nil && b.queue != nil && b.queue.clock != nil {
		return b.queue.clock.Now().UTC()
	}
	return time.Now().UTC()
}

// BackfillSummary computes offline statistics of historical cache items eligible
// for standard upgrades across all 4 sites with zero network requests (DEC-079, DEC-096).
// Results are safely memoized in memory keyed by (library.MutationSeq, removeWM,
// subscribed Weibo UID fingerprint) with a short TTL so repeated reads against
// an unchanged library return immediately without re-walking disk.
func (b *Backend) BackfillSummary() (BackfillSummaryDTO, error) {
	if b == nil || b.profile == ProfileRemote || b.lib == nil {
		return BackfillSummaryDTO{}, nil
	}
	now := b.backfillClockNow()
	startKey := backfillSummaryCacheKey{
		libSeq:   b.lib.MutationSeq(),
		removeWM: b.weiboRemoveWatermarkEnabled(),
		subUIDFP: subscribedWeiboUIDFingerprint(b.subscribedWeiboUIDSet()),
	}
	b.backfillSummaryMu.Lock()
	if b.backfillSummaryCache.valid &&
		b.backfillSummaryCache.key == startKey &&
		!now.Before(b.backfillSummaryCache.computedAt) &&
		now.Sub(b.backfillSummaryCache.computedAt) < backfillSummaryCacheTTL {
		cached := b.backfillSummaryCache.summary
		b.backfillSummaryMu.Unlock()
		return cached, nil
	}
	b.backfillSummaryMu.Unlock()

	buckets, err := b.scanWeiboBackfillBuckets(nil)
	if err != nil {
		return BackfillSummaryDTO{}, err
	}
	sum := buckets.summary
	allOK := true
	if bili, paused, bErr := b.scanSiteBackfillCandidatesWithPaused(site.Bilibili, nil); bErr == nil {
		sum.BilibiliItems = len(bili)
		sum.TotalItems += len(bili)
		sum.PausedAutoRecheckItems += paused
	} else {
		allOK = false
	}
	if dy, paused, dErr := b.scanSiteBackfillCandidatesWithPaused(site.Douyin, nil); dErr == nil {
		sum.DouyinItems = len(dy)
		sum.TotalItems += len(dy)
		sum.PausedAutoRecheckItems += paused
	} else {
		allOK = false
	}
	if xp, paused, xErr := b.scanSiteBackfillCandidatesWithPaused(site.X, nil); xErr == nil {
		sum.XItems = len(xp)
		sum.TotalItems += len(xp)
		sum.PausedAutoRecheckItems += paused
	} else {
		allOK = false
	}
	if allOK {
		endKey := backfillSummaryCacheKey{
			libSeq:   b.lib.MutationSeq(),
			removeWM: b.weiboRemoveWatermarkEnabled(),
			subUIDFP: subscribedWeiboUIDFingerprint(b.subscribedWeiboUIDSet()),
		}
		if endKey == startKey {
			b.backfillSummaryMu.Lock()
			b.backfillSummaryCache = backfillSummaryCacheEntry{
				valid:      true,
				key:        startKey,
				computedAt: b.backfillClockNow(),
				summary:    sum,
			}
			b.backfillSummaryMu.Unlock()
		}
	}
	return sum, nil
}

// StartBackfill scans all 4 sites by library.SiteCacheStandardVersion (covering
// historical cached forwards and unsubscribed creators' cached items) and enqueues
// per-site persistent backfill tasks in cache-queue.json v3 (DEC-096).
func (b *Backend) StartBackfill(ctx context.Context) ([]CacheQueueTask, error) {
	if err := b.requireDesktop(); err != nil {
		return nil, err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return nil, err
	}
	if b.queue == nil {
		return nil, fmt.Errorf("service: cache queue not initialized")
	}

	var started []CacheQueueTask
	var firstAuthErr error
	totalCandidates := 0

	wbBuckets, err := b.scanWeiboBackfillBuckets(nil)
	if err != nil {
		return nil, err
	}
	if wbBuckets.summary.TotalItems > 0 {
		totalCandidates += wbBuckets.summary.TotalItems
		if t, wErr := b.StartWeiboBackfill(ctx); wErr == nil {
			started = append(started, t)
		} else if site.IsKind(wErr, site.ErrKindAuthRequired) && firstAuthErr == nil {
			firstAuthErr = wErr
		} else if !site.IsKind(wErr, site.ErrKindAuthRequired) {
			return started, wErr
		}
	}

	for _, sid := range []site.ID{site.Bilibili, site.Douyin, site.X} {
		cands, sErr := b.scanSiteBackfillCandidates(sid, nil)
		if sErr != nil {
			return started, sErr
		}
		if len(cands) == 0 {
			continue
		}
		totalCandidates += len(cands)
		initialPhase := backfillPhaseSiteStandard
		if sid == site.Bilibili && bilibiliHasAnyAudioSidecarMeta(cands) {
			initialPhase = backfillPhaseOfflineAudio
		}
		if initialPhase != backfillPhaseOfflineAudio {
			if authErr := b.requireSiteLogin(sid); authErr != nil {
				if firstAuthErr == nil {
					firstAuthErr = authErr
				}
				continue
			}
		}
		t, eErr := b.startSiteBackfillTask(sid, len(cands), initialPhase)
		if eErr != nil {
			return started, eErr
		}
		started = append(started, t)
	}

	if totalCandidates == 0 {
		return nil, &site.Error{
			Kind:    site.ErrKindBadRequest,
			Message: "历史缓存已全部符合最新标准",
		}
	}
	if len(started) == 0 && firstAuthErr != nil {
		return nil, firstAuthErr
	}
	return started, nil
}

func (b *Backend) startSiteBackfillTask(siteID site.ID, total int, initialPhase string) (CacheQueueTask, error) {
	if existing, ok := b.FindCacheQueueTask(string(siteID), CacheQueueBackfillUser, CacheQueueListSiteBackfill); ok {
		return existing, nil
	}
	if initialPhase != backfillPhaseOfflineAudio {
		initialPhase = backfillPhaseSiteStandard
	}
	m := b.queue
	m.mu.Lock()
	now := m.nowRFC3339()
	for _, e := range m.tasks {
		if isSiteBackfillRecord(e.rec) && e.rec.Site == string(siteID) && isUnfinishedQueueStatus(e.rec.Status) {
			dto := m.toDTOLocked(e)
			m.mu.Unlock()
			return dto, nil
		}
	}

	prevTasks := append([]*cacheQueueEntry(nil), m.tasks...)
	taskID := makeCacheQueueID(string(siteID), CacheQueueListSiteBackfill, CacheQueueBackfillUser)
	for i, e := range m.tasks {
		if isSiteBackfillRecord(e.rec) && e.rec.Site == string(siteID) {
			taskID = e.rec.ID
			m.tasks = append(m.tasks[:i], m.tasks[i+1:]...)
			break
		}
	}
	rec := cacheQueueRecord{
		ID:            taskID,
		Site:          string(siteID),
		User:          CacheQueueBackfillUser,
		UserName:      "历史缓存补全",
		List:          CacheQueueListSiteBackfill,
		Kind:          CacheQueueKindSiteBackfill,
		Origin:        CacheQueueOriginBackfill,
		BackfillPhase: initialPhase,
		BackfillTotal: total,
		HasMore:       true,
		RestThreshold: m.pickRestThresholdForSiteLocked(siteID),
		Status:        CacheQueueQueued,
		CreatedAt:     now,
		UpdatedAt:     now,
	}
	entry := &cacheQueueEntry{
		rec: rec,
		rt: cacheQueueRuntime{
			seenKeys: make(map[string]bool),
		},
	}
	m.tasks = append(m.tasks, entry)
	if err := m.saveLocked(); err != nil {
		m.tasks = prevTasks
		m.mu.Unlock()
		return CacheQueueTask{}, err
	}
	notifyRec := entry.rec
	dto := m.toDTOLocked(entry)
	m.mu.Unlock()

	m.notifyState(notifyRec)
	m.wakeSite(siteID)
	return dto, nil
}

// StartWeiboBackfill enqueues or deduplicates the persistent historical Weibo
// cache backfill queue in cache-queue.json (v3, DEC-079). Offline legacy-link
// upgrades and pure-CDN /oslarge/ items (with known pic_id) run with 0 Weibo
// JSON API calls; items needing pic_id lookup run under Weibo API login/quota.
func (b *Backend) StartWeiboBackfill(ctx context.Context) (CacheQueueTask, error) {
	_ = ctx
	if err := b.requireDesktop(); err != nil {
		return CacheQueueTask{}, err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return CacheQueueTask{}, err
	}
	if b.queue == nil {
		return CacheQueueTask{}, fmt.Errorf("service: cache queue not initialized")
	}

	// Return any existing unfinished backfill queue task without duplicating.
	if existing, ok := b.FindCacheQueueTask(string(site.Weibo), CacheQueueBackfillUser, CacheQueueListWeiboBackfill); ok {
		return existing, nil
	}

	buckets, err := b.scanWeiboBackfillBuckets(nil)
	if err != nil {
		return CacheQueueTask{}, err
	}
	if buckets.summary.TotalItems == 0 {
		return CacheQueueTask{}, &site.Error{
			Site:    site.Weibo,
			Kind:    site.ErrKindBadRequest,
			Message: "历史微博缓存已全部符合最新标准",
		}
	}
	// If every pending item requires Weibo API lookup (no offline-only or fast-CDN items),
	// fail fast with auth_required when Weibo is not logged in.
	if len(buckets.offlineLinkOnly) == 0 && len(buckets.fastCDN) == 0 {
		if authErr := b.requireSiteLogin(site.Weibo); authErr != nil {
			return CacheQueueTask{}, authErr
		}
	}

	m := b.queue
	m.mu.Lock()
	now := m.nowRFC3339()

	for _, e := range m.tasks {
		if isWeiboBackfillRecord(e.rec) && isUnfinishedQueueStatus(e.rec.Status) {
			dto := m.toDTOLocked(e)
			m.mu.Unlock()
			return dto, nil
		}
	}

	prevTasks := append([]*cacheQueueEntry(nil), m.tasks...)
	taskID := makeCacheQueueID(string(site.Weibo), CacheQueueListWeiboBackfill, CacheQueueBackfillUser)
	for i, e := range m.tasks {
		if isWeiboBackfillRecord(e.rec) {
			taskID = e.rec.ID
			m.tasks = append(m.tasks[:i], m.tasks[i+1:]...)
			break
		}
	}

	rec := cacheQueueRecord{
		ID:              taskID,
		Site:            string(site.Weibo),
		User:            CacheQueueBackfillUser,
		UserName:        "历史缓存补全",
		List:            CacheQueueListWeiboBackfill,
		Kind:            CacheQueueKindWeiboBackfill,
		Origin:          CacheQueueOriginBackfill,
		BackfillTotal:   buckets.summary.TotalItems,
		BackfillSubUIDs: append([]string(nil), buckets.subscribedUIDs...),
		HasMore:         true,
		RestThreshold:   m.pickRestThresholdLocked(),
		Status:          CacheQueueQueued,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	entry := &cacheQueueEntry{
		rec: rec,
		rt: cacheQueueRuntime{
			seenKeys: make(map[string]bool),
		},
	}
	m.tasks = append(m.tasks, entry)
	if err := m.saveLocked(); err != nil {
		m.tasks = prevTasks
		m.mu.Unlock()
		return CacheQueueTask{}, err
	}
	notifyRec := entry.rec
	dto := m.toDTOLocked(entry)
	m.mu.Unlock()

	m.notifyState(notifyRec)
	m.wakeSite(site.Weibo)
	return dto, nil
}

func isWeiboBackfillRecord(r cacheQueueRecord) bool {
	return strings.EqualFold(strings.TrimSpace(r.Site), string(site.Weibo)) &&
		strings.EqualFold(strings.TrimSpace(r.List), CacheQueueListWeiboBackfill)
}

func isSiteBackfillRecord(r cacheQueueRecord) bool {
	return strings.EqualFold(strings.TrimSpace(r.List), CacheQueueListSiteBackfill)
}

func isBilibiliOfflineAudioPhase(r cacheQueueRecord) bool {
	return isSiteBackfillRecord(r) &&
		strings.EqualFold(strings.TrimSpace(r.Site), string(site.Bilibili)) &&
		r.BackfillPhase == backfillPhaseOfflineAudio
}

func (m *cacheQueueManager) siteRiskBackoffOnly(siteID site.ID, now time.Time) (bool, time.Time) {
	if m.b == nil || m.b.subs == nil {
		return false, time.Time{}
	}
	nowUTC := now.UTC()
	if inBackoff, until := m.b.subs.IsSiteInBackoff(string(siteID)); inBackoff && until.After(nowUTC) {
		return true, until.UTC()
	}
	return false, time.Time{}
}

func buildWeiboOverridesFromPost(post weibo.Post) ([]download.WeiboBackfillSlotOverride, []TextLinkDTO) {
	images, _ := post.EffectiveMedia()
	var overrides []download.WeiboBackfillSlotOverride
	for i, img := range images {
		if img.Kind == weibo.MediaKindGIF || img.Kind == weibo.MediaKindVideo {
			continue
		}
		idx := img.Index
		if idx <= 0 {
			idx = i + 1
		}
		wmURL := strings.TrimSpace(img.WatermarkFreeURL)
		if wmURL == "" && img.URL != "" {
			if rewritten, ok := weibo.RewriteWatermarkFreeImageURL(img.URL); ok {
				wmURL = rewritten
			}
		}
		overrides = append(overrides, download.WeiboBackfillSlotOverride{
			DisplayIndex:     idx,
			PicID:            library.SanitizeMediaToken(img.PicID),
			WatermarkFreeURL: wmURL,
		})
	}
	return overrides, MapSiteTextLinks(post.Links)
}

func (m *cacheQueueManager) appendBackfillRecentLocked(entry *cacheQueueEntry, itemKey, title, nowStr string) {
	if itemKey == "" {
		return
	}
	summary := CacheQueueRecentItem{
		ItemKey:  itemKey,
		Title:    sanitizeQueueText(firstNonEmpty(title, itemKey)),
		CachedAt: nowStr,
	}
	entry.rec.RecentItems = append([]CacheQueueRecentItem{summary}, entry.rec.RecentItems...)
	if len(entry.rec.RecentItems) > maxCacheQueueRecentItems {
		entry.rec.RecentItems = entry.rec.RecentItems[:maxCacheQueueRecentItems]
	}
}

func (m *cacheQueueManager) markBackfillProcessedLocked(entry *cacheQueueEntry, itemKey string) {
	if itemKey == "" {
		return
	}
	if entry.rt.seenKeys == nil {
		entry.rt.seenKeys = make(map[string]bool)
	}
	entry.rt.seenKeys[itemKey] = true
	if !slices.Contains(entry.rec.ProcessedKeys, itemKey) {
		entry.rec.ProcessedKeys = append(entry.rec.ProcessedKeys, itemKey)
	}
}

func (m *cacheQueueManager) completeBackfillLocked(entry *cacheQueueEntry) cacheQueueRecord {
	nowStr := m.nowRFC3339()
	entry.rec.Status = CacheQueueCompleted
	entry.rec.PauseReason = ""
	entry.rec.StopReason = ""
	entry.rec.NextRunAt = ""
	entry.rec.ActiveItemKey = ""
	entry.rec.ActiveTitle = ""
	entry.rec.HasMore = false
	entry.rec.BackfillPhase = ""
	entry.rec.BackfillSubCursor = ""
	entry.rec.BackfillConsecRiskStops = 0
	entry.rec.Note = fmt.Sprintf("已补全 %d 条，跳过 %d 条", entry.rec.CachedCount, entry.rec.SkippedCount)
	entry.rec.UpdatedAt = nowStr
	entry.rt.backfillMatched = nil
	entry.rt.siteBackfillMatched = nil
	resetSiteBackfillSubCountersLocked(entry)
	entry.rt.backfillPendingCursor = ""
	entry.rt.backfillPendingUIDDone = false
	m.saveLoggedLocked("backfill_complete")
	return entry.rec
}

const (
	siteBackfillSubMaxPages          = 20
	siteBackfillSubMaxZeroMatchPages = 8
	siteBackfillSubTimeCutoffSlack   = 24 * time.Hour
)

func resetSiteBackfillSubCountersLocked(entry *cacheQueueEntry) {
	if entry == nil {
		return
	}
	entry.rt.siteBackfillSubTotal = 0
	entry.rt.siteBackfillSubPages = 0
	entry.rt.siteBackfillSubZeroPages = 0
}

func (m *cacheQueueManager) scheduleFastCDNWaitLocked(entry *cacheQueueEntry, phase, reason string) cacheQueueRecord {
	delay := m.fastCDNDelayLocked()
	now := m.clock.Now().UTC()
	nextAt := now.Add(delay)
	entry.rec.BackfillPhase = phase
	entry.rec.PauseReason = ""
	entry.rec.ActiveItemKey = ""
	entry.rec.ActiveTitle = ""
	entry.rec.UpdatedAt = now.Format(time.RFC3339)
	if m.hasEarlierRunnableOnSiteLocked(site.Weibo, entry) {
		entry.rec.Status = CacheQueueQueued
		entry.rec.StopReason = ""
		entry.rec.NextRunAt = ""
		m.saveLoggedLocked("backfill_yield_reordered")
		return entry.rec
	}
	entry.rec.Status = CacheQueueWaiting
	entry.rec.StopReason = reason
	entry.rec.NextRunAt = nextAt.Format(time.RFC3339)
	m.saveLoggedLocked("backfill_fast_wait")
	return entry.rec
}

func isBackfillStorageError(err error) bool {
	if err == nil {
		return false
	}
	var pathErr *os.PathError
	var linkErr *os.LinkError
	return site.KindOf(err) == site.ErrKindStorage ||
		errors.As(err, &pathErr) ||
		errors.As(err, &linkErr) ||
		bilibili.IsKind(err, "storage")
}

func (m *cacheQueueManager) scheduleSlowAPIWaitLocked(entry *cacheQueueEntry, phase, defaultReason string, cached bool) cacheQueueRecord {
	p := m.pacingForSite(site.Weibo)
	if entry.rec.RestThreshold <= 0 {
		entry.rec.RestThreshold = m.pickRestThresholdForSiteLocked(site.Weibo)
	}
	if cached {
		entry.rec.SinceRestCount++
	}
	var delay time.Duration
	reason := defaultReason
	if reason == "" {
		reason = "等待下一条"
	}
	if cached && entry.rec.SinceRestCount >= entry.rec.RestThreshold {
		delay = m.randDurationLocked(p.LongRestMinDelay, p.LongRestMaxDelay)
		entry.rec.SinceRestCount = 0
		entry.rec.RestThreshold = m.pickRestThresholdForSiteLocked(site.Weibo)
		reason = "已完成一批补全，长歇等待中"
	} else {
		delay = m.randDurationLocked(p.ItemMinDelay, p.ItemMaxDelay)
	}
	if phase == "" || phase == backfillPhaseFastCDN || phase == backfillPhaseOfflineLinks {
		phase = backfillPhaseFallbackDetail
	}
	now := m.clock.Now().UTC()
	nextAt := now.Add(delay)
	entry.rec.BackfillPhase = phase
	entry.rec.PauseReason = ""
	entry.rec.ActiveItemKey = ""
	entry.rec.ActiveTitle = ""
	entry.rec.UpdatedAt = now.Format(time.RFC3339)
	if m.hasEarlierRunnableOnSiteLocked(site.Weibo, entry) {
		m.recordSiteCooldownLocked(site.Weibo, nextAt)
		entry.rec.Status = CacheQueueQueued
		entry.rec.StopReason = ""
		entry.rec.NextRunAt = ""
		m.saveLoggedLocked("backfill_api_yield_reordered")
		return entry.rec
	}
	entry.rec.Status = CacheQueueWaiting
	entry.rec.StopReason = reason
	entry.rec.NextRunAt = nextAt.Format(time.RFC3339)
	m.saveLoggedLocked("backfill_api_wait")
	return entry.rec
}

// advanceWeiboBackfillStep executes one unit of work for the 3-tier historical
// Weibo backfill queue (Tier A offline links -> Tier B pure CDN 2-5s -> Tier C1
// subscribed mymblog -> Tier C2 fallback statuses/show).
// Caller holds m.mu on entry; this method unlocks m.mu before returning.
func (m *cacheQueueManager) advanceWeiboBackfillStep(ctx context.Context, entry *cacheQueueEntry) {
	if m.b == nil || m.b.lib == nil || m.b.dl == nil {
		rec := m.completeBackfillLocked(entry)
		m.mu.Unlock()
		m.notifyState(rec)
		return
	}

	processed := make(map[string]bool, len(entry.rec.ProcessedKeys))
	for _, k := range entry.rec.ProcessedKeys {
		if k != "" {
			processed[k] = true
		}
	}
	for k := range entry.rt.seenKeys {
		processed[k] = true
	}

	// If we have buffered matched posts from the last mymblog page, drain one
	// at 2–5s fast CDN pacing before fetching the next page!
	// DEC-089: pure-CDN /oslarge/ downloads are isolated from Weibo JSON API backoff.
	if len(entry.rt.backfillMatched) > 0 {
		match := entry.rt.backfillMatched[0]
		entry.rt.backfillMatched = entry.rt.backfillMatched[1:]
		entry.rec.BackfillPhase = backfillPhaseFastCDN
		entry.rec.ActiveItemKey = match.itemKey
		entry.rec.ActiveTitle = sanitizeQueueText(match.title)
		entry.rec.UpdatedAt = m.nowRFC3339()
		stepCtx, stepCancel := context.WithCancel(ctx)
		entry.rt.stepCancel = stepCancel
		m.mu.Unlock()

		res, bErr := m.b.dl.BackfillWeiboNoWMCompanions(
			stepCtx,
			match.itemKey,
			m.b.weibo.MediaTransport(),
			match.overrides,
			func(meta library.ItemMetadata) (library.ItemMetadata, bool) {
				return cleanLegacyInlineLinksInItem(meta, match.remoteLinks)
			},
		)

		m.mu.Lock()
		stepCancel()
		entry.rt.stepCancel = nil
		if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
			// Put item back if paused/canceled mid-step so it is not lost.
			if bErr != nil && ctx.Err() == nil {
				entry.rt.backfillMatched = append([]backfillMatchedItem{match}, entry.rt.backfillMatched...)
			}
			m.mu.Unlock()
			return
		}
		if bErr != nil {
			kind := site.KindOf(bErr)
			if kind == site.ErrKindAuthRequired {
				entry.rt.backfillMatched = append([]backfillMatchedItem{match}, entry.rt.backfillMatched...)
				m.mu.Unlock()
				m.pauseForSite(site.Weibo, "auth_required", "微博登录已失效，重新登录后自动继续")
				return
			}
			if isBackfillStorageError(bErr) {
				entry.rt.backfillMatched = append([]backfillMatchedItem{match}, entry.rt.backfillMatched...)
				entry.rec.Status = CacheQueuePaused
				entry.rec.PauseReason = "storage"
				entry.rec.StopReason = "存储空间不足或写入失败，已暂停补全"
				entry.rec.NextRunAt = ""
				entry.rec.UpdatedAt = m.nowRFC3339()
				m.saveLoggedLocked("backfill_storage_pause")
				rec := entry.rec
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}
			if isBackoffOrQuotaKind(kind) && m.b != nil {
				// Optional /oslarge/ CDN 418/429 skips this item for this run without stamping v3
				// and without tripping Weibo JSON API site-wide backoff (DEC-089).
				m.b.logInfo(fmt.Sprintf("backfill.fast_cdn_skip site=weibo item=%s kind=%s", match.itemKey, kind))
			}
			m.markBackfillProcessedLocked(entry, match.itemKey)
			entry.rec.SkippedCount++
		} else {
			m.markBackfillProcessedLocked(entry, match.itemKey)
			if res.AddedCompanions > 0 || res.LinksCleaned {
				entry.rec.CachedCount++
				m.appendBackfillRecentLocked(entry, match.itemKey, match.title, m.nowRFC3339())
			} else {
				entry.rec.SkippedCount++
			}
		}
		// Once the buffered page matches drain completely, commit the pending mymblog cursor advance
		// and pace the next JSON API call under slow API pacing (40–150s), NOT 2–5s CDN pacing!
		var rec cacheQueueRecord
		if len(entry.rt.backfillMatched) > 0 {
			rec = m.scheduleFastCDNWaitLocked(entry, backfillPhaseFastCDN, "纯 CDN 快速补全中")
		} else {
			if entry.rt.backfillPendingUIDDone {
				entry.rec.BackfillSubIndex++
				entry.rec.BackfillSubCursor = ""
			} else if entry.rt.backfillPendingCursor != "" {
				entry.rec.BackfillSubCursor = sanitizeQueueCursor(entry.rt.backfillPendingCursor)
			}
			entry.rt.backfillPendingCursor = ""
			entry.rt.backfillPendingUIDDone = false
			rec = m.scheduleSlowAPIWaitLocked(entry, backfillPhaseSubscribedTimeline, "等待下一次微博列表检查", false)
		}
		m.mu.Unlock()
		if ctx.Err() == nil {
			if bErr == nil {
				if res.AddedCompanions > 0 || res.LinksCleaned {
					m.b.clearVersionReleasedSkipAutoRecheck(match.itemKey)
				} else {
					m.b.advanceVersionReleasedSkipAutoRecheck(match.itemKey)
				}
			} else if isRemoteDegradedOrUnavailableError(bErr) {
				m.b.advanceVersionReleasedSkipAutoRecheck(match.itemKey)
			}
		}
		if bErr == nil && m.b.events != nil {
			m.b.events.PublishSite(EventLibraryChanged, string(site.Weibo), match.itemKey)
		}
		m.notifyState(rec)
		return
	}

	// Scan current offline library state (outside lock so SQLite never blocks queue lock).
	m.mu.Unlock()
	buckets, scanErr := m.b.scanWeiboBackfillBuckets(processed)
	m.mu.Lock()
	if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	if scanErr != nil {
		entry.rec.Status = CacheQueuePaused
		entry.rec.PauseReason = "storage"
		entry.rec.StopReason = sanitizeQueueText("读取本地媒体库失败：" + scanErr.Error())
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked("backfill_scan_err")
		rec := entry.rec
		m.mu.Unlock()
		m.notifyState(rec)
		return
	}

	doneSoFar := entry.rec.CachedCount + entry.rec.SkippedCount
	if total := doneSoFar + buckets.summary.TotalItems; total > entry.rec.BackfillTotal {
		entry.rec.BackfillTotal = total
	}

	if buckets.summary.TotalItems == 0 {
		rec := m.completeBackfillLocked(entry)
		m.mu.Unlock()
		m.notifyState(rec)
		if m.b.events != nil {
			m.b.events.PublishSite(EventLibraryChanged, string(site.Weibo), "backfill:completed")
		}
		return
	}

	// --- Tier A: Pure offline legacy inline-URL cleanup (0 network requests, 0 delay) ---
	if len(buckets.offlineLinkOnly) > 0 {
		batch := buckets.offlineLinkOnly
		entry.rec.BackfillPhase = backfillPhaseOfflineLinks
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.mu.Unlock()

		removeWM := m.b.weiboRemoveWatermarkEnabled()
		var updatedKeys []string
		var processedKeys []string
		var recentAdded []CacheQueueRecentItem
		var storagePauseErr error
		nowStr := m.nowRFC3339()
		for _, item := range batch {
			if ctx.Err() != nil {
				break
			}
			fresh, ok, gErr := m.b.lib.GetItem(item.ItemKey)
			if gErr != nil {
				if isBackfillStorageError(gErr) {
					storagePauseErr = gErr
					break
				}
				processedKeys = append(processedKeys, item.ItemKey)
				continue
			}
			if !ok || strings.TrimSpace(fresh.ItemDir) == "" {
				processedKeys = append(processedKeys, item.ItemKey)
				continue
			}
			cleaned, hadLegacy := cleanLegacyInlineLinksInItem(fresh, nil)
			if !hadLegacy {
				m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
				processedKeys = append(processedKeys, item.ItemKey)
				continue
			}
			if !weiboHasPlaceholderGIFOnDisk(cleaned) && !weiboNeedsQualityBackfill(cleaned, removeWM) && weiboCanStampV4Tier0(cleaned, removeWM, cleaned.EditCount) {
				syncWeiboLocalMediaMetricsInMeta(&cleaned)
				stampWeiboStandardAndNoWMState(&cleaned)
				if library.IsAutoRecheckVersionReleased(cleaned) {
					cleaned.SkipAutoRecheck = false
					cleaned.SkipAutoRecheckVersion = 0
					cleaned.IgnoredMissing = pruneRecoveredIgnoredMissing(cleaned)
				}
			} else if library.IsAutoRecheckVersionReleased(cleaned) {
				cleaned.SkipAutoRecheckVersion = library.WeiboCacheStandardVersion
			}
			if _, sErr := m.b.lib.SaveItemMetadataOnly(fresh.ItemDir, cleaned); sErr != nil {
				m.b.logError("backfill.offline_links", sErr)
				if isBackfillStorageError(sErr) {
					storagePauseErr = sErr
					break
				}
				processedKeys = append(processedKeys, item.ItemKey)
				continue
			}
			updatedKeys = append(updatedKeys, item.ItemKey)
			processedKeys = append(processedKeys, item.ItemKey)
			recentAdded = append(recentAdded, CacheQueueRecentItem{
				ItemKey:  item.ItemKey,
				Title:    sanitizeQueueText(trimQueueSummaryTitle(firstNonEmpty(cleaned.Title, cleaned.Text, item.RawID))),
				CachedAt: nowStr,
			})
		}

		m.mu.Lock()
		for _, k := range processedKeys {
			m.markBackfillProcessedLocked(entry, k)
		}
		entry.rec.CachedCount += len(updatedKeys)
		entry.rec.SkippedCount += len(processedKeys) - len(updatedKeys)
		for _, r := range recentAdded {
			m.appendBackfillRecentLocked(entry, r.ItemKey, r.Title, r.CachedAt)
		}
		entry.rec.UpdatedAt = m.nowRFC3339()
		if storagePauseErr != nil {
			entry.rec.Status = CacheQueuePaused
			entry.rec.PauseReason = "storage"
			entry.rec.StopReason = "存储空间不足或写入失败，已暂停补全"
			entry.rec.NextRunAt = ""
			m.saveLoggedLocked("backfill_storage_pause")
			rec := entry.rec
			m.mu.Unlock()
			m.publishBackfillBatchLibraryChanged(updatedKeys)
			m.notifyState(rec)
			return
		}
		// If nothing remains after Tier A, complete right away!
		if len(buckets.fastCDN) == 0 && len(buckets.subscribedUIDs) == 0 && len(buckets.fallbackDetail) == 0 {
			rec := m.completeBackfillLocked(entry)
			m.mu.Unlock()
			m.publishBackfillBatchLibraryChanged(updatedKeys)
			m.notifyState(rec)
			return
		}
		m.saveLoggedLocked("backfill_tier_a")
		rec := entry.rec
		m.mu.Unlock()
		m.publishBackfillBatchLibraryChanged(updatedKeys)
		m.notifyState(rec)
		return
	}

	// --- Tier B: Pure CDN /oslarge/ fast backfill (0 Weibo JSON API calls, 2–5s pacing, isolated from JSON API backoff) ---
	if len(buckets.fastCDN) > 0 {
		item := buckets.fastCDN[0]
		title := trimQueueSummaryTitle(firstNonEmpty(item.Title, item.Text, item.RawID))
		entry.rec.BackfillPhase = backfillPhaseFastCDN
		entry.rec.ActiveItemKey = item.ItemKey
		entry.rec.ActiveTitle = sanitizeQueueText(title)
		entry.rec.UpdatedAt = m.nowRFC3339()
		stepCtx, stepCancel := context.WithCancel(ctx)
		entry.rt.stepCancel = stepCancel
		m.mu.Unlock()

		res, bErr := m.b.dl.BackfillWeiboNoWMCompanions(
			stepCtx,
			item.ItemKey,
			m.b.weibo.MediaTransport(),
			nil,
			func(meta library.ItemMetadata) (library.ItemMetadata, bool) {
				return cleanLegacyInlineLinksInItem(meta, nil)
			},
		)

		m.mu.Lock()
		stepCancel()
		entry.rt.stepCancel = nil
		if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
			m.mu.Unlock()
			return
		}
		if bErr != nil {
			kind := site.KindOf(bErr)
			if kind == site.ErrKindAuthRequired {
				m.mu.Unlock()
				m.pauseForSite(site.Weibo, "auth_required", "微博登录已失效，重新登录后自动继续")
				return
			}
			if isBackfillStorageError(bErr) {
				entry.rec.Status = CacheQueuePaused
				entry.rec.PauseReason = "storage"
				entry.rec.StopReason = "存储空间不足或写入失败，已暂停补全"
				entry.rec.NextRunAt = ""
				entry.rec.UpdatedAt = m.nowRFC3339()
				m.saveLoggedLocked("backfill_storage_pause")
				rec := entry.rec
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}
			if isBackoffOrQuotaKind(kind) && m.b != nil {
				// Optional /oslarge/ CDN 418/429 skips this item for this run without stamping v3
				// and without tripping Weibo JSON API site-wide backoff (DEC-089).
				m.b.logInfo(fmt.Sprintf("backfill.fast_cdn_skip site=weibo item=%s kind=%s", item.ItemKey, kind))
			}
			m.markBackfillProcessedLocked(entry, item.ItemKey)
			entry.rec.SkippedCount++
		} else {
			m.markBackfillProcessedLocked(entry, item.ItemKey)
			if res.AddedCompanions > 0 || res.LinksCleaned {
				entry.rec.CachedCount++
				m.appendBackfillRecentLocked(entry, item.ItemKey, title, m.nowRFC3339())
			} else {
				entry.rec.SkippedCount++
			}
		}
		var rec cacheQueueRecord
		switch {
		case len(buckets.fastCDN) > 1:
			rec = m.scheduleFastCDNWaitLocked(entry, backfillPhaseFastCDN, "纯 CDN 快速补全中")
		case len(buckets.subscribedUIDs) > 0:
			rec = m.scheduleSlowAPIWaitLocked(entry, backfillPhaseSubscribedTimeline, "准备按已订阅博主列表补全历史条目", false)
		case len(buckets.fallbackDetail) > 0:
			rec = m.scheduleSlowAPIWaitLocked(entry, backfillPhaseFallbackDetail, "准备按单条详情补全历史条目", false)
		default:
			rec = m.completeBackfillLocked(entry)
		}
		m.mu.Unlock()
		if ctx.Err() == nil {
			if bErr == nil {
				if res.AddedCompanions > 0 || res.LinksCleaned {
					m.b.clearVersionReleasedSkipAutoRecheck(item.ItemKey)
				} else {
					m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
				}
			} else if isRemoteDegradedOrUnavailableError(bErr) {
				m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
			}
		}
		if bErr == nil && m.b.events != nil {
			m.b.events.PublishSite(EventLibraryChanged, string(site.Weibo), item.ItemKey)
		}
		m.notifyState(rec)
		return
	}

	// --- Tier C: Items missing pic_id require Weibo API (strict login + 100/hour quota + backoff) ---
	if !m.hasSiteLogin(site.Weibo) {
		entry.rec.Status = CacheQueuePaused
		entry.rec.PauseReason = "auth_required"
		entry.rec.StopReason = "剩余历史条目需查询微博接口，请先登录微博后继续"
		entry.rec.NextRunAt = ""
		entry.rec.ActiveItemKey = ""
		entry.rec.ActiveTitle = ""
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked("backfill_auth_pause")
		rec := entry.rec
		m.mu.Unlock()
		m.notifyState(rec)
		return
	}

	// --- Tier C1: Batch-match subscribed Weibo authors via mymblog ---
	if len(entry.rec.BackfillSubUIDs) == 0 && len(buckets.subscribedUIDs) > 0 {
		entry.rec.BackfillSubUIDs = append([]string(nil), buckets.subscribedUIDs...)
		entry.rec.BackfillSubIndex = 0
		entry.rec.BackfillSubCursor = ""
	}
	for entry.rec.BackfillSubIndex < len(entry.rec.BackfillSubUIDs) {
		uid := entry.rec.BackfillSubUIDs[entry.rec.BackfillSubIndex]
		if len(buckets.subscribedByUID[uid]) > 0 {
			break
		}
		entry.rec.BackfillSubIndex++
		entry.rec.BackfillSubCursor = ""
	}
	if entry.rec.BackfillSubIndex < len(entry.rec.BackfillSubUIDs) {
		isProbe := entry.rt.manualProbeOnce
		if isProbe {
			entry.rt.manualProbeOnce = false
		} else if blocked, _ := m.siteBackoffOrQuotaEnd(site.Weibo, m.clock.Now()); blocked {
			kind := site.ErrKindBackoff
			if !m.backgroundQuotaAvailable(site.Weibo) {
				kind = site.ErrKindQuota
			}
			rec := m.enterWaitingBackoffLocked(entry, site.Weibo, kind)
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}
		uid := entry.rec.BackfillSubUIDs[entry.rec.BackfillSubIndex]
		cur := entry.rec.BackfillSubCursor
		pendingForUID := make(map[string]library.ItemMetadata, len(buckets.subscribedByUID[uid]))
		for _, item := range buckets.subscribedByUID[uid] {
			pendingForUID[strings.TrimSpace(item.RawID)] = item
		}

		entry.rec.BackfillPhase = backfillPhaseSubscribedTimeline
		entry.rec.ActiveItemKey = ""
		entry.rec.ActiveTitle = sanitizeQueueText("查询已订阅微博列表 · " + uid)
		entry.rec.UpdatedAt = m.nowRFC3339()
		baseStepCtx := site.WithAutomaticRequests(ctx, "cache_queue")
		if isProbe {
			baseStepCtx = site.WithManualProbe(ctx)
		}
		stepCtx, stepCancel := context.WithCancel(baseStepCtx)
		entry.rt.stepCancel = stepCancel
		m.mu.Unlock()

		pageNum, sinceID := weibo.ParseCursor(cur)
		pg, fetchErr := m.b.weibo.GetUserPosts(stepCtx, weibo.UserPostsRequest{
			UID:     uid,
			Page:    pageNum,
			SinceID: sinceID,
			Feature: weibo.FeatureAll,
			StreamOptions: weibo.StreamSelectOptions{
				PreferredCodec: m.b.preferredWeiboCodec(),
				MaxResolution:  m.b.currentWeiboMaxResolution(),
			},
		})
		if fetchErr == nil && m.b != nil {
			if isProbe {
				m.b.onManualSiteRequestSuccess(site.Weibo)
			} else {
				m.recordQueueAutomaticSuccess(site.Weibo)
			}
		}

		m.mu.Lock()
		stepCancel()
		entry.rt.stepCancel = nil
		if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
			m.mu.Unlock()
			return
		}
		if fetchErr != nil {
			kind := site.KindOf(fetchErr)
			if kind == site.ErrKindAuthRequired {
				m.mu.Unlock()
				m.pauseForSite(site.Weibo, "auth_required", "微博登录已失效，重新登录后自动继续")
				return
			}
			if isBackoffOrQuotaKind(kind) {
				rec := m.handleSiteBackfillBackoffLocked(entry, site.Weibo, kind, fetchErr, isProbe)
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}
			// Account unavailable/schema/network on timeline: skip remaining pages for this UID
			// so unmatched items automatically fall back to Tier C2 statuses/show.
			entry.rec.BackfillSubIndex++
			entry.rec.BackfillSubCursor = ""
			rec := m.scheduleSlowAPIWaitLocked(entry, backfillPhaseSubscribedTimeline, "跳过异常博主，等待下一次微博列表检查", false)
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}
		entry.rec.BackfillConsecRiskStops = 0
		if pg.UncertainEmpty {
			// DEC-089: never upgrade single-account UncertainEmpty to site-wide risk_control;
			// skip this UID's timeline so unmatched items fall back to Tier C2 cleanly.
			entry.rec.BackfillSubIndex++
			entry.rec.BackfillSubCursor = ""
			rec := m.scheduleSlowAPIWaitLocked(entry, backfillPhaseSubscribedTimeline, "该博主列表暂无可见微博，等待下一次列表检查", false)
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}

		var matched []backfillMatchedItem
		matchedCount := 0
		for _, post := range pg.Posts {
			meta, ok := pendingForUID[strings.TrimSpace(post.Mid)]
			if !ok {
				continue
			}
			delete(pendingForUID, strings.TrimSpace(post.Mid))
			overrides, remoteLinks := buildWeiboOverridesFromPost(post)
			matched = append(matched, backfillMatchedItem{
				itemKey:     meta.ItemKey,
				title:       trimQueueSummaryTitle(firstNonEmpty(meta.Title, meta.Text, post.Text, meta.RawID)),
				overrides:   overrides,
				remoteLinks: remoteLinks,
			})
			matchedCount++
		}

		nextCur := ""
		if pg.HasMore && !pg.BottomTipsVisible {
			nextCur = weibo.FormatCursor(pg.NextPage, pg.NextSinceID)
		}
		uidDone := !pg.HasMore || pg.BottomTipsVisible || nextCur == "" || nextCur == cur || len(pendingForUID) == 0

		if matchedCount > 0 {
			entry.rt.backfillMatched = matched
			entry.rt.backfillPendingCursor = nextCur
			entry.rt.backfillPendingUIDDone = uidDone
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("backfill_sub_matched")
			rec := entry.rec
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}

		if uidDone {
			entry.rec.BackfillSubIndex++
			entry.rec.BackfillSubCursor = ""
		} else {
			entry.rec.BackfillSubCursor = sanitizeQueueCursor(nextCur)
		}
		// Next step calls a Weibo JSON API (mymblog or statuses/show), so strictly pace at 40–150s.
		rec := m.scheduleSlowAPIWaitLocked(entry, backfillPhaseSubscribedTimeline, "正在按已订阅博主列表匹配历史条目", false)
		m.mu.Unlock()
		m.notifyState(rec)
		return
	}

	// --- Tier C2: Fallback per-item GetPost (statuses/show) under strict Weibo slow pacing & 100/h quota ---
	var remaining []library.ItemMetadata
	remaining = append(remaining, buckets.fallbackDetail...)
	for _, uid := range buckets.subscribedUIDs {
		remaining = append(remaining, buckets.subscribedByUID[uid]...)
	}
	if len(remaining) == 0 {
		rec := m.completeBackfillLocked(entry)
		m.mu.Unlock()
		m.notifyState(rec)
		if m.b.events != nil {
			m.b.events.PublishSite(EventLibraryChanged, string(site.Weibo), "backfill:completed")
		}
		return
	}

	isProbe := entry.rt.manualProbeOnce
	if isProbe {
		entry.rt.manualProbeOnce = false
	} else if blocked, _ := m.siteBackoffOrQuotaEnd(site.Weibo, m.clock.Now()); blocked {
		kind := site.ErrKindBackoff
		if !m.backgroundQuotaAvailable(site.Weibo) {
			kind = site.ErrKindQuota
		}
		rec := m.enterWaitingBackoffLocked(entry, site.Weibo, kind)
		m.mu.Unlock()
		m.notifyState(rec)
		return
	}

	item := remaining[0]
	title := trimQueueSummaryTitle(firstNonEmpty(item.Title, item.Text, item.RawID))
	entry.rec.BackfillPhase = backfillPhaseFallbackDetail
	entry.rec.ActiveItemKey = item.ItemKey
	entry.rec.ActiveTitle = sanitizeQueueText(title)
	entry.rec.UpdatedAt = m.nowRFC3339()
	baseStepCtx := site.WithAutomaticRequests(ctx, "cache_queue")
	if isProbe {
		baseStepCtx = site.WithManualProbe(ctx)
	}
	stepCtx, stepCancel := context.WithCancel(baseStepCtx)
	entry.rt.stepCancel = stepCancel
	m.mu.Unlock()

	postOpt := weibo.PostOptions{
		StreamOptions: weibo.StreamSelectOptions{
			PreferredCodec: m.b.preferredWeiboCodec(),
			MaxResolution:  m.b.currentWeiboMaxResolution(),
		},
	}
	post, getErr := m.b.weibo.GetPost(stepCtx, item.RawID, postOpt)

	var backfillRes download.WeiboBackfillResult
	var backfillErr error
	var didCache bool
	removeWM := m.b.weiboRemoveWatermarkEnabled()
	if getErr == nil && post != nil && !post.Unavailable {
		dec := m.b.inspectWeiboCachedPostDeferred(*post, item, "backfill")
		recordAPISuccess := func() {
			if m.b != nil {
				if isProbe {
					m.b.onManualSiteRequestSuccess(site.Weibo)
				} else {
					m.recordQueueAutomaticSuccess(site.Weibo)
				}
			}
		}
		runNoWMCompanionBackfill := func() {
			overrides, remoteLinks := buildWeiboOverridesFromPost(*post)
			backfillRes, backfillErr = m.b.dl.BackfillWeiboNoWMCompanions(
				stepCtx,
				item.ItemKey,
				m.b.weibo.MediaTransport(),
				overrides,
				func(meta library.ItemMetadata) (library.ItemMetadata, bool) {
					cleaned, hadLegacy := cleanLegacyInlineLinksInItem(meta, remoteLinks)
					changed := hadLegacy
					if len(cleaned.Links) == 0 && len(post.Links) > 0 {
						cleaned.Links = siteLinksToLibraryLinks(post.Links)
						changed = true
					}
					if cleaned.Origin != nil && post.Retweeted != nil && len(cleaned.Origin.Links) == 0 && len(post.Retweeted.Links) > 0 {
						cleaned.Origin.Links = siteLinksToLibraryLinks(post.Retweeted.Links)
						changed = true
					}
					if post.EditCount > 0 && cleaned.EditCount == 0 {
						cleaned.EditCount = post.EditCount
						changed = true
					}
					if repairWeiboGIFFlagsInMeta(&cleaned) {
						changed = true
					}
					return cleaned, changed
				},
			)
			if backfillErr == nil && (backfillRes.AddedCompanions > 0 || backfillRes.LinksCleaned || backfillRes.StampedStandard) {
				didCache = true
			}
			if backfillErr == nil {
				if backfillRes.AddedCompanions > 0 || backfillRes.LinksCleaned {
					m.b.clearVersionReleasedSkipAutoRecheck(item.ItemKey)
				} else {
					m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
				}
			} else if stepCtx.Err() == nil && ctx.Err() == nil && isRemoteDegradedOrUnavailableError(backfillErr) {
				m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
			}
		}
		switch dec.action {
		case inspectConflict:
			recordAPISuccess()
			if m.b != nil && m.b.conflicts != nil {
				if saved, changed, cErr := m.b.conflicts.recordOrUpdate(dec.conflict); cErr == nil && changed && m.b.events != nil {
					m.b.events.PublishSite(EventCacheConflictsChanged, saved.Site, saved.ItemKey)
				}
			}
			// Additive /oslarge/ companion backfill never modifies local V1 text or primary images,
			// so a text-only conflict still allows completing missing NoWM companions safely.
			if dec.conflict.ReasonKind == ConflictReasonText && removeWM && library.WeiboNeedsNoWMBackfill(item, true) {
				runNoWMCompanionBackfill()
			}
			if stepCtx.Err() == nil && ctx.Err() == nil {
				m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
			}
		case inspectEnqueue:
			images, singleVideo := post.EffectiveMedia()
			remoteSingleVid := singleVideo != nil && len(images) == 0
			mediaAbbreviated := post.MediaIncomplete || post.OriginIncomplete || (post.Retweeted != nil && post.Retweeted.MediaIncomplete)
			saveCover := m.b == nil || m.b.settings == nil || m.b.GetSettings().Download.SaveCover
			if weiboTierC2NeedsFullReenqueue(item, *post, images, singleVideo, remoteSingleVid, saveCover) {
				built, bErr := m.b.buildWeiboWorkPlanFromPost(post)
				if bErr == nil {
					_, _, stopErr := m.b.attachWeiboEditHistoryBestEffort(stepCtx, post, &built)
					if stopErr != nil {
						getErr = stopErr
					} else {
						recordAPISuccess()
						var viaCopy *library.ItemVia
						if item.Via != nil {
							cp := *item.Via
							viaCopy = &cp
						}
						dlTask, _, eErr := m.b.enqueueWeiboPostWithSourceInfo(stepCtx, item.RawID, "queue", viaCopy, &built)
						if eErr != nil {
							backfillErr = eErr
							if stepCtx.Err() == nil && ctx.Err() == nil && isRemoteDegradedOrUnavailableError(eErr) {
								m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
							}
						} else {
							wErr := m.b.dl.WaitTasks(stepCtx, dlTask.TaskID)
							dismissed := m.b.consumeSilentDismissTask(dlTask.TaskID)
							if wErr != nil {
								if stepCtx.Err() == nil && ctx.Err() == nil && isRemoteDegradedOrUnavailableError(wErr) {
									if m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey) {
										dismissed = true
									}
								} else {
									backfillErr = wErr
								}
							} else {
								didCache = true
							}
							if dismissed {
								_ = m.b.dl.Remove(dlTask.TaskID)
								if m.b.events != nil {
									m.b.events.PublishSite(EventTaskUpdated, string(site.Weibo), "auto_refreeze:"+dlTask.TaskID)
								}
							}
						}
					}
				} else {
					recordAPISuccess()
					backfillErr = bErr
					if stepCtx.Err() == nil && ctx.Err() == nil && isRemoteDegradedOrUnavailableError(bErr) {
						m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
					}
				}
			} else if removeWM && !mediaAbbreviated && library.WeiboNeedsNoWMBackfill(item, true) {
				// Pure NoWM companion backfill (complete payload, watermark removal enabled,
				// no full re-cache / quality upgrade needed): reuse fast BackfillWeiboNoWMCompanions.
				recordAPISuccess()
				runNoWMCompanionBackfill()
			} else {
				// Abbreviated payload or watermark removal disabled: do not download /oslarge/
				// and do not falsely stamp v5.
				recordAPISuccess()
				if stepCtx.Err() == nil && ctx.Err() == nil {
					m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
				}
			}
		default: // inspectSkipNoOp
			recordAPISuccess()
			if removeWM && library.WeiboNeedsNoWMBackfill(item, true) {
				runNoWMCompanionBackfill()
			} else if dec.postInspect != nil {
				dec.postInspect()
				if !dec.postInspectRefreezeOnly {
					didCache = true
				}
			}
		}
	} else if getErr == nil && m.b != nil {
		if isProbe {
			m.b.onManualSiteRequestSuccess(site.Weibo)
		} else {
			m.recordQueueAutomaticSuccess(site.Weibo)
		}
	}

	m.mu.Lock()
	stepCancel()
	entry.rt.stepCancel = nil
	if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	refreezeAfterStep := false
	if getErr != nil {
		kind := site.KindOf(getErr)
		if kind == site.ErrKindAuthRequired {
			m.mu.Unlock()
			m.pauseForSite(site.Weibo, "auth_required", "微博登录已失效，重新登录后自动继续")
			return
		}
		if isBackoffOrQuotaKind(kind) {
			rec := m.handleSiteBackfillBackoffLocked(entry, site.Weibo, kind, getErr, isProbe)
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}
		if isBackfillStorageError(getErr) {
			entry.rec.Status = CacheQueuePaused
			entry.rec.PauseReason = "storage"
			entry.rec.StopReason = "存储空间不足或写入失败，已暂停补全"
			entry.rec.NextRunAt = ""
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("backfill_storage_pause")
			rec := entry.rec
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}
		// Post deleted / unavailable / forbidden: skip without modifying local files!
		if isRemoteDegradedOrUnavailableError(getErr) {
			refreezeAfterStep = true
		}
		m.markBackfillProcessedLocked(entry, item.ItemKey)
		entry.rec.SkippedCount++
	} else if backfillErr != nil {
		kind := site.KindOf(backfillErr)
		if kind == site.ErrKindAuthRequired {
			m.mu.Unlock()
			m.pauseForSite(site.Weibo, "auth_required", "微博登录已失效，重新登录后自动继续")
			return
		}
		if isBackfillStorageError(backfillErr) {
			entry.rec.Status = CacheQueuePaused
			entry.rec.PauseReason = "storage"
			entry.rec.StopReason = "存储空间不足或写入失败，已暂停补全"
			entry.rec.NextRunAt = ""
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("backfill_storage_pause")
			rec := entry.rec
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}
		if isBackoffOrQuotaKind(kind) && m.b != nil {
			// Optional /oslarge/ CDN 418/429 skips this item without stamping v3 or tripping JSON API backoff.
			m.b.logInfo(fmt.Sprintf("backfill.fallback_cdn_skip site=weibo item=%s kind=%s", item.ItemKey, kind))
		}
		m.markBackfillProcessedLocked(entry, item.ItemKey)
		entry.rec.SkippedCount++
	} else if post == nil || post.Unavailable {
		refreezeAfterStep = true
		m.markBackfillProcessedLocked(entry, item.ItemKey)
		entry.rec.SkippedCount++
	} else {
		entry.rec.BackfillConsecRiskStops = 0
		m.markBackfillProcessedLocked(entry, item.ItemKey)
		if didCache {
			entry.rec.CachedCount++
			m.appendBackfillRecentLocked(entry, item.ItemKey, title, m.nowRFC3339())
		} else {
			entry.rec.SkippedCount++
		}
	}

	var rec cacheQueueRecord
	if len(remaining) <= 1 {
		rec = m.completeBackfillLocked(entry)
	} else {
		rec = m.scheduleSlowAPIWaitLocked(entry, backfillPhaseFallbackDetail, "等待下一条", didCache)
	}
	m.mu.Unlock()
	if refreezeAfterStep && ctx.Err() == nil && m.b != nil {
		m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
	}
	if didCache && m.b.events != nil {
		m.b.events.PublishSite(EventLibraryChanged, string(site.Weibo), item.ItemKey)
	}
	m.notifyState(rec)
}

// publishBackfillBatchLibraryChanged emits at most one EventLibraryChanged for a
// Tier A offline backfill batch so large bursts never flood the UI event loop.
// Single-item updates preserve the exact ItemKey message for callers/tests.
func (m *cacheQueueManager) publishBackfillBatchLibraryChanged(updatedKeys []string) {
	if m == nil || m.b == nil || m.b.events == nil || len(updatedKeys) == 0 {
		return
	}
	if len(updatedKeys) == 1 {
		m.b.events.PublishSite(EventLibraryChanged, string(site.Weibo), updatedKeys[0])
		return
	}
	m.b.events.PublishSite(EventLibraryChanged, string(site.Weibo), fmt.Sprintf("backfill:offline_links:%d", len(updatedKeys)))
}

func bilibiliHasAudioSidecarMeta(meta library.ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Bilibili)) ||
		!strings.EqualFold(strings.TrimSpace(meta.Kind), "video") {
		return false
	}
	for _, part := range meta.Parts {
		rel := strings.TrimSpace(part.Audio.SavedAs)
		if rel != "" && rel != part.File {
			return true
		}
	}
	for _, mf := range meta.Media {
		if mf.Role == "audio" && strings.TrimSpace(mf.Path) != "" {
			return true
		}
	}
	return false
}

func bilibiliHasAnyAudioSidecarMeta(items []library.ItemMetadata) bool {
	for _, item := range items {
		if bilibiliHasAudioSidecarMeta(item) {
			return true
		}
	}
	return false
}

func (b *Backend) repairBilibiliOfflineSidecars(ctx context.Context, meta library.ItemMetadata) (repairedCount int, stampedV4 bool, err error) {
	if b == nil || b.lib == nil {
		return 0, false, nil
	}
	fresh, ok, gErr := b.lib.GetItem(meta.ItemKey)
	if gErr != nil {
		return 0, false, gErr
	}
	if !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return 0, false, nil
	}

	seen := make(map[string]bool)
	var sidecarRels []string
	for _, part := range fresh.Parts {
		rel := strings.TrimSpace(part.Audio.SavedAs)
		if rel != "" && rel != part.File && !seen[rel] {
			seen[rel] = true
			sidecarRels = append(sidecarRels, rel)
		}
	}
	for _, mf := range fresh.Media {
		if mf.Role == "audio" && strings.TrimSpace(mf.Path) != "" && !seen[mf.Path] {
			seen[mf.Path] = true
			sidecarRels = append(sidecarRels, mf.Path)
		}
	}

	allSidecarsHealthy := true
	for _, rel := range sidecarRels {
		if err := ctx.Err(); err != nil {
			return repairedCount, false, err
		}
		full, rErr := library.ResolveItemPath(fresh.ItemDir, rel)
		if rErr != nil {
			allSidecarsHealthy = false
			continue
		}
		needs, nErr := download.NeedsAudioM4SDefragment(full)
		if nErr != nil {
			allSidecarsHealthy = false
			continue
		}
		if !needs {
			continue
		}
		summary, dErr := download.DefragmentAudioM4SContext(ctx, full, full)
		if dErr != nil {
			allSidecarsHealthy = false
			if isBackfillStorageError(dErr) || ctx.Err() != nil {
				return repairedCount, false, dErr
			}
			b.logError("backfill.bilibili_offline_audio", dErr)
			continue
		}
		updatedMedia := false
		for i := range fresh.Media {
			if fresh.Media[i].Path == rel {
				fresh.Media[i].Bytes = summary.FileBytes
				fresh.Media[i].SHA256 = summary.SHA256
				updatedMedia = true
				break
			}
		}
		if !updatedMedia {
			fresh.Media = append(fresh.Media, library.MediaFile{
				Role:   "audio",
				Path:   rel,
				Bytes:  summary.FileBytes,
				SHA256: summary.SHA256,
			})
		}
		repairedCount++
	}

	now := time.Now().UTC()
	if b.queue != nil && b.queue.clock != nil {
		now = b.queue.clock.Now().UTC()
	}
	dlCfg := b.GetSettings().Download
	allChaptersReady := len(fresh.Parts) > 0
	for _, p := range fresh.Parts {
		if p.CID > 0 && !p.ChaptersChecked && len(p.Chapters) == 0 {
			allChaptersReady = false
			break
		}
	}
	if allSidecarsHealthy &&
		fresh.Status == "complete" &&
		!library.NeedsCompletion(fresh) &&
		len(fresh.Missing) == 0 &&
		fresh.CacheStandardVersion >= 3 &&
		fresh.CacheStandardVersion < library.BilibiliVideoStandardVersion &&
		allChaptersReady &&
		bilibiliVideoStreamsAtCeiling(fresh, dlCfg, now) &&
		bilibiliVideoExtrasSatisfied(fresh, dlCfg) {
		fresh.CacheStandardVersion = library.BilibiliVideoStandardVersion
		stampedV4 = true
		if library.IsAutoRecheckVersionReleased(fresh) {
			fresh.SkipAutoRecheck = false
			fresh.SkipAutoRecheckVersion = 0
			fresh.IgnoredMissing = pruneRecoveredIgnoredMissing(fresh)
		}
	}

	if repairedCount > 0 || stampedV4 {
		if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr != nil {
			return repairedCount, false, sErr
		}
	}
	return repairedCount, stampedV4, nil
}

func (m *cacheQueueManager) publishBilibiliOfflineAudioLibraryChanged(updatedKeys []string) {
	if m == nil || m.b == nil || m.b.events == nil || len(updatedKeys) == 0 {
		return
	}
	if len(updatedKeys) == 1 {
		m.b.events.PublishSite(EventLibraryChanged, string(site.Bilibili), updatedKeys[0])
		return
	}
	m.b.events.PublishSite(EventLibraryChanged, string(site.Bilibili), fmt.Sprintf("backfill:offline_audio:%d", len(updatedKeys)))
}

// advanceSiteBackfillStep executes one unit of cross-site historical cache
// backfill for bilibili, douyin, or x (covering historical cached forwards and
// unsubscribed creators' items below library.SiteCacheStandardVersion; DEC-096).
// Caller holds m.mu on entry; this method unlocks m.mu before returning.
func (m *cacheQueueManager) advanceSiteBackfillStep(ctx context.Context, entry *cacheQueueEntry) {
	siteID := site.ID(entry.rec.Site)
	if m.b == nil || m.b.lib == nil || m.b.dl == nil {
		rec := m.completeBackfillLocked(entry)
		m.mu.Unlock()
		m.notifyState(rec)
		return
	}

	processed := make(map[string]bool, len(entry.rec.ProcessedKeys))
	for _, k := range entry.rec.ProcessedKeys {
		if k != "" {
			processed[k] = true
		}
	}
	for k := range entry.rt.seenKeys {
		processed[k] = true
	}

	m.mu.Unlock()
	cands, scanErr := m.b.scanSiteBackfillCandidates(siteID, processed)
	m.mu.Lock()
	if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	if scanErr != nil {
		entry.rec.Status = CacheQueuePaused
		entry.rec.PauseReason = "storage"
		entry.rec.StopReason = sanitizeQueueText("读取本地媒体库失败：" + scanErr.Error())
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked("site_backfill_scan_err")
		rec := entry.rec
		m.mu.Unlock()
		m.notifyState(rec)
		return
	}
	doneSoFar := entry.rec.CachedCount + entry.rec.SkippedCount
	if total := doneSoFar + len(cands); total > entry.rec.BackfillTotal {
		entry.rec.BackfillTotal = total
	}
	if len(cands) == 0 {
		rec := m.completeBackfillLocked(entry)
		m.mu.Unlock()
		m.notifyState(rec)
		if m.b.events != nil {
			m.b.events.PublishSite(EventLibraryChanged, string(siteID), "backfill:completed")
		}
		return
	}

	// Pure offline zero-API repair pass for Bilibili Hi-Res/Dolby audio sidecar .m4a
	// defragmentation (0 API calls, 0 delay, works without login or during site backoff).
	if siteID == site.Bilibili {
		var offlineBatch []library.ItemMetadata
		for _, c := range cands {
			if bilibiliHasAudioSidecarMeta(c) && !entry.rt.offlineAudioDone[c.ItemKey] {
				offlineBatch = append(offlineBatch, c)
			}
		}
		if len(offlineBatch) > 0 {
			entry.rec.BackfillPhase = backfillPhaseOfflineAudio
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.mu.Unlock()

			nowStr := m.nowRFC3339()
			var checkedKeys []string
			var stampedKeys []string
			var updatedKeys []string
			var recentAdded []CacheQueueRecentItem
			var storagePauseErr error
			for _, item := range offlineBatch {
				if ctx.Err() != nil {
					break
				}
				repaired, stampedV4, rErr := m.b.repairBilibiliOfflineSidecars(ctx, item)
				if rErr != nil {
					if isBackfillStorageError(rErr) {
						storagePauseErr = rErr
						break
					}
					checkedKeys = append(checkedKeys, item.ItemKey)
					continue
				}
				checkedKeys = append(checkedKeys, item.ItemKey)
				if repaired > 0 || stampedV4 {
					updatedKeys = append(updatedKeys, item.ItemKey)
				}
				if stampedV4 {
					stampedKeys = append(stampedKeys, item.ItemKey)
					recentAdded = append(recentAdded, CacheQueueRecentItem{
						ItemKey:  item.ItemKey,
						Title:    sanitizeQueueText(trimQueueSummaryTitle(firstNonEmpty(item.Title, item.RawID))),
						CachedAt: nowStr,
					})
				}
			}

			m.mu.Lock()
			if entry.rt.offlineAudioDone == nil {
				entry.rt.offlineAudioDone = make(map[string]bool)
			}
			for _, k := range checkedKeys {
				entry.rt.offlineAudioDone[k] = true
			}
			for _, k := range stampedKeys {
				m.markBackfillProcessedLocked(entry, k)
			}
			entry.rec.CachedCount += len(stampedKeys)
			for _, r := range recentAdded {
				m.appendBackfillRecentLocked(entry, r.ItemKey, r.Title, r.CachedAt)
			}
			entry.rec.UpdatedAt = m.nowRFC3339()
			if storagePauseErr != nil {
				entry.rec.Status = CacheQueuePaused
				entry.rec.PauseReason = "storage"
				entry.rec.StopReason = "存储空间不足或写入失败，已暂停补全"
				entry.rec.NextRunAt = ""
				m.saveLoggedLocked("site_backfill_offline_audio_storage")
				rec := entry.rec
				m.mu.Unlock()
				m.publishBilibiliOfflineAudioLibraryChanged(updatedKeys)
				m.notifyState(rec)
				return
			}
			entry.rec.BackfillPhase = backfillPhaseSiteStandard
			if len(stampedKeys) >= len(cands) {
				rec := m.completeBackfillLocked(entry)
				m.mu.Unlock()
				m.publishBilibiliOfflineAudioLibraryChanged(updatedKeys)
				m.notifyState(rec)
				return
			}
			m.saveLoggedLocked("site_backfill_offline_audio")
			rec := entry.rec
			m.mu.Unlock()
			m.publishBilibiliOfflineAudioLibraryChanged(updatedKeys)
			m.notifyState(rec)
			return
		}
		entry.rec.BackfillPhase = backfillPhaseSiteStandard
	}

	if !m.hasSiteLogin(siteID) {
		entry.rec.Status = CacheQueuePaused
		entry.rec.PauseReason = "auth_required"
		entry.rec.StopReason = "未登录或登录已失效，重新登录后自动继续"
		entry.rec.NextRunAt = ""
		entry.rec.ActiveItemKey = ""
		entry.rec.ActiveTitle = ""
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked("site_backfill_auth_pause")
		rec := entry.rec
		m.mu.Unlock()
		m.notifyState(rec)
		return
	}

	// --- Tier C1 (Douyin & X): Drain buffered timeline matches with 0 detail API calls ---
	if (siteID == site.Douyin || siteID == site.X) && len(entry.rt.siteBackfillMatched) > 0 {
		match := entry.rt.siteBackfillMatched[0]
		entry.rt.siteBackfillMatched = entry.rt.siteBackfillMatched[1:]
		commitCursor := len(entry.rt.siteBackfillMatched) == 0
		title := trimQueueSummaryTitle(firstNonEmpty(match.meta.Title, match.meta.Text, match.meta.RawID))
		entry.rec.BackfillPhase = backfillPhaseSubscribedTimeline
		entry.rec.ActiveItemKey = sanitizeItemKey(match.itemKey)
		entry.rec.ActiveTitle = sanitizeQueueText(title)
		entry.rec.UpdatedAt = m.nowRFC3339()
		stepCtx, stepCancel := context.WithCancel(site.WithAutomaticRequests(ctx, "cache_queue"))
		entry.rt.stepCancel = stepCancel
		m.mu.Unlock()

		enq, postInspect, conflictRec, stepErr := m.b.executeMatchedSiteBackfillItem(stepCtx, siteID, match)
		if postInspect != nil {
			postInspect()
		}

		m.mu.Lock()
		stepCancel()
		entry.rt.stepCancel = nil
		if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
			if stepErr != nil && ctx.Err() == nil {
				entry.rt.siteBackfillMatched = append([]siteBackfillMatchedItem{match}, entry.rt.siteBackfillMatched...)
			}
			m.mu.Unlock()
			return
		}
		if commitCursor {
			if entry.rt.backfillPendingUIDDone {
				entry.rec.BackfillSubIndex++
				entry.rec.BackfillSubCursor = ""
				resetSiteBackfillSubCountersLocked(entry)
			} else if entry.rt.backfillPendingCursor != "" {
				entry.rec.BackfillSubCursor = sanitizeQueueCursorForSite(siteID, entry.rt.backfillPendingCursor)
			}
			entry.rt.backfillPendingCursor = ""
			entry.rt.backfillPendingUIDDone = false
		}
		if stepErr != nil {
			kind := site.KindOf(stepErr)
			if kind == site.ErrKindAuthRequired {
				m.mu.Unlock()
				m.pauseForSite(siteID, "auth_required", "登录已失效，重新登录后自动继续")
				return
			}
			if isBackoffOrQuotaKind(kind) {
				rec := m.handleSiteBackfillBackoffLocked(entry, siteID, kind, stepErr, false)
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}
			if isBackfillStorageError(stepErr) {
				entry.rec.Status = CacheQueuePaused
				entry.rec.PauseReason = "storage"
				entry.rec.StopReason = "存储空间不足或写入失败，已暂停补全"
				entry.rec.NextRunAt = ""
				entry.rec.UpdatedAt = m.nowRFC3339()
				m.saveLoggedLocked("site_backfill_storage_pause")
				rec := entry.rec
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}
			m.markBackfillProcessedLocked(entry, match.itemKey)
			entry.rt.lastItemZeroAPI = true
			entry.rec.ActiveTitle = ""
			rec := m.finishItemOutcomeLocked(entry, false)
			m.mu.Unlock()
			if ctx.Err() == nil && isRemoteDegradedOrUnavailableError(stepErr) {
				m.b.advanceVersionReleasedSkipAutoRecheck(match.itemKey)
			}
			m.notifyState(rec)
			return
		}

		entry.rec.BackfillConsecRiskStops = 0
		var notifyConflict *cacheConflictRecord
		if conflictRec != nil && m.b.conflicts != nil {
			if saved, changed, cErr := m.b.conflicts.recordOrUpdate(*conflictRec); cErr == nil && changed {
				notifyConflict = &saved
			}
		}
		m.markBackfillProcessedLocked(entry, match.itemKey)
		if len(enq.taskIDs) > 0 {
			entry.rec.ActiveDownloadIDs = append([]string(nil), enq.taskIDs...)
			entry.rec.ActivePendingPages = append([]int(nil), enq.pendingPages...)
			entry.rt.nextPartEnqueuers = enq.nextParts
			entry.rt.lastItemZeroAPI = enq.reusedListPlan
			entry.rec.ActiveItemKey = sanitizeItemKey(firstNonEmpty(enq.itemKey, match.itemKey))
			entry.rec.ActiveTitle = sanitizeQueueText(firstNonEmpty(enq.title, title))
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("site_backfill_timeline_enqueued")
			rec := entry.rec
			m.mu.Unlock()
			if notifyConflict != nil && m.b.events != nil {
				m.b.events.PublishSite(EventCacheConflictsChanged, notifyConflict.Site, notifyConflict.ItemKey)
			}
			m.notifyState(rec)
			return
		}

		didUpgrade := !enq.probedNoTask && postInspect != nil && conflictRec == nil
		entry.rt.lastItemZeroAPI = true
		entry.rec.ActiveTitle = ""
		if didUpgrade {
			m.appendBackfillRecentLocked(entry, match.itemKey, title, m.nowRFC3339())
		}
		rec := m.finishItemOutcomeLocked(entry, didUpgrade)
		m.mu.Unlock()
		if notifyConflict != nil && m.b.events != nil {
			m.b.events.PublishSite(EventCacheConflictsChanged, notifyConflict.Site, notifyConflict.ItemKey)
		}
		m.notifyState(rec)
		return
	}

	// --- Tier C1 (Douyin & X): Subscribed creator timeline batch matching (18–20 items/call) ---
	if siteID == site.Douyin || siteID == site.X {
		subscribedUIDs, subByUID := m.b.groupSiteBackfillSubscribed(siteID, cands)
		if len(entry.rec.BackfillSubUIDs) == 0 && len(subscribedUIDs) > 0 && entry.rec.BackfillPhase != backfillPhaseFallbackDetail {
			entry.rec.BackfillSubUIDs = append([]string(nil), subscribedUIDs...)
			entry.rec.BackfillSubIndex = 0
			entry.rec.BackfillSubCursor = ""
			resetSiteBackfillSubCountersLocked(entry)
		}
		for entry.rec.BackfillSubIndex < len(entry.rec.BackfillSubUIDs) {
			uid := entry.rec.BackfillSubUIDs[entry.rec.BackfillSubIndex]
			if len(subByUID[uid]) > 0 {
				break
			}
			entry.rec.BackfillSubIndex++
			entry.rec.BackfillSubCursor = ""
			resetSiteBackfillSubCountersLocked(entry)
		}
		if entry.rec.BackfillSubIndex < len(entry.rec.BackfillSubUIDs) {
			isProbe := entry.rt.manualProbeOnce
			if isProbe {
				entry.rt.manualProbeOnce = false
			} else if blocked, _ := m.siteBackoffOrQuotaEnd(siteID, m.clock.Now()); blocked {
				kind := site.ErrKindBackoff
				if !m.backgroundQuotaAvailable(siteID) {
					kind = site.ErrKindQuota
				}
				rec := m.enterWaitingBackoffLocked(entry, siteID, kind)
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}

			uid := entry.rec.BackfillSubUIDs[entry.rec.BackfillSubIndex]
			cur := entry.rec.BackfillSubCursor
			totalFetched := entry.rt.siteBackfillSubTotal
			pendingForUID := make(map[string]library.ItemMetadata, len(subByUID[uid]))
			for _, it := range subByUID[uid] {
				if rawID := strings.TrimSpace(it.RawID); rawID != "" {
					pendingForUID[rawID] = it
				}
			}

			entry.rec.BackfillPhase = backfillPhaseSubscribedTimeline
			entry.rec.ActiveItemKey = ""
			entry.rec.ActiveTitle = sanitizeQueueText("按已订阅列表批量匹配历史条目 · " + uid)
			entry.rec.UpdatedAt = m.nowRFC3339()
			baseStepCtx := site.WithAutomaticRequests(ctx, "cache_queue")
			if isProbe {
				baseStepCtx = site.WithManualProbe(ctx)
			}
			stepCtx, stepCancel := context.WithCancel(baseStepCtx)
			entry.rt.stepCancel = stepCancel
			m.mu.Unlock()

			var (
				matched               []siteBackfillMatchedItem
				nextCur               string
				hasMore               bool
				uncertainEmpty        bool
				fetchedCount          int
				pageMaxNonPinnedPubTs int64
				fetchErr              error
			)
			switch siteID {
			case site.Douyin:
				res, details, err := m.b.douyinUserWorks(stepCtx, uid, cur, nil)
				fetchErr = err
				if err == nil {
					uncertainEmpty = res.UncertainEmpty
					hasMore = res.HasMore && res.NextCursor != ""
					nextCur = res.NextCursor
					fetchedCount = len(details)
					for i := range details {
						if !details[i].IsTop && details[i].CreateTime > pageMaxNonPinnedPubTs {
							pageMaxNonPinnedPubTs = details[i].CreateTime
						}
						id := strings.TrimSpace(details[i].ID)
						meta, ok := pendingForUID[id]
						if !ok {
							continue
						}
						delete(pendingForUID, id)
						cp := cloneDouyinWorkDetail(&details[i])
						matched = append(matched, siteBackfillMatchedItem{
							itemKey: meta.ItemKey,
							meta:    meta,
							douyin:  &cp,
						})
					}
				}
			case site.X:
				pg, err := m.b.x.GetUserTweets(stepCtx, x.UserTweetsRequest{
					RestID:            uid,
					Cursor:            strings.TrimSpace(cur),
					CrossCheckProfile: strings.TrimSpace(cur) == "",
					TotalFetched:      totalFetched,
				})
				fetchErr = err
				if err == nil && pg != nil {
					uncertainEmpty = pg.UncertainEmpty
					hasMore = pg.HasMore && !pg.ReachedVisibleLimit && !pg.BottomTipsVisible && strings.TrimSpace(pg.NextCursor) != ""
					nextCur = strings.TrimSpace(pg.NextCursor)
					fetchedCount = len(pg.Posts)
					for i := range pg.Posts {
						if !pg.Posts[i].Pinned && pg.Posts[i].CreatedAt > pageMaxNonPinnedPubTs {
							pageMaxNonPinnedPubTs = pg.Posts[i].CreatedAt
						}
						id := strings.TrimSpace(pg.Posts[i].ID)
						meta, ok := pendingForUID[id]
						if !ok {
							continue
						}
						delete(pendingForUID, id)
						cp := pg.Posts[i]
						matched = append(matched, siteBackfillMatchedItem{
							itemKey: meta.ItemKey,
							meta:    meta,
							xPost:   &cp,
						})
					}
				}
			}
			if fetchErr == nil && !uncertainEmpty && m.b != nil {
				if isProbe {
					m.b.onManualSiteRequestSuccess(siteID)
				} else {
					m.recordQueueAutomaticSuccess(siteID)
				}
			}

			m.mu.Lock()
			stepCancel()
			entry.rt.stepCancel = nil
			if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
				m.mu.Unlock()
				return
			}
			if fetchErr != nil {
				kind := site.KindOf(fetchErr)
				if kind == site.ErrKindAuthRequired {
					m.mu.Unlock()
					m.pauseForSite(siteID, "auth_required", "登录已失效，重新登录后自动继续")
					return
				}
				if isBackoffOrQuotaKind(kind) {
					rec := m.handleSiteBackfillBackoffLocked(entry, siteID, kind, fetchErr, isProbe)
					m.mu.Unlock()
					m.notifyState(rec)
					return
				}
				// Non-fatal account error on timeline: move on to next subscribed UID so
				// unmatched items fall back cleanly to Tier C2 detail lookup.
				entry.rec.BackfillSubIndex++
				entry.rec.BackfillSubCursor = ""
				resetSiteBackfillSubCountersLocked(entry)
				rec := m.enterSkippedPageWaitLocked(entry, siteID, "跳过异常博主，等待下一次列表匹配")
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}
			if uncertainEmpty {
				entry.rec.BackfillSubIndex++
				entry.rec.BackfillSubCursor = ""
				resetSiteBackfillSubCountersLocked(entry)
				rec := m.enterSkippedPageWaitLocked(entry, siteID, "该博主列表暂为空，等待下一次列表匹配")
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}

			entry.rec.BackfillConsecRiskStops = 0
			entry.rt.siteBackfillSubTotal += fetchedCount
			entry.rt.siteBackfillSubPages++
			if len(matched) > 0 {
				entry.rt.siteBackfillSubZeroPages = 0
			} else {
				entry.rt.siteBackfillSubZeroPages++
			}
			var minPendingPubTs int64
			allPendingHavePubTs := len(pendingForUID) > 0
			for _, pm := range pendingForUID {
				if pm.PubTs <= 0 {
					allPendingHavePubTs = false
					break
				}
				if minPendingPubTs == 0 || pm.PubTs < minPendingPubTs {
					minPendingPubTs = pm.PubTs
				}
			}
			olderThanCutoff := allPendingHavePubTs && minPendingPubTs > 0 &&
				pageMaxNonPinnedPubTs > 0 &&
				pageMaxNonPinnedPubTs < minPendingPubTs-int64(siteBackfillSubTimeCutoffSlack/time.Second)
			hitPageCap := entry.rt.siteBackfillSubPages >= siteBackfillSubMaxPages ||
				entry.rt.siteBackfillSubZeroPages >= siteBackfillSubMaxZeroMatchPages
			cleanNext := sanitizeQueueCursorForSite(siteID, nextCur)
			uidDone := !hasMore || cleanNext == "" || cleanNext == cur || len(pendingForUID) == 0 || olderThanCutoff || hitPageCap

			if len(matched) > 0 {
				entry.rt.siteBackfillMatched = matched
				entry.rt.backfillPendingCursor = cleanNext
				entry.rt.backfillPendingUIDDone = uidDone
				entry.rec.UpdatedAt = m.nowRFC3339()
				m.saveLoggedLocked("site_backfill_sub_matched")
				rec := entry.rec
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}

			if uidDone {
				entry.rec.BackfillSubIndex++
				entry.rec.BackfillSubCursor = ""
				resetSiteBackfillSubCountersLocked(entry)
			} else {
				entry.rec.BackfillSubCursor = cleanNext
			}
			rec := m.enterSkippedPageWaitLocked(entry, siteID, "正在按已订阅博主列表匹配历史条目")
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}
		if len(entry.rec.BackfillSubUIDs) > 0 {
			entry.rec.BackfillPhase = backfillPhaseFallbackDetail
		}
	}

	isProbe := entry.rt.manualProbeOnce
	if isProbe {
		entry.rt.manualProbeOnce = false
	} else if blocked, _ := m.siteBackoffOrQuotaEnd(siteID, m.clock.Now()); blocked {
		kind := site.ErrKindBackoff
		if !m.backgroundQuotaAvailable(siteID) {
			kind = site.ErrKindQuota
		}
		rec := m.enterWaitingBackoffLocked(entry, siteID, kind)
		m.mu.Unlock()
		m.notifyState(rec)
		return
	}

	item := cands[0]
	title := trimQueueSummaryTitle(firstNonEmpty(item.Title, item.Text, item.RawID))
	if entry.rec.BackfillPhase != backfillPhaseFallbackDetail {
		entry.rec.BackfillPhase = backfillPhaseSiteStandard
	}
	entry.rec.ActiveItemKey = sanitizeItemKey(item.ItemKey)
	entry.rec.ActiveTitle = sanitizeQueueText(title)
	entry.rec.UpdatedAt = m.nowRFC3339()
	baseStepCtx := site.WithAutomaticRequests(ctx, "cache_queue")
	if isProbe {
		baseStepCtx = site.WithManualProbe(ctx)
	}
	stepCtx, stepCancel := context.WithCancel(baseStepCtx)
	entry.rt.stepCancel = stepCancel
	m.mu.Unlock()

	enq, postInspect, conflictRec, stepErr := m.b.executeOneSiteBackfillItem(stepCtx, siteID, item)
	if stepErr == nil && m.b != nil {
		if isProbe {
			if !enq.probeRejected {
				m.b.onManualSiteRequestSuccess(siteID)
			}
		} else if !enq.probeRejected && !enq.reusedListPlan {
			m.recordQueueAutomaticSuccess(siteID)
		}
	}
	if postInspect != nil {
		postInspect()
	}

	m.mu.Lock()
	stepCancel()
	entry.rt.stepCancel = nil
	if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	if stepErr != nil {
		kind := site.KindOf(stepErr)
		if kind == site.ErrKindAuthRequired {
			m.mu.Unlock()
			m.pauseForSite(siteID, "auth_required", "登录已失效，重新登录后自动继续")
			return
		}
		if isBackoffOrQuotaKind(kind) {
			rec := m.handleSiteBackfillBackoffLocked(entry, siteID, kind, stepErr, isProbe)
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}
		if isBackfillStorageError(stepErr) {
			entry.rec.Status = CacheQueuePaused
			entry.rec.PauseReason = "storage"
			entry.rec.StopReason = "存储空间不足或写入失败，已暂停补全"
			entry.rec.NextRunAt = ""
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("site_backfill_storage_pause")
			rec := entry.rec
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}
		m.markBackfillProcessedLocked(entry, item.ItemKey)
		entry.rec.ActiveTitle = ""
		rec := m.finishItemOutcomeLocked(entry, false)
		m.mu.Unlock()
		if ctx.Err() == nil && isRemoteDegradedOrUnavailableError(stepErr) {
			m.b.advanceVersionReleasedSkipAutoRecheck(item.ItemKey)
		}
		m.notifyState(rec)
		return
	}

	entry.rec.BackfillConsecRiskStops = 0

	var notifyConflict *cacheConflictRecord
	if conflictRec != nil && m.b.conflicts != nil {
		if saved, changed, cErr := m.b.conflicts.recordOrUpdate(*conflictRec); cErr == nil && changed {
			notifyConflict = &saved
		}
	}

	m.markBackfillProcessedLocked(entry, item.ItemKey)
	if len(enq.taskIDs) > 0 {
		entry.rec.ActiveDownloadIDs = append([]string(nil), enq.taskIDs...)
		entry.rec.ActivePendingPages = append([]int(nil), enq.pendingPages...)
		entry.rt.nextPartEnqueuers = enq.nextParts
		entry.rt.lastItemZeroAPI = false
		entry.rec.ActiveItemKey = sanitizeItemKey(firstNonEmpty(enq.itemKey, item.ItemKey))
		entry.rec.ActiveTitle = sanitizeQueueText(firstNonEmpty(enq.title, title))
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked("site_backfill_enqueued")
		rec := entry.rec
		m.mu.Unlock()
		if notifyConflict != nil && m.b.events != nil {
			m.b.events.PublishSite(EventCacheConflictsChanged, notifyConflict.Site, notifyConflict.ItemKey)
		}
		m.notifyState(rec)
		return
	}

	didUpgrade := !enq.probedNoTask && postInspect != nil && conflictRec == nil
	entry.rec.ActiveTitle = ""
	if didUpgrade {
		m.appendBackfillRecentLocked(entry, item.ItemKey, title, m.nowRFC3339())
	}
	var rec cacheQueueRecord
	if len(cands) <= 1 {
		if didUpgrade {
			entry.rec.CachedCount++
		} else {
			entry.rec.SkippedCount++
		}
		rec = m.completeBackfillLocked(entry)
	} else {
		rec = m.finishItemOutcomeLocked(entry, didUpgrade)
	}
	m.mu.Unlock()
	if notifyConflict != nil && m.b.events != nil {
		m.b.events.PublishSite(EventCacheConflictsChanged, notifyConflict.Site, notifyConflict.ItemKey)
	}
	m.notifyState(rec)
}

func (b *Backend) executeOneSiteBackfillItem(
	ctx context.Context,
	siteID site.ID,
	meta library.ItemMetadata,
) (queueEnqueued, func(), *cacheConflictRecord, error) {
	fresh, ok, err := b.lib.GetItem(meta.ItemKey)
	if err == nil && ok {
		meta = fresh
	}
	if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsAutoRecheckSkipped(meta) {
		return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, nil, nil
	}
	switch siteID {
	case site.Bilibili:
		if strings.EqualFold(meta.Kind, "video") {
			enq, pErr := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{
				BVID:  meta.RawID,
				Title: meta.Title,
			}, meta, CacheQueueOriginBackfill, meta.Author.Mid)
			return enq, nil, nil, pErr
		}
		dyn, dErr := b.bili.DynamicDetail(ctx, meta.RawID)
		if dErr != nil {
			isBlockedOrForbidden := bilibili.IsKind(dErr, bilibili.ErrKindForbidden) ||
				site.IsKind(dErr, site.ErrKindForbidden) ||
				site.IsKind(dErr, site.ErrKindBlocked)
			if bilibili.IsKind(dErr, bilibili.ErrKindUnavailable) ||
				site.IsKind(dErr, site.ErrKindUnavailable) ||
				isBlockedOrForbidden {
				b.advanceVersionReleasedSkipAutoRecheck(meta.ItemKey)
				return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil, nil, nil
			}
			return queueEnqueued{}, nil, nil, dErr
		}
		dec := b.inspectBilibiliCachedDynamicDeferred(dyn, meta, CacheQueueOriginBackfill)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, &c, nil
		case inspectEnqueue, inspectProbePaced:
			if dec.enqueue != nil {
				enq, eErr := dec.enqueue(ctx)
				return enq, dec.postInspect, nil, eErr
			}
			dynCopy := dyn
			t, eErr := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
				DynamicID: dynCopy.ID,
				Item:      &dynCopy,
				Source:    "queue",
			})
			if eErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, eErr
			}
			return queueEnqueued{
				taskIDs: []string{t.TaskID},
				itemKey: firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:   trimQueueSummaryTitle(firstNonEmpty(t.Title, dynCopy.Title, meta.Title)),
			}, dec.postInspect, nil, nil
		default:
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: dec.postInspect == nil || dec.postInspectRefreezeOnly}, dec.postInspect, nil, nil
		}

	case site.Douyin:
		detail, dErr := b.douyin.GetWorkDetail(ctx, meta.RawID, douyin.StreamSelectOptions{
			PreferredCodec: b.preferredDouyinCodec(),
		})
		if dErr != nil {
			isBlockedOrForbidden := site.IsKind(dErr, site.ErrKindForbidden) ||
				site.IsKind(dErr, site.ErrKindBlocked)
			if site.IsKind(dErr, site.ErrKindUnavailable) || isBlockedOrForbidden {
				b.advanceVersionReleasedSkipAutoRecheck(meta.ItemKey)
				return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil, nil, nil
			}
			return queueEnqueued{}, nil, nil, dErr
		}
		forUID := itemAuthorUIDString(meta)
		forName := meta.Author.Name
		if meta.Via != nil && meta.Via.UID != "" {
			forUID = meta.Via.UID
			forName = firstNonEmpty(meta.Via.Name, forName)
		}
		dec := b.inspectDouyinCachedWorkDeferred(*detail, meta, CacheQueueOriginBackfill, forUID, forName)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, &c, nil
		case inspectEnqueue, inspectProbePaced:
			var planPtr *download.WorkDownloadPlan
			if built, bErr := b.buildDouyinWorkPlanFromDetail(ctx, detail, b.currentWorkPlanOptions()); bErr == nil {
				planPtr = &built
			}
			t, _, eErr := b.enqueueDouyinWorkWithPlanInfo(ctx, meta.RawID, "queue", forUID, forName, planPtr)
			if eErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, eErr
			}
			return queueEnqueued{
				taskIDs: []string{t.TaskID},
				itemKey: firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:   trimQueueSummaryTitle(firstNonEmpty(t.Title, detail.Title, meta.Title)),
			}, dec.postInspect, nil, nil
		default:
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: dec.postInspect == nil || dec.postInspectRefreezeOnly}, dec.postInspect, nil, nil
		}

	case site.X:
		post, gErr := b.x.GetPost(ctx, meta.RawID)
		if gErr != nil {
			isBlockedOrForbidden := site.IsKind(gErr, site.ErrKindForbidden) ||
				site.IsKind(gErr, site.ErrKindBlocked)
			if site.IsKind(gErr, site.ErrKindUnavailable) || isBlockedOrForbidden {
				b.advanceVersionReleasedSkipAutoRecheck(meta.ItemKey)
				return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil, nil, nil
			}
			return queueEnqueued{}, nil, nil, gErr
		}
		dec := b.inspectXCachedPostDeferred(*post, meta, CacheQueueOriginBackfill)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, &c, nil
		case inspectEnqueue, inspectProbePaced:
			var planPtr *download.WorkDownloadPlan
			if built, bErr := b.buildXWorkPlanFromPost(post); bErr == nil {
				planPtr = &built
			}
			var viaCopy *library.ItemVia
			if meta.Via != nil {
				cp := *meta.Via
				viaCopy = &cp
			}
			t, _, eErr := b.enqueueXPostWithSourceInfo(ctx, meta.RawID, "queue", viaCopy, planPtr)
			if eErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, eErr
			}
			return queueEnqueued{
				taskIDs: []string{t.TaskID},
				itemKey: firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:   trimQueueSummaryTitle(firstNonEmpty(t.Title, post.Text, meta.Title)),
			}, dec.postInspect, nil, nil
		default:
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: dec.postInspect == nil || dec.postInspectRefreezeOnly}, dec.postInspect, nil, nil
		}
	}
	return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, nil, nil
}

// executeMatchedSiteBackfillItem processes one Douyin or X backfill item using
// the payload already returned by Tier C1 subscribed-timeline paging (0 extra
// aweme/detail or TweetDetail calls).
func (b *Backend) executeMatchedSiteBackfillItem(
	ctx context.Context,
	siteID site.ID,
	match siteBackfillMatchedItem,
) (queueEnqueued, func(), *cacheConflictRecord, error) {
	meta := match.meta
	if fresh, ok, err := b.lib.GetItem(meta.ItemKey); err == nil && ok {
		meta = fresh
	}
	if meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta) {
		return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, nil
	}
	switch siteID {
	case site.Douyin:
		if match.douyin == nil {
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, nil
		}
		detail := match.douyin
		forUID := itemAuthorUIDString(meta)
		forName := meta.Author.Name
		if meta.Via != nil && meta.Via.UID != "" {
			forUID = meta.Via.UID
			forName = firstNonEmpty(meta.Via.Name, forName)
		}
		dec := b.inspectDouyinCachedWorkDeferred(*detail, meta, CacheQueueOriginBackfill, forUID, forName)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, &c, nil
		case inspectEnqueue, inspectProbePaced:
			var planPtr *download.WorkDownloadPlan
			if built, bErr := b.buildDouyinWorkPlanFromDetail(ctx, detail, b.currentWorkPlanOptions()); bErr == nil {
				planPtr = &built
			}
			t, reused, eErr := b.enqueueDouyinWorkWithPlanInfo(ctx, meta.RawID, "queue", forUID, forName, planPtr)
			if eErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, eErr
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, detail.Title, meta.Title)),
				reusedListPlan: reused,
			}, dec.postInspect, nil, nil
		default:
			return queueEnqueued{
				itemKey:        meta.ItemKey,
				probedNoTask:   dec.postInspect == nil || dec.postInspectRefreezeOnly,
				reusedListPlan: true,
			}, dec.postInspect, nil, nil
		}

	case site.X:
		if match.xPost == nil {
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, nil
		}
		post := match.xPost
		dec := b.inspectXCachedPostDeferred(*post, meta, CacheQueueOriginBackfill)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, &c, nil
		case inspectEnqueue, inspectProbePaced:
			var planPtr *download.WorkDownloadPlan
			if built, bErr := b.buildXWorkPlanFromPost(post); bErr == nil {
				planPtr = &built
			}
			var viaCopy *library.ItemVia
			if meta.Via != nil {
				cp := *meta.Via
				viaCopy = &cp
			}
			t, reused, eErr := b.enqueueXPostWithSourceInfo(ctx, meta.RawID, "queue", viaCopy, planPtr)
			if eErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, eErr
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, post.Text, meta.Title)),
				reusedListPlan: reused,
			}, dec.postInspect, nil, nil
		default:
			return queueEnqueued{
				itemKey:        meta.ItemKey,
				probedNoTask:   dec.postInspect == nil || dec.postInspectRefreezeOnly,
				reusedListPlan: true,
			}, dec.postInspect, nil, nil
		}
	}
	return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, nil
}
