package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

func TestHLSMidPartNonHTTPSRedirectAndSegmentURLFailover(t *testing.T) {
	t.Parallel()

	t.Run("mid-part playlist 302 to non-HTTPS cools down host and recovers via fresh playinfo", func(t *testing.T) {
		t.Parallel()
		const (
			roomID    int64 = 73001
			uid       int64 = 7301
			liveSince int64 = 1796201000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var stillLive atomic.Bool
		stillLive.Store(true)
		var playCalls, p1Hits atomic.Int32
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			path := "/hls/p1.m3u8"
			if playCalls.Add(1) >= 2 {
				path = "/hls/p2.m3u8"
			}
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, path))
		})
		mux.HandleFunc("/hls/p1.m3u8", func(w http.ResponseWriter, r *http.Request) {
			if p1Hits.Add(1) == 1 {
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:100\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg.m4s\n"))
				return
			}
			// Mid-part redirect to non-HTTPS external host triggers ErrKindBlocked in CheckRedirect.
			http.Redirect(w, r, "http://blocked-edge.example.net/hls/live.m3u8", http.StatusFound)
		})
		mux.HandleFunc("/hls/p2.m3u8", func(w http.ResponseWriter, r *http.Request) {
			stillLive.Store(false)
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:101\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg.m4s\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

		mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		mgr.mu.Lock()
		mgr.hlsPollInterval = 10 * time.Millisecond
		mgr.reconnectWait = 10 * time.Millisecond
		mgr.mu.Unlock()

		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}
		waitLiveRecordingDone(t, mgr, roomID)

		meta, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince)))
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if playCalls.Load() != 2 {
			t.Fatalf("playCalls = %d, want 2 (1 initial + 1 reconnect after mid-part blocked redirect)", playCalls.Load())
		}
		if meta.Status != "complete" || meta.Live.StopReason != "ended" || len(meta.Live.Segments) != 2 {
			t.Fatalf("expected complete 2-part recovery, got status=%q stop=%q segments=%+v missing=%+v",
				meta.Status, meta.Live.StopReason, meta.Live.Segments, meta.Missing)
		}
	})

	t.Run("mid-part steady segment non-HTTPS URI cools down offending edge and picks healthy host on reconnect", func(t *testing.T) {
		t.Parallel()
		const (
			roomID    int64 = 73002
			uid       int64 = 7302
			liveSince int64 = 1796202000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var stillLive atomic.Bool
		stillLive.Store(true)
		var playCalls, badEdgeHits, goodEdgeHits atomic.Int32

		// Healthy edge served on a distinct hostname ("localhost:<port>") so
		// noteSessionFailedHost("127.0.0.1") demotes the bad edge and orderSessionURLs
		// selects the healthy host first on fresh LiveRoomPlayInfo.
		goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/good/index.m3u8":
				goodEdgeHits.Add(1)
				stillLive.Store(false)
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:201\n#EXT-X-MAP:URI=\"/good/init.mp4\"\n#EXTINF:1.0,\n/good/seg.m4s\n#EXT-X-ENDLIST\n"))
			case "/good/init.mp4":
				_, _ = w.Write(initBytes)
			case "/good/seg.m4s":
				_, _ = w.Write(fragBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		defer goodSrv.Close()
		goodParsed, err := url.Parse(goodSrv.URL)
		testutil.NoError(t, err)
		goodHostURL := fmt.Sprintf("http://localhost:%s", goodParsed.Port())

		var srvURL string
		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			c := playCalls.Add(1)
			urlInfos := []map[string]string{{"host": srvURL, "extra": ""}}
			basePath := "/bad/index.m3u8"
			if c >= 2 {
				// Bad host is still listed first by upstream, but cooldown must put goodHostURL first.
				basePath = "/good/index.m3u8"
				urlInfos = []map[string]string{
					{"host": srvURL, "extra": ""},
					{"host": goodHostURL, "extra": ""},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id":     roomID,
					"uid":         uid,
					"live_status": 1,
					"live_time":   liveSince,
					"playurl_info": map[string]any{
						"playurl": map[string]any{
							"stream": []map[string]any{{
								"protocol_name": "http_hls",
								"format": []map[string]any{{
									"format_name": "fmp4",
									"codec": []map[string]any{{
										"codec_name": "avc",
										"current_qn": 10000,
										"base_url":   basePath,
										"url_info":   urlInfos,
									}},
								}},
							}},
						},
					},
				},
			})
		})
		mux.HandleFunc("/bad/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			if badEdgeHits.Add(1) == 1 {
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:200\n#EXT-X-MAP:URI=\"/bad/init.mp4\"\n#EXTINF:1.0,\n/bad/seg.m4s\n"))
				return
			}
			// Steady-state segment points to a non-HTTPS URL rejected by ValidateLiveMediaURL.
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:200\n#EXT-X-MAP:URI=\"/bad/init.mp4\"\n#EXTINF:1.0,\n/bad/seg.m4s\n#EXTINF:1.0,\nhttp://blocked-seg.example.net/seg201.m4s\n"))
		})
		mux.HandleFunc("/bad/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/bad/seg.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })
		var badReusedOnPart2 atomic.Bool
		mux.HandleFunc("/good/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			badReusedOnPart2.Store(true)
			http.Redirect(w, r, "http://blocked-edge.example.net/still-bad.m3u8", http.StatusFound)
		})

		mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		mgr.mu.Lock()
		mgr.hlsPollInterval = 10 * time.Millisecond
		mgr.reconnectWait = 10 * time.Millisecond
		mgr.mu.Unlock()

		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}
		waitLiveRecordingDone(t, mgr, roomID)

		if badReusedOnPart2.Load() {
			t.Fatal("cooled-down bad edge host was tried ahead of healthy host after reconnect")
		}
		if goodEdgeHits.Load() == 0 {
			t.Fatal("expected reconnect to failover to healthy edge host")
		}
		mgr.mu.Lock()
		_, badCooled := mgr.failedHosts[siteFailedHostKey(string(site.Bilibili), liveLogHost(srvURL))]
		_, segCooled := mgr.failedHosts[siteFailedHostKey(string(site.Bilibili), liveLogHost("http://blocked-seg.example.net/seg201.m4s"))]
		mgr.mu.Unlock()
		if !badCooled || !segCooled {
			t.Fatalf("expected both bad playlist host (%v) and blocked segment host (%v) in cooldown table", badCooled, segCooled)
		}
		meta, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince)))
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if meta.Status != "complete" || meta.Live.StopReason != "ended" || len(meta.Live.Segments) != 2 {
			t.Fatalf("expected complete 2-part recovery, got status=%q stop=%q segments=%+v", meta.Status, meta.Live.StopReason, meta.Live.Segments)
		}
	})
}

func TestHLSEdgeBlockedBoundedRetryCeilingStopsCleanly(t *testing.T) {
	t.Parallel()
	const (
		roomID    int64 = 73003
		uid       int64 = 7303
		liveSince int64 = 1796203000
	)
	initBytes, fragBytes := regressionLiveSamples(t)
	var stillLive atomic.Bool
	stillLive.Store(true)
	var playCalls, p1Hits atomic.Int32
	var srvURL string

	mux := http.NewServeMux()
	registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		path := "/hls/p1.m3u8"
		if playCalls.Add(1) >= 2 {
			path = "/hls/always-blocked.m3u8"
		}
		_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, path))
	})
	mux.HandleFunc("/hls/p1.m3u8", func(w http.ResponseWriter, r *http.Request) {
		if p1Hits.Add(1) == 1 {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:300\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg.m4s\n"))
			return
		}
		http.Redirect(w, r, "http://blocked-edge.example.net/midpart.m3u8", http.StatusFound)
	})
	mux.HandleFunc("/hls/always-blocked.m3u8", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://blocked-edge.example.net/still-blocked.m3u8", http.StatusFound)
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
	mux.HandleFunc("/hls/seg.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

	mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	mgr.mu.Lock()
	mgr.hlsPollInterval = 10 * time.Millisecond
	mgr.reconnectWait = 10 * time.Millisecond
	mgr.mu.Unlock()

	if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
		t.Fatalf("StartRecording: %v", err)
	}
	waitLiveRecordingDone(t, mgr, roomID)

	// 1 initial playInfo + 5 bounded retries = 6 total playInfo calls before stopping as blocked.
	if playCalls.Load() != 6 {
		t.Fatalf("playCalls = %d, want 6 (1 initial + 5 bounded edge-blocked retries)", playCalls.Load())
	}
	meta, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince)))
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if meta.Live.StopReason != site.ErrKindBlocked || meta.Status != "partial" || len(meta.Live.Segments) != 1 {
		t.Fatalf("expected clean blocked stop preserving part-001, got stop=%q status=%q segments=%+v",
			meta.Live.StopReason, meta.Status, meta.Live.Segments)
	}
}

func TestFLVEdgeBlockedRedirectFailoverAndBoundedCeiling(t *testing.T) {
	t.Parallel()
	flvData := buildSyntheticFLVBytes(t, "avc", 40)

	t.Run("recovers via fresh stream selection after per-edge blocked FLV redirect", func(t *testing.T) {
		t.Parallel()
		var srvURL string
		var reconnectCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/live/part1.flv", "/live/part2.flv":
				w.Header().Set("Content-Type", "video/x-flv")
				_, _ = w.Write(flvData)
			case "/live/blocked-redirect.flv":
				http.Redirect(w, r, "http://blocked-flv.example.net/stream.flv", http.StatusFound)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()
		srvURL = srv.URL

		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		mgr.mu.Lock()
		mgr.reconnectWait = 10 * time.Millisecond
		mgr.mu.Unlock()
		sess := newFreshLiveSession(t, lib, site.Bilibili, "73004")

		var curURLMu sync.Mutex
		curURL := srvURL + "/live/part1.flv"
		spec := site.BilibiliLiveTransport(true)

		mgr.wg.Add(1)
		mgr.runSessionLoop(context.Background(), sess, sessionDriver{
			siteID:          site.Bilibili,
			saveCover:       func(context.Context) error { return nil },
			currentMeta:     func() partStreamMeta { return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"} },
			updateStateMeta: func(partStreamMeta) {},
			recordPart: func(ctx context.Context, flvConn **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
				curURLMu.Lock()
				u := curURL
				curURLMu.Unlock()
				return mgr.recordFLVPartWithCallback(ctx, sess, spec, []string{u}, flvConn, partPath, beforeCreatePart)
			},
			reportStopError: func(context.Context, error, string) {},
			reconnect: func(context.Context) (reconnectOutcome, error) {
				switch reconnectCalls.Add(1) {
				case 1:
					curURLMu.Lock()
					curURL = srvURL + "/live/blocked-redirect.flv"
					curURLMu.Unlock()
					return reconnectOK, nil
				case 2:
					curURLMu.Lock()
					curURL = srvURL + "/live/part2.flv"
					curURLMu.Unlock()
					return reconnectOK, nil
				default:
					return reconnectEnded, nil
				}
			},
			finalizeState:   func(reason string, _ time.Time) RoomState { return RoomState{StopReason: reason} },
			saveStateLocked: func(RoomState) {},
		})

		if reconnectCalls.Load() != 3 {
			t.Fatalf("reconnectCalls = %d, want 3 (blocked redirect -> retry -> part2 -> ended)", reconnectCalls.Load())
		}
		meta, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if meta.Status != "complete" || meta.Live.StopReason != "ended" || len(meta.Live.Segments) != 2 {
			t.Fatalf("expected 2 finalized FLV parts and ended/complete, got status=%q stop=%q segments=%+v",
				meta.Status, meta.Live.StopReason, meta.Live.Segments)
		}
	})

	t.Run("persistent FLV non-HTTPS URL stops cleanly after bounded retry ceiling", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		mgr.mu.Lock()
		mgr.reconnectWait = 10 * time.Millisecond
		mgr.mu.Unlock()
		sess := newFreshLiveSession(t, lib, site.Douyin, "73005")
		spec := site.DouyinLiveTransport("", true)

		var reconnectCalls atomic.Int32
		mgr.wg.Add(1)
		mgr.runSessionLoop(context.Background(), sess, sessionDriver{
			siteID:          site.Douyin,
			saveCover:       func(context.Context) error { return nil },
			currentMeta:     func() partStreamMeta { return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"} },
			updateStateMeta: func(partStreamMeta) {},
			recordPart: func(ctx context.Context, flvConn **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
				// Non-HTTPS external host rejected by ValidateURL on every attempt.
				return mgr.recordFLVPartWithCallback(ctx, sess, spec, []string{"http://bad-flv-edge.douyincdn.com/live/s.flv"}, flvConn, partPath, beforeCreatePart)
			},
			reportStopError: func(context.Context, error, string) {},
			reconnect: func(context.Context) (reconnectOutcome, error) {
				reconnectCalls.Add(1)
				return reconnectOK, nil
			},
			finalizeState:   func(reason string, _ time.Time) RoomState { return RoomState{StopReason: reason} },
			saveStateLocked: func(RoomState) {},
		})

		if reconnectCalls.Load() != 5 {
			t.Fatalf("reconnectCalls = %d, want 5 (bounded retry ceiling)", reconnectCalls.Load())
		}
		if sess.stopReason != site.ErrKindBlocked {
			t.Fatalf("stopReason = %q, want blocked", sess.stopReason)
		}
		mgr.mu.Lock()
		_, cooled := mgr.failedHosts[siteFailedHostKey(string(site.Douyin), liveLogHost("http://bad-flv-edge.douyincdn.com/live/s.flv"))]
		mgr.mu.Unlock()
		if !cooled {
			t.Fatal("expected blocked FLV edge host to be recorded in failedHosts cooldown")
		}
	})
}

func TestPermanentRoomLevelBlocksRemainImmediatelyFatalZeroRetries(t *testing.T) {
	t.Parallel()

	t.Run("HLS EXT-X-KEY encrypted playlist stops immediately with zero retries", func(t *testing.T) {
		t.Parallel()
		const (
			roomID    int64 = 73006
			uid       int64 = 7306
			liveSince int64 = 1796206000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var stillLive atomic.Bool
		stillLive.Store(true)
		var playCalls, m3u8Hits atomic.Int32
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			playCalls.Add(1)
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			if m3u8Hits.Add(1) == 1 {
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg.m4s\n"))
				return
			}
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:11\n#EXT-X-KEY:METHOD=AES-128,URI=\"https://cdn.example.net/key\"\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg.m4s\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

		mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		mgr.mu.Lock()
		mgr.hlsPollInterval = 10 * time.Millisecond
		mgr.reconnectWait = 10 * time.Millisecond
		mgr.mu.Unlock()

		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}
		waitLiveRecordingDone(t, mgr, roomID)

		if playCalls.Load() != 1 {
			t.Fatalf("playCalls = %d, want 1 (encrypted #EXT-X-KEY must stop immediately with 0 reconnect retries)", playCalls.Load())
		}
		meta, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince)))
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if meta.Live.StopReason != site.ErrKindBlocked || len(meta.Live.Segments) != 1 {
			t.Fatalf("expected immediate blocked stop with part-001 preserved, got stop=%q segments=%+v", meta.Live.StopReason, meta.Live.Segments)
		}
	})

	t.Run("paid/encrypted room on reconnect stops immediately without retries", func(t *testing.T) {
		t.Parallel()
		const (
			roomID    int64 = 73007
			uid       int64 = 7307
			liveSince int64 = 1796207000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var stillLive atomic.Bool
		stillLive.Store(true)
		var playCalls, m3u8Hits atomic.Int32
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			if playCalls.Add(1) == 1 {
				_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
				return
			}
			// Room switched to encrypted/paid (203) mid-broadcast.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id":     roomID,
					"uid":         uid,
					"live_status": 1,
					"live_time":   liveSince,
					"encrypted":   true,
				},
			})
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			if m3u8Hits.Add(1) == 1 {
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg.m4s\n"))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

		mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		mgr.mu.Lock()
		mgr.hlsPollInterval = 10 * time.Millisecond
		mgr.reconnectWait = 10 * time.Millisecond
		mgr.mu.Unlock()

		if _, err := mgr.StartRecording(context.Background(), roomID); err != nil {
			t.Fatalf("StartRecording: %v", err)
		}
		waitLiveRecordingDone(t, mgr, roomID)

		if playCalls.Load() != 2 {
			t.Fatalf("playCalls = %d, want 2 (1 initial + 1 reconnect discovering encrypted room, then immediate stop)", playCalls.Load())
		}
		meta, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", roomID, liveSince)))
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if meta.Live.StopReason != site.ErrKindBlocked {
			t.Fatalf("StopReason = %q, want blocked", meta.Live.StopReason)
		}
	})

	t.Run("unsupported FLV codec stops immediately with zero reconnect retries", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		sess := newFreshLiveSession(t, lib, site.Douyin, "73008")
		codecErr := &UnsupportedCodecError{
			Media:  "video",
			Codec:  "vp9",
			Reason: "不支持的视频编码",
		}
		if isTransientLiveEdgeBlockedError(codecErr) {
			t.Fatal("unsupported FLV codec error must never be treated as transient edge block")
		}
		var reconnectCalls atomic.Int32
		mgr.wg.Add(1)
		mgr.runSessionLoop(context.Background(), sess, sessionDriver{
			siteID:          site.Douyin,
			saveCover:       func(context.Context) error { return nil },
			currentMeta:     func() partStreamMeta { return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"} },
			updateStateMeta: func(partStreamMeta) {},
			recordPart: func(context.Context, **activeFLVConn, string, func() error) (int64, error) {
				return 0, codecErr
			},
			reportStopError: func(context.Context, error, string) {},
			reconnect: func(context.Context) (reconnectOutcome, error) {
				reconnectCalls.Add(1)
				return reconnectOK, nil
			},
			finalizeState:   func(reason string, _ time.Time) RoomState { return RoomState{StopReason: reason} },
			saveStateLocked: func(RoomState) {},
		})
		if reconnectCalls.Load() != 0 {
			t.Fatalf("reconnectCalls = %d, want 0 for unsupported codec", reconnectCalls.Load())
		}
		if sess.stopReason != site.ErrKindBlocked {
			t.Fatalf("stopReason = %q, want blocked", sess.stopReason)
		}
	})
}
