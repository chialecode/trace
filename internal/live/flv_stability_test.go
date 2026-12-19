package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

type countingPartTarget struct {
	buf   bytes.Buffer
	syncs atomic.Int32
}

func (c *countingPartTarget) Write(p []byte) (int, error) {
	return c.buf.Write(p)
}

func (c *countingPartTarget) Sync() error {
	c.syncs.Add(1)
	return nil
}

func TestFLVRollingSlowDetectorThresholdsRecoveryAndRollover(t *testing.T) {
	t.Parallel()
	baseTime := time.Date(2026, 12, 3, 0, 0, 0, 0, time.UTC)

	newDetectorHarness := func() (*Manager, *recordSession) {
		mgr := &Manager{}
		sess := &recordSession{
			siteID:    string(site.Douyin),
			roomIDStr: "7400000000000009901",
			slow:      newSlowDetector(),
			itemMeta: library.ItemMetadata{
				Live: &library.LiveRecordingInfo{},
			},
		}
		return mgr, sess
	}

	t.Run("NormalRealTimeAndJitterDoNotFalseTrigger", func(t *testing.T) {
		mgr, sess := newDetectorHarness()
		cur := baseTime
		// 60 seconds of steady 0.90x slight drift -> must never false-trigger (< 0.80 required).
		for i := 0; i < 60; i++ {
			next := cur.Add(1 * time.Second)
			mgr.observeFLVTransferSpeed(sess, cur, next, 500_000, 0.90, "part-001.mp4.part")
			cur = next
		}
		// 40 seconds of alternating 0.75x / 1.05x GOP pacing jitter (mean 0.90x) -> must never false-trigger.
		for i := 0; i < 40; i++ {
			dur := 0.75
			if i%2 == 1 {
				dur = 1.05
			}
			next := cur.Add(1 * time.Second)
			mgr.observeFLVTransferSpeed(sess, cur, next, 500_000, dur, "part-001.mp4.part")
			cur = next
		}
		if len(sess.incidents) != 0 {
			t.Fatalf("expected 0 slow incidents for 0.90x drift & GOP jitter, got %+v", sess.incidents)
		}
	})

	t.Run("BriefStallFollowedByNormalSpeedDoesNotTrigger", func(t *testing.T) {
		mgr, sess := newDetectorHarness()
		cur := baseTime
		// Single 8s TCP stall (1s media over 8s wall = 0.125x), then 30s of healthy 1.0x.
		mgr.observeFLVTransferSpeed(sess, cur, cur.Add(8*time.Second), 500_000, 1.0, "part-001.mp4.part")
		cur = cur.Add(8 * time.Second)
		for i := 0; i < 30; i++ {
			next := cur.Add(1 * time.Second)
			mgr.observeFLVTransferSpeed(sess, cur, next, 500_000, 1.0, "part-001.mp4.part")
			cur = next
		}
		if len(sess.incidents) != 0 {
			t.Fatalf("expected 0 slow incidents after 8s stall + healthy recovery, got %+v", sess.incidents)
		}
	})

	t.Run("SustainedLagTriggersAt30sAndClosesAccuratelyOnRecovery", func(t *testing.T) {
		mgr, sess := newDetectorHarness()
		cur := baseTime
		// 60s of sustained lag (~0.67x) with occasional 0.85x GOP burst inside so cumulative stays < 0.80.
		for i := 0; i < 30; i++ {
			wall := 2 * time.Second
			media := 1.30 // 0.65x
			if i%5 == 2 {
				media = 1.70 // 0.85x single-GOP burst
			}
			next := cur.Add(wall)
			mgr.observeFLVTransferSpeed(sess, cur, next, 600_000, media, "part-001.mp4.part")
			cur = next
		}
		if len(sess.incidents) != 1 || sess.incidents[0].Kind != library.LiveIncidentSlow {
			t.Fatalf("expected 1 slow incident after 60s sustained lag, got %+v", sess.incidents)
		}
		if sess.incidents[0].DurationSec < 58 || sess.incidents[0].DurationSec > 61 {
			t.Fatalf("slow DurationSec = %.1f, want ~60s", sess.incidents[0].DurationSec)
		}
		if !sess.lastPartSawSlow {
			t.Fatal("expected lastPartSawSlow=true during sustained slow episode")
		}

		// Now recover to 1.0x for 15s: incident must close at ~60s without charging the 15s recovery tail.
		for i := 0; i < 15; i++ {
			next := cur.Add(1 * time.Second)
			mgr.observeFLVTransferSpeed(sess, cur, next, 500_000, 1.0, "part-001.mp4.part")
			cur = next
		}
		if sess.slow.activeIdx != -1 {
			t.Fatalf("expected slow detector closed after 15s recovery, activeIdx=%d", sess.slow.activeIdx)
		}
		if sess.incidents[0].DurationSec < 58 || sess.incidents[0].DurationSec > 61 {
			t.Fatalf("after recovery, slow DurationSec = %.1f, want ~60s (recovery tail must not inflate duration)", sess.incidents[0].DurationSec)
		}
	})

	t.Run("RolloverResetsSlowDetectorAcrossParts", func(t *testing.T) {
		mgr, sess := newDetectorHarness()
		cur := baseTime
		// 20s of slow (< 30s threshold) before rollover.
		for i := 0; i < 10; i++ {
			next := cur.Add(2 * time.Second)
			mgr.observeFLVTransferSpeed(sess, cur, next, 400_000, 1.0, "part-001.mp4.part")
			cur = next
		}
		if len(sess.incidents) != 0 {
			t.Fatalf("expected 0 incidents before 30s threshold, got %+v", sess.incidents)
		}
		// Rollover resets slow detector cleanly.
		mgr.closeSessionSlowIncident(sess, cur)
		if !sess.slow.slowSince.IsZero() || sess.slow.flvEpisodeWall != 0 {
			t.Fatalf("expected slowDetector reset after rollover, got %+v", sess.slow)
		}
		// Another 20s of slow in part-002 must start fresh (not combine to 40s!).
		for i := 0; i < 10; i++ {
			next := cur.Add(2 * time.Second)
			mgr.observeFLVTransferSpeed(sess, cur, next, 400_000, 1.0, "part-002.mp4.part")
			cur = next
		}
		if len(sess.incidents) != 0 {
			t.Fatalf("expected rollover to isolate slow windows across parts, got %+v", sess.incidents)
		}
	})
}

func TestFLVFsyncThrottledAndExcludedFromSlowDetection(t *testing.T) {
	t.Run("RemuxWritePartDoesNotSyncPerFragment", func(t *testing.T) {
		flvBytes := buildSyntheticFLVBytes(t, "avc", 180) // ~6s -> multiple GOP fragments
		target := &countingPartTarget{}
		var checkpoints int
		remuxer := NewFLVRemuxer(bytes.NewReader(flvBytes), FLVRemuxOptions{})
		cp, err := remuxer.WritePart(context.Background(), target, func(FLVCheckpoint) error {
			checkpoints++
			return nil
		})
		if err != nil {
			t.Fatalf("WritePart: %v", err)
		}
		if checkpoints < 3 || cp.BytesWritten <= 0 {
			t.Fatalf("expected >=3 GOP checkpoints, got checkpoints=%d cp=%+v", checkpoints, cp)
		}
		if got := target.syncs.Load(); got != 0 {
			t.Fatalf("WritePart called target.Sync() %d times; expected 0 (caller throttles fsync)", got)
		}
	})

	t.Run("RecordFLVPartThrottlesFsyncAndExcludesSyncLatency", func(t *testing.T) {
		// 10s of AVC video (~10 GOP fragments) with cpInterval=5s.
		flvBytes := buildSyntheticFLVBytes(t, "avc", 300)
		var (
			streamWrote   = make(chan struct{})
			streamOnce    sync.Once
			syncEntered   = make(chan struct{})
			syncEnterOnce sync.Once
			releaseSync   = make(chan struct{})
		)
		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/live.flv" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(flvBytes)
			streamOnce.Do(func() { close(streamWrote) })
		}))

		clock := newFakeAdvanceClock(time.Date(2026, 12, 3, 1, 0, 0, 0, time.UTC))
		mgr.SetNowFunc(clock.Now)
		mgr.checkpointInterval = 5 * time.Second

		var logMu sync.Mutex
		var logs []string
		mgr.SetLogFunc(func(level, msg string) {
			logMu.Lock()
			logs = append(logs, level+": "+msg)
			logMu.Unlock()
		})
		origSlowIO := slowLiveIOThreshold
		slowLiveIOThreshold = 5 * time.Millisecond
		t.Cleanup(func() { slowLiveIOThreshold = origSlowIO })

		var syncCalls atomic.Int32
		mgr.flvSyncFunc = func(target PartTarget) error {
			syncCalls.Add(1)
			syncEnterOnce.Do(func() {
				close(syncEntered)
				// Stay blocked until the FLV TCP loop has consumed the entire stream,
				// proving slow HDD fsync is decoupled from HTTP-FLV ingestion.
				select {
				case <-releaseSync:
				case <-time.After(3 * time.Second):
				}
			})
			// Real >5ms pause for slow_io: op=flv_fsync telemetry.
			time.Sleep(10 * time.Millisecond)
			return target.Sync()
		}

		// Release the blocked fsync once both fsync started and the server finished sending all 10 GOPs.
		go func() {
			select {
			case <-syncEntered:
			case <-time.After(3 * time.Second):
				close(releaseSync)
				return
			}
			select {
			case <-streamWrote:
			case <-time.After(3 * time.Second):
			}
			close(releaseSync)
		}()

		sess := regressionLiveSession(t, lib)
		spec := site.BilibiliLiveTransport(true)
		var conn *activeFLVConn
		defer func() {
			if conn != nil {
				_ = conn.Close()
			}
		}()

		partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
		written, err := mgr.recordFLVPartWithTransport(context.Background(), sess, spec, []string{base + "/live.flv"}, &conn, partPath)
		if err != nil || written <= 0 {
			t.Fatalf("recordFLVPartWithTransport: written=%d err=%v", written, err)
		}
		// Verify sync happened, logged slow_io: op=flv_fsync, and never triggered any false slow incident!
		if got := syncCalls.Load(); got == 0 {
			t.Fatal("expected at least 1 throttled fsync call")
		}
		for _, inc := range sess.incidents {
			if inc.Kind == library.LiveIncidentSlow {
				t.Fatalf("fsync latency caused false slow incident: %+v", inc)
			}
		}
		logMu.Lock()
		allLogs := strings.Join(logs, "\n")
		logMu.Unlock()
		if !strings.Contains(allLogs, "live slow_io: op=flv_fsync") {
			t.Fatalf("expected slow_io log for slow flv_fsync, got:\n%s", allLogs)
		}

		// Second sub-check: with clock NOT advancing across 10 GOPs within <5s cpInterval,
		// fsync must be throttled to <= 2 calls (first fragment + part exit), NOT 10!
		syncCalls.Store(0)
		mgr.flvSyncFunc = func(target PartTarget) error {
			syncCalls.Add(1)
			return target.Sync()
		}
		if conn != nil {
			_ = conn.Close()
			conn = nil
		}
		partPath2 := filepath.Join(sess.itemDir, "part-002.mp4.part")
		written2, err := mgr.recordFLVPartWithTransport(context.Background(), sess, spec, []string{base + "/live.flv"}, &conn, partPath2)
		if err != nil || written2 <= 0 {
			t.Fatalf("recordFLVPartWithTransport part-002: written=%d err=%v", written2, err)
		}
		if got := syncCalls.Load(); got > 2 {
			t.Fatalf("expected fsync throttled to <=2 calls within 5s cpInterval across 10 GOPs, got %d", got)
		}
	})
}

func TestReconnectBackoffPersistsAcrossEmptyConnectsAndResetsOnMedia(t *testing.T) {
	t.Parallel()
	// Direct schedule verification up to 15s cap.
	wantSchedule := []time.Duration{
		500 * time.Millisecond,
		2 * time.Second,
		4 * time.Second,
		6 * time.Second,
		10 * time.Second,
		15 * time.Second,
		15 * time.Second,
	}
	for i, want := range wantSchedule {
		if got := reconnectBackoffDelay(i, 15*time.Second); got != want {
			t.Fatalf("attempt %d: reconnectBackoffDelay = %v, want %v", i, got, want)
		}
	}

	const (
		secUID = "MS4wLjABAAAA_backoff_persist_01"
		roomID = "7400000000000008101"
	)
	avcFLV := buildSyntheticFLVBytes(t, "avc", 45)
	mux := http.NewServeMux()
	mux.HandleFunc("/live/ok.flv", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write(avcFLV)
	})
	mux.HandleFunc("/live/empty.flv", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream edge timeout", http.StatusServiceUnavailable)
	})

	mgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
	mgr.reconnectWait = 15 * time.Second

	var sleepMu sync.Mutex
	var sleeps []time.Duration
	mgr.reconnectSleepFunc = func(ctx context.Context, d time.Duration) bool {
		sleepMu.Lock()
		sleeps = append(sleeps, d)
		sleepMu.Unlock()
		return ctx.Err() == nil
	}

	provider := newFakeDouyinLiveProvider()
	mgr.RegisterSiteProvider(provider)
	transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

	// Stream sequence:
	// call 1 (initial): ok.flv (writes media -> part-001)
	// calls 2..7 (6 consecutive empty connects, room still reports live): empty.flv (0 bytes!)
	// call 8: ok.flv (writes media -> part-002 -> resets attempt back to 0!)
	// call 9: empty.flv (first reconnect after media must use 500ms!)
	// status call >= 10: offline -> ended
	provider.statusFn = func(uid, cachedWebRID string, call int) (site.LiveStatus, error) {
		st := site.LiveStateLive
		if call >= 10 {
			st = site.LiveStateOffline
		}
		return site.LiveStatus{
			Site: site.Douyin, AccountUID: uid, WebRID: "8101", RoomID: roomID,
			Status: st, Title: "退避计数测试", Uname: "合成测试主播", LiveSince: 1700300000,
		}, nil
	}
	provider.streamFn = func(uid, roomOrWebRID string, _ []string, call int) (site.LiveStreamPlan, error) {
		path := "/live/empty.flv"
		if call == 1 || call == 8 {
			path = "/live/ok.flv"
		}
		return site.LiveStreamPlan{
			Site: site.Douyin, AccountUID: uid, WebRID: "8101", RoomID: roomID,
			Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
			Format: "flv", Codec: "avc", QualityName: "原画",
			URLs: []string{srv.URL + path}, Media: transport,
		}, nil
	}

	if _, err := mgr.StartDouyinRecording(context.Background(), secUID, "8101"); err != nil {
		t.Fatalf("StartDouyinRecording: %v", err)
	}
	done := waitUntilRoomIdle(t, mgr, "douyin:live:"+roomID, 6*time.Second)
	if done.StopReason != "ended" || done.RecordSegments != 2 {
		t.Fatalf("unexpected final room state: %+v", done)
	}

	sleepMu.Lock()
	gotSleeps := append([]time.Duration(nil), sleeps...)
	sleepMu.Unlock()

	// After part-001 (call 1) ends: reconnects for calls 2..8 = 7 sleeps (500ms, 2s, 4s, 6s, 10s, 15s, 15s).
	// After part-002 (call 8) writes media: reconnectAttempt resets to 0 -> call 9 reconnect waits 500ms,
	// then call 9 fails (empty.flv) -> call 10 reconnect waits 2s and discovers room offline!
	wantSleeps := []time.Duration{
		500 * time.Millisecond,
		2 * time.Second,
		4 * time.Second,
		6 * time.Second,
		10 * time.Second,
		15 * time.Second,
		15 * time.Second,
		500 * time.Millisecond,
		2 * time.Second,
	}
	if len(gotSleeps) != len(wantSleeps) {
		t.Fatalf("sleeps = %v (len=%d), want %v (len=%d)", gotSleeps, len(gotSleeps), wantSleeps, len(wantSleeps))
	}
	for i := range wantSleeps {
		if gotSleeps[i] != wantSleeps[i] {
			t.Fatalf("sleep[%d] = %v, want %v (all=%v)", i, gotSleeps[i], wantSleeps[i], gotSleeps)
		}
	}
}

func TestActiveLiveRecordingSurvivesTransientErrKindBackoff(t *testing.T) {
	t.Parallel()
	const secUID = "MS4wLjABAAAA_backoff_survive_01"
	avcFLV := buildSyntheticFLVBytes(t, "avc", 45)
	mux := http.NewServeMux()
	mux.HandleFunc("/live/stream.flv", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write(avcFLV)
	})

	t.Run("TransientBackoffDuringReconnectResumesCleanly", func(t *testing.T) {
		const roomID = "7400000000000008201"
		mgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
		var logMu sync.Mutex
		var logs []string
		mgr.SetLogFunc(func(level, msg string) {
			logMu.Lock()
			logs = append(logs, level+": "+msg)
			logMu.Unlock()
		})
		mgr.reconnectSleepFunc = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		provider := newFakeDouyinLiveProvider()
		mgr.RegisterSiteProvider(provider)
		transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

		provider.statusFn = func(uid, _ string, call int) (site.LiveStatus, error) {
			switch {
			case call == 1:
				return site.LiveStatus{
					Site: site.Douyin, AccountUID: uid, WebRID: "8201", RoomID: roomID,
					Status: site.LiveStateLive, Title: "退避恢复测试", Uname: "合成测试主播", LiveSince: 1700310000,
				}, nil
			case call >= 2 && call <= 4:
				return site.LiveStatus{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindBackoff, Message: "站点正处于风控退避期"}
			case call == 5:
				return site.LiveStatus{
					Site: site.Douyin, AccountUID: uid, WebRID: "8201", RoomID: roomID,
					Status: site.LiveStateLive, Title: "退避恢复测试", Uname: "合成测试主播", LiveSince: 1700310000,
				}, nil
			default:
				return site.LiveStatus{
					Site: site.Douyin, AccountUID: uid, WebRID: "8201", RoomID: roomID,
					Status: site.LiveStateOffline, Title: "退避恢复测试", Uname: "合成测试主播", LiveSince: 1700310000,
				}, nil
			}
		}
		provider.streamFn = func(uid, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
			return site.LiveStreamPlan{
				Site: site.Douyin, AccountUID: uid, WebRID: "8201", RoomID: roomID,
				Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
				Format: "flv", Codec: "avc", QualityName: "原画",
				URLs: []string{srv.URL + "/live/stream.flv"}, Media: transport,
			}, nil
		}

		if _, err := mgr.StartDouyinRecording(context.Background(), secUID, "8201"); err != nil {
			t.Fatalf("StartDouyinRecording: %v", err)
		}
		done := waitUntilRoomIdle(t, mgr, "douyin:live:"+roomID, 6*time.Second)
		if done.StopReason != "ended" || done.RecordSegments != 2 {
			t.Fatalf("expected active recording to survive ErrKindBackoff and finish 2 parts, got %+v", done)
		}
		provider.mu.Lock()
		reportedCount := len(provider.reported)
		provider.mu.Unlock()
		if reportedCount != 0 {
			t.Fatalf("expected 0 ReportAutomaticError calls on transient backoff, got %d", reportedCount)
		}
		logMu.Lock()
		allLogs := strings.Join(logs, "\n")
		logMu.Unlock()
		if !strings.Contains(allLogs, "live reconnect deferred:") || !strings.Contains(allLogs, "kind=backoff") {
			t.Fatalf("expected deferred backoff log line, got:\n%s", allLogs)
		}
	})

	t.Run("AuthRequiredAndRiskControlStillStopImmediately", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			roomID string
			webRID string
			kind   string
		}{
			{name: "AuthRequired", roomID: "7400000000000008202", webRID: "8202", kind: site.ErrKindAuthRequired},
			{name: "RiskControl", roomID: "7400000000000008203", webRID: "8203", kind: site.ErrKindRiskControl},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
				mgr.reconnectSleepFunc = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }
				provider := newFakeDouyinLiveProvider()
				mgr.RegisterSiteProvider(provider)
				transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

				provider.statusFn = func(uid, _ string, call int) (site.LiveStatus, error) {
					if call == 1 {
						return site.LiveStatus{
							Site: site.Douyin, AccountUID: uid, WebRID: tc.webRID, RoomID: tc.roomID,
							Status: site.LiveStateLive, Title: "致命停止测试", Uname: "合成测试主播", LiveSince: 1700310100,
						}, nil
					}
					return site.LiveStatus{}, &site.Error{Site: site.Douyin, Kind: tc.kind, Message: "触发停止"}
				}
				provider.streamFn = func(uid, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
					return site.LiveStreamPlan{
						Site: site.Douyin, AccountUID: uid, WebRID: tc.webRID, RoomID: tc.roomID,
						Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
						Format: "flv", Codec: "avc", QualityName: "原画",
						URLs: []string{srv.URL + "/live/stream.flv"}, Media: transport,
					}, nil
				}

				if _, err := mgr.StartDouyinRecording(context.Background(), secUID, tc.webRID); err != nil {
					t.Fatalf("StartDouyinRecording: %v", err)
				}
				done := waitUntilRoomIdle(t, mgr, "douyin:live:"+tc.roomID, 6*time.Second)
				if done.StopReason != tc.kind {
					t.Fatalf("StopReason = %q, want %q", done.StopReason, tc.kind)
				}
				provider.mu.Lock()
				reported := len(provider.reported)
				provider.mu.Unlock()
				if reported != 1 {
					t.Fatalf("expected 1 ReportAutomaticError call for %s, got %d", tc.kind, reported)
				}
			})
		}
	})

	t.Run("PersistentBackoffStopsAtMaxStreamLoss", func(t *testing.T) {
		const roomID = "7400000000000008204"
		mgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
		clock := newFakeAdvanceClock(time.Date(2026, 12, 3, 2, 0, 0, 0, time.UTC))
		mgr.SetNowFunc(clock.Now)
		mgr.maxStreamLossDur = 5 * time.Minute
		mgr.reconnectSleepFunc = func(ctx context.Context, _ time.Duration) bool {
			clock.Advance(2 * time.Minute)
			return ctx.Err() == nil
		}

		provider := newFakeDouyinLiveProvider()
		mgr.RegisterSiteProvider(provider)
		transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

		provider.statusFn = func(uid, _ string, call int) (site.LiveStatus, error) {
			if call == 1 {
				return site.LiveStatus{
					Site: site.Douyin, AccountUID: uid, WebRID: "8204", RoomID: roomID,
					Status: site.LiveStateLive, Title: "持续退避超时测试", Uname: "合成测试主播", LiveSince: 1700310200,
				}, nil
			}
			return site.LiveStatus{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindBackoff, Message: "持续退避"}
		}
		provider.streamFn = func(uid, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
			return site.LiveStreamPlan{
				Site: site.Douyin, AccountUID: uid, WebRID: "8204", RoomID: roomID,
				Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
				Format: "flv", Codec: "avc", QualityName: "原画",
				URLs: []string{srv.URL + "/live/stream.flv"}, Media: transport,
			}, nil
		}

		if _, err := mgr.StartDouyinRecording(context.Background(), secUID, "8204"); err != nil {
			t.Fatalf("StartDouyinRecording: %v", err)
		}
		done := waitUntilRoomIdle(t, mgr, "douyin:live:"+roomID, 6*time.Second)
		if done.StopReason != "stream_timeout" {
			t.Fatalf("StopReason = %q, want stream_timeout", done.StopReason)
		}
	})
}

func TestFLVTransportFailoverContentTypeTimeoutsAndCleanEOFHostSwitch(t *testing.T) {
	t.Run("FLVTransportDisablesHTTP2", func(t *testing.T) {
		_, tr := newFLVTransportClientWithTransport(site.DouyinLiveTransport("Mozilla/5.0 Test", true), 6*time.Second)
		if tr.ForceAttemptHTTP2 {
			t.Fatal("expected ForceAttemptHTTP2=false on HTTP-FLV transport")
		}
		if tr.TLSNextProto == nil || len(tr.TLSNextProto) != 0 {
			t.Fatalf("expected non-nil empty TLSNextProto to force HTTP/1.1, got %v", tr.TLSNextProto)
		}
	})

	t.Run("CandidateTimeoutScheduleAndFastFailover", func(t *testing.T) {
		if got := flvCandidateConnectTimeout(0, 1); got != defaultFLVConnectTimeout {
			t.Fatalf("single candidate timeout = %v, want %v", got, defaultFLVConnectTimeout)
		}
		if got := flvCandidateConnectTimeout(0, 3); got != defaultFLVMultiConnectTimeout {
			t.Fatalf("non-final candidate timeout = %v, want %v", got, defaultFLVMultiConnectTimeout)
		}
		if got := flvCandidateConnectTimeout(2, 3); got != defaultFLVConnectTimeout {
			t.Fatalf("final candidate timeout = %v, want %v", got, defaultFLVConnectTimeout)
		}

		origConnect, origMulti := flvConnectTimeout, flvMultiConnectTimeout
		flvMultiConnectTimeout = 100 * time.Millisecond
		flvConnectTimeout = 600 * time.Millisecond
		t.Cleanup(func() {
			flvConnectTimeout = origConnect
			flvMultiConnectTimeout = origMulti
		})

		unblockSlow := make(chan struct{})
		t.Cleanup(func() { close(unblockSlow) })
		mux := http.NewServeMux()
		mux.HandleFunc("/slow-edge.flv", func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-unblockSlow:
			case <-r.Context().Done():
			}
		})
		mux.HandleFunc("/fast-edge.flv", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("FLV"))
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		var failed []string
		start := time.Now()
		rc, opened, err := openHTTPFLVStreamWithCallback(
			context.Background(),
			site.DouyinLiveTransport("Mozilla/5.0 Test", true),
			[]string{srv.URL + "/slow-edge.flv", srv.URL + "/fast-edge.flv"},
			2*time.Second,
			func(u string) { failed = append(failed, u) },
		)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("openHTTPFLVStreamWithCallback: %v", err)
		}
		_ = rc.Close()
		if !strings.HasSuffix(opened, "/fast-edge.flv") {
			t.Fatalf("opened = %q, want /fast-edge.flv", opened)
		}
		if len(failed) != 1 || !strings.HasSuffix(failed[0], "/slow-edge.flv") {
			t.Fatalf("failed = %v, want [/slow-edge.flv]", failed)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("expected fast failover using multi-candidate timeout, took %v", elapsed)
		}
	})

	t.Run("NonFLVContentTypeFallsBackToRemainingURLs", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/html-edge.flv", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>error</html>"))
		})
		mux.HandleFunc("/good-edge.flv", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("FLV"))
		})
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)

		spec := site.DouyinLiveTransport("Mozilla/5.0 Test", true)
		var failed []string
		rc, opened, err := openHTTPFLVStreamWithCallback(
			context.Background(),
			spec,
			[]string{srv.URL + "/html-edge.flv", srv.URL + "/good-edge.flv"},
			2*time.Second,
			func(u string) { failed = append(failed, u) },
		)
		if err != nil {
			t.Fatalf("expected fallback to /good-edge.flv, got err=%v", err)
		}
		_ = rc.Close()
		if !strings.HasSuffix(opened, "/good-edge.flv") || len(failed) != 1 {
			t.Fatalf("opened=%q failed=%v, want /good-edge.flv and 1 failed URL", opened, failed)
		}

		// When all candidates return non-FLV Content-Type, still fail with ErrKindSchemaChanged.
		_, _, err = openHTTPFLVStreamWithCallback(
			context.Background(),
			spec,
			[]string{srv.URL + "/html-edge.flv"},
			2*time.Second,
			nil,
		)
		if !site.IsKind(err, site.ErrKindSchemaChanged) {
			t.Fatalf("all bad Content-Type err = %v, want ErrKindSchemaChanged", err)
		}
	})

	t.Run("ShortCleanEOFDeprioritizesEdgeOnReconnectWhileLongHealthyPartDoesNot", func(t *testing.T) {
		const (
			secUID = "MS4wLjABAAAA_eof_host_switch_01"
			roomID = "7400000000000008301"
		)
		avcFLV := buildSyntheticFLVBytes(t, "avc", 45) // ~1.5s short part
		var edgeAHits, edgeBHits atomic.Int32

		mux := http.NewServeMux()
		mux.HandleFunc("/edge-a.flv", func(w http.ResponseWriter, r *http.Request) {
			edgeAHits.Add(1)
			w.Header().Set("Content-Type", "video/x-flv")
			_, _ = w.Write(avcFLV)
		})
		mux.HandleFunc("/edge-b.flv", func(w http.ResponseWriter, r *http.Request) {
			edgeBHits.Add(1)
			w.Header().Set("Content-Type", "video/x-flv")
			_, _ = w.Write(avcFLV)
		})

		mgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
		mgr.reconnectSleepFunc = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		// Use two distinct hostnames resolving to the same loopback test server: 127.0.0.1 and localhost.
		parsed, err := url.Parse(srv.URL)
		testutil.NoError(t, err)
		edgeAURL := fmt.Sprintf("http://127.0.0.1:%s/edge-a.flv", parsed.Port())
		edgeBURL := fmt.Sprintf("http://localhost:%s/edge-b.flv", parsed.Port())

		provider := newFakeDouyinLiveProvider()
		mgr.RegisterSiteProvider(provider)
		transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

		provider.statusFn = func(uid, _ string, call int) (site.LiveStatus, error) {
			st := site.LiveStateLive
			if call >= 3 {
				st = site.LiveStateOffline
			}
			return site.LiveStatus{
				Site: site.Douyin, AccountUID: uid, WebRID: "8301", RoomID: roomID,
				Status: st, Title: "短断流切节点测试", Uname: "合成测试主播", LiveSince: 1700320000,
			}, nil
		}
		provider.streamFn = func(uid, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
			// API always returns edge-a first, edge-b second.
			return site.LiveStreamPlan{
				Site: site.Douyin, AccountUID: uid, WebRID: "8301", RoomID: roomID,
				Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
				Format: "flv", Codec: "avc", QualityName: "原画",
				URLs: []string{edgeAURL, edgeBURL}, Media: transport,
			}, nil
		}

		if _, err := mgr.StartDouyinRecording(context.Background(), secUID, "8301"); err != nil {
			t.Fatalf("StartDouyinRecording: %v", err)
		}
		done := waitUntilRoomIdle(t, mgr, "douyin:live:"+roomID, 6*time.Second)
		if done.StopReason != "ended" || done.RecordSegments != 2 {
			t.Fatalf("unexpected final state: %+v", done)
		}
		if edgeAHits.Load() != 1 || edgeBHits.Load() != 1 {
			t.Fatalf("expected short clean EOF on edge-a to switch reconnect to edge-b, got edgeA=%d edgeB=%d", edgeAHits.Load(), edgeBHits.Load())
		}

		// Now verify a long healthy part (>= 30s wall duration, no slow) does NOT deprioritize edge-a.
		const longRoomID = "7400000000000008302"
		var longEdgeAHits, longEdgeBHits atomic.Int32
		clock := newFakeAdvanceClock(time.Date(2026, 12, 3, 3, 0, 0, 0, time.UTC))

		muxLong := http.NewServeMux()
		muxLong.HandleFunc("/edge-a.flv", func(w http.ResponseWriter, r *http.Request) {
			longEdgeAHits.Add(1)
			w.Header().Set("Content-Type", "video/x-flv")
			_, _ = w.Write(avcFLV)
		})
		muxLong.HandleFunc("/edge-b.flv", func(w http.ResponseWriter, r *http.Request) {
			longEdgeBHits.Add(1)
			w.Header().Set("Content-Type", "video/x-flv")
			_, _ = w.Write(avcFLV)
		})

		mgrLong, _, _, srvLong, _ := setupLiveTestHarness(t, muxLong)
		mgrLong.SetNowFunc(clock.Now)
		mgrLong.flvSyncFunc = func(target PartTarget) error {
			// Advance wall clock deterministically inside synced checkpoint (excluded from slow detector)
			// to simulate a healthy >=30s part duration before clean EOF.
			clock.Advance(45 * time.Second)
			return target.Sync()
		}
		mgrLong.reconnectSleepFunc = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

		parsedLong, err := url.Parse(srvLong.URL)
		testutil.NoError(t, err)
		longEdgeAURL := fmt.Sprintf("http://127.0.0.1:%s/edge-a.flv", parsedLong.Port())
		longEdgeBURL := fmt.Sprintf("http://localhost:%s/edge-b.flv", parsedLong.Port())

		provLong := newFakeDouyinLiveProvider()
		mgrLong.RegisterSiteProvider(provLong)
		provLong.statusFn = func(uid, _ string, call int) (site.LiveStatus, error) {
			st := site.LiveStateLive
			if call >= 3 {
				st = site.LiveStateOffline
			}
			return site.LiveStatus{
				Site: site.Douyin, AccountUID: uid, WebRID: "8302", RoomID: longRoomID,
				Status: st, Title: "长健康段保留主节点测试", Uname: "合成测试主播", LiveSince: 1700320100,
			}, nil
		}
		provLong.streamFn = func(uid, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
			return site.LiveStreamPlan{
				Site: site.Douyin, AccountUID: uid, WebRID: "8302", RoomID: longRoomID,
				Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
				Format: "flv", Codec: "avc", QualityName: "原画",
				URLs: []string{longEdgeAURL, longEdgeBURL}, Media: transport,
			}, nil
		}
		if _, err := mgrLong.StartDouyinRecording(context.Background(), secUID, "8302"); err != nil {
			t.Fatalf("StartDouyinRecording(long healthy): %v", err)
		}
		longDone := waitUntilRoomIdle(t, mgrLong, "douyin:live:"+longRoomID, 6*time.Second)
		if longDone.StopReason != "ended" || longDone.RecordSegments != 2 {
			t.Fatalf("unexpected long healthy final state: %+v", longDone)
		}
		if longEdgeAHits.Load() != 2 || longEdgeBHits.Load() != 0 {
			t.Fatalf("expected long healthy clean EOF to keep edge-a preferred, got edgeA=%d edgeB=%d", longEdgeAHits.Load(), longEdgeBHits.Load())
		}
	})
}

func TestLiveDisconnectAndReconnectedSanitizedDiagnostics(t *testing.T) {
	t.Parallel()
	// Verify sanitizeLiveCause strips URLs and secret tokens while keeping useful transport detail.
	secretURL := "https://pull-flv-f11.douyincdn.com/stage/s.flv?token=SECRET_TOK_1&sign=SIG_ABC&x-expires=1999999999"
	wrappedErr := &site.Error{
		Site:    site.Douyin,
		Kind:    site.ErrKindNetwork,
		Message: "连接直播流节点失败",
		Err: &url.Error{
			Op:  "Get",
			URL: secretURL,
			Err: errors.New("read tcp 127.0.0.1:50000: connection reset by peer"),
		},
	}
	cause := sanitizeLiveCause(wrappedErr)
	if !strings.Contains(cause, "connection reset by peer") {
		t.Fatalf("sanitizeLiveCause(%v) = %q, want transport detail preserved", wrappedErr, cause)
	}
	for _, forbidden := range []string{"http://", "https://", "SECRET_TOK_1", "SIG_ABC", "token=", "sign=", "x-expires="} {
		if strings.Contains(cause, forbidden) {
			t.Fatalf("sanitizeLiveCause leaked %q in %q", forbidden, cause)
		}
	}

	embeddedErr := &site.Error{
		Site:    site.Douyin,
		Kind:    site.ErrKindNetwork,
		Message: "连接失败",
		Err:     errors.New("Get " + secretURL + " token=LEAK2: tls handshake timeout"),
	}
	embeddedCause := sanitizeLiveCause(embeddedErr)
	if !strings.Contains(embeddedCause, "tls handshake timeout") || strings.Contains(embeddedCause, "LEAK2") || strings.Contains(embeddedCause, "https://") {
		t.Fatalf("sanitizeLiveCause(embedded) = %q", embeddedCause)
	}

	statusErr := &site.Error{Site: site.Douyin, Kind: site.ErrKindNetwork, HTTPStatus: 503, Message: "HTTP 503"}
	if got := sanitizeLiveCause(statusErr); got != "http_503" {
		t.Fatalf("sanitizeLiveCause(http 503) = %q, want http_503", got)
	}

	// End-to-end log verification during disconnect + reconnect with signed URLs.
	const (
		secUID   = "MS4wLjABAAAA_diag_log_01"
		roomID   = "7400000000000008401"
		sigQuery = "?token=DIAG_SECRET_TOKEN&sign=DIAG_SECRET_SIGN&x-expires=1999999999"
	)
	avcFLV := buildSyntheticFLVBytes(t, "avc", 45)
	var streamHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/live/diag.flv", func(w http.ResponseWriter, r *http.Request) {
		if streamHits.Add(1) == 1 {
			http.Error(w, "edge busy", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write(avcFLV)
	})

	mgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
	mgr.reconnectSleepFunc = func(ctx context.Context, _ time.Duration) bool { return ctx.Err() == nil }

	var logMu sync.Mutex
	var logLines []string
	mgr.SetLogFunc(func(level, msg string) {
		logMu.Lock()
		logLines = append(logLines, msg)
		logMu.Unlock()
	})

	provider := newFakeDouyinLiveProvider()
	mgr.RegisterSiteProvider(provider)
	transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

	provider.statusFn = func(uid, _ string, call int) (site.LiveStatus, error) {
		st := site.LiveStateLive
		if call >= 3 {
			st = site.LiveStateOffline
		}
		return site.LiveStatus{
			Site: site.Douyin, AccountUID: uid, WebRID: "8401", RoomID: roomID,
			Status: st, Title: "脱敏诊断日志测试", Uname: "合成测试主播", LiveSince: 1700330000,
		}, nil
	}
	provider.streamFn = func(uid, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
		return site.LiveStreamPlan{
			Site: site.Douyin, AccountUID: uid, WebRID: "8401", RoomID: roomID,
			Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
			Format: "flv", Codec: "avc", QualityName: "原画",
			URLs: []string{srv.URL + "/live/diag.flv" + sigQuery}, Media: transport,
		}, nil
	}

	if _, err := mgr.StartDouyinRecording(context.Background(), secUID, "8401"); err != nil {
		t.Fatalf("StartDouyinRecording: %v", err)
	}
	done := waitUntilRoomIdle(t, mgr, "douyin:live:"+roomID, 6*time.Second)
	if done.StopReason != "ended" || done.RecordSegments != 1 {
		t.Fatalf("unexpected final state: %+v", done)
	}

	logMu.Lock()
	lines := append([]string(nil), logLines...)
	logMu.Unlock()

	secretLineRe := regexp.MustCompile(`(?i)\b(?:cookie|authorization|sid|token|sign|x-expires|expires|sub|kid|bearer)["'\\]*\s*[=:]|https?://`)
	var sawDisconnectDiag, sawReconnectedDiag bool
	for _, ln := range lines {
		if secretLineRe.MatchString(ln) || strings.Contains(ln, "DIAG_SECRET") {
			t.Fatalf("log line leaked URL or secret pattern (would be redacted): %q", ln)
		}
		if strings.HasPrefix(ln, "live disconnect:") && strings.Contains(ln, "host=127.0.0.1") && strings.Contains(ln, "urls=1") && strings.Contains(ln, "cause=http_503") {
			sawDisconnectDiag = true
		}
		if strings.HasPrefix(ln, "live reconnected:") && strings.Contains(ln, "host=127.0.0.1") && strings.Contains(ln, "gap_sec=") {
			sawReconnectedDiag = true
		}
	}
	if !sawDisconnectDiag || !sawReconnectedDiag {
		t.Fatalf("missing expected diagnostic fields in logs (disc=%v reconn=%v):\n%s",
			sawDisconnectDiag, sawReconnectedDiag, strings.Join(lines, "\n"))
	}
}
