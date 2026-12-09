package bilibili

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
)

func TestVideoDetailRejectsInvalidIDsLocallyWithZeroHTTP(t *testing.T) {
	t.Parallel()
	var hits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/nav", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"isLogin": true,
				"mid":     12345,
				"uname":   "TestUser",
				"wbi_img": map[string]string{
					"img_url": "https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png",
					"sub_url": "https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png",
				},
			},
		})
	})
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":  "BV17x411w7KC",
				"aid":   170001,
				"title": "Valid Video",
				"cid":   9001,
			},
		})
	})

	client, _, _ := newTestLoggedClient(t, mux, -1)
	ctx := context.Background()

	invalidIDs := []string{
		"",
		"   ",
		"legacy_a1b2c3d4e5f6",
		"LEGACY_1234567890AB",
		"video:legacy_a1b2c3d4e5f6",
		"local_deadbeef",
		"BV1",
		"BV2abc12345",
		"BV1_invalid",
		"av",
		"av0",
		"avabc",
		"0",
		"-123",
		"https://www.bilibili.com/video/BV17x411w7KC",
		"not a video id",
	}
	for _, id := range invalidIDs {
		_, err := client.VideoDetail(ctx, id)
		if !IsKind(err, ErrKindBadRequest) {
			t.Fatalf("VideoDetail(%q): err=%v, want ErrKindBadRequest", id, err)
		}
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("expected 0 HTTP requests for invalid video IDs, got %d", got)
	}

	// Positive controls: valid BVID, avID, and numeric AID still hit /x/web-interface/wbi/view.
	for _, validID := range []string{"BV17x411w7KC", "av170001", "170001"} {
		vd, err := client.VideoDetail(ctx, validID)
		if err != nil || vd.BVID != "BV17x411w7KC" {
			t.Fatalf("VideoDetail(%q) failed: vd=%+v err=%v", validID, vd, err)
		}
	}
	if got := hits.Load(); got == 0 {
		t.Fatal("expected positive-control valid IDs to issue HTTP requests")
	}
}
