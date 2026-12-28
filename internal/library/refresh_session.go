package library

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
)

// RefreshSession owns the interactive backend's watches. Migrations and
// explicit rebuilds always use an independent inventory.
type RefreshSession struct {
	mu     sync.Mutex
	store  *Store
	trees  map[string]*refreshTree
	last   *cleanRefresh
	closed atomic.Bool
}

// A clean refresh may skip the full library_items/feed_items join only when
// every item was verified, all watches are current, and SQLite is unchanged.
type cleanRefresh struct {
	roots []string
	index refreshVersion
	count int
}

type refreshVersion struct {
	seq                  uint64
	changes, dataVersion int64
}

func (s *Store) refreshVersion(seq uint64) (refreshVersion, bool) {
	// total_changes is connection-local. data_version covers other writers.
	if s.db.Stats().MaxOpenConnections != 1 {
		return refreshVersion{}, false
	}
	v := refreshVersion{seq: seq}
	err := s.db.QueryRow("SELECT total_changes(), data_version FROM pragma_data_version").Scan(&v.changes, &v.dataVersion)
	return v, err == nil
}

func (rs *RefreshSession) unchanged(last *cleanRefresh, roots []string, index refreshVersion) bool {
	if last == nil || last.index != index || !slices.Equal(last.roots, roots) {
		return false
	}
	for _, root := range roots {
		if rejectDirectoryLinks(root) != nil {
			return false
		}
		if _, clean := rs.prepare(root); !clean {
			return false
		}
	}
	return true
}

type rootChanges interface {
	changedPaths() ([]string, bool)
	close()
}

type refreshTree struct {
	watch rootChanges
	info  os.FileInfo
	dirs  map[string]directoryListing
}

func (rs *RefreshSession) Refresh(s *Store) (RebuildReport, error) {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.closed.Load() {
		return RebuildReport{}, os.ErrClosed
	}
	if rs.store != s {
		rs.prune(nil)
		rs.last = nil
		rs.store = s
		rs.trees = make(map[string]*refreshTree)
	}
	report, err := s.rebuildIndex(false, rs)
	if err != nil || report.OfflineRoots > 0 {
		rs.last = nil
		rs.prune(nil)
	}
	return report, err
}

// Close releases every queued directory notification before backend shutdown.
func (rs *RefreshSession) Close() {
	rs.closed.Store(true)
	rs.mu.Lock()
	defer rs.mu.Unlock()
	rs.prune(nil)
	rs.store = nil
	rs.last = nil
}

func (rs *RefreshSession) prune(roots []string) {
	for root, t := range rs.trees {
		if !slices.Contains(roots, root) {
			t.watch.close()
			delete(rs.trees, root)
		}
	}
}

// The bool is true only for an existing, uninterrupted watch with zero changes.
func (rs *RefreshSession) prepare(root string) (*refreshTree, bool) {
	info, err := os.Stat(root)
	if t := rs.trees[root]; t != nil {
		if err == nil && os.SameFile(t.info, info) {
			if paths, ok := t.watch.changedPaths(); ok {
				t.invalidate(root, paths)
				return t, len(paths) == 0
			}
		}
		t.watch.close()
		delete(rs.trees, root)
	}
	// Windows loads file IDs lazily. Capture the identity before the first scan.
	if err != nil || !info.IsDir() || !os.SameFile(info, info) {
		return nil, false
	}
	watch := watchRoot(root)
	if watch == nil {
		return nil, false
	}
	t := &refreshTree{watch: watch, info: info, dirs: make(map[string]directoryListing)}
	rs.trees[root] = t
	return t, false
}

// An ancestor manifest may reference files several levels down. Keep its old
// child list until rescanned: another batch can replace the entire parent
// during the SQLite snapshot, and must still be able to evict all descendants.
func (t *refreshTree) invalidate(root string, paths []string) {
	for _, rel := range paths {
		t.forgetSubtree(filepath.Join(root, rel))
		for dir := filepath.Dir(filepath.Join(root, rel)); ; dir = filepath.Dir(dir) {
			if listing, ok := t.dirs[dir]; ok {
				listing.dirty = true
				t.dirs[dir] = listing
			}
			if dir == root || dir == filepath.Dir(dir) {
				break
			}
		}
	}
}

func (t *refreshTree) forgetSubtree(dir string) {
	listing, ok := t.dirs[dir]
	if !ok {
		return
	}
	delete(t.dirs, dir)
	for _, child := range listing.children {
		t.forgetSubtree(child)
	}
}
