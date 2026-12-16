package download

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

func TestLinkedVideoTaskFileExistsAndSanitizePreservesPrefixedTempOwnership(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	dynDir := filepath.Join(root, "bilibili", "90101", "dynamics", "990001")
	vidDir := filepath.Join(root, "bilibili", "90101", "videos", "BV1tmpOwn01")
	fwdDir := filepath.Join(root, "bilibili", "90101", "forwards", "BV1tmpOwn02")
	for _, d := range []string{dynDir, vidDir, fwdDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	audioRel := ".trace-P01.audio-30280.m4s"
	audioFull := filepath.Join(vidDir, audioRel)
	if err := os.WriteFile(audioFull, []byte("synthetic-audio-m4s"), 0o600); err != nil {
		t.Fatal(err)
	}
	videoPartRel := ".trace-P01.video-80-7.m4s"
	videoPartFull := filepath.Join(fwdDir, videoPartRel+".part")
	if err := os.WriteFile(videoPartFull, []byte("synthetic-video-part"), 0o600); err != nil {
		t.Fatal(err)
	}

	prefixedAudio := TaskFileProgress{
		Owned:           true,
		Role:            "audio_stream",
		Path:            "videos/BV1tmpOwn01/" + audioRel,
		ItemDir:         vidDir,
		Status:          "completed",
		DownloadedBytes: 19,
		TotalBytes:      19,
	}
	prefixedVideoPart := TaskFileProgress{
		Owned:           true,
		Role:            "video_stream",
		Path:            "videos/BV1tmpOwn02/" + videoPartRel,
		ItemDir:         fwdDir,
		Status:          "downloading",
		DownloadedBytes: 20,
		TotalBytes:      100,
	}

	if !taskExactFileExistsOnDisk(dynDir, prefixedAudio) {
		t.Fatalf("taskExactFileExistsOnDisk returned false for existing prefixed linked-video file")
	}
	if !taskFileExistsOnDisk(dynDir, prefixedAudio) {
		t.Fatalf("taskFileExistsOnDisk returned false for existing prefixed linked-video file")
	}
	if taskExactFileExistsOnDisk(dynDir, prefixedVideoPart) {
		t.Fatalf("taskExactFileExistsOnDisk returned true when only .part exists")
	}
	if !taskFileExistsOnDisk(dynDir, prefixedVideoPart) {
		t.Fatalf("taskFileExistsOnDisk returned false for existing prefixed linked-video .part file")
	}
	if !taskFileExistsOnDisk("", prefixedAudio) {
		t.Fatalf("taskFileExistsOnDisk returned false when task ItemDir is empty but f.ItemDir is set")
	}

	// Path traversal segments in "videos/../..." must never be stripped.
	traversalRow := TaskFileProgress{
		Owned:   true,
		Role:    "audio_stream",
		Path:    "videos/../" + audioRel,
		ItemDir: vidDir,
		Status:  "completed",
	}
	if taskExactFileExistsOnDisk(dynDir, traversalRow) || taskFileExistsOnDisk(dynDir, traversalRow) {
		t.Fatalf("traversal path %q must never match disk files", traversalRow.Path)
	}

	// sanitizeAndRecomputeTerminalTask must keep owned on-disk linked-video temp rows
	// and drop missing ones.
	missingRow := TaskFileProgress{
		Owned:   true,
		Role:    "audio_stream",
		Path:    "videos/BV1tmpOwn01/.trace-P01.audio-30232.m4s",
		ItemDir: vidDir,
		Status:  "downloading",
	}
	termTask := Task{
		TaskID:  "dl-linked-term",
		Site:    "bilibili",
		Kind:    "dynamic",
		Status:  "partial",
		ItemDir: dynDir,
		Files:   []TaskFileProgress{prefixedAudio, prefixedVideoPart, missingRow},
	}
	sanitizeAndRecomputeTerminalTask(&termTask)
	if len(termTask.Files) != 2 {
		t.Fatalf("sanitizeAndRecomputeTerminalTask len(Files) = %d, want 2: %+v", len(termTask.Files), termTask.Files)
	}
	if termTask.Files[0].Path != prefixedAudio.Path || !termTask.Files[0].Owned {
		t.Fatalf("expected prefixed audio row preserved, got %+v", termTask.Files[0])
	}
	if termTask.Files[1].Path != prefixedVideoPart.Path || !termTask.Files[1].Owned || termTask.Files[1].Status != "waiting" {
		t.Fatalf("expected prefixed video .part row preserved as waiting, got %+v", termTask.Files[1])
	}

	// pruneTaskFilesForRetry preserves non-failed linked temp rows and drops explicitly failed ones.
	failedLinked := TaskFileProgress{
		Owned:   true,
		Role:    "audio_stream",
		Path:    "videos/BV1tmpOwn01/.trace-P01.audio-30216.m4s",
		ItemDir: vidDir,
		Status:  "failed",
	}
	failedLinkedFull := filepath.Join(vidDir, ".trace-P01.audio-30216.m4s")
	if err := os.WriteFile(failedLinkedFull, []byte("dead-failed-linked"), 0o600); err != nil {
		t.Fatal(err)
	}
	retryTask := Task{
		Status:  "partial",
		ItemDir: dynDir,
		Files:   []TaskFileProgress{prefixedAudio, prefixedVideoPart, failedLinked},
	}
	pruned, changed := pruneTaskFilesForRetry(retryTask)
	if !changed || len(pruned) != 2 {
		t.Fatalf("pruneTaskFilesForRetry = changed=%v len=%d files=%+v, want changed=true len=2", changed, len(pruned), pruned)
	}

	// cleanPrunedTaskPartFiles MUST clean dropped file.ItemDir != "" rows even when before.ItemDir == "".
	// Also verify a kept cover.jpg in dynDir does not falsely exclude a dropped videos/BV1tmpOwn01/cover.jpg.part in vidDir,
	// and unowned files are never deleted.
	dynCover := filepath.Join(dynDir, "cover.jpg")
	vidCoverPart := filepath.Join(vidDir, "cover.jpg.part")
	unownedTemp := filepath.Join(vidDir, ".trace-P01.video-64-7.m4s")
	for p, body := range map[string]string{
		dynCover:     "dyn-cover",
		vidCoverPart: "vid-cover-part",
		unownedTemp:  "foreign-unowned",
	} {
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	beforeEmptyRoot := Task{
		ItemDir: "",
		Files: []TaskFileProgress{
			prefixedAudio,
			failedLinked,
			{Owned: true, Role: "cover", Path: "cover.jpg", ItemDir: dynDir, Status: "completed"},
			{Owned: true, Role: "cover", Path: "videos/BV1tmpOwn01/cover.jpg", ItemDir: vidDir, Status: "failed"},
			{Owned: false, Role: "video_stream", Path: "videos/BV1tmpOwn01/.trace-P01.video-64-7.m4s", ItemDir: vidDir, Status: "failed"},
		},
	}
	keptWithEmptyRoot := []TaskFileProgress{
		prefixedAudio,
		{Owned: true, Role: "cover", Path: "cover.jpg", ItemDir: dynDir, Status: "completed"},
	}
	cleanPrunedTaskPartFiles(beforeEmptyRoot, keptWithEmptyRoot)

	if _, err := os.Stat(failedLinkedFull); !os.IsNotExist(err) {
		t.Fatalf("expected dropped failed linked temp %s to be deleted when before.ItemDir is empty, stat err=%v", failedLinkedFull, err)
	}
	if _, err := os.Stat(vidCoverPart); !os.IsNotExist(err) {
		t.Fatalf("expected dropped linked cover.jpg.part %s to be deleted despite dynDir cover.jpg being kept, stat err=%v", vidCoverPart, err)
	}
	if _, err := os.Stat(audioFull); err != nil {
		t.Fatalf("kept linked audio temp %s must not be removed: %v", audioFull, err)
	}
	if _, err := os.Stat(dynCover); err != nil {
		t.Fatalf("kept dynDir cover %s must not be removed: %v", dynCover, err)
	}
	if raw, err := os.ReadFile(unownedTemp); err != nil || string(raw) != "foreign-unowned" {
		t.Fatalf("unowned file %s was altered or removed: raw=%q err=%v", unownedTemp, raw, err)
	}
}

func TestBilibiliDynamicLinkedVideoMuxFailureRegistersAudioAndRetriesWithoutStorageError(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	aBytes, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	imgBytes := syntheticJPEGMini()

	runScenario := func(t *testing.T, retryViaStandalone bool, dynID, bvid string, cid int64) {
		var (
			corruptAudio atomic.Bool
			srvURL       string
		)
		corruptAudio.Store(true)

		mux := http.NewServeMux()
		mux.HandleFunc("/x/polymer/web-dynamic/v1/detail", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"item": map[string]any{
						"id_str": dynID,
						"type":   "DYNAMIC_TYPE_AV",
						"modules": map[string]any{
							"module_author": map[string]any{"mid": 90201, "name": "SynthLinked", "pub_ts": 1765000200},
							"module_dynamic": map[string]any{
								"desc": map[string]any{"text": "Linked video mux retry test"},
								"major": map[string]any{
									"opus": map[string]any{
										"title": "Linked Mux Retry",
										"pics":  []map[string]any{{"url": srvURL + "/img/01.jpg", "width": 16, "height": 16}},
									},
									"archive": map[string]any{
										"bvid":  bvid,
										"title": "Linked Video Item",
									},
								},
							},
						},
					},
				},
			})
		})
		mux.HandleFunc("/img/01.jpg", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, imgBytes, "image/jpeg", 0, nil)
		})
		mux.HandleFunc("/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, imgBytes, "image/jpeg", 0, nil)
		})
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": bvid, "aid": cid, "title": "Linked Video Item",
					"pic": srvURL + "/cover.jpg", "duration": 1,
					"owner": map[string]any{"mid": 90201, "name": "SynthLinked"},
					"pages": []map[string]any{{"cid": cid, "page": 1, "part": "P1", "duration": 1}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 80, "accept_quality": []int{80},
					"dash": map[string]any{
						"duration": 1,
						"video":    []map[string]any{{"id": 80, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1"}},
						"audio":    []map[string]any{{"id": 30280, "baseUrl": srvURL + "/media/audio.m4s", "codecs": "mp4a.40.2"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
			if corruptAudio.Load() {
				// Valid bytes with audio/mp4 content-type so download finishes into .trace-P01.audio-30280.m4s,
				// then MuxDASHFilesContext fails container parsing.
				serveRangeBytes(w, r, []byte("not-a-valid-mp4-container-payload"), "audio/mp4", 0, nil)
				return
			}
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})
		mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": bvid, "cid": cid}})
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		srvURL = srv.URL
		mgr.SetBackoffScale(time.Millisecond)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := mgr.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		dynTask, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{
			DynamicID:         dynID,
			CacheLinkedVideos: true,
		})
		if err != nil {
			t.Fatalf("EnqueueDynamic: %v", err)
		}
		firstTerm := waitForTaskTerminal(t, mgr, dynTask.TaskID, 10*time.Second)
		if firstTerm.Status != "partial" {
			t.Fatalf("first run status = %q errKind=%q err=%q, want partial", firstTerm.Status, firstTerm.ErrorKind, firstTerm.ErrorMessage)
		}
		if firstTerm.ErrorKind == site.ErrKindStorage {
			t.Fatalf("first run unexpectedly hit ErrKindStorage: %+v", firstTerm)
		}

		// Verify 1a: dynamic task retained Owned: true prefixed audio_stream & video_stream rows after terminal sanitization.
		wantAudioPath := "videos/" + bvid + "/.trace-P01.audio-30280.m4s"
		wantVideoPath := "videos/" + bvid + "/.trace-P01.video-80-7.m4s"
		var sawAudioRow, sawVideoRow bool
		for _, f := range firstTerm.Files {
			if f.Path == wantAudioPath && f.Owned && f.ItemDir != "" {
				sawAudioRow = true
			}
			if f.Path == wantVideoPath && f.Owned && f.ItemDir != "" {
				sawVideoRow = true
			}
		}
		if !sawAudioRow || !sawVideoRow {
			t.Fatalf("sanitizeAndRecomputeTerminalTask dropped linked-video temp rows (audio=%v video=%v): %+v", sawAudioRow, sawVideoRow, firstTerm.Files)
		}

		// Verify 1b: video manifest registered BOTH video_stream and audio_stream in meta.Media before muxing.
		vidMeta, ok, err := libStore.GetItem("bilibili:video:" + bvid)
		if err != nil || !ok {
			t.Fatalf("GetItem(video): ok=%v err=%v", ok, err)
		}
		var hasMetaVideoStream, hasMetaAudioStream bool
		for _, mf := range vidMeta.Media {
			if mf.Role == "video_stream" && mf.Path == ".trace-P01.video-80-7.m4s" {
				hasMetaVideoStream = true
			}
			if mf.Role == "audio_stream" && mf.Path == ".trace-P01.audio-30280.m4s" {
				hasMetaAudioStream = true
			}
		}
		if !hasMetaVideoStream || !hasMetaAudioStream {
			t.Fatalf("video meta.Media missing intermediate stream ownership (video=%v audio=%v): %+v", hasMetaVideoStream, hasMetaAudioStream, vidMeta.Media)
		}

		// Lift audio corruption and verify retry succeeds without ErrKindStorage.
		corruptAudio.Store(false)
		if retryViaStandalone {
			vidTasks, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: bvid})
			if err != nil || len(vidTasks) != 1 {
				t.Fatalf("EnqueueVideo: %+v err=%v", vidTasks, err)
			}
			doneVid := waitForTaskTerminal(t, mgr, vidTasks[0].TaskID, 10*time.Second)
			if doneVid.Status != "completed" || doneVid.ErrorKind != "" {
				t.Fatalf("standalone video retry failed: status=%q kind=%q msg=%q", doneVid.Status, doneVid.ErrorKind, doneVid.ErrorMessage)
			}
		} else {
			if _, err := mgr.Retry(dynTask.TaskID); err != nil {
				t.Fatalf("Retry(dynamic): %v", err)
			}
			doneDyn := waitForTaskTerminal(t, mgr, dynTask.TaskID, 10*time.Second)
			if doneDyn.Status != "completed" || doneDyn.ErrorKind != "" {
				t.Fatalf("dynamic retry failed: status=%q kind=%q msg=%q", doneDyn.Status, doneDyn.ErrorKind, doneDyn.ErrorMessage)
			}
		}

		vidFinal, ok, err := libStore.GetItem("bilibili:video:" + bvid)
		if err != nil || !ok || vidFinal.Status != "complete" || len(vidFinal.Missing) != 0 {
			t.Fatalf("linked video final state = ok=%v err=%v status=%q missing=%+v", ok, err, vidFinal.Status, vidFinal.Missing)
		}
		for _, leftover := range []string{".trace-P01.video-80-7.m4s", ".trace-P01.audio-30280.m4s"} {
			if _, statErr := os.Stat(filepath.Join(vidFinal.ItemDir, leftover)); !os.IsNotExist(statErr) {
				t.Fatalf("expected temp stream %s removed after completion, stat err=%v", leftover, statErr)
			}
		}
	}

	t.Run("RetryDynamicTask", func(t *testing.T) {
		runScenario(t, false, "920001001", "BV1linkMux01", 920101)
	})
	t.Run("SubsequentStandaloneVideoTask", func(t *testing.T) {
		runScenario(t, true, "920001002", "BV1linkMux02", 920102)
	})
}

func TestProtectedUpgradeFailureCleansTempStreamsAndAllowsSubsequentUpgrade(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatal(err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("AudioStreamTerminalFailureCleansVideoM4S", func(t *testing.T) {
		var failAudio atomic.Bool
		failAudio.Store(true)

		badMirror := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://off-allowlist-upg-clean.example.net/a30280.m4s", http.StatusFound)
		}))
		defer badMirror.Close()

		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1upgCln001", "aid": 931001, "title": "ProtectedUpgradeClean", "duration": 2,
					"owner": map[string]any{"mid": 93101, "name": "SynthUpgClean"},
					"pages": []map[string]any{{"cid": 931101, "page": 1, "part": "P1", "duration": 2}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			audioURL := apiURL + "/media/a30280.m4s"
			if failAudio.Load() {
				audioURL = badMirror.URL + "/a30280.m4s"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 120, "timelength": 2000, "accept_format": "dash", "accept_quality": []int{120, 80},
					"dash": map[string]any{
						"duration": 2,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": apiURL + "/media/video.m4s"}},
						"audio": []map[string]any{
							{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": audioURL},
						},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/a30280.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		mgr.SetBackoffScale(time.Millisecond)
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "93101", "videos", "BV1upgCln001")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		origMP4 := filepath.Join(itemDir, "P01.mp4")
		origBody := []byte("original-1080p-192k-protected")
		if err := os.WriteFile(origMP4, origBody, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, ID: "video:BV1upgCln001", Site: "bilibili", Kind: "video", Status: "complete",
			Title: "ProtectedUpgradeClean", Author: library.ItemAuthor{Mid: 93101, Name: "SynthUpgClean"},
			ExpectedPages: []int{1},
			Parts: []library.VideoPartRecord{{
				CID: 931101, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P", CodecID: 7, Width: 1920, Height: 1080},
				Audio: library.PartAudioInfo{Quality: 30280, Name: "192K AAC", SavedAs: "P01.mp4"},
			}},
			Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(origBody))}},
		}); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := mgr.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		// Run 1: video_stream (.trace-P01.video-120-7.m4s) succeeds, audio-30280 fails unavailable.
		upg1, err := mgr.Upgrade(ctx, "BV1upgCln001")
		if err != nil {
			t.Fatalf("Upgrade(1): %v", err)
		}
		term1 := waitForTaskTerminal(t, mgr, upg1.TaskID, 10*time.Second)
		if term1.Status != "partial" || term1.ErrorKind != site.ErrKindUnavailable {
			t.Fatalf("upgrade 1 = status=%q kind=%q msg=%q, want partial/unavailable", term1.Status, term1.ErrorKind, term1.ErrorMessage)
		}
		// Original P01.mp4 and item.json must stay untouched.
		if raw, err := os.ReadFile(origMP4); err != nil || !bytes.Equal(raw, origBody) {
			t.Fatalf("original P01.mp4 modified on failed upgrade: err=%v len=%d", err, len(raw))
		}
		// Newly downloaded .trace-P01.video-120-7.m4s must be cleaned from disk!
		orphanVideo := filepath.Join(itemDir, ".trace-P01.video-120-7.m4s")
		if _, statErr := os.Stat(orphanVideo); !os.IsNotExist(statErr) {
			t.Fatalf("failed protected upgrade leaked %s on disk (stat err=%v)", orphanVideo, statErr)
		}

		// Run 2: a fresh upgrade task (not sharing prior task_id) must succeed cleanly with zero ErrKindStorage.
		failAudio.Store(false)
		upg2, err := mgr.Upgrade(ctx, "BV1upgCln001")
		if err != nil {
			t.Fatalf("Upgrade(2): %v", err)
		}
		term2 := waitForTaskTerminal(t, mgr, upg2.TaskID, 10*time.Second)
		if term2.Status != "completed" || term2.ErrorKind != "" {
			t.Fatalf("upgrade 2 failed: status=%q kind=%q msg=%q", term2.Status, term2.ErrorKind, term2.ErrorMessage)
		}
		upgradedMeta, ok, err := libStore.GetItem("bilibili:video:BV1upgCln001")
		if err != nil || !ok || len(upgradedMeta.Parts) != 1 || upgradedMeta.Parts[0].Video.Quality != 120 {
			t.Fatalf("unexpected upgraded item: ok=%v err=%v parts=%+v", ok, err, upgradedMeta.Parts)
		}
	})

	t.Run("HighAudioSidecarCreatedBeforeFallbackFailureIsCleaned", func(t *testing.T) {
		var failFallbackAAC atomic.Bool
		failFallbackAAC.Store(true)

		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1upgHi001", "aid": 931002, "title": "ProtectedHighAudioClean", "duration": 2,
					"owner": map[string]any{"mid": 93102, "name": "SynthUpgHi"},
					"pages": []map[string]any{{"cid": 931102, "page": 1, "part": "P1", "duration": 2}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			aacURL := apiURL + "/media/a30280.m4s"
			if failFallbackAAC.Load() {
				aacURL = apiURL + "/media/a30280-404.m4s"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 80, "timelength": 2000, "accept_format": "dash", "accept_quality": []int{80},
					"dash": map[string]any{
						"duration": 2,
						"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "baseUrl": apiURL + "/media/video.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": aacURL}},
						"flac": map[string]any{
							"display": true,
							"audio":   map[string]any{"id": 30251, "codecs": "fLaC", "bandwidth": 900000, "baseUrl": apiURL + "/media/flac.m4s"},
						},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/flac.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})
		mux.HandleFunc("/media/a30280.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})
		mux.HandleFunc("/media/a30280-404.m4s", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		mgr.SetBackoffScale(time.Millisecond)
		cfg := mgr.dlSettings
		cfg.PreferLosslessAudio = true
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "93102", "videos", "BV1upgHi001")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		origMP4 := filepath.Join(itemDir, "P01.mp4")
		origBody := []byte("original-1080p-aac-protected")
		if err := os.WriteFile(origMP4, origBody, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, ID: "video:BV1upgHi001", Site: "bilibili", Kind: "video", Status: "complete",
			Title: "ProtectedHighAudioClean", Author: library.ItemAuthor{Mid: 93102, Name: "SynthUpgHi"},
			ExpectedPages: []int{1},
			Parts: []library.VideoPartRecord{{
				CID: 931102, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P", CodecID: 7, Width: 1920, Height: 1080},
				Audio: library.PartAudioInfo{Quality: 30280, Name: "192K AAC", SavedAs: "P01.mp4"},
			}},
			Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(origBody))}},
		}); err != nil {
			t.Fatal(err)
		}

		// Run 1: video_stream + P01.audio-30251.m4a created, then fallback AAC 30280 returns 404.
		task1 := Task{TaskID: "dl-upg-hi-1", Site: "bilibili", Kind: "upgrade", TargetID: "BV1upgHi001"}
		if err := mgr.executeUpgradeTask(context.Background(), &task1); !site.IsKind(err, site.ErrKindUnavailable) {
			t.Fatalf("executeUpgradeTask(1) err = %v, want ErrKindUnavailable", err)
		}
		for _, orphan := range []string{".trace-P01.video-80-7.m4s", "P01.audio-30251.m4a", ".trace-P01.audio-30251.raw.m4s"} {
			if _, statErr := os.Stat(filepath.Join(itemDir, orphan)); !os.IsNotExist(statErr) {
				t.Fatalf("failed protected upgrade leaked %s on disk (stat err=%v)", orphan, statErr)
			}
		}

		// Run 2: lift 404 -> brand new upgrade task succeeds without ErrKindStorage.
		failFallbackAAC.Store(false)
		task2 := Task{TaskID: "dl-upg-hi-2", Site: "bilibili", Kind: "upgrade", TargetID: "BV1upgHi001"}
		if err := mgr.executeUpgradeTask(context.Background(), &task2); err != nil {
			t.Fatalf("executeUpgradeTask(2) failed: %v", err)
		}
	})
}

func TestProtectedUpgradeNetworkPauseRetainsTempStreamsForResumeAndCleansOnCancel(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatal(err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatal(err)
	}
	chunkSize := int64(len(aBytes) / 3)
	if chunkSize <= 0 {
		t.Fatalf("synthetic audio too small: %d", len(aBytes))
	}

	runCase := func(t *testing.T, cancelInsteadOfResume bool, bvid string, cid int64) {
		var (
			failSecondAudioChunk atomic.Bool
			apiURL               string
		)
		failSecondAudioChunk.Store(true)

		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": bvid, "aid": cid, "title": "ProtectedUpgradePause", "duration": 2,
					"owner": map[string]any{"mid": 93201, "name": "SynthUpgPause"},
					"pages": []map[string]any{{"cid": cid, "page": 1, "part": "P1", "duration": 2}},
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
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": apiURL + "/media/video.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": apiURL + "/media/audio.m4s"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
			rng := strings.TrimSpace(r.Header.Get("Range"))
			if failSecondAudioChunk.Load() && strings.HasPrefix(rng, "bytes=") {
				spec := strings.TrimPrefix(rng, "bytes=")
				if dash := strings.IndexByte(spec, '-'); dash > 0 {
					if start, pErr := strconv.ParseInt(spec[:dash], 10, 64); pErr == nil && start >= chunkSize {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				}
			}
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		mgr.chunkSize = chunkSize
		mgr.SetBackoffScale(time.Millisecond)
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "93201", "videos", bvid)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		origMP4 := filepath.Join(itemDir, "P01.mp4")
		origBody := []byte("original-720p-protected-mp4")
		if err := os.WriteFile(origMP4, origBody, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, ID: "video:" + bvid, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "ProtectedUpgradePause", Author: library.ItemAuthor{Mid: 93201, Name: "SynthUpgPause"},
			ExpectedPages: []int{1},
			Parts: []library.VideoPartRecord{{
				CID: cid, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 64, QualityName: "720P", CodecID: 7, Width: 1280, Height: 720},
				Audio: library.PartAudioInfo{Quality: 30280, Name: "192K AAC", SavedAs: "P01.mp4"},
			}},
			Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(origBody))}},
		}); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := mgr.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		upg, err := mgr.Upgrade(ctx, bvid)
		if err != nil {
			t.Fatalf("Upgrade: %v", err)
		}
		paused := waitForTaskStatus(t, mgr, upg.TaskID, "paused", 10*time.Second)
		if paused.PauseReason != "network" {
			t.Fatalf("paused reason = %q, want network", paused.PauseReason)
		}
		vidTemp := filepath.Join(itemDir, ".trace-P01.video-120-7.m4s")
		audPart := filepath.Join(itemDir, ".trace-P01.audio-30280.m4s.part")
		if _, err := os.Stat(vidTemp); err != nil {
			t.Fatalf("expected completed video temp preserved on network pause: %v", err)
		}
		if _, err := os.Stat(audPart); err != nil {
			t.Fatalf("expected partial audio .part preserved on network pause: %v", err)
		}

		if cancelInsteadOfResume {
			if _, err := mgr.Cancel(upg.TaskID); err != nil {
				t.Fatalf("Cancel: %v", err)
			}
			// Bounded poll: if the worker goroutine had not yet removed itself from
			// activeRun when Cancel ran, cleanup completes in the worker's post-runTask hook.
			deadline := time.Now().Add(5 * time.Second)
			for _, p := range []string{vidTemp, audPart} {
				for {
					_, statErr := os.Stat(p)
					if os.IsNotExist(statErr) {
						break
					}
					if time.Now().After(deadline) {
						t.Fatalf("expected %s cleaned on Cancel, stat err=%v", p, statErr)
					}
					time.Sleep(10 * time.Millisecond)
				}
			}
			if raw, err := os.ReadFile(origMP4); err != nil || !bytes.Equal(raw, origBody) {
				t.Fatalf("original P01.mp4 modified after Cancel: err=%v", err)
			}
			return
		}

		failSecondAudioChunk.Store(false)
		if _, err := mgr.Resume(upg.TaskID); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		done := waitForTaskTerminal(t, mgr, upg.TaskID, 10*time.Second)
		if done.Status != "completed" || done.ErrorKind != "" {
			t.Fatalf("resumed upgrade failed: status=%q kind=%q msg=%q", done.Status, done.ErrorKind, done.ErrorMessage)
		}
		if _, err := os.Stat(vidTemp); !os.IsNotExist(err) {
			t.Fatalf("expected %s cleaned after upgrade completion, stat err=%v", vidTemp, err)
		}
		upgradedMeta, ok, err := libStore.GetItem("bilibili:video:" + bvid)
		if err != nil || !ok || len(upgradedMeta.Parts) != 1 || upgradedMeta.Parts[0].Video.Quality != 120 {
			t.Fatalf("unexpected resumed upgrade item: ok=%v err=%v parts=%+v", ok, err, upgradedMeta.Parts)
		}
	}

	t.Run("ResumeAfterPause", func(t *testing.T) {
		runCase(t, false, "BV1upgPse01", 932101)
	})
	t.Run("CancelAfterPause", func(t *testing.T) {
		runCase(t, true, "BV1upgPse02", 932102)
	})
}

func TestForeignUntrackedM4SStillRejectedWithErrKindStorageAndPreserved(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	aBytes, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("FreshVideoForeignAudioTempPreserved", func(t *testing.T) {
		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1forFresh1", "aid": 933001, "title": "ForeignFresh", "duration": 1,
					"owner": map[string]any{"mid": 93301, "name": "SynthFor"},
					"pages": []map[string]any{{"cid": 933101, "page": 1, "part": "P1", "duration": 1}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 80, "accept_quality": []int{80},
					"dash": map[string]any{
						"duration": 1,
						"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": apiURL + "/media/video.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": apiURL + "/media/audio.m4s"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		cfg := mgr.dlSettings
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		vidDir := filepath.Join(libStore.CacheDir(), "bilibili", "93301", "videos", "BV1forFresh1")
		if err := os.MkdirAll(vidDir, 0o700); err != nil {
			t.Fatal(err)
		}
		foreignAudio := filepath.Join(vidDir, ".trace-P01.audio-30280.m4s")
		foreignBody := []byte("user-owned-untracked-audio-file")
		if err := os.WriteFile(foreignAudio, foreignBody, 0o600); err != nil {
			t.Fatal(err)
		}

		task := Task{TaskID: "dl-for-fresh", Site: "bilibili", Kind: "video", TargetID: "BV1forFresh1", CID: 933101, Page: 1}
		runErr := mgr.executeVideoTask(context.Background(), &task)
		if !site.IsKind(runErr, site.ErrKindStorage) {
			t.Fatalf("executeVideoTask err = %v, want ErrKindStorage", runErr)
		}
		if raw, err := os.ReadFile(foreignAudio); err != nil || !bytes.Equal(raw, foreignBody) {
			t.Fatalf("foreign file %s was altered or removed: raw=%q err=%v", foreignAudio, raw, err)
		}
	})

	t.Run("ProtectedUpgradeForeignAudioPreservedWhileOwnVideoCleaned", func(t *testing.T) {
		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1forUpg01", "aid": 933002, "title": "ForeignUpgrade", "duration": 1,
					"owner": map[string]any{"mid": 93302, "name": "SynthForUpg"},
					"pages": []map[string]any{{"cid": 933102, "page": 1, "part": "P1", "duration": 1}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 120, "accept_quality": []int{120},
					"dash": map[string]any{
						"duration": 1,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": apiURL + "/media/video.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": apiURL + "/media/audio.m4s"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		vidDir := filepath.Join(libStore.CacheDir(), "bilibili", "93302", "videos", "BV1forUpg01")
		if err := os.MkdirAll(vidDir, 0o700); err != nil {
			t.Fatal(err)
		}
		origMP4 := filepath.Join(vidDir, "P01.mp4")
		origBody := []byte("protected-local-video")
		if err := os.WriteFile(origMP4, origBody, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(vidDir, library.ItemMetadata{
			Version: 1, ID: "video:BV1forUpg01", Site: "bilibili", Kind: "video", Status: "complete",
			Title: "ForeignUpgrade", Author: library.ItemAuthor{Mid: 93302, Name: "SynthForUpg"},
			ExpectedPages: []int{1},
			Parts: []library.VideoPartRecord{{
				CID: 933102, Page: 1, Title: "P1", Duration: 1, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P", CodecID: 7, Width: 1920, Height: 1080},
				Audio: library.PartAudioInfo{Quality: 30280, Name: "192K AAC", SavedAs: "P01.mp4"},
			}},
			Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(origBody))}},
		}); err != nil {
			t.Fatal(err)
		}
		foreignAudio := filepath.Join(vidDir, ".trace-P01.audio-30280.m4s")
		foreignBody := []byte("foreign-user-file-must-survive")
		if err := os.WriteFile(foreignAudio, foreignBody, 0o600); err != nil {
			t.Fatal(err)
		}

		upg := Task{TaskID: "dl-for-upg", Site: "bilibili", Kind: "upgrade", TargetID: "BV1forUpg01"}
		runErr := mgr.executeUpgradeTask(context.Background(), &upg)
		if !site.IsKind(runErr, site.ErrKindStorage) {
			t.Fatalf("executeUpgradeTask err = %v, want ErrKindStorage", runErr)
		}
		if raw, err := os.ReadFile(foreignAudio); err != nil || !bytes.Equal(raw, foreignBody) {
			t.Fatalf("foreign audio file was altered or removed: raw=%q err=%v", raw, err)
		}
		// Meanwhile our own newly created video stream was cleanly removed so we do not leak it.
		ownVideo := filepath.Join(vidDir, ".trace-P01.video-120-7.m4s")
		if _, statErr := os.Stat(ownVideo); !os.IsNotExist(statErr) {
			t.Fatalf("expected own newly created %s to be cleaned on ErrKindStorage failure, stat err=%v", ownVideo, statErr)
		}
	})

	t.Run("ProtectedUpgradePreClaimURLRejectionPreservesForeignPart", func(t *testing.T) {
		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": "BV1forPre01", "aid": 933003, "title": "ForeignPreClaim", "duration": 1,
					"owner": map[string]any{"mid": 93303, "name": "SynthForPre"},
					"pages": []map[string]any{{"cid": 933103, "page": 1, "part": "P1", "duration": 1}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 120, "accept_quality": []int{120},
					"dash": map[string]any{
						"duration": 1,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": apiURL + "/media/video.m4s"}},
						// Off-allowlist URL fails validateURL BEFORE claimTaskFile runs.
						"audio": []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": "https://untrusted-host.example.invalid/a30280.m4s"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		vidDir := filepath.Join(libStore.CacheDir(), "bilibili", "93303", "videos", "BV1forPre01")
		if err := os.MkdirAll(vidDir, 0o700); err != nil {
			t.Fatal(err)
		}
		origMP4 := filepath.Join(vidDir, "P01.mp4")
		origBody := []byte("protected-local-preclaim")
		if err := os.WriteFile(origMP4, origBody, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(vidDir, library.ItemMetadata{
			Version: 1, ID: "video:BV1forPre01", Site: "bilibili", Kind: "video", Status: "complete",
			Title: "ForeignPreClaim", Author: library.ItemAuthor{Mid: 93303, Name: "SynthForPre"},
			ExpectedPages: []int{1},
			Parts: []library.VideoPartRecord{{
				CID: 933103, Page: 1, Title: "P1", Duration: 1, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P", CodecID: 7, Width: 1920, Height: 1080},
				Audio: library.PartAudioInfo{Quality: 30280, Name: "192K AAC", SavedAs: "P01.mp4"},
			}},
			Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(origBody))}},
		}); err != nil {
			t.Fatal(err)
		}
		foreignPart := filepath.Join(vidDir, ".trace-P01.audio-30280.m4s.part")
		foreignPartBody := []byte("foreign-unclaimed-part")
		if err := os.WriteFile(foreignPart, foreignPartBody, 0o600); err != nil {
			t.Fatal(err)
		}

		upg := Task{TaskID: "dl-for-pre", Site: "bilibili", Kind: "upgrade", TargetID: "BV1forPre01"}
		runErr := mgr.executeUpgradeTask(context.Background(), &upg)
		if !site.IsKind(runErr, site.ErrKindUnavailable) {
			t.Fatalf("executeUpgradeTask err = %v, want ErrKindUnavailable", runErr)
		}
		if raw, err := os.ReadFile(foreignPart); err != nil || !bytes.Equal(raw, foreignPartBody) {
			t.Fatalf("foreign pre-claim .part file was altered or deleted: raw=%q err=%v", raw, err)
		}
	})
}

func TestProtectedUpgradePauseThenResumeTerminalFailureCleansOwnedM4SAndAllowsSubsequentUpgrade(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatal(err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatal(err)
	}
	chunkSize := int64(len(aBytes) / 3)
	if chunkSize <= 0 {
		t.Fatalf("synthetic audio too small: %d", len(aBytes))
	}

	runCase := func(t *testing.T, preClaimReject bool, bvid string, cid int64) {
		var (
			failSecondAudioChunk atomic.Bool
			videoFail404         atomic.Bool
			videoBadURL          atomic.Bool
			apiURL               string
		)
		failSecondAudioChunk.Store(true)

		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": bvid, "aid": cid, "title": "ProtectedResumeTerminal", "duration": 2,
					"owner": map[string]any{"mid": 93401, "name": "SynthResTerm"},
					"pages": []map[string]any{{"cid": cid, "page": 1, "part": "P1", "duration": 2}},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			vURL := apiURL + "/media/video.m4s"
			if videoBadURL.Load() {
				vURL = "https://untrusted-host.example.invalid/video.m4s"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality": 120, "timelength": 2000, "accept_format": "dash", "accept_quality": []int{120},
					"dash": map[string]any{
						"duration": 2,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": vURL}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": apiURL + "/media/audio.m4s"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			if videoFail404.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
			rng := strings.TrimSpace(r.Header.Get("Range"))
			if failSecondAudioChunk.Load() && strings.HasPrefix(rng, "bytes=") {
				spec := strings.TrimPrefix(rng, "bytes=")
				if dash := strings.IndexByte(spec, '-'); dash > 0 {
					if start, pErr := strconv.ParseInt(spec[:dash], 10, 64); pErr == nil && start >= chunkSize {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				}
			}
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		mgr.chunkSize = chunkSize
		mgr.SetBackoffScale(time.Millisecond)
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "93401", "videos", bvid)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		origMP4 := filepath.Join(itemDir, "P01.mp4")
		origBody := []byte("original-720p-protected-before-pause")
		if err := os.WriteFile(origMP4, origBody, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, ID: "video:" + bvid, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "ProtectedResumeTerminal", Author: library.ItemAuthor{Mid: 93401, Name: "SynthResTerm"},
			ExpectedPages: []int{1},
			Parts: []library.VideoPartRecord{{
				CID: cid, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: 64, QualityName: "720P", CodecID: 7, Width: 1280, Height: 720},
				Audio: library.PartAudioInfo{Quality: 30280, Name: "192K AAC", SavedAs: "P01.mp4"},
			}},
			Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(origBody))}},
		}); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := mgr.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		// Step 1: Complete video_stream (.trace-P01.video-120-7.m4s), then network-pause during audio_stream.
		upg1, err := mgr.Upgrade(ctx, bvid)
		if err != nil {
			t.Fatalf("Upgrade(1): %v", err)
		}
		paused := waitForTaskStatus(t, mgr, upg1.TaskID, "paused", 10*time.Second)
		if paused.PauseReason != "network" {
			t.Fatalf("paused reason = %q, want network", paused.PauseReason)
		}
		vidTemp := filepath.Join(itemDir, ".trace-P01.video-120-7.m4s")
		audPart := filepath.Join(itemDir, ".trace-P01.audio-30280.m4s.part")
		if _, err := os.Stat(vidTemp); err != nil {
			t.Fatalf("expected completed video temp preserved on pause: %v", err)
		}
		if _, err := os.Stat(audPart); err != nil {
			t.Fatalf("expected partial audio .part preserved on pause: %v", err)
		}

		// Step 2: Resume with video_stream failing terminally (404 or pre-claim URL rejection).
		if preClaimReject {
			videoBadURL.Store(true)
		} else {
			videoFail404.Store(true)
		}
		if _, err := mgr.Resume(upg1.TaskID); err != nil {
			t.Fatalf("Resume(1): %v", err)
		}
		term1 := waitForTaskTerminal(t, mgr, upg1.TaskID, 10*time.Second)
		if term1.Status != "partial" || term1.ErrorKind != site.ErrKindUnavailable {
			t.Fatalf("resumed terminal state = status=%q kind=%q msg=%q, want partial/unavailable", term1.Status, term1.ErrorKind, term1.ErrorMessage)
		}
		// Both previously completed .trace-P01.video-120-7.m4s and .trace-P01.audio-30280.m4s.part
		// MUST be cleaned from disk, while original P01.mp4 stays intact.
		for _, p := range []string{vidTemp, vidTemp + ".part", audPart} {
			if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
				t.Fatalf("expected %s cleaned after pause->resume terminal failure, stat err=%v", p, statErr)
			}
		}
		if raw, err := os.ReadFile(origMP4); err != nil || !bytes.Equal(raw, origBody) {
			t.Fatalf("original P01.mp4 modified: err=%v len=%d", err, len(raw))
		}

		// Step 3: Restore healthy streams and enqueue a brand-new Upgrade -> must succeed with zero ErrKindStorage.
		videoFail404.Store(false)
		videoBadURL.Store(false)
		failSecondAudioChunk.Store(false)
		upg2, err := mgr.Upgrade(ctx, bvid)
		if err != nil {
			t.Fatalf("Upgrade(2): %v", err)
		}
		term2 := waitForTaskTerminal(t, mgr, upg2.TaskID, 10*time.Second)
		if term2.Status != "completed" || term2.ErrorKind != "" {
			t.Fatalf("subsequent upgrade failed: status=%q kind=%q msg=%q", term2.Status, term2.ErrorKind, term2.ErrorMessage)
		}
		upgradedMeta, ok, err := libStore.GetItem("bilibili:video:" + bvid)
		if err != nil || !ok || len(upgradedMeta.Parts) != 1 || upgradedMeta.Parts[0].Video.Quality != 120 {
			t.Fatalf("unexpected upgraded item after recovery: ok=%v err=%v parts=%+v", ok, err, upgradedMeta.Parts)
		}
	}

	t.Run("ResumeVideoHits404", func(t *testing.T) {
		runCase(t, false, "BV1resTerm01", 934101)
	})
	t.Run("ResumeVideoHitsPreClaimURLRejection", func(t *testing.T) {
		runCase(t, true, "BV1resTerm02", 934102)
	})
}

func TestCancelAndResumeWorkerTeardownCleanupHandOff(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatal(err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatal(err)
	}
	chunkSize := int64(len(aBytes) / 3)
	if chunkSize <= 0 {
		t.Fatalf("synthetic audio too small: %d", len(aBytes))
	}

	setupProtectedUpgradeEnv := func(t *testing.T, bvid string, cid int64, failSecondAudio *atomic.Bool, failAudio404 *atomic.Bool, seedProtectedLocal bool) (*Manager, *library.Store, string, string, []byte) {
		t.Helper()
		var apiURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": bvid, "aid": cid, "title": "TeardownHandOff", "duration": 2,
					"owner": map[string]any{"mid": 93501, "name": "SynthTeardown"},
					"pages": []map[string]any{{"cid": cid, "page": 1, "part": "P1", "duration": 2}},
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
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": apiURL + "/media/video.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": apiURL + "/media/audio.m4s"}},
					},
				},
			})
		})
		mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
			serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
		})
		mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
			rng := strings.TrimSpace(r.Header.Get("Range"))
			if strings.HasPrefix(rng, "bytes=") {
				spec := strings.TrimPrefix(rng, "bytes=")
				if dash := strings.IndexByte(spec, '-'); dash > 0 {
					if start, pErr := strconv.ParseInt(spec[:dash], 10, 64); pErr == nil && start >= chunkSize {
						if failAudio404 != nil && failAudio404.Load() {
							w.WriteHeader(http.StatusNotFound)
							return
						}
						if failSecondAudio != nil && failSecondAudio.Load() {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
					}
				}
			}
			serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		apiURL = srv.URL
		mgr.chunkSize = chunkSize
		mgr.SetBackoffScale(time.Millisecond)
		cfg := mgr.dlSettings
		cfg.VideoQuality = "4K"
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		mgr.UpdateSettings(cfg)

		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "93501", "videos", bvid)
		origMP4 := filepath.Join(itemDir, "P01.mp4")
		origBody := []byte("original-720p-protected-teardown")
		if seedProtectedLocal {
			if err := os.MkdirAll(itemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(origMP4, origBody, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
				Version: 1, ID: "video:" + bvid, Site: "bilibili", Kind: "video", Status: "complete",
				Title: "TeardownHandOff", Author: library.ItemAuthor{Mid: 93501, Name: "SynthTeardown"},
				ExpectedPages: []int{1},
				Parts: []library.VideoPartRecord{{
					CID: cid, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
					Video: library.PartVideoInfo{Quality: 64, QualityName: "720P", CodecID: 7, Width: 1280, Height: 720},
					Audio: library.PartAudioInfo{Quality: 30280, Name: "192K AAC", SavedAs: "P01.mp4"},
				}},
				Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(origBody))}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		return mgr, libStore, itemDir, origMP4, origBody
	}

	// Deterministic regression for issue #488: Cancel arrives after runTask has
	// persisted status="paused" and returned, while the worker is still registered
	// in activeRun right before finishActiveWorker acquires m.mu.
	t.Run("CancelBeforeWorkerExitsActiveRun", func(t *testing.T) {
		var failSecondAudio atomic.Bool
		failSecondAudio.Store(true)
		mgr, _, itemDir, origMP4, origBody := setupProtectedUpgradeEnv(t, "BV1tdCan01", 935101, &failSecondAudio, nil, true)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		enteredTeardown := make(chan string, 1)
		releaseTeardown := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseTeardown) }) }
		mgr.mu.Lock()
		mgr.testBeforeWorkerTeardown = func(taskID string) {
			select {
			case enteredTeardown <- taskID:
			default:
			}
			select {
			case <-releaseTeardown:
			case <-ctx.Done():
			}
		}
		mgr.mu.Unlock()

		if err := mgr.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()
		defer release()

		upg, err := mgr.Upgrade(ctx, "BV1tdCan01")
		if err != nil {
			t.Fatalf("Upgrade: %v", err)
		}

		select {
		case gotID := <-enteredTeardown:
			if gotID != upg.TaskID {
				t.Fatalf("teardown hook taskID = %q, want %q", gotID, upg.TaskID)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for worker to enter teardown: %v", ctx.Err())
		}

		paused, ok, err := mgr.GetTask(upg.TaskID)
		if err != nil || !ok || paused.Status != "paused" || paused.PauseReason != "network" {
			t.Fatalf("expected paused/network task before teardown, got ok=%v err=%v task=%+v", ok, err, paused)
		}
		if !mgr.isTaskRunning(upg.TaskID) {
			t.Fatal("expected worker to remain in activeRun while paused before finishActiveWorker")
		}
		vidTemp := filepath.Join(itemDir, ".trace-P01.video-120-7.m4s")
		audPart := filepath.Join(itemDir, ".trace-P01.audio-30280.m4s.part")
		for _, p := range []string{vidTemp, audPart} {
			if _, statErr := os.Stat(p); statErr != nil {
				t.Fatalf("expected %s present before Cancel: %v", p, statErr)
			}
		}

		// Cancel while activeRun still contains the exiting worker: Cancel marks
		// the task canceled without touching disk while the worker is live.
		canceledTask, err := mgr.Cancel(upg.TaskID)
		if err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		if canceledTask.Status != "canceled" {
			t.Fatalf("Cancel status = %q, want canceled", canceledTask.Status)
		}
		for _, p := range []string{vidTemp, audPart} {
			if _, statErr := os.Stat(p); statErr != nil {
				t.Fatalf("Cancel must defer disk deletion to active worker teardown; %s stat err=%v", p, statErr)
			}
		}
		if err := mgr.Remove(upg.TaskID); err == nil {
			t.Fatal("Remove must fail while worker still owns activeRun")
		}

		// Allow finishActiveWorker to proceed: it must observe status="canceled"
		// under m.mu and delete both temp streams BEFORE deleting activeRun.
		release()
		term := waitForTaskTerminal(t, mgr, upg.TaskID, 10*time.Second)
		if term.Status != "canceled" {
			t.Fatalf("terminal status = %q, want canceled", term.Status)
		}
		for _, p := range []string{vidTemp, audPart} {
			if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
				t.Fatalf("expected %s cleaned synchronously before activeRun removal, stat err=%v", p, statErr)
			}
		}
		if raw, err := os.ReadFile(origMP4); err != nil || !bytes.Equal(raw, origBody) {
			t.Fatalf("original P01.mp4 modified after Cancel: err=%v", err)
		}
		if err := mgr.Remove(upg.TaskID); err != nil {
			t.Fatalf("Remove after worker teardown failed: %v", err)
		}
	})

	// When Cancel arrives after the worker has already exited activeRun, Cancel
	// must read and clean owned temp streams synchronously under m.mu before returning.
	t.Run("CancelAfterWorkerExitsActiveRunCleansSynchronously", func(t *testing.T) {
		var failSecondAudio atomic.Bool
		failSecondAudio.Store(true)
		mgr, _, itemDir, origMP4, origBody := setupProtectedUpgradeEnv(t, "BV1tdCan02", 935102, &failSecondAudio, nil, true)

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := mgr.Start(ctx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		upg, err := mgr.Upgrade(ctx, "BV1tdCan02")
		if err != nil {
			t.Fatalf("Upgrade: %v", err)
		}
		paused := waitForTaskTerminal(t, mgr, upg.TaskID, 10*time.Second)
		if paused.Status != "paused" || paused.PauseReason != "network" {
			t.Fatalf("expected paused/network after worker exit, got %+v", paused)
		}
		vidTemp := filepath.Join(itemDir, ".trace-P01.video-120-7.m4s")
		audPart := filepath.Join(itemDir, ".trace-P01.audio-30280.m4s.part")
		for _, p := range []string{vidTemp, audPart} {
			if _, statErr := os.Stat(p); statErr != nil {
				t.Fatalf("expected %s preserved on network pause: %v", p, statErr)
			}
		}

		if _, err := mgr.Cancel(upg.TaskID); err != nil {
			t.Fatalf("Cancel: %v", err)
		}
		// Zero polling: cleanup must already be complete when Cancel returns for an idle task.
		for _, p := range []string{vidTemp, audPart} {
			if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
				t.Fatalf("expected %s cleaned synchronously before Cancel returned, stat err=%v", p, statErr)
			}
		}
		if raw, err := os.ReadFile(origMP4); err != nil || !bytes.Equal(raw, origBody) {
			t.Fatalf("original P01.mp4 modified after Cancel: err=%v", err)
		}
		if err := mgr.Remove(upg.TaskID); err != nil {
			t.Fatalf("Remove after Cancel failed: %v", err)
		}
	})

	// Same activeRun hand-off for Resume & RetryActionable: if a failed/partial
	// task drops a failed temp stream row while the exiting worker is still in
	// activeRun, cleanup is deferred to finishActiveWorker and completes before
	// the re-queued task is dispatched (preventing ErrKindStorage on retry).
	for _, viaBatch := range []bool{false, true} {
		name := "ResumeBeforeWorkerExitsActiveRunDefersPrunedCleanup"
		bvid := "BV1tdRes01"
		cid := int64(935103)
		if viaBatch {
			name = "RetryActionableBeforeWorkerExitsActiveRunDefersPrunedCleanup"
			bvid = "BV1tdRes02"
			cid = 935104
		}
		t.Run(name, func(t *testing.T) {
			var failAudio404 atomic.Bool
			failAudio404.Store(true)
			mgr, libStore, itemDir, _, _ := setupProtectedUpgradeEnv(t, bvid, cid, nil, &failAudio404, false)

			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			enteredTeardown := make(chan string, 1)
			releaseTeardown := make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(releaseTeardown) }) }
			var hookHits atomic.Int32
			mgr.mu.Lock()
			mgr.testBeforeWorkerTeardown = func(taskID string) {
				if hookHits.Add(1) != 1 {
					return
				}
				select {
				case enteredTeardown <- taskID:
				default:
				}
				select {
				case <-releaseTeardown:
				case <-ctx.Done():
				}
			}
			mgr.mu.Unlock()

			if err := mgr.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer mgr.Stop()
			defer release()

			tasks, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: bvid, Source: "manual"})
			if err != nil || len(tasks) != 1 {
				t.Fatalf("EnqueueVideo: tasks=%+v err=%v", tasks, err)
			}
			taskID := tasks[0].TaskID

			select {
			case <-enteredTeardown:
			case <-ctx.Done():
				t.Fatalf("timed out waiting for first worker teardown: %v", ctx.Err())
			}

			first, ok, err := mgr.GetTask(taskID)
			if err != nil || !ok || (first.Status != "partial" && first.Status != "failed") {
				t.Fatalf("expected partial/failed task before teardown, got ok=%v err=%v task=%+v", ok, err, first)
			}
			audPart := filepath.Join(itemDir, ".trace-P01.audio-30280.m4s.part")
			if _, statErr := os.Stat(audPart); statErr != nil {
				t.Fatalf("expected failed audio .part present before retry: %v", statErr)
			}

			// Lift the 404 and re-queue while worker 1 still holds activeRun.
			failAudio404.Store(false)
			if viaBatch {
				res, bErr := mgr.RetryActionable(map[string]bool{"bilibili": true})
				if bErr != nil || res.Retried != 1 {
					t.Fatalf("RetryActionable = %+v, err=%v; want Retried=1", res, bErr)
				}
			} else {
				if _, rErr := mgr.Resume(taskID); rErr != nil {
					t.Fatalf("Resume: %v", rErr)
				}
			}
			// Must NOT touch disk while worker 1 is still active, and DB row must
			// already have dropped the failed audio_stream entry so worker 2 relies
			// on finishActiveWorker draining pendingPrunedCleanups.
			if _, statErr := os.Stat(audPart); statErr != nil {
				t.Fatalf("retry must defer pruned temp cleanup while worker is active: %v", statErr)
			}
			queued, ok, gErr := mgr.GetTask(taskID)
			if gErr != nil || !ok || queued.Status != "queued" {
				t.Fatalf("expected queued task after retry, got ok=%v err=%v task=%+v", ok, gErr, queued)
			}
			for _, f := range queued.Files {
				if taskFileIdentity(f.Path) == ".trace-P01.audio-30280.m4s" {
					t.Fatalf("expected failed audio temp pruned from queued task files before worker exit, got %+v", queued.Files)
				}
			}

			// Release worker 1: finishActiveWorker cleans the pruned audio .part
			// before releasing activeRun and waking worker 2, so retry completes
			// cleanly without ErrKindStorage.
			release()
			done := waitForTaskTerminal(t, mgr, taskID, 10*time.Second)
			if done.Status != "completed" || done.ErrorKind != "" {
				t.Fatalf("retried task failed: status=%q kind=%q msg=%q", done.Status, done.ErrorKind, done.ErrorMessage)
			}
			meta, ok, err := libStore.GetItem("bilibili:video:" + bvid)
			if err != nil || !ok || meta.Status != "complete" || len(meta.Parts) != 1 {
				t.Fatalf("unexpected library item after deferred-cleanup retry: ok=%v err=%v meta=%+v", ok, err, meta)
			}
		})
	}

	// Barrier-synchronized race stress directly exercising the #488 interleaving:
	// finishActiveWorker and Cancel race concurrently after runTask persisted
	// status="paused". Regardless of which goroutine acquires m.mu first, both
	// owned temp streams must be deleted by the time both calls return.
	t.Run("CancelConcurrentWithWorkerTeardownNeverLeaksTempFiles", func(t *testing.T) {
		mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
		root := t.TempDir()
		now := time.Now().UTC().Format(time.RFC3339)

		for i := 0; i < 40; i++ {
			taskID := "dl-race-teardown-" + strconv.Itoa(i)
			itemDir := filepath.Join(root, "item-"+strconv.Itoa(i))
			if err := os.MkdirAll(itemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			vidRel := ".trace-P01.video-120-7.m4s"
			audRel := ".trace-P01.audio-30280.m4s"
			vidTemp := filepath.Join(itemDir, vidRel)
			audPart := filepath.Join(itemDir, audRel+".part")
			origMP4 := filepath.Join(itemDir, "P01.mp4")
			if err := os.WriteFile(vidTemp, []byte("vid-temp"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(audPart, []byte("aud-part"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(origMP4, []byte("keep-mp4"), 0o600); err != nil {
				t.Fatal(err)
			}

			filesJSON, _ := json.Marshal([]TaskFileProgress{
				{Owned: true, Role: "video_stream", Path: vidRel, Status: "completed", DownloadedBytes: 8, TotalBytes: 8},
				{Owned: true, Role: "audio_stream", Path: audRel, Status: "downloading", DownloadedBytes: 8, TotalBytes: 24},
			})
			if _, err := mgr.db.Exec(`
				INSERT INTO download_tasks (
					task_id, site, kind, source, target_id, cid, page, title, part_title,
					mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
					status, pause_reason, error_kind, error_message, quality_hint,
					bytes_downloaded, total_bytes, progress, item_key, item_dir,
					files_json, attempts_json, created_at, updated_at, via_json
				) VALUES (?, 'bilibili', 'upgrade', 'manual', ?, ?, 1, 'RaceTeardown', '',
					93501, '93501', 'SynthRace', '', '', 0,
					'paused', 'network', 'network', 'paused', '',
					8, 32, 0.25, ?, ?,
					?, '[]', ?, ?, '')
			`, taskID, "BV1rc"+strconv.Itoa(i), int64(935200+i), "bilibili:video:BV1rc"+strconv.Itoa(i), itemDir, string(filesJSON), now, now); err != nil {
				t.Fatal(err)
			}

			mgr.mu.Lock()
			mgr.activeRun[taskID] = func() {}
			mgr.activeSite[taskID] = "bilibili"
			mgr.mu.Unlock()
			// Seed a stale storage fault on even iterations to verify Cancel +
			// finishActiveWorker never let taskFaults mask DB status="canceled".
			if i%2 == 0 {
				mgr.taskFaults.Store(taskID, Task{TaskID: taskID, Status: "failed", ErrorKind: "storage"})
			}

			task := Task{TaskID: taskID, Site: "bilibili"}
			start := make(chan struct{})
			var wg sync.WaitGroup
			var cancelErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				mgr.finishActiveWorker(task)
			}()
			go func() {
				defer wg.Done()
				<-start
				_, cancelErr = mgr.Cancel(taskID)
			}()
			close(start)
			wg.Wait()

			if cancelErr != nil {
				t.Fatalf("iter %d: Cancel err = %v", i, cancelErr)
			}
			if mgr.isTaskRunning(taskID) {
				t.Fatalf("iter %d: task still in activeRun after teardown", i)
			}
			for _, p := range []string{vidTemp, audPart} {
				if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
					t.Fatalf("iter %d: expected %s deleted after concurrent Cancel + finishActiveWorker, stat err=%v", i, p, statErr)
				}
			}
			if raw, err := os.ReadFile(origMP4); err != nil || string(raw) != "keep-mp4" {
				t.Fatalf("iter %d: original P01.mp4 damaged: err=%v body=%q", i, err, string(raw))
			}
			if err := mgr.Remove(taskID); err != nil {
				t.Fatalf("iter %d: Remove failed: %v", i, err)
			}
		}
	})
}
