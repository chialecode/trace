package update

import (
	"strings"
	"testing"
)

func TestControllerRestartPromptWarnsDuringCacheMigration(t *testing.T) {
	migrating := true
	ctrl := NewController(Options{
		Channel:        "release",
		CurrentVersion: "0.1.0",
		ActiveWork:     func() (int, int) { return 0, 0 },
		MigratingCache: func() bool { return migrating },
	})
	prompt := ctrl.RestartPrompt()
	if !strings.Contains(prompt, "正在迁移缓存位置") {
		t.Fatalf("RestartPrompt() while migrating = %q, want migration warning", prompt)
	}
	migrating = false
	if got := ctrl.RestartPrompt(); got != "" {
		t.Fatalf("RestartPrompt() when idle = %q, want empty", got)
	}
}
