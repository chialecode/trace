package download

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/site"
)

func TestDownloadRangeRefreshesOnZeroByteNetworkDeadMirror(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("synthetic-media-payload-"), 256)

	var deadHits atomic.Int32
	var deadHitsAfterRefresh atomic.Int32
	var refreshed atomic.Bool
	deadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadHits.Add(1)
		if refreshed.Load() {
			deadHitsAfterRefresh.Add(1)
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer deadSrv.Close()

	var healthyHits atomic.Int32
	healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		healthyHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "stream.m4s", time.Time{}, bytes.NewReader(payload))
	}))
	defer healthySrv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.backoffScale = time.Millisecond

	dir := t.TempDir()
	finalPath := filepath.Join(dir, "stream.m4s")
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "bilibili",
		Kind:     "video",
		TargetID: "BV1dead0001",
		ItemDir:  dir,
	})
	if err != nil {
		t.Fatal(err)
	}

	var refreshCalls atomic.Int32
	spec := mgr.transportRangeSpec(localhostTransport(site.Bilibili), "video", true)
	n, _, _, err := mgr.downloadRangeWithRefresh(
		context.Background(),
		spec,
		[]string{deadSrv.URL + "/stream.m4s?token=old"},
		finalPath,
		&task,
		func() ([]string, error) {
			refreshCalls.Add(1)
			refreshed.Store(true)
			// Return the dead mirror first and the healthy mirror second;
			// deprioritizeFailedHosts must move healthySrv ahead of deadSrv.
			return []string{
				deadSrv.URL + "/stream.m4s?token=fresh",
				healthySrv.URL + "/stream.m4s?token=fresh",
			}, nil
		},
	)
	if err != nil {
		t.Fatalf("downloadRangeWithRefresh failed: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("downloaded %d bytes, want %d", n, len(payload))
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1", got)
	}
	if got := deadHits.Load(); got != 5 {
		t.Fatalf("initial dead mirror retries = %d, want 5", got)
	}
	if got := deadHitsAfterRefresh.Load(); got != 0 {
		t.Fatalf("deadHitsAfterRefresh = %d, want 0 (failed host must be deprioritized)", got)
	}
	if got := healthyHits.Load(); got != 1 {
		t.Fatalf("healthyHits = %d, want 1", got)
	}
	gotBytes, err := os.ReadFile(finalPath)
	if err != nil || !bytes.Equal(gotBytes, payload) {
		t.Fatalf("final file content mismatch: err=%v len=%d", err, len(gotBytes))
	}
}

func TestDownloadRangeSkipsDuplicateAttemptOnIdentical404Refresh(t *testing.T) {
	t.Parallel()
	payload := []byte("synthetic-image-payload")
	var notFoundHits atomic.Int32
	var freshHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/missing.jpg":
			notFoundHits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/fresh.jpg":
			freshHits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeContent(w, r, "fresh.jpg", time.Time{}, bytes.NewReader(payload))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.backoffScale = time.Millisecond

	t.Run("IdenticalURLSkipped", func(t *testing.T) {
		notFoundHits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb404same",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		sameURL := srv.URL + "/missing.jpg"
		var refreshCalls atomic.Int32
		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "image", false)
		_, _, _, err = mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{sameURL},
			filepath.Join(dir, "01.jpg"),
			&task,
			func() ([]string, error) {
				refreshCalls.Add(1)
				return []string{sameURL}, nil
			},
		)
		if !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("err = %v, want ErrKindUnavailable", err)
		}
		if got := refreshCalls.Load(); got != 1 {
			t.Fatalf("refreshCalls = %d, want 1", got)
		}
		if got := notFoundHits.Load(); got != 1 {
			t.Fatalf("notFoundHits = %d, want 1 (identical 404 URL must not be requested twice)", got)
		}
	})

	t.Run("DistinctRefreshedURLRetriesAndSucceeds", func(t *testing.T) {
		notFoundHits.Store(0)
		freshHits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb404fresh",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "image", false)
		n, _, _, err := mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{srv.URL + "/missing.jpg"},
			filepath.Join(dir, "02.jpg"),
			&task,
			func() ([]string, error) {
				return []string{srv.URL + "/fresh.jpg"}, nil
			},
		)
		if err != nil {
			t.Fatalf("distinct refreshed URL failed: %v", err)
		}
		if n != int64(len(payload)) || notFoundHits.Load() != 1 || freshHits.Load() != 1 {
			t.Fatalf("unexpected counts: n=%d missing=%d fresh=%d", n, notFoundHits.Load(), freshHits.Load())
		}
	})
}

func TestDownloadRangeDoesNotRefreshAfterPartialNetworkProgress(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("A"), 4096)
	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		if n == 1 {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-1023/%d", len(payload)))
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(payload[:1024])
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.chunkSize = 1024
	mgr.backoffScale = time.Millisecond

	dir := t.TempDir()
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "bilibili",
		Kind:     "video",
		TargetID: "BV1part0001",
		ItemDir:  dir,
	})
	if err != nil {
		t.Fatal(err)
	}

	var refreshCalls atomic.Int32
	spec := mgr.transportRangeSpec(localhostTransport(site.Bilibili), "video", true)
	_, _, _, err = mgr.downloadRangeWithRefresh(
		context.Background(),
		spec,
		[]string{srv.URL + "/partial.m4s"},
		filepath.Join(dir, "partial.m4s"),
		&task,
		func() ([]string, error) {
			refreshCalls.Add(1)
			return []string{srv.URL + "/other.m4s"}, nil
		},
	)
	var np *networkPauseError
	if !errors.As(err, &np) {
		t.Fatalf("err = %v, want *networkPauseError", err)
	}
	if got := refreshCalls.Load(); got != 0 {
		t.Fatalf("refreshCalls = %d, want 0 after partial progress (>0 bytes)", got)
	}
}

func TestDownloadRangeZeroByteNetworkPreservesErrWhenRefreshUnavailable(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.backoffScale = time.Millisecond

	dir := t.TempDir()
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "douyin",
		Kind:     "video",
		TargetID: "7500000000009999",
		ItemDir:  dir,
	})
	if err != nil {
		t.Fatal(err)
	}

	spec := mgr.transportRangeSpec(localhostTransport(site.Douyin), "video", true)
	_, _, _, err = mgr.downloadRangeWithRefresh(
		context.Background(),
		spec,
		[]string{srv.URL + "/orig.mp4"},
		filepath.Join(dir, "orig.mp4"),
		&task,
		func() ([]string, error) {
			return nil, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: "refresh unavailable"}
		},
	)
	var np *networkPauseError
	if !errors.As(err, &np) {
		t.Fatalf("err = %v, want preserved *networkPauseError instead of refresh ErrKindUnavailable", err)
	}
}

func TestEnqueueSingleTaskSupersedesPriorFailedAndPartialRows(t *testing.T) {
	t.Parallel()
	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)

	itemDir := t.TempDir()
	// Pre-existing files on disk:
	// 1. Owned resumable checkpoint video.mp4.part -> MUST be preserved and claimable by the new task.
	// 2. Owned dropped temp staging file .trace-tmp.m4s.part -> MUST be cleaned up so it does not linger.
	// 3. Unowned user file personal-notes.part -> MUST never be touched (INV-09).
	resumablePart := filepath.Join(itemDir, "video.mp4.part")
	droppedTempPart := filepath.Join(itemDir, ".trace-tmp.m4s.part")
	unownedUserFile := filepath.Join(itemDir, "personal-notes.part")
	if err := os.WriteFile(resumablePart, []byte("partial-video-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(droppedTempPart, []byte("stale-temp-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unownedUserFile, []byte("keep-user-file"), 0o600); err != nil {
		t.Fatal(err)
	}

	failedFilesJSON, _ := json.Marshal([]TaskFileProgress{
		{Role: "video", Path: "video.mp4", Status: "downloading", DownloadedBytes: 19, TotalBytes: 100, Owned: true},
		{Role: "video", Path: ".trace-tmp.m4s", Status: "failed", DownloadedBytes: 16, TotalBytes: 100, Owned: true},
	})
	partialFilesJSON, _ := json.Marshal([]TaskFileProgress{
		{Role: "video", Path: "video.mp4", Status: "failed", DownloadedBytes: 19, TotalBytes: 100, Owned: true},
	})

	insertRow := func(id, siteID, kind, targetID, status, dir, filesRaw, updatedAt string) {
		t.Helper()
		_, err := mgr.db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, ?, ?, 'manual', ?, 0, 1, 'Synthetic Post', '', 0, '', '', '', '', 0,
				?, '', 'network', 'old error', '', 0, 0, 0, '', ?, ?, '[]', ?, ?, '')
		`, id, siteID, kind, targetID, status, dir, filesRaw, updatedAt, updatedAt)
		if err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
		_, err = mgr.db.Exec(`
			INSERT INTO task_attempts (task_id, attempt_time, file_path, offset_bytes, host, attempt_num, error_kind, http_status)
			VALUES (?, ?, 'video.mp4', 0, 'cdn.example.com', 1, 'network', 503)
		`, id, updatedAt)
		if err != nil {
			t.Fatalf("insert attempt %s: %v", id, err)
		}
	}

	const targetID = "1900000000000000001"
	insertRow("dl-old-partial", "x", "dynamic", targetID, "partial", itemDir, string(partialFilesJSON), "2026-12-01T10:00:00Z")
	insertRow("dl-old-failed", "x", "dynamic", targetID, "failed", itemDir, string(failedFilesJSON), "2026-12-02T10:00:00Z")
	// Completed row for same target and paused row for another target must remain untouched.
	insertRow("dl-keep-completed", "x", "dynamic", targetID, "completed", itemDir, "[]", "2026-11-30T10:00:00Z")
	insertRow("dl-keep-paused", "x", "dynamic", "1900000000000000002", "paused", "", "[]", "2026-12-02T11:00:00Z")

	created, err := mgr.enqueueSingleTask(Task{
		Site:     "x",
		Kind:     "dynamic",
		TargetID: targetID,
		Title:    "Synthetic Post Retry",
	})
	if err != nil {
		t.Fatalf("enqueueSingleTask: %v", err)
	}
	if created.Status != "queued" || created.TaskID == "dl-old-failed" || created.TaskID == "dl-old-partial" {
		t.Fatalf("unexpected created task: %+v", created)
	}
	if !sameTaskDir(created.ItemDir, itemDir) {
		t.Fatalf("expected created task to inherit ItemDir %q, got %q", itemDir, created.ItemDir)
	}

	// Both prior failed/partial rows and their task_attempts must be deleted.
	for _, oldID := range []string{"dl-old-failed", "dl-old-partial"} {
		if _, exists, err := mgr.GetTask(oldID); err != nil || exists {
			t.Fatalf("expected superseded task %s to be deleted, exists=%v err=%v", oldID, exists, err)
		}
		var cnt int
		if err := mgr.db.QueryRow(`SELECT COUNT(*) FROM task_attempts WHERE task_id = ?`, oldID).Scan(&cnt); err != nil || cnt != 0 {
			t.Fatalf("expected task_attempts for %s deleted, cnt=%d err=%v", oldID, cnt, err)
		}
	}

	// Untouched rows remain intact.
	for _, keepID := range []string{"dl-keep-completed", "dl-keep-paused"} {
		if _, exists, err := mgr.GetTask(keepID); err != nil || !exists {
			t.Fatalf("expected %s to remain untouched, exists=%v err=%v", keepID, exists, err)
		}
	}

	// Claiming the inherited resumable video.mp4.part file must succeed (no ownership error).
	if err := mgr.claimTaskFile(&created, itemDir, "video.mp4", filepath.Join(itemDir, "video.mp4")); err != nil {
		t.Fatalf("claimTaskFile on inherited owned .part failed: %v", err)
	}
	if raw, err := os.ReadFile(resumablePart); err != nil || string(raw) != "partial-video-bytes" {
		t.Fatalf("resumable checkpoint was altered: raw=%q err=%v", raw, err)
	}

	// Dropped owned temp staging file must be cleaned up.
	if _, err := os.Stat(droppedTempPart); !os.IsNotExist(err) {
		t.Fatalf("expected dropped owned temp file removed, stat err=%v", err)
	}

	// Unowned user file must never be touched.
	if raw, err := os.ReadFile(unownedUserFile); err != nil || string(raw) != "keep-user-file" {
		t.Fatalf("unowned user file was modified: raw=%q err=%v", raw, err)
	}
}
