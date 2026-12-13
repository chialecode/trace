package service

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
)

func TestXMediaQualityPlannerRTQuoteArticleThreadQuotesAndUnifiedLabels(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	// 1. Quote Tweet of an X Article extracts originPost.Article while preserving quote author's commentary.
	quotedArtPost := &x.Post{
		ID:      "1909700000000000001",
		Author:  x.AuthorSummary{RestID: "9101", ScreenName: "quoter", Name: "Quoter"},
		Text:    "My commentary on this essay",
		IsQuote: true,
		Quoted: &x.Post{
			ID:     "1909700000000000002",
			Author: x.AuthorSummary{RestID: "9102", ScreenName: "essayist", Name: "Essayist"},
			Text:   "https://x.com/i/article/5001",
			Article: &x.Article{
				ID:        "a5001",
				RestID:    "5001",
				Title:     "Deep Technical Essay",
				PlainText: "Full essay body text.",
				Cover: &x.ArticleImage{
					MediaID:  "cov5001",
					ImageURL: "https://pbs.twimg.com/media/SynthArtCov5001?format=png&name=orig",
					Width:    1600,
					Height:   900,
				},
				Blocks: []x.ArticleBlock{
					{Type: x.ArticleBlockParagraph, Text: "Full essay body text."},
					{Type: x.ArticleBlockAtomic, Image: &x.ArticleImage{
						MediaID:  "img5001",
						ImageURL: "https://pbs.twimg.com/media/SynthArtImg5001?format=jpg&name=orig",
						Width:    1200,
						Height:   800,
					}},
				},
			},
		},
	}
	planQArt, err := b.buildXWorkPlanFromPost(quotedArtPost)
	if err != nil {
		t.Fatalf("buildXWorkPlanFromPost(quote article) failed: %v", err)
	}
	if planQArt.Article == nil || planQArt.Article.Title != "Deep Technical Essay" || len(planQArt.Article.CoverURLs) != 1 {
		t.Fatalf("quoted X Article was not extracted: %+v", planQArt.Article)
	}
	if planQArt.Desc != "My commentary on this essay" {
		t.Fatalf("quote commentary overwritten: desc=%q", planQArt.Desc)
	}

	// Degraded article stub inside Quoted/Retweeted must NOT be reused from timeline plan cache.
	stubRT := &x.Post{
		ID:        "1909700000000000003",
		Author:    x.AuthorSummary{RestID: "9101", ScreenName: "quoter", Name: "Quoter"},
		IsRetweet: true,
		Retweeted: &x.Post{
			ID:     "1909700000000000002",
			Author: x.AuthorSummary{RestID: "9102", ScreenName: "essayist", Name: "Essayist"},
			Card:   &x.RichCard{Kind: x.CardKindArticle, Title: "Stub"},
		},
	}
	if canReuseXPostPlan(stubRT, false) {
		t.Fatal("canReuseXPostPlan must return false for RT of degraded article stub")
	}

	// 2. Thread ancestor & continuation quoted media are collected, converting single-video focal tweet to image_note.
	threadPost := &x.Post{
		ID:     "1909700000000000010",
		Author: x.AuthorSummary{RestID: "9101", ScreenName: "threader", Name: "Threader"},
		Text:   "Focal video tweet",
		Media: []x.MediaItem{{
			Index:             1,
			MediaKey:          "7_focal1",
			Kind:              x.MediaKindVideo,
			Width:             1080,
			Height:            1920,
			DurationSec:       10,
			VideoURL:          "https://video.twimg.com/ext_tw_video/focal1/pu/vid/hevc/1080x1920/top.mp4",
			VideoFallbackURLs: []string{"https://video.twimg.com/ext_tw_video/focal1/pu/vid/avc1/540x960/low.mp4"},
			VideoBitrate:      8000000,
			VideoCodec:        "hevc",
		}},
		ThreadAncestors: []x.Post{{
			ID:      "1909700000000000009",
			Author:  x.AuthorSummary{RestID: "9101", ScreenName: "threader", Name: "Threader"},
			Text:    "Ancestor quoting a photo",
			IsQuote: true,
			Quoted: &x.Post{
				ID:     "1909700000000000099",
				Author: x.AuthorSummary{RestID: "9199", ScreenName: "other", Name: "Other"},
				Media: []x.MediaItem{{
					Index:    1,
					MediaKey: "3_ancq1",
					Kind:     x.MediaKindPhoto,
					ImageURL: "https://pbs.twimg.com/media/SynthAncQ1?format=png&name=orig",
				}},
			},
		}},
		Thread: []x.Post{{
			ID:      "1909700000000000011",
			Author:  x.AuthorSummary{RestID: "9101", ScreenName: "threader", Name: "Threader"},
			Text:    "Reply quoting a photo",
			IsQuote: true,
			Quoted: &x.Post{
				ID:     "1909700000000000098",
				Author: x.AuthorSummary{RestID: "9198", ScreenName: "other2", Name: "Other2"},
				Media: []x.MediaItem{{
					Index:    1,
					MediaKey: "3_repq1",
					Kind:     x.MediaKindPhoto,
					ImageURL: "https://pbs.twimg.com/media/SynthRepQ1?format=jpg&name=orig",
				}},
			},
		}},
	}
	planThread, err := b.buildXWorkPlanFromPost(threadPost)
	if err != nil {
		t.Fatalf("buildXWorkPlanFromPost(thread quotes) failed: %v", err)
	}
	if planThread.Kind != "dynamic" || len(planThread.Pages) != 3 {
		t.Fatalf("expected thread with ancestor/reply quoted media to have 3 pages, got kind=%q pages=%d", planThread.Kind, len(planThread.Pages))
	}
	if !planThread.Pages[0].FromOrigin || planThread.Pages[0].MediaID != "3_ancq1" ||
		planThread.Pages[1].FromOrigin || planThread.Pages[1].MediaID != "7_focal1" ||
		!planThread.Pages[2].FromOrigin || planThread.Pages[2].MediaID != "3_repq1" {
		t.Fatalf("unexpected thread page ordering/origin: %+v", planThread.Pages)
	}
	// Mirror contract + codec + unified quality label on focal page.
	focalPage := planThread.Pages[1]
	if len(focalPage.VideoURLs) != 1 || focalPage.Codec != "hevc" || focalPage.QualityName != "1080P" {
		t.Fatalf("focal page mirror/codec/label = (urls=%v codec=%q quality=%q)", focalPage.VideoURLs, focalPage.Codec, focalPage.QualityName)
	}

	// 3. Single video QualityName / VideoGear / AvailableGears / DTO all agree on uppercase short-edge tier.
	singleVidPost := &x.Post{
		ID:     "1909700000000000020",
		Author: x.AuthorSummary{RestID: "9101", ScreenName: "creator", Name: "Creator"},
		Text:   "Portrait 1080P video",
		Media: []x.MediaItem{{
			Index:        1,
			MediaKey:     "7_port1",
			Kind:         x.MediaKindVideo,
			Width:        1080,
			Height:       1920,
			DurationSec:  5,
			VideoURL:     "https://video.twimg.com/ext_tw_video/port1/pu/vid/avc1/1080x1920/hi.mp4",
			VideoBitrate: 5000000,
			VideoCodec:   "avc",
			Variants: []x.VideoVariant{
				{ContentType: "video/mp4", Width: 1080, Height: 1920, Bitrate: 5000000},
				{ContentType: "video/mp4", Width: 720, Height: 1280, Bitrate: 2176000},
			},
		}},
	}
	planSingle, err := b.buildXWorkPlanFromPost(singleVidPost)
	if err != nil {
		t.Fatalf("buildXWorkPlanFromPost(single video) failed: %v", err)
	}
	dtos := mapXMediaItems(singleVidPost.Media)
	if planSingle.QualityName != "1080P" || planSingle.VideoGear != "1080P" ||
		len(planSingle.AvailableGears) != 2 || planSingle.AvailableGears[0] != "1080P" || planSingle.AvailableGears[1] != "720P" ||
		len(dtos) != 1 || dtos[0].QualityLabel != "1080P" {
		t.Fatalf("unified label mismatch: plan=(%q,%q,%v) dto=%+v", planSingle.QualityName, planSingle.VideoGear, planSingle.AvailableGears, dtos)
	}
}

func TestXMediaQualityV4BackfillDetectionAndNoFalseConflicts(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	if library.XCacheStandardVersion != 5 {
		t.Fatalf("XCacheStandardVersion = %d, want 5", library.XCacheStandardVersion)
	}

	// 1. Offline scanSiteBackfillCandidates(site.X) picks up v4 items and skips v5 complete items.
	dirV4 := filepath.Join(b.lib.CacheDir(), "x", "9201", "posts", "1909800000000000001")
	dirV5 := filepath.Join(b.lib.CacheDir(), "x", "9201", "posts", "1909800000000000002")
	for _, d := range []string{dirV4, dirV5} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	metaV4, err := b.lib.SaveItem(dirV4, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909800000000000001", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "V4 item", Text: "V4 item", CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "x", UID: "9201", UniqueID: "x9201", Name: "X9201"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.lib.SaveItem(dirV5, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909800000000000002", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "V5 item", Text: "V5 item", CacheStandardVersion: 5,
		Author: library.ItemAuthor{Site: "x", UID: "9201", UniqueID: "x9201", Name: "X9201"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cands, err := b.scanSiteBackfillCandidates(site.X, nil)
	if err != nil || len(cands) != 1 || cands[0].ItemKey != metaV4.ItemKey {
		t.Fatalf("scanSiteBackfillCandidates(X) = (%d, %v), want only %s", len(cands), err, metaV4.ItemKey)
	}

	// 2. RT-of-Quote superset enrichment (v3 had 1 RT photo; v4 adds Quoted photo) -> inspectEnqueue, ZERO conflict!
	rtQuoteLocal := library.ItemMetadata{
		ItemKey: "x:dynamic:1909800000000000010", Site: "x", Kind: "dynamic", Status: "complete",
		Text: "RT text", CacheStandardVersion: 3,
		AssetIDs:  []string{"3_rt1"},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_rt1", Image: "images/01.jpg", FromOrigin: true}},
		Media:     []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	}
	rtQuoteRemote := x.Post{
		ID: "1909800000000000010", Text: "RT text", IsRetweet: true,
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201"},
		Retweeted: &x.Post{
			ID: "1909800000000000011", IsQuote: true,
			Media: []x.MediaItem{{Index: 1, MediaKey: "3_rt1", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/RT1?format=jpg&name=orig"}},
			Quoted: &x.Post{
				ID:    "1909800000000000012",
				Media: []x.MediaItem{{Index: 1, MediaKey: "3_qt1", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/QT1?format=png&name=orig"}},
			},
		},
	}
	if dec := b.inspectXCachedPostDeferred(rtQuoteRemote, rtQuoteLocal, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("RT-of-Quote v3->v4 superset must enqueue (not conflict), got %+v", dec)
	}

	// 3. Thread with newly extracted reply quoted media (v3 had 2 pages; v4 has 3 pages) -> inspectEnqueue, ZERO conflict!
	threadLocal := library.ItemMetadata{
		ItemKey: "x:dynamic:1909800000000000020", Site: "x", Kind: "dynamic", Status: "complete",
		Text: "Focal text\n\nReply text", CacheStandardVersion: 3,
		Thread: []library.ItemThreadPart{
			{ID: "1909800000000000020", Text: "Focal text", MediaIndexes: []int{1}},
			{ID: "1909800000000000021", Text: "Reply text", MediaIndexes: []int{2}},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "3_f1", Image: "images/01.jpg"},
			{Index: 2, Kind: "image", MediaID: "3_r1", Image: "images/02.jpg"},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg"},
			{Role: "image", Path: "images/02.jpg"},
		},
	}
	threadRemote := x.Post{
		ID: "1909800000000000020", Text: "Focal text",
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201"},
		Media:  []x.MediaItem{{Index: 1, MediaKey: "3_f1", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/F1?format=jpg&name=orig"}},
		Thread: []x.Post{{
			ID: "1909800000000000021", Text: "Reply text", IsQuote: true,
			Media: []x.MediaItem{{Index: 1, MediaKey: "3_r1", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/R1?format=jpg&name=orig"}},
			Quoted: &x.Post{
				ID:    "1909800000000000022",
				Media: []x.MediaItem{{Index: 1, MediaKey: "3_rq1", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/RQ1?format=png&name=orig"}},
			},
		}},
	}
	if dec := b.inspectXCachedPostDeferred(threadRemote, threadLocal, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("thread-quoted v3->v4 superset must enqueue (not conflict), got %+v", dec)
	}
	// Once upgraded to v5 with all 3 pages, re-inspection is a clean no-op (not a false conflict!).
	threadLocalV5 := threadLocal
	threadLocalV5.CacheStandardVersion = library.XCacheStandardVersion
	threadLocalV5.NotePages = append(threadLocalV5.NotePages, library.NotePageRecord{Index: 3, Kind: "image", MediaID: "3_rq1", Image: "images/03.png", FromOrigin: true})
	if dec := b.inspectXCachedPostDeferred(threadRemote, threadLocalV5, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp {
		t.Fatalf("upgraded v5 thread must skip no-op, got %+v", dec)
	}

	// 4. Card-only v3 post with card cover triggers inspectEnqueue; at v5 skips no-op.
	cardLocalV3 := library.ItemMetadata{
		ItemKey: "x:dynamic:1909800000000000030", Site: "x", Kind: "dynamic", Status: "complete",
		Text: "Check link", CacheStandardVersion: 3,
		Card:  &library.ItemRichCard{Kind: "webpage", Title: "Web"},
		Media: []library.MediaFile{{Role: "cover", Path: "cover.jpg"}},
	}
	cardRemote := x.Post{
		ID: "1909800000000000030", Text: "Check link",
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201"},
		Card:   &x.RichCard{Kind: x.CardKindWebpage, Title: "Web", CoverURL: "https://pbs.twimg.com/card_img/1/cov?format=jpg&name=orig"},
	}
	if dec := b.inspectXCachedPostDeferred(cardRemote, cardLocalV3, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("card-only v3 cover must enqueue for _large->_original check, got %+v", dec)
	}
	cardLocalV5 := cardLocalV3
	cardLocalV5.CacheStandardVersion = library.XCacheStandardVersion
	if dec := b.inspectXCachedPostDeferred(cardRemote, cardLocalV5, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp {
		t.Fatalf("card-only v5 cover must skip no-op, got %+v", dec)
	}

	// 5. Existing v3 X Article gaining unreferenced image OR embedded ApiVideo enqueues without conflict.
	artLocalV3 := library.ItemMetadata{
		ItemKey: "x:dynamic:1909800000000000040", Site: "x", Kind: "dynamic", Status: "complete",
		Text: "Essay body", CacheStandardVersion: 3,
		Media: []library.MediaFile{{Role: "cover", Path: "cover.jpg"}, {Role: "image", Path: "images/01.png"}},
		Article: &library.ItemArticle{
			Title: "Essay", CoverRel: "cover.jpg", PlainText: "Essay body",
			Blocks: []library.ItemArticleBlock{
				{Type: "unstyled", Text: "Essay body"},
				{Type: "atomic", MediaRel: "images/01.png"},
			},
		},
	}
	artRemoteExtra := x.Post{
		ID: "1909800000000000040", Text: "Essay body",
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201"},
		Article: &x.Article{
			Title: "Essay", PlainText: "Essay body",
			Cover: &x.ArticleImage{ImageURL: "https://pbs.twimg.com/media/Cov?format=jpg&name=orig"},
			Blocks: []x.ArticleBlock{
				{Type: x.ArticleBlockParagraph, Text: "Essay body"},
				{Type: x.ArticleBlockAtomic, Image: &x.ArticleImage{ImageURL: "https://pbs.twimg.com/media/Img1?format=png&name=orig"}},
				{Type: x.ArticleBlockAtomic, Image: &x.ArticleImage{ImageURL: "https://pbs.twimg.com/media/Img2?format=png&name=orig"}},
			},
			Videos: []x.MediaItem{{
				Index: 1, MediaKey: "7_artv1", Kind: x.MediaKindVideo,
				VideoURL: "https://video.twimg.com/ext_tw_video/artv1/pu/vid/avc1/1280x720/v.mp4",
			}},
		},
	}
	if dec := b.inspectXCachedPostDeferred(artRemoteExtra, artLocalV3, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("v3 article gaining unreferenced image + ApiVideo must enqueue (not conflict), got %+v", dec)
	}

	// 6. Permanently unavailable (ext_media_availability) missing item does not infinite-loop backfill.
	dmcaLocal := library.ItemMetadata{
		ItemKey: "x:dynamic:1909800000000000050", Site: "x", Kind: "dynamic", Status: "partial",
		Text: "DMCA video post", CacheStandardVersion: 4,
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "video", MediaID: "7_dmca"}},
		Missing:   []library.MissingRecord{{Item: "images/01.mp4", Reason: "该媒体因版权限制暂不可用"}},
	}
	dmcaRemote := x.Post{
		ID: "1909800000000000050", Text: "DMCA video post",
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201"},
		Media: []x.MediaItem{{
			Index: 1, MediaKey: "7_dmca", Kind: x.MediaKindVideo,
			Unavailable: true, UnavailableReason: "该媒体因版权限制暂不可用",
		}},
	}
	if dec := b.inspectXCachedPostDeferred(dmcaRemote, dmcaLocal, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp {
		t.Fatalf("still-unavailable DMCA media must skip no-op to avoid loop, got %+v", dec)
	}

	// 7. Quote of X Article (v3, Article==nil, Origin.Card==nil) triggers inspectEnqueue without conflict.
	qArtLocal := library.ItemMetadata{
		ItemKey: "x:dynamic:1909800000000000060", Site: "x", Kind: "dynamic", Status: "complete",
		Text: "My commentary", DynamicType: "forward", CacheStandardVersion: 3,
		Origin: &library.ItemOrigin{Site: "x", ID: "1909800000000000061", Text: "https://x.com/i/article/6061"},
	}
	qArtRemote := x.Post{
		ID: "1909800000000000060", Text: "My commentary", IsQuote: true,
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201"},
		Quoted: &x.Post{
			ID: "1909800000000000061",
			Article: &x.Article{
				Title: "Quoted Article", PlainText: "Full body",
				Cover: &x.ArticleImage{ImageURL: "https://pbs.twimg.com/media/QCov?format=jpg&name=orig"},
			},
		},
	}
	if dec := b.inspectXCachedPostDeferred(qArtRemote, qArtLocal, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("Quote of X Article < v4 must trigger inspectEnqueue, got %+v", dec)
	}

	// 8. unified_card / Note Tweet inline_media superset enrichment on v3 items enqueues without false conflict.
	ucLocalV3 := library.ItemMetadata{
		ItemKey: "x:dynamic:1909800000000000070", Site: "x", Kind: "dynamic", Status: "complete",
		Text: "Unified card tweet", CacheStandardVersion: 3,
		Card:  &library.ItemRichCard{Kind: "webpage", Title: "UC"},
		Media: []library.MediaFile{{Role: "cover", Path: "cover.jpg"}},
	}
	ucRemote := x.Post{
		ID: "1909800000000000070", Text: "Unified card tweet",
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201"},
		Card:   &x.RichCard{Kind: x.CardKindWebpage, Title: "UC", CoverURL: "https://pbs.twimg.com/media/UC1?format=png&name=orig"},
		Media: []x.MediaItem{
			{Index: 1, MediaKey: "3_uc1", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/UC1?format=png&name=orig"},
		},
	}
	if dec := b.inspectXCachedPostDeferred(ucRemote, ucLocalV3, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("unified_card newly extracted media < v4 must enqueue (not conflict), got %+v", dec)
	}

	inlineLocalV3 := library.ItemMetadata{
		ItemKey: "x:dynamic:1909800000000000071", Site: "x", Kind: "dynamic", Status: "complete",
		Text: "Long note tweet", CacheStandardVersion: 3,
		AssetIDs:  []string{"3_base1"},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_base1", Image: "images/01.jpg"}},
		Media:     []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	}
	inlineRemote := x.Post{
		ID: "1909800000000000071", Text: "Long note tweet",
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201"},
		Media: []x.MediaItem{
			{Index: 1, MediaKey: "3_base1", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/Base1?format=jpg&name=orig"},
			{Index: 2, MediaKey: "3_inline2", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/Inline2?format=png&name=orig"},
		},
	}
	if dec := b.inspectXCachedPostDeferred(inlineRemote, inlineLocalV3, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("note_tweet inline_media < v4 superset must enqueue (not conflict), got %+v", dec)
	}

	// 9. Unchanged complete v4 post stamps v5 cleanly via Tier 0 postInspect.
	unchangedRemote := x.Post{
		ID: "1909800000000000001", Text: "V4 item",
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201", Name: "X9201"},
	}
	decTier0 := b.inspectXCachedPostDeferred(unchangedRemote, metaV4, CacheQueueOriginBackfill)
	if decTier0.action != inspectSkipNoOp || decTier0.postInspect == nil {
		t.Fatalf("unchanged complete v4 item must return inspectSkipNoOp + Tier0 postInspect, got %+v", decTier0)
	}
	decTier0.postInspect()
	afterV5, ok, _ := b.lib.GetItem(metaV4.ItemKey)
	if !ok || afterV5.CacheStandardVersion != library.XCacheStandardVersion {
		t.Fatalf("Tier 0 postInspect did not stamp v5: std=%d", afterV5.CacheStandardVersion)
	}
}

func TestXArticlePlannerAndDTOSkipEmptyVideoBlocksAndPreserveCaptions(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	vid1 := x.MediaItem{
		MediaKey:     "7_art_vid_1",
		Kind:         x.MediaKindVideo,
		VideoURL:     "https://video.twimg.com/ext_tw_video/1/pu/vid/avc1/1280x720/a.mp4",
		Width:        1280,
		Height:       720,
		VideoBitrate: 2176000,
		VideoCodec:   "avc",
	}
	vid2 := x.MediaItem{
		MediaKey:     "7_art_vid_2",
		Kind:         x.MediaKindVideo,
		VideoURL:     "https://video.twimg.com/ext_tw_video/2/pu/vid/avc1/1280x720/b.mp4",
		Width:        1280,
		Height:       720,
		VideoBitrate: 2176000,
		VideoCodec:   "avc",
	}
	img1 := x.ArticleImage{
		MediaID:          "art_img_1",
		ImageURL:         "https://pbs.twimg.com/media/SynthArtImg1?format=png&name=orig",
		PublicPreviewURL: "https://pbs.twimg.com/media/SynthArtImg1?format=png&name=orig",
		Width:            800,
		Height:           600,
	}
	img2 := x.ArticleImage{
		MediaID:          "art_img_2",
		ImageURL:         "https://pbs.twimg.com/media/SynthArtImg2?format=png&name=orig",
		PublicPreviewURL: "https://pbs.twimg.com/media/SynthArtImg2?format=png&name=orig",
		Width:            1024,
		Height:           768,
	}
	art := &x.Article{
		Title:     "Article With Embedded Video Before Images",
		PlainText: "Body text.",
		Images:    []x.ArticleImage{img1, img2},
		Videos:    []x.MediaItem{vid1, vid2},
		Blocks: []x.ArticleBlock{
			{Type: x.ArticleBlockAtomic, Video: &vid1},
			{Type: x.ArticleBlockAtomic, Text: "Embedded demo clip caption", Video: &vid2},
			{Type: x.ArticleBlockAtomic, Image: &img1},
			{Type: x.ArticleBlockAtomic, Image: &img2},
		},
	}

	planned := buildXPlannedArticle(art)
	if planned == nil {
		t.Fatal("buildXPlannedArticle returned nil")
	}
	if len(planned.Blocks) != 3 {
		t.Fatalf("buildXPlannedArticle blocks len = %d, want 3 (pure video-only block skipped): %+v", len(planned.Blocks), planned.Blocks)
	}
	if planned.Blocks[0].Text != "Embedded demo clip caption" || len(planned.Blocks[0].ImageURLs) != 0 {
		t.Fatalf("planned block[0] = %+v, want video caption block", planned.Blocks[0])
	}
	if planned.Blocks[1].MediaID != "art_img_1" || planned.Blocks[2].MediaID != "art_img_2" {
		t.Fatalf("planned image blocks = %+v, %+v", planned.Blocks[1], planned.Blocks[2])
	}

	dto := mapXArticleDTO(art)
	if dto == nil {
		t.Fatal("mapXArticleDTO returned nil")
	}
	if len(dto.Blocks) != 3 {
		t.Fatalf("mapXArticleDTO blocks len = %d, want 3 (pure video-only block skipped): %+v", len(dto.Blocks), dto.Blocks)
	}
	if dto.Blocks[0].Text != "Embedded demo clip caption" || dto.Blocks[0].Image != nil {
		t.Fatalf("dto block[0] = %+v, want caption-only block", dto.Blocks[0])
	}
	if dto.Blocks[1].Image == nil || !strings.Contains(dto.Blocks[1].Image.ImageURL, "SynthArtImg1") ||
		dto.Blocks[2].Image == nil || !strings.Contains(dto.Blocks[2].Image.ImageURL, "SynthArtImg2") {
		t.Fatalf("dto image blocks = %+v", dto.Blocks)
	}

	plan, err := b.buildXWorkPlanFromPost(&x.Post{
		ID:      "1909800000000000099",
		Author:  x.AuthorSummary{RestID: "9299", ScreenName: "art_vid_u", Name: "ArtVid"},
		Article: art,
	})
	if err != nil {
		t.Fatalf("buildXWorkPlanFromPost: %v", err)
	}
	if len(plan.Pages) != 2 || plan.Pages[0].Kind != "video" || plan.Pages[1].Kind != "video" {
		t.Fatalf("expected 2 embedded video pages in plan.Pages, got %+v", plan.Pages)
	}
	if plan.Article == nil || len(plan.Article.Blocks) != 3 || plan.Article.Blocks[1].MediaID != "art_img_1" || plan.Article.Blocks[2].MediaID != "art_img_2" {
		t.Fatalf("plan.Article.Blocks = %+v", plan.Article)
	}
}

func TestXInspectDeferredV5BlindSpotsAndNominalBitrateNonLoop(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	smallJPG := synthJPEGBytes(t, 320, 240)
	fullJPG := synthJPEGBytes(t, 1280, 960)
	mp4Bytes := makeSynthMP4Bytes(t)

	// 1. Photo with lied manifest dims (manifest says 1280x960 while disk is 320x240) -> MUST inspectEnqueue (NOT Tier-0 v5!).
	dirPhoto := filepath.Join(b.lib.CacheDir(), "x", "9301", "posts", "1909900000000000001")
	photoMF := writeVerifiedLocalFile(t, dirPhoto, "images/01.jpg", smallJPG, "image", 1280, 960, 0)
	photoMeta, err := b.lib.SaveItem(dirPhoto, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909900000000000001", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Lied photo dims", Text: "Lied photo dims", CacheStandardVersion: 4,
		Author:    library.ItemAuthor{Site: "x", UID: "9301", UniqueID: "x9301", Name: "X9301"},
		Media:     []library.MediaFile{photoMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_p9301", Image: "images/01.jpg", Width: 1280, Height: 960}},
	})
	if err != nil {
		t.Fatal(err)
	}
	photoRemote := x.Post{
		ID: "1909900000000000001", Text: "Lied photo dims",
		Author: x.AuthorSummary{RestID: "9301", ScreenName: "x9301"},
		Media: []x.MediaItem{{
			Index: 1, MediaKey: "3_p9301", Kind: x.MediaKindPhoto, Width: 1280, Height: 960,
			ImageURL: "https://pbs.twimg.com/media/SynthP9301?format=jpg&name=orig",
		}},
	}
	if dec := b.inspectXCachedPostDeferred(photoRemote, photoMeta, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("photo with disk 320x240 < remote 1280x960 must inspectEnqueue (not Tier-0 v5), got %+v", dec)
	}

	// 2. Already full-res v4 photo whose manifest had stale 0x0 dims -> Tier-0 postInspect syncs disk dims & stamps v5 (0 download!).
	dirPhotoOK := filepath.Join(b.lib.CacheDir(), "x", "9301", "posts", "1909900000000000002")
	photoOKMF := writeVerifiedLocalFile(t, dirPhotoOK, "images/01.jpg", fullJPG, "image", 0, 0, 0)
	photoOKMeta, err := b.lib.SaveItem(dirPhotoOK, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909900000000000002", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Stale photo dims", Text: "Stale photo dims", CacheStandardVersion: 4,
		Author:    library.ItemAuthor{Site: "x", UID: "9301", UniqueID: "x9301", Name: "X9301"},
		Media:     []library.MediaFile{photoOKMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_p9302", Image: "images/01.jpg", Width: 0, Height: 0}},
	})
	if err != nil {
		t.Fatal(err)
	}
	photoOKRemote := x.Post{
		ID: "1909900000000000002", Text: "Stale photo dims",
		Author: x.AuthorSummary{RestID: "9301", ScreenName: "x9301"},
		Media: []x.MediaItem{{
			Index: 1, MediaKey: "3_p9302", Kind: x.MediaKindPhoto, Width: 1280, Height: 960,
			ImageURL: "https://pbs.twimg.com/media/SynthP9302?format=jpg&name=orig",
		}},
	}
	decPhotoOK := b.inspectXCachedPostDeferred(photoOKRemote, photoOKMeta, CacheQueueOriginBackfill)
	if decPhotoOK.action != inspectSkipNoOp || decPhotoOK.postInspect == nil {
		t.Fatalf("already-full-res v4 photo must use Tier-0 postInspect, got %+v", decPhotoOK)
	}
	decPhotoOK.postInspect()
	syncedPhoto, ok, _ := b.lib.GetItem(photoOKMeta.ItemKey)
	if !ok || syncedPhoto.CacheStandardVersion != library.XCacheStandardVersion ||
		len(syncedPhoto.Media) != 1 || syncedPhoto.Media[0].Width != 1280 || syncedPhoto.Media[0].Height != 960 ||
		len(syncedPhoto.NotePages) != 1 || syncedPhoto.NotePages[0].Width != 1280 || syncedPhoto.NotePages[0].Height != 960 {
		t.Fatalf("Tier-0 did not sync disk dims & stamp v5: std=%d media=%+v pages=%+v",
			syncedPhoto.CacheStandardVersion, syncedPhoto.Media, syncedPhoto.NotePages)
	}

	// 3. Single-video cover at v4 -> inspectEnqueue; at v5 -> inspectSkipNoOp;
	//    Single-video with local.Bitrate == 0 at v5 -> inspectEnqueue for same-res bitrate upgrade;
	//    Single-video with nominal Bitrate == 2,176,000 at v5 -> inspectSkipNoOp (nominal bitrate non-loop!).
	dirSV := filepath.Join(b.lib.CacheDir(), "x", "9301", "posts", "1909900000000000003")
	svCov := writeVerifiedLocalFile(t, dirSV, "cover.jpg", smallJPG, "cover", 320, 240, 0)
	svVid := writeVerifiedLocalFile(t, dirSV, "video.mp4", mp4Bytes, "video", 1280, 720, 2)
	svMetaV4, err := b.lib.SaveItem(dirSV, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909900000000000003", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Single video", Text: "Single video", DynamicType: "video", TypeLabel: "视频", Duration: 2, CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "x", UID: "9301", UniqueID: "x9301", Name: "X9301"},
		Media:  []library.MediaFile{svCov, svVid},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "7_sv9303", File: "video.mp4", Width: 1280, Height: 720, Bitrate: 2176000,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	svRemote := x.Post{
		ID: "1909900000000000003", Text: "Single video",
		Author: x.AuthorSummary{RestID: "9301", ScreenName: "x9301"},
		Media: []x.MediaItem{{
			Index: 1, MediaKey: "7_sv9303", Kind: x.MediaKindVideo,
			Width: 1280, Height: 720, DurationSec: 2, VideoBitrate: 2176000,
			ImageURL: "https://pbs.twimg.com/ext_tw_video_thumb/9303/pu/img/cov.jpg",
			VideoURL: "https://video.twimg.com/ext_tw_video/9303/pu/vid/avc1/1280x720/v.mp4",
		}},
	}
	if dec := b.inspectXCachedPostDeferred(svRemote, svMetaV4, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("single-video v4 cover must trigger inspectEnqueue (not Tier-0 v5), got %+v", dec)
	}
	svMetaV5 := svMetaV4
	svMetaV5.CacheStandardVersion = library.XCacheStandardVersion
	if dec := b.inspectXCachedPostDeferred(svRemote, svMetaV5, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp || dec.postInspect != nil {
		t.Fatalf("v5 single-video with matching nominal bitrate must skip no-op (anti-loop), got %+v", dec)
	}
	svMetaZeroBR := svMetaV5
	svZeroInfo := *svMetaV5.DouyinVideo
	svZeroInfo.Bitrate = 0
	svMetaZeroBR.DouyinVideo = &svZeroInfo
	if dec := b.inspectXCachedPostDeferred(svRemote, svMetaZeroBR, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("single-video with local.Bitrate==0 must inspectEnqueue on same-res remote Bitrate>0, got %+v", dec)
	}

	// 4. Mixed-post video page with legacy VideoInfo == nil AND mixed-post video/GIF covers AND local.Bitrate == 0.
	dirMX := filepath.Join(b.lib.CacheDir(), "x", "9301", "posts", "1909900000000000004")
	mxCov1 := writeVerifiedLocalFile(t, dirMX, "images/01.jpg", smallJPG, "cover", 320, 240, 0)
	mxGif1 := writeVerifiedLocalFile(t, dirMX, "images/01.mp4", mp4Bytes, "video", 640, 360, 2)
	mxGif1.GIF = true
	mxCov2 := writeVerifiedLocalFile(t, dirMX, "images/02.jpg", smallJPG, "cover", 320, 240, 0)
	mxVid2 := writeVerifiedLocalFile(t, dirMX, "images/02.mp4", mp4Bytes, "video", 1280, 720, 2)
	mxMetaNilVI, err := b.lib.SaveItem(dirMX, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909900000000000004", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Mixed post nil VideoInfo", Text: "Mixed post nil VideoInfo", DynamicType: "draw", TypeLabel: "图文", CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "x", UID: "9301", UniqueID: "x9301", Name: "X9301"},
		Media:  []library.MediaFile{mxCov1, mxGif1, mxCov2, mxVid2},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "video", GIF: true, MediaID: "16_g9304", Cover: "images/01.jpg", Video: "images/01.mp4", Width: 640, Height: 360, Duration: 2},
			{Index: 2, Kind: "video", MediaID: "7_v9304", Cover: "images/02.jpg", Video: "images/02.mp4", Width: 1280, Height: 720, Duration: 2, VideoInfo: nil},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Remote with NO covers so we specifically test legacy VideoInfo == nil!
	mxRemoteNoCov := x.Post{
		ID: "1909900000000000004", Text: "Mixed post nil VideoInfo",
		Author: x.AuthorSummary{RestID: "9301", ScreenName: "x9301"},
		Media: []x.MediaItem{
			{Index: 1, MediaKey: "16_g9304", Kind: x.MediaKindGIF, GIF: true, Width: 640, Height: 360, VideoURL: "https://video.twimg.com/tweet_video/g9304.mp4"},
			{Index: 2, MediaKey: "7_v9304", Kind: x.MediaKindVideo, Width: 1280, Height: 720, VideoBitrate: 2176000, VideoURL: "https://video.twimg.com/ext_tw_video/9304/pu/vid/1280x720/v.mp4"},
		},
	}
	if dec := b.inspectXCachedPostDeferred(mxRemoteNoCov, mxMetaNilVI, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("mixed-post video page with legacy VideoInfo==nil (< v5) must inspectEnqueue, got %+v", dec)
	}
	// With VideoInfo populated at v5 but Bitrate == 0 -> must still inspectEnqueue!
	mxMetaZeroBR := mxMetaNilVI
	mxMetaZeroBR.CacheStandardVersion = library.XCacheStandardVersion
	mxMetaZeroBR.NotePages = append([]library.NotePageRecord(nil), mxMetaNilVI.NotePages...)
	mxMetaZeroBR.NotePages[1].VideoInfo = &library.DouyinVideoInfo{MediaID: "7_v9304", File: "images/02.mp4", Width: 1280, Height: 720, Bitrate: 0}
	if dec := b.inspectXCachedPostDeferred(mxRemoteNoCov, mxMetaZeroBR, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("mixed-post video page with local.Bitrate==0 must inspectEnqueue on remote Bitrate>0, got %+v", dec)
	}
	// With VideoInfo populated with nominal Bitrate == 2,176,000 at v5 -> inspectSkipNoOp!
	mxMetaV5 := mxMetaZeroBR
	mxMetaV5.NotePages = append([]library.NotePageRecord(nil), mxMetaZeroBR.NotePages...)
	mxMetaV5.NotePages[1].VideoInfo = &library.DouyinVideoInfo{MediaID: "7_v9304", File: "images/02.mp4", Width: 1280, Height: 720, Bitrate: 2176000}
	mxRemoteWithCov := mxRemoteNoCov
	mxRemoteWithCov.Media = append([]x.MediaItem(nil), mxRemoteNoCov.Media...)
	mxRemoteWithCov.Media[0].ImageURL = "https://pbs.twimg.com/tweet_video_thumb/g9304.jpg"
	mxRemoteWithCov.Media[1].ImageURL = "https://pbs.twimg.com/ext_tw_video_thumb/9304/pu/img/v.jpg"
	if dec := b.inspectXCachedPostDeferred(mxRemoteWithCov, mxMetaV5, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp || dec.postInspect != nil {
		t.Fatalf("v5 mixed post with nominal bitrate & covers must skip no-op, got %+v", dec)
	}
	// At v4 with covers (and VideoInfo already matching!) -> GIF/video cover check must trigger inspectEnqueue!
	mxMetaV4Cov := mxMetaV5
	mxMetaV4Cov.CacheStandardVersion = 4
	if dec := b.inspectXCachedPostDeferred(mxRemoteWithCov, mxMetaV4Cov, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("v4 mixed-post GIF/video covers must trigger inspectEnqueue, got %+v", dec)
	}

	// 5. Article block image with low-res disk file (< remote dims) -> inspectEnqueue;
	//    Complete v5 X Article with 1 embedded video -> inspectSkipNoOp (NO false single-video conflict!).
	dirArt := filepath.Join(b.lib.CacheDir(), "x", "9301", "posts", "1909900000000000005")
	artCov := writeVerifiedLocalFile(t, dirArt, "cover.jpg", fullJPG, "cover", 1280, 960, 0)
	artImg := writeVerifiedLocalFile(t, dirArt, "images/02.jpg", smallJPG, "image", 1280, 960, 0) // lied dims!
	artVid := writeVerifiedLocalFile(t, dirArt, "images/01.mp4", mp4Bytes, "video", 1280, 720, 2)
	artMeta, err := b.lib.SaveItem(dirArt, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909900000000000005", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Article with 1 video", Text: "Essay text", CacheStandardVersion: library.XCacheStandardVersion,
		Author: library.ItemAuthor{Site: "x", UID: "9301", UniqueID: "x9301", Name: "X9301"},
		Media:  []library.MediaFile{artCov, artVid, artImg},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", MediaID: "7_artv9305", Video: "images/01.mp4", Width: 1280, Height: 720, Duration: 2,
			VideoInfo: &library.DouyinVideoInfo{MediaID: "7_artv9305", File: "images/01.mp4", Width: 1280, Height: 720, Bitrate: 2176000},
		}},
		Article: &library.ItemArticle{
			Title: "Article with 1 video", CoverRel: "cover.jpg", PlainText: "Essay text",
			Blocks: []library.ItemArticleBlock{
				{Type: "unstyled", Text: "Essay text"},
				{Type: "atomic", MediaRel: "images/02.jpg"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	artRemote := x.Post{
		ID: "1909900000000000005", Text: "Essay text",
		Author: x.AuthorSummary{RestID: "9301", ScreenName: "x9301"},
		Article: &x.Article{
			Title: "Article with 1 video", PlainText: "Essay text",
			Cover: &x.ArticleImage{ImageURL: "https://pbs.twimg.com/media/ArtC9305?format=jpg&name=orig", Width: 1280, Height: 960},
			Blocks: []x.ArticleBlock{
				{Type: x.ArticleBlockParagraph, Text: "Essay text"},
				{Type: x.ArticleBlockAtomic, Image: &x.ArticleImage{ImageURL: "https://pbs.twimg.com/media/ArtI9305?format=jpg&name=orig", Width: 1280, Height: 960}},
			},
			Videos: []x.MediaItem{{
				Index: 1, MediaKey: "7_artv9305", Kind: x.MediaKindVideo, Width: 1280, Height: 720, DurationSec: 2, VideoBitrate: 2176000,
				VideoURL: "https://video.twimg.com/ext_tw_video/9305/pu/vid/1280x720/v.mp4",
			}},
		},
	}
	if dec := b.inspectXCachedPostDeferred(artRemote, artMeta, CacheQueueOriginBackfill); dec.action != inspectEnqueue {
		t.Fatalf("article inline image with disk 320x240 < remote 1280x960 must inspectEnqueue (and not false-conflict on 1 embedded video), got %+v", dec)
	}
	// Replace disk inline image with real 1280x960 -> v5 article with 1 embedded video must skip no-op cleanly!
	_ = writeVerifiedLocalFile(t, dirArt, "images/02.jpg", fullJPG, "image", 1280, 960, 0)
	if dec := b.inspectXCachedPostDeferred(artRemote, artMeta, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp {
		t.Fatalf("complete v5 article with 1 embedded video must skip no-op (not false single-video conflict), got %+v", dec)
	}
}

func TestXBackfillV4ToV5EndToEndUpgradeAndConvergence(t *testing.T) {
	t.Parallel()
	smallJPG := synthJPEGBytes(t, 320, 240)
	fullJPG := synthJPEGBytes(t, 1280, 960)
	hdCoverPNG := historyThumbnailPNG(t, 1280, 720)
	mp4Bytes := makeSynthMP4Bytes(t)

	const (
		photoID = "1909950000000000001"
		videoID = "1909950000000000002"
		tier0ID = "1909950000000000003"
	)

	var (
		photoCDNHits atomic.Int32
		coverCDNHits atomic.Int32
		videoCDNHits atomic.Int32
		tier0CDNHits atomic.Int32
	)

	h := newXServiceTestHarness(t, func(o *Options) {
		o.DisableBgWorkers = false
	})
	if _, err := h.backend.LoginWithCookie(context.Background(), "x", synthXValidCookie, ""); err != nil {
		t.Fatalf("LoginWithCookie(x): %v", err)
	}

	h.mu.Lock()
	h.xHandler = func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case strings.Contains(r.URL.Path, "/TweetDetail"):
			vars := r.URL.Query().Get("variables")
			var entry string
			switch {
			case strings.Contains(vars, photoID):
				tweet := `{"__typename":"Tweet","rest_id":"` + photoID + `","core":{"user_results":{"result":` +
					synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, "", "", 10) +
					`}},"legacy":{"id_str":"` + photoID + `","full_text":"Photo backfill v4 to v5","extended_entities":{"media":[{"media_key":"3_bf1","type":"photo","media_url_https":"` + h.xSrv.URL + `/xcdn/media/photo_bf1.jpg","original_info":{"width":1280,"height":960}}]}}}`
				entry = synthXTweetEntry("tweet-"+photoID, tweet)
			case strings.Contains(vars, videoID):
				tweet := `{"__typename":"Tweet","rest_id":"` + videoID + `","core":{"user_results":{"result":` +
					synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, "", "", 10) +
					`}},"legacy":{"id_str":"` + videoID + `","full_text":"Video cover backfill v4 to v5","extended_entities":{"media":[{"media_key":"7_bf2","type":"video","media_url_https":"` + h.xSrv.URL + `/xcdn/ext_tw_video_thumb/bf2/cov.png","video_info":{"duration_millis":2000,"variants":[{"bitrate":2176000,"content_type":"video/mp4","url":"` + h.xSrv.URL + `/xcdn/ext_tw_video/bf2/pu/vid/avc1/1280x720/v.mp4"}]}}]}}}`
				entry = synthXTweetEntry("tweet-"+videoID, tweet)
			case strings.Contains(vars, tier0ID):
				tweet := `{"__typename":"Tweet","rest_id":"` + tier0ID + `","core":{"user_results":{"result":` +
					synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, "", "", 10) +
					`}},"legacy":{"id_str":"` + tier0ID + `","full_text":"Tier0 photo dims sync","extended_entities":{"media":[{"media_key":"3_bf3","type":"photo","media_url_https":"` + h.xSrv.URL + `/xcdn/media/photo_bf3.jpg","original_info":{"width":1280,"height":960}}]}}}`
				entry = synthXTweetEntry("tweet-"+tier0ID, tweet)
			default:
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(synthXTweetDetailEnvelope(entry)))
			return true
		case strings.Contains(r.URL.Path, "photo_bf1"):
			photoCDNHits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(fullJPG)))
			_, _ = w.Write(fullJPG)
			return true
		case strings.Contains(r.URL.Path, "ext_tw_video_thumb/bf2/cov"):
			coverCDNHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(hdCoverPNG)))
			_, _ = w.Write(hdCoverPNG)
			return true
		case strings.Contains(r.URL.Path, "ext_tw_video/bf2"):
			videoCDNHits.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			w.Header().Set("Content-Length", strconv.Itoa(len(mp4Bytes)))
			_, _ = w.Write(mp4Bytes)
			return true
		case strings.Contains(r.URL.Path, "photo_bf3"):
			tier0CDNHits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(fullJPG)))
			_, _ = w.Write(fullJPG)
			return true
		default:
			return false
		}
	}
	h.mu.Unlock()

	// Seed 3 v4 X items on disk:
	//  1) photoID: disk 320x240 with lied manifest 1280x960 -> must upgrade via backfill to 1280x960 + v5
	//  2) videoID: 1280x720 video with nominal Bitrate 2176000 (tiny VBR MP4) + 320x240 cover -> must upgrade cover to 1280x720, keep video (0 video CDN hits!) + v5
	//  3) tier0ID: already full-res 1280x960 disk photo with stale 0x0 manifest dims -> Tier-0 repairs dims + v5 with 0 CDN hits
	dir1 := filepath.Join(h.backend.lib.CacheDir(), "x", synthXCreatorRestID, "posts", photoID)
	mf1 := writeVerifiedLocalFile(t, dir1, "images/01.jpg", smallJPG, "image", 1280, 960, 0)
	meta1, err := h.backend.lib.SaveItem(dir1, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + photoID, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Photo backfill v4 to v5", Text: "Photo backfill v4 to v5", CacheStandardVersion: 4,
		Author:    library.ItemAuthor{Site: "x", UID: synthXCreatorRestID, UniqueID: synthXCreatorHandle, Name: synthXCreatorName},
		AssetIDs:  []string{"3_bf1"},
		Media:     []library.MediaFile{mf1},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_bf1", Image: "images/01.jpg", Width: 1280, Height: 960}},
	})
	if err != nil {
		t.Fatal(err)
	}

	dir2 := filepath.Join(h.backend.lib.CacheDir(), "x", synthXCreatorRestID, "posts", videoID)
	cov2 := writeVerifiedLocalFile(t, dir2, "cover.jpg", smallJPG, "cover", 1280, 720, 0)
	vid2 := writeVerifiedLocalFile(t, dir2, "video.mp4", mp4Bytes, "video", 1280, 720, 2)
	meta2, err := h.backend.lib.SaveItem(dir2, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + videoID, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Video cover backfill v4 to v5", Text: "Video cover backfill v4 to v5", Duration: 2, CacheStandardVersion: 4,
		Author:   library.ItemAuthor{Site: "x", UID: synthXCreatorRestID, UniqueID: synthXCreatorHandle, Name: synthXCreatorName},
		AssetIDs: []string{"7_bf2"},
		Media:    []library.MediaFile{cov2, vid2},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "7_bf2", File: "video.mp4", Gear: "720P", QualityName: "720P",
			Codec: "avc", Width: 1280, Height: 720, Bitrate: 2176000,
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	dir3 := filepath.Join(h.backend.lib.CacheDir(), "x", synthXCreatorRestID, "posts", tier0ID)
	mf3 := writeVerifiedLocalFile(t, dir3, "images/01.jpg", fullJPG, "image", 0, 0, 0)
	meta3, err := h.backend.lib.SaveItem(dir3, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + tier0ID, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Tier0 photo dims sync", Text: "Tier0 photo dims sync", CacheStandardVersion: 4,
		Author:    library.ItemAuthor{Site: "x", UID: synthXCreatorRestID, UniqueID: synthXCreatorHandle, Name: synthXCreatorName},
		AssetIDs:  []string{"3_bf3"},
		Media:     []library.MediaFile{mf3},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_bf3", Image: "images/01.jpg", Width: 0, Height: 0}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Offline scan discovers all 3 v4 items.
	cands, err := h.backend.scanSiteBackfillCandidates(site.X, nil)
	if err != nil || len(cands) != 3 {
		t.Fatalf("scanSiteBackfillCandidates(X) = (%d, %v), want 3", len(cands), err)
	}

	waitTaskDone := func(taskID string) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if tk, ok, _ := h.backend.dl.GetTask(taskID); ok && (tk.Status == "completed" || tk.Status == "failed" || tk.Status == "partial" || tk.Status == "canceled") {
				if tk.Status != "completed" {
					t.Fatalf("task %s ended status=%q err=%q", taskID, tk.Status, tk.ErrorMessage)
				}
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for task %s", taskID)
	}

	ctx := site.WithManualProbe(context.Background())
	for _, meta := range []library.ItemMetadata{meta1, meta2, meta3} {
		enq, postInspect, conflict, eErr := h.backend.executeOneSiteBackfillItem(ctx, site.X, meta)
		if eErr != nil || conflict != nil {
			t.Fatalf("executeOneSiteBackfillItem(%s) err=%v conflict=%+v", meta.ItemKey, eErr, conflict)
		}
		if postInspect != nil {
			postInspect()
		}
		for _, tid := range enq.taskIDs {
			waitTaskDone(tid)
		}
	}

	// Verify Item 1 (photo upgraded to real 1280x960 + v5).
	got1, ok, _ := h.backend.lib.GetItem(meta1.ItemKey)
	if !ok || got1.CacheStandardVersion != library.XCacheStandardVersion {
		t.Fatalf("item1 std=%d, want %d", got1.CacheStandardVersion, library.XCacheStandardVersion)
	}
	w1, h1, dimOK1 := download.DecodeImageDimensions(filepath.Join(got1.ItemDir, "images", "01.jpg"))
	if !dimOK1 || w1 != 1280 || h1 != 960 || got1.NotePages[0].Width != 1280 || got1.NotePages[0].Height != 960 {
		t.Fatalf("item1 not upgraded to 1280x960: disk=%dx%d page=%+v", w1, h1, got1.NotePages[0])
	}
	if photoCDNHits.Load() != 1 {
		t.Fatalf("item1 photoCDNHits = %d, want 1", photoCDNHits.Load())
	}

	// Verify Item 2 (cover upgraded to 1280x720 cover.png, video NOT redownloaded & retains nominal Bitrate 2176000 + v5).
	got2, ok, _ := h.backend.lib.GetItem(meta2.ItemKey)
	if !ok || got2.CacheStandardVersion != library.XCacheStandardVersion {
		t.Fatalf("item2 std=%d, want %d", got2.CacheStandardVersion, library.XCacheStandardVersion)
	}
	if got2.DouyinVideo == nil || got2.DouyinVideo.Bitrate != 2176000 {
		t.Fatalf("item2 must preserve nominal Bitrate 2176000, got %+v", got2.DouyinVideo)
	}
	covAfter2, foundCov2 := findMediaRoleFile(got2.Media, "cover")
	if !foundCov2 || covAfter2.Path != "cover.png" || covAfter2.Width != 1280 || covAfter2.Height != 720 {
		t.Fatalf("item2 cover not upgraded to 1280x720 cover.png: %+v", covAfter2)
	}
	if coverCDNHits.Load() != 1 || videoCDNHits.Load() != 0 {
		t.Fatalf("item2 expected coverHits=1 videoHits=0, got (%d,%d)", coverCDNHits.Load(), videoCDNHits.Load())
	}

	// Verify Item 3 (Tier-0 repaired dims to 1280x960 + stamped v5 with 0 CDN hits).
	got3, ok, _ := h.backend.lib.GetItem(meta3.ItemKey)
	if !ok || got3.CacheStandardVersion != library.XCacheStandardVersion ||
		got3.Media[0].Width != 1280 || got3.Media[0].Height != 960 ||
		got3.NotePages[0].Width != 1280 || got3.NotePages[0].Height != 960 {
		t.Fatalf("item3 Tier-0 dim sync failed: std=%d media=%+v pages=%+v", got3.CacheStandardVersion, got3.Media, got3.NotePages)
	}
	if tier0CDNHits.Load() != 0 {
		t.Fatalf("item3 Tier-0 must make 0 CDN hits, got %d", tier0CDNHits.Load())
	}

	// Convergence / anti-loop: offline backfill scan now returns 0 candidates!
	afterCands, err := h.backend.scanSiteBackfillCandidates(site.X, nil)
	if err != nil || len(afterCands) != 0 {
		t.Fatalf("after v5 backfill, scanSiteBackfillCandidates(X) = (%d, %v), want 0 (anti-loop)", len(afterCands), err)
	}
}

func TestBuildXWorkPlanFromPostNestedOriginMedia(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	// 1. RT -> Quote with media on both middle and inner: Pages preserve FromNestedOrigin accurately.
	rtMixed := &x.Post{
		ID:        "1909900000000000001",
		Author:    x.AuthorSummary{RestID: "9401", ScreenName: "rt_u", Name: "RT User"},
		IsRetweet: true,
		Retweeted: &x.Post{
			ID:      "1909900000000000002",
			Author:  x.AuthorSummary{RestID: "9402", ScreenName: "mid_u", Name: "Mid User"},
			Text:    "middle text",
			IsQuote: true,
			Media: []x.MediaItem{{
				Index: 1, MediaKey: "3_mid_p1", Kind: x.MediaKindPhoto,
				ImageURL: "https://pbs.twimg.com/media/SynthMid1?format=jpg&name=orig",
			}},
			Quoted: &x.Post{
				ID:     "1909900000000000003",
				Author: x.AuthorSummary{RestID: "9403", ScreenName: "in_u", Name: "Inner User"},
				Text:   "inner text",
				Media: []x.MediaItem{{
					Index: 1, MediaKey: "3_in_p1", Kind: x.MediaKindPhoto,
					ImageURL: "https://pbs.twimg.com/media/SynthIn1?format=png&name=orig",
				}},
			},
		},
	}
	planMixed, err := b.buildXWorkPlanFromPost(rtMixed)
	if err != nil {
		t.Fatalf("buildXWorkPlanFromPost(rtMixed): %v", err)
	}
	if len(planMixed.Pages) != 2 ||
		!planMixed.Pages[0].FromOrigin || planMixed.Pages[0].FromNestedOrigin ||
		!planMixed.Pages[1].FromOrigin || !planMixed.Pages[1].FromNestedOrigin {
		t.Fatalf("planMixed.Pages flags mismatch: %+v", planMixed.Pages)
	}
	effItems, _, _ := rtMixed.EffectiveMediaWithOrigin()
	dtos := mapXMediaItems(effItems)
	if len(dtos) != 2 || dtos[0].FromNestedOrigin || !dtos[1].FromOrigin || !dtos[1].FromNestedOrigin {
		t.Fatalf("mapXMediaItems FromNestedOrigin mismatch: %+v", dtos)
	}

	// 2. RT -> Quote -> Single progressive MP4 video propagates VideoFromNestedOrigin=true.
	rtSingleVid := &x.Post{
		ID:        "1909900000000000011",
		Author:    x.AuthorSummary{RestID: "9401", ScreenName: "rt_u", Name: "RT User"},
		IsRetweet: true,
		Retweeted: &x.Post{
			ID:      "1909900000000000012",
			Author:  x.AuthorSummary{RestID: "9402", ScreenName: "mid_u", Name: "Mid User"},
			IsQuote: true,
			Quoted: &x.Post{
				ID:     "1909900000000000013",
				Author: x.AuthorSummary{RestID: "9403", ScreenName: "in_u", Name: "Inner User"},
				Media: []x.MediaItem{{
					Index: 1, MediaKey: "7_in_mp4", Kind: x.MediaKindVideo,
					Width: 1280, Height: 720, DurationSec: 8,
					ImageURL:     "https://pbs.twimg.com/ext_tw_video_thumb/in_mp4/pu/img/thumb.jpg",
					VideoURL:     "https://video.twimg.com/ext_tw_video/in_mp4/pu/vid/avc1/1280x720/hi.mp4",
					VideoBitrate: 2176000,
				}},
			},
		},
	}
	planSingle, err := b.buildXWorkPlanFromPost(rtSingleVid)
	if err != nil {
		t.Fatalf("buildXWorkPlanFromPost(rtSingleVid): %v", err)
	}
	if !planSingle.VideoFromOrigin || !planSingle.VideoFromNestedOrigin || len(planSingle.Pages) != 0 {
		t.Fatalf("planSingle = (vidOrig=%v vidNested=%v pages=%d), want true/true/0", planSingle.VideoFromOrigin, planSingle.VideoFromNestedOrigin, len(planSingle.Pages))
	}

	// 3. RT -> Quote -> Single HLS-only video routes to single-video path with VideoFromOrigin+VideoFromNestedOrigin.
	rtSingleHLS := &x.Post{
		ID:        "1909900000000000021",
		Author:    x.AuthorSummary{RestID: "9401", ScreenName: "rt_u", Name: "RT User"},
		IsRetweet: true,
		Retweeted: &x.Post{
			ID:      "1909900000000000022",
			Author:  x.AuthorSummary{RestID: "9402", ScreenName: "mid_u", Name: "Mid User"},
			IsQuote: true,
			Quoted: &x.Post{
				ID:     "1909900000000000023",
				Author: x.AuthorSummary{RestID: "9403", ScreenName: "in_u", Name: "Inner User"},
				Media: []x.MediaItem{{
					Index: 1, MediaKey: "7_in_hls", Kind: x.MediaKindVideo,
					HLSOnly:  true,
					ImageURL: "https://pbs.twimg.com/ext_tw_video_thumb/in_hls/pu/img/thumb.jpg",
				}},
			},
		},
	}
	planHLS, err := b.buildXWorkPlanFromPost(rtSingleHLS)
	if err != nil {
		t.Fatalf("buildXWorkPlanFromPost(rtSingleHLS): %v", err)
	}
	if !planHLS.HLSOnly || !planHLS.VideoFromOrigin || !planHLS.VideoFromNestedOrigin || len(planHLS.Pages) != 0 {
		t.Fatalf("planHLS = (hls=%v vidOrig=%v vidNested=%v pages=%d), want true/true/true/0", planHLS.HLSOnly, planHLS.VideoFromOrigin, planHLS.VideoFromNestedOrigin, len(planHLS.Pages))
	}

	// 4. buildXPlannedPageFromMedia preserves FromNestedOrigin.
	pg := buildXPlannedPageFromMedia(x.MediaItem{
		MediaKey:         "7_in_mp4",
		Kind:             x.MediaKindVideo,
		FromOrigin:       true,
		FromNestedOrigin: true,
		VideoURL:         "https://video.twimg.com/ext_tw_video/in_mp4/pu/vid/avc1/1280x720/hi.mp4",
	}, 1)
	if !pg.FromOrigin || !pg.FromNestedOrigin {
		t.Fatalf("buildXPlannedPageFromMedia lost FromNestedOrigin: %+v", pg)
	}
}
