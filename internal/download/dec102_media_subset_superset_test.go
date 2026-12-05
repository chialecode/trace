package download

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestDEC102PureDeletionAndPureAdditionClassificationAllSites(t *testing.T) {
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
