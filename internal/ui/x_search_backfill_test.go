package ui

import (
	"testing"
	"time"

	"trace.invalid/trace/internal/service"
)

// The X "帖子" tab "⋯" offers a purely manual search backfill: the entry opens a
// confirmation that says it is manual, slow and quota-charged, and only the
// explicit confirm enqueues the search_backfill queue list. Protected accounts
// and other tabs do not offer it.
func TestXUserPageManualSearchBackfillConfirmation(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	uid := "900003117"
	stub.xUsers[uid] = &service.XUserDTO{
		RestID:        uid,
		ScreenName:    "synth_searchable",
		Name:          "可搜索博主",
		StatusesCount: 9000,
		CanonicalURL:  "https://x.com/synth_searchable",
	}
	stub.xUserPages[uid] = map[string]xPageFixture{
		"": {page: service.XUserPostsPageDTO{
			Posts: []service.XPostDTO{{
				ID:        "1900000000000000901",
				Author:    service.XAuthorDTO{RestID: uid, ScreenName: "synth_searchable", Name: "可搜索博主"},
				CreatedAt: time.Now().Unix() - 60,
				Text:      "合成帖子",
			}},
		}},
	}
	app.OpenXUser(uid, "可搜索博主")
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	tt.Frame()

	if err := tt.Click("X主页更多"); err != nil {
		t.Fatal(err)
	}
	if err := tt.ChooseMenuItem("按日期搜索补全更早帖子…"); err != nil {
		t.Fatalf("missing manual search backfill entry: %v", err)
	}
	tt.Frame()
	if !app.XSearchBackfill.Open || app.XSearchBackfill.RestID != uid || app.XSearchBackfill.Plan.Windows <= 0 {
		t.Fatalf("dialog state = %+v", app.XSearchBackfill)
	}
	stub.mu.Lock()
	queuedBefore := len(stub.queuedReqs)
	stub.mu.Unlock()
	if queuedBefore != 0 {
		t.Fatal("opening the dialog must not enqueue anything")
	}
	for _, want := range []string{"按日期搜索补全更早帖子？", "手动操作", "可能需要数小时", "每 30 天一个日期窗口"} {
		if !tt.HasText(want) {
			t.Fatalf("confirmation missing %q", want)
		}
	}
	if err := tt.Click("确认开始搜索补全"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	stub.mu.Lock()
	reqs := append([]service.CacheQueueRequest(nil), stub.queuedReqs...)
	stub.mu.Unlock()
	if len(reqs) != 1 || reqs[0].Site != "x" || reqs[0].List != service.CacheQueueListXSearchBackfill || reqs[0].User != uid || len(reqs[0].XPosts) != 0 {
		t.Fatalf("search backfill enqueue = %+v", reqs)
	}
	if app.XSearchBackfill.Open {
		t.Fatal("dialog must close after confirming")
	}

	// Protected accounts cannot be searched: no entry.
	stub.xUsers[uid].Protected = true
	app.CurrentXUser.Protected = true
	tt.Frame()
	if err := tt.Click("X主页更多"); err != nil {
		t.Fatal(err)
	}
	if tt.HasText("按日期搜索补全更早帖子…") {
		t.Fatal("protected account must not offer search backfill")
	}
}
