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

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestXRetweetSingleVideoChunkPauseResumePreservesStagePartOwnership(t *testing.T) {
	t.Parallel()
	mp4Payload := buildProgressiveWithoutElst(t, true, false, 16*1024)
	jpegPayload := syntheticJPEGMini()
	const chunkSize = int64(4096)
	if int64(len(mp4Payload)) <= chunkSize*2 {
		t.Fatalf("synthetic MP4 too small (%d bytes) for multi-chunk test", len(mp4Payload))
	}

	var failAfterFirstChunk atomic.Bool
	failAfterFirstChunk.Store(true)

	var rangeMu sync.Mutex
	var resumedRanges []string
	var recordResumed atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cover.jpg":
			serveRangeBytes(w, r, jpegPayload, "image/jpeg", 0, nil)
		case "/video.mp4":
			rng := strings.TrimSpace(r.Header.Get("Range"))
			if recordResumed.Load() {
				rangeMu.Lock()
				resumedRanges = append(resumedRanges, rng)
				rangeMu.Unlock()
			}
			// Parse start offset so chunk 1 succeeds while chunk 2+ returns 503 when gated.
			if failAfterFirstChunk.Load() && strings.HasPrefix(rng, "bytes=") {
				spec := strings.TrimPrefix(rng, "bytes=")
				if dash := strings.IndexByte(spec, '-'); dash > 0 {
					if start, err := strconv.ParseInt(spec[:dash], 10, 64); err == nil && start >= chunkSize {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
				}
			}
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, libStore, _ := setupDownloadEnv(t, http.NotFoundHandler(), 2)
	mgr.chunkSize = chunkSize
	mgr.backoffScale = time.Millisecond

	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)

	makeRetweetPlan := func(rtID, rtUID, rtName string) WorkDownloadPlan {
		return WorkDownloadPlan{
			Site:             site.X,
			Kind:             "dynamic",
			TargetID:         rtID,
			ItemKey:          "x:dynamic:" + rtID,
			AuthorUID:        rtUID,
			AuthorName:       rtName,
			AuthorUniqueID:   "synth_" + rtUID,
			Title:            "RT @synth_origin: 合成转发视频",
			Desc:             "RT @synth_origin: 合成转发视频",
			CanonicalURL:     "https://x.com/synth_" + rtUID + "/status/" + rtID,
			PubTs:            1765000100,
			DurationSec:      2,
			Width:            16,
			Height:           16,
			IsForward:        true,
			IsFastRetweet:    true,
			VideoFromOrigin:  true,
			OriginID:         "9100000000000000001",
			OriginAuthorUID:  "9100000000000000099",
			OriginAuthorName: "SynthOrigin",
			OriginText:       "合成原帖视频",
			MediaID:          "13_9100000000000000001",
			VideoGear:        "1080P",
			QualityName:      "1080P",
			Codec:            "avc",
			CoverURLs:        []string{srv.URL + "/cover.jpg"},
			VideoURLs:        []string{srv.URL + "/video.mp4"},
			Transport:        localhostTransport(site.X),
		}
	}

	const rtID1 = "9100000000000001001"
	const rtID2 = "9100000000000001002"
	planner.setWorkPlan(rtID1, func(_ int) (WorkDownloadPlan, error) {
		return makeRetweetPlan(rtID1, "9200000000000000001", "SynthRT1"), nil
	})
	planner.setWorkPlan(rtID2, func(_ int) (WorkDownloadPlan, error) {
		return makeRetweetPlan(rtID2, "9200000000000000002", "SynthRT2"), nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	tk1, err := mgr.EnqueueXWork(ctx, XWorkEnqueueRequest{
		TargetID: rtID1,
		Source:   "auto",
		Via:      &library.ItemVia{Reason: library.ViaForward, Site: "x", UID: "9200000000000000001", Name: "SynthRT1", DynamicID: rtID1},
	})
	if err != nil {
		t.Fatalf("EnqueueXWork(rt1): %v", err)
	}
	tk2, err := mgr.EnqueueXWork(ctx, XWorkEnqueueRequest{
		TargetID: rtID2,
		Source:   "auto",
		Via:      &library.ItemVia{Reason: library.ViaForward, Site: "x", UID: "9200000000000000002", Name: "SynthRT2", DynamicID: rtID2},
	})
	if err != nil {
		t.Fatalf("EnqueueXWork(rt2): %v", err)
	}

	paused1 := waitForTaskStatus(t, mgr, tk1.TaskID, "paused", 10*time.Second)
	paused2 := waitForTaskStatus(t, mgr, tk2.TaskID, "paused", 10*time.Second)

	for _, pt := range []Task{paused1, paused2} {
		if pt.PauseReason != "network" {
			t.Fatalf("task %s pauseReason = %q, want network", pt.TaskID, pt.PauseReason)
		}
		stagePart := filepath.Join(pt.ItemDir, "video.mp4"+stageSuffix+".part")
		st, statErr := os.Stat(stagePart)
		if statErr != nil || st.Size() != chunkSize {
			t.Fatalf("task %s expected %d-byte %s on disk, got err=%v size=%v", pt.TaskID, chunkSize, stagePart, statErr, st)
		}
		var sawStageOwned, sawVideo bool
		for _, f := range pt.Files {
			if f.Path == "video.mp4"+stageSuffix && f.Owned {
				sawStageOwned = true
			}
			if f.Path == "video.mp4" {
				sawVideo = true
				if f.Status == "failed" {
					t.Fatalf("paused task %s clobbered video.mp4 status to failed: %+v", pt.TaskID, f)
				}
				if f.DownloadedBytes == int64(len(jpegPayload)) && f.TotalBytes == int64(len(jpegPayload)) {
					t.Fatalf("paused task %s polluted video.mp4 with cover.jpg bytes: %+v", pt.TaskID, f)
				}
				if f.SpeedBps != 0 {
					t.Fatalf("paused task %s left non-zero video speed: %+v", pt.TaskID, f)
				}
			}
		}
		if !sawStageOwned || !sawVideo {
			t.Fatalf("paused task %s missing expected file rows (stageOwned=%v video=%v): %+v", pt.TaskID, sawStageOwned, sawVideo, pt.Files)
		}
	}

	// Lift network fault and resume rt1 via Resume and rt2 via RetryActionable.
	failAfterFirstChunk.Store(false)
	recordResumed.Store(true)

	if _, err := mgr.Resume(tk1.TaskID); err != nil {
		t.Fatalf("Resume(rt1): %v", err)
	}
	res, err := mgr.RetryActionable(map[string]bool{"x": true})
	if err != nil {
		t.Fatalf("RetryActionable: %v", err)
	}
	if res.Retried != 1 {
		t.Fatalf("RetryActionable retried=%d, want 1 (rt2 only, rt1 already queued)", res.Retried)
	}

	done1 := waitForTaskTerminal(t, mgr, tk1.TaskID, 10*time.Second)
	done2 := waitForTaskTerminal(t, mgr, tk2.TaskID, 10*time.Second)

	for _, dt := range []Task{done1, done2} {
		if dt.Status != "completed" || dt.ErrorKind != "" {
			t.Fatalf("task %s after resume = status=%q errKind=%q errMsg=%q, want completed", dt.TaskID, dt.Status, dt.ErrorKind, dt.ErrorMessage)
		}
		if _, err := os.Stat(filepath.Join(dt.ItemDir, "video.mp4"+stageSuffix+".part")); !os.IsNotExist(err) {
			t.Fatalf("task %s left stage.part.part behind after completion: %v", dt.TaskID, err)
		}
		item, ok, err := libStore.GetItem(dt.ItemKey)
		if err != nil || !ok {
			t.Fatalf("GetItem(%s): ok=%v err=%v", dt.ItemKey, ok, err)
		}
		if item.Status != "complete" || len(item.Missing) != 0 {
			t.Fatalf("item %s status=%q missing=%+v, want complete with zero missing", dt.ItemKey, item.Status, item.Missing)
		}
		if item.Origin == nil || !item.Origin.VideoFromOrigin {
			t.Fatalf("item %s missing Origin.VideoFromOrigin: %+v", dt.ItemKey, item.Origin)
		}
		var hasCover, hasVideo bool
		for _, mf := range item.Media {
			if mf.Role == "cover" && mf.FromOrigin {
				hasCover = true
			}
			if mf.Role == "video" && mf.Path == "video.mp4" && mf.FromOrigin && mf.Bytes > 0 {
				hasVideo = true
			}
		}
		if !hasCover || !hasVideo {
			t.Fatalf("item %s missing cover/video media: %+v", dt.ItemKey, item.Media)
		}
	}

	// Verify resumed requests actually continued from offset 4096 instead of starting over at 0.
	rangeMu.Lock()
	gotRanges := append([]string(nil), resumedRanges...)
	rangeMu.Unlock()
	sawOffsetResume := false
	for _, rng := range gotRanges {
		if strings.HasPrefix(rng, "bytes=4096-") {
			sawOffsetResume = true
			break
		}
	}
	if !sawOffsetResume {
		t.Fatalf("expected resumed Range request starting at bytes=4096-, got ranges=%v", gotRanges)
	}
}

func TestFailedAndPartialRetryPreservesTempStagingOwnershipAcrossSites(t *testing.T) {
	t.Parallel()
	mgr, libStore, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	now := time.Now().UTC().Format(time.RFC3339)

	// 1. Bilibili failed/partial retry with on-disk .trace-P01.video-80-7.m4s.part.
	biliDir := filepath.Join(libStore.CacheDir(), "bilibili", "30001", "videos", "BV1stageOwn01")
	if err := os.MkdirAll(biliDir, 0o700); err != nil {
		t.Fatal(err)
	}
	biliPart := filepath.Join(biliDir, ".trace-P01.video-80-7.m4s.part")
	if err := os.WriteFile(biliPart, bytes.Repeat([]byte("m"), 2048), 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify sanitizeAndRecomputeTerminalTask preserves owned on-disk temp staging rows
	// (normalized to waiting so recalculateTaskProgress does not count them as active).
	termTask := Task{
		TaskID:  "dl-bili-term",
		Site:    "bilibili",
		Status:  "partial",
		ItemDir: biliDir,
		Files: []TaskFileProgress{
			{Owned: true, Role: "video_stream", Path: ".trace-P01.video-80-7.m4s", Status: "downloading", DownloadedBytes: 2048, TotalBytes: 8192, SpeedBps: 500},
			{Owned: true, Role: "audio_stream", Path: ".trace-P01.audio-30280.m4s", Status: "downloading", DownloadedBytes: 1024, TotalBytes: 4096},
		},
	}
	sanitizeAndRecomputeTerminalTask(&termTask)
	if len(termTask.Files) != 1 || termTask.Files[0].Path != ".trace-P01.video-80-7.m4s" || termTask.Files[0].Status != "waiting" || !termTask.Files[0].Owned {
		t.Fatalf("sanitizeAndRecomputeTerminalTask did not keep on-disk temp stream cleanly: %+v", termTask.Files)
	}
	if termTask.BytesDownloaded != 0 || termTask.Progress != 0 {
		t.Fatalf("waiting temp staging row leaked into terminal progress: bytes=%d progress=%.2f", termTask.BytesDownloaded, termTask.Progress)
	}

	for _, status := range []string{"failed", "partial"} {
		taskID := "dl-bili-retry-" + status
		filesJSON, _ := json.Marshal([]TaskFileProgress{
			{Owned: true, Role: "cover", Path: "cover.jpg", Status: "completed", DownloadedBytes: 512, TotalBytes: 512},
			{Owned: true, Role: "video_stream", Path: ".trace-P01.video-80-7.m4s", Status: "downloading", DownloadedBytes: 2048, TotalBytes: 8192},
		})
		if _, err := mgr.db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, 'bilibili', 'video', 'manual', 'BV1stageOwn01', 101, 1, 'TempStage', '',
				30001, '30001', 'UP', '', '', 0,
				?, '', 'network', 'interrupted', '',
				2560, 8704, 0.29, 'bilibili:video:BV1stageOwn01', ?,
				?, '[]', ?, ?, '')
		`, taskID, status, biliDir, string(filesJSON), now, now); err != nil {
			t.Fatal(err)
		}

		resumed, err := mgr.Resume(taskID)
		if err != nil {
			t.Fatalf("Resume(%s): %v", taskID, err)
		}
		var keptTemp bool
		for _, f := range resumed.Files {
			if f.Path == ".trace-P01.video-80-7.m4s" && f.Owned && f.Status == "waiting" {
				keptTemp = true
			}
		}
		if !keptTemp {
			t.Fatalf("Resume(%s) dropped owned on-disk .trace-*.m4s checkpoint: %+v", taskID, resumed.Files)
		}
		if err := mgr.claimTaskFile(&resumed, biliDir, ".trace-P01.video-80-7.m4s", filepath.Join(biliDir, ".trace-P01.video-80-7.m4s")); err != nil {
			t.Fatalf("claimTaskFile after %s retry failed with storage conflict: %v", status, err)
		}
	}

	// 2. Explicitly failed temp staging files (Status: "failed") dropped by pruneTaskFilesForRetry
	// must be cleaned from disk on Resume and RetryActionable so claimTaskFile never trips storage.
	for _, viaBatch := range []bool{false, true} {
		tmpDir := filepath.Join(libStore.CacheDir(), "bilibili", "30002", "videos", "BV1failedTmp"+strconv.FormatBool(viaBatch))
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			t.Fatal(err)
		}
		failedTmp := filepath.Join(tmpDir, ".trace-P01.audio-30280.m4s.part")
		if err := os.WriteFile(failedTmp, []byte("dead-failed-temp"), 0o600); err != nil {
			t.Fatal(err)
		}
		taskID := "dl-bili-failed-tmp-" + strconv.FormatBool(viaBatch)
		filesJSON, _ := json.Marshal([]TaskFileProgress{
			{Owned: true, Role: "audio_stream", Path: ".trace-P01.audio-30280.m4s", Status: "failed", DownloadedBytes: 16, TotalBytes: 100},
		})
		if _, err := mgr.db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, 'bilibili', 'video', 'manual', ?, 102, 1, 'FailedTmp', '',
				30002, '30002', 'UP', '', '', 0,
				'failed', '', 'network', 'failed', '',
				0, 0, 0, ?, ?,
				?, '[]', ?, ?, '')
		`, taskID, "BV1failedTmp"+strconv.FormatBool(viaBatch), "bilibili:video:BV1failedTmp"+strconv.FormatBool(viaBatch), tmpDir, string(filesJSON), now, now); err != nil {
			t.Fatal(err)
		}
		if viaBatch {
			if _, err := mgr.RetryActionable(map[string]bool{"bilibili": true}); err != nil {
				t.Fatalf("RetryActionable(failed-tmp): %v", err)
			}
		} else {
			if _, err := mgr.Resume(taskID); err != nil {
				t.Fatalf("Resume(failed-tmp): %v", err)
			}
		}
		if _, err := os.Stat(failedTmp); !os.IsNotExist(err) {
			t.Fatalf("viaBatch=%v: expected dropped failed temp file %s to be deleted on retry, stat err=%v", viaBatch, failedTmp, err)
		}
		reloaded, ok, err := mgr.GetTask(taskID)
		if err != nil || !ok {
			t.Fatalf("GetTask(%s): ok=%v err=%v", taskID, ok, err)
		}
		if err := mgr.claimTaskFile(&reloaded, tmpDir, ".trace-P01.audio-30280.m4s", filepath.Join(tmpDir, ".trace-P01.audio-30280.m4s")); err != nil {
			t.Fatalf("viaBatch=%v: claimTaskFile after dropped failed temp cleanup failed: %v", viaBatch, err)
		}
	}

	// 3. All double-.part staging suffixes (.stage.part.part, .orig.part.part, .img.part.part, .aud.part.part)
	// must be detected by taskFileExistsOnDisk, preserved across failed/partial retry, and cleaned on cancel.
	multiDir := filepath.Join(libStore.CacheDir(), "douyin", "40001", "videos", "7400000000000000001")
	if err := os.MkdirAll(multiDir, 0o700); err != nil {
		t.Fatal(err)
	}
	suffixCases := []struct {
		rel      string
		diskName string
	}{
		{"video.mp4" + stageSuffix, "video.mp4" + stageSuffix + ".part"},
		{"video.mp4" + origSuffix, "video.mp4" + origSuffix + ".part"},
		{"cover" + imgSuffix, "cover" + imgSuffix + ".part"},
		{"music" + audSuffix, "music" + audSuffix + ".part"},
	}
	var allFiles []TaskFileProgress
	for _, sc := range suffixCases {
		f := TaskFileProgress{Owned: true, Path: sc.rel, Status: "downloading", DownloadedBytes: 1024, TotalBytes: 4096}
		if taskFileExistsOnDisk(multiDir, f) {
			t.Fatalf("taskFileExistsOnDisk(%s) = true before creating file", sc.rel)
		}
		if err := os.WriteFile(filepath.Join(multiDir, sc.diskName), bytes.Repeat([]byte("x"), 1024), 0o600); err != nil {
			t.Fatal(err)
		}
		if !taskFileExistsOnDisk(multiDir, f) {
			t.Fatalf("taskFileExistsOnDisk(%s) = false when %s exists on disk", sc.rel, sc.diskName)
		}
		allFiles = append(allFiles, f)
	}

	pruned, changed := pruneTaskFilesForRetry(Task{Status: "failed", ItemDir: multiDir, Files: allFiles})
	if !changed || len(pruned) != len(suffixCases) {
		t.Fatalf("pruneTaskFilesForRetry(failed) dropped on-disk staging files: changed=%v len=%d files=%+v", changed, len(pruned), pruned)
	}
	for _, pf := range pruned {
		if !pf.Owned || pf.Status != "waiting" {
			t.Fatalf("expected preserved staging row to be owned+waiting, got %+v", pf)
		}
		claimTask := Task{Site: "douyin", ItemDir: multiDir, Files: pruned}
		if err := mgr.claimTaskFile(&claimTask, multiDir, pf.Path, filepath.Join(multiDir, pf.Path)); err != nil {
			t.Fatalf("claimTaskFile(%s) after failed retry returned error: %v", pf.Path, err)
		}
	}

	// Verify cleanTaskPartFiles cleans video.mp4.orig.part.part from a base video.mp4 ownership row too.
	cleanTaskPartFiles(Task{
		ItemDir: multiDir,
		Files: []TaskFileProgress{
			{Owned: true, Role: "video", Path: "video.mp4", Status: "failed"},
		},
	})
	for _, leftover := range []string{"video.mp4" + stageSuffix + ".part", "video.mp4" + origSuffix + ".part"} {
		if _, err := os.Stat(filepath.Join(multiDir, leftover)); !os.IsNotExist(err) {
			t.Fatalf("cleanTaskPartFiles did not remove %s (stat err=%v)", leftover, err)
		}
	}
}

func TestAlreadyWedgedTaskWithStaleCoverBytesAndOrphanedStagePartHealsOnRetry(t *testing.T) {
	t.Parallel()
	mp4Payload := buildProgressiveWithoutElst(t, true, false, 16*1024)
	jpegPayload := syntheticJPEGMini()
	const partialBytes = int64(4096)
	if int64(len(jpegPayload)) >= partialBytes {
		t.Fatalf("expected jpegPayload (%d) < partialBytes (%d) to exercise stale cover byte truncation guard", len(jpegPayload), partialBytes)
	}

	var rangeMu sync.Mutex
	rangesByPath := make(map[string][]string)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rangeMu.Lock()
		rangesByPath[r.URL.Path] = append(rangesByPath[r.URL.Path], strings.TrimSpace(r.Header.Get("Range")))
		rangeMu.Unlock()
		switch r.URL.Path {
		case "/cover.jpg":
			serveRangeBytes(w, r, jpegPayload, "image/jpeg", 0, nil)
		case "/video1.mp4", "/video2.mp4":
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, libStore, _ := setupDownloadEnv(t, http.NotFoundHandler(), 2)
	mgr.chunkSize = partialBytes
	mgr.backoffScale = time.Millisecond

	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)

	seedWedgedRetweet := func(taskID, rtID, rtUID, rtName, videoPath string) string {
		t.Helper()
		itemDir, err := library.XPostDir(libStore.CacheDir(), rtUID, rtID, true)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "cover.jpg"), jpegPayload, 0o600); err != nil {
			t.Fatal(err)
		}
		// Orphaned 4 KiB video.mp4.stage.part.part from an earlier interrupted run.
		if err := os.WriteFile(filepath.Join(itemDir, "video.mp4"+stageSuffix+".part"), mp4Payload[:partialBytes], 0o600); err != nil {
			t.Fatal(err)
		}
		coverSHA, _, err := hashFileSHA256(filepath.Join(itemDir, "cover.jpg"))
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Format(time.RFC3339)
		meta := library.ItemMetadata{
			Version:     1,
			ID:          "dynamic:" + rtID,
			Site:        "x",
			Kind:        "dynamic",
			Status:      "partial",
			Title:       "RT @synth_origin: 合成转发视频",
			Desc:        "RT @synth_origin: 合成转发视频",
			Text:        "RT @synth_origin: 合成转发视频",
			DynamicType: "forward",
			TypeLabel:   "转发帖子",
			URL:         "https://x.com/synth_" + rtUID + "/status/" + rtID,
			PubTs:       1765000200,
			CachedAt:    now,
			Duration:    2,
			Author:      library.ItemAuthor{Site: "x", UID: rtUID, UniqueID: "synth_" + rtUID, Name: rtName},
			Media: []library.MediaFile{
				{Role: "cover", Path: "cover.jpg", FromOrigin: true, Bytes: int64(len(jpegPayload)), SHA256: coverSHA},
			},
			Missing: []library.MissingRecord{
				{Item: "video.mp4", Reason: "视频尚未完成 (storage)"},
			},
			DirectCached: true,
			Via:          &library.ItemVia{Reason: library.ViaForward, Site: "x", UID: rtUID, Name: rtName, DynamicID: rtID},
			Origin: &library.ItemOrigin{
				Site:            "x",
				ID:              "9100000000000000009",
				CanonicalURL:    "https://x.com/synth_origin/status/9100000000000000009",
				Author:          library.ItemAuthor{Site: "x", UID: "9100000000000000099", UniqueID: "synth_origin", Name: "SynthOrigin"},
				PubTs:           1765000100,
				Text:            "合成原帖视频",
				VideoFromOrigin: true,
			},
		}
		if _, err := libStore.SaveItem(itemDir, meta); err != nil {
			t.Fatal(err)
		}

		// Seed the exact broken download_tasks row: video.mp4.stage.part was already stripped,
		// and video.mp4 is marked failed with cover.jpg's stale byte count.
		wedgedFiles, _ := json.Marshal([]TaskFileProgress{
			{Owned: true, Role: "cover", Path: "cover.jpg", Status: "completed", DownloadedBytes: int64(len(jpegPayload)), TotalBytes: int64(len(jpegPayload))},
			{Owned: true, Role: "video", Path: "video.mp4", Status: "failed", DownloadedBytes: int64(len(jpegPayload)), TotalBytes: int64(len(jpegPayload))},
		})
		viaRaw, _ := json.Marshal(meta.Via)
		if _, err := mgr.db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, 'x', 'dynamic', 'auto', ?, 0, 1, ?, '',
				0, ?, ?, '', '', 0,
				'failed', '', 'storage', 'bilibili [storage]: 目标文件已存在且未由本任务登记，已保留原文件', '',
				?, ?, 0.5, ?, ?,
				?, '[]', ?, ?, ?)
		`, taskID, rtID, meta.Title, rtUID, rtName, len(jpegPayload), len(jpegPayload), "x:dynamic:"+rtID, itemDir, string(wedgedFiles), now, now, string(viaRaw)); err != nil {
			t.Fatal(err)
		}

		planner.setWorkPlan(rtID, func(_ int) (WorkDownloadPlan, error) {
			return WorkDownloadPlan{
				Site:             site.X,
				Kind:             "dynamic",
				TargetID:         rtID,
				ItemKey:          "x:dynamic:" + rtID,
				AuthorUID:        rtUID,
				AuthorName:       rtName,
				AuthorUniqueID:   "synth_" + rtUID,
				Title:            meta.Title,
				Desc:             meta.Desc,
				CanonicalURL:     meta.URL,
				PubTs:            meta.PubTs,
				DurationSec:      2,
				Width:            16,
				Height:           16,
				IsForward:        true,
				IsFastRetweet:    true,
				VideoFromOrigin:  true,
				OriginID:         meta.Origin.ID,
				OriginAuthorUID:  meta.Origin.Author.UID,
				OriginAuthorName: meta.Origin.Author.Name,
				OriginText:       meta.Origin.Text,
				MediaID:          "13_9100000000000000009",
				VideoGear:        "1080P",
				QualityName:      "1080P",
				Codec:            "avc",
				CoverURLs:        []string{srv.URL + "/cover.jpg"},
				VideoURLs:        []string{srv.URL + videoPath},
				Transport:        localhostTransport(site.X),
			}, nil
		})
		return itemDir
	}

	dir1 := seedWedgedRetweet("dl-wedged-retry-1", "9100000000000002001", "9200000000000000011", "SynthWedged1", "/video1.mp4")
	dir2 := seedWedgedRetweet("dl-wedged-recache-2", "9100000000000002002", "9200000000000000012", "SynthWedged2", "/video2.mp4")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	// Path A: Direct Retry of the wedged task heals it and resumes from offset 4096 without truncating.
	if _, err := mgr.Retry("dl-wedged-retry-1"); err != nil {
		t.Fatalf("Retry(wedged-1): %v", err)
	}
	done1 := waitForTaskTerminal(t, mgr, "dl-wedged-retry-1", 10*time.Second)
	if done1.Status != "completed" || done1.ErrorKind != "" {
		t.Fatalf("wedged-1 after Retry = status=%q errKind=%q errMsg=%q, want completed", done1.Status, done1.ErrorKind, done1.ErrorMessage)
	}

	// Path B: Fresh re-cache (superseding the wedged failed task) also heals cleanly.
	recacheTask, err := mgr.EnqueueXWork(ctx, XWorkEnqueueRequest{
		TargetID: "9100000000000002002",
		Source:   "manual",
		Via:      &library.ItemVia{Reason: library.ViaForward, Site: "x", UID: "9200000000000000012", Name: "SynthWedged2", DynamicID: "9100000000000002002"},
	})
	if err != nil {
		t.Fatalf("EnqueueXWork(wedged-2): %v", err)
	}
	done2 := waitForTaskTerminal(t, mgr, recacheTask.TaskID, 10*time.Second)
	if done2.Status != "completed" || done2.ErrorKind != "" {
		t.Fatalf("wedged-2 after fresh re-cache = status=%q errKind=%q errMsg=%q, want completed", done2.Status, done2.ErrorKind, done2.ErrorMessage)
	}

	for idx, tc := range []struct {
		key       string
		dir       string
		videoPath string
	}{
		{"x:dynamic:9100000000000002001", dir1, "/video1.mp4"},
		{"x:dynamic:9100000000000002002", dir2, "/video2.mp4"},
	} {
		item, ok, err := libStore.GetItem(tc.key)
		if err != nil || !ok {
			t.Fatalf("case %d GetItem(%s): ok=%v err=%v", idx, tc.key, ok, err)
		}
		if item.Status != "complete" || len(item.Missing) != 0 {
			t.Fatalf("case %d item status=%q missing=%+v, want complete with no missing", idx, item.Status, item.Missing)
		}
		if !mediaIsValid(item, "video.mp4") {
			t.Fatalf("case %d video.mp4 not valid on disk", idx)
		}
		if _, err := os.Stat(filepath.Join(tc.dir, "video.mp4"+stageSuffix+".part")); !os.IsNotExist(err) {
			t.Fatalf("case %d leftover stage.part.part remained on disk: %v", idx, err)
		}
		rangeMu.Lock()
		reqs := append([]string(nil), rangesByPath[tc.videoPath]...)
		rangeMu.Unlock()
		if len(reqs) == 0 || !strings.HasPrefix(reqs[0], "bytes=4096-") {
			t.Fatalf("case %d expected first Range request to resume at bytes=4096- (stale cover bytes must not truncate), got %v", idx, reqs)
		}
	}
}

func TestClaimTaskFileINV09UnownedFileProtectionAndActualSiteError(t *testing.T) {
	t.Parallel()
	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)

	// 1. Unowned user file must be refused with the task's actual site ID (never hardcoded "bilibili").
	for _, tc := range []struct {
		siteID     string
		wantPrefix string
	}{
		{"x", "x [storage]:"},
		{"weibo", "weibo [storage]:"},
		{"douyin", "douyin [storage]:"},
		{"bilibili", "bilibili [storage]:"},
	} {
		dir := t.TempDir()
		userFile := filepath.Join(dir, "video.mp4")
		const sentinel = "USER_OWNED_DATA_DO_NOT_TOUCH"
		if err := os.WriteFile(userFile, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}
		task := Task{Site: tc.siteID, ItemDir: dir}
		err := mgr.claimTaskFile(&task, dir, "video.mp4", userFile)
		if err == nil {
			t.Fatalf("site %s: expected storage error for unowned user file", tc.siteID)
		}
		if !site.IsKind(err, site.ErrKindStorage) || !isStorageError(err) {
			t.Fatalf("site %s: err=%v, want storage error", tc.siteID, err)
		}
		if !strings.HasPrefix(err.Error(), tc.wantPrefix) {
			t.Fatalf("site %s: err=%q, want prefix %q", tc.siteID, err.Error(), tc.wantPrefix)
		}
		if got, _ := os.ReadFile(userFile); string(got) != sentinel {
			t.Fatalf("site %s: unowned user file was modified: %q", tc.siteID, string(got))
		}
	}

	// 2. Directory isolation: owning "video.mp4" in dir must NEVER authorize
	// "sub/video.mp4.stage.part" or "video.mp4.stage.part" in another directory,
	// nor an unowned stage file when base "video.mp4" is NOT owned.
	dir := t.TempDir()
	otherDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}

	subStagePart := filepath.Join(dir, "sub", "video.mp4"+stageSuffix+".part")
	if err := os.WriteFile(subStagePart, []byte("foreign-sub"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherStagePart := filepath.Join(otherDir, "video.mp4"+stageSuffix+".part")
	if err := os.WriteFile(otherStagePart, []byte("foreign-other"), 0o600); err != nil {
		t.Fatal(err)
	}

	ownedTask := Task{
		Site:    "x",
		ItemDir: dir,
		Files:   []TaskFileProgress{{Path: "video.mp4", Owned: true}},
	}
	if err := mgr.claimTaskFile(&ownedTask, dir, "sub/video.mp4"+stageSuffix, filepath.Join(dir, "sub", "video.mp4"+stageSuffix)); err == nil || !site.IsKind(err, site.ErrKindStorage) {
		t.Fatalf("owning root video.mp4 must not authorize sub/video.mp4.stage.part, got err=%v", err)
	}
	if err := mgr.claimTaskFile(&ownedTask, otherDir, "video.mp4"+stageSuffix, filepath.Join(otherDir, "video.mp4"+stageSuffix)); err == nil || !site.IsKind(err, site.ErrKindStorage) {
		t.Fatalf("owning dir/video.mp4 must not authorize otherDir/video.mp4.stage.part, got err=%v", err)
	}

	// 3. Unowned video.mp4.stage.part.part without any owned video.mp4 entry must still be refused.
	unownedDir := t.TempDir()
	unownedStagePart := filepath.Join(unownedDir, "video.mp4"+stageSuffix+".part")
	if err := os.WriteFile(unownedStagePart, []byte("unowned-stage"), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyTask := Task{Site: "x", ItemDir: unownedDir}
	if err := mgr.claimTaskFile(&emptyTask, unownedDir, "video.mp4"+stageSuffix, filepath.Join(unownedDir, "video.mp4"+stageSuffix)); err == nil || !site.IsKind(err, site.ErrKindStorage) || !strings.HasPrefix(err.Error(), "x [storage]:") {
		t.Fatalf("unowned stage.part.part must be refused with x [storage], got err=%v", err)
	}
	if got, _ := os.ReadFile(unownedStagePart); string(got) != "unowned-stage" {
		t.Fatalf("unowned stage.part.part was modified: %q", string(got))
	}

	// 4. Owning "video.mp4" in the same directory authorizes "video.mp4.stage.part"
	// even when "video.mp4.stage.part.part" already exists on disk.
	sameStagePart := filepath.Join(dir, "video.mp4"+stageSuffix+".part")
	if err := os.WriteFile(sameStagePart, []byte("resumable-stage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := mgr.claimTaskFile(&ownedTask, dir, "video.mp4"+stageSuffix, filepath.Join(dir, "video.mp4"+stageSuffix)); err != nil {
		t.Fatalf("owning dir/video.mp4 should authorize dir/video.mp4.stage.part, got err=%v", err)
	}
}

func TestBilibiliDASHPausedStreamResumesFromByteOffsetWithoutWipingPart(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	coverBytes := syntheticJPEGMini()

	chunkSize := int64(len(vBytes) / 3)
	if chunkSize < 256 {
		t.Fatalf("synthetic video M4S too small (%d bytes) for multi-chunk DASH test", len(vBytes))
	}

	var failAfterFirstChunk atomic.Bool
	failAfterFirstChunk.Store(true)
	var recordResumed atomic.Bool
	var rangeMu sync.Mutex
	var resumedVideoRanges []string

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1dashPause1",
				"aid":      179001,
				"title":    "Synthetic DASH Resume",
				"desc":     "Paused DASH stream resume test",
				"pic":      srvURL + "/media/cover.jpg",
				"pubdate":  1765000300,
				"duration": 2,
				"owner":    map[string]any{"mid": 889, "name": "Creator889", "face": srvURL + "/media/cover.jpg"},
				"pages": []map[string]any{
					{"cid": 5901, "page": 1, "part": "P1", "duration": 2, "dimension": map[string]any{"width": 16, "height": 16}},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        80,
				"accept_format":  "dash",
				"accept_quality": []int{80},
				"dash": map[string]any{
					"duration": 2,
					"video": []map[string]any{
						{
							"id":        80,
							"baseUrl":   srvURL + "/media/video.m4s",
							"codecid":   7,
							"codecs":    "avc1.42c00a",
							"width":     16,
							"height":    16,
							"frameRate": "30.0",
							"bandwidth": 500000,
						},
					},
					"audio": []map[string]any{
						{
							"id":        30280,
							"baseUrl":   srvURL + "/media/audio.m4s",
							"codecs":    "mp4a.40.2",
							"bandwidth": 192000,
						},
					},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1dashPause1",
				"cid":      5901,
				"subtitle": map[string]any{"subtitles": []any{}},
			},
		})
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bilibili.EncodeDmSegMobileReply([]bilibili.DanmakuElem{
			{ID: 1, IDStr: "1", Progress: 500, Mode: 1, Fontsize: 25, Color: 0xFFFFFF, Content: "Synthetic Danmaku"},
		}))
	})
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, coverBytes, "image/jpeg", 0, nil)
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		rng := strings.TrimSpace(r.Header.Get("Range"))
		if recordResumed.Load() {
			rangeMu.Lock()
			resumedVideoRanges = append(resumedVideoRanges, rng)
			rangeMu.Unlock()
		}
		if failAfterFirstChunk.Load() && strings.HasPrefix(rng, "bytes=") {
			spec := strings.TrimPrefix(rng, "bytes=")
			if dash := strings.IndexByte(spec, '-'); dash > 0 {
				if start, parseErr := strconv.ParseInt(spec[:dash], 10, 64); parseErr == nil && start >= chunkSize {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
			}
		}
		serveRangeBytes(w, r, vBytes, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL
	mgr.chunkSize = chunkSize
	mgr.backoffScale = time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	tasks, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: "BV1dashPause1", Source: "manual"})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("EnqueueVideo: tasks=%+v err=%v", tasks, err)
	}
	tk := tasks[0]

	paused := waitForTaskStatus(t, mgr, tk.TaskID, "paused", 10*time.Second)
	if paused.PauseReason != "network" {
		t.Fatalf("paused DASH task pauseReason=%q, want network", paused.PauseReason)
	}
	const vRel = ".trace-P01.video-80-7.m4s"
	vPart := filepath.Join(paused.ItemDir, vRel+".part")
	st, statErr := os.Stat(vPart)
	if statErr != nil || st.Size() != chunkSize {
		t.Fatalf("expected %d-byte %s on disk after pause, got err=%v size=%v", chunkSize, vPart, statErr, st)
	}
	var sawVideoStream bool
	for _, f := range paused.Files {
		if f.Path == vRel {
			sawVideoStream = true
			if !f.Owned {
				t.Fatalf("paused DASH stream row missing Owned: %+v", f)
			}
			if f.Status == "failed" {
				t.Fatalf("paused DASH stream must not be clobbered to failed: %+v", f)
			}
			if f.SpeedBps != 0 {
				t.Fatalf("paused DASH stream left non-zero speed: %+v", f)
			}
		}
	}
	if !sawVideoStream {
		t.Fatalf("paused DASH task missing %s in Files: %+v", vRel, paused.Files)
	}

	// Lift fault and resume via RetryActionable: must resume from bytes=<chunkSize>- without wiping .part.
	failAfterFirstChunk.Store(false)
	recordResumed.Store(true)
	res, err := mgr.RetryActionable(map[string]bool{"bilibili": true})
	if err != nil || res.Retried != 1 {
		t.Fatalf("RetryActionable(bilibili) = %+v err=%v", res, err)
	}
	done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
	if done.Status != "completed" || done.ErrorKind != "" {
		t.Fatalf("resumed DASH task status=%q errKind=%q errMsg=%q, want completed", done.Status, done.ErrorKind, done.ErrorMessage)
	}
	rangeMu.Lock()
	gotRanges := append([]string(nil), resumedVideoRanges...)
	rangeMu.Unlock()
	wantPrefix := "bytes=" + strconv.FormatInt(chunkSize, 10) + "-"
	if len(gotRanges) == 0 || !strings.HasPrefix(gotRanges[0], wantPrefix) {
		t.Fatalf("expected resumed DASH request starting at %q (preserving .part checkpoint), got %v", wantPrefix, gotRanges)
	}
	item, ok, err := libStore.GetItem("bilibili:video:BV1dashPause1")
	if err != nil || !ok || item.Status != "complete" || !mediaIsValid(item, "P01.mp4") {
		t.Fatalf("completed DASH item invalid: ok=%v err=%v status=%q", ok, err, item.Status)
	}

	// Also verify a pre-existing paused Bilibili task from an earlier build whose .trace-*.m4s row
	// was already persisted as Status="failed" still keeps its .part checkpoint on Resume.
	legacyDir := filepath.Join(libStore.CacheDir(), "bilibili", "889", "videos", "BV1legacyPaused")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatal(err)
	}
	legacyPart := filepath.Join(legacyDir, vRel+".part")
	if err := os.WriteFile(legacyPart, vBytes[:chunkSize], 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	legacyFiles, _ := json.Marshal([]TaskFileProgress{
		{Owned: true, Role: "video_stream", Path: vRel, Status: "failed", DownloadedBytes: chunkSize, TotalBytes: int64(len(vBytes))},
	})
	if _, err := mgr.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-legacy-bili-paused', 'bilibili', 'video', 'manual', 'BV1legacyPaused', 5902, 1, 'LegacyPaused', '',
			889, '889', 'Creator889', '', '', 0,
			'paused', 'network', 'network', '已暂停（网络）', '',
			?, ?, 0.33, 'bilibili:video:BV1legacyPaused', ?,
			?, '[]', ?, ?, '')
	`, chunkSize, len(vBytes), legacyDir, string(legacyFiles), now, now); err != nil {
		t.Fatal(err)
	}
	prunedLegacy, changedLegacy := pruneTaskFilesForRetry(Task{
		Status:  "paused",
		ItemDir: legacyDir,
		Files: []TaskFileProgress{
			{Owned: true, Role: "video_stream", Path: vRel, Status: "failed", DownloadedBytes: chunkSize, TotalBytes: int64(len(vBytes))},
		},
	})
	if !changedLegacy || len(prunedLegacy) != 1 || !prunedLegacy[0].Owned || prunedLegacy[0].Status != "waiting" {
		t.Fatalf("pruneTaskFilesForRetry must preserve pre-existing paused failed temp stream: changed=%v files=%+v", changedLegacy, prunedLegacy)
	}
	if _, err := os.Stat(legacyPart); err != nil {
		t.Fatalf("legacy paused .part file must remain intact on disk: %v", err)
	}

	// Verify activeRun guard: resumeInternal must not delete temp files while m.activeRun[taskID] is still live.
	activeDir := filepath.Join(libStore.CacheDir(), "bilibili", "889", "videos", "BV1activeGuard")
	if err := os.MkdirAll(activeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	activePart := filepath.Join(activeDir, ".trace-P01.audio-30280.m4s.part")
	if err := os.WriteFile(activePart, []byte("in-flight-worker-temp"), 0o600); err != nil {
		t.Fatal(err)
	}
	activeFiles, _ := json.Marshal([]TaskFileProgress{
		{Owned: true, Role: "audio_stream", Path: ".trace-P01.audio-30280.m4s", Status: "failed", DownloadedBytes: 21, TotalBytes: 100},
	})
	if _, err := mgr.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-active-guard', 'bilibili', 'video', 'manual', 'BV1activeGuard', 5903, 1, 'ActiveGuard', '',
			889, '889', 'Creator889', '', '', 0,
			'failed', '', 'network', 'failed', '',
			0, 0, 0, 'bilibili:video:BV1activeGuard', ?,
			?, '[]', ?, ?, '')
	`, activeDir, string(activeFiles), now, now); err != nil {
		t.Fatal(err)
	}
	// Stop manager before exercising non-dispatching Resume checks on dl-legacy-bili-paused and dl-active-guard.
	mgr.Stop()
	resumedLegacy, err := mgr.Resume("dl-legacy-bili-paused")
	if err != nil {
		t.Fatalf("Resume(dl-legacy-bili-paused): %v", err)
	}
	if len(resumedLegacy.Files) != 1 || resumedLegacy.Files[0].Path != vRel || !resumedLegacy.Files[0].Owned || resumedLegacy.Files[0].Status != "waiting" {
		t.Fatalf("Resume(dl-legacy-bili-paused) files=%+v, want preserved owned waiting %s", resumedLegacy.Files, vRel)
	}
	if _, err := os.Stat(legacyPart); err != nil {
		t.Fatalf("Resume(dl-legacy-bili-paused) wiped legacy paused .part file: %v", err)
	}
	mgr.mu.Lock()
	mgr.activeRun["dl-active-guard"] = func() {}
	mgr.mu.Unlock()
	if _, err := mgr.Resume("dl-active-guard"); err != nil {
		t.Fatalf("Resume(active-guard): %v", err)
	}
	mgr.mu.Lock()
	delete(mgr.activeRun, "dl-active-guard")
	mgr.mu.Unlock()
	if _, err := os.Stat(activePart); err != nil {
		t.Fatalf("resumeInternal must not delete temp file while task is still in activeRun: %v", err)
	}
}
