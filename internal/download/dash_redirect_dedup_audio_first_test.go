package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

func TestDownloadRangeSkipsSameOriginHostAfterRedirectBlocked(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("dash-redir-dedup"), 1024) // 16 KiB
	wantSHA := sha256.Sum256(payload)

	t.Run("AllSameBlockedHostHitsOnce", func(t *testing.T) {
		var badHits atomic.Int32
		badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits.Add(1)
			http.Redirect(w, r, "https://off-allowlist-dedup1.example.net/a.m4s", http.StatusFound)
		}))
		defer badMirror.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		dir := t.TempDir()
		task := Task{TaskID: "dl-same-host-all", Site: string(site.Bilibili), ItemDir: dir}
		urls := []string{
			badMirror.URL + "/stream1.m4s?sig=1",
			badMirror.URL + "/stream2.m4s?sig=2",
			badMirror.URL + "/stream3.m4s?sig=3",
		}
		_, _, err := mgr.downloadFileWithRange(context.Background(), urls, filepath.Join(dir, "a.m4s"), &task)
		if !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("err = %v, want ErrKindUnavailable", err)
		}
		if got := badHits.Load(); got != 1 {
			t.Fatalf("badHits = %d, want 1 (must skip remaining URLs on same redirectBlocked origin host)", got)
		}
		if len(task.Attempts) != 1 {
			t.Fatalf("len(task.Attempts) = %d, want 1", len(task.Attempts))
		}
	})

	t.Run("SameBlockedHostThenHealthyAlternateHost", func(t *testing.T) {
		var badHits, healthyHits atomic.Int32
		badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits.Add(1)
			http.Redirect(w, r, "https://off-allowlist-dedup2.example.net/a.m4s", http.StatusFound)
		}))
		defer badMirror.Close()

		healthyMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			healthyHits.Add(1)
			serveRangeBytes(w, r, payload, "audio/mp4", 0, nil)
		}))
		defer healthyMirror.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		dir := t.TempDir()
		task := Task{TaskID: "dl-same-host-alt", Site: string(site.Bilibili), ItemDir: dir}
		urls := []string{
			badMirror.URL + "/stream1.m4s",
			badMirror.URL + "/stream2.m4s",
			healthyMirror.URL + "/stream3.m4s",
		}
		n, sha, err := mgr.downloadFileWithRange(context.Background(), urls, filepath.Join(dir, "a.m4s"), &task)
		if err != nil {
			t.Fatalf("downloadFileWithRange failed: %v", err)
		}
		if n != int64(len(payload)) || sha != hex.EncodeToString(wantSHA[:]) {
			t.Fatalf("got (%d, %s), want (%d, %s)", n, sha, len(payload), hex.EncodeToString(wantSHA[:]))
		}
		if badHits.Load() != 1 || healthyHits.Load() != 1 {
			t.Fatalf("hits = (bad=%d, healthy=%d), want (1, 1)", badHits.Load(), healthyHits.Load())
		}
	})

	t.Run("InterleavedBlockedAnd403SkipsTrailingSameBlockedHost", func(t *testing.T) {
		var badHits, m403Hits atomic.Int32
		badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits.Add(1)
			http.Redirect(w, r, "https://off-allowlist-dedup3.example.net/a.m4s", http.StatusFound)
		}))
		defer badMirror.Close()

		mirror403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m403Hits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer mirror403.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		dir := t.TempDir()
		task := Task{TaskID: "dl-interleaved-403", Site: string(site.Bilibili), ItemDir: dir}
		urls := []string{
			badMirror.URL + "/s1.m4s",
			mirror403.URL + "/s2.m4s",
			badMirror.URL + "/s3.m4s",
		}
		_, _, err := mgr.downloadFileWithRange(context.Background(), urls, filepath.Join(dir, "a.m4s"), &task)
		if !site.IsKind(err, site.ErrKindForbidden) {
			t.Fatalf("err = %v, want ErrKindForbidden", err)
		}
		if badHits.Load() != 1 || m403Hits.Load() != 1 {
			t.Fatalf("hits = (bad=%d, m403=%d), want (1, 1)", badHits.Load(), m403Hits.Load())
		}
	})

	t.Run("ActiveTransportRetryThenSameHostBlockedStillReachesHealthyMirror", func(t *testing.T) {
		var badHits, healthyHits atomic.Int32
		flakyMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.Header.Get("Range"), "bytes=0-") {
				serveRangeBytes(w, r, payload, "video/mp4", 0, nil)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer flakyMirror.Close()

		badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits.Add(1)
			http.Redirect(w, r, "https://off-allowlist-dedup4.example.net/v.m4s", http.StatusFound)
		}))
		defer badMirror.Close()

		healthyMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			healthyHits.Add(1)
			serveRangeBytes(w, r, payload, "video/mp4", 0, nil)
		}))
		defer healthyMirror.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(4096)
		mgr.SetBackoffScale(time.Millisecond)
		dir := t.TempDir()
		task := Task{TaskID: "dl-flaky-blocked-healthy", Site: string(site.Bilibili), ItemDir: dir}
		urls := []string{
			flakyMirror.URL + "/v0.m4s",
			badMirror.URL + "/v1.m4s",
			badMirror.URL + "/v2.m4s",
			healthyMirror.URL + "/v3.m4s",
		}
		n, sha, err := mgr.downloadFileWithRange(context.Background(), urls, filepath.Join(dir, "v.m4s"), &task)
		if err != nil {
			t.Fatalf("downloadFileWithRange failed: %v", err)
		}
		if n != int64(len(payload)) || sha != hex.EncodeToString(wantSHA[:]) {
			t.Fatalf("got (%d, %s), want (%d, %s)", n, sha, len(payload), hex.EncodeToString(wantSHA[:]))
		}
		if badHits.Load() != 1 {
			t.Fatalf("badHits = %d, want 1", badHits.Load())
		}
		if healthyHits.Load() == 0 {
			t.Fatalf("healthyMirror was never reached after skipping duplicate blocked host")
		}
	})
}

func TestDownloadRangeWithRefreshExcludesRedirectBlockedHostsWhenAlternatesExist(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("refresh-block-filter"), 512)
	wantSHA := sha256.Sum256(payload)

	t.Run("MixOfFailingFreshHostAndBlockedHostNeverRehitsBlockedHost", func(t *testing.T) {
		var badHits, freshFailHits, refreshCalls atomic.Int32
		badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits.Add(1)
			http.Redirect(w, r, "https://off-allowlist-ref1.example.net/a.m4s", http.StatusFound)
		}))
		defer badMirror.Close()

		freshFailMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			freshFailHits.Add(1)
			http.Redirect(w, r, "https://off-allowlist-ref2.example.net/a.m4s", http.StatusFound)
		}))
		defer freshFailMirror.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		dir := t.TempDir()
		task := Task{TaskID: "dl-ref-mix-fail", Site: string(site.Bilibili), ItemDir: dir}
		_, _, err := mgr.downloadStreamWithRefresh(
			context.Background(),
			[]string{badMirror.URL + "/a1.m4s", badMirror.URL + "/a2.m4s"},
			filepath.Join(dir, "a.m4s"),
			&task,
			func() ([]string, error) {
				refreshCalls.Add(1)
				return []string{
					badMirror.URL + "/a3.m4s?fresh=1",
					freshFailMirror.URL + "/a4.m4s?fresh=1",
					freshFailMirror.URL + "/a5.m4s?fresh=2",
				}, nil
			},
		)
		if !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("err = %v, want ErrKindUnavailable", err)
		}
		if refreshCalls.Load() != 1 || badHits.Load() != 1 || freshFailHits.Load() != 1 {
			t.Fatalf("counts = (refresh=%d, bad=%d, freshFail=%d), want (1, 1, 1)", refreshCalls.Load(), badHits.Load(), freshFailHits.Load())
		}
	})

	t.Run("MixOfHealthyFreshHostAndBlockedHostSucceedsWithoutRehittingBlocked", func(t *testing.T) {
		var badHits, healthyHits, refreshCalls atomic.Int32
		badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits.Add(1)
			http.Redirect(w, r, "https://off-allowlist-ref3.example.net/a.m4s", http.StatusFound)
		}))
		defer badMirror.Close()

		healthyMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			healthyHits.Add(1)
			serveRangeBytes(w, r, payload, "audio/mp4", 0, nil)
		}))
		defer healthyMirror.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		dir := t.TempDir()
		task := Task{TaskID: "dl-ref-mix-ok", Site: string(site.Bilibili), ItemDir: dir}
		n, sha, err := mgr.downloadStreamWithRefresh(
			context.Background(),
			[]string{badMirror.URL + "/a1.m4s"},
			filepath.Join(dir, "a.m4s"),
			&task,
			func() ([]string, error) {
				refreshCalls.Add(1)
				return []string{badMirror.URL + "/a2.m4s?fresh=1", healthyMirror.URL + "/a3.m4s?fresh=1"}, nil
			},
		)
		if err != nil {
			t.Fatalf("downloadStreamWithRefresh failed: %v", err)
		}
		if n != int64(len(payload)) || sha != hex.EncodeToString(wantSHA[:]) {
			t.Fatalf("got (%d, %s), want (%d, %s)", n, sha, len(payload), hex.EncodeToString(wantSHA[:]))
		}
		if refreshCalls.Load() != 1 || badHits.Load() != 1 || healthyHits.Load() != 1 {
			t.Fatalf("counts = (refresh=%d, bad=%d, healthy=%d), want (1, 1, 1)", refreshCalls.Load(), badHits.Load(), healthyHits.Load())
		}
	})

	t.Run("403PlusBlockedOnlyFallsBackWhenAllValidFreshURLsOnBlockedHost", func(t *testing.T) {
		// Case 1: Alternate valid host exists in refresh -> blocked host excluded even if alternate fails.
		var badHits1, m403Hits1 atomic.Int32
		badMirror1 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits1.Add(1)
			http.Redirect(w, r, "https://off-allowlist-ref4.example.net/a.m4s", http.StatusFound)
		}))
		defer badMirror1.Close()

		mirror403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if m403Hits1.Add(1) == 1 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer mirror403.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		dir := t.TempDir()
		task1 := Task{TaskID: "dl-403-mix-excl", Site: string(site.Bilibili), ItemDir: dir}
		_, _, err := mgr.downloadStreamWithRefresh(
			context.Background(),
			[]string{mirror403.URL + "/old.m4s", badMirror1.URL + "/old.m4s"},
			filepath.Join(dir, "a1.m4s"),
			&task1,
			func() ([]string, error) {
				return []string{badMirror1.URL + "/fresh.m4s", mirror403.URL + "/fresh.m4s"}, nil
			},
		)
		if !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("case 1 err = %v, want ErrKindUnavailable (404 from mirror403)", err)
		}
		if badHits1.Load() != 1 || m403Hits1.Load() != 2 {
			t.Fatalf("case 1 hits = (bad=%d, m403=%d), want (1, 2)", badHits1.Load(), m403Hits1.Load())
		}

		// Case 2: Every valid fresh URL is on the blocked host (other entry fails validateURL) -> falls back to blocked host.
		var badHits2, m403Hits2 atomic.Int32
		badMirror2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if badHits2.Add(1) == 1 {
				http.Redirect(w, r, "https://off-allowlist-ref5.example.net/a.m4s", http.StatusFound)
				return
			}
			serveRangeBytes(w, r, payload, "audio/mp4", 0, nil)
		}))
		defer badMirror2.Close()

		mirror403b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m403Hits2.Add(1)
			w.WriteHeader(http.StatusForbidden)
		}))
		defer mirror403b.Close()

		task2 := Task{TaskID: "dl-403-mix-fb", Site: string(site.Bilibili), ItemDir: dir}
		n, sha, err := mgr.downloadStreamWithRefresh(
			context.Background(),
			[]string{mirror403b.URL + "/old.m4s", badMirror2.URL + "/old.m4s"},
			filepath.Join(dir, "a2.m4s"),
			&task2,
			func() ([]string, error) {
				return []string{"https://untrusted-node.example.invalid/x.m4s", badMirror2.URL + "/fresh.m4s"}, nil
			},
		)
		if err != nil {
			t.Fatalf("case 2 fallback failed: %v", err)
		}
		if n != int64(len(payload)) || sha != hex.EncodeToString(wantSHA[:]) || badHits2.Load() != 2 || m403Hits2.Load() != 1 {
			t.Fatalf("case 2 got (n=%d, bad=%d, m403=%d)", n, badHits2.Load(), m403Hits2.Load())
		}
	})
}

func TestBilibiliAudioOnlyUpgradeValidatesAudioBeforeDownloadingVideo(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatal(err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatal(err)
	}

	seedCachedVideo := func(t *testing.T, libStore *library.Store, mid int64, bvid string, cid int64, videoQn, videoW, videoH, audioQn int) (string, string, []byte) {
		t.Helper()
		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "94001", "videos", bvid)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		origMP4 := filepath.Join(itemDir, "P01.mp4")
		origBody := []byte("protected-cached-mp4-" + bvid)
		if err := os.WriteFile(origMP4, origBody, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, ID: "video:" + bvid, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "AudioFirstUpgrade", Author: library.ItemAuthor{Mid: mid, Name: "SynthAudioFirst"},
			ExpectedPages: []int{1},
			Parts: []library.VideoPartRecord{{
				CID: cid, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: videoQn, CodecID: 7, Width: videoW, Height: videoH},
				Audio: library.PartAudioInfo{Quality: audioQn, SavedAs: "P01.mp4"},
			}},
			Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(origBody))}},
		}); err != nil {
			t.Fatal(err)
		}
		return itemDir, origMP4, origBody
	}

	t.Run("StrictAudioFloorFailureDownloadsZero4KVideoBytes", func(t *testing.T) {
		var videoHits, badAudioHits, a30232Hits atomic.Int32
		badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badAudioHits.Add(1)
			http.Redirect(w, r, "https://off-allowlist-audfirst.example.net/a30280.m4s", http.StatusFound)
		}))
		defer badMirror.Close()

		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1audFst01", "aid": 941001, "title": "AudioFirstUpgrade", "duration": 2,
					"owner": map[string]any{"mid": 94001, "name": "SynthAudioFirst"},
					"pages": []map[string]any{{"cid": 941101, "page": 1, "part": "P1", "duration": 2}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 120, "timelength": 2000, "accept_format": "dash", "accept_quality": []int{120},
					"dash": map[string]any{
						"duration": 2,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": apiURL + "/media/video-4k.m4s"}},
						"audio": []map[string]any{
							{
								"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000,
								"baseUrl":   badMirror.URL + "/a30280-1.m4s",
								"backupUrl": []string{badMirror.URL + "/a30280-2.m4s"},
							},
							{"id": 30232, "codecs": "mp4a.40.2", "bandwidth": 132000, "baseUrl": apiURL + "/media/a30232.m4s"},
						},
					},
				},
			})
		})
		mux.HandleFunc("/media/video-4k.m4s", func(w http.ResponseWriter, r *http.Request) {
			videoHits.Add(1)
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/a30232.m4s", func(w http.ResponseWriter, r *http.Request) {
			a30232Hits.Add(1)
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		mgr.SetBackoffScale(time.Millisecond)
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		// Existing local video is already 4K (120) with fallback 132K (30232) audio -> audio-only upgrade!
		itemDir, origMP4, origBody := seedCachedVideo(t, libStore, 94001, "BV1audFst01", 941101, 120, 3840, 2160, 30232)

		upg := Task{TaskID: "dl-aud-first-fail", Site: "bilibili", Kind: "upgrade", TargetID: "BV1audFst01"}
		if err := mgr.executeUpgradeTask(context.Background(), &upg); !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("executeUpgradeTask err = %v, want ErrKindUnavailable", err)
		}
		if got := videoHits.Load(); got != 0 {
			t.Fatalf("videoHits = %d, want 0 (audio-only upgrade must fail fast before downloading 4K video)", got)
		}
		if got := a30232Hits.Load(); got != 0 {
			t.Fatalf("a30232Hits = %d, want 0 (strictAudioFloor must reject 30232 fallback)", got)
		}
		if got := badAudioHits.Load(); got != 1 {
			t.Fatalf("badAudioHits = %d, want 1 (same-host redirectBlocked dedup + all-blocked refresh skip)", got)
		}
		if raw, err := os.ReadFile(origMP4); err != nil || !bytes.Equal(raw, origBody) {
			t.Fatalf("original P01.mp4 altered: err=%v", err)
		}
		entries, err := os.ReadDir(itemDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".trace-") {
				t.Fatalf("unexpected temp file %q left in %s", e.Name(), itemDir)
			}
		}
	})

	t.Run("AudioOnlyUpgradeSuccessFetchesAudioBeforeVideoAndMuxes", func(t *testing.T) {
		var orderMu sync.Mutex
		var reqOrder []string
		recordReq := func(kind string) {
			orderMu.Lock()
			reqOrder = append(reqOrder, kind)
			orderMu.Unlock()
		}

		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1audFst02", "aid": 941002, "title": "AudioFirstUpgradeOK", "duration": 2,
					"owner": map[string]any{"mid": 94001, "name": "SynthAudioFirst"},
					"pages": []map[string]any{{"cid": 941102, "page": 1, "part": "P1", "duration": 2}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 120, "timelength": 2000, "accept_format": "dash", "accept_quality": []int{120},
					"dash": map[string]any{
						"duration": 2,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": apiURL + "/media/video-4k.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": apiURL + "/media/a30280.m4s"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video-4k.m4s", func(w http.ResponseWriter, r *http.Request) {
			recordReq("video")
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/a30280.m4s", func(w http.ResponseWriter, r *http.Request) {
			recordReq("audio")
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		seedCachedVideo(t, libStore, 94001, "BV1audFst02", 941102, 120, 3840, 2160, 30232)

		upg := Task{TaskID: "dl-aud-first-ok", Site: "bilibili", Kind: "upgrade", TargetID: "BV1audFst02"}
		if err := mgr.executeUpgradeTask(context.Background(), &upg); err != nil {
			t.Fatalf("executeUpgradeTask failed: %v", err)
		}
		orderMu.Lock()
		gotOrder := append([]string(nil), reqOrder...)
		orderMu.Unlock()
		if len(gotOrder) < 2 || gotOrder[0] != "audio" || gotOrder[1] != "video" {
			t.Fatalf("request order = %v, want [audio video ...]", gotOrder)
		}
		meta, ok, err := libStore.GetItem("bilibili:video:BV1audFst02")
		if err != nil || !ok || len(meta.Parts) != 1 || meta.Parts[0].Video.Quality != 120 || meta.Parts[0].Audio.Quality != 30280 {
			t.Fatalf("upgraded item = ok=%v err=%v parts=%+v", ok, err, meta.Parts)
		}
	})

	t.Run("AudioOnlyLosslessUpgradeFailureDownloadsZeroVideoBytes", func(t *testing.T) {
		var videoHits atomic.Int32
		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1audFst03", "aid": 941003, "title": "LosslessFirstFail", "duration": 2,
					"owner": map[string]any{"mid": 94001, "name": "SynthAudioFirst"},
					"pages": []map[string]any{{"cid": 941103, "page": 1, "part": "P1", "duration": 2}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 120, "timelength": 2000, "accept_format": "dash", "accept_quality": []int{120},
					"dash": map[string]any{
						"duration": 2,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": apiURL + "/media/video-4k.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": apiURL + "/media/a30280.m4s"}},
						"flac": map[string]any{
							"display": true,
							"audio":   map[string]any{"id": 30251, "codecs": "fLaC", "bandwidth": 900000, "baseUrl": apiURL + "/media/flac-404.m4s"},
						},
					},
				},
			})
		})
		mux.HandleFunc("/media/video-4k.m4s", func(w http.ResponseWriter, r *http.Request) {
			videoHits.Add(1)
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/flac-404.m4s", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.PreferLosslessAudio = true
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		seedCachedVideo(t, libStore, 94001, "BV1audFst03", 941103, 120, 3840, 2160, 30280)

		upg := Task{TaskID: "dl-flac-first-fail", Site: "bilibili", Kind: "upgrade", TargetID: "BV1audFst03"}
		if err := mgr.executeUpgradeTask(context.Background(), &upg); !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("executeUpgradeTask err = %v, want ErrKindUnavailable", err)
		}
		if got := videoHits.Load(); got != 0 {
			t.Fatalf("videoHits = %d, want 0 when audio-only FLAC upgrade fails", got)
		}
	})

	t.Run("VideoAndAudioUpgradeKeepsVideoFirstOrder", func(t *testing.T) {
		var orderMu sync.Mutex
		var reqOrder []string
		recordReq := func(kind string) {
			orderMu.Lock()
			reqOrder = append(reqOrder, kind)
			orderMu.Unlock()
		}

		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1audFst04", "aid": 941004, "title": "VideoAndAudioUpgrade", "duration": 2,
					"owner": map[string]any{"mid": 94001, "name": "SynthAudioFirst"},
					"pages": []map[string]any{{"cid": 941104, "page": 1, "part": "P1", "duration": 2}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 80, "timelength": 2000, "accept_format": "dash", "accept_quality": []int{80},
					"dash": map[string]any{
						"duration": 2,
						"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "baseUrl": apiURL + "/media/video-1080.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": apiURL + "/media/a30280.m4s"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video-1080.m4s", func(w http.ResponseWriter, r *http.Request) {
			recordReq("video")
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/a30280.m4s", func(w http.ResponseWriter, r *http.Request) {
			recordReq("audio")
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		cfg := mgr.dlSettings
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		// Local 720P (64) + 132K (30232) -> videoUpgraded == true!
		seedCachedVideo(t, libStore, 94001, "BV1audFst04", 941104, 64, 1280, 720, 30232)

		upg := Task{TaskID: "dl-vid-and-aud-upg", Site: "bilibili", Kind: "upgrade", TargetID: "BV1audFst04"}
		if err := mgr.executeUpgradeTask(context.Background(), &upg); err != nil {
			t.Fatalf("executeUpgradeTask failed: %v", err)
		}
		orderMu.Lock()
		gotOrder := append([]string(nil), reqOrder...)
		orderMu.Unlock()
		if len(gotOrder) < 2 || gotOrder[0] != "video" || gotOrder[1] != "audio" {
			t.Fatalf("request order = %v, want [video audio ...] when video is also upgrading", gotOrder)
		}
	})

	t.Run("AudioOnlyUpgradeVideoFailureCleansDownloadedAudioTemp", func(t *testing.T) {
		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1audFst05", "aid": 941005, "title": "AudioFirstVideoFailClean", "duration": 2,
					"owner": map[string]any{"mid": 94001, "name": "SynthAudioFirst"},
					"pages": []map[string]any{{"cid": 941105, "page": 1, "part": "P1", "duration": 2}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 120, "timelength": 2000, "accept_format": "dash", "accept_quality": []int{120},
					"dash": map[string]any{
						"duration": 2,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": apiURL + "/media/video-404.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": apiURL + "/media/a30280.m4s"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video-404.m4s", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/media/a30280.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		itemDir, origMP4, origBody := seedCachedVideo(t, libStore, 94001, "BV1audFst05", 941105, 120, 3840, 2160, 30232)

		upg := Task{TaskID: "dl-aud-ok-vid-fail", Site: "bilibili", Kind: "upgrade", TargetID: "BV1audFst05"}
		if err := mgr.executeUpgradeTask(context.Background(), &upg); !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("executeUpgradeTask err = %v, want ErrKindUnavailable", err)
		}
		if raw, err := os.ReadFile(origMP4); err != nil || !bytes.Equal(raw, origBody) {
			t.Fatalf("original P01.mp4 altered: err=%v", err)
		}
		if _, statErr := os.Stat(filepath.Join(itemDir, ".trace-P01.audio-30280.m4s")); !os.IsNotExist(statErr) {
			t.Fatalf("downloaded audio temp was leaked when subsequent video failed: stat err=%v", statErr)
		}
	})
}
