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

func openAccountStateTestManager(t *testing.T) *Manager {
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

	cfg := settings.Default(tmp).Subscription
	cfg.Enabled = true
	cfg.Mode = "interval"
	cfg.IntervalMinutes = 60
	mgr, err := NewManagerWithUpdatesDB(db, updatesDB, filepath.Join(tmp, "subscriptions.json"), nil, nil, nil, cfg, nil)
	if err != nil {
		t.Fatalf("NewManagerWithUpdatesDB: %v", err)
	}
	return mgr
}

func TestCheckErrClearsStaleAccountNoteAndHealsStaleUnlinkedAt(t *testing.T) {
	t.Parallel()
	mgr := openAccountStateTestManager(t)

	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })

	wbUID := "5900010001"
	var wbErr error
	wbFetcher := &syntheticSiteFetcher{
		siteID: site.Weibo,
		handler: func(_ context.Context, _, _ string) (site.CreatorPostsPage, error) {
			if wbErr != nil {
				return site.CreatorPostsPage{}, wbErr
			}
			return site.CreatorPostsPage{}, nil
		},
	}
	wbAuth := false
	mgr.RegisterFetcher(wbFetcher)
	mgr.SetSiteAuthCheck(func(siteID site.ID) bool {
		if siteID == site.Weibo {
			return wbAuth
		}
		return true
	})

	if _, err := mgr.Create("合成微博订阅", "", []AccountRef{
		{Site: "weibo", UID: wbUID, Name: "合成微博作者"},
	}, SubRules{ScheduledCheck: true}); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Simulate pre-existing stale unlinked_at on an active subscribed account (from pre-fix Create).
	mgr.mu.Lock()
	if err := mgr.saveAccountStateLocked(AccountState{
		Site:       "weibo",
		UID:        wbUID,
		BaselineAt: "2026-12-01T00:00:00Z",
		NewestID:   "5100000000000001",
		UnlinkedAt: "2026-12-03T00:00:00Z",
	}); err != nil {
		mgr.mu.Unlock()
		t.Fatalf("seed account_state: %v", err)
	}
	mgr.mu.Unlock()

	ctx := context.Background()

	// Round 1: Weibo is unauthenticated -> skipped_unauth sets Note = "未登录微博，已跳过" and heals stale UnlinkedAt.
	if _, err := mgr.CheckNow(ctx, 0); err != nil {
		t.Fatalf("Round 1 CheckNow (unauth): %v", err)
	}
	st1, ok, err := mgr.GetAccountState("weibo", wbUID)
	if err != nil || !ok {
		t.Fatalf("GetAccountState round 1: ok=%v err=%v", ok, err)
	}
	if st1.LastKind != "skipped_unauth" || st1.Note != "未登录微博，已跳过" {
		t.Fatalf("Round 1 state = %+v, want LastKind=skipped_unauth Note=未登录微博，已跳过", st1)
	}
	if st1.UnlinkedAt != "" {
		t.Fatalf("Round 1 should clear stale UnlinkedAt for active account, got %q", st1.UnlinkedAt)
	}

	// Round 2: Weibo logs in, but check fails with ErrKindUnavailable -> stale skip note MUST be cleared.
	now = now.Add(15 * time.Minute)
	wbAuth = true
	wbErr = &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "合成账号内容不可见"}
	// Seed a stale unlinked_at again to also verify checkErr path self-heals it.
	mgr.mu.Lock()
	st1.UnlinkedAt = "2026-12-04T00:00:00Z"
	if err := mgr.saveAccountStateLocked(st1); err != nil {
		mgr.mu.Unlock()
		t.Fatalf("re-seed stale unlinked_at: %v", err)
	}
	mgr.mu.Unlock()

	if _, err := mgr.CheckNow(ctx, 0); err != nil {
		t.Fatalf("Round 2 CheckNow (unavailable): %v", err)
	}
	st2, ok, err := mgr.GetAccountState("weibo", wbUID)
	if err != nil || !ok {
		t.Fatalf("GetAccountState round 2: ok=%v err=%v", ok, err)
	}
	if st2.LastKind != site.ErrKindUnavailable {
		t.Fatalf("Round 2 LastKind = %q, want %q", st2.LastKind, site.ErrKindUnavailable)
	}
	if st2.Note != "" {
		t.Fatalf("Round 2 Note = %q, want empty (must not retain stale unauth skip note)", st2.Note)
	}
	if st2.UnlinkedAt != "" {
		t.Fatalf("Round 2 UnlinkedAt = %q, want empty", st2.UnlinkedAt)
	}

	// Verify CheckPlan surfaces the cleared note as well.
	plans := mgr.CheckPlan()
	foundPlan := false
	for _, p := range plans {
		if p.Site == "weibo" && p.UID == wbUID {
			foundPlan = true
			if p.LastKind != site.ErrKindUnavailable || p.Note != "" {
				t.Fatalf("CheckPlan entry = %+v, want LastKind=unavailable Note=''", p)
			}
		}
	}
	if !foundPlan {
		t.Fatal("CheckPlan missing weibo account entry")
	}

	// Round 3: Also verify stale gap/incomplete note is cleared on a subsequent network error.
	mgr.mu.Lock()
	st2.LastKind = "ok"
	st2.Note = "可能还有更早的更新没有拿到"
	if err := mgr.saveAccountStateLocked(st2); err != nil {
		mgr.mu.Unlock()
		t.Fatalf("seed gap note: %v", err)
	}
	mgr.mu.Unlock()

	now = now.Add(15 * time.Minute)
	wbErr = &site.Error{Site: site.Weibo, Kind: site.ErrKindNetwork, Message: "合成网络超时"}
	if _, err := mgr.CheckNow(ctx, 0); err != nil {
		t.Fatalf("Round 3 CheckNow (network): %v", err)
	}
	st3, ok, err := mgr.GetAccountState("weibo", wbUID)
	if err != nil || !ok {
		t.Fatalf("GetAccountState round 3: ok=%v err=%v", ok, err)
	}
	if st3.LastKind != site.ErrKindNetwork || st3.Note != "" {
		t.Fatalf("Round 3 state = %+v, want LastKind=network Note=''", st3)
	}
}

func TestResubscribeClearsAccountStateUnlinkedAt(t *testing.T) {
	t.Parallel()

	t.Run("CreateAfterDelete", func(t *testing.T) {
		t.Parallel()
		mgr := openAccountStateTestManager(t)
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		mgr.SetNowFunc(func() time.Time { return now })

		sub, err := mgr.Create("初始订阅", "", []AccountRef{
			{Site: "bilibili", UID: "100201", Name: "合成B站作者"},
			{Site: "weibo", UID: "5900020001", Name: "合成微博作者"},
		}, SubRules{ScheduledCheck: true})
		if err != nil {
			t.Fatalf("initial Create: %v", err)
		}
		mgr.mu.Lock()
		_ = mgr.saveAccountStateLocked(AccountState{Site: "bilibili", UID: "100201", BaselineAt: now.Format(time.RFC3339), NewestID: "dyn_b1", LastKind: "ok"})
		_ = mgr.saveAccountStateLocked(AccountState{Site: "weibo", UID: "5900020001", BaselineAt: now.Format(time.RFC3339), NewestID: "wb_1", LastKind: "ok"})
		mgr.mu.Unlock()

		if err := mgr.Delete(sub.ID); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		for _, tc := range []struct{ site, uid string }{{"bilibili", "100201"}, {"weibo", "5900020001"}} {
			st, ok, err := mgr.GetAccountState(tc.site, tc.uid)
			if err != nil || !ok || st.UnlinkedAt == "" {
				t.Fatalf("after Delete %s:%s state = %+v (ok=%v err=%v), want non-empty UnlinkedAt", tc.site, tc.uid, st, ok, err)
			}
		}

		// Re-subscribe via Create: unlinked_at MUST be cleared while preserving baseline/newest_id.
		now = now.Add(time.Hour)
		if _, err := mgr.Create("重新订阅", "", []AccountRef{
			{Site: "bilibili", UID: "100201", Name: "合成B站作者"},
			{Site: "weibo", UID: "5900020001", Name: "合成微博作者"},
		}, SubRules{ScheduledCheck: true}); err != nil {
			t.Fatalf("re-Create: %v", err)
		}
		stBili, ok, err := mgr.GetAccountState("bilibili", "100201")
		if err != nil || !ok || stBili.UnlinkedAt != "" || stBili.NewestID != "dyn_b1" {
			t.Fatalf("after re-Create bilibili state = %+v (ok=%v err=%v), want UnlinkedAt='' NewestID=dyn_b1", stBili, ok, err)
		}
		stWB, ok, err := mgr.GetAccountState("weibo", "5900020001")
		if err != nil || !ok || stWB.UnlinkedAt != "" || stWB.NewestID != "wb_1" {
			t.Fatalf("after re-Create weibo state = %+v (ok=%v err=%v), want UnlinkedAt='' NewestID=wb_1", stWB, ok, err)
		}
	})

	t.Run("CreateAfterUnlink", func(t *testing.T) {
		t.Parallel()
		mgr := openAccountStateTestManager(t)
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		mgr.SetNowFunc(func() time.Time { return now })

		sub, err := mgr.Create("双账号订阅", "", []AccountRef{
			{Site: "bilibili", UID: "100301", Name: "主账号"},
			{Site: "bilibili", UID: "100302", Name: "副账号"},
		}, SubRules{ScheduledCheck: true})
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		mgr.mu.Lock()
		_ = mgr.saveAccountStateLocked(AccountState{Site: "bilibili", UID: "100302", BaselineAt: now.Format(time.RFC3339), NewestID: "dyn_302", LastKind: "ok"})
		mgr.mu.Unlock()

		if _, err := mgr.Unlink(sub.ID, "bilibili", "100302"); err != nil {
			t.Fatalf("Unlink: %v", err)
		}
		stBefore, ok, err := mgr.GetAccountState("bilibili", "100302")
		if err != nil || !ok || stBefore.UnlinkedAt == "" {
			t.Fatalf("after Unlink state = %+v (ok=%v err=%v), want non-empty UnlinkedAt", stBefore, ok, err)
		}

		if _, err := mgr.Create("独立订阅", "", []AccountRef{
			{Site: "bilibili", UID: "100302", Name: "副账号"},
		}, SubRules{ScheduledCheck: true}); err != nil {
			t.Fatalf("Create after Unlink: %v", err)
		}
		stAfter, ok, err := mgr.GetAccountState("bilibili", "100302")
		if err != nil || !ok || stAfter.UnlinkedAt != "" {
			t.Fatalf("after Create state = %+v (ok=%v err=%v), want UnlinkedAt=''", stAfter, ok, err)
		}
	})

	t.Run("UpsertAndImportAccountRefsAfterDelete", func(t *testing.T) {
		t.Parallel()
		mgr := openAccountStateTestManager(t)
		now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
		mgr.SetNowFunc(func() time.Time { return now })

		sub1, err := mgr.Create("待删订阅1", "", []AccountRef{
			{Site: "bilibili", UID: "100401", Name: "作者401"},
		}, SubRules{ScheduledCheck: true})
		if err != nil {
			t.Fatalf("Create sub1: %v", err)
		}
		sub2, err := mgr.Create("待删订阅2", "", []AccountRef{
			{Site: "x", UID: "1800000000000000402", Name: "作者402"},
		}, SubRules{ScheduledCheck: true})
		if err != nil {
			t.Fatalf("Create sub2: %v", err)
		}
		mgr.mu.Lock()
		_ = mgr.saveAccountStateLocked(AccountState{Site: "bilibili", UID: "100401", BaselineAt: now.Format(time.RFC3339), NewestID: "d401"})
		_ = mgr.saveAccountStateLocked(AccountState{Site: "x", UID: "1800000000000000402", BaselineAt: now.Format(time.RFC3339), NewestID: "x402"})
		mgr.mu.Unlock()

		if err := mgr.Delete(sub1.ID); err != nil {
			t.Fatalf("Delete sub1: %v", err)
		}
		if err := mgr.Delete(sub2.ID); err != nil {
			t.Fatalf("Delete sub2: %v", err)
		}

		// Re-subscribe 100401 via legacy Mid Upsert.
		if _, err := mgr.Upsert(Subscription{Site: "bilibili", Mid: 100401, Name: "作者401", Uname: "作者401"}); err != nil {
			t.Fatalf("Upsert: %v", err)
		}
		st401, ok, err := mgr.GetAccountState("bilibili", "100401")
		if err != nil || !ok || st401.UnlinkedAt != "" {
			t.Fatalf("after Upsert 100401 state = %+v (ok=%v err=%v), want UnlinkedAt=''", st401, ok, err)
		}

		// Re-subscribe X account via ImportAccountRefs.
		res, err := mgr.ImportAccountRefs([]AccountRef{
			{Site: "x", UID: "1800000000000000402", Name: "作者402"},
		}, SubRules{ScheduledCheck: true})
		if err != nil || res.Created != 1 {
			t.Fatalf("ImportAccountRefs = (%+v, %v), want created=1", res, err)
		}
		st402, ok, err := mgr.GetAccountState("x", "1800000000000000402")
		if err != nil || !ok || st402.UnlinkedAt != "" {
			t.Fatalf("after ImportAccountRefs x state = %+v (ok=%v err=%v), want UnlinkedAt=''", st402, ok, err)
		}
	})
}
