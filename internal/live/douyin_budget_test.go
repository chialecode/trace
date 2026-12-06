package live

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/subscription"
)

// Douyin live checks follow the interval setting: a round checks every
// account it can with the live check gap between requests, those checked
// longest ago first, so an account's interval stays the round's until the
// accounts no longer fit in one round, and grows by about the gap per
// further account, not with a share of a fixed hourly budget. An account newly
// linked to an auto-record subscription is checked in the next round.
func TestDouyinLiveChecksPacedThroughRound(t *testing.T) {
	t.Parallel()
	mgr, _, subMgr, _, _ := setupLiveTestHarness(t, http.NewServeMux())
	provider := newFakeDouyinLiveProvider()
	mgr.RegisterSiteProvider(provider)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })
	var waits []time.Duration
	mgr.douyinGapWait = func(_ context.Context, d time.Duration) bool {
		waits = append(waits, d)
		return true
	}
	if got := mgr.DouyinLiveGap(); got != DefaultDouyinLiveGap {
		t.Fatalf("default gap %v", got)
	}
	// The default 3-minute round fits 30 accounts at the 6-second gap.
	if every := mgr.DouyinLiveCheckEvery(17); every != 3*time.Minute {
		t.Fatalf("17 accounts estimated every %v, want the 3-minute round", every)
	}
	if every := mgr.DouyinLiveCheckEvery(30); every != 3*time.Minute {
		t.Fatalf("30 accounts estimated every %v, want the 3-minute round", every)
	}

	// A wider gap fits 3 checks in a round, to see the rotation.
	mgr.SetDouyinLiveGap(time.Minute)
	uid := func(i int) string { return fmt.Sprintf("MS4wLjABAAAA_budget_%02d", i) }
	var accounts []subscription.AccountRef
	for i := 0; i < 17; i++ {
		accounts = append(accounts, subscription.AccountRef{Site: "douyin", UID: uid(i), Name: uid(i)})
	}
	rules := subscription.SubRules{ScheduledCheck: true, AutoRecord: true}
	if _, err := subMgr.Create("first", "", accounts[:10], rules); err != nil {
		t.Fatal(err)
	}
	if _, err := subMgr.Create("second", "", accounts[10:16], rules); err != nil {
		t.Fatal(err)
	}
	calls := func() int {
		provider.mu.Lock()
		defer provider.mu.Unlock()
		n := 0
		for _, c := range provider.statusCalls {
			n += c
		}
		return n
	}
	const perRound = 3
	round := func() {
		waits = nil
		if _, err := mgr.PollDouyinAutoRecordNow(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(waits) != perRound-1 {
			t.Fatalf("%d waits between %d checks", len(waits), perRound)
		}
		for _, w := range waits {
			if w != time.Minute {
				t.Fatalf("waited %v between checks, want the gap", w)
			}
		}
		now = now.Add(3 * time.Minute)
	}
	for r := 1; r <= 16/perRound; r++ {
		round()
		if got := calls(); got != r*perRound {
			t.Fatalf("after round %d: %d live checks, want %d", r, got, r*perRound)
		}
	}
	provider.mu.Lock()
	for i := 0; i < 16; i++ {
		if provider.statusCalls[uid(i)] > 1 {
			t.Errorf("%s checked %d times before every account was checked once", uid(i), provider.statusCalls[uid(i)])
		}
	}
	provider.mu.Unlock()

	subs, _ := subMgr.List()
	if _, err := subMgr.Link(subs[0].ID, "douyin", uid(16), uid(16), ""); err != nil {
		t.Fatal(err)
	}
	before := calls()
	round()
	provider.mu.Lock()
	newChecked := provider.statusCalls[uid(16)]
	provider.mu.Unlock()
	if newChecked != 1 || calls()-before != perRound {
		t.Fatalf("new account checked %d times, round made %d checks", newChecked, calls()-before)
	}
	// 17 accounts at 3 a round: 6 rounds of 3 minutes.
	if every := mgr.DouyinLiveCheckEvery(17); every != 18*time.Minute {
		t.Fatalf("17 accounts at 3 a round estimated every %v", every)
	}
}

func TestDouyinLiveGapJitterBounds(t *testing.T) {
	t.Parallel()
	base := time.Minute
	maxAllowed := base + time.Duration(float64(base)*0.35) + time.Nanosecond
	seen := make(map[time.Duration]bool)
	for i := 0; i < 64; i++ {
		got := jitterDouyinLiveGap(base)
		if got < base || got > maxAllowed {
			t.Fatalf("jitterDouyinLiveGap(%v) = %v, outside [%v, %v]", base, got, base, maxAllowed)
		}
		seen[got] = true
	}
	if len(seen) < 2 {
		t.Fatalf("expected randomized jitter across samples, got %v", seen)
	}
	if got := jitterDouyinLiveGap(0); got != 0 {
		t.Fatalf("jitterDouyinLiveGap(0) = %v, want 0", got)
	}
}

type combinedFakeDouyinProvider struct {
	*fakeDouyinLiveProvider
	combinedStatusCalls atomic.Int32
	combinedStreamCalls atomic.Int32
	combinedStatusFn    func(uid, cachedWebRID string, codecOrder []string, call int) (site.LiveStatus, site.LiveStreamPlan, error)
	combinedStreamFn    func(uid, roomOrWebRID string, codecOrder []string, call int) (site.LiveStreamPlan, site.LiveStatus, error)
}

func (p *combinedFakeDouyinProvider) CheckLiveStatusWithStream(_ context.Context, uid string, cachedWebRID string, codecOrder []string) (site.LiveStatus, site.LiveStreamPlan, error) {
	n := int(p.combinedStatusCalls.Add(1))
	return p.combinedStatusFn(uid, cachedWebRID, codecOrder, n)
}

func (p *combinedFakeDouyinProvider) SelectLiveStreamWithStatus(_ context.Context, uid string, roomOrWebRID string, codecOrder []string) (site.LiveStreamPlan, site.LiveStatus, error) {
	n := int(p.combinedStreamCalls.Add(1))
	return p.combinedStreamFn(uid, roomOrWebRID, codecOrder, n)
}

func TestDouyinLiveAutoRecordStartAndReconnectDeduplicatesEnterRoom(t *testing.T) {
	t.Parallel()
	flvBytes := buildSyntheticFLVBytes(t, "avc", 8)
	var flvHits atomic.Int32
	var releaseSecondStream sync.WaitGroup
	releaseSecondStream.Add(1)
	streamDone := make(chan struct{}, 2)

	mux := http.NewServeMux()
	mux.HandleFunc("/live/stream.flv", func(w http.ResponseWriter, r *http.Request) {
		hit := flvHits.Add(1)
		w.Header().Set("Content-Type", "video/x-flv")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(flvBytes)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hit == 1 {
			// Drop first stream cleanly to trigger reconnect.
			streamDone <- struct{}{}
			return
		}
		releaseSecondStream.Wait()
	})

	mgr, _, subMgr, srv, _ := setupLiveTestHarness(t, mux)
	mgr.SetDouyinLiveGap(time.Millisecond)
	mgr.douyinGapWait = func(context.Context, time.Duration) bool { return true }
	mgr.reconnectWait = 10 * time.Millisecond

	const secUID = "MS4wLjABAAAA_SYNTH_DEDUP_LIVE1"
	const webRID = "999988887777"
	const roomID = "7450000000000000001"
	streamURL := srv.URL + "/live/stream.flv"
	transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

	liveStatus := site.LiveStatus{
		Site:       site.Douyin,
		AccountUID: secUID,
		RoomID:     roomID,
		WebRID:     webRID,
		Status:     site.LiveStateLive,
		Title:      "去重测试直播间",
		Uname:      "合成主播",
		LiveSince:  1763002000,
	}
	livePlan := site.LiveStreamPlan{
		Site:        site.Douyin,
		AccountUID:  secUID,
		RoomID:      roomID,
		WebRID:      webRID,
		Status:      site.LiveStateLive,
		Transport:   site.LiveTransportHTTPFLV,
		Protocol:    "http_stream",
		Format:      "flv",
		Codec:       "avc",
		Quality:     10000,
		QualityName: "原画",
		URLs:        []string{streamURL},
		Media:       transport,
	}

	var goOfflineAfterReconnect atomic.Bool
	provider := &combinedFakeDouyinProvider{
		fakeDouyinLiveProvider: newFakeDouyinLiveProvider(),
		combinedStatusFn: func(uid, cachedWebRID string, codecOrder []string, call int) (site.LiveStatus, site.LiveStreamPlan, error) {
			return liveStatus, livePlan, nil
		},
		combinedStreamFn: func(uid, roomOrWebRID string, codecOrder []string, call int) (site.LiveStreamPlan, site.LiveStatus, error) {
			if goOfflineAfterReconnect.Load() {
				offline := liveStatus
				offline.Status = site.LiveStateOffline
				return site.LiveStreamPlan{}, offline, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "直播已结束"}
			}
			return livePlan, liveStatus, nil
		},
	}
	mgr.RegisterSiteProvider(provider)

	// 1. PollDouyinAutoRecordNow -> starts recording using the SAME single CheckLiveStatusWithStream call
	//    (ZERO separate SelectLiveStream / SelectLiveStreamWithStatus calls!).
	if _, err := subMgr.Create("dedup-live", "", []subscription.AccountRef{
		{Site: "douyin", UID: secUID, Name: "合成主播"},
	}, subscription.SubRules{ScheduledCheck: true, AutoRecord: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.PollDouyinAutoRecordNow(context.Background()); err != nil {
		t.Fatalf("PollDouyinAutoRecordNow failed: %v", err)
	}

	// Wait for first FLV connection to finish and reconnect to invoke SelectLiveStreamWithStatus ONCE.
	select {
	case <-streamDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for first FLV stream")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if flvHits.Load() >= 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if flvHits.Load() < 2 {
		t.Fatalf("expected reconnect to open second FLV stream, flvHits=%d", flvHits.Load())
	}

	// Stop recording cleanly.
	releaseSecondStream.Done()
	if _, err := mgr.StopDouyinRecording(secUID); err != nil {
		t.Fatalf("StopDouyinRecording failed: %v", err)
	}

	// Total API calls across poll + start + reconnect:
	// - 1 CheckLiveStatusWithStream (poll + start combined!)
	// - 1 SelectLiveStreamWithStatus (reconnect combined!)
	// - 0 legacy CheckLiveStatus / 0 legacy SelectLiveStream!
	if got := provider.combinedStatusCalls.Load(); got != 1 {
		t.Fatalf("combinedStatusCalls = %d, want 1", got)
	}
	if got := provider.combinedStreamCalls.Load(); got != 1 {
		t.Fatalf("combinedStreamCalls = %d, want 1 (reconnect only, not initial start)", got)
	}
	if got := provider.totalStatusCalls(); got != 0 {
		t.Fatalf("legacy CheckLiveStatus calls = %d, want 0", got)
	}
	if got := provider.streamCallCount(webRID) + provider.streamCallCount(roomID) + provider.streamCallCount(secUID); got != 0 {
		t.Fatalf("legacy SelectLiveStream calls = %d, want 0", got)
	}

	// 2. Direct manual StartDouyinRecording also uses ONLY 1 SelectLiveStreamWithStatus call (0 CheckLiveStatus calls!).
	goOfflineAfterReconnect.Store(false)
	beforeCombinedStream := provider.combinedStreamCalls.Load()
	beforeCombinedStatus := provider.combinedStatusCalls.Load()
	if _, err := mgr.StartDouyinRecording(context.Background(), secUID, webRID); err != nil {
		t.Fatalf("StartDouyinRecording failed: %v", err)
	}
	_, _ = mgr.StopDouyinRecording(secUID)
	if provider.combinedStreamCalls.Load()-beforeCombinedStream != 1 {
		t.Fatalf("StartDouyinRecording combinedStreamCalls delta = %d, want 1", provider.combinedStreamCalls.Load()-beforeCombinedStream)
	}
	if provider.combinedStatusCalls.Load()-beforeCombinedStatus != 0 {
		t.Fatalf("StartDouyinRecording combinedStatusCalls delta = %d, want 0", provider.combinedStatusCalls.Load()-beforeCombinedStatus)
	}
}
