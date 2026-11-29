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

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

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
