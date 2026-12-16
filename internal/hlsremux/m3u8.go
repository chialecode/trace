package hlsremux

import (
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
)

// ByteRange describes an RFC 8216 #EXT-X-BYTERANGE or #EXT-X-MAP BYTERANGE slice.
type ByteRange struct {
	Length    int64
	Offset    int64
	HasOffset bool
}

// EndExclusive returns Offset + Length.
func (r ByteRange) EndExclusive() int64 {
	return r.Offset + r.Length
}

// MediaRendition represents one #EXT-X-MEDIA entry in a multivariant playlist.
type MediaRendition struct {
	Type       string // "AUDIO", "VIDEO", "SUBTITLES", "CLOSED-CAPTIONS"
	GroupID    string
	Name       string
	Language   string
	Channels   string
	URI        string
	Default    bool
	Autoselect bool
}

// Variant represents one #EXT-X-STREAM-INF entry in a multivariant playlist.
type Variant struct {
	URI              string
	Bandwidth        int64
	AverageBandwidth int64
	Width            int
	Height           int
	FrameRate        float64
	Codecs           string
	AudioGroup       string
	VideoGroup       string
}

// Segment represents one media segment entry in an HLS media playlist.
type Segment struct {
	URI              string
	Seq              int64
	Discontinuity    bool
	DiscontinuitySeq int64
	MapURI           string
	MapByteRange     *ByteRange
	ByteRange        *ByteRange
	Duration         float64
	ZeroDuration     bool
}

// Playlist holds the parsed structure of either an HLS multivariant (master)
// playlist or a media playlist. Callers enforce mode-specific policies (for
// example, live fMP4 recording requires EXT-X-MAP while VOD also accepts TS).
type Playlist struct {
	Version                    int
	PlaylistType               string // e.g. "VOD", "EVENT"
	TargetDuration             float64
	MediaSequence              int64
	HasMediaSequence           bool
	DiscontinuitySequence      int64
	HasDiscontinuity           bool
	MapURI                     string
	MapByteRange               *ByteRange
	Segments                   []Segment
	Variants                   []Variant
	MediaRenditions            []MediaRendition
	EndList                    bool
	Valid                      bool
	InvalidReason              string
	Encrypted                  bool
	KeyMethod                  string
	HasByteRange               bool
	HasMapByteRange            bool
	HasZeroDurationExtinf      bool
	HasPositiveDurationSegment bool
}

// IsMaster reports whether the playlist is a multivariant (master) playlist.
func (p Playlist) IsMaster() bool {
	return len(p.Variants) > 0
}

// HasInitMap reports whether any segment or playlist header references #EXT-X-MAP.
func (p Playlist) HasInitMap() bool {
	if p.MapURI != "" {
		return true
	}
	for _, seg := range p.Segments {
		if seg.MapURI != "" {
			return true
		}
	}
	return false
}

// TotalDurationSec returns the sum of positive #EXTINF durations across all segments.
func (p Playlist) TotalDurationSec() float64 {
	var total float64
	for _, seg := range p.Segments {
		if seg.Duration > 0 && !math.IsNaN(seg.Duration) && !math.IsInf(seg.Duration, 0) {
			total += seg.Duration
		}
	}
	return total
}

// BestVariant returns the highest-bandwidth variant with a non-empty URI.
func (p Playlist) BestVariant() (Variant, bool) {
	ranked := p.RankedVariants()
	if len(ranked) == 0 {
		return Variant{}, false
	}
	return ranked[0], true
}

// RankedVariants returns all variants with non-empty URIs ordered from best to
// lowest quality (supported codec preference when declared, then highest
// bandwidth, then highest pixel area).
func (p Playlist) RankedVariants() []Variant {
	var out []Variant
	for _, v := range p.Variants {
		if strings.TrimSpace(v.URI) != "" {
			out = append(out, v)
		}
	}
	if len(out) <= 1 {
		return out
	}
	sort.SliceStable(out, func(i, j int) bool {
		ri := variantCodecRank(out[i].Codecs)
		rj := variantCodecRank(out[j].Codecs)
		if ri != rj {
			return ri > rj
		}
		if out[i].Bandwidth != out[j].Bandwidth {
			return out[i].Bandwidth > out[j].Bandwidth
		}
		ai := int64(out[i].Width) * int64(out[i].Height)
		aj := int64(out[j].Width) * int64(out[j].Height)
		return ai > aj
	})
	return out
}

func variantCodecRank(codecs string) int {
	lower := strings.ToLower(strings.TrimSpace(codecs))
	if lower == "" {
		return 1
	}
	hasSupported := strings.Contains(lower, "avc1") ||
		strings.Contains(lower, "hvc1") ||
		strings.Contains(lower, "hev1")
	hasUnsupportedOnly := !hasSupported && (strings.Contains(lower, "av01") ||
		strings.Contains(lower, "vp09") ||
		strings.Contains(lower, "vp9") ||
		strings.Contains(lower, "dvh1") ||
		strings.Contains(lower, "dvhe"))
	if hasUnsupportedOnly {
		return 0
	}
	return 1
}

// AudioRenditionFor resolves the best external AUDIO #EXT-X-MEDIA rendition
// referenced by v.AudioGroup. Returns false if the variant has no audio group
// or if the matched rendition has no separate URI (muxed into the video stream).
func (p Playlist) AudioRenditionFor(v Variant) (MediaRendition, bool) {
	group := strings.TrimSpace(v.AudioGroup)
	if group == "" {
		return MediaRendition{}, false
	}
	bestIdx := -1
	bestScore := -1
	for i, r := range p.MediaRenditions {
		if !strings.EqualFold(r.Type, "AUDIO") || r.GroupID != group {
			continue
		}
		if strings.TrimSpace(r.URI) == "" {
			continue
		}
		score := 0
		if r.Default {
			score += 4
		}
		if r.Autoselect {
			score += 2
		}
		if score > bestScore {
			bestScore = score
			bestIdx = i
		}
	}
	if bestIdx < 0 {
		return MediaRendition{}, false
	}
	return p.MediaRenditions[bestIdx], true
}

// ParseM3U8Attributes splits a comma-separated HLS attribute list while
// respecting quoted string values.
func ParseM3U8Attributes(raw string) [][2]string {
	var attrs [][2]string
	for i := 0; i < len(raw); {
		for i < len(raw) && (raw[i] == ',' || raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		if i >= len(raw) {
			break
		}
		eq := strings.IndexByte(raw[i:], '=')
		if eq < 0 {
			break
		}
		key := strings.TrimSpace(raw[i : i+eq])
		i += eq + 1
		for i < len(raw) && (raw[i] == ' ' || raw[i] == '\t') {
			i++
		}
		var val string
		if i < len(raw) && (raw[i] == '"' || raw[i] == '\'') {
			quote := raw[i]
			i++
			start := i
			for i < len(raw) && raw[i] != quote {
				i++
			}
			val = raw[start:i]
			if i < len(raw) && raw[i] == quote {
				i++
			}
			for i < len(raw) && raw[i] != ',' {
				i++
			}
		} else {
			start := i
			for i < len(raw) && raw[i] != ',' {
				i++
			}
			val = strings.TrimSpace(raw[start:i])
		}
		if key != "" {
			attrs = append(attrs, [2]string{key, val})
		}
	}
	return attrs
}

// ParseByteRange parses an RFC 8216 byte range specification ("n[@o]").
// When "@o" is omitted, hasPrev must be true and prevEnd supplies the starting offset.
func ParseByteRange(raw string, prevEnd int64, hasPrev bool) (ByteRange, error) {
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	if raw == "" {
		return ByteRange{}, fmt.Errorf("empty byte range")
	}
	lenStr, offStr, hasAt := strings.Cut(raw, "@")
	length, err := strconv.ParseInt(strings.TrimSpace(lenStr), 10, 64)
	if err != nil || length <= 0 {
		return ByteRange{}, fmt.Errorf("invalid byte range length %q", raw)
	}
	if hasAt {
		offset, err := strconv.ParseInt(strings.TrimSpace(offStr), 10, 64)
		if err != nil || offset < 0 {
			return ByteRange{}, fmt.Errorf("invalid byte range offset %q", raw)
		}
		if offset > math.MaxInt64-length {
			return ByteRange{}, fmt.Errorf("byte range overflow %q", raw)
		}
		return ByteRange{Length: length, Offset: offset, HasOffset: true}, nil
	}
	if !hasPrev || prevEnd < 0 {
		return ByteRange{}, fmt.Errorf("byte range missing offset without prior sub-range %q", raw)
	}
	if prevEnd > math.MaxInt64-length {
		return ByteRange{}, fmt.Errorf("byte range overflow %q", raw)
	}
	return ByteRange{Length: length, Offset: prevEnd, HasOffset: false}, nil
}

func parseResolutionAttr(raw string) (int, int) {
	raw = strings.ToLower(strings.TrimSpace(raw))
	wStr, hStr, ok := strings.Cut(raw, "x")
	if !ok {
		return 0, 0
	}
	w, errW := strconv.Atoi(strings.TrimSpace(wStr))
	h, errH := strconv.Atoi(strings.TrimSpace(hStr))
	if errW != nil || errH != nil || w <= 0 || h <= 0 {
		return 0, 0
	}
	return w, h
}

// ParseM3U8 parses an HLS master or media playlist and resolves relative URIs
// against baseURL.
func ParseM3U8(content string, baseURL string) Playlist {
	content = strings.TrimPrefix(content, "\uFEFF")
	baseParsed, _ := url.Parse(strings.TrimSpace(baseURL))
	resolveRef := func(ref string) string {
		ref = strings.Trim(strings.TrimSpace(ref), `"'`)
		if ref == "" {
			return ""
		}
		if baseParsed != nil {
			if u, err := baseParsed.Parse(ref); err == nil {
				return u.String()
			}
		}
		return ref
	}

	out := Playlist{
		TargetDuration: 1.0,
		MediaSequence:  0,
		Valid:          strings.HasPrefix(strings.TrimSpace(content), "#EXTM3U"),
	}
	if !out.Valid {
		out.InvalidReason = "缺少 #EXTM3U 头"
	}
	invalidate := func(reason string) {
		if out.Valid {
			out.Valid, out.InvalidReason = false, reason
		}
	}

	var curSeq int64
	var curDiscSeq int64
	var duration float64
	extinfZero := false
	nextDisc := false
	var pendingVariant *Variant
	var pendingByteRangeRaw string
	hasPendingByteRange := false
	lastByteRangeEndByURI := make(map[string]int64)

	lines := strings.Split(content, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(strings.TrimPrefix(line, "\uFEFF"))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-VERSION:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-VERSION:"))
			if v, err := strconv.Atoi(val); err == nil && v > 0 {
				out.Version = v
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-PLAYLIST-TYPE:") {
			out.PlaylistType = strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-PLAYLIST-TYPE:")))
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-TARGETDURATION:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"))
			if td, err := strconv.ParseFloat(val, 64); err == nil && td > 0 && !math.IsNaN(td) && !math.IsInf(td, 0) {
				out.TargetDuration = td
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
			if seq, err := strconv.ParseInt(val, 10, 64); err == nil && seq >= 0 {
				out.MediaSequence = seq
				out.HasMediaSequence = true
				curSeq = seq
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"))
			if seq, err := strconv.ParseInt(val, 10, 64); err == nil && seq >= 0 {
				out.DiscontinuitySequence = seq
				curDiscSeq = seq
			}
			continue
		}
		if line == "#EXT-X-DISCONTINUITY" {
			out.HasDiscontinuity = true
			nextDisc = true
			curDiscSeq++
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-KEY:") {
			method := ""
			for _, kv := range ParseM3U8Attributes(strings.TrimPrefix(line, "#EXT-X-KEY:")) {
				if strings.EqualFold(kv[0], "METHOD") {
					method = strings.TrimSpace(kv[1])
				}
			}
			// Sticky encryption flag: once any key specifies a non-NONE method,
			// a later METHOD=NONE does not clear the playlist's encrypted state.
			if !strings.EqualFold(method, "NONE") {
				out.Encrypted = true
				if out.KeyMethod == "" {
					if method == "" {
						out.KeyMethod = "UNKNOWN"
					} else {
						out.KeyMethod = strings.ToUpper(method)
					}
				}
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-BYTERANGE:") {
			out.HasByteRange = true
			pendingByteRangeRaw = strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"))
			hasPendingByteRange = true
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			var rend MediaRendition
			for _, kv := range ParseM3U8Attributes(strings.TrimPrefix(line, "#EXT-X-MEDIA:")) {
				switch strings.ToUpper(kv[0]) {
				case "TYPE":
					rend.Type = strings.ToUpper(strings.TrimSpace(kv[1]))
				case "GROUP-ID":
					rend.GroupID = strings.TrimSpace(kv[1])
				case "NAME":
					rend.Name = strings.TrimSpace(kv[1])
				case "LANGUAGE":
					rend.Language = strings.TrimSpace(kv[1])
				case "CHANNELS":
					rend.Channels = strings.TrimSpace(kv[1])
				case "URI":
					rend.URI = resolveRef(kv[1])
				case "DEFAULT":
					rend.Default = strings.EqualFold(strings.TrimSpace(kv[1]), "YES")
				case "AUTOSELECT":
					rend.Autoselect = strings.EqualFold(strings.TrimSpace(kv[1]), "YES")
				}
			}
			if rend.Type != "" {
				out.MediaRenditions = append(out.MediaRenditions, rend)
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			v := &Variant{}
			for _, kv := range ParseM3U8Attributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:")) {
				switch strings.ToUpper(kv[0]) {
				case "BANDWIDTH":
					if bw, err := strconv.ParseInt(strings.TrimSpace(kv[1]), 10, 64); err == nil && bw > 0 {
						v.Bandwidth = bw
					}
				case "AVERAGE-BANDWIDTH":
					if bw, err := strconv.ParseInt(strings.TrimSpace(kv[1]), 10, 64); err == nil && bw > 0 {
						v.AverageBandwidth = bw
					}
				case "RESOLUTION":
					v.Width, v.Height = parseResolutionAttr(kv[1])
				case "FRAME-RATE":
					if fr, err := strconv.ParseFloat(strings.TrimSpace(kv[1]), 64); err == nil && fr > 0 && !math.IsNaN(fr) && !math.IsInf(fr, 0) {
						v.FrameRate = fr
					}
				case "CODECS":
					v.Codecs = strings.TrimSpace(kv[1])
				case "AUDIO":
					v.AudioGroup = strings.TrimSpace(kv[1])
				case "VIDEO":
					v.VideoGroup = strings.TrimSpace(kv[1])
				}
			}
			pendingVariant = v
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			value := strings.SplitN(strings.TrimPrefix(line, "#EXTINF:"), ",", 2)[0]
			d, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil || d < 0 || math.IsNaN(d) || math.IsInf(d, 0) {
				invalidate("分片时长无效")
				duration = 0
				extinfZero = false
			} else {
				duration = d
				extinfZero = d == 0
				if extinfZero {
					out.HasZeroDurationExtinf = true
				}
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			var mapURI string
			var mapBR *ByteRange
			for _, kv := range ParseM3U8Attributes(strings.TrimPrefix(line, "#EXT-X-MAP:")) {
				switch strings.ToUpper(kv[0]) {
				case "URI":
					mapURI = resolveRef(kv[1])
				case "BYTERANGE":
					rawBR := strings.TrimSpace(kv[1])
					if rawBR != "" {
						out.HasMapByteRange = true
						// RFC 8216 §4.3.2.5: if @o is omitted on EXT-X-MAP, offset is 0.
						br, err := ParseByteRange(rawBR, 0, true)
						if err != nil {
							invalidate("初始化分片字节范围无效")
						} else {
							mapBR = &br
						}
					}
				}
			}
			if mapURI != "" {
				out.MapURI = mapURI
				out.MapByteRange = mapBR
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-ENDLIST") {
			out.EndList = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if pendingVariant != nil {
			pendingVariant.URI = resolveRef(line)
			out.Variants = append(out.Variants, *pendingVariant)
			pendingVariant = nil
			continue
		}

		segURI := resolveRef(line)
		var segBR *ByteRange
		if hasPendingByteRange {
			prevEnd, hasPrev := lastByteRangeEndByURI[segURI]
			br, err := ParseByteRange(pendingByteRangeRaw, prevEnd, hasPrev)
			if err != nil {
				invalidate("分片字节范围无效")
			} else {
				lastByteRangeEndByURI[segURI] = br.EndExclusive()
				segBR = &br
			}
			pendingByteRangeRaw = ""
			hasPendingByteRange = false
		}

		var mapBRCopy *ByteRange
		if out.MapByteRange != nil {
			cp := *out.MapByteRange
			mapBRCopy = &cp
		}

		out.Segments = append(out.Segments, Segment{
			URI:              segURI,
			Seq:              curSeq,
			Discontinuity:    nextDisc,
			DiscontinuitySeq: curDiscSeq,
			MapURI:           out.MapURI,
			MapByteRange:     mapBRCopy,
			ByteRange:        segBR,
			Duration:         duration,
			ZeroDuration:     extinfZero,
		})
		if !extinfZero && duration > 0 {
			out.HasPositiveDurationSegment = true
		}
		curSeq++
		nextDisc = false
		duration = 0
		extinfZero = false
	}
	if out.HasZeroDurationExtinf && !out.HasPositiveDurationSegment {
		invalidate("分片时长无效")
	}
	return out
}
