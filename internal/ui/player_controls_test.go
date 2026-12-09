package ui

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/player"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/uistate"
	"github.com/egoist/mygo/ui"
)

func buildSynthPlayerMP4(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	vBytes, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := download.BuildSyntheticAudioM4S(15)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	vPath := filepath.Join(dir, "v.m4s")
	aPath := filepath.Join(dir, "a.m4s")
	mp4Path := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(vPath, vBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aPath, aBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := download.MuxDASHFiles(vPath, aPath, mp4Path); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}
	raw, err := os.ReadFile(mp4Path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func seedMultiPAndLiveItems(t *testing.T, app *App) (multiP library.ItemMetadata, liveRec library.ItemMetadata) {
	t.Helper()
	be := app.backend.(*service.Backend)
	mp4Raw := buildSynthPlayerMP4(t)
	cacheRoot := be.Locations().DefaultCacheDir

	mpDir := filepath.Join(cacheRoot, "bilibili", "20001_synth", "BV1MultiPTest")
	if err := os.MkdirAll(mpDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"P01.mp4", "P02.mp4", "P03.mp4"} {
		if err := os.WriteFile(filepath.Join(mpDir, name), mp4Raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	multiP, err = be.LibraryStore().SaveItem(mpDir, library.ItemMetadata{
		Version:  1,
		ID:       "BV1MultiPTest",
		RawID:    "BV1MultiPTest",
		Site:     "bilibili",
		Kind:     "video",
		Status:   "complete",
		Title:    "多P合集演示视频",
		PubTs:    1710000100,
		CachedAt: "2026-03-01T12:00:00Z",
		Author:   library.ItemAuthor{Mid: 20001, Name: "技术频道_Alpha"},
		Media: []library.MediaFile{
			{Role: "video", Path: "P01.mp4", Duration: 120},
			{Role: "video", Path: "P02.mp4", Duration: 185},
			{Role: "video", Path: "P03.mp4", Duration: 240},
		},
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 1001, Title: "第一章：架构设计", Duration: 120, File: "P01.mp4", Audio: library.PartAudioInfo{Name: "Hi-Res 无损"}},
			{Page: 2, CID: 1002, Title: "第二章：播放引擎", Duration: 185, File: "P02.mp4"},
			{Page: 3, CID: 1003, Title: "第三章：快捷键体验", Duration: 240, File: "P03.mp4"},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem multiP: %v", err)
	}

	liveDir := filepath.Join(cacheRoot, "bilibili", "20001_synth", "live_9001_multiseg")
	if err := os.MkdirAll(liveDir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"seg01.mp4", "seg02.mp4", "seg03.mp4"} {
		if err := os.WriteFile(filepath.Join(liveDir, name), mp4Raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	liveRec, err = be.LibraryStore().SaveItem(liveDir, library.ItemMetadata{
		Version:  1,
		ID:       "live_9001_1710009999",
		RawID:    "9001",
		Site:     "bilibili",
		Kind:     "live",
		Status:   "complete",
		Title:    "周末架构直播录像",
		PubTs:    1710009999,
		CachedAt: "2026-03-02T12:00:00Z",
		Duration: 3600,
		Author:   library.ItemAuthor{Mid: 20001, Name: "技术频道_Alpha"},
		Media: []library.MediaFile{
			{Role: "live_segment", Path: "seg01.mp4", Duration: 1200, Bytes: 256 * 1024 * 1024},
			{Role: "live_segment", Path: "seg02.mp4", Duration: 1350, Bytes: 310 * 1024 * 1024},
			{Role: "live_segment", Path: "seg03.mp4", Duration: 1050, Bytes: 198 * 1024 * 1024},
		},
		Live: &library.LiveRecordingInfo{
			RoomID:      9001,
			Quality:     10000,
			QualityName: "原画",
			Codec:       "hevc",
			Segments: []library.LiveSegmentInfo{
				{File: "seg01.mp4", DurationSec: 1200, Bytes: 256 * 1024 * 1024, Quality: 10000, Codec: "hevc"},
				{File: "seg02.mp4", DurationSec: 1350, Bytes: 310 * 1024 * 1024, Quality: 10000, Codec: "hevc"},
				{File: "seg03.mp4", DurationSec: 1050, Bytes: 198 * 1024 * 1024, Quality: 10000, Codec: "hevc"},
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem liveRec: %v", err)
	}
	return multiP, liveRec
}

func setupSynthPlayerOverlay(t *testing.T, app *App, dur time.Duration) {
	t.Helper()
	if app.player != nil {
		_ = app.player.Close()
	}
	sink := player.NewNullAudioSink()
	fixedNow := time.Unix(1_700_000_000, 0)
	sink.NowFunc = func() time.Time { return fixedNow }
	app.player = player.NewController(player.Options{
		AudioSink:      sink,
		Volume:         app.PlayerOverlay.Volume,
		PlaybackRate:   app.effectiveBasePlaybackRate(),
		DanmakuVisible: app.PlayerOverlay.DanmakuEnabled,
		DanmakuOpacity: app.PlayerOverlay.DanmakuOpacity,
		DanmakuArea:    0.5,
		DanmakuDensity: playerDensityValue(app.PlayerOverlay.DanmakuDensity),
	})
	if err := app.player.LoadDecoder("synth.mp4", player.NewSynthDecoder(320, 180, dur, 30)); err != nil {
		t.Fatalf("LoadDecoder: %v", err)
	}
	app.PlayerOverlay.Open = true
	app.PlayerOverlay.Loading = false
	app.PlayerOverlay.LoadError = ""
	app.PlayerOverlay.DecoderMissing = false
	app.PlayerOverlay.Title = "合成测试视频"
	app.PlayerOverlay.MediaPath = "synth.mp4"
	app.PlayerOverlay.ControlsHidden = false
	app.PlayerOverlay.LastActiveAt = time.Time{}
}

func TestPlayerMoreMenuMovedToBottomToolbarAndPopoversAnchorUpward(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	setupSynthPlayerOverlay(t, app, 30*time.Second)

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	panelRect, okP := tt.Find("播放层")
	topBarRect, okTop := tt.Find("播放器顶栏")
	bottomBarRect, okBot := tt.Find("播放器底部控制栏")
	closeRect, okClose := tt.Find("关闭播放")
	moreRect, okMore := tt.Find("播放器更多菜单")
	volRect, okVol := tt.Find("播放器音量")
	fsRect, okFS := tt.Find("播放器全屏")
	if !okP || !okTop || !okBot || !okClose || !okMore || !okVol || !okFS {
		t.Fatalf("missing core player layout elements: panel=%v top=%v bot=%v close=%v more=%v vol=%v fs=%v",
			okP, okTop, okBot, okClose, okMore, okVol, okFS)
	}

	// Close button sits in the top bar; More menu button sits on the same bottom row as Volume & Fullscreen.
	if closeRect.Y > topBarRect.Y+topBarRect.H {
		t.Fatalf("close button not in top bar: close=%+v top=%+v", closeRect, topBarRect)
	}
	if moreRect.Y < bottomBarRect.Y || moreRect.Y < panelRect.Y+panelRect.H*0.75 {
		t.Fatalf("more menu button still near top instead of bottom toolbar: more=%+v bottomBar=%+v panel=%+v", moreRect, bottomBarRect, panelRect)
	}
	if diff := moreRect.Y - fsRect.Y; diff < -3 || diff > 3 {
		t.Fatalf("more menu button not aligned with fullscreen button on bottom row: more=%+v fs=%+v", moreRect, fsRect)
	}
	if diff := moreRect.Y - volRect.Y; diff < -3 || diff > 3 {
		t.Fatalf("more menu button not aligned with volume button on bottom row: more=%+v vol=%+v", moreRect, volRect)
	}

	// Opening More menu anchors upward above the bottom buttons; opening Speed closes More (mutually exclusive).
	if err := tt.Click("播放器更多菜单"); err != nil {
		t.Fatal(err)
	}
	morePanel, okMP := tt.Find("播放器更多面板")
	if !okMP {
		t.Fatal("more options panel did not open")
	}
	if morePanel.Y+morePanel.H > moreRect.Y+4 {
		t.Fatalf("more options panel overlapped bottom toolbar instead of opening upward: panel=%+v btn=%+v", morePanel, moreRect)
	}

	if err := tt.Click("播放器倍速"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tt.Find("播放器更多面板"); ok {
		t.Fatal("opening speed popover did not close more options popover")
	}
	speedPanel, okSP := tt.Find("播放器倍速面板")
	if !okSP || speedPanel.Y+speedPanel.H > moreRect.Y+4 {
		t.Fatalf("speed popover did not open upward above bottom bar: ok=%v panel=%+v btn=%+v", okSP, speedPanel, moreRect)
	}
}

func TestPlayerMultiPAndLiveRecordingSegmentsClearDisplayAndSwitching(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()
	multiP, liveRec := seedMultiPAndLiveItems(t, app)

	// Make async file-open callbacks apply synchronously inside Tester via a race-free channel.
	posted := make(chan func(), 32)
	app.dispatch = func(fn func()) { posted <- fn }
	drain := func() {
		deadline := time.After(15 * time.Second)
		for app.PlayerOverlay.Loading {
			select {
			case fn := <-posted:
				fn()
			case <-deadline:
				t.Fatal("timed out waiting for player segment load")
			}
		}
		for {
			select {
			case fn := <-posted:
				fn()
			default:
				return
			}
		}
	}

	// 1. Multi-P video
	app.OpenPlayerOverlay(multiP)
	drain()
	app.setPlayerSpeed(1.5, false)
	app.setPlayerFullscreen(true)

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	if !tt.HasText("P1/3") || !tt.HasText("选集 P1/3") {
		t.Fatalf("multi-P badge or bottom picker button missing clear P1/3 indicator")
	}
	if _, ok := tt.Find("播放器上一段"); !ok {
		t.Fatal("missing previous segment button")
	}
	if _, ok := tt.Find("播放器下一段"); !ok {
		t.Fatal("missing next segment button")
	}

	// Open segments popover and inspect clear list with titles & durations.
	if err := tt.Click("播放器选集分段"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tt.Find("播放器选集面板"); !ok {
		t.Fatal("segments picker popover did not open")
	}
	for _, want := range []string{"选集列表（共 3 P）", "第一章：架构设计", "第二章：播放引擎", "第三章：快捷键体验", "播放中"} {
		if !tt.HasText(want) {
			t.Fatalf("multi-P picker missing text %q", want)
		}
	}

	// Click P2 -> switches segment while preserving fullscreen and playback rate.
	if err := tt.Click("选择分段 2"); err != nil {
		t.Fatal(err)
	}
	drain()
	tt.Frame()
	if app.PlayerOverlay.Segment != 1 {
		t.Fatalf("expected Segment=1 after clicking P2, got %d", app.PlayerOverlay.Segment)
	}
	if !app.PlayerOverlay.Fullscreen || app.PlayerOverlay.PlaybackRate != 1.5 {
		t.Fatalf("switching multi-P segment lost fullscreen (%v) or playback rate (%v)", app.PlayerOverlay.Fullscreen, app.PlayerOverlay.PlaybackRate)
	}
	if !tt.HasText("P2/3") || !tt.HasText("选集 P2/3") {
		t.Fatal("multi-P indicator did not update to P2/3")
	}

	// Keyboard shortcuts ']' and '[' switch segments.
	tt.Key(0, ui.KeyBracketRight)
	drain()
	tt.Frame()
	if app.PlayerOverlay.Segment != 2 {
		t.Fatalf("']' did not advance to P3, got Segment=%d", app.PlayerOverlay.Segment)
	}
	tt.Key(0, ui.KeyBracketLeft)
	drain()
	tt.Frame()
	if app.PlayerOverlay.Segment != 1 {
		t.Fatalf("'[' did not return to P2, got Segment=%d", app.PlayerOverlay.Segment)
	}

	// 2. Multi-segment live recording
	app.setPlayerFullscreen(false)
	app.OpenPlayerOverlay(liveRec)
	drain()
	tt.Frame()

	if !tt.HasText("直播录像 · 第 1/3 段") || !tt.HasText("分段 1/3") {
		t.Fatal("live recording overlay missing clear segment count badge/button")
	}
	if err := tt.Click("播放器选集分段"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tt.Find("播放器选集面板"); !ok {
		t.Fatalf("live segments panel did not open (SegmentsMenuOpen=%v, SegmentKind=%q, len=%d, ControlsHidden=%v)",
			app.PlayerOverlay.SegmentsMenuOpen, app.PlayerOverlay.SegmentKind, len(app.PlayerOverlay.Segments), app.PlayerOverlay.ControlsHidden)
	}
	for _, want := range []string{"直播录制分段（共 3 段）", "第 1 段", "第 2 段", "第 3 段", "原画 · HEVC"} {
		if !tt.HasText(want) {
			t.Fatalf("live segment picker missing text %q", want)
		}
	}
	if err := tt.Click("选择分段 3"); err != nil {
		t.Fatal(err)
	}
	drain()
	tt.Frame()
	if app.PlayerOverlay.Segment != 2 {
		t.Fatalf("expected live Segment=2 after clicking segment 3, got %d", app.PlayerOverlay.Segment)
	}
	if !tt.HasText("直播录像 · 第 3/3 段") || !tt.HasText("分段 3/3") {
		t.Fatal("live recording indicator did not update to segment 3/3")
	}

	// 3. Auto-next loop mode automatically advances from segment 1 to segment 2 on EOF.
	app.OpenPlayerOverlay(liveRec)
	drain()
	app.setPlayerLoopMode(uistate.PlayerLoopAutoNext, false)
	app.PlayerOverlay.LoopPaused = false
	dur := app.player.Snapshot(640, 360).DurationSec
	if dur > 0 {
		_ = app.player.Seek(dur)
		app.player.Pause()
		tt.Frame()
		drain()
		if app.PlayerOverlay.Segment != 1 {
			t.Fatalf("auto_next EOF did not advance live segment to 2nd segment, got Segment=%d", app.PlayerOverlay.Segment)
		}
	}
}

func TestPlayerPlaybackSpeedSelectionShortcutsAndPersistence(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	setupSynthPlayerOverlay(t, app, 30*time.Second)

	tt := newTestTester(app.View, 1280, 860)
	if err := tt.Click("播放器倍速"); err != nil {
		t.Fatal(err)
	}
	for _, rateText := range []string{"0.5x", "0.75x", "1.0x", "1.25x", "1.5x", "2.0x", "3.0x"} {
		if _, ok := tt.Find("倍速 " + rateText); !ok {
			t.Fatalf("speed menu missing rate option %s", rateText)
		}
	}
	if !tt.HasText("长按 → 或右键临时 3.0x") {
		t.Fatal("speed menu missing right-hold 3.0x hint")
	}

	if err := tt.Click("倍速 1.5x"); err != nil {
		t.Fatal(err)
	}
	if app.player.Speed() != 1.5 || app.PlayerOverlay.PlaybackRate != 1.5 {
		t.Fatalf("speed click did not apply 1.5x: player=%v overlay=%v", app.player.Speed(), app.PlayerOverlay.PlaybackRate)
	}
	if got := app.backend.GetUIState().Player.PlaybackRate; got != 1.5 {
		t.Fatalf("speed 1.5x did not persist to ui-state: got %v", got)
	}
	if app.PlayerOverlay.SpeedMenuOpen {
		t.Fatal("speed menu stayed open after picking a speed")
	}

	// '.' steps faster (1.5x -> 2.0x), ',' steps slower (2.0x -> 1.5x).
	tt.Key(0, ui.KeyPeriod)
	if app.player.Speed() != 2.0 {
		t.Fatalf("'.' shortcut did not step speed up to 2.0x, got %v", app.player.Speed())
	}
	tt.Key(0, ui.KeyComma)
	if app.player.Speed() != 1.5 {
		t.Fatalf("',' shortcut did not step speed down to 1.5x, got %v", app.player.Speed())
	}

	// Restarting App restores persisted playback rate.
	restored := NewApp(app.backend, player.NewNullAudioSink())
	defer restored.Close()
	if restored.PlayerOverlay.PlaybackRate != 1.5 || restored.player.Speed() != 1.5 {
		t.Fatalf("persisted playback rate not restored: overlay=%v player=%v", restored.PlayerOverlay.PlaybackRate, restored.player.Speed())
	}
}

func TestPlayerHoldRightKey3xBoostShortPressSeekRepeatFilterAndBlurRestore(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	setupSynthPlayerOverlay(t, app, 60*time.Second)
	app.setPlayerSpeed(1.25, true)
	if err := app.player.Seek(10); err != nil {
		t.Fatal(err)
	}
	app.player.Play()

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	// 1. Short tap right arrow seeks +5s without entering 3.0x.
	tt.Key(0, ui.KeyRight)
	if app.PlayerOverlay.SpeedBoostActive || app.player.Speed() != 1.25 {
		t.Fatalf("short tap triggered 3x boost: boost=%v speed=%v", app.PlayerOverlay.SpeedBoostActive, app.player.Speed())
	}
	if pos := app.player.Snapshot(640, 360).PositionSec; pos < 14.5 || pos > 16.5 {
		t.Fatalf("short tap right arrow did not seek +5s from 10s, got %.2fs", pos)
	}

	// 2. Short press-and-release (<280ms) also seeks +5s without 3.0x.
	tt.KeyDown(ui.KeyRight)
	tt.Advance(100 * time.Millisecond)
	tt.KeyUp(ui.KeyRight)
	if app.PlayerOverlay.SpeedBoostActive || app.player.Speed() != 1.25 {
		t.Fatalf("short hold <280ms triggered 3x boost: boost=%v speed=%v", app.PlayerOverlay.SpeedBoostActive, app.player.Speed())
	}
	if pos := app.player.Snapshot(640, 360).PositionSec; pos < 19.5 || pos > 22.0 {
		t.Fatalf("short hold right arrow did not seek +5s, got %.2fs", pos)
	}

	// 3. Long hold (>=280ms) activates 3.0x even when controls have auto-hidden, filters OS key-repeats,
	//    and release restores base speed 1.25x without seeking.
	// Pause briefly while advancing 2.1s so headless Tester does not spin 130+ full 60fps invalidation
	// frames under -race, then resume playback while keeping controls hidden.
	app.player.Pause()
	tt.Advance(2100 * time.Millisecond)
	if !app.PlayerOverlay.ControlsHidden {
		t.Fatal("expected player controls to auto-hide after inactivity")
	}
	app.player.Play()
	posBeforeHold := app.player.Snapshot(640, 360).PositionSec

	tt.KeyDown(ui.KeyRight)
	tt.Advance(300 * time.Millisecond)
	for i := 0; i < 6; i++ {
		tt.KeyRepeat(0, ui.KeyRight)
	}

	if !app.PlayerOverlay.SpeedBoostActive {
		t.Fatal("holding KeyRight >=280ms did not activate 3.0x boost")
	}
	if app.player.Speed() != 3.0 {
		t.Fatalf("expected player.Speed()=3.0 during boost, got %v", app.player.Speed())
	}
	if _, ok := tt.Find("播放器三倍速提示"); !ok || !tt.HasText("3.0x 倍速播放中") {
		t.Fatal("3.0x boost indicator not visible while controls are hidden")
	}
	if posDuringHold := app.player.Snapshot(640, 360).PositionSec; posDuringHold-posBeforeHold > 4.0 {
		t.Fatalf("OS key-repeat leaked into +5s seeks during hold: before=%.2fs during=%.2fs", posBeforeHold, posDuringHold)
	}

	// Release KeyRight -> restores 1.25x without seeking and without mutating persisted speed.
	posBeforeRelease := app.player.Snapshot(640, 360).PositionSec
	tt.KeyUp(ui.KeyRight)
	if app.PlayerOverlay.SpeedBoostActive || app.player.Speed() != 1.25 {
		t.Fatalf("releasing KeyRight did not restore 1.25x: boost=%v speed=%v", app.PlayerOverlay.SpeedBoostActive, app.player.Speed())
	}
	if got := app.backend.GetUIState().Player.PlaybackRate; got != 1.25 {
		t.Fatalf("temporary 3.0x boost overwrote persisted speed: got %v, want 1.25", got)
	}
	if posAfterRelease := app.player.Snapshot(640, 360).PositionSec; posAfterRelease-posBeforeRelease > 2.0 {
		t.Fatalf("releasing KeyRight after 3.0x boost unexpectedly sought forward: before=%.2fs after=%.2fs", posBeforeRelease, posAfterRelease)
	}

	// 4. Window blur while holding KeyRight must never leave 3.0x stuck.
	tt.KeyDown(ui.KeyRight)
	tt.Advance(300 * time.Millisecond)
	if !app.PlayerOverlay.SpeedBoostActive {
		t.Fatal("failed to re-enter 3.0x boost before blur test")
	}
	tt.SetFocused(false)
	if app.PlayerOverlay.SpeedBoostActive || app.player.Speed() != 1.25 {
		t.Fatalf("window blur left 3.0x boost stuck: boost=%v speed=%v", app.PlayerOverlay.SpeedBoostActive, app.player.Speed())
	}
	tt.SetFocused(true)

	// 5. Holding KeyRight while paused temporarily plays at 3.0x and pauses again on release.
	app.player.Pause()
	tt.Frame()
	tt.KeyDown(ui.KeyRight)
	tt.Advance(300 * time.Millisecond)
	if !app.PlayerOverlay.SpeedBoostActive || !app.player.IsPlaying() || app.player.Speed() != 3.0 {
		t.Fatalf("hold while paused did not temporarily play at 3.0x: boost=%v playing=%v speed=%v",
			app.PlayerOverlay.SpeedBoostActive, app.player.IsPlaying(), app.player.Speed())
	}
	tt.KeyUp(ui.KeyRight)
	if app.PlayerOverlay.SpeedBoostActive || app.player.IsPlaying() || app.player.Speed() != 1.25 {
		t.Fatalf("release after paused hold did not restore pause & 1.25x: boost=%v playing=%v speed=%v",
			app.PlayerOverlay.SpeedBoostActive, app.player.IsPlaying(), app.player.Speed())
	}
}

func TestPlayerHoldRightMouseButton3xBoostAndCancelRestore(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	setupSynthPlayerOverlay(t, app, 60*time.Second)
	app.setPlayerSpeed(1.0, false)
	app.player.Play()

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	canvas, ok := tt.Find("播放画面")
	if !ok {
		t.Fatal("missing video canvas")
	}
	cx, cy := canvas.X+canvas.W*0.5, canvas.Y+canvas.H*0.45

	// Hold right mouse button (Button=1) >= 280ms enters 3.0x; release restores 1.0x.
	tt.PressButton(1, cx, cy)
	tt.Advance(300 * time.Millisecond)
	if !app.PlayerOverlay.SpeedBoostActive || app.player.Speed() != 3.0 {
		t.Fatalf("right mouse hold did not activate 3.0x: boost=%v speed=%v", app.PlayerOverlay.SpeedBoostActive, app.player.Speed())
	}
	if _, ok := tt.Find("播放器三倍速提示"); !ok {
		t.Fatal("right mouse 3.0x boost did not display badge")
	}
	tt.ReleaseButton(1, cx, cy)
	if app.PlayerOverlay.SpeedBoostActive || app.player.Speed() != 1.0 {
		t.Fatalf("right mouse release did not restore 1.0x: boost=%v speed=%v", app.PlayerOverlay.SpeedBoostActive, app.player.Speed())
	}

	// CancelPress while holding right mouse button also restores 1.0x cleanly.
	tt.PressButton(1, cx, cy)
	tt.Advance(300 * time.Millisecond)
	if !app.PlayerOverlay.SpeedBoostActive {
		t.Fatal("failed to re-enter mouse 3.0x before cancel test")
	}
	tt.CancelPress()
	if app.PlayerOverlay.SpeedBoostActive || app.player.Speed() != 1.0 {
		t.Fatalf("CancelPress left mouse 3.0x boost stuck: boost=%v speed=%v", app.PlayerOverlay.SpeedBoostActive, app.player.Speed())
	}
}

func TestPlayerLoopModesFitModeDanmakuQuickToggleAndShortcuts(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	setupSynthPlayerOverlay(t, app, 20*time.Second)
	if err := app.player.LoadDanmakuXML([]byte(`<i><d p="1.0,1,25,16777215,1710000000,0,u1,1">测试弹幕</d></i>`)); err != nil {
		t.Fatal(err)
	}
	app.player.SetSubtitles([]player.SubtitleTrack{
		{Lang: "zh-CN", Cues: []player.SubtitleCue{{StartSec: 0, EndSec: 5, Text: "中文测试字幕"}}},
	})
	app.PlayerOverlay.SubtitleOptions = []string{"关闭", "zh-CN"}
	app.PlayerOverlay.DanmakuEnabled = true
	app.player.SetDanmakuVisible(true)
	app.player.Play()

	var fsCalls []bool
	app.BindFullscreenHandler(func(fs bool) { fsCalls = append(fsCalls, fs) })

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	// Danmaku quick button & 'D' shortcut.
	if err := tt.Click("播放器弹幕快捷开关"); err != nil {
		t.Fatal(err)
	}
	if app.PlayerOverlay.DanmakuEnabled {
		t.Fatal("bottom danmaku quick toggle did not turn danmaku off")
	}
	tt.Key(0, ui.KeyD)
	if !app.PlayerOverlay.DanmakuEnabled {
		t.Fatal("'D' shortcut did not turn danmaku back on")
	}

	// Quick subtitle popover in bottom toolbar.
	if err := tt.Click("播放器字幕快捷按钮"); err != nil {
		t.Fatal(err)
	}
	if _, ok := tt.Find("播放器字幕面板"); !ok {
		t.Fatal("quick subtitle popover did not open")
	}
	if err := tt.Click("快捷字幕：zh-CN"); err != nil {
		t.Fatal(err)
	}
	if app.PlayerOverlay.SubtitleLang != "zh-CN" || app.player.Snapshot(640, 360).SubtitleLang != "zh-CN" {
		t.Fatalf("quick subtitle selection failed: overlay=%q player=%q", app.PlayerOverlay.SubtitleLang, app.player.Snapshot(640, 360).SubtitleLang)
	}

	// More panel: Loop mode + Fit mode.
	if err := tt.Click("播放器更多菜单"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("播放器循环模式：单集循环"); err != nil {
		t.Fatal(err)
	}
	if app.PlayerOverlay.LoopMode != uistate.PlayerLoopSingle || app.backend.GetUIState().Player.LoopMode != uistate.PlayerLoopSingle {
		t.Fatalf("single loop mode did not apply/persist: %q / %q", app.PlayerOverlay.LoopMode, app.backend.GetUIState().Player.LoopMode)
	}
	if err := tt.Click("播放器画面比例：铺满裁切"); err != nil {
		t.Fatal(err)
	}
	if app.PlayerOverlay.FitMode != playerFitCover {
		t.Fatalf("fit mode did not switch to cover: %q", app.PlayerOverlay.FitMode)
	}

	// Esc closes open popover first without closing player overlay.
	tt.Key(0, ui.KeyEscape)
	if !app.PlayerOverlay.Open || app.PlayerOverlay.MoreMenuOpen {
		t.Fatalf("first Esc should close popover only: open=%v moreOpen=%v", app.PlayerOverlay.Open, app.PlayerOverlay.MoreMenuOpen)
	}

	// Keyboard shortcuts: Space/K play-pause, M mute, Up/Down volume, F fullscreen, Left rewind.
	tt.Key(0, ui.KeySpace)
	if app.player.IsPlaying() {
		t.Fatal("Space did not pause playback")
	}
	tt.Key(0, ui.KeyK)
	if !app.player.IsPlaying() {
		t.Fatal("K did not resume playback")
	}
	_ = app.player.Seek(12)
	tt.Frame()
	tt.Key(0, ui.KeyLeft)
	if pos := app.player.Snapshot(640, 360).PositionSec; pos < 6.0 || pos > 8.5 {
		t.Fatalf("Left arrow did not rewind 5s from 12s, got %.2fs", pos)
	}
	tt.Key(0, ui.KeyM)
	if !app.player.Snapshot(640, 360).Muted {
		t.Fatal("M did not mute")
	}
	tt.Key(0, ui.KeyM)
	if app.player.Snapshot(640, 360).Muted {
		t.Fatal("second M did not unmute")
	}
	app.PlayerOverlay.Volume = 0.5
	tt.Key(0, ui.KeyUp)
	if app.PlayerOverlay.Volume < 0.54 {
		t.Fatalf("Up arrow did not increase volume: %v", app.PlayerOverlay.Volume)
	}
	tt.Key(0, ui.KeyDown)
	if app.PlayerOverlay.Volume > 0.51 {
		t.Fatalf("Down arrow did not decrease volume: %v", app.PlayerOverlay.Volume)
	}
	tt.Key(0, ui.KeyF)
	if !app.PlayerOverlay.Fullscreen || len(fsCalls) != 1 || !fsCalls[0] {
		t.Fatalf("F shortcut did not enter fullscreen: fs=%v calls=%v", app.PlayerOverlay.Fullscreen, fsCalls)
	}

	// Single-click video canvas toggles play/pause.
	canvas, okC := tt.Find("播放画面")
	if !okC {
		t.Fatal("missing video canvas")
	}
	cx, cy := canvas.X+canvas.W*0.5, canvas.Y+canvas.H*0.4
	wasPlaying := app.player.IsPlaying()
	tt.ClickAt(cx, cy)
	if app.player.IsPlaying() == wasPlaying {
		t.Fatalf("single-click on video canvas did not toggle play/pause (was %v)", wasPlaying)
	}
	// Restore playing state for EOF test.
	if !app.player.IsPlaying() {
		app.player.Play()
		tt.Frame()
	}

	// Single-loop EOF restarts playback from beginning automatically on frame advance.
	_ = app.player.Seek(20)
	app.player.Pause()
	app.PlayerOverlay.LoopPaused = false
	tt.Frame()
	if !app.player.IsPlaying() || app.player.Snapshot(640, 360).PositionSec > 1.0 {
		t.Fatalf("single-loop did not restart at EOF: playing=%v pos=%.2fs", app.player.IsPlaying(), app.player.Snapshot(640, 360).PositionSec)
	}
}

func TestPlayerBottomToolbarAndPopoversNoOverflowAcrossResponsiveWidths(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	setupSynthPlayerOverlay(t, app, 120*time.Second)
	if err := app.player.LoadDanmakuXML([]byte(`<i><d p="1.0,1,25,16777215,1710000000,0,u1,1">全控件响应测试</d></i>`)); err != nil {
		t.Fatal(err)
	}
	app.player.SetSubtitles([]player.SubtitleTrack{
		{Lang: "zh-CN", Cues: []player.SubtitleCue{{StartSec: 0, EndSec: 5, Text: "字幕"}}},
	})
	app.PlayerOverlay.SubtitleOptions = []string{"关闭", "zh-CN"}
	app.PlayerOverlay.Segments = []string{"P01.mp4", "P02.mp4", "P03.mp4"}
	app.PlayerOverlay.SegmentKind = "part"
	app.PlayerOverlay.SegmentItems = []PlayerSegmentItem{
		{File: "P01.mp4", Kind: "part", Number: 1, Label: "P1", Title: "第一集：引言", DurationSec: 120},
		{File: "P02.mp4", Kind: "part", Number: 2, Label: "P2", Title: "第二集：实操", DurationSec: 180},
		{File: "P03.mp4", Kind: "part", Number: 3, Label: "P3", Title: "第三集：总结", DurationSec: 210},
	}
	app.PlayerOverlay.Chapters = []library.VideoChapter{
		{FromSec: 0, ToSec: 40, Title: "开场"},
		{FromSec: 40, ToSec: 120, Title: "正文"},
	}

	requiredToolbar := []string{
		"播放器上一段",
		"播放器播放暂停",
		"播放器下一段",
		"播放器时间",
		"播放器选集分段",
		"播放器倍速",
		"播放器弹幕快捷开关",
		"播放器字幕快捷按钮",
		"播放器音量",
		"播放器更多菜单",
		"播放器全屏",
		"播放进度条",
		"关闭播放",
	}

	tt := newTestTester(app.View, 1280, 860)
	for _, width := range []int{1280, 1000, 720} {
		app.closePlayerPopovers()
		app.PlayerOverlay.ControlsHidden = false
		app.PlayerOverlay.LastActiveAt = time.Time{}
		tt.SetSize(width, 860)
		panel, okP := tt.Find("播放层")
		if !okP {
			t.Fatalf("width=%d: missing 播放层", width)
		}
		for _, label := range requiredToolbar {
			r, ok := tt.Find(label)
			if !ok {
				t.Fatalf("width=%d: missing toolbar control %q", width, label)
			}
			if r.W <= 0 || r.H <= 0 || r.X < panel.X-0.5 || r.X+r.W > panel.X+panel.W+0.5 || r.Y < panel.Y-0.5 || r.Y+r.H > panel.Y+panel.H+0.5 {
				t.Fatalf("width=%d: control %q out of panel bounds: rect=%+v panel=%+v", width, label, r, panel)
			}
		}

		// Verify every popover fits cleanly inside panel bounds at all 3 widths.
		popovers := []struct {
			openFn func()
			label  string
		}{
			{func() { app.closePlayerPopovers(); app.PlayerOverlay.SegmentsMenuOpen = true }, "播放器选集面板"},
			{func() { app.closePlayerPopovers(); app.PlayerOverlay.SpeedMenuOpen = true }, "播放器倍速面板"},
			{func() { app.closePlayerPopovers(); app.PlayerOverlay.SubtitleMenuOpen = true }, "播放器字幕面板"},
			{func() { app.closePlayerPopovers(); app.PlayerOverlay.VolumeMenuOpen = true }, "播放器音量面板"},
			{func() { app.closePlayerPopovers(); app.PlayerOverlay.MoreMenuOpen = true }, "播放器更多面板"},
		}
		for _, p := range popovers {
			app.PlayerOverlay.ControlsHidden = false
			app.PlayerOverlay.LastActiveAt = time.Time{}
			p.openFn()
			tt.Frame()
			r, ok := tt.Find(p.label)
			if !ok {
				t.Fatalf("width=%d: popover %q not visible", width, p.label)
			}
			if r.X < panel.X-0.5 || r.X+r.W > panel.X+panel.W+0.5 || r.Y < panel.Y-0.5 || r.Y+r.H > panel.Y+panel.H+0.5 {
				t.Fatalf("width=%d: popover %q out of panel bounds: rect=%+v panel=%+v", width, p.label, r, panel)
			}
		}
	}
}

func TestPlayerFirstFrameSpaceTogglesPlaybackWithoutClosingBackdrop(t *testing.T) {
	t.Parallel()
	// 1. Direct non-fullscreen overlay open: first frame focuses video canvas instead of
	//    mediaBackdrop, so immediately pressing Space toggles play/pause without closing.
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	setupSynthPlayerOverlay(t, app, 30*time.Second)
	app.PlayerOverlay.Fullscreen = false
	app.player.Play()

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	tt.Key(0, ui.KeySpace)
	if !app.PlayerOverlay.Open {
		t.Fatal("pressing Space on first frame closed the non-fullscreen player via mediaBackdrop")
	}
	if app.player.IsPlaying() {
		t.Fatal("first-frame Space did not pause playback")
	}
	tt.Key(0, ui.KeySpace)
	if !app.PlayerOverlay.Open || !app.player.IsPlaying() {
		t.Fatalf("second Space did not resume playback: open=%v playing=%v", app.PlayerOverlay.Open, app.player.IsPlaying())
	}

	// 2. Full OpenPlayerOverlay path (openPlayerSegmentAt async load -> ready):
	//    non-fullscreen first Space toggles pause without closing via mediaBackdrop.
	//    Use a frozen NullAudioSink clock so the 1s synthetic MP4 never reaches EOF
	//    on slow -race runners, and attach SynthDecoder on platforms without a native
	//    MP4 decoder (Linux CI) without overriding openPlayerSegmentAt's focusCanvas.
	app2Base, _, cleanup2 := newTestUIApp(t)
	defer cleanup2()
	if _, err := app2Base.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	multiP, _ := seedMultiPAndLiveItems(t, app2Base)
	sink2 := player.NewNullAudioSink()
	fixedNow2 := time.Unix(1_700_000_000, 0)
	sink2.NowFunc = func() time.Time { return fixedNow2 }
	app2 := NewApp(app2Base.backend, sink2)
	defer app2.Close()
	app2.CompleteLogin()
	posted := make(chan func(), 16)
	app2.dispatch = func(fn func()) { posted <- fn }
	app2.OpenPlayerOverlay(multiP)
	if !app2.PlayerOverlay.focusCanvas {
		t.Fatal("openPlayerSegmentAt did not request initial focus on video canvas")
	}

	tt2 := newTestTester(app2.View, 1280, 860)
	tt2.Frame()
	deadline := time.After(15 * time.Second)
	for app2.PlayerOverlay.Loading {
		select {
		case fn := <-posted:
			fn()
		case <-deadline:
			t.Fatal("timed out waiting for OpenPlayerOverlay load")
		}
	}
	if app2.PlayerOverlay.DecoderMissing || app2.PlayerOverlay.LoadError != "" {
		// Linux headless CI has no native MP4 decoder; keep the exact focus established
		// on frame 1 by openPlayerSegmentAt and attach a synthetic decoder to test Space.
		if err := app2.player.LoadDecoder("synth-fallback.mp4", player.NewSynthDecoder(320, 180, 30*time.Second, 30)); err != nil {
			t.Fatalf("LoadDecoder fallback: %v", err)
		}
		app2.PlayerOverlay.DecoderMissing = false
		app2.PlayerOverlay.MissingReason = ""
		app2.PlayerOverlay.LoadError = ""
		app2.player.Play()
	}
	tt2.Frame()
	if !app2.player.IsPlaying() {
		t.Fatal("expected playback to be active after OpenPlayerOverlay")
	}
	tt2.Key(0, ui.KeySpace)
	if !app2.PlayerOverlay.Open {
		t.Fatal("pressing Space immediately after OpenPlayerOverlay closed the player")
	}
	if app2.player.IsPlaying() {
		t.Fatal("Space after OpenPlayerOverlay did not pause playback")
	}
}

func TestPlayerPopoverToggleCloseReturnsFocusForSpacePlayback(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	setupSynthPlayerOverlay(t, app, 30*time.Second)
	app.player.SetSubtitles([]player.SubtitleTrack{
		{Lang: "zh-CN", Cues: []player.SubtitleCue{{StartSec: 0, EndSec: 5, Text: "字幕"}}},
	})
	app.PlayerOverlay.SubtitleOptions = []string{"关闭", "zh-CN"}
	app.PlayerOverlay.Segments = []string{"P01.mp4", "P02.mp4"}
	app.PlayerOverlay.SegmentKind = "part"
	app.PlayerOverlay.SegmentItems = []PlayerSegmentItem{
		{File: "P01.mp4", Kind: "part", Number: 1, Label: "P1", Title: "第一集", DurationSec: 30},
		{File: "P02.mp4", Kind: "part", Number: 2, Label: "P2", Title: "第二集", DurationSec: 30},
	}
	app.player.Play()

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	for _, btnLabel := range []string{
		"播放器选集分段",
		"播放器倍速",
		"播放器字幕快捷按钮",
		"播放器音量",
		"播放器更多菜单",
	} {
		// First click opens popover; second click closes it and returns focus to video canvas.
		if err := tt.Click(btnLabel); err != nil {
			t.Fatalf("open %q: %v", btnLabel, err)
		}
		if !app.hasAnyPlayerPopoverOpen() {
			t.Fatalf("%q did not open a popover", btnLabel)
		}
		if err := tt.Click(btnLabel); err != nil {
			t.Fatalf("close %q: %v", btnLabel, err)
		}
		if app.hasAnyPlayerPopoverOpen() {
			t.Fatalf("second click on %q did not close popover", btnLabel)
		}
		beforePlaying := app.player.IsPlaying()
		tt.Key(0, ui.KeySpace)
		if !app.PlayerOverlay.Open {
			t.Fatalf("Space after closing %q closed player overlay", btnLabel)
		}
		if app.hasAnyPlayerPopoverOpen() {
			t.Fatalf("Space after closing %q reopened popover instead of toggling playback", btnLabel)
		}
		if app.player.IsPlaying() == beforePlaying {
			t.Fatalf("Space after closing %q did not toggle playback (was %v)", btnLabel, beforePlaying)
		}
	}

	// Dismissing the segments popover by clicking the currently active segment row also returns focus.
	if err := tt.Click("播放器选集分段"); err != nil {
		t.Fatal(err)
	}
	if err := tt.Click("选择分段 1"); err != nil {
		t.Fatal(err)
	}
	if app.PlayerOverlay.SegmentsMenuOpen {
		t.Fatal("clicking current segment row did not close segments popover")
	}
	beforePlaying := app.player.IsPlaying()
	tt.Key(0, ui.KeySpace)
	if !app.PlayerOverlay.Open || app.PlayerOverlay.SegmentsMenuOpen || app.player.IsPlaying() == beforePlaying {
		t.Fatalf("Space after closing segments popover via current row failed: open=%v segOpen=%v playing=%v (was %v)",
			app.PlayerOverlay.Open, app.PlayerOverlay.SegmentsMenuOpen, app.player.IsPlaying(), beforePlaying)
	}
}

func TestPlayerSeekBarPointerDragAndClickReturnFocusForRightArrowAnd3xBoost(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	setupSynthPlayerOverlay(t, app, 60*time.Second)
	app.setPlayerSpeed(1.0, false)
	app.PlayerOverlay.Volume = 0.5
	app.applyPlayerVolume(0.5, false)
	app.player.Play()

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	slider, ok := tt.Find("播放进度条")
	if !ok {
		t.Fatal("missing 播放进度条")
	}
	midY := slider.Y + slider.H*0.5

	// 1. Mouse drag on seek bar -> release commits seek and returns focus to video canvas.
	tt.PressButton(0, slider.X+slider.W*0.2, midY)
	tt.Move(slider.X+slider.W*0.4, midY)
	tt.ReleaseButton(0, slider.X+slider.W*0.4, midY)

	posAfterDrag := app.player.Snapshot(640, 360).PositionSec
	if posAfterDrag < 18 || posAfterDrag > 30 {
		t.Fatalf("seek bar drag did not land near 24s (40%% of 60s), got %.2fs", posAfterDrag)
	}

	// Short tap Right Arrow must seek +5s (not slider's 1% step = 0.6s).
	tt.Key(0, ui.KeyRight)
	posAfterRight := app.player.Snapshot(640, 360).PositionSec
	if delta := posAfterRight - posAfterDrag; delta < 4.0 || delta > 6.5 {
		t.Fatalf("short Right Arrow after seek drag moved %.2fs (want +5s; slider retained focus if ~0.6s)", delta)
	}

	// Long hold Right Arrow (>=280ms) must enter temporary 3.0x boost (not stolen by slider).
	tt.KeyDown(ui.KeyRight)
	tt.Advance(300 * time.Millisecond)
	if !app.PlayerOverlay.SpeedBoostActive || app.player.Speed() != 3.0 {
		t.Fatalf("long Right Arrow hold after seek drag did not enter 3.0x: boost=%v speed=%v",
			app.PlayerOverlay.SpeedBoostActive, app.player.Speed())
	}
	tt.KeyUp(ui.KeyRight)
	if app.PlayerOverlay.SpeedBoostActive || app.player.Speed() != 1.0 {
		t.Fatalf("releasing Right Arrow after seek drag did not restore 1.0x: boost=%v speed=%v",
			app.PlayerOverlay.SpeedBoostActive, app.player.Speed())
	}

	// 2. Single pointer click on seek bar also returns focus: Right seeks +5s and Up adjusts volume.
	tt.ClickAt(slider.X+slider.W*0.25, midY)
	posAfterClick := app.player.Snapshot(640, 360).PositionSec
	tt.Key(0, ui.KeyRight)
	if delta := app.player.Snapshot(640, 360).PositionSec - posAfterClick; delta < 4.0 || delta > 6.5 {
		t.Fatalf("short Right Arrow after seek click moved %.2fs (want +5s)", delta)
	}
	volBefore := app.PlayerOverlay.Volume
	tt.Key(0, ui.KeyUp)
	if app.PlayerOverlay.Volume <= volBefore+0.02 {
		t.Fatalf("Up Arrow after seek click did not adjust volume (was %.2f, now %.2f)", volBefore, app.PlayerOverlay.Volume)
	}
}
