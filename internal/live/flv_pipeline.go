package live

import (
	"context"
	"os"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

type flvChunkMeta struct {
	cpDurationSec float64
	cpCodec       string
}

// flvPartWriter adapts asyncPartWriter to HTTP-FLV remuxed fMP4 output.
// It implements PartTarget on the FLV producer goroutine by buffering encoded
// bytes out of FLVRemuxer's reusable scratch buffer and submitting each GOP
// checkpoint batch into the shared bounded async writer.
type flvPartWriter struct {
	*asyncPartWriter[flvChunkMeta]

	// Producer-only buffer (accessed strictly by FLVRemuxer.WritePart goroutine).
	pendingBuf []byte
}

func newFLVPartWriter(
	m *Manager,
	sess *recordSession,
	f *os.File,
	_ string,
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
	// Protocol checkpoint state owned exclusively by the asyncPartWriter goroutine.
	var lastCPCodec string
	return &flvPartWriter{
		asyncPartWriter: newAsyncPartWriter(asyncPartWriterConfig[flvChunkMeta]{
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
			syncOp:               "flv_fsync",
			syncFn:               syncFn,
			onChunkWrittenLocked: func(meta flvChunkMeta) (float64, bool) {
				if meta.cpCodec != "" {
					lastCPCodec = meta.cpCodec
					sess.codec = meta.cpCodec
				}
				if meta.cpDurationSec > sess.lastPartDurationSec {
					sess.lastPartDurationSec = meta.cpDurationSec
				}
				return meta.cpDurationSec, true
			},
			applyCheckpoint: func(meta *library.ItemMetadata) {
				if lastCPCodec != "" {
					meta.Live.Codec = lastCPCodec
				}
				meta.Live.LastSequence = 0
				meta.Live.HasSequence = false
			},
		}),
	}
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
// asyncPartWriter.run().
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
	return w.enqueue(ctx, partWriteChunk[flvChunkMeta]{
		data: data,
		meta: flvChunkMeta{
			cpDurationSec: durSec,
			cpCodec:       codec,
		},
		forceCheckpoint: forceCheckpoint,
	})
}
