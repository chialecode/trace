package x

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"trace.invalid/trace/internal/site"
)

func TestListBookmarksTombstonesAndPagination(t *testing.T) {
	t.Parallel()

	store := newTestXStore(t, "auth_token=SYNTH_TOMB; ct0=SynthCT0Tomb0001")
	_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/"+OpBookmarks) {
			http.NotFound(w, r)
			return
		}
		switch {
		case strings.Contains(r.URL.RawQuery, "BM_TOMB_PAGE2"):
			// Page 2: ONLY tombstones + Bottom cursor -> must keep HasMore=true!
			_, _ = w.Write([]byte(`{"data":{"bookmark_timeline_v2":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[` +
				makeTweetEntry("tweet-1791257321273778410", `{"__typename":"TweetTombstone","tombstone":{"text":{"text":"This Post was deleted by the Post author."}}}`) + `,` +
				makeTweetEntry("tweet-1791257321273778411", `{"__typename":"TweetUnavailable","reason":"Protected"}`) + `,` +
				`{"entryId":"cursor-bottom-2","content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"BM_TOMB_PAGE3"}}` +
				`]}]}}}}`))

		case strings.Contains(r.URL.RawQuery, "BM_TOMB_PAGE3"):
			// Page 3: duplicate tombstone 410 + active post 412 + zero end cursor.
			_, _ = w.Write([]byte(`{"data":{"bookmark_timeline_v2":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[` +
				makeTweetEntry("tweet-1791257321273778410", `{"__typename":"TweetTombstone","tombstone":{"text":{"text":"This Post was deleted by the Post author."}}}`) + `,` +
				makeTweetEntry("tweet-1791257321273778412", makeTimelineTweet("1791257321273778412", "1000000000000000010", "creator_one", "", "Page 3 active post")) + `,` +
				`{"entryId":"cursor-bottom-3","content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"0|end"}}` +
				`]}]}}}}`))

		default:
			// Page 1: active post + all tombstone variants + empty {} negative case + promoted noise.
			_, _ = w.Write([]byte(`{"data":{"bookmark_timeline_v2":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[` +
				makeTweetEntry("tweet-1791257321273778400", makeTimelineTweet("1791257321273778400", "1000000000000000010", "creator_one", "", "Active bookmarked post")) + `,` +
				makeTweetEntry("tweet-1791257321273778401", `{"__typename":"TweetTombstone","tombstone":{"text":{"text":"This Post was deleted by the Post author. https://help.x.com/rules"}}}`) + `,` +
				makeTweetEntry("tweet-1791257321273778402", `{"__typename":"TweetTombstone","tombstone":{"text":{"text":"You’re unable to view this Post because this account owner limits who can view their Posts."}}}`) + `,` +
				makeTweetEntry("tweet-1791257321273778403", `{"__typename":"TweetUnavailable","reason":"Protected"}`) + `,` +
				makeTweetEntry("tweet-1791257321273778404", `{"__typename":"TweetUnavailable","reason":"BounceDeleted"}`) + `,` +
				makeTweetEntry("tweet-1791257321273778405", `{"__typename":"TweetUnavailable","reason":"Suspended"}`) + `,` +
				makeTweetEntry("tweet-1791257321273778406", `{"__typename":"TweetWithVisibilityResults","tweet":{"__typename":"TweetUnavailable","reason":"Blocked"}}`) + `,` +
				`{"entryId":"conversationthread-1791257321273778400","content":{"entryType":"TimelineTimelineModule","displayType":"VerticalConversation","items":[{"entryId":"conversationthread-1791257321273778400-tweet-1791257321273778407","item":{"itemContent":{"itemType":"TimelineTombstone","tombstoneInfo":{"richText":{"text":"This Post was deleted by the Post author."}}}}}]}}` + `,` +
				// Missing/empty result without explicit tombstone type must NOT be fabricated as a tombstone.
				makeTweetEntry("tweet-1791257321273778409", `{}`) + `,` +
				`{"entryId":"promoted-tweet-bm","content":{"entryType":"TimelineTimelineItem","itemContent":{"itemType":"TimelineTweet","promotedMetadata":{"id":"ad"},"tweet_results":{"result":` + makeTimelineTweet("1791257321273778499", "1000000000000000010", "creator_one", "", "Promo") + `}}}}` + `,` +
				`{"entryId":"cursor-bottom-1","content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"BM_TOMB_PAGE2"}}` +
				`]}]}}}}`))
		}
	}, store, nil)

	seen := make(map[string]bool)

	// Page 1: existing Posts slice contains ONLY active post 400 (100% backward-compatible).
	p1, err := client.ListBookmarks(context.Background(), "", seen)
	if err != nil {
		t.Fatalf("ListBookmarks page 1 failed: %v", err)
	}
	if len(p1.Posts) != 1 || p1.Posts[0].ID != "1791257321273778400" || !p1.HasMore || p1.NextCursor != "BM_TOMB_PAGE2" {
		t.Fatalf("page 1 Posts/cursor = %+v", p1)
	}
	if len(p1.Tombstones) != 7 {
		t.Fatalf("len(page 1 Tombstones) = %d, want 7: %+v", len(p1.Tombstones), p1.Tombstones)
	}
	wantP1 := []struct {
		id    string
		kind  site.AccountTombstoneKind
		uKind string
	}{
		{"1791257321273778401", site.AccountTombstoneDeleted, site.ErrKindUnavailable},
		{"1791257321273778402", site.AccountTombstonePrivateOrUnavailable, site.ErrKindForbidden},
		{"1791257321273778403", site.AccountTombstonePrivateOrUnavailable, site.ErrKindForbidden},
		{"1791257321273778404", site.AccountTombstoneDeleted, site.ErrKindUnavailable},
		{"1791257321273778405", site.AccountTombstonePrivateOrUnavailable, site.ErrKindUnavailable},
		{"1791257321273778406", site.AccountTombstonePrivateOrUnavailable, site.ErrKindForbidden},
		{"1791257321273778407", site.AccountTombstoneDeleted, site.ErrKindUnavailable},
	}
	for i, w := range wantP1 {
		got := p1.Tombstones[i]
		if got.Site != site.X || got.ID != w.id || got.Kind != w.kind || got.UnavailableKind != w.uKind {
			t.Fatalf("p1.Tombstones[%d] = %+v, want %+v", i, got, w)
		}
		if strings.Contains(strings.ToLower(got.Reason), "http://") || strings.Contains(strings.ToLower(got.Reason), "https://") {
			t.Fatalf("p1.Tombstones[%d].Reason leaked URL: %q", i, got.Reason)
		}
	}

	// Page 2: tombstone-only page must preserve HasMore=true so reconciliation does not truncate!
	p2, err := client.ListBookmarks(context.Background(), p1.NextCursor, seen)
	if err != nil {
		t.Fatalf("ListBookmarks page 2 failed: %v", err)
	}
	if len(p2.Posts) != 0 || !p2.HasMore || p2.NextCursor != "BM_TOMB_PAGE3" || len(p2.Tombstones) != 2 {
		t.Fatalf("page 2 tombstone-only = %+v", p2)
	}
	if p2.Tombstones[0].ID != "1791257321273778410" || p2.Tombstones[0].Kind != site.AccountTombstoneDeleted ||
		p2.Tombstones[1].ID != "1791257321273778411" || p2.Tombstones[1].UnavailableKind != site.ErrKindForbidden {
		t.Fatalf("page 2 Tombstones = %+v", p2.Tombstones)
	}

	// Page 3: duplicate tombstone 410 deduped via seen, active post 412 collected, terminates cleanly.
	p3, err := client.ListBookmarks(context.Background(), p2.NextCursor, seen)
	if err != nil {
		t.Fatalf("ListBookmarks page 3 failed: %v", err)
	}
	if len(p3.Tombstones) != 0 || len(p3.Posts) != 1 || p3.Posts[0].ID != "1791257321273778412" || p3.HasMore {
		t.Fatalf("page 3 = %+v", p3)
	}
}

func TestListBookmarksTombstoneEntryIDPrefixAndMultiItemModuleSafety(t *testing.T) {
	t.Parallel()

	store := newTestXStore(t, "auth_token=SYNTH_TOMB2; ct0=SynthCT0Tomb0002")
	_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if !strings.HasSuffix(r.URL.Path, "/"+OpBookmarks) {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"bookmark_timeline_v2":{"timeline":{"instructions":[{"type":"TimelineAddEntries","entries":[` +
			// 1. Top-level tombstone-<snowflake> TimelineTombstone must NOT be dropped by isPromotedOrNoiseEntryID.
			`{"entryId":"tombstone-1791257321273778501","content":{"entryType":"TimelineTimelineItem","itemContent":{"itemType":"TimelineTombstone","tombstoneInfo":{"richText":{"text":"This Post was deleted by the Post author."}}}}}` + `,` +
			// 2. Top-level tombstone-<ordinal> (non-Snowflake small integer like "tombstone-1") must NOT be misparsed as tweet ID "1".
			`{"entryId":"tombstone-1","content":{"entryType":"TimelineTimelineItem","itemContent":{"itemType":"TimelineTombstone","tombstoneInfo":{"richText":{"text":"This Post is unavailable."}}}}}` + `,` +
			// 3. Multi-item module whose outer entryId contains -tweet-<id>, containing a sub-tombstone without snowflake ("...-tombstone-0")
			//    BEFORE the real sibling tweet with that same ID: must NOT borrow outer entryId and swallow the normal sibling tweet!
			`{"entryId":"conversationthread-tweet-1791257321273778502","content":{"entryType":"TimelineTimelineModule","displayType":"VerticalConversation","items":[` +
			`{"entryId":"conversationthread-tombstone-0","item":{"itemContent":{"itemType":"TimelineTombstone","tombstoneInfo":{"richText":{"text":"This Post was deleted by the Post author."}}}}},` +
			`{"entryId":"conversationthread-tombstone-1791257321273778503","item":{"itemContent":{"itemType":"TimelineTombstone","tombstoneInfo":{"richText":{"text":"You’re unable to view this Post because this account owner limits who can view their Posts."}}}}},` +
			`{"entryId":"conversationthread-tweet-1791257321273778502","item":{"itemContent":{"itemType":"TimelineTweet","tweet_results":{"result":` + makeTimelineTweet("1791257321273778502", "1000000000000000010", "creator_one", "", "Surviving sibling tweet in module") + `}}}}` +
			`]}}` + `,` +
			// 4. Single-item module whose only child has no tweet ID may still fall back to outer entryId.
			`{"entryId":"bookmarks-tweet-1791257321273778504","content":{"entryType":"TimelineTimelineModule","displayType":"VerticalConversation","items":[` +
			`{"entryId":"item-0","item":{"itemContent":{"itemType":"TimelineTombstone","tombstoneInfo":{"richText":{"text":"This Post was deleted by the Post author."}}}}}` +
			`]}}` + `,` +
			`{"entryId":"cursor-bottom-1","content":{"entryType":"TimelineTimelineCursor","cursorType":"Bottom","value":"0|end"}}` +
			`]}]}}}}`))
	}, store, nil)

	page, err := client.ListBookmarks(context.Background(), "", nil)
	if err != nil {
		t.Fatalf("ListBookmarks failed: %v", err)
	}

	// Sibling tweet 502 MUST survive in Posts!
	if len(page.Posts) != 1 || page.Posts[0].ID != "1791257321273778502" {
		t.Fatalf("Posts = %+v, want only surviving sibling tweet 1791257321273778502", page.Posts)
	}
	// Exact 3 valid snowflake tombstones: 501 (tombstone-<sf>), 503 (*-tombstone-<sf>), 504 (single-item module fallback).
	// Ordinal placeholders "tombstone-1" and "conversationthread-tombstone-0" must be ignored.
	if len(page.Tombstones) != 3 {
		t.Fatalf("len(Tombstones) = %d, want 3: %+v", len(page.Tombstones), page.Tombstones)
	}
	if page.Tombstones[0].ID != "1791257321273778501" || page.Tombstones[0].Kind != site.AccountTombstoneDeleted ||
		page.Tombstones[1].ID != "1791257321273778503" || page.Tombstones[1].Kind != site.AccountTombstonePrivateOrUnavailable || page.Tombstones[1].UnavailableKind != site.ErrKindForbidden ||
		page.Tombstones[2].ID != "1791257321273778504" || page.Tombstones[2].Kind != site.AccountTombstoneDeleted {
		t.Fatalf("Tombstones = %+v", page.Tombstones)
	}
	// Confirm shared isPromotedOrNoiseEntryID still rejects tombstone-* for user/list timelines.
	if !isPromotedOrNoiseEntryID("tombstone-1791257321273778501") {
		t.Fatal("shared isPromotedOrNoiseEntryID must remain unchanged for non-account timelines")
	}
}
