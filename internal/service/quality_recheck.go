package service

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
)

const (
	// delayedQualityCacheWindow is the publish-to-cache window during which an
	// item may have been cached before the platform finished high-bitrate / 4K /
	// high-resolution transcoding (#297).
	delayedQualityCacheWindow = 72 * time.Hour

	// delayedQualityWaitDefault is the minimum publish age before Douyin, Weibo,
	// X, and Bilibili dynamic items cached within 24h of publish are rechecked
	// once for a higher-quality version (#297).
	delayedQualityWaitDefault = 24 * time.Hour

	// delayedQualityWaitBilibiliVideo aligns with #298: Bilibili delayed 4K and
	// high-bitrate transcoding can lag up to 72h after publish.
	delayedQualityWaitBilibiliVideo = library.BilibiliCeilingMinProbeAge

	// delayedQualityTimelineMaxPages caps how many subscribed creator timeline
	// pages Tier 1 scans for one creator before falling back to per-item detail
	// requests.
	delayedQualityTimelineMaxPages          = 6
	delayedQualityTimelineMaxZeroMatchPages = 2
	delayedQualityTimelineRecentWindow      = 7 * 24 * time.Hour
)

type qualityRecheckMatchedItem struct {
	itemKey string
	meta    library.ItemMetadata
	biliDyn *bilibili.DynamicItem
	douyin  *douyin.WorkDetail
	weibo   *weibo.Post
	xPost   *x.Post
}

func isQualityRecheckOrigin(origin string) bool {
	switch strings.ToLower(strings.TrimSpace(origin)) {
	case CacheQueueOriginDelayedRecheck, CacheQueueOriginStockRecheck:
		return true
	default:
		return false
	}
}

func isQualityRecheckTask(t CacheQueueTask) bool {
	return t.List == CacheQueueListQualityRecheck || t.Kind == CacheQueueKindQualityRecheck
}

func delayedQualityDueAt(meta library.ItemMetadata, pubAt, cachedAt time.Time) time.Time {
	if strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Bilibili)) &&
		strings.EqualFold(strings.TrimSpace(meta.Kind), "video") {
		return pubAt.Add(delayedQualityWaitBilibiliVideo)
	}
	if cachedAt.Sub(pubAt) < delayedQualityWaitDefault {
		return pubAt.Add(delayedQualityWaitDefault)
	}
	return pubAt.Add(delayedQualityCacheWindow)
}

// bilibiliVideoPost72hRecheckSatisfied reports whether a Bilibili video already
// has a post-72h probe or explicit QualityRecheckedAt recorded and no pending
// upgrade, so delayed/stock quality_recheck and Gate B coordinate with 0
// duplicate probes (#297/#298). Legacy RecheckedAt/UpgradeCheckedAt alone are
// intentionally NOT trusted here because pre-#298 0-PlayURL sweeps could stamp
// them while Available.ProbedAt remained < PubTs + 72h.
func bilibiliVideoPost72hRecheckSatisfied(meta library.ItemMetadata) bool {
	if meta.PubTs <= 0 || meta.UpgradeAvailable {
		return false
	}
	if library.BilibiliAllPartsProbedAfterPublishWindow(meta) {
		return true
	}
	cutoff := time.Unix(meta.PubTs, 0).UTC().Add(library.BilibiliCeilingMinProbeAge)
	if qt, err := time.Parse(time.RFC3339, strings.TrimSpace(meta.QualityRecheckedAt)); err == nil && !qt.UTC().Before(cutoff) {
		return true
	}
	return false
}

// itemNeedsBilibiliStockProbedRecheck reports whether a stock Bilibili video
// has passed PubTs + 72h, still has at least one part with missing or pre-72h
// Available.ProbedAt, and has no explicit post-72h QualityRecheckedAt (#298).
// Legacy RecheckedAt/UpgradeCheckedAt alone are intentionally NOT trusted here
// because pre-#298 0-PlayURL >=14d full_cache sweeps could stamp them while
// Available.ProbedAt remained missing or < PubTs + 72h.
func itemNeedsBilibiliStockProbedRecheck(meta library.ItemMetadata, now time.Time) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Bilibili)) ||
		!strings.EqualFold(strings.TrimSpace(meta.Kind), "video") {
		return false
	}
	if meta.Status != "complete" && meta.Status != "partial" {
		return false
	}
	if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsAutoRecheckSkipped(meta) {
		return false
	}
	if len(meta.Parts) == 0 || meta.PubTs <= 0 {
		return false
	}
	cutoff := time.Unix(meta.PubTs, 0).UTC().Add(library.BilibiliCeilingMinProbeAge)
	if now.UTC().Before(cutoff) {
		return false
	}
	if library.BilibiliAllPartsProbedAfterPublishWindow(meta) {
		return false
	}
	if qt, err := time.Parse(time.RFC3339, strings.TrimSpace(meta.QualityRecheckedAt)); err == nil && !qt.UTC().Before(cutoff) {
		return false
	}
	return true
}

func douyinVideoNeedsLegacyOriginalRelease(vi *library.DouyinVideoInfo) bool {
	return vi != nil &&
		strings.EqualFold(strings.TrimSpace(vi.OriginalState), "unavailable") &&
		strings.TrimSpace(vi.OriginalStateReason) == "" &&
		vi.OriginalRetryCount == 0
}

func weiboCheckedSlotNeedsStockRelease(reason, checkedAt string, retryCount int) bool {
	r := strings.ToLower(strings.TrimSpace(reason))
	at := strings.TrimSpace(checkedAt)
	switch r {
	case "":
		return retryCount == 0
	case library.WeiboCheckedReasonFetchFailed:
		return at == "" && retryCount < library.RecheckRetryMaxCount
	default:
		return false
	}
}

// itemNeedsDouyinStockOriginalRecheck reports whether a cached Douyin item has
// a legacy OriginalState=="unavailable" with unknown reason (OriginalStateReason=="")
// eligible for the one-time #299 stock self-heal release.
func itemNeedsDouyinStockOriginalRecheck(meta library.ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Douyin)) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(meta.Kind), "live") {
		return false
	}
	if meta.Status != "complete" && meta.Status != "partial" {
		return false
	}
	if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsAutoRecheckSkipped(meta) {
		return false
	}
	if douyinVideoNeedsLegacyOriginalRelease(meta.DouyinVideo) {
		return true
	}
	for i := range meta.NotePages {
		if douyinVideoNeedsLegacyOriginalRelease(meta.NotePages[i].VideoInfo) {
			return true
		}
	}
	return false
}

// itemNeedsWeiboStockCheckedRecheck reports whether a cached Weibo item has any
// Checked* ceiling lacking reason or timestamp (excluding permanent verified_ceiling)
// eligible for the one-time #299 stock self-heal release.
func itemNeedsWeiboStockCheckedRecheck(meta library.ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Weibo)) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(meta.Kind), "live") {
		return false
	}
	if meta.Status != "complete" && meta.Status != "partial" {
		return false
	}
	if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsAutoRecheckSkipped(meta) {
		return false
	}
	if library.DouyinVideoHasCheckedCeiling(meta.DouyinVideo) &&
		weiboCheckedSlotNeedsStockRelease(meta.DouyinVideo.CheckedReason, meta.DouyinVideo.CheckedAt, meta.DouyinVideo.CheckedRetryCount) {
		return true
	}
	for i := range meta.NotePages {
		pg := meta.NotePages[i]
		if library.NotePageHasCheckedCeiling(pg) &&
			weiboCheckedSlotNeedsStockRelease(pg.CheckedReason, pg.CheckedAt, pg.CheckedRetryCount) {
			return true
		}
		if library.DouyinVideoHasCheckedCeiling(pg.VideoInfo) &&
			weiboCheckedSlotNeedsStockRelease(pg.VideoInfo.CheckedReason, pg.VideoInfo.CheckedAt, pg.VideoInfo.CheckedRetryCount) {
			return true
		}
	}
	return false
}

// itemNeedsDouyinOrWeiboRecheckRetry reports whether meta carries a concrete
// retryable Douyin original failure ("http_403"/"http_404"/"schema") or Weibo
// checked fetch failure ("fetch_failed") whose backoff window has elapsed and
// retry cap has not been reached (#299). Legacy unknown items (reason=="") are
// handled once by startup self-heal rather than the periodic 10-minute loop.
func itemNeedsDouyinOrWeiboRecheckRetry(meta library.ItemMetadata, now time.Time, allowDouyinOriginal bool) bool {
	if strings.EqualFold(strings.TrimSpace(meta.Kind), "live") {
		return false
	}
	if meta.Status != "complete" && meta.Status != "partial" {
		return false
	}
	if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsAutoRecheckSkipped(meta) {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(meta.Site)) {
	case string(site.Douyin):
		if !allowDouyinOriginal {
			return false
		}
		if meta.DouyinVideo != nil &&
			library.IsRetryableDouyinOriginalReason(meta.DouyinVideo.OriginalStateReason) &&
			library.DouyinOriginalShouldRetry(meta.DouyinVideo, now) {
			return true
		}
		for i := range meta.NotePages {
			vi := meta.NotePages[i].VideoInfo
			if vi != nil &&
				library.IsRetryableDouyinOriginalReason(vi.OriginalStateReason) &&
				library.DouyinOriginalShouldRetry(vi, now) {
				return true
			}
		}
		return false

	case string(site.Weibo):
		if library.DouyinVideoHasCheckedCeiling(meta.DouyinVideo) &&
			strings.EqualFold(strings.TrimSpace(meta.DouyinVideo.CheckedReason), library.WeiboCheckedReasonFetchFailed) &&
			library.WeiboCheckedShouldRetry(meta.DouyinVideo.CheckedReason, meta.DouyinVideo.CheckedAt, meta.DouyinVideo.CheckedRetryCount, now) {
			return true
		}
		for i := range meta.NotePages {
			pg := meta.NotePages[i]
			if library.NotePageHasCheckedCeiling(pg) &&
				strings.EqualFold(strings.TrimSpace(pg.CheckedReason), library.WeiboCheckedReasonFetchFailed) &&
				library.WeiboCheckedShouldRetry(pg.CheckedReason, pg.CheckedAt, pg.CheckedRetryCount, now) {
				return true
			}
			if library.DouyinVideoHasCheckedCeiling(pg.VideoInfo) &&
				strings.EqualFold(strings.TrimSpace(pg.VideoInfo.CheckedReason), library.WeiboCheckedReasonFetchFailed) &&
				library.WeiboCheckedShouldRetry(pg.VideoInfo.CheckedReason, pg.VideoInfo.CheckedAt, pg.VideoInfo.CheckedRetryCount, now) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func (b *Backend) allowDouyinOriginalQuality() bool {
	if b == nil {
		return true
	}
	capTier := parseDouyinQualityCap(b.currentWorkPlanOptions().VideoQuality)
	return capTier <= 0 || capTier >= 2160
}

// recordRecheckRetryNoOpOutcome advances due Douyin original or Weibo checked
// retry tracking when a quality_recheck step concludes without a successful
// download write (e.g. remote no longer offers original/higher quality,
// unavailable/forbidden, degraded refusal, or conflict) so items never loop.
// Permanent reasons (preflight_not_better / verified_ceiling) are ONLY written
// after real media probing/decoding in internal/download, never fabricated here.
func (b *Backend) recordRecheckRetryNoOpOutcome(itemKey string, now time.Time) bool {
	itemKey = strings.TrimSpace(itemKey)
	if b == nil || b.lib == nil || itemKey == "" {
		return false
	}
	if b.dl != nil {
		unlock, err := b.dl.LockItem(context.Background(), itemKey)
		if err != nil {
			return false
		}
		defer unlock()
	}
	fresh, ok, err := b.lib.GetItem(itemKey)
	if err != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return false
	}
	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	changed := false

	switch strings.ToLower(strings.TrimSpace(fresh.Site)) {
	case string(site.Douyin):
		if !b.allowDouyinOriginalQuality() {
			return false
		}
		advanceDouyin := func(vi *library.DouyinVideoInfo) {
			if vi == nil || !library.DouyinOriginalShouldRetry(vi, nowUTC) {
				return
			}
			if strings.TrimSpace(vi.OriginalStateReason) == "" {
				vi.OriginalStateReason = library.DouyinOriginalReasonHTTP404
				vi.OriginalStateAt = nowStr
				vi.OriginalRetryCount = 1
			} else {
				vi.OriginalStateAt = nowStr
				vi.OriginalRetryCount++
			}
			changed = true
		}
		advanceDouyin(fresh.DouyinVideo)
		for i := range fresh.NotePages {
			advanceDouyin(fresh.NotePages[i].VideoInfo)
		}

	case string(site.Weibo):
		advanceWeibo := func(reason, checkedAt *string, retryCount *int) {
			if !library.WeiboCheckedShouldRetry(*reason, *checkedAt, *retryCount, nowUTC) {
				return
			}
			*reason = library.WeiboCheckedReasonFetchFailed
			*checkedAt = nowStr
			*retryCount++
			changed = true
		}
		if library.DouyinVideoHasCheckedCeiling(fresh.DouyinVideo) {
			advanceWeibo(&fresh.DouyinVideo.CheckedReason, &fresh.DouyinVideo.CheckedAt, &fresh.DouyinVideo.CheckedRetryCount)
		}
		for i := range fresh.NotePages {
			pg := &fresh.NotePages[i]
			if library.NotePageHasCheckedCeiling(*pg) {
				advanceWeibo(&pg.CheckedReason, &pg.CheckedAt, &pg.CheckedRetryCount)
			}
			if library.DouyinVideoHasCheckedCeiling(pg.VideoInfo) {
				advanceWeibo(&pg.VideoInfo.CheckedReason, &pg.VideoInfo.CheckedAt, &pg.VideoInfo.CheckedRetryCount)
			}
		}
	}

	if !changed {
		return false
	}
	if _, err := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); err != nil {
		return false
	}
	return true
}

func itemHasQualityMedia(meta library.ItemMetadata) bool {
	if strings.EqualFold(strings.TrimSpace(meta.Kind), "video") {
		return true
	}
	if meta.DouyinVideo != nil || len(meta.Parts) > 0 || len(meta.NotePages) > 0 || len(meta.Videos) > 0 || meta.Article != nil {
		return true
	}
	for _, mf := range meta.Media {
		if strings.TrimSpace(mf.Path) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(mf.Role)) {
		case "video", "image", "motion", "cover", "audio":
			return true
		}
	}
	return false
}

func itemQualityRecheckEligibleBase(meta library.ItemMetadata) (pubAt, cachedAt, dueAt time.Time, ok bool) {
	sid := site.ID(strings.ToLower(strings.TrimSpace(meta.Site)))
	if !sid.Valid() {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	if strings.EqualFold(strings.TrimSpace(meta.Kind), "live") {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	if meta.Status != "complete" && meta.Status != "partial" {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsAutoRecheckSkipped(meta) {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	if !itemHasQualityMedia(meta) {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	if meta.PubTs <= 0 || strings.TrimSpace(meta.CachedAt) == "" {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	parsedCached, err := time.Parse(time.RFC3339, strings.TrimSpace(meta.CachedAt))
	if err != nil {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	pubAt = time.Unix(meta.PubTs, 0).UTC()
	cachedAt = parsedCached.UTC()
	if cachedAt.Sub(pubAt) > delayedQualityCacheWindow {
		return time.Time{}, time.Time{}, time.Time{}, false
	}
	dueAt = delayedQualityDueAt(meta, pubAt, cachedAt)
	return pubAt, cachedAt, dueAt, true
}

func itemAlreadyQualityRechecked(meta library.ItemMetadata, pubAt, cachedAt, dueAt time.Time) bool {
	if strings.TrimSpace(meta.QualityRecheckedAt) != "" {
		return true
	}
	// For Bilibili videos, RecheckedAt/UpgradeCheckedAt may have been written by a
	// 0-PlayURL >=14d full_cache sweep while Available.ProbedAt is still < PubTs+72h;
	// only trust post-72h ProbedAt on all parts (or explicit QualityRecheckedAt).
	if strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Bilibili)) &&
		strings.EqualFold(strings.TrimSpace(meta.Kind), "video") {
		return !meta.UpgradeAvailable && meta.PubTs > 0 && library.BilibiliAllPartsProbedAfterPublishWindow(meta)
	}
	if lastChecked := latestCheckedTime(meta.RecheckedAt, meta.UpgradeCheckedAt); !lastChecked.IsZero() {
		if !lastChecked.Before(dueAt) && lastChecked.After(cachedAt) {
			return true
		}
	}
	return false
}

// itemDelayedQualityRecheckDue reports whether meta was cached within 72 hours
// of publish, has passed its delayed quality recheck window at now, and has not
// yet completed a quality recheck (#297).
func itemDelayedQualityRecheckDue(meta library.ItemMetadata, now time.Time) bool {
	pubAt, cachedAt, dueAt, ok := itemQualityRecheckEligibleBase(meta)
	if !ok {
		return false
	}
	if now.UTC().Before(dueAt) {
		return false
	}
	return !itemAlreadyQualityRechecked(meta, pubAt, cachedAt, dueAt)
}

// shouldStampQualityRecheckedAt reports whether a full_cache inspection at now
// satisfies meta's delayed quality recheck window and should stamp
// QualityRecheckedAt so the separate delayed recheck queue will not re-probe it.
func shouldStampQualityRecheckedAt(meta library.ItemMetadata, now time.Time) bool {
	if strings.TrimSpace(meta.QualityRecheckedAt) != "" {
		return false
	}
	_, _, dueAt, ok := itemQualityRecheckEligibleBase(meta)
	if !ok {
		return false
	}
	if now.UTC().Before(dueAt) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Bilibili)) &&
		strings.EqualFold(strings.TrimSpace(meta.Kind), "video") {
		return !meta.UpgradeAvailable && meta.PubTs > 0 && library.BilibiliAllPartsProbedAfterPublishWindow(meta)
	}
	return true
}

func removeQueueKey(keys []string, target string) []string {
	target = strings.TrimSpace(target)
	if len(keys) == 0 || target == "" {
		return keys
	}
	out := keys[:0]
	for _, k := range keys {
		if k == target {
			continue
		}
		out = append(out, k)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (b *Backend) currentQualityRecheckNow() time.Time {
	if b != nil && b.queue != nil && b.queue.clock != nil {
		return b.queue.clock.Now().UTC()
	}
	return time.Now().UTC()
}

// stampQualityRecheckedAt persists QualityRecheckedAt on itemKey's item.json
// without modifying media files or download status. Safe to call after download
// tasks complete; acquires dl.LockItem when available.
func (b *Backend) stampQualityRecheckedAt(itemKey string, now time.Time) bool {
	return b.stampQualityRecheckedAtInternal(itemKey, now, true)
}

func (b *Backend) stampQualityRecheckedAtIfDue(itemKey string, now time.Time) bool {
	return b.stampQualityRecheckedAtInternal(itemKey, now, false)
}

func (b *Backend) stampQualityRecheckedAtInternal(itemKey string, now time.Time, force bool) bool {
	itemKey = strings.TrimSpace(itemKey)
	if b == nil || b.lib == nil || itemKey == "" {
		return false
	}
	if b.dl != nil {
		unlock, err := b.dl.LockItem(context.Background(), itemKey)
		if err != nil {
			return false
		}
		defer unlock()
	}
	fresh, ok, err := b.lib.GetItem(itemKey)
	if err != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return false
	}
	if !force && !shouldStampQualityRecheckedAt(fresh, now) {
		return false
	}
	nowUTC := now.UTC()
	nowStr := nowUTC.Format(time.RFC3339)
	if existing := strings.TrimSpace(fresh.QualityRecheckedAt); existing != "" {
		if prevT, pErr := time.Parse(time.RFC3339, existing); pErr == nil && !nowUTC.After(prevT) {
			return false
		}
	}
	fresh.QualityRecheckedAt = nowStr
	if _, err := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); err != nil {
		return false
	}
	return true
}

// EnqueueQualityRecheckKeys enqueues canonical itemKeys for a one-time lossless
// quality recheck on siteID using the persistent per-site cache queue
// (cache-queue.json v3). Duplicate keys are ignored and merged cleanly into any
// existing unfinished quality_recheck task for siteID.
//
// Designed as the reusable entry point for #297 (delayed + stock quality
// recheck) as well as follow-up stock quality rechecks (#298, #299).
func (b *Backend) EnqueueQualityRecheckKeys(siteID site.ID, itemKeys []string, origin string) (CacheQueueTask, error) {
	if err := b.requireDesktop(); err != nil {
		return CacheQueueTask{}, err
	}
	if b.queue == nil {
		return CacheQueueTask{}, fmt.Errorf("service: cache queue not initialized")
	}
	if !siteID.Valid() {
		return CacheQueueTask{}, &site.Error{Kind: site.ErrKindBadRequest, Message: "不支持的站点"}
	}
	switch strings.ToLower(strings.TrimSpace(origin)) {
	case CacheQueueOriginStockRecheck:
		origin = CacheQueueOriginStockRecheck
	default:
		origin = CacheQueueOriginDelayedRecheck
	}

	prefix := string(siteID) + ":"
	seen := make(map[string]bool, len(itemKeys))
	cleanKeys := make([]string, 0, len(itemKeys))
	for _, raw := range itemKeys {
		canon, ok := library.ValidateCanonicalItemKey(raw)
		if !ok || !strings.HasPrefix(canon, prefix) || seen[canon] {
			continue
		}
		seen[canon] = true
		cleanKeys = append(cleanKeys, canon)
	}
	if len(cleanKeys) == 0 {
		return CacheQueueTask{}, nil
	}

	m := b.queue
	m.mu.Lock()
	nowStr := m.nowRFC3339()

	// Merge into an existing unfinished quality_recheck task for this site.
	for _, e := range m.tasks {
		if !isQualityRecheckRecord(e.rec) || e.rec.Site != string(siteID) || !isUnfinishedQueueStatus(e.rec.Status) {
			continue
		}
		existing := make(map[string]bool, len(e.rec.RecheckItemKeys)+1)
		for _, k := range e.rec.RecheckItemKeys {
			existing[k] = true
		}
		if e.rec.ActiveItemKey != "" {
			existing[e.rec.ActiveItemKey] = true
		}
		var toAppend []string
		for _, k := range cleanKeys {
			if !existing[k] {
				existing[k] = true
				toAppend = append(toAppend, k)
			}
		}
		if len(toAppend) == 0 {
			dto := m.toDTOLocked(e)
			m.mu.Unlock()
			return dto, nil
		}

		prevRec := e.rec
		prevKeys := append([]string(nil), e.rec.RecheckItemKeys...)
		prevSubUIDs := append([]string(nil), e.rec.BackfillSubUIDs...)
		var prevQRState qualityRecheckState
		var qrJob *qualityRecheckJob
		if qr, ok := e.ensureStrategy().(*qualityRecheckJob); ok {
			qrJob = qr
			prevQRState = qr.state
		}

		e.rec.RecheckItemKeys = append(e.rec.RecheckItemKeys, toAppend...)
		e.rec.BackfillTotal += len(toAppend)
		if origin == CacheQueueOriginStockRecheck && e.rec.Origin != CacheQueueOriginStockRecheck {
			e.rec.Origin = CacheQueueOriginStockRecheck
			e.rec.UserName = "存量画质复查"
		}
		if e.rec.BackfillPhase == backfillPhaseFallbackDetail {
			e.rec.BackfillPhase = backfillPhaseSiteStandard
			e.rec.BackfillSubUIDs = nil
			e.rec.BackfillSubIndex = 0
			e.rec.BackfillSubCursor = ""
			if qrJob != nil {
				qrJob.resetSubCounters()
			}
		}
		if e.rec.Status == CacheQueuePaused && e.rec.PauseReason == "setting_disabled" &&
			(origin == CacheQueueOriginStockRecheck || (b.settings != nil && b.GetSettings().DelayedQualityRecheck)) {
			e.rec.Status = CacheQueueQueued
			e.rec.PauseReason = ""
			e.rec.StopReason = ""
			e.rec.NextRunAt = ""
		}
		e.rec.UpdatedAt = nowStr
		if err := m.saveLocked(); err != nil {
			e.rec = prevRec
			e.rec.RecheckItemKeys = prevKeys
			e.rec.BackfillSubUIDs = prevSubUIDs
			if qrJob != nil {
				qrJob.state = prevQRState
			}
			m.mu.Unlock()
			return CacheQueueTask{}, err
		}
		notifyRec := e.rec
		dto := m.toDTOLocked(e)
		m.mu.Unlock()
		m.notifyState(notifyRec)
		m.wakeSite(siteID)
		return dto, nil
	}

	prevTasks := append([]*cacheQueueEntry(nil), m.tasks...)
	taskID := makeCacheQueueID(string(siteID), CacheQueueListQualityRecheck, CacheQueueRecheckUser)
	for i, e := range m.tasks {
		if isQualityRecheckRecord(e.rec) && e.rec.Site == string(siteID) {
			taskID = e.rec.ID
			m.tasks = append(m.tasks[:i], m.tasks[i+1:]...)
			break
		}
	}
	userName := "画质延迟复查"
	if origin == CacheQueueOriginStockRecheck {
		userName = "存量画质复查"
	}
	rec := cacheQueueRecord{
		ID:              taskID,
		Site:            string(siteID),
		User:            CacheQueueRecheckUser,
		UserName:        userName,
		List:            CacheQueueListQualityRecheck,
		Kind:            CacheQueueKindQualityRecheck,
		Origin:          origin,
		RecheckItemKeys: cleanKeys,
		BackfillPhase:   backfillPhaseSiteStandard,
		BackfillTotal:   len(cleanKeys),
		HasMore:         true,
		RestThreshold:   m.pickRestThresholdForSiteLocked(siteID),
		Status:          CacheQueueQueued,
		CreatedAt:       nowStr,
		UpdatedAt:       nowStr,
	}
	entry := &cacheQueueEntry{
		rec: rec,
		rt: cacheQueueRuntime{
			seenKeys: make(map[string]bool),
		},
		strategy: &qualityRecheckJob{},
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

// scheduleDueDelayedQualityRechecks scans local items across all logged-in sites
// (independent of subscription full_cache, covering follow_cache and manual
// caches) and enqueues items whose post-publish delayed quality window has
// elapsed (#297).
func (b *Backend) scheduleDueDelayedQualityRechecks(ctx context.Context, now time.Time) []string {
	if ctx.Err() != nil || b == nil || b.profile == ProfileRemote || b.lib == nil || b.queue == nil {
		return nil
	}
	if b.settings != nil && !b.GetSettings().DelayedQualityRecheck {
		return nil
	}
	if b.requireAnyLogin() != nil {
		return nil
	}
	allowDouyinOriginal := b.allowDouyinOriginalQuality()
	var started []string
	for _, sid := range []site.ID{site.Bilibili, site.Douyin, site.Weibo, site.X} {
		if ctx.Err() != nil {
			break
		}
		if b.requireSiteLogin(sid) != nil {
			continue
		}
		includeRetries := sid == site.Weibo || (sid == site.Douyin && allowDouyinOriginal)
		items, err := b.lib.ListDelayedQualityRecheckCandidatesBySite(library.DelayedQualityRecheckFilter{
			Site:                   string(sid),
			Now:                    now,
			MaxCacheDelay:          delayedQualityCacheWindow,
			MinPublishAge:          delayedQualityWaitDefault,
			IncludeRetryCandidates: includeRetries,
		})
		if err != nil {
			b.logError("DelayedQualityRecheck.ListItems", err)
			continue
		}
		var due []library.ItemMetadata
		for _, meta := range items {
			if itemDelayedQualityRecheckDue(meta, now) || itemNeedsDouyinOrWeiboRecheckRetry(meta, now, allowDouyinOriginal) {
				due = append(due, meta)
			}
		}
		if len(due) == 0 {
			continue
		}
		sort.Slice(due, func(i, j int) bool {
			if due[i].PubTs != due[j].PubTs {
				return due[i].PubTs < due[j].PubTs
			}
			return due[i].ItemKey < due[j].ItemKey
		})
		keys := make([]string, 0, len(due))
		for _, meta := range due {
			keys = append(keys, meta.ItemKey)
		}
		task, eErr := b.EnqueueQualityRecheckKeys(sid, keys, CacheQueueOriginDelayedRecheck)
		if eErr != nil {
			b.logError("DelayedQualityRecheck.Enqueue", eErr)
			continue
		}
		if task.ID != "" {
			started = append(started, task.ID)
		}
	}
	return started
}

func (m *cacheQueueManager) pauseDelayedRechecksForSettingDisabled() {
	if m == nil {
		return
	}
	m.mu.Lock()
	var changed []cacheQueueRecord
	nowStr := m.nowRFC3339()
	for _, e := range m.tasks {
		if !isQualityRecheckRecord(e.rec) || e.rec.Origin != CacheQueueOriginDelayedRecheck {
			continue
		}
		if !isUnfinishedQueueStatus(e.rec.Status) || e.rec.Status == CacheQueuePaused {
			continue
		}
		if e.rt.stepCancel != nil {
			e.rt.stepCancel()
			e.rt.stepCancel = nil
		}
		if len(e.rec.ActiveDownloadIDs) > 0 {
			e.rt.resumePendingDownloads = true
		}
		e.rec.Status = CacheQueuePaused
		e.rec.PauseReason = "setting_disabled"
		e.rec.StopReason = "已在设置中关闭新缓存条目延迟复查画质"
		e.rec.NextRunAt = ""
		e.rec.UpdatedAt = nowStr
		changed = append(changed, e.rec)
	}
	if len(changed) > 0 {
		m.saveLoggedLocked("pause_delayed_recheck_setting_disabled")
	}
	m.mu.Unlock()
	m.notifyStates(changed)
}

func (m *cacheQueueManager) resumeDelayedRechecksForSettingEnabled() {
	if m == nil {
		return
	}
	m.mu.Lock()
	var changed []cacheQueueRecord
	var wakeSites []site.ID
	nowStr := m.nowRFC3339()
	for _, e := range m.tasks {
		if !isQualityRecheckRecord(e.rec) || e.rec.Origin != CacheQueueOriginDelayedRecheck {
			continue
		}
		if e.rec.Status != CacheQueuePaused || e.rec.PauseReason != "setting_disabled" {
			continue
		}
		e.rec.Status = CacheQueueQueued
		e.rec.PauseReason = ""
		e.rec.StopReason = ""
		e.rec.NextRunAt = ""
		e.rec.UpdatedAt = nowStr
		changed = append(changed, e.rec)
		wakeSites = append(wakeSites, site.ID(e.rec.Site))
	}
	if len(changed) > 0 {
		m.saveLoggedLocked("resume_delayed_recheck_setting_enabled")
	}
	m.mu.Unlock()
	m.notifyStates(changed)
	for _, sid := range wakeSites {
		m.wakeSite(sid)
	}
}

// qualityRecheckState holds typed in-memory timeline-batching state for quality_recheck jobs,
// decoupled from the shared cacheQueueRuntime struct.
type qualityRecheckState struct {
	matched        []qualityRecheckMatchedItem
	subTotal       int
	subPages       int
	subZeroPages   int
	pendingCursor  string
	pendingUIDDone bool
}

type qualityRecheckJob struct {
	state qualityRecheckState
}

func (j *qualityRecheckJob) resetSubCounters() {
	j.state.subTotal = 0
	j.state.subPages = 0
	j.state.subZeroPages = 0
}

func (j *qualityRecheckJob) Kind() queueJobKind                         { return queueJobKindQualityRecheck }
func (j *qualityRecheckJob) Priority() queueJobPriority                 { return queuePriorityLow }
func (j *qualityRecheckJob) VisibleWhenLoggedOut(cacheQueueRecord) bool { return false }
func (j *qualityRecheckJob) CompletedStatusText(cacheQueueRecord) string {
	return "已完成画质复查"
}
func (j *qualityRecheckJob) RequiresLogin(cacheQueueRecord) bool { return true }
func (j *qualityRecheckJob) BypassBackoff(cacheQueueRecord) bool { return false }

func (j *qualityRecheckJob) ListLabel(rec cacheQueueRecord) string {
	if rec.Origin == CacheQueueOriginStockRecheck {
		return "存量画质复查"
	}
	return "画质延迟复查"
}

func (j *qualityRecheckJob) StartupPause(b *Backend, rec cacheQueueRecord) (string, string, bool) {
	if rec.Origin == CacheQueueOriginDelayedRecheck && b != nil && b.settings != nil && !b.GetSettings().DelayedQualityRecheck {
		return "setting_disabled", "已在设置中关闭新缓存条目延迟复查画质", true
	}
	return "", "", false
}

func (j *qualityRecheckJob) ErrorPolicy(_ cacheQueueRecord, err error) queueErrorDecision {
	kind := site.KindOf(err)
	if kind == site.ErrKindAuthRequired {
		return queueErrorDecision{
			action:      queueErrorAuthPause,
			errKind:     kind,
			pauseReason: "auth_required",
			stopReason:  "登录已失效，重新登录后自动继续",
		}
	}
	if isBackoffOrQuotaKind(kind) {
		return queueErrorDecision{
			action:  queueErrorBackoff,
			errKind: kind,
		}
	}
	if isBackfillStorageError(err) {
		return queueErrorDecision{
			action:      queueErrorStoragePause,
			errKind:     kind,
			pauseReason: "storage",
			stopReason:  "存储空间不足或写入失败，已暂停画质复查",
			saveOp:      "quality_recheck_storage_pause",
		}
	}
	return queueErrorDecision{
		action:  queueErrorItemSkip,
		errKind: kind,
	}
}

func (j *qualityRecheckJob) OnResumeLocked(rec *cacheQueueRecord) {
	rec.BackfillConsecRiskStops = 0
}

func (j *qualityRecheckJob) OnPhaseBFinished(b *Backend, _ cacheQueueRecord, res queuePhaseBResult) {
	if b == nil || res.itemKey == "" {
		return
	}
	if res.allSucceeded || res.terminalDegradedOrUnavailable || res.silentDismissedAny {
		if res.terminalDegradedOrUnavailable {
			b.recordRecheckRetryNoOpOutcome(res.itemKey, res.now)
		}
		b.stampQualityRecheckedAt(res.itemKey, res.now)
	}
}

func (j *qualityRecheckJob) OnItemFinishedLocked(m *cacheQueueManager, entry *cacheQueueEntry, itemKey string, _ bool) (cacheQueueRecord, bool) {
	if itemKey != "" {
		entry.rec.RecheckItemKeys = removeQueueKey(entry.rec.RecheckItemKeys, itemKey)
	}
	if len(entry.rec.RecheckItemKeys) == 0 && len(j.state.matched) == 0 {
		j.OnCompleteLocked(entry)
		entry.rec.Status = CacheQueueCompleted
		entry.rec.PauseReason = ""
		entry.rec.StopReason = ""
		entry.rec.NextRunAt = ""
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked("quality_recheck_completed")
		return entry.rec, true
	}
	return cacheQueueRecord{}, false
}

func (j *qualityRecheckJob) OnCompleteLocked(entry *cacheQueueEntry) {
	entry.rec.ActiveItemKey = ""
	entry.rec.ActiveTitle = ""
	entry.rec.ActiveDownloadIDs = nil
	entry.rec.ActivePendingPages = nil
	entry.rec.RecheckItemKeys = nil
	entry.rec.HasMore = false
	entry.rec.BackfillPhase = ""
	entry.rec.BackfillSubUIDs = nil
	entry.rec.BackfillSubIndex = 0
	entry.rec.BackfillSubCursor = ""
	entry.rec.BackfillConsecRiskStops = 0
	entry.rt.nextPartEnqueuers = nil
	j.state = qualityRecheckState{}
}

// Step executes one unit of persistent one-time quality recheck work (draining a
// 0-API subscribed timeline match, fetching one subscribed timeline page, or
// rechecking one item by detail API) and returns a declarative stepOutcome.
func (j *qualityRecheckJob) Step(ctx context.Context, env *queueStepEnv) stepOutcome {
	m := env.m
	siteID := env.siteID
	entry := env.entry

	if m.b == nil || m.b.lib == nil || m.b.dl == nil {
		return stepOutcome{kind: stepComplete, saveOp: "quality_recheck_completed"}
	}
	if pauseReason, stopReason, shouldPause := j.StartupPause(m.b, entry.rec); shouldPause {
		return stepOutcome{
			kind:        stepPause,
			pauseReason: pauseReason,
			stopReason:  stopReason,
			clearActive: true,
			saveOp:      "quality_recheck_setting_disabled",
		}
	}
	if !m.hasSiteLogin(siteID) {
		return stepOutcome{
			kind:        stepPause,
			pauseReason: "auth_required",
			stopReason:  "未登录或登录已失效，重新登录后自动继续",
			clearActive: true,
			saveOp:      "quality_recheck_auth_pause",
		}
	}

	// --- Tier 1 drain: process buffered timeline matches with 0 extra detail API calls ---
	if len(j.state.matched) > 0 {
		return j.stepDrainMatchedLocked(ctx, env)
	}

	// --- Load remaining RecheckItemKeys from library (outside m.mu) ---
	pendingKeys := append([]string(nil), entry.rec.RecheckItemKeys...)
	origin := entry.rec.Origin
	var (
		cands    []library.ItemMetadata
		dropKeys []string
		loadErr  error
	)
	aborted := env.runUnlocked(ctx, func() {
		nowForPrune := m.clock.Now().UTC()
		allowDouyinOriginal := m.b.allowDouyinOriginalQuality()
		for _, key := range pendingKeys {
			meta, ok, err := m.b.lib.GetItem(key)
			if err != nil {
				loadErr = err
				break
			}
			if !ok ||
				meta.IsArchivedSnapshot() ||
				meta.IsSyntheticLocal() ||
				library.IsAutoRecheckSkipped(meta) ||
				strings.EqualFold(meta.Kind, "live") ||
				(meta.Status != "complete" && meta.Status != "partial") {
				dropKeys = append(dropKeys, key)
				continue
			}
			if origin == CacheQueueOriginDelayedRecheck &&
				strings.TrimSpace(meta.QualityRecheckedAt) != "" &&
				!itemNeedsDouyinOrWeiboRecheckRetry(meta, nowForPrune, allowDouyinOriginal) {
				dropKeys = append(dropKeys, key)
				continue
			}
			if strings.EqualFold(meta.Site, string(site.Bilibili)) &&
				strings.EqualFold(meta.Kind, "video") &&
				bilibiliVideoPost72hRecheckSatisfied(meta) {
				dropKeys = append(dropKeys, key)
				continue
			}
			cands = append(cands, meta)
		}
	})
	if aborted {
		return stepOutcome{kind: stepAborted}
	}
	if loadErr != nil {
		return stepOutcome{
			kind:        stepPause,
			pauseReason: "storage",
			stopReason:  "读取本地媒体库失败：" + loadErr.Error(),
			saveOp:      "quality_recheck_load_err",
		}
	}
	if len(dropKeys) > 0 {
		for _, k := range dropKeys {
			entry.rec.RecheckItemKeys = removeQueueKey(entry.rec.RecheckItemKeys, k)
			entry.rec.SkippedCount++
			if !slices.Contains(entry.rec.ProcessedKeys, k) {
				entry.rec.ProcessedKeys = append(entry.rec.ProcessedKeys, k)
			}
		}
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked("quality_recheck_prune_skipped")
	}
	if len(cands) == 0 {
		return stepOutcome{kind: stepComplete, saveOp: "quality_recheck_completed"}
	}

	// --- Tier 1: Subscribed creator timeline batching (saves per-item detail calls) ---
	var timelineCands []library.ItemMetadata
	for _, meta := range cands {
		switch siteID {
		case site.Bilibili:
			// Bilibili videos require VideoDetail + PlayURL; only dynamics can batch via UserDynamics.
			if !strings.EqualFold(meta.Kind, "video") {
				timelineCands = append(timelineCands, meta)
			}
		case site.Weibo:
			// Standalone 1034: videos require GetVideo rather than mymblog.
			if !strings.EqualFold(meta.Kind, "video") {
				timelineCands = append(timelineCands, meta)
			}
		case site.Douyin, site.X:
			timelineCands = append(timelineCands, meta)
		}
	}
	if len(timelineCands) > 0 {
		now := m.clock.Now().UTC()
		allSubUIDs, rawSubByUID := m.b.groupSiteBackfillSubscribed(siteID, timelineCands)
		var eligibleSubUIDs []string
		subByUID := make(map[string][]library.ItemMetadata, len(rawSubByUID))
		for _, uid := range allSubUIDs {
			list := rawSubByUID[uid]
			if len(list) >= 2 {
				eligibleSubUIDs = append(eligibleSubUIDs, uid)
				subByUID[uid] = list
				continue
			}
			// For a single item owned by a subscribed creator, only attempt 1 page of
			// timeline batching when the item was published recently (<= 7d); older
			// single stock items jump straight to 1 per-item detail call.
			if len(list) == 1 && list[0].PubTs > 0 {
				pubAt := time.Unix(list[0].PubTs, 0).UTC()
				if !now.Before(pubAt) && now.Sub(pubAt) <= delayedQualityTimelineRecentWindow {
					eligibleSubUIDs = append(eligibleSubUIDs, uid)
					subByUID[uid] = list
				}
			}
		}

		if len(entry.rec.BackfillSubUIDs) == 0 && len(eligibleSubUIDs) > 0 && entry.rec.BackfillPhase != backfillPhaseFallbackDetail {
			entry.rec.BackfillSubUIDs = append([]string(nil), eligibleSubUIDs...)
			entry.rec.BackfillSubIndex = 0
			entry.rec.BackfillSubCursor = ""
			j.resetSubCounters()
		}
		for entry.rec.BackfillSubIndex < len(entry.rec.BackfillSubUIDs) {
			uid := entry.rec.BackfillSubUIDs[entry.rec.BackfillSubIndex]
			if len(subByUID[uid]) > 0 {
				break
			}
			entry.rec.BackfillSubIndex++
			entry.rec.BackfillSubCursor = ""
			j.resetSubCounters()
		}
		if entry.rec.BackfillSubIndex < len(entry.rec.BackfillSubUIDs) {
			uid := entry.rec.BackfillSubUIDs[entry.rec.BackfillSubIndex]
			return j.stepSubscribedTimelineLocked(ctx, env, uid, subByUID[uid])
		}
		if len(entry.rec.BackfillSubUIDs) > 0 {
			entry.rec.BackfillPhase = backfillPhaseFallbackDetail
		}
	}

	// --- Tier 2: Per-item detail fallback across all 4 sites ---
	return j.stepDetailFallbackLocked(ctx, env, origin, cands[0])
}

func (j *qualityRecheckJob) stepDrainMatchedLocked(ctx context.Context, env *queueStepEnv) stepOutcome {
	m := env.m
	siteID := env.siteID
	entry := env.entry

	match := j.state.matched[0]
	j.state.matched = j.state.matched[1:]
	commitCursor := len(j.state.matched) == 0
	origin := entry.rec.Origin
	title := trimQueueSummaryTitle(firstNonEmpty(match.meta.Title, match.meta.Text, match.meta.RawID))
	entry.rec.BackfillPhase = backfillPhaseSubscribedTimeline
	entry.rec.ActiveItemKey = sanitizeItemKey(match.itemKey)
	entry.rec.ActiveTitle = sanitizeQueueText(title)
	entry.rec.UpdatedAt = m.nowRFC3339()

	var (
		enq         queueEnqueued
		postInspect func()
		conflictRec *cacheConflictRecord
		verified    bool
		stepErr     error
	)
	aborted := env.runUnlockedCancellable(ctx, false, nil, func(stepCtx context.Context) {
		enq, postInspect, conflictRec, verified, stepErr = m.b.executeMatchedQualityRecheckItem(stepCtx, siteID, origin, match)
		if postInspect != nil {
			postInspect()
		}
		if stepErr == nil && len(enq.taskIDs) == 0 && verified {
			nowUTC := m.clock.Now().UTC()
			m.b.recordRecheckRetryNoOpOutcome(match.itemKey, nowUTC)
			m.b.stampQualityRecheckedAt(match.itemKey, nowUTC)
		}
	})
	if aborted {
		if stepErr != nil && ctx.Err() == nil {
			j.state.matched = append([]qualityRecheckMatchedItem{match}, j.state.matched...)
		}
		return stepOutcome{kind: stepAborted}
	}

	if commitCursor {
		if j.state.pendingUIDDone {
			entry.rec.BackfillSubIndex++
			entry.rec.BackfillSubCursor = ""
			j.resetSubCounters()
		} else if j.state.pendingCursor != "" {
			entry.rec.BackfillSubCursor = sanitizeQueueCursorForSite(siteID, j.state.pendingCursor)
		}
		j.state.pendingCursor = ""
		j.state.pendingUIDDone = false
	}

	if stepErr != nil {
		policy := j.ErrorPolicy(entry.rec, stepErr)
		switch policy.action {
		case queueErrorAuthPause:
			return stepOutcome{
				kind:          stepPause,
				pauseReason:   policy.pauseReason,
				stopReason:    policy.stopReason,
				siteWidePause: true,
			}
		case queueErrorBackoff:
			return stepOutcome{
				kind:      stepBackoff,
				errKind:   policy.errKind,
				err:       stepErr,
				fromProbe: false,
			}
		case queueErrorStoragePause:
			return stepOutcome{
				kind:        stepPause,
				pauseReason: policy.pauseReason,
				stopReason:  policy.stopReason,
				saveOp:      policy.saveOp,
			}
		}
		matchKey := match.itemKey
		errCopy := stepErr
		return stepOutcome{
			kind:    stepItemDone,
			itemKey: matchKey,
			title:   "",
			cached:  false,
			zeroAPI: true,
			afterUnlock: func() {
				if ctx.Err() == nil && isRemoteDegradedOrUnavailableError(errCopy) {
					nowUTC := m.clock.Now().UTC()
					m.b.recordRecheckRetryNoOpOutcome(matchKey, nowUTC)
					m.b.stampQualityRecheckedAt(matchKey, nowUTC)
				}
			},
		}
	}

	var conflicts []cacheConflictRecord
	if conflictRec != nil {
		if saved := env.recordConflictLocked(*conflictRec); saved != nil {
			conflicts = append(conflicts, *saved)
		}
	}
	if len(enq.taskIDs) > 0 {
		// Keep match.itemKey in RecheckItemKeys until Phase B download finishes!
		return stepOutcome{
			kind:      stepEnqueued,
			enqueued:  enq,
			itemKey:   match.itemKey,
			title:     firstNonEmpty(enq.title, title),
			zeroAPI:   enq.reusedListPlan,
			saveOp:    "quality_recheck_timeline_enqueued",
			conflicts: conflicts,
		}
	}

	// Defense-in-depth: if a Tier 1 timeline payload could not complete a genuine
	// quality check (e.g., abbreviated/degraded/preview payload), keep the key in
	// RecheckItemKeys without stamping QualityRecheckedAt so Tier 2 detail lookup
	// verifies it cleanly.
	if !verified && conflictRec == nil {
		entry.rec.ActiveItemKey = ""
		entry.rec.ActiveTitle = ""
		return stepOutcome{
			kind:   stepContinue,
			saveOp: "quality_recheck_timeline_fallback",
			notify: true,
		}
	}

	return stepOutcome{
		kind:      stepItemDone,
		itemKey:   match.itemKey,
		title:     "",
		cached:    false,
		zeroAPI:   true,
		conflicts: conflicts,
	}
}

func (j *qualityRecheckJob) stepSubscribedTimelineLocked(
	ctx context.Context,
	env *queueStepEnv,
	uid string,
	uidCands []library.ItemMetadata,
) stepOutcome {
	m := env.m
	siteID := env.siteID
	entry := env.entry

	isProbe, blockedOut, blocked := env.acquireProbeOrBackoffLocked()
	if blocked {
		return blockedOut
	}

	cur := entry.rec.BackfillSubCursor
	totalFetched := j.state.subTotal
	maxPagesForUID := delayedQualityTimelineMaxPages
	if len(uidCands) == 1 {
		maxPagesForUID = 1
	}
	pendingForUID := make(map[string]library.ItemMetadata, len(uidCands))
	for _, it := range uidCands {
		if rawID := strings.TrimSpace(it.RawID); rawID != "" {
			pendingForUID[rawID] = it
		}
	}

	entry.rec.BackfillPhase = backfillPhaseSubscribedTimeline
	entry.rec.ActiveItemKey = ""
	entry.rec.ActiveTitle = sanitizeQueueText("按已订阅列表复查画质 · " + uid)
	entry.rec.UpdatedAt = m.nowRFC3339()

	var (
		matched               []qualityRecheckMatchedItem
		nextCur               string
		hasMore               bool
		uncertainEmpty        bool
		fetchedCount          int
		pageMaxNonPinnedPubTs int64
		fetchErr              error
	)
	aborted := env.runUnlockedCancellable(ctx, isProbe, nil, func(stepCtx context.Context) {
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
					// Skip uncacheable / unsupported timeline entries so Tier 2 detail confirms.
					if details[i].Uncacheable || details[i].Kind == douyin.WorkKindUnsupported {
						continue
					}
					cp := cloneDouyinWorkDetail(&details[i])
					matched = append(matched, qualityRecheckMatchedItem{
						itemKey: meta.ItemKey,
						meta:    meta,
						douyin:  &cp,
					})
				}
			}

		case site.Weibo:
			pageNum, sinceID := weibo.ParseCursor(cur)
			pg, err := m.b.weibo.GetUserPosts(stepCtx, weibo.UserPostsRequest{
				UID:     uid,
				Page:    pageNum,
				SinceID: sinceID,
				Feature: weibo.FeatureAll,
				StreamOptions: weibo.StreamSelectOptions{
					PreferredCodec: m.b.preferredWeiboCodec(),
					MaxResolution:  m.b.currentWeiboMaxResolution(),
				},
			})
			fetchErr = err
			if err == nil && pg != nil {
				uncertainEmpty = pg.UncertainEmpty
				if pg.HasMore && !pg.BottomTipsVisible {
					nextCur = weibo.FormatCursor(pg.NextPage, pg.NextSinceID)
					hasMore = nextCur != ""
				}
				fetchedCount = len(pg.Posts)
				for i := range pg.Posts {
					p := pg.Posts[i]
					if !p.IsTop && p.CreatedAt > pageMaxNonPinnedPubTs {
						pageMaxNonPinnedPubTs = p.CreatedAt
					}
					id := strings.TrimSpace(p.Mid)
					meta, ok := pendingForUID[id]
					if !ok {
						continue
					}
					delete(pendingForUID, id)
					// Skip unavailable, abbreviated, or LegacyFallback (direct or retweeted)
					// timeline posts so Tier 2 GetPost resolves full media + /tv/api/component HD streams.
					images, singleVideo := p.EffectiveMedia()
					mediaAbbrev := p.MediaIncomplete || p.OriginIncomplete || (p.Retweeted != nil && p.Retweeted.MediaIncomplete)
					originGone := p.Retweeted != nil && p.Retweeted.Unavailable && meta.Origin != nil && !meta.Origin.Unavailable
					legacyVid := (p.Video != nil && p.Video.LegacyFallback && !p.Video.TVComponentChecked) ||
						(p.Retweeted != nil && p.Retweeted.Video != nil && p.Retweeted.Video.LegacyFallback && !p.Retweeted.Video.TVComponentChecked) ||
						(singleVideo != nil && len(images) == 0 && singleVideo.LegacyFallback && !singleVideo.TVComponentChecked)
					if p.Unavailable || originGone || mediaAbbrev || legacyVid {
						continue
					}
					cp := p
					matched = append(matched, qualityRecheckMatchedItem{
						itemKey: meta.ItemKey,
						meta:    meta,
						weibo:   &cp,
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
					p := pg.Posts[i]
					if xTimelinePostNeedsDetail(&p, meta) {
						continue
					}
					cp := p
					matched = append(matched, qualityRecheckMatchedItem{
						itemKey: meta.ItemKey,
						meta:    meta,
						xPost:   &cp,
					})
				}
			}

		case site.Bilibili:
			mid, parseErr := strconv.ParseInt(strings.TrimSpace(uid), 10, 64)
			if parseErr != nil || mid <= 0 {
				fetchErr = fmt.Errorf("invalid bilibili mid")
			} else {
				res, err := m.b.bili.UserDynamics(stepCtx, mid, cur)
				fetchErr = err
				if err == nil {
					hasMore = res.HasMore && strings.TrimSpace(res.Offset) != ""
					nextCur = strings.TrimSpace(res.Offset)
					fetchedCount = len(res.Items)
					for i := range res.Items {
						d := res.Items[i]
						if !d.Pinned && d.PubTs > pageMaxNonPinnedPubTs {
							pageMaxNonPinnedPubTs = d.PubTs
						}
						id := strings.TrimSpace(d.ID)
						meta, ok := pendingForUID[id]
						if !ok {
							continue
						}
						delete(pendingForUID, id)
						// Skip degraded or missing-origin timeline dynamics so Tier 2 DynamicDetail verifies.
						if d.Degraded || (hasSnapshotMedia(meta, "orig.json") && d.Origin == nil) {
							continue
						}
						cp := d
						matched = append(matched, qualityRecheckMatchedItem{
							itemKey: meta.ItemKey,
							meta:    meta,
							biliDyn: &cp,
						})
					}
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
	})
	if aborted {
		return stepOutcome{kind: stepAborted}
	}

	if fetchErr != nil {
		policy := j.ErrorPolicy(entry.rec, fetchErr)
		switch policy.action {
		case queueErrorAuthPause:
			return stepOutcome{
				kind:          stepPause,
				pauseReason:   policy.pauseReason,
				stopReason:    policy.stopReason,
				siteWidePause: true,
			}
		case queueErrorBackoff:
			return stepOutcome{
				kind:      stepBackoff,
				errKind:   policy.errKind,
				err:       fetchErr,
				fromProbe: isProbe,
			}
		}
		entry.rec.BackfillSubIndex++
		entry.rec.BackfillSubCursor = ""
		j.resetSubCounters()
		return stepOutcome{
			kind:                stepWait,
			useSkippedPageDelay: true,
			waitReason:          "跳过异常博主，等待下一次列表匹配",
		}
	}
	if uncertainEmpty {
		entry.rec.BackfillSubIndex++
		entry.rec.BackfillSubCursor = ""
		j.resetSubCounters()
		return stepOutcome{
			kind:                stepWait,
			useSkippedPageDelay: true,
			waitReason:          "该博主列表暂为空，等待下一次列表匹配",
		}
	}

	j.state.subTotal += fetchedCount
	j.state.subPages++
	if len(matched) > 0 {
		j.state.subZeroPages = 0
	} else {
		j.state.subZeroPages++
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
	hitPageCap := j.state.subPages >= maxPagesForUID ||
		j.state.subZeroPages >= delayedQualityTimelineMaxZeroMatchPages
	cleanNext := sanitizeQueueCursorForSite(siteID, nextCur)
	uidDone := !hasMore || cleanNext == "" || cleanNext == cur || len(pendingForUID) == 0 || olderThanCutoff || hitPageCap

	if len(matched) > 0 {
		j.state.matched = matched
		j.state.pendingCursor = cleanNext
		j.state.pendingUIDDone = uidDone
		return stepOutcome{
			kind:   stepContinue,
			saveOp: "quality_recheck_sub_matched",
			notify: true,
		}
	}

	if uidDone {
		entry.rec.BackfillSubIndex++
		entry.rec.BackfillSubCursor = ""
		j.resetSubCounters()
	} else {
		entry.rec.BackfillSubCursor = cleanNext
	}
	return stepOutcome{
		kind:                stepWait,
		useSkippedPageDelay: true,
		waitReason:          "正在按已订阅博主列表复查画质",
	}
}

func (j *qualityRecheckJob) stepDetailFallbackLocked(
	ctx context.Context,
	env *queueStepEnv,
	origin string,
	item library.ItemMetadata,
) stepOutcome {
	m := env.m
	siteID := env.siteID
	entry := env.entry

	isProbe, blockedOut, blocked := env.acquireProbeOrBackoffLocked()
	if blocked {
		return blockedOut
	}

	title := trimQueueSummaryTitle(firstNonEmpty(item.Title, item.Text, item.RawID))
	entry.rec.BackfillPhase = backfillPhaseFallbackDetail
	entry.rec.ActiveItemKey = sanitizeItemKey(item.ItemKey)
	entry.rec.ActiveTitle = sanitizeQueueText(title)
	entry.rec.UpdatedAt = m.nowRFC3339()

	var (
		enq         queueEnqueued
		postInspect func()
		conflictRec *cacheConflictRecord
		stepErr     error
	)
	aborted := env.runUnlockedCancellable(ctx, isProbe, nil, func(stepCtx context.Context) {
		enq, postInspect, conflictRec, stepErr = m.b.executeOneQualityRecheckItem(stepCtx, siteID, origin, item)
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
		if stepErr == nil && len(enq.taskIDs) == 0 {
			nowUTC := m.clock.Now().UTC()
			m.b.recordRecheckRetryNoOpOutcome(item.ItemKey, nowUTC)
			m.b.stampQualityRecheckedAt(item.ItemKey, nowUTC)
		}
	})
	if aborted {
		return stepOutcome{kind: stepAborted}
	}

	if stepErr != nil {
		policy := j.ErrorPolicy(entry.rec, stepErr)
		switch policy.action {
		case queueErrorAuthPause:
			return stepOutcome{
				kind:          stepPause,
				pauseReason:   policy.pauseReason,
				stopReason:    policy.stopReason,
				siteWidePause: true,
			}
		case queueErrorBackoff:
			return stepOutcome{
				kind:      stepBackoff,
				errKind:   policy.errKind,
				err:       stepErr,
				fromProbe: isProbe,
			}
		case queueErrorStoragePause:
			return stepOutcome{
				kind:        stepPause,
				pauseReason: policy.pauseReason,
				stopReason:  policy.stopReason,
				saveOp:      policy.saveOp,
			}
		}
		itemKey := item.ItemKey
		errCopy := stepErr
		return stepOutcome{
			kind:    stepItemDone,
			itemKey: itemKey,
			title:   "",
			cached:  false,
			zeroAPI: false,
			afterUnlock: func() {
				if ctx.Err() == nil && isRemoteDegradedOrUnavailableError(errCopy) {
					nowUTC := m.clock.Now().UTC()
					m.b.recordRecheckRetryNoOpOutcome(itemKey, nowUTC)
					m.b.stampQualityRecheckedAt(itemKey, nowUTC)
				}
			},
		}
	}

	var conflicts []cacheConflictRecord
	if conflictRec != nil {
		if saved := env.recordConflictLocked(*conflictRec); saved != nil {
			conflicts = append(conflicts, *saved)
		}
	}
	if len(enq.taskIDs) > 0 {
		// Keep item.ItemKey in RecheckItemKeys until Phase B download finishes!
		return stepOutcome{
			kind:      stepEnqueued,
			enqueued:  enq,
			itemKey:   item.ItemKey,
			title:     firstNonEmpty(enq.title, title),
			zeroAPI:   false,
			saveOp:    "quality_recheck_enqueued",
			conflicts: conflicts,
		}
	}

	return stepOutcome{
		kind:      stepItemDone,
		itemKey:   item.ItemKey,
		title:     "",
		cached:    false,
		zeroAPI:   false,
		conflicts: conflicts,
	}
}

func (b *Backend) executeMatchedQualityRecheckItem(
	ctx context.Context,
	siteID site.ID,
	origin string,
	match qualityRecheckMatchedItem,
) (queueEnqueued, func(), *cacheConflictRecord, bool, error) {
	meta := match.meta
	if fresh, ok, err := b.lib.GetItem(meta.ItemKey); err == nil && ok {
		meta = fresh
	}
	if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || library.IsAutoRecheckSkipped(meta) {
		return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, true, nil
	}
	switch siteID {
	case site.Bilibili:
		if match.biliDyn == nil {
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, false, nil
		}
		dyn := *match.biliDyn
		dec := b.inspectBilibiliCachedDynamicDeferred(dyn, meta, origin)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, &c, true, nil
		case inspectEnqueue, inspectProbePaced:
			if dec.enqueue != nil {
				enq, eErr := dec.enqueue(ctx)
				enq.reusedListPlan = true
				return enq, dec.postInspect, nil, true, eErr
			}
			dynCopy := dyn
			t, eErr := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
				DynamicID: dynCopy.ID,
				Item:      &dynCopy,
				Source:    "queue",
			})
			if eErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, true, eErr
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, dynCopy.Title, meta.Title)),
				reusedListPlan: true,
			}, dec.postInspect, nil, true, nil
		default:
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, nil, dec.qualityChecked, nil
		}

	case site.Douyin:
		if match.douyin == nil {
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, false, nil
		}
		detail := match.douyin
		forUID := itemAuthorUIDString(meta)
		forName := meta.Author.Name
		if meta.Via != nil && meta.Via.UID != "" {
			forUID = meta.Via.UID
			forName = firstNonEmpty(meta.Via.Name, forName)
		}
		dec := b.inspectDouyinCachedWorkDeferred(*detail, meta, origin, forUID, forName)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, &c, true, nil
		case inspectEnqueue, inspectProbePaced:
			var planPtr *download.WorkDownloadPlan
			if built, bErr := b.buildDouyinWorkPlanFromDetail(ctx, detail, b.currentWorkPlanOptions()); bErr == nil {
				planPtr = &built
			}
			t, reused, eErr := b.enqueueDouyinWorkWithPlanInfo(ctx, meta.RawID, "queue", forUID, forName, planPtr)
			if eErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, true, eErr
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, detail.Title, meta.Title)),
				reusedListPlan: reused,
			}, dec.postInspect, nil, true, nil
		default:
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, nil, dec.qualityChecked, nil
		}

	case site.Weibo:
		if match.weibo == nil {
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, false, nil
		}
		post := match.weibo
		dec := b.inspectWeiboCachedPostDeferred(*post, meta, origin)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, &c, true, nil
		case inspectEnqueue, inspectProbePaced:
			built, bErr := b.buildWeiboWorkPlanFromPost(post)
			if bErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, true, bErr
			}
			var viaCopy *library.ItemVia
			if meta.Via != nil {
				cp := *meta.Via
				viaCopy = &cp
			}
			t, reused, eErr := b.enqueueWeiboPostWithSourceInfo(ctx, meta.RawID, "queue", viaCopy, &built)
			if eErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, true, eErr
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, post.Text, meta.Title)),
				reusedListPlan: reused,
			}, dec.postInspect, nil, true, nil
		default:
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, nil, dec.qualityChecked, nil
		}

	case site.X:
		if match.xPost == nil {
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, false, nil
		}
		post := match.xPost
		dec := b.inspectXCachedPostDeferred(*post, meta, origin)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, &c, true, nil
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
				return queueEnqueued{}, dec.postInspect, nil, true, eErr
			}
			return queueEnqueued{
				taskIDs:        []string{t.TaskID},
				itemKey:        firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:          trimQueueSummaryTitle(firstNonEmpty(t.Title, post.Text, meta.Title)),
				reusedListPlan: reused,
			}, dec.postInspect, nil, true, nil
		default:
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, dec.postInspect, nil, dec.qualityChecked, nil
		}
	}
	return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, reusedListPlan: true}, nil, nil, false, nil
}

func (b *Backend) executeOneQualityRecheckItem(
	ctx context.Context,
	siteID site.ID,
	origin string,
	meta library.ItemMetadata,
) (queueEnqueued, func(), *cacheConflictRecord, error) {
	if fresh, ok, err := b.lib.GetItem(meta.ItemKey); err == nil && ok {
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
			}, meta, origin, meta.Author.Mid)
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
				return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil, nil, nil
			}
			return queueEnqueued{}, nil, nil, dErr
		}
		dec := b.inspectBilibiliCachedDynamicDeferred(dyn, meta, origin)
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
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, nil, nil
		}

	case site.Douyin:
		detail, dErr := b.douyin.GetWorkDetail(ctx, meta.RawID, douyin.StreamSelectOptions{
			PreferredCodec: b.preferredDouyinCodec(),
		})
		if dErr != nil {
			isBlockedOrForbidden := site.IsKind(dErr, site.ErrKindForbidden) ||
				site.IsKind(dErr, site.ErrKindBlocked)
			if site.IsKind(dErr, site.ErrKindUnavailable) || isBlockedOrForbidden {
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
		dec := b.inspectDouyinCachedWorkDeferred(*detail, meta, origin, forUID, forName)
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
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, nil, nil
		}

	case site.Weibo:
		postOpt := weibo.PostOptions{
			StreamOptions: weibo.StreamSelectOptions{
				PreferredCodec: b.preferredWeiboCodec(),
				MaxResolution:  b.currentWeiboMaxResolution(),
			},
		}
		if strings.EqualFold(meta.Kind, "video") {
			oid := meta.RawID
			if strings.HasPrefix(oid, "1034_") {
				oid = "1034:" + strings.TrimPrefix(oid, "1034_")
			}
			vr, vErr := b.weibo.GetVideo(ctx, oid, postOpt)
			if vErr != nil {
				isBlockedOrForbidden := site.IsKind(vErr, site.ErrKindForbidden) ||
					site.IsKind(vErr, site.ErrKindBlocked)
				if site.IsKind(vErr, site.ErrKindUnavailable) || isBlockedOrForbidden {
					return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil, nil, nil
				}
				return queueEnqueued{}, nil, nil, vErr
			}
			if vr == nil || (vr.HostPost != nil && vr.HostPost.Unavailable) {
				return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, nil, nil
			}
			var viaCopy *library.ItemVia
			if meta.Via != nil {
				cp := *meta.Via
				viaCopy = &cp
			}
			if vr.HostPost != nil && vr.Video == nil {
				dec := b.inspectWeiboCachedPostDeferred(*vr.HostPost, meta, origin)
				switch dec.action {
				case inspectConflict:
					c := dec.conflict
					return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, &c, nil
				case inspectEnqueue, inspectProbePaced:
					built, bErr := b.buildWeiboWorkPlanFromPost(vr.HostPost)
					if bErr != nil {
						return queueEnqueued{}, dec.postInspect, nil, bErr
					}
					t, eErr := b.dl.EnqueueWeiboWork(ctx, download.WeiboWorkEnqueueRequest{
						TargetID: oid,
						Kind:     "video",
						Source:   "queue",
						Via:      viaCopy,
						Plan:     &built,
					})
					if eErr != nil {
						return queueEnqueued{}, dec.postInspect, nil, eErr
					}
					if b.events != nil {
						b.events.PublishSite(EventTaskUpdated, string(site.Weibo), "enqueued:"+t.TargetID)
					}
					return queueEnqueued{
						taskIDs: []string{t.TaskID},
						itemKey: firstNonEmpty(t.ItemKey, meta.ItemKey),
						title:   trimQueueSummaryTitle(firstNonEmpty(t.Title, vr.Title, meta.Title)),
					}, dec.postInspect, nil, nil
				default:
					return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, nil, nil
				}
			}
			if vr.Video == nil || vr.Video.Selected == nil || strings.TrimSpace(vr.Video.Selected.URL) == "" {
				return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, nil, nil
			}
			if (vr.Video.AudioOnly || vr.Video.Selected.AudioOnly) &&
				meta.Music != nil && strings.TrimSpace(meta.Music.File) != "" &&
				meta.Status == "complete" && len(meta.Missing) == 0 {
				return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, nil, nil
			}
			if meta.DouyinVideo != nil {
				localOID := metaVideoMediaID(meta)
				remoteOID := library.SanitizeMediaToken(firstNonEmpty(vr.Video.ObjectID, vr.ObjectID))
				var remoteAssets []string
				if remoteOID != "" {
					remoteAssets = []string{remoteOID}
				}
				fp := download.WorkConflictFingerprint("weibo", "video", oid, remoteAssets, 0, 0, vr.Video.DurationSec, vr.Title)
				if localOID != "" && library.MediaIDsConflict("weibo", localOID, remoteOID) {
					c := cacheConflictRecord{
						ItemKey:           meta.ItemKey,
						Site:              "weibo",
						Kind:              meta.Kind,
						TargetID:          oid,
						AuthorUID:         firstNonEmpty(vr.AuthorUID, itemAuthorUIDString(meta)),
						AuthorName:        firstNonEmpty(vr.AuthorName, meta.Author.Name),
						Title:             firstNonEmpty(vr.Title, meta.Title, oid),
						Origin:            firstNonEmpty(origin, "cache_queue"),
						ReasonKind:        ConflictReasonMedia,
						LocalSummary:      summarizeLocalItem(meta),
						RemoteSummary:     "源站微博视频对象已替换",
						RemoteFingerprint: fp,
						Via:               viaCopy,
					}
					return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, &c, nil
				}
				var localVideoBytes int64
				for _, mf := range meta.Media {
					if strings.EqualFold(mf.Path, "video.mp4") && mf.Bytes > 0 {
						localVideoBytes = mf.Bytes
						break
					}
				}
				durCorroborated := download.DurationCorroboratedByManifest(
					float64(meta.Duration),
					float64(vr.Video.DurationSec),
					localVideoBytes,
					vr.Video.Selected.Size,
					vr.Video.Selected.Bitrate,
				)
				if meta.Duration > 0 && vr.Video.DurationSec > 0 && durationDiffExceeds(meta.Duration, vr.Video.DurationSec) && !durCorroborated {
					c := cacheConflictRecord{
						ItemKey:           meta.ItemKey,
						Site:              "weibo",
						Kind:              meta.Kind,
						TargetID:          oid,
						AuthorUID:         firstNonEmpty(vr.AuthorUID, itemAuthorUIDString(meta)),
						AuthorName:        firstNonEmpty(vr.AuthorName, meta.Author.Name),
						Title:             firstNonEmpty(vr.Title, meta.Title, oid),
						Origin:            firstNonEmpty(origin, "cache_queue"),
						ReasonKind:        ConflictReasonMedia,
						LocalSummary:      summarizeLocalItem(meta),
						RemoteSummary:     fmt.Sprintf("源站微博视频时长变更为 %d 秒", vr.Video.DurationSec),
						RemoteFingerprint: fp,
						Via:               viaCopy,
					}
					return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, &c, nil
				}
				upgraded, downgraded := compareWeiboVideoQualityInDirAt(meta.ItemDir, meta.DouyinVideo, vr.Video.Selected, b.currentQualityRecheckNow())
				if downgraded || !upgraded {
					return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, nil, nil
				}
			}
			built, bErr := b.buildWeiboWorkPlanFromStandaloneVideo(vr)
			if bErr != nil {
				return queueEnqueued{}, nil, nil, bErr
			}
			t, eErr := b.dl.EnqueueWeiboWork(ctx, download.WeiboWorkEnqueueRequest{
				TargetID: oid,
				Kind:     "video",
				Source:   "queue",
				Via:      viaCopy,
				Plan:     &built,
			})
			if eErr != nil {
				return queueEnqueued{}, nil, nil, eErr
			}
			if b.events != nil {
				b.events.PublishSite(EventTaskUpdated, string(site.Weibo), "enqueued:"+t.TargetID)
			}
			return queueEnqueued{
				taskIDs: []string{t.TaskID},
				itemKey: firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:   trimQueueSummaryTitle(firstNonEmpty(t.Title, vr.Title, meta.Title)),
			}, nil, nil, nil
		}

		post, gErr := b.weibo.GetPost(ctx, meta.RawID, postOpt)
		if gErr != nil {
			isBlockedOrForbidden := site.IsKind(gErr, site.ErrKindForbidden) ||
				site.IsKind(gErr, site.ErrKindBlocked)
			if site.IsKind(gErr, site.ErrKindUnavailable) || isBlockedOrForbidden {
				return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil, nil, nil
			}
			return queueEnqueued{}, nil, nil, gErr
		}
		if post == nil || post.Unavailable {
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, nil, nil
		}
		dec := b.inspectWeiboCachedPostDeferred(*post, meta, origin)
		switch dec.action {
		case inspectConflict:
			c := dec.conflict
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, &c, nil
		case inspectEnqueue, inspectProbePaced:
			built, bErr := b.buildWeiboWorkPlanFromPost(post)
			if bErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, bErr
			}
			_, _, stopErr := b.attachWeiboEditHistoryBestEffort(ctx, post, &built)
			if stopErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, stopErr
			}
			var viaCopy *library.ItemVia
			if meta.Via != nil {
				cp := *meta.Via
				viaCopy = &cp
			}
			t, _, eErr := b.enqueueWeiboPostWithSourceInfo(ctx, meta.RawID, "queue", viaCopy, &built)
			if eErr != nil {
				return queueEnqueued{}, dec.postInspect, nil, eErr
			}
			return queueEnqueued{
				taskIDs: []string{t.TaskID},
				itemKey: firstNonEmpty(t.ItemKey, meta.ItemKey),
				title:   trimQueueSummaryTitle(firstNonEmpty(t.Title, post.Text, meta.Title)),
			}, dec.postInspect, nil, nil
		default:
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, nil, nil
		}

	case site.X:
		post, gErr := b.x.GetPost(ctx, meta.RawID)
		if gErr != nil {
			isBlockedOrForbidden := site.IsKind(gErr, site.ErrKindForbidden) ||
				site.IsKind(gErr, site.ErrKindBlocked)
			if site.IsKind(gErr, site.ErrKindUnavailable) || isBlockedOrForbidden {
				return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true, probeRejected: isBlockedOrForbidden}, nil, nil, nil
			}
			return queueEnqueued{}, nil, nil, gErr
		}
		dec := b.inspectXCachedPostDeferred(*post, meta, origin)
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
			return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, dec.postInspect, nil, nil
		}
	}
	return queueEnqueued{itemKey: meta.ItemKey, probedNoTask: true}, nil, nil, nil
}

// xTimelinePostNeedsDetail reports whether a timeline payload cannot stand in
// for the item's own TweetDetail read, so Tier 2 GetPost verifies it instead:
// preview, unavailable or incomplete payloads, a quote named without its body,
// and an item whose stored quote names no post (#412), which only GetPost can
// read by the ID in its links.
func xTimelinePostNeedsDetail(p *x.Post, meta library.ItemMetadata) bool {
	return p.Unavailable || p.IsPreviewDisplay ||
		(p.OriginUnavailable && meta.Origin != nil && !meta.Origin.Unavailable) ||
		(p.IsQuote && p.Quoted == nil && !p.OriginUnavailable && meta.Origin != nil) ||
		p.HasUnresolvedQuote() ||
		itemHasUnidentifiedXQuote(meta)
}
