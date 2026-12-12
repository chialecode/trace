package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func TestStopRecordingsForRestartFastHandoffPreservesPartAndSequence(t *testing.T) {
	const (
		biliRoomID int64 = 93101
		biliUID    int64 = 23101
		biliSince  int64 = 1796601000

		dySecUID = "MS4wLjABAAAA_SYNTH_RESTART_DY1"
		dyWebRID = "888877779101"
		dyRoomID = "7530000000000000101"
	)
	initBytes, fragBytes := regressionLiveSamples(t)
	flvBytes := buildSyntheticFLVBytes(t, "avc", 65)

	var stillLive atomic.Bool
	stillLive.Store(true)
	var srvURL string
	flvDone := make(chan struct{})
	var closeFlvOnce sync.Once
	t.Cleanup(func() {
		closeFlvOnce.Do(func() { close(flvDone) })
	})

	mux := http.NewServeMux()
	registerStandardBilibiliLiveHandlers(mux, biliRoomID, biliUID, biliSince, &stillLive)
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(biliRoomID, biliUID, srvURL, "/hls/index.m3u8"))
	})
	mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:42\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg42.m4s\n"))
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg42.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })
	mux.HandleFunc("/live/dy.flv", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(flvBytes)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-flvDone:
		}
	})

	mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	mgr.mu.Lock()
	mgr.hlsPollInterval = 15 * time.Millisecond
	mgr.mu.Unlock()

	provider := newFakeDouyinLiveProvider()
	provider.statusFn = func(uid, cachedWebRID string, call int) (site.LiveStatus, error) {
		return site.LiveStatus{
			Site:       site.Douyin,
			AccountUID: dySecUID,
			RoomID:     dyRoomID,
			WebRID:     dyWebRID,
			Status:     site.LiveStateLive,
			Title:      "SynthRestartDY",
			Uname:      "SynthRestartDYCreator",
			LiveSince:  biliSince,
		}, nil
	}
	provider.streamFn = func(uid, roomOrWebRID string, codecOrder []string, call int) (site.LiveStreamPlan, error) {
		return site.LiveStreamPlan{
			Site:        site.Douyin,
			AccountUID:  dySecUID,
			RoomID:      dyRoomID,
			WebRID:      dyWebRID,
			Status:      site.LiveStateLive,
			Transport:   site.LiveTransportHTTPFLV,
			Protocol:    "http_stream",
			Format:      "flv",
			Codec:       "avc",
			Quality:     10000,
			QualityName: "原画",
			URLs:        []string{srvURL + "/live/dy.flv"},
			Media:       site.DouyinLiveTransport("Mozilla/5.0 Test", true),
		}, nil
	}
	mgr.RegisterSiteProvider(provider)

	var convertCalls atomic.Int32
	origConvert := convertPart
	convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
		convertCalls.Add(1)
		return origConvert(ctx, partPath, finalPath)
	}
	t.Cleanup(func() { convertPart = origConvert })

	if _, err := mgr.StartRecording(context.Background(), biliRoomID); err != nil {
		t.Fatalf("StartRecording bilibili: %v", err)
	}
	if _, err := mgr.StartDouyinRecording(context.Background(), dySecUID, dyWebRID); err != nil {
		t.Fatalf("StartDouyinRecording: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pvB, okB := mgr.RecordingPreview(fmt.Sprint(biliRoomID))
		pvD, okD := mgr.RecordingPreview("douyin:live:" + dyRoomID)
		if okB && pvB.PartReady && okD && pvD.PartReady {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	start := time.Now()
	if err := mgr.StopRecordingsForRestart(5 * time.Second); err != nil {
		t.Fatalf("StopRecordingsForRestart: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("StopRecordingsForRestart took %v, expected fast handoff", elapsed)
	}
	if got := convertCalls.Load(); got != 0 {
		t.Fatalf("StopRecordingsForRestart invoked convertPart %d times, want 0", got)
	}

	biliKey := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", biliRoomID, biliSince))
	biliMeta, ok, err := lib.GetItem(biliKey)
	if err != nil || !ok || biliMeta.Live == nil {
		t.Fatalf("GetItem bilibili: ok=%v err=%v", ok, err)
	}
	if biliMeta.Live.StopReason != "app_closed" || biliMeta.Status != "partial" {
		t.Fatalf("bilibili meta = status=%q stopReason=%q, want partial/app_closed", biliMeta.Status, biliMeta.Live.StopReason)
	}
	if !slices.Equal(biliMeta.PendingParts, []string{"part-001.mp4.part"}) {
		t.Fatalf("bilibili PendingParts = %v, want [part-001.mp4.part]", biliMeta.PendingParts)
	}
	if !biliMeta.Live.HasSequence || biliMeta.Live.LastSequence != 42 || biliMeta.Live.LastSequenceAt == "" {
		t.Fatalf("bilibili HLS sequence checkpoint not preserved: %+v", biliMeta.Live)
	}
	if biliMeta.Live.PendingFile != "part-001.mp4.part" || biliMeta.Live.PendingBytes <= 0 {
		t.Fatalf("bilibili pending checkpoint not preserved: %+v", biliMeta.Live)
	}
	for _, inc := range biliMeta.Live.Incidents {
		if inc.Kind == library.LiveIncidentConvertFailed {
			t.Fatalf("restart handoff must not record convert_failed: %+v", inc)
		}
	}
	assertNoLiveTempFiles(t, biliMeta.ItemDir)

	dyKey := library.CanonicalItemKey("douyin", "live", dyRoomID)
	dyMeta, ok, err := lib.GetItem(dyKey)
	if err != nil || !ok || dyMeta.Live == nil {
		t.Fatalf("GetItem douyin: ok=%v err=%v", ok, err)
	}
	if dyMeta.Live.StopReason != "app_closed" || dyMeta.Status != "partial" {
		t.Fatalf("douyin meta = status=%q stopReason=%q, want partial/app_closed", dyMeta.Status, dyMeta.Live.StopReason)
	}
	if !slices.Equal(dyMeta.PendingParts, []string{"part-001.mp4.part"}) || dyMeta.Live.PendingBytes <= 0 {
		t.Fatalf("douyin pending checkpoint not preserved: pending=%v live=%+v", dyMeta.PendingParts, dyMeta.Live)
	}
	for _, inc := range dyMeta.Live.Incidents {
		if inc.Kind == library.LiveIncidentConvertFailed {
			t.Fatalf("douyin restart handoff must not record convert_failed: %+v", inc)
		}
	}
	assertNoLiveTempFiles(t, dyMeta.ItemDir)

	mgr.mu.Lock()
	_, biliSuppressed := mgr.stoppedBroadcasts[biliRoomID]
	dySuppressed := mgr.douyinStoppedRooms[dyRoomID]
	mgr.mu.Unlock()
	if biliSuppressed || dySuppressed {
		t.Fatalf("StopRecordingsForRestart must not suppress auto-restart: bili=%v dy=%v", biliSuppressed, dySuppressed)
	}

	// Simulate post-restart recovery on a fresh Manager backed by the same library.
	mgr2 := NewManager(lib, nil, nil, mgr.liveSettings, nil, nil)
	t.Cleanup(mgr2.Stop)
	mgr2.RecoverOrphanParts()

	if got := convertCalls.Load(); got != 2 {
		t.Fatalf("post-restart RecoverOrphanParts convertCalls = %d, want 2", got)
	}
	for _, key := range []string{biliKey, dyKey} {
		rec, ok, err := lib.GetItem(key)
		if err != nil || !ok || rec.Live == nil {
			t.Fatalf("GetItem(%s) after post-restart recovery: ok=%v err=%v", key, ok, err)
		}
		if rec.Status != "complete" || len(rec.PendingParts) != 0 || len(rec.Live.Segments) != 1 || rec.Live.Segments[0].File != "part-001.mp4" {
			t.Fatalf("item %s after post-restart recovery = status=%q pending=%v segs=%+v", key, rec.Status, rec.PendingParts, rec.Live.Segments)
		}
	}
}

func TestStopRecordingsForRestartCancelsInFlightBgConvertWithoutConvertFailed(t *testing.T) {
	const (
		roomID    int64 = 93102
		uid       int64 = 23102
		liveSince int64 = 1796602000
	)
	initBytes, fragBytes := regressionLiveSamples(t)
	var stillLive atomic.Bool
	stillLive.Store(true)
	var srvURL string
	var pollCount atomic.Int32

	mux := http.NewServeMux()
	registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
	})
	mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		n := pollCount.Add(1)
		if n == 1 {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg10.m4s\n"))
			return
		}
		// Trigger discontinuity rollover onto part-002 while part-001 enters finishPartAsync.
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:11\n#EXT-X-DISCONTINUITY\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg11.m4s\n"))
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

	mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	mgr.mu.Lock()
	mgr.hlsPollInterval = 15 * time.Millisecond
	mgr.mu.Unlock()

	part1InConvert := make(chan struct{})
	var part1Once sync.Once
	var part1Canceled atomic.Bool
	var part2Converted atomic.Bool
	origConvert := convertPart
	convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
		if strings.HasSuffix(partPath, "part-001.mp4.part") {
			part1Once.Do(func() { close(part1InConvert) })
			<-ctx.Done()
			part1Canceled.Store(true)
			return download.MuxTrackSummary{}, ctx.Err()
		}
		part2Converted.Store(true)
		return origConvert(ctx, partPath, finalPath)
	}
	t.Cleanup(func() { convertPart = origConvert })

	if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}

	select {
	case <-part1InConvert:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for part-001 to enter finishPartAsync")
	}

	// Wait for part-002 to become ready as well.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartIndex >= 2 && pv.PartReady {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	start := time.Now()
	if err := mgr.StopRecordingsForRestart(5 * time.Second); err != nil {
		t.Fatalf("StopRecordingsForRestart: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("StopRecordingsForRestart took %v, expected immediate cancel of in-flight finishPartAsync", elapsed)
	}
	if !part1Canceled.Load() {
		t.Fatal("expected in-flight part-001 background conversion to be canceled on restart handoff")
	}
	if part2Converted.Load() {
		t.Fatal("part-002 must be deferred rather than converted during restart handoff")
	}

	key := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince))
	meta, ok, err := lib.GetItem(key)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if meta.Live.StopReason != "app_closed" || meta.Status != "partial" {
		t.Fatalf("meta = status=%q stopReason=%q, want partial/app_closed", meta.Status, meta.Live.StopReason)
	}
	if !slices.Contains(meta.PendingParts, "part-001.mp4.part") || !slices.Contains(meta.PendingParts, "part-002.mp4.part") {
		t.Fatalf("expected both parts preserved in PendingParts, got %v", meta.PendingParts)
	}
	for _, inc := range meta.Live.Incidents {
		if inc.Kind == library.LiveIncidentConvertFailed {
			t.Fatalf("restart handoff must not record convert_failed: %+v", inc)
		}
	}
}

func TestStopRecordingsForExitDefersOversizedAndSerializesMediumParts(t *testing.T) {
	t.Run("oversized part defers directly to startup recovery without burning deadline", func(t *testing.T) {
		const (
			roomID    int64 = 93103
			uid       int64 = 23103
			liveSince int64 = 1796603000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:7\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg7.m4s\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg7.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

		mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		mgr.mu.Lock()
		mgr.hlsPollInterval = 15 * time.Millisecond
		mgr.exitFinalizeDeferBytes = 100 // treat synthetic part (~KB) as oversized
		mgr.mu.Unlock()

		var convertCalls atomic.Int32
		origConvert := convertPart
		convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
			convertCalls.Add(1)
			return origConvert(ctx, partPath, finalPath)
		}
		t.Cleanup(func() { convertPart = origConvert })

		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartReady {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		if err := mgr.StopRecordingsForExit(5 * time.Second); err != nil {
			t.Fatalf("StopRecordingsForExit oversized defer: %v", err)
		}
		if got := convertCalls.Load(); got != 0 {
			t.Fatalf("oversized normal-exit part invoked convertPart %d times, want 0", got)
		}

		key := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince))
		meta, ok, err := lib.GetItem(key)
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if meta.Status != "partial" || meta.Live.StopReason != "app_closed" || !slices.Equal(meta.PendingParts, []string{"part-001.mp4.part"}) {
			t.Fatalf("oversized exit meta = status=%q stop=%q pending=%v", meta.Status, meta.Live.StopReason, meta.PendingParts)
		}
		for _, inc := range meta.Live.Incidents {
			if inc.Kind == library.LiveIncidentConvertFailed {
				t.Fatalf("oversized exit defer must not record convert_failed: %+v", inc)
			}
		}
		assertNoLiveTempFiles(t, meta.ItemDir)
	})

	t.Run("medium parts serialize exit conversion via bgConvertSem", func(t *testing.T) {
		const (
			biliRoomID int64 = 93104
			biliUID    int64 = 23104
			biliSince  int64 = 1796604000

			dySecUID = "MS4wLjABAAAA_SYNTH_SER_EXIT_DY"
			dyWebRID = "888877779104"
			dyRoomID = "7530000000000000104"
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		flvBytes := buildSyntheticFLVBytes(t, "avc", 65)

		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string
		flvDone := make(chan struct{})
		var closeFlvOnce sync.Once
		t.Cleanup(func() {
			closeFlvOnce.Do(func() { close(flvDone) })
		})

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, biliRoomID, biliUID, biliSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(biliRoomID, biliUID, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })
		mux.HandleFunc("/live/dy.flv", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(flvBytes)
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-flvDone:
			}
		})

		mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		mgr.mu.Lock()
		mgr.hlsPollInterval = 15 * time.Millisecond
		mgr.exitFinalizeSerializeBytes = 100
		mgr.exitFinalizeDeferBytes = 10 << 20
		mgr.mu.Unlock()

		provider := newFakeDouyinLiveProvider()
		provider.statusFn = func(uid, cachedWebRID string, call int) (site.LiveStatus, error) {
			return site.LiveStatus{
				Site: site.Douyin, AccountUID: dySecUID, RoomID: dyRoomID, WebRID: dyWebRID,
				Status: site.LiveStateLive, Title: "SynthSerDY", Uname: "SynthSerDYCreator", LiveSince: biliSince,
			}, nil
		}
		provider.streamFn = func(uid, roomOrWebRID string, codecOrder []string, call int) (site.LiveStreamPlan, error) {
			return site.LiveStreamPlan{
				Site: site.Douyin, AccountUID: dySecUID, RoomID: dyRoomID, WebRID: dyWebRID,
				Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
				Protocol: "http_stream", Format: "flv", Codec: "avc", Quality: 10000, QualityName: "原画",
				URLs:  []string{srvURL + "/live/dy.flv"},
				Media: site.DouyinLiveTransport("Mozilla/5.0 Test", true),
			}, nil
		}
		mgr.RegisterSiteProvider(provider)

		var inFlight atomic.Int32
		var maxInFlight atomic.Int32
		var totalCalls atomic.Int32
		origConvert := convertPart
		convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			totalCalls.Add(1)
			time.Sleep(40 * time.Millisecond)
			summary, err := origConvert(ctx, partPath, finalPath)
			inFlight.Add(-1)
			return summary, err
		}
		t.Cleanup(func() { convertPart = origConvert })

		if _, err := mgr.StartRecording(context.Background(), biliRoomID); err != nil {
			t.Fatalf("StartRecording bilibili: %v", err)
		}
		if _, err := mgr.StartDouyinRecording(context.Background(), dySecUID, dyWebRID); err != nil {
			t.Fatalf("StartDouyinRecording: %v", err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			pvB, okB := mgr.RecordingPreview(fmt.Sprint(biliRoomID))
			pvD, okD := mgr.RecordingPreview("douyin:live:" + dyRoomID)
			if okB && pvB.PartReady && okD && pvD.PartReady {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		if err := mgr.StopRecordingsForExit(5 * time.Second); err != nil {
			t.Fatalf("StopRecordingsForExit serialized: %v", err)
		}
		if got := totalCalls.Load(); got != 2 {
			t.Fatalf("convertPart totalCalls = %d, want 2", got)
		}
		if got := maxInFlight.Load(); got != 1 {
			t.Fatalf("medium exit convertPart maxInFlight = %d, want 1 (serialized)", got)
		}

		for _, key := range []string{
			library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", biliRoomID, biliSince)),
			library.CanonicalItemKey("douyin", "live", dyRoomID),
		} {
			meta, ok, err := lib.GetItem(key)
			if err != nil || !ok || meta.Live == nil || meta.Status != "complete" || len(meta.Live.Segments) != 1 {
				t.Fatalf("item %s after serialized exit = ok=%v err=%v status=%q segs=%+v", key, ok, err, meta.Status, meta.Live)
			}
		}
	})
}

func TestRecoverOrphanPartsWhileResumedSessionRecordsAndOwnsInFlightParts(t *testing.T) {
	const (
		roomID    int64 = 93105
		uid       int64 = 23105
		liveSince int64 = 1796605000
	)
	initBytes, fragBytes := regressionLiveSamples(t)
	var stillLive atomic.Bool
	stillLive.Store(true)
	var srvURL string
	var pollStep atomic.Int32
	allowEnd := make(chan struct{})
	var endOnce sync.Once
	closeEnd := func() { endOnce.Do(func() { close(allowEnd) }) }
	t.Cleanup(closeEnd)

	mux := http.NewServeMux()
	registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
	})
	mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		n := pollStep.Add(1)
		switch {
		case n == 1:
			// Resumed session starts part-002.mp4.part
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:20\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg20.m4s\n"))
		case n == 2:
			// Rollover -> part-002.mp4.part moves into finishPartAsync, part-003.mp4.part starts recording
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:21\n#EXT-X-DISCONTINUITY\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg21.m4s\n"))
		default:
			select {
			case <-allowEnd:
				stillLive.Store(false)
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:22\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg22.m4s\n#EXT-X-ENDLIST\n"))
			default:
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:21\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg21.m4s\n"))
			}
		}
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

	mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	mgr.mu.Lock()
	mgr.hlsPollInterval = 15 * time.Millisecond
	mgr.mu.Unlock()

	// Seed pre-existing orphan part-001.mp4.part from an earlier restart handoff.
	sessionID := fmt.Sprintf("%d:%d", roomID, liveSince)
	itemDir := filepath.Join(cacheDir, "bilibili", fmt.Sprint(uid), "lives", fmt.Sprintf("%d-%d", roomID, liveSince))
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	part1Data := append(append([]byte(nil), initBytes...), fragBytes...)
	part1Path := filepath.Join(itemDir, "part-001.mp4.part")
	if err := os.WriteFile(part1Path, part1Data, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := lib.SaveLiveItem(itemDir, library.ItemMetadata{
		Version:      1,
		ID:           "live:" + sessionID,
		Site:         "bilibili",
		Kind:         "live",
		Status:       "partial",
		Title:        "Resumed Orphan Recovery Test",
		PubTs:        liveSince,
		Author:       library.ItemAuthor{Mid: uid, Name: "SynthOrphanStreamer"},
		PendingParts: []string{"part-001.mp4.part"},
		Live: &library.LiveRecordingInfo{
			RoomID:          roomID,
			LiveSince:       liveSince,
			StartedAt:       time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339),
			EndedAt:         time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339),
			StopReason:      "app_closed",
			PendingFile:     "part-001.mp4.part",
			PendingBytes:    int64(len(part1Data)),
			PendingDuration: 1.0,
		},
	}); err != nil {
		t.Fatalf("seed orphan live item: %v", err)
	}

	// Track convertPart calls per part to prove part-001 is recovered while part-002
	// is in finishPartAsync and part-003 is actively recording, with zero double conversion.
	var convMu sync.Mutex
	convCounts := map[string]int{}
	part2Entered := make(chan struct{})
	releasePart2 := make(chan struct{})
	var part2Once sync.Once
	var relPart2Once sync.Once
	doReleasePart2 := func() { relPart2Once.Do(func() { close(releasePart2) }) }
	t.Cleanup(doReleasePart2)

	origConvert := convertPart
	convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
		base := filepath.Base(partPath)
		convMu.Lock()
		convCounts[base]++
		convMu.Unlock()
		if base == "part-002.mp4.part" {
			part2Once.Do(func() { close(part2Entered) })
			select {
			case <-releasePart2:
			case <-ctx.Done():
				return download.MuxTrackSummary{}, ctx.Err()
			}
		}
		return origConvert(ctx, partPath, finalPath)
	}
	t.Cleanup(func() { convertPart = origConvert })

	// 1. Immediately resume recording BEFORE RecoverOrphanParts runs (exact race from #351).
	if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording resume: %v", err)
	}

	// Wait until part-002 is inside finishPartAsync AND part-003 is actively recording.
	select {
	case <-part2Entered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for part-002 to enter finishPartAsync")
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartIndex >= 3 && pv.PartReady {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); !ok || pv.PartIndex < 3 || !pv.PartReady {
		t.Fatalf("expected active session recording part-003, got ok=%v pv=%+v", ok, pv)
	}

	// 2. Start RecoverOrphanParts concurrently while the session is active and holding bgConvertSem on part-002.
	recDone := make(chan struct{})
	go func() {
		defer close(recDone)
		mgr.RecoverOrphanParts()
	}()

	// Release part-002 so finishPartAsync completes, then RecoverOrphanParts acquires bgConvertSem and recovers part-001
	// WHILE part-003 is STILL actively recording!
	doReleasePart2()

	select {
	case <-recDone:
	case <-time.After(5 * time.Second):
		t.Fatal("RecoverOrphanParts timed out while active session was recording part-003")
	}

	// Verify part-001 was already recovered and merged into the active session while still recording part-003!
	key := library.CanonicalItemKey("bilibili", "live", sessionID)
	midMeta, ok, err := lib.GetItem(key)
	if err != nil || !ok || midMeta.Live == nil {
		t.Fatalf("GetItem mid-session: ok=%v err=%v", ok, err)
	}
	if midMeta.Status != "recording" {
		t.Fatalf("mid-session Status = %q, want recording", midMeta.Status)
	}
	if slices.Contains(midMeta.PendingParts, "part-001.mp4.part") {
		t.Fatalf("part-001.mp4.part still stranded in PendingParts during active session: %v", midMeta.PendingParts)
	}
	if !slices.Contains(midMeta.PendingParts, "part-003.mp4.part") {
		t.Fatalf("active part-003.mp4.part unexpectedly removed from PendingParts: %v", midMeta.PendingParts)
	}
	if _, statErr := os.Stat(part1Path); !os.IsNotExist(statErr) {
		t.Fatalf("expected recovered part-001.mp4.part removed, stat=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(itemDir, "part-001.mp4")); statErr != nil {
		t.Fatalf("expected part-001.mp4 created on disk, stat=%v", statErr)
	}

	// 3. End the broadcast cleanly and verify all 3 parts are present in exact order.
	closeEnd()
	waitLiveRecordingDone(t, mgr, roomID)

	finalMeta, ok, err := lib.GetItem(key)
	if err != nil || !ok || finalMeta.Live == nil {
		t.Fatalf("GetItem final: ok=%v err=%v", ok, err)
	}
	if finalMeta.Status != "complete" || len(finalMeta.PendingParts) != 0 {
		t.Fatalf("final meta = status=%q pending=%v missing=%+v, want complete/empty", finalMeta.Status, finalMeta.PendingParts, finalMeta.Missing)
	}
	var segFiles []string
	for _, seg := range finalMeta.Live.Segments {
		segFiles = append(segFiles, seg.File)
	}
	wantSegs := []string{"part-001.mp4", "part-002.mp4", "part-003.mp4"}
	if !slices.Equal(segFiles, wantSegs) {
		t.Fatalf("final segments = %v, want %v", segFiles, wantSegs)
	}

	convMu.Lock()
	defer convMu.Unlock()
	for _, name := range []string{"part-001.mp4.part", "part-002.mp4.part", "part-003.mp4.part"} {
		if convCounts[name] != 1 {
			t.Fatalf("convertPart count for %s = %d, want 1 (all=%+v)", name, convCounts[name], convCounts)
		}
	}
}

func TestSessionEndTriggersFallbackRecoveryForStrandedUnownedPendingPart(t *testing.T) {
	t.Run("recovers stranded unowned part and promotes item to complete", func(t *testing.T) {
		const (
			roomID    int64 = 93106
			uid       int64 = 23106
			liveSince int64 = 1796606000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			stillLive.Store(false)
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:30\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg30.m4s\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg30.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

		mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
		srvURL = srv.URL

		sessionID := fmt.Sprintf("%d:%d", roomID, liveSince)
		itemDir := filepath.Join(cacheDir, "bilibili", fmt.Sprint(uid), "lives", fmt.Sprintf("%d-%d", roomID, liveSince))
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		part1Data := append(append([]byte(nil), initBytes...), fragBytes...)
		part1Path := filepath.Join(itemDir, "part-001.mp4.part")
		if err := os.WriteFile(part1Path, part1Data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveLiveItem(itemDir, library.ItemMetadata{
			Version:      1,
			ID:           "live:" + sessionID,
			Site:         "bilibili",
			Kind:         "live",
			Status:       "partial",
			Title:        "Fallback Recovery Test",
			PubTs:        liveSince,
			Author:       library.ItemAuthor{Mid: uid, Name: "SynthFallbackStreamer"},
			PendingParts: []string{"part-001.mp4.part"},
			Live: &library.LiveRecordingInfo{
				RoomID:          roomID,
				LiveSince:       liveSince,
				StartedAt:       time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
				EndedAt:         time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339),
				StopReason:      "app_closed",
				PendingFile:     "part-001.mp4.part",
				PendingBytes:    int64(len(part1Data)),
				PendingDuration: 1.0,
			},
		}); err != nil {
			t.Fatalf("seed item: %v", err)
		}

		// Never call mgr.Start() or mgr.RecoverOrphanParts() — ONLY start and end the resumed session.
		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}
		waitLiveRecordingDone(t, mgr, roomID)

		key := library.CanonicalItemKey("bilibili", "live", sessionID)
		deadline := time.Now().Add(5 * time.Second)
		var meta library.ItemMetadata
		for time.Now().Before(deadline) {
			loaded, ok, err := lib.GetItem(key)
			if err == nil && ok && loaded.Status == "complete" && len(loaded.PendingParts) == 0 {
				meta = loaded
				break
			}
			meta = loaded
			time.Sleep(20 * time.Millisecond)
		}
		if meta.Status != "complete" || len(meta.PendingParts) != 0 || meta.Live == nil {
			t.Fatalf("session-end fallback recovery did not promote item to complete: status=%q pending=%v missing=%+v", meta.Status, meta.PendingParts, meta.Missing)
		}
		var segFiles []string
		for _, seg := range meta.Live.Segments {
			segFiles = append(segFiles, seg.File)
		}
		if !slices.Equal(segFiles, []string{"part-001.mp4", "part-002.mp4"}) {
			t.Fatalf("segments after fallback recovery = %v, want [part-001.mp4 part-002.mp4]", segFiles)
		}
		// Recovery commits the manifest before it deletes the .part, so the
		// file can outlive the manifest update by a moment.
		removeDeadline := time.Now().Add(5 * time.Second)
		for {
			_, err := os.Stat(part1Path)
			if os.IsNotExist(err) {
				break
			}
			if time.Now().After(removeDeadline) {
				t.Fatalf("expected part-001.mp4.part removed after fallback recovery, stat=%v", err)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})

	t.Run("does not retry part already marked convert_failed on session end", func(t *testing.T) {
		const (
			roomID    int64 = 93107
			uid       int64 = 23107
			liveSince int64 = 1796607000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			stillLive.Store(false)
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:40\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg40.m4s\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg40.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

		mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
		srvURL = srv.URL

		sessionID := fmt.Sprintf("%d:%d", roomID, liveSince)
		itemDir := filepath.Join(cacheDir, "bilibili", fmt.Sprint(uid), "lives", fmt.Sprintf("%d-%d", roomID, liveSince))
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "part-001.mp4.part"), []byte("corrupt-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveLiveItem(itemDir, library.ItemMetadata{
			Version:      1,
			ID:           "live:" + sessionID,
			Site:         "bilibili",
			Kind:         "live",
			Status:       "partial",
			Title:        "Already Failed Part Test",
			PubTs:        liveSince,
			Author:       library.ItemAuthor{Mid: uid, Name: "SynthFailedStreamer"},
			PendingParts: []string{"part-001.mp4.part"},
			Missing:      []library.MissingRecord{{Item: "part-001.mp4.part", Reason: "转换失败"}},
			Live: &library.LiveRecordingInfo{
				RoomID:     roomID,
				LiveSince:  liveSince,
				StartedAt:  time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
				EndedAt:    time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339),
				StopReason: "app_closed",
				Incidents: []library.LiveIncident{{
					Kind:   library.LiveIncidentConvertFailed,
					At:     time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339),
					Part:   "part-001.mp4.part",
					Reason: "直播录像转换失败：corrupt",
				}},
			},
		}); err != nil {
			t.Fatalf("seed failed item: %v", err)
		}

		var part1Attempts atomic.Int32
		origConvert := convertPart
		convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
			if strings.HasSuffix(partPath, "part-001.mp4.part") {
				part1Attempts.Add(1)
			}
			return origConvert(ctx, partPath, finalPath)
		}
		t.Cleanup(func() { convertPart = origConvert })

		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}
		waitLiveRecordingDone(t, mgr, roomID)
		mgr.Stop()

		if got := part1Attempts.Load(); got != 0 {
			t.Fatalf("expected already convert_failed part-001 not to be retried on session end, got %d attempts", got)
		}
	})
}

func TestSessionEndConcurrentCommitRecoveredPartPromotesCompleteAndKeepsStopped(t *testing.T) {
	runCase := func(t *testing.T, roomID, uid, liveSince int64, overlapInEpilogue bool) {
		initBytes, fragBytes := regressionLiveSamples(t)
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string
		seg2Served := make(chan struct{})
		var seg2Once sync.Once

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:50\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg50.m4s\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg50.m4s", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(fragBytes)
			seg2Once.Do(func() { close(seg2Served) })
		})

		mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
		srvURL = srv.URL

		var stateMu sync.Mutex
		var stateEvents []RoomState
		mgr.onState = func(st RoomState) {
			stateMu.Lock()
			stateEvents = append(stateEvents, st)
			stateMu.Unlock()
		}

		sessionID := fmt.Sprintf("%d:%d", roomID, liveSince)
		itemDir := filepath.Join(cacheDir, "bilibili", fmt.Sprint(uid), "lives", fmt.Sprintf("%d-%d", roomID, liveSince))
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		part1Data := append(append([]byte(nil), initBytes...), fragBytes...)
		part1Path := filepath.Join(itemDir, "part-001.mp4.part")
		if err := os.WriteFile(part1Path, part1Data, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveLiveItem(itemDir, library.ItemMetadata{
			Version:      1,
			ID:           "live:" + sessionID,
			Site:         "bilibili",
			Kind:         "live",
			Status:       "partial",
			Title:        "Concurrent End Commit Test",
			PubTs:        liveSince,
			Author:       library.ItemAuthor{Mid: uid, Name: "SynthRaceStreamer"},
			PendingParts: []string{"part-001.mp4.part"},
			Live: &library.LiveRecordingInfo{
				RoomID:          roomID,
				LiveSince:       liveSince,
				StartedAt:       time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
				EndedAt:         time.Now().Add(-5 * time.Second).UTC().Format(time.RFC3339),
				StopReason:      "app_closed",
				PendingFile:     "part-001.mp4.part",
				PendingBytes:    int64(len(part1Data)),
				PendingDuration: 1.0,
			},
		}); err != nil {
			t.Fatalf("seed item: %v", err)
		}

		part1ConvertEntered := make(chan struct{})
		releasePart1Convert := make(chan struct{})
		part1ConvertDone := make(chan struct{})
		var part1EnteredOnce, part1DoneOnce, releasePart1Once sync.Once
		doReleasePart1 := func() { releasePart1Once.Do(func() { close(releasePart1Convert) }) }
		t.Cleanup(doReleasePart1)
		origConvert := convertPart
		convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
			if strings.HasSuffix(partPath, "part-001.mp4.part") {
				part1EnteredOnce.Do(func() { close(part1ConvertEntered) })
				<-releasePart1Convert
				sum, err := origConvert(ctx, partPath, finalPath)
				part1DoneOnce.Do(func() { close(part1ConvertDone) })
				return sum, err
			}
			return origConvert(ctx, partPath, finalPath)
		}
		t.Cleanup(func() { convertPart = origConvert })

		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}
		select {
		case <-seg2Served:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for resumed session to record part-002")
		}
		readyDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(readyDeadline) {
			if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartIndex >= 2 && pv.PartReady {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); !ok || pv.PartIndex < 2 || !pv.PartReady {
			t.Fatalf("expected active session recording part-002, got ok=%v pv=%+v", ok, pv)
		}

		// Start RecoverOrphanParts concurrently while the resumed session is active.
		recoverDone := make(chan struct{})
		go func() {
			defer close(recoverDone)
			mgr.RecoverOrphanParts()
		}()
		select {
		case <-part1ConvertEntered:
		case <-time.After(5 * time.Second):
			t.Fatal("RecoverOrphanParts did not start converting part-001.mp4.part")
		}

		if overlapInEpilogue {
			// Pause runSessionLoop inside its epilogue (after finalizeState and
			// Status="partial", before saveSession and unregister), then release
			// part-001 conversion so commitRecoveredPart directly contends with
			// session teardown.
			mgr.mu.Lock()
			mgr.testBeforeSessionEndSave = func(dir string) {
				if cleanLiveDirKey(dir) != cleanLiveDirKey(itemDir) {
					return
				}
				doReleasePart1()
				select {
				case <-part1ConvertDone:
				case <-time.After(5 * time.Second):
				}
				// Give commitRecoveredPart time to hit lockItemDirCommit(itemDir)
				// while runSessionLoop is in its epilogue.
				time.Sleep(40 * time.Millisecond)
			}
			mgr.mu.Unlock()
		} else {
			// Let commitRecoveredPart complete into the still-active session right
			// before StopRecording triggers the epilogue.
			doReleasePart1()
			select {
			case <-recoverDone:
			case <-time.After(5 * time.Second):
				t.Fatal("RecoverOrphanParts did not finish before StopRecording")
			}
		}

		stopState, err := mgr.StopRecording(roomID)
		if err != nil {
			t.Fatalf("StopRecording: %v", err)
		}
		select {
		case <-recoverDone:
		case <-time.After(5 * time.Second):
			t.Fatal("RecoverOrphanParts did not complete after StopRecording")
		}
		mgr.Stop()

		if stopState.Recording {
			t.Fatalf("StopRecording returned Recording=true: %+v", stopState)
		}
		if stopState.StopReason != "user_stop" {
			t.Fatalf("StopRecording StopReason = %q, want user_stop", stopState.StopReason)
		}

		mgr.mu.Lock()
		finalMgrState := mgr.states[roomID]
		mgr.mu.Unlock()
		if finalMgrState.Recording {
			t.Fatalf("manager state flipped Recording back to true after stop: %+v", finalMgrState)
		}

		stateMu.Lock()
		sawStopped := false
		for i, ev := range stateEvents {
			if !ev.Recording && ev.StopReason == "user_stop" {
				sawStopped = true
				continue
			}
			if sawStopped && ev.Recording {
				t.Fatalf("stale onState(Recording=true) emitted at event %d after Recording=false: %+v", i, ev)
			}
		}
		stateMu.Unlock()
		if !sawStopped {
			t.Fatalf("expected onState with Recording=false/user_stop, got %d events", len(stateEvents))
		}

		key := library.CanonicalItemKey("bilibili", "live", sessionID)
		loaded, ok, err := lib.GetItem(key)
		if err != nil || !ok {
			t.Fatalf("GetItem(%s): ok=%v err=%v", key, ok, err)
		}
		if loaded.Status != "complete" {
			t.Fatalf("final item Status = %q, want complete (pending=%v missing=%+v)", loaded.Status, loaded.PendingParts, loaded.Missing)
		}
		if len(loaded.PendingParts) != 0 || len(loaded.Missing) != 0 {
			t.Fatalf("expected empty PendingParts & Missing, got pending=%v missing=%+v", loaded.PendingParts, loaded.Missing)
		}
		if loaded.Live == nil || loaded.Live.StopReason != "user_stop" {
			t.Fatalf("unexpected Live info: %+v", loaded.Live)
		}
		var segFiles []string
		for _, seg := range loaded.Live.Segments {
			segFiles = append(segFiles, seg.File)
		}
		if !slices.Equal(segFiles, []string{"part-001.mp4", "part-002.mp4"}) {
			t.Fatalf("final Live.Segments = %v, want [part-001.mp4 part-002.mp4]", segFiles)
		}
		var mediaFiles []string
		for _, mf := range loaded.Media {
			if mf.Role == "live_segment" {
				mediaFiles = append(mediaFiles, mf.Path)
			}
		}
		if !slices.Equal(mediaFiles, []string{"part-001.mp4", "part-002.mp4"}) {
			t.Fatalf("final Media live_segments = %v, want [part-001.mp4 part-002.mp4]", mediaFiles)
		}

		// Also verify item.json on disk matches SQLite.
		rawMeta, err := os.ReadFile(filepath.Join(itemDir, "item.json"))
		if err != nil {
			t.Fatalf("read item.json: %v", err)
		}
		var diskMeta library.ItemMetadata
		if err := json.Unmarshal(rawMeta, &diskMeta); err != nil {
			t.Fatalf("unmarshal item.json: %v", err)
		}
		if diskMeta.Status != "complete" || len(diskMeta.PendingParts) != 0 {
			t.Fatalf("disk item.json status=%q pending=%v, want complete & empty", diskMeta.Status, diskMeta.PendingParts)
		}
		if _, err := os.Stat(part1Path); !os.IsNotExist(err) {
			t.Fatalf("expected part-001.mp4.part removed, stat=%v", err)
		}
		for _, finalName := range []string{"part-001.mp4", "part-002.mp4"} {
			if fi, err := os.Stat(filepath.Join(itemDir, finalName)); err != nil || fi.Size() == 0 {
				t.Fatalf("expected non-empty %s on disk: err=%v", finalName, err)
			}
		}
	}

	t.Run("commitRecoveredPart overlaps session-end epilogue before saveSession and unregister", func(t *testing.T) {
		runCase(t, 93108, 23108, 1796608000, true)
	})

	t.Run("commitRecoveredPart commits just before session-end epilogue", func(t *testing.T) {
		runCase(t, 93109, 23109, 1796609000, false)
	})
}

func assertNoLiveTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".trace-live-") {
			t.Fatalf("unexpected leftover temp file %q in %s", entry.Name(), dir)
		}
	}
}
