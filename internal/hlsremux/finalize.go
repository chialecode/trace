package hlsremux

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

const defaultFinalizeWriteBufferSize = 4 << 20 // 4 MiB sequential write buffer

// ErrNoMediaSamples indicates an fMP4 contains a valid fragmented init header
// without any decodable media samples for the required track type.
var ErrNoMediaSamples = errors.New("hlsremux: 分片 MP4 缺少有效媒体样本")

// ErrFinalizeStalled indicates that progressive MP4 finalization made zero I/O
// progress within the configured stall watchdog interval.
var ErrFinalizeStalled = errors.New("hlsremux: MP4 转换读写停滞超时")

// FinalizeOptions tunes fMP4 -> progressive MP4 finalization.
type FinalizeOptions struct {
	// StallTimeout cancels conversion if zero read/write progress happens for
	// this duration. Zero disables the stall watchdog.
	StallTimeout time.Duration
	// AllowAudioOnly permits finalizing an fMP4 that carries only audio samples
	// (e.g. a separate HLS #EXT-X-MEDIA:TYPE=AUDIO rendition).
	AllowAudioOnly bool
	// WriteBufferSize overrides the buffered output writer size (default 4 MiB).
	WriteBufferSize int
	// SkipHash skips computing SHA-256 over the progressive output stream.
	SkipHash bool
	// OnProgress, when non-nil, receives throttled byte progress while streaming
	// the progressive MP4 output (writtenBytes vs estimated totalBytes).
	OnProgress func(writtenBytes, totalBytes int64)
}

// FinalizeResult summarizes a completed fMP4 -> progressive MP4 conversion.
type FinalizeResult struct {
	WrittenBytes      int64
	SHA256            string
	SourceDurationSec float64
	KeptTrackIDs      []uint32
	HasVideo          bool
	HasAudio          bool
}

// IsValidFragmentedMP4 reports whether parsed is a structurally complete,
// un-truncated fragmented MP4 matching exact fileSize: valid ftyp, moov with
// mvex and at least one track, no top-level progressive mdat, exact
// parsed.Size() == uint64(fileSize), and every fragment carrying both moof and
// mdat.
func IsValidFragmentedMP4(parsed *mp4.File, fileSize int64) bool {
	if parsed == nil || fileSize <= 0 || parsed.Ftyp == nil || parsed.Mdat != nil || !parsed.IsFragmented() {
		return false
	}
	moov := parsed.Moov
	if moov == nil && parsed.Init != nil {
		moov = parsed.Init.Moov
	}
	if moov == nil || moov.Mvex == nil || len(moov.Traks) == 0 {
		return false
	}
	if parsed.Size() != uint64(fileSize) {
		return false
	}
	for _, seg := range parsed.Segments {
		if seg == nil || len(seg.Fragments) == 0 {
			return false
		}
		for _, frag := range seg.Fragments {
			if frag == nil || frag.Moof == nil || frag.Mdat == nil {
				return false
			}
		}
	}
	return true
}

// TracksWithSamples inspects moov tracks and fragment truns to report which
// tracks carry at least one progressive or fragment sample, and whether any
// fragment references a track ID not declared in moov.
func TracksWithSamples(f *mp4.File) (keptIDs []uint32, hasVideo bool, hasAudio bool, emptyCount int, totalSamples uint64, hasUnknownTrack bool) {
	if f == nil {
		return nil, false, false, 0, 0, false
	}
	moov := f.Moov
	if moov == nil && f.Init != nil {
		moov = f.Init.Moov
	}
	if moov == nil {
		return nil, false, false, 0, 0, false
	}
	declaredIDs := make(map[uint32]struct{}, len(moov.Traks))
	for _, trak := range moov.Traks {
		if trak != nil && trak.Tkhd != nil {
			declaredIDs[trak.Tkhd.TrackID] = struct{}{}
		}
	}
	fragSamples := make(map[uint32]uint64, len(moov.Traks))
	for _, seg := range f.Segments {
		if seg == nil {
			continue
		}
		for _, frag := range seg.Fragments {
			if frag == nil || frag.Moof == nil {
				continue
			}
			for _, traf := range frag.Moof.Trafs {
				if traf == nil || traf.Tfhd == nil {
					continue
				}
				id := traf.Tfhd.TrackID
				if _, ok := declaredIDs[id]; !ok {
					hasUnknownTrack = true
				}
				for _, trun := range traf.Truns {
					if trun == nil {
						continue
					}
					n := uint64(len(trun.Samples))
					if n == 0 && trun.SampleCount() > 0 {
						n = uint64(trun.SampleCount())
					}
					fragSamples[id] += n
				}
			}
		}
	}
	for _, trak := range moov.Traks {
		if trak == nil || trak.Tkhd == nil {
			continue
		}
		id := trak.Tkhd.TrackID
		count := fragSamples[id]
		if trak.Mdia != nil && trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil && trak.Mdia.Minf.Stbl.Stsz != nil {
			count += uint64(trak.Mdia.Minf.Stbl.Stsz.GetNrSamples())
		}
		totalSamples += count
		if count == 0 {
			emptyCount++
			continue
		}
		keptIDs = append(keptIDs, id)
		if trak.Mdia != nil && trak.Mdia.Hdlr != nil {
			switch trak.Mdia.Hdlr.HandlerType {
			case "vide":
				hasVideo = true
			case "soun":
				hasAudio = true
			}
		}
	}
	return keptIDs, hasVideo, hasAudio, emptyCount, totalSamples, hasUnknownTrack
}

// TrimFragmentOverlaps prepares a fragmented MP4 for mp4.Defragment by
// shortening any sample whose end extends strictly past the next fragment's
// tfdt (less than one sample duration overlap), making all sample durations
// explicit so Defragment preserves the trim.
func TrimFragmentOverlaps(f *mp4.File) int {
	if f == nil || f.Moov == nil {
		return 0
	}
	trex := map[uint32]*mp4.TrexBox{}
	if f.Moov.Mvex != nil {
		for _, t := range f.Moov.Mvex.Trexs {
			trex[t.TrackID] = t
		}
	}
	type trackEnd struct {
		end  uint64
		last *mp4.Sample
	}
	ends := map[uint32]*trackEnd{}
	trimmed := 0
	for _, seg := range f.Segments {
		if seg == nil {
			continue
		}
		for _, frag := range seg.Fragments {
			if frag == nil || frag.Moof == nil {
				continue
			}
			for _, traf := range frag.Moof.Trafs {
				if traf == nil || traf.Tfhd == nil {
					continue
				}
				id := traf.Tfhd.TrackID
				te := ends[id]
				if te == nil {
					te = &trackEnd{}
					ends[id] = te
				}
				if traf.Tfdt != nil {
					start := traf.Tfdt.BaseMediaDecodeTime()
					if te.last != nil && start < te.end && te.end-start < uint64(te.last.Dur) {
						te.last.Dur -= uint32(te.end - start)
						trimmed++
					}
					te.end = start
					te.last = nil
				}
				for _, trun := range traf.Truns {
					trun.AddSampleDefaultValues(traf.Tfhd, trex[id])
					trun.Flags |= mp4.TrunSampleDurationPresentFlag
					for i := range trun.Samples {
						te.end += uint64(trun.Samples[i].Dur)
						te.last = &trun.Samples[i]
					}
				}
			}
		}
	}
	return trimmed
}

// FragmentTimelineSec returns the combined cross-track timeline of a
// fragmented MP4 in seconds: max_i(end_i/ts_i) - min_i(first_i/ts_i), matching
// how mp4.Defragment computes mvhd.Duration across tracks.
func FragmentTimelineSec(f *mp4.File) float64 {
	if f == nil || f.Moov == nil {
		return 0
	}
	timescale := map[uint32]uint32{}
	for _, trak := range f.Moov.Traks {
		if trak != nil && trak.Tkhd != nil && trak.Mdia != nil && trak.Mdia.Mdhd != nil {
			timescale[trak.Tkhd.TrackID] = trak.Mdia.Mdhd.Timescale
		}
	}
	type span struct {
		first uint64
		end   uint64
		has   bool
	}
	spans := map[uint32]*span{}
	for _, seg := range f.Segments {
		if seg == nil {
			continue
		}
		for _, frag := range seg.Fragments {
			if frag == nil || frag.Moof == nil {
				continue
			}
			for _, traf := range frag.Moof.Trafs {
				if traf == nil || traf.Tfhd == nil || traf.Tfdt == nil {
					continue
				}
				id := traf.Tfhd.TrackID
				start := traf.Tfdt.BaseMediaDecodeTime()
				end := start
				for _, trun := range traf.Truns {
					end += trun.Duration(0)
				}
				if end <= start {
					continue
				}
				s := spans[id]
				if s == nil {
					s = &span{first: start, end: end, has: true}
					spans[id] = s
					continue
				}
				if start < s.first {
					s.first = start
				}
				if end > s.end {
					s.end = end
				}
			}
		}
	}
	var minFirst, maxEnd float64
	found := false
	for id, s := range spans {
		if ts := timescale[id]; ts > 0 && s.has && s.end > s.first {
			firstSec := float64(s.first) / float64(ts)
			endSec := float64(s.end) / float64(ts)
			if !found {
				minFirst = firstSec
				maxEnd = endSec
				found = true
			} else {
				if firstSec < minFirst {
					minFirst = firstSec
				}
				if endSec > maxEnd {
					maxEnd = endSec
				}
			}
		}
	}
	if !found || maxEnd <= minFirst {
		return 0
	}
	return maxEnd - minFirst
}

// FinalizeFMP4 streams a fragmented MP4 from src into a progressive
// moov-before-mdat MP4 written to dst. Media sample bytes stay on disk
// (DecModeLazyMdat) and >4 GiB outputs automatically switch to 64-bit co64
// chunk offsets and 64-bit mdat largesize headers via mp4ff Defragment.
func FinalizeFMP4(ctx context.Context, src io.ReadSeeker, dst io.Writer, opts FinalizeOptions) (FinalizeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()

	var lastProgress atomic.Int64
	lastProgress.Store(time.Now().UnixNano())
	var stalled atomic.Bool
	stopWatchdog := startStallWatchdog(workCtx, opts.StallTimeout, &lastProgress, func() {
		stalled.Store(true)
		cancelWork()
	})
	defer stopWatchdog()

	wrapErr := func(err error) error {
		if err == nil {
			return nil
		}
		if stalled.Load() && errors.Is(err, context.Canceled) {
			return fmt.Errorf("%w（超过 %s 无进展）: %w", ErrFinalizeStalled, opts.StallTimeout, err)
		}
		return err
	}

	fileSize, err := readSeekerSize(src)
	if err != nil {
		stopWatchdog()
		return FinalizeResult{}, wrapErr(err)
	}
	source := newProgressReadSeeker(src, workCtx, &lastProgress)
	parsed, err := mp4.DecodeFile(source, mp4.WithDecodeMode(mp4.DecModeLazyMdat), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil {
		stopWatchdog()
		return FinalizeResult{}, wrapErr(err)
	}
	if !IsValidFragmentedMP4(parsed, fileSize) {
		stopWatchdog()
		return FinalizeResult{}, &FormatError{Reason: "输入不是有效的分片 MP4"}
	}
	if err := checkMP4FileNotEncrypted(parsed); err != nil {
		stopWatchdog()
		return FinalizeResult{}, err
	}
	TrimFragmentOverlaps(parsed)
	keptIDs, hasVideo, hasAudio, emptyCount, _, hasUnknownTrack := TracksWithSamples(parsed)
	if len(keptIDs) == 0 || (!opts.AllowAudioOnly && !hasVideo) || (opts.AllowAudioOnly && !hasVideo && !hasAudio) {
		stopWatchdog()
		if hasUnknownTrack {
			return FinalizeResult{}, &FormatError{Reason: "分片轨道与初始化头不匹配"}
		}
		return FinalizeResult{}, ErrNoMediaSamples
	}
	sourceSec := FragmentTimelineSec(parsed)

	bufSize := opts.WriteBufferSize
	if bufSize <= 0 {
		bufSize = defaultFinalizeWriteBufferSize
	}
	bufOut := bufio.NewWriterSize(progressWriter{
		w:            dst,
		ctx:          workCtx,
		lastProgress: &lastProgress,
	}, bufSize)
	var hasher hash.Hash
	if !opts.SkipHash {
		hasher = sha256.New()
	}
	sink := &countingHashSink{
		dst:              bufOut,
		hash:             hasher,
		ctx:              workCtx,
		lastProgress:     &lastProgress,
		totalBytes:       fileSize,
		onProgress:       opts.OnProgress,
		progressInterval: 250 * time.Millisecond,
	}

	var defragErr error
	if emptyCount > 0 {
		defragErr = mp4.DefragmentTracks(parsed, source, sink, keptIDs...)
	} else {
		defragErr = mp4.Defragment(parsed, source, sink)
	}
	if defragErr != nil {
		stopWatchdog()
		return FinalizeResult{}, wrapErr(defragErr)
	}
	if err := bufOut.Flush(); err != nil {
		stopWatchdog()
		return FinalizeResult{}, wrapErr(err)
	}
	if opts.OnProgress != nil {
		opts.OnProgress(sink.written, sink.written)
	}
	stopWatchdog()

	res := FinalizeResult{
		WrittenBytes:      sink.written,
		SourceDurationSec: sourceSec,
		KeptTrackIDs:      keptIDs,
		HasVideo:          hasVideo,
		HasAudio:          hasAudio,
	}
	if hasher != nil {
		res.SHA256 = hex.EncodeToString(hasher.Sum(nil))
	}
	return res, nil
}

func readSeekerSize(rs io.ReadSeeker) (int64, error) {
	if st, ok := rs.(interface{ Stat() (os.FileInfo, error) }); ok {
		fi, err := st.Stat()
		if err != nil {
			return 0, err
		}
		return fi.Size(), nil
	}
	cur, err := rs.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0, err
	}
	end, err := rs.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, err
	}
	if _, err := rs.Seek(cur, io.SeekStart); err != nil {
		return 0, err
	}
	return end, nil
}

type progressReadSeeker struct {
	rs           io.ReadSeeker
	ctx          context.Context
	lastProgress *atomic.Int64
	pos          int64
	posKnown     bool
}

func newProgressReadSeeker(rs io.ReadSeeker, ctx context.Context, lastProgress *atomic.Int64) *progressReadSeeker {
	return &progressReadSeeker{
		rs:           rs,
		ctx:          ctx,
		lastProgress: lastProgress,
		pos:          0,
		posKnown:     true,
	}
}

func (f *progressReadSeeker) Read(p []byte) (int, error) {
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

func (f *progressReadSeeker) Seek(offset int64, whence int) (int64, error) {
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

type progressWriter struct {
	w            io.Writer
	ctx          context.Context
	lastProgress *atomic.Int64
}

func (w progressWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.w.Write(p)
	if n > 0 {
		w.lastProgress.Store(time.Now().UnixNano())
	}
	return n, err
}

type countingHashSink struct {
	dst              *bufio.Writer
	hash             hash.Hash
	ctx              context.Context
	lastProgress     *atomic.Int64
	written          int64
	totalBytes       int64
	onProgress       func(writtenBytes, totalBytes int64)
	progressInterval time.Duration
	lastNotifyAt     time.Time
}

func (w *countingHashSink) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := w.dst.Write(p)
	if n > 0 {
		if w.hash != nil {
			_, _ = w.hash.Write(p[:n])
		}
		w.written += int64(n)
		now := time.Now()
		w.lastProgress.Store(now.UnixNano())
		if w.onProgress != nil && (w.lastNotifyAt.IsZero() || now.Sub(w.lastNotifyAt) >= w.progressInterval) {
			w.lastNotifyAt = now
			total := w.totalBytes
			if total < w.written {
				total = w.written
			}
			w.onProgress(w.written, total)
		}
	}
	return n, err
}

func startStallWatchdog(
	ctx context.Context,
	timeout time.Duration,
	lastProgress *atomic.Int64,
	onStall func(),
) func() {
	if timeout <= 0 {
		return func() {}
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	interval := min(timeout/4, 5*time.Second)
	if interval < 5*time.Millisecond {
		interval = 5 * time.Millisecond
	}
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				last := time.Unix(0, lastProgress.Load())
				if now.Sub(last) >= timeout {
					onStall()
					return
				}
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
		})
	}
}
