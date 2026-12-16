package hlsremux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"math/bits"

	"github.com/asticode/go-astits"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
)

const (
	tsPacketSize      = 188
	tsSyncByte   byte = 0x47
	ts33Mask          = int64(0x1FFFFFFFF)
	ts33Modulus       = ts33Mask + 1
	ts33Half          = ts33Mask / 2

	tsMaxForwardJump90k      = int64(10 * VideoTimescale) // 10 seconds
	tsMaxBackwardJump90k     = int64(1 * VideoTimescale)  // 1 second
	tsPreKeyframeAudioWin90k = int64(VideoTimescale / 10) // 100 ms
	tsMaxPreKeyframeAudio    = 256
)

// TS33Unwrapper extends 33-bit 90kHz MPEG-TS timestamps into monotonic 64-bit
// ticks across wrap boundaries, and is JSON-serializable for checkpoint resume.
type TS33Unwrapper struct {
	Initialized bool  `json:"initialized,omitempty"`
	Prev        int64 `json:"prev,omitempty"`
	Overall     int64 `json:"overall,omitempty"`
}

// Decode unwraps one 33-bit 90kHz MPEG-TS timestamp.
func (u *TS33Unwrapper) Decode(ts int64) int64 {
	ts &= ts33Mask
	if !u.Initialized {
		u.Initialized = true
		u.Prev = ts
		u.Overall = ts
		return ts
	}
	diff := (ts - u.Prev) & ts33Mask
	if diff > ts33Half {
		neg := (u.Prev - ts) & ts33Mask
		u.Prev = ts
		u.Overall -= neg
	} else {
		u.Prev = ts
		u.Overall += diff
	}
	return u.Overall
}

// Clone returns a value copy of u for lookahead checks.
func (u TS33Unwrapper) Clone() TS33Unwrapper {
	return u
}

// TSDemuxState is the serializable checkpoint state for TSRemuxer.
// It stores only numeric timestamps and codec fingerprints (zero URLs/secrets).
type TSDemuxState struct {
	FMP4               FMP4ResumeState `json:"fmp4"`
	HasEpochBase       bool            `json:"hasEpochBase,omitempty"`
	EpochBase90k       int64           `json:"epochBase90k,omitempty"`
	EpochVideoOrigin   uint64          `json:"epochVideoOrigin,omitempty"`
	EpochAudioOrigin   uint64          `json:"epochAudioOrigin,omitempty"`
	VideoUnwrap        TS33Unwrapper   `json:"videoUnwrap"`
	AudioUnwrap        TS33Unwrapper   `json:"audioUnwrap"`
	LastVideoUnwrapped int64           `json:"lastVideoUnwrapped,omitempty"`
	LastAudioUnwrapped int64           `json:"lastAudioUnwrapped,omitempty"`
	HasLastVideo       bool            `json:"hasLastVideo,omitempty"`
	HasLastAudio       bool            `json:"hasLastAudio,omitempty"`
	ExpectedAudioDTS   uint64          `json:"expectedAudioDts,omitempty"`
	HasExpectedAudio   bool            `json:"hasExpectedAudio,omitempty"`
}

type pendingTSAudioAU struct {
	rawPTS       int64
	unwrapped90k int64
	data         []byte
}

// TSRemuxer demuxes one or more MPEG-TS segments (H.264/HEVC + AAC) into a
// continuous GOP-aligned fMP4 stream via FMP4Writer with O(1) memory overhead.
type TSRemuxer struct {
	writer *FMP4Writer
	opts   FMP4WriterOptions

	videoCodec VideoCodec
	pendingVPS [][]byte
	pendingSPS [][]byte
	pendingPPS [][]byte
	pendingSEI [][]byte

	hasEpochBase       bool
	epochBase90k       int64
	epochVideoOrigin   uint64
	epochAudioOrigin   uint64
	videoUnwrap        TS33Unwrapper
	audioUnwrap        TS33Unwrapper
	lastVideoUnwrapped int64
	lastAudioUnwrapped int64
	hasLastVideo       bool
	hasLastAudio       bool
	expectedAudioDTS   uint64
	hasExpectedAudio   bool

	preKeyframeAudio []pendingTSAudioAU
	segmentsFed      int
}

// NewTSRemuxer constructs a fresh MPEG-TS -> fMP4 remuxer writing into target.
func NewTSRemuxer(target io.Writer, opts FMP4WriterOptions) *TSRemuxer {
	opts = opts.withDefaults()
	return &TSRemuxer{
		writer: NewFMP4Writer(target, opts),
		opts:   opts,
	}
}

// NewResumedTSRemuxer restores a TSRemuxer positioned at a previously committed
// segment boundary on target.
func NewResumedTSRemuxer(target io.Writer, state TSDemuxState, opts FMP4WriterOptions) *TSRemuxer {
	opts = opts.withDefaults()
	return &TSRemuxer{
		writer:             NewResumedFMP4Writer(target, state.FMP4, opts),
		opts:               opts,
		videoCodec:         state.FMP4.VideoCodec,
		hasEpochBase:       state.HasEpochBase,
		epochBase90k:       state.EpochBase90k,
		epochVideoOrigin:   state.EpochVideoOrigin,
		epochAudioOrigin:   state.EpochAudioOrigin,
		videoUnwrap:        state.VideoUnwrap,
		audioUnwrap:        state.AudioUnwrap,
		lastVideoUnwrapped: state.LastVideoUnwrapped,
		lastAudioUnwrapped: state.LastAudioUnwrapped,
		hasLastVideo:       state.HasLastVideo,
		hasLastAudio:       state.HasLastAudio,
		expectedAudioDTS:   state.ExpectedAudioDTS,
		hasExpectedAudio:   state.HasExpectedAudio,
	}
}

// State returns a serializable snapshot of the remuxer's committed state.
func (r *TSRemuxer) State() TSDemuxState {
	return TSDemuxState{
		FMP4:               r.writer.State(),
		HasEpochBase:       r.hasEpochBase,
		EpochBase90k:       r.epochBase90k,
		EpochVideoOrigin:   r.epochVideoOrigin,
		EpochAudioOrigin:   r.epochAudioOrigin,
		VideoUnwrap:        r.videoUnwrap,
		AudioUnwrap:        r.audioUnwrap,
		LastVideoUnwrapped: r.lastVideoUnwrapped,
		LastAudioUnwrapped: r.lastAudioUnwrapped,
		HasLastVideo:       r.hasLastVideo,
		HasLastAudio:       r.hasLastAudio,
		ExpectedAudioDTS:   r.expectedAudioDTS,
		HasExpectedAudio:   r.hasExpectedAudio,
	}
}

// FlushedDurationSec returns the total flushed media duration in seconds.
func (r *TSRemuxer) FlushedDurationSec() float64 {
	return r.writer.FlushedDurationSec()
}

// FeedSegment demuxes a single MPEG-TS segment and flushes complete fMP4
// fragments to the underlying writer so the output lands on a clean checkpoint
// boundary. When discontinuity is true, a new 90kHz timestamp epoch is started
// seamlessly onto the existing fMP4 decode timeline.
func (r *TSRemuxer) FeedSegment(ctx context.Context, segData []byte, discontinuity bool) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	trimmed, ok := trimToMPEGTSStart(segData)
	if !ok {
		return &FormatError{Reason: "分片缺少有效的 MPEG-TS 同步字节 (0x47)"}
	}

	if discontinuity && r.hasEpochBase {
		if err := r.startNewEpoch(); err != nil {
			return err
		}
	}

	reader := &mpegts.Reader{R: bytes.NewReader(trimmed)}
	if err := reader.Initialize(); err != nil {
		// Rare case: a trailing short TS segment declares an AAC track in PMT
		// but contains zero audio PES packets, causing mediacommon's initial
		// ADTS probe to hit EOF. Fall back to video-only demux for this segment
		// when the stream was already initialized.
		if errors.Is(err, io.EOF) && r.writer.initWritten && !r.opts.AudioOnly {
			if fbErr := r.feedVideoOnlyFallback(ctx, trimmed); fbErr == nil {
				r.segmentsFed++
				return r.writer.Flush()
			}
		}
		return &FormatError{Reason: "解析 MPEG-TS 分片头失败", Err: err}
	}

	var (
		hasSupportedVideo   bool
		hasSupportedAudio   bool
		hasUnsupportedVideo bool
		unsupportedCodec    string
	)

	for _, track := range reader.Tracks() {
		switch c := track.Codec.(type) {
		case *codecs.H264:
			if r.opts.AudioOnly || hasSupportedVideo {
				continue
			}
			hasSupportedVideo = true
			reader.OnDataH264(track, func(pts, dts int64, au [][]byte) error {
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				return r.handleH264AU(pts, dts, au)
			})
		case *codecs.H265:
			if r.opts.AudioOnly || hasSupportedVideo {
				continue
			}
			hasSupportedVideo = true
			reader.OnDataH265(track, func(pts, dts int64, au [][]byte) error {
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				return r.handleH265AU(pts, dts, au)
			})
		case *codecs.MPEG4Audio:
			if hasSupportedAudio {
				continue
			}
			hasSupportedAudio = true
			aCfg, err := AudioConfigFromMPEG4Audio(c.Config)
			if err != nil {
				return err
			}
			if err := r.writer.SetAudioConfig(aCfg); err != nil {
				return err
			}
			reader.OnDataMPEG4Audio(track, func(pts int64, aus [][]byte) error {
				if ctx != nil {
					if err := ctx.Err(); err != nil {
						return err
					}
				}
				return r.handleAACGroup(pts, aus)
			})
		default:
			if track.Codec != nil && track.Codec.IsVideo() {
				hasUnsupportedVideo = true
				unsupportedCodec = fmt.Sprintf("%T", track.Codec)
			}
		}
	}

	if !r.opts.AudioOnly && !hasSupportedVideo && !r.writer.initWritten {
		if hasUnsupportedVideo {
			return &UnsupportedError{
				Media:  "video",
				Codec:  unsupportedCodec,
				Reason: "不支持的 MPEG-TS 视频编码（仅支持 H.264/H.265）",
			}
		}
		return &FormatError{Reason: "MPEG-TS 分片未包含可解码的 H.264/H.265 视频轨"}
	}
	if r.opts.AudioOnly && !hasSupportedAudio && !r.writer.initWritten {
		return &UnsupportedError{
			Media:  "audio",
			Codec:  "non-aac",
			Reason: "MPEG-TS 纯音频分段未包含 AAC 音轨",
		}
	}

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		err := reader.Read()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return err
		}
	}

	r.segmentsFed++
	return r.writer.Flush()
}

// Finish flushes any remaining buffered samples to the underlying writer.
func (r *TSRemuxer) Finish() error {
	return r.writer.Flush()
}

func (r *TSRemuxer) startNewEpoch() error {
	if err := r.writer.Flush(); err != nil {
		return err
	}
	st := r.writer.State()
	vOrigin := st.VideoEndDTS
	aOrigin := st.AudioEndDTS

	// Keep video and audio tracks aligned across discontinuities if one track
	// ended noticeably ahead of the other (>250ms drift).
	if st.InitHasVideo && st.InitHasAudio && st.AudioSampleRate > 0 {
		vSec := float64(vOrigin) / float64(VideoTimescale)
		aSec := float64(aOrigin) / float64(st.AudioSampleRate)
		if vSec-aSec > 0.25 {
			aOrigin = mulDiv64(vOrigin, uint64(st.AudioSampleRate), uint64(VideoTimescale))
		} else if aSec-vSec > 0.25 {
			vOrigin = mulDiv64(aOrigin, uint64(VideoTimescale), uint64(st.AudioSampleRate))
		}
	}

	r.hasEpochBase = false
	r.epochBase90k = 0
	r.epochVideoOrigin = vOrigin
	r.epochAudioOrigin = aOrigin
	r.videoUnwrap = TS33Unwrapper{}
	r.audioUnwrap = TS33Unwrapper{}
	r.lastVideoUnwrapped = 0
	r.lastAudioUnwrapped = 0
	r.hasLastVideo = false
	r.hasLastAudio = false
	r.hasExpectedAudio = false
	r.expectedAudioDTS = aOrigin
	r.preKeyframeAudio = nil
	return nil
}

func (r *TSRemuxer) handleH264AU(pts, dts int64, au [][]byte) error {
	if len(au) == 0 {
		return nil
	}
	var (
		newSPS  [][]byte
		newPPS  [][]byte
		payload [][]byte
		hasVCL  bool
	)
	for _, nalu := range au {
		if len(nalu) == 0 {
			continue
		}
		typ := h264.NALUType(nalu[0] & 0x1F)
		switch typ {
		case h264.NALUTypeSPS:
			newSPS = append(newSPS, bytes.Clone(nalu))
		case h264.NALUTypePPS:
			newPPS = append(newPPS, bytes.Clone(nalu))
		case h264.NALUTypeAccessUnitDelimiter,
			h264.NALUTypeEndOfSequence,
			h264.NALUTypeEndOfStream,
			h264.NALUTypeFillerData:
			// Strip non-VCL delimiter/filler NALUs from avc1 samples.
		default:
			if typ >= h264.NALUTypeNonIDR && typ <= h264.NALUTypeIDR {
				hasVCL = true
			}
			payload = append(payload, nalu)
		}
	}

	if len(newSPS) > 0 {
		r.pendingSPS = newSPS
	}
	if len(newPPS) > 0 {
		r.pendingPPS = newPPS
	}
	if len(newSPS) > 0 || len(newPPS) > 0 {
		if len(r.pendingSPS) > 0 && len(r.pendingPPS) > 0 {
			cfg, err := NewAVCVideoConfig(r.pendingSPS, r.pendingPPS)
			if err != nil {
				return err
			}
			if err := r.writer.SetVideoConfig(cfg); err != nil {
				return err
			}
			r.videoCodec = VideoCodecAVC
		}
	}

	if !hasVCL || len(payload) == 0 {
		return nil
	}
	isKey := h264.IsRandomAccess(au)
	return r.emitVideoSample(pts, dts, isKey, PackLengthPrefixedNALUs(payload))
}

func (r *TSRemuxer) handleH265AU(pts, dts int64, au [][]byte) error {
	if len(au) == 0 {
		return nil
	}
	var (
		newVPS  [][]byte
		newSPS  [][]byte
		newPPS  [][]byte
		newSEI  [][]byte
		payload [][]byte
		hasVCL  bool
	)
	for _, nalu := range au {
		if len(nalu) < 2 {
			continue
		}
		typ := h265.NALUType((nalu[0] >> 1) & 0x3F)
		switch typ {
		case h265.NALUType_VPS_NUT:
			newVPS = append(newVPS, bytes.Clone(nalu))
		case h265.NALUType_SPS_NUT:
			newSPS = append(newSPS, bytes.Clone(nalu))
		case h265.NALUType_PPS_NUT:
			newPPS = append(newPPS, bytes.Clone(nalu))
		case h265.NALUType_PREFIX_SEI_NUT:
			newSEI = append(newSEI, bytes.Clone(nalu))
			payload = append(payload, nalu)
		case h265.NALUType_AUD_NUT,
			h265.NALUType_EOS_NUT,
			h265.NALUType_EOB_NUT,
			h265.NALUType_FD_NUT:
			// Strip non-VCL delimiter/filler NALUs from hvc1 samples.
		default:
			if typ <= 31 {
				hasVCL = true
			}
			payload = append(payload, nalu)
		}
	}

	if len(newVPS) > 0 {
		r.pendingVPS = newVPS
	}
	if len(newSPS) > 0 {
		r.pendingSPS = newSPS
	}
	if len(newPPS) > 0 {
		r.pendingPPS = newPPS
	}
	if len(newSEI) > 0 {
		r.pendingSEI = newSEI
	}
	if len(newVPS) > 0 || len(newSPS) > 0 || len(newPPS) > 0 {
		if len(r.pendingVPS) > 0 && len(r.pendingSPS) > 0 && len(r.pendingPPS) > 0 {
			cfg, err := NewHEVCVideoConfig(r.pendingVPS, r.pendingSPS, r.pendingPPS, r.pendingSEI)
			if err != nil {
				return err
			}
			if err := r.writer.SetVideoConfig(cfg); err != nil {
				return err
			}
			r.videoCodec = VideoCodecHEVC
		}
	}

	if !hasVCL || len(payload) == 0 {
		return nil
	}
	isKey := h265.IsRandomAccess(au)
	return r.emitVideoSample(pts, dts, isKey, PackLengthPrefixedNALUs(payload))
}

func (r *TSRemuxer) emitVideoSample(pts, dts int64, isKeyframe bool, avccPayload []byte) error {
	if len(avccPayload) == 0 {
		return nil
	}
	// Wait for codec parameter sets (and first keyframe on fresh start) before emitting.
	if !r.writer.initWritten && r.writer.videoCfg == nil {
		return nil
	}
	if !r.writer.initWritten && !r.hasEpochBase && !isKeyframe {
		return nil
	}

	candUnwrap := r.videoUnwrap.Clone()
	unwrapped := candUnwrap.Decode(dts)

	// Implicit discontinuity detection (e.g. a server spliced segments without
	// emitting #EXT-X-DISCONTINUITY): detect backward >1s or forward >10s jumps.
	if r.hasEpochBase && r.hasLastVideo {
		delta := unwrapped - r.lastVideoUnwrapped
		if delta > tsMaxForwardJump90k || delta < -tsMaxBackwardJump90k {
			if err := r.startNewEpoch(); err != nil {
				return err
			}
			candUnwrap = r.videoUnwrap.Clone()
			unwrapped = candUnwrap.Decode(dts)
		}
	}

	r.videoUnwrap = candUnwrap
	if !r.hasEpochBase {
		r.hasEpochBase = true
		r.epochBase90k = unwrapped
		r.audioUnwrap = r.videoUnwrap.Clone()
		r.replayPreKeyframeAudio()
	}

	rel90k := unwrapped - r.epochBase90k
	if rel90k < 0 {
		rel90k = 0
	}
	outDTS := r.epochVideoOrigin + uint64(rel90k)
	r.lastVideoUnwrapped = unwrapped
	r.hasLastVideo = true

	cts := computeSignedTS33Diff(pts, dts)
	return r.writer.AddVideoSample(outDTS, cts, isKeyframe, avccPayload)
}

func (r *TSRemuxer) handleAACGroup(pts int64, aus [][]byte) error {
	if len(aus) == 0 {
		return nil
	}
	sr := r.writer.audioSampleRate()
	if sr <= 0 {
		return nil
	}
	frameSamples := r.writer.audioFrameSamples()

	if !r.opts.AudioOnly && !r.hasEpochBase {
		// Buffer pre-keyframe audio samples so audio frames right alongside t=0
		// video keyframe are preserved without loss.
		unwrapped := r.audioUnwrap.Decode(pts)
		for i, au := range aus {
			if len(au) == 0 {
				continue
			}
			auOffset90k := int64(mulDiv64(uint64(i)*uint64(frameSamples), uint64(VideoTimescale), uint64(sr)))
			r.preKeyframeAudio = append(r.preKeyframeAudio, pendingTSAudioAU{
				rawPTS:       (pts + auOffset90k) & ts33Mask,
				unwrapped90k: unwrapped + auOffset90k,
				data:         bytes.Clone(au),
			})
			if len(r.preKeyframeAudio) > tsMaxPreKeyframeAudio {
				r.preKeyframeAudio = r.preKeyframeAudio[len(r.preKeyframeAudio)-tsMaxPreKeyframeAudio:]
			}
		}
		return nil
	}

	candUnwrap := r.audioUnwrap.Clone()
	unwrapped := candUnwrap.Decode(pts)
	if r.opts.AudioOnly && r.hasEpochBase && r.hasLastAudio {
		delta := unwrapped - r.lastAudioUnwrapped
		if delta > tsMaxForwardJump90k || delta < -tsMaxBackwardJump90k {
			if err := r.startNewEpoch(); err != nil {
				return err
			}
			candUnwrap = r.audioUnwrap.Clone()
			unwrapped = candUnwrap.Decode(pts)
		}
	}
	r.audioUnwrap = candUnwrap
	if r.opts.AudioOnly && !r.hasEpochBase {
		r.hasEpochBase = true
		r.epochBase90k = unwrapped
	}

	rel90k := unwrapped - r.epochBase90k
	if rel90k < -tsMaxBackwardJump90k {
		return nil
	}
	if rel90k < 0 {
		rel90k = 0
	}
	baseTicks := r.epochAudioOrigin + mulDiv64(uint64(rel90k), uint64(sr), uint64(VideoTimescale))

	// Eliminate 90kHz <-> 44.1kHz rounding jitter when the computed PES PTS
	// matches the expected contiguous sample boundary within 1/4 of a frame.
	if r.hasExpectedAudio {
		tol := uint64(frameSamples) / 4
		if tol < 64 {
			tol = 64
		}
		var drift uint64
		if baseTicks >= r.expectedAudioDTS {
			drift = baseTicks - r.expectedAudioDTS
		} else {
			drift = r.expectedAudioDTS - baseTicks
		}
		if drift <= tol {
			baseTicks = r.expectedAudioDTS
		}
	}

	for i, au := range aus {
		if len(au) == 0 {
			continue
		}
		dts := baseTicks + uint64(i)*uint64(frameSamples)
		if err := r.writer.AddAudioSample(dts, bytes.Clone(au)); err != nil {
			return err
		}
		r.expectedAudioDTS = dts + uint64(frameSamples)
		r.hasExpectedAudio = true
	}
	r.lastAudioUnwrapped = unwrapped
	r.hasLastAudio = true
	return nil
}

func (r *TSRemuxer) replayPreKeyframeAudio() {
	if len(r.preKeyframeAudio) == 0 {
		return
	}
	sr := r.writer.audioSampleRate()
	if sr <= 0 {
		r.preKeyframeAudio = nil
		return
	}
	frameSamples := r.writer.audioFrameSamples()
	kept := r.preKeyframeAudio
	r.preKeyframeAudio = nil

	for _, ap := range kept {
		diff := ap.unwrapped90k - r.epochBase90k
		if diff < -tsPreKeyframeAudioWin90k || diff > tsMaxForwardJump90k {
			continue
		}
		if diff < 0 {
			diff = 0
		}
		dts := r.epochAudioOrigin + mulDiv64(uint64(diff), uint64(sr), uint64(VideoTimescale))
		if r.hasExpectedAudio && dts < r.expectedAudioDTS {
			dts = r.expectedAudioDTS
		}
		if err := r.writer.AddAudioSample(dts, ap.data); err == nil {
			r.expectedAudioDTS = dts + uint64(frameSamples)
			r.hasExpectedAudio = true
			r.lastAudioUnwrapped = ap.unwrapped90k
			r.hasLastAudio = true
		}
	}
}

// feedVideoOnlyFallback demuxes video PES packets directly via go-astits when a
// trailing TS segment declares an AAC track in PMT but carries zero audio PES
// packets (preventing mediacommon's ADTS probe from aborting the segment).
func (r *TSRemuxer) feedVideoOnlyFallback(ctx context.Context, segData []byte) error {
	dmx := astits.NewDemuxer(ctx, bytes.NewReader(segData), astits.DemuxerOptPacketSize(tsPacketSize))
	videoPID := uint16(0)
	var codec VideoCodec
	sawVideo := false
	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		data, err := dmx.NextData()
		if err != nil {
			if errors.Is(err, astits.ErrNoMorePackets) {
				break
			}
			return err
		}
		if data.PMT != nil && videoPID == 0 {
			for _, es := range data.PMT.ElementaryStreams {
				switch es.StreamType {
				case astits.StreamTypeH264Video:
					videoPID = es.ElementaryPID
					codec = VideoCodecAVC
				case astits.StreamTypeH265Video:
					videoPID = es.ElementaryPID
					codec = VideoCodecHEVC
				}
				if videoPID != 0 {
					break
				}
			}
			continue
		}
		if data.PES == nil || videoPID == 0 || data.PID != videoPID {
			continue
		}
		oh := data.PES.Header.OptionalHeader
		if oh == nil || oh.PTS == nil || oh.PTSDTSIndicator == astits.PTSDTSIndicatorNoPTSOrDTS || oh.PTSDTSIndicator == astits.PTSDTSIndicatorIsForbidden {
			continue
		}
		pts := oh.PTS.Base
		dts := pts
		if oh.PTSDTSIndicator == astits.PTSDTSIndicatorBothPresent && oh.DTS != nil {
			dts = oh.DTS.Base
		}
		var au h264.AnnexB
		if err := au.Unmarshal(data.PES.Data); err != nil {
			continue
		}
		sawVideo = true
		switch codec {
		case VideoCodecAVC:
			if err := r.handleH264AU(pts, dts, au); err != nil {
				return err
			}
		case VideoCodecHEVC:
			if err := r.handleH265AU(pts, dts, au); err != nil {
				return err
			}
		}
	}
	if !sawVideo {
		return io.EOF
	}
	return nil
}

func computeSignedTS33Diff(pts, dts int64) int32 {
	diff := (pts - dts) & ts33Mask
	if diff > ts33Half {
		diff -= ts33Modulus
	}
	if diff > math.MaxInt32 {
		return math.MaxInt32
	}
	if diff < math.MinInt32 {
		return math.MinInt32
	}
	return int32(diff)
}

func trimToMPEGTSStart(data []byte) ([]byte, bool) {
	if len(data) < tsPacketSize {
		return nil, false
	}
	// Fast path: starts cleanly with 0x47 and next packet boundary also has 0x47 (or single packet).
	if data[0] == tsSyncByte && (len(data) < tsPacketSize*2 || data[tsPacketSize] == tsSyncByte) {
		return data, true
	}
	// Skip optional leading ID3v2 header (e.g. HLS timed metadata prefix).
	start := 0
	if len(data) >= 10 && data[0] == 'I' && data[1] == 'D' && data[2] == '3' {
		id3Size := int(data[6]&0x7f)<<21 | int(data[7]&0x7f)<<14 | int(data[8]&0x7f)<<7 | int(data[9]&0x7f)
		if next := 10 + id3Size; next < len(data) {
			start = next
		}
	}
	limit := min(len(data)-tsPacketSize, start+tsPacketSize*2)
	for i := start; i <= limit; i++ {
		if data[i] != tsSyncByte {
			continue
		}
		if len(data)-i < tsPacketSize*2 || data[i+tsPacketSize] == tsSyncByte {
			return data[i:], true
		}
	}
	return nil, false
}

func mulDiv64(a, b, div uint64) uint64 {
	if div == 0 {
		return 0
	}
	hi, lo := bits.Mul64(a, b)
	q, _ := bits.Div64(hi, lo, div)
	return q
}
