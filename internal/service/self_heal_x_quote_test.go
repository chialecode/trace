package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/storage"
)

const (
	synthXQuoteHolderID = "1909700000000000301"
	synthXQuotedID      = "1909700000000000302"
)

func unidentifiedXOrigin() *library.ItemOrigin {
	return &library.ItemOrigin{Site: "x", Unavailable: true, UnavailableReason: "引用的原帖已被删除或不可见"}
}

func quoteLinks(id string) []library.ItemLink {
	return []library.ItemLink{{Label: "x.com/quoted_author/…", URL: "https://twitter.com/quoted_author/status/" + id}}
}

func TestItemHasUnidentifiedXQuote(t *testing.T) {
	t.Parallel()
	selfLink := []library.ItemLink{{URL: "https://x.com/me/status/" + synthXQuoteHolderID}}
	cases := []struct {
		name string
		meta library.ItemMetadata
		want bool
	}{
		{
			name: "outer quote unavailable without id, links name the quoted post",
			meta: library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Links: quoteLinks(synthXQuotedID), Origin: unidentifiedXOrigin()},
			want: true,
		},
		{
			name: "nested quote unavailable without id, origin links name it",
			meta: library.ItemMetadata{Site: "x", RawID: "1909700000000000300", Origin: &library.ItemOrigin{
				Site: "x", ID: synthXQuoteHolderID, Author: library.ItemAuthor{UID: "9301"}, Text: "quote comment",
				Links: quoteLinks(synthXQuotedID), Origin: unidentifiedXOrigin(),
			}},
			want: true,
		},
		{
			name: "only a link to the post itself",
			meta: library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Links: selfLink, Origin: unidentifiedXOrigin()},
		},
		{
			name: "unavailable origin that keeps its id",
			meta: library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Links: quoteLinks(synthXQuotedID), Origin: &library.ItemOrigin{
				Site: "x", ID: synthXQuotedID, Unavailable: true,
			}},
		},
		{
			name: "available origin",
			meta: library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Links: quoteLinks(synthXQuotedID), Origin: &library.ItemOrigin{
				Site: "x", ID: synthXQuotedID, Author: library.ItemAuthor{UID: "9302"}, Text: "visible",
			}},
		},
		{
			name: "not an X item",
			meta: library.ItemMetadata{Site: "weibo", RawID: synthXQuoteHolderID, Links: quoteLinks(synthXQuotedID), Origin: unidentifiedXOrigin()},
		},
		{
			name: "archived snapshot",
			meta: library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, ArchivedOf: "x:dynamic:" + synthXQuoteHolderID, Links: quoteLinks(synthXQuotedID), Origin: unidentifiedXOrigin()},
		},
	}
	for _, tc := range cases {
		if got := itemHasUnidentifiedXQuote(tc.meta); got != tc.want {
			t.Errorf("%s: itemHasUnidentifiedXQuote = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestXTier0ReplacesUnidentifiedQuoteOrigin(t *testing.T) {
	t.Parallel()
	quotedPost := func() *x.Post {
		return &x.Post{
			ID:           synthXQuotedID,
			Author:       x.AuthorSummary{RestID: "9302", ScreenName: "quoted_author", Name: "Quoted"},
			Text:         "visible quoted post",
			CanonicalURL: "https://x.com/quoted_author/status/" + synthXQuotedID,
		}
	}

	t.Run("outer quote read from TweetDetail replaces it", func(t *testing.T) {
		meta := library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Origin: unidentifiedXOrigin()}
		post := &x.Post{ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "me"}, IsQuote: true, Quoted: quotedPost()}
		if !applyXTier0MetadataBackfill(&meta, post) {
			t.Fatal("applyXTier0MetadataBackfill reported no change")
		}
		if o := meta.Origin; o == nil || o.Unavailable || o.ID != synthXQuotedID || o.Text != "visible quoted post" {
			t.Fatalf("origin = %+v, want the quoted post", o)
		}
	})

	nestedMeta := func(nested *library.ItemOrigin) library.ItemMetadata {
		return library.ItemMetadata{Site: "x", RawID: "1909700000000000300", Origin: &library.ItemOrigin{
			Site: "x", ID: synthXQuoteHolderID, Author: library.ItemAuthor{UID: "9301", UniqueID: "mid"}, Text: "quote comment",
			Links: quoteLinks(synthXQuotedID), Origin: nested,
		}}
	}
	retweetOf := func(mid *x.Post) *x.Post {
		return &x.Post{ID: "1909700000000000300", Author: x.AuthorSummary{RestID: "9300", ScreenName: "rt_user"}, IsRetweet: true, Retweeted: mid}
	}
	midWith := func(quoted *x.Post, ref *x.QuotedRef, unavailable string) *x.Post {
		return &x.Post{
			ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "mid"}, Text: "quote comment",
			IsQuote: true, Quoted: quoted, QuotedRef: ref,
			OriginUnavailable: unavailable != "", OriginUnavailableReason: unavailable,
		}
	}

	t.Run("nested quote read from TweetDetail replaces it", func(t *testing.T) {
		meta := nestedMeta(unidentifiedXOrigin())
		if !applyXTier0MetadataBackfill(&meta, retweetOf(midWith(quotedPost(), nil, ""))) {
			t.Fatal("applyXTier0MetadataBackfill reported no change")
		}
		if n := meta.Origin.Origin; n == nil || n.Unavailable || n.ID != synthXQuotedID || n.Text != "visible quoted post" {
			t.Fatalf("nested origin = %+v, want the quoted post", n)
		}
	})

	t.Run("a deleted nested quote keeps its id and reason", func(t *testing.T) {
		meta := nestedMeta(unidentifiedXOrigin())
		deleted := &x.Post{ID: synthXQuotedID, Unavailable: true, UnavailableReason: "该帖子已被删除"}
		if !applyXTier0MetadataBackfill(&meta, retweetOf(midWith(deleted, nil, "该帖子已被删除"))) {
			t.Fatal("applyXTier0MetadataBackfill reported no change")
		}
		if n := meta.Origin.Origin; n == nil || !n.Unavailable || n.ID != synthXQuotedID || n.UnavailableReason != "该帖子已被删除" {
			t.Fatalf("nested origin = %+v, want unavailable with id and reason", n)
		}
	})

	t.Run("a list reference alone does not replace it", func(t *testing.T) {
		meta := nestedMeta(unidentifiedXOrigin())
		ref := &x.QuotedRef{ID: synthXQuotedID, ScreenName: "quoted_author", URL: "https://x.com/quoted_author/status/" + synthXQuotedID}
		_ = applyXTier0MetadataBackfill(&meta, retweetOf(midWith(nil, ref, "")))
		if n := meta.Origin.Origin; n == nil || !n.Unavailable || n.ID != "" {
			t.Fatalf("nested origin = %+v, want it left for TweetDetail", n)
		}
	})

	t.Run("a stored quote with content is kept", func(t *testing.T) {
		stored := &library.ItemOrigin{Site: "x", ID: synthXQuotedID, Author: library.ItemAuthor{UID: "9302"}, Text: "stored text"}
		meta := nestedMeta(stored)
		other := quotedPost()
		other.Text = "remote text"
		_ = applyXTier0MetadataBackfill(&meta, retweetOf(midWith(other, nil, "")))
		if n := meta.Origin.Origin; n.Text != "stored text" {
			t.Fatalf("nested origin text = %q, Tier 0 must not overwrite stored content", n.Text)
		}
	})

	t.Run("a stored origin without author id or text but with other content is kept", func(t *testing.T) {
		card := &library.ItemRichCard{Kind: "webpage", Title: "card title", URL: "https://example.com/a"}
		meta := library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Origin: &library.ItemOrigin{
			Site: "x", ID: synthXQuotedID, Author: library.ItemAuthor{Name: "Quoted"}, PubTs: 1_700_000_000, Card: card,
		}}
		post := &x.Post{ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "me"}, IsQuote: true, Quoted: quotedPost()}
		_ = applyXTier0MetadataBackfill(&meta, post)
		if o := meta.Origin; o.Card == nil || o.PubTs != 1_700_000_000 || o.Text != "" {
			t.Fatalf("origin = %+v, want the stored snapshot kept", o)
		}
	})

	t.Run("a quote that is visible again replaces its unavailable origin", func(t *testing.T) {
		meta := library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Origin: &library.ItemOrigin{
			Site: "x", ID: synthXQuotedID, Unavailable: true, UnavailableReason: "This post is from a suspended account.",
		}}
		post := &x.Post{ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "me"}, IsQuote: true, Quoted: quotedPost()}
		if !applyXTier0MetadataBackfill(&meta, post) {
			t.Fatal("applyXTier0MetadataBackfill reported no change")
		}
		if o := meta.Origin; o.Unavailable || o.Text != "visible quoted post" {
			t.Fatalf("origin = %+v, want the visible quoted post", o)
		}
		deleted := &x.Post{ID: synthXQuotedID, Unavailable: true, UnavailableReason: "该帖子已被删除"}
		again := &x.Post{ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "me"}, IsQuote: true, Quoted: deleted,
			OriginUnavailable: true, OriginUnavailableReason: "该帖子已被删除"}
		if applyXTier0MetadataBackfill(&meta, again) || meta.Origin.Unavailable {
			t.Fatalf("origin = %+v, an unavailable read must not replace the visible snapshot", meta.Origin)
		}
	})

	t.Run("a deleted quote over a bare reference changes nothing", func(t *testing.T) {
		bare := &library.ItemOrigin{
			Site: "x", ID: synthXQuotedID, CanonicalURL: "https://x.com/quoted_author/status/" + synthXQuotedID,
			Author: library.ItemAuthor{UniqueID: "quoted_author"},
		}
		meta := library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Links: quoteLinks(synthXQuotedID), Origin: bare}
		deleted := &x.Post{ID: synthXQuotedID, Unavailable: true, UnavailableReason: "该帖子已被删除"}
		post := &x.Post{
			ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "me"}, IsQuote: true, Quoted: deleted,
			OriginUnavailable: true, OriginUnavailableReason: "该帖子已被删除",
		}
		if applyXTier0MetadataBackfill(&meta, post) {
			t.Fatalf("applyXTier0MetadataBackfill reported a change, origin = %+v", meta.Origin)
		}
	})

	t.Run("replacing a bare reference keeps its stored nested snapshot", func(t *testing.T) {
		const innerID = "1909700000000000303"
		storedInner := &library.ItemOrigin{Site: "x", ID: innerID, Author: library.ItemAuthor{UID: "9303"}, Text: "stored inner text"}
		meta := library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Origin: &library.ItemOrigin{
			Site: "x", ID: synthXQuotedID, CanonicalURL: "https://x.com/quoted_author/status/" + synthXQuotedID,
			Author: library.ItemAuthor{UniqueID: "quoted_author"}, Origin: storedInner,
		}}
		quoted := quotedPost()
		quoted.IsQuote = true
		quoted.OriginUnavailable = true
		quoted.OriginUnavailableReason = "引用的原帖已被删除或不可见"
		quoted.Quoted = &x.Post{ID: innerID, Unavailable: true, UnavailableReason: "引用的原帖已被删除或不可见"}
		post := &x.Post{ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "me"}, IsQuote: true, Quoted: quoted}
		if !applyXTier0MetadataBackfill(&meta, post) {
			t.Fatal("applyXTier0MetadataBackfill reported no change")
		}
		if o := meta.Origin; o == nil || o.Text != "visible quoted post" || o.Origin == nil || o.Origin.Text != "stored inner text" {
			t.Fatalf("origin = %+v, want the quoted post with the stored nested snapshot", o)
		}
	})
}

func TestStockSelfHealXUnidentifiedQuoteSeedsRecheckOnce(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)
	loc := testLocations(t)
	if err := os.MkdirAll(loc.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(loc.DefaultCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	done := SelfHealMarkerRecord{CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)}
	preSH := selfHealFile{Version: selfHealSchemaVersion, Markers: map[string]SelfHealMarkerRecord{}}
	for _, m := range []string{
		selfHealMarkerSwapV1,
		selfHealMarkerHashMismatchLocalModifiedV1,
		selfHealMarkerMediaIDOfflineBackfillV2,
		selfHealMarkerBiliVideoTextHistoryBackfillV1,
		selfHealMarkerStockQualityRecheckSeedV1,
		selfHealMarkerStockBiliProbedRecheckSeedV1,
		selfHealMarkerStockDyWbRetryRecheckSeedV1,
		selfHealMarkerWeiboBlockedCardCoverV1,
		selfHealMarkerDouyinStory25BackfillV1,
		selfHealMarkerWeiboVideoValidationBackfillV1,
	} {
		preSH.Markers[m] = done
	}
	if err := storage.WriteJSONAtomic(filepath.Join(loc.DataDir, selfHealFileName), preSH, 0o600); err != nil {
		t.Fatal(err)
	}

	db, _, _, err := storage.OpenSQLite(filepath.Join(loc.DataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, loc.DefaultCacheDir, loc.DataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	save := func(id string, links []library.ItemLink, origin *library.ItemOrigin) {
		t.Helper()
		dir := filepath.Join(loc.DefaultCacheDir, "x", "9300", "forwards", id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(dir, library.ItemMetadata{
			Version: 1, ID: "dynamic:" + id, Site: "x", Kind: "dynamic", Status: "complete",
			Title: "quote " + id, Text: "quote comment", PubTs: nowStart.Add(-30 * 24 * time.Hour).Unix(),
			Author: library.ItemAuthor{Site: "x", UID: "9300", UniqueID: "rt_user", Name: "RT User"},
			Links:  links, Origin: origin,
		}); err != nil {
			t.Fatal(err)
		}
	}
	const (
		outerID   = "1909700000000000311"
		nestedID  = "1909700000000000312"
		keptID    = "1909700000000000313"
		noLinkID  = "1909700000000000314"
		quotedID2 = "1909700000000000315"
	)
	save(outerID, quoteLinks(synthXQuotedID), unidentifiedXOrigin())
	save(nestedID, nil, &library.ItemOrigin{
		Site: "x", ID: synthXQuoteHolderID, Author: library.ItemAuthor{UID: "9301"}, Text: "quote comment",
		Links: quoteLinks(quotedID2), Origin: unidentifiedXOrigin(),
	})
	save(keptID, quoteLinks(synthXQuotedID), &library.ItemOrigin{Site: "x", ID: synthXQuotedID, Unavailable: true})
	save(noLinkID, nil, unidentifiedXOrigin())
	_ = db.Close()

	open := func() *Backend {
		t.Helper()
		b, err := NewBackend(Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clock,
			CacheQueueRand:   func(int) int { return 0 },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := b.WaitBackgroundSelfHeal(context.Background()); err != nil {
			_ = b.Close()
			t.Fatalf("WaitBackgroundSelfHeal: %v", err)
		}
		return b
	}
	seededKeys := func() map[string]int {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(loc.DataDir, cacheQueueFileName))
		if err != nil {
			t.Fatalf("read cache-queue.json: %v", err)
		}
		var qf cacheQueueFile
		if err := json.Unmarshal(raw, &qf); err != nil {
			t.Fatalf("unmarshal cache-queue.json: %v", err)
		}
		keys := map[string]int{}
		for _, rec := range qf.Tasks {
			if isQualityRecheckRecord(rec) && rec.Origin == CacheQueueOriginStockRecheck && rec.Site == "x" {
				for _, k := range rec.RecheckItemKeys {
					keys[k]++
				}
			}
		}
		return keys
	}

	b1 := open()
	rec, ok := b1.selfHeal.marker(selfHealMarkerStockXUnidentifiedQuoteRecheckSeedV1)
	if !ok || rec.Stats["x"] != 2 {
		_ = b1.Close()
		t.Fatalf("marker = %+v ok=%v, want x=2", rec, ok)
	}
	_ = b1.Close()
	keys := seededKeys()
	if len(keys) != 2 || keys["x:dynamic:"+outerID] != 1 || keys["x:dynamic:"+nestedID] != 1 {
		t.Fatalf("seeded keys = %v, want the outer and nested quotes only", keys)
	}

	b2 := open()
	_ = b2.Close()
	if again := seededKeys(); len(again) != 2 || again["x:dynamic:"+outerID] != 1 {
		t.Fatalf("seeded keys after restart = %v, want no second seeding", again)
	}
}

// The recheck of a repaired item must not raise a conflict: media of the
// quote (top-level, or quoted by the retweeted post) is new media, and a
// nested quote without media is fixed by Tier 0 after the inspection.
func TestXInspectUnidentifiedQuoteWithoutConflict(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{Locations: testLocations(t), Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	outerLocal := library.ItemMetadata{
		ItemKey: "x:dynamic:" + synthXQuoteHolderID, Site: "x", Kind: "dynamic", Status: "complete",
		Text: "quote comment", CacheStandardVersion: library.XCacheStandardVersion,
		Links: quoteLinks(synthXQuotedID), Origin: unidentifiedXOrigin(),
	}
	outerRemote := x.Post{
		ID: synthXQuoteHolderID, Text: "quote comment", IsQuote: true,
		Author: x.AuthorSummary{RestID: "9301", ScreenName: "me"},
		Quoted: &x.Post{
			ID: synthXQuotedID, Author: x.AuthorSummary{RestID: "9302", ScreenName: "quoted_author"}, Text: "visible quoted post",
			Media: []x.MediaItem{{Index: 1, MediaKey: "3_q1", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/SynthQ1?format=jpg&name=orig"}},
		},
	}
	if dec := b.inspectXCachedPostDeferred(outerRemote, outerLocal, CacheQueueOriginStockRecheck); dec.action != inspectEnqueue {
		t.Fatalf("outer quote with new media: action = %v, want enqueue without conflict", dec.action)
	}

	dir := filepath.Join(b.lib.CacheDir(), "x", "9300", "forwards", "1909700000000000320")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	nestedLocal, err := b.lib.SaveItem(dir, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909700000000000320", Site: "x", Kind: "dynamic", Status: "complete",
		Text: "RT", CacheStandardVersion: library.XCacheStandardVersion,
		Author: library.ItemAuthor{Site: "x", UID: "9300", UniqueID: "rt_user", Name: "RT User"},
		Origin: &library.ItemOrigin{
			Site: "x", ID: synthXQuoteHolderID, Author: library.ItemAuthor{Site: "x", UID: "9301", UniqueID: "mid"}, Text: "quote comment",
			Links: quoteLinks(synthXQuotedID), Origin: unidentifiedXOrigin(),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	nestedRemote := x.Post{
		ID: "1909700000000000320", Text: "RT", IsRetweet: true,
		Author: x.AuthorSummary{RestID: "9300", ScreenName: "rt_user"},
		Retweeted: &x.Post{
			ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "mid"}, Text: "quote comment", IsQuote: true,
			Quoted: &x.Post{ID: synthXQuotedID, Author: x.AuthorSummary{RestID: "9302", ScreenName: "quoted_author"}, Text: "visible quoted post"},
		},
	}
	dec := b.inspectXCachedPostDeferred(nestedRemote, nestedLocal, CacheQueueOriginStockRecheck)
	if dec.action == inspectConflict {
		t.Fatalf("nested quote: action = conflict %+v", dec.conflict)
	}
	if dec.postInspect == nil {
		t.Fatal("nested quote: no Tier 0 work scheduled")
	}
	dec.postInspect()
	fresh, ok, err := b.lib.GetItem(nestedLocal.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if n := fresh.Origin.Origin; n == nil || n.Unavailable || n.ID != synthXQuotedID || n.Text != "visible quoted post" {
		t.Fatalf("nested origin after Tier 0 = %+v, want the quoted post", n)
	}
}

// A timeline payload never stands in for TweetDetail on an item whose stored
// quote names no post: the payload may also leave the quote unnamed, and the
// one-time repair would then end without reading it.
func TestXTimelinePostNeedsDetailForUnidentifiedQuote(t *testing.T) {
	t.Parallel()
	timelinePost := &x.Post{
		ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "me"}, Text: "quoting",
		IsQuote: true, OriginUnavailable: true, OriginUnavailableReason: "引用的原帖已被删除或不可见",
	}
	broken := library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID, Links: quoteLinks(synthXQuotedID), Origin: unidentifiedXOrigin()}
	if !xTimelinePostNeedsDetail(timelinePost, broken) {
		t.Fatal("an item with an unidentified quote matched from the timeline, want TweetDetail")
	}
	plain := &x.Post{ID: synthXQuoteHolderID, Author: x.AuthorSummary{RestID: "9301", ScreenName: "me"}, Text: "plain"}
	if xTimelinePostNeedsDetail(plain, library.ItemMetadata{Site: "x", RawID: synthXQuoteHolderID}) {
		t.Fatal("a complete timeline post for a plain item needs TweetDetail, want the timeline match")
	}
}
