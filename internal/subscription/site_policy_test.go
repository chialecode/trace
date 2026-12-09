package subscription

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
)

func TestSitePolicyDynamicQuotaRoundCapBackoffAndDecay(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	updatesDB, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "updates.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer updatesDB.Close()

	cfg := settings.Default(tmp).Subscription
	cfg.IntervalMinutes = 120
	mgr, err := NewManagerWithUpdatesDB(db, updatesDB, filepath.Join(tmp, "subscriptions.json"), nil, nil, nil, cfg, nil)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })

	// 1. Default X hourly quota is raised to 150 and matches settings.DefaultSitePolicies().
	if DefaultXHourlyQuota != 150 || SiteHourlyQuotaLimit("x") != 150 || mgr.SiteHourlyQuota("x") != 150 {
		t.Fatalf("expected X default hourly quota 150, got const=%d fn=%d mgr=%d",
			DefaultXHourlyQuota, SiteHourlyQuotaLimit("x"), mgr.SiteHourlyQuota("x"))
	}
	for _, sid := range site.All() {
		def := settings.DefaultSiteRequestPolicy(sid)
		if mgr.SiteHourlyQuota(string(sid)) != def.HourlyQuota {
			t.Fatalf("%s default quota mismatch: mgr=%d settings=%d", sid, mgr.SiteHourlyQuota(string(sid)), def.HourlyQuota)
		}
		if mgr.SiteRoundAccountCap(string(sid)) != def.RoundAccountCap {
			t.Fatalf("%s default round cap mismatch: mgr=%d settings=%d", sid, mgr.SiteRoundAccountCap(string(sid)), def.RoundAccountCap)
		}
		if mgr.SiteAccountInterval(string(sid)) != time.Duration(def.AccountIntervalMs)*time.Millisecond {
			t.Fatalf("%s default account interval mismatch: mgr=%v settings=%dms", sid, mgr.SiteAccountInterval(string(sid)), def.AccountIntervalMs)
		}
	}

	// 2. Raising X quota to 220 via SetSitePolicies takes effect immediately.
	policies := settings.DefaultSitePolicies()
	xp := policies[string(site.X)]
	xp.HourlyQuota = 220
	xp.RoundAccountCap = 28
	xp.AccountIntervalMs = 2500
	xp.BackoffStrategy = settings.BackoffStrategyShort
	policies[string(site.X)] = xp
	mgr.SetSitePolicies(policies)

	if got := mgr.SiteHourlyQuota("x"); got != 220 {
		t.Fatalf("SiteHourlyQuota(x) = %d, want 220", got)
	}
	if got := mgr.SiteRoundAccountCap("x"); got != 28 {
		t.Fatalf("SiteRoundAccountCap(x) = %d, want 28", got)
	}
	if got := mgr.SiteAccountInterval("x"); got != 2500*time.Millisecond {
		t.Fatalf("SiteAccountInterval(x) = %v, want 2.5s", got)
	}
	if !mgr.ConsumeSiteQuotaTokens("x", 180) {
		t.Fatal("expected consuming 180 tokens under 220/hr quota to succeed")
	}
	if !mgr.CanUseSiteQuotaTokens("x", 40) || mgr.CanUseSiteQuotaTokens("x", 41) {
		t.Fatal("unexpected remaining quota boundary at 180/220")
	}

	// 3. Lowering X quota below already-used tokens computes exact recovery time when enough tokens expire.
	now = now.Add(10 * time.Minute)
	if !mgr.ConsumeSiteQuotaTokens("x", 20) {
		t.Fatal("consume second batch of 20 tokens failed")
	}
	// Total used = 200 (180 at t=0, 20 at t+10m). Lower limit to 10 -> need 191 tokens to expire ->
	// index (200 - 10) = 190 is inside the t+10m batch!
	xp.HourlyQuota = 10
	policies[string(site.X)] = xp
	mgr.SetSitePolicies(policies)
	used, limit, recoverAt := mgr.SiteQuotaUsage("x")
	wantRecover := now.Add(time.Hour)
	if used != 200 || limit != 10 || !recoverAt.Equal(wantRecover) {
		t.Fatalf("SiteQuotaUsage(x) after lowering limit = (used=%d, limit=%d, recover=%v), want (200, 10, %v)",
			used, limit, recoverAt, wantRecover)
	}

	// 4. Short backoff strategy on X: 15m -> 30m -> 1h -> 1h and decays after 3h quiet.
	wantShort := []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, time.Hour}
	for i, wantDur := range wantShort {
		mgr.RecordSiteAutomaticStop("x", site.ErrKindRiskControl)
		active, until := mgr.IsSiteInBackoff("x")
		if !active || !until.Equal(now.Add(wantDur)) {
			t.Fatalf("x short backoff step %d = (%v, %v), want (true, %v)", i+1, active, until, now.Add(wantDur))
		}
		now = now.Add(time.Second)
	}
	now = now.Add(3*time.Hour + time.Minute)
	if st := mgr.GetSiteSchedulerState("x"); st.BackoffLevel != 0 {
		t.Fatalf("expected X short backoff decayed to 0 after 3h quiet, got %+v", st)
	}
}
