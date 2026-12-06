package library

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/site"
)

// UpgradeCandidates returns up to 50 cached Bilibili video items ordered by
// oldest UpgradeCheckedAt first (FR-CACHE-006), querying all indexed videos
// directly without scanning disk for non-returned items.
func (s *Store) UpgradeCandidates(limit int) ([]ItemMetadata, error) {
	if limit <= 0 || limit > 50 {
		limit = 50
	}
	s.mu.RLock()
	allowMoved := s.allowMovedFiles
	rows, err := s.db.Query(`
		SELECT json_data, item_dir, status, total_bytes, upgrade_available, upgrade_hint
		FROM library_items
		WHERE site = 'bilibili' AND kind = 'video'
			AND ` + notArchivedSnapshotSQL + `
			AND ` + notSyntheticLocalSQL + `
			AND NOT ` + pausedAutoRecheckActiveSQL() + `
	`)
	if err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	var items []ItemMetadata
	for rows.Next() {
		var jsonStr, itemDir, status, upHint string
		var totalBytes int64
		var upAvail int
		if err := rows.Scan(&jsonStr, &itemDir, &status, &totalBytes, &upAvail, &upHint); err != nil {
			_ = rows.Close()
			s.mu.RUnlock()
			return nil, err
		}
		meta, err := ParseItemMetadata([]byte(jsonStr))
		if err != nil {
			continue
		}
		meta.ItemDir = itemDir
		meta.Status = status
		meta.TotalBytes = totalBytes
		meta.UpgradeAvailable = upAvail == 1
		meta.UpgradeHint = upHint
		if meta.IsSyntheticLocal() || IsAutoRecheckSkipped(meta) {
			continue
		}
		items = append(items, meta)
	}
	rowErr := rows.Err()
	_ = rows.Close()
	s.mu.RUnlock()
	if rowErr != nil {
		return nil, rowErr
	}
	sort.SliceStable(items, func(i, j int) bool {
		ti, _ := time.Parse(time.RFC3339, items[i].UpgradeCheckedAt)
		tj, _ := time.Parse(time.RFC3339, items[j].UpgradeCheckedAt)
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return items[i].PubTs < items[j].PubTs
	})
	if len(items) > limit {
		items = items[:limit]
	}
	if !allowMoved {
		for i := range items {
			refreshItemFileState(&items[i])
		}
	}
	return items, nil
}

// CheckUpgradeKeys probes the given video keys (or all candidates if keys is empty) for quality upgrades.
// When force is false, items checked within the last 24 hours are skipped without network requests (FR-CACHE-006).
func (s *Store) CheckUpgradeKeys(ctx context.Context, client site.PlayURLProvider, keys []string, force bool, opts site.PlaySelectionOptions) ([]ItemMetadata, error) {
	if site.IsNilClient(client) {
		return nil, fmt.Errorf("library: bilibili client is nil")
	}

	var candidates []ItemMetadata
	if len(keys) == 0 {
		var err error
		candidates, err = s.UpgradeCandidates(50)
		if err != nil {
			return nil, err
		}
	} else {
		for _, k := range keys {
			m, ok, err := s.GetItem(k)
			if err != nil {
				return nil, &site.Error{Kind: site.ErrKindStorage, Message: "读取缓存记录失败", Err: err}
			}
			if ok && m.Kind == "video" && !m.IsArchivedSnapshot() && !m.IsSyntheticLocal() {
				candidates = append(candidates, m)
			}
		}
	}

	var upgradable []ItemMetadata
	now := time.Now().UTC()
	nowStr := now.Format(time.RFC3339)

	for _, meta := range candidates {
		if err := ctx.Err(); err != nil {
			return upgradable, err
		}
		if len(meta.Parts) == 0 {
			continue
		}
		if !force && meta.UpgradeCheckedAt != "" {
			if lastT, err := time.Parse(time.RFC3339, meta.UpgradeCheckedAt); err == nil && now.Sub(lastT) < 24*time.Hour {
				if meta.UpgradeAvailable {
					upgradable = append(upgradable, meta)
				}
				continue
			}
		}

		// Probe cached parts (P1..PN) respecting opts.TargetQn.
		// When force is false (e.g. UpgradeCheckOnOpen), skip parts already at
		// stream ceiling (Gate B parity) so opening ceiling videos emits 0 PlayURL calls.
		var hints []string
		probedAny := false
		for idx := range meta.Parts {
			if err := ctx.Err(); err != nil {
				return upgradable, err
			}
			part := &meta.Parts[idx]
			if part.CID <= 0 {
				continue
			}
			if !force && !meta.UpgradeAvailable && bilibiliPartAtStreamCeiling(meta, *part, opts) {
				continue
			}
			partOpts := opts
			partOpts.ExpectedDurationSec = part.Duration
			plan, err := client.PlayURL(ctx, meta.RawID, part.CID, partOpts)
			if err != nil {
				return upgradable, err
			}
			probedAny = true

			part.Available = PartAvailableInfo{
				AcceptQuality: plan.Available.AcceptQuality,
				Formats:       plan.Available.Formats,
				Returned:      plan.Available.Returned,
				BestVideo:     plan.Available.BestVideo,
				BestAudio:     plan.Available.BestAudio,
				HasDolby:      plan.Available.HasDolby,
				HasFlac:       plan.Available.HasFlac,
				ProbedAt:      nowStr,
				Downgraded:    plan.Available.Downgraded,
				DowngradeHint: plan.Available.DowngradeHint,
			}

			if site.BilibiliCompareVideoQuality(
				plan.Video.Quality, plan.Video.Width, plan.Video.Height,
				part.Video.Quality, part.Video.Width, part.Video.Height,
			) > 0 {
				hints = append(hints, fmt.Sprintf("P%02d 视频可由 %s (%d) 升级至 %s (%d)",
					part.Page,
					site.BilibiliQualityName(part.Video.Quality), part.Video.Quality,
					plan.Video.QualityName, plan.Video.Quality,
				))
			}
			if plan.Audio != nil && audioPriority(plan.Audio.Quality) > audioPriority(part.Audio.Quality) {
				hints = append(hints, fmt.Sprintf("P%02d 音频可由 %s 升级至 %s",
					part.Page,
					part.Audio.Name,
					plan.Audio.Name,
				))
			}
		}
		if !probedAny {
			continue
		}

		meta.UpgradeCheckedAt = nowStr
		meta.UpgradeAvailable = len(hints) > 0
		meta.UpgradeHint = strings.Join(hints, "；")
		updated, err := s.SaveItem(meta.ItemDir, meta)
		if err != nil {
			return upgradable, &site.Error{Kind: site.ErrKindStorage, Message: "画质探测结果保存失败", Err: err}
		}
		if updated.UpgradeAvailable {
			upgradable = append(upgradable, updated)
		}
	}

	sort.SliceStable(upgradable, func(i, j int) bool {
		return upgradable[i].PubTs > upgradable[j].PubTs
	})
	return upgradable, nil
}

// CheckQualityUpgrade probes cached video items against the Bilibili PlayURL API (with force=true for direct calls).
func (s *Store) CheckQualityUpgrade(ctx context.Context, client site.PlayURLProvider, opts site.PlaySelectionOptions) ([]ItemMetadata, error) {
	return s.CheckUpgradeKeys(ctx, client, nil, true, opts)
}

func partVideoBelowBest(siteName string, part VideoPartRecord) bool {
	if part.Available.BestVideo <= 0 {
		return false
	}
	if siteName != "" && siteName != "bilibili" {
		return part.Available.BestVideo > part.Video.Quality
	}
	if site.BilibiliQualityRank(part.Available.BestVideo) == 0 {
		return part.Available.BestVideo > part.Video.Quality
	}
	return site.BilibiliCompareVideoQualityToTarget(
		part.Video.Quality, part.Video.Width, part.Video.Height,
		part.Available.BestVideo, part.Available.Returned,
	) < 0
}

func audioPriority(id int) int {
	switch id {
	case 30251:
		return 50
	case 30250:
		return 40
	case 30280:
		return 30
	case 30232:
		return 20
	case 30216:
		return 10
	default:
		return 0
	}
}

// BilibiliCeilingMinProbeAge is the minimum time after publish that a Bilibili
// video part's Available.ProbedAt must be recorded before Gate B and open-time
// upgrade checks may treat the part as confirmed at stream ceiling (#298).
const BilibiliCeilingMinProbeAge = 72 * time.Hour

// BilibiliPartProbedAfterPublishWindow reports whether part.Available.ProbedAt
// was recorded at least BilibiliCeilingMinProbeAge (72h) after pubTs.
// When pubTs <= 0 (unknown publish time on legacy manifests), this returns true
// so callers fall back to checking ProbedAt presence as before.
func BilibiliPartProbedAfterPublishWindow(pubTs int64, part VideoPartRecord) bool {
	if pubTs <= 0 {
		return true
	}
	raw := strings.TrimSpace(part.Available.ProbedAt)
	if raw == "" {
		return false
	}
	probedAt, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return false
	}
	cutoff := time.Unix(pubTs, 0).UTC().Add(BilibiliCeilingMinProbeAge)
	return !probedAt.UTC().Before(cutoff)
}

// BilibiliAllPartsProbedAfterPublishWindow reports whether meta has at least
// one part and every part satisfies BilibiliPartProbedAfterPublishWindow.
func BilibiliAllPartsProbedAfterPublishWindow(meta ItemMetadata) bool {
	if len(meta.Parts) == 0 {
		return false
	}
	for _, part := range meta.Parts {
		if !BilibiliPartProbedAfterPublishWindow(meta.PubTs, part) {
			return false
		}
	}
	return true
}

// bilibiliPartAtStreamCeiling reports whether part already satisfies the user's
// configured video/audio quality target (matching service Gate B ceiling rules)
// so automatic open-time upgrade checks avoid redundant PlayURL requests.
func bilibiliPartAtStreamCeiling(meta ItemMetadata, part VideoPartRecord, opts site.PlaySelectionOptions) bool {
	if part.Available.Downgraded {
		return false
	}
	if !BilibiliPartProbedAfterPublishWindow(meta.PubTs, part) {
		return false
	}
	capQn := opts.TargetQn
	if site.BilibiliAdvertisedQualityExceedsLocal(
		part.Available.AcceptQuality, part.Available.Returned,
		part.Video.Quality, part.Video.Width, part.Video.Height, capQn,
	) {
		return false
	}
	effectiveTarget := 0
	if part.Available.BestVideo > 0 {
		effectiveTarget = site.BilibiliBestReturnedQnForCap(part.Available.BestVideo, part.Available.Returned, capQn)
		if effectiveTarget > 0 && site.BilibiliCompareVideoQualityToTarget(
			part.Video.Quality, part.Video.Width, part.Video.Height,
			effectiveTarget, part.Available.Returned,
		) < 0 {
			return false
		}
	}
	atVideoCeiling := site.BilibiliVideoAtUnprobedCapCeiling(part.Video.Quality, part.Video.Width, part.Video.Height, capQn) ||
		(part.Available.ProbedAt != "" && part.Available.BestVideo > 0 &&
			(effectiveTarget <= 0 || site.BilibiliCompareVideoQualityToTarget(
				part.Video.Quality, part.Video.Width, part.Video.Height,
				effectiveTarget, part.Available.Returned,
			) >= 0))
	if !atVideoCeiling {
		return false
	}
	if opts.PreferLosslessAudio && part.Available.HasFlac && part.Audio.Quality != 30251 {
		return false
	}
	if opts.PreferDolbyAudio && !(opts.PreferLosslessAudio && part.Available.HasFlac) && part.Available.HasDolby && part.Audio.Quality != 30250 {
		return false
	}
	if part.Available.BestAudio > 0 {
		desiredAudio := part.Available.BestAudio
		if desiredAudio == 30251 && !opts.PreferLosslessAudio {
			if opts.PreferDolbyAudio && part.Available.HasDolby {
				desiredAudio = 30250
			} else {
				desiredAudio = 30280
			}
		} else if desiredAudio == 30250 && !opts.PreferDolbyAudio {
			desiredAudio = 30280
		}
		if audioPriority(part.Audio.Quality) < audioPriority(desiredAudio) {
			return false
		}
	}
	return true
}
