package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// Reuse the offline startup scan. Only the normal paced queue contacts sites.
// A cancelled or removed queue must not be recreated at the next startup.
func (b *Backend) seedStandardBackfill(ctx context.Context, items []library.ItemMetadata) {
	if b.profile == ProfileRemote || b.queue == nil || b.selfHeal == nil {
		return
	}
	b.queue.mu.Lock()
	started := b.queue.started
	b.queue.mu.Unlock()
	if !started {
		return
	}
	counts := make(map[site.ID]int)
	for _, m := range items {
		if !backfillResource(m) || library.IsAutoRecheckSkipped(m) {
			continue
		}
		if needsStandardBackfill(m) {
			counts[site.ID(m.Site)]++
		}
	}
	for _, sid := range site.All() {
		if ctx.Err() != nil {
			return
		}
		marker := fmt.Sprintf("backfill_%s_v%d", sid, library.SiteCacheStandardVersion(string(sid), "dynamic"))
		if b.selfHeal.hasMarker(marker) {
			continue
		}
		if total := counts[sid]; total > 0 {
			if _, err := b.enqueueBackfill(sid, total, backfillPhaseSiteStandard, nil, true); err != nil {
				b.logError("backfill.seed", err)
				continue
			}
		}
		if err := b.selfHeal.markCompleted(marker, map[string]int{"candidates": counts[sid]}); err != nil {
			b.logError("backfill.marker", err)
		}
	}
}

func backfillCoolingDown(m library.ItemMetadata, now time.Time) bool {
	if m.RecheckedStandardVersion < library.SiteCacheStandardVersion(m.Site, m.Kind) {
		return false
	}
	last := latestCheckedTime(m.RecheckedAt)
	if m.Site == string(site.Bilibili) && m.Kind == "video" && !library.NeedsCompletion(m) {
		last = latestCheckedTime(m.RecheckedAt, m.UpgradeCheckedAt)
	}
	return !last.IsZero() && now.Before(last.Add(bilibiliRecheckCooldown))
}

// A processed key lasts one queue run. Re-read the manifest under its write
// lock before carrying any decision into a later run. Never promote coverage
// merely because the downloader produced a usable partial item.
func (b *Backend) settleBackfill(ctx context.Context, key string, permanent bool) {
	if b == nil || b.dl == nil || b.lib == nil || key == "" || ctx.Err() != nil {
		return
	}
	unlock, err := b.dl.LockItem(ctx, key)
	if err != nil {
		return
	}
	defer unlock()
	m, ok, err := b.lib.GetItemMetaOnly(key)
	if err != nil || !ok || m.ItemDir == "" || !backfillResource(m) || library.IsAutoRecheckSkipped(m) {
		return
	}
	if _, err := os.Stat(filepath.Join(m.ItemDir, b.lib.ManifestFileName())); err != nil {
		return
	}
	std := library.SiteCacheStandardVersion(m.Site, m.Kind)
	if m.CacheStandardVersion >= std && !library.NeedsCompletion(m) && !library.WeiboNeedsNoWMBackfill(m, b.weiboRemoveWatermarkEnabled()) {
		return
	}
	m.RecheckedStandardVersion = std
	if permanent || m.Site == string(site.Weibo) && allMissingAreWeiboUnavailable(m.Missing) {
		m.SkipAutoRecheck = true
		m.SkipAutoRecheckVersion = std
	}
	m.RecheckedAt = b.backfillClockNow().UTC().Format(time.RFC3339)
	if _, err = b.lib.SaveItemMetadataOnly(m.ItemDir, m); err != nil {
		b.logError("backfill.settle", err)
	}
}

func needsStandardBackfill(m library.ItemMetadata) bool {
	return m.CacheStandardVersion < library.SiteCacheStandardVersion(m.Site, m.Kind) || library.NeedsCompletion(m)
}

func backfillResource(m library.ItemMetadata) bool {
	return (m.Status == "complete" || m.Status == "partial") && m.Kind != "live" && !m.IsArchivedSnapshot() && !m.IsSyntheticLocal()
}

func backfillItemKeys(items []library.ItemMetadata) []string {
	keys := make([]string, len(items))
	for i, m := range items {
		keys[i] = m.ItemKey
	}
	return keys
}

// Once only individual detail requests remain, keep keys, not entire manifests.
// Re-read the next item and one lookahead for last-item completion. On restart
// the persisted processed set filters a fresh snapshot.
func (b *Backend) standardDetailWindow(sid site.ID, processed map[string]bool, pending *[]string) ([]library.ItemMetadata, error) {
	if *pending == nil {
		items, err := b.scanSiteBackfillCandidates(sid, processed)
		if err != nil {
			return nil, err
		}
		*pending = backfillItemKeys(items)
	}
	var next []library.ItemMetadata
	for _, key := range *pending {
		if !processed[key] {
			m, ok, err := b.lib.GetItemMetaOnly(key)
			if err != nil {
				return nil, err
			}
			if ok && backfillResource(m) && needsStandardBackfill(m) &&
				!library.IsAutoRecheckSkipped(m) && !backfillCoolingDown(m, b.backfillClockNow()) {
				next = append(next, m)
				if len(next) == 2 {
					break
				}
			}
		}
		if len(next) == 0 {
			*pending = (*pending)[1:]
		}
	}
	return next, nil
}
