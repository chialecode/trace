package player

import "trace.invalid/trace/internal/overlay"

type SubtitleCue = overlay.SubtitleCue
type SubtitleTrack = overlay.SubtitleTrack

func ParseWebVTT(raw []byte) []SubtitleCue { return overlay.ParseWebVTT(raw) }

func ActiveCueAt(cues []SubtitleCue, seconds float64) string {
	return overlay.ActiveCueAt(cues, seconds)
}
