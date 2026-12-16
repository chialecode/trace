package bilibili

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestNormalizeImageURLStripsProcessingSuffixesOnlyOnImages(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in     string
		want   string
		hasSfx bool
	}{
		{
			in:     "http://i0.hdslb.com/bfs/new_dyn/abc123.jpg@672w_378h_1c.webp",
			want:   "https://i0.hdslb.com/bfs/new_dyn/abc123.jpg",
			hasSfx: true,
		},
		{
			in:     "//i1.hdslb.com/bfs/archive/cover01.png@100w_100h.avif?from=test",
			want:   "https://i1.hdslb.com/bfs/archive/cover01.png?from=test",
			hasSfx: true,
		},
		{
			in:     "http://127.0.0.1:9999/bfs/new_dyn/anim.gif@200w.jpg",
			want:   "http://127.0.0.1:9999/bfs/new_dyn/anim.gif",
			hasSfx: true,
		},
		{
			in:     "https://i0.hdslb.com/bfs/new_dyn/plain.png",
			want:   "https://i0.hdslb.com/bfs/new_dyn/plain.png",
			hasSfx: false,
		},
		{
			in:     "https://example.com/@creator/avatar.png",
			want:   "https://example.com/@creator/avatar.png",
			hasSfx: false,
		},
	}
	for _, tc := range cases {
		if got := NormalizeImageURL(tc.in); got != tc.want {
			t.Errorf("NormalizeImageURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if got := HasImageProcessingSuffix(tc.in); got != tc.hasSfx {
			t.Errorf("HasImageProcessingSuffix(%q) = %v, want %v", tc.in, got, tc.hasSfx)
		}
	}
}

func TestDynamicParsingRichTextPicsUGCSeasonAndCardCovers(t *testing.T) {
	t.Parallel()
	// 1. Opus dynamic with @-suffixed pics + desc.rich_text_nodes[].pics[] + live_url intact.
	var rawRich rawDynamicEntry
	if err := json.Unmarshal([]byte(`{
		"id_str": "90010001",
		"type": "DYNAMIC_TYPE_DRAW",
		"modules": {
			"module_author": {"mid": 1001, "name": "测试UP", "face": "http://i0.hdslb.com/bfs/face/u1.jpg@128w_128h.webp", "pub_ts": 1700000000},
			"module_dynamic": {
				"desc": {
					"text": "带图评论动态",
					"rich_text_nodes": [
						{"type": "RICH_TEXT_NODE_TYPE_TEXT", "text": "正文"},
						{"type": "RICH_TEXT_NODE_TYPE_VIEW_PICTURE", "text": "[查看图片]", "pics": [
							{"src": "http://i0.hdslb.com/bfs/new_dyn/reply01.png@320w.webp", "width": 800, "height": 600, "live_url": "http://upos-sz.bilivideo.com/live/motion01.mp4?k=1"}
						]}
					]
				},
				"major": {
					"type": "MAJOR_TYPE_OPUS",
					"opus": {
						"title": "标题",
						"summary": {
							"text": "摘要",
							"rich_text_nodes": [
								{"type": "RICH_TEXT_NODE_TYPE_VIEW_PICTURE", "pics": [
									{"url": "//i0.hdslb.com/bfs/new_dyn/sum01.jpg@200w.avif", "width": 640, "height": 480}
								]}
							]
						},
						"pics": [
							{"url": "http://i0.hdslb.com/bfs/new_dyn/main01.jpg@672w.webp", "width": 1200, "height": 900, "live_url": "//upos-sz.bilivideo.com/live/main01.mov"}
						]
					}
				}
			}
		}
	}`), &rawRich); err != nil {
		t.Fatal(err)
	}
	parsedRich := parseDynamicEntry(rawRich)
	if parsedRich.Author.Face != "https://i0.hdslb.com/bfs/face/u1.jpg" {
		t.Fatalf("face @ suffix not stripped: %q", parsedRich.Author.Face)
	}
	if len(parsedRich.Images) != 3 {
		t.Fatalf("expected 3 images (main + opus summary rich pic + desc rich pic), got %+v", parsedRich.Images)
	}
	if parsedRich.Images[0].URL != "https://i0.hdslb.com/bfs/new_dyn/main01.jpg" ||
		parsedRich.Images[0].LiveURL != "https://upos-sz.bilivideo.com/live/main01.mov" {
		t.Fatalf("unexpected main opus image: %+v", parsedRich.Images[0])
	}
	if parsedRich.Images[1].URL != "https://i0.hdslb.com/bfs/new_dyn/sum01.jpg" {
		t.Fatalf("unexpected summary rich-text image: %+v", parsedRich.Images[1])
	}
	if parsedRich.Images[2].URL != "https://i0.hdslb.com/bfs/new_dyn/reply01.png" ||
		parsedRich.Images[2].LiveURL != "https://upos-sz.bilivideo.com/live/motion01.mp4?k=1" {
		t.Fatalf("unexpected desc rich-text image: %+v", parsedRich.Images[2])
	}

	// 2. MAJOR_TYPE_UGC_SEASON (cover + video via jump_url BV fallback).
	var rawSeason rawDynamicEntry
	if err := json.Unmarshal([]byte(`{
		"id_str": "90010002",
		"type": "DYNAMIC_TYPE_UGC_SEASON",
		"modules": {
			"module_author": {"mid": 1002, "name": "合集UP", "pub_ts": 1700000001},
			"module_dynamic": {
				"major": {
					"type": "MAJOR_TYPE_UGC_SEASON",
					"ugc_season": {
						"aid": 170001,
						"title": "合成合集视频",
						"desc": "合集简介",
						"cover": "http://i0.hdslb.com/bfs/archive/season.jpg@640w.webp",
						"duration_text": "05:30",
						"jump_url": "//www.bilibili.com/video/BV17x411w7KC"
					}
				}
			}
		}
	}`), &rawSeason); err != nil {
		t.Fatal(err)
	}
	parsedSeason := parseDynamicEntry(rawSeason)
	if parsedSeason.Degraded || parsedSeason.TypeLabel != "合集动态" {
		t.Fatalf("expected non-degraded 合集动态, got %+v", parsedSeason)
	}
	if len(parsedSeason.Images) != 1 || parsedSeason.Images[0].URL != "https://i0.hdslb.com/bfs/archive/season.jpg" {
		t.Fatalf("expected normalized UGC_SEASON cover, got %+v", parsedSeason.Images)
	}
	if len(parsedSeason.Videos) != 1 || parsedSeason.Videos[0].BVID != "BV17x411w7KC" || parsedSeason.Videos[0].DurationSec != 330 {
		t.Fatalf("expected UGC_SEASON video extracted, got %+v", parsedSeason.Videos)
	}

	// 3. Card covers across unsupported card types (MUSIC / PGC / COURSES)
	// remain Degraded=true, while COMMON_SQUARE, COMMON_VERTICAL, LIVE, and
	// LIVE_RCMD parse natively (Degraded=false when payload is present).
	cardCases := []struct {
		name    string
		payload string
		wantURL string
	}{
		{
			name:    "music",
			payload: `{"id_str":"c2","type":"DYNAMIC_TYPE_MUSIC","modules":{"module_author":{"mid":1,"name":"u"},"module_dynamic":{"major":{"type":"MAJOR_TYPE_MUSIC","music":{"id":99,"title":"音乐","cover":"//i0.hdslb.com/bfs/m1.png@200w.avif"}}}}}`,
			wantURL: "https://i0.hdslb.com/bfs/m1.png",
		},
		{
			name:    "pgc",
			payload: `{"id_str":"c3","type":"DYNAMIC_TYPE_PGC","modules":{"module_author":{"mid":1,"name":"u"},"module_dynamic":{"major":{"type":"MAJOR_TYPE_PGC","pgc":{"title":"番剧","cover":"http://i0.hdslb.com/bfs/p1.jpg@300w.jpg"}}}}}`,
			wantURL: "https://i0.hdslb.com/bfs/p1.jpg",
		},
		{
			name:    "courses",
			payload: `{"id_str":"c4","type":"DYNAMIC_TYPE_COURSES_SEASON","modules":{"module_author":{"mid":1,"name":"u"},"module_dynamic":{"major":{"type":"MAJOR_TYPE_COURSES","courses":{"id":88,"title":"课程","cover":"http://i0.hdslb.com/bfs/k1.jpg@300w.webp"}}}}}`,
			wantURL: "https://i0.hdslb.com/bfs/k1.jpg",
		},
	}
	for _, tc := range cardCases {
		t.Run(tc.name, func(t *testing.T) {
			var entry rawDynamicEntry
			if err := json.Unmarshal([]byte(tc.payload), &entry); err != nil {
				t.Fatal(err)
			}
			got := parseDynamicEntry(entry)
			if len(got.Images) != 1 || got.Images[0].URL != tc.wantURL {
				t.Fatalf("card %s cover = %+v, want %q", tc.name, got.Images, tc.wantURL)
			}
			if !got.Degraded {
				t.Fatalf("card %s expected Degraded=true for unsupported card type", tc.name)
			}
		})
	}

	t.Run("common_square_native", func(t *testing.T) {
		var entry rawDynamicEntry
		payload := `{
			"id_str": "c1",
			"type": "DYNAMIC_TYPE_COMMON_SQUARE",
			"modules": {
				"module_author": {"mid": 1, "name": "合成UP主", "pub_ts": 1700000050},
				"module_dynamic": {
					"desc": {"text": "新装扮上线啦"},
					"major": {
						"type": "MAJOR_TYPE_COMMON",
						"common": {
							"title": "合成装扮卡片",
							"desc": "合成装扮描述",
							"cover": "http://i0.hdslb.com/bfs/c1.jpg@100w.webp",
							"jump_url": "//www.bilibili.com/h5/mall/suit/detail?id=99001",
							"badge": {"text": "装扮"}
						}
					}
				}
			}
		}`
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(entry)
		if got.Degraded {
			t.Fatalf("DYNAMIC_TYPE_COMMON_SQUARE should parse natively (Degraded=false), got %+v", got)
		}
		if got.TypeLabel != "卡片动态" {
			t.Fatalf("TypeLabel = %q, want 卡片动态", got.TypeLabel)
		}
		if got.Text != "新装扮上线啦" || got.Title != "合成装扮卡片" {
			t.Fatalf("unexpected text/title: text=%q title=%q", got.Text, got.Title)
		}
		if len(got.Images) != 1 || got.Images[0].URL != "https://i0.hdslb.com/bfs/c1.jpg" {
			t.Fatalf("common cover = %+v, want normalized URL", got.Images)
		}
		if got.Card == nil || got.Card.Kind != "webpage" || got.Card.Label != "装扮" ||
			got.Card.Title != "合成装扮卡片" || got.Card.Desc != "合成装扮描述" ||
			got.Card.URL != "https://www.bilibili.com/h5/mall/suit/detail?id=99001" {
			t.Fatalf("unexpected common Card: %+v", got.Card)
		}
		if len(got.Links) != 1 || got.Links[0].URL != "https://www.bilibili.com/h5/mall/suit/detail?id=99001" {
			t.Fatalf("unexpected common Links: %+v", got.Links)
		}
	})

	t.Run("common_vertical_native", func(t *testing.T) {
		var entry rawDynamicEntry
		payload := `{
			"id_str": "c1v",
			"type": "DYNAMIC_TYPE_COMMON_VERTICAL",
			"modules": {
				"module_author": {"mid": 1, "name": "合成UP主"},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_COMMON",
						"common": {
							"title": "合成活动卡片",
							"desc": "活动说明",
							"cover": "//i0.hdslb.com/bfs/c1v.png@200w.avif",
							"jump_url": "https://www.bilibili.com/blackboard/activity-synth.html",
							"badge": {"text": "活动"}
						}
					}
				}
			}
		}`
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(entry)
		if got.Degraded || got.TypeLabel != "卡片动态" {
			t.Fatalf("DYNAMIC_TYPE_COMMON_VERTICAL should parse natively, got %+v", got)
		}
		if len(got.Images) != 1 || got.Images[0].URL != "https://i0.hdslb.com/bfs/c1v.png" {
			t.Fatalf("vertical common cover = %+v, want normalized URL", got.Images)
		}
		if got.Card == nil || got.Card.Kind != "webpage" || got.Card.Label != "活动" ||
			got.Card.URL != "https://www.bilibili.com/blackboard/activity-synth.html" {
			t.Fatalf("unexpected vertical common Card: %+v", got.Card)
		}
	})

	t.Run("common_empty_degraded", func(t *testing.T) {
		var entry rawDynamicEntry
		payload := `{"id_str":"c1bad","type":"DYNAMIC_TYPE_COMMON_SQUARE","modules":{"module_author":{"mid":1,"name":"u"},"module_dynamic":{"desc":{"text":"仅文字无卡片载荷"},"major":{"type":"MAJOR_TYPE_COMMON"}}}}`
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(entry)
		if !got.Degraded || got.TypeLabel != "卡片动态" {
			t.Fatalf("empty COMMON_SQUARE without card/cover must degrade, got %+v", got)
		}
	})

	t.Run("common_blocked_not_degraded", func(t *testing.T) {
		var entry rawDynamicEntry
		payload := `{"id_str":"c1blk","type":"DYNAMIC_TYPE_COMMON_SQUARE","basic":{"is_only_fans":true},"modules":{"module_author":{"mid":1,"name":"u"},"module_dynamic":{"major":{"type":"MAJOR_TYPE_BLOCKED","blocked":{"hint_message":"充电专属解锁"}}}}}`
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(entry)
		if !got.Blocked || got.Degraded || got.TypeLabel != "卡片动态" {
			t.Fatalf("blocked COMMON_SQUARE must set Blocked=true and Degraded=false, got %+v", got)
		}
	})

	t.Run("live_native", func(t *testing.T) {
		var entry rawDynamicEntry
		payload := `{
			"id_str": "c5",
			"type": "DYNAMIC_TYPE_LIVE",
			"modules": {
				"module_author": {"mid": 1, "name": "合成主播", "pub_ts": 1700000100, "pub_action": "分享了直播"},
				"module_dynamic": {
					"desc": {"text": "今晚一起聊天"},
					"major": {
						"type": "MAJOR_TYPE_LIVE",
						"live": {
							"id": 778899,
							"title": "合成直播分享标题",
							"cover": "http://i0.hdslb.com/bfs/l1.jpg@300w.webp",
							"jump_url": "//live.bilibili.com/778899?live_from=85001",
							"desc_first": "娱乐",
							"desc_second": "642人看过",
							"live_state": 1,
							"badge": {"text": "直播中"}
						}
					}
				}
			}
		}`
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(entry)
		if got.Degraded {
			t.Fatalf("DYNAMIC_TYPE_LIVE should parse natively (Degraded=false), got %+v", got)
		}
		if got.TypeLabel != "直播分享" || got.PubAction != "分享了直播" {
			t.Fatalf("unexpected TypeLabel/PubAction: %+v", got)
		}
		if len(got.Images) != 1 || got.Images[0].URL != "https://i0.hdslb.com/bfs/l1.jpg" {
			t.Fatalf("live cover = %+v, want normalized URL", got.Images)
		}
		if got.Card == nil || got.Card.Kind != "live" || got.Card.Label != "直播中" ||
			got.Card.Title != "合成直播分享标题" || got.Card.Desc != "娱乐 · 642人看过" ||
			got.Card.URL != "https://live.bilibili.com/778899?live_from=85001" {
			t.Fatalf("unexpected live Card: %+v", got.Card)
		}
		if got.Live == nil || got.Live.RoomID != 778899 || got.Live.Title != "合成直播分享标题" ||
			got.Live.Cover != "https://i0.hdslb.com/bfs/l1.jpg" || got.Live.AreaName != "娱乐" ||
			got.Live.WatchedText != "642人看过" || got.Live.BadgeText != "直播中" ||
			got.Live.LiveStatus != 1 || got.Live.URL != "https://live.bilibili.com/778899?live_from=85001" {
			t.Fatalf("unexpected DynamicItem.Live: %+v", got.Live)
		}
	})

	t.Run("live_rcmd_native", func(t *testing.T) {
		var entry rawDynamicEntry
		payload := `{
			"id_str": "c6",
			"type": "DYNAMIC_TYPE_LIVE_RCMD",
			"modules": {
				"module_author": {"mid": 2, "name": "合成主播B", "pub_ts": 1700000600, "pub_action": "直播了"},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_LIVE_RCMD",
						"live_rcmd": {
							"content": "{\"live_play_info\":{\"room_id\":1008601,\"title\":\"合成开播动态标题\",\"cover\":\"http://i0.hdslb.com/bfs/lr1.png@400w.webp\",\"link\":\"//live.bilibili.com/1008601?live_from=85002\",\"area_name\":\"音乐\",\"parent_area_name\":\"娱乐\",\"live_status\":1,\"live_start_time\":1700000000,\"watched_show\":{\"text_large\":\"1214人看过\",\"text_small\":\"1214\",\"num\":1214}}}"
						}
					}
				}
			}
		}`
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(entry)
		if got.Degraded {
			t.Fatalf("DYNAMIC_TYPE_LIVE_RCMD should parse natively (Degraded=false), got %+v", got)
		}
		if got.TypeLabel != "直播动态" || got.PubAction != "直播了" {
			t.Fatalf("unexpected TypeLabel/PubAction: %+v", got)
		}
		if len(got.Images) != 1 || got.Images[0].URL != "https://i0.hdslb.com/bfs/lr1.png" {
			t.Fatalf("live_rcmd cover = %+v, want normalized URL", got.Images)
		}
		if got.Card == nil || got.Card.Kind != "live" || got.Card.Label != "直播中" ||
			got.Card.Title != "合成开播动态标题" || got.Card.Desc != "音乐 · 1214人看过" ||
			got.Card.URL != "https://live.bilibili.com/1008601?live_from=85002" {
			t.Fatalf("unexpected live_rcmd Card: %+v", got.Card)
		}
		if got.Live == nil || got.Live.RoomID != 1008601 || got.Live.Title != "合成开播动态标题" ||
			got.Live.Cover != "https://i0.hdslb.com/bfs/lr1.png" || got.Live.AreaName != "音乐" ||
			got.Live.ParentAreaName != "娱乐" || got.Live.WatchedText != "1214人看过" ||
			got.Live.LiveStatus != 1 || got.Live.LiveStartTime != 1700000000 ||
			got.Live.URL != "https://live.bilibili.com/1008601?live_from=85002" {
			t.Fatalf("unexpected live_rcmd DynamicItem.Live: %+v", got.Live)
		}
	})

	t.Run("live_rcmd_malformed_degrades_gracefully", func(t *testing.T) {
		var entry rawDynamicEntry
		payload := `{"id_str":"c7","type":"DYNAMIC_TYPE_LIVE_RCMD","modules":{"module_author":{"mid":3,"name":"u"},"module_dynamic":{"major":{"type":"MAJOR_TYPE_LIVE_RCMD","live_rcmd":{"content":"{bad-json"}}}}}`
		if err := json.Unmarshal([]byte(payload), &entry); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(entry)
		if !got.Degraded || got.TypeLabel != "直播动态" || got.Live != nil {
			t.Fatalf("expected malformed live_rcmd to degrade cleanly, got %+v", got)
		}
	})
}

func TestLiveRoomPlayInfoQnFirstAcceptQnFollowUpHDRTypeAndFallbackNames(t *testing.T) {
	t.Parallel()
	// Verify fallback names for high live qn tiers.
	for qn, want := range map[int]string{
		30000: "杜比",
		25000: "原画真彩",
		20000: "4K",
		15000: "2K",
		10000: "原画",
	} {
		if got := LiveQualityFallbackName(qn); got != want {
			t.Fatalf("LiveQualityFallbackName(%d) = %q, want %q", qn, got, want)
		}
	}

	// 1. qn FIRST beats protocol: http_stream+flv at qn=10000 beats http_hls+fmp4 at qn=400.
	t.Run("qn_beats_protocol", func(t *testing.T) {
		var gotHDRType string
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotHDRType = r.URL.Query().Get("hdr_type")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id": 9301, "uid": 10001, "live_status": 1,
					"playurl_info": map[string]any{"playurl": map[string]any{
						"g_qn_desc": []map[string]any{{"qn": 10000, "desc": "原画"}, {"qn": 400, "desc": "蓝光"}},
						"stream": []map[string]any{
							{
								"protocol_name": "http_hls",
								"format": []map[string]any{{
									"format_name": "fmp4",
									"codec": []map[string]any{{
										"codec_name": "avc", "current_qn": 400, "accept_qn": []int{400},
										"base_url": "/live/400.m3u8",
										"url_info": []map[string]string{{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?t=1"}},
									}},
								}},
							},
							{
								"protocol_name": "http_stream",
								"format": []map[string]any{{
									"format_name": "flv",
									"codec": []map[string]any{{
										"codec_name": "hevc", "current_qn": 10000, "accept_qn": []int{10000, 400},
										"base_url": "/live/10000.flv",
										"url_info": []map[string]string{{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?t=2"}},
									}},
								}},
							},
						},
					}},
				},
			})
		}), -1)
		sel, err := client.LiveRoomPlayInfo(context.Background(), 9301, []string{"avc", "hevc"})
		if err != nil {
			t.Fatal(err)
		}
		if gotHDRType != "0,1" {
			t.Fatalf("expected hdr_type=0,1 in live playinfo request, got %q", gotHDRType)
		}
		if sel.Quality != 10000 || sel.Protocol != "http_stream" || sel.Format != "flv" {
			t.Fatalf("expected higher-qn FLV (10000) to beat lower-qn HLS (400), got %+v", sel)
		}
	})

	// 2. Bounded single follow-up query when accept_qn contains > 10000 (e.g. 25000 / 30000).
	t.Run("accept_qn_bounded_followup", func(t *testing.T) {
		var calls atomic.Int32
		var requestedQNs []string
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			qn := r.URL.Query().Get("qn")
			requestedQNs = append(requestedQNs, qn)
			if r.URL.Query().Get("hdr_type") != "0,1" {
				t.Errorf("missing hdr_type=0,1 on qn=%s", qn)
			}
			curQn := 10000
			if qn == "30000" {
				curQn = 30000
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id": 9302, "uid": 10001, "live_status": 1,
					"playurl_info": map[string]any{"playurl": map[string]any{
						"stream": []map[string]any{{
							"protocol_name": "http_hls",
							"format": []map[string]any{{
								"format_name": "fmp4",
								"codec": []map[string]any{{
									"codec_name": "hevc",
									"current_qn": curQn,
									"accept_qn":  []int{30000, 25000, 20000, 10000},
									"base_url":   "/live/stream.m3u8",
									"url_info": []map[string]string{
										{"host": "https://xy99.mcdn.bilivideo.cn", "extra": "?m=1"},
										{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?o=1"},
									},
								}},
							}},
						}},
					}},
				},
			})
		}), -1)
		sel, err := client.LiveRoomPlayInfo(context.Background(), 9302, []string{"avc", "hevc"})
		if err != nil {
			t.Fatal(err)
		}
		if calls.Load() != 2 || len(requestedQNs) != 2 || requestedQNs[0] != "10000" || requestedQNs[1] != "30000" {
			t.Fatalf("expected exactly 2 bounded queries [10000, 30000], got calls=%d qns=%v", calls.Load(), requestedQNs)
		}
		if sel.Quality != 30000 || sel.QualityName != "杜比" {
			t.Fatalf("expected qn=30000 (杜比), got %+v", sel)
		}
		if len(sel.URLs) != 2 || !strings.Contains(sel.URLs[0], "gotcha04") || !strings.Contains(sel.URLs[1], ".mcdn.") {
			t.Fatalf("expected official CDN before deprioritized mcdn, got %v", sel.URLs)
		}
	})

	// 3. Follow-up error gracefully preserves initial qn=10000 candidate.
	t.Run("followup_error_keeps_initial", func(t *testing.T) {
		var calls atomic.Int32
		client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if calls.Add(1) == 2 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"room_id": 9303, "uid": 10001, "live_status": 1,
					"playurl_info": map[string]any{"playurl": map[string]any{
						"stream": []map[string]any{{
							"protocol_name": "http_hls",
							"format": []map[string]any{{
								"format_name": "fmp4",
								"codec": []map[string]any{{
									"codec_name": "avc", "current_qn": 10000, "accept_qn": []int{20000, 10000},
									"base_url": "/live/10000.m3u8",
									"url_info": []map[string]string{{"host": "https://d1--cn-gotcha04.bilivideo.com", "extra": "?o=1"}},
								}},
							}},
						}},
					}},
				},
			})
		}), -1)
		sel, err := client.LiveRoomPlayInfo(context.Background(), 9303, []string{"avc"})
		if err != nil || sel.Quality != 10000 {
			t.Fatalf("expected fallback to initial qn=10000 on follow-up error, got sel=%+v err=%v", sel, err)
		}
	})
}

func TestPlayURLTargetQnCapsFutureQnDowngradeFlagAndMultiTrackDolby(t *testing.T) {
	t.Parallel()
	// 1. Unified TargetQnForSetting mapping & monotonic future QualityRank (> 127).
	for in, want := range map[string]int{
		"best":  127,
		"":      127,
		"8k":    127,
		"2160":  120,
		"4k":    120,
		"1080":  116,
		"1080p": 116,
		"112":   112,
		"80":    80,
		"720":   74,
		"64":    64,
		"480":   32,
		"360":   16,
	} {
		if got := TargetQnForSetting(in); got != want {
			t.Fatalf("TargetQnForSetting(%q) = %d, want %d", in, got, want)
		}
	}
	if !(QualityRank(130) > QualityRank(128) && QualityRank(128) > QualityRank(127) && QualityRank(127) > QualityRank(126)) {
		t.Fatalf("QualityRank must be strictly monotonic above 127: 126=%d 127=%d 128=%d 130=%d",
			QualityRank(126), QualityRank(127), QualityRank(128), QualityRank(130))
	}

	// 2. PlayURL with future qn=130, 4K=120, 1080P60=116, 1080P=80, FLAC + multi-track Dolby.
	client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"accept_quality": []int{130, 120, 116, 80},
				"accept_format":  "hdflv2_8k,hdflv2_4k,hdflv2,flv",
				"dash": map[string]any{
					"duration": 60,
					"video": []map[string]any{
						{"id": 130, "codecid": 13, "codecs": "av01.0.12M.10", "bandwidth": 20000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v130.m4s"},
						{"id": 120, "codecid": 12, "codecs": "hev1", "bandwidth": 12000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v120.m4s"},
						{"id": 116, "codecid": 7, "codecs": "avc1", "bandwidth": 6000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v116.m4s"},
						{"id": 80, "codecid": 7, "codecs": "avc1", "bandwidth": 3000000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v80.m4s"},
					},
					"audio": []map[string]any{
						{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/a192.m4s"},
						{"id": 30232, "codecs": "mp4a.40.2", "bandwidth": 132000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/a132.m4s"},
					},
					"dolby": map[string]any{
						"type": 2,
						"audio": []map[string]any{
							{"id": 30250, "codecs": "ec-3", "bandwidth": 999999, "baseUrl": ""}, // empty URL first!
							{"id": 30250, "codecs": "ec-3", "bandwidth": 256000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/dolby_low.m4s"},
							{"id": 30250, "codecs": "ec-3", "bandwidth": 512000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/dolby_high.m4s"},
						},
					},
					"flac": map[string]any{
						"display": true,
						"audio":   map[string]any{"id": 30251, "codecs": "flac", "bandwidth": 1500000, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/flac.m4s"},
					},
				},
			},
		})
	}), -1)

	// (a) Uncapped ("best" -> TargetQn=127) selects future qn=130 and isn't downgraded.
	planBest, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1001, PlaySelectionOptions{
		TargetQn:            TargetQnForSetting("best"),
		PreferLosslessAudio: false,
		PreferDolbyAudio:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if planBest.Video.Quality != 130 || planBest.Available.Downgraded {
		t.Fatalf("expected uncapped best to select future qn=130 with Downgraded=false, got %+v", planBest)
	}
	if !planBest.Available.HasDolby || !planBest.Available.HasFlac {
		t.Fatalf("expected HasDolby=true (scanning beyond empty [0]) and HasFlac=true, got %+v", planBest.Available)
	}
	if planBest.Audio == nil || planBest.Audio.Quality != 30250 || planBest.Audio.Bandwidth != 512000 {
		t.Fatalf("expected highest-bandwidth Dolby track (512000), got %+v", planBest.Audio)
	}

	// (b) User capped at "1080" (TargetQn=116) selects 116 (1080P60) with Downgraded=false
	// and AudioQuality="192k" (PreferLosslessAudio=false, PreferDolbyAudio=false) reports BestAudio=30280.
	planCap, err := client.PlayURL(context.Background(), "BV17x411w7KC", 1001, PlaySelectionOptions{
		TargetQn:            TargetQnForSetting("1080"),
		PreferLosslessAudio: false,
		PreferDolbyAudio:    false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if planCap.Video.Quality != 116 {
		t.Fatalf("expected TargetQn=116 (1080) to include 1080P60 (116), got %d", planCap.Video.Quality)
	}
	if planCap.Available.Downgraded {
		t.Fatalf("user-capped 1080 must NOT set Downgraded=true when 116 was delivered: %+v", planCap.Available)
	}
	if planCap.Audio == nil || planCap.Audio.Quality != 30280 || planCap.Available.BestAudio != 30280 {
		t.Fatalf("expected 192k mode to select 30280 with BestAudio=30280 (no false upgrade), got audio=%+v avail=%+v", planCap.Audio, planCap.Available)
	}
	if !planCap.Available.HasFlac || !planCap.Available.HasDolby {
		t.Fatalf("192k mode must still preserve HasFlac/HasDolby server flags, got %+v", planCap.Available)
	}
}

func TestLiveRoomPlayInfoFollowUpPropagatesStopErrors(t *testing.T) {
	t.Parallel()
	initialPayload := map[string]any{
		"code": 0,
		"data": map[string]any{
			"room_id":     889900,
			"uid":         445566,
			"live_status": 1,
			"playurl_info": map[string]any{
				"playurl": map[string]any{
					"g_qn_desc": []map[string]any{
						{"qn": 10000, "desc": "原画"},
						{"qn": 20000, "desc": "4K"},
					},
					"stream": []map[string]any{{
						"protocol_name": "http_stream",
						"format": []map[string]any{{
							"format_name": "flv",
							"codec": []map[string]any{{
								"codec_name": "avc",
								"current_qn": 10000,
								"accept_qn":  []int{20000, 10000},
								"base_url":   "/live/room_10000.flv",
								"url_info":   []map[string]any{{"host": "https://d1--cn-gotcha01.bilivideo.com", "extra": "?k=1"}},
							}},
						}},
					}},
				},
			},
		},
	}

	for _, tc := range []struct {
		name         string
		followStatus int
		followBody   string
		wantErrKind  string
		wantFallback bool
	}{
		{name: "http_412_risk_control", followStatus: http.StatusPreconditionFailed, wantErrKind: ErrKindRiskControl},
		{name: "http_429_rate_limited", followStatus: http.StatusTooManyRequests, wantErrKind: ErrKindRateLimited},
		{name: "auth_required_minus_101", followStatus: http.StatusOK, followBody: `{"code":-101,"message":"账号未登录"}`, wantErrKind: ErrKindAuthRequired},
		{name: "non_stop_500_falls_back_to_10000", followStatus: http.StatusInternalServerError, wantFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/xlive/web-room/v2/index/getRoomPlayInfo" {
					http.NotFound(w, r)
					return
				}
				if r.URL.Query().Get("qn") == "20000" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.followStatus)
					if tc.followBody != "" {
						_, _ = w.Write([]byte(tc.followBody))
					}
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(initialPayload)
			}), -1)
			sel, err := client.LiveRoomPlayInfo(context.Background(), 889900, []string{"avc", "hevc"})
			if tc.wantFallback {
				if err != nil {
					t.Fatalf("expected non-stop follow-up error to fall back cleanly, got err=%v", err)
				}
				if sel.Quality != 10000 {
					t.Fatalf("expected fallback to qn=10000, got %+v", sel)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected stop error %q to propagate, got fallback selection %+v", tc.wantErrKind, sel)
			}
			if !IsKind(err, tc.wantErrKind) {
				t.Fatalf("got err=%v (kind=%q), want kind=%q", err, KindOf(err), tc.wantErrKind)
			}
		})
	}
}

func TestPlayURLDurlFallbackComputesDowngradedAgainstAcceptQuality(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		rawQuality     int
		acceptQuality  []int
		targetQn       int
		wantQuality    int
		wantDowngraded bool
		wantHintSub    string
	}{
		{
			name:           "uncapped_best_downgraded_against_4k",
			rawQuality:     64,
			acceptQuality:  []int{120, 80, 64, 32},
			targetQn:       TargetQnForSetting("best"),
			wantQuality:    64,
			wantDowngraded: true,
			wantHintSub:    "(120)",
		},
		{
			name:           "capped_1080_downgraded_against_80_not_120",
			rawQuality:     64,
			acceptQuality:  []int{120, 80, 64, 32},
			targetQn:       TargetQnForSetting("1080"),
			wantQuality:    64,
			wantDowngraded: true,
			wantHintSub:    "(80)",
		},
		{
			name:           "capped_720_not_downgraded",
			rawQuality:     64,
			acceptQuality:  []int{120, 80, 64, 32},
			targetQn:       64,
			wantQuality:    64,
			wantDowngraded: false,
		},
		{
			name:           "legitimate_720_only_not_downgraded",
			rawQuality:     64,
			acceptQuality:  []int{64, 32, 16},
			targetQn:       TargetQnForSetting("best"),
			wantQuality:    64,
			wantDowngraded: false,
		},
		{
			name:           "zero_quality_defaults_to_64_and_flags_downgrade",
			rawQuality:     0,
			acceptQuality:  []int{80, 64},
			targetQn:       0,
			wantQuality:    64,
			wantDowngraded: true,
			wantHintSub:    "(80)",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/x/player/wbi/playurl" {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"quality":        tc.rawQuality,
						"timelength":     60000,
						"accept_format":  "mp4",
						"accept_quality": tc.acceptQuality,
						"durl": []map[string]any{{
							"order":  1,
							"length": 60000,
							"size":   1048576,
							"url":    "https://upos-sz-mirrorcos.bilivideo.com/synth_durl.mp4",
						}},
					},
				})
			}), -1)

			plan, err := client.PlayURL(context.Background(), "BV1durl000001", 1001, PlaySelectionOptions{
				TargetQn: tc.targetQn,
			})
			if err != nil {
				t.Fatalf("PlayURL: %v", err)
			}
			if plan.Mode != "durl" {
				t.Fatalf("Mode = %q, want durl", plan.Mode)
			}
			if plan.Video.Quality != tc.wantQuality || plan.Available.BestVideo != tc.wantQuality {
				t.Fatalf("Quality/BestVideo = (%d, %d), want %d", plan.Video.Quality, plan.Available.BestVideo, tc.wantQuality)
			}
			if plan.Available.Downgraded != tc.wantDowngraded {
				t.Fatalf("Downgraded = %v, want %v (avail=%+v)", plan.Available.Downgraded, tc.wantDowngraded, plan.Available)
			}
			if tc.wantDowngraded {
				if !strings.Contains(plan.Available.DowngradeHint, tc.wantHintSub) {
					t.Fatalf("DowngradeHint = %q, want substring %q", plan.Available.DowngradeHint, tc.wantHintSub)
				}
			} else if plan.Available.DowngradeHint != "" {
				t.Fatalf("expected empty DowngradeHint when not downgraded, got %q", plan.Available.DowngradeHint)
			}
		})
	}
}

func TestEffectiveAudioFloorRespectsPreferenceToggleAndProtectsDegradation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		localID int
		opts    PlaySelectionOptions
		avail   AvailableStreams
		want    int
	}{
		{
			name:    "local_zero_no_floor",
			localID: 0,
			opts:    PlaySelectionOptions{PreferLosslessAudio: true, PreferDolbyAudio: true},
			want:    0,
		},
		{
			name:    "flac_enabled_preserves_30251_floor",
			localID: 30251,
			opts:    PlaySelectionOptions{PreferLosslessAudio: true, PreferDolbyAudio: true},
			avail:   AvailableStreams{HasDolby: true},
			want:    30251,
		},
		{
			name:    "flac_disabled_dolby_enabled_and_available_uses_30250",
			localID: 30251,
			opts:    PlaySelectionOptions{PreferLosslessAudio: false, PreferDolbyAudio: true},
			avail:   AvailableStreams{HasDolby: true},
			want:    30250,
		},
		{
			name:    "flac_disabled_dolby_enabled_without_dolby_uses_30280",
			localID: 30251,
			opts:    PlaySelectionOptions{PreferLosslessAudio: false, PreferDolbyAudio: true},
			avail:   AvailableStreams{HasDolby: false},
			want:    30280,
		},
		{
			name:    "flac_and_dolby_disabled_uses_30280",
			localID: 30251,
			opts:    PlaySelectionOptions{PreferLosslessAudio: false, PreferDolbyAudio: false},
			avail:   AvailableStreams{HasDolby: true, HasFlac: true},
			want:    30280,
		},
		{
			name:    "dolby_enabled_preserves_30250_floor",
			localID: 30250,
			opts:    PlaySelectionOptions{PreferLosslessAudio: false, PreferDolbyAudio: true},
			avail:   AvailableStreams{HasDolby: false},
			want:    30250,
		},
		{
			name:    "dolby_disabled_uses_30280",
			localID: 30250,
			opts:    PlaySelectionOptions{PreferLosslessAudio: false, PreferDolbyAudio: false},
			avail:   AvailableStreams{HasDolby: true},
			want:    30280,
		},
		{
			name:    "dolby_disabled_lossless_enabled_uses_30280",
			localID: 30250,
			opts:    PlaySelectionOptions{PreferLosslessAudio: true, PreferDolbyAudio: false},
			avail:   AvailableStreams{HasFlac: true},
			want:    30280,
		},
		{
			name:    "standard_192k_strictly_enforced",
			localID: 30280,
			opts:    PlaySelectionOptions{PreferLosslessAudio: false, PreferDolbyAudio: false},
			want:    30280,
		},
		{
			name:    "standard_132k_strictly_enforced",
			localID: 30232,
			opts:    PlaySelectionOptions{PreferLosslessAudio: false, PreferDolbyAudio: false},
			want:    30232,
		},
		{
			name:    "standard_64k_strictly_enforced",
			localID: 30216,
			opts:    PlaySelectionOptions{PreferLosslessAudio: false, PreferDolbyAudio: false},
			want:    30216,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := EffectiveAudioFloor(tc.localID, tc.opts, tc.avail); got != tc.want {
				t.Fatalf("EffectiveAudioFloor(%d, %+v, %+v) = %d, want %d", tc.localID, tc.opts, tc.avail, got, tc.want)
			}
		})
	}
}
