package live

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

// A rollover converts the finished part in the background: the next part
// keeps fetching segments while the previous one converts, so a long part's
// conversion no longer lets the live playlist move past unfetched segments.
// Both parts end up registered, in order, with nothing pending and no lost segments.
func TestRolloverConvertsPreviousPartWhileRecording(t *testing.T) {
	initBytes, fragBytes := splitSyntheticHLSInitAndFrag(t)
	const roomID = int64(9701)
	var srvURL string
	var polls, fetchedSeq atomic.Int32
	var ended atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/room/v1/Room/room_init", func(w http.ResponseWriter, r *http.Request) {
		live := 1
		if ended.Load() {
			live = 0
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"room_id": roomID, "uid": roomID + 10000, "live_status": live, "live_time": 1794024000}})
	})
	mux.HandleFunc("/room/v1/Room/get_status_info_by_uids", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	})
	mux.HandleFunc("/xlive/web-room/v2/index/getRoomPlayInfo", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{
			"room_id": roomID, "uid": roomID + 10000, "live_status": 1,
			"playurl_info": map[string]any{"playurl": map[string]any{"stream": []map[string]any{{
				"protocol_name": "http_hls",
				"format": []map[string]any{{"format_name": "fmp4", "codec": []map[string]any{{
					"codec_name": "avc", "current_qn": 10000, "base_url": "/hls/index.m3u8",
					"url_info": []map[string]any{{"host": srvURL, "extra": ""}},
				}}}},
			}}}},
		}})
	})
	mux.HandleFunc("/hls/", func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, ".mp4"):
			_, _ = w.Write(initBytes)
		case strings.HasSuffix(r.URL.Path, ".m4s"):
			var seq int32
			_, _ = fmt.Sscanf(filepath.Base(r.URL.Path), "seg%d.m4s", &seq)
			if seq > fetchedSeq.Load() {
				fetchedSeq.Store(seq)
			}
			_, _ = w.Write(fragBytes)
		case strings.HasSuffix(r.URL.Path, "index.m3u8"):
			// The first poll has segment 1 under one init; later polls move
			// to another init (a rollover) and one segment further each time.
			p := polls.Add(1)
			if p == 1 {
				_, _ = fmt.Fprint(w, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/initA.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n")
				return
			}
			seq := min(p, 6)
			end := ""
			if seq == 6 {
				end = "#EXT-X-ENDLIST\n"
				ended.Store(true)
			}
			// A live window of the last three segments.
			first := max(2, seq-2)
			var b strings.Builder
			fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXT-X-MAP:URI=\"/hls/initB.mp4\"\n", first)
			for i := first; i <= seq; i++ {
				fmt.Fprintf(&b, "#EXTINF:1.0,\n/hls/seg%d.m4s\n", i)
			}
			_, _ = fmt.Fprint(w, b.String()+end)
		}
	})
	mgr, _, _, srv, _ := setupLiveTestHarness(t, mux)
	srvURL = srv.URL
	mgr.hlsPollInterval = 10 * time.Millisecond
	mgr.reconnectWait = 10 * time.Millisecond

	// Converting part-001 waits until the next part has fetched segment 4:
	// a conversion inside the recording loop would never see it.
	var progressed atomic.Bool
	orig := convertPart
	convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
		if filepath.Base(finalPath) == "part-001.mp4" {
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) && fetchedSeq.Load() < 4 {
				time.Sleep(5 * time.Millisecond)
			}
			progressed.Store(fetchedSeq.Load() >= 4)
		}
		return orig(ctx, partPath, finalPath)
	}
	t.Cleanup(func() { convertPart = orig })

	rec, err := mgr.StartRecording(context.Background(), roomID)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	finished := false
	for time.Now().Before(deadline) {
		if st, ok := roomState(mgr, roomID); ok && !st.Recording && ended.Load() {
			finished = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !finished {
		t.Fatalf("timed out waiting for room %d to finish recording", roomID)
	}
	if !progressed.Load() {
		t.Fatal("the next part fetched nothing while the previous part converted")
	}
	raw, err := os.ReadFile(filepath.Join(rec.RecordItemDir, "item.json"))
	if err != nil {
		t.Fatal(err)
	}
	meta, err := library.ParseItemMetadata(raw)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Live == nil || len(meta.Live.Segments) != 2 || meta.Live.Segments[0].File != "part-001.mp4" || meta.Live.Segments[1].File != "part-002.mp4" {
		t.Fatalf("parts not registered in order: %+v", meta.Live)
	}
	if len(meta.PendingParts) != 0 || meta.Status != "complete" {
		t.Fatalf("status %q, pending %v", meta.Status, meta.PendingParts)
	}
	for _, inc := range meta.Live.Incidents {
		if inc.Kind == library.LiveIncidentLostSegments {
			t.Fatalf("segments lost across the rollover: %+v", inc)
		}
	}
	for _, f := range []string{"part-001.mp4.part", "part-002.mp4.part"} {
		if _, err := os.Stat(filepath.Join(rec.RecordItemDir, f)); !os.IsNotExist(err) {
			t.Fatalf("%s left behind (%v)", f, err)
		}
	}
}

func roomState(m *Manager, roomID int64) (RoomState, bool) {
	for _, st := range m.ListRooms() {
		if st.RoomID == roomID {
			return st, true
		}
	}
	return RoomState{}, false
}

// Regression for the runSessionLoop vs finishPartAsync/commitSessionMeta data
// race: while part N converts and commits saved metadata fields (including
// sess.itemMeta.ItemKey) in the background under m.mu, runSessionLoop advances
// immediately into part N+1 and resolves stagingPartPath / resets part state.
func TestSessionLoopConcurrentAsyncPartCommitNoDataRace(t *testing.T) {
	t.Parallel()
	initBytes, fragBytes := splitSyntheticHLSInitAndFrag(t)
	partPayload := append(append([]byte(nil), initBytes...), fragBytes...)

	mgr, lib, _, _, cacheDir := setupLiveTestHarness(t, http.NotFoundHandler())
	mgr.SetStagingRoot(LiveStagingRoot(filepath.Join(t.TempDir(), "data")))

	const (
		roomID     = int64(9711)
		uid        = int64(19711)
		liveSince  = int64(1794025000)
		totalParts = 12
	)
	sessionID := fmt.Sprintf("%d:%d", roomID, liveSince)
	itemDir := filepath.Join(cacheDir, "bilibili", fmt.Sprint(uid), "lives", fmt.Sprintf("%d-%d", roomID, liveSince))
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	saved, err := lib.SaveLiveItem(itemDir, library.ItemMetadata{
		Version:  1,
		ID:       "live:" + sessionID,
		Site:     string(site.Bilibili),
		Kind:     "live",
		Status:   "recording",
		Title:    "Concurrent Commit Race Regression",
		URL:      fmt.Sprintf("https://live.bilibili.com/%d", roomID),
		PubTs:    liveSince,
		CachedAt: now.Format(time.RFC3339),
		Author:   library.ItemAuthor{Mid: uid, Name: "RaceHost"},
		Live: &library.LiveRecordingInfo{
			RoomID:    roomID,
			LiveSince: liveSince,
			StartedAt: now.Format(time.RFC3339),
			Quality:   10000,
			Codec:     "avc",
			Source:    "manual",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sess := &recordSession{
		siteID:          string(site.Bilibili),
		sessionID:       sessionID,
		roomID:          roomID,
		uid:             uid,
		uname:           "RaceHost",
		title:           "Concurrent Commit Race Regression",
		itemDir:         itemDir,
		itemMeta:        saved,
		cancel:          cancel,
		doneCh:          make(chan struct{}),
		startedAt:       now,
		reportAt:        now,
		nextPart:        1,
		quality:         10000,
		qualityName:     "原画",
		codec:           "avc",
		streamTransport: string(site.LiveTransportHLSFMP4),
		slow:            newSlowDetector(),
	}
	mgr.mu.Lock()
	mgr.sessions[roomID] = sess
	mgr.mu.Unlock()

	var partCalls atomic.Int32
	mgr.wg.Add(1)
	mgr.runSessionLoop(ctx, sess, sessionDriver{
		siteID: site.Bilibili,
		unregister: func() {
			mgr.mu.Lock()
			delete(mgr.sessions, roomID)
			mgr.mu.Unlock()
		},
		saveCover: func(context.Context) error { return nil },
		currentMeta: func() partStreamMeta {
			return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"}
		},
		updateStateMeta: func(partStreamMeta) {},
		recordPart: func(_ context.Context, _ **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
			n := partCalls.Add(1)
			if err := beforeCreatePart(); err != nil {
				return 0, err
			}
			if err := os.MkdirAll(filepath.Dir(partPath), 0o700); err != nil {
				return 0, err
			}
			if err := os.WriteFile(partPath, partPayload, 0o600); err != nil {
				return 0, err
			}
			mgr.mu.Lock()
			sess.wroteMedia = true
			sess.selectionWroteMedia = true
			mgr.mu.Unlock()
			if n < totalParts {
				return int64(len(partPayload)), errSegmentRollover
			}
			return int64(len(partPayload)), nil
		},
		reportStopError: func(context.Context, error, string) {},
		reconnect:       func(context.Context) (reconnectOutcome, error) { return reconnectEnded, nil },
		finalizeState: func(reason string, _ time.Time) RoomState {
			return RoomState{Site: string(site.Bilibili), RoomID: roomID, StopReason: reason, RecordItemDir: itemDir}
		},
		saveStateLocked: func(RoomState) {},
	})

	meta, ok, err := lib.GetItem(saved.ItemKey)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem(%q): ok=%v err=%v", saved.ItemKey, ok, err)
	}
	if meta.Status != "complete" || len(meta.PendingParts) != 0 {
		t.Fatalf("expected complete item with no pending parts, got status=%q pending=%v missing=%+v", meta.Status, meta.PendingParts, meta.Missing)
	}
	if len(meta.Live.Segments) != totalParts {
		t.Fatalf("expected %d finalized segments, got %d", totalParts, len(meta.Live.Segments))
	}
	for i := 1; i <= totalParts; i++ {
		want := fmt.Sprintf("part-%03d.mp4", i)
		if meta.Live.Segments[i-1].File != want {
			t.Fatalf("segment[%d] = %q, want %q", i-1, meta.Live.Segments[i-1].File, want)
		}
		if _, statErr := os.Stat(filepath.Join(itemDir, want+".part")); !os.IsNotExist(statErr) {
			t.Fatalf("leftover temp part %s.part (statErr=%v)", want, statErr)
		}
	}
}

// Regression for recovery conversion failure while an active session exists on
// the same itemDir: commitRecoveredPart invokes commitSessionMeta (holding
// m.mu), so recovery must not call m.now() inside its callbacks (which would
// self-deadlock on m.mu), and runSessionLoop must read sess.segments under m.mu.
func TestRecoverFailedOrphanPartDuringActiveSessionDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	initBytes, fragBytes := splitSyntheticHLSInitAndFrag(t)
	partPayload := append(append([]byte(nil), initBytes...), fragBytes...)

	mgr, lib, _, _, cacheDir := setupLiveTestHarness(t, http.NotFoundHandler())

	const (
		roomID    = int64(9712)
		uid       = int64(19712)
		liveSince = int64(1794025100)
	)
	sessionID := fmt.Sprintf("%d:%d", roomID, liveSince)
	itemDir := filepath.Join(cacheDir, "bilibili", fmt.Sprint(uid), "lives", fmt.Sprintf("%d-%d", roomID, liveSince))
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	validOrphan := filepath.Join(itemDir, "part-001.mp4.part")
	if err := os.WriteFile(validOrphan, partPayload, 0o600); err != nil {
		t.Fatal(err)
	}
	corruptPart := filepath.Join(itemDir, "part-002.mp4.part")
	if err := os.WriteFile(corruptPart, []byte("corrupt-non-mp4-orphan-part"), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	saved, err := lib.SaveLiveItem(itemDir, library.ItemMetadata{
		Version:      1,
		ID:           "live:" + sessionID,
		Site:         string(site.Bilibili),
		Kind:         "live",
		Status:       "recording",
		Title:        "Active Recovery Failure Regression",
		URL:          fmt.Sprintf("https://live.bilibili.com/%d", roomID),
		PubTs:        liveSince,
		CachedAt:     now.Format(time.RFC3339),
		Author:       library.ItemAuthor{Mid: uid, Name: "RecoverHost"},
		PendingParts: []string{"part-001.mp4.part", "part-002.mp4.part"},
		Live: &library.LiveRecordingInfo{
			RoomID:    roomID,
			LiveSince: liveSince,
			StartedAt: now.Format(time.RFC3339),
			Quality:   10000,
			Codec:     "avc",
			Source:    "manual",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess := &recordSession{
		siteID:          string(site.Bilibili),
		sessionID:       sessionID,
		roomID:          roomID,
		uid:             uid,
		uname:           "RecoverHost",
		title:           "Active Recovery Failure Regression",
		itemDir:         itemDir,
		itemMeta:        saved,
		cancel:          cancel,
		doneCh:          make(chan struct{}),
		startedAt:       now,
		reportAt:        now,
		nextPart:        3,
		quality:         10000,
		qualityName:     "原画",
		codec:           "avc",
		streamTransport: string(site.LiveTransportHLSFMP4),
		slow:            newSlowDetector(),
	}
	mgr.mu.Lock()
	mgr.sessions[roomID] = sess
	mgr.mu.Unlock()

	recoverDone := make(chan struct{})
	var recoverTimedOut atomic.Bool
	mgr.wg.Add(1)
	mgr.runSessionLoop(ctx, sess, sessionDriver{
		siteID: site.Bilibili,
		unregister: func() {
			mgr.mu.Lock()
			delete(mgr.sessions, roomID)
			mgr.mu.Unlock()
		},
		saveCover: func(context.Context) error {
			// Launch orphan recovery concurrently right before runSessionLoop
			// reads sess.segments and starts recording part-003.
			go func() {
				defer close(recoverDone)
				mgr.RecoverOrphanParts()
			}()
			return nil
		},
		currentMeta: func() partStreamMeta {
			return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"}
		},
		updateStateMeta: func(partStreamMeta) {},
		recordPart: func(rctx context.Context, _ **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
			if err := beforeCreatePart(); err != nil {
				return 0, err
			}
			if err := os.WriteFile(partPath, partPayload, 0o600); err != nil {
				return 0, err
			}
			mgr.mu.Lock()
			sess.wroteMedia = true
			sess.selectionWroteMedia = true
			mgr.mu.Unlock()
			// Wait for RecoverOrphanParts while the session is still registered
			// so commitRecoveredPart deterministically takes the active-session path.
			select {
			case <-recoverDone:
			case <-time.After(5 * time.Second):
				recoverTimedOut.Store(true)
			case <-rctx.Done():
				recoverTimedOut.Store(true)
			}
			return int64(len(partPayload)), nil
		},
		reportStopError: func(context.Context, error, string) {},
		reconnect:       func(context.Context) (reconnectOutcome, error) { return reconnectEnded, nil },
		finalizeState: func(reason string, _ time.Time) RoomState {
			return RoomState{Site: string(site.Bilibili), RoomID: roomID, StopReason: reason, RecordItemDir: itemDir}
		},
		saveStateLocked: func(RoomState) {},
	})

	if recoverTimedOut.Load() {
		t.Fatal("RecoverOrphanParts deadlocked or timed out while committing failed orphan part into active session")
	}
	meta, ok, err := lib.GetItem(saved.ItemKey)
	if err != nil || !ok || meta.Live == nil {
		t.Fatalf("GetItem(%q): ok=%v err=%v", saved.ItemKey, ok, err)
	}
	if meta.Status != "partial" {
		t.Fatalf("expected partial status with failed orphan part preserved, got %q", meta.Status)
	}
	if len(meta.Live.Segments) != 2 || meta.Live.Segments[0].File != "part-001.mp4" || meta.Live.Segments[1].File != "part-003.mp4" {
		t.Fatalf("expected finalized [part-001.mp4 part-003.mp4], got %+v", meta.Live.Segments)
	}
	if len(meta.PendingParts) != 1 || meta.PendingParts[0] != "part-002.mp4.part" {
		t.Fatalf("expected corrupt part-002.mp4.part retained in PendingParts, got %v", meta.PendingParts)
	}
	if !hasConvertFailedIncident(meta.Live.Incidents, "part-002.mp4.part") {
		t.Fatalf("expected convert_failed incident for part-002.mp4.part, got %+v", meta.Live.Incidents)
	}
}
