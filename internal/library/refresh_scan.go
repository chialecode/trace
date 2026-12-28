package library

import (
	"hash/maphash"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"

	"trace.invalid/trace/internal/storage"
)

// Only flat item directories can be certified by one directory listing. Changes
// to the SQLite projection (including feed repairs) independently invalidate it.
var refreshSeed = maphash.MakeSeed()

type refreshStamp struct {
	key              string
	directory, index uint64
}

type manifestCandidate struct {
	path      string
	signature uint64
}

type directoryListing struct {
	children  []string
	manifests []manifestCandidate
	dirty     bool
	err       error
}

func listLibraryDir(root, dir, manifest string, quick bool) directoryListing {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// An author directory may disappear between listing its parent and opening it.
		if dir != root && os.IsNotExist(err) {
			return directoryListing{}
		}
		return directoryListing{err: err}
	}
	var out directoryListing
	for _, entry := range entries {
		if isLinkLike(entry.Type()) {
			quick = false
			continue
		}
		name := entry.Name()
		if entry.IsDir() {
			quick = false
			path := filepath.Join(dir, name)
			if !storage.IsTempName(name) && !isWatchLaterRootSubdir(root, path, name) {
				out.children = append(out.children, path)
			}
		} else if strings.EqualFold(name, manifest) {
			out.manifests = append(out.manifests, manifestCandidate{path: filepath.Join(dir, name)})
		}
	}
	if quick && len(out.manifests) == 1 {
		sig := maphash.String(refreshSeed, dir)
		for _, entry := range entries {
			info, err := entry.Info()
			if err != nil || !info.Mode().IsRegular() {
				return out
			}
			sig = maphash.Comparable(refreshSeed, struct {
				prev        uint64
				name        string
				size, mtime int64
			}{sig, entry.Name(), info.Size(), info.ModTime().UnixNano()})
		}
		out.manifests[0].signature = sig
	}
	return out
}

// Read one directory at a time to avoid competing seeks on spinning disks.
// Keep breadth-first order for duplicate item keys.
func walkLibrary(root, manifest string, quick bool, session *RefreshSession, visit func(manifestCandidate) error) error {
	var tree *refreshTree
	if session != nil {
		tree, _ = session.prepare(root)
	}
	dirs := []string{root}
	for len(dirs) > 0 {
		if session != nil && session.closed.Load() {
			return os.ErrClosed
		}
		dir := dirs[0]
		dirs = dirs[1:]
		var listing directoryListing
		var cached bool
		if tree != nil {
			listing, cached = tree.dirs[dir]
		}
		if !cached || listing.dirty {
			listing = listLibraryDir(root, dir, manifest, quick && tree == nil)
			if listing.err != nil {
				return listing.err
			}
			if tree != nil {
				// Invalidated with this listing, including nested media changes.
				for i := range listing.manifests {
					listing.manifests[i].signature = rand.Uint64()
				}
				tree.dirs[dir] = listing
			}
		}
		dirs = append(dirs, listing.children...)
		for _, candidate := range listing.manifests {
			if err := visit(candidate); err != nil {
				return err
			}
		}
	}
	return nil
}
