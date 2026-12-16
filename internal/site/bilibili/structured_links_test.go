package bilibili

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestParseDynamicRichTextNodesTopicAndCardLinks(t *testing.T) {
	t.Parallel()
	t.Run("desc rich_text_nodes + topic + additional card + unsafe rejection", func(t *testing.T) {
		rawJSON := `{
			"id_str": "910000000000000001",
			"type": "DYNAMIC_TYPE_WORD",
			"modules": {
				"module_author": {"mid": 10001, "name": "合成UP主", "pub_ts": 1710000000},
				"module_dynamic": {
					"topic": {
						"id": 884422,
						"name": "合成动态话题",
						"jump_url": "//m.bilibili.com/topic-detail?topic_id=884422"
					},
					"desc": {
						"text": "感谢 @合作UP主 分享 网页链接 BV1xx411c7mD #活动标签# 投票 番剧",
						"rich_text_nodes": [
							{"type": "RICH_TEXT_NODE_TYPE_TEXT", "text": "感谢 "},
							{"type": "RICH_TEXT_NODE_TYPE_AT", "text": "@合作UP主 ", "rid": "20002"},
							{"type": "RICH_TEXT_NODE_TYPE_AT", "text": "@非法UID", "rid": "not-a-number"},
							{"type": "RICH_TEXT_NODE_TYPE_WEB", "text": "网页链接", "jump_url": "http://b23.tv/synthWeb01"},
							{"type": "RICH_TEXT_NODE_TYPE_WEB", "text": "危险脚本", "jump_url": "javascript:alert(1)"},
							{"type": "RICH_TEXT_NODE_TYPE_WEB", "text": "原始CDN拒绝", "jump_url": "https://i0.hdslb.com/bfs/archive/raw.jpg"},
							{"type": "RICH_TEXT_NODE_TYPE_WEB", "text": "带凭证拒绝", "jump_url": "https://www.bilibili.com/video/BV1xx411c7mD?SESSDATA=syn_secret"},
							{"type": "RICH_TEXT_NODE_TYPE_BV", "text": "BV1xx411c7mD", "rid": "BV1xx411c7mD", "jump_url": "//www.bilibili.com/video/BV1xx411c7mD/"},
							{"type": "RICH_TEXT_NODE_TYPE_TOPIC", "text": "#活动标签#", "jump_url": "https://search.bilibili.com/all?keyword=synth"},
							{"type": "RICH_TEXT_NODE_TYPE_VOTE", "text": "投票", "jump_url": "//t.bilibili.com/vote/h5/index/#/result?vote_id=1234"},
							{"type": "RICH_TEXT_NODE_TYPE_OGV_SEASON", "text": "番剧", "jump_url": "http://www.bilibili.com/bangumi/play/ss12345"}
						]
					},
					"additional": {
						"type": "ADDITIONAL_TYPE_COMMON",
						"common": {
							"head_text": "相关游戏",
							"title": "合成推荐卡片",
							"desc1": "卡片描述",
							"jump_url": "//www.bilibili.com/blackboard/synth-card.html"
						}
					}
				}
			}
		}`
		var raw rawDynamicEntry
		if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		item := parseDynamicEntry(raw)

		wantLinks := [][2]string{
			{"@合作UP主", "https://space.bilibili.com/20002"},
			{"网页链接", "https://b23.tv/synthWeb01"},
			{"BV1xx411c7mD", "https://www.bilibili.com/video/BV1xx411c7mD/"},
			{"#活动标签#", "https://search.bilibili.com/all?keyword=synth"},
			{"投票", "https://t.bilibili.com/vote/h5/index/"},
			{"番剧", "https://www.bilibili.com/bangumi/play/ss12345"},
			{"#合成动态话题#", "https://m.bilibili.com/topic-detail?topic_id=884422"},
			{"合成推荐卡片", "https://www.bilibili.com/blackboard/synth-card.html"},
		}
		if len(item.Links) != len(wantLinks) {
			t.Fatalf("len(item.Links) = %d, want %d: %+v", len(item.Links), len(wantLinks), item.Links)
		}
		for i, w := range wantLinks {
			if item.Links[i].Label != w[0] || item.Links[i].URL != w[1] {
				t.Fatalf("Links[%d] = %+v, want %+v", i, item.Links[i], w)
			}
		}
		if item.Card == nil || item.Card.URL != "https://www.bilibili.com/blackboard/synth-card.html" || item.Card.Title != "合成推荐卡片" {
			t.Fatalf("item.Card = %+v", item.Card)
		}
	})

	t.Run("upgrades http short-link domains to https", func(t *testing.T) {
		for _, host := range []string{"b23.tv", "acg.tv", "bili2233.cn", "bili22.cn", "bili23.cn", "bili33.cn"} {
			got := normalizeBilibiliSafeWebURL("http://" + host + "/synthCode")
			want := "https://" + host + "/synthCode"
			if got != want {
				t.Fatalf("normalizeBilibiliSafeWebURL(http://%s/synthCode) = %q, want %q", host, got, want)
			}
		}
	})

	t.Run("opus rich_text_nodes and degraded article/live major cards", func(t *testing.T) {
		rawJSON := `{
			"id_str": "910000000000000002",
			"type": "DYNAMIC_TYPE_ARTICLE",
			"modules": {
				"module_author": {"mid": 10001, "name": "合成UP主", "pub_ts": 1710000010},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_OPUS",
						"opus": {
							"title": "合成图文专栏",
							"summary": {
								"text": "提及 @数值UID",
								"rich_text_nodes": [
									{"type": "RICH_TEXT_NODE_TYPE_AT", "text": "@数值UID", "rid": 30003}
								]
							}
						},
						"article": {
							"id": 556677,
							"title": "合成专栏标题",
							"desc": "专栏摘要"
						}
					}
				}
			}
		}`
		var raw rawDynamicEntry
		if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		item := parseDynamicEntry(raw)
		if len(item.Links) != 2 ||
			item.Links[0].URL != "https://space.bilibili.com/30003" ||
			item.Links[1].URL != "https://www.bilibili.com/read/cv556677" {
			t.Fatalf("unexpected opus/article links: %+v", item.Links)
		}
		if item.Card == nil || item.Card.Kind != "article" || item.Card.URL != "https://www.bilibili.com/read/cv556677" {
			t.Fatalf("unexpected article card: %+v", item.Card)
		}
	})

	t.Run("forward dynamic isolates origin links from outer links", func(t *testing.T) {
		rawJSON := `{
			"id_str": "910000000000000003",
			"type": "DYNAMIC_TYPE_FORWARD",
			"modules": {
				"module_author": {"mid": 10001, "name": "转发UP", "pub_ts": 1710000020},
				"module_dynamic": {
					"desc": {
						"text": "转发给 @外层用户",
						"rich_text_nodes": [
							{"type": "RICH_TEXT_NODE_TYPE_AT", "text": "@外层用户", "rid": "40001"}
						]
					}
				}
			},
			"orig": {
				"id_str": "910000000000000004",
				"type": "DYNAMIC_TYPE_WORD",
				"modules": {
					"module_author": {"mid": 10002, "name": "原创UP", "pub_ts": 1710000015},
					"module_dynamic": {
						"desc": {
							"text": "原动态提及 @内层用户",
							"rich_text_nodes": [
								{"type": "RICH_TEXT_NODE_TYPE_AT", "text": "@内层用户", "rid": "40002"}
							]
						}
					}
				}
			}
		}`
		var raw rawDynamicEntry
		if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		item := parseDynamicEntry(raw)
		if len(item.Links) != 1 || item.Links[0].URL != "https://space.bilibili.com/40001" {
			t.Fatalf("outer Links = %+v", item.Links)
		}
		if item.Origin == nil || len(item.Origin.Links) != 1 || item.Origin.Links[0].URL != "https://space.bilibili.com/40002" {
			t.Fatalf("origin Links = %+v", item.Origin)
		}
	})
}

func TestVideoDetailDescV2LinksAndStaffTitleZeroExtraRequests(t *testing.T) {
	t.Parallel()
	var totalRequests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		totalRequests.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":  "BV1co411w7KC",
				"aid":   123456,
				"title": "联合投稿合成视频",
				"desc":  "感谢 @联合剪辑师 与 @特邀嘉宾 参与制作",
				"desc_v2": []map[string]any{
					{"raw_text": "感谢 ", "type": 1, "biz_id": 0},
					{"raw_text": "联合剪辑师", "type": 2, "biz_id": 500001},
					{"raw_text": " 与 ", "type": 1, "biz_id": 0},
					{"raw_text": "@特邀嘉宾", "type": 2, "biz_id": "500002"},
					{"raw_text": " 重复提及 ", "type": 1, "biz_id": 0},
					{"raw_text": "联合剪辑师", "type": 2, "biz_id": 500001},
					{"raw_text": " 无效ID", "type": 2, "biz_id": 0},
				},
				"cid":   999,
				"owner": map[string]any{"mid": 888, "name": "主UP主"},
				"staff": []map[string]any{
					{"mid": 888, "title": "UP主", "name": "主UP主", "face": "//i0.hdslb.com/bfs/face/main.jpg"},
					{"mid": 500001, "title": "剪辑", "name": "联合剪辑师", "face": "//i0.hdslb.com/bfs/face/edit.jpg"},
					{"mid": 500002, "title": "参演", "name": "特邀嘉宾", "face": "//i0.hdslb.com/bfs/face/guest.jpg"},
				},
			},
		})
	})

	client, _, _ := newTestLoggedClient(t, mux, -1)
	vd, err := client.VideoDetail(context.Background(), "BV1co411w7KC")
	if err != nil {
		t.Fatalf("VideoDetail: %v", err)
	}
	if got := totalRequests.Load(); got != 1 {
		t.Fatalf("VideoDetail issued %d requests, want exactly 1 (zero extra API calls)", got)
	}
	if len(vd.Links) != 2 ||
		vd.Links[0].Label != "@联合剪辑师" || vd.Links[0].URL != "https://space.bilibili.com/500001" ||
		vd.Links[1].Label != "@特邀嘉宾" || vd.Links[1].URL != "https://space.bilibili.com/500002" {
		t.Fatalf("VideoDetail.Links = %+v", vd.Links)
	}
	if len(vd.Staff) != 3 ||
		vd.Staff[0].Title != "UP主" ||
		vd.Staff[1].Title != "剪辑" ||
		vd.Staff[2].Title != "参演" {
		t.Fatalf("VideoDetail.Staff = %+v", vd.Staff)
	}
}
