package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
)

func TestURLCleanPathStripsBilibiliAtSuffix(t *testing.T) {
	t.Parallel()
	got := urlCleanPath("https://i0.hdslb.com/bfs/new_dyn/synth_01.jpg@1000w_1000h.webp?foo=1")
	want := "/bfs/new_dyn/synth_01.jpg"
	if got != want {
		t.Fatalf("urlCleanPath = %q, want %q", got, want)
	}
	if urlCleanPath("https://i0.hdslb.com/bfs/new_dyn/synth_01.jpg") != want {
		t.Fatalf("bare urlCleanPath mismatch")
	}
}

func TestInspectSupersetEnrichmentAndRTQuoteXArticleService(t *testing.T) {
	t.Parallel()
	b := &Backend{}

	// 1. Bilibili dynamic: stripping @... suffix causes zero conflict; superset enrichment below v3 enqueues.
	biliLocal := library.ItemMetadata{
		ItemKey:              "bilibili:dynamic:55001",
		Site:                 "bilibili",
		Kind:                 "dynamic",
		ID:                   "dynamic:55001",
		Status:               "complete",
		Title:                "动态",
		Text:                 "测试动态正文",
		CacheStandardVersion: 2,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Source: "https://i0.hdslb.com/bfs/new_dyn/picA.jpg@640w.webp"},
		},
	}
	biliClean := bilibili.DynamicItem{
		ID: "55001", Title: "动态", Text: "测试动态正文",
		Images: []bilibili.DynamicMedia{{URL: "https://i0.hdslb.com/bfs/new_dyn/picA.jpg"}},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(biliClean, biliLocal, QueueOriginFullCache); dec.action == inspectConflict {
		t.Fatalf("Bilibili @... strip must not emit inspectConflict: %+v", dec.conflict)
	}
	biliSuperset := bilibili.DynamicItem{
		ID: "55001", Title: "动态", Text: "测试动态正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://i0.hdslb.com/bfs/new_dyn/picA.jpg"},
			{URL: "https://i0.hdslb.com/bfs/new_dyn/picB.png"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(biliSuperset, biliLocal, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("Bilibili superset below v3 = %v, want inspectEnqueue", dec.action)
	}
	biliReplaced := bilibili.DynamicItem{
		ID: "55001", Title: "动态", Text: "测试动态正文",
		Images: []bilibili.DynamicMedia{
			{URL: "https://i0.hdslb.com/bfs/new_dyn/picREPLACED.jpg"},
			{URL: "https://i0.hdslb.com/bfs/new_dyn/picB.png"},
		},
	}
	if dec := b.inspectBilibiliCachedDynamicDeferred(biliReplaced, biliLocal, QueueOriginFullCache); dec.action != inspectConflict {
		t.Fatalf("Bilibili replaced image = %v, want inspectConflict", dec.action)
	}

	// 2. Weibo post: below v4 superset enrichment enqueues; replacement or at-v4 still conflicts.
	wbLocal := library.ItemMetadata{
		ItemKey:              "weibo:dynamic:490001",
		Site:                 "weibo",
		Kind:                 "dynamic",
		ID:                   "dynamic:490001",
		Status:               "complete",
		Text:                 "微博测试正文",
		CacheStandardVersion: 3,
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "pic001", Image: "images/01.jpg"},
		},
	}
	wbSuperset := weibo.Post{
		Mid:  "490001",
		Text: "微博测试正文",
		Images: []weibo.ImageAsset{
			{PicID: "pic001", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic001.jpg"},
			{PicID: "pic002", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic002.jpg"},
		},
	}
	if dec := b.inspectWeiboCachedPostDeferred(wbSuperset, wbLocal, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("Weibo superset below v4 = %v, want inspectEnqueue", dec.action)
	}
	wbAtStd := wbLocal
	wbAtStd.CacheStandardVersion = library.WeiboCacheStandardVersion
	if dec := b.inspectWeiboCachedPostDeferred(wbSuperset, wbAtStd, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("DEC-102: Weibo pure addition at current standard = %v, want inspectEnqueue", dec.action)
	}
	wbReplaced := wbSuperset
	wbReplaced.Images = []weibo.ImageAsset{
		{PicID: "pic999", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic999.jpg"},
		{PicID: "pic002", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic002.jpg"},
	}
	if dec := b.inspectWeiboCachedPostDeferred(wbReplaced, wbAtStd, QueueOriginFullCache); dec.action != inspectConflict {
		t.Fatalf("DEC-102: Weibo replaced image at current standard = %v, want inspectConflict", dec.action)
	}
	wbEditedSuperset := wbSuperset
	wbEditedSuperset.EditCount = 1
	if dec := b.inspectWeiboCachedPostDeferred(wbEditedSuperset, wbLocal, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("DEC-102: Weibo edit purely adding photo with unchanged text = %v, want inspectEnqueue", dec.action)
	}
	wbEditedText := wbEditedSuperset
	wbEditedText.Text = "微博测试正文已修改"
	if dec := b.inspectWeiboCachedPostDeferred(wbEditedText, wbLocal, QueueOriginFullCache); dec.action != inspectConflict {
		t.Fatalf("Weibo edited text = %v, want inspectConflict", dec.action)
	}

	// 3. X post: RT / Quote of X Article with meta.Article == nil and CacheStandardVersion < v3 -> inspectEnqueue (no conflict).
	xQuoteLocal := library.ItemMetadata{
		ItemKey:              "x:dynamic:770001",
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:770001",
		RawID:                "770001",
		Status:               "complete",
		Text:                 "Commenting on quoted article",
		CacheStandardVersion: 2,
		Origin: &library.ItemOrigin{
			Site: "x",
			ID:   "769999",
			Card: &library.ItemRichCard{Kind: "article", Title: "Quoted Essay"},
		},
	}
	xQuoteRemote := x.Post{
		ID:      "770001",
		Text:    "Commenting on quoted article",
		IsQuote: true,
		Quoted: &x.Post{
			ID:      "769999",
			Article: &x.Article{ID: "art_77", Title: "Quoted Essay", PlainText: "Long form essay body"},
		},
	}
	if dec := b.inspectXCachedPostDeferred(xQuoteRemote, xQuoteLocal, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("X Quote of Article below v3 = %v, want inspectEnqueue", dec.action)
	}

	// X RT of Article where remote carries Retweeted.Card.Kind == CardKindArticle even if local had no Origin.Card.
	xRTLocal := library.ItemMetadata{
		ItemKey:              "x:dynamic:770002",
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:770002",
		RawID:                "770002",
		Status:               "complete",
		Text:                 "RT @author: https://t.co/synthart",
		CacheStandardVersion: 2,
	}
	xRTRemote := x.Post{
		ID:        "770002",
		Text:      "RT @author: https://t.co/synthart",
		IsRetweet: true,
		Retweeted: &x.Post{
			ID:   "769998",
			Card: &x.RichCard{Kind: x.CardKindArticle, Title: "RT Essay"},
		},
	}
	if dec := b.inspectXCachedPostDeferred(xRTRemote, xRTLocal, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("X RT of Article below v3 = %v, want inspectEnqueue", dec.action)
	}

	// X superset media enrichment below v3 enqueues; replacement still conflicts.
	xMediaLocal := library.ItemMetadata{
		ItemKey:              "x:dynamic:770003",
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:770003",
		RawID:                "770003",
		Status:               "complete",
		Text:                 "Post with quote image",
		CacheStandardVersion: 2,
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "3_111", Image: "images/01.jpg"}},
	}
	xMediaSuperset := x.Post{
		ID:   "770003",
		Text: "Post with quote image",
		Media: []x.MediaItem{
			{MediaKey: "3_111", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/M1?format=jpg&name=orig"},
			{MediaKey: "3_222", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/M2?format=jpg&name=orig"},
		},
	}
	if dec := b.inspectXCachedPostDeferred(xMediaSuperset, xMediaLocal, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("X superset media below v3 = %v, want inspectEnqueue", dec.action)
	}
	xMediaReplaced := xMediaSuperset
	xMediaReplaced.Media = []x.MediaItem{
		{MediaKey: "3_999", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/MX?format=jpg&name=orig"},
		{MediaKey: "3_222", Kind: x.MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/M2?format=jpg&name=orig"},
	}
	if dec := b.inspectXCachedPostDeferred(xMediaReplaced, xMediaLocal, QueueOriginFullCache); dec.action != inspectConflict {
		t.Fatalf("X replaced media = %v, want inspectConflict", dec.action)
	}
}

func TestProbeBilibiliCachedVideoRejectsMixedDirectionDowngrade(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	mode := "video_downgraded_audio_better"
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":889900,"uname":"测试号","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     "BV1mixd000001",
					"aid":      501,
					"title":    "混合降级保护测试",
					"desc":     "简介",
					"pubdate":  nowStart.Add(-10 * 24 * time.Hour).Unix(),
					"duration": 60,
					"owner":    map[string]any{"mid": 5001, "name": "UP"},
					"pages":    []map[string]any{{"cid": 50101, "page": 1, "part": "P1", "duration": 60}},
				},
			})
		case "/x/player/wbi/playurl", "/x/player/playurl":
			// Case A: video downgraded (120 4K -> 80 1080P), audio better (30232 132K -> 30280 192K).
			// Case B: video better (80 1080P -> 120 4K), audio downgraded (30280 192K -> 30216 64K).
			vidQ, audQ := 80, 30280
			if mode == "audio_downgraded_video_better" {
				vidQ, audQ = 120, 30216
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality":        vidQ,
					"accept_quality": []int{vidQ},
					"dash": map[string]any{
						"duration": 60,
						"video": []map[string]any{{
							"id": vidQ, "codecid": 7, "bandwidth": 3000000, "width": 1920, "height": 1080,
							"baseUrl": "https://upos-sz-mirror.bilivideo.com/v.m4s",
						}},
						"audio": []map[string]any{{
							"id": audQ, "bandwidth": 192000,
							"baseUrl": "https://upos-sz-mirror.bilivideo.com/a.m4s",
						}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_mix; bili_jct=csrf_mix; DedeUserID=889900", ""); err != nil {
		t.Fatal(err)
	}

	runCase := func(caseName string, localVidQ, localAudQ int) {
		t.Helper()
		mode = caseName
		dir := filepath.Join(b.lib.CacheDir(), "bilibili", "5001", "videos", "BV1mixd000001_"+caseName)
		mf := writeVerifiedLocalFile(t, dir, "P01.mp4", []byte("LOCAL_HIGH_"+caseName), "video", 3840, 2160, 60)
		saved, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, ID: "video:BV1mixd000001", Site: "bilibili", Kind: "video", Status: "complete",
			Title: "混合降级保护测试", Desc: "简介", PubTs: nowStart.Add(-10 * 24 * time.Hour).Unix(), Duration: 60,
			CacheStandardVersion: library.BilibiliVideoStandardVersion,
			Author:               library.ItemAuthor{Site: "bilibili", Mid: 5001, UID: "5001", Name: "UP"},
			Media:                []library.MediaFile{mf},
			Parts: []library.VideoPartRecord{{
				CID: 50101, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped",
				Video: library.PartVideoInfo{Quality: localVidQ},
				Audio: library.PartAudioInfo{Quality: localAudQ},
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		enq, pErr := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{
			BVID: "BV1mixd000001", Title: "混合降级保护测试", Description: "简介",
		}, saved, QueueOriginFullCache, 5001)
		if pErr != nil {
			t.Fatalf("%s: probeBilibiliCachedVideo err = %v", caseName, pErr)
		}
		if !enq.probedNoTask || len(enq.taskIDs) > 0 {
			t.Fatalf("%s: mixed-direction downgrade MUST NOT enqueue UpgradeWithSource, got %+v", caseName, enq)
		}
		after, ok, gErr := b.lib.GetItem(saved.ItemKey)
		if gErr != nil || !ok {
			t.Fatalf("%s: GetItem failed: ok=%v err=%v", caseName, ok, gErr)
		}
		if after.UpgradeAvailable {
			t.Fatalf("%s: UpgradeAvailable should stay false on mixed-direction downgrade", caseName)
		}
	}

	// Case A: local 4K(120)+132K(30232), remote 1080P(80)+192K(30280) -> videoDowngraded && audioBetter.
	runCase("video_downgraded_audio_better", 120, 30232)
	// Case B: local 1080P(80)+192K(30280), remote 4K(120)+64K(30216) -> audioDowngraded && videoBetter.
	runCase("audio_downgraded_video_better", 80, 30280)
}
