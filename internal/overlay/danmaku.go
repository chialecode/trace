package overlay

import (
	"bytes"
	"encoding/xml"
	"image/color"
	"math"
	"sort"
	"strconv"
	"strings"
)

const (
	DanmakuRollDuration  = 6.0 // seconds for rolling danmaku to cross the viewport
	DanmakuFixedDuration = 4.0 // seconds for top/bottom pinned danmaku
	DesktopTrackHeight   = 28.0
	MobileTrackHeight    = 26.0
)

// DanmakuItem represents a parsed danmaku entry ready for timeline layout.
type DanmakuItem struct {
	ID         string
	TimeSec    float64
	Mode       int // 1,2,3,6 = rolling; 4 = bottom; 5 = top
	FontSize   int
	ColorRGB   uint32
	Text       string
	WidthPx    float32
	secondRank int
}

// PositionedDanmaku is a visible danmaku item with computed screen coordinates for the current frame.
type PositionedDanmaku struct {
	ID       string
	TimeSec  float64
	Text     string
	X        float32
	Y        float32
	Width    float32
	Height   float32
	FontSize float32
	Color    color.RGBA
	Mode     int
}

// DanmakuEngine provides sub-millisecond frame layout over tens of thousands of danmaku items.
type DanmakuEngine struct {
	items  []DanmakuItem
	layout Layout
}

// Layout selects the viewport and typography rules used throughout a track.
type Layout bool

const (
	Desktop Layout = false
	Mobile  Layout = true
)

func (l Layout) defaultSize() int {
	if l == Mobile {
		return 14
	}
	return 15
}

func isSupportedDanmakuMode(mode int) bool {
	return mode >= 1 && mode <= 6
}

func (l Layout) clampDanmakuFontSize(fontSize int) float32 {
	if fontSize <= 0 {
		return float32(l.defaultSize())
	}
	if fontSize < 12 {
		return 12
	}
	if l == Mobile {
		return float32(min(fontSize, 18))
	}
	if fontSize > 20 {
		return 20
	}
	return float32(fontSize)
}

// NewDanmakuEngine creates a sorted DanmakuEngine from items.
func (l Layout) NewDanmakuEngine(items []DanmakuItem) *DanmakuEngine {
	copied := make([]DanmakuItem, 0, len(items))
	for _, it := range items {
		if math.IsNaN(it.TimeSec) || math.IsInf(it.TimeSec, 0) || it.TimeSec < 0 {
			continue
		}
		if it.Mode == 0 {
			it.Mode = 1
		}
		if !isSupportedDanmakuMode(it.Mode) {
			continue
		}
		if it.FontSize <= 0 {
			it.FontSize = l.defaultSize()
		}
		if it.WidthPx <= 0 {
			it.WidthPx = l.estimateTextWidth(it.Text, it.FontSize)
		}
		copied = append(copied, it)
	}
	sort.SliceStable(copied, func(i, j int) bool {
		if copied[i].TimeSec != copied[j].TimeSec {
			return copied[i].TimeSec < copied[j].TimeSec
		}
		return copied[i].ID < copied[j].ID
	})
	rank := 0
	for i := range copied {
		if i == 0 || math.Floor(copied[i].TimeSec) != math.Floor(copied[i-1].TimeSec) {
			rank = 0
		}
		copied[i].secondRank = rank
		rank++
	}
	return &DanmakuEngine{items: copied, layout: l}
}

// ParseDanmakuXML parses standard Bilibili XML (<d p="...">text</d>) into a DanmakuEngine.
func (l Layout) ParseDanmakuXML(xmlBytes []byte) (*DanmakuEngine, error) {
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	var items []DanmakuItem

	for {
		tok, err := dec.Token()
		if err != nil {
			break
		}
		se, ok := tok.(xml.StartElement)
		if !ok || se.Name.Local != "d" {
			continue
		}
		var pAttr string
		for _, a := range se.Attr {
			if a.Name.Local == "p" {
				pAttr = a.Value
				break
			}
		}
		var content string
		if err := dec.DecodeElement(&content, &se); err != nil {
			continue
		}
		content = strings.TrimSpace(content)
		if content == "" || pAttr == "" {
			continue
		}

		parts := strings.Split(pAttr, ",")
		if len(parts) < 4 {
			continue
		}
		tSec, err := strconv.ParseFloat(parts[0], 64)
		if err != nil || math.IsNaN(tSec) || math.IsInf(tSec, 0) || tSec < 0 {
			continue
		}
		mode, _ := strconv.Atoi(parts[1])
		if !isSupportedDanmakuMode(mode) {
			continue
		}
		fontSize, _ := strconv.Atoi(parts[2])
		colVal, _ := strconv.ParseUint(parts[3], 10, 32)
		idStr := ""
		if len(parts) >= 8 {
			idStr = parts[7]
		}
		items = append(items, DanmakuItem{
			ID:       idStr,
			TimeSec:  tSec,
			Mode:     mode,
			FontSize: fontSize,
			ColorRGB: uint32(colVal),
			Text:     content,
			WidthPx:  l.estimateTextWidth(content, fontSize),
		})
	}
	return l.NewDanmakuEngine(items), nil
}

// Count returns the total number of loaded danmaku items.
func (e *DanmakuEngine) Count() int {
	if e == nil {
		return 0
	}
	return len(e.items)
}

// LayoutFrame computes all visible danmaku positions at playback time tSec.
// Uses binary search over [tSec - DanmakuRollDuration, tSec] and track collision avoidance
// so 10,000+ items take < 1ms per frame.
// Optional density limits how many original entries per second are shown.
// Selection is stable across frames and seeks; omitted density is unlimited.
func (e *DanmakuEngine) LayoutFrame(
	tSec float64,
	viewportW, viewportH float32,
	areaRatio float64,
	opacity float64,
	density ...string,
) []PositionedDanmaku {
	if e == nil || len(e.items) == 0 || viewportW <= 0 || viewportH <= 0 || math.IsNaN(tSec) || math.IsInf(tSec, 0) {
		return nil
	}
	if areaRatio <= 0 || areaRatio > 1.0 {
		areaRatio = 0.5
	}
	if opacity <= 0 || opacity > 1.0 {
		opacity = 0.85
	}

	usableH := viewportH * float32(areaRatio)
	l := e.layout
	height, inset, gap := float32(DesktopTrackHeight), float32(8), float32(16)
	limit := 36
	if l == Mobile {
		if tSec < 0 {
			return nil
		}
		height, inset, gap, limit = MobileTrackHeight, 6, 14, 28
	}
	maxTracks := min(limit, max(1, int(usableH/height)))

	windowStart := tSec - DanmakuRollDuration
	startIdx := sort.Search(len(e.items), func(i int) bool {
		return e.items[i].TimeSec >= windowStart
	})

	// Track occupancy: rightEdge tracks the rightmost occupied X pixel in each rolling track at tSec.
	var rollRightEdge [36]float32
	var rollOccupied [36]bool
	var top, bottom int

	alpha := uint8(opacity*255.0 + 0.5)
	initCap := maxTracks * 2
	if rem := len(e.items) - startIdx; rem < initCap {
		initCap = rem
	}
	var out []PositionedDanmaku
	if initCap > 0 {
		out = make([]PositionedDanmaku, 0, initCap)
	}
	perSecond := 0
	if len(density) > 0 {
		perSecond = l.danmakuPerSecond(density[0])
	}

	for i := startIdx; i < len(e.items); i++ {
		it := e.items[i]
		if it.TimeSec > tSec {
			break
		}
		if perSecond > 0 && it.secondRank >= perSecond {
			continue
		}
		elapsed := tSec - it.TimeSec
		if elapsed < 0 {
			continue
		}

		rgb := it.ColorRGB
		if l == Mobile && rgb == 0 {
			rgb = 0xffffff
		}
		mode := it.Mode
		var x, y float32
		switch mode {
		case 4, 5:
			if elapsed > DanmakuFixedDuration {
				continue
			}
			x = max(float32(8), (viewportW-it.WidthPx)*0.5)
			if mode == 4 {
				if bottom >= maxTracks {
					continue
				}
				bottom++
				y = viewportH - float32(bottom)*height - 8
				if l == Mobile {
					y = max(y, inset)
				}
			} else {
				if top >= maxTracks {
					continue
				}
				y = inset + float32(top)*height
				top++
			}
		default: // Rolling modes 1, 2, 3 and 6 share a lane pool.
			mode = 1
			if elapsed > DanmakuRollDuration {
				continue
			}
			totalDist := viewportW + it.WidthPx
			progress := float32(elapsed / DanmakuRollDuration)
			x = viewportW - totalDist*progress
			if x+it.WidthPx < 0 || x > viewportW {
				continue
			}

			track := -1
			for tr := 0; tr < maxTracks; tr++ {
				if !rollOccupied[tr] || rollRightEdge[tr]+gap <= x {
					track = tr
					break
				}
			}
			if track < 0 {
				continue
			}
			rollOccupied[track] = true
			if right := x + it.WidthPx; right > rollRightEdge[track] {
				rollRightEdge[track] = right
			}
			y = inset + float32(track)*height
		}
		out = append(out, PositionedDanmaku{
			ID: it.ID, TimeSec: it.TimeSec, Text: it.Text, Mode: mode,
			X: x, Y: y, Width: it.WidthPx, Height: height,
			FontSize: l.clampDanmakuFontSize(it.FontSize),
			Color:    color.RGBA{R: uint8(rgb >> 16), G: uint8(rgb >> 8), B: uint8(rgb), A: alpha},
		})
	}
	return out
}

func (l Layout) NormalizeDanmakuDensity(density string) string {
	if l == Mobile {
		density = strings.ToLower(strings.TrimSpace(density))
	}
	switch density {
	case "low", "medium", "high", "unlimited":
		return density
	default:
		return "medium"
	}
}

func (l Layout) danmakuPerSecond(density string) int {
	switch l.NormalizeDanmakuDensity(density) {
	case "low":
		return 2
	case "high":
		return 10
	case "unlimited":
		return 0
	default:
		return 5
	}
}

func (l Layout) estimateTextWidth(s string, fontSize int) float32 {
	scale := l.clampDanmakuFontSize(fontSize)
	asciiScale := float32(0.55)
	if l == Mobile {
		asciiScale = 0.56
	}
	var width float32
	for _, r := range s {
		if r <= 0x7F {
			width += scale * asciiScale
		} else {
			width += scale
		}
	}
	if width < 24 {
		width = 24
	}
	return width
}
