package download

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	_ "golang.org/x/image/webp"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

var candidateImageExts = []string{".jpg", ".jpeg", ".png", ".webp", ".gif", ".avif", ".heic"}
var candidateVideoExts = []string{".mp4", ".mov", ".m4v", ".mkv", ".webm"}

// SetImageCDNFallbackProviders overrides the public CDN cache / archive providers
// used when origin image URLs fail with 403/404/410 or return expired placeholders.
// Intended for hermetic 127.0.0.1 httptest unit tests.
func (m *Manager) SetImageCDNFallbackProviders(providers []site.PublicImageCDNProvider) {
	m.mu.Lock()
	m.cdnFallbackProviders = append([]site.PublicImageCDNProvider(nil), providers...)
	m.mu.Unlock()
}

const (
	maxPublicImageCDNFallbackURLs        = 2
	defaultPublicImageCDNFallbackTimeout = 12 * time.Second
)

func (m *Manager) imageCDNFallbackConfig(siteID site.ID, allowLocalhost bool, userAgent string) site.PublicImageCDNFallbackConfig {
	m.mu.Lock()
	providers := append([]site.PublicImageCDNProvider(nil), m.cdnFallbackProviders...)
	wrap := m.mediaWrap
	m.mu.Unlock()
	safeSite := strings.TrimSpace(string(siteID))
	if safeSite == "" {
		safeSite = "unknown"
	}
	return site.PublicImageCDNFallbackConfig{
		Site:           siteID,
		Providers:      providers,
		AllowLocalhost: allowLocalhost,
		WrapTransport:  wrap,
		UserAgent:      userAgent,
		OnProviderCooldown: func(provider string, cooldown time.Duration) {
			safeProv := sanitizeFallbackProviderLogName(provider)
			if safeProv == "" {
				return
			}
			m.logf("WARN", "image cdn fallback cooldown: site=%s provider=%s cooldown=%s", safeSite, safeProv, cooldown.Round(time.Second))
		},
	}
}

func sanitizeFallbackProviderLogName(provider string) string {
	trimmed := strings.TrimSpace(provider)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func weiboCanonicalImageDedupKey(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return trimmed
	}
	return publicImageCDNFallbackDedupKey(u, trimmed)
}

func publicImageCDNFallbackDedupKey(parsed *url.URL, cleanOrigin string) string {
	if parsed != nil && parsed.RawQuery == "" && (parsed.Port() == "" || parsed.Port() == "443") {
		host := strings.ToLower(strings.TrimSuffix(parsed.Hostname(), "."))
		if isRewritableWeiboSinaimgPhotoHost(host) {
			scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
			if scheme == "" {
				scheme = "https"
			}
			return scheme + "://w*.sinaimg.cn" + parsed.EscapedPath()
		}
	}
	return cleanOrigin
}

func preparePublicImageCDNFallbackCandidates(candidateURLs []string, allowLocalhost bool) []string {
	out := make([]string, 0, maxPublicImageCDNFallbackURLs)
	seen := make(map[string]bool, len(candidateURLs))
	for _, raw := range candidateURLs {
		u := strings.TrimSpace(raw)
		if u == "" {
			continue
		}
		cleanOrigin, parsed, eligible := site.IsEligibleForPublicImageCDNFallback(u, allowLocalhost)
		if !eligible {
			continue
		}
		key := publicImageCDNFallbackDedupKey(parsed, cleanOrigin)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, cleanOrigin)
		if len(out) >= maxPublicImageCDNFallbackURLs {
			break
		}
	}
	return out
}

func trimKnownImageExt(rel string) string {
	ext := strings.ToLower(path.Ext(rel))
	for _, known := range candidateImageExts {
		if ext == known {
			return rel[:len(rel)-len(ext)]
		}
	}
	return rel
}

func trimKnownVideoExt(rel string) string {
	ext := strings.ToLower(path.Ext(rel))
	for _, known := range candidateVideoExts {
		if ext == known {
			return rel[:len(rel)-len(ext)]
		}
	}
	return rel
}

func fileLooksLikeDisguisedText(filePath string) bool {
	f, err := os.Open(filePath)
	if err != nil {
		return true
	}
	defer f.Close()
	var head [256]byte
	n, _ := io.ReadFull(f, head[:])
	return site.LooksLikeDisguisedImageText(head[:n])
}

func isOwnedImageCandidate(t *Task, itemDir string, previous library.ItemMetadata, exists bool, rel string, diskMedia *[]library.MediaFile, diskLoaded *bool) bool {
	if exists {
		for _, mf := range previous.Media {
			if taskFileIdentity(mf.Path) == taskFileIdentity(rel) {
				return true
			}
		}
	}
	if t != nil {
		for _, f := range t.Files {
			if taskFileIdentity(f.Path) == taskFileIdentity(rel) && taskFileOwned(f) {
				return true
			}
		}
		if t.ProgressOwner != nil {
			for _, f := range t.ProgressOwner.Files {
				if taskFileIdentity(f.Path) == taskFileIdentity(t.ProgressPrefix+rel) && strings.EqualFold(f.ItemDir, itemDir) && taskFileOwned(f) {
					return true
				}
			}
		}
	}
	// Lazily inspect on-disk item.json inside itemDir at most once per slot check.
	if !*diskLoaded {
		*diskLoaded = true
		if manifestPath, err := library.ResolveItemPath(itemDir, "item.json"); err == nil {
			if raw, rErr := os.ReadFile(manifestPath); rErr == nil {
				var diskMeta library.ItemMetadata
				if json.Unmarshal(raw, &diskMeta) == nil {
					*diskMedia = diskMeta.Media
				}
			}
		}
	}
	for _, mf := range *diskMedia {
		if taskFileIdentity(mf.Path) == taskFileIdentity(rel) {
			return true
		}
	}
	return false
}

// findExistingValidImageSlot checks both previous.Media and owned files in itemDir
// on disk for an already-saved regular image matching relStem that is NOT a known
// expired/deleted placeholder image and passes validation. It NEVER deletes files
// on disk; callers that want to replace a suspected local placeholder safely should
// use findExistingValidImageSlotWithSuspected + quarantineSuspectedPlaceholderFile.
func (m *Manager) findExistingValidImageSlot(
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relStem string,
	hintURL string,
	width, height int,
	isGIFSlot bool,
) (*library.MediaFile, bool) {
	kept, _, ok := m.findExistingValidImageSlotWithSuspected(t, itemDir, previous, exists, role, relStem, hintURL, width, height, isGIFSlot)
	return kept, ok
}

// findExistingValidImageSlotWithSuspected checks both previous.Media and owned files
// in itemDir on disk for an already-saved regular image matching relStem.
//
// Genuine valid images on disk are ALWAYS preserved and returned with ok=true.
// If an owned local file matches the site-scoped expired placeholder heuristic, it
// is NEVER deleted here; instead it is returned as suspected so the caller can
// quarantine it under ".trace-quarantine-<ts>-<token>/" before refetching and only
// delete the quarantined copy after a replacement has been verified valid.
func (m *Manager) findExistingValidImageSlotWithSuspected(
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relStem string,
	hintURL string,
	width, height int,
	isGIFSlot bool,
) (*library.MediaFile, *suspectedLocalImage, bool) {
	if t != nil && t.ForceOverwrite {
		return nil, nil, false
	}
	siteID := effectiveImageSiteID(t, previous)
	stem := trimKnownImageExt(relStem)
	matchesStem := func(p string) bool {
		if p == relStem || p == stem {
			return true
		}
		return strings.HasPrefix(p, stem+".")
	}

	var suspected *suspectedLocalImage
	if exists {
		for _, mf := range previous.Media {
			if mf.Role != role || !matchesStem(mf.Path) {
				continue
			}
			full, rErr := library.ResolveItemPath(itemDir, mf.Path)
			if rErr == nil {
				checkURL := firstNonEmptyStr(hintURL, mf.Source)
				slotIsGIF := isGIFSlot || mf.GIF || notePageGIFForPath(previous, mf.Path) || site.URLExplicitlyNamesGIFImage(mf.Source) || site.URLExplicitlyNamesGIFImage(checkURL)
				if site.LooksLikeExpiredPlaceholderImageFileForSite(siteID, full, checkURL, width, height, slotIsGIF) {
					if suspected == nil {
						cp := mf
						suspected = &suspectedLocalImage{
							rel:         mf.Path,
							full:        full,
							prevMeta:    cp,
							hasPrevMeta: true,
						}
					}
					continue
				}
				if _, sz, sha, ok := site.ValidateExistingImageFileForSite(siteID, full, checkURL, width, height, slotIsGIF); ok {
					cp := mf
					cp.Bytes = sz
					cp.SHA256 = sha
					if siteID == site.Weibo {
						if dw, dh, dOK := DecodeImageDimensions(full); dOK {
							cp.Width = dw
							cp.Height = dh
						}
					}
					if cp.Width == 0 && width > 0 {
						cp.Width = width
					}
					if cp.Height == 0 && height > 0 {
						cp.Height = height
					}
					return &cp, nil, true
				}
				if library.VerifyMediaFile(itemDir, mf, true) && !fileLooksLikeDisguisedText(full) {
					cp := mf
					return &cp, nil, true
				}
			}
			// Preserve remote/export mode where completed files were already uploaded and removed.
			if m.lib != nil && m.lib.AllowMovedFiles() && mf.Bytes > 0 && mf.SHA256 != "" && rErr == nil {
				if _, statErr := os.Stat(full); os.IsNotExist(statErr) {
					cp := mf
					return &cp, nil, true
				}
			}
		}
	} else {
		if dirInfo, err := os.Stat(itemDir); err != nil || !dirInfo.IsDir() {
			return nil, nil, false
		}
	}

	// Inspect owned candidate image files on disk inside itemDir (e.g. from an on-disk
	// item.json or owned task entry whose SHA256 was not yet recorded) so valid images
	// on disk are never overwritten by a failed or placeholder re-fetch.
	var relCandidates []string
	if relStem != stem {
		relCandidates = append(relCandidates, relStem)
	}
	for _, ext := range candidateImageExts {
		cand := stem + ext
		if cand != relStem {
			relCandidates = append(relCandidates, cand)
		}
	}
	var diskMedia []library.MediaFile
	var diskLoaded bool
	findDiskMedia := func(rel string) (library.MediaFile, bool) {
		for _, mf := range diskMedia {
			if taskFileIdentity(mf.Path) == taskFileIdentity(rel) {
				return mf, true
			}
		}
		return library.MediaFile{}, false
	}
	for _, rel := range relCandidates {
		candQuick := filepath.Join(itemDir, filepath.FromSlash(rel))
		if fi, lErr := os.Lstat(candQuick); lErr != nil || !fi.Mode().IsRegular() {
			continue
		}
		if !isOwnedImageCandidate(t, itemDir, previous, exists, rel, &diskMedia, &diskLoaded) {
			continue
		}
		full, rErr := library.ResolveItemPath(itemDir, rel)
		if rErr != nil {
			continue
		}
		diskMF, hasDiskMF := findDiskMedia(rel)
		checkURL := firstNonEmptyStr(hintURL, diskMF.Source)
		slotIsGIF := isGIFSlot || notePageGIFForPath(previous, rel) || site.URLExplicitlyNamesGIFImage(checkURL) || (hasDiskMF && (diskMF.GIF || site.URLExplicitlyNamesGIFImage(diskMF.Source)))
		if site.LooksLikeExpiredPlaceholderImageFileForSite(siteID, full, checkURL, width, height, slotIsGIF) {
			if suspected == nil {
				suspected = &suspectedLocalImage{
					rel:         rel,
					full:        full,
					prevMeta:    diskMF,
					hasPrevMeta: hasDiskMF,
				}
			}
			continue
		}
		if _, sz, sha, ok := site.ValidateExistingImageFileForSite(siteID, full, checkURL, width, height, slotIsGIF); ok {
			src := ""
			if role == "cover" || strings.HasPrefix(strings.ToLower(hintURL), "https://") {
				src = sanitizeStoredURL(hintURL)
			}
			outW, outH := width, height
			if siteID == site.Weibo {
				if dw, dh, dOK := DecodeImageDimensions(full); dOK {
					outW, outH = dw, dh
				}
			}
			return &library.MediaFile{
				Role:   role,
				Path:   rel,
				Bytes:  sz,
				SHA256: sha,
				Source: src,
				Width:  outW,
				Height: outH,
				GIF:    slotIsGIF,
			}, nil, true
		}
	}
	return nil, suspected, false
}

func validatePreservableImageFileOnDisk(filePath string) (size int64, shaHex string, ok bool) {
	info, err := os.Lstat(filePath)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return 0, "", false
	}
	if info.Size() <= 0 || info.Size() > site.DefaultMaxImageBytes {
		return 0, "", false
	}
	if fileLooksLikeDisguisedText(filePath) {
		return 0, "", false
	}
	f, err := os.Open(filePath)
	if err != nil {
		return 0, "", false
	}
	var head [64]byte
	nHead, _ := io.ReadFull(f, head[:])
	_ = f.Close()
	if nHead <= 0 {
		return 0, "", false
	}
	if _, magicOK := site.SniffImageMagicBytes(head[:nHead]); !magicOK {
		return 0, "", false
	}
	sha, sz, hErr := hashFileSHA256(filePath)
	if hErr != nil || sz <= 0 {
		return 0, "", false
	}
	return sz, sha, true
}

// preserveValidPreviousImages retains any unreplaced image/cover entries from
// previous.Media (and previous.NotePages when current notePages is empty, e.g.
// when a retweet's origin post was later deleted on the site, or when refetch
// of a suspected placeholder failed and the original file was preserved on disk)
// whose stem was not replaced by a newly verified file in mediaFiles.
func preserveValidPreviousImages(
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	mediaFiles []library.MediaFile,
	notePages []library.NotePageRecord,
) ([]library.MediaFile, []library.NotePageRecord) {
	if !exists || len(previous.Media) == 0 {
		return mediaFiles, notePages
	}
	siteID := site.ID(strings.ToLower(strings.TrimSpace(previous.Site)))
	coveredPaths := make(map[string]bool, len(mediaFiles))
	coveredStems := make(map[string]bool, len(mediaFiles))
	videoCoveredStems := make(map[string]bool)
	for _, mf := range mediaFiles {
		coveredPaths[mf.Path] = true
		if mf.Role == "image" || mf.Role == "cover" || mf.Role == "image_nowm" {
			coveredStems[mf.Role+":"+trimKnownImageExt(mf.Path)] = true
		}
		if mf.Role == "video" {
			videoCoveredStems[trimKnownVideoExt(mf.Path)] = true
		}
	}
	for _, pg := range notePages {
		if strings.TrimSpace(pg.Video) != "" {
			videoCoveredStems[trimKnownVideoExt(pg.Video)] = true
		}
	}

	var keptImagePaths map[string]bool
	keptByRoleStem := make(map[string]library.MediaFile)
	for _, old := range previous.Media {
		if old.Role != "image" && old.Role != "cover" && old.Role != "image_nowm" {
			continue
		}
		rawStem := trimKnownImageExt(old.Path)
		stemKey := old.Role + ":" + rawStem
		if coveredPaths[old.Path] || coveredStems[stemKey] {
			continue
		}
		if old.Role == "image" && videoCoveredStems[rawStem] {
			continue
		}
		full, rErr := library.ResolveItemPath(itemDir, old.Path)
		if rErr != nil {
			continue
		}
		slotIsGIF := old.GIF || notePageGIFForPath(previous, old.Path) || site.URLExplicitlyNamesGIFImage(old.Source)
		if _, sz, sha, ok := site.ValidateExistingImageFileForSite(siteID, full, old.Source, old.Width, old.Height, slotIsGIF); ok {
			cp := old
			cp.Bytes = sz
			cp.SHA256 = sha
			if previous.Site == string(site.Douyin) || previous.Site == string(site.Weibo) || previous.Site == string(site.X) {
				if dw, dh, dOK := DecodeImageDimensions(full); dOK {
					cp.Width = dw
					cp.Height = dh
				}
			}
			mediaFiles = append(mediaFiles, cp)
			coveredPaths[cp.Path] = true
			coveredStems[stemKey] = true
			keptByRoleStem[stemKey] = cp
			if keptImagePaths == nil {
				keptImagePaths = make(map[string]bool)
			}
			keptImagePaths[cp.Path] = true
			continue
		}
		// Even when an unreplaced local image file matched the placeholder heuristic,
		// refetch did not produce a verified replacement — keep both the original file
		// and its manifest registration intact (missing reason is already recorded).
		if sz, sha, ok := validatePreservableImageFileOnDisk(full); ok {
			cp := old
			cp.Bytes = sz
			cp.SHA256 = sha
			if previous.Site == string(site.Douyin) || previous.Site == string(site.Weibo) || previous.Site == string(site.X) {
				if dw, dh, dOK := DecodeImageDimensions(full); dOK {
					cp.Width = dw
					cp.Height = dh
				}
			}
			mediaFiles = append(mediaFiles, cp)
			coveredPaths[cp.Path] = true
			coveredStems[stemKey] = true
			keptByRoleStem[stemKey] = cp
			if keptImagePaths == nil {
				keptImagePaths = make(map[string]bool)
			}
			keptImagePaths[cp.Path] = true
			continue
		}
		if library.VerifyMediaFile(itemDir, old, true) && !fileLooksLikeDisguisedText(full) {
			cp := old
			mediaFiles = append(mediaFiles, cp)
			coveredPaths[cp.Path] = true
			coveredStems[stemKey] = true
			keptByRoleStem[stemKey] = cp
			if keptImagePaths == nil {
				keptImagePaths = make(map[string]bool)
			}
			keptImagePaths[cp.Path] = true
		}
	}

	if len(notePages) == 0 && len(previous.NotePages) > 0 && len(keptImagePaths) > 0 {
		for _, pg := range previous.NotePages {
			if pg.Image != "" && coveredPaths[pg.Image] {
				notePages = append(notePages, pg)
			}
		}
	} else if len(notePages) > 0 && len(keptByRoleStem) > 0 {
		prevByIdx := make(map[int]library.NotePageRecord, len(previous.NotePages))
		for i, pg := range previous.NotePages {
			idx := pg.Index
			if idx <= 0 {
				idx = i + 1
			}
			prevByIdx[idx] = pg
		}
		for i := range notePages {
			pg := &notePages[i]
			idx := pg.Index
			if idx <= 0 {
				idx = i + 1
			}
			prevPG, hasPrevPG := prevByIdx[idx]
			if pg.Image == "" && pg.Video == "" && !strings.EqualFold(pg.Kind, "video") {
				var candMF library.MediaFile
				found := false
				if hasPrevPG && prevPG.Image != "" {
					if mf, ok := keptByRoleStem["image:"+trimKnownImageExt(prevPG.Image)]; ok {
						candMF, found = mf, true
					}
				}
				if !found {
					if mf, ok := keptByRoleStem["image:"+trimKnownImageExt(formatPageImageStem(idx))]; ok {
						candMF, found = mf, true
					}
				}
				if found {
					pg.Image = candMF.Path
					if candMF.Width > 0 {
						pg.Width = candMF.Width
					}
					if candMF.Height > 0 {
						pg.Height = candMF.Height
					}
				}
			}
			if pg.Cover == "" && strings.EqualFold(pg.Kind, "video") {
				var candMF library.MediaFile
				found := false
				if hasPrevPG && prevPG.Cover != "" {
					if mf, ok := keptByRoleStem["cover:"+trimKnownImageExt(prevPG.Cover)]; ok {
						candMF, found = mf, true
					}
				}
				if !found {
					if mf, ok := keptByRoleStem["cover:"+trimKnownImageExt(formatPageImageStem(idx))]; ok {
						candMF, found = mf, true
					}
				}
				if found {
					pg.Cover = candMF.Path
				}
			}
			if pg.NoWatermark == "" && pg.Image != "" {
				if mf, ok := keptByRoleStem["image_nowm:"+trimKnownImageExt(pg.Image)+"_nowm"]; ok {
					pg.NoWatermark = mf.Path
				}
			}
		}
	}
	return mediaFiles, notePages
}

func formatPageImageStem(pageIdx int) string {
	if pageIdx < 1 {
		return ""
	}
	if pageIdx < 10 {
		return "images/0" + string(rune('0'+pageIdx))
	}
	return "images/" + intToDecimal(pageIdx)
}

func intToDecimal(v int) string {
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for v > 0 {
		pos--
		buf[pos] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[pos:])
}

// preserveValidPreviousImagesForStage applies preserveValidPreviousImages only when
// allow is true (skipped on explicit V1->V2 conflict replacement/archiving so V2 keeps
// its exact page set) and copies any newly retained previous images into workDir when
// staging inside a .trace-stage-* subdirectory.
func preserveValidPreviousImagesForStage(
	itemDir, workDir string,
	previous library.ItemMetadata,
	allow bool,
	mediaFiles []library.MediaFile,
	notePages []library.NotePageRecord,
) ([]library.MediaFile, []library.NotePageRecord) {
	if !allow {
		return mediaFiles, notePages
	}
	beforeLen := len(mediaFiles)
	hadNotePages := len(notePages) > 0
	mediaFiles, notePages = preserveValidPreviousImages(itemDir, previous, true, mediaFiles, notePages)
	if workDir != "" && workDir != itemDir && len(mediaFiles) > beforeLen {
		prevWithDir := previous
		if prevWithDir.ItemDir == "" {
			prevWithDir.ItemDir = itemDir
		}
		kept := make([]library.MediaFile, 0, len(mediaFiles))
		keptPaths := make(map[string]bool, len(mediaFiles))
		for i, mf := range mediaFiles {
			if i < beforeLen {
				kept = append(kept, mf)
				keptPaths[mf.Path] = true
				continue
			}
			if copied, err := copyLocalMediaToStageAllowModified(prevWithDir, mf.Path, mf.Path, mf.Role, workDir); err == nil && copied != nil {
				cp := mf
				cp.Bytes = copied.Bytes
				cp.SHA256 = copied.SHA256
				if copied.LocallyModified {
					cp.LocallyModified = true
				}
				cp.PreservedFromV1 = true
				if copied.Width > 0 && copied.Height > 0 {
					cp.Width = copied.Width
					cp.Height = copied.Height
				}
				kept = append(kept, cp)
				keptPaths[cp.Path] = true
			}
		}
		mediaFiles = kept
		if len(notePages) > 0 {
			filteredPages := notePages[:0]
			for _, pg := range notePages {
				if pg.Cover != "" && !keptPaths[pg.Cover] {
					pg.Cover = ""
				}
				if pg.NoWatermark != "" && !keptPaths[pg.NoWatermark] {
					pg.NoWatermark = ""
				}
				if pg.Image != "" && !keptPaths[pg.Image] {
					if hadNotePages {
						pg.Image = ""
						filteredPages = append(filteredPages, pg)
					}
					continue
				}
				filteredPages = append(filteredPages, pg)
			}
			notePages = filteredPages
		}
	}
	return mediaFiles, notePages
}

// tryPublicImageCDNFallbackToFile attempts to recover an expired unsigned public
// static image from configured public CDN cache / web archive providers into tempFull,
// verifying strict image magic bytes and non-placeholder status before returning ok=true.
func (m *Manager) tryPublicImageCDNFallbackToFile(
	ctx context.Context,
	siteID site.ID,
	candidateURLs []string,
	width, height int,
	isGIFSlot bool,
	tempFull string,
	allowLocalhost bool,
	userAgent string,
) (size int64, shaHex string, ext string, ok bool) {
	if ctx.Err() != nil || len(candidateURLs) == 0 {
		return 0, "", "", false
	}
	fallbackCands := preparePublicImageCDNFallbackCandidates(candidateURLs, allowLocalhost)
	if len(fallbackCands) == 0 {
		return 0, "", "", false
	}
	cfg := m.imageCDNFallbackConfig(siteID, allowLocalhost, userAgent)
	totalBudget := cfg.TotalTimeout
	if totalBudget <= 0 {
		totalBudget = defaultPublicImageCDNFallbackTimeout
	}
	deadline := time.Now().Add(totalBudget)
	for _, u := range fallbackCands {
		if ctx.Err() != nil {
			return 0, "", "", false
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return 0, "", "", false
		}
		callCfg := cfg
		callCfg.TotalTimeout = remaining
		data, _, _, fetched := site.FetchPublicImageCDNFallback(ctx, callCfg, u, MaxImageFileBytes, width, height, isGIFSlot)
		if !fetched || len(data) == 0 {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(tempFull), 0o700); err != nil {
			return 0, "", "", false
		}
		if err := storage.WriteFileAtomic(tempFull, data, 0o600); err != nil {
			_ = os.Remove(tempFull)
			continue
		}
		sniffExt, sz, sha, valid := site.ValidateExistingImageFileForSite(siteID, tempFull, u, width, height, isGIFSlot)
		if !valid {
			_ = os.Remove(tempFull)
			continue
		}
		return sz, sha, sniffExt, true
	}
	return 0, "", "", false
}

var errImageUpgradeRejected = errors.New("download: 升级后的图片未通过无降级校验，已保留本地原图")

type bilibiliImageUpgradeTarget struct {
	localFull string
	localW    int
	localH    int
}

func equivalentImageExts(a, b string) bool {
	na := strings.ToLower(strings.TrimSpace(a))
	nb := strings.ToLower(strings.TrimSpace(b))
	if na == ".jpeg" {
		na = ".jpg"
	}
	if nb == ".jpeg" {
		nb = ".jpg"
	}
	return na == nb
}

// BilibiliImageFileHasExtMismatch reports whether an existing image file on disk
// has a magic-byte format that disagrees with its filename extension.
func BilibiliImageFileHasExtMismatch(itemDir, relPath string) bool {
	if strings.TrimSpace(itemDir) == "" || strings.TrimSpace(relPath) == "" {
		return false
	}
	full, err := library.ResolveItemPath(itemDir, relPath)
	if err != nil {
		return false
	}
	f, err := os.Open(full)
	if err != nil {
		return false
	}
	defer f.Close()
	var head [64]byte
	n, _ := io.ReadFull(f, head[:])
	if n == 0 {
		return false
	}
	sniffExt, ok := site.SniffImageMagicBytes(head[:n])
	if !ok || sniffExt == "" {
		return false
	}
	return !equivalentImageExts(path.Ext(relPath), sniffExt)
}

// BilibiliImageSlotNeedsUpgrade reports whether a cached Bilibili image or cover
// slot is eligible for a lossless upgrade (either its stored Source URL contains
// a @... resize/recompression suffix or its filename extension disagrees with
// its magic bytes on disk).
func BilibiliImageSlotNeedsUpgrade(itemDir, relPath, sourceURL string) bool {
	return site.HasBilibiliImageProcessingSuffix(sourceURL) || BilibiliImageFileHasExtMismatch(itemDir, relPath)
}

// downloadBilibiliImageStaged downloads a Bilibili cover or dynamic image via
// .part staging, sniffs its real extension from magic bytes / Content-Type,
// validates non-placeholder status (with public CDN cache fallback on
// 403/404/410 or placeholder), and never overwrites an already-valid local image
// or an unowned user file.
func (m *Manager) downloadBilibiliImageStaged(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relName string,
	rawURL string,
	width, height int,
	isGIFSlot bool,
) (*library.MediaFile, error) {
	return m.downloadBilibiliImageStagedWithUpgrade(ctx, t, itemDir, previous, exists, role, relName, rawURL, width, height, isGIFSlot, nil)
}

func (m *Manager) downloadBilibiliImageStagedWithUpgrade(
	ctx context.Context,
	t *Task,
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role string,
	relName string,
	rawURL string,
	width, height int,
	isGIFSlot bool,
	upgradeTarget *bilibiliImageUpgradeTarget,
) (*library.MediaFile, error) {
	rawURL = site.NormalizeBilibiliImageURL(rawURL)
	inSwapStage := isSwapStageDir(itemDir)
	relStem := trimKnownImageExt(relName)
	var quarantined *quarantinedImageSlot
	committed := false
	defer func() {
		if quarantined != nil && !committed {
			quarantined.Restore()
		}
	}()
	if !inSwapStage && upgradeTarget == nil {
		kept, suspected, ok := m.findExistingValidImageSlotWithSuspected(t, itemDir, previous, exists, role, relStem, rawURL, width, height, isGIFSlot)
		if ok {
			m.setFileProgress(t, role, kept.Path, "completed", kept.Bytes, kept.Bytes, 0)
			return kept, nil
		}
		if suspected != nil {
			q, qErr := quarantineSuspectedPlaceholderFile(itemDir, suspected)
			if qErr != nil {
				return nil, qErr
			}
			quarantined = q
		}
	}

	tempRel := relStem + imgSuffix
	tempFull, err := library.ResolveItemPath(itemDir, tempRel)
	if err != nil {
		return nil, err
	}
	if err := m.claimTaskFile(t, itemDir, tempRel, tempFull); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(tempFull), 0o700); err != nil {
		return nil, err
	}

	spec := m.bilibiliRangeSpec()
	spec.role = role
	spec.checkDisguised = true
	spec.reuseVerified = false
	spec.updateFinalRow = false

	allowLocal := m.client != nil && m.client.AllowLocalhost()
	n, sha, ct, dlErr := m.downloadRange(ctx, spec, []string{rawURL}, tempFull, t)
	var sniffedExt string
	if dlErr == nil {
		if site.LooksLikeExpiredPlaceholderImageFileForSite(site.Bilibili, tempFull, rawURL, width, height, isGIFSlot) {
			_ = os.Remove(tempFull)
			dlErr = &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: WeiboImageUnavailableReason}
			if fbN, fbSHA, fbExt, fbOK := m.tryPublicImageCDNFallbackToFile(ctx, site.Bilibili, []string{rawURL}, width, height, isGIFSlot, tempFull, allowLocal, site.DefaultUserAgent); fbOK {
				n, sha, sniffedExt, dlErr = fbN, fbSHA, fbExt, nil
			}
		} else {
			var sErr error
			sniffedExt, sErr = sniffImageExtension(tempFull, ct)
			if sErr != nil {
				_ = os.Remove(tempFull)
				dlErr = &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Message: sErr.Error()}
			}
		}
	} else if !isStopError(dlErr) && !isStorageError(dlErr) && ctx.Err() == nil && site.ShouldAttemptImageCDNFallback(dlErr, false) {
		_ = os.Remove(tempFull)
		_ = os.Remove(tempFull + ".part")
		if fbN, fbSHA, fbExt, fbOK := m.tryPublicImageCDNFallbackToFile(ctx, site.Bilibili, []string{rawURL}, width, height, isGIFSlot, tempFull, allowLocal, site.DefaultUserAgent); fbOK {
			n, sha, sniffedExt, dlErr = fbN, fbSHA, fbExt, nil
		}
	}

	if dlErr != nil {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			if !fileOrPartExists(tempFull) {
				m.removeTempTaskProgress(t, tempRel)
			}
		}
		m.setFileProgress(t, role, relName, "failed", 0, 0, 0)
		return nil, dlErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	outW, outH := width, height
	if upgradeTarget != nil {
		vExt, vSz, vSHA, nw, nh, ok := VerifyUpgradedImageNotDowngradedForSite(
			site.Bilibili,
			upgradeTarget.localFull,
			upgradeTarget.localW,
			upgradeTarget.localH,
			tempFull,
			rawURL,
			width,
			height,
			isGIFSlot,
		)
		if !ok {
			_ = os.Remove(tempFull)
			m.removeTempTaskProgress(t, tempRel)
			return nil, errImageUpgradeRejected
		}
		if vExt != "" {
			sniffedExt = vExt
		}
		n, sha = vSz, vSHA
		if nw > 0 && nh > 0 {
			outW, outH = nw, nh
		}
	}

	if sniffedExt == "" {
		sniffedExt = guessImageExt(rawURL)
	}
	finalRel := relStem + sniffedExt
	writeFinalRel := finalRel
	if inSwapStage {
		writeFinalRel = stagedRelPath(finalRel)
	}
	finalFull, err := library.ResolveItemPath(itemDir, writeFinalRel)
	if err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			m.removeTempTaskProgress(t, tempRel)
		}
		return nil, err
	}
	if err := m.claimTaskFile(t, itemDir, writeFinalRel, finalFull); err != nil {
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			m.removeTempTaskProgress(t, tempRel)
		}
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var commitLocalMod, rollbackLocalMod func()
	if !inSwapStage {
		forceOverwrite := t != nil && t.ForceOverwrite
		var qErr error
		commitLocalMod, rollbackLocalMod, qErr = m.quarantineLocallyModifiedBeforeInPlaceReplace(itemDir, previous, exists, role, finalRel, finalFull, sha, forceOverwrite)
		if qErr != nil {
			if ctx.Err() == nil {
				_ = os.Remove(tempFull)
				m.removeTempTaskProgress(t, tempRel)
			}
			return nil, qErr
		}
	}
	if err := os.Rename(tempFull, finalFull); err != nil {
		if rollbackLocalMod != nil {
			rollbackLocalMod()
		}
		if ctx.Err() == nil {
			_ = os.Remove(tempFull)
			m.removeTempTaskProgress(t, tempRel)
		}
		return nil, err
	}
	committed = true
	if commitLocalMod != nil {
		commitLocalMod()
	}
	if quarantined != nil {
		quarantined.CommitReplaced()
	}
	m.removeTempTaskProgress(t, tempRel)
	m.setFileProgress(t, role, finalRel, "completed", n, n, 0)
	return &library.MediaFile{
		Role:   role,
		Path:   finalRel,
		Bytes:  n,
		SHA256: sha,
		Source: rawURL,
		Width:  outW,
		Height: outH,
		GIF:    isGIFSlot || sniffedExt == ".gif",
	}, nil
}

// ImageSlotUpgradeOptions configures when an existing valid local image slot
// should bypass reuse and attempt a lossless/higher-resolution upgrade.
type ImageSlotUpgradeOptions struct {
	// UpgradeCandidate reports whether an existing local image (given its
	// relative path and stored Source URL) is eligible for a site-specific
	// quality upgrade (e.g. Douyin non-original template, Bilibili @... resized
	// URL, Weibo non-largest/watermarked URL, X non-orig/png URL).
	UpgradeCandidate func(localPath, localSource string) bool
	// LocalCacheStandardVersion and TargetCacheStandardVersion optionally bound
	// UpgradeCandidate checks so items already upgraded to the active site
	// cache standard do not re-download indefinitely when pixels are unchanged.
	LocalCacheStandardVersion  int
	TargetCacheStandardVersion int
}

// DecodeImageDimensions reads image header dimensions (JPEG/PNG/GIF/WebP) from
// disk without decoding full pixel buffers. Returns (0, 0, false) for formats
// not decoded by stdlib (such as AVIF/HEIC) or unreadable files.
func DecodeImageDimensions(filePath string) (w, h int, ok bool) {
	if strings.TrimSpace(filePath) == "" {
		return 0, 0, false
	}
	f, err := os.Open(filePath)
	if err != nil {
		return 0, 0, false
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, false
	}
	return cfg.Width, cfg.Height, true
}

// ShouldUpgradeLocalImageSlot reports whether an already-valid local image slot
// should be re-fetched against candidateURLs instead of reused verbatim.
// Whenever localFull is non-empty and its on-disk image header can be decoded,
// on-disk dimensions take precedence over manifest dimensions (matching
// VerifyUpgradedImageNotDowngraded); localW/localH are used only as fallback
// for formats stdlib does not decode (e.g. AVIF/HEIC).
//
// Strictly higher planned pixel counts (plannedPixels > localPixels) always
// permit an upgrade attempt. When plannedPixels <= localPixels (or dimensions
// are absent), it returns false unless opts.UpgradeCandidate indicates an
// active format/template upgrade below TargetCacheStandardVersion; in that case
// API-declared plannedW/plannedH are treated as advisory (some endpoints, such
// as Douyin Live Photos, report preview/video dimensions smaller than the
// actual CDN still image), and VerifyUpgradedImageNotDowngraded enforces
// newPixels >= localPixels against actual decoded bytes on disk before swap.
func ShouldUpgradeLocalImageSlot(
	localFull, localRel, localSource string,
	localW, localH int,
	candidateURLs []string,
	plannedW, plannedH int,
	opts ImageSlotUpgradeOptions,
) bool {
	hasCandidate := false
	for _, u := range candidateURLs {
		if strings.TrimSpace(u) != "" {
			hasCandidate = true
			break
		}
	}
	if !hasCandidate {
		return false
	}
	lw, lh := localW, localH
	if localFull != "" {
		if dw, dh, ok := DecodeImageDimensions(localFull); ok {
			lw, lh = dw, dh
		}
	}
	localPixels := int64(lw) * int64(lh)
	plannedPixels := int64(plannedW) * int64(plannedH)
	if localPixels > 0 && plannedPixels > 0 && plannedPixels > localPixels {
		return true
	}
	if opts.UpgradeCandidate != nil {
		if opts.TargetCacheStandardVersion <= 0 || opts.LocalCacheStandardVersion < opts.TargetCacheStandardVersion {
			if opts.UpgradeCandidate(localRel, localSource) {
				return true
			}
		}
	}
	return false
}

// VerifyUpgradedImageNotDowngraded validates a newly downloaded replacement
// image at newFull against the existing verified local image at localFull.
// It enforces:
//  1. strict binary magic-byte sniffing and non-placeholder validation;
//  2. when both local and replacement pixel dimensions are known,
//     newPixels >= localPixels (never downgrading resolution).
//
// When ok is false, callers must discard newFull and retain the local file.
func VerifyUpgradedImageNotDowngraded(
	localFull string,
	localW, localH int,
	newFull, candidateURL string,
	expectedW, expectedH int,
	isGIFSlot bool,
) (ext string, size int64, shaHex string, newW, newH int, ok bool) {
	return VerifyUpgradedImageNotDowngradedForSite("", localFull, localW, localH, newFull, candidateURL, expectedW, expectedH, isGIFSlot)
}

// VerifyUpgradedImageNotDowngradedForSite is like VerifyUpgradedImageNotDowngraded
// with an explicit siteID for site-scoped placeholder heuristics.
func VerifyUpgradedImageNotDowngradedForSite(
	siteID site.ID,
	localFull string,
	localW, localH int,
	newFull, candidateURL string,
	expectedW, expectedH int,
	isGIFSlot bool,
) (ext string, size int64, shaHex string, newW, newH int, ok bool) {
	sniffExt, sz, sha, valid := site.ValidateExistingImageFileForSite(siteID, newFull, candidateURL, expectedW, expectedH, isGIFSlot)
	if !valid {
		return "", 0, "", 0, 0, false
	}
	lw, lh := localW, localH
	if localFull != "" {
		if dw, dh, dOK := DecodeImageDimensions(localFull); dOK {
			lw, lh = dw, dh
		}
	}
	nw, nh, newDimOK := DecodeImageDimensions(newFull)
	if !newDimOK {
		nw, nh = expectedW, expectedH
	}
	if lw > 0 && lh > 0 && nw > 0 && nh > 0 && int64(nw)*int64(nh) < int64(lw)*int64(lh) {
		return "", 0, "", 0, 0, false
	}
	return sniffExt, sz, sha, nw, nh, true
}
