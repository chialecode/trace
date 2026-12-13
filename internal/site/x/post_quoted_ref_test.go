package x

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"trace.invalid/trace/internal/site"
)

// quoteWithoutBodyJSON is a quote post whose response flags the quote but
// leaves out quoted_status_result; legacyQuote holds the extra legacy fields.
func quoteWithoutBodyJSON(id, authorID, handle, legacyQuote, nodeExtra string) string {
	return `{
		"__typename": "Tweet",
		"rest_id": "` + id + `",
		"core": {"user_results": {"result": ` + makeUserCoreJSON(authorID, handle, "Synth "+handle, "") + `}},` + nodeExtra + `
		"legacy": {"id_str": "` + id + `", "user_id_str": "` + authorID + `", "full_text": "quote comment", "is_quote_status": true` + legacyQuote + `}
	}`
}

func TestParseQuoteWithoutBodyKeepsReference(t *testing.T) {
	t.Parallel()
	c := &Client{}
	const (
		postID   = "1791257321273790001"
		quotedID = "1791257321273790002"
	)
	permalink := `, "quoted_status_permalink": {"url": "https://t.co/SynthQ1", "expanded": "https://twitter.com/quoted_author/status/` + quotedID + `", "display": "x.com/quoted_author/…"}`
	cases := []struct {
		name        string
		legacyQuote string
		nodeExtra   string
		wantRef     *QuotedRef
	}{
		{
			name:        "status id and permalink",
			legacyQuote: `, "quoted_status_id_str": "` + quotedID + `"` + permalink,
			wantRef:     &QuotedRef{ID: quotedID, ScreenName: "quoted_author", URL: "https://x.com/quoted_author/status/" + quotedID},
		},
		{
			name:        "permalink only",
			legacyQuote: permalink,
			wantRef:     &QuotedRef{ID: quotedID, ScreenName: "quoted_author", URL: "https://x.com/quoted_author/status/" + quotedID},
		},
		{
			name:      "quotedRefResult only",
			nodeExtra: `"quotedRefResult": {"result": {"__typename": "Tweet", "rest_id": "` + quotedID + `"}},`,
			wantRef:   &QuotedRef{ID: quotedID, URL: "https://x.com/i/status/" + quotedID},
		},
		{
			name:        "permalink for another post keeps the id but not its handle",
			legacyQuote: `, "quoted_status_id_str": "` + quotedID + `", "quoted_status_permalink": {"expanded": "https://x.com/someone_else/status/1791257321273790099"}`,
			wantRef:     &QuotedRef{ID: quotedID, URL: "https://x.com/i/status/" + quotedID},
		},
		{
			name:        "no quoted id stays unavailable",
			legacyQuote: `, "quoted_status_permalink": {"expanded": "https://example.org/not-x/status/1"}`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			post := c.parseTweetResult(json.RawMessage(quoteWithoutBodyJSON(postID, "1000000000000000001", "quoting_user", tc.legacyQuote, tc.nodeExtra)), 0)
			if post == nil || !post.IsQuote || post.Quoted != nil {
				t.Fatalf("post = %+v, want a quote without a parsed body", post)
			}
			if tc.wantRef == nil {
				if post.QuotedRef != nil || !post.OriginUnavailable {
					t.Fatalf("QuotedRef = %+v OriginUnavailable = %v, want no reference and unavailable", post.QuotedRef, post.OriginUnavailable)
				}
				return
			}
			if post.OriginUnavailable {
				t.Fatalf("OriginUnavailable = true (%q), a quote named by ID is not deleted", post.OriginUnavailableReason)
			}
			if post.QuotedRef == nil || *post.QuotedRef != *tc.wantRef {
				t.Fatalf("QuotedRef = %+v, want %+v", post.QuotedRef, tc.wantRef)
			}
			if !post.HasUnresolvedQuote() {
				t.Fatal("HasUnresolvedQuote() = false")
			}
		})
	}
}

func TestParseRetweetOfQuoteWithoutNestedBody(t *testing.T) {
	t.Parallel()
	c := &Client{}
	const (
		rtID     = "1791257321273790011"
		midID    = "1791257321273790012"
		quotedID = "1791257321273790013"
	)
	mid := quoteWithoutBodyJSON(midID, "1000000000000000002", "mid_author",
		`, "quoted_status_id_str": "`+quotedID+`", "quoted_status_permalink": {"expanded": "https://twitter.com/inner_author/status/`+quotedID+`"}`, "")
	outer := `{
		"__typename": "Tweet",
		"rest_id": "` + rtID + `",
		"core": {"user_results": {"result": ` + makeUserCoreJSON("1000000000000000001", "rt_user", "RT User", "") + `}},
		"legacy": {"id_str": "` + rtID + `", "full_text": "RT @mid_author: quote comment", "is_quote_status": true,
			"retweeted_status_result": {"result": ` + mid + `}}
	}`
	post := c.parseTweetResult(json.RawMessage(outer), 0)
	if post == nil || post.Retweeted == nil {
		t.Fatalf("post = %+v, want a retweet with its origin", post)
	}
	if post.OriginUnavailable || post.Retweeted.OriginUnavailable {
		t.Fatalf("OriginUnavailable outer=%v origin=%v, want neither", post.OriginUnavailable, post.Retweeted.OriginUnavailable)
	}
	ref := post.Retweeted.QuotedRef
	if ref == nil || ref.ID != quotedID || ref.ScreenName != "inner_author" {
		t.Fatalf("origin QuotedRef = %+v, want %s by inner_author", ref, quotedID)
	}
	if post.QuotedRef != nil {
		t.Fatalf("outer QuotedRef = %+v, the mirrored quote flag on a retweet names nothing", post.QuotedRef)
	}
	if !post.HasUnresolvedQuote() {
		t.Fatal("HasUnresolvedQuote() = false for a retweeted quote without its body")
	}
	nested := BuildNestedOriginSummary(post.Retweeted)
	if nested == nil || nested.Unavailable || nested.ID != quotedID || nested.AuthorUniqueID != "inner_author" ||
		nested.CanonicalURL != "https://x.com/inner_author/status/"+quotedID {
		t.Fatalf("nested summary = %+v, want an available reference to %s", nested, quotedID)
	}
}

// quotedRefDetailServer answers TweetDetail by focalTweetId and counts requests.
type quotedRefDetailServer struct {
	mu    sync.Mutex
	calls map[string]int
	reply map[string]func(w http.ResponseWriter)
}

func (s *quotedRefDetailServer) handle(w http.ResponseWriter, r *http.Request) {
	var vars struct {
		FocalTweetID string `json:"focalTweetId"`
	}
	_ = json.Unmarshal([]byte(r.URL.Query().Get("variables")), &vars)
	s.mu.Lock()
	s.calls[vars.FocalTweetID]++
	reply := s.reply[vars.FocalTweetID]
	s.mu.Unlock()
	if reply == nil {
		http.NotFound(w, r)
		return
	}
	reply(w)
}

func (s *quotedRefDetailServer) count(id string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[id]
}

func writeDetail(entries string) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(wrapTweetDetailEntries(entries)))
	}
}

func TestGetPostResolvesQuoteNamedWithoutBody(t *testing.T) {
	t.Parallel()
	const (
		rtID     = "1791257321273790021"
		midID    = "1791257321273790022"
		quotedID = "1791257321273790023"
		replyID  = "1791257321273790024"
	)
	mid := quoteWithoutBodyJSON(midID, "1000000000000000002", "mid_author",
		`, "quoted_status_id_str": "`+quotedID+`", "quoted_status_permalink": {"expanded": "https://twitter.com/inner_author/status/`+quotedID+`"}`, "")
	outer := `{
		"__typename": "Tweet",
		"rest_id": "` + rtID + `",
		"core": {"user_results": {"result": ` + makeUserCoreJSON("1000000000000000001", "rt_user", "RT User", "") + `}},
		"legacy": {"id_str": "` + rtID + `", "full_text": "RT @mid_author: quote comment", "is_quote_status": true,
			"retweeted_status_result": {"result": ` + mid + `}}
	}`
	innerAuthor := makeUserCoreJSON("1000000000000000003", "inner_author", "Inner Author", "")
	quoted := `{
		"__typename": "Tweet",
		"rest_id": "` + quotedID + `",
		"core": {"user_results": {"result": ` + innerAuthor + `}},
		"legacy": {"id_str": "` + quotedID + `", "user_id_str": "1000000000000000003", "conversation_id_str": "` + quotedID + `",
			"created_at": "Fri May 17 00:05:00 +0000 2024", "full_text": "visible quoted post",
			"extended_entities": {"media": [{"id_str": "771", "media_key": "3_771", "type": "photo", "url": "https://t.co/SynthQPic", "media_url_https": "https://pbs.twimg.com/media/SynthQuotedPic.jpg"}]}}
	}`
	selfReply := `{
		"__typename": "Tweet",
		"rest_id": "` + replyID + `",
		"core": {"user_results": {"result": ` + innerAuthor + `}},
		"legacy": {"id_str": "` + replyID + `", "user_id_str": "1000000000000000003", "conversation_id_str": "` + quotedID + `",
			"in_reply_to_status_id_str": "` + quotedID + `", "in_reply_to_user_id_str": "1000000000000000003",
			"created_at": "Fri May 17 00:06:00 +0000 2024", "full_text": "author self reply"}
	}`
	rtEntries := makeTweetEntry("tweet-"+rtID, outer)

	t.Run("fetches the quoted post once", func(t *testing.T) {
		t.Parallel()
		srv := &quotedRefDetailServer{calls: map[string]int{}, reply: map[string]func(http.ResponseWriter){
			rtID:     writeDetail(rtEntries),
			quotedID: writeDetail(makeTweetEntry("tweet-"+quotedID, quoted) + "," + makeTweetEntry("tweet-"+replyID, selfReply)),
		}}
		_, client := newSynthFrontendHarnessWithOpts(t, srv.handle, newTestXStore(t, "auth_token=SYNTH_QREF_01; ct0=SynthCT0QRef01"), nil)
		post, err := client.GetPost(context.Background(), rtID)
		if err != nil {
			t.Fatalf("GetPost: %v", err)
		}
		if srv.count(rtID) != 1 || srv.count(quotedID) != 1 {
			t.Fatalf("TweetDetail calls = %v, want one each", srv.calls)
		}
		origin := post.Retweeted
		if origin == nil || origin.QuotedRef != nil || origin.OriginUnavailable || origin.Quoted == nil {
			t.Fatalf("origin = %+v, want its quote resolved", origin)
		}
		q := origin.Quoted
		if q.ID != quotedID || q.Text != "visible quoted post" || q.Author.ScreenName != "inner_author" || len(q.Media) != 1 {
			t.Fatalf("resolved quote = %+v", q)
		}
		if len(q.Thread) != 0 || len(q.ThreadAncestors) != 0 {
			t.Fatalf("resolved quote kept a thread: %d parts", len(q.Thread)+len(q.ThreadAncestors))
		}
		if post.HasUnresolvedQuote() {
			t.Fatal("HasUnresolvedQuote() = true after GetPost")
		}
		nested := BuildNestedOriginSummary(origin)
		if nested == nil || nested.Unavailable || nested.Text != "visible quoted post" || nested.AuthorUID != "1000000000000000003" {
			t.Fatalf("nested summary = %+v", nested)
		}
	})

	t.Run("a deleted quoted post becomes unavailable with its id", func(t *testing.T) {
		t.Parallel()
		tombstone := `{"__typename": "TweetTombstone", "rest_id": "` + quotedID + `", "tombstone": {"text": {"text": "This Post was deleted by the Post author."}}}`
		srv := &quotedRefDetailServer{calls: map[string]int{}, reply: map[string]func(http.ResponseWriter){
			rtID:     writeDetail(rtEntries),
			quotedID: writeDetail(makeTweetEntry("tweet-"+quotedID, tombstone)),
		}}
		_, client := newSynthFrontendHarnessWithOpts(t, srv.handle, newTestXStore(t, "auth_token=SYNTH_QREF_02; ct0=SynthCT0QRef02"), nil)
		post, err := client.GetPost(context.Background(), rtID)
		if err != nil {
			t.Fatalf("GetPost: %v", err)
		}
		origin := post.Retweeted
		if origin == nil || !origin.OriginUnavailable || origin.QuotedRef != nil || origin.Quoted == nil || origin.Quoted.ID != quotedID {
			t.Fatalf("origin = %+v, want an unavailable quote that keeps its id", origin)
		}
		if !strings.Contains(origin.OriginUnavailableReason, "deleted") {
			t.Fatalf("OriginUnavailableReason = %q, want the tombstone text", origin.OriginUnavailableReason)
		}
		nested := BuildNestedOriginSummary(origin)
		if nested == nil || !nested.Unavailable || nested.ID != quotedID {
			t.Fatalf("nested summary = %+v, want unavailable with id %s", nested, quotedID)
		}
	})

	t.Run("a failed fetch fails the whole post", func(t *testing.T) {
		t.Parallel()
		srv := &quotedRefDetailServer{calls: map[string]int{}, reply: map[string]func(http.ResponseWriter){
			rtID: writeDetail(rtEntries),
			quotedID: func(w http.ResponseWriter) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"errors":[{"code":88,"message":"Rate limit exceeded"}]}`))
			},
		}}
		_, client := newSynthFrontendHarnessWithOpts(t, srv.handle, newTestXStore(t, "auth_token=SYNTH_QREF_03; ct0=SynthCT0QRef03"), nil)
		post, err := client.GetPost(context.Background(), rtID)
		if err == nil {
			t.Fatalf("GetPost = %+v, want the rate-limit error", post)
		}
		if kind := site.KindOf(err); kind != site.ErrKindRateLimited {
			t.Fatalf("error kind = %s, want the rate limit kept so callers back off", kind)
		}
	})
}

func TestParseQuoteRefEdgeCases(t *testing.T) {
	t.Parallel()
	c := &Client{}
	const (
		postID   = "1791257321273790031"
		quotedID = "1791257321273790032"
	)
	t.Run("retweet wrapper with an unreadable origin and a mirrored quote id names nothing", func(t *testing.T) {
		outer := `{
			"__typename": "Tweet",
			"rest_id": "` + postID + `",
			"core": {"user_results": {"result": ` + makeUserCoreJSON("1000000000000000001", "rt_user", "RT User", "") + `}},
			"legacy": {"id_str": "` + postID + `", "full_text": "RT @gone: x", "is_quote_status": true, "quoted_status_id_str": "` + quotedID + `",
				"retweeted_status_result": {"result": {}}}
		}`
		post := c.parseTweetResult(json.RawMessage(outer), 0)
		if post == nil || !post.IsRetweet || post.Retweeted != nil {
			t.Fatalf("post = %+v, want a retweet with an unreadable origin", post)
		}
		if post.QuotedRef != nil || !post.OriginUnavailable {
			t.Fatalf("QuotedRef = %+v OriginUnavailable = %v, want no reference and unavailable", post.QuotedRef, post.OriginUnavailable)
		}
	})
	t.Run("a tombstoned quote keeps the id the quoting post names", func(t *testing.T) {
		tombstone := `"quoted_status_result": {"result": {"__typename": "TweetTombstone", "tombstone": {"text": {"text": "This post is from a suspended account."}}}},`
		post := c.parseTweetResult(json.RawMessage(quoteWithoutBodyJSON(postID, "1000000000000000001", "quoting_user",
			`, "quoted_status_id_str": "`+quotedID+`", "quoted_status_permalink": {"expanded": "https://x.com/gone_author/status/`+quotedID+`"}`, tombstone)), 0)
		if post == nil || !post.OriginUnavailable || post.Quoted == nil || !post.Quoted.Unavailable {
			t.Fatalf("post = %+v, want an unavailable quote", post)
		}
		if q := post.Quoted; q.ID != quotedID || q.Author.ScreenName != "gone_author" || q.UnavailableReason != "This post is from a suspended account." {
			t.Fatalf("quoted = %+v, want X's reason with the named id and handle", q)
		}
	})
	t.Run("a retweeted quote whose quote is tombstoned keeps that id", func(t *testing.T) {
		const midID = "1791257321273790033"
		tombstone := `"quoted_status_result": {"result": {"__typename": "TweetTombstone", "tombstone": {"text": {"text": "This post was deleted."}}}},`
		mid := quoteWithoutBodyJSON(midID, "1000000000000000002", "mid_author",
			`, "quoted_status_id_str": "`+quotedID+`", "quoted_status_permalink": {"expanded": "https://x.com/gone_author/status/`+quotedID+`"}`, tombstone)
		outer := `{
			"__typename": "Tweet", "rest_id": "` + postID + `",
			"core": {"user_results": {"result": ` + makeUserCoreJSON("1000000000000000001", "rt_user", "RT User", "") + `}},
			"legacy": {"id_str": "` + postID + `", "full_text": "RT", "is_quote_status": true, "quoted_status_id_str": "` + midID + `",
				"retweeted_status_result": {"result": ` + mid + `}}
		}`
		post := c.parseTweetResult(json.RawMessage(outer), 0)
		if post == nil || post.Retweeted == nil || post.Quoted != nil {
			t.Fatalf("post = %+v, want a retweet with no quote on the wrapper", post)
		}
		if q := post.Retweeted.Quoted; q == nil || !q.Unavailable || q.ID != quotedID || q.Author.ScreenName != "gone_author" {
			t.Fatalf("nested quote = %+v, want unavailable with the named id", q)
		}
	})

	t.Run("an empty quoted_status_result stays unavailable even with an id", func(t *testing.T) {
		post := c.parseTweetResult(json.RawMessage(quoteWithoutBodyJSON(postID, "1000000000000000001", "quoting_user",
			`, "quoted_status_id_str": "`+quotedID+`"`, `"quoted_status_result": {"result": {}},`)), 0)
		if post == nil || post.QuotedRef != nil || !post.OriginUnavailable {
			t.Fatalf("post = %+v, want unavailable without a reference", post)
		}
	})
}

func TestGetPostQuoteRefFetchOutcomes(t *testing.T) {
	t.Parallel()
	const (
		focalID  = "1791257321273790041"
		quotedID = "1791257321273790042"
		innerID  = "1791257321273790043"
	)
	focal := quoteWithoutBodyJSON(focalID, "1000000000000000001", "quoting_user",
		`, "quoted_status_id_str": "`+quotedID+`", "quoted_status_permalink": {"expanded": "https://x.com/quoted_author/status/`+quotedID+`"}`, "")
	focalEntries := makeTweetEntry("tweet-"+focalID, focal)
	errorReply := func(status int, body string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}
	}

	t.Run("the fetched quote's own quote is fetched too", func(t *testing.T) {
		t.Parallel()
		quoted := quoteWithoutBodyJSON(quotedID, "1000000000000000002", "quoted_author",
			`, "quoted_status_id_str": "`+innerID+`"`, "")
		inner := `{
			"__typename": "Tweet", "rest_id": "` + innerID + `",
			"core": {"user_results": {"result": ` + makeUserCoreJSON("1000000000000000003", "inner_author", "Inner", "") + `}},
			"legacy": {"id_str": "` + innerID + `", "user_id_str": "1000000000000000003", "full_text": "inner post"}
		}`
		srv := &quotedRefDetailServer{calls: map[string]int{}, reply: map[string]func(http.ResponseWriter){
			focalID:  writeDetail(focalEntries),
			quotedID: writeDetail(makeTweetEntry("tweet-"+quotedID, quoted)),
			innerID:  writeDetail(makeTweetEntry("tweet-"+innerID, inner)),
		}}
		_, client := newSynthFrontendHarnessWithOpts(t, srv.handle, newTestXStore(t, "auth_token=SYNTH_QREF_11; ct0=SynthCT0QRef11"), nil)
		post, err := client.GetPost(context.Background(), focalID)
		if err != nil {
			t.Fatalf("GetPost: %v", err)
		}
		if srv.count(quotedID) != 1 || srv.count(innerID) != 1 {
			t.Fatalf("TweetDetail calls = %v, want one per quote", srv.calls)
		}
		if post.HasUnresolvedQuote() || post.Quoted == nil || post.Quoted.Quoted == nil || post.Quoted.Quoted.Text != "inner post" {
			t.Fatalf("post quote chain = %+v, want both levels read", post.Quoted)
		}
	})

	t.Run("a protected quoted post becomes unavailable with X's reason", func(t *testing.T) {
		t.Parallel()
		srv := &quotedRefDetailServer{calls: map[string]int{}, reply: map[string]func(http.ResponseWriter){
			focalID:  writeDetail(focalEntries),
			quotedID: writeDetail(makeTweetEntry("tweet-"+quotedID, `{"__typename": "TweetUnavailable", "reason": "Protected"}`)),
		}}
		_, client := newSynthFrontendHarnessWithOpts(t, srv.handle, newTestXStore(t, "auth_token=SYNTH_QREF_12; ct0=SynthCT0QRef12"), nil)
		post, err := client.GetPost(context.Background(), focalID)
		if err != nil {
			t.Fatalf("GetPost: %v", err)
		}
		if !post.OriginUnavailable || post.Quoted == nil || post.Quoted.ID != quotedID || !strings.Contains(post.OriginUnavailableReason, "受保护") {
			t.Fatalf("post = %+v, want an unavailable quote with the protected reason", post)
		}
	})

	// A verdict about the quoted post that is not an explicit deletion must
	// fail the fetch as retryable, never mark the visible quoting post
	// unavailable or forbidden.
	for _, tc := range []struct {
		name  string
		reply func(http.ResponseWriter)
	}{
		{"HTTP 403 forbidden", errorReply(http.StatusForbidden, `{"errors":[{"code":0,"message":"Forbidden"}]}`)},
		{"generic business error", errorReply(http.StatusOK, `{"errors":[{"code":999,"message":"Something odd"}]}`)},
		{"empty response", writeDetail("")},
	} {
		t.Run(tc.name+" fails the whole post as retryable", func(t *testing.T) {
			t.Parallel()
			srv := &quotedRefDetailServer{calls: map[string]int{}, reply: map[string]func(http.ResponseWriter){
				focalID:  writeDetail(focalEntries),
				quotedID: tc.reply,
			}}
			_, client := newSynthFrontendHarnessWithOpts(t, srv.handle, newTestXStore(t, "auth_token=SYNTH_QREF_13; ct0=SynthCT0QRef13"), nil)
			post, err := client.GetPost(context.Background(), focalID)
			if err == nil {
				t.Fatalf("GetPost = %+v, want the error returned", post)
			}
			if kind := site.KindOf(err); kind != site.ErrKindNetwork {
				t.Fatalf("error kind = %s (%v), want a retryable network error", kind, err)
			}
		})
	}
}
