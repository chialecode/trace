package bilibili

import (
	"encoding/json"
	"testing"
)

func TestParseLiveRcmdDynamicVariants(t *testing.T) {
	t.Parallel()
	t.Run("parent_area_and_watched_fallbacks_string_numbers", func(t *testing.T) {
		inner := `{
			"live_play_info": {
				"room_id": "224466",
				"title": "合成深夜杂谈",
				"cover": "//i0.hdslb.com/bfs/live/room224466.jpg@640w.webp",
				"link": "",
				"area_name": "",
				"parent_area_name": "电台",
				"live_status": "2",
				"live_start_time": "1710001234",
				"watched_show": {
					"text_large": "",
					"text_small": "",
					"num": 356
				}
			}
		}`
		innerBytes, err := json.Marshal(inner)
		if err != nil {
			t.Fatal(err)
		}
		rawJSON := `{
			"id_str": "900000000000001001",
			"type": "DYNAMIC_TYPE_LIVE_RCMD",
			"modules": {
				"module_author": {"mid": 10001, "name": "合成主播A", "pub_ts": 1710001834, "pub_action": "直播了"},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_LIVE_RCMD",
						"live_rcmd": {"content": ` + string(innerBytes) + `}
					}
				}
			}
		}`
		var raw rawDynamicEntry
		if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(raw)
		if got.Degraded {
			t.Fatalf("expected Degraded=false, got %+v", got)
		}
		if got.TypeLabel != "直播动态" || got.PubAction != "直播了" {
			t.Fatalf("unexpected TypeLabel=%q PubAction=%q", got.TypeLabel, got.PubAction)
		}
		if got.Live == nil {
			t.Fatalf("expected non-nil DynamicItem.Live")
		}
		if got.Live.RoomID != 224466 || got.Live.LiveStatus != 2 || got.Live.LiveStartTime != 1710001234 {
			t.Fatalf("unexpected Live numeric fields: %+v", got.Live)
		}
		if got.Live.AreaName != "电台" || got.Live.ParentAreaName != "电台" || got.Live.WatchedText != "356人看过" {
			t.Fatalf("unexpected Live area/watched fallback: %+v", got.Live)
		}
		if got.Live.Cover != "https://i0.hdslb.com/bfs/live/room224466.jpg" {
			t.Fatalf("unexpected Live.Cover = %q", got.Live.Cover)
		}
		if got.Live.URL != "https://live.bilibili.com/224466" {
			t.Fatalf("expected fallback Live.URL, got %q", got.Live.URL)
		}
		if got.Card == nil || got.Card.Kind != "live" || got.Card.Label != "轮播中" ||
			got.Card.Desc != "电台 · 356人看过" || got.Card.URL != "https://live.bilibili.com/224466" {
			t.Fatalf("unexpected Card: %+v", got.Card)
		}
	})

	t.Run("extract_room_id_from_link_and_offline_status", func(t *testing.T) {
		inner := `{
			"live_play_info": {
				"title": "合成离线回看测试",
				"cover": "http://i0.hdslb.com/bfs/live/offline.png",
				"link": "https://live.bilibili.com/778800?live_from=85002",
				"area_name": "知识",
				"live_status": 0,
				"watched_show": {"text_small": "88人看过"}
			}
		}`
		innerBytes, err := json.Marshal(inner)
		if err != nil {
			t.Fatal(err)
		}
		rawJSON := `{
			"id_str": "900000000000001002",
			"type": "DYNAMIC_TYPE_LIVE_RCMD",
			"modules": {
				"module_author": {"mid": 10002, "name": "合成主播B", "pub_ts": 1710002000},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_LIVE_RCMD",
						"live_rcmd": {"content": ` + string(innerBytes) + `}
					}
				}
			}
		}`
		var raw rawDynamicEntry
		if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(raw)
		if got.Degraded || got.Live == nil || got.Live.RoomID != 778800 || got.Live.LiveStatus != 0 {
			t.Fatalf("unexpected parsed offline live_rcmd: %+v", got)
		}
		if got.Card == nil || got.Card.Label != "直播" || got.Card.Desc != "知识 · 88人看过" {
			t.Fatalf("unexpected offline live_rcmd Card: %+v", got.Card)
		}
	})

	t.Run("forwarded_live_rcmd_origin_parses_natively", func(t *testing.T) {
		inner := `{"live_play_info":{"room_id":554433,"title":"合成原直播间","cover":"http://i0.hdslb.com/bfs/live/orig.jpg@300w.webp","link":"//live.bilibili.com/554433?live_from=85002","area_name":"单机游戏","live_status":1,"watched_show":{"text_large":"2048人看过"}}}`
		innerBytes, err := json.Marshal(inner)
		if err != nil {
			t.Fatal(err)
		}
		rawJSON := `{
			"id_str": "900000000000001003",
			"type": "DYNAMIC_TYPE_FORWARD",
			"modules": {
				"module_author": {"mid": 10003, "name": "合成转发UP", "pub_ts": 1710003000},
				"module_dynamic": {"desc": {"text": "快来看开播！"}}
			},
			"orig": {
				"id_str": "900000000000001004",
				"type": "DYNAMIC_TYPE_LIVE_RCMD",
				"modules": {
					"module_author": {"mid": 10004, "name": "合成开播UP", "pub_ts": 1710002900, "pub_action": "直播了"},
					"module_dynamic": {
						"major": {
							"type": "MAJOR_TYPE_LIVE_RCMD",
							"live_rcmd": {"content": ` + string(innerBytes) + `}
						}
					}
				}
			}
		}`
		var raw rawDynamicEntry
		if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(raw)
		if got.Origin == nil || got.Origin.Degraded || got.Origin.TypeLabel != "直播动态" {
			t.Fatalf("expected non-degraded forwarded LIVE_RCMD origin, got %+v", got.Origin)
		}
		if got.Origin.Live == nil || got.Origin.Live.RoomID != 554433 || got.Origin.Card == nil || got.Origin.Card.Desc != "单机游戏 · 2048人看过" {
			t.Fatalf("unexpected forwarded origin live metadata: %+v", got.Origin)
		}
	})
}

func TestParseLiveShareDynamicOfflineFallback(t *testing.T) {
	t.Parallel()
	rawJSON := `{
		"id_str": "900000000000001005",
		"type": "DYNAMIC_TYPE_LIVE",
		"modules": {
			"module_author": {"mid": 10005, "name": "合成分享者", "pub_ts": 1710004000},
			"module_dynamic": {
				"desc": {"text": "分享一个合成直播间"},
				"major": {
					"type": "MAJOR_TYPE_LIVE",
					"live": {
						"id": 332211,
						"title": "合成音乐电台",
						"cover": "http://i0.hdslb.com/bfs/live/share.jpg",
						"desc_first": "音乐",
						"desc_second": "已下播",
						"live_state": 0
					}
				}
			}
		}
	}`
	var raw rawDynamicEntry
	if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
		t.Fatal(err)
	}
	got := parseDynamicEntry(raw)
	if got.Degraded || got.TypeLabel != "直播分享" {
		t.Fatalf("unexpected DYNAMIC_TYPE_LIVE result: %+v", got)
	}
	if got.Text != "分享一个合成直播间" {
		t.Fatalf("expected user commentary text preserved, got %q", got.Text)
	}
	if got.Live == nil || got.Live.RoomID != 332211 || got.Live.LiveStatus != 0 || got.Live.URL != "https://live.bilibili.com/332211" {
		t.Fatalf("unexpected Live struct: %+v", got.Live)
	}
	if got.Card == nil || got.Card.Kind != "live" || got.Card.Label != "直播" || got.Card.Desc != "音乐 · 已下播" {
		t.Fatalf("unexpected Card: %+v", got.Card)
	}
}

func TestParseLiveDynamicToleratesEmptyNonNumericAndNegativeFields(t *testing.T) {
	t.Parallel()
	t.Run("live_rcmd_empty_and_placeholder_numeric_strings", func(t *testing.T) {
		inner := `{
			"live_play_info": {
				"room_id": "",
				"title": "合成容错直播",
				"cover": "http://i0.hdslb.com/bfs/live/tolerant.jpg",
				"link": "//live.bilibili.com/665544?live_from=85002",
				"area_name": "聊天",
				"live_status": "--",
				"live_start_time": "",
				"watched_show": {"text_large": "", "text_small": "", "num": "--"}
			}
		}`
		innerBytes, err := json.Marshal(inner)
		if err != nil {
			t.Fatal(err)
		}
		rawJSON := `{
			"id_str": "900000000000001006",
			"type": "DYNAMIC_TYPE_LIVE_RCMD",
			"modules": {
				"module_author": {"mid": 10006, "name": "合成容错UP", "pub_ts": 1710005000},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_LIVE_RCMD",
						"live_rcmd": {"content": ` + string(innerBytes) + `}
					}
				}
			}
		}`
		var raw rawDynamicEntry
		if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(raw)
		if got.Degraded || got.Live == nil {
			t.Fatalf("empty/placeholder optional numeric fields must not degrade live_rcmd: %+v", got)
		}
		if got.Live.RoomID != 665544 || got.Live.LiveStatus != 0 || got.Live.LiveStartTime != 0 || got.Live.WatchedText != "" {
			t.Fatalf("unexpected tolerant live_rcmd Live fields: %+v", got.Live)
		}
		if got.Card == nil || got.Card.Kind != "live" || got.Card.Desc != "聊天" {
			t.Fatalf("unexpected tolerant live_rcmd Card: %+v", got.Card)
		}
	})

	t.Run("major_live_empty_state_and_id_does_not_fail_page_unmarshal", func(t *testing.T) {
		rawJSON := `{
			"id_str": "900000000000001007",
			"type": "DYNAMIC_TYPE_LIVE",
			"modules": {
				"module_author": {"mid": 10007, "name": "合成分享UP", "pub_ts": 1710005100},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_LIVE",
						"live": {
							"id": "",
							"title": "合成直播分享容错",
							"cover": "http://i0.hdslb.com/bfs/live/share_tolerant.jpg",
							"jump_url": "//live.bilibili.com/776655",
							"desc_first": "娱乐",
							"live_state": ""
						}
					}
				}
			}
		}`
		var raw rawDynamicEntry
		if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
			t.Fatalf("empty major.live id/live_state must not fail unmarshal: %v", err)
		}
		got := parseDynamicEntry(raw)
		if got.Degraded || got.Live == nil || got.Live.RoomID != 776655 || got.Live.LiveStatus != 0 {
			t.Fatalf("unexpected tolerant major.live result: %+v", got)
		}
	})

	t.Run("negative_room_id_and_start_time_clamped_to_zero", func(t *testing.T) {
		inner := `{"live_play_info":{"room_id":-42,"title":"负值测试","cover":"http://i0.hdslb.com/bfs/live/neg.jpg","link":"","live_status":1,"live_start_time":-999}}`
		innerBytes, err := json.Marshal(inner)
		if err != nil {
			t.Fatal(err)
		}
		rawRcmdJSON := `{
			"id_str": "900000000000001008",
			"type": "DYNAMIC_TYPE_LIVE_RCMD",
			"modules": {
				"module_author": {"mid": 10008, "name": "负值测试UP", "pub_ts": 1710005200},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_LIVE_RCMD",
						"live_rcmd": {"content": ` + string(innerBytes) + `}
					}
				}
			}
		}`
		var rawRcmd rawDynamicEntry
		if err := json.Unmarshal([]byte(rawRcmdJSON), &rawRcmd); err != nil {
			t.Fatal(err)
		}
		gotRcmd := parseDynamicEntry(rawRcmd)
		if gotRcmd.Live == nil || gotRcmd.Live.RoomID != 0 || gotRcmd.Live.LiveStartTime != 0 {
			t.Fatalf("negative live_rcmd room_id/live_start_time must clamp to 0: %+v", gotRcmd.Live)
		}

		rawShareJSON := `{
			"id_str": "900000000000001009",
			"type": "DYNAMIC_TYPE_LIVE",
			"modules": {
				"module_author": {"mid": 10009, "name": "负值分享UP", "pub_ts": 1710005300},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_LIVE",
						"live": {"id": -10, "title": "负值分享", "jump_url": ""}
					}
				}
			}
		}`
		var rawShare rawDynamicEntry
		if err := json.Unmarshal([]byte(rawShareJSON), &rawShare); err != nil {
			t.Fatal(err)
		}
		gotShare := parseDynamicEntry(rawShare)
		if gotShare.Live == nil || gotShare.Live.RoomID != 0 {
			t.Fatalf("negative major.live id must clamp to 0: %+v", gotShare.Live)
		}
	})

	t.Run("broken_live_major_with_non_live_additional_still_degrades", func(t *testing.T) {
		rawJSON := `{
			"id_str": "900000000000001010",
			"type": "DYNAMIC_TYPE_LIVE_RCMD",
			"modules": {
				"module_author": {"mid": 10010, "name": "损坏负载UP", "pub_ts": 1710005400},
				"module_dynamic": {
					"major": {
						"type": "MAJOR_TYPE_LIVE_RCMD",
						"live_rcmd": {"content": "{bad-json"}
					},
					"additional": {
						"type": "ADDITIONAL_TYPE_COMMON",
						"common": {
							"head_text": "相关活动",
							"title": "活动链接",
							"jump_url": "https://www.bilibili.com/blackboard/synth-event.html"
						}
					}
				}
			}
		}`
		var raw rawDynamicEntry
		if err := json.Unmarshal([]byte(rawJSON), &raw); err != nil {
			t.Fatal(err)
		}
		got := parseDynamicEntry(raw)
		if !got.Degraded || got.Live != nil {
			t.Fatalf("broken live_rcmd with non-live additional card must still set Degraded=true: %+v", got)
		}
		if got.Card == nil || got.Card.Kind != "webpage" {
			t.Fatalf("expected non-live additional card preserved, got %+v", got.Card)
		}
	})
}
