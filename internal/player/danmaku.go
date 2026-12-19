package player

import "trace.invalid/trace/internal/overlay"

const (
	DanmakuRollDuration  = overlay.DanmakuRollDuration
	DanmakuFixedDuration = overlay.DanmakuFixedDuration
	DanmakuTrackHeight   = overlay.DesktopTrackHeight
)

type DanmakuItem = overlay.DanmakuItem
type PositionedDanmaku = overlay.PositionedDanmaku
type DanmakuEngine = overlay.DanmakuEngine

func NewDanmakuEngine(items []DanmakuItem) *DanmakuEngine {
	return overlay.Desktop.NewDanmakuEngine(items)
}

func ParseDanmakuXML(raw []byte) (*DanmakuEngine, error) { return overlay.Desktop.ParseDanmakuXML(raw) }

func NormalizeDanmakuDensity(density string) string {
	return overlay.Desktop.NormalizeDanmakuDensity(density)
}
