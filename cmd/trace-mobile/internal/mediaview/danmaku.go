package mediaview

import "trace.invalid/trace/internal/overlay"

const (
	DanmakuRollDuration  = overlay.DanmakuRollDuration
	DanmakuFixedDuration = overlay.DanmakuFixedDuration
	DanmakuTrackHeight   = overlay.MobileTrackHeight
)

type DanmakuItem = overlay.DanmakuItem
type PositionedDanmaku = overlay.PositionedDanmaku
type DanmakuEngine = overlay.DanmakuEngine

func NewDanmakuEngine(items []DanmakuItem) *DanmakuEngine {
	return overlay.Mobile.NewDanmakuEngine(items)
}

func ParseDanmakuXML(raw []byte) (*DanmakuEngine, error) { return overlay.Mobile.ParseDanmakuXML(raw) }

func NormalizeDanmakuDensity(density string) string {
	return overlay.Mobile.NormalizeDanmakuDensity(density)
}

// DanmakuDensityLabel returns the Chinese UI label for a normalized density.
func DanmakuDensityLabel(density string) string {
	switch NormalizeDanmakuDensity(density) {
	case "low":
		return "低"
	case "high":
		return "高"
	case "unlimited":
		return "不限"
	default:
		return "中"
	}
}
