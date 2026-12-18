package live

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/hlsremux"
)

// liveFinalizeToleranceSec bounds how far the converted duration may differ
// from the source timeline. Real Bilibili parts differ by under 0.02 s (the
// audio and video tracks end a fraction of a frame apart).
const liveFinalizeToleranceSec = 1.0

const (
	// defaultFinalizeStallTimeout aborts a conversion only when zero I/O progress
	// occurs for this duration (rather than imposing a fixed total wall-clock cap
	// on multi-gigabyte parts).
	defaultFinalizeStallTimeout = 2 * time.Minute
	finalizeWriteBufferSize     = 4 << 20 // 4 MiB sequential write buffer
)

// errFinalizeStalled indicates that live MP4 conversion made no I/O progress
// within the stall watchdog interval.
var errFinalizeStalled = hlsremux.ErrFinalizeStalled

// errFinalizeNoMediaSamples indicates an fMP4 .part contains a valid
// fragmented init header (and optional audio-only fragments) with no decodable
// video samples.
var errFinalizeNoMediaSamples = hlsremux.ErrNoMediaSamples

// isValidFragmentedLiveMP4 delegates to the shared Layer 1 fMP4 structural validator.
func isValidFragmentedLiveMP4(parsed *mp4.File, fileSize int64) bool {
	return hlsremux.IsValidFragmentedMP4(parsed, fileSize)
}

// liveTracksWithSamples delegates to the shared Layer 1 track-sample inspector.
func liveTracksWithSamples(f *mp4.File) (keptIDs []uint32, hasVideo bool, emptyCount int, totalSamples uint64, hasUnknownTrack bool) {
	keptIDs, hasVideo, _, emptyCount, totalSamples, hasUnknownTrack = hlsremux.TracksWithSamples(f)
	return keptIDs, hasVideo, emptyCount, totalSamples, hasUnknownTrack
}

type finalizeStallTimeoutKey struct{}

type finalizeAudioOnlyKey struct{}

// withAudioOnlyFinalize marks a conversion as belonging to a part recorded
// from an audio-only stream (DEC-113): finalize then accepts an MP4 without a
// video track. Only parts persisted as audio-only may set it, so video parts
// keep rejecting (and discarding) video-less output exactly as before.
func withAudioOnlyFinalize(ctx context.Context, audioOnly bool) context.Context {
	if !audioOnly {
		return ctx
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, finalizeAudioOnlyKey{}, true)
}

func finalizeAudioOnlyFromContext(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(finalizeAudioOnlyKey{}).(bool)
	return v
}

// withFinalizeStallTimeout returns a child context overriding the no-progress
// stall watchdog duration used by finalizeLivePart when d > 0.
func withFinalizeStallTimeout(ctx context.Context, d time.Duration) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if d <= 0 {
		return ctx
	}
	return context.WithValue(ctx, finalizeStallTimeoutKey{}, d)
}

func finalizeStallTimeoutFromContext(ctx context.Context) time.Duration {
	if ctx != nil {
		if d, ok := ctx.Value(finalizeStallTimeoutKey{}).(time.Duration); ok && d > 0 {
			return d
		}
	}
	return defaultFinalizeStallTimeout
}

type progressContextReadSeeker struct {
	rs           io.ReadSeeker
	ctx          context.Context
	lastProgress *atomic.Int64
	pos          int64
	posKnown     bool
}

func newProgressContextReadSeeker(rs io.ReadSeeker, ctx context.Context, lastProgress *atomic.Int64) *progressContextReadSeeker {
	return &progressContextReadSeeker{
		rs:           rs,
		ctx:          ctx,
		lastProgress: lastProgress,
		pos:          0,
		posKnown:     true,
	}
}

func (f *progressContextReadSeeker) Read(p []byte) (int, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := f.rs.Read(p)
	if n > 0 {
		if f.posKnown {
			f.pos += int64(n)
		}
		f.lastProgress.Store(time.Now().UnixNano())
	}
	if ctxErr := f.ctx.Err(); ctxErr != nil {
		return 0, ctxErr
	}
	return n, err
}

func (f *progressContextReadSeeker) Seek(offset int64, whence int) (int64, error) {
	if err := f.ctx.Err(); err != nil {
		return 0, err
	}
	if f.posKnown {
		if (whence == io.SeekStart && offset == f.pos) || (whence == io.SeekCurrent && offset == 0) {
			return f.pos, nil
		}
	}
	pos, err := f.rs.Seek(offset, whence)
	if err != nil {
		f.posKnown = false
		return pos, err
	}
	f.pos = pos
	f.posKnown = true
	f.lastProgress.Store(time.Now().UnixNano())
	return pos, nil
}

// finalizeLivePart defragments a recorded fMP4 .part into a progressive MP4
// with moov before mdat via shared Layer 1 hlsremux.FinalizeFMP4.
func finalizeLivePart(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
	f, err := os.Open(partPath)
	if err != nil {
		return download.MuxTrackSummary{}, err
	}
	defer f.Close()
	return finalizeLivePartFromReadSeeker(ctx, f, finalPath)
}

func finalizeLivePartFromReadSeeker(ctx context.Context, src io.ReadSeeker, finalPath string) (download.MuxTrackSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o700); err != nil {
		return download.MuxTrackSummary{}, err
	}
	out, err := os.CreateTemp(filepath.Dir(finalPath), ".trace-live-*.part")
	if err != nil {
		return download.MuxTrackSummary{}, err
	}
	name := out.Name()
	defer os.Remove(name)

	audioOnly := finalizeAudioOnlyFromContext(ctx)
	finRes, err := hlsremux.FinalizeFMP4(ctx, src, out, hlsremux.FinalizeOptions{
		StallTimeout:    finalizeStallTimeoutFromContext(ctx),
		AllowAudioOnly:  audioOnly,
		WriteBufferSize: finalizeWriteBufferSize,
	})
	if err != nil {
		_ = out.Close()
		return download.MuxTrackSummary{}, err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return download.MuxTrackSummary{}, err
	}
	if err := out.Close(); err != nil {
		return download.MuxTrackSummary{}, err
	}
	summary, err := download.InspectMP4StructureContext(ctx, name)
	if err != nil {
		return summary, err
	}
	if finRes.WrittenBytes != summary.FileBytes {
		return summary, fmt.Errorf("直播录像输出长度校验失败（写入 %d，磁盘 %d）", finRes.WrittenBytes, summary.FileBytes)
	}
	summary.SHA256 = finRes.SHA256
	if !finalizedLivePartMode(summary, audioOnly) || finRes.SourceDurationSec > 0 && math.Abs(summary.DurationSec-finRes.SourceDurationSec) > liveFinalizeToleranceSec {
		return summary, errors.New("直播录像轨道或时长校验失败")
	}
	if err := ctx.Err(); err != nil {
		return summary, err
	}
	if err := os.Rename(name, finalPath); err != nil {
		return summary, err
	}
	return summary, nil
}

// finalizedLivePart reports whether an MP4 is a converted recording: a video
// track, moov before mdat and a positive duration.
func finalizedLivePart(summary download.MuxTrackSummary) bool {
	return finalizedLivePartMode(summary, false)
}

// finalizedLivePartMode is finalizedLivePart for a part of known mode: an
// audio-only part must carry an audio track and no video track.
func finalizedLivePartMode(summary download.MuxTrackSummary, audioOnly bool) bool {
	video, audio := false, false
	for _, handler := range summary.Handlers {
		video = video || handler == "vide"
		audio = audio || handler == "soun"
	}
	if audioOnly {
		return audio && !video && summary.MoovBeforeMdat && summary.DurationSec > 0
	}
	return video && summary.MoovBeforeMdat && summary.DurationSec > 0
}
