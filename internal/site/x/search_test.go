package x

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/site"
)

const (
	synthSearchUID    = "1000000000000000777"
	synthSearchHandle = "synth_searcher"
	synthForeignUID   = "1000000000000000888"
)

func synthSearchTweetJSON(id, uid, handle, text, inReplyTo string) string {
	legacy := map[string]any{
		"id_str":      id,
		"user_id_str": uid,
		"full_text":   text,
		"created_at":  "Fri Mar 01 10:00:00 +0000 2024",
	}
	if inReplyTo != "" {
		legacy["in_reply_to_status_id_str"] = inReplyTo
		legacy["in_reply_to_user_id_str"] = synthForeignUID
	}
	raw, _ := json.Marshal(map[string]any{
		"__typename": "Tweet",
		"rest_id":    id,
		"core": map[string]any{"user_results": map[string]any{"result": map[string]any{
			"__typename": "User",
			"rest_id":    uid,
			"legacy":     map[string]any{"screen_name": handle, "name": "Synth " + handle, "statuses_count": 10},
		}}},
		"legacy": legacy,
	})
	return string(raw)
}

func synthSearchCursor(kind, value string) string {
	return `{"entryId":"cursor-` + strings.ToLower(kind) + `-1","content":{"entryType":"TimelineTimelineCursor","cursorType":"` + kind + `","value":"` + value + `"}}`
}

func synthSearchEnvelope(instructionsJSON string) string {
	return `{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{"instructions":[` + instructionsJSON + `]}}}}}`
}

func synthSearchAddEntries(entries ...string) string {
	return `{"type":"TimelineAddEntries","entries":[` + strings.Join(entries, ",") + `]}`
}

func synthSearchReplace(cursorEntry string) string {
	return `{"type":"TimelineReplaceEntry","entry_id_to_replace":"x","entry":` + cursorEntry + `}`
}

func newSearchRequest(cursor string, seen map[string]bool) SearchUserPostsRequest {
	return SearchUserPostsRequest{
		RestID:     synthSearchUID,
		ScreenName: "@" + synthSearchHandle,
		Since:      time.Date(2024, 2, 1, 15, 4, 0, 0, time.UTC),
		Until:      time.Date(2024, 3, 2, 23, 0, 0, 0, time.UTC),
		Cursor:     cursor,
		SeenIDs:    seen,
	}
}

// TestSearchUserPostsWindowPaginationScopeAndRequestShape walks one date window across
// the response shapes observed in DEC-077 check dec077-x-search-timeline-20261217d:
// page 1 cursors inside TimelineAddEntries, page 2 cursors in TimelineReplaceEntry,
// and a cursor-only page ending the window.
func TestSearchUserPostsWindowPaginationScopeAndRequestShape(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_SEARCH_01; ct0=SynthSearchCT0")
	type seenReq struct {
		path, referer string
		vars          map[string]any
		features      map[string]bool
		txid          string
	}
	var (
		mu    sync.Mutex
		reqs  []seenReq
		calls atomic.Int32
	)
	_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/"+OpSearchTimeline) {
			http.NotFound(w, r)
			return
		}
		var vars map[string]any
		_ = json.Unmarshal([]byte(r.URL.Query().Get("variables")), &vars)
		var feats map[string]bool
		_ = json.Unmarshal([]byte(r.URL.Query().Get("features")), &feats)
		mu.Lock()
		reqs = append(reqs, seenReq{path: r.URL.Path, referer: r.Header.Get("Referer"), vars: vars, features: feats, txid: r.Header.Get("x-client-transaction-id")})
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Rate-Limit-Limit", "50")
		w.Header().Set("X-Rate-Limit-Remaining", "40")
		switch calls.Add(1) {
		case 1:
			_, _ = w.Write([]byte(synthSearchEnvelope(synthSearchAddEntries(
				makeTweetEntry("tweet-1791257321273770003", synthSearchTweetJSON("1791257321273770003", synthSearchUID, synthSearchHandle, "original", "")),
				makeTweetEntry("tweet-1791257321273770002", synthSearchTweetJSON("1791257321273770002", synthSearchUID, synthSearchHandle, "reply to someone", "1791257321273760000")),
				`{"entryId":"promoted-tweet-1791257321273779999","content":{"entryType":"TimelineTimelineItem","itemContent":{"itemType":"TimelineTweet","tweet_results":{"result":`+synthSearchTweetJSON("1791257321273779999", synthForeignUID, "ads", "promo", "")+`}}}}`,
				synthSearchCursor("Top", "SEARCH_TOP_1"),
				synthSearchCursor("Bottom", "SEARCH_BOTTOM_1"),
			))))
		case 2:
			_, _ = w.Write([]byte(synthSearchEnvelope(
				synthSearchAddEntries(makeTweetEntry("tweet-1791257321273770001", synthSearchTweetJSON("1791257321273770001", synthSearchUID, synthSearchHandle, "older original", ""))) + "," +
					synthSearchReplace(synthSearchCursor("Top", "SEARCH_TOP_2")) + "," +
					synthSearchReplace(synthSearchCursor("Bottom", "SEARCH_BOTTOM_2")),
			)))
		default:
			_, _ = w.Write([]byte(synthSearchEnvelope(
				synthSearchAddEntries() + "," +
					synthSearchReplace(synthSearchCursor("Top", "SEARCH_TOP_3")) + "," +
					synthSearchReplace(synthSearchCursor("Bottom", "SEARCH_BOTTOM_3")),
			)))
		}
	}, store, nil)

	seen := map[string]bool{}
	p1, err := client.SearchUserPosts(context.Background(), newSearchRequest("", seen))
	if err != nil {
		t.Fatalf("page 1: %v", err)
	}
	if len(p1.Posts) != 1 || p1.Posts[0].ID != "1791257321273770003" || !p1.HasMore || p1.NextCursor != "SEARCH_BOTTOM_1" || p1.WindowEmpty || p1.UncertainEmpty {
		t.Fatalf("page 1 = %+v, want only the original post (reply + promoted dropped) and Bottom cursor", p1)
	}
	if p1.RawTweetCount != 2 {
		t.Fatalf("page 1 raw = %d, want 2 (promoted entry excluded)", p1.RawTweetCount)
	}
	p2, err := client.SearchUserPosts(context.Background(), newSearchRequest(p1.NextCursor, seen))
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if len(p2.Posts) != 1 || p2.Posts[0].ID != "1791257321273770001" || !p2.HasMore || p2.NextCursor != "SEARCH_BOTTOM_2" {
		t.Fatalf("page 2 = %+v, want ReplaceEntry Bottom cursor honored", p2)
	}
	p3, err := client.SearchUserPosts(context.Background(), newSearchRequest(p2.NextCursor, seen))
	if err != nil {
		t.Fatalf("page 3: %v", err)
	}
	if len(p3.Posts) != 0 || p3.HasMore || p3.NextCursor != "" || p3.WindowEmpty || p3.UncertainEmpty {
		t.Fatalf("page 3 = %+v, want clean window end", p3)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want exactly 1 GraphQL request per page", len(reqs))
	}
	first := reqs[0]
	if !strings.Contains(first.path, "/SynthQidSearchTimeline12/"+OpSearchTimeline) {
		t.Fatalf("path = %q, want runtime-discovered SearchTimeline queryId", first.path)
	}
	wantQuery := "from:" + synthSearchHandle + " since:2024-02-01 until:2024-03-02"
	if first.vars["rawQuery"] != wantQuery || first.vars["product"] != "Latest" || first.vars["querySource"] != "typed_query" {
		t.Fatalf("variables = %+v, want rawQuery %q / Latest / typed_query", first.vars, wantQuery)
	}
	if _, has := first.vars["cursor"]; has {
		t.Fatalf("page 1 must not send a cursor: %+v", first.vars)
	}
	if reqs[1].vars["cursor"] != "SEARCH_BOTTOM_1" || reqs[2].vars["cursor"] != "SEARCH_BOTTOM_2" {
		t.Fatalf("cursor chain = %v / %v", reqs[1].vars["cursor"], reqs[2].vars["cursor"])
	}
	if !first.features["longform_notetweets_consumption_enabled"] || len(first.features) == 0 {
		t.Fatalf("features = %+v, want main.js featureSwitches with defaults", first.features)
	}
	if first.txid == "" || !strings.Contains(first.referer, "/search?q=") || !strings.Contains(first.referer, "f=live") {
		t.Fatalf("txid=%q referer=%q, want transaction id and Latest search referer", first.txid, first.referer)
	}
}

func TestSearchUserPostsTruthTableNeverTreatsErrorsAsEmpty(t *testing.T) {
	t.Parallel()
	ownTweet := makeTweetEntry("tweet-1791257321273770101", synthSearchTweetJSON("1791257321273770101", synthSearchUID, synthSearchHandle, "own", ""))
	cases := []struct {
		name       string
		status     int
		body       string
		cursor     string
		seen       map[string]bool
		wantKind   string
		wantEmpty  bool
		wantUncert bool
		wantStag   bool
		wantMore   bool
	}{
		{name: "unknown tweet content", status: 200, body: synthSearchEnvelope(synthSearchAddEntries(`{"entryId":"tweet-123","content":{}}`, synthSearchCursor("Bottom", "B"))), wantKind: site.ErrKindSchemaChanged},
		{name: "malformed with cursor", status: 200, body: synthSearchEnvelope(synthSearchAddEntries(makeTweetEntry("tweet-123", "{}"), synthSearchCursor("Bottom", "B"))), wantKind: site.ErrKindSchemaChanged},
		{name: "missing results after valid post", status: 200, body: synthSearchEnvelope(synthSearchAddEntries(ownTweet, `{"entryId":"tweet-123","content":{"entryType":"TimelineTimelineItem","itemContent":{"itemType":"TimelineTweet"}}}`, synthSearchCursor("Bottom", "B"))), wantKind: site.ErrKindSchemaChanged},
		{name: "genuine empty window", status: 200, body: synthSearchEnvelope(synthSearchAddEntries(synthSearchCursor("Top", "T"), synthSearchCursor("Bottom", "B"))), wantEmpty: true},
		{name: "missing search_by_raw_query", status: 200, body: `{"data":{}}`, wantKind: site.ErrKindRateLimited},
		{name: "empty search_by_raw_query", status: 200, body: `{"data":{"search_by_raw_query":{}}}`, wantKind: site.ErrKindRateLimited},
		{name: "null search_timeline", status: 200, body: `{"data":{"search_by_raw_query":{"search_timeline":null}}}`, wantKind: site.ErrKindRateLimited},
		{name: "timeline without instructions", status: 200, body: `{"data":{"search_by_raw_query":{"search_timeline":{"timeline":{}}}}}`, wantKind: site.ErrKindRateLimited},
		{name: "empty instructions", status: 200, body: synthSearchEnvelope(""), wantUncert: true},
		{name: "zero tweets without cursors", status: 200, body: synthSearchEnvelope(synthSearchAddEntries()), wantUncert: true},
		{name: "http 429 code 88", status: 429, body: `{"errors":[{"code":88,"message":"Rate limit exceeded"}]}`, wantKind: site.ErrKindRateLimited},
		{name: "challenge code 326", status: 403, body: `{"errors":[{"code":326,"message":"locked"}]}`, wantKind: site.ErrKindRiskControl},
		{name: "auth code 32", status: 401, body: `{"errors":[{"code":32,"message":"Could not authenticate you."}]}`, wantKind: site.ErrKindAuthRequired},
		{name: "foreign author only (renamed handle)", status: 200, body: synthSearchEnvelope(synthSearchAddEntries(
			makeTweetEntry("tweet-1791257321273770201", synthSearchTweetJSON("1791257321273770201", synthForeignUID, synthSearchHandle, "someone else", "")),
			synthSearchCursor("Bottom", "B"))), wantKind: site.ErrKindUnavailable},
		{name: "all-seen page ends window", status: 200, cursor: "PREV", seen: map[string]bool{"1791257321273770101": true},
			body: synthSearchEnvelope(synthSearchAddEntries(ownTweet, synthSearchCursor("Bottom", "NEXT")))},
		{name: "stagnated cursor ends window", status: 200, cursor: "SAME_CURSOR_VALUE",
			body: synthSearchEnvelope(synthSearchAddEntries(ownTweet, synthSearchCursor("Bottom", "SAME_CURSOR_VALUE"))), wantStag: true},
		{name: "zero cursor ends window", status: 200, body: synthSearchEnvelope(synthSearchAddEntries(ownTweet, synthSearchCursor("Bottom", "0")))},
		{name: "normal page continues", status: 200, body: synthSearchEnvelope(synthSearchAddEntries(ownTweet, synthSearchCursor("Bottom", "NEXT"))), wantMore: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestXStore(t, "auth_token=SYNTH_SEARCH_TT; ct0=SynthSearchTTCT0")
			_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if tc.status != http.StatusOK {
					w.Header().Set("X-Rate-Limit-Limit", "50")
					w.Header().Set("X-Rate-Limit-Remaining", "0")
					w.Header().Set("X-Rate-Limit-Reset", "1795328100")
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}, store, nil)
			page, err := client.SearchUserPosts(context.Background(), newSearchRequest(tc.cursor, tc.seen))
			if tc.wantKind != "" {
				if err == nil || !site.IsKind(err, tc.wantKind) {
					t.Fatalf("err = %v (page %+v), want kind %s", err, page, tc.wantKind)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if page.WindowEmpty != tc.wantEmpty || page.UncertainEmpty != tc.wantUncert || page.CursorStagnated != tc.wantStag || page.HasMore != tc.wantMore {
				t.Fatalf("page = %+v, want empty=%v uncertain=%v stagnated=%v more=%v", page, tc.wantEmpty, tc.wantUncert, tc.wantStag, tc.wantMore)
			}
		})
	}
}

// The real main.*.js (DEC-077 check dec077-x-search-timeline-20261217c) defines
// SearchTimeline in the method-shorthand module form; the operation name matcher
// must recognise it or discovery silently falls back to lazy chunks.
func TestParseSearchTimelineMethodShorthandModule(t *testing.T) {
	t.Parallel()
	js := `808098(e){e.exports={queryId:"SynthQidSearchShort01",operationName:"SearchTimeline",operationType:"query",metadata:{featureSwitches:["rweb_video_screen_enabled","longform_notetweets_consumption_enabled"],fieldToggles:["withArticleRichContentState"]}}},` +
		`155375(e,t,i){let o=Object.freeze({SearchTimeline:"SearchTimeline",Unknown:"Unknown"});i.d(t,["Q",0,o])}`
	specs := parseLazyChunkOperations(js, map[string]bool{"longform_notetweets_consumption_enabled": true})
	spec, ok := specs[OpSearchTimeline]
	if !ok || spec.QueryID != "SynthQidSearchShort01" || len(spec.Features) != 2 || !spec.Features["longform_notetweets_consumption_enabled"] || len(spec.FieldToggles) != 1 {
		t.Fatalf("SearchTimeline spec = %+v (ok=%v)", spec, ok)
	}
}

func TestSearchUserPostsRejectsBadInputWithZeroRequests(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_SEARCH_BAD; ct0=SynthSearchBadCT0")
	var hits atomic.Int32
	srv, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}, store, nil)
	base := newSearchRequest("", nil)
	bad := []SearchUserPostsRequest{
		func() SearchUserPostsRequest { r := base; r.ScreenName = "bad handle!"; return r }(),
		func() SearchUserPostsRequest { r := base; r.RestID = "abc"; return r }(),
		func() SearchUserPostsRequest { r := base; r.Since, r.Until = r.Until, r.Since; return r }(),
		func() SearchUserPostsRequest { r := base; r.Until = r.Since.Add(2 * time.Hour); return r }(),
	}
	for i, req := range bad {
		if _, err := client.SearchUserPosts(context.Background(), req); !site.IsKind(err, site.ErrKindBadRequest) {
			t.Fatalf("case %d err = %v, want bad_request", i, err)
		}
	}
	if hits.Load() != 0 || srv.homeHits.Load() != 0 {
		t.Fatalf("bad input sent %d API / %d discovery requests, want 0", hits.Load(), srv.homeHits.Load())
	}
	if !IsAllowedOperation(OpSearchTimeline) || !IsOptionalOperation(OpSearchTimeline) {
		t.Fatal("SearchTimeline must be an allowlisted optional operation")
	}
	for _, op := range CoreOperations() {
		if op == OpSearchTimeline {
			t.Fatal("SearchTimeline must never become a core operation")
		}
	}
}
