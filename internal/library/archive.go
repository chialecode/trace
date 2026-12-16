package library

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/storage"
)

const (
	// SwapStageDirPrefix prefixes temporary per-item staging directories for V2 media.
	SwapStageDirPrefix = ".trace-stage-"
	// SwapPrevDirPrefix prefixes temporary per-item backup directories holding replaced V1 files during swap.
	SwapPrevDirPrefix = ".trace-prev-"
	// ConflictStageDirPrefix prefixes persistent per-item staging directories holding
	// pre-cached V2 conflict snapshots ("<itemDir>/.trace-conflict-stage-<conflictId>-<fp8>/").
	// Because it begins with storage.TempPrefix (".trace-"), RebuildIndex, AddLibraryRoot,
	// transfer, and rclone ignore it; distinct from SwapStageDirPrefix and SwapPrevDirPrefix
	// so RecoverInterruptedItemSwap never falsely quarantines it (DEC-108).
	ConflictStageDirPrefix = ".trace-conflict-stage-"
)

var conflictStageDirNamePattern = regexp.MustCompile(`^\.trace-conflict-stage-[A-Za-z0-9_-]{3,80}$`)

// notArchivedSnapshotSQL filters library_items rows that are NOT independent
// archived V1 snapshots created by "保留两版" (keep_both).
const notArchivedSnapshotSQL = "COALESCE(json_extract(json_data, '$.archivedOf'), '') = ''"

// notArchivedSnapshotFastSQL short-circuits JSON parsing when json_data does
// not contain the "archivedOf" key at all.
const notArchivedSnapshotFastSQL = `(INSTR(json_data, '"archivedOf"') = 0 OR ` + notArchivedSnapshotSQL + `)`

// ArchiveItemSnapshot creates an independent first-class library item snapshot of
// itemKey in sibling directory "<parentDir>/<rawID>__v1-<unix_ts>" (appending
// "-2", "-3", ... on collision) with ArchivedOf set to the original canonical
// item key and DirectCached=true.
//
// All registered files of itemKey are verified and copied via "*.part" + fsync +
// rename before item.json is committed via SaveItem. Deleting V2 later never
// touches archived V1, and deleting archived V1 never touches V2.
func (s *Store) ArchiveItemSnapshot(itemKey string, archivedAt time.Time) (ItemMetadata, error) {
	if s == nil {
		return ItemMetadata{}, fmt.Errorf("library: store is nil")
	}
	if archivedAt.IsZero() {
		archivedAt = time.Now().UTC()
	}

	origMeta, ok, err := s.GetItem(itemKey)
	if err != nil {
		return ItemMetadata{}, err
	}
	if !ok || strings.TrimSpace(origMeta.ItemDir) == "" {
		return ItemMetadata{}, fmt.Errorf("library: item %q not found", itemKey)
	}
	if origMeta.IsArchivedSnapshot() {
		return ItemMetadata{}, fmt.Errorf("library: item %q is already an archived snapshot", itemKey)
	}
	if origMeta.Status == "recording" {
		return ItemMetadata{}, fmt.Errorf("library: 正在录制的直播条目不能归档")
	}
	if origMeta.Status == "missing_files" {
		return ItemMetadata{}, fmt.Errorf("library: 本地缓存文件缺失，无法归档旧版快照")
	}

	origCanonicalKey, validKey := ValidateCanonicalItemKey(origMeta.ItemKey)
	if !validKey {
		return ItemMetadata{}, fmt.Errorf("library: invalid canonical item key %q", origMeta.ItemKey)
	}
	rawID := strings.TrimSpace(origMeta.RawID)
	if rawID == "" {
		rawID = NormalizeRawID(origMeta.Kind, origMeta.ID)
	}
	if origMeta.Site == "weibo" && origMeta.Kind == "video" {
		rawID = strings.ReplaceAll(rawID, ":", "_")
	}
	if err := ValidateSafeIDSegment(rawID); err != nil {
		return ItemMetadata{}, err
	}

	origDir := filepath.Clean(origMeta.ItemDir)
	if err := RejectDirectoryLinks(origDir); err != nil {
		return ItemMetadata{}, err
	}

	roots := s.LibraryRoots()
	var matchedRoot string
	for _, root := range roots {
		cleanRoot := filepath.Clean(root)
		if _, rErr := EnsureWithinRoot(cleanRoot, origDir); rErr == nil && !samePath(cleanRoot, origDir) {
			matchedRoot = cleanRoot
			break
		}
	}
	if matchedRoot == "" {
		return ItemMetadata{}, fmt.Errorf("library: item directory is outside registered library roots")
	}

	parentDir := filepath.Dir(origDir)
	if samePath(parentDir, matchedRoot) {
		return ItemMetadata{}, fmt.Errorf("library: invalid item parent directory")
	}
	if _, err := EnsureWithinRoot(matchedRoot, parentDir); err != nil {
		return ItemMetadata{}, err
	}
	if err := RejectDirectoryLinks(parentDir); err != nil {
		return ItemMetadata{}, err
	}

	regFiles := RegisteredFiles(origMeta)
	hasOrigJSON := false
	for _, mf := range regFiles {
		if strings.EqualFold(mf.Path, "orig.json") {
			hasOrigJSON = true
			break
		}
	}
	if !hasOrigJSON {
		if origSnap, rErr := ResolveItemPath(origDir, "orig.json"); rErr == nil {
			if info, sErr := os.Lstat(origSnap); sErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				regFiles = append(regFiles, ManifestFile{Path: "orig.json", Role: "snapshot", Bytes: info.Size()})
			}
		}
	}

	type verifiedSource struct {
		rel     string
		srcPath string
		bytes   int64
		wantSHA string
	}
	sources := make([]verifiedSource, 0, len(regFiles))
	for _, mf := range regFiles {
		srcFull, rErr := ResolveItemPath(origDir, mf.Path)
		if rErr != nil {
			return ItemMetadata{}, rErr
		}
		info, sErr := os.Lstat(srcFull)
		if sErr != nil {
			return ItemMetadata{}, fmt.Errorf("library: 本地原文件缺失 (%s): %w", mf.Path, sErr)
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			return ItemMetadata{}, fmt.Errorf("library: 本地原文件无效 (%s)", mf.Path)
		}
		if mf.Bytes > 0 && info.Size() != mf.Bytes {
			return ItemMetadata{}, fmt.Errorf("library: 本地原文件大小不匹配 (%s)", mf.Path)
		}
		sources = append(sources, verifiedSource{
			rel:     mf.Path,
			srcPath: srcFull,
			bytes:   info.Size(),
			wantSHA: mf.SHA256,
		})
	}

	unixTs := archivedAt.UTC().Unix()
	if unixTs <= 0 {
		unixTs = time.Now().UTC().Unix()
	}

	var archiveDir, archiveRawID string
	for attempt := 1; attempt <= 1000; attempt++ {
		suffix := strconv.FormatInt(unixTs, 10)
		if attempt > 1 {
			suffix = fmt.Sprintf("%d-%d", unixTs, attempt)
		}
		candRawID := fmt.Sprintf("%s__v1-%s", rawID, suffix)
		if err := ValidateSafeIDSegment(candRawID); err != nil {
			return ItemMetadata{}, err
		}
		candDir, err := EnsureWithinRoot(matchedRoot, filepath.Join(parentDir, candRawID))
		if err != nil {
			return ItemMetadata{}, err
		}
		if _, statErr := os.Lstat(candDir); statErr == nil {
			continue
		} else if !os.IsNotExist(statErr) {
			return ItemMetadata{}, statErr
		}
		candKey := CanonicalItemKey(origMeta.Site, origMeta.Kind, candRawID)
		inDBMeta, inDB, dbErr := s.GetItemMetaOnly(candKey)
		if dbErr != nil {
			return ItemMetadata{}, dbErr
		}
		if inDB || inDBMeta.ItemKey != "" {
			continue
		}
		archiveDir = candDir
		archiveRawID = candRawID
		break
	}
	if archiveDir == "" || archiveRawID == "" {
		return ItemMetadata{}, fmt.Errorf("library: 无法分配可用的旧版归档目录")
	}

	if err := os.MkdirAll(archiveDir, 0o700); err != nil {
		return ItemMetadata{}, err
	}
	if err := RejectDirectoryLinks(archiveDir); err != nil {
		removeEmptyDirsBottomUp(archiveDir)
		return ItemMetadata{}, err
	}

	type copiedDigest struct {
		bytes  int64
		sha256 string
	}
	digests := make(map[string]copiedDigest, len(sources))
	var copiedAbs []string
	rollback := func() {
		for _, p := range copiedAbs {
			_ = os.Remove(p)
			_ = os.Remove(p + storage.TempSuffix)
		}
		removeEmptyDirsBottomUp(archiveDir)
	}

	for _, src := range sources {
		dstFull, rErr := ResolveItemPath(archiveDir, src.rel)
		if rErr != nil {
			rollback()
			return ItemMetadata{}, rErr
		}
		if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
			rollback()
			return ItemMetadata{}, err
		}
		if err := RejectDirectoryLinks(filepath.Dir(dstFull)); err != nil {
			rollback()
			return ItemMetadata{}, err
		}
		written, gotSHA, cErr := copyFileViaPartVerified(src.srcPath, dstFull, src.wantSHA)
		if cErr != nil {
			rollback()
			return ItemMetadata{}, cErr
		}
		copiedAbs = append(copiedAbs, dstFull)
		digests[strings.ToLower(cleanManifestRel(src.rel))] = copiedDigest{bytes: written, sha256: gotSHA}
	}

	archiveMeta := cloneArchiveMetadata(origMeta)
	archiveMeta.Version = 1
	archiveMeta.ID = origMeta.Kind + ":" + archiveRawID
	archiveMeta.RawID = archiveRawID
	archiveMeta.ItemKey = CanonicalItemKey(origMeta.Site, origMeta.Kind, archiveRawID)
	archiveMeta.ItemDir = archiveDir
	archiveMeta.ArchivedOf = origCanonicalKey
	archiveMeta.DirectCached = true
	archiveMeta.Status = "complete"
	archiveMeta.PendingParts = nil
	archiveMeta.UpgradeAvailable = false
	archiveMeta.UpgradeHint = ""
	archiveMeta.NeedsMediaIDBackfill = false
	archiveMeta.URL = sanitizeManifestPageURL(origMeta.URL, origMeta.Site, origMeta.Kind, rawID, origMeta.Live)
	if strings.TrimSpace(archiveMeta.CachedAt) == "" {
		archiveMeta.CachedAt = archivedAt.UTC().Format(time.RFC3339)
	}
	for i := range archiveMeta.Media {
		norm := strings.ToLower(cleanManifestRel(archiveMeta.Media[i].Path))
		if d, ok := digests[norm]; ok {
			archiveMeta.Media[i].Bytes = d.bytes
			if archiveMeta.Media[i].SHA256 == "" {
				archiveMeta.Media[i].SHA256 = d.sha256
			}
		}
	}

	saved, err := s.SaveItem(archiveDir, archiveMeta)
	if err != nil {
		rollback()
		return ItemMetadata{}, err
	}
	return saved, nil
}

func copyFileViaPartVerified(src, dst, wantSHA string) (int64, string, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()

	partPath := dst + storage.TempSuffix
	_ = os.Remove(partPath)
	out, err := os.OpenFile(partPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", err
	}
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(partPath)
	}

	h := sha256.New()
	written, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil {
		cleanup()
		return 0, "", err
	}
	if written <= 0 {
		cleanup()
		return 0, "", fmt.Errorf("library: 归档文件为空 (%s)", filepath.Base(dst))
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return 0, "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(partPath)
		return 0, "", err
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(partPath)
		return 0, "", fmt.Errorf("library: 归档文件校验和不一致 (%s)", filepath.Base(dst))
	}
	if err := os.Rename(partPath, dst); err != nil {
		_ = os.Remove(partPath)
		return 0, "", err
	}
	return written, gotSHA, nil
}

func cloneArchiveMetadata(in ItemMetadata) ItemMetadata {
	out := cloneItemMetadataSlices(in)
	if in.Parts != nil {
		out.Parts = make([]VideoPartRecord, len(in.Parts))
		for i, p := range in.Parts {
			p.Subtitles = append([]string(nil), p.Subtitles...)
			p.SubtitleTracks = append([]PartSubtitleInfo(nil), p.SubtitleTracks...)
			p.Chapters = append([]VideoChapter(nil), p.Chapters...)
			p.Available.AcceptQuality = append([]int(nil), p.Available.AcceptQuality...)
			p.Available.AvailableGears = append([]string(nil), p.Available.AvailableGears...)
			p.Available.Formats = append([]string(nil), p.Available.Formats...)
			p.Available.Returned = append([]int(nil), p.Available.Returned...)
			out.Parts[i] = p
		}
	}
	if in.DouyinVideo != nil {
		dv := *in.DouyinVideo
		dv.AvailableGears = append([]string(nil), in.DouyinVideo.AvailableGears...)
		out.DouyinVideo = &dv
	}
	if in.NotePages != nil {
		out.NotePages = make([]NotePageRecord, len(in.NotePages))
		for i, np := range in.NotePages {
			if np.VideoInfo != nil {
				vi := *np.VideoInfo
				vi.AvailableGears = append([]string(nil), np.VideoInfo.AvailableGears...)
				np.VideoInfo = &vi
			}
			out.NotePages[i] = np
		}
	}
	if in.Music != nil {
		mu := *in.Music
		out.Music = &mu
	}
	if in.Via != nil {
		v := *in.Via
		out.Via = &v
	}
	if in.Origin != nil {
		orig := *in.Origin
		if orig.Card != nil {
			c := *orig.Card
			orig.Card = &c
		}
		out.Origin = &orig
	}
	if in.Card != nil {
		c := *in.Card
		out.Card = &c
	}
	if in.Thread != nil {
		out.Thread = make([]ItemThreadPart, len(in.Thread))
		for i, tp := range in.Thread {
			tp.MediaIndexes = append([]int(nil), tp.MediaIndexes...)
			out.Thread[i] = tp
		}
	}
	if in.CachedBy != nil {
		cb := *in.CachedBy
		out.CachedBy = &cb
	}
	return out
}

// HasInterruptedSwapDirs reports whether itemDir contains any leftover
// ".trace-prev-*" or ".trace-stage-*" swap subdirectories.
func HasInterruptedSwapDirs(itemDir string) bool {
	return hasInterruptedSwapDirs(itemDir)
}

func hasInterruptedSwapDirs(itemDir string) bool {
	itemDir = filepath.Clean(strings.TrimSpace(itemDir))
	if itemDir == "" || itemDir == "." {
		return false
	}
	entries, err := os.ReadDir(itemDir)
	if err != nil {
		return false
	}
	for _, d := range entries {
		name := d.Name()
		if strings.HasPrefix(name, SwapPrevDirPrefix) || strings.HasPrefix(name, SwapStageDirPrefix) {
			return true
		}
	}
	return false
}

// SwapRecoveryOptions configures RecoverInterruptedItemSwapWithOptions.
type SwapRecoveryOptions struct {
	// ProtectStageDir returns true when stageDir belongs to an active or paused
	// download task (per task ownership records) and must NOT be modified or removed.
	ProtectStageDir func(itemDir, stageDir string) bool
	// QuarantineUnmatched moves unmatched/unowned regular files from
	// ".trace-prev-*" and unowned ".trace-stage-*" directories into a
	// ".trace-quarantine-<ts>-<token>/" directory instead of deleting them.
	QuarantineUnmatched bool
	// Now overrides the UTC timestamp used when creating a quarantine directory.
	Now time.Time
}

// SwapRecoveryResult summarizes files restored, quarantined, or protected
// during interrupted swap recovery.
type SwapRecoveryResult struct {
	RestoredFiles  []string
	QuarantineDir  string
	Quarantined    []string
	ProtectedStage []string
}

// RecoverInterruptedItemSwap inspects itemDir for leftover ".trace-prev-*" and
// ".trace-stage-*" subdirectories from an interrupted V2 replacement swap.
// Files inside ".trace-prev-*" matching a registered file's SHA-256 in meta are
// restored when the live path is missing or invalid; unmatched files are
// quarantined into ".trace-quarantine-<ts>-<token>/" rather than deleted.
func RecoverInterruptedItemSwap(itemDir string, meta ItemMetadata) error {
	_, err := RecoverInterruptedItemSwapWithOptions(itemDir, meta, SwapRecoveryOptions{
		QuarantineUnmatched: true,
	})
	return err
}

// RecoverInterruptedItemSwapWithOptions recovers interrupted ".trace-prev-*"
// and ".trace-stage-*" swap directories under caller-specified lock/ownership
// policies. Callers MUST invoke this only when non-concurrent with active swaps
// (e.g. startup before downloader dispatch, or while holding the downloader's
// per-item lock).
func RecoverInterruptedItemSwapWithOptions(itemDir string, meta ItemMetadata, opts SwapRecoveryOptions) (SwapRecoveryResult, error) {
	var res SwapRecoveryResult
	itemDir = filepath.Clean(strings.TrimSpace(itemDir))
	if itemDir == "" || itemDir == "." {
		return res, nil
	}
	info, err := os.Lstat(itemDir)
	if err != nil {
		if os.IsNotExist(err) {
			return res, nil
		}
		return res, err
	}
	if isLinkLike(info.Mode()) || !info.IsDir() {
		return res, fmt.Errorf("library: item directory is not a regular directory")
	}
	if err := RejectDirectoryLinks(itemDir); err != nil {
		return res, err
	}

	entries, err := os.ReadDir(itemDir)
	if err != nil {
		return res, err
	}
	var prevDirs, stageDirs []string
	for _, d := range entries {
		name := d.Name()
		if !strings.HasPrefix(name, SwapPrevDirPrefix) && !strings.HasPrefix(name, SwapStageDirPrefix) {
			continue
		}
		full := filepath.Join(itemDir, name)
		if isLinkLike(d.Type()) {
			return res, fmt.Errorf("library: swap directory %q is a symlink or junction", name)
		}
		if !d.IsDir() {
			continue
		}
		if strings.HasPrefix(name, SwapPrevDirPrefix) {
			prevDirs = append(prevDirs, full)
		} else {
			stageDirs = append(stageDirs, full)
		}
	}
	if len(prevDirs) == 0 && len(stageDirs) == 0 {
		return res, nil
	}
	sort.Strings(prevDirs)
	sort.Strings(stageDirs)

	expected := make(map[string]ManifestFile)
	for _, mf := range RegisteredFiles(meta) {
		expected[strings.ToLower(mf.Path)] = mf
	}
	for _, m := range meta.Media {
		clean := cleanManifestRel(m.Path)
		if clean == "" {
			continue
		}
		key := strings.ToLower(clean)
		cur := expected[key]
		if cur.Path == "" {
			cur.Path = clean
		}
		if cur.Bytes == 0 && m.Bytes > 0 {
			cur.Bytes = m.Bytes
		}
		if cur.SHA256 == "" && m.SHA256 != "" {
			cur.SHA256 = m.SHA256
		}
		expected[key] = cur
	}

	var qDirFull string
	ensureQuarantineDir := func() (string, error) {
		if qDirFull != "" {
			return qDirFull, nil
		}
		dir, qErr := CreateQuarantineDir(itemDir, opts.Now)
		if qErr != nil {
			return "", qErr
		}
		qDirFull = dir
		res.QuarantineDir = filepath.Base(dir)
		return qDirFull, nil
	}

	quarantinePath := func(srcFull, relHint string) error {
		qDir, qErr := ensureQuarantineDir()
		if qErr != nil {
			return qErr
		}
		qRel, qErr := QuarantineFile(itemDir, qDir, srcFull, relHint)
		if qErr != nil {
			return qErr
		}
		res.Quarantined = append(res.Quarantined, qRel)
		return nil
	}

	for _, prevDir := range prevDirs {
		if err := RejectDirectoryLinks(prevDir); err != nil {
			return res, err
		}
		walkErr := filepath.WalkDir(prevDir, func(path string, d fs.DirEntry, wErr error) error {
			if wErr != nil {
				return wErr
			}
			if isLinkLike(d.Type()) {
				return fmt.Errorf("library: link detected inside swap backup directory")
			}
			if d.IsDir() {
				return nil
			}
			rel, rErr := filepath.Rel(prevDir, path)
			if rErr != nil {
				return rErr
			}
			relSlash := cleanManifestRel(filepath.ToSlash(rel))
			logicalRel := relSlash
			if strings.HasSuffix(strings.ToLower(logicalRel), storage.TempSuffix) {
				logicalRel = cleanManifestRel(logicalRel[:len(logicalRel)-len(storage.TempSuffix)])
			}
			mf, ok := expected[strings.ToLower(relSlash)]
			if !ok && logicalRel != "" {
				mf, ok = expected[strings.ToLower(logicalRel)]
			}

			if ok && strings.TrimSpace(mf.SHA256) != "" {
				// Keep valid live files untouched; only restore when the live path is missing or invalid.
				liveValid := VerifyMediaFile(itemDir, MediaFile{Path: mf.Path, Bytes: mf.Bytes, SHA256: mf.SHA256}, true)
				backupMatchesManifest := verifyFileSHA256(path, mf.SHA256)
				if !liveValid && backupMatchesManifest {
					liveFull, err := ResolveItemPath(itemDir, mf.Path)
					if err != nil {
						return err
					}
					if _, lStatErr := os.Lstat(liveFull); lStatErr == nil {
						// Live path is occupied by different bytes; do not overwrite live file, quarantine the backup copy.
						if opts.QuarantineUnmatched {
							return quarantinePath(path, mf.Path)
						}
						return nil
					} else if !os.IsNotExist(lStatErr) {
						return lStatErr
					}
					if err := os.MkdirAll(filepath.Dir(liveFull), 0o700); err != nil {
						return err
					}
					if err := RejectDirectoryLinks(filepath.Dir(liveFull)); err != nil {
						return err
					}
					if err := os.Rename(path, liveFull); err != nil {
						return err
					}
					res.RestoredFiles = append(res.RestoredFiles, mf.Path)
					return nil
				}
				if liveValid && backupMatchesManifest {
					// Byte-identical copy of an already intact live file; remove duplicate temp copy safely.
					_ = os.Remove(path)
					return nil
				}
			}

			// Check if backup is byte-identical to an existing regular file at logicalRel.
			if logicalRel != "" {
				if liveFull, lErr := ResolveItemPath(itemDir, logicalRel); lErr == nil {
					if swapFilesHaveSameSHA256(path, liveFull) {
						_ = os.Remove(path)
						return nil
					}
				}
			}

			// Unmatched file inside .trace-prev-*: NEVER delete when QuarantineUnmatched is enabled.
			if opts.QuarantineUnmatched {
				info, sErr := os.Lstat(path)
				if sErr == nil && info.Mode().IsRegular() && info.Size() == 0 {
					_ = os.Remove(path)
					return nil
				}
				return quarantinePath(path, logicalRel)
			}
			return nil
		})
		if walkErr != nil {
			return res, walkErr
		}
	}

	var cleanErrs []error
	for _, dir := range prevDirs {
		if opts.QuarantineUnmatched {
			if err := removeEmptyTempSubdirTree(itemDir, dir); err != nil {
				cleanErrs = append(cleanErrs, err)
			}
		} else if err := RemoveTempSubdirSafe(itemDir, dir); err != nil {
			cleanErrs = append(cleanErrs, err)
		}
	}
	for _, dir := range stageDirs {
		if opts.ProtectStageDir != nil && opts.ProtectStageDir(itemDir, dir) {
			res.ProtectedStage = append(res.ProtectedStage, filepath.Base(dir))
			continue
		}
		if opts.QuarantineUnmatched {
			if err := RejectDirectoryLinks(dir); err != nil {
				cleanErrs = append(cleanErrs, err)
				continue
			}
			wErr := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					if os.IsNotExist(walkErr) {
						return nil
					}
					return walkErr
				}
				if isLinkLike(d.Type()) {
					return fmt.Errorf("library: link detected inside swap stage directory")
				}
				if d.IsDir() {
					return nil
				}
				fi, sErr := os.Lstat(path)
				if sErr != nil {
					if os.IsNotExist(sErr) {
						return nil
					}
					return sErr
				}
				if !fi.Mode().IsRegular() {
					return nil
				}
				if fi.Size() == 0 {
					_ = os.Remove(path)
					return nil
				}
				rel, rErr := filepath.Rel(dir, path)
				if rErr != nil {
					return rErr
				}
				logicalRel := cleanManifestRel(filepath.ToSlash(rel))
				for strings.HasSuffix(strings.ToLower(logicalRel), storage.TempSuffix) {
					logicalRel = cleanManifestRel(logicalRel[:len(logicalRel)-len(storage.TempSuffix)])
				}
				if logicalRel != "" {
					if liveFull, lErr := ResolveItemPath(itemDir, logicalRel); lErr == nil {
						if swapFilesHaveSameSHA256(path, liveFull) {
							_ = os.Remove(path)
							return nil
						}
					}
				}
				return quarantinePath(path, logicalRel)
			})
			if wErr != nil {
				cleanErrs = append(cleanErrs, wErr)
				continue
			}
			if err := removeEmptyTempSubdirTree(itemDir, dir); err != nil {
				cleanErrs = append(cleanErrs, err)
			}
		} else if err := RemoveTempSubdirSafe(itemDir, dir); err != nil {
			cleanErrs = append(cleanErrs, err)
		}
	}
	sort.Strings(res.RestoredFiles)
	sort.Strings(res.Quarantined)
	sort.Strings(res.ProtectedStage)
	return res, errors.Join(cleanErrs...)
}

func swapFilesHaveSameSHA256(a, b string) bool {
	ia, err := os.Lstat(a)
	if err != nil || isLinkLike(ia.Mode()) || !ia.Mode().IsRegular() {
		return false
	}
	ib, err := os.Lstat(b)
	if err != nil || isLinkLike(ib.Mode()) || !ib.Mode().IsRegular() {
		return false
	}
	if ia.Size() != ib.Size() {
		return false
	}
	ha, err := hashFileSHA256Simple(a)
	if err != nil || ha == "" {
		return false
	}
	hb, err := hashFileSHA256Simple(b)
	if err != nil || hb == "" {
		return false
	}
	return strings.EqualFold(ha, hb)
}

func hashFileSHA256Simple(path string) (string, error) {
	f, err := os.Open(path)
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

// removeEmptyTempSubdirTree removes only empty directories inside a
// ".trace-stage-*" or ".trace-prev-*" directory tree bottom-up without ever
// deleting any file.
func removeEmptyTempSubdirTree(itemDir, subDir string) error {
	itemDir = filepath.Clean(itemDir)
	subDir = filepath.Clean(subDir)
	base := filepath.Base(subDir)
	if !strings.HasPrefix(base, SwapStageDirPrefix) && !strings.HasPrefix(base, SwapPrevDirPrefix) {
		return fmt.Errorf("library: refusing to clean non-temp directory %q", base)
	}
	if _, err := EnsureWithinRoot(itemDir, subDir); err != nil || samePath(itemDir, subDir) {
		return fmt.Errorf("library: temp directory escapes item directory")
	}
	info, err := os.Lstat(subDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if isLinkLike(info.Mode()) || !info.IsDir() {
		return fmt.Errorf("library: temp directory is not a regular directory")
	}
	if err := RejectDirectoryLinks(subDir); err != nil {
		return err
	}
	var dirs []string
	walkErr := filepath.WalkDir(subDir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			if os.IsNotExist(wErr) {
				return nil
			}
			return wErr
		}
		if isLinkLike(d.Type()) {
			return fmt.Errorf("library: link detected in temp directory")
		}
		if d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}
	sort.Slice(dirs, func(i, j int) bool {
		return len(dirs[i]) > len(dirs[j])
	})
	var errs []error
	for _, d := range dirs {
		if rErr := os.Remove(d); rErr != nil && !os.IsNotExist(rErr) {
			errs = append(errs, rErr)
		}
	}
	return errors.Join(errs...)
}

// RemoveTempSubdirSafe removes regular files and empty subdirectories inside a
// ".trace-stage-*" or ".trace-prev-*" directory strictly within itemDir without
// ever calling os.RemoveAll or traversing symlinks/junctions (INV-08/09).
func RemoveTempSubdirSafe(itemDir, subDir string) error {
	itemDir = filepath.Clean(itemDir)
	subDir = filepath.Clean(subDir)
	base := filepath.Base(subDir)
	if !strings.HasPrefix(base, SwapStageDirPrefix) && !strings.HasPrefix(base, SwapPrevDirPrefix) {
		return fmt.Errorf("library: refusing to clean non-temp directory %q", base)
	}
	if _, err := EnsureWithinRoot(itemDir, subDir); err != nil || samePath(itemDir, subDir) {
		return fmt.Errorf("library: temp directory escapes item directory")
	}
	info, err := os.Lstat(subDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if isLinkLike(info.Mode()) || !info.IsDir() {
		return fmt.Errorf("library: temp directory is not a regular directory")
	}
	if err := RejectDirectoryLinks(subDir); err != nil {
		return err
	}

	var files []string
	var dirs []string
	walkErr := filepath.WalkDir(subDir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			if os.IsNotExist(wErr) {
				return nil
			}
			return wErr
		}
		if isLinkLike(d.Type()) {
			return fmt.Errorf("library: link detected in temp directory")
		}
		if d.IsDir() {
			dirs = append(dirs, path)
		} else {
			files = append(files, path)
		}
		return nil
	})
	if walkErr != nil {
		return walkErr
	}

	var errs []error
	for _, f := range files {
		if rErr := os.Remove(f); rErr != nil && !os.IsNotExist(rErr) {
			errs = append(errs, rErr)
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		return len(dirs[i]) > len(dirs[j])
	})
	for _, d := range dirs {
		if rErr := os.Remove(d); rErr != nil && !os.IsNotExist(rErr) {
			errs = append(errs, rErr)
		}
	}
	return errors.Join(errs...)
}

// IsConflictStageDirName reports whether a directory basename has the
// persistent conflict stage prefix (".trace-conflict-stage-").
func IsConflictStageDirName(name string) bool {
	return strings.HasPrefix(name, ConflictStageDirPrefix) && len(name) > len(ConflictStageDirPrefix)
}

// ValidateConflictStageDirName validates a persisted conflict stage directory
// basename against the strict allowlist regex ^\.trace-conflict-stage-[A-Za-z0-9_-]{3,80}$
// (zero path separators, traversal segments, or control characters).
func ValidateConflictStageDirName(name string) (string, error) {
	if name == "" || name != strings.TrimSpace(name) || strings.Contains(name, "..") {
		return "", fmt.Errorf("library: invalid conflict stage directory name %q", name)
	}
	if !conflictStageDirNamePattern.MatchString(name) {
		return "", fmt.Errorf("library: invalid conflict stage directory name %q", name)
	}
	return name, nil
}

// ResolveConflictStageDir validates stageDirName and resolves it as a direct
// child of itemDir after enforcing EnsureWithinRoot and RejectDirectoryLinks.
// If the directory already exists, it must be a regular non-link directory.
func ResolveConflictStageDir(itemDir, stageDirName string) (string, error) {
	itemDir = filepath.Clean(strings.TrimSpace(itemDir))
	if itemDir == "" || itemDir == "." {
		return "", fmt.Errorf("library: empty item directory")
	}
	cleanName, err := ValidateConflictStageDirName(stageDirName)
	if err != nil {
		return "", err
	}
	if err := RejectDirectoryLinks(itemDir); err != nil {
		return "", err
	}
	stageDir := filepath.Join(itemDir, cleanName)
	if _, err := EnsureWithinRoot(itemDir, stageDir); err != nil || samePath(itemDir, stageDir) || !samePath(filepath.Dir(stageDir), itemDir) {
		return "", fmt.Errorf("library: conflict stage directory escapes item directory")
	}
	if info, statErr := os.Lstat(stageDir); statErr == nil {
		if isLinkLike(info.Mode()) || !info.IsDir() {
			return "", fmt.Errorf("library: conflict stage path %q is not a regular directory", cleanName)
		}
		if err := RejectDirectoryLinks(stageDir); err != nil {
			return "", err
		}
	} else if !os.IsNotExist(statErr) {
		return "", statErr
	}
	return stageDir, nil
}

// RemoveConflictStageDirSafe removes regular files and empty subdirectories
// inside a ".trace-conflict-stage-*" direct child directory of itemDir without
// ever calling os.RemoveAll or traversing symlinks/junctions (INV-08/09).
func RemoveConflictStageDirSafe(itemDir, stageDir string) error {
	itemDir = filepath.Clean(strings.TrimSpace(itemDir))
	stageDir = filepath.Clean(strings.TrimSpace(stageDir))
	if itemDir == "" || itemDir == "." || stageDir == "" || stageDir == "." {
		return fmt.Errorf("library: empty conflict stage cleanup path")
	}
	base := filepath.Base(stageDir)
	if !IsConflictStageDirName(base) {
		return fmt.Errorf("library: refusing to clean non-conflict-stage directory %q", base)
	}
	if _, err := EnsureWithinRoot(itemDir, stageDir); err != nil || samePath(itemDir, stageDir) || !samePath(filepath.Dir(stageDir), itemDir) {
		return fmt.Errorf("library: conflict stage directory escapes item directory")
	}
	if err := RejectDirectoryLinks(itemDir); err != nil {
		return err
	}
	info, err := os.Lstat(stageDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if isLinkLike(info.Mode()) || !info.IsDir() {
		return fmt.Errorf("library: conflict stage directory is not a regular directory")
	}
	if err := RejectDirectoryLinks(stageDir); err != nil {
		return err
	}

	var files []string
	var dirs []string
	walkErr := filepath.WalkDir(stageDir, func(path string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			if os.IsNotExist(wErr) {
				return nil
			}
			return wErr
		}
		if isLinkLike(d.Type()) {
			return fmt.Errorf("library: link detected in conflict stage directory")
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		fi, sErr := os.Lstat(path)
		if sErr != nil {
			if os.IsNotExist(sErr) {
				return nil
			}
			return sErr
		}
		if isLinkLike(fi.Mode()) || !fi.Mode().IsRegular() {
			return fmt.Errorf("library: non-regular file detected in conflict stage directory")
		}
		files = append(files, path)
		return nil
	})
	if walkErr != nil {
		return walkErr
	}

	var errs []error
	for _, f := range files {
		if rErr := os.Remove(f); rErr != nil && !os.IsNotExist(rErr) {
			errs = append(errs, rErr)
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		return len(dirs[i]) > len(dirs[j])
	})
	for _, d := range dirs {
		if rErr := os.Remove(d); rErr != nil && !os.IsNotExist(rErr) {
			errs = append(errs, rErr)
		}
	}
	return errors.Join(errs...)
}

func (s *Store) isStageDirProtected(itemDir, stageDir string) bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	protector := s.stageDirProtector
	s.mu.RUnlock()
	if protector != nil {
		return protector(itemDir, stageDir)
	}
	return false
}

func (s *Store) recoverInterruptedSwapsLocked() error {
	rows, err := s.db.Query(`SELECT item_dir, json_data FROM library_items WHERE item_dir != ''`)
	if err != nil {
		return err
	}
	type candidate struct {
		dir  string
		json string
	}
	var toRecover []candidate
	for rows.Next() {
		var dir, rawJSON string
		if scanErr := rows.Scan(&dir, &rawJSON); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if hasInterruptedSwapDirs(dir) {
			toRecover = append(toRecover, candidate{dir: dir, json: rawJSON})
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	protector := s.stageDirProtector
	for _, c := range toRecover {
		meta, pErr := ParseItemMetadata([]byte(c.json))
		if pErr != nil {
			continue
		}
		meta.ItemDir = filepath.Clean(c.dir)
		_, _ = RecoverInterruptedItemSwapWithOptions(meta.ItemDir, meta, SwapRecoveryOptions{
			ProtectStageDir:     protector,
			QuarantineUnmatched: true,
		})
	}
	return nil
}
