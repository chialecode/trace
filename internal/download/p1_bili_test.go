package download

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

var syntheticJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xff, 0xd9}

func TestVideoCacheSavesViewPointsChaptersWithZeroExtraRequests(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var srvURL string
	var playerV2Calls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1ch411c7m1",
				"aid":      170101,
				"title":    "带看点章节的测试视频",
				"desc":     "chapters e2e",
				"pic":      srvURL + "/media/cover.jpg",
				"pubdate":  1700000000,
				"duration": 2,
				"owner":    map[string]any{"mid": 888, "name": "Creator888", "face": srvURL + "/media/face.jpg"},
				"pages": []map[string]any{
					{"cid": 5011, "page": 1, "part": "第一集", "duration": 2, "dimension": map[string]any{"width": 16, "height": 16}},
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
						{"id": 80, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1.42c00a", "width": 16, "height": 16, "frameRate": "30.0", "bandwidth": 500000},
					},
					"audio": []map[string]any{
						{"id": 30280, "baseUrl": srvURL + "/media/audio.m4s", "codecs": "mp4a.40.2", "bandwidth": 192000},
					},
				},
			},
		})
	})
	dmReply := testEncodeDmSegMobileReply([]testDanmakuElem{
		{ID: 1, IDStr: "1", Progress: 500, Mode: 1, Fontsize: 25, Color: 0xFFFFFF, Content: "hello"},
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(dmReply)
	})
	mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(dmReply)
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		playerV2Calls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1ch411c7m1",
				"cid":      5011,
				"subtitle": map[string]any{"subtitles": []any{}},
				"view_points": []map[string]any{
					{"type": 2, "from": 1, "to": 2, "content": "结尾总结"},
					{"type": 2, "from": 0, "to": 1, "content": "开篇引入"},
				},
			},
		})
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "video.m4s", time.Unix(0, 0), bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "audio.m4s", time.Unix(0, 0), bytes.NewReader(aBytes))
	})
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "cover.jpg", time.Unix(0, 0), bytes.NewReader(syntheticJPEG))
	})
	mux.HandleFunc("/media/face.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "face.jpg", time.Unix(0, 0), bytes.NewReader(syntheticJPEG))
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	defer mgr.Stop()

	tasks, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: "BV1ch411c7m1"})
	if err != nil {
		t.Fatalf("EnqueueVideo: %v", err)
	}
	waitForTaskStatus(t, mgr, tasks[0].TaskID, "completed", 10*time.Second)

	if playerV2Calls.Load() != 1 {
		t.Fatalf("expected exactly 1 /x/player/wbi/v2 request, got %d", playerV2Calls.Load())
	}
	got, ok, err := libStore.GetItem(library.CanonicalItemKey("bilibili", "video", "BV1ch411c7m1"))
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if len(got.Parts) != 1 || len(got.Parts[0].Chapters) != 2 {
		t.Fatalf("expected 2 chapters saved in item.json, got %+v", got.Parts)
	}
	if got.Parts[0].Chapters[0] != (library.VideoChapter{FromSec: 0, ToSec: 1, Title: "开篇引入"}) ||
		got.Parts[0].Chapters[1] != (library.VideoChapter{FromSec: 1, ToSec: 2, Title: "结尾总结"}) {
		t.Fatalf("unexpected saved chapters: %+v", got.Parts[0].Chapters)
	}
}

func TestUpowerLockedInterceptedBeforePlayURLAndUnlockedCachesNormally(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var srvURL string
	var lockedPlayURLCalls atomic.Int32
	var unlockedPlayURLCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		isPlay := bvid == "BV1upUnlock02"
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":                bvid,
				"aid":                 170201,
				"title":               "充电专属测试视频 " + bvid,
				"pic":                 srvURL + "/media/cover.jpg",
				"pubdate":             1700000000,
				"duration":            2,
				"is_upower_exclusive": true,
				"is_upower_play":      isPlay,
				"is_upower_preview":   !isPlay,
				"owner":               map[string]any{"mid": 888, "name": "Creator888", "face": srvURL + "/media/face.jpg"},
				"pages": []map[string]any{
					{"cid": 5021, "page": 1, "part": "P1", "duration": 2, "dimension": map[string]any{"width": 16, "height": 16}},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		if bvid == "BV1upLocked01" {
			lockedPlayURLCalls.Add(1)
			t.Errorf("unexpected playurl request for locked upower video %s", bvid)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		unlockedPlayURLCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        80,
				"accept_format":  "dash",
				"accept_quality": []int{80},
				"dash": map[string]any{
					"duration": 2,
					"video": []map[string]any{
						{"id": 80, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1.42c00a", "width": 16, "height": 16, "frameRate": "30.0", "bandwidth": 500000},
					},
					"audio": []map[string]any{
						{"id": 30280, "baseUrl": srvURL + "/media/audio.m4s", "codecs": "mp4a.40.2", "bandwidth": 192000},
					},
					"flac": map[string]any{
						"display": true,
						"audio": map[string]any{
							"id":        30251,
							"baseUrl":   srvURL + "/media/flac.bin",
							"codecs":    "flac",
							"bandwidth": 900000,
						},
					},
				},
			},
		})
	})
	mux.HandleFunc("/x/polymer/web-dynamic/v1/detail", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"item": map[string]any{
					"id_str": "777666555444",
					"type":   "DYNAMIC_TYPE_DRAW",
					"basic":  map[string]any{"is_only_fans": true},
					"modules": map[string]any{
						"module_author": map[string]any{"mid": 888, "name": "Creator888", "pub_ts": 1700000000},
						"module_dynamic": map[string]any{
							"desc": map[string]any{"text": "专属图文"},
							"major": map[string]any{
								"type":    "MAJOR_TYPE_BLOCKED",
								"blocked": map[string]any{"hint_message": "成为充电会员查看"},
							},
						},
					},
				},
			},
		})
	})
	dmReply := testEncodeDmSegMobileReply([]testDanmakuElem{
		{ID: 1, IDStr: "1", Progress: 500, Mode: 1, Fontsize: 25, Color: 0xFFFFFF, Content: "hello"},
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(dmReply) })
	mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(dmReply) })
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": r.URL.Query().Get("bvid"), "cid": 5021, "subtitle": map[string]any{"subtitles": []any{}}}})
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "video.m4s", time.Unix(0, 0), bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "audio.m4s", time.Unix(0, 0), bytes.NewReader(aBytes))
	})
	mux.HandleFunc("/media/flac.bin", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "flac.bin", time.Unix(0, 0), bytes.NewReader(aBytes))
	})
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "cover.jpg", time.Unix(0, 0), bytes.NewReader(syntheticJPEG))
	})
	mux.HandleFunc("/media/face.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "face.jpg", time.Unix(0, 0), bytes.NewReader(syntheticJPEG))
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	defer mgr.Stop()

	// 1. Locked upower video rejected at EnqueueVideo with ErrKindForbidden and 0 playurl calls.
	if _, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: "BV1upLocked01"}); err == nil || site.KindOf(err) != site.ErrKindForbidden {
		t.Fatalf("expected ErrKindForbidden for locked upower video, got %v", err)
	}
	if lockedPlayURLCalls.Load() != 0 {
		t.Fatalf("expected 0 playurl calls for locked upower video, got %d", lockedPlayURLCalls.Load())
	}

	// 2. Direct execution path (cacheVideoPart / executeVideoTask) also intercepts before playurl.
	directTask := Task{TaskID: "direct-upower-locked", Kind: "video", Site: "bilibili", TargetID: "BV1upLocked01", ItemKey: library.CanonicalItemKey("bilibili", "video", "BV1upLocked01")}
	if err := mgr.executeVideoTask(ctx, &directTask); err == nil || site.KindOf(err) != site.ErrKindForbidden {
		t.Fatalf("expected ErrKindForbidden in executeVideoTask, got %v", err)
	}
	if lockedPlayURLCalls.Load() != 0 {
		t.Fatalf("expected 0 playurl calls after executeVideoTask, got %d", lockedPlayURLCalls.Load())
	}

	// 3. Blocked onlyfans dynamic rejected at EnqueueDynamic with ErrKindForbidden.
	if _, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{DynamicID: "777666555444"}); err == nil || site.KindOf(err) != site.ErrKindForbidden {
		t.Fatalf("expected ErrKindForbidden for blocked onlyfans dynamic, got %v", err)
	}

	// 4. Unlocked upower video caches normally at highest quality + lossless audio.
	tasks, err := mgr.EnqueueVideo(ctx, VideoEnqueueRequest{BVID: "BV1upUnlock02"})
	if err != nil {
		t.Fatalf("EnqueueVideo unlocked: %v", err)
	}
	waitForTaskStatus(t, mgr, tasks[0].TaskID, "completed", 10*time.Second)
	if unlockedPlayURLCalls.Load() != 1 {
		t.Fatalf("expected 1 playurl call for unlocked upower video, got %d", unlockedPlayURLCalls.Load())
	}
	got, ok, err := libStore.GetItem(library.CanonicalItemKey("bilibili", "video", "BV1upUnlock02"))
	if err != nil || !ok || len(got.Parts) != 1 || got.Parts[0].Audio.Quality != 30251 || got.Parts[0].Audio.SavedAs == "" {
		t.Fatalf("expected unlocked upower video cached with lossless audio, got ok=%v err=%v item=%+v", ok, err, got)
	}
}

func TestBilibiliCommonCardDynamicCachesComplete(t *testing.T) {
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
	mux.HandleFunc("/media/card_cover.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		http.ServeContent(w, r, "card_cover.png", time.Unix(0, 0), bytes.NewReader(synthPNG))
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mgr.Start(ctx)
	defer mgr.Stop()

	// 1. Fully extracted DYNAMIC_TYPE_COMMON_SQUARE caches as complete with zero missing records.
	sqTask, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{
		DynamicID: "990000000001",
		Item: &site.DynamicItem{
			ID:           "990000000001",
			Type:         "DYNAMIC_TYPE_COMMON_SQUARE",
			TypeLabel:    "卡片动态",
			Author:       site.AuthorInfo{Mid: 888, Name: "Creator888"},
			PubTs:        1700001000,
			Title:        "合成装扮套装",
			Text:         "新装扮卡片动态正文",
			CanonicalURL: "https://t.bilibili.com/990000000001",
			Images:       []site.DynamicMedia{{URL: srvURL + "/media/card_cover.png"}},
			Card: &site.RichCardSummary{
				Kind:  "webpage",
				Label: "装扮",
				Title: "合成装扮套装",
				Desc:  "合成装扮说明",
				URL:   "https://www.bilibili.com/h5/mall/suit/detail?id=99001",
			},
			Links: []site.TextLink{
				{Label: "合成装扮套装", URL: "https://www.bilibili.com/h5/mall/suit/detail?id=99001"},
			},
		},
	})
	if err != nil {
		t.Fatalf("EnqueueDynamic COMMON_SQUARE: %v", err)
	}
	waitForTaskStatus(t, mgr, sqTask.TaskID, "completed", 10*time.Second)

	sqItem, ok, err := libStore.GetItem(library.CanonicalItemKey("bilibili", "dynamic", "990000000001"))
	if err != nil || !ok {
		t.Fatalf("GetItem COMMON_SQUARE: ok=%v err=%v", ok, err)
	}
	if sqItem.Status != "complete" || len(sqItem.Missing) != 0 {
		t.Fatalf("COMMON_SQUARE status=%q missing=%+v, want complete with no missing", sqItem.Status, sqItem.Missing)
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

	// 2. Fully extracted DYNAMIC_TYPE_COMMON_VERTICAL also caches as complete with zero missing records.
	vertTask, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{
		DynamicID: "990000000002",
		Item: &site.DynamicItem{
			ID:           "990000000002",
			Type:         "DYNAMIC_TYPE_COMMON_VERTICAL",
			TypeLabel:    "卡片动态",
			Author:       site.AuthorInfo{Mid: 888, Name: "Creator888"},
			PubTs:        1700001100,
			Title:        "合成活动卡片",
			Text:         "竖版活动卡片正文",
			CanonicalURL: "https://t.bilibili.com/990000000002",
			Images:       []site.DynamicMedia{{URL: srvURL + "/media/card_cover.png"}},
			Card: &site.RichCardSummary{
				Kind:  "webpage",
				Label: "活动",
				Title: "合成活动卡片",
				Desc:  "合成活动说明",
				URL:   "https://www.bilibili.com/blackboard/activity-synth.html",
			},
			Links: []site.TextLink{
				{Label: "合成活动卡片", URL: "https://www.bilibili.com/blackboard/activity-synth.html"},
			},
		},
	})
	if err != nil {
		t.Fatalf("EnqueueDynamic COMMON_VERTICAL: %v", err)
	}
	waitForTaskStatus(t, mgr, vertTask.TaskID, "completed", 10*time.Second)

	vertItem, ok, err := libStore.GetItem(library.CanonicalItemKey("bilibili", "dynamic", "990000000002"))
	if err != nil || !ok {
		t.Fatalf("GetItem COMMON_VERTICAL: ok=%v err=%v", ok, err)
	}
	if vertItem.Status != "complete" || len(vertItem.Missing) != 0 || vertItem.TypeLabel != "卡片动态" {
		t.Fatalf("COMMON_VERTICAL status=%q label=%q missing=%+v", vertItem.Status, vertItem.TypeLabel, vertItem.Missing)
	}
}
