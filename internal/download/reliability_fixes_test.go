package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/site"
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

func TestCanonicalMediaResourceKey(t *testing.T) {
	t.Parallel()

	sameCases := []struct {
		name string
		fn   func(string) string
		a    string
		b    string
	}{
		{
			name: "weibo_resigned_livephoto_redirector",
			fn:   canonicalMediaResourceKeyForSite(site.Weibo),
			a:    "https://video.weibo.com/media/play?livephoto=" + url.QueryEscape("https://livephoto.us.sinaimg.cn/001synth.mov?Expires=1700000001&ssig=SYNTH_SIG_A&KID=unistore,video"),
			b:    "https://video.weibo.com/media/play?livephoto=" + url.QueryEscape("https://livephoto.us.sinaimg.cn/001synth.mov?KID=unistore,video&Expires=1700000099&ssig=SYNTH_SIG_B"),
		},
		{
			name: "direct_signed_cdn_url_ephemeral_params_and_case",
			fn:   canonicalMediaResourceKey,
			a:    "https://CDN.Example.COM:443/path/clip.mov?Expires=100&ssig=AAA&KID=unistore,video&sign=s1&deadline=10&x-expires=1&x-signature=x1&auth_key=k1&t=1&e=2&osign=o1&timestamp=9",
			b:    "https://cdn.example.com/path/clip.mov?KID=unistore,video&expires=200&SSIG=BBB&signature=s2",
		},
		{
			name: "douyin_same_video_id_resigned",
			fn:   canonicalMediaResourceKey,
			a:    "https://www.douyin.com/aweme/v1/play/?video_id=v0200synth1&ratio=1080p&sign=OLD&expires=100",
			b:    "https://www.douyin.com/aweme/v1/play/?ratio=1080p&video_id=v0200synth1&sign=NEW&expires=200",
		},
	}
	for _, tc := range sameCases {
		t.Run("same/"+tc.name, func(t *testing.T) {
			ka, kb := tc.fn(tc.a), tc.fn(tc.b)
			if ka == "" || ka != kb {
				t.Fatalf("canonical keys differ:\n  a=%q\n  b=%q", ka, kb)
			}
		})
	}

	diffCases := []struct {
		name string
		fn   func(string) string
		a    string
		b    string
	}{
		{
			name: "weibo_livephoto_distinct_inner_path",
			fn:   canonicalMediaResourceKeyForSite(site.Weibo),
			a:    "https://video.weibo.com/media/play?livephoto=" + url.QueryEscape("https://livephoto.us.sinaimg.cn/001synth.mov?Expires=100&ssig=AAA&KID=unistore,video"),
			b:    "https://video.weibo.com/media/play?livephoto=" + url.QueryEscape("https://livephoto.us.sinaimg.cn/002synth.mov?Expires=100&ssig=AAA&KID=unistore,video"),
		},
		{
			name: "douyin_distinct_video_id",
			fn:   canonicalMediaResourceKey,
			a:    "https://www.douyin.com/aweme/v1/play/?video_id=v0200synth1&ratio=1080p&sign=AAA",
			b:    "https://www.douyin.com/aweme/v1/play/?video_id=v0200synth2&ratio=1080p&sign=AAA",
		},
		{
			name: "x_distinct_format_or_name",
			fn:   canonicalMediaResourceKey,
			a:    "https://pbs.twimg.com/media/synth1?format=jpg&name=orig",
			b:    "https://pbs.twimg.com/media/synth1?format=png&name=orig",
		},
		{
			name: "distinct_host",
			fn:   canonicalMediaResourceKey,
			a:    "https://cdn1.example.com/001.mp4?Expires=100&ssig=AAA",
			b:    "https://cdn2.example.com/001.mp4?Expires=100&ssig=AAA",
		},
		{
			name: "malformed_queries_do_not_collapse",
			fn:   canonicalMediaResourceKey,
			a:    "https://cdn.example.com/001.mp4?bad=%ZZ1",
			b:    "https://cdn.example.com/001.mp4?bad=%ZZ2",
		},
	}
	for _, tc := range diffCases {
		t.Run("diff/"+tc.name, func(t *testing.T) {
			ka, kb := tc.fn(tc.a), tc.fn(tc.b)
			if ka == kb {
				t.Fatalf("distinct resources unexpectedly collapsed to %q", ka)
			}
		})
	}
}

func TestDownloadRangeDeduplicatesResigned404Refresh(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("synthetic-livephoto-mp4-"), 128)

	var (
		playHits      atomic.Int32
		mov001Hits    atomic.Int32
		mov002Hits    atomic.Int32
		direct404Hits atomic.Int32
		directAltHits atomic.Int32
		forbidOldHits atomic.Int32
		forbidNewHits atomic.Int32
		net5xxOldHits atomic.Int32
		net5xxNewHits atomic.Int32
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/play":
			playHits.Add(1)
			target := r.URL.Query().Get("livephoto")
			if target == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			http.Redirect(w, r, target, http.StatusFound)
		case "/001.mov":
			mov001Hits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/002.mov":
			mov002Hits.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "002.mov", time.Time{}, bytes.NewReader(payload))
		case "/direct404.mov":
			direct404Hits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		case "/direct_alt.mov":
			directAltHits.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "direct_alt.mov", time.Time{}, bytes.NewReader(payload))
		case "/signed403.mov":
			if r.URL.Query().Get("ssig") == "OLD_SIG" || r.URL.Query().Get("osign") == "OLD_SIG" {
				forbidOldHits.Add(1)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			forbidNewHits.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "signed403.mov", time.Time{}, bytes.NewReader(payload))
		case "/net5xx.mov":
			if r.URL.Query().Get("ssig") == "OLD_SIG" {
				net5xxOldHits.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			net5xxNewHits.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "net5xx.mov", time.Time{}, bytes.NewReader(payload))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.backoffScale = time.Millisecond

	t.Run("ResignedWeiboLivePhoto404Skipped", func(t *testing.T) {
		playHits.Store(0)
		mov001Hits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb404lp_resigned",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		initialURL := srv.URL + "/media/play?livephoto=" + url.QueryEscape(srv.URL+"/001.mov?Expires=1700000001&ssig=OLD_SIG&KID=unistore,video")
		refreshedURL := srv.URL + "/media/play?livephoto=" + url.QueryEscape(srv.URL+"/001.mov?Expires=1700000002&ssig=NEW_SIG&KID=unistore,video")

		var refreshCalls atomic.Int32
		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "motion", true)
		_, _, _, err = mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{initialURL},
			filepath.Join(dir, "01_live.mp4"),
			&task,
			func() ([]string, error) {
				refreshCalls.Add(1)
				return []string{refreshedURL}, nil
			},
		)
		if !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("err = %v, want ErrKindUnavailable", err)
		}
		if got := refreshCalls.Load(); got != 1 {
			t.Fatalf("refreshCalls = %d, want 1", got)
		}
		if got := playHits.Load(); got != 1 {
			t.Fatalf("playHits = %d, want 1 (re-signed 404 livephoto redirector must not fire twice)", got)
		}
		if got := mov001Hits.Load(); got != 1 {
			t.Fatalf("mov001Hits = %d, want 1 (same 404 inner target must not fire twice)", got)
		}
		if len(task.Attempts) != 1 {
			t.Fatalf("task.Attempts = %d, want 1", len(task.Attempts))
		}
	})

	t.Run("ResignedDirectSigned404Skipped", func(t *testing.T) {
		direct404Hits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb404direct_resigned",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		initialURL := srv.URL + "/direct404.mov?Expires=1700000001&ssig=OLD_SIG&KID=unistore,video"
		refreshedURL := srv.URL + "/direct404.mov?Expires=1700000002&ssig=NEW_SIG&KID=unistore,video"

		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "motion", true)
		_, _, _, err = mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{initialURL},
			filepath.Join(dir, "02_live.mp4"),
			&task,
			func() ([]string, error) {
				return []string{refreshedURL}, nil
			},
		)
		if !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("err = %v, want ErrKindUnavailable", err)
		}
		if got := direct404Hits.Load(); got != 1 {
			t.Fatalf("direct404Hits = %d, want 1", got)
		}
		if len(task.Attempts) != 1 {
			t.Fatalf("task.Attempts = %d, want 1", len(task.Attempts))
		}
	})

	t.Run("Resigned404FilteredWhenFreshAlternateAvailable", func(t *testing.T) {
		direct404Hits.Store(0)
		directAltHits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb404mixed_alt",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "motion", true)
		n, _, _, err := mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{srv.URL + "/direct404.mov?Expires=100&ssig=OLD"},
			filepath.Join(dir, "03_live.mp4"),
			&task,
			func() ([]string, error) {
				return []string{
					srv.URL + "/direct404.mov?Expires=200&ssig=NEW",
					srv.URL + "/direct_alt.mov?Expires=200&ssig=NEW",
				}, nil
			},
		)
		if err != nil {
			t.Fatalf("downloadRangeWithRefresh failed: %v", err)
		}
		if n != int64(len(payload)) || direct404Hits.Load() != 1 || directAltHits.Load() != 1 {
			t.Fatalf("unexpected counts: n=%d direct404=%d alt=%d", n, direct404Hits.Load(), directAltHits.Load())
		}
	})

	t.Run("Resigned403ForbiddenStillRetriesAndSucceeds", func(t *testing.T) {
		forbidOldHits.Store(0)
		forbidNewHits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb403_resigned",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "motion", true)
		n, _, _, err := mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{srv.URL + "/signed403.mov?Expires=100&ssig=OLD_SIG&KID=unistore,video"},
			filepath.Join(dir, "04_live.mp4"),
			&task,
			func() ([]string, error) {
				return []string{srv.URL + "/signed403.mov?Expires=200&ssig=FRESH_SIG&KID=unistore,video"}, nil
			},
		)
		if err != nil {
			t.Fatalf("HTTP 403 re-signed retry failed: %v", err)
		}
		if n != int64(len(payload)) || forbidOldHits.Load() != 1 || forbidNewHits.Load() != 1 {
			t.Fatalf("unexpected 403 retry counts: n=%d old=%d new=%d", n, forbidOldHits.Load(), forbidNewHits.Load())
		}
	})

	t.Run("DistinctInnerLivePhoto404RefreshRetriesAndSucceeds", func(t *testing.T) {
		playHits.Store(0)
		mov001Hits.Store(0)
		mov002Hits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb404lp_distinct",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		initialURL := srv.URL + "/media/play?livephoto=" + url.QueryEscape(srv.URL+"/001.mov?Expires=100&ssig=OLD&KID=unistore,video")
		refreshedURL := srv.URL + "/media/play?livephoto=" + url.QueryEscape(srv.URL+"/002.mov?Expires=200&ssig=NEW&KID=unistore,video")

		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "motion", true)
		n, _, _, err := mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{initialURL},
			filepath.Join(dir, "05_live.mp4"),
			&task,
			func() ([]string, error) {
				return []string{refreshedURL}, nil
			},
		)
		if err != nil {
			t.Fatalf("distinct livephoto refresh failed: %v", err)
		}
		if n != int64(len(payload)) || playHits.Load() != 2 || mov001Hits.Load() != 1 || mov002Hits.Load() != 1 {
			t.Fatalf("unexpected distinct livephoto counts: n=%d play=%d mov001=%d mov002=%d", n, playHits.Load(), mov001Hits.Load(), mov002Hits.Load())
		}
	})

	t.Run("Mixed403PrimaryAnd404BackupPreserves403Refresh", func(t *testing.T) {
		forbidOldHits.Store(0)
		forbidNewHits.Store(0)
		direct404Hits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "bilibili",
			Kind:     "video",
			TargetID: "BV1mix403404",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		spec := mgr.transportRangeSpec(localhostTransport(site.Bilibili), "video", true)
		n, _, _, err := mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{
				srv.URL + "/signed403.mov?deadline=1700000100&osign=OLD_SIG",
				srv.URL + "/direct404.mov?deadline=1700000100&osign=OLD_SIG",
			},
			filepath.Join(dir, "06_mixed.mp4"),
			&task,
			func() ([]string, error) {
				return []string{
					srv.URL + "/signed403.mov?deadline=1700000200&osign=FRESH_SIG",
					srv.URL + "/direct404.mov?deadline=1700000200&osign=FRESH_SIG",
				}, nil
			},
		)
		if err != nil {
			t.Fatalf("mixed [primary 403, backup 404] refresh recovery failed: %v", err)
		}
		if n != int64(len(payload)) {
			t.Fatalf("downloaded %d bytes, want %d", n, len(payload))
		}
		if forbidOldHits.Load() != 1 || forbidNewHits.Load() != 1 {
			t.Fatalf("primary 403 hits = (old=%d, new=%d), want (1, 1)", forbidOldHits.Load(), forbidNewHits.Load())
		}
		if direct404Hits.Load() != 1 {
			t.Fatalf("backup 404 hits = %d, want 1 (404 backup must not be requested twice)", direct404Hits.Load())
		}
	})

	t.Run("Mixed404BackupAnd403PrimarySkipsBackup404", func(t *testing.T) {
		forbidOldHits.Store(0)
		forbidNewHits.Store(0)
		direct404Hits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "bilibili",
			Kind:     "video",
			TargetID: "BV1mix404403",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		spec := mgr.transportRangeSpec(localhostTransport(site.Bilibili), "video", true)
		n, _, _, err := mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{
				srv.URL + "/direct404.mov?deadline=1700000100&osign=OLD_SIG",
				srv.URL + "/signed403.mov?deadline=1700000100&osign=OLD_SIG",
			},
			filepath.Join(dir, "07_mixed_rev.mp4"),
			&task,
			func() ([]string, error) {
				return []string{
					srv.URL + "/direct404.mov?deadline=1700000200&osign=FRESH_SIG",
					srv.URL + "/signed403.mov?deadline=1700000200&osign=FRESH_SIG",
				}, nil
			},
		)
		if err != nil {
			t.Fatalf("mixed [backup 404, primary 403] refresh recovery failed: %v", err)
		}
		if n != int64(len(payload)) || forbidOldHits.Load() != 1 || forbidNewHits.Load() != 1 || direct404Hits.Load() != 1 {
			t.Fatalf("unexpected counts: n=%d old403=%d new403=%d backup404=%d", n, forbidOldHits.Load(), forbidNewHits.Load(), direct404Hits.Load())
		}
	})

	t.Run("Mixed5xxPrimaryAnd404BackupPreservesPrimaryRefresh", func(t *testing.T) {
		net5xxOldHits.Store(0)
		net5xxNewHits.Store(0)
		direct404Hits.Store(0)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb_mix_5xx_404",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}
		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "video", true)
		n, _, _, err := mgr.downloadRangeWithRefresh(
			context.Background(),
			spec,
			[]string{
				srv.URL + "/net5xx.mov?Expires=1700000100&ssig=OLD_SIG",
				srv.URL + "/direct404.mov?Expires=1700000100&ssig=OLD_SIG",
			},
			filepath.Join(dir, "08_mixed_5xx.mp4"),
			&task,
			func() ([]string, error) {
				return []string{
					srv.URL + "/net5xx.mov?Expires=1700000200&ssig=FRESH_SIG",
					srv.URL + "/direct404.mov?Expires=1700000200&ssig=FRESH_SIG",
				}, nil
			},
		)
		if err != nil {
			t.Fatalf("mixed [primary 5xx, backup 404] refresh recovery failed: %v", err)
		}
		if n != int64(len(payload)) || net5xxOldHits.Load() != 1 || net5xxNewHits.Load() != 1 || direct404Hits.Load() != 1 {
			t.Fatalf("unexpected counts: n=%d old5xx=%d new5xx=%d backup404=%d", n, net5xxOldHits.Load(), net5xxNewHits.Load(), direct404Hits.Load())
		}
	})
}

func serveTruncatingRange(w http.ResponseWriter, r *http.Request, payload []byte, maxBytesPerResp int) {
	rh := strings.TrimSpace(r.Header.Get("Range"))
	start, end := 0, len(payload)-1
	if strings.HasPrefix(rh, "bytes=") {
		parts := strings.SplitN(strings.TrimPrefix(rh, "bytes="), "-", 2)
		if len(parts) == 2 {
			if s, err := strconv.Atoi(parts[0]); err == nil && s >= 0 && s < len(payload) {
				start = s
			}
			if e, err := strconv.Atoi(parts[1]); err == nil && e >= start {
				end = min(e, len(payload)-1)
			}
		}
	}
	segLen := end - start + 1
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(payload)))
	w.Header().Set("Content-Length", strconv.Itoa(segLen))
	w.WriteHeader(http.StatusPartialContent)

	toWrite := segLen
	if maxBytesPerResp > 0 && toWrite > maxBytesPerResp {
		toWrite = maxBytesPerResp
	}
	_, _ = w.Write(payload[start : start+toWrite])
	// Returning after writing fewer bytes than Content-Length causes net/http
	// to close the connection prematurely, simulating mid-segment H2 reset/EOF.
}

func TestDownloadRangeResetsRetriesOnForwardProgressAndBoundsTrickle(t *testing.T) {
	t.Parallel()

	t.Run("ForwardProgress512KiBCompletesWithoutPause", func(t *testing.T) {
		// 4 MiB payload with default 8 MiB chunkSize; server drops every 512 KiB
		// (8 requests = 7 consecutive mid-segment resets > 5).
		const (
			totalBytes  = 4 << 20
			dropPerResp = 512 << 10
		)
		payload := make([]byte, totalBytes)
		for i := range payload {
			payload[i] = byte((i*31 + 7) & 0xff)
		}
		wantSum := sha256.Sum256(payload)
		wantSHA := hex.EncodeToString(wantSum[:])

		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			serveTruncatingRange(w, r, payload, dropPerResp)
		}))
		defer srv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(DefaultRangeChunkSize) // 8 MiB
		mgr.SetBackoffScale(time.Millisecond)

		dir := t.TempDir()
		dest := filepath.Join(dir, "video.mp4")
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb_h2_512k_progress",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}

		streamURL := srv.URL + "/video.mp4"
		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "video", true)
		n, sha, _, err := mgr.downloadRange(context.Background(), spec, []string{streamURL}, dest, &task)
		if err != nil {
			t.Fatalf("expected forward-progressing download to complete without network pause, got err=%v (reqs=%d)", err, reqCount.Load())
		}
		if n != totalBytes || sha != wantSHA {
			t.Fatalf("got (n=%d, sha=%s), want (%d, %s)", n, sha, totalBytes, wantSHA)
		}
		if got := reqCount.Load(); got != 8 {
			t.Fatalf("reqCount = %d, want 8 (4 MiB / 512 KiB)", got)
		}
		// Progress-reset attempts must log attempt=1 (never climbing to 5) and
		// must not place the sole progressing host into failure cooldown.
		if len(task.Attempts) != 7 {
			t.Fatalf("task.Attempts = %d, want 7 mid-segment interruptions", len(task.Attempts))
		}
		for i, att := range task.Attempts {
			if att.Attempt != 1 {
				t.Fatalf("attempt[%d].Attempt = %d, want 1 (reset on forward progress)", i, att.Attempt)
			}
		}
		if isMediaHostCooledDown(mgr, site.Weibo, streamURL) {
			t.Fatalf("sole progressing host was unexpectedly placed into failure cooldown")
		}
	})

	t.Run("SubThresholdTrickleStillPausesAt5Retries", func(t *testing.T) {
		// Server sends only 16 bytes (< 64 KiB threshold) per request before dropping;
		// must still hit segRetries >= 5 and return *networkPauseError.
		payload := bytes.Repeat([]byte("T"), 256<<10)
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			serveTruncatingRange(w, r, payload, 16)
		}))
		defer srv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(DefaultRangeChunkSize) // 8 MiB -> minProgressResetBytes = 64 KiB
		mgr.SetBackoffScale(time.Millisecond)

		dir := t.TempDir()
		dest := filepath.Join(dir, "trickle.mp4")
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb_trickle_16b",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}

		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "video", true)
		_, _, _, err = mgr.downloadRange(context.Background(), spec, []string{srv.URL + "/trickle.mp4"}, dest, &task)
		var np *networkPauseError
		if !errors.As(err, &np) {
			t.Fatalf("err = %v, want *networkPauseError on 16-byte trickle", err)
		}
		if got := reqCount.Load(); got != 5 {
			t.Fatalf("reqCount = %d, want 5", got)
		}
	})

	t.Run("PartialProgressResetCapBoundsConsecutiveInterruptions", func(t *testing.T) {
		// With chunkSize=4096, minProgressResetBytes=1024. Server drops every 1024 bytes
		// across a payload larger than (maxPartialProgressResets+10)*1024 so it can never
		// finish a full chunk cleanly: must stop at maxPartialProgressResets + 5 retries.
		const (
			chunkSize   = 4096
			dropPerResp = 1024
		)
		payload := bytes.Repeat([]byte("C"), (maxPartialProgressResets+10)*dropPerResp)
		var reqCount atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqCount.Add(1)
			serveTruncatingRange(w, r, payload, dropPerResp)
		}))
		defer srv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(chunkSize)
		mgr.SetBackoffScale(time.Millisecond)

		dir := t.TempDir()
		dest := filepath.Join(dir, "capped.mp4")
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb_partial_cap",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}

		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "video", true)
		_, _, _, err = mgr.downloadRange(context.Background(), spec, []string{srv.URL + "/capped.mp4"}, dest, &task)
		var np *networkPauseError
		if !errors.As(err, &np) {
			t.Fatalf("err = %v, want *networkPauseError after partial-progress reset cap", err)
		}
		wantReqs := int32(maxPartialProgressResets + 5)
		if got := reqCount.Load(); got != wantReqs {
			t.Fatalf("reqCount = %d, want %d (cap=%d + 5 retries)", got, wantReqs, maxPartialProgressResets)
		}
	})

	t.Run("PartialProgressCapRotatesToHealthyAlternate", func(t *testing.T) {
		const (
			chunkSize   = 4096
			dropPerResp = 1024
		)
		payload := make([]byte, (maxPartialProgressResets+10)*dropPerResp)
		for i := range payload {
			payload[i] = byte((i*17 + 3) & 0xff)
		}
		wantSum := sha256.Sum256(payload)
		wantSHA := hex.EncodeToString(wantSum[:])

		var flakyHits, healthyHits atomic.Int32
		flakySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			flakyHits.Add(1)
			serveTruncatingRange(w, r, payload, dropPerResp)
		}))
		defer flakySrv.Close()

		healthySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			healthyHits.Add(1)
			serveTruncatingRange(w, r, payload, 0)
		}))
		defer healthySrv.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(chunkSize)
		mgr.SetBackoffScale(time.Millisecond)

		dir := t.TempDir()
		dest := filepath.Join(dir, "rotated.mp4")
		task, err := mgr.enqueueSingleTask(Task{
			Site:     "weibo",
			Kind:     "dynamic",
			TargetID: "wb_partial_cap_rotate",
			ItemDir:  dir,
		})
		if err != nil {
			t.Fatal(err)
		}

		spec := mgr.transportRangeSpec(localhostTransport(site.Weibo), "video", true)
		n, sha, _, err := mgr.downloadRange(
			context.Background(),
			spec,
			[]string{flakySrv.URL + "/stream.mp4", healthySrv.URL + "/stream.mp4"},
			dest,
			&task,
		)
		if err != nil {
			t.Fatalf("expected rotation to healthy alternate after partial cap, got err=%v", err)
		}
		if n != int64(len(payload)) || sha != wantSHA {
			t.Fatalf("got (n=%d, sha=%s), want (%d, %s)", n, sha, len(payload), wantSHA)
		}
		if flakyHits.Load() != int32(maxPartialProgressResets+1) {
			t.Fatalf("flakyHits = %d, want %d (rotate immediately once cap reached)", flakyHits.Load(), maxPartialProgressResets+1)
		}
		if healthyHits.Load() == 0 {
			t.Fatalf("expected healthy alternate to serve remainder, got 0 hits")
		}
	})
}
