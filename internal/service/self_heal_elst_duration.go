package service

import (
	"context"
	"fmt"
	"math"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
)

var (
	reElstDurationChangeSummary     = regexp.MustCompile(`(?:视频|音频)时长变更[（(]\s*(\d+)s\s*->\s*(\d+)s\s*[）)]`)
	reWeiboVideoDurationOnlySummary = regexp.MustCompile(`源站微博视频时长变更为\s*(\d+)\s*秒`)
)

// mp4ElstDurationBackfillPass is a one-time Phase 2A offline stock self-heal
// pass (#479): it inspects progressive MP4 container headers (read-only, zero
// network, zero media file rewrites) to repair stored durations inflated by
// edit-list (elst) pre-roll offsets, and then dismisses pending duration-change
// conflicts whose remote SHA-256 fingerprint matches the repaired local item
// exactly.
type mp4ElstDurationBackfillPass struct {
	repaired   int
	saveFailed int
}

func (p *mp4ElstDurationBackfillPass) Marker() string {
	return selfHealMarkerMP4ElstDurationBackfillV1
}

func (p *mp4ElstDurationBackfillPass) Enabled(*Backend) bool {
	return true
}

func (p *mp4ElstDurationBackfillPass) Prepare(context.Context, *Backend) error {
	return nil
}

func (p *mp4ElstDurationBackfillPass) Eligible(meta library.ItemMetadata, _ time.Time) bool {
	return itemEligibleForMP4ElstDurationBackfill(meta)
}

func (p *mp4ElstDurationBackfillPass) Apply(
	ctx context.Context,
	_ *Backend,
	meta *library.ItemMetadata,
	itemCtx stockMetadataHealItemContext,
) stockMetadataHealApplyResult {
	if meta == nil || strings.TrimSpace(meta.ItemDir) == "" {
		return stockMetadataHealApplyResult{}
	}
	changed := false
	for i := range meta.Media {
		if ctx != nil && ctx.Err() != nil {
			return stockMetadataHealApplyResult{}
		}
		mf := meta.Media[i]
		if !isProgressiveMP4Candidate(mf) {
			continue
		}
		cleanRel := normalizeSlashRel(mf.Path)
		isPrimary := isPrimaryMediaFileForDuration(meta, cleanRel)
		if !mediaFileHasPositiveStoredDuration(meta, mf, cleanRel, isPrimary) {
			continue
		}
		fullPath, err := library.ResolveItemPath(meta.ItemDir, mf.Path)
		if err != nil {
			continue
		}
		sum, err := download.InspectMP4StructureContext(ctx, fullPath)
		if err != nil || !sum.HasMediaElst || sum.DurationSec <= 0 || sum.RawDurationSec <= 0 {
			continue
		}
		presDur := int(math.Round(sum.DurationSec))
		rawDur := int(math.Round(sum.RawDurationSec))
		if presDur <= 0 || rawDur <= 0 || presDur == rawDur {
			continue
		}
		if durationMatchesInflatedRaw(meta.Media[i].Duration, rawDur, presDur) {
			meta.Media[i].Duration = presDur
			changed = true
		}
		if isPrimary && durationMatchesInflatedRaw(meta.Duration, rawDur, presDur) {
			meta.Duration = presDur
			changed = true
		}
		for j := range meta.NotePages {
			pg := &meta.NotePages[j]
			if (pg.Video != "" && normalizeSlashRel(pg.Video) == cleanRel) ||
				(pg.Motion != "" && normalizeSlashRel(pg.Motion) == cleanRel) {
				if durationMatchesInflatedRaw(pg.Duration, rawDur, presDur) {
					pg.Duration = presDur
					changed = true
				}
			}
		}
	}
	if !changed {
		return stockMetadataHealApplyResult{}
	}
	meta.RepairRecords = append(meta.RepairRecords, library.ItemRepairRecord{
		At:     itemCtx.NowRFC3339,
		Action: "fixed_elst_duration",
		Reason: "启动自愈已按 MP4 编辑列表（elst）修正媒体播放时长",
	})
	return stockMetadataHealApplyResult{
		Changed: true,
		OnCommitted: func(context.Context, *Backend, library.ItemMetadata) {
			p.repaired++
		},
		OnSaveFailed: func(context.Context, *Backend) {
			p.saveFailed++
		},
	}
}

func (p *mp4ElstDurationBackfillPass) Finalize(ctx context.Context, b *Backend) stockMetadataHealOutcome {
	if ctx != nil && ctx.Err() != nil {
		return stockMetadataHealOutcome{MarkDone: false}
	}
	resolved := b.dismissElstDurationConflicts()
	return buildSelfHealSummaryOutcome(
		p.Marker(),
		true,
		map[string]int{"repaired": p.repaired, "conflictsResolved": resolved},
		fmt.Sprintf("repaired=%d conflictsResolved=%d", p.repaired, resolved),
		p.saveFailed,
	)
}

func itemEligibleForMP4ElstDurationBackfill(meta library.ItemMetadata) bool {
	if isLiveSelfHealItem(meta) ||
		meta.Status == "recording" ||
		meta.IsArchivedSnapshot() ||
		meta.IsSyntheticLocal() ||
		strings.TrimSpace(meta.ItemDir) == "" ||
		len(meta.Parts) > 0 {
		return false
	}
	hasCandidate := false
	hasPositiveDur := meta.Duration > 0
	for _, mf := range meta.Media {
		if isProgressiveMP4Candidate(mf) {
			hasCandidate = true
			if mf.Duration > 0 {
				hasPositiveDur = true
			}
		}
	}
	if !hasCandidate {
		return false
	}
	if !hasPositiveDur {
		for _, pg := range meta.NotePages {
			if pg.Duration > 0 {
				hasPositiveDur = true
				break
			}
		}
	}
	return hasPositiveDur
}

func isProgressiveMP4Candidate(mf library.MediaFile) bool {
	rel := strings.TrimSpace(mf.Path)
	if rel == "" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(mf.Role)) {
	case "", "video", "motion", "audio", "music":
	default:
		return false
	}
	switch strings.ToLower(path.Ext(rel)) {
	case ".mp4", ".m4v", ".mov", ".m4a":
		return true
	default:
		return false
	}
}

func normalizeSlashRel(rel string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	if trimmed == "" {
		return ""
	}
	return path.Clean(trimmed)
}

func isPrimaryMediaFileForDuration(meta *library.ItemMetadata, cleanRel string) bool {
	if meta == nil || cleanRel == "" {
		return false
	}
	if meta.DouyinVideo != nil && normalizeSlashRel(meta.DouyinVideo.File) == cleanRel {
		return true
	}
	if meta.Music != nil && normalizeSlashRel(meta.Music.File) == cleanRel {
		return true
	}
	if cleanRel == "video.mp4" || cleanRel == "audio.m4a" {
		return true
	}
	if len(meta.NotePages) == 1 && meta.Duration > 0 && normalizeSlashRel(meta.NotePages[0].Video) == cleanRel {
		return true
	}
	return false
}

func mediaFileHasPositiveStoredDuration(meta *library.ItemMetadata, mf library.MediaFile, cleanRel string, isPrimary bool) bool {
	if mf.Duration > 0 || (isPrimary && meta.Duration > 0) {
		return true
	}
	for _, pg := range meta.NotePages {
		if pg.Duration > 0 &&
			((pg.Video != "" && normalizeSlashRel(pg.Video) == cleanRel) ||
				(pg.Motion != "" && normalizeSlashRel(pg.Motion) == cleanRel)) {
			return true
		}
	}
	return false
}

func durationMatchesInflatedRaw(stored, rawDur, presDur int) bool {
	if stored <= 0 || rawDur <= 0 || presDur <= 0 || presDur == rawDur || stored == presDur {
		return false
	}
	if stored == rawDur {
		return true
	}
	return absInt(stored-rawDur) <= 1 && absInt(stored-presDur) >= 2
}

func parseDurationConflictRemoteSec(remoteSummary string) (int, bool) {
	if m := reElstDurationChangeSummary.FindStringSubmatch(remoteSummary); len(m) == 3 {
		if rem, err := strconv.Atoi(m[2]); err == nil && rem > 0 {
			return rem, true
		}
	}
	if m := reWeiboVideoDurationOnlySummary.FindStringSubmatch(remoteSummary); len(m) == 2 {
		if rem, err := strconv.Atoi(m[1]); err == nil && rem > 0 {
			return rem, true
		}
	}
	return 0, false
}

func localSingleMediaDurationSec(meta library.ItemMetadata) int {
	if meta.Duration > 0 {
		return meta.Duration
	}
	if len(meta.NotePages) == 1 && normalizeStoredNotePageKind(meta.NotePages[0].Kind, meta.NotePages[0].GIF) == "video" && meta.NotePages[0].Duration > 0 {
		return meta.NotePages[0].Duration
	}
	return 0
}

func matchesElstDurationConflictFingerprint(rec cacheConflictRecord, cur library.ItemMetadata, remoteDur int) bool {
	targetFP := strings.TrimSpace(rec.RemoteFingerprint)
	if targetFP == "" || remoteDur <= 0 {
		return false
	}
	siteID := strings.ToLower(strings.TrimSpace(firstNonEmpty(rec.Site, cur.Site)))
	kind := strings.ToLower(strings.TrimSpace(firstNonEmpty(rec.Kind, cur.Kind)))
	targetID := strings.TrimSpace(firstNonEmpty(rec.TargetID, cur.RawID))
	if siteID == "" || targetID == "" {
		return false
	}
	switch siteID {
	case "x", "weibo", "douyin":
	default:
		return false
	}

	localCopy := cur
	_, _ = library.DeriveMissingMediaIDs(&localCopy)

	var assets []string
	if len(localCopy.AssetIDs) > 0 {
		assets = localCopy.AssetIDs
	} else if mid := metaVideoMediaID(localCopy); mid != "" {
		assets = []string{mid}
	} else if len(localCopy.NotePages) == 1 {
		if tok := library.SanitizeMediaToken(localCopy.NotePages[0].MediaID); tok != "" {
			assets = []string{tok}
		}
	}

	var texts []string
	seenText := make(map[string]bool)
	addText := func(s string) {
		if !seenText[s] {
			seenText[s] = true
			texts = append(texts, s)
		}
		if library.IsSyntheticPlaceholderText(siteID, targetID, s) && !seenText[""] {
			seenText[""] = true
			texts = append(texts, "")
		}
	}
	addText(localCopy.Text)
	addText(localCopy.Desc)
	addText(library.EffectiveBodyText(localCopy))
	if siteID == "weibo" && kind == "video" {
		addText(localCopy.Title)
	}
	if siteID == "x" && len(localCopy.Thread) > 0 {
		for _, seg := range localCopy.Thread {
			if strings.TrimSpace(seg.ID) == targetID {
				addText(seg.Text)
				break
			}
		}
	}

	ec := max(0, localCopy.EditCount)
	isAudioOnly := localCopy.Music != nil && localCopy.DouyinVideo == nil && len(localCopy.NotePages) == 0
	for _, txt := range texts {
		if download.WorkConflictFingerprint(siteID, "video", targetID, assets, ec, 0, remoteDur, txt) == targetFP {
			return true
		}
		if isAudioOnly && download.WorkConflictFingerprint(siteID, "dynamic", targetID, assets, ec, 0, 0, txt) == targetFP {
			return true
		}
	}
	return false
}

// dismissElstDurationConflicts inspects pending media_changed conflicts whose
// summary reports a duration change and dismisses only those where:
//  1. the current (repaired) local duration no longer differs substantively
//     from the remote duration reported in the conflict summary, and
//  2. substituting that remote duration into the local item produces an exact
//     SHA-256 WorkConflictFingerprint match with rec.RemoteFingerprint.
//
// Any genuine conflict (different MediaID, edited text, different editCount,
// or substantive duration change) fails either check and remains untouched.
func (b *Backend) dismissElstDurationConflicts() int {
	if b == nil || b.profile == ProfileRemote || b.conflicts == nil || b.lib == nil {
		return 0
	}
	var keys []string
	sites := make(map[string]bool)
	for _, rec := range b.conflicts.pendingByReason(ConflictReasonMedia) {
		remoteDur, ok := parseDurationConflictRemoteSec(rec.RemoteSummary)
		if !ok {
			continue
		}
		cur, exists, err := b.lib.GetItem(rec.ItemKey)
		if err != nil || !exists {
			continue
		}
		localDur := localSingleMediaDurationSec(cur)
		if localDur <= 0 || download.DurationChangedSubstantively(localDur, remoteDur) {
			continue
		}
		if !matchesElstDurationConflictFingerprint(rec, cur, remoteDur) {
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
	b.logInfo(fmt.Sprintf("conflicts.dismissed_elst count=%d", len(keys)))
	if b.events != nil {
		batchSite := ""
		if len(sites) == 1 {
			for s := range sites {
				batchSite = s
			}
		}
		b.events.PublishSite(EventCacheConflictsChanged, batchSite, fmt.Sprintf("elst_duration_backfill:%d", len(keys)))
	}
	return len(keys)
}
