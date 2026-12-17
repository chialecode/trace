package live

import (
	"trace.invalid/trace/internal/hlsremux"
)

type m3u8Segment struct {
	uri           string
	seq           int64
	discontinuity bool
	mapURI        string
	duration      float64
	zeroDuration  bool
}

type m3u8Playlist struct {
	mapURI           string
	targetDuration   float64
	mediaSequence    int64
	hasMediaSequence bool
	hasDiscontinuity bool
	segments         []m3u8Segment
	endList          bool
	valid            bool
	invalidReason    string
	encrypted        bool
	// variants is set for a multivariant (master) playlist instead of segments.
	variants []m3u8Variant
}

type m3u8Variant struct {
	uri       string
	bandwidth int64
}

func (p m3u8Playlist) bestVariantInfo() (m3u8Variant, bool) {
	best := -1
	for i, v := range p.variants {
		if v.uri != "" && (best < 0 || v.bandwidth > p.variants[best].bandwidth) {
			best = i
		}
	}
	if best < 0 {
		return m3u8Variant{}, false
	}
	return p.variants[best], true
}

// parseM3U8Attributes delegates to the shared Layer 1 M3U8 attribute parser.
func parseM3U8Attributes(raw string) [][2]string {
	return hlsremux.ParseM3U8Attributes(raw)
}

func parseM3U8PlaylistDetails(content string, baseURL string) m3u8Playlist {
	return parseM3U8PlaylistDetailsTS(content, baseURL, false)
}

// parseM3U8PlaylistDetailsTS parses a live media playlist; allowTS accepts
// MPEG-TS segments without EXT-X-MAP (remuxed by liveTSConverter).
func parseM3U8PlaylistDetailsTS(content string, baseURL string, allowTS bool) m3u8Playlist {
	parsed := hlsremux.ParseM3U8(content, baseURL)
	out := m3u8Playlist{
		mapURI:           parsed.MapURI,
		targetDuration:   parsed.TargetDuration,
		mediaSequence:    parsed.MediaSequence,
		hasMediaSequence: parsed.HasMediaSequence,
		hasDiscontinuity: parsed.HasDiscontinuity,
		endList:          parsed.EndList,
		valid:            parsed.Valid,
		invalidReason:    parsed.InvalidReason,
		encrypted:        parsed.Encrypted,
	}
	invalidate := func(reason string) {
		if out.valid {
			out.valid, out.invalidReason = false, reason
		}
	}
	if parsed.HasByteRange {
		invalidate("不支持按字节范围切分的分片")
	}
	if parsed.HasMapByteRange {
		invalidate("不支持按字节范围切分的初始化分片")
	}
	if len(parsed.Variants) > 0 {
		out.variants = make([]m3u8Variant, len(parsed.Variants))
		for i, v := range parsed.Variants {
			out.variants[i] = m3u8Variant{
				uri:       v.URI,
				bandwidth: v.Bandwidth,
			}
		}
	}
	if len(parsed.Segments) > 0 {
		out.segments = make([]m3u8Segment, len(parsed.Segments))
		for i, s := range parsed.Segments {
			out.segments[i] = m3u8Segment{
				uri:           s.URI,
				seq:           s.Seq,
				discontinuity: s.Discontinuity,
				mapURI:        s.MapURI,
				duration:      s.Duration,
				zeroDuration:  s.ZeroDuration,
			}
			if s.MapURI == "" && !allowTS {
				invalidate("分片缺少 fMP4 初始化分片（EXT-X-MAP）")
			}
		}
	}
	return out
}
