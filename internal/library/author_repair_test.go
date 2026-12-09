package library

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/chialecode/trace/internal/storage"
)

func openAuthorRepairTestStore(t *testing.T) *Store {
	t.Helper()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := OpenWithDataDir(db, filepath.Join(tmp, "cache"), tmp)
	if err != nil {
		t.Fatalf("OpenWithDataDir: %v", err)
	}
	return store
}

func seedSyntheticLiveItem(t *testing.T, store *Store, roomID, since, mid int64, status, authorName, authorFace string) (ItemMetadata, string) {
	t.Helper()
	dir := filepath.Join(store.CacheDir(), "bilibili", "synth", "lives", filepath.Base(t.Name())+"-"+status+"-"+authorName+"-"+string(rune('0'+roomID%10)))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	seg := filepath.Join(dir, "part-001.mp4")
	content := []byte("synthetic-live-segment")
	if err := os.WriteFile(seg, content, 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err := store.SaveLiveItem(dir, ItemMetadata{
		Version: 1,
		ID:      "live:" + strconv.FormatInt(roomID, 10) + ":" + strconv.FormatInt(since, 10),
		Site:    "bilibili",
		Kind:    "live",
		Status:  status,
		Title:   "合成直播标题",
		PubTs:   since,
		Author:  ItemAuthor{Mid: mid, Name: authorName, Face: authorFace},
		Media:   []MediaFile{{Path: "part-001.mp4", Role: "live_segment", Bytes: int64(len(content))}},
		Live:    &LiveRecordingInfo{RoomID: roomID, LiveSince: since, StartedAt: "2026-12-01T10:00:00Z"},
	})
	if err != nil {
		t.Fatalf("SaveLiveItem: %v", err)
	}
	return saved, dir
}

func TestUpsertFeedItemReplacesPlaceholderAndPreservesRealAuthorName(t *testing.T) {
	t.Parallel()
	store := openAuthorRepairTestStore(t)
	saved, dir := seedSyntheticLiveItem(t, store, 51001, 1794040000, 510001, "recording", "UID 510001", "")

	var feedName, feedFace string
	if err := store.db.QueryRow(`SELECT author_name, author_face FROM feed_items WHERE feed_key = ?`, saved.ItemKey).Scan(&feedName, &feedFace); err != nil {
		t.Fatalf("query feed_items #1: %v", err)
	}
	if feedName != "UID 510001" || feedFace != "" {
		t.Fatalf("initial feed_items = (%q, %q), want (UID 510001, '')", feedName, feedFace)
	}

	// Updating item with real author name & face must repair feed_items on conflict.
	saved.Author.Name = "合成主播甲"
	saved.Author.Face = "https://i0.hdslb.com/bfs/face/synth_510001.jpg"
	saved.Status = "complete"
	if _, err := store.SaveLiveItem(dir, saved); err != nil {
		t.Fatalf("SaveLiveItem update: %v", err)
	}
	if err := store.db.QueryRow(`SELECT author_name, author_face FROM feed_items WHERE feed_key = ?`, saved.ItemKey).Scan(&feedName, &feedFace); err != nil {
		t.Fatalf("query feed_items #2: %v", err)
	}
	if feedName != "合成主播甲" || feedFace != "https://i0.hdslb.com/bfs/face/synth_510001.jpg" {
		t.Fatalf("updated feed_items = (%q, %q), want (合成主播甲, synth_510001)", feedName, feedFace)
	}

	// Subsequent placeholder write via SaveLiveItem or UpsertFeedEntry must NOT regress
	// item.json, library_items, or feed_items author_name/author_face.
	saved.Author.Name = "UID 510001"
	saved.Author.Face = ""
	afterPlaceholder, err := store.SaveLiveItem(dir, saved)
	if err != nil {
		t.Fatalf("SaveLiveItem regression guard: %v", err)
	}
	if afterPlaceholder.Author.Name != "合成主播甲" || afterPlaceholder.Author.Face != "https://i0.hdslb.com/bfs/face/synth_510001.jpg" {
		t.Fatalf("SaveLiveItem regressed author to (%q, %q), want (合成主播甲, synth_510001)", afterPlaceholder.Author.Name, afterPlaceholder.Author.Face)
	}
	if idxItem, ok, gErr := store.GetItemMetaOnly(saved.ItemKey); gErr != nil || !ok || idxItem.Author.Name != "合成主播甲" || idxItem.Author.Face != "https://i0.hdslb.com/bfs/face/synth_510001.jpg" {
		t.Fatalf("library_items regressed to (%q, %q) ok=%v err=%v", idxItem.Author.Name, idxItem.Author.Face, ok, gErr)
	}
	if rawDisk, rErr := os.ReadFile(filepath.Join(dir, "item.json")); rErr != nil {
		t.Fatalf("read item.json after placeholder SaveLiveItem: %v", rErr)
	} else if diskItem, pErr := ParseItemMetadata(rawDisk); pErr != nil || diskItem.Author.Name != "合成主播甲" || diskItem.Author.Face != "https://i0.hdslb.com/bfs/face/synth_510001.jpg" {
		t.Fatalf("item.json regressed to (%q, %q) err=%v", diskItem.Author.Name, diskItem.Author.Face, pErr)
	}
	if err := store.UpsertFeedEntry(FeedEntry{
		Site: "bilibili", Kind: "live", RawID: saved.RawID,
		Mid: 510001, AuthorName: "UID 510001", Title: saved.Title, PubTs: saved.PubTs,
	}); err != nil {
		t.Fatalf("UpsertFeedEntry regression guard: %v", err)
	}
	if err := store.db.QueryRow(`SELECT author_name, author_face FROM feed_items WHERE feed_key = ?`, saved.ItemKey).Scan(&feedName, &feedFace); err != nil {
		t.Fatalf("query feed_items #3: %v", err)
	}
	if feedName != "合成主播甲" || feedFace != "https://i0.hdslb.com/bfs/face/synth_510001.jpg" {
		t.Fatalf("feed_items regressed to (%q, %q), want (合成主播甲, synth_510001)", feedName, feedFace)
	}
}

func TestRefreshIndexRepairsDriftedFeedAuthorName(t *testing.T) {
	t.Parallel()
	store := openAuthorRepairTestStore(t)
	saved, _ := seedSyntheticLiveItem(t, store, 51002, 1794041000, 510002, "complete", "合成主播乙", "https://i0.hdslb.com/bfs/face/synth_510002.jpg")

	// Simulate pre-fix drift where feed_items kept placeholder author_name & blank face.
	if _, err := store.db.Exec(`UPDATE feed_items SET author_name = 'UID 510002', author_face = '' WHERE feed_key = ?`, saved.ItemKey); err != nil {
		t.Fatalf("simulate feed drift: %v", err)
	}

	if _, err := store.RefreshIndex(); err != nil {
		t.Fatalf("RefreshIndex #1: %v", err)
	}
	var feedName, feedFace string
	if err := store.db.QueryRow(`SELECT author_name, author_face FROM feed_items WHERE feed_key = ?`, saved.ItemKey).Scan(&feedName, &feedFace); err != nil {
		t.Fatalf("query feed_items: %v", err)
	}
	if feedName != "合成主播乙" || feedFace != "https://i0.hdslb.com/bfs/face/synth_510002.jpg" {
		t.Fatalf("after RefreshIndex feed_items = (%q, %q), want (合成主播乙, synth_510002)", feedName, feedFace)
	}

	// Second RefreshIndex must see indexedItemMatches == true (no mutationSeq bump).
	seqBefore := store.MutationSeq()
	if _, err := store.RefreshIndex(); err != nil {
		t.Fatalf("RefreshIndex #2: %v", err)
	}
	if store.MutationSeq() != seqBefore {
		t.Fatalf("RefreshIndex #2 mutated index unexpectedly: seq %d -> %d", seqBefore, store.MutationSeq())
	}

	// Bilibili item with Author.Mid==0 and numeric Author.UID must align Go feedAuthorNeedsRepair
	// with SQL upsertItemRowTx CASE and converge cleanly without looping on subsequent RefreshIndex.
	uidOnlyDir := filepath.Join(store.CacheDir(), "bilibili", "synth", "video_uid_only")
	if err := os.MkdirAll(uidOnlyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(uidOnlyDir, "P01.mp4"), []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	uidOnlySaved, err := store.SaveItem(uidOnlyDir, ItemMetadata{
		Version: 1, ID: "BV1synthUID099", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "仅数字UID视频", PubTs: 1794041500,
		Author: ItemAuthor{Mid: 0, UID: "510099", Name: "合成仅UID主播", Face: "https://i0.hdslb.com/bfs/face/synth_510099.jpg"},
		Media:  []MediaFile{{Path: "P01.mp4", Role: "video", Bytes: 3}},
	})
	if err != nil {
		t.Fatalf("SaveItem(uid-only): %v", err)
	}
	if _, err := store.db.Exec(`UPDATE feed_items SET mid = 0, author_uid = '510099', author_name = 'UID 510099', author_face = '' WHERE feed_key = ?`, uidOnlySaved.ItemKey); err != nil {
		t.Fatalf("simulate uid-only feed drift: %v", err)
	}
	if _, err := store.RefreshIndex(); err != nil {
		t.Fatalf("RefreshIndex(uid-only #1): %v", err)
	}
	if err := store.db.QueryRow(`SELECT author_name, author_face FROM feed_items WHERE feed_key = ?`, uidOnlySaved.ItemKey).Scan(&feedName, &feedFace); err != nil {
		t.Fatalf("query uid-only feed_items: %v", err)
	}
	if feedName != "合成仅UID主播" || feedFace != "https://i0.hdslb.com/bfs/face/synth_510099.jpg" {
		t.Fatalf("after RefreshIndex uid-only feed_items = (%q, %q), want (合成仅UID主播, synth_510099)", feedName, feedFace)
	}
	seqBefore = store.MutationSeq()
	if _, err := store.RefreshIndex(); err != nil {
		t.Fatalf("RefreshIndex(uid-only #2): %v", err)
	}
	if store.MutationSeq() != seqBefore {
		t.Fatalf("RefreshIndex(uid-only #2) mutated index unexpectedly: seq %d -> %d", seqBefore, store.MutationSeq())
	}
}

func TestRepairPlaceholderAuthorNamesSkipsRecordingAndIsIdempotent(t *testing.T) {
	t.Parallel()
	store := openAuthorRepairTestStore(t)

	// 1. Completed live item with placeholder "UID 510003" (resolved via callback).
	compItem, compDir := seedSyntheticLiveItem(t, store, 51003, 1794042000, 510003, "complete", "UID 510003", "")

	// 2. Partial live item with empty author_name (resolved via LookupKnownAuthor from another cached item).
	knownDir := filepath.Join(store.CacheDir(), "bilibili", "synth", "video_known")
	if err := os.MkdirAll(knownDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(knownDir, "P01.mp4"), []byte("mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SaveItem(knownDir, ItemMetadata{
		Version: 1, ID: "BV1synth510004", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "已知视频", PubTs: 1794040000,
		Author: ItemAuthor{Mid: 510004, Name: "合成已知作者", Face: "https://i0.hdslb.com/bfs/face/synth_510004.jpg"},
		Media:  []MediaFile{{Path: "P01.mp4", Role: "video", Bytes: 3}},
	}); err != nil {
		t.Fatalf("seed known video: %v", err)
	}
	partItem, partDir := seedSyntheticLiveItem(t, store, 51004, 1794042100, 510004, "partial", "", "")

	// 3. Active recording item with placeholder "UID 510005" -> must NOT be modified on disk or in library_items!
	recItem, recDir := seedSyntheticLiveItem(t, store, 51005, 1794042200, 510005, "recording", "UID 510005", "")

	// 4. Feed-only Bilibili entry with placeholder "UID 510006".
	if err := store.UpsertFeedEntry(FeedEntry{
		Site: "bilibili", Kind: "live", RawID: "51006:1794042300",
		Mid: 510006, AuthorName: "UID 510006", Title: "仅信息流直播", PubTs: 1794042300,
	}); err != nil {
		t.Fatalf("seed feed-only entry: %v", err)
	}

	// 5. Unresolvable completed item with "UID 510007".
	unresItem, _ := seedSyntheticLiveItem(t, store, 51007, 1794042400, 510007, "complete", "UID 510007", "")

	// 6. Archived prior-version snapshot ("保留两版") with placeholder "UID 510008" -> must remain immutable!
	archDir := filepath.Join(store.CacheDir(), "bilibili", "synth", "video_arch_v1")
	if err := os.MkdirAll(archDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archDir, "P01.mp4"), []byte("mp4-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	archItem, err := store.SaveItem(archDir, ItemMetadata{
		Version: 1, ID: "BV1synthArch__v1-1794042500", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "归档旧版快照", PubTs: 1794042500, ArchivedOf: "bilibili:video:BV1synthArch",
		Author: ItemAuthor{Mid: 510008, Name: "UID 510008", Face: ""},
		Media:  []MediaFile{{Path: "P01.mp4", Role: "video", Bytes: 6}},
	})
	if err != nil {
		t.Fatalf("seed archived snapshot: %v", err)
	}

	resolve := func(siteID string, mid int64, authorUID string) (string, string) {
		switch mid {
		case 510003:
			return "合成回调主播", "https://i0.hdslb.com/bfs/face/synth_510003.jpg?sig=dropme"
		case 510005:
			return "录制中不改磁盘主播", "https://i0.hdslb.com/bfs/face/synth_510005.jpg"
		case 510006:
			return "合成信息流主播", "https://i0.hdslb.com/bfs/face/synth_510006.jpg"
		case 510008:
			return "归档不应被改写主播", "https://i0.hdslb.com/bfs/face/synth_510008.jpg"
		default:
			return "", ""
		}
	}

	repaired, err := store.RepairPlaceholderAuthorNames(resolve)
	if err != nil {
		t.Fatalf("RepairPlaceholderAuthorNames #1: %v", err)
	}
	// Repaired: compItem + partItem + feed-only(510006) + feed row of recItem(510005).
	if repaired != 4 {
		t.Fatalf("RepairPlaceholderAuthorNames #1 = %d, want 4", repaired)
	}

	// Check compItem (item.json + library_items + feed_items) and query stripping on face URL.
	rawComp, err := os.ReadFile(filepath.Join(compDir, "item.json"))
	if err != nil {
		t.Fatal(err)
	}
	diskComp, err := ParseItemMetadata(rawComp)
	if err != nil {
		t.Fatal(err)
	}
	if diskComp.Author.Name != "合成回调主播" || diskComp.Author.Face != "https://i0.hdslb.com/bfs/face/synth_510003.jpg" {
		t.Fatalf("compItem disk author = (%q, %q)", diskComp.Author.Name, diskComp.Author.Face)
	}
	idxComp, ok, err := store.GetItemMetaOnly(compItem.ItemKey)
	if err != nil || !ok || idxComp.Author.Name != "合成回调主播" {
		t.Fatalf("compItem indexed author = %q (ok=%v err=%v)", idxComp.Author.Name, ok, err)
	}

	// Check partItem repaired via LookupKnownAuthor fallback.
	rawPart, err := os.ReadFile(filepath.Join(partDir, "item.json"))
	if err != nil {
		t.Fatal(err)
	}
	diskPart, err := ParseItemMetadata(rawPart)
	if err != nil {
		t.Fatal(err)
	}
	if diskPart.Author.Name != "合成已知作者" || diskPart.Author.Face != "https://i0.hdslb.com/bfs/face/synth_510004.jpg" {
		t.Fatalf("partItem disk author = (%q, %q)", diskPart.Author.Name, diskPart.Author.Face)
	}
	idxPart, ok, err := store.GetItemMetaOnly(partItem.ItemKey)
	if err != nil || !ok || idxPart.Author.Name != "合成已知作者" || idxPart.Status != "partial" {
		t.Fatalf("partItem indexed = (%q, status=%q)", idxPart.Author.Name, idxPart.Status)
	}

	// Check active recording item was NOT touched on disk or in library_items!
	rawRec, err := os.ReadFile(filepath.Join(recDir, "item.json"))
	if err != nil {
		t.Fatal(err)
	}
	diskRec, err := ParseItemMetadata(rawRec)
	if err != nil {
		t.Fatal(err)
	}
	if diskRec.Author.Name != "UID 510005" {
		t.Fatalf("active recording item.json was unexpectedly modified: author=%q", diskRec.Author.Name)
	}
	idxRec, ok, err := store.GetItemMetaOnly(recItem.ItemKey)
	if err != nil || !ok || idxRec.Author.Name != "UID 510005" {
		t.Fatalf("active recording library_items was unexpectedly modified: author=%q", idxRec.Author.Name)
	}

	// Check feed-only entry was repaired.
	var feedOnlyName, feedOnlyFace string
	if err := store.db.QueryRow(`SELECT author_name, author_face FROM feed_items WHERE feed_key = 'bilibili:live:51006:1794042300'`).Scan(&feedOnlyName, &feedOnlyFace); err != nil {
		t.Fatalf("query feed-only row: %v", err)
	}
	if feedOnlyName != "合成信息流主播" || feedOnlyFace != "https://i0.hdslb.com/bfs/face/synth_510006.jpg" {
		t.Fatalf("feed-only row = (%q, %q)", feedOnlyName, feedOnlyFace)
	}

	// Check unresolvable item stayed unchanged.
	idxUnres, ok, err := store.GetItemMetaOnly(unresItem.ItemKey)
	if err != nil || !ok || idxUnres.Author.Name != "UID 510007" {
		t.Fatalf("unresolvable item changed unexpectedly: %q", idxUnres.Author.Name)
	}

	// Check archived snapshot stayed immutable on disk, in library_items, and in feed_items.
	rawArch, err := os.ReadFile(filepath.Join(archDir, "item.json"))
	if err != nil {
		t.Fatal(err)
	}
	diskArch, err := ParseItemMetadata(rawArch)
	if err != nil {
		t.Fatal(err)
	}
	if diskArch.Author.Name != "UID 510008" {
		t.Fatalf("archived snapshot item.json modified unexpectedly: %q", diskArch.Author.Name)
	}
	idxArch, ok, err := store.GetItemMetaOnly(archItem.ItemKey)
	if err != nil || !ok || idxArch.Author.Name != "UID 510008" {
		t.Fatalf("archived snapshot library_items modified unexpectedly: %q", idxArch.Author.Name)
	}
	var archFeedName string
	if err := store.db.QueryRow(`SELECT author_name FROM feed_items WHERE feed_key = ?`, archItem.ItemKey).Scan(&archFeedName); err != nil {
		t.Fatalf("query archived snapshot feed_items: %v", err)
	}
	if archFeedName != "UID 510008" {
		t.Fatalf("archived snapshot feed_items modified unexpectedly: %q", archFeedName)
	}

	// Second run must be strictly idempotent (0 repairs).
	repaired2, err := store.RepairPlaceholderAuthorNames(resolve)
	if err != nil {
		t.Fatalf("RepairPlaceholderAuthorNames #2: %v", err)
	}
	if repaired2 != 0 {
		t.Fatalf("RepairPlaceholderAuthorNames #2 = %d, want 0", repaired2)
	}
}
