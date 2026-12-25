package mediaview

import (
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
	"testing"
)

type linkHost struct {
	pagekit.Host
	opened string
}

func (h *linkHost) OpenExternal(url string) error { h.opened = url; return nil }

func TestRepeatedInlineLabels(t *testing.T) {
	h := &linkHost{}
	links := []companionapi.TextLink{{Label: "网页链接", URL: "https://example.org/a"}, {Label: "网页链接", URL: "https://example.org/b"}}
	tt := ui.NewTester(func(c *ui.Context) {
		LinkedText(c, h, "weibo", "一文：网页链接 二文：网页链接", links, "").FontSize(14)
	}, 360, 500)
	tt.Frame()
	a, ok := tt.Find("打开链接 网页链接")
	if !ok || a.X < 20 || a.X > 60 {
		t.Fatalf("first link not inline: %v", a)
	}
	for i, link := range links {
		x := a.X + a.W/2 + float32(i)*(a.W+a.X+4)
		tt.Press(x, a.Y+a.H/2)
		tt.Release(x, a.Y+a.H/2)
		if h.opened != link.URL {
			t.Fatalf("link %d: %s", i, h.opened)
		}
	}
}

func TestInlineAnchors(t *testing.T) {
	h := &linkHost{}
	links := []companionapi.TextLink{{Label: "甲", URL: "https://example.org/a"}, {Label: "乙", URL: "https://example.org/a"}}
	tt := ui.NewTester(func(c *ui.Context) { LinkedPreview(c, h, "x", "开头\n前甲，后乙。", links, "", 1).FontSize(14) }, 360, 500)
	tt.Frame()
	a, ok := tt.Find("打开链接 甲")
	b, ok2 := tt.Find("打开链接 乙")
	if !ok || !ok2 || a.X <= 0 || b.X <= a.X+a.W || a.Y != b.Y {
		t.Fatalf("anchors outside paragraph: %v, %v", a, b)
	}
	tt.Click("打开链接 乙")
	if h.opened != links[1].URL {
		t.Fatal(h.opened)
	}
}
