package library

import (
	"hash/maphash"
	"os"
	"path/filepath"
	"strings"
	"sync"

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

// Limit both outstanding I/O and buffered directory entries. Consume in stable
// order even if workers finish in a different order (duplicate item keys).
func walkLibrary(root, manifest string, quick bool, visit func(manifestCandidate) error) error {
	dirs := []string{root}
	for len(dirs) > 0 {
		batch := dirs[:min(128, len(dirs))]
		dirs = dirs[len(batch):]
		results := make([]directoryListing, len(batch))
		var wg sync.WaitGroup
		workers := min(6, len(batch))
		for w := range workers {
			wg.Go(func() {
				for i := w; i < len(batch); i += workers {
					results[i] = listLibraryDir(root, batch[i], manifest, quick)
				}
			})
		}
		wg.Wait()
		for _, listing := range results {
			if listing.err != nil {
				return listing.err
			}
			dirs = append(dirs, listing.children...)
			for _, candidate := range listing.manifests {
				if err := visit(candidate); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
