package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"math/bits"
	"os"
	"path/filepath"

	"github.com/Eyevinn/mp4ff/mp4"
)

// MuxTrackSummary describes the tracks and structural invariants inside a muxed MP4 file.
type MuxTrackSummary struct {
	TrackCount         int      `json:"trackCount"`
	Handlers           []string `json:"handlers"`
	Codecs             []string `json:"codecs"`
	Width              int      `json:"width,omitempty"`
	Height             int      `json:"height,omitempty"`
	FPS                int      `json:"fps,omitempty"`
	Bitrate            int64    `json:"bitrate,omitempty"`
	FileBytes          int64    `json:"fileBytes"`
	SHA256             string   `json:"sha256,omitempty"`
	MoovBeforeMdat     bool     `json:"moovBeforeMdat"`
	HasElst            bool     `json:"hasElst"`
	HasMediaElst       bool     `json:"-"`
	Interleaved        bool     `json:"interleaved"`
	DurationSec        float64  `json:"durationSec"`
	RawDurationSec     float64  `json:"-"`
	VideoDurSec        float64  `json:"videoDurSec,omitempty"`
	AudioDurSec        float64  `json:"audioDurSec,omitempty"`
	MaxTrackDiffSec    float64  `json:"maxTrackDiffSec"`
	SourceVideoDurSec  float64  `json:"-"`
	SourceAudioDurSec  float64  `json:"-"`
	keptAudioTail      bool
	ShortAudioVerified bool `json:"-"`
}

// MuxDASHFiles remuxes a Bilibili DASH video .m4s file and an optional audio .m4s file
// into a standard progressive (moov-before-mdat) MP4 file at outPath using pure-Go mp4ff.
func MuxDASHFiles(videoPath, audioPath, outPath string) (MuxTrackSummary, error) {
	return MuxDASHFilesContext(context.Background(), videoPath, audioPath, outPath)
}

// DefragmentFMP4Bytes converts a fragmented MP4 byte slice into a progressive MP4 file at outPath.
// Returns an error if defragmentation fails (never silently writes fragmented bytes).
func DefragmentFMP4Bytes(raw []byte, outPath string) (MuxTrackSummary, error) {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
		return MuxTrackSummary{}, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(outPath), ".trace-defrag-*.part")
	if err != nil {
		return MuxTrackSummary{}, err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return MuxTrackSummary{}, err
	}
	return writeProgressiveDisk(context.Background(), tmp, tmpPath, outPath, nil)
}

// ensureTrackElst adds a single-entry edit list when trak does not already carry one.
// It uses elst version 1 (64-bit) whenever SegmentDuration or MediaTime exceeds 32-bit bounds
// and never overwrites an existing edit list (e.g. B-frame CTS delay or empty edit).
func ensureTrackElst(moov *mp4.MoovBox, trak *mp4.TrakBox, mediaDur uint64, mediaTime int64) bool {
	if trak == nil {
		return false
	}
	if trak.Edts != nil && len(trak.Edts.Elst) > 0 {
		return false
	}
	movieTS := uint32(1000)
	if moov != nil && moov.Mvhd != nil && moov.Mvhd.Timescale > 0 {
		movieTS = moov.Mvhd.Timescale
	}
	trackTS := movieTS
	if trak.Mdia != nil && trak.Mdia.Mdhd != nil && trak.Mdia.Mdhd.Timescale > 0 {
		trackTS = trak.Mdia.Mdhd.Timescale
	}
	segDur := mediaDur
	if trackTS > 0 && movieTS > 0 && trackTS != movieTS {
		hi, lo := bits.Mul64(mediaDur, uint64(movieTS))
		if hi < uint64(trackTS) {
			segDur, _ = bits.Div64(hi, lo, uint64(trackTS))
		} else {
			segDur = math.MaxUint64
		}
	}
	var version byte
	if segDur > math.MaxUint32 || mediaTime > math.MaxInt32 || mediaTime < math.MinInt32 {
		version = 1
	}
	elst := &mp4.ElstBox{
		Version: version,
		Entries: []mp4.ElstEntry{
			{
				SegmentDuration:   segDur,
				MediaTime:         mediaTime,
				MediaRateInteger:  1,
				MediaRateFraction: 0,
			},
		},
	}
	edts := &mp4.EdtsBox{Elst: []*mp4.ElstBox{elst}}
	edts.AddChild(elst)
	// Insert EdtsBox into trak (preserving Tkhd first).
	trak.Edts = edts
	var newChildren []mp4.Box
	inserted := false
	for _, ch := range trak.Children {
		newChildren = append(newChildren, ch)
		if ch.Type() == "tkhd" && !inserted {
			newChildren = append(newChildren, edts)
			inserted = true
		}
	}
	if !inserted {
		newChildren = append([]mp4.Box{edts}, newChildren...)
	}
	trak.Children = newChildren
	return true
}

// rescaleTrackElst rescales any positive SegmentDuration entries on trak's
// existing edit lists when moving trak from oldMovieTS to newMovieTS so
// presentation durations stay accurate when video and audio .m4s init segments
// use different mvhd timescales. Zero SegmentDuration ("play to end") is kept.
func rescaleTrackElst(trak *mp4.TrakBox, oldMovieTS, newMovieTS uint32) {
	if trak == nil || trak.Edts == nil || oldMovieTS == 0 || newMovieTS == 0 || oldMovieTS == newMovieTS {
		return
	}
	half := uint64(oldMovieTS) / 2
	for _, elst := range trak.Edts.Elst {
		if elst == nil {
			continue
		}
		for i := range elst.Entries {
			seg := elst.Entries[i].SegmentDuration
			if seg == 0 {
				continue
			}
			hi, lo := bits.Mul64(seg, uint64(newMovieTS))
			lo, carry := bits.Add64(lo, half, 0)
			hi, carryOut := bits.Add64(hi, 0, carry)
			var scaled uint64
			if carryOut == 0 && hi < uint64(oldMovieTS) {
				scaled, _ = bits.Div64(hi, lo, uint64(oldMovieTS))
			} else {
				scaled = math.MaxUint64
			}
			if scaled == 0 {
				scaled = 1
			}
			elst.Entries[i].SegmentDuration = scaled
			if scaled > math.MaxUint32 {
				elst.Version = 1
			}
		}
	}
}

func setSingleTrackID(f *mp4.File, trackID uint32) {
	if f.Init != nil && f.Init.Moov != nil {
		for _, trak := range f.Init.Moov.Traks {
			if trak.Tkhd != nil {
				trak.Tkhd.TrackID = trackID
			}
		}
		if f.Init.Moov.Mvex != nil {
			for _, trex := range f.Init.Moov.Mvex.Trexs {
				trex.TrackID = trackID
			}
		}
	}
	for _, seg := range f.Segments {
		for _, frag := range seg.Fragments {
			if frag.Moof != nil {
				for _, traf := range frag.Moof.Trafs {
					if traf.Tfhd != nil {
						traf.Tfhd.TrackID = trackID
					}
				}
			}
		}
	}
}

// InspectMP4File parses an MP4 file on disk and returns its track count, handlers, codecs, dimensions, and box layout invariants.
func InspectMP4File(path string) (MuxTrackSummary, error) {
	return InspectMP4FileContext(context.Background(), path)
}

func InspectMP4FileContext(ctx context.Context, path string) (MuxTrackSummary, error) {
	return inspectMP4File(ctx, path, true)
}

// InspectMP4StructureContext validates MP4 box layout, track metadata, file
// length, and duration lazily (DecModeLazyMdat) without reading mdat sample
// bytes or computing SHA-256. Callers that already hashed the output stream
// while writing populate summary.SHA256 directly.
func InspectMP4StructureContext(ctx context.Context, path string) (MuxTrackSummary, error) {
	return inspectMP4File(ctx, path, false)
}

func inspectMP4File(ctx context.Context, path string, computeSHA256 bool) (MuxTrackSummary, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	f, err := os.Open(path)
	if err != nil {
		return MuxTrackSummary{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return MuxTrackSummary{}, err
	}
	var shaHex string
	if computeSHA256 {
		hash := sha256.New()
		if _, err := io.CopyBuffer(hash, contextIO{File: f, ctx: ctx}, make([]byte, 1<<20)); err != nil {
			return MuxTrackSummary{}, err
		}
		shaHex = hex.EncodeToString(hash.Sum(nil))
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return MuxTrackSummary{}, err
		}
	}
	parsed, err := mp4.DecodeFile(contextIO{File: f, ctx: ctx}, mp4.WithDecodeMode(mp4.DecModeLazyMdat), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil {
		return MuxTrackSummary{}, wrapMP4ValidationErr(ctx, "解析 MP4 容器失败", err)
	}
	if parsed == nil {
		return MuxTrackSummary{}, &MP4ValidationError{Reason: "解析 MP4 容器结果为空"}
	}
	var declared uint64
	for _, box := range parsed.Children {
		declared += box.Size()
	}
	if declared != uint64(info.Size()) {
		return MuxTrackSummary{}, &MP4ValidationError{
			Reason: fmt.Sprintf("MP4 顶层 box 总长 %d 与文件字节数 %d 不一致", declared, info.Size()),
		}
	}
	moov := parsed.Moov
	if moov == nil && parsed.Init != nil {
		moov = parsed.Init.Moov
	}
	if moov == nil {
		return MuxTrackSummary{}, &MP4ValidationError{Reason: "MP4 缺少 moov 结构"}
	}

	moovIdx := -1
	mdatIdx := -1
	hasMoof := false
	for idx, ch := range parsed.Children {
		switch ch.Type() {
		case "moov":
			if moovIdx == -1 {
				moovIdx = idx
			}
		case "mdat":
			if mdatIdx == -1 {
				mdatIdx = idx
			}
		case "moof":
			hasMoof = true
		}
	}

	summary := MuxTrackSummary{
		TrackCount:     len(moov.Traks),
		FileBytes:      info.Size(),
		SHA256:         shaHex,
		MoovBeforeMdat: moovIdx >= 0 && mdatIdx > moovIdx && !hasMoof && !parsed.IsFragmented(),
		HasElst:        len(moov.Traks) > 0,
	}

	var mvhdScale float64
	var mvhdDur float64
	if moov.Mvhd != nil && moov.Mvhd.Timescale > 0 {
		mvhdScale = float64(moov.Mvhd.Timescale)
		mvhdDur = float64(moov.Mvhd.Duration) / mvhdScale
	}
	rawMaxDur := mvhdDur
	var maxMediaDur float64
	var maxFallbackTrackDur float64
	usedMediaElst := false

	var trackDurs []float64
	var fallbackTrackDurs []float64
	var trackFirstOffsets []uint64
	var trackMultiChunks int

	for _, trak := range moov.Traks {
		if trak.Edts == nil || len(trak.Edts.Elst) == 0 {
			summary.HasElst = false
		}
		handler := ""
		if trak.Mdia != nil && trak.Mdia.Hdlr != nil {
			handler = trak.Mdia.Hdlr.HandlerType
			summary.Handlers = append(summary.Handlers, handler)
		}
		effD, rawD, usedElst := trackPresentationDurationSec(trak, mvhdScale)
		if rawD > rawMaxDur {
			rawMaxDur = rawD
		}
		if handler == "vide" || handler == "soun" {
			if effD > 0 {
				trackDurs = append(trackDurs, effD)
				if handler == "vide" && effD > summary.VideoDurSec {
					summary.VideoDurSec = effD
				}
				if handler == "soun" && effD > summary.AudioDurSec {
					summary.AudioDurSec = effD
				}
				if effD > maxMediaDur {
					maxMediaDur = effD
				}
			}
			if usedElst {
				usedMediaElst = true
			}
		} else if rawD > 0 {
			fallbackTrackDurs = append(fallbackTrackDurs, rawD)
			if rawD > maxFallbackTrackDur {
				maxFallbackTrackDur = rawD
			}
		}
		if trak.Tkhd != nil {
			w := int(uint32(trak.Tkhd.Width) >> 16)
			h := int(uint32(trak.Tkhd.Height) >> 16)
			if w > summary.Width {
				summary.Width = w
			}
			if h > summary.Height {
				summary.Height = h
			}
		}
		if fps := probeVideoTrackFPS(trak); fps > summary.FPS {
			summary.FPS = fps
		}
		if trak.Mdia != nil && trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil {
			stbl := trak.Mdia.Minf.Stbl
			if stbl.Stsd != nil {
				for _, child := range stbl.Stsd.Children {
					summary.Codecs = append(summary.Codecs, child.Type())
				}
			}
			if stbl.Stco != nil && len(stbl.Stco.ChunkOffset) > 0 {
				trackFirstOffsets = append(trackFirstOffsets, uint64(stbl.Stco.ChunkOffset[0]))
				if len(stbl.Stco.ChunkOffset) > 1 {
					trackMultiChunks++
				}
			} else if stbl.Co64 != nil && len(stbl.Co64.ChunkOffset) > 0 {
				trackFirstOffsets = append(trackFirstOffsets, stbl.Co64.ChunkOffset[0])
				if len(stbl.Co64.ChunkOffset) > 1 {
					trackMultiChunks++
				}
			}
		}
	}

	summary.HasMediaElst = usedMediaElst
	summary.RawDurationSec = rawMaxDur
	switch {
	case usedMediaElst && maxMediaDur > 0:
		summary.DurationSec = maxMediaDur
	case maxMediaDur > 0:
		summary.DurationSec = math.Max(mvhdDur, maxMediaDur)
	case mvhdDur > 0 || maxFallbackTrackDur > 0:
		summary.DurationSec = math.Max(mvhdDur, maxFallbackTrackDur)
	}

	diffDurs := trackDurs
	if len(diffDurs) == 0 {
		diffDurs = fallbackTrackDurs
	}
	if len(diffDurs) >= 2 {
		minD, maxD := diffDurs[0], diffDurs[0]
		for _, d := range diffDurs[1:] {
			if d < minD {
				minD = d
			}
			if d > maxD {
				maxD = d
			}
		}
		summary.MaxTrackDiffSec = math.Abs(maxD - minD)
	}
	if len(moov.Traks) == 1 {
		summary.Interleaved = len(trackFirstOffsets) == 1
	} else if len(trackFirstOffsets) >= 2 {
		// In interleaved progressive MP4, each 1s fragment becomes a chunk in stco/co64.
		summary.Interleaved = trackFirstOffsets[0] != trackFirstOffsets[1] && (trackMultiChunks > 0 || summary.DurationSec <= 1.5)
	}

	if summary.FileBytes > 0 && summary.DurationSec > 0 {
		bps := float64(summary.FileBytes) * 8.0 / summary.DurationSec
		if !math.IsNaN(bps) && !math.IsInf(bps, 0) && bps >= 1 && bps <= float64(math.MaxInt64/2) {
			summary.Bitrate = int64(math.Round(bps))
		}
	}

	return summary, nil
}

// trackElstDurationSec sums positive edit-list (elst) segment durations on trak
// in movie timescale (mvhdScale). Per ISO 14496-12 §8.6.6, any entry with
// SegmentDuration == 0 ("play until end of track") or an edit list containing
// only empty edits (MediaTime < 0) returns (0, false) so callers fall back to
// mdhd duration.
func trackElstDurationSec(trak *mp4.TrakBox, mvhdScale float64) (float64, bool) {
	if trak == nil || trak.Edts == nil || len(trak.Edts.Elst) == 0 || mvhdScale <= 0 {
		return 0, false
	}
	var totalTicks uint64
	entries := 0
	hasMediaEntry := false
	for _, elst := range trak.Edts.Elst {
		if elst == nil {
			continue
		}
		for _, e := range elst.Entries {
			// SegmentDuration == 0 means "play until end of track" per ISO 14496-12 §8.6.6.
			if e.SegmentDuration == 0 {
				return 0, false
			}
			if e.MediaTime >= 0 {
				hasMediaEntry = true
			}
			totalTicks += e.SegmentDuration
			entries++
		}
	}
	if entries == 0 || totalTicks == 0 || !hasMediaEntry {
		return 0, false
	}
	return float64(totalTicks) / mvhdScale, true
}

// trackPresentationDurationSec computes a track's effective playable duration
// (honoring explicit positive elst presentation duration when available,
// otherwise raw mdhd duration), its raw mdhd duration, and whether elst was used.
func trackPresentationDurationSec(trak *mp4.TrakBox, mvhdScale float64) (effDur, rawDur float64, usedElst bool) {
	if trak != nil && trak.Mdia != nil && trak.Mdia.Mdhd != nil && trak.Mdia.Mdhd.Timescale > 0 {
		rawDur = float64(trak.Mdia.Mdhd.Duration) / float64(trak.Mdia.Mdhd.Timescale)
	}
	if elstDur, ok := trackElstDurationSec(trak, mvhdScale); ok {
		return elstDur, rawDur, true
	}
	return rawDur, rawDur, false
}

// probeVideoTrackFPS derives the average frame rate of a video track from its
// mdhd timescale and stts sample-duration table, safely returning 0 for non-video
// tracks, empty tables, zero timescales, or zero deltas.
func probeVideoTrackFPS(trak *mp4.TrakBox) int {
	if trak == nil || trak.Mdia == nil || trak.Mdia.Hdlr == nil || trak.Mdia.Hdlr.HandlerType != "vide" {
		return 0
	}
	if trak.Mdia.Mdhd == nil || trak.Mdia.Mdhd.Timescale == 0 {
		return 0
	}
	if trak.Mdia.Minf == nil || trak.Mdia.Minf.Stbl == nil || trak.Mdia.Minf.Stbl.Stts == nil {
		return 0
	}
	stts := trak.Mdia.Minf.Stbl.Stts
	n := min(len(stts.SampleCount), len(stts.SampleTimeDelta))
	if n == 0 {
		return 0
	}
	var totalSamples float64
	var totalTicks float64
	for i := 0; i < n; i++ {
		cnt := stts.SampleCount[i]
		delta := stts.SampleTimeDelta[i]
		if cnt == 0 || delta == 0 {
			continue
		}
		totalSamples += float64(cnt)
		totalTicks += float64(cnt) * float64(delta)
	}
	if totalSamples <= 0 || totalTicks <= 0 {
		return 0
	}
	fpsFloat := totalSamples * float64(trak.Mdia.Mdhd.Timescale) / totalTicks
	if math.IsNaN(fpsFloat) || math.IsInf(fpsFloat, 0) || fpsFloat < 0.5 || fpsFloat > 1000 {
		return 0
	}
	fps := int(math.Round(fpsFloat))
	if fps <= 0 || fps > 1000 {
		return 0
	}
	return fps
}
