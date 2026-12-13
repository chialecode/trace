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

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

func TestManagerHostCooldownDeprioritizesAcrossTasksRecoversExpiresAndBounds(t *testing.T) {
	t.Parallel()
	payload := bytes.Repeat([]byte("synthetic-vod-stream-"), 128)

	var badRedirect atomic.Bool
	badRedirect.Store(true)
	var badHits, goodHits, notFoundHits atomic.Int32

	badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badHits.Add(1)
		if badRedirect.Load() {
			http.Redirect(w, r, "https://off-allowlist-edge.example.net/v.m4s?sig=secret", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "stream.m4s", time.Time{}, bytes.NewReader(payload))
	}))
	defer badMirror.Close()

	goodMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "stream.m4s", time.Time{}, bytes.NewReader(payload))
	}))
	defer goodMirror.Close()

	notFoundMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		notFoundHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer notFoundMirror.Close()

	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	mgr.SetBackoffScale(time.Millisecond)

	var clockMu sync.Mutex
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	})
	advance := func(d time.Duration) {
		clockMu.Lock()
		now = now.Add(d)
		clockMu.Unlock()
	}

	dir := t.TempDir()
	runFile := func(name string, urls []string) {
		t.Helper()
		task := Task{Site: "bilibili", Kind: "video", TargetID: "BV1cool0001", ItemDir: dir}
		n, _, err := mgr.downloadFileWithRange(context.Background(), urls, filepath.Join(dir, name), &task)
		if err != nil || n != int64(len(payload)) {
			t.Fatalf("downloadFileWithRange(%s) = (%d, %v), want (%d, nil)", name, n, err, len(payload))
		}
	}

	// 1. Task 1 hits badMirror (302 off-allowlist) once, rotates to goodMirror, and cools down badMirror.
	runFile(".trace-P01.video-80-7.m4s", []string{badMirror.URL + "/t1.m4s", goodMirror.URL + "/t1.m4s"})
	if badHits.Load() != 1 || goodHits.Load() != 1 {
		t.Fatalf("after task 1: badHits=%d goodHits=%d, want 1/1", badHits.Load(), goodHits.Load())
	}

	// 2. Subsequent task tries goodMirror FIRST -> 0 additional hits on badMirror!
	runFile(".trace-P01.audio-30280.m4s", []string{badMirror.URL + "/t2.m4s", goodMirror.URL + "/t2.m4s"})
	if badHits.Load() != 1 || goodHits.Load() != 2 {
		t.Fatalf("after task 2: badHits=%d goodHits=%d, want 1/2 (badMirror should be cooled down)", badHits.Load(), goodHits.Load())
	}

	// 3. Per-site isolation: bilibili cooldown must NOT affect douyin ordering.
	douyinOrdered := mgr.orderMediaURLsByHealth(site.Douyin, []string{badMirror.URL + "/d.mp4", goodMirror.URL + "/d.mp4"})
	if douyinOrdered[0] != badMirror.URL+"/d.mp4" {
		t.Fatalf("bilibili cooldown leaked into douyin order: %v", douyinOrdered)
	}

	// 4. Resource-level 404 must NOT poison host cooldown across tasks.
	runFile(".trace-P01.video-80-12.m4s", []string{notFoundMirror.URL + "/missing.m4s", goodMirror.URL + "/ok.m4s"})
	orderedAfter404 := mgr.orderMediaURLsByHealth(site.Bilibili, []string{notFoundMirror.URL + "/other.m4s", goodMirror.URL + "/other.m4s"})
	if orderedAfter404[0] != notFoundMirror.URL+"/other.m4s" {
		t.Fatalf("404 resource error falsely cooled down host across tasks: %v", orderedAfter404)
	}
	if notFoundHits.Load() != 1 {
		t.Fatalf("notFoundHits = %d, want 1", notFoundHits.Load())
	}

	// 5. Recovery: when badMirror is tried alone and succeeds, cooldown clears immediately.
	badRedirect.Store(false)
	runFile(".trace-P01.video-80-13.m4s", []string{badMirror.URL + "/recover.m4s"})
	if badHits.Load() != 2 {
		t.Fatalf("expected badMirror tried when sole candidate, hits=%d", badHits.Load())
	}
	orderedAfterRecover := mgr.orderMediaURLsByHealth(site.Bilibili, []string{badMirror.URL + "/t4.m4s", goodMirror.URL + "/t4.m4s"})
	if orderedAfterRecover[0] != badMirror.URL+"/t4.m4s" {
		t.Fatalf("recovered host remained cooled down: %v", orderedAfterRecover)
	}

	// 6. TTL expiry, transport 5xx cooldown (shorter 5m TTL never shortens 15m redirect TTL), and :443 normalization.
	mgr.noteFailedMediaHost(site.Bilibili, "https://upos-sz-mirrorhw.bilivideo.com:443/v.m4s", mediaHostRedirectBlockedTTL)
	// A subsequent 5m transport failure on the same host must NOT shorten the 15m redirect-block cooldown.
	mgr.noteFailedMediaHost(site.Bilibili, "https://upos-sz-mirrorhw.bilivideo.com/v.m4s", mediaHostTransportFailedTTL)
	cooledOrder := mgr.orderMediaURLsByHealth(site.Bilibili, []string{
		"https://upos-sz-mirrorhw.bilivideo.com/v2.m4s",
		"https://upos-sz-mirrorcos.bilivideo.com/v2.m4s",
	})
	if !strings.Contains(cooledOrder[0], "mirrorcos") {
		t.Fatalf("expected :443 cooldown to deprioritize bare host, got %v", cooledOrder)
	}
	advance(mediaHostTransportFailedTTL + time.Second)
	stillCooled := mgr.orderMediaURLsByHealth(site.Bilibili, []string{
		"https://upos-sz-mirrorhw.bilivideo.com/v2b.m4s",
		"https://upos-sz-mirrorcos.bilivideo.com/v2b.m4s",
	})
	if !strings.Contains(stillCooled[0], "mirrorcos") {
		t.Fatalf("5m transport failure shortened 15m redirect-block cooldown: %v", stillCooled)
	}
	advance(mediaHostRedirectBlockedTTL)
	expiredOrder := mgr.orderMediaURLsByHealth(site.Bilibili, []string{
		"https://upos-sz-mirrorhw.bilivideo.com/v3.m4s",
		"https://upos-sz-mirrorcos.bilivideo.com/v3.m4s",
	})
	if !strings.Contains(expiredOrder[0], "mirrorhw") {
		t.Fatalf("expected expired cooldown to restore original order, got %v", expiredOrder)
	}

	// 7. Bounded table capacity: inserting > mediaHostCooldownMaxEntries keeps size capped.
	for i := 0; i < mediaHostCooldownMaxEntries+64; i++ {
		advance(time.Millisecond)
		mgr.noteFailedMediaHost(site.Bilibili, fmt.Sprintf("https://edge-%04d.bilivideo.com/v.m4s", i), mediaHostTransportFailedTTL)
	}
	mgr.hostCooldownMu.Lock()
	gotLen := len(mgr.hostCooldowns)
	_, oldestKept := mgr.hostCooldowns[mediaHostCooldownKey{site: site.Bilibili, host: "edge-0000.bilivideo.com"}]
	_, newestKept := mgr.hostCooldowns[mediaHostCooldownKey{site: site.Bilibili, host: fmt.Sprintf("edge-%04d.bilivideo.com", mediaHostCooldownMaxEntries+63)}]
	mgr.hostCooldownMu.Unlock()
	if gotLen > mediaHostCooldownMaxEntries {
		t.Fatalf("hostCooldowns exceeded cap: len=%d max=%d", gotLen, mediaHostCooldownMaxEntries)
	}
	if oldestKept || !newestKept {
		t.Fatalf("eviction did not drop oldest / retain newest: oldestKept=%v newestKept=%v", oldestKept, newestKept)
	}
}

func TestBilibiliDASHAudioFallbackOnBlockedRedirectAndUnavailable(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	type tcSpec struct {
		name            string
		bvid            string
		preferLossless  bool
		hasFlac         bool
		flacMode        string // "ok" or "redirect"
		a30280Mode      string // "ok", "redirect", "404"
		a30232Mode      string // "ok", "404"
		a30216Mode      string // "ok"
		wantAudioQ      int
		wantSidecarPath string
		wantUpgrade     bool
	}

	cases := []tcSpec{
		{
			name:        "Blocked302RedirectFallsBackFrom30280To30232",
			bvid:        "BV1audfb0001",
			a30280Mode:  "redirect",
			a30232Mode:  "ok",
			a30216Mode:  "ok",
			wantAudioQ:  30232,
			wantUpgrade: true,
		},
		{
			name:        "Unavailable404FallsBackThrough30232To30216",
			bvid:        "BV1audfb0002",
			a30280Mode:  "redirect",
			a30232Mode:  "404",
			a30216Mode:  "ok",
			wantAudioQ:  30216,
			wantUpgrade: true,
		},
		{
			name:            "HighTierSidecarSavedAndCompatAACFallsBackTo30232",
			bvid:            "BV1audfb0003",
			preferLossless:  true,
			hasFlac:         true,
			flacMode:        "ok",
			a30280Mode:      "redirect",
			a30232Mode:      "ok",
			wantAudioQ:      30251,
			wantSidecarPath: "P01.audio-30251.m4a",
			wantUpgrade:     false,
		},
		{
			name:           "HighTierRedirectBlockedFallsBackToStandardAACOnFreshDownload",
			bvid:           "BV1audfb0004",
			preferLossless: true,
			hasFlac:        true,
			flacMode:       "redirect",
			a30280Mode:     "ok",
			a30232Mode:     "ok",
			wantAudioQ:     30280,
			wantUpgrade:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var badMirrorHits atomic.Int32
			badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				badMirrorHits.Add(1)
				http.Redirect(w, r, "https://off-allowlist-audio.example.net/a.m4s?sig=secret", http.StatusFound)
			}))
			defer badMirror.Close()

			var apiURL string
			urlForMode := func(mode, okPath string) string {
				switch mode {
				case "redirect":
					return badMirror.URL + okPath
				case "404":
					return apiURL + "/missing" + okPath
				default:
					return apiURL + okPath
				}
			}

			mux := http.NewServeMux()
			mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid":     tc.bvid,
						"aid":      920001,
						"title":    "Synthetic Audio Fallback",
						"duration": 2,
						"owner":    map[string]any{"mid": 92001, "name": "SynthAudio"},
						"pages":    []map[string]any{{"cid": 920101, "page": 1, "part": "P1", "duration": 2}},
					},
				})
			})
			mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
				audios := []map[string]any{
					{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": urlForMode(tc.a30280Mode, "/media/a30280.m4s")},
					// Put badMirror first on 30232's backup list when 30232 is "ok" and 30280 was "redirect"
					// to verify host cooldown already deprioritizes badMirror before 30232 even runs!
					func() map[string]any {
						m := map[string]any{"id": 30232, "codecs": "mp4a.40.2", "bandwidth": 132000, "baseUrl": urlForMode(tc.a30232Mode, "/media/a30232.m4s")}
						if tc.a30280Mode == "redirect" && tc.a30232Mode == "ok" {
							m["baseUrl"] = badMirror.URL + "/media/a30232-bad.m4s"
							m["backupUrl"] = []string{apiURL + "/media/a30232.m4s"}
						}
						return m
					}(),
				}
				if tc.a30216Mode != "" {
					audios = append(audios, map[string]any{"id": 30216, "codecs": "mp4a.40.2", "bandwidth": 64000, "baseUrl": urlForMode(tc.a30216Mode, "/media/a30216.m4s")})
				}
				dash := map[string]any{
					"duration": 2,
					"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1.640032", "width": 1920, "height": 1080, "baseUrl": apiURL + "/media/video.m4s"}},
					"audio":    audios,
				}
				if tc.hasFlac {
					dash["flac"] = map[string]any{
						"display": true,
						"audio": map[string]any{
							"id":        30251,
							"codecs":    "fLaC",
							"bandwidth": 900000,
							"baseUrl":   urlForMode(tc.flacMode, "/media/flac.m4s"),
						},
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"quality":        80,
						"timelength":     2000,
						"accept_format":  "dash",
						"accept_quality": []int{80},
						"dash":           dash,
					},
				})
			})
			mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
				serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
			})
			for _, p := range []string{"/media/a30280.m4s", "/media/a30232.m4s", "/media/a30216.m4s", "/media/flac.m4s"} {
				mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
					serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
				})
			}
			mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
			})
			mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": tc.bvid, "cid": 920101}})
			})

			mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
			apiURL = srv.URL
			mgr.SetBackoffScale(time.Millisecond)
			cfg := mgr.dlSettings
			cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
			cfg.PreferLosslessAudio = tc.preferLossless
			mgr.UpdateSettings(cfg)

			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := mgr.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer mgr.Stop()

			tasks, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: tc.bvid})
			if err != nil || len(tasks) != 1 {
				t.Fatalf("EnqueueVideo = (%+v, %v)", tasks, err)
			}
			done := waitForTaskStatus(t, mgr, tasks[0].TaskID, "completed", 10*time.Second)
			if done.ErrorKind != "" {
				t.Fatalf("task recorded error: %+v", done)
			}

			meta, ok, err := libStore.GetItem(tc.bvid)
			if err != nil || !ok || meta.Status != "complete" || len(meta.Missing) != 0 || len(meta.Parts) != 1 {
				t.Fatalf("unexpected manifest: ok=%v err=%v meta=%+v", ok, err, meta)
			}
			part := meta.Parts[0]
			if part.Audio.Quality != tc.wantAudioQ {
				t.Fatalf("part.Audio.Quality = %d, want %d (part=%+v)", part.Audio.Quality, tc.wantAudioQ, part.Audio)
			}
			if tc.wantSidecarPath != "" {
				if part.Audio.SavedAs != tc.wantSidecarPath {
					t.Fatalf("part.Audio.SavedAs = %q, want %q", part.Audio.SavedAs, tc.wantSidecarPath)
				}
				if _, sErr := os.Stat(filepath.Join(meta.ItemDir, tc.wantSidecarPath)); sErr != nil {
					t.Fatalf("expected sidecar %s on disk: %v", tc.wantSidecarPath, sErr)
				}
			} else if part.Audio.SavedAs != "P01.mp4" {
				t.Fatalf("part.Audio.SavedAs = %q, want P01.mp4", part.Audio.SavedAs)
			}
			if meta.UpgradeAvailable != tc.wantUpgrade {
				t.Fatalf("meta.UpgradeAvailable = %v, want %v", meta.UpgradeAvailable, tc.wantUpgrade)
			}
			summary, iErr := InspectMP4File(filepath.Join(meta.ItemDir, "P01.mp4"))
			if iErr != nil || summary.TrackCount != 2 || !summary.MoovBeforeMdat {
				t.Fatalf("expected 2-track non-silent progressive P01.mp4, got summary=%+v err=%v", summary, iErr)
			}
			if tc.a30280Mode == "redirect" && tc.a30232Mode == "ok" && badMirrorHits.Load() != 1 {
				t.Fatalf("badMirrorHits = %d, want 1 (host cooldown should skip badMirror on 30232 fallback)", badMirrorHits.Load())
			}
		})
	}
}

func TestBilibiliDASHAudioFallbackPreservesNetworkPauseAndUpgradeAudioFloor(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	t.Run("NetworkErrorDoesNotDowngradeAudioBitrate", func(t *testing.T) {
		var a30232Hits atomic.Int32
		deadAudio := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer deadAudio.Close()

		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1audnet001", "aid": 921001, "title": "NetAudio", "duration": 2,
					"owner": map[string]any{"mid": 92101, "name": "SynthNet"},
					"pages": []map[string]any{{"cid": 921101, "page": 1, "part": "P1", "duration": 2}},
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
						"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": apiURL + "/media/video.m4s"}},
						"audio": []map[string]any{
							{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": deadAudio.URL + "/a30280.m4s"},
							{"id": 30232, "codecs": "mp4a.40.2", "bandwidth": 132000, "baseUrl": apiURL + "/media/a30232.m4s"},
						},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/a30232.m4s", func(w http.ResponseWriter, r *http.Request) {
			a30232Hits.Add(1)
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, _, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		mgr.SetBackoffScale(time.Millisecond)
		cfg := mgr.dlSettings
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		task := Task{TaskID: "dl-aud-net", Site: "bilibili", Kind: "video", TargetID: "BV1audnet001", Page: 1}
		runErr := mgr.executeVideoTask(context.Background(), &task)
		var np *networkPauseError
		if !errors.As(runErr, &np) {
			t.Fatalf("executeVideoTask err = %v, want *networkPauseError", runErr)
		}
		if a30232Hits.Load() != 0 {
			t.Fatalf("a30232Hits = %d, want 0 (network pause must not silently downgrade 192K to 132K)", a30232Hits.Load())
		}
	})

	t.Run("PartialAudioBytesPreventFallback", func(t *testing.T) {
		chunkSize := int64(len(aBytes) / 3)
		if chunkSize <= 0 {
			t.Fatalf("synthetic audio too small (%d bytes)", len(aBytes))
		}
		var a30280Calls, a30232Hits atomic.Int32
		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1audpart01", "aid": 921002, "title": "PartAudio", "duration": 2,
					"owner": map[string]any{"mid": 92102, "name": "SynthPart"},
					"pages": []map[string]any{{"cid": 921102, "page": 1, "part": "P1", "duration": 2}},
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
						"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": apiURL + "/media/video.m4s"}},
						"audio": []map[string]any{
							{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": apiURL + "/media/a30280.m4s"},
							{"id": 30232, "codecs": "mp4a.40.2", "bandwidth": 132000, "baseUrl": apiURL + "/media/a30232.m4s"},
						},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/a30280.m4s", func(w http.ResponseWriter, r *http.Request) {
			if a30280Calls.Add(1) == 1 {
				w.Header().Set("Content-Type", "audio/mp4")
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", chunkSize-1, len(aBytes)))
				w.Header().Set("Content-Length", fmt.Sprintf("%d", chunkSize))
				w.WriteHeader(http.StatusPartialContent)
				_, _ = w.Write(aBytes[:chunkSize])
				return
			}
			w.WriteHeader(http.StatusNotFound)
		})
		mux.HandleFunc("/media/a30232.m4s", func(w http.ResponseWriter, r *http.Request) {
			a30232Hits.Add(1)
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, _, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		mgr.SetChunkSize(chunkSize)
		mgr.SetBackoffScale(time.Millisecond)
		cfg := mgr.dlSettings
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		task := Task{TaskID: "dl-aud-part", Site: "bilibili", Kind: "video", TargetID: "BV1audpart01", Page: 1}
		if err := mgr.executeVideoTask(context.Background(), &task); !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("executeVideoTask err = %v, want ErrKindUnavailable", err)
		}
		if a30232Hits.Load() != 0 {
			t.Fatalf("a30232Hits = %d, want 0 (must not discard >0 byte audio .part checkpoint)", a30232Hits.Load())
		}
		partPath := filepath.Join(task.ItemDir, ".trace-P01.audio-30280.m4s.part")
		if info, sErr := os.Stat(partPath); sErr != nil || info.Size() != chunkSize {
			t.Fatalf("expected %d-byte audio .part preserved, got (%v, %v)", chunkSize, info, sErr)
		}
	})

	t.Run("UpgradeNeverDowngradesExisting192KAudio", func(t *testing.T) {
		var a30232Hits atomic.Int32
		badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://off-allowlist-upg.example.net/a30280.m4s", http.StatusFound)
		}))
		defer badMirror.Close()

		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1audupg001", "aid": 921003, "title": "UpgradeAudioFloor", "duration": 2,
					"owner": map[string]any{"mid": 92103, "name": "SynthUpg"},
					"pages": []map[string]any{{"cid": 921103, "page": 1, "part": "P1", "duration": 2}},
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
						"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "baseUrl": apiURL + "/media/video.m4s"}},
						"audio": []map[string]any{
							{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": badMirror.URL + "/a30280.m4s"},
							{"id": 30232, "codecs": "mp4a.40.2", "bandwidth": 132000, "baseUrl": apiURL + "/media/a30232.m4s"},
						},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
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
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		// Pre-populate existing 720P + 192K (30280) cached video.
		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "92103", "videos", "BV1audupg001")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		origMP4 := filepath.Join(itemDir, "P01.mp4")
		if err := os.WriteFile(origMP4, []byte("original-720p-192k-mp4"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version:       1,
			ID:            "video:BV1audupg001",
			Site:          "bilibili",
			Kind:          "video",
			Status:        "complete",
			Title:         "UpgradeAudioFloor",
			Author:        library.ItemAuthor{Mid: 92103, Name: "SynthUpg"},
			ExpectedPages: []int{1},
			Parts: []library.VideoPartRecord{{
				CID: 921103, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 64, QualityName: "720P", CodecID: 7, Width: 1280, Height: 720},
				Audio: library.PartAudioInfo{Quality: 30280, Name: "192K AAC", SavedAs: "P01.mp4"},
			}},
			Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len("original-720p-192k-mp4"))}},
		}); err != nil {
			t.Fatal(err)
		}

		upgTask := Task{TaskID: "dl-aud-upg", Site: "bilibili", Kind: "upgrade", TargetID: "BV1audupg001"}
		if err := mgr.executeUpgradeTask(context.Background(), &upgTask); !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("executeUpgradeTask err = %v, want ErrKindUnavailable", err)
		}
		if a30232Hits.Load() != 0 {
			t.Fatalf("a30232Hits = %d, want 0 (upgrade must never downgrade cached 30280 audio to 30232)", a30232Hits.Load())
		}
		if raw, err := os.ReadFile(origMP4); err != nil || string(raw) != "original-720p-192k-mp4" {
			t.Fatalf("original P01.mp4 was modified on failed upgrade: raw=%q err=%v", raw, err)
		}
	})
}

func TestBilibiliConflictReplaceAudioFallbackOnBlockedRedirect(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var badAudioHits, fallbackAudioHits atomic.Int32
	badAudioMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badAudioHits.Add(1)
		http.Redirect(w, r, "https://off-allowlist-replace.example.net/a30280.m4s", http.StatusFound)
	}))
	defer badAudioMirror.Close()

	var apiURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality": 80, "timelength": 2000, "accept_format": "dash", "accept_quality": []int{80},
				"dash": map[string]any{
					"duration": 2,
					"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "baseUrl": apiURL + "/media/video.m4s"}},
					"audio": []map[string]any{
						{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": badAudioMirror.URL + "/a30280.m4s"},
						{"id": 30232, "codecs": "mp4a.40.2", "bandwidth": 132000, "baseUrl": apiURL + "/media/a30232.m4s"},
					},
				},
			},
		})
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/media/a30232.m4s", func(w http.ResponseWriter, r *http.Request) {
		fallbackAudioHits.Add(1)
		serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": "BV1audrep001", "cid": 922101}})
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	apiURL = srv.URL
	mgr.SetBackoffScale(time.Millisecond)
	cfg := mgr.dlSettings
	cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
	mgr.UpdateSettings(cfg)

	itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "92201", "videos", "BV1audrep001")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), []byte("old-local-v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	localMeta, err := libStore.SaveItem(itemDir, library.ItemMetadata{
		Version: 1, ID: "video:BV1audrep001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "Old Title", Author: library.ItemAuthor{Mid: 92201, Name: "SynthRep"}, ExpectedPages: []int{1},
		Parts: []library.VideoPartRecord{{CID: 922100, Page: 1, Title: "Old P1", Duration: 2, File: "P01.mp4"}},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len("old-local-v1"))}},
	})
	if err != nil {
		t.Fatal(err)
	}

	detail := site.VideoDetail{
		BVID: "BV1audrep001", AID: 922001, Title: "New Title", Duration: 2,
		Author: site.AuthorInfo{Mid: 92201, Name: "SynthRep"},
		Pages:  []site.VideoPage{{CID: 922101, Page: 1, Title: "New P1", Duration: 2}},
	}
	parentTask := Task{TaskID: "dl-aud-rep", Site: "bilibili", Kind: "video", TargetID: "BV1audrep001", Source: "manual", ConflictResolution: ConflictResolveUseRemote}
	if err := mgr.executeBilibiliVideoConflictReplace(context.Background(), &parentTask, detail, localMeta, ConflictResolveUseRemote, nil); err != nil {
		t.Fatalf("executeBilibiliVideoConflictReplace: %v", err)
	}
	if badAudioHits.Load() != 1 || fallbackAudioHits.Load() != 1 {
		t.Fatalf("hits bad=%d fallback=%d, want 1/1", badAudioHits.Load(), fallbackAudioHits.Load())
	}
	got, ok, err := libStore.GetItem("BV1audrep001")
	if err != nil || !ok || len(got.Parts) != 1 || got.Parts[0].Audio.Quality != 30232 {
		t.Fatalf("unexpected replaced manifest: ok=%v err=%v meta=%+v", ok, err, got)
	}
	summary, iErr := InspectMP4File(filepath.Join(got.ItemDir, "P01.mp4"))
	if iErr != nil || summary.TrackCount != 2 || !summary.MoovBeforeMdat {
		t.Fatalf("expected valid 2-track replaced P01.mp4, got summary=%+v err=%v", summary, iErr)
	}
}
