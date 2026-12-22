package download

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/testutil"
)

func TestDASHTempRelPreservesUntrackedFileAndResumesOwnPart(t *testing.T) {
	for _, suffix := range []string{"", ".part"} {
		dir := t.TempDir()
		task := &Task{TaskID: "dl-test", ItemDir: dir}
		req := bilibiliPartMediaRequest{WorkDir: dir, DownloadTask: task, RecoveringPartial: true}
		m := &Manager{}
		legacy := "P01.audio-30280.m4s"
		normal := storage.TempPrefix + legacy
		existing := filepath.Join(dir, normal+suffix)
		testutil.NoError(t, os.WriteFile(existing, []byte("prior"), 0600))
		alt := m.dashTempRel(req, legacy)
		if alt == normal || !isTempStagingPath(alt) {
			t.Fatalf("unexpected staging name %s", alt)
		}
		task.Files = []TaskFileProgress{{Path: legacy, Owned: true, ItemDir: dir, Status: "paused"}}
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, legacy), []byte("legacy"), 0600))
		occupied := filepath.Join(dir, alt+suffix)
		testutil.NoError(t, os.WriteFile(occupied, []byte("occupied"), 0600))
		m.adoptLegacyName(task, dir, legacy, alt)
		if task.Files[0].Path != legacy || taskOwnsRel(task, dir, alt) {
			t.Fatal("took ownership of occupied destination")
		}
		if got, err := os.ReadFile(occupied); err != nil || string(got) != "occupied" {
			t.Fatal("overwrote occupied destination")
		}
		testutil.NoError(t, os.Remove(occupied))
		task.Files = []TaskFileProgress{{Path: alt, Owned: true, ItemDir: dir, Status: "paused"}}
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, alt+".part"), []byte("new"), 0600))
		if got, err := os.ReadFile(existing); err != nil || string(got) != "prior" {
			t.Fatal("untracked file modified")
		}
		testutil.NoError(t, os.Remove(existing))
		if m.dashTempRel(req, legacy) != alt {
			t.Fatal("lost resume path")
		}
	}
}

func TestBilibiliPartRefresherCachesSingleRefreshAndDetectsDrift(t *testing.T) {
	t.Parallel()

	// Nil manager / nil client guard returns ErrKindAuthRequired without panicking.
	nilRef := newBilibiliPartRefresher(nil, "BV1ref000001", 101, site.PlaySelectionOptions{}, "dash")
	if _, err := nilRef.refresh(context.Background()); !site.IsKind(err, site.ErrKindAuthRequired) {
		t.Fatalf("nil manager refresh err = %v, want ErrKindAuthRequired", err)
	}

	var playURLHits atomic.Int32
	var modeMode atomic.Int32 // 0=matching dash, 1=durl mode drift
	mux := http.NewServeMux()
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		playURLHits.Add(1)
		if modeMode.Load() == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality":        80,
					"accept_quality": []int{80},
					"timelength":     2000,
					"durl":           []map[string]any{{"order": 1, "length": 2000, "size": 100, "url": "https://upos-sz-mirrorcos.bilivideo.com/durl.mp4"}},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        80,
				"accept_quality": []int{80},
				"timelength":     2000,
				"dash": map[string]any{
					"duration": 2,
					"video": []map[string]any{
						{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 3000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v80_fresh.m4s"},
					},
					"audio": []map[string]any{
						{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/a192_fresh.m4s"},
					},
				},
			},
		})
	})

	mgr, _, _ := setupDownloadEnv(t, mux, 1)
	ctx := context.Background()

	// 1. Single PlayURL refresh is cached and shared across videoURLsFor and audioURLsFor.
	ref := newBilibiliPartRefresher(mgr, "BV1ref000001", 101, site.PlaySelectionOptions{TargetQn: 80}, "dash")
	vURLs, err := ref.videoURLsFor(ctx, site.SelectedVideoStream{Quality: 80, CodecID: 7, Codecs: "avc1"})()
	if err != nil || len(vURLs) != 1 || vURLs[0] != "https://upos-sz-mirrorcos.bilivideo.com/v80_fresh.m4s" {
		t.Fatalf("videoURLsFor = (%v, %v)", vURLs, err)
	}
	aURLs, err := ref.audioURLsFor(ctx, site.SelectedAudioStream{Quality: 30280, Codecs: "mp4a.40.2"})()
	if err != nil || len(aURLs) != 1 || aURLs[0] != "https://upos-sz-mirrorcos.bilivideo.com/a192_fresh.m4s" {
		t.Fatalf("audioURLsFor = (%v, %v)", aURLs, err)
	}
	if got := playURLHits.Load(); got != 1 {
		t.Fatalf("expected 1 cached PlayURL refresh across video+audio callbacks, got %d", got)
	}

	// 2. Codec/quality drift on cached refresh fails with ErrKindUnavailable.
	if _, err := ref.videoURLsFor(ctx, site.SelectedVideoStream{Quality: 120, CodecID: 12, Codecs: "hev1"})(); !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("drifted video stream err = %v, want ErrKindUnavailable", err)
	}
	if _, err := ref.audioURLsFor(ctx, site.SelectedAudioStream{Quality: 30251, Codecs: "fLaC"})(); !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("drifted audio stream err = %v, want ErrKindUnavailable", err)
	}
	if got := playURLHits.Load(); got != 1 {
		t.Fatalf("drift checks must reuse cached PlayPlan without extra PlayURL calls, got %d", got)
	}

	// 3. Mode drift (dash -> durl) fails with ErrKindUnavailable.
	modeMode.Store(1)
	refDrift := newBilibiliPartRefresher(mgr, "BV1ref000002", 102, site.PlaySelectionOptions{TargetQn: 80}, "dash")
	if _, err := refDrift.videoURLsFor(ctx, site.SelectedVideoStream{Quality: 80, CodecID: 7, Codecs: "avc1"})(); !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("mode drift err = %v, want ErrKindUnavailable", err)
	}
}

func TestProtectedTempTrackerCleanupMatrix(t *testing.T) {
	t.Parallel()
	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	itemDir := t.TempDir()

	writeFile := func(rel string) string {
		t.Helper()
		full := filepath.Join(itemDir, rel)
		testutil.NoError(t, os.WriteFile(full, []byte("synth"), 0o600))
		return full
	}

	// Seed files:
	// - Live P01.mp4 (must NEVER be deleted)
	// - Other page temp .trace-P02.video-80-7.m4s (must NEVER be deleted)
	// - Non-owned P01 temp .trace-P01.audio-30232.m4s (must NEVER be deleted)
	// - Tracked P01 temps (intermediate, createdHigh, mux .part, durl stage, owned carry-over on task & ProgressOwner)
	liveMP4 := writeFile("P01.mp4")
	otherPageTemp := writeFile(storage.TempPrefix + "P02.video-80-7.m4s")
	unownedTemp := writeFile(storage.TempPrefix + "P01.audio-30232.m4s")
	interTemp := writeFile(storage.TempPrefix + "P01.video-120-7.m4s")
	createdHigh := writeFile("P01.audio-30251.m4a")
	muxPart := writeFile("P01.mp4" + storage.TempSuffix)
	durlStage := writeFile("P01.mp4" + stageSuffix)
	carryTaskTemp := writeFile(storage.TempPrefix + "P01.audio-30280.m4s")
	carryOwnerTemp := writeFile(storage.TempPrefix + "P01.video-80-12.m4s")

	ownerTask := &Task{
		TaskID:  "owner-1",
		ItemDir: itemDir,
		Files: []TaskFileProgress{
			{Role: "video_stream", Path: storage.TempPrefix + "P01.video-80-12.m4s", Status: "paused", Owned: true, ItemDir: itemDir},
		},
	}
	task := &Task{
		TaskID:        "child-1",
		ItemDir:       itemDir,
		ProgressOwner: ownerTask,
		Files: []TaskFileProgress{
			{Role: "audio_stream", Path: storage.TempPrefix + "P01.audio-30280.m4s", Status: "paused", Owned: true, ItemDir: itemDir},
			{Role: "audio_stream", Path: storage.TempPrefix + "P01.audio-30232.m4s", Status: "paused", Owned: false, ItemDir: itemDir},
			{Role: "video_stream", Path: storage.TempPrefix + "P02.video-80-7.m4s", Status: "paused", Owned: true, ItemDir: itemDir},
		},
	}

	tr := newProtectedTempTracker(mgr, task, itemDir, 1, "P01.mp4", true)
	tr.addIntermediate(library.MediaFile{Role: "video_stream", Path: storage.TempPrefix + "P01.video-120-7.m4s"})
	tr.setCreatedHigh("P01.audio-30251.m4a")
	tr.markMuxStarted()
	tr.setStageRel("P01.mp4" + stageSuffix)

	// Pause/cancel errors must retain all temp files for resume.
	pausedCtx, cancel := context.WithCancel(context.Background())
	cancel()
	tr.cleanupOnFailure(pausedCtx, context.Canceled)
	for _, p := range []string{interTemp, createdHigh, muxPart, durlStage, carryTaskTemp, carryOwnerTemp} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected pause/cancel to retain %s, stat err=%v", filepath.Base(p), err)
		}
	}

	// Swapped tracker must retain files even on later error.
	tr.markSwapped()
	tr.cleanupOnFailure(context.Background(), errors.New("post-swap error"))
	if _, err := os.Stat(interTemp); err != nil {
		t.Fatalf("expected swapped tracker not to delete %s", filepath.Base(interTemp))
	}

	// Active unswapped terminal error cleans all owned P01 temps while sparing live, P02, and unowned files.
	tr.swapped = false
	tr.cleanupOnFailure(context.Background(), &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnavailable, Message: "terminal"})
	for _, gone := range []string{interTemp, createdHigh, muxPart, durlStage, carryTaskTemp, carryOwnerTemp} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected terminal failure to remove %s, stat err=%v", filepath.Base(gone), err)
		}
	}
	for _, keep := range []string{liveMP4, otherPageTemp, unownedTemp} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("expected %s to remain untouched, stat err=%v", filepath.Base(keep), err)
		}
	}
}

func TestDownloadBilibiliPartMediaLiveAndStagedParity(t *testing.T) {
	t.Parallel()
	videoM4S, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	audioM4S, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	durlMP4 := buildProgressiveMP4WithSpecs(t, 1280, 720, 60, 4096)

	var videoHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/media/v_dead.m4s", func(w http.ResponseWriter, r *http.Request) {
		videoHits.Add(1)
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/media/v_ok.m4s", func(w http.ResponseWriter, r *http.Request) {
		videoHits.Add(1)
		http.ServeContent(w, r, "v_ok.m4s", time.Unix(0, 0), bytes.NewReader(videoM4S))
	})
	mux.HandleFunc("/media/a_dead.m4s", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/media/a_ok.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a_ok.m4s", time.Unix(0, 0), bytes.NewReader(audioM4S))
	})
	mux.HandleFunc("/media/durl.mp4", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "durl.mp4", time.Unix(0, 0), bytes.NewReader(durlMP4))
	})

	mgr, _, srv := setupDownloadEnv(t, mux, 1)
	ctx := context.Background()

	t.Run("dash_codec_and_audio_fallback_live_and_staged_parity", func(t *testing.T) {
		plan := site.PlayPlan{
			Mode:     "dash",
			Duration: 2,
			Video: site.SelectedVideoStream{
				Quality: 80, QualityName: "1080P 高清", CodecID: 12, Codecs: "hev1",
				Width: 1920, Height: 1080, FrameRate: "30", Bandwidth: 3000000,
				URLs: []string{srv.URL + "/media/v_dead.m4s"},
			},
			FallbackVideos: []site.SelectedVideoStream{{
				Quality: 80, QualityName: "1080P 高清", CodecID: 7, Codecs: "avc1",
				Width: 1920, Height: 1080, FrameRate: "30", Bandwidth: 2800000,
				URLs: []string{srv.URL + "/media/v_ok.m4s"},
			}},
			Audio: &site.SelectedAudioStream{
				Quality: 30280, Name: "192K", Codecs: "mp4a.40.2",
				URLs: []string{srv.URL + "/media/a_dead.m4s"},
			},
			FallbackAudios: []site.SelectedAudioStream{{
				Quality: 30232, Name: "132K", Codecs: "mp4a.40.2",
				URLs: []string{srv.URL + "/media/a_ok.m4s"},
			}},
		}

		for _, staged := range []bool{false, true} {
			workDir := t.TempDir()
			mp4Target := filepath.Join(workDir, "P01.mp4")
			if staged {
				var pErr error
				mp4Target, pErr = stagedFullPath(workDir, "P01.mp4")
				if pErr != nil {
					t.Fatal(pErr)
				}
			}
			tk := &Task{TaskID: "dash-parity", ItemDir: workDir}
			meta := library.ItemMetadata{ItemDir: workDir}
			res, err := mgr.downloadBilibiliPartMedia(ctx, bilibiliPartMediaRequest{
				BVID:         "BV1par000001",
				CID:          201,
				LocalPage:    1,
				LogPage:      1,
				Duration:     2,
				MP4Rel:       "P01.mp4",
				MP4Target:    mp4Target,
				WorkDir:      workDir,
				Staged:       staged,
				Plan:         plan,
				DownloadTask: tk,
				LogTask:      tk,
				LiveMeta:     &meta,
			})
			if err != nil {
				t.Fatalf("staged=%v downloadBilibiliPartMedia: %v", staged, err)
			}
			if res.PartVideo.CodecID != 7 || res.PartVideo.Codecs != "avc1" {
				t.Fatalf("staged=%v expected fallback video codec 7/avc1, got %+v", staged, res.PartVideo)
			}
			if res.PartAudio.Quality != 30232 || res.PartAudio.SavedAs != "P01.mp4" {
				t.Fatalf("staged=%v expected fallback audio 30232/P01.mp4, got %+v", staged, res.PartAudio)
			}
			if res.Summary.FileBytes <= 0 || res.ReadyPath == "" {
				t.Fatalf("staged=%v missing verified output summary/readyPath: %+v", staged, res)
			}
			if _, statErr := os.Stat(res.ReadyPath); statErr != nil {
				t.Fatalf("staged=%v ReadyPath missing: %v", staged, statErr)
			}
		}
	})

	t.Run("audio_first_strict_floor_exits_before_video_download", func(t *testing.T) {
		videoHits.Store(0)
		workDir := t.TempDir()
		tk := &Task{TaskID: "audio-first-1", ItemDir: workDir}
		meta := library.ItemMetadata{ItemDir: workDir}
		plan := site.PlayPlan{
			Mode:     "dash",
			Duration: 2,
			Video: site.SelectedVideoStream{
				Quality: 120, CodecID: 7, Codecs: "avc1", Width: 3840, Height: 2160,
				URLs: []string{srv.URL + "/media/v_ok.m4s"},
			},
			Audio: &site.SelectedAudioStream{
				Quality: 30280, Name: "192K", Codecs: "mp4a.40.2",
				URLs: []string{srv.URL + "/media/a_dead.m4s"},
			},
			FallbackAudios: []site.SelectedAudioStream{{
				Quality: 30232, Name: "132K", Codecs: "mp4a.40.2",
				URLs: []string{srv.URL + "/media/a_ok.m4s"},
			}},
			Available: site.AvailableStreams{BestAudio: 30280},
		}
		_, err := mgr.downloadBilibiliPartMedia(ctx, bilibiliPartMediaRequest{
			BVID:              "BV1par000002",
			CID:               202,
			LocalPage:         1,
			LogPage:           1,
			Duration:          2,
			MP4Rel:            "P01.mp4",
			MP4Target:         filepath.Join(workDir, "P01.mp4"),
			WorkDir:           workDir,
			Staged:            false,
			Plan:              plan,
			DownloadTask:      tk,
			LogTask:           tk,
			LiveMeta:          &meta,
			HasProtectedLocal: true,
			Upgrade:           true,
			VideoUpgraded:     false,
			AudioFirst:        true,
			OldAudioQuality:   30232,
		})
		if err == nil {
			t.Fatal("expected strictAudioFloor failure when higher audio 30280 returns 404")
		}
		if got := videoHits.Load(); got != 0 {
			t.Fatalf("audio-first strict floor failure must exit before downloading video, got %d video hits", got)
		}
	})

	t.Run("durl_summary_backfill_live_and_staged_parity", func(t *testing.T) {
		plan := site.PlayPlan{
			Mode:     "durl",
			Duration: 1,
			Video: site.SelectedVideoStream{
				Quality: 80, QualityName: "1080P 高清", CodecID: 7, Codecs: "avc1",
				URLs: []string{srv.URL + "/media/durl.mp4"},
			},
		}
		for _, staged := range []bool{false, true} {
			workDir := t.TempDir()
			mp4Target := filepath.Join(workDir, "P01.mp4")
			if staged {
				var pErr error
				mp4Target, pErr = stagedFullPath(workDir, "P01.mp4")
				if pErr != nil {
					t.Fatal(pErr)
				}
			}
			tk := &Task{TaskID: "durl-parity", ItemDir: workDir}
			res, err := mgr.downloadBilibiliPartMedia(ctx, bilibiliPartMediaRequest{
				BVID:         "BV1par000003",
				CID:          203,
				LocalPage:    1,
				LogPage:      1,
				Duration:     1,
				MP4Rel:       "P01.mp4",
				MP4Target:    mp4Target,
				WorkDir:      workDir,
				Staged:       staged,
				Plan:         plan,
				DownloadTask: tk,
				LogTask:      tk,
			})
			if err != nil {
				t.Fatalf("staged=%v durl downloadBilibiliPartMedia: %v", staged, err)
			}
			if res.PartVideo.Width != 1280 || res.PartVideo.Height != 720 || res.PartVideo.FrameRate != "60" || res.PartVideo.Bitrate <= 0 {
				t.Fatalf("staged=%v durl backfill mismatch: %+v", staged, res.PartVideo)
			}
		}
	})
}
