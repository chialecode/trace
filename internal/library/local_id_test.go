package library

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
)

func TestIsSyntheticLocalIDAndFeedUpgradeExclusions(t *testing.T) {
	t.Parallel()
	trueCases := []string{
		"legacy_a1b2c3d4e5f6",
		"LEGACY_0001",
		"  legacy_abcdef123456  ",
		"video:legacy_a1b2c3d4e5f6",
		"bilibili:video:legacy_a1b2c3d4e5f6",
	}
	for _, raw := range trueCases {
		if !IsSyntheticLocalID(raw) {
			t.Fatalf("IsSyntheticLocalID(%q) = false, want true", raw)
		}
	}
	falseCases := []string{
		"",
		"   ",
		"BV17x411w7KC",
		"av170001",
		"local_a1b2c3d4",
		"not_legacy_123",
		"video:BV17x411w7KC",
	}
	for _, raw := range falseCases {
		if IsSyntheticLocalID(raw) {
			t.Fatalf("IsSyntheticLocalID(%q) = true, want false", raw)
		}
	}

	if !(ItemMetadata{RawID: "legacy_1234567890ab"}).IsSyntheticLocal() {
		t.Fatal("expected RawID legacy_* to be synthetic")
	}
	if !(ItemMetadata{ID: "video:legacy_1234567890ab"}).IsSyntheticLocal() {
		t.Fatal("expected ID video:legacy_* to be synthetic")
	}
	if !(ItemMetadata{ItemKey: "bilibili:video:legacy_1234567890ab"}).IsSyntheticLocal() {
		t.Fatal("expected ItemKey bilibili:video:legacy_* to be synthetic")
	}
	if (ItemMetadata{ID: "video:BV17x411w7KC", RawID: "BV17x411w7KC"}).IsSyntheticLocal() {
		t.Fatal("expected real BVID item not to be synthetic")
	}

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

	saveVideo := func(rawID string, skip bool, skipVer int) ItemMetadata {
		t.Helper()
		dir := filepath.Join(cacheDir, "bilibili", "1001", "videos", rawID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "P01.mp4"), []byte("synthetic-mp4-"+rawID), 0o600); err != nil {
			t.Fatal(err)
		}
		meta := ItemMetadata{
			Version:                1,
			ID:                     "video:" + rawID,
			Site:                   "bilibili",
			Kind:                   "video",
			Status:                 "complete",
			Title:                  "Title " + rawID,
			PubTs:                  1700000100,
			Author:                 ItemAuthor{Site: "bilibili", UID: "1001", Mid: 1001, Name: "TestUP"},
			Media:                  []MediaFile{{Role: "video", Path: "P01.mp4"}},
			Parts:                  []VideoPartRecord{{Page: 1, File: "P01.mp4"}},
			SkipAutoRecheck:        skip,
			SkipAutoRecheckVersion: skipVer,
			DirectCached:           true,
		}
		saved, err := store.SaveItem(dir, meta)
		if err != nil {
			t.Fatalf("SaveItem(%s): %v", rawID, err)
		}
		return saved
	}

	legacyPaused := saveVideo("legacy_aaaa11112222", true, BilibiliVideoStandardVersion)
	legacyUnpaused := saveVideo("legacy_bbbb33334444", false, 0)
	// Wildcard-escape regression guard: "legacyX..." must NOT match SQL LIKE 'legacy\_%' ESCAPE '\'.
	nonUnderscorePaused := saveVideo("legacyX123", true, BilibiliVideoStandardVersion)
	realPaused := saveVideo("BV17x411w7KC", true, BilibiliVideoStandardVersion)
	realActive := saveVideo("BV1xx411c7mD", false, 0)

	pausedItems, err := store.ListItems(FeedFilter{PausedAutoRecheckOnly: true, Limit: 50})
	if err != nil {
		t.Fatalf("ListItems(PausedAutoRecheckOnly): %v", err)
	}
	if len(pausedItems) != 2 {
		t.Fatalf("PausedAutoRecheckOnly returned %d items (%+v), want 2 (%s, %s)", len(pausedItems), pausedItems, realPaused.ItemKey, nonUnderscorePaused.ItemKey)
	}
	for _, it := range pausedItems {
		if it.IsSyntheticLocal() {
			t.Fatalf("PausedAutoRecheckOnly leaked synthetic item %s", it.ItemKey)
		}
	}

	upgradeItems, err := store.UpgradeCandidates(50)
	if err != nil {
		t.Fatalf("UpgradeCandidates: %v", err)
	}
	if len(upgradeItems) != 1 || upgradeItems[0].ItemKey != realActive.ItemKey {
		t.Fatalf("UpgradeCandidates returned %d items (%+v), want only %s", len(upgradeItems), upgradeItems, realActive.ItemKey)
	}

	// Explicit-key CheckUpgradeKeys must ignore synthetic legacy_* items without any PlayURL call.
	client := fakePlayURLProvider{
		playURL: func(_ context.Context, bvid string, cid int64, _ site.PlaySelectionOptions) (site.PlayPlan, error) {
			t.Fatalf("unexpected PlayURL call for synthetic item %s (cid=%d)", bvid, cid)
			return site.PlayPlan{}, nil
		},
	}
	upgradable, err := store.CheckUpgradeKeys(context.Background(), client, []string{legacyPaused.ItemKey, legacyUnpaused.ItemKey}, true, site.PlaySelectionOptions{})
	if err != nil || len(upgradable) != 0 {
		t.Fatalf("CheckUpgradeKeys(legacy keys): got len=%d err=%v, want 0, nil", len(upgradable), err)
	}
}
