package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
)

func TestXUnstitchedThreadWithoutSelfThreadIDNoFalseConflictAndOfflineReconcile(t *testing.T) {
	t.Parallel()
	b := newDiffTestBackend(t, "")

	// Seed a 2-tweet X self-reply thread cached locally:
	// focal tweet (17400001) has images [1, 2]; self-reply (17400002) has images [3, 4].
	dir := filepath.Join(b.lib.CacheDir(), "x", "990001", "posts", "17400001")
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"images/01.jpg", "images/02.jpg", "images/03.jpg", "images/04.jpg"} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte("synth-jpg"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	saved, err := b.lib.SaveItem(dir, library.ItemMetadata{
		Version:              1,
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:17400001",
		Status:               "complete",
		Title:                "合成串帖首条正文",
		Desc:                 "合成串帖首条正文\n\n合成串帖续条正文",
		Text:                 "合成串帖首条正文\n\n合成串帖续条正文",
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "990001", UniqueID: "synth_x", Name: "合成作者"},
		AssetIDs:             []string{"3_101", "3_102", "3_103", "3_104"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: 9},
			{Role: "image", Path: "images/02.jpg", Bytes: 9},
			{Role: "image", Path: "images/03.jpg", Bytes: 9},
			{Role: "image", Path: "images/04.jpg", Bytes: 9},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "3_101", Image: "images/01.jpg"},
			{Index: 2, Kind: "image", MediaID: "3_102", Image: "images/02.jpg"},
			{Index: 3, Kind: "image", MediaID: "3_103", Image: "images/03.jpg"},
			{Index: 4, Kind: "image", MediaID: "3_104", Image: "images/04.jpg"},
		},
		Thread: []library.ItemThreadPart{
			{ID: "17400001", Text: "合成串帖首条正文", MediaIndexes: []int{1, 2}},
			{ID: "17400002", Text: "合成串帖续条正文", MediaIndexes: []int{3, 4}},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem: %v", err)
	}

	// 1. UserTweets list response omits SelfThreadID and returns only focal tweet's 2 images:
	// MUST NOT raise false "源站帖子媒体数量变更为 2 项" conflict!
	listPost := x.Post{
		ID:           "17400001",
		Text:         "合成串帖首条正文",
		SelfThreadID: "", // intentionally omitted by UserTweets!
		Media: []x.MediaItem{
			{Index: 1, Kind: x.MediaKindPhoto, MediaKey: "3_101", ImageURL: "https://pbs.twimg.com/media/A?format=jpg&name=orig"},
			{Index: 2, Kind: x.MediaKindPhoto, MediaKey: "3_102", ImageURL: "https://pbs.twimg.com/media/B?format=jpg&name=orig"},
		},
	}
	if dec := b.inspectXCachedPostDeferred(listPost, saved, QueueOriginFullCache); dec.action == inspectConflict {
		t.Fatalf("unstitched X thread without SelfThreadID triggered false conflict: %+v", dec.conflict)
	}

	// 2. Offline reconciliation dismisses an already-recorded stale X thread conflict
	// ONLY when RemoteFingerprint matches focal MediaIndexes bit-for-bit, AND cleans
	// its matching failed [conflict] download task; genuine replacement stays pending!
	staleFP := download.WorkConflictFingerprint("x", "dynamic", "17400001", []string{"3_101", "3_102"}, 0, 2, 0, "合成串帖首条正文")
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           saved.ItemKey,
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          "17400001",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "共 4 项媒体（4 张图片）",
		RemoteSummary:     "源站帖子媒体数量变更为 2 项",
		RemoteFingerprint: staleFP,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatalf("recordOrUpdate stale conflict: %v", err)
	}
	// Seed a real replacement conflict on another item to confirm it is NOT dismissed.
	realFP := download.WorkConflictFingerprint("x", "dynamic", "17400001", []string{"3_999", "3_888"}, 0, 2, 0, "合成串帖首条正文")
	if _, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "x:dynamic:17409999",
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          "17409999",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "共 2 项媒体",
		RemoteSummary:     "第 01 项帖子媒体已替换",
		RemoteFingerprint: realFP,
		State:             ConflictStatePending,
	}); err != nil {
		t.Fatalf("recordOrUpdate real conflict: %v", err)
	}

	// Seed a matching failed [conflict] download task for 17400001 and an orphan one for 17488888.
	if _, err := b.db.Exec(`INSERT INTO download_tasks (task_id, site, kind, source, target_id, cid, page, title, status, error_kind, error_message, item_key, created_at, updated_at)
		VALUES ('dl_conf_17400001', 'x', 'dynamic', 'queue', '17400001', 0, 1, '串帖冲突', 'failed', 'conflict', '冲突', ?, '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
		       ('dl_conf_orphan', 'x', 'dynamic', 'queue', '17488888', 0, 1, '孤儿冲突', 'failed', 'conflict', '冲突', 'x:dynamic:17488888', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z'),
		       ('dl_net_keep', 'x', 'dynamic', 'queue', '17400001', 0, 1, '网络失败', 'failed', 'network', '超时', ?, '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z')`,
		saved.ItemKey, saved.ItemKey); err != nil {
		t.Fatalf("seed download_tasks: %v", err)
	}

	b.reconcileLegacyInlineURLConflicts()
	b.reconcileOrphanConflictTasks()

	confs, err := b.ListCacheConflicts()
	if err != nil {
		t.Fatalf("ListCacheConflicts: %v", err)
	}
	if len(confs) != 1 || confs[0].ItemKey != "x:dynamic:17409999" {
		t.Fatalf("expected only real conflict remaining after offline reconcile, got %+v", confs)
	}
	tasks, err := b.dl.ListTasks()
	if err != nil {
		t.Fatalf("dl.ListTasks: %v", err)
	}
	if len(tasks) != 1 || tasks[0].TaskID != "dl_net_keep" {
		t.Fatalf("expected both resolved & orphan conflict tasks cleaned while network task stays, got %+v", tasks)
	}
}

func TestConflictResolutionKeepLocalCleansMatchingConflictTask(t *testing.T) {
	t.Parallel()
	b := newDiffTestBackend(t, "")

	rec, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey:           "x:dynamic:19505369",
		Site:              "x",
		Kind:              "dynamic",
		TargetID:          "19505369",
		ReasonKind:        ConflictReasonMedia,
		LocalSummary:      "本地 2 项",
		RemoteSummary:     "源站已替换",
		RemoteFingerprint: download.WorkConflictFingerprint("x", "dynamic", "19505369", []string{"3_x"}, 0, 1, 0, "正文"),
		State:             ConflictStatePending,
	})
	if err != nil {
		t.Fatalf("recordOrUpdate: %v", err)
	}
	if _, err := b.db.Exec(`INSERT INTO download_tasks (task_id, site, kind, source, target_id, cid, page, title, status, error_kind, error_message, item_key, created_at, updated_at)
		VALUES ('dl_conf_res', 'x', 'dynamic', 'manual', '19505369', 0, 1, '冲突任务', 'failed', 'conflict', '冲突', 'x:dynamic:19505369', '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed task: %v", err)
	}

	if err := b.ResolveCacheConflict(context.Background(), rec.ID, ConflictKeepLocal); err != nil {
		t.Fatalf("ResolveCacheConflict(keep_local): %v", err)
	}
	tasks, err := b.dl.ListTasks()
	if err != nil {
		t.Fatalf("dl.ListTasks: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("expected matching failed [conflict] task removed on keep_local, got %+v", tasks)
	}
}

func TestServiceInspectionDEC102PureDeletionAndPureAdditionAllSites(t *testing.T) {
	t.Parallel()
	b := newDiffTestBackend(t, "")

	// 1. Douyin pure deletion -> no conflict (skipNoOp when remaining media unchanged); pure addition at std -> inspectEnqueue.
	dyLocal := library.ItemMetadata{
		ItemKey: "douyin:dynamic:7100102", Site: "douyin", Kind: "dynamic", ID: "dynamic:7100102",
		Status: "complete", Desc: "抖音图文", CacheStandardVersion: library.DouyinCacheStandardVersion,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg"},
			{Role: "image", Path: "images/02.jpg"},
			{Role: "image", Path: "images/03.jpg"},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "uri_1", Image: "images/01.jpg"},
			{Index: 2, Kind: "image", MediaID: "uri_2", Image: "images/02.jpg"},
			{Index: 3, Kind: "image", MediaID: "uri_3", Image: "images/03.jpg"},
		},
	}
	dyDeleted := douyin.WorkDetail{
		ID: "7100102", Kind: douyin.WorkKindNote, Desc: "抖音图文",
		Pages: []douyin.NotePage{
			{Index: 1, Kind: douyin.NotePageImage, URI: "uri_1"},
			{Index: 2, Kind: douyin.NotePageImage, URI: "uri_3"},
		},
	}
	if dec := b.inspectDouyinCachedWorkDeferred(dyDeleted, dyLocal, QueueOriginFullCache, "", ""); dec.action == inspectConflict {
		t.Fatalf("Douyin pure deletion triggered conflict: %+v", dec.conflict)
	}
	dyAdded := douyin.WorkDetail{
		ID: "7100102", Kind: douyin.WorkKindNote, Desc: "抖音图文",
		Pages: []douyin.NotePage{
			{Index: 1, Kind: douyin.NotePageImage, URI: "uri_1"},
			{Index: 2, Kind: douyin.NotePageImage, URI: "uri_2"},
			{Index: 3, Kind: douyin.NotePageImage, URI: "uri_3"},
			{Index: 4, Kind: douyin.NotePageImage, URI: "uri_4"},
		},
	}
	if dec := b.inspectDouyinCachedWorkDeferred(dyAdded, dyLocal, QueueOriginFullCache, "", ""); dec.action != inspectEnqueue {
		t.Fatalf("Douyin pure addition at std = %v, want inspectEnqueue", dec.action)
	}

	// 2. Weibo pure deletion -> no conflict.
	wbLocal := library.ItemMetadata{
		ItemKey: "weibo:dynamic:4900102", Site: "weibo", Kind: "dynamic", ID: "dynamic:4900102",
		Status: "complete", Text: "微博图集", CacheStandardVersion: library.WeiboCacheStandardVersion,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Width: 1080, Height: 1440},
			{Role: "image", Path: "images/02.jpg", Width: 1080, Height: 1440},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "pic1", Image: "images/01.jpg", Width: 1080, Height: 1440},
			{Index: 2, Kind: "image", MediaID: "pic2", Image: "images/02.jpg", Width: 1080, Height: 1440},
		},
	}
	wbDeleted := weibo.Post{
		Mid: "4900102", Text: "微博图集", EditCount: 1,
		Images: []weibo.ImageAsset{
			{PicID: "pic2", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic2.jpg", Width: 1080, Height: 1440},
		},
	}
	if dec := b.inspectWeiboCachedPostDeferred(wbDeleted, wbLocal, QueueOriginFullCache); dec.action == inspectConflict {
		t.Fatalf("Weibo pure deletion triggered conflict: %+v", dec.conflict)
	}

	// 3. Bilibili dynamic pure deletion -> no conflict; pure addition at std -> inspectEnqueue.
	biliLocal := library.ItemMetadata{
		ItemKey: "bilibili:dynamic:8800102", Site: "bilibili", Kind: "dynamic", ID: "dynamic:8800102",
		Status: "complete", Title: "B站动态", Text: "B站动态",
		CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Source: "https://i0.hdslb.com/bfs/new_dyn/1.jpg"},
			{Role: "image", Path: "images/02.jpg", Source: "https://i0.hdslb.com/bfs/new_dyn/2.jpg"},
		},
	}
	biliDeleted := bilibili.DynamicItem{
		ID: "8800102", Title: "B站动态", Text: "B站动态",
		Images: []bilibili.DynamicMedia{{URL: "https://i0.hdslb.com/bfs/new_dyn/2.jpg"}},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(biliDeleted, biliLocal, QueueOriginFullCache); dec.action == inspectConflict {
		t.Fatalf("Bilibili dynamic pure deletion triggered conflict: %+v", dec.conflict)
	}
	biliAdded := bilibili.DynamicItem{
		ID: "8800102", Title: "B站动态", Text: "B站动态",
		Images: []bilibili.DynamicMedia{
			{URL: "https://i0.hdslb.com/bfs/new_dyn/1.jpg"},
			{URL: "https://i0.hdslb.com/bfs/new_dyn/2.jpg"},
			{URL: "https://i0.hdslb.com/bfs/new_dyn/3.jpg"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(biliAdded, biliLocal, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("Bilibili dynamic pure addition at std = %v, want inspectEnqueue", dec.action)
	}

	// 4. X pure deletion -> no conflict; pure addition at std -> inspectEnqueue.
	xLocal := library.ItemMetadata{
		ItemKey: "x:dynamic:19100102", Site: "x", Kind: "dynamic", ID: "dynamic:19100102",
		Status: "complete", Text: "X 图集", CacheStandardVersion: library.XCacheStandardVersion,
		AssetIDs: []string{"3_a", "3_b", "3_c"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg"},
			{Role: "image", Path: "images/02.jpg"},
			{Role: "image", Path: "images/03.jpg"},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "3_a", Image: "images/01.jpg"},
			{Index: 2, Kind: "image", MediaID: "3_b", Image: "images/02.jpg"},
			{Index: 3, Kind: "image", MediaID: "3_c", Image: "images/03.jpg"},
		},
	}
	xDeleted := x.Post{
		ID: "19100102", Text: "X 图集",
		Media: []x.MediaItem{
			{Index: 1, Kind: x.MediaKindPhoto, MediaKey: "3_a", ImageURL: "https://pbs.twimg.com/media/a.jpg"},
			{Index: 2, Kind: x.MediaKindPhoto, MediaKey: "3_c", ImageURL: "https://pbs.twimg.com/media/c.jpg"},
		},
	}
	if dec := b.inspectXCachedPostDeferred(xDeleted, xLocal, QueueOriginFullCache); dec.action == inspectConflict {
		t.Fatalf("X pure deletion triggered conflict: %+v", dec.conflict)
	}
	xAdded := x.Post{
		ID: "19100102", Text: "X 图集",
		Media: []x.MediaItem{
			{Index: 1, Kind: x.MediaKindPhoto, MediaKey: "3_a", ImageURL: "https://pbs.twimg.com/media/a.jpg"},
			{Index: 2, Kind: x.MediaKindPhoto, MediaKey: "3_b", ImageURL: "https://pbs.twimg.com/media/b.jpg"},
			{Index: 3, Kind: x.MediaKindPhoto, MediaKey: "3_c", ImageURL: "https://pbs.twimg.com/media/c.jpg"},
			{Index: 4, Kind: x.MediaKindPhoto, MediaKey: "3_d", ImageURL: "https://pbs.twimg.com/media/d.jpg"},
		},
	}
	if dec := b.inspectXCachedPostDeferred(xAdded, xLocal, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("X pure addition at std = %v, want inspectEnqueue", dec.action)
	}
}

func TestInspectCacheConflictDiffLiveSummaryRefreshAndDEC102AutoResolve(t *testing.T) {
	t.Parallel()
	probedCIDs := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试登录用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/player/wbi/playurl":
			probedCIDs[r.URL.Query().Get("cid")]++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality":    80,
					"timelength": 60000,
					"dash": map[string]any{
						"duration": 60,
						"video": []map[string]any{
							{"id": 80, "baseUrl": "https://upos-test.bilivideo.com/v80.m4s", "bandwidth": 2000000, "width": 1920, "height": 1080, "codecs": "avc1.640028", "codecid": 7},
						},
						"audio": []map[string]any{
							{"id": 30280, "baseUrl": "https://upos-test.bilivideo.com/a30280.m4s", "bandwidth": 192000, "codecs": "mp4a.40.2"},
						},
					},
				},
			})
		case "/x/web-interface/wbi/view":
			bvid := r.URL.Query().Get("bvid")
			var pages []map[string]any
			switch bvid {
			case "BV1DEC102SAME":
				pages = []map[string]any{
					{"cid": 101, "page": 1, "part": "P1", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
					{"cid": 102, "page": 2, "part": "P2", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
				}
			case "BV1DEC102DEL":
				pages = []map[string]any{
					{"cid": 101, "page": 1, "part": "P1", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
					{"cid": 103, "page": 2, "part": "P3", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
				}
			case "BV1DEC102REORD":
				pages = []map[string]any{
					{"cid": 102, "page": 1, "part": "P2", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
					{"cid": 101, "page": 2, "part": "P1", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
				}
			case "BV1DEC102ADD":
				pages = []map[string]any{
					{"cid": 101, "page": 1, "part": "P1", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
					{"cid": 102, "page": 2, "part": "P2", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
					{"cid": 103, "page": 3, "part": "P3", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
				}
			default:
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      3001,
					"title":    "合成合集标题",
					"desc":     "合成合集简介",
					"pic":      "https://i0.hdslb.com/bfs/archive/dec102.jpg",
					"duration": 120,
					"pubdate":  1700000100,
					"owner":    map[string]any{"mid": 20001, "name": "UP_DEC102"},
					"pages":    pages,
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	b := newDiffTestBackend(t, srv.URL)
	if _, err := b.ImportCookie(context.Background(), "SESSDATA=synth_dec102; bili_jct=csrf_dec102; DedeUserID=778899", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	seedVideo := func(bvid string, cids []int64, staleRemoteSummary string) (library.ItemMetadata, cacheConflictRecord) {
		t.Helper()
		dir := filepath.Join(b.lib.CacheDir(), "bilibili", "20001", "videos", bvid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		var parts []library.VideoPartRecord
		var media []library.MediaFile
		for idx, cid := range cids {
			fn := fmt.Sprintf("P%02d.mp4", idx+1)
			if err := os.WriteFile(filepath.Join(dir, fn), []byte("synth-mp4"), 0o600); err != nil {
				t.Fatal(err)
			}
			parts = append(parts, library.VideoPartRecord{
				Page: idx + 1, CID: cid, Title: fmt.Sprintf("P%d", idx+1), Duration: 60, File: fn,
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P", Codecs: "avc1"},
			})
			media = append(media, library.MediaFile{Role: "video", Path: fn, Bytes: 9})
		}
		saved, err := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "video", ID: "video:" + bvid,
			ItemKey: "bilibili:video:" + bvid, RawID: bvid,
			Title: "合成合集标题", Desc: "合成合集简介", Status: "complete",
			Author: library.ItemAuthor{Site: "bilibili", UID: "20001", Name: "UP_DEC102"},
			Parts:  parts, Media: media,
		})
		if err != nil {
			t.Fatalf("SaveItem(%s): %v", bvid, err)
		}
		rec, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
			ItemKey: saved.ItemKey, Site: "bilibili", Kind: "video", TargetID: bvid,
			Title: saved.Title, ReasonKind: ConflictReasonParts,
			LocalSummary: fmt.Sprintf("共 %d P", len(cids)), RemoteSummary: staleRemoteSummary,
			RemoteFingerprint: "fp_" + bvid, State: ConflictStatePending,
		})
		if err != nil {
			t.Fatalf("recordOrUpdate(%s): %v", bvid, err)
		}
		if _, err := b.db.Exec(`INSERT INTO download_tasks (task_id, site, kind, source, target_id, cid, page, title, status, error_kind, error_message, item_key, created_at, updated_at)
			VALUES (?, 'bilibili', 'video', 'manual', ?, 0, 1, '冲突任务', 'failed', 'conflict', '冲突', ?, '2026-12-01T00:00:00Z', '2026-12-01T00:00:00Z')`,
			"dl_"+bvid, bvid, saved.ItemKey); err != nil {
			t.Fatalf("seed task(%s): %v", bvid, err)
		}
		return saved, rec
	}

	// Case 1: Identical live media -> refreshes stale Remote.Summary, auto-resolves & cleans failed [conflict] task.
	_, recSame := seedVideo("BV1DEC102SAME", []int64{101, 102}, "旧误报摘要：共 1 P")
	diffSame, err := b.InspectCacheConflictDiff(context.Background(), recSame.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(SAME): %v", err)
	}
	if !diffSame.AutoResolved || diffSame.AutoResolvedMessage == "" {
		t.Fatalf("expected identical live diff to auto-resolve with message, got %+v", diffSame)
	}
	if !strings.Contains(diffSame.Remote.Summary, "2 P") {
		t.Fatalf("expected refreshed Remote.Summary containing 2 P, got %q", diffSame.Remote.Summary)
	}
	if _, ok, _ := b.dl.GetTask("dl_BV1DEC102SAME"); ok {
		t.Fatal("expected matching failed [conflict] task cleaned after live identical auto-resolve")
	}

	// Case 2: Pure deletion in order (local [101,102,103], remote [101,103]) -> auto-resolves & cleans task.
	metaDel, recDel := seedVideo("BV1DEC102DEL", []int64{101, 102, 103}, "旧摘要：源站分 P 减少为 2 P")
	diffDel, err := b.InspectCacheConflictDiff(context.Background(), recDel.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(DEL): %v", err)
	}
	if !diffDel.AutoResolved || !strings.Contains(diffDel.AutoResolvedMessage, "保留本地") {
		t.Fatalf("expected pure-deletion live diff to auto-resolve with retention message, got auto=%v msg=%q", diffDel.AutoResolved, diffDel.AutoResolvedMessage)
	}
	if _, ok, _ := b.dl.GetTask("dl_BV1DEC102DEL"); ok {
		t.Fatal("expected matching failed [conflict] task cleaned after live pure-deletion auto-resolve")
	}

	// Case 3: Reordered CIDs (local [101,102], remote [102,101]) -> MUST NOT auto-resolve!
	_, recReord := seedVideo("BV1DEC102REORD", []int64{101, 102}, "源站分 P 顺序变更")
	diffReord, err := b.InspectCacheConflictDiff(context.Background(), recReord.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(REORD): %v", err)
	}
	if diffReord.AutoResolved {
		t.Fatalf("reordered CIDs must NOT auto-resolve, got %+v", diffReord)
	}
	if _, ok, _ := b.dl.GetTask("dl_BV1DEC102REORD"); !ok {
		t.Fatal("unresolved reorder conflict must keep its conflict task")
	}

	// Case 4: probeBilibiliCachedVideo DEC-102 check (pure deletion = no conflict & skips removed CID 102, pure addition = enqueue new P3, reorder = conflict).
	enqDel, err := b.probeBilibiliCachedVideo(context.Background(), bilibili.UserVideoItem{BVID: "BV1DEC102DEL", Title: "合成合集标题", Description: "合成合集简介"}, metaDel, QueueOriginFullCache, 0)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(pure deletion): %v", err)
	}
	if len(enqDel.taskIDs) != 0 {
		// Cover/extras supplement task is fine, but NO conflict must be recorded.
		for _, c := range mustListConflicts(t, b) {
			if c.TargetID == "BV1DEC102DEL" {
				t.Fatalf("probeBilibiliCachedVideo(pure deletion) recorded conflict: %+v", c)
			}
		}
	}
	if probedCIDs["102"] != 0 {
		t.Fatalf("author-deleted CID 102 must NOT be probed via PlayURL, got %d calls", probedCIDs["102"])
	}
	metaAdd, _ := seedVideo("BV1DEC102ADD", []int64{101, 102}, "unused")
	enqAdd, err := b.probeBilibiliCachedVideo(context.Background(), bilibili.UserVideoItem{BVID: "BV1DEC102ADD", Title: "合成合集标题", Description: "合成合集简介"}, metaAdd, QueueOriginFullCache, 0)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(pure addition): %v", err)
	}
	if len(enqAdd.taskIDs) != 1 {
		t.Fatalf("probeBilibiliCachedVideo(pure addition) taskIDs = %v, want 1 enqueued task for newly added P3", enqAdd.taskIDs)
	}
	// Dismiss pre-seeded reorder conflict (which had dummy fp), then verify probeBilibiliCachedVideo records a conflict on reorder!
	if err := b.ResolveCacheConflict(context.Background(), recReord.ID, ConflictKeepLocal); err != nil {
		t.Fatalf("ResolveCacheConflict(recReord): %v", err)
	}
	metaReord, _, _ := b.lib.GetItem("bilibili:video:BV1DEC102REORD")
	enqReord, err := b.probeBilibiliCachedVideo(context.Background(), bilibili.UserVideoItem{BVID: "BV1DEC102REORD", Title: "合成合集标题", Description: "合成合集简介"}, metaReord, QueueOriginFullCache, 0)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(reorder): %v", err)
	}
	if !enqReord.probedNoTask {
		t.Fatalf("probeBilibiliCachedVideo(reorder) expected probedNoTask=true, got %+v", enqReord)
	}
	foundReordConflict := false
	for _, c := range mustListConflicts(t, b) {
		if c.TargetID == "BV1DEC102REORD" && c.State == ConflictStatePending {
			foundReordConflict = true
		}
	}
	if !foundReordConflict {
		t.Fatal("probeBilibiliCachedVideo(reorder) expected pending conflict recorded")
	}
}

func mustListConflicts(t *testing.T, b *Backend) []CacheConflictDTO {
	t.Helper()
	confs, err := b.ListCacheConflicts()
	if err != nil {
		t.Fatalf("ListCacheConflicts: %v", err)
	}
	return confs
}

func TestConflictDiffHelpersOrderAndSummary(t *testing.T) {
	t.Parallel()
	loc := []ConflictMediaSideDTO{
		{Kind: "image", MediaID: "m1"},
		{Kind: "image", MediaID: "m2"},
		{Kind: "image", MediaID: "m3"},
	}
	// Pure deletion in order: safe.
	remDel := []ConflictMediaSideDTO{
		{Kind: "image", MediaID: "m1"},
		{Kind: "image", MediaID: "m3"},
	}
	pairsDel := alignConflictMediaPairs(loc, remDel)
	if !isPureDeletionMediaPairs(pairsDel) || !conflictMediaPreservesOrder(loc, remDel, true) {
		t.Fatalf("expected pure deletion safe: pairs=%+v", pairsDel)
	}
	// Reordered subset: MUST NOT be treated as pure deletion.
	remReordered := []ConflictMediaSideDTO{
		{Kind: "image", MediaID: "m3"},
		{Kind: "image", MediaID: "m1"},
	}
	if conflictMediaPreservesOrder(loc, remReordered, true) {
		t.Fatal("reordered subset must NOT pass conflictMediaPreservesOrder")
	}
	// Live summary formatting replaces stale count summary.
	gotSum := summarizeLiveRemoteMedia(cacheConflictRecord{Site: "x", Kind: "dynamic"}, []ConflictMediaSideDTO{
		{Kind: "image"}, {Kind: "image"}, {Kind: "image"}, {Kind: "image"},
	})
	if !strings.Contains(gotSum, "4 项媒体") || !strings.Contains(gotSum, "4 张图片") {
		t.Fatalf("summarizeLiveRemoteMedia = %q, want 4 images summary", gotSum)
	}
	// Identity-less media MUST NOT pass strict live auto-resolve order check.
	if conflictMediaPreservesOrder(
		[]ConflictMediaSideDTO{{Kind: "image"}},
		[]ConflictMediaSideDTO{{Kind: "image"}},
		true,
	) {
		t.Fatal("identity-less media must NOT pass conflictMediaPreservesOrder with requireIdentity=true")
	}
}

func TestXUnstitchedThreadFocalSingleVideoNoFalseConflict(t *testing.T) {
	t.Parallel()
	b := newDiffTestBackend(t, "")
	dir := filepath.Join(b.lib.CacheDir(), "x", "990002", "posts", "17400011")
	if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"images/01.mp4", "images/02.jpg"} {
		if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(rel)), []byte("synth-media"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	saved, err := b.lib.SaveItem(dir, library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "dynamic:17400011", Status: "complete",
		Title: "单视频首条串帖", Desc: "单视频首条串帖\n\n续条附图", Text: "单视频首条串帖\n\n续条附图",
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "990002", UniqueID: "synth_x_vid", Name: "合成作者"},
		AssetIDs:             []string{"7_focal_vid", "3_reply_img"},
		Media: []library.MediaFile{
			{Role: "video", Path: "images/01.mp4", Bytes: 11},
			{Role: "image", Path: "images/02.jpg", Bytes: 11},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "video", MediaID: "7_focal_vid", Video: "images/01.mp4", Duration: 10},
			{Index: 2, Kind: "image", MediaID: "3_reply_img", Image: "images/02.jpg"},
		},
		Thread: []library.ItemThreadPart{
			{ID: "17400011", Text: "单视频首条串帖", MediaIndexes: []int{1}},
			{ID: "17400012", Text: "续条附图", MediaIndexes: []int{2}},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem: %v", err)
	}
	// UserTweets omits SelfThreadID & Thread, returning focal single MP4 video -> MUST NOT conflict!
	listSame := x.Post{
		ID: "17400011", Text: "单视频首条串帖", SelfThreadID: "",
		Media: []x.MediaItem{
			{Index: 1, Kind: x.MediaKindVideo, MediaKey: "7_focal_vid", VideoURL: "https://video.twimg.com/ext_tw_video/1/pu/vid/720x1280/a.mp4", DurationSec: 10},
		},
	}
	if dec := b.inspectXCachedPostDeferred(listSame, saved, QueueOriginFullCache); dec.action == inspectConflict {
		t.Fatalf("unstitched single-video focal X thread triggered false conflict: %+v", dec.conflict)
	}
	// Replaced focal video MediaKey -> MUST STILL conflict!
	listReplaced := listSame
	listReplaced.Media = []x.MediaItem{
		{Index: 1, Kind: x.MediaKindVideo, MediaKey: "7_other_vid", VideoURL: "https://video.twimg.com/ext_tw_video/2/pu/vid/720x1280/b.mp4", DurationSec: 10},
	}
	if dec := b.inspectXCachedPostDeferred(listReplaced, saved, QueueOriginFullCache); dec.action != inspectConflict {
		t.Fatalf("replaced focal video in X thread = %v, want inspectConflict", dec.action)
	}
}

func TestInspectCacheConflictDiffGuardsReorderIdentityLessAndDouyinMusic(t *testing.T) {
	t.Parallel()
	// 1. Bilibili dynamic reordered images [A, B] -> [B, A] MUST NOT auto-resolve!
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试登录用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/polymer/web-dynamic/v1/detail":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"item": map[string]any{
						"id_str": "88009911",
						"type":   "DYNAMIC_TYPE_DRAW",
						"modules": map[string]any{
							"module_author": map[string]any{"mid": 20001, "name": "UP_Reord", "pub_ts": 1700000100},
							"module_dynamic": map[string]any{
								"desc": map[string]any{"text": "重排测试动态"},
								"major": map[string]any{
									"type": "MAJOR_TYPE_DRAW",
									"draw": map[string]any{
										"items": []map[string]any{
											{"src": "https://i0.hdslb.com/bfs/new_dyn/img_b.jpg", "width": 800, "height": 600},
											{"src": "https://i0.hdslb.com/bfs/new_dyn/img_a.jpg", "width": 800, "height": 600},
										},
									},
								},
							},
						},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	b := newDiffTestBackend(t, biliSrv.URL)
	if _, err := b.ImportCookie(context.Background(), "SESSDATA=synth_dyn_reord; bili_jct=csrf; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}
	dynDir := filepath.Join(b.lib.CacheDir(), "bilibili", "20001", "dynamics", "88009911")
	if err := os.MkdirAll(filepath.Join(dynDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"images/01.jpg", "images/02.jpg"} {
		if err := os.WriteFile(filepath.Join(dynDir, filepath.FromSlash(rel)), []byte("img"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.lib.SaveItem(dynDir, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "dynamic:88009911", Status: "complete",
		Title: "重排测试动态", Text: "重排测试动态",
		Author: library.ItemAuthor{Site: "bilibili", Mid: 20001, Name: "UP_Reord"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Width: 800, Height: 600, Source: "https://i0.hdslb.com/bfs/new_dyn/img_a.jpg"},
			{Role: "image", Path: "images/02.jpg", Width: 800, Height: 600, Source: "https://i0.hdslb.com/bfs/new_dyn/img_b.jpg"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	recDyn, _, err := b.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: "bilibili:dynamic:88009911", Site: "bilibili", Kind: "dynamic", TargetID: "88009911",
		ReasonKind: ConflictReasonMedia, LocalSummary: "2 张图片", RemoteSummary: "配图顺序变更",
		RemoteFingerprint: "fp_dyn_reord", State: ConflictStatePending,
	})
	if err != nil {
		t.Fatal(err)
	}
	diffDyn, err := b.InspectCacheConflictDiff(context.Background(), recDyn.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(dyn reorder): %v", err)
	}
	if diffDyn.AutoResolved {
		t.Fatalf("Bilibili dynamic image reorder MUST NOT auto-resolve, got %+v", diffDyn)
	}

	// 2. extractLocalDiffMedia falls back to meta.AssetIDs when NotePages[].MediaID is empty.
	extracted := extractLocalDiffMedia(library.ItemMetadata{
		ItemKey:  "weibo:dynamic:500001",
		AssetIDs: []string{"pic_asset_1"},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 800, Height: 600},
		},
	})
	if len(extracted) != 1 || extracted[0].MediaID != "pic_asset_1" {
		t.Fatalf("extractLocalDiffMedia did not fall back to AssetIDs: %+v", extracted)
	}

	// 3. Weibo mixed post pure-deleted to single video with LegacyFallback at current std does NOT endlessly enqueue.
	wbMixLocal := library.ItemMetadata{
		ItemKey: "weibo:dynamic:4900999", Site: "weibo", Kind: "dynamic", ID: "dynamic:4900999",
		Status: "complete", Text: "混排转单视频", CacheStandardVersion: library.WeiboCacheStandardVersion,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg"},
			{Role: "video", Path: "images/02.mp4"},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "pic_del", Image: "images/01.jpg"},
			{Index: 2, Kind: "video", MediaID: "1034:500999", Video: "images/02.mp4", Duration: 20, VideoInfo: &library.DouyinVideoInfo{File: "images/02.mp4", MediaID: "1034:500999", Width: 1920, Height: 1080}},
		},
	}
	wbSingleLegacy := weibo.Post{
		Mid: "4900999", Text: "混排转单视频",
		Video: &weibo.VideoAsset{
			ObjectID: "1034:500999", DurationSec: 20, LegacyFallback: true, TVComponentChecked: false,
			Selected: &weibo.VideoStream{URL: "https://f.video.weibocdn.com/legacy.mp4", Width: 1280, Height: 720},
		},
	}
	if dec := b.inspectWeiboCachedPostDeferred(wbSingleLegacy, wbMixLocal, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("Weibo pure-deleted LegacyFallback single video at std = %v, want inspectSkipNoOp", dec.action)
	}

	// 4. Bilibili Gate A ignores shorter remote duration when local already retained author-removed parts within 7d cooldown.
	biliCooldownMeta := library.ItemMetadata{
		ItemKey: "bilibili:video:BV1COOL102", Site: "bilibili", Kind: "video", ID: "video:BV1COOL102",
		Title: "合集", Desc: "简介", Status: "complete", Duration: 180, RemotePartCount: 2,
		CacheStandardVersion:     library.BilibiliVideoStandardVersion,
		RecheckedStandardVersion: library.BilibiliVideoStandardVersion,
		RecheckedAt:              time.Now().UTC().Format(time.RFC3339),
		Parts: []library.VideoPartRecord{
			{Page: 1, CID: 101, Duration: 60, File: "P01.mp4", ChaptersChecked: true, DanmakuState: "saved", SubtitleState: "saved", SubtitleIncludesAI: true},
			{Page: 2, CID: 102, Duration: 60, File: "P02.mp4", ChaptersChecked: true, DanmakuState: "saved", SubtitleState: "saved", SubtitleIncludesAI: true},
			{Page: 3, CID: 103, Duration: 60, File: "P03.mp4", ChaptersChecked: true, DanmakuState: "saved", SubtitleState: "saved", SubtitleIncludesAI: true},
		},
	}
	if dec := b.inspectBilibiliCachedVideo(bilibili.UserVideoItem{BVID: "BV1COOL102", Title: "合集", Description: "简介", DurationSec: 120}, biliCooldownMeta, QueueOriginFullCache, 0); dec.action != inspectSkipNoOp {
		t.Fatalf("Gate A bypassed 7d cooldown for retained author-removed Bilibili parts: got %v, want inspectSkipNoOp", dec.action)
	}

	// 5. Douyin note with identical images but changed Music.ID MUST NOT auto-resolve during live diff!
	dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			_, _ = fmt.Fprint(w, `{"status_code":0,"user":{"uid":"1001","sec_uid":"MS4wLjABAAAA_synth_dy_self_dec102","nickname":"抖音登录号"}}`)
		case "/aweme/v1/web/aweme/detail/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 0,
				"aweme_detail": map[string]any{
					"aweme_id":    "7390001122",
					"aweme_type":  68,
					"desc":        "配乐变更测试",
					"create_time": 1700000100,
					"author":      map[string]any{"uid": "2002", "sec_uid": "MS4wLjABAAAA_synth_dy_auth_dec102", "nickname": "抖音博主"},
					"music":       map[string]any{"id_str": "music_v2_new", "title": "新配乐"},
					"images": []map[string]any{
						{"uri": "uri_img_1", "width": 1080, "height": 1440, "url_list": []string{"https://p3-sign.douyinpic.com/uri_img_1.jpeg"}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer dySrv.Close()

	bDy, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf: dySrv.URL + "/aweme/v1/web/user/profile/self/",
				AwemeDetail: dySrv.URL + "/aweme/v1/web/aweme/detail/",
			},
			MinInterval: -1, JitterMax: -1, AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer bDy.Close()
	if _, err := bDy.LoginWithCookie(context.Background(), "douyin", "sessionid=synth_dy_music; ttwid=t1", ""); err != nil {
		t.Fatal(err)
	}
	dyDir := filepath.Join(bDy.lib.CacheDir(), "douyin", "MS4wLjABAAAA_dy_auth", "works", "7390001122")
	if err := os.MkdirAll(filepath.Join(dyDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dyDir, "images", "01.jpg"), []byte("img"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := bDy.lib.SaveItem(dyDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "dynamic", ID: "dynamic:7390001122", Status: "complete",
		Title: "配乐变更测试", Desc: "配乐变更测试",
		Author: library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_dy_auth", Name: "抖音博主"},
		Music:  &library.MusicInfo{ID: "music_v1_old", Title: "旧配乐"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Width: 1080, Height: 1440}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "uri_img_1", Image: "images/01.jpg", Width: 1080, Height: 1440},
		},
	}); err != nil {
		t.Fatal(err)
	}
	recDy, _, err := bDy.conflicts.recordOrUpdate(cacheConflictRecord{
		ItemKey: "douyin:dynamic:7390001122", Site: "douyin", Kind: "dynamic", TargetID: "7390001122",
		ReasonKind: ConflictReasonMedia, LocalSummary: "1 张图片", RemoteSummary: "图集配乐已更换",
		RemoteFingerprint: "fp_dy_music_chg", State: ConflictStatePending,
	})
	if err != nil {
		t.Fatal(err)
	}
	diffDy, err := bDy.InspectCacheConflictDiff(context.Background(), recDy.ID)
	if err != nil {
		t.Fatalf("InspectCacheConflictDiff(douyin music changed): %v", err)
	}
	if diffDy.AutoResolved {
		t.Fatalf("Douyin music replacement conflict MUST NOT auto-resolve, got %+v", diffDy)
	}
}
