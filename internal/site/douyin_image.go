package site

import (
	"net/url"
	"path"
	"strconv"
	"strings"
)

// IsDouyinWatermarkedImageURL reports whether a Douyin image URL carries a
// known watermark template marker that TRACE must exclude.
func IsDouyinWatermarkedImageURL(raw string) bool {
	lower := strings.ToLower(strings.TrimSpace(raw))
	return strings.Contains(lower, "tplv-dy-water") || strings.Contains(lower, "watermark")
}

// DouyinImageFormatRank ranks Douyin image container extensions so standard
// lossless/high-compatibility formats win over WebP/AVIF/.image and HEIC:
//
//	0: .jpeg, .jpg, .png
//	1: .webp, .avif, .image, or unknown
//	2: .heic, .heif
func DouyinImageFormatRank(rawURL string) int {
	p := douyinImagePathLower(rawURL)
	switch {
	case strings.HasSuffix(p, ".heic") || strings.Contains(p, ".heic~") ||
		strings.HasSuffix(p, ".heif") || strings.Contains(p, ".heif~"):
		return 2
	case strings.HasSuffix(p, ".jpeg") || strings.HasSuffix(p, ".jpg") || strings.HasSuffix(p, ".png"):
		return 0
	default:
		return 1
	}
}

type douyinImageScore struct {
	isThumbCap       bool
	isUncapped       bool
	capArea          int64
	formatRank       int  // 0: .jpeg/.jpg/.png, 1: .webp/.avif/.image/unknown, 2: .heic/.heif
	isLosslessNoop   bool // true for raw object URL without transform or explicit ~noop
	effectiveQuality int  // explicit qNN -> NN*2 (e.g. q80=160, q75=150); implicit :0:0 without qNN -> 159; else 0
	explicitZeroZero bool // tie-breaker: explicit :0:0 > implicit no-:W:H at identical cap/format/quality
}

// CompareDouyinImageURLQuality compares two Douyin image URLs. It returns +1 if
// a is strictly higher quality than b, -1 if lower, and 0 on a tie:
//
//  1. non-thumbnail cap (>= 720px or uncapped) > small thumbnail cap (< 720px)
//  2. explicit resolution ceiling: uncapped (:0:0 or no :W:H cap) > larger explicit :W:H cap > smaller explicit :W:H cap
//  3. format at equal/uncapped resolution: .jpeg/.jpg/.png > .webp/.avif/.image > .heic/.heif
//  4. template quality: raw / ~noop > explicit qNN (higher qNN wins, e.g. q95 > q80) > implicit :0:0 without qNN > q75 > other no-qNN
func CompareDouyinImageURLQuality(a, b string) int {
	sa := scoreDouyinImageURL(a)
	sb := scoreDouyinImageURL(b)
	if sa.isThumbCap != sb.isThumbCap {
		if !sa.isThumbCap {
			return 1
		}
		return -1
	}
	if sa.isUncapped != sb.isUncapped {
		if sa.isUncapped {
			return 1
		}
		return -1
	}
	if sa.capArea != sb.capArea {
		if sa.capArea > sb.capArea {
			return 1
		}
		return -1
	}
	if sa.formatRank != sb.formatRank {
		if sa.formatRank < sb.formatRank {
			return 1
		}
		return -1
	}
	if sa.isLosslessNoop != sb.isLosslessNoop {
		if sa.isLosslessNoop {
			return 1
		}
		return -1
	}
	if sa.effectiveQuality != sb.effectiveQuality {
		if sa.effectiveQuality > sb.effectiveQuality {
			return 1
		}
		return -1
	}
	if sa.explicitZeroZero != sb.explicitZeroZero {
		if sa.explicitZeroZero {
			return 1
		}
		return -1
	}
	return 0
}

// DouyinImageSlotHasUpgrade reports whether a local Douyin image/cover file can
// be upgraded to a better format (e.g. local .webp/.heic/.avif -> remote
// non-thumbnail .jpeg/.png) or a higher-quality ImageX template relative to localSource.
func DouyinImageSlotHasUpgrade(localPath, localSource string, candidateURLs []string) bool {
	best := ""
	for _, raw := range candidateURLs {
		u := strings.TrimSpace(raw)
		if u == "" || IsDouyinWatermarkedImageURL(u) {
			continue
		}
		if best == "" || CompareDouyinImageURLQuality(u, best) > 0 {
			best = u
		}
	}
	if best == "" {
		return false
	}
	bestScore := scoreDouyinImageURL(best)
	localExt := strings.ToLower(path.Ext(strings.TrimSpace(localPath)))
	if !bestScore.isThumbCap {
		switch localExt {
		case ".webp", ".avif":
			if bestScore.formatRank == 0 {
				return true
			}
		case ".heic", ".heif":
			if bestScore.formatRank <= 1 {
				return true
			}
		}
	}
	if src := strings.TrimSpace(localSource); src != "" {
		if CompareDouyinImageURLQuality(best, src) > 0 {
			return true
		}
	}
	return false
}

func douyinImagePathLower(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Path != "" {
		return strings.ToLower(u.Path)
	}
	noQuery, _, _ := strings.Cut(trimmed, "?")
	noQuery, _, _ = strings.Cut(noQuery, "#")
	return strings.ToLower(noQuery)
}

func scoreDouyinImageURL(rawURL string) douyinImageScore {
	p := douyinImagePathLower(rawURL)
	score := douyinImageScore{
		isUncapped: true,
		formatRank: DouyinImageFormatRank(rawURL),
	}
	tilde := strings.IndexByte(p, '~')
	if tilde < 0 {
		// No ImageX transform template: raw object URL (check /WxH/ avatar segments).
		capW, capH := extractPathDimCap(p)
		if capW > 0 || capH > 0 {
			score.isUncapped = false
			score.capArea = dimCapArea(capW, capH)
			if max(capW, capH) < 720 {
				score.isThumbCap = true
			}
		}
		if !score.isThumbCap {
			score.isLosslessNoop = true
			score.effectiveQuality = 200
		}
		return score
	}

	tpl := stripImageExtSuffix(p[tilde+1:])
	isNoop := tpl == "noop" || strings.HasPrefix(tpl, "noop:") || strings.HasPrefix(tpl, "tplv-noop")
	hasResizeToken := strings.Contains(tpl, "resize") || strings.Contains(tpl, "shrink") || strings.Contains(tpl, "crop")

	segs := strings.Split(tpl, ":")
	var (
		quality    int
		isZeroZero bool
		capW       int
		capH       int
	)
	for i, seg := range segs {
		if q := parseImageXQualityToken(seg); q > quality {
			quality = q
		}
		if i+1 < len(segs) {
			if a, okA := parseImageXDim(segs[i]); okA {
				if b, okB := parseImageXDim(segs[i+1]); okB {
					if a == 0 && b == 0 {
						isZeroZero = true
					} else if a > 0 || b > 0 {
						if dimCapArea(a, b) > dimCapArea(capW, capH) {
							capW, capH = a, b
						}
					}
				}
			}
		}
	}

	switch {
	case isZeroZero:
		score.isUncapped = true
		score.explicitZeroZero = true
	case capW > 0 || capH > 0:
		score.isUncapped = false
		score.capArea = dimCapArea(capW, capH)
		if max(capW, capH) < 720 {
			score.isThumbCap = true
		}
	default:
		score.isUncapped = true
	}

	switch {
	case isNoop && !score.isThumbCap:
		score.isLosslessNoop = true
		score.effectiveQuality = 200
	case quality > 0:
		score.effectiveQuality = quality * 2
	case isZeroZero && !hasResizeToken:
		// Implicit :0:0 without explicit qNN ranks above q75 (150) but below explicit q80+ (160+) and ~noop.
		score.effectiveQuality = 159
	}
	return score
}

func stripImageExtSuffix(s string) string {
	for _, ext := range []string{".jpeg", ".jpg", ".png", ".webp", ".avif", ".image", ".heic", ".heif"} {
		if strings.HasSuffix(s, ext) {
			return s[:len(s)-len(ext)]
		}
	}
	return s
}

func parseImageXQualityToken(seg string) int {
	seg = strings.TrimSpace(seg)
	if len(seg) >= 2 && seg[0] == 'q' {
		if v, err := strconv.Atoi(seg[1:]); err == nil && v >= 1 && v <= 100 {
			return v
		}
	}
	parts := strings.Split(seg, "-")
	for i, part := range parts {
		if part == "autoq" && i+1 < len(parts) {
			if v, err := strconv.Atoi(parts[i+1]); err == nil && v >= 1 && v <= 100 {
				return v
			}
		}
		if len(part) >= 2 && part[0] == 'q' {
			if v, err := strconv.Atoi(part[1:]); err == nil && v >= 1 && v <= 100 {
				return v
			}
		}
	}
	return 0
}

func parseImageXDim(seg string) (int, bool) {
	if seg == "" || len(seg) > 5 {
		return 0, false
	}
	for i := 0; i < len(seg); i++ {
		if seg[i] < '0' || seg[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.Atoi(seg)
	if err != nil || v < 0 || v > 65536 {
		return 0, false
	}
	return v, true
}

func extractPathDimCap(pathLower string) (int, int) {
	for _, seg := range strings.Split(pathLower, "/") {
		left, right, ok := strings.Cut(seg, "x")
		if !ok {
			continue
		}
		w, okW := parseImageXDim(left)
		h, okH := parseImageXDim(right)
		if okW && okH && w > 0 && h > 0 {
			return w, h
		}
	}
	return 0, 0
}

func dimCapArea(w, h int) int64 {
	if w > 0 && h > 0 {
		return int64(w) * int64(h)
	}
	m := max(w, h)
	if m > 0 {
		return int64(m) * int64(m)
	}
	return 0
}
