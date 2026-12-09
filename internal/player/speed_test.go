package player

import (
	"math"
	"testing"
	"time"
)

func TestNormalizePlaybackSpeed(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   float64
		want float64
	}{
		{math.NaN(), DefaultPlaybackSpeed},
		{math.Inf(1), DefaultPlaybackSpeed},
		{math.Inf(-1), DefaultPlaybackSpeed},
		{0, DefaultPlaybackSpeed},
		{-2.5, DefaultPlaybackSpeed},
		{0.1, MinPlaybackSpeed},
		{0.25, 0.25},
		{0.5, 0.5},
		{1.0, 1.0},
		{1.25, 1.25},
		{3.0, 3.0},
		{4.0, 4.0},
		{9.5, MaxPlaybackSpeed},
	}
	for _, tc := range cases {
		got := NormalizePlaybackSpeed(tc.in)
		if got != tc.want {
			t.Fatalf("NormalizePlaybackSpeed(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestNullAudioSinkSpeedClockMonotonicAndScaled(t *testing.T) {
	t.Parallel()
	sink := NewNullAudioSink()
	if got := sink.Speed(); got != DefaultPlaybackSpeed {
		t.Fatalf("initial Speed() = %v, want %v", got, DefaultPlaybackSpeed)
	}
	if err := sink.Open(nil); err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sink.Close()

	// Play at 3.0x for ~80ms: virtual media clock should advance ~240ms (>150ms).
	sink.SetSpeed(3.0)
	if got := sink.Speed(); got != 3.0 {
		t.Fatalf("Speed() after SetSpeed(3.0) = %v", got)
	}
	sink.Play()
	time.Sleep(80 * time.Millisecond)
	posAt3x := sink.Position()
	if posAt3x < 150*time.Millisecond {
		t.Fatalf("3.0x NullAudioSink advanced only %v in 80ms wall time", posAt3x)
	}

	// Switch speed mid-playback to 0.5x: position must remain monotonic (never jump backwards).
	sink.SetSpeed(0.5)
	posRightAfterSwitch := sink.Position()
	if posRightAfterSwitch < posAt3x {
		t.Fatalf("position jumped backwards on speed switch: before=%v after=%v", posAt3x, posRightAfterSwitch)
	}
	time.Sleep(80 * time.Millisecond)
	posAfterHalfX := sink.Position()
	deltaHalfX := posAfterHalfX - posRightAfterSwitch
	if deltaHalfX <= 0 || deltaHalfX > 120*time.Millisecond {
		t.Fatalf("0.5x NullAudioSink delta=%v in 80ms wall time out of expected range", deltaHalfX)
	}

	// Pause freezes position; Seek updates exact position and preserves speed.
	sink.Pause()
	pausedPos := sink.Position()
	time.Sleep(40 * time.Millisecond)
	if afterPause := sink.Position(); afterPause != pausedPos {
		t.Fatalf("position drifted while paused: before=%v after=%v", pausedPos, afterPause)
	}
	sink.Seek(5 * time.Second)
	if got := sink.Position(); got != 5*time.Second {
		t.Fatalf("Seek(5s) -> %v", got)
	}
	if got := sink.Speed(); got != 0.5 {
		t.Fatalf("Speed() changed across Seek: %v", got)
	}
}

func TestMyGoAudioSinkSpeedStateWithoutHardwareDevice(t *testing.T) {
	t.Parallel()
	// Does not call Open/Play so no hardware audio device is touched.
	sink := NewMyGoAudioSink()
	if got := sink.Speed(); got != DefaultPlaybackSpeed {
		t.Fatalf("default MyGoAudioSink.Speed() = %v, want 1.0", got)
	}
	sink.SetSpeed(2.0)
	if got := sink.Speed(); got != 2.0 {
		t.Fatalf("MyGoAudioSink.Speed() after SetSpeed(2.0) = %v, want 2.0", got)
	}
	sink.SetSpeed(99.0)
	if got := sink.Speed(); got != MaxPlaybackSpeed {
		t.Fatalf("MyGoAudioSink.Speed() clamp = %v, want %v", got, MaxPlaybackSpeed)
	}
	sink.SetSpeed(math.NaN())
	if got := sink.Speed(); got != DefaultPlaybackSpeed {
		t.Fatalf("MyGoAudioSink.Speed() NaN fallback = %v, want 1.0", got)
	}
}

func TestControllerPlaybackSpeedVODSilentAndLiveGuard(t *testing.T) {
	t.Parallel()
	sink := NewNullAudioSink()
	ctrl := NewController(Options{
		AudioSink:    sink,
		PlaybackRate: 1.5,
	})
	defer ctrl.Close()

	if got := ctrl.Speed(); got != 1.5 {
		t.Fatalf("initial Controller.Speed() = %v, want 1.5", got)
	}

	// 1. Standard VOD decoder inherits configured PlaybackRate and honors dynamic SetSpeed.
	if err := ctrl.LoadDecoder("vod.mp4", NewSynthDecoder(64, 36, 10*time.Second, 30)); err != nil {
		t.Fatalf("LoadDecoder: %v", err)
	}
	if snap := ctrl.Snapshot(640, 360); snap.PlaybackRate != 1.5 {
		t.Fatalf("snapshot PlaybackRate after LoadDecoder = %v, want 1.5", snap.PlaybackRate)
	}
	if sink.Speed() != 1.5 {
		t.Fatalf("sink.Speed() after LoadDecoder = %v, want 1.5", sink.Speed())
	}

	ctrl.Play()
	ctrl.SetSpeed(3.0)
	if snap := ctrl.Snapshot(640, 360); snap.PlaybackRate != 3.0 {
		t.Fatalf("snapshot PlaybackRate after SetSpeed(3.0) = %v, want 3.0", snap.PlaybackRate)
	}
	time.Sleep(100 * time.Millisecond)
	ctrl.Advance(0)
	posAfterBoost := ctrl.Snapshot(640, 360).PositionSec
	if posAfterBoost < 0.15 {
		t.Fatalf("expected 3.0x VOD playback to advance >=0.15s in 100ms, got %.3fs", posAfterBoost)
	}

	// Restore to 1.25x mid-playback.
	ctrl.SetSpeed(1.25)
	if snap := ctrl.Snapshot(640, 360); snap.PlaybackRate != 1.25 {
		t.Fatalf("snapshot PlaybackRate after SetSpeed(1.25) = %v, want 1.25", snap.PlaybackRate)
	}

	// 2. Silent video decoder (SampleRate==0, internal NullAudioSink fallback) also honors PlaybackRate.
	silentDec := NewSynthDecoder(64, 36, 10*time.Second, 30)
	silentDec.sampleRate = 0
	silentDec.channels = 0
	if err := ctrl.LoadDecoder("silent.mp4", silentDec); err != nil {
		t.Fatalf("LoadDecoder silent: %v", err)
	}
	ctrl.Play()
	ctrl.SetSpeed(3.0)
	time.Sleep(90 * time.Millisecond)
	ctrl.Advance(0)
	if pos := ctrl.Snapshot(640, 360).PositionSec; pos < 0.14 {
		t.Fatalf("expected silent video at 3.0x to advance >=0.14s in 90ms, got %.3fs", pos)
	}

	// 3. Live stream preview stays locked at 1.0x even when SetSpeed(3.0) is called.
	if err := ctrl.LoadLiveDecoder("live.flv", NewSynthLiveDecoder(64, 36, 30, nil)); err != nil {
		t.Fatalf("LoadLiveDecoder: %v", err)
	}
	ctrl.SetSpeed(3.0)
	if got := ctrl.Speed(); got != DefaultPlaybackSpeed {
		t.Fatalf("live Controller.Speed() = %v, want 1.0", got)
	}
	if snap := ctrl.Snapshot(640, 360); snap.PlaybackRate != DefaultPlaybackSpeed {
		t.Fatalf("live snapshot PlaybackRate = %v, want 1.0", snap.PlaybackRate)
	}
}
