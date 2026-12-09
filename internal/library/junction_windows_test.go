//go:build windows

package library

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/chialecode/trace/internal/storage"
)

// Windows junctions report ModeIrregular rather than ModeSymlink. A
// registered file reached through one must never be served or deleted (INV-08/09).
func TestJunctionInsideItemIsNeitherServedNorDeleted(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()
	cacheDir := filepath.Join(tmp, "cache")
	store, err := OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}

	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(outside, "01.jpg")
	if err := os.WriteFile(victim, []byte("user image"), 0o600); err != nil {
		t.Fatal(err)
	}
	itemDir := filepath.Join(cacheDir, "bilibili", "1001", "dynamics", "900")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(itemDir, "images"), outside)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot create junction: %v %s", err, out)
	}
	if info, err := os.Lstat(filepath.Join(itemDir, "images")); err != nil || info.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("fixture must be a junction reported without ModeSymlink: %v %v", info, err)
	}

	if _, err := store.SaveItem(itemDir, ItemMetadata{
		Version: 1, ID: "900", Site: "bilibili", Kind: "dynamic", Status: "complete",
		Author: ItemAuthor{Mid: 1001, Name: "UP"},
		Media:  []MediaFile{{Role: "image", Path: "images/01.jpg"}},
	}); err != nil {
		t.Fatalf("SaveItem: %v", err)
	}
	key := "bilibili:dynamic:900"
	if _, err := store.MediaPath(key, "images/01.jpg"); err == nil {
		t.Fatal("MediaPath served a file through a junction")
	}
	if _, err := ResolveItemPath(itemDir, "images/01.jpg"); err == nil {
		t.Fatal("ResolveItemPath accepted a path through a junction")
	}
	if _, err := ResolveItemPathRead(itemDir, "images/01.jpg"); err == nil {
		t.Fatal("ResolveItemPathRead accepted a path through a junction")
	}
	if verified, vErr := ValidateItemDirRead(itemDir); vErr == nil {
		if _, err := ResolveVerifiedItemPathRead(verified, "images/01.jpg"); err == nil {
			t.Fatal("ResolveVerifiedItemPathRead accepted a path through a junction")
		}
	}
	plan, err := store.PlanDelete(key)
	if err != nil {
		t.Fatalf("PlanDelete: %v", err)
	}
	for _, f := range plan.RegisteredFiles {
		if filepath.Base(filepath.Dir(f)) == "images" {
			t.Fatalf("delete plan reaches through junction: %s", f)
		}
	}
	if err := store.DeleteItem(key, true); err != nil {
		t.Fatalf("DeleteItem: %v", err)
	}
	if data, err := os.ReadFile(victim); err != nil || string(data) != "user image" {
		t.Fatalf("file behind junction was removed or changed: %q %v", data, err)
	}
}

func TestRebuildAndAddRootIgnoreWindowsJunction(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()
	cacheDir := filepath.Join(tmp, "cache")
	store, err := OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(tmp, "outside")
	if err := os.MkdirAll(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	// Put a non-TRACE item.json outside: if WalkDir traversed the junction,
	// RebuildIndex would rename it via BackupCorruptFile!
	outsideJSON := filepath.Join(outside, "item.json")
	if err := os.WriteFile(outsideJSON, []byte(`{"not":"trace"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	junc := filepath.Join(cacheDir, "linked_outside")
	cmd := exec.Command("cmd", "/c", "mklink", "/J", junc, outside)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Skipf("cannot create junction: %v %s", err, out)
	}

	rep, err := store.RebuildIndex()
	if err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	if rep.Scanned != 0 || len(rep.CorruptBackedUp) != 0 {
		t.Fatalf("RebuildIndex traversed junction: %+v", rep)
	}
	if _, err := os.Stat(outsideJSON); err != nil {
		t.Fatalf("outside item.json was touched through junction: %v", err)
	}

	// AddLibraryRoot must also skip junctions inside the scanned root.
	addRep, err := store.AddLibraryRoot(cacheDir)
	if err != nil {
		t.Fatalf("AddLibraryRoot: %v", err)
	}
	if addRep.Scanned != 0 {
		t.Fatalf("AddLibraryRoot traversed junction: %+v", addRep)
	}
	// Direct junction as root must be rejected.
	if _, err := store.AddLibraryRoot(junc); err == nil {
		t.Fatal("AddLibraryRoot accepted a junction root")
	}

	// Swapping an itemDir to a junction within the 3s read-cache TTL must be
	// caught immediately by ResolveItemPath (no TTL cache on writes/deletes).
	swapDir := filepath.Join(cacheDir, "swap_item")
	if err := os.MkdirAll(swapDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if !safeRegisteredPathRead(swapDir, "a.mp4") {
		t.Fatal("expected real swapDir to pass read check")
	}
	if err := os.Remove(swapDir); err != nil {
		t.Fatal(err)
	}
	cmd2 := exec.Command("cmd", "/c", "mklink", "/J", swapDir, outside)
	cmd2.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Skipf("cannot create second junction: %v %s", err, out)
	}
	if _, err := ResolveItemPath(swapDir, "a.mp4"); err == nil {
		t.Fatal("ResolveItemPath trusted cached dir after swap to junction")
	}
	if _, err := ValidateItemDirRead(swapDir); err == nil {
		t.Fatal("ValidateItemDirRead cached itemDir itself after swap to junction")
	}
	if _, err := ResolveItemPathRead(swapDir, "a.mp4"); err == nil {
		t.Fatal("ResolveItemPathRead cached itemDir itself after swap to junction")
	}
	if safeRegisteredPathRead(swapDir, "a.mp4") {
		t.Fatal("safeRegisteredPathRead cached itemDir itself after swap to junction")
	}
}

func TestPruneEmptyMigratedExtraRootsSkipsWindowsJunctions(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	activeDir := filepath.Join(tmp, "active-cache")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Extra root itself is a junction pointing to a real empty migration shell.
	juncRootTarget := filepath.Join(tmp, "target-shell")
	if err := os.MkdirAll(filepath.Join(juncRootTarget, "bilibili"), 0o700); err != nil {
		t.Fatal(err)
	}
	juncRoot := filepath.Join(tmp, "junction-extra-root")
	cmd1 := exec.Command("cmd", "/c", "mklink", "/J", juncRoot, juncRootTarget)
	cmd1.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd1.CombinedOutput(); err != nil {
		t.Skipf("cannot create junction: %v %s", err, out)
	}

	// 2. Real extra root whose bilibili subdir is a junction pointing to an empty dir.
	realRootWithSiteJunc := filepath.Join(tmp, "root-with-site-junction")
	if err := os.MkdirAll(realRootWithSiteJunc, 0o700); err != nil {
		t.Fatal(err)
	}
	siteJuncTarget := filepath.Join(tmp, "target-empty-site")
	if err := os.MkdirAll(siteJuncTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	siteJunc := filepath.Join(realRootWithSiteJunc, "bilibili")
	cmd2 := exec.Command("cmd", "/c", "mklink", "/J", siteJunc, siteJuncTarget)
	cmd2.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Skipf("cannot create site junction: %v %s", err, out)
	}

	writeRootsLedgerFixture(t, tmp, []string{activeDir, juncRoot, realRootWithSiteJunc})

	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store, err := OpenWithDataDir(db, activeDir, tmp)
	if err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}
	pruned, err := store.PruneEmptyMigratedExtraRoots()
	if err != nil || pruned != 0 {
		t.Fatalf("PruneEmptyMigratedExtraRoots = (%d, %v), want (0, nil)", pruned, err)
	}
	if _, err := os.Stat(filepath.Join(juncRootTarget, "bilibili")); err != nil {
		t.Fatalf("junction root target was modified: %v", err)
	}
	if _, err := os.Lstat(juncRoot); err != nil {
		t.Fatalf("junction root itself was removed: %v", err)
	}
	if _, err := os.Lstat(siteJunc); err != nil {
		t.Fatalf("site junction was removed: %v", err)
	}
	if _, err := os.Stat(siteJuncTarget); err != nil {
		t.Fatalf("site junction target was modified: %v", err)
	}
}

func TestPruneAndMigrationSkipNestedAuthorAndKindWindowsJunctions(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	activeDir := filepath.Join(tmp, "active-cache")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// 1. Extra root with a junction at the <author> level pointing to a real dir containing empty lives/.
	authorJuncTarget := filepath.Join(tmp, "target-author-with-lives")
	if err := os.MkdirAll(filepath.Join(authorJuncTarget, "lives"), 0o700); err != nil {
		t.Fatal(err)
	}
	rootWithAuthorJunc := filepath.Join(tmp, "root-with-author-junction")
	if err := os.MkdirAll(filepath.Join(rootWithAuthorJunc, "bilibili"), 0o700); err != nil {
		t.Fatal(err)
	}
	authorJunc := filepath.Join(rootWithAuthorJunc, "bilibili", "95001")
	cmd1 := exec.Command("cmd", "/c", "mklink", "/J", authorJunc, authorJuncTarget)
	cmd1.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd1.CombinedOutput(); err != nil {
		t.Skipf("cannot create author junction: %v %s", err, out)
	}

	// 2. Extra root with a junction at the <kind> level (<site>/<author>/lives -> empty target).
	kindJuncTarget := filepath.Join(tmp, "target-kind-empty")
	if err := os.MkdirAll(kindJuncTarget, 0o700); err != nil {
		t.Fatal(err)
	}
	rootWithKindJunc := filepath.Join(tmp, "root-with-kind-junction")
	if err := os.MkdirAll(filepath.Join(rootWithKindJunc, "bilibili", "95002"), 0o700); err != nil {
		t.Fatal(err)
	}
	kindJunc := filepath.Join(rootWithKindJunc, "bilibili", "95002", "lives")
	cmd2 := exec.Command("cmd", "/c", "mklink", "/J", kindJunc, kindJuncTarget)
	cmd2.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd2.CombinedOutput(); err != nil {
		t.Skipf("cannot create kind junction: %v %s", err, out)
	}

	writeRootsLedgerFixture(t, tmp, []string{activeDir, rootWithAuthorJunc, rootWithKindJunc})

	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store, err := OpenWithDataDir(db, activeDir, tmp)
	if err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}

	// Startup self-heal must skip both roots and never follow or remove either junction/target.
	pruned, err := store.PruneEmptyMigratedExtraRoots()
	if err != nil || pruned != 0 {
		t.Fatalf("PruneEmptyMigratedExtraRoots = (%d, %v), want (0, nil)", pruned, err)
	}
	if _, err := os.Lstat(authorJunc); err != nil {
		t.Fatalf("author junction was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(authorJuncTarget, "lives")); err != nil {
		t.Fatalf("author junction target lives/ was modified: %v", err)
	}
	if _, err := os.Lstat(kindJunc); err != nil {
		t.Fatalf("kind junction was removed: %v", err)
	}
	if _, err := os.Stat(kindJuncTarget); err != nil {
		t.Fatalf("kind junction target was modified: %v", err)
	}

	// End-to-end MigrateCacheDirContext(moveExisting=true) must also never follow
	// or delete nested <author>/<kind> junctions or their targets.
	migOld := filepath.Join(tmp, "mig-old-with-junctions")
	migNew := filepath.Join(tmp, "mig-new-dest")
	dbMig, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "mig-junc.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dbMig.Close()
	migStore, err := OpenWithDataDir(dbMig, migOld, filepath.Join(tmp, "mig-data"))
	if err != nil {
		t.Fatalf("OpenWithDataDir mig: %v", err)
	}
	vidDir := filepath.Join(migOld, "bilibili", "1001", "videos", "BV1juncMig01")
	if err := os.MkdirAll(vidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vidDir, "P01.mp4"), []byte("synthetic-mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := migStore.SaveItem(vidDir, ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1juncMig01", Status: "complete",
		Author: ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成UP"},
		Media:  []MediaFile{{Role: "video", Path: "P01.mp4"}},
		Parts:  []VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
	}); err != nil {
		t.Fatalf("SaveItem: %v", err)
	}
	migAuthorJunc := filepath.Join(migOld, "bilibili", "95011")
	cmd3 := exec.Command("cmd", "/c", "mklink", "/J", migAuthorJunc, authorJuncTarget)
	cmd3.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd3.CombinedOutput(); err != nil {
		t.Skipf("cannot create migration author junction: %v %s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(migOld, "bilibili", "95012"), 0o700); err != nil {
		t.Fatal(err)
	}
	migKindJunc := filepath.Join(migOld, "bilibili", "95012", "lives")
	cmd4 := exec.Command("cmd", "/c", "mklink", "/J", migKindJunc, kindJuncTarget)
	cmd4.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	if out, err := cmd4.CombinedOutput(); err != nil {
		t.Skipf("cannot create migration kind junction: %v %s", err, out)
	}

	if _, err := migStore.MigrateCacheDir(migNew, true); err != nil {
		t.Fatalf("MigrateCacheDir: %v", err)
	}
	if _, err := os.Lstat(migAuthorJunc); err != nil {
		t.Fatalf("migration deleted author junction: %v", err)
	}
	if _, err := os.Stat(filepath.Join(authorJuncTarget, "lives")); err != nil {
		t.Fatalf("migration touched author junction target lives/: %v", err)
	}
	if _, err := os.Lstat(migKindJunc); err != nil {
		t.Fatalf("migration deleted kind junction: %v", err)
	}
	if _, err := os.Stat(kindJuncTarget); err != nil {
		t.Fatalf("migration touched kind junction target: %v", err)
	}
}
