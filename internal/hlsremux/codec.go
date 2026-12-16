package hlsremux

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
)

// VideoCodec identifies the normalized ISO BMFF sample entry FourCC for video.
type VideoCodec string

const (
	VideoCodecAVC  VideoCodec = "avc1"
	VideoCodecHEVC VideoCodec = "hvc1"
)

// UnsupportedError indicates an unsupported codec, encrypted media stream, or
// incompatible mid-stream codec/resolution switch.
type UnsupportedError struct {
	Media  string
	Codec  string
	Reason string
}

func (e *UnsupportedError) Error() string {
	if e == nil {
		return ""
	}
	if e.Reason != "" {
		if e.Media != "" || e.Codec != "" {
			return fmt.Sprintf("hlsremux: %s (%s/%s)", e.Reason, e.Media, e.Codec)
		}
		return "hlsremux: " + e.Reason
	}
	return fmt.Sprintf("hlsremux: 不支持的媒体编码 (%s/%s)", e.Media, e.Codec)
}

// IsUnsupported reports whether err is an UnsupportedError.
func IsUnsupported(err error) bool {
	var target *UnsupportedError
	return errors.As(err, &target)
}

// FormatError indicates malformed container framing, parameter sets, or samples.
type FormatError struct {
	Reason string
	Err    error
}

func (e *FormatError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("hlsremux: %s: %v", e.Reason, e.Err)
	}
	return "hlsremux: " + e.Reason
}

func (e *FormatError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// IsFormatError reports whether err is a FormatError.
func IsFormatError(err error) bool {
	var target *FormatError
	return errors.As(err, &target)
}

// EncryptedError indicates encrypted HLS or CENC/DRM ISO BMFF content.
type EncryptedError struct {
	BoxType string
	Reason  string
}

func (e *EncryptedError) Error() string {
	if e == nil {
		return ""
	}
	if e.BoxType != "" {
		return fmt.Sprintf("hlsremux: 不支持加密媒体 (%s): %s", e.BoxType, e.Reason)
	}
	return "hlsremux: 不支持加密媒体: " + e.Reason
}

// IsEncrypted reports whether err is an EncryptedError.
func IsEncrypted(err error) bool {
	var target *EncryptedError
	return errors.As(err, &target)
}

// VideoConfig holds validated AVC or HEVC decoder configuration and parameter sets.
type VideoConfig struct {
	Codec       VideoCodec
	Width       int
	Height      int
	NALULenSize int
	VPS         [][]byte
	SPS         [][]byte
	PPS         [][]byte
	SEI         [][]byte
	Canonical   []byte // Canonical parameter-set fingerprint (ignores NALU length prefix size)
}

// AudioConfig holds validated AAC AudioSpecificConfig parameters.
type AudioConfig struct {
	ASC             *aac.AudioSpecificConfig
	SampleRate      int
	Channels        int
	SamplesPerFrame uint32
	Canonical       []byte
}

// NewAVCVideoConfig constructs a validated H.264 VideoConfig from raw SPS and PPS NALUs.
func NewAVCVideoConfig(sps, pps [][]byte) (*VideoConfig, error) {
	spsList := FilterNonEmptyNALUs(sps)
	ppsList := FilterNonEmptyNALUs(pps)
	if len(spsList) == 0 || len(ppsList) == 0 {
		return nil, &FormatError{Reason: "AVC 参数集缺少非空 SPS 或 PPS"}
	}
	parsedSPS, err := avc.ParseSPSNALUnit(spsList[0], false)
	if err != nil || parsedSPS == nil || parsedSPS.Width == 0 || parsedSPS.Height == 0 {
		return nil, &FormatError{Reason: "解析 AVC SPS 失败", Err: err}
	}
	return &VideoConfig{
		Codec:       VideoCodecAVC,
		Width:       int(parsedSPS.Width),
		Height:      int(parsedSPS.Height),
		NALULenSize: 4,
		SPS:         spsList,
		PPS:         ppsList,
		Canonical:   BuildCanonicalVideoPS(VideoCodecAVC, nil, spsList, ppsList),
	}, nil
}

// NewHEVCVideoConfig constructs a validated H.265 VideoConfig from raw VPS, SPS, PPS, and optional SEI NALUs.
func NewHEVCVideoConfig(vps, sps, pps, sei [][]byte) (*VideoConfig, error) {
	vpsList := FilterNonEmptyNALUs(vps)
	spsList := FilterNonEmptyNALUs(sps)
	ppsList := FilterNonEmptyNALUs(pps)
	seiList := FilterNonEmptyNALUs(sei)
	if len(vpsList) == 0 || len(spsList) == 0 || len(ppsList) == 0 {
		return nil, &FormatError{Reason: "HEVC 参数集缺少非空 VPS、SPS 或 PPS"}
	}
	parsedSPS, err := hevc.ParseSPSNALUnit(spsList[0])
	if err != nil || parsedSPS == nil {
		return nil, &FormatError{Reason: "解析 HEVC SPS 失败", Err: err}
	}
	w, h := parsedSPS.ImageSize()
	if w == 0 || h == 0 {
		return nil, &FormatError{Reason: "HEVC SPS 分辨率无效"}
	}
	return &VideoConfig{
		Codec:       VideoCodecHEVC,
		Width:       int(w),
		Height:      int(h),
		NALULenSize: 4,
		VPS:         vpsList,
		SPS:         spsList,
		PPS:         ppsList,
		SEI:         seiList,
		Canonical:   BuildCanonicalVideoPS(VideoCodecHEVC, vpsList, spsList, ppsList),
	}, nil
}

// DecodeAVCConfigRecord parses an ISO BMFF / FLV AVCDecoderConfigurationRecord (avcC).
// Returns (nil, nil) for a too-short sequence header that carries no parameter sets.
func DecodeAVCConfigRecord(raw []byte) (*VideoConfig, error) {
	if len(raw) < 7 || (raw[5]&0x1f == 0 && raw[6] == 0) {
		return nil, nil
	}
	lso := raw[4] & 0x03
	if lso == 2 {
		return nil, &FormatError{Reason: "AVC 不允许 3 字节 NALU 长度前缀"}
	}
	naluLenSize := int(lso) + 1
	normalized := append([]byte(nil), raw...)
	normalized[4] |= 0x03
	dcr, err := avc.DecodeAVCDecConfRec(normalized)
	if err != nil {
		return nil, &FormatError{Reason: "解析 avcC 失败", Err: err}
	}
	cfg, err := NewAVCVideoConfig(dcr.SPSnalus, dcr.PPSnalus)
	if err != nil {
		return nil, err
	}
	cfg.NALULenSize = naluLenSize
	return cfg, nil
}

// DecodeHEVCConfigRecord parses an ISO BMFF / FLV HEVCDecoderConfigurationRecord (hvcC).
// Returns (nil, nil) for a too-short sequence header that carries no parameter sets.
func DecodeHEVCConfigRecord(raw []byte) (*VideoConfig, error) {
	if len(raw) < 23 || raw[22] == 0 {
		return nil, nil
	}
	lso := raw[21] & 0x03
	if lso == 2 {
		return nil, &FormatError{Reason: "HEVC 不允许 3 字节 NALU 长度前缀"}
	}
	naluLenSize := int(lso) + 1
	normalized := append([]byte(nil), raw...)
	normalized[21] |= 0x03
	hdcr, err := hevc.DecodeHEVCDecConfRec(normalized)
	if err != nil {
		return nil, &FormatError{Reason: "解析 hvcC 失败", Err: err}
	}
	cfg, err := NewHEVCVideoConfig(
		hdcr.GetNalusForType(hevc.NALU_VPS),
		hdcr.GetNalusForType(hevc.NALU_SPS),
		hdcr.GetNalusForType(hevc.NALU_PPS),
		hdcr.GetNalusForType(hevc.NALU_SEI_PREFIX),
	)
	if err != nil {
		return nil, err
	}
	cfg.NALULenSize = naluLenSize
	return cfg, nil
}

// DecodeAACAudioConfigBytes parses raw MPEG-4 AudioSpecificConfig bytes.
// Returns (nil, nil) when raw is shorter than 2 bytes.
func DecodeAACAudioConfigBytes(raw []byte) (*AudioConfig, error) {
	if len(raw) < 2 {
		return nil, nil
	}
	asc, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(raw))
	if err != nil || asc == nil {
		return nil, &FormatError{Reason: "解析 AudioSpecificConfig 失败", Err: err}
	}
	return NewAACAudioConfig(asc)
}

// NewAACAudioConfig wraps an mp4ff AudioSpecificConfig into a validated AudioConfig.
func NewAACAudioConfig(asc *aac.AudioSpecificConfig) (*AudioConfig, error) {
	if asc == nil {
		return nil, &FormatError{Reason: "AAC AudioSpecificConfig 为空"}
	}
	channels := asc.NrChannels()
	if asc.SamplingFrequency <= 0 || channels <= 0 {
		return nil, &FormatError{Reason: "AAC 采样率或声道数无效"}
	}
	samplesPerFrame := uint32(asc.CoreSamplesPerFrame())
	if samplesPerFrame == 0 {
		samplesPerFrame = 1024
	}
	var canonBuf bytes.Buffer
	if err := asc.Encode(&canonBuf); err != nil {
		return nil, &FormatError{Reason: "规范化 AudioSpecificConfig 失败", Err: err}
	}
	return &AudioConfig{
		ASC:             asc,
		SampleRate:      asc.SamplingFrequency,
		Channels:        channels,
		SamplesPerFrame: samplesPerFrame,
		Canonical:       canonBuf.Bytes(),
	}, nil
}

// AudioConfigFromMPEG4Audio converts mediacommon's mpeg4audio.AudioSpecificConfig
// (extracted from MPEG-TS ADTS headers) into an mp4ff-backed AudioConfig.
func AudioConfigFromMPEG4Audio(cfg mpeg4audio.AudioSpecificConfig) (*AudioConfig, error) {
	raw, err := cfg.Marshal()
	if err != nil {
		return nil, &FormatError{Reason: "编码 MPEG-TS AAC AudioSpecificConfig 失败", Err: err}
	}
	out, err := DecodeAACAudioConfigBytes(raw)
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, &FormatError{Reason: "MPEG-TS AAC AudioSpecificConfig 为空"}
	}
	return out, nil
}

// FilterNonEmptyNALUs clones and returns all non-empty NALUs from in.
func FilterNonEmptyNALUs(in [][]byte) [][]byte {
	var out [][]byte
	for _, nalu := range in {
		if len(nalu) > 0 {
			cp := make([]byte, len(nalu))
			copy(cp, nalu)
			out = append(out, cp)
		}
	}
	return out
}

// BuildCanonicalVideoPS encodes a canonical parameter-set byte slice used to
// compare video configs independently of wire NALU length prefix sizes.
func BuildCanonicalVideoPS(codec VideoCodec, vps, sps, pps [][]byte) []byte {
	var buf bytes.Buffer
	buf.WriteString(string(codec))
	for _, group := range [][][]byte{vps, sps, pps} {
		var count [4]byte
		binary.BigEndian.PutUint32(count[:], uint32(len(group)))
		buf.Write(count[:])
		for _, nalu := range group {
			var sz [4]byte
			binary.BigEndian.PutUint32(sz[:], uint32(len(nalu)))
			buf.Write(sz[:])
			buf.Write(nalu)
		}
	}
	return buf.Bytes()
}

// ConfigFingerprint returns a deterministic SHA-256 hex digest over the active
// video and audio codec parameter sets (containing zero URLs or secrets).
func ConfigFingerprint(v *VideoConfig, a *AudioConfig) string {
	h := sha256.New()
	if v != nil {
		_, _ = h.Write([]byte("V:"))
		_, _ = h.Write(v.Canonical)
	}
	if a != nil {
		_, _ = h.Write([]byte("|A:"))
		_, _ = h.Write(a.Canonical)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// PackLengthPrefixedNALUs serializes raw NALU slices into canonical 4-byte
// big-endian length-prefixed ISO BMFF avc1/hvc1 sample format.
func PackLengthPrefixedNALUs(nalus [][]byte) []byte {
	total := 0
	for _, nalu := range nalus {
		if len(nalu) > 0 {
			total += 4 + len(nalu)
		}
	}
	if total == 0 {
		return nil
	}
	out := make([]byte, total)
	off := 0
	for _, nalu := range nalus {
		if len(nalu) == 0 {
			continue
		}
		binary.BigEndian.PutUint32(out[off:off+4], uint32(len(nalu)))
		copy(out[off+4:off+4+len(nalu)], nalu)
		off += 4 + len(nalu)
	}
	return out
}

// NormalizeLengthPrefixedNALUs converts 1-, 2-, or 4-byte length-prefixed NALUs
// into canonical 4-byte big-endian length-prefixed NALUs required by avc1/hvc1.
func NormalizeLengthPrefixedNALUs(payload []byte, naluLenSize int) ([]byte, error) {
	if naluLenSize != 1 && naluLenSize != 2 && naluLenSize != 4 {
		return nil, &FormatError{Reason: fmt.Sprintf("不支持的 NALU 长度字节数 %d", naluLenSize)}
	}
	if len(payload) == 0 {
		return nil, &FormatError{Reason: "视频编码帧为空"}
	}

	if naluLenSize == 4 {
		hasNonEmpty := false
		hasEmpty := false
		for off := 0; off < len(payload); {
			if len(payload)-off < 4 {
				return nil, &FormatError{Reason: "NALU 长度前缀截断"}
			}
			naluLen := binary.BigEndian.Uint32(payload[off : off+4])
			off += 4
			if naluLen == 0 {
				hasEmpty = true
				continue
			}
			if uint64(naluLen) > uint64(len(payload)-off) {
				return nil, &FormatError{Reason: "NALU 载荷长度越界"}
			}
			hasNonEmpty = true
			off += int(naluLen)
		}
		if !hasNonEmpty {
			return nil, &FormatError{Reason: "视频帧不含有效非空 NALU"}
		}
		if !hasEmpty {
			return payload, nil
		}
	}

	outCap := len(payload)
	if naluLenSize < 4 {
		outCap += 32
	}
	out := make([]byte, 0, outCap)
	for off := 0; off < len(payload); {
		if len(payload)-off < naluLenSize {
			return nil, &FormatError{Reason: "NALU 长度前缀截断"}
		}
		var naluLen uint32
		switch naluLenSize {
		case 1:
			naluLen = uint32(payload[off])
		case 2:
			naluLen = uint32(binary.BigEndian.Uint16(payload[off : off+2]))
		case 4:
			naluLen = binary.BigEndian.Uint32(payload[off : off+4])
		}
		off += naluLenSize
		if naluLen == 0 {
			continue
		}
		if uint64(naluLen) > uint64(len(payload)-off) {
			return nil, &FormatError{Reason: "NALU 载荷长度越界"}
		}
		var prefix [4]byte
		binary.BigEndian.PutUint32(prefix[:], naluLen)
		out = append(out, prefix[:]...)
		out = append(out, payload[off:off+int(naluLen)]...)
		off += int(naluLen)
	}
	if len(out) == 0 {
		return nil, &FormatError{Reason: "视频帧不含有效非空 NALU"}
	}
	return out, nil
}
