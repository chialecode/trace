package download

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

func TestStructuredLinksPersistenceBilibiliDynamicAndVideo(t *testing.T) {
	t.Parallel()
	videoM4S, err := BuildSyntheticVideoM4S(30, 30)
	testutil.NoError(t, err)
	audioM4S, err := BuildSyntheticAudioM4S(47)
	testutil.NoError(t, err)

	var base string
	mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/polymer/web-dynamic/v1/detail":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"item": map[string]any{
						"id_str": "920000000000000001",
						"type":   "DYNAMIC_TYPE_WORD",
						"modules": map[string]any{
							"module_author": map[string]any{"mid": 2001, "name": "合成UP", "pub_ts": 1710001000},
							"module_dynamic": map[string]any{
								"topic": map[string]any{
									"id":       667788,
									"name":     "合成话题",
									"jump_url": "//m.bilibili.com/topic-detail?topic_id=667788",
								},
								"desc": map[string]any{
									"text": "感谢 @合作作者 查阅 参考文档",
									"rich_text_nodes": []map[string]any{
										{"type": "RICH_TEXT_NODE_TYPE_AT", "text": "@合作作者", "rid": "30001"},
										{"type": "RICH_TEXT_NODE_TYPE_WEB", "text": "参考文档", "jump_url": "https://example.org/bili-doc"},
									},
								},
								"additional": map[string]any{
									"type": "ADDITIONAL_TYPE_VOTE",
									"vote": map[string]any{
										"desc":     "合成投票",
										"jump_url": "https://t.bilibili.com/vote/h5/index/?vote_id=101",
									},
								},
							},
						},
					},
				},
			})
		case "/x/web-interface/wbi/view":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":  "BV1link000001",
					"aid":   777001,
					"title": "合成视频带desc_v2",
					"desc":  "致谢 @协作UP主 参与制作",
					"desc_v2": []map[string]any{
						{"raw_text": "致谢 ", "type": 1, "biz_id": 0},
						{"raw_text": "协作UP主", "type": 2, "biz_id": 40002},
						{"raw_text": " 参与制作", "type": 1, "biz_id": 0},
					},
					"owner": map[string]any{"mid": 2001, "name": "合成UP"},
					"pages": []map[string]any{{"cid": 51, "page": 1, "duration": 1}},
				},
			})
		case "/x/player/wbi/playurl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"dash": map[string]any{
						"video": []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": base + "/video"}},
						"audio": []map[string]any{{"id": 30280, "codecs": "mp4a", "baseUrl": base + "/audio"}},
					},
				},
			})
		case "/x/player/wbi/v2":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"bvid": "BV1link000001", "cid": 51, "view_points": []any{}},
			})
		case "/video":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(videoM4S)))
			_, _ = w.Write(videoM4S)
		case "/audio":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Header().Set("Content-Length", strconv.Itoa(len(audioM4S)))
			_, _ = w.Write(audioM4S)
		default:
			http.NotFound(w, r)
		}
	}), 1)
	base = server.URL
	cfg := mgr.dlSettings
	cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
	mgr.UpdateSettings(cfg)

	// 1. Bilibili Dynamic persists Links and Card onto item.json (schema v1 unchanged).
	dynTask := Task{Site: "bilibili", Kind: "dynamic", TargetID: "920000000000000001"}
	if err := mgr.executeDynamicTask(context.Background(), &dynTask); err != nil {
		t.Fatalf("executeDynamicTask: %v", err)
	}
	dynMeta, ok, err := lib.GetItem("dynamic:920000000000000001")
	if err != nil || !ok {
		t.Fatalf("GetItem(dynamic): ok=%v err=%v", ok, err)
	}
	if dynMeta.Version != 1 {
		t.Fatalf("dynamic item.json version = %d, want 1", dynMeta.Version)
	}
	wantDynLinks := []library.ItemLink{
		{Label: "@合作作者", URL: "https://space.bilibili.com/30001"},
		{Label: "参考文档", URL: "https://example.org/bili-doc"},
		{Label: "#合成话题#", URL: "https://m.bilibili.com/topic-detail?topic_id=667788"},
		{Label: "合成投票", URL: "https://t.bilibili.com/vote/h5/index/?vote_id=101"},
	}
	if len(dynMeta.Links) != len(wantDynLinks) {
		t.Fatalf("persisted dynamic Links = %+v, want %+v", dynMeta.Links, wantDynLinks)
	}
	for i, w := range wantDynLinks {
		if dynMeta.Links[i] != w {
			t.Fatalf("dynamic Links[%d] = %+v, want %+v", i, dynMeta.Links[i], w)
		}
	}
	if dynMeta.Card == nil || dynMeta.Card.Kind != "vote" || dynMeta.Card.URL != "https://t.bilibili.com/vote/h5/index/?vote_id=101" {
		t.Fatalf("persisted dynamic Card = %+v", dynMeta.Card)
	}

	// 2. Bilibili Video persists desc_v2 @UP主 Links onto item.json (schema v1 unchanged).
	vidTask := Task{Site: "bilibili", Kind: "video", TargetID: "BV1link000001", CID: 51, Page: 1}
	if err := mgr.executeVideoTask(context.Background(), &vidTask); err != nil {
		t.Fatalf("executeVideoTask: %v", err)
	}
	vidMeta, ok, err := lib.GetItem("BV1link000001")
	if err != nil || !ok {
		t.Fatalf("GetItem(video): ok=%v err=%v", ok, err)
	}
	if vidMeta.Version != 1 {
		t.Fatalf("video item.json version = %d, want 1", vidMeta.Version)
	}
	if len(vidMeta.Links) != 1 || vidMeta.Links[0].Label != "@协作UP主" || vidMeta.Links[0].URL != "https://space.bilibili.com/40002" {
		t.Fatalf("persisted video Links = %+v", vidMeta.Links)
	}
}

func TestStructuredLinksPersistenceDouyinVideoAndNote(t *testing.T) {
	t.Parallel()
	mp4Bytes := buildSynthProgressiveMP4Bytes(t)
	imgBytes := syntheticJPEGMini()

	mgr, lib, srv, _, _ := setupDouyinDownloadTestEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/video.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(len(mp4Bytes)))
			_, _ = w.Write(mp4Bytes)
		case "/page1.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(imgBytes)))
			_, _ = w.Write(imgBytes)
		default:
			http.NotFound(w, r)
		}
	}), 1)
	cfg := mgr.dlSettings
	cfg.SaveCover = false
	mgr.UpdateSettings(cfg)

	const mentionSec = "MS4wLjABAAAA_SYNTHETIC_MENTION_88"
	planner := newFakeDouyinWorkPlanner()
	transport := site.DouyinVODTransport("", true)

	// 1. Douyin Video persists structured Links onto item.json and sanitizes forbidden CDN URLs.
	vidPlan := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "video",
		TargetID:     "7300000000000009001",
		Title:        "合成抖音视频",
		Desc:         "合作 @创作者丙 #合成话题",
		CanonicalURL: "https://www.douyin.com/video/7300000000000009001",
		PubTs:        1763001000,
		DurationSec:  1,
		AuthorUID:    "MS4wLjABAAAA_SYNTHETIC_AUTHOR_88",
		AuthorName:   "合成抖音主创",
		VideoURLs:    []string{srv.URL + "/video.mp4"},
		QualityName:  "1080P",
		Codec:        "avc",
		Width:        1080,
		Height:       1920,
		Links: []site.TextLink{
			{Label: "@创作者丙", URL: "https://www.douyin.com/user/" + mentionSec},
			{Label: "#合成话题", URL: "https://www.douyin.com/hashtag/1600000000000202"},
			{Label: "非法CDN", URL: "https://v26-web.douyinvod.com/forbidden.mp4"},
		},
		Transport: transport,
	}
	vidTask := Task{Site: "douyin", Kind: "video", TargetID: vidPlan.TargetID}
	if err := mgr.executeDouyinVideoTask(context.Background(), &vidTask, vidPlan, planner); err != nil {
		t.Fatalf("executeDouyinVideoTask: %v", err)
	}
	savedVid, ok, err := lib.GetItem("douyin:video:" + vidPlan.TargetID)
	if err != nil || !ok {
		t.Fatalf("GetItem(douyin video): ok=%v err=%v", ok, err)
	}
	if savedVid.Version != 1 || len(savedVid.Links) != 2 ||
		savedVid.Links[0].Label != "@创作者丙" || savedVid.Links[0].URL != "https://www.douyin.com/user/"+mentionSec ||
		savedVid.Links[1].Label != "#合成话题" || savedVid.Links[1].URL != "https://www.douyin.com/hashtag/1600000000000202" {
		t.Fatalf("persisted douyin video Links = %+v (version=%d)", savedVid.Links, savedVid.Version)
	}

	// 2. Douyin Note persists structured Links onto item.json.
	notePlan := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "dynamic",
		TargetID:     "7300000000000009002",
		Title:        "合成抖音图文",
		Desc:         "图文提及 @创作者丙 #图集标签",
		CanonicalURL: "https://www.douyin.com/note/7300000000000009002",
		PubTs:        1763001100,
		AuthorUID:    "MS4wLjABAAAA_SYNTHETIC_AUTHOR_88",
		AuthorName:   "合成抖音主创",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", Width: 1080, Height: 1440, ImageURLs: []string{srv.URL + "/page1.jpg"}},
		},
		Links: []site.TextLink{
			{Label: "@创作者丙", URL: "https://www.douyin.com/user/" + mentionSec},
			{Label: "#图集标签", URL: "https://www.douyin.com/hashtag/1600000000000303"},
		},
		Transport: transport,
	}
	noteTask := Task{Site: "douyin", Kind: "dynamic", TargetID: notePlan.TargetID}
	if err := mgr.executeDouyinNoteTask(context.Background(), &noteTask, notePlan, planner); err != nil {
		t.Fatalf("executeDouyinNoteTask: %v", err)
	}
	savedNote, ok, err := lib.GetItem("douyin:dynamic:" + notePlan.TargetID)
	if err != nil || !ok {
		t.Fatalf("GetItem(douyin note): ok=%v err=%v", ok, err)
	}
	if savedNote.Version != 1 || len(savedNote.Links) != 2 ||
		savedNote.Links[0].URL != "https://www.douyin.com/user/"+mentionSec ||
		savedNote.Links[1].URL != "https://www.douyin.com/hashtag/1600000000000303" {
		t.Fatalf("persisted douyin note Links = %+v (version=%d)", savedNote.Links, savedNote.Version)
	}
}
