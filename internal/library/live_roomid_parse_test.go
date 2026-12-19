package library

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

func TestParseItemMetadataPreservesInt64LiveRoomIDAndAuthorIDs(t *testing.T) {
	t.Parallel()

	// Synthetic 64-bit IDs above 2^53 (9007199254740992) that float64 rounds.
	const (
		exactRoomID      int64 = 7000000000000000368
		exactRoomIDStr         = "7000000000000000368"
		roundedRoomIDStr       = "7000000000000000000"
		snakeRoomID      int64 = 9007199254740995 // 2^53 + 3
		snakeRoomIDStr         = "9007199254740995"
		largeAuthorMid   int64 = 9007199254740997 // 2^53 + 5
		largeAuthorUID         = "9007199254740999"
		maxInt64RoomID   int64 = math.MaxInt64
		maxInt64RoomStr        = "9223372036854775807"
	)

	t.Run("numeric roomId above 2^53 without roomIdStr", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"version": 1,
			"site": "douyin",
			"kind": "live",
			"id": "live:7000000000000000368",
			"title": "Synthetic Live",
			"pubTs": 1796300000,
			"cachedAt": 1796300100,
			"author": {"site": "douyin", "uid": 9007199254740999, "mid": 9007199254740997, "name": "Synth"},
			"live": {"roomId": 7000000000000000368, "liveSince": 1796300000}
		}`)
		meta, err := ParseItemMetadata(raw)
		if err != nil {
			t.Fatalf("ParseItemMetadata: %v", err)
		}
		if meta.Version != 1 {
			t.Fatalf("version = %d, want 1", meta.Version)
		}
		if meta.Live == nil {
			t.Fatal("expected non-nil Live")
		}
		if meta.Live.RoomID != exactRoomID {
			t.Fatalf("Live.RoomID = %d, want %d", meta.Live.RoomID, exactRoomID)
		}
		if meta.Live.RoomIDStr != exactRoomIDStr {
			t.Fatalf("Live.RoomIDStr = %q, want %q", meta.Live.RoomIDStr, exactRoomIDStr)
		}
		if meta.Author.Mid != largeAuthorMid {
			t.Fatalf("Author.Mid = %d, want %d", meta.Author.Mid, largeAuthorMid)
		}
		if meta.Author.UID != largeAuthorUID {
			t.Fatalf("Author.UID = %q, want %q", meta.Author.UID, largeAuthorUID)
		}
		if meta.PubTs != 1796300000 {
			t.Fatalf("PubTs = %d, want 1796300000", meta.PubTs)
		}
		if meta.CachedAt != "2026-12-03T12:15:00Z" {
			t.Fatalf("CachedAt = %q, want 2026-12-03T12:15:00Z", meta.CachedAt)
		}
	})

	t.Run("prefers roomIdStr over previously corrupted float64 roomId", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"version": 1,
			"site": "douyin",
			"kind": "live",
			"id": "live:` + exactRoomIDStr + `",
			"title": "Corrupted Row Self-Heal",
			"author": {"site": "douyin", "uid": "synth_uid_1", "name": "Synth"},
			"live": {
				"roomId": ` + roundedRoomIDStr + `,
				"roomIdStr": "` + exactRoomIDStr + `",
				"webRid": "123456789"
			}
		}`)
		meta, err := ParseItemMetadata(raw)
		if err != nil {
			t.Fatalf("ParseItemMetadata: %v", err)
		}
		if meta.Live == nil {
			t.Fatal("expected non-nil Live")
		}
		if meta.Live.RoomID != exactRoomID {
			t.Fatalf("Live.RoomID = %d, want self-healed %d", meta.Live.RoomID, exactRoomID)
		}
		if meta.Live.RoomIDStr != exactRoomIDStr {
			t.Fatalf("Live.RoomIDStr = %q, want %q", meta.Live.RoomIDStr, exactRoomIDStr)
		}
	})

	t.Run("roomIdStr only without roomId populates RoomID", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"version": 1,
			"site": "douyin",
			"kind": "live",
			"id": "live:` + maxInt64RoomStr + `",
			"title": "RoomIDStr Only",
			"live": {"roomIdStr": " ` + maxInt64RoomStr + ` "}
		}`)
		meta, err := ParseItemMetadata(raw)
		if err != nil {
			t.Fatalf("ParseItemMetadata: %v", err)
		}
		if meta.Live == nil || meta.Live.RoomID != maxInt64RoomID || meta.Live.RoomIDStr != maxInt64RoomStr {
			t.Fatalf("unexpected Live = %+v", meta.Live)
		}
	})

	t.Run("snake_case room_id above 2^53 and fallback when roomId is zero", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"version": 1,
			"site": "douyin",
			"kind": "live",
			"id": "live:` + snakeRoomIDStr + `",
			"title": "Snake RoomID",
			"live": {"roomId": 0, "room_id": ` + snakeRoomIDStr + `}
		}`)
		meta, err := ParseItemMetadata(raw)
		if err != nil {
			t.Fatalf("ParseItemMetadata: %v", err)
		}
		if meta.Live == nil || meta.Live.RoomID != snakeRoomID || meta.Live.RoomIDStr != snakeRoomIDStr {
			t.Fatalf("unexpected Live = %+v", meta.Live)
		}
	})

	t.Run("non-numeric roomIdStr preserves string and falls back to numeric roomId", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{
			"version": 1,
			"site": "douyin",
			"kind": "live",
			"id": "live:8002_1",
			"title": "Composite RoomIDStr",
			"live": {"roomId": 8002, "roomIdStr": "8002_1"}
		}`)
		meta, err := ParseItemMetadata(raw)
		if err != nil {
			t.Fatalf("ParseItemMetadata: %v", err)
		}
		if meta.Live == nil || meta.Live.RoomID != 8002 || meta.Live.RoomIDStr != "8002_1" {
			t.Fatalf("unexpected Live = %+v", meta.Live)
		}
	})

	t.Run("rejects trailing JSON garbage", func(t *testing.T) {
		t.Parallel()
		raw := []byte(`{"version":1,"site":"bilibili","kind":"video","id":"BV1xx411c7mD"} {"extra":true}`)
		if _, err := ParseItemMetadata(raw); err == nil {
			t.Fatal("expected error for trailing JSON data, got nil")
		}
	})
}

func TestParseFlexibleHelpersHandleJSONNumber(t *testing.T) {
	t.Parallel()

	if got := parseFlexibleIDString(json.Number("9007199254740993")); got != "9007199254740993" {
		t.Fatalf("parseFlexibleIDString(2^53+1) = %q", got)
	}
	if got := parseFlexibleIDString(json.Number("18446744073709551615")); got != "18446744073709551615" {
		t.Fatalf("parseFlexibleIDString(MaxUint64) = %q", got)
	}
	if got := parseFlexibleIDString(json.Number("0")); got != "" {
		t.Fatalf("parseFlexibleIDString(0) = %q, want empty", got)
	}
	if got := parseFlexibleIDString(json.Number("-42")); got != "" {
		t.Fatalf("parseFlexibleIDString(-42) = %q, want empty", got)
	}
	if got := parseFlexibleIDString(json.Number("1e5")); got != "100000" {
		t.Fatalf("parseFlexibleIDString(1e5) = %q, want 100000", got)
	}
	if got := parseFlexibleIDString(json.Number("1e30")); got != "" {
		t.Fatalf("parseFlexibleIDString(1e30 overflow) = %q, want empty", got)
	}

	if got := parseFlexibleUnix(json.Number("9007199254740995")); got != 9007199254740995 {
		t.Fatalf("parseFlexibleUnix(2^53+3) = %d", got)
	}
	if got := parseFlexibleUnix(json.Number("1796300000.9")); got != 1796300000 {
		t.Fatalf("parseFlexibleUnix(decimal) = %d", got)
	}
	if got := parseFlexibleUnix(" 1796300000 "); got != 1796300000 {
		t.Fatalf("parseFlexibleUnix(trimmed string) = %d", got)
	}

	if got := parseFlexibleTimestamp(json.Number("1796300100")); got != "2026-12-03T12:15:00Z" {
		t.Fatalf("parseFlexibleTimestamp(int) = %q", got)
	}
	if got := parseFlexibleTimestamp(json.Number("1796300100.5")); got != "2026-12-03T12:15:00Z" {
		t.Fatalf("parseFlexibleTimestamp(decimal) = %q", got)
	}
	if got := parseFlexibleTimestamp(json.Number("0")); got != "" {
		t.Fatalf("parseFlexibleTimestamp(0) = %q, want empty", got)
	}
	if got := parseFlexibleTimestamp(json.Number("0.5")); got != "" {
		t.Fatalf("parseFlexibleTimestamp(0.5) = %q, want empty", got)
	}
}

func TestLiveRoomIDSelfHealsAcrossStoreLoadAndSave(t *testing.T) {
	t.Parallel()

	const (
		exactRoomID   int64 = 7000000000000000368
		exactRoomStr        = "7000000000000000368"
		corruptRoomID int64 = 7000000000000000512
	)

	store, cacheDir := openSavePerfStore(t)
	liveDir := filepath.Join(cacheDir, "douyin", "synth_sec_uid", "lives", exactRoomStr)
	testutil.NoError(t, os.MkdirAll(liveDir, 0o700))

	// Simulate an existing corrupted row already saved with a float64-rounded roomId
	// alongside the exact roomIdStr.
	if _, err := store.SaveLiveItem(liveDir, ItemMetadata{
		Version: 1,
		Site:    "douyin",
		Kind:    "live",
		ID:      "live:" + exactRoomStr,
		Status:  "recording",
		Title:   "Synthetic Corrupted Live",
		Author:  ItemAuthor{Site: "douyin", UID: "synth_sec_uid", Name: "SynthAnchor"},
		Live: &LiveRecordingInfo{
			RoomID:    corruptRoomID,
			RoomIDStr: exactRoomStr,
			WebRID:    "999888777",
			LiveSince: 1796300000,
			StartedAt: "2026-12-03T12:13:20Z",
		},
	}); err != nil {
		t.Fatalf("seed corrupted SaveLiveItem: %v", err)
	}

	// Loading via Store.GetItem parses through ParseItemMetadata and self-heals RoomID.
	loaded, ok, err := store.GetItem("douyin:live:" + exactRoomStr)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if loaded.Live == nil || loaded.Live.RoomID != exactRoomID || loaded.Live.RoomIDStr != exactRoomStr {
		t.Fatalf("loaded Live = %+v, want RoomID=%d RoomIDStr=%q", loaded.Live, exactRoomID, exactRoomStr)
	}

	// Subsequent checkpoint/save persists the repaired exact 64-bit roomId to item.json and SQLite.
	if _, err := store.SaveLiveItem(liveDir, loaded); err != nil {
		t.Fatalf("healed SaveLiveItem: %v", err)
	}
	rawDisk, err := os.ReadFile(filepath.Join(liveDir, "item.json"))
	if err != nil {
		t.Fatalf("ReadFile(item.json): %v", err)
	}
	if !strings.Contains(string(rawDisk), `"roomId": 7000000000000000368`) &&
		!strings.Contains(string(rawDisk), `"roomId":7000000000000000368`) {
		t.Fatalf("item.json did not persist healed exact roomId: %s", string(rawDisk))
	}
	reloaded, err := ParseItemMetadata(rawDisk)
	if err != nil {
		t.Fatalf("ParseItemMetadata(disk): %v", err)
	}
	if reloaded.Live == nil || reloaded.Live.RoomID != exactRoomID || reloaded.Live.RoomIDStr != exactRoomStr {
		t.Fatalf("reloaded Live = %+v, want RoomID=%d RoomIDStr=%q", reloaded.Live, exactRoomID, exactRoomStr)
	}
}
