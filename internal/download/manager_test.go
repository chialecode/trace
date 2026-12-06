package download

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestEnqueueMultiPartVideoDedupesVideoDetailAndConsumesCachedPlayPlan(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var viewCalls atomic.Int32
	var playCalls atomic.Int32
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		viewCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1multi00001",
				"aid":      70001,
				"title":    "Multi-Part Dedup Video",
				"desc":     "desc",
				"pubdate":  1700000000,
				"duration": 6,
				"owner":    map[string]any{"mid": 5001, "name": "UP5001"},
				"pages": []map[string]any{
					{"cid": 701, "page": 1, "part": "P1", "duration": 2},
					{"cid": 702, "page": 2, "part": "P2", "duration": 2},
					{"cid": 703, "page": 3, "part": "P3", "duration": 2},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		playCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"accept_quality": []int{80},
				"dash": map[string]any{
					"video": []map[string]any{{
						"id": 80, "codecid": 7, "bandwidth": 500000, "width": 1920, "height": 1080,
						"baseUrl": srvURL + "/media/v.m4s",
					}},
					"audio": []map[string]any{{
						"id": 30280, "bandwidth": 128000,
						"baseUrl": srvURL + "/media/a.m4s",
					}},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"code":0,"data":{"subtitle":{"subtitles":[]}}}`))
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(nil)
	})
	mux.HandleFunc("/media/v.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "v.m4s", time.Time{}, bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/a.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(aBytes))
	})

	mgr, _, srv := setupDownloadEnv(t, mux, 2)
	srvURL = srv.URL
	mgr.mu.Lock()
	cfg := mgr.dlSettings
	mgr.mu.Unlock()
	cfg.MultiPart = "all"
	cfg.SaveDanmaku = false
	cfg.SaveSubtitles = false
	cfg.SaveCover = false
	mgr.UpdateSettings(cfg)

	// Seed a probed PlayPlan for P1 (cid=701) via Contract #3 so P1 skips PlayURL!
	seedOpts := bilibili.PlaySelectionOptions{
		PreferredCodec:      cfg.PreferredVideoCodec,
		CodecOrder:          cfg.CodecOrder,
		PreferLosslessAudio: cfg.PreferLosslessAudio,
		PreferDolbyAudio:    cfg.PreferDolbyAudio,
		TargetQn:            targetQuality(cfg.VideoQuality),
	}
	mgr.CacheBilibiliPlayPlan("BV1multi00001", 701, seedOpts, &bilibili.PlayPlan{
		Mode:     "dash",
		Duration: 2,
		Video: bilibili.SelectedVideoStream{
			Quality:   80,
			CodecID:   7,
			CodecName: "avc",
			Bandwidth: 500000,
			Width:     1920,
			Height:    1080,
			URLs:      []string{srvURL + "/media/v.m4s"},
		},
		Audio: &bilibili.SelectedAudioStream{
			Quality:   30280,
			Bandwidth: 128000,
			URLs:      []string{srvURL + "/media/a.m4s"},
		},
		Available: bilibili.AvailableStreams{
			AcceptQuality: []int{80},
			Returned:      []int{80},
			BestVideo:     80,
			BestAudio:     30280,
			ProbedAt:      time.Now().UTC().Format(time.RFC3339),
		},
	})

	runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	tasks, err := mgr.EnqueueVideo(runCtx, VideoEnqueueRequest{BVID: "BV1multi00001", Source: "manual"})
	if err != nil {
		t.Fatalf("EnqueueVideo: %v", err)
	}
	if len(tasks) != 3 {
		t.Fatalf("tasks = %d, want 3", len(tasks))
	}
	ids := make([]string, len(tasks))
	for i, tk := range tasks {
		ids[i] = tk.TaskID
	}
	if err := mgr.WaitTasks(runCtx, ids...); err != nil {
		t.Fatalf("WaitTasks: %v", err)
	}

	if viewCalls.Load() != 1 {
		t.Fatalf("wbi/view calls = %d, want 1 across 3 parts (previously 1+3=4)", viewCalls.Load())
	}
	if playCalls.Load() != 2 {
		t.Fatalf("wbi/playurl calls = %d, want 2 (P1 reused CacheBilibiliPlayPlan; P2+P3 fetched)", playCalls.Load())
	}
}

func TestExecuteUpgradeMultiPartVideoCallsVideoDetailOnce(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var viewCalls atomic.Int32
	var srvURL string
	var currentQn atomic.Int32
	currentQn.Store(64)

	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		viewCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1upgr000002",
				"aid":      70002,
				"title":    "Multi-Part Upgrade Video",
				"desc":     "desc",
				"pubdate":  1700000000,
				"duration": 4,
				"owner":    map[string]any{"mid": 5002, "name": "UP5002"},
				"pages": []map[string]any{
					{"cid": 801, "page": 1, "part": "P1", "duration": 2},
					{"cid": 802, "page": 2, "part": "P2", "duration": 2},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		qn := int(currentQn.Load())
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"accept_quality": []int{qn},
				"dash": map[string]any{
					"video": []map[string]any{{
						"id": qn, "codecid": 7, "bandwidth": 500000, "width": 1920, "height": 1080,
						"baseUrl": srvURL + "/media/v.m4s",
					}},
					"audio": []map[string]any{{
						"id": 30280, "bandwidth": 128000,
						"baseUrl": srvURL + "/media/a.m4s",
					}},
				},
			},
		})
	})
	mux.HandleFunc("/media/v.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "v.m4s", time.Time{}, bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/a.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(aBytes))
	})

	mgr, _, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL
	mgr.mu.Lock()
	cfg := mgr.dlSettings
	mgr.mu.Unlock()
	cfg.MultiPart = "all"
	cfg.SaveDanmaku = false
	cfg.SaveSubtitles = false
	cfg.SaveCover = false
	mgr.UpdateSettings(cfg)

	runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	initialTasks, err := mgr.EnqueueVideo(runCtx, VideoEnqueueRequest{BVID: "BV1upgr000002", Source: "manual"})
	if err != nil {
		t.Fatalf("EnqueueVideo: %v", err)
	}
	if err := mgr.WaitTasks(runCtx, initialTasks[0].TaskID, initialTasks[1].TaskID); err != nil {
		t.Fatalf("initial WaitTasks: %v", err)
	}

	viewCalls.Store(0)
	currentQn.Store(80)
	upTask, err := mgr.UpgradeWithSource(runCtx, library.CanonicalItemKey("bilibili", "video", "BV1upgr000002"), "manual")
	if err != nil {
		t.Fatalf("UpgradeWithSource: %v", err)
	}
	if err := mgr.WaitTasks(runCtx, upTask.TaskID); err != nil {
		t.Fatalf("upgrade WaitTasks: %v", err)
	}
	if viewCalls.Load() != 1 {
		t.Fatalf("upgrade wbi/view calls = %d, want 1 across 2 parts", viewCalls.Load())
	}
}

func TestEnqueueDynamicReusesItemAndDedupesLinkedVideoDetail(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var dynDetailCalls atomic.Int32
	var viewCalls atomic.Int32
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("/x/polymer/web-dynamic/v1/detail", func(w http.ResponseWriter, r *http.Request) {
		dynDetailCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	})
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		viewCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1link000003",
				"aid":      70003,
				"title":    "Linked Two-Part Video",
				"desc":     "desc",
				"pubdate":  1700000000,
				"duration": 4,
				"owner":    map[string]any{"mid": 5003, "name": "UP5003"},
				"pages": []map[string]any{
					{"cid": 901, "page": 1, "part": "P1", "duration": 2},
					{"cid": 902, "page": 2, "part": "P2", "duration": 2},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"accept_quality": []int{80},
				"dash": map[string]any{
					"video": []map[string]any{{
						"id": 80, "codecid": 7, "bandwidth": 500000, "width": 1920, "height": 1080,
						"baseUrl": srvURL + "/media/v.m4s",
					}},
					"audio": []map[string]any{{
						"id": 30280, "bandwidth": 128000,
						"baseUrl": srvURL + "/media/a.m4s",
					}},
				},
			},
		})
	})
	mux.HandleFunc("/media/v.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "v.m4s", time.Time{}, bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/a.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(aBytes))
	})

	mgr, _, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL
	mgr.mu.Lock()
	cfg := mgr.dlSettings
	mgr.mu.Unlock()
	cfg.MultiPart = "all"
	cfg.SaveDanmaku = false
	cfg.SaveSubtitles = false
	cfg.SaveCover = false
	mgr.UpdateSettings(cfg)

	runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	dynItem := &bilibili.DynamicItem{
		ID:           "9800101",
		Type:         "DYNAMIC_TYPE_AV",
		TypeLabel:    "投稿视频",
		Author:       bilibili.AuthorInfo{Mid: 5003, Name: "UP5003"},
		PubTs:        1700000000,
		Title:        "Linked Two-Part Video",
		Text:         "动态正文",
		Videos:       []bilibili.DynamicVideoRef{{BVID: "BV1link000003"}},
		CanonicalURL: "https://t.bilibili.com/9800101",
	}
	tk, err := mgr.EnqueueDynamic(runCtx, DynamicEnqueueRequest{
		DynamicID:         "9800101",
		CacheLinkedVideos: true,
		Source:            "queue",
		Item:              dynItem,
	})
	if err != nil {
		t.Fatalf("EnqueueDynamic: %v", err)
	}
	if err := mgr.WaitTasks(runCtx, tk.TaskID); err != nil {
		t.Fatalf("WaitTasks: %v", err)
	}

	if dynDetailCalls.Load() != 0 {
		t.Fatalf("DynamicDetail calls = %d, want 0 when req.Item is complete", dynDetailCalls.Load())
	}
	if viewCalls.Load() != 1 {
		t.Fatalf("linked video wbi/view calls = %d, want 1 across 2 parts (previously 1+2=3)", viewCalls.Load())
	}
}

func TestBilibiliPlayPlanCacheKeyedByOptionsAndClearedOnSettingsAndClear(t *testing.T) {
	t.Parallel()
	mux := http.NewServeMux()
	mgr, _, _ := setupDownloadEnv(t, mux, 1)

	plan := &bilibili.PlayPlan{
		Mode:     "dash",
		Duration: 10,
		Video: bilibili.SelectedVideoStream{
			Quality:   80,
			CodecID:   7,
			CodecName: "avc",
			Width:     1920,
			Height:    1080,
			URLs:      []string{"https://upos-sz-mirror.bilivideo.com/v.m4s"},
		},
	}

	optsA := bilibili.PlaySelectionOptions{
		TargetQn:            80,
		PreferredCodec:      "avc",
		CodecOrder:          []string{"avc", "hevc"},
		PreferLosslessAudio: false,
		PreferDolbyAudio:    false,
	}
	optsDiffQn := optsA
	optsDiffQn.TargetQn = 120
	optsDiffCodec := optsA
	optsDiffCodec.CodecOrder = []string{"av1", "hevc"}
	optsDiffAudio := optsA
	optsDiffAudio.PreferLosslessAudio = true

	mgr.CacheBilibiliPlayPlan("BV1keytest001", 801, optsA, plan)

	if _, ok := mgr.takeCachedBilibiliPlayPlan("BV1keytest001", 801, optsDiffQn); ok {
		t.Fatal("mismatched TargetQn must NOT hit cached PlayPlan")
	}
	if _, ok := mgr.takeCachedBilibiliPlayPlan("BV1keytest001", 801, optsDiffCodec); ok {
		t.Fatal("mismatched CodecOrder must NOT hit cached PlayPlan")
	}
	if _, ok := mgr.takeCachedBilibiliPlayPlan("BV1keytest001", 801, optsDiffAudio); ok {
		t.Fatal("mismatched PreferLosslessAudio must NOT hit cached PlayPlan")
	}
	// Matching options hit once and consume the entry.
	if got, ok := mgr.takeCachedBilibiliPlayPlan("BV1keytest001", 801, optsA); !ok || got.Video.Quality != 80 {
		t.Fatalf("matching options expected cache hit qn=80, got ok=%v qn=%d", ok, got.Video.Quality)
	}
	if _, ok := mgr.takeCachedBilibiliPlayPlan("BV1keytest001", 801, optsA); ok {
		t.Fatal("cached PlayPlan must be one-shot consumed")
	}

	// UpdateSettings must clear cached PlayPlans so stale quality/codec plans are never reused.
	mgr.CacheBilibiliPlayPlan("BV1keytest001", 801, optsA, plan)
	mgr.mu.Lock()
	cfg := mgr.dlSettings
	mgr.mu.Unlock()
	mgr.UpdateSettings(cfg)
	if _, ok := mgr.takeCachedBilibiliPlayPlan("BV1keytest001", 801, optsA); ok {
		t.Fatal("UpdateSettings must clear cached Bilibili PlayPlans")
	}

	// ClearBilibiliPlayPlans (called on login/logout/refresh) must clear cached PlayPlans.
	mgr.CacheBilibiliPlayPlan("BV1keytest001", 801, optsA, plan)
	mgr.ClearBilibiliPlayPlans()
	if _, ok := mgr.takeCachedBilibiliPlayPlan("BV1keytest001", 801, optsA); ok {
		t.Fatal("ClearBilibiliPlayPlans must evict all cached Bilibili PlayPlans")
	}
}
