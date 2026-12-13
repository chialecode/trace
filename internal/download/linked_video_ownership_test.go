package download

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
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

func TestBilibiliDynamicLinkedVideoSkipsPausedSiblingVideoTaskAndPreservesPartAndMissing(t *testing.T) {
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
	chunkSize := int64(len(vBytes) / 3)
	if chunkSize <= 0 {
		t.Fatalf("synthetic video m4s too small (%d bytes)", len(vBytes))
	}

	var (
		failSecondChunk atomic.Bool
		playURLHits     atomic.Int32
		recordResumed   atomic.Bool
		rangeMu         sync.Mutex
		resumedRanges   []string
		srvURL          string
	)
	failSecondChunk.Store(true)

	mux := http.NewServeMux()
	mux.HandleFunc("/x/polymer/web-dynamic/v1/detail", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"item": map[string]any{
					"id_str": "910000001",
					"type":   "DYNAMIC_TYPE_AV",
					"modules": map[string]any{
						"module_author": map[string]any{"mid": 900101, "name": "SynthCreator", "pub_ts": 1765000100},
						"module_dynamic": map[string]any{
							"desc": map[string]any{"text": "Dynamic linking paused video"},
							"major": map[string]any{
								"opus": map[string]any{
									"title": "Linked Dynamic",
									"pics":  []map[string]any{{"url": srvURL + "/img/01.jpg", "width": 16, "height": 16}},
								},
								"archive": map[string]any{
									"bvid":  "BV1sib000001",
									"title": "Linked Sibling Video",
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
				"bvid":     "BV1sib000001",
				"aid":      910001,
				"title":    "Linked Sibling Video",
				"pic":      srvURL + "/cover.jpg",
				"duration": 1,
				"owner":    map[string]any{"mid": 900101, "name": "SynthCreator"},
				"pages":    []map[string]any{{"cid": 910101, "page": 1, "part": "P1", "duration": 1}},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		playURLHits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        80,
				"accept_quality": []int{80},
				"dash": map[string]any{
					"duration": 1,
					"video":    []map[string]any{{"id": 80, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1"}},
					"audio":    []map[string]any{{"id": 30280, "baseUrl": srvURL + "/media/audio.m4s", "codecs": "mp4a.40.2"}},
				},
			},
		})
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		rng := strings.TrimSpace(r.Header.Get("Range"))
		if recordResumed.Load() {
			rangeMu.Lock()
			resumedRanges = append(resumedRanges, rng)
			rangeMu.Unlock()
		}
		if failSecondChunk.Load() && strings.HasPrefix(rng, "bytes=") {
			spec := strings.TrimPrefix(rng, "bytes=")
			if dash := strings.IndexByte(spec, '-'); dash > 0 {
				if start, pErr := strconv.ParseInt(spec[:dash], 10, 64); pErr == nil && start >= chunkSize {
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
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": "BV1sib000001", "cid": 910101}})
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 2)
	srvURL = srv.URL
	mgr.chunkSize = chunkSize
	mgr.backoffScale = time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	// 1. Standalone video task downloads chunk 1 into .part and pauses due to network failure.
	vidTasks, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: "BV1sib000001"})
	if err != nil || len(vidTasks) != 1 {
		t.Fatalf("EnqueueVideo = %+v, err=%v", vidTasks, err)
	}
	pausedVid := waitForTaskStatus(t, mgr, vidTasks[0].TaskID, "paused", 10*time.Second)
	if pausedVid.PauseReason != "network" || pausedVid.ErrorKind != site.ErrKindNetwork {
		t.Fatalf("paused video task = pauseReason=%q errKind=%q, want network", pausedVid.PauseReason, pausedVid.ErrorKind)
	}
	partPath := filepath.Join(pausedVid.ItemDir, ".trace-P01.video-80-7.m4s.part")
	partBefore, err := os.ReadFile(partPath)
	if err != nil || int64(len(partBefore)) != chunkSize {
		t.Fatalf("expected %d-byte .part before dynamic run, got len=%d err=%v", chunkSize, len(partBefore), err)
	}
	vidMetaBefore, ok, err := libStore.GetItem("bilibili:video:BV1sib000001")
	if err != nil || !ok || len(vidMetaBefore.Missing) == 0 || !strings.Contains(vidMetaBefore.Missing[0].Reason, "(network)") {
		t.Fatalf("unexpected video manifest before dynamic run: ok=%v err=%v missing=%+v", ok, err, vidMetaBefore.Missing)
	}

	hitsBeforeDyn := playURLHits.Load()

	// 2. Dynamic task linking BV1sib000001 runs while standalone video task is paused.
	dynTask, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{
		DynamicID:         "910000001",
		CacheLinkedVideos: true,
	})
	if err != nil {
		t.Fatalf("EnqueueDynamic: %v", err)
	}
	doneDyn := waitForTaskStatus(t, mgr, dynTask.TaskID, "completed", 10*time.Second)
	if doneDyn.ErrorKind != "" || doneDyn.ErrorMessage != "" {
		t.Fatalf("dynamic task recorded error while sibling paused: kind=%q msg=%q", doneDyn.ErrorKind, doneDyn.ErrorMessage)
	}
	if playURLHits.Load() != hitsBeforeDyn {
		t.Fatalf("dynamic task redundantly called PlayURL (%d -> %d) despite paused sibling video task", hitsBeforeDyn, playURLHits.Load())
	}

	// Dynamic manifest saved cleanly with video reference.
	dynMeta, ok, err := libStore.GetItem("bilibili:dynamic:910000001")
	if err != nil || !ok || dynMeta.Status != "complete" || len(dynMeta.Videos) != 1 || dynMeta.Videos[0] != "video:BV1sib000001" {
		t.Fatalf("unexpected dynamic manifest: ok=%v err=%v meta=%+v", ok, err, dynMeta)
	}

	// Sibling video's .part checkpoint and item.json missing reason must remain untouched.
	partAfter, err := os.ReadFile(partPath)
	if err != nil || !bytes.Equal(partBefore, partAfter) {
		t.Fatalf("sibling video .part was altered: err=%v lenBefore=%d lenAfter=%d", err, len(partBefore), len(partAfter))
	}
	vidMetaAfter, ok, err := libStore.GetItem("bilibili:video:BV1sib000001")
	if err != nil || !ok || len(vidMetaAfter.Missing) == 0 || !strings.Contains(vidMetaAfter.Missing[0].Reason, "(network)") {
		t.Fatalf("video manifest missing was overwritten: ok=%v err=%v missing=%+v", ok, err, vidMetaAfter.Missing)
	}
	for _, m := range vidMetaAfter.Missing {
		if strings.Contains(m.Reason, "(storage)") {
			t.Fatalf("video manifest missing was corrupted with (storage): %+v", vidMetaAfter.Missing)
		}
	}

	// While sibling video is still paused/partial, library dot state for both video and dynamic is yellow.
	statesBefore := libStore.States([]string{"bilibili:video:BV1sib000001", "bilibili:dynamic:910000001"})
	if statesBefore["bilibili:video:BV1sib000001"].Dot != "yellow" || statesBefore["bilibili:dynamic:910000001"].Dot != "yellow" {
		t.Fatalf("expected yellow dots while video is paused, got %+v", statesBefore)
	}

	// 3. Lift network fault and resume sibling video task -> resumes from .part offset and turns both green.
	failSecondChunk.Store(false)
	recordResumed.Store(true)
	if _, err := mgr.Resume(pausedVid.TaskID); err != nil {
		t.Fatalf("Resume(video): %v", err)
	}
	doneVid := waitForTaskStatus(t, mgr, pausedVid.TaskID, "completed", 10*time.Second)
	if doneVid.ErrorKind != "" {
		t.Fatalf("resumed video task failed: %+v", doneVid)
	}
	rangeMu.Lock()
	gotRanges := append([]string(nil), resumedRanges...)
	rangeMu.Unlock()
	wantPrefix := "bytes=" + strconv.FormatInt(chunkSize, 10) + "-"
	sawResumeOffset := false
	for _, rng := range gotRanges {
		if strings.HasPrefix(rng, wantPrefix) {
			sawResumeOffset = true
			break
		}
	}
	if !sawResumeOffset {
		t.Fatalf("resumed video did not continue from preserved .part offset %q, got ranges=%v", wantPrefix, gotRanges)
	}
	statesAfter := libStore.States([]string{"bilibili:video:BV1sib000001", "bilibili:dynamic:910000001"})
	if statesAfter["bilibili:video:BV1sib000001"].Dot != "green" || statesAfter["bilibili:dynamic:910000001"].Dot != "green" {
		t.Fatalf("expected green dots after sibling video completion, got %+v", statesAfter)
	}
}

func TestBilibiliStagedDynamicLinkedVideoSkipsPausedSiblingVideoTask(t *testing.T) {
	t.Parallel()
	imgBytes := syntheticJPEGMini()
	var (
		playURLHits atomic.Int32
		srvURL      string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/x/polymer/web-dynamic/v1/detail", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"item": map[string]any{
					"id_str": "910000002",
					"type":   "DYNAMIC_TYPE_DRAW",
					"modules": map[string]any{
						"module_author": map[string]any{"mid": 900102, "name": "SynthStaged", "pub_ts": 1765000200},
						"module_dynamic": map[string]any{
							"desc": map[string]any{"text": "Staged dynamic with linked video"},
							"major": map[string]any{
								"opus": map[string]any{
									"title": "Staged Dynamic",
									"pics":  []map[string]any{{"url": srvURL + "/img/01.jpg", "width": 16, "height": 16}},
								},
								"archive": map[string]any{
									"bvid":  "BV1sib000002",
									"title": "Staged Sibling Video",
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
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1sib000002",
				"aid":      910002,
				"title":    "Staged Sibling Video",
				"duration": 1,
				"owner":    map[string]any{"mid": 900102, "name": "SynthStaged"},
				"pages":    []map[string]any{{"cid": 910102, "page": 1, "part": "P1", "duration": 1}},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		playURLHits.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 2)
	srvURL = srv.URL

	// Pre-populate protected local dynamic (triggers executeBilibiliDynamicStaged).
	dynDir := filepath.Join(libStore.CacheDir(), "bilibili", "900102", "dynamics", "910000002")
	if err := os.MkdirAll(filepath.Join(dynDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dynDir, "images", "01.jpg"), imgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(dynDir, library.ItemMetadata{
		Version:     1,
		ID:          "dynamic:910000002",
		Site:        "bilibili",
		Kind:        "dynamic",
		Status:      "complete",
		Title:       "Staged Dynamic",
		Text:        "Staged dynamic with linked video",
		DynamicType: "DYNAMIC_TYPE_DRAW",
		PubTs:       1765000200,
		Author:      library.ItemAuthor{Mid: 900102, Name: "SynthStaged"},
		Media:       []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes)), Source: srvURL + "/img/01.jpg"}},
		Videos:      []string{"video:BV1sib000002"},
	}); err != nil {
		t.Fatal(err)
	}

	// Pre-populate paused sibling video task + partial manifest + .part file.
	vidDir := filepath.Join(libStore.CacheDir(), "bilibili", "900102", "videos", "BV1sib000002")
	if err := os.MkdirAll(vidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	partPath := filepath.Join(vidDir, ".trace-P01.video-80-7.m4s.part")
	if err := os.WriteFile(partPath, []byte("resumable-sibling-part"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(vidDir, library.ItemMetadata{
		Version:       1,
		ID:            "video:BV1sib000002",
		Site:          "bilibili",
		Kind:          "video",
		Status:        "partial",
		Title:         "Staged Sibling Video",
		Author:        library.ItemAuthor{Mid: 900102, Name: "SynthStaged"},
		ExpectedPages: []int{1},
		Missing:       []library.MissingRecord{{Item: "P01.media", Reason: "分 P 尚未完成 (network)"}},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	filesJSON, _ := json.Marshal([]TaskFileProgress{
		{Owned: true, Role: "video_stream", Path: ".trace-P01.video-80-7.m4s", Status: "downloading", DownloadedBytes: 22, TotalBytes: 2048},
	})
	if _, err := mgr.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-sib-staged-1', 'bilibili', 'video', 'manual', 'BV1sib000002', 910102, 1, 'Staged Sibling Video', 'P1',
			900102, '900102', 'SynthStaged', '', '', 0,
			'paused', 'network', 'network', '已暂停（网络）', '',
			22, 2048, 0.01, 'bilibili:video:BV1sib000002', ?,
			?, '[]', ?, ?, '')
	`, vidDir, string(filesJSON), now, now); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	dynTask, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{
		DynamicID:         "910000002",
		CacheLinkedVideos: true,
	})
	if err != nil {
		t.Fatalf("EnqueueDynamic: %v", err)
	}
	doneDyn := waitForTaskStatus(t, mgr, dynTask.TaskID, "completed", 10*time.Second)
	if doneDyn.ErrorKind != "" {
		t.Fatalf("staged dynamic failed: %+v", doneDyn)
	}
	if playURLHits.Load() != 0 {
		t.Fatalf("staged dynamic called PlayURL %d times despite paused sibling video task", playURLHits.Load())
	}
	if raw, err := os.ReadFile(partPath); err != nil || string(raw) != "resumable-sibling-part" {
		t.Fatalf("sibling .part altered: raw=%q err=%v", raw, err)
	}
	vidMeta, ok, err := libStore.GetItem("bilibili:video:BV1sib000002")
	if err != nil || !ok || len(vidMeta.Missing) != 1 || vidMeta.Missing[0].Reason != "分 P 尚未完成 (network)" {
		t.Fatalf("sibling video missing overwritten: ok=%v err=%v missing=%+v", ok, err, vidMeta.Missing)
	}
}

func TestBilibiliDynamicLinkedVideoMultiPageSkipsPausedPageCachesOtherPage(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	aBytes, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	var (
		p1PlayHits atomic.Int32
		p2PlayHits atomic.Int32
		srvURL     string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/x/polymer/web-dynamic/v1/detail", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"item": map[string]any{
					"id_str": "910000003",
					"type":   "DYNAMIC_TYPE_AV",
					"modules": map[string]any{
						"module_author": map[string]any{"mid": 900103, "name": "SynthMulti", "pub_ts": 1765000300},
						"module_dynamic": map[string]any{
							"desc": map[string]any{"text": "Multi-page linked video dynamic"},
							"major": map[string]any{
								"archive": map[string]any{"bvid": "BV1sib000003", "title": "Multi Page Video"},
							},
						},
					},
				},
			},
		})
	})
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1sib000003",
				"aid":      910003,
				"title":    "Multi Page Video",
				"duration": 2,
				"owner":    map[string]any{"mid": 900103, "name": "SynthMulti"},
				"pages": []map[string]any{
					{"cid": 910201, "page": 1, "part": "P1", "duration": 1},
					{"cid": 910202, "page": 2, "part": "P2", "duration": 1},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("cid") == "910201" {
			p1PlayHits.Add(1)
		} else {
			p2PlayHits.Add(1)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        80,
				"accept_quality": []int{80},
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
		serveRangeBytes(w, r, aBytes, "audio/mp4", 0, nil)
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": "BV1sib000003", "cid": 910202}})
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 2)
	srvURL = srv.URL

	vidDir := filepath.Join(libStore.CacheDir(), "bilibili", "900103", "videos", "BV1sib000003")
	if err := os.MkdirAll(vidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	p1Part := filepath.Join(vidDir, ".trace-P01.video-80-7.m4s.part")
	if err := os.WriteFile(p1Part, []byte("p1-network-paused"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(vidDir, library.ItemMetadata{
		Version:       1,
		ID:            "video:BV1sib000003",
		Site:          "bilibili",
		Kind:          "video",
		Status:        "partial",
		Title:         "Multi Page Video",
		Author:        library.ItemAuthor{Mid: 900103, Name: "SynthMulti"},
		ExpectedPages: []int{1, 2},
		Missing:       []library.MissingRecord{{Item: "P01.media", Reason: "分 P 尚未完成 (network)"}},
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	p1FilesJSON, _ := json.Marshal([]TaskFileProgress{
		{Owned: true, Role: "video_stream", Path: ".trace-P01.video-80-7.m4s", Status: "downloading", DownloadedBytes: 17, TotalBytes: 1024},
	})
	if _, err := mgr.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-sib-mp-p1', 'bilibili', 'video', 'manual', 'BV1sib000003', 910201, 1, 'Multi Page Video', 'P1',
			900103, '900103', 'SynthMulti', '', '', 0,
			'paused', 'network', 'network', '已暂停（网络）', '',
			17, 1024, 0.01, 'bilibili:video:BV1sib000003', ?,
			?, '[]', ?, ?, '')
	`, vidDir, string(p1FilesJSON), now, now); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := mgr.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	dynTask, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{
		DynamicID:         "910000003",
		CacheLinkedVideos: true,
	})
	if err != nil {
		t.Fatalf("EnqueueDynamic: %v", err)
	}
	// Note: video P2 succeeds while video manifest still has P01.media missing (so vidTask.Status is "partial"),
	// wait for terminal task and assert no ErrKindStorage, P1 skipped, P2 cached.
	finished := waitForTaskTerminal(t, mgr, dynTask.TaskID, 10*time.Second)
	if finished.ErrorKind == site.ErrKindStorage {
		t.Fatalf("multi-page dynamic hit false storage error: %+v", finished)
	}
	if p1PlayHits.Load() != 0 {
		t.Fatalf("expected P1 to be skipped (0 PlayURL hits), got %d", p1PlayHits.Load())
	}
	if p2PlayHits.Load() != 1 {
		t.Fatalf("expected P2 to be downloaded (1 PlayURL hit), got %d", p2PlayHits.Load())
	}
	if _, err := os.Stat(filepath.Join(vidDir, "P02.mp4")); err != nil {
		t.Fatalf("expected P02.mp4 to be cached, stat err=%v", err)
	}
	if raw, err := os.ReadFile(p1Part); err != nil || string(raw) != "p1-network-paused" {
		t.Fatalf("P1 sibling .part was altered: raw=%q err=%v", raw, err)
	}
	vidMeta, ok, err := libStore.GetItem("bilibili:video:BV1sib000003")
	if err != nil || !ok || len(vidMeta.Missing) != 1 || vidMeta.Missing[0].Reason != "分 P 尚未完成 (network)" {
		t.Fatalf("P1 missing reason was altered: ok=%v err=%v missing=%+v", ok, err, vidMeta.Missing)
	}
}

func TestClaimTaskFileSiblingOwnershipVsUntrackedUserFileAndVideoDefer(t *testing.T) {
	t.Parallel()
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1sib000004",
				"aid":      910004,
				"title":    "Direct Sibling Collision Video",
				"duration": 1,
				"owner":    map[string]any{"mid": 900104, "name": "SynthOwner"},
				"pages":    []map[string]any{{"cid": 910301, "page": 1, "part": "P1", "duration": 1}},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        80,
				"accept_quality": []int{80},
				"dash": map[string]any{
					"duration": 1,
					// Include two codecs so we also prove codec fallback NEVER deletes the sibling .part!
					"video": []map[string]any{
						{"id": 80, "baseUrl": srvURL + "/media/video-avc.m4s", "codecid": 7, "codecs": "avc1"},
						{"id": 80, "baseUrl": srvURL + "/media/video-hevc.m4s", "codecid": 12, "codecs": "hev1"},
					},
					"audio": []map[string]any{{"id": 30280, "baseUrl": srvURL + "/media/audio.m4s", "codecs": "mp4a.40.2"}},
				},
			},
		})
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL

	vidDir := filepath.Join(libStore.CacheDir(), "bilibili", "900104", "videos", "BV1sib000004")
	if err := os.MkdirAll(filepath.Join(vidDir, "personal"), 0o700); err != nil {
		t.Fatal(err)
	}
	partRel := ".trace-P01.video-80-7.m4s"
	partFull := filepath.Join(vidDir, partRel+".part")
	// Use 0-byte .part to also verify codec fallback guard even when hasNonEmptyPartFile is false.
	if err := os.WriteFile(partFull, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	userFile := filepath.Join(vidDir, "P02.mp4")
	if err := os.WriteFile(userFile, []byte("foreign-user-video"), 0o600); err != nil {
		t.Fatal(err)
	}
	nestedUserFile := filepath.Join(vidDir, "personal", "P01.mp4")
	if err := os.WriteFile(nestedUserFile, []byte("nested-user-video"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := libStore.SaveItem(vidDir, library.ItemMetadata{
		Version:       1,
		ID:            "video:BV1sib000004",
		Site:          "bilibili",
		Kind:          "video",
		Status:        "partial",
		Title:         "Direct Sibling Collision Video",
		Author:        library.ItemAuthor{Mid: 900104, Name: "SynthOwner"},
		ExpectedPages: []int{1},
		Missing:       []library.MissingRecord{{Item: "P01.media", Reason: "分 P 尚未完成 (network)"}},
	}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	dynDir := filepath.Join(libStore.CacheDir(), "bilibili", "900104", "dynamics", "910000004")
	dynFilesJSON, _ := json.Marshal([]TaskFileProgress{
		{Owned: true, Role: "video_stream", Path: "videos/BV1sib000004/" + partRel, ItemDir: vidDir, Status: "downloading", DownloadedBytes: 0, TotalBytes: 4096},
	})
	if _, err := mgr.db.Exec(`
		INSERT INTO download_tasks (
			task_id, site, kind, source, target_id, cid, page, title, part_title,
			mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
			status, pause_reason, error_kind, error_message, quality_hint,
			bytes_downloaded, total_bytes, progress, item_key, item_dir,
			files_json, attempts_json, created_at, updated_at, via_json
		) VALUES ('dl-sib-dyn-owner', 'bilibili', 'dynamic', 'manual', '910000004', 0, 1, 'Sibling Dynamic Owner', '',
			900104, '900104', 'SynthOwner', '', '', 1,
			'paused', 'network', 'network', '已暂停（网络）', '',
			0, 4096, 0, 'bilibili:dynamic:910000004', ?,
			?, '[]', ?, ?, '')
	`, dynDir, string(dynFilesJSON), now, now); err != nil {
		t.Fatal(err)
	}

	// (a) claimTaskFile from another task against the sibling dynamic's owned .part returns siblingTaskFileOwnedError, NOT ErrKindStorage.
	caller := Task{TaskID: "dl-other-caller", Site: "bilibili", Kind: "video", TargetID: "BV1sib000004", ItemKey: "bilibili:video:BV1sib000004", ItemDir: vidDir}
	err := mgr.claimTaskFile(&caller, vidDir, partRel, filepath.Join(vidDir, partRel))
	if !isSiblingTaskFileOwnedError(err) {
		t.Fatalf("claimTaskFile against sibling dynamic .part = %v, want siblingTaskFileOwnedError", err)
	}
	if isStorageError(err) {
		t.Fatalf("sibling ownership error must not classify as ErrKindStorage: %v", err)
	}

	// (b) Direct cacheVideoPartWithDetail (LinkedVideo=false, bypassing dynamic.go pre-check) hits claimTaskFile's
	// sibling ownership error, preserves sibling .part (no codec fallback deletion), and does NOT overwrite missing with (storage).
	standalone := Task{TaskID: "dl-standalone-vid", Site: "bilibili", Kind: "video", TargetID: "BV1sib000004", CID: 910301, Page: 1}
	runErr := mgr.cacheVideoPartWithDetail(context.Background(), &standalone, false, true, nil, nil)
	if !isSiblingTaskFileOwnedError(runErr) {
		t.Fatalf("cacheVideoPartWithDetail = %v, want siblingTaskFileOwnedError", runErr)
	}
	if _, statErr := os.Stat(partFull); statErr != nil {
		t.Fatalf("sibling .part was deleted during codec fallback/error handling: %v", statErr)
	}
	vidMeta, ok, gErr := libStore.GetItem("bilibili:video:BV1sib000004")
	if gErr != nil || !ok || len(vidMeta.Missing) != 1 || vidMeta.Missing[0].Reason != "分 P 尚未完成 (network)" {
		t.Fatalf("cacheVideoPartWithDetail defer overwrote sibling missing reason: ok=%v err=%v missing=%+v", ok, gErr, vidMeta.Missing)
	}

	// (c) Untracked foreign user files MUST STILL return ErrKindStorage and remain untouched.
	for _, tc := range []struct {
		name string
		rel  string
		full string
		want string
	}{
		{name: "untracked sibling filename", rel: "P02.mp4", full: userFile, want: "foreign-user-video"},
		{name: "untracked nested user file", rel: "personal/P01.mp4", full: nestedUserFile, want: "nested-user-video"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claimErr := mgr.claimTaskFile(&caller, vidDir, tc.rel, tc.full)
			if !site.IsKind(claimErr, site.ErrKindStorage) {
				t.Fatalf("claimTaskFile(%s) = %v, want ErrKindStorage", tc.rel, claimErr)
			}
			if raw, rErr := os.ReadFile(tc.full); rErr != nil || string(raw) != tc.want {
				t.Fatalf("user file %s modified: raw=%q err=%v", tc.rel, raw, rErr)
			}
		})
	}

	// (d) Sibling statuses queued and running also protect the owned .part, while terminal statuses do not.
	for _, st := range []string{"queued", "running"} {
		if _, err := mgr.db.Exec(`UPDATE download_tasks SET status = ? WHERE task_id = 'dl-sib-dyn-owner'`, st); err != nil {
			t.Fatal(err)
		}
		if err := mgr.claimTaskFile(&caller, vidDir, partRel, filepath.Join(vidDir, partRel)); !isSiblingTaskFileOwnedError(err) {
			t.Fatalf("claimTaskFile against %s sibling .part = %v, want siblingTaskFileOwnedError", st, err)
		}
		if sib, ok, fErr := mgr.findSiblingNonTerminalVideoTask("dl-other-caller", "BV1sib000004", 910301); fErr != nil || !ok || sib.TaskID != "dl-sib-dyn-owner" {
			t.Fatalf("findSiblingNonTerminalVideoTask(%s) = (%+v, %v, %v), want dl-sib-dyn-owner", st, sib, ok, fErr)
		}
		// Must never match itself.
		if _, ok, fErr := mgr.findSiblingNonTerminalVideoTask("dl-sib-dyn-owner", "BV1sib000004", 910301); fErr != nil || ok {
			t.Fatalf("findSiblingNonTerminalVideoTask matched self (%s): ok=%v err=%v", st, ok, fErr)
		}
	}
	for _, termSt := range []string{"completed", "canceled", "failed", "partial"} {
		if _, err := mgr.db.Exec(`UPDATE download_tasks SET status = ? WHERE task_id = 'dl-sib-dyn-owner'`, termSt); err != nil {
			t.Fatal(err)
		}
		if err := mgr.claimTaskFile(&caller, vidDir, partRel, filepath.Join(vidDir, partRel)); !site.IsKind(err, site.ErrKindStorage) {
			t.Fatalf("claimTaskFile against %s task leftover .part = %v, want ErrKindStorage", termSt, err)
		}
		if _, ok, fErr := mgr.findSiblingNonTerminalVideoTask("dl-other-caller", "BV1sib000004", 910301); fErr != nil || ok {
			t.Fatalf("findSiblingNonTerminalVideoTask matched terminal (%s): ok=%v err=%v", termSt, ok, fErr)
		}
	}
}

func TestClaimTaskFilePreservesRunningStatusAgainstPrematureTerminalMutation(t *testing.T) {
	t.Parallel()
	mgr, _, _ := setupDownloadEnv(t, http.NotFoundHandler(), 1)
	itemDir := t.TempDir()

	// 1. Direct task whose in-memory Status was prematurely set to "partial" before claimTaskFile.
	task, err := mgr.enqueueSingleTask(Task{
		Site:     "weibo",
		Kind:     "dynamic",
		TargetID: "910000005",
		ItemKey:  "weibo:dynamic:910000005",
		ItemDir:  itemDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.db.Exec(`UPDATE download_tasks SET status = 'running' WHERE task_id = ?`, task.TaskID); err != nil {
		t.Fatal(err)
	}
	task.Status = "partial"
	task.ErrorMessage = "premature partial reason"

	var notifiedStatuses []string
	var notifyMu sync.Mutex
	mgr.notifyMu.Lock()
	mgr.onTaskUpdate = func(u Task) {
		notifyMu.Lock()
		notifiedStatuses = append(notifiedStatuses, u.Status)
		notifyMu.Unlock()
	}
	mgr.notifyMu.Unlock()

	editRel := "images/edit_v01_01.img.part"
	if err := mgr.claimTaskFile(&task, itemDir, editRel, filepath.Join(itemDir, editRel)); err != nil {
		t.Fatalf("claimTaskFile(direct): %v", err)
	}

	// SQLite row MUST remain "running" while claim is recorded, and in-memory Status stays intact for runTask.
	mid, ok, err := mgr.GetTask(task.TaskID)
	if err != nil || !ok {
		t.Fatalf("GetTask after claim: ok=%v err=%v", ok, err)
	}
	if mid.Status != "running" {
		t.Fatalf("claimTaskFile prematurely flipped SQLite status to %q, want running", mid.Status)
	}
	if task.Status != "partial" {
		t.Fatalf("claimTaskFile mutated caller in-memory Status to %q, want partial", task.Status)
	}
	var claimedFound bool
	for _, f := range mid.Files {
		if f.Path == editRel && f.Owned {
			claimedFound = true
		}
	}
	if !claimedFound {
		t.Fatalf("claimed file %q missing from persisted files_json: %+v", editRel, mid.Files)
	}

	// 2. Sub-task using ProgressOwner whose owner also has in-memory Status="partial".
	sub := Task{
		Site:           "weibo",
		Kind:           "dynamic",
		ItemDir:        itemDir,
		ProgressOwner:  &task,
		ProgressPrefix: "",
	}
	editRel2 := "images/edit_v01_02.img.part"
	if err := mgr.claimTaskFile(&sub, itemDir, editRel2, filepath.Join(itemDir, editRel2)); err != nil {
		t.Fatalf("claimTaskFile(progressOwner): %v", err)
	}
	mid2, ok, err := mgr.GetTask(task.TaskID)
	if err != nil || !ok || mid2.Status != "running" {
		t.Fatalf("claimTaskFile via ProgressOwner prematurely flipped SQLite status: ok=%v err=%v status=%q", ok, err, mid2.Status)
	}

	// Final terminal commit (as in runTask) must succeed and write sanitized terminal status & files.
	task.Files = []TaskFileProgress{{Role: "image", Path: "images/01.jpg", Status: "completed", DownloadedBytes: 512, TotalBytes: 512}}
	sanitizeAndRecomputeTerminalTask(&task)
	mgr.persistTaskProgress(task)

	final, ok, err := mgr.GetTask(task.TaskID)
	if err != nil || !ok {
		t.Fatalf("GetTask final: ok=%v err=%v", ok, err)
	}
	if final.Status != "partial" || final.ErrorMessage != "premature partial reason" || len(final.Files) != 1 || final.Files[0].Path != "images/01.jpg" {
		t.Fatalf("final terminal commit was dropped or incomplete: %+v", final)
	}
	notifyMu.Lock()
	gotNotifs := append([]string(nil), notifiedStatuses...)
	notifyMu.Unlock()
	if len(gotNotifs) < 2 || gotNotifs[0] != "running" || gotNotifs[len(gotNotifs)-1] != "partial" {
		t.Fatalf("unexpected task update notifications: %v", gotNotifs)
	}

	// 3. Stale claimTaskFile on a paused/canceled DB row must NEVER revert DB status back to "running".
	if _, err := mgr.db.Exec(`UPDATE download_tasks SET status = 'paused', pause_reason = 'user' WHERE task_id = ?`, task.TaskID); err != nil {
		t.Fatal(err)
	}
	if err := mgr.claimTaskFile(&task, itemDir, "images/edit_v01_03.img.part", filepath.Join(itemDir, "images/edit_v01_03.img.part")); err != nil {
		t.Fatalf("claimTaskFile(stale paused): %v", err)
	}
	afterPaused, ok, err := mgr.GetTask(task.TaskID)
	if err != nil || !ok || afterPaused.Status != "paused" || afterPaused.PauseReason != "user" {
		t.Fatalf("stale claimTaskFile undid paused status: %+v err=%v", afterPaused, err)
	}
}
