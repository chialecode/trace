package download

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestDEC102PureDeletionAndPureAdditionClassificationAllSites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	imgBytes := buildSynthJPEG(t, 40, 30)
	for _, rel := range []string{"images/01.jpg", "images/02.jpg", "images/03.jpg", "P01.mp4", "P02.mp4", "P03.mp4"} {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, imgBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "item.json"), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Bilibili video (CID-based pure addition, pure deletion, reorder, replacement, mixed delete+add, degraded).
	localVideo := library.ItemMetadata{
		Site: "bilibili", Kind: "video", ID: "video:BV1DEC102VID", RawID: "BV1DEC102VID",
		Status: "complete", Title: "多P视频", ItemDir: dir,
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		ExpectedPages:        []int{1, 2, 3},
		Media: []library.MediaFile{
			{Role: "video", Path: "P01.mp4", Bytes: int64(len(imgBytes))},
			{Role: "video", Path: "P02.mp4", Bytes: int64(len(imgBytes))},
			{Role: "video", Path: "P03.mp4", Bytes: int64(len(imgBytes))},
		},
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 101, Duration: 60, File: "P01.mp4"},
			{Page: 2, CID: 102, Duration: 60, File: "P02.mp4"},
			{Page: 3, CID: 103, Duration: 60, File: "P03.mp4"},
		},
	}
	// Pure addition: [101, 102, 103] -> [101, 102, 103, 104] => NO conflict.
	if n, c, err := classifyBilibiliVideoVsLocal(localVideo, bilibili.VideoDetail{
		BVID: "BV1DEC102VID", Title: "多P视频",
		Pages: []bilibili.VideoPage{
			{Page: 1, CID: 101, Duration: 60},
			{Page: 2, CID: 102, Duration: 60},
			{Page: 3, CID: 103, Duration: 60},
			{Page: 4, CID: 104, Duration: 60},
		},
	}, nil); err != nil || c {
		t.Fatalf("Bilibili video pure addition caused conflict: c=%v n=%+v err=%v", c, n, err)
	}
	// Pure deletion: [101, 102, 103] -> [101, 103] (author removed P02) => NO conflict.
	if n, c, err := classifyBilibiliVideoVsLocal(localVideo, bilibili.VideoDetail{
		BVID: "BV1DEC102VID", Title: "多P视频",
		Pages: []bilibili.VideoPage{
			{Page: 1, CID: 101, Duration: 60},
			{Page: 2, CID: 103, Duration: 60},
		},
	}, nil); err != nil || c {
		t.Fatalf("Bilibili video pure deletion caused conflict: c=%v n=%+v err=%v", c, n, err)
	}
	// Reorder: [101, 102, 103] -> [101, 103, 102] => CONFLICT.
	if n, c, err := classifyBilibiliVideoVsLocal(localVideo, bilibili.VideoDetail{
		BVID: "BV1DEC102VID", Title: "多P视频",
		Pages: []bilibili.VideoPage{
			{Page: 1, CID: 101, Duration: 60},
			{Page: 2, CID: 103, Duration: 60},
			{Page: 3, CID: 102, Duration: 60},
		},
	}, nil); err != nil || !c || n.ReasonKind != ConflictReasonParts {
		t.Fatalf("Bilibili video reorder must conflict: c=%v n=%+v err=%v", c, n, err)
	}
	// Prepending a new part before existing P01 shifts all Pxx slot numbers => CONFLICT (avoid out-of-order P04.mp4).
	if n, c, err := classifyBilibiliVideoVsLocal(localVideo, bilibili.VideoDetail{
		BVID: "BV1DEC102VID", Title: "多P视频",
		Pages: []bilibili.VideoPage{
			{Page: 1, CID: 99, Duration: 60},
			{Page: 2, CID: 101, Duration: 60},
			{Page: 3, CID: 102, Duration: 60},
			{Page: 4, CID: 103, Duration: 60},
		},
	}, nil); err != nil || !c || n.ReasonKind != ConflictReasonParts {
		t.Fatalf("Bilibili video prepended part shifting P01..P03 must conflict: c=%v n=%+v err=%v", c, n, err)
	}
	// Mixed delete+add (deleted 102 and added 104): [101, 102, 103] -> [101, 103, 104] => CONFLICT.
	if n, c, err := classifyBilibiliVideoVsLocal(localVideo, bilibili.VideoDetail{
		BVID: "BV1DEC102VID", Title: "多P视频",
		Pages: []bilibili.VideoPage{
			{Page: 1, CID: 101, Duration: 60},
			{Page: 2, CID: 103, Duration: 60},
			{Page: 3, CID: 104, Duration: 60},
		},
	}, nil); err != nil || !c || n.ReasonKind != ConflictReasonParts {
		t.Fatalf("Bilibili video mixed delete+add must conflict: c=%v n=%+v err=%v", c, n, err)
	}
	// Empty remote pages => ErrRemoteDegradedRefused.
	if _, _, err := classifyBilibiliVideoVsLocal(localVideo, bilibili.VideoDetail{BVID: "BV1DEC102VID"}, nil); err == nil {
		t.Fatal("Bilibili video empty remote must return degraded error")
	}

	// 2. Bilibili dynamic: pure deletion & pure addition at current std = NO conflict; replacement = CONFLICT.
	localDyn := library.ItemMetadata{
		Site: "bilibili", Kind: "dynamic", ID: "dynamic:900102", RawID: "900102",
		Status: "complete", Title: "动态标题", Text: "动态正文", ItemDir: dir,
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Videos:               []string{"video:BV1AAA", "video:BV1BBB"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Source: "https://i0.hdslb.com/bfs/new_dyn/a.jpg", Bytes: int64(len(imgBytes))},
			{Role: "image", Path: "images/02.jpg", Source: "https://i0.hdslb.com/bfs/new_dyn/b.jpg", Bytes: int64(len(imgBytes))},
			{Role: "image", Path: "images/03.jpg", Source: "https://i0.hdslb.com/bfs/new_dyn/c.jpg", Bytes: int64(len(imgBytes))},
		},
	}
	if n, c, err := classifyBilibiliDynamicVsLocal(localDyn, bilibili.DynamicItem{
		ID: "900102", Title: "动态标题", Text: "动态正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://i0.hdslb.com/bfs/new_dyn/a.jpg"},
			{URL: "https://i0.hdslb.com/bfs/new_dyn/c.jpg"},
		},
	}, []string{"video:BV1AAA"}, nil); err != nil || c {
		t.Fatalf("Bilibili dynamic pure deletion caused conflict: c=%v n=%+v err=%v", c, n, err)
	}
	if n, c, err := classifyBilibiliDynamicVsLocal(localDyn, bilibili.DynamicItem{
		ID: "900102", Title: "动态标题", Text: "动态正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://i0.hdslb.com/bfs/new_dyn/a.jpg"},
			{URL: "https://i0.hdslb.com/bfs/new_dyn/x.jpg"},
		},
	}, []string{"video:BV1AAA"}, nil); err != nil || !c || n.ReasonKind != ConflictReasonMedia {
		t.Fatalf("Bilibili dynamic replacement+deletion must conflict: c=%v n=%+v err=%v", c, n, err)
	}

	// 3. WorkDownloadPlan (Weibo / Douyin / X): pure deletion, pure addition at std, replacement, reorder, identity-less.
	localPost := library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000102", RawID: "5000000102",
		Status: "complete", Text: "测试图集", ItemDir: dir,
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		AssetIDs:             []string{"picA", "picB", "picC"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes))},
			{Role: "image", Path: "images/02.jpg", Bytes: int64(len(imgBytes))},
			{Role: "image", Path: "images/03.jpg", Bytes: int64(len(imgBytes))},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "picA", Image: "images/01.jpg"},
			{Index: 2, Kind: "image", MediaID: "picB", Image: "images/02.jpg"},
			{Index: 3, Kind: "image", MediaID: "picC", Image: "images/03.jpg"},
		},
	}
	// Pure deletion: [picA, picB, picC] -> [picA, picC] => NO conflict.
	if n, c, err := classifyWorkPlanVsLocal(localPost, WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", Desc: "测试图集",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}},
			{Index: 2, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}},
		},
	}, "weibo:dynamic:5000000102", "5000000102", nil); err != nil || c {
		t.Fatalf("WorkPlan pure deletion caused conflict: c=%v n=%+v err=%v", c, n, err)
	}
	// Reorder with deletion: [picA, picB, picC] -> [picC, picA] => CONFLICT.
	if n, c, err := classifyWorkPlanVsLocal(localPost, WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", Desc: "测试图集",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "picC", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picC.jpg"}},
			{Index: 2, Kind: "image", MediaID: "picA", ImageURLs: []string{"https://wx1.sinaimg.cn/large/picA.jpg"}},
		},
	}, "weibo:dynamic:5000000102", "5000000102", nil); err != nil || !c || n.ReasonKind != ConflictReasonMedia {
		t.Fatalf("WorkPlan reordered deletion must conflict: c=%v n=%+v err=%v", c, n, err)
	}
	// Identity-less reduction (MediaID="" and no Source match) => conservative CONFLICT.
	localNoID := localPost
	localNoID.AssetIDs = nil
	localNoID.NotePages = []library.NotePageRecord{
		{Index: 1, Kind: "image", Image: "images/01.jpg"},
		{Index: 2, Kind: "image", Image: "images/02.jpg"},
	}
	if n, c, err := classifyWorkPlanVsLocal(localNoID, WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", Desc: "测试图集",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", ImageURLs: []string{"https://wx1.sinaimg.cn/large/unknown.jpg"}},
		},
	}, "weibo:dynamic:5000000102", "5000000102", nil); err != nil || !c || n.ReasonKind != ConflictReasonMedia {
		t.Fatalf("identity-less reduction must conservatively conflict: c=%v n=%+v err=%v", c, n, err)
	}
}

func TestDEC102WeiboWriterPreservesAuthorDeletedSlotAndCachesPureAddition(t *testing.T) {
	t.Parallel()
	imgA := buildSynthJPEG(t, 40, 30)
	imgB := buildSynthJPEG(t, 44, 32)
	imgC := buildSynthJPEG(t, 48, 36)
	imgD := buildSynthJPEG(t, 52, 38)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		switch r.URL.Path {
		case "/large/picA.jpg":
			_, _ = w.Write(imgA)
		case "/large/picB.jpg":
			_, _ = w.Write(imgB)
		case "/large/picC.jpg":
			_, _ = w.Write(imgC)
		case "/large/picD.jpg":
			_, _ = w.Write(imgD)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	tr := site.WeiboMediaTransport("TRACE-Test-UA", true)

	// Step 1: Initial cache with 3 images [picA, picB, picC].
	initialPlan := WorkDownloadPlan{
		Site: site.Weibo, Kind: "dynamic", TargetID: "5000000201",
		AuthorUID: "1000000001", AuthorName: "合成博主",
		Title: "纯增删测试", Desc: "纯增删测试",
		Transport: tr,
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{srv.URL + "/large/picA.jpg"}, Width: 40, Height: 30},
			{Index: 2, Kind: "image", MediaID: "picB", ImageURLs: []string{srv.URL + "/large/picB.jpg"}, Width: 44, Height: 32},
			{Index: 3, Kind: "image", MediaID: "picC", ImageURLs: []string{srv.URL + "/large/picC.jpg"}, Width: 48, Height: 36},
		},
	}
	task1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: "5000000201", Plan: &initialPlan})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork initial: %v", err)
	}
	done1 := waitForTaskTerminal(t, mgr, task1.TaskID, 10*time.Second)
	if done1.Status != "completed" {
		t.Fatalf("initial task status = %s (%s)", done1.Status, done1.ErrorMessage)
	}

	// Step 2: Author deletes picB -> remote only has [picA, picC].
	// Re-caching with mode == "" MUST NOT conflict AND MUST preserve picB at images/02.jpg while keeping picC at images/03.jpg!
	deletedPlan := initialPlan
	deletedPlan.Pages = []PlannedNotePage{
		{Index: 1, Kind: "image", MediaID: "picA", ImageURLs: []string{srv.URL + "/large/picA.jpg"}, Width: 40, Height: 30},
		{Index: 2, Kind: "image", MediaID: "picC", ImageURLs: []string{srv.URL + "/large/picC.jpg"}, Width: 48, Height: 36},
	}
	task2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: "5000000201", Plan: &deletedPlan})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork pure deletion: %v", err)
	}
	done2 := waitForTaskTerminal(t, mgr, task2.TaskID, 10*time.Second)
	if done2.Status != "completed" {
		t.Fatalf("pure deletion task status = %s (kind=%s err=%s)", done2.Status, done2.ErrorKind, done2.ErrorMessage)
	}
	meta2, ok, err := lib.GetItem("weibo:dynamic:5000000201")
	if err != nil || !ok {
		t.Fatalf("GetItem after pure deletion: ok=%v err=%v", ok, err)
	}
	if len(meta2.NotePages) != 3 {
		t.Fatalf("pure deletion dropped author-removed page: got %d NotePages (%+v), want 3", len(meta2.NotePages), meta2.NotePages)
	}
	if meta2.NotePages[0].MediaID != "picA" || meta2.NotePages[0].Image != "images/01.jpg" ||
		meta2.NotePages[1].MediaID != "picB" || meta2.NotePages[1].Image != "images/02.jpg" ||
		meta2.NotePages[2].MediaID != "picC" || meta2.NotePages[2].Image != "images/03.jpg" {
		t.Fatalf("slot mapping corrupted after pure deletion: %+v", meta2.NotePages)
	}
	for _, rel := range []string{"images/01.jpg", "images/02.jpg", "images/03.jpg"} {
		if _, statErr := os.Stat(filepath.Join(meta2.ItemDir, filepath.FromSlash(rel))); statErr != nil {
			t.Fatalf("preserved file %s missing on disk: %v", rel, statErr)
		}
	}

	// Step 3: Pure addition at current standard ([picA, picB, picC] -> [picA, picB, picC, picD]).
	addedPlan := initialPlan
	addedPlan.Pages = append(append([]PlannedNotePage(nil), initialPlan.Pages...), PlannedNotePage{
		Index: 4, Kind: "image", MediaID: "picD", ImageURLs: []string{srv.URL + "/large/picD.jpg"}, Width: 52, Height: 38,
	})
	task3, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: "5000000201", Plan: &addedPlan})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork pure addition: %v", err)
	}
	done3 := waitForTaskTerminal(t, mgr, task3.TaskID, 10*time.Second)
	if done3.Status != "completed" {
		t.Fatalf("pure addition task status = %s (kind=%s err=%s)", done3.Status, done3.ErrorKind, done3.ErrorMessage)
	}
	meta3, ok, err := lib.GetItem("weibo:dynamic:5000000201")
	if err != nil || !ok || len(meta3.NotePages) != 4 || meta3.NotePages[3].MediaID != "picD" {
		t.Fatalf("pure addition did not cache picD: ok=%v err=%v pages=%+v", ok, err, meta3.NotePages)
	}
}

func TestManagerRemoveConflictAndOrphanConflictTasks(t *testing.T) {
	t.Parallel()
	mgr, _, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	now := time.Now().UTC().Format(time.RFC3339)
	insert := func(tk Task) {
		t.Helper()
		if _, err := mgr.db.Exec(`
			INSERT INTO download_tasks (
				task_id, site, kind, source, target_id, cid, page, title, part_title,
				mid, author_uid, author_name, author_face, cover_url, cache_linked_videos,
				status, pause_reason, error_kind, error_message, quality_hint,
				bytes_downloaded, total_bytes, progress, item_key, item_dir,
				files_json, attempts_json, created_at, updated_at, via_json
			) VALUES (?, ?, ?, 'manual', ?, 0, 1, ?, '',
				0, '', '', '', '', 0,
				?, '', ?, '', '',
				0, 0, 0, ?, '',
				'[]', '[]', ?, ?, '')
		`, tk.TaskID, tk.Site, tk.Kind, tk.TargetID, tk.Title, tk.Status, tk.ErrorKind, tk.ItemKey, now, now); err != nil {
			t.Fatalf("insert %s: %v", tk.TaskID, err)
		}
	}

	seed := []Task{
		{TaskID: "t_conf_active", Site: "x", Kind: "dynamic", TargetID: "19001", ItemKey: "x:dynamic:19001", Title: "活跃冲突", Status: "failed", ErrorKind: "conflict"},
		{TaskID: "t_conf_resolved", Site: "x", Kind: "dynamic", TargetID: "19002", ItemKey: "x:dynamic:19002", Title: "已处理冲突", Status: "failed", ErrorKind: "conflict"},
		{TaskID: "t_conf_orphan", Site: "x", Kind: "dynamic", TargetID: "19003", ItemKey: "x:dynamic:19003", Title: "历史孤儿冲突", Status: "failed", ErrorKind: "conflict"},
		{TaskID: "t_net_fail", Site: "x", Kind: "dynamic", TargetID: "19002", ItemKey: "x:dynamic:19002", Title: "同条目网络失败", Status: "failed", ErrorKind: "network"},
		{TaskID: "t_degraded", Site: "weibo", Kind: "dynamic", TargetID: "59001", ItemKey: "weibo:dynamic:59001", Title: "降级保护", Status: "failed", ErrorKind: "degraded"},
		{TaskID: "t_partial", Site: "weibo", Kind: "dynamic", TargetID: "59002", ItemKey: "weibo:dynamic:59002", Title: "部分完成", Status: "partial"},
		{TaskID: "t_done", Site: "x", Kind: "dynamic", TargetID: "19002", ItemKey: "x:dynamic:19002", Title: "已完成", Status: "completed"},
	}
	for _, tk := range seed {
		insert(tk)
	}

	// 1. RemoveConflictTasksByItemKeys removes ONLY failed [conflict] for x:dynamic:19002,
	// leaving same-item network failure and completed tasks intact.
	removed, err := mgr.RemoveConflictTasksByItemKeys([]string{"x:dynamic:19002"})
	if err != nil || removed != 1 {
		t.Fatalf("RemoveConflictTasksByItemKeys = (%d, %v), want (1, nil)", removed, err)
	}
	// 2. RemoveOrphanConflictTasks keeps x:dynamic:19001 (active) and removes ONLY x:dynamic:19003 (orphan).
	orphans, err := mgr.RemoveOrphanConflictTasks([]string{"x:dynamic:19001"})
	if err != nil || orphans != 1 {
		t.Fatalf("RemoveOrphanConflictTasks = (%d, %v), want (1, nil)", orphans, err)
	}

	for _, want := range []string{"t_conf_active", "t_net_fail", "t_degraded", "t_partial", "t_done"} {
		if _, ok, err := mgr.GetTask(want); err != nil || !ok {
			t.Fatalf("expected task %s to remain, got ok=%v err=%v", want, ok, err)
		}
	}
	for _, gone := range []string{"t_conf_resolved", "t_conf_orphan"} {
		if _, ok, err := mgr.GetTask(gone); err != nil || ok {
			t.Fatalf("expected task %s to be deleted, got ok=%v err=%v", gone, ok, err)
		}
	}
}

func TestDEC102BilibiliVideoPureDeletionUpgradeAndSupplement(t *testing.T) {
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
	playCIDs := map[string]int{}
	danmakuCIDs := map[string]int{}
	var srvURL string

	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1dec102upg1",
				"aid":      810201,
				"title":    "纯删减升级测试",
				"desc":     "简介",
				"pubdate":  1700000000,
				"duration": 4,
				"owner":    map[string]any{"mid": 5102, "name": "UP5102"},
				// Remote deleted P02 (CID 102), keeping P01 (101) and P03 (103 now page 2).
				"pages": []map[string]any{
					{"cid": 101, "page": 1, "part": "P1", "duration": 2},
					{"cid": 103, "page": 2, "part": "P3", "duration": 2},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		cid := r.URL.Query().Get("cid")
		mu.Lock()
		playCIDs[cid]++
		mu.Unlock()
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
		cid := r.URL.Query().Get("oid")
		mu.Lock()
		danmakuCIDs[cid]++
		mu.Unlock()
		_, _ = w.Write([]byte(`<i><d p="1,1,25,16777215,1700000000,0,abcd,1">合成弹幕</d></i>`))
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		cid := r.URL.Query().Get("cid")
		mu.Lock()
		danmakuCIDs["v2_"+cid]++
		mu.Unlock()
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
	mgr.mu.Lock()
	cfg := mgr.dlSettings
	mgr.mu.Unlock()
	cfg.MultiPart = "all"
	cfg.SaveDanmaku = true
	cfg.SaveSubtitles = true
	cfg.SaveCover = false
	mgr.UpdateSettings(cfg)

	// Seed local 3-part 720P video [P01:101, P02:102, P03:103].
	dir := filepath.Join(lib.CacheDir(), "bilibili", "5102", "videos", "BV1dec102upg1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	p02Payload := []byte("author-removed-p02-local-payload")
	for _, rel := range []string{"P01.mp4", "P02.mp4", "P03.mp4"} {
		payload := []byte("local-720p-mp4")
		if rel == "P02.mp4" {
			payload = p02Payload
		}
		if err := os.WriteFile(filepath.Join(dir, rel), payload, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := lib.SaveItem(dir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "video:BV1dec102upg1",
		Title: "纯删减升级测试", Desc: "简介", Status: "complete", DirectCached: true,
		Author:        library.ItemAuthor{Site: "bilibili", Mid: 5102, Name: "UP5102"},
		ExpectedPages: []int{1, 2, 3},
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 101, Title: "P1", Duration: 2, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 64, QualityName: "720P"}},
			{Page: 2, CID: 102, Title: "P2", Duration: 2, File: "P02.mp4", Video: library.PartVideoInfo{Quality: 64, QualityName: "720P"}},
			{Page: 3, CID: 103, Title: "P3", Duration: 2, File: "P03.mp4", Video: library.PartVideoInfo{Quality: 64, QualityName: "720P"}},
		},
		Media: []library.MediaFile{
			{Role: "video", Path: "P01.mp4", Bytes: 14},
			{Role: "video", Path: "P02.mp4", Bytes: int64(len(p02Payload))},
			{Role: "video", Path: "P03.mp4", Bytes: 14},
		},
	}); err != nil {
		t.Fatalf("SaveItem: %v", err)
	}

	runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	// 1. Upgrade must skip author-deleted CID 102, upgrade CID 101 & CID 103 to 1080P, and keep P02.mp4 untouched!
	upgTask, err := mgr.Upgrade(runCtx, "bilibili:video:BV1dec102upg1")
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if err := mgr.WaitTasks(runCtx, upgTask.TaskID); err != nil {
		t.Fatalf("Upgrade WaitTasks failed (must NOT degrade on removed CID 102): %v", err)
	}
	gotMeta, ok, err := lib.GetItem("bilibili:video:BV1dec102upg1")
	if err != nil || !ok {
		t.Fatalf("GetItem after upgrade: ok=%v err=%v", ok, err)
	}
	if len(gotMeta.Parts) != 3 {
		t.Fatalf("expected all 3 parts retained (101, 102, 103), got %+v", gotMeta.Parts)
	}
	if gotMeta.Parts[0].Video.Quality != 80 || gotMeta.Parts[1].CID != 102 || gotMeta.Parts[2].Video.Quality != 80 || gotMeta.Parts[2].Page != 3 {
		t.Fatalf("unexpected parts after upgrade: %+v", gotMeta.Parts)
	}
	rawP02, err := os.ReadFile(filepath.Join(dir, "P02.mp4"))
	if err != nil || !bytes.Equal(rawP02, p02Payload) {
		t.Fatalf("author-deleted P02.mp4 modified or lost: err=%v len=%d", err, len(rawP02))
	}
	mu.Lock()
	if playCIDs["102"] != 0 || danmakuCIDs["102"] != 0 || danmakuCIDs["v2_102"] != 0 {
		t.Fatalf("must NOT send PlayURL/extras requests for author-deleted CID 102: play=%v dm=%v", playCIDs, danmakuCIDs)
	}
	mu.Unlock()

	// 2. Supplement must also skip author-deleted CID 102 and succeed cleanly without false missing!
	supTask, err := mgr.CacheSupplement(runCtx, "BV1dec102upg1")
	if err != nil {
		t.Fatalf("CacheSupplement: %v", err)
	}
	if err := mgr.WaitTasks(runCtx, supTask.TaskID); err != nil {
		t.Fatalf("CacheSupplement WaitTasks: %v", err)
	}
	mu.Lock()
	if danmakuCIDs["102"] != 0 || danmakuCIDs["v2_102"] != 0 {
		t.Fatalf("CacheSupplement sent extras requests for author-deleted CID 102: %v", danmakuCIDs)
	}
	mu.Unlock()
}

func TestDEC102BilibiliDynamicPureDeletionPreservesSlotOrder(t *testing.T) {
	t.Parallel()
	imgA := buildSynthJPEG(t, 40, 30)
	imgB := buildSynthJPEG(t, 44, 32)
	imgC := buildSynthJPEG(t, 48, 36)

	mux := http.NewServeMux()
	mux.HandleFunc("/bfs/new_dyn/imgA.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(imgA)
	})
	mux.HandleFunc("/bfs/new_dyn/imgB.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(imgB)
	})
	mux.HandleFunc("/bfs/new_dyn/imgC.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(imgC)
	})
	mgr, lib, srv := setupDownloadEnv(t, mux, 1)

	runCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := mgr.Start(runCtx); err != nil {
		t.Fatal(err)
	}
	defer mgr.Stop()

	// Step 1: Cache 3-image dynamic [imgA, imgB, imgC].
	item1 := &bilibili.DynamicItem{
		ID: "99102001", Type: "DYNAMIC_TYPE_DRAW", TypeLabel: "图文动态",
		Author: bilibili.AuthorInfo{Mid: 5103, Name: "UP5103"}, PubTs: 1700000000,
		Title: "B站动态纯删减", Text: "B站动态纯删减",
		Images: []bilibili.DynamicMedia{
			{URL: srv.URL + "/bfs/new_dyn/imgA.jpg", Width: 40, Height: 30},
			{URL: srv.URL + "/bfs/new_dyn/imgB.jpg", Width: 44, Height: 32},
			{URL: srv.URL + "/bfs/new_dyn/imgC.jpg", Width: 48, Height: 36},
		},
		CanonicalURL: "https://t.bilibili.com/99102001",
	}
	tk1, err := mgr.EnqueueDynamic(runCtx, DynamicEnqueueRequest{DynamicID: "99102001", Item: item1})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WaitTasks(runCtx, tk1.TaskID); err != nil {
		t.Fatalf("initial dynamic WaitTasks: %v", err)
	}

	// Step 2: Author deletes middle image imgB -> remote has [imgA, imgC].
	// Re-caching MUST preserve imgB at images/02.jpg AND keep meta.Media image order [01:imgA, 02:imgB, 03:imgC]!
	item2 := *item1
	item2.Images = []bilibili.DynamicMedia{
		{URL: srv.URL + "/bfs/new_dyn/imgA.jpg", Width: 40, Height: 30},
		{URL: srv.URL + "/bfs/new_dyn/imgC.jpg", Width: 48, Height: 36},
	}
	tk2, err := mgr.EnqueueDynamic(runCtx, DynamicEnqueueRequest{DynamicID: "99102001", Item: &item2})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.WaitTasks(runCtx, tk2.TaskID); err != nil {
		t.Fatalf("pure deletion dynamic WaitTasks: %v", err)
	}
	meta2, ok, err := lib.GetItem("bilibili:dynamic:99102001")
	if err != nil || !ok {
		t.Fatalf("GetItem dynamic: ok=%v err=%v", ok, err)
	}
	var imgPaths []string
	for _, mf := range meta2.Media {
		if mf.Role == "image" {
			imgPaths = append(imgPaths, mf.Path)
		}
	}
	if len(imgPaths) != 3 || imgPaths[0] != "images/01.jpg" || imgPaths[1] != "images/02.jpg" || imgPaths[2] != "images/03.jpg" {
		t.Fatalf("Bilibili dynamic pure deletion broke image order: got %v, want [images/01.jpg images/02.jpg images/03.jpg]", imgPaths)
	}
	for _, rel := range imgPaths {
		if _, statErr := os.Stat(filepath.Join(meta2.ItemDir, filepath.FromSlash(rel))); statErr != nil {
			t.Fatalf("preserved dynamic file %s missing: %v", rel, statErr)
		}
	}
}

func TestDEC102DouyinAndXWritersPureDeletionAndExplicitReplaceIsolation(t *testing.T) {
	t.Parallel()
	imgA := buildSynthJPEG(t, 40, 30)
	imgB := buildSynthJPEG(t, 44, 32)
	imgC := buildSynthJPEG(t, 48, 36)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		switch r.URL.Path {
		case "/a.jpg":
			_, _ = w.Write(imgA)
		case "/b.jpg":
			_, _ = w.Write(imgB)
		case "/c.jpg":
			_, _ = w.Write(imgC)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)

	// 1. Douyin note pure deletion preserves removed page at slot 02; explicit ConflictResolveUseRemote writes exact V2.
	dyInit := WorkDownloadPlan{
		Site: site.Douyin, Kind: "dynamic", TargetID: "7300102001",
		AuthorUID: "MS4wLjABAAAA_synth_dec102", AuthorName: "合成抖音",
		Title: "抖音纯删减", Desc: "抖音纯删减",
		Transport: localhostTransport(site.Douyin),
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "dy_a", ImageURLs: []string{srv.URL + "/a.jpg"}, Width: 40, Height: 30},
			{Index: 2, Kind: "image", MediaID: "dy_b", ImageURLs: []string{srv.URL + "/b.jpg"}, Width: 44, Height: 32},
			{Index: 3, Kind: "image", MediaID: "dy_c", ImageURLs: []string{srv.URL + "/c.jpg"}, Width: 48, Height: 36},
		},
	}
	t1, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: "7300102001", Plan: &dyInit})
	if err != nil {
		t.Fatal(err)
	}
	if done := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("dy init: %s (%s)", done.Status, done.ErrorMessage)
	}
	dyDel := dyInit
	dyDel.Pages = []PlannedNotePage{
		{Index: 1, Kind: "image", MediaID: "dy_a", ImageURLs: []string{srv.URL + "/a.jpg"}, Width: 40, Height: 30},
		{Index: 2, Kind: "image", MediaID: "dy_c", ImageURLs: []string{srv.URL + "/c.jpg"}, Width: 48, Height: 36},
	}
	t2, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: "7300102001", Plan: &dyDel})
	if err != nil {
		t.Fatal(err)
	}
	if done := waitForTaskTerminal(t, mgr, t2.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("dy pure deletion: %s (%s)", done.Status, done.ErrorMessage)
	}
	dyMeta, ok, err := lib.GetItem("douyin:dynamic:7300102001")
	if err != nil || !ok || len(dyMeta.NotePages) != 3 || dyMeta.NotePages[1].MediaID != "dy_b" || dyMeta.NotePages[2].Image != "images/03.jpg" {
		t.Fatalf("Douyin pure deletion did not preserve dy_b at slot 02: ok=%v err=%v pages=%+v", ok, err, dyMeta.NotePages)
	}
	// Explicit use_remote MUST NOT keep deleted V1 dy_b.
	dyReplace := dyDel
	dyReplace.ConflictResolution = ConflictResolveUseRemote
	t3, err := mgr.EnqueueDouyinWork(WithConflictResolution(context.Background(), ConflictResolveUseRemote), DouyinWorkEnqueueRequest{AwemeID: "7300102001", Plan: &dyReplace})
	if err != nil {
		t.Fatal(err)
	}
	if done := waitForTaskTerminal(t, mgr, t3.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("dy explicit use_remote: %s (%s)", done.Status, done.ErrorMessage)
	}
	dyMetaRep, ok, err := lib.GetItem("douyin:dynamic:7300102001")
	if err != nil || !ok || len(dyMetaRep.NotePages) != 2 {
		t.Fatalf("Douyin explicit use_remote leaked V1 page: ok=%v err=%v pages=%+v", ok, err, dyMetaRep.NotePages)
	}

	// 2. X post pure deletion preserves removed page at slot 02.
	xInit := WorkDownloadPlan{
		Site: site.X, Kind: "dynamic", TargetID: "1990102001",
		AuthorUID: "99102", AuthorName: "合成X",
		Title: "X纯删减", Desc: "X纯删减",
		Transport: localhostTransport(site.X),
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "3_xa", ImageURLs: []string{srv.URL + "/a.jpg"}, Width: 40, Height: 30},
			{Index: 2, Kind: "image", MediaID: "3_xb", ImageURLs: []string{srv.URL + "/b.jpg"}, Width: 44, Height: 32},
			{Index: 3, Kind: "image", MediaID: "3_xc", ImageURLs: []string{srv.URL + "/c.jpg"}, Width: 48, Height: 36},
		},
	}
	tx1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: "1990102001", Plan: &xInit})
	if err != nil {
		t.Fatal(err)
	}
	if done := waitForTaskTerminal(t, mgr, tx1.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("x init: %s (%s)", done.Status, done.ErrorMessage)
	}
	xDel := xInit
	xDel.Pages = []PlannedNotePage{
		{Index: 1, Kind: "image", MediaID: "3_xa", ImageURLs: []string{srv.URL + "/a.jpg"}, Width: 40, Height: 30},
		{Index: 2, Kind: "image", MediaID: "3_xc", ImageURLs: []string{srv.URL + "/c.jpg"}, Width: 48, Height: 36},
	}
	tx2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: "1990102001", Plan: &xDel})
	if err != nil {
		t.Fatal(err)
	}
	if done := waitForTaskTerminal(t, mgr, tx2.TaskID, 10*time.Second); done.Status != "completed" {
		t.Fatalf("x pure deletion: %s (%s)", done.Status, done.ErrorMessage)
	}
	xMeta, ok, err := lib.GetItem("x:dynamic:1990102001")
	if err != nil || !ok || len(xMeta.NotePages) != 3 || xMeta.NotePages[1].MediaID != "3_xb" || xMeta.NotePages[2].Image != "images/03.jpg" {
		t.Fatalf("X pure deletion did not preserve 3_xb at slot 02: ok=%v err=%v pages=%+v", ok, err, xMeta.NotePages)
	}
}
