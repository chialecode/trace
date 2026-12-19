package settings

import (
	"os"
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

func TestWatchLaterSettingsBackwardCompatV1AndValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")

	// Legacy v1 settings.json without any watchLater key must load cleanly with safe defaults.
	legacyJSON := `{"version":1,"cacheDir":"C:/trace-cache"}`
	testutil.NoError(t, os.WriteFile(path, []byte(legacyJSON), 0o600))

	st, _, _, err := Open(path, filepath.Join(dir, "default-cache"))
	if err != nil {
		t.Fatalf("Open legacy v1 settings: %v", err)
	}
	cfg := st.Get()
	if cfg.Version != 1 {
		t.Fatalf("settings version = %d, want 1", cfg.Version)
	}
	if cfg.WatchLater.Enabled {
		t.Fatal("WatchLater.Enabled default should be false")
	}
	if cfg.WatchLater.AutoSyncIntervalMin != 60 {
		t.Fatalf("AutoSyncIntervalMin = %d, want 60", cfg.WatchLater.AutoSyncIntervalMin)
	}
	if cfg.WatchLater.XAutoSyncIntervalMin != 360 {
		t.Fatalf("XAutoSyncIntervalMin = %d, want 360", cfg.WatchLater.XAutoSyncIntervalMin)
	}
	if cfg.WatchLater.SoftLimitGB != 20 {
		t.Fatalf("SoftLimitGB = %d, want 20", cfg.WatchLater.SoftLimitGB)
	}
	if cfg.WatchLater.AutoMarkDoneAt90 {
		t.Fatal("AutoMarkDoneAt90 default should be false (deprecated)")
	}
	if !cfg.WatchLater.Sites.Bilibili || !cfg.WatchLater.Sites.Douyin || !cfg.WatchLater.Sites.Weibo || !cfg.WatchLater.Sites.X {
		t.Fatalf("unexpected default WatchLater.Sites = %+v", cfg.WatchLater.Sites)
	}

	// Persist custom WatchLater values and verify round-trip without version bump.
	cfg.WatchLater.Enabled = true
	cfg.WatchLater.Dir = filepath.Join(dir, "wl-custom")
	cfg.WatchLater.AutoSyncIntervalMin = 30
	cfg.WatchLater.XAutoSyncIntervalMin = 180
	cfg.WatchLater.SoftLimitGB = 50
	cfg.WatchLater.Sites.X = false
	saved, err := st.Update(cfg)
	if err != nil {
		t.Fatalf("Update WatchLater settings: %v", err)
	}
	if saved.Version != 1 || !saved.WatchLater.Enabled || saved.WatchLater.SoftLimitGB != 50 || saved.WatchLater.Sites.X {
		t.Fatalf("saved WatchLater settings = %+v", saved.WatchLater)
	}

	reopened, _, _, err := Open(path, filepath.Join(dir, "default-cache"))
	if err != nil {
		t.Fatalf("Reopen settings: %v", err)
	}
	got := reopened.Get()
	if !got.WatchLater.Enabled || got.WatchLater.SoftLimitGB != 50 || got.WatchLater.Sites.X {
		t.Fatalf("reopened WatchLater settings = %+v", got.WatchLater)
	}

	// Existing settings.json containing legacy autoMarkDoneAt90=true must parse cleanly
	// without error and normalize AutoMarkDoneAt90 to false.
	legacyAutoDoneJSON := `{"version":1,"cacheDir":"C:/trace-cache","watchLater":{"enabled":true,"autoSyncIntervalMin":60,"xAutoSyncIntervalMin":360,"softLimitGb":20,"autoMarkDoneAt90":true,"sites":{"bilibili":true,"douyin":true,"weibo":true,"x":false}}}`
	testutil.NoError(t, os.WriteFile(path, []byte(legacyAutoDoneJSON), 0o600))
	compatStore, corrupt, _, err := Open(path, filepath.Join(dir, "default-cache"))
	if err != nil {
		t.Fatalf("Open settings with legacy autoMarkDoneAt90=true: %v", err)
	}
	if corrupt {
		t.Fatal("settings with legacy autoMarkDoneAt90=true must not be treated as corrupt")
	}
	compatCfg := compatStore.Get()
	if !compatCfg.WatchLater.Enabled || compatCfg.WatchLater.AutoMarkDoneAt90 {
		t.Fatalf("legacy autoMarkDoneAt90 compat cfg = %+v, want enabled=true and AutoMarkDoneAt90=false", compatCfg.WatchLater)
	}

	// Invalid values must be rejected cleanly.
	bad := got
	bad.WatchLater.AutoSyncIntervalMin = 5
	if _, err := reopened.Update(bad); err == nil {
		t.Fatal("expected AutoSyncIntervalMin < 15 to fail validation")
	}
	bad = got
	bad.WatchLater.XAutoSyncIntervalMin = 30
	if _, err := reopened.Update(bad); err == nil {
		t.Fatal("expected XAutoSyncIntervalMin < 60 to fail validation")
	}
	bad = got
	bad.WatchLater.SoftLimitGB = -1
	if _, err := reopened.Update(bad); err == nil {
		t.Fatal("expected negative SoftLimitGB to fail validation")
	}
}
