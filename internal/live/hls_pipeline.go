package live

import (
	"context"
	"os"
	"sync"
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

type hlsChunkMeta struct {
	seq    int64
	hasSeq bool
	seqAt  time.Time
	segDur float64
}

// hlsPartWriter adapts asyncPartWriter to HLS fMP4 segments, tracking
// cumulative segment duration and EXT-X-MEDIA-SEQUENCE checkpoint state.
type hlsPartWriter struct {
	*asyncPartWriter[hlsChunkMeta]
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
	// Protocol checkpoint state owned exclusively by the asyncPartWriter goroutine.
	var (
		totalDur     float64
		lastCPSeq    int64
		lastCPHasSeq bool
		lastCPSeqAt  time.Time
	)
	return &hlsPartWriter{
		asyncPartWriter: newAsyncPartWriter(asyncPartWriterConfig[hlsChunkMeta]{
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
			syncOp:               "hls_fsync",
			syncFn:               syncFn,
			onChunkWrittenLocked: func(meta hlsChunkMeta) (float64, bool) {
				totalDur += meta.segDur
				if meta.hasSeq {
					sess.lastSequence = meta.seq
					sess.hasSequence = true
					sess.lastSequenceAt = meta.seqAt
				}
				lastCPSeq, lastCPHasSeq, lastCPSeqAt = meta.seq, meta.hasSeq, meta.seqAt
				return totalDur, lastCPHasSeq
			},
			applyCheckpoint: func(meta *library.ItemMetadata) {
				meta.Live.LastSequence, meta.Live.HasSequence = lastCPSeq, lastCPHasSeq
				if !lastCPSeqAt.IsZero() {
					meta.Live.LastSequenceAt = lastCPSeqAt.UTC().Format(time.RFC3339Nano)
				}
			},
		}),
	}
}

// Enqueue submits a validated fragment (and optional deferred init header) to the
// background disk writer, applying backpressure only when queued bytes exceed maxBytes.
func (w *hlsPartWriter) Enqueue(ctx context.Context, item hlsWriteItem) error {
	return w.enqueue(ctx, partWriteChunk[hlsChunkMeta]{
		prefix: item.initBytes,
		data:   item.fragment,
		meta: hlsChunkMeta{
			seq:    item.seq,
			hasSeq: item.hasSeq,
			seqAt:  item.seqAt,
			segDur: item.segDur,
		},
		forceCheckpoint: item.forceCheckpoint,
	})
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
