package live

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

type twoTrackTestFixtures struct {
	initBytes      []byte
	audioOnlyFrag  []byte
	videoAudioFrag []byte
	audioTrackID   uint32
	videoTrackID   uint32
}

// buildTwoTrackHLSFixtures constructs a valid two-track fMP4 init segment and
// synthetic fragments for either audio-first (track 1=soun, track 2=vide) or
// video-first (track 1=vide, track 2=soun) layouts.
func buildTwoTrackHLSFixtures(t *testing.T, audioFirst bool) twoTrackTestFixtures {
	t.Helper()
	init := mp4.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = 1000
	sps := mustHex(t, testAVCSPSHex)
	pps := mustHex(t, testAVCPPSHex)

	var vTrackID, aTrackID uint32
	addVideo := func() {
		v := init.AddEmptyTrack(30000, "video", "und")
		if err := v.SetAVCDescriptor("avc1", [][]byte{sps}, [][]byte{pps}, true); err != nil {
			t.Fatal(err)
		}
		v.Tkhd.Width, v.Tkhd.Height = mp4.Fixed32(640<<16), mp4.Fixed32(360<<16)
		vTrackID = v.Tkhd.TrackID
	}
	addAudio := func() {
		a := init.AddEmptyTrack(48000, "audio", "und")
		if err := a.SetAACDescriptor(aac.AAClc, 48000); err != nil {
			t.Fatal(err)
		}
		aTrackID = a.Tkhd.TrackID
	}
	if audioFirst {
		addAudio()
		addVideo()
	} else {
		addVideo()
		addAudio()
	}

	var initBuf bytes.Buffer
	if err := init.Encode(&initBuf); err != nil {
		t.Fatal(err)
	}

	aacFrame := []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c}
	audioOnly, err := mp4.CreateFragment(1, aTrackID)
	if err != nil {
		t.Fatal(err)
	}
	audioOnly.AddFullSample(mp4.FullSample{
		Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: 1024, Size: uint32(len(aacFrame))},
		DecodeTime: 0,
		Data:       aacFrame,
	})
	var audioBuf bytes.Buffer
	if err := audioOnly.Encode(&audioBuf); err != nil {
		t.Fatal(err)
	}

	videoSample := append([]byte{0, 0, 0, byte(len(sps))}, sps...)
	vf, err := mp4.CreateFragment(2, vTrackID)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 30; i++ {
		vf.AddFullSample(mp4.FullSample{
			Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: 1000, Size: uint32(len(videoSample))},
			DecodeTime: uint64(i) * 1000,
			Data:       videoSample,
		})
	}
	af, err := mp4.CreateFragment(3, aTrackID)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 46; i++ {
		af.AddFullSample(mp4.FullSample{
			Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: 1024, Size: uint32(len(aacFrame))},
			DecodeTime: 1024 + uint64(i)*1024,
			Data:       aacFrame,
		})
	}
	var vaBuf bytes.Buffer
	if err := vf.Encode(&vaBuf); err != nil {
		t.Fatal(err)
	}
	if err := af.Encode(&vaBuf); err != nil {
		t.Fatal(err)
	}

	return twoTrackTestFixtures{
		initBytes:      initBuf.Bytes(),
		audioOnlyFrag:  audioBuf.Bytes(),
		videoAudioFrag: vaBuf.Bytes(),
		audioTrackID:   aTrackID,
		videoTrackID:   vTrackID,
	}
}

func waitUntilFileAbsent(t *testing.T, path string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, err := os.Stat(path)
	t.Fatalf("expected %s to be removed within %s, stat err=%v", path, timeout, err)
}

func TestHLSPreVideoAudioOnlyFragmentBufferedAndFinalized(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		audioFirst bool
	}{
		{name: "audio_track1_video_track2", audioFirst: true},
		{name: "video_track1_audio_track2", audioFirst: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fx := buildTwoTrackHLSFixtures(t, tc.audioFirst)
			var bufferedLogged atomic.Bool
			var polls atomic.Int32
			mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/hls/index.m3u8":
					if polls.Add(1) == 1 {
						_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:0.021,\n/hls/audio_only.m4s\n"))
						return
					}
					_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:0.021,\n/hls/audio_only.m4s\n#EXTINF:1.0,\n/hls/av.m4s\n#EXT-X-ENDLIST\n"))
				case "/hls/init.mp4":
					_, _ = w.Write(fx.initBytes)
				case "/hls/audio_only.m4s":
					_, _ = w.Write(fx.audioOnlyFrag)
				case "/hls/av.m4s":
					_, _ = w.Write(fx.videoAudioFrag)
				default:
					http.NotFound(w, r)
				}
			}))
			mgr.SetLogFunc(func(level, msg string) {
				if level == "INFO" && strings.Contains(msg, "live hls pre_video_buffered:") {
					bufferedLogged.Store(true)
				}
			})

			sess := regressionLiveSession(t, lib)
			sess.lastSequence, sess.hasSequence, sess.lastSequenceAt = 9, true, time.Now()
			partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
			n, err := mgr.recordHLSSegment(context.Background(), sess, []string{base + "/hls/index.m3u8"}, partPath, true)
			wantBytes := int64(len(fx.initBytes) + len(fx.audioOnlyFrag) + len(fx.videoAudioFrag))
			if err != nil || n != wantBytes {
				t.Fatalf("recordHLSSegment = (%d, %v), want (%d, nil)", n, err, wantBytes)
			}
			if !bufferedLogged.Load() {
				t.Fatal("expected live hls pre_video_buffered log for leading audio-only fragment")
			}
			for _, inc := range sess.incidents {
				if inc.Kind == library.LiveIncidentLostSegments {
					t.Fatalf("unexpected lost_segments incident across buffered audio-only fragment: %+v", inc)
				}
			}

			finalPath := filepath.Join(sess.itemDir, "part-001.mp4")
			summary, err := finalizeLivePart(context.Background(), partPath, finalPath)
			if err != nil {
				t.Fatalf("finalizeLivePart failed on buffered audio-only + video fragment: %v", err)
			}
			if !summary.MoovBeforeMdat || summary.TrackCount != 2 || summary.DurationSec < 0.9 || summary.DurationSec > 1.2 {
				t.Fatalf("unexpected finalized summary: %+v", summary)
			}
		})
	}
}

func TestHLSAudioOnlyMicroFragmentDisconnectNeverCreatesConvertFailedPart(t *testing.T) {
	t.Parallel()
	const (
		roomID    int64 = 72010
		uid       int64 = 7210
		liveSince int64 = 1796110000
	)
	fx := buildTwoTrackHLSFixtures(t, true)
	var stillLive atomic.Bool
	stillLive.Store(true)
	var playCalls atomic.Int32
	var aHits atomic.Int32
	var srvURL string

	mux := http.NewServeMux()
	registerStandardBilibiliLiveHandlers(mux, roomID, uid, liveSince, &stillLive)
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		path := "/hls/a.m3u8"
		if playCalls.Add(1) >= 2 {
			path = "/hls/b.m3u8"
		}
		_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomID, uid, srvURL, path))
	})
	mux.HandleFunc("/hls/a.m3u8", func(w http.ResponseWriter, r *http.Request) {
		if aHits.Add(1) == 1 {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/av.m4s\n"))
			return
		}
		// Discontinuity rolls over to part-002; first fragment is audio-only micro-fragment
		// followed by immediate ENDLIST before any video frame arrives.
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:11\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXT-X-DISCONTINUITY\n#EXTINF:0.021,\n/hls/audio_only.m4s\n#EXT-X-ENDLIST\n"))
	})
	mux.HandleFunc("/hls/b.m3u8", func(w http.ResponseWriter, r *http.Request) {
		stillLive.Store(false)
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:12\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/av.m4s\n#EXT-X-ENDLIST\n"))
	})
	mux.HandleFunc("/hls/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fx.initBytes) })
	mux.HandleFunc("/hls/audio_only.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fx.audioOnlyFrag) })
	mux.HandleFunc("/hls/av.m4s", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(fx.videoAudioFrag) })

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
	if meta.Status != "complete" || len(meta.PendingParts) != 0 || len(meta.Missing) != 0 {
		t.Fatalf("expected complete item with no pending/missing parts, got status=%q pending=%v missing=%+v", meta.Status, meta.PendingParts, meta.Missing)
	}
	// Audio-only micro-fragment must not commit or burn part number 2.
	if len(meta.Live.Segments) != 2 || meta.Live.Segments[0].File != "part-001.mp4" || meta.Live.Segments[1].File != "part-002.mp4" {
		t.Fatalf("segments = %+v, want [part-001.mp4 part-002.mp4]", meta.Live.Segments)
	}
	for _, inc := range meta.Live.Incidents {
		if inc.Kind == library.LiveIncidentConvertFailed {
			t.Fatalf("unexpected convert_failed incident: %+v", inc)
		}
	}
	waitUntilFileAbsent(t, filepath.Join(meta.ItemDir, "part-002.mp4.part"), 3*time.Second)
}

func TestHLSConsecutiveAudioOnlyExceedsBufferLimitFallsBackOrErrors(t *testing.T) {
	t.Parallel()
	fx := buildTwoTrackHLSFixtures(t, true)

	t.Run("falls back to backup candidate", func(t *testing.T) {
		t.Parallel()
		var fallbackLogged atomic.Bool
		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bad/index.m3u8":
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:0.5,\n/hls/audio_only.m4s\n#EXTINF:0.5,\n/hls/audio_only.m4s\n#EXTINF:0.5,\n/hls/audio_only.m4s\n#EXTINF:0.5,\n/hls/audio_only.m4s\n"))
			case "/good/index.m3u8":
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/av.m4s\n#EXT-X-ENDLIST\n"))
			case "/hls/init.mp4":
				_, _ = w.Write(fx.initBytes)
			case "/hls/audio_only.m4s":
				_, _ = w.Write(fx.audioOnlyFrag)
			case "/hls/av.m4s":
				_, _ = w.Write(fx.videoAudioFrag)
			default:
				http.NotFound(w, r)
			}
		}))
		mgr.SetLogFunc(func(_, msg string) {
			if strings.Contains(msg, "live hls host_fallback:") && strings.Contains(msg, "reason=no_video_samples") {
				fallbackLogged.Store(true)
			}
		})
		sess := regressionLiveSession(t, lib)
		partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
		n, err := mgr.recordHLSSegment(context.Background(), sess, []string{base + "/bad/index.m3u8", base + "/good/index.m3u8"}, partPath, true)
		if err != nil || n != int64(len(fx.initBytes)+len(fx.videoAudioFrag)) {
			t.Fatalf("recordHLSSegment = (%d, %v), want (%d, nil)", n, err, len(fx.initBytes)+len(fx.videoAudioFrag))
		}
		if !fallbackLogged.Load() {
			t.Fatal("expected live hls host_fallback with reason=no_video_samples")
		}
	})

	t.Run("single candidate returns transient schema error without writing", func(t *testing.T) {
		t.Parallel()
		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bad/index.m3u8":
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:0.5,\n/hls/audio_only.m4s\n#EXTINF:0.5,\n/hls/audio_only.m4s\n#EXTINF:0.5,\n/hls/audio_only.m4s\n#EXTINF:0.5,\n/hls/audio_only.m4s\n"))
			case "/hls/init.mp4":
				_, _ = w.Write(fx.initBytes)
			case "/hls/audio_only.m4s":
				_, _ = w.Write(fx.audioOnlyFrag)
			default:
				http.NotFound(w, r)
			}
		}))
		sess := regressionLiveSession(t, lib)
		partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
		n, err := mgr.recordHLSSegment(context.Background(), sess, []string{base + "/bad/index.m3u8"}, partPath, true)
		if n != 0 || !isTransientHLSSchemaError(err) || !site.IsKind(err, site.ErrKindSchemaChanged) {
			t.Fatalf("got n=%d err=%v, want n=0 and transientHLSSchemaError(schema_changed)", n, err)
		}
	})
}

func TestFinishPartWithGateDiscardsAudioOnlyZeroVideoPartAndKeepsCorrupt(t *testing.T) {
	t.Parallel()
	fx := buildTwoTrackHLSFixtures(t, true)
	audioOnlyPart := append(append([]byte(nil), fx.initBytes...), fx.audioOnlyFrag...)

	t.Run("discards staged audio-only zero-video part cleanly", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
		mgr.SetStagingRoot(stagingRoot)
		var discardedLogged atomic.Bool
		var convertFailedLogged atomic.Bool
		mgr.SetLogFunc(func(level, msg string) {
			if level == "INFO" && strings.Contains(msg, "live convert discarded_empty:") && strings.Contains(msg, "part=part-002.mp4.part") {
				discardedLogged.Store(true)
			}
			if strings.Contains(msg, "live convert failed:") {
				convertFailedLogged.Store(true)
			}
		})

		sess := regressionLiveSession(t, lib)
		sess.itemMeta.PendingParts = []string{"part-002.mp4.part"}
		sess.itemMeta.Live.PendingFile = "part-002.mp4.part"
		sess.itemMeta.Live.PendingBytes = int64(len(audioOnlyPart))
		if _, err := lib.SaveLiveItem(sess.itemDir, sess.itemMeta); err != nil {
			t.Fatal(err)
		}

		stagedPath := mgr.stagingPartPath(sess.itemMeta.ItemKey, "part-002.mp4.part")
		if err := os.MkdirAll(filepath.Dir(stagedPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(stagedPath, audioOnlyPart, 0o600); err != nil {
			t.Fatal(err)
		}
		mgr.registerStagedPart(stagedPath, sess.itemDir, "vol:dest")
		mgr.mu.Lock()
		mgr.markDirPartOwnedLocked(sess.itemDir, "part-002.mp4.part")
		mgr.mu.Unlock()

		err := mgr.finishPartWithGate(sess, partJob{
			path:    stagedPath,
			partRel: "part-002.mp4",
			pending: "part-002.mp4.part",
			staged:  true,
		}, false)
		if err != nil {
			t.Fatalf("finishPartWithGate returned err=%v, want nil", err)
		}

		meta, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if len(meta.PendingParts) != 0 || len(meta.Missing) != 0 || meta.Live.PendingFile != "" || meta.Live.PendingBytes != 0 {
			t.Fatalf("expected PendingParts/Missing/PendingFile cleared, got pending=%v missing=%+v live=%+v", meta.PendingParts, meta.Missing, meta.Live)
		}
		for _, inc := range meta.Live.Incidents {
			if inc.Kind == library.LiveIncidentConvertFailed {
				t.Fatalf("unexpected convert_failed incident: %+v", inc)
			}
		}
		waitUntilFileAbsent(t, stagedPath, 3*time.Second)
		waitUntilFileAbsent(t, filepath.Dir(stagedPath), 3*time.Second)
		if !discardedLogged.Load() || convertFailedLogged.Load() {
			t.Fatalf("logs: discarded=%v failed=%v, want true/false", discardedLogged.Load(), convertFailedLogged.Load())
		}
	})

	t.Run("preserves truncated fMP4 part with convert_failed", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		sess := regressionLiveSession(t, lib)
		sess.itemMeta.PendingParts = []string{"part-002.mp4.part"}
		if _, err := lib.SaveLiveItem(sess.itemDir, sess.itemMeta); err != nil {
			t.Fatal(err)
		}
		// Valid ftyp+moov followed by truncated moof/mdat bytes.
		truncated := append(append([]byte(nil), fx.initBytes...), fx.videoAudioFrag[:len(fx.videoAudioFrag)/2]...)
		partPath := filepath.Join(sess.itemDir, "part-002.mp4.part")
		if err := os.WriteFile(partPath, truncated, 0o600); err != nil {
			t.Fatal(err)
		}

		err := mgr.finishPartWithGate(sess, partJob{
			path:    partPath,
			partRel: "part-002.mp4",
			pending: "part-002.mp4.part",
		}, false)
		if err != nil {
			t.Fatalf("finishPartWithGate returned err=%v, want nil (manifest persisted with convert_failed)", err)
		}
		meta, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if len(meta.PendingParts) != 1 || len(meta.Missing) != 1 {
			t.Fatalf("truncated part must stay pending with Missing, got pending=%v missing=%+v", meta.PendingParts, meta.Missing)
		}
		if len(meta.Live.Incidents) != 1 || meta.Live.Incidents[0].Kind != library.LiveIncidentConvertFailed {
			t.Fatalf("expected convert_failed incident for truncated part, got %+v", meta.Live.Incidents)
		}
		if _, statErr := os.Stat(partPath); statErr != nil {
			t.Fatalf("truncated part must remain on disk: %v", statErr)
		}
	})
}

func TestRecoveryDiscardsStuckAudioOnlyZeroVideoStagedPartAndPreservesInvalid(t *testing.T) {
	t.Parallel()
	fx := buildTwoTrackHLSFixtures(t, true)
	audioOnlyPart := append(append([]byte(nil), fx.initBytes...), fx.audioOnlyFrag...)
	validPartBytes := append(append([]byte(nil), fx.initBytes...), fx.videoAudioFrag...)

	seedValidPart1 := func(t *testing.T, dir string) download.MuxTrackSummary {
		t.Helper()
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		tmpPart := filepath.Join(dir, "part-001.mp4.part")
		finalPart := filepath.Join(dir, "part-001.mp4")
		if err := os.WriteFile(tmpPart, validPartBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		sum, err := finalizeLivePart(context.Background(), tmpPart, finalPart)
		if err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(tmpPart)
		return sum
	}

	t.Run("recovers staged audio-only part with positive checkpoint and trailing crash tail", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		stagingRoot := LiveStagingRoot(filepath.Join(t.TempDir(), "data"))
		mgr.SetStagingRoot(stagingRoot)

		var discardedCount atomic.Int32
		var recoverFailedCount atomic.Int32
		mgr.SetLogFunc(func(level, msg string) {
			if level == "INFO" && strings.Contains(msg, "live recover discarded_empty:") && strings.Contains(msg, "part=part-007.mp4.part") {
				discardedCount.Add(1)
			}
			if level == "ERROR" && strings.Contains(msg, "live recover failed:") {
				recoverFailedCount.Add(1)
			}
		})

		dir := filepath.Join(lib.CacheDir(), "bilibili", "7220", "lives", "72020-1796120000")
		sum1 := seedValidPart1(t, dir)
		itemKey := library.CanonicalItemKey("bilibili", "live", "72020:1796120000")

		stagedPath := mgr.stagingPartPath(itemKey, "part-007.mp4.part")
		if err := os.MkdirAll(filepath.Dir(stagedPath), 0o700); err != nil {
			t.Fatal(err)
		}
		// Include an unwritten crash tail past PendingBytes to confirm truncation precedes discard.
		withTail := append(append([]byte(nil), audioOnlyPart...), []byte("unflushed-tail-bytes")...)
		if err := os.WriteFile(stagedPath, withTail, 0o600); err != nil {
			t.Fatal(err)
		}

		_, err := lib.SaveLiveItem(dir, library.ItemMetadata{
			Site:         "bilibili",
			Kind:         "live",
			ID:           "live:72020:1796120000",
			Title:        "Stuck Audio-Only Staged Part",
			Status:       "partial",
			PendingParts: []string{"part-007.mp4.part"},
			Missing:      []library.MissingRecord{{Item: "part-007.mp4.part", Reason: "转换失败，临时片段已保留"}},
			Media: []library.MediaFile{{
				Role:     "live_segment",
				Path:     "part-001.mp4",
				Bytes:    sum1.FileBytes,
				SHA256:   sum1.SHA256,
				Duration: 1,
			}},
			Live: &library.LiveRecordingInfo{
				RoomID:          72020,
				LiveSince:       1796120000,
				StopReason:      "ended",
				PendingFile:     "part-007.mp4.part",
				PendingBytes:    int64(len(audioOnlyPart)),
				PendingDuration: 0.021,
				Segments: []library.LiveSegmentInfo{{
					File:        "part-001.mp4",
					Bytes:       sum1.FileBytes,
					SHA256:      sum1.SHA256,
					DurationSec: sum1.DurationSec,
				}},
				Incidents: []library.LiveIncident{
					{Kind: library.LiveIncidentConvertFailed, At: "2026-12-12T11:48:00Z", Part: "part-007.mp4.part", Count: 1, Reason: "直播录像转换失败：直播录像片段缺少媒体样本"},
					{Kind: library.LiveIncidentReconnect, At: "2026-12-12T11:47:00Z", Part: "part-001.mp4.part", Count: 1, DurationSec: 2.0},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Exercise async startup recovery via Start() and poll both manifest and file removal (-race safe).
		mgr.Start(context.Background())
		defer mgr.Stop()

		deadline := time.Now().Add(5 * time.Second)
		var meta library.ItemMetadata
		for time.Now().Before(deadline) {
			loaded, ok, lErr := lib.GetItem(itemKey)
			if lErr == nil && ok && loaded.Status == "complete" && len(loaded.PendingParts) == 0 {
				meta = loaded
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		if meta.Status != "complete" || len(meta.PendingParts) != 0 || len(meta.Missing) != 0 {
			loaded, _, _ := lib.GetItem(itemKey)
			t.Fatalf("item did not recover to complete: status=%q pending=%v missing=%+v", loaded.Status, loaded.PendingParts, loaded.Missing)
		}
		if meta.Live == nil || meta.Live.PendingFile != "" || meta.Live.PendingBytes != 0 || meta.Live.PendingDuration != 0 {
			t.Fatalf("checkpoint not cleared: %+v", meta.Live)
		}
		if len(meta.Live.Incidents) != 1 || meta.Live.Incidents[0].Kind != library.LiveIncidentReconnect {
			t.Fatalf("expected convert_failed removed and reconnect preserved, got %+v", meta.Live.Incidents)
		}
		waitUntilFileAbsent(t, stagedPath, 3*time.Second)
		waitUntilFileAbsent(t, filepath.Dir(stagedPath), 3*time.Second)

		if discardedCount.Load() != 1 || recoverFailedCount.Load() != 0 {
			t.Fatalf("log counts: discarded=%d failed=%d, want 1/0", discardedCount.Load(), recoverFailedCount.Load())
		}

		// Subsequent restart recovery must be a no-op with zero errors.
		mgr.RecoverOrphanParts()
		if discardedCount.Load() != 1 || recoverFailedCount.Load() != 0 {
			t.Fatalf("second recovery unexpectedly logged: discarded=%d failed=%d", discardedCount.Load(), recoverFailedCount.Load())
		}
	})

	t.Run("audio-only sole part transitions to failed not complete, and other missing keeps partial", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())

		// Case 1: only an audio-only .part and zero finalized segments -> failed (never complete).
		dirOnly := filepath.Join(lib.CacheDir(), "bilibili", "7221", "lives", "72021-1796121000")
		if err := os.MkdirAll(dirOnly, 0o700); err != nil {
			t.Fatal(err)
		}
		partOnly := filepath.Join(dirOnly, "part-001.mp4.part")
		if err := os.WriteFile(partOnly, audioOnlyPart, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := lib.SaveLiveItem(dirOnly, library.ItemMetadata{
			Site:         "bilibili",
			Kind:         "live",
			ID:           "live:72021:1796121000",
			Title:        "Sole Audio-Only Part",
			Status:       "partial",
			PendingParts: []string{"part-001.mp4.part"},
			Missing:      []library.MissingRecord{{Item: "part-001.mp4.part", Reason: "转换失败"}},
			Live: &library.LiveRecordingInfo{
				RoomID:       72021,
				LiveSince:    1796121000,
				StopReason:   "ended",
				PendingFile:  "part-001.mp4.part",
				PendingBytes: int64(len(audioOnlyPart)),
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		// Case 2: finalized part-001 + audio-only part-002 + unrelated recording missing -> stays partial.
		dirPartial := filepath.Join(lib.CacheDir(), "bilibili", "7222", "lives", "72022-1796122000")
		sum1 := seedValidPart1(t, dirPartial)
		partTwo := filepath.Join(dirPartial, "part-002.mp4.part")
		if err := os.WriteFile(partTwo, audioOnlyPart, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = lib.SaveLiveItem(dirPartial, library.ItemMetadata{
			Site:         "bilibili",
			Kind:         "live",
			ID:           "live:72022:1796122000",
			Title:        "Other Missing Preserved",
			Status:       "partial",
			PendingParts: []string{"part-002.mp4.part"},
			Missing: []library.MissingRecord{
				{Item: "recording", Reason: "录制提前结束 (stream_timeout)"},
				{Item: "part-002.mp4.part", Reason: "转换失败"},
			},
			Media: []library.MediaFile{{
				Role:     "live_segment",
				Path:     "part-001.mp4",
				Bytes:    sum1.FileBytes,
				SHA256:   sum1.SHA256,
				Duration: 1,
			}},
			Live: &library.LiveRecordingInfo{
				RoomID:     72022,
				LiveSince:  1796122000,
				StopReason: "stream_timeout",
				Segments: []library.LiveSegmentInfo{{
					File:        "part-001.mp4",
					Bytes:       sum1.FileBytes,
					SHA256:      sum1.SHA256,
					DurationSec: sum1.DurationSec,
				}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		mgr.RecoverOrphanParts()

		rawOnly, err := os.ReadFile(filepath.Join(dirOnly, "item.json"))
		if err != nil {
			t.Fatalf("ReadFile item.json: %v", err)
		}
		var diskOnly library.ItemMetadata
		if err := json.Unmarshal(rawOnly, &diskOnly); err != nil {
			t.Fatalf("Unmarshal item.json: %v", err)
		}
		if diskOnly.Status != "failed" || len(diskOnly.PendingParts) != 0 || len(diskOnly.Missing) != 0 {
			t.Fatalf("sole audio-only item.json = %+v, want status=failed and empty pending/missing", diskOnly)
		}
		metaOnly, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", "72021:1796121000"))
		if err != nil || !ok || metaOnly.Status == "complete" || len(metaOnly.PendingParts) != 0 || len(metaOnly.Missing) != 0 {
			t.Fatalf("sole audio-only GetItem = %+v (ok=%v err=%v), must not be complete and must have empty pending/missing", metaOnly, ok, err)
		}
		waitUntilFileAbsent(t, partOnly, 3*time.Second)

		metaPartial, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", "72022:1796122000"))
		if err != nil || !ok || metaPartial.Status != "partial" || len(metaPartial.PendingParts) != 0 || len(metaPartial.Missing) != 1 || metaPartial.Missing[0].Item != "recording" {
			t.Fatalf("other-missing item = %+v (ok=%v err=%v), want status=partial with only recording missing", metaPartial, ok, err)
		}
		waitUntilFileAbsent(t, partTwo, 3*time.Second)
	})

	t.Run("preserves non-fMP4 bare box, truncated fMP4, and unknown-track fMP4", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())

		// 1. Bare 8-byte "free" box (parses without decode error, but has no ftyp/moov/mvex).
		freeBox := make([]byte, 8)
		binary.BigEndian.PutUint32(freeBox[0:4], 8)
		copy(freeBox[4:8], "free")

		// 2. Truncated fMP4 fragment.
		truncated := append(append([]byte(nil), fx.initBytes...), fx.videoAudioFrag[:len(fx.videoAudioFrag)/2]...)

		// 3. Unknown track ID fragment (track 99 not declared in moov).
		unkFrag, err := mp4.CreateFragment(1, 99)
		if err != nil {
			t.Fatal(err)
		}
		unkFrag.AddFullSample(mp4.FullSample{
			Sample:     mp4.Sample{Flags: mp4.SyncSampleFlags, Dur: 1000, Size: 4},
			DecodeTime: 0,
			Data:       []byte{0, 0, 0, 1},
		})
		var unkBuf bytes.Buffer
		unkBuf.Write(fx.initBytes)
		if err := unkFrag.Encode(&unkBuf); err != nil {
			t.Fatal(err)
		}

		// 4. Audio-only fragment truncated inside mdat payload (DecModeLazyMdat seeks past EOF).
		audioOnlyFull := append(append([]byte(nil), fx.initBytes...), fx.audioOnlyFrag...)
		truncatedAudioMdat := append([]byte(nil), audioOnlyFull[:len(audioOnlyFull)-2]...)

		// 5. Valid ftyp+moov followed by oversized free box header exceeding file size (hiding trailing video).
		oversizedFree := make([]byte, 12)
		binary.BigEndian.PutUint32(oversizedFree[0:4], 1024*1024)
		copy(oversizedFree[4:8], "free")
		oversizedFreePart := append(append([]byte(nil), fx.initBytes...), oversizedFree...)

		// 6. Valid ftyp+moov followed by dangling audio-only moof with missing mdat.
		parsedAudioOnly, err := mp4.DecodeFile(bytes.NewReader(audioOnlyFull), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
		if err != nil || len(parsedAudioOnly.Segments) == 0 || len(parsedAudioOnly.Segments[0].Fragments) == 0 {
			t.Fatalf("DecodeFile audioOnlyFull: err=%v", err)
		}
		var moofOnlyBuf bytes.Buffer
		moofOnlyBuf.Write(fx.initBytes)
		if err := parsedAudioOnly.Segments[0].Fragments[0].Moof.Encode(&moofOnlyBuf); err != nil {
			t.Fatalf("Encode moof: %v", err)
		}

		cases := []struct {
			roomID int64
			name   string
			data   []byte
		}{
			{roomID: 72023, name: "bare_free_box", data: freeBox},
			{roomID: 72024, name: "truncated_fmp4", data: truncated},
			{roomID: 72025, name: "unknown_track_id", data: unkBuf.Bytes()},
			{roomID: 72026, name: "truncated_audio_mdat", data: truncatedAudioMdat},
			{roomID: 72027, name: "oversized_free_header", data: oversizedFreePart},
			{roomID: 72028, name: "dangling_audio_moof_no_mdat", data: moofOnlyBuf.Bytes()},
		}
		partPaths := make([]string, len(cases))
		for i, c := range cases {
			dir := filepath.Join(lib.CacheDir(), "bilibili", fmt.Sprintf("%d", c.roomID), "lives", fmt.Sprintf("%d-1796123000", c.roomID))
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			pp := filepath.Join(dir, "part-001.mp4.part")
			if err := os.WriteFile(pp, c.data, 0o600); err != nil {
				t.Fatal(err)
			}
			partPaths[i] = pp
			if isEmptyInitOnlyLivePart(pp, false) {
				t.Fatalf("%s unexpectedly classified as empty by isEmptyInitOnlyLivePart", c.name)
			}
			if _, err := lib.SaveLiveItem(dir, library.ItemMetadata{
				Site:         "bilibili",
				Kind:         "live",
				ID:           fmt.Sprintf("live:%d:1796123000", c.roomID),
				Title:        c.name,
				Status:       "partial",
				PendingParts: []string{"part-001.mp4.part"},
				Live: &library.LiveRecordingInfo{
					RoomID:     c.roomID,
					LiveSince:  1796123000,
					StopReason: "ended",
				},
			}); err != nil {
				t.Fatal(err)
			}
		}

		mgr.RecoverOrphanParts()

		for i, c := range cases {
			key := library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:1796123000", c.roomID))
			meta, ok, err := lib.GetItem(key)
			if err != nil || !ok || meta.Status != "partial" || len(meta.PendingParts) != 1 {
				t.Fatalf("%s must stay partial with pending part, got ok=%v err=%v meta=%+v", c.name, ok, err, meta)
			}
			if _, statErr := os.Stat(partPaths[i]); statErr != nil {
				t.Fatalf("%s .part must be preserved on disk: %v", c.name, statErr)
			}
			if _, finErr := finalizeLivePart(context.Background(), partPaths[i], filepath.Join(filepath.Dir(partPaths[i]), "part-001.mp4")); errors.Is(finErr, errFinalizeNoMediaSamples) {
				t.Fatalf("%s unexpectedly returned errFinalizeNoMediaSamples: %v", c.name, finErr)
			}
		}
	})
}
