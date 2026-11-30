package settings

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/site"
)

func TestSiteRequestPolicyDefaultsPresetsAndBackwardCompatibility(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	cacheDir := filepath.Join(dir, "cache")

	// Legacy v1 settings.json without sitePolicies must load cleanly with version=1
	// and populate all 4 sites' balanced defaults (including X hourlyQuota=150).
	legacy := `{"version": 1, "videoQuality": "best", "concurrency": 2, "checkIntervalMin": 60, "liveCheckIntervalMin": 3}`
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	store, recovered, _, err := Open(path, cacheDir)
	if err != nil || recovered {
		t.Fatalf("Open legacy v1 settings: err=%v recovered=%v", err, recovered)
	}
	got := store.Get()
	if got.Version != 1 {
		t.Fatalf("version = %d, want 1", got.Version)
	}
	if !got.AllSitePoliciesDefault() {
		t.Fatalf("expected all default site policies to be balanced: %+v", got.SitePolicies)
	}
	wantQuotas := map[site.ID]int{
		site.Bilibili: 200,
		site.Douyin:   120,
		site.Weibo:    180,
		site.X:        150,
	}
	for sid, wantQ := range wantQuotas {
		p := got.SitePolicy(sid)
		if p.Preset != SitePolicyPresetBalanced || p.HourlyQuota != wantQ {
			t.Fatalf("%s default policy = %+v, want balanced quota=%d", sid, p, wantQ)
		}
	}
	if wb := got.SitePolicy(site.Weibo); wb.BackoffStrategy != BackoffStrategyGentle || wb.QueueZeroAPIMinSec != 8 || wb.QueueZeroAPIMaxSec != 20 {
		t.Fatalf("weibo default policy did not preserve DEC-089 defaults: %+v", wb)
	}
	if bili := got.SitePolicy(site.Bilibili); bili.APIJitterMaxMs != 250 ||
		bili.QueueItemMinSec != 20 || bili.QueueItemMaxSec != 50 ||
		bili.QueueZeroAPIMinSec != 6 || bili.QueueZeroAPIMaxSec != 15 ||
		bili.QueueLongRestMinItems != 25 || bili.QueueLongRestMaxItems != 45 ||
		bili.QueueLongRestMinMin != 3 || bili.QueueLongRestMaxMin != 8 {
		t.Fatalf("bilibili default policy mismatch: %+v", bili)
	}
	if dy := got.SitePolicy(site.Douyin); dy.QueueZeroAPIMinSec != 6 || dy.QueueZeroAPIMaxSec != 15 {
		t.Fatalf("douyin default policy missing 0-API pacing: %+v", dy)
	}
	if xp := got.SitePolicy(site.X); xp.QueueZeroAPIMinSec != 6 || xp.QueueZeroAPIMaxSec != 15 {
		t.Fatalf("x default policy missing 0-API pacing: %+v", xp)
	}

	// Verify all 3 presets normalize cleanly for every site and round-trip their Preset label.
	for _, sid := range site.All() {
		for _, preset := range []string{SitePolicyPresetConservative, SitePolicyPresetBalanced, SitePolicyPresetFast} {
			p := SiteRequestPolicyForPreset(sid, preset)
			norm, err := NormalizeSiteRequestPolicy(sid, p)
			if err != nil {
				t.Fatalf("NormalizeSiteRequestPolicy(%s, %s): %v", sid, preset, err)
			}
			if norm.Preset != preset {
				t.Fatalf("DetectSitePolicyPreset(%s, %s) = %q, want %q", sid, preset, norm.Preset, preset)
			}
		}
	}

	// Switching preset alone in Update fills that preset's concrete values.
	next := store.Get()
	xp := next.SitePolicy(site.X)
	xp.Preset = SitePolicyPresetFast
	next.SitePolicies[string(site.X)] = xp
	updated, err := store.Update(next)
	if err != nil {
		t.Fatalf("Update X to fast preset: %v", err)
	}
	wantFastX := SiteRequestPolicyForPreset(site.X, SitePolicyPresetFast)
	if updated.SitePolicy(site.X) != wantFastX {
		t.Fatalf("X fast policy = %+v, want %+v", updated.SitePolicy(site.X), wantFastX)
	}
	if updated.AllSitePoliciesDefault() {
		t.Fatal("AllSitePoliciesDefault must be false when X uses fast preset")
	}

	// Customizing one field transitions preset to "custom" and persists across reload.
	next2 := store.Get()
	xp2 := next2.SitePolicy(site.X)
	xp2.HourlyQuota = 320
	xp2.APIJitterMaxMs = 0 // explicit zero jitter must be preserved!
	next2.SitePolicies[string(site.X)] = xp2
	updated2, err := store.Update(next2)
	if err != nil {
		t.Fatalf("Update X custom policy: %v", err)
	}
	gotX := updated2.SitePolicy(site.X)
	if gotX.Preset != SitePolicyPresetCustom || gotX.HourlyQuota != 320 || gotX.APIJitterMaxMs != 0 {
		t.Fatalf("X custom policy = %+v, want custom quota=320 jitter=0", gotX)
	}

	reloaded, rec2, _, err := Open(path, cacheDir)
	if err != nil || rec2 {
		t.Fatalf("reopen settings: err=%v rec=%v", err, rec2)
	}
	if gotR := reloaded.Get().SitePolicy(site.X); gotR != gotX {
		t.Fatalf("reloaded X policy = %+v, want %+v", gotR, gotX)
	}
}

func TestSiteRequestPolicyValidationAndUnknownSiteTolerance(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	cacheDir := filepath.Join(dir, "cache")

	// Partial JSON + unknown future site key must load cleanly without corrupt recovery.
	raw := `{
  "version": 1,
  "sitePolicies": {
    "x": {"hourlyQuota": 260},
    "future_site": {"hourlyQuota": 999}
  }
}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	store, recovered, _, err := Open(path, cacheDir)
	if err != nil || recovered {
		t.Fatalf("Open partial/unknown sitePolicies: err=%v recovered=%v", err, recovered)
	}
	gotX := store.Get().SitePolicy(site.X)
	if gotX.HourlyQuota != 260 || gotX.Preset != SitePolicyPresetCustom || gotX.APIMinIntervalMs != 4000 || gotX.APIJitterMaxMs != 2000 {
		t.Fatalf("partial X policy did not inherit unset defaults: %+v", gotX)
	}

	// Out-of-bounds updates must be rejected without mutating saved settings.
	cases := []struct {
		name   string
		mutate func(p *SiteRequestPolicy)
	}{
		{"quota too low", func(p *SiteRequestPolicy) { p.HourlyQuota = 5 }},
		{"quota too high", func(p *SiteRequestPolicy) { p.HourlyQuota = 5000 }},
		{"round cap too high", func(p *SiteRequestPolicy) { p.RoundAccountCap = 999 }},
		{"account interval too low", func(p *SiteRequestPolicy) { p.AccountIntervalMs = 50 }},
		{"api min interval too low", func(p *SiteRequestPolicy) { p.APIMinIntervalMs = 50 }},
		{"api jitter negative", func(p *SiteRequestPolicy) { p.APIJitterMaxMs = -10 }},
		{"invalid backoff strategy", func(p *SiteRequestPolicy) { p.BackoffStrategy = "none" }},
		{"queue min > max", func(p *SiteRequestPolicy) { p.QueueItemMinSec = 100; p.QueueItemMaxSec = 50 }},
		{"queue zero api min > max", func(p *SiteRequestPolicy) { p.QueueZeroAPIMinSec = 30; p.QueueZeroAPIMaxSec = 10 }},
		{"long rest min > max items", func(p *SiteRequestPolicy) { p.QueueLongRestMinItems = 60; p.QueueLongRestMaxItems = 20 }},
		{"long rest min > max minutes", func(p *SiteRequestPolicy) { p.QueueLongRestMinMin = 30; p.QueueLongRestMaxMin = 10 }},
		{"backoff cool min > max", func(p *SiteRequestPolicy) { p.BackoffCoolMinSec = 500; p.BackoffCoolMaxSec = 100 }},
		{"invalid preset", func(p *SiteRequestPolicy) { p.Preset = "turbo" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := store.Get()
			p := next.SitePolicy(site.X)
			tc.mutate(&p)
			next.SitePolicies[string(site.X)] = p
			if _, err := store.Update(next); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}
