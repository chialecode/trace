package ui

import (
	"fmt"
	"math"
	"time"

	"trace.invalid/trace/internal/uistate"
)

const (
	playerFitContain = "contain"
	playerFitCover   = "cover"

	playerRightHoldThreshold = 280 * time.Millisecond
	playerRightHoldBoostRate = 3.0
	playerOSDDuration        = 950 * time.Millisecond
)

// playerSpeedChoices lists selectable playback rates in descending display
// order (matching mainstream web video players).
var playerSpeedChoices = []float64{3.0, 2.0, 1.5, 1.25, 1.0, 0.75, 0.5}

// playerSpeedAscending lists selectable playback rates in ascending order for
// keyboard stepping.
var playerSpeedAscending = []float64{0.5, 0.75, 1.0, 1.25, 1.5, 2.0, 3.0}

func formatPlaybackSpeed(rate float64) string {
	norm := uistate.NormalizePlaybackRate(rate)
	switch {
	case math.Abs(norm-0.5) < 0.01:
		return "0.5x"
	case math.Abs(norm-0.75) < 0.01:
		return "0.75x"
	case math.Abs(norm-1.0) < 0.01:
		return "1.0x"
	case math.Abs(norm-1.25) < 0.01:
		return "1.25x"
	case math.Abs(norm-1.5) < 0.01:
		return "1.5x"
	case math.Abs(norm-2.0) < 0.01:
		return "2.0x"
	case math.Abs(norm-3.0) < 0.01:
		return "3.0x"
	default:
		return fmt.Sprintf("%.2gx", norm)
	}
}

func samePlaybackSpeed(a, b float64) bool {
	return math.Abs(a-b) < 0.01
}

func (a *App) effectiveBasePlaybackRate() float64 {
	return uistate.NormalizePlaybackRate(a.PlayerOverlay.PlaybackRate)
}

func (a *App) closePlayerPopovers() {
	a.PlayerOverlay.MoreMenuOpen = false
	a.PlayerOverlay.VolumeMenuOpen = false
	a.PlayerOverlay.SpeedMenuOpen = false
	a.PlayerOverlay.SegmentsMenuOpen = false
	a.PlayerOverlay.SubtitleMenuOpen = false
}

func (a *App) hasAnyPlayerPopoverOpen() bool {
	return a.PlayerOverlay.MoreMenuOpen ||
		a.PlayerOverlay.VolumeMenuOpen ||
		a.PlayerOverlay.SpeedMenuOpen ||
		a.PlayerOverlay.SegmentsMenuOpen ||
		a.PlayerOverlay.SubtitleMenuOpen
}

func (a *App) showPlayerOSD(now time.Time, text string) {
	if text == "" {
		return
	}
	a.PlayerOverlay.osdText = text
	a.PlayerOverlay.osdUntil = now.Add(playerOSDDuration)
}

func (a *App) clearPlayerSpeedBoost() {
	wasActive := a.PlayerOverlay.SpeedBoostActive
	restorePause := a.PlayerOverlay.speedBoostPausedRestore
	a.PlayerOverlay.rightKeyHeldPending = false
	a.PlayerOverlay.rightKeyHoldStart = time.Time{}
	a.PlayerOverlay.rightMouseHeldPending = false
	a.PlayerOverlay.rightMouseHoldStart = time.Time{}
	a.PlayerOverlay.SpeedBoostActive = false
	a.PlayerOverlay.speedBoostSource = ""
	a.PlayerOverlay.speedBoostPausedRestore = false
	if wasActive && a.player != nil {
		a.player.SetSpeed(a.effectiveBasePlaybackRate())
		if restorePause {
			a.player.Pause()
			a.PlayerOverlay.LoopPaused = true
		}
	}
}

func (a *App) enterPlayerSpeedBoost(source string, currentlyPlaying bool) {
	if a.player == nil || a.PlayerOverlay.SpeedBoostActive {
		return
	}
	a.PlayerOverlay.SpeedBoostActive = true
	a.PlayerOverlay.speedBoostSource = source
	a.PlayerOverlay.speedBoostPausedRestore = !currentlyPlaying
	a.player.SetSpeed(playerRightHoldBoostRate)
	if !currentlyPlaying {
		a.PlayerOverlay.LoopPaused = false
		a.player.Play()
	}
}

func (a *App) exitPlayerSpeedBoost() {
	if !a.PlayerOverlay.SpeedBoostActive {
		return
	}
	restorePause := a.PlayerOverlay.speedBoostPausedRestore
	a.PlayerOverlay.SpeedBoostActive = false
	a.PlayerOverlay.speedBoostSource = ""
	a.PlayerOverlay.speedBoostPausedRestore = false
	if a.player != nil {
		a.player.SetSpeed(a.effectiveBasePlaybackRate())
		if restorePause {
			a.player.Pause()
			a.PlayerOverlay.LoopPaused = true
		}
	}
}

func (a *App) setPlayerSpeed(rate float64, persist bool) {
	norm := uistate.NormalizePlaybackRate(rate)
	a.PlayerOverlay.PlaybackRate = norm
	if a.player != nil && !a.PlayerOverlay.SpeedBoostActive {
		a.player.SetSpeed(norm)
	}
	if persist && a.backend != nil {
		if _, err := a.backend.MutateUIState(func(st *uistate.State) {
			st.Player.PlaybackRate = norm
		}); err != nil {
			a.showError(err)
		}
	}
}

func (a *App) stepPlayerSpeed(delta int, now time.Time) {
	cur := a.effectiveBasePlaybackRate()
	idx := 2 // 1.0x
	bestDiff := math.MaxFloat64
	for i, r := range playerSpeedAscending {
		if d := math.Abs(r - cur); d < bestDiff {
			bestDiff = d
			idx = i
		}
	}
	nextIdx := idx + delta
	if nextIdx < 0 {
		nextIdx = 0
	}
	if nextIdx >= len(playerSpeedAscending) {
		nextIdx = len(playerSpeedAscending) - 1
	}
	nextRate := playerSpeedAscending[nextIdx]
	a.setPlayerSpeed(nextRate, true)
	a.showPlayerOSD(now, "倍速 "+formatPlaybackSpeed(nextRate))
}

func (a *App) setPlayerLoopMode(mode string, persist bool) {
	norm := uistate.NormalizePlayerLoopMode(mode)
	a.PlayerOverlay.LoopMode = norm
	if persist && a.backend != nil {
		if _, err := a.backend.MutateUIState(func(st *uistate.State) {
			st.Player.LoopMode = norm
		}); err != nil {
			a.showError(err)
		}
	}
}

func playerLoopModeLabel(mode string) string {
	switch uistate.NormalizePlayerLoopMode(mode) {
	case uistate.PlayerLoopSingle:
		return "单集循环"
	case uistate.PlayerLoopAutoNext:
		return "自动连播"
	default:
		return "播完暂停"
	}
}

func (a *App) switchPlayerSegmentByIndex(index int) bool {
	if index < 0 || index >= len(a.PlayerOverlay.Segments) || a.PlayerOverlay.ItemKey == "" || a.backend == nil {
		return false
	}
	if wlKey := a.PlayerOverlay.WatchLaterKey; wlKey != "" {
		a.flushWatchLaterPlayerProgress()
		wlItem, ok, err := a.backend.GetWatchLaterItem(wlKey)
		if err != nil {
			a.showError(err)
			return false
		}
		if !ok || wlItem.CachedItem == nil {
			return false
		}
		a.openWatchLaterPlayerSegmentAt(wlItem, *wlItem.CachedItem, index, 0)
		return true
	}
	item, ok, err := a.backend.GetLibraryItem(a.PlayerOverlay.ItemKey)
	if err != nil {
		a.showError(err)
		return false
	}
	if !ok {
		return false
	}
	a.openPlayerSegment(item, index)
	return true
}

func (a *App) togglePlayerPlay(now time.Time) {
	if a.player == nil {
		return
	}
	snap := a.player.Snapshot(1, 1)
	if !snap.Playing && snap.DurationSec > 0 && snap.PositionSec >= snap.DurationSec-0.05 {
		_ = a.player.Seek(0)
		a.PlayerOverlay.LoopPaused = false
		a.player.Play()
		a.showPlayerOSD(now, "重新播放")
		return
	}
	a.PlayerOverlay.LoopPaused = snap.Playing
	playing := a.player.TogglePlay()
	if playing {
		a.showPlayerOSD(now, "播放")
	} else {
		a.showPlayerOSD(now, "已暂停")
	}
}

// BindFullscreenHandler connects the player control to the native shell window.
// Memory-only UI tests inject a recorder instead of creating a window.
func (a *App) BindFullscreenHandler(set func(bool)) {
	a.fullscreen = set
}

func (a *App) setPlayerFullscreen(fullscreen bool) {
	if a.PlayerOverlay.Fullscreen == fullscreen {
		return
	}
	a.PlayerOverlay.Fullscreen = fullscreen
	if a.fullscreen != nil {
		a.fullscreen(fullscreen)
	}
}

func (a *App) cancelPlayerPreview() {
	if a.playerPreviewCancel != nil {
		a.playerPreviewCancel()
		a.playerPreviewCancel = nil
	}
}

func (a *App) closePlayerOverlay() {
	a.flushWatchLaterPlayerProgress()
	a.cancelPlayerPreview()
	a.playerOpenSeq++
	a.clearPlayerSpeedBoost()
	a.closePlayerPopovers()
	a.setPlayerFullscreen(false)
	a.PlayerOverlay.Open = false
	a.resetWatchLaterPlayerState()
	a.PlayerOverlay.Loading = false
	a.PlayerOverlay.LoadError = ""
	a.PlayerOverlay.DecoderMissing = false
	a.PlayerOverlay.MissingReason = ""
	a.PlayerOverlay.SegmentItems = nil
	a.PlayerOverlay.SegmentKind = ""
	a.PlayerOverlay.LoopMuted = false
	a.PlayerOverlay.LoopPaused = false
	a.PlayerOverlay.PreviewMode = false
	a.PlayerOverlay.PreviewSite = ""
	a.PlayerOverlay.PreviewItemKey = ""
	a.PlayerOverlay.PreviewPendingKey = ""
	a.PlayerOverlay.PreviewCacheQueued = false
	a.PlayerOverlay.PreviewCacheError = ""
	a.PlayerOverlay.PreviewOnCache = nil
	a.PlayerOverlay.osdText = ""
	a.PlayerOverlay.osdUntil = time.Time{}
	a.PlayerOverlay.volumeScrubbing = false
	a.PlayerOverlay.opacityScrubbing = false
	a.PlayerOverlay.seekScrubbing = false
	a.PlayerOverlay.focusCanvas = false
	if a.player != nil {
		_ = a.player.Close()
	}
}

func (a *App) closeImageViewer() {
	a.flushWatchLaterImageProgress()
	a.stopViewerInlinePlayback()
	a.imageViewerRevision++
	if a.imageViewerCancel != nil {
		a.imageViewerCancel()
		a.imageViewerCancel = nil
	}
	a.clearImageViewerSession()
	a.ImageViewer.Open = false
	a.ImageViewer.WatchLaterKey = ""
	a.ImageViewer.WatchLaterTotalPages = 0
	a.ImageViewer.Bitmaps = nil
	a.ImageViewer.Errors = nil
	a.ImageViewer.NoWatermarkPaths = nil
	a.ImageViewer.NoWatermarkBitmaps = nil
	a.ImageViewer.NoWatermarkErrors = nil
	a.ImageViewer.ShowNoWatermark = false
	a.ImageViewer.InlineLoopMuted = nil
	a.ImageViewer.InlineLoopPaused = false
}

func playerAreaName(area float64) string {
	if area <= 0.25 {
		return "quarter"
	}
	if area >= 1 {
		return "full"
	}
	return "half"
}

// playerAreaLabels are the visible choices for the stored area values
// "quarter", "half" and "full"; machine values never appear in the menu.
var playerAreaLabels = []string{"上方 1/4", "上半屏", "全屏"}

func playerAreaLabel(area string) string {
	switch area {
	case "quarter":
		return playerAreaLabels[0]
	case "full":
		return playerAreaLabels[2]
	default:
		return playerAreaLabels[1]
	}
}

func playerAreaValue(label string) string {
	switch label {
	case playerAreaLabels[0]:
		return "quarter"
	case playerAreaLabels[2]:
		return "full"
	default:
		return "half"
	}
}

func playerDensityLabel(density string) string {
	switch density {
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

func playerDensityValue(label string) string {
	switch label {
	case "低":
		return "low"
	case "高":
		return "high"
	case "不限":
		return "unlimited"
	default:
		return "medium"
	}
}

func playerSubtitleLabel(lang string) string {
	if lang == "" {
		return "关闭"
	}
	return lang
}

// applyPlayerVolume updates volume and mute on all active player controllers
// without touching disk (used while dragging the volume slider).
func (a *App) applyPlayerVolume(volume float64, muted bool) {
	if a.player != nil {
		a.player.SetVolume(volume)
		a.player.SetMuted(muted)
	}
	if a.bgmPlayer != nil {
		a.bgmPlayer.SetVolume(volume)
		a.bgmPlayer.SetMuted(muted)
	}
	if a.viewerPlayer != nil {
		a.viewerPlayer.SetVolume(volume)
		a.viewerPlayer.SetMuted(muted)
	}
	if a.livePreviewPlayer != nil {
		a.livePreviewPlayer.SetVolume(volume)
		a.livePreviewPlayer.SetMuted(muted)
	}
}

func (a *App) persistPlayerVolume() {
	muted := false
	if a.player != nil {
		muted = a.player.Snapshot(1, 1).Muted
	}
	a.applyPlayerVolume(a.PlayerOverlay.Volume, muted)
	volume := a.PlayerOverlay.Volume
	if _, err := a.backend.MutateUIState(func(st *uistate.State) {
		st.Player.Volume, st.Player.Muted = volume, muted
	}); err != nil {
		a.showError(err)
	}
}
