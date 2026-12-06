package download

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestEnqueueAndExecuteDynamicRejectsLiveRcmd(t *testing.T) {
	t.Parallel()
	inner := `{"live_play_info":{"room_id":880011,"title":"合成开播推送","cover":"http://i0.hdslb.com/bfs/live/rcmd.jpg","link":"//live.bilibili.com/880011?live_from=85002","area_name":"娱乐","live_status":1,"watched_show":{"text_large":"100人看过"}}}`
	mux := http.NewServeMux()
	mux.HandleFunc("/x/polymer/web-dynamic/v1/detail", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"item": map[string]any{
					"id_str": "900000000000008801",
					"type":   "DYNAMIC_TYPE_LIVE_RCMD",
					"modules": map[string]any{
						"module_author": map[string]any{"mid": 70001, "name": "合成主播", "pub_ts": 1710000000, "pub_action": "直播了"},
						"module_dynamic": map[string]any{
							"major": map[string]any{
								"type":      "MAJOR_TYPE_LIVE_RCMD",
								"live_rcmd": map[string]any{"content": inner},
							},
						},
					},
				},
			},
		})
	})

	mgr, libStore, _ := setupDownloadEnv(t, mux, 1)
	ctx := context.Background()

	// 1. Pre-supplied DYNAMIC_TYPE_LIVE_RCMD item is rejected before creating a task.
	for _, rawType := range []string{"DYNAMIC_TYPE_LIVE_RCMD", " dynamic_type_live_rcmd "} {
		_, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{
			DynamicID: "900000000000008800",
			Item: &bilibili.DynamicItem{
				ID:     "900000000000008800",
				Type:   rawType,
				Title:  "合成开播推送",
				Author: bilibili.AuthorInfo{Mid: 70001, Name: "合成主播"},
			},
		})
		if err == nil || site.KindOf(err) != site.ErrKindUnsupportedLink {
			t.Fatalf("EnqueueDynamic(Item type=%q) = %v, want ErrKindUnsupportedLink", rawType, err)
		}
	}

	// 2. Fetching DYNAMIC_TYPE_LIVE_RCMD via DynamicDetail is also rejected at EnqueueDynamic.
	if _, err := mgr.EnqueueDynamic(ctx, DynamicEnqueueRequest{DynamicID: "900000000000008801"}); err == nil || site.KindOf(err) != site.ErrKindUnsupportedLink {
		t.Fatalf("EnqueueDynamic(fetch live_rcmd) = %v, want ErrKindUnsupportedLink", err)
	}

	// 3. Direct executeDynamicTask guard rejects stale queued LIVE_RCMD without saving a partial item.
	directTask := Task{
		TaskID:   "direct-live-rcmd",
		Site:     "bilibili",
		Kind:     "dynamic",
		TargetID: "900000000000008801",
		ItemKey:  library.CanonicalItemKey("bilibili", "dynamic", "900000000000008801"),
	}
	if err := mgr.executeDynamicTask(ctx, &directTask); err == nil || site.KindOf(err) != site.ErrKindUnsupportedLink {
		t.Fatalf("executeDynamicTask(live_rcmd) = %v, want ErrKindUnsupportedLink", err)
	}

	tasks, err := mgr.ListTasks()
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 0 {
		t.Fatalf("expected 0 tasks created for LIVE_RCMD, got %+v", tasks)
	}
	if _, ok, err := libStore.GetItem(library.CanonicalItemKey("bilibili", "dynamic", "900000000000008801")); err != nil || ok {
		t.Fatalf("LIVE_RCMD must not create any library item, got ok=%v err=%v", ok, err)
	}
}
