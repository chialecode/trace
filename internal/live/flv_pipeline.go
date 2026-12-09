package live

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

type flvWriteChunk struct {
	data            []byte
	cpDurationSec   float64
	cpCodec         string
	forceCheckpoint bool
}

// flvPartWriter decouples HTTP-FLV disk writes, fsync, periodic disk space checks,
// and item.json/SQLite checkpointing from the FLV TCP read loop using a lazily
// allocated bounded FIFO byte queue (64 MiB default), mirroring hlsPartWriter.
type flvPartWriter struct {
	m                    *Manager
	sess                 *recordSession
	f                    *os.File
	partPath             string
	partBase             string
	siteID               site.ID
	isStaged             bool
	cpInterval           time.Duration
	stagedCPInterval     time.Duration
	stagedBusyCPInterval time.Duration
	diskCheckInterval    time.Duration
	maxBytes             int64
	syncFn               func(PartTarget) error

	// Producer-only buffer (accessed strictly by FLVRemuxer.WritePart goroutine).
	pendingBuf []byte

	rolloverRequested atomic.Bool
	completedChunks   atomic.Int64

	mu         sync.Mutex
	queue      []flvWriteChunk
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

func newFLVPartWriter(
	m *Manager,
	sess *recordSession,
	f *os.File,
	partPath string,
	partBase string,
	siteID site.ID,
	isStaged bool,
	cpInterval time.Duration,
	stagedCPInterval time.Duration,
	stagedBusyCPInterval time.Duration,
	diskCheckInterval time.Duration,
	maxBytes int64,
	syncFn func(PartTarget) error,
) *flvPartWriter {
	if maxBytes <= 0 {
		maxBytes = defaultFLVWriteQueueMaxBytes
	}
	if diskCheckInterval <= 0 {
		diskCheckInterval = defaultDiskCheckInterval
	}
	w := &flvPartWriter{
		m:                    m,
		sess:                 sess,
		f:                    f,
		partPath:             partPath,
		partBase:             partBase,
		siteID:               siteID,
		isStaged:             isStaged,
		cpInterval:           cpInterval,
		stagedCPInterval:     stagedCPInterval,
		stagedBusyCPInterval: stagedBusyCPInterval,
		diskCheckInterval:    diskCheckInterval,
		maxBytes:             maxBytes,
		syncFn:               syncFn,
		wakeWriter:           make(chan struct{}, 1),
		wakeSender:           make(chan struct{}, 1),
		errCh:                make(chan struct{}),
		doneCh:               make(chan struct{}),
	}
	go w.run()
	return w
}

func (w *flvPartWriter) setFatal(err error) {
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

func (w *flvPartWriter) ErrCh() <-chan struct{} {
	return w.errCh
}

func (w *flvPartWriter) Err() error {
	w.mu.Lock()
	err := w.fatalErr
	w.mu.Unlock()
	return err
}

func (w *flvPartWriter) RolloverRequested() bool {
	return w.rolloverRequested.Load()
}

// Write implements PartTarget.Write on the FLV producer goroutine.
// It copies p out of FLVRemuxer's reusable encodeBuf into an owned slice without
// performing blocking disk I/O.
func (w *flvPartWriter) Write(p []byte) (int, error) {
	if err := w.Err(); err != nil {
		return 0, err
	}
	if len(p) == 0 {
		return 0, nil
	}
	w.pendingBuf = append(w.pendingBuf, p...)
	return len(p), nil
}

// Sync implements PartTarget.Sync as a no-op; fsync is owned and throttled by
// flvPartWriter.run().
func (w *flvPartWriter) Sync() error {
	return w.Err()
}

// EnqueueCheckpoint submits the buffered init/fragment bytes accumulated since
// the previous checkpoint to the background disk writer, applying backpressure
// only when queued bytes exceed maxBytes.
func (w *flvPartWriter) EnqueueCheckpoint(ctx context.Context, durSec float64, codec string, forceCheckpoint bool) error {
	data := w.pendingBuf
	w.pendingBuf = nil
	if len(data) == 0 {
		return w.Err()
	}
	chunk := flvWriteChunk{
		data:            data,
		cpDurationSec:   durSec,
		cpCodec:         codec,
		forceCheckpoint: forceCheckpoint,
	}
	itemBytes := int64(len(data))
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
		case <-ctx.Done():
			if err := w.Err(); err != nil {
				return err
			}
			return ctx.Err()
		}
	}
}

// CloseAndWait flushes all already-enqueued FLV fragments, persists the final
// fsynced checkpoint boundary, and closes the underlying file handle before returning.
func (w *flvPartWriter) CloseAndWait() (int64, error) {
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

func (w *flvPartWriter) run() {
	defer close(w.doneCh)

	diskTicker := time.NewTicker(w.diskCheckInterval)
	defer diskTicker.Stop()

	var (
		written           int64
		syncedBytes       int64
		checkpointedBytes int64
		lastSyncAt        time.Time
		lastCheckpointAt  time.Time
		lastDiskCheckAt   = w.m.now()
		lastCPCodec       string
		lastCPDur         float64
		pendingForceCP    bool
		writeFailed       bool
		diskFatal         bool
	)

	syncFLVFile := func() error {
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
			w.m.logEvent("WARN", "live slow_io: op=flv_fsync site=%s room=%s part=%s bytes=%d dur_ms=%d",
				liveLogSite(w.sess), liveLogRoom(w.sess), w.partBase, written, dur.Milliseconds())
		}
		return nil
	}

	flushCheckpoint := func() error {
		if written > syncedBytes {
			if err := syncFLVFile(); err != nil {
				return err
			}
		}
		if err := w.m.saveCheckpoint(w.sess, func(meta *library.ItemMetadata) {
			if lastCPCodec != "" {
				meta.Live.Codec = lastCPCodec
			}
			meta.Live.LastSequence = 0
			meta.Live.HasSequence = false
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
				// Hard floor: if staging drive somehow drops below minFreeBytes (1 GiB)
				// before a keyframe arrives, stop rather than exhausting the OS SSD.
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
			n, wErr := w.f.Write(chunk.data)
			if n > 0 {
				written += int64(n)
				w.m.addSessionBytes(w.sess, int64(n))
			}
			if wErr != nil {
				writeFailed = true
				w.setFatal(wErr)
				break
			}
			lastCPDur = chunk.cpDurationSec
			if chunk.cpCodec != "" {
				lastCPCodec = chunk.cpCodec
			}
			if chunk.forceCheckpoint {
				pendingForceCP = true
			}
			w.m.mu.Lock()
			w.sess.wroteMedia = true
			w.sess.selectionWroteMedia = true
			if chunk.cpDurationSec > w.sess.lastPartDurationSec {
				w.sess.lastPartDurationSec = chunk.cpDurationSec
			}
			w.sess.segmentDuration = chunk.cpDurationSec
			if chunk.cpCodec != "" {
				w.sess.codec = chunk.cpCodec
			}
			w.m.mu.Unlock()

			w.m.commitSessionPart(w.sess, written, chunk.cpDurationSec)
		}
		if writeFailed {
			break
		}

		if w.m.now().Sub(lastDiskCheckAt) >= w.diskCheckInterval {
			if !runDiskCheck() {
				break
			}
		}

		now := w.m.now()
		manifestInterval := w.cpInterval
		if w.isStaged {
			manifestInterval = w.stagedCPInterval
			if w.m.isBgConvertActive() && w.stagedBusyCPInterval > manifestInterval {
				manifestInterval = w.stagedBusyCPInterval
			}
		}
		shouldCheckpoint := checkpointedBytes == 0 || pendingForceCP || manifestInterval <= 0 || now.Sub(lastCheckpointAt) >= manifestInterval
		if shouldCheckpoint && written > checkpointedBytes {
			if err := flushCheckpoint(); err != nil {
				w.setFatal(err)
				break
			}
			pendingForceCP = false
		} else if w.isStaged && written > syncedBytes && (w.cpInterval <= 0 || now.Sub(lastSyncAt) >= w.cpInterval) {
			if err := syncFLVFile(); err != nil {
				w.setFatal(err)
				break
			}
		}
		w.completedChunks.Add(int64(len(batch)))
	}

	if !writeFailed {
		if written > checkpointedBytes {
			if cpErr := flushCheckpoint(); cpErr != nil {
				w.setFatal(cpErr)
			}
		} else if written > 0 && written > syncedBytes {
			if sErr := syncFLVFile(); sErr != nil {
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
