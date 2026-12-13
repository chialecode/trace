package live

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

func TestAsyncPartWriterCheckpointDoesNotStallBehindSlowSessionSave(t *testing.T) {
	t.Parallel()

	mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
	clock := newFakeAdvanceClock(time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC))
	mgr.SetNowFunc(clock.Now)
	mgr.checkpointInterval = 5 * time.Second
	mgr.stagedCheckpointInterval = 15 * time.Second
	mgr.stagedBusyCheckpointInterval = 30 * time.Second
	mgr.diskCheckInterval = 10 * time.Minute

	sess := regressionLiveSession(t, lib)
	itemJSONPath := filepath.Join(sess.itemDir, "item.json")
	beforeDiskJSON, err := os.ReadFile(itemJSONPath)
	if err != nil {
		t.Fatalf("ReadFile(item.json): %v", err)
	}

	var cpCalls atomic.Int32
	lib.OnSaved(func(library.ItemMetadata) {
		cpCalls.Add(1)
	})

	// Simulate an in-flight slow USB-HDD commitSessionMeta / saveSession holding
	// sess.saveMu (e.g. a 17s-88s WriteJSONAtomic + f.Sync on a busy external HDD).
	sess.saveMu.Lock()
	var saveMuUnlocked sync.Once
	unlockSaveMu := func() { saveMuUnlocked.Do(func() { sess.saveMu.Unlock() }) }
	t.Cleanup(unlockSaveMu)

	stagedPath, f := openTestPartFile(t, t.TempDir(), "part-001.mp4.part")
	cpInt, stagedInt, busyInt := mgr.stagedCheckpointIntervals()
	w := newHLSPartWriter(mgr, sess, f, "part-001.mp4.part", site.Bilibili, true, cpInt, stagedInt, busyInt, 10*time.Minute, defaultHLSWriteQueueMaxBytes, nil)

	// Enqueue first fragment (immediate checkpoint), +15s routine checkpoint, and
	// forceCP checkpoint while sess.saveMu is continuously held!
	pushAndWait := func(seq int64, payload []byte, force bool) {
		t.Helper()
		if err := w.Enqueue(context.Background(), hlsWriteItem{
			fragment:        payload,
			seq:             seq,
			hasSeq:          true,
			seqAt:           clock.Now(),
			segDur:          1.0,
			forceCheckpoint: force,
		}); err != nil {
			t.Fatalf("Enqueue seq=%d: %v", seq, err)
		}
		waitWriterChunks(t, &w.completedChunks, seq)
	}

	pushAndWait(1, []byte("frag-01-payload-"), false)
	if cpCalls.Load() != 1 {
		t.Fatalf("t=0s cpCalls = %d, want 1 while sess.saveMu is held", cpCalls.Load())
	}

	clock.Advance(15 * time.Second)
	pushAndWait(2, []byte("frag-02-payload-"), false)
	if cpCalls.Load() != 2 {
		t.Fatalf("t=15s cpCalls = %d, want 2 while sess.saveMu is held", cpCalls.Load())
	}

	clock.Advance(1 * time.Second)
	pushAndWait(3, []byte("frag-03-payload-"), true)
	if cpCalls.Load() != 3 {
		t.Fatalf("forceCP cpCalls = %d, want 3 while sess.saveMu is held", cpCalls.Load())
	}

	written, closeErr := w.CloseAndWait()
	if closeErr != nil {
		t.Fatalf("CloseAndWait while sess.saveMu held: %v", closeErr)
	}
	if written != 48 {
		t.Fatalf("written = %d, want 48", written)
	}

	// SQLite index must hold the exact fsynced checkpoint boundary while on-disk
	// item.json remained completely untouched (zero slow HDD WriteJSONAtomic calls).
	got, ok, err := lib.GetItemMetaOnly(sess.itemMeta.ItemKey)
	if err != nil || !ok || got.Live == nil {
		t.Fatalf("GetItemMetaOnly: ok=%v err=%v", ok, err)
	}
	if got.Live.PendingFile != "part-001.mp4.part" || got.Live.PendingBytes != 48 || got.Live.LastSequence != 3 {
		t.Fatalf("SQLite checkpoint mismatch: %+v", got.Live)
	}
	afterDiskJSON, err := os.ReadFile(itemJSONPath)
	if err != nil {
		t.Fatalf("ReadFile(item.json) after checkpoints: %v", err)
	}
	if !bytes.Equal(afterDiskJSON, beforeDiskJSON) {
		t.Fatal("routine checkpoints unexpectedly rewrote on-disk item.json")
	}

	// Releasing sess.saveMu and running saveSession (e.g. exit/restart handoff)
	// persists the full checkpoint boundary cleanly to on-disk item.json.
	unlockSaveMu()
	if err := mgr.saveSession(sess); err != nil {
		t.Fatalf("saveSession: %v", err)
	}
	finalDiskRaw, err := os.ReadFile(itemJSONPath)
	if err != nil {
		t.Fatalf("ReadFile(item.json) after saveSession: %v", err)
	}
	var finalDisk library.ItemMetadata
	if err := json.Unmarshal(finalDiskRaw, &finalDisk); err != nil {
		t.Fatalf("Unmarshal(item.json): %v", err)
	}
	if finalDisk.Live == nil || finalDisk.Live.PendingFile != "part-001.mp4.part" || finalDisk.Live.PendingBytes != 48 || finalDisk.Live.LastSequence != 3 {
		t.Fatalf("saveSession did not flush final checkpoint to item.json: %+v", finalDisk.Live)
	}
	if _, statErr := os.Stat(stagedPath); statErr != nil {
		t.Fatalf("staged .part missing: %v", statErr)
	}
}

func TestIndexOnlyCheckpointCrashRecoveryTruncatesTailAndCompletesItem(t *testing.T) {
	t.Parallel()

	mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
	stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
	mgr.SetStagingRoot(stagingRoot)

	initBytes, fragBytes := regressionLiveSamples(t)
	validPart := append(append([]byte(nil), initBytes...), fragBytes...)

	sess := regressionLiveSession(t, lib)
	stagedPath := mgr.stagingPartPath(sess.itemMeta.ItemKey, "part-001.mp4.part")
	if err := os.MkdirAll(filepath.Dir(stagedPath), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(stagedPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	// Write valid fMP4 via asyncPartWriter so checkpoint is persisted ONLY to
	// local SQLite (not item.json), then append unwritten crash-tail bytes past
	// the SQLite checkpoint boundary to simulate a hard process kill.
	w := newHLSPartWriter(mgr, sess, f, "part-001.mp4.part", site.Bilibili, true, 5*time.Second, 15*time.Second, 30*time.Second, 10*time.Minute, defaultHLSWriteQueueMaxBytes, nil)
	if err := w.Enqueue(context.Background(), hlsWriteItem{
		initBytes: initBytes,
		fragment:  fragBytes,
		seq:       77,
		hasSeq:    true,
		seqAt:     time.Now(),
		segDur:    1.0,
	}); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	written, err := w.CloseAndWait()
	if err != nil || written != int64(len(validPart)) {
		t.Fatalf("CloseAndWait = (%d, %v), want (%d, nil)", written, err, len(validPart))
	}

	// Confirm item.json on disk never received PendingBytes, while SQLite did.
	rawDisk, err := os.ReadFile(filepath.Join(sess.itemDir, "item.json"))
	if err != nil {
		t.Fatal(err)
	}
	var diskMeta library.ItemMetadata
	if err := json.Unmarshal(rawDisk, &diskMeta); err != nil {
		t.Fatal(err)
	}
	if diskMeta.Live != nil && diskMeta.Live.PendingBytes != 0 {
		t.Fatalf("expected item.json PendingBytes == 0 before session save, got %d", diskMeta.Live.PendingBytes)
	}

	// Append corrupted crash tail past checkpointed PendingBytes.
	appendFile, err := os.OpenFile(stagedPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appendFile.Write([]byte("corrupt-uncheckpointed-crash-tail")); err != nil {
		_ = appendFile.Close()
		t.Fatal(err)
	}
	_ = appendFile.Close()

	// Next-boot recovery reads SQLite checkpoint, truncates the crash tail,
	// finalizes part-001.mp4, commits complete item.json, and removes staged .part!
	mgr.RecoverOrphanParts()

	recovered, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
	if err != nil || !ok || recovered.Live == nil {
		t.Fatalf("GetItem after recovery: ok=%v err=%v", ok, err)
	}
	if recovered.Status != "complete" || len(recovered.PendingParts) != 0 || len(recovered.Live.Segments) != 1 || recovered.Live.Segments[0].File != "part-001.mp4" {
		t.Fatalf("expected complete recovered item, got status=%q pending=%v segments=%+v",
			recovered.Status, recovered.PendingParts, recovered.Live.Segments)
	}
	waitUntilFileAbsent(t, stagedPath, 3*time.Second)
}
