package live

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func buildNumberedHLSFragments(t *testing.T, seqs ...uint32) ([]byte, map[uint32][]byte) {
	t.Helper()
	vM4S, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(vM4S), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	var initBuf bytes.Buffer
	if err := parsed.Init.Encode(&initBuf); err != nil {
		t.Fatalf("encode init: %v", err)
	}
	frag := parsed.Segments[0].Fragments[0]
	var fragDur uint64
	for _, traf := range frag.Moof.Trafs {
		for _, trun := range traf.Truns {
			fragDur = max(fragDur, trun.Duration(traf.Tfhd.DefaultSampleDuration))
		}
	}
	out := make(map[uint32][]byte, len(seqs))
	for i, seq := range seqs {
		frag.Moof.Mfhd.SequenceNumber = seq
		for _, traf := range frag.Moof.Trafs {
			traf.Tfdt.SetBaseMediaDecodeTime(uint64(i) * fragDur)
		}
		var b bytes.Buffer
		if err := frag.Encode(&b); err != nil {
			t.Fatalf("encode frag %d: %v", seq, err)
		}
		out[seq] = append([]byte(nil), b.Bytes()...)
	}
	return append([]byte(nil), initBuf.Bytes()...), out
}

// A slow fsync/checkpoint stall in hlsPartWriter must never block M3U8 polling
// or segment downloads: subsequent segments continue downloading into the bounded
// queue and coalesce into durable fsynced checkpoints on drain.
func TestHLSAsyncWriterDecouplesSlowFsyncAndCheckpointFromPolling(t *testing.T) {
	t.Parallel()
	initBytes, frags := buildNumberedHLSFragments(t, 10, 11, 12, 13, 14)

	syncEntered := make(chan struct{})
	releaseSync := make(chan struct{})
	seg14Fetched := make(chan struct{})
	var syncEnteredOnce, releaseSyncOnce, seg14Once sync.Once
	var pollHits atomic.Int32
	var syncCalls atomic.Int32

	mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hls/index.m3u8":
			n := pollHits.Add(1)
			seq := int32(9) + n
			if seq > 14 {
				seq = 14
			}
			end := ""
			if seq == 14 {
				end = "#EXT-X-ENDLIST\n"
			}
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg%d.m4s\n%s", seq, seq, end)
		case "/hls/init.mp4":
			_, _ = w.Write(initBytes)
		default:
			var seq uint32
			if _, err := fmt.Sscanf(r.URL.Path, "/hls/seg%d.m4s", &seq); err != nil {
				http.NotFound(w, r)
				return
			}
			data, ok := frags[seq]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
			if seq == 14 {
				seg14Once.Do(func() { close(seg14Fetched) })
			}
		}
	}))
	// Register cleanup after regressionRecorder so LIFO order releases gates before srv.Close.
	t.Cleanup(func() {
		releaseSyncOnce.Do(func() { close(releaseSync) })
	})

	mgr.mu.Lock()
	mgr.hlsPollInterval = 5 * time.Millisecond
	mgr.checkpointInterval = 5 * time.Second
	mgr.hlsSyncFunc = func(target PartTarget) error {
		if syncCalls.Add(1) == 1 {
			syncEnteredOnce.Do(func() { close(syncEntered) })
			<-releaseSync
		}
		return target.Sync()
	}
	mgr.mu.Unlock()

	sess := regressionLiveSession(t, lib)
	partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")

	type recRes struct {
		n   int64
		err error
	}
	resCh := make(chan recRes, 1)
	go func() {
		n, err := mgr.recordHLSSegment(context.Background(), sess, []string{base + "/hls/index.m3u8"}, partPath, true)
		resCh <- recRes{n: n, err: err}
	}()

	select {
	case <-syncEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first async fsync to start")
	}

	// While fsync #1 is still blocked, the HLS loop MUST keep polling and fetch all
	// remaining segments up through seg14 without stalling.
	select {
	case <-seg14Fetched:
	case <-time.After(3 * time.Second):
		t.Fatal("HLS polling/fetching stalled behind blocked fsync")
	}

	releaseSyncOnce.Do(func() { close(releaseSync) })

	var res recRes
	select {
	case res = <-resCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for recordHLSSegment to drain and finish")
	}
	if res.err != nil {
		t.Fatalf("recordHLSSegment: %v", res.err)
	}

	var wantBytes int64 = int64(len(initBytes))
	for _, seq := range []uint32{10, 11, 12, 13, 14} {
		wantBytes += int64(len(frags[seq]))
	}
	if res.n != wantBytes {
		t.Fatalf("written bytes = %d, want %d", res.n, wantBytes)
	}
	if got := syncCalls.Load(); got > 2 {
		t.Fatalf("expected coalesced fsyncs <= 2 (first + drained tail), got %d", got)
	}
	for _, inc := range sess.incidents {
		if inc.Kind == library.LiveIncidentLostSegments {
			t.Fatalf("unexpected lost_segments while fsync was blocked: %+v", inc)
		}
	}

	meta, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if !meta.Live.HasSequence || meta.Live.LastSequence != 14 || meta.Live.PendingBytes != wantBytes {
		t.Fatalf("checkpoint mismatch: lastSeq=%d hasSeq=%v pendingBytes=%d want 14/true/%d",
			meta.Live.LastSequence, meta.Live.HasSequence, meta.Live.PendingBytes, wantBytes)
	}
}

// In steady state, a single stalled .m4s download must not block M3U8 polling or
// prefetching of subsequent segments, and fragments must still be assembled strictly
// in playlist sequence order.
func TestHLSPipelinePrefetchesNextSegmentsWhileOneSegmentStalls(t *testing.T) {
	t.Parallel()
	initBytes, frags := buildNumberedHLSFragments(t, 10, 11, 12, 13)

	seg11Entered := make(chan struct{})
	releaseSeg11 := make(chan struct{})
	seg12Requested := make(chan struct{})
	seg13Requested := make(chan struct{})
	var seg11Once, releaseOnce, seg12Once, seg13Once sync.Once
	var pollHits atomic.Int32

	mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hls/index.m3u8":
			n := pollHits.Add(1)
			seq := int32(9) + n
			if seq > 13 {
				seq = 13
			}
			end := ""
			if seq == 13 {
				end = "#EXT-X-ENDLIST\n"
			}
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg%d.m4s\n%s", seq, seq, end)
		case "/hls/init.mp4":
			_, _ = w.Write(initBytes)
		case "/hls/seg10.m4s":
			_, _ = w.Write(frags[10])
		case "/hls/seg11.m4s":
			seg11Once.Do(func() { close(seg11Entered) })
			select {
			case <-releaseSeg11:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write(frags[11])
		case "/hls/seg12.m4s":
			seg12Once.Do(func() { close(seg12Requested) })
			_, _ = w.Write(frags[12])
		case "/hls/seg13.m4s":
			seg13Once.Do(func() { close(seg13Requested) })
			_, _ = w.Write(frags[13])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseSeg11) })
	})

	mgr.mu.Lock()
	mgr.hlsPollInterval = 5 * time.Millisecond
	mgr.hlsMaxInFlight = 3
	mgr.mu.Unlock()

	sess := regressionLiveSession(t, lib)
	partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")

	type recRes struct {
		n   int64
		err error
	}
	resCh := make(chan recRes, 1)
	go func() {
		n, err := mgr.recordHLSSegment(context.Background(), sess, []string{base + "/hls/index.m3u8"}, partPath, true)
		resCh <- recRes{n: n, err: err}
	}()

	select {
	case <-seg11Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for seg11 fetch to enter gate")
	}
	// While seg11 is stalled, both seg12 and seg13 MUST be prefetched concurrently.
	select {
	case <-seg12Requested:
	case <-time.After(3 * time.Second):
		t.Fatal("seg12 was not prefetched while seg11 stalled")
	}
	select {
	case <-seg13Requested:
	case <-time.After(3 * time.Second):
		t.Fatal("seg13 was not prefetched while seg11 stalled")
	}

	releaseOnce.Do(func() { close(releaseSeg11) })

	var res recRes
	select {
	case res = <-resCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pipelined recordHLSSegment to finish")
	}
	if res.err != nil {
		t.Fatalf("recordHLSSegment: %v", res.err)
	}
	for _, inc := range sess.incidents {
		if inc.Kind == library.LiveIncidentLostSegments {
			t.Fatalf("unexpected lost_segments during single-segment stall: %+v", inc)
		}
	}

	// Decode the recorded .part file and verify fragments were written strictly in order 10, 11, 12, 13.
	raw, err := os.ReadFile(partPath)
	if err != nil {
		t.Fatalf("ReadFile(.part): %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(raw), mp4.WithDecodeFlags(mp4.DecStartOnMoof))
	if err != nil {
		t.Fatalf("DecodeFile(.part): %v", err)
	}
	var gotSeqs []uint32
	for _, seg := range parsed.Segments {
		for _, frag := range seg.Fragments {
			if frag.Moof != nil && frag.Moof.Mfhd != nil {
				gotSeqs = append(gotSeqs, frag.Moof.Mfhd.SequenceNumber)
			}
		}
	}
	wantSeqs := []uint32{10, 11, 12, 13}
	if len(gotSeqs) != len(wantSeqs) {
		t.Fatalf("fragment count = %d (%v), want %v", len(gotSeqs), gotSeqs, wantSeqs)
	}
	for i := range wantSeqs {
		if gotSeqs[i] != wantSeqs[i] {
			t.Fatalf("fragment order = %v, want %v", gotSeqs, wantSeqs)
		}
	}
}

// A fatal disk error inside hlsPartWriter must abort in-flight pipelined fetches
// immediately and surface the storage error rather than context.Canceled.
func TestHLSAsyncWriterErrorAbortsInFlightFetchesAndPreservesDiskError(t *testing.T) {
	t.Parallel()
	initBytes, frags := buildNumberedHLSFragments(t, 10, 11)

	seg11Entered := make(chan struct{})
	seg11Canceled := make(chan struct{})
	releaseSyncFail := make(chan struct{})
	var seg11Once, cancelOnce, releaseOnce sync.Once
	var pollHits atomic.Int32

	mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hls/index.m3u8":
			if pollHits.Add(1) == 1 {
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg10.m4s\n"))
				return
			}
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:11\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg11.m4s\n"))
		case "/hls/init.mp4":
			_, _ = w.Write(initBytes)
		case "/hls/seg10.m4s":
			_, _ = w.Write(frags[10])
		case "/hls/seg11.m4s":
			seg11Once.Do(func() { close(seg11Entered) })
			<-r.Context().Done()
			cancelOnce.Do(func() { close(seg11Canceled) })
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(releaseSyncFail) })
	})

	mgr.mu.Lock()
	mgr.hlsPollInterval = 5 * time.Millisecond
	mgr.hlsSyncFunc = func(PartTarget) error {
		<-releaseSyncFail
		return &os.PathError{Op: "sync", Path: "part-001.mp4.part", Err: syscall.ENOSPC}
	}
	mgr.mu.Unlock()

	sess := regressionLiveSession(t, lib)
	partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")

	errCh := make(chan error, 1)
	go func() {
		_, err := mgr.recordHLSSegment(context.Background(), sess, []string{base + "/hls/index.m3u8"}, partPath, true)
		errCh <- err
	}()

	select {
	case <-seg11Entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for seg11 to enter in-flight fetch")
	}

	// Trigger ENOSPC in writer -> must cancel seg11 immediately and return ENOSPC.
	releaseOnce.Do(func() { close(releaseSyncFail) })

	select {
	case <-seg11Canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("in-flight seg11 fetch was not canceled after writer disk error")
	}

	select {
	case err := <-errCh:
		if !errors.Is(err, syscall.ENOSPC) {
			t.Fatalf("recordHLSSegment err = %v, want ENOSPC", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("recordHLSSegment did not exit promptly after writer disk error")
	}
}

// Background finishPartAsync conversions across concurrent recording sessions
// must serialize 1-at-a-time via the Manager gate so simultaneous disconnects
// never thrash the disk against active HLS recordings.
func TestBackgroundConvertSerializesAcrossConcurrentSessions(t *testing.T) {
	const (
		roomA  int64 = 72001
		uidA   int64 = 7201
		sinceA int64 = 1796101000
		roomB  int64 = 72002
		uidB   int64 = 7202
		sinceB int64 = 1796102000
	)
	initBytes, fragBytes := regressionLiveSamples(t)
	var liveA, liveB atomic.Bool
	liveA.Store(true)
	liveB.Store(true)
	var pollsA, pollsB atomic.Int32
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		switch id {
		case fmt.Sprint(roomA):
			ls := 0
			if liveA.Load() {
				ls = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"room_id": roomA, "uid": uidA, "live_status": ls, "live_time": sinceA}})
		case fmt.Sprint(roomB):
			ls := 0
			if liveB.Load() {
				ls = 1
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"room_id": roomB, "uid": uidB, "live_status": ls, "live_time": sinceB}})
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/room/v1/Room/get_info", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("room_id") {
		case fmt.Sprint(roomA):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"room_id": roomA, "uid": uidA, "title": "RoomA", "live_status": 1}})
		case fmt.Sprint(roomB):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"room_id": roomB, "uid": uidB, "title": "RoomB", "live_status": 1}})
		default:
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				fmt.Sprint(uidA): map[string]any{"uid": uidA, "room_id": roomA, "uname": "StreamerA", "title": "RoomA", "live_status": 1, "live_time": sinceA},
				fmt.Sprint(uidB): map[string]any{"uid": uidB, "room_id": roomB, "uname": "StreamerB", "title": "RoomB", "live_status": 1, "live_time": sinceB},
			},
		})
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("room_id") {
		case fmt.Sprint(roomA):
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomA, uidA, srvURL, "/hls/a.m3u8"))
		case fmt.Sprint(roomB):
			_ = json.NewEncoder(w).Encode(buildBiliPlayInfoResp(roomB, uidB, srvURL, "/hls/b.m3u8"))
		default:
			http.NotFound(w, r)
		}
	})

	bothRolled := make(chan struct{})
	var rolledCount atomic.Int32
	var closeRolledOnce sync.Once
	serveRoomM3U8 := func(w http.ResponseWriter, r *http.Request, polls *atomic.Int32, live *atomic.Bool, prefix string) {
		switch polls.Add(1) {
		case 1:
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n#EXT-X-MAP:URI=\"/hls/%s-init1.mp4\"\n#EXTINF:1.0,\n/hls/%s-seg10.m4s\n", prefix, prefix)
		case 2:
			// Trigger simultaneous init_uri_changed rollover on both sessions!
			if rolledCount.Add(1) >= 2 {
				closeRolledOnce.Do(func() { close(bothRolled) })
			}
			select {
			case <-bothRolled:
			case <-r.Context().Done():
				return
			}
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:11\n#EXT-X-MAP:URI=\"/hls/%s-init2.mp4\"\n#EXTINF:1.0,\n/hls/%s-seg11.m4s\n", prefix, prefix)
		default:
			live.Store(false)
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:11\n#EXT-X-MAP:URI=\"/hls/%s-init2.mp4\"\n#EXTINF:1.0,\n/hls/%s-seg11.m4s\n#EXT-X-ENDLIST\n", prefix, prefix)
		}
	}
	mux.HandleFunc("/hls/a.m3u8", func(w http.ResponseWriter, r *http.Request) {
		serveRoomM3U8(w, r, &pollsA, &liveA, "a")
	})
	mux.HandleFunc("/hls/b.m3u8", func(w http.ResponseWriter, r *http.Request) {
		serveRoomM3U8(w, r, &pollsB, &liveB, "b")
	})
	mux.HandleFunc("/hls/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".mp4") {
			_, _ = w.Write(initBytes)
			return
		}
		_, _ = w.Write(fragBytes)
	})

	mgr, lib, _, srv, _ := setupLiveTestHarness(t, mux)
	t.Cleanup(func() {
		closeRolledOnce.Do(func() { close(bothRolled) })
	})
	srvURL = srv.URL
	mgr.mu.Lock()
	mgr.hlsPollInterval = 10 * time.Millisecond
	mgr.reconnectWait = 10 * time.Millisecond
	mgr.mu.Unlock()

	var activePart1 atomic.Int32
	var maxConcurrentPart1 atomic.Int32
	var part1Done atomic.Int32
	origConvert := convertPart
	convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
		if strings.HasSuffix(partPath, "part-001.mp4.part") {
			cur := activePart1.Add(1)
			for {
				prev := maxConcurrentPart1.Load()
				if cur <= prev || maxConcurrentPart1.CompareAndSwap(prev, cur) {
					break
				}
			}
			// Give the other session's finishPartAsync time to hit acquireBgConvertSlot.
			select {
			case <-time.After(60 * time.Millisecond):
			case <-ctx.Done():
				activePart1.Add(-1)
				return download.MuxTrackSummary{}, ctx.Err()
			}
			res, err := origConvert(ctx, partPath, finalPath)
			activePart1.Add(-1)
			part1Done.Add(1)
			return res, err
		}
		return origConvert(ctx, partPath, finalPath)
	}
	t.Cleanup(func() { convertPart = origConvert })

	if _, err := mgr.StartRecording(context.Background(), roomA); err != nil {
		t.Fatalf("StartRecording(A): %v", err)
	}
	if _, err := mgr.StartRecording(context.Background(), roomB); err != nil {
		t.Fatalf("StartRecording(B): %v", err)
	}

	waitLiveRecordingDone(t, mgr, roomA)
	waitLiveRecordingDone(t, mgr, roomB)

	if part1Done.Load() != 2 {
		t.Fatalf("part-001 background conversions completed = %d, want 2", part1Done.Load())
	}
	if got := maxConcurrentPart1.Load(); got != 1 {
		t.Fatalf("max concurrent background part-001 conversions = %d, want 1 (serialized)", got)
	}

	for _, tc := range []struct {
		room  int64
		since int64
	}{{roomA, sinceA}, {roomB, sinceB}} {
		meta, ok, err := lib.GetItem(library.CanonicalItemKey("bilibili", "live", fmt.Sprintf("%d:%d", tc.room, tc.since)))
		if err != nil || !ok || meta.Live == nil {
			t.Fatalf("GetItem(room %d): ok=%v err=%v", tc.room, ok, err)
		}
		if len(meta.Live.Segments) != 2 || meta.Live.Segments[0].File != "part-001.mp4" || meta.Live.Segments[1].File != "part-002.mp4" {
			t.Fatalf("room %d segments = %+v, want [part-001.mp4 part-002.mp4]", tc.room, meta.Live.Segments)
		}
	}
}

// Manager-level failed host tracking shares recently failed CDN hosts across
// concurrent sessions of the same site, isolates sites from one another, and
// clears the penalty once a host succeeds in serving validated media.
func TestSharedFailedHostDeprioritizedAcrossSessionsAndClearedOnRecovery(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 13, 17, 13, 0, time.UTC)
	mgr := &Manager{nowFunc: func() time.Time { return now }}

	sessA := &recordSession{siteID: string(site.Bilibili)}
	sessB := &recordSession{siteID: string(site.Bilibili)}
	sessDouyin := &recordSession{siteID: string(site.Douyin)}

	biliURLs := []string{
		"https://edge-bad.bilivideo.com/live/stream.m3u8?e=1",
		"https://edge-good.bilivideo.com/live/stream.m3u8?e=1",
	}

	// Session A hits a failing host -> Session B immediately avoids it on reconnect!
	mgr.noteSessionFailedHost(sessA, biliURLs[0])
	gotB := mgr.orderSessionURLs(sessB, biliURLs)
	if gotB[0] != biliURLs[1] || gotB[1] != biliURLs[0] {
		t.Fatalf("session B ordered = %v, want edge-good ahead of shared edge-bad", gotB)
	}

	// Douyin sessions remain isolated from Bilibili host penalties.
	gotDy := mgr.orderSessionURLs(sessDouyin, biliURLs)
	if gotDy[0] != biliURLs[0] {
		t.Fatalf("douyin session order was polluted by bilibili failed host: %v", gotDy)
	}

	// Once the previously penalized host succeeds, noteSessionHealthyHost restores order.
	mgr.noteSessionHealthyHost(sessB, biliURLs[0])
	recovered := mgr.orderSessionURLs(sessB, biliURLs)
	if recovered[0] != biliURLs[0] || recovered[1] != biliURLs[1] {
		t.Fatalf("after recovery ordered = %v, want original order restored", recovered)
	}

	// Shared entries also expire automatically after failedHostTTL.
	mgr.noteSessionFailedHost(sessA, biliURLs[0])
	now = now.Add(failedHostTTL + time.Second)
	expired := mgr.orderSessionURLs(sessB, biliURLs)
	if expired[0] != biliURLs[0] || expired[1] != biliURLs[1] {
		t.Fatalf("after TTL expired ordered = %v, want original order", expired)
	}
}

// When backup candidates exist before any media is written, playlist probing uses
// the tighter hlsProbeTimeout rather than waiting the full hlsPlaylistTimeout, and
// candidate fallback updates sess.lastPartSourceURL so live reconnected logs the
// actual recovered host instead of the dead primary host.
func TestHLSProbeTimeoutFailsOverFasterAndLogsActualFallbackHost(t *testing.T) {
	t.Parallel()
	initBytes, fragBytes := regressionLiveSamples(t)

	hangReleased := make(chan struct{})
	var releaseOnce sync.Once
	mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/dead/index.m3u8":
			select {
			case <-r.Context().Done():
			case <-hangReleased:
			}
		case "/backup/index.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/backup/init.mp4\"\n#EXTINF:1.0,\n/backup/seg1.m4s\n#EXT-X-ENDLIST\n"))
		case "/backup/init.mp4":
			_, _ = w.Write(initBytes)
		case "/backup/seg1.m4s":
			_, _ = w.Write(fragBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		releaseOnce.Do(func() { close(hangReleased) })
	})

	mgr.mu.Lock()
	mgr.hlsPlaylistTimeout = 5 * time.Second
	mgr.hlsProbeTimeout = 80 * time.Millisecond
	mgr.mu.Unlock()

	var logMu sync.Mutex
	var logs []string
	mgr.SetLogFunc(func(level, msg string) {
		logMu.Lock()
		logs = append(logs, msg)
		logMu.Unlock()
	})

	primaryURL := strings.Replace(base, "127.0.0.1", "localhost", 1) + "/dead/index.m3u8"
	backupURL := base + "/backup/index.m3u8"

	sess := regressionLiveSession(t, lib)
	mgr.markSessionDisconnected(sess, mgr.now().Add(-time.Second))
	partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")

	start := time.Now()
	n, err := mgr.recordHLSSegment(context.Background(), sess, []string{primaryURL, backupURL}, partPath, true)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("recordHLSSegment: %v", err)
	}
	if n != int64(len(initBytes)+len(fragBytes)) {
		t.Fatalf("written = %d, want %d", n, len(initBytes)+len(fragBytes))
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("failover took %v, expected probe timeout (~80ms) instead of 5s playlist timeout", elapsed)
	}

	mgr.mu.Lock()
	gotSourceHost := liveLogHost(sess.lastPartSourceURL)
	mgr.mu.Unlock()
	if gotSourceHost != "127.0.0.1" {
		t.Fatalf("sess.lastPartSourceURL host = %q, want 127.0.0.1", gotSourceHost)
	}

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "live reconnected:") || !strings.Contains(joined, "host=127.0.0.1") {
		t.Fatalf("expected live reconnected log to record fallback host 127.0.0.1, got:\n%s", joined)
	}
	if strings.Contains(joined, "live reconnected: site=bilibili room=42 part=part-001.mp4.part host=localhost") {
		t.Fatalf("live reconnected logged dead primary host localhost instead of fallback host:\n%s", joined)
	}
}

// Segment retries skip full DeadlineExceeded/idle timeouts (preventing 2x12s hangs)
// while keeping fast retries for instant transport/EOF errors, and seq_reset clears
// persisted LastSequenceAt cleanly via commitSessionMeta.
func TestHLSTransientRetryFilterAndSeqResetClearsLastSequenceAt(t *testing.T) {
	t.Parallel()

	eofErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "读取直播流数据失败", Err: io.ErrUnexpectedEOF}
	if !isTransientHLSSegmentNetErr(eofErr) {
		t.Fatal("expected unexpected EOF to remain retryable")
	}
	deadlineErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "请求直播流节点失败", Err: context.DeadlineExceeded}
	if isTransientHLSSegmentNetErr(deadlineErr) {
		t.Fatal("full DeadlineExceeded must not double-retry")
	}
	idleErr := &site.Error{Site: site.Bilibili, Kind: site.ErrKindNetwork, Message: "直播分片超过 8 秒无数据返回"}
	if isTransientHLSSegmentNetErr(idleErr) {
		t.Fatal("idle read timeout must not double-retry")
	}

	// Verify seq_reset drains part-001 cleanly and clears LastSequenceAt on next saveSession.
	initBytes, fragBytes := regressionLiveSamples(t)
	var hits atomic.Int32
	mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/hls/index.m3u8":
			if hits.Add(1) == 1 {
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:100\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg100.m4s\n"))
				return
			}
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n"))
		case "/hls/init.mp4":
			_, _ = w.Write(initBytes)
		default:
			_, _ = w.Write(fragBytes)
		}
	}))
	sess := regressionLiveSession(t, lib)
	partPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
	n, err := mgr.recordHLSSegment(context.Background(), sess, []string{base + "/hls/index.m3u8"}, partPath, true)
	if !errors.Is(err, errSegmentRollover) || n != int64(len(initBytes)+len(fragBytes)) {
		t.Fatalf("got n=%d err=%v, want %d/errSegmentRollover", n, err, len(initBytes)+len(fragBytes))
	}
	if err := mgr.saveSession(sess); err != nil {
		t.Fatalf("saveSession after seq_reset: %v", err)
	}
	meta, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if meta.Live.HasSequence || meta.Live.LastSequence != 0 || meta.Live.LastSequenceAt != "" {
		t.Fatalf("expected cleared sequence state after seq_reset saveSession, got seq=%d has=%v at=%q",
			meta.Live.LastSequence, meta.Live.HasSequence, meta.Live.LastSequenceAt)
	}
}

// Poll cadence uses min(EXT-X-TARGETDURATION, observed #EXTINF)/2 clamped to
// [500ms, 2s] so integer-rounded TARGETDURATION=2 on ~0.8s-1.0s segments does
// not halve the safety margin against narrow sliding windows.
func TestHLSPollTargetDurationUsesObservedShortExtinf(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		targetTD float64
		obs      float64
		want     time.Duration
	}{
		{"short extinf overrides rounded TD=2", 2.0, 0.78, 500 * time.Millisecond},
		{"1s extinf overrides rounded TD=2", 2.0, 1.0, 500 * time.Millisecond},
		{"missing extinf uses TD=2", 2.0, 0, time.Second},
		{"longer extinf does not exceed TD", 2.0, 3.0, time.Second},
		{"large TD caps at 2s", 6.0, 5.0, 2 * time.Second},
		{"non-positive TD defaults to 1s", 0, 0, 500 * time.Millisecond},
	}
	for _, tc := range cases {
		if got := hlsPollTargetDuration(tc.targetTD, tc.obs); got != tc.want {
			t.Errorf("%s: hlsPollTargetDuration(%v, %v) = %v, want %v", tc.name, tc.targetTD, tc.obs, got, tc.want)
		}
	}
}
