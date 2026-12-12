package service

import (
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/x"
)

// A quote the list response names only by ID must not be planned from that
// response: TweetDetail fetches its body first.
func TestXQuoteNamedWithoutBodyIsNotReusedForPlans(t *testing.T) {
	t.Parallel()
	ref := &x.QuotedRef{ID: "1909700000000000203", ScreenName: "inner_author", URL: "https://x.com/inner_author/status/1909700000000000203"}
	retweetOfQuote := &x.Post{
		ID:        "1909700000000000201",
		Author:    x.AuthorSummary{RestID: "9201", ScreenName: "rt_user", Name: "RT User"},
		IsRetweet: true,
		Retweeted: &x.Post{
			ID:        "1909700000000000202",
			Author:    x.AuthorSummary{RestID: "9202", ScreenName: "mid_author", Name: "Mid"},
			Text:      "quote comment",
			IsQuote:   true,
			QuotedRef: ref,
		},
	}
	quote := &x.Post{
		ID:        "1909700000000000204",
		Author:    x.AuthorSummary{RestID: "9201", ScreenName: "rt_user", Name: "RT User"},
		Text:      "my comment",
		IsQuote:   true,
		QuotedRef: ref,
	}
	for name, post := range map[string]*x.Post{"retweet of a quote": retweetOfQuote, "quote": quote} {
		if canReuseXPostPlan(post, false) || canReuseXPostPlan(post, true) {
			t.Fatalf("%s: canReuseXPostPlan = true for a quote known only by reference", name)
		}
		cache := newXPostPlanCache(time.Now)
		cache.put(post, false)
		if _, ok := cache.get(post.ID); ok {
			t.Fatalf("%s: plan cache kept a post whose quote has no body", name)
		}
	}
}

func TestXThreadPartQuoteReferenceIsStoredAsAvailableReference(t *testing.T) {
	t.Parallel()
	tp := &x.Post{
		ID:        "1909700000000000211",
		IsQuote:   true,
		QuotedRef: &x.QuotedRef{ID: "1909700000000000212", ScreenName: "quoted_author", URL: "https://x.com/quoted_author/status/1909700000000000212"},
	}
	got := buildXPlannedThreadOrigin(tp)
	if got == nil || got.Unavailable || got.ID != "1909700000000000212" || got.AuthorUniqueID != "quoted_author" ||
		got.CanonicalURL != "https://x.com/quoted_author/status/1909700000000000212" {
		t.Fatalf("thread part origin = %+v, want an available reference", got)
	}
}

func TestXPostDTOMarksQuoteNamedWithoutBody(t *testing.T) {
	t.Parallel()
	post := &x.Post{
		ID:        "1909700000000000221",
		Author:    x.AuthorSummary{RestID: "9201", ScreenName: "rt_user"},
		IsQuote:   true,
		QuotedRef: &x.QuotedRef{ID: "1909700000000000222", ScreenName: "quoted_author", URL: "https://x.com/quoted_author/status/1909700000000000222"},
	}
	dto := mapXPostDTO(post, nil, library.DotState{})
	if dto.OriginUnavailable {
		t.Fatal("OriginUnavailable = true for a quote named by ID")
	}
	q := dto.Quoted
	if q == nil || !q.RefOnly || q.ID != "1909700000000000222" || q.Author.ScreenName != "quoted_author" ||
		q.CanonicalURL != "https://x.com/quoted_author/status/1909700000000000222" || q.Unavailable {
		t.Fatalf("Quoted = %+v, want an available reference", q)
	}
}
