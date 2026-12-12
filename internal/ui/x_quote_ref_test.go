package ui

import (
	"testing"

	"github.com/chialecode/trace/internal/service"
)

// A quote named without its body reads as "not returned", never as deleted.
func TestXOriginCardQuoteNamedWithoutBody(t *testing.T) {
	t.Parallel()
	ref := &service.XPostDTO{
		ID:           "1909700000000000232",
		Author:       service.XAuthorDTO{ScreenName: "quoted_author"},
		CanonicalURL: "https://x.com/quoted_author/status/1909700000000000232",
		RefOnly:      true,
	}

	card, notice := xPostDTOToOriginCard(ref, false, "", "x:dynamic:1909700000000000231", nil, 0)
	if card != nil || notice != xQuoteRefOnlyListNotice {
		t.Fatalf("top-level reference: card=%+v notice=%q, want the not-returned notice", card, notice)
	}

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
	if card.Origin != nil || card.OriginUnavailable != xQuoteRefOnlyListNotice {
		t.Fatalf("nested reference: Origin=%+v OriginUnavailable=%q, want the not-returned notice", card.Origin, card.OriginUnavailable)
	}
}
