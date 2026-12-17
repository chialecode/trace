package live

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/site"
)

// buildSyntheticLiveTSSegment returns one MPEG-TS segment (H.264 + AAC) of
// frames video frames at 30 fps starting at start90k.
func buildSyntheticLiveTSSegment(t *testing.T, start90k int64, frames int) []byte {
	t.Helper()
	sps := mustHex(t, testAVCSPSHex)
	pps := mustHex(t, testAVCPPSHex)
	idr := mustHex(t, testAVCSliceHex)
	vTrack := &mpegts.Track{PID: 256, Codec: &codecs.H264{}}
	aTrack := &mpegts.Track{PID: 257, Codec: &codecs.MPEG4Audio{Config: mpeg4audio.Config{
		Type: mpeg4audio.ObjectTypeAACLC, SampleRate: 48000, ChannelConfig: 2,
	}}}
	var buf bytes.Buffer
	w := &mpegts.Writer{W: &buf, Tracks: []*mpegts.Track{vTrack, aTrack}}
	if err := w.Initialize(); err != nil {
		t.Fatalf("mpegts.Writer.Initialize: %v", err)
	}
	const step = int64(3000)
	for i := 0; i < frames; i++ {
		dts := start90k + int64(i)*step
		if err := w.WriteH264(vTrack, dts, dts, [][]byte{sps, pps, idr}); err != nil {
			t.Fatalf("WriteH264: %v", err)
		}
	}
	audioFrames := int(int64(frames) * step * 48000 / 90000 / 1024)
	for i := 0; i < audioFrames; i++ {
		pts := start90k + int64(i)*1024*90000/48000
		if err := w.WriteMPEG4Audio(aTrack, pts, [][]byte{testAACSilentFrame}); err != nil {
			t.Fatalf("WriteMPEG4Audio: %v", err)
		}
	}
	return buf.Bytes()
}

// liveTSPlaylistHandler serves a finished 3-segment MPEG-TS playlist under prefix.
func liveTSPlaylistHandler(t *testing.T, mux *http.ServeMux, prefix string, hits *atomic.Int32) {
	t.Helper()
	const frames = 60 // 2 s per segment
	segs := make([][]byte, 3)
	for i := range segs {
		segs[i] = buildSyntheticLiveTSSegment(t, 90000+int64(i)*frames*3000, frames)
	}
	mux.HandleFunc(prefix+"/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			t.Errorf("HLS playlist request leaked Cookie")
		}
		if hits != nil {
			hits.Add(1)
		}
		w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:1\n"+
			"#EXTINF:2.0,\nseg1.ts?sign=s\n#EXTINF:2.0,\nseg2.ts?sign=s\n#EXTINF:2.0,\nseg3.ts?sign=s\n#EXT-X-ENDLIST\n")
	})
	for i := range segs {
		data := segs[i]
		mux.HandleFunc(fmt.Sprintf("%s/seg%d.ts", prefix, i+1), func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "video/mp2t")
			_, _ = w.Write(data)
		})
	}
}

func TestSplitFMP4InitSeparatesHeaderFromFragments(t *testing.T) {
	t.Parallel()
	box := func(typ string, payload int) []byte {
		b := make([]byte, 8+payload)
		b[3] = byte(8 + payload)
		copy(b[4:8], typ)
		return b
	}
	raw := append(append(append(box("ftyp", 4), box("moov", 8)...), box("moof", 4)...), box("mdat", 2)...)
	initPart, frag := splitFMP4Init(raw)
	if len(initPart) != 28 || len(frag) != 22 || string(frag[4:8]) != "moof" {
		t.Fatalf("split = %d/%d", len(initPart), len(frag))
	}
	initPart, frag = splitFMP4Init(raw[28:])
	if len(initPart) != 0 || len(frag) != 22 {
		t.Fatalf("fragment-only split = %d/%d", len(initPart), len(frag))
	}
}

func TestDouyinHLSTSRecordingAndFLVFallback(t *testing.T) {
	t.Parallel()
	const secUID = "MS4wLjABAAAA_hls_ts_creator"
	var flvHits, hlsOnlyHits, backupHits, blockedHLSHits atomic.Int32
	mux := http.NewServeMux()
	liveTSPlaylistHandler(t, mux, "/hlsonly", &hlsOnlyHits)
	liveTSPlaylistHandler(t, mux, "/backup", &backupHits)
	liveTSPlaylistHandler(t, mux, "/blocked", &blockedHLSHits)
	mux.HandleFunc("/live/dead.flv", func(w http.ResponseWriter, _ *http.Request) {
		flvHits.Add(1)
		http.NotFound(w, nil)
	})
	mux.HandleFunc("/live/limited.flv", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	})
	liveMgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
	provider := newFakeDouyinLiveProvider()
	liveMgr.RegisterSiteProvider(provider)
	transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

	run := func(roomID, webRID string, plan site.LiveStreamPlan) RoomState {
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
				Status: st, Title: "HLS 测试", Uname: "抖音主播", LiveSince: 1700040000}, nil
		}
		plan.Site, plan.AccountUID, plan.WebRID, plan.RoomID = site.Douyin, secUID, webRID, roomID
		plan.Status, plan.Media = site.LiveStateLive, transport
		provider.streamFn = func(_, _ string, _ []string, _ int) (site.LiveStreamPlan, error) { return plan, nil }
		st, err := liveMgr.StartDouyinRecording(context.Background(), secUID, webRID)
		if err != nil {
			t.Fatalf("StartDouyinRecording(%s): %v", roomID, err)
		}
		if st.Transport != douyinPlanTransport(plan) {
			t.Fatalf("initial transport = %q", st.Transport)
		}
		return waitUntilRoomIdle(t, liveMgr, "douyin:live:"+roomID, 15*time.Second)
	}
	checkPart := func(done RoomState) {
		t.Helper()
		summary, err := download.InspectMP4File(filepath.Join(done.RecordItemDir, "part-001.mp4"))
		if err != nil || !summary.MoovBeforeMdat || summary.DurationSec < 4.0 {
			t.Fatalf("invalid part-001.mp4: summary=%+v err=%v", summary, err)
		}
		rawItem, _ := os.ReadFile(filepath.Join(done.RecordItemDir, "item.json"))
		if strings.Contains(string(rawItem), "sign=") || strings.Contains(string(rawItem), ".m3u8") {
			t.Fatalf("stream URL leaked into item.json: %s", rawItem)
		}
	}

	// 1. HLS-only room: TS segments are remuxed into one playable part.
	done := run("7400000000000000401", "400401", site.LiveStreamPlan{
		Transport: site.LiveTransportHLSTS, Format: "m3u8", Codec: "avc", Quality: 400, QualityName: "蓝光",
		URLs: []string{srv.URL + "/hlsonly/index.m3u8?sign=p"},
	})
	if done.StopReason != "ended" || done.RecordSegments != 1 || done.Transport != string(site.LiveTransportHLSTS) {
		t.Fatalf("HLS-only state: %+v", done)
	}
	checkPart(done)

	// 2. FLV node 404 -> same part falls back to the same-tier HLS line.
	done = run("7400000000000000402", "400402", site.LiveStreamPlan{
		Transport: site.LiveTransportHTTPFLV, Format: "flv", Codec: "avc", Quality: 10000, QualityName: "原画",
		URLs:    []string{srv.URL + "/live/dead.flv?sign=f"},
		HLSURLs: []string{srv.URL + "/backup/index.m3u8?sign=b"},
	})
	if done.StopReason != "ended" || done.RecordSegments != 1 || done.QualityName != "原画" {
		t.Fatalf("FLV->HLS fallback state: %+v", done)
	}
	if flvHits.Load() != 1 || backupHits.Load() < 1 {
		t.Fatalf("expected FLV attempt then HLS backup: flv=%d hls=%d", flvHits.Load(), backupHits.Load())
	}
	checkPart(done)

	// 3. Rate limiting on FLV stops the session; the HLS line is never touched.
	done = run("7400000000000000403", "400403", site.LiveStreamPlan{
		Transport: site.LiveTransportHTTPFLV, Format: "flv", Codec: "avc", QualityName: "原画",
		URLs:    []string{srv.URL + "/live/limited.flv?sign=f"},
		HLSURLs: []string{srv.URL + "/blocked/index.m3u8?sign=b"},
	})
	if done.StopReason != site.ErrKindRateLimited || blockedHLSHits.Load() != 0 {
		t.Fatalf("rate-limited FLV must stop without HLS fallback: state=%+v hlsHits=%d", done, blockedHLSHits.Load())
	}
}

// A transient FLV failure followed by a broken HLS backup line must not end
// the recording: the original FLV error drives a normal reconnect.
func TestDouyinBrokenHLSFallbackKeepsReconnectingOnFLV(t *testing.T) {
	t.Parallel()
	const (
		secUID = "MS4wLjABAAAA_hls_broken_creator"
		roomID = "7400000000000000404"
		webRID = "400404"
	)
	avcFLV := buildSyntheticFLVBytes(t, "avc", 45)
	var flvHits, hlsHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/live/flaky.flv", func(w http.ResponseWriter, _ *http.Request) {
		if flvHits.Add(1) == 1 {
			http.NotFound(w, nil)
			return
		}
		w.Header().Set("Content-Type", "video/x-flv")
		_, _ = w.Write(avcFLV)
	})
	mux.HandleFunc("/broken/index.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		hlsHits.Add(1)
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte("<html>not a playlist</html>"))
	})
	liveMgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
	provider := newFakeDouyinLiveProvider()
	liveMgr.RegisterSiteProvider(provider)
	transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)
	provider.statusFn = func(_, _ string, call int) (site.LiveStatus, error) {
		st := site.LiveStateLive
		if call >= 3 { // 1 = start, 2 = reconnect after the failed fallback, 3 = after the FLV part
			st = site.LiveStateOffline
		}
		return site.LiveStatus{Site: site.Douyin, AccountUID: secUID, WebRID: webRID, RoomID: roomID,
			Status: st, Title: "HLS 备用线路损坏", Uname: "抖音主播", LiveSince: 1700050000}, nil
	}
	provider.streamFn = func(_, _ string, _ []string, _ int) (site.LiveStreamPlan, error) {
		return site.LiveStreamPlan{
			Site: site.Douyin, AccountUID: secUID, WebRID: webRID, RoomID: roomID,
			Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV, Format: "flv",
			Codec: "avc", Quality: 10000, QualityName: "原画", Media: transport,
			URLs:    []string{srv.URL + "/live/flaky.flv?sign=f"},
			HLSURLs: []string{srv.URL + "/broken/index.m3u8?sign=b"},
		}, nil
	}
	if _, err := liveMgr.StartDouyinRecording(context.Background(), secUID, webRID); err != nil {
		t.Fatalf("StartDouyinRecording: %v", err)
	}
	done := waitUntilRoomIdle(t, liveMgr, "douyin:live:"+roomID, 15*time.Second)
	if done.StopReason != "ended" || done.RecordSegments != 1 || flvHits.Load() != 2 || hlsHits.Load() < 1 {
		t.Fatalf("want ended with 1 FLV segment after reconnect: state=%+v flv=%d hls=%d", done, flvHits.Load(), hlsHits.Load())
	}
}

func TestDouyinHLSFallbackResultOnlySurfacesSessionStops(t *testing.T) {
	t.Parallel()
	flvErr := &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, HTTPStatus: 404, Message: "flv 404"}
	for _, tc := range []struct {
		name    string
		written int64
		hlsErr  error
		want    error
	}{
		{"schema change reports FLV error", 0, &site.Error{Site: site.Douyin, Kind: site.ErrKindSchemaChanged}, flvErr},
		{"blocked codec reports FLV error", 0, &site.Error{Site: site.Douyin, Kind: site.ErrKindBlocked}, flvErr},
		{"rate limit stops", 0, &site.Error{Site: site.Douyin, Kind: site.ErrKindRateLimited}, nil},
		{"storage stops", 0, &site.Error{Site: site.Douyin, Kind: site.ErrKindStorage}, nil},
		{"after HLS media keep HLS error", 10, &site.Error{Site: site.Douyin, Kind: site.ErrKindSchemaChanged}, nil},
		{"success", 10, nil, nil},
	} {
		got := douyinHLSFallbackResult(tc.written, tc.hlsErr, flvErr)
		want := tc.want
		if want == nil {
			want = tc.hlsErr
		}
		if got != want {
			t.Errorf("%s: got %v, want %v", tc.name, got, want)
		}
	}
}
