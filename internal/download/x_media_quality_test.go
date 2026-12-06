package download

import (
	"bytes"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestXArticleVideoBeforeImagesUpgradeAndRecachePreservesExactImageIdentity(t *testing.T) {
	t.Parallel()
	mp4Bytes := buildSynthProgressiveMP4Bytes(t)
	coverBytes := buildSynthPNG(t, 120, 68)
	img1Bytes := buildSynthPNG(t, 40, 30)
	img2Bytes := buildSynthPNG(t, 64, 48)
	img3Bytes := buildSynthPNG(t, 96, 72)

	if bytes.Equal(img1Bytes, img2Bytes) || bytes.Equal(img2Bytes, img3Bytes) || bytes.Equal(img1Bytes, img3Bytes) {
		t.Fatal("synthetic test images must have distinct byte payloads")
	}

	var img1Hits, img2Hits, img3Hits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "SynthArtVid"):
			serveRangeBytes(w, r, mp4Bytes, "video/mp4", 0, nil)
		case strings.Contains(r.URL.Path, "SynthArtCov"):
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(coverBytes)))
			_, _ = w.Write(coverBytes)
		case strings.Contains(r.URL.Path, "SynthArtImg1"):
			img1Hits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(img1Bytes)))
			_, _ = w.Write(img1Bytes)
		case strings.Contains(r.URL.Path, "SynthArtImg2"):
			img2Hits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(img2Bytes)))
			_, _ = w.Write(img2Bytes)
		case strings.Contains(r.URL.Path, "SynthArtImg3"):
			img3Hits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(img3Bytes)))
			_, _ = w.Write(img3Bytes)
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

	readSaved := func(itemDir, rel string) []byte {
		t.Helper()
		full, err := library.ResolveItemPath(itemDir, rel)
		if err != nil {
			t.Fatalf("ResolveItemPath(%q): %v", rel, err)
		}
		data, err := os.ReadFile(full)
		if err != nil {
			t.Fatalf("ReadFile(%q): %v", rel, err)
		}
		return data
	}

	seedV3ArticleTwoImages := func(postID string) {
		t.Helper()
		dir := filepath.Join(libStore.CacheDir(), "x", "900010", "posts", postID)
		if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cover.png"), coverBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "images", "01.png"), img1Bytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "images", "02.png"), img2Bytes, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := libStore.SaveItem(dir, library.ItemMetadata{
			Version: 1, ID: "dynamic:" + postID, Site: "x", Kind: "dynamic", Status: "complete",
			Title: "Video Before Images Essay", Desc: "Essay body.", Text: "Essay body.",
			DynamicType: "article", TypeLabel: "文章",
			URL: "https://x.com/synth_u/status/" + postID, PubTs: 1763800400,
			CacheStandardVersion: 3,
			Author:               library.ItemAuthor{Site: "x", UID: "900010", UniqueID: "synth_u", Name: "Synth"},
			Media: []library.MediaFile{
				{Role: "cover", Path: "cover.png", Width: 120, Height: 68},
				{Role: "image", Path: "images/01.png", Width: 40, Height: 30},
				{Role: "image", Path: "images/02.png", Width: 64, Height: 48},
			},
			Article: &library.ItemArticle{
				Title: "Video Before Images Essay", CoverRel: "cover.png", PlainText: "Essay body.",
				Blocks: []library.ItemArticleBlock{
					{Type: "atomic", MediaRel: "images/01.png"},
					{Type: "atomic", MediaRel: "images/02.png"},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
	}

	// Case A: v3 -> v4 upgrade & v4 -> v4 re-cache when Video1 (no caption, no poster) precedes [Img1, Img2].
	// buildXPlannedArticle omits the pure video-only block, so plan.Article.Blocks has [Img1, Img2].
	const idNoCaption = "1791257321273791031"
	seedV3ArticleTwoImages(idNoCaption)
	planner.setWorkPlan(idNoCaption, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idNoCaption, TargetID: idNoCaption, Kind: "dynamic",
			CanonicalURL: "https://x.com/synth_u/status/" + idNoCaption,
			AuthorUID:    "900010", AuthorName: "Synth",
			Title: "Video Before Images Essay", Desc: "Essay body.", PubTs: 1763800400,
			Pages: []PlannedNotePage{{
				Index: 1, Kind: "video", MediaID: "7_art_vid_nocap",
				VideoURLs: []string{"https://video.twimg.com/ext_tw_video/31/pu/vid/avc1/1280x720/SynthArtVid.mp4"},
				Codec:     "avc", Width: 1280, Height: 720, Bitrate: 2176000, DurationSec: 1,
			}},
			Article: &PlannedArticle{
				Title: "Video Before Images Essay", PlainText: "Essay body.",
				CoverURLs: []string{"https://pbs.twimg.com/media/SynthArtCov?format=png&name=orig"},
				Blocks: []PlannedArticleBlock{
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthArtImg1?format=png&name=orig"}, MediaID: "img1", Width: 40, Height: 30},
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthArtImg2?format=png&name=orig"}, MediaID: "img2", Width: 64, Height: 48},
				},
			},
			Transport: site.XMediaTransport("", false),
		}, nil
	})

	img1Hits.Store(0)
	img2Hits.Store(0)
	tkA1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idNoCaption, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tkA1.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("case A v3->v4 status=%q err=%q", got.Status, got.ErrorMessage)
	}
	itemA, ok, _ := libStore.GetItem("x:dynamic:" + idNoCaption)
	if !ok || itemA.CacheStandardVersion != library.XCacheStandardVersion || len(itemA.NotePages) != 1 || itemA.NotePages[0].Video != "images/01.mp4" {
		t.Fatalf("case A upgraded item = %+v", itemA)
	}
	if itemA.Article == nil || len(itemA.Article.Blocks) != 2 || itemA.Article.Blocks[0].MediaRel != "images/02.png" || itemA.Article.Blocks[1].MediaRel != "images/03.png" {
		t.Fatalf("case A article blocks = %+v", itemA.Article)
	}
	if !bytes.Equal(readSaved(itemA.ItemDir, "images/02.png"), img1Bytes) {
		t.Fatal("case A v3->v4: images/02.png must match Img1 bytes (no shift/swap)")
	}
	if !bytes.Equal(readSaved(itemA.ItemDir, "images/03.png"), img2Bytes) {
		t.Fatal("case A v3->v4: images/03.png must match Img2 bytes (no shift/swap)")
	}
	if img1Hits.Load() != 0 || img2Hits.Load() != 0 {
		t.Fatalf("case A v3->v4 must reuse local Img1/Img2 without re-downloading, hits=(%d,%d)", img1Hits.Load(), img2Hits.Load())
	}
	for _, mf := range itemA.Media {
		if mf.Path == "images/01.png" {
			t.Fatalf("case A left stale relocated images/01.png in manifest: %+v", itemA.Media)
		}
	}

	// Re-cache Case A at v4: must remain idempotent and keep exact Img1/Img2 bytes with 0 image CDN hits.
	tkA2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idNoCaption, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tkA2.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("case A v4->v4 recache status=%q err=%q", got.Status, got.ErrorMessage)
	}
	itemA2, ok, _ := libStore.GetItem("x:dynamic:" + idNoCaption)
	if !ok || itemA2.Article == nil || len(itemA2.Article.Blocks) != 2 || itemA2.Article.Blocks[0].MediaRel != "images/02.png" || itemA2.Article.Blocks[1].MediaRel != "images/03.png" {
		t.Fatalf("case A v4->v4 blocks = %+v", itemA2.Article)
	}
	if !bytes.Equal(readSaved(itemA2.ItemDir, "images/02.png"), img1Bytes) || !bytes.Equal(readSaved(itemA2.ItemDir, "images/03.png"), img2Bytes) {
		t.Fatal("case A v4->v4 recache corrupted Img1/Img2 bytes")
	}
	if img1Hits.Load() != 0 || img2Hits.Load() != 0 {
		t.Fatalf("case A v4->v4 recache unexpectedly fetched images, hits=(%d,%d)", img1Hits.Load(), img2Hits.Load())
	}

	// Case B: v3 -> v4 upgrade & v4 -> v4 re-cache when Video1 WITH caption precedes [Img1, Img2].
	// Notice v3 had 2 blocks [Img1, Img2] while v4 has 3 blocks [VideoCaption, Img1, Img2] —
	// raw block index matching would have overwritten Img1 with Img2!
	const idWithCaption = "1791257321273791032"
	seedV3ArticleTwoImages(idWithCaption)
	planner.setWorkPlan(idWithCaption, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idWithCaption, TargetID: idWithCaption, Kind: "dynamic",
			CanonicalURL: "https://x.com/synth_u/status/" + idWithCaption,
			AuthorUID:    "900010", AuthorName: "Synth",
			Title: "Video Before Images Essay", Desc: "Essay body.", PubTs: 1763800400,
			Pages: []PlannedNotePage{{
				Index: 1, Kind: "video", MediaID: "7_art_vid_cap",
				VideoURLs: []string{"https://video.twimg.com/ext_tw_video/32/pu/vid/avc1/1280x720/SynthArtVid.mp4"},
				Codec:     "avc", Width: 1280, Height: 720, Bitrate: 2176000, DurationSec: 1,
			}},
			Article: &PlannedArticle{
				Title: "Video Before Images Essay", PlainText: "Essay body.",
				CoverURLs: []string{"https://pbs.twimg.com/media/SynthArtCov?format=png&name=orig"},
				Blocks: []PlannedArticleBlock{
					{Type: "atomic", Text: "Embedded clip caption"},
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthArtImg1?format=png&name=orig"}, MediaID: "img1", Width: 40, Height: 30},
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthArtImg2?format=png&name=orig"}, MediaID: "img2", Width: 64, Height: 48},
				},
			},
			Transport: site.XMediaTransport("", false),
		}, nil
	})

	img1Hits.Store(0)
	img2Hits.Store(0)
	tkB1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idWithCaption, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tkB1.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("case B v3->v4 status=%q err=%q", got.Status, got.ErrorMessage)
	}
	itemB, ok, _ := libStore.GetItem("x:dynamic:" + idWithCaption)
	if !ok || itemB.Article == nil || len(itemB.Article.Blocks) != 3 {
		t.Fatalf("case B upgraded article = %+v", itemB.Article)
	}
	if itemB.Article.Blocks[0].Text != "Embedded clip caption" || itemB.Article.Blocks[0].MediaRel != "" ||
		itemB.Article.Blocks[1].MediaRel != "images/02.png" || itemB.Article.Blocks[2].MediaRel != "images/03.png" {
		t.Fatalf("case B upgraded blocks = %+v", itemB.Article.Blocks)
	}
	if !bytes.Equal(readSaved(itemB.ItemDir, "images/02.png"), img1Bytes) {
		t.Fatal("case B v3->v4: images/02.png was shifted/overwritten — must match Img1 bytes")
	}
	if !bytes.Equal(readSaved(itemB.ItemDir, "images/03.png"), img2Bytes) {
		t.Fatal("case B v3->v4: images/03.png must match Img2 bytes")
	}
	if img1Hits.Load() != 0 || img2Hits.Load() != 0 {
		t.Fatalf("case B v3->v4 must reuse local Img1/Img2, hits=(%d,%d)", img1Hits.Load(), img2Hits.Load())
	}

	// Re-cache Case B at v4.
	tkB2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idWithCaption, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tkB2.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("case B v4->v4 recache status=%q err=%q", got.Status, got.ErrorMessage)
	}
	itemB2, ok, _ := libStore.GetItem("x:dynamic:" + idWithCaption)
	if !ok || itemB2.Article == nil || len(itemB2.Article.Blocks) != 3 ||
		itemB2.Article.Blocks[1].MediaRel != "images/02.png" || itemB2.Article.Blocks[2].MediaRel != "images/03.png" {
		t.Fatalf("case B v4->v4 blocks = %+v", itemB2.Article)
	}
	if !bytes.Equal(readSaved(itemB2.ItemDir, "images/02.png"), img1Bytes) || !bytes.Equal(readSaved(itemB2.ItemDir, "images/03.png"), img2Bytes) {
		t.Fatal("case B v4->v4 recache corrupted Img1/Img2 bytes")
	}

	// Case C: Partial v4 cache where middle inline image (images/03.png) was missing while
	// images/02.png (Img1) and images/04.png (Img3) succeeded — retry must NOT copy Img3 into Img2!
	const idPartialGap = "1791257321273791033"
	gapDir := filepath.Join(libStore.CacheDir(), "x", "900010", "posts", idPartialGap)
	if err := os.MkdirAll(filepath.Join(gapDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(gapDir, "cover.png"), coverBytes, 0o600)
	_ = os.WriteFile(filepath.Join(gapDir, "images", "01.mp4"), mp4Bytes, 0o600)
	_ = os.WriteFile(filepath.Join(gapDir, "images", "02.png"), img1Bytes, 0o600)
	_ = os.WriteFile(filepath.Join(gapDir, "images", "04.png"), img3Bytes, 0o600)
	_, err = libStore.SaveItem(gapDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + idPartialGap, Site: "x", Kind: "dynamic", Status: "partial",
		Title: "Partial Gap Essay", Desc: "Gap body.", Text: "Gap body.",
		DynamicType: "article", TypeLabel: "文章",
		URL: "https://x.com/synth_u/status/" + idPartialGap, PubTs: 1763800401,
		CacheStandardVersion: library.XCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "x", UID: "900010", UniqueID: "synth_u", Name: "Synth"},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", MediaID: "7_art_vid_gap", Video: "images/01.mp4",
			Width: 1280, Height: 720, Duration: 1,
			VideoInfo: &library.DouyinVideoInfo{MediaID: "7_art_vid_gap", File: "images/01.mp4", Codec: "avc", Width: 1280, Height: 720, Bitrate: 2176000},
		}},
		Media: []library.MediaFile{
			{Role: "video", Path: "images/01.mp4", Width: 1280, Height: 720, Duration: 1},
			{Role: "cover", Path: "cover.png", Width: 120, Height: 68},
			{Role: "image", Path: "images/02.png", Width: 40, Height: 30},
			{Role: "image", Path: "images/04.png", Width: 96, Height: 72},
		},
		Article: &library.ItemArticle{
			Title: "Partial Gap Essay", CoverRel: "cover.png", PlainText: "Gap body.",
			Blocks: []library.ItemArticleBlock{
				{Type: "atomic", MediaRel: "images/02.png"},
				{Type: "atomic", MediaRel: "images/04.png"},
			},
		},
		Missing: []library.MissingRecord{{Item: "article_image_03", Reason: "timeout"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	planner.setWorkPlan(idPartialGap, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idPartialGap, TargetID: idPartialGap, Kind: "dynamic",
			CanonicalURL: "https://x.com/synth_u/status/" + idPartialGap,
			AuthorUID:    "900010", AuthorName: "Synth",
			Title: "Partial Gap Essay", Desc: "Gap body.", PubTs: 1763800401,
			Pages: []PlannedNotePage{{
				Index: 1, Kind: "video", MediaID: "7_art_vid_gap",
				VideoURLs: []string{"https://video.twimg.com/ext_tw_video/33/pu/vid/avc1/1280x720/SynthArtVid.mp4"},
				Codec:     "avc", Width: 1280, Height: 720, Bitrate: 2176000, DurationSec: 1,
			}},
			Article: &PlannedArticle{
				Title: "Partial Gap Essay", PlainText: "Gap body.",
				CoverURLs: []string{"https://pbs.twimg.com/media/SynthArtCov?format=png&name=orig"},
				Blocks: []PlannedArticleBlock{
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthArtImg1?format=png&name=orig"}, MediaID: "img1", Width: 40, Height: 30},
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthArtImg2?format=png&name=orig"}, MediaID: "img2", Width: 64, Height: 48},
					{Type: "atomic", ImageURLs: []string{"https://pbs.twimg.com/media/SynthArtImg3?format=png&name=orig"}, MediaID: "img3", Width: 96, Height: 72},
				},
			},
			Transport: site.XMediaTransport("", false),
		}, nil
	})
	img1Hits.Store(0)
	img2Hits.Store(0)
	img3Hits.Store(0)
	tkC, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idPartialGap, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tkC.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("case C partial gap retry status=%q err=%q", got.Status, got.ErrorMessage)
	}
	itemC, ok, _ := libStore.GetItem("x:dynamic:" + idPartialGap)
	if !ok || itemC.Article == nil || len(itemC.Article.Blocks) != 3 ||
		itemC.Article.Blocks[0].MediaRel != "images/02.png" ||
		itemC.Article.Blocks[1].MediaRel != "images/03.png" ||
		itemC.Article.Blocks[2].MediaRel != "images/04.png" {
		t.Fatalf("case C retried blocks = %+v", itemC.Article)
	}
	if !bytes.Equal(readSaved(itemC.ItemDir, "images/02.png"), img1Bytes) {
		t.Fatal("case C: images/02.png must match Img1 bytes")
	}
	if !bytes.Equal(readSaved(itemC.ItemDir, "images/03.png"), img2Bytes) {
		t.Fatal("case C: images/03.png must match freshly downloaded Img2 bytes (not shifted Img3)")
	}
	if !bytes.Equal(readSaved(itemC.ItemDir, "images/04.png"), img3Bytes) {
		t.Fatal("case C: images/04.png must match Img3 bytes")
	}
	if img1Hits.Load() != 0 || img2Hits.Load() != 1 || img3Hits.Load() != 0 {
		t.Fatalf("case C expected hits=(0,1,0) [reuse Img1+Img3, fetch missing Img2], got (%d,%d,%d)", img1Hits.Load(), img2Hits.Load(), img3Hits.Load())
	}
}

func TestXImageCoverArticleDiskDimUpgradeAndDecodedDimensions(t *testing.T) {
	t.Parallel()
	smallJPG := buildSynthJPEG(t, 320, 180)
	tinyPNG := buildSynthPNG(t, 160, 90)
	hdCoverPNG := buildSynthPNG(t, 1080, 1440)
	hdPhotoPNG := buildSynthPNG(t, 1280, 960)
	artCoverPNG := buildSynthPNG(t, 1200, 675)
	artImgPNG := buildSynthPNG(t, 1200, 800)
	mp4_720 := buildProgressiveMP4WithDims(t, 720, 960)

	var (
		singleCovHits atomic.Int32
		photoHits     atomic.Int32
		gifCovHits    atomic.Int32
		vidCovHits    atomic.Int32
		artCovHits    atomic.Int32
		artImgHits    atomic.Int32
		downgradeMode atomic.Bool
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveImg := func(b []byte, ct string) {
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Content-Length", strconv.Itoa(len(b)))
			_, _ = w.Write(b)
		}
		switch {
		case strings.Contains(r.URL.Path, "SingleCov5001"):
			singleCovHits.Add(1)
			if downgradeMode.Load() {
				serveImg(tinyPNG, "image/png")
			} else {
				serveImg(hdCoverPNG, "image/png")
			}
		case strings.Contains(r.URL.Path, "Photo5002"):
			photoHits.Add(1)
			if downgradeMode.Load() {
				serveImg(tinyPNG, "image/png")
			} else {
				serveImg(hdPhotoPNG, "image/png")
			}
		case strings.Contains(r.URL.Path, "GifCov5002"):
			gifCovHits.Add(1)
			if downgradeMode.Load() {
				serveImg(tinyPNG, "image/png")
			} else {
				serveImg(hdCoverPNG, "image/png")
			}
		case strings.Contains(r.URL.Path, "VidCov5002"):
			vidCovHits.Add(1)
			if downgradeMode.Load() {
				serveImg(tinyPNG, "image/png")
			} else {
				serveImg(hdCoverPNG, "image/png")
			}
		case strings.Contains(r.URL.Path, "ArtCov5003"):
			artCovHits.Add(1)
			if downgradeMode.Load() {
				serveImg(tinyPNG, "image/png")
			} else {
				serveImg(artCoverPNG, "image/png")
			}
		case strings.Contains(r.URL.Path, "ArtImg5003"):
			artImgHits.Add(1)
			if downgradeMode.Load() {
				serveImg(tinyPNG, "image/png")
			} else {
				serveImg(artImgPNG, "image/png")
			}
		case strings.HasSuffix(r.URL.Path, ".mp4"):
			serveRangeBytes(w, r, mp4_720, "video/mp4", 0, nil)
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

	// 1. Single-video cover: v4 320x180 cover.jpg upgrades to 1080x1440 cover.png (0 video redownloads),
	//    and re-run at v5 makes 0 cover hits.
	const idSingle = "1791257321273795001"
	dirSingle := filepath.Join(libStore.CacheDir(), "x", "900051", "posts", idSingle)
	if err := os.MkdirAll(dirSingle, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dirSingle, "cover.jpg"), smallJPG, 0o600)
	_ = os.WriteFile(filepath.Join(dirSingle, "video.mp4"), mp4_720, 0o600)
	if _, err := libStore.SaveItem(dirSingle, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + idSingle, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Single video cover upgrade", Desc: "Single video cover upgrade", Text: "Single video cover upgrade",
		DynamicType: "video", TypeLabel: "视频", URL: "https://x.com/synth_u/status/" + idSingle,
		PubTs: 1763805001, Duration: 2, CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "x", UID: "900051", UniqueID: "synth_u", Name: "Synth"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg", Width: 720, Height: 960}, // mislabeled manifest dims!
			{Role: "video", Path: "video.mp4", Width: 720, Height: 960, Duration: 2},
		},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "7_sv5001", File: "video.mp4", Gear: "720P", QualityName: "720P",
			Codec: "avc", Width: 720, Height: 960, Bitrate: 2176000,
		},
	}); err != nil {
		t.Fatal(err)
	}
	planner.setWorkPlan(idSingle, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idSingle, TargetID: idSingle, Kind: "single_mp4",
			CanonicalURL: "https://x.com/synth_u/status/" + idSingle,
			AuthorUID:    "900051", AuthorName: "Synth", Title: "Single video cover upgrade", Desc: "Single video cover upgrade",
			PubTs: 1763805001, DurationSec: 2, Codec: "avc", QualityName: "720P", VideoGear: "720P",
			Width: 720, Height: 960, Bitrate: 2176000, MediaID: "7_sv5001",
			CoverURLs: []string{"https://pbs.twimg.com/ext_tw_video_thumb/5001/pu/img/SingleCov5001.png"},
			VideoURLs: []string{"https://video.twimg.com/ext_tw_video/5001/pu/vid/avc1/720x960/v.mp4"},
			Transport: site.XMediaTransport("", false),
		}, nil
	})

	tk1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idSingle, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tk1.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("single-video cover upgrade failed: %q %q", got.Status, got.ErrorMessage)
	}
	itemSingle, ok, _ := libStore.GetItem("x:dynamic:" + idSingle)
	if !ok || itemSingle.CacheStandardVersion != library.XCacheStandardVersion {
		t.Fatalf("single-video item std=%d, want %d", itemSingle.CacheStandardVersion, library.XCacheStandardVersion)
	}
	var gotCover *library.MediaFile
	for i := range itemSingle.Media {
		if itemSingle.Media[i].Role == "cover" {
			gotCover = &itemSingle.Media[i]
		}
	}
	if gotCover == nil || gotCover.Path != "cover.png" || gotCover.Width != 1080 || gotCover.Height != 1440 {
		t.Fatalf("single-video cover not upgraded to 1080x1440 cover.png: %+v", gotCover)
	}
	// Re-run at v5: 0 cover hits!
	singleCovHits.Store(0)
	tk1b, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idSingle, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tk1b.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("single-video v5 re-run failed: %q %q", got.Status, got.ErrorMessage)
	}
	if singleCovHits.Load() != 0 {
		t.Fatalf("v5 single-video cover must reuse local file with 0 CDN hits, got %d", singleCovHits.Load())
	}

	// 2. Mixed post (photo with lied manifest dims + GIF cover + video cover):
	//    - Photo page has disk 320x180 with lied manifest 1280x960 -> upgrades to real 1280x960 and writes decoded dims to NotePageRecord!
	//    - GIF cover & video cover have 320x180 on disk (mislabeled as 720x960 video dims) -> upgrade to 1080x1440 and record REAL cover dims (1080x1440, NOT 720x960)!
	//    - Video page retains 720x960 video dims on NotePageRecord!
	const idMixed = "1791257321273795002"
	dirMixed := filepath.Join(libStore.CacheDir(), "x", "900051", "posts", idMixed)
	if err := os.MkdirAll(filepath.Join(dirMixed, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dirMixed, "images", "01.jpg"), smallJPG, 0o600)
	_ = os.WriteFile(filepath.Join(dirMixed, "images", "02.jpg"), smallJPG, 0o600)
	_ = os.WriteFile(filepath.Join(dirMixed, "images", "02.mp4"), mp4_720, 0o600)
	_ = os.WriteFile(filepath.Join(dirMixed, "images", "03.jpg"), smallJPG, 0o600)
	_ = os.WriteFile(filepath.Join(dirMixed, "images", "03.mp4"), mp4_720, 0o600)
	if _, err := libStore.SaveItem(dirMixed, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + idMixed, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Mixed X upgrade", Desc: "Mixed X upgrade", Text: "Mixed X upgrade",
		DynamicType: "draw", TypeLabel: "图文", URL: "https://x.com/synth_u/status/" + idMixed,
		PubTs: 1763805002, CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "x", UID: "900051", UniqueID: "synth_u", Name: "Synth"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Width: 1280, Height: 960}, // lied manifest dims vs 320x180 disk!
			{Role: "cover", Path: "images/02.jpg", Width: 720, Height: 960},  // video dims polluted GIF cover!
			{Role: "video", Path: "images/02.mp4", GIF: true, Width: 720, Height: 960, Duration: 2},
			{Role: "cover", Path: "images/03.jpg", Width: 720, Height: 960}, // video dims polluted video cover!
			{Role: "video", Path: "images/03.mp4", Width: 720, Height: 960, Duration: 2},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "3_p1", Image: "images/01.jpg", Width: 1280, Height: 960},
			{Index: 2, Kind: "video", GIF: true, MediaID: "16_g2", Cover: "images/02.jpg", Video: "images/02.mp4", Width: 720, Height: 960, Duration: 2},
			{Index: 3, Kind: "video", MediaID: "7_v3", Cover: "images/03.jpg", Video: "images/03.mp4", Width: 720, Height: 960, Duration: 2,
				VideoInfo: &library.DouyinVideoInfo{MediaID: "7_v3", File: "images/03.mp4", Gear: "720P", QualityName: "720P", Codec: "avc", Width: 720, Height: 960, Bitrate: 2176000}},
		},
	}); err != nil {
		t.Fatal(err)
	}
	planner.setWorkPlan(idMixed, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idMixed, TargetID: idMixed, Kind: "image_note",
			CanonicalURL: "https://x.com/synth_u/status/" + idMixed,
			AuthorUID:    "900051", AuthorName: "Synth", Title: "Mixed X upgrade", Desc: "Mixed X upgrade", PubTs: 1763805002,
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "3_p1", Width: 1280, Height: 960, ImageURLs: []string{"https://pbs.twimg.com/media/Photo5002?format=png&name=orig"}},
				{Index: 2, Kind: "gif", MediaID: "16_g2", Width: 720, Height: 960, DurationSec: 2, ImageURLs: []string{"https://pbs.twimg.com/tweet_video_thumb/GifCov5002.png"}, VideoURLs: []string{"https://video.twimg.com/tweet_video/g2.mp4"}},
				{Index: 3, Kind: "video", MediaID: "7_v3", Width: 720, Height: 960, DurationSec: 2, Bitrate: 2176000, Codec: "avc", QualityName: "720P", ImageURLs: []string{"https://pbs.twimg.com/ext_tw_video_thumb/3/pu/img/VidCov5002.png"}, VideoURLs: []string{"https://video.twimg.com/ext_tw_video/3/pu/vid/avc1/720x960/v3.mp4"}},
			},
			Transport: site.XMediaTransport("", false),
		}, nil
	})

	tk2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idMixed, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tk2.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("mixed post upgrade failed: %q %q", got.Status, got.ErrorMessage)
	}
	itemMixed, ok, _ := libStore.GetItem("x:dynamic:" + idMixed)
	if !ok || itemMixed.CacheStandardVersion != library.XCacheStandardVersion || len(itemMixed.NotePages) != 3 {
		t.Fatalf("mixed item = %+v", itemMixed)
	}
	if itemMixed.NotePages[0].Image != "images/01.png" || itemMixed.NotePages[0].Width != 1280 || itemMixed.NotePages[0].Height != 960 {
		t.Fatalf("photo page not upgraded with decoded dims: %+v", itemMixed.NotePages[0])
	}
	if itemMixed.NotePages[1].Cover != "images/02.png" || itemMixed.NotePages[2].Cover != "images/03.png" {
		t.Fatalf("GIF/video covers not upgraded: gif=%q vid=%q", itemMixed.NotePages[1].Cover, itemMixed.NotePages[2].Cover)
	}
	byPath := make(map[string]library.MediaFile, len(itemMixed.Media))
	for _, mf := range itemMixed.Media {
		byPath[mf.Path] = mf
	}
	if mf := byPath["images/02.png"]; mf.Width != 1080 || mf.Height != 1440 {
		t.Fatalf("GIF cover dims polluted (want decoded 1080x1440, not video 720x960): %+v", mf)
	}
	if mf := byPath["images/03.png"]; mf.Width != 1080 || mf.Height != 1440 {
		t.Fatalf("video cover dims polluted (want decoded 1080x1440, not video 720x960): %+v", mf)
	}

	// Verify downgrade guard on GIF/video cover + photo: when remote serves 160x90, local 1080x1440/1280x960 is kept!
	downgradeMode.Store(true)
	// Seed a fresh v4 item with high-res cover (1080x1440) erroneously stamped with video's 720x960!
	const idMixedGuard = "1791257321273795004"
	dirGuard := filepath.Join(libStore.CacheDir(), "x", "900051", "posts", idMixedGuard)
	if err := os.MkdirAll(filepath.Join(dirGuard, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dirGuard, "images", "01.png"), hdCoverPNG, 0o600)
	_ = os.WriteFile(filepath.Join(dirGuard, "images", "01.mp4"), mp4_720, 0o600)
	if _, err := libStore.SaveItem(dirGuard, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + idMixedGuard, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Cover dim repair & downgrade guard", Desc: "Cover dim repair & downgrade guard", Text: "Cover dim repair & downgrade guard",
		DynamicType: "draw", TypeLabel: "图文", URL: "https://x.com/synth_u/status/" + idMixedGuard,
		PubTs: 1763805004, CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "x", UID: "900051", UniqueID: "synth_u", Name: "Synth"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "images/01.png", Width: 720, Height: 960}, // stale video dims on 1080x1440 cover!
			{Role: "video", Path: "images/01.mp4", Width: 720, Height: 960, Duration: 2},
		},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", MediaID: "7_vg1", Cover: "images/01.png", Video: "images/01.mp4", Width: 720, Height: 960, Duration: 2,
			VideoInfo: &library.DouyinVideoInfo{MediaID: "7_vg1", File: "images/01.mp4", Gear: "720P", QualityName: "720P", Codec: "avc", Width: 720, Height: 960, Bitrate: 2176000},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	planner.setWorkPlan(idMixedGuard, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idMixedGuard, TargetID: idMixedGuard, Kind: "image_note",
			CanonicalURL: "https://x.com/synth_u/status/" + idMixedGuard,
			AuthorUID:    "900051", AuthorName: "Synth", Title: "Cover dim repair & downgrade guard", Desc: "Cover dim repair & downgrade guard", PubTs: 1763805004,
			Pages: []PlannedNotePage{{
				Index: 1, Kind: "video", MediaID: "7_vg1", Width: 720, Height: 960, DurationSec: 2, Bitrate: 2176000, Codec: "avc", QualityName: "720P",
				ImageURLs: []string{"https://pbs.twimg.com/ext_tw_video_thumb/4/pu/img/VidCov5002.png"},
				VideoURLs: []string{"https://video.twimg.com/ext_tw_video/4/pu/vid/avc1/720x960/vg1.mp4"},
			}},
			Transport: site.XMediaTransport("", false),
		}, nil
	})
	tkGuard, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idMixedGuard, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tkGuard.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("mixed cover downgrade-guard task failed: %q %q", got.Status, got.ErrorMessage)
	}
	itemGuard, ok, _ := libStore.GetItem("x:dynamic:" + idMixedGuard)
	if !ok || itemGuard.CacheStandardVersion != library.XCacheStandardVersion {
		t.Fatalf("guard item std=%d", itemGuard.CacheStandardVersion)
	}
	var guardCov *library.MediaFile
	for i := range itemGuard.Media {
		if itemGuard.Media[i].Role == "cover" {
			guardCov = &itemGuard.Media[i]
		}
	}
	if guardCov == nil || guardCov.Width != 1080 || guardCov.Height != 1440 {
		t.Fatalf("downgrade guard must preserve 1080x1440 cover and repair stale 720x960 dims, got %+v", guardCov)
	}
	downgradeMode.Store(false)

	// 3. Article cover & article block image with lied manifest dims upgrade cleanly and converge at v5.
	const idArt = "1791257321273795003"
	dirArt := filepath.Join(libStore.CacheDir(), "x", "900051", "posts", idArt)
	if err := os.MkdirAll(filepath.Join(dirArt, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dirArt, "cover.jpg"), smallJPG, 0o600)
	_ = os.WriteFile(filepath.Join(dirArt, "images", "01.jpg"), smallJPG, 0o600)
	if _, err := libStore.SaveItem(dirArt, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + idArt, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Article Upgrade", Desc: "Essay text", Text: "Essay text",
		DynamicType: "article", TypeLabel: "文章", URL: "https://x.com/synth_u/status/" + idArt,
		PubTs: 1763805003, CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "x", UID: "900051", UniqueID: "synth_u", Name: "Synth"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.jpg", Width: 1200, Height: 675},     // lied manifest vs 320x180 disk!
			{Role: "image", Path: "images/01.jpg", Width: 1200, Height: 800}, // lied manifest vs 320x180 disk!
		},
		Article: &library.ItemArticle{
			Title: "Article Upgrade", CoverRel: "cover.jpg", PlainText: "Essay text",
			Blocks: []library.ItemArticleBlock{
				{Type: "unstyled", Text: "Essay text"},
				{Type: "atomic", MediaRel: "images/01.jpg"},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	planner.setWorkPlan(idArt, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idArt, TargetID: idArt, Kind: "dynamic",
			CanonicalURL: "https://x.com/synth_u/status/" + idArt,
			AuthorUID:    "900051", AuthorName: "Synth", Title: "Article Upgrade", Desc: "Essay text", PubTs: 1763805003,
			Article: &PlannedArticle{
				Title: "Article Upgrade", PlainText: "Essay text",
				CoverURLs:   []string{"https://pbs.twimg.com/media/ArtCov5003?format=png&name=orig"},
				CoverWidth:  1200,
				CoverHeight: 675,
				Blocks: []PlannedArticleBlock{
					{Type: "unstyled", Text: "Essay text"},
					{Type: "atomic", MediaID: "art_i1", Width: 1200, Height: 800, ImageURLs: []string{"https://pbs.twimg.com/media/ArtImg5003?format=png&name=orig"}},
				},
			},
			Transport: site.XMediaTransport("", false),
		}, nil
	})
	artCovHits.Store(0)
	artImgHits.Store(0)
	tkArt, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idArt, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tkArt.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("article image upgrade failed: %q %q", got.Status, got.ErrorMessage)
	}
	itemArt, ok, _ := libStore.GetItem("x:dynamic:" + idArt)
	if !ok || itemArt.Article == nil || itemArt.Article.CoverRel != "cover.png" || itemArt.Article.Blocks[1].MediaRel != "images/01.png" {
		t.Fatalf("article assets not upgraded: %+v", itemArt.Article)
	}
	if artCovHits.Load() != 1 || artImgHits.Load() != 1 {
		t.Fatalf("expected 1 hit each for upgraded article cover+image, got (%d,%d)", artCovHits.Load(), artImgHits.Load())
	}
	// Re-run at v5: 0 hits!
	artCovHits.Store(0)
	artImgHits.Store(0)
	tkArt2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idArt, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tkArt2.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("article v5 re-run failed: %q %q", got.Status, got.ErrorMessage)
	}
	if artCovHits.Load() != 0 || artImgHits.Load() != 0 {
		t.Fatalf("v5 article must reuse local cover+image with 0 hits, got (%d,%d)", artCovHits.Load(), artImgHits.Load())
	}
}

func TestXSniffedImageUpgradeOptionsIsolatedFromDouyin(t *testing.T) {
	t.Parallel()
	// X-2: Verify Douyin callers keep Douyin's exact upgrade options while X callers
	// use XImageSlotUpgradeOptions and do NOT invoke site.DouyinImageSlotHasUpgrade.
	webpBytes := buildSynthVP8LWebP(64, 64)
	jpgBytes := buildSynthJPEG(t, 64, 64)

	var dyHits, xHits atomic.Int32
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "dy_tpl"):
			dyHits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(jpgBytes)))
			_, _ = w.Write(jpgBytes)
		case strings.Contains(r.URL.Path, "x_same_webp"):
			xHits.Add(1)
			w.Header().Set("Content-Type", "image/webp")
			w.Header().Set("Content-Length", strconv.Itoa(len(webpBytes)))
			_, _ = w.Write(webpBytes)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, _, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})

	// 1. Douyin caller: local .webp with Douyin ImageX template .jpeg candidate at std < DouyinCacheStandardVersion MUST upgrade.
	dyDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dyDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dyDir, "images", "01.webp"), webpBytes, 0o600)
	dyPrev := library.ItemMetadata{
		Site:                 "douyin",
		ItemDir:              dyDir,
		CacheStandardVersion: library.DouyinCacheStandardVersion - 1,
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.webp", Width: 64, Height: 64}},
	}
	dyTask := &Task{TaskID: "dy-iso-1", Site: "douyin"}
	dyURLs := []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/dy_tpl~tplv-dy-aweme-images-ds-rs-v1:0:0:q80.jpeg"}
	dyTransport := site.MediaTransportSpec{
		Site:           site.Douyin,
		AllowedDomains: []string{"douyinpic.com"},
	}
	dyOut, err := mgr.cacheDouyinSniffedImage(context.Background(), dyTask, dyDir, dyPrev, true, "image", "images/01", dyURLs, 64, 64, dyTransport, nil)
	if err != nil {
		t.Fatalf("Douyin cacheDouyinSniffedImage failed: %v", err)
	}
	if dyHits.Load() != 1 || dyOut.Path != "images/01.jpg" {
		t.Fatalf("Douyin caller isolation broken: hits=%d out=%+v", dyHits.Load(), dyOut)
	}

	// 2. X caller: local .jpg with a Douyin-style lower-quality :q75 localSource and ~noop candidate
	//    (same format .jpg, same 64x64 pixels, isCover=false) must NOT trigger DouyinImageSlotHasUpgrade
	//    — X uses XImageSlotUpgradeOptions!
	xDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(xDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(xDir, "images", "01.jpg"), jpgBytes, 0o600)
	dyLowerSrc := "https://pbs.twimg.com/media/x_same_webp~tplv-dy:720:720:q75.jpeg?format=jpg&name=orig"
	xPrev := library.ItemMetadata{
		Site:                 "x",
		ItemDir:              xDir,
		CacheStandardVersion: library.XCacheStandardVersion - 1,
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.jpg", Source: dyLowerSrc, Width: 64, Height: 64}},
	}
	xTask := &Task{TaskID: "x-iso-1", Site: "x"}
	xURLs := []string{"https://pbs.twimg.com/media/x_same_webp~noop.jpeg?format=jpg&name=orig"}
	if !site.DouyinImageSlotHasUpgrade("images/01.jpg", dyLowerSrc, xURLs) {
		t.Fatal("sanity check: DouyinImageSlotHasUpgrade should match :q75 -> ~noop template")
	}
	if XImageSlotHasUpgrade("images/01.jpg", dyLowerSrc, xURLs, false) {
		t.Fatal("XImageSlotHasUpgrade must NOT match Douyin :q75 -> ~noop template on same-format orig X photo")
	}
	xTransport := site.XMediaTransport("", false)
	xOut, err := mgr.cacheSniffedImageWithUpgradeOpts(
		context.Background(), xTask, xDir, xPrev, true, "image", "images/01", xURLs, 64, 64, xTransport, nil,
		XImageSlotUpgradeOptions(xPrev.CacheStandardVersion, xURLs, false),
	)
	if err != nil {
		t.Fatalf("X cacheSniffedImageWithUpgradeOpts failed: %v", err)
	}
	if xHits.Load() != 0 || xOut.Path != "images/01.jpg" {
		t.Fatalf("X caller must not invoke Douyin upgrade rules: hits=%d out=%+v", xHits.Load(), xOut)
	}
}

func TestXVideoPostDownloadNonDowngradeGuardAndNominalBitrateAntiLoop(t *testing.T) {
	t.Parallel()
	mp4_720 := buildProgressiveMP4WithDims(t, 1280, 720)
	mp4_360 := buildProgressiveMP4WithDims(t, 640, 360)

	var (
		serveDowngraded atomic.Bool
		singleVidHits   atomic.Int32
		mixedVidHits    atomic.Int32
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "sv_guard.mp4"):
			singleVidHits.Add(1)
			if serveDowngraded.Load() {
				serveRangeBytes(w, r, mp4_360, "video/mp4", 0, nil)
			} else {
				serveRangeBytes(w, r, mp4_720, "video/mp4", 0, nil)
			}
		case strings.Contains(r.URL.Path, "mx_guard.mp4"):
			mixedVidHits.Add(1)
			if serveDowngraded.Load() {
				serveRangeBytes(w, r, mp4_360, "video/mp4", 0, nil)
			} else {
				serveRangeBytes(w, r, mp4_720, "video/mp4", 0, nil)
			}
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

	// 1. Nominal bitrate non-loop: X API declares nominal tier cap 2,176,000 bps while
	//    actual synthetic VBR MP4 is tiny (~5 KB / 2s ≈ 20 Kbps). DouyinVideo.Bitrate
	//    MUST retain nominal 2,176,000 and subsequent runs must make 0 video hits!
	const idNom = "1791257321273795010"
	nomPlan := WorkDownloadPlan{
		Site: site.X, ItemKey: "x:dynamic:" + idNom, TargetID: idNom, Kind: "single_mp4",
		CanonicalURL: "https://x.com/synth_u/status/" + idNom,
		AuthorUID:    "900052", AuthorName: "Synth", Title: "Nominal bitrate test", Desc: "Nominal bitrate test",
		PubTs: 1763805010, DurationSec: 2, Codec: "avc", QualityName: "720P", VideoGear: "720P",
		Width: 1280, Height: 720, Bitrate: 2176000, MediaID: "7_nom1",
		VideoURLs: []string{"https://video.twimg.com/ext_tw_video/5010/pu/vid/avc1/1280x720/sv_guard.mp4"},
		Transport: site.XMediaTransport("", false),
	}
	planner.setWorkPlan(idNom, func(_ int) (WorkDownloadPlan, error) { return nomPlan, nil })
	serveDowngraded.Store(false)
	singleVidHits.Store(0)

	tNom1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idNom, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tNom1.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("nominal video cache failed: %q %q", got.Status, got.ErrorMessage)
	}
	itemNom, ok, _ := libStore.GetItem("x:dynamic:" + idNom)
	if !ok || itemNom.DouyinVideo == nil || itemNom.DouyinVideo.Bitrate != 2176000 {
		t.Fatalf("X nominal Bitrate must be preserved (not overwritten with disk VBR): got %+v", itemNom.DouyinVideo)
	}
	if xSingleVideoNeedsUpgrade(itemNom, nomPlan) {
		t.Fatal("xSingleVideoNeedsUpgrade must be false for identical nominal bitrate (anti-loop)")
	}
	// Re-run: 0 video CDN requests!
	singleVidHits.Store(0)
	tNom2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idNom, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tNom2.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("nominal re-run failed: %q %q", got.Status, got.ErrorMessage)
	}
	if singleVidHits.Load() != 0 {
		t.Fatalf("nominal bitrate re-run must make 0 video CDN hits, got %d", singleVidHits.Load())
	}

	// 2. X-4: Single-video post-download pixel non-downgrade guard!
	//    Remote claims 1920x1080 @ 10,368,000, triggering upgrade, but CDN actually serves 640x360 MP4!
	//    Must discard 640x360 and retain local 1280x720 MP4 + original DouyinVideo metadata!
	serveDowngraded.Store(true)
	singleVidHits.Store(0)
	fake1080Plan := nomPlan
	fake1080Plan.Width = 1920
	fake1080Plan.Height = 1080
	fake1080Plan.Bitrate = 10368000
	fake1080Plan.QualityName = "1080P"
	fake1080Plan.VideoGear = "1080P"
	planner.setWorkPlan(idNom, func(_ int) (WorkDownloadPlan, error) { return fake1080Plan, nil })

	tGuard1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idNom, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tGuard1.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("single-video post-download guard failed: %q %q", got.Status, got.ErrorMessage)
	}
	if singleVidHits.Load() < 1 {
		t.Fatal("expected single-video upgrade attempt to hit CDN before post-download guard rejected 640x360")
	}
	itemAfterGuard, ok, _ := libStore.GetItem("x:dynamic:" + idNom)
	if !ok || itemAfterGuard.DouyinVideo == nil || itemAfterGuard.DouyinVideo.Width != 1280 || itemAfterGuard.DouyinVideo.Height != 720 || itemAfterGuard.DouyinVideo.Bitrate != 2176000 {
		t.Fatalf("single-video post-download guard must preserve 1280x720 @ 2176000, got %+v", itemAfterGuard.DouyinVideo)
	}
	diskSingle, err := os.ReadFile(filepath.Join(itemAfterGuard.ItemDir, "video.mp4"))
	if err != nil || !bytes.Equal(diskSingle, mp4_720) {
		t.Fatalf("single-video on disk was overwritten by downgraded 640x360 MP4 (len=%d, want %d)", len(diskSingle), len(mp4_720))
	}

	// 3. X-4 + zero-bitrate upgrade on mixed-post video page!
	const idMixedVid = "1791257321273795011"
	dirMV := filepath.Join(libStore.CacheDir(), "x", "900052", "posts", idMixedVid)
	if err := os.MkdirAll(filepath.Join(dirMV, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dirMV, "images", "01.mp4"), mp4_720, 0o600)
	if _, err := libStore.SaveItem(dirMV, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + idMixedVid, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "Mixed video guard", Desc: "Mixed video guard", Text: "Mixed video guard",
		DynamicType: "draw", TypeLabel: "图文", URL: "https://x.com/synth_u/status/" + idMixedVid,
		PubTs: 1763805011, CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "x", UID: "900052", UniqueID: "synth_u", Name: "Synth"},
		Media:  []library.MediaFile{{Role: "video", Path: "images/01.mp4", Width: 1280, Height: 720, Duration: 2}},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", MediaID: "7_mv1", Video: "images/01.mp4", Width: 1280, Height: 720, Duration: 2,
			VideoInfo: &library.DouyinVideoInfo{MediaID: "7_mv1", File: "images/01.mp4", Gear: "720P", QualityName: "720P", Codec: "avc", Width: 1280, Height: 720, Bitrate: 0},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	// First: remote claims 1280x720 @ 2,176,000 (upgrading local Bitrate==0), but CDN serves downgraded 640x360!
	mixedPlan := WorkDownloadPlan{
		Site: site.X, ItemKey: "x:dynamic:" + idMixedVid, TargetID: idMixedVid, Kind: "image_note",
		CanonicalURL: "https://x.com/synth_u/status/" + idMixedVid,
		AuthorUID:    "900052", AuthorName: "Synth", Title: "Mixed video guard", Desc: "Mixed video guard", PubTs: 1763805011,
		Pages: []PlannedNotePage{{
			Index: 1, Kind: "video", MediaID: "7_mv1", Width: 1280, Height: 720, DurationSec: 2,
			Codec: "avc", QualityName: "720P", Gear: "720P", Bitrate: 2176000,
			VideoURLs: []string{"https://video.twimg.com/ext_tw_video/5011/pu/vid/avc1/1280x720/mx_guard.mp4"},
		}},
		Transport: site.XMediaTransport("", false),
	}
	planner.setWorkPlan(idMixedVid, func(_ int) (WorkDownloadPlan, error) { return mixedPlan, nil })
	serveDowngraded.Store(true)
	mixedVidHits.Store(0)

	tMVGuard, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idMixedVid, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tMVGuard.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("mixed video post-download guard failed: %q %q", got.Status, got.ErrorMessage)
	}
	if mixedVidHits.Load() < 1 {
		t.Fatal("expected Bitrate==0 mixed video page to attempt upgrade")
	}
	mvAfterGuard, ok, _ := libStore.GetItem("x:dynamic:" + idMixedVid)
	if !ok || len(mvAfterGuard.NotePages) != 1 || mvAfterGuard.NotePages[0].VideoInfo == nil ||
		mvAfterGuard.NotePages[0].VideoInfo.Width != 1280 || mvAfterGuard.NotePages[0].VideoInfo.Height != 720 {
		t.Fatalf("mixed video guard must retain 1280x720, got %+v", mvAfterGuard.NotePages)
	}
	diskMixed, err := os.ReadFile(filepath.Join(mvAfterGuard.ItemDir, "images", "01.mp4"))
	if err != nil || !bytes.Equal(diskMixed, mp4_720) {
		t.Fatalf("mixed video on disk was overwritten by downgraded 640x360 MP4 (len=%d, want %d)", len(diskMixed), len(mp4_720))
	}

	// Now serve real 1280x720 -> Bitrate==0 upgrades to nominal 2,176,000 and converges to 0 hits!
	serveDowngraded.Store(false)
	mixedVidHits.Store(0)
	tMVUp, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idMixedVid, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tMVUp.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("mixed video Bitrate==0 upgrade failed: %q %q", got.Status, got.ErrorMessage)
	}
	mvUp, ok, _ := libStore.GetItem("x:dynamic:" + idMixedVid)
	if !ok || len(mvUp.NotePages) != 1 || mvUp.NotePages[0].VideoInfo == nil || mvUp.NotePages[0].VideoInfo.Bitrate != 2176000 {
		t.Fatalf("expected upgraded nominal Bitrate 2176000 on mixed video page, got %+v", mvUp.NotePages)
	}
	if xNotePageVideoNeedsUpgrade(mvUp.NotePages[0].VideoInfo, mixedPlan.Pages[0]) {
		t.Fatal("xNotePageVideoNeedsUpgrade must converge to false after recording nominal Bitrate 2176000")
	}
	mixedVidHits.Store(0)
	tMVNoop, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idMixedVid, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	if got := waitForTaskTerminal(t, mgr, tMVNoop.TaskID, 10*time.Second); got.Status != "completed" {
		t.Fatalf("mixed video convergence re-run failed: %q %q", got.Status, got.ErrorMessage)
	}
	if mixedVidHits.Load() != 0 {
		t.Fatalf("mixed video nominal-bitrate re-run must make 0 CDN hits, got %d", mixedVidHits.Load())
	}
}
