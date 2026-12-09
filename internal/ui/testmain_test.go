package ui

import (
	"os"
	"runtime"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"
)

var testerInitMu sync.Mutex

func TestMain(m *testing.M) {
	if os.Getenv("TRACE_QUIET") == "" {
		_ = os.Setenv("TRACE_QUIET", "1")
	}
	// Pin default blue accent and pre-register the bundled UI font / theme once
	// before parallel tests launch so no test mutates package-level theme colors
	// or races on initial font registration under -race.
	UseAccent("blue")
	_ = TraceTheme()
	// Warm up MyGo v0.10.0 lazy package-global paint hooks (e.g. linkGroupsOnce
	// writing paintGroup/checkFlat on first Opacity use) and initial text/font
	// engine loading serially before parallel tests launch so concurrent frames
	// never race with first-use writes.
	_ = ui.NewTesterWith(func(c *ui.Context) {
		ui.Box(c).Size(16, 16).Opacity(0.5).Children(func() {
			ui.Text(c, "a")
		})
	}, 16, 16, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
	os.Exit(m.Run())
}

// newTestTester creates an in-memory Tester with ReduceMotion enabled so
// non-animation layout and interaction tests settle without running UI motion
// frames.
func newTestTester(view func(c *ui.Context), width, height int) *ui.Tester {
	if runtime.GOOS == "linux" || raceDetectorEnabled {
		// Serialize ONLY the minimal first-frame initialization under testerInitMu:
		// - MyGo v0.10.0's newRuntime writes package-global frameStatsThreshold /
		//   frameStatsOn whenever MYGO_FRAME_STATS is unset.
		// - MyGo v0.10.0's Linux Pango/Fontconfig backend mutates process-global
		//   FcConfigGetCurrent() during a Tester's first text measurement
		//   (takeAppFonts).
		// Running a 16x16 single-glyph warmup frame under the lock finishes both
		// in sub-millisecond time so the actual full-size view render runs in
		// parallel across all CPUs after unlocking.
		var active func(*ui.Context)
		testerInitMu.Lock()
		tt := ui.NewTesterWith(func(c *ui.Context) {
			if active == nil {
				ui.Text(c, "a")
				return
			}
			active(c)
		}, 16, 16, ui.TesterOptions{
			Preferences: ui.Preferences{ReduceMotion: true},
		})
		testerInitMu.Unlock()
		active = view
		tt.SetSize(width, height)
		return tt
	}
	return ui.NewTesterWith(view, width, height, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
}
