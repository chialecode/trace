package library

import (
	"os"
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/testutil"
)

// The media library's "刷新": files deleted in Explorer are reported once —
// a deleted folder leaves the index, a deleted file marks its item — and a
// second refresh with nothing new reports nothing.
func TestRefreshIndexReportsFilesDeletedOutsideTrace(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	testutil.NoError(t, err)
	defer db.Close()
	cacheDir := filepath.Join(tmp, "cache")
	store, err := OpenWithDataDir(db, cacheDir, tmp)
	testutil.NoError(t, err)
	save := func(id, title string, files ...string) string {
		dir := filepath.Join(cacheDir, "bilibili", "1_UP", id)
		testutil.NoError(t, os.MkdirAll(dir, 0o700))
		var media []MediaFile
		for _, f := range files {
			testutil.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte("data-"+f), 0o600))
			media = append(media, MediaFile{Role: "image", Path: f})
		}
		if _, err := store.SaveItem(dir, ItemMetadata{Version: 1, ID: "dynamic:" + id, Site: "bilibili", Kind: "dynamic", Title: title, PubTs: 1700000000, Author: ItemAuthor{Mid: 1, Name: "UP"}, Media: media}); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	save("100", "保留的动态", "a.jpg")
	gone := save("200", "整个删掉的动态", "b.jpg")
	partly := save("300", "删了一张图的动态", "c.jpg", "d.jpg")

	if warm, err := store.RefreshIndex(); err != nil || len(warm.Removed) != 0 {
		t.Fatalf("warm refresh %v: %+v", err, warm)
	}
	testutil.NoError(t, os.RemoveAll(gone))
	testutil.NoError(t, os.Remove(filepath.Join(partly, "d.jpg")))
	rep, err := store.RefreshIndex()
	testutil.NoError(t, err)
	if len(rep.Removed) != 1 || rep.Removed[0].Title != "整个删掉的动态" || rep.Removed[0].ItemDir != filepath.Clean(gone) {
		t.Fatalf("removed = %+v", rep.Removed)
	}
	if len(rep.NewlyMissing) != 1 || rep.NewlyMissing[0].Title != "删了一张图的动态" || len(rep.NewlyMissing[0].Files) != 1 || rep.NewlyMissing[0].Files[0] != "d.jpg" {
		t.Fatalf("newly missing = %+v", rep.NewlyMissing)
	}
	if _, ok, _ := store.GetItem(CanonicalItemKey("bilibili", "dynamic", "200")); ok {
		t.Fatal("the deleted folder's item is still indexed")
	}
	if meta, ok, _ := store.GetItem(CanonicalItemKey("bilibili", "dynamic", "300")); !ok || meta.Status != "missing_files" {
		t.Fatalf("partly deleted item: %+v %v", meta.Status, ok)
	}

	again, err := store.RefreshIndex()
	if err != nil || len(again.Removed) != 0 || len(again.NewlyMissing) != 0 {
		t.Fatalf("second refresh reported again: %+v %v", again, err)
	}

	// A disconnected volume must never make the entire library look deleted.
	testutil.NoError(t, os.Rename(cacheDir, cacheDir+"-offline"))
	if _, err := store.RefreshIndex(); err == nil {
		t.Fatal("unavailable library root was recreated")
	}
	if _, ok, err := store.GetItemMetaOnly(CanonicalItemKey("bilibili", "dynamic", "100")); err != nil || !ok {
		t.Fatal("lost index on unavailable volume")
	}
	cacheDir = filepath.Join(tmp, "new-cache")
	testutil.NoError(t, store.SetCacheDir(cacheDir))
	deleted := save("400", "新位置的动态", "e.jpg")
	testutil.NoError(t, os.RemoveAll(deleted))
	rep, err = store.RefreshIndex()
	if err != nil || rep.OfflineRoots != 1 || len(rep.Removed) != 1 || rep.Removed[0].ItemDir != deleted {
		t.Fatalf("refresh with offline historical root: %+v %v", rep, err)
	}
}
