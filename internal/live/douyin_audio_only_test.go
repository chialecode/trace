package live

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// remuxAudioOnlyPart writes flvBytes through the audio-only remuxer into one
// fMP4 .part and returns its bytes and the last checkpoint.
func remuxAudioOnlyPart(t *testing.T, flvBytes []byte) ([]byte, FLVCheckpoint) {
	t.Helper()
	var buf bytes.Buffer
	target := &bufferPartTarget{buf: &buf}
	remuxer := NewFLVRemuxer(bytes.NewReader(flvBytes), FLVRemuxOptions{AudioOnly: true})
	cps := 0
	cp, err := remuxer.WritePart(context.Background(), target, func(FLVCheckpoint) error {
		cps++
		return nil
	})
	if err != nil {
		t.Fatalf("audio-only WritePart: %v", err)
	}
	if cps < 2 {
		t.Fatalf("expected several audio-only checkpoints (fragment every ~2s), got %d", cps)
	}
	return buf.Bytes(), cp
}

type bufferPartTarget struct{ buf *bytes.Buffer }

func (b *bufferPartTarget) Write(p []byte) (int, error) { return b.buf.Write(p) }
func (b *bufferPartTarget) Sync() error                 { return nil }

func handlerSet(summary download.MuxTrackSummary) (video, audio bool) {
	for _, h := range summary.Handlers {
		video = video || h == "vide"
		audio = audio || h == "soun"
	}
	return video, audio
}

func TestFLVAudioOnlyRemuxProducesAudioOnlyMP4(t *testing.T) {
	t.Parallel()
	part, cp := remuxAudioOnlyPart(t, buildSyntheticAudioOnlyFLV(t, 5000))
	if cp.Codec != "aac" || !cp.HasAudio || cp.Width != 0 || cp.FourCC != "" || cp.DurationSec < 4.9 || cp.DurationSec > 5.2 {
		t.Fatalf("audio-only checkpoint = %+v", cp)
	}
	dir := t.TempDir()
	partPath := filepath.Join(dir, "part-001.mp4.part")
	if err := os.WriteFile(partPath, part, 0o600); err != nil {
		t.Fatal(err)
	}

	// Without the audio-only mode the part has no video samples and is rejected
	// exactly like a video-less part of a video session.
	if _, err := finalizeLivePart(context.Background(), partPath, filepath.Join(dir, "video-mode.mp4")); !errors.Is(err, errFinalizeNoMediaSamples) {
		t.Fatalf("video-mode finalize of audio-only part: err=%v, want errFinalizeNoMediaSamples", err)
	}
	if !isEmptyInitOnlyLivePart(partPath, false) || isEmptyInitOnlyLivePart(partPath, true) {
		t.Fatal("audio-only part must be empty for a video session and non-empty for an audio-only session")
	}

	finalPath := filepath.Join(dir, "part-001.mp4")
	summary, err := finalizeLivePart(withAudioOnlyFinalize(context.Background(), true), partPath, finalPath)
	if err != nil {
		t.Fatalf("audio-only finalize: %v", err)
	}
	video, audio := handlerSet(summary)
	if video || !audio || !summary.MoovBeforeMdat || summary.DurationSec < 4.9 || summary.DurationSec > 5.2 || summary.Width != 0 {
		t.Fatalf("audio-only MP4 summary = %+v", summary)
	}
	inspected, err := download.InspectMP4File(finalPath)
	if err != nil || !finalizedLivePartMode(inspected, true) || finalizedLivePartMode(inspected, false) {
		t.Fatalf("finalized audio-only MP4 inspect = %+v err=%v", inspected, err)
	}
}

func TestFLVAudioOnlyRemuxIgnoresVideoAndVideoModeStillRejectsAudioOnly(t *testing.T) {
	t.Parallel()
	// A stream with video and audio recorded in audio-only mode keeps only AAC.
	part, cp := remuxAudioOnlyPart(t, buildSyntheticFLVBytes(t, "avc", 150))
	if cp.Codec != "aac" || cp.Width != 0 {
		t.Fatalf("checkpoint = %+v, want aac without video", cp)
	}
	dir := t.TempDir()
	partPath := filepath.Join(dir, "part-001.mp4.part")
	if err := os.WriteFile(partPath, part, 0o600); err != nil {
		t.Fatal(err)
	}
	summary, err := finalizeLivePart(withAudioOnlyFinalize(context.Background(), true), partPath, filepath.Join(dir, "part-001.mp4"))
	if err != nil {
		t.Fatal(err)
	}
	if video, audio := handlerSet(summary); video || !audio {
		t.Fatalf("handlers = %v, want audio only", summary.Handlers)
	}

	// Video mode is unchanged: an audio-only stream is still unsupported.
	var sink bytes.Buffer
	_, err = NewFLVRemuxer(bytes.NewReader(buildSyntheticAudioOnlyFLV(t, 5000)), FLVRemuxOptions{}).
		WritePart(context.Background(), &bufferPartTarget{buf: &sink}, nil)
	if !IsUnsupportedCodec(err) {
		t.Fatalf("video-mode audio-only stream err=%v, want unsupported codec", err)
	}

	// An audio-only stream without any AAC frame reports ErrNoAudioFrame.
	fb := newFLVBuilder(0x04)
	fb.writeOnMetaData()
	_, err = NewFLVRemuxer(bytes.NewReader(fb.buf.Bytes()), FLVRemuxOptions{AudioOnly: true}).
		WritePart(context.Background(), &bufferPartTarget{buf: &sink}, nil)
	if !errors.Is(err, ErrNoAudioFrame) {
		t.Fatalf("empty audio-only stream err=%v, want ErrNoAudioFrame", err)
	}
}

// TestDouyinAudioOnlyRoomRecordsAudioMP4AndSwitchesToVideo records a voice
// room as an audio-only MP4, then switches to a video part when the room
// turns into a video live at the next reconnect.
func TestDouyinAudioOnlyRoomRecordsAudioMP4AndSwitchesToVideo(t *testing.T) {
	testVoiceRoom(t, true)
}

func TestDouyinAudioOnlyRoomEndsOffline(t *testing.T) {
	testVoiceRoom(t, false)
}

func testVoiceRoom(t *testing.T, switchToVideo bool) {
	t.Parallel()
	const (
		secUID = "MS4wLjABAAAA_audio_only_creator"
		roomID = "7400000000000000401"
		webRID = "400401"
	)
	audioFLV := buildSyntheticAudioOnlyFLV(t, 4000)
	videoFLV := buildSyntheticFLVBytes(t, "avc", 45)
	var audioHits, videoHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/live/ao.flv", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("only_audio") != "1" {
			t.Errorf("audio-only URL must be requested as served, got %q", r.URL.RawQuery)
		}
		audioHits.Add(1)
		serveFLV(audioFLV)(w, r)
	})
	mux.HandleFunc("/live/origin.flv", func(w http.ResponseWriter, r *http.Request) {
		videoHits.Add(1)
		serveFLV(videoFLV)(w, r)
	})
	liveMgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
	provider := newFakeDouyinLiveProvider()
	liveMgr.RegisterSiteProvider(provider)
	transport := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

	audioPlan := site.LiveStreamPlan{
		Site: site.Douyin, AccountUID: secUID, WebRID: webRID, RoomID: roomID,
		Status: site.LiveStateAudioOnly, Transport: site.LiveTransportHTTPFLV, Format: "flv",
		Codec: "aac", QualityName: site.LiveAudioOnlyQualityName, AudioOnly: true,
		URLs: []string{srv.URL + "/live/ao.flv?only_audio=1&sign=a"}, Media: transport,
	}
	videoPlan := site.LiveStreamPlan{
		Site: site.Douyin, AccountUID: secUID, WebRID: webRID, RoomID: roomID,
		Status: site.LiveStateLive, Transport: site.LiveTransportHTTPFLV, Format: "flv",
		Codec: "avc", Quality: 10000, QualityName: "原画",
		URLs: []string{srv.URL + "/live/origin.flv?sign=o"}, Media: transport,
	}
	provider.statusFn = func(_, _ string, _ int) (site.LiveStatus, error) {
		st := site.LiveStateAudioOnly
		switch {
		case videoHits.Load() > 0 || (!switchToVideo && audioHits.Load() > 0):
			st = site.LiveStateOffline
		case audioHits.Load() > 0:
			st = site.LiveStateLive
		}
		return site.LiveStatus{Site: site.Douyin, AccountUID: secUID, WebRID: webRID, RoomID: roomID,
			Status: st, Title: "语音电台", Uname: "抖音主播", LiveSince: 1700040000}, nil
	}
	provider.streamFn = func(_, _ string, _ []string, call int) (site.LiveStreamPlan, error) {
		if call == 1 {
			return audioPlan, nil
		}
		return videoPlan, nil
	}

	started, err := liveMgr.StartDouyinRecording(context.Background(), secUID, webRID)
	if err != nil {
		t.Fatalf("StartDouyinRecording(audio-only): %v", err)
	}
	if !started.AudioOnly || started.LiveState != site.LiveStateAudioOnly || started.QualityName != site.LiveAudioOnlyQualityName ||
		started.PreviewSupported || started.StatusText != "语音直播中" {
		t.Fatalf("audio-only start state = %+v", started)
	}
	done := waitUntilRoomIdle(t, liveMgr, "douyin:live:"+roomID, 10*time.Second)
	if done.LiveState != site.LiveStateOffline || done.LiveStatus != 0 || done.AudioOnly || done.PreviewReason != "" {
		t.Fatalf("stale live state: %+v", done)
	}
	if !switchToVideo {
		if done.StopReason != "ended" || done.RecordSegments != 1 || audioHits.Load() != 1 || videoHits.Load() != 0 {
			t.Fatalf("voice room end: %+v", done)
		}
		return
	}
	if done.StopReason != "ended" || done.RecordSegments != 2 || audioHits.Load() != 1 || videoHits.Load() != 1 {
		t.Fatalf("final state = %+v audio=%d video=%d", done, audioHits.Load(), videoHits.Load())
	}

	s1, err1 := download.InspectMP4File(filepath.Join(done.RecordItemDir, "part-001.mp4"))
	s2, err2 := download.InspectMP4File(filepath.Join(done.RecordItemDir, "part-002.mp4"))
	if err1 != nil || err2 != nil {
		t.Fatalf("inspect parts: %v / %v", err1, err2)
	}
	if v, a := handlerSet(s1); v || !a || s1.DurationSec < 3.9 {
		t.Fatalf("part-001 must be audio-only (~4s): %+v", s1)
	}
	if v, _ := handlerSet(s2); !v {
		t.Fatalf("part-002 must be a video part: %+v", s2)
	}

	item, ok, err := lib.GetItem(library.CanonicalItemKey("douyin", "live", roomID))
	if err != nil || !ok || item.Live == nil || len(item.Live.Segments) != 2 {
		t.Fatalf("item = %+v ok=%v err=%v", item, ok, err)
	}
	segs := item.Live.Segments
	slices.SortFunc(segs, func(a, b library.LiveSegmentInfo) int { return strings.Compare(a.File, b.File) })
	if !segs[0].AudioOnly || segs[0].QualityName != site.LiveAudioOnlyQualityName || segs[0].Codec != "aac" {
		t.Fatalf("segment 1 = %+v, want audio-only 纯音频 aac", segs[0])
	}
	if segs[1].AudioOnly || segs[1].QualityName != "原画" {
		t.Fatalf("segment 2 = %+v, want video 原画", segs[1])
	}
	if len(item.PendingParts) != 0 || len(item.Live.AudioOnlyPending) != 0 || item.Status != "complete" {
		t.Fatalf("pending state not cleared: status=%s pending=%v audioOnlyPending=%v", item.Status, item.PendingParts, item.Live.AudioOnlyPending)
	}
	raw, _ := os.ReadFile(filepath.Join(done.RecordItemDir, "item.json"))
	if strings.Contains(string(raw), "sign=") || strings.Contains(string(raw), "only_audio") {
		t.Fatalf("item.json must not record stream URLs: %s", raw)
	}
}

func TestAudioOnlyPartsFinalizeAndRecoverOnlyWhenMarked(t *testing.T) {
	t.Parallel()
	audioPart, _ := remuxAudioOnlyPart(t, buildSyntheticAudioOnlyFLV(t, 3000))

	t.Run("finishPart keeps marked audio-only part and discards unmarked one", func(t *testing.T) {
		t.Parallel()
		for _, audioOnly := range []bool{true, false} {
			mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
			sess := regressionLiveSession(t, lib)
			sess.itemMeta.PendingParts = []string{"part-002.mp4.part"}
			setLiveAudioOnlyPending(&sess.itemMeta, "part-002.mp4.part", audioOnly)
			if _, err := lib.SaveLiveItem(sess.itemDir, sess.itemMeta); err != nil {
				t.Fatal(err)
			}
			partPath := filepath.Join(sess.itemDir, "part-002.mp4.part")
			if err := os.WriteFile(partPath, audioPart, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := mgr.finishPartWithGate(sess, partJob{
				path: partPath, partRel: "part-002.mp4", pending: "part-002.mp4.part",
				codec: "aac", qualityName: site.LiveAudioOnlyQualityName, audioOnly: audioOnly,
			}, false); err != nil {
				t.Fatalf("audioOnly=%v finishPartWithGate: %v", audioOnly, err)
			}
			meta, _, _ := lib.GetItem(sess.itemMeta.ItemKey)
			_, finalErr := os.Stat(filepath.Join(sess.itemDir, "part-002.mp4"))
			if len(meta.PendingParts) != 0 || len(meta.Live.AudioOnlyPending) != 0 {
				t.Fatalf("audioOnly=%v: pending=%v marker=%v", audioOnly, meta.PendingParts, meta.Live.AudioOnlyPending)
			}
			if audioOnly {
				if finalErr != nil || len(meta.Live.Segments) != 1 || !meta.Live.Segments[0].AudioOnly {
					t.Fatalf("audio-only part must finalize: err=%v segments=%+v", finalErr, meta.Live.Segments)
				}
			} else if !os.IsNotExist(finalErr) || len(meta.Live.Segments) != 0 {
				t.Fatalf("video session must discard video-less part: err=%v segments=%+v", finalErr, meta.Live.Segments)
			}
			waitUntilFileAbsent(t, partPath, 3*time.Second)
		}
	})

	t.Run("recovery keeps marked audio-only part and discards unmarked one", func(t *testing.T) {
		t.Parallel()
		for _, audioOnly := range []bool{true, false} {
			mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
			dir := filepath.Join(lib.CacheDir(), "douyin", "author", "lives", "7400000000000000402")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			partPath := filepath.Join(dir, "part-001.mp4.part")
			if err := os.WriteFile(partPath, audioPart, 0o600); err != nil {
				t.Fatal(err)
			}
			in := library.ItemMetadata{
				Site: "douyin", Kind: "live", ID: "live:7400000000000000402", Title: "语音电台",
				Status: "partial", PendingParts: []string{"part-001.mp4.part"},
				Live: &library.LiveRecordingInfo{
					RoomIDStr: "7400000000000000402", StopReason: "app_closed",
					Codec: "avc", QualityName: "原画", Quality: 10000,
				},
			}
			setLiveAudioOnlyPending(&in, "part-001.mp4.part", audioOnly)
			saved, err := lib.SaveLiveItem(dir, in)
			if err != nil {
				t.Fatal(err)
			}
			mgr.recoverSingleLiveItem(context.Background(), saved, saved.PendingParts)

			meta, _, _ := lib.GetItem(saved.ItemKey)
			_, finalErr := os.Stat(filepath.Join(dir, "part-001.mp4"))
			if len(meta.PendingParts) != 0 || len(meta.Live.AudioOnlyPending) != 0 {
				t.Fatalf("audioOnly=%v: pending=%v marker=%v", audioOnly, meta.PendingParts, meta.Live.AudioOnlyPending)
			}
			if audioOnly {
				if finalErr != nil || len(meta.Live.Segments) != 1 || !meta.Live.Segments[0].AudioOnly ||
					meta.Live.Segments[0].Codec != "aac" || meta.Live.Segments[0].Quality != 0 || meta.Live.Segments[0].QualityName != site.LiveAudioOnlyQualityName {
					t.Fatalf("recovery must finalize marked audio-only part: err=%v segments=%+v", finalErr, meta.Live.Segments)
				}
			} else if !os.IsNotExist(finalErr) || len(meta.Live.Segments) != 0 {
				t.Fatalf("recovery must discard video-less part of a video session: err=%v segments=%+v", finalErr, meta.Live.Segments)
			}
			waitUntilFileAbsent(t, partPath, 3*time.Second)
		}
	})
}

func TestSetLiveAudioOnlyPendingTracksExactlyOneEntry(t *testing.T) {
	t.Parallel()
	meta := library.ItemMetadata{Live: &library.LiveRecordingInfo{}}
	setLiveAudioOnlyPending(&meta, "part-001.mp4.part", true)
	setLiveAudioOnlyPending(&meta, "part-001.mp4.part", true)
	setLiveAudioOnlyPending(&meta, "part-002.mp4.part", true)
	if !slices.Equal(meta.Live.AudioOnlyPending, []string{"part-001.mp4.part", "part-002.mp4.part"}) {
		t.Fatalf("markers = %v", meta.Live.AudioOnlyPending)
	}
	// A reused part number recorded as video must drop a stale marker.
	setLiveAudioOnlyPending(&meta, "part-001.mp4.part", false)
	clearLiveCheckpoint(&meta, "part-002.mp4.part")
	if meta.Live.AudioOnlyPending != nil || isLiveAudioOnlyPending(meta, "part-001.mp4.part") {
		t.Fatalf("markers after clear = %v", meta.Live.AudioOnlyPending)
	}
}
