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

type hlsWriteItem struct {
	initBytes       []byte
	fragment        []byte
	seq             int64
	hasSeq          bool
	seqAt           time.Time
	segDur          float64
	forceCheckpoint bool
}

// hlsPartWriter decouples disk writes, fsync, and item.json/SQLite checkpointing
// from the HLS playlist polling and segment download loop using a bounded FIFO
// byte queue. It owns the open .part file handle exclusively, preserves the exact
// crash-recovery invariant (PendingBytes and LastSequence only persist after both
// f.Write and f.Sync succeed), and coalesces multiple queued segments into a
// single fsync + checkpoint pass when disk I/O is slow.
type hlsPartWriter struct {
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
	syncFn               func(PartTarget) error

	rolloverRequested atomic.Bool
	completedChunks   atomic.Int64

	mu         sync.Mutex
	queue      []hlsWriteItem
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

func newHLSPartWriter(
	m *Manager,
	sess *recordSession,
	f *os.File,
	partBase string,
	siteID site.ID,
	isStaged bool,
	cpInterval time.Duration,
	stagedCPInterval time.Duration,
	stagedBusyCPInterval time.Duration,
	diskCheckInterval time.Duration,
	maxBytes int64,
	syncFn func(PartTarget) error,
) *hlsPartWriter {
	if maxBytes <= 0 {
		maxBytes = defaultHLSWriteQueueMaxBytes
	}
	if diskCheckInterval <= 0 {
		diskCheckInterval = defaultDiskCheckInterval
	}
	w := &hlsPartWriter{
		m:                    m,
		sess:                 sess,
		f:                    f,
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

func (w *hlsPartWriter) setFatal(err error) {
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

func (w *hlsPartWriter) ErrCh() <-chan struct{} {
	return w.errCh
}

func (w *hlsPartWriter) Err() error {
	w.mu.Lock()
	err := w.fatalErr
	w.mu.Unlock()
	return err
}

func (w *hlsPartWriter) RolloverRequested() bool {
	return w.rolloverRequested.Load()
}

// Enqueue submits a validated fragment (and optional deferred init header) to the
// background disk writer, applying backpressure only when queued bytes exceed maxBytes.
func (w *hlsPartWriter) Enqueue(ctx context.Context, item hlsWriteItem) error {
	itemBytes := int64(len(item.initBytes) + len(item.fragment))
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
			w.queue = append(w.queue, item)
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

// CloseAndWait flushes all already-enqueued fragments, persists the final fsynced
// checkpoint boundary, and closes the underlying file handle before returning.
// It is idempotent and safe to call multiple times (e.g. before seq_reset and in defer).
func (w *hlsPartWriter) CloseAndWait() (int64, error) {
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

func (w *hlsPartWriter) run() {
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
		lastCPSeq         int64
		lastCPHasSeq      bool
		lastCPSeqAt       time.Time
		lastCPDur         float64
		totalDur          float64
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
			w.m.logEvent("WARN", "live slow_io: op=hls_fsync site=%s room=%s part=%s bytes=%d dur_ms=%d",
				liveLogSite(w.sess), liveLogRoom(w.sess), w.partBase, written, dur.Milliseconds())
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
			meta.Live.LastSequence, meta.Live.HasSequence = lastCPSeq, lastCPHasSeq
			if !lastCPSeqAt.IsZero() {
				meta.Live.LastSequenceAt = lastCPSeqAt.UTC().Format(time.RFC3339Nano)
			}
			meta.Live.PendingFile = w.partBase
			meta.Live.PendingBytes, meta.Live.PendingDuration = written, lastCPDur
		}); err != nil {
			return err
		}
		checkpointedBytes = written
		lastCheckpointAt = w.m.now()
		return nil
	}

	// runDiskCheck runs throttled destination and staging disk space checks inside
	// the async writer goroutine so slow OS volume queries never stall M3U8 polling.
	// Returns false only on fatal destination/hard-floor disk full; staging low-water
	// sets rolloverRequested so the HLS loop drains in-flight segments cleanly with zero loss.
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

		for _, item := range batch {
			if len(item.initBytes) > 0 {
				nInit, wErr := w.f.Write(item.initBytes)
				if nInit > 0 {
					written += int64(nInit)
					w.m.addSessionBytes(w.sess, int64(nInit))
				}
				if wErr != nil {
					writeFailed = true
					w.setFatal(wErr)
					break
				}
			}
			nFrag, wErr := w.f.Write(item.fragment)
			if nFrag > 0 {
				written += int64(nFrag)
				w.m.addSessionBytes(w.sess, int64(nFrag))
			}
			if wErr != nil {
				writeFailed = true
				w.setFatal(wErr)
				break
			}

			totalDur += item.segDur
			w.m.mu.Lock()
			w.sess.segmentDuration = totalDur
			w.sess.wroteMedia = true
			w.sess.selectionWroteMedia = true
			if item.hasSeq {
				w.sess.lastSequence = item.seq
				w.sess.hasSequence = true
				w.sess.lastSequenceAt = item.seqAt
			}
			w.m.mu.Unlock()

			w.m.commitSessionPart(w.sess, written, totalDur)
			lastCPSeq, lastCPHasSeq, lastCPSeqAt, lastCPDur = item.seq, item.hasSeq, item.seqAt, totalDur
			if item.forceCheckpoint {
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
		// disk sync never piles up one sync per segment. For SSD-staged parts,
		// keep SSD .part fsync at cpInterval (5s) while throttling routine HDD
		// item.json checkpoints to stagedCPInterval (15s, or 30s during active
		// background conversion).
		now := w.m.now()
		manifestInterval := w.cpInterval
		if w.isStaged {
			manifestInterval = w.stagedCPInterval
			if w.m.isBgConvertActive() && w.stagedBusyCPInterval > manifestInterval {
				manifestInterval = w.stagedBusyCPInterval
			}
		}
		shouldCheckpoint := checkpointedBytes == 0 || pendingForceCP || manifestInterval <= 0 || now.Sub(lastCheckpointAt) >= manifestInterval
		if shouldCheckpoint && written > checkpointedBytes && lastCPHasSeq {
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
		if written > checkpointedBytes && lastCPHasSeq {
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

type hlsFetchJob struct {
	seg            m3u8Segment
	targetDuration float64
	done           chan struct{}
	fragment       []byte
	fetchStart     time.Time
	fetchEnd       time.Time
	err            error
}

// hlsSegPipeline downloads steady-state HLS media segments with bounded
// concurrency while consuming and enqueueing results strictly in playlist
// sequence order, preventing single-segment network jitter from stalling
// M3U8 polling and missing segments from narrow 3-4s sliding windows.
type hlsSegPipeline struct {
	ctx         context.Context
	cancel      context.CancelFunc
	inFlight    chan *hlsFetchJob
	fetchWG     sync.WaitGroup
	doneCh      chan struct{}
	wakePoll    chan struct{}
	writerErrCh <-chan struct{}
	writerErrFn func() error
	fetchFn     func(ctx context.Context, seg m3u8Segment) ([]byte, time.Time, time.Time, error)
	consumeFn   func(ctx context.Context, notifyPoll func(), job *hlsFetchJob) error

	closeOnce sync.Once
	mu        sync.Mutex
	err       error
}

func newHLSSegPipeline(
	parentCtx context.Context,
	maxInFlight int,
	writerErrCh <-chan struct{},
	writerErrFn func() error,
	fetchFn func(ctx context.Context, seg m3u8Segment) ([]byte, time.Time, time.Time, error),
	consumeFn func(ctx context.Context, notifyPoll func(), job *hlsFetchJob) error,
) *hlsSegPipeline {
	if maxInFlight <= 0 {
		maxInFlight = defaultHLSMaxInFlightSegs
	}
	ctx, cancel := context.WithCancel(parentCtx)
	p := &hlsSegPipeline{
		ctx:         ctx,
		cancel:      cancel,
		inFlight:    make(chan *hlsFetchJob, maxInFlight),
		doneCh:      make(chan struct{}),
		wakePoll:    make(chan struct{}, 1),
		writerErrCh: writerErrCh,
		writerErrFn: writerErrFn,
		fetchFn:     fetchFn,
		consumeFn:   consumeFn,
	}
	go p.consumeLoop()
	return p
}

func (p *hlsSegPipeline) setErr(err error) {
	if err == nil {
		return
	}
	p.mu.Lock()
	if p.err == nil {
		p.err = err
	}
	p.mu.Unlock()
}

func (p *hlsSegPipeline) Err() error {
	p.mu.Lock()
	err := p.err
	p.mu.Unlock()
	return err
}

func (p *hlsSegPipeline) notifyPoll() {
	select {
	case p.wakePoll <- struct{}{}:
	default:
	}
}

func (p *hlsSegPipeline) Submit(seg m3u8Segment, targetDuration float64) error {
	if err := p.Err(); err != nil {
		return err
	}
	if err := p.ctx.Err(); err != nil {
		if pErr := p.Err(); pErr != nil {
			return pErr
		}
		return err
	}
	job := &hlsFetchJob{
		seg:            seg,
		targetDuration: targetDuration,
		done:           make(chan struct{}),
	}
	select {
	case p.inFlight <- job:
	case <-p.writerErrCh:
		if p.writerErrFn != nil {
			if wErr := p.writerErrFn(); wErr != nil {
				p.setErr(wErr)
				p.cancel()
				return wErr
			}
		}
		p.cancel()
		return context.Canceled
	case <-p.ctx.Done():
		if pErr := p.Err(); pErr != nil {
			return pErr
		}
		return p.ctx.Err()
	}

	p.fetchWG.Add(1)
	go func() {
		defer p.fetchWG.Done()
		defer close(job.done)
		job.fragment, job.fetchStart, job.fetchEnd, job.err = p.fetchFn(p.ctx, job.seg)
	}()
	return nil
}

func (p *hlsSegPipeline) consumeLoop() {
	defer close(p.doneCh)
	for job := range p.inFlight {
		if p.Err() != nil {
			continue
		}
		select {
		case <-job.done:
		case <-p.writerErrCh:
			if p.writerErrFn != nil {
				if wErr := p.writerErrFn(); wErr != nil {
					p.setErr(wErr)
				}
			}
			p.cancel()
			continue
		case <-p.ctx.Done():
			continue
		}
		if p.Err() != nil || p.ctx.Err() != nil {
			continue
		}
		if err := p.consumeFn(p.ctx, p.notifyPoll, job); err != nil {
			p.setErr(err)
			p.cancel()
		}
	}
}

// CloseAndWait closes the submission channel, waits for the ordered consumer
// and all spawned fetch goroutines to exit, and returns any pipeline error.
// When abort is false, already-submitted jobs finish draining cleanly in order.
func (p *hlsSegPipeline) CloseAndWait(abort bool) error {
	p.closeOnce.Do(func() {
		if abort {
			p.cancel()
		}
		close(p.inFlight)
		<-p.doneCh
		p.fetchWG.Wait()
		p.cancel()
	})
	return p.Err()
}
