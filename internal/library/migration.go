package library

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"trace.invalid/trace/internal/storage"
)

// CacheMigrationProgress reports live progress while migrating registered cache
// files to a new cache root.
type CacheMigrationProgress struct {
	Stage       string // "scanning", "copying", "indexing", "cleaning"
	DoneItems   int
	TotalItems  int
	CopiedFiles int
	TotalFiles  int
	CopiedBytes int64
	TotalBytes  int64
}

// CacheMigrationOptions configures cancellable cache root migration.
type CacheMigrationOptions struct {
	Persist             func() error
	OnProgress          func(CacheMigrationProgress)
	OnBeforeFileCopy    func(ctx context.Context, src, dst string) error
	OnPostCommitCleanup func(oldDir, newDir string)
}

// CacheMigrationCommittedError reports an error occurring AFTER ChangeCacheDir
// and settings persistence have already committed the new cache root.
// When IndexErr == nil and DeferredCleanupFiles > 0, the migration succeeded
// and locked original files were durably recorded in pending-deletes.json for
// cleanup on next startup.
type CacheMigrationCommittedError struct {
	DeferredCleanupFiles int
	IndexErr             error
	CleanupErr           error
}

func (e *CacheMigrationCommittedError) Error() string {
	if e == nil {
		return ""
	}
	if e.IndexErr != nil {
		return e.IndexErr.Error()
	}
	if e.CleanupErr != nil {
		return e.CleanupErr.Error()
	}
	return fmt.Sprintf("library: 迁移后有 %d 个旧文件被占用，将在下次启动时自动清理", e.DeferredCleanupFiles)
}

func (e *CacheMigrationCommittedError) Unwrap() error {
	if e == nil {
		return nil
	}
	if e.IndexErr != nil {
		return e.IndexErr
	}
	return e.CleanupErr
}

var (
	cacheMigrationHookMu     sync.Mutex
	cacheMigrationHook       func(ctx context.Context, src, dst string) error
	cacheMigrationRemoveHook func(path string) error
)

// SetCacheMigrationHookForTest installs a deterministic test hook invoked
// right before copying each registered file during cache root migration.
func SetCacheMigrationHookForTest(fn func(ctx context.Context, src, dst string) error) func() {
	cacheMigrationHookMu.Lock()
	prev := cacheMigrationHook
	cacheMigrationHook = fn
	cacheMigrationHookMu.Unlock()
	return func() {
		cacheMigrationHookMu.Lock()
		cacheMigrationHook = prev
		cacheMigrationHookMu.Unlock()
	}
}

// SetCacheMigrationRemoveHookForTest installs a deterministic test hook used
// when removing migrated original files during the post-commit cleaning stage.
func SetCacheMigrationRemoveHookForTest(fn func(path string) error) func() {
	cacheMigrationHookMu.Lock()
	prev := cacheMigrationRemoveHook
	cacheMigrationRemoveHook = fn
	cacheMigrationHookMu.Unlock()
	return func() {
		cacheMigrationHookMu.Lock()
		cacheMigrationRemoveHook = prev
		cacheMigrationHookMu.Unlock()
	}
}

func getCacheMigrationHook() func(ctx context.Context, src, dst string) error {
	cacheMigrationHookMu.Lock()
	fn := cacheMigrationHook
	cacheMigrationHookMu.Unlock()
	return fn
}

func getCacheMigrationRemoveHook() func(path string) error {
	cacheMigrationHookMu.Lock()
	fn := cacheMigrationRemoveHook
	cacheMigrationHookMu.Unlock()
	return fn
}

func (s *Store) moveRegisteredCacheContext(ctx context.Context, newDir string, opts CacheMigrationOptions) (RebuildReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	emit := func(p CacheMigrationProgress) {
		if opts.OnProgress != nil {
			opts.OnProgress(p)
		}
	}
	if err := ctx.Err(); err != nil {
		return RebuildReport{}, err
	}
	var err error
	newDir, err = ValidateCacheDirPath(newDir)
	if err != nil {
		return RebuildReport{}, err
	}
	if err := os.MkdirAll(newDir, 0o700); err != nil {
		return RebuildReport{}, err
	}

	emit(CacheMigrationProgress{Stage: "scanning"})
	s.mu.RLock()
	oldDir := s.cacheDir
	rawRows, err := s.listAllRawItemsLocked()
	s.mu.RUnlock()
	if err != nil {
		return RebuildReport{}, err
	}
	parseHook := loadParseItemRowHook()
	var items []ItemMetadata
	if len(rawRows) > 0 {
		items = make([]ItemMetadata, 0, len(rawRows))
		for i := range rawRows {
			meta, pErr := decodeRawItemRow(rawRows[i], "MigrateCacheDir", parseHook)
			rawRows[i].jsonData = ""
			if pErr != nil {
				return RebuildReport{}, pErr
			}
			items = append(items, meta)
		}
	}
	if samePath(oldDir, newDir) {
		if err := ctx.Err(); err != nil {
			return RebuildReport{}, err
		}
		if opts.Persist != nil {
			if err := opts.Persist(); err != nil {
				return RebuildReport{}, err
			}
		}
		emit(CacheMigrationProgress{Stage: "indexing"})
		// No files were moved; refresh index metadata & sizes without re-hashing
		// the entire library on disk.
		return s.RefreshIndex()
	}

	type plannedFile struct {
		src      string
		relSlash string
		wantSHA  string
		size     int64
	}
	type plannedItem struct {
		itemKey string
		itemDir string
		destDir string
		files   []plannedFile
	}

	manifestName := s.ManifestFileName()
	skipWatchLater := strings.EqualFold(manifestName, DefaultManifestFileName)
	var plan []plannedItem
	var totalFiles int
	var totalBytes int64
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return RebuildReport{}, err
		}
		if _, err := EnsureWithinRoot(oldDir, item.ItemDir); err != nil {
			continue
		}
		if item.Status == "recording" {
			return RebuildReport{}, fmt.Errorf("library: 正在录制的文件不能迁移")
		}
		relDir, err := filepath.Rel(oldDir, item.ItemDir)
		if err != nil || relDir == "." {
			return RebuildReport{}, fmt.Errorf("library: 条目目录无效")
		}
		if skipWatchLater {
			relSlash := filepath.ToSlash(relDir)
			firstSeg := strings.SplitN(relSlash, "/", 2)[0]
			if strings.EqualFold(firstSeg, WatchLaterRootDirName) {
				continue
			}
		}
		destDir := filepath.Join(newDir, relDir)
		if err := rejectDirectoryLinks(destDir); err != nil {
			return RebuildReport{}, err
		}

		expectedSHA := map[string]string{}
		for _, mf := range RegisteredFiles(item) {
			if mf.SHA256 != "" {
				expectedSHA[strings.ToLower(mf.Path)] = mf.SHA256
			}
		}

		registered, _ := collectRegisteredAndUserFilesWithManifest(item, manifestName)
		var files []plannedFile
		for _, source := range registered {
			if err := ctx.Err(); err != nil {
				return RebuildReport{}, err
			}
			info, statErr := os.Lstat(source)
			if os.IsNotExist(statErr) {
				continue
			}
			if statErr != nil {
				return RebuildReport{}, statErr
			}
			rel, relErr := filepath.Rel(item.ItemDir, source)
			relSlash := filepath.ToSlash(rel)
			if relErr != nil || !safeRegisteredPathStrict(item.ItemDir, relSlash) {
				return RebuildReport{}, fmt.Errorf("library: 迁移文件路径无效")
			}
			candidateDest := filepath.Join(destDir, filepath.FromSlash(relSlash))
			if _, existsErr := os.Lstat(candidateDest); existsErr == nil {
				return RebuildReport{}, fmt.Errorf("library: 目标文件已存在 (%s)", filepath.Base(candidateDest))
			}
			files = append(files, plannedFile{
				src:      source,
				relSlash: relSlash,
				wantSHA:  expectedSHA[strings.ToLower(cleanManifestRel(relSlash))],
				size:     info.Size(),
			})
			totalFiles++
			totalBytes += info.Size()
		}
		if len(files) > 0 {
			plan = append(plan, plannedItem{
				itemKey: item.ItemKey,
				itemDir: item.ItemDir,
				destDir: destDir,
				files:   files,
			})
		}
	}

	type migratedItem struct {
		itemKey string
		itemDir string
		files   []string
	}
	var migrated []migratedItem
	var copies []string
	var createdDestDirs []string
	rollback := func() {
		for _, path := range copies {
			_ = os.Remove(path)
		}
		for _, destDir := range createdDestDirs {
			removeEmptyDirsBottomUp(destDir)
			removeEmptyDirsUpToRoot(destDir, newDir)
		}
	}

	progress := CacheMigrationProgress{
		Stage:      "copying",
		TotalItems: len(plan),
		TotalFiles: totalFiles,
		TotalBytes: totalBytes,
	}
	emit(progress)

	hook := opts.OnBeforeFileCopy
	globalHook := getCacheMigrationHook()

	for _, pi := range plan {
		if err := ctx.Err(); err != nil {
			rollback()
			return RebuildReport{}, err
		}
		if err := rejectDirectoryLinks(pi.destDir); err != nil {
			rollback()
			return RebuildReport{}, err
		}
		if err := os.MkdirAll(pi.destDir, 0o700); err != nil {
			rollback()
			return RebuildReport{}, err
		}
		createdDestDirs = append(createdDestDirs, pi.destDir)

		var origForItem []string
		for _, pf := range pi.files {
			if err := ctx.Err(); err != nil {
				rollback()
				return RebuildReport{}, err
			}
			dest, resErr := ResolveItemPath(pi.destDir, pf.relSlash)
			if resErr != nil {
				rollback()
				return RebuildReport{}, resErr
			}
			if hook != nil {
				if err := hook(ctx, pf.src, dest); err != nil {
					rollback()
					return RebuildReport{}, err
				}
			}
			if globalHook != nil {
				if err := globalHook(ctx, pf.src, dest); err != nil {
					rollback()
					return RebuildReport{}, err
				}
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
				rollback()
				return RebuildReport{}, err
			}
			if _, existsErr := os.Lstat(dest); existsErr == nil {
				rollback()
				return RebuildReport{}, fmt.Errorf("library: 目标文件已存在 (%s)", filepath.Base(dest))
			}
			if err := copyFileAtomicVerifiedContext(ctx, pf.src, dest, pf.wantSHA, func(delta int64) {
				progress.CopiedBytes += delta
				if progress.TotalBytes > 0 && progress.CopiedBytes > progress.TotalBytes {
					progress.CopiedBytes = progress.TotalBytes
				}
				emit(progress)
			}); err != nil {
				rollback()
				return RebuildReport{}, err
			}
			copies = append(copies, dest)
			origForItem = append(origForItem, pf.src)
			progress.CopiedFiles++
			emit(progress)
		}
		if len(origForItem) > 0 {
			migrated = append(migrated, migratedItem{itemKey: pi.itemKey, itemDir: pi.itemDir, files: origForItem})
		}
		progress.DoneItems++
		emit(progress)
	}

	// Final cancellation check before committing settings & root ledger.
	if err := ctx.Err(); err != nil {
		rollback()
		return RebuildReport{}, err
	}

	if err := s.ChangeCacheDir(newDir, opts.Persist); err != nil {
		rollback()
		return RebuildReport{}, err
	}

	progress.Stage = "indexing"
	emit(progress)
	// Every copied file's SHA-256 was already streamed and verified in
	// copyFileAtomicVerifiedContext above; use RefreshIndex to switch SQLite
	// paths and verify presence/sizes without re-reading the entire cache from disk.
	report, err := s.RefreshIndex()
	if err != nil {
		return report, &CacheMigrationCommittedError{IndexErr: err}
	} // Original files remain recoverable on any indexing failure.

	// Clean up migrated originals; never abort mid-way, record any locked files
	// into pending-deletes.json so they are cleaned on next startup.
	progress.Stage = "cleaning"
	emit(progress)
	removeFile := getCacheMigrationRemoveHook()
	if removeFile == nil {
		removeFile = os.Remove
	}
	if opts.OnPostCommitCleanup != nil {
		opts.OnPostCommitCleanup(oldDir, newDir)
	}
	var removeErrs []error
	var leftover []pendingDeleteRecord
	deferredCount := 0
	for _, mi := range migrated {
		var failedFiles []string
		for _, path := range mi.files {
			if err := removeFile(path); err != nil && !os.IsNotExist(err) {
				failedFiles = append(failedFiles, path)
				removeErrs = append(removeErrs, err)
				deferredCount++
			}
		}
		if len(failedFiles) > 0 {
			leftover = append(leftover, pendingDeleteRecord{
				ItemKey:         mi.itemKey + ":migrated",
				ItemDir:         mi.itemDir,
				RegisteredFiles: failedFiles,
			})
		}
		removeEmptyDirsBottomUp(mi.itemDir)
		removeEmptyAuthorDirs(mi.itemDir, []string{oldDir})
	}
	if len(leftover) > 0 {
		s.mu.Lock()
		if existing, rErr := s.readPendingDeletesLocked(); rErr == nil {
			_ = s.writePendingDeletesLocked(append(existing, leftover...))
		}
		s.mu.Unlock()
	}
	if len(removeErrs) > 0 {
		return report, &CacheMigrationCommittedError{
			DeferredCleanupFiles: deferredCount,
			CleanupErr:           errors.Join(removeErrs...),
		}
	}
	if len(leftover) == 0 && oldDir != "" && !samePath(oldDir, newDir) {
		s.cleanupMigratedOldRoot(oldDir, newDir)
	}
	return report, nil
}

// removeEmptyDirsUpToRoot removes empty ancestor directories strictly below
// rootDir using os.Remove, stopping before rootDir itself or any non-empty or
// symlink directory.
func removeEmptyDirsUpToRoot(startDir, rootDir string) {
	rootClean := filepath.Clean(rootDir)
	cur := filepath.Dir(filepath.Clean(startDir))
	for {
		if cur == "" || cur == "." || samePath(cur, rootClean) {
			return
		}
		rel, err := filepath.Rel(rootClean, cur)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			return
		}
		info, err := os.Lstat(cur)
		if err != nil || !info.IsDir() || isLinkLike(info.Mode()) {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		parent := filepath.Dir(cur)
		if samePath(parent, cur) {
			return
		}
		cur = parent
	}
}

func copyFileAtomicVerifiedContext(ctx context.Context, src, dst, wantSHA string, onBytes func(int64)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	input, err := os.Open(src)
	if err != nil {
		return err
	}
	defer input.Close()

	tmp := storage.TempSiblingPath(dst)
	output, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanupTmp := func() {
		_ = output.Close()
		_ = os.Remove(tmp)
	}

	h := sha256.New()
	mw := io.MultiWriter(output, h)
	buf := make([]byte, 256*1024)
	for {
		if err := ctx.Err(); err != nil {
			cleanupTmp()
			return err
		}
		nr, rErr := input.Read(buf)
		if nr > 0 {
			nw, wErr := mw.Write(buf[:nr])
			if wErr != nil {
				cleanupTmp()
				return wErr
			}
			if nw != nr {
				cleanupTmp()
				return io.ErrShortWrite
			}
			if onBytes != nil {
				onBytes(int64(nw))
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				break
			}
			cleanupTmp()
			return rErr
		}
	}
	if err := ctx.Err(); err != nil {
		cleanupTmp()
		return err
	}
	if err := output.Sync(); err != nil {
		cleanupTmp()
		return err
	}
	if err := output.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if wantSHA != "" {
		gotSHA := hex.EncodeToString(h.Sum(nil))
		if !strings.EqualFold(gotSHA, wantSHA) {
			_ = os.Remove(tmp)
			return fmt.Errorf("library: 迁移校验和不一致 (%s)", filepath.Base(dst))
		}
	}
	if err := ctx.Err(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
