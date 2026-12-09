package home

import (
	"slices"
	"testing"
	"time"

	"github.com/chialecode/trace/cmd/trace-mobile/internal/theme"
	"github.com/chialecode/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
)

func TestHomeOriginReplyMusicAndXHeaderJumps(t *testing.T) {
	t.Parallel()
	srv, host, cleanup := newSyntheticFeedServer(t, 1)
	defer cleanup()

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC).Unix()

	douyinNote := companionapi.FeedItem{
		FeedKey:    "douyin:dynamic:7388005001",
		ItemKey:    "douyin:dynamic:7388005001",
		Site:       "douyin",
		Kind:       "dynamic",
		TypeLabel:  "图文",
		AuthorUID:  "MS4wLjABAAAA_mob_dy",
		AuthorName: "移动抖音作者",
		Text:       "移动图文配乐跳转测试",
		PubTs:      now - 30,
		Music:      &companionapi.MusicDTO{ID: "7388009881", Title: "移动合成配乐", Author: "配乐创作者"},
	}

	xQuoteAndReply := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000095001",
		ItemKey:        "x:dynamic:1900000000000095001",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "引用帖子",
		SubID:          "sub-mob-x",
		SubName:        "移动X订阅",
		AuthorUID:      "u-mob-x-1",
		AuthorName:     "移动X作者",
		AuthorUniqueID: "mob_x_author",
		Text:           "移动引用主帖正文",
		PubTs:          now - 60,
		InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000095000", ScreenName: "mob_parent"},
		Origin: &companionapi.ItemOriginDTO{
			Site:           "x",
			ID:             "1900000000000095002",
			AuthorName:     "移动外层作者",
			AuthorUniqueID: "mob_outer",
			Text:           "移动外层引用正文",
			InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000095009"},
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000095003",
				AuthorName:     "移动内层作者",
				AuthorUniqueID: "mob_inner",
				Text:           "移动内层嵌套正文",
			},
		},
	}

	xThread := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000095010",
		ItemKey:        "x:dynamic:1900000000000095010",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "帖子",
		SubID:          "sub-mob-thread",
		SubName:        "移动串订阅",
		AuthorUID:      "u-mob-x-2",
		AuthorName:     "移动串作者",
		AuthorUniqueID: "mob_thread_u",
		Text:           "串一\n\n串二",
		PubTs:          now - 120,
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000095010", PubTs: now - 120, Text: "串一"},
			{ID: "1900000000000095011", PubTs: now - 110, Text: "串二"},
		},
	}

	srv.mu.Lock()
	srv.items = []companionapi.FeedItem{douyinNote, xQuoteAndReply, xThread}
	srv.subs = nil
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
	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
	}, 412, 1800)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("串二") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}

	for _, lbl := range []string{
		"打开抖音配乐 7388009881",
		"打开X主页 @mob_x_author",
		"回复目标 @mob_parent",
		"回复原帖 1900000000000095000",
		"打开X原帖主页 @mob_outer",
		"打开原内容 1900000000000095002",
		"回复原帖 1900000000000095009",
		"打开X原帖主页 @mob_inner",
		"打开原内容 1900000000000095003",
		"打开X主页 @mob_thread_u",
		"打开X串主页 2 @mob_thread_u",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("mobile home Click(%q) failed: %v", lbl, err)
		}
	}

	// Clicking @mob_x_author or @mob_thread_u must NOT have navigated into a subscription view.
	if host.router.Path() != "" && host.router.Path() != "/" {
		t.Fatalf("tapping X header @handle navigated away to %q", host.router.Path())
	}

	host.mu.Lock()
	got := append([]string(nil), host.openedURLs...)
	host.mu.Unlock()

	for _, want := range []string{
		"https://www.douyin.com/music/7388009881",
		"https://x.com/mob_x_author",
		"https://x.com/mob_parent",
		"https://x.com/mob_parent/status/1900000000000095000",
		"https://x.com/mob_outer",
		"https://x.com/mob_outer/status/1900000000000095002",
		"https://x.com/i/web/status/1900000000000095009",
		"https://x.com/mob_inner",
		"https://x.com/mob_inner/status/1900000000000095003",
		"https://x.com/mob_thread_u",
	} {
		if !slices.Contains(got, want) {
			t.Fatalf("expected mobile OpenExternal(%q), got %v", want, got)
		}
	}

	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1800)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}
	p.OnDisconnected()
}
