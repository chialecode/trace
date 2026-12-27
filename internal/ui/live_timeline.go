package ui

import (
	"path/filepath"
	"strings"
	"time"

	"trace.invalid/trace/internal/player"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

// The seekable range contains finalized segments and the complete fragments
// of the growing part. A segment still being converted is not playable yet.
type liveTimeline struct {
	info     service.LiveRecordingPreviewInfo
	file     string
	replay   bool
	awaiting *liveTarget
	dragging bool
	cursor   float64
}

type liveTarget struct {
	itemKey, file string
	index         int
	offset        time.Duration
	paused        bool
}

func liveTargetAt(info service.LiveRecordingPreviewInfo, seconds float64) liveTarget {
	seconds = max(0, seconds)
	for i, seg := range info.Completed {
		if seconds < seg.DurationSec {
			return liveTarget{itemKey: info.ItemKey, file: seg.File, index: i + 1, offset: time.Duration(seconds * float64(time.Second))}
		}
		seconds -= seg.DurationSec
	}
	return liveTarget{itemKey: info.ItemKey, index: info.PartIndex, offset: time.Duration(seconds * float64(time.Second))}
}

// Rotation can precede publication of the finished MP4. Release the growing
// file promptly so the recorder can finalize it, then resume by filename.
func (a *App) awaitLiveReplay(info service.LiveRecordingPreviewInfo) {
	tl := &a.liveTimeline
	if tl.awaiting == nil {
		snap := a.livePreviewPlayer.Snapshot(1, 1)
		tl.awaiting = &liveTarget{
			itemKey: info.ItemKey, index: a.LivePreviewPartIndex,
			file:   strings.TrimSuffix(filepath.Base(a.LivePreviewPartPath), ".part"),
			offset: time.Duration((snap.LiveOffsetSec + snap.PositionSec) * float64(time.Second)),
			paused: !snap.Playing && !snap.LiveEnded,
		}
		a.releaseLiveDecoder()
	}
	for _, seg := range info.Completed {
		if seg.File == tl.awaiting.file {
			a.openLivePosition(a.LivePreviewKey, true, tl.awaiting)
			return
		}
	}
}

func (a *App) advanceLiveReplay(info service.LiveRecordingPreviewInfo) {
	for i, seg := range info.Completed {
		if seg.File != a.liveTimeline.file {
			continue
		}
		next := liveTarget{itemKey: info.ItemKey, index: i + 2}
		if i+1 < len(info.Completed) {
			next.file = info.Completed[i+1].File
		} else if !info.PartReady {
			return
		} else {
			next.index = info.PartIndex
		}
		a.openLivePosition(a.LivePreviewKey, true, &next)
		return
	}
}

func (a *App) renderLiveTimeline(c *ui.Context, snap player.StateSnapshot) {
	tl := &a.liveTimeline
	pos := snap.PositionSec + snap.LiveOffsetSec
	end := max(tl.info.PartDurationSec, snap.LiveOffsetSec+snap.LiveAvailableSec)
	var completed float64
	for _, seg := range tl.info.Completed {
		if seg.File == tl.file {
			pos += completed
		}
		completed += seg.DurationSec
	}
	if tl.file == "" {
		pos += completed
	}
	end += completed
	if end <= 0 || !snap.Open {
		return
	}
	if !tl.dragging {
		tl.cursor = min(1, pos/end)
	}
	slider := ui.Slider(c, &tl.cursor, 0, 1).Label("直播预览进度条").FillWidth()
	_, held := slider.PressedButton()
	seconds := tl.cursor * end
	ui.Text(c, FormatDuration(int(seconds))+" / "+FormatDuration(int(end))).TextColor(ColorTextMuted).FontSize(12).SingleLine()
	if !held && (tl.dragging || slider.Changed()) {
		target := liveTargetAt(tl.info, seconds)
		target.paused = !snap.Playing
		a.openLivePosition(a.LivePreviewKey, true, &target)
		return
	}
	tl.dragging = held
}
