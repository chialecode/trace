package service

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/testutil"
)

func waitDownloadTaskStatus(t *testing.T, b *Backend, taskID, wantStatus string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if tk, ok, err := b.dl.GetTask(taskID); err == nil && ok && tk.Status == wantStatus {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	tk, ok, err := b.dl.GetTask(taskID)
	t.Fatalf("timed out waiting for download task %s status=%s (got ok=%v err=%v task=%+v)", taskID, wantStatus, ok, err, tk)
}

func TestCacheQueueRiskControlAndStoragePauseSurviveRestartAndSitePause(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	nowStr := now.Format(time.RFC3339)

	var dyAPIHits atomic.Int32
	dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dyAPIHits.Add(1)
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"status_code":2154,"status_msg":"verify required"}`))
	}))
	defer dySrv.Close()

	openBackend := func(clk *fakeQueueClock) *Backend {
		t.Helper()
		b, err := NewBackend(Options{
			Locations:        loc,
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
			t.Fatalf("NewBackend: %v", err)
		}
		b.subs.SetNowFunc(func() time.Time { return clk.Now() })
		return b
	}

	clk1 := newFakeQueueClock(now)
	b1 := openBackend(clk1)
	seedDouyinLogin(t, b1)
	seedBiliLogin(t, b1)

	// Seed a legacy Douyin item so site_backfill would immediately hit dySrv if woken.
	dyItemDir := filepath.Join(b1.GetSettings().CacheDir, "douyin", "MS4wLjABAAAA_synth_bug3", "works", "7600000000000009001")
	testutil.NoError(t, os.MkdirAll(dyItemDir, 0o700))
	if _, err := b1.lib.SaveItem(dyItemDir, library.ItemMetadata{
		Site:                 "douyin",
		Kind:                 "dynamic",
		ID:                   "7600000000000009001",
		RawID:                "7600000000000009001",
		Author:               library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_synth_bug3", Name: "SynthCreator"},
		Title:                "Legacy Work",
		Status:               "complete",
		CacheStandardVersion: 0,
	}); err != nil {
		t.Fatal(err)
	}

	riskID := makeCacheQueueID("douyin", CacheQueueListSiteBackfill, CacheQueueBackfillUser)
	storageID := makeCacheQueueID("bilibili", CacheQueueListSiteBackfill, CacheQueueBackfillUser)
	appClosedID := makeCacheQueueID("douyin", "works", "MS4wLjABAAAA_synth_other")

	b1.queue.mu.Lock()
	b1.queue.tasks = []*cacheQueueEntry{
		{
			rec: cacheQueueRecord{
				ID:                      riskID,
				Site:                    "douyin",
				User:                    CacheQueueBackfillUser,
				UserName:                "历史缓存补全",
				List:                    CacheQueueListSiteBackfill,
				Kind:                    CacheQueueKindSiteBackfill,
				Origin:                  CacheQueueOriginBackfill,
				BackfillPhase:           backfillPhaseFallbackDetail,
				BackfillTotal:           1,
				BackfillConsecRiskStops: 2,
				HasMore:                 true,
				Status:                  CacheQueuePaused,
				PauseReason:             "risk_control",
				StopReason:              "历史补全连续触发风控，已自动暂停（避免影响定时检查与直播录制，可稍后手动恢复）",
				CreatedAt:               nowStr,
				UpdatedAt:               nowStr,
			},
			rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
			strategy: &siteBackfillJob{},
		},
		{
			rec: cacheQueueRecord{
				ID:            storageID,
				Site:          "bilibili",
				User:          CacheQueueBackfillUser,
				UserName:      "历史缓存补全",
				List:          CacheQueueListSiteBackfill,
				Kind:          CacheQueueKindSiteBackfill,
				Origin:        CacheQueueOriginBackfill,
				BackfillPhase: backfillPhaseSiteStandard,
				BackfillTotal: 3,
				HasMore:       true,
				Status:        CacheQueuePaused,
				PauseReason:   "storage",
				StopReason:    "存储空间不足或写入失败，已暂停补全",
				CreatedAt:     nowStr,
				UpdatedAt:     nowStr,
			},
			rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
			strategy: &siteBackfillJob{},
		},
		{
			rec: cacheQueueRecord{
				ID:          appClosedID,
				Site:        "douyin",
				User:        "MS4wLjABAAAA_synth_other",
				UserName:    "SynthCreator2",
				List:        "works",
				HasMore:     true,
				Status:      CacheQueuePaused,
				PauseReason: "app_closed",
				StopReason:  "已暂停（应用关闭）",
				CreatedAt:   nowStr,
				UpdatedAt:   nowStr,
			},
			rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
			strategy: &creatorListJob{},
		},
	}
	if err := b1.queue.saveLocked(); err != nil {
		b1.queue.mu.Unlock()
		t.Fatalf("saveLocked: %v", err)
	}
	b1.queue.mu.Unlock()

	// 1. Site-wide auth pause must preserve risk_control & storage while pausing app_closed,
	// and subsequent re-login must NOT auto-wake risk_control or storage.
	b1.queue.pauseForSite(site.Douyin, "auth_required", "登录已失效，重新登录后自动继续")
	b1.queue.pauseForSite(site.Bilibili, "auth_required", "登录已失效，重新登录后自动继续")

	findTask := func(b *Backend, id string) CacheQueueTask {
		t.Helper()
		for _, q := range b.ListCacheQueue() {
			if q.ID == id {
				return q
			}
		}
		t.Fatalf("queue task %s not found", id)
		return CacheQueueTask{}
	}

	if q := findTask(b1, riskID); q.Status != CacheQueuePaused || q.PauseReason != "risk_control" {
		t.Fatalf("pauseForSite overwrote risk_control pause: %+v", q)
	}
	if q := findTask(b1, storageID); q.Status != CacheQueuePaused || q.PauseReason != "storage" {
		t.Fatalf("pauseForSite overwrote storage pause: %+v", q)
	}
	if q := findTask(b1, appClosedID); q.Status != CacheQueuePaused || q.PauseReason != "auth_required" {
		t.Fatalf("pauseForSite should transition app_closed to auth_required, got %+v", q)
	}

	b1.queue.resumeAuthPausedForSite(site.Douyin)
	b1.queue.resumeAuthPausedForSite(site.Bilibili)
	if q := findTask(b1, riskID); q.Status != CacheQueuePaused || q.PauseReason != "risk_control" {
		t.Fatalf("resumeAuthPausedForSite woke risk_control pause: %+v", q)
	}
	if q := findTask(b1, storageID); q.Status != CacheQueuePaused || q.PauseReason != "storage" {
		t.Fatalf("resumeAuthPausedForSite woke storage pause: %+v", q)
	}
	if q := findTask(b1, appClosedID); q.Status != CacheQueueQueued {
		t.Fatalf("resumeAuthPausedForSite should resume auth_required task to queued, got %+v", q)
	}

	// Simulate app exit so appClosedID returns to app_closed while risk_control/storage stay paused.
	b1.queue.pauseForExit()
	if err := b1.Close(); err != nil {
		t.Fatalf("b1.Close: %v", err)
	}

	// 2. Restart while logged in: risk_control & storage MUST remain paused (zero API hits),
	// while the later app_closed task on Douyin DOES receive the startup delay slot.
	clk2 := newFakeQueueClock(now.Add(10 * time.Minute))
	b2 := openBackend(clk2)
	ctx2, cancel2 := context.WithCancel(context.Background())
	b2.queue.Start(ctx2)

	if q := findTask(b2, riskID); q.Status != CacheQueuePaused || q.PauseReason != "risk_control" {
		cancel2()
		_ = b2.Close()
		t.Fatalf("Start() failed to preserve risk_control pause: %+v", q)
	}
	if q := findTask(b2, storageID); q.Status != CacheQueuePaused || q.PauseReason != "storage" {
		cancel2()
		_ = b2.Close()
		t.Fatalf("Start() failed to preserve storage pause: %+v", q)
	}
	if q := findTask(b2, appClosedID); q.Status != CacheQueueWaiting {
		cancel2()
		_ = b2.Close()
		t.Fatalf("Start() should schedule app_closed sibling task into waiting, got %+v", q)
	}

	// Even before/without waking appClosedID's timer, verify risk_control backfill never touched dySrv
	// and kept BackfillConsecRiskStops intact.
	b2.queue.mu.Lock()
	var riskConsec int
	for _, e := range b2.queue.tasks {
		if e.rec.ID == riskID {
			riskConsec = e.rec.BackfillConsecRiskStops
		}
	}
	b2.queue.mu.Unlock()
	if riskConsec != 2 {
		cancel2()
		_ = b2.Close()
		t.Fatalf("BackfillConsecRiskStops = %d, want 2", riskConsec)
	}
	if dyAPIHits.Load() != 0 {
		cancel2()
		_ = b2.Close()
		t.Fatalf("expected 0 Douyin API hits for risk_control-paused backfill on restart, got %d", dyAPIHits.Load())
	}

	cancel2()
	b2.queue.Stop()
	// Remove appClosedID so b3 focuses on logged-out startup + explicit manual resume.
	if _, err := b2.CancelCacheQueue(appClosedID); err != nil {
		_ = b2.Close()
		t.Fatalf("CancelCacheQueue appClosedID: %v", err)
	}
	if err := b2.Close(); err != nil {
		t.Fatalf("b2.Close: %v", err)
	}

	// 3. Restart while logged OUT of Douyin: risk_control MUST NOT be overwritten with auth_required.
	clk3 := newFakeQueueClock(now.Add(20 * time.Minute))
	b3 := openBackend(clk3)
	defer b3.Close()
	if err := b3.douyinCred.Clear(); err != nil {
		t.Fatalf("clear douyin cred: %v", err)
	}
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	b3.queue.Start(ctx3)

	// Check raw queue state directly (ListCacheQueue filters logged-out non-offline queues if no site logged in,
	// though Bilibili is still logged in here).
	if q := findTask(b3, riskID); q.Status != CacheQueuePaused || q.PauseReason != "risk_control" {
		t.Fatalf("Start() while logged out overwrote risk_control pause: %+v", q)
	}
	if q := findTask(b3, storageID); q.Status != CacheQueuePaused || q.PauseReason != "storage" {
		t.Fatalf("Start() while logged out overwrote storage pause: %+v", q)
	}
	if gotTimers := clk3.ActiveTimerCount(); gotTimers != 0 {
		t.Fatalf("expected 0 active timers when only sticky paused queues exist, got %d", gotTimers)
	}

	// 4. Explicit manual ResumeCacheQueue clears sticky pause and resets BackfillConsecRiskStops.
	seedDouyinLogin(t, b3)
	resumed, err := b3.ResumeCacheQueue(riskID)
	if err != nil {
		t.Fatalf("ResumeCacheQueue(riskID): %v", err)
	}
	if resumed.Status == CacheQueuePaused || resumed.PauseReason != "" {
		t.Fatalf("ResumeCacheQueue did not clear risk_control pause: %+v", resumed)
	}
	// Backfill runs and hits dySrv -> strike 1 enters waiting_backoff (proving consec reset to 0 before hitting 1).
	waitQueuePredicate(t, b3, riskID, "resumed risk backfill ran and hit strike 1", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaitingBackoff && dyAPIHits.Load() >= 1
	})
}

func TestCacheQueueNetworkPausedDownloadBoundedRetryAndAccuratePause(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := newFakeQueueClock(now)
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	seedBiliLogin(t, b)
	bClosed := false
	defer func() {
		if !bClosed {
			_ = b.Close()
		}
	}()

	nowStr := clk.Now().UTC().Format(time.RFC3339)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b.queue.Start(ctx)

	dlID := "dl-net-pause-1"
	q1, err := b.enqueueCacheQueueWithPager(site.Bilibili, "videos", "4101", CacheQueueRequest{
		Site: "bilibili", List: "videos", User: "4101", UserName: "NetUP1",
	}, []queueCandidate{{
		key: "bilibili:video:BV1NETPAUSE1",
		enqueue: func(context.Context) (queueEnqueued, error) {
			if _, err := b.db.Exec(
				`INSERT INTO download_tasks (task_id, site, kind, target_id, item_key, status, pause_reason, error_kind, error_message, created_at, updated_at)
				 VALUES (?, 'bilibili', 'video', 'BV1NETPAUSE1', 'bilibili:video:BV1NETPAUSE1', 'paused', 'network', 'network', '已暂停（网络）：分段重试已达上限', ?, ?)`,
				dlID, nowStr, nowStr,
			); err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{taskIDs: []string{dlID}, itemKey: "bilibili:video:BV1NETPAUSE1", title: "NetVideo"}, nil
		},
	}}, func(context.Context, string) ([]queueCandidate, string, bool, error) { return nil, "", false, nil })
	if err != nil {
		t.Fatalf("enqueueCacheQueueWithPager: %v", err)
	}

	// Expect bounded network retries matching cacheQueuePagerNetworkRetryDelays (30s, 1m, 2m, 5m).
	for i, wantDelay := range cacheQueuePagerNetworkRetryDelays {
		attempt := i + 1
		wantAttemptTag := fmt.Sprintf("%d/%d", attempt, len(cacheQueuePagerNetworkRetryDelays))
		got := waitQueuePredicate(t, b, q1.ID, "network retry waiting "+wantAttemptTag, func(q CacheQueueTask) bool {
			return q.Status == CacheQueueWaiting && strings.Contains(q.StopReason, "网络异常") && strings.Contains(q.StopReason, wantAttemptTag)
		})
		if got.PauseReason == "user" || strings.Contains(got.StopReason, "手动暂停") {
			t.Fatalf("attempt %d mislabeled network pause as user pause: %+v", attempt, got)
		}
		dur, _ := clk.WaitForPendingTimer(t, 2*time.Second)
		if dur != wantDelay {
			t.Fatalf("attempt %d retry delay = %v, want %v", attempt, dur, wantDelay)
		}
		clk.Advance(dur)
		// Phase B resumes the network-paused download task back to queued.
		waitDownloadTaskStatus(t, b, dlID, "queued")

		// Simulate the download hitting network pause again.
		if _, err := b.db.Exec(
			`UPDATE download_tasks SET status='paused', pause_reason='network', error_kind='network', error_message='已暂停（网络）：分段重试已达上限' WHERE task_id=?`,
			dlID,
		); err != nil {
			t.Fatalf("re-pause dl task: %v", err)
		}
		b.queue.onDownloadUpdated("bilibili")
	}

	// After all 4 bounded retries exhaust, queue MUST pause with PauseReason="network" (NOT "user" / "已手动暂停").
	paused := waitQueuePredicate(t, b, q1.ID, "paused with network reason after retries exhausted", func(q CacheQueueTask) bool {
		return q.Status == CacheQueuePaused
	})
	if paused.PauseReason != "network" {
		t.Fatalf("PauseReason = %q, want %q (task=%+v)", paused.PauseReason, "network", paused)
	}
	if strings.Contains(paused.StopReason, "手动暂停") || !strings.Contains(paused.StopReason, "网络异常") || !strings.Contains(paused.StopReason, "分段重试已达上限") {
		t.Fatalf("StopReason = %q, want accurate network pause copy", paused.StopReason)
	}
	if !strings.Contains(paused.StatusText, "网络异常") {
		t.Fatalf("StatusText = %q, want network pause text", paused.StatusText)
	}

	// Verify a transient network pause that succeeds on retry 1 completes the queue cleanly.
	dlRecover := "dl-net-recover-2"
	q2, err := b.enqueueCacheQueueWithPager(site.Bilibili, "videos", "4102", CacheQueueRequest{
		Site: "bilibili", List: "videos", User: "4102", UserName: "NetUP2",
	}, []queueCandidate{{
		key: "bilibili:video:BV1NETRECOV2",
		enqueue: func(context.Context) (queueEnqueued, error) {
			if _, err := b.db.Exec(
				`INSERT INTO download_tasks (task_id, site, kind, target_id, item_key, status, pause_reason, error_kind, error_message, created_at, updated_at)
				 VALUES (?, 'bilibili', 'video', 'BV1NETRECOV2', 'bilibili:video:BV1NETRECOV2', 'paused', 'network', 'network', '已暂停（网络）：分段重试已达上限', ?, ?)`,
				dlRecover, nowStr, nowStr,
			); err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{taskIDs: []string{dlRecover}, itemKey: "bilibili:video:BV1NETRECOV2", title: "RecoverVideo"}, nil
		},
	}}, func(context.Context, string) ([]queueCandidate, string, bool, error) { return nil, "", false, nil })
	if err != nil {
		t.Fatalf("enqueueCacheQueueWithPager q2: %v", err)
	}
	waitQueuePredicate(t, b, q2.ID, "q2 waiting retry 1", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaiting && strings.Contains(q.StopReason, "1/4")
	})
	dRecover, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	clk.Advance(dRecover)
	waitDownloadTaskStatus(t, b, dlRecover, "queued")

	if _, err := b.db.Exec(`UPDATE download_tasks SET status='completed', pause_reason='', error_kind='', error_message='' WHERE task_id=?`, dlRecover); err != nil {
		t.Fatal(err)
	}
	b.queue.onDownloadUpdated("bilibili")

	done2 := waitQueuePredicate(t, b, q2.ID, "q2 completed after retry", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueCompleted
	})
	if done2.CachedCount != 1 {
		t.Fatalf("q2 CachedCount = %d, want 1", done2.CachedCount)
	}

	// Verify automatic network retry NEVER overrides an explicit user pause placed on the download while waiting.
	dlUserOverride := "dl-net-user-override-3"
	q3, err := b.enqueueCacheQueueWithPager(site.Bilibili, "videos", "4103", CacheQueueRequest{
		Site: "bilibili", List: "videos", User: "4103", UserName: "NetUP3",
	}, []queueCandidate{{
		key: "bilibili:video:BV1NETUSER3",
		enqueue: func(context.Context) (queueEnqueued, error) {
			if _, err := b.db.Exec(
				`INSERT INTO download_tasks (task_id, site, kind, target_id, item_key, status, pause_reason, error_kind, error_message, created_at, updated_at)
				 VALUES (?, 'bilibili', 'video', 'BV1NETUSER3', 'bilibili:video:BV1NETUSER3', 'paused', 'network', 'network', '已暂停（网络）：分段重试已达上限', ?, ?)`,
				dlUserOverride, nowStr, nowStr,
			); err != nil {
				return queueEnqueued{}, err
			}
			return queueEnqueued{taskIDs: []string{dlUserOverride}, itemKey: "bilibili:video:BV1NETUSER3", title: "UserOverrideVideo"}, nil
		},
	}}, func(context.Context, string) ([]queueCandidate, string, bool, error) { return nil, "", false, nil })
	if err != nil {
		t.Fatalf("enqueueCacheQueueWithPager q3: %v", err)
	}
	waitQueuePredicate(t, b, q3.ID, "q3 waiting retry 1", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaiting && strings.Contains(q.StopReason, "1/4")
	})
	dUser, _ := clk.WaitForPendingTimer(t, 2*time.Second)
	// User manually pauses the underlying download task while the queue is waiting to retry.
	if _, err := b.db.Exec(`UPDATE download_tasks SET status='paused', pause_reason='user', error_kind='', error_message='' WHERE task_id=?`, dlUserOverride); err != nil {
		t.Fatal(err)
	}
	clk.Advance(dUser)
	got3 := waitQueuePredicate(t, b, q3.ID, "q3 honors explicit user pause instead of auto-resuming", func(q CacheQueueTask) bool {
		return q.Status == CacheQueuePaused && q.PauseReason == "user"
	})
	if got3.StopReason != "已手动暂停" {
		t.Fatalf("q3 StopReason = %q, want 已手动暂停", got3.StopReason)
	}
	if tk, ok, err := b.dl.GetTask(dlUserOverride); err != nil || !ok || tk.Status != "paused" || tk.PauseReason != "user" {
		t.Fatalf("dlUserOverride was unexpectedly resumed: ok=%v err=%v task=%+v", ok, err, tk)
	}

	// Verify PauseReason="network" auto-resumes on restart (Start() schedules startup delay and resumes dlID).
	cancel()
	b.queue.Stop()
	bClosed = true
	if err := b.Close(); err != nil {
		t.Fatalf("b.Close: %v", err)
	}

	clkRestart := newFakeQueueClock(now.Add(2 * time.Hour))
	bRestart, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clkRestart,
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatalf("reopen NewBackend: %v", err)
	}
	defer bRestart.Close()
	ctxR, cancelR := context.WithCancel(context.Background())
	defer cancelR()
	bRestart.queue.Start(ctxR)

	// q1 (PauseReason="network") must transition to waiting (startup delay), while q3 (PauseReason="user") stays paused!
	gotQ1Restart := waitQueuePredicate(t, bRestart, q1.ID, "network-paused q1 scheduled on restart", func(q CacheQueueTask) bool {
		return q.Status == CacheQueueWaiting
	})
	if gotQ1Restart.PauseReason != "" {
		t.Fatalf("expected PauseReason cleared on startup wait, got %+v", gotQ1Restart)
	}
	for _, q := range bRestart.ListCacheQueue() {
		if q.ID == q3.ID && (q.Status != CacheQueuePaused || q.PauseReason != "user") {
			t.Fatalf("user-paused q3 did not stay paused across restart: %+v", q)
		}
	}
	dStart, _ := clkRestart.WaitForPendingTimer(t, 2*time.Second)
	clkRestart.Advance(dStart)
	waitDownloadTaskStatus(t, bRestart, dlID, "queued")
}

func TestCacheQueuePhaseBPauseReasonClassification(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name            string
		dlPauseReason   string
		dlErrorKind     string
		dlErrorMessage  string
		wantQueueStatus string
		wantPauseReason string
		wantStopContain string
		forbidSubstr    []string
	}{
		{
			name:            "explicit_user_pause",
			dlPauseReason:   "user",
			dlErrorKind:     "",
			dlErrorMessage:  "",
			wantQueueStatus: CacheQueuePaused,
			wantPauseReason: "user",
			wantStopContain: "已手动暂停",
		},
		{
			name:            "empty_pause_reason_without_error_kind_is_user",
			dlPauseReason:   "",
			dlErrorKind:     "",
			dlErrorMessage:  "",
			wantQueueStatus: CacheQueuePaused,
			wantPauseReason: "user",
			wantStopContain: "已手动暂停",
		},
		{
			name:            "storage_pause_preserves_storage_and_sanitizes_url",
			dlPauseReason:   "storage",
			dlErrorKind:     site.ErrKindStorage,
			dlErrorMessage:  "磁盘空间不足 https://cdn.example.invalid/v.m4s?token=SECRET123",
			wantQueueStatus: CacheQueuePaused,
			wantPauseReason: "storage",
			wantStopContain: "磁盘空间不足",
			forbidSubstr:    []string{"手动暂停", "https://", "SECRET123", "token="},
		},
		{
			name:            "disk_full_pause_maps_to_storage",
			dlPauseReason:   "disk_full",
			dlErrorKind:     "",
			dlErrorMessage:  "磁盘空间不足",
			wantQueueStatus: CacheQueuePaused,
			wantPauseReason: "storage",
			wantStopContain: "磁盘空间不足",
			forbidSubstr:    []string{"手动暂停"},
		},
		{
			name:            "unknown_non_user_pause_does_not_mislabel_as_user",
			dlPauseReason:   "custom_hold",
			dlErrorKind:     "",
			dlErrorMessage:  "自定义暂停状态",
			wantQueueStatus: CacheQueuePaused,
			wantPauseReason: "custom_hold",
			wantStopContain: "自定义暂停状态",
			forbidSubstr:    []string{"手动暂停"},
		},
		{
			name:            "empty_pause_reason_with_network_error_kind_enters_network_retry",
			dlPauseReason:   "",
			dlErrorKind:     site.ErrKindNetwork,
			dlErrorMessage:  "连接超时",
			wantQueueStatus: CacheQueueWaiting,
			wantPauseReason: "",
			wantStopContain: "网络异常",
			forbidSubstr:    []string{"手动暂停"},
		},
	}

	for idx, tc := range cases {
		tc := tc
		idx := idx
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			now := time.Date(2026, 12, 13, 14, 0, 0, 0, time.UTC)
			clk := newFakeQueueClock(now)
			b := newBatchTestBackend(t, clk)
			defer b.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			b.queue.Start(ctx)

			nowStr := now.Format(time.RFC3339)
			dlID := "dl-class-" + tc.name
			bvid := "BV1CLS0000" + string(rune('1'+idx))
			q, err := b.enqueueCacheQueueWithPager(site.Bilibili, "videos", "5201", CacheQueueRequest{
				Site: "bilibili", List: "videos", User: "5201", UserName: "ClassUP",
			}, []queueCandidate{{
				key: "bilibili:video:" + bvid,
				enqueue: func(context.Context) (queueEnqueued, error) {
					if _, err := b.db.Exec(
						`INSERT INTO download_tasks (task_id, site, kind, target_id, item_key, status, pause_reason, error_kind, error_message, created_at, updated_at)
						 VALUES (?, 'bilibili', 'video', ?, ?, 'paused', ?, ?, ?, ?, ?)`,
						dlID, bvid, "bilibili:video:"+bvid, tc.dlPauseReason, tc.dlErrorKind, tc.dlErrorMessage, nowStr, nowStr,
					); err != nil {
						return queueEnqueued{}, err
					}
					return queueEnqueued{taskIDs: []string{dlID}, itemKey: "bilibili:video:" + bvid, title: "ClassVideo"}, nil
				},
			}}, func(context.Context, string) ([]queueCandidate, string, bool, error) { return nil, "", false, nil })
			if err != nil {
				t.Fatalf("enqueueCacheQueueWithPager: %v", err)
			}

			got := waitQueuePredicate(t, b, q.ID, tc.name, func(qt CacheQueueTask) bool {
				return qt.Status == tc.wantQueueStatus
			})
			if got.PauseReason != tc.wantPauseReason {
				t.Fatalf("PauseReason = %q, want %q (task=%+v)", got.PauseReason, tc.wantPauseReason, got)
			}
			if !strings.Contains(got.StopReason, tc.wantStopContain) {
				t.Fatalf("StopReason = %q, want containing %q", got.StopReason, tc.wantStopContain)
			}
			for _, bad := range tc.forbidSubstr {
				if strings.Contains(got.StopReason, bad) || strings.Contains(got.StatusText, bad) {
					t.Fatalf("forbidden substring %q leaked in task: %+v", bad, got)
				}
			}
		})
	}
}
