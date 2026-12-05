package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

// WeiboBackfillSlotOverride supplies freshly fetched pic_id and optional /oslarge/
// URL for a specific 1-based DisplayIndex discovered via mymblog or statuses/show
// during historical Weibo cache backfill (DEC-079).
type WeiboBackfillSlotOverride struct {
	DisplayIndex     int
	PicID            string
	WatermarkFreeURL string
}

// WeiboBackfillResult summarizes the result of backfilling one historical Weibo
// item's watermark-free (/oslarge/) companion images and optional legacy links.
type WeiboBackfillResult struct {
	AddedCompanions int
	SkippedSlots    int
	LinksCleaned    bool
	StampedStandard bool
	Item            library.ItemMetadata
}

// BackfillWeiboNoWMCompanions downloads missing watermark-free (/oslarge/) companion
// images (images/NN_nowm.<ext>) for a cached Weibo post directly from sinaimg.cn
// CDN with zero Weibo JSON API requests (DEC-079). Primary original images are NEVER
// overwritten or deleted; companions whose SHA-256 equals the primary image or whose
// /oslarge/ returns 404/410/403/placeholder are cleanly skipped, and the manifest is
// stamped with library.WeiboCacheStandardVersion once every static slot is attempted.
func (m *Manager) BackfillWeiboNoWMCompanions(
	ctx context.Context,
	itemKey string,
	transport site.MediaTransportSpec,
	overrides []WeiboBackfillSlotOverride,
	cleanMetaFn func(library.ItemMetadata) (library.ItemMetadata, bool),
) (WeiboBackfillResult, error) {
	if m == nil || m.lib == nil {
		return WeiboBackfillResult{}, fmt.Errorf("download manager not initialized")
	}
	cleanKey := strings.TrimSpace(itemKey)
	if cleanKey == "" {
		return WeiboBackfillResult{}, fmt.Errorf("empty item key")
	}
	rawID := cleanKey
	if parts := strings.SplitN(cleanKey, ":", 3); len(parts) == 3 {
		rawID = parts[2]
	}
	unlock, err := m.lockItem(ctx, "weibo:"+strings.ReplaceAll(rawID, ":", "_"))
	if err != nil {
		return WeiboBackfillResult{}, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return WeiboBackfillResult{}, err
	}

	meta, ok, err := m.lib.GetItem(cleanKey)
	if err != nil {
		return WeiboBackfillResult{}, err
	}
	if !ok || strings.TrimSpace(meta.ItemDir) == "" {
		return WeiboBackfillResult{}, nil
	}
	_, _ = m.recoverItemSwapLocked(meta.ItemDir, meta)
	meta, ok, err = m.lib.GetItem(cleanKey)
	if err != nil || !ok || strings.TrimSpace(meta.ItemDir) == "" {
		return WeiboBackfillResult{}, err
	}
	if !strings.EqualFold(meta.Site, string(site.Weibo)) || meta.Kind != "dynamic" || meta.IsArchivedSnapshot() {
		return WeiboBackfillResult{Item: meta}, nil
	}
	if err := library.RejectDirectoryLinks(meta.ItemDir); err != nil {
		return WeiboBackfillResult{}, err
	}

	var res WeiboBackfillResult
	if cleanMetaFn != nil {
		if cleaned, changed := cleanMetaFn(meta); changed {
			meta = cleaned
			res.LinksCleaned = true
		}
	}

	overrideByIdx := make(map[int]WeiboBackfillSlotOverride, len(overrides))
	for _, ov := range overrides {
		if ov.DisplayIndex > 0 {
			overrideByIdx[ov.DisplayIndex] = ov
		}
	}

	// Apply any discovered pic_id overrides to NotePages/AssetIDs even for slots that
	// already had companions or GIFs so future offline inspections know all pic_ids.
	assetIDsUpdated := false
	if len(meta.NotePages) > 0 && len(overrideByIdx) > 0 {
		for i := range meta.NotePages {
			idx := meta.NotePages[i].Index
			if idx <= 0 {
				idx = i + 1
			}
			if ov, has := overrideByIdx[idx]; has {
				if tok := library.SanitizeMediaToken(ov.PicID); tok != "" && meta.NotePages[i].MediaID == "" {
					meta.NotePages[i].MediaID = tok
					assetIDsUpdated = true
				}
			}
		}
		if len(meta.AssetIDs) == 0 {
			var ids []string
			for _, pg := range meta.NotePages {
				if tok := library.SanitizeMediaToken(pg.MediaID); tok != "" {
					ids = append(ids, tok)
				}
			}
			if len(ids) == len(meta.NotePages) && len(ids) > 0 {
				meta.AssetIDs = ids
				assetIDsUpdated = true
			}
		}
	}

	targetWeiboStd := library.WeiboCacheStandardVersion
	hasV6Defects := weiboBackfillHasUnresolvedV6Defects(meta)
	if hasV6Defects {
		// CDN-only NoWM backfill does not fetch EditHistory, repair placeholder
		// GIFs, upgrade covers/videos, or replace low-res/inflated static photos.
		// Cap at v3 (WeiboNoWMStandardVersion) so NoWM backfill never repeats
		// while v6 full-API backfill stays eligible for those defects.
		targetWeiboStd = library.WeiboNoWMStandardVersion
	}

	dimsSynced := false
	if !hasV6Defects {
		dimsSynced = syncWeiboStaticDiskDimsInMeta(&meta)
	}

	slots := library.WeiboStaticImageSlotsMissingNoWM(meta)
	if len(slots) == 0 {
		needSave := res.LinksCleaned || assetIDsUpdated || dimsSynced
		if meta.WeiboNoWMState == library.WeiboNoWMStatePending ||
			(meta.WeiboNoWMState == "" && library.WeiboHasStaticImageSlots(meta)) {
			meta.WeiboNoWMState = library.WeiboNoWMStateChecked
			res.StampedStandard = true
			needSave = true
		}
		if meta.CacheStandardVersion < targetWeiboStd {
			meta.CacheStandardVersion = targetWeiboStd
			res.StampedStandard = true
			needSave = true
		}
		if needSave {
			saved, sErr := m.lib.SaveItemMetadataOnly(meta.ItemDir, meta)
			if sErr != nil {
				return res, wrapWeiboBackfillStorageErr(sErr)
			}
			res.Item = saved
			return res, nil
		}
		res.Item = meta
		return res, nil
	}

	normTransport := normalizeWeiboMediaTransport(transport)
	spec := m.transportRangeSpec(normTransport, "image_nowm", false)

	stageDir := filepath.Join(meta.ItemDir, library.SwapStageDirPrefix+newSwapToken())
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return res, wrapWeiboBackfillStorageErr(err)
	}
	untrackStage := m.trackActiveStageDir(stageDir)
	defer func() {
		untrackStage()
		_ = library.RemoveTempSubdirSafe(meta.ItemDir, stageDir)
	}()

	stageTask := Task{
		Site:    string(site.Weibo),
		Kind:    "dynamic",
		Source:  "queue",
		ItemKey: meta.ItemKey,
		ItemDir: stageDir,
	}

	type stagedBackfillCompanion struct {
		slot       library.WeiboStaticImageSlot
		media      library.MediaFile
		stagedFull string
		finalFull  string
	}
	var stagedCompanions []stagedBackfillCompanion

	const maxConsecutive404Slots = 3
	allSlotsAttempted := true
	consecutive404Slots := 0
	for i, slot := range slots {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		picID := slot.PicID
		var overrideURL string
		if ov, has := overrideByIdx[slot.DisplayIndex]; has {
			if tok := library.SanitizeMediaToken(ov.PicID); tok != "" {
				picID = tok
			}
			overrideURL = strings.TrimSpace(ov.WatermarkFreeURL)
		}
		cands := buildWeiboOSLargeBackfillURLs(picID, slot.PrimaryPath, overrideURL)
		if len(cands) == 0 {
			allSlotsAttempted = false
			continue
		}

		primarySHA := strings.TrimSpace(slot.PrimarySHA256)
		if primarySHA == "" && strings.TrimSpace(slot.PrimaryPath) != "" {
			if pFull, rErr := library.ResolveItemPath(meta.ItemDir, slot.PrimaryPath); rErr == nil {
				if calc, hErr := sha256FileHex(pFull); hErr == nil {
					primarySHA = calc
				}
			}
		}

		savedMedia, stagedFull, finalFull, slotNotFound, dlErr := m.stageWeiboOSLargeBackfillSlot(ctx, &stageTask, stageDir, meta.ItemDir, spec, slot, primarySHA, cands)
		if dlErr != nil {
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
			if isSiteStopError(dlErr) || isStorageError(dlErr) || site.IsKind(dlErr, site.ErrKindNetwork) {
				// Risk control / rate limit / auth / disk / transient network error: stop immediately
				// WITHOUT moving staged companions into itemDir or stamping CacheStandardVersion.
				return res, wrapWeiboBackfillStorageErr(dlErr)
			}
			res.SkippedSlots++
			continue
		}
		if savedMedia == nil {
			res.SkippedSlots++
			if slotNotFound {
				consecutive404Slots++
				// Stop probing remaining slots on the same post once repeated 404/410
				// responses confirm /oslarge/ is unavailable for this post.
				if consecutive404Slots >= maxConsecutive404Slots && len(stagedCompanions) == 0 {
					remaining := len(slots) - i - 1
					if remaining > 0 {
						res.SkippedSlots += remaining
					}
					break
				}
			} else {
				consecutive404Slots = 0
			}
			continue
		}
		consecutive404Slots = 0
		stagedCompanions = append(stagedCompanions, stagedBackfillCompanion{
			slot:       slot,
			media:      *savedMedia,
			stagedFull: stagedFull,
			finalFull:  finalFull,
		})
	}

	// Commit staged companions into itemDir ONLY after every slot finishes without
	// stop/cancel/storage errors, rolling back all newly moved files on any failure.
	var movedPaths []string
	rollbackMoved := func() {
		for _, p := range movedPaths {
			_ = os.Remove(p)
		}
	}
	for _, st := range stagedCompanions {
		if err := os.MkdirAll(filepath.Dir(st.finalFull), 0o700); err != nil {
			rollbackMoved()
			return res, wrapWeiboBackfillStorageErr(err)
		}
		if err := library.RejectDirectoryLinks(filepath.Dir(st.finalFull)); err != nil {
			rollbackMoved()
			return res, wrapWeiboBackfillStorageErr(err)
		}
		// Never overwrite an existing unregistered user file (INV-09).
		if _, stErr := os.Lstat(st.finalFull); stErr == nil {
			res.SkippedSlots++
			continue
		} else if !os.IsNotExist(stErr) {
			rollbackMoved()
			return res, wrapWeiboBackfillStorageErr(stErr)
		}
		if err := os.Rename(st.stagedFull, st.finalFull); err != nil {
			rollbackMoved()
			return res, wrapWeiboBackfillStorageErr(err)
		}
		movedPaths = append(movedPaths, st.finalFull)
		meta.Media = mergeMediaFiles(meta.Media, []library.MediaFile{st.media})
		if st.slot.PageIdx >= 0 && st.slot.PageIdx < len(meta.NotePages) {
			meta.NotePages[st.slot.PageIdx].NoWatermark = st.media.Path
		}
		res.AddedCompanions++
	}

	if allSlotsAttempted {
		if meta.WeiboNoWMState != library.WeiboNoWMStateChecked {
			meta.WeiboNoWMState = library.WeiboNoWMStateChecked
			res.StampedStandard = true
		}
		if meta.CacheStandardVersion < targetWeiboStd {
			meta.CacheStandardVersion = targetWeiboStd
			res.StampedStandard = true
		}
	}

	if res.AddedCompanions > 0 || res.LinksCleaned || res.StampedStandard || assetIDsUpdated || dimsSynced {
		saved, sErr := m.lib.SaveItem(meta.ItemDir, meta)
		if sErr != nil {
			rollbackMoved()
			return res, wrapWeiboBackfillStorageErr(sErr)
		}
		res.Item = saved
	} else {
		res.Item = meta
	}
	return res, nil
}

func isWeiboKnownLowResPreviewWidth(w int) bool {
	switch w {
	case 440, 690, 720, 960, 1080:
		return true
	default:
		return false
	}
}

// weiboBackfillHasUnresolvedV6Defects reports whether a Weibo item has media or
// metadata defects that CDN-only /oslarge/ backfill cannot resolve (missing
// EditHistory, placeholder GIFs on disk, videos, covers, unflagged/non-.gif GIF
// slots, or low-res/inflated static primary images). When true, Bucket B caps
// CacheStandardVersion at v3 (WeiboNoWMStandardVersion) so full-API v6 backfill
// stays eligible. Watermark-free companions (role "image_nowm", DEC-078) are
// explicitly excluded.
func weiboBackfillHasUnresolvedV6Defects(meta library.ItemMetadata) bool {
	if meta.EditCount > 0 && len(meta.EditHistory) == 0 {
		return true
	}
	if strings.EqualFold(meta.Kind, "video") || meta.DouyinVideo != nil {
		return true
	}
	unavailableSlot := func(slotItem string) bool {
		want := strings.ToLower(strings.TrimSpace(slotItem))
		for _, m := range meta.Missing {
			if strings.ToLower(strings.TrimSpace(m.Item)) == want && strings.Contains(m.Reason, WeiboImageUnavailableReason) {
				return true
			}
		}
		return false
	}
	mediaByPath := make(map[string]library.MediaFile, len(meta.Media))
	for _, mf := range meta.Media {
		if mf.Path != "" {
			mediaByPath[mf.Path] = mf
		}
		if mf.Role == "video" || mf.Role == "cover" {
			return true
		}
		if mf.Role == "image" && IsWeiboLocalPlaceholderImage(meta.ItemDir, mf.Path, mf.Source, mf.Width, mf.Height, mf.GIF) {
			norm := strings.ToLower(strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(mf.Path)), "images/"))
			var pageNum int
			if _, scanErr := fmt.Sscanf(norm, "%d", &pageNum); scanErr == nil && pageNum > 0 && unavailableSlot(fmt.Sprintf("page_%02d", pageNum)) {
				continue
			}
			return true
		}
	}
	checkStaticImage := func(rel, src string, manifestW, manifestH int) bool {
		if strings.TrimSpace(rel) == "" {
			return false
		}
		if weiboImageSourceLooksCompressed(src) {
			return true
		}
		full, err := library.ResolveItemPath(meta.ItemDir, rel)
		if err != nil {
			return false
		}
		dw, dh, ok := DecodeImageDimensions(full)
		if !ok {
			return manifestW <= 0 || manifestH <= 0
		}
		if isWeiboKnownLowResPreviewWidth(dw) {
			return true
		}
		if manifestW > 0 && manifestH > 0 && int64(dw)*int64(dh)*2 <= int64(manifestW)*int64(manifestH) {
			return true
		}
		return false
	}
	if len(meta.NotePages) > 0 {
		for i, pg := range meta.NotePages {
			idx := pg.Index
			if idx <= 0 {
				idx = i + 1
			}
			if pg.Kind == "video" || pg.Video != "" || pg.Cover != "" {
				return true
			}
			if pg.Image == "" {
				continue
			}
			mf := mediaByPath[pg.Image]
			isGIFFile := strings.EqualFold(filepath.Ext(pg.Image), ".gif")
			if isGIFFile {
				if IsWeiboLocalPlaceholderImage(meta.ItemDir, pg.Image, mf.Source, firstPositiveInt(mf.Width, pg.Width), firstPositiveInt(mf.Height, pg.Height), pg.GIF || mf.GIF) {
					if unavailableSlot(fmt.Sprintf("page_%02d", idx)) {
						continue
					}
					return true
				}
				if !pg.GIF {
					return true
				}
				continue
			}
			if pg.GIF {
				return true
			}
			if checkStaticImage(pg.Image, mf.Source, firstPositiveInt(mf.Width, pg.Width), firstPositiveInt(mf.Height, pg.Height)) {
				return true
			}
		}
		return false
	}
	for _, mf := range meta.Media {
		if mf.Role != "image" {
			continue
		}
		isGIFFile := strings.EqualFold(filepath.Ext(mf.Path), ".gif")
		if isGIFFile {
			if IsWeiboLocalPlaceholderImage(meta.ItemDir, mf.Path, mf.Source, mf.Width, mf.Height, mf.GIF) {
				if slotKey := weiboLegacyImageMissingKey(mf.Path); slotKey != "" && unavailableSlot(slotKey) {
					continue
				}
				return true
			}
			if !mf.GIF {
				return true
			}
			continue
		}
		if mf.GIF {
			return true
		}
		if checkStaticImage(mf.Path, mf.Source, mf.Width, mf.Height) {
			return true
		}
	}
	return false
}

func weiboLegacyImageMissingKey(rel string) string {
	clean := filepath.ToSlash(strings.TrimSpace(rel))
	if !strings.HasPrefix(clean, "images/") {
		return ""
	}
	rest := strings.TrimPrefix(clean, "images/")
	n := 0
	digits := 0
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int(c-'0')
		digits++
		if digits > 6 {
			return ""
		}
	}
	if digits == 0 || n <= 0 {
		return ""
	}
	return fmt.Sprintf("page_%02d", n)
}

func syncWeiboStaticDiskDimsInMeta(meta *library.ItemMetadata) bool {
	if meta == nil || strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	changed := false
	dimsByPath := make(map[string][2]int, len(meta.Media))
	for i := range meta.Media {
		mf := &meta.Media[i]
		if mf.Role != "image" || strings.TrimSpace(mf.Path) == "" {
			continue
		}
		full, err := library.ResolveItemPath(meta.ItemDir, mf.Path)
		if err != nil {
			continue
		}
		if dw, dh, ok := DecodeImageDimensions(full); ok {
			dimsByPath[mf.Path] = [2]int{dw, dh}
			if mf.Width != dw || mf.Height != dh {
				mf.Width = dw
				mf.Height = dh
				changed = true
			}
		}
	}
	for i := range meta.NotePages {
		pg := &meta.NotePages[i]
		if pg.Image == "" {
			continue
		}
		if d, ok := dimsByPath[pg.Image]; ok {
			if pg.Width != d[0] || pg.Height != d[1] {
				pg.Width = d[0]
				pg.Height = d[1]
				changed = true
			}
		}
	}
	return changed
}

func wrapWeiboBackfillStorageErr(err error) error {
	if err == nil {
		return nil
	}
	if !isStorageError(err) || site.IsKind(err, site.ErrKindStorage) {
		return err
	}
	return &site.Error{
		Site:    site.Weibo,
		Kind:    site.ErrKindStorage,
		Message: "存储空间不足或写入失败",
		Err:     err,
	}
}

const (
	// maxOSLargeProbesPerSlot bounds total HTTP attempts for one missing /oslarge/ slot
	// so unavailable images never generate 4-8 sequential CDN 404s per image.
	maxOSLargeProbesPerSlot = 2
)

func (m *Manager) stageWeiboOSLargeBackfillSlot(
	ctx context.Context,
	stageTask *Task,
	stageDir, itemDir string,
	spec rangeDownloadSpec,
	slot library.WeiboStaticImageSlot,
	primarySHA string,
	candidates []string,
) (*library.MediaFile, string, string, bool, error) {
	tempRel := slot.NoWMStem + imgSuffix
	tempFull, err := library.ResolveItemPath(stageDir, tempRel)
	if err != nil {
		return nil, "", "", false, err
	}
	if err := os.MkdirAll(filepath.Dir(tempFull), 0o700); err != nil {
		return nil, "", "", false, err
	}
	cleanupTemp := func() {
		_ = os.Remove(tempFull)
		_ = os.Remove(tempFull + ".part")
		m.removeTempTaskProgress(stageTask, tempRel)
	}
	defer cleanupTemp()

	allNetworkFailed := len(candidates) > 0
	sawNotFound := false
	notFoundPaths := make(map[string]bool, 2)
	probes := 0
	var lastNetErr error
	for _, cand := range candidates {
		if probes >= maxOSLargeProbesPerSlot {
			break
		}
		if err := ctx.Err(); err != nil {
			return nil, "", "", false, err
		}
		// All wx1..wx4.sinaimg.cn mirrors back the same /oslarge/<picID>.<ext> object:
		// once a path returns 404/410 on one mirror, probing alternate wx* hosts is futile.
		candPath := weiboOSLargeCandPath(cand)
		if candPath != "" && notFoundPaths[candPath] {
			continue
		}
		probes++
		cleanupTemp()
		n, sha, ct, dlErr := m.downloadRange(ctx, spec, []string{cand}, tempFull, stageTask)
		if dlErr != nil {
			if ctx.Err() != nil {
				return nil, "", "", false, ctx.Err()
			}
			if isSiteStopError(dlErr) || isStorageError(dlErr) {
				return nil, "", "", false, dlErr
			}
			var se *site.Error
			if errors.As(dlErr, &se) && (se.HTTPStatus == http.StatusNotFound || se.HTTPStatus == http.StatusGone) {
				allNetworkFailed = false
				sawNotFound = true
				if candPath != "" {
					notFoundPaths[candPath] = true
				}
				continue
			}
			var np *networkPauseError
			if errors.As(dlErr, &np) || site.IsKind(dlErr, site.ErrKindNetwork) {
				lastNetErr = dlErr
			} else {
				allNetworkFailed = false
			}
			continue
		}
		allNetworkFailed = false
		if site.LooksLikeExpiredPlaceholderImageFileForSite(site.Weibo, tempFull, cand, 0, 0, false) {
			sawNotFound = true
			if candPath != "" {
				notFoundPaths[candPath] = true
			}
			continue
		}
		ext, sErr := sniffImageExtension(tempFull, ct)
		if sErr != nil {
			continue
		}
		w, h, vErr := validateWeiboOSLargeImageFileWithSize(tempFull, ext)
		if vErr != nil {
			continue
		}
		// Deduplicate when /oslarge/ is byte-identical to the primary original image.
		if primarySHA != "" && strings.EqualFold(sha, primarySHA) {
			return nil, "", "", false, nil
		}

		finalRel := slot.NoWMStem + ext
		finalFull, rErr := library.ResolveItemPath(itemDir, finalRel)
		if rErr != nil {
			return nil, "", "", false, rErr
		}
		// Pre-check INV-09 conflict without mutating itemDir yet.
		if _, stErr := os.Lstat(finalFull); stErr == nil {
			return nil, "", "", false, nil
		} else if !os.IsNotExist(stErr) {
			return nil, "", "", false, stErr
		}

		stagedFull, srErr := library.ResolveItemPath(stageDir, finalRel)
		if srErr != nil {
			return nil, "", "", false, srErr
		}
		if err := os.MkdirAll(filepath.Dir(stagedFull), 0o700); err != nil {
			return nil, "", "", false, err
		}
		if err := os.Rename(tempFull, stagedFull); err != nil {
			return nil, "", "", false, err
		}
		return &library.MediaFile{
			Role:       "image_nowm",
			Path:       finalRel,
			FromOrigin: slot.FromOrigin,
			Bytes:      n,
			SHA256:     sha,
			Width:      w,
			Height:     h,
		}, stagedFull, finalFull, false, nil
	}
	if allNetworkFailed && lastNetErr != nil {
		return nil, "", "", false, &site.Error{Site: site.Weibo, Kind: site.ErrKindNetwork, Message: lastNetErr.Error(), Err: lastNetErr}
	}
	return nil, "", "", sawNotFound, nil
}

func weiboOSLargeCandPath(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(u.Path))
}

func buildWeiboOSLargeBackfillURLs(picID, primaryPath, overrideURL string) []string {
	var out []string
	seen := make(map[string]bool, 4)
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			return
		}
		seen[raw] = true
		out = append(out, raw)
	}
	canonicalHost := "wx1.sinaimg.cn"
	backupHost := "wx2.sinaimg.cn"
	if overrideURL != "" {
		add(overrideURL)
		if u, err := url.Parse(overrideURL); err == nil && strings.EqualFold(u.Scheme, "https") {
			host := strings.ToLower(u.Hostname())
			switch host {
			case "wx1.sinaimg.cn", "wx2.sinaimg.cn", "wx3.sinaimg.cn", "wx4.sinaimg.cn":
				canonicalHost = host
				if host == "wx2.sinaimg.cn" {
					backupHost = "wx1.sinaimg.cn"
				}
				cp := *u
				cp.Host = backupHost
				add(cp.String())
			}
		}
	}
	cleanPicID := library.SanitizeMediaToken(picID)
	if cleanPicID == "" {
		return out
	}
	ext := strings.ToLower(path.Ext(strings.TrimSpace(primaryPath)))
	exts := []string{".jpg"}
	switch ext {
	case ".png", ".webp":
		exts = []string{ext, ".jpg"}
	case ".jpeg":
		exts = []string{".jpg", ".jpeg"}
	case ".jpg", "":
		exts = []string{".jpg"}
	}
	// Canonical host first for each extension, then at most one mirror host for
	// transient network failover (404s short-circuit alternate mirrors in stageWeiboOSLargeBackfillSlot).
	for _, e := range exts {
		add("https://" + canonicalHost + "/oslarge/" + cleanPicID + e)
	}
	add("https://" + backupHost + "/oslarge/" + cleanPicID + exts[0])
	return out
}

func sha256FileHex(fullPath string) (string, error) {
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
