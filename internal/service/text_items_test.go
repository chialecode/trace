package service

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
)

func TestTextOnlyAndFileOrdering(t *testing.T) {
	b := newDualSiteTestHarness(t).backend
	if _, err := b.LoginWithCookie(context.Background(), "bilibili", "SESSDATA=SYNTH_DEL_1; DedeUserID=778899; bili_jct=SYNTH_JCT_DEL", ""); err != nil {
		t.Fatal(err)
	}
	item := saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000005001", library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "dynamic:5000000000005001", Status: "complete", Title: "样本", Text: "文字", PubTs: 1234, DynamicType: "forward",
		Author: library.ItemAuthor{Site: "weibo", UID: "500000001", Name: "SynthWB"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: 2}, {Role: "image", Path: "images/02.jpg", Bytes: 5}},
	}, map[string][]byte{"images/01.jpg": make([]byte, 2), "images/02.jpg": make([]byte, 5)})
	refs := []library.AuthorRef{{Site: "weibo", UID: "500000001"}}
	for i, want := range []string{"images/02.jpg", "images/01.jpg"} {
		rows, err := b.ListLibraryItems(library.FeedFilter{MediaOnly: true, AuthorRefs: refs, Sort: "file_size", Limit: 1, Offset: i})
		if err != nil || len(rows) != 1 || rows[0].GridFile != want {
			t.Fatalf("file page %d: %+v %v", i, rows, err)
		}
	}
	req := library.FeedPageRequest{AuthorRefs: refs, CachedOnly: true, Since: 1234, Until: 1235, WeiboType: "forward"}
	check := func(want int) {
		t.Helper()
		page, err := b.FeedPage(req)
		if err != nil || len(page.Items) != want {
			t.Fatalf("page: %+v %v", page, err)
		}
		if want == 1 && req.TextOnly && page.Items[0].Summary != "文字" {
			t.Fatal("lost text")
		}
	}
	check(1)
	stage := filepath.Join(item.ItemDir, library.ConflictStageDirPrefix+"cf_0123456789abcdef-1234abcd")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	plan, err := b.PlanDelete(item.ItemKey)
	if err != nil {
		t.Fatal(err)
	}
	if err = b.KeepTextOnly(plan); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(stage); !os.IsNotExist(err) {
		t.Fatal("stage retained", err)
	}
	if _, err = os.Stat(filepath.Join(item.ItemDir, "images/01.jpg")); !os.IsNotExist(err) {
		t.Fatal("media still present")
	}
	check(0)
	// A delayed completion must never discard the only remaining copy.
	b.completeTextRecache(item.ItemKey)
	req.TextOnly = true
	check(1)
	req.WeiboType = "original"
	check(0)
	req.WeiboType = "forward"
	req.Until = 1234
	check(0)
	req.Until = 0
	if blocked, err := b.subs.IsCacheExcluded(item.ItemKey); err != nil || !blocked {
		t.Fatal("exclusion missing", err)
	}
	if err = b.RestoreAutoCache(item.ItemKey); err != nil {
		t.Fatal(err)
	}
	check(0)
	if blocked, err := b.subs.IsCacheExcluded(item.ItemKey); err != nil || blocked {
		t.Fatal("restore failed", err)
	}
	req.AuthorRefs = nil
	check(1)
	if err := b.subs.SaveTextItem(item, plan.ItemKeys); err != nil {
		t.Fatal(err)
	}
	task := download.Task{Source: "manual", ItemKey: item.ItemKey, Site: item.Site, Kind: item.Kind, Status: "failed"}
	b.reconcileManualTaskCompletion(task)
	req.AuthorRefs = refs
	check(1)
	saveSynthMediaItem(t, b, "weibo/500000001/posts/5000000000005001", item, map[string][]byte{"images/01.jpg": make([]byte, 2), "images/02.jpg": make([]byte, 5)})
	task.Status = "completed"
	b.reconcileManualTaskCompletion(task)
	check(0)
	req.TextOnly = false
	check(1)
}
