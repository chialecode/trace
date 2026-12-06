package library

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/storage"
)

func TestMediaFileLocallyModifiedAndPreservedFromV1RoundTrip(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cacheDir := filepath.Join(tmp, "cache")
	store, err := OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		t.Fatal(err)
	}
	itemDir := filepath.Join(cacheDir, "bilibili", "1001", "dynamics", "292001")
	if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	imgA := []byte("synthetic-media-a-292")
	imgB := []byte("synthetic-media-b-292-modified")
	sumA := sha256.Sum256(imgA)
	sumB := sha256.Sum256(imgB)
	if err := os.WriteFile(filepath.Join(itemDir, "images", "01.jpg"), imgA, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "images", "02.jpg"), imgB, 0o600); err != nil {
		t.Fatal(err)
	}

	meta := ItemMetadata{
		Version:  1,
		Site:     "bilibili",
		Kind:     "dynamic",
		ID:       "292001",
		Status:   "complete",
		Title:    "MediaFlag roundtrip",
		PubTs:    1700000292,
		CachedAt: "2026-12-05T00:00:00Z",
		Author:   ItemAuthor{Mid: 1001, UID: "1001", Name: "Creator"},
		Media: []MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgA)), SHA256: hex.EncodeToString(sumA[:])},
			{Role: "image", Path: "images/02.jpg", Bytes: int64(len(imgB)), SHA256: hex.EncodeToString(sumB[:]), LocallyModified: true, PreservedFromV1: true},
		},
	}
	saved, err := store.SaveItem(itemDir, meta)
	if err != nil {
		t.Fatalf("SaveItem: %v", err)
	}
	if saved.Version != 1 {
		t.Fatalf("item.json version = %d, want 1", saved.Version)
	}

	// Verify omitempty on untouched file and presence on flagged file.
	rawDisk, err := os.ReadFile(filepath.Join(itemDir, "item.json"))
	if err != nil {
		t.Fatal(err)
	}
	var parsedRaw struct {
		Version int              `json:"version"`
		Media   []map[string]any `json:"media"`
	}
	if err := json.Unmarshal(rawDisk, &parsedRaw); err != nil {
		t.Fatal(err)
	}
	if parsedRaw.Version != 1 || len(parsedRaw.Media) != 2 {
		t.Fatalf("unexpected raw item.json: %s", string(rawDisk))
	}
	if _, has := parsedRaw.Media[0]["locallyModified"]; has {
		t.Fatalf("untouched media should omit locallyModified: %+v", parsedRaw.Media[0])
	}
	if _, has := parsedRaw.Media[0]["preservedFromV1"]; has {
		t.Fatalf("untouched media should omit preservedFromV1: %+v", parsedRaw.Media[0])
	}
	if parsedRaw.Media[1]["locallyModified"] != true || parsedRaw.Media[1]["preservedFromV1"] != true {
		t.Fatalf("flagged media missing flags on disk: %+v", parsedRaw.Media[1])
	}

	// SanitizeItemMetadata & cloneItemMetadataSlices preserve both flags.
	cloned := cloneItemMetadataSlices(saved)
	SanitizeItemMetadata(&cloned)
	if !cloned.Media[1].LocallyModified || !cloned.Media[1].PreservedFromV1 {
		t.Fatalf("clone/sanitize lost MediaFile flags: %+v", cloned.Media[1])
	}

	// PortableManifest preserves both flags while stripping runtime fields.
	portableBytes, err := PortableManifest(saved)
	if err != nil {
		t.Fatalf("PortableManifest: %v", err)
	}
	if !strings.Contains(string(portableBytes), `"locallyModified": true`) ||
		!strings.Contains(string(portableBytes), `"preservedFromV1": true`) {
		t.Fatalf("PortableManifest missing flags:\n%s", string(portableBytes))
	}
	parsedPortable, err := ParseItemMetadata(portableBytes)
	if err != nil {
		t.Fatalf("ParseItemMetadata(portable): %v", err)
	}
	if !parsedPortable.Media[1].LocallyModified || !parsedPortable.Media[1].PreservedFromV1 {
		t.Fatalf("ParseItemMetadata lost flags: %+v", parsedPortable.Media[1])
	}

	// MergeItemMetadata propagates flags when content matches and respects different content.
	localBare := cloneItemMetadataSlices(saved)
	localBare.Media[1].LocallyModified = false
	localBare.Media[1].PreservedFromV1 = false
	mergedSame, _ := MergeItemMetadata(localBare, saved, MergeKeepLocal, func(rel string) bool { return true })
	if !mergedSame.Media[1].LocallyModified || !mergedSame.Media[1].PreservedFromV1 {
		t.Fatalf("MergeItemMetadata(sameContent=true) did not propagate flags: %+v", mergedSame.Media[1])
	}
	localDiff := cloneItemMetadataSlices(localBare)
	localDiff.Media[1].SHA256 = "0000000000000000000000000000000000000000000000000000000000000000"
	mergedDiff, _ := MergeItemMetadata(localDiff, saved, MergeKeepLocal, func(rel string) bool { return false })
	if mergedDiff.Media[1].LocallyModified || mergedDiff.Media[1].PreservedFromV1 {
		t.Fatalf("MergeItemMetadata(different local content) should not taint local flags: %+v", mergedDiff.Media[1])
	}
	mergedDiffNilCB, _ := MergeItemMetadata(localDiff, saved, MergeKeepLocal, nil)
	if mergedDiffNilCB.Media[1].LocallyModified || mergedDiffNilCB.Media[1].PreservedFromV1 {
		t.Fatalf("MergeItemMetadata(sameContent=nil, differing SHA256) should not taint local flags: %+v", mergedDiffNilCB.Media[1])
	}
	mergedImported, _ := MergeItemMetadata(localBare, saved, MergeUseImported, nil)
	if !mergedImported.Media[1].LocallyModified || !mergedImported.Media[1].PreservedFromV1 {
		t.Fatalf("MergeItemMetadata(MergeUseImported) lost flags: %+v", mergedImported.Media[1])
	}

	// ArchiveItemSnapshot (cloneArchiveMetadata) preserves both flags.
	archived, err := store.ArchiveItemSnapshot(saved.ItemKey, time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("ArchiveItemSnapshot: %v", err)
	}
	if len(archived.Media) != 2 || !archived.Media[1].LocallyModified || !archived.Media[1].PreservedFromV1 {
		t.Fatalf("ArchiveItemSnapshot lost MediaFile flags: %+v", archived.Media)
	}

	// InspectMediaFile distinguishes exact match, content mismatch, and missing.
	if _, _, st := InspectMediaFile(itemDir, saved.Media[0], true); st != MediaFileExactMatch {
		t.Fatalf("InspectMediaFile exact match status = %v, want MediaFileExactMatch", st)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "images", "01.jpg"), []byte("locally-edited-different-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, sz, st := InspectMediaFile(itemDir, saved.Media[0], true); st != MediaFileContentMismatch || sz != int64(len("locally-edited-different-bytes")) {
		t.Fatalf("InspectMediaFile mismatch = (%d, %v), want MediaFileContentMismatch", sz, st)
	}
	if VerifyMediaFile(itemDir, saved.Media[0], true) {
		t.Fatal("VerifyMediaFile must still return false on content mismatch")
	}
	if _, _, st := InspectMediaFile(itemDir, MediaFile{Path: "images/99.jpg"}, true); st != MediaFileMissing {
		t.Fatalf("InspectMediaFile missing status = %v, want MediaFileMissing", st)
	}
}
