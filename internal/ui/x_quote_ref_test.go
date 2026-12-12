package ui

import (
	"testing"

	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

// A quote named without its body shows as a card with the handle and link and
// a "not returned" hint, never as deleted.
func TestXOriginCardQuoteNamedWithoutBody(t *testing.T) {
	t.Parallel()
	const quotedID = "1909700000000000232"
	ref := &service.XPostDTO{
		ID:           quotedID,
		Author:       service.XAuthorDTO{ScreenName: "quoted_author"},
		CanonicalURL: "https://x.com/quoted_author/status/" + quotedID,
		RefOnly:      true,
	}
	wantRefCard := func(t *testing.T, card *PostCardData) {
		t.Helper()
		if card == nil || !card.Incomplete || card.AuthorHandle != "quoted_author" || card.AuthorName != "quoted_author" ||
			card.XStatusID != quotedID || card.URL != ref.CanonicalURL || card.Text != "" {
			t.Fatalf("reference card = %+v, want handle, link and the incomplete hint", card)
		}
	}

	card, notice := xPostDTOToOriginCard(ref, false, "", "x:dynamic:1909700000000000231", nil, 0)
	if notice != "" {
		t.Fatalf("top-level reference: notice = %q, want a card instead", notice)
	}
	wantRefCard(t, card)

	mid := &service.XPostDTO{
		ID:      "1909700000000000233",
		Author:  service.XAuthorDTO{ScreenName: "mid_author", Name: "Mid"},
		Text:    "quote comment",
		IsQuote: true,
		Quoted:  ref,
	}
	card, notice = xPostDTOToOriginCard(mid, false, "", "x:dynamic:1909700000000000231", nil, 0)
	if card == nil || notice != "" {
		t.Fatalf("retweeted quote: card=%+v notice=%q, want its card", card, notice)
	}
	if card.OriginUnavailable != "" {
		t.Fatalf("nested reference: OriginUnavailable = %q, want a card", card.OriginUnavailable)
	}
	wantRefCard(t, card.Origin)
}

// The "not returned" hint is drawn for a reference at either depth, so a
// nested quote known only by its ID never looks like a bare handle.
func TestXQuoteNamedWithoutBodyHintIsDrawnAtBothDepths(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	const (
		postKey  = "x:dynamic:1909700000000000241"
		quotedID = "1909700000000000242"
	)
	ref := &service.XPostDTO{
		ID:           quotedID,
		Author:       service.XAuthorDTO{ScreenName: "quoted_author"},
		CanonicalURL: "https://x.com/quoted_author/status/" + quotedID,
		RefOnly:      true,
	}
	render := func(origin *service.XPostDTO) *ui.Tester {
		card, notice := xPostDTOToOriginCard(origin, false, "", postKey, nil, 0)
		if card == nil || notice != "" {
			t.Fatalf("origin card = %+v notice = %q, want a card", card, notice)
		}
		post := PostCardData{Key: postKey, Site: "x", AuthorName: "Quoting", Text: "quoting post", Origin: card}
		tt := newTestTester(func(c *ui.Context) {
			ui.Column(c).Width(720).Children(func() { app.renderPostCard(c, post) })
		}, 900, 900)
		tt.Frame()
		return tt
	}

	if _, ok := render(ref).Find("X引用帖子未取回提示：" + postKey); !ok {
		t.Fatal("top-level reference: hint not drawn")
	}
	mid := &service.XPostDTO{
		ID:      "1909700000000000243",
		Author:  service.XAuthorDTO{ScreenName: "mid_author", Name: "Mid"},
		Text:    "quote comment",
		IsQuote: true,
		Quoted:  ref,
	}
	if _, ok := render(mid).Find("X引用帖子未取回提示：" + postKey + ":nested"); !ok {
		t.Fatal("nested reference: hint not drawn")
	}
}
