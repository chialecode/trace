package download

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func TestXMediaQualityVideoCodecFromContainerVideoSAndMirrorRefresh(t *testing.T) {
	mp4Payload := buildSynthProgressiveMP4Bytes(t)

	var expiredHits, freshHits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := strings.ToLower(r.Host)
		if host == "" {
			host = strings.ToLower(r.URL.Host)
		}
		switch {
		case host == "video-s.twimg.com" && r.URL.Path == "/ext_tw_video/801/pu/vid/1920x1080/expired.mp4":
			expiredHits.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case host == "video-s.twimg.com" && r.URL.Path == "/ext_tw_video/801/pu/vid/1920x1080/fresh.mp4":
			freshHits.Add(1)
			serveRangeBytes(w, r, mp4Payload, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)

	const postID = "1791257321273791001"
	planner.setWorkPlan(postID, func(call int) (WorkDownloadPlan, error) {
		vidURL := "https://video-s.twimg.com/ext_tw_video/801/pu/vid/1920x1080/expired.mp4"
		if call >= 2 {
			vidURL = "https://video-s.twimg.com/ext_tw_video/801/pu/vid/1920x1080/fresh.mp4"
		}
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + postID,
			TargetID:     postID,
			Kind:         "single_mp4",
			CanonicalURL: "https://x.com/synth_u/status/" + postID,
			AuthorUID:    "900001",
			AuthorName:   "Synth Creator",
			Title:        "Top variant only on video-s.twimg.com",
			Desc:         "Top variant only on video-s.twimg.com",
			PubTs:        1763800100,
			DurationSec:  1,
			Codec:        "", // URL lacks codec segment: container summary must win
			QualityName:  "1080P",
			VideoGear:    "1080P",
			Width:        1920,
			Height:       1080,
			Bitrate:      10368000,
			MediaID:      "7_801",
			VideoURLs:    []string{vidURL},
			Transport:    site.XMediaTransport("", false),
		}, nil
	})

	task, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{
		TargetID: postID,
		Source:   "manual",
	})
	if err != nil {
		t.Fatalf("EnqueueXWork failed: %v", err)
	}
	got := waitForTaskTerminal(t, mgr, task.TaskID, 10*time.Second)
	if got.Status != "completed" {
		t.Fatalf("task status = %q err=%q, want completed", got.Status, got.ErrorMessage)
	}
	if expiredHits.Load() != 1 || freshHits.Load() < 1 || planner.callCount(postID) < 2 {
		t.Fatalf("expected 403 -> refresh top URL on video-s.twimg.com: expired=%d fresh=%d planCalls=%d",
			expiredHits.Load(), freshHits.Load(), planner.callCount(postID))
	}

	item, ok, err := libStore.GetItem("x:dynamic:" + postID)
	if err != nil || !ok {
		t.Fatalf("GetItem = (%v, %v)", ok, err)
	}
	if item.CacheStandardVersion != library.XCacheStandardVersion {
		t.Fatalf("CacheStandardVersion = %d, want %d", item.CacheStandardVersion, library.XCacheStandardVersion)
	}
	if item.DouyinVideo == nil || item.DouyinVideo.Codec == "" {
		t.Fatalf("expected container-detected codec when plan.Codec empty, got %+v", item.DouyinVideo)
	}
}

func TestXMediaQualityCardCoverV3ToV4UpgradeDowngradeAnd404Fallback(t *testing.T) {
	smallJPEG := buildSynthJPEG(t, 320, 180)
	largePNG := buildSynthPNG(t, 1280, 720)
	tinyPNG := buildSynthPNG(t, 160, 90)

	var coverHits atomic.Int32
	var mode atomic.Int32 // 0=serve largePNG, 1=serve tinyPNG (downgrade), 2=404
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		coverHits.Add(1)
		switch mode.Load() {
		case 0:
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(largePNG)))
			_, _ = w.Write(largePNG)
		case 1:
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(tinyPNG)))
			_, _ = w.Write(tinyPNG)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)

	seedCardItem := func(postID string, coverBytes []byte, coverExt string, stdVer int) library.ItemMetadata {
		t.Helper()
		itemDir := filepath.Join(libStore.CacheDir(), "x", "900002", "posts", postID)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		coverRel := "cover" + coverExt
		coverFull := filepath.Join(itemDir, coverRel)
		if err := os.WriteFile(coverFull, coverBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		w, h, _ := DecodeImageDimensions(coverFull)
		meta, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version:              1,
			ID:                   "dynamic:" + postID,
			Site:                 "x",
			Kind:                 "dynamic",
			Status:               "complete",
			Title:                "Card post " + postID,
			Desc:                 "Card post " + postID,
			Text:                 "Card post " + postID,
			DynamicType:          "word",
			TypeLabel:            "文字",
			URL:                  "https://x.com/synth_u/status/" + postID,
			PubTs:                1763800200,
			CacheStandardVersion: stdVer,
			Author:               library.ItemAuthor{Site: "x", UID: "900002", UniqueID: "synth_u", Name: "Synth"},
			Card:                 &library.ItemRichCard{Kind: "webpage", Label: "网页链接", Title: "Card " + postID, URL: "https://example.org/p"},
			Media: []library.MediaFile{{
				Role:   "cover",
				Path:   coverRel,
				Width:  w,
				Height: h,
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return meta
	}

	makeCardPlan := func(postID string) WorkDownloadPlan {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + postID,
			TargetID:     postID,
			Kind:         "image_note",
			CanonicalURL: "https://x.com/synth_u/status/" + postID,
			AuthorUID:    "900002",
			AuthorName:   "Synth",
			Title:        "Card post " + postID,
			Desc:         "Card post " + postID,
			PubTs:        1763800200,
			Card:         &site.RichCardSummary{Kind: "webpage", Label: "网页链接", Title: "Card " + postID, URL: "https://example.org/p"},
			CoverURLs:    []string{"https://pbs.twimg.com/card_img/900/cover?format=png&name=orig"},
			Transport:    site.XMediaTransport("", false),
		}
	}

	// 1. v3 320x180 cover.jpg upgrades cleanly to 1280x720 cover.png and stamps v4.
	const idUpgrade = "1791257321273791010"
	seedCardItem(idUpgrade, smallJPEG, ".jpg", 3)
	planner.setWorkPlan(idUpgrade, func(_ int) (WorkDownloadPlan, error) { return makeCardPlan(idUpgrade), nil })
	mode.Store(0)
	coverHits.Store(0)

	tk1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idUpgrade, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tk1.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("upgrade task = %q err=%q", got.Status, got.ErrorMessage)
	}
	item1, ok, _ := libStore.GetItem("x:dynamic:" + idUpgrade)
	if !ok || item1.CacheStandardVersion != library.XCacheStandardVersion {
		t.Fatalf("upgraded item std=%d, want %d", item1.CacheStandardVersion, library.XCacheStandardVersion)
	}
	if len(item1.Media) != 1 || item1.Media[0].Path != "cover.png" || item1.Media[0].Width != 1280 || item1.Media[0].Height != 720 {
		t.Fatalf("expected upgraded 1280x720 cover.png, got %+v", item1.Media)
	}
	// Old cover.jpg must be atomically retired (zero orphan files).
	if _, statErr := os.Stat(filepath.Join(item1.ItemDir, "cover.jpg")); !os.IsNotExist(statErr) {
		t.Fatalf("old cover.jpg was not cleaned up after atomic swap")
	}

	// Re-running at v4 must reuse local cover with ZERO CDN requests!
	coverHits.Store(0)
	tk1b, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idUpgrade, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tk1b.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("v4 re-run task = %q err=%q", got.Status, got.ErrorMessage)
	}
	if coverHits.Load() != 0 {
		t.Fatalf("v4 card cover must reuse local file with 0 CDN hits, got %d", coverHits.Load())
	}

	// 2. Downgrade guard: v3 1280x720 cover.png rejects smaller 160x90 remote and preserves V1!
	const idNoDowngrade = "1791257321273791011"
	seedCardItem(idNoDowngrade, largePNG, ".png", 3)
	planner.setWorkPlan(idNoDowngrade, func(_ int) (WorkDownloadPlan, error) { return makeCardPlan(idNoDowngrade), nil })
	mode.Store(1)

	tk2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idNoDowngrade, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tk2.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("downgrade-guard task = %q err=%q", got.Status, got.ErrorMessage)
	}
	item2, ok, _ := libStore.GetItem("x:dynamic:" + idNoDowngrade)
	if !ok || len(item2.Media) != 1 || item2.Media[0].Path != "cover.png" {
		t.Fatalf("downgrade guard item media = %+v", item2.Media)
	}
	w2, h2, okDim := DecodeImageDimensions(filepath.Join(item2.ItemDir, "cover.png"))
	if !okDim || w2 != 1280 || h2 != 720 {
		t.Fatalf("downgrade guard overwrote 1280x720 with %dx%d", w2, h2)
	}

	// 3. 404 fallback guard: v3 cover.jpg preserved when remote cover 404s!
	const idFallback = "1791257321273791012"
	seedCardItem(idFallback, smallJPEG, ".jpg", 3)
	planner.setWorkPlan(idFallback, func(_ int) (WorkDownloadPlan, error) { return makeCardPlan(idFallback), nil })
	mode.Store(2)

	tk3, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idFallback, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tk3.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("404-fallback task = %q err=%q", got.Status, got.ErrorMessage)
	}
	item3, ok, _ := libStore.GetItem("x:dynamic:" + idFallback)
	if !ok || len(item3.Media) != 1 || item3.Media[0].Path != "cover.jpg" || len(item3.Missing) != 0 {
		t.Fatalf("404 fallback must retain local cover.jpg without missing record, got media=%+v missing=%+v", item3.Media, item3.Missing)
	}
}

func TestXMediaQualityUnavailableReasonHLSOnlyGIFAndArticleUpgrade(t *testing.T) {
	pngBytes := buildSynthPNG(t, 640, 480)
	mp4Bytes := buildSynthProgressiveMP4Bytes(t)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/media/"):
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(pngBytes)))
			_, _ = w.Write(pngBytes)
		case strings.HasPrefix(r.URL.Path, "/ext_tw_video/"):
			serveRangeBytes(w, r, mp4Bytes, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)

	// 1. Mixed post with valid photo + DMCA unavailable video + HLS-only GIF records clean missing reasons.
	const idMixed = "1791257321273791020"
	planner.setWorkPlan(idMixed, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + idMixed,
			TargetID:     idMixed,
			Kind:         "image_note",
			CanonicalURL: "https://x.com/synth_u/status/" + idMixed,
			AuthorUID:    "900003",
			AuthorName:   "Synth",
			Title:        "Unavailable + HLS GIF post",
			Desc:         "Unavailable + HLS GIF post",
			PubTs:        1763800300,
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "3_ok1", Width: 640, Height: 480, ImageURLs: []string{"https://pbs.twimg.com/media/SynthOk1?format=png&name=orig"}},
				{Index: 2, Kind: "video", MediaID: "7_dmca", UnavailableReason: "该媒体因版权限制暂不可用"},
				{Index: 3, Kind: "gif", MediaID: "16_hlsgif", HLSOnly: true},
			},
			Transport: site.XMediaTransport("", false),
		}, nil
	})
	tk1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idMixed, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	got1 := waitForTaskTerminal(t, mgr, tk1.TaskID, 10*time.Second)
	if got1.Status != "partial" {
		t.Fatalf("mixed unavailable/HLS-GIF status = %q err=%q, want partial", got1.Status, got1.ErrorMessage)
	}
	item1, ok, _ := libStore.GetItem("x:dynamic:" + idMixed)
	if !ok || len(item1.Missing) != 2 {
		t.Fatalf("expected 2 missing records (DMCA + HLS-only GIF), got %+v", item1.Missing)
	}
	if item1.Missing[0].Reason != "该媒体因版权限制暂不可用" || item1.Missing[1].Reason != XHLSOnlyMissingReason {
		t.Fatalf("unexpected missing reasons: %+v", item1.Missing)
	}

	// 2. Existing v3 X Article (with 1 inline image, 0 NotePages) gaining embedded ApiVideo page upgrades cleanly without ConflictReasonMedia!
	const idArtVid = "1791257321273791021"
	artDir := filepath.Join(libStore.CacheDir(), "x", "900003", "posts", idArtVid)
	if err := os.MkdirAll(filepath.Join(artDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "cover.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(artDir, "images", "01.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = libStore.SaveItem(artDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + idArtVid,
		Site:                 "x",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "Article With Video",
		Desc:                 "Article body text.",
		Text:                 "Article body text.",
		DynamicType:          "article",
		TypeLabel:            "文章",
		URL:                  "https://x.com/synth_u/status/" + idArtVid,
		PubTs:                1763800301,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "x", UID: "900003", UniqueID: "synth_u", Name: "Synth"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.png", Width: 640, Height: 480},
			{Role: "image", Path: "images/01.png", Width: 640, Height: 480},
		},
		Article: &library.ItemArticle{
			Title:     "Article With Video",
			CoverRel:  "cover.png",
			PlainText: "Article body text.",
			Blocks: []library.ItemArticleBlock{
				{Type: "unstyled", Text: "Article body text."},
				{Type: "atomic", MediaRel: "images/01.png"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	planner.setWorkPlan(idArtVid, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + idArtVid,
			TargetID:     idArtVid,
			Kind:         "image_note",
			CanonicalURL: "https://x.com/synth_u/status/" + idArtVid,
			AuthorUID:    "900003",
			AuthorName:   "Synth",
			Title:        "Article With Video",
			Desc:         "Article body text.",
			PubTs:        1763800301,
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "video", MediaID: "7_artv1", Width: 1280, Height: 720, DurationSec: 1, QualityName: "720P", VideoURLs: []string{"https://video.twimg.com/ext_tw_video/artv1/pu/vid/1280x720/v.mp4"}},
			},
			Article: &PlannedArticle{
				Title:     "Article With Video",
				PlainText: "Article body text.",
				CoverURLs: []string{"https://pbs.twimg.com/media/SynthArtCov?format=png&name=orig"},
				Blocks: []PlannedArticleBlock{
					{Type: "unstyled", Text: "Article body text."},
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthArtImg1?format=png&name=orig"}, MediaID: "img1"},
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthArtImgUnref?format=png&name=orig"}, MediaID: "img2"},
				},
			},
			Transport: site.XMediaTransport("", false),
		}, nil
	})
	tk2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idArtVid, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	got2 := waitForTaskTerminal(t, mgr, tk2.TaskID, 10*time.Second)
	if got2.Status != "completed" {
		t.Fatalf("v3->v4 article+video upgrade failed (must not false-conflict): status=%q err=%q", got2.Status, got2.ErrorMessage)
	}
	item2, ok, _ := libStore.GetItem("x:dynamic:" + idArtVid)
	if !ok || item2.CacheStandardVersion != library.XCacheStandardVersion || len(item2.NotePages) != 1 || item2.NotePages[0].Video != "images/01.mp4" {
		t.Fatalf("upgraded article+video item = %+v", item2)
	}
	if item2.Article == nil || len(item2.Article.Blocks) != 3 || item2.Article.Blocks[1].MediaRel != "images/02.png" || item2.Article.Blocks[2].MediaRel != "images/03.png" {
		t.Fatalf("upgraded article blocks = %+v", item2.Article)
	}

	// 3. Quote Tweet of X Article upgrading v3 (Article==nil, Origin!=nil) -> v4 preserves quote commentary and caches article images with zero conflict!
	const idQuoteArt = "1791257321273791022"
	qDir := filepath.Join(libStore.CacheDir(), "x", "900003", "forwards", idQuoteArt)
	if err := os.MkdirAll(qDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_, err = libStore.SaveItem(qDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + idQuoteArt, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "My quote commentary", Desc: "My quote commentary", Text: "My quote commentary",
		DynamicType: "forward", TypeLabel: "引用帖子",
		URL: "https://x.com/synth_u/status/" + idQuoteArt, PubTs: 1763800302,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "x", UID: "900003", UniqueID: "synth_u", Name: "Synth"},
		Via:                  &library.ItemVia{Reason: library.ViaForward, Site: "x", UID: "900003", Name: "Synth"},
		Origin: &library.ItemOrigin{
			Site: "x", ID: "1791257321273791099",
			Author: library.ItemAuthor{Site: "x", UID: "900099", UniqueID: "essayist", Name: "Essayist"},
			Text:   "https://x.com/i/article/9009",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	planner.setWorkPlan(idQuoteArt, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idQuoteArt, TargetID: idQuoteArt, Kind: "dynamic",
			CanonicalURL: "https://x.com/synth_u/status/" + idQuoteArt,
			AuthorUID:    "900003", AuthorName: "Synth",
			Title: "My quote commentary", Desc: "My quote commentary", PubTs: 1763800302,
			IsForward: true, IsQuote: true,
			OriginID: "1791257321273791099", OriginAuthorUID: "900099", OriginAuthorName: "Essayist", OriginText: "https://x.com/i/article/9009",
			Article: &PlannedArticle{
				Title:     "Quoted Essay Title",
				PlainText: "Quoted essay full body.",
				CoverURLs: []string{"https://pbs.twimg.com/media/SynthQArtCov?format=png&name=orig"},
				Blocks: []PlannedArticleBlock{
					{Type: "unstyled", Text: "Quoted essay full body."},
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthQArtImg1?format=png&name=orig"}, MediaID: "qimg1"},
				},
			},
			Transport: site.XMediaTransport("", false),
		}, nil
	})
	tk3, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idQuoteArt, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got3 := waitForTaskTerminal(t, mgr, tk3.TaskID, 10*time.Second); got3.Status != "completed" {
		t.Fatalf("quote-article v3->v4 upgrade failed: status=%q err=%q", got3.Status, got3.ErrorMessage)
	}
	item3, ok, _ := libStore.GetItem("x:dynamic:" + idQuoteArt)
	if !ok || item3.CacheStandardVersion != library.XCacheStandardVersion {
		t.Fatalf("quote-article item std=%d", item3.CacheStandardVersion)
	}
	if item3.Text != "My quote commentary" || item3.Title != "My quote commentary" {
		t.Fatalf("quote commentary/title overwritten: title=%q text=%q", item3.Title, item3.Text)
	}
	if item3.Article == nil || item3.Article.Title != "Quoted Essay Title" || item3.Article.CoverRel != "cover.png" || len(item3.Article.Blocks) != 2 || item3.Article.Blocks[1].MediaRel != "images/01.png" {
		t.Fatalf("quote-article saved article = %+v", item3.Article)
	}
}
