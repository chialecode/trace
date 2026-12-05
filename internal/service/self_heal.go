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
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

type swapSelfHealStats struct {
	repaired                     int
	restored                     int
	adopted                      int
	quarantined                  int
	stillMissing                 int
	protectedStage               int
	saveFailed                   int
	localModified                int
	invalidKept                  int
	mediaIDBackfilled            int
	mediaIDNeedsRecheck          int
	biliTextHistoryBackfilled    int
	biliTextHistoryFromFeed      int
	biliTextHistoryFromHistory   int
	stockQualityRecheckBilibili  int
	stockQualityRecheckDouyin    int
	stockQualityRecheckWeibo     int
	stockQualityRecheckX         int
	stockBiliProbedRecheck       int
	stockBiliProbedReleasedGateC int
	stockDyWbRetryDouyin         int
	stockDyWbRetryWeibo          int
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
)

// runStartupSwapRecoveryAndSelfHeal runs offline startup swap recovery on every
// launch and the one-time stock self-heal scans (gated by self-heal.json markers
// "swap_recovery_v1", "hash_mismatch_local_modified_v1",
// "media_id_offline_backfill_v1", "bili_video_text_history_backfill_v1", and
// "stock_quality_recheck_seed_v1") strictly BEFORE download.Manager starts
// dispatching, while holding the same per-item lock used by download workers.
//
// Invariants:
//   - Strictly offline: zero network requests.
//   - Never deletes user files or unmatched swap leftovers (quarantines into
//     ".trace-quarantine-<ts>-<8hex>/" instead and records a Tasks › 待处理 notice).
//   - Never touches ".trace-stage-*" belonging to active or paused download tasks.
//   - Existing missing slots remain retryable (never faked complete).
//   - Emits sanitized diagnostic summaries containing counts only (no URLs/IDs/paths).
func (b *Backend) runStartupSwapRecoveryAndSelfHeal() {
	if b == nil || b.lib == nil {
		return
	}
	defer b.lib.SetDeferSwapRecovery(false)

	runSwapStockHeal := b.selfHeal != nil && !b.selfHeal.hasMarker(selfHealMarkerSwapV1)
	runLocalModStockHeal := b.selfHeal != nil && !b.selfHeal.hasMarker(selfHealMarkerHashMismatchLocalModifiedV1)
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
	needFullScan := runSwapStockHeal || runLocalModStockHeal || runMediaIDBackfillHeal || runBiliTextHistoryBackfill || runStockQualityRecheckSeed || runStockBiliProbedRecheckSeed || runStockDyWbRetryRecheckSeed

	items, err := b.lib.ListAllItemsMetaOnly()
	if err != nil {
		b.writeLogLine("WARN", "self-heal startup scan skipped: unable to enumerate library index")
		return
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

	now := time.Now().UTC()
	if b.selfHeal != nil && b.selfHeal.clock != nil {
		now = b.selfHeal.clock.Now().UTC()
	}

	var stats swapSelfHealStats
	var stockQualityCands map[site.ID][]library.ItemMetadata
	if runStockQualityRecheckSeed {
		stockQualityCands = make(map[site.ID][]library.ItemMetadata, 4)
	}
	var stockBiliProbedCands []library.ItemMetadata
	var stockDyWbRetryCands map[site.ID][]library.ItemMetadata
	if runStockDyWbRetryRecheckSeed {
		stockDyWbRetryCands = make(map[site.ID][]library.ItemMetadata, 2)
	}
	for _, meta := range items {
		if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" {
			continue
		}
		if !needFullScan && !library.HasInterruptedSwapDirs(meta.ItemDir) {
			continue
		}
		b.healSingleItemAtStartup(
			meta,
			runSwapStockHeal,
			runLocalModStockHeal,
			runMediaIDBackfillHeal,
			runBiliTextHistoryBackfill,
			runStockQualityRecheckSeed,
			runStockBiliProbedRecheckSeed,
			runStockDyWbRetryRecheckSeed,
			biliFeedTexts,
			biliHistoryTitles,
			stockQualityCands,
			&stockBiliProbedCands,
			stockDyWbRetryCands,
			now,
			&stats,
		)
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
		if !enqueueFailed && b.selfHeal != nil {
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
		if !enqueueFailed && b.selfHeal != nil {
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
		if !enqueueFailed && b.selfHeal != nil {
			totalSeeded := stats.stockDyWbRetryDouyin + stats.stockDyWbRetryWeibo
			_ = b.selfHeal.markCompleted(selfHealMarkerStockDyWbRetryRecheckSeedV1, map[string]int{
				"total":  totalSeeded,
				"douyin": stats.stockDyWbRetryDouyin,
				"weibo":  stats.stockDyWbRetryWeibo,
			})
		}
	}

	if runSwapStockHeal && b.selfHeal != nil {
		summaryCounts := map[string]int{
			"repaired":       stats.repaired,
			"restored":       stats.restored,
			"adopted":        stats.adopted,
			"quarantined":    stats.quarantined,
			"stillMissing":   stats.stillMissing,
			"protectedStage": stats.protectedStage,
		}
		if stats.saveFailed > 0 {
			summaryCounts["saveFailed"] = stats.saveFailed
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerSwapV1, summaryCounts)
	}
	if runLocalModStockHeal && b.selfHeal != nil {
		localModCounts := map[string]int{
			"markedLocallyModified": stats.localModified,
			"invalidPreserved":      stats.invalidKept,
		}
		if stats.saveFailed > 0 {
			localModCounts["saveFailed"] = stats.saveFailed
		}
		_ = b.selfHeal.markCompleted(selfHealMarkerHashMismatchLocalModifiedV1, localModCounts)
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

	if runSwapStockHeal || stats.repaired > 0 || stats.quarantined > 0 || stats.stillMissing > 0 || stats.protectedStage > 0 || stats.saveFailed > 0 {
		if stats.saveFailed > 0 {
			b.writeLogLine("WARN", fmt.Sprintf(
				"self-heal swap_recovery_v1 summary: fullScan=%t repaired=%d restored=%d adopted=%d quarantined=%d stillMissing=%d protectedStages=%d saveFailed=%d",
				runSwapStockHeal, stats.repaired, stats.restored, stats.adopted, stats.quarantined, stats.stillMissing, stats.protectedStage, stats.saveFailed,
			))
		} else {
			b.logInfo(fmt.Sprintf(
				"self-heal swap_recovery_v1 summary: fullScan=%t repaired=%d restored=%d adopted=%d quarantined=%d stillMissing=%d protectedStages=%d",
				runSwapStockHeal, stats.repaired, stats.restored, stats.adopted, stats.quarantined, stats.stillMissing, stats.protectedStage,
			))
		}
	}
	if runLocalModStockHeal {
		if stats.saveFailed > 0 {
			b.writeLogLine("WARN", fmt.Sprintf(
				"self-heal hash_mismatch_local_modified_v1 summary: markedLocallyModified=%d invalidPreserved=%d saveFailed=%d",
				stats.localModified, stats.invalidKept, stats.saveFailed,
			))
		} else {
			b.logInfo(fmt.Sprintf(
				"self-heal hash_mismatch_local_modified_v1 summary: markedLocallyModified=%d invalidPreserved=%d",
				stats.localModified, stats.invalidKept,
			))
		}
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
}

func (b *Backend) healSingleItemAtStartup(
	indexed library.ItemMetadata,
	runSwapStockHeal bool,
	runLocalModStockHeal bool,
	runMediaIDBackfillHeal bool,
	runBiliTextHistoryBackfill bool,
	runStockQualityRecheckSeed bool,
	runStockBiliProbedRecheckSeed bool,
	runStockDyWbRetryRecheckSeed bool,
	biliFeedTexts map[string]library.FeedTextSnapshot,
	biliHistoryTitles map[string]string,
	stockQualityCands map[site.ID][]library.ItemMetadata,
	stockBiliProbedCands *[]library.ItemMetadata,
	stockDyWbRetryCands map[site.ID][]library.ItemMetadata,
	now time.Time,
	stats *swapSelfHealStats,
) {
	if b.dl != nil {
		unlock, lErr := b.dl.LockItem(context.Background(), indexed.ItemKey)
		if lErr != nil {
			return
		}
		defer unlock()
	}

	meta := indexed
	if fresh, ok, err := b.lib.GetItemMetaOnly(indexed.ItemKey); err == nil && ok {
		meta = fresh
	}
	if strings.TrimSpace(meta.ItemDir) == "" || meta.Status == "recording" {
		return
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

	nowStr := now.UTC().Format(time.RFC3339)
	metaChanged := false
	itemRestored := 0
	itemAdopted := 0
	itemStillMissing := 0
	itemLocalModified := 0
	itemInvalidKept := 0

	// 1. Recover .trace-prev-* / unowned .trace-stage-* without deleting unmatched files.
	if library.HasInterruptedSwapDirs(meta.ItemDir) {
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
	}

	// 2 & 3. One-time stock self-heal passes (swap_recovery_v1 & hash_mismatch_local_modified_v1):
	// inspect registered files for missing files and SHA-256 mismatches (offline,
	// never deleting user files, never run on remote moved-file mode).
	itemHasStillMissing := false
	if (runSwapStockHeal || runLocalModStockHeal) && !b.lib.AllowMovedFiles() {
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
			liveFull, pErr := library.ResolveItemPath(meta.ItemDir, mf.Path)
			if pErr != nil {
				continue
			}
			info, sErr := os.Lstat(liveFull)
			if os.IsNotExist(sErr) {
				itemHasStillMissing = true
				if runSwapStockHeal {
					itemStillMissing++
					meta.Missing = upsertMissingRecord(meta.Missing, mf.Path, library.SwapLostMissingReason)
					meta.Status = "missing_files"
					meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
						At:     nowStr,
						Action: "marked_missing",
						Path:   mf.Path,
						Reason: library.SwapLostMissingReason,
					})
					metaChanged = true
				}
				continue
			}
			if sErr != nil || library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() {
				continue
			}

			actualBytes := info.Size()
			actualSHA, hErr := hashFileSHA256SelfHeal(liveFull)
			if hErr != nil {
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
			probe, valid := download.ProbeOnDiskMedia(context.Background(), meta, mf, liveFull, actualBytes, actualSHA)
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
				if runSwapStockHeal {
					itemStillMissing++
					meta.Missing = upsertMissingRecord(meta.Missing, mf.Path, swapSelfHealInvalidMediaReason)
					meta.Status = "missing_files"
					meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
						At:     nowStr,
						Action: "marked_missing",
						Path:   mf.Path,
						Reason: swapSelfHealInvalidMediaReason,
					})
					metaChanged = true
				} else {
					beforeLen := len(meta.Missing)
					meta.Missing = upsertMissingRecord(meta.Missing, mf.Path, swapSelfHealInvalidMediaReason)
					if meta.Status != "missing_files" || len(meta.Missing) != beforeLen {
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
		}
	}

	// 4. One-time stock offline media-ID backfill for Douyin/Weibo/X (#295):
	// derive missing MediaID/AssetIDs from legacy Media[].Source with zero
	// network requests and never deleting files; mark un-derivable items
	// NeedsMediaIDBackfill=true so automatic paths protect local files until
	// the next recheck fills IDs.
	itemMediaIDBackfilled := 0
	itemMediaIDNeedsRecheck := 0
	if runMediaIDBackfillHeal &&
		library.IsMediaIDProtectedSite(meta.Site) &&
		meta.Kind != "live" &&
		!meta.IsArchivedSnapshot() &&
		!meta.IsSyntheticLocal() {
		hasTrackableMedia := (meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "") ||
			len(meta.NotePages) > 0 ||
			library.ItemHasMissingMediaIDs(meta)
		if hasTrackableMedia {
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
	}

	// 5. One-time stock offline Bilibili video text-history backfill (#294):
	// recover authentic historical titles/descriptions from library.db feed_items
	// and history.json without network requests or deleting any files.
	metadataOnlyChanged := false
	itemBiliTextHistoryBackfilled := 0
	itemBiliTextHistoryFromFeed := 0
	itemBiliTextHistoryFromHistory := 0
	itemStockBiliProbedReleasedGateC := 0
	if runBiliTextHistoryBackfill &&
		!b.lib.AllowMovedFiles() &&
		strings.EqualFold(strings.TrimSpace(meta.Site), "bilibili") &&
		meta.Kind == "video" &&
		!meta.IsArchivedSnapshot() &&
		!meta.IsSyntheticLocal() {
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
			if !metaChanged {
				metadataOnlyChanged = true
			}
			metaChanged = true
		}
	}

	// 6. One-time stock delayed quality recheck seeding (#297): offline scan of
	// items cached within 72h of publish and never quality-rechecked (zero
	// network requests, never mutates or deletes media files).
	if runStockQualityRecheckSeed && stockQualityCands != nil && itemDelayedQualityRecheckDue(meta, now) {
		sid := site.ID(strings.ToLower(strings.TrimSpace(meta.Site)))
		if sid.Valid() {
			stockQualityCands[sid] = append(stockQualityCands[sid], meta)
		}
	}

	// 7. One-time stock Bilibili pre-72h ProbedAt recheck seeding (#298):
	// offline scan of Bilibili videos past PubTs + 72h whose Available.ProbedAt
	// is missing or < PubTs + 72h with no explicit post-72h QualityRecheckedAt.
	// Releases stale Gate C cooldown once (Gate B is already released by
	// ProbedAt < PubTs + 72h) and enqueues into the shared quality_recheck queue.
	seedStockBiliProbed := false
	if runStockBiliProbedRecheckSeed && stockBiliProbedCands != nil && itemNeedsBilibiliStockProbedRecheck(meta, now) {
		if clearStaleBilibiliRecheckCooldown(&meta) {
			itemStockBiliProbedReleasedGateC++
			if !metaChanged {
				metadataOnlyChanged = true
			}
			metaChanged = true
		}
		seedStockBiliProbed = true
	}

	// 8. One-time stock Douyin OriginalState / Weibo Checked* legacy release (#299):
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

	if !metaChanged {
		stats.invalidKept += itemInvalidKept
		stats.mediaIDNeedsRecheck += itemMediaIDNeedsRecheck
		if seedStockBiliProbed {
			*stockBiliProbedCands = append(*stockBiliProbedCands, meta)
		}
	} else {
		if metadataOnlyChanged {
			if _, saveErr := b.lib.SaveItemMetadataOnly(meta.ItemDir, meta); saveErr != nil {
				stats.saveFailed++
				b.writeLogLine("WARN", fmt.Sprintf("self-heal startup save item failed (site=%s kind=%s)", meta.Site, meta.Kind))
				return
			}
		} else {
			if !itemHasStillMissing && len(meta.Missing) == 0 && meta.Status == "missing_files" {
				meta.Status = "complete"
			}
			if _, saveErr := b.lib.SaveItem(meta.ItemDir, meta); saveErr != nil {
				stats.saveFailed++
				b.writeLogLine("WARN", fmt.Sprintf("self-heal startup save item failed (site=%s kind=%s)", meta.Site, meta.Kind))
				return
			}
		}
		stats.restored += itemRestored
		stats.adopted += itemAdopted
		stats.repaired += itemRestored + itemAdopted
		stats.stillMissing += itemStillMissing
		stats.localModified += itemLocalModified
		stats.invalidKept += itemInvalidKept
		stats.mediaIDBackfilled += itemMediaIDBackfilled
		stats.mediaIDNeedsRecheck += itemMediaIDNeedsRecheck
		stats.biliTextHistoryBackfilled += itemBiliTextHistoryBackfilled
		stats.biliTextHistoryFromFeed += itemBiliTextHistoryFromFeed
		stats.biliTextHistoryFromHistory += itemBiliTextHistoryFromHistory
		stats.stockBiliProbedReleasedGateC += itemStockBiliProbedReleasedGateC
		if seedStockBiliProbed {
			*stockBiliProbedCands = append(*stockBiliProbedCands, meta)
		}
	}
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

func hashFileSHA256SelfHeal(fullPath string) (string, error) {
	f, err := os.Open(fullPath)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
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
