package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/player"
	"github.com/chialecode/trace/internal/uistate"
	"github.com/egoist/mygo/ui"
)

const (
	playerControlRadius = float32(8)
	playerPanelRadius   = float32(12)
	playerBadgeRadius   = float32(6)
)

func (a *App) wakePlayerControls(now time.Time) {
	a.PlayerOverlay.LastActiveAt = now
	a.PlayerOverlay.ControlsHidden = false
}

func (a *App) previewCacheInFlight() bool {
	return a.PlayerOverlay.PreviewPendingKey != "" && a.isPending(a.PlayerOverlay.PreviewPendingKey)
}

func (a *App) previewCacheButtonState() (text string, disabled bool) {
	if a.previewCacheInFlight() {
		return "正在加入缓存…", true
	}
	if a.PlayerOverlay.PreviewCacheQueued {
		return "已加入缓存", true
	}
	return "缓存到媒体库", false
}

func (a *App) triggerPreviewCache() {
	if !a.PlayerOverlay.PreviewMode || a.PlayerOverlay.PreviewOnCache == nil || a.previewCacheInFlight() || a.PlayerOverlay.PreviewCacheQueued {
		return
	}
	seq := a.playerOpenSeq
	reqKey := a.PlayerOverlay.PreviewPendingKey
	if reqKey == "" {
		reqKey = fmt.Sprintf("preview-cache-%d", seq)
		a.PlayerOverlay.PreviewPendingKey = reqKey
	}
	a.PlayerOverlay.PreviewCacheError = ""
	enqueue := a.PlayerOverlay.PreviewOnCache
	requestGuarded(a, reqKey, nil, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, enqueue(ctx)
	}, func(struct{}) {
		a.notifyInfo("已加入缓存任务")
		if a.PlayerOverlay.Open && a.PlayerOverlay.PreviewMode && a.playerOpenSeq == seq {
			a.PlayerOverlay.PreviewCacheQueued = true
			a.PlayerOverlay.PreviewCacheError = ""
		}
		a.RefreshData()
	}, func(err error) {
		a.showError(err)
		if a.PlayerOverlay.Open && a.PlayerOverlay.PreviewMode && a.playerOpenSeq == seq {
			a.PlayerOverlay.PreviewCacheQueued = false
			a.PlayerOverlay.PreviewCacheError = "加入缓存失败：" + userErrorText(err)
			a.PlayerOverlay.ControlsHidden = false
			a.PlayerOverlay.LastActiveAt = time.Time{}
		}
		a.RefreshData()
	})
}

func (a *App) activePlayerSegmentItem() (PlayerSegmentItem, bool) {
	idx := a.PlayerOverlay.Segment
	if idx >= 0 && idx < len(a.PlayerOverlay.SegmentItems) {
		return a.PlayerOverlay.SegmentItems[idx], true
	}
	if idx >= 0 && idx < len(a.PlayerOverlay.Segments) {
		return PlayerSegmentItem{
			File:   a.PlayerOverlay.Segments[idx],
			Kind:   a.PlayerOverlay.SegmentKind,
			Number: idx + 1,
			Label:  fmt.Sprintf("第 %d 段", idx+1),
			Title:  fmt.Sprintf("分段 %d", idx+1),
		}, true
	}
	return PlayerSegmentItem{}, false
}

func (a *App) playerSegmentButtonText(compact bool) string {
	total := len(a.PlayerOverlay.Segments)
	if total <= 1 {
		return ""
	}
	cur := a.PlayerOverlay.Segment + 1
	if cur < 1 {
		cur = 1
	}
	if cur > total {
		cur = total
	}
	if a.PlayerOverlay.SegmentKind == "live" {
		if compact {
			return fmt.Sprintf("段 %d/%d", cur, total)
		}
		return fmt.Sprintf("分段 %d/%d", cur, total)
	}
	if a.PlayerOverlay.SegmentKind == "part" {
		if seg, ok := a.activePlayerSegmentItem(); ok && seg.Number > 0 {
			if compact {
				return fmt.Sprintf("P%d/%d", seg.Number, total)
			}
			return fmt.Sprintf("选集 P%d/%d", seg.Number, total)
		}
		if compact {
			return fmt.Sprintf("P%d/%d", cur, total)
		}
		return fmt.Sprintf("选集 P%d/%d", cur, total)
	}
	if compact {
		return fmt.Sprintf("%d/%d", cur, total)
	}
	return fmt.Sprintf("分段 %d/%d", cur, total)
}

func (a *App) playerTopSegmentBadgeText(wide bool) string {
	total := len(a.PlayerOverlay.Segments)
	if total == 0 {
		return ""
	}
	seg, ok := a.activePlayerSegmentItem()
	cur := max(1, min(total, a.PlayerOverlay.Segment+1))
	switch a.PlayerOverlay.SegmentKind {
	case "live":
		if total > 1 {
			if wide && seg.Spec != "" {
				return fmt.Sprintf("直播录像 · 第 %d/%d 段 · %s", cur, total, seg.Spec)
			}
			return fmt.Sprintf("直播录像 · 第 %d/%d 段", cur, total)
		}
		if wide && seg.Spec != "" {
			return "直播录像 · " + seg.Spec
		}
		return "直播录像"
	case "part":
		if total <= 1 {
			return ""
		}
		pNum := cur
		if ok && seg.Number > 0 {
			pNum = seg.Number
		}
		if wide && ok && strings.TrimSpace(seg.Title) != "" {
			return fmt.Sprintf("P%d/%d · %s", pNum, total, clampRunes(seg.Title, 22))
		}
		return fmt.Sprintf("P%d/%d", pNum, total)
	default:
		if total <= 1 {
			return ""
		}
		return fmt.Sprintf("第 %d/%d 段", cur, total)
	}
}

func playerRectIconButton(c *ui.Context, icon, label, tooltip string, active, disabled, subtleGlass bool, size float32) ui.Element {
	if size <= 0 {
		size = 32
	}
	if tooltip == "" {
		tooltip = label
	}
	btn := ui.ButtonBase(c).
		Label(label).
		Tooltip(tooltip).
		Size(size, size).
		Shrink(0).
		Radius(playerControlRadius).
		Center().
		Disabled(disabled)
	switch {
	case disabled:
		if subtleGlass {
			btn.Background(ui.RGBA(0, 0, 0, 0.28)).Border(1, ui.RGBA(255, 255, 255, 0.10))
		}
		btn.Opacity(0.38)
	case active:
		btn.Background(ColorAccent.Alpha(0.30)).Border(1, ColorAccent.Alpha(0.85))
	case btn.Hovered():
		btn.Background(ui.RGBA(255, 255, 255, 0.18)).Border(1, ui.RGBA(255, 255, 255, 0.22))
	case subtleGlass:
		btn.Background(ui.RGBA(0, 0, 0, 0.34)).Border(1, ui.RGBA(255, 255, 255, 0.16))
	}
	iconColor := ColorWhite
	if active {
		iconColor = ui.RGBA(219, 234, 254, 1)
	}
	btn.Children(func() {
		DrawIcon(c, icon, size*0.52, iconColor, 1.9)
	})
	return btn
}

func playerRectTextButton(c *ui.Context, icon, text, label, tooltip string, active, disabled, outlined, compact bool) ui.Element {
	if tooltip == "" {
		tooltip = label
	}
	padH := float32(10)
	if compact {
		padH = 7
	}
	btn := ui.ButtonBase(c).
		Label(label).
		Tooltip(tooltip).
		Height(32).
		Padding(0, padH).
		Shrink(0).
		Radius(playerControlRadius).
		Center().
		Disabled(disabled)
	switch {
	case disabled:
		if outlined {
			btn.Background(ui.RGBA(255, 255, 255, 0.06)).Border(1, ui.RGBA(255, 255, 255, 0.10))
		}
		btn.Opacity(0.38)
	case active:
		btn.Background(ColorAccent.Alpha(0.30)).Border(1, ColorAccent.Alpha(0.85))
	case btn.Hovered():
		btn.Background(ui.RGBA(255, 255, 255, 0.18)).Border(1, ui.RGBA(255, 255, 255, 0.26))
	case outlined:
		btn.Background(ui.RGBA(255, 255, 255, 0.09)).Border(1, ui.RGBA(255, 255, 255, 0.16))
	}
	fg := ColorWhite
	if active {
		fg = ui.RGBA(219, 234, 254, 1)
	}
	btn.Children(func() {
		ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
			if icon != "" {
				DrawIcon(c, icon, 14, fg, 1.85)
			}
			ui.Text(c, text).FontSize(12).FontWeight(600).TextColor(fg).SingleLine()
		})
	})
	return btn
}

func playerMenuRectButton(c *ui.Context, icon, text, label string, active, disabled bool) ui.Element {
	if label == "" {
		label = text
	}
	btn := ui.ButtonBase(c).
		Label(label).
		Radius(playerControlRadius).
		Padding(6, 10).
		Shrink(0).
		Center().
		Disabled(disabled)
	switch {
	case disabled:
		btn.Background(ui.RGBA(255, 255, 255, 0.06)).Border(1, ui.RGBA(255, 255, 255, 0.10)).Opacity(0.42)
	case active:
		btn.Background(ColorAccent.Alpha(0.32)).Border(1, ColorAccent.Alpha(0.85))
	case btn.Hovered():
		btn.Background(ui.RGBA(255, 255, 255, 0.18)).Border(1, ui.RGBA(255, 255, 255, 0.28))
	default:
		btn.Background(ui.RGBA(255, 255, 255, 0.09)).Border(1, ui.RGBA(255, 255, 255, 0.16))
	}
	btn.Children(func() {
		ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
			if icon != "" {
				DrawIcon(c, icon, 14, ColorWhite, 1.85)
			}
			ui.Text(c, text).FontSize(12).FontWeight(600).TextColor(ColorWhite).SingleLine()
		})
	})
	return btn
}

func (a *App) renderPlayerOverlay(c *ui.Context, w, h float32) {
	// A floating panel over the app; full screen fills the window.
	fullW, fullH := w, h
	panelX, panelY, radius := float32(0), float32(0), float32(0)
	if !a.PlayerOverlay.Fullscreen {
		panelX, panelY, w, h = mediaPanelRectBelow(fullW, fullH, a.titleBar.Height)
		radius = 12
	}
	now := c.Now()
	if a.PlayerOverlay.LastActiveAt.IsZero() {
		a.PlayerOverlay.LastActiveAt = now
		a.PlayerOverlay.focusCanvas = true
	}

	var snap player.StateSnapshot
	if a.player != nil {
		snap = a.player.Snapshot(w, h)
		if snap.DurationSec > 0 && !a.player.Scrubbing() {
			a.PlayerOverlay.SeekNormalized = snap.PositionSec / snap.DurationSec
		}
	}

	ready := a.player != nil && !a.PlayerOverlay.Loading && a.PlayerOverlay.LoadError == "" && !a.PlayerOverlay.DecoderMissing
	heldKeys := c.KeysDown()
	if len(heldKeys) > 0 {
		onlyRightBoost := a.PlayerOverlay.SpeedBoostActive && len(heldKeys) == 1 && heldKeys[0] == ui.KeyRight
		if !onlyRightBoost {
			a.wakePlayerControls(now)
		}
	}

	ui.Overlay(c, func() {
		modal := ui.Box(c).Absolute().Top(0).Left(0).Size(fullW, fullH).Modal()

		// Register all player shortcuts unconditionally each frame so Go short-circuiting
		// never skips registering a peer key in immediate-mode UI.
		spacePressed := modal.OverlayShortcut(0, ui.KeySpace)
		kPressed := modal.OverlayShortcut(0, ui.KeyK)
		leftPressed := modal.OverlayShortcut(0, ui.KeyLeft)
		rightPressed := modal.OverlayShortcut(0, ui.KeyRight)
		upPressed := modal.OverlayShortcut(0, ui.KeyUp)
		downPressed := modal.OverlayShortcut(0, ui.KeyDown)
		mutePressed := modal.OverlayShortcut(0, ui.KeyM)
		fsPressed := modal.OverlayShortcut(0, ui.KeyF)
		dmPressed := modal.OverlayShortcut(0, ui.KeyD)
		commaPressed := modal.OverlayShortcut(0, ui.KeyComma)
		periodPressed := modal.OverlayShortcut(0, ui.KeyPeriod)
		loopPressed := modal.OverlayShortcut(0, ui.KeyL)
		prevSegPressed := modal.OverlayShortcut(0, ui.KeyBracketLeft)
		nextSegPressed := modal.OverlayShortcut(0, ui.KeyBracketRight)
		escPressed := modal.OverlayShortcut(0, ui.KeyEscape)

		// Play / Pause: Space or K (non-repeat).
		if ready && (spacePressed || kPressed) && !c.ShortcutRepeated() {
			a.wakePlayerControls(now)
			a.togglePlayerPlay(now)
		}

		// Rewind 5s: Left arrow.
		if ready && snap.DurationSec > 0 && leftPressed {
			a.wakePlayerControls(now)
			target := max(0.0, snap.PositionSec-5)
			_ = a.player.Seek(target)
			a.showPlayerOSD(now, "快退 5 秒")
		}

		// Right arrow: short press seeks +5s, long hold (>= 280ms) activates temporary 3.0x speed.
		// System key-repeat is filtered so holding never triggers repeated seeks, and KeyDown
		// ensures release or window blur immediately restores the base playback rate.
		rightDown := c.KeyDown(ui.KeyRight)
		if ready && snap.DurationSec > 0 && rightPressed {
			if !c.ShortcutRepeated() && !a.PlayerOverlay.rightKeyHeldPending {
				a.PlayerOverlay.rightKeyHeldPending = true
				a.PlayerOverlay.rightKeyHoldStart = now
			}
		}
		if a.PlayerOverlay.rightKeyHeldPending {
			if !ready || snap.DurationSec <= 0 {
				a.clearPlayerSpeedBoost()
			} else if !rightDown {
				wasBoosted := a.PlayerOverlay.SpeedBoostActive && a.PlayerOverlay.speedBoostSource == "key"
				a.PlayerOverlay.rightKeyHeldPending = false
				a.PlayerOverlay.rightKeyHoldStart = time.Time{}
				if wasBoosted {
					a.exitPlayerSpeedBoost()
				} else {
					a.wakePlayerControls(now)
					target := min(snap.DurationSec, snap.PositionSec+5)
					_ = a.player.Seek(target)
					a.showPlayerOSD(now, "快进 5 秒")
				}
			} else if !a.PlayerOverlay.SpeedBoostActive {
				elapsed := now.Sub(a.PlayerOverlay.rightKeyHoldStart)
				if elapsed >= playerRightHoldThreshold {
					if snap.PositionSec < snap.DurationSec-0.05 {
						a.enterPlayerSpeedBoost("key", snap.Playing)
					}
				} else {
					c.After(playerRightHoldThreshold - elapsed)
				}
			}
		} else if a.PlayerOverlay.SpeedBoostActive && a.PlayerOverlay.speedBoostSource == "key" && !rightDown {
			a.exitPlayerSpeedBoost()
		}

		// Mouse right-button hold timer evaluation (for holding secondary button on video canvas).
		if a.PlayerOverlay.rightMouseHeldPending {
			if !ready || snap.DurationSec <= 0 {
				a.clearPlayerSpeedBoost()
			} else if !a.PlayerOverlay.SpeedBoostActive {
				elapsed := now.Sub(a.PlayerOverlay.rightMouseHoldStart)
				if elapsed >= playerRightHoldThreshold {
					if snap.PositionSec < snap.DurationSec-0.05 {
						a.enterPlayerSpeedBoost("mouse", snap.Playing)
					}
				} else {
					c.After(playerRightHoldThreshold - elapsed)
				}
			}
		}

		// Volume Up / Down.
		if ready && upPressed {
			a.wakePlayerControls(now)
			nextVol := min(1.0, a.PlayerOverlay.Volume+0.05)
			a.PlayerOverlay.Volume = nextVol
			a.applyPlayerVolume(nextVol, false)
			a.persistPlayerVolume()
			a.showPlayerOSD(now, fmt.Sprintf("音量 %.0f%%", nextVol*100))
		}
		if ready && downPressed {
			a.wakePlayerControls(now)
			nextVol := max(0.0, a.PlayerOverlay.Volume-0.05)
			a.PlayerOverlay.Volume = nextVol
			a.applyPlayerVolume(nextVol, false)
			a.persistPlayerVolume()
			a.showPlayerOSD(now, fmt.Sprintf("音量 %.0f%%", nextVol*100))
		}

		// Mute toggle: M.
		if ready && mutePressed && !c.ShortcutRepeated() {
			a.wakePlayerControls(now)
			nextMuted := !snap.Muted
			a.applyPlayerVolume(a.PlayerOverlay.Volume, nextMuted)
			a.persistPlayerVolume()
			if nextMuted {
				a.showPlayerOSD(now, "已静音")
			} else {
				a.showPlayerOSD(now, fmt.Sprintf("音量 %.0f%%", a.PlayerOverlay.Volume*100))
			}
		}

		// Fullscreen toggle: F.
		if fsPressed && !c.ShortcutRepeated() {
			a.wakePlayerControls(now)
			nextFS := !a.PlayerOverlay.Fullscreen
			a.setPlayerFullscreen(nextFS)
			if nextFS {
				a.showPlayerOSD(now, "全屏播放")
			} else {
				a.showPlayerOSD(now, "退出全屏")
			}
		}

		// Danmaku quick toggle: D.
		if ready && snap.DanmakuCount > 0 && dmPressed && !c.ShortcutRepeated() {
			a.wakePlayerControls(now)
			a.PlayerOverlay.DanmakuEnabled = !a.PlayerOverlay.DanmakuEnabled
			a.applyAndPersistPlayerPrefs()
			if a.PlayerOverlay.DanmakuEnabled {
				a.showPlayerOSD(now, "弹幕已开启")
			} else {
				a.showPlayerOSD(now, "弹幕已关闭")
			}
		}

		// Playback speed step: ',' slower / '.' faster.
		if ready && commaPressed && !c.ShortcutRepeated() {
			a.wakePlayerControls(now)
			a.stepPlayerSpeed(-1, now)
		}
		if ready && periodPressed && !c.ShortcutRepeated() {
			a.wakePlayerControls(now)
			a.stepPlayerSpeed(1, now)
		}

		// Loop mode cycle: L.
		if ready && loopPressed && !c.ShortcutRepeated() {
			a.wakePlayerControls(now)
			var nextMode string
			switch uistate.NormalizePlayerLoopMode(a.PlayerOverlay.LoopMode) {
			case uistate.PlayerLoopOff:
				nextMode = uistate.PlayerLoopSingle
			case uistate.PlayerLoopSingle:
				if len(a.PlayerOverlay.Segments) > 1 {
					nextMode = uistate.PlayerLoopAutoNext
				} else {
					nextMode = uistate.PlayerLoopOff
				}
			default:
				nextMode = uistate.PlayerLoopOff
			}
			a.setPlayerLoopMode(nextMode, true)
			a.showPlayerOSD(now, playerLoopModeLabel(nextMode))
		}

		// Previous / Next segment: '[' / ']'.
		if len(a.PlayerOverlay.Segments) > 1 {
			if prevSegPressed && !c.ShortcutRepeated() && a.PlayerOverlay.Segment > 0 {
				a.wakePlayerControls(now)
				a.switchPlayerSegmentByIndex(a.PlayerOverlay.Segment - 1)
			}
			if nextSegPressed && !c.ShortcutRepeated() && a.PlayerOverlay.Segment+1 < len(a.PlayerOverlay.Segments) {
				a.wakePlayerControls(now)
				a.switchPlayerSegmentByIndex(a.PlayerOverlay.Segment + 1)
			}
		}

		// Escape: close open popovers first, otherwise close the player overlay.
		if escPressed && !c.ShortcutRepeated() {
			if a.hasAnyPlayerPopoverOpen() {
				a.closePlayerPopovers()
				a.PlayerOverlay.focusCanvas = true
				a.wakePlayerControls(now)
			} else {
				a.closePlayerOverlay()
				return
			}
		}

		// Refresh snapshot after shortcuts so controls reflect the latest state in the same frame.
		if a.player != nil {
			snap = a.player.Snapshot(w, h)
			if snap.DurationSec > 0 && !a.player.Scrubbing() {
				a.PlayerOverlay.SeekNormalized = snap.PositionSec / snap.DurationSec
			}
		}

		anyPopover := a.hasAnyPlayerPopoverOpen()
		if !anyPopover && now.Sub(a.PlayerOverlay.LastActiveAt) >= overlayControlsAutoHideDelay {
			a.PlayerOverlay.ControlsHidden = true
		} else {
			a.PlayerOverlay.ControlsHidden = false
			if !anyPopover {
				c.After(overlayControlsAutoHideDelay - now.Sub(a.PlayerOverlay.LastActiveAt))
			}
		}

		modal.Children(func() {
			if !a.PlayerOverlay.Fullscreen {
				mediaBackdrop(c, "关闭播放（点击空白处）", fullW, fullH, a.closePlayerOverlay)
			}
			ui.Box(c).
				Label("播放层").
				HandleInput(func(ev ui.InputEvent) bool {
					if ev.Kind == ui.InputPointerMove || ev.Kind == ui.InputPointerDown {
						a.wakePlayerControls(c.Now())
					}
					return false
				}).
				Absolute().
				Top(panelY).
				Left(panelX).
				Size(w, h).
				Radius(radius).
				Shadow(0, 12, 40, 0, ui.RGBA(0, 0, 0, 0.35)).
				Background(ColorBlack).
				Clip().
				Children(func() {
					var canvas ui.Element
					hasCanvas := false
					// Full-window dark video surface or decoder fallback
					if a.PlayerOverlay.DecoderMissing {
						ui.Column(c).Absolute().Top(0).Left(0).Size(w, h).Justify(ui.Center).AlignItems(ui.Center).Padding(32).Children(func() {
							ui.Column(c).Width(min(float32(520), w-48)).Padding(24).Radius(playerPanelRadius).Background(ui.RGBA(24, 28, 36, 0.95)).Border(1, ColorDotYellow).AlignItems(ui.Center).Gap(12).Children(func() {
								reason := a.PlayerOverlay.MissingReason
								if reason == "" {
									reason = "当前系统缺少 AV1 / HEVC 硬件或系统解码扩展，无法在内置播放器解码该视频流。"
								}
								ui.Text(c, "解码器缺失提示："+reason).FontSize(14).FontWeight(600).TextColor(ColorWhite).MaxLines(3)
								if !a.PlayerOverlay.PreviewMode && a.PlayerOverlay.MediaPath != "" {
									if playerMenuRectButton(c, "external-link", "立即用系统播放器打开", "缺失解码器时用系统播放器打开", true, false).Clicked() {
										if err := a.backend.Desktop().OpenPath(a.PlayerOverlay.MediaPath); err != nil {
											a.showError(err)
										}
									}
								} else if a.PlayerOverlay.PreviewMode && a.PlayerOverlay.PreviewOnCache != nil {
									btnText, disabled := a.previewCacheButtonState()
									if playerMenuRectButton(c, "download", btnText, "缺失解码器时缓存到媒体库", !disabled, disabled).Clicked() && !disabled {
										a.triggerPreviewCache()
									}
									if a.PlayerOverlay.PreviewCacheError != "" {
										ui.Text(c, a.PlayerOverlay.PreviewCacheError).Label("临时预览缓存失败提示").FontSize(12).LineHeight(LineHeightCompact).MaxLines(2).TextColor(ui.RGBA(252, 165, 165, 1))
									}
								}
							})
						})
					} else if a.PlayerOverlay.LoadError != "" {
						ui.Column(c).Absolute().Top(0).Left(0).Size(w, h).Justify(ui.Center).AlignItems(ui.Center).Padding(32).Children(func() {
							if a.PlayerOverlay.PreviewMode {
								ui.Column(c).Width(min(float32(520), w-48)).Padding(24).Radius(playerPanelRadius).Background(ui.RGBA(24, 28, 36, 0.95)).Border(1, ui.RGBA(255, 255, 255, 0.16)).AlignItems(ui.Center).Gap(14).Children(func() {
									ui.Text(c, a.PlayerOverlay.LoadError).Label("临时预览错误说明").FontSize(14).LineHeight(LineHeightCompact).FontWeight(600).MaxLines(4).TextColor(ColorWhite)
									if a.PlayerOverlay.PreviewOnCache != nil {
										btnText, disabled := a.previewCacheButtonState()
										if playerMenuRectButton(c, "download", btnText, "预览失败缓存到媒体库", !disabled, disabled).Clicked() && !disabled {
											a.triggerPreviewCache()
										}
									}
									if a.PlayerOverlay.PreviewCacheError != "" {
										ui.Text(c, a.PlayerOverlay.PreviewCacheError).Label("临时预览缓存失败提示").FontSize(12).LineHeight(LineHeightCompact).MaxLines(2).TextColor(ui.RGBA(252, 165, 165, 1))
									}
								})
							} else {
								ui.Text(c, a.PlayerOverlay.LoadError).FontSize(14).FontWeight(600).MaxLines(3).TextColor(ColorError)
							}
						})
					} else {
						hasCanvas = true
						canvas = ui.Box(c).
							Label("播放画面").
							Focusable().
							HandleInput(func(ev ui.InputEvent) bool {
								switch ev.Kind {
								case ui.InputPointerDown:
									evNow := c.Now()
									a.wakePlayerControls(evNow)
									a.PlayerOverlay.focusCanvas = true
									if a.hasAnyPlayerPopoverOpen() {
										a.closePlayerPopovers()
										return true
									}
									switch ev.Button {
									case 0:
										if ev.Clicks == 2 {
											if ready {
												// Undo the single-click toggle from the first click of the double-click.
												a.togglePlayerPlay(evNow)
											}
											nextFS := !a.PlayerOverlay.Fullscreen
											a.setPlayerFullscreen(nextFS)
											if nextFS {
												a.showPlayerOSD(evNow, "全屏播放")
											} else {
												a.showPlayerOSD(evNow, "退出全屏")
											}
											return true
										}
										if ready && ev.Clicks == 1 {
											a.togglePlayerPlay(evNow)
											return true
										}
									case 1:
										if ready && snap.DurationSec > 0 {
											a.PlayerOverlay.rightMouseHeldPending = true
											a.PlayerOverlay.rightMouseHoldStart = evNow
											return true
										}
									}
								case ui.InputPointerUp:
									if ev.Button == 1 && (a.PlayerOverlay.rightMouseHeldPending || (a.PlayerOverlay.SpeedBoostActive && a.PlayerOverlay.speedBoostSource == "mouse")) {
										a.PlayerOverlay.rightMouseHeldPending = false
										a.PlayerOverlay.rightMouseHoldStart = time.Time{}
										if a.PlayerOverlay.SpeedBoostActive && a.PlayerOverlay.speedBoostSource == "mouse" {
											a.exitPlayerSpeedBoost()
										}
										return true
									}
								}
								return false
							}).
							Absolute().
							Top(0).
							Left(0).
							Size(w, h).
							Background(ColorBlack).
							Clip().
							Children(func() {
								if a.PlayerOverlay.Loading {
									ui.Column(c).Absolute().Top(0).Left(0).Size(w, h).Justify(ui.Center).AlignItems(ui.Center).Children(func() {
										ui.Spinner(c).Label("播放器加载中").Size(28, 28)
									})
								} else if a.player != nil {
									if bmp := a.player.Bitmap(); bmp != nil {
										fitMode := ui.Contain
										if a.PlayerOverlay.FitMode == playerFitCover {
											fitMode = ui.Cover
										}
										ui.Image(c, bmp).Size(w, h).Fit(fitMode)
									}
								}
								dmAlpha := float32(max(0.2, min(1.0, a.PlayerOverlay.DanmakuOpacity)))
								for _, dm := range snap.VisibleDanmaku {
									ui.Text(c, dm.Text).
										FontSize(dm.FontSize).
										Bold().
										TextColor(ui.RGBA(255, 255, 255, dmAlpha)).
										SingleLine().
										Absolute().
										Left(dm.X).
										Top(dm.Y)
								}
								if snap.ActiveSubtitle != "" {
									subBottom := float32(36)
									if !a.PlayerOverlay.ControlsHidden {
										subBottom = 96
										if len(a.PlayerOverlay.Chapters) > 0 {
											subBottom = 132
										}
									}
									ui.Row(c).FillWidth().Justify(ui.Center).Absolute().Bottom(subBottom).Left(0).Children(func() {
										ui.Text(c, snap.ActiveSubtitle).
											FontSize(15).
											Bold().
											TextColor(ColorWhite).
											Background(ui.RGBA(0, 0, 0, 0.72)).
											Padding(5, 12).
											Radius(playerBadgeRadius).
											SingleLine()
									})
								}
							})
					}

					// Top-center 3.0x speed-hold badge or brief keyboard OSD (visible even when controls auto-hide).
					osdTop := float32(18)
					if !a.PlayerOverlay.ControlsHidden {
						osdTop = 54
					}
					if a.PlayerOverlay.SpeedBoostActive {
						ui.Row(c).Absolute().Top(osdTop).Left(0).Right(0).Justify(ui.Center).Children(func() {
							ui.Row(c).
								Label("播放器三倍速提示").
								Padding(6, 14).
								Radius(playerControlRadius).
								Background(ui.RGBA(14, 18, 26, 0.88)).
								Border(1, ColorAccent.Alpha(0.85)).
								AlignItems(ui.Center).
								Gap(6).
								Children(func() {
									DrawIcon(c, "fast-forward", 14, ui.RGBA(147, 197, 253, 1), 2.0)
									ui.Text(c, "3.0x 倍速播放中").FontSize(12).FontWeight(600).TextColor(ColorWhite).SingleLine()
								})
						})
					} else if a.PlayerOverlay.osdText != "" && now.Before(a.PlayerOverlay.osdUntil) {
						c.After(a.PlayerOverlay.osdUntil.Sub(now))
						ui.Row(c).Absolute().Top(osdTop).Left(0).Right(0).Justify(ui.Center).Children(func() {
							ui.Box(c).
								Label("播放器状态提示").
								Padding(5, 12).
								Radius(playerControlRadius).
								Background(ui.RGBA(14, 18, 26, 0.84)).
								Border(1, ui.RGBA(255, 255, 255, 0.18)).
								Children(func() {
									ui.Text(c, a.PlayerOverlay.osdText).FontSize(12).FontWeight(600).TextColor(ColorWhite).SingleLine()
								})
						})
					}

					// Transparent immersive controls (auto-hide after 2s of inactivity unless a popover is open).
					if !a.PlayerOverlay.ControlsHidden {
						// Minimal top gradient bar: Title + segment/preview tag on left; ONLY preview cache CTA (if PreviewMode) & Close on right.
						ui.Row(c).
							Label("播放器顶栏").
							Absolute().
							Top(0).
							Left(0).
							Right(0).
							Padding(14, 18, 20, 18).
							LinearGradient(ui.LinearGradient{
								Angle: 180,
								Stops: []ui.GradientStop{
									{Color: ui.RGBA(0, 0, 0, 0.78), At: 0.0},
									{Color: ui.RGBA(0, 0, 0, 0.36), At: 0.58},
									{Color: ui.RGBA(0, 0, 0, 0.0), At: 1.0},
								},
							}).
							AlignItems(ui.Center).
							Justify(ui.SpaceBetween).
							Gap(12).
							Children(func() {
								ui.Row(c).Shrink(1).AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
									ui.Text(c, a.PlayerOverlay.Title).
										FontSize(14).
										FontWeight(600).
										TextColor(ColorWhite).
										Shrink(1).
										SingleLine()
									if segBadge := a.playerTopSegmentBadgeText(w >= 860); segBadge != "" {
										ui.Box(c).
											Label("播放器当前分段提示").
											Shrink(0).
											Padding(3, 8).
											Radius(playerBadgeRadius).
											Background(ui.RGBA(255, 255, 255, 0.14)).
											Border(1, ui.RGBA(255, 255, 255, 0.18)).
											Children(func() {
												ui.Text(c, segBadge).FontSize(11).FontWeight(600).TextColor(ColorWhite).SingleLine()
											})
									}
									if a.PlayerOverlay.PreviewMode {
										ui.Box(c).
											Label("临时预览标记").
											Shrink(0).
											Padding(3, 8).
											Radius(playerBadgeRadius).
											Background(ui.RGBA(14, 34, 68, 0.80)).
											Border(1, ui.RGBA(138, 180, 248, 0.65)).
											Children(func() {
												ui.Text(c, "临时预览").FontSize(11).FontWeight(600).TextColor(ColorWhite).SingleLine()
											})
									}
								})
								ui.Row(c).Shrink(0).Gap(8).AlignItems(ui.Center).Children(func() {
									if a.PlayerOverlay.PreviewMode && a.PlayerOverlay.PreviewOnCache != nil {
										btnText, disabled := a.previewCacheButtonState()
										bg := ColorAccent
										border := ui.RGBA(255, 255, 255, 0.24)
										if disabled {
											bg = ui.RGBA(255, 255, 255, 0.16)
										}
										cacheBtn := ui.ButtonBase(c).
											Label("临时预览缓存到媒体库").
											Shrink(0).
											Height(32).
											Radius(playerControlRadius).
											Padding(0, 12).
											Background(bg).
											Border(1, border).
											Center().
											Disabled(disabled)
										if !disabled && cacheBtn.Hovered() {
											cacheBtn.Background(ColorAccentHover).Border(1, ColorWhite)
										}
										cacheBtn.Children(func() {
											ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
												DrawIcon(c, "download", 14, ColorWhite, 1.9)
												ui.Text(c, btnText).FontSize(12).FontWeight(600).TextColor(ColorWhite).SingleLine()
											})
										})
										if cacheBtn.Clicked() && !disabled {
											a.wakePlayerControls(now)
											a.triggerPreviewCache()
										}
									}
									if playerRectIconButton(c, "close", "关闭播放", "关闭播放（Esc）", false, false, true, 34).Clicked() {
										a.closePlayerOverlay()
									}
								})
							})

						if a.PlayerOverlay.PreviewMode && a.PlayerOverlay.PreviewCacheError != "" && a.PlayerOverlay.LoadError == "" && !a.PlayerOverlay.DecoderMissing {
							ui.Row(c).Absolute().Top(58).Left(20).Right(20).Justify(ui.Center).Children(func() {
								ui.Box(c).
									Label("临时预览缓存失败提示").
									MaxWidth(min(float32(520), w-40)).
									Padding(8, 14).
									Radius(playerControlRadius).
									Background(ui.RGBA(127, 29, 29, 0.92)).
									Border(1, ui.RGBA(252, 165, 165, 0.55)).
									Children(func() {
										ui.Text(c, a.PlayerOverlay.PreviewCacheError).FontSize(12).LineHeight(LineHeightCompact).FontWeight(600).TextColor(ColorWhite).MaxLines(2)
									})
							})
						}

						// Upward popovers anchored cleanly above the bottom immersive control dock.
						popoverBottom := float32(82)
						if len(a.PlayerOverlay.Chapters) > 0 {
							popoverBottom = 116
						}
						a.renderPlayerPopovers(c, w, h, popoverBottom, now, snap, ready)

						// Bottom full-width transparent immersive control dock.
						a.renderPlayerBottomBar(c, w, now, snap, ready)
					}

					// Apply deferred canvas focus in the same frame so opening the player,
					// dismissing a popover, or releasing a pointer drag on the seek bar
					// immediately returns keyboard focus to the video surface.
					if a.PlayerOverlay.focusCanvas && hasCanvas {
						a.PlayerOverlay.focusCanvas = false
						canvas.Focus()
					}
				})
		})
	})
}

func (a *App) renderPlayerPopovers(c *ui.Context, w, h, popoverBottom float32, now time.Time, snap player.StateSnapshot, ready bool) {
	panelBg := ui.RGBA(18, 22, 28, 0.95)
	panelBorder := ui.RGBA(255, 255, 255, 0.16)
	maxPopoverH := max(float32(180), h-popoverBottom-24)

	// 1. Segments / Parts Picker Popover
	if a.PlayerOverlay.SegmentsMenuOpen && len(a.PlayerOverlay.Segments) > 1 {
		panelW := min(float32(360), max(float32(260), w-32))
		headerTitle := fmt.Sprintf("分段列表（共 %d 段）", len(a.PlayerOverlay.Segments))
		if a.PlayerOverlay.SegmentKind == "part" {
			headerTitle = fmt.Sprintf("选集列表（共 %d P）", len(a.PlayerOverlay.Segments))
		} else if a.PlayerOverlay.SegmentKind == "live" {
			headerTitle = fmt.Sprintf("直播录制分段（共 %d 段）", len(a.PlayerOverlay.Segments))
		}
		ui.Column(c).
			Label("播放器选集面板").
			Absolute().
			Bottom(popoverBottom).
			Right(16).
			Width(panelW).
			Padding(14).
			Radius(playerPanelRadius).
			Background(panelBg).
			Border(1, panelBorder).
			Shadow(0, 8, 28, 0, ui.RGBA(0, 0, 0, 0.45)).
			Gap(10).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
					ui.Text(c, headerTitle).FontSize(13).FontWeight(600).TextColor(ColorWhite).SingleLine()
					ui.Row(c).Gap(6).Shrink(0).Children(func() {
						if playerMenuRectButton(c, "", "上一段", "上一段", false, a.PlayerOverlay.Segment <= 0).Clicked() {
							a.wakePlayerControls(now)
							a.PlayerOverlay.focusCanvas = true
							a.switchPlayerSegmentByIndex(a.PlayerOverlay.Segment - 1)
						}
						if playerMenuRectButton(c, "", "下一段", "下一段", false, a.PlayerOverlay.Segment+1 >= len(a.PlayerOverlay.Segments)).Clicked() {
							a.wakePlayerControls(now)
							a.PlayerOverlay.focusCanvas = true
							a.switchPlayerSegmentByIndex(a.PlayerOverlay.Segment + 1)
						}
					})
				})
				listMaxH := min(float32(280), max(float32(120), maxPopoverH-76))
				ui.Scroll(c).FillWidth().MaxHeight(listMaxH).ClipX().Children(func() {
					ui.Column(c).FillWidth().Gap(4).ClipX().Children(func() {
						for i := range a.PlayerOverlay.Segments {
							idx := i
							var seg PlayerSegmentItem
							if idx < len(a.PlayerOverlay.SegmentItems) {
								seg = a.PlayerOverlay.SegmentItems[idx]
							} else {
								seg = PlayerSegmentItem{
									File:   a.PlayerOverlay.Segments[idx],
									Number: idx + 1,
									Label:  fmt.Sprintf("第 %d 段", idx+1),
									Title:  fmt.Sprintf("分段 %d", idx+1),
								}
							}
							isCurrent := idx == a.PlayerOverlay.Segment
							rowBtn := ui.ButtonBase(c).
								Label(fmt.Sprintf("选择分段 %d", idx+1)).
								FillWidth().
								Padding(8, 10).
								Radius(playerControlRadius).
								Justify(ui.Start).
								ClipX()
							switch {
							case isCurrent:
								rowBtn.Background(ColorAccent.Alpha(0.26)).Border(1, ColorAccent.Alpha(0.80))
							case rowBtn.Hovered():
								rowBtn.Background(ui.RGBA(255, 255, 255, 0.10)).Border(1, ui.RGBA(255, 255, 255, 0.14))
							default:
								rowBtn.Background(ui.RGBA(255, 255, 255, 0.04)).Border(1, ui.RGBA(255, 255, 255, 0.06))
							}
							rowBtn.Children(func() {
								ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
									ui.Row(c).Grow(1).Shrink(1).AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
										badgeBg := ui.RGBA(255, 255, 255, 0.12)
										if isCurrent {
											badgeBg = ColorAccent
										}
										ui.Box(c).Shrink(0).Padding(2, 6).Radius(playerBadgeRadius).Background(badgeBg).Children(func() {
											ui.Text(c, seg.Label).FontSize(11).FontWeight(600).TextColor(ColorWhite).SingleLine()
										})
										ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
											ui.Text(c, seg.Title).FontSize(12).FontWeight(600).TextColor(ColorWhite).SingleLine()
											subMeta := seg.Spec
											if seg.Bytes > 0 {
												sizeStr := FormatBytes(seg.Bytes)
												if subMeta != "" {
													subMeta += " · " + sizeStr
												} else {
													subMeta = sizeStr
												}
											}
											if subMeta != "" {
												ui.Text(c, subMeta).FontSize(11).TextColor(ui.RGBA(255, 255, 255, 0.65)).SingleLine()
											}
										})
									})
									ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(6).Children(func() {
										if isCurrent {
											ui.Text(c, "播放中").FontSize(11).FontWeight(600).TextColor(ui.RGBA(147, 197, 253, 1)).SingleLine()
										}
										if seg.DurationSec > 0 {
											ui.Text(c, FormatDuration(seg.DurationSec)).FontSize(11).TextColor(ui.RGBA(255, 255, 255, 0.72)).SingleLine()
										}
									})
								})
							})
							if rowBtn.Clicked() {
								a.wakePlayerControls(now)
								a.PlayerOverlay.focusCanvas = true
								if !isCurrent {
									a.switchPlayerSegmentByIndex(idx)
								} else {
									a.PlayerOverlay.SegmentsMenuOpen = false
								}
							}
						}
					})
				})
			})
	}

	// 2. Playback Speed Popover
	if a.PlayerOverlay.SpeedMenuOpen {
		curRate := a.effectiveBasePlaybackRate()
		ui.Column(c).
			Label("播放器倍速面板").
			Absolute().
			Bottom(popoverBottom).
			Right(16).
			Width(168).
			Padding(10).
			Radius(playerPanelRadius).
			Background(panelBg).
			Border(1, panelBorder).
			Shadow(0, 8, 28, 0, ui.RGBA(0, 0, 0, 0.45)).
			Gap(4).
			ClipX().
			Children(func() {
				ui.Text(c, "播放倍速").FontSize(12).FontWeight(600).TextColor(ui.RGBA(255, 255, 255, 0.72)).Padding(2, 6).SingleLine()
				for _, r := range playerSpeedChoices {
					rate := r
					labelText := formatPlaybackSpeed(rate)
					selected := samePlaybackSpeed(curRate, rate)
					btn := ui.ButtonBase(c).
						Label("倍速 "+labelText).
						FillWidth().
						Padding(6, 10).
						Radius(playerControlRadius).
						Justify(ui.SpaceBetween).
						AlignItems(ui.Center).
						Disabled(!ready)
					switch {
					case selected:
						btn.Background(ColorAccent.Alpha(0.30)).Border(1, ColorAccent.Alpha(0.85))
					case btn.Hovered():
						btn.Background(ui.RGBA(255, 255, 255, 0.14))
					}
					btn.Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
							ui.Text(c, labelText).FontSize(12).FontWeight(600).TextColor(ColorWhite).SingleLine()
							if selected {
								ui.Text(c, "当前").FontSize(11).FontWeight(600).TextColor(ui.RGBA(147, 197, 253, 1)).SingleLine()
							}
						})
					})
					if btn.Clicked() && ready {
						a.wakePlayerControls(now)
						a.setPlayerSpeed(rate, true)
						a.showPlayerOSD(now, "倍速 "+labelText)
						a.PlayerOverlay.SpeedMenuOpen = false
						a.PlayerOverlay.focusCanvas = true
					}
				}
				ui.Box(c).FillWidth().Height(1).Background(ui.RGBA(255, 255, 255, 0.10))
				ui.Text(c, "长按 → 或右键临时 3.0x").FontSize(11).TextColor(ui.RGBA(255, 255, 255, 0.62)).Padding(2, 4).SingleLine()
			})
	}

	// 3. Quick Subtitle Popover
	if a.PlayerOverlay.SubtitleMenuOpen && len(a.PlayerOverlay.SubtitleOptions) > 1 {
		ui.Column(c).
			Label("播放器字幕面板").
			Absolute().
			Bottom(popoverBottom).
			Right(16).
			Width(196).
			Padding(10).
			Radius(playerPanelRadius).
			Background(panelBg).
			Border(1, panelBorder).
			Shadow(0, 8, 28, 0, ui.RGBA(0, 0, 0, 0.45)).
			Gap(4).
			ClipX().
			Children(func() {
				ui.Text(c, "选择字幕").FontSize(12).FontWeight(600).TextColor(ui.RGBA(255, 255, 255, 0.72)).Padding(2, 6).SingleLine()
				for _, opt := range a.PlayerOverlay.SubtitleOptions {
					choice := opt
					selected := a.PlayerOverlay.SubtitleLang == choice
					btn := ui.ButtonBase(c).
						Label("快捷字幕："+choice).
						FillWidth().
						Padding(6, 10).
						Radius(playerControlRadius)
					switch {
					case selected:
						btn.Background(ColorAccent.Alpha(0.30)).Border(1, ColorAccent.Alpha(0.85))
					case btn.Hovered():
						btn.Background(ui.RGBA(255, 255, 255, 0.14))
					}
					btn.Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
							ui.Text(c, choice).FontSize(12).FontWeight(600).TextColor(ColorWhite).SingleLine()
							if selected {
								ui.Text(c, "当前").FontSize(11).FontWeight(600).TextColor(ui.RGBA(147, 197, 253, 1)).SingleLine()
							}
						})
					})
					if btn.Clicked() {
						a.wakePlayerControls(now)
						a.PlayerOverlay.SubtitleLang = choice
						a.applyAndPersistPlayerPrefs()
						if choice == "关闭" {
							a.showPlayerOSD(now, "字幕已关闭")
						} else {
							a.showPlayerOSD(now, "字幕："+choice)
						}
						a.PlayerOverlay.SubtitleMenuOpen = false
						a.PlayerOverlay.focusCanvas = true
					}
				}
			})
	}

	// 4. Volume Popover
	if a.PlayerOverlay.VolumeMenuOpen {
		volW := min(float32(248), max(float32(200), w-32))
		ui.Column(c).
			Label("播放器音量面板").
			Absolute().
			Bottom(popoverBottom).
			Right(16).
			Width(volW).
			Padding(14).
			Radius(playerPanelRadius).
			Background(panelBg).
			Border(1, panelBorder).
			Shadow(0, 8, 28, 0, ui.RGBA(0, 0, 0, 0.45)).
			Gap(10).
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
					ui.Text(c, "音量").FontSize(13).FontWeight(600).TextColor(ColorWhite).SingleLine()
					ui.Text(c, fmt.Sprintf("%.0f%%", a.PlayerOverlay.Volume*100)).FontSize(12).FontWeight(600).TextColor(ui.RGBA(255, 255, 255, 0.80)).SingleLine()
				})
				volSlider := ui.Slider(c, &a.PlayerOverlay.Volume, 0, 1).Label("播放器音量调节").FillWidth()
				_, volHeld := volSlider.PressedButton()
				switch {
				case volSlider.Changed() && volHeld:
					a.PlayerOverlay.volumeScrubbing = true
					a.wakePlayerControls(now)
					a.applyPlayerVolume(a.PlayerOverlay.Volume, false)
				case volSlider.Changed() || (a.PlayerOverlay.volumeScrubbing && !volHeld):
					a.PlayerOverlay.volumeScrubbing = false
					a.wakePlayerControls(now)
					a.applyPlayerVolume(a.PlayerOverlay.Volume, false)
					a.persistPlayerVolume()
				}
				muted := snap.Muted
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
					ui.Text(c, "静音（M）").FontSize(12).TextColor(ColorWhite).SingleLine()
					if ui.Switch(c, &muted).Label("播放器静音").Changed() {
						a.wakePlayerControls(now)
						a.applyPlayerVolume(a.PlayerOverlay.Volume, muted)
						a.persistPlayerVolume()
					}
				})
			})
	}

	// 5. Bottom-anchored More Options Popover ("⋯")
	if a.PlayerOverlay.MoreMenuOpen {
		moreW := min(float32(348), max(float32(280), w-32))
		ui.Column(c).
			Label("播放器更多面板").
			Absolute().
			Bottom(popoverBottom).
			Right(16).
			Width(moreW).
			Padding(14).
			Radius(playerPanelRadius).
			Background(panelBg).
			Border(1, panelBorder).
			Shadow(0, 8, 28, 0, ui.RGBA(0, 0, 0, 0.45)).
			ClipX().
			Children(func() {
				ui.Scroll(c).FillWidth().MaxHeight(maxPopoverH - 28).ClipX().Children(func() {
					ui.Column(c).FillWidth().Gap(8).ClipX().Children(func() {
						danmakuMissing := snap.DanmakuCount == 0
						subtitlesMissing := len(a.PlayerOverlay.SubtitleOptions) <= 1

						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
							ui.Text(c, "弹幕").FontSize(13).FontWeight(600).TextColor(ColorWhite).SingleLine()
							if ui.Switch(c, &a.PlayerOverlay.DanmakuEnabled).Label("弹幕开关").Disabled(danmakuMissing).Changed() {
								a.wakePlayerControls(now)
								a.applyAndPersistPlayerPrefs()
							}
						})
						if danmakuMissing {
							ui.Text(c, "此文件没有可用的弹幕").Label("弹幕不可用说明").FontSize(11).TextColor(ui.RGBA(255, 255, 255, 0.65))
						}
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
							ui.Text(c, "弹幕透明度").FontSize(12).TextColor(ColorWhite).SingleLine()
							opSlider := ui.Slider(c, &a.PlayerOverlay.DanmakuOpacity, 0.2, 1.0).Label("弹幕透明度").Width(140).Disabled(danmakuMissing)
							_, opHeld := opSlider.PressedButton()
							switch {
							case opSlider.Changed() && opHeld:
								a.PlayerOverlay.opacityScrubbing = true
								a.wakePlayerControls(now)
								a.applyPlayerPrefs()
							case opSlider.Changed() || (a.PlayerOverlay.opacityScrubbing && !opHeld):
								a.PlayerOverlay.opacityScrubbing = false
								a.wakePlayerControls(now)
								a.applyAndPersistPlayerPrefs()
							}
						})
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
							ui.Text(c, "显示区域").FontSize(12).TextColor(ColorWhite).SingleLine()
							areaLabel := playerAreaLabel(a.PlayerOverlay.DanmakuArea)
							if ui.Select(c, &areaLabel, playerAreaLabels).Label("弹幕显示区域").Disabled(danmakuMissing).Changed() {
								a.PlayerOverlay.DanmakuArea = playerAreaValue(areaLabel)
								a.wakePlayerControls(now)
								a.applyAndPersistPlayerPrefs()
							}
						})
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
							ui.Text(c, "弹幕密度").FontSize(12).TextColor(ColorWhite).SingleLine()
							if ui.Select(c, &a.PlayerOverlay.DanmakuDensity, []string{"低", "中", "高", "不限"}).Label("弹幕密度选择").Disabled(danmakuMissing).Changed() {
								a.wakePlayerControls(now)
								a.applyAndPersistPlayerPrefs()
							}
						})
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
							ui.Text(c, "字幕").FontSize(12).TextColor(ColorWhite).SingleLine()
							if ui.Select(c, &a.PlayerOverlay.SubtitleLang, a.PlayerOverlay.SubtitleOptions).Label("字幕语言选择").Disabled(subtitlesMissing).Changed() {
								a.wakePlayerControls(now)
								a.applyAndPersistPlayerPrefs()
							}
						})
						if subtitlesMissing {
							ui.Text(c, "此文件没有可用的字幕").Label("字幕不可用说明").FontSize(11).TextColor(ui.RGBA(255, 255, 255, 0.65))
						}

						ui.Box(c).FillWidth().Height(1).Background(ui.RGBA(255, 255, 255, 0.10))

						// Playback end / loop mode
						curLoop := uistate.NormalizePlayerLoopMode(a.PlayerOverlay.LoopMode)
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Children(func() {
							ui.Text(c, "播完动作").FontSize(12).TextColor(ColorWhite).SingleLine()
							ui.Row(c).Gap(4).Wrap().Children(func() {
								loopOpts := []struct{ key, text string }{
									{uistate.PlayerLoopOff, "暂停"},
									{uistate.PlayerLoopSingle, "单集循环"},
								}
								if len(a.PlayerOverlay.Segments) > 1 {
									loopOpts = append(loopOpts, struct{ key, text string }{uistate.PlayerLoopAutoNext, "自动连播"})
								}
								for _, opt := range loopOpts {
									o := opt
									if playerMenuRectButton(c, "", o.text, "播放器循环模式："+o.text, curLoop == o.key, false).Clicked() {
										a.wakePlayerControls(now)
										a.setPlayerLoopMode(o.key, true)
										a.showPlayerOSD(now, playerLoopModeLabel(o.key))
									}
								}
							})
						})

						// Video aspect / fit mode
						curFit := a.PlayerOverlay.FitMode
						if curFit != playerFitCover {
							curFit = playerFitContain
						}
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Children(func() {
							ui.Text(c, "画面比例").FontSize(12).TextColor(ColorWhite).SingleLine()
							ui.Row(c).Gap(4).Children(func() {
								if playerMenuRectButton(c, "", "适应画面", "播放器画面比例：适应画面", curFit == playerFitContain, false).Clicked() {
									a.wakePlayerControls(now)
									a.PlayerOverlay.FitMode = playerFitContain
									a.showPlayerOSD(now, "画面：适应窗口")
								}
								if playerMenuRectButton(c, "", "铺满裁切", "播放器画面比例：铺满裁切", curFit == playerFitCover, false).Clicked() {
									a.wakePlayerControls(now)
									a.PlayerOverlay.FitMode = playerFitCover
									a.showPlayerOSD(now, "画面：铺满裁切")
								}
							})
						})

						if len(a.PlayerOverlay.Segments) > 1 {
							ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(6).Children(func() {
								segSummary := fmt.Sprintf("第 %d / %d 段", a.PlayerOverlay.Segment+1, len(a.PlayerOverlay.Segments))
								if a.PlayerOverlay.SegmentKind == "part" {
									segSummary = fmt.Sprintf("第 %d / %d P", a.PlayerOverlay.Segment+1, len(a.PlayerOverlay.Segments))
								}
								ui.Text(c, segSummary).FontSize(12).FontWeight(600).TextColor(ColorWhite).SingleLine()
								ui.Row(c).Gap(6).Children(func() {
									if playerMenuRectButton(c, "", "上一段", "上一段", false, a.PlayerOverlay.Segment <= 0).Clicked() {
										a.wakePlayerControls(now)
										a.switchPlayerSegmentByIndex(a.PlayerOverlay.Segment - 1)
									}
									if playerMenuRectButton(c, "", "下一段", "下一段", false, a.PlayerOverlay.Segment+1 >= len(a.PlayerOverlay.Segments)).Clicked() {
										a.wakePlayerControls(now)
										a.switchPlayerSegmentByIndex(a.PlayerOverlay.Segment + 1)
									}
								})
							})
						}

						if mediaInfo := a.playerMediaInfoSummary(snap); mediaInfo != "" {
							ui.Text(c, mediaInfo).
								Label("播放器媒体信息").
								FontSize(11).
								LineHeight(LineHeightCompact).
								TextColor(ui.RGBA(255, 255, 255, 0.65)).
								MaxLines(2)
						}

						canOpenLibraryFile := !a.PlayerOverlay.PreviewMode && a.PlayerOverlay.MediaPath != ""
						canRevealLibrary := !a.PlayerOverlay.PreviewMode && a.PlayerOverlay.ItemKey != ""
						if canRevealLibrary || canOpenLibraryFile {
							ui.Row(c).FillWidth().Padding(2, 0, 0, 0).Gap(8).Wrap().Children(func() {
								if canRevealLibrary {
									if playerMenuRectButton(c, "folder", "在文件夹中显示", "播放层打开文件夹", false, false).Clicked() {
										a.wakePlayerControls(now)
										if err := a.backend.OpenItemFolder(a.PlayerOverlay.ItemKey); err != nil {
											a.showError(err)
										}
									}
								}
								if canOpenLibraryFile {
									if playerMenuRectButton(c, "external-link", "用系统播放器打开", "用系统播放器打开", false, false).Clicked() {
										a.wakePlayerControls(now)
										if err := a.backend.Desktop().OpenPath(a.PlayerOverlay.MediaPath); err != nil {
											a.showError(err)
										}
									}
								}
							})
						}

						ui.Text(c, "快捷键：空格 播放 · ←/→ 快退快进 · 长按 → 3x · ↑/↓ 音量 · M 静音 · F 全屏").
							FontSize(11).
							LineHeight(LineHeightCompact).
							TextColor(ui.RGBA(255, 255, 255, 0.52)).
							MaxLines(2)
					})
				})
			})
	}
}

func (a *App) playerMediaInfoSummary(snap player.StateSnapshot) string {
	var parts []string
	if snap.Width > 0 && snap.Height > 0 {
		parts = append(parts, fmt.Sprintf("%d×%d", snap.Width, snap.Height))
	}
	if seg, ok := a.activePlayerSegmentItem(); ok && seg.Spec != "" {
		parts = append(parts, seg.Spec)
	}
	parts = append(parts, "倍速 "+formatPlaybackSpeed(a.effectiveBasePlaybackRate()))
	if snap.DanmakuCount > 0 {
		parts = append(parts, fmt.Sprintf("弹幕 %d 条", snap.DanmakuCount))
	}
	if len(parts) == 0 {
		return ""
	}
	return "媒体信息：" + strings.Join(parts, " · ")
}

func (a *App) renderPlayerBottomBar(c *ui.Context, w float32, now time.Time, snap player.StateSnapshot, ready bool) {
	compact := w < 700
	gap := float32(4)
	if compact {
		gap = 3
	}

	ui.Column(c).
		Label("播放器底部控制栏").
		Absolute().
		Bottom(0).
		Left(0).
		Right(0).
		Padding(26, 16, 12, 16).
		LinearGradient(ui.LinearGradient{
			Angle: 180,
			Stops: []ui.GradientStop{
				{Color: ui.RGBA(0, 0, 0, 0.0), At: 0.0},
				{Color: ui.RGBA(0, 0, 0, 0.44), At: 0.34},
				{Color: ui.RGBA(0, 0, 0, 0.78), At: 0.74},
				{Color: ui.RGBA(0, 0, 0, 0.90), At: 1.0},
			},
		}).
		Gap(6).
		ClipX().
		Children(func() {
			// Chapters strip sits cleanly above the full-width seek bar.
			if len(a.PlayerOverlay.Chapters) > 0 {
				ui.Row(c).
					Label("播放器章节栏").
					FillWidth().
					AlignItems(ui.Center).
					Gap(6).
					ClipX().
					Children(func() {
						for i, ch := range a.PlayerOverlay.Chapters {
							chapter := ch
							active := snap.PositionSec >= float64(chapter.FromSec) && snap.PositionSec < float64(chapter.ToSec)
							bg := ui.RGBA(255, 255, 255, 0.12)
							border := ui.RGBA(255, 255, 255, 0.18)
							if active {
								bg = ColorAccent
								border = ColorAccent
							}
							btn := ui.ButtonBase(c).
								Label(fmt.Sprintf("章节跳转：%d", i+1)).
								Shrink(0).
								Padding(4, 9).
								Radius(playerBadgeRadius).
								Background(bg).
								Border(1, border).
								Disabled(!ready)
							if !active && ready && btn.Hovered() {
								btn.Background(ui.RGBA(255, 255, 255, 0.22))
							}
							btn.Children(func() {
								ui.Text(c, fmt.Sprintf("%s %s", FormatDuration(chapter.FromSec), chapter.Title)).
									FontSize(11).
									FontWeight(600).
									TextColor(ColorWhite).
									SingleLine()
							})
							if btn.Clicked() && ready {
								a.wakePlayerControls(now)
								a.PlayerOverlay.focusCanvas = true
								target := float64(chapter.FromSec)
								if snap.DurationSec > 0 && target > snap.DurationSec {
									target = snap.DurationSec
								}
								_ = a.player.Seek(target)
								if snap.DurationSec > 0 {
									a.PlayerOverlay.SeekNormalized = target / snap.DurationSec
								}
							}
						}
					})
			}

			// Full-width seek bar spanning directly above the transport controls row.
			// Dragging shows key-frame previews with the audio held; release commits Seek.
			seekBar := ui.Slider(c, &a.PlayerOverlay.SeekNormalized, 0, 1).Label("播放进度条").FillWidth()
			durSec := snap.DurationSec
			if durSec <= 0 {
				durSec = 10.0
			}
			target := durSec * a.PlayerOverlay.SeekNormalized
			_, held := seekBar.PressedButton()
			if held {
				a.PlayerOverlay.seekScrubbing = true
			}
			switch {
			case seekBar.Changed() && held && a.player != nil:
				a.wakePlayerControls(now)
				a.player.Preview(target)
			case a.player != nil && (seekBar.Changed() || a.player.Scrubbing() && !held):
				wasPointerScrub := (a.player.Scrubbing() || a.PlayerOverlay.seekScrubbing) && !held
				a.PlayerOverlay.seekScrubbing = false
				a.wakePlayerControls(now)
				_ = a.player.Seek(target)
				if wasPointerScrub {
					a.PlayerOverlay.focusCanvas = true
				}
			case a.PlayerOverlay.seekScrubbing && !held:
				a.PlayerOverlay.seekScrubbing = false
				a.PlayerOverlay.focusCanvas = true
			}

			// Bottom controls row: left transport + time, right segment/speed/danmaku/subtitle/volume/more/fullscreen.
			ui.Row(c).
				FillWidth().
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Gap(8).
				ClipX().
				Children(func() {
					// Left transport cluster
					ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(gap).Children(func() {
						if len(a.PlayerOverlay.Segments) > 1 {
							if playerRectIconButton(c, "skip-prev", "播放器上一段", "上一段（[）", false, a.PlayerOverlay.Segment <= 0, false, 32).Clicked() {
								a.wakePlayerControls(now)
								a.PlayerOverlay.focusCanvas = true
								a.switchPlayerSegmentByIndex(a.PlayerOverlay.Segment - 1)
							}
						}

						playIcon := "play"
						playTip := "播放（空格）"
						if snap.Playing {
							playIcon = "pause"
							playTip = "暂停（空格）"
						}
						if playerRectIconButton(c, playIcon, "播放器播放暂停", playTip, false, !ready, false, 34).Clicked() && a.player != nil {
							a.wakePlayerControls(now)
							a.PlayerOverlay.focusCanvas = true
							a.togglePlayerPlay(now)
						}

						if len(a.PlayerOverlay.Segments) > 1 {
							if playerRectIconButton(c, "skip-next", "播放器下一段", "下一段（]）", false, a.PlayerOverlay.Segment+1 >= len(a.PlayerOverlay.Segments), false, 32).Clicked() {
								a.wakePlayerControls(now)
								a.PlayerOverlay.focusCanvas = true
								a.switchPlayerSegmentByIndex(a.PlayerOverlay.Segment + 1)
							}
						}

						ui.Text(c, fmt.Sprintf("%s / %s", FormatDuration(int(snap.PositionSec)), FormatDuration(int(snap.DurationSec)))).
							Label("播放器时间").
							FontSize(12).
							FontWeight(600).
							TextColor(ui.RGBA(255, 255, 255, 0.92)).
							Padding(0, 4).
							SingleLine()
					})

					// Right utility & popover cluster (all rounded-rectangle controls)
					ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(gap).Children(func() {
						if len(a.PlayerOverlay.Segments) > 1 {
							segLabel := a.playerSegmentButtonText(compact)
							segIcon := "list"
							if compact {
								segIcon = ""
							}
							if playerRectTextButton(c, segIcon, segLabel, "播放器选集分段", "切换选集或直播分段", a.PlayerOverlay.SegmentsMenuOpen, false, true, compact).Clicked() {
								a.wakePlayerControls(now)
								nextOpen := !a.PlayerOverlay.SegmentsMenuOpen
								a.closePlayerPopovers()
								a.PlayerOverlay.SegmentsMenuOpen = nextOpen
								if !nextOpen {
									a.PlayerOverlay.focusCanvas = true
								}
							}
						}

						effRate := a.effectiveBasePlaybackRate()
						if a.PlayerOverlay.SpeedBoostActive {
							effRate = playerRightHoldBoostRate
						}
						speedText := formatPlaybackSpeed(effRate)
						speedActive := a.PlayerOverlay.SpeedMenuOpen || a.PlayerOverlay.SpeedBoostActive || !samePlaybackSpeed(effRate, 1.0)
						if playerRectTextButton(c, "", speedText, "播放器倍速", "播放倍速（长按 → 或右键临时 3.0x）", speedActive, !ready, true, compact).Clicked() {
							a.wakePlayerControls(now)
							nextOpen := !a.PlayerOverlay.SpeedMenuOpen
							a.closePlayerPopovers()
							a.PlayerOverlay.SpeedMenuOpen = nextOpen
							if !nextOpen {
								a.PlayerOverlay.focusCanvas = true
							}
						}

						if snap.DanmakuCount > 0 {
							dmText := "弹幕"
							if w < 560 {
								dmText = "弹"
							}
							if playerRectTextButton(c, "", dmText, "播放器弹幕快捷开关", "开关弹幕（D）", a.PlayerOverlay.DanmakuEnabled, false, false, compact).Clicked() {
								a.wakePlayerControls(now)
								a.PlayerOverlay.focusCanvas = true
								a.PlayerOverlay.DanmakuEnabled = !a.PlayerOverlay.DanmakuEnabled
								a.applyAndPersistPlayerPrefs()
								if a.PlayerOverlay.DanmakuEnabled {
									a.showPlayerOSD(now, "弹幕已开启")
								} else {
									a.showPlayerOSD(now, "弹幕已关闭")
								}
							}
						}

						if len(a.PlayerOverlay.SubtitleOptions) > 1 {
							subText := "字幕"
							if w < 560 {
								subText = "词"
							}
							subActive := a.PlayerOverlay.SubtitleMenuOpen || (a.PlayerOverlay.SubtitleLang != "" && a.PlayerOverlay.SubtitleLang != "关闭")
							if playerRectTextButton(c, "", subText, "播放器字幕快捷按钮", "切换字幕语言", subActive, false, false, compact).Clicked() {
								a.wakePlayerControls(now)
								nextOpen := !a.PlayerOverlay.SubtitleMenuOpen
								a.closePlayerPopovers()
								a.PlayerOverlay.SubtitleMenuOpen = nextOpen
								if !nextOpen {
									a.PlayerOverlay.focusCanvas = true
								}
							}
						}

						volIcon := "volume"
						volTip := fmt.Sprintf("音量 %.0f%%（M 静音）", a.PlayerOverlay.Volume*100)
						if snap.Muted || snap.Volume <= 0.01 {
							volIcon = "volume-mute"
							volTip = "已静音（点击调节或按 M 取消静音）"
						}
						if playerRectIconButton(c, volIcon, "播放器音量", volTip, a.PlayerOverlay.VolumeMenuOpen, false, false, 32).Clicked() {
							a.wakePlayerControls(now)
							nextOpen := !a.PlayerOverlay.VolumeMenuOpen
							a.closePlayerPopovers()
							a.PlayerOverlay.VolumeMenuOpen = nextOpen
							if !nextOpen {
								a.PlayerOverlay.focusCanvas = true
							}
						}

						if playerRectIconButton(c, "more", "播放器更多菜单", "更多播放选项", a.PlayerOverlay.MoreMenuOpen, false, false, 32).Clicked() {
							a.wakePlayerControls(now)
							nextOpen := !a.PlayerOverlay.MoreMenuOpen
							a.closePlayerPopovers()
							a.PlayerOverlay.MoreMenuOpen = nextOpen
							if !nextOpen {
								a.PlayerOverlay.focusCanvas = true
							}
						}

						fsIcon := "fullscreen"
						fsTip := "全屏播放（F）"
						if a.PlayerOverlay.Fullscreen {
							fsIcon = "fullscreen-exit"
							fsTip = "退出全屏（F）"
						}
						if playerRectIconButton(c, fsIcon, "播放器全屏", fsTip, a.PlayerOverlay.Fullscreen, false, false, 32).Clicked() {
							a.wakePlayerControls(now)
							a.PlayerOverlay.focusCanvas = true
							a.setPlayerFullscreen(!a.PlayerOverlay.Fullscreen)
						}
					})
				})
		})
}

func (a *App) applyPlayerPrefs() (areaFrac float64, density, lang string) {
	areaFrac = 0.5
	switch a.PlayerOverlay.DanmakuArea {
	case "quarter":
		areaFrac = 0.25
	case "full":
		areaFrac = 1.0
	}
	density = playerDensityValue(a.PlayerOverlay.DanmakuDensity)
	lang = a.PlayerOverlay.SubtitleLang
	if lang == "关闭" {
		lang = ""
	}
	if a.player == nil {
		return areaFrac, density, lang
	}
	a.player.SetDanmakuVisible(a.PlayerOverlay.DanmakuEnabled)
	a.player.SetDanmakuOpacity(a.PlayerOverlay.DanmakuOpacity)
	a.player.SetDanmakuArea(areaFrac)
	a.player.SetDanmakuDensity(density)
	a.player.SetSubtitleLang(lang)
	if a.PlayerOverlay.SpeedBoostActive {
		a.player.SetSpeed(playerRightHoldBoostRate)
	} else {
		a.player.SetSpeed(a.effectiveBasePlaybackRate())
	}
	return areaFrac, density, lang
}

func (a *App) applyAndPersistPlayerPrefs() {
	areaFrac, density, lang := a.applyPlayerPrefs()
	visible, opacity := a.PlayerOverlay.DanmakuEnabled, a.PlayerOverlay.DanmakuOpacity
	rate := a.effectiveBasePlaybackRate()
	loopMode := uistate.NormalizePlayerLoopMode(a.PlayerOverlay.LoopMode)
	if _, err := a.backend.MutateUIState(func(uiSt *uistate.State) {
		uiSt.Player.DanmakuVisible = visible
		uiSt.Player.DanmakuOpacity = opacity
		uiSt.Player.DanmakuArea = areaFrac
		uiSt.Player.DanmakuDensity = density
		uiSt.Player.SubtitleLang = lang
		uiSt.Player.PlaybackRate = rate
		uiSt.Player.LoopMode = loopMode
	}); err != nil {
		a.showError(err)
	}
}
