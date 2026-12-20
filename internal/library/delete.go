package library

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strings"

	"trace.invalid/trace/internal/storage"
)

type pendingDeleteRecord struct {
	ItemKey         string   `json:"itemKey"`
	ItemDir         string   `json:"itemDir"`
	RegisteredFiles []string `json:"registeredFiles"`
}

func (s *Store) readPendingDeletesLocked() ([]pendingDeleteRecord, error) {
	if s.pendingDeletesPath == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(s.pendingDeletesPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("library: 删除账本读取失败: %w", err)
	}
	var list []pendingDeleteRecord
	if err := jsonUnmarshal(raw, &list); err != nil {
		// Keep the original ledger in place: treating it as empty could resurrect
		// files whose deletion was already committed before a crash.
		return nil, fmt.Errorf("library: 删除账本损坏，原文件已保留: %w", err)
	}
	return list, nil
}

func (s *Store) writePendingDeletesLocked(list []pendingDeleteRecord) error {
	if s.pendingDeletesPath == "" {
		return nil
	}
	if len(list) == 0 {
		err := os.Remove(s.pendingDeletesPath)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return storage.WriteJSONAtomic(s.pendingDeletesPath, list, 0o600)
}

func canonicalPendingItemKey(raw string) string {
	k := strings.TrimSpace(raw)
	if k == "" {
		return ""
	}
	if strings.HasSuffix(k, ":migrated") {
		return k
	}
	lower := strings.ToLower(k)
	if strings.Count(k, ":") == 1 || strings.HasPrefix(lower, "live:") {
		return normalizeLookupKey("bilibili:" + k)
	}
	return normalizeLookupKey(k)
}

func relLookupKey(rel string) string {
	clean := cleanManifestRel(rel)
	if clean == "" {
		return ""
	}
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func manifestOwnedRelSet(meta ItemMetadata) map[string]bool {
	owned := make(map[string]bool)
	addRel := func(rel string) {
		if key := relLookupKey(rel); key != "" {
			owned[key] = true
		}
	}
	visitManifestFiles(meta, func(f ManifestFile) {
		addRel(f.Path)
	})
	for _, part := range meta.PendingParts {
		addRel(part)
		if meta.Kind == "live" && strings.HasPrefix(part, "part-") && strings.HasSuffix(part, ".mp4.part") {
			addRel(strings.TrimSuffix(part, ".part"))
		}
	}
	if meta.IsForwardContent() || meta.Origin != nil {
		addRel("orig.json")
	}
	return owned
}

func isRelOwnedByManifestWithName(owned map[string]bool, cleanRel, manifestName string) bool {
	if strings.TrimSpace(manifestName) == "" {
		manifestName = DefaultManifestFileName
	}
	if strings.EqualFold(cleanRel, manifestName) {
		return true
	}
	key := relLookupKey(cleanRel)
	if key == "" {
		return false
	}
	if owned[key] {
		return true
	}
	if strings.HasSuffix(strings.ToLower(cleanRel), ".part") {
		base := cleanRel[:len(cleanRel)-len(".part")]
		if baseKey := relLookupKey(base); baseKey != "" && owned[baseKey] {
			return true
		}
	}
	return false
}

func isLexicallySafeRelative(root, target string) bool {
	if _, err := EnsureWithinRoot(root, target); err != nil {
		return false
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	relSlash := filepath.ToSlash(rel)
	if relSlash == "" || relSlash == "." || filepath.IsAbs(relSlash) || strings.ContainsAny(relSlash, "\\:\x00") {
		return false
	}
	for _, part := range strings.Split(relSlash, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func removeRegisteredFileSafe(absPath string) bool {
	info, err := os.Lstat(absPath)
	if err != nil {
		return os.IsNotExist(err)
	}
	if isLinkLike(info.Mode()) || !info.Mode().IsRegular() {
		return false
	}
	if err := os.Remove(absPath); err != nil && !os.IsNotExist(err) {
		return false
	}
	return true
}

func hasValidManifestOnDiskWithName(dir, expectedCanonKey, manifestName string) bool {
	if strings.TrimSpace(manifestName) == "" {
		manifestName = DefaultManifestFileName
	}
	cleanDir := filepath.Clean(strings.TrimSpace(dir))
	if cleanDir == "" || cleanDir == "." {
		return false
	}
	if err := rejectDirectoryLinks(cleanDir); err != nil {
		return false
	}
	itemJSONPath := filepath.Join(cleanDir, manifestName)
	info, err := os.Lstat(itemJSONPath)
	if err != nil || isLinkLike(info.Mode()) || !info.Mode().IsRegular() {
		return false
	}
	raw, err := os.ReadFile(itemJSONPath)
	if err != nil {
		return false
	}
	meta, err := ParseItemMetadata(raw)
	if err != nil {
		return false
	}
	return meta.ItemKey == expectedCanonKey
}

func (s *Store) itemIndexedAtDirLocked(canonKey, rawKey, dir string) (bool, error) {
	if s.db == nil {
		return false, nil
	}
	query := func(k string) (string, bool, error) {
		if k == "" {
			return "", false, nil
		}
		var itemDir string
		err := s.db.QueryRow(`SELECT item_dir FROM library_items WHERE item_key = ?`, k).Scan(&itemDir)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return "", false, nil
			}
			return "", false, err
		}
		return itemDir, true, nil
	}
	if itemDir, ok, err := query(canonKey); err != nil {
		return false, err
	} else if ok {
		return samePath(itemDir, dir), nil
	}
	if rawKey != "" && rawKey != canonKey {
		if itemDir, ok, err := query(rawKey); err != nil {
			return false, err
		} else if ok {
			return samePath(itemDir, dir), nil
		}
	}
	return false, nil
}

func (s *Store) itemIndexedAtOtherDirLocked(canonKey, excludedDir string) (string, bool, error) {
	if s.db == nil || canonKey == "" {
		return "", false, nil
	}
	var itemDir string
	err := s.db.QueryRow(`SELECT item_dir FROM library_items WHERE item_key = ?`, canonKey).Scan(&itemDir)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", false, nil
		}
		return "", false, err
	}
	if strings.TrimSpace(itemDir) == "" || samePath(itemDir, excludedDir) {
		return "", false, nil
	}
	return filepath.Clean(itemDir), true, nil
}

// CleanupPendingDeletes reconciles pending-deletes.json against on-disk item.json
// truth and clears any deferred startup cleanup flag on success.
func (s *Store) CleanupPendingDeletes() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.cleanupPendingDeletesLocked(); err != nil {
		return err
	}
	s.pendingDeletesDeferred = false
	return nil
}

func (s *Store) cleanupPendingDeletesLocked() error {
	pending, err := s.readPendingDeletesLocked()
	if err != nil {
		return err
	}
	if len(pending) == 0 {
		return nil
	}
	manifestName := s.ManifestFileName()
	roots := s.allRootsLocked()
	var remaining []pendingDeleteRecord
	for _, rec := range pending {
		cleanDir := filepath.Clean(strings.TrimSpace(rec.ItemDir))
		if cleanDir == "" || cleanDir == "." {
			remaining = append(remaining, rec)
			continue
		}
		validRoot := false
		for _, root := range roots {
			if _, err := EnsureWithinRoot(root, cleanDir); err == nil && !samePath(root, cleanDir) {
				validRoot = true
				break
			}
		}
		if !validRoot {
			remaining = append(remaining, rec)
			continue
		}
		if err := rejectDirectoryLinks(cleanDir); err != nil {
			// Symlink/junction or stat failure: conservatively retain and do not touch disk.
			remaining = append(remaining, rec)
			continue
		}
		dirInfo, dirErr := os.Lstat(cleanDir)
		if dirErr != nil {
			if os.IsNotExist(dirErr) {
				var unsafeFiles []string
				for _, f := range rec.RegisteredFiles {
					if !isLexicallySafeRelative(cleanDir, f) {
						unsafeFiles = append(unsafeFiles, f)
					}
				}
				if len(unsafeFiles) > 0 {
					remaining = append(remaining, pendingDeleteRecord{
						ItemKey:         rec.ItemKey,
						ItemDir:         rec.ItemDir,
						RegisteredFiles: unsafeFiles,
					})
					continue
				}
				removeEmptyAuthorDirs(cleanDir, roots)
				continue
			}
			remaining = append(remaining, rec)
			continue
		}
		if isLinkLike(dirInfo.Mode()) || !dirInfo.IsDir() {
			remaining = append(remaining, rec)
			continue
		}

		recCanonKey := canonicalPendingItemKey(rec.ItemKey)
		isMigrated := strings.HasSuffix(recCanonKey, ":migrated")

		// Judge re-cached status by on-disk manifest truth first so an empty or
		// recovered SQLite DB never causes re-cached files to be deleted (#296).
		itemJSONPath := filepath.Join(cleanDir, manifestName)
		manifestInfo, statErr := os.Lstat(itemJSONPath)
		switch {
		case statErr == nil:
			if isLinkLike(manifestInfo.Mode()) || !manifestInfo.Mode().IsRegular() {
				// Uncertain item.json (symlink or non-regular): retain record, delete nothing.
				remaining = append(remaining, rec)
				continue
			}
			raw, readErr := os.ReadFile(itemJSONPath)
			if readErr != nil {
				// Unreadable item.json: conservatively retain record, delete nothing.
				remaining = append(remaining, rec)
				continue
			}
			diskMeta, parseErr := ParseItemMetadata(raw)
			if parseErr != nil {
				// Corrupt/unparseable item.json: conservatively retain record, delete nothing.
				remaining = append(remaining, rec)
				continue
			}

			if isMigrated {
				baseKey := canonicalPendingItemKey(strings.TrimSuffix(recCanonKey, ":migrated"))
				otherDir, ok, dbErr := s.itemIndexedAtOtherDirLocked(baseKey, cleanDir)
				if dbErr != nil {
					return dbErr
				}
				if !ok || diskMeta.ItemKey != baseKey || !hasValidManifestOnDiskWithName(otherDir, baseKey, manifestName) {
					remaining = append(remaining, rec)
					continue
				}
				// Confirmed migrated copy lives at otherDir; proceed to clean oldDir leftovers.
			} else {
				if recCanonKey == "" || diskMeta.ItemKey != recCanonKey {
					// Different or invalid item key in the same folder: uncertain ownership,
					// conservatively retain record and do not delete disk files.
					remaining = append(remaining, rec)
					continue
				}
				owned := manifestOwnedRelSet(diskMeta)
				var leftoverFiles []string
				deletedAny := false
				for _, f := range rec.RegisteredFiles {
					rel, relErr := filepath.Rel(cleanDir, f)
					relSlash := filepath.ToSlash(rel)
					if relErr != nil || !safeRegisteredPathStrict(cleanDir, relSlash) {
						leftoverFiles = append(leftoverFiles, f)
						continue
					}
					cleanRel := cleanManifestRel(relSlash)
					if isRelOwnedByManifestWithName(owned, cleanRel, manifestName) {
						// File is registered in the re-cached manifest (or is the manifest itself):
						// never delete it and drop it from the pending-delete list.
						continue
					}
					if !removeRegisteredFileSafe(f) {
						leftoverFiles = append(leftoverFiles, f)
					} else {
						deletedAny = true
					}
				}
				if deletedAny {
					removeEmptyDirsBottomUp(cleanDir)
				}
				if len(leftoverFiles) > 0 {
					remaining = append(remaining, pendingDeleteRecord{
						ItemKey:         rec.ItemKey,
						ItemDir:         rec.ItemDir,
						RegisteredFiles: leftoverFiles,
					})
				}
				continue
			}
		case os.IsNotExist(statErr):
			// No item.json on disk in cleanDir. Still guard if library.db indexes
			// this exact item at this exact cleanDir (e.g. remote allowMovedFiles).
			if !isMigrated && recCanonKey != "" {
				indexedSameDir, dbErr := s.itemIndexedAtDirLocked(recCanonKey, rec.ItemKey, cleanDir)
				if dbErr != nil {
					return dbErr
				}
				if indexedSameDir {
					continue
				}
			}
		default:
			// Non-NotExist stat error (permission/I/O): uncertain, retain record and touch nothing.
			remaining = append(remaining, rec)
			continue
		}

		var leftoverFiles []string
		for _, f := range rec.RegisteredFiles {
			rel, relErr := filepath.Rel(cleanDir, f)
			relSlash := filepath.ToSlash(rel)
			if relErr != nil || !safeRegisteredPathStrict(cleanDir, relSlash) {
				leftoverFiles = append(leftoverFiles, f)
				continue
			}
			if !removeRegisteredFileSafe(f) {
				leftoverFiles = append(leftoverFiles, f)
			}
		}
		removeEmptyDirsBottomUp(cleanDir)
		removeEmptyAuthorDirs(cleanDir, roots)
		if len(leftoverFiles) > 0 {
			remaining = append(remaining, pendingDeleteRecord{
				ItemKey:         rec.ItemKey,
				ItemDir:         rec.ItemDir,
				RegisteredFiles: leftoverFiles,
			})
		}
	}
	return s.writePendingDeletesLocked(remaining)
}

// PlanDelete computes the exact DeletePlan for an item without modifying disk or DB (FR-LIB-003, INV-09).
func (s *Store) PlanDelete(itemKey string) (DeletePlan, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	plan, _, err := s.planDeleteBatchLocked([]string{itemKey})
	return plan, err
}

// PlanDeleteBatch computes the exact DeletePlan for multiple items as a single
// batch without modifying disk or DB (FR-LIB-003, INV-09, DEC-083).
// Shared referenced videos are evaluated excluding the entire selected batch:
// if every referencing dynamic is in the batch (and the video was not directly
// cached), the video is included in the deletion plan; if any unselected
// dynamic still references it or it was directly cached, it is preserved.
func (s *Store) PlanDeleteBatch(itemKeys []string) (DeletePlan, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	plan, _, err := s.planDeleteBatchLocked(itemKeys)
	return plan, err
}

func (s *Store) planDeleteBatchLocked(itemKeys []string) (DeletePlan, []ItemMetadata, error) {
	var targets []ItemMetadata
	selectedSet := make(map[string]bool, len(itemKeys))
	for _, rawKey := range itemKeys {
		k := strings.TrimSpace(rawKey)
		if k == "" {
			continue
		}
		meta, ok, err := s.getItemLocked(k)
		if err != nil {
			return DeletePlan{}, nil, err
		}
		if !ok {
			return DeletePlan{}, nil, fmt.Errorf("library: item %q not found", k)
		}
		if meta.Status == "recording" {
			return DeletePlan{}, nil, fmt.Errorf("library: 正在录制的直播条目不能删除，请先停止录制")
		}
		if selectedSet[meta.ItemKey] {
			continue
		}
		selectedSet[meta.ItemKey] = true
		targets = append(targets, meta)
	}
	if len(targets) == 0 {
		return DeletePlan{}, nil, fmt.Errorf("library: 请先选择要删除的条目")
	}

	plan := DeletePlan{
		TargetKey:  targets[0].ItemKey,
		TargetKeys: make([]string, 0, len(targets)),
		ItemKeys:   make([]string, 0, len(targets)),
	}
	itemsToDelete := make([]ItemMetadata, 0, len(targets))
	seenDeleteItems := make(map[string]bool, len(targets))
	for _, meta := range targets {
		plan.TargetKeys = append(plan.TargetKeys, meta.ItemKey)
		plan.ItemKeys = append(plan.ItemKeys, meta.ItemKey)
		itemsToDelete = append(itemsToDelete, meta)
		seenDeleteItems[meta.ItemKey] = true
	}

	// If deleting dynamic items that reference videos, check whether each referenced
	// video has any reference OUTSIDE the entire selected batch or was directly cached.
	seenPreservedShared := make(map[string]bool)
	for _, meta := range targets {
		if meta.Kind != "dynamic" || len(meta.Videos) == 0 {
			continue
		}
		for _, vid := range meta.Videos {
			vidKey := CanonicalItemKey(meta.Site, "video", vid)
			if seenDeleteItems[vidKey] || seenPreservedShared[vidKey] {
				continue
			}
			vMeta, vOk, err := s.getItemLocked(vidKey)
			if err != nil {
				return DeletePlan{}, nil, fmt.Errorf("library: check referenced video %s: %w", vidKey, err)
			}
			if !vOk {
				continue
			}
			hasExternalRef, err := s.hasRefOutsideBatchLocked(vidKey, selectedSet)
			if err != nil {
				return DeletePlan{}, nil, fmt.Errorf("library: check shared refs for %s: %w", vidKey, err)
			}
			if hasExternalRef || vMeta.DirectCached {
				seenPreservedShared[vidKey] = true
				plan.PreservedSharedVideos = append(plan.PreservedSharedVideos, vidKey)
			} else {
				if vMeta.Status == "recording" {
					return DeletePlan{}, nil, fmt.Errorf("library: 正在录制的直播条目不能删除，请先停止录制")
				}
				seenDeleteItems[vidKey] = true
				plan.ItemKeys = append(plan.ItemKeys, vidKey)
				itemsToDelete = append(itemsToDelete, vMeta)
			}
		}
	}

	manifestName := s.ManifestFileName()
	seenFiles := make(map[string]bool)
	seenUserFiles := make(map[string]bool)
	for _, it := range itemsToDelete {
		regFiles, userFiles := collectRegisteredAndUserFilesWithManifest(it, manifestName)
		for _, f := range regFiles {
			fk := pathKey(f)
			if !seenFiles[fk] {
				seenFiles[fk] = true
				plan.RegisteredFiles = append(plan.RegisteredFiles, f)
			}
		}
		for _, uf := range userFiles {
			uKey := pathKey(it.ItemDir) + "\x00" + uf
			if !seenUserFiles[uKey] {
				seenUserFiles[uKey] = true
				plan.PreservedUserFiles = append(plan.PreservedUserFiles, uf)
			}
		}
	}
	return plan, itemsToDelete, nil
}

func (s *Store) hasRefOutsideBatchLocked(toKey string, selectedSet map[string]bool) (bool, error) {
	rows, err := s.db.Query(`SELECT from_key FROM item_refs WHERE to_key = ?`, toKey)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var fromKey string
		if err := rows.Scan(&fromKey); err != nil {
			return false, err
		}
		if !selectedSet[fromKey] {
			return true, nil
		}
	}
	return false, rows.Err()
}

func collectRegisteredAndUserFiles(meta ItemMetadata) (registeredAbs []string, userRel []string) {
	return collectRegisteredAndUserFilesWithManifest(meta, DefaultManifestFileName)
}

func collectRegisteredAndUserFilesWithManifest(meta ItemMetadata, manifestName string) (registeredAbs []string, userRel []string) {
	if strings.TrimSpace(manifestName) == "" {
		manifestName = DefaultManifestFileName
	}
	manifestLower := strings.ToLower(manifestName)
	if meta.ItemDir == "" {
		return nil, nil
	}
	itemDir := filepath.Clean(meta.ItemDir)
	// knownRel tracks all safe TRACE-owned relative paths (even if absent on disk)
	// so WalkDir never misclassifies them or their companion *.part files as user files.
	// addedRel tracks existing regular files already included in registeredAbs.
	knownRel := make(map[string]bool)
	addedRel := make(map[string]bool)
	addExistingRel := func(rel string, deferItemJSON bool) {
		rel = strings.TrimSpace(rel)
		if rel == "" {
			return
		}
		if !safeRegisteredPathStrict(itemDir, rel) {
			return
		}
		cleanRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(rel)))
		norm := strings.ToLower(cleanRel)
		if deferItemJSON && norm == manifestLower {
			return
		}
		knownRel[norm] = true
		if addedRel[norm] {
			return
		}
		abs := filepath.Join(itemDir, filepath.FromSlash(cleanRel))
		info, err := os.Lstat(abs)
		if err != nil || isLinkLike(info.Mode()) || !info.Mode().IsRegular() {
			return
		}
		addedRel[norm] = true
		registeredAbs = append(registeredAbs, abs)
	}

	visitManifestFiles(meta, func(f ManifestFile) {
		addExistingRel(f.Path, true)
	})
	for _, part := range meta.PendingParts {
		addExistingRel(part, true)
		if meta.Kind == "live" && strings.HasPrefix(part, "part-") && strings.HasSuffix(part, ".mp4.part") {
			// Both names are reserved before recording starts. A crash after the
			// final rename can leave the MP4 present before its media row is saved.
			addExistingRel(strings.TrimSuffix(part, ".part"), true)
		}
	}
	addExistingRel("orig.json", true)

	// Scan itemDir for *.part files (which belong to TRACE) and user-owned files (which MUST be preserved).
	// Never traverse symlinks or Windows directory junctions (INV-08/09).
	if rejectDirectoryLinks(itemDir) == nil {
		_ = filepath.WalkDir(itemDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if isLinkLike(d.Type()) {
				if d.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			rel, rErr := filepath.Rel(itemDir, path)
			if rErr != nil {
				return nil
			}
			relSlash := filepath.ToSlash(rel)
			norm := strings.ToLower(relSlash)
			if norm == manifestLower {
				return nil
			}
			if strings.HasSuffix(norm, ".part") && knownRel[strings.TrimSuffix(norm, ".part")] {
				addExistingRel(relSlash, true)
				return nil
			}
			if !knownRel[norm] {
				userRel = append(userRel, relSlash)
			}
			return nil
		})
	}

	// Manifest file is always deleted last among registered files.
	addExistingRel(manifestName, false)
	return registeredAbs, userRel
}

// Delete executes PlanDelete: removes only registered files and empty directories, never recursive RemoveAll (INV-09).
func (s *Store) Delete(itemKey string) (DeletePlan, error) {
	return s.deleteBatchWithPlan([]string{itemKey}, true)
}

// DeleteItem removes an item from the index and optionally deletes its registered files from disk (INV-09).
// It NEVER calls os.RemoveAll on the item directory; user-placed files are strictly preserved.
func (s *Store) DeleteItem(itemKey string, deleteFiles bool) error {
	_, err := s.deleteBatchWithPlan([]string{itemKey}, deleteFiles)
	return err
}

// DeleteBatch removes multiple items as a single atomic index transaction and
// optionally deletes their registered files from disk (FR-LIB-003, INV-09, DEC-083).
// It NEVER calls os.RemoveAll on any directory; non-TRACE user files are strictly preserved.
func (s *Store) DeleteBatch(itemKeys []string, deleteFiles bool) (DeletePlan, error) {
	return s.deleteBatchWithPlan(itemKeys, deleteFiles)
}

func collectUniqueItemDirs(items []ItemMetadata) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	dirs := make([]string, 0, len(items))
	for _, m := range items {
		if m.ItemDir == "" {
			continue
		}
		clean := filepath.Clean(m.ItemDir)
		k := pathKey(clean)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		dirs = append(dirs, clean)
	}
	return dirs
}

func dirKeySetContainsAll(superset, subset []string) bool {
	if len(subset) == 0 {
		return true
	}
	have := make(map[string]struct{}, len(superset))
	for _, d := range superset {
		have[pathKey(d)] = struct{}{}
	}
	for _, d := range subset {
		if _, ok := have[pathKey(d)]; !ok {
			return false
		}
	}
	return true
}

func mergeDirLists(a, b []string) []string {
	out := make([]string, 0, len(a)+len(b))
	seen := make(map[string]struct{}, len(a)+len(b))
	for _, d := range a {
		k := pathKey(d)
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, d)
		}
	}
	for _, d := range b {
		k := pathKey(d)
		if _, ok := seen[k]; !ok {
			seen[k] = struct{}{}
			out = append(out, d)
		}
	}
	return out
}

func (s *Store) deleteBatchWithPlan(itemKeys []string, deleteFiles bool) (DeletePlan, error) {
	return s.deleteChecked(itemKeys, deleteFiles, nil, nil)
}

// DeleteAfterSnapshot rejects changes since confirmation or the text copy.
func (s *Store) DeleteAfterSnapshot(expected DeletePlan, snapshot ItemMetadata) (DeletePlan, error) {
	return s.deleteChecked([]string{snapshot.ItemKey}, true, &expected, &snapshot)
}

func (s *Store) deleteChecked(itemKeys []string, deleteFiles bool, expected *DeletePlan, snapshot *ItemMetadata) (DeletePlan, error) {
	// Acquire per-itemDir locks in sorted order strictly BEFORE s.mu.Lock() so
	// Delete never races with an in-flight saveItem writing item.json on disk.
	var (
		resPlan      DeletePlan
		deletedItems []ItemMetadata
		callbacks    []func(ItemMetadata, bool)
		committed    bool
		delErr       error
		lockedDirs   []string
	)
	s.mu.RLock()
	_, previewItems, err := s.planDeleteBatchLocked(itemKeys)
	s.mu.RUnlock()
	if err != nil {
		return DeletePlan{}, err
	}
	lockedDirs = collectUniqueItemDirs(previewItems)

	for {
		unlockDirs := s.lockItemDirs(lockedDirs)

		s.mu.Lock()
		plan, itemsToDelete, err := s.planDeleteBatchLocked(itemKeys)
		if err != nil {
			s.mu.Unlock()
			unlockDirs()
			return DeletePlan{}, err
		}
		actualDirs := collectUniqueItemDirs(itemsToDelete)
		if !dirKeySetContainsAll(lockedDirs, actualDirs) {
			lockedDirs = mergeDirLists(lockedDirs, actualDirs)
			s.mu.Unlock()
			unlockDirs()
			continue
		}
		if expected != nil && (!slices.Equal(plan.ItemKeys, expected.ItemKeys) || !slices.Equal(plan.RegisteredFiles, expected.RegisteredFiles) || !reflect.DeepEqual(itemsToDelete[0], *snapshot)) {
			s.mu.Unlock()
			unlockDirs()
			return DeletePlan{}, fmt.Errorf("条目已变化，请刷新后重新确认")
		}
		resPlan, committed, delErr = s.executeDeleteBatchLocked(plan, itemsToDelete, deleteFiles)
		deletedItems = itemsToDelete
		callbacks = slices.Clone(s.onDeleted)
		s.mu.Unlock()
		unlockDirs()
		break
	}
	if committed && len(callbacks) > 0 && len(deletedItems) > 0 {
		for _, m := range deletedItems {
			for _, fn := range callbacks {
				fn(m, deleteFiles)
			}
		}
	}
	return resPlan, delErr
}

func (s *Store) executeDeleteBatchLocked(plan DeletePlan, itemsToDelete []ItemMetadata, deleteFiles bool) (DeletePlan, bool, error) {
	var itemDirs []string
	seenDirs := make(map[string]bool, len(itemsToDelete))
	for _, m := range itemsToDelete {
		if m.ItemDir != "" {
			clean := filepath.Clean(m.ItemDir)
			if !seenDirs[clean] {
				seenDirs[clean] = true
				itemDirs = append(itemDirs, clean)
			}
		}
	}

	// 1. Write pending-deletes.json before deleting files (data-and-cache.md §2.8).
	if deleteFiles && len(plan.RegisteredFiles) > 0 {
		pending, err := s.readPendingDeletesLocked()
		if err != nil {
			return DeletePlan{}, false, err
		}
		manifestName := s.ManifestFileName()
		for _, m := range itemsToDelete {
			regFiles, _ := collectRegisteredAndUserFilesWithManifest(m, manifestName)
			pending = append(pending, pendingDeleteRecord{
				ItemKey:         m.ItemKey,
				ItemDir:         m.ItemDir,
				RegisteredFiles: regFiles,
			})
		}
		if err := s.writePendingDeletesLocked(pending); err != nil {
			return DeletePlan{}, false, err
		}
	}

	// 2. Remove from index and references.
	tx, err := s.db.Begin()
	if err != nil {
		return DeletePlan{}, false, err
	}
	defer tx.Rollback()
	for _, k := range plan.ItemKeys {
		if _, err := tx.Exec(`DELETE FROM library_items WHERE item_key = ?`, k); err != nil {
			return DeletePlan{}, false, err
		}
		if _, err := tx.Exec(`DELETE FROM item_refs WHERE from_key = ? OR to_key = ?`, k, k); err != nil {
			return DeletePlan{}, false, err
		}
		if _, err := tx.Exec(`UPDATE feed_items SET cached = 0, cache_status = '', item_key = '' WHERE item_key = ?`, k); err != nil {
			return DeletePlan{}, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return DeletePlan{}, false, err
	}
	s.mutationSeq++
	s.catalogSeq++

	// 3. Delete only registered files one by one, then remove empty directories bottom-up (NEVER os.RemoveAll).
	if deleteFiles {
		allRemoved := true
		var removeErrors []error
		for _, f := range plan.RegisteredFiles {
			if rErr := os.Remove(f); rErr != nil && !os.IsNotExist(rErr) {
				allRemoved = false
				removeErrors = append(removeErrors, rErr)
			}
		}
		roots := s.allRootsLocked()
		for _, dir := range itemDirs {
			removeEmptyDirsBottomUp(dir)
			removeEmptyAuthorDirs(dir, roots)
		}
		if allRemoved {
			// Clear completed keys from pending-deletes.json.
			pending, err := s.readPendingDeletesLocked()
			if err != nil {
				return plan, true, err
			}
			doneSet := make(map[string]bool, len(plan.ItemKeys))
			for _, k := range plan.ItemKeys {
				doneSet[k] = true
			}
			var rem []pendingDeleteRecord
			for _, p := range pending {
				if !doneSet[p.ItemKey] {
					rem = append(rem, p)
				}
			}
			if err := s.writePendingDeletesLocked(rem); err != nil {
				return plan, true, err
			}
		}
		if !allRemoved {
			return plan, true, errors.Join(removeErrors...)
		}
	}

	return plan, true, nil
}

// removeEmptyDirsBottomUp removes empty subdirectories (such as images/) and the item directory itself
// ONLY if they are completely empty and not symlinks/junctions (using os.Remove, never os.RemoveAll).
func removeEmptyDirsBottomUp(itemDir string) {
	itemDir = filepath.Clean(itemDir)
	if itemDir == "" || itemDir == "." {
		return
	}
	if info, err := os.Lstat(itemDir); err != nil || !info.IsDir() || isLinkLike(info.Mode()) {
		return
	}
	var dirs []string
	_ = filepath.WalkDir(itemDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if isLinkLike(d.Type()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, path)
		}
		return nil
	})
	// Sort deepest paths first.
	sort.Slice(dirs, func(i, j int) bool {
		return len(dirs[i]) > len(dirs[j])
	})
	for _, d := range dirs {
		info, err := os.Lstat(d)
		if err != nil || !info.IsDir() || isLinkLike(info.Mode()) {
			continue
		}
		entries, err := os.ReadDir(d)
		if err == nil && len(entries) == 0 {
			_ = os.Remove(d)
		}
	}
}

// removeEmptyAuthorDirs removes the now-empty kind folder (videos/, works/…)
// and author folder above a deleted item, so deleting a creator's last item
// leaves no empty folders. It only climbs inside a library root, never removes
// the root or its site folder (<root>/bilibili), and uses os.Remove, which
// fails on any folder that still has files.
func removeEmptyAuthorDirs(itemDir string, roots []string) {
	itemDir = filepath.Clean(itemDir)
	for _, root := range roots {
		root = filepath.Clean(root)
		rel, err := filepath.Rel(root, itemDir)
		if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			continue
		}
		// <site>/<author>/<kind>/<item>: remove <kind>, then <author>.
		depth := len(strings.Split(filepath.ToSlash(rel), "/"))
		dir := filepath.Dir(itemDir)
		for depth--; depth >= 2; depth-- {
			if info, err := os.Lstat(dir); err != nil || !info.IsDir() || isLinkLike(info.Mode()) {
				return
			}
			if os.Remove(dir) != nil {
				return
			}
			dir = filepath.Dir(dir)
		}
		return
	}
}
