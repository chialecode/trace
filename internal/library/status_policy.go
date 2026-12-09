package library

import "strings"

// IsAutoRecheckSkippedForStandard reports whether automatic recheck / backfill
// is actively paused for meta at targetStd. When targetStd > 0, pause applies
// only while SkipAutoRecheck && SkipAutoRecheckVersion >= targetStd, so bumping
// a site's standard version (or reading a legacy manifest with version 0)
// automatically releases the item for one recheck.
func IsAutoRecheckSkippedForStandard(meta ItemMetadata, targetStd int) bool {
	if !meta.SkipAutoRecheck {
		return false
	}
	if targetStd <= 0 {
		return true
	}
	return meta.SkipAutoRecheckVersion >= targetStd
}

// IsAutoRecheckSkipped reports whether automatic recheck / backfill is actively
// paused for meta under its current SiteCacheStandardVersion.
func IsAutoRecheckSkipped(meta ItemMetadata) bool {
	return IsAutoRecheckSkippedForStandard(meta, SiteCacheStandardVersion(meta.Site, meta.Kind))
}

// IsAutoRecheckVersionReleased reports whether meta was paused under an older
// standard version (including legacy 0) and is now released for a one-time
// standard-upgrade recheck under the active SiteCacheStandardVersion.
func IsAutoRecheckVersionReleased(meta ItemMetadata) bool {
	return meta.SkipAutoRecheck && !IsAutoRecheckSkipped(meta)
}

// ComputeDotState computes the canonical status dot for an ItemMetadata (FR-CACHE-004, INV-06).
func ComputeDotState(meta ItemMetadata) DotState {
	d := DotState{
		Key:     meta.ItemKey,
		Missing: meta.Missing,
		Upgrade: meta.UpgradeHint,
	}
	switch meta.Status {
	case "recording", "running", "queued", "downloading", "muxing":
		d.Dot = "ring"
		d.Label = "进行中"
	case "failed", "missing_files", "corrupt":
		d.Dot = "red"
		if meta.Status == "missing_files" {
			d.Label = "文件缺失"
		} else {
			d.Label = "缓存失败"
		}
	case "partial", "paused":
		d.Dot = "yellow"
		if meta.Status == "paused" {
			d.Label = "已暂停"
		} else {
			d.Label = "部分缓存"
		}
	case "complete":
		incomplete := expectedPagesIncomplete(meta)
		belowBest := false
		for _, part := range meta.Parts {
			belowBest = belowBest || partVideoBelowBest(meta.Site, part) || audioPriority(part.Available.BestAudio) > audioPriority(part.Audio.Quality)
		}
		if meta.UpgradeAvailable || len(meta.Missing) > 0 || incomplete || belowBest {
			d.Dot = "yellow"
			switch {
			case meta.UpgradeAvailable:
				d.Label = "可升级画质"
			case len(meta.Missing) > 0 || incomplete:
				d.Label = "部分缺失"
			default:
				d.Label = "非最高画质"
			}
		} else {
			d.Dot = "green"
			d.Label = "已缓存"
		}
	default:
		d.Dot = "none"
		d.Label = "未缓存"
	}
	return d
}

// expectedPagesIncomplete reports whether a page the item expects has no file.
// Items whose partial state was explicitly accepted by the user
// (SkipAutoRecheck with no active Missing) are treated as complete.
func expectedPagesIncomplete(meta ItemMetadata) bool {
	if meta.SkipAutoRecheck && len(meta.Missing) == 0 {
		return false
	}
	for _, page := range meta.ExpectedPages {
		found := false
		for _, part := range meta.Parts {
			if part.Page == page && part.File != "" {
				found = true
			}
		}
		if !found {
			return true
		}
	}
	return false
}

// NeedsCompletion reports whether a cached item lacks content that caching
// it again can fill: it is partial, missing registered files on disk, or
// complete with missing records or expected pages without a file. A better
// quality being available is not missing content, and paused or failed items
// are not counted here.
func NeedsCompletion(meta ItemMetadata) bool {
	switch meta.Status {
	case "partial", "missing_files":
		return true
	case "complete":
		return len(meta.Missing) > 0 || expectedPagesIncomplete(meta)
	}
	return false
}

// WeiboStaticImageSlot describes a cached Weibo static (non-GIF) primary image
// slot that does not yet have a watermark-free companion (images/NN_nowm.*).
type WeiboStaticImageSlot struct {
	PageIdx       int    // index into ItemMetadata.NotePages, or -1 if NotePages is empty
	DisplayIndex  int    // 1-based display ordinal
	PrimaryPath   string // e.g. "images/01.jpg"
	PrimarySHA256 string
	NoWMStem      string // e.g. "images/01_nowm"
	PicID         string // sanitized Weibo pic_id when known offline
	FromOrigin    bool
}

// WeiboStaticImageSlotsMissingNoWM returns all static (non-GIF, non-video)
// primary image slots on a cached Weibo post that currently lack a companion
// image_nowm file (pure offline inspection, 0 network requests, DEC-079).
func WeiboStaticImageSlotsMissingNoWM(meta ItemMetadata) []WeiboStaticImageSlot {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), "weibo") || meta.Kind != "dynamic" || meta.IsArchivedSnapshot() {
		return nil
	}
	if meta.Status != "complete" && meta.Status != "partial" {
		return nil
	}
	mediaByPath := make(map[string]MediaFile, len(meta.Media))
	existingNoWMStems := make(map[string]bool)
	for _, mf := range meta.Media {
		rel := strings.TrimSpace(mf.Path)
		if rel == "" {
			continue
		}
		lower := strings.ToLower(rel)
		mediaByPath[lower] = mf
		if mf.Role == "image_nowm" {
			existingNoWMStems[strings.ToLower(stripFileExt(rel))] = true
		}
	}

	var slots []WeiboStaticImageSlot
	if len(meta.NotePages) > 0 {
		for i, pg := range meta.NotePages {
			imgPath := strings.TrimSpace(pg.Image)
			if imgPath == "" || pg.GIF {
				continue
			}
			kind := strings.ToLower(strings.TrimSpace(pg.Kind))
			if kind == "video" || kind == "gif" || strings.HasSuffix(strings.ToLower(imgPath), ".gif") {
				continue
			}
			mf := mediaByPath[strings.ToLower(imgPath)]
			if mf.GIF {
				continue
			}
			if strings.TrimSpace(pg.NoWatermark) != "" {
				continue
			}
			nowmStem := stripFileExt(imgPath) + "_nowm"
			if existingNoWMStems[strings.ToLower(nowmStem)] {
				continue
			}
			picID := SanitizeMediaToken(pg.MediaID)
			if picID == "" && len(meta.AssetIDs) == len(meta.NotePages) {
				picID = SanitizeMediaToken(meta.AssetIDs[i])
			}
			idx := pg.Index
			if idx <= 0 {
				idx = i + 1
			}
			slots = append(slots, WeiboStaticImageSlot{
				PageIdx:       i,
				DisplayIndex:  idx,
				PrimaryPath:   imgPath,
				PrimarySHA256: mf.SHA256,
				NoWMStem:      nowmStem,
				PicID:         picID,
				FromOrigin:    pg.FromOrigin || mf.FromOrigin,
			})
		}
		return slots
	}

	var imageMedias []MediaFile
	for _, mf := range meta.Media {
		if mf.Role == "image" && strings.TrimSpace(mf.Path) != "" {
			imageMedias = append(imageMedias, mf)
		}
	}
	for i, mf := range imageMedias {
		if mf.GIF || strings.HasSuffix(strings.ToLower(mf.Path), ".gif") {
			continue
		}
		nowmStem := stripFileExt(mf.Path) + "_nowm"
		if existingNoWMStems[strings.ToLower(nowmStem)] {
			continue
		}
		picID := ""
		if len(meta.AssetIDs) == len(imageMedias) {
			picID = SanitizeMediaToken(meta.AssetIDs[i])
		}
		slots = append(slots, WeiboStaticImageSlot{
			PageIdx:       -1,
			DisplayIndex:  i + 1,
			PrimaryPath:   mf.Path,
			PrimarySHA256: mf.SHA256,
			NoWMStem:      nowmStem,
			PicID:         picID,
			FromOrigin:    mf.FromOrigin,
		})
	}
	return slots
}

func stripFileExt(rel string) string {
	slash := strings.LastIndexByte(rel, '/')
	dot := strings.LastIndexByte(rel, '.')
	if dot > slash && dot > 0 {
		return rel[:dot]
	}
	return rel
}

// WeiboHasStaticImageSlots reports whether a cached Weibo post contains at least
// one static (non-GIF, non-video) primary image slot.
func WeiboHasStaticImageSlots(meta ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), "weibo") || meta.Kind != "dynamic" || meta.IsArchivedSnapshot() {
		return false
	}
	mediaByPath := make(map[string]MediaFile, len(meta.Media))
	for _, mf := range meta.Media {
		if rel := strings.TrimSpace(mf.Path); rel != "" {
			mediaByPath[strings.ToLower(rel)] = mf
		}
	}
	if len(meta.NotePages) > 0 {
		for _, pg := range meta.NotePages {
			imgPath := strings.TrimSpace(pg.Image)
			if imgPath == "" || pg.GIF {
				continue
			}
			kind := strings.ToLower(strings.TrimSpace(pg.Kind))
			if kind == "video" || kind == "gif" || strings.HasSuffix(strings.ToLower(imgPath), ".gif") {
				continue
			}
			if mf := mediaByPath[strings.ToLower(imgPath)]; mf.GIF {
				continue
			}
			return true
		}
		return false
	}
	for _, mf := range meta.Media {
		if mf.Role == "image" && strings.TrimSpace(mf.Path) != "" && !mf.GIF && !strings.HasSuffix(strings.ToLower(mf.Path), ".gif") {
			return true
		}
	}
	return false
}

// WeiboNoWMAlreadyEvaluated reports whether a cached Weibo post already had its
// static image slots evaluated for /oslarge/ watermark-free companions, either
// explicitly via WeiboNoWMState == "checked" or via a legacy v3+ manifest with
// empty WeiboNoWMState.
func WeiboNoWMAlreadyEvaluated(meta ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), "weibo") || meta.Kind != "dynamic" || meta.IsArchivedSnapshot() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(meta.WeiboNoWMState)) {
	case WeiboNoWMStateChecked:
		return true
	case WeiboNoWMStatePending:
		return false
	default:
		return meta.CacheStandardVersion >= WeiboNoWMStandardVersion
	}
}

// WeiboNeedsNoWMBackfill reports whether a cached Weibo image post should be
// backfilled for watermark-free (/oslarge/) companion images under DEC-078/DEC-079.
//
// Evaluation state is tracked independently of CacheStandardVersion via
// ItemMetadata.WeiboNoWMState:
//   - "checked": already evaluated /oslarge/ for every static slot -> false.
//   - "pending": cached or verified while WeiboRemoveWatermark == false (or after
//     retryable /oslarge/ deferral) -> true while static slots lack image_nowm.
//   - "": legacy manifest; falls back to CacheStandardVersion < WeiboNoWMStandardVersion (3)
//     so legacy v3-v6 items whose /oslarge/ returned 404 never spuriously re-fetch.
func WeiboNeedsNoWMBackfill(meta ItemMetadata, removeWatermark bool) bool {
	if !removeWatermark || IsAutoRecheckSkipped(meta) || meta.IsArchivedSnapshot() {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(meta.Site), "weibo") || meta.Kind != "dynamic" {
		return false
	}
	if meta.Status != "complete" && meta.Status != "partial" {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(meta.WeiboNoWMState)) {
	case WeiboNoWMStateChecked:
		return false
	case WeiboNoWMStatePending:
		return len(WeiboStaticImageSlotsMissingNoWM(meta)) > 0
	default:
		if meta.CacheStandardVersion >= WeiboNoWMStandardVersion {
			return false
		}
		return len(WeiboStaticImageSlotsMissingNoWM(meta)) > 0
	}
}

// WeiboNeedsEditHistoryBackfill reports whether a cached Weibo post records
// EditCount > 0 without any cached EditHistory and has not yet been verified at
// WeiboCacheStandardVersion (v4, DEC-094/DEC-096).
func WeiboNeedsEditHistoryBackfill(meta ItemMetadata) bool {
	if !strings.EqualFold(strings.TrimSpace(meta.Site), "weibo") {
		return false
	}
	if meta.IsArchivedSnapshot() || IsAutoRecheckSkipped(meta) || meta.Status != "complete" {
		return false
	}
	if meta.CacheStandardVersion >= WeiboCacheStandardVersion {
		return false
	}
	return meta.EditCount > 0 && len(meta.EditHistory) == 0
}

// WeiboHasAllFastCDNPicIDs reports whether every missing static image slot on a
// Weibo item already carries a persisted pic_id (in NotePages[].MediaID or AssetIDs),
// allowing direct /oslarge/ CDN backfill with zero Weibo API calls.
func WeiboHasAllFastCDNPicIDs(meta ItemMetadata) bool {
	slots := WeiboStaticImageSlotsMissingNoWM(meta)
	if len(slots) == 0 {
		return false
	}
	for _, s := range slots {
		if s.PicID == "" {
			return false
		}
	}
	return true
}

// WeiboIsForwardItem reports whether a cached Weibo item is a forwarded/retweeted
// post (stored under forwards/ or carrying via.reason == "forward" or an Origin).
func WeiboIsForwardItem(meta ItemMetadata) bool {
	if meta.Via != nil && meta.Via.Reason == ViaForward {
		return true
	}
	if meta.Origin != nil || strings.EqualFold(strings.TrimSpace(meta.DynamicType), "DYNAMIC_TYPE_FORWARD") {
		return true
	}
	normDir := strings.ReplaceAll(strings.ToLower(meta.ItemDir), `\`, "/")
	return strings.Contains(normDir, "/forwards/")
}
