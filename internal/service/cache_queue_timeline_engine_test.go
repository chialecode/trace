package service

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
)

func setupMutatedXThriftTimelineHarness(t *testing.T, curBottom1, curBottom2 string) (*xServiceTestHarness, *atomic.Int32) {
	t.Helper()
	const boundaryID = "1791257321273792002"

	h := newXServiceTestHarness(t, func(opts *Options) {
		opts.DisableBgWorkers = true
		opts.CacheQueuePacing = fastTestQueuePacing()
	})
	h.loginX(t)

	makeTweet := func(id, text string) string {
		return fmt.Sprintf(`{"__typename":"Tweet","rest_id":%q,"core":{"user_results":{"result":%s}},"legacy":{"id_str":%q,"user_id_str":%q,"created_at":"Fri May 17 00:10:00 +0000 2024","full_text":%q}}`,
			id,
			synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, h.xSrv.URL+"/xcdn/creator_avatar.png", "Bio", 1200),
			id, synthXCreatorRestID, text,
		)
	}

	var pagesHit atomic.Int32
	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		if !strings.HasSuffix(r.URL.Path, "/"+x.OpUserTweets) {
			return false
		}
		n := pagesHit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		cursorOut := curBottom1
		if n >= 2 {
			cursorOut = curBottom2
			if n > 2 {
				cursorOut = makeSynthXThriftBottomCursor(0x1D99AE547D7FF849-uint64(n), boundaryID)
			}
		}
		addInstr := `{"type":"TimelineAddEntries","entries":[` +
			synthXTweetEntry("tweet-"+boundaryID, makeTweet(boundaryID, "Boundary unrelated tweet")) + `,` +
			synthXCursorEntry(fmt.Sprintf("cursor-bottom-%d", n), "Bottom", cursorOut) +
			`]}`
		_, _ = w.Write([]byte(`{"data":{"user":{"result":{"__typename":"User","rest_id":"` + synthXCreatorRestID + `","timeline_v2":{"timeline":{"instructions":[` + addInstr + `]}}}}}}`))
		return true
	}
	h.mu.Unlock()
	return h, &pagesHit
}

// TestXSiteBackfillTimelineStopsOnMutatedThriftCursor verifies that siteBackfillJob
// uses canAdvanceQueuePageCursor via timelineMatchStep and terminates immediately on
// page 2 when X mutates the Thrift sort index while keeping the same anchor tweet ID.
func TestXSiteBackfillTimelineStopsOnMutatedThriftCursor(t *testing.T) {
	t.Parallel()
	const boundaryID = "1791257321273792002"
	curBottom1 := makeSynthXThriftBottomCursor(0x1D99AE547D7FF84C, boundaryID)
	curBottom2 := makeSynthXThriftBottomCursor(0x1D99AE547D7FF849, boundaryID)
	if curBottom1 == curBottom2 {
		t.Fatal("expected distinct raw Thrift cursor strings")
	}

	h, pagesHit := setupMutatedXThriftTimelineHarness(t, curBottom1, curBottom2)
	b := h.backend
	ctx := context.Background()

	// Two pending items with PubTs <= boundary tweet time so time cutoff does not fire,
	// and page count 2 < siteBackfillSubMaxZeroMatchPages so page cap does not fire.
	pending := []library.ItemMetadata{
		{ItemKey: "x:dynamic:1791257321273791001", Site: "x", RawID: "1791257321273791001", PubTs: time.Date(2024, 5, 16, 0, 0, 0, 0, time.UTC).Unix()},
		{ItemKey: "x:dynamic:1791257321273791002", Site: "x", RawID: "1791257321273791002", PubTs: time.Date(2024, 5, 16, 1, 0, 0, 0, time.UTC).Unix()},
	}

	job := &siteBackfillJob{}
	entry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:              "cq_x_backfill_stagnant",
			Site:            "x",
			User:            CacheQueueBackfillUser,
			List:            CacheQueueListSiteBackfill,
			Kind:            CacheQueueKindSiteBackfill,
			Status:          CacheQueueRunning,
			BackfillPhase:   backfillPhaseSubscribedTimeline,
			BackfillSubUIDs: []string{synthXCreatorRestID},
		},
		rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
		strategy: job,
	}
	env := &queueStepEnv{m: b.queue, siteID: site.X, entry: entry}

	b.queue.mu.Lock()
	out1 := job.stepSubscribedTimelineLocked(ctx, env, synthXCreatorRestID, pending)
	b.queue.mu.Unlock()
	if out1.kind != stepWait || entry.rec.BackfillSubIndex != 0 || entry.rec.BackfillSubCursor != curBottom1 {
		t.Fatalf("page 1 outcome=%+v subIndex=%d cursor=%q, want stepWait/0/%q",
			out1, entry.rec.BackfillSubIndex, entry.rec.BackfillSubCursor, curBottom1)
	}

	b.queue.mu.Lock()
	out2 := job.stepSubscribedTimelineLocked(ctx, env, synthXCreatorRestID, pending)
	b.queue.mu.Unlock()
	if out2.kind != stepWait {
		t.Fatalf("page 2 outcome kind = %v, want stepWait", out2.kind)
	}
	if entry.rec.BackfillSubIndex != 1 || entry.rec.BackfillSubCursor != "" {
		t.Fatalf("stagnant X Thrift cursor did not terminate siteBackfillJob UID scan: subIndex=%d cursor=%q",
			entry.rec.BackfillSubIndex, entry.rec.BackfillSubCursor)
	}
	if job.state.subPages != 0 || job.state.subZeroPages != 0 || job.state.subTotal != 0 {
		t.Fatalf("sub counters not reset after cursor guard stop: %+v", job.state)
	}
	if got := pagesHit.Load(); got != 2 {
		t.Fatalf("UserTweets pages fetched = %d, want 2", got)
	}
}

// TestXQualityRecheckTimelineStopsOnMutatedThriftCursor verifies that qualityRecheckJob
// uses canAdvanceQueuePageCursor via timelineMatchStep and terminates immediately on
// page 2 when X mutates the Thrift sort index while keeping the same anchor tweet ID.
func TestXQualityRecheckTimelineStopsOnMutatedThriftCursor(t *testing.T) {
	t.Parallel()
	const boundaryID = "1791257321273792002"
	curBottom1 := makeSynthXThriftBottomCursor(0x1D99AE547D7FF84C, boundaryID)
	curBottom2 := makeSynthXThriftBottomCursor(0x1D99AE547D7FF849, boundaryID)

	h, pagesHit := setupMutatedXThriftTimelineHarness(t, curBottom1, curBottom2)
	b := h.backend
	ctx := context.Background()

	// Two pending items so maxPagesForUID == delayedQualityTimelineMaxPages (> 2).
	pending := []library.ItemMetadata{
		{ItemKey: "x:dynamic:1791257321273791001", Site: "x", RawID: "1791257321273791001", PubTs: time.Date(2024, 5, 16, 0, 0, 0, 0, time.UTC).Unix()},
		{ItemKey: "x:dynamic:1791257321273791002", Site: "x", RawID: "1791257321273791002", PubTs: time.Date(2024, 5, 16, 1, 0, 0, 0, time.UTC).Unix()},
	}

	job := &qualityRecheckJob{}
	entry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:              "cq_x_recheck_stagnant",
			Site:            "x",
			User:            CacheQueueRecheckUser,
			List:            CacheQueueListQualityRecheck,
			Kind:            CacheQueueKindQualityRecheck,
			Origin:          CacheQueueOriginDelayedRecheck,
			Status:          CacheQueueRunning,
			BackfillPhase:   backfillPhaseSubscribedTimeline,
			BackfillSubUIDs: []string{synthXCreatorRestID},
		},
		rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
		strategy: job,
	}
	env := &queueStepEnv{m: b.queue, siteID: site.X, entry: entry}

	b.queue.mu.Lock()
	out1 := job.stepSubscribedTimelineLocked(ctx, env, synthXCreatorRestID, pending)
	b.queue.mu.Unlock()
	if out1.kind != stepWait || entry.rec.BackfillSubIndex != 0 || entry.rec.BackfillSubCursor != curBottom1 {
		t.Fatalf("page 1 outcome=%+v subIndex=%d cursor=%q, want stepWait/0/%q",
			out1, entry.rec.BackfillSubIndex, entry.rec.BackfillSubCursor, curBottom1)
	}

	b.queue.mu.Lock()
	out2 := job.stepSubscribedTimelineLocked(ctx, env, synthXCreatorRestID, pending)
	b.queue.mu.Unlock()
	if out2.kind != stepWait {
		t.Fatalf("page 2 outcome kind = %v, want stepWait", out2.kind)
	}
	if entry.rec.BackfillSubIndex != 1 || entry.rec.BackfillSubCursor != "" {
		t.Fatalf("stagnant X Thrift cursor did not terminate qualityRecheckJob UID scan: subIndex=%d cursor=%q",
			entry.rec.BackfillSubIndex, entry.rec.BackfillSubCursor)
	}
	if job.state.subPages != 0 || job.state.subZeroPages != 0 || job.state.subTotal != 0 {
		t.Fatalf("sub counters not reset after cursor guard stop: %+v", job.state)
	}
	if got := pagesHit.Load(); got != 2 {
		t.Fatalf("UserTweets pages fetched = %d, want 2", got)
	}
}

// TestTimelineMatchStepRoutesStorageAuthBackoffViaErrorOutcomeLocked verifies that
// qualityRecheckJob timeline fetches route all strategy ErrorPolicy actions through
// env.errorOutcomeLocked, including storage pauses previously bypassed by manual switches.
func TestTimelineMatchStepRoutesStorageAuthBackoffViaErrorOutcomeLocked(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueuePacing: fastTestQueuePacing(),
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	cases := []struct {
		name           string
		fetchErr       error
		wantKind       stepOutcomeKind
		wantPause      string
		wantSiteWide   bool
		wantErrKind    string
		wantSubAdvance bool
	}{
		{
			name:      "storage_pauses_entry",
			fetchErr:  &site.Error{Site: site.X, Kind: site.ErrKindStorage, Message: "disk full"},
			wantKind:  stepPause,
			wantPause: "storage",
		},
		{
			name:         "auth_pauses_site",
			fetchErr:     &site.Error{Site: site.X, Kind: site.ErrKindAuthRequired, Message: "expired"},
			wantKind:     stepPause,
			wantPause:    "auth_required",
			wantSiteWide: true,
		},
		{
			name:        "rate_limited_enters_backoff",
			fetchErr:    &site.Error{Site: site.X, Kind: site.ErrKindRateLimited, Message: "429"},
			wantKind:    stepBackoff,
			wantErrKind: site.ErrKindRateLimited,
		},
		{
			name:           "unavailable_skips_uid",
			fetchErr:       &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: "deleted"},
			wantKind:       stepWait,
			wantSubAdvance: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			job := &qualityRecheckJob{}
			entry := &cacheQueueEntry{
				rec: cacheQueueRecord{
					ID:              "cq_qr_err_" + tc.name,
					Site:            "x",
					User:            CacheQueueRecheckUser,
					List:            CacheQueueListQualityRecheck,
					Kind:            CacheQueueKindQualityRecheck,
					Status:          CacheQueueRunning,
					BackfillSubUIDs: []string{"10001"},
				},
				rt:       cacheQueueRuntime{seenKeys: map[string]bool{}},
				strategy: job,
			}
			env := &queueStepEnv{m: b.queue, siteID: site.X, entry: entry}
			step := timelineMatchStep[qualityRecheckMatchedItem]{
				strat:             job,
				buf:               &job.state,
				uid:               "10001",
				uidCands:          []library.ItemMetadata{{ItemKey: "x:dynamic:1", RawID: "1"}},
				activeTitlePrefix: "test · ",
				matchedSaveOp:     "test_matched",
				waitOutcome: func(reason string) stepOutcome {
					return stepOutcome{kind: stepWait, useSkippedPageDelay: true, waitReason: reason}
				},
				skipErrReason: "skip",
				fetchPage: func(context.Context, string, string, int, map[string]library.ItemMetadata) timelinePageFetchResult[qualityRecheckMatchedItem] {
					return timelinePageFetchResult[qualityRecheckMatchedItem]{err: tc.fetchErr}
				},
			}
			b.queue.mu.Lock()
			out := step.runLocked(context.Background(), env)
			b.queue.mu.Unlock()
			if out.kind != tc.wantKind {
				t.Fatalf("outcome kind = %v, want %v (out=%+v)", out.kind, tc.wantKind, out)
			}
			if tc.wantPause != "" && (out.pauseReason != tc.wantPause || out.siteWidePause != tc.wantSiteWide) {
				t.Fatalf("pause outcome = (reason=%q, siteWide=%v), want (%q, %v)",
					out.pauseReason, out.siteWidePause, tc.wantPause, tc.wantSiteWide)
			}
			if tc.wantErrKind != "" && out.errKind != tc.wantErrKind {
				t.Fatalf("backoff errKind = %q, want %q", out.errKind, tc.wantErrKind)
			}
			if tc.wantSubAdvance && entry.rec.BackfillSubIndex != 1 {
				t.Fatalf("BackfillSubIndex = %d, want 1", entry.rec.BackfillSubIndex)
			}
			if !tc.wantSubAdvance && entry.rec.BackfillSubIndex != 0 {
				t.Fatalf("BackfillSubIndex = %d, want 0 (must not skip UID on pause/backoff)", entry.rec.BackfillSubIndex)
			}
		})
	}
}

func TestActiveDownloadSummaryPausePrecedenceAndPauseEntryLocked(t *testing.T) {
	t.Parallel()

	// Precedence: app_closed > auth > backoff > storage > user > network > other.
	var s1 activeDownloadSummary
	s1.recordPause(activePauseOther, "custom", "other msg")
	s1.recordPause(activePauseNetwork, "network", "net timeout")
	s1.recordPause(activePauseUser, "user", "")
	s1.recordPause(activePauseStorage, "storage", "")
	s1.recordPause(activePauseStorage, "storage", "disk full")
	if s1.pauseKind != activePauseStorage || s1.pauseReason != "storage" || s1.pauseMsg != "disk full" {
		t.Fatalf("storage precedence mismatch: %+v", s1)
	}
	s1.recordPause(activePauseBackoff, site.ErrKindRateLimited, "")
	s1.recordPause(activePauseAuth, "auth_required", "")
	s1.recordPause(activePauseAppClosed, "app_closed", "")
	// Lower priority recorded later must not downgrade higher priority.
	s1.recordPause(activePauseNetwork, "network", "late net")
	if s1.pauseKind != activePauseAppClosed || s1.pauseReason != "app_closed" {
		t.Fatalf("app_closed precedence downgraded: %+v", s1)
	}

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	clk := newFakeQueueClock(now)
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clk,
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer func() { _ = b.Close() }()

	entry := &cacheQueueEntry{
		rec: cacheQueueRecord{
			ID:            "cq_pause_helper_test",
			Site:          "bilibili",
			User:          "1001",
			List:          "videos",
			Status:        CacheQueueRunning,
			NextRunAt:     now.Add(5 * time.Minute).Format(time.RFC3339),
			ActiveItemKey: "bilibili:video:BV1test0001",
			ActiveTitle:   "Active Video",
		},
		rt: cacheQueueRuntime{
			seenKeys:                   map[string]bool{},
			downloadNetworkRetries:     2,
			resumeNonUserDownloadsOnly: true,
		},
	}
	b.queue.mu.Lock()
	b.queue.tasks = []*cacheQueueEntry{entry}
	recKeepNext := b.queue.pauseEntryLocked(entry, "app_closed", "已暂停（应用关闭）", "pause_app_closed", pauseEntryOpts{
		keepNextRunAt:             true,
		resumePendingDownloads:    true,
		resetDownloadNetworkRetry: true,
	})
	b.queue.mu.Unlock()
	if recKeepNext.Status != CacheQueuePaused || recKeepNext.PauseReason != "app_closed" ||
		recKeepNext.NextRunAt == "" || !entry.rt.resumePendingDownloads || entry.rt.downloadNetworkRetries != 0 ||
		!entry.rt.resumeNonUserDownloadsOnly {
		t.Fatalf("pauseEntryLocked(app_closed) state mismatch: rec=%+v rt=%+v", recKeepNext, entry.rt)
	}

	b.queue.mu.Lock()
	recClear := b.queue.pauseEntryLocked(entry, "storage", "存储空间不足", "pause_storage_dl", pauseEntryOpts{
		clearActiveItem:           true,
		resumePendingDownloads:    true,
		clearResumeNonUserOnly:    true,
		resetDownloadNetworkRetry: true,
	})
	b.queue.mu.Unlock()
	if recClear.Status != CacheQueuePaused || recClear.PauseReason != "storage" ||
		recClear.NextRunAt != "" || recClear.ActiveItemKey != "" || recClear.ActiveTitle != "" ||
		entry.rt.resumeNonUserDownloadsOnly {
		t.Fatalf("pauseEntryLocked(storage) state mismatch: rec=%+v rt=%+v", recClear, entry.rt)
	}
}

func TestTimelinePageOlderThanPendingCutoff(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC).Unix()
	pending := map[string]library.ItemMetadata{
		"a": {RawID: "a", PubTs: base},
		"b": {RawID: "b", PubTs: base + 3600},
	}
	slack := 24 * time.Hour

	if timelinePageOlderThanPendingCutoff(pending, base-int64(slack/time.Second), slack) {
		t.Fatal("exact boundary timestamp must not trigger cutoff")
	}
	if !timelinePageOlderThanPendingCutoff(pending, base-int64(slack/time.Second)-1, slack) {
		t.Fatal("timestamp strictly older than minPendingPubTs-slack must trigger cutoff")
	}
	if timelinePageOlderThanPendingCutoff(pending, base-int64(slack/time.Second)-1, 0) {
		t.Fatal("zero slack must disable cutoff")
	}
	pendingMissingTs := map[string]library.ItemMetadata{
		"a": {RawID: "a", PubTs: base},
		"c": {RawID: "c", PubTs: 0},
	}
	if timelinePageOlderThanPendingCutoff(pendingMissingTs, base-int64(48*time.Hour/time.Second), slack) {
		t.Fatal("any pending item with PubTs<=0 must disable time cutoff")
	}
}
