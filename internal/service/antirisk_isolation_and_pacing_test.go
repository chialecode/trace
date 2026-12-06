package service

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
	"github.com/chialecode/trace/internal/subscription"
)

func TestAudit1DouyinSiteBackfillRiskIsolatedFromSiteAndLiveBackoff(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	clk := newFakeQueueClock(now)

	var detailCalls atomic.Int32
	dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		detailCalls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"status_code":2154,"status_msg":"verify required"}`))
	}))
	defer dySrv.Close()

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
			Endpoints: douyin.Endpoints{
				AwemeDetail: dySrv.URL + "/aweme/detail/",
				AwemePost:   dySrv.URL + "/aweme/post/",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.subs.SetNowFunc(func() time.Time { return clk.Now() })
	seedDouyinLogin(t, b)

	// Seed a legacy Douyin work requiring fallback_detail site_backfill.
	itemDir := filepath.Join(b.GetSettings().CacheDir, "douyin", "MS4wLjABAAAA_audit1_bf", "works", "7600000000000001001")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Site:                 "douyin",
		Kind:                 "dynamic",
		ID:                   "7600000000000001001",
		RawID:                "7600000000000001001",
		Author:               library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_audit1_bf", Name: "Audit1Creator"},
		Title:                "Legacy Work",
		Status:               "complete",
		CacheStandardVersion: 0,
	}); err != nil {
		t.Fatal(err)
	}

	bfTask, err := b.startSiteBackfillTask(site.Douyin, 1, backfillPhaseFallbackDetail)
	if err != nil {
		t.Fatalf("startSiteBackfillTask: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.queue.Start(ctx)
	startDur, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	clk.Advance(startDur)

	// Strike 1: backfill enters local waiting_backoff WITHOUT poisoning Douyin site or live backoff.
	waitQueuePredicate(t, b, bfTask.ID, "site_backfill strike 1 waiting_backoff", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaitingBackoff
	})
	if active, _ := b.subs.IsSiteInBackoff(string(site.Douyin)); active {
		t.Fatal("site_backfill strike 1 risk_control must NOT poison Douyin site-wide backoff")
	}
	if active, _ := b.subs.IsSiteLiveInBackoff(string(site.Douyin)); active {
		t.Fatal("site_backfill strike 1 risk_control must NOT poison Douyin live backoff")
	}
	if err := b.subs.SiteAutomaticRequestAllowedFor(string(site.Douyin), "live"); err != nil {
		t.Fatalf("Douyin live blocked after site_backfill strike 1: %v", err)
	}
	if err := b.subs.SiteAutomaticRequestAllowedFor(string(site.Douyin), "subscription"); err != nil {
		t.Fatalf("Douyin subscription blocked after site_backfill strike 1: %v", err)
	}

	// Strike 2: backfill self-pauses (PauseReason="risk_control") STILL without poisoning site/live backoff.
	d1, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	clk.Advance(d1)
	waitQueuePredicate(t, b, bfTask.ID, "site_backfill strike 2 self-paused", func(q CacheQueueTask) bool {
		return q.Status == CacheQueuePaused && q.PauseReason == "risk_control"
	})
	if active, _ := b.subs.IsSiteInBackoff(string(site.Douyin)); active {
		t.Fatal("site_backfill strike 2 risk_control must NOT poison Douyin site-wide backoff")
	}
	if active, _ := b.subs.IsSiteLiveInBackoff(string(site.Douyin)); active {
		t.Fatal("site_backfill strike 2 risk_control must NOT poison Douyin live backoff")
	}
	if err := b.subs.SiteAutomaticRequestAllowedFor(string(site.Douyin), "live"); err != nil {
		t.Fatalf("Douyin live blocked after site_backfill self-pause: %v", err)
	}

	// Non-backfill cache_queue risk_control activates non-live site backoff, while live STILL stays isolated!
	riskErr := &site.Error{Site: site.Douyin, Kind: site.ErrKindRiskControl, Message: "verify"}
	b.douyin.ReportAutomaticError(site.WithAutomaticRequests(ctx, "cache_queue"), riskErr)
	if active, _ := b.subs.IsSiteInBackoff(string(site.Douyin)); !active {
		t.Fatal("non-backfill cache_queue risk_control must activate Douyin non-live backoff")
	}
	if active, _ := b.subs.IsSiteLiveInBackoff(string(site.Douyin)); active {
		t.Fatal("non-backfill cache_queue risk_control must NOT activate Douyin live backoff")
	}
	if err := b.subs.SiteAutomaticRequestAllowedFor(string(site.Douyin), "live"); err != nil {
		t.Fatalf("Douyin live blocked by non-live cache_queue backoff: %v", err)
	}

	// Live-scoped risk_control DOES block live polling/reconnects (DEC-060 ⑤).
	b.douyin.ReportAutomaticError(site.WithAutomaticRequests(ctx, "live"), riskErr)
	if active, _ := b.subs.IsSiteLiveInBackoff(string(site.Douyin)); !active {
		t.Fatal("live risk_control must activate Douyin live backoff")
	}
	if err := b.subs.SiteAutomaticRequestAllowedFor(string(site.Douyin), "live"); !site.IsKind(err, site.ErrKindBackoff) {
		t.Fatalf("Douyin live under live backoff = %v, want backoff", err)
	}

	// Manual request recovery must clear live-only backoff even when non-live backoff is inactive.
	b.subs.ClearSiteBackoff(string(site.Douyin))
	b.douyin.ReportAutomaticError(site.WithAutomaticRequests(ctx, "live"), riskErr)
	if active, _ := b.subs.IsSiteInBackoff(string(site.Douyin)); active {
		t.Fatal("expected non-live Douyin backoff inactive after live-only risk_control")
	}
	if active, _ := b.subs.IsSiteLiveInBackoff(string(site.Douyin)); !active {
		t.Fatal("expected Douyin live backoff active")
	}
	b.onManualSiteRequestSuccess(site.Douyin)
	if active, _ := b.subs.IsSiteLiveInBackoff(string(site.Douyin)); active {
		t.Fatal("onManualSiteRequestSuccess must clear live-only backoff")
	}
	if err := b.subs.SiteAutomaticRequestAllowedFor(string(site.Douyin), "live"); err != nil {
		t.Fatalf("Douyin live after manual recovery = %v, want nil", err)
	}
}

func TestAudit1WeiboBackfillRiskIsolatedAndTwoStrikeSelfPause(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)
	clk := newFakeQueueClock(now)

	var showCalls atomic.Int32
	wbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/ajax/statuses/show") {
			showCalls.Add(1)
			w.WriteHeader(http.StatusTeapot)
			_, _ = w.Write([]byte(`{"ok":-100,"msg":"risk control"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer wbSrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
		CacheQueueRand:   func(int) int { return 0 },
		WeiboOpts: weibo.ClientOptions{
			AllowLocalhost: true,
			MinInterval:    -1,
			JitterMax:      -1,
			Endpoints: weibo.Endpoints{
				StatusesShow: wbSrv.URL + "/ajax/statuses/show",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.subs.SetNowFunc(func() time.Time { return clk.Now() })
	seedWeiboCookieCred(t, b)

	// Seed an outdated Weibo item without picID so it enters weibo_backfill Tier C2 (statuses/show).
	seedWeiboStaticItemForBackfill(t, b, "6000001001", "5099000000008001", "", historyThumbnailPNG(t, 48, 36), 0, nil, "Legacy Weibo Post", nil, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.queue.Start(ctx)
	started, err := b.StartBackfill(ctx)
	if err != nil || len(started) != 1 || started[0].List != CacheQueueListWeiboBackfill {
		t.Fatalf("StartBackfill(weibo) = (%+v, %v), want 1 weibo_backfill task", started, err)
	}
	wbTask := started[0]

	// Strike 1: weibo_backfill enters local waiting_backoff WITHOUT poisoning Weibo site-wide backoff.
	waitQueuePredicate(t, b, wbTask.ID, "weibo_backfill strike 1 waiting_backoff", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaitingBackoff && showCalls.Load() >= 1
	})
	if active, _ := b.subs.IsSiteInBackoff(string(site.Weibo)); active {
		t.Fatal("weibo_backfill strike 1 risk_control must NOT poison Weibo site-wide backoff")
	}
	if err := b.subs.SiteAutomaticRequestAllowedFor(string(site.Weibo), "subscription"); err != nil {
		t.Fatalf("Weibo subscription blocked after weibo_backfill strike 1: %v", err)
	}

	// Strike 2: advances past local wait -> self-pauses (PauseReason="risk_control") without poisoning site backoff!
	d1, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	clk.Advance(d1)
	waitQueuePredicate(t, b, wbTask.ID, "weibo_backfill strike 2 self-paused", func(q CacheQueueTask) bool {
		return q.Status == CacheQueuePaused && q.PauseReason == "risk_control"
	})
	if active, _ := b.subs.IsSiteInBackoff(string(site.Weibo)); active {
		t.Fatal("weibo_backfill strike 2 risk_control must NOT poison Weibo site-wide backoff")
	}
	if showCalls.Load() != 2 {
		t.Fatalf("showCalls = %d, want 2", showCalls.Load())
	}
}

func TestAudit4BilibiliLiveRequestsExemptFromHourlyQuota(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)
	var liveHits atomic.Int32
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/room/v1/Room/room_init":
			liveHits.Add(1)
			_, _ = w.Write([]byte(`{"code":0,"data":{"room_id":54321,"short_id":0,"uid":90001,"live_status":1}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		BilibiliOpts: bilibili.ClientOptions{
			AllowLocalhost:  true,
			PacingInterval:  -1,
			PacingJitterMax: -1,
			Endpoints: bilibili.Endpoints{
				APIBase:     biliSrv.URL,
				LiveAPIBase: biliSrv.URL,
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	b.subs.SetNowFunc(func() time.Time { return now })
	seedBiliLogin(t, b)

	// Exhaust 100% of Bilibili's hourly automatic quota.
	biliLimit := subscription.SiteHourlyQuotaLimit("bilibili")
	if !b.subs.ConsumeSiteQuotaTokens("bilibili", biliLimit) {
		t.Fatal("failed to exhaust bilibili quota")
	}

	ctx := context.Background()
	// Non-live automatic request ("cache_queue") must be rejected before hitting the server.
	if _, err := b.bili.RoomInit(bilibili.WithAutomaticRequests(ctx, "cache_queue"), 54321); !site.IsKind(err, site.ErrKindQuota) {
		t.Fatalf("cache_queue RoomInit under exhausted quota = %v, want quota", err)
	}
	if liveHits.Load() != 0 {
		t.Fatalf("cache_queue RoomInit hit upstream under exhausted quota: hits=%d", liveHits.Load())
	}

	// Live automatic request ("live") must succeed and consume 0 hourly quota tokens.
	tokensBefore := len(b.subs.GetSiteSchedulerState("bilibili").TokenTimestamps)
	info, err := b.bili.RoomInit(bilibili.WithAutomaticRequests(ctx, "live"), 54321)
	if err != nil || info.RoomID != 54321 {
		t.Fatalf("live RoomInit under exhausted quota = (%+v, %v), want room 54321", info, err)
	}
	if liveHits.Load() != 1 {
		t.Fatalf("liveHits = %d, want 1", liveHits.Load())
	}
	if tokensAfter := len(b.subs.GetSiteSchedulerState("bilibili").TokenTimestamps); tokensAfter != tokensBefore {
		t.Fatalf("live request consumed quota tokens: before=%d after=%d", tokensBefore, tokensAfter)
	}

	// Live risk_control still activates live backoff without touching non-live site backoff.
	b.bili.ReportAutomaticError(bilibili.WithAutomaticRequests(ctx, "live"), &site.Error{Site: site.Bilibili, Kind: site.ErrKindRiskControl, Message: "risk"})
	if active, _ := b.subs.IsSiteLiveInBackoff("bilibili"); !active {
		t.Fatal("Bilibili live risk_control must activate live backoff")
	}
	if active, _ := b.subs.IsSiteInBackoff("bilibili"); active {
		t.Fatal("Bilibili live risk_control must NOT activate non-live site backoff")
	}
	if _, err := b.bili.RoomInit(bilibili.WithAutomaticRequests(ctx, "live"), 54321); !site.IsKind(err, site.ErrKindBackoff) {
		t.Fatalf("live RoomInit under live backoff = %v, want backoff", err)
	}
}

func TestAudit5CacheQueuePagerNetworkTransientRetryAndReset(t *testing.T) {
	t.Parallel()
	t.Run("recovers after transient errors and resets retry counter on page success", func(t *testing.T) {
		clk := newFakeQueueClock(time.Date(2026, 12, 2, 15, 0, 0, 0, time.UTC))
		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		b.subs.SetNowFunc(func() time.Time { return clk.Now() })
		seedBiliLogin(t, b)

		var mu sync.Mutex
		pageAttempts := map[string]int{}
		task, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "30001", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "30001", UserName: "NetRetryCreator",
		}, nil, func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
			mu.Lock()
			pageAttempts[cursor]++
			attempt := pageAttempts[cursor]
			mu.Unlock()
			// Fail twice with transient network error on BOTH page 1 ("") and page 2 ("p2").
			if attempt <= 2 {
				return nil, "", true, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "connection reset"}
			}
			if cursor == "" {
				return []queueCandidate{{
					key:   "bilibili:dynamic:9001",
					title: "Page 1 Item",
					enqueue: func(context.Context) (queueEnqueued, error) {
						return queueEnqueued{itemKey: "bilibili:dynamic:9001", title: "Page 1 Item"}, nil
					},
				}}, "p2", true, nil
			}
			return []queueCandidate{{
				key:   "bilibili:dynamic:9002",
				title: "Page 2 Item",
				enqueue: func(context.Context) (queueEnqueued, error) {
					return queueEnqueued{itemKey: "bilibili:dynamic:9002", title: "Page 2 Item"}, nil
				},
			}}, "", false, nil
		})
		if err != nil {
			t.Fatalf("enqueueCacheQueueWithPager: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.queue.Start(ctx)
		startDur, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		clk.Advance(startDur)

		// Page 1 retry 1 (30s) and retry 2 (1m).
		d1, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		if d1 != 30*time.Second {
			t.Fatalf("page 1 retry 1 delay = %v, want 30s", d1)
		}
		q1 := waitQueuePredicate(t, b, task.ID, "waiting on network retry 1/4", func(q CacheQueueTask) bool {
			return q.Status == CacheQueueWaiting && strings.Contains(q.StopReason, "第 1/4 次")
		})
		_ = q1
		clk.Advance(d1)

		d2, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		if d2 != 1*time.Minute {
			t.Fatalf("page 1 retry 2 delay = %v, want 1m", d2)
		}
		clk.Advance(d2)

		// Page 1 succeeds -> item 1 completes -> inter-item wait -> advance to Page 2.
		waitQueuePredicate(t, b, task.ID, "item 1 cached", func(q CacheQueueTask) bool {
			return q.CachedCount == 1 && q.Status == CacheQueueWaiting
		})
		interDur, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		clk.Advance(interDur)

		// Page 2 retry counter MUST have reset to 0 on Page 1 success -> starts at 30s, then 1m!
		p2d1, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		if p2d1 != 30*time.Second {
			t.Fatalf("page 2 retry 1 delay = %v, want 30s (counter must reset on success)", p2d1)
		}
		clk.Advance(p2d1)

		p2d2, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		if p2d2 != 1*time.Minute {
			t.Fatalf("page 2 retry 2 delay = %v, want 1m", p2d2)
		}
		clk.Advance(p2d2)

		done := waitQueuePredicate(t, b, task.ID, "completed after transient retries", func(q CacheQueueTask) bool {
			return q.Status == CacheQueueCompleted
		})
		if done.CachedCount != 2 {
			t.Fatalf("CachedCount = %d, want 2", done.CachedCount)
		}
	})

	t.Run("stops after 4 bounded retries on persistent network errors", func(t *testing.T) {
		clk := newFakeQueueClock(time.Date(2026, 12, 2, 16, 0, 0, 0, time.UTC))
		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		b.subs.SetNowFunc(func() time.Time { return clk.Now() })
		seedBiliLogin(t, b)

		var calls atomic.Int32
		task, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "30002", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "30002", UserName: "PersistentNetErr",
		}, nil, func(context.Context, string) ([]queueCandidate, string, bool, error) {
			calls.Add(1)
			return nil, "", true, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "dial tcp timeout"}
		})
		if err != nil {
			t.Fatalf("enqueueCacheQueueWithPager: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.queue.Start(ctx)
		startDur, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		clk.Advance(startDur)

		wantDelays := []time.Duration{30 * time.Second, 1 * time.Minute, 2 * time.Minute, 5 * time.Minute}
		for i, want := range wantDelays {
			got, _ := clk.WaitForPendingTimer(t, 2*time.Second)
			if got != want {
				t.Fatalf("retry %d delay = %v, want %v", i+1, got, want)
			}
			clk.Advance(got)
		}

		stopped := waitQueuePredicate(t, b, task.ID, "stopped after exhausting 4 network retries", func(q CacheQueueTask) bool {
			return q.Status == CacheQueueStopped
		})
		if calls.Load() != 5 {
			t.Fatalf("pager calls = %d, want 5 (1 initial + 4 retries)", calls.Load())
		}
		if !strings.Contains(stopped.StopReason, "读取列表失败") {
			t.Fatalf("StopReason = %q, want 读取列表失败", stopped.StopReason)
		}
	})

	t.Run("non-network pager error stops immediately without retry", func(t *testing.T) {
		clk := newFakeQueueClock(time.Date(2026, 12, 2, 17, 0, 0, 0, time.UTC))
		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		b.subs.SetNowFunc(func() time.Time { return clk.Now() })
		seedBiliLogin(t, b)

		var calls atomic.Int32
		task, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "30003", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "30003", UserName: "ForbiddenCreator",
		}, nil, func(context.Context, string) ([]queueCandidate, string, bool, error) {
			calls.Add(1)
			return nil, "", true, &site.Error{Site: site.Bilibili, Kind: site.ErrKindForbidden, Message: "access denied"}
		})
		if err != nil {
			t.Fatalf("enqueueCacheQueueWithPager: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.queue.Start(ctx)
		startDur, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		clk.Advance(startDur)

		waitQueuePredicate(t, b, task.ID, "stopped immediately on forbidden", func(q CacheQueueTask) bool {
			return q.Status == CacheQueueStopped
		})
		if calls.Load() != 1 {
			t.Fatalf("forbidden pager calls = %d, want 1", calls.Load())
		}
	})
}

func TestAudit6XLocalRateLimitWakeAfterBlockedUntilAndBiliQuotaBatchRecovery(t *testing.T) {
	t.Parallel()
	t.Run("X local_rl wakes after BlockedUntil with zero bounce-back", func(t *testing.T) {
		now := time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
		clk := newFakeQueueClock(now)
		resetAt := now.Add(2 * time.Minute)
		// Deterministic 40.5s jitter (8-byte little-endian nanoseconds) -> BlockedUntil = resetAt + 40.5s.
		jitterBuf := make([]byte, 8)
		v := uint64((40500 * time.Millisecond).Nanoseconds())
		for i := 0; i < 8; i++ {
			jitterBuf[i] = byte(v >> (8 * i))
		}
		wantBlockedUntil := resetAt.Add(40500 * time.Millisecond)

		h := newXServiceTestHarness(t, func(o *Options) {
			o.DisableBgWorkers = true
			o.CacheQueueClock = clk
			o.CacheQueueRand = func(int) int { return 0 }
			o.CacheQueuePacing = &CacheQueuePacing{
				ItemMinDelay:        5 * time.Second,
				ItemMaxDelay:        5 * time.Second,
				LongRestMinItems:    50,
				LongRestMaxItems:    50,
				LongRestMinDelay:    time.Minute,
				LongRestMaxDelay:    time.Minute,
				BackoffCoolMinDelay: 5 * time.Second,
				BackoffCoolMaxDelay: 20 * time.Second,
				QuotaCoolMinDelay:   15 * time.Second,
				QuotaCoolMaxDelay:   60 * time.Second,
			}
			o.XOpts.Now = func() time.Time { return clk.Now() }
			o.XOpts.RateLimitJitterMax = 60 * time.Second
			o.XOpts.Entropy = bytes.NewReader(jitterBuf)
		})
		h.backend.subs.SetNowFunc(func() time.Time { return clk.Now() })
		h.loginX(t)

		var hits atomic.Int32
		h.mu.Lock()
		h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
			if !strings.HasSuffix(r.URL.Path, "/"+x.OpUserByRestId) {
				return false
			}
			n := hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-rate-limit-limit", "50")
			if n == 1 {
				// 1st call returns remaining=1 -> arms proactive local brake until resetAt + 40s.
				w.Header().Set("x-rate-limit-remaining", "1")
			} else {
				w.Header().Set("x-rate-limit-remaining", "49")
			}
			w.Header().Set("x-rate-limit-reset", strconv.FormatInt(resetAt.Unix(), 10))
			_, _ = w.Write([]byte(`{"data":{"user":{"result":` +
				synthXUserCoreJSON("1000000000000000099", "audit6_x", "Audit6 X", h.xSrv.URL+"/xcdn/creator_avatar.png", "Bio", 1) +
				`}}}`))
			return true
		}
		h.mu.Unlock()

		// Arm proactive local_rl brake on OpUserByRestId (BlockedUntil = resetAt + 40s).
		if _, err := h.backend.x.GetUserByRestId(context.Background(), "1000000000000000099"); err != nil {
			t.Fatalf("seed GetUserByRestId: %v", err)
		}

		var pagerCalls atomic.Int32
		task, err := h.backend.enqueueCacheQueueWithPager(site.X, "posts", "1000000000000000099", CacheQueueRequest{
			Site: "x", List: "posts", User: "1000000000000000099", UserName: "Audit6 X",
		}, nil, func(stepCtx context.Context, _ string) ([]queueCandidate, string, bool, error) {
			pagerCalls.Add(1)
			if _, err := h.backend.x.GetUserByRestId(stepCtx, "1000000000000000099"); err != nil {
				return nil, "", true, err
			}
			return []queueCandidate{{
				key:   "x:dynamic:1800000000000000001",
				title: "Post after local_rl",
				enqueue: func(context.Context) (queueEnqueued, error) {
					return queueEnqueued{itemKey: "x:dynamic:1800000000000000001", title: "Post after local_rl"}, nil
				},
			}}, "", false, nil
		})
		if err != nil {
			t.Fatalf("enqueueCacheQueueWithPager(x): %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.backend.queue.Start(ctx)

		// First pager call hits local_rl -> waiting_backoff with deadline strictly AFTER BlockedUntil!
		waitQueuePredicate(t, h.backend, task.ID, "x queue enters local_rl waiting_backoff", func(q CacheQueueTask) bool {
			return q.Status == CacheQueueWaitingBackoff
		})
		waitDur, wakeAt := clk.WaitForPendingTimer(t, 2*time.Second)
		if !wakeAt.After(wantBlockedUntil) {
			t.Fatalf("X local_rl wakeAt = %v, want strictly after BlockedUntil %v (otherwise bounces back into local_rl)", wakeAt, wantBlockedUntil)
		}
		if active, _ := h.backend.subs.IsSiteInBackoff(string(site.X)); active {
			t.Fatal("local_rl must NOT escalate X site-wide backoff")
		}

		// Advancing once to wakeAt must succeed on the VERY FIRST wake (total pagerCalls == 2, zero bounce!).
		clk.Advance(waitDur)
		done := waitQueuePredicate(t, h.backend, task.ID, "x queue completes cleanly on first wake", func(q CacheQueueTask) bool {
			return q.Status == CacheQueueCompleted
		})
		if done.CachedCount != 1 {
			t.Fatalf("CachedCount = %d, want 1", done.CachedCount)
		}
		if pagerCalls.Load() != 2 {
			t.Fatalf("pagerCalls = %d, want 2 (1 local_rl + 1 clean wake, zero early-wake bounce)", pagerCalls.Load())
		}
	})

	t.Run("Bilibili ErrKindQuota waits for batch of 5 tokens instead of 1-token thrash", func(t *testing.T) {
		now := time.Date(2026, 12, 2, 19, 0, 0, 0, time.UTC)
		clk := newFakeQueueClock(now)

		b, err := NewBackend(Options{
			Locations:        testLocations(t),
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clk,
			CacheQueueRand:   func(int) int { return 0 },
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		b.subs.SetNowFunc(func() time.Time { return clk.Now() })
		seedBiliLogin(t, b)

		task, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "40001", CacheQueueRequest{
			Site: "bilibili", List: "dynamics", User: "40001", UserName: "QuotaBatchCreator",
		}, nil, func(context.Context, string) ([]queueCandidate, string, bool, error) {
			return nil, "", false, fmt.Errorf("should pause before paging under exhausted quota")
		})
		if err != nil {
			t.Fatalf("enqueueCacheQueueWithPager: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		b.queue.Start(ctx)
		startDur, _ := clk.WaitForPendingTimer(t, 2*time.Second)

		// Seed full Bilibili hourly quota relative to the wake time right after startup delay:
		// token[0] expires in +1m, token[4] (5th token) expires in +10m, rest in +50m.
		afterStart := clk.Now().UTC().Add(startDur)
		biliLimit := subscription.SiteHourlyQuotaLimit("bilibili")
		tokens := make([]int64, biliLimit)
		ages := []time.Duration{59 * time.Minute, 57 * time.Minute, 55 * time.Minute, 53 * time.Minute, 50 * time.Minute}
		for i := 0; i < len(tokens); i++ {
			if i < len(ages) {
				tokens[i] = afterStart.Add(-ages[i]).Unix()
			} else {
				tokens[i] = afterStart.Add(-10 * time.Minute).Unix()
			}
		}
		if err := b.subs.SaveSiteSchedulerState("bilibili", subscription.SchedulerState{
			Site:            "bilibili",
			TokenTimestamps: tokens,
		}); err != nil {
			t.Fatalf("SaveSiteSchedulerState: %v", err)
		}
		clk.Advance(startDur)

		waitQueuePredicate(t, b, task.ID, "bilibili quota waiting_backoff", func(q CacheQueueTask) bool {
			return q.Status == CacheQueueWaitingBackoff
		})
		_, wakeAt := clk.WaitForPendingTimer(t, 2*time.Second)
		// 5th token expires at afterStart+10m; QuotaCoolMinDelay=15s (CacheQueueRand=0 -> +15s).
		wantBatchExpiry := afterStart.Add(10 * time.Minute)
		if wakeAt.Before(wantBatchExpiry.Add(15*time.Second)) || wakeAt.After(wantBatchExpiry.Add(60*time.Second)) {
			t.Fatalf("quota wakeAt = %v, want in [%v, %v] (batch of 5 tokens, not 1-token +%v)",
				wakeAt, wantBatchExpiry.Add(15*time.Second), wantBatchExpiry.Add(60*time.Second), time.Minute)
		}
	})
}
