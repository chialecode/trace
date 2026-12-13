package live

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

const defaultPartWriteQueueMaxBytes = 64 << 20 // 64 MiB lazily allocated bounded in-memory buffer

// partWriteChunk represents a single unit of sequential .part file data enqueued
// into asyncPartWriter along with its protocol-specific metadata M.
type partWriteChunk[M any] struct {
	prefix          []byte // optional leading bytes (e.g. HLS deferred EXT-X-MAP init header)
	data            []byte // primary media payload bytes
	meta            M
	forceCheckpoint bool
}

type asyncPartWriterConfig[M any] struct {
	m                    *Manager
	sess                 *recordSession
	f                    *os.File
	partBase             string
	siteID               site.ID
	isStaged             bool
	cpInterval           time.Duration
	stagedCPInterval     time.Duration
	stagedBusyCPInterval time.Duration
	diskCheckInterval    time.Duration
	maxBytes             int64
	syncOp               string // slow_io diagnostic op name ("hls_fsync" or "flv_fsync")
	syncFn               func(PartTarget) error

	// onChunkWrittenLocked runs on the single writer goroutine under m.mu
	// immediately after chunk bytes are written to f (after sess.wroteMedia and
	// sess.selectionWroteMedia are set). It updates protocol-specific session and
	// checkpoint state, returning the cumulative part duration for
	// commitSessionPart / PendingDuration and whether checkpoint persistence is
	// eligible for the written data.
	onChunkWrittenLocked func(meta M) (partDur float64, canCheckpoint bool)

	// applyCheckpoint populates protocol-specific fields on meta.Live inside
	// saveCheckpoint while m.mu and sess.cpMu are held. PendingFile,
	// PendingBytes, and PendingDuration are always populated by asyncPartWriter.
	applyCheckpoint func(meta *library.ItemMetadata)
}

// asyncPartWriter decouples .part disk writes, throttled fsync, periodic disk
// and staging free-space checks, and coalesced local SQLite checkpointing
// from the upstream HLS/FLV ingestion loop using a lazily allocated bounded FIFO
// byte queue (64 MiB default). It owns the open .part file handle exclusively,
// preserves the crash-recovery invariant (PendingBytes and protocol checkpoints
// only persist after both f.Write and f.Sync succeed), and drains all enqueued
// chunks before closing the file on CloseAndWait.
type asyncPartWriter[M any] struct {
	m                    *Manager
	sess                 *recordSession
	f                    *os.File
	partBase             string
	siteID               site.ID
	isStaged             bool
	cpInterval           time.Duration
	stagedCPInterval     time.Duration
	stagedBusyCPInterval time.Duration
	diskCheckInterval    time.Duration
	maxBytes             int64
	syncOp               string
	syncFn               func(PartTarget) error
	onChunkWrittenLocked func(meta M) (partDur float64, canCheckpoint bool)
	applyCheckpoint      func(meta *library.ItemMetadata)

	rolloverRequested atomic.Bool
	completedChunks   atomic.Int64

	mu         sync.Mutex
	queue      []partWriteChunk[M]
	queuedB    int64
	closed     bool
	fatalErr   error
	written    int64
	wakeWriter chan struct{}
	wakeSender chan struct{}
	errCh      chan struct{}
	errOnce    sync.Once
	doneCh     chan struct{}
	closeOnce  sync.Once
}

func newAsyncPartWriter[M any](cfg asyncPartWriterConfig[M]) *asyncPartWriter[M] {
	maxBytes := cfg.maxBytes
	if maxBytes <= 0 {
		maxBytes = defaultPartWriteQueueMaxBytes
	}
	diskCheckInterval := cfg.diskCheckInterval
	if diskCheckInterval <= 0 {
		diskCheckInterval = defaultDiskCheckInterval
	}
	syncOp := cfg.syncOp
	if syncOp == "" {
		syncOp = "part_fsync"
	}
	w := &asyncPartWriter[M]{
		m:                    cfg.m,
		sess:                 cfg.sess,
		f:                    cfg.f,
		partBase:             cfg.partBase,
		siteID:               cfg.siteID,
		isStaged:             cfg.isStaged,
		cpInterval:           cfg.cpInterval,
		stagedCPInterval:     cfg.stagedCPInterval,
		stagedBusyCPInterval: cfg.stagedBusyCPInterval,
		diskCheckInterval:    diskCheckInterval,
		maxBytes:             maxBytes,
		syncOp:               syncOp,
		syncFn:               cfg.syncFn,
		onChunkWrittenLocked: cfg.onChunkWrittenLocked,
		applyCheckpoint:      cfg.applyCheckpoint,
		wakeWriter:           make(chan struct{}, 1),
		wakeSender:           make(chan struct{}, 1),
		errCh:                make(chan struct{}),
		doneCh:               make(chan struct{}),
	}
	go w.run(cfg.m.now())
	return w
}

func (w *asyncPartWriter[M]) setFatal(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	if w.fatalErr == nil {
		w.fatalErr = err
	}
	w.mu.Unlock()
	w.errOnce.Do(func() { close(w.errCh) })
	select {
	case w.wakeSender <- struct{}{}:
	default:
	}
}

func (w *asyncPartWriter[M]) ErrCh() <-chan struct{} {
	return w.errCh
}

func (w *asyncPartWriter[M]) Err() error {
	w.mu.Lock()
	err := w.fatalErr
	w.mu.Unlock()
	return err
}

func (w *asyncPartWriter[M]) RolloverRequested() bool {
	return w.rolloverRequested.Load()
}

// enqueue submits a chunk to the background disk writer, applying backpressure
// only when queued bytes exceed maxBytes (an empty queue always accepts one
// chunk so chunks larger than maxBytes never deadlock).
func (w *asyncPartWriter[M]) enqueue(ctx context.Context, chunk partWriteChunk[M]) error {
	itemBytes := int64(len(chunk.prefix) + len(chunk.data))
	for {
		w.mu.Lock()
		if w.fatalErr != nil {
			err := w.fatalErr
			w.mu.Unlock()
			return err
		}
		if w.closed {
			w.mu.Unlock()
			return context.Canceled
		}
		if len(w.queue) == 0 || w.queuedB+itemBytes <= w.maxBytes {
			w.queue = append(w.queue, chunk)
			w.queuedB += itemBytes
			w.mu.Unlock()
			select {
			case w.wakeWriter <- struct{}{}:
			default:
			}
			return nil
		}
		w.mu.Unlock()

		select {
		case <-w.wakeSender:
		case <-w.errCh:
			return w.Err()
		case <-w.doneCh:
			if err := w.Err(); err != nil {
				return err
			}
			return context.Canceled
		case <-ctx.Done():
			if err := w.Err(); err != nil {
				return err
			}
			return ctx.Err()
		}
	}
}

// CloseAndWait flushes all already-enqueued chunks, persists the final fsynced
// checkpoint boundary, and closes the underlying file handle before returning.
// It is idempotent and safe to call multiple times (e.g. before rollover and in defer).
func (w *asyncPartWriter[M]) CloseAndWait() (int64, error) {
	w.closeOnce.Do(func() {
		w.mu.Lock()
		w.closed = true
		w.mu.Unlock()
		select {
		case w.wakeWriter <- struct{}{}:
		default:
		}
		<-w.doneCh
	})
	w.mu.Lock()
	written, err := w.written, w.fatalErr
	w.mu.Unlock()
	return written, err
}

func (w *asyncPartWriter[M]) run(startAt time.Time) {
	defer close(w.doneCh)

	diskTicker := time.NewTicker(w.diskCheckInterval)
	defer diskTicker.Stop()

	var (
		written           int64
		syncedBytes       int64
		checkpointedBytes int64
		lastSyncAt        time.Time
		lastCheckpointAt  time.Time
		lastDiskCheckAt   = startAt
		lastCPDur         float64
		canCheckpoint     bool
		pendingForceCP    bool
		writeFailed       bool
		diskFatal         bool
	)

	syncFile := func() error {
		syncStart := time.Now()
		var sErr error
		if w.syncFn != nil {
			sErr = w.syncFn(w.f)
		} else {
			sErr = w.f.Sync()
		}
		if sErr != nil {
			return sErr
		}
		syncedBytes = written
		lastSyncAt = w.m.now()
		if dur := time.Since(syncStart); dur >= slowLiveIOThreshold {
			w.m.logEvent("WARN", "live slow_io: op=%s site=%s room=%s part=%s bytes=%d dur_ms=%d",
				w.syncOp, liveLogSite(w.sess), liveLogRoom(w.sess), w.partBase, written, dur.Milliseconds())
		}
		return nil
	}

	flushCheckpoint := func() error {
		if written > syncedBytes {
			if err := syncFile(); err != nil {
				return err
			}
		}
		if err := w.m.saveCheckpoint(w.sess, func(meta *library.ItemMetadata) {
			if w.applyCheckpoint != nil {
				w.applyCheckpoint(meta)
			}
			meta.Live.PendingFile = w.partBase
			meta.Live.PendingBytes = written
			meta.Live.PendingDuration = lastCPDur
		}); err != nil {
			return err
		}
		checkpointedBytes = written
		lastCheckpointAt = w.m.now()
		return nil
	}

	// runDiskCheck runs throttled destination and staging disk space checks inside
	// the async writer goroutine so slow OS volume queries never stall upstream
	// playlist polling or TCP stream reads. Returns false only on fatal
	// destination/hard-floor disk full; staging low-water sets rolloverRequested
	// so the upstream loop rolls over cleanly at a frame/segment boundary.
	runDiskCheck := func() bool {
		lastDiskCheckAt = w.m.now()
		if err := w.m.checkDiskSpace(w.sess.itemDir, w.siteID); err != nil {
			diskFatal = true
			w.setFatal(err)
			return false
		}
		if w.isStaged {
			low, freeBytes := w.m.checkStagingLowWater()
			if low {
				if !w.rolloverRequested.Swap(true) {
					w.m.logEvent("INFO", "live staging rollover: site=%s room=%s part=%s reason=staging_low_space",
						liveLogSite(w.sess), liveLogRoom(w.sess), w.partBase)
				}
				// Hard floor: if the staging drive drops below minFreeBytes (1 GiB)
				// before a clean rollover boundary arrives, stop rather than exhausting
				// the OS SSD.
				w.m.mu.Lock()
				minFree := w.m.minFreeBytes
				w.m.mu.Unlock()
				if minFree > 0 && freeBytes < minFree {
					diskFatal = true
					w.setFatal(&site.Error{Site: w.siteID, Kind: site.ErrKindStorage, Message: "暂存盘可用空间不足 1 GiB，已停止录制"})
					return false
				}
			}
		}
		return true
	}

	writeBytes := func(p []byte) bool {
		n, wErr := w.f.Write(p)
		if n > 0 {
			written += int64(n)
			w.m.addSessionBytes(w.sess, int64(n))
		}
		if wErr != nil {
			writeFailed = true
			w.setFatal(wErr)
			return false
		}
		return true
	}

	for {
		w.mu.Lock()
		batch := w.queue
		w.queue = nil
		w.queuedB = 0
		closed := w.closed
		w.mu.Unlock()

		if len(batch) > 0 {
			select {
			case w.wakeSender <- struct{}{}:
			default:
			}
		} else {
			if closed {
				break
			}
			select {
			case <-w.wakeWriter:
			case <-diskTicker.C:
				if !runDiskCheck() {
					break
				}
			}
			if diskFatal {
				break
			}
			continue
		}

		for _, chunk := range batch {
			if len(chunk.prefix) > 0 {
				if !writeBytes(chunk.prefix) {
					break
				}
			}
			if len(chunk.data) > 0 || len(chunk.prefix) == 0 {
				if !writeBytes(chunk.data) {
					break
				}
			}

			var partDur float64
			canCheckpoint = true
			w.m.mu.Lock()
			w.sess.wroteMedia = true
			w.sess.selectionWroteMedia = true
			if w.onChunkWrittenLocked != nil {
				partDur, canCheckpoint = w.onChunkWrittenLocked(chunk.meta)
			}
			w.sess.segmentDuration = partDur
			w.m.mu.Unlock()

			w.m.commitSessionPart(w.sess, written, partDur)
			lastCPDur = partDur
			if chunk.forceCheckpoint {
				pendingForceCP = true
			}
		}
		if writeFailed {
			break
		}

		if w.m.now().Sub(lastDiskCheckAt) >= w.diskCheckInterval {
			if !runDiskCheck() {
				break
			}
		}

		// Coalesce fsync + checkpoint across the entire drained batch so a slow
		// disk sync never piles up one sync per fragment. Routine checkpoints
		// persist to the local SQLite index (SaveRecordingCheckpointIndexOnly)
		// without touching target-drive item.json or holding sess.saveMu; for
		// SSD-staged parts, SSD .part fsync stays at cpInterval (5s) while
		// routine checkpoint updates throttle to stagedCPInterval (15s, or 30s
		// during active background conversion).
		now := w.m.now()
		manifestInterval := w.cpInterval
		if w.isStaged {
			manifestInterval = w.stagedCPInterval
			if w.m.isBgConvertActive() && w.stagedBusyCPInterval > manifestInterval {
				manifestInterval = w.stagedBusyCPInterval
			}
		}
		shouldCheckpoint := checkpointedBytes == 0 || pendingForceCP || manifestInterval <= 0 || now.Sub(lastCheckpointAt) >= manifestInterval
		if shouldCheckpoint && written > checkpointedBytes && canCheckpoint {
			if err := flushCheckpoint(); err != nil {
				w.setFatal(err)
				break
			}
			pendingForceCP = false
		} else if w.isStaged && written > syncedBytes && (w.cpInterval <= 0 || now.Sub(lastSyncAt) >= w.cpInterval) {
			if err := syncFile(); err != nil {
				w.setFatal(err)
				break
			}
		}
		w.completedChunks.Add(int64(len(batch)))
	}

	if !writeFailed {
		if written > checkpointedBytes && canCheckpoint {
			if cpErr := flushCheckpoint(); cpErr != nil {
				w.setFatal(cpErr)
			}
		} else if written > 0 && written > syncedBytes {
			if sErr := syncFile(); sErr != nil {
				w.setFatal(sErr)
			}
		}
	}
	if cErr := w.f.Close(); cErr != nil {
		w.setFatal(cErr)
	}
	w.mu.Lock()
	w.written = written
	w.mu.Unlock()
}

// prioritizePartWriteErr selects the error to surface when closing a part
// writer. Local fatal disk/storage/write/fsync/checkpoint errors from
// asyncPartWriter take precedence over nil, context.Canceled,
// errSegmentRollover (whose final flush failed during CloseAndWait), and
// non-global stream read/close side effects caused by aborting the stream on
// writer.ErrCh(). Genuine upstream global stop errors (e.g. auth, risk_control)
// are preserved.
func prioritizePartWriteErr(streamErr, ioErr error) error {
	if ioErr == nil {
		return streamErr
	}
	if streamErr == nil ||
		errors.Is(streamErr, context.Canceled) ||
		errors.Is(streamErr, errSegmentRollover) ||
		!isGlobalLiveStopErr(streamErr) {
		return ioErr
	}
	return streamErr
}
