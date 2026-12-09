package live

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func waitWriterChunks(t *testing.T, counter *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if counter.Load() >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for completedChunks >= %d (got %d)", want, counter.Load())
}

func openTestPartFile(t *testing.T, dir, name string) (string, *os.File) {
	t.Helper()
	partPath := filepath.Join(dir, name)
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		t.Fatalf("OpenFile(%s): %v", partPath, err)
	}
	return partPath, f
}

func TestAsyncPartWriterQueueBackpressureAndOversizedChunk(t *testing.T) {
	t.Parallel()

	mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
	mgr.diskCheckInterval = 10 * time.Minute
	sess := regressionLiveSession(t, lib)

	syncEntered := make(chan struct{})
	releaseSync := make(chan struct{})
	var syncEnteredOnce, releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseSync) })
	})

	partPath, f := openTestPartFile(t, sess.itemDir, "part-001.mp4.part")
	w := newAsyncPartWriter(asyncPartWriterConfig[float64]{
		m:                    mgr,
		sess:                 sess,
		f:                    f,
		partBase:             "part-001.mp4.part",
		siteID:               site.Bilibili,
		cpInterval:           5 * time.Second,
		stagedCPInterval:     15 * time.Second,
		stagedBusyCPInterval: 30 * time.Second,
		diskCheckInterval:    10 * time.Minute,
		maxBytes:             32,
		syncOp:               "hls_fsync",
		syncFn: func(target PartTarget) error {
			syncEnteredOnce.Do(func() {
				close(syncEntered)
				<-releaseSync
			})
			return target.Sync()
		},
		onChunkWrittenLocked: func(dur float64) (float64, bool) {
			return dur, true
		},
	})

	chunk1 := bytes.Repeat([]byte("A"), 24)
	chunk2 := bytes.Repeat([]byte("B"), 24)
	chunk3 := bytes.Repeat([]byte("C"), 24)
	oversized := bytes.Repeat([]byte("D"), 128) // > maxBytes (32)

	// Chunk 1 enters writer goroutine and blocks inside syncFn.
	if err := w.enqueue(context.Background(), partWriteChunk[float64]{data: chunk1, meta: 1.0}); err != nil {
		t.Fatalf("enqueue chunk1: %v", err)
	}
	select {
	case <-syncEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for chunk1 fsync to enter gate")
	}

	// Queue was drained by chunk1, so chunk2 (24 <= 32) enqueues without blocking.
	if err := w.enqueue(context.Background(), partWriteChunk[float64]{data: chunk2, meta: 2.0}); err != nil {
		t.Fatalf("enqueue chunk2: %v", err)
	}

	// Chunk3 (24 + 24 > 32) must block on queue backpressure until writer drains chunk2.
	chunk3Done := make(chan error, 1)
	go func() {
		chunk3Done <- w.enqueue(context.Background(), partWriteChunk[float64]{data: chunk3, meta: 3.0})
	}()

	// A separate canceled context must abort backpressured enqueue promptly without poisoning the writer.
	cancelCtx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := w.enqueue(cancelCtx, partWriteChunk[float64]{data: []byte("1234567890123456"), meta: 2.5}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on full queue, got %v", err)
	}
	select {
	case err := <-chunk3Done:
		t.Fatalf("chunk3 unblocked prematurely while sync gate was held: err=%v", err)
	default:
	}

	// Release sync gate -> chunk3 unblocks and completes cleanly.
	releaseOnce.Do(func() { close(releaseSync) })
	select {
	case err := <-chunk3Done:
		if err != nil {
			t.Fatalf("chunk3 enqueue after gate release: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for backpressured chunk3 to unblock")
	}
	waitWriterChunks(t, &w.completedChunks, 3)

	// Oversized single chunk (> maxBytes) must still succeed when queue is empty (no deadlock).
	if err := w.enqueue(context.Background(), partWriteChunk[float64]{data: oversized, meta: 4.0}); err != nil {
		t.Fatalf("enqueue oversized chunk: %v", err)
	}

	written, err := w.CloseAndWait()
	if err != nil {
		t.Fatalf("CloseAndWait: %v", err)
	}
	want := bytes.Join([][]byte{chunk1, chunk2, chunk3, oversized}, nil)
	if written != int64(len(want)) {
		t.Fatalf("written = %d, want %d", written, len(want))
	}
	got, err := os.ReadFile(partPath)
	if err != nil {
		t.Fatalf("ReadFile(.part): %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("part file contents mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
}

func TestAsyncPartWriterFatalErrorPropagationAndPriority(t *testing.T) {
	t.Parallel()

	t.Run("SyncErrorUnblocksBackpressuredSender", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		mgr.diskCheckInterval = 10 * time.Minute
		sess := regressionLiveSession(t, lib)

		syncEntered := make(chan struct{})
		releaseSync := make(chan struct{})
		var syncOnce, releaseOnce sync.Once
		t.Cleanup(func() {
			releaseOnce.Do(func() { close(releaseSync) })
		})

		enospc := &os.PathError{Op: "sync", Path: "part-001.mp4.part", Err: syscall.ENOSPC}
		_, f := openTestPartFile(t, sess.itemDir, "part-001.mp4.part")
		w := newAsyncPartWriter(asyncPartWriterConfig[struct{}]{
			m:                 mgr,
			sess:              sess,
			f:                 f,
			partBase:          "part-001.mp4.part",
			siteID:            site.Bilibili,
			cpInterval:        5 * time.Second,
			diskCheckInterval: 10 * time.Minute,
			maxBytes:          16,
			syncFn: func(PartTarget) error {
				syncOnce.Do(func() { close(syncEntered) })
				<-releaseSync
				return enospc
			},
		})

		if err := w.enqueue(context.Background(), partWriteChunk[struct{}]{data: bytes.Repeat([]byte("x"), 12)}); err != nil {
			t.Fatalf("enqueue chunk1: %v", err)
		}
		select {
		case <-syncEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for syncFn")
		}
		// Fill the 16-byte queue so the next enqueue blocks.
		if err := w.enqueue(context.Background(), partWriteChunk[struct{}]{data: bytes.Repeat([]byte("y"), 12)}); err != nil {
			t.Fatalf("enqueue chunk2: %v", err)
		}

		blockedErrCh := make(chan error, 1)
		go func() {
			blockedErrCh <- w.enqueue(context.Background(), partWriteChunk[struct{}]{data: bytes.Repeat([]byte("z"), 12)})
		}()

		select {
		case err := <-blockedErrCh:
			t.Fatalf("expected chunk3 to block on full queue before fatal sync error, got %v", err)
		case <-time.After(15 * time.Millisecond):
		}

		releaseOnce.Do(func() { close(releaseSync) })

		select {
		case err := <-blockedErrCh:
			if !errors.Is(err, syscall.ENOSPC) {
				t.Fatalf("blocked sender got err=%v, want ENOSPC", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for blocked sender to unblock on fatal sync error")
		}

		select {
		case <-w.ErrCh():
		case <-time.After(3 * time.Second):
			t.Fatal("ErrCh was not closed after fatal sync error")
		}
		if err := w.Err(); !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("Err() = %v, want ENOSPC", err)
		}

		// Fatal error takes priority over a canceled caller context on subsequent enqueue calls.
		canceledCtx, cancel := context.WithCancel(context.Background())
		cancel()
		if err := w.enqueue(canceledCtx, partWriteChunk[struct{}]{data: []byte("late")}); !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("enqueue after fatal error with canceled ctx = %v, want ENOSPC", err)
		}

		_, closeErr := w.CloseAndWait()
		if !errors.Is(closeErr, syscall.ENOSPC) {
			t.Fatalf("CloseAndWait err = %v, want ENOSPC", closeErr)
		}
	})

	t.Run("DestVolumeStagedByteAccountingTriggersStorageFatal", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		clock := newFakeAdvanceClock(time.Date(2026, 12, 9, 14, 0, 0, 0, time.UTC))
		mgr.SetNowFunc(clock.Now)

		stagingRoot := filepath.Join(t.TempDir(), "live-staging")
		if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		mgr.mu.Lock()
		mgr.stagingRoot = stagingRoot
		mgr.minFreeBytes = 1 << 30
		mgr.stagingLowWaterBytes = 8 << 30
		mgr.volumeProbeFunc = func(dir string) VolumeStorageInfo {
			if strings.HasPrefix(cleanLiveDirKey(dir), cleanLiveDirKey(stagingRoot)) {
				return VolumeStorageInfo{VolumeID: "VOL_SSD", SeekPenaltyKnown: true, IncursSeekPenalty: false}
			}
			return VolumeStorageInfo{VolumeID: "VOL_HDD", SeekPenaltyKnown: true, IncursSeekPenalty: true}
		}
		// Destination HDD has 1 GiB + 512 bytes free; once 1024 staged bytes are accounted,
		// effective free drops below the 1 GiB floor.
		mgr.freeBytesFunc = func(dir string) (uint64, error) {
			if strings.HasPrefix(cleanLiveDirKey(dir), cleanLiveDirKey(stagingRoot)) {
				return 20 << 30, nil
			}
			return (1 << 30) + 512, nil
		}
		mgr.mu.Unlock()

		sess := regressionLiveSession(t, lib)
		stagedPath, f := openTestPartFile(t, stagingRoot, "part-001.mp4.part")
		mgr.registerStagedPart(stagedPath, sess.itemDir, "VOL_HDD")
		t.Cleanup(func() { mgr.unregisterStagedPart(stagedPath) })
		mgr.mu.Lock()
		sess.activePartPath = stagedPath
		mgr.mu.Unlock()

		w := newAsyncPartWriter(asyncPartWriterConfig[struct{}]{
			m:                    mgr,
			sess:                 sess,
			f:                    f,
			partBase:             "part-001.mp4.part",
			siteID:               site.Douyin,
			isStaged:             true,
			cpInterval:           5 * time.Second,
			stagedCPInterval:     15 * time.Second,
			stagedBusyCPInterval: 30 * time.Second,
			diskCheckInterval:    5 * time.Second,
		})
		t.Cleanup(func() { _, _ = w.CloseAndWait() })

		// First chunk writes 1024 bytes, updating stagedBytesForDir(VOL_HDD)=1024.
		clock.Advance(5 * time.Second)
		if err := w.enqueue(context.Background(), partWriteChunk[struct{}]{data: bytes.Repeat([]byte("S"), 1024)}); err != nil {
			t.Fatalf("enqueue: %v", err)
		}

		select {
		case <-w.ErrCh():
		case <-time.After(3 * time.Second):
			t.Fatal("expected destination volume staged-byte accounting to trigger fatal storage error")
		}
		_, closeErr := w.CloseAndWait()
		var se *site.Error
		if !errors.As(closeErr, &se) || se.Kind != site.ErrKindStorage {
			t.Fatalf("CloseAndWait err = %v, want site.ErrKindStorage", closeErr)
		}
	})

	t.Run("StagingLowWaterRolloverAndHardFloor", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		clock := newFakeAdvanceClock(time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC))
		mgr.SetNowFunc(clock.Now)

		stagingRoot := filepath.Join(t.TempDir(), "live-staging")
		if err := os.MkdirAll(stagingRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		var stagingFree atomic.Uint64
		stagingFree.Store(5 << 30) // < 8 GiB rollover watermark, >= 1 GiB hard floor

		var logMu sync.Mutex
		var rolloverLogs int
		mgr.SetLogFunc(func(_ string, msg string) {
			if strings.Contains(msg, "live staging rollover:") && strings.Contains(msg, "reason=staging_low_space") {
				logMu.Lock()
				rolloverLogs++
				logMu.Unlock()
			}
		})

		mgr.mu.Lock()
		mgr.stagingRoot = stagingRoot
		mgr.minFreeBytes = 1 << 30
		mgr.stagingLowWaterBytes = 8 << 30
		mgr.freeBytesFunc = func(dir string) (uint64, error) {
			if strings.HasPrefix(cleanLiveDirKey(dir), cleanLiveDirKey(stagingRoot)) {
				return stagingFree.Load(), nil
			}
			return 50 << 30, nil
		}
		mgr.mu.Unlock()

		sess := regressionLiveSession(t, lib)
		_, f := openTestPartFile(t, stagingRoot, "part-001.mp4.part")
		w := newAsyncPartWriter(asyncPartWriterConfig[struct{}]{
			m:                    mgr,
			sess:                 sess,
			f:                    f,
			partBase:             "part-001.mp4.part",
			siteID:               site.Bilibili,
			isStaged:             true,
			cpInterval:           5 * time.Second,
			stagedCPInterval:     15 * time.Second,
			stagedBusyCPInterval: 30 * time.Second,
			diskCheckInterval:    5 * time.Second,
		})
		t.Cleanup(func() { _, _ = w.CloseAndWait() })

		// First disk check at +5s: < 8 GiB -> rollover requested, non-fatal, logged once.
		clock.Advance(5 * time.Second)
		if err := w.enqueue(context.Background(), partWriteChunk[struct{}]{data: []byte("chunk1")}); err != nil {
			t.Fatalf("enqueue chunk1: %v", err)
		}
		waitWriterChunks(t, &w.completedChunks, 1)
		if !w.RolloverRequested() {
			t.Fatal("expected RolloverRequested() == true when staging free < 8 GiB")
		}
		if err := w.Err(); err != nil {
			t.Fatalf("unexpected fatal error above 1 GiB hard floor: %v", err)
		}

		// Second disk check at +10s still at 5 GiB -> rollover log must not repeat.
		clock.Advance(5 * time.Second)
		if err := w.enqueue(context.Background(), partWriteChunk[struct{}]{data: []byte("chunk2")}); err != nil {
			t.Fatalf("enqueue chunk2: %v", err)
		}
		waitWriterChunks(t, &w.completedChunks, 2)
		logMu.Lock()
		gotLogs := rolloverLogs
		logMu.Unlock()
		if gotLogs != 1 {
			t.Fatalf("staging rollover log count = %d, want 1", gotLogs)
		}

		// Drop staging free below 1 GiB hard floor -> must become fatal ErrKindStorage.
		stagingFree.Store(512 << 20)
		clock.Advance(5 * time.Second)
		if err := w.enqueue(context.Background(), partWriteChunk[struct{}]{data: []byte("chunk3")}); err != nil {
			t.Fatalf("enqueue chunk3: %v", err)
		}
		select {
		case <-w.ErrCh():
		case <-time.After(3 * time.Second):
			t.Fatal("expected staging < 1 GiB hard floor to close ErrCh")
		}
		_, closeErr := w.CloseAndWait()
		var se *site.Error
		if !errors.As(closeErr, &se) || se.Kind != site.ErrKindStorage {
			t.Fatalf("CloseAndWait hard floor err = %v, want site.ErrKindStorage", closeErr)
		}
	})

	t.Run("PrioritizePartWriteErr", func(t *testing.T) {
		t.Parallel()
		ioErr := &os.PathError{Op: "sync", Path: "part-001.mp4.part", Err: syscall.ENOSPC}
		netErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "connection closed"}
		riskErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindRiskControl, Message: "412"}
		authErr := &site.Error{Site: site.Douyin, Kind: site.ErrKindAuthRequired, Message: "401"}

		cases := []struct {
			name      string
			streamErr error
			ioErr     error
			want      error
		}{
			{"nil_ioErr_preserves_streamErr", netErr, nil, netErr},
			{"nil_streamErr_returns_ioErr", nil, ioErr, ioErr},
			{"canceled_overridden_by_ioErr", context.Canceled, ioErr, ioErr},
			{"rollover_overridden_by_ioErr", newSegmentRolloverError("staging_low_space"), ioErr, ioErr},
			{"non_global_network_overridden_by_ioErr", netErr, ioErr, ioErr},
			{"risk_control_preserved_over_ioErr", riskErr, ioErr, riskErr},
			{"auth_required_preserved_over_ioErr", authErr, ioErr, authErr},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := prioritizePartWriteErr(tc.streamErr, tc.ioErr)
				if !errors.Is(got, tc.want) {
					t.Fatalf("prioritizePartWriteErr(%v, %v) = %v, want %v", tc.streamErr, tc.ioErr, got, tc.want)
				}
			})
		}
	})
}

func TestAsyncPartWriterStagedCheckpointCadenceAndAdapters(t *testing.T) {
	t.Parallel()

	t.Run("CanCheckpointFalseDefersManifestWhileStillSyncing", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		clock := newFakeAdvanceClock(time.Date(2026, 12, 9, 16, 0, 0, 0, time.UTC))
		mgr.SetNowFunc(clock.Now)

		sess := regressionLiveSession(t, lib)
		var cpCalls atomic.Int32
		lib.OnSaved(func(library.ItemMetadata) { cpCalls.Add(1) })
		var syncCalls atomic.Int32

		_, f := openTestPartFile(t, t.TempDir(), "part-001.mp4.part")
		w := newAsyncPartWriter(asyncPartWriterConfig[bool]{
			m:                    mgr,
			sess:                 sess,
			f:                    f,
			partBase:             "part-001.mp4.part",
			siteID:               site.Bilibili,
			isStaged:             true,
			cpInterval:           5 * time.Second,
			stagedCPInterval:     15 * time.Second,
			stagedBusyCPInterval: 30 * time.Second,
			diskCheckInterval:    10 * time.Minute,
			syncFn: func(target PartTarget) error {
				syncCalls.Add(1)
				return target.Sync()
			},
			onChunkWrittenLocked: func(allowCP bool) (float64, bool) {
				return 2.0, allowCP
			},
		})

		// While canCheckpoint=false, SSD sync runs at t=0s and t=5s, but item.json checkpoint is skipped.
		if err := w.enqueue(context.Background(), partWriteChunk[bool]{data: []byte("01234567"), meta: false, forceCheckpoint: true}); err != nil {
			t.Fatalf("enqueue 1: %v", err)
		}
		waitWriterChunks(t, &w.completedChunks, 1)
		if syncCalls.Load() != 1 || cpCalls.Load() != 0 {
			t.Fatalf("t=0s canCheckpoint=false: got sync=%d cp=%d, want 1, 0", syncCalls.Load(), cpCalls.Load())
		}

		clock.Advance(5 * time.Second)
		if err := w.enqueue(context.Background(), partWriteChunk[bool]{data: []byte("89abcdef"), meta: false}); err != nil {
			t.Fatalf("enqueue 2: %v", err)
		}
		waitWriterChunks(t, &w.completedChunks, 2)
		if syncCalls.Load() != 2 || cpCalls.Load() != 0 {
			t.Fatalf("t=5s canCheckpoint=false: got sync=%d cp=%d, want 2, 0", syncCalls.Load(), cpCalls.Load())
		}

		// Additional unsynced bytes flushed on CloseAndWait still fsync without saving manifest when canCheckpoint=false.
		clock.Advance(1 * time.Second)
		if err := w.enqueue(context.Background(), partWriteChunk[bool]{data: []byte("tail"), meta: false}); err != nil {
			t.Fatalf("enqueue 3: %v", err)
		}
		waitWriterChunks(t, &w.completedChunks, 3)
		written, err := w.CloseAndWait()
		if err != nil {
			t.Fatalf("CloseAndWait: %v", err)
		}
		if written != 20 || syncCalls.Load() != 3 || cpCalls.Load() != 0 {
			t.Fatalf("after close with canCheckpoint=false: written=%d sync=%d cp=%d, want 20, 3, 0", written, syncCalls.Load(), cpCalls.Load())
		}
	})

	t.Run("HLSAndFLVAdapterMetadataIsolation", func(t *testing.T) {
		t.Parallel()
		clock := newFakeAdvanceClock(time.Date(2026, 12, 9, 17, 0, 0, 0, time.UTC))

		// 1. HLS adapter writes deferred initBytes + fragment and persists LastSequence/LastSequenceAt.
		hlsMgr, hlsLib, _ := regressionRecorder(t, http.NotFoundHandler())
		hlsMgr.SetNowFunc(clock.Now)
		hlsSess := regressionLiveSession(t, hlsLib)
		hlsPath, hlsFile := openTestPartFile(t, hlsSess.itemDir, "part-001.mp4.part")
		hlsW := newHLSPartWriter(hlsMgr, hlsSess, hlsFile, "part-001.mp4.part", site.Bilibili, false, 5*time.Second, 15*time.Second, 30*time.Second, 10*time.Minute, 0, nil)
		seqAt := clock.Now().Add(123 * time.Millisecond)
		if err := hlsW.Enqueue(context.Background(), hlsWriteItem{
			initBytes: []byte("INIT"),
			fragment:  []byte("FRAG1"),
			seq:       42,
			hasSeq:    true,
			seqAt:     seqAt,
			segDur:    1.5,
		}); err != nil {
			t.Fatalf("hls Enqueue 1: %v", err)
		}
		if err := hlsW.Enqueue(context.Background(), hlsWriteItem{
			fragment: []byte("FRAG2"),
			seq:      43,
			hasSeq:   true,
			seqAt:    seqAt.Add(time.Second),
			segDur:   2.0,
		}); err != nil {
			t.Fatalf("hls Enqueue 2: %v", err)
		}
		hlsBytes, err := hlsW.CloseAndWait()
		if err != nil || hlsBytes != 14 {
			t.Fatalf("hls CloseAndWait: bytes=%d err=%v, want 14/nil", hlsBytes, err)
		}
		hlsRaw, err := os.ReadFile(hlsPath)
		if err != nil || string(hlsRaw) != "INITFRAG1FRAG2" {
			t.Fatalf("hls .part = %q (err=%v), want INITFRAG1FRAG2", string(hlsRaw), err)
		}
		hlsMeta, ok, err := hlsLib.GetItem(hlsSess.itemMeta.ItemKey)
		if err != nil || !ok || hlsMeta.Live == nil {
			t.Fatalf("GetItem(hls): ok=%v err=%v", ok, err)
		}
		if !hlsMeta.Live.HasSequence || hlsMeta.Live.LastSequence != 43 ||
			hlsMeta.Live.LastSequenceAt != seqAt.Add(time.Second).UTC().Format(time.RFC3339Nano) ||
			hlsMeta.Live.PendingBytes != 14 || hlsMeta.Live.PendingDuration != 3.5 {
			t.Fatalf("unexpected HLS checkpoint: %+v", hlsMeta.Live)
		}

		// 2. FLV adapter copies caller scratch buffer, clears HLS sequence fields, and persists Codec.
		flvMgr, flvLib, _ := regressionRecorder(t, http.NotFoundHandler())
		flvMgr.SetNowFunc(clock.Now)
		flvSess := regressionLiveSession(t, flvLib)
		flvSess.itemMeta.Live.LastSequence = 99
		flvSess.itemMeta.Live.HasSequence = true
		flvPath, flvFile := openTestPartFile(t, flvSess.itemDir, "part-002.mp4.part")
		flvW := newFLVPartWriter(flvMgr, flvSess, flvFile, flvPath, "part-002.mp4.part", site.Douyin, false, 5*time.Second, 15*time.Second, 30*time.Second, 10*time.Minute, 0, nil)
		scratch := []byte("GOP1")
		if _, err := flvW.Write(scratch); err != nil {
			t.Fatalf("flv Write: %v", err)
		}
		// Mutate caller scratch buffer before EnqueueCheckpoint to verify owned copy isolation.
		copy(scratch, "XXXX")
		if err := flvW.EnqueueCheckpoint(context.Background(), 2.5, "hevc", true); err != nil {
			t.Fatalf("flv EnqueueCheckpoint: %v", err)
		}
		flvBytes, err := flvW.CloseAndWait()
		if err != nil || flvBytes != 4 {
			t.Fatalf("flv CloseAndWait: bytes=%d err=%v, want 4/nil", flvBytes, err)
		}
		flvRaw, err := os.ReadFile(flvPath)
		if err != nil || string(flvRaw) != "GOP1" {
			t.Fatalf("flv .part = %q (err=%v), want GOP1", string(flvRaw), err)
		}
		flvMeta, ok, err := flvLib.GetItem(flvSess.itemMeta.ItemKey)
		if err != nil || !ok || flvMeta.Live == nil {
			t.Fatalf("GetItem(flv): ok=%v err=%v", ok, err)
		}
		if flvMeta.Live.Codec != "hevc" || flvMeta.Live.HasSequence || flvMeta.Live.LastSequence != 0 ||
			flvMeta.Live.PendingFile != "part-002.mp4.part" || flvMeta.Live.PendingBytes != 4 || flvMeta.Live.PendingDuration != 2.5 {
			t.Fatalf("unexpected FLV checkpoint: %+v", flvMeta.Live)
		}
	})
}

func TestAsyncPartWriterSlowIOLogOpNames(t *testing.T) {
	// Serial (no t.Parallel): temporarily adjusts package-level slowLiveIOThreshold.
	orig := slowLiveIOThreshold
	slowLiveIOThreshold = 5 * time.Millisecond
	t.Cleanup(func() { slowLiveIOThreshold = orig })

	mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
	var logMu sync.Mutex
	var logs []string
	mgr.SetLogFunc(func(level, msg string) {
		logMu.Lock()
		logs = append(logs, level+": "+msg)
		logMu.Unlock()
	})
	slowSync := func(target PartTarget) error {
		time.Sleep(10 * time.Millisecond)
		return target.Sync()
	}

	hlsSess := regressionLiveSession(t, lib)
	_, hlsFile := openTestPartFile(t, hlsSess.itemDir, "part-001.mp4.part")
	hlsW := newHLSPartWriter(mgr, hlsSess, hlsFile, "part-001.mp4.part", site.Bilibili, false, 5*time.Second, 15*time.Second, 30*time.Second, 10*time.Minute, 0, slowSync)
	if err := hlsW.Enqueue(context.Background(), hlsWriteItem{fragment: []byte("hls"), seq: 1, hasSeq: true, seqAt: time.Now(), segDur: 1}); err != nil {
		t.Fatalf("hls Enqueue: %v", err)
	}
	if _, err := hlsW.CloseAndWait(); err != nil {
		t.Fatalf("hls CloseAndWait: %v", err)
	}

	flvSess := regressionLiveSession(t, lib)
	flvPath, flvFile := openTestPartFile(t, flvSess.itemDir, "part-002.mp4.part")
	flvW := newFLVPartWriter(mgr, flvSess, flvFile, flvPath, "part-002.mp4.part", site.Douyin, false, 5*time.Second, 15*time.Second, 30*time.Second, 10*time.Minute, 0, slowSync)
	_, _ = flvW.Write([]byte("flv"))
	if err := flvW.EnqueueCheckpoint(context.Background(), 1.0, "avc", false); err != nil {
		t.Fatalf("flv EnqueueCheckpoint: %v", err)
	}
	if _, err := flvW.CloseAndWait(); err != nil {
		t.Fatalf("flv CloseAndWait: %v", err)
	}

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "live slow_io: op=hls_fsync") {
		t.Fatalf("missing op=hls_fsync slow_io log:\n%s", joined)
	}
	if !strings.Contains(joined, "live slow_io: op=flv_fsync") {
		t.Fatalf("missing op=flv_fsync slow_io log:\n%s", joined)
	}
}

func TestAsyncPartWriterCloseAndWaitDrainAndIdempotency(t *testing.T) {
	t.Parallel()

	mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
	mgr.diskCheckInterval = 10 * time.Minute
	sess := regressionLiveSession(t, lib)

	syncEntered := make(chan struct{})
	releaseSync := make(chan struct{})
	var syncEnteredOnce, releaseOnce sync.Once
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseSync) })
	})

	partPath, f := openTestPartFile(t, sess.itemDir, "part-001.mp4.part")
	w := newAsyncPartWriter(asyncPartWriterConfig[float64]{
		m:                 mgr,
		sess:              sess,
		f:                 f,
		partBase:          "part-001.mp4.part",
		siteID:            site.Bilibili,
		cpInterval:        5 * time.Second,
		diskCheckInterval: 10 * time.Minute,
		maxBytes:          1 << 20,
		syncFn: func(target PartTarget) error {
			syncEnteredOnce.Do(func() {
				close(syncEntered)
				<-releaseSync
			})
			return target.Sync()
		},
		onChunkWrittenLocked: func(dur float64) (float64, bool) {
			return dur, true
		},
	})

	var want bytes.Buffer
	first := []byte("chunk-00|")
	want.Write(first)
	if err := w.enqueue(context.Background(), partWriteChunk[float64]{data: first, meta: 0.5}); err != nil {
		t.Fatalf("enqueue first: %v", err)
	}
	select {
	case <-syncEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first sync gate")
	}

	// Queue multiple follow-up chunks while the writer goroutine is blocked in first fsync.
	for i := 1; i <= 5; i++ {
		payload := []byte("chunk-0" + string(rune('0'+i)) + "|")
		want.Write(payload)
		if err := w.enqueue(context.Background(), partWriteChunk[float64]{data: payload, meta: float64(i) + 0.5}); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}

	// Initiate CloseAndWait BEFORE releasing the gate so all 5 queued chunks must drain on close.
	type closeResult struct {
		written int64
		err     error
	}
	closeResCh := make(chan closeResult, 1)
	go func() {
		n, err := w.CloseAndWait()
		closeResCh <- closeResult{written: n, err: err}
	}()

	// Wait until CloseAndWait has marked the writer closed before verifying rejection.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		w.mu.Lock()
		isClosed := w.closed
		w.mu.Unlock()
		if isClosed {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if err := w.enqueue(context.Background(), partWriteChunk[float64]{data: []byte("rejected"), meta: 99}); !errors.Is(err, context.Canceled) {
		t.Fatalf("enqueue after CloseAndWait started = %v, want context.Canceled", err)
	}

	releaseOnce.Do(func() { close(releaseSync) })

	var res closeResult
	select {
	case res = <-closeResCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for CloseAndWait to drain")
	}
	if res.err != nil {
		t.Fatalf("CloseAndWait err: %v", res.err)
	}
	if res.written != int64(want.Len()) {
		t.Fatalf("CloseAndWait written = %d, want %d", res.written, want.Len())
	}

	// Second CloseAndWait call must be idempotent and return identical results.
	written2, err2 := w.CloseAndWait()
	if err2 != nil || written2 != res.written {
		t.Fatalf("second CloseAndWait = (%d, %v), want (%d, nil)", written2, err2, res.written)
	}

	got, err := os.ReadFile(partPath)
	if err != nil {
		t.Fatalf("ReadFile(.part): %v", err)
	}
	if !bytes.Equal(got, want.Bytes()) {
		t.Fatalf("drained .part = %q, want %q", string(got), want.String())
	}

	meta, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if meta.Live.PendingBytes != res.written || meta.Live.PendingDuration != 5.5 {
		t.Fatalf("final checkpoint = (bytes=%d dur=%.1f), want (%d, 5.5)", meta.Live.PendingBytes, meta.Live.PendingDuration, res.written)
	}

	// File handle must be fully closed on CloseAndWait (verified via os.Remove on Windows).
	if err := os.Remove(partPath); err != nil {
		t.Fatalf("expected .part handle closed on CloseAndWait (os.Remove failed): %v", err)
	}
}
