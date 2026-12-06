package service

import (
	"bytes"
	"context"
	"encoding/json"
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
	"github.com/chialecode/trace/internal/subscription"
)

func TestLegacyMultiPartFirstSettingCachesAllPartsAndOmitsFieldOnSave(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	if err := os.MkdirAll(loc.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Pre-seed a legacy v1 settings.json that explicitly chose multiPart="first"
	// both at top-level and nested under download (pre-DEC-105).
	legacySettings := `{
  "version": 1,
  "videoQuality": "1080",
  "audioQuality": "best",
  "multiPart": "first",
  "concurrency": 2,
  "danmaku": false,
  "subtitles": false,
  "download": {
    "videoQuality": "1080",
    "multiPart": "first",
    "maxConcurrentTasks": 2,
    "saveDanmaku": false,
    "saveSubtitles": false,
    "saveCover": false
  }
}`
	settingsPath := filepath.Join(loc.DataDir, "settings.json")
	if err := os.WriteFile(settingsPath, []byte(legacySettings), 0o600); err != nil {
		t.Fatal(err)
	}

	vBytes, err := download.BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := download.BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"isLogin": true,
				"mid":     1,
				"uname":   "bili",
				"wbi_img": map[string]any{
					"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
					"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
				},
			},
		})
	})
	viewHandler := func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		if bvid == "" {
			bvid = "BV1DEC105001"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     bvid,
				"aid":      105001,
				"title":    "Multi-P Default Video",
				"desc":     "desc",
				"pubdate":  1700000000,
				"duration": 4,
				"owner":    map[string]any{"mid": 7701, "name": "UP7701"},
				"pages": []map[string]any{
					{"cid": 1051, "page": 1, "part": "P1", "duration": 2},
					{"cid": 1052, "page": 2, "part": "P2", "duration": 2},
				},
			},
		})
	}
	mux.HandleFunc("/x/web-interface/view", viewHandler)
	mux.HandleFunc("/x/web-interface/wbi/view", viewHandler)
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
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	})
	mux.HandleFunc("/media/v.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "v.m4s", time.Time{}, bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/a.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "a.m4s", time.Time{}, bytes.NewReader(aBytes))
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	b, err := NewBackend(Options{
		Locations: loc,
		BilibiliOpts: bilibili.ClientOptions{
			AllowLocalhost: true,
			PacingInterval: -1,
			Endpoints: bilibili.Endpoints{
				APIBase: srv.URL,
				WWWBase: srv.URL,
			},
		},
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend with legacy multiPart=first settings.json: %v", err)
	}
	defer func() { _ = b.Close() }()

	if entries, err := filepath.Glob(settingsPath + ".corrupt-*"); err != nil || len(entries) != 0 {
		t.Fatalf("legacy multiPart=first triggered corrupt backup: entries=%v err=%v", entries, err)
	}
	gotSettings := b.GetSettings()
	if gotSettings.Version != 1 || gotSettings.VideoQuality != "1080" || gotSettings.Danmaku || gotSettings.Subtitles {
		t.Fatalf("unexpected loaded settings from legacy file: %+v", gotSettings)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	seedBiliLogin(t, b)

	// 1. Direct video cache with empty Pages must enqueue and cache ALL parts (P1 & P2).
	tasks, err := b.EnqueueVideoCache(ctx, download.VideoEnqueueRequest{
		BVID:   "BV1DEC105001",
		Source: "manual",
	})
	if err != nil {
		t.Fatalf("EnqueueVideoCache: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("EnqueueVideoCache returned %d tasks, want 2 (all parts despite legacy multiPart=first)", len(tasks))
	}
	if err := b.dl.WaitTasks(ctx, tasks[0].TaskID, tasks[1].TaskID); err != nil {
		t.Fatalf("WaitTasks video: %v", err)
	}
	item, ok, err := b.lib.GetItem(library.CanonicalItemKey("bilibili", "video", "BV1DEC105001"))
	if err != nil || !ok {
		t.Fatalf("GetItem video: ok=%v err=%v", ok, err)
	}
	if len(item.Parts) != 2 || len(item.ExpectedPages) != 2 {
		t.Fatalf("cached multi-part video parts=%d expectedPages=%v, want 2 parts and [1 2]", len(item.Parts), item.ExpectedPages)
	}

	// 2. Dynamic with linked multi-part video must cache ALL parts of the linked video.
	dynTask, err := b.EnqueueDynamicCache(ctx, download.DynamicEnqueueRequest{
		DynamicID:         "105999001",
		CacheLinkedVideos: true,
		Source:            "manual",
		Item: &bilibili.DynamicItem{
			ID:           "105999001",
			Type:         "DYNAMIC_TYPE_AV",
			TypeLabel:    "投稿视频",
			Author:       bilibili.AuthorInfo{Mid: 7701, Name: "UP7701"},
			PubTs:        1700000000,
			Title:        "Dynamic Linked Multi-P",
			Text:         "动态正文",
			Videos:       []bilibili.DynamicVideoRef{{BVID: "BV1DEC105002", Title: "Linked Multi-P"}},
			CanonicalURL: "https://t.bilibili.com/105999001",
		},
	})
	if err != nil {
		t.Fatalf("EnqueueDynamicCache: %v", err)
	}
	if err := b.dl.WaitTasks(ctx, dynTask.TaskID); err != nil {
		t.Fatalf("WaitTasks dynamic: %v", err)
	}
	linkedItem, ok, err := b.lib.GetItem(library.CanonicalItemKey("bilibili", "video", "BV1DEC105002"))
	if err != nil || !ok {
		t.Fatalf("GetItem linked video: ok=%v err=%v", ok, err)
	}
	if len(linkedItem.Parts) != 2 || len(linkedItem.ExpectedPages) != 2 {
		t.Fatalf("linked multi-part video parts=%d expectedPages=%v, want 2 parts", len(linkedItem.Parts), linkedItem.ExpectedPages)
	}

	// 3. Cache queue video planner schedules remaining pages (P2) without skipping when legacy file had multiPart="first".
	plan := b.videoItemQueueCandidate(bilibili.UserVideoItem{
		BVID:  "BV1DEC105003",
		Title: "Queue Multi-P",
	}, 7701)
	enq, err := plan.enqueue(ctx)
	if err != nil {
		t.Fatalf("videoItemQueueCandidate.enqueue: %v", err)
	}
	if len(enq.pendingPages) != 1 || enq.pendingPages[0] != 2 || len(enq.nextParts) != 1 {
		t.Fatalf("queue video plan pendingPages=%v nextParts=%d, want [2] and 1", enq.pendingPages, len(enq.nextParts))
	}
	if len(enq.taskIDs) > 0 {
		_ = b.dl.WaitTasks(ctx, enq.taskIDs...)
	}

	// 4. Subscription snapshot omits multiPart, and legacy snapshot with multiPart="first" applies cleanly.
	snap, err := b.SubscriptionSnapshot()
	if err != nil {
		t.Fatalf("SubscriptionSnapshot: %v", err)
	}
	snapRaw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(snapRaw), "multiPart") {
		t.Fatalf("SubscriptionSnapshot must not emit multiPart: %s", string(snapRaw))
	}
	legacySnapRaw := `{"format":"trace-subscriptions","version":1,"subscriptions":[],"settings":{"videoQuality":"720","audioQuality":"192k","multiPart":"first","concurrency":3,"danmaku":true,"subtitles":false,"aiSubtitles":false}}`
	parsedSnap, err := subscription.ParseSnapshot([]byte(legacySnapRaw))
	if err != nil {
		t.Fatalf("ParseSnapshot legacy: %v", err)
	}
	applied := applySnapshotSettings(b.GetSettings(), *parsedSnap.Settings)
	updated, err := b.UpdateSettings(applied)
	if err != nil {
		t.Fatalf("UpdateSettings after applySnapshotSettings: %v", err)
	}
	if updated.Version != 1 || updated.VideoQuality != "720" || updated.AudioQuality != "192k" || updated.Concurrency != 3 {
		t.Fatalf("unexpected settings after snapshot apply: %+v", updated)
	}

	// 5. Re-saved settings.json on disk must not contain legacy multiPart key and keeps version=1.
	savedRaw, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(savedRaw), "multiPart") {
		t.Fatalf("resaved settings.json still contains multiPart:\n%s", string(savedRaw))
	}
}
