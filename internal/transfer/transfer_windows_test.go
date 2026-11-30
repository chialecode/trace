//go:build windows

package transfer

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/storage"
	"golang.org/x/sys/windows"
)

func TestPathsOverlapWindowsCaseShortPathAndJunction(t *testing.T) {
	ctx := context.Background()
	lib := newLib(t)
	it := localItem(t, lib, "bilibili/1001_UP/videos/BVwinovlp", video("BVwinovlp", "Windows重叠校验"),
		file{path: "P01.mp4", role: "video", data: []byte("p1")})
	cacheDir := lib.CacheDir()

	t.Run("case_variation", func(t *testing.T) {
		upperNested := filepath.Join(strings.ToUpper(cacheDir), "A", "B", "C")
		lowerNested := filepath.Join(strings.ToLower(cacheDir), "a", "b", "c")
		for _, cand := range []string{upperNested, lowerNested} {
			if !pathsOverlap(cand, cacheDir) || !pathsOverlap(cacheDir, cand) {
				t.Fatalf("pathsOverlap failed for case-varied path %q vs %q", cand, cacheDir)
			}
			if _, err := Export(ctx, []library.ItemMetadata{it}, lib, cand, nil); err == nil {
				t.Fatalf("Export accepted case-varied overlapping destination %q", cand)
			}
		}

		// Both sides non-existent below an existing ancestor, differing in case.
		tmp := t.TempDir()
		a := filepath.Join(strings.ToUpper(tmp), "NonExist", "Sub")
		b := filepath.Join(strings.ToLower(tmp), "nonexist", "sub", "deep")
		if !pathsOverlap(a, b) || !pathsOverlap(b, a) {
			t.Fatalf("pathsOverlap failed for non-existent case-varied paths %q vs %q", a, b)
		}
	})

	t.Run("short_path", func(t *testing.T) {
		tmp := t.TempDir()
		longBase := filepath.Join(tmp, "a long directory name for short path overlap")
		longCache := filepath.Join(longBase, "cache")
		if err := os.MkdirAll(longCache, 0o700); err != nil {
			t.Fatal(err)
		}
		in, err := windows.UTF16PtrFromString(longCache)
		if err != nil {
			t.Fatal(err)
		}
		buf := make([]uint16, windows.MAX_LONG_PATH)
		n, err := windows.GetShortPathName(in, &buf[0], uint32(len(buf)))
		if err != nil || n == 0 {
			t.Skipf("no short path: %v", err)
		}
		shortCache := windows.UTF16ToString(buf[:n])
		if strings.EqualFold(shortCache, longCache) {
			t.Skip("8.3 names are disabled on this volume")
		}

		// Reproduce the exact Windows CI failure: CacheDir uses a short path
		// (e.g. RUNNER~1) and dest is a non-existent subdir under that short path.
		shortNested := filepath.Join(shortCache, "a", "b", "c")
		longNested := filepath.Join(longCache, "a", "b", "c")
		if !pathsOverlap(shortNested, shortCache) || !pathsOverlap(shortCache, shortNested) {
			t.Fatalf("pathsOverlap failed for short-path non-existent subdir %q vs %q", shortNested, shortCache)
		}
		if !pathsOverlap(shortNested, longCache) || !pathsOverlap(longNested, shortCache) {
			t.Fatalf("pathsOverlap failed for mixed short/long non-existent subdirs")
		}
		sibling := filepath.Join(filepath.Dir(shortCache), "cache-export")
		if pathsOverlap(sibling, longCache) || pathsOverlap(sibling, shortCache) {
			t.Fatalf("pathsOverlap falsely matched sibling %q against %q", sibling, longCache)
		}

		db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "short-library.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		shortLib, err := library.OpenWithDataDir(db, shortCache, tmp)
		if err != nil {
			t.Fatal(err)
		}
		shortItem := localItem(t, shortLib, "bilibili/1001_UP/videos/BVshort", video("BVshort", "短路径"),
			file{path: "P01.mp4", role: "video", data: []byte("p1")})
		if _, err := Export(ctx, []library.ItemMetadata{shortItem}, shortLib, shortNested, nil); err == nil {
			t.Fatalf("Export accepted non-existent subdir %q of short-path CacheDir %q", shortNested, shortCache)
		}
		if _, err := os.Stat(filepath.Join(shortCache, "a")); !os.IsNotExist(err) {
			t.Fatalf("Export created directory under short-path CacheDir despite overlap rejection: %v", err)
		}
	})

	t.Run("junction_ancestor", func(t *testing.T) {
		junction := filepath.Join(t.TempDir(), "cache-junction")
		cmd := exec.Command("cmd", "/c", "mklink", "/J", junction, cacheDir)
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Skipf("cannot create junction: %v %s", err, out)
		}
		viaJunction := filepath.Join(junction, "a", "b", "c")
		if _, err := Export(ctx, []library.ItemMetadata{it}, lib, viaJunction, nil); err == nil {
			t.Fatalf("Export accepted non-existent subdir %q under junction to CacheDir", viaJunction)
		}
		if _, err := os.Stat(filepath.Join(cacheDir, "a")); !os.IsNotExist(err) {
			t.Fatalf("Export created directory under CacheDir via junction: %v", err)
		}
	})
}
