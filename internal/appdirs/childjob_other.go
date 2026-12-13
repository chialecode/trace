//go:build !windows

package appdirs

import (
	"context"
	"os/exec"
)

// RunCommandInJob runs cmd respecting ctx on non-Windows platforms.
func RunCommandInJob(ctx context.Context, cmd *exec.Cmd) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return cmd.Run()
}
