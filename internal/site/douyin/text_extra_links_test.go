package douyin

import (
	"context"
	"net/http"
	"testing"
)

func TestDouyinTextExtraStructuredLinksAndAdapterPropagation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openTestDouyinCredStore(t, true)

	const (
		validSecA = "MS4wLjABAAAA_SYNTHETIC_MENTION_01"
		validSecB = "MS4wLjABAAAA_SYNTHETIC_MENTION_02"
	)

	// Caption includes an emoji before the second @mention to verify both rune and UTF-16 offsets,
	// a mention with empty sec_uid (MUST NOT be linkified), a hashtag with numeric hashtag_id,
	// a hashtag with empty hashtag_id (MUST fall back to /search/), and a duplicate hashtag.
	payload := `{
		"status_code": 0,
		"aweme_detail": {
			"aweme_id": "7300000000000000888",
			"aweme_type": 0,
			"desc": "合作记录 @创作者甲 🎉 @创作者乙 @无ID用户 #系统工程 #无编号话题 #系统工程",
			"create_time": 1763000900,
			"author": {
				"uid": "100000000009",
				"sec_uid": "MS4wLjABAAAA_SYNTHETIC_AUTHOR_09",
				"nickname": "合成主创"
			},
			"video": {
				"width": 1080,
				"height": 1920,
				"duration": 10000,
				"play_addr": {
					"width": 1080,
					"height": 1920,
					"url_list": ["https://v26-web.douyinvod.com/synthetic/text_extra_vid.mp4"]
				}
			},
			"text_extra": [
				{
					"start": 29,
					"end": 34,
					"type": 1,
					"hashtag_id": "1600000000000101",
					"hashtag_name": "系统工程"
				},
				{
					"start": 5,
					"end": 10,
					"type": 0,
					"sec_uid": "` + validSecA + `"
				},
				{
					"start": 14,
					"end": 19,
					"type": 0,
					"sec_uid": "` + validSecB + `"
				},
				{
					"start": 19,
					"end": 25,
					"type": 0,
					"sec_uid": ""
				},
				{
					"start": 19,
					"end": 25,
					"type": 0,
					"sec_uid": "../evil_sec_uid"
				},
				{
					"start": 35,
					"end": 41,
					"type": 1,
					"hashtag_id": "",
					"hashtag_name": "无编号话题"
				},
				{
					"start": 42,
					"end": 47,
					"type": 1,
					"hashtag_id": 1600000000000101,
					"hashtag_name": "系统工程"
				}
			]
		}
	}`

	client := NewClient(ClientOptions{
		CredStore:   store,
		MinInterval: -1,
		Entropy:     newDeterministicEntropy(0x41),
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(http.StatusOK, payload, nil), nil
		}),
	})

	work, err := client.GetWorkDetail(ctx, "7300000000000000888", StreamSelectOptions{PreferredCodec: "avc"})
	if err != nil {
		t.Fatalf("GetWorkDetail: %v", err)
	}

	want := [][2]string{
		{"@创作者甲", "https://www.douyin.com/user/" + validSecA},
		{"@创作者乙", "https://www.douyin.com/user/" + validSecB},
		{"#系统工程", "https://www.douyin.com/hashtag/1600000000000101"},
		{"#无编号话题", "https://www.douyin.com/search/%E6%97%A0%E7%BC%96%E5%8F%B7%E8%AF%9D%E9%A2%98?type=general"},
	}
	if len(work.Links) != len(want) {
		t.Fatalf("len(work.Links) = %d, want %d: %+v", len(work.Links), len(want), work.Links)
	}
	for i, w := range want {
		if work.Links[i].Label != w[0] || work.Links[i].URL != w[1] {
			t.Fatalf("work.Links[%d] = %+v, want %+v", i, work.Links[i], w)
		}
	}
	// Verify empty/malformed sec_uid mentions were NEVER linkified.
	for _, l := range work.Links {
		if l.Label == "@无ID用户" {
			t.Fatalf("empty sec_uid mention must never be linkified: %+v", work.Links)
		}
	}

	// Verify Adapter.PlanDownload propagates work.Links onto site.DownloadPlan.
	adapter := NewAdapter(client)
	plan, err := adapter.PlanDownload(ctx, "7300000000000000888", 1)
	if err != nil {
		t.Fatalf("PlanDownload: %v", err)
	}
	if len(plan.Links) != len(want) || plan.Links[0].URL != want[0][1] || plan.Links[2].URL != want[2][1] {
		t.Fatalf("plan.Links = %+v, want %+v", plan.Links, want)
	}
}
