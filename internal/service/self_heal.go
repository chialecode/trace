package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

type swapSelfHealStats struct {
	repaired                        int
	restored                        int
	adopted                         int
	quarantined                     int
	stillMissing                    int
	protectedStage                  int
	saveFailed                      int
	swapSaveFailed                  int
	localModified                   int
	invalidKept                     int
	mediaIDBackfilled               int
	mediaIDNeedsRecheck             int
	biliTextHistoryBackfilled       int
	biliTextHistoryFromFeed         int
	biliTextHistoryFromHistory      int
	stockQualityRecheckBilibili     int
	stockQualityRecheckDouyin       int
	stockQualityRecheckWeibo        int
	stockQualityRecheckX            int
	stockBiliProbedRecheck          int
	stockBiliProbedReleasedGateC    int
	stockDyWbRetryDouyin            int
	stockDyWbRetryWeibo             int
	weiboBlockedCardCoverHealed     int
	weiboBlockedCardCoverTasks      int
	weiboBlockedCardCoverSaveFailed int
}

type adoptedMediaProbe struct {
	bytes       int64
	sha256      string
	width       int
	height      int
	durationSec float64
	bitrate     int64
	fps         int
	codec       string
}

func (p adoptedMediaProbe) toDownloadProbe() download.LocalMediaProbe {
	return download.LocalMediaProbe{
		Bytes:       p.bytes,
		SHA256:      p.sha256,
		Width:       p.width,
		Height:      p.height,
		DurationSec: p.durationSec,
		Bitrate:     p.bitrate,
		FPS:         p.fps,
		Codec:       p.codec,
	}
}

func adoptedProbeFromDownload(p download.LocalMediaProbe) adoptedMediaProbe {
	return adoptedMediaProbe{
		bytes:       p.Bytes,
		sha256:      p.SHA256,
		width:       p.Width,
		height:      p.Height,
		durationSec: p.DurationSec,
		bitrate:     p.Bitrate,
		fps:         p.FPS,
		codec:       p.Codec,
	}
}

const (
	swapSelfHealInvalidMediaReason = "本地文件校验无效（已保留原文件）"
	weiboBlockedCoverMissingReason = "封面保存失败 (blocked)"
	selfHealHashChunkSize          = 256 * 1024
)

// bgStockHashAuditPlan carries the Phase 2 single-pass background stock hash
// audit work (swap_recovery_v1 + hash_mismatch_local_modified_v1) deferred out
// of NewBackend()'s synchronous startup path.
type bgStockHashAuditPlan struct {
	runSwapStockHeal     bool
	runLocalModStockHeal bool
	itemKeys             []string
	phase1SwapStats      swapSelfHealStats
	now                  time.Time
}

type selfHealHashFunc func(ctx context.Context, itemKey, relPath, fullPath string) (string, error)
type selfHealSwapDirFunc func(ctx context.Context, itemKey, itemDir string) (bool, error)
type selfHealMetaItemFunc func(ctx context.Context, itemKey string) error

var (
	selfHealHashHookMu    sync.RWMutex
	selfHealHashHook      selfHealHashFunc
	selfHealSwapDirHookMu sync.RWMutex
	selfHealSwapDirHook   selfHealSwapDirFunc
	selfHealMetaHookMu    sync.RWMutex
	selfHealMetaItemHook  selfHealMetaItemFunc
)

func setSelfHealHashHookForTest(fn selfHealHashFunc) func() {
	selfHealHashHookMu.Lock()
	prev := selfHealHashHook
	selfHealHashHook = fn
	selfHealHashHookMu.Unlock()
	return func() {
		selfHealHashHookMu.Lock()
		selfHealHashHook = prev
		selfHealHashHookMu.Unlock()
	}
}

func setSelfHealSwapDirHookForTest(fn selfHealSwapDirFunc) func() {
	selfHealSwapDirHookMu.Lock()
	prev := selfHealSwapDirHook
	selfHealSwapDirHook = fn
	selfHealSwapDirHookMu.Unlock()
	return func() {
		selfHealSwapDirHookMu.Lock()
		selfHealSwapDirHook = prev
		selfHealSwapDirHookMu.Unlock()
	}
}

func setSelfHealMetaItemHookForTest(fn selfHealMetaItemFunc) func() {
	selfHealMetaHookMu.Lock()
	prev := selfHealMetaItemHook
	selfHealMetaItemHook = fn
	selfHealMetaHookMu.Unlock()
	return func() {
		selfHealMetaHookMu.Lock()
		selfHealMetaItemHook = prev
		selfHealMetaHookMu.Unlock()
	}
}

func selfHealHashFile(ctx context.Context, itemKey, relPath, fullPath string) (string, error) {
	selfHealHashHookMu.RLock()
	fn := selfHealHashHook
	selfHealHashHookMu.RUnlock()
	if fn != nil {
		return fn(ctx, itemKey, relPath, fullPath)
	}
	return hashFileSHA256SelfHeal(ctx, fullPath)
}

func selfHealCheckSwapDirs(ctx context.Context, itemKey, itemDir string) (bool, error) {
	if ctx != nil && ctx.Err() != nil {
		return false, ctx.Err()
	}
	selfHealSwapDirHookMu.RLock()
	fn := selfHealSwapDirHook
	selfHealSwapDirHookMu.RUnlock()
	if fn != nil {
		return fn(ctx, itemKey, itemDir)
	}
	return library.HasInterruptedSwapDirs(itemDir), nil
}

func selfHealBeforeMetaItem(ctx context.Context, itemKey string) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	selfHealMetaHookMu.RLock()
	fn := selfHealMetaItemHook
	selfHealMetaHookMu.RUnlock()
	if fn != nil {
		return fn(ctx, itemKey)
	}
	return nil
}

func isLiveSelfHealItem(meta library.ItemMetadata) bool {
	return strings.EqualFold(strings.TrimSpace(meta.Kind), "live")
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

// startBackgroundStartupSelfHeal launches startup interrupted-swap recovery
// (Phase 1, gating ONLY download.Manager task dispatch via swapReady) followed
// by cancellable one-time offline stock metadata heals and combined single-pass
// stock hash verification (Phase 2) on a tracked b.goBg goroutine. Neither phase
// ever blocks NewBackend(), UI/tray initialization, or liveMgr.Start().
//
// Invariants:
//   - Strictly offline: zero network requests.
//   - Never touches live recordings (kind == "live" or status == "recording").
//   - Never deletes user files or unmatched swap leftovers (quarantines into
//     ".trace-quarantine-<ts>-<8hex>/" instead and records a Tasks › 待处理 notice).
//   - Never touches ".trace-stage-*" belonging to active or paused download tasks.
//   - Existing missing slots remain retryable (never faked complete).
//   - Completion markers are written ONLY when a pass finishes without cancellation.
//   - Emits sanitized diagnostic summaries containing counts only (no URLs/IDs/paths).
func (b *Backend) startBackgroundStartupSelfHeal(swapReady chan struct{}) {
	if swapReady == nil {
		swapReady = make(chan struct{})
	}
	var closeSwapOnce sync.Once
	closeSwapReady := func() {
		closeSwapOnce.Do(func() { close(swapReady) })
	}
	if b == nil || b.lib == nil {
		closeSwapReady()
		return
	}
	b.bgMu.Lock()
	closing := b.bgClosing || b.bgCtx == nil || b.bgCtx.Err() != nil
	parentCtx := b.bgCtx
	b.bgMu.Unlock()
	if closing {
		b.lib.SetDeferSwapRecovery(false)
		closeSwapReady()
		return
	}

	healCtx, healCancel := context.WithCancel(parentCtx)
	done := make(chan struct{})
	b.bgSelfHealMu.Lock()
	b.bgSelfHealCancel = healCancel
	b.bgSwapRecoveryDone = swapReady
	b.bgSelfHealDone = done
	b.bgSelfHealMu.Unlock()

	started := b.goBg(func(context.Context) {
		defer func() {
			b.lib.SetDeferSwapRecovery(false)
			closeSwapReady()
			healCancel()
			b.bgSelfHealMu.Lock()
			if b.bgSelfHealDone == done {
				b.bgSelfHealCancel = nil
			}
			b.bgSelfHealMu.Unlock()
			close(done)
		}()
		b.runBackgroundStartupSelfHeal(healCtx, closeSwapReady)
	})
	if !started {
		b.lib.SetDeferSwapRecovery(false)
		closeSwapReady()
		healCancel()
		b.bgSelfHealMu.Lock()
		if b.bgSelfHealDone == done {
			b.bgSelfHealCancel = nil
		}
		b.bgSelfHealMu.Unlock()
		close(done)
	}
}

func (b *Backend) runBackgroundStartupSelfHeal(ctx context.Context, releaseSwapGate func()) {
	if b == nil || b.lib == nil {
		if releaseSwapGate != nil {
			releaseSwapGate()
		}
		return
	}
	defer func() {
		b.lib.SetDeferSwapRecovery(false)
		if releaseSwapGate != nil {
			releaseSwapGate()
		}
	}()

	items, err := b.lib.ListAllItemsMetaOnly()
	if err != nil {
		b.writeLogLine("WARN", "self-heal startup scan skipped: unable to enumerate library index")
		return
	}

	now := time.Now().UTC()
	if b.selfHeal != nil && b.selfHeal.clock != nil {
		now = b.selfHeal.clock.Now().UTC()
	}

	var stats swapSelfHealStats
	nonLiveItems := make([]library.ItemMetadata, 0, len(items))

	// Phase 1: fast interrupted swap-dir recovery (.trace-prev-* / .trace-stage-*
	// only, skipping kind=="live"), gating ONLY download.Manager dispatch.
	for _, meta := range items {
		if ctx.Err() != nil {
			return
		}
		// Live recordings never use download swap dirs, never participate in
		// download quality/media-ID/text-history backfills, and must NEVER be
		// SHA-256 hashed during startup or background stock self-heal.
		if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" || isLiveSelfHealItem(meta) {
			continue
		}
		hasSwapDirs, hErr := selfHealCheckSwapDirs(ctx, meta.ItemKey, meta.ItemDir)
		if hErr != nil && ctx.Err() != nil {
			return
		}
		if hasSwapDirs {
			updated, ok := b.recoverSingleItemSwapPhase1(ctx, meta, now, &stats)
			if !ok {
				return
			}
			meta = updated
		}
		nonLiveItems = append(nonLiveItems, meta)
	}

	// Unblock download.Manager worker dispatch immediately once Phase 1 swap
	// recovery finishes; Phase 2 runs concurrently using per-item dl.LockItem.
	b.lib.SetDeferSwapRecovery(false)
	if releaseSwapGate != nil {
		releaseSwapGate()
	}
	if ctx.Err() != nil {
		return
	}

	// Phase 2A: cancellable one-time offline stock metadata heals (zero
	// full-library SHA-256 hashing, holding dl.LockItem per item).
	if !b.runBackgroundStockMetadataHeals(ctx, nonLiveItems, now, &stats) {
		return
	}

	// Phase 2B: cancellable single-pass stock hash audit (swap_recovery_v1 +
	// hash_mismatch_local_modified_v1).
	if ctx.Err() != nil {
		return
	}
	runSwapStockHeal := b.selfHeal != nil && !b.selfHeal.hasMarker(selfHealMarkerSwapV1)
	runLocalModStockHeal := b.selfHeal != nil && !b.selfHeal.hasMarker(selfHealMarkerHashMismatchLocalModifiedV1)
	needBgHashAudit := (runSwapStockHeal || runLocalModStockHeal) && !b.lib.AllowMovedFiles()

	if needBgHashAudit && len(nonLiveItems) > 0 {
		// If swap_recovery_v1 is already completed (only hash_mismatch_local_modified_v1
		// is pending) and Phase 1 recovered/quarantined swap dirs, log Phase 1's
		// fast swap summary now.
		if !runSwapStockHeal && (stats.repaired > 0 || stats.quarantined > 0 || stats.protectedStage > 0 || stats.swapSaveFailed > 0) {
			b.logSwapRecoverySummary(false, stats.repaired, stats.restored, 0, stats.quarantined, 0, stats.protectedStage, stats.swapSaveFailed)
		}
		bgHashItemKeys := make([]string, 0, len(nonLiveItems))
		for _, meta := range nonLiveItems {
			bgHashItemKeys = append(bgHashItemKeys, meta.ItemKey)
		}
		b.runBackgroundStockHashAudit(ctx, &bgStockHashAuditPlan{
			runSwapStockHeal:     runSwapStockHeal,
			runLocalModStockHeal: runLocalModStockHeal,
			itemKeys:             bgHashItemKeys,
			phase1SwapStats: swapSelfHealStats{
				repaired:       stats.restored,
				restored:       stats.restored,
				quarantined:    stats.quarantined,
				protectedStage: stats.protectedStage,
				swapSaveFailed: stats.swapSaveFailed,
			},
			now: now,
		})
		return
	}

	if ctx.Err() != nil {
		return
	}
	// No background disk hash scan required (already marked, remote moved-file
	// mode, or zero non-live items in the library). Record pending markers now.
	if runSwapStockHeal && b.selfHeal != nil {
		summaryCounts := map[string]int{
			"repaired":       stats.repaired,
			"restored":       stats.restored,
			"adopted":        stats.adopted,
			"quarantined":    stats.quarantined,
			"stillMissing":   stats.stillMissing,
			"protectedStage": stats.protectedStage,
		}
		if stats.swapSaveFailed > 0 {
			summaryCounts["saveFailed"] = stats.swapSaveFailed
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerSwapV1, summaryCounts)
	}
	if runLocalModStockHeal && b.selfHeal != nil {
		localModCounts := map[string]int{
			"markedLocallyModified": 0,
			"invalidPreserved":      0,
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerHashMismatchLocalModifiedV1, localModCounts)
	}
	if runSwapStockHeal || stats.repaired > 0 || stats.quarantined > 0 || stats.stillMissing > 0 || stats.protectedStage > 0 || stats.swapSaveFailed > 0 {
		b.logSwapRecoverySummary(runSwapStockHeal, stats.repaired, stats.restored, stats.adopted, stats.quarantined, stats.stillMissing, stats.protectedStage, stats.swapSaveFailed)
	}
	if runLocalModStockHeal {
		b.logLocalModifiedSummary(0, 0, 0)
	}
}

func (b *Backend) runBackgroundStockMetadataHeals(
	ctx context.Context,
	nonLiveItems []library.ItemMetadata,
	now time.Time,
	stats *swapSelfHealStats,
) bool {
	if ctx.Err() != nil {
		return false
	}
	runMediaIDBackfillHeal := b.selfHeal != nil && !b.selfHeal.hasMarker(selfHealMarkerMediaIDOfflineBackfillV1)
	runBiliTextHistoryBackfill := b.selfHeal != nil && !b.lib.AllowMovedFiles() && !b.selfHeal.hasMarker(selfHealMarkerBiliVideoTextHistoryBackfillV1)
	runStockQualityRecheckSeed := b.profile != ProfileRemote &&
		!b.lib.AllowMovedFiles() &&
		b.queue != nil &&
		b.selfHeal != nil &&
		!b.selfHeal.hasMarker(selfHealMarkerStockQualityRecheckSeedV1) &&
		(b.settings == nil || b.GetSettings().DelayedQualityRecheck)
	runStockBiliProbedRecheckSeed := b.profile != ProfileRemote &&
		!b.lib.AllowMovedFiles() &&
		b.queue != nil &&
		b.selfHeal != nil &&
		!b.selfHeal.hasMarker(selfHealMarkerStockBiliProbedRecheckSeedV1)
	runStockDyWbRetryRecheckSeed := b.profile != ProfileRemote &&
		!b.lib.AllowMovedFiles() &&
		b.queue != nil &&
		b.selfHeal != nil &&
		!b.selfHeal.hasMarker(selfHealMarkerStockDyWbRetryRecheckSeedV1)
	runWeiboBlockedCardCoverHeal := b.selfHeal != nil &&
		!b.lib.AllowMovedFiles() &&
		!b.selfHeal.hasMarker(selfHealMarkerWeiboBlockedCardCoverV1)

	if !runMediaIDBackfillHeal && !runBiliTextHistoryBackfill && !runStockQualityRecheckSeed &&
		!runStockBiliProbedRecheckSeed && !runStockDyWbRetryRecheckSeed && !runWeiboBlockedCardCoverHeal {
		return true
	}

	var biliFeedTexts map[string]library.FeedTextSnapshot
	var biliHistoryTitles map[string]string
	if runBiliTextHistoryBackfill && !b.lib.AllowMovedFiles() {
		if snaps, fErr := b.lib.FeedTextSnapshotsBySiteKind("bilibili", "video"); fErr == nil {
			biliFeedTexts = snaps
		}
		if b.history != nil {
			histEntries := b.history.List()
			biliHistoryTitles = make(map[string]string)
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
				if _, exists := biliHistoryTitles[canonKey]; !exists {
					biliHistoryTitles[canonKey] = title
				}
			}
		}
	}

	var partialWeiboTasksByKey map[string][]download.Task
	if runWeiboBlockedCardCoverHeal && b.dl != nil {
		partialTasks, tErr := b.dl.ListPartialTasksBySite(site.Weibo)
		if tErr != nil {
			runWeiboBlockedCardCoverHeal = false
			b.writeLogLine("WARN", "self-heal weibo_blocked_card_cover_v1 skipped: unable to query partial tasks")
		} else if len(partialTasks) > 0 {
			partialWeiboTasksByKey = make(map[string][]download.Task, len(partialTasks))
			for _, pt := range partialTasks {
				if key := partialTaskCanonicalItemKey(pt); key != "" {
					partialWeiboTasksByKey[key] = append(partialWeiboTasksByKey[key], pt)
				}
			}
		}
	}

	var stockQualityCands map[site.ID][]library.ItemMetadata
	if runStockQualityRecheckSeed {
		stockQualityCands = make(map[site.ID][]library.ItemMetadata, 4)
	}
	var stockBiliProbedCands []library.ItemMetadata
	var stockDyWbRetryCands map[site.ID][]library.ItemMetadata
	if runStockDyWbRetryRecheckSeed {
		stockDyWbRetryCands = make(map[site.ID][]library.ItemMetadata, 2)
	}

	scanned := 0
	total := len(nonLiveItems)
	for _, meta := range nonLiveItems {
		if ctx.Err() != nil {
			b.logInfo(fmt.Sprintf("self-heal background metadata pass cancelled before completion: scanned=%d total=%d", scanned, total))
			return false
		}
		needsMediaID := runMediaIDBackfillHeal && itemEligibleForMediaIDBackfill(meta)
		needsBiliText := runBiliTextHistoryBackfill && itemEligibleForBiliTextHistoryBackfill(meta, biliFeedTexts, biliHistoryTitles)
		needsQualitySeed := runStockQualityRecheckSeed && itemDelayedQualityRecheckDue(meta, now)
		needsBiliProbed := runStockBiliProbedRecheckSeed && itemNeedsBilibiliStockProbedRecheck(meta, now)
		needsDyWbRetry := runStockDyWbRetryRecheckSeed && (itemNeedsDouyinStockOriginalRecheck(meta) || itemNeedsWeiboStockCheckedRecheck(meta))
		needsWeiboBlockedCardCover := runWeiboBlockedCardCoverHeal && itemEligibleForWeiboBlockedCardCoverHeal(meta, partialWeiboTasksByKey)
		if !needsMediaID && !needsBiliText && !needsQualitySeed && !needsBiliProbed && !needsDyWbRetry && !needsWeiboBlockedCardCover {
			scanned++
			continue
		}
		if err := selfHealBeforeMetaItem(ctx, meta.ItemKey); err != nil && ctx.Err() != nil {
			b.logInfo(fmt.Sprintf("self-heal background metadata pass cancelled before completion: scanned=%d total=%d", scanned, total))
			return false
		}
		if !b.healSingleItemMetadataPhase2(
			ctx,
			meta,
			needsMediaID,
			needsBiliText,
			needsQualitySeed,
			needsBiliProbed,
			needsDyWbRetry,
			needsWeiboBlockedCardCover,
			biliFeedTexts,
			biliHistoryTitles,
			partialWeiboTasksByKey,
			stockQualityCands,
			&stockBiliProbedCands,
			stockDyWbRetryCands,
			now,
			stats,
		) {
			b.logInfo(fmt.Sprintf("self-heal background metadata pass cancelled before completion: scanned=%d total=%d", scanned, total))
			return false
		}
		scanned++
	}

	if ctx.Err() != nil {
		b.logInfo(fmt.Sprintf("self-heal background metadata pass cancelled before completion: scanned=%d total=%d", scanned, total))
		return false
	}

	if runStockQualityRecheckSeed {
		enqueueFailed := false
		for _, sid := range []site.ID{site.Bilibili, site.Douyin, site.Weibo, site.X} {
			list := stockQualityCands[sid]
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
				b.logError("self-heal stock_quality_recheck_seed_v1", eErr)
				continue
			}
			switch sid {
			case site.Bilibili:
				stats.stockQualityRecheckBilibili += len(keys)
			case site.Douyin:
				stats.stockQualityRecheckDouyin += len(keys)
			case site.Weibo:
				stats.stockQualityRecheckWeibo += len(keys)
			case site.X:
				stats.stockQualityRecheckX += len(keys)
			}
		}
		if !enqueueFailed && b.selfHeal != nil && ctx.Err() == nil {
			totalSeeded := stats.stockQualityRecheckBilibili + stats.stockQualityRecheckDouyin +
				stats.stockQualityRecheckWeibo + stats.stockQualityRecheckX
			_ = b.selfHeal.markCompleted(selfHealMarkerStockQualityRecheckSeedV1, map[string]int{
				"total":    totalSeeded,
				"bilibili": stats.stockQualityRecheckBilibili,
				"douyin":   stats.stockQualityRecheckDouyin,
				"weibo":    stats.stockQualityRecheckWeibo,
				"x":        stats.stockQualityRecheckX,
			})
		}
	}

	if runStockBiliProbedRecheckSeed {
		enqueueFailed := false
		if len(stockBiliProbedCands) > 0 {
			sort.Slice(stockBiliProbedCands, func(i, j int) bool {
				if stockBiliProbedCands[i].PubTs != stockBiliProbedCands[j].PubTs {
					return stockBiliProbedCands[i].PubTs < stockBiliProbedCands[j].PubTs
				}
				return stockBiliProbedCands[i].ItemKey < stockBiliProbedCands[j].ItemKey
			})
			keys := make([]string, 0, len(stockBiliProbedCands))
			for _, it := range stockBiliProbedCands {
				keys = append(keys, it.ItemKey)
			}
			if _, eErr := b.EnqueueQualityRecheckKeys(site.Bilibili, keys, CacheQueueOriginStockRecheck); eErr != nil {
				enqueueFailed = true
				b.logError("self-heal stock_bili_probed_recheck_seed_v1", eErr)
			} else {
				stats.stockBiliProbedRecheck += len(keys)
			}
		}
		if !enqueueFailed && b.selfHeal != nil && ctx.Err() == nil {
			stockBiliProbedCounts := map[string]int{
				"total":         stats.stockBiliProbedRecheck,
				"releasedGateC": stats.stockBiliProbedReleasedGateC,
			}
			if stats.saveFailed > 0 {
				stockBiliProbedCounts["saveFailed"] = stats.saveFailed
			}
			_ = b.selfHeal.markCompleted(selfHealMarkerStockBiliProbedRecheckSeedV1, stockBiliProbedCounts)
		}
	}

	if runStockDyWbRetryRecheckSeed {
		enqueueFailed := false
		for _, sid := range []site.ID{site.Douyin, site.Weibo} {
			list := stockDyWbRetryCands[sid]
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
				b.logError("self-heal stock_dy_wb_retry_recheck_seed_v1", eErr)
				continue
			}
			switch sid {
			case site.Douyin:
				stats.stockDyWbRetryDouyin += len(keys)
			case site.Weibo:
				stats.stockDyWbRetryWeibo += len(keys)
			}
		}
		if !enqueueFailed && b.selfHeal != nil && ctx.Err() == nil {
			totalSeeded := stats.stockDyWbRetryDouyin + stats.stockDyWbRetryWeibo
			_ = b.selfHeal.markCompleted(selfHealMarkerStockDyWbRetryRecheckSeedV1, map[string]int{
				"total":  totalSeeded,
				"douyin": stats.stockDyWbRetryDouyin,
				"weibo":  stats.stockDyWbRetryWeibo,
			})
		}
	}

	if ctx.Err() != nil {
		b.logInfo(fmt.Sprintf("self-heal background metadata pass cancelled before completion: scanned=%d total=%d", scanned, total))
		return false
	}

	if runMediaIDBackfillHeal && b.selfHeal != nil {
		mediaIDCounts := map[string]int{
			"backfilled":   stats.mediaIDBackfilled,
			"needsRecheck": stats.mediaIDNeedsRecheck,
		}
		if stats.saveFailed > 0 {
			mediaIDCounts["saveFailed"] = stats.saveFailed
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerMediaIDOfflineBackfillV1, mediaIDCounts)
	}
	if runBiliTextHistoryBackfill && b.selfHeal != nil {
		biliTextHistoryCounts := map[string]int{
			"backfilled":  stats.biliTextHistoryBackfilled,
			"fromFeed":    stats.biliTextHistoryFromFeed,
			"fromHistory": stats.biliTextHistoryFromHistory,
		}
		if stats.saveFailed > 0 {
			biliTextHistoryCounts["saveFailed"] = stats.saveFailed
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerBiliVideoTextHistoryBackfillV1, biliTextHistoryCounts)
	}
	if runWeiboBlockedCardCoverHeal && b.selfHeal != nil {
		weiboBlockedCounts := map[string]int{
			"healedItems": stats.weiboBlockedCardCoverHealed,
			"healedTasks": stats.weiboBlockedCardCoverTasks,
		}
		if stats.weiboBlockedCardCoverSaveFailed > 0 {
			weiboBlockedCounts["saveFailed"] = stats.weiboBlockedCardCoverSaveFailed
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerWeiboBlockedCardCoverV1, weiboBlockedCounts)
	}

	if runMediaIDBackfillHeal {
		if stats.saveFailed > 0 {
			b.writeLogLine("WARN", fmt.Sprintf(
				"self-heal media_id_offline_backfill_v1 summary: backfilled=%d needsRecheck=%d saveFailed=%d",
				stats.mediaIDBackfilled, stats.mediaIDNeedsRecheck, stats.saveFailed,
			))
		} else {
			b.logInfo(fmt.Sprintf(
				"self-heal media_id_offline_backfill_v1 summary: backfilled=%d needsRecheck=%d",
				stats.mediaIDBackfilled, stats.mediaIDNeedsRecheck,
			))
		}
	}
	if runBiliTextHistoryBackfill {
		if stats.saveFailed > 0 {
			b.writeLogLine("WARN", fmt.Sprintf(
				"self-heal bili_video_text_history_backfill_v1 summary: backfilled=%d fromFeed=%d fromHistory=%d saveFailed=%d",
				stats.biliTextHistoryBackfilled, stats.biliTextHistoryFromFeed, stats.biliTextHistoryFromHistory, stats.saveFailed,
			))
		} else {
			b.logInfo(fmt.Sprintf(
				"self-heal bili_video_text_history_backfill_v1 summary: backfilled=%d fromFeed=%d fromHistory=%d",
				stats.biliTextHistoryBackfilled, stats.biliTextHistoryFromFeed, stats.biliTextHistoryFromHistory,
			))
		}
	}
	if runStockQualityRecheckSeed {
		totalSeeded := stats.stockQualityRecheckBilibili + stats.stockQualityRecheckDouyin +
			stats.stockQualityRecheckWeibo + stats.stockQualityRecheckX
		b.logInfo(fmt.Sprintf(
			"self-heal stock_quality_recheck_seed_v1 summary: total=%d bilibili=%d douyin=%d weibo=%d x=%d",
			totalSeeded, stats.stockQualityRecheckBilibili, stats.stockQualityRecheckDouyin,
			stats.stockQualityRecheckWeibo, stats.stockQualityRecheckX,
		))
	}
	if runStockBiliProbedRecheckSeed {
		if stats.saveFailed > 0 {
			b.writeLogLine("WARN", fmt.Sprintf(
				"self-heal stock_bili_probed_recheck_seed_v1 summary: total=%d releasedGateC=%d saveFailed=%d",
				stats.stockBiliProbedRecheck, stats.stockBiliProbedReleasedGateC, stats.saveFailed,
			))
		} else {
			b.logInfo(fmt.Sprintf(
				"self-heal stock_bili_probed_recheck_seed_v1 summary: total=%d releasedGateC=%d",
				stats.stockBiliProbedRecheck, stats.stockBiliProbedReleasedGateC,
			))
		}
	}
	if runStockDyWbRetryRecheckSeed {
		totalSeeded := stats.stockDyWbRetryDouyin + stats.stockDyWbRetryWeibo
		b.logInfo(fmt.Sprintf(
			"self-heal stock_dy_wb_retry_recheck_seed_v1 summary: total=%d douyin=%d weibo=%d",
			totalSeeded, stats.stockDyWbRetryDouyin, stats.stockDyWbRetryWeibo,
		))
	}
	if runWeiboBlockedCardCoverHeal {
		if stats.weiboBlockedCardCoverSaveFailed > 0 {
			b.writeLogLine("WARN", fmt.Sprintf(
				"self-heal weibo_blocked_card_cover_v1 summary: healedItems=%d healedTasks=%d saveFailed=%d",
				stats.weiboBlockedCardCoverHealed, stats.weiboBlockedCardCoverTasks, stats.weiboBlockedCardCoverSaveFailed,
			))
		} else {
			b.logInfo(fmt.Sprintf(
				"self-heal weibo_blocked_card_cover_v1 summary: healedItems=%d healedTasks=%d",
				stats.weiboBlockedCardCoverHealed, stats.weiboBlockedCardCoverTasks,
			))
		}
	}
	return true
}

func (b *Backend) logSwapRecoverySummary(fullScan bool, repaired, restored, adopted, quarantined, stillMissing, protectedStages, saveFailed int) {
	if saveFailed > 0 {
		b.writeLogLine("WARN", fmt.Sprintf(
			"self-heal swap_recovery_v1 summary: fullScan=%t repaired=%d restored=%d adopted=%d quarantined=%d stillMissing=%d protectedStages=%d saveFailed=%d",
			fullScan, repaired, restored, adopted, quarantined, stillMissing, protectedStages, saveFailed,
		))
		return
	}
	b.logInfo(fmt.Sprintf(
		"self-heal swap_recovery_v1 summary: fullScan=%t repaired=%d restored=%d adopted=%d quarantined=%d stillMissing=%d protectedStages=%d",
		fullScan, repaired, restored, adopted, quarantined, stillMissing, protectedStages,
	))
}

func (b *Backend) logLocalModifiedSummary(markedLocallyModified, invalidPreserved, saveFailed int) {
	if saveFailed > 0 {
		b.writeLogLine("WARN", fmt.Sprintf(
			"self-heal hash_mismatch_local_modified_v1 summary: markedLocallyModified=%d invalidPreserved=%d saveFailed=%d",
			markedLocallyModified, invalidPreserved, saveFailed,
		))
		return
	}
	b.logInfo(fmt.Sprintf(
		"self-heal hash_mismatch_local_modified_v1 summary: markedLocallyModified=%d invalidPreserved=%d",
		markedLocallyModified, invalidPreserved,
	))
}

// cancelBackgroundSelfHeal signals any running background startup self-heal to
// stop immediately without waiting (used by pauseForExit to free disk I/O fast).
func (b *Backend) cancelBackgroundSelfHeal() {
	if b == nil {
		return
	}
	b.bgSelfHealMu.Lock()
	cancel := b.bgSelfHealCancel
	b.bgSelfHealMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// cancelBackgroundSelfHealAndWait cancels any running startup self-heal
// (Phase 1 swap recovery or Phase 2 metadata/hash pass) and waits for it to
// exit cleanly before cache root migration touches item directories or SQLite.
func (b *Backend) cancelBackgroundSelfHealAndWait(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b.bgSelfHealMu.Lock()
	cancel := b.bgSelfHealCancel
	done := b.bgSelfHealDone
	b.bgSelfHealMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitStartupSwapRecovery waits until Phase 1 interrupted-swap recovery finishes
// (or returns immediately if none is running) or until ctx is done.
func (b *Backend) WaitStartupSwapRecovery(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b.bgSelfHealMu.Lock()
	done := b.bgSwapRecoveryDone
	b.bgSelfHealMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WaitBackgroundSelfHeal waits until all asynchronous startup self-heal phases
// (Phase 1 swap recovery and Phase 2 stock metadata/hash passes) finish, or
// returns immediately if none is running, or until ctx is done.
func (b *Backend) WaitBackgroundSelfHeal(ctx context.Context) error {
	if b == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	b.bgSelfHealMu.Lock()
	done := b.bgSelfHealDone
	b.bgSelfHealMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// runBackgroundStockHashAudit runs the heavy full-library SHA-256 verification
// parts of swap_recovery_v1 and hash_mismatch_local_modified_v1 in ONE combined
// cancellable background pass (skipping kind=="live", holding dl.LockItem per
// item, zero network requests, never deleting user files). Completion markers
// are written ONLY if the full pass completes without cancellation.
func (b *Backend) runBackgroundStockHashAudit(ctx context.Context, plan *bgStockHashAuditPlan) {
	if b == nil || b.lib == nil || plan == nil || b.lib.AllowMovedFiles() {
		return
	}
	if !plan.runSwapStockHeal && !plan.runLocalModStockHeal {
		return
	}

	stats := plan.phase1SwapStats
	auditSaveFailed := 0
	scanned := 0
	total := len(plan.itemKeys)

	for _, itemKey := range plan.itemKeys {
		if ctx.Err() != nil {
			b.logInfo(fmt.Sprintf(
				"self-heal background stock hash audit cancelled before completion: scanned=%d total=%d adopted=%d stillMissing=%d markedLocallyModified=%d invalidPreserved=%d",
				scanned, total, stats.adopted, stats.stillMissing, stats.localModified, stats.invalidKept,
			))
			return
		}
		if !b.auditSingleItemStockHash(ctx, itemKey, plan.runSwapStockHeal, plan.runLocalModStockHeal, plan.now, &stats, &auditSaveFailed) {
			b.logInfo(fmt.Sprintf(
				"self-heal background stock hash audit cancelled before completion: scanned=%d total=%d adopted=%d stillMissing=%d markedLocallyModified=%d invalidPreserved=%d",
				scanned, total, stats.adopted, stats.stillMissing, stats.localModified, stats.invalidKept,
			))
			return
		}
		scanned++
	}

	// Re-check cancellation before writing markers so a concurrent Close()
	// never stamps completion prematurely.
	if ctx.Err() != nil {
		b.logInfo(fmt.Sprintf(
			"self-heal background stock hash audit cancelled before completion: scanned=%d total=%d adopted=%d stillMissing=%d markedLocallyModified=%d invalidPreserved=%d",
			scanned, total, stats.adopted, stats.stillMissing, stats.localModified, stats.invalidKept,
		))
		return
	}

	swapSaveFailed := stats.swapSaveFailed + auditSaveFailed
	if plan.runSwapStockHeal && b.selfHeal != nil {
		summaryCounts := map[string]int{
			"repaired":       stats.repaired,
			"restored":       stats.restored,
			"adopted":        stats.adopted,
			"quarantined":    stats.quarantined,
			"stillMissing":   stats.stillMissing,
			"protectedStage": stats.protectedStage,
		}
		if swapSaveFailed > 0 {
			summaryCounts["saveFailed"] = swapSaveFailed
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerSwapV1, summaryCounts)
	}
	if plan.runLocalModStockHeal && b.selfHeal != nil {
		localModCounts := map[string]int{
			"markedLocallyModified": stats.localModified,
			"invalidPreserved":      stats.invalidKept,
		}
		if auditSaveFailed > 0 {
			localModCounts["saveFailed"] = auditSaveFailed
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerHashMismatchLocalModifiedV1, localModCounts)
	}

	if plan.runSwapStockHeal {
		b.logSwapRecoverySummary(true, stats.repaired, stats.restored, stats.adopted, stats.quarantined, stats.stillMissing, stats.protectedStage, swapSaveFailed)
	}
	if plan.runLocalModStockHeal {
		b.logLocalModifiedSummary(stats.localModified, stats.invalidKept, auditSaveFailed)
	}
}

// auditSingleItemStockHash verifies one non-live item's registered files in a
// single pass while serialized with download.Manager via LockItem(ctx, key).
// Returns false if ctx was cancelled before finishing this item.
func (b *Backend) auditSingleItemStockHash(
	ctx context.Context,
	itemKey string,
	runSwapStockHeal bool,
	runLocalModStockHeal bool,
	now time.Time,
	stats *swapSelfHealStats,
	auditSaveFailed *int,
) bool {
	if ctx.Err() != nil {
		return false
	}
	if b.dl != nil {
		unlock, lErr := b.dl.LockItem(ctx, itemKey)
		if lErr != nil {
			return ctx.Err() == nil
		}
		defer unlock()
	}
	if ctx.Err() != nil {
		return false
	}

	meta, ok, err := b.lib.GetItemMetaOnly(itemKey)
	if err != nil || !ok {
		return true
	}
	if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" || isLiveSelfHealItem(meta) {
		return true
	}

	// Prefer disk item.json as source of truth when readable.
	if raw, rErr := os.ReadFile(filepath.Join(meta.ItemDir, "item.json")); rErr == nil {
		if diskMeta, pErr := library.ParseItemMetadata(raw); pErr == nil {
			diskMeta.ItemDir = meta.ItemDir
			diskMeta.ItemKey = meta.ItemKey
			diskMeta.RawID = meta.RawID
			meta = diskMeta
		}
	}
	if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" || isLiveSelfHealItem(meta) {
		return true
	}

	nowStr := now.UTC().Format(time.RFC3339)
	metaChanged := false
	itemAdopted := 0
	itemStillMissing := 0
	itemLocalModified := 0
	itemInvalidKept := 0
	itemHasStillMissing := false

	priorAdoptedPaths := make(map[string]bool)
	if runLocalModStockHeal {
		for _, rec := range meta.RepairRecords {
			if rec.Action == "adopted_media" && strings.TrimSpace(rec.Path) != "" {
				priorAdoptedPaths[strings.ToLower(filepath.ToSlash(strings.TrimSpace(rec.Path)))] = true
			}
		}
	}

	regFiles := library.RegisteredFiles(meta)
	for _, mf := range regFiles {
		if ctx.Err() != nil {
			return false
		}
		liveFull, pErr := library.ResolveItemPath(meta.ItemDir, mf.Path)
		if pErr != nil {
			continue
		}
		info, sErr := os.Lstat(liveFull)
		if os.IsNotExist(sErr) {
			itemHasStillMissing = true
			if runSwapStockHeal {
				itemStillMissing++
				beforeHas := hasMissingRecordForItem(meta.Missing, mf.Path)
				meta.Missing = upsertMissingRecord(meta.Missing, mf.Path, library.SwapLostMissingReason)
				if meta.Status != "missing_files" || !beforeHas {
					meta.Status = "missing_files"
					meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
						At:     nowStr,
						Action: "marked_missing",
						Path:   mf.Path,
						Reason: library.SwapLostMissingReason,
					})
					metaChanged = true
				}
			}
			continue
		}
		if sErr != nil || library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() {
			continue
		}

		actualBytes := info.Size()
		actualSHA, hErr := selfHealHashFile(ctx, meta.ItemKey, mf.Path, liveFull)
		if hErr != nil {
			if ctx.Err() != nil {
				return false
			}
			continue
		}
		sizeMismatch := mf.Bytes > 0 && actualBytes != mf.Bytes
		hashMismatch := strings.TrimSpace(mf.SHA256) != "" && !strings.EqualFold(actualSHA, mf.SHA256)
		emptyFile := actualBytes == 0
		if !sizeMismatch && !hashMismatch && !emptyFile {
			// Coordinate cleanly with prior #291 swap_recovery_v1 runs that
			// adopted valid hash-mismatched media before LocallyModified existed.
			normRel := strings.ToLower(filepath.ToSlash(strings.TrimSpace(mf.Path)))
			if runLocalModStockHeal && priorAdoptedPaths[normRel] {
				if markMediaFileLocallyModifiedIfUnset(&meta, mf.Path) {
					meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
						At:     nowStr,
						Action: "marked_locally_modified",
						Path:   mf.Path,
						Reason: "启动自愈依据历史修复记录补标本地已改动",
					})
					itemLocalModified++
					metaChanged = true
				}
			}
			continue
		}

		// Formal-path file mismatches manifest: probe validity WITHOUT deleting.
		probe, valid := download.ProbeOnDiskMedia(ctx, meta, mf, liveFull, actualBytes, actualSHA)
		if ctx.Err() != nil {
			return false
		}
		if valid {
			applyLocalMediaProbe(&meta, mf.Path, probe, true)
			meta.Missing = removeMissingRecordByItem(meta.Missing, mf.Path)
			if runSwapStockHeal {
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "adopted_media",
					Path:   mf.Path,
					Reason: "正式位置文件与清单 SHA-256 不符但为完整有效媒体，已按实际内容更新清单并标记本地已改动",
				})
				itemAdopted++
				itemLocalModified++
			} else {
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "marked_locally_modified",
					Path:   mf.Path,
					Reason: "本地文件与清单 SHA-256 不符但为完整有效媒体，已更新实际校验和与尺寸并标记本地已改动",
				})
				itemLocalModified++
			}
			metaChanged = true
		} else {
			// Invalid/corrupt media: NEVER delete; record missing truthfully.
			itemHasStillMissing = true
			itemInvalidKept++
			beforeHas := hasMissingRecordForItem(meta.Missing, mf.Path)
			meta.Missing = upsertMissingRecord(meta.Missing, mf.Path, swapSelfHealInvalidMediaReason)
			if runSwapStockHeal {
				itemStillMissing++
			}
			if meta.Status != "missing_files" || !beforeHas {
				meta.Status = "missing_files"
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "marked_missing",
					Path:   mf.Path,
					Reason: swapSelfHealInvalidMediaReason,
				})
				metaChanged = true
			}
		}
	}

	if ctx.Err() != nil {
		return false
	}

	if !metaChanged {
		stats.stillMissing += itemStillMissing
		stats.invalidKept += itemInvalidKept
		return true
	}

	var saveErr error
	if itemInvalidKept > 0 {
		// Use hash-verified SaveItem when corrupt/invalid files were preserved
		// so same-size corrupt files stay missing_files rather than flipping complete.
		_, saveErr = b.lib.SaveItem(meta.ItemDir, meta)
	} else {
		if !itemHasStillMissing && len(meta.Missing) == 0 && meta.Status == "missing_files" {
			meta.Status = "complete"
		}
		_, saveErr = b.lib.SaveItemMetadataOnly(meta.ItemDir, meta)
	}
	if saveErr != nil {
		*auditSaveFailed++
		b.writeLogLine("WARN", fmt.Sprintf("self-heal background hash audit save item failed (site=%s kind=%s)", meta.Site, meta.Kind))
		return true
	}
	stats.adopted += itemAdopted
	stats.repaired += itemAdopted
	stats.stillMissing += itemStillMissing
	stats.localModified += itemLocalModified
	stats.invalidKept += itemInvalidKept
	return true
}

// recoverSingleItemSwapPhase1 recovers interrupted ".trace-prev-*" / unowned
// ".trace-stage-*" swap directories for one non-live item under dl.LockItem.
// Returns (updatedMeta, false) if ctx was cancelled before completing.
func (b *Backend) recoverSingleItemSwapPhase1(
	ctx context.Context,
	indexed library.ItemMetadata,
	now time.Time,
	stats *swapSelfHealStats,
) (library.ItemMetadata, bool) {
	if ctx.Err() != nil {
		return indexed, false
	}
	if b.dl != nil {
		unlock, lErr := b.dl.LockItem(ctx, indexed.ItemKey)
		if lErr != nil {
			return indexed, ctx.Err() == nil
		}
		defer unlock()
	}
	if ctx.Err() != nil {
		return indexed, false
	}

	meta := indexed
	if fresh, ok, err := b.lib.GetItemMetaOnly(indexed.ItemKey); err == nil && ok {
		meta = fresh
	}
	if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" || isLiveSelfHealItem(meta) {
		return meta, true
	}
	if raw, rErr := os.ReadFile(filepath.Join(meta.ItemDir, "item.json")); rErr == nil {
		if diskMeta, pErr := library.ParseItemMetadata(raw); pErr == nil {
			diskMeta.ItemDir = meta.ItemDir
			diskMeta.ItemKey = meta.ItemKey
			diskMeta.RawID = meta.RawID
			meta = diskMeta
		}
	}
	if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" || isLiveSelfHealItem(meta) {
		return meta, true
	}
	if !library.HasInterruptedSwapDirs(meta.ItemDir) {
		return meta, true
	}

	nowStr := now.UTC().Format(time.RFC3339)
	metaChanged := false
	itemRestored := 0

	var protectFn func(itemDir, stageDir string) bool
	if b.dl != nil {
		protectFn = b.dl.IsStageDirOwnedByTask
	}
	recRes, rErr := library.RecoverInterruptedItemSwapWithOptions(meta.ItemDir, meta, library.SwapRecoveryOptions{
		ProtectStageDir:     protectFn,
		QuarantineUnmatched: true,
		Now:                 now,
	})
	if rErr == nil {
		stats.protectedStage += len(recRes.ProtectedStage)
		if len(recRes.RestoredFiles) > 0 {
			itemRestored += len(recRes.RestoredFiles)
			for _, rel := range recRes.RestoredFiles {
				meta.Missing = removeMissingRecordByItem(meta.Missing, rel)
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "restored_prev",
					Path:   rel,
					Reason: "启动自愈已从中断替换备份恢复本地文件",
				})
			}
			metaChanged = true
		}
		if len(recRes.Quarantined) > 0 && recRes.QuarantineDir != "" {
			stats.quarantined += len(recRes.Quarantined)
			for _, qRel := range recRes.Quarantined {
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "quarantined_leftover",
					Path:   qRel,
					Reason: "中断替换残留未匹配文件已移入隔离目录（未删除）",
				})
			}
			metaChanged = true
			if b.selfHeal != nil {
				title := firstNonEmpty(meta.Title, meta.Desc, meta.Text, meta.Kind)
				_, _, _ = b.selfHeal.addQuarantineNotice(QuarantineNoticeDTO{
					ItemKey:       meta.ItemKey,
					Site:          meta.Site,
					Kind:          meta.Kind,
					Title:         title,
					QuarantineDir: recRes.QuarantineDir,
					Files:         recRes.Quarantined,
					Reason:        "检测到上次替换中断残留的未匹配文件，已原样移入条目隔离目录（未删除）",
					Source:        QuarantineNoticeSourceSwapRecovery,
					DetectedAt:    nowStr,
				})
			}
		}
	}

	if !metaChanged {
		return meta, true
	}

	var (
		saved   library.ItemMetadata
		saveErr error
	)
	if itemRestored > 0 {
		if len(meta.Missing) == 0 && meta.Status == "missing_files" {
			meta.Status = "complete"
		}
		saved, saveErr = b.lib.SaveItem(meta.ItemDir, meta)
	} else {
		saved, saveErr = b.lib.SaveItemMetadataOnly(meta.ItemDir, meta)
	}
	if saveErr != nil {
		stats.swapSaveFailed++
		b.writeLogLine("WARN", fmt.Sprintf("self-heal startup swap save item failed (site=%s kind=%s)", meta.Site, meta.Kind))
		return meta, true
	}
	stats.restored += itemRestored
	stats.repaired += itemRestored
	return saved, true
}

// healSingleItemMetadataPhase2 executes one-time offline metadata-only stock
// heals for one non-live item under dl.LockItem (zero file SHA-256 hashing).
// Returns false if ctx was cancelled before completing.
func (b *Backend) healSingleItemMetadataPhase2(
	ctx context.Context,
	indexed library.ItemMetadata,
	runMediaIDBackfillHeal bool,
	runBiliTextHistoryBackfill bool,
	runStockQualityRecheckSeed bool,
	runStockBiliProbedRecheckSeed bool,
	runStockDyWbRetryRecheckSeed bool,
	runWeiboBlockedCardCoverHeal bool,
	biliFeedTexts map[string]library.FeedTextSnapshot,
	biliHistoryTitles map[string]string,
	partialWeiboTasksByKey map[string][]download.Task,
	stockQualityCands map[site.ID][]library.ItemMetadata,
	stockBiliProbedCands *[]library.ItemMetadata,
	stockDyWbRetryCands map[site.ID][]library.ItemMetadata,
	now time.Time,
	stats *swapSelfHealStats,
) bool {
	if ctx.Err() != nil {
		return false
	}
	if b.dl != nil {
		unlock, lErr := b.dl.LockItem(ctx, indexed.ItemKey)
		if lErr != nil {
			return ctx.Err() == nil
		}
		defer unlock()
	}
	if ctx.Err() != nil {
		return false
	}

	meta := indexed
	if fresh, ok, err := b.lib.GetItemMetaOnly(indexed.ItemKey); err == nil && ok {
		meta = fresh
	}
	if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" || isLiveSelfHealItem(meta) {
		return true
	}
	// Prefer disk item.json as source of truth when readable, extracting legacy
	// Media[].Source before ParseItemMetadata strips remote URLs.
	var rawMediaSources map[string]string
	if raw, rErr := os.ReadFile(filepath.Join(meta.ItemDir, "item.json")); rErr == nil {
		rawMediaSources = library.ExtractRawMediaSources(raw)
		if diskMeta, pErr := library.ParseItemMetadata(raw); pErr == nil {
			diskMeta.ItemDir = meta.ItemDir
			diskMeta.ItemKey = meta.ItemKey
			diskMeta.RawID = meta.RawID
			meta = diskMeta
		}
	}
	if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" || isLiveSelfHealItem(meta) {
		return true
	}

	nowStr := now.UTC().Format(time.RFC3339)
	metaChanged := false

	// 1. One-time stock offline media-ID backfill for Douyin/Weibo/X (#295):
	// derive missing MediaID/AssetIDs from legacy Media[].Source with zero
	// network requests and never deleting files; mark un-derivable items
	// NeedsMediaIDBackfill=true so automatic paths protect local files until
	// the next recheck fills IDs.
	itemMediaIDBackfilled := 0
	itemMediaIDNeedsRecheck := 0
	if runMediaIDBackfillHeal && itemEligibleForMediaIDBackfill(meta) {
		derivedChanged, complete := library.DeriveMissingMediaIDsWithSources(&meta, rawMediaSources)
		if complete {
			if meta.NeedsMediaIDBackfill {
				meta.NeedsMediaIDBackfill = false
				derivedChanged = true
			}
			if derivedChanged {
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "backfilled_media_id",
					Reason: "启动自愈已离线推导并补齐媒体标识",
				})
				itemMediaIDBackfilled++
				metaChanged = true
			}
		} else {
			if derivedChanged {
				meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
					At:     nowStr,
					Action: "backfilled_media_id",
					Reason: "启动自愈已离线推导部分媒体标识，其余待重检补齐",
				})
				itemMediaIDBackfilled++
				metaChanged = true
			}
			if !meta.NeedsMediaIDBackfill {
				meta.NeedsMediaIDBackfill = true
				metaChanged = true
			}
			itemMediaIDNeedsRecheck++
		}
	}

	// 2. One-time stock offline Bilibili video text-history backfill (#294):
	// recover authentic historical titles/descriptions from library.db feed_items
	// and history.json without network requests or deleting any files.
	itemBiliTextHistoryBackfilled := 0
	itemBiliTextHistoryFromFeed := 0
	itemBiliTextHistoryFromHistory := 0
	itemStockBiliProbedReleasedGateC := 0
	if runBiliTextHistoryBackfill &&
		!b.lib.AllowMovedFiles() &&
		itemEligibleForBiliTextHistoryBackfill(meta, biliFeedTexts, biliHistoryTitles) {
		backfilledThisItem := false
		if snap, ok := biliFeedTexts[meta.ItemKey]; ok {
			if library.AppendBackfilledTextRevision(&meta, snap.Title, snap.Summary, "self_heal_feed", now) {
				itemBiliTextHistoryFromFeed++
				backfilledThisItem = true
			}
		}
		if histTitle, ok := biliHistoryTitles[meta.ItemKey]; ok {
			if library.AppendBackfilledTextRevision(&meta, histTitle, "", "self_heal_history", now) {
				itemBiliTextHistoryFromHistory++
				backfilledThisItem = true
			}
		}
		if backfilledThisItem {
			meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
				At:     nowStr,
				Action: "backfilled_text_history",
				Reason: "启动自愈已从本机记录回填历史标题或简介",
			})
			itemBiliTextHistoryBackfilled++
			metaChanged = true
		}
	}

	// 3. One-time stock delayed quality recheck seeding (#297): offline scan of
	// items cached within 72h of publish and never quality-rechecked (zero
	// network requests, never mutates or deletes media files).
	if runStockQualityRecheckSeed && stockQualityCands != nil && itemDelayedQualityRecheckDue(meta, now) {
		sid := site.ID(strings.ToLower(strings.TrimSpace(meta.Site)))
		if sid.Valid() {
			stockQualityCands[sid] = append(stockQualityCands[sid], meta)
		}
	}

	// 4. One-time stock Bilibili pre-72h ProbedAt recheck seeding (#298):
	// offline scan of Bilibili videos past PubTs + 72h whose Available.ProbedAt
	// is missing or < PubTs + 72h with no explicit post-72h QualityRecheckedAt.
	// Releases stale Gate C cooldown once (Gate B is already released by
	// ProbedAt < PubTs + 72h) and enqueues into the shared quality_recheck queue.
	seedStockBiliProbed := false
	if runStockBiliProbedRecheckSeed && stockBiliProbedCands != nil && itemNeedsBilibiliStockProbedRecheck(meta, now) {
		if clearStaleBilibiliRecheckCooldown(&meta) {
			itemStockBiliProbedReleasedGateC++
			metaChanged = true
		}
		seedStockBiliProbed = true
	}

	// 5. One-time stock Douyin OriginalState / Weibo Checked* legacy release (#299):
	// offline read-only scan of items whose failure reason is unknown (""),
	// releasing them once into #297's shared quality_recheck queue (0 disk writes
	// to item.json, 0 network requests, never deletes user files).
	if runStockDyWbRetryRecheckSeed && stockDyWbRetryCands != nil {
		if itemNeedsDouyinStockOriginalRecheck(meta) {
			stockDyWbRetryCands[site.Douyin] = append(stockDyWbRetryCands[site.Douyin], meta)
		} else if itemNeedsWeiboStockCheckedRecheck(meta) {
			stockDyWbRetryCands[site.Weibo] = append(stockDyWbRetryCands[site.Weibo], meta)
		}
	}

	// 6. One-time stock Weibo blocked card cover self-heal (#348):
	// offline metadata-only repair of card-only Weibo posts left partial solely
	// by an off-allowlist card cover blocked error (0 network requests, 0 hashing).
	itemHealedWeiboBlockedCardCover := false
	if runWeiboBlockedCardCoverHeal &&
		!b.lib.AllowMovedFiles() &&
		itemEligibleForWeiboBlockedCardCoverHeal(meta, partialWeiboTasksByKey) {
		meta.Missing = nil
		meta.Status = "complete"
		if meta.CacheStandardVersion < library.WeiboCacheStandardVersion {
			meta.CacheStandardVersion = library.WeiboCacheStandardVersion
		}
		meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
			At:     nowStr,
			Action: "healed_blocked_card_cover",
			Path:   "cover",
			Reason: "启动自愈已跳过非白名单微博卡片封面并恢复为已完成",
		})
		itemHealedWeiboBlockedCardCover = true
		metaChanged = true
	}

	if ctx.Err() != nil {
		return false
	}

	if !metaChanged {
		stats.mediaIDNeedsRecheck += itemMediaIDNeedsRecheck
		if seedStockBiliProbed {
			*stockBiliProbedCands = append(*stockBiliProbedCands, meta)
		}
		return true
	}

	// Metadata-only update: never trigger full-file SHA-256 hashing.
	if _, saveErr := b.lib.SaveItemMetadataOnly(meta.ItemDir, meta); saveErr != nil {
		stats.saveFailed++
		if itemHealedWeiboBlockedCardCover {
			stats.weiboBlockedCardCoverSaveFailed++
		}
		b.writeLogLine("WARN", fmt.Sprintf("self-heal startup save item failed (site=%s kind=%s)", meta.Site, meta.Kind))
		return true
	}
	stats.mediaIDBackfilled += itemMediaIDBackfilled
	stats.mediaIDNeedsRecheck += itemMediaIDNeedsRecheck
	stats.biliTextHistoryBackfilled += itemBiliTextHistoryBackfilled
	stats.biliTextHistoryFromFeed += itemBiliTextHistoryFromFeed
	stats.biliTextHistoryFromHistory += itemBiliTextHistoryFromHistory
	stats.stockBiliProbedReleasedGateC += itemStockBiliProbedReleasedGateC
	if itemHealedWeiboBlockedCardCover {
		stats.weiboBlockedCardCoverHealed++
		if b.dl != nil {
			for _, pt := range partialWeiboTasksByKey[strings.ToLower(strings.TrimSpace(meta.ItemKey))] {
				resolved, rErr := b.dl.ResolveHealedPartialTask(pt.TaskID, true)
				if rErr != nil {
					stats.weiboBlockedCardCoverSaveFailed++
					b.writeLogLine("WARN", "self-heal weibo_blocked_card_cover_v1 resolve partial task failed")
					continue
				}
				if resolved {
					stats.weiboBlockedCardCoverTasks++
				}
			}
		}
	}
	if seedStockBiliProbed {
		*stockBiliProbedCands = append(*stockBiliProbedCands, meta)
	}
	return true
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

func markMediaFileLocallyModifiedIfUnset(meta *library.ItemMetadata, relPath string) bool {
	if meta == nil {
		return false
	}
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(relPath)))
	changed := false
	for i := range meta.Media {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.Media[i].Path))) == norm {
			if !meta.Media[i].LocallyModified {
				meta.Media[i].LocallyModified = true
				changed = true
			}
		}
	}
	return changed
}

func hashFileSHA256SelfHeal(ctx context.Context, fullPath string) (string, error) {
	if ctx != nil && ctx.Err() != nil {
		return "", ctx.Err()
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, selfHealHashChunkSize)
	for {
		if ctx != nil && ctx.Err() != nil {
			return "", ctx.Err()
		}
		n, rErr := f.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if rErr == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if rErr != nil {
			return "", rErr
		}
	}
}

func hasMissingRecordForItem(records []library.MissingRecord, itemRel string) bool {
	norm := strings.ToLower(strings.TrimSpace(filepath.ToSlash(itemRel)))
	for i := range records {
		if strings.ToLower(strings.TrimSpace(filepath.ToSlash(records[i].Item))) == norm {
			return true
		}
	}
	return false
}

func upsertMissingRecord(records []library.MissingRecord, itemRel, reason string) []library.MissingRecord {
	norm := strings.ToLower(strings.TrimSpace(filepath.ToSlash(itemRel)))
	for i := range records {
		if strings.ToLower(strings.TrimSpace(filepath.ToSlash(records[i].Item))) == norm {
			if strings.TrimSpace(records[i].Reason) == "" {
				records[i].Reason = reason
			}
			return records
		}
	}
	return append(records, library.MissingRecord{Item: itemRel, Reason: reason})
}

func removeMissingRecordByItem(records []library.MissingRecord, itemRel string) []library.MissingRecord {
	if len(records) == 0 {
		return nil
	}
	norm := strings.ToLower(strings.TrimSpace(filepath.ToSlash(itemRel)))
	out := make([]library.MissingRecord, 0, len(records))
	for _, r := range records {
		if strings.ToLower(strings.TrimSpace(filepath.ToSlash(r.Item))) == norm {
			continue
		}
		out = append(out, r)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func probeImageForAdopt(
	meta library.ItemMetadata,
	mf library.ManifestFile,
	fullPath string,
	actualBytes int64,
	actualSHA string,
) (adoptedMediaProbe, bool) {
	if mf.Role == "" {
		mf.Role = "image"
	}
	probe, ok := download.ProbeOnDiskMedia(context.Background(), meta, mf, fullPath, actualBytes, actualSHA)
	if !ok {
		return adoptedMediaProbe{}, false
	}
	return adoptedProbeFromDownload(probe), true
}

func applyAdoptedMediaProbe(meta *library.ItemMetadata, relPath string, probe adoptedMediaProbe) {
	applyLocalMediaProbe(meta, relPath, probe.toDownloadProbe(), false)
}

func applyLocalMediaProbe(meta *library.ItemMetadata, relPath string, probe download.LocalMediaProbe, markLocallyModified bool) {
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(relPath)))
	durSec := int(math.Round(probe.DurationSec))

	for i := range meta.Media {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.Media[i].Path))) == norm {
			meta.Media[i].Bytes = probe.Bytes
			meta.Media[i].SHA256 = probe.SHA256
			if markLocallyModified {
				meta.Media[i].LocallyModified = true
			}
			if probe.Width > 0 {
				meta.Media[i].Width = probe.Width
			}
			if probe.Height > 0 {
				meta.Media[i].Height = probe.Height
			}
			if durSec > 0 {
				meta.Media[i].Duration = durSec
			}
		}
	}
	for i := range meta.Parts {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.Parts[i].File))) == norm {
			if probe.Width > 0 {
				meta.Parts[i].Video.Width = probe.Width
			}
			if probe.Height > 0 {
				meta.Parts[i].Video.Height = probe.Height
			}
			if probe.Bitrate > 0 {
				meta.Parts[i].Video.Bitrate = probe.Bitrate
			}
			if probe.FPS > 0 {
				meta.Parts[i].Video.FrameRate = strconv.Itoa(probe.FPS)
			}
			if probe.Codec != "" {
				meta.Parts[i].Video.Codecs = probe.Codec
			}
			if durSec > 0 {
				meta.Parts[i].Duration = durSec
			}
		}
	}
	if meta.DouyinVideo != nil && strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.DouyinVideo.File))) == norm {
		if probe.Width > 0 {
			meta.DouyinVideo.Width = probe.Width
		}
		if probe.Height > 0 {
			meta.DouyinVideo.Height = probe.Height
		}
		if probe.Bitrate > 0 {
			meta.DouyinVideo.Bitrate = probe.Bitrate
		}
		if probe.FPS > 0 {
			meta.DouyinVideo.FPS = probe.FPS
		}
		if probe.Codec != "" {
			meta.DouyinVideo.Codec = probe.Codec
		}
	}
	for i := range meta.NotePages {
		np := &meta.NotePages[i]
		matchImage := strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Image))) == norm
		matchCover := strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Cover))) == norm
		matchVideo := strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Video))) == norm
		matchMotion := strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.Motion))) == norm
		matchVideoInfo := np.VideoInfo != nil && strings.ToLower(filepath.ToSlash(strings.TrimSpace(np.VideoInfo.File))) == norm

		// NotePageRecord.Width/Height stores the primary slot's dimensions:
		//   - mixed video page (np.Video != ""): video resolution, NOT cover dims
		//   - live photo page (np.Image != "" && np.Motion != ""): still image dims,
		//     while motion clip dims live in np.VideoInfo
		//   - cover-only page (np.Video == "" && np.Image == ""): cover dims
		if matchImage || (matchCover && strings.TrimSpace(np.Video) == "" && strings.TrimSpace(np.Image) == "") {
			if probe.Width > 0 {
				np.Width = probe.Width
			}
			if probe.Height > 0 {
				np.Height = probe.Height
			}
		}
		if matchVideo || matchMotion || matchVideoInfo {
			if matchVideo || ((matchMotion || matchVideoInfo) && strings.TrimSpace(np.Image) == "") {
				if probe.Width > 0 {
					np.Width = probe.Width
				}
				if probe.Height > 0 {
					np.Height = probe.Height
				}
			}
			if durSec > 0 {
				np.Duration = durSec
			}
			if np.VideoInfo != nil {
				if probe.Width > 0 {
					np.VideoInfo.Width = probe.Width
				}
				if probe.Height > 0 {
					np.VideoInfo.Height = probe.Height
				}
				if probe.Bitrate > 0 {
					np.VideoInfo.Bitrate = probe.Bitrate
				}
				if probe.FPS > 0 {
					np.VideoInfo.FPS = probe.FPS
				}
				if probe.Codec != "" {
					np.VideoInfo.Codec = probe.Codec
				}
			}
		}
	}
	if meta.Live != nil {
		for i := range meta.Live.Segments {
			if strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.Live.Segments[i].File))) == norm {
				meta.Live.Segments[i].Bytes = probe.Bytes
				meta.Live.Segments[i].SHA256 = probe.SHA256
				if probe.Width > 0 {
					meta.Live.Segments[i].Width = probe.Width
				}
				if probe.Height > 0 {
					meta.Live.Segments[i].Height = probe.Height
				}
				if probe.DurationSec > 0 {
					meta.Live.Segments[i].DurationSec = probe.DurationSec
				}
				if probe.Codec != "" {
					meta.Live.Segments[i].Codec = probe.Codec
				}
			}
		}
	}
}
