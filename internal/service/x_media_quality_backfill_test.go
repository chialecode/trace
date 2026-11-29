package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/x"
)

func TestXMediaQualityPlannerRTQuoteArticleThreadQuotesAndUnifiedLabels(t *testing.T) {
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
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	if library.XCacheStandardVersion != 4 {
		t.Fatalf("XCacheStandardVersion = %d, want 4", library.XCacheStandardVersion)
	}

	// 1. Offline scanSiteBackfillCandidates(site.X) picks up v3 items and skips v4 complete items.
	dirV3 := filepath.Join(b.lib.CacheDir(), "x", "9201", "posts", "1909800000000000001")
	dirV4 := filepath.Join(b.lib.CacheDir(), "x", "9201", "posts", "1909800000000000002")
	for _, d := range []string{dirV3, dirV4} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	metaV3, err := b.lib.SaveItem(dirV3, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909800000000000001", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "V3 item", Text: "V3 item", CacheStandardVersion: 3,
		Author: library.ItemAuthor{Site: "x", UID: "9201", UniqueID: "x9201", Name: "X9201"},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.lib.SaveItem(dirV4, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909800000000000002", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "V4 item", Text: "V4 item", CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "x", UID: "9201", UniqueID: "x9201", Name: "X9201"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cands, err := b.scanSiteBackfillCandidates(site.X, nil)
	if err != nil || len(cands) != 1 || cands[0].ItemKey != metaV3.ItemKey {
		t.Fatalf("scanSiteBackfillCandidates(X) = (%d, %v), want only %s", len(cands), err, metaV3.ItemKey)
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
	// Once upgraded to v4 with all 3 pages, re-inspection is a clean no-op (not a false conflict!).
	threadLocalV4 := threadLocal
	threadLocalV4.CacheStandardVersion = 4
	threadLocalV4.NotePages = append(threadLocalV4.NotePages, library.NotePageRecord{Index: 3, Kind: "image", MediaID: "3_rq1", Image: "images/03.png", FromOrigin: true})
	if dec := b.inspectXCachedPostDeferred(threadRemote, threadLocalV4, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp {
		t.Fatalf("upgraded v4 thread must skip no-op, got %+v", dec)
	}

	// 4. Card-only v3 post with card cover triggers inspectEnqueue; at v4 skips no-op.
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
	cardLocalV4 := cardLocalV3
	cardLocalV4.CacheStandardVersion = 4
	if dec := b.inspectXCachedPostDeferred(cardRemote, cardLocalV4, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp {
		t.Fatalf("card-only v4 cover must skip no-op, got %+v", dec)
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

	// 9. Unchanged complete v3 post stamps v4 cleanly via Tier 0 postInspect.
	unchangedRemote := x.Post{
		ID: "1909800000000000001", Text: "V3 item",
		Author: x.AuthorSummary{RestID: "9201", ScreenName: "x9201", Name: "X9201"},
	}
	decTier0 := b.inspectXCachedPostDeferred(unchangedRemote, metaV3, CacheQueueOriginBackfill)
	if decTier0.action != inspectSkipNoOp || decTier0.postInspect == nil {
		t.Fatalf("unchanged complete v3 item must return inspectSkipNoOp + Tier0 postInspect, got %+v", decTier0)
	}
	decTier0.postInspect()
	afterV4, ok, _ := b.lib.GetItem(metaV3.ItemKey)
	if !ok || afterV4.CacheStandardVersion != library.XCacheStandardVersion {
		t.Fatalf("Tier 0 postInspect did not stamp v4: std=%d", afterV4.CacheStandardVersion)
	}
}

func TestXArticlePlannerAndDTOSkipEmptyVideoBlocksAndPreserveCaptions(t *testing.T) {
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
