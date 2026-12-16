package download

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/mpeg4audio"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts"
	"github.com/bluenviron/mediacommon/v2/pkg/formats/mpegts/codecs"
	"trace.invalid/trace/internal/hlsremux"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

const (
	hlsTestHEVCVPSHex = "40010c01ffff016000000300900000030000030078959809"
	hlsTestHEVCSPSHex = "420101016000000300900000030000030078a00502016965959a4932bc05a80808082000000300200000030321"
	hlsTestHEVCPPSHex = "4401c172b46240"
	hlsTestHEVCIDRHex = "2601af0940a1b2c3d4e5f601"
	hlsTestHEVCTrail  = "0201d0094011223344556677"
)

var hlsTestAACSilent = []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c}

func mustHexBytes(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex decode: %v", err)
	}
	return b
}

func buildSynthHLSTSH264Segment(t *testing.T, start90k int64, frames int, sampleRate int) []byte {
	t.Helper()
	sps := mustHexBytes(t, synthAVCSPSHex)
	pps := mustHexBytes(t, synthAVCPPSHex)
	idr := mustHexBytes(t, synthAVCIDRHex)

	vTrack := &mpegts.Track{PID: 256, Codec: &codecs.H264{}}
	aTrack := &mpegts.Track{
		PID: 257,
		Codec: &codecs.MPEG4Audio{
			Config: mpeg4audio.Config{
				Type:          mpeg4audio.ObjectTypeAACLC,
				SampleRate:    sampleRate,
				ChannelConfig: 2,
			},
		},
	}
	var buf bytes.Buffer
	w := &mpegts.Writer{W: &buf, Tracks: []*mpegts.Track{vTrack, aTrack}}
	if err := w.Initialize(); err != nil {
		t.Fatalf("mpegts.Writer.Initialize: %v", err)
	}
	const step = int64(3000) // 30 fps at 90kHz
	for i := 0; i < frames; i++ {
		dts := (start90k + int64(i)*step) & 0x1FFFFFFFF
		au := [][]byte{idr}
		if i == 0 {
			au = [][]byte{sps, pps, idr}
		}
		if err := w.WriteH264(vTrack, dts, dts, au); err != nil {
			t.Fatalf("WriteH264: %v", err)
		}
	}
	audioFrames := int((uint64(frames) * uint64(step) * uint64(sampleRate) / 90000) / 1024)
	if audioFrames < 1 {
		audioFrames = 1
	}
	for i := 0; i < audioFrames; i++ {
		aPTS := (start90k + 540 + int64(uint64(i)*1024*90000/uint64(sampleRate))) & 0x1FFFFFFFF
		if err := w.WriteMPEG4Audio(aTrack, aPTS, [][]byte{hlsTestAACSilent}); err != nil {
			t.Fatalf("WriteMPEG4Audio: %v", err)
		}
	}
	return buf.Bytes()
}

func buildSynthHLSTSH265Segment(t *testing.T, start90k int64, frames int) []byte {
	t.Helper()
	vps := mustHexBytes(t, hlsTestHEVCVPSHex)
	sps := mustHexBytes(t, hlsTestHEVCSPSHex)
	pps := mustHexBytes(t, hlsTestHEVCPPSHex)
	idr := mustHexBytes(t, hlsTestHEVCIDRHex)
	trail := mustHexBytes(t, hlsTestHEVCTrail)

	vTrack := &mpegts.Track{PID: 256, Codec: &codecs.H265{}}
	aTrack := &mpegts.Track{
		PID: 257,
		Codec: &codecs.MPEG4Audio{
			Config: mpeg4audio.Config{
				Type:          mpeg4audio.ObjectTypeAACLC,
				SampleRate:    48000,
				ChannelConfig: 2,
			},
		},
	}
	var buf bytes.Buffer
	w := &mpegts.Writer{W: &buf, Tracks: []*mpegts.Track{vTrack, aTrack}}
	if err := w.Initialize(); err != nil {
		t.Fatal(err)
	}
	const step = int64(3600) // 25 fps
	for i := 0; i < frames; i++ {
		dts := (start90k + int64(i)*step) & 0x1FFFFFFFF
		au := [][]byte{trail}
		if i == 0 {
			au = [][]byte{vps, sps, pps, idr}
		}
		if err := w.WriteH265(vTrack, dts, dts, au); err != nil {
			t.Fatal(err)
		}
	}
	audioFrames := int((uint64(frames) * uint64(step) * 48000 / 90000) / 1024)
	for i := 0; i < audioFrames; i++ {
		aPTS := (start90k + int64(uint64(i)*1024*90000/48000)) & 0x1FFFFFFFF
		if err := w.WriteMPEG4Audio(aTrack, aPTS, [][]byte{hlsTestAACSilent}); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func buildSynthHLSFMP4TrackParts(t *testing.T, video bool, segCount int) (initBytes []byte, segs [][]byte) {
	t.Helper()
	init := mp4.CreateEmptyInit()
	var sampleData []byte
	var ts uint32
	var dur uint32
	var framesPerSeg int
	if video {
		sps := mustHexBytes(t, synthAVCSPSHex)
		pps := mustHexBytes(t, synthAVCPPSHex)
		idr := mustHexBytes(t, synthAVCIDRHex)
		sampleData = hlsremux.PackLengthPrefixedNALUs([][]byte{idr})
		ts = 30000
		dur = 1000
		framesPerSeg = 30
		init.Moov.Mvhd.Timescale = ts
		vTrak := init.AddEmptyTrack(ts, "video", "und")
		if err := vTrak.SetAVCDescriptor("avc1", [][]byte{sps}, [][]byte{pps}, true); err != nil {
			t.Fatal(err)
		}
		vTrak.Tkhd.Width = mp4.Fixed32(640 << 16)
		vTrak.Tkhd.Height = mp4.Fixed32(360 << 16)
	} else {
		sampleData = hlsTestAACSilent
		ts = 48000
		dur = 1024
		framesPerSeg = 47
		init.Moov.Mvhd.Timescale = ts
		aTrak := init.AddEmptyTrack(ts, "audio", "und")
		if err := aTrak.SetAACDescriptor(aac.AAClc, int(ts)); err != nil {
			t.Fatal(err)
		}
	}
	var ib bytes.Buffer
	if err := init.Encode(&ib); err != nil {
		t.Fatal(err)
	}
	initBytes = ib.Bytes()

	for s := 0; s < segCount; s++ {
		frag, err := mp4.CreateFragment(uint32(s+1), 1)
		if err != nil {
			t.Fatal(err)
		}
		baseDTS := uint64(s*framesPerSeg) * uint64(dur)
		for i := 0; i < framesPerSeg; i++ {
			frag.AddFullSample(mp4.FullSample{
				Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: dur, Size: uint32(len(sampleData))},
				DecodeTime: baseDTS + uint64(i)*uint64(dur),
				Data:       sampleData,
			})
		}
		var fb bytes.Buffer
		if err := frag.Encode(&fb); err != nil {
			t.Fatal(err)
		}
		segs = append(segs, fb.Bytes())
	}
	return initBytes, segs
}

func newTestHLSManager(t *testing.T, handler http.Handler) (*Manager, *httptest.Server) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle("/", handler)
	mgr, _, srv := setupDownloadEnv(t, mux, 1)
	mgr.SetBackoffScale(time.Millisecond)
	return mgr, srv
}

func TestDownloadHLSVOD_MPEGTS_H264_AAC_WithDiscontinuity(t *testing.T) {
	t.Parallel()
	// Mimics ACT-035 Weibo live replay: direct media playlist, 44.1kHz AAC,
	// non-zero initial PTS, #EXT-X-DISCONTINUITY resetting clock, cookieless + Referer.
	seg0 := buildSynthHLSTSH264Segment(t, 135000, 30, 44100)
	seg1 := buildSynthHLSTSH264Segment(t, 135000+90000, 30, 44100)
	seg2 := buildSynthHLSTSH264Segment(t, 135000, 30, 44100) // clock reset on discontinuity
	seg3 := buildSynthHLSTSH264Segment(t, 135000+90000, 30, 44100)
	segs := map[string][]byte{
		"/replay/0.ts": seg0,
		"/replay/1.ts": seg1,
		"/replay/2.ts": seg2,
		"/replay/3.ts": seg3,
	}

	var sawCookie atomic.Bool
	var badReferer atomic.Bool
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			sawCookie.Store(true)
		}
		if r.Header.Get("Referer") != "https://weibo.com/" {
			badReferer.Store(true)
		}
		if r.URL.Path == "/replay/index.m3u8" {
			w.Header().Set("Content-Type", "application/x-mpegURL")
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n" +
				"#EXTINF:1.000,\n0.ts\n#EXTINF:1.000,\n1.ts\n" +
				"#EXT-X-DISCONTINUITY\n" +
				"#EXTINF:1.000,\n2.ts\n#EXTINF:1.000,\n3.ts\n#EXT-X-ENDLIST\n"))
			return
		}
		if body, ok := segs[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	mgr, srv := newTestHLSManager(t, handler)
	dir := t.TempDir()
	checkNames := watchNames(t, dir)
	finalPath := filepath.Join(dir, "video.mp4")

	summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:           site.WeiboMediaTransport("", true),
		PlaylistURLs:        []string{srv.URL + "/replay/index.m3u8?Expires=1799999999&ssig=synth"},
		FinalPath:           finalPath,
		ExpectedDurationSec: 4.1,
	})
	checkNames()
	if err != nil {
		t.Fatalf("DownloadHLSVOD: %v", err)
	}
	if sawCookie.Load() {
		t.Fatalf("HLS CDN request leaked Cookie header")
	}
	if badReferer.Load() {
		t.Fatalf("HLS CDN request missing expected Weibo Referer")
	}
	if !summary.MoovBeforeMdat || summary.SHA256 == "" || summary.Width != 640 || summary.Height != 360 {
		t.Fatalf("unexpected summary: %+v", summary)
	}
	if math.Abs(summary.DurationSec-4.0) > 0.25 {
		t.Fatalf("DurationSec = %.3f, want ~4.0", summary.DurationSec)
	}
	full, err := InspectMP4FileContext(context.Background(), finalPath)
	if err != nil {
		t.Fatalf("InspectMP4FileContext: %v", err)
	}
	if full.SHA256 != summary.SHA256 || !full.MoovBeforeMdat || len(full.Handlers) != 2 {
		t.Fatalf("mismatch full=%+v summary=%+v", full, summary)
	}
	// Verify all temp files were cleaned up.
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "video.mp4" {
		t.Fatalf("unexpected remaining files in %s: %+v", dir, entries)
	}
}

func TestDownloadHLSVOD_MPEGTS_H265_AAC(t *testing.T) {
	t.Parallel()
	seg0 := buildSynthHLSTSH265Segment(t, 90000, 25)
	seg1 := buildSynthHLSTSH265Segment(t, 90000+90000, 25)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hevc.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\nh0.ts\n#EXTINF:1.0,\nh1.ts\n#EXT-X-ENDLIST\n"))
		case "/h0.ts":
			_, _ = w.Write(seg0)
		case "/h1.ts":
			_, _ = w.Write(seg1)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, srv := newTestHLSManager(t, handler)
	finalPath := filepath.Join(t.TempDir(), "video.mp4")
	summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/hevc.m3u8"},
		FinalPath:    finalPath,
	})
	if err != nil {
		t.Fatalf("DownloadHLSVOD(H265): %v", err)
	}
	if !summary.MoovBeforeMdat || !hasTrackHandler(summary.Handlers, "vide") || !hasTrackHandler(summary.Handlers, "soun") {
		t.Fatalf("unexpected H265 summary: %+v", summary)
	}
	foundHVC := false
	for _, c := range summary.Codecs {
		if strings.HasPrefix(c, "hvc") || strings.HasPrefix(c, "hev") {
			foundHVC = true
		}
	}
	if !foundHVC {
		t.Fatalf("expected hvc1 codec in %+v", summary.Codecs)
	}
}

func TestDownloadHLSVOD_FMP4_MasterSeparateAudioAndByteRange(t *testing.T) {
	t.Parallel()
	vInit, vSegs := buildSynthHLSFMP4TrackParts(t, true, 2)
	aInit, aSegs := buildSynthHLSFMP4TrackParts(t, false, 2)

	// Pack video init + 2 segments into one resource served with #EXT-X-BYTERANGE.
	var vCombined bytes.Buffer
	vCombined.Write(vInit)
	vSeg0Off := vCombined.Len()
	vCombined.Write(vSegs[0])
	vCombined.Write(vSegs[1])
	vBlob := vCombined.Bytes()

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n" +
				"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"Main\",DEFAULT=YES,URI=\"audio.m3u8\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=640x360,CODECS=\"avc1.64001e,mp4a.40.2\",AUDIO=\"aud\"\n" +
				"video.m3u8\n"))
		case "/video.m3u8":
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n"+
				"#EXT-X-MAP:URI=\"video.m4s\",BYTERANGE=\"%d@0\"\n"+
				"#EXT-X-BYTERANGE:%d@%d\n#EXTINF:1.000,\nvideo.m4s\n"+
				"#EXT-X-BYTERANGE:%d\n#EXTINF:1.000,\nvideo.m4s\n#EXT-X-ENDLIST\n",
				len(vInit), len(vSegs[0]), vSeg0Off, len(vSegs[1]))
		case "/video.m4s":
			serveRangeBytes(w, r, vBlob, "video/mp4", 0, nil)
		case "/audio.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n" +
				"#EXT-X-MAP:URI=\"ainit.mp4\"\n" +
				"#EXTINF:1.000,\na0.m4s\n#EXTINF:1.000,\na1.m4s\n#EXT-X-ENDLIST\n"))
		case "/ainit.mp4":
			_, _ = w.Write(aInit)
		case "/a0.m4s":
			_, _ = w.Write(aSegs[0])
		case "/a1.m4s":
			_, _ = w.Write(aSegs[1])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, srv := newTestHLSManager(t, handler)
	dir := t.TempDir()
	finalPath := filepath.Join(dir, "video.mp4")

	summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.XMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/master.m3u8"},
		FinalPath:    finalPath,
	})
	if err != nil {
		t.Fatalf("DownloadHLSVOD(fMP4+separate audio): %v", err)
	}
	if !summary.MoovBeforeMdat || !hasTrackHandler(summary.Handlers, "vide") || !hasTrackHandler(summary.Handlers, "soun") {
		t.Fatalf("unexpected fMP4 summary: %+v", summary)
	}
	if math.Abs(summary.DurationSec-2.0) > 0.25 {
		t.Fatalf("DurationSec = %.3f, want ~2.0", summary.DurationSec)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 || entries[0].Name() != "video.mp4" {
		t.Fatalf("leftover temp files: %+v", entries)
	}
}

func TestDownloadHLSVOD_RejectEncryptedAndActiveLivePlaylist(t *testing.T) {
	t.Parallel()
	var segRequests atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/enc.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"key.bin\"\n#EXTINF:2.0,\nseg0.ts\n#EXT-X-ENDLIST\n"))
		case "/live.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2.0,\nseg0.ts\n"))
		default:
			segRequests.Add(1)
			w.WriteHeader(http.StatusOK)
		}
	})

	mgr, srv := newTestHLSManager(t, handler)

	t.Run("EncryptedRejected", func(t *testing.T) {
		dir := t.TempDir()
		_, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
			Transport:    site.WeiboMediaTransport("", true),
			PlaylistURLs: []string{srv.URL + "/enc.m3u8"},
			FinalPath:    filepath.Join(dir, "video.mp4"),
		})
		if !site.IsKind(err, site.ErrKindBlocked) {
			t.Fatalf("expected ErrKindBlocked for encrypted playlist, got %v", err)
		}
		var se *site.Error
		if !errors.As(err, &se) || !se.Unsupported {
			t.Fatalf("expected Unsupported=true on encrypted error: %v", err)
		}
		if segRequests.Load() != 0 {
			t.Fatalf("encrypted playlist unexpectedly fetched %d segments", segRequests.Load())
		}
	})

	t.Run("ActiveLiveWithoutEndlistRejected", func(t *testing.T) {
		dir := t.TempDir()
		_, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
			Transport:    site.WeiboMediaTransport("", true),
			PlaylistURLs: []string{srv.URL + "/live.m3u8"},
			FinalPath:    filepath.Join(dir, "video.mp4"),
		})
		if !site.IsKind(err, site.ErrKindBlocked) {
			t.Fatalf("expected ErrKindBlocked for missing EXT-X-ENDLIST, got %v", err)
		}
		if segRequests.Load() != 0 {
			t.Fatalf("live playlist unexpectedly fetched %d segments", segRequests.Load())
		}
	})
}

func TestDownloadHLSVOD_HostAllowlistAndRedirectRejection(t *testing.T) {
	t.Parallel()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bad-seg-host.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\nhttps://evil.example.net/0.ts\n#EXT-X-ENDLIST\n"))
		case "/bad-redirect.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\nredir.ts\n#EXT-X-ENDLIST\n"))
		case "/redir.ts":
			http.Redirect(w, r, "https://evil.example.net/0.ts", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mgr, srv := newTestHLSManager(t, handler)

	t.Run("OffAllowlistPlaylistHost", func(t *testing.T) {
		_, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
			Transport:    site.WeiboMediaTransport("", false),
			PlaylistURLs: []string{"https://evil.example.net/playlist.m3u8"},
			FinalPath:    filepath.Join(t.TempDir(), "video.mp4"),
		})
		if !site.IsKind(err, site.ErrKindBlocked) {
			t.Fatalf("expected ErrKindBlocked, got %v", err)
		}
	})

	t.Run("OffAllowlistSegmentHost", func(t *testing.T) {
		_, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
			Transport:    site.WeiboMediaTransport("", true),
			PlaylistURLs: []string{srv.URL + "/bad-seg-host.m3u8"},
			FinalPath:    filepath.Join(t.TempDir(), "video.mp4"),
		})
		if !site.IsKind(err, site.ErrKindBlocked) {
			t.Fatalf("expected ErrKindBlocked for off-allowlist segment host, got %v", err)
		}
	})

	t.Run("OffAllowlistSegmentRedirect", func(t *testing.T) {
		_, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
			Transport:    site.WeiboMediaTransport("", true),
			PlaylistURLs: []string{srv.URL + "/bad-redirect.m3u8"},
			FinalPath:    filepath.Join(t.TempDir(), "video.mp4"),
		})
		if !site.IsKind(err, site.ErrKindBlocked) {
			t.Fatalf("expected ErrKindBlocked for off-allowlist redirect, got %v", err)
		}
	})
}

func TestDownloadHLSVOD_MidStreamCancelAndCheckpointResume_ZeroURLPersistence(t *testing.T) {
	t.Parallel()
	segs := [][]byte{
		buildSynthHLSTSH264Segment(t, 90000, 30, 44100),
		buildSynthHLSTSH264Segment(t, 90000+90000, 30, 44100),
		buildSynthHLSTSH264Segment(t, 90000+180000, 30, 44100),
		buildSynthHLSTSH264Segment(t, 90000+270000, 30, 44100),
	}
	var hits [4]atomic.Int32
	var cancelRun1 context.CancelFunc

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:100\n" +
				"#EXTINF:1.0,\n0.ts?Expires=1799999999&ssig=SECRET_SIG_0\n" +
				"#EXTINF:1.0,\n1.ts?Expires=1799999999&ssig=SECRET_SIG_1\n" +
				"#EXTINF:1.0,\n2.ts?Expires=1799999999&ssig=SECRET_SIG_2\n" +
				"#EXTINF:1.0,\n3.ts?Expires=1799999999&ssig=SECRET_SIG_3\n" +
				"#EXT-X-ENDLIST\n"))
		case "/0.ts":
			hits[0].Add(1)
			_, _ = w.Write(segs[0])
		case "/1.ts":
			hits[1].Add(1)
			_, _ = w.Write(segs[1])
		case "/2.ts":
			if hits[2].Add(1) == 1 && cancelRun1 != nil {
				// Simulate pause/cancel right when requesting segment 2 (after 0 & 1 committed).
				cancelRun1()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			_, _ = w.Write(segs[2])
		case "/3.ts":
			hits[3].Add(1)
			_, _ = w.Write(segs[3])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, srv := newTestHLSManager(t, handler)
	dir := t.TempDir()
	finalPath := filepath.Join(dir, "video.mp4")
	temps := hlsVODTempPaths(finalPath)

	ctx1, cancel1 := context.WithCancel(context.Background())
	cancelRun1 = cancel1
	_, err := mgr.DownloadHLSVOD(ctx1, HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/p.m3u8?token=TOP_SECRET_TOKEN"},
		FinalPath:    finalPath,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run 1 err = %v, want context.Canceled", err)
	}

	// Checkpoint & .hls.part MUST remain on disk for resume, with ZERO URLs persisted!
	stateRaw, err := os.ReadFile(temps.videoState)
	if err != nil {
		t.Fatalf("expected checkpoint sidecar on cancel: %v", err)
	}
	stateText := string(stateRaw)
	for _, forbidden := range []string{"http://", "https://", "127.0.0.1", "SECRET_SIG", "TOP_SECRET_TOKEN", "Expires=", "ssig=", ".m3u8", ".ts"} {
		if strings.Contains(stateText, forbidden) {
			t.Fatalf("checkpoint leaked forbidden token %q in %s", forbidden, stateText)
		}
	}

	// Append trailing crash-tail garbage to .hls.part to prove resume truncates to CommittedBytes.
	pf, err := os.OpenFile(temps.videoPart, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open .hls.part: %v", err)
	}
	_, _ = pf.Write([]byte("CORRUPT_CRASH_TAIL_BYTES"))
	_ = pf.Close()

	// Run 2 resumes from segment 2 without re-downloading segments 0 or 1.
	summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/p.m3u8?token=FRESH_TOKEN"},
		FinalPath:    finalPath,
	})
	if err != nil {
		t.Fatalf("run 2 resume failed: %v", err)
	}
	if hits[0].Load() != 1 || hits[1].Load() != 1 {
		t.Fatalf("resumed run re-fetched already-committed segments: hits=%d,%d,%d,%d",
			hits[0].Load(), hits[1].Load(), hits[2].Load(), hits[3].Load())
	}
	if !summary.MoovBeforeMdat || math.Abs(summary.DurationSec-4.0) > 0.25 {
		t.Fatalf("unexpected resumed summary: %+v", summary)
	}
	if _, statErr := os.Stat(temps.videoState); !os.IsNotExist(statErr) {
		t.Fatalf("checkpoint state leaked after completion")
	}
	if _, statErr := os.Stat(temps.videoPart); !os.IsNotExist(statErr) {
		t.Fatalf("part file leaked after completion")
	}
}

func TestDownloadHLSVOD_403ExpiryRefreshMidDownload(t *testing.T) {
	t.Parallel()
	segs := [][]byte{
		buildSynthHLSTSH264Segment(t, 90000, 30, 44100),
		buildSynthHLSTSH264Segment(t, 90000+90000, 30, 44100),
		buildSynthHLSTSH264Segment(t, 90000+180000, 30, 44100),
		buildSynthHLSTSH264Segment(t, 90000+270000, 30, 44100),
	}
	var seg0Hits, seg1Hits, refreshCalls atomic.Int32

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("tok")
		switch r.URL.Path {
		case "/v1.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:50\n" +
				"#EXTINF:1.0,\n0.ts?tok=v1\n#EXTINF:1.0,\n1.ts?tok=v1\n#EXTINF:1.0,\n2.ts?tok=v1\n#EXTINF:1.0,\n3.ts?tok=v1\n#EXT-X-ENDLIST\n"))
		case "/v2.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:50\n" +
				"#EXTINF:1.0,\n0.ts?tok=v2\n#EXTINF:1.0,\n1.ts?tok=v2\n#EXTINF:1.0,\n2.ts?tok=v2\n#EXTINF:1.0,\n3.ts?tok=v2\n#EXT-X-ENDLIST\n"))
		case "/0.ts":
			seg0Hits.Add(1)
			_, _ = w.Write(segs[0])
		case "/1.ts":
			seg1Hits.Add(1)
			_, _ = w.Write(segs[1])
		case "/2.ts":
			if tok != "v2" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write(segs[2])
		case "/3.ts":
			if tok != "v2" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write(segs[3])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, srv := newTestHLSManager(t, handler)
	finalPath := filepath.Join(t.TempDir(), "video.mp4")

	summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/v1.m3u8"},
		FinalPath:    finalPath,
		RefreshURLs: func() ([]string, error) {
			refreshCalls.Add(1)
			return []string{srv.URL + "/v2.m3u8"}, nil
		},
	})
	if err != nil {
		t.Fatalf("DownloadHLSVOD(403 refresh): %v", err)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("refreshCalls = %d, want 1", refreshCalls.Load())
	}
	if seg0Hits.Load() != 1 || seg1Hits.Load() != 1 {
		t.Fatalf("refresh unexpectedly restarted from segment 0: hits=%d,%d", seg0Hits.Load(), seg1Hits.Load())
	}
	if !summary.MoovBeforeMdat || math.Abs(summary.DurationSec-4.0) > 0.25 {
		t.Fatalf("unexpected refreshed summary: %+v", summary)
	}
}

func TestDownloadHLSVOD_LowDiskSpaceRejection(t *testing.T) {
	t.Parallel()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:1.0,\n0.ts\n#EXT-X-ENDLIST\n"))
	})
	mgr, srv := newTestHLSManager(t, handler)
	_, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/p.m3u8"},
		FinalPath:    filepath.Join(t.TempDir(), "video.mp4"),
		FreeDiskBytesFn: func(string) (uint64, error) {
			return 1 << 20, nil // 1 MiB (< 64 MiB floor)
		},
	})
	if !site.IsKind(err, site.ErrKindStorage) {
		t.Fatalf("expected ErrKindStorage for low disk space, got %v", err)
	}
}

func TestDownloadHLSVOD_TaskOwnershipPauseResumeAndCancelCleanup(t *testing.T) {
	t.Parallel()
	segs := make([][]byte, 3)
	for i := range segs {
		segs[i] = buildSynthHLSTSH264Segment(t, int64(i)*90000, 30, 44100)
	}
	var seg0Hits atomic.Int32
	var cancelOnce atomic.Bool
	ctx1, cancel1 := context.WithCancel(context.Background())

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n" +
				"#EXTINF:1.000,\n0.ts\n#EXTINF:1.000,\n1.ts\n#EXTINF:1.000,\n2.ts\n#EXT-X-ENDLIST\n"))
		case "/0.ts":
			seg0Hits.Add(1)
			_, _ = w.Write(segs[0])
		case "/1.ts":
			if cancelOnce.CompareAndSwap(false, true) {
				cancel1()
				return
			}
			_, _ = w.Write(segs[1])
		case "/2.ts":
			_, _ = w.Write(segs[2])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, srv := newTestHLSManager(t, handler)
	itemDir := t.TempDir()
	finalPath := filepath.Join(itemDir, "video.mp4")

	// 1. Off-allowlist URL must fail BEFORE claimTaskFile mutates task.Files.
	rejectedTask := &Task{Site: "weibo", ItemDir: itemDir}
	_, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{"https://evil.example.invalid/p.m3u8"},
		FinalPath:    finalPath,
		Task:         rejectedTask,
	})
	if err == nil {
		t.Fatalf("expected off-allowlist error")
	}
	if len(rejectedTask.Files) != 0 {
		t.Fatalf("off-allowlist rejection should not claim task files, got %+v", rejectedTask.Files)
	}

	// 2. Pause mid-stream with a real Task -> .hls.part & .hls.state stay owned on disk.
	task := &Task{Site: "weibo", ItemDir: itemDir, Status: "running"}
	_, err = mgr.DownloadHLSVOD(ctx1, HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/p.m3u8"},
		FinalPath:    finalPath,
		Task:         task,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	temps := hlsVODTempPaths(finalPath)
	for _, p := range []string{temps.videoPart, temps.videoState} {
		if _, sErr := os.Stat(p); sErr != nil {
			t.Fatalf("expected resumable HLS temp %s on pause: %v", p, sErr)
		}
	}

	// Verify Cancel cleanup deletes BOTH owned HLS temp files cleanly on a snapshot.
	cancelCopy := *task
	cancelCopy.Files = append([]TaskFileProgress(nil), task.Files...)
	// Test resume FIRST so we verify pruneTaskFilesForRetry preserves owned temps!
	pruned, _ := pruneTaskFilesForRetry(*task)
	task.Files = pruned
	summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/p.m3u8"},
		FinalPath:    finalPath,
		Task:         task,
	})
	if err != nil {
		t.Fatalf("resumed DownloadHLSVOD with Task failed: %v", err)
	}
	if seg0Hits.Load() != 1 {
		t.Fatalf("expected segment 0 skipped on task resume, got %d hits", seg0Hits.Load())
	}
	if !summary.MoovBeforeMdat || math.Abs(summary.DurationSec-3.0) > 0.25 {
		t.Fatalf("unexpected resumed task summary: %+v", summary)
	}
	sanitizeAndRecomputeTerminalTask(task)
	for _, f := range task.Files {
		if isTempStagingPath(f.Path) {
			t.Fatalf("terminal task still holds deleted temp row: %+v", f)
		}
	}

	// 3. Separately verify cleanTaskPartFiles removes owned .hls.part and .hls.state on cancel.
	if err := os.WriteFile(temps.videoPart, []byte("part"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(temps.videoState, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanTaskPartFiles(cancelCopy)
	for _, p := range []string{temps.videoPart, temps.videoState} {
		if _, sErr := os.Stat(p); !os.IsNotExist(sErr) {
			t.Fatalf("cleanTaskPartFiles did not remove %s (err=%v)", p, sErr)
		}
	}
}

func TestDownloadHLSVOD_403ExhaustedPreservesCheckpointForRetry(t *testing.T) {
	t.Parallel()
	segs := make([][]byte, 3)
	for i := range segs {
		segs[i] = buildSynthHLSTSH264Segment(t, int64(i)*90000, 30, 44100)
	}
	var seg0Hits atomic.Int32
	var allowV2 atomic.Bool

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("tok")
		switch r.URL.Path {
		case "/v1.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n" +
				"#EXTINF:1.000,\n0.ts?tok=v1\n#EXTINF:1.000,\n1.ts?tok=v1\n#EXTINF:1.000,\n2.ts?tok=v1\n#EXT-X-ENDLIST\n"))
		case "/v2.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n" +
				"#EXTINF:1.000,\n0.ts?tok=v2\n#EXTINF:1.000,\n1.ts?tok=v2\n#EXTINF:1.000,\n2.ts?tok=v2\n#EXT-X-ENDLIST\n"))
		case "/0.ts":
			seg0Hits.Add(1)
			_, _ = w.Write(segs[0])
		case "/1.ts":
			if tok != "v2" || !allowV2.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write(segs[1])
		case "/2.ts":
			if tok != "v2" || !allowV2.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write(segs[2])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, srv := newTestHLSManager(t, handler)
	finalPath := filepath.Join(t.TempDir(), "video.mp4")

	// Run 1: segment 0 commits, segment 1 returns 403 and refresh fails/exhausts ->
	// .hls.part and .hls.state MUST remain on disk so retry resumes from segment 1.
	_, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/v1.m3u8"},
		FinalPath:    finalPath,
		MaxRefreshes: 1,
		RefreshURLs: func() ([]string, error) {
			return []string{srv.URL + "/v1.m3u8"}, nil
		},
	})
	if err == nil {
		t.Fatalf("expected 403 error on exhausted refresh")
	}
	temps := hlsVODTempPaths(finalPath)
	for _, p := range []string{temps.videoPart, temps.videoState} {
		if _, sErr := os.Stat(p); sErr != nil {
			t.Fatalf("expected checkpoint temp %s preserved on 403 exhaustion: %v", p, sErr)
		}
	}

	// Run 2 (Retry): fresh v2 playlist succeeds and skips already-committed segment 0!
	allowV2.Store(true)
	summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/v2.m3u8"},
		FinalPath:    finalPath,
	})
	if err != nil {
		t.Fatalf("retry DownloadHLSVOD after 403 exhaustion: %v", err)
	}
	if seg0Hits.Load() != 1 {
		t.Fatalf("expected segment 0 skipped on retry after 403, got %d hits", seg0Hits.Load())
	}
	if !summary.MoovBeforeMdat || math.Abs(summary.DurationSec-3.0) > 0.25 {
		t.Fatalf("unexpected retry summary: %+v", summary)
	}
}

func TestDownloadHLSVOD_PersistsLiveProgressAcrossDirectAndSwapStage(t *testing.T) {
	t.Parallel()
	const segCount = 6
	segs := make([][]byte, segCount)
	for i := range segs {
		segs[i] = buildSynthHLSTSH264Segment(t, int64(i)*90000, 30, 44100)
	}

	for _, tc := range []struct {
		name      string
		swapStage bool
	}{
		{name: "DirectTask", swapStage: false},
		{name: "ProtectedSwapStageWithExistingCover", swapStage: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				mgr         *Manager
				ownerTaskID string
				midObserved atomic.Bool
				midErr      atomic.Value
				mu          sync.Mutex
				updates     []Task
			)

			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/replay.m3u8" {
					var b strings.Builder
					b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
					for i := 0; i < segCount; i++ {
						fmt.Fprintf(&b, "#EXTINF:1.000,\n%d.ts\n", i)
					}
					b.WriteString("#EXT-X-ENDLIST\n")
					_, _ = w.Write([]byte(b.String()))
					return
				}
				var idx int
				if _, err := fmt.Sscanf(r.URL.Path, "/%d.ts", &idx); err == nil && idx >= 0 && idx < segCount {
					if idx == 3 && mgr != nil && ownerTaskID != "" {
						// Mid-download check against real SQLite download_tasks & ListTasksSummary!
						summaries, lErr := mgr.ListTasksSummary()
						if lErr != nil {
							midErr.Store(fmt.Errorf("ListTasksSummary: %w", lErr))
						} else {
							var found *Task
							for i := range summaries {
								if summaries[i].TaskID == ownerTaskID {
									found = &summaries[i]
									break
								}
							}
							if found == nil {
								midErr.Store(fmt.Errorf("task %s missing from ListTasksSummary", ownerTaskID))
							} else if found.BytesDownloaded <= 67305 || found.TotalBytes < found.BytesDownloaded {
								midErr.Store(fmt.Errorf("DB progress frozen mid-HLS: bytes=%d total=%d progress=%.4f",
									found.BytesDownloaded, found.TotalBytes, found.Progress))
							} else if found.Progress <= 0 || found.Progress >= 0.99 {
								midErr.Store(fmt.Errorf("unexpected mid-HLS progress=%.4f (want 0 < p < 0.99)", found.Progress))
							} else if !strings.Contains(found.PhaseHint, "片") {
								midErr.Store(fmt.Errorf("expected segment PhaseHint mid-HLS, got %q", found.PhaseHint))
							} else if detail, ok, dErr := mgr.TaskDetail(ownerTaskID); dErr != nil || !ok {
								midErr.Store(fmt.Errorf("TaskDetail mid-HLS: ok=%v err=%v", ok, dErr))
							} else {
								var videoRow *TaskFileProgress
								for i := range detail.Files {
									f := detail.Files[i]
									if tc.swapStage && (isStageSubpath(f.Path) || isTempStagingPath(f.Path)) {
										midErr.Store(fmt.Errorf("swap-stage temp path leaked onto owner TaskDetail: %+v", f))
										break
									}
									if f.Path == "video.mp4" {
										cp := f
										videoRow = &cp
									}
								}
								if videoRow == nil || videoRow.Status != "downloading" || videoRow.DownloadedBytes <= 0 || videoRow.TotalBytes <= 0 {
									midErr.Store(fmt.Errorf("unexpected video.mp4 detail row mid-HLS: %+v", videoRow))
								} else {
									midObserved.Store(true)
								}
							}
						}
					}
					w.Header().Set("Content-Length", fmt.Sprintf("%d", len(segs[idx])))
					_, _ = w.Write(segs[idx])
					return
				}
				w.WriteHeader(http.StatusNotFound)
			})

			mux := http.NewServeMux()
			mux.Handle("/", handler)
			var srv *httptest.Server
			mgr, _, srv = setupDownloadEnv(t, mux, 1)
			mgr.SetBackoffScale(time.Millisecond)
			mgr.onTaskUpdate = func(tk Task) {
				mu.Lock()
				updates = append(updates, tk)
				mu.Unlock()
			}

			itemDir := t.TempDir()
			owner, err := mgr.enqueueSingleTask(Task{
				Site:     "weibo",
				Kind:     "dynamic",
				TargetID: "hls-live-" + tc.name,
				ItemKey:  "weibo:dynamic:hls-live-" + tc.name,
				ItemDir:  itemDir,
			})
			if err != nil {
				t.Fatalf("enqueueSingleTask: %v", err)
			}
			if _, err := mgr.db.Exec(`UPDATE download_tasks SET status = 'running' WHERE task_id = ?`, owner.TaskID); err != nil {
				t.Fatalf("mark running: %v", err)
			}
			owner.Status = "running"
			ownerTaskID = owner.TaskID

			var runTask *Task
			finalPath := filepath.Join(itemDir, "video.mp4")
			if tc.swapStage {
				stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"hlsprog")
				if err := os.MkdirAll(stageDir, 0o700); err != nil {
					t.Fatal(err)
				}
				sub := cloneStageSubtask(&owner, stageDir)
				// Pre-existing cover.jpg already completed (partial live-replay recovery scenario).
				mgr.setFileProgress(&sub, "cover", "cover.jpg", "completed", 67305, 67305, 0)
				runTask = &sub
				finalPath = filepath.Join(stageDir, stagedRelPath("video.mp4"))
			} else {
				mgr.setFileProgress(&owner, "cover", "cover.jpg", "completed", 67305, 67305, 0)
				runTask = &owner
			}

			summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
				Transport:        site.WeiboMediaTransport("", true),
				PlaylistURLs:     []string{srv.URL + "/replay.m3u8"},
				FinalPath:        finalPath,
				ProgressPath:     "video.mp4",
				Task:             runTask,
				ProgressInterval: time.Millisecond,
			})
			if err != nil {
				t.Fatalf("DownloadHLSVOD: %v", err)
			}
			if v := midErr.Load(); v != nil {
				t.Fatalf("mid-download assertion failed: %v", v)
			}
			if !midObserved.Load() {
				t.Fatal("mid-download SQLite progress check never succeeded")
			}
			if !summary.MoovBeforeMdat || summary.FileBytes <= 0 {
				t.Fatalf("unexpected summary: %+v", summary)
			}
			// Final task progress in SQLite must match completed video bytes with cleared PhaseHint/SpeedBps.
			row, ok, err := mgr.GetTask(ownerTaskID)
			if err != nil || !ok {
				t.Fatalf("GetTask after completion: ok=%v err=%v", ok, err)
			}
			if row.BytesDownloaded < summary.FileBytes {
				t.Fatalf("final BytesDownloaded=%d < video FileBytes=%d", row.BytesDownloaded, summary.FileBytes)
			}
			if row.PhaseHint != "" || row.SpeedBps != 0 {
				t.Fatalf("completed HLS left stale runtime telemetry: phase=%q speed=%d", row.PhaseHint, row.SpeedBps)
			}
			mu.Lock()
			gotUpdates := len(updates)
			mu.Unlock()
			if gotUpdates == 0 {
				t.Fatal("expected onTaskUpdate to fire during HLS download")
			}
		})
	}
}

func TestDownloadHLSVOD_MidSegmentProgressAndTimeoutsRecoverCleanly(t *testing.T) {
	t.Parallel()
	seg0 := buildSynthHLSTSH264Segment(t, 90000, 30, 44100)
	seg1 := buildSynthHLSTSH264Segment(t, 180000, 30, 44100)
	seg2 := buildSynthHLSTSH264Segment(t, 270000, 30, 44100)

	var (
		seg0Chunk1Sent = make(chan struct{})
		seg0AllowRest  = make(chan struct{})
		closeRestOnce  sync.Once
		seg1Hits       atomic.Int32
		seg2Hits       atomic.Int32
	)
	releaseSeg0 := func() {
		closeRestOnce.Do(func() { close(seg0AllowRest) })
	}

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n" +
				"#EXTINF:1.0,\n0.ts\n#EXTINF:1.0,\n1.ts\n#EXTINF:1.0,\n2.ts\n#EXT-X-ENDLIST\n"))
		case "/0.ts":
			// Stream chunk 1, flush, then wait for test to verify live mid-segment DB progress.
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(seg0)))
			half := len(seg0) / 2
			_, _ = w.Write(seg0[:half])
			if fl, ok := w.(http.Flusher); ok {
				fl.Flush()
			}
			select {
			case <-seg0Chunk1Sent:
			default:
				close(seg0Chunk1Sent)
			}
			select {
			case <-seg0AllowRest:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write(seg0[half:])
		case "/1.ts":
			// Attempt 1: slow-drip 1 byte every 20ms to trip SegmentTimeout even though idle timeout does not fire.
			if seg1Hits.Add(1) == 1 {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(seg1)))
				w.WriteHeader(http.StatusOK)
				ticker := time.NewTicker(20 * time.Millisecond)
				defer ticker.Stop()
				for i := 0; i < len(seg1); i++ {
					select {
					case <-r.Context().Done():
						return
					case <-ticker.C:
						_, _ = w.Write(seg1[i : i+1])
						if fl, ok := w.(http.Flusher); ok {
							fl.Flush()
						}
					}
				}
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(seg1)))
			_, _ = w.Write(seg1)
		case "/2.ts":
			// Attempt 1: send headers and hang silently to trip ReadIdleTimeout.
			if seg2Hits.Add(1) == 1 {
				w.Header().Set("Content-Length", fmt.Sprintf("%d", len(seg2)))
				w.WriteHeader(http.StatusOK)
				if fl, ok := w.(http.Flusher); ok {
					fl.Flush()
				}
				<-r.Context().Done()
				return
			}
			w.Header().Set("Content-Length", fmt.Sprintf("%d", len(seg2)))
			_, _ = w.Write(seg2)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, srv := newTestHLSManager(t, handler)
	// Per LESSONS.md: release gated handlers BEFORE srv.Close().
	t.Cleanup(releaseSeg0)

	itemDir := t.TempDir()
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "weibo",
		Kind:     "dynamic",
		TargetID: "hls-timeout-recovery",
		ItemKey:  "weibo:dynamic:hls-timeout-recovery",
		ItemDir:  itemDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.db.Exec(`UPDATE download_tasks SET status = 'running' WHERE task_id = ?`, task.TaskID); err != nil {
		t.Fatal(err)
	}
	task.Status = "running"

	doneCh := make(chan error, 1)
	var summary MuxTrackSummary
	go func() {
		var dlErr error
		summary, dlErr = mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
			Transport:        site.WeiboMediaTransport("", true),
			PlaylistURLs:     []string{srv.URL + "/p.m3u8"},
			FinalPath:        filepath.Join(itemDir, "video.mp4"),
			Task:             &task,
			ProgressInterval: 5 * time.Millisecond,
			ReadIdleTimeout:  80 * time.Millisecond,
			SegmentTimeout:   120 * time.Millisecond,
		})
		doneCh <- dlErr
	}()

	select {
	case <-seg0Chunk1Sent:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for segment 0 chunk 1")
	}

	// Poll briefly for mid-segment progress persisted to SQLite while segment 0 is still blocked!
	deadline := time.Now().Add(2 * time.Second)
	sawMidSeg := false
	for time.Now().Before(deadline) {
		row, ok, gErr := mgr.GetTask(task.TaskID)
		if gErr == nil && ok && row.BytesDownloaded > 0 && row.TotalBytes >= int64(len(seg0))*3 {
			sawMidSeg = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	releaseSeg0()

	select {
	case err := <-doneCh:
		if err != nil {
			t.Fatalf("DownloadHLSVOD failed after timeout retries: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DownloadHLSVOD hung instead of recovering from segment/idle timeouts")
	}
	if !sawMidSeg {
		t.Fatal("expected mid-segment chunked progress with ContentLength*N estimate persisted before segment 0 finished")
	}
	if seg1Hits.Load() < 2 {
		t.Fatalf("expected slow-drip segment 1 to time out and retry, hits=%d", seg1Hits.Load())
	}
	if seg2Hits.Load() < 2 {
		t.Fatalf("expected silent-stall segment 2 to trip idle timeout and retry, hits=%d", seg2Hits.Load())
	}
	if !summary.MoovBeforeMdat || math.Abs(summary.DurationSec-3.0) > 0.25 {
		t.Fatalf("unexpected recovered summary: %+v", summary)
	}
}

func TestDownloadHLSVOD_ThrottledCheckpointFlushesOnMidBoundaryCancelAndAudioProgress(t *testing.T) {
	t.Parallel()
	// Part 1: 8-segment TS stream canceled right before segment 6 (between periodic
	// 4-segment checkpoint boundaries) must flush segment 6 checkpoint on exit so
	// resume skips segments 0..5 with zero re-downloads.
	const segCount = 8
	segs := make([][]byte, segCount)
	for i := range segs {
		segs[i] = buildSynthHLSTSH264Segment(t, int64(i)*90000, 30, 44100)
	}
	var hits [segCount]atomic.Int32
	var cancelOnce atomic.Bool
	ctx1, cancel1 := context.WithCancel(context.Background())

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/p8.m3u8" {
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n")
			for i := 0; i < segCount; i++ {
				fmt.Fprintf(&b, "#EXTINF:1.0,\n%d.ts\n", i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
			return
		}
		var idx int
		if _, err := fmt.Sscanf(r.URL.Path, "/%d.ts", &idx); err == nil && idx >= 0 && idx < segCount {
			if idx == 6 && cancelOnce.CompareAndSwap(false, true) {
				cancel1()
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			hits[idx].Add(1)
			_, _ = w.Write(segs[idx])
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})

	mgr, srv := newTestHLSManager(t, handler)
	dir := t.TempDir()
	finalPath := filepath.Join(dir, "video.mp4")

	_, err := mgr.DownloadHLSVOD(ctx1, HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/p8.m3u8"},
		FinalPath:    finalPath,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run 1 err = %v, want context.Canceled", err)
	}

	summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/p8.m3u8"},
		FinalPath:    finalPath,
	})
	if err != nil {
		t.Fatalf("run 2 resume failed: %v", err)
	}
	for i := 0; i < 6; i++ {
		if hits[i].Load() != 1 {
			t.Fatalf("segment %d fetched %d times after mid-boundary cancel resume, want 1", i, hits[i].Load())
		}
	}
	if !summary.MoovBeforeMdat || math.Abs(summary.DurationSec-8.0) > 0.35 {
		t.Fatalf("unexpected resumed 8-seg summary: %+v", summary)
	}

	// Part 2: Separate audio rendition advances BytesDownloaded and sets audio PhaseHint.
	vInit, vSegs := buildSynthHLSFMP4TrackParts(t, true, 2)
	aInit, aSegs := buildSynthHLSFMP4TrackParts(t, false, 2)
	var sawAudioPhase atomic.Bool
	var videoBytesBeforeAudio atomic.Int64
	var audioBytesObserved atomic.Int64
	var mgr2 *Manager
	var taskID2 string

	h2 := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/master.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n" +
				"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"Main\",DEFAULT=YES,URI=\"audio.m3u8\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=640x360,CODECS=\"avc1.64001e,mp4a.40.2\",AUDIO=\"aud\"\n" +
				"video.m3u8\n"))
		case "/video.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n" +
				"#EXT-X-MAP:URI=\"vinit.mp4\"\n#EXTINF:1.0,\nv0.m4s\n#EXTINF:1.0,\nv1.m4s\n#EXT-X-ENDLIST\n"))
		case "/audio.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n" +
				"#EXT-X-MAP:URI=\"ainit.mp4\"\n#EXTINF:1.0,\na0.m4s\n#EXTINF:1.0,\na1.m4s\n#EXT-X-ENDLIST\n"))
		case "/vinit.mp4":
			_, _ = w.Write(vInit)
		case "/v0.m4s":
			_, _ = w.Write(vSegs[0])
		case "/v1.m4s":
			_, _ = w.Write(vSegs[1])
		case "/ainit.mp4":
			if mgr2 != nil && taskID2 != "" {
				if row, ok, _ := mgr2.GetTask(taskID2); ok {
					videoBytesBeforeAudio.Store(row.BytesDownloaded)
				}
			}
			_, _ = w.Write(aInit)
		case "/a0.m4s":
			_, _ = w.Write(aSegs[0])
		case "/a1.m4s":
			if mgr2 != nil && taskID2 != "" {
				if row, ok, _ := mgr2.GetTask(taskID2); ok {
					audioBytesObserved.Store(row.BytesDownloaded)
					if strings.Contains(row.PhaseHint, "音频") {
						sawAudioPhase.Store(true)
					}
				}
			}
			_, _ = w.Write(aSegs[1])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	var srv2 *httptest.Server
	mgr2, srv2 = newTestHLSManager(t, h2)
	dir2 := t.TempDir()
	t2, err := mgr2.enqueueSingleTask(Task{
		Site:     "x",
		Kind:     "dynamic",
		TargetID: "hls-sep-audio-prog",
		ItemKey:  "x:dynamic:hls-sep-audio-prog",
		ItemDir:  dir2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr2.db.Exec(`UPDATE download_tasks SET status = 'running' WHERE task_id = ?`, t2.TaskID); err != nil {
		t.Fatal(err)
	}
	t2.Status = "running"
	taskID2 = t2.TaskID

	if _, err := mgr2.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:        site.XMediaTransport("", true),
		PlaylistURLs:     []string{srv2.URL + "/master.m3u8"},
		FinalPath:        filepath.Join(dir2, "video.mp4"),
		Task:             &t2,
		ProgressInterval: time.Millisecond,
	}); err != nil {
		t.Fatalf("DownloadHLSVOD(separate audio): %v", err)
	}
	if !sawAudioPhase.Load() {
		t.Fatal("expected separate audio PhaseHint persisted during audio rendition download")
	}
	if audioBytesObserved.Load() <= videoBytesBeforeAudio.Load() {
		t.Fatalf("expected BytesDownloaded to advance during separate audio rendition: before=%d during=%d",
			videoBytesBeforeAudio.Load(), audioBytesObserved.Load())
	}
}

type midFeedCancelContext struct {
	context.Context
	partPath     string
	armed        *atomic.Bool
	baselineSize *atomic.Int64
	canceled     atomic.Bool
}

func (c *midFeedCancelContext) Err() error {
	if c.canceled.Load() {
		return context.Canceled
	}
	if c.armed.Load() {
		base := c.baselineSize.Load()
		if base > 0 {
			if fi, err := os.Stat(c.partPath); err == nil && fi.Size() > base {
				c.canceled.Store(true)
				return context.Canceled
			}
		}
	}
	return c.Context.Err()
}

func TestDownloadHLSVOD_MidFeedSegmentCancelPreservesCleanThrottledCheckpoint(t *testing.T) {
	t.Parallel()
	// Regression for P1 review finding:
	// - Segment 0 (1s) writes initial checkpoint (CompletedSegments=1).
	// - Segment 1 (1s) commits inside the throttled checkpoint window (pendingCP=2, not yet on disk).
	// - Segment 2 (4s / 120 frames) flushes GOP 1 into .hls.part mid-FeedSegment, mutating tsRemuxer.State();
	//   context cancels right after GOP 1 hits disk (mid-FeedSegment).
	// - defer MUST persist the clean segment-1 pendingCP snapshot (CommittedBytes == seg1Size < dirtyPartSize),
	//   NEVER re-reading dirty tsRemuxer.State(), so run 2 truncates the dirty tail and produces an exact 7.0s MP4.
	seg0 := buildSynthHLSTSH264Segment(t, 90000, 30, 44100)         // 1s
	seg1 := buildSynthHLSTSH264Segment(t, 180000, 30, 44100)        // 1s
	seg2 := buildSynthHLSTSH264Segment(t, 270000, 120, 44100)       // 4s (multi-GOP, flushes mid-FeedSegment)
	seg3 := buildSynthHLSTSH264Segment(t, 270000+360000, 30, 44100) // 1s
	segs := [][]byte{seg0, seg1, seg2, seg3}

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "video.mp4")
	temps := hlsVODTempPaths(finalPath)

	var (
		hits         [4]atomic.Int32
		armed        atomic.Bool
		baselineSize atomic.Int64
	)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:5\n#EXT-X-MEDIA-SEQUENCE:0\n" +
				"#EXTINF:1.0,\n0.ts\n#EXTINF:1.0,\n1.ts\n#EXTINF:4.0,\n2.ts\n#EXTINF:1.0,\n3.ts\n#EXT-X-ENDLIST\n"))
		case "/0.ts", "/1.ts", "/2.ts", "/3.ts":
			var idx int
			_, _ = fmt.Sscanf(r.URL.Path, "/%d.ts", &idx)
			n := hits[idx].Add(1)
			if idx == 2 && n == 1 {
				// Segment 1 has committed into temps.videoPart (throttled in pendingCP).
				// Record exact clean segment-1 .hls.part size and arm mid-FeedSegment cancel.
				if fi, err := os.Stat(temps.videoPart); err == nil {
					baselineSize.Store(fi.Size())
					armed.Store(true)
				}
			}
			_, _ = w.Write(segs[idx])
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, srv := newTestHLSManager(t, handler)

	cancelCtx := &midFeedCancelContext{
		Context:      context.Background(),
		partPath:     temps.videoPart,
		armed:        &armed,
		baselineSize: &baselineSize,
	}
	_, err := mgr.DownloadHLSVOD(cancelCtx, HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/p.m3u8"},
		FinalPath:    finalPath,
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("run 1 err = %v, want context.Canceled mid-FeedSegment", err)
	}
	if !cancelCtx.canceled.Load() {
		t.Fatal("expected cancelCtx to trip strictly mid-FeedSegment after .hls.part grew past segment 1")
	}

	dirtyInfo, err := os.Stat(temps.videoPart)
	if err != nil {
		t.Fatalf("stat .hls.part after mid-FeedSegment cancel: %v", err)
	}
	rawState, err := os.ReadFile(temps.videoState)
	if err != nil {
		t.Fatalf("read .hls.state after mid-FeedSegment cancel: %v", err)
	}
	var cp hlsVODCheckpoint
	if err := json.Unmarshal(rawState, &cp); err != nil {
		t.Fatalf("unmarshal .hls.state: %v", err)
	}
	if cp.CompletedSegments != 2 {
		t.Fatalf("checkpoint CompletedSegments = %d, want 2 (clean segment-1 pendingCP)", cp.CompletedSegments)
	}
	if cp.CommittedBytes != baselineSize.Load() {
		t.Fatalf("checkpoint CommittedBytes = %d != clean segment-1 size %d (dirty TSState leaked!)",
			cp.CommittedBytes, baselineSize.Load())
	}
	if dirtyInfo.Size() <= cp.CommittedBytes {
		t.Fatalf("expected dirty partial GOP bytes on disk (%d) > clean checkpoint CommittedBytes (%d)",
			dirtyInfo.Size(), cp.CommittedBytes)
	}

	// Run 2 resumes cleanly: truncates dirty partial segment-2 bytes, skips 0 & 1, replays 2 & 3 -> exact 7.0s MP4.
	summary, err := mgr.DownloadHLSVOD(context.Background(), HLSVODOptions{
		Transport:    site.WeiboMediaTransport("", true),
		PlaylistURLs: []string{srv.URL + "/p.m3u8"},
		FinalPath:    finalPath,
	})
	if err != nil {
		t.Fatalf("run 2 clean resume after mid-FeedSegment cancel failed: %v", err)
	}
	if hits[0].Load() != 1 || hits[1].Load() != 1 || hits[2].Load() != 2 || hits[3].Load() != 1 {
		t.Fatalf("unexpected segment hit counts after resume: %d,%d,%d,%d (want 1,1,2,1)",
			hits[0].Load(), hits[1].Load(), hits[2].Load(), hits[3].Load())
	}
	if !summary.MoovBeforeMdat || math.Abs(summary.DurationSec-7.0) > 0.3 {
		t.Fatalf("unexpected resumed summary after mid-FeedSegment cancel: %+v (want ~7.0s)", summary)
	}
}
