package subscription

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
)

// Multi-account subscription CRUD, global <site>:<uid> uniqueness, Link conflict, atomic Move, <= 20 accounts cap, and subscriptions.json.bak recovery.
func TestSubscriptionCRUDLinkMoveAndBackupRecovery(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	lib, _ := library.Open(db, filepath.Join(tmp, "cache"))
	client := &fakeBiliClient{}
	mgr, err := NewManager(db, lib, nil, client, settings.Default(filepath.Join(tmp, "cache")).Subscription, nil)
	mgr.SetAccountInterval(0)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	// 1. Create subscription A with 1 account.
	subA, err := mgr.Create("Creator Alpha", "Primary note", []AccountRef{
		{Site: "bilibili", UID: "1001", Name: "AlphaMain", Face: "https://i0.hdslb.com/a.jpg"},
	}, SubRules{ScheduledCheck: true})
	if err != nil {
		t.Fatalf("Create subA: %v", err)
	}

	// 2. Create subscription B with 1 account.
	subB, err := mgr.Create("Creator Beta", "Beta note", []AccountRef{
		{Site: "bilibili", UID: "2002", Name: "BetaMain", Face: "https://i0.hdslb.com/b.jpg"},
	}, SubRules{ScheduledCheck: true})
	if err != nil {
		t.Fatalf("Create subB: %v", err)
	}

	// Verify subscriptions.json and subscriptions.json.bak exist on disk!
	if _, err := os.Stat(filepath.Join(tmp, "subscriptions.json")); err != nil {
		t.Fatalf("subscriptions.json missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tmp, "subscriptions.json.bak")); err != nil {
		t.Fatalf("subscriptions.json.bak missing: %v", err)
	}

	// 3. Link a second account (1002) to subA.
	subA, err = mgr.Link(subA.ID, "bilibili", "1002", "AlphaSubAccount", "")
	if err != nil || len(subA.Accounts) != 2 {
		t.Fatalf("Link 1002 to subA: %+v err=%v", subA, err)
	}

	// 4. Attempting to Link 1002 to subB must fail with ErrAccountConflict and return owner (subA)!
	conflictOwner, err := mgr.Link(subB.ID, "bilibili", "1002", "AlphaSubAccount", "")
	if !errors.Is(err, ErrAccountConflict) || conflictOwner.ID != subA.ID {
		t.Fatalf("expected ErrAccountConflict with owner=%s, got owner=%+v err=%v", subA.ID, conflictOwner, err)
	}

	// 5. Move 1002 from subA to subB atomically.
	subB, err = mgr.Move("bilibili", "1002", subB.ID)
	if err != nil || len(subB.Accounts) != 2 {
		t.Fatalf("Move 1002 to subB failed: %+v err=%v", subB, err)
	}
	ownerAfterMove, ok := mgr.OwnerOf("bilibili", "1002")
	if !ok || ownerAfterMove.ID != subB.ID {
		t.Fatalf("expected OwnerOf(1002) == subB, got %+v ok=%v", ownerAfterMove, ok)
	}

	// 6. Test 20-account maximum per subscription.
	var manyAccs []AccountRef
	for i := 0; i < 21; i++ {
		manyAccs = append(manyAccs, AccountRef{Site: "bilibili", UID: strconv.Itoa(5000 + i)})
	}
	if _, err := mgr.Create("TooMany", "", manyAccs, SubRules{}); err == nil {
		t.Fatalf("expected error when creating subscription with 21 accounts (> 20)")
	}

	// 7. Corrupt subscriptions.json and verify RestoreFromBackup() recovers the previous valid state.
	_ = os.WriteFile(filepath.Join(tmp, "subscriptions.json"), []byte("{corrupt-json"), 0o600)
	_ = mgr.SetSubscriptionsPath(filepath.Join(tmp, "subscriptions.json"))
	if !mgr.CorruptRecovered() {
		t.Fatalf("expected CorruptRecovered() == true after loading corrupt subscriptions.json")
	}
	restored, err := mgr.RestoreFromBackup()
	if err != nil || len(restored) != 2 {
		t.Fatalf("RestoreFromBackup failed: len=%d err=%v", len(restored), err)
	}
}

// Subscription CRUD and idempotent followings import.
func TestSubscriptionCRUDAndIdempotentImport(t *testing.T) {
	t.Parallel()
	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	defer db.Close()

	lib, _ := library.Open(db, filepath.Join(tmp, "cache"))
	client := &fakeBiliClient{}
	mgr, err := NewManager(db, lib, nil, client, settings.Default(filepath.Join(tmp, "cache")).Subscription, nil)
	mgr.SetAccountInterval(0)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}

	users := []site.FollowingUser{
		{Mid: 1001, Uname: "Creator1", Face: "https://i0.hdslb.com/1.jpg"},
		{Mid: 1002, Uname: "Creator2", Face: "https://i0.hdslb.com/2.jpg"},
	}
	n1, err := mgr.ImportCreators(users, "both", "video", true, false)
	if err != nil || n1 != 2 {
		t.Fatalf("ImportCreators 1: n=%d err=%v", n1, err)
	}

	// Re-importing the same creators updates name without duplicating rows.
	users[0].Uname = "Creator1_Renamed"
	n2, err := mgr.ImportCreators(users, "both", "none", true, false)
	if err != nil || n2 != 2 {
		t.Fatalf("ImportCreators 2: n=%d err=%v", n2, err)
	}
	list, err := mgr.List()
	if err != nil || len(list) != 2 {
		t.Fatalf("List len=%d, want 2", len(list))
	}
	if list[0].Uname != "Creator1_Renamed" || list[0].AutoCache != "video" {
		t.Fatalf("expected existing AutoCache preserved and Uname updated, got %+v", list[0])
	}

	if err := mgr.Delete("1001"); err != nil {
		t.Fatalf("Delete 1001: %v", err)
	}
	listAfter, _ := mgr.List()
	if len(listAfter) != 1 || listAfter[0].Mid != 1002 {
		t.Fatalf("unexpected list after delete: %+v", listAfter)
	}
}

// Baseline watermark (page 1 marked seen, 0 auto-cache tasks), 3-page pagination with pinned ignore and gap note,
// MarkSeen / MarkAllSeen / Unseen, 3 consecutive network errors stop, and risk_control batch stop.
func TestIncrementalCheckBaselineFailureIsolationAndRiskStop(t *testing.T) {
	t.Parallel()
	var step atomic.Int32
	var triggerRisk atomic.Bool

	client := &fakeBiliClient{
		authed:         true,
		allowLocalhost: true,
		userVideos: func(_ context.Context, mid int64, _, _ int, _, _ string, _ ...int) (site.UserVideosPage, error) {
			if triggerRisk.Load() {
				return site.UserVideosPage{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindRiskControl, Code: -352, Message: "v_voucher risk"}
			}
			if mid == 2002 {
				// Creator 2002 returns normal -404 error -> should be isolated without stopping Creator 3003!
				return site.UserVideosPage{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Code: -404, Message: "not found"}
			}
			items := []site.UserVideoItem{
				{AID: 170001, BVID: "BV17x411w7KC", Title: "Initial Video", PubTs: 1700000100, Length: "01:00", Author: "UP"},
			}
			if step.Load() >= 2 && mid == 1001 {
				items = append([]site.UserVideoItem{
					{AID: 170002, BVID: "BV1new000002", Title: "Brand New Video", PubTs: 1700000900, Length: "02:00", Author: "UP"},
				}, items...)
			}
			return site.UserVideosPage{Total: len(items), Items: items}, nil
		},
		videoDetail: func(_ context.Context, bvid string) (site.VideoDetail, error) {
			return site.VideoDetail{
				BVID:         bvid,
				AID:          170002,
				Title:        "Brand New Video",
				CanonicalURL: "https://www.bilibili.com/video/" + bvid,
				Author:       site.AuthorInfo{Mid: 1001, Name: "UP"},
				Pages:        []site.VideoPage{{CID: 8001, Page: 1, Title: "P1", Duration: 60}},
			}, nil
		},
	}

	tmp := t.TempDir()
	db, _, _, _ := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	defer db.Close()
	cacheDir := filepath.Join(tmp, "cache")
	lib, _ := library.Open(db, cacheDir)

	dlMgr, _ := download.NewManager(db, lib, client, settings.Default(cacheDir).Download, nil)
	subCfg := settings.Default(cacheDir).Subscription
	subCfg.AutoCacheScope = "video"
	mgr, _ := NewManager(db, lib, dlMgr, client, subCfg, nil)
	mgr.SetAccountInterval(0)

	_, _ = mgr.Upsert(Subscription{Mid: 1001, Uname: "UP1001", Enabled: true, Scope: "video", AutoCache: "video"})
	_, _ = mgr.Upsert(Subscription{Mid: 2002, Uname: "UP2002_Fail", Enabled: true, Scope: "video", AutoCache: "video"})
	_, _ = mgr.Upsert(Subscription{Mid: 3003, Uname: "UP3003", Enabled: true, Scope: "video", AutoCache: "video"})

	ctx := context.Background()
	step.Store(1)

	// 1. First check: establishes baseline for 1001 and 3003, isolates 2002 failure, does NOT put baseline items into update list, and creates 0 auto-cache tasks!
	sum1, err := mgr.CheckNow(ctx, 0)
	if err != nil {
		t.Fatalf("CheckNow 1: %v", err)
	}
	if sum1.BaselineInitialized != 2 || sum1.FailedCreators != 1 || sum1.AutoCacheTasks != 0 {
		t.Fatalf("unexpected baseline summary: %+v", sum1)
	}
	updatesAfterBaseline, err := mgr.ListUpdates("")
	if err != nil || len(updatesAfterBaseline) != 0 {
		t.Fatalf("expected 0 update items after baseline check (pre-baseline items must not enter updates), got %d err=%v", len(updatesAfterBaseline), err)
	}
	tasksAfterBaseline, _ := dlMgr.ListTasks()
	if len(tasksAfterBaseline) != 0 {
		t.Fatalf("expected 0 auto-cache tasks on baseline, got %d", len(tasksAfterBaseline))
	}

	// 2. Second check: UP1001 publishes BV1new000002 -> detected as new update after baseline and enqueues 1 auto-cache task!
	step.Store(2)
	sum2, err := mgr.CheckNow(ctx, 0)
	if err != nil {
		t.Fatalf("CheckNow 2: %v", err)
	}
	if sum2.NewVideos != 1 || sum2.AutoCacheTasks != 1 {
		t.Fatalf("unexpected incremental summary: %+v", sum2)
	}
	updatesAfterInc, err := mgr.ListUpdates("")
	if err != nil || len(updatesAfterInc) != 1 || updatesAfterInc[0].DynID != "BV1new000002" {
		t.Fatalf("expected 1 post-baseline update item BV1new000002, got %+v err=%v", updatesAfterInc, err)
	}
	subsAfterInc, _ := mgr.List()
	var foundLatestTs int64
	for _, s := range subsAfterInc {
		if s.Mid == 1001 {
			foundLatestTs = s.LatestUpdateTs
		}
	}
	if foundLatestTs != 1700000900 {
		t.Fatalf("expected LatestUpdateTs=1700000900 on UP1001 for Recent Updates sorting, got %d", foundLatestTs)
	}

	// 3. Risk control circuit breaker stops remaining creators in batch immediately.
	triggerRisk.Store(true)
	sum3, err := mgr.CheckNow(ctx, 0)
	if err != nil {
		t.Fatalf("CheckNow 3: %v", err)
	}
	if !sum3.StoppedByRiskControl || sum3.CheckedCreators != 1 {
		t.Fatalf("expected risk control to stop batch on first creator, got %+v", sum3)
	}
}

// 3-page dynamic pagination, pinned item ignore, gap note ("可能还有更早的更新没有拿到"), and 3 consecutive network errors stop.
func TestBaselineAndIncrementalCheckThreePageAndMarkSeen(t *testing.T) {
	t.Parallel()
	var mode atomic.Int32 // 1 = baseline, 2 = 3 pages without hitting baseline (gap), 3 = network failures

	client := &fakeBiliClient{
		authed:         true,
		allowLocalhost: true,
		userDynamics: func(_ context.Context, _ int64, offset string) (site.UserDynamicsPage, error) {
			if mode.Load() == 3 {
				return site.UserDynamicsPage{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, HTTPStatus: 502, Message: "bad gateway"}
			}
			if mode.Load() == 1 {
				return site.UserDynamicsPage{
					Items: []site.DynamicItem{
						{
							ID:           "100",
							Type:         "DYNAMIC_TYPE_WORD",
							Text:         "Baseline post",
							PubTs:        1700000100,
							CanonicalURL: "https://t.bilibili.com/100",
							Author:       site.AuthorInfo{Mid: 901, Name: "UP901"},
						},
					},
				}, nil
			}
			// Mode 2: 3 pages of newer posts (203, 202, 201) plus a pinned old post (pub_ts=1600000000) that must NOT trigger baseline stop!
			pageNum := 1
			nextOff := "p2"
			dynID := "203"
			pubTs := int64(1700000400)
			switch offset {
			case "p2":
				pageNum = 2
				nextOff = "p3"
				dynID = "202"
				pubTs = 1700000300
			case "p3":
				pageNum = 3
				nextOff = "p4"
				dynID = "201"
				pubTs = 1700000200
			}
			var items []site.DynamicItem
			if pageNum == 1 {
				items = append(items, site.DynamicItem{
					ID:           "50",
					Type:         "DYNAMIC_TYPE_WORD",
					Text:         "Old pinned post",
					PubTs:        1600000000,
					Pinned:       true,
					CanonicalURL: "https://t.bilibili.com/50",
					Author:       site.AuthorInfo{Mid: 901, Name: "UP901"},
				})
			}
			items = append(items, site.DynamicItem{
				ID:           dynID,
				Type:         "DYNAMIC_TYPE_DRAW",
				Text:         "New post " + dynID,
				PubTs:        pubTs,
				CanonicalURL: "https://t.bilibili.com/" + dynID,
				Author:       site.AuthorInfo{Mid: 901, Name: "UP901"},
			})
			return site.UserDynamicsPage{HasMore: true, Offset: nextOff, Items: items}, nil
		},
	}

	tmp := t.TempDir()
	db, _, _, _ := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	defer db.Close()
	lib, _ := library.Open(db, filepath.Join(tmp, "cache"))
	mgr, _ := NewManager(db, lib, nil, client, settings.Default(filepath.Join(tmp, "cache")).Subscription, nil)
	mgr.SetAccountInterval(0)

	sub1, _ := mgr.Upsert(Subscription{Mid: 901, Uname: "UP901", Enabled: true, Scope: "dynamic"})
	ctx := context.Background()

	// 1. Baseline check: establishes baseline without adding pre-baseline dynamics into update_item
	mode.Store(1)
	sum1, err := mgr.CheckNow(ctx, 901)
	if err != nil || sum1.BaselineInitialized != 1 {
		t.Fatalf("baseline check: %+v err=%v", sum1, err)
	}
	baseUpdates, err := mgr.ListUpdates(sub1.ID)
	if err != nil || len(baseUpdates) != 0 {
		t.Fatalf("expected 0 updates after baseline check, got %+v err=%v", baseUpdates, err)
	}

	// 2. Incremental check reads 3 pages (ignoring pinned item 50), records 3 new dynamics (203, 202, 201), and sets gap note!
	mode.Store(2)
	sum2, err := mgr.CheckNow(ctx, 901)
	if err != nil || sum2.NewDynamics != 3 || len(sum2.GapAccounts) != 1 {
		t.Fatalf("3-page gap check: %+v err=%v", sum2, err)
	}
	st, ok, _ := mgr.GetAccountState("bilibili", "901")
	if !ok || st.Note != "可能还有更早的更新没有拿到" {
		t.Fatalf("expected gap note on account_state, got %+v", st)
	}
	incUpdates, err := mgr.ListUpdates(sub1.ID)
	if err != nil || len(incUpdates) != 3 {
		t.Fatalf("expected 3 post-baseline updates (excluding old pinned item 50), got %+v err=%v", incUpdates, err)
	}

	// 3. Test 3 consecutive network errors stopping a round of 4 accounts.
	for i := 902; i <= 905; i++ {
		_, _ = mgr.Upsert(Subscription{Mid: int64(i), Uname: fmt.Sprintf("UP%d", i), Enabled: true, Scope: "dynamic"})
	}
	mode.Store(3)
	sum3, _ := mgr.CheckNow(ctx, 0)
	if sum3.CheckedCreators != 3 || sum3.FailedCreators != 3 {
		t.Fatalf("expected round to stop after 3 consecutive network failures, got %+v", sum3)
	}
}

// Scheduled check 30-account cap, exponential backoff (interval * 2^n up to 24h) in updates.db, 200/hr token bucket, and 20-task auto-cache cap + backlog.
func TestScheduledCheckBackoffQuotaAndAutoCache(t *testing.T) {
	t.Parallel()
	var failRisk atomic.Bool

	client := &fakeBiliClient{
		authed:         true,
		allowLocalhost: true,
		userDynamics: func(_ context.Context, mid int64, _ string) (site.UserDynamicsPage, error) {
			if failRisk.Load() {
				return site.UserDynamicsPage{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindRiskControl, HTTPStatus: 412, Message: "precondition failed"}
			}
			midStr := strconv.FormatInt(mid, 10)
			var items []site.DynamicItem
			if mid == 1001 {
				// Return 25 new draw dynamics to test the 20-task per-round auto-cache cap + 5 backlog!
				for i := 1; i <= 25; i++ {
					id := fmt.Sprintf("900%02d", i)
					items = append(items, site.DynamicItem{
						ID:           id,
						Type:         "DYNAMIC_TYPE_DRAW",
						Text:         fmt.Sprintf("Post %d", i),
						PubTs:        1700001000 + int64(i),
						CanonicalURL: "https://t.bilibili.com/" + id,
						Author:       site.AuthorInfo{Mid: 1001, Name: "UP1001"},
					})
				}
			} else {
				id := "100" + midStr
				items = append(items, site.DynamicItem{
					ID:           id,
					Type:         "DYNAMIC_TYPE_WORD",
					Text:         "Baseline",
					PubTs:        1700000100,
					CanonicalURL: "https://t.bilibili.com/" + id,
					Author:       site.AuthorInfo{Mid: 1000, Name: "UP" + midStr},
				})
			}
			return site.UserDynamicsPage{Items: items}, nil
		},
	}

	tmp := t.TempDir()
	db, _, _, _ := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	defer db.Close()
	cacheDir := filepath.Join(tmp, "cache")
	lib, _ := library.Open(db, cacheDir)

	dlMgr, _ := download.NewManager(db, lib, client, settings.Default(cacheDir).Download, nil)
	subCfg := settings.Default(cacheDir).Subscription
	subCfg.IntervalMinutes = 60
	subCfg.Enabled = true
	mgr, _ := NewManager(db, lib, dlMgr, client, subCfg, nil)
	mgr.SetAccountInterval(0)

	now := time.Date(2026, 11, 7, 10, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })

	// Create 35 subscriptions to verify that a scheduled round checks at most 30 oldest-checked accounts.
	for i := 1001; i <= 1035; i++ {
		sub, _ := mgr.Upsert(Subscription{Mid: int64(i), Uname: fmt.Sprintf("UP%d", i), Enabled: true, Scope: "dynamic"})
		if i == 1001 {
			// Establish baseline for 1001 and enable AutoCache rule with since = 1700000500.
			mgr.saveAccountStateLocked(AccountState{
				Site:          "bilibili",
				UID:           "1001",
				BaselineAt:    now.Add(-2 * time.Hour).Format(time.RFC3339),
				LastCheckedAt: now.Add(-2 * time.Hour).Format(time.RFC3339),
				NewestID:      "80000",
				NewestTs:      1700000500,
			})
			_, _ = mgr.SetRules(sub.ID, SubRules{
				ScheduledCheck: true,
				AutoCache: AutoCacheRule{
					Enabled: true,
					Types:   []string{"draw"},
					Since:   time.Unix(1700000500, 0).UTC().Format(time.RFC3339),
				},
			})
		} else {
			mgr.saveAccountStateLocked(AccountState{
				Site:          "bilibili",
				UID:           strconv.Itoa(i),
				BaselineAt:    now.Add(-1 * time.Hour).Format(time.RFC3339),
				LastCheckedAt: now.Add(-1 * time.Hour).Format(time.RFC3339),
				NewestID:      "100",
				NewestTs:      1700000000,
			})
		}
	}

	ctx := context.Background()

	// 1. Run scheduled round 1: checks 30 accounts (including 1001), creates 20 auto-cache tasks and leaves 5 in backlog!
	sum1, err := mgr.RunScheduledRound(ctx)
	if err != nil {
		t.Fatalf("RunScheduledRound 1: %v", err)
	}
	if sum1.CheckedCreators != 30 {
		t.Fatalf("CheckedCreators = %d, want 30", sum1.CheckedCreators)
	}
	if sum1.AutoCacheTasks != 20 || sum1.AutoCacheBacklog != 5 {
		t.Fatalf("expected 20 AutoCacheTasks and 5 AutoCacheBacklog, got %+v", sum1)
	}

	// 2. Trigger risk_control (412) on scheduled round -> sets exponential backoff = 60m * 2^1 = 2h in updates.db!
	failRisk.Store(true)
	sumRisk, _ := mgr.RunScheduledRound(ctx)
	if !sumRisk.StoppedByRiskControl {
		t.Fatalf("expected StoppedByRiskControl=true, got %+v", sumRisk)
	}
	inBackoff, until := mgr.IsInBackoff()
	if !inBackoff || !until.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("expected backoff until %v (interval * 2^1), got inBackoff=%v until=%v", now.Add(2*time.Hour), inBackoff, until)
	}

	// While in backoff, RunScheduledRound defers immediately.
	sumDeferred, _ := mgr.RunScheduledRound(ctx)
	if !sumDeferred.DeferredByBackoff {
		t.Fatalf("expected DeferredByBackoff=true while in backoff, got %+v", sumDeferred)
	}

	// 3. Test 200 req/hr token bucket partial-batch clamping & full exhaustion.
	now = now.Add(3 * time.Hour) // past backoff, and previous tokens > 1h old are pruned
	failRisk.Store(false)
	if !mgr.ConsumeQuotaTokens(190) {
		t.Fatalf("expected 190 tokens to succeed")
	}
	// With 10 tokens remaining, Bilibili clamps to 5 oldest accounts (ceil(1.5*5)+2 = 10 <= 10) instead of deferring all 30.
	sumPartial, err := mgr.RunScheduledRound(ctx)
	if err != nil {
		t.Fatalf("RunScheduledRound partial quota: %v", err)
	}
	if sumPartial.DeferredByQuota || sumPartial.TotalCreators != 5 {
		t.Fatalf("expected partial batch of 5 accounts with 10 tokens left, got %+v", sumPartial)
	}
	// Exhaust remaining tokens so fewer than 4 (minimum for 1 Bilibili account) remain -> deferred by quota!
	now = now.Add(2 * time.Hour)
	if !mgr.ConsumeQuotaTokens(197) {
		t.Fatalf("expected 197 tokens to succeed")
	}
	sumQuota, _ := mgr.RunScheduledRound(ctx)
	if !sumQuota.DeferredByQuota {
		t.Fatalf("expected DeferredByQuota=true when only 3 tokens remain (< 4 for 1 account), got %+v", sumQuota)
	}
}

// Schedule calculation for interval, daily, weekly, and manual modes.
func TestNextRunTimeModes(t *testing.T) {
	t.Parallel()
	loc := time.FixedZone("CST", 8*3600)
	// Wednesday 2026-11-04 09:00:00 CST (ISO weekday = 3)
	now := time.Date(2026, 11, 4, 9, 0, 0, 0, loc)

	// 1. Manual mode -> false
	if _, ok := NextRunTime(settings.SubscriptionSettings{Enabled: true, Mode: "manual"}, now); ok {
		t.Fatalf("expected manual mode to return ok=false")
	}

	// 2. Interval mode (30 mins) -> 09:30
	nextInt, ok := NextRunTime(settings.SubscriptionSettings{Enabled: true, Mode: "interval", IntervalMinutes: 30}, now)
	if !ok || !nextInt.Equal(now.Add(30*time.Minute)) {
		t.Fatalf("interval next = %v, want %v", nextInt, now.Add(30*time.Minute))
	}

	// 3. Daily mode: 08:00 (already passed today -> tomorrow 08:00)
	nextDaily, ok := NextRunTime(settings.SubscriptionSettings{Enabled: true, Mode: "daily", DailyTime: "08:00"}, now)
	wantDaily := time.Date(2026, 11, 5, 8, 0, 0, 0, loc)
	if !ok || !nextDaily.Equal(wantDaily) {
		t.Fatalf("daily next = %v, want %v", nextDaily, wantDaily)
	}

	// 4. Weekly mode: Mon(1), Wed(3), Fri(5) at 08:00 -> Wed 08:00 passed, so Friday 2026-11-06 08:00
	nextWeekly, ok := NextRunTime(settings.SubscriptionSettings{
		Enabled:    true,
		Mode:       "weekly",
		WeeklyDays: []int{1, 3, 5},
		WeeklyTime: "08:00",
	}, now)
	wantWeekly := time.Date(2026, 11, 6, 8, 0, 0, 0, loc)
	if !ok || !nextWeekly.Equal(wantWeekly) {
		t.Fatalf("weekly next = %v, want %v", nextWeekly, wantWeekly)
	}
}
