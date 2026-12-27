//go:build e2e && !mygo_noinspector

package shell

import (
	"os"

	_ "github.com/egoist/mygo/plugins/automation"
)

// Automation drives a real window. Keep this build on the isolated test identity.
func init() {
	if err := os.Setenv("TRACE_CHANNEL", "test"); err != nil {
		panic(err)
	}
}
