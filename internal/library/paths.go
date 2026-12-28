package library

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// samePath compares two cleaned filesystem paths using the OS's case sensitivity.
func samePath(a, b string) bool {
	ca, cb := filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

// pathKey returns a canonical map key for a filesystem path.
func pathKey(p string) string {
	c := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(c)
	}
	return c
}

// IsLinkLike reports symlinks and other reparse points. Since Go 1.23 a
// Windows directory junction reports ModeIrregular instead of ModeSymlink.
func IsLinkLike(mode os.FileMode) bool {
	return mode&(os.ModeSymlink|os.ModeIrregular) != 0
}

func isLinkLike(mode os.FileMode) bool {
	return IsLinkLike(mode)
}

// verifiedDirTTL is how long an ancestor directory found free of links is
// trusted by the read path (safeRegisteredPathRead). Showing a screen of
// thumbnails resolves dozens of files under the same ancestors; walking every
// ancestor with EvalSymlinks for each file made a page take seconds (DEC-057).
// The item directory itself, the leaf file, and all write/delete/migration/scan
// paths always check in full without using this cache (data-and-cache.md §3).
const verifiedDirTTL = 3 * time.Second

var verifiedDirs sync.Map // pathKey(dir) -> time.Time verified

var dirLinkCheckCount atomic.Int64

// DirLinkCheckCount returns the cumulative number of individual directory
// symlink/junction verification checks executed in this process.
func DirLinkCheckCount() int64 {
	return dirLinkCheckCount.Load()
}

func checkSingleDirLstat(current string) (exists bool, err error) {
	dirLinkCheckCount.Add(1)
	exists, isDir, isLink, err := inspectPathNoFollow(current)
	if err != nil {
		return false, err
	}
	if !exists {
		return false, nil
	}
	if isLink || !isDir {
		return true, fmt.Errorf("library: 保存位置含链接或非目录节点")
	}
	return true, nil
}

func checkSingleDirLink(current string) (exists bool, err error) {
	exists, err = checkSingleDirLstat(current)
	if err != nil || !exists {
		return exists, err
	}
	if err := verifyResolvedDirNotLink(current); err != nil {
		return true, err
	}
	return true, nil
}

func checkDirectoryLinks(dir string, useRecentCache bool) error {
	cleanDir := filepath.Clean(dir)
	if !filepath.IsAbs(cleanDir) {
		if abs, err := filepath.Abs(cleanDir); err == nil {
			cleanDir = abs
		}
	}
	now := time.Now()
	var walked []string
	var deepestExisting string
	for current := cleanDir; ; current = filepath.Dir(current) {
		key := pathKey(current)
		if useRecentCache {
			if at, ok := verifiedDirs.Load(key); ok && now.Sub(at.(time.Time)) < verifiedDirTTL {
				break
			}
		}
		exists, err := checkSingleDirLstat(current)
		if err != nil {
			return err
		}
		if exists {
			if deepestExisting == "" {
				deepestExisting = current
			}
			if useRecentCache {
				walked = append(walked, key)
			}
		}
		if filepath.Dir(current) == current {
			break
		}
	}
	if deepestExisting != "" {
		if err := verifyResolvedDirNotLink(deepestExisting); err != nil {
			return err
		}
	}
	for _, key := range walked {
		verifiedDirs.Store(key, now)
	}
	return nil
}

// RejectDirectoryLinks verifies that dir and all of its existing ancestors are
// real directories (no symlinks or Windows directory junctions).
func RejectDirectoryLinks(dir string) error {
	return checkDirectoryLinks(dir, false)
}

func rejectDirectoryLinks(dir string) error {
	return checkDirectoryLinks(dir, false)
}

func rejectDirectoryLinksRecent(dir string) error {
	return checkDirectoryLinks(dir, true)
}

// ValidateItemDirRead checks ancestors strictly above root via the 3-second
// read-path ancestor cache and ALWAYS checks root itself fresh via
// checkSingleDirLink (data-and-cache.md §3). Callers performing read-only
// inspection of multiple files inside the same item folder call this once per
// item and pair it with ResolveVerifiedItemPathRead instead of repeating
// EvalSymlinks / GetLongPathNameW per file. Write/delete paths must continue to
// use strict ResolveItemPath without any ancestor cache.
func ValidateItemDirRead(root string) (string, error) {
	return validateItemDirRead(root)
}

// validateItemDirRead checks ancestors above root via the recent-dir cache and
// always checks root itself fresh via checkSingleDirLink (data-and-cache.md §3).
// Callers verifying multiple files inside the same item folder call this once
// per item instead of repeating EvalSymlinks / GetLongPathNameW per file.
func validateItemDirRead(root string) (string, error) {
	root = filepath.Clean(root)
	parent := filepath.Dir(root)
	if parent != root {
		if err := rejectDirectoryLinksRecent(parent); err != nil {
			return "", err
		}
	}
	exists, err := checkSingleDirLink(root)
	if err != nil {
		return "", err
	}
	if !exists {
		return "", fmt.Errorf("library: item directory does not exist")
	}
	return root, nil
}

// Check each parent without following links. The caller inspects the leaf
// once, either for the link check alone or together with the file size.
func checkedRelativeLeaf(root, rel string) (string, bool) {
	if strings.TrimSpace(root) == "" {
		return "", false
	}
	if rel == "" || filepath.IsAbs(rel) || strings.ContainsAny(rel, "\\:\x00") {
		return "", false
	}
	current := root
	for {
		part, rest, more := strings.Cut(rel, "/")
		if part == "" || part == "." || part == ".." {
			return "", false
		}
		current = filepath.Join(current, part)
		if !more {
			return current, true
		}
		exists, _, isLink, err := inspectPathNoFollow(current)
		if err != nil || exists && isLink {
			return "", false
		}
		rel = rest
	}
}

func safeRelativeSegments(root, rel string) bool {
	full, ok := checkedRelativeLeaf(root, rel)
	if !ok {
		return false
	}
	_, _, link, err := inspectPathNoFollow(full)
	return err == nil && !link
}

func safeRegisteredPathChecked(root, rel string, allowAncestorCache bool) bool {
	root = filepath.Clean(root)
	if allowAncestorCache {
		// Cache only ancestors strictly above root; always check root itself
		// and every relative segment fresh (data-and-cache.md §3).
		if _, err := validateItemDirRead(root); err != nil {
			return false
		}
	} else {
		if rejectDirectoryLinks(root) != nil {
			return false
		}
	}
	if !safeRelativeSegments(root, rel) {
		return false
	}
	exists, isDir, isLink, err := inspectPathNoFollow(root)
	return err == nil && exists && isDir && !isLink
}

// safeRegisteredPathStrict checks root, all ancestors, and all segments without
// any TTL cache. Used for all write, delete, migration, and transfer paths.
func safeRegisteredPathStrict(root, rel string) bool {
	return safeRegisteredPathChecked(root, rel, false)
}

// safeRegisteredPathRead caches ancestor directories strictly above root for
// verifiedDirTTL while always checking root and every relative segment fresh.
func safeRegisteredPathRead(root, rel string) bool {
	return safeRegisteredPathChecked(root, rel, true)
}

// ResolveItemPath validates an item-relative path strictly (no ancestor cache)
// before a registered file is written, renamed, or removed (INV-08). The final
// file may be absent, but any symlink or junction is rejected.
func ResolveItemPath(root, rel string) (string, error) {
	if !safeRegisteredPathStrict(root, rel) {
		return "", fmt.Errorf("library: unsafe item-relative path")
	}
	return EnsureWithinRoot(root, filepath.Join(root, filepath.FromSlash(rel)))
}

// ResolveItemPathRead validates an item-relative path for read-only inspection
// using the 3-second ancestor cache strictly above root while always checking
// root itself and every relative path segment fresh (data-and-cache.md §3, INV-08).
// Write, rename, delete, and migration paths must use strict ResolveItemPath.
func ResolveItemPathRead(root, rel string) (string, error) {
	return resolveItemPathRead(root, rel)
}

func resolveItemPathRead(root, rel string) (string, error) {
	if !safeRegisteredPathRead(root, rel) {
		return "", fmt.Errorf("library: unsafe item-relative path")
	}
	return EnsureWithinRoot(root, filepath.Join(root, filepath.FromSlash(rel)))
}

// ResolveVerifiedItemPathRead validates every relative segment fresh via Lstat
// against verifiedRoot already validated by ValidateItemDirRead within the same
// read-only item inspection (data-and-cache.md §3, INV-08).
func ResolveVerifiedItemPathRead(verifiedRoot, rel string) (string, error) {
	return resolveVerifiedItemPathRead(verifiedRoot, rel)
}

// resolveVerifiedItemPathRead validates every relative segment fresh against a
// root already checked by validateItemDirRead within the same item verification.
func resolveVerifiedItemPathRead(verifiedRoot, rel string) (string, error) {
	if strings.TrimSpace(verifiedRoot) == "" {
		return "", fmt.Errorf("library: unsafe item-relative path")
	}
	if !safeRelativeSegments(verifiedRoot, rel) {
		return "", fmt.Errorf("library: unsafe item-relative path")
	}
	return EnsureWithinRoot(verifiedRoot, filepath.Join(verifiedRoot, filepath.FromSlash(rel)))
}

// MediaPath resolves and validates a whitelisted media file path belonging to key (INV-08).
// It rejects '.', '..', backslashes, colons, null bytes, unregistered filenames, and symlinks/junctions.
func (s *Store) MediaPath(key, relPath string) (string, error) {
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return "", fmt.Errorf("library: empty relative media path")
	}
	if strings.ContainsRune(relPath, 0) || strings.ContainsRune(relPath, '\\') || strings.ContainsRune(relPath, ':') {
		return "", fmt.Errorf("library: forbidden characters in media path")
	}
	if filepath.IsAbs(relPath) || strings.HasPrefix(relPath, "/") {
		return "", fmt.Errorf("library: media path must be relative")
	}
	segments := strings.Split(relPath, "/")
	for _, seg := range segments {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("library: invalid segment %q in media path", seg)
		}
	}

	// Use GetItemMetaOnly so resolving one registered path never triggers a full
	// O(M) verifyItemFiles scan over sibling files; the target itself is still
	// validated below against the manifest whitelist, Lstat, and EvalSymlinks (INV-08).
	meta, ok, err := s.GetItemMetaOnly(key)
	if err != nil {
		return "", err
	}
	if !ok || meta.ItemDir == "" {
		return "", fmt.Errorf("library: item %q not found", key)
	}

	normRel := filepath.ToSlash(filepath.Clean(filepath.FromSlash(relPath)))
	if !isRegisteredInManifest(meta, normRel) {
		return "", fmt.Errorf("library: file %q is not registered in item %q manifest", relPath, key)
	}

	fullPath, err := EnsureWithinRoot(meta.ItemDir, filepath.Join(meta.ItemDir, filepath.FromSlash(normRel)))
	if err != nil {
		return "", err
	}

	if !safeRegisteredPathRead(meta.ItemDir, relPath) {
		return "", fmt.Errorf("library: media path contains a link or invalid segment")
	}

	// Check Lstat / reparse-point attributes on meta.ItemDir and fullPath to reject symlinks/junctions.
	if err := verifyMediaTargetNoLink(meta.ItemDir, fullPath); err != nil {
		return "", err
	}
	return fullPath, nil
}
