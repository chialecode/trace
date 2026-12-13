package ui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

func makeNestedTestPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func rectContains(outer, inner ui.Rect) bool {
	return inner.X >= outer.X-1 &&
		inner.Y >= outer.Y-1 &&
		inner.X+inner.W <= outer.X+outer.W+1 &&
		inner.Y+inner.H <= outer.Y+outer.H+1
}

func TestXNestedOriginMediaHomePostCardAndBadge(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	now := time.Now().Unix()
	cacheDir := stub.raw.LibraryStore().CacheDir()
	portraitPNG := makeNestedTestPNG(t, 240, 320, color.RGBA{R: 120, G: 170, B: 230, A: 255})
	widePNG := makeNestedTestPNG(t, 320, 200, color.RGBA{R: 170, G: 210, B: 140, A: 255})

	// 1. Exact Issue #422 scenario: RT -> Quote (text only, no own media) -> Nested Quote (1 portrait image).
	rtNestedDir := filepath.Join(cacheDir, "x", "900050001_rt_user", "forwards", "1900000000000050001")
	if err := os.MkdirAll(filepath.Join(rtNestedDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rtNestedDir, "images", "01.png"), portraitPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	savedRTNested, err := stub.raw.LibraryStore().SaveItem(rtNestedDir, library.ItemMetadata{
		Version:     1,
		ID:          "1900000000000050001",
		RawID:       "1900000000000050001",
		Site:        "x",
		Kind:        "dynamic",
		DynamicType: "forward",
		TypeLabel:   "转发帖子",
		Status:      "complete",
		Title:       "RT @mid_quoter : middle comment only",
		Text:        "RT @mid_quoter : middle comment only",
		URL:         "https://x.com/rt_user/status/1900000000000050001",
		PubTs:       now - 100,
		CachedAt:    time.Now().UTC().Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "x", UID: "900050001", UniqueID: "rt_user", Name: "转推用户"},
		Origin: &library.ItemOrigin{
			Site:         "x",
			ID:           "1900000000000050002",
			CanonicalURL: "https://x.com/mid_quoter/status/1900000000000050002",
			Author:       library.ItemAuthor{Site: "x", UID: "900050002", UniqueID: "mid_quoter", Name: "中层引用者"},
			PubTs:        now - 200,
			Text:         "middle comment only",
			Origin: &library.ItemOrigin{
				Site:         "x",
				ID:           "1900000000000050003",
				CanonicalURL: "https://x.com/inner_artist/status/1900000000000050003",
				Author:       library.ItemAuthor{Site: "x", UID: "900050003", UniqueID: "inner_artist", Name: "原图画师"},
				PubTs:        now - 300,
				Text:         "",
			},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/01.png", Width: 240, Height: 320},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.png", FromOrigin: true, FromNestedOrigin: true, Width: 240, Height: 320},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(rtNested): %v", err)
	}

	rtEntry := library.FeedEntry{
		FeedKey: savedRTNested.ItemKey, ItemKey: savedRTNested.ItemKey, Site: "x", Kind: "dynamic",
		RawID: savedRTNested.RawID, AuthorUID: savedRTNested.Author.UID, AuthorName: savedRTNested.Author.Name,
		Title: savedRTNested.Title, Summary: savedRTNested.Text, CanonicalURL: savedRTNested.URL,
		PubTs: savedRTNested.PubTs, Cached: true, CacheStatus: "green",
	}
	card := app.buildFeedPostCard(rtEntry)
	if card.Origin == nil || card.Origin.Origin == nil {
		t.Fatalf("expected 2-level Origin card, got %+v", card.Origin)
	}
	if len(card.NotePages) != 0 || len(card.Images) != 0 || card.Video != nil {
		t.Fatalf("outer RT must have no media, got pages=%d imgs=%d vid=%v", len(card.NotePages), len(card.Images), card.Video)
	}
	if len(card.Origin.NotePages) != 0 || len(card.Origin.Images) != 0 || card.Origin.Video != nil {
		t.Fatalf("middle quote must have no media, got pages=%d imgs=%d vid=%v", len(card.Origin.NotePages), len(card.Origin.Images), card.Origin.Video)
	}
	if card.Origin.TypeLabel != "引用帖子" {
		t.Fatalf("middle quote TypeLabel = %q, want 引用帖子 (not 图文)", card.Origin.TypeLabel)
	}
	if len(card.Origin.Origin.NotePages) != 1 || card.Origin.Origin.NotePages[0].ImageRel != "images/01.png" {
		t.Fatalf("nested origin NotePages = %+v, want [images/01.png]", card.Origin.Origin.NotePages)
	}

	callsBefore := stub.xCalls.Load()
	app.CurrentRoute = RouteHome
	app.FeedItems = []library.FeedEntry{rtEntry}
	app.postCards = nil

	tt := newTestTester(app.View, 1280, 1400)
	tt.Frame()

	if !tt.HasText("· 引用帖子") {
		t.Fatalf("Home PostCard missing middle quote badge '· 引用帖子'; texts=%v", tt.Texts())
	}
	if tt.HasText("· 图文") {
		t.Fatalf("Home PostCard must NOT display '· 图文' on media-free middle quote; texts=%v", tt.Texts())
	}
	nestedBox, okNested := tt.Find("内层引用：" + savedRTNested.ItemKey)
	imgTile, okImg := tt.Find("查看图文页 1")
	if !okNested || !okImg {
		t.Fatalf("expected nested origin box (%v) and image tile (%v)", okNested, okImg)
	}
	if !rectContains(nestedBox, imgTile) {
		t.Fatalf("image tile %+v must render INSIDE nested origin box %+v", imgTile, nestedBox)
	}

	// Clicking the nested image opens ImageViewer with 1/1 local file.
	if err := tt.Click("查看图文页 1"); err != nil {
		t.Fatalf("click nested image: %v", err)
	}
	tt.Frame()
	if !app.ImageViewer.Open || len(app.ImageViewer.RelPaths) != 1 || app.ImageViewer.RelPaths[0] != "images/01.png" || app.ImageViewer.InlineSite != "x" {
		t.Fatalf("unexpected ImageViewer after clicking nested image: open=%v rels=%v site=%q", app.ImageViewer.Open, app.ImageViewer.RelPaths, app.ImageViewer.InlineSite)
	}
	app.closeImageViewer()
	tt.Frame()

	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1400)
		tt.Frame()
		assertDesktopNoHorizontalOverflow(t, tt, w, "home-x-nested-image")
	}
	if stub.xCalls.Load() != callsBefore {
		t.Fatalf("cached Home PostCard must make 0 X network calls, got %d", stub.xCalls.Load()-callsBefore)
	}

	// 2. Multi-image + GIF in nested origin: GIF badge (not 实况) and InlineLoopMuted in viewer.
	gifDir := filepath.Join(cacheDir, "x", "900050001_rt_user", "forwards", "1900000000000050010")
	if err := os.MkdirAll(filepath.Join(gifDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(gifDir, "images", "01.png"), widePNG, 0o600)
	_ = os.WriteFile(filepath.Join(gifDir, "images", "02.png"), portraitPNG, 0o600)
	_ = os.WriteFile(filepath.Join(gifDir, "images", "02.mp4"), []byte("ftypisom"), 0o600)
	savedGIF, err := stub.raw.LibraryStore().SaveItem(gifDir, library.ItemMetadata{
		Version:     1,
		ID:          "1900000000000050010",
		RawID:       "1900000000000050010",
		Site:        "x",
		Kind:        "dynamic",
		DynamicType: "forward",
		TypeLabel:   "转发帖子",
		Status:      "complete",
		Text:        "RT @mid_gif : nested multi + gif",
		PubTs:       now - 80,
		CachedAt:    time.Now().UTC().Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "x", UID: "900050001", UniqueID: "rt_user", Name: "转推用户"},
		Origin: &library.ItemOrigin{
			Site:   "x",
			ID:     "1900000000000050011",
			Author: library.ItemAuthor{Site: "x", UID: "900050011", UniqueID: "mid_gif", Name: "中层动图转发"},
			Text:   "nested multi + gif",
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000050012",
				Author: library.ItemAuthor{Site: "x", UID: "900050012", UniqueID: "inner_gif", Name: "内层动图作者"},
				Text:   "内层图加动图",
			},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/01.png", Width: 320, Height: 200},
			{Index: 2, Kind: "video", GIF: true, FromOrigin: true, FromNestedOrigin: true, Image: "images/02.png", Video: "images/02.mp4", Width: 240, Height: 320, Duration: 3},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.png", FromOrigin: true, FromNestedOrigin: true, Width: 320, Height: 200},
			{Role: "cover", Path: "images/02.png", FromOrigin: true, FromNestedOrigin: true, Width: 240, Height: 320},
			{Role: "video", Path: "images/02.mp4", GIF: true, FromOrigin: true, FromNestedOrigin: true, Duration: 3},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(nested gif): %v", err)
	}
	gifEntry := library.FeedEntry{
		FeedKey: savedGIF.ItemKey, ItemKey: savedGIF.ItemKey, Site: "x", Kind: "dynamic",
		RawID: savedGIF.RawID, AuthorUID: savedGIF.Author.UID, AuthorName: savedGIF.Author.Name,
		Summary: savedGIF.Text, PubTs: savedGIF.PubTs, Cached: true, CacheStatus: "green",
	}
	app.FeedItems = []library.FeedEntry{gifEntry}
	app.postCards = nil
	tt.SetSize(1280, 1400)
	tt.Frame()
	if !tt.HasText("GIF") || tt.HasText("实况") {
		t.Fatalf("expected nested GIF badge without '实况'; texts=%v", tt.Texts())
	}
	if err := tt.Click("查看图文页 2"); err != nil {
		t.Fatalf("click nested gif tile: %v", err)
	}
	tt.Frame()
	if !app.ImageViewer.Open || len(app.ImageViewer.RelPaths) != 2 || len(app.ImageViewer.InlineLoopMuted) != 2 || !app.ImageViewer.InlineLoopMuted[1] {
		t.Fatalf("expected 2-slide viewer with InlineLoopMuted[1]=true, got open=%v rels=%v loop=%v", app.ImageViewer.Open, app.ImageViewer.RelPaths, app.ImageViewer.InlineLoopMuted)
	}
	app.closeImageViewer()
	tt.Frame()

	// 3. Single standalone MP4 video in nested origin (no NotePages).
	vidDir := filepath.Join(cacheDir, "x", "900050001_rt_user", "forwards", "1900000000000050020")
	if err := os.MkdirAll(vidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(vidDir, "cover.png"), widePNG, 0o600)
	_ = os.WriteFile(filepath.Join(vidDir, "video.mp4"), []byte("ftypisom"), 0o600)
	savedVid, err := stub.raw.LibraryStore().SaveItem(vidDir, library.ItemMetadata{
		Version:     1,
		ID:          "1900000000000050020",
		RawID:       "1900000000000050020",
		Site:        "x",
		Kind:        "dynamic",
		DynamicType: "forward",
		TypeLabel:   "转发帖子",
		Status:      "complete",
		Text:        "RT @mid_vid : check this nested clip",
		Duration:    42,
		PubTs:       now - 70,
		CachedAt:    time.Now().UTC().Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "x", UID: "900050001", UniqueID: "rt_user", Name: "转推用户"},
		Origin: &library.ItemOrigin{
			Site:            "x",
			ID:              "1900000000000050021",
			Author:          library.ItemAuthor{Site: "x", UID: "900050021", UniqueID: "mid_vid", Name: "中层视频引用"},
			Text:            "check this nested clip",
			VideoFromOrigin: true,
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000050022",
				Author: library.ItemAuthor{Site: "x", UID: "900050022", UniqueID: "inner_vid", Name: "内层视频作者"},
				Title:  "内层独立视频标题",
				Text:   "内层视频正文",
			},
		},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.png", FromOrigin: true, FromNestedOrigin: true, Width: 320, Height: 200},
			{Role: "video", Path: "video.mp4", FromOrigin: true, FromNestedOrigin: true, Duration: 42},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(nested video): %v", err)
	}
	vidEntry := library.FeedEntry{
		FeedKey: savedVid.ItemKey, ItemKey: savedVid.ItemKey, Site: "x", Kind: "dynamic",
		RawID: savedVid.RawID, AuthorUID: savedVid.Author.UID, AuthorName: savedVid.Author.Name,
		Summary: savedVid.Text, PubTs: savedVid.PubTs, Cached: true, CacheStatus: "green",
	}
	vidCard := app.buildFeedPostCard(vidEntry)
	if vidCard.Video != nil || vidCard.Origin == nil || vidCard.Origin.Video != nil || vidCard.Origin.TypeLabel != "引用帖子" {
		t.Fatalf("nested standalone video leaked out of nested origin: outer=%v mid=%v midType=%q", vidCard.Video, vidCard.Origin.Video, vidCard.Origin.TypeLabel)
	}
	if vidCard.Origin.Origin == nil || vidCard.Origin.Origin.Video == nil || vidCard.Origin.Origin.Video.RelVideo != "video.mp4" {
		t.Fatalf("expected nested origin standalone video card, got %+v", vidCard.Origin.Origin)
	}
	app.FeedItems = []library.FeedEntry{vidEntry}
	app.postCards = nil
	tt.Frame()
	nestedVidBox, okNVB := tt.Find("内层引用：" + savedVid.ItemKey)
	nestedVidBtn, okNVBtn := tt.Find("播放内层原视频卡片：" + savedVid.ItemKey)
	if !okNVB || !okNVBtn || !rectContains(nestedVidBox, nestedVidBtn) {
		t.Fatalf("expected nested video card (%v %+v) inside nested box (%v %+v)", okNVBtn, nestedVidBtn, okNVB, nestedVidBox)
	}
	if err := tt.Click("播放内层原视频卡片：" + savedVid.ItemKey); err != nil {
		t.Fatalf("click nested video card: %v", err)
	}
	tt.Frame()
	if !app.PlayerOverlay.Open {
		t.Fatal("expected PlayerOverlay to open when clicking nested video card")
	}
	app.closePlayerOverlay()
	tt.Frame()

	// 4. Media on BOTH middle (FromOrigin only) AND nested (FromOrigin + FromNestedOrigin).
	bothDir := filepath.Join(cacheDir, "x", "900050001_rt_user", "forwards", "1900000000000050030")
	if err := os.MkdirAll(filepath.Join(bothDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(bothDir, "images", "01.png"), widePNG, 0o600)
	_ = os.WriteFile(filepath.Join(bothDir, "images", "02.png"), portraitPNG, 0o600)
	_ = os.WriteFile(filepath.Join(bothDir, "images", "03.png"), widePNG, 0o600)
	savedBoth, err := stub.raw.LibraryStore().SaveItem(bothDir, library.ItemMetadata{
		Version:     1,
		ID:          "1900000000000050030",
		RawID:       "1900000000000050030",
		Site:        "x",
		Kind:        "dynamic",
		DynamicType: "forward",
		TypeLabel:   "转发帖子",
		Status:      "complete",
		Text:        "RT @mid_both : middle has 1 image, inner has 2",
		PubTs:       now - 60,
		CachedAt:    time.Now().UTC().Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "x", UID: "900050001", UniqueID: "rt_user", Name: "转推用户"},
		Origin: &library.ItemOrigin{
			Site:   "x",
			ID:     "1900000000000050031",
			Author: library.ItemAuthor{Site: "x", UID: "900050031", UniqueID: "mid_both", Name: "中层带图"},
			Text:   "middle has 1 image, inner has 2",
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000050032",
				Author: library.ItemAuthor{Site: "x", UID: "900050032", UniqueID: "inner_both", Name: "内层带双图"},
				Text:   "inner two images",
			},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: false, Image: "images/01.png", Width: 320, Height: 200},
			{Index: 2, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/02.png", Width: 240, Height: 320},
			{Index: 3, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/03.png", Width: 320, Height: 200},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.png", FromOrigin: true, FromNestedOrigin: false, Width: 320, Height: 200},
			{Role: "image", Path: "images/02.png", FromOrigin: true, FromNestedOrigin: true, Width: 240, Height: 320},
			{Role: "image", Path: "images/03.png", FromOrigin: true, FromNestedOrigin: true, Width: 320, Height: 200},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(both layers): %v", err)
	}
	bothCard := app.buildFeedPostCard(library.FeedEntry{
		FeedKey: savedBoth.ItemKey, ItemKey: savedBoth.ItemKey, Site: "x", Kind: "dynamic",
		RawID: savedBoth.RawID, AuthorUID: savedBoth.Author.UID, AuthorName: savedBoth.Author.Name,
		Summary: savedBoth.Text, PubTs: savedBoth.PubTs, Cached: true, CacheStatus: "green",
	})
	if bothCard.Origin == nil || len(bothCard.Origin.NotePages) != 1 || bothCard.Origin.NotePages[0].ImageRel != "images/01.png" || bothCard.Origin.TypeLabel != "图文" {
		t.Fatalf("middle origin expected 1 image + 图文, got pages=%+v type=%q", bothCard.Origin.NotePages, bothCard.Origin.TypeLabel)
	}
	if bothCard.Origin.Origin == nil || len(bothCard.Origin.Origin.NotePages) != 2 ||
		bothCard.Origin.Origin.NotePages[0].ImageRel != "images/02.png" ||
		bothCard.Origin.Origin.NotePages[1].ImageRel != "images/03.png" {
		t.Fatalf("nested origin expected [02.png, 03.png], got %+v", bothCard.Origin.Origin.NotePages)
	}

	// 5. Legacy item (FromOrigin=true, FromNestedOrigin=false) stays in middle box without regression.
	legacyDir := filepath.Join(cacheDir, "x", "900050001_rt_user", "forwards", "1900000000000050040")
	if err := os.MkdirAll(filepath.Join(legacyDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(legacyDir, "images", "01.png"), widePNG, 0o600)
	savedLegacy, err := stub.raw.LibraryStore().SaveItem(legacyDir, library.ItemMetadata{
		Version: 1, ID: "1900000000000050040", RawID: "1900000000000050040", Site: "x", Kind: "dynamic",
		DynamicType: "forward", TypeLabel: "转发帖子", Status: "complete", Text: "RT legacy", PubTs: now - 50,
		CachedAt: time.Now().UTC().Format(time.RFC3339),
		Author:   library.ItemAuthor{Site: "x", UID: "900050001", UniqueID: "rt_user", Name: "转推用户"},
		Origin: &library.ItemOrigin{
			Site: "x", ID: "1900000000000050041", Text: "legacy middle",
			Origin: &library.ItemOrigin{Site: "x", ID: "1900000000000050042", Text: "legacy inner"},
		},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", FromOrigin: true, Image: "images/01.png", Width: 320, Height: 200}},
	})
	if err != nil {
		t.Fatalf("SaveItem(legacy): %v", err)
	}
	legacyCard := app.buildFeedPostCard(library.FeedEntry{
		FeedKey: savedLegacy.ItemKey, ItemKey: savedLegacy.ItemKey, Site: "x", Kind: "dynamic",
		RawID: savedLegacy.RawID, AuthorUID: savedLegacy.Author.UID, AuthorName: savedLegacy.Author.Name,
		Summary: savedLegacy.Text, PubTs: savedLegacy.PubTs, Cached: true, CacheStatus: "green",
	})
	if len(legacyCard.Origin.NotePages) != 1 || len(legacyCard.Origin.Origin.NotePages) != 0 {
		t.Fatalf("legacy item without FromNestedOrigin must remain on middle box: mid=%d inner=%d", len(legacyCard.Origin.NotePages), len(legacyCard.Origin.Origin.NotePages))
	}

	// 6. Defensive fallback: FromNestedOrigin=true when Origin.Origin is unavailable falls back to middle box (never dropped).
	fallbackItem := library.ItemMetadata{
		ItemKey: "x:dynamic:1900000000000050050", Site: "x", Kind: "dynamic",
		Origin: &library.ItemOrigin{
			Site: "x", ID: "1900000000000050051", Text: "middle",
			Origin: &library.ItemOrigin{Site: "x", ID: "1900000000000050052", Unavailable: true, UnavailableReason: "原帖已删除"},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/01.png", Width: 320, Height: 200},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.png", FromOrigin: true, FromNestedOrigin: true, Width: 320, Height: 200},
		},
	}
	fbOriginPages := weiboMediaToNotePagesForOriginScope(nil, &fallbackItem, mediaScopeOrigin, 0, true)
	fbNestedPages := weiboMediaToNotePagesForOriginScope(nil, &fallbackItem, mediaScopeNestedOrigin, 0, true)
	if len(fbOriginPages) != 1 || len(fbNestedPages) != 0 {
		t.Fatalf("unavailable nested origin must fall back to middle box without dropping: mid=%d nested=%d", len(fbOriginPages), len(fbNestedPages))
	}
	fbOuterImgs, fbOrigImgs, fbNestedImgs := splitLibraryMediaImagesByOrigin3(&fallbackItem)
	if len(fbOuterImgs) != 0 || len(fbOrigImgs) != 1 || len(fbNestedImgs) != 0 {
		t.Fatalf("unavailable nested Media images must fall back to middle box: outer=%d mid=%d nested=%d", len(fbOuterImgs), len(fbOrigImgs), len(fbNestedImgs))
	}

	// 7. Defensive outer fallback: FromNestedOrigin=true when outer Origin itself is nil or unavailable
	//    must fall back to outer scope on both NotePages and Media (matching mobile parity, never dropping media).
	for _, tc := range []struct {
		name   string
		origin *library.ItemOrigin
	}{
		{name: "nil_origin", origin: nil},
		{name: "unavailable_origin", origin: &library.ItemOrigin{Site: "x", ID: "1900000000000050055", Unavailable: true, UnavailableReason: "原帖已删除"}},
	} {
		outerFallbackItem := library.ItemMetadata{
			ItemKey: "x:dynamic:1900000000000050054", Site: "x", Kind: "dynamic",
			Origin: tc.origin,
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/01.png", Width: 320, Height: 200},
			},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.png", FromOrigin: true, FromNestedOrigin: true, Width: 320, Height: 200},
			},
		}
		wbOuter := weiboMediaToNotePagesForOriginScope(nil, &outerFallbackItem, mediaScopeOuter, 0, true)
		wbMid := weiboMediaToNotePagesForOriginScope(nil, &outerFallbackItem, mediaScopeOrigin, 0, true)
		wbNested := weiboMediaToNotePagesForOriginScope(nil, &outerFallbackItem, mediaScopeNestedOrigin, 0, true)
		if len(wbOuter) != 1 || len(wbMid) != 0 || len(wbNested) != 0 {
			t.Fatalf("%s: weibo NotePages fallback = (outer=%d, mid=%d, nested=%d), want (1, 0, 0)", tc.name, len(wbOuter), len(wbMid), len(wbNested))
		}
		xOuter := xMediaToNotePagesForOriginScope(nil, &outerFallbackItem, mediaScopeOuter, true)
		xMid := xMediaToNotePagesForOriginScope(nil, &outerFallbackItem, mediaScopeOrigin, true)
		xNested := xMediaToNotePagesForOriginScope(nil, &outerFallbackItem, mediaScopeNestedOrigin, true)
		if len(xOuter) != 1 || len(xMid) != 0 || len(xNested) != 0 {
			t.Fatalf("%s: x NotePages fallback = (outer=%d, mid=%d, nested=%d), want (1, 0, 0)", tc.name, len(xOuter), len(xMid), len(xNested))
		}
		oImgs, mImgs, nImgs := splitLibraryMediaImagesByOrigin3(&outerFallbackItem)
		if len(oImgs) != 1 || len(mImgs) != 0 || len(nImgs) != 0 {
			t.Fatalf("%s: Media images fallback = (outer=%d, mid=%d, nested=%d), want (1, 0, 0)", tc.name, len(oImgs), len(mImgs), len(nImgs))
		}
	}
}

func TestXNestedOriginMediaOfflineDetail(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	now := time.Now().Unix()
	cacheDir := stub.raw.LibraryStore().CacheDir()
	portraitPNG := makeNestedTestPNG(t, 240, 320, color.RGBA{R: 220, G: 140, B: 160, A: 255})
	widePNG := makeNestedTestPNG(t, 320, 200, color.RGBA{R: 130, G: 190, B: 220, A: 255})

	// 1. Offline detail: RT -> Quote (no own media) -> Nested Quote (1 image).
	imgDir := filepath.Join(cacheDir, "x", "900051001_off_rt", "forwards", "1900000000000051001")
	if err := os.MkdirAll(filepath.Join(imgDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(imgDir, "images", "01.png"), portraitPNG, 0o600)
	savedImg, err := stub.raw.LibraryStore().SaveItem(imgDir, library.ItemMetadata{
		Version: 1, ID: "1900000000000051001", RawID: "1900000000000051001", Site: "x", Kind: "dynamic",
		DynamicType: "forward", TypeLabel: "转发帖子", Status: "complete",
		Text: "RT @off_mid : offline middle text", PubTs: now - 100,
		CachedAt: time.Now().UTC().Format(time.RFC3339),
		Author:   library.ItemAuthor{Site: "x", UID: "900051001", UniqueID: "off_rt", Name: "离线转推作者"},
		Origin: &library.ItemOrigin{
			Site: "x", ID: "1900000000000051002",
			Author: library.ItemAuthor{Site: "x", UID: "900051002", UniqueID: "off_mid", Name: "离线中层作者"},
			Text:   "offline middle text",
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000051003",
				Author: library.ItemAuthor{Site: "x", UID: "900051003", UniqueID: "off_inner", Name: "离线内层画师"},
				Text:   "",
			},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/01.png", Width: 240, Height: 320},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.png", FromOrigin: true, FromNestedOrigin: true, Width: 240, Height: 320},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(offline nested img): %v", err)
	}

	callsBefore := stub.xCalls.Load()
	app.OpenLibraryItemDetail(savedImg)
	tt := newTestTester(app.View, 1280, 1400)
	tt.Frame()

	innerCard, okInner := tt.Find("X离线内层引用卡片")
	imgTile, okImg := tt.Find("查看图文页 1")
	if !okInner || !okImg {
		t.Fatalf("expected X离线内层引用卡片 (%v) and 查看图文页 1 (%v)", okInner, okImg)
	}
	if !rectContains(innerCard, imgTile) {
		t.Fatalf("offline image tile %+v must render INSIDE X离线内层引用卡片 %+v", imgTile, innerCard)
	}
	if err := tt.Click("查看图文页 1"); err != nil {
		t.Fatalf("click offline nested image: %v", err)
	}
	tt.Frame()
	if !app.ImageViewer.Open || len(app.ImageViewer.RelPaths) != 1 || app.ImageViewer.RelPaths[0] != "images/01.png" {
		t.Fatalf("unexpected offline ImageViewer state: open=%v rels=%v", app.ImageViewer.Open, app.ImageViewer.RelPaths)
	}
	app.closeImageViewer()
	tt.Frame()
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1400)
		tt.Frame()
		assertDesktopNoHorizontalOverflow(t, tt, w, "x-offline-nested-img")
	}

	// 2. Offline detail: RT -> Quote -> Nested single standalone MP4 video.
	vidDir := filepath.Join(cacheDir, "x", "900051001_off_rt", "forwards", "1900000000000051010")
	if err := os.MkdirAll(vidDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(vidDir, "cover.png"), widePNG, 0o600)
	_ = os.WriteFile(filepath.Join(vidDir, "video.mp4"), []byte("ftypisom"), 0o600)
	savedVid, err := stub.raw.LibraryStore().SaveItem(vidDir, library.ItemMetadata{
		Version: 1, ID: "1900000000000051010", RawID: "1900000000000051010", Site: "x", Kind: "dynamic",
		DynamicType: "forward", TypeLabel: "转发帖子", Status: "complete",
		Text: "RT @off_mid : nested video", Duration: 19, PubTs: now - 90,
		CachedAt: time.Now().UTC().Format(time.RFC3339),
		Author:   library.ItemAuthor{Site: "x", UID: "900051001", UniqueID: "off_rt", Name: "离线转推作者"},
		Origin: &library.ItemOrigin{
			Site: "x", ID: "1900000000000051011", VideoFromOrigin: true,
			Author: library.ItemAuthor{Site: "x", UID: "900051002", UniqueID: "off_mid", Name: "离线中层作者"},
			Text:   "nested video",
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000051012",
				Author: library.ItemAuthor{Site: "x", UID: "900051003", UniqueID: "off_inner", Name: "离线内层视频作者"},
				Text:   "内层单视频正文",
			},
		},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.png", FromOrigin: true, FromNestedOrigin: true, Width: 320, Height: 200},
			{Role: "video", Path: "video.mp4", FromOrigin: true, FromNestedOrigin: true, Duration: 19},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(offline nested vid): %v", err)
	}
	app.OpenLibraryItemDetail(savedVid)
	tt.SetSize(1280, 1400)
	tt.Frame()
	if _, leaked := tt.Find("X离线视频卡片"); leaked {
		t.Fatal("standalone nested video must NOT render as middle-layer X离线视频卡片")
	}
	innerVidBox, okIVB := tt.Find("X离线内层引用卡片")
	innerVidCard, okIVC := tt.Find("X离线内层视频卡片")
	if !okIVB || !okIVC || !rectContains(innerVidBox, innerVidCard) {
		t.Fatalf("expected X离线内层视频卡片 (%v %+v) inside X离线内层引用卡片 (%v %+v)", okIVC, innerVidCard, okIVB, innerVidBox)
	}
	if err := tt.Click("X离线内层视频卡片"); err != nil {
		t.Fatalf("click offline nested video card: %v", err)
	}
	tt.Frame()
	if !app.PlayerOverlay.Open {
		t.Fatal("expected PlayerOverlay to open on offline nested video click")
	}
	app.closePlayerOverlay()
	tt.Frame()
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1400)
		tt.Frame()
		assertDesktopNoHorizontalOverflow(t, tt, w, "x-offline-nested-vid")
	}
	if stub.xCalls.Load() != callsBefore {
		t.Fatalf("offline X detail must make 0 X network calls, got %d", stub.xCalls.Load()-callsBefore)
	}
}

func TestXNestedOriginMediaOnlinePostDetailAndUserCard(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	now := time.Now().Unix()
	cacheDir := stub.raw.LibraryStore().CacheDir()
	widePNG := makeNestedTestPNG(t, 320, 200, color.RGBA{R: 150, G: 200, B: 180, A: 255})

	// Seed a locally cached RT -> Quote -> Nested Quote (with nested image + nested link, distinct from outer link)
	// to verify online views resolve local nested files and never bleed outer cached.Links into depth == 1.
	cachedDir := filepath.Join(cacheDir, "x", "900052001_on_rt", "forwards", "1900000000000052001")
	if err := os.MkdirAll(filepath.Join(cachedDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(cachedDir, "images", "01.png"), widePNG, 0o600)
	cachedMeta, err := stub.raw.LibraryStore().SaveItem(cachedDir, library.ItemMetadata{
		Version: 1, ID: "1900000000000052001", RawID: "1900000000000052001", Site: "x", Kind: "dynamic",
		DynamicType: "forward", TypeLabel: "转发帖子", Status: "complete",
		Text: "RT @on_mid : outer text", PubTs: now - 100,
		CachedAt: time.Now().UTC().Format(time.RFC3339),
		Author:   library.ItemAuthor{Site: "x", UID: "900052001", UniqueID: "on_rt", Name: "在线转推者"},
		Links:    []library.ItemLink{{Label: "outer-only.example", URL: "https://outer-only.example/leak"}},
		Origin: &library.ItemOrigin{
			Site: "x", ID: "1900000000000052002",
			Author: library.ItemAuthor{Site: "x", UID: "900052002", UniqueID: "on_mid", Name: "在线中层作者"},
			Text:   "middle quote without media",
			Links:  []library.ItemLink{{Label: "mid-only.example", URL: "https://mid-only.example/mid"}},
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000052003",
				Author: library.ItemAuthor{Site: "x", UID: "900052003", UniqueID: "on_inner", Name: "在线内层作者"},
				Text:   "nested quote with media",
				Links:  []library.ItemLink{{Label: "inner-only.example", URL: "https://inner-only.example/ok"}},
			},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/01.png", Width: 320, Height: 200},
		},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.png", FromOrigin: true, FromNestedOrigin: true, Width: 320, Height: 200},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem(online cached nested): %v", err)
	}

	onlinePost := service.XPostDTO{
		ID:           "1900000000000052001",
		Author:       service.XAuthorDTO{RestID: "900052001", ScreenName: "on_rt", Name: "在线转推者"},
		CreatedAt:    now - 100,
		Text:         "RT @on_mid : middle quote without media",
		IsRetweet:    true,
		CanonicalURL: "https://x.com/on_rt/status/1900000000000052001",
		CacheKey:     cachedMeta.ItemKey,
		CachedItem:   &cachedMeta,
		Retweeted: &service.XPostDTO{
			ID:           "1900000000000052002",
			Author:       service.XAuthorDTO{RestID: "900052002", ScreenName: "on_mid", Name: "在线中层作者"},
			CreatedAt:    now - 200,
			Text:         "middle quote without media",
			IsQuote:      true,
			CanonicalURL: "https://x.com/on_mid/status/1900000000000052002",
			Quoted: &service.XPostDTO{
				ID:           "1900000000000052003",
				Author:       service.XAuthorDTO{RestID: "900052003", ScreenName: "on_inner", Name: "在线内层作者"},
				CreatedAt:    now - 300,
				Text:         "nested quote with media",
				CanonicalURL: "https://x.com/on_inner/status/1900000000000052003",
				Media: []service.XMediaItemDTO{
					{Index: 1, Kind: "photo", ImageURL: "https://pbs.twimg.com/media/SynOnlineNested01?format=jpg&name=orig", Width: 320, Height: 200},
				},
				Quoted: &service.XPostDTO{
					ID:     "1900000000000052004",
					Author: service.XAuthorDTO{RestID: "900052004", ScreenName: "on_deep", Name: "超深层"},
					Text:   "第三层必须截断",
				},
			},
		},
	}

	// 1. xPostToPostCard (X User Page / X Lists): nested media resolves local ImageRel, middle stays media-free,
	//    and nested links come from cached.Origin.Origin.Links (never leaking outer cached.Links).
	userCard := app.xPostToPostCard(onlinePost, nil)
	if userCard.Origin == nil || userCard.Origin.Origin == nil {
		t.Fatalf("xPostToPostCard expected 2-level Origin, got %+v", userCard.Origin)
	}
	if len(userCard.Origin.NotePages) != 0 || userCard.Origin.Video != nil {
		t.Fatalf("online middle origin must stay media-free, got pages=%+v vid=%v", userCard.Origin.NotePages, userCard.Origin.Video)
	}
	if len(userCard.Origin.Origin.NotePages) != 1 || userCard.Origin.Origin.NotePages[0].ImageRel != "images/01.png" {
		t.Fatalf("online nested origin must resolve cached local ImageRel, got %+v", userCard.Origin.Origin.NotePages)
	}
	if userCard.Origin.Origin.Origin != nil {
		t.Fatalf("depth-3 origin must be nil, got %+v", userCard.Origin.Origin.Origin)
	}
	if len(userCard.Origin.Origin.Links) != 1 || userCard.Origin.Origin.Links[0].URL != "https://inner-only.example/ok" {
		t.Fatalf("nested origin links = %+v, want inner-only.example (must not bleed outer links)", userCard.Origin.Origin.Links)
	}

	// Render userCard directly and verify nested image is inside 内层引用.
	ttCard := newTestTester(func(c *ui.Context) {
		ui.Column(c).Width(720).Children(func() { app.renderPostCard(c, userCard) })
	}, 720, 1200)
	ttCard.Frame()
	if ttCard.HasText("第三层必须截断") {
		t.Fatal("online PostCard rendered depth-3 nested quote")
	}
	cardNestedBox, okCNB := ttCard.Find("内层引用：" + userCard.Key)
	cardImgTile, okCIT := ttCard.Find("查看图文页 1")
	if !okCNB || !okCIT || !rectContains(cardNestedBox, cardImgTile) {
		t.Fatalf("online PostCard nested image (%v %+v) must lie inside 内层引用 (%v %+v)", okCIT, cardImgTile, okCNB, cardNestedBox)
	}

	// 2. Online /x/post/:id detail: renders nested photo inside X内层引用卡片 with zero overflow across 720/1000/1280.
	app.CurrentLibraryDetail = nil
	app.CurrentXPost = &onlinePost
	app.CurrentRoute = RouteXPost
	tt := newTestTester(app.View, 1280, 1400)
	tt.Frame()

	detailInnerBox, okDIB := tt.Find("X内层引用卡片")
	detailImgTile, okDIT := tt.Find("查看图文页 1")
	if !okDIB || !okDIT || !rectContains(detailInnerBox, detailImgTile) {
		t.Fatalf("online X detail nested image (%v %+v) must lie inside X内层引用卡片 (%v %+v)", okDIT, detailImgTile, okDIB, detailInnerBox)
	}
	if tt.HasText("第三层必须截断") {
		t.Fatal("online X detail rendered depth-3 nested quote")
	}
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1400)
		tt.Frame()
		assertDesktopNoHorizontalOverflow(t, tt, w, "x-online-nested-photo")
	}

	// 3. Online /x/post/:id detail with uncached nested video (no local cache): renders X内层视频卡片 inside X内层引用卡片.
	uncachedVidPost := service.XPostDTO{
		ID:        "1900000000000052090",
		Author:    service.XAuthorDTO{RestID: "900052001", ScreenName: "on_rt", Name: "在线转推者"},
		CreatedAt: now - 50,
		Text:      "RT @on_mid : uncached nested video",
		IsRetweet: true,
		Retweeted: &service.XPostDTO{
			ID:      "1900000000000052091",
			Author:  service.XAuthorDTO{RestID: "900052002", ScreenName: "on_mid", Name: "在线中层作者"},
			Text:    "uncached nested video",
			IsQuote: true,
			Quoted: &service.XPostDTO{
				ID:     "1900000000000052092",
				Author: service.XAuthorDTO{RestID: "900052003", ScreenName: "on_inner", Name: "在线内层视频"},
				Text:   "nested video caption",
				Media: []service.XMediaItemDTO{
					{Index: 1, Kind: "video", VideoURL: "https://video.twimg.com/ext_tw_video/52092/vid/avc1/720x1280/demo.mp4", DurationSec: 15, Width: 720, Height: 1280},
				},
			},
		},
	}
	app.CurrentXPost = &uncachedVidPost
	tt.SetSize(1280, 1400)
	tt.Frame()
	if _, leaked := tt.Find("X视频卡片"); leaked {
		t.Fatal("uncached nested video must render as X内层视频卡片, not middle-layer X视频卡片")
	}
	vidInnerBox, okVIB := tt.Find("X内层引用卡片")
	vidInnerCard, okVIC := tt.Find("X内层视频卡片")
	if !okVIB || !okVIC || !rectContains(vidInnerBox, vidInnerCard) {
		t.Fatalf("online uncached nested video (%v %+v) must lie inside X内层引用卡片 (%v %+v)", okVIC, vidInnerCard, okVIB, vidInnerBox)
	}
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 1400)
		tt.Frame()
		assertDesktopNoHorizontalOverflow(t, tt, w, "x-online-nested-video")
	}
}
