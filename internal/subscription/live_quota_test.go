package subscription

import (
	"testing"
	"time"

	"github.com/chialecode/trace/internal/site"
)

// Live work does not take the hourly quota (it keeps its own pace), so an
// exhausted quota neither stops live checks nor is drained by them; it still
// stops during backoff. Other automatic work is charged as before.
func TestLiveRequestsSkipHourlyQuota(t *testing.T) {
	t.Parallel()
	mgr := regressionSubscriptions(t)
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })

	for i := 0; i < 500; i++ {
		if err := mgr.SiteAutomaticRequestAllowedFor("douyin", "live"); err != nil {
			t.Fatalf("live request %d refused: %v", i, err)
		}
	}
	if !mgr.ConsumeSiteQuotaTokens("douyin", DefaultDouyinHourlyQuota) {
		t.Fatal("live requests took the hourly quota")
	}
	if err := mgr.SiteAutomaticRequestAllowedFor("douyin", "subscription"); !site.IsKind(err, site.ErrKindQuota) {
		t.Fatalf("an update check request past the quota: %v", err)
	}
	if err := mgr.SiteAutomaticRequestAllowedFor("douyin", "live"); err != nil {
		t.Fatalf("a live request refused for the quota: %v", err)
	}
	mgr.RecordSiteAutomaticStop("douyin", site.ErrKindRiskControl)
	if err := mgr.SiteAutomaticRequestAllowedFor("douyin", "live"); !site.IsKind(err, site.ErrKindBackoff) {
		t.Fatalf("a live request in backoff: %v", err)
	}
}

func TestBilibiliLiveRequestsSkipHourlyQuotaAndLiveBackoffIsolation(t *testing.T) {
	t.Parallel()
	mgr := regressionSubscriptions(t)
	now := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })

	// 1. Bilibili "live" requests must neither consume nor be blocked by hourly quota (DEC-060 ⑤).
	for i := 0; i < 300; i++ {
		if err := mgr.SiteAutomaticRequestAllowedFor("bilibili", "live"); err != nil {
			t.Fatalf("bilibili live request %d refused: %v", i, err)
		}
	}
	biliLimit := SiteHourlyQuotaLimit("bilibili")
	if !mgr.ConsumeSiteQuotaTokens("bilibili", biliLimit) {
		t.Fatal("bilibili live requests consumed hourly quota tokens")
	}
	if err := mgr.SiteAutomaticRequestAllowedFor("bilibili", "subscription"); !site.IsKind(err, site.ErrKindQuota) {
		t.Fatalf("bilibili subscription request past quota = %v, want quota", err)
	}
	if err := mgr.SiteAutomaticRequestAllowedFor("bilibili", "live"); err != nil {
		t.Fatalf("bilibili live request refused under exhausted quota: %v", err)
	}

	// 2. Non-live stops ("cache_queue", "subscription", "auto") isolate live backoff on Douyin & Bilibili.
	mgr.RecordSiteAutomaticStopFor("douyin", "cache_queue", site.ErrKindRiskControl)
	if active, _ := mgr.IsSiteInBackoff("douyin"); !active {
		t.Fatal("expected non-live Douyin backoff active after cache_queue risk_control")
	}
	if active, _ := mgr.IsSiteLiveInBackoff("douyin"); active {
		t.Fatal("non-live cache_queue risk_control must NOT activate Douyin live backoff")
	}
	if err := mgr.SiteAutomaticRequestAllowedFor("douyin", "live"); err != nil {
		t.Fatalf("Douyin live request blocked by non-live cache_queue backoff: %v", err)
	}
	if err := mgr.SiteAutomaticRequestAllowedFor("douyin", "subscription"); !site.IsKind(err, site.ErrKindBackoff) {
		t.Fatalf("Douyin subscription request = %v, want backoff", err)
	}

	// 3. Live-scoped stops ("live") block live requests without poisoning non-live scheduler state.
	mgr.RecordSiteAutomaticStopFor("bilibili", "live", site.ErrKindRiskControl)
	if active, _ := mgr.IsSiteLiveInBackoff("bilibili"); !active {
		t.Fatal("expected Bilibili live backoff active after live risk_control")
	}
	if active, _ := mgr.IsSiteInBackoff("bilibili"); active {
		t.Fatal("live-scoped stop must NOT poison non-live Bilibili site_scheduler_state")
	}
	if err := mgr.SiteAutomaticRequestAllowedFor("bilibili", "live"); !site.IsKind(err, site.ErrKindBackoff) {
		t.Fatalf("Bilibili live request under live backoff = %v, want backoff", err)
	}

	// 4. ClearSiteBackoff clears both non-live and live backoff domains.
	if !mgr.ClearSiteBackoff("bilibili") {
		t.Fatal("ClearSiteBackoff(bilibili) = false, want true for active live backoff")
	}
	if active, _ := mgr.IsSiteLiveInBackoff("bilibili"); active {
		t.Fatal("ClearSiteBackoff did not clear Bilibili live backoff")
	}
	if err := mgr.SiteAutomaticRequestAllowedFor("bilibili", "live"); err != nil {
		t.Fatalf("Bilibili live request after ClearSiteBackoff = %v, want nil", err)
	}
	if !mgr.ClearSiteBackoff("douyin") {
		t.Fatal("ClearSiteBackoff(douyin) = false, want true for active non-live backoff")
	}
	if active, _ := mgr.IsSiteInBackoff("douyin"); active {
		t.Fatal("ClearSiteBackoff did not clear Douyin non-live backoff")
	}
}

func TestSiteBackgroundQuotaRecoveryAtWaitsForBatch(t *testing.T) {
	t.Parallel()
	mgr := regressionSubscriptions(t)
	now := time.Date(2026, 12, 1, 11, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })

	biliLimit := SiteHourlyQuotaLimit("bilibili")
	tokens := make([]int64, biliLimit)
	// First 5 oldest tokens expire at +1m, +3m, +5m, +7m, +10m; remainder expire at +50m.
	ages := []time.Duration{59 * time.Minute, 57 * time.Minute, 55 * time.Minute, 53 * time.Minute, 50 * time.Minute}
	for i := 0; i < len(tokens); i++ {
		if i < len(ages) {
			tokens[i] = now.Add(-ages[i]).Unix()
		} else {
			tokens[i] = now.Add(-10 * time.Minute).Unix()
		}
	}
	if err := mgr.SaveSiteSchedulerState("bilibili", SchedulerState{
		Site:            "bilibili",
		TokenTimestamps: tokens,
	}); err != nil {
		t.Fatalf("SaveSiteSchedulerState: %v", err)
	}

	// Waiting for a batch of 5 tokens must target the 5th oldest token (+10m), not the 1st (+1m).
	allowed, recoverAt := mgr.SiteBackgroundQuotaRecoveryAt("bilibili", 5)
	if allowed {
		t.Fatal("expected quota exhausted")
	}
	wantRecover := now.Add(10 * time.Minute)
	if !recoverAt.Equal(wantRecover) {
		t.Fatalf("SiteBackgroundQuotaRecoveryAt(batch=5) = %v, want %v", recoverAt, wantRecover)
	}

	// Batch larger than effectiveLimit clamps safely to the newest token instead of panicking.
	allowed, recoverAll := mgr.SiteBackgroundQuotaRecoveryAt("bilibili", biliLimit+100)
	if allowed {
		t.Fatal("expected quota exhausted for oversized batch")
	}
	wantNewest := now.Add(50 * time.Minute)
	if !recoverAll.Equal(wantNewest) {
		t.Fatalf("SiteBackgroundQuotaRecoveryAt(oversized) = %v, want %v", recoverAll, wantNewest)
	}

	// When at least 1 token is free, SiteBackgroundQuotaRecoveryAt reports allowed=true immediately.
	if err := mgr.SaveSiteSchedulerState("bilibili", SchedulerState{
		Site:            "bilibili",
		TokenTimestamps: tokens[:biliLimit-1],
	}); err != nil {
		t.Fatalf("SaveSiteSchedulerState(1 free): %v", err)
	}
	if ok, _ := mgr.SiteBackgroundQuotaRecoveryAt("bilibili", 5); !ok {
		t.Fatal("expected allowed=true when 1 token below effective limit")
	}
}
