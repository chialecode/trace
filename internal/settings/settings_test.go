package settings

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsCorruptRecoveryAndUnknownFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	cacheDir := filepath.Join(dir, "cache")

	// 1. Corrupt JSON is backed up and reset to default.
	if err := os.WriteFile(path, []byte("{corrupt-json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	store, recovered, backup, err := Open(path, cacheDir)
	if err != nil {
		t.Fatalf("Open corrupt settings: %v", err)
	}
	if !recovered || !strings.Contains(filepath.Base(backup), "settings.json.corrupt-") {
		t.Fatalf("expected corrupt recovery, got recovered=%v backup=%q", recovered, backup)
	}
	got := store.Get()
	if got.Concurrency != 2 || got.Download.MaxConcurrentTasks != 2 || got.CacheDir != filepath.Clean(cacheDir) {
		t.Fatalf("unexpected default settings: %+v", got)
	}
	if got.ScheduledCheck || got.CheckIntervalMin != 60 || got.LiveCheckIntervalMin != 3 || got.MaxRecordings != 2 {
		t.Fatalf("unexpected Q-006 defaults: scheduledCheck=%v checkIntervalMin=%d liveCheckIntervalMin=%d maxRecordings=%d",
			got.ScheduledCheck, got.CheckIntervalMin, got.LiveCheckIntervalMin, got.MaxRecordings)
	}
	if got.VideoQuality != "best" || got.AudioQuality != "best" || !got.UpgradeCheckOnOpen || !got.DelayedQualityRecheck || !got.AISubtitles || !got.WeiboRemoveWatermark {
		t.Fatalf("unexpected media defaults: %+v", got)
	}
	if got.Version != 1 || got.Companion.Enabled || got.Companion.PreventSleep {
		t.Fatalf("expected settings v1 with companion disabled and preventSleep=false by default: %+v", got.Companion)
	}

	// 2. Unknown fields are tolerated while valid fields are loaded.
	withUnknown := `{
  "version": 1,
  "futureField": "ignored",
  "videoQuality": "1080",
  "audioQuality": "192k",
  "multiPart": "first",
  "concurrency": 3,
  "scheduledCheck": true,
  "checkIntervalMin": 30,
  "liveCheckIntervalMin": 5,
  "maxRecordings": 3,
  "download": {
    "maxConcurrentTasks": 3,
    "preferredVideoCodec": "hevc",
    "unknownDownloadFlag": 42
  }
}`
	if err := os.WriteFile(path, []byte(withUnknown), 0o600); err != nil {
		t.Fatalf("write unknown fields json: %v", err)
	}
	store2, recovered2, _, err := Open(path, cacheDir)
	if err != nil {
		t.Fatalf("Open with unknown fields: %v", err)
	}
	if recovered2 {
		t.Fatalf("expected recovered2=false for valid JSON with unknown fields")
	}
	got2 := store2.Get()
	if got2.Concurrency != 3 || got2.Download.MaxConcurrentTasks != 3 || got2.VideoQuality != "1080" || got2.AudioQuality != "192k" {
		t.Fatalf("unexpected loaded settings: %+v", got2)
	}
	if !got2.ScheduledCheck || got2.CheckIntervalMin != 30 || got2.LiveCheckIntervalMin != 5 || got2.MaxRecordings != 3 || !got2.WeiboRemoveWatermark || !got2.DelayedQualityRecheck {
		t.Fatalf("unexpected loaded schedule/live/watermark/delayedQuality settings: %+v", got2)
	}

	// 3. Invalid validation values are rejected on Update.
	bad := got2
	bad.CheckIntervalMin = 5
	bad.Subscription.IntervalMinutes = 5
	if _, err := store2.Update(bad); err == nil {
		t.Fatalf("expected validation error for checkIntervalMin < 15")
	}
}

func TestSettingsCanToggleRulesAndRestoreDefaults(t *testing.T) {
	dir := t.TempDir()
	store, _, _, err := Open(filepath.Join(dir, "settings.json"), filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	next := store.Get()
	next.ScheduledCheck, next.Danmaku, next.Subtitles, next.WeiboRemoveWatermark, next.DelayedQualityRecheck = true, false, false, false, false
	next.Companion.PreventSleep = true
	next.AudioQuality, next.CloseAction = "192k", "quit"
	next.LiveCheckIntervalMin, next.Concurrency, next.MaxRecordings = 5, 3, 3
	if _, err := store.Update(next); err != nil {
		t.Fatal(err)
	}
	reloadedOff, _, _, err := Open(filepath.Join(dir, "settings.json"), filepath.Join(dir, "cache"))
	if err != nil || reloadedOff.Get().WeiboRemoveWatermark || reloadedOff.Get().DelayedQualityRecheck || !reloadedOff.Get().Companion.PreventSleep || reloadedOff.Get().Version != 1 {
		t.Fatalf("settings did not persist across Open: %+v err=%v", reloadedOff, err)
	}
	next = store.Get()
	next.ScheduledCheck, next.Danmaku, next.Subtitles, next.WeiboRemoveWatermark, next.DelayedQualityRecheck = false, true, true, true, true
	next.AudioQuality, next.CloseAction = "best", "tray"
	next.LiveCheckIntervalMin, next.Concurrency, next.MaxRecordings = 3, 2, 2
	after, err := store.Update(next)
	if err != nil {
		t.Fatal(err)
	}
	if after.Subscription.Enabled || !after.Download.SaveDanmaku || !after.Download.SaveSubtitles || !after.Download.PreferLosslessAudio || !after.Download.PreferDolbyAudio || after.Window.CloseAction != "tray" || after.Live.PollIntervalSeconds != 180 || after.Download.MaxConcurrentTasks != 2 || after.Live.MaxConcurrentRecordings != 2 {
		t.Fatalf("stale nested settings prevented user changes: %+v", after)
	}
	loaded, _, _, err := Open(filepath.Join(dir, "settings.json"), filepath.Join(dir, "cache"))
	if err != nil || loaded.Get().ScheduledCheck || !loaded.Get().Danmaku {
		t.Fatalf("saved settings did not round trip: %+v %v", loaded, err)
	}
}

func TestSettingsCloneIsolatesRemoteSlicesAndPollInterval(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	store, _, _, err := Open(path, filepath.Join(dir, "cache"))
	if err != nil {
		t.Fatal(err)
	}
	next := store.Get()
	next.Live.PollIntervalSeconds = 45
	next.Remote.Connections = []RemoteConnection{{ID: "r1", Name: "srv", URL: "https://example.com"}}
	next.Remote.PendingCookies = []PendingCookie{{Site: "bilibili", Since: "2026-01-01T00:00:00Z"}}
	updated, err := store.Update(next)
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.LiveCheckIntervalMin != 1 || updated.Live.PollIntervalSeconds != 60 {
		t.Fatalf("45s poll interval = (%d min, %d sec), want (1, 60)", updated.LiveCheckIntervalMin, updated.Live.PollIntervalSeconds)
	}
	// Mutating caller or returned slices must not mutate committed state.
	next.Remote.Connections[0].Name = "mutated-input"
	updated.Remote.Connections[0].Name = "mutated-return"
	next.Remote.PendingCookies[0].Site = "douyin"
	updated.Remote.PendingCookies[0].Site = "douyin"
	got := store.Get()
	if got.Remote.Connections[0].Name != "srv" || got.Remote.PendingCookies[0].Site != "bilibili" {
		t.Fatalf("committed Remote slices were aliased: %+v", got.Remote)
	}

	newerPath := filepath.Join(dir, "newer-settings.json")
	if err := os.WriteFile(newerPath, []byte(`{"version":5}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Open(newerPath, filepath.Join(dir, "cache")); err == nil {
		t.Fatal("Open(version=5) succeeded, want NewerDataError")
	}
}

func TestSettingsIndependentAudioSwitchesPersistAcrossReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	cacheDir := filepath.Join(dir, "cache")

	store, _, _, err := Open(path, cacheDir)
	if err != nil {
		t.Fatal(err)
	}
	def := store.Get()
	if def.AudioQuality != "best" || !def.Download.PreferLosslessAudio || !def.Download.PreferDolbyAudio {
		t.Fatalf("unexpected default audio switches: %+v", def.Download)
	}

	// 1. Disable Hi-Res FLAC while keeping Dolby enabled under AudioQuality="best".
	next := store.Get()
	next.Download.PreferLosslessAudio = false
	after, err := store.Update(next)
	if err != nil {
		t.Fatalf("Update disable lossless: %v", err)
	}
	if after.AudioQuality != "best" || after.Download.PreferLosslessAudio || !after.Download.PreferDolbyAudio {
		t.Fatalf("expected (best, lossless=false, dolby=true), got audio=%q lossless=%v dolby=%v",
			after.AudioQuality, after.Download.PreferLosslessAudio, after.Download.PreferDolbyAudio)
	}
	reloaded, _, _, err := Open(path, cacheDir)
	if err != nil {
		t.Fatalf("Open reload: %v", err)
	}
	if rg := reloaded.Get(); rg.AudioQuality != "best" || rg.Download.PreferLosslessAudio || !rg.Download.PreferDolbyAudio {
		t.Fatalf("independent audio switches did not survive reload: %+v", rg.Download)
	}

	// 2. Switching AudioQuality to "192k" disables both high-tier switches.
	next = reloaded.Get()
	next.AudioQuality = "192k"
	after192, err := reloaded.Update(next)
	if err != nil {
		t.Fatalf("Update 192k: %v", err)
	}
	if after192.AudioQuality != "192k" || after192.Download.PreferLosslessAudio || after192.Download.PreferDolbyAudio {
		t.Fatalf("expected 192k to disable both switches, got %+v", after192.Download)
	}

	// 3. Turning Dolby ON while at "192k" promotes AudioQuality to "best" and keeps lossless=false.
	next = reloaded.Get()
	next.Download.PreferDolbyAudio = true
	afterPromote, err := reloaded.Update(next)
	if err != nil {
		t.Fatalf("Update promote dolby: %v", err)
	}
	if afterPromote.AudioQuality != "best" || afterPromote.Download.PreferLosslessAudio || !afterPromote.Download.PreferDolbyAudio {
		t.Fatalf("expected dolby toggle on 192k to promote to best with dolby-only, got audio=%q lossless=%v dolby=%v",
			afterPromote.AudioQuality, afterPromote.Download.PreferLosslessAudio, afterPromote.Download.PreferDolbyAudio)
	}
}

func TestSettingsAutoStartOptionalAndKeepsSchemaV1(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	cacheDir := filepath.Join(dir, "cache")

	// Existing settings.json without window.autoStart loads cleanly with AutoStart=false and Version=1.
	if err := os.WriteFile(path, []byte(`{"version":1,"window":{"closeAction":"tray"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, recovered, _, err := Open(path, cacheDir)
	if err != nil || recovered {
		t.Fatalf("Open without autoStart: recovered=%v err=%v", recovered, err)
	}
	cur := store.Get()
	if cur.Version != 1 || cur.Window.AutoStart {
		t.Fatalf("unexpected initial autostart settings: version=%d autoStart=%v", cur.Version, cur.Window.AutoStart)
	}

	cur.Window.AutoStart = true
	updated, err := store.Update(cur)
	if err != nil {
		t.Fatalf("Update(AutoStart=true): %v", err)
	}
	if updated.Version != 1 || !updated.Window.AutoStart {
		t.Fatalf("updated settings = %+v, want version=1 autoStart=true", updated)
	}

	reopened, recovered2, _, err := Open(path, cacheDir)
	if err != nil || recovered2 {
		t.Fatalf("reopen settings: recovered=%v err=%v", recovered2, err)
	}
	if got := reopened.Get(); got.Version != 1 || !got.Window.AutoStart {
		t.Fatalf("reopened settings = %+v, want version=1 autoStart=true", got)
	}
}

func TestSettingsLegacyMultiPartIgnoredAndOmittedOnSave(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{
			name: "legacy first top-level and nested",
			raw: `{
  "version": 1,
  "videoQuality": "1080",
  "audioQuality": "best",
  "multiPart": "first",
  "concurrency": 3,
  "download": {
    "videoQuality": "1080",
    "multiPart": "first",
    "maxConcurrentTasks": 3,
    "saveDanmaku": true,
    "saveSubtitles": true,
    "saveCover": true
  }
}`,
		},
		{
			name: "legacy invalid value still ignored without corrupt recovery",
			raw: `{
  "version": 1,
  "videoQuality": "720",
  "multiPart": "legacy-unknown-value",
  "concurrency": 2,
  "download": {
    "multiPart": "legacy-unknown-value"
  }
}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "settings.json")
			cacheDir := filepath.Join(dir, "cache")
			if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
				t.Fatal(err)
			}

			store, recovered, backup, err := Open(path, cacheDir)
			if err != nil {
				t.Fatalf("Open legacy settings: %v", err)
			}
			if recovered || backup != "" {
				t.Fatalf("expected legacy multiPart to load cleanly without corrupt recovery, got recovered=%v backup=%q", recovered, backup)
			}
			cur := store.Get()
			if cur.Version != 1 {
				t.Fatalf("version = %d, want 1", cur.Version)
			}

			// Re-saving must omit legacy multiPart fields while preserving schema v1 and other settings.
			cur.Danmaku = false
			updated, err := store.Update(cur)
			if err != nil {
				t.Fatalf("Update: %v", err)
			}
			if updated.Version != 1 || updated.Danmaku {
				t.Fatalf("unexpected updated settings: version=%d danmaku=%v", updated.Version, updated.Danmaku)
			}

			savedRaw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read saved settings.json: %v", err)
			}
			if strings.Contains(string(savedRaw), "multiPart") {
				t.Fatalf("resaved settings.json must not contain legacy multiPart field:\n%s", string(savedRaw))
			}

			reopened, recovered2, backup2, err := Open(path, cacheDir)
			if err != nil || recovered2 || backup2 != "" {
				t.Fatalf("reopen resaved settings: recovered=%v backup=%q err=%v", recovered2, backup2, err)
			}
			if rg := reopened.Get(); rg.Version != 1 || rg.VideoQuality != cur.VideoQuality || rg.Danmaku {
				t.Fatalf("reopened settings mismatch: %+v", rg)
			}
		})
	}
}

func TestSettingsLiveStagingModeCompatibilityAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	cacheDir := filepath.Join(dir, "cache")

	// Legacy v1 JSON without live.stagingMode loads cleanly as "auto" without bumping schema version.
	legacy := `{"version":1,"live":{"pollEnabled":true,"pollIntervalSeconds":180,"maxConcurrentRecordings":2}}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	store, recovered, backup, err := Open(path, cacheDir)
	if err != nil || recovered || backup != "" {
		t.Fatalf("Open legacy: recovered=%v backup=%q err=%v", recovered, backup, err)
	}
	got := store.Get()
	if got.Version != 1 || got.Live.StagingMode != LiveStagingAuto {
		t.Fatalf("expected v1 + Live.StagingMode=%q, got v%d %q", LiveStagingAuto, got.Version, got.Live.StagingMode)
	}

	// Valid modes round-trip cleanly.
	for _, mode := range []string{LiveStagingOn, LiveStagingOff, LiveStagingAuto} {
		next := store.Get()
		next.Live.StagingMode = mode
		updated, err := store.Update(next)
		if err != nil {
			t.Fatalf("Update mode=%q: %v", mode, err)
		}
		if updated.Version != 1 || updated.Live.StagingMode != mode {
			t.Fatalf("updated mode=%q, got v%d %q", mode, updated.Version, updated.Live.StagingMode)
		}
		reopened, rec2, _, err := Open(path, cacheDir)
		if err != nil || rec2 || reopened.Get().Live.StagingMode != mode {
			t.Fatalf("reopened mode=%q: rec=%v got=%q err=%v", mode, rec2, reopened.Get().Live.StagingMode, err)
		}
	}

	// Invalid mode is rejected.
	bad := store.Get()
	bad.Live.StagingMode = "invalid-mode"
	if _, err := store.Update(bad); err == nil {
		t.Fatal("expected error for invalid Live.StagingMode")
	}
}
