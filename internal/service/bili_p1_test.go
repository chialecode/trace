package service

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site/bilibili"
)

func TestUserVideosPageOptionsAndCacheQueueSkipsUpowerAndBlocked(t *testing.T) {
	t.Parallel()
	var seenOrder, seenKeyword, seenTID string
	var playurlCalls atomic.Int32
	var dynDetailCalls atomic.Int32

	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"isLogin": true, "mid": 778899, "uname": "测试账号",
				"wbi_img": map[string]any{
					"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
					"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
				},
			},
		})
	})
	mux.HandleFunc("/x/space/wbi/arc/search", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		seenOrder = q.Get("order")
		seenKeyword = q.Get("keyword")
		seenTID = q.Get("tid")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"list": map[string]any{
					"tlist": map[string]any{
						"36":  map[string]any{"tid": 36, "name": "知识", "count": 5},
						"188": map[string]any{"tid": 188, "name": "科技", "count": 12},
					},
					"vlist": []map[string]any{
						{"bvid": "BV1upLock1111", "aid": 11, "title": "充电专属测试", "play": 100, "length": "02:00", "created": 1700000200},
					},
				},
				"page": map[string]any{"pn": 1, "ps": 30, "count": 1},
			},
		})
	})
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":                r.URL.Query().Get("bvid"),
				"aid":                 11,
				"title":               "充电专属测试",
				"is_upower_exclusive": true,
				"is_upower_play":      false,
				"owner":               map[string]any{"mid": 888, "name": "Creator888"},
				"pages":               []map[string]any{{"cid": 1101, "page": 1, "part": "P1", "duration": 60}},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		playurlCalls.Add(1)
		t.Errorf("unexpected playurl call in cache queue for locked upower video")
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("/x/polymer/web-dynamic/v1/detail", func(w http.ResponseWriter, r *http.Request) {
		dynDetailCalls.Add(1)
		t.Errorf("unexpected dynamic detail call in cache queue for blocked onlyfans dynamic")
		w.WriteHeader(http.StatusForbidden)
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	clock := newFakeQueueClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	tmp := t.TempDir()
	loc, err := appdirs.ResolveWithOptions(appdirs.Options{
		Channel:   "dev",
		ForceMode: "portable",
		DataDir:   filepath.Join(tmp, "trace-data"),
		CacheDir:  filepath.Join(tmp, "trace-cache"),
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: srv.URL, PassportBase: srv.URL, WWWBase: srv.URL,
				SpaceBase: srv.URL, DynamicBase: srv.URL, LiveAPIBase: srv.URL, LiveWebBase: srv.URL,
			},
			PacingInterval: time.Millisecond,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if _, err := b.ImportCookie(context.Background(), "SESSDATA=s; bili_jct=j; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	// 1. UserVideosPage forwards order/keyword/tid and returns sorted Zones.
	page, err := b.UserVideosPage(ctx, 888, 1, UserVideosPageOptions{
		Order:   "stow",
		Keyword: "实战",
		TID:     36,
	})
	if err != nil {
		t.Fatalf("UserVideosPage: %v", err)
	}
	if seenOrder != "stow" || seenKeyword != "实战" || seenTID != "36" {
		t.Fatalf("unexpected query params: order=%q keyword=%q tid=%q", seenOrder, seenKeyword, seenTID)
	}
	if len(page.Zones) != 2 || page.Zones[0].TID != 188 || page.Zones[1].TID != 36 {
		t.Fatalf("expected zones sorted count desc (188 then 36), got %+v", page.Zones)
	}

	// 2. Slow cache queue skips locked upower video cleanly (0 playurl calls, probedNoTask).
	vidCand := b.videoItemQueueCandidate(bilibili.UserVideoItem{BVID: "BV1upLock1111", Title: "充电专属测试"}, 888)
	enq, err := vidCand.enqueue(ctx)
	if err != nil {
		t.Fatalf("videoItemQueueCandidate enqueue should cleanly skip locked upower without error, got %v", err)
	}
	if !enq.probedNoTask || len(enq.taskIDs) != 0 {
		t.Fatalf("expected probedNoTask=true and 0 tasks for locked upower video, got %+v", enq)
	}
	if playurlCalls.Load() != 0 {
		t.Fatalf("expected 0 playurl calls, got %d", playurlCalls.Load())
	}

	// 3. Slow cache queue marks blocked onlyfans dynamic uncacheable (0 detail requests).
	dynCand := b.dynamicQueueCandidate(bilibili.DynamicItem{
		ID:          "888999",
		IsOnlyFans:  true,
		Blocked:     true,
		BlockedHint: "成为充电会员后查看",
	})
	if !dynCand.uncacheable {
		t.Fatalf("expected blocked onlyfans dynamic to be marked uncacheable in cache queue")
	}
	if dynDetailCalls.Load() != 0 {
		t.Fatalf("expected 0 dynamic detail calls, got %d", dynDetailCalls.Load())
	}
}

func TestBilibiliCommonCardDynamicCachesCompleteEndToEnd(t *testing.T) {
	t.Parallel()

	var pngBuf bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, color.RGBA{R: 0x33, G: 0x88, B: 0xee, A: 0xff})
		}
	}
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	synthPNG := pngBuf.Bytes()

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"isLogin": true, "mid": 778899, "uname": "测试账号",
				"wbi_img": map[string]any{
					"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
					"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
				},
			},
		})
	})
	mux.HandleFunc("/x/polymer/web-dynamic/v1/detail", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		var item map[string]any
		switch id {
		case "990000000001":
			item = map[string]any{
				"id_str": id,
				"type":   "DYNAMIC_TYPE_COMMON_SQUARE",
				"modules": map[string]any{
					"module_author": map[string]any{"mid": 888, "name": "Creator888", "pub_ts": 1700001000},
					"module_dynamic": map[string]any{
						"desc": map[string]any{"text": "新装扮卡片动态正文"},
						"major": map[string]any{
							"type": "MAJOR_TYPE_COMMON",
							"common": map[string]any{
								"title":    "合成装扮套装",
								"desc":     "合成装扮说明",
								"cover":    srvURL + "/media/card_cover.png@100w.webp",
								"jump_url": "//www.bilibili.com/h5/mall/suit/detail?id=99001",
								"badge":    map[string]any{"text": "装扮"},
							},
						},
					},
				},
			}
		case "990000000002":
			item = map[string]any{
				"id_str": id,
				"type":   "DYNAMIC_TYPE_COMMON_VERTICAL",
				"modules": map[string]any{
					"module_author": map[string]any{"mid": 888, "name": "Creator888", "pub_ts": 1700001100},
					"module_dynamic": map[string]any{
						"desc": map[string]any{"text": "竖版活动卡片正文"},
						"major": map[string]any{
							"type": "MAJOR_TYPE_COMMON",
							"common": map[string]any{
								"title":    "合成活动卡片",
								"desc":     "合成活动说明",
								"cover":    srvURL + "/media/card_cover.png",
								"jump_url": "https://www.bilibili.com/blackboard/activity-synth.html",
								"badge":    map[string]any{"text": "活动"},
							},
						},
					},
				},
			}
		case "990000000003":
			item = map[string]any{
				"id_str": id,
				"type":   "DYNAMIC_TYPE_COMMON_SQUARE",
				"modules": map[string]any{
					"module_author": map[string]any{"mid": 888, "name": "Creator888", "pub_ts": 1700001200},
					"module_dynamic": map[string]any{
						"desc":  map[string]any{"text": "缺少卡片载荷的动态"},
						"major": map[string]any{"type": "MAJOR_TYPE_COMMON"},
					},
				},
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{"item": item},
		})
	})
	mux.HandleFunc("/media/card_cover.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		http.ServeContent(w, r, "card_cover.png", time.Unix(0, 0), bytes.NewReader(synthPNG))
	})

	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	srvURL = srv.URL

	tmp := t.TempDir()
	loc, err := appdirs.ResolveWithOptions(appdirs.Options{
		Channel:   "dev",
		ForceMode: "portable",
		DataDir:   filepath.Join(tmp, "trace-data"),
		CacheDir:  filepath.Join(tmp, "trace-cache"),
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: srv.URL, PassportBase: srv.URL, WWWBase: srv.URL,
				SpaceBase: srv.URL, DynamicBase: srv.URL, LiveAPIBase: srv.URL, LiveWebBase: srv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	seedBiliLogin(t, b)

	// 1. Real bilibili.Client.DynamicDetail -> download.Manager caches COMMON_SQUARE as complete.
	sqTask, err := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
		DynamicID: "990000000001",
		Source:    "manual",
	})
	if err != nil {
		t.Fatalf("EnqueueDynamicCache COMMON_SQUARE: %v", err)
	}
	if err := b.dl.WaitTasks(ctx, sqTask.TaskID); err != nil {
		t.Fatalf("WaitTasks COMMON_SQUARE: %v", err)
	}
	gotSqTask, ok, err := b.dl.GetTask(sqTask.TaskID)
	if err != nil || !ok || gotSqTask.Status != "completed" {
		t.Fatalf("COMMON_SQUARE task = (%+v, ok=%v, err=%v), want completed", gotSqTask, ok, err)
	}
	sqItem, ok, err := b.lib.GetItem(library.CanonicalItemKey("bilibili", "dynamic", "990000000001"))
	if err != nil || !ok {
		t.Fatalf("GetItem COMMON_SQUARE: ok=%v err=%v", ok, err)
	}
	if sqItem.Status != "complete" || len(sqItem.Missing) != 0 {
		t.Fatalf("COMMON_SQUARE item status=%q missing=%+v, want complete with empty missing", sqItem.Status, sqItem.Missing)
	}
	if sqItem.DynamicType != "DYNAMIC_TYPE_COMMON_SQUARE" || sqItem.TypeLabel != "卡片动态" {
		t.Fatalf("COMMON_SQUARE type=%q label=%q", sqItem.DynamicType, sqItem.TypeLabel)
	}
	if sqItem.Text != "新装扮卡片动态正文" {
		t.Fatalf("COMMON_SQUARE text=%q", sqItem.Text)
	}
	if sqItem.Card == nil || sqItem.Card.Kind != "webpage" || sqItem.Card.Label != "装扮" ||
		sqItem.Card.Title != "合成装扮套装" || sqItem.Card.URL != "https://www.bilibili.com/h5/mall/suit/detail?id=99001" {
		t.Fatalf("COMMON_SQUARE card=%+v", sqItem.Card)
	}
	if len(sqItem.Links) != 1 || sqItem.Links[0].URL != "https://www.bilibili.com/h5/mall/suit/detail?id=99001" {
		t.Fatalf("COMMON_SQUARE links=%+v", sqItem.Links)
	}
	if len(sqItem.Media) != 1 || sqItem.Media[0].Path != "images/01.png" || sqItem.Media[0].Role != "image" {
		t.Fatalf("COMMON_SQUARE media=%+v, want [images/01.png]", sqItem.Media)
	}

	// 2. Real bilibili.Client.DynamicDetail -> download.Manager caches COMMON_VERTICAL as complete.
	vertTask, err := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
		DynamicID: "990000000002",
		Source:    "manual",
	})
	if err != nil {
		t.Fatalf("EnqueueDynamicCache COMMON_VERTICAL: %v", err)
	}
	if err := b.dl.WaitTasks(ctx, vertTask.TaskID); err != nil {
		t.Fatalf("WaitTasks COMMON_VERTICAL: %v", err)
	}
	gotVertTask, ok, err := b.dl.GetTask(vertTask.TaskID)
	if err != nil || !ok || gotVertTask.Status != "completed" {
		t.Fatalf("COMMON_VERTICAL task = (%+v, ok=%v, err=%v), want completed", gotVertTask, ok, err)
	}
	vertItem, ok, err := b.lib.GetItem(library.CanonicalItemKey("bilibili", "dynamic", "990000000002"))
	if err != nil || !ok || vertItem.Status != "complete" || len(vertItem.Missing) != 0 || vertItem.TypeLabel != "卡片动态" {
		t.Fatalf("COMMON_VERTICAL item = (%+v, ok=%v, err=%v)", vertItem, ok, err)
	}

	// 3. Contrast: malformed COMMON_SQUARE missing both card and cover still degrades to partial.
	badTask, err := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
		DynamicID: "990000000003",
		Source:    "manual",
	})
	if err != nil {
		t.Fatalf("EnqueueDynamicCache malformed COMMON_SQUARE: %v", err)
	}
	if err := b.dl.WaitTasks(ctx, badTask.TaskID); err != nil {
		t.Fatalf("WaitTasks malformed COMMON_SQUARE: %v", err)
	}
	gotBadTask, ok, err := b.dl.GetTask(badTask.TaskID)
	if err != nil || !ok || gotBadTask.Status != "partial" {
		t.Fatalf("malformed COMMON_SQUARE task = (%+v, ok=%v, err=%v), want partial", gotBadTask, ok, err)
	}
	badItem, ok, err := b.lib.GetItem(library.CanonicalItemKey("bilibili", "dynamic", "990000000003"))
	if err != nil || !ok {
		t.Fatalf("GetItem malformed COMMON_SQUARE: ok=%v err=%v", ok, err)
	}
	if badItem.Status != "partial" || len(badItem.Missing) != 1 || badItem.Missing[0].Item != "dynamic" ||
		badItem.Missing[0].Reason != "类型不支持 (卡片动态)" {
		t.Fatalf("malformed COMMON_SQUARE item status=%q missing=%+v, want partial with dynamic missing", badItem.Status, badItem.Missing)
	}
}
