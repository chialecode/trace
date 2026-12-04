package library

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/storage"
)

func TestReadPathHelpersCacheAncestorsAndRejectUnsafePaths(t *testing.T) {
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	postsDir := filepath.Join(cacheDir, "weibo", "51009", "posts")
	item1 := filepath.Join(postsDir, "5000000000000101")
	item2 := filepath.Join(postsDir, "5000000000000102")
	for _, dir := range []string{item1, item2} {
		if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		for i := 1; i <= 9; i++ {
			rel := filepath.Join(dir, "images", fmt.Sprintf("%02d.jpg", i))
			if err := os.WriteFile(rel, []byte("img"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Warm ancestors strictly above postsDir (the shared parent of item1 and item2).
	if err := rejectDirectoryLinksRecent(postsDir); err != nil {
		t.Fatalf("warm parent cache: %v", err)
	}

	// 1. ValidateItemDirRead + ResolveVerifiedItemPathRead performs exactly 1 dir-link
	// check per item across all 9 images (O(items) instead of O(images * path_depth)).
	before := DirLinkCheckCount()
	for _, dir := range []string{item1, item2} {
		verified, err := ValidateItemDirRead(dir)
		if err != nil {
			t.Fatalf("ValidateItemDirRead(%q): %v", dir, err)
		}
		for i := 1; i <= 9; i++ {
			rel := fmt.Sprintf("images/%02d.jpg", i)
			got, err := ResolveVerifiedItemPathRead(verified, rel)
			if err != nil {
				t.Fatalf("ResolveVerifiedItemPathRead(%q): %v", rel, err)
			}
			want := filepath.Join(filepath.Clean(dir), filepath.FromSlash(rel))
			if !samePath(got, want) {
				t.Fatalf("ResolveVerifiedItemPathRead(%q) = %q, want %q", rel, got, want)
			}
		}
	}
	if checks := DirLinkCheckCount() - before; checks != 2 {
		t.Fatalf("ValidateItemDirRead + ResolveVerifiedItemPathRead ran %d dir-link checks across 2 items x 9 images, want 2", checks)
	}

	// 2. ResolveItemPathRead checks itemDir itself fresh (1 check) while hitting the
	// 3s ancestor cache for parent directories (never walking up to drive root).
	beforeRead := DirLinkCheckCount()
	if _, err := ResolveItemPathRead(item1, "images/01.jpg"); err != nil {
		t.Fatalf("ResolveItemPathRead: %v", err)
	}
	if checks := DirLinkCheckCount() - beforeRead; checks != 1 {
		t.Fatalf("ResolveItemPathRead with warm ancestors ran %d dir-link checks, want 1", checks)
	}

	// 3. Strict ResolveItemPath remains completely uncached (walks all ancestors).
	beforeStrict := DirLinkCheckCount()
	if _, err := ResolveItemPath(item1, "images/01.jpg"); err != nil {
		t.Fatalf("ResolveItemPath: %v", err)
	}
	if checks := DirLinkCheckCount() - beforeStrict; checks <= 1 {
		t.Fatalf("strict ResolveItemPath ran only %d dir-link checks; write path must never use ancestor cache", checks)
	}

	// 4. Traversal, absolute, backslash, colon, null-byte, and empty root paths are rejected.
	verified1, err := ValidateItemDirRead(item1)
	if err != nil {
		t.Fatal(err)
	}
	badRels := []string{"", "../escape.jpg", "images/../../escape.jpg", `images\01.jpg`, "images/01:alt.jpg", "images/01\x00.jpg", "/abs.jpg"}
	for _, bad := range badRels {
		if _, err := ResolveItemPathRead(item1, bad); err == nil {
			t.Fatalf("ResolveItemPathRead accepted unsafe path %q", bad)
		}
		if _, err := ResolveVerifiedItemPathRead(verified1, bad); err == nil {
			t.Fatalf("ResolveVerifiedItemPathRead accepted unsafe path %q", bad)
		}
	}
	if _, err := ResolveVerifiedItemPathRead("", "images/01.jpg"); err == nil {
		t.Fatal("ResolveVerifiedItemPathRead accepted empty verifiedRoot")
	}

	// 5. Symlink escape inside itemDir and swapping itemDir to a symlink are rejected
	// immediately even within the 3s ancestor cache TTL (when OS permits symlink creation).
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideFile := filepath.Join(outside, "secret.jpg")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	linkInside := filepath.Join(item1, "images", "sym.jpg")
	if err := os.Symlink(outsideFile, linkInside); err == nil {
		if _, err := ResolveItemPathRead(item1, "images/sym.jpg"); err == nil {
			t.Fatal("ResolveItemPathRead accepted symlink leaf inside itemDir")
		}
		if _, err := ResolveVerifiedItemPathRead(verified1, "images/sym.jpg"); err == nil {
			t.Fatal("ResolveVerifiedItemPathRead accepted symlink leaf inside itemDir")
		}
		swapDir := filepath.Join(postsDir, "swap_symlink_item")
		if err := os.MkdirAll(swapDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := ValidateItemDirRead(swapDir); err != nil {
			t.Fatalf("ValidateItemDirRead(real swapDir): %v", err)
		}
		if err := os.Remove(swapDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, swapDir); err == nil {
			if _, err := ValidateItemDirRead(swapDir); err == nil {
				t.Fatal("ValidateItemDirRead trusted cached state after itemDir was swapped to symlink")
			}
			if _, err := ResolveItemPathRead(swapDir, "secret.jpg"); err == nil {
				t.Fatal("ResolveItemPathRead trusted cached state after itemDir was swapped to symlink")
			}
		}
	}
}

func TestStoreMediaPathSkipsSiblingScanAndPreservesSecurity(t *testing.T) {
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	store, err := OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}

	itemDir := filepath.Join(cacheDir, "weibo", "100001", "posts", "5000000000000901")
	if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	media := make([]MediaFile, 0, 20)
	for i := 1; i <= 20; i++ {
		rel := fmt.Sprintf("images/%02d.jpg", i)
		if err := os.WriteFile(filepath.Join(itemDir, filepath.FromSlash(rel)), []byte("img"), 0o600); err != nil {
			t.Fatal(err)
		}
		media = append(media, MediaFile{Role: "image", Path: rel, Bytes: 3})
	}
	// Write an unregistered file on disk inside itemDir to verify whitelist enforcement.
	if err := os.WriteFile(filepath.Join(itemDir, "images", "unregistered.jpg"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}

	saved, err := store.SaveItem(itemDir, ItemMetadata{
		Version: 1,
		ID:      "dynamic:5000000000000901",
		Site:    "weibo",
		Kind:    "dynamic",
		Status:  "complete",
		Title:   "多图 MediaPath 测试",
		Author:  ItemAuthor{Site: "weibo", UID: "100001", Name: "测试博主"},
		Media:   media,
	})
	if err != nil {
		t.Fatalf("SaveItem: %v", err)
	}

	// Warm ancestors above itemDir once so DirLinkCheckCount measures only per-call work.
	if err := rejectDirectoryLinksRecent(filepath.Dir(saved.ItemDir)); err != nil {
		t.Fatalf("warm ancestors: %v", err)
	}

	// 1. Store.MediaPath uses GetItemMetaOnly (no O(M) verifyItemFiles scan):
	// resolving one registered file runs exactly 1 dir-link check (on itemDir itself).
	before := DirLinkCheckCount()
	gotPath, err := store.MediaPath(saved.ItemKey, "images/01.jpg")
	if err != nil {
		t.Fatalf("MediaPath(images/01.jpg): %v", err)
	}
	wantPath := filepath.Join(saved.ItemDir, "images", "01.jpg")
	if !samePath(gotPath, wantPath) {
		t.Fatalf("MediaPath = %q, want %q", gotPath, wantPath)
	}
	if checks := DirLinkCheckCount() - before; checks != 1 {
		t.Fatalf("MediaPath ran %d dir-link checks, want 1 (must not call verifyItemFiles)", checks)
	}

	// 2. Removing an unrelated sibling does not affect resolving images/01.jpg,
	// whereas requesting the missing target itself fails.
	if err := os.Remove(filepath.Join(saved.ItemDir, "images", "20.jpg")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.MediaPath(saved.ItemKey, "images/01.jpg"); err != nil {
		t.Fatalf("MediaPath(images/01.jpg) failed after sibling removal: %v", err)
	}
	if _, err := store.MediaPath(saved.ItemKey, "images/20.jpg"); err == nil {
		t.Fatal("MediaPath accepted missing target images/20.jpg")
	}

	// 3. INV-08 security invariants remain strictly enforced:
	// unregistered files, traversal/forbidden chars, directories, and symlinks are rejected.
	badInputs := []string{
		"",
		"images/unregistered.jpg",
		"images",
		"../outside.jpg",
		"images/../../outside.jpg",
		`images\01.jpg`,
		"images/01:alt.jpg",
		"images/01\x00.jpg",
		"/images/01.jpg",
	}
	for _, bad := range badInputs {
		if _, err := store.MediaPath(saved.ItemKey, bad); err == nil {
			t.Fatalf("MediaPath accepted unsafe or unregistered path %q", bad)
		}
	}

	// 4. Symlink target replacement is rejected by Lstat + EvalSymlinks (when OS permits symlinks).
	outsideFile := filepath.Join(tmp, "outside.jpg")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	target2 := filepath.Join(saved.ItemDir, "images", "02.jpg")
	if err := os.Remove(target2); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, target2); err == nil {
		if _, err := store.MediaPath(saved.ItemKey, "images/02.jpg"); err == nil {
			t.Fatal("MediaPath accepted registered path replaced with symlink")
		}
	}
}
