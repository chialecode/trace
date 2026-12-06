package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
	"github.com/chialecode/trace/internal/subscription"
)

type synthLocalRateLimitErr struct {
	siteID  site.ID
	resetAt time.Time
	local   bool
}

func (e *synthLocalRateLimitErr) Error() string { return "synthetic rate limited" }
func (e *synthLocalRateLimitErr) Unwrap() error {
	return &site.Error{Site: e.siteID, Kind: site.ErrKindRateLimited, Message: "synthetic rate limited"}
}
func (e *synthLocalRateLimitErr) RateLimitResetAt() time.Time { return e.resetAt }
func (e *synthLocalRateLimitErr) IsLocalRateLimit() bool      { return e.local }

func seedXCookieCred(t *testing.T, b *Backend) {
	t.Helper()
	if _, err := b.credMgr.X().SaveXManual("auth_token=synthxauth0123456789abcdef; ct0=synthxct00123456789abcdef012345"); err != nil {
		t.Fatalf("SaveXManual: %v", err)
	}
}

func seedWeiboCookieCred(t *testing.T, b *Backend) {
	t.Helper()
	if _, err := b.credMgr.Weibo().SaveWeiboManual("SUB=synth_wb_sub_01; XSRF-TOKEN=synth_wb_xsrf_01"); err != nil {
		t.Fatalf("SaveWeiboManual: %v", err)
	}
}

func TestOrchestratorSkippedPageCooldownStopsXSpinStorm(t *testing.T) {
	t.Parallel()
	clk := newFakeQueueClock(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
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
	seedXCookieCred(t, b)

	// Seed an already-cached X item so page 1 has 0 enqueued items (all skipped).
	itemDir := filepath.Join(b.GetSettings().CacheDir, "x", "3000000001", "posts", "1900000000000000001")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Site:   "x",
		Kind:   "dynamic",
		ID:     "1900000000000000001",
		RawID:  "1900000000000000001",
		Title:  "Cached tweet",
		Status: "complete",
	}); err != nil {
		t.Fatal(err)
	}

	var pageCalls atomic.Int32
	pager := func(_ context.Context, cursor string) ([]queueCandidate, string, bool, error) {
		n := pageCalls.Add(1)
		if n == 1 {
			return []queueCandidate{{
				key:   "x:dynamic:1900000000000000001",
				title: "Cached tweet",
				enqueue: func(context.Context) (queueEnqueued, error) {
					return queueEnqueued{itemKey: "x:dynamic:1900000000000000001", title: "Cached tweet"}, nil
				},
			}}, "cursor_p2", true, nil
		}
		return []queueCandidate{{
			key:   "x:dynamic:1900000000000000002",
			title: "Fresh tweet",
			enqueue: func(context.Context) (queueEnqueued, error) {
				return queueEnqueued{itemKey: "x:dynamic:1900000000000000002", title: "Fresh tweet"}, nil
			},
		}}, "", false, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.queue.Start(ctx)

	task, err := b.enqueueCacheQueueWithPager(site.X, "posts", "3000000001", CacheQueueRequest{
		Site: "x", List: "posts", User: "3000000001", UserName: "SynthX",
	}, nil, pager)
	if err != nil {
		t.Fatal(err)
	}

	// All items on page 1 were skipped -> MUST arm X's 20-28s skipped-page cooldown (min 20s with rng=0).
	dur, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	if dur < 20*time.Second || dur > 28*time.Second {
		t.Fatalf("X skipped-page cooldown = %v, want in [20s, 28s]", dur)
	}
	if pageCalls.Load() != 1 {
		t.Fatalf("page 2 fetched before skipped-page cooldown elapsed: calls=%d", pageCalls.Load())
	}

	clk.Advance(dur)
	final := waitQueuePredicate(t, b, task.ID, "completed after skipped-page wait", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueCompleted
	})
	if final.CachedCount != 1 || final.SkippedCount != 1 || pageCalls.Load() != 2 {
		t.Fatalf("unexpected final state: cached=%d skipped=%d pageCalls=%d", final.CachedCount, final.SkippedCount, pageCalls.Load())
	}
}

func TestOrchestratorZeroAPIDecoupledFromLongRestAndAPILongRestWorks(t *testing.T) {
	t.Parallel()
	clk := newFakeQueueClock(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
		CacheQueueRand:   func(int) int { return 0 },
		CacheQueuePacing: &CacheQueuePacing{
			ItemMinDelay:        20 * time.Second,
			ItemMaxDelay:        20 * time.Second,
			ZeroAPIItemMinDelay: 6 * time.Second,
			ZeroAPIItemMaxDelay: 6 * time.Second,
			LongRestMinItems:    2,
			LongRestMaxItems:    2,
			LongRestMinDelay:    3 * time.Minute,
			LongRestMaxDelay:    3 * time.Minute,
			BackoffCoolMinDelay: 10 * time.Minute,
			BackoffCoolMaxDelay: 10 * time.Minute,
			StartupMinDelay:     time.Second,
			StartupMaxDelay:     time.Second,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedBiliLogin(t, b)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.queue.Start(ctx)

	// 1) 4 consecutive 0-API items with LongRestMinItems=2 MUST NEVER trigger a 3m long rest!
	zeroItems := make([]queueCandidate, 4)
	for i := range zeroItems {
		id := fmt.Sprintf("bilibili:dynamic:900100%d", i+1)
		zeroItems[i] = queueCandidate{
			key:   id,
			title: "ZeroAPI",
			enqueue: func(context.Context) (queueEnqueued, error) {
				return queueEnqueued{itemKey: id, title: "ZeroAPI", reusedListPlan: true}, nil
			},
		}
	}
	tZero, err := b.enqueueCacheQueueWithPager(site.Bilibili, "dynamics", "9001", CacheQueueRequest{
		Site: "bilibili", List: "dynamics", User: "9001",
	}, zeroItems, func(context.Context, string) ([]queueCandidate, string, bool, error) {
		return nil, "", false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		d, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		if d != 6*time.Second {
			t.Fatalf("0-API step %d delay = %v, want 6s (must never trigger 3m API long rest)", i, d)
		}
		clk.Advance(d)
	}
	waitQueuePredicate(t, b, tZero.ID, "0-API task completed", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueCompleted
	})

	// 2) 3 API-consuming items with LongRestMinItems=2 MUST trigger 3m long rest after item #2!
	apiItems := make([]queueCandidate, 3)
	for i := range apiItems {
		id := fmt.Sprintf("bilibili:video:BV1API00000%d", i+1)
		apiItems[i] = queueCandidate{
			key:   id,
			title: "APIVideo",
			enqueue: func(context.Context) (queueEnqueued, error) {
				return queueEnqueued{itemKey: id, title: "APIVideo", reusedListPlan: false}, nil
			},
		}
	}
	tAPI, err := b.enqueueCacheQueueWithPager(site.Bilibili, "videos", "9002", CacheQueueRequest{
		Site: "bilibili", List: "videos", User: "9002",
	}, apiItems, func(context.Context, string) ([]queueCandidate, string, bool, error) {
		return nil, "", false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	d1, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	if d1 != 20*time.Second {
		t.Fatalf("API item #1 delay = %v, want 20s", d1)
	}
	clk.Advance(d1)
	d2, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	if d2 != 3*time.Minute {
		t.Fatalf("API item #2 long rest = %v, want 3m", d2)
	}
	clk.Advance(d2)
	waitQueuePredicate(t, b, tAPI.ID, "API task completed", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueCompleted
	})
}

func TestOrchestratorExplicitResetNoStackedCoolAndLocalRateLimitNoSiteEscalation(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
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
	seedXCookieCred(t, b)
	b.subs.SetRateLimitJitterFunc(func() time.Duration { return 0 })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.queue.Start(ctx)

	// Case A: Local proactive op rate limit -> wakes at resetAt + [5s, 20s], ZERO site-wide BackoffLevel escalation!
	localReset := now.Add(3 * time.Minute)
	var localCalls atomic.Int32
	tLocal, err := b.enqueueCacheQueueWithPager(site.X, "posts", "3000000010", CacheQueueRequest{
		Site: "x", List: "posts", User: "3000000010",
	}, nil, func(context.Context, string) ([]queueCandidate, string, bool, error) {
		if localCalls.Add(1) == 1 {
			return nil, "", false, &synthLocalRateLimitErr{siteID: site.X, resetAt: localReset, local: true}
		}
		return []queueCandidate{{
			key:   "x:dynamic:1900000000000000101",
			title: "ok",
			enqueue: func(context.Context) (queueEnqueued, error) {
				return queueEnqueued{itemKey: "x:dynamic:1900000000000000101", title: "ok"}, nil
			},
		}}, "", false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	durLocal, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	// Expected: 3m + 5s (rng=0 in [5s, 20s]), NOT 3m + 10m!
	if durLocal < 3*time.Minute+5*time.Second || durLocal > 3*time.Minute+20*time.Second {
		t.Fatalf("local rate limit wait = %v, want in [3m5s, 3m20s]", durLocal)
	}
	if stX := b.subs.GetSiteSchedulerState("x"); stX.BackoffLevel != 0 || stX.ConsecutiveFailures != 0 || stX.BackoffUntil != "" {
		t.Fatalf("local rate limit must not escalate X site-wide backoff: %+v", stX)
	}
	clk.Advance(durLocal)
	waitQueuePredicate(t, b, tLocal.ID, "local rate limit task completed", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueCompleted
	})

	// Case B: Server explicit RateLimitResetAt -> wakes at resetAt + [5s, 20s], NOT resetAt + 10..30m BackoffCool!
	srvReset := clk.Now().UTC().Add(5 * time.Minute)
	var srvCalls atomic.Int32
	tSrv, err := b.enqueueCacheQueueWithPager(site.X, "posts", "3000000011", CacheQueueRequest{
		Site: "x", List: "posts", User: "3000000011",
	}, nil, func(context.Context, string) ([]queueCandidate, string, bool, error) {
		if srvCalls.Add(1) == 1 {
			return nil, "", false, &synthLocalRateLimitErr{siteID: site.X, resetAt: srvReset, local: false}
		}
		return nil, "", false, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	durSrv, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	if durSrv < 5*time.Minute+5*time.Second || durSrv > 5*time.Minute+20*time.Second {
		t.Fatalf("explicit server resetAt wait = %v, want in [5m5s, 5m20s] (no stacked 10-30m BackoffCool)", durSrv)
	}
	clk.Advance(durSrv)
	waitQueuePredicate(t, b, tSrv.ID, "server resetAt task completed", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueCompleted
	})
}

func TestOrchestratorBackfillDeprioritizedAndTwoStrikeRiskControlSelfPause(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	clk := newFakeQueueClock(now)

	// Fake Douyin detail endpoint always returning risk control.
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
	seedDouyinLogin(t, b)

	// Seed an outdated local Douyin work needing site_backfill (CacheStandardVersion=0).
	itemDir := filepath.Join(b.GetSettings().CacheDir, "douyin", "MS4wLjABAAAA_backfill_01", "works", "7600000000000000099")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Site:                 "douyin",
		Kind:                 "dynamic",
		ID:                   "7600000000000000099",
		RawID:                "7600000000000000099",
		Author:               library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_backfill_01", Name: "BackfillCreator"},
		Title:                "Legacy Douyin Work",
		Status:               "complete",
		CacheStandardVersion: 0,
	}); err != nil {
		t.Fatal(err)
	}

	// Enqueue site_backfill FIRST, then full_cache SECOND -> full_cache MUST be placed ahead of site_backfill!
	bfTask, err := b.startSiteBackfillTask(site.Douyin, 1, backfillPhaseFallbackDetail)
	if err != nil {
		t.Fatalf("startSiteBackfillTask: %v", err)
	}
	fcTask, err := b.enqueueCacheQueueWithPager(site.Douyin, "works", "MS4wLjABAAAA_fresh_02", CacheQueueRequest{
		Site: "douyin", List: "works", User: "MS4wLjABAAAA_fresh_02", Origin: QueueOriginFullCache,
	}, []queueCandidate{{
		key:   "douyin:video:7600000000000000100",
		title: "Fresh work",
		enqueue: func(context.Context) (queueEnqueued, error) {
			return queueEnqueued{itemKey: "douyin:video:7600000000000000100", title: "Fresh work"}, nil
		},
	}}, func(context.Context, string) ([]queueCandidate, string, bool, error) {
		return nil, "", false, nil
	})
	if err != nil {
		t.Fatalf("enqueue full_cache: %v", err)
	}

	list := b.ListCacheQueue()
	if len(list) < 2 || list[0].ID != fcTask.ID || list[1].ID != bfTask.ID {
		t.Fatalf("expected full_cache (%s) prioritized ahead of site_backfill (%s), got %+v", fcTask.ID, bfTask.ID, list)
	}

	// Start worker: Start() arms startup delay on the head task (full_cache); advance past it.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.queue.Start(ctx)
	startDur, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	clk.Advance(startDur)

	waitQueuePredicate(t, b, fcTask.ID, "full_cache ran first and completed", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueCompleted
	})

	// Strike 1 on site_backfill -> waiting_backoff.
	waitQueuePredicate(t, b, bfTask.ID, "site_backfill strike 1 waiting_backoff", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaitingBackoff
	})
	// Advance past backoff -> Strike 2 with 0 progress -> MUST self-pause with PauseReason="risk_control"!
	d1, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	clk.Advance(d1)
	paused := waitQueuePredicate(t, b, bfTask.ID, "site_backfill self-paused after 2 risk stops", func(q CacheQueueTask) bool {
		return q.Status == CacheQueuePaused && q.PauseReason == "risk_control"
	})

	// Clearing site backoff (e.g. via GetSelfProfile manual probe) MUST NOT auto-wake the self-paused backfill!
	b.subs.ClearSiteBackoff("douyin")
	b.queue.wakeSite(site.Douyin)
	time.Sleep(30 * time.Millisecond)
	afterClear, _ := b.FindCacheQueueTask("douyin", CacheQueueBackfillUser, CacheQueueListSiteBackfill)
	if afterClear.Status != CacheQueuePaused || afterClear.PauseReason != "risk_control" {
		t.Fatalf("ClearSiteBackoff must not wake self-paused site_backfill, got %+v (paused=%+v)", afterClear, paused)
	}
}

func TestOrchestratorTierC1SubscribedTimelineBackfillDouyin(t *testing.T) {
	t.Parallel()
	clk := newFakeQueueClock(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	subSecUID := "MS4wLjABAAAA_sub_tierc1_01"

	var postCalls, detailCalls atomic.Int32
	dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/aweme/post/":
			postCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 0,
				"has_more":    0,
				"max_cursor":  0,
				"aweme_list": []map[string]any{
					{
						"aweme_id":    "7600000000000000201",
						"desc":        "Matched Work 1",
						"create_time": 1700000500,
						"author":      map[string]any{"sec_uid": subSecUID, "nickname": "TierC1Creator"},
						"images":      []map[string]any{{"url_list": []string{"http://" + r.Host + "/img1.jpg"}}},
					},
					{
						"aweme_id":    "7600000000000000202",
						"desc":        "Matched Work 2",
						"create_time": 1700000400,
						"author":      map[string]any{"sec_uid": subSecUID, "nickname": "TierC1Creator"},
						"images":      []map[string]any{{"url_list": []string{"http://" + r.Host + "/img2.jpg"}}},
					},
				},
			})
		case r.URL.Path == "/aweme/detail/":
			detailCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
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
				AwemePost:   dySrv.URL + "/aweme/post/",
				AwemeDetail: dySrv.URL + "/aweme/detail/",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedDouyinLogin(t, b)

	// Subscribe to subSecUID and seed 2 legacy Douyin items needing backfill.
	if _, err := b.subs.Create("TierC1Test", "", []subscription.AccountRef{
		{Site: "douyin", UID: subSecUID, Name: "TierC1Creator"},
	}, subscription.SubRules{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"7600000000000000201", "7600000000000000202"} {
		itemDir := filepath.Join(b.GetSettings().CacheDir, "douyin", subSecUID, "works", id)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
			Site:                 "douyin",
			Kind:                 "dynamic",
			ID:                   id,
			RawID:                id,
			Author:               library.ItemAuthor{Site: "douyin", UID: subSecUID, Name: "TierC1Creator"},
			Title:                "Old " + id,
			Status:               "complete",
			CacheStandardVersion: 0,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Verify Tier C1 groups subscribed items and scans via aweme/post with ZERO aweme/detail calls!
	cands, err := b.scanSiteBackfillCandidates(site.Douyin, nil)
	if err != nil || len(cands) != 2 {
		t.Fatalf("scanSiteBackfillCandidates = %d err=%v, want 2", len(cands), err)
	}
	uids, grouped := b.groupSiteBackfillSubscribed(site.Douyin, cands)
	if len(uids) != 1 || uids[0] != subSecUID || len(grouped[subSecUID]) != 2 {
		t.Fatalf("groupSiteBackfillSubscribed = %v %d, want 1 subscribed UID with 2 items", uids, len(grouped[subSecUID]))
	}

	_, details, err := b.douyinUserWorks(context.Background(), subSecUID, "", nil)
	if err != nil || len(details) != 2 {
		t.Fatalf("douyinUserWorks = %d err=%v", len(details), err)
	}
	if postCalls.Load() != 1 || detailCalls.Load() != 0 {
		t.Fatalf("expected 1 aweme/post batch call and 0 aweme/detail calls, got post=%d detail=%d", postCalls.Load(), detailCalls.Load())
	}
}

func TestOrchestratorWeiboPartialHitRetentionCacheCapacityPreviewH2AndLiveStopBreak(t *testing.T) {
	t.Parallel()
	var dyLiveCalls atomic.Int32
	dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dyLiveCalls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"status_code":2154,"status_msg":"risk"}`))
	}))
	defer dySrv.Close()

	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		DouyinOpts: douyin.ClientOptions{
			AllowLocalhost: true,
			MinInterval:    -1,
			JitterMax:      -1,
			Endpoints: douyin.Endpoints{
				LiveWebEnter:   dySrv.URL + "/webcast/room/web/enter/",
				LiveReflowInfo: dySrv.URL + "/webcast/room/reflow/info/",
				LiveCheckAlive: dySrv.URL + "/webcast/room/check_alive/",
				ProfileOther:   dySrv.URL + "/aweme/v1/web/user/profile/other/",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedDouyinLogin(t, b)
	seedWeiboCookieCred(t, b)

	// C2: Verify plan caches raised to capacity 512 and TTL 15m.
	if douyinWorkCacheMaxEntries != 512 || douyinWorkCacheTTL != 15*time.Minute {
		t.Fatalf("douyinWorkCache = (%d, %v), want (512, 15m)", douyinWorkCacheMaxEntries, douyinWorkCacheTTL)
	}
	if weiboPostCacheMaxEntries != 512 || weiboPostCacheTTL != 15*time.Minute {
		t.Fatalf("weiboPostCache = (%d, %v), want (512, 15m)", weiboPostCacheMaxEntries, weiboPostCacheTTL)
	}
	if xPostCacheMaxEntries != 512 || xPostCacheTTL != 15*time.Minute {
		t.Fatalf("xPostCache = (%d, %v), want (512, 15m)", xPostCacheMaxEntries, xPostCacheTTL)
	}

	// C3: Weibo page 1 with 1 cache hit + 1 cache miss MUST retain page 1 (fallbackRefetch=false)!
	hitPost := weibo.Post{
		Mid:    "5000000000000001",
		Text:   "Cached weibo post",
		Author: weibo.AuthorSummary{UID: "2000000001", ScreenName: "SynthWB"},
	}
	b.weiboPostCache.put(&hitPost, b.preferredWeiboCodec(), b.currentWeiboMaxResolution(), b.weiboRemoveWatermarkEnabled())
	loaded, _, fallback, err := b.buildQueueLoadedAndPager(site.Weibo, "posts", "2000000001", CacheQueueRequest{
		Site: "weibo",
		List: "posts",
		User: "2000000001",
		WeiboPosts: []WeiboPostView{
			{Mid: "5000000000000001", Text: "Cached weibo post"},
			{Mid: "5000000000000002", Text: "Uncached weibo post"},
		},
	})
	if err != nil {
		t.Fatalf("buildQueueLoadedAndPager weibo: %v", err)
	}
	if fallback || len(loaded) != 2 {
		t.Fatalf("expected Weibo page 1 retained with 2 candidates (fallback=false) when 1 hits cache, got fallback=%v len=%d", fallback, len(loaded))
	}

	// C7: weiboPreviewHTTPClient pools a single *http.Client with ForceAttemptHTTP2=true.
	spec := site.MediaTransportSpec{AllowLocalhost: false}
	c1, _ := b.weiboPreviewHTTPClient(spec)
	c2, _ := b.weiboPreviewHTTPClient(spec)
	if c1 == nil || c1 != c2 {
		t.Fatalf("expected pooled weiboPreviewHTTPClient singleton, got %p vs %p", c1, c2)
	}
	tr, ok := c1.Transport.(*http.Transport)
	if !ok || !tr.ForceAttemptHTTP2 {
		t.Fatalf("expected ForceAttemptHTTP2=true on weiboPreviewHTTPClient transport, got ok=%v h2=%v", ok, tr != nil && tr.ForceAttemptHTTP2)
	}

	// C8: LiveStatuses breaks out of Douyin account loop immediately on round-stop (ErrKindRiskControl).
	if _, err := b.subs.Create("DyLive1", "", []subscription.AccountRef{
		{Site: "douyin", UID: "MS4wLjABAAAA_live_test_0001", Name: "L1", WebRID: "10001"},
	}, subscription.SubRules{AutoRecord: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.subs.Create("DyLive2", "", []subscription.AccountRef{
		{Site: "douyin", UID: "MS4wLjABAAAA_live_test_0002", Name: "L2", WebRID: "10002"},
	}, subscription.SubRules{AutoRecord: true}); err != nil {
		t.Fatal(err)
	}
	_, liveErr := b.LiveStatuses(context.Background(), []string{"douyin:MS4wLjABAAAA_live_test_0001", "douyin:MS4wLjABAAAA_live_test_0002"})
	if got := dyLiveCalls.Load(); got == 0 || got > 2 {
		t.Fatalf("expected LiveStatuses Douyin loop to stop after account #1 on risk control, got %d requests (err=%v)", got, liveErr)
	}
	if !errors.Is(nil, nil) {
		t.Fatal("unreachable")
	}
}

func TestXProfileCacheBypassedDuringSiteBackoffAndClearedOnStop(t *testing.T) {
	t.Parallel()
	h := newXServiceTestHarness(t, nil)
	ctx := context.Background()
	if _, err := h.backend.LoginWithCookie(ctx, string(site.X), synthXValidCookie, ""); err != nil {
		t.Fatalf("LoginWithCookie X: %v", err)
	}

	var blockWith429 atomic.Bool
	var profHTTPReqs atomic.Int32
	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "" && (filepath.Base(r.URL.Path) == x.OpUserByScreenName || filepath.Base(r.URL.Path) == x.OpUserByRestId) {
			profHTTPReqs.Add(1)
			if blockWith429.Load() {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Rate-Limit-Remaining", "0")
				w.Header().Set("X-Rate-Limit-Reset", fmt.Sprintf("%d", time.Now().Add(15*time.Minute).Unix()))
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"errors":[{"code":88,"message":"Rate limit exceeded"}]}`))
				return true
			}
		}
		return false
	}
	h.mu.Unlock()

	// 1. Populate the 2m profile cache via XUserByScreenName, verify normal XUser hits cache (0 extra HTTP).
	if _, err := h.backend.XUserByScreenName(ctx, synthXCreatorHandle); err != nil {
		t.Fatalf("XUserByScreenName: %v", err)
	}
	afterWarm := profHTTPReqs.Load()
	if afterWarm == 0 {
		t.Fatal("expected initial XUserByScreenName to issue upstream HTTP request")
	}
	if _, err := h.backend.XUser(ctx, synthXCreatorRestID); err != nil {
		t.Fatalf("cached XUser: %v", err)
	}
	if profHTTPReqs.Load() != afterWarm {
		t.Fatalf("expected XUser to hit 2m profile cache outside backoff, got %d -> %d HTTP calls", afterWarm, profHTTPReqs.Load())
	}

	// 2. Enter site-wide backoff directly via subs (simulating round/queue backoff) while upstream returns 429.
	h.backend.subs.RecordSiteAutomaticStop(string(site.X), site.ErrKindRateLimited)
	blockWith429.Store(true)

	if _, err := h.backend.XUser(ctx, synthXCreatorRestID); err == nil || site.KindOf(err) != site.ErrKindRateLimited {
		t.Fatalf("XUser during backoff must bypass cache and surface 429, got err=%v", err)
	}
	if profHTTPReqs.Load() != afterWarm+1 {
		t.Fatalf("expected XUser during backoff to perform 1 live HTTP probe, got %d", profHTTPReqs.Load()-afterWarm)
	}
	if inBackoff, _ := h.backend.subs.IsSiteInBackoff(string(site.X)); !inBackoff {
		t.Fatal("X backoff must NOT be cleared when live probe fails with 429")
	}

	if _, err := h.backend.XUserByScreenName(ctx, synthXCreatorHandle); err == nil || site.KindOf(err) != site.ErrKindRateLimited {
		t.Fatalf("XUserByScreenName during backoff must bypass cache and surface 429, got err=%v", err)
	}
	if profHTTPReqs.Load() != afterWarm+2 {
		t.Fatalf("expected XUserByScreenName during backoff to perform 1 live HTTP probe, got %d", profHTTPReqs.Load()-afterWarm)
	}
	if inBackoff, _ := h.backend.subs.IsSiteInBackoff(string(site.X)); !inBackoff {
		t.Fatal("X backoff must remain active after failed XUserByScreenName probe")
	}

	// 3. Re-warm cache after recovery, then verify recordXAutomaticStop proactively clears the profile cache.
	blockWith429.Store(false)
	if _, err := h.backend.XUserByScreenName(ctx, synthXCreatorHandle); err != nil {
		t.Fatalf("recovery XUserByScreenName: %v", err)
	}
	beforeStop := profHTTPReqs.Load()
	h.backend.recordXAutomaticStop(&site.Error{Site: site.X, Kind: site.ErrKindRiskControl, Message: "risk"})
	h.backend.subs.ClearSiteBackoff(string(site.X))
	if _, err := h.backend.XUser(ctx, synthXCreatorRestID); err != nil {
		t.Fatalf("post-clear XUser: %v", err)
	}
	if profHTTPReqs.Load() != beforeStop+1 {
		t.Fatalf("recordXAutomaticStop must clear X profile cache, got %d -> %d HTTP calls", beforeStop, profHTTPReqs.Load())
	}
}

func TestSiteBackfillTierC1BoundedByMinPubTsAndZeroMatchCap(t *testing.T) {
	t.Parallel()
	t.Run("stops_immediately_when_page_older_than_min_pending_pub_ts_minus_24h", func(t *testing.T) {
		clk := newFakeQueueClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
		subSecUID := "MS4wLjABAAAA_cutoff_uid_01"
		var postCalls atomic.Int32

		dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path != "/aweme/post/" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			postCalls.Add(1)
			// Return non-pinned items all older than pending PubTs (1700500000) - 24h (86400s),
			// while still advertising has_more=1 & max_cursor=999.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 0,
				"has_more":    1,
				"max_cursor":  999,
				"aweme_list": []map[string]any{
					{
						"aweme_id":    "7600000000000009001",
						"desc":        "Pinned Recent Item (ignored for cutoff)",
						"create_time": 1700600000,
						"is_top":      1,
						"author":      map[string]any{"sec_uid": subSecUID, "nickname": "CutoffCreator"},
						"images":      []map[string]any{{"url_list": []string{"http://" + r.Host + "/p.jpg"}}},
					},
					{
						"aweme_id":    "7600000000000009002",
						"desc":        "Older Non-Pinned Work",
						"create_time": 1700300000, // 200000s older than 1700500000 (> 24h)
						"author":      map[string]any{"sec_uid": subSecUID, "nickname": "CutoffCreator"},
						"images":      []map[string]any{{"url_list": []string{"http://" + r.Host + "/o.jpg"}}},
					},
				},
			})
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
				Endpoints:      douyin.Endpoints{AwemePost: dySrv.URL + "/aweme/post/"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		seedDouyinLogin(t, b)

		if _, err := b.subs.Create("CutoffSub", "", []subscription.AccountRef{
			{Site: "douyin", UID: subSecUID, Name: "CutoffCreator"},
		}, subscription.SubRules{}); err != nil {
			t.Fatal(err)
		}
		itemDir := filepath.Join(b.GetSettings().CacheDir, "douyin", subSecUID, "works", "7600000000000009999")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
			Site:                 "douyin",
			Kind:                 "dynamic",
			ID:                   "7600000000000009999",
			RawID:                "7600000000000009999",
			PubTs:                1700500000,
			Author:               library.ItemAuthor{Site: "douyin", UID: subSecUID, Name: "CutoffCreator"},
			Title:                "Missing Recent Item",
			Status:               "complete",
			CacheStandardVersion: 0,
		}); err != nil {
			t.Fatal(err)
		}

		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID:     "site-backfill-douyin-cutoff",
				Site:   string(site.Douyin),
				Kind:   CacheQueueKindSiteBackfill,
				Status: CacheQueueRunning,
			},
		}
		b.queue.mu.Lock()
		b.queue.tasks = append(b.queue.tasks, entry)
		b.queue.advanceSiteBackfillStep(context.Background(), entry)

		if postCalls.Load() != 1 {
			t.Fatalf("aweme/post calls = %d, want 1", postCalls.Load())
		}
		b.queue.mu.Lock()
		subIdx := entry.rec.BackfillSubIndex
		subLen := len(entry.rec.BackfillSubUIDs)
		cur := entry.rec.BackfillSubCursor
		b.queue.mu.Unlock()
		if subIdx != subLen || cur != "" {
			t.Fatalf("expected UID finished after minPendingPubTs cutoff, got subIdx=%d/%d cur=%q", subIdx, subLen, cur)
		}
	})

	t.Run("caps_consecutive_zero_match_pages_before_fallback", func(t *testing.T) {
		clk := newFakeQueueClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
		subSecUID := "MS4wLjABAAAA_cap_uid_0002"
		var postCalls atomic.Int32

		dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			n := postCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 0,
				"has_more":    1,
				"max_cursor":  1000 + n,
				"aweme_list": []map[string]any{
					{
						"aweme_id":    fmt.Sprintf("760000000000001%04d", n),
						"desc":        "Unmatched Work",
						"create_time": 1700500000 - int64(n)*60,
						"author":      map[string]any{"sec_uid": subSecUID, "nickname": "CapCreator"},
						"images":      []map[string]any{{"url_list": []string{"http://" + r.Host + "/c.jpg"}}},
					},
				},
			})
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
				Endpoints:      douyin.Endpoints{AwemePost: dySrv.URL + "/aweme/post/"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer b.Close()
		seedDouyinLogin(t, b)

		if _, err := b.subs.Create("CapSub", "", []subscription.AccountRef{
			{Site: "douyin", UID: subSecUID, Name: "CapCreator"},
		}, subscription.SubRules{}); err != nil {
			t.Fatal(err)
		}
		itemDir := filepath.Join(b.GetSettings().CacheDir, "douyin", subSecUID, "works", "7600000000000088888")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
			Site:                 "douyin",
			Kind:                 "dynamic",
			ID:                   "7600000000000088888",
			RawID:                "7600000000000088888",
			PubTs:                0, // unknown pubTs -> relies strictly on zero-match page cap
			Author:               library.ItemAuthor{Site: "douyin", UID: subSecUID, Name: "CapCreator"},
			Title:                "Deleted Or Unmatched Item",
			Status:               "complete",
			CacheStandardVersion: 0,
		}); err != nil {
			t.Fatal(err)
		}

		entry := &cacheQueueEntry{
			rec: cacheQueueRecord{
				ID:     "site-backfill-douyin-cap",
				Site:   string(site.Douyin),
				Kind:   CacheQueueKindSiteBackfill,
				Status: CacheQueueRunning,
			},
		}
		b.queue.mu.Lock()
		b.queue.tasks = append(b.queue.tasks, entry)
		b.queue.mu.Unlock()

		for step := 0; step < siteBackfillSubMaxZeroMatchPages+2; step++ {
			b.queue.mu.Lock()
			entry.rec.Status = CacheQueueRunning
			subIdx := entry.rec.BackfillSubIndex
			subLen := len(entry.rec.BackfillSubUIDs)
			if subLen > 0 && subIdx >= subLen {
				b.queue.mu.Unlock()
				break
			}
			b.queue.advanceSiteBackfillStep(context.Background(), entry)
		}

		if got := int(postCalls.Load()); got != siteBackfillSubMaxZeroMatchPages {
			t.Fatalf("aweme/post calls = %d, want exactly %d (zero-match cap)", got, siteBackfillSubMaxZeroMatchPages)
		}
		b.queue.mu.Lock()
		subIdx := entry.rec.BackfillSubIndex
		subLen := len(entry.rec.BackfillSubUIDs)
		b.queue.mu.Unlock()
		if subIdx != subLen {
			t.Fatalf("expected UID completed after hitting zero-match cap, got subIdx=%d/%d", subIdx, subLen)
		}
	})
}

func TestEnqueueBeforeWaitingBackfillPromotesNewTaskWithCooldown(t *testing.T) {
	t.Parallel()
	clk := newFakeQueueClock(time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC))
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
	seedDouyinLogin(t, b)

	coolUntil := clk.Now().UTC().Add(30 * time.Second).Format(time.RFC3339)
	backfillEntry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:        "site-backfill-douyin-active-wait",
			Site:      string(site.Douyin),
			List:      CacheQueueListSiteBackfill,
			Kind:      CacheQueueKindSiteBackfill,
			Status:    CacheQueueWaiting,
			NextRunAt: coolUntil,
		},
	}
	b.queue.mu.Lock()
	b.queue.tasks = append(b.queue.tasks, backfillEntry)
	b.queue.mu.Unlock()

	created, err := b.EnqueueCacheQueue(context.Background(), CacheQueueRequest{
		Site: "douyin",
		List: "works",
		User: "MS4wLjABAAAA_promote_user_01",
	})
	if err != nil {
		t.Fatalf("EnqueueCacheQueue: %v", err)
	}
	if created.Status != CacheQueueWaiting || created.NextRunAt != coolUntil {
		t.Fatalf("expected newly inserted user queue promoted to waiting inheriting cooldown %s, got status=%s nextRunAt=%s", coolUntil, created.Status, created.NextRunAt)
	}
	b.queue.mu.Lock()
	bfStatus := backfillEntry.rec.Status
	b.queue.mu.Unlock()
	if bfStatus != CacheQueueQueued {
		t.Fatalf("expected waiting backfill demoted to queued, got %s", bfStatus)
	}
}
