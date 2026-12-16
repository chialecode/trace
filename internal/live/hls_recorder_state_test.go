package live

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"trace.invalid/trace/internal/site"
)

func TestClassifyPartOutcomeSingleSourceOfTruth(t *testing.T) {
	t.Parallel()

	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	maxLoss := 5 * time.Minute
	transientSchemaErr := &transientHLSSchemaError{
		err: &site.Error{Site: site.Bilibili, Kind: site.ErrKindSchemaChanged, Message: "直播媒体分片不完整"},
	}
	transientEdgeErr := wrapLiveEdgeBlockedError(&site.Error{
		Site: site.Bilibili, Kind: site.ErrKindBlocked, Message: "edge redirect blocked",
	})
	permBlockedErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindBlocked, Message: "付费直播间"}
	backoffErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindBackoff, Message: "站点退避"}
	netErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "连接重置"}

	t.Run("ctx_canceled_and_stopped_now", func(t *testing.T) {
		out := classifyPartOutcome(partLoopState{}, true, nil, true, false, t0, maxLoss)
		if out.action != partOutcomeStop || out.willContinue || out.stopReason != "" || out.reportStop || !out.nextState.hasRecordedMedia {
			t.Fatalf("unexpected ctx canceled outcome: %+v", out)
		}
		out = classifyPartOutcome(partLoopState{}, false, netErr, false, true, t0, maxLoss)
		if out.action != partOutcomeStop || out.willContinue || out.stopReason != "" || out.reportStop {
			t.Fatalf("unexpected stoppedNow outcome: %+v", out)
		}
	})

	t.Run("rollover_preserves_or_resets_state", func(t *testing.T) {
		prev := partLoopState{hasRecordedMedia: true, consecutiveTransientSchema: 2, lostAt: t0}
		out := classifyPartOutcome(prev, false, errSegmentRollover, false, false, t0.Add(time.Second), maxLoss)
		if out.action != partOutcomeRollover || !out.willContinue || out.nextState != prev {
			t.Fatalf("rollover without write should preserve state: got %+v", out)
		}
		out = classifyPartOutcome(prev, true, newSegmentRolloverError("staging_low_space"), false, false, t0.Add(time.Second), maxLoss)
		if out.action != partOutcomeRollover || !out.willContinue || out.nextState.consecutiveTransientSchema != 0 || !out.nextState.lostAt.IsZero() {
			t.Fatalf("rollover with write should reset counters: got %+v", out)
		}
	})

	t.Run("clean_eof_continues_without_setting_lostAt", func(t *testing.T) {
		out := classifyPartOutcome(partLoopState{}, false, nil, false, false, t0, maxLoss)
		if out.action != partOutcomeContinue || !out.willContinue || !out.nextState.lostAt.IsZero() {
			t.Fatalf("unexpected clean EOF outcome: %+v", out)
		}
	})

	t.Run("transient_hls_schema_requires_recorded_media_and_honors_budget", func(t *testing.T) {
		// Fatal on first part before any media has been recorded.
		out := classifyPartOutcome(partLoopState{}, false, transientSchemaErr, false, false, t0, maxLoss)
		if out.action != partOutcomeStop || out.willContinue || out.stopReason != site.ErrKindSchemaChanged || !out.reportStop {
			t.Fatalf("expected immediate fatal stop without recorded media, got %+v", out)
		}

		// Retries exactly maxConsecutiveTransientHLSSchemaRetries times after media was recorded.
		st := partLoopState{hasRecordedMedia: true}
		for i := 1; i <= maxConsecutiveTransientHLSSchemaRetries; i++ {
			out = classifyPartOutcome(st, false, transientSchemaErr, false, false, t0.Add(time.Duration(i)*time.Second), maxLoss)
			if out.action != partOutcomeContinue || !out.willContinue || out.nextState.consecutiveTransientSchema != i {
				t.Fatalf("retry %d: unexpected outcome %+v", i, out)
			}
			st = out.nextState
		}
		out = classifyPartOutcome(st, false, transientSchemaErr, false, false, t0.Add(10*time.Second), maxLoss)
		if out.action != partOutcomeStop || out.willContinue || out.stopReason != site.ErrKindSchemaChanged || !out.reportStop {
			t.Fatalf("expected fatal stop after exhausting transient schema retries, got %+v", out)
		}
	})

	t.Run("transient_edge_blocked_budget_and_reset_on_media_or_network", func(t *testing.T) {
		st := partLoopState{}
		for i := 1; i <= maxConsecutiveEdgeBlockedRetries; i++ {
			out := classifyPartOutcome(st, false, transientEdgeErr, false, false, t0.Add(time.Duration(i)*time.Second), maxLoss)
			if out.action != partOutcomeContinue || !out.willContinue || out.nextState.consecutiveEdgeBlocked != i {
				t.Fatalf("edge retry %d: unexpected outcome %+v", i, out)
			}
			st = out.nextState
		}
		// Exceeding budget stops fatally with blocked.
		fatal := classifyPartOutcome(st, false, transientEdgeErr, false, false, t0.Add(10*time.Second), maxLoss)
		if fatal.action != partOutcomeStop || fatal.willContinue || fatal.stopReason != site.ErrKindBlocked || !fatal.reportStop {
			t.Fatalf("expected fatal blocked stop after exhausting edge retries, got %+v", fatal)
		}
		// Generic network error resets transient counters while keeping lostAt.
		netOut := classifyPartOutcome(st, false, netErr, false, false, t0.Add(12*time.Second), maxLoss)
		if netOut.action != partOutcomeContinue || !netOut.willContinue || netOut.nextState.consecutiveEdgeBlocked != 0 || netOut.nextState.lostAt.IsZero() {
			t.Fatalf("expected network error to reset edge counter and keep lostAt, got %+v", netOut)
		}
	})

	t.Run("permanent_blocked_and_backoff_and_maxLoss_timeout", func(t *testing.T) {
		perm := classifyPartOutcome(partLoopState{hasRecordedMedia: true}, false, permBlockedErr, false, false, t0, maxLoss)
		if perm.action != partOutcomeStop || perm.willContinue || perm.stopReason != site.ErrKindBlocked || !perm.reportStop {
			t.Fatalf("permanent blocked should stop immediately: %+v", perm)
		}

		// Backoff retries until maxLoss, then stops with stream_timeout.
		st := partLoopState{hasRecordedMedia: true, consecutiveTransientSchema: 2, lostAt: t0}
		bo := classifyPartOutcome(st, false, backoffErr, false, false, t0.Add(2*time.Minute), maxLoss)
		if bo.action != partOutcomeContinue || !bo.willContinue || bo.nextState.consecutiveTransientSchema != 0 {
			t.Fatalf("backoff within maxLoss should continue and reset transient counters: %+v", bo)
		}
		boTimeout := classifyPartOutcome(bo.nextState, false, backoffErr, false, false, t0.Add(maxLoss), maxLoss)
		if boTimeout.action != partOutcomeStop || boTimeout.willContinue || boTimeout.stopReason != "stream_timeout" || boTimeout.reportStop {
			t.Fatalf("backoff at maxLoss should stop with stream_timeout: %+v", boTimeout)
		}

		// Retryable transient schema error that also hits maxLoss must agree on willContinue=false and stream_timeout.
		schemaTimeout := classifyPartOutcome(partLoopState{hasRecordedMedia: true, lostAt: t0}, false, transientSchemaErr, false, false, t0.Add(maxLoss), maxLoss)
		if schemaTimeout.action != partOutcomeStop || schemaTimeout.willContinue || schemaTimeout.stopReason != "stream_timeout" || schemaTimeout.reportStop {
			t.Fatalf("transient schema error at maxLoss must stop with stream_timeout and willContinue=false: %+v", schemaTimeout)
		}
	})
}

func TestIsStaleSequenceResetSharedRules(t *testing.T) {
	t.Parallel()

	var ids hlsSeqIdentities
	ids.remember(100, "https://cdn-a.example/live/seg-100.m4s?sig=1")
	ids.remember(101, "https://cdn-a.example/live/seg-101.m4s?sig=1")
	initURI := "https://cdn-a.example/live/init-1.m4s?sig=1"

	// Lagging replica with matching path (different host/query) is never a reset.
	replicaSegs := []m3u8Segment{{seq: 100, uri: "https://cdn-b.example/live/seg-100.m4s?sig=2", mapURI: "https://cdn-b.example/live/init-1.m4s?sig=2"}}
	if reset, verdict := isStaleSequenceReset(101, 100, &ids, replicaSegs, initURI, 5, true); reset || verdict != hlsStaleReplica {
		t.Fatalf("matching replica should not reset: reset=%v verdict=%s", reset, verdict)
	}

	// Different segment path for the same sequence is an immediate reset.
	resetSegs := []m3u8Segment{{seq: 100, uri: "https://cdn-b.example/live/new-seg-100.m4s?sig=2", mapURI: initURI}}
	if reset, verdict := isStaleSequenceReset(101, 100, &ids, resetSegs, initURI, 1, false); !reset || verdict != hlsStaleReset {
		t.Fatalf("mismatched segment path should reset immediately: reset=%v verdict=%s", reset, verdict)
	}

	// Unverified small lag only resets when allowUnverifiedThreshold && stalePolls >= 3.
	unverifiedSegs := []m3u8Segment{{seq: 98, uri: "https://cdn-a.example/live/seg-98.m4s", mapURI: initURI}}
	if reset, verdict := isStaleSequenceReset(101, 98, &ids, unverifiedSegs, initURI, 2, true); reset || verdict != hlsStaleUnverified {
		t.Fatalf("unverified lag below threshold should not reset: reset=%v verdict=%s", reset, verdict)
	}
	if reset, verdict := isStaleSequenceReset(101, 98, &ids, unverifiedSegs, initURI, 3, true); !reset || verdict != hlsStaleUnverified {
		t.Fatalf("unverified lag at threshold should reset: reset=%v verdict=%s", reset, verdict)
	}
	if reset, _ := isStaleSequenceReset(101, 98, &ids, unverifiedSegs, initURI, 3, false); reset {
		t.Fatal("unverified lag must not reset when allowUnverifiedThreshold is false")
	}

	// Large backward jump (> 10) always resets.
	if reset, _ := isStaleSequenceReset(101, 80, &ids, unverifiedSegs, initURI, 0, false); !reset {
		t.Fatal("backward jump > 10 should always reset")
	}
}

func TestHLSEvaluateSegmentOutcomeUnified(t *testing.T) {
	t.Parallel()

	mgr := &Manager{}
	sess := &recordSession{siteID: string(site.Bilibili), roomID: 12345}
	rec := &hlsSegmentRecorder{
		ctx:      t.Context(),
		m:        mgr,
		sess:     sess,
		partBase: "part-001.mp4.part",
	}

	err404 := &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, HTTPStatus: http.StatusNotFound, Message: "404"}
	err500 := &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, HTTPStatus: http.StatusInternalServerError, Message: "500"}

	// Zero-duration 404 skips and advances contiguous watermark.
	st := hlsSegmentState{seq: 10, hasSeq: true, skipped404Seq: -1, skippedZeroSeq: -1}
	out := rec.evaluateSegmentOutcome(&st, m3u8Segment{seq: 11, uri: "https://cdn.example/11.m4s", zeroDuration: true}, nil, err404, false, nil)
	if out.action != hlsSegmentSkip || st.seq != 11 || st.skippedZeroSeq != 11 {
		t.Fatalf("zero-duration 404 should skip and advance seq: out=%+v st=%+v", out, st)
	}

	// Regular 404 with allow404Skip=true skips first 2 and fails on 3rd.
	for i := int64(12); i <= 13; i++ {
		out = rec.evaluateSegmentOutcome(&st, m3u8Segment{seq: i, uri: "https://cdn.example/s.m4s"}, nil, err404, true, nil)
		if out.action != hlsSegmentSkip || st.skipped404Seq != i {
			t.Fatalf("404 #%d should skip: out=%+v st=%+v", i-11, out, st)
		}
	}
	out = rec.evaluateSegmentOutcome(&st, m3u8Segment{seq: 14, uri: "https://cdn.example/s.m4s"}, nil, err404, true, nil)
	if out.action != hlsSegmentFail || out.failReason != "segment_fetch" || !errors.Is(out.err, err404) {
		t.Fatalf("3rd consecutive 404 should fail: out=%+v", out)
	}

	// Regular 404 with allow404Skip=false fails immediately.
	st2 := hlsSegmentState{skipped404Seq: -1, skippedZeroSeq: -1}
	out = rec.evaluateSegmentOutcome(&st2, m3u8Segment{seq: 1, uri: "https://cdn.example/1.m4s"}, nil, err404, false, nil)
	if out.action != hlsSegmentFail || out.failReason != "segment_fetch" {
		t.Fatalf("disallowed 404 skip should fail immediately: out=%+v", out)
	}

	// Non-404 fails immediately.
	out = rec.evaluateSegmentOutcome(&st2, m3u8Segment{seq: 1, uri: "https://cdn.example/1.m4s"}, nil, err500, true, nil)
	if out.action != hlsSegmentFail || out.failReason != "segment_fetch" || !errors.Is(out.err, err500) {
		t.Fatalf("500 should fail immediately: out=%+v", out)
	}

	// Empty/invalid fragment: skips when zeroDuration, fails with transientHLSSchemaError otherwise.
	out = rec.evaluateSegmentOutcome(&st, m3u8Segment{seq: 12, uri: "https://cdn.example/12.m4s", zeroDuration: true}, []byte("bad"), nil, true, nil)
	if out.action != hlsSegmentSkip || st.consecutive404 != 0 || st.skipped404Seq != -1 {
		t.Fatalf("zero-duration invalid fragment should skip and reset 404 state: out=%+v st=%+v", out, st)
	}
	out = rec.evaluateSegmentOutcome(&st, m3u8Segment{seq: 15, uri: "https://cdn.example/15.m4s"}, []byte("bad"), nil, true, nil)
	if out.action != hlsSegmentFail || out.failReason != "invalid_fragment" || !isTransientHLSSchemaError(out.err) {
		t.Fatalf("invalid fragment should fail with transientHLSSchemaError: out=%+v", out)
	}
}
