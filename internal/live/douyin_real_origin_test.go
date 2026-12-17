package live

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/site"
)

// buildSyntheticAudioOnlyFLV returns an audio-only FLV (what an `ao` URL with
// only_audio=1 still serves when the real_origin trick does not apply).
func buildSyntheticAudioOnlyFLV(t *testing.T, durationMs uint32) []byte {
	t.Helper()
	fb := newFLVBuilder(0x04)
	fb.writeOnMetaData()
	fb.writeAACConfig(0, testAACConfig48kStereo)
	for ts := uint32(0); ts <= durationMs; ts += 21 {
		fb.writeAACFrame(ts, testAACSilentFrame)
	}
	return fb.buf.Bytes()
}

func serveFLV(body []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write(body)
	}
}

func TestChooseRealOriginPrefersUnlessSmallerOrCodecDisabled(t *testing.T) {
	t.Parallel()
	avcFirst := []string{"avc", "av1", "hevc"}
	hevcFirst := []string{"hevc", "avc"}
	for _, tc := range []struct {
		name       string
		probeCodec string
		w, h       int
		fallback   site.LiveStreamPlan
		order      []string
		want       bool
		reason     string
	}{
		{"larger picture is chosen", "hevc", 1088, 1920,
			site.LiveStreamPlan{Codec: "avc", NominalWidth: 720, NominalHeight: 1280}, avcFirst, true, "real_origin_preferred"},
		{"smaller picture is never chosen", "hevc", 720, 1280,
			site.LiveStreamPlan{Codec: "hevc", NominalWidth: 1080, NominalHeight: 1920}, hevcFirst, false, "lower_resolution"},
		{"same picture HEVC beats AVC even when AVC is listed first", "hevc", 1080, 1920,
			site.LiveStreamPlan{Codec: "avc", NominalWidth: 1080, NominalHeight: 1920}, avcFirst, true, "real_origin_preferred"},
		{"same picture and codec prefers untranscoded source", "hevc", 1088, 1920,
			site.LiveStreamPlan{Codec: "hevc", NominalWidth: 1080, NominalHeight: 1920}, avcFirst, true, "real_origin_preferred"},
		{"unknown nominal size still prefers real origin", "hevc", 1080, 1920,
			site.LiveStreamPlan{Codec: "avc"}, avcFirst, true, "real_origin_preferred"},
		{"codec removed from codecOrder is rejected", "hevc", 1080, 1920,
			site.LiveStreamPlan{Codec: "avc", NominalWidth: 1080, NominalHeight: 1920}, []string{"avc", "av1"}, false, "codec_disabled"},
		{"empty codecOrder accepts", "hevc", 1080, 1920,
			site.LiveStreamPlan{Codec: "avc"}, nil, true, "real_origin_preferred"},
		{"about 1% smaller stays within tolerance", "hevc", 1080, 1901,
			site.LiveStreamPlan{Codec: "avc", NominalWidth: 1080, NominalHeight: 1920}, avcFirst, true, "real_origin_preferred"},
		{"about 3% smaller is rejected", "hevc", 1080, 1862,
			site.LiveStreamPlan{Codec: "avc", NominalWidth: 1080, NominalHeight: 1920}, avcFirst, false, "lower_resolution"},
		{"padding difference compares area not width", "hevc", 1080, 1912,
			site.LiveStreamPlan{Codec: "avc", NominalWidth: 1088, NominalHeight: 1920}, avcFirst, true, "real_origin_preferred"},
		{"missing probe size rejects", "avc", 0, 0,
			site.LiveStreamPlan{Codec: "avc"}, avcFirst, false, "no_resolution"},
	} {
		got, reason := chooseRealOrigin(tc.probeCodec, tc.w, tc.h, tc.fallback, tc.order)
		if got != tc.want || reason != tc.reason {
			t.Errorf("%s: got (%v,%s), want (%v,%s)", tc.name, got, reason, tc.want, tc.reason)
		}
	}
}

func TestProbeFLVFirstVideoFrameReusesConnectionAndRejectsBadStreams(t *testing.T) {
	t.Parallel()
	hevcFLV := buildSyntheticFLVBytes(t, "hevc12", 45)
	audioFLV := buildSyntheticAudioOnlyFLV(t, 5000)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })

	var hevcHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/ro/hevc.flv", func(w http.ResponseWriter, r *http.Request) {
		hevcHits.Add(1)
		serveFLV(hevcFLV)(w, r)
	})
	mux.HandleFunc("/ro/audio.flv", serveFLV(audioFLV))
	mux.HandleFunc("/ro/missing.flv", http.NotFound)
	mux.HandleFunc("/ro/stall.flv", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write(hevcFLV[:13])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		select {
		case <-hold:
		case <-r.Context().Done():
		}
	})
	mgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
	transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)
	ctx := context.Background()

	res := mgr.probeFLVFirstVideoFrame(ctx, transport, srv.URL+"/ro/hevc.flv?sign=x", 6*time.Second, 8<<20)
	if res.conn == nil || res.codec != "hevc" || res.width != 640 || res.height != 360 || res.err != nil {
		t.Fatalf("probe hevc: %+v", res)
	}
	replayed, err := io.ReadAll(res.conn.body)
	_ = res.conn.Close()
	if err != nil || !bytes.Equal(replayed, hevcFLV) {
		t.Fatalf("probe connection must replay the full stream: err=%v got=%d want=%d bytes", err, len(replayed), len(hevcFLV))
	}
	if hevcHits.Load() != 1 {
		t.Fatalf("probe must use exactly one connection, got %d", hevcHits.Load())
	}

	for _, tc := range []struct {
		path     string
		maxBytes int64
		timeout  time.Duration
		reason   string
	}{
		{"/ro/audio.flv", 8 << 20, 6 * time.Second, "audio_only"},
		{"/ro/missing.flv", 8 << 20, 6 * time.Second, "connect_" + site.ErrKindUnavailable},
		{"/ro/hevc.flv", 64, 6 * time.Second, "byte_cap"},
		{"/ro/stall.flv", 8 << 20, 200 * time.Millisecond, "timeout"},
	} {
		got := mgr.probeFLVFirstVideoFrame(ctx, transport, srv.URL+tc.path, tc.timeout, tc.maxBytes)
		if got.conn != nil || got.reason != tc.reason || got.err != nil {
			t.Errorf("probe %s: conn=%v reason=%q err=%v, want reason %q", tc.path, got.conn != nil, got.reason, got.err, tc.reason)
		}
	}
}

func TestDouyinRealOriginSelectedAfterProbeAndFallsBackToOrigin(t *testing.T) {
	t.Parallel()
	const secUID = "MS4wLjABAAAA_real_origin_creator"
	avcFLV := buildSyntheticFLVBytes(t, "avc", 45)
	hevcFLV := buildSyntheticFLVBytes(t, "hevc12", 45)
	audioFLV := buildSyntheticAudioOnlyFLV(t, 5000)

	var originHits, realHits, audioHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/live/origin.flv", func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		serveFLV(avcFLV)(w, r)
	})
	mux.HandleFunc("/live/real.flv", func(w http.ResponseWriter, r *http.Request) {
		realHits.Add(1)
		serveFLV(hevcFLV)(w, r)
	})
	mux.HandleFunc("/live/real-audio.flv", func(w http.ResponseWriter, r *http.Request) {
		audioHits.Add(1)
		serveFLV(audioFLV)(w, r)
	})
	liveMgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
	provider := newFakeDouyinLiveProvider()
	liveMgr.RegisterSiteProvider(provider)
	transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

	run := func(roomID, webRID, realPath string) RoomState {
		t.Helper()
		provider.mu.Lock()
		provider.statusCalls = make(map[string]int)
		provider.streamCalls = make(map[string]int)
		provider.mu.Unlock()
		provider.statusFn = func(_, _ string, call int) (site.LiveStatus, error) {
			st := site.LiveStateLive
			if call >= 2 {
				st = site.LiveStateOffline
			}
			return site.LiveStatus{Site: site.Douyin, AccountUID: secUID, WebRID: webRID, RoomID: roomID,
				Status: st, Title: "真原画测试", Uname: "抖音主播", LiveSince: 1700030000}, nil
		}
		provider.streamFn = func(_, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
			return site.LiveStreamPlan{
				Site: site.Douyin, AccountUID: secUID, WebRID: webRID, RoomID: roomID,
				Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV,
				Format: "flv", Codec: "avc", Quality: 10000, QualityName: "原画",
				NominalWidth: 320, NominalHeight: 180,
				URLs:  []string{srv.URL + "/live/origin.flv?sign=o"},
				Media: transport,
				RealOrigin: &site.LiveStreamCandidate{
					Quality: 10001, QualityName: "真原画",
					URLs: []string{srv.URL + realPath + "?sign=r"},
				},
			}, nil
		}
		if _, err := liveMgr.StartDouyinRecording(context.Background(), secUID, webRID); err != nil {
			t.Fatalf("StartDouyinRecording: %v", err)
		}
		return waitUntilRoomIdle(t, liveMgr, "douyin:live:"+roomID, 10*time.Second)
	}

	// Probe passes (HEVC 640x360 > nominal origin 320x180): real_origin on one connection.
	done := run("7400000000000000301", "300301", "/live/real.flv")
	if done.StopReason != "ended" || done.RecordSegments != 1 || done.QualityName != "真原画" || done.Codec != "hevc" {
		t.Fatalf("real_origin state: %+v", done)
	}
	if realHits.Load() != 1 || originHits.Load() != 0 {
		t.Fatalf("real_origin must reuse the probe connection: real=%d origin=%d", realHits.Load(), originHits.Load())
	}
	rawItem, _ := os.ReadFile(filepath.Join(done.RecordItemDir, "item.json"))
	if !strings.Contains(string(rawItem), "真原画") || strings.Contains(string(rawItem), "sign=") {
		t.Fatalf("item.json must record 真原画 without stream URLs: %s", rawItem)
	}

	// Probe sees audio only: fall back to origin with unchanged metadata.
	done = run("7400000000000000302", "300302", "/live/real-audio.flv")
	if done.StopReason != "ended" || done.RecordSegments != 1 || done.QualityName != "原画" || done.Codec != "avc" {
		t.Fatalf("fallback state: %+v", done)
	}
	if audioHits.Load() != 1 || originHits.Load() != 1 {
		t.Fatalf("fallback must probe once then record origin: audio=%d origin=%d", audioHits.Load(), originHits.Load())
	}
}
