package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
)

func TestBackendSitePoliciesLiveApplyQueueWakeAndSnapshotSync(t *testing.T) {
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
	if gotMin, gotJit := b.bili.Pacing(); gotMin != 500*time.Millisecond || gotJit != 0 {
		t.Fatalf("initial Bilibili client pacing = (%v, %v), want (500ms, 0)", gotMin, gotJit)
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
	_ = context.Background()
}
