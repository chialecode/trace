package weibo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"trace.invalid/trace/internal/site"
)

func TestListFavoritesTopLevelTombstonesAndRetweetDistinction(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/ajax/favorites/all_fav" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.URL.Query().Get("page") {
		case "1":
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"data": {
					"total_number": 9,
					"status": [
						{
							"idstr": "5000000000003001",
							"mblogid": "O00003001",
							"text_raw": "正常收藏微博一",
							"user": {"idstr": "1000000010", "screen_name": "正常博主"}
						},
						{
							"idstr": "5000000000003002",
							"deleted": "1",
							"text": "抱歉，此微博已被作者删除。查看帮助：<a href=\"https://help.weibo.com/faq/q/358\">http://t.cn/SYNTHHELP</a>",
							"user": null
						},
						{
							"id": 990001,
							"favorited_time": "Sat Nov 21 20:00:00 +0800 2026",
							"status": {
								"idstr": "5000000000003003",
								"deleted": "1",
								"text_raw": "抱歉，此微博已被作者删除"
							}
						},
						{
							"idstr": "5000000000003004",
							"mblogid": "O00003004",
							"text_raw": "抱歉，作者已设置仅展示半年内微博，此微博已不可见。",
							"user": {"idstr": "1000000011", "screen_name": "半年可见博主"}
						},
						{
							"idstr": "5000000000003005",
							"deleted": "1",
							"text_raw": "由于作者设置，你暂时没有这条微博的查看权限",
							"user": null
						},
						{
							"idstr": "5000000000003006",
							"text_raw": "目前内容暂不可见",
							"user": {"idstr": "1000000012", "screen_name": "受限博主"}
						},
						{
							"mid": 5000000000003007,
							"text_raw": "该微博因被多人举报，暂不可查看",
							"user": null
						},
						{
							"idstr": "5000000000003008",
							"mblogid": "O00003008",
							"text_raw": "外层转发正常，仅原博被删",
							"user": {"idstr": "1000000013", "screen_name": "转发者"},
							"retweeted_status": {
								"idstr": "5000000000009999",
								"deleted": "1",
								"text_raw": "抱歉，此微博已被作者删除"
							}
						}
					]
				}
			}`))
		case "2":
			// Page 2 has a duplicate tombstone (3002) and one new deleted tombstone (3009).
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"data": {
					"total_number": 9,
					"status": [
						{"idstr": "5000000000003002", "deleted": "1", "text_raw": "抱歉，此微博已被作者删除"},
						{"idstr": "5000000000003009", "user": null, "text_raw": "该微博不存在"}
					]
				}
			}`))
		default:
			_, _ = w.Write([]byte(`{"ok":1,"data":{"total_number":9,"status":[]}}`))
		}
	}))
	defer srv.Close()

	client := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_TOMB"))
	seen := make(map[string]bool)

	p1, err := client.ListFavorites(context.Background(), "1000000001", 1, seen)
	if err != nil {
		t.Fatalf("ListFavorites page 1 failed: %v", err)
	}
	if !p1.HasMore || p1.NextPage != 2 {
		t.Fatalf("page 1 pagination = (hasMore=%v, nextPage=%d), want (true, 2)", p1.HasMore, p1.NextPage)
	}

	// Only normal post 3001 and valid retweet 3008 remain in Posts!
	if len(p1.Posts) != 2 || p1.Posts[0].Mid != "5000000000003001" || p1.Posts[1].Mid != "5000000000003008" {
		t.Fatalf("page 1 Posts = %+v", p1.Posts)
	}
	rt := p1.Posts[1]
	if !rt.IsRetweet || rt.Retweeted == nil || !rt.Retweeted.Unavailable || rt.Retweeted.UnavailableKind != site.ErrKindUnavailable {
		t.Fatalf("retweet with deleted origin must stay in Posts with unavailable child: %+v", rt.Retweeted)
	}

	// All 6 top-level unavailable/deleted entries are preserved in Tombstones with accurate classification.
	if len(p1.Tombstones) != 6 {
		t.Fatalf("len(page 1 Tombstones) = %d, want 6: %+v", len(p1.Tombstones), p1.Tombstones)
	}
	wantP1 := []struct {
		id    string
		kind  site.AccountTombstoneKind
		uKind string
	}{
		{"5000000000003002", site.AccountTombstoneDeleted, site.ErrKindUnavailable},
		{"5000000000003003", site.AccountTombstoneDeleted, site.ErrKindUnavailable},
		{"5000000000003004", site.AccountTombstonePrivateOrUnavailable, site.ErrKindForbidden},
		{"5000000000003005", site.AccountTombstonePrivateOrUnavailable, site.ErrKindForbidden},
		{"5000000000003006", site.AccountTombstonePrivateOrUnavailable, site.ErrKindUnavailable},
		{"5000000000003007", site.AccountTombstonePrivateOrUnavailable, site.ErrKindUnavailable},
	}
	for i, w := range wantP1 {
		got := p1.Tombstones[i]
		if got.Site != site.Weibo || got.ID != w.id || got.Kind != w.kind || got.UnavailableKind != w.uKind {
			t.Fatalf("p1.Tombstones[%d] = %+v, want %+v", i, got, w)
		}
		if strings.Contains(strings.ToLower(got.Reason), "http://") || strings.Contains(strings.ToLower(got.Reason), "https://") {
			t.Fatalf("p1.Tombstones[%d].Reason leaked URL: %q", i, got.Reason)
		}
	}
	// Wrapped entry 3003 preserved inner mid (never wrapper id 990001) and parsed favorited_time.
	if p1.Tombstones[1].BookmarkedAt == 0 {
		t.Fatalf("expected wrapped tombstone BookmarkedAt > 0, got %+v", p1.Tombstones[1])
	}

	// Page 2: tombstone-only page deduplicates 3002 via seen, captures 3009, and terminates cleanly when len(seen)==total(9).
	p2, err := client.ListFavorites(context.Background(), "1000000001", 2, seen)
	if err != nil {
		t.Fatalf("ListFavorites page 2 failed: %v", err)
	}
	if len(p2.Posts) != 0 || p2.HasMore {
		t.Fatalf("page 2 Posts/HasMore = (%d, %v), want (0, false)", len(p2.Posts), p2.HasMore)
	}
	if len(p2.Tombstones) != 1 || p2.Tombstones[0].ID != "5000000000003009" || p2.Tombstones[0].Kind != site.AccountTombstoneDeleted {
		t.Fatalf("page 2 Tombstones = %+v", p2.Tombstones)
	}
}

func TestListFavoritesNormalPlainTextMentioningPromptsNotMisclassified(t *testing.T) {
	t.Parallel()

	longCommentary := "目前内容暂不可见，其实这只是我随手写的一段很长的观后感与笔记测试文本，用来验证超过六十四字符的正常纯文本收藏微博不会被系统误判成墓碑占位条目而被静默丢弃。"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"ok": 1,
			"data": {
				"total_number": 6,
				"status": [
					{
						"idstr": "5000000000004001",
						"mblogid": "O00004001",
						"text_raw": "吐槽一下，由于博主设置半年可见，好多老攻略现在都暂不可查看了",
						"user": {"idstr": "1000000021", "screen_name": "正常吐槽博主"}
					},
					{
						"idstr": "5000000000004002",
						"mblogid": "O00004002",
						"text_raw": "刚才那条微博显示该微博已被删除，还好存了",
						"user": {"idstr": "1000000022", "screen_name": "存档博主"}
					},
					{
						"idstr": "5000000000004003",
						"mblogid": "O00004003",
						"text_raw": "` + longCommentary + `",
						"user": {"idstr": "1000000023", "screen_name": "长评博主"}
					},
					{
						"idstr": "5000000000004004",
						"mblogid": "O00004004",
						"isLongText": true,
						"text_raw": "抱歉，作者已设置仅展示半年内微博",
						"user": {"idstr": "1000000024", "screen_name": "长文博主"}
					},
					{
						"idstr": "5000000000004005",
						"mblogid": "O00004005",
						"text_raw": "该微博已被删除，还好我之前截了图",
						"user": {"idstr": "1000000025", "screen_name": "短评博主"}
					},
					{
						"idstr": "5000000000004006",
						"mblogid": "O00004006",
						"text_raw": "抱歉，作者已设置仅展示半年内微博，此微博已不可见。",
						"user": {"idstr": "1000000026", "screen_name": "真实半年可见博主"}
					}
				]
			}
		}`))
	}))
	defer srv.Close()

	client := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_PLAIN"))
	page, err := client.ListFavorites(context.Background(), "1000000001", 1, nil)
	if err != nil {
		t.Fatalf("ListFavorites failed: %v", err)
	}
	// All 5 normal plain-text posts (4001..4005) MUST remain in Posts!
	if len(page.Posts) != 5 {
		t.Fatalf("len(Posts) = %d, want 5 (got posts=%+v, tombstones=%+v)", len(page.Posts), page.Posts, page.Tombstones)
	}
	wantPostIDs := []string{"5000000000004001", "5000000000004002", "5000000000004003", "5000000000004004", "5000000000004005"}
	for i, wantID := range wantPostIDs {
		if page.Posts[i].Mid != wantID {
			t.Fatalf("Posts[%d].Mid = %q, want %q", i, page.Posts[i].Mid, wantID)
		}
	}
	// Only the genuine standalone short half-year-hidden placeholder (4006) enters Tombstones.
	if len(page.Tombstones) != 1 || page.Tombstones[0].ID != "5000000000004006" ||
		page.Tombstones[0].Kind != site.AccountTombstonePrivateOrUnavailable ||
		page.Tombstones[0].UnavailableKind != site.ErrKindForbidden {
		t.Fatalf("Tombstones = %+v, want only 5000000000004006 private_or_unavailable/forbidden", page.Tombstones)
	}
}
