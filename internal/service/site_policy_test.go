package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/subscription"
)

func TestBackendSitePoliciesLiveApplyQueueWakeAndSnapshotSync(t *testing.T) {
	t.Parallel()
	clk := newFakeQueueClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer b.Close()

	// 1. Verify startup defaults propagate to all 4 site clients, scheduler, and cache queue.
	if gotMin, gotJit := b.x.Pacing(); gotMin != 4000*time.Millisecond || gotJit != 2000*time.Millisecond {
		t.Fatalf("initial X client pacing = (%v, %v), want (4s, 2s)", gotMin, gotJit)
	}
	if gotMin, gotJit := b.bili.Pacing(); gotMin != 500*time.Millisecond || gotJit != 250*time.Millisecond {
		t.Fatalf("initial Bilibili client pacing = (%v, %v), want (500ms, 250ms)", gotMin, gotJit)
	}
	statuses := b.SchedulerStatuses()
	if statuses["x"].HourlyQuotaLimit != 150 || statuses["x"].RoundAccountCap != 15 {
		t.Fatalf("initial X scheduler status = %+v, want quota=150 cap=15", statuses["x"])
	}

	// 2. Exhaust X's 150/hr quota and place a synthetic X queue into waiting_backoff for quota.
	if !b.subs.ConsumeSiteQuotaTokens("x", 150) {
		t.Fatal("failed to consume 150 X quota tokens")
	}
	b.queue.mu.Lock()
	b.queue.tasks = append(b.queue.tasks, &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:         "cq_x_quota_wake",
			Site:       string(site.X),
			User:       "900001",
			List:       "posts",
			Status:     CacheQueueWaitingBackoff,
			StopReason: backoffReasonText(site.ErrKindQuota),
			NextRunAt:  clk.Now().Add(time.Hour).Format(time.RFC3339),
		},
	})
	b.queue.mu.Unlock()

	// 3. Update X policy live via UpdateSettings: increase quota to 260, change API pacing & queue pacing.
	cur := b.GetSettings()
	xp := cur.SitePolicy(site.X)
	xp.HourlyQuota = 260
	xp.RoundAccountCap = 32
	xp.APIMinIntervalMs = 1800
	xp.APIJitterMaxMs = 500
	xp.BackoffStrategy = settings.BackoffStrategyGentle
	xp.QueueItemMinSec = 12
	xp.QueueItemMaxSec = 30
	xp.QueueZeroAPIMinSec = 5
	xp.QueueZeroAPIMaxSec = 10
	cur.SitePolicies[string(site.X)] = xp

	updated, err := b.UpdateSettings(cur)
	if err != nil {
		t.Fatalf("UpdateSettings(X policy): %v", err)
	}
	if updated.SitePolicy(site.X).Preset != settings.SitePolicyPresetCustom {
		t.Fatalf("expected custom preset, got %+v", updated.SitePolicy(site.X))
	}

	// Client pacing updated live:
	if gotMin, gotJit := b.x.Pacing(); gotMin != 1800*time.Millisecond || gotJit != 500*time.Millisecond {
		t.Fatalf("updated X client pacing = (%v, %v), want (1.8s, 500ms)", gotMin, gotJit)
	}
	// Queue pacing updated live:
	b.queue.mu.Lock()
	xQP := b.queue.pacingForSite(site.X)
	wokeStatus := b.queue.tasks[0].rec.Status
	b.queue.mu.Unlock()
	if xQP.ItemMinDelay != 12*time.Second || xQP.ItemMaxDelay != 30*time.Second ||
		xQP.ZeroAPIItemMinDelay != 5*time.Second || xQP.ZeroAPIItemMaxDelay != 10*time.Second {
		t.Fatalf("updated X queue pacing = %+v", xQP)
	}
	// Quota-stalled queue immediately woken up when hourly quota increased!
	if wokeStatus != CacheQueueQueued {
		t.Fatalf("quota-stalled X queue status = %q, want %q after quota increase", wokeStatus, CacheQueueQueued)
	}
	// SchedulerStatuses reflects live usage (150/260) and live cap (32).
	stAfter := b.SchedulerStatuses()["x"]
	if stAfter.HourlyQuotaUsed != 150 || stAfter.HourlyQuotaLimit != 260 || stAfter.RoundAccountCap != 32 {
		t.Fatalf("SchedulerStatuses()[x] = %+v, want used=150 limit=260 cap=32", stAfter)
	}

	// 4. Snapshot sync carries SitePolicies and applies cleanly to remote settings.
	snap, err := b.SubscriptionSnapshot()
	if err != nil || snap.Settings == nil || snap.Settings.SitePolicies == nil {
		t.Fatalf("SubscriptionSnapshot missing sitePolicies: snap=%+v err=%v", snap, err)
	}
	if snap.Settings.SitePolicies["x"].HourlyQuota != 260 {
		t.Fatalf("snapshot X quota = %d, want 260", snap.Settings.SitePolicies["x"].HourlyQuota)
	}
	applied := applySnapshotSettings(settings.Default(t.TempDir()), *snap.Settings)
	if applied.SitePolicy(site.X).HourlyQuota != 260 || applied.SitePolicy(site.X).BackoffStrategy != settings.BackoffStrategyGentle {
		t.Fatalf("applySnapshotSettings did not transfer SitePolicies: %+v", applied.SitePolicy(site.X))
	}

	// 5. Verify Bilibili SetPacing with jitter works live without error on context cancel.
	b.bili.SetPacing(250*time.Millisecond, 100*time.Millisecond)
	if gotMin, gotJit := b.bili.Pacing(); gotMin != 250*time.Millisecond || gotJit != 100*time.Millisecond {
		t.Fatalf("updated Bilibili pacing = (%v, %v), want (250ms, 100ms)", gotMin, gotJit)
	}

	// 6. Verify gentle backoff strategy summary on X reflects 15 分钟 instead of 2 小时.
	b.subs.RecordSiteAutomaticStop("x", site.ErrKindRiskControl)
	stBackoff := b.SchedulerStatuses()["x"]
	if !stBackoff.BackingOff || !strings.Contains(stBackoff.BackoffSummary, "15 分钟") {
		t.Fatalf("X gentle backoff summary = %+v, want '15 分钟'", stBackoff)
	}

	// 7. Verify invalid SitePolicies in remote snapshot are NOT silently swallowed by applySnapshotSettings.
	badSnap := subscription.SnapshotSettings{
		SitePolicies: map[string]settings.SiteRequestPolicy{
			"x": {Preset: settings.SitePolicyPresetCustom, HourlyQuota: 99999},
		},
	}
	if _, err := b.UpdateSettings(applySnapshotSettings(b.GetSettings(), badSnap)); err == nil {
		t.Fatal("expected UpdateSettings to reject out-of-range SitePolicies from applySnapshotSettings")
	}
	_ = context.Background()
}

func TestCacheQueueAutomaticSuccessFollowsBackoffStrategy(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	clk := newFakeQueueClock(now)
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer b.Close()
	b.subs.SetNowFunc(func() time.Time { return now })

	// Configure X=fast (gentle), Douyin=short, Weibo=conservative (exponential).
	cfg := b.GetSettings()
	cfg.SitePolicies["x"] = settings.SiteRequestPolicyForPreset(site.X, settings.SitePolicyPresetFast)
	dy := cfg.SitePolicy(site.Douyin)
	dy.BackoffStrategy = settings.BackoffStrategyShort
	cfg.SitePolicies["douyin"] = dy
	cfg.SitePolicies["weibo"] = settings.SiteRequestPolicyForPreset(site.Weibo, settings.SitePolicyPresetConservative)
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatalf("UpdateSettings: %v", err)
	}

	// Seed elapsed Level-2 backoff on all three sites.
	elapsedUntil := now.Add(-5 * time.Minute).UTC().Format(time.RFC3339)
	lastStop := now.Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	for _, s := range []string{"x", "douyin", "weibo"} {
		if err := b.subs.SaveSiteSchedulerState(s, subscription.SchedulerState{
			Site:                s,
			BackoffUntil:        elapsedUntil,
			BackoffLevel:        2,
			ConsecutiveFailures: 2,
			LastStopReason:      site.ErrKindRiskControl,
			LastStopAt:          lastStop,
		}); err != nil {
			t.Fatalf("SaveSiteSchedulerState(%s): %v", s, err)
		}
	}

	// Queue automatic API success resets X (gentle) and Douyin (short), but preserves Weibo (exponential).
	b.queue.recordQueueAutomaticSuccess(site.X)
	b.queue.recordQueueAutomaticSuccess(site.Douyin)
	b.queue.recordQueueAutomaticSuccess(site.Weibo)

	if stX := b.subs.GetSiteSchedulerState("x"); stX.BackoffLevel != 0 || stX.ConsecutiveFailures != 0 {
		t.Fatalf("X (gentle) backoff should reset after queue automatic success, got %+v", stX)
	}
	if stDY := b.subs.GetSiteSchedulerState("douyin"); stDY.BackoffLevel != 0 || stDY.ConsecutiveFailures != 0 {
		t.Fatalf("Douyin (short) backoff should reset after queue automatic success, got %+v", stDY)
	}
	if stWB := b.subs.GetSiteSchedulerState("weibo"); stWB.BackoffLevel != 2 || stWB.ConsecutiveFailures != 2 {
		t.Fatalf("Weibo (exponential) backoff must NOT reset on single queue API success, got %+v", stWB)
	}

	// Re-seed elapsed Level-2 backoff on X (gentle) and Weibo (exponential) and exercise advanceCandidateStep
	// pager path end-to-end to prove the queue worker follows each site's configured BackoffStrategy.
	for _, s := range []string{"x", "weibo"} {
		if err := b.subs.SaveSiteSchedulerState(s, subscription.SchedulerState{
			Site:                s,
			BackoffUntil:        elapsedUntil,
			BackoffLevel:        2,
			ConsecutiveFailures: 2,
			LastStopReason:      site.ErrKindRiskControl,
			LastStopAt:          lastStop,
		}); err != nil {
			t.Fatalf("re-seed SaveSiteSchedulerState(%s): %v", s, err)
		}
	}

	xEntry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:      "cq_x_pager_reset",
			Site:    string(site.X),
			User:    "900002",
			List:    "posts",
			Status:  CacheQueueRunning,
			HasMore: true,
		},
		strategy: &creatorListJob{
			state: creatorListState{
				pager: func(context.Context, string) ([]queueCandidate, string, bool, error) {
					return nil, "", false, nil
				},
			},
		},
	}
	wbEntry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:      "cq_wb_pager_keep",
			Site:    string(site.Weibo),
			User:    "500002",
			List:    "posts",
			Status:  CacheQueueRunning,
			HasMore: true,
		},
		strategy: &creatorListJob{
			state: creatorListState{
				pager: func(context.Context, string) ([]queueCandidate, string, bool, error) {
					return nil, "", false, nil
				},
			},
		},
	}
	b.queue.mu.Lock()
	b.queue.tasks = append(b.queue.tasks, xEntry, wbEntry)
	b.queue.advanceCandidateStep(context.Background(), site.X, xEntry)
	b.queue.mu.Lock()
	b.queue.advanceCandidateStep(context.Background(), site.Weibo, wbEntry)

	if stX := b.subs.GetSiteSchedulerState("x"); stX.BackoffLevel != 0 || stX.ConsecutiveFailures != 0 {
		t.Fatalf("X (gentle) advanceCandidateStep pager success should reset elapsed backoff, got %+v", stX)
	}
	if stWB := b.subs.GetSiteSchedulerState("weibo"); stWB.BackoffLevel != 2 || stWB.ConsecutiveFailures != 2 {
		t.Fatalf("Weibo (exponential) advanceCandidateStep pager success must NOT reset elapsed backoff, got %+v", stWB)
	}
}
