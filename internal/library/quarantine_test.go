package library

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/storage"
)

func TestQuarantineHelpersAndSafetyGuards(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "library.db")
	cacheDir := filepath.Join(tmp, "cache")
	db, _, _, err := storage.OpenSQLite(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	store, err := OpenWithDataDir(db, cacheDir, tmp)
	if err != nil {
		t.Fatal(err)
	}

	itemDir := filepath.Join(cacheDir, "bilibili", "1001", "dynamics", "990001")
	if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	liveBytes := []byte("live-v1-image-bytes")
	if err := os.WriteFile(filepath.Join(itemDir, "images", "01.jpg"), liveBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err := store.SaveItem(itemDir, ItemMetadata{
		Version:  1,
		Site:     "bilibili",
		Kind:     "dynamic",
		ID:       "990001",
		Status:   "complete",
		Title:    "Quarantine helper test",
		PubTs:    1700000000,
		CachedAt: "2026-12-01T00:00:00Z",
		Author:   ItemAuthor{Mid: 1001, UID: "1001", Name: "Creator1001"},
		Media: []MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(liveBytes)), SHA256: sha256HexBytes(liveBytes)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Quarantine directory naming & storage.IsTempName contract.
	now := time.Date(2026, 12, 5, 11, 22, 33, 0, time.UTC)
	qName := NewQuarantineDirName(now)
	if !IsQuarantineDirName(qName) || !storage.IsTempName(qName) {
		t.Fatalf("unexpected quarantine dir name %q", qName)
	}
	if !regexp.MustCompile(`^\.trace-quarantine-20261205-112233-[0-9a-f]{8}$`).MatchString(qName) {
		t.Fatalf("quarantine dir name %q does not match expected format", qName)
	}

	// 2. CreateQuarantineDir + QuarantineFile (strips .part, renames item.json -> item.json.bak, handles collisions).
	qDir, err := CreateQuarantineDir(itemDir, now)
	if err != nil {
		t.Fatalf("CreateQuarantineDir: %v", err)
	}

	// RemoveTempSubdirSafe must NEVER remove .trace-quarantine-*.
	if err := RemoveTempSubdirSafe(itemDir, qDir); err == nil {
		t.Fatal("RemoveTempSubdirSafe must refuse to delete .trace-quarantine-* directory")
	}

	src1 := filepath.Join(itemDir, "tmp1.part")
	src2 := filepath.Join(itemDir, "tmp2.part")
	srcManifest := filepath.Join(itemDir, "tmp_manifest.part")
	_ = os.WriteFile(src1, []byte("quarantine-a"), 0o600)
	_ = os.WriteFile(src2, []byte("quarantine-b"), 0o600)
	_ = os.WriteFile(srcManifest, []byte(`{"version":1,"id":"fake"}`), 0o600)

	rel1, err := QuarantineFile(itemDir, qDir, src1, "images/01.jpg.part")
	if err != nil || rel1 != "images/01.jpg" {
		t.Fatalf("QuarantineFile #1 = (%q, %v), want (images/01.jpg, nil)", rel1, err)
	}
	rel2, err := QuarantineFile(itemDir, qDir, src2, "images/01.jpg.part")
	if err != nil || rel2 != "images/01-2.jpg" {
		t.Fatalf("QuarantineFile #2 collision = (%q, %v), want (images/01-2.jpg, nil)", rel2, err)
	}
	relM, err := QuarantineFile(itemDir, qDir, srcManifest, "item.json.part")
	if err != nil || relM != "item.json.bak" {
		t.Fatalf("QuarantineFile item.json = (%q, %v), want (item.json.bak, nil)", relM, err)
	}

	// 3. RebuildIndex & AddLibraryRoot must skip .trace-quarantine-* even if a stray item.json is inside.
	_ = os.WriteFile(filepath.Join(qDir, "item.json"), []byte(`{"version":1,"site":"bilibili","kind":"dynamic","id":"999999","title":"stray"}`), 0o600)
	rep, err := store.RebuildIndex()
	if err != nil {
		t.Fatalf("RebuildIndex: %v", err)
	}
	if rep.Scanned != 1 || rep.Indexed != 1 {
		t.Fatalf("RebuildIndex descended into .trace-quarantine-*: %+v", rep)
	}
	_ = os.Remove(filepath.Join(qDir, "item.json"))

	// 4. RestoreQuarantinedFile refuses to overwrite live file, succeeds on free path, and prunes empty dirs.
	if err := RestoreQuarantinedFile(itemDir, qDir, rel1, "images/01.jpg"); err == nil {
		t.Fatal("RestoreQuarantinedFile must refuse to overwrite existing live file")
	}
	if err := RestoreQuarantinedFile(itemDir, qDir, rel1, "images/restored.jpg"); err != nil {
		t.Fatalf("RestoreQuarantinedFile: %v", err)
	}
	gotRestored, err := os.ReadFile(filepath.Join(itemDir, "images", "restored.jpg"))
	if err != nil || string(gotRestored) != "quarantine-a" {
		t.Fatalf("restored content mismatch: err=%v got=%q", err, string(gotRestored))
	}
	// qDir still contains rel2 and relM, so qDir must remain intact.
	if _, err := os.Stat(qDir); err != nil {
		t.Fatalf("non-empty quarantine dir was removed unexpectedly: %v", err)
	}
	if err := RestoreQuarantinedFile(itemDir, qDir, rel2, "images/restored2.jpg"); err != nil {
		t.Fatalf("RestoreQuarantinedFile #2: %v", err)
	}
	if err := RestoreQuarantinedFile(itemDir, qDir, relM, "restored-manifest.bak"); err != nil {
		t.Fatalf("RestoreQuarantinedFile #3: %v", err)
	}
	// Now qDir is empty and must be pruned automatically.
	if _, err := os.Stat(qDir); !os.IsNotExist(err) {
		t.Fatalf("expected empty quarantine dir removed after restoring all files, stat=%v", err)
	}

	// 5. NeedsCompletion returns true for Status == "missing_files".
	missingMeta := saved
	missingMeta.Status = "missing_files"
	if !NeedsCompletion(missingMeta) {
		t.Fatal("NeedsCompletion must return true for missing_files items")
	}
}

func TestItemRepairRecordsSanitizeMergeAndPortableRoundTrip(t *testing.T) {
	t.Parallel()
	dirty := ItemMetadata{
		Version:  1,
		Site:     "weibo",
		Kind:     "dynamic",
		ID:       "500001",
		Status:   "complete",
		Title:    "Repair record test",
		PubTs:    1700000001,
		CachedAt: "2026-12-01T00:00:00Z",
		Author:   ItemAuthor{Site: "weibo", UID: "1001", Name: "Creator"},
		RepairRecords: []ItemRepairRecord{
			{
				At:     "2026-12-05T10:00:00Z",
				Action: "adopted_media",
				Path:   "images/01.jpg",
				Reason: "已采用磁盘文件 https://wx1.sinaimg.cn/large/a.jpg?ssig=secret&Expires=123",
			},
			{
				At:     "2026-12-05T10:00:00Z",
				Action: "invalid action!",
				Path:   `C:\secret\abs\path.jpg`,
				Reason: "Cookie: SESSDATA=secret123",
			},
		},
	}
	// Exceed MaxRepairRecords to verify cap keeps most recent 50.
	for i := 0; i < 60; i++ {
		dirty.RepairRecords = append(dirty.RepairRecords, ItemRepairRecord{
			At:     "2026-12-05T10:01:00Z",
			Action: "restored_prev",
			Path:   "images/02.jpg",
			Reason: "恢复记录第" + strconv.Itoa(i) + "项",
		})
	}
	SanitizeItemMetadata(&dirty)
	if len(dirty.RepairRecords) != MaxRepairRecords {
		t.Fatalf("len(RepairRecords) = %d, want %d", len(dirty.RepairRecords), MaxRepairRecords)
	}
	rawPort, err := PortableManifest(dirty)
	if err != nil {
		t.Fatalf("PortableManifest: %v", err)
	}
	rawStr := string(rawPort)
	for _, forbidden := range []string{"sinaimg.cn", "ssig=", "SESSDATA", `C:\secret`, "https://"} {
		if strings.Contains(rawStr, forbidden) {
			t.Fatalf("PortableManifest leaked forbidden string %q in:\n%s", forbidden, rawStr)
		}
	}
	var reparsed ItemMetadata
	if err := json.Unmarshal(rawPort, &reparsed); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if len(reparsed.RepairRecords) != MaxRepairRecords {
		t.Fatalf("round-trip RepairRecords len = %d, want %d", len(reparsed.RepairRecords), MaxRepairRecords)
	}

	// MergeItemMetadata merges and clones RepairRecords without mutating input slice.
	local := ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "990002", Status: "complete",
		RepairRecords: []ItemRepairRecord{{At: "2026-12-05T10:00:00Z", Action: "restored_prev", Path: "images/01.jpg", Reason: "local"}},
	}
	imported := ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "990002", Status: "complete",
		RepairRecords: []ItemRepairRecord{{At: "2026-12-05T10:05:00Z", Action: "adopted_media", Path: "images/02.jpg", Reason: "imported"}},
	}
	merged, _ := MergeItemMetadata(local, imported, MergeKeepLocal, nil)
	if len(merged.RepairRecords) != 2 {
		t.Fatalf("MergeItemMetadata RepairRecords = %+v, want 2 entries", merged.RepairRecords)
	}
	merged.RepairRecords[0].Reason = "mutated"
	if local.RepairRecords[0].Reason != "local" {
		t.Fatal("MergeItemMetadata shared RepairRecords backing array with local input")
	}
}
