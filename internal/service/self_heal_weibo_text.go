package service

import (
	"context"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"time"
)

// Use independently parsed snapshots to repair the same historical revision.
// Missing evidence leaves the stored text intact until the standard recheck.
type weiboTextRepairPass struct {
	references map[string]library.ItemMetadata
}

func (*weiboTextRepairPass) Marker() string        { return "weibo_verified_text_v1" }
func (*weiboTextRepairPass) Enabled(*Backend) bool { return true }
func (p *weiboTextRepairPass) Prepare(ctx context.Context, b *Backend) error {
	p.references = map[string]library.ItemMetadata{}
	items, err := b.lib.ListItemsMetaOnlyBySite("weibo")
	if err != nil {
		return err
	}
	for _, meta := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if meta.ArchivedOf == "" {
			p.references[meta.RawID] = meta
		}
	}
	for _, rec := range b.conflicts.pendingByReason(ConflictReasonText) {
		if rec.Site != "weibo" || rec.StageDirName == "" {
			continue
		}
		meta, ok, err := b.lib.GetItem(rec.ItemKey)
		if err != nil || !ok {
			continue
		}
		manifest, err := download.ReadConflictStageManifest(meta.ItemDir, rec.StageDirName)
		if err == nil && manifest.RemoteFingerprint == rec.RemoteFingerprint && manifest.ItemKey == rec.ItemKey {
			p.references[meta.RawID] = manifest.Meta
		}
	}
	if b.wl != nil && b.wl.libStore != nil {
		cached, err := b.wl.libStore.ListItemsMetaOnlyBySite("weibo")
		if err != nil {
			return err
		}
		for _, meta := range cached {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			ref, ok := p.references[meta.RawID]
			if !ok {
				continue
			}
			unlock, err := b.wl.dl.LockItem(ctx, meta.ItemKey)
			if err != nil {
				return err
			}
			fresh, found, err := b.wl.libStore.GetItem(meta.ItemKey)
			if err == nil && found {
				if fixed, changed := library.RepairWeiboText(fresh, ref); changed {
					_, err = b.wl.libStore.SaveItemMetadataOnly(fresh.ItemDir, fixed)
				}
			}
			unlock()
			if err != nil {
				return err
			}
		}
	}
	return nil
}
func (*weiboTextRepairPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	return meta.Site == "weibo"
}
func (p *weiboTextRepairPass) Apply(_ context.Context, _ *Backend, meta *library.ItemMetadata, _ stockMetadataHealItemContext) stockMetadataHealApplyResult {
	ref, ok := p.references[meta.RawID]
	if !ok {
		return stockMetadataHealApplyResult{}
	}
	fixed, changed := library.RepairWeiboText(*meta, ref)
	if changed {
		*meta = fixed
	}
	return stockMetadataHealApplyResult{Changed: changed}
}
func (*weiboTextRepairPass) Finalize(_ context.Context, b *Backend) stockMetadataHealOutcome {
	b.reconcileLegacyInlineURLConflicts()
	return stockMetadataHealOutcome{MarkDone: true}
}
