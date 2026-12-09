package live

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func TestRecoverOrphanPartsSweepsStaleConvertTemps(t *testing.T) {
	t.Run("IdleCompletedAndPartialDirsRemoved", func(t *testing.T) {
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		initBytes, fragBytes := splitSyntheticHLSInitAndFrag(t)

		var logMu sync.Mutex
		var logs []string
		mgr.SetLogFunc(func(level, msg string) {
			logMu.Lock()
			logs = append(logs, level+": "+msg)
			logMu.Unlock()
		})

		// 1. Completed live item (status="complete", PendingParts=[]) with a stale .trace-live-*.part.
		completedDir := filepath.Join(lib.CacheDir(), "douyin", "author_done", "lives", "790001")
		if err := os.MkdirAll(completedDir, 0o700); err != nil {
			t.Fatal(err)
		}
		partSrc := filepath.Join(t.TempDir(), "seed-part-001.mp4.part")
		if err := os.WriteFile(partSrc, append(append([]byte(nil), initBytes...), fragBytes...), 0o600); err != nil {
			t.Fatal(err)
		}
		finalMP4 := filepath.Join(completedDir, "part-001.mp4")
		summary, err := finalizeLivePart(context.Background(), partSrc, finalMP4)
		if err != nil {
			t.Fatalf("finalizeLivePart seed: %v", err)
		}
		userNote := filepath.Join(completedDir, "notes.txt")
		if err := os.WriteFile(userNote, []byte("keep-me"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleCompleted := filepath.Join(completedDir, ".trace-live-12345.part")
		if err := os.WriteFile(staleCompleted, make([]byte, 2048), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveLiveItem(completedDir, library.ItemMetadata{
			Version: 1,
			Site:    "douyin",
			Kind:    "live",
			ID:      "live:790001",
			Status:  "complete",
			Title:   "Completed Live",
			Media: []library.MediaFile{{
				Role:     "live_segment",
				Path:     "part-001.mp4",
				Bytes:    summary.FileBytes,
				SHA256:   summary.SHA256,
				Duration: roundedLiveDurationSec(summary.DurationSec),
			}},
			Live: &library.LiveRecordingInfo{
				RoomIDStr:  "790001",
				StopReason: "ended",
				Segments: []library.LiveSegmentInfo{{
					File:        "part-001.mp4",
					Bytes:       summary.FileBytes,
					SHA256:      summary.SHA256,
					DurationSec: summary.DurationSec,
				}},
			},
		}); err != nil {
			t.Fatalf("SaveLiveItem completed: %v", err)
		}

		// 2. Partial live item (status="partial", PendingParts=[]) with a stale .trace-live-*.part.
		partialDir := filepath.Join(lib.CacheDir(), "bilibili", "90002", "lives", "790002-1000")
		if err := os.MkdirAll(partialDir, 0o700); err != nil {
			t.Fatal(err)
		}
		stalePartial := filepath.Join(partialDir, ".trace-live-67890.part")
		if err := os.WriteFile(stalePartial, make([]byte, 1024), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveLiveItem(partialDir, library.ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "live",
			ID:      "live:790002:1000",
			Status:  "partial",
			Title:   "Partial Live",
			Missing: []library.MissingRecord{{Item: "recording", Reason: "录制提前结束 (stream_timeout)"}},
			Live: &library.LiveRecordingInfo{
				RoomID:     790002,
				LiveSince:  1000,
				StopReason: "stream_timeout",
			},
		}); err != nil {
			t.Fatalf("SaveLiveItem partial: %v", err)
		}

		mgr.RecoverOrphanParts()

		if _, err := os.Lstat(staleCompleted); !os.IsNotExist(err) {
			t.Fatalf("expected stale temp in completed itemDir removed, stat err=%v", err)
		}
		if _, err := os.Lstat(stalePartial); !os.IsNotExist(err) {
			t.Fatalf("expected stale temp in partial itemDir removed, stat err=%v", err)
		}
		if _, err := os.Stat(finalMP4); err != nil {
			t.Fatalf("expected real part-001.mp4 untouched: %v", err)
		}
		if got, err := os.ReadFile(userNote); err != nil || string(got) != "keep-me" {
			t.Fatalf("expected unrelated user file untouched: got=%q err=%v", string(got), err)
		}

		logMu.Lock()
		allLogs := strings.Join(logs, "\n")
		logMu.Unlock()
		if !strings.Contains(allLogs, "live recover cleaned_stale_temp: site=douyin room=790001 file=.trace-live-12345.part bytes=2048") {
			t.Fatalf("missing sanitized cleaned_stale_temp log for completed item:\n%s", allLogs)
		}
		if !strings.Contains(allLogs, "live recover cleaned_stale_temp: site=bilibili room=790002 file=.trace-live-67890.part bytes=1024") {
			t.Fatalf("missing sanitized cleaned_stale_temp log for partial item:\n%s", allLogs)
		}
		if strings.Contains(allLogs, lib.CacheDir()) {
			t.Fatalf("cleaned_stale_temp log leaked local cache path:\n%s", allLogs)
		}
	})

	t.Run("ActiveSessionAndActiveConversionDirsUntouched", func(t *testing.T) {
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		initBytes, fragBytes := splitSyntheticHLSInitAndFrag(t)

		// 1. Item dir with an active recording session.
		activeDir := filepath.Join(lib.CacheDir(), "bilibili", "90003", "lives", "790003-1000")
		if err := os.MkdirAll(activeDir, 0o700); err != nil {
			t.Fatal(err)
		}
		activeTemp := filepath.Join(activeDir, ".trace-live-active-sess.part")
		if err := os.WriteFile(activeTemp, []byte("in-use-by-session"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveLiveItem(activeDir, library.ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "live",
			ID:      "live:790003:1000",
			Status:  "recording",
			Title:   "Active Session Live",
			Live:    &library.LiveRecordingInfo{RoomID: 790003, LiveSince: 1000},
		}); err != nil {
			t.Fatalf("SaveLiveItem active: %v", err)
		}
		mgr.mu.Lock()
		mgr.sessions[790003] = &recordSession{
			siteID:  string(site.Bilibili),
			roomID:  790003,
			itemDir: activeDir,
		}
		mgr.mu.Unlock()
		t.Cleanup(func() {
			mgr.mu.Lock()
			delete(mgr.sessions, 790003)
			mgr.mu.Unlock()
		})

		// 2. Item dir with NO active session in m.sessions, but an active finalizeLivePart conversion.
		convDir := filepath.Join(lib.CacheDir(), "douyin", "author_conv", "lives", "790004")
		if err := os.MkdirAll(convDir, 0o700); err != nil {
			t.Fatal(err)
		}
		convPartPath := filepath.Join(convDir, "part-001.mp4.part")
		if err := os.WriteFile(convPartPath, append(append([]byte(nil), initBytes...), fragBytes...), 0o600); err != nil {
			t.Fatal(err)
		}
		convSaved, err := lib.SaveLiveItem(convDir, library.ItemMetadata{
			Version: 1,
			Site:    "douyin",
			Kind:    "live",
			ID:      "live:790004",
			Status:  "complete",
			Title:   "Converting Live",
			Live:    &library.LiveRecordingInfo{RoomIDStr: "790004", StopReason: "ended"},
		})
		if err != nil {
			t.Fatalf("SaveLiveItem converting: %v", err)
		}

		origConvert := convertPart
		convStarted := make(chan struct{})
		releaseConv := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseConv) }) }
		t.Cleanup(func() {
			release()
			convertPart = origConvert
		})

		inFlightTemp := filepath.Join(convDir, ".trace-live-in-flight.part")
		convertPart = func(ctx context.Context, partPath, finalPath string) (download.MuxTrackSummary, error) {
			if cleanLiveDirKey(filepath.Dir(finalPath)) == cleanLiveDirKey(convDir) {
				if err := os.WriteFile(inFlightTemp, []byte("active-defrag-output"), 0o600); err != nil {
					return download.MuxTrackSummary{}, err
				}
				close(convStarted)
				<-releaseConv
				_ = os.Remove(inFlightTemp)
			}
			return origConvert(ctx, partPath, finalPath)
		}

		convSess := &recordSession{
			siteID:    string(site.Douyin),
			roomIDStr: "790004",
			itemDir:   convDir,
			itemMeta:  convSaved,
		}
		finishDone := make(chan error, 1)
		go func() {
			finishDone <- mgr.finishPart(convSess, partJob{
				path:    convPartPath,
				partRel: "part-001.mp4",
				pending: "part-001.mp4.part",
				codec:   "avc",
			})
		}()

		select {
		case <-convStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for active conversion to start")
		}

		if barrierRelease, barrierErr := mgr.AcquireIdleBarrier(); barrierErr == nil {
			barrierRelease()
			t.Fatal("expected AcquireIdleBarrier to reject while conversion is active")
		}

		// Sweep while both active session and active conversion are running.
		mgr.RecoverOrphanParts()

		if _, err := os.Lstat(activeTemp); err != nil {
			t.Fatalf("active session temp file must NOT be removed: %v", err)
		}
		if _, err := os.Lstat(inFlightTemp); err != nil {
			t.Fatalf("active conversion temp file must NOT be removed: %v", err)
		}

		release()
		select {
		case fErr := <-finishDone:
			if fErr != nil {
				t.Fatalf("finishPart failed: %v", fErr)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for finishPart to complete")
		}

		// After conversion finishes, convertingDirs refcount must drop to 0 so future stale temps ARE swept.
		postStale := filepath.Join(convDir, ".trace-live-post-crash.part")
		if err := os.WriteFile(postStale, []byte("post-crash-stale"), 0o600); err != nil {
			t.Fatal(err)
		}
		mgr.RecoverOrphanParts()
		if _, err := os.Lstat(postStale); !os.IsNotExist(err) {
			t.Fatalf("expected stale temp removed after conversion refcount released, err=%v", err)
		}
	})

	t.Run("SymlinkJunctionAndDirTempNamesRejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			want bool
		}{
			{".trace-live-12345.part", true},
			{".trace-live-a.part", true},
			{".trace-live-.part", false},
			{".trace-live-12345.tmp", false},
			{"part-001.mp4.part", false},
			{"../.trace-live-12345.part", false},
		} {
			if got := isStaleLiveConvertTempName(tc.name); got != tc.want {
				t.Fatalf("isStaleLiveConvertTempName(%q) = %v, want %v", tc.name, got, tc.want)
			}
		}

		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		itemDir := filepath.Join(lib.CacheDir(), "bilibili", "90005", "lives", "790005-1000")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := lib.SaveLiveItem(itemDir, library.ItemMetadata{
			Version: 1,
			Site:    "bilibili",
			Kind:    "live",
			ID:      "live:790005:1000",
			Status:  "complete",
			Title:   "Symlink Guard Live",
			Live:    &library.LiveRecordingInfo{RoomID: 790005, LiveSince: 1000, StopReason: "ended"},
		}); err != nil {
			t.Fatalf("SaveLiveItem: %v", err)
		}

		outsideDir := t.TempDir()
		outsideFile := filepath.Join(outsideDir, "important.dat")
		if err := os.WriteFile(outsideFile, []byte("precious"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Directory matching pattern must be untouched.
		subDir := filepath.Join(itemDir, ".trace-live-dir.part")
		if err := os.MkdirAll(subDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Real regular temp file in the same dir must still be cleaned.
		realTemp := filepath.Join(itemDir, ".trace-live-regular.part")
		if err := os.WriteFile(realTemp, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Symlinked .trace-live-*.part pointing outside itemDir.
		symTemp := filepath.Join(itemDir, ".trace-live-symlink.part")
		symCreated := false
		if err := os.Symlink(outsideFile, symTemp); err == nil {
			symCreated = true
		} else if runtime.GOOS != "windows" {
			t.Fatalf("os.Symlink failed on non-Windows: %v", err)
		}

		// Windows directory junction matching .trace-live-*.part.
		juncTemp := filepath.Join(itemDir, ".trace-live-junc.part")
		juncCreated := false
		if runtime.GOOS == "windows" {
			out, err := exec.Command("cmd", "/c", "mklink", "/J", juncTemp, outsideDir).CombinedOutput()
			if err == nil {
				juncCreated = true
				t.Cleanup(func() { _ = os.Remove(juncTemp) })
			} else {
				t.Logf("mklink /J unavailable: %v (%s)", err, strings.TrimSpace(string(out)))
			}
		}

		mgr.RecoverOrphanParts()

		if _, err := os.Lstat(realTemp); !os.IsNotExist(err) {
			t.Fatalf("expected regular stale temp removed, err=%v", err)
		}
		if _, err := os.Lstat(subDir); err != nil {
			t.Fatalf("directory named .trace-live-*.part must NOT be removed: %v", err)
		}
		if symCreated {
			if info, err := os.Lstat(symTemp); err != nil || info.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("symlinked .trace-live-*.part must be rejected and left untouched: info=%v err=%v", info, err)
			}
		}
		if juncCreated {
			if _, err := os.Lstat(juncTemp); err != nil {
				t.Fatalf("junction .trace-live-*.part must be rejected and left untouched: %v", err)
			}
		}
		if got, err := os.ReadFile(outsideFile); err != nil || string(got) != "precious" {
			t.Fatalf("outside target file was modified or removed: got=%q err=%v", string(got), err)
		}
	})
}

func newFreshLiveSession(t *testing.T, lib *library.Store, siteID site.ID, roomID string) *recordSession {
	t.Helper()
	dir := filepath.Join(lib.CacheDir(), string(siteID), "author_test", "lives", roomID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	meta, err := lib.SaveLiveItem(dir, library.ItemMetadata{
		Version: 1,
		Site:    string(siteID),
		Kind:    "live",
		ID:      "live:" + roomID,
		Status:  "recording",
		Title:   "Deferred Pending Test",
		Live:    &library.LiveRecordingInfo{RoomIDStr: roomID, LiveSince: 100},
	})
	if err != nil {
		t.Fatalf("SaveLiveItem fresh session: %v", err)
	}
	return &recordSession{
		siteID:    string(siteID),
		roomIDStr: roomID,
		itemDir:   dir,
		itemMeta:  meta,
		nextPart:  1,
		startedAt: time.Now(),
		doneCh:    make(chan struct{}),
	}
}

func TestDeferredPreConnectSaveSessionAndStrictOrdering(t *testing.T) {
	t.Run("FLVConnectTimeoutZeroSavesAndCleanPendingParts", func(t *testing.T) {
		origTimeout := flvConnectTimeout
		flvConnectTimeout = 60 * time.Millisecond
		t.Cleanup(func() { flvConnectTimeout = origTimeout })

		hangRelease := make(chan struct{})
		var releaseOnce sync.Once
		releaseHang := func() { releaseOnce.Do(func() { close(hangRelease) }) }
		t.Cleanup(releaseHang)

		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/live/hang.flv" {
				select {
				case <-r.Context().Done():
				case <-hangRelease:
				}
				return
			}
			http.NotFound(w, r)
		}))
		mgr.reconnectWait = 0

		sess := newFreshLiveSession(t, lib, site.Douyin, "890001")
		spec := site.DouyinLiveTransport("Mozilla/5.0 Test", true)

		var saveCalls atomic.Int32
		lib.OnSaved(func(library.ItemMetadata) {
			saveCalls.Add(1)
		})

		var (
			checkedInReconnect   atomic.Bool
			reconnectSaves       int32
			reconnectPending     []string
			diskPending          []string
			partExistedOnTimeout bool
		)
		partPathExpected := filepath.Join(sess.itemDir, "part-001.mp4.part")

		mgr.wg.Add(1)
		mgr.runSessionLoop(context.Background(), sess, sessionDriver{
			siteID:          site.Douyin,
			unregister:      func() {},
			saveCover:       func(context.Context) error { return nil },
			currentMeta:     func() partStreamMeta { return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"} },
			updateStateMeta: func(partStreamMeta) {},
			recordPart: func(ctx context.Context, flvConn **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
				return mgr.recordFLVPartWithCallback(ctx, sess, spec, []string{base + "/live/hang.flv"}, flvConn, partPath, beforeCreatePart)
			},
			reportStopError: func(context.Context, error, string) {},
			reconnect: func(context.Context) (reconnectOutcome, error) {
				checkedInReconnect.Store(true)
				reconnectSaves = saveCalls.Load()
				mgr.mu.Lock()
				reconnectPending = slices.Clone(sess.itemMeta.PendingParts)
				mgr.mu.Unlock()
				if loaded, ok, err := lib.GetItem(sess.itemMeta.ItemKey); err == nil && ok {
					diskPending = slices.Clone(loaded.PendingParts)
				}
				if _, err := os.Lstat(partPathExpected); err == nil {
					partExistedOnTimeout = true
				}
				return reconnectEnded, nil
			},
			finalizeState:   func(string, time.Time) RoomState { return RoomState{} },
			saveStateLocked: func(RoomState) {},
		})
		releaseHang()

		if !checkedInReconnect.Load() {
			t.Fatal("expected FLV connect timeout to reach reconnect handler")
		}
		if reconnectSaves != 0 {
			t.Fatalf("expected 0 SaveLiveItem calls on FLV connect timeout (n==0), got %d", reconnectSaves)
		}
		if len(reconnectPending) != 0 || len(diskPending) != 0 {
			t.Fatalf("expected clean PendingParts after connect timeout, mem=%v disk=%v", reconnectPending, diskPending)
		}
		if partExistedOnTimeout {
			t.Fatal("expected no .part file created on FLV connect timeout")
		}
	})

	t.Run("FLVConnectSuccessPersistsPendingStrictlyBeforePartCreation", func(t *testing.T) {
		flvBytes := buildSyntheticFLVBytes(t, "avc", 45)
		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/live/ok.flv" {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "video/x-flv")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(flvBytes)
		}))
		mgr.reconnectWait = 0

		sess := newFreshLiveSession(t, lib, site.Douyin, "890002")
		spec := site.DouyinLiveTransport("Mozilla/5.0 Test", true)
		partPathExpected := filepath.Join(sess.itemDir, "part-001.mp4.part")

		var (
			sawPendingSave atomic.Bool
			partExistedAt  atomic.Bool
			ownedAtSave    atomic.Bool
		)
		lib.OnSaved(func(meta library.ItemMetadata) {
			if !sawPendingSave.Load() && slices.Contains(meta.PendingParts, "part-001.mp4.part") {
				if _, err := os.Lstat(partPathExpected); err == nil {
					partExistedAt.Store(true)
				}
				mgr.mu.Lock()
				owned := sess.isPartOwnedLocked("part-001.mp4.part")
				mgr.mu.Unlock()
				ownedAtSave.Store(owned)
				sawPendingSave.Store(true)
			}
		})

		mgr.wg.Add(1)
		mgr.runSessionLoop(context.Background(), sess, sessionDriver{
			siteID:          site.Douyin,
			unregister:      func() {},
			saveCover:       func(context.Context) error { return nil },
			currentMeta:     func() partStreamMeta { return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"} },
			updateStateMeta: func(partStreamMeta) {},
			recordPart: func(ctx context.Context, flvConn **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
				return mgr.recordFLVPartWithCallback(ctx, sess, spec, []string{base + "/live/ok.flv"}, flvConn, partPath, beforeCreatePart)
			},
			reportStopError: func(context.Context, error, string) {},
			reconnect:       func(context.Context) (reconnectOutcome, error) { return reconnectEnded, nil },
			finalizeState:   func(string, time.Time) RoomState { return RoomState{} },
			saveStateLocked: func(RoomState) {},
		})

		if !sawPendingSave.Load() {
			t.Fatal("expected SaveLiveItem with PendingParts=[part-001.mp4.part] on successful FLV connect")
		}
		if partExistedAt.Load() {
			t.Fatal("PendingParts must be persisted strictly BEFORE os.OpenFile creates .part on disk")
		}
		if !ownedAtSave.Load() {
			t.Fatal("expected sess.ownedParts to track part-001.mp4.part before SaveLiveItem committed")
		}
		got, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
		if err != nil || !ok {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if len(got.PendingParts) != 0 || len(got.Media) != 1 || got.Media[0].Path != "part-001.mp4" {
			t.Fatalf("expected finalized part-001.mp4 with clean PendingParts, got pending=%v media=%+v", got.PendingParts, got.Media)
		}
	})

	t.Run("HLSConnectFailureZeroSavesAndSuccessPersistsBeforePartCreation", func(t *testing.T) {
		initBytes, fragBytes := splitSyntheticHLSInitAndFrag(t)
		var attempt atomic.Int32
		mgr, lib, base := regressionRecorder(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/hls/fail.m3u8":
				http.Error(w, "upstream down", http.StatusServiceUnavailable)
			case "/hls/ok.m3u8":
				_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:1\n#EXT-X-MAP:URI=\"/hls/init.mp4\"\n#EXTINF:1.0,\n/hls/seg1.m4s\n#EXT-X-ENDLIST\n"))
			case "/hls/init.mp4":
				_, _ = w.Write(initBytes)
			case "/hls/seg1.m4s":
				_, _ = w.Write(fragBytes)
			default:
				http.NotFound(w, r)
			}
		}))
		mgr.reconnectWait = 0

		sess := newFreshLiveSession(t, lib, site.Bilibili, "890003")
		partPathExpected := filepath.Join(sess.itemDir, "part-001.mp4.part")

		var (
			saveCalls       atomic.Int32
			savesOnFail     int32
			sawPendingSave  atomic.Bool
			partExistedAt   atomic.Bool
			checkedFailPath atomic.Bool
		)
		lib.OnSaved(func(meta library.ItemMetadata) {
			saveCalls.Add(1)
			if !sawPendingSave.Load() && slices.Contains(meta.PendingParts, "part-001.mp4.part") {
				if _, err := os.Lstat(partPathExpected); err == nil {
					partExistedAt.Store(true)
				}
				sawPendingSave.Store(true)
			}
		})

		mgr.wg.Add(1)
		mgr.runSessionLoop(context.Background(), sess, sessionDriver{
			siteID:          site.Bilibili,
			unregister:      func() {},
			saveCover:       func(context.Context) error { return nil },
			currentMeta:     func() partStreamMeta { return partStreamMeta{codec: "avc", quality: 10000, qualityName: "原画"} },
			updateStateMeta: func(partStreamMeta) {},
			recordPart: func(ctx context.Context, _ **activeFLVConn, partPath string, beforeCreatePart func() error) (int64, error) {
				u := base + "/hls/fail.m3u8"
				if attempt.Add(1) >= 2 {
					u = base + "/hls/ok.m3u8"
				}
				return mgr.recordHLSSegmentWithCallback(ctx, sess, []string{u}, partPath, true, beforeCreatePart)
			},
			reportStopError: func(context.Context, error, string) {},
			reconnect: func(context.Context) (reconnectOutcome, error) {
				if !checkedFailPath.Swap(true) {
					savesOnFail = saveCalls.Load()
					return reconnectOK, nil
				}
				return reconnectEnded, nil
			},
			finalizeState:   func(string, time.Time) RoomState { return RoomState{} },
			saveStateLocked: func(RoomState) {},
		})

		if savesOnFail != 0 {
			t.Fatalf("expected 0 SaveLiveItem calls on HLS playlist 503 failure, got %d", savesOnFail)
		}
		if !sawPendingSave.Load() {
			t.Fatal("expected SaveLiveItem with PendingParts=[part-001.mp4.part] after HLS playlist succeeded")
		}
		if partExistedAt.Load() {
			t.Fatal("expected HLS PendingParts persisted strictly BEFORE .part creation on disk")
		}
	})
}

func TestStagedCheckpointThrottlingAndImmediateForceCP(t *testing.T) {
	t.Parallel()

	waitCompleted := func(t *testing.T, counter *atomic.Int64, want int64) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if counter.Load() >= want {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for completedChunks=%d (got %d)", want, counter.Load())
	}

	t.Run("FLVStagedPartWriter", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		clock := newFakeAdvanceClock(time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC))
		mgr.SetNowFunc(clock.Now)
		mgr.checkpointInterval = 5 * time.Second
		mgr.stagedCheckpointInterval = 15 * time.Second
		mgr.stagedBusyCheckpointInterval = 30 * time.Second
		mgr.diskCheckInterval = 10 * time.Minute

		sess := regressionLiveSession(t, lib)
		var cpCalls atomic.Int32
		lib.OnSaved(func(library.ItemMetadata) {
			cpCalls.Add(1)
		})

		var syncCalls atomic.Int32
		syncFn := func(target PartTarget) error {
			syncCalls.Add(1)
			return target.Sync()
		}

		stagedPath := filepath.Join(t.TempDir(), "part-001.mp4.part")
		f, err := os.OpenFile(stagedPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		cpInt, stagedInt, busyInt := mgr.stagedCheckpointIntervals()
		w := newFLVPartWriter(mgr, sess, f, stagedPath, "part-001.mp4.part", site.Douyin, true, cpInt, stagedInt, busyInt, 10*time.Minute, defaultFLVWriteQueueMaxBytes, syncFn)

		var chunks int64
		push := func(dur float64, force bool) {
			t.Helper()
			if _, err := w.Write([]byte("0123456789abcdef")); err != nil {
				t.Fatalf("Write: %v", err)
			}
			if err := w.EnqueueCheckpoint(context.Background(), dur, "avc", force); err != nil {
				t.Fatalf("EnqueueCheckpoint: %v", err)
			}
			chunks++
			waitCompleted(t, &w.completedChunks, chunks)
		}

		// t=0s: first fragment -> immediate SSD sync + immediate HDD item.json checkpoint.
		push(1.0, false)
		if syncCalls.Load() != 1 || cpCalls.Load() != 1 {
			t.Fatalf("t=0s first fragment: got sync=%d cp=%d, want 1, 1", syncCalls.Load(), cpCalls.Load())
		}

		// t=5s and t=10s: SSD sync at 5s cadence, HDD item.json checkpoint throttled (< 15s).
		clock.Advance(5 * time.Second)
		push(6.0, false)
		if syncCalls.Load() != 2 || cpCalls.Load() != 1 {
			t.Fatalf("t=5s staged routine: got sync=%d cp=%d, want 2, 1", syncCalls.Load(), cpCalls.Load())
		}
		clock.Advance(5 * time.Second)
		push(11.0, false)
		if syncCalls.Load() != 3 || cpCalls.Load() != 1 {
			t.Fatalf("t=10s staged routine: got sync=%d cp=%d, want 3, 1", syncCalls.Load(), cpCalls.Load())
		}

		// t=15s: routine HDD checkpoint fires at 15s.
		clock.Advance(5 * time.Second)
		push(16.0, false)
		if syncCalls.Load() != 4 || cpCalls.Load() != 2 {
			t.Fatalf("t=15s staged routine: got sync=%d cp=%d, want 4, 2", syncCalls.Load(), cpCalls.Load())
		}

		// Hold bgConvertSem to simulate an active multi-GB conversion streaming to HDD.
		releaseSlot, err := mgr.acquireBgConvertSlot(context.Background())
		if err != nil {
			t.Fatalf("acquireBgConvertSlot: %v", err)
		}
		defer releaseSlot()

		// t=20s..40s (+5s..+25s since t=15s): SSD sync every 5s, HDD checkpoint throttled to 30s!
		for step := 1; step <= 5; step++ {
			clock.Advance(5 * time.Second)
			push(16.0+float64(step*5), false)
			wantSync := int32(4 + step)
			if syncCalls.Load() != wantSync || cpCalls.Load() != 2 {
				t.Fatalf("busy bgConvertSem +%ds: got sync=%d cp=%d, want %d, 2", step*5, syncCalls.Load(), cpCalls.Load(), wantSync)
			}
		}

		// t=45s (+30s since t=15s): HDD checkpoint fires under busy bgConvertSem.
		clock.Advance(5 * time.Second)
		push(46.0, false)
		if syncCalls.Load() != 10 || cpCalls.Load() != 3 {
			t.Fatalf("busy bgConvertSem +30s: got sync=%d cp=%d, want 10, 3", syncCalls.Load(), cpCalls.Load())
		}

		// t=46s (+1s, bgConvertSem still busy): incident/codec forceCP persists IMMEDIATELY!
		clock.Advance(1 * time.Second)
		push(47.0, true)
		if syncCalls.Load() != 11 || cpCalls.Load() != 4 {
			t.Fatalf("forceCP while busy: got sync=%d cp=%d, want 11, 4", syncCalls.Load(), cpCalls.Load())
		}

		// t=47s (+1s): routine fragment buffered, then CloseAndWait persists final checkpoint IMMEDIATELY!
		clock.Advance(1 * time.Second)
		push(48.0, false)
		if syncCalls.Load() != 11 || cpCalls.Load() != 4 {
			t.Fatalf("t=47s before close: got sync=%d cp=%d, want 11, 4", syncCalls.Load(), cpCalls.Load())
		}
		written, closeErr := w.CloseAndWait()
		if closeErr != nil {
			t.Fatalf("CloseAndWait: %v", closeErr)
		}
		if syncCalls.Load() != 12 || cpCalls.Load() != 5 {
			t.Fatalf("on part close: got sync=%d cp=%d, want 12, 5", syncCalls.Load(), cpCalls.Load())
		}
		got, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
		if err != nil || !ok || got.Live == nil || got.Live.PendingBytes != written {
			t.Fatalf("expected final checkpoint PendingBytes=%d, got ok=%v err=%v live=%+v", written, ok, err, got.Live)
		}
	})

	t.Run("HLSStagedPartWriter", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		clock := newFakeAdvanceClock(time.Date(2026, 12, 9, 11, 0, 0, 0, time.UTC))
		mgr.SetNowFunc(clock.Now)
		mgr.checkpointInterval = 5 * time.Second
		mgr.stagedCheckpointInterval = 15 * time.Second
		mgr.stagedBusyCheckpointInterval = 30 * time.Second
		mgr.diskCheckInterval = 10 * time.Minute

		sess := regressionLiveSession(t, lib)
		var cpCalls atomic.Int32
		lib.OnSaved(func(library.ItemMetadata) {
			cpCalls.Add(1)
		})

		var syncCalls atomic.Int32
		syncFn := func(target PartTarget) error {
			syncCalls.Add(1)
			return target.Sync()
		}

		stagedPath := filepath.Join(t.TempDir(), "part-001.mp4.part")
		f, err := os.OpenFile(stagedPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		cpInt, stagedInt, busyInt := mgr.stagedCheckpointIntervals()
		w := newHLSPartWriter(mgr, sess, f, "part-001.mp4.part", site.Bilibili, true, cpInt, stagedInt, busyInt, 10*time.Minute, defaultHLSWriteQueueMaxBytes, syncFn)

		var seq int64
		push := func(force bool) {
			t.Helper()
			seq++
			if err := w.Enqueue(context.Background(), hlsWriteItem{
				fragment:        []byte("0123456789abcdef"),
				seq:             seq,
				hasSeq:          true,
				seqAt:           clock.Now(),
				segDur:          1.0,
				forceCheckpoint: force,
			}); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			waitCompleted(t, &w.completedChunks, seq)
		}

		// t=0s: first fragment -> immediate sync + checkpoint.
		push(false)
		if syncCalls.Load() != 1 || cpCalls.Load() != 1 {
			t.Fatalf("HLS t=0s: got sync=%d cp=%d, want 1, 1", syncCalls.Load(), cpCalls.Load())
		}
		// t=5s, 10s: SSD sync at 5s, HDD checkpoint throttled.
		clock.Advance(5 * time.Second)
		push(false)
		clock.Advance(5 * time.Second)
		push(false)
		if syncCalls.Load() != 3 || cpCalls.Load() != 1 {
			t.Fatalf("HLS t=10s: got sync=%d cp=%d, want 3, 1", syncCalls.Load(), cpCalls.Load())
		}
		// t=15s: HDD checkpoint fires.
		clock.Advance(5 * time.Second)
		push(false)
		if syncCalls.Load() != 4 || cpCalls.Load() != 2 {
			t.Fatalf("HLS t=15s: got sync=%d cp=%d, want 4, 2", syncCalls.Load(), cpCalls.Load())
		}

		// Active bgConvertSem stretches routine HDD checkpoint to 30s.
		releaseSlot, err := mgr.acquireBgConvertSlot(context.Background())
		if err != nil {
			t.Fatalf("acquireBgConvertSlot: %v", err)
		}
		defer releaseSlot()

		for step := 1; step <= 5; step++ {
			clock.Advance(5 * time.Second)
			push(false)
		}
		if syncCalls.Load() != 9 || cpCalls.Load() != 2 {
			t.Fatalf("HLS busy +25s: got sync=%d cp=%d, want 9, 2", syncCalls.Load(), cpCalls.Load())
		}
		clock.Advance(5 * time.Second)
		push(false)
		if syncCalls.Load() != 10 || cpCalls.Load() != 3 {
			t.Fatalf("HLS busy +30s: got sync=%d cp=%d, want 10, 3", syncCalls.Load(), cpCalls.Load())
		}

		// Incident forceCP persists immediately even while bgConvertSem is busy.
		clock.Advance(1 * time.Second)
		push(true)
		if syncCalls.Load() != 11 || cpCalls.Load() != 4 {
			t.Fatalf("HLS forceCP: got sync=%d cp=%d, want 11, 4", syncCalls.Load(), cpCalls.Load())
		}

		// Routine segment + part close flushes final checkpoint immediately.
		clock.Advance(1 * time.Second)
		push(false)
		written, closeErr := w.CloseAndWait()
		if closeErr != nil {
			t.Fatalf("HLS CloseAndWait: %v", closeErr)
		}
		if syncCalls.Load() != 12 || cpCalls.Load() != 5 {
			t.Fatalf("HLS part close: got sync=%d cp=%d, want 12, 5", syncCalls.Load(), cpCalls.Load())
		}
		got, ok, err := lib.GetItem(sess.itemMeta.ItemKey)
		if err != nil || !ok || got.Live == nil || got.Live.PendingBytes != written || got.Live.LastSequence != seq {
			t.Fatalf("expected final HLS checkpoint PendingBytes=%d seq=%d, got ok=%v err=%v live=%+v", written, seq, ok, err, got.Live)
		}
	})

	t.Run("NonStagedPartWriterKeeps5sCadence", func(t *testing.T) {
		t.Parallel()
		mgr, lib, _ := regressionRecorder(t, http.NotFoundHandler())
		clock := newFakeAdvanceClock(time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC))
		mgr.SetNowFunc(clock.Now)
		mgr.checkpointInterval = 5 * time.Second
		mgr.stagedCheckpointInterval = 15 * time.Second
		mgr.stagedBusyCheckpointInterval = 30 * time.Second

		sess := regressionLiveSession(t, lib)
		var cpCalls atomic.Int32
		lib.OnSaved(func(library.ItemMetadata) {
			cpCalls.Add(1)
		})

		directPath := filepath.Join(sess.itemDir, "part-001.mp4.part")
		f, err := os.OpenFile(directPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		cpInt, stagedInt, busyInt := mgr.stagedCheckpointIntervals()
		w := newFLVPartWriter(mgr, sess, f, directPath, "part-001.mp4.part", site.Douyin, false, cpInt, stagedInt, busyInt, 10*time.Minute, defaultFLVWriteQueueMaxBytes, nil)

		_, _ = w.Write([]byte("0123456789abcdef"))
		_ = w.EnqueueCheckpoint(context.Background(), 1.0, "avc", false)
		waitCompleted(t, &w.completedChunks, 1)
		if cpCalls.Load() != 1 {
			t.Fatalf("non-staged t=0s: got cp=%d, want 1", cpCalls.Load())
		}
		clock.Advance(5 * time.Second)
		_, _ = w.Write([]byte("0123456789abcdef"))
		_ = w.EnqueueCheckpoint(context.Background(), 6.0, "avc", false)
		waitCompleted(t, &w.completedChunks, 2)
		if cpCalls.Load() != 2 {
			t.Fatalf("non-staged t=5s: got cp=%d, want 2", cpCalls.Load())
		}
		if _, err := w.CloseAndWait(); err != nil {
			t.Fatalf("CloseAndWait: %v", err)
		}
	})
}

type errAfterBytesReader struct {
	data []byte
	pos  int
	err  error
}

func (r *errAfterBytesReader) Read(p []byte) (int, error) {
	if r.pos < len(r.data) {
		n := copy(p, r.data[r.pos:])
		r.pos += n
		return n, nil
	}
	return 0, r.err
}

func buildValidMinimalFLVStream(tagCount int) []byte {
	var buf bytes.Buffer
	// 9-byte FLV header (version 1, audio+video, offset 9) + PreviousTagSize0 (0).
	buf.Write([]byte{'F', 'L', 'V', 1, 0x05, 0, 0, 0, 9, 0, 0, 0, 0})
	for i := 0; i < tagCount; i++ {
		payload := []byte{0x01, 0x02}
		var hdr [11]byte
		hdr[0] = flvTagTypeScript
		hdr[3] = byte(len(payload))
		buf.Write(hdr[:])
		buf.Write(payload)
		var prev [4]byte
		binary.BigEndian.PutUint32(prev[:], uint32(11+len(payload)))
		buf.Write(prev[:])
	}
	return buf.Bytes()
}

func TestFLVReaderUnexpectedEOFAtTagBoundaryAndPartialHeader(t *testing.T) {
	t.Parallel()

	t.Run("UnexpectedEOFAtZeroBytesTagBoundary", func(t *testing.T) {
		t.Parallel()
		stream := buildValidMinimalFLVStream(1)
		fr := NewFLVReader(&errAfterBytesReader{data: stream, err: io.ErrUnexpectedEOF})
		if _, err := fr.NextTag(); err != nil {
			t.Fatalf("first tag failed: %v", err)
		}
		_, err := fr.NextTag()
		if !errors.Is(err, ErrFLVTruncated) {
			t.Fatalf("expected ErrFLVTruncated, got %v", err)
		}
		if !strings.Contains(err.Error(), "流在标签边界异常中断") {
			t.Fatalf("expected boundary interruption text, got %q", err.Error())
		}
		if strings.Contains(err.Error(), "仅读到 0 字节") {
			t.Fatalf("unexpected awkward 0-byte header text: %q", err.Error())
		}
	})

	t.Run("PartialHeaderKeepsByteCountMessage", func(t *testing.T) {
		t.Parallel()
		stream := append(buildValidMinimalFLVStream(1), 0x09, 0x00, 0x00, 0x10)
		fr := NewFLVReader(&errAfterBytesReader{data: stream, err: io.ErrUnexpectedEOF})
		if _, err := fr.NextTag(); err != nil {
			t.Fatalf("first tag failed: %v", err)
		}
		_, err := fr.NextTag()
		if !errors.Is(err, ErrFLVTruncated) {
			t.Fatalf("expected ErrFLVTruncated, got %v", err)
		}
		if !strings.Contains(err.Error(), "标签头仅读到 4 字节") {
			t.Fatalf("expected partial header byte count message, got %q", err.Error())
		}
	})

	t.Run("CleanEOFAtTagBoundaryReturnsEOF", func(t *testing.T) {
		t.Parallel()
		stream := buildValidMinimalFLVStream(1)
		fr := NewFLVReader(&errAfterBytesReader{data: stream, err: io.EOF})
		if _, err := fr.NextTag(); err != nil {
			t.Fatalf("first tag failed: %v", err)
		}
		_, err := fr.NextTag()
		if !errors.Is(err, io.EOF) {
			t.Fatalf("expected io.EOF, got %v", err)
		}
	})
}

func TestObserveFLVTransferSpeedSkipsZeroMediaDuration(t *testing.T) {
	t.Parallel()
	mgr := &Manager{}
	sess := &recordSession{
		siteID:          string(site.Douyin),
		roomIDStr:       "7400000000000099111",
		slow:            newSlowDetector(),
		nominalByteRate: 1_000_000, // 8 Mbps high nominal video bitrate
		itemMeta: library.ItemMetadata{
			Live: &library.LiveRecordingInfo{},
		},
	}
	base := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	// 40s of audio-only catchup samples with mediaDurationSec == 0 (or < 0) and low byte count
	// against a high nominalByteRate must be skipped and never trigger a false slow incident.
	for i := 0; i < 40; i++ {
		start := base.Add(time.Duration(i) * time.Second)
		end := start.Add(time.Second)
		dur := 0.0
		if i == 10 {
			dur = -0.05
		}
		mgr.observeFLVTransferSpeed(sess, start, end, 16_000, dur, "part-001.mp4.part")
	}
	if len(sess.incidents) != 0 {
		t.Fatalf("expected 0 slow incidents for mediaDurationSec<=0 audio catchup, got %+v", sess.incidents)
	}
	if !sess.slow.slowSince.IsZero() || sess.slow.activeIdx != -1 || sess.lastPartSawSlow {
		t.Fatalf("expected slow detector untouched on zero-duration samples, got %+v lastPartSawSlow=%v", sess.slow, sess.lastPartSawSlow)
	}

	// Genuine sustained slow positive mediaDurationSec still triggers a slow incident accurately.
	for i := 0; i < 35; i++ {
		start := base.Add(time.Duration(100+i) * time.Second)
		end := start.Add(time.Second)
		mgr.observeFLVTransferSpeed(sess, start, end, 200_000, 0.5, "part-001.mp4.part")
	}
	if len(sess.incidents) != 1 || sess.incidents[0].Kind != library.LiveIncidentSlow {
		t.Fatalf("expected 1 slow incident on genuine 0.5x lag, got %+v", sess.incidents)
	}
}
