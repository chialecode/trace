package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/testutil"
)

type stubQueueJobStrategy struct {
	kind                 queueJobKind
	priority             queueJobPriority
	visibleWhenLoggedOut bool
	requiresLogin        bool
	bypassBackoff        bool
	errorPolicyFn        func(rec cacheQueueRecord, err error) queueErrorDecision
	stepFn               func(ctx context.Context, env *queueStepEnv) stepOutcome
	onItemFinishedFn     func(m *cacheQueueManager, entry *cacheQueueEntry, itemKey string, cached bool) (cacheQueueRecord, bool)
	onCompleteFn         func(entry *cacheQueueEntry)
	onCompleteCalled     int
}

func (s *stubQueueJobStrategy) Kind() queueJobKind         { return s.kind }
func (s *stubQueueJobStrategy) Priority() queueJobPriority { return s.priority }
func (s *stubQueueJobStrategy) VisibleWhenLoggedOut(cacheQueueRecord) bool {
	return s.visibleWhenLoggedOut
}
func (s *stubQueueJobStrategy) ListLabel(cacheQueueRecord) string           { return string(s.kind) }
func (s *stubQueueJobStrategy) CompletedStatusText(cacheQueueRecord) string { return "已完成" }
func (s *stubQueueJobStrategy) RequiresLogin(cacheQueueRecord) bool         { return s.requiresLogin }
func (s *stubQueueJobStrategy) BypassBackoff(cacheQueueRecord) bool         { return s.bypassBackoff }
func (s *stubQueueJobStrategy) StartupPause(*Backend, cacheQueueRecord) (string, string, bool) {
	return "", "", false
}
func (s *stubQueueJobStrategy) ErrorPolicy(rec cacheQueueRecord, err error) queueErrorDecision {
	if s.errorPolicyFn != nil {
		return s.errorPolicyFn(rec, err)
	}
	return (&creatorListJob{}).ErrorPolicy(rec, err)
}
func (s *stubQueueJobStrategy) OnResumeLocked(*cacheQueueRecord)                               {}
func (s *stubQueueJobStrategy) OnPhaseBFinished(*Backend, cacheQueueRecord, queuePhaseBResult) {}
func (s *stubQueueJobStrategy) Step(ctx context.Context, env *queueStepEnv) stepOutcome {
	if s.stepFn != nil {
		return s.stepFn(ctx, env)
	}
	return stepOutcome{kind: stepContinue}
}
func (s *stubQueueJobStrategy) OnItemFinishedLocked(m *cacheQueueManager, entry *cacheQueueEntry, itemKey string, cached bool) (cacheQueueRecord, bool) {
	if s.onItemFinishedFn != nil {
		return s.onItemFinishedFn(m, entry, itemKey, cached)
	}
	return cacheQueueRecord{}, false
}
func (s *stubQueueJobStrategy) OnCompleteLocked(entry *cacheQueueEntry) {
	s.onCompleteCalled++
	if s.onCompleteFn != nil {
		s.onCompleteFn(entry)
	}
}

func TestCacheQueueStrategyDispatchAndPolicies(t *testing.T) {
	t.Parallel()

	t.Run("dispatch_and_metadata_for_all_four_families", func(t *testing.T) {
		creatorRec := cacheQueueRecord{Site: "bilibili", List: "videos", Origin: ""}
		fullCacheRec := cacheQueueRecord{Site: "bilibili", List: "videos", Origin: QueueOriginFullCache}
		qrDelayedRec := cacheQueueRecord{Site: "douyin", List: CacheQueueListQualityRecheck, Kind: CacheQueueKindQualityRecheck, Origin: CacheQueueOriginDelayedRecheck}
		qrStockRec := cacheQueueRecord{Site: "douyin", List: CacheQueueListQualityRecheck, Kind: CacheQueueKindQualityRecheck, Origin: CacheQueueOriginStockRecheck}
		wbFastRec := cacheQueueRecord{Site: "weibo", List: CacheQueueListWeiboBackfill, Kind: CacheQueueKindWeiboBackfill, Status: CacheQueueWaiting, BackfillPhase: backfillPhaseFastCDN}
		wbAPIRec := cacheQueueRecord{Site: "weibo", List: CacheQueueListWeiboBackfill, Kind: CacheQueueKindWeiboBackfill, Status: CacheQueueWaiting, BackfillPhase: backfillPhaseFallbackDetail}
		biliOffRec := cacheQueueRecord{Site: "bilibili", List: CacheQueueListSiteBackfill, Kind: CacheQueueKindSiteBackfill, BackfillPhase: backfillPhaseOfflineAudio}
		biliStdRec := cacheQueueRecord{Site: "bilibili", List: CacheQueueListSiteBackfill, Kind: CacheQueueKindSiteBackfill, BackfillPhase: backfillPhaseSiteStandard}

		sCreator := newQueueJobStrategy(creatorRec)
		if _, ok := sCreator.(*creatorListJob); !ok || sCreator.Kind() != queueJobKindCreatorList || sCreator.Priority() != queuePriorityNormal {
			t.Fatalf("unexpected creatorList strategy: %T kind=%s pri=%d", sCreator, sCreator.Kind(), sCreator.Priority())
		}
		if sCreator.VisibleWhenLoggedOut(creatorRec) || !sCreator.RequiresLogin(creatorRec) || sCreator.BypassBackoff(creatorRec) {
			t.Fatalf("unexpected creatorList gates")
		}
		if got := sCreator.ListLabel(fullCacheRec); got != "定期全部缓存 · 投稿" {
			t.Fatalf("full_cache ListLabel = %q", got)
		}

		sQR := newQueueJobStrategy(qrDelayedRec)
		if _, ok := sQR.(*qualityRecheckJob); !ok || sQR.Kind() != queueJobKindQualityRecheck || sQR.Priority() != queuePriorityLow {
			t.Fatalf("unexpected qualityRecheck strategy: %T kind=%s pri=%d", sQR, sQR.Kind(), sQR.Priority())
		}
		if sQR.VisibleWhenLoggedOut(qrDelayedRec) || !sQR.RequiresLogin(qrDelayedRec) || sQR.BypassBackoff(qrDelayedRec) {
			t.Fatalf("unexpected qualityRecheck gates")
		}
		if sQR.ListLabel(qrDelayedRec) != "画质延迟复查" || sQR.ListLabel(qrStockRec) != "存量画质复查" {
			t.Fatalf("unexpected qualityRecheck labels: delayed=%q stock=%q", sQR.ListLabel(qrDelayedRec), sQR.ListLabel(qrStockRec))
		}
		if sQR.CompletedStatusText(qrDelayedRec) != "已完成画质复查" {
			t.Fatalf("qualityRecheck CompletedStatusText = %q", sQR.CompletedStatusText(qrDelayedRec))
		}

		sWB := newQueueJobStrategy(wbFastRec)
		if _, ok := sWB.(*weiboBackfillJob); !ok || sWB.Kind() != queueJobKindWeiboBackfill || sWB.Priority() != queuePriorityLow {
			t.Fatalf("unexpected weiboBackfill strategy: %T kind=%s pri=%d", sWB, sWB.Kind(), sWB.Priority())
		}
		if sWB.VisibleWhenLoggedOut(wbFastRec) || sWB.RequiresLogin(wbFastRec) {
			t.Fatalf("unexpected weiboBackfill login/visibility")
		}
		if !sWB.BypassBackoff(wbFastRec) || sWB.BypassBackoff(wbAPIRec) {
			t.Fatalf("weiboBackfill BypassBackoff fast=%v api=%v, want true/false", sWB.BypassBackoff(wbFastRec), sWB.BypassBackoff(wbAPIRec))
		}

		sSite := newQueueJobStrategy(biliOffRec)
		if _, ok := sSite.(*siteBackfillJob); !ok || sSite.Kind() != queueJobKindSiteBackfill || sSite.Priority() != queuePriorityLow {
			t.Fatalf("unexpected siteBackfill strategy: %T kind=%s pri=%d", sSite, sSite.Kind(), sSite.Priority())
		}
		if !sSite.VisibleWhenLoggedOut(biliOffRec) {
			t.Fatal("siteBackfill should remain visible when logged out")
		}
		if sSite.RequiresLogin(biliOffRec) || !sSite.BypassBackoff(biliOffRec) {
			t.Fatal("bilibili offline_audio phase should not require login and should bypass backoff")
		}
		if !sSite.RequiresLogin(biliStdRec) || sSite.BypassBackoff(biliStdRec) {
			t.Fatal("bilibili site_standard phase should require login and not bypass backoff")
		}
	})

	t.Run("error_policy_classification", func(t *testing.T) {
		riskBili := &site.Error{Site: site.Bilibili, Kind: site.ErrKindRiskControl, Message: "412"}
		riskX := &site.Error{Site: site.X, Kind: site.ErrKindRiskControl, Message: "326"}
		authErr := &site.Error{Site: site.Douyin, Kind: site.ErrKindAuthRequired, Message: "expired"}
		storageErr := &site.Error{Site: site.Douyin, Kind: site.ErrKindStorage, Message: "disk full"}

		// creatorList: no risk isolation, no consec pause, retries transient network errors.
		cStrat := &creatorListJob{}
		cRec := cacheQueueRecord{Site: "bilibili", List: "videos"}
		if d := cStrat.ErrorPolicy(cRec, riskBili); d.action != queueErrorBackoff || d.isolateRiskFromSite || d.consecRiskPauseAt != 0 {
			t.Fatalf("creatorList risk policy = %+v", d)
		}
		if d := cStrat.ErrorPolicy(cRec, io.ErrUnexpectedEOF); d.action != queueErrorNetworkRetry {
			t.Fatalf("creatorList transient network policy = %+v, want queueErrorNetworkRetry", d)
		}
		if d := cStrat.ErrorPolicy(cRec, authErr); d.action != queueErrorAuthPause {
			t.Fatalf("creatorList auth policy = %+v, want queueErrorAuthPause", d)
		}

		// qualityRecheck: pauses on storage error, no risk isolation or consec pause.
		qrStrat := &qualityRecheckJob{}
		qrRec := cacheQueueRecord{Site: "douyin", List: CacheQueueListQualityRecheck}
		if d := qrStrat.ErrorPolicy(qrRec, storageErr); d.action != queueErrorStoragePause || d.pauseReason != "storage" {
			t.Fatalf("qualityRecheck storage policy = %+v", d)
		}
		if d := qrStrat.ErrorPolicy(qrRec, riskBili); d.action != queueErrorBackoff || d.isolateRiskFromSite || d.consecRiskPauseAt != 0 {
			t.Fatalf("qualityRecheck risk policy = %+v", d)
		}

		// siteBackfill: isolates risk on non-X sites, does NOT isolate on X, consec pause=2 on both.
		sbStrat := &siteBackfillJob{}
		if d := sbStrat.ErrorPolicy(cacheQueueRecord{Site: "bilibili", List: CacheQueueListSiteBackfill}, riskBili); d.action != queueErrorBackoff || !d.isolateRiskFromSite || d.consecRiskPauseAt != siteBackfillConsecRiskPauseThreshold {
			t.Fatalf("siteBackfill(bilibili) risk policy = %+v", d)
		}
		if d := sbStrat.ErrorPolicy(cacheQueueRecord{Site: "x", List: CacheQueueListSiteBackfill}, riskX); d.action != queueErrorBackoff || d.isolateRiskFromSite || d.consecRiskPauseAt != siteBackfillConsecRiskPauseThreshold {
			t.Fatalf("siteBackfill(x) risk policy = %+v", d)
		}

		// weiboBackfill: isolates risk, consec pause=2, and uses Weibo-specific auth stopReason.
		wbStrat := &weiboBackfillJob{}
		wbRec := cacheQueueRecord{Site: "weibo", List: CacheQueueListWeiboBackfill}
		if d := wbStrat.ErrorPolicy(wbRec, riskBili); d.action != queueErrorBackoff || !d.isolateRiskFromSite || d.consecRiskPauseAt != siteBackfillConsecRiskPauseThreshold {
			t.Fatalf("weiboBackfill risk policy = %+v", d)
		}
		if d := wbStrat.ErrorPolicy(wbRec, authErr); d.action != queueErrorAuthPause || d.stopReason != "微博登录已失效，重新登录后自动继续" {
			t.Fatalf("weiboBackfill auth policy = %+v", d)
		}
		if d := wbStrat.ErrorPolicy(wbRec, storageErr); d.action != queueErrorStoragePause || d.pauseReason != "storage" {
			t.Fatalf("weiboBackfill storage policy = %+v", d)
		}
	})

	t.Run("startup_pause_for_disabled_delayed_quality_recheck", func(t *testing.T) {
		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
		})
		testutil.NoError(t, err)
		defer b.Close()

		cur := b.GetSettings()
		cur.DelayedQualityRecheck = false
		if _, err := b.UpdateSettings(cur); err != nil {
			t.Fatal(err)
		}

		qr := &qualityRecheckJob{}
		delayedRec := cacheQueueRecord{Site: "douyin", List: CacheQueueListQualityRecheck, Origin: CacheQueueOriginDelayedRecheck}
		stockRec := cacheQueueRecord{Site: "douyin", List: CacheQueueListQualityRecheck, Origin: CacheQueueOriginStockRecheck}
		if reason, _, pause := qr.StartupPause(b, delayedRec); !pause || reason != "setting_disabled" {
			t.Fatalf("StartupPause(delayed, disabled) = (%q, %v), want setting_disabled/true", reason, pause)
		}
		if _, _, pause := qr.StartupPause(b, stockRec); pause {
			t.Fatal("StartupPause(stock, disabled) must NOT pause stock_recheck")
		}
	})
}

func TestCacheQueueStrategyPrioritySelectionAndPreemption(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	clk := newFakeQueueClock(now)
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
		CacheQueueRand:   func(int) int { return 0 },
	})
	testutil.NoError(t, err)
	defer b.Close()

	// 1. Logged out on Bilibili: normal-priority creator_list is auth-paused,
	// allowing low-priority offline_audio site_backfill to be selected.
	creatorEntry := &cacheQueueEntry{
		rec:      cacheQueueRecord{ID: "cq_bili_creator", Site: "bilibili", User: "101", List: "videos", Status: CacheQueueQueued},
		strategy: &creatorListJob{},
	}
	offlineBF := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID: "cq_bili_off_bf", Site: "bilibili", User: CacheQueueBackfillUser,
			List: CacheQueueListSiteBackfill, Kind: CacheQueueKindSiteBackfill,
			BackfillPhase: backfillPhaseOfflineAudio, Status: CacheQueueQueued,
		},
		strategy: &siteBackfillJob{},
	}
	b.queue.mu.Lock()
	b.queue.tasks = []*cacheQueueEntry{offlineBF, creatorEntry}
	picked, notify := b.queue.selectActiveSiteEntryLocked(site.Bilibili)
	b.queue.mu.Unlock()

	if picked != offlineBF {
		t.Fatalf("picked = %v, want offlineBF", picked)
	}
	if creatorEntry.rec.Status != CacheQueuePaused || creatorEntry.rec.PauseReason != "auth_required" {
		t.Fatalf("creatorEntry should be auth_paused, got status=%s reason=%s", creatorEntry.rec.Status, creatorEntry.rec.PauseReason)
	}
	if offlineBF.rec.Status != CacheQueueRunning || len(notify) != 2 {
		t.Fatalf("offlineBF status=%s notifyLen=%d, want running / 2", offlineBF.rec.Status, len(notify))
	}

	// 2. Logged in on Douyin: normal-priority creator_list runs ahead of earlier-queued
	// quality_recheck and site_backfill, and FIFO holds within the same tier.
	seedDouyinLogin(t, b)
	dyQR := &cacheQueueEntry{
		rec:      cacheQueueRecord{ID: "cq_dy_qr", Site: "douyin", User: CacheQueueRecheckUser, List: CacheQueueListQualityRecheck, Kind: CacheQueueKindQualityRecheck, Status: CacheQueueQueued},
		strategy: &qualityRecheckJob{},
	}
	dyBF := &cacheQueueEntry{
		rec:      cacheQueueRecord{ID: "cq_dy_bf", Site: "douyin", User: CacheQueueBackfillUser, List: CacheQueueListSiteBackfill, Kind: CacheQueueKindSiteBackfill, Status: CacheQueueQueued},
		strategy: &siteBackfillJob{},
	}
	dyCreator1 := &cacheQueueEntry{
		rec:      cacheQueueRecord{ID: "cq_dy_c1", Site: "douyin", User: "sec1", List: "works", Status: CacheQueueQueued},
		strategy: &creatorListJob{},
	}
	dyCreator2 := &cacheQueueEntry{
		rec:      cacheQueueRecord{ID: "cq_dy_c2", Site: "douyin", User: "sec2", List: "works", Status: CacheQueueQueued},
		strategy: &creatorListJob{},
	}
	b.queue.mu.Lock()
	b.queue.tasks = []*cacheQueueEntry{dyQR, dyBF, dyCreator1, dyCreator2}
	if !b.queue.hasEarlierRunnableOnSiteLocked(site.Douyin, dyQR) {
		t.Fatal("low-priority dyQR should see higher-priority dyCreator1 as earlier runnable")
	}
	if b.queue.hasEarlierRunnableOnSiteLocked(site.Douyin, dyCreator1) {
		t.Fatal("first normal-priority dyCreator1 must NOT be preempted by earlier low-priority entries")
	}
	if !b.queue.hasEarlierRunnableOnSiteLocked(site.Douyin, dyCreator2) {
		t.Fatal("second normal-priority dyCreator2 should see dyCreator1 as earlier runnable")
	}
	pickedDy, _ := b.queue.selectActiveSiteEntryLocked(site.Douyin)
	b.queue.mu.Unlock()
	if pickedDy != dyCreator1 {
		t.Fatalf("pickedDy = %v, want dyCreator1", pickedDy)
	}
}

func TestCacheQueueStrategyStepOutcomeTransitions(t *testing.T) {
	t.Parallel()

	baseNow := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	newTestQueue := func(t *testing.T) (*Backend, *fakeQueueClock) {
		t.Helper()
		clk := newFakeQueueClock(baseNow)
		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
		})
		testutil.NoError(t, err)
		t.Cleanup(func() { _ = b.Close() })
		return b, clk
	}

	t.Run("stepContinue_flushes_side_effects_unlocked_before_notify", func(t *testing.T) {
		b, _ := newTestQueue(t)
		var order []string
		unsub := b.events.Subscribe(func(ev Event) {
			if ev.Type == EventCacheQueueUpdated {
				// Verify m.mu is NOT held during notifyState (calling ListCacheQueue acquires m.mu).
				_ = b.ListCacheQueue()
				order = append(order, "notify:"+ev.Message)
			}
		})
		defer unsub()

		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{ID: "cq_cont", Site: "bilibili", User: "1", List: "videos", Status: CacheQueueRunning},
			strategy: &stubQueueJobStrategy{
				kind:     queueJobKindCreatorList,
				priority: queuePriorityNormal,
				stepFn: func(context.Context, *queueStepEnv) stepOutcome {
					return stepOutcome{
						kind:   stepContinue,
						saveOp: "test_continue",
						notify: true,
						postActions: []func(){func() {
							// Acquire m.mu to prove we are unlocked.
							b.queue.mu.Lock()
							b.queue.mu.Unlock()
							order = append(order, "postAction")
						}},
						afterUnlock: func() {
							order = append(order, "afterUnlock")
						},
					}
				},
			},
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}
		b.queue.runStrategyStepLocked(context.Background(), site.Bilibili, entry)

		wantOrder := []string{"postAction", "afterUnlock", "notify:cq_cont:running"}
		if !slices.Equal(order, wantOrder) {
			t.Fatalf("side-effect order = %v, want %v", order, wantOrder)
		}
	})

	t.Run("stepWait_explicit_and_yield_when_preempted", func(t *testing.T) {
		b, _ := newTestQueue(t)
		highPri := &cacheQueueEntry{
			rec:      cacheQueueRecord{ID: "cq_hi", Site: "douyin", User: "u1", List: "works", Status: CacheQueueQueued},
			strategy: &creatorListJob{},
		}
		lowPri := &cacheQueueEntry{
			rec: cacheQueueRecord{ID: "cq_lo", Site: "douyin", User: CacheQueueRecheckUser, List: CacheQueueListQualityRecheck, Kind: CacheQueueKindQualityRecheck, Status: CacheQueueRunning},
			strategy: &stubQueueJobStrategy{
				kind:     queueJobKindQualityRecheck,
				priority: queuePriorityLow,
				stepFn: func(context.Context, *queueStepEnv) stepOutcome {
					return stepOutcome{
						kind:             stepWait,
						waitDelay:        30 * time.Second,
						yieldIfPreempted: true,
						waitReason:       "waiting",
					}
				},
			},
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{lowPri, highPri}
		b.queue.runStrategyStepLocked(context.Background(), site.Douyin, lowPri)

		b.queue.mu.Lock()
		gotStatus := lowPri.rec.Status
		gotCooldown := b.queue.siteCooldownUntil[site.Douyin]
		b.queue.mu.Unlock()
		if gotStatus != CacheQueueQueued {
			t.Fatalf("preempted lowPri status = %q, want queued", gotStatus)
		}
		if !gotCooldown.Equal(baseNow.Add(30 * time.Second)) {
			t.Fatalf("recorded siteCooldownUntil = %v, want %v", gotCooldown, baseNow.Add(30*time.Second))
		}
	})

	t.Run("stepBackoff_applies_consecutive_risk_pause_policy", func(t *testing.T) {
		b, _ := newTestQueue(t)
		riskErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindRiskControl, Message: "412"}
		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID: "cq_bf_risk", Site: "bilibili", User: CacheQueueBackfillUser,
				List: CacheQueueListSiteBackfill, Kind: CacheQueueKindSiteBackfill,
				Status: CacheQueueRunning,
			},
			strategy: &stubQueueJobStrategy{
				kind:          queueJobKindSiteBackfill,
				priority:      queuePriorityLow,
				errorPolicyFn: backfillErrorPolicy,
				stepFn: func(context.Context, *queueStepEnv) stepOutcome {
					return stepOutcome{kind: stepBackoff, errKind: site.ErrKindRiskControl, err: riskErr}
				},
			},
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}
		// 1st consecutive risk_control -> waiting_backoff, isolated from site-wide backoff.
		b.queue.runStrategyStepLocked(context.Background(), site.Bilibili, entry)
		if entry.rec.Status != CacheQueueWaitingBackoff || entry.rec.BackfillConsecRiskStops != 1 {
			t.Fatalf("after 1st risk: status=%s consec=%d", entry.rec.Status, entry.rec.BackfillConsecRiskStops)
		}
		if active, _ := b.subs.IsSiteInBackoff("bilibili"); active {
			t.Fatal("bilibili backfill risk_control must be isolated from site-wide backoff")
		}
		// 2nd consecutive risk_control -> self-paused with PauseReason=risk_control.
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueueRunning
		b.queue.runStrategyStepLocked(context.Background(), site.Bilibili, entry)
		if entry.rec.Status != CacheQueuePaused || entry.rec.PauseReason != "risk_control" {
			t.Fatalf("after 2nd risk: status=%s pauseReason=%q, want paused/risk_control", entry.rec.Status, entry.rec.PauseReason)
		}
	})

	t.Run("stepPause_single_and_siteWide_and_stepStop", func(t *testing.T) {
		b, _ := newTestQueue(t)
		e1 := &cacheQueueEntry{
			rec: cacheQueueRecord{ID: "cq_p1", Site: "weibo", User: "1", List: "posts", Status: CacheQueueRunning, ActiveItemKey: "weibo:dynamic:1", ActiveTitle: "T"},
			strategy: &stubQueueJobStrategy{
				kind: queueJobKindQualityRecheck,
				stepFn: func(context.Context, *queueStepEnv) stepOutcome {
					return stepOutcome{kind: stepPause, pauseReason: "storage", stopReason: "disk full", clearActive: true}
				},
			},
		}
		e2 := &cacheQueueEntry{
			rec:      cacheQueueRecord{ID: "cq_p2", Site: "weibo", User: "2", List: "posts", Status: CacheQueueQueued},
			strategy: &creatorListJob{},
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{e1, e2}
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, e1)
		if e1.rec.Status != CacheQueuePaused || e1.rec.PauseReason != "storage" || e1.rec.ActiveItemKey != "" || e2.rec.Status != CacheQueueQueued {
			t.Fatalf("single pause: e1=%+v e2.status=%s", e1.rec, e2.rec.Status)
		}

		// Site-wide auth pause pauses e2 too.
		e1.rec.Status = CacheQueueRunning
		e1.strategy = &stubQueueJobStrategy{
			kind: queueJobKindCreatorList,
			stepFn: func(context.Context, *queueStepEnv) stepOutcome {
				return stepOutcome{kind: stepPause, pauseReason: "auth_required", stopReason: "expired", siteWidePause: true}
			},
		}
		b.queue.mu.Lock()
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, e1)
		if e1.rec.Status != CacheQueuePaused || e2.rec.Status != CacheQueuePaused || e2.rec.PauseReason != "auth_required" {
			t.Fatalf("siteWide pause: e1.status=%s e2.status=%s e2.reason=%s", e1.rec.Status, e2.rec.Status, e2.rec.PauseReason)
		}

		// stepStop.
		e2.rec.Status = CacheQueueRunning
		e2.strategy = &stubQueueJobStrategy{
			kind: queueJobKindCreatorList,
			stepFn: func(context.Context, *queueStepEnv) stepOutcome {
				return stepOutcome{kind: stepStop, stopReason: "fatal pager err", saveOp: "test_stop"}
			},
		}
		b.queue.mu.Lock()
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, e2)
		if e2.rec.Status != CacheQueueStopped || e2.rec.StopReason != "fatal pager err" {
			t.Fatalf("stepStop: status=%s reason=%q", e2.rec.Status, e2.rec.StopReason)
		}
	})

	t.Run("stepEnqueued_stepItemDone_stepComplete_stepAborted", func(t *testing.T) {
		b, _ := newTestQueue(t)
		strat := &stubQueueJobStrategy{
			kind:     queueJobKindCreatorList,
			priority: queuePriorityNormal,
		}
		entry := &cacheQueueEntry{
			rec:      cacheQueueRecord{ID: "cq_life", Site: "x", User: "100", List: "posts", Status: CacheQueueRunning, RestThreshold: 10},
			strategy: strat,
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}

		// 1. stepEnqueued
		strat.stepFn = func(context.Context, *queueStepEnv) stepOutcome {
			return stepOutcome{
				kind:            stepEnqueued,
				enqueued:        queueEnqueued{taskIDs: []string{"dl_1"}, pendingPages: []int{2, 3}},
				itemKey:         "x:dynamic:1001",
				title:           "Post 1",
				zeroAPI:         true,
				keepManualProbe: true,
			}
		}
		b.queue.runStrategyStepLocked(context.Background(), site.X, entry)
		if !slices.Equal(entry.rec.ActiveDownloadIDs, []string{"dl_1"}) || !slices.Equal(entry.rec.ActivePendingPages, []int{2, 3}) ||
			!entry.rt.lastItemZeroAPI || !entry.rt.manualProbeOnce {
			t.Fatalf("stepEnqueued state mismatch: rec=%+v rt=%+v", entry.rec, entry.rt)
		}

		// 2. stepItemDone (cached=true, zeroAPI=true -> does not increment SinceRestCount)
		b.queue.mu.Lock()
		entry.rec.ActiveDownloadIDs = nil
		entry.rec.ActivePendingPages = nil
		entry.rt.manualProbeOnce = false
		strat.stepFn = func(context.Context, *queueStepEnv) stepOutcome {
			return stepOutcome{
				kind:    stepItemDone,
				itemKey: "x:dynamic:1001",
				title:   "Post 1",
				cached:  true,
				zeroAPI: true,
			}
		}
		b.queue.runStrategyStepLocked(context.Background(), site.X, entry)
		if entry.rec.Status != CacheQueueWaiting || entry.rec.CachedCount != 1 || entry.rec.SinceRestCount != 0 {
			t.Fatalf("stepItemDone state mismatch: status=%s cached=%d sinceRest=%d", entry.rec.Status, entry.rec.CachedCount, entry.rec.SinceRestCount)
		}

		// 3. stepComplete
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueueRunning
		strat.stepFn = func(context.Context, *queueStepEnv) stepOutcome {
			return stepOutcome{kind: stepComplete, note: "到达末尾"}
		}
		b.queue.runStrategyStepLocked(context.Background(), site.X, entry)
		if entry.rec.Status != CacheQueueCompleted || entry.rec.Note != "到达末尾" || strat.onCompleteCalled != 1 {
			t.Fatalf("stepComplete state mismatch: status=%s note=%q calls=%d", entry.rec.Status, entry.rec.Note, strat.onCompleteCalled)
		}

		// 4. stepAborted leaves externally paused status untouched.
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueuePaused
		entry.rec.PauseReason = "user"
		strat.stepFn = func(context.Context, *queueStepEnv) stepOutcome {
			return stepOutcome{kind: stepAborted}
		}
		b.queue.runStrategyStepLocked(context.Background(), site.X, entry)
		if entry.rec.Status != CacheQueuePaused || entry.rec.PauseReason != "user" {
			t.Fatalf("stepAborted altered status: %+v", entry.rec)
		}
	})
}

func TestCacheQueueStrategyTypedStateDecoupling(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	clk := newFakeQueueClock(now)
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
		CacheQueueRand:   func(int) int { return 0 },
	})
	testutil.NoError(t, err)
	defer b.Close()

	// 1. creatorListJob: typed state handles pager retries & exhausted non-advanceable completion.
	clJob := &creatorListJob{
		state: creatorListState{
			pageLoaded:          true,
			pageItems:           []queueCandidate{{key: "x:dynamic:1"}},
			pageIdx:             1,
			pageNextHasMore:     false,
			pageCompletionNote:  "已到达 X 时间线可见上限",
			pagerNetworkRetries: 3,
		},
	}
	clEntry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID: "cq_cl_state", Site: "x", User: "9001", List: "posts",
			Status: CacheQueueRunning, HasMore: true, ActiveItemKey: "x:dynamic:1",
		},
		strategy: clJob,
	}
	clJob.OnResumeLocked(&clEntry.rec)
	if clJob.state.pagerNetworkRetries != 0 {
		t.Fatalf("OnResumeLocked did not reset pagerNetworkRetries: %d", clJob.state.pagerNetworkRetries)
	}
	b.queue.mu.Lock()
	doneRec := b.queue.finishItemOutcomeLocked(clEntry, true)
	b.queue.mu.Unlock()
	if doneRec.Status != CacheQueueCompleted || doneRec.Note != "已到达 X 时间线可见上限" || clJob.state.pageLoaded {
		t.Fatalf("creatorListJob OnItemFinishedLocked completion failed: rec=%+v state=%+v", doneRec, clJob.state)
	}

	// 2. qualityRecheckJob: typed state tracks matched buffer independently of cacheQueueRuntime.
	qrJob := &qualityRecheckJob{
		state: qualityRecheckState{
			matched: []qualityRecheckMatchedItem{{itemKey: "douyin:video:2"}},
		},
	}
	qrEntry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID: "cq_qr_state", Site: "douyin", User: CacheQueueRecheckUser,
			List: CacheQueueListQualityRecheck, Kind: CacheQueueKindQualityRecheck,
			Origin:          CacheQueueOriginDelayedRecheck,
			RecheckItemKeys: []string{"douyin:video:1"},
			Status:          CacheQueueRunning,
			ActiveItemKey:   "douyin:video:1",
			RestThreshold:   10,
		},
		strategy: qrJob,
	}
	b.queue.mu.Lock()
	// Popping the last RecheckItemKeys while matched still has an item must NOT complete yet.
	midRec := b.queue.finishItemOutcomeLocked(qrEntry, false)
	if midRec.Status != CacheQueueWaiting || len(midRec.RecheckItemKeys) != 0 {
		b.queue.mu.Unlock()
		t.Fatalf("expected waiting while matched non-empty, got status=%s keys=%v", midRec.Status, midRec.RecheckItemKeys)
	}
	// Draining matched and finishing final item completes and clears typed state.
	qrJob.state.matched = nil
	qrEntry.rec.Status = CacheQueueRunning
	qrEntry.rec.ActiveItemKey = "douyin:video:2"
	finalRec := b.queue.finishItemOutcomeLocked(qrEntry, true)
	b.queue.mu.Unlock()
	if finalRec.Status != CacheQueueCompleted || finalRec.HasMore || len(qrJob.state.matched) != 0 {
		t.Fatalf("qualityRecheckJob completion failed: rec=%+v state=%+v", finalRec, qrJob.state)
	}

	// 3. OnPhaseBFinished stamps QualityRecheckedAt for qualityRecheck and due full_cache, not manual creator_list.
	itemDir := filepath.Join(b.GetSettings().CacheDir, "douyin", "sec_qr", "works", "7700001")
	testutil.NoError(t, os.MkdirAll(itemDir, 0o700))
	testutil.NoError(t, os.WriteFile(filepath.Join(itemDir, "video.mp4"), []byte("MP4_SYNTH"), 0o600))
	pubTs := now.Add(-48 * time.Hour).Unix()
	cachedAt := now.Add(-47 * time.Hour).Format(time.RFC3339)
	savedMeta, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Site:     "douyin",
		Kind:     "video",
		ID:       "video:7700001",
		RawID:    "7700001",
		PubTs:    pubTs,
		CachedAt: cachedAt,
		Status:   "complete",
		Title:    "PhaseB Hook Item",
		Author:   library.ItemAuthor{Site: "douyin", UID: "sec_qr", Name: "QR"},
		Media:    []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len("MP4_SYNTH"))}},
	})
	testutil.NoError(t, err)
	// Manual creator_list must NOT stamp QualityRecheckedAt.
	(&creatorListJob{}).OnPhaseBFinished(b, cacheQueueRecord{Site: "douyin", List: "works", Origin: ""}, queuePhaseBResult{
		itemKey: savedMeta.ItemKey, allSucceeded: true, now: now,
	})
	if afterManual, _, _ := b.lib.GetItem(savedMeta.ItemKey); afterManual.QualityRecheckedAt != "" {
		t.Fatalf("manual creator_list should not stamp QualityRecheckedAt, got %q", afterManual.QualityRecheckedAt)
	}
	// full_cache creator_list stamps QualityRecheckedAt when due.
	(&creatorListJob{}).OnPhaseBFinished(b, cacheQueueRecord{Site: "douyin", List: "works", Origin: QueueOriginFullCache}, queuePhaseBResult{
		itemKey: savedMeta.ItemKey, allSucceeded: true, now: now,
	})
	if afterFull, _, _ := b.lib.GetItem(savedMeta.ItemKey); afterFull.QualityRecheckedAt != now.Format(time.RFC3339) {
		t.Fatalf("full_cache OnPhaseBFinished QualityRecheckedAt = %q, want %q", afterFull.QualityRecheckedAt, now.Format(time.RFC3339))
	}
}

func TestCacheQueueV3SchemaRoundTripCompatibility(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	queuePath := filepath.Join(dir, cacheQueueFileName)
	nowStr := "2026-12-10T08:00:00Z"
	nextStr := "2026-12-10T08:05:00Z"

	// Canonical cache-queue.json v3 fixture covering all 4 job families and every persisted field.
	v3JSON := `{
  "version": 3,
  "tasks": [
    {
      "id": "cq_1111111111111111",
      "site": "bilibili",
      "user": "94697",
      "userName": "CreatorBili",
      "list": "videos",
      "origin": "full_cache",
      "cursor": "3",
      "hasMore": true,
      "processedKeys": ["bilibili:video:BV1test000001"],
      "cachedCount": 4,
      "skippedCount": 2,
      "sinceRestCount": 3,
      "restThreshold": 20,
      "activeDownloadIds": ["dl_bili_1"],
      "activePendingPages": [2, 3],
      "activeItemKey": "bilibili:video:BV1test000002",
      "activeTitle": "MultiPart",
      "recentItems": [
        {
          "itemKey": "bilibili:video:BV1test000001",
          "title": "DoneVideo",
          "cachedAt": "` + nowStr + `"
        }
      ],
      "status": "waiting",
      "stopReason": "等待下一条",
      "note": "ok",
      "nextRunAt": "` + nextStr + `",
      "createdAt": "` + nowStr + `",
      "updatedAt": "` + nowStr + `"
    },
    {
      "id": "cq_2222222222222222",
      "site": "douyin",
      "user": "quality_recheck",
      "userName": "画质延迟复查",
      "list": "quality_recheck",
      "kind": "quality_recheck",
      "origin": "delayed_recheck",
      "backfillPhase": "subscribed_timeline",
      "backfillTotal": 5,
      "backfillSubUids": ["MS4wLjABAAAA_qr01"],
      "backfillSubIndex": 1,
      "backfillSubCursor": "1700000000",
      "recheckItemKeys": ["douyin:video:7600000000000000001"],
      "hasMore": true,
      "cachedCount": 1,
      "skippedCount": 1,
      "restThreshold": 15,
      "status": "queued",
      "createdAt": "` + nowStr + `",
      "updatedAt": "` + nowStr + `"
    },
    {
      "id": "cq_3333333333333333",
      "site": "weibo",
      "user": "all",
      "userName": "历史缓存补全",
      "list": "weibo_backfill",
      "kind": "weibo_backfill",
      "origin": "backfill",
      "backfillPhase": "fast_cdn",
      "backfillTotal": 12,
      "backfillSubUids": ["500000001"],
      "backfillSubIndex": 1,
      "backfillSubCursor": "2:since_123",
      "backfillConsecRiskStops": 1,
      "hasMore": true,
      "cachedCount": 3,
      "skippedCount": 0,
      "restThreshold": 35,
      "status": "waiting_backoff",
      "stopReason": "等待退避结束",
      "nextRunAt": "` + nextStr + `",
      "createdAt": "` + nowStr + `",
      "updatedAt": "` + nowStr + `"
    },
    {
      "id": "cq_4444444444444444",
      "site": "x",
      "user": "all",
      "userName": "历史缓存补全",
      "list": "site_backfill",
      "kind": "site_backfill",
      "origin": "backfill",
      "backfillPhase": "site_standard",
      "backfillTotal": 8,
      "backfillSubUids": ["900000001"],
      "backfillSubIndex": 1,
      "backfillSubCursor": "DAAHCgAB/+SynthCursor99==",
      "backfillConsecRiskStops": 2,
      "hasMore": true,
      "cachedCount": 0,
      "skippedCount": 1,
      "restThreshold": 18,
      "status": "paused",
      "pauseReason": "risk_control",
      "stopReason": "已自动暂停",
      "createdAt": "` + nowStr + `",
      "updatedAt": "` + nowStr + `"
    }
  ]
}`

	testutil.NoError(t, os.WriteFile(queuePath, []byte(v3JSON), 0o600))

	m, backup, err := newCacheQueueManager(nil, queuePath, newFakeQueueClock(time.Now().UTC()), func(int) int { return 0 }, nil)
	if err != nil {
		t.Fatalf("newCacheQueueManager: %v", err)
	}
	if backup != "" {
		t.Fatalf("v3 load unexpectedly produced backup %q", backup)
	}
	if _, err := os.Stat(queuePath + ".premigrate-3"); !os.IsNotExist(err) {
		t.Fatalf("v3 load must not create premigrate backup, stat err=%v", err)
	}

	// Verify all 4 entries loaded and bound to their exact strategy implementations.
	if len(m.tasks) != 4 {
		t.Fatalf("loaded tasks = %d, want 4", len(m.tasks))
	}
	wantKinds := []queueJobKind{
		queueJobKindCreatorList,
		queueJobKindQualityRecheck,
		queueJobKindWeiboBackfill,
		queueJobKindSiteBackfill,
	}
	for i, want := range wantKinds {
		if got := m.tasks[i].ensureStrategy().Kind(); got != want {
			t.Fatalf("task[%d] strategy kind = %q, want %q", i, got, want)
		}
	}

	// Save back to disk and verify exact JSON structure/field compatibility (zero schema drift).
	m.mu.Lock()
	err = m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		t.Fatalf("saveLocked: %v", err)
	}

	reReadRaw, err := os.ReadFile(queuePath)
	testutil.NoError(t, err)
	var origObj, roundTripObj map[string]any
	testutil.NoError(t, json.Unmarshal([]byte(v3JSON), &origObj))
	testutil.NoError(t, json.Unmarshal(reReadRaw, &roundTripObj))
	if !reflect.DeepEqual(origObj, roundTripObj) {
		t.Fatalf("cache-queue.json v3 round-trip drift!\norig: %s\ngot:  %s", v3JSON, string(reReadRaw))
	}
}

func TestCacheQueueBackfillTypedStateDecoupling(t *testing.T) {
	t.Parallel()

	// 1. Verify cacheQueueRuntime holds strictly shared scheduler fields (zero backfill union fields).
	rtType := reflect.TypeOf(cacheQueueRuntime{})
	gotFields := make([]string, 0, rtType.NumField())
	for i := 0; i < rtType.NumField(); i++ {
		gotFields = append(gotFields, rtType.Field(i).Name)
	}
	wantFields := []string{
		"seenKeys",
		"nextPartEnqueuers",
		"resumePendingDownloads",
		"resumeNonUserDownloadsOnly",
		"downloadNetworkRetries",
		"lastItemZeroAPI",
		"manualProbeOnce",
		"stepCancel",
	}
	if !slices.Equal(gotFields, wantFields) {
		t.Fatalf("cacheQueueRuntime fields = %v, want strictly shared fields %v", gotFields, wantFields)
	}

	// 2. weiboBackfillJob owns weiboBackfillState independently and resets it + persisted fields on complete.
	wbJob := &weiboBackfillJob{
		state: weiboBackfillState{
			matched:        []backfillMatchedItem{{itemKey: "weibo:dynamic:500001", title: "Post 1"}},
			pendingCursor:  "2:since_99",
			pendingUIDDone: true,
		},
	}
	wbEntry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:                      "cq_wb_decouple",
			Site:                    "weibo",
			User:                    CacheQueueBackfillUser,
			List:                    CacheQueueListWeiboBackfill,
			Kind:                    CacheQueueKindWeiboBackfill,
			BackfillPhase:           backfillPhaseFastCDN,
			BackfillSubCursor:       "1:since_01",
			BackfillConsecRiskStops: 1,
			CachedCount:             3,
			SkippedCount:            2,
			ActiveItemKey:           "weibo:dynamic:500001",
			ActiveTitle:             "Post 1",
			HasMore:                 true,
			Status:                  CacheQueueRunning,
		},
		strategy: wbJob,
	}
	wbJob.OnItemFinishedLocked(nil, wbEntry, "weibo:dynamic:500001", true)
	if wbEntry.rec.BackfillConsecRiskStops != 0 {
		t.Fatalf("weiboBackfillJob OnItemFinishedLocked(cached=true) did not clear BackfillConsecRiskStops: %d", wbEntry.rec.BackfillConsecRiskStops)
	}
	wbEntry.rec.BackfillConsecRiskStops = 2
	wbJob.OnResumeLocked(&wbEntry.rec)
	if wbEntry.rec.BackfillConsecRiskStops != 0 {
		t.Fatalf("weiboBackfillJob OnResumeLocked did not clear BackfillConsecRiskStops: %d", wbEntry.rec.BackfillConsecRiskStops)
	}
	wbJob.OnCompleteLocked(wbEntry)
	if len(wbJob.state.matched) != 0 || wbJob.state.pendingCursor != "" || wbJob.state.pendingUIDDone {
		t.Fatalf("weiboBackfillJob OnCompleteLocked did not clear typed state: %+v", wbJob.state)
	}
	if wbEntry.rec.HasMore || wbEntry.rec.BackfillPhase != "" || wbEntry.rec.BackfillSubCursor != "" ||
		wbEntry.rec.ActiveItemKey != "" || wbEntry.rec.ActiveTitle != "" || wbEntry.rec.Note != "已补全 3 条，跳过 2 条" {
		t.Fatalf("weiboBackfillJob OnCompleteLocked record mismatch: %+v", wbEntry.rec)
	}

	// 3. siteBackfillJob owns siteBackfillState independently (matched, sub counters, pending cursor, offlineAudioDone).
	sbJob := &siteBackfillJob{
		state: siteBackfillState{
			timelineMatchBuffer: timelineMatchBuffer[siteBackfillMatchedItem]{
				matched:        []siteBackfillMatchedItem{{itemKey: "douyin:video:7001"}},
				subTotal:       40,
				subPages:       3,
				subZeroPages:   2,
				pendingCursor:  "cursor_next",
				pendingUIDDone: true,
			},
			offlineAudioDone: map[string]bool{"bilibili:video:BV1audio001": true},
		},
	}
	sbJob.resetSubCounters()
	if sbJob.state.subTotal != 0 || sbJob.state.subPages != 0 || sbJob.state.subZeroPages != 0 {
		t.Fatalf("siteBackfillJob resetSubCounters failed: %+v", sbJob.state)
	}
	if len(sbJob.state.matched) != 1 || !sbJob.state.offlineAudioDone["bilibili:video:BV1audio001"] {
		t.Fatalf("resetSubCounters unexpectedly cleared matched or offlineAudioDone: %+v", sbJob.state)
	}
	sbEntry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:                      "cq_sb_decouple",
			Site:                    "bilibili",
			User:                    CacheQueueBackfillUser,
			List:                    CacheQueueListSiteBackfill,
			Kind:                    CacheQueueKindSiteBackfill,
			BackfillPhase:           backfillPhaseOfflineAudio,
			BackfillSubCursor:       "cur",
			BackfillConsecRiskStops: 1,
			CachedCount:             4,
			SkippedCount:            1,
			ActiveItemKey:           "bilibili:video:BV1audio001",
			ActiveTitle:             "Audio Video",
			HasMore:                 true,
			Status:                  CacheQueueRunning,
		},
		strategy: sbJob,
	}
	sbJob.OnCompleteLocked(sbEntry)
	if len(sbJob.state.matched) != 0 || sbJob.state.pendingCursor != "" || sbJob.state.pendingUIDDone || len(sbJob.state.offlineAudioDone) != 0 {
		t.Fatalf("siteBackfillJob OnCompleteLocked did not clear typed state: %+v", sbJob.state)
	}
	if sbEntry.rec.HasMore || sbEntry.rec.BackfillPhase != "" || sbEntry.rec.BackfillSubCursor != "" ||
		sbEntry.rec.ActiveItemKey != "" || sbEntry.rec.Note != "已补全 4 条，跳过 1 条" {
		t.Fatalf("siteBackfillJob OnCompleteLocked record mismatch: %+v", sbEntry.rec)
	}
}

func TestWeiboBackfillStrategyDeclarativeOutcomes(t *testing.T) {
	t.Parallel()

	baseNow := time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	newWeiboEnv := func(t *testing.T, srvURL string) (*Backend, *fakeQueueClock) {
		t.Helper()
		clk := newFakeQueueClock(baseNow)
		opts := Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
		}
		if srvURL != "" {
			opts.WeiboOpts = weibo.ClientOptions{
				AllowLocalhost: true,
				MinInterval:    -1,
				JitterMax:      -1,
				Endpoints: weibo.Endpoints{
					PCBasicInfo:  srvURL + "/ajax/setting/getBasicInfo",
					ProfileInfo:  srvURL + "/ajax/profile/info",
					StatusesShow: srvURL + "/ajax/statuses/show",
				},
			}
		}
		b, err := NewBackend(opts)
		testutil.NoError(t, err)
		t.Cleanup(func() { _ = b.Close() })
		b.dl.SetBackoffScale(time.Millisecond)
		return b, clk
	}

	t.Run("complete_when_no_candidates", func(t *testing.T) {
		b, _ := newWeiboEnv(t, "")
		wbJob := &weiboBackfillJob{
			state: weiboBackfillState{pendingCursor: "stale"},
		}
		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID: "cq_wb_empty", Site: string(site.Weibo), User: CacheQueueBackfillUser,
				List: CacheQueueListWeiboBackfill, Kind: CacheQueueKindWeiboBackfill,
				Origin: CacheQueueOriginBackfill, Status: CacheQueueRunning, HasMore: true,
			},
			rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
			strategy: wbJob,
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, entry)
		if entry.rec.Status != CacheQueueCompleted || entry.rec.Note != "已补全 0 条，跳过 0 条" || wbJob.state.pendingCursor != "" {
			t.Fatalf("empty weibo backfill outcome mismatch: rec=%+v state=%+v", entry.rec, wbJob.state)
		}
	})

	t.Run("auth_pause_for_tier_c_when_logged_out", func(t *testing.T) {
		b, _ := newWeiboEnv(t, "")
		img := makeServiceTestJPEG(t, 1200, 800, color.RGBA{R: 50, G: 80, B: 180, A: 255})
		saveSynthMediaItem(t, b, "weibo/500000010/posts/5000000000010001", library.ItemMetadata{
			Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000010001", Status: "complete",
			Title: "Tier C Needs API", Text: "正文", CacheStandardVersion: 2, EditCount: 1,
			Author: library.ItemAuthor{Site: "weibo", UID: "500000010", Name: "WBAuth"},
			Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 1200, Height: 800, Bytes: int64(len(img))}},
		}, map[string][]byte{"images/01.jpg": img})

		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID: "cq_wb_auth", Site: string(site.Weibo), User: CacheQueueBackfillUser,
				List: CacheQueueListWeiboBackfill, Kind: CacheQueueKindWeiboBackfill,
				Origin: CacheQueueOriginBackfill, Status: CacheQueueRunning, ActiveItemKey: "stale",
			},
			rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
			strategy: &weiboBackfillJob{},
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, entry)
		if entry.rec.Status != CacheQueuePaused || entry.rec.PauseReason != "auth_required" || entry.rec.ActiveItemKey != "" {
			t.Fatalf("expected auth pause clearing active fields, got rec=%+v", entry.rec)
		}
	})

	t.Run("fast_cdn_storage_and_auth_restore_match_while_429_skips_without_site_backoff", func(t *testing.T) {
		b, _ := newWeiboEnv(t, "")
		img := makeServiceTestJPEG(t, 1200, 800, color.RGBA{R: 60, G: 110, B: 170, A: 255})
		wbItem := saveSynthMediaItem(t, b, "weibo/500000011/posts/5000000000010002", library.ItemMetadata{
			Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000010002", Status: "complete",
			Title: "FastCDN Match", Text: "正文", CacheStandardVersion: 2,
			Author:    library.ItemAuthor{Site: "weibo", UID: "500000011", Name: "WBFast"},
			Media:     []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 1200, Height: 800, Bytes: int64(len(img))}},
			NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "pic10002", Image: "images/01.jpg", Width: 1200, Height: 800}},
		}, map[string][]byte{"images/01.jpg": img})

		newMatchedEntry := func(id string) (*cacheQueueEntry, *weiboBackfillJob) {
			job := &weiboBackfillJob{
				state: weiboBackfillState{
					matched:        []backfillMatchedItem{{itemKey: wbItem.ItemKey, title: wbItem.Title}},
					pendingCursor:  "3:since_42",
					pendingUIDDone: false,
				},
			}
			return &cacheQueueEntry{
				rec: cacheQueueRecord{
					ID: id, Site: string(site.Weibo), User: CacheQueueBackfillUser,
					List: CacheQueueListWeiboBackfill, Kind: CacheQueueKindWeiboBackfill,
					Origin: CacheQueueOriginBackfill, Status: CacheQueueRunning,
				},
				rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
				strategy: job,
			}, job
		}

		// 1. Storage error pauses entry and restores match into weiboBackfillState.
		b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return nil, &os.PathError{Op: "write", Path: "synth", Err: errors.New("no space left")}
			})
		})
		eStorage, jobStorage := newMatchedEntry("cq_wb_cdn_storage")
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{eStorage}
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, eStorage)
		if eStorage.rec.Status != CacheQueuePaused || eStorage.rec.PauseReason != "storage" {
			t.Fatalf("storage error should pause entry, got status=%s reason=%s", eStorage.rec.Status, eStorage.rec.PauseReason)
		}
		if len(jobStorage.state.matched) != 1 || jobStorage.state.pendingCursor != "3:since_42" {
			t.Fatalf("storage error must restore match and keep pendingCursor, got state=%+v", jobStorage.state)
		}

		// 2. Auth error triggers site-wide pause and restores match into weiboBackfillState.
		b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return nil, &site.Error{Site: site.Weibo, Kind: site.ErrKindAuthRequired, Message: "expired"}
			})
		})
		eAuth, jobAuth := newMatchedEntry("cq_wb_cdn_auth")
		sibling := &cacheQueueEntry{
			rec:      cacheQueueRecord{ID: "cq_wb_sibling", Site: string(site.Weibo), User: "500000011", List: "posts", Status: CacheQueueQueued},
			strategy: &creatorListJob{},
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{eAuth, sibling}
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, eAuth)
		if eAuth.rec.Status != CacheQueuePaused || sibling.rec.Status != CacheQueuePaused || sibling.rec.PauseReason != "auth_required" {
			t.Fatalf("auth error should trigger site-wide pause: eAuth=%s sibling=%s/%s", eAuth.rec.Status, sibling.rec.Status, sibling.rec.PauseReason)
		}
		if len(jobAuth.state.matched) != 1 {
			t.Fatalf("auth error must restore match, got state=%+v", jobAuth.state)
		}

		// 3. Optional /oslarge/ CDN HTTP 429 skips item without tripping site-wide backoff and commits pendingCursor.
		b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(_ *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusTooManyRequests,
					Status:     "429 Too Many Requests",
					Header:     http.Header{},
					Body:       io.NopCloser(strings.NewReader("rate limited")),
				}, nil
			})
		})
		e429, job429 := newMatchedEntry("cq_wb_cdn_429")
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{e429}
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, e429)
		if e429.rec.Status != CacheQueueWaiting || e429.rec.SkippedCount != 1 || e429.rec.BackfillSubCursor != "3:since_42" || len(job429.state.matched) != 0 {
			t.Fatalf("CDN 429 should skip and commit cursor into slow API wait: rec=%+v state=%+v", e429.rec, job429.state)
		}
		if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.Weibo)); inBackoff {
			t.Fatal("CDN 429 must NOT trip Weibo site-wide JSON API backoff")
		}
	})

	t.Run("tier_c2_quota_backoff_consec_risk_pause_and_complete_with_skip_recheck_refreeze", func(t *testing.T) {
		var mode atomic.Int32 // 0 = risk_control (418), 1 = unavailable (deleted)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/ajax/setting/getBasicInfo":
				_, _ = w.Write([]byte(`{"ok":1,"data":{"uid":500000012,"screen_name":"WBRisk"}}`))
			case "/ajax/profile/info":
				_, _ = w.Write([]byte(`{"ok":1,"data":{"user":{"id":500000012,"idstr":"500000012","screen_name":"WBRisk"}}}`))
			case "/ajax/statuses/show":
				if mode.Load() == 0 {
					w.WriteHeader(418)
					_, _ = w.Write([]byte(`{"ok":0,"msg":"risk"}`))
					return
				}
				_, _ = w.Write([]byte(`{"ok":0,"error_code":20101,"msg":"由于作者设置，你暂时没有这条微博的查看权限哦"}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		b, _ := newWeiboEnv(t, srv.URL)
		if st, err := b.LoginWithCookie(context.Background(), "weibo", "SUB=SYNTH_WB_STRAT; SUBP=0033", ""); err != nil || !st.LoggedIn {
			t.Fatalf("LoginWithCookie(weibo): st=%+v err=%v", st, err)
		}
		img := makeServiceTestJPEG(t, 1200, 800, color.RGBA{R: 90, G: 60, B: 140, A: 255})
		wbItem := saveSynthMediaItem(t, b, "weibo/500000012/posts/5000000000010003", library.ItemMetadata{
			Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000010003", Status: "complete",
			Title: "Tier C2 Risk/Complete", Text: "正文", CacheStandardVersion: 2, EditCount: 1,
			SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
			Author: library.ItemAuthor{Site: "weibo", UID: "500000012", Name: "WBRisk"},
			Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 1200, Height: 800, Bytes: int64(len(img))}},
		}, map[string][]byte{"images/01.jpg": img})

		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID: "cq_wb_c2", Site: string(site.Weibo), User: CacheQueueBackfillUser,
				List: CacheQueueListWeiboBackfill, Kind: CacheQueueKindWeiboBackfill,
				Origin: CacheQueueOriginBackfill, Status: CacheQueueRunning, HasMore: true,
			},
			rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
			strategy: &weiboBackfillJob{},
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}

		// 1. Pre-existing site backoff blocks Tier C2 via queueStepEnv.acquireProbeOrBackoffLocked.
		b.subs.RecordSiteAutomaticStopFor(string(site.Weibo), "subscription", site.ErrKindRiskControl)
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, entry)
		if entry.rec.Status != CacheQueueWaitingBackoff {
			t.Fatalf("expected waiting_backoff when site is backed off, got %s", entry.rec.Status)
		}
		b.subs.ClearSiteBackoff(string(site.Weibo))

		// 2. Two consecutive live risk_control responses: 1st -> waiting_backoff (isolated), 2nd -> self-paused.
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueueRunning
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, entry)
		if entry.rec.Status != CacheQueueWaitingBackoff || entry.rec.BackfillConsecRiskStops != 1 {
			t.Fatalf("1st risk_control: status=%s consec=%d", entry.rec.Status, entry.rec.BackfillConsecRiskStops)
		}
		if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.Weibo)); inBackoff {
			t.Fatal("weibo backfill risk_control must stay isolated from site-wide backoff")
		}
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueueRunning
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, entry)
		if entry.rec.Status != CacheQueuePaused || entry.rec.PauseReason != "risk_control" {
			t.Fatalf("2nd risk_control should self-pause, got status=%s reason=%s", entry.rec.Status, entry.rec.PauseReason)
		}

		// 3. Final unavailable post completes backfill and advances version-released SkipAutoRecheckVersion.
		mode.Store(1)
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueueRunning
		entry.ensureStrategy().OnResumeLocked(&entry.rec)
		b.queue.runStrategyStepLocked(context.Background(), site.Weibo, entry)
		if entry.rec.Status != CacheQueueCompleted || entry.rec.SkippedCount != 1 || entry.rec.Note != "已补全 0 条，跳过 1 条" {
			t.Fatalf("expected completed on final unavailable post, got rec=%+v", entry.rec)
		}
		gotMeta, ok, err := b.lib.GetItem(wbItem.ItemKey)
		if err != nil || !ok {
			t.Fatalf("GetItem after complete: ok=%v err=%v", ok, err)
		}
		if !gotMeta.SkipAutoRecheck || gotMeta.SkipAutoRecheckVersion != library.WeiboCacheStandardVersion {
			t.Fatalf("expected SkipAutoRecheckVersion=%d after unavailable Tier C2, got skip=%v ver=%d",
				library.WeiboCacheStandardVersion, gotMeta.SkipAutoRecheck, gotMeta.SkipAutoRecheckVersion)
		}
	})
}

func TestBackfillResponseReason(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		status int
		want   string
	}{
		{site.ErrKindAuthRequired, 401, "登录状态已失效"},
		{site.ErrKindRateLimited, 429, "请求过于频繁"},
		{site.ErrKindNetwork, 503, "服务端暂时不可用"},
	} {
		err := &site.Error{Kind: tc.kind, HTTPStatus: tc.status, Message: "private"}
		legacy := BackfillIssue{Response: fmt.Sprintf("HTTP %d · 2 字节 · 未取得明确风控证据", tc.status)}
		if got := douyinBackfillEvidence(err); got != legacy.Reason() || !strings.Contains(got, tc.want) || strings.Contains(got, "private") {
			t.Fatalf("HTTP %d: %s", tc.status, got)
		}
	}
}

func newBackfillTestBackend(t *testing.T) *Backend {
	t.Helper()
	b, err := NewBackend(Options{Locations: testLocations(t), Desktop: NewMockDesktop(), DisableBgWorkers: true})
	testutil.NoError(t, err)
	t.Cleanup(func() { b.Close() })
	return b
}

func TestBackfillStandardUpgradeAndPartialRetry(t *testing.T) {
	t.Parallel()
	b := newBackfillTestBackend(t)
	ctx := t.Context()
	testutil.NoError(t, b.WaitBackgroundSelfHeal(ctx))
	item := saveSynthMediaItem(t, b, "x/9201/posts/1909800000000000001", library.ItemMetadata{
		Site: "x", Kind: "dynamic", ID: "dynamic:1909800000000000001", Status: "partial",
		CacheStandardVersion: library.XCacheStandardVersion - 1,
		Author:               library.ItemAuthor{Site: "x", UID: "9201", Name: "Synth"},
		Missing:              []library.MissingRecord{{Item: "images/01.jpg", Reason: "unavailable"}},
	}, nil)
	items := []library.ItemMetadata{item}
	// Simulate startup with no live queue goroutines or site requests.
	b.queue.started = true
	b.seedStandardBackfill(ctx, items)
	if len(b.queue.tasks) != 1 {
		t.Fatalf("seeded %d tasks", len(b.queue.tasks))
	}
	entry := b.queue.tasks[0]
	if entry.rec.BackfillStandard != library.XCacheStandardVersion || entry.rec.BackfillTotal != 1 {
		t.Fatalf("seed: %+v", entry.rec)
	}
	entry.rec.Status = CacheQueueRunning
	entry.rec.ActiveDownloadIDs = []string{"synth-partial"}
	entry.rec.ActiveItemKey = item.ItemKey
	insertSynthDownloadTaskRow(t, b.loc.DataDir, "synth-partial", "x", "dynamic", "queue", item.RawID, "partial", "", "", "", item.ItemKey, item.ItemDir)
	b.queue.mu.Lock()
	b.queue.reconcileActiveDownloads(ctx, site.X, entry, make(chan struct{}))
	if entry.rec.CachedCount != 0 || entry.rec.SkippedCount != 1 {
		t.Fatalf("partial: %+v", entry.rec)
	}
	fresh, ok, err := b.lib.GetItemMetaOnly(item.ItemKey)
	testutil.NoError(t, err)
	if !ok || fresh.Status != "partial" || fresh.CacheStandardVersion != item.CacheStandardVersion || !backfillCoolingDown(fresh, time.Now()) || backfillCoolingDown(fresh, time.Now().Add(8*24*time.Hour)) {
		t.Fatal("partial coverage or cooldown corrupted")
	}
	cands, err := b.scanSiteBackfillCandidates(site.X, nil)
	testutil.NoError(t, err)
	if len(cands) != 0 {
		t.Fatal("fresh scan picked the same partial")
	}
	b.queue.tasks = nil
	b.seedStandardBackfill(ctx, items)
	if len(b.queue.tasks) != 0 {
		t.Fatal("removed queue recreated on startup")
	}
}

func TestBackfillStandardWeiboResume(t *testing.T) {
	b := newBackfillTestBackend(t)
	seedDouyinLogin(t, b)
	m := seedWeiboStaticItemForBackfill(t, b, "100001", "5093000000000001", "", nil, library.WeiboCacheStandardVersion-1, nil, "已缓存正文", nil, nil)
	for _, all := range []bool{false, true} {
		b.settleBackfill(t.Context(), m.ItemKey, true)
		if all {
			n, err := b.ResumeAllAutoRecheck()
			testutil.NoError(t, err)
			if n != 1 {
				t.Fatal("expected one resumed item")
			}
		} else {
			_, err := b.ResumeItemAutoRecheck(m.ItemKey)
			testutil.NoError(t, err)
		}
		sum, err := b.BackfillSummary()
		testutil.NoError(t, err)
		if sum.TotalItems != 1 || sum.PausedAutoRecheckItems != 0 {
			t.Fatalf("resume all=%v: %+v", all, sum)
		}
	}
}

func TestSiteBackfillStrategyDeclarativeOutcomes(t *testing.T) {
	t.Parallel()

	baseNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	setupDouyin := func(t *testing.T, clk CacheQueueClock, dySrv *httptest.Server) (*Backend, *cacheQueueEntry) {
		t.Helper()
		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
			DouyinOpts: douyin.ClientOptions{
				AllowLocalhost: true,
				MinInterval:    -1,
				JitterMax:      -1,
				Endpoints:      douyin.Endpoints{AwemeDetail: dySrv.URL + "/aweme/detail/"},
			},
		})
		testutil.NoError(t, err)
		t.Cleanup(func() { b.Close() })

		sbJob := &siteBackfillJob{}
		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID: "cq_sb_dy", Site: string(site.Douyin), User: CacheQueueBackfillUser,
				List: CacheQueueListSiteBackfill, Kind: CacheQueueKindSiteBackfill,
				Origin: CacheQueueOriginBackfill, BackfillPhase: backfillPhaseSiteStandard,
				Status: CacheQueueRunning, HasMore: true,
			},
			rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
			strategy: sbJob,
		}
		return b, entry
	}
	t.Run("defer_empty_detail_and_review_after_restart", func(t *testing.T) {
		clk := newFakeQueueClock(baseNow)
		var mode atomic.Int32 // 0 = missing detail, 1 = unavailable
		dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mode.Load() == 0 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"status_code":0,"aweme_detail":null}`))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status_code":0,"aweme_detail":null,"filter_detail":{"aweme_id":"7600000000000090001","filter_reason":"status_deleted"}}`))
		}))
		defer dySrv.Close()

		b, entry := setupDouyin(t, clk, dySrv)
		img := makeServiceTestJPEG(t, 800, 600, color.RGBA{R: 120, G: 80, B: 60, A: 255})
		dyItem := saveSynthMediaItem(t, b, "douyin/sec_sb_1/works/7600000000000090001", library.ItemMetadata{
			Site: "douyin", Kind: "dynamic", ID: "dynamic:7600000000000090001", Status: "complete",
			Title: "Douyin Backfill Item", CacheStandardVersion: 1,
			NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg"}},
			Author:    library.ItemAuthor{Site: "douyin", UID: "sec_sb_1", Name: "DYBF"},
			Media:     []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 800, Height: 600, Bytes: int64(len(img))}},
		}, map[string][]byte{"images/01.jpg": img})

		seedDouyinLogin(t, b)
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}

		b.queue.runStrategyStepLocked(context.Background(), site.Douyin, entry)
		if len(entry.rec.BackfillIssues) != 1 {
			t.Fatalf("missing evidence: %+v", entry.rec)
		}
		issue := entry.rec.BackfillIssues[0]
		if !issue.CanDefer || !strings.Contains(issue.Local, "图片 × 1") || !strings.Contains(issue.Missing, "第 1 页") || !strings.Contains(issue.Response, "HTTP 200") || !strings.Contains(issue.Response, `"aweme_detail":null`) {
			t.Fatalf("issue: %+v", issue)
		}
		legacy := entry.rec
		legacy.BackfillIssues = nil
		b.queue.restoreBackfillIssue(&legacy)
		if len(legacy.BackfillIssues) != 1 || !legacy.BackfillIssues[0].CanDefer || strings.Contains(legacy.BackfillIssues[0].Response, "HTTP") {
			t.Fatalf("legacy: %+v", legacy)
		}
		deadline := entry.rec.NextRunAt
		id := entry.rec.ID
		dto, err := b.SetBackfillDeferred(id, dyItem.ItemKey, true)
		testutil.NoError(t, err)
		if dto.Status != CacheQueueWaitingBackoff || dto.NextRunAt != deadline || entry.rt.manualProbeOnce || dto.SkippedCount != 0 || len(entry.rec.ProcessedKeys) != 0 {
			t.Fatalf("defer changed progress or deadline: %+v", dto)
		}
		if _, err := b.SetBackfillDeferred(id, dyItem.ItemKey, true); err == nil {
			t.Fatal("accepted duplicate action")
		}
		restored, _, err := newCacheQueueManager(b, b.queue.path, clk, nil, nil)
		testutil.NoError(t, err)
		b.queue = restored
		entry = b.queue.tasks[0]
		step := func() {
			b.queue.mu.Lock()
			entry.rec.Status = CacheQueueRunning
			b.queue.runStrategyStepLocked(context.Background(), site.Douyin, entry)
		}
		step()
		if entry.rec.PauseReason != backfillReviewPause || len(entry.rec.BackfillIssues) != 1 || !entry.rec.BackfillIssues[0].Deferred {
			t.Fatalf("expected review pause: %+v", entry.rec)
		}
		_, err = b.SetBackfillDeferred(id, dyItem.ItemKey, false)
		testutil.NoError(t, err)
		step()
		step()
		if entry.rec.PauseReason != "risk_control" || entry.rec.ActiveItemKey != "" {
			t.Fatalf("expected second stop: %+v", entry.rec)
		}
		_, err = b.SetBackfillDeferred(id, dyItem.ItemKey, true)
		testutil.NoError(t, err)
		mode.Store(1)
		saveSynthMediaItem(t, b, "douyin/sec_sb_1/works/7600000000000090002", library.ItemMetadata{
			Site: "douyin", Kind: "dynamic", ID: "dynamic:7600000000000090002", Status: "complete", Title: "Next item", CacheStandardVersion: 1, Author: dyItem.Author, Media: dyItem.Media}, map[string][]byte{"images/01.jpg": img})
		step()
		if entry.rec.SkippedCount != 1 || entry.rec.PauseReason != backfillReviewPause || len(entry.rec.ProcessedKeys) != 1 || entry.rec.ProcessedKeys[0] == dyItem.ItemKey {
			t.Fatalf("did not advance: %+v", entry.rec)
		}
		_, err = b.ResumeCacheQueue(id)
		testutil.NoError(t, err)
		step()
		if entry.rec.Status != CacheQueueCompleted || entry.rec.SkippedCount != 2 {
			t.Fatalf("review: %+v", entry.rec)
		}
		if again, err := b.scanSiteBackfillCandidates(site.Douyin, nil); err != nil || len(again) != 0 {
			t.Fatalf("unavailable works returned on a fresh scan: %d %v", len(again), err)
		}
	})

	t.Run("auth_pause_quota_backoff_consec_risk_and_complete", func(t *testing.T) {
		clk := newFakeQueueClock(baseNow)
		var mode atomic.Int32 // 0 = risk_control (403/empty), 1 = unavailable
		dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if mode.Load() == 0 {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("ArgusSecurityPlugin blocked"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status_code":0,"aweme_detail":null,"filter_detail":{"aweme_id":"7600000000000090001","filter_reason":"status_deleted"}}`))
		}))
		defer dySrv.Close()

		b, entry := setupDouyin(t, clk, dySrv)
		img := makeServiceTestJPEG(t, 800, 600, color.RGBA{R: 120, G: 80, B: 60, A: 255})
		dyItem := saveSynthMediaItem(t, b, "douyin/sec_sb_1/works/7600000000000090001", library.ItemMetadata{
			Site: "douyin", Kind: "dynamic", ID: "dynamic:7600000000000090001", Status: "complete",
			Title: "Douyin Backfill Item", CacheStandardVersion: 1,
			SkipAutoRecheck: true, SkipAutoRecheckVersion: 0,
			Author: library.ItemAuthor{Site: "douyin", UID: "sec_sb_1", Name: "DYBF"},
			Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 800, Height: 600, Bytes: int64(len(img))}},
		}, map[string][]byte{"images/01.jpg": img})

		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}

		// 1. Logged out -> declarative auth pause.
		b.queue.runStrategyStepLocked(context.Background(), site.Douyin, entry)
		if entry.rec.Status != CacheQueuePaused || entry.rec.PauseReason != "auth_required" {
			t.Fatalf("expected auth_required pause when logged out, got status=%s reason=%s", entry.rec.Status, entry.rec.PauseReason)
		}

		// 2. Logged in + exhausted background quota -> declarative quota backoff.
		seedDouyinLogin(t, b)
		curSet := b.GetSettings()
		dyPol := curSet.SitePolicies[string(site.Douyin)]
		dyPol.HourlyQuota = 10
		curSet.SitePolicies[string(site.Douyin)] = dyPol
		if _, err := b.UpdateSettings(curSet); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 10; i++ {
			_ = b.subs.SiteAutomaticRequestAllowedFor(string(site.Douyin), "cache_queue")
		}
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueueRunning
		b.queue.runStrategyStepLocked(context.Background(), site.Douyin, entry)
		if entry.rec.Status != CacheQueueWaitingBackoff || entry.rec.StopReason != backoffReasonText(site.ErrKindQuota) {
			t.Fatalf("expected quota waiting_backoff, got status=%s reason=%q", entry.rec.Status, entry.rec.StopReason)
		}

		// Restore generous quota for risk/complete tests.
		dyPol.HourlyQuota = 200
		curSet.SitePolicies[string(site.Douyin)] = dyPol
		if _, err := b.UpdateSettings(curSet); err != nil {
			t.Fatal(err)
		}

		// 3. Two consecutive risk_control stops -> 1st waiting_backoff (isolated), 2nd self-paused.
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueueRunning
		b.queue.runStrategyStepLocked(context.Background(), site.Douyin, entry)
		if entry.rec.Status != CacheQueueWaitingBackoff || entry.rec.BackfillConsecRiskStops != 1 {
			t.Fatalf("1st douyin risk: status=%s consec=%d stopReason=%q", entry.rec.Status, entry.rec.BackfillConsecRiskStops, entry.rec.StopReason)
		}
		if !strings.Contains(entry.rec.StopReason, "HTTP 403") {
			t.Fatalf("missing gateway evidence: %s", entry.rec.StopReason)
		}
		if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.Douyin)); inBackoff {
			t.Fatal("douyin site_backfill risk_control must be isolated from site-wide backoff")
		}
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueueRunning
		b.queue.runStrategyStepLocked(context.Background(), site.Douyin, entry)
		if entry.rec.Status != CacheQueuePaused || entry.rec.PauseReason != "risk_control" {
			t.Fatalf("2nd douyin risk should self-pause, got status=%s reason=%s", entry.rec.Status, entry.rec.PauseReason)
		}

		// 4. Final unavailable item completes cleanly and advances version-released SkipAutoRecheckVersion.
		mode.Store(1)
		b.queue.mu.Lock()
		entry.rec.Status = CacheQueueRunning
		entry.strategy.OnResumeLocked(&entry.rec)
		b.queue.runStrategyStepLocked(context.Background(), site.Douyin, entry)
		if entry.rec.Status != CacheQueueCompleted || entry.rec.SkippedCount != 1 || entry.rec.Note != "已补全 0 条，跳过 1 条" {
			t.Fatalf("expected completed on final unavailable douyin item, got rec=%+v", entry.rec)
		}
		gotMeta, ok, err := b.lib.GetItem(dyItem.ItemKey)
		if err != nil || !ok {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if !gotMeta.SkipAutoRecheck || gotMeta.SkipAutoRecheckVersion != library.DouyinCacheStandardVersion {
			t.Fatalf("expected SkipAutoRecheckVersion=%d, got skip=%v ver=%d",
				library.DouyinCacheStandardVersion, gotMeta.SkipAutoRecheck, gotMeta.SkipAutoRecheckVersion)
		}
	})

	t.Run("x_risk_control_triggers_site_wide_backoff", func(t *testing.T) {
		clk := newFakeQueueClock(baseNow)
		homeBytes := readXSiteTestdata(t, "webpack_home.html")
		mainBytes := readXSiteTestdata(t, "webpack_main.js")
		ondemandBytes := readXSiteTestdata(t, "webpack_ondemand.js")
		xSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/home":
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write(homeBytes)
				return
			case "/responsive-web/client-web/main.synth01a.js":
				w.Header().Set("Content-Type", "application/javascript")
				_, _ = w.Write(mainBytes)
				return
			case "/responsive-web/client-web/ondemand.s.synth02a.js":
				w.Header().Set("Content-Type", "application/javascript")
				_, _ = w.Write(ondemandBytes)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errors":[{"code":326,"message":"locked"}]}`))
		}))
		defer xSrv.Close()

		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
			XOpts: x.ClientOptions{
				AllowLocalhost:     true,
				MinInterval:        -1,
				RateLimitJitterMax: -1,
				AssetTransport:     newXAbsRewriteTransport(t, xSrv),
				Now:                func() time.Time { return baseNow },
				Sleep:              func(context.Context, time.Duration) error { return nil },
				TxIDOptions: []x.TxIDOption{
					x.WithTxIDClock(func() time.Time { return baseNow }),
					x.WithTxIDRandByte(func() (byte, error) { return 0x42, nil }),
				},
				Endpoints: x.Endpoints{
					HomeURL:         xSrv.URL + "/home",
					AccountSettings: xSrv.URL + "/i/api/1.1/account/settings.json",
					GraphQLBase:     xSrv.URL + "/i/api/graphql",
				},
			},
		})
		testutil.NoError(t, err)
		defer b.Close()
		seedXCookieCred(t, b)

		img := makeServiceTestJPEG(t, 800, 600, color.RGBA{R: 30, G: 130, B: 90, A: 255})
		saveSynthMediaItem(t, b, "x/900001/posts/1900000000000000001", library.ItemMetadata{
			Site: "x", Kind: "dynamic", ID: "dynamic:1900000000000000001", Status: "complete",
			Title: "X Risk Item", CacheStandardVersion: 1,
			Author: library.ItemAuthor{Site: "x", UID: "900001", Name: "XBF"},
			Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 800, Height: 600, Bytes: int64(len(img))}},
		}, map[string][]byte{"images/01.jpg": img})

		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID: "cq_sb_x", Site: string(site.X), User: CacheQueueBackfillUser,
				List: CacheQueueListSiteBackfill, Kind: CacheQueueKindSiteBackfill,
				Origin: CacheQueueOriginBackfill, BackfillPhase: backfillPhaseSiteStandard,
				Status: CacheQueueRunning, HasMore: true,
			},
			rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
			strategy: &siteBackfillJob{},
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}
		b.queue.runStrategyStepLocked(context.Background(), site.X, entry)
		if entry.rec.Status != CacheQueueWaitingBackoff || entry.rec.BackfillConsecRiskStops != 1 {
			t.Fatalf("X site_backfill risk: status=%s consec=%d", entry.rec.Status, entry.rec.BackfillConsecRiskStops)
		}
		if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.X)); !inBackoff {
			t.Fatal("X site_backfill risk_control must NOT be isolated from X site-wide backoff")
		}
	})

	t.Run("bilibili_offline_audio_phase_runs_logged_out_and_during_backoff", func(t *testing.T) {
		clk := newFakeQueueClock(baseNow)
		biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "offline audio pass must not make network calls", http.StatusInternalServerError)
		}))
		defer biliSrv.Close()

		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
			BilibiliOpts: bilibili.ClientOptions{
				AllowLocalhost: true,
				PacingInterval: -1,
				Endpoints: bilibili.Endpoints{
					APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
					SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL,
				},
			},
		})
		testutil.NoError(t, err)
		defer b.Close()

		curSet := b.GetSettings()
		curSet.Download.SaveCover = false
		curSet.Download.SaveDanmaku = false
		curSet.Download.SaveSubtitles = false
		curSet.Download.VideoQuality = "best"
		curSet.Download.PreferLosslessAudio = true
		if _, err := b.UpdateSettings(curSet); err != nil {
			t.Fatal(err)
		}
		// Keep Bilibili logged OUT and in active backoff!
		b.subs.RecordSiteAutomaticStopFor(string(site.Bilibili), "subscription", site.ErrKindRiskControl)

		fragAudio, err := download.BuildSyntheticAudioM4S(16)
		testutil.NoError(t, err)
		pubTs := baseNow.Add(-10 * 24 * time.Hour).Unix()
		probedAt := baseNow.Add(-2 * 24 * time.Hour).Format(time.RFC3339)
		item := saveSynthMediaItem(t, b, "bilibili/9001/videos/BV1strat00001", library.ItemMetadata{
			Site: "bilibili", Kind: "video", ID: "video:BV1strat00001", RawID: "BV1strat00001",
			Title: "Offline Audio Strategy Item", Status: "complete",
			PubTs: pubTs, Duration: 60, CacheStandardVersion: 3,
			Author: library.ItemAuthor{Site: "bilibili", Mid: 9001, UID: "9001", Name: "BiliOff"},
			Parts: []library.VideoPartRecord{{
				Page: 1, CID: 101, Title: "P1", Duration: 60, File: "P01.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
				Video: library.PartVideoInfo{Quality: 80},
				Audio: library.PartAudioInfo{Quality: 30251, SavedAs: "P01.audio-30251.m4a"},
				Available: library.PartAvailableInfo{
					ProbedAt:  probedAt,
					BestVideo: 80,
					BestAudio: 30251,
					HasFlac:   true,
				},
			}},
			Media: []library.MediaFile{
				{Role: "video", Path: "P01.mp4", Bytes: 4},
				{Role: "audio", Path: "P01.audio-30251.m4a", Bytes: int64(len(fragAudio))},
			},
		}, map[string][]byte{
			"P01.mp4":             []byte("MP4S"),
			"P01.audio-30251.m4a": fragAudio,
		})

		sbJob := &siteBackfillJob{}
		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID: "cq_bili_off_strat", Site: string(site.Bilibili), User: CacheQueueBackfillUser,
				List: CacheQueueListSiteBackfill, Kind: CacheQueueKindSiteBackfill,
				Origin: CacheQueueOriginBackfill, BackfillPhase: backfillPhaseOfflineAudio,
				Status: CacheQueueRunning, HasMore: true,
			},
			rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
			strategy: sbJob,
		}
		if sbJob.RequiresLogin(entry.rec) || !sbJob.BypassBackoff(entry.rec) {
			t.Fatal("bilibili offline_audio must bypass login and backoff")
		}
		b.queue.mu.Lock()
		b.queue.tasks = []*cacheQueueEntry{entry}
		b.queue.runStrategyStepLocked(context.Background(), site.Bilibili, entry)
		if entry.rec.Status != CacheQueueCompleted || entry.rec.CachedCount != 1 || len(sbJob.state.offlineAudioDone) != 0 {
			t.Fatalf("offline audio should repair, stamp v4, complete and clear state: rec=%+v state=%+v", entry.rec, sbJob.state)
		}
		after, ok, err := b.lib.GetItem(item.ItemKey)
		if err != nil || !ok || after.CacheStandardVersion != library.BilibiliVideoStandardVersion {
			t.Fatalf("after offline audio item: ok=%v err=%v std=%d", ok, err, after.CacheStandardVersion)
		}
	})

	t.Run("storage_error_pauses_entry_via_errorOutcomeLocked", func(t *testing.T) {
		clk := newFakeQueueClock(baseNow)
		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
		})
		testutil.NoError(t, err)
		defer b.Close()

		sbJob := &siteBackfillJob{}
		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID: "cq_sb_storage", Site: string(site.Douyin), User: CacheQueueBackfillUser,
				List: CacheQueueListSiteBackfill, Kind: CacheQueueKindSiteBackfill,
				Status: CacheQueueRunning,
			},
			strategy: sbJob,
		}
		b.queue.mu.Lock()
		env := &queueStepEnv{m: b.queue, siteID: site.Douyin, entry: entry}
		out, handled := env.errorOutcomeLocked(sbJob, &os.PathError{Op: "open", Path: "synth", Err: errors.New("disk full")}, false, true, nil)
		if !handled || out.kind != stepPause || out.pauseReason != "storage" {
			b.queue.mu.Unlock()
			t.Fatalf("expected handled storage stepPause, got handled=%v out=%+v", handled, out)
		}
		b.queue.applyStepOutcomeLocked(site.Douyin, entry, sbJob, out)
		if entry.rec.Status != CacheQueuePaused || entry.rec.PauseReason != "storage" {
			t.Fatalf("expected paused/storage after applyStepOutcomeLocked, got %+v", entry.rec)
		}
	})
}

func TestSkipBackfillAuthor(t *testing.T) {
	b, err := NewBackend(Options{Locations: testLocations(t), Desktop: NewMockDesktop(), DisableBgWorkers: true})
	testutil.NoError(t, err)
	defer b.Close()
	seedDouyinLogin(t, b)
	img := makeServiceTestJPEG(t, 64, 64, color.RGBA{R: 200, A: 255})
	const uid = "MS4wLjABAAAA_SYNTH_CREATOR_POSTS_01"
	const other = "MS4wLjABAAAA_SYNTH_CREATOR_POSTS_02"
	add := func(author, id string) string {
		meta := saveSynthMediaItem(t, b, "douyin/"+author+"/works/"+id, library.ItemMetadata{Site: "douyin", Kind: "dynamic", ID: "dynamic:" + id, Status: "complete", CacheStandardVersion: 1, Author: library.ItemAuthor{Site: "douyin", UID: author, Name: "合成同名作者"}, Media: []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(img))}}}, map[string][]byte{"images/01.jpg": img})
		return meta.ItemKey
	}
	current := add(uid, "7600000000000090001")
	deferred := add(uid, "7600000000000090002")
	upcoming := add(uid, "7600000000000090003")
	done := add(uid, "7600000000000090004")
	unrelated := add(other, "7600000000000090005")
	deadline := "2030-01-01T00:00:00Z"
	entry := &cacheQueueEntry{rec: cacheQueueRecord{ID: "cq_skip", Site: "douyin", List: CacheQueueListSiteBackfill, User: CacheQueueBackfillUser, Kind: CacheQueueKindSiteBackfill, BackfillTotal: 5, Status: CacheQueueWaitingBackoff, NextRunAt: deadline, StopReason: emptyDetailEvidence, CachedCount: 1, ProcessedKeys: []string{done}, ActiveItemKey: current, BackfillIssues: []BackfillIssue{{ItemKey: current, CanDefer: true}, {ItemKey: deferred, CanDefer: true, Deferred: true}, {ItemKey: unrelated, CanDefer: true, Deferred: true}}}}
	b.queue.tasks = []*cacheQueueEntry{entry}
	if _, err := b.SkipBackfillAuthor(entry.rec.ID, current, other); err == nil {
		t.Fatal("wrong author accepted")
	}
	count, err := b.SkipBackfillAuthor(entry.rec.ID, current, uid)
	testutil.NoError(t, err)
	seen := collectProcessedKeysLocked(entry)
	if count != 3 || len(seen) != 4 || !seen[current] || !seen[deferred] || !seen[upcoming] || seen[unrelated] || entry.rec.NextRunAt != deadline || entry.rec.Status != CacheQueueWaitingBackoff || entry.rec.SkippedCount != 3 || len(entry.rec.BackfillIssues) != 1 {
		t.Fatalf("skip %d: %+v", count, entry.rec)
	}
	if _, err := b.SkipBackfillAuthor(entry.rec.ID, current, uid); err == nil {
		t.Fatal("duplicate skip accepted")
	}
	restored, _, err := newCacheQueueManager(b, b.queue.path, nil, nil, nil)
	testutil.NoError(t, err)
	b.queue = restored
	entry = restored.tasks[0]
	if len(entry.rec.ProcessedKeys) != 4 || len(entry.rec.BackfillIssues) != 1 {
		t.Fatalf("lost skip on restart: %+v", entry.rec)
	}
	entry.rec.Status = CacheQueuePaused
	entry.rec.PauseReason = backfillReviewPause
	old := entry.rec
	entry.rec.ProcessedKeys = nil
	clear(entry.rt.seenKeys)
	_, err = b.SkipBackfillAuthor(entry.rec.ID, unrelated, other)
	testutil.NoError(t, err)
	if entry.rec.Status != CacheQueueQueued || len(entry.rec.ProcessedKeys) != 1 {
		t.Fatalf("lost released candidates: %+v", entry.rec)
	}
	entry.rec = old
	_, err = b.SkipBackfillAuthor(entry.rec.ID, unrelated, other)
	testutil.NoError(t, err)
	if entry.rec.Status != CacheQueueCompleted || entry.rec.SkippedCount != 4 {
		t.Fatalf("last deferred skip: %+v", entry.rec)
	}
}
