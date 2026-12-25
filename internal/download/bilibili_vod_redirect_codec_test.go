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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

func TestDownloadRangeBlockedRedirectRotatesToHealthyCandidate(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("synthetic-bilibili-m4s-"), 128)
	var badHits atomic.Int32
	badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		http.Redirect(w, r, "https://blocked-edge.example.net/v.m4s?upsig=secret123", http.StatusFound)
	}))
	defer badMirror.Close()

	var goodHits atomic.Int32
	goodMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "stream.m4s", time.Time{}, bytes.NewReader(payload))
	}))
	defer goodMirror.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.SetBackoffScale(time.Millisecond)

	var logMu sync.Mutex
	var logs []string
	mgr.SetLogFunc(func(level, msg string) {
		logMu.Lock()
		logs = append(logs, level+": "+msg)
		logMu.Unlock()
	})

	dir := t.TempDir()
	finalPath := filepath.Join(dir, ".trace-P01.video-120-7.m4s")
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "bilibili",
		Kind:     "video",
		TargetID: "BV1redir0001",
		ItemDir:  dir,
	})
	testutil.NoError(t, err)

	n, _, err := mgr.downloadFileWithRange(
		context.Background(),
		[]string{badMirror.URL + "/bad.m4s?deadline=100", goodMirror.URL + "/good.m4s?deadline=100"},
		finalPath,
		&task,
	)
	if err != nil {
		t.Fatalf("downloadFileWithRange failed: %v", err)
	}
	if n != int64(len(payload)) {
		t.Fatalf("downloaded %d bytes, want %d", n, len(payload))
	}
	if got := badHits.Load(); got != 1 {
		t.Fatalf("badMirror hits = %d, want 1 (single-pass rotation, no 5x network retries)", got)
	}
	if got := goodHits.Load(); got != 1 {
		t.Fatalf("goodMirror hits = %d, want 1", got)
	}
	if len(task.Attempts) != 1 {
		t.Fatalf("attempts = %+v, want 1 recorded blocked-redirect attempt", task.Attempts)
	}
	att := task.Attempts[0]
	if att.Host != "blocked-edge.example.net" || att.ErrorKind != site.ErrKindBlocked || att.HTTPStatus != http.StatusFound {
		t.Fatalf("attempt = %+v, want host=blocked-edge.example.net errorKind=blocked httpStatus=302", att)
	}

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "WARN: download segment fail:") || !strings.Contains(joined, "host=blocked-edge.example.net") || !strings.Contains(joined, "http=302") {
		t.Fatalf("expected sanitized WARN diagnostic log, got:\n%s", joined)
	}
	if strings.Contains(joined, "secret123") || strings.Contains(joined, "upsig") || strings.Contains(joined, "deadline=100") {
		t.Fatalf("diagnostic log leaked query/secret:\n%s", joined)
	}
}

func TestDownloadRangeAllBlockedRedirectsReturnsUnavailableAndSkipsSameHostRefresh(t *testing.T) {
	t.Parallel()
	var redirHits atomic.Int32
	badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirHits.Add(1)
		http.Redirect(w, r, "https://blocked-edge.example.net/v.m4s?token=secret", http.StatusFound)
	}))
	defer badMirror.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.SetBackoffScale(time.Millisecond)

	dir := t.TempDir()
	finalPath := filepath.Join(dir, ".trace-P01.video-120-7.m4s")
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "bilibili",
		Kind:     "video",
		TargetID: "BV1redir0002",
		ItemDir:  dir,
	})
	testutil.NoError(t, err)

	var refreshCalls atomic.Int32
	_, _, err = mgr.downloadStreamWithRefresh(
		context.Background(),
		[]string{
			"https://off-allowlist-initial.example.net/v.m4s",
			badMirror.URL + "/v.m4s?deadline=111",
			badMirror.URL + "/v2.m4s?deadline=111",
		},
		finalPath,
		&task,
		func() ([]string, error) {
			refreshCalls.Add(1)
			// Refreshed URLs have brand-new signed query parameters, but still land
			// exclusively on the already-failed mirror host + off-allowlist initial host.
			return []string{
				"https://off-allowlist-initial.example.net/v.m4s?deadline=222",
				badMirror.URL + "/v.m4s?deadline=222",
			}, nil
		},
	)
	if err == nil {
		t.Fatal("expected error when all candidates redirect off-allowlist")
	}
	var np *networkPauseError
	if errors.As(err, &np) {
		t.Fatalf("all blocked redirects must NOT misclassify as *networkPauseError: %v", err)
	}
	if !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("err = %v, want ErrKindUnavailable", err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1", got)
	}
	// Initial pass skips the 2nd URL sharing badMirror's redirectBlocked origin host
	// (1 hit), and refresh returns only the already-blocked host so the redundant
	// 2nd download loop is skipped (still 1 hit total!).
	if got := redirHits.Load(); got != 1 {
		t.Fatalf("redirHits = %d, want 1 (must skip same-host duplicate and redundant 2nd pass on blocked host)", got)
	}
}

func TestDownloadRangeZeroByteNetworkSkipsSameHostDifferentQueryRefresh(t *testing.T) {
	t.Parallel()
	var deadHits atomic.Int32
	deadMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deadHits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer deadMirror.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.SetBackoffScale(time.Millisecond)

	dir := t.TempDir()
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "bilibili",
		Kind:     "video",
		TargetID: "BV1deadhost1",
		ItemDir:  dir,
	})
	testutil.NoError(t, err)

	var refreshCalls atomic.Int32
	_, _, err = mgr.downloadStreamWithRefresh(
		context.Background(),
		[]string{deadMirror.URL + "/v.m4s?deadline=1000&trid=aaa"},
		filepath.Join(dir, ".trace-P01.video-120-7.m4s"),
		&task,
		func() ([]string, error) {
			refreshCalls.Add(1)
			// Fresh signature/query on the exact same dead host must NOT trigger 5 more retries.
			return []string{deadMirror.URL + "/v.m4s?deadline=2000&trid=bbb"}, nil
		},
	)
	var np *networkPauseError
	if !errors.As(err, &np) {
		t.Fatalf("err = %v, want *networkPauseError", err)
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want 1", got)
	}
	if got := deadHits.Load(); got != 5 {
		t.Fatalf("deadHits = %d, want 5 (must not waste 5 extra retries on same dead host with new query)", got)
	}
}

func TestBilibiliDASHFallbackToSameTierCodec(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(180, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(281)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	shortVideo, err := BuildSyntheticVideoM4S(90, 30)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name            string
		failPrimaryAs   string
		wantAVCHits     int32
		missingCodecIDs bool
	}{
		{name: "ShortVideoWithoutCodecIDs", failPrimaryAs: "short", wantAVCHits: 1, missingCodecIDs: true},
		{name: "CompleteButShortVideo", failPrimaryAs: "short", wantAVCHits: 1},
		{name: "Blocked302RedirectFallsBackToSameTierCodec", failPrimaryAs: "redirect", wantAVCHits: 1},
		{name: "ZeroByteNetworkErrorFallsBackToSameTierCodec", failPrimaryAs: "network", wantAVCHits: 5},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var avcHits, av1Hits, playCalls atomic.Int32
			avcDeadMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				avcHits.Add(1)
				if tc.failPrimaryAs == "short" {
					http.ServeContent(w, r, "short.m4s", time.Time{}, bytes.NewReader(shortVideo))
					return
				}
				if tc.failPrimaryAs == "redirect" {
					http.Redirect(w, r, "https://off-allowlist-edge.example.net/v120-avc.m4s", http.StatusFound)
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer avcDeadMirror.Close()

			var apiSrvURL string
			mux := http.NewServeMux()
			mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid":     "BV1fbcodec01",
						"aid":      770001,
						"title":    "Synthetic 4K Codec Fallback",
						"desc":     "desc",
						"pic":      apiSrvURL + "/media/cover.jpg",
						"pubdate":  1700000000,
						"duration": 6,
						"owner":    map[string]any{"mid": 7701, "name": "SynthAuthor", "face": apiSrvURL + "/media/face.jpg"},
						"pages": []map[string]any{
							{"cid": 770101, "page": 1, "part": "P1", "duration": 6},
						},
					},
				})
			})
			mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
				call := playCalls.Add(1)
				avcID, av1ID := 7, 13
				if tc.missingCodecIDs {
					avcID, av1ID = 0, 0
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"quality":        120,
						"timelength":     6000,
						"accept_format":  "dash",
						"accept_quality": []int{120, 80},
						"dash": map[string]any{
							"duration": 6,
							"video": []map[string]any{
								{
									"id":        120,
									"codecid":   avcID,
									"codecs":    "avc1.640034",
									"width":     2160,
									"height":    3840,
									"bandwidth": 13000000,
									"frameRate": "60.000",
									"baseUrl":   "https://off-allowlist-base.example.net/v120-avc.m4s",
									"backupUrl": []string{fmt.Sprintf("%s/v120-avc.m4s?deadline=%d", avcDeadMirror.URL, call)},
								},
								{
									"id":        120,
									"codecid":   av1ID,
									"codecs":    "av01.0.13M.08",
									"width":     2160,
									"height":    3840,
									"bandwidth": 3000000,
									"frameRate": "60.000",
									"baseUrl":   fmt.Sprintf("%s/media/v120-av1.m4s?deadline=%d", apiSrvURL, call),
								},
								{
									"id":        80,
									"codecid":   7,
									"codecs":    "avc1.640032",
									"width":     1080,
									"height":    1920,
									"bandwidth": 2000000,
									"frameRate": "30.000",
									"baseUrl":   apiSrvURL + "/media/v80-avc.m4s",
								},
							},
							"audio": []map[string]any{
								{
									"id":        30280,
									"codecs":    "mp4a.40.2",
									"bandwidth": 192000,
									"baseUrl":   apiSrvURL + "/media/a192.m4s",
								},
							},
						},
					},
				})
			})
			mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "image/jpeg")
				_, _ = w.Write([]byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01})
			})
			mux.HandleFunc("/media/v120-av1.m4s", func(w http.ResponseWriter, r *http.Request) {
				av1Hits.Add(1)
				w.Header().Set("Content-Type", "video/mp4")
				http.ServeContent(w, r, "v120-av1.m4s", time.Time{}, bytes.NewReader(vBytes))
			})
			mux.HandleFunc("/media/a192.m4s", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "audio/mp4")
				http.ServeContent(w, r, "a192.m4s", time.Time{}, bytes.NewReader(aBytes))
			})
			mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/octet-stream")
				_, _ = w.Write(testEncodeDmSegMobileReply(nil))
			})
			mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"bvid": "BV1fbcodec01", "cid": 770101},
				})
			})

			mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
			apiSrvURL = srv.URL
			mgr.SetBackoffScale(time.Millisecond)
			cfg := mgr.dlSettings
			cfg.PreferredVideoCodec = "avc"
			cfg.CodecOrder = []string{"avc", "av1", "hevc"}
			mgr.UpdateSettings(cfg)

			task := Task{
				TaskID:   "dl-fallback-" + tc.failPrimaryAs,
				Site:     "bilibili",
				Kind:     "video",
				TargetID: "BV1fbcodec01",
				Page:     1,
			}
			if err := mgr.executeVideoTask(context.Background(), &task); err != nil {
				t.Fatalf("executeVideoTask failed: %v", err)
			}
			if got := avcHits.Load(); got != tc.wantAVCHits {
				t.Fatalf("avcDeadMirror hits = %d, want %d", got, tc.wantAVCHits)
			}
			if got := av1Hits.Load(); got < 1 {
				t.Fatalf("expected same-tier AV1 fallback stream downloaded, got %d hits", got)
			}
			if got := playCalls.Load(); got > 2 {
				t.Fatalf("PlayURL calls = %d, want <= 2 (initial + at most 1 refresh per part)", got)
			}

			meta, ok, err := libStore.GetItem("BV1fbcodec01")
			if err != nil || !ok {
				t.Fatalf("GetItem(BV1fbcodec01) = (ok=%v, err=%v)", ok, err)
			}
			if meta.Status != "complete" || len(meta.Parts) != 1 {
				t.Fatalf("meta status=%q parts=%d, want complete with 1 part", meta.Status, len(meta.Parts))
			}
			if meta.Parts[0].Video.Quality != 120 || meta.Parts[0].Video.CodecID != 13 || meta.Parts[0].Video.Codecs != "av01.0.13M.08" {
				t.Fatalf("part.Video = %+v, want qn=120 codecid=13 codecs=av01.0.13M.08", meta.Parts[0].Video)
			}
			for _, f := range task.Files {
				if strings.Contains(f.Path, "video-120-7.m4s") {
					t.Fatalf("abandoned primary codec staging entry lingered in task.Files: %+v", task.Files)
				}
			}
		})
	}
}

func TestBilibiliDASHPartialProgressDoesNotSwitchCodec(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	if len(vBytes) < 2048 {
		t.Fatalf("synthetic video unexpectedly small: %d bytes", len(vBytes))
	}

	var avcCalls, av1Calls atomic.Int32
	var apiSrvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1partkeep1",
				"aid":      770002,
				"title":    "Synthetic Partial Checkpoint",
				"desc":     "desc",
				"pic":      apiSrvURL + "/media/cover.jpg",
				"pubdate":  1700000000,
				"duration": 2,
				"owner":    map[string]any{"mid": 7702, "name": "SynthAuthor2", "face": apiSrvURL + "/media/face.jpg"},
				"pages": []map[string]any{
					{"cid": 770201, "page": 1, "part": "P1", "duration": 2},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        120,
				"timelength":     2000,
				"accept_format":  "dash",
				"accept_quality": []int{120},
				"dash": map[string]any{
					"duration": 2,
					"video": []map[string]any{
						{
							"id":        120,
							"codecid":   7,
							"codecs":    "avc1.640034",
							"width":     2160,
							"height":    3840,
							"bandwidth": 13000000,
							"frameRate": "60.000",
							"baseUrl":   apiSrvURL + "/media/v120-avc.m4s",
						},
						{
							"id":        120,
							"codecid":   13,
							"codecs":    "av01.0.13M.08",
							"width":     2160,
							"height":    3840,
							"bandwidth": 3000000,
							"frameRate": "60.000",
							"baseUrl":   apiSrvURL + "/media/v120-av1.m4s",
						},
					},
				},
			},
		})
	})
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write([]byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01})
	})
	mux.HandleFunc("/media/v120-avc.m4s", func(w http.ResponseWriter, r *http.Request) {
		if avcCalls.Add(1) == 1 {
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-1023/%d", len(vBytes)))
			w.Header().Set("Content-Length", "1024")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write(vBytes[:1024])
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	mux.HandleFunc("/media/v120-av1.m4s", func(w http.ResponseWriter, r *http.Request) {
		av1Calls.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "v120-av1.m4s", time.Time{}, bytes.NewReader(vBytes))
	})

	mgr, _, srv := setupDownloadEnv(t, mux, 1)
	apiSrvURL = srv.URL
	mgr.SetChunkSize(1024)
	mgr.SetBackoffScale(time.Millisecond)
	cfg := mgr.dlSettings
	cfg.PreferredVideoCodec = "avc"
	cfg.CodecOrder = []string{"avc", "av1", "hevc"}
	mgr.UpdateSettings(cfg)

	task := Task{
		TaskID:   "dl-partial-keep",
		Site:     "bilibili",
		Kind:     "video",
		TargetID: "BV1partkeep1",
		Page:     1,
	}
	err = mgr.executeVideoTask(context.Background(), &task)
	var np *networkPauseError
	if !errors.As(err, &np) {
		t.Fatalf("executeVideoTask err = %v, want *networkPauseError", err)
	}
	if got := av1Calls.Load(); got != 0 {
		t.Fatalf("av1Calls = %d, want 0 (must NOT switch codec after partial >0 byte progress)", got)
	}
	partPath := filepath.Join(task.ItemDir, ".trace-P01.video-120-7.m4s.part")
	info, statErr := os.Stat(partPath)
	if statErr != nil || info.Size() != 1024 {
		t.Fatalf("expected 1024-byte .part checkpoint preserved, stat=(%v, %v)", info, statErr)
	}
}

func TestBilibiliConflictReplaceZeroByteFallbackToSameTierCodec(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var avcHits, hevcHits atomic.Int32
	avcBadMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		avcHits.Add(1)
		http.Redirect(w, r, "https://off-allowlist-edge.example.net/v120-avc.m4s", http.StatusFound)
	}))
	defer avcBadMirror.Close()

	var apiSrvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        120,
				"timelength":     2000,
				"accept_format":  "dash",
				"accept_quality": []int{120},
				"dash": map[string]any{
					"duration": 2,
					"video": []map[string]any{
						{
							"id":        120,
							"codecid":   7,
							"codecs":    "avc1.640034",
							"width":     2160,
							"height":    3840,
							"bandwidth": 13000000,
							"frameRate": "60.000",
							"baseUrl":   avcBadMirror.URL + "/v120-avc.m4s",
						},
						{
							"id":        120,
							"codecid":   12,
							"codecs":    "hvc1.1.6.L153.90",
							"width":     2160,
							"height":    3840,
							"bandwidth": 5200000,
							"frameRate": "60.000",
							"baseUrl":   apiSrvURL + "/media/v120-hevc.m4s",
						},
					},
					"audio": []map[string]any{
						{
							"id":        30280,
							"codecs":    "mp4a.40.2",
							"bandwidth": 192000,
							"baseUrl":   apiSrvURL + "/media/a192.m4s",
						},
					},
				},
			},
		})
	})
	mux.HandleFunc("/media/v120-hevc.m4s", func(w http.ResponseWriter, r *http.Request) {
		hevcHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "v120-hevc.m4s", time.Time{}, bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/a192.m4s", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "audio/mp4")
		http.ServeContent(w, r, "a192.m4s", time.Time{}, bytes.NewReader(aBytes))
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(testEncodeDmSegMobileReply(nil))
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"bvid": "BV1replace01", "cid": 770301},
		})
	})

	mgr, _, srv := setupDownloadEnv(t, mux, 1)
	apiSrvURL = srv.URL
	mgr.SetBackoffScale(time.Millisecond)
	cfg := mgr.dlSettings
	cfg.PreferredVideoCodec = "avc"
	cfg.CodecOrder = []string{"avc", "av1", "hevc"}
	cfg.SaveDanmaku = false
	cfg.SaveSubtitles = false
	mgr.UpdateSettings(cfg)

	stageDir := t.TempDir()
	parent := Task{TaskID: "dl-replace-fb", Site: "bilibili", Kind: "video", TargetID: "BV1replace01"}
	part, files, err := mgr.stageSingleBilibiliPart(
		context.Background(),
		&parent,
		"BV1replace01",
		770003,
		site.VideoPage{CID: 770301, Page: 1, Title: "P1", Duration: 2},
		site.PlaySelectionOptions{PreferredCodec: "avc", CodecOrder: []string{"avc", "av1", "hevc"}, TargetQn: 127},
		cfg,
		stageDir,
		false,
		library.VideoPartRecord{},
		"",
		library.ItemMetadata{},
	)
	if err != nil {
		t.Fatalf("stageSingleBilibiliPart failed: %v", err)
	}
	if avcHits.Load() != 1 || hevcHits.Load() < 1 {
		t.Fatalf("hits avc=%d hevc=%d, want avc=1 hevc>=1", avcHits.Load(), hevcHits.Load())
	}
	if part.Video.Quality != 120 || part.Video.CodecID != 12 || part.Video.Codecs != "hvc1.1.6.L153.90" {
		t.Fatalf("staged part.Video = %+v, want qn=120 codecid=12", part.Video)
	}
	if len(files) == 0 {
		t.Fatal("expected staged video media file")
	}
}

func TestDownloadRangeMixedRecoverableAndBlockedRedirectRefreshesAndResumes(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("synthetic-mixed-recovery-"), 128)

	t.Run("403ThenOffAllowlist302RefreshesSameHostFreshSig", func(t *testing.T) {
		var mirror403Calls, redirCalls atomic.Int32
		mirror403 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mirror403Calls.Add(1)
			if r.URL.Query().Get("sig") == "fresh" {
				w.Header().Set("Content-Type", "video/mp4")
				http.ServeContent(w, r, "stream.m4s", time.Time{}, bytes.NewReader(payload))
				return
			}
			w.WriteHeader(http.StatusForbidden)
		}))
		defer mirror403.Close()

		redirMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirCalls.Add(1)
			http.Redirect(w, r, "https://blocked-edge.example.net/v.m4s", http.StatusFound)
		}))
		defer redirMirror.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetBackoffScale(time.Millisecond)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{Site: "bilibili", Kind: "video", TargetID: "BV1mix403a", ItemDir: dir})
		testutil.NoError(t, err)

		var refreshCalls atomic.Int32
		n, _, err := mgr.downloadStreamWithRefresh(
			context.Background(),
			[]string{mirror403.URL + "/v.m4s?sig=expired", redirMirror.URL + "/v.m4s?sig=expired"},
			filepath.Join(dir, ".trace-P01.video-120-7.m4s"),
			&task,
			func() ([]string, error) {
				refreshCalls.Add(1)
				return []string{mirror403.URL + "/v.m4s?sig=fresh"}, nil
			},
		)
		if err != nil {
			t.Fatalf("expected 403+302 mix to trigger refresh and succeed, got: %v", err)
		}
		if n != int64(len(payload)) || refreshCalls.Load() != 1 || mirror403Calls.Load() != 2 || redirCalls.Load() != 1 {
			t.Fatalf("unexpected counts n=%d refresh=%d m403=%d redir=%d", n, refreshCalls.Load(), mirror403Calls.Load(), redirCalls.Load())
		}
	})

	t.Run("503ThenOffAllowlist302RefreshesToHealthyMirror", func(t *testing.T) {
		var mirror503Calls, redirCalls, healthyCalls atomic.Int32
		mirror503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mirror503Calls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer mirror503.Close()

		redirMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			redirCalls.Add(1)
			http.Redirect(w, r, "https://blocked-edge.example.net/v.m4s", http.StatusFound)
		}))
		defer redirMirror.Close()

		healthyMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			healthyCalls.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "stream.m4s", time.Time{}, bytes.NewReader(payload))
		}))
		defer healthyMirror.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetBackoffScale(time.Millisecond)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{Site: "bilibili", Kind: "video", TargetID: "BV1mix503a", ItemDir: dir})
		testutil.NoError(t, err)

		var refreshCalls atomic.Int32
		n, _, err := mgr.downloadStreamWithRefresh(
			context.Background(),
			[]string{mirror503.URL + "/v.m4s?sig=1", redirMirror.URL + "/v.m4s?sig=1"},
			filepath.Join(dir, ".trace-P01.video-120-7.m4s"),
			&task,
			func() ([]string, error) {
				refreshCalls.Add(1)
				return []string{healthyMirror.URL + "/v.m4s?sig=2"}, nil
			},
		)
		if err != nil {
			t.Fatalf("expected 503+302 mix to trigger refresh and succeed, got: %v", err)
		}
		if n != int64(len(payload)) || refreshCalls.Load() != 1 || mirror503Calls.Load() != 1 || redirCalls.Load() != 1 || healthyCalls.Load() != 1 {
			t.Fatalf("unexpected counts n=%d refresh=%d m503=%d redir=%d healthy=%d",
				n, refreshCalls.Load(), mirror503Calls.Load(), redirCalls.Load(), healthyCalls.Load())
		}
	})

	t.Run("MidStreamOffsetGt0AllBlockedRedirectRefreshesAndResumes", func(t *testing.T) {
		var seg1Calls, healthyCalls atomic.Int32
		flakyMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if seg1Calls.Add(1) == 1 {
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-1023/%d", len(payload)))
				w.Header().Set("Content-Length", "1024")
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(payload[:1024])
				return
			}
			http.Redirect(w, r, "https://blocked-edge.example.net/v.m4s", http.StatusFound)
		}))
		defer flakyMirror.Close()

		healthyMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			healthyCalls.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "stream.m4s", time.Time{}, bytes.NewReader(payload))
		}))
		defer healthyMirror.Close()

		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		mgr.SetChunkSize(1024)
		mgr.SetBackoffScale(time.Millisecond)
		dir := t.TempDir()
		task, err := mgr.enqueueSingleTask(Task{Site: "bilibili", Kind: "video", TargetID: "BV1mid302a", ItemDir: dir})
		testutil.NoError(t, err)

		var refreshCalls atomic.Int32
		finalPath := filepath.Join(dir, ".trace-P01.video-120-7.m4s")
		n, _, err := mgr.downloadStreamWithRefresh(
			context.Background(),
			[]string{flakyMirror.URL + "/v.m4s?sig=1"},
			finalPath,
			&task,
			func() ([]string, error) {
				refreshCalls.Add(1)
				return []string{healthyMirror.URL + "/v.m4s?sig=2"}, nil
			},
		)
		if err != nil {
			t.Fatalf("expected offset>0 blocked redirect to refresh and resume, got: %v", err)
		}
		if n != int64(len(payload)) || refreshCalls.Load() != 1 || healthyCalls.Load() < 1 {
			t.Fatalf("unexpected counts n=%d refresh=%d healthy=%d", n, refreshCalls.Load(), healthyCalls.Load())
		}
		got, err := os.ReadFile(finalPath)
		if err != nil || !bytes.Equal(got, payload) {
			t.Fatalf("resumed file bytes mismatch: err=%v len=%d", err, len(got))
		}
	})
}

func TestDownloadRangeDialTimePrivateIPBlockStopsImmediatelyWithoutRotation(t *testing.T) {
	t.Parallel()
	var secondCandidateHits atomic.Int32
	goodMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondCandidateHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write([]byte("must-not-be-reached"))
	}))
	defer goodMirror.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.SetBackoffScale(time.Millisecond)
	dir := t.TempDir()
	task, err := mgr.enqueueSingleTask(Task{Site: "bilibili", Kind: "video", TargetID: "BV1privip1", ItemDir: dir})
	testutil.NoError(t, err)

	spec := mgr.bilibiliRangeSpec()
	spec.validateURL = nil
	spec.doRequest = func(req *http.Request) (*http.Response, error) {
		if req.URL.Host == "private-target.bilivideo.com" {
			// Simulate GuardedMediaDialer private/loopback IP block (resp == nil, redirectBlocked == false).
			return nil, &site.Error{Site: site.Bilibili, Kind: site.ErrKindBlocked, Message: "已拦截内网或回环媒体节点地址"}
		}
		return http.DefaultClient.Do(req)
	}

	_, _, _, err = mgr.downloadRange(
		context.Background(),
		spec,
		[]string{"https://private-target.bilivideo.com/v.m4s", goodMirror.URL + "/v.m4s"},
		filepath.Join(dir, ".trace-P01.video-120-7.m4s"),
		&task,
	)
	if !site.IsKind(err, site.ErrKindBlocked) {
		t.Fatalf("err = %v, want ErrKindBlocked", err)
	}
	if got := secondCandidateHits.Load(); got != 0 {
		t.Fatalf("secondCandidateHits = %d, want 0 (dial-time private-IP block must stop immediately without rotation)", got)
	}
}

func TestFailedHostNormalizationAndRefreshDeduplication(t *testing.T) {
	t.Parallel()
	// Explicit :443 failed host must match refreshed bare host, and vice versa.
	var failedFromExplicit443 hostKeySet
	failedFromExplicit443.addFailure("https://upos-sz-mirrorhw.bilivideo.com:443/v.m4s?sig=old", "upos-sz-mirrorhw.bilivideo.com")
	if !allValidURLsOnFailedHosts([]string{"https://upos-sz-mirrorhw.bilivideo.com/v.m4s?sig=new"}, failedFromExplicit443, nil) {
		t.Fatal("expected :443 failed host to match refreshed bare host")
	}
	if allValidURLsOnFailedHosts([]string{
		"https://upos-sz-mirrorhw.bilivideo.com/v.m4s?sig=new",
		"https://cn-edge-01.bilivideo.com/v.m4s?sig=new",
	}, failedFromExplicit443, nil) {
		t.Fatal("healthy different host must NOT be treated as already failed")
	}

	var failedFromBare hostKeySet
	failedFromBare.addFailure("https://upos-sz-mirrorhw.bilivideo.com/v.m4s?sig=old", "upos-sz-mirrorhw.bilivideo.com")
	if !allValidURLsOnFailedHosts([]string{"https://upos-sz-mirrorhw.bilivideo.com:443/v.m4s?sig=new"}, failedFromBare, nil) {
		t.Fatal("expected bare failed host to match refreshed :443 host")
	}

	// Non-default ports (e.g. :8080 vs :8081 or ephemeral localhost ports) stay distinct.
	var failedNonDefault hostKeySet
	failedNonDefault.addFailure("http://127.0.0.1:50001/v.m4s", "127.0.0.1")
	if !allValidURLsOnFailedHosts([]string{"http://127.0.0.1:50001/v.m4s?sig=new"}, failedNonDefault, nil) {
		t.Fatal("expected exact non-default port host to match")
	}
	if allValidURLsOnFailedHosts([]string{"http://127.0.0.1:50002/v.m4s?sig=new"}, failedNonDefault, nil) {
		t.Fatal("different non-default port must NOT be treated as already failed")
	}
}

func TestSanitizeDownloadLogCauseTruncatesByUTF8Runes(t *testing.T) {
	t.Parallel()
	longCJK := errors.New(strings.Repeat("媒体节点跳转被拦截原因", 40)) // 400 runes (> 240)
	got := sanitizeDownloadLogCause(longCJK)
	if !utf8.ValidString(got) {
		t.Fatalf("sanitizeDownloadLogCause produced invalid UTF-8: %q", got)
	}
	if gotRunes := len([]rune(got)); gotRunes != 240 {
		t.Fatalf("rune length = %d, want 240", gotRunes)
	}
}
