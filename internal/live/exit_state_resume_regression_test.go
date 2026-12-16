package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/subscription"
)

func TestStopRecordingsForExitConcurrentAppClosedAndEvictedState(t *testing.T) {
	const (
		biliRoomID int64 = 92001
		biliUID    int64 = 22001
		biliSince  int64 = 1796501000

		dySecUID = "MS4wLjABAAAA_SYNTH_EXIT_DY1"
		dyWebRID = "888877776661"
		dyRoomID = "7510000000000000001"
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
	mgr.mu.Unlock()

	provider := newFakeDouyinLiveProvider()
	provider.statusFn = func(uid, cachedWebRID string, call int) (site.LiveStatus, error) {
		return site.LiveStatus{
			Site:       site.Douyin,
			AccountUID: dySecUID,
			RoomID:     dyRoomID,
			WebRID:     dyWebRID,
			Status:     site.LiveStateLive,
			Title:      "SynthExitDY",
			Uname:      "SynthDYCreator",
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

	// Barrier inside convertPart proves both Bilibili and Douyin sessions finalize
	// concurrently rather than serializing behind one another.
	var entered atomic.Int32
	bothEntered := make(chan struct{})
	var closeBarrierOnce sync.Once
	origConvert := convertPart
	convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
		if entered.Add(1) >= 2 {
			closeBarrierOnce.Do(func() { close(bothEntered) })
		}
		select {
		case <-bothEntered:
		case <-ctx.Done():
			return download.MuxTrackSummary{}, ctx.Err()
		case <-time.After(3 * time.Second):
			return download.MuxTrackSummary{}, fmt.Errorf("convertPart did not run concurrently across sessions")
		}
		return origConvert(ctx, partPath, finalPath)
	}
	t.Cleanup(func() {
		closeBarrierOnce.Do(func() { close(bothEntered) })
		convertPart = origConvert
	})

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
	if pvB, ok := mgr.RecordingPreview(fmt.Sprint(biliRoomID)); !ok || !pvB.PartReady {
		t.Fatalf("bilibili recording did not become ready: ok=%v pv=%+v", ok, pvB)
	}
	if pvD, ok := mgr.RecordingPreview("douyin:live:" + dyRoomID); !ok || !pvD.PartReady {
		t.Fatalf("douyin recording did not become ready: ok=%v pv=%+v", ok, pvD)
	}

	// Simulate an evicted m.states entry before exit: StopRecordingsForExit must
	// still find and stop the session directly from m.sessions.
	mgr.mu.Lock()
	delete(mgr.states, biliRoomID)
	mgr.mu.Unlock()

	if err := mgr.StopRecordingsForExit(5 * time.Second); err != nil {
		t.Fatalf("StopRecordingsForExit failed: %v", err)
	}
	if got := entered.Load(); got != 2 {
		t.Fatalf("expected 2 concurrent convertPart entries, got %d", got)
	}

	biliKey := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", biliRoomID, biliSince))
	biliMeta, ok, err := lib.GetItem(biliKey)
	if err != nil || !ok || biliMeta.Live == nil {
		t.Fatalf("reload bilibili item: ok=%v err=%v", ok, err)
	}
	if biliMeta.Live.StopReason != "app_closed" {
		t.Fatalf("bilibili StopReason = %q, want app_closed", biliMeta.Live.StopReason)
	}
	if len(biliMeta.Live.Segments) != 1 || biliMeta.Live.Segments[0].File != "part-001.mp4" {
		t.Fatalf("bilibili segments = %+v, want [part-001.mp4]", biliMeta.Live.Segments)
	}

	dyKey := library.CanonicalItemKey("douyin", "live", dyRoomID)
	dyMeta, ok, err := lib.GetItem(dyKey)
	if err != nil || !ok || dyMeta.Live == nil {
		t.Fatalf("reload douyin item: ok=%v err=%v", ok, err)
	}
	if dyMeta.Live.StopReason != "app_closed" {
		t.Fatalf("douyin StopReason = %q, want app_closed", dyMeta.Live.StopReason)
	}
	if len(dyMeta.Live.Segments) != 1 || dyMeta.Live.Segments[0].File != "part-001.mp4" {
		t.Fatalf("douyin segments = %+v, want [part-001.mp4]", dyMeta.Live.Segments)
	}

	mgr.mu.Lock()
	_, biliSuppressed := mgr.stoppedBroadcasts[biliRoomID]
	dySuppressed := mgr.douyinStoppedRooms[dyRoomID]
	biliState := mgr.states[biliRoomID]
	remainingSessions := len(mgr.sessions)
	mgr.mu.Unlock()

	if biliSuppressed {
		t.Fatal("StopRecordingsForExit must not record stoppedBroadcasts")
	}
	if dySuppressed {
		t.Fatal("StopRecordingsForExit must not record douyinStoppedRooms")
	}
	if remainingSessions != 0 {
		t.Fatalf("expected all sessions stopped, remaining=%d", remainingSessions)
	}
	if biliState.RoomID != biliRoomID || biliState.UID != biliUID || biliState.RoomKey != fmt.Sprintf("bilibili:live:%d", biliRoomID) || biliState.StopReason != "app_closed" || biliState.Recording {
		t.Fatalf("finalized bilibili state after evicted m.states = %+v", biliState)
	}
}

func TestStopRecordingsForExitHonorsDeadlineWithoutConvertFailed(t *testing.T) {
	const (
		roomID    int64 = 92003
		uid       int64 = 22003
		liveSince int64 = 1796503000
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
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n"))
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

	mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	mgr.mu.Lock()
	mgr.hlsPollInterval = 15 * time.Millisecond
	mgr.mu.Unlock()

	var convertCanceled atomic.Bool
	origConvert := convertPart
	convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
		<-ctx.Done()
		convertCanceled.Store(true)
		return download.MuxTrackSummary{}, ctx.Err()
	}
	t.Cleanup(func() { convertPart = origConvert })

	if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartReady {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	start := time.Now()
	exitErr := mgr.StopRecordingsForExit(150 * time.Millisecond)
	elapsed := time.Since(start)
	if exitErr == nil {
		t.Fatal("expected timeout error from StopRecordingsForExit on hung conversion")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("StopRecordingsForExit took %v, expected bounded exit near 150ms", elapsed)
	}
	if !convertCanceled.Load() {
		t.Fatal("expected hung convertPart to be canceled by exit deadline")
	}

	itemKey := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince))
	meta, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if meta.Live.StopReason != "app_closed" {
		t.Fatalf("StopReason = %q, want app_closed", meta.Live.StopReason)
	}
	if len(meta.PendingParts) == 0 {
		t.Fatalf("expected .part preserved in PendingParts, got %+v", meta)
	}
	for _, inc := range meta.Live.Incidents {
		if inc.Kind == library.LiveIncidentConvertFailed {
			t.Fatalf("exit deadline interruption must not record convert_failed: %+v", inc)
		}
	}
}

// Regression for #415: under -race or slow disk flush, session-end manifest
// persistence after exit-deadline cancellation must complete within the bounded
// exit grace window so StopReason="app_closed" is already durable when
// StopRecordingsForExit returns.
func TestStopRecordingsForExitSlowSavePersistsAppClosedWithinGrace(t *testing.T) {
	const (
		roomID    int64 = 92004
		uid       int64 = 22004
		liveSince int64 = 1796504000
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
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n"))
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

	mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	mgr.mu.Lock()
	mgr.hlsPollInterval = 15 * time.Millisecond
	// Simulate a slow disk / -race manifest flush exceeding the historical 200ms grace window.
	mgr.testBeforeSessionEndSave = func(string) {
		time.Sleep(250 * time.Millisecond)
	}
	mgr.mu.Unlock()

	var convertCanceled atomic.Bool
	origConvert := convertPart
	convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
		<-ctx.Done()
		convertCanceled.Store(true)
		return download.MuxTrackSummary{}, ctx.Err()
	}
	t.Cleanup(func() { convertPart = origConvert })

	if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartReady {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	start := time.Now()
	exitErr := mgr.StopRecordingsForExit(150 * time.Millisecond)
	elapsed := time.Since(start)
	if exitErr == nil {
		t.Fatal("expected timeout error from StopRecordingsForExit on hung conversion")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("StopRecordingsForExit took %v, expected bounded exit within grace window", elapsed)
	}
	if !convertCanceled.Load() {
		t.Fatal("expected hung convertPart to be canceled by exit deadline")
	}

	itemKey := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince))
	meta, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if meta.Live.StopReason != "app_closed" {
		t.Fatalf("StopReason = %q, want app_closed", meta.Live.StopReason)
	}
	if len(meta.PendingParts) == 0 {
		t.Fatalf("expected .part preserved in PendingParts, got %+v", meta)
	}
	for _, inc := range meta.Live.Incidents {
		if inc.Kind == library.LiveIncidentConvertFailed {
			t.Fatalf("exit deadline interruption must not record convert_failed: %+v", inc)
		}
	}
}

// Regression for #415: even if the bounded exit grace window genuinely expires
// before the interrupted session flushes item.json (leaving StopReason==""),
// next-startup RecoverOrphanParts must recover the preserved .part and backfill
// StopReason="app_closed" and EndedAt.
func TestStopRecordingsForExitGraceExpiredRecoveryBackfillsAppClosed(t *testing.T) {
	const (
		roomID    int64 = 92005
		uid       int64 = 22005
		liveSince int64 = 1796505000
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
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n"))
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

	mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL

	saveEntered := make(chan struct{})
	releaseSave := make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	doRelease := func() { releaseOnce.Do(func() { close(releaseSave) }) }
	t.Cleanup(doRelease)

	mgr.mu.Lock()
	mgr.hlsPollInterval = 15 * time.Millisecond
	mgr.exitGraceTimeout = 30 * time.Millisecond
	mgr.testBeforeSessionEndSave = func(string) {
		enteredOnce.Do(func() { close(saveEntered) })
		<-releaseSave
	}
	mgr.mu.Unlock()

	origConvert := convertPart
	convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
		<-ctx.Done()
		return download.MuxTrackSummary{}, ctx.Err()
	}
	restoreConvert := func() { convertPart = origConvert }
	t.Cleanup(restoreConvert)

	if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartReady {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	exitErr := mgr.StopRecordingsForExit(80 * time.Millisecond)
	if exitErr == nil {
		t.Fatal("expected timeout error when exit grace expires")
	}
	select {
	case <-saveEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for session to reach testBeforeSessionEndSave")
	}

	// Snapshot the grace-expired item state on disk (StopReason still empty, .part still pending).
	itemKey := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince))
	preRecovery, ok, err := lib.GetItem(itemKey)
	if err != nil || !ok || preRecovery.Live == nil {
		t.Fatalf("GetItem pre-recovery: ok=%v err=%v", ok, err)
	}
	if preRecovery.Live.StopReason != "" {
		t.Fatalf("expected empty StopReason before final save completes, got %q", preRecovery.Live.StopReason)
	}
	if len(preRecovery.PendingParts) == 0 {
		t.Fatalf("expected preserved PendingParts before recovery, got %+v", preRecovery)
	}

	// Copy the grace-expired item directory into a fresh library store representing
	// next startup after process exit, then unblock and stop the old manager.
	mgr2, lib2, _, _, _ := setupLiveTestHarness(t, http.NewServeMux())
	relDir, err := filepath.Rel(lib.CacheDir(), preRecovery.ItemDir)
	if err != nil {
		t.Fatalf("filepath.Rel: %v", err)
	}
	dstDir := filepath.Join(lib2.CacheDir(), relDir)
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		t.Fatalf("MkdirAll dstDir: %v", err)
	}
	entries, err := os.ReadDir(preRecovery.ItemDir)
	if err != nil {
		t.Fatalf("ReadDir preRecovery.ItemDir: %v", err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		data, rErr := os.ReadFile(filepath.Join(preRecovery.ItemDir, entry.Name()))
		if rErr != nil {
			t.Fatalf("ReadFile %s: %v", entry.Name(), rErr)
		}
		if wErr := os.WriteFile(filepath.Join(dstDir, entry.Name()), data, 0o600); wErr != nil {
			t.Fatalf("WriteFile %s: %v", entry.Name(), wErr)
		}
	}

	doRelease()
	mgr.Stop()
	restoreConvert()

	if _, err := lib2.RefreshIndex(); err != nil {
		t.Fatalf("lib2.RefreshIndex: %v", err)
	}
	mgr2.RecoverOrphanParts()

	recovered, ok, err := lib2.GetItem(itemKey)
	if err != nil || !ok || recovered.Live == nil {
		t.Fatalf("GetItem post-recovery: ok=%v err=%v", ok, err)
	}
	if recovered.Status != "complete" {
		t.Fatalf("post-recovery Status = %q, want complete (pending=%v missing=%+v)", recovered.Status, recovered.PendingParts, recovered.Missing)
	}
	if recovered.Live.StopReason != "app_closed" {
		t.Fatalf("post-recovery StopReason = %q, want app_closed", recovered.Live.StopReason)
	}
	if recovered.Live.EndedAt == "" {
		t.Fatal("post-recovery EndedAt is empty, want RFC3339 timestamp")
	}
	if len(recovered.PendingParts) != 0 || len(recovered.Live.Segments) != 1 || recovered.Live.Segments[0].File != "part-001.mp4" {
		t.Fatalf("unexpected post-recovery segments: pending=%v segs=%+v", recovered.PendingParts, recovered.Live.Segments)
	}
}

func TestBilibiliStatusEmptyOrPartialPreservesActiveSessionState(t *testing.T) {
	t.Parallel()
	const (
		roomID    int64 = 92002
		uid       int64 = 22002
		otherUID  int64 = 22099
		liveSince int64 = 1796502000
	)
	initBytes, fragBytes := regressionLiveSamples(t)
	var statusMode atomic.Int32 // 0=normal, 1=empty array data:[], 2=partial map omitting active uid
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"room_id": roomID, "uid": uid, "live_status": 1, "live_time": liveSince},
		})
	})
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		switch statusMode.Load() {
		case 1:
			_, _ = w.Write([]byte(`{"code":0,"data":[]}`))
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					fmt.Sprint(otherUID): map[string]any{
						"uid":         otherUID,
						"room_id":     92099,
						"uname":       "OtherCreator",
						"title":       "OtherRoom",
						"live_status": 0,
					},
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					fmt.Sprint(uid): map[string]any{
						"uid":         uid,
						"room_id":     roomID,
						"uname":       "SynthActiveCreator",
						"title":       "SynthActiveRoom",
						"live_status": 1,
						"live_time":   liveSince,
					},
				},
			})
		}
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
	})
	mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n"))
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

	mgr, _, subMgr, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	mgr.mu.Lock()
	mgr.hlsPollInterval = 15 * time.Millisecond
	mgr.mu.Unlock()

	// v2 multi-account subscription has sub.RoomID == 0, which previously caused key = -uid.
	if _, err := subMgr.Create("synth-active-sub", "", []subscription.AccountRef{
		{Site: "bilibili", UID: fmt.Sprint(uid), Name: "SynthActiveCreator"},
		{Site: "bilibili", UID: fmt.Sprint(otherUID), Name: "OtherCreator"},
	}, subscription.SubRules{ScheduledCheck: true, AutoRecord: true}); err != nil {
		t.Fatalf("Create subscription: %v", err)
	}

	if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); ok && pv.PartReady {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	checkActiveVisible := func(stage string) {
		t.Helper()
		mgr.mu.Lock()
		st, hasActiveKey := mgr.states[roomID]
		_, hasNegKey := mgr.states[-uid]
		mgr.mu.Unlock()
		if !hasActiveKey {
			t.Fatalf("[%s] m.states[%d] was evicted during active recording", stage, roomID)
		}
		if hasNegKey {
			t.Fatalf("[%s] unexpected negative UID state key m.states[%d] created while recording", stage, -uid)
		}
		if st.RoomID != roomID || st.UID != uid || !st.Recording || st.RoomKey != fmt.Sprintf("bilibili:live:%d", roomID) {
			t.Fatalf("[%s] corrupted active state: %+v", stage, st)
		}
		if st.Title == "" || st.Uname == "" {
			t.Fatalf("[%s] lost room title/uname: %+v", stage, st)
		}

		rooms := mgr.ListRooms()
		found := false
		for _, r := range rooms {
			if r.RoomID == roomID {
				found = true
				if !r.Recording || r.UID != uid || r.RoomKey != fmt.Sprintf("bilibili:live:%d", roomID) {
					t.Fatalf("[%s] ListRooms returned bad state: %+v", stage, r)
				}
			}
		}
		if !found {
			t.Fatalf("[%s] ListRooms omitted active recording room %d: %+v", stage, roomID, rooms)
		}
		if cached, ok := mgr.CachedAccountState(site.Bilibili, fmt.Sprint(uid)); !ok || !cached.Recording || cached.RoomID != roomID {
			t.Fatalf("[%s] CachedAccountState = ok=%v st=%+v", stage, ok, cached)
		}
	}

	// 1. Upstream returns empty JSON array "data": [] on PollNow (force=true).
	statusMode.Store(1)
	if _, err := mgr.PollNow(context.Background()); err != nil {
		t.Fatalf("PollNow empty data[]: %v", err)
	}
	checkActiveVisible("PollNow empty data[]")

	// 2. Upstream returns partial map omitting active UID on RefreshForAccounts (force=false, uncached).
	mgr.mu.Lock()
	delete(mgr.statusCache, uid)
	mgr.mu.Unlock()
	statusMode.Store(2)
	if _, err := mgr.RefreshForAccounts(context.Background(), []int64{uid, otherUID}); err != nil {
		t.Fatalf("RefreshForAccounts partial map: %v", err)
	}
	checkActiveVisible("RefreshForAccounts partial map")

	// 3. Even if m.states[roomID] were manually removed or zeroed, ListRooms() and
	// addSessionBytes() must still surface and repair the active session identity.
	mgr.mu.Lock()
	sess := mgr.bilibiliSessionLocked(roomID)
	delete(mgr.states, roomID)
	mgr.mu.Unlock()

	rooms := mgr.ListRooms()
	var recovered *RoomState
	for i := range rooms {
		if rooms[i].RoomID == roomID {
			recovered = &rooms[i]
			break
		}
	}
	if recovered == nil || !recovered.Recording || recovered.UID != uid || recovered.RoomKey != fmt.Sprintf("bilibili:live:%d", roomID) {
		t.Fatalf("ListRooms failed to include active session missing from m.states: %+v", rooms)
	}

	mgr.mu.Lock()
	mgr.states[roomID] = RoomState{} // zero-valued entry
	sess.reportAt = mgr.nowLocked().Add(-2 * time.Second)
	mgr.mu.Unlock()
	mgr.addSessionBytes(sess, 2048)

	mgr.mu.Lock()
	repaired := mgr.states[roomID]
	mgr.mu.Unlock()
	if repaired.RoomID != roomID || repaired.UID != uid || repaired.Uname == "" || repaired.Title == "" || repaired.RoomKey != fmt.Sprintf("bilibili:live:%d", roomID) || !repaired.Recording {
		t.Fatalf("addSessionBytes failed to repopulate zero-valued state: %+v", repaired)
	}

	if err := mgr.StopRecordingsForExit(5 * time.Second); err != nil {
		t.Fatalf("StopRecordingsForExit cleanup: %v", err)
	}
}

func TestStartRecordingResumeSequenceBaselineByPriorStopReason(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)

	t.Run("prior user_stop resets sequence baseline and detects only post-resume drops", func(t *testing.T) {
		const (
			roomID    int64 = 92011
			uid       int64 = 22011
			liveSince int64 = 1796511000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string
		var playlistCalls atomic.Int32

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			n := playlistCalls.Add(1)
			if n == 1 {
				// First segment after manual stop jumps 100 -> 160 (60s manual pause);
				// must NOT be reported as lost_segments.
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:160\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg160.m4s\n"))
				return
			}
			// Second playlist has a genuine 2-segment drop (160 -> 163) AFTER resume.
			stillLive.Store(false)
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:163\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg163.m4s\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

		mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		mgr.SetNowFunc(func() time.Time { return now })
		mgr.mu.Lock()
		mgr.hlsPollInterval = 10 * time.Millisecond
		mgr.reconnectWait = 10 * time.Millisecond
		mgr.mu.Unlock()

		sessionID := fmt.Sprintf("%d:%d", roomID, liveSince)
		itemDir := filepath.Join(lib.CacheDir(), "bilibili", fmt.Sprint(uid), "lives", fmt.Sprintf("%d-%d", roomID, liveSince))
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveItem(itemDir, library.ItemMetadata{
			Version: 1,
			ID:      "live:" + sessionID,
			Site:    "bilibili",
			Kind:    "live",
			Status:  "complete",
			Title:   "Manual Stop Resume Test",
			PubTs:   liveSince,
			Author:  library.ItemAuthor{Mid: uid, Name: "Streamer22011"},
			Live: &library.LiveRecordingInfo{
				RoomID:         roomID,
				LiveSince:      liveSince,
				StartedAt:      now.Add(-10 * time.Minute).Format(time.RFC3339),
				EndedAt:        now.Add(-60 * time.Second).Format(time.RFC3339),
				StopReason:     "user_stop",
				LastSequence:   100,
				LastSequenceAt: now.Add(-60 * time.Second).Format(time.RFC3339Nano),
				HasSequence:    true,
			},
		}); err != nil {
			t.Fatalf("seed user_stop item: %v", err)
		}

		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording resume after user_stop: %v", err)
		}
		waitLiveRecordingDone(t, mgr, roomID)

		meta, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", sessionID))
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("reload resumed item: ok=%v err=%v", ok, err)
		}
		lost := 0
		for _, inc := range meta.Live.Incidents {
			if inc.Kind == library.LiveIncidentLostSegments {
				lost += inc.LostSegments
			}
		}
		if lost != 2 {
			t.Fatalf("lost_segments after user_stop resume = %d, want 2 (only post-resume 160->163 drop, incidents=%+v)", lost, meta.Live.Incidents)
		}
	})

	t.Run("prior app_closed keeps sequence baseline and reports genuine restart gap", func(t *testing.T) {
		const (
			roomID    int64 = 92012
			uid       int64 = 22012
			liveSince int64 = 1796512000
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
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:106\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg106.m4s\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg106.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

		mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		mgr.SetNowFunc(func() time.Time { return now })
		mgr.mu.Lock()
		mgr.hlsPollInterval = 10 * time.Millisecond
		mgr.reconnectWait = 10 * time.Millisecond
		mgr.mu.Unlock()

		sessionID := fmt.Sprintf("%d:%d", roomID, liveSince)
		itemDir := filepath.Join(lib.CacheDir(), "bilibili", fmt.Sprint(uid), "lives", fmt.Sprintf("%d-%d", roomID, liveSince))
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveItem(itemDir, library.ItemMetadata{
			Version: 1,
			ID:      "live:" + sessionID,
			Site:    "bilibili",
			Kind:    "live",
			Status:  "complete",
			Title:   "App Closed Resume Test",
			PubTs:   liveSince,
			Author:  library.ItemAuthor{Mid: uid, Name: "Streamer22012"},
			Live: &library.LiveRecordingInfo{
				RoomID:         roomID,
				LiveSince:      liveSince,
				StartedAt:      now.Add(-10 * time.Minute).Format(time.RFC3339),
				EndedAt:        now.Add(-10 * time.Second).Format(time.RFC3339),
				StopReason:     "app_closed",
				LastSequence:   100,
				LastSequenceAt: now.Add(-10 * time.Second).Format(time.RFC3339Nano),
				HasSequence:    true,
			},
		}); err != nil {
			t.Fatalf("seed app_closed item: %v", err)
		}

		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording resume after app_closed: %v", err)
		}
		waitLiveRecordingDone(t, mgr, roomID)

		meta, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", sessionID))
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("reload resumed item: ok=%v err=%v", ok, err)
		}
		lost := 0
		for _, inc := range meta.Live.Incidents {
			if inc.Kind == library.LiveIncidentLostSegments {
				lost += inc.LostSegments
			}
		}
		if lost != 5 {
			t.Fatalf("lost_segments after app_closed resume = %d, want 5 (incidents=%+v)", lost, meta.Live.Incidents)
		}
	})
}

func TestDouyinPollPrioritizesRecentAppClosedAndStartsImmediately(t *testing.T) {
	t.Parallel()
	flvBytes := buildSyntheticFLVBytes(t, "avc", 8)
	flvDone := make(chan struct{})
	var closeFlvOnce sync.Once
	t.Cleanup(func() {
		closeFlvOnce.Do(func() { close(flvDone) })
	})

	mux := http.NewServeMux()
	mux.HandleFunc("/live/priority.flv", func(w http.ResponseWriter, r *http.Request) {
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

	mgr, lib, subMgr, srv, _ := setupLiveTestHarness(t, mux)
	now := time.Date(2026, 12, 5, 14, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time { return now })
	// 3 checks per 3-minute round so only the top 3 accounts fit in Round 1.
	mgr.SetDouyinLiveGap(time.Minute)

	uid := func(i int) string { return fmt.Sprintf("MS4wLjABAAAA_SYNTH_PRIO_%02d", i) }
	accounts := make([]subscription.AccountRef, 0, 6)
	for i := 0; i < 6; i++ {
		accounts = append(accounts, subscription.AccountRef{Site: "douyin", UID: uid(i), Name: fmt.Sprintf("Creator%d", i)})
	}
	if _, err := subMgr.Create("dy-prio", "", accounts, subscription.SubRules{ScheduledCheck: true, AutoRecord: true}); err != nil {
		t.Fatal(err)
	}

	seedLive := func(secUID, roomID string, pubTs int64, stopReason string, endedAt time.Time) {
		t.Helper()
		dir := filepath.Join(lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "lives", roomID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveItem(dir, library.ItemMetadata{
			Version: 1,
			ID:      "live:" + roomID,
			Site:    "douyin",
			Kind:    "live",
			Status:  "complete",
			Title:   "Seed " + roomID,
			PubTs:   pubTs,
			Author:  library.ItemAuthor{Site: "douyin", UID: secUID, Name: secUID},
			Live: &library.LiveRecordingInfo{
				RoomIDStr:  roomID,
				LiveSince:  pubTs,
				StartedAt:  time.Unix(pubTs, 0).UTC().Format(time.RFC3339),
				EndedAt:    endedAt.UTC().Format(time.RFC3339),
				StopReason: stopReason,
			},
		}); err != nil {
			t.Fatalf("seed douyin live item %s: %v", roomID, err)
		}
	}

	// uid(4): most recently app_closed (2m ago) -> MUST be checked 1st & started live immediately.
	seedLive(uid(4), "7520000000000000004", now.Add(-40*time.Minute).Unix(), "app_closed", now.Add(-2*time.Minute))
	// uid(3): earlier app_closed (10m ago) -> MUST be checked 2nd.
	seedLive(uid(3), "7520000000000000003", now.Add(-50*time.Minute).Unix(), "app_closed", now.Add(-10*time.Minute))
	// uid(2): recent user_stop (1m ago) -> must NOT be prioritized.
	seedLive(uid(2), "7520000000000000002", now.Add(-35*time.Minute).Unix(), "user_stop", now.Add(-1*time.Minute))
	// uid(5): stale app_closed (45m ago, outside 30m window) -> must NOT be prioritized.
	seedLive(uid(5), "7520000000000000005", now.Add(-90*time.Minute).Unix(), "app_closed", now.Add(-45*time.Minute))
	// uid(1): older app_closed + newer ended broadcast -> latest is ended, must NOT be prioritized.
	seedLive(uid(1), "7520000000000000010", now.Add(-60*time.Minute).Unix(), "app_closed", now.Add(-8*time.Minute))
	seedLive(uid(1), "7520000000000000011", now.Add(-20*time.Minute).Unix(), "ended", now.Add(-1*time.Minute))

	var orderMu sync.Mutex
	var pollOrder []string
	var startedBeforeSecondPoll atomic.Bool
	gapWaits := 0
	mgr.douyinGapWait = func(_ context.Context, _ time.Duration) bool {
		gapWaits++
		if gapWaits == 1 {
			// Right after checking uid(4) and before polling the 2nd account, uid(4)
			// must already have started recording rather than waiting for round end.
			mgr.mu.Lock()
			rec := mgr.isDouyinAccountRecordingLocked(uid(4))
			mgr.mu.Unlock()
			startedBeforeSecondPoll.Store(rec)
		}
		return true
	}

	const liveRoom4 = "7520000000000000004"
	const webRID4 = "999900001114"
	provider := &combinedFakeDouyinProvider{
		fakeDouyinLiveProvider: newFakeDouyinLiveProvider(),
		combinedStatusFn: func(u, cachedWebRID string, codecOrder []string, call int) (site.LiveStatus, site.LiveStreamPlan, error) {
			orderMu.Lock()
			pollOrder = append(pollOrder, u)
			orderMu.Unlock()
			if u == uid(4) {
				st := site.LiveStatus{
					Site:       site.Douyin,
					AccountUID: u,
					RoomID:     liveRoom4,
					WebRID:     webRID4,
					Status:     site.LiveStateLive,
					Title:      "Priority Resume Room",
					Uname:      "Creator4",
					LiveSince:  now.Add(-40 * time.Minute).Unix(),
				}
				plan := site.LiveStreamPlan{
					Site:        site.Douyin,
					AccountUID:  u,
					RoomID:      liveRoom4,
					WebRID:      webRID4,
					Status:      site.LiveStateLive,
					Transport:   site.LiveTransportHTTPFLV,
					Protocol:    "http_stream",
					Format:      "flv",
					Codec:       "avc",
					Quality:     10000,
					QualityName: "原画",
					URLs:        []string{srv.URL + "/live/priority.flv"},
					Media:       site.DouyinLiveTransport("Mozilla/5.0 Test", true),
				}
				return st, plan, nil
			}
			return site.LiveStatus{
				Site:       site.Douyin,
				AccountUID: u,
				Status:     site.LiveStateOffline,
			}, site.LiveStreamPlan{}, nil
		},
		combinedStreamFn: func(u, roomOrWebRID string, codecOrder []string, call int) (site.LiveStreamPlan, site.LiveStatus, error) {
			t.Errorf("unexpected extra SelectLiveStreamWithStatus call for %s", u)
			return site.LiveStreamPlan{}, site.LiveStatus{}, fmt.Errorf("unexpected call")
		},
	}
	mgr.RegisterSiteProvider(provider)

	// Round 1: checks uid(4), uid(3), uid(0) — strictly 3 requests (0 extra).
	if _, err := mgr.PollDouyinAutoRecordNow(context.Background()); err != nil {
		t.Fatalf("PollDouyinAutoRecordNow round 1: %v", err)
	}
	wantRound1 := []string{uid(4), uid(3), uid(0)}
	if !slices.Equal(pollOrder, wantRound1) {
		t.Fatalf("round 1 poll order = %v, want %v", pollOrder, wantRound1)
	}
	if !startedBeforeSecondPoll.Load() {
		t.Fatal("prioritized live account uid(4) must start recording immediately before polling subsequent accounts")
	}
	if got := provider.combinedStatusCalls.Load(); got != 3 {
		t.Fatalf("round 1 combinedStatusCalls = %d, want 3 (zero extra requests)", got)
	}

	// Stop uid(4)'s active recording cleanly before Round 2.
	if err := mgr.StopRecordingsForExit(5 * time.Second); err != nil {
		t.Fatalf("StopRecordingsForExit: %v", err)
	}
	// Reset stopping flag for Round 2 verification (uid(3) was checked offline in Round 1,
	// so it must NOT be prioritized ahead of never-checked uid(1), uid(2), uid(5)).
	mgr.mu.Lock()
	mgr.stopping = false
	mgr.stopDeadline = time.Time{}
	delete(mgr.douyinRoomHints, uid(4))
	mgr.mu.Unlock()

	now = now.Add(3 * time.Minute)
	pollOrder = nil
	if _, err := mgr.PollDouyinAutoRecordNow(context.Background()); err != nil {
		t.Fatalf("PollDouyinAutoRecordNow round 2: %v", err)
	}
	// Round 2 checks never-polled accounts (uid(1), uid(2), uid(5)) rather than re-prioritizing uid(3).
	for _, checked := range pollOrder {
		if checked == uid(3) {
			t.Fatalf("round 2 must not re-prioritize already-checked offline account uid(3): order=%v", pollOrder)
		}
	}
	if !slices.Contains(pollOrder, uid(1)) || !slices.Contains(pollOrder, uid(2)) || !slices.Contains(pollOrder, uid(5)) {
		t.Fatalf("round 2 expected unchecked accounts uid(1), uid(2), uid(5), got %v", pollOrder)
	}
}
