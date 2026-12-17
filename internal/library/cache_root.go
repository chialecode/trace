package library

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

var (
	knownSiteDirNames = []string{"bilibili", "douyin", "weibo", "x"}
	errManifestFound  = errors.New("manifest found")
)

func isKnownSiteDirName(name string) bool {
	if runtime.GOOS == "windows" {
		name = strings.ToLower(name)
	}
	switch name {
	case "bilibili", "douyin", "weibo", "x":
		return true
	default:
		return false
	}
}

// isKnownKindDirForSite reports whether kindName is a standard TRACE <kind>
// directory under <root>/<site>/<author>/ (docs/design/data-and-cache.md §2.1).
func isKnownKindDirForSite(siteName, kindName string) bool {
	if runtime.GOOS == "windows" {
		siteName = strings.ToLower(siteName)
		kindName = strings.ToLower(kindName)
	}
	switch siteName {
	case "bilibili":
		switch kindName {
		case "dynamics", "videos", "lives", "forwards":
			return true
		}
	case "douyin":
		switch kindName {
		case "works", "lives":
			return true
		}
	case "weibo", "x":
		switch kindName {
		case "posts", "forwards":
			return true
		}
	}
	return false
}

func isRealNonLinkDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || isLinkLike(info.Mode()) {
		return false
	}
	exists, err := checkSingleDirLink(path)
	return err == nil && exists
}

func pathWithinRoot(root, target string) bool {
	root = filepath.Clean(strings.TrimSpace(root))
	target = filepath.Clean(strings.TrimSpace(target))
	if root == "" || root == "." || target == "" || target == "." {
		return false
	}
	_, err := EnsureWithinRoot(root, target)
	return err == nil
}

// ValidateCacheDirPath verifies dir is a clean absolute path without symlink or
// junction ancestors.
func ValidateCacheDirPath(dir string) (string, error) {
	if strings.TrimSpace(dir) == "" || !filepath.IsAbs(dir) {
		return "", fmt.Errorf("library: 保存位置必须是绝对路径")
	}
	dir = filepath.Clean(dir)
	if err := rejectDirectoryLinks(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// ChangeCacheDir prepares a writable root and its durable ledger before the
// caller persists settings. Existing files and index rows stay at their roots.
// A crash between the two writes leaves an extra browsable root, never lost data.
func (s *Store) ChangeCacheDir(dir string, persist func() error) error {
	var err error
	dir, err = ValidateCacheDirPath(dir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".trace-write-check-*")
	if err != nil {
		return err
	}
	name := f.Name()
	err = f.Close()
	removeErr := os.Remove(name)
	if err != nil || removeErr != nil {
		return errors.Join(err, removeErr)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	oldDir, oldRoots := s.cacheDir, append([]string(nil), s.extraRoots...)
	s.cacheDir = dir
	if oldDir != "" && !samePath(oldDir, dir) {
		s.extraRoots = append(s.extraRoots, oldDir)
	}
	if err := s.saveRootsLocked(); err != nil {
		s.cacheDir, s.extraRoots = oldDir, oldRoots
		return err
	}
	if persist != nil {
		if err := persist(); err != nil {
			s.cacheDir, s.extraRoots = oldDir, oldRoots
			return errors.Join(err, s.saveRootsLocked())
		}
	}
	s.mutationSeq++
	return nil
}

func (s *Store) hasExtraRootLocked(target string) bool {
	for _, r := range s.extraRoots {
		if samePath(r, target) {
			return true
		}
	}
	return false
}

func (s *Store) removeExtraRootLocked(target string) bool {
	if len(s.extraRoots) == 0 {
		return false
	}
	removed := false
	var kept []string
	for _, r := range s.extraRoots {
		if samePath(r, target) {
			removed = true
			continue
		}
		kept = append(kept, r)
	}
	s.extraRoots = kept
	return removed
}

func (s *Store) listIndexedItemDirsLocked() ([]string, error) {
	if s.db == nil {
		return nil, nil
	}
	rows, err := s.db.Query(`SELECT item_dir FROM library_items WHERE item_dir != ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var dirs []string
	for rows.Next() {
		var dir string
		if err := rows.Scan(&dir); err != nil {
			return nil, err
		}
		if clean := filepath.Clean(strings.TrimSpace(dir)); clean != "" && clean != "." {
			dirs = append(dirs, clean)
		}
	}
	return dirs, rows.Err()
}

func (s *Store) hasIndexedItemUnderRootLocked(root string) (bool, error) {
	dirs, err := s.listIndexedItemDirsLocked()
	if err != nil {
		return false, err
	}
	for _, dir := range dirs {
		if pathWithinRoot(root, dir) {
			return true, nil
		}
	}
	return false, nil
}

func hasPendingDeleteUnderRoot(root string, pending []pendingDeleteRecord) bool {
	for _, rec := range pending {
		if pathWithinRoot(root, rec.ItemDir) {
			return true
		}
		for _, f := range rec.RegisteredFiles {
			if pathWithinRoot(root, f) {
				return true
			}
		}
	}
	return false
}

// dirHasAnyManifestNonLink reports whether any manifest file (manifestName,
// default "item.json") exists anywhere under root without following symlinks
// or Windows directory junctions (INV-08), skipping root-level "watchlater".
// If root does not exist it returns (false, nil). If root or any ancestor is a
// link/non-directory or any walk error occurs, it returns a non-nil error so
// callers conservatively retain root.
func dirHasAnyManifestNonLink(root string) (bool, error) {
	return dirHasAnyManifestNonLinkWithName(root, DefaultManifestFileName)
}

func dirHasAnyManifestNonLinkWithName(root, manifestName string) (bool, error) {
	if strings.TrimSpace(manifestName) == "" {
		manifestName = DefaultManifestFileName
	}
	info, err := os.Lstat(root)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if isLinkLike(info.Mode()) || !info.IsDir() {
		return false, fmt.Errorf("library: 目录含链接或非目录节点")
	}
	if err := rejectDirectoryLinks(root); err != nil {
		return false, err
	}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if samePath(path, root) {
			return nil
		}
		if d.IsDir() && isWatchLaterRootSubdir(root, path, d.Name()) {
			return filepath.SkipDir
		}
		if !d.IsDir() && strings.EqualFold(d.Name(), manifestName) {
			return errManifestFound
		}
		if isLinkLike(d.Type()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if _, linkErr := checkSingleDirLink(path); linkErr != nil {
				return filepath.SkipDir
			}
		}
		return nil
	})
	if errors.Is(err, errManifestFound) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, nil
}

// inspectEmptyAuthorKindShell reports whether authorPath is a real non-link
// directory containing at least one entry, where EVERY entry is a strictly
// empty, real, non-link known <kind> subdirectory for siteName.
// An empty directory directly under <site>/ with zero subdirs (e.g. a user's
// <site>/custom_empty/ folder) returns (nil, false) so user folders stay safe.
func inspectEmptyAuthorKindShell(siteName, authorPath string) ([]string, bool) {
	if !isRealNonLinkDir(authorPath) {
		return nil, false
	}
	kindEntries, err := os.ReadDir(authorPath)
	if err != nil || len(kindEntries) == 0 {
		return nil, false
	}
	kindDirs := make([]string, 0, len(kindEntries))
	for _, kindEntry := range kindEntries {
		if !isKnownKindDirForSite(siteName, kindEntry.Name()) {
			return nil, false
		}
		kindPath := filepath.Join(authorPath, kindEntry.Name())
		if !isRealNonLinkDir(kindPath) {
			return nil, false
		}
		leafEntries, err := os.ReadDir(kindPath)
		if err != nil || len(leafEntries) != 0 {
			return nil, false
		}
		kindDirs = append(kindDirs, kindPath)
	}
	if len(kindDirs) == 0 {
		return nil, false
	}
	return kindDirs, true
}

// inspectEmptyMigrationShell checks whether root (already verified as a real
// non-link directory with no link ancestors) contains at least one known site
// subdirectory (bilibili/douyin/weibo/x) and EVERY entry inside root is
// strictly either:
//   - a completely empty real non-link known site directory, OR
//   - a real non-link known site directory containing ONLY real non-link
//     <author> directories where each <author> directory contains at least one
//     strictly empty real non-link known <kind> subdirectory for that site and
//     nothing else.
//
// Returns all nested shell directories in deepest-first removal order
// (<kind> -> <author> -> <site>).
func inspectEmptyMigrationShell(root string) ([]string, bool) {
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) == 0 {
		return nil, false
	}
	var kindDirs, authorDirs, siteDirs []string
	for _, entry := range entries {
		siteName := entry.Name()
		if !isKnownSiteDirName(siteName) {
			return nil, false
		}
		sitePath := filepath.Join(root, siteName)
		if !isRealNonLinkDir(sitePath) {
			return nil, false
		}
		authorEntries, err := os.ReadDir(sitePath)
		if err != nil {
			return nil, false
		}
		for _, authorEntry := range authorEntries {
			authorPath := filepath.Join(sitePath, authorEntry.Name())
			kDirs, ok := inspectEmptyAuthorKindShell(siteName, authorPath)
			if !ok {
				return nil, false
			}
			kindDirs = append(kindDirs, kDirs...)
			authorDirs = append(authorDirs, authorPath)
		}
		siteDirs = append(siteDirs, sitePath)
	}
	if len(siteDirs) == 0 {
		return nil, false
	}
	dirs := make([]string, 0, len(kindDirs)+len(authorDirs)+len(siteDirs))
	dirs = append(dirs, kindDirs...)
	dirs = append(dirs, authorDirs...)
	dirs = append(dirs, siteDirs...)
	return dirs, true
}

func removeEmptyDirNonLink(dir string) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || isLinkLike(info.Mode()) {
		return
	}
	if rejectDirectoryLinks(dir) != nil {
		return
	}
	// Strictly non-recursive os.Remove deletes dir ONLY if completely empty (INV-09).
	_ = os.Remove(dir)
}

// removeEmptyKnownSiteShellDirs removes empty known <site>/<author>/<kind>
// shells and empty known <site> subdirectories directly under root in
// deepest-first order using non-recursive os.Remove (INV-09). Any user-placed
// files, unknown folders, or empty folders without known <kind> subdirs are
// strictly preserved.
func removeEmptyKnownSiteShellDirs(root string) {
	if !isRealNonLinkDir(root) || rejectDirectoryLinks(root) != nil {
		return
	}
	for _, siteName := range knownSiteDirNames {
		sitePath := filepath.Join(root, siteName)
		if !isRealNonLinkDir(sitePath) {
			continue
		}
		if authorEntries, err := os.ReadDir(sitePath); err == nil {
			for _, authorEntry := range authorEntries {
				authorPath := filepath.Join(sitePath, authorEntry.Name())
				kindDirs, ok := inspectEmptyAuthorKindShell(siteName, authorPath)
				if !ok {
					continue
				}
				for _, kindPath := range kindDirs {
					removeEmptyDirNonLink(kindPath)
				}
				removeEmptyDirNonLink(authorPath)
			}
		}
		removeEmptyDirNonLink(sitePath)
	}
}

// cleanupMigratedOldRoot unregisters oldDir from library-roots.json first,
// then removes empty known <site>/<author>/<kind> shells, empty known <site>
// subdirs, and oldDir itself (if completely empty) after a migration finishes
// with zero leftover registered files or pending deletes. Any user-placed
// files or non-TRACE folders in oldDir are strictly preserved via non-recursive
// os.Remove (INV-09).
func (s *Store) cleanupMigratedOldRoot(oldDir, newDir string) {
	oldDir = filepath.Clean(strings.TrimSpace(oldDir))
	newDir = filepath.Clean(strings.TrimSpace(newDir))
	if oldDir == "" || oldDir == "." || samePath(oldDir, newDir) {
		return
	}

	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()

	s.mu.RLock()
	startSeq := s.mutationSeq
	if samePath(s.cacheDir, oldDir) || pathWithinRoot(oldDir, s.cacheDir) || !s.hasExtraRootLocked(oldDir) {
		s.mu.RUnlock()
		return
	}
	hasIndexed, err := s.hasIndexedItemUnderRootLocked(oldDir)
	if err != nil || hasIndexed {
		s.mu.RUnlock()
		return
	}
	pending, err := s.readPendingDeletesLocked()
	s.mu.RUnlock()
	if err != nil || hasPendingDeleteUnderRoot(oldDir, pending) {
		return
	}

	hasManifest, err := dirHasAnyManifestNonLinkWithName(oldDir, s.ManifestFileName())
	if err != nil || hasManifest {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if samePath(s.cacheDir, oldDir) || pathWithinRoot(oldDir, s.cacheDir) || !s.hasExtraRootLocked(oldDir) {
		return
	}
	if s.mutationSeq != startSeq {
		hasIndexed, err := s.hasIndexedItemUnderRootLocked(oldDir)
		if err != nil || hasIndexed {
			return
		}
		pending, err := s.readPendingDeletesLocked()
		if err != nil || hasPendingDeleteUnderRoot(oldDir, pending) {
			return
		}
		hasManifest, err := dirHasAnyManifestNonLinkWithName(oldDir, s.ManifestFileName())
		if err != nil || hasManifest {
			return
		}
	}

	// 1. Remove oldDir from extraRoots and atomically persist library-roots.json FIRST.
	//    If persistence fails, restore extraRoots and touch nothing on disk.
	prevRoots := append([]string(nil), s.extraRoots...)
	s.removeExtraRootLocked(oldDir)
	if err := s.saveRootsLocked(); err != nil {
		s.extraRoots = prevRoots
		return
	}
	s.mutationSeq++

	// 2. Remove empty known <site>/<author>/<kind> shells, empty known <site>
	//    subdirs, and oldDir itself deepest-first via non-recursive os.Remove.
	removeEmptyKnownSiteShellDirs(oldDir)
	removeEmptyDirNonLink(oldDir)
}

// PruneEmptyMigratedExtraRoots performs offline, idempotent startup self-heal
// for non-active extra library roots (never s.cacheDir) left behind after cache
// migrations or deferred pending-delete cleanup:
//   - Case 1: root no longer exists on disk (os.ErrNotExist) with zero indexed
//     items and zero pending-delete records under it -> remove from extraRoots
//     and atomically persist library-roots.json.
//   - Case 2: root is a real non-link directory containing at least one known
//     site subdirectory (bilibili/douyin/weibo/x) and strictly nothing else
//     except empty known site directories and/or empty nested
//     <site>/<author>/<kind> TRACE layout shells (0 files, 0 unknown folders,
//     0 symlinks/junctions) -> unregister root from extraRoots & atomically
//     persist library-roots.json FIRST, then remove deepest-first
//     (<kind> -> <author> -> <site> -> root) via non-recursive os.Remove (INV-09).
//
// Completely blank directories (0 subdirs), empty user folders directly inside
// <site>/ without known <kind> subdirs, directories with any user file or
// unknown subdirectory, symlink/junction roots or children, and roots with
// indexed items or pending deletes are never touched.
func (s *Store) PruneEmptyMigratedExtraRoots() (int, error) {
	s.rebuildMu.Lock()
	defer s.rebuildMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pendingDeletesDeferred {
		return 0, nil
	}

	var candidates []string
	seen := make(map[string]bool)
	for _, raw := range s.extraRoots {
		clean := filepath.Clean(strings.TrimSpace(raw))
		if clean == "" || clean == "." {
			continue
		}
		if samePath(clean, s.cacheDir) || pathWithinRoot(clean, s.cacheDir) {
			continue
		}
		k := pathKey(clean)
		if seen[k] {
			continue
		}
		seen[k] = true
		candidates = append(candidates, clean)
	}
	if len(candidates) == 0 {
		return 0, nil
	}

	indexedDirs, err := s.listIndexedItemDirsLocked()
	if err != nil {
		return 0, err
	}
	pending, err := s.readPendingDeletesLocked()
	if err != nil {
		return 0, err
	}

	pruned := 0
	for _, root := range candidates {
		hasIndexed := false
		for _, dir := range indexedDirs {
			if pathWithinRoot(root, dir) {
				hasIndexed = true
				break
			}
		}
		if hasIndexed || hasPendingDeleteUnderRoot(root, pending) {
			continue
		}

		info, statErr := os.Lstat(root)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				// Case 1: manually deleted empty extra root.
				prevRoots := append([]string(nil), s.extraRoots...)
				s.removeExtraRootLocked(root)
				if err := s.saveRootsLocked(); err != nil {
					s.extraRoots = prevRoots
					return pruned, err
				}
				s.mutationSeq++
				pruned++
			}
			continue
		}
		if isLinkLike(info.Mode()) || !info.IsDir() {
			continue
		}
		if err := rejectDirectoryLinks(root); err != nil {
			continue
		}

		// Case 2: leftover empty migration shell containing only empty known
		// <site> and/or empty <site>/<author>/<kind> shell directories.
		shellDirs, ok := inspectEmptyMigrationShell(root)
		if !ok {
			continue
		}

		// Persist library-roots.json FIRST before deleting any directory on
		// disk: a write failure leaves disk untouched for later retry, and a
		// crash after write never leaves a dangling missing root in the ledger.
		prevRoots := append([]string(nil), s.extraRoots...)
		s.removeExtraRootLocked(root)
		if err := s.saveRootsLocked(); err != nil {
			s.extraRoots = prevRoots
			return pruned, err
		}
		s.mutationSeq++
		pruned++

		// Remove deepest-first (<kind> -> <author> -> <site> -> root) via
		// non-recursive os.Remove after fresh Lstat + link check (INV-08/09).
		for _, d := range shellDirs {
			removeEmptyDirNonLink(d)
		}
		removeEmptyDirNonLink(root)
	}

	return pruned, nil
}
