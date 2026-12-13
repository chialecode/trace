package library

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestSaveRecordingCheckpointIndexOnlySkipsSlowDiskAndPreservesProgress(t *testing.T) {
	// Serial (no t.Parallel): installs package-level writeItemJSONHook.
	store, cacheDir := openSavePerfStore(t)

	liveDir := filepath.Join(cacheDir, "bilibili", "8001", "lives", "8001-1796300000")
	if err := os.MkdirAll(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	part1Data := []byte("synthetic-finalized-part-1")
	if err := os.WriteFile(filepath.Join(liveDir, "part-001.mp4"), part1Data, 0o600); err != nil {
		t.Fatal(err)
	}
	part2Data := []byte("synthetic-finalized-part-2")
	if err := os.WriteFile(filepath.Join(liveDir, "part-002.mp4"), part2Data, 0o600); err != nil {
		t.Fatal(err)
	}

	initial, err := store.SaveLiveItem(liveDir, ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "live",
		ID:           "live:8001:1796300000",
		Status:       "recording",
		Title:        "Slow USB HDD Checkpoint Isolation",
		Author:       ItemAuthor{Site: "bilibili", Mid: 8001, Name: "SyntheticHost"},
		PendingParts: []string{"part-002.mp4.part", "part-003.mp4.part"},
		Media: []MediaFile{{
			Role:     "live_segment",
			Path:     "part-001.mp4",
			Bytes:    int64(len(part1Data)),
			SHA256:   testSHA256Hex(part1Data),
			Duration: 10,
		}},
		Live: &LiveRecordingInfo{
			RoomID:    8001,
			LiveSince: 1796300000,
			Codec:     "avc",
			Segments: []LiveSegmentInfo{{
				File:        "part-001.mp4",
				Bytes:       int64(len(part1Data)),
				SHA256:      testSHA256Hex(part1Data),
				DurationSec: 10.0,
			}},
		},
	})
	if err != nil {
		t.Fatalf("initial SaveLiveItem: %v", err)
	}

	itemJSONPath := filepath.Join(liveDir, "item.json")
	beforeDiskJSON, err := os.ReadFile(itemJSONPath)
	if err != nil {
		t.Fatalf("ReadFile(item.json): %v", err)
	}

	// Block a concurrent SaveLiveItem for the SAME liveDir inside WriteJSONAtomic
	// to simulate a multi-second USB-HDD f.Sync() stall while finalizing part-002.mp4.
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	var diskWrites atomic.Int32
	writeItemJSONHookMu.Lock()
	writeItemJSONHook = func(path string) {
		diskWrites.Add(1)
		if pathKey(path) == pathKey(itemJSONPath) {
			enterOnce.Do(func() { close(entered) })
			<-release
		}
	}
	writeItemJSONHookMu.Unlock()
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(release) })
		writeItemJSONHookMu.Lock()
		writeItemJSONHook = nil
		writeItemJSONHookMu.Unlock()
	})

	var onSavedCount atomic.Int32
	store.OnSaved(func(ItemMetadata) {
		onSavedCount.Add(1)
	})

	// Launch SaveLiveItem committing finalized part-002.mp4 with an older snapshot
	// where part-003.mp4.part has PendingBytes=0.
	part2CommitMeta := initial
	part2CommitMeta.PendingParts = []string{"part-003.mp4.part"}
	part2CommitMeta.Media = append(slices.Clone(initial.Media), MediaFile{
		Role:     "live_segment",
		Path:     "part-002.mp4",
		Bytes:    int64(len(part2Data)),
		SHA256:   testSHA256Hex(part2Data),
		Duration: 10,
	})
	live2 := *initial.Live
	live2.Segments = append(slices.Clone(initial.Live.Segments), LiveSegmentInfo{
		File:        "part-002.mp4",
		Bytes:       int64(len(part2Data)),
		SHA256:      testSHA256Hex(part2Data),
		DurationSec: 10.0,
	})
	part2CommitMeta.Live = &live2

	saveDone := make(chan error, 1)
	go func() {
		_, sErr := store.SaveLiveItem(liveDir, part2CommitMeta)
		saveDone <- sErr
	}()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SaveLiveItem to block inside simulated slow WriteJSONAtomic")
	}

	// While SaveLiveItem holds s.lockItemDir(liveDir) in WriteJSONAtomic,
	// SaveRecordingCheckpointIndexOnly MUST complete immediately without disk I/O!
	cpDone := make(chan error, 1)
	go func() {
		cpMeta := initial
		cpLive := *initial.Live
		cpLive.PendingFile = "part-003.mp4.part"
		cpLive.PendingBytes = 65536
		cpLive.PendingDuration = 15.5
		cpLive.HasSequence = true
		cpLive.LastSequence = 142
		cpLive.LastSequenceAt = "2026-12-13T12:00:00Z"
		cpLive.Incidents = []LiveIncident{{Kind: LiveIncidentReconnect, At: "2026-12-13T11:59:50Z", Part: "part-003.mp4.part", Count: 1}}
		cpMeta.Live = &cpLive
		_, cErr := store.SaveRecordingCheckpointIndexOnly(liveDir, cpMeta)
		cpDone <- cErr
	}()

	select {
	case cErr := <-cpDone:
		if cErr != nil {
			t.Fatalf("SaveRecordingCheckpointIndexOnly failed: %v", cErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("SaveRecordingCheckpointIndexOnly stalled while SaveLiveItem was blocked in slow HDD WriteJSONAtomic")
	}

	if got := diskWrites.Load(); got != 1 {
		t.Fatalf("diskWrites = %d, want 1 (only blocked SaveLiveItem, zero from index-only checkpoint)", got)
	}
	if got := onSavedCount.Load(); got != 1 {
		t.Fatalf("onSavedCount = %d, want 1 after index-only checkpoint", got)
	}
	duringMeta, ok, err := store.GetItemMetaOnly(initial.ItemKey)
	if err != nil || !ok || duringMeta.Live == nil {
		t.Fatalf("GetItemMetaOnly during slow save: ok=%v err=%v", ok, err)
	}
	if duringMeta.Live.PendingFile != "part-003.mp4.part" || duringMeta.Live.PendingBytes != 65536 || duringMeta.Live.LastSequence != 142 {
		t.Fatalf("index-only checkpoint not visible in SQLite: %+v", duringMeta.Live)
	}
	// On-disk item.json must still be untouched before SaveLiveItem is released.
	midDiskJSON, err := os.ReadFile(itemJSONPath)
	if err != nil || !bytes.Equal(midDiskJSON, beforeDiskJSON) {
		t.Fatalf("index-only checkpoint unexpectedly touched on-disk item.json: err=%v", err)
	}

	// Now release slow SaveLiveItem: its commit must add part-002.mp4 AND preserve
	// the newer index-only checkpoint for still-pending part-003.mp4.part!
	releaseOnce.Do(func() { close(release) })
	select {
	case sErr := <-saveDone:
		if sErr != nil {
			t.Fatalf("SaveLiveItem after release: %v", sErr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for SaveLiveItem to finish after release")
	}

	afterMeta, ok, err := store.GetItemMetaOnly(initial.ItemKey)
	if err != nil || !ok || afterMeta.Live == nil {
		t.Fatalf("GetItemMetaOnly after SaveLiveItem: ok=%v err=%v", ok, err)
	}
	if len(afterMeta.Media) != 2 || !slices.Equal(afterMeta.PendingParts, []string{"part-003.mp4.part"}) {
		t.Fatalf("expected part-002 finalized and part-003 pending, got media=%+v pending=%v", afterMeta.Media, afterMeta.PendingParts)
	}
	if afterMeta.Live.PendingFile != "part-003.mp4.part" || afterMeta.Live.PendingBytes != 65536 || afterMeta.Live.LastSequence != 142 {
		t.Fatalf("slow SaveLiveItem clobbered newer SQLite checkpoint: %+v", afterMeta.Live)
	}

	// RefreshIndex while Status == "recording" must ALSO preserve the newer SQLite checkpoint
	// instead of reverting to the older on-disk item.json.
	if _, err := store.RefreshIndex(); err != nil {
		t.Fatalf("RefreshIndex: %v", err)
	}
	refreshed, ok, err := store.GetItemMetaOnly(initial.ItemKey)
	if err != nil || !ok || refreshed.Live == nil {
		t.Fatalf("GetItemMetaOnly after RefreshIndex: ok=%v err=%v", ok, err)
	}
	if refreshed.Live.PendingFile != "part-003.mp4.part" || refreshed.Live.PendingBytes != 65536 || refreshed.Live.LastSequence != 142 {
		t.Fatalf("RefreshIndex clobbered active SQLite checkpoint: %+v", refreshed.Live)
	}

	// Intentional seq_reset clearing HasSequence at the SAME PendingBytes via
	// SaveLiveItem must NOT be overwritten by the earlier SQLite sequence state.
	resetMeta := refreshed
	resetLive := *refreshed.Live
	resetLive.HasSequence = false
	resetLive.LastSequence = 0
	resetLive.LastSequenceAt = ""
	resetMeta.Live = &resetLive
	if _, err := store.SaveLiveItem(liveDir, resetMeta); err != nil {
		t.Fatalf("SaveLiveItem seq_reset: %v", err)
	}
	afterReset, ok, err := store.GetItemMetaOnly(initial.ItemKey)
	if err != nil || !ok || afterReset.Live == nil {
		t.Fatalf("GetItemMetaOnly after seq_reset: ok=%v err=%v", ok, err)
	}
	if afterReset.Live.HasSequence || afterReset.Live.LastSequence != 0 || afterReset.Live.LastSequenceAt != "" {
		t.Fatalf("seq_reset sequence clear was unexpectedly restored: %+v", afterReset.Live)
	}
	if afterReset.Live.PendingFile != "part-003.mp4.part" || afterReset.Live.PendingBytes != 65536 {
		t.Fatalf("seq_reset altered pending bytes unexpectedly: %+v", afterReset.Live)
	}

	// Advancing to a strictly newer PendingFile (e.g. HLS -> FLV part rollover
	// where HasSequence is false) must take the newer part's cleared sequence state
	// when an older SaveLiveItem snapshot completes afterwards.
	part4Meta := afterReset
	part4Meta.PendingParts = []string{"part-003.mp4.part", "part-004.mp4.part"}
	if _, err := store.SaveLiveItem(liveDir, part4Meta); err != nil {
		t.Fatalf("SaveLiveItem register part-004: %v", err)
	}
	cpPart4 := part4Meta
	cpPart4Live := *part4Meta.Live
	cpPart4Live.PendingFile = "part-004.mp4.part"
	cpPart4Live.PendingBytes = 8192
	cpPart4Live.PendingDuration = 2.0
	cpPart4Live.HasSequence = false
	cpPart4Live.LastSequence = 0
	cpPart4Live.LastSequenceAt = ""
	cpPart4.Live = &cpPart4Live
	if _, err := store.SaveRecordingCheckpointIndexOnly(liveDir, cpPart4); err != nil {
		t.Fatalf("SaveRecordingCheckpointIndexOnly part-004: %v", err)
	}
	stalePart3 := part4Meta
	stalePart3Live := *part4Meta.Live
	stalePart3Live.PendingFile = "part-003.mp4.part"
	stalePart3Live.PendingBytes = 65536
	stalePart3Live.HasSequence = true
	stalePart3Live.LastSequence = 142
	stalePart3Live.LastSequenceAt = "2026-12-13T12:00:00Z"
	stalePart3.Live = &stalePart3Live
	if _, err := store.SaveLiveItem(liveDir, stalePart3); err != nil {
		t.Fatalf("SaveLiveItem stale part-003: %v", err)
	}
	afterRollover, ok, err := store.GetItemMetaOnly(initial.ItemKey)
	if err != nil || !ok || afterRollover.Live == nil {
		t.Fatalf("GetItemMetaOnly after rollover: ok=%v err=%v", ok, err)
	}
	if afterRollover.Live.PendingFile != "part-004.mp4.part" || afterRollover.Live.PendingBytes != 8192 || afterRollover.Live.HasSequence || afterRollover.Live.LastSequence != 0 {
		t.Fatalf("expected newer part-004 checkpoint with cleared sequence preserved, got %+v", afterRollover.Live)
	}
}

func TestSaveRecordingCheckpointIndexOnlyFinalizedNoOpAndUnindexedFallback(t *testing.T) {
	t.Parallel()
	store, cacheDir := openSavePerfStore(t)

	// 1. Unindexed item falls back cleanly to full SaveRecordingCheckpoint (writes item.json + indexes).
	unindexedDir := filepath.Join(cacheDir, "douyin", "8002", "lives", "live_8002_1")
	if err := os.MkdirAll(unindexedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	saved, err := store.SaveRecordingCheckpointIndexOnly(unindexedDir, ItemMetadata{
		Version:      1,
		Site:         "douyin",
		Kind:         "live",
		ID:           "8002_1",
		Status:       "recording",
		Title:        "Unindexed Fallback",
		PendingParts: []string{"part-001.mp4.part"},
		Live: &LiveRecordingInfo{
			RoomIDStr:    "8002_1",
			PendingFile:  "part-001.mp4.part",
			PendingBytes: 2048,
		},
	})
	if err != nil {
		t.Fatalf("unindexed SaveRecordingCheckpointIndexOnly: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(unindexedDir, "item.json")); statErr != nil {
		t.Fatalf("expected unindexed fallback to write item.json: %v", statErr)
	}
	if saved.Live == nil || saved.Live.PendingBytes != 2048 {
		t.Fatalf("unexpected fallback saved live: %+v", saved.Live)
	}

	// 2. Once an item transitions out of "recording" to "complete", a stale
	// index-only checkpoint must be a safe no-op and never resurrect "recording".
	part1 := []byte("completed-part-bytes")
	if err := os.WriteFile(filepath.Join(unindexedDir, "part-001.mp4"), part1, 0o600); err != nil {
		t.Fatal(err)
	}
	doneMeta := saved
	doneMeta.Status = "complete"
	doneMeta.PendingParts = nil
	doneMeta.Media = []MediaFile{{
		Role:     "live_segment",
		Path:     "part-001.mp4",
		Bytes:    int64(len(part1)),
		SHA256:   testSHA256Hex(part1),
		Duration: 5,
	}}
	doneLive := *saved.Live
	doneLive.PendingFile = ""
	doneLive.PendingBytes = 0
	doneLive.StopReason = "ended"
	doneMeta.Live = &doneLive
	if _, err := store.SaveLiveItem(unindexedDir, doneMeta); err != nil {
		t.Fatalf("SaveLiveItem complete: %v", err)
	}

	staleMeta := saved
	staleLive := *saved.Live
	staleLive.PendingBytes = 9999
	staleMeta.Live = &staleLive
	got, err := store.SaveRecordingCheckpointIndexOnly(unindexedDir, staleMeta)
	if err != nil {
		t.Fatalf("stale SaveRecordingCheckpointIndexOnly: %v", err)
	}
	if got.Status != "complete" || got.Live.PendingBytes != 0 {
		t.Fatalf("stale checkpoint mutated finalized item: status=%q live=%+v", got.Status, got.Live)
	}
	reloaded, ok, err := store.GetItemMetaOnly(saved.ItemKey)
	if err != nil || !ok || reloaded.Status != "complete" || reloaded.Live.PendingBytes != 0 {
		t.Fatalf("finalized SQLite row mutated by stale checkpoint: ok=%v err=%v status=%q live=%+v", ok, err, reloaded.Status, reloaded.Live)
	}
}
