package subscription

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

func findSubscriptionByID(t *testing.T, mgr *Manager, id string) Subscription {
	t.Helper()
	subs, err := mgr.List()
	if err != nil {
		t.Fatalf("mgr.List: %v", err)
	}
	for _, s := range subs {
		if s.ID == id {
			return s
		}
	}
	t.Fatalf("subscription %q not found", id)
	return Subscription{}
}

func TestMultiAccountRoundErrorStateOrderIndependent(t *testing.T) {
	t.Parallel()

	runScenario := func(t *testing.T, weiboFirst bool) (Subscription, Subscription) {
		t.Helper()
		tmp := t.TempDir()
		db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
		if err != nil {
			t.Fatalf("open library.db: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
		updatesDB, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "updates.db"))
		if err != nil {
			t.Fatalf("open updates.db: %v", err)
		}
		t.Cleanup(func() { _ = updatesDB.Close() })

		subsPath := filepath.Join(tmp, "subscriptions.json")
		cfg := settings.Default(tmp).Subscription
		cfg.Enabled = true
		cfg.Mode = "interval"
		cfg.IntervalMinutes = 60
		mgr, err := NewManagerWithUpdatesDB(db, updatesDB, subsPath, nil, nil, nil, cfg, nil)
		if err != nil {
			t.Fatalf("NewManagerWithUpdatesDB: %v", err)
		}
		now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
		mgr.SetNowFunc(func() time.Time { return now })
		mgr.SetSleepFunc(func(context.Context, time.Duration) error { return nil })

		var gate chan struct{}
		weiboErr := error(&site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "合成微博账号不可用"})
		roundFailWeibo := true

		biliFetcher := &syntheticSiteFetcher{
			siteID: site.Bilibili,
			handler: func(ctx context.Context, _, _ string) (site.CreatorPostsPage, error) {
				if weiboFirst && gate != nil {
					select {
					case <-gate:
					case <-ctx.Done():
						return site.CreatorPostsPage{}, ctx.Err()
					}
				}
				return site.CreatorPostsPage{}, nil
			},
		}
		xFetcher := &syntheticSiteFetcher{
			siteID: site.X,
			handler: func(ctx context.Context, _, _ string) (site.CreatorPostsPage, error) {
				if weiboFirst && gate != nil {
					select {
					case <-gate:
					case <-ctx.Done():
						return site.CreatorPostsPage{}, ctx.Err()
					}
				}
				return site.CreatorPostsPage{}, nil
			},
		}
		wbFetcher := &syntheticSiteFetcher{
			siteID: site.Weibo,
			handler: func(ctx context.Context, _, _ string) (site.CreatorPostsPage, error) {
				if !weiboFirst && gate != nil {
					select {
					case <-gate:
					case <-ctx.Done():
						return site.CreatorPostsPage{}, ctx.Err()
					}
				}
				if weiboFirst && gate != nil {
					defer close(gate)
				}
				if roundFailWeibo {
					return site.CreatorPostsPage{}, weiboErr
				}
				return site.CreatorPostsPage{}, nil
			},
		}

		// When healthy sites finish first, release Weibo after both complete.
		biliDone := make(chan struct{})
		xDone := make(chan struct{})
		if !weiboFirst {
			biliOrig := biliFetcher.handler
			biliFetcher.handler = func(ctx context.Context, uid, cursor string) (site.CreatorPostsPage, error) {
				res, err := biliOrig(ctx, uid, cursor)
				select {
				case <-biliDone:
				default:
					close(biliDone)
				}
				return res, err
			}
			xOrig := xFetcher.handler
			xFetcher.handler = func(ctx context.Context, uid, cursor string) (site.CreatorPostsPage, error) {
				res, err := xOrig(ctx, uid, cursor)
				select {
				case <-xDone:
				default:
					close(xDone)
				}
				return res, err
			}
			wbOrig := wbFetcher.handler
			wbFetcher.handler = func(ctx context.Context, uid, cursor string) (site.CreatorPostsPage, error) {
				select {
				case <-biliDone:
				case <-ctx.Done():
					return site.CreatorPostsPage{}, ctx.Err()
				}
				select {
				case <-xDone:
				case <-ctx.Done():
					return site.CreatorPostsPage{}, ctx.Err()
				}
				return wbOrig(ctx, uid, cursor)
			}
		}

		mgr.RegisterFetcher(biliFetcher)
		mgr.RegisterFetcher(wbFetcher)
		mgr.RegisterFetcher(xFetcher)
		mgr.SetSiteAuthCheck(func(site.ID) bool { return true })

		sub, err := mgr.Create("跨站作者", "", []AccountRef{
			{Site: "bilibili", UID: "1001", Name: "B站号"},
			{Site: "weibo", UID: "5900010001", Name: "微博号"},
			{Site: "x", UID: "1800000000000001001", Name: "X号"},
		}, SubRules{ScheduledCheck: true})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Round 1: Weibo fails, Bilibili & X succeed.
		if weiboFirst {
			gate = make(chan struct{})
		}
		if _, err := mgr.CheckNow(ctx, 0); err != nil {
			t.Fatalf("Round 1 CheckNow: %v", err)
		}
		afterR1 := findSubscriptionByID(t, mgr, sub.ID)

		// Verify persisted subscriptions.json matches in-memory/SQLite state after reload.
		reloaded, err := NewManagerWithUpdatesDB(db, updatesDB, subsPath, nil, nil, nil, cfg, nil)
		if err != nil {
			t.Fatalf("reload manager: %v", err)
		}
		reloadedR1 := findSubscriptionByID(t, reloaded, sub.ID)
		if reloadedR1.ConsecutiveFailures != afterR1.ConsecutiveFailures || reloadedR1.LastError != afterR1.LastError {
			t.Fatalf("reloaded R1 mismatch: disk=(%d, %q) vs live=(%d, %q)",
				reloadedR1.ConsecutiveFailures, reloadedR1.LastError,
				afterR1.ConsecutiveFailures, afterR1.LastError)
		}

		// Round 2: Weibo still fails, Bilibili & X succeed.
		now = now.Add(10 * time.Minute)
		gate = nil
		if _, err := mgr.CheckNow(ctx, 0); err != nil {
			t.Fatalf("Round 2 CheckNow: %v", err)
		}
		afterR2 := findSubscriptionByID(t, mgr, sub.ID)

		// Round 3: Weibo recovers -> creator-level error state clears cleanly.
		now = now.Add(10 * time.Minute)
		roundFailWeibo = false
		if _, err := mgr.CheckNow(ctx, 0); err != nil {
			t.Fatalf("Round 3 CheckNow: %v", err)
		}
		afterR3 := findSubscriptionByID(t, mgr, sub.ID)
		if afterR3.ConsecutiveFailures != 0 || afterR3.LastError != "" {
			t.Fatalf("Round 3 recovery did not clear error state: failures=%d lastError=%q",
				afterR3.ConsecutiveFailures, afterR3.LastError)
		}

		return afterR1, afterR2
	}

	r1WeiboFirst, r2WeiboFirst := runScenario(t, true)
	r1HealthyFirst, r2HealthyFirst := runScenario(t, false)

	wantErr := "weibo [unavailable]: 合成微博账号不可用"
	if r1WeiboFirst.ConsecutiveFailures != 1 || r1WeiboFirst.LastError != wantErr || r1WeiboFirst.LastSuccessAt == "" {
		t.Fatalf("weibo-first R1 = (failures=%d, err=%q, success=%q), want (1, %q, non-empty)",
			r1WeiboFirst.ConsecutiveFailures, r1WeiboFirst.LastError, r1WeiboFirst.LastSuccessAt, wantErr)
	}
	if r1HealthyFirst.ConsecutiveFailures != r1WeiboFirst.ConsecutiveFailures || r1HealthyFirst.LastError != r1WeiboFirst.LastError {
		t.Fatalf("order divergence in R1: healthy-first=(%d, %q) vs weibo-first=(%d, %q)",
			r1HealthyFirst.ConsecutiveFailures, r1HealthyFirst.LastError,
			r1WeiboFirst.ConsecutiveFailures, r1WeiboFirst.LastError)
	}
	if r2WeiboFirst.ConsecutiveFailures != 2 || r2HealthyFirst.ConsecutiveFailures != 2 || r2WeiboFirst.LastError != wantErr || r2HealthyFirst.LastError != wantErr {
		t.Fatalf("R2 mismatch: weibo-first=(%d, %q), healthy-first=(%d, %q), want (2, %q)",
			r2WeiboFirst.ConsecutiveFailures, r2WeiboFirst.LastError,
			r2HealthyFirst.ConsecutiveFailures, r2HealthyFirst.LastError, wantErr)
	}
}

func TestMultiAccountMultipleSiteFailuresCanonicalOrder(t *testing.T) {
	t.Parallel()

	runOrder := func(t *testing.T, xFirst bool) Subscription {
		t.Helper()
		mgr := openAccountStateTestManager(t)
		now := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
		mgr.SetNowFunc(func() time.Time { return now })
		mgr.SetSleepFunc(func(context.Context, time.Duration) error { return nil })

		step1Done := make(chan struct{})
		step2Done := make(chan struct{})

		biliFetcher := &syntheticSiteFetcher{
			siteID: site.Bilibili,
			handler: func(ctx context.Context, _, _ string) (site.CreatorPostsPage, error) {
				select {
				case <-step2Done:
				case <-ctx.Done():
					return site.CreatorPostsPage{}, ctx.Err()
				}
				return site.CreatorPostsPage{}, nil
			},
		}
		wbFetcher := &syntheticSiteFetcher{
			siteID: site.Weibo,
			handler: func(ctx context.Context, _, _ string) (site.CreatorPostsPage, error) {
				if xFirst {
					select {
					case <-step1Done:
					case <-ctx.Done():
						return site.CreatorPostsPage{}, ctx.Err()
					}
					defer close(step2Done)
				} else {
					defer close(step1Done)
				}
				return site.CreatorPostsPage{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "微博不可用"}
			},
		}
		xFetcher := &syntheticSiteFetcher{
			siteID: site.X,
			handler: func(ctx context.Context, _, _ string) (site.CreatorPostsPage, error) {
				if !xFirst {
					select {
					case <-step1Done:
					case <-ctx.Done():
						return site.CreatorPostsPage{}, ctx.Err()
					}
					defer close(step2Done)
				} else {
					defer close(step1Done)
				}
				return site.CreatorPostsPage{}, &site.Error{Site: site.X, Kind: site.ErrKindNetwork, Message: "X 网络超时"}
			},
		}
		mgr.RegisterFetcher(biliFetcher)
		mgr.RegisterFetcher(wbFetcher)
		mgr.RegisterFetcher(xFetcher)
		mgr.SetSiteAuthCheck(func(site.ID) bool { return true })

		sub, err := mgr.Create("双失败作者", "", []AccountRef{
			{Site: "bilibili", UID: "1002", Name: "B站号"},
			{Site: "weibo", UID: "5900010002", Name: "微博号"},
			{Site: "x", UID: "1800000000000001002", Name: "X号"},
		}, SubRules{ScheduledCheck: true})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := mgr.CheckNow(ctx, 0); err != nil {
			t.Fatalf("CheckNow: %v", err)
		}
		return findSubscriptionByID(t, mgr, sub.ID)
	}

	gotWeiboFirst := runOrder(t, false)
	gotXFirst := runOrder(t, true)
	wantErr := "weibo [unavailable]: 微博不可用; x [network]: X 网络超时"

	if gotWeiboFirst.ConsecutiveFailures != 2 || gotWeiboFirst.LastError != wantErr {
		t.Fatalf("weibo-first = (failures=%d, err=%q), want (2, %q)", gotWeiboFirst.ConsecutiveFailures, gotWeiboFirst.LastError, wantErr)
	}
	if gotXFirst.ConsecutiveFailures != gotWeiboFirst.ConsecutiveFailures || gotXFirst.LastError != gotWeiboFirst.LastError {
		t.Fatalf("canonical order mismatch: x-first=(%d, %q) vs weibo-first=(%d, %q)",
			gotXFirst.ConsecutiveFailures, gotXFirst.LastError,
			gotWeiboFirst.ConsecutiveFailures, gotWeiboFirst.LastError)
	}
}

func TestMultiAccountCrossoverRecoveryAndFailureOrderIndependent(t *testing.T) {
	t.Parallel()

	runCrossover := func(t *testing.T, recoverFirst bool) Subscription {
		t.Helper()
		mgr := openAccountStateTestManager(t)
		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		mgr.SetNowFunc(func() time.Time { return now })
		mgr.SetSleepFunc(func(context.Context, time.Duration) error { return nil })

		round := 1
		gate := make(chan struct{})

		biliFetcher := &syntheticSiteFetcher{
			siteID: site.Bilibili,
			handler: func(ctx context.Context, _, _ string) (site.CreatorPostsPage, error) {
				if round == 1 {
					return site.CreatorPostsPage{}, nil
				}
				if recoverFirst {
					select {
					case <-gate:
					case <-ctx.Done():
						return site.CreatorPostsPage{}, ctx.Err()
					}
				} else {
					defer close(gate)
				}
				return site.CreatorPostsPage{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "B站网络超时"}
			},
		}
		wbFetcher := &syntheticSiteFetcher{
			siteID: site.Weibo,
			handler: func(ctx context.Context, _, _ string) (site.CreatorPostsPage, error) {
				if round == 1 {
					return site.CreatorPostsPage{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "微博暂不可用"}
				}
				if !recoverFirst {
					select {
					case <-gate:
					case <-ctx.Done():
						return site.CreatorPostsPage{}, ctx.Err()
					}
				} else {
					defer close(gate)
				}
				return site.CreatorPostsPage{}, nil
			},
		}

		mgr.RegisterFetcher(biliFetcher)
		mgr.RegisterFetcher(wbFetcher)
		mgr.SetSiteAuthCheck(func(site.ID) bool { return true })

		sub, err := mgr.Create("交叉恢复作者", "", []AccountRef{
			{Site: "bilibili", UID: "1004", Name: "B站号"},
			{Site: "weibo", UID: "5900010004", Name: "微博号"},
		}, SubRules{ScheduledCheck: true})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Round 1: Bilibili ok, Weibo fails.
		if _, err := mgr.CheckNow(ctx, 0); err != nil {
			t.Fatalf("Round 1: %v", err)
		}
		// Round 2: Weibo recovers, Bilibili fails.
		round = 2
		now = now.Add(10 * time.Minute)
		if _, err := mgr.CheckNow(ctx, 0); err != nil {
			t.Fatalf("Round 2: %v", err)
		}
		return findSubscriptionByID(t, mgr, sub.ID)
	}

	gotRecoverFirst := runCrossover(t, true)
	gotFailFirst := runCrossover(t, false)
	wantErr := "bilibili [network]: B站网络超时"

	if gotRecoverFirst.ConsecutiveFailures != 2 || gotRecoverFirst.LastError != wantErr {
		t.Fatalf("recover-first = (failures=%d, err=%q), want (2, %q)",
			gotRecoverFirst.ConsecutiveFailures, gotRecoverFirst.LastError, wantErr)
	}
	if gotFailFirst.ConsecutiveFailures != gotRecoverFirst.ConsecutiveFailures || gotFailFirst.LastError != gotRecoverFirst.LastError {
		t.Fatalf("crossover divergence: fail-first=(%d, %q) vs recover-first=(%d, %q)",
			gotFailFirst.ConsecutiveFailures, gotFailFirst.LastError,
			gotRecoverFirst.ConsecutiveFailures, gotRecoverFirst.LastError)
	}
}

func TestMultiAccountSingleAccountCheckPreservesSiblingFailureAndSelfHeals(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("open library.db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	updatesDB, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "updates.db"))
	if err != nil {
		t.Fatalf("open updates.db: %v", err)
	}
	t.Cleanup(func() { _ = updatesDB.Close() })

	subsPath := filepath.Join(tmp, "subscriptions.json")
	cfg := settings.Default(tmp).Subscription
	mgr, err := NewManagerWithUpdatesDB(db, updatesDB, subsPath, nil, nil, nil, cfg, nil)
	if err != nil {
		t.Fatalf("NewManagerWithUpdatesDB: %v", err)
	}
	now := time.Date(2026, 12, 16, 13, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })
	mgr.SetSleepFunc(func(context.Context, time.Duration) error { return nil })

	biliFetcher := &syntheticSiteFetcher{
		siteID: site.Bilibili,
		handler: func(context.Context, string, string) (site.CreatorPostsPage, error) {
			return site.CreatorPostsPage{}, nil
		},
	}
	wbErr := error(&site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "该微博账号已注销"})
	wbFetcher := &syntheticSiteFetcher{
		siteID: site.Weibo,
		handler: func(context.Context, string, string) (site.CreatorPostsPage, error) {
			if wbErr != nil {
				return site.CreatorPostsPage{}, wbErr
			}
			return site.CreatorPostsPage{}, nil
		},
	}
	xErr := error(&site.Error{Site: site.X, Kind: site.ErrKindForbidden, Message: "该 X 账号受保护"})
	xFetcher := &syntheticSiteFetcher{
		siteID: site.X,
		handler: func(context.Context, string, string) (site.CreatorPostsPage, error) {
			if xErr != nil {
				return site.CreatorPostsPage{}, xErr
			}
			return site.CreatorPostsPage{}, nil
		},
	}
	mgr.RegisterFetcher(biliFetcher)
	mgr.RegisterFetcher(wbFetcher)
	mgr.RegisterFetcher(xFetcher)
	mgr.SetSiteAuthCheck(func(site.ID) bool { return true })

	sub, err := mgr.Create("部分检查自愈作者", "", []AccountRef{
		{Site: "bilibili", UID: "1003", Name: "B站号"},
		{Site: "weibo", UID: "5900010003", Name: "微博号"},
		{Site: "x", UID: "1800000000000001003", Name: "X号"},
	}, SubRules{ScheduledCheck: true})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Simulate pre-fix clobbered state: updates.db records weibo unavailable while subscription has 0/"".
	mgr.mu.Lock()
	if err := mgr.saveAccountStateLocked(AccountState{
		Site:          "weibo",
		UID:           "5900010003",
		LastCheckedAt: now.Add(-time.Hour).Format(time.RFC3339),
		LastKind:      site.ErrKindUnavailable,
	}); err != nil {
		mgr.mu.Unlock()
		t.Fatalf("seed weibo account_state: %v", err)
	}
	mgr.mu.Unlock()

	ctx := context.Background()
	// Checking only healthy Bilibili must NOT keep error hidden; it self-heals from account_state.
	if _, err := mgr.CheckAccount(ctx, sub.ID, "bilibili", "1003"); err != nil {
		t.Fatalf("CheckAccount bilibili: %v", err)
	}
	got := findSubscriptionByID(t, mgr, sub.ID)
	if got.ConsecutiveFailures != 1 || got.LastError != "weibo [unavailable]" {
		t.Fatalf("self-heal after healthy single-account check = (%d, %q), want (1, %q)",
			got.ConsecutiveFailures, got.LastError, "weibo [unavailable]")
	}

	// Full round records detailed Weibo + X errors.
	now = now.Add(10 * time.Minute)
	if _, err := mgr.CheckNow(ctx, 0); err != nil {
		t.Fatalf("CheckNow full: %v", err)
	}
	got = findSubscriptionByID(t, mgr, sub.ID)
	wantBoth := "weibo [unavailable]: 该微博账号已注销; x [forbidden]: 该 X 账号受保护"
	if got.ConsecutiveFailures != 3 || got.LastError != wantBoth {
		t.Fatalf("after full round = (%d, %q), want (3, %q)", got.ConsecutiveFailures, got.LastError, wantBoth)
	}

	// Simulate restart: reload Manager from disk, check ONLY healthy Bilibili -> preserves detailed Weibo + X errors.
	restarted, err := NewManagerWithUpdatesDB(db, updatesDB, subsPath, nil, nil, nil, cfg, nil)
	if err != nil {
		t.Fatalf("restarted manager: %v", err)
	}
	restarted.SetNowFunc(func() time.Time { return now.Add(20 * time.Minute) })
	restarted.SetSleepFunc(func(context.Context, time.Duration) error { return nil })
	restarted.RegisterFetcher(biliFetcher)
	restarted.RegisterFetcher(wbFetcher)
	restarted.RegisterFetcher(xFetcher)
	restarted.SetSiteAuthCheck(func(site.ID) bool { return true })

	if _, err := restarted.CheckAccount(ctx, sub.ID, "bilibili", "1003"); err != nil {
		t.Fatalf("restarted CheckAccount bilibili: %v", err)
	}
	got = findSubscriptionByID(t, restarted, sub.ID)
	if got.ConsecutiveFailures != 3 || got.LastError != wantBoth {
		t.Fatalf("after restart + healthy bilibili check = (%d, %q), want (3, %q)", got.ConsecutiveFailures, got.LastError, wantBoth)
	}

	// Partial recovery: Weibo recovers in single-account check -> LastError narrows to X only.
	wbErr = nil
	if _, err := restarted.CheckAccount(ctx, sub.ID, "weibo", "5900010003"); err != nil {
		t.Fatalf("CheckAccount weibo recovery: %v", err)
	}
	got = findSubscriptionByID(t, restarted, sub.ID)
	wantXOnly := "x [forbidden]: 该 X 账号受保护"
	if got.ConsecutiveFailures != 3 || got.LastError != wantXOnly {
		t.Fatalf("after weibo recovery = (%d, %q), want (3, %q)", got.ConsecutiveFailures, got.LastError, wantXOnly)
	}

	// Final recovery: X recovers -> creator error clears completely.
	xErr = nil
	if _, err := restarted.CheckAccount(ctx, sub.ID, "x", "1800000000000001003"); err != nil {
		t.Fatalf("CheckAccount x recovery: %v", err)
	}
	got = findSubscriptionByID(t, restarted, sub.ID)
	if got.ConsecutiveFailures != 0 || got.LastError != "" {
		t.Fatalf("after all accounts recovered = (%d, %q), want (0, \"\")", got.ConsecutiveFailures, got.LastError)
	}
}

func TestMultiAccountSameSiteHealthySiblingDoesNotClearFailure(t *testing.T) {
	t.Parallel()
	mgr := openAccountStateTestManager(t)
	now := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })
	mgr.SetSleepFunc(func(context.Context, time.Duration) error { return nil })

	xFetcher := &syntheticSiteFetcher{
		siteID: site.X,
		handler: func(_ context.Context, uid, _ string) (site.CreatorPostsPage, error) {
			if uid == "1800000000000002001" {
				return site.CreatorPostsPage{}, &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: "该 X 账号当前不可用"}
			}
			return site.CreatorPostsPage{}, nil
		},
	}
	mgr.RegisterFetcher(xFetcher)
	mgr.SetSiteAuthCheck(func(site.ID) bool { return true })

	sub, err := mgr.Create("同站双号作者", "", []AccountRef{
		{Site: "x", UID: "1800000000000002001", Name: "坏号"},
		{Site: "x", UID: "1800000000000002002", Name: "好号"},
	}, SubRules{ScheduledCheck: true})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	if _, err := mgr.CheckNow(context.Background(), 0); err != nil {
		t.Fatalf("CheckNow: %v", err)
	}
	got := findSubscriptionByID(t, mgr, sub.ID)
	wantErr := "x [unavailable]: 该 X 账号当前不可用"
	if got.ConsecutiveFailures != 1 || got.LastError != wantErr {
		t.Fatalf("same-site dual account = (failures=%d, err=%q), want (1, %q)",
			got.ConsecutiveFailures, got.LastError, wantErr)
	}
}
