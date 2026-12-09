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
	// writing paintGroup/checkFlat on first Opacity use) serially before parallel
	// tests launch so concurrent Painter frames never race with first-use writes.
	_ = ui.NewTesterWith(func(c *ui.Context) {
		ui.Box(c).Size(4, 4).Opacity(0.5)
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
		// Serialize Tester creation on Linux and under -race:
		// - MyGo v0.10.0's Linux Pango/Fontconfig backend mutates process-global
		//   FcConfigGetCurrent() during a Tester's first frame (takeAppFonts).
		// - MyGo v0.10.0's newRuntime writes package-global frameStatsThreshold /
		//   frameStatsOn whenever MYGO_FRAME_STATS is unset.
		testerInitMu.Lock()
		defer testerInitMu.Unlock()
	}
	return ui.NewTesterWith(view, width, height, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
}
