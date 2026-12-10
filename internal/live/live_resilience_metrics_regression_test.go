package live

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
)

func TestM3U8ZeroDurationExtinfHandling(t *testing.T) {
	t.Parallel()
	const base = "https://cdn.example/live/index.m3u8"

	t.Run("mixed sliding window with zero duration sibling stays valid and preserves seq", func(t *testing.T) {
		p := parseM3U8PlaylistDetails(
			"#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:100\n#EXT-X-MAP:URI=\"init.mp4\"\n"+
				"#EXTINF:0.000,\nseg100.m4s\n#EXTINF:1.000,\nseg101.m4s\n#EXTINF:0,\nseg102.m4s\n#EXTINF:1.000,\nseg103.m4s\n",
			base,
		)
		if !p.valid {
			t.Fatalf("mixed sliding window should stay valid, got invalidReason=%q", p.invalidReason)
		}
		if len(p.segments) != 4 {
			t.Fatalf("len(segments) = %d, want 4", len(p.segments))
		}
		wantSeqs := []int64{100, 101, 102, 103}
		wantZero := []bool{true, false, true, false}
		for i := range p.segments {
			if p.segments[i].seq != wantSeqs[i] || p.segments[i].zeroDuration != wantZero[i] {
				t.Fatalf("segment[%d] = %+v, want seq=%d zeroDuration=%v", i, p.segments[i], wantSeqs[i], wantZero[i])
			}
		}
	})

	t.Run("all-zero playlist and malformed EXTINF values are still rejected", func(t *testing.T) {
		cases := []struct {
			name string
			body string
		}{
			{
				name: "single zero segment",
				body: "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:0,\nseg1.m4s\n",
			},
			{
				name: "all zero segments",
				body: "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:0.000,\nseg1.m4s\n#EXTINF:0,\nseg2.m4s\n",
			},
			{
				name: "negative with valid sibling",
				body: "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:-1.0,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n",
			},
			{
				name: "NaN with valid sibling",
				body: "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:NaN,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n",
			},
			{
				name: "Inf with valid sibling",
				body: "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:+Inf,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n",
			},
			{
				name: "non-numeric with valid sibling",
				body: "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:abc,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n",
			},
			{
				name: "empty value with valid sibling",
				body: "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:,\nseg1.m4s\n#EXTINF:1.0,\nseg2.m4s\n",
			},
		}
		for _, tc := range cases {
			p := parseM3U8PlaylistDetails(tc.body, base)
			if p.valid || !strings.Contains(p.invalidReason, "分片时长无效") {
				t.Fatalf("%s: expected invalid(分片时长无效), got valid=%v reason=%q", tc.name, p.valid, p.invalidReason)
			}
		}
	})
}

func TestHLSTransientZeroDurationAndInvalidPlaylistSteadyStateResilience(t *testing.T) {
	t.Parallel()

	t.Run("already consumed EXTINF:0 in sliding window keeps recording in same part", func(t *testing.T) {
		const (
			roomID    int64 = 79001
			uid       int64 = 7901
			liveSince int64 = 1797001000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var playCalls, m3u8Hits atomic.Int32
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			playCalls.Add(1)
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			switch m3u8Hits.Add(1) {
			case 1:
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:100\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.000,\n/hls/seg100.m4s\n"))
			default:
				stillLive.Store(false)
				// seq 100 already consumed now shows #EXTINF:0.000 while aging out of the window.
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:100\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:0.000,\n/hls/seg100.m4s\n#EXTINF:1.000,\n/hls/seg101.m4s\n#EXT-X-ENDLIST\n"))
			}
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg100.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })
		mux.HandleFunc("/hls/seg101.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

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
		if playCalls.Load() != 1 || len(meta.Live.Segments) != 1 || meta.Live.StopReason != "ended" || meta.Status != "complete" {
			t.Fatalf("unexpected result: playCalls=%d parts=%d stop=%q status=%q", playCalls.Load(), len(meta.Live.Segments), meta.Live.StopReason, meta.Status)
		}
		if len(meta.Live.Incidents) != 0 {
			t.Fatalf("expected 0 incidents, got %+v", meta.Live.Incidents)
		}
	})

	t.Run("unconsumed EXTINF:0 empty splice stub skipped cleanly without reconnect or false lost_segments", func(t *testing.T) {
		const (
			roomID    int64 = 79002
			uid       int64 = 7902
			liveSince int64 = 1797002000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var playCalls, m3u8Hits atomic.Int32
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			playCalls.Add(1)
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			switch m3u8Hits.Add(1) {
			case 1:
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:200\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.000,\n/hls/seg200.m4s\n"))
			default:
				stillLive.Store(false)
				// seq 201 is an unconsumed 0-byte splice stub; seq 202 is valid media.
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:200\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.000,\n/hls/seg200.m4s\n#EXTINF:0.000,\n/hls/seg201-stub.m4s\n#EXTINF:1.000,\n/hls/seg202.m4s\n#EXT-X-ENDLIST\n"))
			}
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg200.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })
		mux.HandleFunc("/hls/seg201-stub.m4s", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		mux.HandleFunc("/hls/seg202.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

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
		if playCalls.Load() != 1 || len(meta.Live.Segments) != 1 || meta.Live.StopReason != "ended" || meta.Status != "complete" {
			t.Fatalf("unexpected result: playCalls=%d parts=%d stop=%q status=%q", playCalls.Load(), len(meta.Live.Segments), meta.Live.StopReason, meta.Status)
		}
		if len(meta.Live.Incidents) != 0 {
			t.Fatalf("skipping zero-duration splice stub must not record incidents, got %+v", meta.Live.Incidents)
		}
	})

	t.Run("unconsumed EXTINF:0 valid non-empty fMP4 fragment is preserved cleanly", func(t *testing.T) {
		const (
			roomID    int64 = 79005
			uid       int64 = 7905
			liveSince int64 = 1797005000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var playCalls, m3u8Hits, segZeroHits atomic.Int32
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			playCalls.Add(1)
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			switch m3u8Hits.Add(1) {
			case 1:
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:250\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.000,\n/hls/seg250.m4s\n"))
			default:
				stillLive.Store(false)
				// seq 251 carries #EXTINF:0.000 but serves a valid non-empty fMP4 fragment.
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:250\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.000,\n/hls/seg250.m4s\n#EXTINF:0.000,\n/hls/seg251-valid.m4s\n#EXTINF:1.000,\n/hls/seg252.m4s\n#EXT-X-ENDLIST\n"))
			}
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg250.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })
		mux.HandleFunc("/hls/seg251-valid.m4s", func(w http.ResponseWriter, r *http.Request) {
			segZeroHits.Add(1)
			_, _ = w.Write(fragBytes)
		})
		mux.HandleFunc("/hls/seg252.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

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
		if playCalls.Load() != 1 || segZeroHits.Load() != 1 || len(meta.Live.Segments) != 1 || meta.Live.StopReason != "ended" || meta.Status != "complete" {
			t.Fatalf("unexpected result: playCalls=%d segZeroHits=%d parts=%d stop=%q status=%q", playCalls.Load(), segZeroHits.Load(), len(meta.Live.Segments), meta.Live.StopReason, meta.Status)
		}
		if len(meta.Live.Incidents) != 0 {
			t.Fatalf("valid zero-duration fragment must not record incidents, got %+v", meta.Live.Incidents)
		}
	})

	t.Run("steady-state tolerates 3 consecutive invalid playlists without tearing down part", func(t *testing.T) {
		const (
			roomID    int64 = 79003
			uid       int64 = 7903
			liveSince int64 = 1797003000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var playCalls, m3u8Hits atomic.Int32
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			playCalls.Add(1)
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			hit := m3u8Hits.Add(1)
			switch {
			case hit == 1:
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:300\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.000,\n/hls/seg300.m4s\n"))
			case hit >= 2 && hit <= 4:
				// 3 consecutive transient invalid playlists (all-zero EXTINF / truncated HTML).
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:300\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:0.000,\n/hls/seg300.m4s\n"))
			default:
				stillLive.Store(false)
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:301\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.000,\n/hls/seg301.m4s\n#EXT-X-ENDLIST\n"))
			}
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg300.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })
		mux.HandleFunc("/hls/seg301.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

		mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
		srvURL = srv.URL
		var logMu sync.Mutex
		invalidIgnoreLogs := 0
		mgr.SetLogFunc(func(level, msg string) {
			if strings.Contains(msg, "live hls invalid_playlist_ignored") {
				logMu.Lock()
				invalidIgnoreLogs++
				logMu.Unlock()
			}
		})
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
		if playCalls.Load() != 1 || len(meta.Live.Segments) != 1 || meta.Live.StopReason != "ended" || meta.Status != "complete" {
			t.Fatalf("expected steady-state recovery without reconnect: playCalls=%d parts=%d stop=%q status=%q", playCalls.Load(), len(meta.Live.Segments), meta.Live.StopReason, meta.Status)
		}
		logMu.Lock()
		gotLogs := invalidIgnoreLogs
		logMu.Unlock()
		if gotLogs != 1 {
			t.Fatalf("expected throttled invalid_playlist_ignored log count = 1, got %d", gotLogs)
		}
	})

	t.Run("five consecutive transient schema retries after recorded media recover on fifth retry", func(t *testing.T) {
		const (
			roomID    int64 = 79004
			uid       int64 = 7904
			liveSince int64 = 1797004000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		var playCalls, part1Hits atomic.Int32
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			c := playCalls.Add(1)
			basePath := fmt.Sprintf("/hls/p%d.m3u8", c)
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, basePath))
		})
		mux.HandleFunc("/hls/p1.m3u8", func(w http.ResponseWriter, r *http.Request) {
			if part1Hits.Add(1) == 1 {
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:400\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/good.m4s\n"))
				return
			}
			_, _ = w.Write([]byte("<html>502 upstream splice glitch</html>"))
		})
		// Reconnect attempts 1..4 (playCalls 2..5) still return invalid playlists;
		// retry #5 (playCalls 6) returns healthy stream + ENDLIST.
		for i := 2; i <= 5; i++ {
			mux.HandleFunc(fmt.Sprintf("/hls/p%d.m3u8", i), func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte("<html>502 still rolling out</html>"))
			})
		}
		mux.HandleFunc("/hls/p6.m3u8", func(w http.ResponseWriter, r *http.Request) {
			stillLive.Store(false)
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:405\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/good.m4s\n#EXT-X-ENDLIST\n"))
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/good.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fragBytes) })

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
		if playCalls.Load() != 6 || meta.Live.StopReason != "ended" || meta.Status != "complete" || len(meta.Live.Segments) != 2 {
			t.Fatalf("expected recovery on 5th retry: playCalls=%d stop=%q status=%q parts=%d", playCalls.Load(), meta.Live.StopReason, meta.Status, len(meta.Live.Segments))
		}
	})
}

func TestResumedSessionDurationCumulativeAcrossRestartsRolloversAndRecovery(t *testing.T) {
	t.Parallel()

	t.Run("bilibili resume accumulates completed and pending durations across all read sites and concurrent recovery", func(t *testing.T) {
		const (
			roomID    int64 = 79101
			uid       int64 = 7911
			liveSince int64 = 1797101000
		)
		initBytes, fragBytes := regressionLiveSamples(t)
		rawPart2 := append(append([]byte(nil), initBytes...), fragBytes...)
		clock := newFakeAdvanceClock(time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC))

		var m3u8Hits atomic.Int32
		var stillLive atomic.Bool
		stillLive.Store(true)
		var srvURL string
		holdPoll := make(chan struct{})
		var releaseHoldOnce sync.Once
		releaseHold := func() { releaseHoldOnce.Do(func() { close(holdPoll) }) }
		reachedHold := make(chan struct{})
		var reachedOnce sync.Once

		mux := http.NewServeMux()
		registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
		mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, "/hls/index.m3u8"))
		})
		mux.HandleFunc("/hls/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			hit := m3u8Hits.Add(1)
			switch hit {
			case 1:
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:50\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg50.m4s\n"))
			case 2:
				// Rollover via discontinuity to prove no double-counting across parts in this session.
				clock.Advance(15 * time.Second)
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:51\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXT-X-DISCONTINUITY\n#EXTINF:1.0,\n/hls/seg51.m4s\n"))
			case 3:
				// First poll of the new part fetches seg51 (+5s).
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:51\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg51.m4s\n"))
			default:
				reachedOnce.Do(func() { close(reachedHold) })
				select {
				case <-holdPoll:
				case <-r.Context().Done():
					return
				}
				clock.Advance(10 * time.Second)
				stillLive.Store(false)
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:52\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg52.m4s\n#EXT-X-ENDLIST\n"))
			}
		})
		mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initBytes) })
		mux.HandleFunc("/hls/seg50.m4s", func(w http.ResponseWriter, r *http.Request) {
			clock.Advance(5 * time.Second)
			_, _ = w.Write(fragBytes)
		})
		mux.HandleFunc("/hls/seg51.m4s", func(w http.ResponseWriter, r *http.Request) {
			clock.Advance(5 * time.Second)
			_, _ = w.Write(fragBytes)
		})
		mux.HandleFunc("/hls/seg52.m4s", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(fragBytes)
		})

		mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
		t.Cleanup(releaseHold)
		srvURL = srv.URL
		mgr.SetNowFunc(clock.Now)
		mgr.mu.Lock()
		mgr.hlsPollInterval = 10 * time.Millisecond
		mgr.reconnectWait = 10 * time.Millisecond
		mgr.mu.Unlock()

		var stateMu sync.Mutex
		var lastProgressDur float64
		mgr.onState = func(st RoomState) {
			if st.RoomID == roomID && st.Recording && st.RecordDurationSec > 0 {
				stateMu.Lock()
				lastProgressDur = st.RecordDurationSec
				stateMu.Unlock()
			}
		}

		// Seed existing live item with:
		// - part-001.mp4 in both Live.Segments (120.5s) and Media (121s) -> must count exact 120.5s once.
		// - part-002.mp4 in Media only (60s) -> must fall back to Media.Duration 60.0s.
		// - part-003.mp4.part pending on disk (PendingDuration 2.5s) -> seeded as 2.5s, then refined on recovery.
		itemDir := filepath.Join(cacheDir, "bilibili", fmt.Sprint(uid), "lives", fmt.Sprintf("%d-%d", roomID, liveSince))
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "part-001.mp4"), []byte("prior-part-1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "part-002.mp4"), []byte("prior-part-2"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "part-003.mp4.part"), rawPart2, 0o600); err != nil {
			t.Fatal(err)
		}
		seedMeta := library.ItemMetadata{
			Version:  1,
			ID:       fmt.Sprintf("live:%d:%d", roomID, liveSince),
			Site:     "bilibili",
			Kind:     "live",
			Status:   "partial",
			Title:    "Synthetic Stability Live",
			URL:      fmt.Sprintf("https://live.bilibili.com/%d", roomID),
			PubTs:    liveSince,
			CachedAt: clock.Now().UTC().Format(time.RFC3339),
			Author:   library.ItemAuthor{Mid: uid, Name: fmt.Sprintf("Streamer%d", uid)},
			Media: []library.MediaFile{
				{Role: "live_segment", Path: "part-001.mp4", Bytes: 12, Duration: 121},
				{Role: "live_segment", Path: "part-002.mp4", Bytes: 12, Duration: 60},
			},
			PendingParts: []string{"part-003.mp4.part"},
			Live: &library.LiveRecordingInfo{
				RoomID:          roomID,
				LiveSince:       liveSince,
				StartedAt:       clock.Now().Add(-3 * time.Minute).UTC().Format(time.RFC3339),
				EndedAt:         clock.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339),
				StopReason:      "app_closed",
				Source:          "manual",
				PendingFile:     "part-003.mp4.part",
				PendingBytes:    int64(len(rawPart2)),
				PendingDuration: 2.5,
				Segments: []library.LiveSegmentInfo{
					{File: "part-001.mp4", Bytes: 12, DurationSec: 120.5},
				},
			},
		}
		if _, err := lib.SaveLiveItem(itemDir, seedMeta); err != nil {
			t.Fatalf("SaveLiveItem seed: %v", err)
		}

		startSt, err := mgr.StartRecording(context.Background(), roomID)
		if err != nil {
			t.Fatalf("StartRecording resume: %v", err)
		}
		// Seeded prior duration = 120.5 + 60.0 + 2.5 = 183.0s.
		if math.Abs(startSt.RecordDurationSec-183.0) > 0.01 {
			t.Fatalf("StartRecording resumed RecordDurationSec = %.2f, want 183.00", startSt.RecordDurationSec)
		}

		select {
		case <-reachedHold:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for resumed recording to reach hold point")
		}

		// Wait briefly for seg51 (in steady pipeline) to be enqueued so elapsed = 5 + 15 + 5 = 25s.
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID)); ok && pv.DurationSec >= 207.9 {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Verify ListRooms (bilibili_status.go), RecordingPreview (live_preview.go), and onState (manager.go).
		rooms := mgr.ListRooms()
		if len(rooms) != 1 || math.Abs(rooms[0].RecordDurationSec-208.0) > 0.5 {
			t.Fatalf("ListRooms resumed duration = %+v, want ~208.0 (183 prior + 25 elapsed)", rooms)
		}
		pv, ok := mgr.RecordingPreview(fmt.Sprint(roomID))
		if !ok || math.Abs(pv.DurationSec-208.0) > 0.5 {
			t.Fatalf("RecordingPreview resumed duration = %.2f (ok=%v), want ~208.0", pv.DurationSec, ok)
		}
		stateMu.Lock()
		gotProgDur := lastProgressDur
		stateMu.Unlock()
		if gotProgDur < 183.0 {
			t.Fatalf("addSessionBytes onState RecordDurationSec = %.2f, want >= 183.0", gotProgDur)
		}

		// Concurrently recover pending part-003.mp4.part while the resumed session is active:
		// must replace the 2.5s PendingDuration estimate with exact summary.DurationSec (~1.0s),
		// never double-counting to 183 + 1 = 184s!
		mgr.RecoverOrphanParts()
		pvAfterRec, ok := mgr.RecordingPreview(fmt.Sprint(roomID))
		if !ok {
			t.Fatal("RecordingPreview missing after concurrent recovery")
		}
		// Prior becomes 120.5 + 60.0 + ~1.0 = ~181.5; plus 25s elapsed = ~206.5s.
		if pvAfterRec.DurationSec < 205.5 || pvAfterRec.DurationSec > 207.5 {
			t.Fatalf("after concurrent recovery DurationSec = %.2f, want ~206.5 (no double-counting)", pvAfterRec.DurationSec)
		}

		// Finish recording (+10s more elapsed -> ~216.5s) and verify finalized RoomState (recorder.go).
		releaseHold()
		waitLiveRecordingDone(t, mgr, roomID)

		finalRooms := mgr.ListRooms()
		if len(finalRooms) != 1 || finalRooms[0].Recording {
			t.Fatalf("unexpected final room state: %+v", finalRooms)
		}
		if finalRooms[0].RecordDurationSec < 215.5 || finalRooms[0].RecordDurationSec > 217.5 {
			t.Fatalf("finalized RecordDurationSec = %.2f, want ~216.5", finalRooms[0].RecordDurationSec)
		}
	})

	t.Run("douyin resume accumulates prior segments across start, list, preview, and finalize", func(t *testing.T) {
		const (
			secUID = "sec_dy_resume_79102"
			roomID = "7400000000000079102"
			webRID = "79102"
		)
		flvBytes := buildSyntheticFLVBytes(t, "avc", 45)
		clock := newFakeAdvanceClock(time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC))

		holdStream := make(chan struct{})
		var releaseStreamOnce sync.Once
		releaseStream := func() { releaseStreamOnce.Do(func() { close(holdStream) }) }
		streamStarted := make(chan struct{})
		var streamStartedOnce sync.Once
		var flvHits atomic.Int32

		mux := http.NewServeMux()
		mux.HandleFunc("/douyin/resume.flv", func(w http.ResponseWriter, r *http.Request) {
			flvHits.Add(1)
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(flvBytes[:len(flvBytes)/2])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			clock.Advance(20 * time.Second)
			streamStartedOnce.Do(func() { close(streamStarted) })
			select {
			case <-holdStream:
			case <-r.Context().Done():
				return
			}
			clock.Advance(5 * time.Second)
			_, _ = w.Write(flvBytes[len(flvBytes)/2:])
		})

		mgr, lib, _, srv, cacheDir := setupLiveTestHarness(t, mux)
		t.Cleanup(releaseStream)
		mgr.SetNowFunc(clock.Now)

		dyProv := newFakeDouyinLiveProvider()
		transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)
		dyProv.statusFn = func(uid, cachedWebRID string, call int) (site.LiveStatus, error) {
			stVal := site.LiveStateLive
			if flvHits.Load() >= 1 && call >= 2 {
				stVal = site.LiveStateOffline
			}
			return site.LiveStatus{
				Site:       site.Douyin,
				AccountUID: secUID,
				RoomID:     roomID,
				WebRID:     webRID,
				Uname:      "抖音续录测试主播",
				Title:      "抖音续录时长测试",
				Status:     stVal,
				LiveSince:  1797102000,
			}, nil
		}
		dyProv.streamFn = func(uid, roomOrWebRID string, codecOrder []string, call int) (site.LiveStreamPlan, error) {
			stVal := site.LiveStateLive
			if flvHits.Load() >= 1 {
				stVal = site.LiveStateOffline
			}
			return site.LiveStreamPlan{
				Site:        site.Douyin,
				AccountUID:  secUID,
				RoomID:      roomID,
				WebRID:      webRID,
				Status:      stVal,
				Quality:     10000,
				QualityName: "原画",
				Codec:       "avc",
				Protocol:    "http_stream",
				Format:      "flv",
				Transport:   site.LiveTransportHTTPFLV,
				URLs:        []string{srv.URL + "/douyin/resume.flv"},
				Media:       transport,
			}, nil
		}
		mgr.RegisterSiteProvider(dyProv)

		// Pre-populate prior Douyin live item with 2 completed segments totaling 500.0s.
		itemDir := filepath.Join(cacheDir, "douyin", site.DouyinAuthorDir(secUID), "lives", roomID)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "part-001.mp4"), []byte("dy-part-1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "part-002.mp4"), []byte("dy-part-2"), 0o600); err != nil {
			t.Fatal(err)
		}
		seedMeta := library.ItemMetadata{
			Version:  1,
			ID:       "live:" + roomID,
			Site:     "douyin",
			Kind:     "live",
			Status:   "complete",
			Title:    "抖音续录时长测试",
			URL:      "https://live.douyin.com/" + webRID,
			PubTs:    1797102000,
			CachedAt: clock.Now().UTC().Format(time.RFC3339),
			Author:   library.ItemAuthor{Site: "douyin", UID: secUID, Name: "抖音续录测试主播"},
			Media: []library.MediaFile{
				{Role: "live_segment", Path: "part-001.mp4", Bytes: 9, Duration: 300},
				{Role: "live_segment", Path: "part-002.mp4", Bytes: 9, Duration: 200},
			},
			Live: &library.LiveRecordingInfo{
				RoomIDStr:  roomID,
				WebRID:     webRID,
				LiveSince:  1797102000,
				StartedAt:  clock.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339),
				EndedAt:    clock.Now().Add(-1 * time.Minute).UTC().Format(time.RFC3339),
				StopReason: "app_closed",
				Source:     "manual",
				Segments: []library.LiveSegmentInfo{
					{File: "part-001.mp4", Bytes: 9, DurationSec: 300.0},
					{File: "part-002.mp4", Bytes: 9, DurationSec: 200.0},
				},
			},
		}
		if _, err := lib.SaveLiveItem(itemDir, seedMeta); err != nil {
			t.Fatalf("SaveLiveItem seed: %v", err)
		}

		startSt, err := mgr.StartDouyinRecording(context.Background(), secUID, webRID)
		if err != nil {
			t.Fatalf("StartDouyinRecording: %v", err)
		}
		if math.Abs(startSt.RecordDurationSec-500.0) > 0.01 {
			t.Fatalf("StartDouyinRecording resumed RecordDurationSec = %.2f, want 500.00", startSt.RecordDurationSec)
		}

		select {
		case <-streamStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Douyin stream to start")
		}

		rooms := mgr.ListRooms()
		var dyRoom RoomState
		for _, r := range rooms {
			if r.Site == string(site.Douyin) && r.RoomIDStr == roomID {
				dyRoom = r
			}
		}
		if math.Abs(dyRoom.RecordDurationSec-520.0) > 0.5 {
			t.Fatalf("ListRooms Douyin resumed RecordDurationSec = %.2f, want 520.00", dyRoom.RecordDurationSec)
		}
		pv, ok := mgr.RecordingPreview("douyin:live:" + roomID)
		if !ok || math.Abs(pv.DurationSec-520.0) > 0.5 {
			t.Fatalf("RecordingPreview Douyin resumed DurationSec = %.2f (ok=%v), want 520.00", pv.DurationSec, ok)
		}

		releaseStream()
		waitUntilRoomIdle(t, mgr, "douyin:live:"+roomID, 6*time.Second)

		finalRooms := mgr.ListRooms()
		for _, r := range finalRooms {
			if r.Site == string(site.Douyin) && r.RoomIDStr == roomID {
				dyRoom = r
			}
		}
		if math.Abs(dyRoom.RecordDurationSec-525.0) > 0.5 {
			t.Fatalf("finalized Douyin resumed RecordDurationSec = %.2f, want 525.00", dyRoom.RecordDurationSec)
		}
	})
}

func TestHLSRollingSlowDetectorPipelineOverlapAndRecovery(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	newHLSHarness := func() (*Manager, *recordSession) {
		mgr := NewManager(nil, nil, nil, settings.LiveSettings{}, nil, nil)
		sess := &recordSession{
			siteID:   string(site.Bilibili),
			roomID:   79201,
			slow:     newSlowDetector(),
			itemMeta: library.ItemMetadata{Live: &library.LiveRecordingInfo{RoomID: 79201}},
		}
		return mgr, sess
	}

	t.Run("3-way pipelined 1.0x real-time fetches with 1.5s and 1.8s per-segment latency never false-alarm", func(t *testing.T) {
		mgr, sess := newHLSHarness()
		// 90s of 1.0s segments taking 1.5s each overlapped across 3-way pipeline.
		for i := 0; i < 90; i++ {
			start := base.Add(time.Duration(i) * time.Second)
			end := start.Add(1500 * time.Millisecond)
			mgr.observeTransferSpeed(sess, start, end, 500_000, 1.0, "part-001.mp4.part")
		}
		// Another 90s taking 1.8s each overlapped across 3-way pipeline.
		for i := 90; i < 180; i++ {
			start := base.Add(time.Duration(i) * time.Second)
			end := start.Add(1800 * time.Millisecond)
			mgr.observeTransferSpeed(sess, start, end, 500_000, 1.0, "part-001.mp4.part")
		}
		if len(sess.incidents) != 0 || sess.slow.activeIdx != -1 {
			t.Fatalf("healthy 3-way pipelined HLS falsely flagged slow: incidents=%+v slow=%+v", sess.incidents, sess.slow)
		}
	})

	t.Run("healthy fast fetches with origin publish idle jitter never false-alarm", func(t *testing.T) {
		mgr, sess := newHLSHarness()
		cur := base
		gaps := []time.Duration{800 * time.Millisecond, 1400 * time.Millisecond, 950 * time.Millisecond, 1300 * time.Millisecond}
		for i := 0; i < 60; i++ {
			start := cur
			end := start.Add(50 * time.Millisecond)
			mgr.observeTransferSpeed(sess, start, end, 400_000, 1.0, "part-001.mp4.part")
			cur = cur.Add(gaps[i%len(gaps)])
		}
		if len(sess.incidents) != 0 {
			t.Fatalf("healthy fast HLS with publish jitter falsely flagged slow: %+v", sess.incidents)
		}
	})

	t.Run("brief 8s stall followed by healthy pipelined delivery does not trigger slow", func(t *testing.T) {
		mgr, sess := newHLSHarness()
		mgr.observeTransferSpeed(sess, base, base.Add(8*time.Second), 500_000, 1.0, "part-001.mp4.part")
		for i := 0; i < 30; i++ {
			start := base.Add(time.Duration(8+i)*time.Second - 500*time.Millisecond)
			end := base.Add(time.Duration(9+i) * time.Second)
			mgr.observeTransferSpeed(sess, start, end, 500_000, 1.0, "part-001.mp4.part")
		}
		if len(sess.incidents) != 0 || sess.slow.activeIdx != -1 {
			t.Fatalf("expected 0 slow incidents after brief 8s stall + recovery, got %+v", sess.incidents)
		}
	})

	t.Run("genuine slow 3-way pipeline triggers at 30s without inflating overlapped wall time and closes cleanly on 10s recovery", func(t *testing.T) {
		mgr, sess := newHLSHarness()
		// 3-way overlapped fetches completing 1.0s media every 2.0s of wall time (0.5x aggregate) up to t=40s:
		// seg 0: [0, 6], seg 1: [1, 8], seg 2: [2, 10], ..., seg 17: [32, 40].
		for i := 0; i <= 17; i++ {
			endSec := 6 + 2*i
			startSec := max(0, endSec-6)
			start := base.Add(time.Duration(startSec) * time.Second)
			end := base.Add(time.Duration(endSec) * time.Second)
			mgr.observeTransferSpeed(sess, start, end, 400_000, 1.0, "part-001.mp4.part")
		}
		if len(sess.incidents) != 1 || sess.incidents[0].Kind != library.LiveIncidentSlow {
			t.Fatalf("expected 1 slow incident for 0.5x aggregate HLS delivery, got %+v", sess.incidents)
		}
		if sess.incidents[0].DurationSec < 39.5 || sess.incidents[0].DurationSec > 40.5 {
			t.Fatalf("slow DurationSec = %.1f, want ~40.0s (not overlapped sum)", sess.incidents[0].DurationSec)
		}

		// Recover to 1.0x pipelined delivery (1.5s per-segment overlapped, completing every 1.0s) for 12s.
		for i := 0; i < 12; i++ {
			endSec := 41 + i
			start := base.Add(time.Duration(endSec)*time.Second - 1500*time.Millisecond)
			end := base.Add(time.Duration(endSec) * time.Second)
			mgr.observeTransferSpeed(sess, start, end, 500_000, 1.0, "part-001.mp4.part")
		}
		if sess.slow.activeIdx != -1 {
			t.Fatalf("expected HLS slow detector closed after 10s >=0.90 recovery, activeIdx=%d", sess.slow.activeIdx)
		}
		if sess.incidents[0].DurationSec < 39.5 || sess.incidents[0].DurationSec > 40.5 {
			t.Fatalf("after recovery slow DurationSec = %.1f, want ~40.0s (recovery tail must not inflate duration)", sess.incidents[0].DurationSec)
		}
	})

	t.Run("rollover resets HLS slow detector and high-water mark cleanly across parts", func(t *testing.T) {
		mgr, sess := newHLSHarness()
		cur := base
		for i := 0; i < 10; i++ {
			next := cur.Add(2 * time.Second)
			mgr.observeTransferSpeed(sess, cur, next, 400_000, 1.0, "part-001.mp4.part")
			cur = next
		}
		if len(sess.incidents) != 0 {
			t.Fatalf("expected 0 incidents after 20s (<30s), got %+v", sess.incidents)
		}
		mgr.closeSessionSlowIncident(sess, cur)
		if !sess.slow.slowSince.IsZero() || !sess.slow.hlsHighWaterEnd.IsZero() || sess.slow.flvEpisodeWall != 0 {
			t.Fatalf("expected slow detector reset after rollover, got %+v", sess.slow)
		}
		for i := 0; i < 10; i++ {
			next := cur.Add(2 * time.Second)
			mgr.observeTransferSpeed(sess, cur, next, 400_000, 1.0, "part-002.mp4.part")
			cur = next
		}
		if len(sess.incidents) != 0 {
			t.Fatalf("expected rollover to isolate HLS slow windows across parts, got %+v", sess.incidents)
		}
	})
}
