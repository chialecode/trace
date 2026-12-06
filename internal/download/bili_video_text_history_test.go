package download

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestBilibiliVideoRecacheSupplementAndForceOverwritePreserveTextHistory(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var mu sync.Mutex
	remoteTitle := "第一版合成投稿标题"
	remoteDesc := "第一版完整视频简介：记录原始文案内容"
	var srvURL string
	var conflicts []ConflictNotice

	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		title := remoteTitle
		desc := remoteDesc
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1Hist294Dl1",
				"aid":      294001,
				"title":    title,
				"desc":     desc,
				"pubdate":  1700000294,
				"duration": 2,
				"owner":    map[string]any{"mid": 29401, "name": "UP294"},
				"pages": []map[string]any{
					{"cid": 294101, "page": 1, "part": "P1", "duration": 2},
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
	mux.HandleFunc("/x/v1/dm/list.so", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`<i><d p="1,1,25,16777215,1700000294,0,abcd,1">合成弹幕</d></i>`))
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"subtitle": map[string]any{"subtitles": []any{}}},
		})
	})
	mux.HandleFunc("/media/v.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "v.m4s", time.Time{}, bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/a.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(aBytes))
	})

	mgr, lib, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL
	mgr.SetConflictHandler(func(n ConflictNotice) {
		mu.Lock()
		conflicts = append(conflicts, n)
		mu.Unlock()
	})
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

	waitTerminal := func(taskID string) Task {
		t.Helper()
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			tk, ok, err := mgr.GetTask(taskID)
			if err == nil && ok && (tk.Status == "completed" || tk.Status == "failed" || tk.Status == "partial" || tk.Status == "canceled") {
				return tk
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("task %s did not reach terminal status in time", taskID)
		return Task{}
	}

	// 1. Initial cache (V1 title & desc): no history yet.
	tasks, err := mgr.EnqueueVideo(runCtx, VideoEnqueueRequest{BVID: "BV1Hist294Dl1", Source: "manual"})
	if err != nil || len(tasks) != 1 {
		t.Fatalf("EnqueueVideo V1: tasks=%v err=%v", tasks, err)
	}
	if tk := waitTerminal(tasks[0].TaskID); tk.Status != "completed" {
		t.Fatalf("V1 task status=%s err=%s", tk.Status, tk.ErrorMessage)
	}
	metaV1, ok, err := lib.GetItem("bilibili:video:BV1Hist294Dl1")
	if err != nil || !ok {
		t.Fatalf("GetItem V1: ok=%v err=%v", ok, err)
	}
	if metaV1.Title != "第一版合成投稿标题" || metaV1.Desc != "第一版完整视频简介：记录原始文案内容" || len(metaV1.TextHistory) != 0 {
		t.Fatalf("unexpected V1 meta: title=%q desc=%q hist=%+v", metaV1.Title, metaV1.Desc, metaV1.TextHistory)
	}

	// 2. Remote title & desc change (same CID): classifyBilibiliVideoVsLocal must NOT conflict;
	// recache updates current title/desc and retains V1 in TextHistory.
	mu.Lock()
	remoteTitle = "第二版改名投稿标题"
	remoteDesc = "第二版改写后的完整视频简介，包含新说明"
	mu.Unlock()

	if n, isConf, degErr := classifyBilibiliVideoVsLocal(metaV1, bilibili.VideoDetail{
		BVID:  "BV1Hist294Dl1",
		Title: "第二版改名投稿标题",
		Desc:  "第二版改写后的完整视频简介，包含新说明",
		Pages: []bilibili.VideoPage{{Page: 1, CID: 294101, Duration: 2}},
	}, nil); degErr != nil || isConf {
		t.Fatalf("title/desc change must not conflict: isConf=%v notice=%+v err=%v", isConf, n, degErr)
	}

	tasksV2, err := mgr.EnqueueVideo(runCtx, VideoEnqueueRequest{BVID: "BV1Hist294Dl1", Source: "manual"})
	if err != nil || len(tasksV2) != 1 {
		t.Fatalf("EnqueueVideo V2: tasks=%v err=%v", tasksV2, err)
	}
	if tk := waitTerminal(tasksV2[0].TaskID); tk.Status != "completed" {
		t.Fatalf("V2 recache status=%s err=%s", tk.Status, tk.ErrorMessage)
	}
	metaV2, ok, err := lib.GetItem("bilibili:video:BV1Hist294Dl1")
	if err != nil || !ok {
		t.Fatalf("GetItem V2: ok=%v err=%v", ok, err)
	}
	if metaV2.Title != "第二版改名投稿标题" || metaV2.Desc != "第二版改写后的完整视频简介，包含新说明" {
		t.Fatalf("V2 current title/desc not updated: %q / %q", metaV2.Title, metaV2.Desc)
	}
	if len(metaV2.TextHistory) != 1 ||
		metaV2.TextHistory[0].Title != "第一版合成投稿标题" ||
		metaV2.TextHistory[0].Desc != "第一版完整视频简介：记录原始文案内容" ||
		metaV2.TextHistory[0].ReplacedAt == "" {
		t.Fatalf("V2 TextHistory mismatch: %+v", metaV2.TextHistory)
	}

	// 3. Remote sends truncated prefix title and empty/"-" desc -> must NOT overwrite V2 or enter TextHistory.
	mu.Lock()
	remoteTitle = "第二版改名..."
	remoteDesc = "-"
	mu.Unlock()

	tasksTrunc, err := mgr.EnqueueVideo(runCtx, VideoEnqueueRequest{BVID: "BV1Hist294Dl1", Source: "manual"})
	if err != nil || len(tasksTrunc) != 1 {
		t.Fatalf("EnqueueVideo trunc: tasks=%v err=%v", tasksTrunc, err)
	}
	if tk := waitTerminal(tasksTrunc[0].TaskID); tk.Status != "completed" {
		t.Fatalf("trunc recache status=%s err=%s", tk.Status, tk.ErrorMessage)
	}
	metaAfterTrunc, _, _ := lib.GetItem("bilibili:video:BV1Hist294Dl1")
	if metaAfterTrunc.Title != "第二版改名投稿标题" || metaAfterTrunc.Desc != "第二版改写后的完整视频简介，包含新说明" {
		t.Fatalf("truncated/placeholder overwrote fuller text: %q / %q", metaAfterTrunc.Title, metaAfterTrunc.Desc)
	}
	if len(metaAfterTrunc.TextHistory) != 1 {
		t.Fatalf("truncated/placeholder entered TextHistory: %+v", metaAfterTrunc.TextHistory)
	}

	// 4. Supplement path also preserves history when remote title & desc change again.
	mu.Lock()
	remoteTitle = "第三版补全更新标题"
	remoteDesc = "第三版补全更新后的说明文本"
	mu.Unlock()

	supTask, err := mgr.CacheSupplement(runCtx, "BV1Hist294Dl1")
	if err != nil {
		t.Fatalf("CacheSupplement: %v", err)
	}
	if tk := waitTerminal(supTask.TaskID); tk.Status != "completed" {
		t.Fatalf("supplement task status=%s err=%s", tk.Status, tk.ErrorMessage)
	}
	metaV3, _, _ := lib.GetItem("bilibili:video:BV1Hist294Dl1")
	if metaV3.Title != "第三版补全更新标题" || metaV3.Desc != "第三版补全更新后的说明文本" {
		t.Fatalf("V3 supplement did not update title/desc: %q / %q", metaV3.Title, metaV3.Desc)
	}
	if len(metaV3.TextHistory) != 2 || metaV3.TextHistory[1].Title != "第二版改名投稿标题" {
		t.Fatalf("V3 supplement TextHistory mismatch: %+v", metaV3.TextHistory)
	}

	// 5. ForceOverwrite (executeBilibiliVideoConflictReplace) carries forward prior TextHistory AND appends V3.
	mu.Lock()
	remoteTitle = "第四版强制重下标题"
	remoteDesc = "第四版强制重下后的说明文本"
	mu.Unlock()

	tasksForce, err := mgr.EnqueueVideo(WithForceOverwrite(runCtx), VideoEnqueueRequest{
		BVID:   "BV1Hist294Dl1",
		Source: "manual",
	})
	if err != nil || len(tasksForce) != 1 {
		t.Fatalf("EnqueueVideo force: tasks=%v err=%v", tasksForce, err)
	}
	if tk := waitTerminal(tasksForce[0].TaskID); tk.Status != "completed" {
		t.Fatalf("force recache status=%s err=%s", tk.Status, tk.ErrorMessage)
	}
	metaV4, _, _ := lib.GetItem("bilibili:video:BV1Hist294Dl1")
	if metaV4.Title != "第四版强制重下标题" || metaV4.Desc != "第四版强制重下后的说明文本" {
		t.Fatalf("V4 force overwrite did not update title/desc: %q / %q", metaV4.Title, metaV4.Desc)
	}
	if len(metaV4.TextHistory) != 3 ||
		metaV4.TextHistory[0].Title != "第一版合成投稿标题" ||
		metaV4.TextHistory[1].Title != "第二版改名投稿标题" ||
		metaV4.TextHistory[2].Title != "第三版补全更新标题" {
		t.Fatalf("V4 force overwrite lost or missed TextHistory: %+v", metaV4.TextHistory)
	}

	mu.Lock()
	gotConflicts := len(conflicts)
	mu.Unlock()
	if gotConflicts != 0 {
		t.Fatalf("expected 0 content conflicts for title/desc changes, got %d: %+v", gotConflicts, conflicts)
	}
}
