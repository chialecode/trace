package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"

	"github.com/Eyevinn/mp4ff/mp4"
	"trace.invalid/trace/internal/hlsremux"
)

const (
	videoTimescale uint32 = 90000

	defaultSingleTrackWaitMs int64 = 3000
	defaultKeyframeWaitMs    int64 = 30_000
	defaultMinKeyframeMs     int64 = 1000
	defaultMaxFragmentMs     int64 = 2000
	defaultMaxFragmentBytes  int64 = 4 * 1024 * 1024
	defaultMaxForwardJumpMs  int64 = 10_000
	defaultMaxBackwardJumpMs int64 = 1_000

	preKeyframeAudioKeepWindowMs int64 = 100
	maxPreKeyframeAudioSamples   int   = 256
	maxBufferedAudioSamples      int   = 512
	maxPreInitAudioSamples       int   = 1024
)

// ErrNoVideoKeyframe indicates the FLV stream ended before a decodable video keyframe arrived.
var ErrNoVideoKeyframe = errors.New("live: 未收到可解码的视频关键帧")

// ErrNoAudioFrame indicates an audio-only FLV stream ended (or stalled) before
// a decodable AAC frame with its AudioSpecificConfig arrived (DEC-113).
var ErrNoAudioFrame = errors.New("live: 未收到可解码的音频帧")

// PartTarget is the file-like sink for one .mp4.part segment.
type PartTarget interface {
	io.Writer
	Sync() error
}

// FLVRemuxOptions tunes GOP buffering, startup track discovery, and timestamp jump thresholds.
type FLVRemuxOptions struct {
	SingleTrackWaitMs int64
	MinKeyframeMs     int64
	MaxFragmentMs     int64
	MaxFragmentBytes  int64
	MaxForwardJumpMs  int64
	MaxBackwardJumpMs int64
	// AudioOnly records only the AAC track of the stream into an audio-only
	// fMP4 (Douyin voice rooms, DEC-113); video tags are ignored.
	AudioOnly bool
}

func (o FLVRemuxOptions) withDefaults() FLVRemuxOptions {
	if o.SingleTrackWaitMs <= 0 {
		o.SingleTrackWaitMs = defaultSingleTrackWaitMs
	}
	if o.MinKeyframeMs <= 0 {
		o.MinKeyframeMs = defaultMinKeyframeMs
	}
	if o.MaxFragmentMs <= 0 {
		o.MaxFragmentMs = defaultMaxFragmentMs
	}
	if o.MaxFragmentBytes <= 0 {
		o.MaxFragmentBytes = defaultMaxFragmentBytes
	}
	if o.MaxForwardJumpMs <= 0 {
		o.MaxForwardJumpMs = defaultMaxForwardJumpMs
	}
	if o.MaxBackwardJumpMs <= 0 {
		o.MaxBackwardJumpMs = defaultMaxBackwardJumpMs
	}
	return o
}

// FLVCheckpoint reports the fsynced byte length and cumulative fMP4 duration of the current part.
type FLVCheckpoint struct {
	BytesWritten int64
	DurationSec  float64
	Sequence     int64
	Codec        string     // "avc" or "hevc"
	FourCC       VideoCodec // "avc1" or "hvc1"
	Width        int
	Height       int
	HasAudio     bool
}

// FLVRemuxer converts a continuous HTTP-FLV stream into one or more fMP4 .part files,
// splitting cleanly at parameter-set changes or >10s / <-1s timestamp discontinuities.
type FLVRemuxer struct {
	flv            *FLVReader
	opts           FLVRemuxOptions
	rolloverCheck  func() bool
	latestVideoCfg *VideoConfig
	latestAudioCfg *AudioConfig
	pendingParsed  *ParsedTag
	eofReached     bool
}

// SetRolloverCheck registers an optional per-part predicate checked cleanly at
// video keyframes so staging low-space rollovers split with zero lost frames.
func (rm *FLVRemuxer) SetRolloverCheck(fn func() bool) {
	if rm == nil {
		return
	}
	rm.rolloverCheck = fn
}

// NewFLVRemuxer creates a stateful HTTP-FLV to fMP4 remuxer over r.
func NewFLVRemuxer(r io.Reader, opts FLVRemuxOptions) *FLVRemuxer {
	return &FLVRemuxer{
		flv:  NewFLVReader(r),
		opts: opts.withDefaults(),
	}
}

type tsUnwrapper struct {
	initialized bool
	prevRaw     uint32
	wrapOffset  int64
	lastStep    int64
}

func (u *tsUnwrapper) unwrap(raw uint32) int64 {
	if !u.initialized {
		u.initialized = true
		u.prevRaw = raw
		return int64(raw)
	}
	// Unsigned 32-bit FLV timestamp rollover (~49.7 days: 0xFFFFFFFF -> 0x00000000).
	if u.prevRaw >= 0xFFFF0000 && raw < 0x00010000 {
		step := int64(1) << 32
		u.wrapOffset += step
		u.lastStep = step
		u.prevRaw = raw
		return u.wrapOffset + int64(raw)
	}
	// Signed 31-bit encoder timestamp overflow (~24.85 days: 0x7FFFFFFF -> 0x00000000).
	if u.prevRaw >= 0x7FFF0000 && u.prevRaw <= 0x8000FFFF && raw < 0x00010000 {
		step := int64(1) << 31
		u.wrapOffset += step
		u.lastStep = step
		u.prevRaw = raw
		return u.wrapOffset + int64(raw)
	}
	// Handle minor intra-track packet reordering right across a wrap boundary.
	if u.lastStep == (int64(1)<<32) && u.prevRaw < 0x00010000 && raw >= 0xFFFF0000 {
		return (u.wrapOffset - u.lastStep) + int64(raw)
	}
	if u.lastStep == (int64(1)<<31) && u.prevRaw < 0x00010000 && raw >= 0x7FFF0000 && raw <= 0x8000FFFF {
		return (u.wrapOffset - u.lastStep) + int64(raw)
	}
	u.prevRaw = raw
	return u.wrapOffset + int64(raw)
}

func (u tsUnwrapper) clone() tsUnwrapper {
	return u
}

type bufferedMediaSample struct {
	dts        uint64
	dur        uint32
	cts        int32
	isKeyframe bool
	data       []byte
}

type preKeyframeAudioPacket struct {
	rawTS       uint32
	unwrappedMs int64
	data        []byte
}

// WritePart writes one continuous fMP4 segment (ftyp+moov followed by GOP-aligned moof+mdat
// fragments) to target, calling fsync and onCheckpoint after every fragment.
//
// Returns errSegmentRollover when a parameter-set change or timestamp jump requires closing
// the current part and calling WritePart again on a new part file.
func (rm *FLVRemuxer) WritePart(
	ctx context.Context,
	target PartTarget,
	onCheckpoint func(FLVCheckpoint) error,
) (FLVCheckpoint, error) {
	if rm.eofReached && rm.pendingParsed == nil {
		return FLVCheckpoint{}, io.EOF
	}

	ps := &partWriterState{
		opts:           rm.opts,
		target:         target,
		onCheckpoint:   onCheckpoint,
		rolloverCheck:  rm.rolloverCheck,
		activeVideoCfg: rm.latestVideoCfg,
		activeAudioCfg: rm.latestAudioCfg,
		audioOnly:      rm.opts.AudioOnly,
	}
	if ps.audioOnly {
		ps.activeVideoCfg = nil
	}

	for {
		if err := ctx.Err(); err != nil {
			if flushErr := ps.flushFinal(); flushErr != nil {
				return ps.lastCheckpoint, flushErr
			}
			return ps.lastCheckpoint, err
		}

		pkt, err := rm.nextParsedTag()
		if err != nil {
			if errors.Is(err, io.EOF) {
				rm.eofReached = true
				if !ps.started {
					if ps.audioOnly {
						return FLVCheckpoint{}, ErrNoAudioFrame
					}
					if ps.preAudioSeen && !ps.preVideoSeen && ps.activeVideoCfg == nil {
						return FLVCheckpoint{}, &UnsupportedCodecError{
							Media:  "stream",
							Codec:  "audio-only",
							Reason: "不支持无视频轨的纯音频直播流",
						}
					}
					return FLVCheckpoint{}, ErrNoVideoKeyframe
				}
				if flushErr := ps.flushFinal(); flushErr != nil {
					return ps.lastCheckpoint, flushErr
				}
				return ps.lastCheckpoint, nil
			}
			// On truncated tail or read error after valid frames were buffered, flush already-verified
			// complete samples before surfacing the stream error so checkpoints stay current.
			// Never swallow storage/disk-full errors from flushing.
			if ps.started && (errors.Is(err, ErrFLVTruncated) || (!IsFLVFormatError(err) && !IsUnsupportedCodec(err))) {
				if flushErr := ps.flushFinal(); flushErr != nil && (isDiskFullError(flushErr) || liveStopReason(flushErr) == "storage") {
					return ps.lastCheckpoint, flushErr
				}
			}
			return ps.lastCheckpoint, err
		}

		if ps.audioOnly && (pkt.Kind == ParsedTagVideoEnd || pkt.Kind == ParsedTagVideoConfig || pkt.Kind == ParsedTagVideoFrame) {
			continue
		}

		switch pkt.Kind {
		case ParsedTagIgnored, ParsedTagScript:
			continue

		case ParsedTagVideoEnd:
			if ps.started {
				if flushErr := ps.flushFinal(); flushErr != nil {
					return ps.lastCheckpoint, flushErr
				}
			}
			// Drain to see if stream ends or starts a new sequence cleanly.
			nextPkt, nextErr := rm.nextParsedTag()
			if nextErr != nil {
				if errors.Is(nextErr, io.EOF) {
					rm.eofReached = true
					if !ps.started {
						return FLVCheckpoint{}, ErrNoVideoKeyframe
					}
					return ps.lastCheckpoint, nil
				}
				return ps.lastCheckpoint, nextErr
			}
			rm.pendingParsed = &nextPkt
			if ps.started {
				return ps.lastCheckpoint, newSegmentRolloverError("seq_end")
			}

		case ParsedTagVideoConfig:
			newCfg := pkt.VideoConfig
			ps.preVideoSeen = true
			if ps.started && ps.activeVideoCfg != nil {
				if bytes.Equal(newCfg.Canonical, ps.activeVideoCfg.Canonical) {
					// Identical parameter-set resend: update wire NALU prefix length if needed, do not split.
					ps.activeVideoCfg.NALULenSize = newCfg.NALULenSize
					rm.latestVideoCfg = ps.activeVideoCfg
					continue
				}
				// Real parameter-set change mid-stream: finalize current part and roll over.
				rm.latestVideoCfg = newCfg
				if flushErr := ps.flushFinal(); flushErr != nil {
					return ps.lastCheckpoint, flushErr
				}
				return ps.lastCheckpoint, newSegmentRolloverError("codec_cfg")
			}
			ps.activeVideoCfg = newCfg
			rm.latestVideoCfg = newCfg

		case ParsedTagAudioConfig:
			newCfg := pkt.AudioConfig
			if ps.started && ps.activeAudioCfg != nil && (ps.audioReady || ps.initWritten) {
				if bytes.Equal(newCfg.Canonical, ps.activeAudioCfg.Canonical) {
					continue
				}
				rm.latestAudioCfg = newCfg
				if flushErr := ps.flushFinal(); flushErr != nil {
					return ps.lastCheckpoint, flushErr
				}
				return ps.lastCheckpoint, newSegmentRolloverError("codec_cfg")
			}
			ps.activeAudioCfg = newCfg
			rm.latestAudioCfg = newCfg

		case ParsedTagVideoFrame:
			rolloverReason, procErr := ps.handleVideoFrame(pkt)
			if procErr != nil {
				return ps.lastCheckpoint, procErr
			}
			if rolloverReason != "" {
				rm.pendingParsed = &pkt
				if flushErr := ps.flushFinal(); flushErr != nil {
					return ps.lastCheckpoint, flushErr
				}
				return ps.lastCheckpoint, newSegmentRolloverError(rolloverReason)
			}

		case ParsedTagAudioFrame:
			rolloverReason, procErr := ps.handleAudioFrame(pkt)
			if procErr != nil {
				return ps.lastCheckpoint, procErr
			}
			if rolloverReason != "" {
				rm.pendingParsed = &pkt
				if flushErr := ps.flushFinal(); flushErr != nil {
					return ps.lastCheckpoint, flushErr
				}
				return ps.lastCheckpoint, newSegmentRolloverError(rolloverReason)
			}
		}
	}
}

func (rm *FLVRemuxer) nextParsedTag() (ParsedTag, error) {
	if rm.pendingParsed != nil {
		pkt := *rm.pendingParsed
		rm.pendingParsed = nil
		return pkt, nil
	}
	rawTag, err := rm.flv.NextTag()
	if err != nil {
		return ParsedTag{}, err
	}
	if rm.opts.AudioOnly && rawTag.Type == flvTagTypeVideo {
		// Audio-only recording never decodes video tags, so an unexpected or
		// unsupported video payload cannot fail the audio recording.
		return ParsedTag{Kind: ParsedTagIgnored, Timestamp: rawTag.Timestamp}, nil
	}
	return ParseFLVTag(rawTag)
}

type partWriterState struct {
	opts          FLVRemuxOptions
	target        PartTarget
	onCheckpoint  func(FLVCheckpoint) error
	rolloverCheck func() bool

	activeVideoCfg *VideoConfig
	activeAudioCfg *AudioConfig
	// audioOnly writes an audio-only init segment and fragments (track 1 = AAC).
	audioOnly bool

	// Pre-keyframe track presence (detects >3s audio-only streams without killing >3s GOP video streams).
	preVideoSeen     bool
	preAudioSeen     bool
	preAudioUnwrap   tsUnwrapper
	preAudioOriginMs int64
	preAudioPackets  []preKeyframeAudioPacket
	preVideoTimed    bool
	preVideoUnwrap   tsUnwrapper
	preVideoOriginMs int64

	started      bool
	originMs     int64
	videoUnwrap  tsUnwrapper
	audioUnwrap  tsUnwrapper
	prevVideoMs  int64
	prevAudioMs  int64
	hasPrevVideo bool
	hasPrevAudio bool
	prevVideoDTS uint64
	prevAudioDTS uint64
	minAudioDTS  uint64

	audioReady    bool // True once both activeAudioCfg != nil and >=1 raw AAC frame arrived
	initWritten   bool
	initHasAudio  bool
	lateAudioSeen bool // Audio arrived after a video-only InitSegment was locked

	vBuf          []bufferedMediaSample
	aBuf          []bufferedMediaSample
	bufferedBytes int64
	lastVideoDur  uint32
	lastAudioDur  uint32

	encodeBuf          bytes.Buffer
	seqNumber          uint32
	writtenBytes       int64
	flushedVideoEndDTS uint64
	flushedAudioEndDTS uint64
	flushedVideoDur    uint64
	flushedAudioDur    uint64
	flushedAnyAudio    bool
	lastCheckpoint     FLVCheckpoint
}

func (ps *partWriterState) handleVideoFrame(pkt ParsedTag) (rolloverReason string, err error) {
	ps.preVideoSeen = true
	if ps.activeVideoCfg == nil || ps.activeVideoCfg.Codec != pkt.VideoCodec {
		return "", ps.checkPreKeyframeVideoWait(pkt.Timestamp)
	}
	naluBytes, err := normalizeLengthPrefixedNALUs(pkt.RawPayload, ps.activeVideoCfg.NALULenSize)
	if err != nil {
		return "", err
	}

	if !ps.started {
		if !pkt.IsKeyframe {
			return "", ps.checkPreKeyframeVideoWait(pkt.Timestamp)
		}
		ps.startAtFirstVideoKeyframe(pkt.Timestamp)
	}

	if ps.lateAudioSeen && pkt.IsKeyframe && len(ps.vBuf) > 0 {
		// Video-only InitSegment was committed after the 3s wait, and audio arrived later:
		// roll over cleanly at this keyframe so the next part includes both tracks.
		return "late_audio", nil
	}
	if ps.initWritten && pkt.IsKeyframe && ps.rolloverCheck != nil && ps.rolloverCheck() {
		// Staging drive dropped below watermark: roll over cleanly right before this
		// video keyframe so zero frames are lost across parts.
		return "staging_low_space", nil
	}

	unwrappedMs := ps.videoUnwrap.unwrap(pkt.Timestamp)
	relMs := unwrappedMs - ps.originMs
	if ps.hasPrevVideo {
		deltaMs := relMs - ps.prevVideoMs
		if deltaMs > ps.opts.MaxForwardJumpMs || deltaMs < -ps.opts.MaxBackwardJumpMs {
			return "ts_jump", nil
		}
		if deltaMs <= 0 {
			relMs = ps.prevVideoMs
		} else {
			ps.prevVideoMs = relMs
		}
	} else {
		if relMs < 0 {
			relMs = 0
		}
		ps.prevVideoMs = relMs
		ps.hasPrevVideo = true
	}

	dts := uint64(relMs) * uint64(videoTimescale) / 1000
	if len(ps.vBuf) > 0 || ps.flushedVideoEndDTS > 0 {
		minDTS := ps.prevVideoDTS + 1
		if ps.flushedVideoEndDTS > minDTS {
			minDTS = ps.flushedVideoEndDTS
		}
		if dts < minDTS {
			dts = minDTS
		}
	}
	ps.prevVideoDTS = dts

	ctsTicks := clampCTSTicks(pkt.CTSMs)

	if n := len(ps.vBuf); n > 0 {
		dur64 := dts - ps.vBuf[n-1].dts
		if dur64 == 0 {
			dur64 = 1
		}
		if dur64 > math.MaxUint32 {
			dur64 = math.MaxUint32
		}
		ps.vBuf[n-1].dur = uint32(dur64)
		ps.lastVideoDur = uint32(dur64)
	}

	// Check whether buffered samples before this new frame should be flushed now.
	if len(ps.vBuf) > 0 {
		spanTicks := dts - ps.vBuf[0].dts
		spanMs := int64(spanTicks * 1000 / uint64(videoTimescale))

		canLockInit := ps.initWritten || ps.audioReady || relMs >= ps.opts.SingleTrackWaitMs || ps.bufferedBytes >= ps.opts.MaxFragmentBytes
		shouldFlush := (pkt.IsKeyframe && spanMs >= ps.opts.MinKeyframeMs) ||
			spanMs >= ps.opts.MaxFragmentMs ||
			ps.bufferedBytes >= ps.opts.MaxFragmentBytes

		if canLockInit && shouldFlush {
			if err := ps.flushPending(false); err != nil {
				return "", err
			}
		}
	}

	ps.vBuf = append(ps.vBuf, bufferedMediaSample{
		dts:        dts,
		cts:        ctsTicks,
		isKeyframe: pkt.IsKeyframe,
		data:       naluBytes,
	})
	ps.bufferedBytes += int64(len(naluBytes))
	return "", nil
}

// checkPreKeyframeVideoWait bounds how long video frames that cannot start a part
// (no usable config yet, or no keyframe) may keep arriving, so a video-only stream
// gets the same keyframe deadline that audio packets enforce.
func (ps *partWriterState) checkPreKeyframeVideoWait(rawTS uint32) error {
	if ps.started {
		return nil
	}
	vMs := ps.preVideoUnwrap.unwrap(rawTS)
	if !ps.preVideoTimed {
		ps.preVideoTimed = true
		ps.preVideoOriginMs = vMs
		return nil
	}
	if vMs-ps.preVideoOriginMs > max(ps.opts.SingleTrackWaitMs*10, defaultKeyframeWaitMs) {
		return ErrNoVideoKeyframe
	}
	return nil
}

func (ps *partWriterState) startAtFirstVideoKeyframe(keyframeRawTS uint32) {
	ps.started = true
	if ps.preAudioSeen && !ps.videoUnwrap.initialized {
		ps.videoUnwrap = ps.preAudioUnwrap.clone()
	}
	ps.originMs = ps.videoUnwrap.unwrap(keyframeRawTS)
	ps.audioUnwrap = ps.videoUnwrap.clone()

	// Replay any simultaneous/near-simultaneous raw AAC frames (within 100ms before keyframe)
	// so streams whose t=0 Audio tag precedes t=0 Video keyframe lose zero samples.
	if ps.activeAudioCfg != nil && len(ps.preAudioPackets) > 0 {
		var kept []preKeyframeAudioPacket
		for _, ap := range ps.preAudioPackets {
			diff := ap.unwrappedMs - ps.originMs
			if diff >= -preKeyframeAudioKeepWindowMs && diff <= ps.opts.MaxForwardJumpMs {
				kept = append(kept, ap)
			}
		}
		ps.preAudioPackets = nil
		for _, ap := range kept {
			_, _ = ps.appendAudioSample(ap.rawTS, ap.data)
		}
	} else {
		ps.preAudioPackets = nil
	}
}

// handleAudioOnlyFrame starts an audio-only part at the first AAC frame that
// has a config, flushes GOP-free fragments every MaxFragmentMs, and rolls over
// cleanly on staging low space at a frame boundary.
func (ps *partWriterState) handleAudioOnlyFrame(pkt ParsedTag) (rolloverReason string, err error) {
	if !ps.started {
		if ps.activeAudioCfg == nil || ps.activeAudioCfg.SampleRate <= 0 {
			aMs := ps.preAudioUnwrap.unwrap(pkt.Timestamp)
			if !ps.preAudioSeen {
				ps.preAudioSeen = true
				ps.preAudioOriginMs = aMs
			} else if aMs-ps.preAudioOriginMs > max(ps.opts.SingleTrackWaitMs*10, defaultKeyframeWaitMs) {
				return "", ErrNoAudioFrame
			}
			return "", nil
		}
		ps.started = true
		origin := ps.audioUnwrap.clone()
		ps.originMs = origin.unwrap(pkt.Timestamp)
	} else if ps.initWritten && ps.rolloverCheck != nil && ps.rolloverCheck() {
		return "staging_low_space", nil
	}
	reason, err := ps.appendAudioSample(pkt.Timestamp, pkt.RawPayload)
	if err != nil || reason != "" {
		return reason, err
	}
	if n := len(ps.aBuf); n >= 2 {
		spanMs := int64(mulDiv64(ps.aBuf[n-1].dts-ps.aBuf[0].dts, 1000, uint64(ps.activeAudioCfg.SampleRate)))
		if spanMs >= ps.opts.MaxFragmentMs || ps.bufferedBytes >= ps.opts.MaxFragmentBytes {
			if err := ps.flushPending(false); err != nil {
				return "", err
			}
		}
	}
	return "", nil
}

func (ps *partWriterState) handleAudioFrame(pkt ParsedTag) (rolloverReason string, err error) {
	if ps.audioOnly {
		return ps.handleAudioOnlyFrame(pkt)
	}
	if !ps.started {
		aMs := ps.preAudioUnwrap.unwrap(pkt.Timestamp)
		if !ps.preAudioSeen {
			ps.preAudioSeen = true
			ps.preAudioOriginMs = aMs
		} else if elapsedMs := aMs - ps.preAudioOriginMs; !ps.preVideoSeen && ps.activeVideoCfg == nil {
			if elapsedMs > ps.opts.SingleTrackWaitMs {
				return "", &UnsupportedCodecError{
					Media:  "stream",
					Codec:  "audio-only",
					Reason: "超过 3 秒仅收到音频包而无视频关键帧",
				}
			}
		} else if elapsedMs > max(ps.opts.SingleTrackWaitMs*10, defaultKeyframeWaitMs) {
			return "", ErrNoVideoKeyframe
		}
		if ps.activeAudioCfg != nil {
			ps.preAudioPackets = append(ps.preAudioPackets, preKeyframeAudioPacket{
				rawTS:       pkt.Timestamp,
				unwrappedMs: aMs,
				data:        pkt.RawPayload,
			})
			if len(ps.preAudioPackets) > maxPreKeyframeAudioSamples {
				ps.preAudioPackets = ps.preAudioPackets[len(ps.preAudioPackets)-maxPreKeyframeAudioSamples:]
			}
		}
		return "", nil
	}

	if ps.activeAudioCfg == nil {
		return "", nil
	}
	if ps.initWritten && !ps.initHasAudio {
		// Video-only InitSegment was already written; wait for the next video keyframe to split.
		ps.lateAudioSeen = true
		return "", nil
	}
	return ps.appendAudioSample(pkt.Timestamp, pkt.RawPayload)
}

func (ps *partWriterState) appendAudioSample(rawTS uint32, rawPayload []byte) (rolloverReason string, err error) {
	candidateUnwrap := ps.audioUnwrap.clone()
	unwrappedMs := candidateUnwrap.unwrap(rawTS)
	relMs := unwrappedMs - ps.originMs
	if ps.hasPrevAudio {
		deltaMs := relMs - ps.prevAudioMs
		if deltaMs > ps.opts.MaxForwardJumpMs || deltaMs < -ps.opts.MaxBackwardJumpMs {
			return "ts_jump", nil
		}
		if deltaMs <= 0 {
			relMs = ps.prevAudioMs
		} else {
			ps.prevAudioMs = relMs
		}
	} else {
		// Drop out-of-window initial audio instead of rolling over in an infinite 1-frame loop.
		if relMs < -ps.opts.MaxBackwardJumpMs || relMs > ps.opts.MaxForwardJumpMs {
			return "", nil
		}
		if relMs < 0 {
			relMs = 0
		}
		ps.prevAudioMs = relMs
		ps.hasPrevAudio = true
	}
	ps.audioUnwrap = candidateUnwrap

	dts := mulDiv64(uint64(relMs), uint64(ps.activeAudioCfg.SampleRate), 1000)
	if len(ps.aBuf) > 0 || ps.minAudioDTS > 0 {
		minDTS := uint64(0)
		if len(ps.aBuf) > 0 || ps.flushedAnyAudio {
			minDTS = ps.prevAudioDTS + 1
		}
		if ps.minAudioDTS > minDTS {
			minDTS = ps.minAudioDTS
		}
		if dts < minDTS {
			dts = minDTS
		}
	}
	ps.prevAudioDTS = dts
	ps.audioReady = true

	if n := len(ps.aBuf); n > 0 {
		dur64 := dts - ps.aBuf[n-1].dts
		if dur64 == 0 {
			dur64 = 1
		}
		if dur64 > math.MaxUint32 {
			dur64 = math.MaxUint32
		}
		ps.aBuf[n-1].dur = uint32(dur64)
		ps.lastAudioDur = uint32(dur64)
	}

	ps.aBuf = append(ps.aBuf, bufferedMediaSample{
		dts:        dts,
		isKeyframe: true,
		data:       rawPayload,
	})
	ps.bufferedBytes += int64(len(rawPayload))

	// Bound audio buffer memory if the video track stalls while audio continues arriving.
	if ps.initWritten && ps.initHasAudio {
		if len(ps.aBuf) >= maxBufferedAudioSamples || ps.bufferedBytes >= ps.opts.MaxFragmentBytes {
			if err := ps.flushAudioOnly(); err != nil {
				return "", err
			}
		}
	} else if !ps.initWritten && len(ps.aBuf) > maxPreInitAudioSamples {
		excess := len(ps.aBuf) - maxPreInitAudioSamples
		for i := 0; i < excess; i++ {
			ps.bufferedBytes -= int64(len(ps.aBuf[i].data))
		}
		if ps.bufferedBytes < 0 {
			ps.bufferedBytes = 0
		}
		kept := make([]bufferedMediaSample, maxPreInitAudioSamples)
		copy(kept, ps.aBuf[excess:])
		ps.aBuf = kept
	}
	return "", nil
}

func (ps *partWriterState) flushFinal() error {
	if !ps.started || (len(ps.vBuf) == 0 && len(ps.aBuf) == 0) {
		return nil
	}
	return ps.flushPending(true)
}

func (ps *partWriterState) flushPending(flushAll bool) error {
	if !ps.initWritten {
		if err := ps.writeInitSegment(); err != nil {
			return err
		}
	}
	vFlush, aFlush := ps.selectFlushSamples(flushAll)
	if len(vFlush) == 0 && len(aFlush) == 0 {
		return nil
	}
	frag, err := ps.buildMediaFragment(vFlush, aFlush)
	if err != nil {
		return err
	}
	return ps.writeAndCheckpointFragment(frag)
}

// flushAudioOnly drains buffered audio samples while preserving any in-flight video lookahead frame.
func (ps *partWriterState) flushAudioOnly() error {
	if !ps.initWritten || !ps.initHasAudio || len(ps.aBuf) < 2 {
		return nil
	}
	split := len(ps.aBuf) - 1
	aFlush := ps.aBuf[:split]
	remaining := make([]bufferedMediaSample, 1)
	remaining[0] = ps.aBuf[split]
	ps.aBuf = remaining
	frag, err := ps.buildMediaFragment(nil, aFlush)
	if err != nil {
		return err
	}
	return ps.writeAndCheckpointFragment(frag)
}

func (ps *partWriterState) selectFlushSamples(flushAll bool) (vFlush, aFlush []bufferedMediaSample) {
	if flushAll {
		if len(ps.vBuf) > 0 {
			lastIdx := len(ps.vBuf) - 1
			if ps.vBuf[lastIdx].dur == 0 {
				dur := ps.lastVideoDur
				if dur == 0 {
					dur = 3000 // ~33.33ms fallback for 1-frame stream at 90kHz
				}
				ps.vBuf[lastIdx].dur = dur
			}
			vFlush = ps.vBuf
			ps.vBuf = nil
		}
	} else {
		// In normal lookahead mode, all buffered video frames already have exact durations
		// computed from the newly arrived frame that triggered flushPending.
		vFlush = ps.vBuf
		ps.vBuf = nil
	}

	if ps.initHasAudio && len(ps.aBuf) > 0 {
		if flushAll {
			lastIdx := len(ps.aBuf) - 1
			if ps.aBuf[lastIdx].dur == 0 {
				dur := ps.activeAudioCfg.SamplesPerFrame
				if dur == 0 {
					dur = ps.lastAudioDur
				}
				if dur == 0 {
					dur = 1024
				}
				ps.aBuf[lastIdx].dur = dur
			}
			aFlush = ps.aBuf
			ps.aBuf = nil
		} else if len(ps.aBuf) >= 2 {
			// Flush all audio samples except the final lookahead sample so every flushed
			// audio sample carries its exact nextDTS - currDTS duration.
			split := len(ps.aBuf) - 1
			aFlush = ps.aBuf[:split]
			remaining := make([]bufferedMediaSample, 1)
			remaining[0] = ps.aBuf[split]
			ps.aBuf = remaining
		} else if !ps.flushedAnyAudio && len(ps.aBuf) == 1 {
			// Ensure the very first checkpointed fragment already has >=1 sample on Track 2
			// so crash recovery + mp4.Defragment never sees a 0-sample audio track.
			dur := ps.activeAudioCfg.SamplesPerFrame
			if dur == 0 {
				dur = 1024
			}
			ps.aBuf[0].dur = dur
			aFlush = ps.aBuf
			ps.aBuf = nil
		}
	} else if !ps.initHasAudio {
		ps.aBuf = nil
	}
	return vFlush, aFlush
}

func (ps *partWriterState) buildMediaFragment(vFlush, aFlush []bufferedMediaSample) (*mp4.Fragment, error) {
	// The audio track is track 2 behind video, or track 1 in an audio-only init.
	audioTrackID := uint32(2)
	if ps.audioOnly {
		audioTrackID = 1
	}
	var trackIDs []uint32
	if len(vFlush) > 0 {
		trackIDs = append(trackIDs, 1)
	}
	if len(aFlush) > 0 {
		trackIDs = append(trackIDs, audioTrackID)
	}

	ps.seqNumber++
	frag, err := mp4.CreateMultiTrackFragment(ps.seqNumber, trackIDs)
	if err != nil {
		return nil, err
	}

	videoSyncFlags := mp4.SyncSampleFlags
	videoNonSyncFlags := mp4.SampleFlags{SampleDependsOn: 1, SampleIsNonSync: true}.Encode()
	audioSyncFlags := mp4.SyncSampleFlags

	for _, s := range vFlush {
		flags := videoNonSyncFlags
		if s.isKeyframe {
			flags = videoSyncFlags
		}
		dur := s.dur
		if dur == 0 {
			dur = 1
		}
		if err := frag.AddFullSampleToTrack(mp4.FullSample{
			Sample: mp4.Sample{
				Flags:                 flags,
				Dur:                   dur,
				Size:                  uint32(len(s.data)),
				CompositionTimeOffset: s.cts,
			},
			DecodeTime: s.dts,
			Data:       s.data,
		}, 1); err != nil {
			return nil, err
		}
		ps.flushedVideoEndDTS = s.dts + uint64(dur)
		ps.flushedVideoDur += uint64(dur)
	}

	for _, s := range aFlush {
		dur := s.dur
		if dur == 0 {
			dur = 1
		}
		if err := frag.AddFullSampleToTrack(mp4.FullSample{
			Sample: mp4.Sample{
				Flags: audioSyncFlags,
				Dur:   dur,
				Size:  uint32(len(s.data)),
			},
			DecodeTime: s.dts,
			Data:       s.data,
		}, audioTrackID); err != nil {
			return nil, err
		}
		ps.flushedAudioEndDTS = s.dts + uint64(dur)
		ps.flushedAudioDur += uint64(dur)
		ps.minAudioDTS = ps.flushedAudioEndDTS
		ps.flushedAnyAudio = true
	}
	return frag, nil
}

func (ps *partWriterState) writeAndCheckpointFragment(frag *mp4.Fragment) error {
	ps.encodeBuf.Reset()
	if err := frag.Encode(&ps.encodeBuf); err != nil {
		return err
	}
	n, err := ps.target.Write(ps.encodeBuf.Bytes())
	ps.writtenBytes += int64(n)
	if err != nil {
		return err
	}
	// Disk Sync() is intentionally deferred to the caller's throttled checkpoint
	// flusher and part-exit path so per-GOP FlushFileBuffers latency neither stalls
	// live FLV ingestion nor inflates network transfer speed measurements.

	var remBytes int64
	for _, s := range ps.vBuf {
		remBytes += int64(len(s.data))
	}
	for _, s := range ps.aBuf {
		remBytes += int64(len(s.data))
	}
	ps.bufferedBytes = remBytes

	durSec := float64(ps.flushedVideoDur) / float64(videoTimescale)
	if ps.initHasAudio && ps.activeAudioCfg != nil && ps.activeAudioCfg.SampleRate > 0 && ps.flushedAudioDur > 0 {
		aDurSec := float64(ps.flushedAudioDur) / float64(ps.activeAudioCfg.SampleRate)
		if aDurSec > durSec {
			durSec = aDurSec
		}
	}

	cp := FLVCheckpoint{
		BytesWritten: ps.writtenBytes,
		DurationSec:  durSec,
		Sequence:     int64(ps.seqNumber),
		HasAudio:     ps.initHasAudio,
	}
	if ps.audioOnly || ps.activeVideoCfg == nil {
		cp.Codec = "aac"
	} else {
		cp.Codec = "avc"
		if ps.activeVideoCfg.Codec == VideoCodecHEVC {
			cp.Codec = "hevc"
		}
		cp.FourCC = ps.activeVideoCfg.Codec
		cp.Width = ps.activeVideoCfg.Width
		cp.Height = ps.activeVideoCfg.Height
	}
	ps.lastCheckpoint = cp
	if ps.onCheckpoint != nil {
		if err := ps.onCheckpoint(cp); err != nil {
			return err
		}
	}
	return nil
}

func (ps *partWriterState) writeInitSegment() error {
	if ps.audioOnly {
		return ps.writeAudioOnlyInitSegment()
	}
	if ps.activeVideoCfg == nil {
		return &FLVFormatError{Reason: "缺少视频编码参数集"}
	}
	vCfg := &hlsremux.VideoConfig{
		Codec:       hlsremux.VideoCodec(ps.activeVideoCfg.Codec),
		Width:       ps.activeVideoCfg.Width,
		Height:      ps.activeVideoCfg.Height,
		NALULenSize: ps.activeVideoCfg.NALULenSize,
		VPS:         ps.activeVideoCfg.VPS,
		SPS:         ps.activeVideoCfg.SPS,
		PPS:         ps.activeVideoCfg.PPS,
		SEI:         ps.activeVideoCfg.SEI,
		Canonical:   ps.activeVideoCfg.Canonical,
	}
	includeAudio := ps.audioReady && ps.activeAudioCfg != nil && len(ps.aBuf) > 0
	var aCfg *hlsremux.AudioConfig
	if includeAudio {
		aCfg = &hlsremux.AudioConfig{
			ASC:             ps.activeAudioCfg.ASC,
			SampleRate:      ps.activeAudioCfg.SampleRate,
			Channels:        ps.activeAudioCfg.Channels,
			SamplesPerFrame: ps.activeAudioCfg.SamplesPerFrame,
			Canonical:       ps.activeAudioCfg.Canonical,
		}
	}
	if err := ps.encodeAndWriteInit(vCfg, aCfg); err != nil {
		return err
	}
	ps.initHasAudio = includeAudio
	return nil
}

func (ps *partWriterState) writeAudioOnlyInitSegment() error {
	if ps.activeAudioCfg == nil {
		return &FLVFormatError{Reason: "缺少音频编码参数集"}
	}
	aCfg := &hlsremux.AudioConfig{
		ASC:             ps.activeAudioCfg.ASC,
		SampleRate:      ps.activeAudioCfg.SampleRate,
		Channels:        ps.activeAudioCfg.Channels,
		SamplesPerFrame: ps.activeAudioCfg.SamplesPerFrame,
		Canonical:       ps.activeAudioCfg.Canonical,
	}
	if err := ps.encodeAndWriteInit(nil, aCfg); err != nil {
		return err
	}
	ps.initHasAudio = true
	return nil
}

func (ps *partWriterState) encodeAndWriteInit(vCfg *hlsremux.VideoConfig, aCfg *hlsremux.AudioConfig) error {
	raw, _, _, err := hlsremux.EncodeInitSegment(vCfg, aCfg)
	if err != nil {
		var uErr *hlsremux.UnsupportedError
		if errors.As(err, &uErr) {
			return &UnsupportedCodecError{Media: uErr.Media, Codec: uErr.Codec, Reason: uErr.Reason}
		}
		var fErr *hlsremux.FormatError
		if errors.As(err, &fErr) {
			return &FLVFormatError{Reason: fErr.Reason, Err: fErr.Err}
		}
		return fmt.Errorf("live: 编码 fMP4 InitSegment 失败: %w", err)
	}
	n, err := ps.target.Write(raw)
	ps.writtenBytes += int64(n)
	if err != nil {
		return err
	}
	ps.initWritten = true
	return nil
}

func clampCTSTicks(ctsMs int32) int32 {
	ticks := int64(ctsMs) * int64(videoTimescale) / 1000
	if ticks > math.MaxInt32 {
		return math.MaxInt32
	}
	if ticks < math.MinInt32 {
		return math.MinInt32
	}
	return int32(ticks)
}

func mulDiv64(a, b, div uint64) uint64 {
	if div == 0 {
		return 0
	}
	hi, lo := bits.Mul64(a, b)
	q, _ := bits.Div64(hi, lo, div)
	return q
}

// RemuxFLVStream drives FLVRemuxer across automatic part splits (parameter-set changes
// and timestamp jumps), invoking openPart for each new part starting at partIndex 1.
func RemuxFLVStream(
	ctx context.Context,
	r io.Reader,
	opts FLVRemuxOptions,
	openPart func(partIndex int) (target PartTarget, closePart func(FLVCheckpoint, error) error, err error),
	onCheckpoint func(partIndex int, cp FLVCheckpoint) error,
) ([]FLVCheckpoint, error) {
	remuxer := NewFLVRemuxer(r, opts)
	var parts []FLVCheckpoint
	for partIdx := 1; ; partIdx++ {
		target, closePart, err := openPart(partIdx)
		if err != nil {
			return parts, err
		}
		var cpHook func(FLVCheckpoint) error
		if onCheckpoint != nil {
			idx := partIdx
			cpHook = func(cp FLVCheckpoint) error {
				return onCheckpoint(idx, cp)
			}
		}
		cp, writeErr := remuxer.WritePart(ctx, target, cpHook)
		isRollover := errors.Is(writeErr, errSegmentRollover)
		closeErr := error(nil)
		if closePart != nil {
			reportedErr := writeErr
			if isRollover || errors.Is(writeErr, io.EOF) {
				reportedErr = nil
			}
			closeErr = closePart(cp, reportedErr)
		}
		if cp.BytesWritten > 0 {
			parts = append(parts, cp)
		}
		if closeErr != nil {
			return parts, closeErr
		}
		if isRollover {
			continue
		}
		if errors.Is(writeErr, io.EOF) || (errors.Is(writeErr, ErrNoVideoKeyframe) || errors.Is(writeErr, ErrNoAudioFrame)) && len(parts) > 0 {
			return parts, nil
		}
		return parts, writeErr
	}
}
