package ui

import (
	"slices"
	"testing"

	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/egoist/mygo/ui"
)

func TestXUserHeaderWebsiteLinkClickAndSafety(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	desk := stub.BackendAPI.Desktop().(*service.MockDesktop)
	tt := ui.NewTester(app.View, 1000, 800)

	// 1. Valid expanded website URL renders cleanly and opens via openExternalURL on click.
	app.CurrentXUser = &service.XUserDTO{
		RestID:            "1000000000000000909",
		ScreenName:        "synth_x_site",
		Name:              "合成X作者",
		Description:       "个人简介测试",
		WebsiteURL:        "https://example.org/docs/guide",
		WebsiteDisplayURL: "example.org/docs/guide",
		CanonicalURL:      "https://x.com/synth_x_site",
	}
	app.CurrentXPosts = nil
	app.CurrentRoute = RouteXUser
	tt.Frame()

	const label = "X用户个人网站：example.org/docs/guide"
	if !tt.HasText("example.org/docs/guide") {
		t.Fatalf("expected website display text on X user header")
	}
	if _, ok := tt.Find(label); !ok {
		t.Fatalf("missing website link button %q", label)
	}
	tt.Click(label)
	tt.Frame()

	wantAction := service.RecordedAction{Kind: "url", Target: "https://example.org/docs/guide"}
	if !slices.Contains(desk.Actions(), wantAction) {
		t.Fatalf("expected openExternalURL %+v, got %+v", wantAction, desk.Actions())
	}

	// 2. Narrow 720px viewport keeps website link inside bounds with zero overflow.
	ttNarrow := ui.NewTester(app.View, 720, 800)
	ttNarrow.Frame()
	if b, ok := ttNarrow.Find(label); !ok || b.X+b.W > 720 {
		t.Fatalf("narrow 720px website button out of bounds: ok=%v bounds=%+v", ok, b)
	}

	// 3. Unsafe non-HTTP(S) WebsiteURL is never rendered as clickable.
	before := len(desk.Actions())
	app.CurrentXUser = &service.XUserDTO{
		RestID:            "1000000000000000910",
		ScreenName:        "synth_x_unsafe",
		Name:              "不安全链接测试",
		WebsiteURL:        "javascript:alert(1)",
		WebsiteDisplayURL: "evil.example",
		CanonicalURL:      "https://x.com/synth_x_unsafe",
	}
	tt.Frame()
	if _, ok := tt.Find("X用户个人网站：evil.example"); ok {
		t.Fatalf("unsafe javascript: WebsiteURL must never render as clickable")
	}
	if len(desk.Actions()) != before {
		t.Fatalf("unexpected desktop action on unsafe WebsiteURL: %+v", desk.Actions())
	}
}

func TestBuildDynamicPostCardPropagatesOnlineStructuredLinks(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	desk := stub.BackendAPI.Desktop().(*service.MockDesktop)
	dyn := bilibili.DynamicItem{
		ID:     "998877665544332211",
		Type:   "DYNAMIC_TYPE_WORD",
		Author: bilibili.AuthorInfo{Mid: 10001, Name: "合成动态UP"},
		Text:   "感谢 @合成嘉宾 和 合成话题 一起合作",
		Links: []site.TextLink{
			{Label: "@合成嘉宾", URL: "https://space.bilibili.com/20002"},
			{Label: "合成话题", URL: "https://www.bilibili.com/v/topic/detail/?topic_id=88001"},
		},
		CanonicalURL: "https://t.bilibili.com/998877665544332211",
	}

	card := app.buildDynamicPostCard(dyn, "", "")
	if len(card.Links) != 2 {
		t.Fatalf("expected 2 structured links on online dynamic PostCardData, got %+v", card.Links)
	}
	if card.Links[0].Label != "@合成嘉宾" || card.Links[0].URL != "https://space.bilibili.com/20002" {
		t.Fatalf("unexpected first link: %+v", card.Links[0])
	}

	app.CurrentVideo = nil
	app.CurrentDynamic = &dyn
	app.CurrentRoute = RouteVideo
	tt := ui.NewTester(app.View, 1000, 800)
	tt.Frame()

	const targetBtn = "打开链接：@合成嘉宾"
	if _, ok := tt.Find(targetBtn); !ok {
		t.Fatalf("expected Pass 2 clickable link %q on online /dynamic view", targetBtn)
	}
	tt.Click(targetBtn)
	tt.Frame()

	wantAction := service.RecordedAction{Kind: "url", Target: "https://space.bilibili.com/20002"}
	if !slices.Contains(desk.Actions(), wantAction) {
		t.Fatalf("expected openExternalURL %+v, got %+v", wantAction, desk.Actions())
	}
}
