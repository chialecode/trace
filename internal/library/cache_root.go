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

// dirHasAnyManifestNonLink reports whether any item.json exists anywhere under
// root without following symlinks or Windows directory junctions (INV-08).
// If root does not exist it returns (false, nil). If root or any ancestor is a
// link/non-directory or any walk error occurs, it returns a non-nil error so
// callers conservatively retain root.
func dirHasAnyManifestNonLink(root string) (bool, error) {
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
		if strings.EqualFold(d.Name(), "item.json") {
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

// inspectEmptyMigrationShell checks whether root (already verified as a real
// non-link directory) contains at least one known site subdirectory
// (bilibili/douyin/weibo/x) and EVERY entry inside root is strictly a
// completely empty, non-link known site subdirectory.
func inspectEmptyMigrationShell(root string) ([]string, bool) {
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) == 0 {
		return nil, false
	}
	siteDirs := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !isKnownSiteDirName(entry.Name()) {
			return nil, false
		}
		sitePath := filepath.Join(root, entry.Name())
		info, err := os.Lstat(sitePath)
		if err != nil || isLinkLike(info.Mode()) || !info.IsDir() {
			return nil, false
		}
		if _, err := checkSingleDirLink(sitePath); err != nil {
			return nil, false
		}
		subEntries, err := os.ReadDir(sitePath)
		if err != nil || len(subEntries) != 0 {
			return nil, false
		}
		siteDirs = append(siteDirs, sitePath)
	}
	if len(siteDirs) == 0 {
		return nil, false
	}
	return siteDirs, true
}

func removeEmptyKnownSiteDirs(root string) {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || isLinkLike(info.Mode()) {
		return
	}
	if rejectDirectoryLinks(root) != nil {
		return
	}
	for _, siteName := range knownSiteDirNames {
		sitePath := filepath.Join(root, siteName)
		sInfo, sErr := os.Lstat(sitePath)
		if sErr != nil || !sInfo.IsDir() || isLinkLike(sInfo.Mode()) {
			continue
		}
		if _, linkErr := checkSingleDirLink(sitePath); linkErr != nil {
			continue
		}
		// Non-recursive os.Remove removes only if completely empty, preserving
		// any user-placed files or subdirectories (INV-09).
		_ = os.Remove(sitePath)
	}
}

func removeDirIfEmptyNonLink(dir string) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || isLinkLike(info.Mode()) {
		return
	}
	if rejectDirectoryLinks(dir) != nil {
		return
	}
	// Non-recursive os.Remove removes dir only if completely empty (INV-09).
	_ = os.Remove(dir)
}

// cleanupMigratedOldRoot removes empty known site subdirs, unregisters oldDir
// from library-roots.json, and removes oldDir if completely empty after a
// migration finishes with zero leftover registered files or pending deletes.
// Any user-placed files in oldDir or its subdirectories are strictly preserved
// via non-recursive os.Remove (INV-09).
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

	hasManifest, err := dirHasAnyManifestNonLink(oldDir)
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
		hasManifest, err := dirHasAnyManifestNonLink(oldDir)
		if err != nil || hasManifest {
			return
		}
	}

	// 1. Remove any completely empty known site subdirectories directly under oldDir.
	removeEmptyKnownSiteDirs(oldDir)

	// 2. Remove oldDir from extraRoots and persist library-roots.json FIRST.
	//    If persistence fails, restore extraRoots and do NOT delete oldDir on disk.
	prevRoots := append([]string(nil), s.extraRoots...)
	s.removeExtraRootLocked(oldDir)
	if err := s.saveRootsLocked(); err != nil {
		s.extraRoots = prevRoots
		return
	}
	s.mutationSeq++

	// 3. Remove oldDir itself only if completely empty and non-link.
	removeDirIfEmptyNonLink(oldDir)
}

// PruneEmptyMigratedExtraRoots performs offline, idempotent startup self-heal
// for non-active extra library roots (never s.cacheDir) left behind after cache
// migrations or deferred pending-delete cleanup:
//   - Case 1: root no longer exists on disk (os.ErrNotExist) with zero indexed
//     items and zero pending-delete records under it -> remove from extraRoots
//     and atomically persist library-roots.json.
//   - Case 2: root is a real non-link directory containing at least one known
//     site subdirectory (bilibili/douyin/weibo/x) and strictly nothing else
//     (every entry is a completely empty non-link known site subdirectory) ->
//     remove the empty site subdirectories via os.Remove, unregister root from
//     extraRoots & persist library-roots.json FIRST, then remove root via
//     non-recursive os.Remove (INV-09).
//
// Completely blank directories (0 subdirs), directories with any user file or
// unknown subdirectory, symlink/junction roots, and roots with indexed items or
// pending deletes are never touched.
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

		// Case 2: leftover empty migration shell containing only empty known site subdirs.
		emptySiteDirs, ok := inspectEmptyMigrationShell(root)
		if !ok {
			continue
		}

		siteRemoveFailed := false
		for _, sitePath := range emptySiteDirs {
			sInfo, sErr := os.Lstat(sitePath)
			if sErr != nil {
				if os.IsNotExist(sErr) {
					continue
				}
				siteRemoveFailed = true
				break
			}
			if isLinkLike(sInfo.Mode()) || !sInfo.IsDir() {
				siteRemoveFailed = true
				break
			}
			if _, linkErr := checkSingleDirLink(sitePath); linkErr != nil {
				siteRemoveFailed = true
				break
			}
			if rErr := os.Remove(sitePath); rErr != nil && !os.IsNotExist(rErr) {
				siteRemoveFailed = true
				break
			}
		}
		if siteRemoveFailed {
			continue
		}

		prevRoots := append([]string(nil), s.extraRoots...)
		s.removeExtraRootLocked(root)
		if err := s.saveRootsLocked(); err != nil {
			s.extraRoots = prevRoots
			return pruned, err
		}
		s.mutationSeq++
		pruned++

		removeDirIfEmptyNonLink(root)
	}

	return pruned, nil
}
