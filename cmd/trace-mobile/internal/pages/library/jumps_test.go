package library

import (
	"slices"
	"testing"
	"time"

	"github.com/chialecode/trace/cmd/trace-mobile/internal/theme"
	"github.com/chialecode/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
)

func TestLibraryDetailOriginReplyArticleMusicLiveAndXHeaderJumps(t *testing.T) {
	srv, host, cleanup := newSyntheticLibServer(t, 1)
	defer cleanup()

	now := time.Date(2026, 11, 29, 12, 30, 0, 0, time.UTC).Unix()

	// 1. Single X detail with header @handle, InReplyTo, X Article TweetID, nested Origin, and Music/Live checks.
	artKey := "x:dynamic:1900000000000096001"
	artDet := companionapi.LibraryItemDetail{
		ItemKey:        artKey,
		ID:             "1900000000000096001",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "文章",
		Status:         "complete",
		Title:          "移动详情长文与跳转测试",
		PubTs:          now - 100,
		AuthorUID:      "u-det-x-1",
		AuthorName:     "详情X作者",
		AuthorUniqueID: "det_x_single",
		InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000096000", ScreenName: "det_parent"},
		Article: &companionapi.ItemArticleDTO{
			Title: "移动详情长文与跳转测试",
			Blocks: []companionapi.ItemArticleBlockDTO{
				{Type: "unstyled", Text: "正文段落"},
				{Type: "atomic", TweetID: "1900000000000096099"},
			},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:           "x",
			ID:             "1900000000000096002",
			AuthorName:     "详情外层作者",
			AuthorUniqueID: "det_orig_outer",
			Text:           "详情外层引用正文",
			InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000096008"},
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000096003",
				AuthorName:     "详情内层作者",
				AuthorUniqueID: "det_orig_inner",
				Text:           "详情内层引用正文",
			},
		},
	}

	// 2. X thread detail with clickable @handle on both nodes + reply hint.
	threadKey := "x:dynamic:1900000000000096020"
	threadDet := companionapi.LibraryItemDetail{
		ItemKey:        threadKey,
		ID:             "1900000000000096020",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "帖子",
		Status:         "complete",
		Text:           "详情串一\n\n详情串二",
		PubTs:          now - 200,
		AuthorUID:      "u-det-x-2",
		AuthorName:     "详情串作者",
		AuthorUniqueID: "det_thread_u",
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000096020", PubTs: now - 200, Text: "详情串一"},
			{ID: "1900000000000096021", PubTs: now - 190, Text: "详情串二"},
		},
	}

	// 3. Douyin note detail with MusicDTO.ID + Live detail with WebRID.
	dyKey := "douyin:dynamic:7388006001"
	dyDet := companionapi.LibraryItemDetail{
		ItemKey:    dyKey,
		ID:         "7388006001",
		Site:       "douyin",
		Kind:       "dynamic",
		Status:     "complete",
		Title:      "移动详情配乐与直播测试",
		PubTs:      now - 50,
		AuthorUID:  "MS4wLjABAAAA_det_dy",
		AuthorName: "详情抖音作者",
		Music:      &companionapi.MusicDTO{ID: "7388009771", Title: "详情配乐曲", Author: "详情音乐人"},
		Live:       &companionapi.LiveInfoDTO{WebRID: "77889955", QualityName: "原画", Codec: "AVC"},
	}

	srv.mu.Lock()
	srv.details[artKey] = artDet
	srv.details[threadKey] = threadDet
	srv.details[dyKey] = dyDet
	srv.mu.Unlock()

	p := New()
	p.nowFn = func() time.Time { return time.Unix(now, 0).UTC() }
	notify := make(chan struct{}, 32)
	host.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	p.OnConnected(host)
	tt := ui.NewTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
	}, 412, 1800)

	waitText := func(target string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			tt.Frame()
			if tt.HasText(target) {
				return
			}
			select {
			case <-notify:
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatalf("timed out waiting for %q; texts=%v", target, tt.Texts())
	}

	// Open & click all targets on artDet.
	p.openItemDetail(host, artKey)
	tt.Advance(400 * time.Millisecond)
	waitText("详情内层引用正文")
	for _, lbl := range []string{
		"打开X主页 @det_x_single",
		"回复目标 @det_parent",
		"回复原帖 1900000000000096000",
		"打开文章引用帖子 1900000000000096099",
		"打开X原帖主页 @det_orig_outer",
		"打开原内容 1900000000000096002",
		"回复原帖 1900000000000096008",
		"打开X原帖主页 @det_orig_inner",
		"打开原内容 1900000000000096003",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("detail art Click(%q) failed: %v", lbl, err)
		}
	}
	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1800)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}

	// Open & click thread header handles.
	host.Back()
	tt.Advance(400 * time.Millisecond)
	p.openItemDetail(host, threadKey)
	tt.Advance(400 * time.Millisecond)
	waitText("详情串二")
	for _, lbl := range []string{
		"打开X主页 @det_thread_u",
		"打开X串主页 2 @det_thread_u",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("detail thread Click(%q) failed: %v", lbl, err)
		}
	}

	// Open & click Douyin music & live room.
	host.Back()
	tt.Advance(400 * time.Millisecond)
	p.openItemDetail(host, dyKey)
	tt.Advance(400 * time.Millisecond)
	waitText("详情配乐曲")
	for _, lbl := range []string{
		"打开抖音配乐 7388009771",
		"打开直播间 77889955",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("detail douyin Click(%q) failed: %v", lbl, err)
		}
	}

	host.mu.Lock()
	got := append([]string(nil), host.openedURLs...)
	host.mu.Unlock()

	for _, want := range []string{
		"https://x.com/det_x_single",
		"https://x.com/det_parent",
		"https://x.com/det_parent/status/1900000000000096000",
		"https://x.com/i/web/status/1900000000000096099",
		"https://x.com/det_orig_outer",
		"https://x.com/det_orig_outer/status/1900000000000096002",
		"https://x.com/i/web/status/1900000000000096008",
		"https://x.com/det_orig_inner",
		"https://x.com/det_orig_inner/status/1900000000000096003",
		"https://x.com/det_thread_u",
		"https://www.douyin.com/music/7388009771",
		"https://live.douyin.com/77889955",
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("expected mobile detail OpenExternal(%q), got %v", want, got)
		}
	}
	p.OnDisconnected()
}
