package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
)

// defaultStockMetadataHealPasses returns fresh per-run instances of all
// registered Phase 2A offline stock metadata self-heal passes in deterministic
// execution order. Adding a new one-time offline metadata repair or recheck
// seeding pass only requires implementing stockMetadataHealPass here and
// appending a constructor to this slice; the background runner automatically
// handles gating, single-pass scanning, LockItem serialization, single disk
// read/save coalescing, and cancel-safe marker persistence.
func defaultStockMetadataHealPasses() []stockMetadataHealPass {
	return []stockMetadataHealPass{
		&weiboTextRepairPass{},
		&mediaIDOfflineBackfillPass{},
		&biliVideoTextHistoryBackfillPass{},
		&stockQualityRecheckSeedPass{},
		&stockBiliProbedRecheckSeedPass{},
		&stockDyWbRetryRecheckSeedPass{},
		&weiboBlockedCardCoverHealPass{},
		&douyinStory25BackfillPass{},
		&weiboVideoValidationBackfillPass{},
		&stockXUnidentifiedQuoteRecheckSeedPass{},
		&mp4ElstDurationBackfillPass{},
		&videoQualityMetadataBackfillPass{},
	}
}

// enqueueSortedStockRecheckCandidates sorts collected stock recheck candidates
// per site by (PubTs ASC, ItemKey ASC) and enqueues them into the shared
// quality_recheck queue with Origin=stock_recheck.
func enqueueSortedStockRecheckCandidates(
	b *Backend,
	marker string,
	sites []site.ID,
	candsBySite map[site.ID][]library.ItemMetadata,
) (seededBySite map[site.ID]int, enqueueFailed bool) {
	seededBySite = make(map[site.ID]int, len(sites))
	for _, sid := range sites {
		list := candsBySite[sid]
		if len(list) == 0 {
			continue
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].PubTs != list[j].PubTs {
				return list[i].PubTs < list[j].PubTs
			}
			return list[i].ItemKey < list[j].ItemKey
		})
		keys := make([]string, 0, len(list))
		for _, it := range list {
			keys = append(keys, it.ItemKey)
		}
		if _, eErr := b.EnqueueQualityRecheckKeys(sid, keys, CacheQueueOriginStockRecheck); eErr != nil {
			enqueueFailed = true
			b.logError("self-heal "+marker, eErr)
			continue
		}
		seededBySite[sid] += len(keys)
	}
	return seededBySite, enqueueFailed
}

func buildSelfHealSummaryOutcome(
	marker string,
	markDone bool,
	counts map[string]int,
	baseSummary string,
	saveFailed int,
) stockMetadataHealOutcome {
	summary := fmt.Sprintf("self-heal %s summary: %s", marker, baseSummary)
	warn := false
	if saveFailed > 0 {
		counts["saveFailed"] = saveFailed
		summary += fmt.Sprintf(" saveFailed=%d", saveFailed)
		warn = true
	}
	return stockMetadataHealOutcome{
		MarkerStats: counts,
		MarkDone:    markDone,
		SummaryLog:  summary,
		Warn:        warn,
	}
}

// 1. One-time stock offline media-ID backfill for Douyin/Weibo/X (#295):
// derive missing MediaID/AssetIDs from legacy Media[].Source with zero network
// requests and never deleting files; mark un-derivable items
// NeedsMediaIDBackfill=true so automatic paths protect local files until the
// next recheck fills IDs. Once the scan finishes, pending media conflicts that
// were raised only because media IDs were missing, and that the current
// manifests now fully explain, are dismissed.
type mediaIDOfflineBackfillPass struct {
	backfilled   int
	needsRecheck int
	saveFailed   int
}

func (p *mediaIDOfflineBackfillPass) Marker() string {
	return selfHealMarkerMediaIDOfflineBackfillV2
}

func (p *mediaIDOfflineBackfillPass) Enabled(*Backend) bool {
	return true
}

func (p *mediaIDOfflineBackfillPass) Prepare(context.Context, *Backend) error {
	return nil
}

func (p *mediaIDOfflineBackfillPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	return itemEligibleForMediaIDBackfill(meta)
}

func (p *mediaIDOfflineBackfillPass) Apply(
	_ context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	itemCtx stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	derivedChanged, complete := library.DeriveMissingMediaIDsWithSources(meta, itemCtx.RawMediaSources)
	changed := false
	itemBackfilled := 0
	itemNeedsRecheck := 0
	if complete {
		if meta.NeedsMediaIDBackfill {
			meta.NeedsMediaIDBackfill = false
			derivedChanged = true
		}
		if derivedChanged {
			meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
				At:     itemCtx.NowRFC3339,
				Action: "backfilled_media_id",
				Reason: "启动自愈已离线推导并补齐媒体标识",
			})
			itemBackfilled = 1
			changed = true
		}
	} else {
		if derivedChanged {
			meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
				At:     itemCtx.NowRFC3339,
				Action: "backfilled_media_id",
				Reason: "启动自愈已离线推导部分媒体标识，其余待重检补齐",
			})
			itemBackfilled = 1
			changed = true
		}
		if !meta.NeedsMediaIDBackfill {
			meta.NeedsMediaIDBackfill = true
			changed = true
		}
		itemNeedsRecheck = 1
	}
	return stockMetadataHealApplyResult{
		Changed: changed,
		OnCommitted: func(context.Context, *Backend, library.ItemMetadata) {
			p.backfilled += itemBackfilled
			p.needsRecheck += itemNeedsRecheck
		},
		OnSaveFailed: func(context.Context, *Backend) {
			p.saveFailed++
		},
	}
}

func (p *mediaIDOfflineBackfillPass) Finalize(_ context.Context, b *Backend) stockMetadataHealOutcome {
	resolved := b.dismissMediaConflictsExplainedByLocalIDs()
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		true,
		map[string]int{"backfilled": p.backfilled, "needsRecheck": p.needsRecheck, "conflictsResolved": resolved},
		fmt.Sprintf("backfilled=%d needsRecheck=%d conflictsResolved=%d", p.backfilled, p.needsRecheck, resolved),
		p.saveFailed,
	)
}

func itemEligibleForMediaIDBackfill(meta library.ItemMetadata) bool {
	if !library.IsMediaIDProtectedSite(meta.Site) ||
		isLiveSelfHealItem(meta) ||
		meta.IsArchivedSnapshot() ||
		meta.IsSyntheticLocal() {
		return false
	}
	return meta.NeedsMediaIDBackfill ||
		(meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "") ||
		len(meta.NotePages) > 0 ||
		library.ItemHasMissingMediaIDs(meta)
}

// 2. One-time stock offline Bilibili video text-history backfill (#294):
// recover authentic historical titles/descriptions from library.db feed_items
// and history.json without network requests or deleting any files.
type biliVideoTextHistoryBackfillPass struct {
	feedTexts     map[string]library.FeedTextSnapshot
	historyTitles map[string]string
	backfilled    int
	fromFeed      int
	fromHistory   int
	saveFailed    int
}

func (p *biliVideoTextHistoryBackfillPass) Marker() string {
	return selfHealMarkerBiliVideoTextHistoryBackfillV1
}

func (p *biliVideoTextHistoryBackfillPass) Enabled(b *Backend) bool {
	return !b.lib.AllowMovedFiles()
}

func (p *biliVideoTextHistoryBackfillPass) Prepare(_ context.Context, b *Backend) error {
	if snaps, fErr := b.lib.FeedTextSnapshotsBySiteKind("bilibili", "video"); fErr == nil {
		p.feedTexts = snaps
	}
	if b.history != nil {
		histEntries := b.history.List()
		p.historyTitles = make(map[string]string)
		for _, he := range histEntries {
			heSite := strings.ToLower(strings.TrimSpace(he.Site))
			if heSite != "" && heSite != "bilibili" {
				continue
			}
			if !strings.EqualFold(strings.TrimSpace(he.Kind), "video") {
				continue
			}
			rawID := library.NormalizeRawID("video", he.ID)
			if rawID == "" {
				continue
			}
			title := strings.TrimSpace(he.Title)
			if title == "" {
				continue
			}
			canonKey := library.CanonicalItemKey("bilibili", "video", rawID)
			if _, exists := p.historyTitles[canonKey]; !exists {
				p.historyTitles[canonKey] = title
			}
		}
	}
	return nil
}

func (p *biliVideoTextHistoryBackfillPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	return itemEligibleForBiliTextHistoryBackfill(meta, p.feedTexts, p.historyTitles)
}

func (p *biliVideoTextHistoryBackfillPass) Apply(
	_ context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	itemCtx stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	itemFromFeed := 0
	itemFromHistory := 0
	backfilledThisItem := false
	if snap, ok := p.feedTexts[meta.ItemKey]; ok {
		if library.AppendBackfilledTextRevision(meta, snap.Title, snap.Summary, "self_heal_feed", itemCtx.Now) {
			itemFromFeed = 1
			backfilledThisItem = true
		}
	}
	if histTitle, ok := p.historyTitles[meta.ItemKey]; ok {
		if library.AppendBackfilledTextRevision(meta, histTitle, "", "self_heal_history", itemCtx.Now) {
			itemFromHistory = 1
			backfilledThisItem = true
		}
	}
	if !backfilledThisItem {
		return stockMetadataHealApplyResult{}
	}
	meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
		At:     itemCtx.NowRFC3339,
		Action: "backfilled_text_history",
		Reason: "启动自愈已从本机记录回填历史标题或简介",
	})
	return stockMetadataHealApplyResult{
		Changed: true,
		OnCommitted: func(context.Context, *Backend, library.ItemMetadata) {
			p.backfilled++
			p.fromFeed += itemFromFeed
			p.fromHistory += itemFromHistory
		},
		OnSaveFailed: func(context.Context, *Backend) {
			p.saveFailed++
		},
	}
}

func (p *biliVideoTextHistoryBackfillPass) Finalize(context.Context, *Backend) stockMetadataHealOutcome {
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		true,
		map[string]int{"backfilled": p.backfilled, "fromFeed": p.fromFeed, "fromHistory": p.fromHistory},
		fmt.Sprintf("backfilled=%d fromFeed=%d fromHistory=%d", p.backfilled, p.fromFeed, p.fromHistory),
		p.saveFailed,
	)
}

func itemEligibleForBiliTextHistoryBackfill(
	meta library.ItemMetadata,
	biliFeedTexts map[string]library.FeedTextSnapshot,
	biliHistoryTitles map[string]string,
) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), "bilibili") ||
		meta.Kind != "video" ||
		meta.IsArchivedSnapshot() ||
		meta.IsSyntheticLocal() {
		return false
	}
	_, hasFeed := biliFeedTexts[meta.ItemKey]
	_, hasHist := biliHistoryTitles[meta.ItemKey]
	return hasFeed || hasHist
}

// 3. One-time stock delayed quality recheck seeding (#297): offline scan of
// items cached within 72h of publish and never quality-rechecked (zero network
// requests, never mutates or deletes media files).
type stockQualityRecheckSeedPass struct {
	cands map[site.ID][]library.ItemMetadata
}

func (p *stockQualityRecheckSeedPass) Marker() string {
	return selfHealMarkerStockQualityRecheckSeedV1
}

func (p *stockQualityRecheckSeedPass) Enabled(b *Backend) bool {
	return b.profile != ProfileRemote &&
		!b.lib.AllowMovedFiles() &&
		b.queue != nil &&
		(b.settings == nil || b.GetSettings().DelayedQualityRecheck)
}

func (p *stockQualityRecheckSeedPass) Prepare(context.Context, *Backend) error {
	p.cands = make(map[site.ID][]library.ItemMetadata, 4)
	return nil
}

func (p *stockQualityRecheckSeedPass) Eligible(meta library.ItemMetadata, now time.Time) bool {
	return itemDelayedQualityRecheckDue(meta, now)
}

func (p *stockQualityRecheckSeedPass) Apply(
	_ context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	_ stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	sid := site.ID(strings.ToLower(strings.TrimSpace(meta.Site)))
	if !sid.Valid() {
		return stockMetadataHealApplyResult{}
	}
	return stockMetadataHealApplyResult{
		OnCommitted: func(_ context.Context, _ *Backend, saved library.ItemMetadata) {
			p.cands[sid] = append(p.cands[sid], saved)
		},
	}
}

func (p *stockQualityRecheckSeedPass) Finalize(_ context.Context, b *Backend) stockMetadataHealOutcome {
	seeded, enqueueFailed := enqueueSortedStockRecheckCandidates(
		b,
		p.Marker(),
		[]site.ID{site.Bilibili, site.Douyin, site.Weibo, site.X},
		p.cands,
	)
	bili, dy, wb, xCount := seeded[site.Bilibili], seeded[site.Douyin], seeded[site.Weibo], seeded[site.X]
	total := bili + dy + wb + xCount
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		!enqueueFailed,
		map[string]int{"total": total, "bilibili": bili, "douyin": dy, "weibo": wb, "x": xCount},
		fmt.Sprintf("total=%d bilibili=%d douyin=%d weibo=%d x=%d", total, bili, dy, wb, xCount),
		0,
	)
}

// 4. One-time stock Bilibili pre-72h ProbedAt recheck seeding (#298): offline
// scan of Bilibili videos past PubTs + 72h whose Available.ProbedAt is missing
// or < PubTs + 72h with no explicit post-72h QualityRecheckedAt. Releases stale
// Gate C cooldown once and enqueues into the shared quality_recheck queue.
type stockBiliProbedRecheckSeedPass struct {
	cands         []library.ItemMetadata
	releasedGateC int
	saveFailed    int
}

func (p *stockBiliProbedRecheckSeedPass) Marker() string {
	return selfHealMarkerStockBiliProbedRecheckSeedV1
}

func (p *stockBiliProbedRecheckSeedPass) Enabled(b *Backend) bool {
	return b.profile != ProfileRemote && !b.lib.AllowMovedFiles() && b.queue != nil
}

func (p *stockBiliProbedRecheckSeedPass) Prepare(context.Context, *Backend) error {
	return nil
}

func (p *stockBiliProbedRecheckSeedPass) Eligible(meta library.ItemMetadata, now time.Time) bool {
	return itemNeedsBilibiliStockProbedRecheck(meta, now)
}

func (p *stockBiliProbedRecheckSeedPass) Apply(
	_ context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	_ stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	released := clearStaleBilibiliRecheckCooldown(meta)
	return stockMetadataHealApplyResult{
		Changed: released,
		OnCommitted: func(_ context.Context, _ *Backend, saved library.ItemMetadata) {
			if released {
				p.releasedGateC++
			}
			p.cands = append(p.cands, saved)
		},
		OnSaveFailed: func(context.Context, *Backend) {
			p.saveFailed++
		},
	}
}

func (p *stockBiliProbedRecheckSeedPass) Finalize(_ context.Context, b *Backend) stockMetadataHealOutcome {
	seeded, enqueueFailed := enqueueSortedStockRecheckCandidates(
		b,
		p.Marker(),
		[]site.ID{site.Bilibili},
		map[site.ID][]library.ItemMetadata{site.Bilibili: p.cands},
	)
	total := seeded[site.Bilibili]
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		!enqueueFailed,
		map[string]int{"total": total, "releasedGateC": p.releasedGateC},
		fmt.Sprintf("total=%d releasedGateC=%d", total, p.releasedGateC),
		p.saveFailed,
	)
}

func clearStaleBilibiliRecheckCooldown(meta *library.ItemMetadata) bool {
	if meta == nil {
		return false
	}
	changed := false
	if strings.TrimSpace(meta.RecheckedAt) != "" {
		meta.RecheckedAt = ""
		changed = true
	}
	if strings.TrimSpace(meta.UpgradeCheckedAt) != "" {
		meta.UpgradeCheckedAt = ""
		changed = true
	}
	if meta.RecheckedStandardVersion > 0 {
		meta.RecheckedStandardVersion = 0
		changed = true
	}
	return changed
}

// 5. One-time stock Douyin OriginalState / Weibo Checked* legacy release (#299):
// offline read-only scan of items whose failure reason is unknown (""),
// releasing them once into #297's shared quality_recheck queue (0 disk writes
// to item.json, 0 network requests, never deletes user files).
type stockDyWbRetryRecheckSeedPass struct {
	cands map[site.ID][]library.ItemMetadata
}

func (p *stockDyWbRetryRecheckSeedPass) Marker() string {
	return selfHealMarkerStockDyWbRetryRecheckSeedV1
}

func (p *stockDyWbRetryRecheckSeedPass) Enabled(b *Backend) bool {
	return b.profile != ProfileRemote && !b.lib.AllowMovedFiles() && b.queue != nil
}

func (p *stockDyWbRetryRecheckSeedPass) Prepare(context.Context, *Backend) error {
	p.cands = make(map[site.ID][]library.ItemMetadata, 2)
	return nil
}

func (p *stockDyWbRetryRecheckSeedPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	return itemNeedsDouyinStockOriginalRecheck(meta) || itemNeedsWeiboStockCheckedRecheck(meta)
}

func (p *stockDyWbRetryRecheckSeedPass) Apply(
	_ context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	_ stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	var sid site.ID
	if itemNeedsDouyinStockOriginalRecheck(*meta) {
		sid = site.Douyin
	} else if itemNeedsWeiboStockCheckedRecheck(*meta) {
		sid = site.Weibo
	} else {
		return stockMetadataHealApplyResult{}
	}
	return stockMetadataHealApplyResult{
		OnCommitted: func(_ context.Context, _ *Backend, saved library.ItemMetadata) {
			p.cands[sid] = append(p.cands[sid], saved)
		},
	}
}

func (p *stockDyWbRetryRecheckSeedPass) Finalize(_ context.Context, b *Backend) stockMetadataHealOutcome {
	seeded, enqueueFailed := enqueueSortedStockRecheckCandidates(
		b,
		p.Marker(),
		[]site.ID{site.Douyin, site.Weibo},
		p.cands,
	)
	dy, wb := seeded[site.Douyin], seeded[site.Weibo]
	total := dy + wb
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		!enqueueFailed,
		map[string]int{"total": total, "douyin": dy, "weibo": wb},
		fmt.Sprintf("total=%d douyin=%d weibo=%d", total, dy, wb),
		0,
	)
}

// 6. One-time stock Weibo blocked card cover self-heal (#348): offline
// metadata-only repair of card-only Weibo posts left partial solely by an
// off-allowlist card cover blocked error (0 network requests, 0 hashing).
const weiboBlockedCoverMissingReason = "封面保存失败 (blocked)"

type weiboBlockedCardCoverHealPass struct {
	partialTasksByKey map[string][]download.Task
	healedItems       int
	healedTasks       int
	saveFailed        int
}

func (p *weiboBlockedCardCoverHealPass) Marker() string {
	return selfHealMarkerWeiboBlockedCardCoverV1
}

func (p *weiboBlockedCardCoverHealPass) Enabled(b *Backend) bool {
	return !b.lib.AllowMovedFiles()
}

func (p *weiboBlockedCardCoverHealPass) Prepare(_ context.Context, b *Backend) error {
	if b.dl == nil {
		return nil
	}
	partialTasks, tErr := b.dl.ListPartialTasksBySite(site.Weibo)
	if tErr != nil {
		b.writeLogLine("WARN", "self-heal weibo_blocked_card_cover_v1 skipped: unable to query partial tasks")
		return tErr
	}
	if len(partialTasks) > 0 {
		p.partialTasksByKey = make(map[string][]download.Task, len(partialTasks))
		for _, pt := range partialTasks {
			if key := partialTaskCanonicalItemKey(pt); key != "" {
				p.partialTasksByKey[key] = append(p.partialTasksByKey[key], pt)
			}
		}
	}
	return nil
}

func (p *weiboBlockedCardCoverHealPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	return itemEligibleForWeiboBlockedCardCoverHeal(meta, p.partialTasksByKey)
}

func (p *weiboBlockedCardCoverHealPass) Apply(
	_ context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	itemCtx stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	meta.Missing = nil
	meta.Status = "complete"
	if meta.CacheStandardVersion < library.WeiboCacheStandardVersion {
		meta.CacheStandardVersion = library.WeiboCacheStandardVersion
	}
	meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
		At:     itemCtx.NowRFC3339,
		Action: "healed_blocked_card_cover",
		Path:   "cover",
		Reason: "启动自愈已跳过非白名单微博卡片封面并恢复为已完成",
	})
	return stockMetadataHealApplyResult{
		Changed: true,
		OnCommitted: func(_ context.Context, b *Backend, saved library.ItemMetadata) {
			p.healedItems++
			if b.dl == nil {
				return
			}
			for _, pt := range p.partialTasksByKey[strings.ToLower(strings.TrimSpace(saved.ItemKey))] {
				resolved, rErr := b.dl.ResolveHealedPartialTask(pt.TaskID, true)
				if rErr != nil {
					p.saveFailed++
					b.writeLogLine("WARN", "self-heal weibo_blocked_card_cover_v1 resolve partial task failed")
					continue
				}
				if resolved {
					p.healedTasks++
				}
			}
		},
		OnSaveFailed: func(context.Context, *Backend) {
			p.saveFailed++
		},
	}
}

func (p *weiboBlockedCardCoverHealPass) Finalize(context.Context, *Backend) stockMetadataHealOutcome {
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		true,
		map[string]int{"healedItems": p.healedItems, "healedTasks": p.healedTasks},
		fmt.Sprintf("healedItems=%d healedTasks=%d", p.healedItems, p.healedTasks),
		p.saveFailed,
	)
}

func partialTaskCanonicalItemKey(t download.Task) string {
	if k := strings.TrimSpace(t.ItemKey); k != "" {
		return strings.ToLower(k)
	}
	if strings.TrimSpace(t.Site) != "" && strings.TrimSpace(t.Kind) != "" && strings.TrimSpace(t.TargetID) != "" {
		return strings.ToLower(library.CanonicalItemKey(t.Site, t.Kind, t.TargetID))
	}
	return ""
}

func itemHasWeiboBlockedCardCoverOnly(meta library.ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Weibo)) ||
		meta.Status != "partial" ||
		isLiveSelfHealItem(meta) ||
		meta.IsArchivedSnapshot() ||
		meta.IsSyntheticLocal() {
		return false
	}
	if len(meta.Media) > 0 || len(meta.NotePages) > 0 || meta.DouyinVideo != nil || len(meta.Parts) > 0 {
		return false
	}
	hasCard := meta.Card != nil || (meta.Origin != nil && meta.Origin.Card != nil)
	if !hasCard {
		return false
	}
	if len(meta.Missing) != 1 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(meta.Missing[0].Item), "cover") &&
		strings.TrimSpace(meta.Missing[0].Reason) == weiboBlockedCoverMissingReason
}

func itemEligibleForWeiboBlockedCardCoverHeal(meta library.ItemMetadata, partialTasksByKey map[string][]download.Task) bool {
	if !itemHasWeiboBlockedCardCoverOnly(meta) {
		return false
	}
	tasks := partialTasksByKey[strings.ToLower(strings.TrimSpace(meta.ItemKey))]
	if len(tasks) == 0 {
		return true
	}
	transport := site.WeiboMediaTransport("", false)
	for _, t := range tasks {
		coverURL := strings.TrimSpace(t.CoverURL)
		if coverURL == "" {
			continue
		}
		err := transport.ValidateURL(coverURL)
		if err == nil || !site.IsKind(err, site.ErrKindBlocked) {
			return false
		}
	}
	return true
}

// 7. One-time stock Douyin Story25 (story_25_filter) backfill seeding (#392):
// strictly offline Phase 2A pass that recovers Douyin Story25 works previously
// blocked by Web story_25_filter without flooding Douyin quota:
//   - seeds partial Douyin library items affected by story_25_filter into the
//     shared rate-limited quality_recheck queue (Origin=stock_recheck),
//   - requeues bounded failed uncached Douyin download_tasks recorded with
//     story_25_filter under source="auto" (respecting automatic budget/backoff),
//   - resets terminal "unavailable" auto_task_id markers on eligible Douyin
//     subscription update_item rows so the regular rate-limited auto-cache loop
//     retries them cleanly.
//
// Strictly respects SkipAutoRecheck and updates.db cache_exclusions.
const douyinStory25MaxTaskRequeues = 20

type douyinStory25BackfillPass struct {
	affectedTasks    []download.Task
	affectedTargetID map[string]bool
	excludedKeys     map[string]bool
	cachedTargets    map[string]bool
	recheckCands     []library.ItemMetadata
	requeuedTasks    int
	resetUpdates     int
	actionFailed     int
}

func (p *douyinStory25BackfillPass) Marker() string {
	return selfHealMarkerDouyinStory25BackfillV1
}

func (p *douyinStory25BackfillPass) Enabled(b *Backend) bool {
	return b.profile != ProfileRemote && !b.lib.AllowMovedFiles() && b.queue != nil
}

func (p *douyinStory25BackfillPass) Prepare(_ context.Context, b *Backend) error {
	p.affectedTargetID = make(map[string]bool)
	p.excludedKeys = make(map[string]bool)
	p.cachedTargets = make(map[string]bool)

	if b.dl == nil {
		return nil
	}
	tasks, err := b.dl.ListFailedOrPartialTasksBySite(site.Douyin)
	if err != nil {
		b.writeLogLine("WARN", "self-heal douyin_story25_backfill_v1 skipped: unable to query failed/partial tasks")
		return err
	}

	var candidateKeys []string
	for _, t := range tasks {
		if !isDouyinStory25AffectedTask(t) {
			continue
		}
		targetID := strings.TrimSpace(t.TargetID)
		p.affectedTasks = append(p.affectedTasks, t)
		p.affectedTargetID[targetID] = true
		for _, k := range douyinCanonicalCandidateKeys(targetID, t.ItemKey) {
			candidateKeys = append(candidateKeys, k)
		}
	}
	if b.subs != nil && len(candidateKeys) > 0 {
		excl, exErr := b.subs.ListCacheExcludedKeys(candidateKeys)
		if exErr != nil {
			b.writeLogLine("WARN", "self-heal douyin_story25_backfill_v1 skipped: unable to query cache exclusions")
			return exErr
		}
		for k, ok := range excl {
			if ok {
				p.excludedKeys[strings.ToLower(strings.TrimSpace(k))] = true
			}
		}
	}
	return nil
}

func (p *douyinStory25BackfillPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Douyin)) ||
		isLiveSelfHealItem(meta) ||
		meta.IsArchivedSnapshot() ||
		meta.IsSyntheticLocal() {
		return false
	}
	rawID := strings.TrimSpace(meta.RawID)
	if rawID != "" && p.affectedTargetID[rawID] {
		return true
	}
	return meta.Status == "partial" && itemHasDouyinStory25Missing(meta)
}

func (p *douyinStory25BackfillPass) Apply(
	_ context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	_ stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	if meta == nil {
		return stockMetadataHealApplyResult{}
	}
	rawID := strings.TrimSpace(meta.RawID)
	return stockMetadataHealApplyResult{
		Changed: false,
		OnCommitted: func(_ context.Context, _ *Backend, saved library.ItemMetadata) {
			if rawID != "" {
				p.cachedTargets[rawID] = true
			}
			if saved.Status != "partial" || library.IsAutoRecheckSkipped(saved) {
				return
			}
			if !itemHasDouyinStory25Missing(saved) && (rawID == "" || !p.affectedTargetID[rawID]) {
				return
			}
			p.recheckCands = append(p.recheckCands, saved)
		},
	}
}

func (p *douyinStory25BackfillPass) Finalize(ctx context.Context, b *Backend) stockMetadataHealOutcome {
	if ctx.Err() != nil {
		return stockMetadataHealOutcome{MarkDone: false}
	}

	// Filter partial library recheck candidates against cache_exclusions
	// (including douyin:video/douyin:dynamic aliases).
	var recheckCands []library.ItemMetadata
	if len(p.recheckCands) > 0 {
		keys := make([]string, 0, len(p.recheckCands)*2)
		for _, it := range p.recheckCands {
			keys = append(keys, douyinCanonicalCandidateKeys(it.RawID, it.ItemKey)...)
		}
		exclQueryOK := true
		if b.subs != nil && len(keys) > 0 {
			m, exErr := b.subs.ListCacheExcludedKeys(keys)
			if exErr != nil {
				exclQueryOK = false
				p.actionFailed++
				b.writeLogLine("WARN", "self-heal douyin_story25_backfill_v1 cache exclusions lookup failed")
			} else {
				for k, ok := range m {
					if ok {
						p.excludedKeys[strings.ToLower(strings.TrimSpace(k))] = true
					}
				}
			}
		}
		if exclQueryOK {
			for _, it := range p.recheckCands {
				if p.isExcludedDouyinTarget(it.RawID, it.ItemKey) {
					continue
				}
				recheckCands = append(recheckCands, it)
			}
		}
	}

	seeded, enqueueFailed := enqueueSortedStockRecheckCandidates(
		b,
		p.Marker(),
		[]site.ID{site.Douyin},
		map[site.ID][]library.ItemMetadata{site.Douyin: recheckCands},
	)
	recheckSeeded := seeded[site.Douyin]

	// Requeue uncached failed download_tasks recorded with story_25_filter.
	requeuedTargets := make(map[string]bool)
	if b.dl != nil && len(p.affectedTasks) > 0 {
		ordered := append([]download.Task(nil), p.affectedTasks...)
		sort.SliceStable(ordered, func(i, j int) bool {
			if ordered[i].CreatedAt != ordered[j].CreatedAt {
				return ordered[i].CreatedAt < ordered[j].CreatedAt
			}
			return ordered[i].TaskID < ordered[j].TaskID
		})
		for _, t := range ordered {
			if ctx.Err() != nil {
				return stockMetadataHealOutcome{MarkDone: false}
			}
			if p.requeuedTasks >= douyinStory25MaxTaskRequeues {
				break
			}
			targetID := strings.TrimSpace(t.TargetID)
			if targetID == "" || requeuedTargets[targetID] || p.cachedTargets[targetID] {
				continue
			}
			if p.isExcludedDouyinTarget(targetID, t.ItemKey) {
				continue
			}
			// Guard against items added to library_items (complete or SkipAutoRecheck)
			// that were not eligible during the Phase 2A partial scan.
			if b.hasCachedDouyinWork(targetID) {
				p.cachedTargets[targetID] = true
				continue
			}
			ok, rErr := b.dl.RequeueSelfHealTask(t.TaskID)
			if rErr != nil {
				p.actionFailed++
				b.writeLogLine("WARN", "self-heal douyin_story25_backfill_v1 requeue failed task error")
				continue
			}
			if ok {
				p.requeuedTasks++
				requeuedTargets[targetID] = true
			}
		}
	}

	// Reset terminal "unavailable" Douyin subscription auto-cache rows so the
	// regular rate-limited auto-cache loop retries Story25 works cleanly.
	if b.subs != nil {
		if ctx.Err() != nil {
			return stockMetadataHealOutcome{MarkDone: false}
		}
		n, uErr := b.subs.ResetUnavailableSiteUpdateItems(site.Douyin, requeuedTargets)
		if uErr != nil {
			p.actionFailed++
			b.writeLogLine("WARN", "self-heal douyin_story25_backfill_v1 reset unavailable updates error")
		} else {
			p.resetUpdates = n
		}
	}

	markDone := !enqueueFailed && p.actionFailed == 0
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		markDone,
		map[string]int{
			"recheckSeeded": recheckSeeded,
			"requeuedTasks": p.requeuedTasks,
			"resetUpdates":  p.resetUpdates,
		},
		fmt.Sprintf("recheckSeeded=%d requeuedTasks=%d resetUpdates=%d", recheckSeeded, p.requeuedTasks, p.resetUpdates),
		p.actionFailed,
	)
}

func (p *douyinStory25BackfillPass) isExcludedDouyinTarget(targetID, itemKey string) bool {
	for _, k := range douyinCanonicalCandidateKeys(targetID, itemKey) {
		if p.excludedKeys[strings.ToLower(k)] {
			return true
		}
	}
	return false
}

func (b *Backend) hasCachedDouyinWork(awemeID string) bool {
	if b == nil || b.lib == nil {
		return false
	}
	id := strings.TrimSpace(awemeID)
	if id == "" {
		return false
	}
	for _, key := range []string{
		library.CanonicalItemKey(string(site.Douyin), "video", id),
		library.CanonicalItemKey(string(site.Douyin), "dynamic", id),
	} {
		if _, ok, err := b.lib.GetItemMetaOnly(key); err == nil && ok {
			return true
		}
	}
	return false
}

func douyinCanonicalCandidateKeys(targetID, itemKey string) []string {
	var out []string
	seen := make(map[string]bool, 3)
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		lk := strings.ToLower(k)
		if !seen[lk] {
			seen[lk] = true
			out = append(out, k)
		}
	}
	add(itemKey)
	id := strings.TrimSpace(targetID)
	if id != "" {
		add(library.CanonicalItemKey(string(site.Douyin), "video", id))
		add(library.CanonicalItemKey(string(site.Douyin), "dynamic", id))
	}
	return out
}

func isStory25ErrorText(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "story_25_filter") || strings.Contains(lower, "story_25")
}

func isDouyinStory25AffectedTask(t download.Task) bool {
	if !strings.EqualFold(strings.TrimSpace(t.Site), string(site.Douyin)) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(t.Kind), "live") {
		return false
	}
	if t.Status != "failed" && t.Status != "partial" {
		return false
	}
	if download.IsDegradedTask(t) || download.IsConflictTask(t) {
		return false
	}
	if strings.TrimSpace(t.TargetID) == "" {
		return false
	}
	return isStory25ErrorText(t.ErrorMessage)
}

func itemHasDouyinStory25Missing(meta library.ItemMetadata) bool {
	for _, m := range meta.Missing {
		if isStory25ErrorText(m.Reason) {
			return true
		}
	}
	return false
}

// 8. One-time stock Weibo video validation, audio-only 1034:, and legacy
// off-allowlist external video embed recovery pass (#399):
// strictly offline Phase 2A pass (zero schema bumps, zero network calls) that:
//   - seeds partial Weibo items affected by stale MP4 duration mismatch,
//     audio-only missing video track, or off-allowlist legacy video hosts into
//     the shared rate-limited quality_recheck queue (Origin=stock_recheck),
//   - requeues bounded uncached failed Weibo download_tasks matching those same
//     conditions under source="auto" (respecting automatic quota and backoff).
//
// Strictly respects SkipAutoRecheck and updates.db cache_exclusions.
const weiboVideoValidationMaxTaskRequeues = 20

type weiboVideoValidationBackfillPass struct {
	affectedTasks    []download.Task
	affectedTargetID map[string]bool
	affectedItemKeys map[string]bool
	excludedKeys     map[string]bool
	cachedTargets    map[string]bool
	recheckCands     []library.ItemMetadata
	requeuedTasks    int
	actionFailed     int
}

func (p *weiboVideoValidationBackfillPass) Marker() string {
	return selfHealMarkerWeiboVideoValidationBackfillV1
}

func (p *weiboVideoValidationBackfillPass) Enabled(b *Backend) bool {
	return b.profile != ProfileRemote && !b.lib.AllowMovedFiles() && b.queue != nil
}

func (p *weiboVideoValidationBackfillPass) Prepare(_ context.Context, b *Backend) error {
	p.affectedTargetID = make(map[string]bool)
	p.affectedItemKeys = make(map[string]bool)
	p.excludedKeys = make(map[string]bool)
	p.cachedTargets = make(map[string]bool)

	if b.dl == nil {
		return nil
	}
	tasks, err := b.dl.ListFailedOrPartialTasksBySite(site.Weibo)
	if err != nil {
		b.writeLogLine("WARN", "self-heal weibo_video_validation_backfill_v1 skipped: unable to query failed/partial tasks")
		return err
	}

	var candidateKeys []string
	for _, t := range tasks {
		if !isWeiboVideoValidationAffectedTask(t) {
			continue
		}
		targetID := strings.TrimSpace(t.TargetID)
		p.affectedTasks = append(p.affectedTasks, t)
		if targetID != "" {
			p.affectedTargetID[targetID] = true
			p.affectedTargetID[strings.ReplaceAll(targetID, ":", "_")] = true
		}
		if key := partialTaskCanonicalItemKey(t); key != "" {
			p.affectedItemKeys[key] = true
		}
		candidateKeys = append(candidateKeys, weiboCanonicalCandidateKeys(targetID, t.ItemKey)...)
	}
	if b.subs != nil && len(candidateKeys) > 0 {
		excl, exErr := b.subs.ListCacheExcludedKeys(candidateKeys)
		if exErr != nil {
			b.writeLogLine("WARN", "self-heal weibo_video_validation_backfill_v1 skipped: unable to query cache exclusions")
			return exErr
		}
		for k, ok := range excl {
			if ok {
				p.excludedKeys[strings.ToLower(strings.TrimSpace(k))] = true
			}
		}
	}
	return nil
}

func (p *weiboVideoValidationBackfillPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.Weibo)) ||
		isLiveSelfHealItem(meta) ||
		meta.IsArchivedSnapshot() ||
		meta.IsSyntheticLocal() {
		return false
	}
	rawID := strings.TrimSpace(meta.RawID)
	if rawID != "" && p.affectedTargetID[rawID] {
		return true
	}
	if k := strings.ToLower(strings.TrimSpace(meta.ItemKey)); k != "" && p.affectedItemKeys[k] {
		return true
	}
	return meta.Status == "partial" && itemHasWeiboVideoValidationMissing(meta)
}

func (p *weiboVideoValidationBackfillPass) Apply(
	_ context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	_ stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	if meta == nil {
		return stockMetadataHealApplyResult{}
	}
	rawID := strings.TrimSpace(meta.RawID)
	return stockMetadataHealApplyResult{
		Changed: false,
		OnCommitted: func(_ context.Context, _ *Backend, saved library.ItemMetadata) {
			if rawID != "" {
				p.cachedTargets[rawID] = true
			}
			if saved.Status != "partial" || library.IsAutoRecheckSkipped(saved) {
				return
			}
			keyLower := strings.ToLower(strings.TrimSpace(saved.ItemKey))
			if !itemHasWeiboVideoValidationMissing(saved) &&
				(rawID == "" || !p.affectedTargetID[rawID]) &&
				(keyLower == "" || !p.affectedItemKeys[keyLower]) {
				return
			}
			p.recheckCands = append(p.recheckCands, saved)
		},
	}
}

func (p *weiboVideoValidationBackfillPass) Finalize(ctx context.Context, b *Backend) stockMetadataHealOutcome {
	if ctx.Err() != nil {
		return stockMetadataHealOutcome{MarkDone: false}
	}

	var recheckCands []library.ItemMetadata
	if len(p.recheckCands) > 0 {
		keys := make([]string, 0, len(p.recheckCands)*3)
		for _, it := range p.recheckCands {
			keys = append(keys, weiboCanonicalCandidateKeys(it.RawID, it.ItemKey)...)
		}
		exclQueryOK := true
		if b.subs != nil && len(keys) > 0 {
			m, exErr := b.subs.ListCacheExcludedKeys(keys)
			if exErr != nil {
				exclQueryOK = false
				p.actionFailed++
				b.writeLogLine("WARN", "self-heal weibo_video_validation_backfill_v1 cache exclusions lookup failed")
			} else {
				for k, ok := range m {
					if ok {
						p.excludedKeys[strings.ToLower(strings.TrimSpace(k))] = true
					}
				}
			}
		}
		if exclQueryOK {
			for _, it := range p.recheckCands {
				if p.isExcludedWeiboTarget(it.RawID, it.ItemKey) {
					continue
				}
				recheckCands = append(recheckCands, it)
			}
		}
	}

	seeded, enqueueFailed := enqueueSortedStockRecheckCandidates(
		b,
		p.Marker(),
		[]site.ID{site.Weibo},
		map[site.ID][]library.ItemMetadata{site.Weibo: recheckCands},
	)
	recheckSeeded := seeded[site.Weibo]

	requeuedTargets := make(map[string]bool)
	if b.dl != nil && len(p.affectedTasks) > 0 {
		ordered := append([]download.Task(nil), p.affectedTasks...)
		sort.SliceStable(ordered, func(i, j int) bool {
			if ordered[i].CreatedAt != ordered[j].CreatedAt {
				return ordered[i].CreatedAt < ordered[j].CreatedAt
			}
			return ordered[i].TaskID < ordered[j].TaskID
		})
		for _, t := range ordered {
			if ctx.Err() != nil {
				return stockMetadataHealOutcome{MarkDone: false}
			}
			if p.requeuedTasks >= weiboVideoValidationMaxTaskRequeues {
				break
			}
			targetID := strings.TrimSpace(t.TargetID)
			normTarget := strings.ReplaceAll(targetID, ":", "_")
			if targetID == "" || requeuedTargets[normTarget] || p.cachedTargets[targetID] || p.cachedTargets[normTarget] {
				continue
			}
			if p.isExcludedWeiboTarget(targetID, t.ItemKey) {
				continue
			}
			if b.hasCachedWeiboWork(targetID, t.ItemKey) {
				p.cachedTargets[targetID] = true
				p.cachedTargets[normTarget] = true
				continue
			}
			ok, rErr := b.dl.RequeueSelfHealTask(t.TaskID)
			if rErr != nil {
				p.actionFailed++
				b.writeLogLine("WARN", "self-heal weibo_video_validation_backfill_v1 requeue failed task error")
				continue
			}
			if ok {
				p.requeuedTasks++
				requeuedTargets[normTarget] = true
			}
		}
	}

	markDone := !enqueueFailed && p.actionFailed == 0
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		markDone,
		map[string]int{
			"recheckSeeded": recheckSeeded,
			"requeuedTasks": p.requeuedTasks,
		},
		fmt.Sprintf("recheckSeeded=%d requeuedTasks=%d", recheckSeeded, p.requeuedTasks),
		p.actionFailed,
	)
}

func (p *weiboVideoValidationBackfillPass) isExcludedWeiboTarget(targetID, itemKey string) bool {
	for _, k := range weiboCanonicalCandidateKeys(targetID, itemKey) {
		if p.excludedKeys[strings.ToLower(k)] {
			return true
		}
	}
	return false
}

func (b *Backend) hasCachedWeiboWork(targetID, itemKey string) bool {
	if b == nil || b.lib == nil {
		return false
	}
	for _, key := range weiboCanonicalCandidateKeys(targetID, itemKey) {
		if _, ok, err := b.lib.GetItemMetaOnly(key); err == nil && ok {
			return true
		}
	}
	return false
}

func weiboCanonicalCandidateKeys(targetID, itemKey string) []string {
	var out []string
	seen := make(map[string]bool, 4)
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" {
			return
		}
		lk := strings.ToLower(k)
		if !seen[lk] {
			seen[lk] = true
			out = append(out, k)
		}
	}
	add(itemKey)
	id := strings.TrimSpace(targetID)
	if id != "" {
		norm := strings.ReplaceAll(id, ":", "_")
		add(library.CanonicalItemKey(string(site.Weibo), "dynamic", norm))
		add(library.CanonicalItemKey(string(site.Weibo), "video", norm))
	}
	return out
}

func isWeiboVideoValidationErrorText(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	return strings.Contains(s, "MP4 时长") ||
		strings.Contains(s, "MP4 缺少有效视频轨") ||
		strings.Contains(s, "媒体域名不在允许列表中")
}

func isWeiboVideoValidationAffectedTask(t download.Task) bool {
	if !strings.EqualFold(strings.TrimSpace(t.Site), string(site.Weibo)) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(t.Kind), "live") {
		return false
	}
	if t.Status != "failed" && t.Status != "partial" {
		return false
	}
	if download.IsDegradedTask(t) || download.IsConflictTask(t) {
		return false
	}
	if strings.TrimSpace(t.TargetID) == "" {
		return false
	}
	return isWeiboVideoValidationErrorText(t.ErrorMessage)
}

func itemHasWeiboVideoValidationMissing(meta library.ItemMetadata) bool {
	for _, m := range meta.Missing {
		item := strings.ToLower(strings.TrimSpace(m.Item))
		reason := strings.TrimSpace(m.Reason)
		isVideoSlot := item == "video.mp4" || (strings.HasPrefix(item, "images/") && strings.HasSuffix(item, ".mp4"))
		if isVideoSlot && (strings.Contains(reason, "(schema_changed)") || strings.Contains(reason, "(blocked)")) {
			return true
		}
		if isWeiboVideoValidationErrorText(reason) {
			return true
		}
	}
	return false
}

// 9. One-time stock X quote recheck seed (#414): before #412, a quote whose
// body the response left out was stored as an unavailable origin without an
// ID. Items whose outer or nested origin is in that state while their links
// still carry another post's URL are seeded into the X quality_recheck queue
// once; GetPost then reads the quote by ID and Tier 0 replaces the origin (0
// network requests here, item.json untouched).
type stockXUnidentifiedQuoteRecheckSeedPass struct {
	cands map[site.ID][]library.ItemMetadata
}

func (p *stockXUnidentifiedQuoteRecheckSeedPass) Marker() string {
	return selfHealMarkerStockXUnidentifiedQuoteRecheckSeedV1
}

func (p *stockXUnidentifiedQuoteRecheckSeedPass) Enabled(b *Backend) bool {
	return b.profile != ProfileRemote && !b.lib.AllowMovedFiles() && b.queue != nil
}

func (p *stockXUnidentifiedQuoteRecheckSeedPass) Prepare(context.Context, *Backend) error {
	p.cands = make(map[site.ID][]library.ItemMetadata, 1)
	return nil
}

func (p *stockXUnidentifiedQuoteRecheckSeedPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	return itemHasUnidentifiedXQuote(meta)
}

func (p *stockXUnidentifiedQuoteRecheckSeedPass) Apply(
	_ context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	_ stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	if !itemHasUnidentifiedXQuote(*meta) {
		return stockMetadataHealApplyResult{}
	}
	return stockMetadataHealApplyResult{
		OnCommitted: func(_ context.Context, _ *Backend, saved library.ItemMetadata) {
			p.cands[site.X] = append(p.cands[site.X], saved)
		},
	}
}

func (p *stockXUnidentifiedQuoteRecheckSeedPass) Finalize(_ context.Context, b *Backend) stockMetadataHealOutcome {
	seeded, enqueueFailed := enqueueSortedStockRecheckCandidates(b, p.Marker(), []site.ID{site.X}, p.cands)
	n := seeded[site.X]
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		!enqueueFailed,
		map[string]int{"x": n},
		fmt.Sprintf("x=%d", n),
		0,
	)
}

// itemHasUnidentifiedXQuote reports whether an X item's outer origin, or the
// one nested inside it, is unavailable without an ID while the links of the
// post holding it name another X post.
func itemHasUnidentifiedXQuote(meta library.ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), string(site.X)) ||
		meta.IsArchivedSnapshot() ||
		meta.IsSyntheticLocal() ||
		library.IsAutoRecheckSkipped(meta) {
		return false
	}
	o := meta.Origin
	if o == nil {
		return false
	}
	return xOriginUnidentifiedWithLinkedPost(o, meta.Links, meta.RawID) ||
		(o.Origin != nil && xOriginUnidentifiedWithLinkedPost(o.Origin, o.Links, o.ID))
}

func xOriginUnidentifiedWithLinkedPost(o *library.ItemOrigin, holderLinks []library.ItemLink, holderID string) bool {
	if !o.Unavailable || strings.TrimSpace(o.ID) != "" {
		return false
	}
	holderID = strings.TrimSpace(holderID)
	for _, l := range holderLinks {
		if id := x.StatusIDFromURL(l.URL); id != "" && id != holderID {
			return true
		}
	}
	return false
}
