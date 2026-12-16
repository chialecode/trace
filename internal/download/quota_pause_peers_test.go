package download

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

type ctxCapturingFakeSitePlanner struct {
	siteID site.ID
	mu     sync.Mutex
	plans  map[string]func(ctx context.Context, call int) (WorkDownloadPlan, error)
	calls  map[string]int
}

func newCtxCapturingFakeSitePlanner(siteID site.ID) *ctxCapturingFakeSitePlanner {
	return &ctxCapturingFakeSitePlanner{
		siteID: siteID,
		plans:  make(map[string]func(ctx context.Context, call int) (WorkDownloadPlan, error)),
		calls:  make(map[string]int),
	}
}

func (p *ctxCapturingFakeSitePlanner) SiteID() site.ID                             { return p.siteID }
func (p *ctxCapturingFakeSitePlanner) RequireAuth(string) error                    { return nil }
func (p *ctxCapturingFakeSitePlanner) ReportAutomaticError(context.Context, error) {}

func (p *ctxCapturingFakeSitePlanner) setPlan(targetID string, fn func(ctx context.Context, call int) (WorkDownloadPlan, error)) {
	p.mu.Lock()
	p.plans[targetID] = fn
	p.mu.Unlock()
}

func (p *ctxCapturingFakeSitePlanner) callCount(targetID string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls[targetID]
}

func (p *ctxCapturingFakeSitePlanner) PlanWorkDownload(ctx context.Context, targetID string, _ WorkPlanOptions) (WorkDownloadPlan, error) {
	p.mu.Lock()
	p.calls[targetID]++
	call := p.calls[targetID]
	fn := p.plans[targetID]
	p.mu.Unlock()
	if fn == nil {
		return WorkDownloadPlan{}, &site.Error{Site: p.siteID, Kind: site.ErrKindUnavailable, Message: "not found"}
	}
	return fn(ctx, call)
}

func TestQuotaAndBackoffBatchPauseQueuedAutoPeersOnly(t *testing.T) {
	t.Parallel()
	jpg := syntheticJPEGMini()

	for _, tc := range []struct {
		name    string
		errKind string
		errMsg  string
	}{
		{name: "ErrKindQuota", errKind: site.ErrKindQuota, errMsg: "本小时自动请求额度已用尽"},
		{name: "ErrKindBackoff", errKind: site.ErrKindBackoff, errMsg: "站点处于退避期，等待退避结束"},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write(jpg)
			}))
			t.Cleanup(srv.Close)

			mgr, _, _, _, _ := setupDouyinDownloadTestEnv(t, srv.Config.Handler, 1)
			// Stop auto-started workers until we seed paused rows and trigger RetryActionable.
			mgr.Stop()

			wbPlanner := newCtxCapturingFakeSitePlanner(site.Weibo)
			dyPlanner := newCtxCapturingFakeSitePlanner(site.Douyin)
			mgr.RegisterWorkPlanner(wbPlanner)
			mgr.RegisterWorkPlanner(dyPlanner)

			var (
				batchMu       sync.Mutex
				pauseBatchIDs [][]string
			)
			mgr.SetOnTaskBatchUpdate(func(action string, tasks []Task) {
				if action != "pause_site" {
					return
				}
				ids := make([]string, 0, len(tasks))
				for _, tk := range tasks {
					ids = append(ids, tk.TaskID)
				}
				sort.Strings(ids)
				batchMu.Lock()
				pauseBatchIDs = append(pauseBatchIDs, ids)
				batchMu.Unlock()
			})

			// Track that automatic queue/auto tasks still carry WithAutomaticRequests
			// after RetryActionable, while manual tasks carry WithManualProbe.
			var (
				triggerSawAuto   atomic.Bool
				manualSawManual  atomic.Bool
				manualSawAutoSrc atomic.Bool
			)
			wbPlanner.setPlan("wb_trigger", func(ctx context.Context, _ int) (WorkDownloadPlan, error) {
				if site.AutomaticRequestSource(ctx) != "" {
					triggerSawAuto.Store(true)
				}
				return WorkDownloadPlan{}, &site.Error{Site: site.Weibo, Kind: tc.errKind, Message: tc.errMsg}
			})
			peerTargetIDs := []string{"wb_q_1", "wb_q_2", "wb_q_3", "wb_a_1", "wb_a_2", "wb_a_3"}
			for _, id := range peerTargetIDs {
				targetID := id
				wbPlanner.setPlan(targetID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
					return WorkDownloadPlan{}, &site.Error{Site: site.Weibo, Kind: tc.errKind, Message: tc.errMsg}
				})
			}
			wbPlanner.setPlan("wb_manual_1", func(ctx context.Context, _ int) (WorkDownloadPlan, error) {
				if site.IsManualProbe(ctx) {
					manualSawManual.Store(true)
				}
				if site.AutomaticRequestSource(ctx) != "" {
					manualSawAutoSrc.Store(true)
				}
				return makeImageWorkPlan(site.Weibo, "wb_manual_1", "51001", srv.URL+"/wb/manual.jpg"), nil
			})
			dyPlanner.setPlan("dy_q_1", func(_ context.Context, _ int) (WorkDownloadPlan, error) {
				return makeImageWorkPlan(site.Douyin, "dy_q_1", "sec_dy_51", srv.URL+"/dy/peer.jpg"), nil
			})

			insertPaused := func(taskID, siteName, source, targetID, pauseReason, updatedAt string) {
				t.Helper()
				_, err := mgr.db.Exec(`
					INSERT INTO download_tasks (
						task_id, site, kind, source, target_id, cid, page, title, part_title,
						mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
						status, pause_reason, error_kind, error_message, quality_hint,
						bytes_downloaded, total_bytes, progress, item_key, item_dir,
						files_json, attempts_json, created_at, updated_at, via_json
					) VALUES (?, ?, 'dynamic', ?, ?, 0, 1, ?, '',
						0, '51001', 'SynthPeer', '', '', 0,
						'paused', ?, 'network', 'paused', '',
						0, 0, 0, '', '',
						'[]', '[]', ?, ?, '')
				`, taskID, siteName, source, targetID, targetID, pauseReason, updatedAt, updatedAt)
				if err != nil {
					t.Fatalf("insert %s: %v", taskID, err)
				}
			}

			// Insert in FIFO rowid order so wb_trigger is claimed first when RetryActionable runs.
			insertPaused("dl-wb-trigger", "weibo", "queue", "wb_trigger", "network", "2026-12-16T09:00:10Z")
			insertPaused("dl-wb-q-1", "weibo", "queue", "wb_q_1", "network", "2026-12-16T09:00:09Z")
			insertPaused("dl-wb-q-2", "weibo", "queue", "wb_q_2", "network", "2026-12-16T09:00:08Z")
			insertPaused("dl-wb-q-3", "weibo", "queue", "wb_q_3", "network", "2026-12-16T09:00:07Z")
			insertPaused("dl-wb-a-1", "weibo", "auto", "wb_a_1", "network", "2026-12-16T09:00:06Z")
			insertPaused("dl-wb-a-2", "weibo", "auto", "wb_a_2", "network", "2026-12-16T09:00:05Z")
			insertPaused("dl-wb-a-3", "weibo", "auto", "wb_a_3", "network", "2026-12-16T09:00:04Z")
			insertPaused("dl-wb-manual-1", "weibo", "manual", "wb_manual_1", "network", "2026-12-16T09:00:03Z")
			insertPaused("dl-dy-q-1", "douyin", "queue", "dy_q_1", "network", "2026-12-16T09:00:02Z")
			insertPaused("dl-wb-user-paused", "weibo", "queue", "wb_user_paused", "user", "2026-12-16T09:00:01Z")

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := mgr.Start(ctx); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(mgr.Stop)

			res, err := mgr.RetryActionable(map[string]bool{"weibo": true, "douyin": true})
			if err != nil {
				t.Fatalf("RetryActionable: %v", err)
			}
			if res.Retried != 9 {
				t.Fatalf("RetryActionable Retried = %d, want 9 (%+v)", res.Retried, res)
			}

			// Trigger task pauses with errKind; manual Weibo task and Douyin queue task both complete.
			trigDone := waitForTaskTerminal(t, mgr, "dl-wb-trigger", 10*time.Second)
			if trigDone.Status != "paused" || trigDone.PauseReason != tc.errKind || trigDone.ErrorKind != tc.errKind {
				t.Fatalf("trigger task = %+v, want paused/%s", trigDone, tc.errKind)
			}
			if !triggerSawAuto.Load() {
				t.Fatal("RetryActionable must preserve automatic request context on source=queue tasks")
			}

			manualDone := waitForTaskTerminal(t, mgr, "dl-wb-manual-1", 10*time.Second)
			if manualDone.Status != "completed" {
				t.Fatalf("same-site manual task must not be paused by %s, got %+v", tc.errKind, manualDone)
			}
			if !manualSawManual.Load() || manualSawAutoSrc.Load() {
				t.Fatalf("manual task context mismatch: manual=%v auto=%v", manualSawManual.Load(), manualSawAutoSrc.Load())
			}

			dyDone := waitForTaskTerminal(t, mgr, "dl-dy-q-1", 10*time.Second)
			if dyDone.Status != "completed" {
				t.Fatalf("other-site queue task must not be paused by weibo %s, got %+v", tc.errKind, dyDone)
			}

			// All 6 queued same-site automatic peers must be paused with ZERO planner calls (zero churn).
			peerTaskIDs := []string{"dl-wb-a-1", "dl-wb-a-2", "dl-wb-a-3", "dl-wb-q-1", "dl-wb-q-2", "dl-wb-q-3"}
			for _, id := range peerTaskIDs {
				tk, ok, gErr := mgr.GetTask(id)
				if gErr != nil || !ok {
					t.Fatalf("GetTask(%s): ok=%v err=%v", id, ok, gErr)
				}
				if tk.Status != "paused" || tk.PauseReason != tc.errKind || tk.ErrorKind != tc.errKind || !strings.Contains(tk.ErrorMessage, tc.errMsg) {
					t.Fatalf("peer %s = (status=%q reason=%q kind=%q msg=%q), want paused/%s containing %q",
						id, tk.Status, tk.PauseReason, tk.ErrorKind, tk.ErrorMessage, tc.errKind, tc.errMsg)
				}
			}
			for _, targetID := range peerTargetIDs {
				if calls := wbPlanner.callCount(targetID); calls != 0 {
					t.Fatalf("queued automatic peer %s was dispatched %d times after %s (want 0 churn)", targetID, calls, tc.errKind)
				}
			}

			// User-paused task must remain pause_reason="user" untouched.
			userPaused, ok, gErr := mgr.GetTask("dl-wb-user-paused")
			if gErr != nil || !ok || userPaused.Status != "paused" || userPaused.PauseReason != "user" {
				t.Fatalf("user-paused task modified: ok=%v err=%v task=%+v", ok, gErr, userPaused)
			}

			// Exactly 1 coalesced pause_site batch callback covering all 6 peers.
			batchMu.Lock()
			batches := append([][]string(nil), pauseBatchIDs...)
			batchMu.Unlock()
			if len(batches) != 1 || len(batches[0]) != len(peerTaskIDs) {
				t.Fatalf("pause_site batches = %v, want 1 batch of %d peers (%v)", batches, len(peerTaskIDs), peerTaskIDs)
			}
			for i, want := range peerTaskIDs {
				if batches[0][i] != want {
					t.Fatalf("pause_site batch[%d] = %q, want %q (full=%v)", i, batches[0][i], want, batches[0])
				}
			}
		})
	}
}

func TestQuotaPeerPausePreservesRunningTaskAndManualProbeTask(t *testing.T) {
	t.Parallel()
	jpg := syntheticJPEGMini()
	runningStarted := make(chan struct{})
	runningRelease := make(chan struct{})
	var runningStartOnce, runningReleaseOnce sync.Once
	releaseRunning := func() { runningReleaseOnce.Do(func() { close(runningRelease) }) }
	var runningCtxCanceled atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/wb/running.jpg", func(w http.ResponseWriter, r *http.Request) {
		runningStartOnce.Do(func() { close(runningStarted) })
		select {
		case <-runningRelease:
		case <-r.Context().Done():
			runningCtxCanceled.Store(true)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpg)
	})
	mux.HandleFunc("/wb/probe.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpg)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(func() {
		releaseRunning()
		srv.Close()
	})

	mgr, _, _, _, _ := setupDouyinDownloadTestEnv(t, mux, 2)
	wbPlanner := newCtxCapturingFakeSitePlanner(site.Weibo)
	mgr.RegisterWorkPlanner(wbPlanner)

	pRunning := makeImageWorkPlan(site.Weibo, "wb_running", "51002", srv.URL+"/wb/running.jpg")
	pProbe := makeImageWorkPlan(site.Weibo, "wb_probe", "51002", srv.URL+"/wb/probe.jpg")
	wbPlanner.setPlan("wb_running", func(_ context.Context, _ int) (WorkDownloadPlan, error) { return pRunning, nil })
	wbPlanner.setPlan("wb_trigger", func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindQuota, Message: "本小时自动请求额度已用尽"}
	})
	wbPlanner.setPlan("wb_queued_auto", func(_ context.Context, _ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindQuota, Message: "should not run"}
	})
	var probeSawManual atomic.Bool
	wbPlanner.setPlan("wb_probe", func(ctx context.Context, _ int) (WorkDownloadPlan, error) {
		if site.IsManualProbe(ctx) {
			probeSawManual.Store(true)
		}
		return pProbe, nil
	})

	ctx := context.Background()
	// 1. Occupy worker slot 1 with an in-flight automatic CDN transfer.
	tRunning, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{
		TargetID: "wb_running",
		Kind:     "dynamic",
		Source:   "queue",
		Plan:     &pRunning,
	})
	if err != nil {
		t.Fatalf("enqueue wb_running: %v", err)
	}
	select {
	case <-runningStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for wb_running to enter CDN download")
	}

	// 2. Pause dispatching briefly via a paused row + seed queued peers (1 auto peer + 1 explicit manualProbe queue task),
	// then enqueue wb_trigger so slot 2 runs wb_trigger while both peers are queued in DB.
	now := time.Now().UTC().Format(time.RFC3339)
	insertQueued := func(id, source, targetID string) {
		t.Helper()
		_, iErr := mgr.db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, 'weibo', 'dynamic', ?, ?, 0, 1, ?, '',
				0, '51002', 'SynthSlot', '', '', 0,
				'queued', '', '', '', '',
				0, 0, 0, '', '',
				'[]', '[]', ?, ?, '')
		`, id, source, targetID, targetID, now, now)
		if iErr != nil {
			t.Fatalf("insert %s: %v", id, iErr)
		}
	}
	// Atomically insert trigger + peers + manualProbeTasks mark under mgr.mu so
	// dispatchLoop cannot claim dl-wb-trig-2 before both peers and the probe mark exist.
	mgr.mu.Lock()
	insertQueued("dl-wb-trig-2", "queue", "wb_trigger")
	insertQueued("dl-wb-auto-2", "auto", "wb_queued_auto")
	insertQueued("dl-wb-probe-2", "queue", "wb_probe")
	mgr.manualProbeTasks["dl-wb-probe-2"] = true
	mgr.mu.Unlock()
	mgr.Wake()

	trigDone := waitForTaskTerminal(t, mgr, "dl-wb-trig-2", 5*time.Second)
	if trigDone.Status != "paused" || trigDone.PauseReason != site.ErrKindQuota {
		t.Fatalf("trigger task = %+v, want paused/quota", trigDone)
	}

	// Explicit manual-probe task must NOT have been paused and must complete.
	probeDone := waitForTaskTerminal(t, mgr, "dl-wb-probe-2", 5*time.Second)
	if probeDone.Status != "completed" || !probeSawManual.Load() {
		t.Fatalf("manual probe task = %+v (sawManual=%v), want completed with manual probe ctx", probeDone, probeSawManual.Load())
	}

	// Non-probe queued auto peer must be paused with quota and never dispatched.
	autoPeer, ok, err := mgr.GetTask("dl-wb-auto-2")
	if err != nil || !ok || autoPeer.Status != "paused" || autoPeer.PauseReason != site.ErrKindQuota {
		t.Fatalf("queued auto peer = ok=%v err=%v task=%+v, want paused/quota", ok, err, autoPeer)
	}
	if calls := wbPlanner.callCount("wb_queued_auto"); calls != 0 {
		t.Fatalf("queued auto peer called %d times, want 0", calls)
	}

	// In-flight running task must NOT have been canceled; releasing it lets it finish cleanly.
	if runningCtxCanceled.Load() {
		t.Fatal("in-flight running task was canceled by ErrKindQuota peer pause")
	}
	releaseRunning()
	runDone := waitForTaskTerminal(t, mgr, tRunning.TaskID, 5*time.Second)
	if runDone.Status != "completed" {
		t.Fatalf("in-flight running task = %+v, want completed", runDone)
	}
}

func TestRetryActionableClearsStaleManualProbeMarks(t *testing.T) {
	t.Parallel()
	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	now := time.Now().UTC().Format(time.RFC3339)

	for _, id := range []string{"dl-stale-probe-1", "dl-stale-probe-2"} {
		_, err := mgr.db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, 'weibo', 'dynamic', 'queue', ?, 0, 1, ?, '',
				0, '51003', 'SynthStale', '', '', 0,
				'paused', 'backoff', 'backoff', 'backoff', '',
				0, 0, 0, '', '',
				'[]', '[]', ?, ?, '')
		`, id, id, id, now, now)
		if err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	// Both tasks have stale entries in manualProbeTasks while site is NOT in backoff.
	mgr.mu.Lock()
	mgr.manualProbeTasks["dl-stale-probe-1"] = true
	mgr.manualProbeTasks["dl-stale-probe-2"] = true
	mgr.mu.Unlock()

	res, err := mgr.RetryActionable(map[string]bool{"weibo": true})
	if err != nil || res.Retried != 2 {
		t.Fatalf("RetryActionable = %+v err=%v, want Retried=2", res, err)
	}
	mgr.mu.Lock()
	remaining := len(mgr.manualProbeTasks)
	mgr.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected stale manualProbeTasks cleared when site not in backoff, got %d remaining", remaining)
	}
}

func TestTerminalPartialTaskProgressCappedBelowOneHundredPercent(t *testing.T) {
	t.Parallel()

	// 1. End-to-end Weibo HLS-only live replay partial task (A-4): cover.jpg completes,
	// video is skipped pre-download into item.Missing without setFileError -> task ends
	// in Status="partial" and MUST cap Progress at 0.99 (< 1.0, never "100%").
	t.Run("WeiboHLSOnlyPartialWithCoverOnlyNeverReports100Percent", func(t *testing.T) {
		t.Parallel()
		jpg := syntheticJPEGMini()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpg)
		}))
		t.Cleanup(srv.Close)

		mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, srv.Config.Handler, 1)
		wbPlanner := newFakeWeiboSitePlanner()
		mgr.RegisterSitePlanner(wbPlanner)

		const mid = "5000000000004709"
		wbPlanner.setPlan(mid, func(_ int) (site.DownloadPlan, error) {
			return site.DownloadPlan{
				Site:       site.Weibo,
				ItemKey:    "weibo:dynamic:" + mid,
				TargetID:   mid,
				Kind:       "hls_only",
				AuthorUID:  "1000004709",
				AuthorName: "微博回放测试作者",
				Title:      "仅分段流回放进度上限测试",
				PubTs:      1763700900,
				CoverURLs:  []string{srv.URL + "/cover/4709.jpg"},
				Media:      site.WeiboMediaTransport("TRACE-Test-UA", true),
			}, nil
		})

		task, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
			TargetID: mid,
			Kind:     "dynamic",
			Source:   "manual",
		})
		if err != nil {
			t.Fatalf("EnqueueWeiboWork: %v", err)
		}
		done := waitForTaskTerminal(t, mgr, task.TaskID, 10*time.Second)
		if done.Status != "partial" {
			t.Fatalf("expected partial status for HLS-only Weibo replay, got %+v", done)
		}
		if done.Progress >= 1.0 || done.Progress <= 0 {
			t.Fatalf("partial task Progress = %.4f, want (0, 0.99] (never 1.0)", done.Progress)
		}
		if done.Progress > 0.99 {
			t.Fatalf("partial task Progress = %.4f, want <= 0.99", done.Progress)
		}
		meta, ok, err := libStore.GetItem("weibo:dynamic:" + mid)
		if err != nil || !ok || meta.Status != "partial" || len(meta.Missing) == 0 {
			t.Fatalf("expected partial library item with missing record, ok=%v err=%v meta=%+v", ok, err, meta)
		}
	})

	// 2. Unit coverage of capTerminalPartialProgress across missing/error/failed/completed cases.
	t.Run("CapTerminalPartialProgressCases", func(t *testing.T) {
		t.Parallel()
		mgr, libStore, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		itemDir := t.TempDir()
		saved, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1,
			ID:      "dynamic:5000000000004710",
			Site:    "weibo",
			Kind:    "dynamic",
			Status:  "partial",
			Title:   "MissingOnly",
			Author:  library.ItemAuthor{Site: "weibo", UID: "5001", Name: "Synth"},
			Missing: []library.MissingRecord{{Item: "video.mp4", Reason: WeiboHLSOnlyMissingReason}},
		})
		if err != nil {
			t.Fatalf("SaveItem: %v", err)
		}

		// Library missing record alone triggers 0.99 cap even when ErrorMessage is empty and all tracked files completed.
		tMissing := Task{
			Status:   "partial",
			ItemKey:  saved.ItemKey,
			Progress: 1.0,
			Files:    []TaskFileProgress{{Role: "cover", Path: "cover.jpg", Status: "completed", DownloadedBytes: 100, TotalBytes: 100}},
		}
		mgr.capTerminalPartialProgress(&tMissing)
		if tMissing.Progress != 0.99 {
			t.Fatalf("partial task with library Missing Progress = %.4f, want 0.99", tMissing.Progress)
		}

		// Partial task with error message (even without library item) caps at 0.99.
		tErr := Task{Status: "partial", ErrorMessage: "部分文件缺失", Progress: 1.0}
		mgr.capTerminalPartialProgress(&tErr)
		if tErr.Progress != 0.99 {
			t.Fatalf("partial task with ErrorMessage Progress = %.4f, want 0.99", tErr.Progress)
		}

		// Partial task already below 0.99 preserves its exact fraction.
		tHalf := Task{Status: "partial", ErrorMessage: "1/2 missing", Progress: 0.5}
		mgr.capTerminalPartialProgress(&tHalf)
		if tHalf.Progress != 0.5 {
			t.Fatalf("partial task at 0.5 Progress = %.4f, want 0.5", tHalf.Progress)
		}

		// Completed task is never capped below 1.0.
		tDone := Task{Status: "completed", ItemKey: saved.ItemKey, Progress: 1.0}
		mgr.capTerminalPartialProgress(&tDone)
		if tDone.Progress != 1.0 {
			t.Fatalf("completed task Progress = %.4f, want 1.0", tDone.Progress)
		}
	})
}
