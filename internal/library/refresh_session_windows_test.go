package library

import (
	"os"
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

func TestRefreshSessionTracksNestedMediaAndIndex(t *testing.T) {
	s, root := openSavePerfStore(t)
	var rs RefreshSession
	defer rs.Close()
	save := func(id string) ItemMetadata {
		dir := filepath.Join(root, "bilibili", "1", "dynamics", id)
		testutil.NoError(t, os.MkdirAll(filepath.Join(dir, "images"), 0700))
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, "images", "1.jpg"), []byte("demo"), 0600))
		item, err := s.SaveItem(dir, ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "dynamic", ID: id, Title: id,
			Author: ItemAuthor{Mid: 1, Name: "合成作者"},
			Media:  []MediaFile{{Path: "images/1.jpg", Role: "image"}},
		})
		testutil.NoError(t, err)
		return item
	}
	a, b := save("101"), save("102")
	refresh := func() RebuildReport {
		t.Helper()
		rep, err := rs.Refresh(s)
		testutil.NoError(t, err)
		return rep
	}
	if rep := refresh(); rep.Indexed != 2 || rep.Changed || rs.last == nil {
		t.Fatalf("expected reusable baseline: %+v", rep)
	}
	original := rs.last
	if rep := refresh(); rep.Changed || rs.last != original {
		t.Fatalf("unchanged scan discarded baseline: %+v", rep)
	}
	manifest := filepath.Join(b.ItemDir, DefaultManifestFileName)
	stamp := s.refreshCache[manifest]
	if stamp.directory == 0 {
		t.Fatal("missing stamp for nested media")
	}
	file := filepath.Join(a.ItemDir, "images", "1.jpg")
	testutil.NoError(t, os.Remove(file))
	if rep := refresh(); len(rep.NewlyMissing) != 1 || rep.NewlyMissing[0].ItemKey != a.ItemKey || s.refreshCache[manifest] != stamp {
		t.Fatalf("wrong dirty subtree: %+v", rep)
	}
	testutil.NoError(t, os.WriteFile(file, []byte("demo"), 0600))
	if rep := refresh(); !rep.Changed || rep.MissingFiles != 0 {
		t.Fatalf("restored: %+v", rep)
	}
	refresh()
	if rs.last == nil {
		t.Fatal("restored items did not converge")
	}
	_, err := s.db.Exec("UPDATE feed_items SET cached=0 WHERE feed_key=?", b.ItemKey)
	testutil.NoError(t, err)
	if rep := refresh(); !rep.Changed {
		t.Fatal("ignored database-only change")
	}
	refresh()
	// Rename a populated directory, then replace it in the same batch.
	moved := filepath.Join(filepath.Dir(a.ItemDir), "moved")
	testutil.NoError(t, os.Rename(a.ItemDir, moved))
	testutil.NoError(t, os.Rename(moved, a.ItemDir))
	testutil.NoError(t, os.WriteFile(file, []byte("different size"), 0600))
	if rep := refresh(); len(rep.NewlyMissing) != 1 {
		t.Fatalf("missed replacement: %+v", rep)
	}
	testutil.NoError(t, os.RemoveAll(b.ItemDir))
	if rep := refresh(); len(rep.Removed) != 1 || rep.Removed[0].ItemKey != b.ItemKey {
		t.Fatalf("removed: %+v", rep)
	}
	testutil.NoError(t, os.Rename(root, root+"-offline"))
	if _, err := rs.Refresh(s); err == nil || len(rs.trees) != 0 {
		t.Fatal("offline root kept an active snapshot")
	}
	if _, ok, err := s.GetItemMetaOnly(a.ItemKey); err != nil || !ok {
		t.Fatalf("lost offline item: %v", err)
	}
}

func TestRefreshSessionRestartsAfterNotificationLoss(t *testing.T) {
	s, root := openSavePerfStore(t)
	var rs RefreshSession
	defer rs.Close()
	_, err := rs.Refresh(s)
	testutil.NoError(t, err)
	tree := rs.trees[root]
	if tree == nil {
		t.Fatal("no watch on local volume")
	}
	// Simulate lost changes by replacing the watch with a failed reader.
	tree.watch.close()
	tree.watch = lostChanges{}
	dir := filepath.Join(root, "added")
	testutil.NoError(t, os.MkdirAll(dir, 0700))
	testutil.NoError(t, os.WriteFile(filepath.Join(dir, DefaultManifestFileName), []byte("invalid"), 0600))
	rep, err := rs.Refresh(s)
	testutil.NoError(t, err)
	if len(rep.CorruptBackedUp) != 1 || rs.trees[root] == tree {
		t.Fatalf("failed to rediscover after overflow: %+v", rep)
	}
}

func TestRefreshSessionReplacedParentDuringSnapshot(t *testing.T) {
	s, root := openSavePerfStore(t)
	var rs RefreshSession
	defer rs.Close()
	parent := filepath.Join(root, "author")
	replacement := filepath.Join(filepath.Dir(root), "new")
	for _, name := range []string{filepath.Join(parent, "x"), filepath.Join(parent, "y"), filepath.Join(replacement, "y")} {
		testutil.NoError(t, os.MkdirAll(name, 0700))
	}
	testutil.NoError(t, os.WriteFile(filepath.Join(replacement, "y", DefaultManifestFileName), []byte("invalid"), 0600))
	_, err := rs.Refresh(s)
	testutil.NoError(t, err)
	testutil.NoError(t, os.WriteFile(filepath.Join(parent, "x", "note"), []byte("first"), 0600))
	s.onRebuildWalk = func() {
		testutil.NoError(t, os.Rename(parent, filepath.Join(filepath.Dir(root), "old")))
		testutil.NoError(t, os.Rename(replacement, parent))
	}
	rep, err := rs.Refresh(s)
	testutil.NoError(t, err)
	if len(rep.CorruptBackedUp) != 1 {
		t.Fatalf("missed new manifest in replaced subtree: %+v", rep)
	}
}

func TestRefreshSessionCanceledScanRetainsOldIndex(t *testing.T) {
	s, root := openSavePerfStore(t)
	var rs RefreshSession
	defer rs.Close()
	dir := filepath.Join(root, "gone")
	testutil.NoError(t, os.MkdirAll(dir, 0700))
	item, err := s.SaveItem(dir, ItemMetadata{Version: 1, Site: "bilibili", Kind: "dynamic", ID: "201", Title: "合成条目", Author: ItemAuthor{Mid: 1, Name: "合成作者"}})
	testutil.NoError(t, err)
	testutil.NoError(t, os.RemoveAll(dir))
	s.onRebuildWalk = func() { rs.closed.Store(true) }
	if _, err = rs.Refresh(s); err != os.ErrClosed || len(rs.trees) != 0 {
		t.Fatalf("cancel: %v", err)
	}
	if _, ok, err := s.GetItemMetaOnly(item.ItemKey); err != nil || !ok {
		t.Fatalf("lost index on cancel: %v", err)
	}
}

type lostChanges struct{}

func (lostChanges) changedPaths() ([]string, bool) { return nil, false }
func (lostChanges) close()                         {}
