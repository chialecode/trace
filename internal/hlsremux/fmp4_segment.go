package hlsremux

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"

	"github.com/Eyevinn/mp4ff/mp4"
)

// FMP4InitInfo holds validated track metadata extracted from an HLS #EXT-X-MAP
// initialization segment (ftyp+moov).
type FMP4InitInfo struct {
	TrackHandlers   map[uint32]string `json:"trackHandlers,omitempty"`
	TrackTimescales map[uint32]uint32 `json:"trackTimescales,omitempty"`
	HasVideo        bool              `json:"hasVideo,omitempty"`
	HasAudio        bool              `json:"hasAudio,omitempty"`
	Width           int               `json:"width,omitempty"`
	Height          int               `json:"height,omitempty"`
	Fingerprint     string            `json:"fingerprint,omitempty"`
}

// ValidateFMP4Init validates an HLS #EXT-X-MAP fMP4 initialization segment,
// rejecting CENC/DRM encryption boxes and returning its track table metadata.
func ValidateFMP4Init(raw []byte, allowAudioOnly bool) (FMP4InitInfo, error) {
	if len(raw) == 0 {
		return FMP4InitInfo{}, &FormatError{Reason: "fMP4 初始化分片为空"}
	}
	file, err := mp4.DecodeFile(bytes.NewReader(raw), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil || file == nil {
		return FMP4InitInfo{}, &FormatError{Reason: "解析 fMP4 初始化分片失败", Err: err}
	}
	if file.Size() != uint64(len(raw)) {
		return FMP4InitInfo{}, &FormatError{Reason: "fMP4 初始化分片长度与 box 声明不一致"}
	}
	if err := checkMP4FileNotEncrypted(file); err != nil {
		return FMP4InitInfo{}, err
	}
	moov := file.Moov
	if moov == nil && file.Init != nil {
		moov = file.Init.Moov
	}
	if moov == nil || moov.Mvex == nil || len(moov.Traks) == 0 {
		return FMP4InitInfo{}, &FormatError{Reason: "fMP4 初始化分片缺少有效的 moov/mvex 轨道描述"}
	}

	info := FMP4InitInfo{
		TrackHandlers:   make(map[uint32]string, len(moov.Traks)),
		TrackTimescales: make(map[uint32]uint32, len(moov.Traks)),
	}
	for _, trak := range moov.Traks {
		if trak == nil || trak.Tkhd == nil {
			continue
		}
		id := trak.Tkhd.TrackID
		handler := ""
		if trak.Mdia != nil && trak.Mdia.Hdlr != nil {
			handler = trak.Mdia.Hdlr.HandlerType
		}
		info.TrackHandlers[id] = handler
		if trak.Mdia != nil && trak.Mdia.Mdhd != nil && trak.Mdia.Mdhd.Timescale > 0 {
			info.TrackTimescales[id] = trak.Mdia.Mdhd.Timescale
		}
		switch handler {
		case "vide":
			info.HasVideo = true
			if w := int(uint32(trak.Tkhd.Width) >> 16); w > info.Width {
				info.Width = w
			}
			if h := int(uint32(trak.Tkhd.Height) >> 16); h > info.Height {
				info.Height = h
			}
		case "soun":
			info.HasAudio = true
		}
	}
	if !allowAudioOnly && !info.HasVideo {
		return FMP4InitInfo{}, &FormatError{Reason: "fMP4 初始化分片缺少视频轨"}
	}
	if allowAudioOnly && !info.HasVideo && !info.HasAudio {
		return FMP4InitInfo{}, &FormatError{Reason: "fMP4 初始化分片缺少音视频轨"}
	}
	sum := sha256.Sum256(raw)
	info.Fingerprint = hex.EncodeToString(sum[:])
	return info, nil
}

// FMP4SegmentTimeline holds the per-track serializable timeline state across
// HLS fMP4 segments, including signed per-track epoch offsets across
// #EXT-X-DISCONTINUITY boundaries (zero URLs or secrets).
type FMP4SegmentTimeline struct {
	TrackEndDTS    map[uint32]uint64 `json:"trackEndDts,omitempty"`
	TrackOffsetDTS map[uint32]int64  `json:"trackOffsetDts,omitempty"`
	NextSeq        uint32            `json:"nextSeq,omitempty"`
}

// ValidateAndNormalizeFMP4Segment validates an HLS fMP4 media segment (.m4s),
// rejects CENC/DRM boxes and truncated fragments, updates per-track decode-time
// watermarks and signed epoch offsets, and rebases tfdt cleanly across
// #EXT-X-DISCONTINUITY boundaries (and all subsequent segments in the shifted
// epoch) so downstream mp4.Defragment always sees a monotonic timeline.
func ValidateAndNormalizeFMP4Segment(
	raw []byte,
	initInfo FMP4InitInfo,
	discontinuity bool,
	timeline FMP4SegmentTimeline,
	trackDefaultDur map[uint32]uint32,
) (outBytes []byte, updated FMP4SegmentTimeline, err error) {
	if len(raw) == 0 {
		return nil, timeline, &FormatError{Reason: "fMP4 媒体分片为空"}
	}
	file, err := mp4.DecodeFile(bytes.NewReader(raw), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil || file == nil {
		return nil, timeline, &FormatError{Reason: "解析 fMP4 媒体分片失败", Err: err}
	}
	if file.Size() != uint64(len(raw)) {
		return nil, timeline, &FormatError{Reason: "fMP4 媒体分片截断或长度不一致"}
	}
	if err := checkMP4FileNotEncrypted(file); err != nil {
		return nil, timeline, err
	}

	var frags []*mp4.Fragment
	for _, seg := range file.Segments {
		if seg == nil {
			continue
		}
		for _, frag := range seg.Fragments {
			if frag == nil || frag.Moof == nil || frag.Mdat == nil || len(frag.Mdat.Data) == 0 {
				continue
			}
			frags = append(frags, frag)
		}
	}
	if len(frags) == 0 {
		return nil, timeline, &FormatError{Reason: "fMP4 媒体分片缺少有效的 moof/mdat 片段"}
	}

	updatedEnd := make(map[uint32]uint64, len(timeline.TrackEndDTS))
	for k, v := range timeline.TrackEndDTS {
		updatedEnd[k] = v
	}
	updatedOffset := make(map[uint32]int64, len(timeline.TrackOffsetDTS))
	for k, v := range timeline.TrackOffsetDTS {
		updatedOffset[k] = v
	}
	nextSeq := timeline.NextSeq

	newEpoch := discontinuity && len(updatedEnd) > 0
	// Detect implicit discontinuities (unexpected backward >1s, underflow, or
	// large forward >10s jump relative to the active epoch offset).
	if !newEpoch && len(updatedEnd) > 0 {
		for _, frag := range frags {
			for _, traf := range frag.Moof.Trafs {
				if traf == nil || traf.Tfhd == nil || traf.Tfdt == nil {
					continue
				}
				id := traf.Tfhd.TrackID
				if prevEnd, ok := updatedEnd[id]; ok && prevEnd > 0 {
					ts := initInfo.TrackTimescales[id]
					if ts == 0 {
						ts = VideoTimescale
					}
					origStart := traf.Tfdt.BaseMediaDecodeTime()
					cand, okApply := applySignedDTSOffset(origStart, updatedOffset[id])
					if !okApply || cand+uint64(ts) < prevEnd || cand > prevEnd+uint64(10*ts) {
						newEpoch = true
						break
					}
				}
			}
			if newEpoch {
				break
			}
		}
	}

	needsReencode := newEpoch
	if !needsReencode {
		for _, frag := range frags {
			for _, traf := range frag.Moof.Trafs {
				if traf != nil && traf.Tfhd != nil && traf.Tfdt != nil && updatedOffset[traf.Tfhd.TrackID] != 0 {
					needsReencode = true
					break
				}
			}
			if needsReencode {
				break
			}
		}
	}

	trackEpochReset := make(map[uint32]bool)

	for _, frag := range frags {
		oldMoofSize := frag.Moof.Size()
		if frag.Moof.Mfhd != nil {
			nextSeq++
			if needsReencode {
				frag.Moof.Mfhd.SequenceNumber = nextSeq
			}
		}
		for _, traf := range frag.Moof.Trafs {
			if traf == nil || traf.Tfhd == nil {
				return nil, timeline, &FormatError{Reason: "fMP4 片段缺少 tfhd 轨道头"}
			}
			id := traf.Tfhd.TrackID
			if len(initInfo.TrackHandlers) > 0 {
				if _, declared := initInfo.TrackHandlers[id]; !declared {
					return nil, timeline, &FormatError{Reason: fmt.Sprintf("fMP4 片段引用未声明轨道 %d", id)}
				}
			}
			defDur := uint32(0)
			if traf.Tfhd.HasDefaultSampleDuration() {
				defDur = traf.Tfhd.DefaultSampleDuration
			} else if trackDefaultDur != nil {
				defDur = trackDefaultDur[id]
			}
			var segDur uint64
			for _, trun := range traf.Truns {
				if trun == nil {
					continue
				}
				segDur += trun.Duration(defDur)
			}

			if traf.Tfdt != nil {
				origStart := traf.Tfdt.BaseMediaDecodeTime()
				if needsReencode {
					if newEpoch && !trackEpochReset[id] {
						trackEpochReset[id] = true
						updatedOffset[id] = computeSignedDTSOffset(updatedEnd[id], origStart)
					}
					shifted, okApply := applySignedDTSOffset(origStart, updatedOffset[id])
					if !okApply {
						shifted = updatedEnd[id]
						updatedOffset[id] = computeSignedDTSOffset(shifted, origStart)
					}
					if shifted > math.MaxUint32 {
						traf.Tfdt.Version = 1
					}
					traf.Tfdt.SetBaseMediaDecodeTime(shifted)
					if end := shifted + segDur; end > updatedEnd[id] {
						updatedEnd[id] = end
					}
				} else {
					if end := origStart + segDur; end > updatedEnd[id] {
						updatedEnd[id] = end
					}
				}
			} else {
				updatedEnd[id] += segDur
			}
		}

		// When rebasing widens tfdt version 0 -> 1 (+4 bytes per widened track)
		// on a decoded multi-trun fragment, mp4ff's SetTrunDataOffsets() skips
		// recalculating DataOffset because writeOrderNr == 0. Adjust every
		// moof-relative trun.DataOffset by (newMoofSize - oldMoofSize) so
		// payload offsets inside mdat stay byte-exact.
		if needsReencode {
			newMoofSize := frag.Moof.Size()
			if delta := int64(newMoofSize) - int64(oldMoofSize); delta != 0 {
				for _, traf := range frag.Moof.Trafs {
					if traf == nil || traf.Tfhd == nil || traf.Tfhd.HasBaseDataOffset() {
						continue
					}
					for _, trun := range traf.Truns {
						if trun != nil && trun.HasDataOffset() {
							trun.DataOffset += int32(delta)
						}
					}
				}
			}
		}
	}

	nextTimeline := FMP4SegmentTimeline{
		TrackEndDTS:    updatedEnd,
		TrackOffsetDTS: updatedOffset,
		NextSeq:        nextSeq,
	}
	if !needsReencode {
		return raw, nextTimeline, nil
	}
	var buf bytes.Buffer
	for _, frag := range frags {
		if err := frag.Encode(&buf); err != nil {
			return nil, timeline, &FormatError{Reason: "重编码 fMP4 媒体分片失败", Err: err}
		}
	}
	return buf.Bytes(), nextTimeline, nil
}

func applySignedDTSOffset(raw uint64, offset int64) (uint64, bool) {
	if offset >= 0 {
		u := uint64(offset)
		if math.MaxUint64-raw < u {
			return math.MaxUint64, true
		}
		return raw + u, true
	}
	neg := uint64(-(offset + 1)) + 1
	if raw < neg {
		return 0, false
	}
	return raw - neg, true
}

func computeSignedDTSOffset(target, orig uint64) int64 {
	if target >= orig {
		diff := target - orig
		if diff > math.MaxInt64 {
			return math.MaxInt64
		}
		return int64(diff)
	}
	diff := orig - target
	if diff > math.MaxInt64 {
		return math.MinInt64
	}
	return -int64(diff)
}

func checkMP4FileNotEncrypted(parsed *mp4.File) error {
	if parsed == nil {
		return nil
	}
	for _, ch := range parsed.Children {
		if ch.Type() == "pssh" {
			return &EncryptedError{BoxType: "pssh", Reason: "顶层包含 CENC pssh 加密信息"}
		}
	}
	moov := parsed.Moov
	if moov == nil && parsed.Init != nil {
		moov = parsed.Init.Moov
	}
	if moov != nil {
		for _, ch := range moov.Children {
			if ch.Type() == "pssh" {
				return &EncryptedError{BoxType: "pssh", Reason: "moov 包含 CENC pssh 加密信息"}
			}
		}
		for _, trak := range moov.Traks {
			if trak == nil {
				continue
			}
			var trackID uint32
			if trak.Tkhd != nil {
				trackID = trak.Tkhd.TrackID
			}
			if trackID > 0 && moov.IsEncrypted(trackID) {
				return &EncryptedError{BoxType: "sinf", Reason: "轨道包含加密保护描述"}
			}
			if trak.Mdia == nil || trak.Mdia.Minf == nil || trak.Mdia.Minf.Stbl == nil {
				continue
			}
			stbl := trak.Mdia.Minf.Stbl
			for _, ch := range stbl.Children {
				switch ch.Type() {
				case "senc", "saiz", "saio":
					return &EncryptedError{BoxType: ch.Type(), Reason: "轨道包含 CENC 加密元数据"}
				}
			}
			if stbl.Stsd != nil {
				for _, entry := range stbl.Stsd.Children {
					switch entry.Type() {
					case "encv", "enca", "encs", "encf", "enct", "encm":
						return &EncryptedError{BoxType: entry.Type(), Reason: "样本描述使用加密编码类型"}
					}
					if vse, ok := entry.(*mp4.VisualSampleEntryBox); ok && vse.Sinf != nil {
						return &EncryptedError{BoxType: "sinf", Reason: "视频样本项含 sinf 加密保护"}
					}
					if ase, ok := entry.(*mp4.AudioSampleEntryBox); ok && ase.Sinf != nil {
						return &EncryptedError{BoxType: "sinf", Reason: "音频样本项含 sinf 加密保护"}
					}
				}
			}
		}
	}
	for _, seg := range parsed.Segments {
		if seg == nil {
			continue
		}
		for _, frag := range seg.Fragments {
			if frag == nil || frag.Moof == nil {
				continue
			}
			for _, traf := range frag.Moof.Trafs {
				if traf == nil {
					continue
				}
				for _, ch := range traf.Children {
					switch ch.Type() {
					case "senc", "saiz", "saio":
						return &EncryptedError{BoxType: ch.Type(), Reason: "分片包含 CENC 加密元数据"}
					}
				}
			}
		}
	}
	return nil
}
