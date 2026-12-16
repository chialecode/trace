package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

func wrapRemoteDegraded(err error) error {
	if err == nil {
		return ErrRemoteDegradedRefused
	}
	if errors.Is(err, ErrRemoteDegradedRefused) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrRemoteDegradedRefused, err)
}

func wrapRemoteDegradedMsg(reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return ErrRemoteDegradedRefused
	}
	return fmt.Errorf("%w: %s", ErrRemoteDegradedRefused, reason)
}

func isDegradedSiteError(err error) bool {
	if err == nil {
		return false
	}
	if isWeiboPlaceholderError(err) {
		return true
	}
	var encErr *EncryptedMediaError
	if errors.As(err, &encErr) {
		return true
	}
	switch classifyDownloadError(err) {
	case site.ErrKindUnavailable, site.ErrKindForbidden, site.ErrKindBlocked:
		return true
	default:
		return false
	}
}

func (m *Manager) wrapDegradedIfLocalProtected(itemKey, mode string, err error) error {
	if err == nil || m == nil || m.lib == nil {
		return err
	}
	if !isDegradedSiteError(err) {
		return err
	}
	if meta, ok, gErr := m.fetchExistingAnyKind(itemKey); gErr == nil && ok && localHasProtectedContent(meta) {
		_ = mode
		return wrapRemoteDegraded(err)
	}
	return err
}

func (m *Manager) fetchExistingAnyKind(itemKey string) (library.ItemMetadata, bool, error) {
	if m == nil || m.lib == nil || strings.TrimSpace(itemKey) == "" {
		return library.ItemMetadata{}, false, nil
	}
	meta, ok, err := m.lib.GetItem(itemKey)
	if err != nil || ok {
		return meta, ok, err
	}
	parts := strings.SplitN(strings.TrimSpace(itemKey), ":", 3)
	if len(parts) == 3 {
		altKind := ""
		switch strings.ToLower(parts[1]) {
		case "video":
			altKind = "dynamic"
		case "dynamic", "note":
			altKind = "video"
		}
		if altKind != "" {
			altKey := library.CanonicalItemKey(parts[0], altKind, parts[2])
			return m.lib.GetItem(altKey)
		}
	}
	return library.ItemMetadata{}, false, nil
}

func urlHasStaticImageExt(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	switch strings.ToLower(path.Ext(strings.TrimSpace(u.Path))) {
	case ".jpg", ".jpeg", ".png", ".webp", ".heic", ".avif":
		return true
	default:
		return false
	}
}

// IsWeiboLocalPlaceholderImage reports whether a cached Weibo .gif file on disk
// matches Sina's expired/deleted-image placeholder GIF heuristic on a non-GIF
// slot (including Signal 1/2 when the source URL was a static image and Signal 3
// for both 480x360 landscape and 360x480 portrait single-frame grayscale
// placeholders; user-uploaded GIF slots marked with isGIFSlot or a .gif URL are
// excluded from Signal 3).
// Uses read-path ancestor caching (data-and-cache.md §3) while always verifying
// itemDir and every relative path segment fresh.
func IsWeiboLocalPlaceholderImage(itemDir, relPath, hintURL string, expectedW, expectedH int, isGIFSlot bool) bool {
	relPath = strings.TrimSpace(relPath)
	if strings.TrimSpace(itemDir) == "" || !strings.EqualFold(filepath.Ext(relPath), ".gif") {
		return false
	}
	full, err := library.ResolveItemPathRead(itemDir, relPath)
	if err != nil {
		return false
	}
	effectiveGIF := isGIFSlot && !urlHasStaticImageExt(hintURL)
	return site.LooksLikeExpiredPlaceholderImageFileForSite(site.Weibo, full, hintURL, expectedW, expectedH, effectiveGIF)
}

// IsWeiboLocalPlaceholderImageInVerifiedDir is like IsWeiboLocalPlaceholderImage
// for callers that have already verified verifiedItemDir via
// library.ValidateItemDirRead once for the current read-only item inspection.
func IsWeiboLocalPlaceholderImageInVerifiedDir(verifiedItemDir, relPath, hintURL string, expectedW, expectedH int, isGIFSlot bool) bool {
	relPath = strings.TrimSpace(relPath)
	if strings.TrimSpace(verifiedItemDir) == "" || !strings.EqualFold(filepath.Ext(relPath), ".gif") {
		return false
	}
	full, err := library.ResolveVerifiedItemPathRead(verifiedItemDir, relPath)
	if err != nil {
		return false
	}
	effectiveGIF := isGIFSlot && !urlHasStaticImageExt(hintURL)
	return site.LooksLikeExpiredPlaceholderImageFileForSite(site.Weibo, full, hintURL, expectedW, expectedH, effectiveGIF)
}

func isLocalWeiboPlaceholderMedia(meta library.ItemMetadata, relPath, hintURL string, w, h int, isGIF bool) bool {
	if !strings.EqualFold(meta.Site, string(site.Weibo)) {
		return false
	}
	return IsWeiboLocalPlaceholderImage(meta.ItemDir, relPath, hintURL, w, h, isGIF)
}

// localHasValidMedia reports whether meta has at least one verified primary
// media file (video, image, motion, audio) on disk in meta.ItemDir, including
// locally-modified files whose SHA-256 differs from item.json yet probe as
// valid decodable media. Expired Weibo placeholder GIFs on disk are excluded
// so repairing or replacing a placeholder-only item with an explicit
// unavailable MissingRecord is not blocked as a remote downgrade.
func localHasValidMedia(meta library.ItemMetadata) bool {
	if strings.TrimSpace(meta.ItemDir) == "" {
		return false
	}
	mediaByPath := make(map[string]library.MediaFile, len(meta.Media))
	for _, mf := range meta.Media {
		if mf.Path != "" {
			mediaByPath[mf.Path] = mf
		}
		switch mf.Role {
		case "video", "image", "motion", "audio":
			if mf.Role == "image" && isLocalWeiboPlaceholderMedia(meta, mf.Path, mf.Source, mf.Width, mf.Height, mf.GIF) {
				continue
			}
			if mediaFileIsValidOrModified(meta, mf) {
				return true
			}
		}
	}
	for _, p := range meta.Parts {
		if p.File != "" && mediaIsValidOrLocallyModified(meta, p.File) {
			return true
		}
	}
	if meta.DouyinVideo != nil && meta.DouyinVideo.File != "" && mediaIsValidOrLocallyModified(meta, meta.DouyinVideo.File) {
		return true
	}
	for _, np := range meta.NotePages {
		if np.Image != "" && mediaIsValidOrLocallyModified(meta, np.Image) {
			mf := mediaByPath[np.Image]
			if !isLocalWeiboPlaceholderMedia(meta, np.Image, mf.Source, firstPositiveInt(mf.Width, np.Width), firstPositiveInt(mf.Height, np.Height), np.GIF || mf.GIF) {
				return true
			}
		}
		if (np.Video != "" && mediaIsValidOrLocallyModified(meta, np.Video)) ||
			(np.Motion != "" && mediaIsValidOrLocallyModified(meta, np.Motion)) {
			return true
		}
	}
	return false
}

// localHasProtectedContent reports whether meta represents an existing cached
// item with valid local media or a completed text post that must never be
// silently overwritten by a degraded remote response or V2 edit.
func localHasProtectedContent(meta library.ItemMetadata) bool {
	if localHasValidMedia(meta) {
		return true
	}
	if meta.Status == "complete" && strings.TrimSpace(meta.ItemDir) != "" {
		if _, err := os.Stat(filepath.Join(meta.ItemDir, "item.json")); err == nil {
			return true
		}
	}
	return false
}

func stampCacheStandardAndAssets(meta *library.ItemMetadata, editTs int64, editCount int, assetIDs []string) {
	if meta == nil {
		return
	}
	if editTs > 0 {
		meta.EditTs = editTs
	}
	if editCount > 0 {
		meta.EditCount = editCount
	}
	if len(assetIDs) > 0 {
		cleaned := make([]string, 0, len(assetIDs))
		for _, raw := range assetIDs {
			if tok := library.SanitizeMediaToken(raw); tok != "" {
				cleaned = append(cleaned, tok)
			}
		}
		if len(cleaned) > 0 {
			meta.AssetIDs = cleaned
		}
	}
	targetStd := library.SiteCacheStandardVersion(meta.Site, meta.Kind)
	// Weibo v4 and Bilibili video v3 have conditional stamping rules (handled by
	// weibo_plan.go after /oslarge/ deferral checks and video.go after saveVideoExtras).
	if strings.EqualFold(meta.Site, "weibo") ||
		(strings.EqualFold(meta.Site, "bilibili") && strings.EqualFold(meta.Kind, "video")) {
		targetStd = library.CurrentCacheStandardVersion
	}
	if meta.Status == "complete" && len(meta.Missing) == 0 && meta.CacheStandardVersion < targetStd {
		meta.CacheStandardVersion = targetStd
	}
	if library.IsMediaIDProtectedSite(meta.Site) {
		if !library.ItemHasMissingMediaIDs(*meta) {
			meta.NeedsMediaIDBackfill = false
		}
	} else {
		meta.NeedsMediaIDBackfill = false
	}
}

// --- Sanitization & Fingerprinting Helpers ---

var (
	reConflictURL     = regexp.MustCompile(`(?i)https?://\S+|//\S+`)
	reConflictSpace   = regexp.MustCompile(`\s+`)
	reQueryKeyValSpan = regexp.MustCompile(`(?i)\b[a-z0-9_-]{2,32}=[^\s,&;]+`)
)

func sanitizeConflictText(raw string, maxRunes int) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	s = reConflictURL.ReplaceAllString(s, "")
	s = reQueryKeyValSpan.ReplaceAllString(s, "")
	for _, bad := range []string{
		"weibocdn.com", "sinaimg.cn", "twimg.com", "douyinvod.com", "byteimg.com",
		"hdslb.com", "bilivideo.com", "pscp.tv", "periscope.tv",
		"sessdata", "bili_jct", "sessionid", "auth_token", "ct0", "wbpsess", "xsrf-token",
		"a_bogus", "x-bogus", "x-signature", "ssig", "upsig", "w_rid",
	} {
		lower := strings.ToLower(s)
		for {
			idx := strings.Index(lower, bad)
			if idx < 0 {
				break
			}
			s = s[:idx] + s[idx+len(bad):]
			lower = strings.ToLower(s)
		}
	}
	s = strings.NewReplacer("?", " ", "&", " ", "=", " ").Replace(s)
	s = strings.TrimSpace(reConflictSpace.ReplaceAllString(s, " "))
	if maxRunes > 0 {
		runes := []rune(s)
		if len(runes) > maxRunes {
			s = strings.TrimSpace(string(runes[:maxRunes])) + "…"
		}
	}
	return s
}

func sanitizeConflictNotice(n ConflictNotice) ConflictNotice {
	if canon, ok := library.ValidateCanonicalItemKey(n.ItemKey); ok {
		n.ItemKey = canon
	} else {
		n.ItemKey = sanitizeConflictText(n.ItemKey, 120)
	}
	n.Site = strings.ToLower(strings.TrimSpace(n.Site))
	n.Kind = strings.ToLower(strings.TrimSpace(n.Kind))
	n.TargetID = sanitizeConflictText(n.TargetID, 80)
	n.AuthorUID = sanitizeConflictText(n.AuthorUID, 120)
	n.AuthorName = sanitizeConflictText(n.AuthorName, 80)
	n.Title = sanitizeConflictText(n.Title, 120)
	n.Origin = sanitizeConflictText(n.Origin, 32)
	switch n.ReasonKind {
	case ConflictReasonParts, ConflictReasonMedia, ConflictReasonText, ConflictReasonMismatch:
	default:
		n.ReasonKind = ConflictReasonMismatch
	}
	n.LocalSummary = sanitizeConflictText(n.LocalSummary, 160)
	n.RemoteSummary = sanitizeConflictText(n.RemoteSummary, 160)
	fp := strings.ToLower(strings.TrimSpace(n.RemoteFingerprint))
	if len(fp) != 64 || !isLowerHex(fp) {
		sum := sha256.Sum256([]byte(n.ItemKey + "|" + n.ReasonKind + "|" + n.RemoteSummary))
		fp = hex.EncodeToString(sum[:])
	}
	n.RemoteFingerprint = fp
	return n
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

func computeFingerprint(parts ...string) string {
	h := sha256.New()
	for i, p := range parts {
		if i > 0 {
			_, _ = h.Write([]byte("|"))
		}
		_, _ = h.Write([]byte(strings.TrimSpace(p)))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func conflictOriginFromTask(t *Task) string {
	if t == nil {
		return "download"
	}
	switch strings.ToLower(strings.TrimSpace(t.Source)) {
	case "queue":
		return "full_cache"
	case "auto":
		return "auto_cache"
	case "manual", "":
		return "manual"
	default:
		return "download"
	}
}

// DurationChangedSubstantively reports whether two positive media durations
// differ beyond DEC-060 tolerance (max(2s, 3% of localSec)).
func DurationChangedSubstantively(localSec, remoteSec int) bool {
	return durationChangedSubstantively(localSec, remoteSec)
}

func durationChangedSubstantively(localSec, remoteSec int) bool {
	if localSec <= 0 || remoteSec <= 0 {
		return false
	}
	diff := math.Abs(float64(localSec - remoteSec))
	tol := math.Max(2.0, float64(localSec)*0.03)
	return diff > tol
}

func normalizeCompareText(s string) string {
	return NormalizeConflictText(s)
}

func looksLikeTruncatedPrefix(shortText, fullText string) bool {
	return LooksLikeTruncatedTextPrefix(shortText, fullText)
}

func preserveMonotonicText(localText, remoteText string, editAdvanced bool) string {
	if editAdvanced {
		return remoteText
	}
	if strings.TrimSpace(remoteText) == "" && strings.TrimSpace(localText) != "" {
		return localText
	}
	if looksLikeTruncatedPrefix(remoteText, localText) {
		return localText
	}
	return remoteText
}

// --- Bilibili Video & Dynamic Classification + Staged Execution ---

func bilibiliVideoAssetIDsFromPages(pages []site.VideoPage) []string {
	out := make([]string, 0, len(pages))
	for _, p := range pages {
		if p.CID > 0 {
			if tok := library.SanitizeMediaToken(fmt.Sprintf("P%02d_%d", p.Page, p.CID)); tok != "" {
				out = append(out, tok)
			}
		}
	}
	return out
}

func bilibiliVideoAssetIDsFromParts(parts []library.VideoPartRecord) []string {
	sorted := append([]library.VideoPartRecord(nil), parts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Page < sorted[j].Page })
	out := make([]string, 0, len(sorted))
	for _, p := range sorted {
		if p.CID > 0 {
			if tok := library.SanitizeMediaToken(fmt.Sprintf("P%02d_%d", p.Page, p.CID)); tok != "" {
				out = append(out, tok)
			}
		}
	}
	return out
}

func classifyBilibiliVideoCIDRelation(cachedParts []library.VideoPartRecord, remotePages []site.VideoPage) (string, string) {
	if len(cachedParts) == 0 {
		return "", ""
	}
	sortedLocal := append([]library.VideoPartRecord(nil), cachedParts...)
	sort.Slice(sortedLocal, func(i, j int) bool { return sortedLocal[i].Page < sortedLocal[j].Page })
	sortedRemote := append([]site.VideoPage(nil), remotePages...)
	sort.Slice(sortedRemote, func(i, j int) bool { return sortedRemote[i].Page < sortedRemote[j].Page })

	allHaveCID := true
	for _, lp := range sortedLocal {
		if lp.CID <= 0 {
			allHaveCID = false
			break
		}
	}
	if allHaveCID {
		for _, rp := range sortedRemote {
			if rp.CID <= 0 {
				allHaveCID = false
				break
			}
		}
	}

	if allHaveCID {
		// DEC-102: Pure addition or exact match (Local ⊆ Remote at matching page slots, unchanged durations).
		// Requiring rp.Page == lp.Page prevents a prepended new part from silently shifting existing
		// P01..PN numbers out of order against local Pxx.mp4 / Pxx.danmaku.xml files.
		if len(sortedLocal) <= len(sortedRemote) {
			remoteByPage := make(map[int]site.VideoPage, len(sortedRemote))
			for _, rp := range sortedRemote {
				remoteByPage[rp.Page] = rp
			}
			allMatched := true
			for _, lp := range sortedLocal {
				rp, existsAtPage := remoteByPage[lp.Page]
				if !existsAtPage || rp.CID != lp.CID {
					allMatched = false
					break
				}
				if durationChangedSubstantively(lp.Duration, rp.Duration) {
					return ConflictReasonParts, fmt.Sprintf("P%02d 时长变化（%ds -> %ds）", lp.Page, lp.Duration, rp.Duration)
				}
			}
			if allMatched {
				return "", ""
			}
		}

		// DEC-102: Pure deletion (Remote ⊂ Local in order, non-empty remote, unchanged durations).
		// Local keeps author-removed parts intact without raising a conflict.
		if len(sortedRemote) > 0 && len(sortedRemote) < len(sortedLocal) {
			lIdx := 0
			allMatched := true
			for _, rp := range sortedRemote {
				found := false
				for lIdx < len(sortedLocal) {
					lp := sortedLocal[lIdx]
					lIdx++
					if lp.CID == rp.CID {
						if durationChangedSubstantively(lp.Duration, rp.Duration) {
							return ConflictReasonParts, fmt.Sprintf("P%02d 时长变化（%ds -> %ds）", lp.Page, lp.Duration, rp.Duration)
						}
						found = true
						break
					}
				}
				if !found {
					allMatched = false
					break
				}
			}
			if allMatched {
				return "", ""
			}
		}

		// Otherwise there is a genuine replacement, reorder, duration change, or mixed delete+add.
		remoteByPage := make(map[int]site.VideoPage, len(sortedRemote))
		remoteByCID := make(map[int64]site.VideoPage, len(sortedRemote))
		for _, vp := range sortedRemote {
			remoteByPage[vp.Page] = vp
			remoteByCID[vp.CID] = vp
		}
		for _, lp := range sortedLocal {
			if rp, ok := remoteByCID[lp.CID]; ok && durationChangedSubstantively(lp.Duration, rp.Duration) {
				return ConflictReasonParts, fmt.Sprintf("P%02d 时长变化（%ds -> %ds）", lp.Page, lp.Duration, rp.Duration)
			}
		}
		for _, lp := range sortedLocal {
			rp, hasPage := remoteByPage[lp.Page]
			if hasPage && rp.CID != lp.CID {
				if moved, wasMoved := remoteByCID[lp.CID]; wasMoved && moved.Page != lp.Page {
					return ConflictReasonParts, fmt.Sprintf("分 P 顺序变更（原 P%02d 移至 P%02d）", lp.Page, moved.Page)
				}
				return ConflictReasonParts, fmt.Sprintf("P%02d 已换源重传（CID 变更）", lp.Page)
			}
		}
		return ConflictReasonParts, fmt.Sprintf("分 P 顺序或内容变更（本地 %dP -> 源站 %dP）", len(sortedLocal), len(sortedRemote))
	}

	// Legacy CID-less fallback: require positive page alignment; pure deletion without CID
	// cannot prove remaining parts are unchanged so keep conservative conflict check.
	remoteByPage := make(map[int]site.VideoPage, len(sortedRemote))
	for _, vp := range sortedRemote {
		remoteByPage[vp.Page] = vp
	}
	for _, lp := range sortedLocal {
		rp, hasPage := remoteByPage[lp.Page]
		if !hasPage {
			return ConflictReasonParts, fmt.Sprintf("源站已移除第 %d P", lp.Page)
		}
		if durationChangedSubstantively(lp.Duration, rp.Duration) {
			return ConflictReasonParts, fmt.Sprintf("P%02d 时长变化（%ds -> %ds）", lp.Page, lp.Duration, rp.Duration)
		}
	}
	return "", ""
}

// classifyBilibiliVideoVsLocal checks part CID/ordering/duration conflicts only.
// Per DEC-076 / #294 (recommended reversible default), Bilibili video title and
// description changes are NOT escalated to content conflicts; instead replaced
// titles/descriptions are monotonically retained in ItemMetadata.TextHistory.
func classifyBilibiliVideoVsLocal(local library.ItemMetadata, detail site.VideoDetail, t *Task) (ConflictNotice, bool, error) {
	if !localHasProtectedContent(local) {
		return ConflictNotice{}, false, nil
	}
	if len(detail.Pages) == 0 && localHasValidMedia(local) {
		return ConflictNotice{}, false, wrapRemoteDegradedMsg("源站投稿分 P 列表为空，已保留本地原文件")
	}

	var cachedParts []library.VideoPartRecord
	for _, p := range local.Parts {
		if p.File != "" && mediaIsValid(local, p.File) {
			cachedParts = append(cachedParts, p)
		}
	}

	reasonKind, diffDetail := classifyBilibiliVideoCIDRelation(cachedParts, detail.Pages)
	if reasonKind == "" {
		return ConflictNotice{}, false, nil
	}

	localSum := fmt.Sprintf("已缓存 %d 个分 P（%s）", max(1, len(cachedParts)), firstNonEmptyStr(local.Title, detail.BVID))
	remoteSum := fmt.Sprintf("源站当前 %d 个分 P，%s", len(detail.Pages), diffDetail)
	fp := BilibiliVideoConflictFingerprint(detail.BVID, detail.Pages, detail.Title, detail.Desc)
	return ConflictNotice{
		ItemKey:           library.CanonicalItemKey("bilibili", "video", detail.BVID),
		Site:              "bilibili",
		Kind:              "video",
		TargetID:          detail.BVID,
		AuthorUID:         strconv.FormatInt(detail.Author.Mid, 10),
		AuthorName:        detail.Author.Name,
		Title:             firstNonEmptyStr(detail.Title, local.Title, detail.BVID),
		Origin:            conflictOriginFromTask(t),
		ReasonKind:        reasonKind,
		LocalSummary:      localSum,
		RemoteSummary:     remoteSum,
		RemoteFingerprint: fp,
		Via:               local.Via,
	}, true, nil
}

func (m *Manager) executeBilibiliVideoConflictReplace(
	ctx context.Context,
	t *Task,
	detail site.VideoDetail,
	localMeta library.ItemMetadata,
	mode string,
	selectedPages []int,
) error {
	if len(detail.Pages) == 0 {
		return wrapRemoteDegradedMsg("源站投稿无可用分 P")
	}
	m.mu.Lock()
	cfg := m.dlSettings
	m.mu.Unlock()

	pageFilter := make(map[int]bool, len(selectedPages))
	for _, p := range selectedPages {
		pageFilter[p] = true
	}
	var targetPages []site.VideoPage
	for _, vp := range detail.Pages {
		if len(pageFilter) > 0 {
			if pageFilter[vp.Page] {
				targetPages = append(targetPages, vp)
			}
			continue
		}
		targetPages = append(targetPages, vp)
	}
	if len(targetPages) == 0 {
		targetPages = []site.VideoPage{detail.Pages[0]}
	}

	stageCapture := conflictStageCaptureFromContext(ctx)
	itemDir := localMeta.ItemDir
	var stageDir string
	if stageCapture != nil {
		stageDir = stageCapture.stageDir
	} else {
		stageDir = filepath.Join(itemDir, library.SwapStageDirPrefix+newSwapToken())
		if err := os.MkdirAll(stageDir, 0o700); err != nil {
			return err
		}
		untrackStage := m.trackActiveStageDir(stageDir)
		defer func() {
			untrackStage()
			_ = library.RemoveTempSubdirSafe(itemDir, stageDir)
		}()
	}

	localByCID := make(map[int64]library.VideoPartRecord, len(localMeta.Parts))
	for _, lp := range localMeta.Parts {
		if lp.CID > 0 && lp.File != "" && mediaIsValid(localMeta, lp.File) {
			localByCID[lp.CID] = lp
		}
	}
	localMediaByPath := make(map[string]library.MediaFile, len(localMeta.Media))
	for _, mf := range localMeta.Media {
		localMediaByPath[mf.Path] = mf
	}

	var v2Media []library.MediaFile
	var v2Parts []library.VideoPartRecord
	var v2Missing []library.MissingRecord
	var expectedPages []int
	for _, vp := range targetPages {
		expectedPages = append(expectedPages, vp.Page)
	}

	forceOverwrite := effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite)
	if stageCapture != nil {
		forceOverwrite = false
	}

	// Stage cover if enabled.
	if cfg.SaveCover && detail.Cover != "" {
		coverURL := site.NormalizeBilibiliImageURL(detail.Cover)
		guessedExt := guessImageExt(coverURL)
		coverRel := "cover" + guessedExt
		isGIFSlot := strings.EqualFold(guessedExt, ".gif")
		stageTask := cloneStageSubtask(t, stageDir)
		savedCover, cErr := m.downloadBilibiliImageStaged(ctx, &stageTask, stageDir, localMeta, false, "cover", coverRel, coverURL, 0, 0, isGIFSlot)
		if cErr == nil && savedCover != nil {
			v2Media = append(v2Media, *savedCover)
		} else if isStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
			return cErr
		} else {
			// Reuse verified local cover if present (never on manual ForceOverwrite).
			reused := false
			if !forceOverwrite {
				for _, mf := range localMeta.Media {
					if mf.Role == "cover" && mediaIsValid(localMeta, mf.Path) {
						if cn, csha, rErr := copyVerifiedFileToStage(itemDir, mf.Path, mf.SHA256, stageDir); rErr == nil {
							cp := mf
							cp.Bytes, cp.SHA256 = cn, csha
							v2Media = append(v2Media, cp)
							reused = true
						}
						break
					}
				}
			}
			if !reused {
				v2Missing = append(v2Missing, library.MissingRecord{Item: "cover", Reason: "封面保存失败 (" + site.KindOf(cErr) + ")"})
			}
		}
	}

	opts := site.PlaySelectionOptions{
		PreferredCodec:      cfg.PreferredVideoCodec,
		CodecOrder:          cfg.CodecOrder,
		PreferLosslessAudio: cfg.PreferLosslessAudio,
		PreferDolbyAudio:    cfg.PreferDolbyAudio,
		TargetQn:            targetQuality(cfg.VideoQuality),
	}

	reuseLocalPartToStage := func(vp site.VideoPage, lp library.VideoPartRecord) (library.VideoPartRecord, []library.MediaFile, error) {
		mp4Rel := fmt.Sprintf("P%02d.mp4", vp.Page)
		srcMF := localMediaByPath[lp.File]
		n, sha, err := copyVerifiedFileToStage(itemDir, lp.File, srcMF.SHA256, stageDir)
		if err != nil {
			return library.VideoPartRecord{}, nil, err
		}
		outPart := lp
		outPart.Page = vp.Page
		outPart.Title = firstNonEmptyStr(vp.Title, lp.Title)
		outPart.File = mp4Rel
		var stagedFiles []library.MediaFile
		vidMF := srcMF
		vidMF.Role = "video"
		vidMF.Path = mp4Rel
		vidMF.Bytes = n
		vidMF.SHA256 = sha
		if vidMF.Duration == 0 {
			vidMF.Duration = lp.Duration
		}
		stagedFiles = append(stagedFiles, vidMF)

		// Copy verified sidecar audio if present (defragmenting legacy .m4s in stageDir if needed).
		if lp.Audio.SavedAs != "" && lp.Audio.SavedAs != lp.File && mediaIsValid(localMeta, lp.Audio.SavedAs) {
			audRel := fmt.Sprintf("P%02d.audio-%d.m4a", vp.Page, lp.Audio.Quality)
			aMF := localMediaByPath[lp.Audio.SavedAs]
			if an, asha, aErr := copyVerifiedFileToStageFromDstRel(itemDir, lp.Audio.SavedAs, aMF.SHA256, stageDir, audRel); aErr == nil {
				if audStaged, pErr := stagedFullPath(stageDir, audRel); pErr == nil {
					if needs, nErr := NeedsAudioM4SDefragment(audStaged); nErr == nil && needs {
						if defragSum, dErr := DefragmentAudioM4SContext(ctx, audStaged, audStaged); dErr == nil {
							an, asha = defragSum.FileBytes, defragSum.SHA256
						}
					}
				}
				outPart.Audio.SavedAs = audRel
				stagedFiles = append(stagedFiles, library.MediaFile{Role: "audio", Path: audRel, Bytes: an, SHA256: asha})
			}
		} else if outPart.Audio.SavedAs == lp.File {
			outPart.Audio.SavedAs = mp4Rel
		}

		// Copy verified danmaku snapshot if present.
		if lp.Danmaku != "" && mediaIsValid(localMeta, lp.Danmaku) {
			dmRel := fmt.Sprintf("P%02d.danmaku.xml", vp.Page)
			dMF := localMediaByPath[lp.Danmaku]
			if dn, dsha, dErr := copyVerifiedFileToStageFromDstRel(itemDir, lp.Danmaku, dMF.SHA256, stageDir, dmRel); dErr == nil {
				outPart.Danmaku = dmRel
				outPart.DanmakuState = "saved"
				stagedFiles = append(stagedFiles, library.MediaFile{Role: "danmaku", Path: dmRel, Bytes: dn, SHA256: dsha})
			}
		}

		// Copy verified subtitles if present.
		if len(lp.SubtitleTracks) > 0 {
			var keptSubs []string
			var keptTracks []library.PartSubtitleInfo
			for _, tr := range lp.SubtitleTracks {
				lang := library.SanitizeFileName(tr.Language)
				if lang == "" {
					lang = "und"
				}
				vttDst := fmt.Sprintf("P%02d.%s.vtt", vp.Page, lang)
				srtDst := fmt.Sprintf("P%02d.%s.srt", vp.Page, lang)
				if mediaIsValid(localMeta, tr.VTT) && mediaIsValid(localMeta, tr.SRT) {
					vMF, sMF := localMediaByPath[tr.VTT], localMediaByPath[tr.SRT]
					vn, vsha, vErr := copyVerifiedFileToStageFromDstRel(itemDir, tr.VTT, vMF.SHA256, stageDir, vttDst)
					sn, ssha, sErr := copyVerifiedFileToStageFromDstRel(itemDir, tr.SRT, sMF.SHA256, stageDir, srtDst)
					if vErr == nil && sErr == nil {
						keptSubs = append(keptSubs, vttDst, srtDst)
						tr.VTT, tr.SRT = vttDst, srtDst
						keptTracks = append(keptTracks, tr)
						stagedFiles = append(stagedFiles,
							library.MediaFile{Role: "subtitle", Path: vttDst, Bytes: vn, SHA256: vsha},
							library.MediaFile{Role: "subtitle", Path: srtDst, Bytes: sn, SHA256: ssha},
						)
					}
				}
			}
			outPart.Subtitles = keptSubs
			outPart.SubtitleTracks = keptTracks
		}
		return outPart, stagedFiles, nil
	}

	for _, vp := range targetPages {
		if err := ctx.Err(); err != nil {
			return err
		}
		lp, hasSameCID := localByCID[vp.CID]
		// DEC-108: Positive-ID unchanged local V1 part reuse during conflict staging/resolution
		// (skips redundant PlayURL + re-download when no quality upgrade is available; ForceOverwrite still re-downloads).
		if !forceOverwrite && hasSameCID && !bilibiliPartHasUpgradeAvailable(lp, cfg) {
			if reusedPart, reusedFiles, rErr := reuseLocalPartToStage(vp, lp); rErr == nil {
				v2Parts = append(v2Parts, reusedPart)
				v2Media = append(v2Media, reusedFiles...)
				if len(reusedFiles) > 0 {
					m.setFileProgress(t, "video", reusedPart.File, "completed", reusedFiles[0].Bytes, reusedFiles[0].Bytes, 0)
				}
				continue
			}
		}
		partRec, partFiles, dlErr := m.stageSingleBilibiliPart(ctx, t, detail.BVID, detail.AID, vp, opts, cfg, stageDir, hasSameCID, lp, itemDir, localMeta)
		if dlErr != nil {
			// Invariant #3: on mixed V2 edits, if an unchanged CID fails remote download
			// because CDN expired or degraded, reuse the verified local V1 part (never on manual ForceOverwrite).
			if !forceOverwrite && hasSameCID && ctx.Err() == nil && !isStorageError(dlErr) && !isStopError(dlErr) {
				reusedPart, reusedFiles, rErr := reuseLocalPartToStage(vp, lp)
				if rErr == nil {
					v2Parts = append(v2Parts, reusedPart)
					v2Media = append(v2Media, reusedFiles...)
					if len(reusedFiles) > 0 {
						m.setFileProgress(t, "video", reusedPart.File, "completed", reusedFiles[0].Bytes, reusedFiles[0].Bytes, 0)
					}
					continue
				}
			}
			if isStopError(dlErr) || isStorageError(dlErr) || ctx.Err() != nil {
				return dlErr
			}
			if stageCapture != nil && len(targetPages) > 1 {
				stageCapture.degraded = true
				if stageCapture.degradedMsg == "" {
					stageCapture.degradedMsg = sanitizeConflictText(dlErr.Error(), 200)
				}
				v2Missing = append(v2Missing, library.MissingRecord{
					Item:   fmt.Sprintf("P%02d.mp4", vp.Page),
					Reason: sanitizeConflictText(dlErr.Error(), 120),
				})
				continue
			}
			if isDegradedSiteError(dlErr) {
				return wrapRemoteDegraded(dlErr)
			}
			return dlErr
		}
		v2Parts = append(v2Parts, partRec)
		v2Media = append(v2Media, partFiles...)
		if forceOverwrite && partRec.DanmakuState == "missing" {
			v2Missing = append(v2Missing, library.MissingRecord{
				Item:   fmt.Sprintf("P%02d.danmaku.xml", vp.Page),
				Reason: "弹幕下载失败",
			})
		}
	}

	status := "complete"
	if len(v2Missing) > 0 {
		status = "partial"
		t.Status = "partial"
	}
	v2Meta := library.ItemMetadata{
		Version:         1,
		ID:              "video:" + detail.BVID,
		Site:            "bilibili",
		Kind:            "video",
		Status:          status,
		Title:           localMeta.Title,
		Desc:            localMeta.Desc,
		TextHistory:     append([]library.ItemTextRevision(nil), localMeta.TextHistory...),
		Links:           buildSiteItemLinks(detail.Links, nil),
		URL:             detail.CanonicalURL,
		PubTs:           detail.PubTs,
		CachedAt:        localMeta.CachedAt,
		Duration:        detail.Duration,
		Author:          library.ItemAuthor{Mid: detail.Author.Mid, Name: detail.Author.Name, Face: detail.Author.Face},
		Media:           v2Media,
		Parts:           v2Parts,
		ExpectedPages:   expectedPages,
		RemotePartCount: len(detail.Pages),
		Missing:         v2Missing,
		DirectCached:    localMeta.DirectCached || !t.LinkedVideo,
		Via:             localMeta.Via,
		AssetIDs:        bilibiliVideoAssetIDsFromParts(v2Parts),
	}
	replaceSource := "conflict_replace"
	if forceOverwrite {
		replaceSource = "force_recache"
	}
	library.RecordTextHistoryOnUpdate(&v2Meta, detail.Title, detail.Desc, replaceSource, time.Now().UTC())
	for _, p := range v2Parts {
		if bilibiliPartHasUpgradeAvailable(p, cfg) {
			v2Meta.UpgradeAvailable = true
			v2Meta.UpgradeHint = "当前缓存低于站点可提供的最高档"
			break
		}
	}

	if stageCapture != nil {
		if localHasValidMedia(localMeta) && !stagedMetaHasPrimaryMedia(v2Meta, stageDir) {
			return wrapRemoteDegradedMsg("源站未返回可用媒体文件，已保留本地原文件")
		}
		stageCapture.meta = v2Meta
		stageCapture.hasMeta = true
		return nil
	}

	saved, err := m.commitStagedItemSwap(itemDir, localMeta, true, v2Meta, stageDir, mode, forceOverwrite)
	if err != nil {
		return err
	}
	t.ItemKey = saved.ItemKey
	return nil
}

func (m *Manager) stageSingleBilibiliPart(
	ctx context.Context,
	parentTask *Task,
	bvid string,
	aid int64,
	page site.VideoPage,
	opts site.PlaySelectionOptions,
	cfg settings.DownloadSettings,
	stageDir string,
	hasSameCID bool,
	localPart library.VideoPartRecord,
	localItemDir string,
	localMeta library.ItemMetadata,
) (library.VideoPartRecord, []library.MediaFile, error) {
	if m.client == nil {
		return library.VideoPartRecord{}, nil, m.requireBiliAuth("download:video")
	}
	partOpts := opts
	partOpts.ExpectedDurationSec = page.Duration
	plan, err := m.client.PlayURL(ctx, bvid, page.CID, partOpts)
	if err != nil {
		return library.VideoPartRecord{}, nil, err
	}
	if hasSameCID && localPart.Video.Quality > 0 {
		if site.BilibiliCompareVideoQuality(
			plan.Video.Quality, plan.Video.Width, plan.Video.Height,
			localPart.Video.Quality, localPart.Video.Width, localPart.Video.Height,
		) < 0 {
			if parentTask != nil && plan.Available.DowngradeHint != "" && parentTask.QualityHint == "" {
				parentTask.QualityHint = plan.Available.DowngradeHint
			}
			localPartBytes := findBilibiliPartLocalBytes(localMeta, localPart)
			reason := bilibiliPartDowngradeReason(
				page.Page, localPart.Video, localPart.Audio, localPartBytes,
				plan.Mode, plan.Video, 0, plan.Audio,
				true, false,
			)
			return library.VideoPartRecord{}, nil, wrapRemoteDegradedMsg(formatQualityDowngradesMessage([]qualityDowngradeReason{reason}, "已保留本地原文件"))
		}
	}

	mp4Rel := fmt.Sprintf("P%02d.mp4", page.Page)
	mp4Staged, err := stagedFullPath(stageDir, mp4Rel)
	if err != nil {
		return library.VideoPartRecord{}, nil, err
	}
	subTask := cloneStageSubtask(parentTask, stageDir)

	var refreshed *site.PlayPlan
	refresh := func() (site.PlayPlan, error) {
		if refreshed != nil {
			return *refreshed, nil
		}
		fresh, rErr := m.client.PlayURL(ctx, bvid, page.CID, partOpts)
		if rErr == nil {
			refreshed = &fresh
		}
		return fresh, rErr
	}
	videoURLsFor := func(cand site.SelectedVideoStream) func() ([]string, error) {
		return func() ([]string, error) {
			fresh, rErr := refresh()
			if rErr != nil {
				return nil, rErr
			}
			if fresh.Mode != plan.Mode {
				return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "续传地址画质变化"}
			}
			matched, ok := fresh.VideoStreamMatching(cand.Quality, cand.CodecID, cand.Codecs)
			if !ok {
				return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "续传地址画质变化"}
			}
			return matched.URLs, nil
		}
	}
	audioURLsFor := func(cand site.SelectedAudioStream) func() ([]string, error) {
		return func() ([]string, error) {
			fresh, rErr := refresh()
			if rErr != nil {
				return nil, rErr
			}
			matched, ok := fresh.AudioStreamMatching(cand.Quality, cand.Codecs)
			if !ok {
				return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "续传地址音质变化"}
			}
			return matched.URLs, nil
		}
	}

	var outFiles []library.MediaFile
	part := library.VideoPartRecord{
		CID:      page.CID,
		Page:     page.Page,
		Title:    page.Title,
		Duration: page.Duration,
		File:     mp4Rel,
		Video: library.PartVideoInfo{
			Quality:     plan.Video.Quality,
			QualityName: plan.Video.QualityName,
			CodecID:     plan.Video.CodecID,
			Codecs:      plan.Video.Codecs,
			Width:       plan.Video.Width,
			Height:      plan.Video.Height,
			FrameRate:   plan.Video.FrameRate,
			Bitrate:     int64(plan.Video.Bandwidth),
		},
		Available: availableRecord(plan),
	}

	var summary MuxTrackSummary
	if plan.Mode == "dash" {
		videoCandidates := make([]site.SelectedVideoStream, 0, 1+len(plan.FallbackVideos))
		videoCandidates = append(videoCandidates, plan.Video)
		videoCandidates = append(videoCandidates, plan.FallbackVideos...)

		var (
			chosenVideo site.SelectedVideoStream
			vPath       string
			firstErr    error
			lastErr     error
			downloaded  bool
		)
		for idx, cand := range videoCandidates {
			candPath := filepath.Join(stageDir, fmt.Sprintf("%sP%02d.video-%d-%d.m4s", storage.TempPrefix, page.Page, cand.Quality, cand.CodecID))
			if _, _, dErr := m.downloadStreamWithRefresh(ctx, cand.URLs, candPath, &subTask, videoURLsFor(cand)); dErr == nil {
				chosenVideo = cand
				vPath = candPath
				downloaded = true
				break
			} else {
				if firstErr == nil {
					firstErr = dErr
				}
				lastErr = dErr
				if idx+1 >= len(videoCandidates) || !shouldFallbackBilibiliVideoCodec(ctx, candPath, dErr) {
					break
				}
				nextCand := videoCandidates[idx+1]
				_ = os.Remove(candPath + ".part")
				m.logf("INFO", "download codec fallback: site=bilibili task=%s page=P%02d qn=%d from_codec=%d to_codec=%d",
					taskLogID(parentTask), page.Page, cand.Quality, cand.CodecID, nextCand.CodecID)
			}
		}
		if !downloaded {
			return library.VideoPartRecord{}, nil, selectBilibiliVideoFallbackError(firstErr, lastErr)
		}
		part.Video = library.PartVideoInfo{
			Quality:     chosenVideo.Quality,
			QualityName: chosenVideo.QualityName,
			CodecID:     chosenVideo.CodecID,
			Codecs:      chosenVideo.Codecs,
			Width:       chosenVideo.Width,
			Height:      chosenVideo.Height,
			FrameRate:   chosenVideo.FrameRate,
			Bitrate:     int64(chosenVideo.Bandwidth),
		}
		var aPath string
		if plan.Audio != nil {
			part.Audio = library.PartAudioInfo{Quality: plan.Audio.Quality, Name: plan.Audio.Name, SavedAs: mp4Rel}
			mainAudio := plan.Audio
			isHigh := plan.Audio.Quality == 30250 || plan.Audio.Quality == 30251
			if isHigh {
				sideRel := fmt.Sprintf("P%02d.audio-%d.m4a", page.Page, plan.Audio.Quality)
				sideStaged, sErr := stagedFullPath(stageDir, sideRel)
				if sErr != nil {
					return library.VideoPartRecord{}, nil, sErr
				}
				rawHighPath := filepath.Join(stageDir, fmt.Sprintf("%sP%02d.audio-%d.raw.m4s", storage.TempPrefix, page.Page, plan.Audio.Quality))
				if _, _, aErr := m.downloadStreamWithRefresh(ctx, plan.Audio.URLs, rawHighPath, &subTask, audioURLsFor(*plan.Audio)); aErr != nil {
					if plan.FallbackAudio != nil && shouldFallbackBilibiliAudio(ctx, rawHighPath, aErr) {
						_ = os.Remove(rawHighPath)
						_ = os.Remove(rawHighPath + ".part")
						m.logf("INFO", "download audio fallback: site=bilibili task=%s page=P%02d from_audio=%d to_audio=%d",
							taskLogID(parentTask), page.Page, plan.Audio.Quality, plan.FallbackAudio.Quality)
						isHigh = false
						mainAudio = plan.FallbackAudio
						part.Audio = library.PartAudioInfo{Quality: plan.FallbackAudio.Quality, Name: plan.FallbackAudio.Name, SavedAs: mp4Rel}
					} else {
						_ = os.Remove(rawHighPath)
						return library.VideoPartRecord{}, nil, aErr
					}
				} else {
					sideSummary, dErr := DefragmentAudioM4SContext(ctx, rawHighPath, sideStaged)
					if dErr != nil {
						_ = os.Remove(rawHighPath)
						_ = os.Remove(sideStaged)
						return library.VideoPartRecord{}, nil, dErr
					}
					part.Audio.SavedAs = sideRel
					outFiles = append(outFiles, library.MediaFile{Role: "audio", Path: sideRel, Bytes: sideSummary.FileBytes, SHA256: sideSummary.SHA256})
					if plan.FallbackAudio != nil {
						_ = os.Remove(rawHighPath)
						mainAudio = plan.FallbackAudio
					} else {
						// Reuse rawHighPath directly to mux plan.Audio into Pxx.mp4 when no AAC fallback exists.
						aPath = rawHighPath
						mainAudio = nil
					}
				}
			} else if hasSameCID && !effectiveForceOverwrite(ctx, parentTask.Source, parentTask.ForceOverwrite) && localPart.Audio.SavedAs != "" && localPart.Audio.SavedAs != localPart.File && mediaIsValid(localMeta, localPart.Audio.SavedAs) {
				// Monotonic protection (Invariant #4): preserve verified local Hi-Res/Dolby sidecar audio!
				sideRel := fmt.Sprintf("P%02d.audio-%d.m4a", page.Page, localPart.Audio.Quality)
				var wantSHA string
				for _, mf := range localMeta.Media {
					if mf.Path == localPart.Audio.SavedAs {
						wantSHA = mf.SHA256
						break
					}
				}
				if sn, ssha, cErr := copyVerifiedFileToStageFromDstRel(localItemDir, localPart.Audio.SavedAs, wantSHA, stageDir, sideRel); cErr == nil {
					if sideStaged, pErr := stagedFullPath(stageDir, sideRel); pErr == nil {
						if needs, nErr := NeedsAudioM4SDefragment(sideStaged); nErr == nil && needs {
							if defragSum, dErr := DefragmentAudioM4SContext(ctx, sideStaged, sideStaged); dErr == nil {
								sn, ssha = defragSum.FileBytes, defragSum.SHA256
							}
						}
					}
					part.Audio = library.PartAudioInfo{Quality: localPart.Audio.Quality, Name: localPart.Audio.Name, SavedAs: sideRel}
					outFiles = append(outFiles, library.MediaFile{Role: "audio", Path: sideRel, Bytes: sn, SHA256: ssha})
				}
			}
			if mainAudio != nil {
				audioCandidates := buildBilibiliAudioCandidates(*mainAudio, plan.FallbackAudios, 0, false)
				var (
					chosenAudio     site.SelectedAudioStream
					firstAudioErr   error
					lastAudioErr    error
					audioDownloaded bool
				)
				for idx, cand := range audioCandidates {
					candPath := filepath.Join(stageDir, fmt.Sprintf("%sP%02d.audio-%d.m4s", storage.TempPrefix, page.Page, cand.Quality))
					if _, _, aErr := m.downloadStreamWithRefresh(ctx, cand.URLs, candPath, &subTask, audioURLsFor(cand)); aErr == nil {
						chosenAudio = cand
						aPath = candPath
						audioDownloaded = true
						break
					} else {
						if firstAudioErr == nil {
							firstAudioErr = aErr
						}
						lastAudioErr = aErr
						if idx+1 >= len(audioCandidates) || !shouldFallbackBilibiliAudio(ctx, candPath, aErr) {
							break
						}
						nextCand := audioCandidates[idx+1]
						_ = os.Remove(candPath + ".part")
						m.logf("INFO", "download audio fallback: site=bilibili task=%s page=P%02d from_audio=%d to_audio=%d",
							taskLogID(parentTask), page.Page, cand.Quality, nextCand.Quality)
					}
				}
				if !audioDownloaded {
					return library.VideoPartRecord{}, nil, selectBilibiliVideoFallbackError(firstAudioErr, lastAudioErr)
				}
				if !isHigh && part.Audio.SavedAs == mp4Rel {
					part.Audio.Quality = chosenAudio.Quality
					part.Audio.Name = chosenAudio.Name
				}
			}
		}
		muxTmp := storage.TempSiblingPath(mp4Staged)
		summary, err = MuxDASHFilesContext(ctx, vPath, aPath, muxTmp)
		if err == nil {
			err = validateVideoOutput(summary, page.Duration, aPath != "")
		}
		if err != nil {
			_ = os.Remove(muxTmp)
			return library.VideoPartRecord{}, nil, err
		}
		if err := os.Rename(muxTmp, mp4Staged); err != nil {
			_ = os.Remove(muxTmp)
			return library.VideoPartRecord{}, nil, err
		}
		_ = os.Remove(vPath)
		if aPath != "" {
			_ = os.Remove(aPath)
		}
	} else {
		rawStage := mp4Staged + stageSuffix
		if _, _, err := m.downloadStreamWithRefresh(ctx, plan.Video.URLs, rawStage, &subTask, videoURLsFor(plan.Video)); err != nil {
			return library.VideoPartRecord{}, nil, err
		}
		summary, err = EnsureSingleMP4Context(ctx, rawStage, float64(page.Duration))
		if err != nil {
			_ = os.Remove(rawStage)
			return library.VideoPartRecord{}, nil, err
		}
		if err := os.Rename(rawStage, mp4Staged); err != nil {
			_ = os.Remove(rawStage)
			return library.VideoPartRecord{}, nil, err
		}
	}

	backfillBilibiliPartVideoFromSummary(&part.Video, summary, plan.Mode != "dash")

	outFiles = append(outFiles, library.MediaFile{
		Role:     "video",
		Path:     mp4Rel,
		Bytes:    summary.FileBytes,
		SHA256:   summary.SHA256,
		Width:    summary.Width,
		Height:   summary.Height,
		Duration: int(math.Round(summary.DurationSec)),
	})
	m.setFileProgress(parentTask, "video", mp4Rel, "completed", summary.FileBytes, summary.FileBytes, 0)

	forceOverwrite := effectiveForceOverwrite(ctx, parentTask.Source, parentTask.ForceOverwrite)
	reuseMonotonic := hasSameCID && !forceOverwrite

	// Supplements: preserve monotonic danmaku/subtitles when same CID (unless manual ForceOverwrite), otherwise fetch fresh.
	dmRel := fmt.Sprintf("P%02d.danmaku.xml", page.Page)
	if !cfg.SaveDanmaku {
		part.DanmakuState = "skipped"
	} else if reuseMonotonic && localPart.Danmaku != "" && mediaIsValid(localMeta, localPart.Danmaku) {
		var wantSHA string
		for _, mf := range localMeta.Media {
			if mf.Path == localPart.Danmaku {
				wantSHA = mf.SHA256
				break
			}
		}
		if dn, dsha, cErr := copyVerifiedFileToStageFromDstRel(localItemDir, localPart.Danmaku, wantSHA, stageDir, dmRel); cErr == nil {
			part.Danmaku = dmRel
			part.DanmakuState = "saved"
			outFiles = append(outFiles, library.MediaFile{Role: "danmaku", Path: dmRel, Bytes: dn, SHA256: dsha})
		}
	} else {
		if raw, dErr := m.client.DanmakuXMLWithOptions(ctx, page.CID, page.Duration, site.DanmakuOptions{BVID: bvid, AID: aid}); dErr == nil && len(raw) > 0 {
			if dn, dsha, wErr := writeBytesToStage(stageDir, dmRel, raw); wErr == nil {
				part.Danmaku = dmRel
				part.DanmakuState = "saved"
				outFiles = append(outFiles, library.MediaFile{Role: "danmaku", Path: dmRel, Bytes: dn, SHA256: dsha})
			}
		} else {
			part.DanmakuState = "missing"
		}
	}

	if reuseMonotonic && len(localPart.Chapters) > 0 {
		part.Chapters = append([]library.VideoChapter(nil), localPart.Chapters...)
	}
	if reuseMonotonic && (localPart.ChaptersChecked || len(localPart.Chapters) > 0) {
		part.ChaptersChecked = true
	}
	if !cfg.SaveSubtitles {
		part.SubtitleState = "skipped"
		if !part.ChaptersChecked && len(part.Chapters) == 0 {
			extras, cErr := m.client.MissingSubtitlesAndChapters(ctx, bvid, page.CID, false, nil, false)
			if cErr != nil && (isStopError(cErr) || ctx.Err() != nil) {
				return library.VideoPartRecord{}, nil, cErr
			}
			if cErr == nil {
				part.ChaptersChecked = true
			}
			if len(extras.Chapters) > 0 {
				part.Chapters = convertVideoChapters(extras.Chapters)
			}
		}
	} else {
		var savedLangs []string
		if reuseMonotonic {
			for _, tr := range localPart.SubtitleTracks {
				if mediaIsValid(localMeta, tr.VTT) && mediaIsValid(localMeta, tr.SRT) {
					lang := library.SanitizeFileName(tr.Language)
					if lang == "" {
						lang = "und"
					}
					vttDst := fmt.Sprintf("P%02d.%s.vtt", page.Page, lang)
					srtDst := fmt.Sprintf("P%02d.%s.srt", page.Page, lang)
					var vSHA, sSHA string
					for _, mf := range localMeta.Media {
						if mf.Path == tr.VTT {
							vSHA = mf.SHA256
						}
						if mf.Path == tr.SRT {
							sSHA = mf.SHA256
						}
					}
					vn, vsha, vErr := copyVerifiedFileToStageFromDstRel(localItemDir, tr.VTT, vSHA, stageDir, vttDst)
					sn, ssha, sErr := copyVerifiedFileToStageFromDstRel(localItemDir, tr.SRT, sSHA, stageDir, srtDst)
					if vErr == nil && sErr == nil {
						savedLangs = append(savedLangs, tr.Language)
						part.Subtitles = append(part.Subtitles, vttDst, srtDst)
						tr.VTT, tr.SRT = vttDst, srtDst
						part.SubtitleTracks = append(part.SubtitleTracks, tr)
						outFiles = append(outFiles,
							library.MediaFile{Role: "subtitle", Path: vttDst, Bytes: vn, SHA256: vsha},
							library.MediaFile{Role: "subtitle", Path: srtDst, Bytes: sn, SHA256: ssha},
						)
					}
				}
			}
		}
		extras, sErr := m.client.MissingSubtitlesAndChapters(ctx, bvid, page.CID, cfg.IncludeAI, savedLangs, true)
		if len(extras.Chapters) > 0 {
			part.Chapters = convertVideoChapters(extras.Chapters)
		}
		tracks := extras.Subtitles
		for _, tr := range tracks {
			if tr.ErrorKind != "" {
				continue
			}
			lang := library.SanitizeFileName(tr.Lan)
			if lang == "" {
				lang = "und"
			}
			vttDst := fmt.Sprintf("P%02d.%s.vtt", page.Page, lang)
			srtDst := fmt.Sprintf("P%02d.%s.srt", page.Page, lang)
			vn, vsha, vErr := writeBytesToStage(stageDir, vttDst, tr.VTT)
			sn, ssha, wErr := writeBytesToStage(stageDir, srtDst, tr.SRT)
			if vErr == nil && wErr == nil {
				part.Subtitles = append(part.Subtitles, vttDst, srtDst)
				part.SubtitleTracks = append(part.SubtitleTracks, library.PartSubtitleInfo{
					Language: tr.Lan, Name: tr.LanDoc, AI: tr.AI, VTT: vttDst, SRT: srtDst,
				})
				outFiles = append(outFiles,
					library.MediaFile{Role: "subtitle", Path: vttDst, Bytes: vn, SHA256: vsha},
					library.MediaFile{Role: "subtitle", Path: srtDst, Bytes: sn, SHA256: ssha},
				)
			}
		}
		if sErr == nil {
			part.SubtitleState = "saved"
			part.ChaptersChecked = true
			part.SubtitleIncludesAI = (reuseMonotonic && localPart.SubtitleIncludesAI) || cfg.IncludeAI
		} else {
			part.SubtitleState = "missing"
		}
	}

	return part, outFiles, nil
}

// --- Bilibili Dynamic Conflict Check ---

func stripBilibiliImageProcessingSuffix(p string) string {
	if at := strings.IndexByte(p, '@'); at >= 0 {
		return p[:at]
	}
	return p
}

func cleanBilibiliImageIdentity(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Path != "" {
		base := path.Base(stripBilibiliImageProcessingSuffix(u.Path))
		if tok := library.SanitizeMediaToken(strings.TrimSuffix(base, path.Ext(base))); tok != "" {
			return tok
		}
	}
	return ""
}

func bilibiliSourceKey(rawURL string) string {
	key := sanitizeStoredURL(rawURL)
	if key == "" {
		key, _, _ = strings.Cut(strings.TrimSpace(rawURL), "?")
	}
	if u, err := url.Parse(key); err == nil && u.Path != "" {
		if at := strings.IndexByte(u.Path, '@'); at >= 0 {
			u.Path = u.Path[:at]
			u.RawPath = ""
			return u.String()
		}
		return key
	}
	return stripBilibiliImageProcessingSuffix(key)
}

func isSafeBilibiliDynamicSupersetEnrichment(local library.ItemMetadata, localImages []library.MediaFile, dynImages []site.DynamicMedia, videoRefs []string) bool {
	localVideos, _ := library.DedupeVideoRefs(local.Videos)
	if len(dynImages) < len(localImages) || len(videoRefs) < len(localVideos) {
		return false
	}
	if len(dynImages) == len(localImages) && len(videoRefs) == len(localVideos) {
		return false
	}
	rIdx := 0
	for _, li := range localImages {
		lKey := bilibiliSourceKey(li.Source)
		if lKey == "" {
			return false
		}
		matched := false
		for rIdx < len(dynImages) {
			rKey := bilibiliSourceKey(dynImages[rIdx].URL)
			rIdx++
			if rKey != "" && rKey == lKey {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	vIdx := 0
	for _, lv := range localVideos {
		matched := false
		for vIdx < len(videoRefs) {
			rv := videoRefs[vIdx]
			vIdx++
			if rv == lv {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// matchBilibiliDynamicPureDeletion reports whether remote images/videos are a
// non-empty ordered subset of localImages/localVideos (DEC-102: author removed
// some media while leaving all remaining media unchanged). Returns the matched
// localImages index for each dynImages element.
func matchBilibiliDynamicPureDeletion(localImages []library.MediaFile, localVideos []string, dynImages []site.DynamicMedia, videoRefs []string) ([]int, bool) {
	if len(dynImages)+len(videoRefs) == 0 {
		return nil, false
	}
	if len(dynImages) > len(localImages) || len(videoRefs) > len(localVideos) {
		return nil, false
	}
	if len(dynImages) == len(localImages) && len(videoRefs) == len(localVideos) {
		return nil, false
	}
	matchedImgs := make([]int, len(dynImages))
	lIdx := 0
	for r, di := range dynImages {
		rKey := bilibiliSourceKey(di.URL)
		if rKey == "" {
			return nil, false
		}
		matched := false
		for lIdx < len(localImages) {
			lKey := bilibiliSourceKey(localImages[lIdx].Source)
			curIdx := lIdx
			lIdx++
			if lKey != "" && lKey == rKey {
				matchedImgs[r] = curIdx
				matched = true
				break
			}
		}
		if !matched {
			return nil, false
		}
	}
	lvIdx := 0
	for _, rv := range videoRefs {
		matched := false
		for lvIdx < len(localVideos) {
			lv := localVideos[lvIdx]
			lvIdx++
			if lv == rv {
				matched = true
				break
			}
		}
		if !matched {
			return nil, false
		}
	}
	return matchedImgs, true
}

func parseDynamicImageSlotIndex(relPath string, fallbackIdx int) int {
	base := filepath.Base(filepath.FromSlash(strings.TrimSpace(relPath)))
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	if n, err := strconv.Atoi(stem); err == nil && n > 0 {
		return n - 1
	}
	return fallbackIdx
}

func classifyBilibiliDynamicVsLocal(local library.ItemMetadata, dyn site.DynamicItem, videoRefs []string, t *Task) (ConflictNotice, bool, error) {
	if !localHasProtectedContent(local) {
		return ConflictNotice{}, false, nil
	}
	if dyn.Degraded && local.Status == "complete" && len(local.Missing) == 0 {
		return ConflictNotice{}, false, wrapRemoteDegradedMsg("源站动态已降级或不可用，已保留本地原文件")
	}
	if localHasValidMedia(local) && len(dyn.Images) == 0 && len(videoRefs) == 0 {
		return ConflictNotice{}, false, wrapRemoteDegradedMsg("源站动态已无可用媒体，已保留本地原文件")
	}

	var localImages []library.MediaFile
	for _, mf := range local.Media {
		if mf.Role == "image" {
			localImages = append(localImages, mf)
		}
	}

	localVideos, _ := library.DedupeVideoRefs(local.Videos)
	isPartial := local.Status != "complete" || len(local.Missing) > 0
	safeSuperset := isSafeBilibiliDynamicSupersetEnrichment(local, localImages, dyn.Images, videoRefs)
	_, safePureDeletion := matchBilibiliDynamicPureDeletion(localImages, localVideos, dyn.Images, videoRefs)
	reasonKind := ""
	diffDesc := ""
	if !safeSuperset && !safePureDeletion {
		if len(dyn.Images) < len(localImages) || (!isPartial && len(localImages) != len(dyn.Images)) {
			reasonKind = ConflictReasonMedia
			diffDesc = fmt.Sprintf("配图数量变更（%d 张 -> %d 张）", len(localImages), len(dyn.Images))
		} else {
			for i, li := range localImages {
				slot := parseDynamicImageSlotIndex(li.Path, i)
				if slot < 0 || slot >= len(dyn.Images) {
					reasonKind = ConflictReasonMedia
					diffDesc = fmt.Sprintf("配图数量变更（%d 张 -> %d 张）", len(localImages), len(dyn.Images))
					break
				}
				lSrc := bilibiliSourceKey(li.Source)
				rSrc := bilibiliSourceKey(dyn.Images[slot].URL)
				if lSrc != "" && rSrc != "" && lSrc != rSrc {
					reasonKind = ConflictReasonMedia
					diffDesc = fmt.Sprintf("第 %d 张配图已替换", slot+1)
					break
				}
			}
		}

		if reasonKind == "" && !equalStringSlices(localVideos, videoRefs) {
			reasonKind = ConflictReasonMedia
			diffDesc = "关联投稿视频列表已变更"
		}
	}

	if reasonKind == "" {
		lText := normalizeCompareText(firstNonEmptyStr(local.Text, local.Title))
		rText := normalizeCompareText(firstNonEmptyStr(dyn.Text, dyn.Title))
		if lText != "" && rText != "" && lText != rText && !looksLikeTruncatedPrefix(lText, rText) && !looksLikeTruncatedPrefix(rText, lText) {
			reasonKind = ConflictReasonText
			diffDesc = "动态正文或标题已编辑"
		}
	}

	if reasonKind == "" {
		return ConflictNotice{}, false, nil
	}

	var imgURLs []string
	for _, img := range dyn.Images {
		imgURLs = append(imgURLs, img.URL)
	}
	fp := BilibiliDynamicConflictFingerprint(dyn.ID, imgURLs, videoRefs, dyn.Title, dyn.Text)
	return ConflictNotice{
		ItemKey:           library.CanonicalItemKey("bilibili", "dynamic", dyn.ID),
		Site:              "bilibili",
		Kind:              "dynamic",
		TargetID:          dyn.ID,
		AuthorUID:         strconv.FormatInt(dyn.Author.Mid, 10),
		AuthorName:        dyn.Author.Name,
		Title:             firstNonEmptyStr(dyn.Title, dyn.Text, local.Title, dyn.ID),
		Origin:            conflictOriginFromTask(t),
		ReasonKind:        reasonKind,
		LocalSummary:      fmt.Sprintf("已缓存 %d 张图、%d 个视频", len(localImages), len(localVideos)),
		RemoteSummary:     fmt.Sprintf("源站当前 %d 张图、%d 个视频（%s）", len(dyn.Images), len(videoRefs), diffDesc),
		RemoteFingerprint: fp,
		Via:               local.Via,
	}, true, nil
}

func promoteSingleVideoPlanToSinglePage(plan WorkDownloadPlan) WorkDownloadPlan {
	cp := plan
	cp.Pages = []PlannedNotePage{{
		Index:            1,
		Kind:             "video",
		MediaID:          plan.MediaID,
		FromOrigin:       plan.VideoFromOrigin,
		FromNestedOrigin: plan.VideoFromNestedOrigin,
		ImageURLs:        append([]string(nil), plan.CoverURLs...),
		VideoURLs:        append([]string(nil), plan.VideoURLs...),
		OriginalURLs:     append([]string(nil), plan.OriginalURLs...),
		Width:            plan.Width,
		Height:           plan.Height,
		DurationSec:      plan.DurationSec,
		FPS:              plan.FPS,
		Bitrate:          plan.Bitrate,
		Codec:            plan.Codec,
		Gear:             plan.VideoGear,
		QualityName:      plan.QualityName,
		DynamicRange:     plan.DynamicRange,
		HLSOnly:          plan.HLSOnly,
	}}
	cp.VideoURLs = nil
	cp.OriginalURLs = nil
	return cp
}

// preserveUnmatchedLocalPagesForPureDeletion copies every local NotePage (and
// all of its valid files: Image, NoWatermark, Motion, Video, Cover) not matched
// by the shrunken remote plan into workDir at its exact original relative path
// so author-removed media remain preserved locally (DEC-102).
func preserveUnmatchedLocalPagesForPureDeletion(
	itemDir, workDir string,
	previous library.ItemMetadata,
	matchedLocalIdx map[int]bool,
	mediaFiles []library.MediaFile,
	notePages []library.NotePageRecord,
) ([]library.MediaFile, []library.NotePageRecord) {
	if len(previous.NotePages) == 0 {
		return mediaFiles, notePages
	}
	prevWithDir := previous
	if prevWithDir.ItemDir == "" {
		prevWithDir.ItemDir = itemDir
	}
	inStage := workDir != "" && workDir != prevWithDir.ItemDir
	prevMediaByPath := make(map[string]library.MediaFile, len(previous.Media))
	for _, mf := range previous.Media {
		if mf.Path != "" {
			prevMediaByPath[mf.Path] = mf
		}
	}
	existingPaths := make(map[string]bool, len(mediaFiles))
	for _, mf := range mediaFiles {
		if mf.Path != "" {
			existingPaths[mf.Path] = true
		}
	}
	copyFile := func(rel, defaultRole string) bool {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			return false
		}
		if existingPaths[rel] {
			return true
		}
		if !mediaIsValid(prevWithDir, rel) {
			return false
		}
		origMF, hasOrig := prevMediaByPath[rel]
		role := defaultRole
		if hasOrig && origMF.Role != "" {
			role = origMF.Role
		}
		if inStage {
			copied, err := copyLocalMediaToStageAs(prevWithDir, rel, rel, role, workDir)
			if err != nil || copied == nil {
				return false
			}
			outMF := *copied
			if hasOrig {
				outMF.Source = firstNonEmptyStr(origMF.Source, outMF.Source)
				outMF.FromOrigin = origMF.FromOrigin
				outMF.FromNestedOrigin = origMF.FromNestedOrigin
				outMF.GIF = origMF.GIF
				outMF.Motion = origMF.Motion
				if origMF.Width > 0 && outMF.Width == 0 {
					outMF.Width = origMF.Width
				}
				if origMF.Height > 0 && outMF.Height == 0 {
					outMF.Height = origMF.Height
				}
				if origMF.Duration > 0 && outMF.Duration == 0 {
					outMF.Duration = origMF.Duration
				}
			}
			mediaFiles = append(mediaFiles, outMF)
			existingPaths[rel] = true
			return true
		}
		if hasOrig {
			mediaFiles = append(mediaFiles, origMF)
			existingPaths[rel] = true
			return true
		}
		return false
	}

	addedAny := false
	for j, lp := range previous.NotePages {
		if matchedLocalIdx[j] {
			continue
		}
		kept := lp
		hasAnyFile := false
		if kept.Image != "" {
			if copyFile(kept.Image, "image") {
				hasAnyFile = true
			} else {
				kept.Image = ""
			}
		}
		if kept.NoWatermark != "" {
			if !copyFile(kept.NoWatermark, "image_nowm") {
				kept.NoWatermark = ""
			}
		}
		if kept.Motion != "" {
			if copyFile(kept.Motion, "motion") {
				hasAnyFile = true
			} else {
				kept.Motion = ""
			}
		}
		if kept.Video != "" {
			if copyFile(kept.Video, "video") {
				hasAnyFile = true
			} else {
				kept.Video = ""
			}
		}
		if kept.Cover != "" {
			if !copyFile(kept.Cover, "image") {
				kept.Cover = ""
			}
		}
		if !hasAnyFile {
			continue
		}
		notePages = append(notePages, kept)
		addedAny = true
	}
	if addedAny {
		sort.SliceStable(notePages, func(i, j int) bool {
			return notePages[i].Index < notePages[j].Index
		})
	}
	return mediaFiles, notePages
}

func buildMergedAssetIDsFromPages(plan WorkDownloadPlan, notePages []library.NotePageRecord) []string {
	if len(notePages) == 0 {
		return buildPlanAssetIDs(plan)
	}
	out := make([]string, 0, len(notePages))
	for _, pg := range notePages {
		if tok := library.SanitizeMediaToken(pg.MediaID); tok != "" {
			out = append(out, tok)
		}
	}
	if plan.Article != nil {
		for _, blk := range plan.Article.Blocks {
			if tok := library.SanitizeMediaToken(blk.MediaID); tok != "" {
				out = append(out, tok)
			}
		}
	}
	if len(out) == 0 {
		return buildPlanAssetIDs(plan)
	}
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func cloneLibraryOriginDepth(src *library.ItemOrigin, depth int) *library.ItemOrigin {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Links = append([]library.ItemLink(nil), cp.Links...)
	if cp.Card != nil {
		cc := *cp.Card
		cp.Card = &cc
	}
	if cp.InReplyTo != nil {
		ir := *cp.InReplyTo
		cp.InReplyTo = &ir
	}
	if depth >= 1 {
		cp.Origin = nil
	} else {
		cp.Origin = cloneLibraryOriginDepth(cp.Origin, depth+1)
	}
	return &cp
}

// IsBareOriginReference reports whether orig only names a post (ID, link,
// handle) with nothing read from it, as stored for an X quote whose body the
// response left out (#412). Like an unavailable placeholder it never
// supersedes a valid snapshot of the same post.
func IsBareOriginReference(orig *library.ItemOrigin) bool {
	return orig != nil && !orig.Unavailable && strings.TrimSpace(orig.ID) != "" &&
		strings.TrimSpace(orig.Text) == "" && strings.TrimSpace(orig.Title) == "" &&
		strings.TrimSpace(orig.Author.UID) == "" && strings.TrimSpace(orig.Author.Name) == "" &&
		orig.PubTs == 0 && orig.Card == nil
}

func isValidLocalOriginSnapshot(orig *library.ItemOrigin) bool {
	return orig != nil && !orig.Unavailable &&
		(strings.TrimSpace(orig.Text) != "" ||
			strings.TrimSpace(orig.Author.Name) != "" ||
			strings.TrimSpace(orig.ID) != "")
}

// preserveValidOriginSnapshot enforces DEC-076 monotonic protection on an Origin
// and its depth-1 nested Origin so remote unavailable placeholders or empty
// payloads never overwrite a valid locally archived snapshot during safe upgrades
// or non-forced re-caching. The returned bool is true only when the top-level
// origin itself was restored from prev.
func preserveValidOriginSnapshot(candidate, prev *library.ItemOrigin, isConflictReplace, forceOverwrite bool, depth int) (*library.ItemOrigin, bool) {
	if forceOverwrite {
		return candidate, false
	}
	bareRef := IsBareOriginReference(candidate)
	if isValidLocalOriginSnapshot(prev) && (candidate == nil || candidate.Unavailable || bareRef) {
		sameOrigin := candidate == nil || candidate.ID == "" || prev.ID == "" || candidate.ID == prev.ID
		// A bare reference to a different post is news, not a placeholder.
		if (!bareRef || sameOrigin) && (!isConflictReplace || (candidate != nil && sameOrigin)) {
			return cloneLibraryOriginDepth(prev, depth), true
		}
	}
	if depth == 0 && candidate != nil && !candidate.Unavailable && prev != nil && prev.Origin != nil {
		sameOuter := candidate.ID == "" || prev.ID == "" || candidate.ID == prev.ID
		if sameOuter {
			nested, nestedPreserved := preserveValidOriginSnapshot(candidate.Origin, prev.Origin, isConflictReplace, forceOverwrite, depth+1)
			if nestedPreserved {
				cp := cloneLibraryOriginDepth(candidate, 0)
				cp.Origin = nested
				return cp, false
			}
		}
	}
	return candidate, false
}

// PreserveStoredOrigin applies the same protection outside a download: a
// stored snapshot, or its depth-1 nested snapshot, survives an unavailable,
// missing or bare candidate for the same post.
func PreserveStoredOrigin(candidate, stored *library.ItemOrigin) *library.ItemOrigin {
	out, _ := preserveValidOriginSnapshot(candidate, stored, false, false, 0)
	return out
}

// preserveValidLocalOrigin ensures a valid local Origin (and its fromOrigin media)
// is never overwritten by Origin.Unavailable == true or nil during safe upgrades.
func preserveValidLocalOrigin(candidate *library.ItemOrigin, previous library.ItemMetadata, isConflictReplace bool) (*library.ItemOrigin, bool) {
	return preserveValidOriginSnapshot(candidate, previous.Origin, isConflictReplace, false, 0)
}
