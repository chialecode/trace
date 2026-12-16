package hlsremux

import (
	"bytes"
	"fmt"
	"io"
	"math"

	"github.com/Eyevinn/mp4ff/mp4"
)

const (
	// VideoTimescale is the canonical 90kHz MPEG-TS / ISO BMFF video timescale.
	VideoTimescale uint32 = 90000

	defaultMinKeyframeMs    int64 = 1000
	defaultMaxFragmentMs    int64 = 2000
	defaultMaxFragmentBytes int64 = 4 * 1024 * 1024
)

// FMP4WriterOptions configures fragment buffering bounds and track mode for FMP4Writer.
type FMP4WriterOptions struct {
	// AudioOnly permits initializing and writing an audio-only fMP4 stream
	// (e.g. a separate HLS #EXT-X-MEDIA:TYPE=AUDIO TS rendition).
	AudioOnly        bool
	MinKeyframeMs    int64
	MaxFragmentMs    int64
	MaxFragmentBytes int64
}

func (o FMP4WriterOptions) withDefaults() FMP4WriterOptions {
	if o.MinKeyframeMs <= 0 {
		o.MinKeyframeMs = defaultMinKeyframeMs
	}
	if o.MaxFragmentMs <= 0 {
		o.MaxFragmentMs = defaultMaxFragmentMs
	}
	if o.MaxFragmentBytes <= 0 {
		o.MaxFragmentBytes = defaultMaxFragmentBytes
	}
	return o
}

// FMP4ResumeState captures the exact committed fMP4 boundary state required to
// truncate and resume appending fragments without re-downloading prior segments.
// Contains strictly numeric/codec metadata and zero URLs or secrets.
type FMP4ResumeState struct {
	WrittenBytes      int64      `json:"writtenBytes"`
	SeqNumber         uint32     `json:"seqNumber"`
	VideoEndDTS       uint64     `json:"videoEndDts"`
	AudioEndDTS       uint64     `json:"audioEndDts"`
	VideoDur          uint64     `json:"videoDur"`
	AudioDur          uint64     `json:"audioDur"`
	LastVideoDur      uint32     `json:"lastVideoDur,omitempty"`
	LastAudioDur      uint32     `json:"lastAudioDur,omitempty"`
	InitWritten       bool       `json:"initWritten"`
	InitHasVideo      bool       `json:"initHasVideo"`
	InitHasAudio      bool       `json:"initHasAudio"`
	VideoTrackID      uint32     `json:"videoTrackId,omitempty"`
	AudioTrackID      uint32     `json:"audioTrackId,omitempty"`
	VideoCodec        VideoCodec `json:"videoCodec,omitempty"`
	Width             int        `json:"width,omitempty"`
	Height            int        `json:"height,omitempty"`
	AudioSampleRate   int        `json:"audioSampleRate,omitempty"`
	AudioChannels     int        `json:"audioChannels,omitempty"`
	AudioFrameSamples uint32     `json:"audioFrameSamples,omitempty"`
	ConfigFingerprint string     `json:"configFingerprint,omitempty"`
}

type bufferedSample struct {
	dts        uint64
	dur        uint32
	cts        int32
	isKeyframe bool
	data       []byte
}

// EncodeInitSegment builds an ISO BMFF ftyp+moov initialization segment for the
// supplied video and/or audio codec configurations.
func EncodeInitSegment(videoCfg *VideoConfig, audioCfg *AudioConfig) (raw []byte, videoTrackID uint32, audioTrackID uint32, err error) {
	if videoCfg == nil && audioCfg == nil {
		return nil, 0, 0, &FormatError{Reason: "缺少视频或音频编码参数集"}
	}
	init := mp4.CreateEmptyInit()
	movieTS := VideoTimescale
	if videoCfg == nil && audioCfg != nil && audioCfg.SampleRate > 0 {
		movieTS = uint32(audioCfg.SampleRate)
	}
	init.Moov.Mvhd.Timescale = movieTS

	if videoCfg != nil {
		vTrak := init.AddEmptyTrack(VideoTimescale, "video", "und")
		switch videoCfg.Codec {
		case VideoCodecAVC:
			if len(videoCfg.SPS) == 0 || len(videoCfg.PPS) == 0 {
				return nil, 0, 0, &FormatError{Reason: "AVC 初始化缺少 SPS 或 PPS"}
			}
			if err := vTrak.SetAVCDescriptor("avc1", videoCfg.SPS, videoCfg.PPS, true); err != nil {
				return nil, 0, 0, &FormatError{Reason: "构建 avc1 初始化描述失败", Err: err}
			}
		case VideoCodecHEVC:
			if len(videoCfg.VPS) == 0 || len(videoCfg.SPS) == 0 || len(videoCfg.PPS) == 0 {
				return nil, 0, 0, &FormatError{Reason: "HEVC 初始化缺少 VPS、SPS 或 PPS"}
			}
			if err := vTrak.SetHEVCDescriptor("hvc1", videoCfg.VPS, videoCfg.SPS, videoCfg.PPS, videoCfg.SEI, true); err != nil {
				return nil, 0, 0, &FormatError{Reason: "构建 hvc1 初始化描述失败", Err: err}
			}
		default:
			return nil, 0, 0, &UnsupportedError{Media: "video", Codec: string(videoCfg.Codec)}
		}
		if vTrak.Tkhd != nil {
			if videoCfg.Width > 0 {
				vTrak.Tkhd.Width = mp4.Fixed32(uint32(videoCfg.Width) << 16)
			}
			if videoCfg.Height > 0 {
				vTrak.Tkhd.Height = mp4.Fixed32(uint32(videoCfg.Height) << 16)
			}
			videoTrackID = vTrak.Tkhd.TrackID
		}
	}

	if audioCfg != nil {
		if audioCfg.ASC == nil || audioCfg.SampleRate <= 0 {
			return nil, 0, 0, &FormatError{Reason: "AAC 初始化缺少有效的 AudioSpecificConfig"}
		}
		aTrak := init.AddEmptyTrack(uint32(audioCfg.SampleRate), "audio", "und")
		if err := aTrak.SetAACDescriptorFromConfig(audioCfg.ASC); err != nil {
			return nil, 0, 0, &FormatError{Reason: "构建 mp4a 初始化描述失败", Err: err}
		}
		if aTrak.Tkhd != nil {
			audioTrackID = aTrak.Tkhd.TrackID
		}
	}

	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		return nil, 0, 0, fmt.Errorf("hlsremux: 编码 fMP4 InitSegment 失败: %w", err)
	}
	return buf.Bytes(), videoTrackID, audioTrackID, nil
}

// FMP4Writer streams elementary video (H.264/HEVC) and/or audio (AAC) samples
// directly into GOP-bounded fMP4 fragments on disk with O(1) memory overhead.
type FMP4Writer struct {
	target io.Writer
	opts   FMP4WriterOptions

	videoCfg *VideoConfig
	audioCfg *AudioConfig

	initWritten  bool
	initHasVideo bool
	initHasAudio bool
	videoTrackID uint32
	audioTrackID uint32

	resumedFingerprint string
	resumedAudioRate   int
	resumedAudioCh     int
	resumedAudioFrame  uint32
	resumedVideoCodec  VideoCodec
	resumedWidth       int
	resumedHeight      int

	vBuf          []bufferedSample
	aBuf          []bufferedSample
	bufferedBytes int64
	lastVideoDur  uint32
	lastAudioDur  uint32
	prevVideoDTS  uint64
	prevAudioDTS  uint64
	hasPrevVideo  bool
	hasPrevAudio  bool

	encodeBuf          bytes.Buffer
	seqNumber          uint32
	writtenBytes       int64
	flushedVideoEndDTS uint64
	flushedAudioEndDTS uint64
	flushedVideoDur    uint64
	flushedAudioDur    uint64
}

// NewFMP4Writer creates a fresh streaming fMP4 writer over target.
func NewFMP4Writer(target io.Writer, opts FMP4WriterOptions) *FMP4Writer {
	return &FMP4Writer{
		target: target,
		opts:   opts.withDefaults(),
	}
}

// NewResumedFMP4Writer creates a writer positioned at an already-committed
// fMP4 fragment boundary on disk (after truncating target to state.WrittenBytes).
func NewResumedFMP4Writer(target io.Writer, state FMP4ResumeState, opts FMP4WriterOptions) *FMP4Writer {
	w := &FMP4Writer{
		target:             target,
		opts:               opts.withDefaults(),
		initWritten:        state.InitWritten,
		initHasVideo:       state.InitHasVideo,
		initHasAudio:       state.InitHasAudio,
		videoTrackID:       state.VideoTrackID,
		audioTrackID:       state.AudioTrackID,
		resumedFingerprint: state.ConfigFingerprint,
		resumedAudioRate:   state.AudioSampleRate,
		resumedAudioCh:     state.AudioChannels,
		resumedAudioFrame:  state.AudioFrameSamples,
		resumedVideoCodec:  state.VideoCodec,
		resumedWidth:       state.Width,
		resumedHeight:      state.Height,
		seqNumber:          state.SeqNumber,
		writtenBytes:       state.WrittenBytes,
		flushedVideoEndDTS: state.VideoEndDTS,
		flushedAudioEndDTS: state.AudioEndDTS,
		flushedVideoDur:    state.VideoDur,
		flushedAudioDur:    state.AudioDur,
		lastVideoDur:       state.LastVideoDur,
		lastAudioDur:       state.LastAudioDur,
	}
	if w.initHasVideo && w.videoTrackID == 0 {
		w.videoTrackID = 1
	}
	if w.initHasAudio && w.audioTrackID == 0 {
		if w.initHasVideo {
			w.audioTrackID = 2
		} else {
			w.audioTrackID = 1
		}
	}
	if state.VideoEndDTS > 0 {
		w.prevVideoDTS = state.VideoEndDTS - 1
		w.hasPrevVideo = true
	}
	if state.AudioEndDTS > 0 {
		w.prevAudioDTS = state.AudioEndDTS - 1
		w.hasPrevAudio = true
	}
	return w
}

// SetVideoConfig sets or validates the active video parameter sets.
// Once the fMP4 InitSegment has been locked, an incompatible parameter-set
// change is rejected with *UnsupportedError.
func (w *FMP4Writer) SetVideoConfig(cfg *VideoConfig) error {
	if cfg == nil {
		return nil
	}
	if w.videoCfg != nil {
		if bytes.Equal(w.videoCfg.Canonical, cfg.Canonical) {
			return nil
		}
		if w.initWritten {
			return &UnsupportedError{
				Media:  "video",
				Codec:  string(cfg.Codec),
				Reason: "分段流中途变更视频编码参数或分辨率，暂不支持单文件合并",
			}
		}
	} else if w.initWritten {
		if !w.initHasVideo {
			return &UnsupportedError{
				Media:  "video",
				Codec:  string(cfg.Codec),
				Reason: "续传分段出现未初始化的视频轨",
			}
		}
		if w.resumedVideoCodec != "" && w.resumedVideoCodec != cfg.Codec {
			return &UnsupportedError{
				Media:  "video",
				Codec:  string(cfg.Codec),
				Reason: "续传分段视频编码与已缓存片段不一致",
			}
		}
		if w.resumedWidth > 0 && w.resumedHeight > 0 && (cfg.Width != w.resumedWidth || cfg.Height != w.resumedHeight) {
			return &UnsupportedError{
				Media:  "video",
				Codec:  string(cfg.Codec),
				Reason: "续传分段视频分辨率与已缓存片段不一致",
			}
		}
	}
	w.videoCfg = cfg
	return w.verifyResumedFingerprint()
}

// SetAudioConfig sets or validates the active AAC AudioSpecificConfig.
func (w *FMP4Writer) SetAudioConfig(cfg *AudioConfig) error {
	if cfg == nil {
		return nil
	}
	if w.audioCfg != nil {
		if bytes.Equal(w.audioCfg.Canonical, cfg.Canonical) {
			return nil
		}
		if w.initWritten && w.initHasAudio {
			return &UnsupportedError{
				Media:  "audio",
				Codec:  "mp4a",
				Reason: "分段流中途变更音频编码参数，暂不支持单文件合并",
			}
		}
	} else if w.initWritten && w.initHasAudio {
		if w.resumedAudioRate > 0 && cfg.SampleRate != w.resumedAudioRate {
			return &UnsupportedError{
				Media:  "audio",
				Codec:  "mp4a",
				Reason: "续传分段音频采样率与已缓存片段不一致",
			}
		}
	}
	w.audioCfg = cfg
	return w.verifyResumedFingerprint()
}

func (w *FMP4Writer) verifyResumedFingerprint() error {
	if !w.initWritten || w.resumedFingerprint == "" {
		return nil
	}
	if w.initHasVideo && w.videoCfg == nil {
		return nil
	}
	if w.initHasAudio && w.audioCfg == nil {
		return nil
	}
	var v *VideoConfig
	var a *AudioConfig
	if w.initHasVideo {
		v = w.videoCfg
	}
	if w.initHasAudio {
		a = w.audioCfg
	}
	if got := ConfigFingerprint(v, a); got != w.resumedFingerprint {
		return &UnsupportedError{
			Media:  "stream",
			Codec:  string(w.resumedVideoCodec),
			Reason: "续传分段编码参数集与已缓存片段不一致",
		}
	}
	return nil
}

// AddVideoSample appends one length-prefixed avc1/hvc1 video access unit at
// monotonic 90kHz decode time dts with signed composition offset cts.
func (w *FMP4Writer) AddVideoSample(dts uint64, cts int32, isKeyframe bool, avccPayload []byte) error {
	if len(avccPayload) == 0 {
		return nil
	}
	if w.opts.AudioOnly {
		return nil
	}
	if w.hasPrevVideo {
		minDTS := w.prevVideoDTS + 1
		if w.flushedVideoEndDTS > minDTS {
			minDTS = w.flushedVideoEndDTS
		}
		if dts < minDTS {
			dts = minDTS
		}
	} else if w.flushedVideoEndDTS > 0 && dts < w.flushedVideoEndDTS {
		dts = w.flushedVideoEndDTS
	}
	w.prevVideoDTS = dts
	w.hasPrevVideo = true

	if n := len(w.vBuf); n > 0 {
		dur64 := dts - w.vBuf[n-1].dts
		if dur64 == 0 {
			dur64 = 1
		}
		if dur64 > math.MaxUint32 {
			dur64 = math.MaxUint32
		}
		w.vBuf[n-1].dur = uint32(dur64)
		w.lastVideoDur = uint32(dur64)
	}

	// Flush complete buffered samples before appending when hitting GOP or size bounds.
	if len(w.vBuf) > 0 {
		spanTicks := dts - w.vBuf[0].dts
		spanMs := int64(spanTicks * 1000 / uint64(VideoTimescale))
		canInit := w.initWritten || w.videoCfg != nil
		shouldFlush := (isKeyframe && spanMs >= w.opts.MinKeyframeMs) ||
			spanMs >= w.opts.MaxFragmentMs ||
			w.bufferedBytes >= w.opts.MaxFragmentBytes
		if canInit && shouldFlush {
			if err := w.flushPending(false); err != nil {
				return err
			}
		}
	}

	w.vBuf = append(w.vBuf, bufferedSample{
		dts:        dts,
		cts:        cts,
		isKeyframe: isKeyframe,
		data:       avccPayload,
	})
	w.bufferedBytes += int64(len(avccPayload))
	return nil
}

// AddAudioSample appends one raw AAC access unit at monotonic audio-timescale dts.
func (w *FMP4Writer) AddAudioSample(dts uint64, rawAAC []byte) error {
	if len(rawAAC) == 0 {
		return nil
	}
	if w.initWritten && !w.initHasAudio {
		return nil
	}
	if w.hasPrevAudio {
		minDTS := w.prevAudioDTS + 1
		if w.flushedAudioEndDTS > minDTS {
			minDTS = w.flushedAudioEndDTS
		}
		if dts < minDTS {
			dts = minDTS
		}
	} else if w.flushedAudioEndDTS > 0 && dts < w.flushedAudioEndDTS {
		dts = w.flushedAudioEndDTS
	}
	w.prevAudioDTS = dts
	w.hasPrevAudio = true

	if n := len(w.aBuf); n > 0 {
		dur64 := dts - w.aBuf[n-1].dts
		if dur64 == 0 {
			dur64 = 1
		}
		if dur64 > math.MaxUint32 {
			dur64 = math.MaxUint32
		}
		w.aBuf[n-1].dur = uint32(dur64)
		w.lastAudioDur = uint32(dur64)
	}

	if w.opts.AudioOnly && len(w.aBuf) > 0 && w.audioSampleRate() > 0 {
		spanTicks := dts - w.aBuf[0].dts
		spanMs := int64(spanTicks * 1000 / uint64(w.audioSampleRate()))
		if (w.initWritten || w.audioCfg != nil) && (spanMs >= w.opts.MaxFragmentMs || w.bufferedBytes >= w.opts.MaxFragmentBytes) {
			if err := w.flushPending(false); err != nil {
				return err
			}
		}
	}

	w.aBuf = append(w.aBuf, bufferedSample{
		dts:        dts,
		isKeyframe: true,
		data:       rawAAC,
	})
	w.bufferedBytes += int64(len(rawAAC))

	if w.initWritten && w.initHasAudio && !w.opts.AudioOnly && (len(w.aBuf) >= 512 || w.bufferedBytes >= w.opts.MaxFragmentBytes) {
		return w.flushAudioOnly()
	}
	return nil
}

// Flush writes all remaining buffered samples as a complete moof+mdat fragment.
// After Flush returns nil, the underlying writer is positioned on a clean
// fragment boundary suitable for checkpointing and resume.
func (w *FMP4Writer) Flush() error {
	if len(w.vBuf) == 0 && len(w.aBuf) == 0 {
		return nil
	}
	if !w.initWritten {
		if !w.opts.AudioOnly && w.videoCfg == nil {
			// Drop orphan pre-config samples rather than writing a broken init.
			w.vBuf = nil
			w.aBuf = nil
			w.bufferedBytes = 0
			return nil
		}
		if w.opts.AudioOnly && w.audioCfg == nil {
			w.aBuf = nil
			w.bufferedBytes = 0
			return nil
		}
	}
	return w.flushPending(true)
}

// State returns a snapshot of the writer's committed fMP4 boundary state.
func (w *FMP4Writer) State() FMP4ResumeState {
	st := FMP4ResumeState{
		WrittenBytes:      w.writtenBytes,
		SeqNumber:         w.seqNumber,
		VideoEndDTS:       w.flushedVideoEndDTS,
		AudioEndDTS:       w.flushedAudioEndDTS,
		VideoDur:          w.flushedVideoDur,
		AudioDur:          w.flushedAudioDur,
		LastVideoDur:      w.lastVideoDur,
		LastAudioDur:      w.lastAudioDur,
		InitWritten:       w.initWritten,
		InitHasVideo:      w.initHasVideo,
		InitHasAudio:      w.initHasAudio,
		VideoTrackID:      w.videoTrackID,
		AudioTrackID:      w.audioTrackID,
		VideoCodec:        w.resumedVideoCodec,
		Width:             w.resumedWidth,
		Height:            w.resumedHeight,
		AudioSampleRate:   w.resumedAudioRate,
		AudioChannels:     w.resumedAudioCh,
		AudioFrameSamples: w.resumedAudioFrame,
		ConfigFingerprint: w.resumedFingerprint,
	}
	if w.videoCfg != nil {
		st.VideoCodec = w.videoCfg.Codec
		st.Width = w.videoCfg.Width
		st.Height = w.videoCfg.Height
	}
	if w.audioCfg != nil {
		st.AudioSampleRate = w.audioCfg.SampleRate
		st.AudioChannels = w.audioCfg.Channels
		st.AudioFrameSamples = w.audioCfg.SamplesPerFrame
	}
	if st.ConfigFingerprint == "" && w.initWritten {
		var v *VideoConfig
		var a *AudioConfig
		if w.initHasVideo {
			v = w.videoCfg
		}
		if w.initHasAudio {
			a = w.audioCfg
		}
		st.ConfigFingerprint = ConfigFingerprint(v, a)
	}
	return st
}

// FlushedDurationSec returns the maximum flushed track duration in seconds.
func (w *FMP4Writer) FlushedDurationSec() float64 {
	var durSec float64
	if w.flushedVideoDur > 0 {
		durSec = float64(w.flushedVideoDur) / float64(VideoTimescale)
	}
	if sr := w.audioSampleRate(); sr > 0 && w.flushedAudioDur > 0 {
		aSec := float64(w.flushedAudioDur) / float64(sr)
		if aSec > durSec {
			durSec = aSec
		}
	}
	return durSec
}

func (w *FMP4Writer) audioSampleRate() int {
	if w.audioCfg != nil && w.audioCfg.SampleRate > 0 {
		return w.audioCfg.SampleRate
	}
	return w.resumedAudioRate
}

func (w *FMP4Writer) audioFrameSamples() uint32 {
	if w.audioCfg != nil && w.audioCfg.SamplesPerFrame > 0 {
		return w.audioCfg.SamplesPerFrame
	}
	if w.resumedAudioFrame > 0 {
		return w.resumedAudioFrame
	}
	if w.lastAudioDur > 0 {
		return w.lastAudioDur
	}
	return 1024
}

func (w *FMP4Writer) writeInitSegment() error {
	var vCfg *VideoConfig
	var aCfg *AudioConfig
	if !w.opts.AudioOnly {
		vCfg = w.videoCfg
		if vCfg == nil {
			return &FormatError{Reason: "缺少视频编码参数集"}
		}
	}
	if w.audioCfg != nil {
		aCfg = w.audioCfg
	} else if w.opts.AudioOnly {
		return &FormatError{Reason: "缺少音频编码参数集"}
	}
	raw, vID, aID, err := EncodeInitSegment(vCfg, aCfg)
	if err != nil {
		return err
	}
	n, err := w.target.Write(raw)
	w.writtenBytes += int64(n)
	if err != nil {
		return err
	}
	w.initWritten = true
	w.initHasVideo = vCfg != nil
	w.initHasAudio = aCfg != nil
	w.videoTrackID = vID
	w.audioTrackID = aID
	w.resumedFingerprint = ConfigFingerprint(vCfg, aCfg)
	if vCfg != nil {
		w.resumedVideoCodec = vCfg.Codec
		w.resumedWidth = vCfg.Width
		w.resumedHeight = vCfg.Height
	}
	if aCfg != nil {
		w.resumedAudioRate = aCfg.SampleRate
		w.resumedAudioCh = aCfg.Channels
		w.resumedAudioFrame = aCfg.SamplesPerFrame
	}
	return nil
}

func (w *FMP4Writer) flushPending(flushAll bool) error {
	if !w.initWritten {
		if err := w.writeInitSegment(); err != nil {
			return err
		}
	}
	vFlush, aFlush := w.selectFlushSamples(flushAll)
	if len(vFlush) == 0 && len(aFlush) == 0 {
		return nil
	}
	frag, err := w.buildFragment(vFlush, aFlush)
	if err != nil {
		return err
	}
	return w.writeFragment(frag)
}

func (w *FMP4Writer) flushAudioOnly() error {
	if !w.initWritten || !w.initHasAudio || len(w.aBuf) < 2 {
		return nil
	}
	split := len(w.aBuf) - 1
	aFlush := w.aBuf[:split]
	remaining := make([]bufferedSample, 1)
	remaining[0] = w.aBuf[split]
	w.aBuf = remaining
	frag, err := w.buildFragment(nil, aFlush)
	if err != nil {
		return err
	}
	return w.writeFragment(frag)
}

func (w *FMP4Writer) selectFlushSamples(flushAll bool) (vFlush, aFlush []bufferedSample) {
	if w.initHasVideo && len(w.vBuf) > 0 {
		if flushAll {
			lastIdx := len(w.vBuf) - 1
			if w.vBuf[lastIdx].dur == 0 {
				dur := w.lastVideoDur
				if dur == 0 {
					dur = 3000 // ~33.33ms fallback at 90kHz
				}
				w.vBuf[lastIdx].dur = dur
			}
			vFlush = w.vBuf
			w.vBuf = nil
		} else {
			vFlush = w.vBuf
			w.vBuf = nil
		}
	} else if !w.initHasVideo {
		w.vBuf = nil
	}

	if w.initHasAudio && len(w.aBuf) > 0 {
		if flushAll {
			lastIdx := len(w.aBuf) - 1
			if w.aBuf[lastIdx].dur == 0 {
				w.aBuf[lastIdx].dur = w.audioFrameSamples()
			}
			aFlush = w.aBuf
			w.aBuf = nil
		} else if len(w.aBuf) >= 2 {
			split := len(w.aBuf) - 1
			aFlush = w.aBuf[:split]
			remaining := make([]bufferedSample, 1)
			remaining[0] = w.aBuf[split]
			w.aBuf = remaining
		} else if w.flushedAudioDur == 0 && len(w.aBuf) == 1 {
			w.aBuf[0].dur = w.audioFrameSamples()
			aFlush = w.aBuf
			w.aBuf = nil
		}
	} else if !w.initHasAudio {
		w.aBuf = nil
	}
	return vFlush, aFlush
}

func (w *FMP4Writer) buildFragment(vFlush, aFlush []bufferedSample) (*mp4.Fragment, error) {
	var trackIDs []uint32
	if len(vFlush) > 0 && w.videoTrackID > 0 {
		trackIDs = append(trackIDs, w.videoTrackID)
	}
	if len(aFlush) > 0 && w.audioTrackID > 0 {
		trackIDs = append(trackIDs, w.audioTrackID)
	}
	if len(trackIDs) == 0 {
		return nil, nil
	}

	w.seqNumber++
	frag, err := mp4.CreateMultiTrackFragment(w.seqNumber, trackIDs)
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
		}, w.videoTrackID); err != nil {
			return nil, err
		}
		w.flushedVideoEndDTS = s.dts + uint64(dur)
		w.flushedVideoDur += uint64(dur)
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
		}, w.audioTrackID); err != nil {
			return nil, err
		}
		w.flushedAudioEndDTS = s.dts + uint64(dur)
		w.flushedAudioDur += uint64(dur)
	}
	return frag, nil
}

func (w *FMP4Writer) writeFragment(frag *mp4.Fragment) error {
	if frag == nil {
		return nil
	}
	w.encodeBuf.Reset()
	if err := frag.Encode(&w.encodeBuf); err != nil {
		return err
	}
	n, err := w.target.Write(w.encodeBuf.Bytes())
	w.writtenBytes += int64(n)
	if err != nil {
		return err
	}
	var rem int64
	for _, s := range w.vBuf {
		rem += int64(len(s.data))
	}
	for _, s := range w.aBuf {
		rem += int64(len(s.data))
	}
	w.bufferedBytes = rem
	return nil
}
