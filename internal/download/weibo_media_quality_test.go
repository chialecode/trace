package download

import (
	"bytes"
	"context"
	"image/color"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func buildProgressiveMP4WithDims(t *testing.T, w, h int) []byte {
	t.Helper()
	raw := buildProgressiveWithoutElst(t, true, false, 0)
	parsed, err := mp4.DecodeFile(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("DecodeFile: %v", err)
	}
	for _, trak := range parsed.Moov.Traks {
		if trak.Mdia != nil && trak.Mdia.Hdlr != nil && trak.Mdia.Hdlr.HandlerType == "vide" {
			if trak.Tkhd != nil {
				trak.Tkhd.Width = mp4.Fixed32(uint32(w) << 16)
				trak.Tkhd.Height = mp4.Fixed32(uint32(h) << 16)
			}
			if trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil && trak.Mdia.Minf.Stbl.Stsd != nil {
				for _, ch := range trak.Mdia.Minf.Stbl.Stsd.Children {
					if vse, ok := ch.(*mp4.VisualSampleEntryBox); ok {
						vse.Width = uint16(w)
						vse.Height = uint16(h)
					}
				}
			}
		}
	}
	var out bytes.Buffer
	if err := parsed.Encode(&out); err != nil {
		t.Fatalf("Encode MP4 (%dx%d): %v", w, h, err)
	}
	return out.Bytes()
}

func TestWeiboGIFStampsFlagAndFallsBackToGIFVideoURLWithoutConflict(t *testing.T) {
	gifBytes := makeWatermarkTestAnimatedGIF(t)
	posterJPG := makeWatermarkTestJPEG(t, 40, 30, color.RGBA{R: 180, G: 90, B: 40, A: 255})
	mp4Bytes := buildProgressiveWithoutElst(t, true, true, 8*1024)

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/large/real_anim.gif":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(gifBytes)),
				Header:        http.Header{"Content-Type": []string{"image/gif"}},
				Body:          io.NopCloser(bytes.NewReader(gifBytes)),
			}, nil
		case "/large/poster_only.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(posterJPG)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(bytes.NewReader(posterJPG)),
			}, nil
		case "/large/dead_anim.gif":
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("404")),
			}, nil
		case "/gif_fallback.mp4":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(mp4Bytes)),
				Header:        http.Header{"Content-Type": []string{"video/mp4"}},
				Body:          io.NopCloser(bytes.NewReader(mp4Bytes)),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("not found")),
			}, nil
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return rt })
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)

	// 1. Mixed GIF post:
	//    - Page 1: real .gif -> saved as images/01.gif with GIF: true on MediaFile & NotePageRecord.
	//    - Page 2: static .jpg poster + GIFVideoURL MP4 -> falls back to images/02.mp4 (Kind:"video", GIF:true, Cover:"images/02.jpg").
	//    - Page 3: dead .gif (404) + GIFVideoURL MP4 -> recovers via images/03.mp4 (Kind:"video", GIF:true).
	plan := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099100000000001",
		TargetID:     "5099100000000001",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00091001",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "微博动图标记与MP4兜底测试",
		Desc:         "微博动图标记与MP4兜底测试",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "gif", Width: 16, Height: 16, ImageURLs: []string{"https://wx1.sinaimg.cn/large/real_anim.gif"}},
			{Index: 2, MediaRole: "gif", Width: 40, Height: 30, ImageURLs: []string{"https://wx1.sinaimg.cn/large/poster_only.jpg"}, VideoURLs: []string{"https://g.us.sinaimg.cn/gif_fallback.mp4"}},
			{Index: 3, MediaRole: "gif", Width: 40, Height: 30, ImageURLs: []string{"https://wx1.sinaimg.cn/large/dead_anim.gif"}, VideoURLs: []string{"https://g.us.sinaimg.cn/gif_fallback.mp4"}},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	plan.Pages[0].MediaID = "gif_01"
	plan.Pages[1].MediaID = "gif_02"
	plan.Pages[2].MediaID = "gif_03"

	t1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: plan.TargetID,
		Kind:     "dynamic",
		Plan:     &plan,
	})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork: %v", err)
	}
	if ft := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("gif task failed: %+v", ft)
	}

	meta, ok, err := libStore.GetItem(plan.ItemKey)
	if err != nil || !ok || meta.Status != "complete" || len(meta.NotePages) != 3 {
		t.Fatalf("unexpected saved GIF meta: ok=%v err=%v meta=%+v", ok, err, meta)
	}
	if !meta.NotePages[0].GIF || meta.NotePages[0].Kind != "image" || meta.NotePages[0].Image != "images/01.gif" {
		t.Fatalf("page 1 must be GIF image with GIF:true, got %+v", meta.NotePages[0])
	}
	if !meta.NotePages[1].GIF || meta.NotePages[1].Kind != "video" || meta.NotePages[1].Video != "images/02.mp4" || meta.NotePages[1].Cover != "images/02.jpg" {
		t.Fatalf("page 2 static poster must fall back to GIF MP4 + cover, got %+v", meta.NotePages[1])
	}
	if !meta.NotePages[2].GIF || meta.NotePages[2].Kind != "video" || meta.NotePages[2].Video != "images/03.mp4" {
		t.Fatalf("page 3 dead .gif must recover via GIFVideoURL MP4, got %+v", meta.NotePages[2])
	}
	for _, mf := range meta.Media {
		if !mf.GIF {
			t.Fatalf("expected GIF:true on all GIF media files, got %+v", mf)
		}
	}
	if meta.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("expected CacheStandardVersion=%d, got %d", library.WeiboCacheStandardVersion, meta.CacheStandardVersion)
	}

	// 2. Re-caching the exact same GIF post MUST NOT raise false ConflictReasonMedia despite pages 2-3 being Kind:"video", GIF:true!
	t2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: plan.TargetID,
		Kind:     "dynamic",
		Plan:     &plan,
	})
	if err != nil {
		t.Fatalf("re-cache EnqueueWeiboWork: %v", err)
	}
	if ft := waitForTaskTerminal(t, mgr, t2.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("re-cache of GIF MP4 fallback raised false error/conflict: %+v", ft)
	}

	// 3. Re-caching an old GIF slot previously saved as a static .jpg MUST bypass reuse and upgrade to real .gif!
	upgradePlanV1 := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099100000000009",
		TargetID:     "5099100000000009",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00091009",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "旧静图动图升级",
		Desc:         "旧静图动图升级",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "gif", Width: 40, Height: 30, ImageURLs: []string{"https://wx1.sinaimg.cn/large/poster_only.jpg"}},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	upgradePlanV1.Pages[0].MediaID = "gif_up_01"
	tu1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: upgradePlanV1.TargetID, Kind: "dynamic", Plan: &upgradePlanV1})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tu1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("seed non-gif GIF slot failed: %+v", ft)
	}
	metaPre, _, _ := libStore.GetItem(upgradePlanV1.ItemKey)
	if len(metaPre.NotePages) != 1 || metaPre.NotePages[0].Image != "images/01.jpg" || !metaPre.NotePages[0].GIF {
		t.Fatalf("expected seeded non-gif slot at images/01.jpg with GIF:true, got %+v", metaPre.NotePages)
	}

	upgradePlanV2 := upgradePlanV1
	upgradePlanV2.Pages = []PlannedNotePage{{
		Index:     1,
		Kind:      "gif",
		MediaID:   "gif_up_01",
		Width:     16,
		Height:    16,
		ImageURLs: []string{"https://wx1.sinaimg.cn/large/real_anim.gif"},
	}}
	tu2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: upgradePlanV2.TargetID, Kind: "dynamic", Plan: &upgradePlanV2})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tu2.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("upgrade non-gif GIF slot failed: %+v", ft)
	}
	metaPost, _, _ := libStore.GetItem(upgradePlanV1.ItemKey)
	if len(metaPost.NotePages) != 1 || metaPost.NotePages[0].Image != "images/01.gif" || !metaPost.NotePages[0].GIF {
		t.Fatalf("expected non-gif GIF slot upgraded to images/01.gif, got %+v", metaPost.NotePages)
	}
}

func TestWeiboReuseGuardUpgradesCardCoverAndStaticImageWithoutDowngrade(t *testing.T) {
	smallJPG := makeWatermarkTestJPEG(t, 40, 30, color.RGBA{R: 100, G: 100, B: 100, A: 255})
	largeJPG := makeWatermarkTestJPEG(t, 120, 90, color.RGBA{R: 40, G: 180, B: 90, A: 255})
	tinyJPG := makeWatermarkTestJPEG(t, 16, 12, color.RGBA{R: 200, G: 20, B: 20, A: 255})

	var mode atomic.Int32 // 0=small, 1=large, 2=tiny(downgrade)
	var mu sync.Mutex
	var hits []string

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hits = append(hits, r.URL.Path)
		mu.Unlock()
		body := smallJPG
		switch mode.Load() {
		case 1:
			body = largeJPG
		case 2:
			body = tinyJPG
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(body)),
			Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
			Body:          io.NopCloser(bytes.NewReader(body)),
		}, nil
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return rt })
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)

	// 1. Seed a v4 card-only post with a small 40x30 cover.
	cardPlan := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099100000000002",
		TargetID:     "5099100000000002",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00091002",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "卡片封面无损升级测试",
		Desc:         "卡片封面无损升级测试",
		Card:         &site.RichCardSummary{Kind: "article", Label: "头条文章", Title: "标题"},
		CoverURLs:    []string{"https://wx1.sinaimg.cn/large/card_cov.jpg"},
		Media:        site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	mode.Store(0)
	t1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: cardPlan.TargetID,
		Kind:     "dynamic",
		Plan:     &cardPlan,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("seed card task: %+v", ft)
	}
	// Simulate pre-v5 cached manifest.
	meta1, ok, _ := libStore.GetItem(cardPlan.ItemKey)
	if !ok {
		t.Fatal("missing card item")
	}
	meta1.CacheStandardVersion = 4
	if _, err := libStore.SaveItemMetadataOnly(meta1.ItemDir, meta1); err != nil {
		t.Fatal(err)
	}

	// 2. If remote returns a smaller (16x12) downgrade, VerifyUpgradedImageNotDowngraded rejects it and keeps 40x30 V1!
	mode.Store(2)
	tDown, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: cardPlan.TargetID,
		Kind:     "dynamic",
		Plan:     &cardPlan,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tDown.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("downgrade-guard task: %+v", ft)
	}
	covAfterDown, err := os.ReadFile(filepath.Join(meta1.ItemDir, "cover.jpg"))
	if err != nil || !bytes.Equal(covAfterDown, smallJPG) {
		t.Fatalf("downgraded cover must be rejected and local 40x30 preserved (len=%d, want %d)", len(covAfterDown), len(smallJPG))
	}

	// 3. Reset to v4 and let remote return 120x90 -> upgrades cleanly and stamps v5!
	metaDown, _, _ := libStore.GetItem(cardPlan.ItemKey)
	metaDown.CacheStandardVersion = 4
	if _, err := libStore.SaveItemMetadataOnly(metaDown.ItemDir, metaDown); err != nil {
		t.Fatal(err)
	}
	mode.Store(1)
	tUp, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{
		TargetID: cardPlan.TargetID,
		Kind:     "dynamic",
		Plan:     &cardPlan,
	})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tUp.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("upgrade cover task: %+v", ft)
	}
	covAfterUp, err := os.ReadFile(filepath.Join(meta1.ItemDir, "cover.jpg"))
	if err != nil || !bytes.Equal(covAfterUp, largeJPG) {
		t.Fatalf("expected cover upgraded to 120x90 (len=%d, want %d)", len(covAfterUp), len(largeJPG))
	}
	metaUp, _, _ := libStore.GetItem(cardPlan.ItemKey)
	if metaUp.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("expected v5 after upgrade, got %d", metaUp.CacheStandardVersion)
	}

	// 4. Static image pixel upgrade (40x30 -> 120x90): bypasses reuse and replaces file cleanly.
	imgPlanV1 := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099100000000003",
		TargetID:     "5099100000000003",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00091003",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "静图升级测试",
		Desc:         "静图升级测试",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "image", Width: 40, Height: 30, ImageURLs: []string{"https://wx1.sinaimg.cn/orj960/img_up.jpg"}},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	imgPlanV1.Pages[0].MediaID = "img_up"
	mode.Store(0)
	ti1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: imgPlanV1.TargetID, Kind: "dynamic", Plan: &imgPlanV1})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, ti1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("static seed task: %+v", ft)
	}

	imgPlanV2 := imgPlanV1
	imgPlanV2.Pages = []PlannedNotePage{{
		Index:     1,
		Kind:      "image",
		MediaID:   "img_up",
		Width:     120,
		Height:    90,
		ImageURLs: []string{"https://wx1.sinaimg.cn/large/img_up.jpg"},
	}}
	mode.Store(1)
	ti2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: imgPlanV2.TargetID, Kind: "dynamic", Plan: &imgPlanV2})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, ti2.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("static upgrade task: %+v", ft)
	}
	metaImg, _, _ := libStore.GetItem(imgPlanV1.ItemKey)
	gotImg, err := os.ReadFile(filepath.Join(metaImg.ItemDir, "images", "01.jpg"))
	if err != nil || !bytes.Equal(gotImg, largeJPG) {
		t.Fatalf("static image not upgraded to 120x90 (len=%d, want %d)", len(gotImg), len(largeJPG))
	}
}

func TestWeiboDimensionlessComponentVideoUpgradeAndPostDownloadPixelNonDowngradeGuard(t *testing.T) {
	mp4_720 := buildProgressiveMP4WithDims(t, 1280, 720)
	mp4_1080 := buildProgressiveMP4WithDims(t, 1920, 1080)
	mp4_1440 := buildProgressiveMP4WithDims(t, 2560, 1440)
	mp4_360 := buildProgressiveMP4WithDims(t, 640, 360)

	var fake1080Downgrade atomic.Bool
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		var body []byte
		switch r.URL.Path {
		case "/v_720.mp4":
			body = mp4_720
		case "/v_1080.mp4":
			if fake1080Downgrade.Load() {
				body = mp4_360
			} else {
				body = mp4_1080
			}
		case "/v_2k30.mp4", "/v_2k60.mp4":
			body = mp4_1440
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader("404"))}, nil
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(body)),
			Header:        http.Header{"Content-Type": []string{"video/mp4"}},
			Body:          io.NopCloser(bytes.NewReader(body)),
		}, nil
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return rt })
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)

	// 1. Seed local 1280x720 v4 single video.
	seed720 := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099100000000011",
		TargetID:     "5099100000000011",
		Kind:         "single_mp4",
		CanonicalURL: "https://weibo.com/1000000001/O00091011",
		AuthorUID:    "1000000001",
		AuthorName:   "合成视频博主",
		Title:        "无尺寸组件升级测试",
		Desc:         "无尺寸组件升级测试",
		DurationSec:  2,
		VideoCodec:   "avc",
		QualityLabel: "720P",
		Width:        1280,
		Height:       720,
		FPS:          30,
		VideoURLs:    []string{"https://f.video.weibocdn.com/v_720.mp4"},
		Media:        site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	seed720.MediaID = "1034:5099100000000011"
	t1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: seed720.TargetID, Kind: "dynamic", Plan: &seed720})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("seed 720p failed: %+v", ft)
	}
	meta720, _, _ := libStore.GetItem(seed720.ItemKey)
	meta720.CacheStandardVersion = 4
	if _, err := libStore.SaveItemMetadataOnly(meta720.ItemDir, meta720); err != nil {
		t.Fatal(err)
	}

	// 2. Dimension-less "高清 1080P" (Width=0, Height=0) whose actual MP4 is a mislabeled 640x360 ->
	// post-download pixel guard MUST reject the downgrade and preserve local 1280x720!
	comp1080 := seed720
	comp1080.Width = 0
	comp1080.Height = 0
	comp1080.FPS = 0
	comp1080.QualityName = "高清 1080P"
	comp1080.VideoGear = "高清 1080P"
	comp1080.VideoURLs = []string{"https://f.video.weibocdn.com/v_1080.mp4"}

	fake1080Downgrade.Store(true)
	tBad, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: comp1080.TargetID, Kind: "dynamic", Plan: &comp1080})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tBad.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("mislabeled 1080p guard task failed: %+v", ft)
	}
	metaAfterBad, _, _ := libStore.GetItem(seed720.ItemKey)
	if metaAfterBad.DouyinVideo == nil || metaAfterBad.DouyinVideo.Width != 1280 || metaAfterBad.DouyinVideo.Height != 720 {
		t.Fatalf("post-download guard must preserve 1280x720 when component 1080P serves 640x360, got %+v", metaAfterBad.DouyinVideo)
	}

	// 3. Now serve real 1920x1080 MP4 for dimension-less "高清 1080P" -> MUST upgrade video.mp4 to 1920x1080 and converge!
	fake1080Downgrade.Store(false)
	tGood, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: comp1080.TargetID, Kind: "dynamic", Plan: &comp1080})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tGood.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("dimension-less 1080p upgrade task failed: %+v", ft)
	}
	metaUp1080, _, _ := libStore.GetItem(seed720.ItemKey)
	if metaUp1080.DouyinVideo == nil || metaUp1080.DouyinVideo.Width != 1920 || metaUp1080.DouyinVideo.Height != 1080 || metaUp1080.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("expected upgraded 1920x1080 + v5, got std=%d dv=%+v", metaUp1080.CacheStandardVersion, metaUp1080.DouyinVideo)
	}
	if planUpgradesSingleVideo(metaUp1080, comp1080) {
		t.Fatal("planUpgradesSingleVideo must converge to false after upgrading to 1920x1080")
	}

	// 4. Local 2560x1440 30fps facing dimension-less "超清 2K60" (Width=0, Height=0, FPS=60) -> upgrades FPS to 60 and converges!
	seed2K30 := seed720
	seed2K30.ItemKey = "weibo:dynamic:5099100000000012"
	seed2K30.TargetID = "5099100000000012"
	seed2K30.MediaID = "1034:5099100000000012"
	seed2K30.Width = 2560
	seed2K30.Height = 1440
	seed2K30.FPS = 30
	seed2K30.QualityName = "2K"
	seed2K30.VideoGear = "超清 2K"
	seed2K30.VideoURLs = []string{"https://f.video.weibocdn.com/v_2k30.mp4"}
	t2k1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: seed2K30.TargetID, Kind: "dynamic", Plan: &seed2K30})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, t2k1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("seed 2K30 failed: %+v", ft)
	}
	comp2K60 := seed2K30
	comp2K60.Width = 0
	comp2K60.Height = 0
	comp2K60.FPS = 60
	comp2K60.QualityName = "超清 2K60"
	comp2K60.VideoGear = "超清 2K60"
	comp2K60.VideoURLs = []string{"https://f.video.weibocdn.com/v_2k60.mp4"}
	t2k2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: comp2K60.TargetID, Kind: "dynamic", Plan: &comp2K60})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, t2k2.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("dimension-less 2K60 FPS upgrade failed: %+v", ft)
	}
	meta2K60, _, _ := libStore.GetItem(seed2K30.ItemKey)
	if meta2K60.DouyinVideo == nil || meta2K60.DouyinVideo.FPS != 60 || meta2K60.DouyinVideo.Width != 2560 || meta2K60.DouyinVideo.Height != 1440 {
		t.Fatalf("expected 2560x1440 60fps after upgrade, got %+v", meta2K60.DouyinVideo)
	}
	if planUpgradesSingleVideo(meta2K60, comp2K60) {
		t.Fatal("planUpgradesSingleVideo must converge to false after 2K30 -> 2K60 upgrade")
	}

	// 5. Mixed-post video page: notePageVideoNeedsUpgrade detects dimension-less "高清 1080P" & rejects downgrade.
	localPage720 := &library.DouyinVideoInfo{Width: 1280, Height: 720, FPS: 30, QualityName: "720P"}
	if !notePageVideoNeedsUpgrade(localPage720, PlannedNotePage{QualityName: "高清 1080P", Gear: "高清 1080P"}) {
		t.Fatal("notePageVideoNeedsUpgrade must detect dimension-less 1080P upgrade over 1280x720")
	}
	if notePageVideoNeedsUpgrade(&library.DouyinVideoInfo{Width: 1920, Height: 1080, FPS: 30}, PlannedNotePage{QualityName: "高清 1080P"}) {
		t.Fatal("notePageVideoNeedsUpgrade must converge once local is 1920x1080")
	}
}

func TestWeiboGIFUpgradeSiteStopErrorPropagatesWithoutSwallowingOrStampingV5(t *testing.T) {
	posterJPG := makeWatermarkTestJPEG(t, 40, 30, color.RGBA{R: 150, G: 80, B: 60, A: 255})
	var return429 atomic.Bool

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if return429.Load() {
			return &http.Response{
				StatusCode: http.StatusTooManyRequests,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("rate limited")),
			}, nil
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(posterJPG)),
			Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
			Body:          io.NopCloser(bytes.NewReader(posterJPG)),
		}, nil
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return rt })
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)

	// 1. Seed a v4 GIF slot saved as static images/01.jpg.
	planV1 := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099100000000013",
		TargetID:     "5099100000000013",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00091013",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "动图升级遇429透传测试",
		Desc:         "动图升级遇429透传测试",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "gif", Width: 40, Height: 30, ImageURLs: []string{"https://wx1.sinaimg.cn/large/gif_429_poster.jpg"}},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	planV1.Pages[0].MediaID = "gif_429_01"
	t1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: planV1.TargetID, Kind: "dynamic", Plan: &planV1})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("seed gif task failed: %+v", ft)
	}
	meta1, _, _ := libStore.GetItem(planV1.ItemKey)
	meta1.CacheStandardVersion = 4
	if _, err := libStore.SaveItemMetadataOnly(meta1.ItemDir, meta1); err != nil {
		t.Fatal(err)
	}

	// 2. Attempt upgrading to .gif while CDN returns 429 -> MUST NOT swallow 429 or stamp v5!
	return429.Store(true)
	planV2 := planV1
	planV2.Pages = []PlannedNotePage{{
		Index:     1,
		Kind:      "gif",
		MediaID:   "gif_429_01",
		Width:     16,
		Height:    16,
		ImageURLs: []string{"https://wx1.sinaimg.cn/large/gif_429_real.gif"},
	}}
	t2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: planV2.TargetID, Kind: "dynamic", Plan: &planV2})
	if err != nil {
		t.Fatal(err)
	}
	ft2 := waitForTaskTerminal(t, mgr, t2.TaskID, 10*time.Second)
	if ft2.Status == "completed" {
		t.Fatalf("429 SiteStopError during GIF upgrade MUST NOT be swallowed as completed: %+v", ft2)
	}
	metaAfter, _, _ := libStore.GetItem(planV1.ItemKey)
	if metaAfter.CacheStandardVersion >= library.WeiboCacheStandardVersion {
		t.Fatalf("429 SiteStopError during GIF upgrade must NOT stamp v5: std=%d", metaAfter.CacheStandardVersion)
	}
	gotLocal, err := os.ReadFile(filepath.Join(metaAfter.ItemDir, "images", "01.jpg"))
	if err != nil || !bytes.Equal(gotLocal, posterJPG) {
		t.Fatalf("local V1 file must remain intact after 429 abort: len=%d err=%v", len(gotLocal), err)
	}
}
