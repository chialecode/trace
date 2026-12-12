package ui

import (
	"testing"

	"github.com/chialecode/trace/internal/service"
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
