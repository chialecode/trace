package ui

import (
	"testing"

	"github.com/chialecode/trace/internal/settings"
	"github.com/egoist/mygo/ui"
)

func TestSettingsLiveStagingModeControlRendersAndPersists(t *testing.T) {
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	app.DraftSettings = app.backend.GetSettings()
	if app.DraftSettings.Live.StagingMode != settings.LiveStagingAuto {
		t.Fatalf("expected Live.StagingMode default %q, got %q", settings.LiveStagingAuto, app.DraftSettings.Live.StagingMode)
	}

	app.Navigate(RouteSettings)
	app.SettingsCategory = "subscription"

	for _, w := range []int{1280, 1000, 720} {
		// Use generous height so scrolled-below-the-fold controls in subscription settings are laid out cleanly.
		tt := ui.NewTester(app.View, w, 1200)
		tt.Frame()
		if !tt.HasText("直播录制固态暂存") {
			t.Fatalf("width=%d: missing 直播录制固态暂存 label in Settings › 订阅与直播", w)
		}
		r, ok := tt.Find("选择直播录制暂存模式")
		if !ok || r.W <= 0 || r.H <= 0 || r.X < -0.5 || r.X+r.W > float32(w)+0.5 {
			t.Fatalf("width=%d: control 选择直播录制暂存模式 missing or overflows viewport: ok=%v rect=%+v", w, ok, r)
		}
	}

	// Verify changing selection updates DraftSettings and persists via backend UpdateSettings without bumping schema v1.
	for _, want := range []string{settings.LiveStagingOn, settings.LiveStagingOff, settings.LiveStagingAuto} {
		app.DraftSettings.Live.StagingMode = want
		app.saveSettings()
		persisted := app.backend.GetSettings()
		if persisted.Version != 1 || persisted.Live.StagingMode != want {
			t.Fatalf("persisted settings mismatch: version=%d stagingMode=%q want=%q", persisted.Version, persisted.Live.StagingMode, want)
		}
	}
}
