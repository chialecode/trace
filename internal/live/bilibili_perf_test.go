package live

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/subscription"
)

func TestBilibiliReconnectSkipsRoomInitWhenPlayInfoReturnsLiveTime(t *testing.T) {
	t.Parallel()
	const (
		roomID    int64 = 99201
		uid       int64 = 9201
		liveSince int64 = 1794024000
	)
	initBytes, fragBytes := regressionLiveSamples(t)
	var roomInitCalls atomic.Int32
	var playInfoCalls atomic.Int32
	var m3u8Hits atomic.Int32
	var playInfoLiveTime atomic.Int64
	playInfoLiveTime.Store(liveSince)
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, r *http.Request) {
		roomInitCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id":     roomID,
				"uid":         uid,
				"live_status": 1,
				"live_time":   liveSince,
			},
		})
	})
	mux.HandleFunc("/room/v1/Room/get_info", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id":     roomID,
				"uid":         uid,
				"title":       "Reconnect Dedup Test",
				"live_status": 1,
			},
		})
	})
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"9201": map[string]any{
					"uid":         uid,
					"room_id":     roomID,
					"uname":       "Streamer9201",
					"title":       "Reconnect Dedup Test",
					"live_status": 1,
					"live_time":   liveSince,
				},
			},
		})
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		playInfoCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"room_id":     roomID,
				"uid":         uid,
				"live_status": 1,
				"live_time":   playInfoLiveTime.Load(),
				"playurl_info": map[string]any{"playurl": map[string]any{"stream": []map[string]any{{
					"protocol_name": "http_hls",
					"format": []map[string]any{{"format_name": "fmp4", "codec": []map[string]any{{
						"codec_name": "avc", "current_qn": 10000, "base_url": "/hls/index.m3u8",
						"url_info": []map[string]any{{"host": srvURL, "extra": ""}},
					}}}},
				}}}},
			},
		})
	})
	mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		switch m3u8Hits.Add(1) {
		case 1:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1,\n/hls/seg1.m4s\n"))
		case 2:
			// Mid-stream 502 triggers reconnect #1 (same live_time -> must NOT call RoomInit!).
			w.WriteHeader(http.StatusBadGateway)
		case 3:
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:2\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1,\n/hls/seg2.m4s\n"))
		default:
			// Mid-stream 502 triggers reconnect #2 with a NEW live_time -> must end session with 0 RoomInit calls!
			playInfoLiveTime.Store(liveSince + 3600)
			w.WriteHeader(http.StatusBadGateway)
		}
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg1.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(fragBytes) })
	mux.HandleFunc("/hls/seg2.m4s", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(fragBytes) })

	mgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	mgr.mu.Lock()
	mgr.hlsPollInterval = 15 * time.Millisecond
	mgr.reconnectWait = 15 * time.Millisecond
	mgr.mu.Unlock()

	if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	done := waitUntilRoomIdle(t, mgr, "bilibili:live:99201", 6*time.Second)

	// StartRecording calls RoomInit once; both mid-stream reconnects must make 0 RoomInit calls!
	if got := roomInitCalls.Load(); got != 1 {
		t.Fatalf("room_init calls = %d, want 1 (0 calls during reconnects)", got)
	}
	if playInfoCalls.Load() != 3 {
		t.Fatalf("getRoomPlayInfo calls = %d, want 3 (initial + 2 reconnects)", playInfoCalls.Load())
	}
	if done.RecordSegments != 2 || done.StopReason != "ended" {
		t.Fatalf("unexpected final state: segments=%d stopReason=%q", done.RecordSegments, done.StopReason)
	}
}

func TestBilibiliPollOverlapHonorsStatusCacheWhilePollNowForces(t *testing.T) {
	t.Parallel()
	var statusCalls atomic.Int32
	var clockMu sync.Mutex
	fakeNow := time.Unix(1700000000, 0).UTC()

	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		statusCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"9301": map[string]any{
					"uid":         9301,
					"room_id":     99301,
					"uname":       "Streamer9301",
					"title":       "Offline Room",
					"live_status": 0,
				},
			},
		})
	})

	mgr, _, subStore, _, _ := setupLiveTestHarness(t, mux)
	mgr.mu.Lock()
	mgr.nowFunc = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	mgr.mu.Unlock()

	if _, err := subStore.Upsert(subscription.Subscription{
		Site:   string(site.Bilibili),
		Mid:    9301,
		Uname:  "Streamer9301",
		RoomID: 99301,
	}); err != nil {
		t.Fatalf("subStore.Upsert: %v", err)
	}

	// 1. RefreshForAccounts populates statusCache at t=0.
	if _, err := mgr.RefreshForAccounts(context.Background(), []int64{9301}); err != nil {
		t.Fatalf("RefreshForAccounts: %v", err)
	}
	if statusCalls.Load() != 1 {
		t.Fatalf("statusCalls after RefreshForAccounts = %d, want 1", statusCalls.Load())
	}

	// 2. Overlapping background pollLoop call at t+15s (within 55s pollCacheTTL) -> 0 duplicate API calls!
	clockMu.Lock()
	fakeNow = fakeNow.Add(15 * time.Second)
	clockMu.Unlock()
	if _, err := mgr.refreshAccountsWithTTL(context.Background(), []int64{9301}, true, false, true, 55*time.Second); err != nil {
		t.Fatalf("overlapping poll refreshAccountsWithTTL: %v", err)
	}
	if statusCalls.Load() != 1 {
		t.Fatalf("overlapping poll made redundant API call: statusCalls = %d, want 1", statusCalls.Load())
	}

	// 3. Explicit manual PollNow at t+16s (force=true) MUST bypass cache and query upstream!
	clockMu.Lock()
	fakeNow = fakeNow.Add(time.Second)
	clockMu.Unlock()
	if _, err := mgr.PollNow(context.Background()); err != nil {
		t.Fatalf("PollNow: %v", err)
	}
	if statusCalls.Load() != 2 {
		t.Fatalf("manual PollNow should force upstream call: statusCalls = %d, want 2", statusCalls.Load())
	}

	// 4. Normal scheduled 60s poll tick at t+76s (60s after PollNow, >= 55s TTL) DOES query upstream!
	clockMu.Lock()
	fakeNow = fakeNow.Add(60 * time.Second)
	clockMu.Unlock()
	if _, err := mgr.refreshAccountsWithTTL(context.Background(), []int64{9301}, true, false, true, 55*time.Second); err != nil {
		t.Fatalf("scheduled poll refreshAccountsWithTTL: %v", err)
	}
	if statusCalls.Load() != 3 {
		t.Fatalf("scheduled 60s poll should refresh: statusCalls = %d, want 3", statusCalls.Load())
	}
}

func TestBilibiliStartRecordingPaidRoomStopsAtRoomInitWithoutPlayInfo(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		isSP        int
		specialType int
	}{
		{name: "is_sp_1", isSP: 1, specialType: 0},
		{name: "special_type_1", isSP: 0, specialType: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var roomInitCalls atomic.Int32
			var statusCalls atomic.Int32
			var playInfoCalls atomic.Int32

			mux := http.NewServeMux()
			mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, r *http.Request) {
				roomInitCalls.Add(1)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"room_id":      99401,
						"uid":          9401,
						"live_status":  1,
						"live_time":    1794024000,
						"is_sp":        tc.isSP,
						"special_type": tc.specialType,
					},
				})
			})
			mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
				statusCalls.Add(1)
				http.NotFound(w, r)
			})
			mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
				playInfoCalls.Add(1)
				http.NotFound(w, r)
			})

			mgr, _, _, _, _ := setupLiveTestHarness(t, mux)
			_, err := mgr.StartRecording(context.Background(), 99401)
			if !site.IsKind(err, site.ErrKindBlocked) {
				t.Fatalf("StartRecording paid room err = %v, want ErrKindBlocked", err)
			}
			if !strings.Contains(err.Error(), "付费/加密") {
				t.Fatalf("StartRecording paid room err = %q, want paid/encrypted message", err.Error())
			}
			if roomInitCalls.Load() != 1 || statusCalls.Load() != 0 || playInfoCalls.Load() != 0 {
				t.Fatalf("unexpected call counts: roomInit=%d status=%d playInfo=%d, want 1/0/0",
					roomInitCalls.Load(), statusCalls.Load(), playInfoCalls.Load())
			}
		})
	}
}
