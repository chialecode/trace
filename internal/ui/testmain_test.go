package ui

import (
	"os"
	"runtime"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"
)

var linuxTesterInitMu sync.Mutex

func TestMain(m *testing.M) {
	if os.Getenv("TRACE_QUIET") == "" {
		_ = os.Setenv("TRACE_QUIET", "1")
	}
	// Pin default blue accent and pre-register the bundled UI font / theme once
	// before parallel tests launch so no test mutates package-level theme colors
	// or races on initial font registration under -race.
	UseAccent("blue")
	_ = TraceTheme()
	os.Exit(m.Run())
}

// newTestTester creates an in-memory Tester with ReduceMotion enabled so
// non-animation layout and interaction tests settle without running UI motion
// frames.
func newTestTester(view func(c *ui.Context), width, height int) *ui.Tester {
	if runtime.GOOS == "linux" {
		// MyGo v0.10.0's Linux Pango/Fontconfig backend calls FcConfigAppFontAddFile
		// and inspects FcConfigGetFonts on the process-global FcConfig during a
		// Tester's first frame (takeAppFonts). Serialize initial Tester creation on
		// Linux so parallel tests do not mutate Fontconfig's global set concurrently.
		linuxTesterInitMu.Lock()
		defer linuxTesterInitMu.Unlock()
	}
	return ui.NewTesterWith(view, width, height, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
}
