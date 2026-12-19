package mediaview

import "trace.invalid/trace/internal/overlay"

type SubtitleCue = overlay.SubtitleCue
type SubtitleTrackData = overlay.SubtitleTrack

func ParseWebVTT(raw []byte) []SubtitleCue { return overlay.ParseWebVTT(raw) }

func ActiveCueAt(cues []SubtitleCue, seconds float64) string {
	return overlay.ActiveCueAt(cues, seconds)
}

func NewSubtitleTrack(lang, label string, raw []byte) SubtitleTrackData {
	tr := SubtitleTrackData{Lang: lang, Label: label, Cues: ParseWebVTT(raw)}
	tr.BuildIndex()
	return tr
}
