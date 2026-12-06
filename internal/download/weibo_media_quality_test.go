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
	return buildProgressiveMP4WithSpecs(t, w, h, 30, 0)
}

func buildProgressiveMP4WithSpecs(t *testing.T, w, h, fps int, extraMdatBytes int) []byte {
	t.Helper()
	if fps <= 0 {
		fps = 30
	}
	raw := buildProgressiveWithoutElst(t, true, false, extraMdatBytes)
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
			if trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil {
				stbl := trak.Mdia.Minf.Stbl
				if stbl.Stsd != nil {
					for _, ch := range stbl.Stsd.Children {
						if vse, ok := ch.(*mp4.VisualSampleEntryBox); ok {
							vse.Width = uint16(w)
							vse.Height = uint16(h)
						}
					}
				}
				if fps != 30 && trak.Mdia.Mdhd != nil && stbl.Stts != nil && len(stbl.Stts.SampleTimeDelta) > 0 && stbl.Stts.SampleTimeDelta[0] > 0 {
					// Adjust mdhd timescale proportionally so sample timescale/delta reflects target FPS
					// while keeping total track duration unchanged.
					delta := uint64(stbl.Stts.SampleTimeDelta[0])
					oldTimescale := uint64(trak.Mdia.Mdhd.Timescale)
					newTimescale := delta * uint64(fps)
					if oldTimescale > 0 && newTimescale > 0 {
						trak.Mdia.Mdhd.Timescale = uint32(newTimescale)
						trak.Mdia.Mdhd.Duration = trak.Mdia.Mdhd.Duration * newTimescale / oldTimescale
					}
				}
			}
		}
	}
	var out bytes.Buffer
	if err := parsed.Encode(&out); err != nil {
		t.Fatalf("Encode MP4 (%dx%d@%dfps): %v", w, h, fps, err)
	}
	return out.Bytes()
}

func TestWeiboGIFStampsFlagAndFallsBackToGIFVideoURLWithoutConflict(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	mp4_720 := buildProgressiveMP4WithDims(t, 1280, 720)
	mp4_1080 := buildProgressiveMP4WithDims(t, 1920, 1080)
	mp4_1440 := buildProgressiveMP4WithDims(t, 2560, 1440)
	mp4_1440_60 := buildProgressiveMP4WithSpecs(t, 2560, 1440, 60, 0)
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
		case "/v_2k30.mp4":
			body = mp4_1440
		case "/v_2k60.mp4":
			body = mp4_1440_60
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
	t.Parallel()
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

func TestWeiboV6DiskImageDimsAntiLoopMixedCoverAndVideoMetricGuards(t *testing.T) {
	t.Parallel()
	// Synthetic JPEGs representing a 720x1280 degraded preview vs a 1080x1920 full-res photo,
	// plus a 480x853 low-res cover vs a 1080x1920 HD cover.
	// Use compact proportional synthetic images for fast test execution while exercising real DecodeImageDimensions.
	previewJPG := makeWatermarkTestJPEG(t, 720, 1280, color.RGBA{R: 120, G: 100, B: 90, A: 255})
	fullJPG := makeWatermarkTestJPEG(t, 1080, 1920, color.RGBA{R: 40, G: 130, B: 210, A: 255})
	smallCovJPG := makeWatermarkTestJPEG(t, 480, 853, color.RGBA{R: 160, G: 120, B: 40, A: 255})
	hdCovJPG := makeWatermarkTestJPEG(t, 1080, 1920, color.RGBA{R: 60, G: 180, B: 100, A: 255})

	mp4_1080_30_low := buildProgressiveMP4WithSpecs(t, 1920, 1080, 30, 8*1024)
	mp4_1080_30_high := buildProgressiveMP4WithSpecs(t, 1920, 1080, 30, 320*1024)
	mp4_1080_60 := buildProgressiveMP4WithSpecs(t, 1920, 1080, 60, 64*1024)
	mp4_1080_24 := buildProgressiveMP4WithSpecs(t, 1920, 1080, 24, 64*1024)

	var (
		mu          sync.Mutex
		hits        []string
		serveFull   atomic.Bool
		serveBadFPS atomic.Bool
		serveLowBR  atomic.Bool
	)
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		mu.Lock()
		hits = append(hits, r.URL.Path)
		mu.Unlock()

		var body []byte
		ct := "image/jpeg"
		switch r.URL.Path {
		case "/large/wb1_upgrade.jpg":
			if serveFull.Load() {
				body = fullJPG
			} else {
				body = previewJPG
			}
		case "/large/wb1_locked.jpg":
			body = previewJPG
		case "/large/wb3_mix_cover.jpg":
			body = smallCovJPG
		case "/large/wb3_hd_cover.jpg":
			body = hdCovJPG
		case "/wb5_low.mp4":
			ct = "video/mp4"
			body = mp4_1080_30_low
		case "/wb5_high.mp4":
			ct = "video/mp4"
			if serveLowBR.Load() {
				body = mp4_1080_30_low
			} else {
				body = mp4_1080_30_high
			}
		case "/wb5_60.mp4":
			ct = "video/mp4"
			if serveBadFPS.Load() {
				body = mp4_1080_24
			} else {
				body = mp4_1080_60
			}
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader("404"))}, nil
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(body)),
			Header:        http.Header{"Content-Type": []string{ct}},
			Body:          io.NopCloser(bytes.NewReader(body)),
		}, nil
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return rt })
	planner := newFakeWeiboSitePlanner()
	mgr.RegisterSitePlanner(planner)

	// WB-1a: Seed an old v5 item whose disk JPEG is 720x1280 while manifest LIES 1080x1920.
	// v6 MUST NOT short-circuit on lied manifest dims; it MUST upgrade to real 1080x1920!
	wb1Key := "weibo:dynamic:5099600000000001"
	wb1Plan := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      wb1Key,
		TargetID:     "5099600000000001",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00096001",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "虚标尺寸升级回归",
		Desc:         "虚标尺寸升级回归",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "image", Width: 1080, Height: 1920, ImageURLs: []string{"https://wx1.sinaimg.cn/large/wb1_upgrade.jpg"}},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	wb1Plan.Pages[0].MediaID = "wb1_pic_01"
	serveFull.Store(false)
	t1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: wb1Plan.TargetID, Kind: "dynamic", Plan: &wb1Plan})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("seed wb1 failed: %+v", ft)
	}
	metaWB1, _, _ := libStore.GetItem(wb1Key)
	// Confirm cacheWeiboStillImageOpts persisted actual decoded 720x1280 (NOT inflated API 1080x1920)
	// and stamped CheckedWidth=1080, CheckedHeight=1920 for anti-loop!
	if metaWB1.NotePages[0].Width != 720 || metaWB1.NotePages[0].Height != 1280 {
		t.Fatalf("cacheWeiboStillImageOpts must persist actual disk 720x1280, got %dx%d", metaWB1.NotePages[0].Width, metaWB1.NotePages[0].Height)
	}
	if metaWB1.NotePages[0].CheckedWidth != 1080 || metaWB1.NotePages[0].CheckedHeight != 1920 {
		t.Fatalf("expected CheckedWidth=1080 CheckedHeight=1920, got %+v", metaWB1.NotePages[0])
	}
	// Simulate a legacy v5 manifest lying 1080x1920 with CheckedWidth=0 over the 720x1280 file on disk.
	metaWB1.CacheStandardVersion = 5
	metaWB1.Media[0].Width = 1080
	metaWB1.Media[0].Height = 1920
	metaWB1.NotePages[0].Width = 1080
	metaWB1.NotePages[0].Height = 1920
	metaWB1.NotePages[0].CheckedWidth = 0
	metaWB1.NotePages[0].CheckedHeight = 0
	if _, err := libStore.SaveItemMetadataOnly(metaWB1.ItemDir, metaWB1); err != nil {
		t.Fatal(err)
	}

	// Now serve full 1080x1920 JPEG and re-cache -> MUST bypass manifest lie and upgrade!
	serveFull.Store(true)
	t1Up, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: wb1Plan.TargetID, Kind: "dynamic", Source: "queue", Plan: &wb1Plan})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, t1Up.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("wb1 upgrade failed: %+v", ft)
	}
	metaWB1Up, _, _ := libStore.GetItem(wb1Key)
	if metaWB1Up.NotePages[0].Width != 1080 || metaWB1Up.NotePages[0].Height != 1920 || metaWB1Up.NotePages[0].CheckedWidth != 0 {
		t.Fatalf("expected upgraded 1080x1920 with cleared CheckedWidth, got %+v", metaWB1Up.NotePages[0])
	}

	// WB-1b: Locked 720x1280 preview (API claims 1080x1920, CDN keeps serving 720x1280):
	// Pass 1 saves real 720x1280 + CheckedWidth=1080, CheckedHeight=1920.
	// Pass 2 MUST reuse local file with 0 HTTP requests to /large/wb1_locked.jpg!
	lockedKey := "weibo:dynamic:5099600000000002"
	lockedPlan := wb1Plan
	lockedPlan.ItemKey = lockedKey
	lockedPlan.TargetID = "5099600000000002"
	lockedPlan.Pages = []PlannedNotePage{{
		Index:     1,
		Kind:      "image",
		MediaID:   "wb1_locked_01",
		Width:     1080,
		Height:    1920,
		ImageURLs: []string{"https://wx1.sinaimg.cn/large/wb1_locked.jpg"},
	}}
	tLock1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: lockedPlan.TargetID, Kind: "dynamic", Source: "queue", Plan: &lockedPlan})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tLock1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("locked pass 1 failed: %+v", ft)
	}
	mu.Lock()
	hits = nil
	mu.Unlock()
	tLock2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: lockedPlan.TargetID, Kind: "dynamic", Source: "queue", Plan: &lockedPlan})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tLock2.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("locked pass 2 failed: %+v", ft)
	}
	mu.Lock()
	lockedHits := append([]string(nil), hits...)
	mu.Unlock()
	for _, h := range lockedHits {
		if h == "/large/wb1_locked.jpg" {
			t.Fatalf("anti-loop failed: locked 720x1280 image was re-downloaded on pass 2: hits=%v", lockedHits)
		}
	}

	// WB-3: Mixed-post video cover passes 0,0 and persists decoded cover dims (480x853), NOT video dims (1920x1080),
	// and upgrades to HD cover (1080x1920) when < v6!
	mixKey := "weibo:dynamic:5099600000000003"
	mixPlan := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      mixKey,
		TargetID:     "5099600000000003",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00096003",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "混排视频封面尺寸回归",
		Desc:         "混排视频封面尺寸回归",
		Media:        site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	mixPlan.Pages = []PlannedNotePage{{
		Index:       1,
		Kind:        "video",
		MediaID:     "1034:5099600000000003",
		Width:       1920,
		Height:      1080,
		DurationSec: 2,
		QualityName: "1080P",
		Gear:        "mp4_1080p",
		Codec:       "avc",
		ImageURLs:   []string{"https://wx1.sinaimg.cn/large/wb3_mix_cover.jpg"},
		VideoURLs:   []string{"https://f.video.weibocdn.com/wb5_low.mp4"},
	}}
	tMix, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: mixPlan.TargetID, Kind: "dynamic", Plan: &mixPlan})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tMix.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("mixed video failed: %+v", ft)
	}
	metaMix, _, _ := libStore.GetItem(mixKey)
	var mixCov library.MediaFile
	for _, mf := range metaMix.Media {
		if mf.Role == "cover" {
			mixCov = mf
		}
	}
	if mixCov.Width != 480 || mixCov.Height != 853 {
		t.Fatalf("mixed-post video cover must decode actual 480x853 (not video 1920x1080), got %+v", mixCov)
	}
	// Downgrade standard to v5 and supply HD cover URL -> MUST upgrade cover to 1080x1920!
	metaMix.CacheStandardVersion = 5
	if _, err := libStore.SaveItemMetadataOnly(metaMix.ItemDir, metaMix); err != nil {
		t.Fatal(err)
	}
	mixPlanHD := mixPlan
	mixPlanHD.Pages = append([]PlannedNotePage(nil), mixPlan.Pages...)
	mixPlanHD.Pages[0].ImageURLs = []string{"https://wx1.sinaimg.cn/large/wb3_hd_cover.jpg"}
	tMixUp, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: mixPlanHD.TargetID, Kind: "dynamic", Source: "queue", Plan: &mixPlanHD})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tMixUp.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("mixed video cover upgrade failed: %+v", ft)
	}
	metaMixUp, _, _ := libStore.GetItem(mixKey)
	for _, mf := range metaMixUp.Media {
		if mf.Role == "cover" {
			mixCov = mf
		}
	}
	if mixCov.Width != 1080 || mixCov.Height != 1920 {
		t.Fatalf("mixed-post video cover did not upgrade to 1080x1920, got %+v", mixCov)
	}

	// WB-5: Single video persists measured MP4 bitrate, probed FPS, probed codec & HDR DynamicRange;
	// post-download guard rejects FPS downgrade (60->24) and same-res bitrate downgrade;
	// inflated bitrate manifest (meta_br > measured*1.5) upgrades and converges cleanly!
	vidKey := "weibo:dynamic:5099600000000004"
	vidPlan := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      vidKey,
		TargetID:     "5099600000000004",
		Kind:         "single_mp4",
		CanonicalURL: "https://weibo.com/1000000001/O00096004",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "实测码率帧率HDR与防降级回归",
		Desc:         "实测码率帧率HDR与防降级回归",
		DurationSec:  2,
		VideoCodec:   "",
		QualityLabel: "1080P HDR",
		DynamicRange: "HDR10",
		Width:        1920,
		Height:       1080,
		FPS:          60,
		Bitrate:      8000000,
		VideoURLs:    []string{"https://f.video.weibocdn.com/wb5_60.mp4"},
		Media:        site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	vidPlan.MediaID = "1034:5099600000000004"
	serveBadFPS.Store(false)
	tVid, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: vidPlan.TargetID, Kind: "dynamic", Plan: &vidPlan})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tVid.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("wb5 seed failed: %+v", ft)
	}
	metaVid, _, _ := libStore.GetItem(vidKey)
	if metaVid.DouyinVideo == nil || metaVid.DouyinVideo.FPS != 60 || metaVid.DouyinVideo.Codec != "avc" ||
		metaVid.DouyinVideo.DynamicRange != "HDR10" || metaVid.DouyinVideo.Bitrate <= 0 || metaVid.DouyinVideo.Bitrate == 8000000 {
		t.Fatalf("expected measured bitrate, probed 60fps, codec=avc, HDR10, got %+v", metaVid.DouyinVideo)
	}
	if metaVid.DouyinVideo.CheckedBitrate != 8000000 {
		t.Fatalf("expected CheckedBitrate=8000000 when measured < claimed 8Mbps, got %+v", metaVid.DouyinVideo)
	}
	// Anti-loop: auto planUpgradesSingleVideo must converge to false against same 8Mbps claim!
	if planUpgradesSingleVideo(metaVid, vidPlan) {
		t.Fatalf("planUpgradesSingleVideo must converge to false via CheckedBitrate: %+v", metaVid.DouyinVideo)
	}

	// Post-download FPS non-downgrade guard: claim 1080p 120fps, serve 24fps -> MUST reject and keep 60fps!
	badFPSPlan := vidPlan
	badFPSPlan.FPS = 120
	badFPSPlan.Bitrate = 9000000
	serveBadFPS.Store(true)
	tBadFPS, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: badFPSPlan.TargetID, Kind: "dynamic", Source: "queue", Plan: &badFPSPlan})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tBadFPS.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("badFPS task failed: %+v", ft)
	}
	metaAfterBadFPS, _, _ := libStore.GetItem(vidKey)
	if metaAfterBadFPS.DouyinVideo == nil || metaAfterBadFPS.DouyinVideo.FPS != 60 || metaAfterBadFPS.DouyinVideo.CheckedFPS != 120 {
		t.Fatalf("post-download guard must preserve 60fps and stamp CheckedFPS=120, got %+v", metaAfterBadFPS.DouyinVideo)
	}

	// Same-res bitrate upgrade & post-download bitrate non-downgrade guard:
	brKey := "weibo:dynamic:5099600000000005"
	brPlanLow := vidPlan
	brPlanLow.ItemKey = brKey
	brPlanLow.TargetID = "5099600000000005"
	brPlanLow.MediaID = "1034:5099600000000005"
	brPlanLow.QualityName = "1080P"
	brPlanLow.VideoGear = "mp4_1080p"
	brPlanLow.DynamicRange = ""
	brPlanLow.FPS = 30
	brPlanLow.Bitrate = 0
	brPlanLow.VideoURLs = []string{"https://f.video.weibocdn.com/wb5_low.mp4"}
	tBRLow, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: brPlanLow.TargetID, Kind: "dynamic", Plan: &brPlanLow})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tBRLow.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("wb5 low-br seed failed: %+v", ft)
	}
	metaBRLow, _, _ := libStore.GetItem(brKey)
	// Fake an inflated legacy manifest (meta_br = 10x measured) while disk is mp4_1080_30_low:
	// ProbeWeiboLocalVideoInfo must detect true low disk bitrate and allow real high-bitrate upgrade!
	lowDiskBR := metaBRLow.DouyinVideo.Bitrate
	metaBRLow.DouyinVideo.Bitrate = lowDiskBR * 10
	metaBRLow.DouyinVideo.CheckedBitrate = 0
	if _, err := libStore.SaveItemMetadataOnly(metaBRLow.ItemDir, metaBRLow); err != nil {
		t.Fatal(err)
	}
	brPlanHigh := brPlanLow
	brPlanHigh.Bitrate = lowDiskBR * 3
	brPlanHigh.VideoURLs = []string{"https://f.video.weibocdn.com/wb5_high.mp4"}
	if !planUpgradesSingleVideo(metaBRLow, brPlanHigh) {
		t.Fatalf("inflated local manifest (%d vs disk %d) must allow upgrade to %d", metaBRLow.DouyinVideo.Bitrate, lowDiskBR, brPlanHigh.Bitrate)
	}
	serveLowBR.Store(false)
	tBRHigh, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: brPlanHigh.TargetID, Kind: "dynamic", Source: "queue", Plan: &brPlanHigh})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tBRHigh.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("wb5 high-br upgrade failed: %+v", ft)
	}
	metaBRHigh, _, _ := libStore.GetItem(brKey)
	if metaBRHigh.DouyinVideo == nil || metaBRHigh.DouyinVideo.Bitrate <= lowDiskBR*2 {
		t.Fatalf("expected upgraded higher measured bitrate (> %d), got %+v", lowDiskBR*2, metaBRHigh.DouyinVideo)
	}

	// Post-download bitrate non-downgrade guard: claim even higher bitrate, serve low-br MP4 -> MUST keep high-br V1!
	highDiskBR := metaBRHigh.DouyinVideo.Bitrate
	brPlanFake := brPlanHigh
	brPlanFake.Bitrate = highDiskBR * 4
	serveLowBR.Store(true)
	tBRFake, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: brPlanFake.TargetID, Kind: "dynamic", Source: "queue", Plan: &brPlanFake})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tBRFake.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("wb5 fake-br guard task failed: %+v", ft)
	}
	metaAfterBRFake, _, _ := libStore.GetItem(brKey)
	if metaAfterBRFake.DouyinVideo == nil || metaAfterBRFake.DouyinVideo.Bitrate != highDiskBR || metaAfterBRFake.DouyinVideo.CheckedBitrate != brPlanFake.Bitrate {
		t.Fatalf("post-download bitrate guard must preserve %d and stamp CheckedBitrate=%d, got %+v", highDiskBR, brPlanFake.Bitrate, metaAfterBRFake.DouyinVideo)
	}
}

func TestBackfillWeiboNoWMCompanionsCapsAtV3OverUnresolvedV6Defects(t *testing.T) {
	t.Parallel()
	mgr, libStore, _, dbPath, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	cacheDir := filepath.Join(filepath.Dir(dbPath), "cache")
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("404")),
			}, nil
		})
	})

	// Seed a v2 item whose static image on disk is 720x1280 while manifest claims 2048x3640 (WB-1 defect).
	previewJPG := makeWatermarkTestJPEG(t, 720, 1280, color.RGBA{R: 120, G: 110, B: 100, A: 255})
	itemDir := filepath.Join(cacheDir, "weibo", "100001", "posts", "5099600000000099")
	imgDir := filepath.Join(itemDir, "images")
	if err := os.MkdirAll(imgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(imgDir, "01.jpg"), previewJPG, 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err := libStore.SaveItem(itemDir, library.ItemMetadata{
		Site:                 "weibo",
		Kind:                 "dynamic",
		ID:                   "5099600000000099",
		RawID:                "5099600000000099",
		Title:                "虚标图禁止桶B盖v6",
		Text:                 "虚标图禁止桶B盖v6",
		Status:               "complete",
		CacheStandardVersion: 2,
		Author:               library.ItemAuthor{Site: "weibo", UID: "100001", Name: "合成博主"},
		AssetIDs:             []string{"001defectPic"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(previewJPG)), SHA256: sha256HexBytes(previewJPG), Width: 2048, Height: 3640},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", MediaID: "001defectPic", Width: 2048, Height: 3640},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := mgr.BackfillWeiboNoWMCompanions(context.Background(), saved.ItemKey, site.WeiboMediaTransport("Mozilla/5.0 Test", false), nil, nil)
	if err != nil {
		t.Fatalf("BackfillWeiboNoWMCompanions: %v", err)
	}
	if res.Item.CacheStandardVersion != library.WeiboNoWMStandardVersion {
		t.Fatalf("Bucket B must cap CacheStandardVersion at v3 (%d) over inflated/720px static image, got %d", library.WeiboNoWMStandardVersion, res.Item.CacheStandardVersion)
	}
	if res.Item.WeiboNoWMState != library.WeiboNoWMStateChecked {
		t.Fatalf("Bucket B must mark WeiboNoWMState=checked after evaluating all static slots, got %q", res.Item.WeiboNoWMState)
	}
}

func TestWeiboNoWMStateDecoupledStampingAndV6PendingFastCDNBackfill(t *testing.T) {
	t.Parallel()
	fullJPG := makeWatermarkTestJPEG(t, 1200, 1600, color.RGBA{R: 50, G: 120, B: 200, A: 255})
	nowmJPG := makeWatermarkTestJPEG(t, 1200, 1600, color.RGBA{R: 70, G: 180, B: 90, A: 255})
	vidMP4 := buildProgressiveMP4WithSpecs(t, 1280, 720, 30, 16*1024)

	mgr, libStore, _, dbPath, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	cacheDir := filepath.Join(filepath.Dir(dbPath), "cache")
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch {
			case strings.Contains(req.URL.Path, "/oslarge/nowm_ok_pic.jpg"):
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(nowmJPG)),
					Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
					Body:          io.NopCloser(bytes.NewReader(nowmJPG)),
				}, nil
			case strings.Contains(req.URL.Path, "/oslarge/"):
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("404")),
				}, nil
			case strings.Contains(req.URL.Path, "/large/"):
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(fullJPG)),
					Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
					Body:          io.NopCloser(bytes.NewReader(fullJPG)),
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("404"))}, nil
			}
		})
	})

	// 1. Fresh static-image post cached with WatermarkFreeURL=="" (removeWM=false):
	//    stamps CacheStandardVersion=v6 AND WeiboNoWMState="pending".
	planOff := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099800000000011",
		TargetID:     "5099800000000011",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00098011",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "关闭无水印首次缓存",
		Desc:         "关闭无水印首次缓存",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "image", Width: 1200, Height: 1600, ImageURLs: []string{"https://wx1.sinaimg.cn/large/nowm_ok_pic.jpg"}},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	planOff.Pages[0].MediaID = "nowm_ok_pic"
	t1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: planOff.TargetID, Kind: "dynamic", Plan: &planOff})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("planOff task failed: %+v", ft)
	}
	gotOff, ok, _ := libStore.GetItem(planOff.ItemKey)
	if !ok || gotOff.CacheStandardVersion != library.WeiboCacheStandardVersion || gotOff.WeiboNoWMState != library.WeiboNoWMStatePending {
		t.Fatalf("removeWM=false static post must stamp v6 + pending, got std=%d state=%q", gotOff.CacheStandardVersion, gotOff.WeiboNoWMState)
	}
	if !library.WeiboNeedsNoWMBackfill(gotOff, true) {
		t.Fatal("v6 + pending post must satisfy WeiboNeedsNoWMBackfill(..., true)")
	}

	// 2. BackfillWeiboNoWMCompanions on that v6+pending post downloads NN_nowm, transitions to "checked", preserves v6.
	resOK, err := mgr.BackfillWeiboNoWMCompanions(context.Background(), gotOff.ItemKey, site.WeiboMediaTransport("Mozilla/5.0 Test", false), nil, nil)
	if err != nil {
		t.Fatalf("BackfillWeiboNoWMCompanions(v6+pending 200): %v", err)
	}
	if resOK.AddedCompanions != 1 || !resOK.StampedStandard ||
		resOK.Item.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		resOK.Item.WeiboNoWMState != library.WeiboNoWMStateChecked ||
		resOK.Item.NotePages[0].NoWatermark == "" {
		t.Fatalf("v6+pending 200 backfill mismatch: res=%+v item=%+v", resOK, resOK.Item)
	}
	if library.WeiboNeedsNoWMBackfill(resOK.Item, true) {
		t.Fatal("v6+checked post must not need NoWM backfill again")
	}

	// 3. BackfillWeiboNoWMCompanions on a v6+pending mixed post (static image + video) whose /oslarge/ is 404:
	//    must NOT skip due to std==v6 and must NOT downgrade v6 to v3; marks WeiboNoWMState="checked" and converges!
	mixDir := filepath.Join(cacheDir, "weibo", "100001", "posts", "5099800000000012")
	if err := os.MkdirAll(filepath.Join(mixDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mixDir, "images", "01.jpg"), fullJPG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mixDir, "images", "02.mp4"), vidMP4, 0o600); err != nil {
		t.Fatal(err)
	}
	savedMix, err := libStore.SaveItem(mixDir, library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "5099800000000012", RawID: "5099800000000012",
		Title: "混排v6待补无水印404", Text: "混排v6待补无水印404", Status: "complete",
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		WeiboNoWMState:       library.WeiboNoWMStatePending,
		Author:               library.ItemAuthor{Site: "weibo", UID: "100001", Name: "合成博主"},
		AssetIDs:             []string{"nowm_404_mix", "1034:5099800000000012"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(fullJPG)), SHA256: sha256HexBytes(fullJPG), Width: 1200, Height: 1600},
			{Role: "video", Path: "images/02.mp4", Bytes: int64(len(vidMP4)), SHA256: sha256HexBytes(vidMP4), Width: 1280, Height: 720, Duration: 2},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", MediaID: "nowm_404_mix", Width: 1200, Height: 1600},
			{Index: 2, Kind: "video", Video: "images/02.mp4", MediaID: "1034:5099800000000012", Width: 1280, Height: 720, Duration: 2},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	res404, err := mgr.BackfillWeiboNoWMCompanions(context.Background(), savedMix.ItemKey, site.WeiboMediaTransport("Mozilla/5.0 Test", false), nil, nil)
	if err != nil {
		t.Fatalf("BackfillWeiboNoWMCompanions(v6+pending 404): %v", err)
	}
	if res404.AddedCompanions != 0 || !res404.StampedStandard ||
		res404.Item.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		res404.Item.WeiboNoWMState != library.WeiboNoWMStateChecked {
		t.Fatalf("v6+pending 404 backfill must preserve v6 and mark checked, got res=%+v std=%d state=%q",
			res404, res404.Item.CacheStandardVersion, res404.Item.WeiboNoWMState)
	}
	reloadedMix, _, _ := libStore.GetItem(savedMix.ItemKey)
	if reloadedMix.WeiboNoWMState != library.WeiboNoWMStateChecked || reloadedMix.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("v6+pending 404 transition was not persisted to disk/index: std=%d state=%q", reloadedMix.CacheStandardVersion, reloadedMix.WeiboNoWMState)
	}
	if library.WeiboNeedsNoWMBackfill(reloadedMix, true) {
		t.Fatal("v6+checked after 404 must converge to WeiboNeedsNoWMBackfill=false")
	}

	// 4. Legacy v5 (WeiboNoWMState=="", prior 404) upgraded while removeWM=false preserves "checked" (never flips to "pending").
	legDir := filepath.Join(cacheDir, "weibo", "100001", "posts", "5099800000000013")
	if err := os.MkdirAll(filepath.Join(legDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	lowJPG := makeWatermarkTestJPEG(t, 720, 960, color.RGBA{R: 90, G: 90, B: 90, A: 255})
	if err := os.WriteFile(filepath.Join(legDir, "images", "01.jpg"), lowJPG, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(legDir, library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "5099800000000013", RawID: "5099800000000013",
		Title: "旧v5静图404兼容", Text: "旧v5静图404兼容", Status: "complete",
		CacheStandardVersion: 5,
		WeiboNoWMState:       "",
		Author:               library.ItemAuthor{Site: "weibo", UID: "100001", Name: "合成博主"},
		AssetIDs:             []string{"legacy_v5_404"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(lowJPG)), SHA256: sha256HexBytes(lowJPG), Width: 720, Height: 960},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", MediaID: "legacy_v5_404", Width: 720, Height: 960},
		},
	}); err != nil {
		t.Fatal(err)
	}
	legUpgradePlan := planOff
	legUpgradePlan.ItemKey = "weibo:dynamic:5099800000000013"
	legUpgradePlan.TargetID = "5099800000000013"
	legUpgradePlan.Title = "旧v5静图404兼容"
	legUpgradePlan.Desc = "旧v5静图404兼容"
	legUpgradePlan.Pages = []PlannedNotePage{{
		Index:     1,
		Kind:      "image",
		MediaID:   "legacy_v5_404",
		Width:     1200,
		Height:    1600,
		ImageURLs: []string{"https://wx1.sinaimg.cn/large/legacy_v5_404.jpg"},
	}}
	tLeg, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: legUpgradePlan.TargetID, Kind: "dynamic", Source: "queue", Plan: &legUpgradePlan})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tLeg.TaskID, 10*time.Second); ft.Status != "completed" {
		t.Fatalf("legacy v5 upgrade failed: %+v", ft)
	}
	gotLeg, _, _ := libStore.GetItem(legUpgradePlan.ItemKey)
	if gotLeg.CacheStandardVersion != library.WeiboCacheStandardVersion || gotLeg.WeiboNoWMState != library.WeiboNoWMStateChecked ||
		gotLeg.NotePages[0].Width != 1200 || gotLeg.NotePages[0].Height != 1600 {
		t.Fatalf("legacy v5 upgrade under removeWM=false must upgrade image and preserve checked, got std=%d state=%q pages=%+v",
			gotLeg.CacheStandardVersion, gotLeg.WeiboNoWMState, gotLeg.NotePages)
	}
}

func TestWeiboNoWMPartialStubsNeverFabricateCheckedState(t *testing.T) {
	t.Parallel()
	fullJPG := makeWatermarkTestJPEG(t, 1080, 1440, color.RGBA{R: 60, G: 130, B: 210, A: 255})
	nowmJPG := makeWatermarkTestJPEG(t, 1080, 1440, color.RGBA{R: 90, G: 190, B: 100, A: 255})
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)

	mgr, libStore, _, dbPath, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 2)
	cacheDir := filepath.Join(filepath.Dir(dbPath), "cache")
	mgr.SetImageCDNFallbackProviders(nil)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			p := req.URL.Path
			switch {
			case strings.Contains(p, "transient_503"):
				return &http.Response{
					StatusCode: http.StatusServiceUnavailable,
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("503")),
				}, nil
			case strings.Contains(p, "dead_placeholder"):
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(placeholderGIF)),
					Header:        http.Header{"Content-Type": []string{"image/gif"}},
					Body:          io.NopCloser(bytes.NewReader(placeholderGIF)),
				}, nil
			case strings.Contains(p, "/oslarge/"):
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("404")),
				}, nil
			case strings.Contains(p, "/large/"):
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(fullJPG)),
					Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
					Body:          io.NopCloser(bytes.NewReader(fullJPG)),
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("404"))}, nil
			}
		})
	})

	// A. removeWM=false: sole planned static image returns 503 -> 0-image partial stub MUST keep WeiboNoWMState == ""
	// (never fabricate "checked", so multi-node MergeItemMetadata with a complete "pending" node preserves "pending").
	planA := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099800000000021",
		TargetID:     "5099800000000021",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00098021",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "单图瞬时失败残缺桩",
		Desc:         "单图瞬时失败残缺桩",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/transient_503_a.jpg"}},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	planA.Pages[0].MediaID = "transient_503_a"
	tA, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: planA.TargetID, Kind: "dynamic", Plan: &planA})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tA.TaskID, 10*time.Second); ft.Status != "partial" {
		t.Fatalf("Subcase A expected partial task, got %+v", ft)
	}
	gotA, ok, _ := libStore.GetItem(planA.ItemKey)
	if !ok || gotA.Status != "partial" || gotA.WeiboNoWMState != "" || gotA.CacheStandardVersion >= library.WeiboCacheStandardVersion {
		t.Fatalf("Subcase A 0-image partial stub must stay state=\"\" and <v6, got status=%q std=%d state=%q pages=%+v",
			gotA.Status, gotA.CacheStandardVersion, gotA.WeiboNoWMState, gotA.NotePages)
	}
	peerPending := gotA
	peerPending.Status = "complete"
	peerPending.Missing = nil
	peerPending.CacheStandardVersion = library.WeiboCacheStandardVersion
	peerPending.WeiboNoWMState = library.WeiboNoWMStatePending
	peerPending.NotePages = []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", MediaID: "transient_503_a", Width: 1080, Height: 1440}}
	mergedA, _ := library.MergeItemMetadata(gotA, peerPending, library.MergeKeepLocal, nil)
	if mergedA.WeiboNoWMState != library.WeiboNoWMStatePending {
		t.Fatalf("Subcase A merging partial stub with complete pending peer must yield pending, got %q", mergedA.WeiboNoWMState)
	}

	// B. removeWM=false: 2-page post where page 1 already has NoWM companion on disk and page 2 transiently fails (503).
	// Even though missingSlots==0 on disk, post is partial with a transient static-page failure -> WeiboNoWMState MUST stay "".
	dirB := filepath.Join(cacheDir, "weibo", "100001", "posts", "5099800000000022")
	if err := os.MkdirAll(filepath.Join(dirB, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "images", "01.jpg"), fullJPG, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirB, "images", "01_nowm.jpg"), nowmJPG, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(dirB, library.ItemMetadata{
		Site: "weibo", Kind: "dynamic", ID: "5099800000000022", RawID: "5099800000000022",
		Title: "双图局部瞬时失败", Text: "双图局部瞬时失败", Status: "partial",
		CacheStandardVersion: 2,
		Author:               library.ItemAuthor{Site: "weibo", UID: "100001", Name: "合成博主"},
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(fullJPG)), SHA256: sha256HexBytes(fullJPG), Width: 1080, Height: 1440},
			{Role: "image_nowm", Path: "images/01_nowm.jpg", Bytes: int64(len(nowmJPG)), SHA256: sha256HexBytes(nowmJPG), Width: 1080, Height: 1440},
		},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", NoWatermark: "images/01_nowm.jpg", MediaID: "ok_page_01", Width: 1080, Height: 1440},
		},
		Missing: []library.MissingRecord{{Item: "page_02", Reason: "第 02 张图片下载失败"}},
	}); err != nil {
		t.Fatal(err)
	}
	planB := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099800000000022",
		TargetID:     "5099800000000022",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00098022",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "双图局部瞬时失败",
		Desc:         "双图局部瞬时失败",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/ok_page_01.jpg"}},
			{Index: 2, MediaRole: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/transient_503_b2.jpg"}},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	planB.Pages[0].MediaID = "ok_page_01"
	planB.Pages[1].MediaID = "transient_503_b2"
	tB, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: planB.TargetID, Kind: "dynamic", Source: "queue", Plan: &planB})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tB.TaskID, 10*time.Second); ft.Status != "partial" {
		t.Fatalf("Subcase B expected partial task, got %+v", ft)
	}
	gotB, _, _ := libStore.GetItem(planB.ItemKey)
	if gotB.Status != "partial" || gotB.WeiboNoWMState != "" {
		t.Fatalf("Subcase B partial post with transient page_02 failure must keep WeiboNoWMState=\"\", got status=%q state=%q",
			gotB.Status, gotB.WeiboNoWMState)
	}

	// C. removeWM=true (ranNoWM): page 1 succeeds (/oslarge/ 404), page 2 fails transiently (503) -> WeiboNoWMState MUST stay "".
	planC := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099800000000023",
		TargetID:     "5099800000000023",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00098023",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "开启无水印部分瞬时失败",
		Desc:         "开启无水印部分瞬时失败",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/ok_page_c1.jpg"}, WatermarkFreeURL: "https://wx1.sinaimg.cn/oslarge/ok_page_c1.jpg"},
			{Index: 2, MediaRole: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/transient_503_c2.jpg"}, WatermarkFreeURL: "https://wx1.sinaimg.cn/oslarge/transient_503_c2.jpg"},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	planC.Pages[0].MediaID = "ok_page_c1"
	planC.Pages[1].MediaID = "transient_503_c2"
	tC, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: planC.TargetID, Kind: "dynamic", Plan: &planC})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tC.TaskID, 10*time.Second); ft.Status != "partial" {
		t.Fatalf("Subcase C expected partial task, got %+v", ft)
	}
	gotC, _, _ := libStore.GetItem(planC.ItemKey)
	if gotC.Status != "partial" || gotC.WeiboNoWMState != "" {
		t.Fatalf("Subcase C ranNoWM partial post with transient page_02 failure must keep WeiboNoWMState=\"\", got status=%q state=%q",
			gotC.Status, gotC.WeiboNoWMState)
	}

	// D. removeWM=true (ranNoWM): page 1 succeeds (/oslarge/ 404), page 2 hits permanent unavailable placeholder GIF ->
	// all non-dead static pages were evaluated, so WeiboNoWMState MUST become "checked" (no retry loop on page 1).
	planD := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:5099800000000024",
		TargetID:     "5099800000000024",
		Kind:         "image_note",
		CanonicalURL: "https://weibo.com/1000000001/O00098024",
		AuthorUID:    "1000000001",
		AuthorName:   "合成博主",
		Title:        "开启无水印部分永久失效图",
		Desc:         "开启无水印部分永久失效图",
		Images: []site.MediaImageAsset{
			{Index: 1, MediaRole: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/ok_page_d1.jpg"}, WatermarkFreeURL: "https://wx1.sinaimg.cn/oslarge/ok_page_d1.jpg"},
			{Index: 2, MediaRole: "image", Width: 1080, Height: 1440, ImageURLs: []string{"https://wx1.sinaimg.cn/large/dead_placeholder_d2.jpg"}, WatermarkFreeURL: "https://wx1.sinaimg.cn/oslarge/dead_placeholder_d2.jpg"},
		},
		Media: site.WeiboMediaTransport("Mozilla/5.0 Test", false),
	})
	planD.Pages[0].MediaID = "ok_page_d1"
	planD.Pages[1].MediaID = "dead_placeholder_d2"
	tD, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: planD.TargetID, Kind: "dynamic", Plan: &planD})
	if err != nil {
		t.Fatal(err)
	}
	if ft := waitForTaskTerminal(t, mgr, tD.TaskID, 10*time.Second); ft.Status != "partial" {
		t.Fatalf("Subcase D expected partial task, got %+v", ft)
	}
	gotD, _, _ := libStore.GetItem(planD.ItemKey)
	if gotD.Status != "partial" || gotD.WeiboNoWMState != library.WeiboNoWMStateChecked {
		t.Fatalf("Subcase D ranNoWM partial post with only permanent dead page_02 must mark checked, got status=%q state=%q missing=%+v",
			gotD.Status, gotD.WeiboNoWMState, gotD.Missing)
	}
	if library.WeiboNeedsNoWMBackfill(gotD, true) {
		t.Fatalf("Subcase D checked partial post must not loop in WeiboNeedsNoWMBackfill: %+v", gotD)
	}
}
