package download

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/storage"
)

// RecoverInterruptedItemSwap delegates to library.RecoverInterruptedItemSwap so
// callers in either package can recover interrupted ".trace-prev-*" swaps.
func RecoverInterruptedItemSwap(itemDir string, meta library.ItemMetadata) error {
	return library.RecoverInterruptedItemSwap(itemDir, meta)
}

// testSwapHook is an optional unit-test fault-injection hook invoked at critical
// rename/commit steps ("backup_v1", "place_v2", "save_manifest") during staged swaps.
var testSwapHook func(step, src, dst string) error

func newSwapToken() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%d-%s", os.Getpid(), hex.EncodeToString(b[:]))
}

func stagedRelPath(rel string) string {
	return filepath.ToSlash(strings.TrimSpace(rel)) + storage.TempSuffix
}

func isSwapStageDir(dir string) bool {
	return strings.HasPrefix(filepath.Base(filepath.Clean(dir)), library.SwapStageDirPrefix)
}

func stagedFullPath(stageDir, rel string) (string, error) {
	return library.ResolveItemPath(stageDir, stagedRelPath(rel))
}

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

func stagedMetaHasPrimaryMedia(meta library.ItemMetadata, stageDir string) bool {
	for _, mf := range meta.Media {
		switch mf.Role {
		case "video", "image", "motion", "audio":
			if p, err := stagedFullPath(stageDir, mf.Path); err == nil {
				if info, sErr := os.Stat(p); sErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
					return true
				}
			}
		}
	}
	return false
}

func copyVerifiedFileToStage(srcItemDir, rel, wantSHA, stageDir string) (int64, string, error) {
	srcFull, err := library.ResolveItemPath(srcItemDir, rel)
	if err != nil {
		return 0, "", err
	}
	dstFull, err := stagedFullPath(stageDir, rel)
	if err != nil {
		return 0, "", err
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return 0, "", err
	}
	in, err := os.Open(srcFull)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()

	tmp := storage.TempSiblingPath(dstFull)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", err
	}
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(tmp)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil {
		cleanup()
		return 0, "", err
	}
	if n <= 0 {
		cleanup()
		return 0, "", fmt.Errorf("download: 本地缓存文件为空 (%s)", rel)
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return 0, "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(tmp)
		return 0, "", fmt.Errorf("download: 本地缓存文件校验不匹配 (%s)", rel)
	}
	if err := os.Rename(tmp, dstFull); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	return n, gotSHA, nil
}

func writeBytesToStage(stageDir, rel string, data []byte) (int64, string, error) {
	dstFull, err := stagedFullPath(stageDir, rel)
	if err != nil {
		return 0, "", err
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return 0, "", err
	}
	if err := storage.WriteFileAtomic(dstFull, data, 0o600); err != nil {
		return 0, "", err
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:]), nil
}

func moveLiveStageOutputToSwapStage(srcPath, stageDir, rel string) error {
	dstFull, err := stagedFullPath(stageDir, rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return err
	}
	return os.Rename(srcPath, dstFull)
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

// commitStagedItemSwap verifies 100% of v2Meta's registered files inside stageDir
// ("<stageDir>/<rel>.part"), optionally archives V1 via ArchiveItemSnapshot when
// mode == ConflictResolveKeepBoth, moves replaced V1 files to ".trace-prev-<token>/",
// renames staged V2 files into itemDir, applies the unified automatic-mode fallback
// (preserving any un-replaced V1 file via restore+registration or quarantine, and
// quarantining locally-modified files before replacement), commits SaveItem(itemDir, v2Meta),
// and cleans up ".trace-prev-*". On ANY failure (including a Windows file sharing
// violation), it immediately rolls back V1 from ".trace-prev-*".
func (m *Manager) commitStagedItemSwap(
	itemDir string,
	v1Meta library.ItemMetadata,
	existsV1 bool,
	v2Meta library.ItemMetadata,
	stageDir string,
	mode string,
	forceOverwrite bool,
	relocatedV1Rels ...map[string]bool,
) (library.ItemMetadata, error) {
	itemDir = filepath.Clean(itemDir)
	stageDir = filepath.Clean(stageDir)
	normMode := normalizeConflictResolution(mode)
	autoPreserve := existsV1 && normMode == "" && !forceOverwrite
	untrackStage := m.trackActiveStageDir(stageDir)
	defer func() {
		untrackStage()
		_ = library.RemoveTempSubdirSafe(itemDir, stageDir)
	}()

	if err := library.RejectDirectoryLinks(itemDir); err != nil {
		return library.ItemMetadata{}, err
	}
	if err := library.RejectDirectoryLinks(stageDir); err != nil {
		return library.ItemMetadata{}, err
	}

	if existsV1 && localHasValidMedia(v1Meta) && !stagedMetaHasPrimaryMedia(v2Meta, stageDir) {
		return library.ItemMetadata{}, wrapRemoteDegradedMsg("源站未返回可用媒体文件，已保留本地原文件")
	}

	v2Files := library.RegisteredFiles(v2Meta)
	hasOrigSnap := false
	for _, mf := range v2Files {
		if strings.EqualFold(mf.Path, "orig.json") {
			hasOrigSnap = true
			break
		}
	}
	if !hasOrigSnap {
		if snapPath, sErr := stagedFullPath(stageDir, "orig.json"); sErr == nil {
			if info, stErr := os.Lstat(snapPath); stErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				v2Files = append(v2Files, library.ManifestFile{Path: "orig.json", Role: "snapshot"})
			}
		}
	}

	type verifiedStaged struct {
		rel        string
		role       string
		stagedFull string
		liveFull   string
		bytes      int64
		sha256     string
	}
	stagedList := make([]verifiedStaged, 0, len(v2Files))
	digests := make(map[string]verifiedStaged, len(v2Files))
	v2Slots := make(map[string]verifiedStaged, len(v2Files))
	v2GIFVideoStems := make(map[string]verifiedStaged)
	v2ContentSet := make(map[string]bool, len(v2Files))
	for _, mf := range v2Files {
		sFull, err := stagedFullPath(stageDir, mf.Path)
		if err != nil {
			return library.ItemMetadata{}, err
		}
		lFull, err := library.ResolveItemPath(itemDir, mf.Path)
		if err != nil {
			return library.ItemMetadata{}, err
		}
		info, err := os.Lstat(sFull)
		if err != nil {
			return library.ItemMetadata{}, fmt.Errorf("download: 暂存文件缺失 (%s): %w", mf.Path, err)
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			return library.ItemMetadata{}, fmt.Errorf("download: 暂存文件无效 (%s)", mf.Path)
		}
		shaHex, actualSize, err := hashFileSHA256(sFull)
		if err != nil {
			return library.ItemMetadata{}, err
		}
		if mf.Bytes > 0 && actualSize != mf.Bytes {
			return library.ItemMetadata{}, fmt.Errorf("download: 暂存文件大小不一致 (%s)", mf.Path)
		}
		if mf.SHA256 != "" && !strings.EqualFold(shaHex, mf.SHA256) {
			return library.ItemMetadata{}, fmt.Errorf("download: 暂存文件哈希不一致 (%s)", mf.Path)
		}
		vs := verifiedStaged{
			rel:        mf.Path,
			role:       mf.Role,
			stagedFull: sFull,
			liveFull:   lFull,
			bytes:      actualSize,
			sha256:     shaHex,
		}
		stagedList = append(stagedList, vs)
		lowerRel := strings.ToLower(filepath.ToSlash(mf.Path))
		digests[lowerRel] = vs
		if sk := mediaSlotKey(mf.Role, mf.Path); sk != "" {
			v2Slots[sk] = vs
		}
		if shaHex != "" && actualSize > 0 {
			v2ContentSet[strings.ToLower(strings.TrimSpace(mf.Role))+"|"+strings.ToLower(shaHex)+"|"+strconv.FormatInt(actualSize, 10)] = true
		}
	}

	for i := range v2Meta.Media {
		key := strings.ToLower(filepath.ToSlash(strings.TrimSpace(v2Meta.Media[i].Path)))
		if vs, ok := digests[key]; ok {
			v2Meta.Media[i].Bytes = vs.bytes
			v2Meta.Media[i].SHA256 = vs.sha256
			if strings.EqualFold(v2Meta.Media[i].Role, "video") && v2Meta.Media[i].GIF {
				if stem := trimKnownMediaExtForRole("video", key); stem != "" {
					v2GIFVideoStems[stem] = vs
				}
			}
		}
	}

	// Refuse to clobber any unregistered user-placed file at a new V2 target path.
	v1RegSet := make(map[string]bool)
	v1ManifestByPath := make(map[string]library.ManifestFile)
	v1MediaByPath := make(map[string]library.MediaFile)
	var v1Rels []string
	if existsV1 {
		for _, mf := range v1Meta.Media {
			if k := strings.ToLower(filepath.ToSlash(strings.TrimSpace(mf.Path))); k != "" {
				v1MediaByPath[k] = mf
			}
		}
		for _, mf := range library.RegisteredFiles(v1Meta) {
			k := strings.ToLower(filepath.ToSlash(mf.Path))
			if !v1RegSet[k] {
				v1RegSet[k] = true
				v1Rels = append(v1Rels, mf.Path)
				v1ManifestByPath[k] = mf
			}
		}
		if !v1RegSet["orig.json"] {
			if origSnap, err := library.ResolveItemPath(itemDir, "orig.json"); err == nil {
				if info, sErr := os.Lstat(origSnap); sErr == nil && info.Mode().IsRegular() {
					v1RegSet["orig.json"] = true
					v1Rels = append(v1Rels, "orig.json")
					v1ManifestByPath["orig.json"] = library.ManifestFile{Path: "orig.json", Role: "snapshot"}
				}
			}
		}
	}
	for _, vs := range stagedList {
		k := strings.ToLower(filepath.ToSlash(vs.rel))
		if !v1RegSet[k] {
			if _, statErr := os.Lstat(vs.liveFull); statErr == nil {
				return library.ItemMetadata{}, &site.Error{
					Site:    site.ID(v2Meta.Site),
					Kind:    site.ErrKindStorage,
					Message: "目标文件已存在且未由本地清单登记，已保留原文件",
				}
			}
		}
	}

	var archivedMeta library.ItemMetadata
	var didArchive bool
	if existsV1 && normMode == ConflictResolveKeepBoth {
		arch, err := m.lib.ArchiveItemSnapshot(v1Meta.ItemKey, time.Now().UTC())
		if err != nil {
			return library.ItemMetadata{}, err
		}
		archivedMeta = arch
		didArchive = true
	}

	token := strings.TrimPrefix(filepath.Base(stageDir), library.SwapStageDirPrefix)
	if token == "" || token == filepath.Base(stageDir) {
		token = newSwapToken()
	}
	prevDir := filepath.Join(itemDir, library.SwapPrevDirPrefix+token)
	if err := os.MkdirAll(prevDir, 0o700); err != nil {
		if didArchive {
			_, _ = m.lib.Delete(archivedMeta.ItemKey)
		}
		return library.ItemMetadata{}, err
	}
	if err := library.RejectDirectoryLinks(prevDir); err != nil {
		_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
		if didArchive {
			_, _ = m.lib.Delete(archivedMeta.ItemKey)
		}
		return library.ItemMetadata{}, err
	}

	type movedBackup struct {
		rel      string
		liveFull string
		prevFull string
		restored bool
	}
	type placedSwapFile struct {
		liveFull string
		bytes    int64
		sha256   string
	}
	var movedV1 []movedBackup
	movedV1ByLive := make(map[string]movedBackup)
	var placedV2 []placedSwapFile
	kindFlipped := existsV1 && v1Meta.ItemKey != "" &&
		library.CanonicalItemKey(v2Meta.Site, v2Meta.Kind, library.NormalizeRawID(v2Meta.Kind, v2Meta.ID)) != v1Meta.ItemKey

	rollback := func() {
		for i := len(placedV2) - 1; i >= 0; i-- {
			pf := placedV2[i]
			// Guard against deleting a file at liveFull that is NOT the V2
			// file placed by this swap (or when V1 backup no longer exists).
			if !fileMatchesExpectedIdentity(pf.liveFull, pf.bytes, pf.sha256) {
				continue
			}
			if mb, hadV1 := movedV1ByLive[canonicalStageDirKey(pf.liveFull)]; hadV1 {
				if _, pErr := os.Lstat(mb.prevFull); pErr != nil {
					continue
				}
			}
			_ = os.Remove(pf.liveFull)
		}
		allRestored := true
		for i := len(movedV1) - 1; i >= 0; i-- {
			mb := movedV1[i]
			if mb.restored {
				continue
			}
			if _, lErr := os.Lstat(mb.liveFull); lErr == nil {
				if filesHaveSameSHA256(mb.liveFull, mb.prevFull) {
					_ = os.Remove(mb.prevFull)
				} else {
					allRestored = false
				}
				continue
			} else if !os.IsNotExist(lErr) {
				allRestored = false
				continue
			}
			_ = os.MkdirAll(filepath.Dir(mb.liveFull), 0o700)
			if rErr := os.Rename(mb.prevFull, mb.liveFull); rErr != nil {
				allRestored = false
			}
		}
		if allRestored {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
		}
		if didArchive {
			_, _ = m.lib.Delete(archivedMeta.ItemKey)
		}
	}

	// Move existing V1 registered files (and item.json if Kind flipped) into prevDir.
	for _, rel := range v1Rels {
		liveFull, err := library.ResolveItemPath(itemDir, rel)
		if err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if _, statErr := os.Lstat(liveFull); os.IsNotExist(statErr) {
			continue
		} else if statErr != nil {
			rollback()
			return library.ItemMetadata{}, statErr
		}
		prevFull, err := library.ResolveItemPath(prevDir, stagedRelPath(rel))
		if err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if err := os.MkdirAll(filepath.Dir(prevFull), 0o700); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if hook := testSwapHook; hook != nil {
			if hErr := hook("backup_v1", liveFull, prevFull); hErr != nil {
				rollback()
				return library.ItemMetadata{}, hErr
			}
		}
		if err := os.Rename(liveFull, prevFull); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		mb := movedBackup{rel: rel, liveFull: liveFull, prevFull: prevFull}
		movedV1 = append(movedV1, mb)
		movedV1ByLive[canonicalStageDirKey(liveFull)] = mb
	}

	if kindFlipped {
		liveManifest := filepath.Join(itemDir, "item.json")
		if _, statErr := os.Lstat(liveManifest); statErr == nil {
			prevManifest := filepath.Join(prevDir, "item.json"+storage.TempSuffix)
			if err := os.Rename(liveManifest, prevManifest); err != nil {
				rollback()
				return library.ItemMetadata{}, err
			}
			mb := movedBackup{rel: "item.json", liveFull: liveManifest, prevFull: prevManifest}
			movedV1 = append(movedV1, mb)
			movedV1ByLive[canonicalStageDirKey(liveManifest)] = mb
		}
	}

	// Place verified V2 files into itemDir.
	for _, vs := range stagedList {
		if err := os.MkdirAll(filepath.Dir(vs.liveFull), 0o700); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if err := library.RejectDirectoryLinks(filepath.Dir(vs.liveFull)); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if hook := testSwapHook; hook != nil {
			if hErr := hook("place_v2", vs.stagedFull, vs.liveFull); hErr != nil {
				rollback()
				return library.ItemMetadata{}, hErr
			}
		}
		if err := os.Rename(vs.stagedFull, vs.liveFull); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		placedV2 = append(placedV2, placedSwapFile{
			liveFull: vs.liveFull,
			bytes:    vs.bytes,
			sha256:   vs.sha256,
		})
	}

	var toQuarantineAfterSave []swapQuarantinePending
	if autoPreserve {
		var restoredAny bool
		for i := range movedV1 {
			mb := &movedV1[i]
			if strings.EqualFold(mb.rel, "item.json") {
				continue
			}
			lowerRel := strings.ToLower(filepath.ToSlash(mb.rel))
			v1MF, hasV1MF := v1MediaByPath[lowerRel]
			v1Reg := v1ManifestByPath[lowerRel]
			role := firstNonEmptyStr(v1MF.Role, v1Reg.Role)
			if v1Reg.Path == "" {
				v1Reg.Path = mb.rel
			}
			if v1Reg.Role == "" {
				v1Reg.Role = role
			}

			prevSHA, prevBytes, hErr := hashFileSHA256(mb.prevFull)
			if hErr != nil {
				toQuarantineAfterSave = append(toQuarantineAfterSave, swapQuarantinePending{
					rel:      mb.rel,
					prevFull: mb.prevFull,
					source:   QuarantineNoticeSourceAutoSwapFallback,
					reason:   "自动替换时无法校验旧文件，已原样移入条目隔离目录（未删除）",
				})
				continue
			}

			replacingVS, replaced := digests[lowerRel]
			if !replaced {
				if sk := mediaSlotKey(role, mb.rel); sk != "" {
					if vs, ok := v2Slots[sk]; ok {
						replacingVS = vs
						replaced = true
					}
				}
			}
			if !replaced && strings.EqualFold(role, "image") && strings.EqualFold(path.Ext(lowerRel), ".gif") {
				if stem := trimKnownMediaExtForRole("image", lowerRel); stem != "" {
					if vs, ok := v2GIFVideoStems[stem]; ok {
						replacingVS = vs
						replaced = true
					}
				}
			}
			relocatedVerified := false
			if !replaced && isRelocatedV1Rel(relocatedV1Rels, mb.rel) && prevSHA != "" && prevBytes > 0 {
				contentKey := strings.ToLower(strings.TrimSpace(role)) + "|" + strings.ToLower(prevSHA) + "|" + strconv.FormatInt(prevBytes, 10)
				relocatedVerified = v2ContentSet[contentKey]
			}

			if replaced {
				if strings.EqualFold(prevSHA, replacingVS.sha256) {
					// Same exact bytes kept in V2: preserve LocallyModified flag if V1 had it.
					if v1MF.LocallyModified {
						markV2MediaLocallyModified(&v2Meta, replacingVS.rel, prevSHA)
					}
					continue
				}
				// V2 explicitly replaced this slot with different content.
				// If the old V1 file was locally modified (hash/size diverged yet valid
				// decodable media, or already flagged LocallyModified), quarantine it
				// before removing prevDir so the user's edited copy is never deleted.
				if isPrevFileLocallyModifiedValid(v1Meta, v1MF, v1Reg, mb.prevFull, prevBytes, prevSHA) {
					toQuarantineAfterSave = append(toQuarantineAfterSave, swapQuarantinePending{
						rel:      mb.rel,
						prevFull: mb.prevFull,
						source:   QuarantineNoticeSourceLocallyModified,
						reason:   "本地已改动的旧文件在被新版替换前已移入条目隔离目录（未删除）",
					})
				}
				continue
			}
			if relocatedVerified {
				continue
			}

			// Automatic-mode unified fallback: V1 registered file was NOT explicitly
			// replaced by V2 -> NEVER delete! Prefer restoring to formal path and
			// registering in v2Meta.Media (PreservedFromV1: true); fall back to
			// quarantine + notice whenever clean restoration/registration is impossible.
			contentMismatch := (v1MF.SHA256 != "" && !strings.EqualFold(prevSHA, v1MF.SHA256)) ||
				(v1MF.Bytes > 0 && prevBytes != v1MF.Bytes)
			isPlaceholder := isWeiboPlaceholderPrevFile(v1Meta, v1MF, mb.prevFull)
			var probe LocalMediaProbe
			probeOK := false
			if contentMismatch && !isPlaceholder && prevBytes > 0 {
				probe, probeOK = ProbeOnDiskMedia(context.Background(), v1Meta, v1Reg, mb.prevFull, prevBytes, prevSHA)
			}
			_, liveStatErr := os.Lstat(mb.liveFull)
			canRestore := !isPlaceholder && os.IsNotExist(liveStatErr) && prevBytes > 0 && (!contentMismatch || probeOK)
			if canRestore {
				if hook := testSwapHook; hook != nil {
					if hErr := hook("restore_v1_fallback", mb.prevFull, mb.liveFull); hErr != nil {
						canRestore = false
					}
				}
			}
			if canRestore {
				if mkErr := os.MkdirAll(filepath.Dir(mb.liveFull), 0o700); mkErr == nil {
					if lkErr := library.RejectDirectoryLinks(filepath.Dir(mb.liveFull)); lkErr == nil {
						if rnErr := os.Rename(mb.prevFull, mb.liveFull); rnErr == nil {
							mb.restored = true
							restoredAny = true
							preserved := library.MediaFile{
								Role:            role,
								Path:            mb.rel,
								Bytes:           prevBytes,
								SHA256:          prevSHA,
								PreservedFromV1: true,
							}
							if hasV1MF {
								preserved = v1MF
								preserved.Role = role
								preserved.Path = mb.rel
								preserved.Bytes = prevBytes
								preserved.SHA256 = prevSHA
								preserved.PreservedFromV1 = true
							}
							var probePtr *LocalMediaProbe
							if contentMismatch {
								preserved.LocallyModified = true
								if probeOK {
									pCopy := probe
									probePtr = &pCopy
								}
								if probe.Width > 0 {
									preserved.Width = probe.Width
								}
								if probe.Height > 0 {
									preserved.Height = probe.Height
								}
								if d := int(math.Round(probe.DurationSec)); d > 0 {
									preserved.Duration = d
								}
							}
							v2Meta.Media = append(v2Meta.Media, preserved)
							syncPreservedV1References(&v2Meta, v1Meta, preserved, probePtr)
							continue
						}
					}
				}
			}
			toQuarantineAfterSave = append(toQuarantineAfterSave, swapQuarantinePending{
				rel:      mb.rel,
				prevFull: mb.prevFull,
				source:   QuarantineNoticeSourceAutoSwapFallback,
				reason:   "自动替换时旧文件未包含在新版清单且无法直接沿用，已移入条目隔离目录（未删除）",
			})
		}
		if restoredAny {
			pruneDanglingPreservedMotionRefs(&v2Meta)
			if len(v2Meta.Missing) == 0 && v2Meta.Status == "partial" {
				v2Meta.Status = "complete"
			}
		}
	}

	preserveUserRecheckDecisions(&v2Meta, v1Meta, existsV1, mode)

	swapTargetStd := library.SiteCacheStandardVersion(v2Meta.Site, v2Meta.Kind)
	if strings.EqualFold(v2Meta.Site, "weibo") {
		swapTargetStd = library.CurrentCacheStandardVersion
	}
	if v2Meta.Status == "complete" && len(v2Meta.Missing) == 0 && v2Meta.CacheStandardVersion < swapTargetStd {
		v2Meta.CacheStandardVersion = swapTargetStd
	}
	if hook := testSwapHook; hook != nil {
		if hErr := hook("save_manifest", itemDir, filepath.Join(itemDir, "item.json")); hErr != nil {
			rollback()
			return library.ItemMetadata{}, hErr
		}
	}
	saved, err := m.lib.SaveItem(itemDir, v2Meta)
	if err != nil {
		rollback()
		return library.ItemMetadata{}, err
	}
	if kindFlipped {
		_ = m.lib.DeleteItem(v1Meta.ItemKey, false)
	}

	canCleanPrev := true
	if len(toQuarantineAfterSave) > 0 {
		canCleanPrev = m.quarantineSwapLeftovers(itemDir, saved, toQuarantineAfterSave)
	}
	if canCleanPrev {
		_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
	}
	removeEmptyItemSubdirs(itemDir)
	return saved, nil
}

type swapQuarantinePending struct {
	rel      string
	prevFull string
	source   string
	reason   string
}

func (m *Manager) quarantineSwapLeftovers(itemDir string, meta library.ItemMetadata, items []swapQuarantinePending) bool {
	if len(items) == 0 {
		return true
	}
	qDir, err := library.CreateQuarantineDir(itemDir, time.Now().UTC())
	if err != nil {
		return false
	}
	qDirBase := filepath.Base(qDir)
	type noticeGroup struct {
		source string
		reason string
		files  []string
	}
	groups := make(map[string]*noticeGroup)
	var groupOrder []string
	allMoved := true
	for _, it := range items {
		qRel, qErr := library.QuarantineFile(itemDir, qDir, it.prevFull, it.rel)
		if qErr != nil {
			allMoved = false
			continue
		}
		gKey := it.source + "\x00" + it.reason
		g, ok := groups[gKey]
		if !ok {
			g = &noticeGroup{source: it.source, reason: it.reason}
			groups[gKey] = g
			groupOrder = append(groupOrder, gKey)
		}
		g.files = append(g.files, qRel)
	}
	if len(groupOrder) == 0 {
		_ = os.Remove(qDir)
		return allMoved
	}
	itemKey := meta.ItemKey
	if itemKey == "" {
		itemKey = library.CanonicalItemKey(meta.Site, meta.Kind, library.NormalizeRawID(meta.Kind, meta.ID))
	}
	title := firstNonEmptyStr(meta.Title, meta.Desc, meta.Text, meta.Kind)
	for _, gKey := range groupOrder {
		g := groups[gKey]
		m.emitQuarantineNotice(QuarantineNotice{
			ItemKey:       itemKey,
			Site:          meta.Site,
			Kind:          meta.Kind,
			Title:         title,
			QuarantineDir: qDirBase,
			Files:         g.files,
			Reason:        g.reason,
			Source:        g.source,
		})
	}
	return allMoved
}

// quarantineLocallyModifiedBeforeInPlaceReplace checks whether finalFull on disk
// is a locally-modified registered file in previous whose bytes differ from
// newSHA. If so, it moves finalFull into ".trace-quarantine-*" BEFORE overwrite
// so the user's edited copy is never deleted; on error the caller must abort the
// overwrite and leave finalFull untouched. On success, the caller invokes commit
// after os.Rename succeeds (to emit the Tasks › 待处理 notice) or rollback if
// os.Rename fails (to restore finalFull from quarantine).
func (m *Manager) quarantineLocallyModifiedBeforeInPlaceReplace(
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role, finalRel, finalFull, newSHA string,
	forceOverwrite bool,
) (commit func(), rollback func(), err error) {
	if !exists || forceOverwrite || strings.TrimSpace(finalFull) == "" || strings.TrimSpace(newSHA) == "" {
		return nil, nil, nil
	}
	info, sErr := os.Lstat(finalFull)
	if sErr != nil || info.IsDir() || library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() {
		return nil, nil, nil
	}
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(finalRel)))
	var prevMF library.MediaFile
	hasPrevMF := false
	for _, mf := range previous.Media {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(mf.Path))) == norm {
			prevMF = mf
			hasPrevMF = true
			break
		}
	}
	if !hasPrevMF {
		return nil, nil, nil
	}
	oldSHA, oldBytes, hErr := hashFileSHA256(finalFull)
	if hErr != nil || strings.EqualFold(oldSHA, newSHA) {
		return nil, nil, nil
	}
	prevMeta := previous
	if strings.TrimSpace(prevMeta.ItemDir) == "" {
		prevMeta.ItemDir = itemDir
	}
	v1Reg := library.ManifestFile{
		Path:   prevMF.Path,
		Role:   firstNonEmptyStr(prevMF.Role, role),
		Bytes:  prevMF.Bytes,
		SHA256: prevMF.SHA256,
	}
	if !isPrevFileLocallyModifiedValid(prevMeta, prevMF, v1Reg, finalFull, oldBytes, oldSHA) {
		return nil, nil, nil
	}
	if hook := testSwapHook; hook != nil {
		if hErr := hook("quarantine_locally_modified", finalFull, itemDir); hErr != nil {
			return nil, nil, hErr
		}
	}
	qDir, qErr := library.CreateQuarantineDir(itemDir, time.Now().UTC())
	if qErr != nil {
		return nil, nil, qErr
	}
	qRel, qErr := library.QuarantineFile(itemDir, qDir, finalFull, finalRel)
	if qErr != nil {
		_ = os.Remove(qDir)
		return nil, nil, qErr
	}
	qFull := filepath.Join(qDir, filepath.FromSlash(qRel))
	qDirBase := filepath.Base(qDir)
	reason := "本地已改动的旧文件在被新版替换前已移入条目隔离目录（未删除）"
	if strings.EqualFold(role, "cover") {
		reason = "本地已改动的旧封面在被新版替换前已移入条目隔离目录（未删除）"
	}
	commit = func() {
		itemKey := prevMeta.ItemKey
		if itemKey == "" {
			itemKey = library.CanonicalItemKey(prevMeta.Site, prevMeta.Kind, library.NormalizeRawID(prevMeta.Kind, prevMeta.ID))
		}
		m.emitQuarantineNotice(QuarantineNotice{
			ItemKey:       itemKey,
			Site:          prevMeta.Site,
			Kind:          prevMeta.Kind,
			Title:         firstNonEmptyStr(prevMeta.Title, prevMeta.Desc, prevMeta.Text, prevMeta.Kind),
			QuarantineDir: qDirBase,
			Files:         []string{qRel},
			Reason:        reason,
			Source:        QuarantineNoticeSourceLocallyModified,
		})
	}
	rollback = func() {
		if _, lErr := os.Lstat(finalFull); os.IsNotExist(lErr) {
			if rErr := os.Rename(qFull, finalFull); rErr == nil {
				for dir := filepath.Dir(qFull); dir != qDir && strings.HasPrefix(dir, qDir+string(filepath.Separator)); dir = filepath.Dir(dir) {
					if os.Remove(dir) != nil {
						break
					}
				}
				_ = os.Remove(qDir)
			}
		}
	}
	return commit, rollback, nil
}

func isRelocatedV1Rel(relocatedSets []map[string]bool, rel string) bool {
	for _, set := range relocatedSets {
		if len(set) == 0 {
			continue
		}
		if set[rel] {
			return true
		}
		norm := filepath.ToSlash(strings.TrimSpace(rel))
		for k, v := range set {
			if v && strings.EqualFold(filepath.ToSlash(strings.TrimSpace(k)), norm) {
				return true
			}
		}
	}
	return false
}

func isWeiboPlaceholderPrevFile(meta library.ItemMetadata, mf library.MediaFile, prevFull string) bool {
	if !strings.EqualFold(meta.Site, string(site.Weibo)) {
		return false
	}
	if !strings.EqualFold(filepath.Ext(mf.Path), ".gif") && !strings.EqualFold(filepath.Ext(strings.TrimSuffix(prevFull, storage.TempSuffix)), ".gif") {
		return false
	}
	effectiveGIF := (mf.GIF || notePageGIFForPath(meta, mf.Path) || site.URLExplicitlyNamesGIFImage(mf.Source)) && !urlHasStaticImageExt(mf.Source)
	return site.LooksLikeExpiredPlaceholderImageFileForSite(site.Weibo, prevFull, mf.Source, mf.Width, mf.Height, effectiveGIF)
}

func isPrevFileLocallyModifiedValid(
	v1Meta library.ItemMetadata,
	v1MF library.MediaFile,
	v1Reg library.ManifestFile,
	prevFull string,
	prevBytes int64,
	prevSHA string,
) bool {
	if prevBytes <= 0 || prevSHA == "" {
		return false
	}
	if isWeiboPlaceholderPrevFile(v1Meta, v1MF, prevFull) {
		return false
	}
	if v1MF.LocallyModified {
		return true
	}
	contentMismatch := (v1MF.SHA256 != "" && !strings.EqualFold(prevSHA, v1MF.SHA256)) ||
		(v1MF.Bytes > 0 && prevBytes != v1MF.Bytes)
	if !contentMismatch {
		return false
	}
	_, valid := ProbeOnDiskMedia(context.Background(), v1Meta, v1Reg, prevFull, prevBytes, prevSHA)
	return valid
}

func markV2MediaLocallyModified(v2Meta *library.ItemMetadata, relPath, shaHex string) {
	if v2Meta == nil {
		return
	}
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(relPath)))
	for i := range v2Meta.Media {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(v2Meta.Media[i].Path))) == norm &&
			strings.EqualFold(v2Meta.Media[i].SHA256, shaHex) {
			v2Meta.Media[i].LocallyModified = true
		}
	}
}

func syncPreservedV1References(v2Meta *library.ItemMetadata, v1Meta library.ItemMetadata, preserved library.MediaFile, probe *LocalMediaProbe) {
	if v2Meta == nil || preserved.Path == "" {
		return
	}
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(preserved.Path)))
	clearMissingByRelOrRole(v2Meta, preserved)
	syncVideoInfoFromPreserved := func(vi *library.DouyinVideoInfo) {
		if vi == nil {
			return
		}
		if preserved.LocallyModified || vi.Width == 0 {
			if preserved.Width > 0 {
				vi.Width = preserved.Width
			}
		}
		if preserved.LocallyModified || vi.Height == 0 {
			if preserved.Height > 0 {
				vi.Height = preserved.Height
			}
		}
		if probe != nil {
			if probe.Width > 0 {
				vi.Width = probe.Width
			}
			if probe.Height > 0 {
				vi.Height = probe.Height
			}
			if probe.Bitrate > 0 {
				vi.Bitrate = probe.Bitrate
			}
			if probe.FPS > 0 {
				vi.FPS = probe.FPS
			}
			if probe.Codec != "" {
				vi.Codec = probe.Codec
			}
		}
	}

	if v1Meta.Music != nil && strings.ToLower(filepath.ToSlash(strings.TrimSpace(v1Meta.Music.File))) == norm {
		if v2Meta.Music == nil {
			cp := *v1Meta.Music
			v2Meta.Music = &cp
		} else if v2Meta.Music.File == "" {
			v2Meta.Music.File = preserved.Path
		}
	}
	if v1Meta.DouyinVideo != nil && strings.ToLower(filepath.ToSlash(strings.TrimSpace(v1Meta.DouyinVideo.File))) == norm {
		if v2Meta.DouyinVideo == nil {
			cp := *v1Meta.DouyinVideo
			syncVideoInfoFromPreserved(&cp)
			v2Meta.DouyinVideo = &cp
		} else if v2Meta.DouyinVideo.File == "" {
			v2Meta.DouyinVideo.File = preserved.Path
			syncVideoInfoFromPreserved(v2Meta.DouyinVideo)
		}
	}

	for _, oldPage := range v1Meta.NotePages {
		matchImage := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.Image))) == norm
		matchNoWM := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.NoWatermark))) == norm
		matchCover := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.Cover))) == norm
		matchMotion := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.Motion))) == norm
		matchVideo := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.Video))) == norm
		if !matchImage && !matchNoWM && !matchCover && !matchMotion && !matchVideo {
			continue
		}
		// Match #291/#292 primary-slot dimension semantics:
		//   - mixed video page (oldPage.Video != ""): video resolution, NOT cover dims
		//   - live photo page (oldPage.Image != "" && oldPage.Motion != ""): still image dims,
		//     while motion clip dims live in VideoInfo
		//   - cover-only / motion-only pages use cover / motion dims as primary.
		oldHasVideo := strings.TrimSpace(oldPage.Video) != ""
		oldHasImage := strings.TrimSpace(oldPage.Image) != ""
		foundIdx := -1
		for i := range v2Meta.NotePages {
			if v2Meta.NotePages[i].Index == oldPage.Index {
				foundIdx = i
				break
			}
		}
		if foundIdx >= 0 {
			dst := &v2Meta.NotePages[foundIdx]
			if matchImage && dst.Image == "" {
				dst.Image = preserved.Path
				if w := firstPositiveInt(preserved.Width, oldPage.Width); w > 0 {
					dst.Width = w
				}
				if h := firstPositiveInt(preserved.Height, oldPage.Height); h > 0 {
					dst.Height = h
				}
			}
			if matchNoWM && dst.NoWatermark == "" {
				dst.NoWatermark = preserved.Path
			}
			if matchCover && dst.Cover == "" {
				dst.Cover = preserved.Path
				if strings.TrimSpace(dst.Video) == "" && strings.TrimSpace(dst.Image) == "" && !oldHasVideo && !oldHasImage {
					if preserved.Width > 0 {
						dst.Width = preserved.Width
					}
					if preserved.Height > 0 {
						dst.Height = preserved.Height
					}
				}
			}
			if matchMotion && dst.Motion == "" {
				dst.Motion = preserved.Path
				if strings.TrimSpace(dst.Image) == "" && !oldHasImage {
					if w := firstPositiveInt(preserved.Width, oldPage.Width); w > 0 {
						dst.Width = w
					}
					if h := firstPositiveInt(preserved.Height, oldPage.Height); h > 0 {
						dst.Height = h
					}
				}
				if d := firstPositiveInt(preserved.Duration, oldPage.Duration); d > 0 {
					dst.Duration = d
				}
				if oldPage.VideoInfo != nil && strings.EqualFold(filepath.ToSlash(strings.TrimSpace(oldPage.VideoInfo.File)), norm) {
					if dst.VideoInfo == nil {
						vi := *oldPage.VideoInfo
						dst.VideoInfo = &vi
					}
					syncVideoInfoFromPreserved(dst.VideoInfo)
				}
			}
			if matchVideo && dst.Video == "" {
				dst.Video = preserved.Path
				if w := firstPositiveInt(preserved.Width, oldPage.Width); w > 0 {
					dst.Width = w
				}
				if h := firstPositiveInt(preserved.Height, oldPage.Height); h > 0 {
					dst.Height = h
				}
				if d := firstPositiveInt(preserved.Duration, oldPage.Duration); d > 0 {
					dst.Duration = d
				}
				if oldPage.VideoInfo != nil {
					if dst.VideoInfo == nil {
						vi := *oldPage.VideoInfo
						dst.VideoInfo = &vi
					}
					syncVideoInfoFromPreserved(dst.VideoInfo)
				}
			}
		} else {
			isPrimaryDims := matchImage || matchVideo ||
				(matchCover && !oldHasVideo && !oldHasImage) ||
				(matchMotion && !oldHasImage)
			cpWidth, cpHeight := oldPage.Width, oldPage.Height
			if isPrimaryDims {
				cpWidth = firstPositiveInt(preserved.Width, oldPage.Width)
				cpHeight = firstPositiveInt(preserved.Height, oldPage.Height)
			}
			cpDuration := oldPage.Duration
			if matchVideo || matchMotion {
				cpDuration = firstPositiveInt(preserved.Duration, oldPage.Duration)
			}
			cp := library.NotePageRecord{
				Index:      oldPage.Index,
				Kind:       oldPage.Kind,
				GIF:        oldPage.GIF,
				MediaID:    oldPage.MediaID,
				FromOrigin: oldPage.FromOrigin,
				Width:      cpWidth,
				Height:     cpHeight,
				Duration:   cpDuration,
			}
			if matchImage {
				cp.Image = preserved.Path
			}
			if matchNoWM {
				cp.NoWatermark = preserved.Path
			}
			if matchCover {
				cp.Cover = preserved.Path
			}
			if matchMotion {
				cp.Motion = preserved.Path
				if oldPage.VideoInfo != nil && strings.EqualFold(filepath.ToSlash(strings.TrimSpace(oldPage.VideoInfo.File)), norm) {
					vi := *oldPage.VideoInfo
					syncVideoInfoFromPreserved(&vi)
					cp.VideoInfo = &vi
				}
			}
			if matchVideo {
				cp.Video = preserved.Path
				if oldPage.VideoInfo != nil {
					vi := *oldPage.VideoInfo
					syncVideoInfoFromPreserved(&vi)
					cp.VideoInfo = &vi
				}
			}
			v2Meta.NotePages = append(v2Meta.NotePages, cp)
			sort.SliceStable(v2Meta.NotePages, func(a, b int) bool {
				return v2Meta.NotePages[a].Index < v2Meta.NotePages[b].Index
			})
		}
	}

	for _, oldPart := range v1Meta.Parts {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPart.File))) == norm {
			hasPart := false
			for i := range v2Meta.Parts {
				if v2Meta.Parts[i].Page == oldPart.Page || (oldPart.CID > 0 && v2Meta.Parts[i].CID == oldPart.CID) {
					hasPart = true
					if v2Meta.Parts[i].File == "" {
						v2Meta.Parts[i].File = preserved.Path
					}
					break
				}
			}
			if !hasPart {
				cp := oldPart
				cp.Subtitles = nil
				cp.SubtitleTracks = nil
				cp.Danmaku = ""
				if cp.Audio.SavedAs != cp.File {
					cp.Audio.SavedAs = ""
				}
				v2Meta.Parts = append(v2Meta.Parts, cp)
				sort.SliceStable(v2Meta.Parts, func(a, b int) bool {
					return v2Meta.Parts[a].Page < v2Meta.Parts[b].Page
				})
			}
		}
	}
}

func clearMissingByRelOrRole(meta *library.ItemMetadata, preserved library.MediaFile) {
	if meta == nil || len(meta.Missing) == 0 {
		return
	}
	normPath := strings.ToLower(filepath.ToSlash(strings.TrimSpace(preserved.Path)))
	role := strings.ToLower(strings.TrimSpace(preserved.Role))
	pageItem := ""
	if role == "image" {
		if idx := parseDynamicImageSlotIndex(preserved.Path, -1); idx >= 0 {
			pageItem = fmt.Sprintf("page_%02d", idx+1)
		}
	}
	kept := make([]library.MissingRecord, 0, len(meta.Missing))
	for _, rec := range meta.Missing {
		itemLower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(rec.Item)))
		if itemLower == normPath {
			continue
		}
		if role == "cover" && itemLower == "cover" {
			continue
		}
		if role == "audio" && strings.HasPrefix(strings.ToLower(path.Base(normPath)), "music.") && itemLower == "music" {
			continue
		}
		if pageItem != "" && itemLower == pageItem {
			continue
		}
		kept = append(kept, rec)
	}
	if len(kept) == 0 {
		meta.Missing = nil
	} else {
		meta.Missing = kept
	}
}

func pruneDanglingPreservedMotionRefs(meta *library.ItemMetadata) {
	if meta == nil || len(meta.Media) == 0 {
		return
	}
	have := make(map[string]bool, len(meta.Media))
	for _, mf := range meta.Media {
		if k := strings.ToLower(filepath.ToSlash(strings.TrimSpace(mf.Path))); k != "" {
			have[k] = true
		}
	}
	for i := range meta.Media {
		if meta.Media[i].PreservedFromV1 && meta.Media[i].Motion != "" {
			mk := strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.Media[i].Motion)))
			if !have[mk] {
				meta.Media[i].Motion = ""
			}
		}
	}
}

// preserveUserRecheckDecisions carries forward user-set IgnoredMissing and
// versioned SkipAutoRecheck metadata across non-conflict in-place updates so
// service-layer task completion reconciliation can clear version-released
// pauses, prune recovered IgnoredMissing entries, and preserve still-missing
// ones without losing user decisions during download manifest reconstruction.
func preserveUserRecheckDecisions(dst *library.ItemMetadata, prev library.ItemMetadata, exists bool, mode string) {
	if !exists || mode != "" || dst == nil {
		return
	}
	if len(dst.IgnoredMissing) == 0 && len(prev.IgnoredMissing) > 0 {
		dst.IgnoredMissing = append([]library.MissingRecord(nil), prev.IgnoredMissing...)
	}
	if !dst.SkipAutoRecheck && prev.SkipAutoRecheck {
		dst.SkipAutoRecheck = true
		dst.SkipAutoRecheckVersion = prev.SkipAutoRecheckVersion
	}
	if strings.TrimSpace(dst.QualityRecheckedAt) == "" && strings.TrimSpace(prev.QualityRecheckedAt) != "" {
		dst.QualityRecheckedAt = prev.QualityRecheckedAt
	}
}

func removeEmptyItemSubdirs(itemDir string) {
	itemDir = filepath.Clean(itemDir)
	entries, err := os.ReadDir(itemDir)
	if err != nil {
		return
	}
	for _, d := range entries {
		if !d.IsDir() || storage.IsTempName(d.Name()) || library.IsLinkLike(d.Type()) {
			continue
		}
		sub := filepath.Join(itemDir, d.Name())
		subEntries, sErr := os.ReadDir(sub)
		if sErr == nil && len(subEntries) == 0 {
			_ = os.Remove(sub)
		}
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

func bilibiliVideoAssetIDsFromPages(pages []bilibili.VideoPage) []string {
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

func classifyBilibiliVideoCIDRelation(cachedParts []library.VideoPartRecord, remotePages []bilibili.VideoPage) (string, string) {
	if len(cachedParts) == 0 {
		return "", ""
	}
	sortedLocal := append([]library.VideoPartRecord(nil), cachedParts...)
	sort.Slice(sortedLocal, func(i, j int) bool { return sortedLocal[i].Page < sortedLocal[j].Page })
	sortedRemote := append([]bilibili.VideoPage(nil), remotePages...)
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
			remoteByPage := make(map[int]bilibili.VideoPage, len(sortedRemote))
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
		remoteByPage := make(map[int]bilibili.VideoPage, len(sortedRemote))
		remoteByCID := make(map[int64]bilibili.VideoPage, len(sortedRemote))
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
	remoteByPage := make(map[int]bilibili.VideoPage, len(sortedRemote))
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
func classifyBilibiliVideoVsLocal(local library.ItemMetadata, detail bilibili.VideoDetail, t *Task) (ConflictNotice, bool, error) {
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
	detail bilibili.VideoDetail,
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
	var targetPages []bilibili.VideoPage
	for _, vp := range detail.Pages {
		if len(pageFilter) > 0 {
			if pageFilter[vp.Page] {
				targetPages = append(targetPages, vp)
			}
			continue
		}
		if cfg.MultiPart == "first" && vp.Page != 1 {
			continue
		}
		targetPages = append(targetPages, vp)
	}
	if len(targetPages) == 0 {
		targetPages = []bilibili.VideoPage{detail.Pages[0]}
	}

	itemDir := localMeta.ItemDir
	stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+newSwapToken())
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return err
	}
	untrackStage := m.trackActiveStageDir(stageDir)
	defer func() {
		untrackStage()
		_ = library.RemoveTempSubdirSafe(itemDir, stageDir)
	}()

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

	// Stage cover if enabled.
	if cfg.SaveCover && detail.Cover != "" {
		coverURL := bilibili.NormalizeImageURL(detail.Cover)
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
				v2Missing = append(v2Missing, library.MissingRecord{Item: "cover", Reason: "封面保存失败 (" + bilibili.KindOf(cErr) + ")"})
			}
		}
	}

	opts := bilibili.PlaySelectionOptions{
		PreferredCodec:      cfg.PreferredVideoCodec,
		CodecOrder:          cfg.CodecOrder,
		PreferLosslessAudio: cfg.PreferLosslessAudio,
		PreferDolbyAudio:    cfg.PreferDolbyAudio,
		TargetQn:            targetQuality(cfg.VideoQuality),
	}

	reuseLocalPartToStage := func(vp bilibili.VideoPage, lp library.VideoPartRecord) (library.VideoPartRecord, []library.MediaFile, error) {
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
		partRec, partFiles, dlErr := m.stageSingleBilibiliPart(ctx, t, detail.BVID, detail.AID, vp, opts, cfg, stageDir, hasSameCID, lp, itemDir, localMeta)
		if dlErr != nil {
			// Invariant #3: on mixed V2 edits, if an unchanged CID fails remote download
			// because CDN expired or degraded, reuse the verified local V1 part (never on manual ForceOverwrite).
			if !forceOverwrite && hasSameCID && ctx.Err() == nil && !isStorageError(dlErr) {
				reusedPart, reusedFiles, rErr := reuseLocalPartToStage(vp, lp)
				if rErr == nil {
					v2Parts = append(v2Parts, reusedPart)
					v2Media = append(v2Media, reusedFiles...)
					m.setFileProgress(t, "video", reusedPart.File, "completed", reusedFiles[0].Bytes, reusedFiles[0].Bytes, 0)
					continue
				}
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

	saved, err := m.commitStagedItemSwap(itemDir, localMeta, true, v2Meta, stageDir, mode, forceOverwrite)
	if err != nil {
		return err
	}
	t.ItemKey = saved.ItemKey
	return nil
}

func copyVerifiedFileToStageFromDstRel(srcItemDir, srcRel, wantSHA, stageDir, dstRel string) (int64, string, error) {
	srcFull, err := library.ResolveItemPath(srcItemDir, srcRel)
	if err != nil {
		return 0, "", err
	}
	dstFull, err := stagedFullPath(stageDir, dstRel)
	if err != nil {
		return 0, "", err
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return 0, "", err
	}
	in, err := os.Open(srcFull)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()

	tmp := storage.TempSiblingPath(dstFull)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", err
	}
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(tmp)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil || n <= 0 {
		cleanup()
		if err != nil {
			return 0, "", err
		}
		return 0, "", fmt.Errorf("empty file %s", srcRel)
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return 0, "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(tmp)
		return 0, "", fmt.Errorf("sha256 mismatch for %s", srcRel)
	}
	if err := os.Rename(tmp, dstFull); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	return n, gotSHA, nil
}

func cloneStageSubtask(parent *Task, stageDir string) Task {
	var sub Task
	if parent != nil {
		sub = *parent
		sub.TaskID = ""
		sub.Files = nil
		sub.ProgressOwner = parent
		sub.Attempts = parent.Attempts
	}
	sub.ItemDir = stageDir
	return sub
}

func fileMatchesExpectedIdentity(path string, expectedBytes int64, expectedSHA string) bool {
	if strings.TrimSpace(expectedSHA) == "" || expectedBytes <= 0 {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() {
		return false
	}
	if info.Size() != expectedBytes {
		return false
	}
	gotSHA, gotBytes, err := hashFileSHA256(path)
	if err != nil {
		return false
	}
	return gotBytes == expectedBytes && strings.EqualFold(gotSHA, expectedSHA)
}

func filesHaveSameSHA256(a, b string) bool {
	ia, err := os.Lstat(a)
	if err != nil || library.IsLinkLike(ia.Mode()) || !ia.Mode().IsRegular() {
		return false
	}
	ib, err := os.Lstat(b)
	if err != nil || library.IsLinkLike(ib.Mode()) || !ib.Mode().IsRegular() {
		return false
	}
	if ia.Size() != ib.Size() {
		return false
	}
	ha, _, err := hashFileSHA256(a)
	if err != nil || ha == "" {
		return false
	}
	hb, _, err := hashFileSHA256(b)
	if err != nil || hb == "" {
		return false
	}
	return strings.EqualFold(ha, hb)
}

// swapVerifiedFileInPlace atomically swaps a verified new file (currently at
// stagedReadyPath, e.g. mp4Path+".part") over liveRel inside itemDir by moving
// any existing live file into ".trace-prev-<token>/<liveRel>.part" first,
// running commitManifest, and rolling back immediately if any rename or manifest
// write fails.
func swapVerifiedFileInPlace(itemDir, liveRel, stagedReadyPath string, commitManifest func() error) error {
	return swapVerifiedFileInPlaceInternal(itemDir, liveRel, stagedReadyPath, commitManifest, nil)
}

func swapVerifiedFileInPlaceInternal(
	itemDir, liveRel, stagedReadyPath string,
	commitManifest func() error,
	beforeCleanPrev func(prevFull, v2SHA string) bool,
) error {
	itemDir = filepath.Clean(itemDir)
	liveFull, err := library.ResolveItemPath(itemDir, liveRel)
	if err != nil {
		return err
	}
	v2SHA, v2Bytes, err := hashFileSHA256(stagedReadyPath)
	if err != nil {
		return err
	}
	hasOld := false
	if info, sErr := os.Lstat(liveFull); sErr == nil && !info.IsDir() {
		hasOld = true
	} else if sErr != nil && !os.IsNotExist(sErr) {
		return sErr
	}

	var prevDir, prevFull string
	if hasOld {
		prevDir = filepath.Join(itemDir, library.SwapPrevDirPrefix+newSwapToken())
		if err := os.MkdirAll(prevDir, 0o700); err != nil {
			return err
		}
		prevFull, err = library.ResolveItemPath(prevDir, stagedRelPath(liveRel))
		if err != nil {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
			return err
		}
		if err := os.MkdirAll(filepath.Dir(prevFull), 0o700); err != nil {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
			return err
		}
		if hook := testSwapHook; hook != nil {
			if hErr := hook("backup_v1", liveFull, prevFull); hErr != nil {
				_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
				return hErr
			}
		}
		if err := os.Rename(liveFull, prevFull); err != nil {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
			return err
		}
	}

	v2Placed := false
	restoreOld := func() {
		// Only remove liveFull if this swap actually placed V2 there, its
		// current content still matches this swap's V2 identity, and (when an
		// old V1 existed) the V1 backup is still present on disk.
		if v2Placed && fileMatchesExpectedIdentity(liveFull, v2Bytes, v2SHA) {
			canRemove := true
			if hasOld && prevFull != "" {
				if _, pErr := os.Lstat(prevFull); pErr != nil {
					canRemove = false
				}
			}
			if canRemove {
				_ = os.Remove(liveFull)
			}
		}
		if hasOld && prevFull != "" {
			if _, lErr := os.Lstat(liveFull); os.IsNotExist(lErr) {
				if rErr := os.Rename(prevFull, liveFull); rErr == nil {
					_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
				}
			} else if lErr == nil && filesHaveSameSHA256(liveFull, prevFull) {
				_ = os.Remove(prevFull)
				_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
			}
		}
	}

	if hook := testSwapHook; hook != nil {
		if hErr := hook("place_v2", stagedReadyPath, liveFull); hErr != nil {
			_ = os.Remove(stagedReadyPath)
			restoreOld()
			return hErr
		}
	}
	if err := os.Rename(stagedReadyPath, liveFull); err != nil {
		restoreOld()
		return err
	}
	v2Placed = true

	if commitManifest != nil {
		if hook := testSwapHook; hook != nil {
			if hErr := hook("save_manifest", itemDir, filepath.Join(itemDir, "item.json")); hErr != nil {
				restoreOld()
				return hErr
			}
		}
		if err := commitManifest(); err != nil {
			restoreOld()
			return err
		}
	}

	if prevDir != "" {
		canCleanPrev := true
		if prevFull != "" && beforeCleanPrev != nil {
			canCleanPrev = beforeCleanPrev(prevFull, v2SHA)
		}
		if canCleanPrev {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
		}
	}
	return nil
}

// swapVerifiedFileInPlaceWithGuard wraps swapVerifiedFileInPlaceInternal so that
// when the replaced live file was locally modified (hash-mismatched valid
// decodable media or LocallyModified=true) and differs from the newly staged V2
// file, the old file is quarantined into ".trace-quarantine-*" with a
// Tasks › 待处理 notice before removing ".trace-prev-*".
func (m *Manager) swapVerifiedFileInPlaceWithGuard(
	itemDir string,
	prevMeta library.ItemMetadata,
	liveRel string,
	stagedReadyPath string,
	commitManifest func() error,
) error {
	return swapVerifiedFileInPlaceInternal(itemDir, liveRel, stagedReadyPath, commitManifest, func(prevFull, v2SHA string) bool {
		if prevSHA, prevBytes, hErr := hashFileSHA256(prevFull); hErr == nil && !strings.EqualFold(prevSHA, v2SHA) {
			var v1MF library.MediaFile
			for _, mf := range prevMeta.Media {
				if strings.EqualFold(filepath.ToSlash(mf.Path), filepath.ToSlash(liveRel)) {
					v1MF = mf
					break
				}
			}
			v1Reg := library.ManifestFile{Path: liveRel, Role: firstNonEmptyStr(v1MF.Role, "video"), Bytes: v1MF.Bytes, SHA256: v1MF.SHA256}
			if isPrevFileLocallyModifiedValid(prevMeta, v1MF, v1Reg, prevFull, prevBytes, prevSHA) {
				return m.quarantineSwapLeftovers(itemDir, prevMeta, []swapQuarantinePending{{
					rel:      liveRel,
					prevFull: prevFull,
					source:   QuarantineNoticeSourceLocallyModified,
					reason:   "本地已改动的旧文件在被新版替换前已移入条目隔离目录（未删除）",
				}})
			}
		}
		return true
	})
}

func (m *Manager) stageSingleBilibiliPart(
	ctx context.Context,
	parentTask *Task,
	bvid string,
	aid int64,
	page bilibili.VideoPage,
	opts bilibili.PlaySelectionOptions,
	cfg settings.DownloadSettings,
	stageDir string,
	hasSameCID bool,
	localPart library.VideoPartRecord,
	localItemDir string,
	localMeta library.ItemMetadata,
) (library.VideoPartRecord, []library.MediaFile, error) {
	partOpts := opts
	partOpts.ExpectedDurationSec = page.Duration
	plan, err := m.client.PlayURL(ctx, bvid, page.CID, partOpts)
	if err != nil {
		return library.VideoPartRecord{}, nil, err
	}
	if hasSameCID && localPart.Video.Quality > 0 {
		if bilibili.CompareVideoQuality(
			plan.Video.Quality, plan.Video.Width, plan.Video.Height,
			localPart.Video.Quality, localPart.Video.Width, localPart.Video.Height,
		) < 0 {
			return library.VideoPartRecord{}, nil, wrapRemoteDegradedMsg("源站返回画质低于本地已缓存版本")
		}
	}

	mp4Rel := fmt.Sprintf("P%02d.mp4", page.Page)
	mp4Staged, err := stagedFullPath(stageDir, mp4Rel)
	if err != nil {
		return library.VideoPartRecord{}, nil, err
	}
	subTask := cloneStageSubtask(parentTask, stageDir)

	var refreshed *bilibili.PlayPlan
	refresh := func() (bilibili.PlayPlan, error) {
		if refreshed != nil {
			return *refreshed, nil
		}
		fresh, rErr := m.client.PlayURL(ctx, bvid, page.CID, partOpts)
		if rErr == nil {
			refreshed = &fresh
		}
		return fresh, rErr
	}
	videoURLsFor := func(cand bilibili.SelectedVideoStream) func() ([]string, error) {
		return func() ([]string, error) {
			fresh, rErr := refresh()
			if rErr != nil {
				return nil, rErr
			}
			if fresh.Mode != plan.Mode {
				return nil, &bilibili.SiteError{Kind: bilibili.ErrKindUnavailable, Message: "续传地址画质变化"}
			}
			matched, ok := fresh.VideoStreamMatching(cand.Quality, cand.CodecID, cand.Codecs)
			if !ok {
				return nil, &bilibili.SiteError{Kind: bilibili.ErrKindUnavailable, Message: "续传地址画质变化"}
			}
			return matched.URLs, nil
		}
	}
	audioURLs := func(orig *bilibili.SelectedAudioStream, fallback bool) func() ([]string, error) {
		return func() ([]string, error) {
			fresh, rErr := refresh()
			if rErr != nil {
				return nil, rErr
			}
			cand := fresh.Audio
			if fallback {
				cand = fresh.FallbackAudio
			}
			if orig == nil || cand == nil || cand.Quality != orig.Quality {
				return nil, &bilibili.SiteError{Kind: bilibili.ErrKindUnavailable, Message: "续传地址音质变化"}
			}
			return cand.URLs, nil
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
		},
		Available: availableRecord(plan),
	}

	var summary MuxTrackSummary
	if plan.Mode == "dash" {
		videoCandidates := make([]bilibili.SelectedVideoStream, 0, 1+len(plan.FallbackVideos))
		videoCandidates = append(videoCandidates, plan.Video)
		videoCandidates = append(videoCandidates, plan.FallbackVideos...)

		var (
			chosenVideo bilibili.SelectedVideoStream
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
		}
		var aPath string
		if plan.Audio != nil {
			part.Audio = library.PartAudioInfo{Quality: plan.Audio.Quality, Name: plan.Audio.Name, SavedAs: mp4Rel}
			mainAudio := plan.Audio
			isHigh := plan.Audio.Quality == 30250 || plan.Audio.Quality == 30251
			useFallbackAudio := false
			if isHigh {
				sideRel := fmt.Sprintf("P%02d.audio-%d.m4a", page.Page, plan.Audio.Quality)
				sideStaged, sErr := stagedFullPath(stageDir, sideRel)
				if sErr != nil {
					return library.VideoPartRecord{}, nil, sErr
				}
				rawHighPath := filepath.Join(stageDir, fmt.Sprintf("%sP%02d.audio-%d.raw.m4s", storage.TempPrefix, page.Page, plan.Audio.Quality))
				if _, _, aErr := m.downloadStreamWithRefresh(ctx, plan.Audio.URLs, rawHighPath, &subTask, audioURLs(plan.Audio, false)); aErr != nil {
					_ = os.Remove(rawHighPath)
					return library.VideoPartRecord{}, nil, aErr
				}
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
					useFallbackAudio = true
				} else {
					// Reuse rawHighPath directly to mux plan.Audio into Pxx.mp4 when no AAC fallback exists.
					aPath = rawHighPath
					mainAudio = nil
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
				aPath = filepath.Join(stageDir, fmt.Sprintf("%sP%02d.audio-%d.m4s", storage.TempPrefix, page.Page, mainAudio.Quality))
				if _, _, err := m.downloadStreamWithRefresh(ctx, mainAudio.URLs, aPath, &subTask, audioURLs(mainAudio, useFallbackAudio)); err != nil {
					return library.VideoPartRecord{}, nil, err
				}
			}
		}
		muxTmp := storage.TempSiblingPath(mp4Staged)
		if _, err := MuxDASHFilesContext(ctx, vPath, aPath, muxTmp); err != nil {
			_ = os.Remove(muxTmp)
			return library.VideoPartRecord{}, nil, err
		}
		summary, err = InspectMP4FileContext(ctx, muxTmp)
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
		if raw, dErr := m.client.DanmakuXMLWithOptions(ctx, page.CID, page.Duration, bilibili.DanmakuOptions{BVID: bvid, AID: aid}); dErr == nil && len(raw) > 0 {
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

func isSafeBilibiliDynamicSupersetEnrichment(local library.ItemMetadata, localImages []library.MediaFile, dynImages []bilibili.DynamicMedia, videoRefs []string) bool {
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
func matchBilibiliDynamicPureDeletion(localImages []library.MediaFile, localVideos []string, dynImages []bilibili.DynamicMedia, videoRefs []string) ([]int, bool) {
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

func classifyBilibiliDynamicVsLocal(local library.ItemMetadata, dyn bilibili.DynamicItem, videoRefs []string, t *Task) (ConflictNotice, bool, error) {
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

// --- Douyin / Weibo / X WorkDownloadPlan Safeguards, Tripwire & Asset Helpers ---

func buildPlanAssetIDs(plan WorkDownloadPlan) []string {
	if len(plan.AssetIDs) > 0 {
		var out []string
		for _, raw := range plan.AssetIDs {
			if tok := library.SanitizeMediaToken(raw); tok != "" {
				out = append(out, tok)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	var derived []string
	if tok := library.SanitizeMediaToken(plan.MediaID); tok != "" {
		derived = append(derived, tok)
	}
	for _, p := range plan.Pages {
		if tok := library.SanitizeMediaToken(p.MediaID); tok != "" {
			derived = append(derived, tok)
		}
	}
	if plan.Article != nil {
		for _, blk := range plan.Article.Blocks {
			if tok := library.SanitizeMediaToken(blk.MediaID); tok != "" {
				derived = append(derived, tok)
			}
		}
	}
	return derived
}

func planHasAnyMediaURLs(plan WorkDownloadPlan) bool {
	if len(plan.OriginalURLs) > 0 || len(plan.VideoURLs) > 0 {
		return true
	}
	for _, p := range plan.Pages {
		if len(p.ImageURLs) > 0 || len(p.VideoURLs) > 0 || len(p.OriginalURLs) > 0 {
			return true
		}
	}
	if plan.Article != nil {
		if len(plan.Article.CoverURLs) > 0 {
			return true
		}
		for _, blk := range plan.Article.Blocks {
			if len(blk.ImageURLs) > 0 {
				return true
			}
		}
	}
	return false
}

func normalizeComparablePageKind(siteID site.ID, rawKind string, isGIF bool) string {
	k := strings.ToLower(strings.TrimSpace(rawKind))
	switch k {
	case "live_photo", "motion":
		return "motion"
	case "animated_gif", "gif":
		if siteID == site.Weibo {
			return "image"
		}
		if siteID == site.X {
			return "video_gif"
		}
		return "gif"
	case "video":
		if isGIF {
			if siteID == site.X {
				return "video_gif"
			}
			if siteID == site.Weibo {
				return "image"
			}
		}
		return "video"
	case "unknown":
		return "unknown"
	default:
		return "image"
	}
}

func normalizedVideoResolutionTier(w, h int, labels ...string) int {
	if w > 0 && h > 0 {
		shortEdge, longEdge := w, h
		if h < w {
			shortEdge, longEdge = h, w
		}
		switch {
		case shortEdge >= 2100 || (longEdge >= 3800 && shortEdge >= 1500):
			return 2160
		case shortEdge >= 1400 || (longEdge >= 2560 && shortEdge >= 1050):
			return 1440
		case shortEdge >= 1000 || (longEdge >= 1900 && shortEdge >= 720):
			return 1080
		case shortEdge >= 700 || (longEdge >= 1260 && shortEdge >= 480):
			return 720
		case shortEdge >= 460 || (longEdge >= 840 && shortEdge >= 320):
			return 480
		case shortEdge >= 320 || (longEdge >= 620 && shortEdge >= 240):
			return 360
		default:
			return shortEdge
		}
	}
	best := 0
	for _, raw := range labels {
		lower := strings.ToLower(strings.TrimSpace(raw))
		if lower == "" {
			continue
		}
		tier := 0
		switch {
		case strings.Contains(lower, "4k") || strings.Contains(lower, "2160"):
			tier = 2160
		case strings.Contains(lower, "2k") || strings.Contains(lower, "1440"):
			tier = 1440
		case strings.Contains(lower, "1080") || strings.Contains(lower, "原画") || strings.Contains(lower, "蓝光") || strings.Contains(lower, "fhd"):
			tier = 1080
		case strings.Contains(lower, "720") || strings.Contains(lower, "_hd") || strings.Contains(lower, "超清") || strings.Contains(lower, "高清"):
			tier = 720
		case strings.Contains(lower, "480") || strings.Contains(lower, "_sd") || strings.Contains(lower, "标清"):
			tier = 480
		case strings.Contains(lower, "360") || strings.Contains(lower, "_ld") || strings.Contains(lower, "流畅"):
			tier = 360
		}
		if tier > best {
			best = tier
		}
	}
	return best
}

// DetectVideoDynamicRange normalizes an HDR/Dolby Vision dynamic range marker
// from a stream dynamicRange, gear, or quality label.
func DetectVideoDynamicRange(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if lower == "" {
		return ""
	}
	if strings.Contains(lower, "dolby") || strings.Contains(lower, "dvh1") || strings.Contains(lower, "dvhe") || lower == "dv" {
		return "DOLBY_VISION"
	}
	if strings.Contains(lower, "hdr10+") {
		return "HDR10+"
	}
	if strings.Contains(lower, "hdr10") {
		return "HDR10"
	}
	if strings.Contains(lower, "hlg") {
		return "HLG"
	}
	if strings.Contains(lower, "hdr") || strings.Contains(lower, "pq") {
		return "HDR"
	}
	return ""
}

// VideoDynamicRangeRank maps dynamic range / gear / quality labels to an ordered
// rank (0 = SDR, 1 = HDR/HDR10/HLG/PQ, 2 = HDR10+/Dolby Vision).
func VideoDynamicRangeRank(values ...string) int {
	best := 0
	for _, v := range values {
		lower := strings.ToLower(strings.TrimSpace(v))
		if lower == "" {
			continue
		}
		rank := 0
		if strings.Contains(lower, "dolby") || strings.Contains(lower, "dvh") || strings.Contains(lower, "hdr10+") || lower == "dv" {
			rank = 2
		} else if strings.Contains(lower, "hdr") || strings.Contains(lower, "hlg") || strings.Contains(lower, "pq") {
			rank = 1
		}
		if rank > best {
			best = rank
		}
	}
	return best
}

// ProbeWeiboLocalVideoInfo lazily inspects the on-disk MP4 for a cached Weibo
// video (without reading mdat or computing SHA-256) and returns an effective
// DouyinVideoInfo reflecting true disk dimensions, probed FPS, measured bitrate
// (when DurationSec >= 2 or local Bitrate == 0), and probed codec. When the file
// is missing or unparseable, it falls back cleanly to dv with probed == false.
func ProbeWeiboLocalVideoInfo(itemDir string, dv library.DouyinVideoInfo) (effective library.DouyinVideoInfo, inflatedBitrate bool, probed bool) {
	effective = dv
	if strings.TrimSpace(itemDir) == "" || strings.TrimSpace(dv.File) == "" {
		return effective, false, false
	}
	full, err := library.ResolveItemPath(itemDir, dv.File)
	if err != nil {
		return effective, false, false
	}
	summary, err := InspectMP4StructureContext(context.Background(), full)
	if err != nil {
		return effective, false, false
	}
	probed = true
	if summary.Width > 0 && summary.Height > 0 {
		effective.Width = summary.Width
		effective.Height = summary.Height
	}
	if summary.FPS > 0 {
		effective.FPS = summary.FPS
	}
	if summary.DurationSec >= 2 && summary.Bitrate > 0 {
		if dv.Bitrate > 0 && float64(dv.Bitrate) > float64(summary.Bitrate)*1.5 {
			inflatedBitrate = true
		}
		effective.Bitrate = summary.Bitrate
	} else if summary.Bitrate > 0 && effective.Bitrate == 0 {
		effective.Bitrate = summary.Bitrate
	}
	if codec := summaryPrimaryVideoCodec(summary); codec != "" {
		effective.Codec = codec
	}
	return effective, inflatedBitrate, true
}

// WeiboVideoInfoWithCheckedCeiling returns a copy of local with any active
// previously checked higher remote metrics folded in as an anti-loop ceiling
// for automatic upgrade checks (downgrade checks must still compare against raw
// disk metrics). Ceilings that are due for retry under WeiboCheckedShouldRetry
// are not folded in.
func WeiboVideoInfoWithCheckedCeiling(local library.DouyinVideoInfo) library.DouyinVideoInfo {
	return WeiboVideoInfoWithCheckedCeilingAt(local, time.Now().UTC())
}

// WeiboVideoInfoWithCheckedCeilingAt is the clock-explicit variant of
// WeiboVideoInfoWithCheckedCeiling.
func WeiboVideoInfoWithCheckedCeilingAt(local library.DouyinVideoInfo, now time.Time) library.DouyinVideoInfo {
	if !library.DouyinVideoHasCheckedCeiling(&local) {
		return local
	}
	if library.WeiboCheckedShouldRetry(local.CheckedReason, local.CheckedAt, local.CheckedRetryCount, now) {
		return local
	}
	ceil := local
	localPixels := int64(ceil.Width) * int64(ceil.Height)
	checkedPixels := int64(local.CheckedWidth) * int64(local.CheckedHeight)
	if checkedPixels > localPixels {
		ceil.Width = local.CheckedWidth
		ceil.Height = local.CheckedHeight
	} else if local.CheckedTier > 0 {
		curTier := normalizedVideoResolutionTier(ceil.Width, ceil.Height, ceil.QualityName, ceil.Gear)
		if local.CheckedTier > curTier {
			ceil.Width = 0
			ceil.Height = 0
			ceil.QualityName = fmt.Sprintf("%dP", local.CheckedTier)
			ceil.Gear = ceil.QualityName
		}
	}
	if VideoDynamicRangeRank(local.CheckedDynamicRange) > VideoDynamicRangeRank(ceil.DynamicRange, ceil.Gear, ceil.QualityName) {
		ceil.DynamicRange = local.CheckedDynamicRange
	}
	if local.CheckedFPS > ceil.FPS {
		ceil.FPS = local.CheckedFPS
	}
	if local.CheckedBitrate > ceil.Bitrate {
		ceil.Bitrate = local.CheckedBitrate
	}
	return ceil
}

func videoBitrateUpgrades(localBitrate, remoteBitrate int64, requireMargin bool) bool {
	if remoteBitrate <= 0 {
		return false
	}
	if localBitrate <= 0 {
		return true
	}
	if requireMargin {
		return remoteBitrate*100 > localBitrate*105
	}
	return remoteBitrate > localBitrate
}

func videoStreamSpecsNeedUpgrade(
	localW, localH, localFPS int,
	localBitrate int64,
	localQuality, localGear, localDR string,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate int64,
	remoteQuality, remoteGear, remoteDR string,
	requireBitrateMargin bool,
) bool {
	localDRRank := VideoDynamicRangeRank(localDR, localGear, localQuality)
	remoteDRRank := VideoDynamicRangeRank(remoteDR, remoteGear, remoteQuality)
	sameResUpgrades := func() bool {
		if remoteDRRank > localDRRank {
			return true
		}
		if remoteDRRank < localDRRank {
			return false
		}
		if remoteFPS > 0 && (localFPS == 0 || remoteFPS > localFPS) {
			return true
		}
		if localFPS > 0 && remoteFPS > 0 && remoteFPS < localFPS {
			return false
		}
		return videoBitrateUpgrades(localBitrate, remoteBitrate, requireBitrateMargin)
	}

	localPixels := int64(localW) * int64(localH)
	remotePixels := int64(remoteW) * int64(remoteH)
	if localPixels > 0 && remotePixels > 0 {
		if remotePixels > localPixels {
			return true
		}
		if remotePixels < localPixels {
			return false
		}
		return sameResUpgrades()
	}
	// Dimension-less stream (e.g. Weibo /tv/api/component or page_info.urls without template=WxH):
	// compare normalized resolution tier first, then HDR, FPS and bitrate within the same tier.
	localTier := normalizedVideoResolutionTier(localW, localH, localQuality, localGear)
	remoteTier := normalizedVideoResolutionTier(remoteW, remoteH, remoteQuality, remoteGear)
	if localTier > 0 && remoteTier > 0 {
		if remoteTier > localTier {
			return true
		}
		if remoteTier < localTier {
			return false
		}
		return sameResUpgrades()
	}
	if localPixels == 0 {
		return sameResUpgrades()
	}
	return false
}

func originalVideoResolutionNeedsUpgrade(
	localW, localH int,
	localQuality, localGear string,
	remoteW, remoteH int,
	remoteQuality, remoteGear string,
) bool {
	localPixels := int64(localW) * int64(localH)
	remotePixels := int64(remoteW) * int64(remoteH)
	if localPixels <= 0 || remotePixels <= 0 {
		return false
	}
	if remotePixels > localPixels {
		return true
	}
	if remotePixels < localPixels {
		return false
	}
	localTier := normalizedVideoResolutionTier(localW, localH, localQuality, localGear)
	remoteTier := normalizedVideoResolutionTier(remoteW, remoteH, remoteQuality, remoteGear)
	return localTier > 0 && remoteTier > localTier
}

func planUpgradesSingleVideo(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	return planUpgradesSingleVideoOptsAt(local, plan, true, time.Now().UTC())
}

func planUpgradesSingleVideoOpts(local library.ItemMetadata, plan WorkDownloadPlan, respectChecked bool) bool {
	return planUpgradesSingleVideoOptsAt(local, plan, respectChecked, time.Now().UTC())
}

func planUpgradesSingleVideoOptsAt(local library.ItemMetadata, plan WorkDownloadPlan, respectChecked bool, now time.Time) bool {
	if !mediaIsValid(local, "video.mp4") || local.DouyinVideo == nil {
		return true
	}
	dv := *local.DouyinVideo
	if strings.EqualFold(dv.Gear, douyinOriginalGear) || strings.Contains(dv.QualityName, douyinOriginalQuality) {
		return originalVideoResolutionNeedsUpgrade(
			dv.Width, dv.Height, dv.QualityName, dv.Gear,
			plan.Width, plan.Height, plan.QualityName, plan.VideoGear,
		)
	}
	if plan.Site == site.Douyin && len(plan.OriginalURLs) > 0 &&
		(!strings.EqualFold(dv.OriginalState, "unavailable") || library.DouyinOriginalShouldRetry(&dv, now)) {
		return true
	}
	requireMargin := false
	if plan.Site == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(local.ItemDir, dv)
		if respectChecked {
			dv = WeiboVideoInfoWithCheckedCeilingAt(dv, now)
		}
		requireMargin = true
	}
	return videoStreamSpecsNeedUpgrade(
		dv.Width, dv.Height, dv.FPS, dv.Bitrate, dv.QualityName, dv.Gear, dv.DynamicRange,
		plan.Width, plan.Height, plan.FPS, plan.Bitrate, plan.QualityName, plan.VideoGear, plan.DynamicRange,
		requireMargin,
	)
}

func notePageVideoNeedsUpgrade(local *library.DouyinVideoInfo, remote PlannedNotePage) bool {
	return notePageVideoNeedsUpgradeAt("", "", local, remote, true, time.Now().UTC())
}

func notePageVideoNeedsUpgradeOpts(siteID site.ID, itemDir string, local *library.DouyinVideoInfo, remote PlannedNotePage, respectChecked bool) bool {
	return notePageVideoNeedsUpgradeAt(siteID, itemDir, local, remote, respectChecked, time.Now().UTC())
}

func notePageVideoNeedsUpgradeAt(siteID site.ID, itemDir string, local *library.DouyinVideoInfo, remote PlannedNotePage, respectChecked bool, now time.Time) bool {
	if local == nil {
		return false
	}
	dv := *local
	remoteW, remoteH := remote.effectiveVideoDims()
	if strings.EqualFold(dv.Gear, douyinOriginalGear) || strings.Contains(dv.QualityName, douyinOriginalQuality) {
		return originalVideoResolutionNeedsUpgrade(
			dv.Width, dv.Height, dv.QualityName, dv.Gear,
			remoteW, remoteH, remote.QualityName, remote.Gear,
		)
	}
	if len(remote.OriginalURLs) > 0 &&
		(!strings.EqualFold(dv.OriginalState, "unavailable") || library.DouyinOriginalShouldRetry(&dv, now)) {
		return true
	}
	requireMargin := false
	if siteID == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(itemDir, dv)
		if respectChecked {
			dv = WeiboVideoInfoWithCheckedCeilingAt(dv, now)
		}
		requireMargin = true
	}
	return videoStreamSpecsNeedUpgrade(
		dv.Width, dv.Height, dv.FPS, dv.Bitrate, dv.QualityName, dv.Gear, dv.DynamicRange,
		remoteW, remoteH, remote.FPS, remote.Bitrate, remote.QualityName, remote.Gear, remote.DynamicRange,
		requireMargin,
	)
}

func weiboVideoSpecDowngrades(
	local library.DouyinVideoInfo,
	remoteW, remoteH, remoteFPS int,
	remoteBitrate int64,
	remoteQuality, remoteGear, remoteDR string,
) bool {
	localPixels := int64(local.Width) * int64(local.Height)
	remotePixels := int64(remoteW) * int64(remoteH)
	if localPixels > 0 && remotePixels > 0 {
		if remotePixels < localPixels {
			return true
		}
		if remotePixels > localPixels {
			return false
		}
	} else {
		localTier := normalizedVideoResolutionTier(local.Width, local.Height, local.QualityName, local.Gear)
		remoteTier := normalizedVideoResolutionTier(remoteW, remoteH, remoteQuality, remoteGear)
		if localTier > 0 && remoteTier > 0 {
			if remoteTier < localTier {
				return true
			}
			if remoteTier > localTier {
				return false
			}
		}
	}
	localDR := VideoDynamicRangeRank(local.DynamicRange, local.Gear, local.QualityName)
	remoteDRRank := VideoDynamicRangeRank(remoteDR, remoteGear, remoteQuality)
	if remoteDRRank > localDR {
		return false
	}
	if remoteDRRank < localDR {
		return true
	}
	if local.FPS > 0 && remoteFPS > 0 {
		if remoteFPS > local.FPS {
			return false
		}
		if remoteFPS < local.FPS {
			return true
		}
	}
	if local.Bitrate > 0 && remoteBitrate > 0 && remoteBitrate*100 < local.Bitrate*95 {
		return true
	}
	return false
}

func singleVideoIsDowngraded(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	if !mediaIsValid(local, "video.mp4") || local.DouyinVideo == nil {
		return false
	}
	local = withDerivedLocalMediaIDs(local)
	dv := *local.DouyinVideo
	// Only enforce stream downgrade when referring to the same underlying video identity.
	lID := library.SingleVideoMediaID(local)
	pID := library.SanitizeMediaToken(plan.MediaID)
	if lID != "" && library.MediaIDsConflict(string(plan.Site), lID, pID, planSingleVideoRemoteURLs(plan)...) {
		return false
	}
	if durationChangedSubstantively(local.Duration, plan.DurationSec) {
		return false
	}
	localPixels := int64(dv.Width) * int64(dv.Height)
	planPixels := int64(plan.Width) * int64(plan.Height)
	isLocalOriginal := strings.EqualFold(dv.Gear, douyinOriginalGear) || strings.Contains(dv.QualityName, douyinOriginalQuality)
	if plan.Site == site.Douyin && isLocalOriginal &&
		len(plan.OriginalURLs) == 0 && !strings.EqualFold(plan.VideoGear, douyinOriginalGear) &&
		!(localPixels > 0 && planPixels > localPixels) {
		return true
	}
	if plan.Site == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(local.ItemDir, dv)
		return weiboVideoSpecDowngrades(dv, plan.Width, plan.Height, plan.FPS, plan.Bitrate, plan.QualityName, plan.VideoGear, plan.DynamicRange)
	}
	if localPixels > 0 && planPixels > 0 && planPixels < localPixels {
		return true
	}
	if plan.Site == site.X && dv.Bitrate > 0 && plan.Bitrate > 0 && plan.Bitrate < dv.Bitrate &&
		(planPixels == 0 || planPixels <= localPixels) {
		return true
	}
	return false
}

func videoPageDowngradesLocalInfo(siteID site.ID, local *library.DouyinVideoInfo, page PlannedNotePage) bool {
	return videoPageDowngradesLocalInfoInDir(siteID, "", local, page)
}

func videoPageDowngradesLocalInfoInDir(siteID site.ID, itemDir string, local *library.DouyinVideoInfo, page PlannedNotePage) bool {
	if local == nil {
		return false
	}
	dv := *local
	pageW, pageH := page.effectiveVideoDims()
	if siteID == site.Weibo {
		dv, _, _ = ProbeWeiboLocalVideoInfo(itemDir, dv)
		return weiboVideoSpecDowngrades(dv, pageW, pageH, page.FPS, page.Bitrate, page.QualityName, page.Gear, page.DynamicRange)
	}
	localPixels := int64(dv.Width) * int64(dv.Height)
	pagePixels := int64(pageW) * int64(pageH)
	isLocalOriginal := strings.EqualFold(dv.Gear, douyinOriginalGear) || strings.Contains(dv.QualityName, douyinOriginalQuality)
	if siteID == site.Douyin && isLocalOriginal &&
		len(page.OriginalURLs) == 0 && !strings.EqualFold(page.Gear, douyinOriginalGear) &&
		!(localPixels > 0 && pagePixels > localPixels) {
		return true
	}
	if localPixels > 0 && pagePixels > 0 && pagePixels < localPixels {
		return true
	}
	if siteID == site.X && dv.Bitrate > 0 && page.Bitrate > 0 && page.Bitrate < dv.Bitrate &&
		(pagePixels == 0 || pagePixels <= localPixels) {
		return true
	}
	return false
}

// checkWorkPlanDegradedVsLocal enforces Invariant #2 before any file download or
// swap starts, even when mode == ConflictResolveUseRemote or ConflictResolveKeepBoth.
func checkWorkPlanDegradedVsLocal(local library.ItemMetadata, plan WorkDownloadPlan) error {
	if !localHasProtectedContent(local) {
		return nil
	}
	if localHasValidMedia(local) && !planHasAnyMediaURLs(plan) {
		return wrapRemoteDegradedMsg("源站当前无可用媒体，已拒绝覆盖本地缓存")
	}
	if plan.Site == site.X && len(plan.Pages) == 0 && isXPlanHLSOnly(plan) && mediaIsValidOrLocallyModified(local, "video.mp4") {
		return wrapRemoteDegradedMsg("源站当前仅剩 HLS 分段流，已保留本地 MP4")
	}
	if len(plan.Pages) == 0 && len(local.NotePages) == 0 && singleVideoIsDowngraded(local, plan) {
		return wrapRemoteDegradedMsg("源站流清晰度低于本地已缓存版本，已保留本地原文件")
	}
	for i, p := range plan.Pages {
		pageIdx := p.Index
		if pageIdx <= 0 {
			pageIdx = i + 1
		}
		lp, matched := findReusableLocalPage(local, plan, p, pageIdx, false)
		if !matched {
			continue
		}
		hasLocalVid := lp.Video != "" && mediaIsValidOrLocallyModified(local, lp.Video)
		hasLocalMotion := lp.Motion != "" && mediaIsValidOrLocallyModified(local, lp.Motion)
		if !hasLocalVid && !hasLocalMotion {
			continue
		}
		if hasLocalVid && plan.Site == site.X && (p.HLSOnly || isXPageHLSOnly(p)) {
			return wrapRemoteDegradedMsg("源站媒体降级为 HLS 分段流，已保留本地 MP4")
		}
		if lp.VideoInfo != nil && !durationChangedSubstantively(lp.Duration, p.DurationSec) &&
			videoPageDowngradesLocalInfoInDir(plan.Site, local.ItemDir, lp.VideoInfo, p) {
			return wrapRemoteDegradedMsg("源站流清晰度低于本地已缓存版本，已保留本地原文件")
		}
	}
	return nil
}

func extractLocalRootText(local library.ItemMetadata) string {
	txt := strings.TrimSpace(library.EffectiveBodyText(local))
	if local.Site == string(site.X) && len(local.Thread) > 0 {
		for _, seg := range local.Thread {
			if seg.ID == local.RawID && strings.TrimSpace(seg.Text) != "" {
				return strings.TrimSpace(seg.Text)
			}
		}
		if strings.TrimSpace(local.Desc) != "" {
			return strings.TrimSpace(local.Desc)
		}
	}
	return txt
}

func extractPlanFocalText(plan WorkDownloadPlan, rawID string) string {
	if plan.Site == site.X && len(plan.Thread) > 0 {
		for _, seg := range plan.Thread {
			if strings.TrimSpace(seg.ID) == strings.TrimSpace(rawID) && strings.TrimSpace(seg.Text) != "" {
				return strings.TrimSpace(seg.Text)
			}
		}
	}
	if desc := strings.TrimSpace(plan.Desc); desc != "" {
		return desc
	}
	if title := strings.TrimSpace(plan.Title); title != "" && !library.IsSyntheticPlaceholderText(string(plan.Site), rawID, title) {
		return title
	}
	return ""
}

func extractPlanFocalShapeForFingerprint(plan WorkDownloadPlan, rawID string, planAssets []string) (remoteKind string, assets []string, pageCount int, singleVidDur int) {
	if plan.Site == site.X && len(plan.Thread) > 0 {
		for _, seg := range plan.Thread {
			if strings.TrimSpace(seg.ID) == strings.TrimSpace(rawID) {
				var focalPages []PlannedNotePage
				for _, idx := range seg.MediaIndexes {
					if idx >= 1 && idx <= len(plan.Pages) {
						focalPages = append(focalPages, plan.Pages[idx-1])
					}
				}
				for _, pg := range focalPages {
					if tok := library.SanitizeMediaToken(pg.MediaID); tok != "" {
						assets = append(assets, tok)
					}
				}
				if len(focalPages) == 1 && strings.EqualFold(focalPages[0].Kind, "video") {
					return "video", assets, 0, focalPages[0].DurationSec
				}
				return "dynamic", assets, len(focalPages), 0
			}
		}
	}
	planIsSingleVideo := len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0 || plan.HLSOnly || strings.EqualFold(plan.Kind, "video"))
	if planIsSingleVideo {
		return "video", planAssets, 0, plan.DurationSec
	}
	return "dynamic", planAssets, len(plan.Pages), 0
}

func classifyWorkPlanVsLocal(local library.ItemMetadata, plan WorkDownloadPlan, itemKey, rawID string, t *Task) (ConflictNotice, bool, error) {
	local = withDerivedLocalMediaIDs(local)
	if err := checkWorkPlanDegradedVsLocal(local, plan); err != nil {
		return ConflictNotice{}, false, err
	}
	if !localHasProtectedContent(local) {
		return ConflictNotice{}, false, nil
	}

	planAssets := buildPlanAssetIDs(plan)
	reasonKind := ""
	diffDesc := ""

	planIsSingleVideo := len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0)
	localIsSingleVideo := len(local.NotePages) == 0 && ((local.DouyinVideo != nil && local.DouyinVideo.File != "") || local.Kind == "video")
	isXArticleUpgrade := isSafeXArticleUpgrade(local, plan)
	_, isPureMediaDeletion := matchWorkPlanPureDeletion(local, plan)

	if local.Kind != "" && plan.Kind != "" && local.Kind != plan.Kind {
		reasonKind = ConflictReasonMedia
		diffDesc = fmt.Sprintf("作品类型变更（%s -> %s）", local.Kind, plan.Kind)
	} else if !isXArticleUpgrade && localIsSingleVideo != planIsSingleVideo && (localHasValidMedia(local) || planHasAnyMediaURLs(plan)) && !isSafeXThreadAppend(local, plan) && !isSafeSupersetMediaEnrichment(local, plan) && !isPureMediaDeletion {
		reasonKind = ConflictReasonMedia
		diffDesc = "媒体形态变更（视频与图文互换）"
	} else if planIsSingleVideo {
		if !isPureMediaDeletion {
			lMediaID := library.SingleVideoMediaID(local)
			pMediaID := library.SanitizeMediaToken(plan.MediaID)
			if pMediaID == "" && len(planAssets) > 0 {
				pMediaID = planAssets[0]
			}
			remURLs := planSingleVideoRemoteURLs(plan)
			if lMediaID != "" && library.MediaIDsConflict(string(plan.Site), lMediaID, pMediaID, remURLs...) {
				reasonKind = ConflictReasonMedia
				diffDesc = "视频源文件已替换"
			} else if durationChangedSubstantively(local.Duration, plan.DurationSec) {
				reasonKind = ConflictReasonMedia
				diffDesc = fmt.Sprintf("视频时长变更（%ds -> %ds）", local.Duration, plan.DurationSec)
			} else if lMediaID == "" && library.IsMediaIDProtectedSite(string(plan.Site)) && mediaIsValidOrLocallyModified(local, "video.mp4") {
				// Missing local media ID guard (#295): never silently replace an existing
				// valid video whose identity cannot be verified; treat upgrade, dimension
				// mismatch, or new edit revision as a conflict so local V1 stays protected.
				if localSingleVideoWouldBeReplacedByPlan(local, plan) ||
					localSingleVideoDimsDifferFromPlan(local, plan) ||
					(plan.EditCount > 0 && local.EditCount == 0) {
					reasonKind = ConflictReasonMedia
					diffDesc = "旧清单缺少媒体标识，无法确认视频是否同源，已保护本地原文件"
				}
			}
		}
	} else if !isXArticleUpgrade && (len(local.NotePages) > 0 || len(plan.Pages) > 0) {
		if len(local.NotePages) != len(plan.Pages) {
			// DEC-102: Pure media addition (Local ⊂ Remote) or pure deletion
			// (Remote ⊂ Local, non-empty) with unchanged identities is not a conflict.
			if !isSafeXThreadAppend(local, plan) && !isSafeSupersetMediaEnrichment(local, plan) && !isPureMediaDeletion {
				reasonKind = ConflictReasonMedia
				diffDesc = fmt.Sprintf("媒体数量变更（%d 项 -> %d 项）", len(local.NotePages), len(plan.Pages))
			}
		} else {
			if len(local.AssetIDs) > 0 && len(planAssets) > 0 && !planAssetsMatchLocalAssets(plan.Site, local, plan, planAssets) {
				reasonKind = ConflictReasonMedia
				diffDesc = "媒体条目列表已替换或重排"
			}
			for i := 0; reasonKind == "" && i < len(plan.Pages); i++ {
				lp := local.NotePages[i]
				pp := plan.Pages[i]
				lID := library.NotePageMediaID(local, i)
				pID := library.SanitizeMediaToken(pp.MediaID)
				remURLs := planPageRemoteURLs(pp)
				if lID != "" && library.MediaIDsConflict(string(plan.Site), lID, pID, remURLs...) {
					reasonKind = ConflictReasonMedia
					diffDesc = fmt.Sprintf("第 %d 项媒体已替换", i+1)
					break
				}
				lKind := normalizeComparablePageKind(plan.Site, lp.Kind, lp.GIF)
				pKind := normalizeComparablePageKind(plan.Site, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
				// Upgrading a still image to a LivePhoto motion pair on the same MediaID is safe enrichment.
				if lKind != pKind && !(lKind == "image" && pKind == "motion" && (lID == "" || pID == "" || library.MediaIDsMatch(string(plan.Site), lID, pID, remURLs...))) && lKind != "unknown" {
					reasonKind = ConflictReasonMedia
					diffDesc = fmt.Sprintf("第 %d 项媒体类型变更", i+1)
					break
				}
				if (lID == "" || pID == "") && lKind == "video" && durationChangedSubstantively(lp.Duration, pp.DurationSec) {
					reasonKind = ConflictReasonMedia
					diffDesc = fmt.Sprintf("第 %d 项视频时长变更", i+1)
					break
				}
				if lID == "" && library.IsMediaIDProtectedSite(string(plan.Site)) && localPageHasValidNonPlaceholderMedia(local, lp, plan.Site, pp) {
					// Missing local media ID guard (#295): never silently replace an existing
					// valid local media slot whose identity cannot be verified.
					if planPageWouldReplaceUnverifiedLocalPage(local, lp, plan.Site, pp) ||
						localPageDimsDifferFromPlan(local, lp, plan.Site, pp) ||
						(plan.EditCount > 0 && local.EditCount == 0) {
						reasonKind = ConflictReasonMedia
						diffDesc = fmt.Sprintf("第 %d 项旧缓存缺少媒体标识，无法确认是否同源，已保护本地原文件", i+1)
						break
					}
				}
			}
		}
	}

	if reasonKind == "" && plan.Site == site.Douyin && local.Music != nil && plan.Music != nil {
		if local.Music.ID != "" && plan.Music.ID != "" && local.Music.ID != plan.Music.ID {
			reasonKind = ConflictReasonMedia
			diffDesc = "图集配乐已更换"
		}
	}

	// Check X Thread edits/deletions vs pure append or ThreadAncestors prepend (DEC-096).
	if reasonKind == "" && plan.Site == site.X && len(local.Thread) > 0 && len(plan.Thread) > 0 {
		if len(plan.Thread) < len(local.Thread) {
			reasonKind = ConflictReasonText
			diffDesc = "作者自回复串帖已删减"
		} else if _, textErr, ok := findXThreadSubsequenceStart(local.Thread, plan.Thread); !ok {
			reasonKind = ConflictReasonText
			if textErr {
				diffDesc = "作者自回复串帖正文已编辑"
			} else {
				diffDesc = "作者自回复串帖结构已变更"
			}
		}
	}

	// Substantive text edit check (respecting Weibo LongText expansion, X Article upgrade & monotonic truncation guard).
	// Basic site.DownloadPlan callers leave Desc empty and only supply a display Title; compare body text
	// only when plan.Desc is present or remote edit metadata advanced.
	if reasonKind == "" && !isXArticleUpgrade {
		editAdvanced := (plan.EditCount > 0 && plan.EditCount > local.EditCount) ||
			(plan.EditTs > 0 && local.EditTs > 0 && plan.EditTs > local.EditTs)
		if strings.TrimSpace(plan.Desc) != "" || editAdvanced {
			localTxt := normalizeCompareText(extractLocalRootText(local))
			remoteTxt := normalizeCompareText(extractPlanFocalText(plan, rawID))
			if localTxt != "" && remoteTxt != "" && localTxt != remoteTxt {
				isLongTextExpansion := !editAdvanced && (looksLikeTruncatedPrefix(localTxt, remoteTxt) || looksLikeTruncatedPrefix(remoteTxt, localTxt))
				if !isLongTextExpansion {
					reasonKind = ConflictReasonText
					diffDesc = "正文内容已编辑"
				}
			} else if editAdvanced && localTxt != remoteTxt {
				reasonKind = ConflictReasonText
				diffDesc = "源站记录了新的编辑版本"
			}
		}
	}

	if reasonKind == "" {
		return ConflictNotice{}, false, nil
	}

	localMediaDesc := describeLocalWorkSummary(local)
	remoteMediaDesc := describeRemotePlanSummary(plan, diffDesc)
	fpKind, fpAssets, fpPages, fpVidDur := extractPlanFocalShapeForFingerprint(plan, rawID, planAssets)
	fp := WorkConflictFingerprint(
		string(plan.Site),
		fpKind,
		rawID,
		fpAssets,
		plan.EditCount,
		fpPages,
		fpVidDur,
		extractPlanFocalText(plan, rawID),
	)

	return ConflictNotice{
		ItemKey:           itemKey,
		Site:              string(plan.Site),
		Kind:              plan.Kind,
		TargetID:          rawID,
		AuthorUID:         plan.AuthorUID,
		AuthorName:        firstNonEmptyStr(plan.AuthorName, local.Author.Name),
		Title:             firstNonEmptyStr(plan.Title, plan.Desc, local.Title, rawID),
		Origin:            conflictOriginFromTask(t),
		ReasonKind:        reasonKind,
		LocalSummary:      localMediaDesc,
		RemoteSummary:     remoteMediaDesc,
		RemoteFingerprint: fp,
		Via:               local.Via,
	}, true, nil
}

// isSafeSupersetMediaEnrichment reports whether plan non-destructively adds
// media while preserving every existing local media item in order without
// replacement or deletion (DEC-102: applies at any CacheStandardVersion).
func isSafeSupersetMediaEnrichment(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	local = withDerivedLocalMediaIDs(local)
	planIsSingleVideo := len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0)
	localIsSingleVideo := len(local.NotePages) == 0 && ((local.DouyinVideo != nil && local.DouyinVideo.File != "") || local.Kind == "video")

	// Case 1: local had zero media pages and no single video (or an X Article
	// whose only local files were article images with 0 NotePages); plan now extracts media.
	if !localIsSingleVideo && len(local.NotePages) == 0 &&
		(!localHasValidMedia(local) || (plan.Site == site.X && local.Article != nil && plan.Article != nil)) {
		return len(plan.Pages) > 0 || planIsSingleVideo
	}

	// Case 2: local had a single video; plan now expands to multi-page media containing that exact video.
	if localIsSingleVideo && len(plan.Pages) > 1 {
		for _, pp := range plan.Pages {
			if localSingleVideoMatchesPlanPage(local, plan.Site, pp) {
				return true
			}
		}
		return false
	}

	// Case 3: local had N note pages; plan has M > N pages containing all N local pages in order.
	if len(local.NotePages) == 0 || len(plan.Pages) <= len(local.NotePages) {
		return false
	}
	pIdx := 0
	for i, lp := range local.NotePages {
		matched := false
		for pIdx < len(plan.Pages) {
			pp := plan.Pages[pIdx]
			pIdx++
			if localPageMatchesPlanPage(local, i, lp, plan.Site, pp) {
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

func localPageMatchesPlanSingleVideo(local library.ItemMetadata, localIdx int, lp library.NotePageRecord, plan WorkDownloadPlan) bool {
	lKind := normalizeComparablePageKind(plan.Site, lp.Kind, lp.GIF)
	if lKind != "video" {
		return false
	}
	lID := library.NotePageMediaID(local, localIdx)
	pID := library.SanitizeMediaToken(plan.MediaID)
	remURLs := planSingleVideoRemoteURLs(plan)
	if lID != "" {
		return library.MediaIDsMatch(string(plan.Site), lID, pID, remURLs...)
	}
	if library.IsMediaIDProtectedSite(string(plan.Site)) && pID != "" {
		return false
	}
	if lp.Duration > 0 && plan.DurationSec > 0 {
		return !durationChangedSubstantively(lp.Duration, plan.DurationSec)
	}
	return false
}

// matchWorkPlanPureDeletion reports whether plan's non-empty media is a strict
// ordered subset of local.NotePages (DEC-102: author deleted some media items
// while leaving all remaining items unchanged). Returns the matched local page
// index in local.NotePages for each remote item.
func matchWorkPlanPureDeletion(local library.ItemMetadata, plan WorkDownloadPlan) ([]int, bool) {
	local = withDerivedLocalMediaIDs(local)
	if len(local.NotePages) == 0 {
		return nil, false
	}
	// Case A: multi-page NotePages reduced to fewer (non-empty) NotePages.
	if len(plan.Pages) > 0 && len(plan.Pages) < len(local.NotePages) {
		matched := make([]int, len(plan.Pages))
		lIdx := 0
		for i, pp := range plan.Pages {
			found := false
			for lIdx < len(local.NotePages) {
				cur := lIdx
				lIdx++
				if localPageMatchesPlanPage(local, cur, local.NotePages[cur], plan.Site, pp) {
					matched[i] = cur
					found = true
					break
				}
			}
			if !found {
				return nil, false
			}
		}
		return matched, true
	}
	// Case B: mixed NotePages reduced to a single video that matches one existing local video page.
	if len(local.NotePages) > 1 && len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0) {
		for lIdx, lp := range local.NotePages {
			if localPageMatchesPlanSingleVideo(local, lIdx, lp, plan) {
				return []int{lIdx}, true
			}
		}
	}
	return nil, false
}

func promoteSingleVideoPlanToSinglePage(plan WorkDownloadPlan) WorkDownloadPlan {
	cp := plan
	cp.Pages = []PlannedNotePage{{
		Index:        1,
		Kind:         "video",
		MediaID:      plan.MediaID,
		FromOrigin:   plan.VideoFromOrigin,
		ImageURLs:    append([]string(nil), plan.CoverURLs...),
		VideoURLs:    append([]string(nil), plan.VideoURLs...),
		OriginalURLs: append([]string(nil), plan.OriginalURLs...),
		Width:        plan.Width,
		Height:       plan.Height,
		DurationSec:  plan.DurationSec,
		FPS:          plan.FPS,
		Bitrate:      plan.Bitrate,
		Codec:        plan.Codec,
		Gear:         plan.VideoGear,
		QualityName:  plan.QualityName,
		DynamicRange: plan.DynamicRange,
		HLSOnly:      plan.HLSOnly,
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

func localSingleVideoMatchesPlanPage(local library.ItemMetadata, siteID site.ID, pp PlannedNotePage) bool {
	pKind := normalizeComparablePageKind(siteID, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
	if pKind != "video" {
		return false
	}
	lID := library.SingleVideoMediaID(local)
	pID := library.SanitizeMediaToken(pp.MediaID)
	remURLs := planPageRemoteURLs(pp)
	if lID != "" {
		return library.MediaIDsMatch(string(siteID), lID, pID, remURLs...)
	}
	if library.IsMediaIDProtectedSite(string(siteID)) && pID != "" {
		return false
	}
	if local.Duration > 0 && pp.DurationSec > 0 {
		return !durationChangedSubstantively(local.Duration, pp.DurationSec)
	}
	return false
}

func localPageSourceKey(local library.ItemMetadata, lp library.NotePageRecord) string {
	paths := []string{lp.Image, lp.Video, lp.Cover}
	for _, want := range paths {
		if strings.TrimSpace(want) == "" {
			continue
		}
		for _, mf := range local.Media {
			if mf.Path == want && strings.TrimSpace(mf.Source) != "" {
				return bilibiliSourceKey(mf.Source)
			}
		}
	}
	return ""
}

func localPageMatchesPlanPage(local library.ItemMetadata, localIdx int, lp library.NotePageRecord, siteID site.ID, pp PlannedNotePage) bool {
	lKind := normalizeComparablePageKind(siteID, lp.Kind, lp.GIF)
	pKind := normalizeComparablePageKind(siteID, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
	if lKind != pKind && !(lKind == "image" && pKind == "motion") && lKind != "unknown" {
		return false
	}
	lID := library.NotePageMediaID(local, localIdx)
	pID := library.SanitizeMediaToken(pp.MediaID)
	remURLs := planPageRemoteURLs(pp)
	if lID != "" {
		return library.MediaIDsMatch(string(siteID), lID, pID, remURLs...)
	}
	if lSrc := localPageSourceKey(local, lp); lSrc != "" {
		for _, u := range pp.ImageURLs {
			if rSrc := bilibiliSourceKey(u); rSrc != "" && rSrc == lSrc {
				return true
			}
		}
		for _, u := range pp.VideoURLs {
			if rSrc := bilibiliSourceKey(u); rSrc != "" && rSrc == lSrc {
				return true
			}
		}
	}
	if library.IsMediaIDProtectedSite(string(siteID)) && pID != "" {
		return false
	}
	if lKind == "video" && lp.Duration > 0 && pp.DurationSec > 0 {
		return !durationChangedSubstantively(lp.Duration, pp.DurationSec)
	}
	return false
}

// isSafeXArticleUpgrade reports whether plan non-destructively upgrades an older
// X article post (direct, retweeted, or quoted) cached only as a degraded
// CardKindArticle / URL stub into a full offline ItemArticle (DEC-093 / DEC-096).
func isSafeXArticleUpgrade(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	if plan.Site != site.X || local.Article != nil || plan.Article == nil {
		return false
	}
	if local.Card != nil && strings.EqualFold(strings.TrimSpace(local.Card.Kind), "article") {
		return true
	}
	belowStd := local.CacheStandardVersion < library.XCacheStandardVersion
	if originHasArticleUpgradeSignal(local.Origin, belowStd, 0) {
		return true
	}
	if belowStd && (strings.EqualFold(strings.TrimSpace(local.DynamicType), "forward") ||
		strings.EqualFold(strings.TrimSpace(local.DynamicType), "DYNAMIC_TYPE_FORWARD")) {
		return true
	}
	return isDegradedXArticleStubText(extractLocalRootText(local))
}

func originHasArticleUpgradeSignal(orig *library.ItemOrigin, belowStd bool, depth int) bool {
	if orig == nil || depth > 4 {
		return false
	}
	if orig.Card != nil && strings.EqualFold(strings.TrimSpace(orig.Card.Kind), "article") {
		return true
	}
	if belowStd && (strings.TrimSpace(orig.ID) != "" || isDegradedXArticleStubText(orig.Text)) {
		return true
	}
	return originHasArticleUpgradeSignal(orig.Origin, belowStd, depth+1)
}

func isDegradedXArticleStubText(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return true
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return true
	}
	for _, f := range fields {
		lower := strings.ToLower(f)
		if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
			return false
		}
	}
	return true
}

// findXThreadSubsequenceStart finds the contiguous slice in planThread that
// matches localThread (supporting both trailing self-replies and prepended
// ThreadAncestors, DEC-096).
func findXThreadSubsequenceStart(localThread []library.ItemThreadPart, planThread []PlannedThreadPart) (startIdx int, textMismatch bool, ok bool) {
	if len(localThread) == 0 || len(planThread) < len(localThread) {
		return -1, false, false
	}
	firstID := strings.TrimSpace(localThread[0].ID)
	maxStart := len(planThread) - len(localThread)
	tryAt := func(offset int) (bool, bool) {
		for i := range localThread {
			lID := strings.TrimSpace(localThread[i].ID)
			pID := strings.TrimSpace(planThread[offset+i].ID)
			if lID != "" && pID != "" && lID != pID {
				return false, false
			}
			lt := normalizeCompareText(localThread[i].Text)
			pt := normalizeCompareText(planThread[offset+i].Text)
			if lt != "" && pt != "" && lt != pt && !looksLikeTruncatedPrefix(lt, pt) && !looksLikeTruncatedPrefix(pt, lt) {
				return false, true
			}
		}
		return true, false
	}
	if firstID != "" {
		for offset := 0; offset <= maxStart; offset++ {
			if strings.TrimSpace(planThread[offset].ID) == firstID {
				matched, txtErr := tryAt(offset)
				return offset, txtErr, matched
			}
		}
		return -1, false, false
	}
	matched, txtErr := tryAt(0)
	if matched {
		return 0, false, true
	}
	return -1, txtErr, false
}

func isSafeXThreadAppend(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	local = withDerivedLocalMediaIDs(local)
	if plan.Site != site.X || len(plan.Thread) <= len(local.Thread) {
		return false
	}
	startIdx := 0
	if len(local.Thread) > 0 {
		idx, _, ok := findXThreadSubsequenceStart(local.Thread, plan.Thread)
		if !ok {
			return false
		}
		startIdx = idx
	}

	// Case 1: Single-video focal tweet expanding into a multi-page self-reply thread (DEC-096).
	localIsSingleVideo := len(local.NotePages) == 0 && local.DouyinVideo != nil && local.DouyinVideo.File != ""
	if localIsSingleVideo {
		if len(plan.Pages) < 2 {
			return false
		}
		lMediaID := library.SanitizeMediaToken(local.DouyinVideo.MediaID)
		if lMediaID == "" && len(local.AssetIDs) > 0 {
			lMediaID = library.SanitizeMediaToken(local.AssetIDs[0])
		}
		var candIndexes []int
		if len(local.Thread) > 0 {
			for i := 0; i < len(local.Thread); i++ {
				candIndexes = append(candIndexes, plan.Thread[startIdx+i].MediaIndexes...)
			}
		} else {
			for _, seg := range plan.Thread {
				if strings.TrimSpace(seg.ID) != "" && strings.TrimSpace(seg.ID) == strings.TrimSpace(local.RawID) {
					candIndexes = append(candIndexes, seg.MediaIndexes...)
					break
				}
			}
		}
		if len(candIndexes) == 0 {
			for i := range plan.Pages {
				candIndexes = append(candIndexes, i+1)
			}
		}
		for _, oneBased := range candIndexes {
			if oneBased < 1 || oneBased > len(plan.Pages) {
				continue
			}
			pp := plan.Pages[oneBased-1]
			pKind := normalizeComparablePageKind(site.X, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
			if pKind != "video" && pKind != "video_gif" {
				continue
			}
			pID := library.SanitizeMediaToken(pp.MediaID)
			remURLs := planPageRemoteURLs(pp)
			if lMediaID != "" {
				if library.MediaIDsMatch(string(site.X), lMediaID, pID, remURLs...) {
					return true
				}
				continue
			}
			if pID != "" {
				continue
			}
			if !durationChangedSubstantively(local.Duration, pp.DurationSec) {
				return true
			}
		}
		return false
	}

	if len(plan.Pages) <= len(local.NotePages) {
		return false
	}

	// Case 2: Multi-page or text-only focal tweet gaining thread replies and/or prepended ThreadAncestors.
	// Align local.NotePages to plan.Pages via MediaIndexes when ThreadAncestors shifted indices.
	var alignedPlanPages []PlannedNotePage
	if len(local.NotePages) > 0 {
		var mappedIdx []int
		if len(local.Thread) > 0 {
			for i := 0; i < len(local.Thread); i++ {
				mappedIdx = append(mappedIdx, plan.Thread[startIdx+i].MediaIndexes...)
			}
		} else if rawID := strings.TrimSpace(local.RawID); rawID != "" {
			for _, seg := range plan.Thread {
				if strings.TrimSpace(seg.ID) == rawID {
					mappedIdx = append(mappedIdx, seg.MediaIndexes...)
					break
				}
			}
		}
		if len(mappedIdx) == len(local.NotePages) {
			valid := true
			for _, oneBased := range mappedIdx {
				if oneBased < 1 || oneBased > len(plan.Pages) {
					valid = false
					break
				}
				alignedPlanPages = append(alignedPlanPages, plan.Pages[oneBased-1])
			}
			if !valid {
				alignedPlanPages = nil
			}
		}
		if len(alignedPlanPages) != len(local.NotePages) {
			alignedPlanPages = plan.Pages[:len(local.NotePages)]
		}
	}

	for i := range local.NotePages {
		lp := local.NotePages[i]
		pp := alignedPlanPages[i]
		lID := library.NotePageMediaID(local, i)
		pID := library.SanitizeMediaToken(pp.MediaID)
		remURLs := planPageRemoteURLs(pp)
		if lID != "" && library.MediaIDsConflict(string(site.X), lID, pID, remURLs...) {
			return false
		}
		lKind := normalizeComparablePageKind(site.X, lp.Kind, lp.GIF)
		pKind := normalizeComparablePageKind(site.X, pp.Kind, strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif"))
		if lKind != pKind && !(lKind == "image" && pKind == "motion" && (lID == "" || pID == "" || library.MediaIDsMatch(string(site.X), lID, pID, remURLs...))) && lKind != "unknown" {
			return false
		}
	}
	return true
}

func describeLocalWorkSummary(local library.ItemMetadata) string {
	if len(local.NotePages) > 0 {
		return fmt.Sprintf("已缓存 %d 项媒体（%s）", len(local.NotePages), firstNonEmptyStr(local.Title, local.Text, local.RawID))
	}
	if local.DouyinVideo != nil && local.DouyinVideo.File != "" {
		q := firstNonEmptyStr(local.DouyinVideo.QualityName, local.DouyinVideo.Gear, "视频")
		return fmt.Sprintf("已缓存视频 %s（%ds）", q, local.Duration)
	}
	return fmt.Sprintf("已缓存正文（%s）", firstNonEmptyStr(local.Title, local.Text, local.RawID))
}

func describeRemotePlanSummary(plan WorkDownloadPlan, diffDesc string) string {
	if len(plan.Pages) > 0 {
		return fmt.Sprintf("源站当前 %d 项媒体（%s）", len(plan.Pages), diffDesc)
	}
	if len(plan.VideoURLs) > 0 || len(plan.OriginalURLs) > 0 {
		q := firstNonEmptyStr(plan.QualityName, plan.VideoGear, "视频")
		return fmt.Sprintf("源站当前视频 %s（%s）", q, diffDesc)
	}
	return fmt.Sprintf("源站当前正文（%s）", diffDesc)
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

func pageKindMatchesForReuse(siteID site.ID, lp library.NotePageRecord, page PlannedNotePage) bool {
	lKind := normalizeComparablePageKind(siteID, lp.Kind, lp.GIF)
	pKind := normalizeComparablePageKind(siteID, page.Kind, strings.EqualFold(page.Kind, "gif") || strings.EqualFold(page.Kind, "animated_gif"))
	return lKind == pKind || (lKind == "image" && pKind == "motion") || lKind == "unknown"
}

func buildPlanPageSourceKeySet(page PlannedNotePage) map[string]bool {
	var keys map[string]bool
	add := func(raw string) {
		if k := bilibiliSourceKey(raw); k != "" {
			if keys == nil {
				keys = make(map[string]bool)
			}
			keys[k] = true
		}
	}
	for _, u := range page.ImageURLs {
		add(u)
	}
	for _, u := range page.VideoURLs {
		add(u)
	}
	return keys
}

// findReusableLocalPage looks up an unchanged verified page from localMeta whose
// MediaID, AssetIDs entry, stored Source URL, or single-video DouyinVideo record
// matches page (falling back to index matching only when page count did not
// expand/shift and no identity conflicts exist) so verified local files can be
// copied into stageDir without data loss or cross-slot misassignment.
func findReusableLocalPage(localMeta library.ItemMetadata, plan WorkDownloadPlan, page PlannedNotePage, pageIdx int, isConflictReplace bool) (library.NotePageRecord, bool) {
	localMeta = withDerivedLocalMediaIDs(localMeta)
	pID := library.SanitizeMediaToken(page.MediaID)
	remURLs := planPageRemoteURLs(page)
	// 1. Site-aware MediaID match on NotePages (including offline-derived X/Weibo/Douyin tokens).
	if pID != "" || len(remURLs) > 0 {
		for i, lp := range localMeta.NotePages {
			lID := library.NotePageMediaID(localMeta, i)
			if lID != "" && library.MediaIDsMatch(string(plan.Site), lID, pID, remURLs...) {
				if library.SanitizeMediaToken(lp.MediaID) != "" || pageKindMatchesForReuse(plan.Site, lp, page) {
					return lp, true
				}
			}
		}
	}

	// 2. Exact sanitized Source URL match (for legacy lp.MediaID == "" or shifted superset pages).
	planURLKeys := buildPlanPageSourceKeySet(page)
	if len(planURLKeys) > 0 {
		for i, lp := range localMeta.NotePages {
			lID := library.NotePageMediaID(localMeta, i)
			if lID != "" && library.MediaIDsConflict(string(plan.Site), lID, pID, remURLs...) {
				continue
			}
			if !pageKindMatchesForReuse(plan.Site, lp, page) {
				continue
			}
			if lSrc := localPageSourceKey(localMeta, lp); lSrc != "" && planURLKeys[lSrc] {
				return lp, true
			}
		}
	}

	// 2.5. Unique duration match for legacy video pages lacking MediaID/AssetID/Source on expanded plans.
	if normalizeComparablePageKind(plan.Site, page.Kind, strings.EqualFold(page.Kind, "gif") || strings.EqualFold(page.Kind, "animated_gif")) == "video" && page.DurationSec > 0 &&
		!(library.IsMediaIDProtectedSite(string(plan.Site)) && pID != "") {
		var durMatch library.NotePageRecord
		durMatches := 0
		for i, lp := range localMeta.NotePages {
			if library.NotePageMediaID(localMeta, i) != "" || lp.Duration <= 0 || !pageKindMatchesForReuse(plan.Site, lp, page) {
				continue
			}
			if len(planURLKeys) > 0 {
				if lSrc := localPageSourceKey(localMeta, lp); lSrc != "" && !planURLKeys[lSrc] {
					continue
				}
			}
			if !durationChangedSubstantively(lp.Duration, page.DurationSec) {
				durMatch = lp
				durMatches++
			}
		}
		if durMatches == 1 {
			return durMatch, true
		}
	}

	// 3. Single-video -> multi-page superset expansion: synthesize reusable video page from localMeta.DouyinVideo.
	if len(localMeta.NotePages) == 0 && localMeta.DouyinVideo != nil && localMeta.DouyinVideo.File != "" &&
		mediaIsValid(localMeta, localMeta.DouyinVideo.File) &&
		localSingleVideoMatchesPlanPage(localMeta, plan.Site, page) {
		dvCopy := *localMeta.DouyinVideo
		localCover := ""
		for _, mf := range localMeta.Media {
			if mf.Role == "cover" && mediaIsValid(localMeta, mf.Path) {
				localCover = mf.Path
				break
			}
		}
		return library.NotePageRecord{
			Index:     pageIdx,
			Kind:      "video",
			MediaID:   firstNonEmptyStr(library.SanitizeMediaToken(dvCopy.MediaID), pID),
			Cover:     localCover,
			Video:     dvCopy.File,
			Width:     dvCopy.Width,
			Height:    dvCopy.Height,
			Duration:  localMeta.Duration,
			VideoInfo: &dvCopy,
		}, true
	}

	// 4. Legacy index fallback (lp.MediaID == "") ONLY when page count did not shift
	// and neither AssetIDs nor Source URL contradicts page identity.
	if !isConflictReplace && len(localMeta.NotePages) == len(plan.Pages) {
		for i, lp := range localMeta.NotePages {
			if lp.Index != pageIdx || library.NotePageMediaID(localMeta, i) != "" {
				continue
			}
			if len(planURLKeys) > 0 {
				if lSrc := localPageSourceKey(localMeta, lp); lSrc != "" && !planURLKeys[lSrc] {
					continue
				}
			}
			if !pageKindMatchesForReuse(plan.Site, lp, page) {
				continue
			}
			return lp, true
		}
	}
	return library.NotePageRecord{}, false
}

func copyLocalMediaToStageAs(localMeta library.ItemMetadata, srcRel, dstStem, role, stageDir string) (*library.MediaFile, error) {
	return copyLocalMediaToStageInternal(localMeta, srcRel, dstStem, role, stageDir, false)
}

// copyLocalMediaToStageAllowModified copies either an exact-match local file or
// a hash-mismatched file that probes as valid decodable non-placeholder media
// into stageDir. When copying a hash-mismatched file, it records the real
// on-disk Bytes/SHA256/dimensions and marks LocallyModified + PreservedFromV1.
func copyLocalMediaToStageAllowModified(localMeta library.ItemMetadata, srcRel, dstStem, role, stageDir string) (*library.MediaFile, error) {
	return copyLocalMediaToStageInternal(localMeta, srcRel, dstStem, role, stageDir, true)
}

func copyLocalMediaToStageInternal(localMeta library.ItemMetadata, srcRel, dstStem, role, stageDir string, allowModified bool) (*library.MediaFile, error) {
	if srcRel == "" {
		return nil, fmt.Errorf("local media %q not valid", srcRel)
	}
	var srcMF library.MediaFile
	found := false
	for _, mf := range localMeta.Media {
		if mf.Path == srcRel {
			srcMF = mf
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("local media %q not in manifest", srcRel)
	}
	full, actualSize, status := library.InspectMediaFile(localMeta.ItemDir, srcMF, true)
	wantSHA := srcMF.SHA256
	modified := false
	var probe LocalMediaProbe
	switch status {
	case library.MediaFileExactMatch:
		// Exact manifest-verified copy: callers that must refetch suspected
		// placeholders already check LooksLikeExpiredPlaceholderImageFileForSite
		// before reusing, whereas preserveValidPreviousImagesForStage (#293)
		// intentionally stages unreplaced local files when refetch fails.
	case library.MediaFileContentMismatch:
		if !allowModified {
			return nil, fmt.Errorf("local media %q not valid", srcRel)
		}
		mf := library.ManifestFile{Path: srcMF.Path, Role: firstNonEmptyStr(role, srcMF.Role), Bytes: srcMF.Bytes, SHA256: srcMF.SHA256}
		p, ok := ProbeOnDiskMedia(context.Background(), localMeta, mf, full, actualSize, "")
		if !ok {
			return nil, fmt.Errorf("local media %q failed decode probe", srcRel)
		}
		probe = p
		wantSHA = p.SHA256
		modified = true
	default:
		return nil, fmt.Errorf("local media %q not valid", srcRel)
	}
	ext := filepath.Ext(srcRel)
	if ext == "" {
		ext = ".jpg"
	}
	dstRel := dstStem
	if filepath.Ext(dstStem) == "" {
		dstRel = dstStem + ext
	}
	n, sha, err := copyVerifiedFileToStageFromDstRel(localMeta.ItemDir, srcRel, wantSHA, stageDir, dstRel)
	if err != nil {
		return nil, err
	}
	out := srcMF
	if role != "" {
		out.Role = role
	}
	out.Path = dstRel
	out.Bytes = n
	out.SHA256 = sha
	if modified {
		out.LocallyModified = true
		out.PreservedFromV1 = true
		if probe.Width > 0 {
			out.Width = probe.Width
		}
		if probe.Height > 0 {
			out.Height = probe.Height
		}
		if d := int(math.Round(probe.DurationSec)); d > 0 {
			out.Duration = d
		}
	}
	if localMeta.Site == string(site.Douyin) || localMeta.Site == string(site.Weibo) {
		switch out.Role {
		case "image", "cover", "image_nowm", "edit_image":
			if srcFull, rErr := library.ResolveItemPath(localMeta.ItemDir, srcRel); rErr == nil {
				if dw, dh, ok := DecodeImageDimensions(srcFull); ok {
					out.Width = dw
					out.Height = dh
				}
			}
		}
	}
	return &out, nil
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
	if isValidLocalOriginSnapshot(prev) && (candidate == nil || candidate.Unavailable) {
		sameOrigin := candidate == nil || candidate.ID == "" || prev.ID == "" || candidate.ID == prev.ID
		if !isConflictReplace || (candidate != nil && candidate.Unavailable && sameOrigin) {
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

// preserveValidLocalOrigin ensures a valid local Origin (and its fromOrigin media)
// is never overwritten by Origin.Unavailable == true or nil during safe upgrades.
func preserveValidLocalOrigin(candidate *library.ItemOrigin, previous library.ItemMetadata, isConflictReplace bool) (*library.ItemOrigin, bool) {
	return preserveValidOriginSnapshot(candidate, previous.Origin, isConflictReplace, false, 0)
}

func withDerivedLocalMediaIDs(local library.ItemMetadata) library.ItemMetadata {
	if !library.IsMediaIDProtectedSite(local.Site) {
		return local
	}
	cp := local
	if len(local.AssetIDs) > 0 {
		cp.AssetIDs = append([]string(nil), local.AssetIDs...)
	}
	if local.DouyinVideo != nil {
		dv := *local.DouyinVideo
		cp.DouyinVideo = &dv
	}
	if len(local.NotePages) > 0 {
		cp.NotePages = make([]library.NotePageRecord, len(local.NotePages))
		for i, np := range local.NotePages {
			if np.VideoInfo != nil {
				vi := *np.VideoInfo
				np.VideoInfo = &vi
			}
			cp.NotePages[i] = np
		}
	}
	_, _ = library.DeriveMissingMediaIDsFromDiskIfMissing(&cp)
	return cp
}

func planSingleVideoRemoteURLs(plan WorkDownloadPlan) []string {
	total := len(plan.VideoURLs) + len(plan.OriginalURLs) + len(plan.CoverURLs)
	if total == 0 {
		return nil
	}
	out := make([]string, 0, total)
	out = append(out, plan.VideoURLs...)
	out = append(out, plan.OriginalURLs...)
	out = append(out, plan.CoverURLs...)
	return out
}

func planPageRemoteURLs(pp PlannedNotePage) []string {
	total := len(pp.ImageURLs) + len(pp.VideoURLs) + len(pp.OriginalURLs)
	if total == 0 {
		return nil
	}
	out := make([]string, 0, total)
	out = append(out, pp.ImageURLs...)
	out = append(out, pp.VideoURLs...)
	out = append(out, pp.OriginalURLs...)
	return out
}

func planAssetsMatchLocalAssets(siteID site.ID, local library.ItemMetadata, plan WorkDownloadPlan, planAssets []string) bool {
	comparePlanAssets := planAssets
	if local.Article != nil && plan.Article != nil &&
		len(local.NotePages) > 0 && len(local.NotePages) == len(plan.Pages) &&
		len(local.AssetIDs) == len(local.NotePages) && len(planAssets) > len(plan.Pages) {
		comparePlanAssets = planAssets[:len(plan.Pages)]
	}
	if len(local.AssetIDs) != len(comparePlanAssets) {
		return false
	}
	for i := range local.AssetIDs {
		var remURLs []string
		if i < len(plan.Pages) {
			remURLs = planPageRemoteURLs(plan.Pages[i])
		} else if len(plan.Pages) == 0 && i == 0 {
			remURLs = planSingleVideoRemoteURLs(plan)
		}
		if !library.MediaIDsMatch(string(siteID), local.AssetIDs[i], comparePlanAssets[i], remURLs...) {
			return false
		}
	}
	return true
}

func localSingleVideoWouldBeReplacedByPlan(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	if !mediaIsValidOrLocallyModified(local, "video.mp4") {
		return false
	}
	if planUpgradesSingleVideo(local, plan) {
		return true
	}
	if plan.Site == site.X && xSingleVideoNeedsUpgrade(local, plan) {
		return true
	}
	return false
}

func localSingleVideoDimsDifferFromPlan(local library.ItemMetadata, plan WorkDownloadPlan) bool {
	if local.DouyinVideo == nil || !mediaIsValidOrLocallyModified(local, "video.mp4") {
		return false
	}
	if plan.Width <= 0 || plan.Height <= 0 {
		return false
	}
	lw, lh := local.DouyinVideo.Width, local.DouyinVideo.Height
	if lw <= 0 || lh <= 0 {
		if mf, ok := findMediaFileByPath(local.Media, "video.mp4"); ok {
			lw = firstPositiveInt(lw, mf.Width)
			lh = firstPositiveInt(lh, mf.Height)
		}
	}
	if lw <= 0 || lh <= 0 {
		return false
	}
	return lw != plan.Width || lh != plan.Height
}

func localPageHasValidNonPlaceholderMedia(local library.ItemMetadata, lp library.NotePageRecord, siteID site.ID, pp PlannedNotePage) bool {
	if lp.Video != "" && mediaIsValidOrLocallyModified(local, lp.Video) {
		return true
	}
	if lp.Motion != "" && mediaIsValidOrLocallyModified(local, lp.Motion) {
		return true
	}
	if lp.Image != "" && mediaIsValidOrLocallyModified(local, lp.Image) {
		if siteID == site.Weibo {
			firstURL := ""
			if len(pp.ImageURLs) > 0 {
				firstURL = pp.ImageURLs[0]
			}
			isGIF := lp.GIF || strings.EqualFold(pp.Kind, "gif") || strings.EqualFold(pp.Kind, "animated_gif")
			if IsWeiboLocalPlaceholderImage(local.ItemDir, lp.Image, firstURL, pp.Width, pp.Height, isGIF) {
				return false
			}
		}
		return true
	}
	return false
}

func localPageDimsDifferFromPlan(local library.ItemMetadata, lp library.NotePageRecord, siteID site.ID, pp PlannedNotePage) bool {
	lKind := normalizeComparablePageKind(siteID, lp.Kind, lp.GIF)
	if lKind == "video" {
		rw, rh := pp.effectiveVideoDims()
		if rw <= 0 || rh <= 0 {
			return false
		}
		lw, lh := 0, 0
		if lp.VideoInfo != nil {
			lw, lh = lp.VideoInfo.Width, lp.VideoInfo.Height
		}
		lw = firstPositiveInt(lw, lp.Width)
		lh = firstPositiveInt(lh, lp.Height)
		if (lw <= 0 || lh <= 0) && lp.Video != "" {
			if mf, ok := findMediaFileByPath(local.Media, lp.Video); ok {
				lw = firstPositiveInt(lw, mf.Width)
				lh = firstPositiveInt(lh, mf.Height)
			}
		}
		return lw > 0 && lh > 0 && (lw != rw || lh != rh)
	}
	if lp.Image == "" || pp.Width <= 0 || pp.Height <= 0 || !mediaIsValidOrLocallyModified(local, lp.Image) {
		return false
	}
	mf, _ := findMediaFileByPath(local.Media, lp.Image)
	mw := firstPositiveInt(lp.Width, mf.Width)
	mh := firstPositiveInt(lp.Height, mf.Height)
	var dw, dh int
	if local.ItemDir != "" {
		if full, err := library.ResolveItemPathRead(local.ItemDir, lp.Image); err == nil {
			if w, h, ok := DecodeImageDimensions(full); ok {
				dw, dh = w, h
			}
		}
	}
	if mw <= 0 && mh <= 0 && dw <= 0 && dh <= 0 {
		return false
	}
	if mw > 0 && mh > 0 && mw == pp.Width && mh == pp.Height {
		return false
	}
	if dw > 0 && dh > 0 && dw == pp.Width && dh == pp.Height {
		return false
	}
	return true
}

func planPageWouldReplaceUnverifiedLocalPage(local library.ItemMetadata, lp library.NotePageRecord, siteID site.ID, pp PlannedNotePage) bool {
	pageKind := strings.ToLower(strings.TrimSpace(pp.Kind))
	if lp.Video != "" && mediaIsValidOrLocallyModified(local, lp.Video) {
		switch siteID {
		case site.Douyin:
			if lp.VideoInfo != nil {
				if notePageVideoNeedsUpgrade(lp.VideoInfo, pp) {
					return true
				}
			} else if local.CacheStandardVersion < library.DouyinCacheStandardVersion {
				vidW, vidH := pp.effectiveVideoDims()
				localPixels := int64(lp.Width) * int64(lp.Height)
				remotePixels := int64(vidW) * int64(vidH)
				if len(pp.OriginalURLs) > 0 || (localPixels > 0 && remotePixels > localPixels) {
					return true
				}
			}
		case site.Weibo:
			if lp.GIF && lp.Image == "" && (pageKind == "gif" || pageKind == "animated_gif") && hasWeiboGIFCandidateURL(pp.ImageURLs) {
				return true
			}
			if notePageVideoNeedsUpgradeOpts(site.Weibo, local.ItemDir, lp.VideoInfo, pp, true) {
				return true
			}
		case site.X:
			if !lp.GIF && pageKind != "gif" && pageKind != "animated_gif" {
				if lp.VideoInfo == nil || xNotePageVideoNeedsUpgrade(lp.VideoInfo, pp) {
					return true
				}
			}
		}
	}
	if lp.Motion != "" && mediaIsValidOrLocallyModified(local, lp.Motion) && siteID == site.Douyin {
		if lp.VideoInfo != nil {
			if notePageVideoNeedsUpgrade(lp.VideoInfo, pp) {
				return true
			}
		} else if local.CacheStandardVersion < library.DouyinCacheStandardVersion && (len(pp.OriginalURLs) > 0 || len(pp.VideoURLs) > 0) {
			return true
		}
	}
	if lp.Image != "" && mediaIsValidOrLocallyModified(local, lp.Image) && len(pp.ImageURLs) > 0 {
		mf, _ := findMediaFileByPath(local.Media, lp.Image)
		localFull, _ := library.ResolveItemPathRead(local.ItemDir, lp.Image)
		effW := firstPositiveInt(mf.Width, lp.Width)
		effH := firstPositiveInt(mf.Height, lp.Height)
		switch siteID {
		case site.Weibo:
			firstURL := pp.ImageURLs[0]
			isGIF := lp.GIF || pageKind == "gif" || pageKind == "animated_gif"
			if IsWeiboLocalPlaceholderImage(local.ItemDir, lp.Image, firstURL, pp.Width, pp.Height, isGIF) {
				return false
			}
			if (pageKind == "gif" || pageKind == "animated_gif") && !strings.EqualFold(filepath.Ext(lp.Image), ".gif") {
				return true
			}
			if weiboImageSlotShouldAttemptUpgradeOpts(local, mf, lp.Image, lp.Width, lp.Height, lp.CheckedWidth, lp.CheckedHeight, lp.CheckedReason, lp.CheckedAt, lp.CheckedRetryCount, pp.ImageURLs, pp.Width, pp.Height, false, true, time.Now().UTC()) {
				return true
			}
		case site.Douyin:
			if ShouldUpgradeLocalImageSlot(
				localFull, lp.Image, mf.Source, effW, effH,
				pp.ImageURLs, pp.Width, pp.Height,
				douyinImageSlotUpgradeOptions(local.CacheStandardVersion, pp.ImageURLs),
			) {
				return true
			}
		case site.X:
			cands := buildXImageCandidateURLs(pp.ImageURLs)
			if ShouldUpgradeLocalImageSlot(
				localFull, lp.Image, mf.Source, effW, effH,
				cands, pp.Width, pp.Height,
				XImageSlotUpgradeOptions(local.CacheStandardVersion, cands, false),
			) {
				return true
			}
		}
	}
	return false
}
