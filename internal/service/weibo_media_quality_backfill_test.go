package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/subscription"
)

func TestWeiboStandaloneVideoPlanMirrorContractAndQualityInspection(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	// 1. buildWeiboWorkPlanFromStandaloneVideo puts ONLY selected stream URL into VideoURLs.
	vr := &weibo.VideoPageResult{
		ObjectID:     "1034:5099200000000001",
		Title:        "独立视频镜像契约",
		CanonicalURL: "https://weibo.com/tv/show/1034:5099200000000001",
		Video: &weibo.VideoAsset{
			ObjectID:    "1034:5099200000000001",
			DurationSec: 20,
			Selected: &weibo.VideoStream{
				Label:        "mp4_2k",
				QualityLabel: "2K",
				ShortEdge:    1440,
				Width:        2560,
				Height:       1440,
				FPS:          60,
				Bitrate:      6000000,
				Codec:        "avc",
				URL:          "https://f.video.weibocdn.com/only_2k.mp4",
			},
			Streams: []weibo.VideoStream{
				{Label: "mp4_2k", ShortEdge: 1440, URL: "https://f.video.weibocdn.com/only_2k.mp4"},
				{Label: "mp4_1080p", ShortEdge: 1080, URL: "https://f.video.weibocdn.com/lower_1080.mp4"},
				{Label: "mp4_720p", ShortEdge: 720, URL: "https://f.video.weibocdn.com/lower_720.mp4"},
			},
		},
	}
	plan, err := b.buildWeiboWorkPlanFromStandaloneVideo(vr)
	if err != nil {
		t.Fatalf("buildWeiboWorkPlanFromStandaloneVideo: %v", err)
	}
	if len(plan.VideoURLs) != 1 || plan.VideoURLs[0] != "https://f.video.weibocdn.com/only_2k.mp4" {
		t.Fatalf("standalone VideoURLs leaked lower-tier streams: %v", plan.VideoURLs)
	}

	// 2. Single video inspection: FPS upgrade (1080p30 -> 1080p60), bitrate upgrade, ultrawide no-loop.
	vidDir := filepath.Join(b.lib.CacheDir(), "weibo", "100001", "posts", "5099200000000002")
	vidMF := writeVerifiedLocalFile(t, vidDir, "video.mp4", []byte("SYNTH_MP4"), "video", 1920, 1080, 20)
	localVid, err := b.lib.SaveItem(vidDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:5099200000000002", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "视频升级检测", Text: "视频升级检测", CacheStandardVersion: 4, Duration: 20,
		Author: library.ItemAuthor{Site: "weibo", UID: "100001", Name: "合成博主"},
		Media:  []library.MediaFile{vidMF},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "1034:5099200000000002", File: "video.mp4",
			Width: 1920, Height: 1080, FPS: 30, Bitrate: 2500000,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	makeRemoteVidPost := func(w, h, shortEdge, fps int, bitrate int64) weibo.Post {
		return weibo.Post{
			Mid: "5099200000000002", Text: "视频升级检测",
			Author: weibo.AuthorSummary{UID: "100001", ScreenName: "合成博主"},
			Video: &weibo.VideoAsset{
				ObjectID: "1034:5099200000000002", DurationSec: 20,
				Selected: &weibo.VideoStream{
					ShortEdge: shortEdge, Width: w, Height: h, FPS: fps, Bitrate: bitrate,
					URL: "https://f.video.weibocdn.com/remote.mp4",
				},
			},
		}
	}
	// Higher FPS -> inspectEnqueue!
	if dec := b.inspectWeiboCachedPostDeferred(makeRemoteVidPost(1920, 1080, 1080, 60, 2400000), localVid, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("expected inspectEnqueue for 1080p30 -> 1080p60 FPS upgrade, got %+v", dec)
	}
	// Same resolution & FPS, higher bitrate -> inspectEnqueue!
	if dec := b.inspectWeiboCachedPostDeferred(makeRemoteVidPost(1920, 1080, 1080, 30, 4200000), localVid, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("expected inspectEnqueue for same-res bitrate upgrade, got %+v", dec)
	}
	// Ultrawide 1920x816 matching local 1920x816 must NOT loop!
	ultraLocal := localVid
	ultraLocal.CacheStandardVersion = library.WeiboCacheStandardVersion
	ultraLocal.DouyinVideo = &library.DouyinVideoInfo{
		MediaID: "1034:5099200000000002", File: "video.mp4",
		Width: 1920, Height: 816, FPS: 30, Bitrate: 2500000,
	}
	if dec := b.inspectWeiboCachedPostDeferred(makeRemoteVidPost(1920, 816, 1080, 30, 2500000), ultraLocal, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("ultrawide 1920x816 same stream must be inspectSkipNoOp, got %+v", dec)
	}

	// 3. GIF missing GIF:true on valid .gif -> Tier-0 repairs GIF:true + stamps v5 with 0 re-download!
	gifDir := filepath.Join(b.lib.CacheDir(), "weibo", "100001", "posts", "5099200000000003")
	gifMF := writeVerifiedLocalFile(t, gifDir, "images/01.gif", []byte("GIF89a123456"), "image", 32, 32, 0)
	localGIF, err := b.lib.SaveItem(gifDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:5099200000000003", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "旧动图缺标记", Text: "旧动图缺标记", CacheStandardVersion: 4,
		Author:    library.ItemAuthor{Site: "weibo", UID: "100001", Name: "合成博主"},
		Media:     []library.MediaFile{gifMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "gif03", Image: "images/01.gif", GIF: false}},
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteGIF := weibo.Post{
		Mid: "5099200000000003", Text: "旧动图缺标记",
		Author: weibo.AuthorSummary{UID: "100001", ScreenName: "合成博主"},
		Images: []weibo.ImageAsset{{Index: 1, PicID: "gif03", Kind: weibo.MediaKindGIF, URL: "https://wx1.sinaimg.cn/large/gif03.gif"}},
	}
	decGIF := b.inspectWeiboCachedPostDeferred(remoteGIF, localGIF, QueueOriginFullCache)
	if decGIF.action != inspectSkipNoOp || decGIF.postInspect == nil {
		t.Fatalf("valid .gif missing GIF:true should repair via Tier-0 postInspect, got %+v", decGIF)
	}
	decGIF.postInspect()
	afterGIF, _, _ := b.lib.GetItem(localGIF.ItemKey)
	if afterGIF.CacheStandardVersion != library.WeiboCacheStandardVersion || !afterGIF.NotePages[0].GIF || !afterGIF.Media[0].GIF {
		t.Fatalf("Tier-0 did not repair GIF:true and stamp v5: %+v", afterGIF)
	}

	// 4. Non-.gif GIF slot -> inspectEnqueue when remote offers .gif or GIFVideoURL!
	badGIF := localGIF
	badGIF.NotePages = []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "gif03", Image: "images/01.jpg", GIF: true}}
	if dec := b.inspectWeiboCachedPostDeferred(remoteGIF, badGIF, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("non-.gif GIF slot must trigger inspectEnqueue, got %+v", dec)
	}

	// 5. Safe superset enrichment for newly extracted InlinePicURL on v4 post -> inspectEnqueue (zero ConflictReasonMedia).
	jpg := makeServiceTestJPEG(t, 48, 36, color.RGBA{R: 60, G: 120, B: 180, A: 255})
	v4Img := seedWeiboStaticItemForBackfill(t, b, "100001", "5099200000000004", "pic04a", jpg, 4, nil, "正文含行内图 查看图片", nil, nil)
	remoteSuperset := weibo.Post{
		Mid: "5099200000000004", Text: "正文含行内图 查看图片",
		Author: weibo.AuthorSummary{UID: "100001", ScreenName: "合成博主"},
		Images: []weibo.ImageAsset{
			{Index: 1, PicID: "pic04a", Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic04a.jpg", Width: 48, Height: 36},
			{Index: 2, PicID: "pic04_inline", Kind: weibo.MediaKindImage, URL: "https://wx2.sinaimg.cn/large/pic04_inline.jpg", Width: 80, Height: 60},
		},
	}
	if dec := b.inspectWeiboCachedPostDeferred(remoteSuperset, v4Img, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("v4 InlinePicURL superset enrichment must trigger inspectEnqueue (not conflict), got %+v", dec)
	}
}

func TestWeiboQualityBackfillSummaryAndTierC2UpgradeToV5(t *testing.T) {
	t.Parallel()
	const (
		uidSub = "100099"
		midVid = "5099300000000001"
		midGIF = "5099300000000002"
		midCov = "5099300000000003"
		midInl = "5099300000000004"
	)

	smallJPG := makeServiceTestJPEG(t, 40, 30, color.RGBA{R: 120, G: 120, B: 120, A: 255})
	largeJPG := makeServiceTestJPEG(t, 120, 90, color.RGBA{R: 40, G: 190, B: 100, A: 255})

	mVid, _ := weibo.MidToMblogID(midVid)
	mGIF, _ := weibo.MidToMblogID(midGIF)
	mCov, _ := weibo.MidToMblogID(midCov)
	mInl, _ := weibo.MidToMblogID(midInl)

	var showCalls atomic.Int32
	wbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"screen_name":"测试账号"}}`))
		case "/ajax/profile/info":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"user":{"idstr":"100000","screen_name":"测试账号","statuses_count":10}}}`))
		case "/ajax/statuses/show":
			showCalls.Add(1)
			id := r.URL.Query().Get("id")
			switch id {
			case midVid, mVid:
				// Same video quality -> Tier-0 stamps v5 (no media download needed).
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1, "idstr": %q, "mblogid": %q, "text_raw": "已订阅原创视频",
					"user": {"idstr": %q, "screen_name": "订阅博主"},
					"page_info": {
						"object_type": "video", "object_id": "1034:%s",
						"media_info": {
							"duration": 15,
							"playback_list": [
								{"meta": {"label": "mp4_1080p", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/same_1080.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 30, "bitrate": 2500000, "video_codecs": "avc1.640028"}}
							]
						}
					}
				}`, midVid, mVid, uidSub, midVid)))
			case midGIF, mGIF:
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1, "idstr": %q, "mblogid": %q, "text_raw": "已订阅旧动图",
					"user": {"idstr": %q, "screen_name": "订阅博主"},
					"pic_ids": ["gif9302"],
					"pic_infos": {"gif9302": {"pic_id": "gif9302", "type": "gif", "largest": {"url": "https://wx1.sinaimg.cn/large/gif9302.gif", "width": 32, "height": 32}}}
				}`, midGIF, mGIF, uidSub)))
			case midCov, mCov:
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1, "idstr": %q, "mblogid": %q, "text_raw": "文章卡片封面升级",
					"user": {"idstr": %q, "screen_name": "订阅博主"},
					"page_info": {
						"object_type": "article", "page_title": "合成文章",
						"page_url": "https://weibo.com/ttarticle/p/show?id=2309400000000093",
						"page_pic": {"url": "https://wx1.sinaimg.cn/bmiddle/card9303.jpg"}
					}
				}`, midCov, mCov, uidSub)))
			case midInl, mInl:
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1, "idstr": %q, "mblogid": %q, "text_raw": "纯文含行内图 查看图片 http://t.cn/A6INL9304",
					"user": {"idstr": %q, "screen_name": "订阅博主"},
					"url_struct": [
						{
							"short_url": "http://t.cn/A6INL9304",
							"url_title": "查看图片",
							"pic_infos": {
								"inl9304": {"pic_id": "inl9304", "type": "pic", "largest": {"url": "https://wx2.sinaimg.cn/large/inl9304.jpg", "width": 120, "height": 90}}
							}
						}
					]
				}`, midInl, mInl, uidSub)))
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer wbSrv.Close()

	cdnRT := serviceRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.Contains(r.URL.Path, "/large/card9303.jpg"), strings.Contains(r.URL.Path, "/large/inl9304.jpg"):
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(largeJPG)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(bytes.NewReader(largeJPG)),
			}, nil
		case strings.Contains(r.URL.Path, "/oslarge/inl9304.jpg"):
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("404")),
			}, nil
		default:
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Header:     http.Header{"Content-Type": []string{"text/plain"}},
				Body:       io.NopCloser(strings.NewReader("404")),
			}, nil
		}
	})

	biliSrv := newTestBiliServer(t)
	defer biliSrv.Close()

	tmp := t.TempDir()
	loc, err := appdirs.ResolveWithOptions(appdirs.Options{
		Channel:   "dev",
		ForceMode: "portable",
		DataDir:   filepath.Join(tmp, "data"),
		CacheDir:  filepath.Join(tmp, "cache"),
	})
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeQueueClock(time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC))
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(n int) int { return n / 2 },
		CacheQueuePacing: &CacheQueuePacing{
			ItemMinDelay: 5 * time.Second, ItemMaxDelay: 5 * time.Second,
			FastCDNMinDelay: 2 * time.Second, FastCDNMaxDelay: 2 * time.Second,
			LongRestMinItems: 10, LongRestMaxItems: 10,
			LongRestMinDelay: time.Minute, LongRestMaxDelay: time.Minute,
			BackoffCoolMinDelay: time.Minute, BackoffCoolMaxDelay: time.Minute,
		},
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints:      bilibili.Endpoints{APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL, SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL},
			PacingInterval: time.Millisecond,
			AllowLocalhost: true,
		},
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:  wbSrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo:  wbSrv.URL + "/ajax/profile/info",
				StatusesShow: wbSrv.URL + "/ajax/statuses/show",
			},
			MinInterval:    -1,
			JitterMax:      -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return cdnRT })

	ctx := context.Background()
	if _, err := b.LoginWithCookie(ctx, "weibo", "SUB=SYNTH_SUB_Q5; SUBP=SYNTH_SUBP_Q5", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.subs.Create("订阅博主", "", []subscription.AccountRef{{Site: "weibo", UID: uidSub, Name: "订阅博主"}}, subscription.SubRules{}); err != nil {
		t.Fatal(err)
	}

	// Seed 4 subscribed non-forward v4 items covering all WeiboQualityItems categories:
	// 1. Subscribed non-forward v4 video post.
	vidDir := filepath.Join(b.lib.CacheDir(), "weibo", uidSub, "posts", midVid)
	vidMF := writeVerifiedLocalFile(t, vidDir, "video.mp4", []byte("SYNTH_MP4"), "video", 1920, 1080, 15)
	if _, err := b.lib.SaveItem(vidDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midVid, RawID: midVid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "已订阅原创视频", Text: "已订阅原创视频", PubTs: 1700000001, Duration: 15, CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "weibo", UID: uidSub, Name: "订阅博主"},
		Media:  []library.MediaFile{vidMF},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "1034:" + midVid, File: "video.mp4", Width: 1920, Height: 1080, FPS: 30, Bitrate: 2500000,
		},
	}); err != nil {
		t.Fatal(err)
	}

	// 2. Subscribed non-forward v4 GIF post missing GIF:true.
	gifDir := filepath.Join(b.lib.CacheDir(), "weibo", uidSub, "posts", midGIF)
	gifMF := writeVerifiedLocalFile(t, gifDir, "images/01.gif", []byte("GIF89a123456"), "image", 32, 32, 0)
	if _, err := b.lib.SaveItem(gifDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midGIF, RawID: midGIF, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "已订阅旧动图", Text: "已订阅旧动图", PubTs: 1700000002, CacheStandardVersion: 4,
		Author:    library.ItemAuthor{Site: "weibo", UID: uidSub, Name: "订阅博主"},
		Media:     []library.MediaFile{gifMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "gif9302", Image: "images/01.gif", GIF: false}},
	}); err != nil {
		t.Fatal(err)
	}

	// 3. Subscribed non-forward v4 card cover post (small 40x30 -> upgrades to 120x90).
	covDir := filepath.Join(b.lib.CacheDir(), "weibo", uidSub, "posts", midCov)
	covMF := writeVerifiedLocalFile(t, covDir, "cover.jpg", smallJPG, "cover", 40, 30, 0)
	if _, err := b.lib.SaveItem(covDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midCov, RawID: midCov, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "文章卡片封面升级", Text: "文章卡片封面升级", PubTs: 1700000003, CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "weibo", UID: uidSub, Name: "订阅博主"},
		Card:   &library.ItemRichCard{Kind: "article", Label: "头条文章", Title: "合成文章"},
		Media:  []library.MediaFile{covMF},
	}); err != nil {
		t.Fatal(err)
	}

	// 4. Subscribed non-forward v4 text post with "查看图片" inline-pic candidate -> safe superset enriches without conflict!
	inlDir := filepath.Join(b.lib.CacheDir(), "weibo", uidSub, "posts", midInl)
	if err := os.MkdirAll(inlDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := b.lib.SaveItem(inlDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midInl, RawID: midInl, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "纯文含行内图 查看图片", Text: "纯文含行内图 查看图片", PubTs: 1700000004, CacheStandardVersion: 4,
		Author: library.ItemAuthor{Site: "weibo", UID: uidSub, Name: "订阅博主"},
	}); err != nil {
		t.Fatal(err)
	}

	// Offline BackfillSummary MUST surface all 4 in WeiboQualityItems with 0 network calls!
	sum, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary: %v", err)
	}
	if sum.WeiboQualityItems != 4 || sum.TotalItems != 4 || showCalls.Load() != 0 {
		t.Fatalf("expected WeiboQualityItems=4 TotalItems=4 (0 calls), got %+v calls=%d", sum, showCalls.Load())
	}

	// Run Weibo backfill to completion!
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b.queue.Start(ctx)
	if _, err := b.StartWeiboBackfill(ctx); err != nil {
		t.Fatalf("StartWeiboBackfill: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		list := b.ListCacheQueue()
		if len(list) == 1 && list[0].Status == CacheQueueCompleted {
			break
		}
		if len(list) == 1 && (list[0].Status == CacheQueueStopped || list[0].Status == CacheQueuePaused) {
			t.Fatalf("backfill stopped unexpectedly: %+v", list[0])
		}
		if time.Now().After(deadline) {
			raw, _ := json.Marshal(list)
			t.Fatalf("timed out waiting for Weibo quality backfill; queues=%s", string(raw))
		}
		if _, ok := clock.AdvanceToNextTimer(); !ok {
			time.Sleep(15 * time.Millisecond)
		}
	}

	// Verify all 4 items reached v5 with zero conflicts and zero remaining backfill items!
	if conflicts, cErr := b.ListCacheConflicts(); cErr != nil || len(conflicts) != 0 {
		t.Fatalf("expected 0 false conflicts during Weibo v5 quality backfill, got %+v (err=%v)", conflicts, cErr)
	}
	afterVid, _, _ := b.lib.GetItem("weibo:dynamic:" + midVid)
	if afterVid.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("video item not stamped v5: %+v", afterVid)
	}
	afterGIF, _, _ := b.lib.GetItem("weibo:dynamic:" + midGIF)
	if afterGIF.CacheStandardVersion != library.WeiboCacheStandardVersion || !afterGIF.NotePages[0].GIF || !afterGIF.Media[0].GIF {
		t.Fatalf("GIF item not repaired/stamped v5: %+v", afterGIF)
	}
	afterCov, _, _ := b.lib.GetItem("weibo:dynamic:" + midCov)
	gotCovBytes, err := os.ReadFile(filepath.Join(afterCov.ItemDir, "cover.jpg"))
	if err != nil || !bytes.Equal(gotCovBytes, largeJPG) || afterCov.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("card cover not upgraded to 120x90 + v5: std=%d len=%d err=%v", afterCov.CacheStandardVersion, len(gotCovBytes), err)
	}
	afterInl, _, _ := b.lib.GetItem("weibo:dynamic:" + midInl)
	if afterInl.CacheStandardVersion != library.WeiboCacheStandardVersion || len(afterInl.NotePages) != 1 || afterInl.NotePages[0].MediaID != "inl9304" {
		t.Fatalf("inline pic item not enriched + stamped v5: %+v", afterInl)
	}
	finalSum, err := b.BackfillSummary()
	if err != nil || finalSum.TotalItems != 0 || finalSum.WeiboQualityItems != 0 {
		t.Fatalf("expected BackfillSummary cleared after v5 backfill (no loop), got %+v (err=%v)", finalSum, err)
	}
}

func TestWeiboTierC2AbbreviatedPostAndWatermarkOffNeverFetchesOSLargeOrStampsV5(t *testing.T) {
	t.Parallel()
	const (
		uid = "100188"
		mid = "5099400000000001"
	)
	mblogID, _ := weibo.MidToMblogID(mid)
	imgBytes := makeServiceTestJPEG(t, 48, 36, color.RGBA{R: 80, G: 110, B: 190, A: 255})

	var osLargeHits atomic.Int32
	wbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"screen_name":"测试账号"}}`))
		case "/ajax/profile/info":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"user":{"idstr":"100000","screen_name":"测试账号","statuses_count":5}}}`))
		case "/ajax/statuses/show":
			// Abbreviated payload: pic_ids without pic_infos -> MediaIncomplete = true!
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"ok": 1, "idstr": %q, "mblogid": %q,
				"text_raw": "缩写负载测试 %s",
				"user": {"idstr": %q, "screen_name": "博主"},
				"pic_ids": ["abbr9401"]
			}`, mid, mblogID, mid, uid)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer wbSrv.Close()

	cdnRT := serviceRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/oslarge/") {
			osLargeHits.Add(1)
		}
		return &http.Response{
			StatusCode:    http.StatusOK,
			ContentLength: int64(len(imgBytes)),
			Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
			Body:          io.NopCloser(bytes.NewReader(imgBytes)),
		}, nil
	})

	biliSrv := newTestBiliServer(t)
	defer biliSrv.Close()

	tmp := t.TempDir()
	loc, err := appdirs.ResolveWithOptions(appdirs.Options{
		Channel:   "dev",
		ForceMode: "portable",
		DataDir:   filepath.Join(tmp, "data"),
		CacheDir:  filepath.Join(tmp, "cache"),
	})
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeQueueClock(time.Date(2026, 11, 29, 11, 0, 0, 0, time.UTC))
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(n int) int { return n / 2 },
		CacheQueuePacing: &CacheQueuePacing{
			ItemMinDelay: 5 * time.Second, ItemMaxDelay: 5 * time.Second,
			FastCDNMinDelay: 2 * time.Second, FastCDNMaxDelay: 2 * time.Second,
			LongRestMinItems: 10, LongRestMaxItems: 10,
			LongRestMinDelay: time.Minute, LongRestMaxDelay: time.Minute,
			BackoffCoolMinDelay: time.Minute, BackoffCoolMaxDelay: time.Minute,
		},
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints:      bilibili.Endpoints{APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL, SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL},
			PacingInterval: time.Millisecond,
			AllowLocalhost: true,
		},
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:  wbSrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo:  wbSrv.URL + "/ajax/profile/info",
				StatusesShow: wbSrv.URL + "/ajax/statuses/show",
			},
			MinInterval:    -1,
			JitterMax:      -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return cdnRT })

	// Explicitly disable WeiboRemoveWatermark!
	cur := b.GetSettings()
	cur.WeiboRemoveWatermark = false
	if _, err := b.UpdateSettings(cur); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if _, err := b.LoginWithCookie(ctx, "weibo", "SUB=SYNTH_SUB_ABBR; SUBP=SYNTH_SUBP_ABBR", ""); err != nil {
		t.Fatal(err)
	}

	// Seed a < v5 post containing a static image (missing NoWM) AND a .gif missing GIF:true
	// so it enters Tier C2 even while WeiboRemoveWatermark == false!
	itemDir := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", mid)
	imgMF := writeVerifiedLocalFile(t, itemDir, "images/01.jpg", imgBytes, "image", 48, 36, 0)
	gifMF := writeVerifiedLocalFile(t, itemDir, "images/02.gif", []byte("GIF89a123456"), "image", 16, 16, 0)
	if _, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + mid, RawID: mid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "缩写负载测试 " + mid, Text: "缩写负载测试 " + mid, PubTs: 1700000010, CacheStandardVersion: 2,
		Author: library.ItemAuthor{Site: "weibo", UID: uid, Name: "博主"},
		Media:  []library.MediaFile{imgMF, gifMF},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "abbr9401", Image: "images/01.jpg"},
			{Index: 2, Kind: "image", MediaID: "abbr9402", Image: "images/02.gif", GIF: false},
		},
	}); err != nil {
		t.Fatal(err)
	}

	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b.queue.Start(ctx)
	if _, err := b.StartWeiboBackfill(ctx); err != nil {
		t.Fatalf("StartWeiboBackfill: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		list := b.ListCacheQueue()
		if len(list) == 1 && list[0].Status == CacheQueueCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for abbreviated Tier C2 backfill; queues=%+v", list)
		}
		if _, ok := clock.AdvanceToNextTimer(); !ok {
			time.Sleep(15 * time.Millisecond)
		}
	}

	if osLargeHits.Load() != 0 {
		t.Fatalf("Tier C2 must NOT request /oslarge/ when WeiboRemoveWatermark=false or payload is MediaIncomplete, got %d hits", osLargeHits.Load())
	}
	after, _, _ := b.lib.GetItem("weibo:dynamic:" + mid)
	if after.CacheStandardVersion >= library.WeiboCacheStandardVersion {
		t.Fatalf("abbreviated payload with WeiboRemoveWatermark=false must NOT be falsely stamped v5: std=%d", after.CacheStandardVersion)
	}
	if len(after.NotePages) > 0 && after.NotePages[0].NoWatermark != "" {
		t.Fatalf("unexpected NoWatermark file written while WeiboRemoveWatermark=false: %+v", after.NotePages[0])
	}
}

func TestWeiboDimensionlessComponentVideoInspectConvergesToSkipNoOp(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	// 1. Single-video: local 1280x720 vs dimensionless /tv/api/component "高清 1080P"
	// triggers inspectEnqueue, and after upgrading to 1920x1080 converges to inspectSkipNoOp.
	post1080 := weibo.Post{
		Mid:  "5099500000000001",
		Text: "无尺寸组件流收敛测试 1080P",
		Video: &weibo.VideoAsset{
			ObjectID: "1034:9950000000000001",
			Selected: &weibo.VideoStream{
				Label:        "高清 1080P",
				QualityLabel: "高清 1080P",
				ShortEdge:    1080,
				Width:        0,
				Height:       0,
				URL:          "https://example.invalid/tv/1080p.mp4",
			},
		},
	}
	dir1 := filepath.Join(b.lib.CacheDir(), "weibo", "100199", "posts", post1080.Mid)
	mf1 := writeVerifiedLocalFile(t, dir1, "video.mp4", []byte("SYNTH_MP4_720"), "video", 1280, 720, 15)
	local720, err := b.lib.SaveItem(dir1, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + post1080.Mid, RawID: post1080.Mid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: post1080.Text, Text: post1080.Text, CacheStandardVersion: library.WeiboCacheStandardVersion, Duration: 15,
		Author: library.ItemAuthor{Site: "weibo", UID: "100199", Name: "合成博主"},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID:     "1034:9950000000000001",
			File:        "video.mp4",
			QualityName: "高清 720P",
			Width:       1280,
			Height:      720,
			FPS:         30,
		},
		Media: []library.MediaFile{mf1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec := b.inspectWeiboCachedPostDeferred(post1080, local720, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("local 1280x720 vs dimensionless 1080P: got %v, want inspectEnqueue", dec.action)
	}
	local1080 := local720
	local1080.DouyinVideo = &library.DouyinVideoInfo{
		MediaID:     "1034:9950000000000001",
		File:        "video.mp4",
		QualityName: "高清 1080P",
		Width:       1920,
		Height:      1080,
		FPS:         30,
	}
	mf1Up := mf1
	mf1Up.Width = 1920
	mf1Up.Height = 1080
	local1080.Media = []library.MediaFile{mf1Up}
	if dec := b.inspectWeiboCachedPostDeferred(post1080, local1080, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("upgraded 1920x1080 vs dimensionless 1080P must converge to inspectSkipNoOp, got %v", dec.action)
	}

	// 2. Same-tier FPS upgrade: local 2560x1440 @ 30fps vs dimensionless "超清 2K60" -> inspectEnqueue;
	// after upgrading to 2560x1440 @ 60fps -> inspectSkipNoOp.
	post2K60 := weibo.Post{
		Mid:  "5099500000000002",
		Text: "无尺寸组件流收敛测试 2K60",
		Video: &weibo.VideoAsset{
			ObjectID: "1034:9950000000000002",
			Selected: &weibo.VideoStream{
				Label:        "超清 2K60",
				QualityLabel: "超清 2K60",
				ShortEdge:    1440,
				Width:        0,
				Height:       0,
				FPS:          60,
				URL:          "https://example.invalid/tv/2k60.mp4",
			},
		},
	}
	dir2 := filepath.Join(b.lib.CacheDir(), "weibo", "100199", "posts", post2K60.Mid)
	mf2 := writeVerifiedLocalFile(t, dir2, "video.mp4", []byte("SYNTH_MP4_2K"), "video", 2560, 1440, 15)
	local2K30, err := b.lib.SaveItem(dir2, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + post2K60.Mid, RawID: post2K60.Mid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: post2K60.Text, Text: post2K60.Text, CacheStandardVersion: library.WeiboCacheStandardVersion, Duration: 15,
		Author: library.ItemAuthor{Site: "weibo", UID: "100199", Name: "合成博主"},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID:     "1034:9950000000000002",
			File:        "video.mp4",
			QualityName: "超清 2K",
			Width:       2560,
			Height:      1440,
			FPS:         30,
		},
		Media: []library.MediaFile{mf2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec := b.inspectWeiboCachedPostDeferred(post2K60, local2K30, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("local 2560x1440@30fps vs dimensionless 2K60: got %v, want inspectEnqueue", dec.action)
	}
	local2K60 := local2K30
	local2K60.DouyinVideo = &library.DouyinVideoInfo{
		MediaID:     "1034:9950000000000002",
		File:        "video.mp4",
		QualityName: "超清 2K60",
		Width:       2560,
		Height:      1440,
		FPS:         60,
	}
	if dec := b.inspectWeiboCachedPostDeferred(post2K60, local2K60, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("upgraded 2560x1440@60fps vs dimensionless 2K60 must converge to inspectSkipNoOp, got %v", dec.action)
	}

	// 3. Mixed-post video page: 1280x720 -> inspectEnqueue; upgraded 1920x1080 -> inspectSkipNoOp.
	postMixed := weibo.Post{
		Mid:  "5099500000000003",
		Text: "混排无尺寸视频流收敛测试",
		Images: []weibo.ImageAsset{
			{
				Index: 1,
				Kind:  weibo.MediaKindVideo,
				PicID: "1034:9950000000000003",
				VideoStream: &weibo.VideoStream{
					Label:        "高清 1080P",
					QualityLabel: "高清 1080P",
					ShortEdge:    1080,
					Width:        0,
					Height:       0,
					URL:          "https://example.invalid/tv/mixed_1080p.mp4",
				},
			},
		},
	}
	dir3 := filepath.Join(b.lib.CacheDir(), "weibo", "100199", "posts", postMixed.Mid)
	mf3 := writeVerifiedLocalFile(t, dir3, "videos/01.mp4", []byte("SYNTH_MP4_MIXED"), "video", 1280, 720, 15)
	localMixed720, err := b.lib.SaveItem(dir3, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + postMixed.Mid, RawID: postMixed.Mid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: postMixed.Text, Text: postMixed.Text, CacheStandardVersion: library.WeiboCacheStandardVersion,
		Author: library.ItemAuthor{Site: "weibo", UID: "100199", Name: "合成博主"},
		NotePages: []library.NotePageRecord{
			{
				Index:   1,
				Kind:    "video",
				MediaID: "1034:9950000000000003",
				Video:   "videos/01.mp4",
				Width:   1280,
				Height:  720,
				VideoInfo: &library.DouyinVideoInfo{
					MediaID:     "1034:9950000000000003",
					File:        "videos/01.mp4",
					QualityName: "高清 720P",
					Width:       1280,
					Height:      720,
					FPS:         30,
				},
			},
		},
		Media: []library.MediaFile{mf3},
	})
	if err != nil {
		t.Fatal(err)
	}
	if dec := b.inspectWeiboCachedPostDeferred(postMixed, localMixed720, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("mixed-post 1280x720 vs dimensionless 1080P: got %v, want inspectEnqueue", dec.action)
	}
	localMixed1080 := localMixed720
	localMixed1080.NotePages = []library.NotePageRecord{
		{
			Index:   1,
			Kind:    "video",
			MediaID: "1034:9950000000000003",
			Video:   "videos/01.mp4",
			Width:   1920,
			Height:  1080,
			VideoInfo: &library.DouyinVideoInfo{
				MediaID:     "1034:9950000000000003",
				File:        "videos/01.mp4",
				QualityName: "高清 1080P",
				Width:       1920,
				Height:      1080,
				FPS:         30,
			},
		},
	}
	mf3Up := mf3
	mf3Up.Width = 1920
	mf3Up.Height = 1080
	localMixed1080.Media = []library.MediaFile{mf3Up}
	if dec := b.inspectWeiboCachedPostDeferred(postMixed, localMixed1080, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("upgraded mixed-post 1920x1080 vs dimensionless 1080P must converge to inspectSkipNoOp, got %v", dec.action)
	}
}

func makeServiceGrayPlaceholderGIF(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	palette := color.Palette{
		color.RGBA{R: 240, G: 240, B: 240, A: 255},
		color.RGBA{R: 180, G: 180, B: 180, A: 255},
		color.RGBA{R: 120, G: 120, B: 120, A: 255},
	}
	if frames <= 1 {
		img := image.NewPaletted(image.Rect(0, 0, w, h), palette)
		for y := h / 3; y < (h*2)/3; y++ {
			for x := w / 3; x < (w*2)/3; x++ {
				img.SetColorIndex(x, y, 2)
			}
		}
		var buf bytes.Buffer
		if err := gif.Encode(&buf, img, nil); err != nil {
			t.Fatalf("encode placeholder gif: %v", err)
		}
		return buf.Bytes()
	}
	anim := &gif.GIF{Image: make([]*image.Paletted, frames), Delay: make([]int, frames)}
	for i := 0; i < frames; i++ {
		f := image.NewPaletted(image.Rect(0, 0, w, h), palette)
		f.SetColorIndex(5+i, 5+i, 2)
		anim.Image[i] = f
		anim.Delay[i] = 8
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("encode anim gif: %v", err)
	}
	return buf.Bytes()
}

func makeServiceSyntheticMP4(t *testing.T, frames, fps int) []byte {
	t.Helper()
	dir := t.TempDir()
	vBytes, err := download.BuildSyntheticVideoM4S(frames, fps)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := download.BuildSyntheticAudioM4S(int(float64(frames)/float64(fps)*45) + 2)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	vPath := filepath.Join(dir, "v.m4s")
	aPath := filepath.Join(dir, "a.m4s")
	outPath := filepath.Join(dir, "out.mp4")
	if err := os.WriteFile(vPath, vBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aPath, aBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := download.MuxDASHFiles(vPath, aPath, outPath); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestWeiboV6PlaceholderGuardCoverUpgradeLegacyFallbackAndVideoMetrics(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	portraitPH := makeServiceGrayPlaceholderGIF(t, 360, 480, 1)
	landscapePH := makeServiceGrayPlaceholderGIF(t, 480, 360, 1)
	realAnimGIF := makeServiceGrayPlaceholderGIF(t, 360, 480, 2)

	// 1. WB-2: repairWeiboGIFFlagsInMeta refuses to stamp GIF:true on portrait 360x480 & landscape 480x360 placeholders,
	// while still repairing genuine multi-frame GIFs.
	phDir := filepath.Join(b.lib.CacheDir(), "weibo", "100201", "posts", "5099700000000001")
	ph1MF := writeVerifiedLocalFile(t, phDir, "images/01.gif", portraitPH, "image", 1080, 1440, 0)
	ph2MF := writeVerifiedLocalFile(t, phDir, "images/02.gif", landscapePH, "image", 2048, 1365, 0)
	animMF := writeVerifiedLocalFile(t, phDir, "images/03.gif", realAnimGIF, "image", 360, 480, 0)
	phItem, err := b.lib.SaveItem(phDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:5099700000000001", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "占位图守卫回归", Text: "占位图守卫回归", CacheStandardVersion: library.WeiboCacheStandardVersion,
		Author: library.ItemAuthor{Site: "weibo", UID: "100201", Name: "合成博主"},
		Media:  []library.MediaFile{ph1MF, ph2MF, animMF},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "ph1", Image: "images/01.gif", GIF: false, Width: 1080, Height: 1440},
			{Index: 2, Kind: "image", MediaID: "ph2", Image: "images/02.gif", GIF: false, Width: 2048, Height: 1365},
			{Index: 3, Kind: "image", MediaID: "anim3", Image: "images/03.gif", GIF: false, Width: 360, Height: 480},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	repaired := phItem
	if !repairWeiboGIFFlagsInMeta(&repaired) {
		t.Fatal("expected repairWeiboGIFFlagsInMeta to repair genuine multi-frame slot 3")
	}
	if repaired.NotePages[0].GIF || repaired.Media[0].GIF || repaired.NotePages[1].GIF || repaired.Media[1].GIF {
		t.Fatalf("repairWeiboGIFFlagsInMeta MUST NOT poison placeholder GIFs with GIF=true: pages=%+v media=%+v", repaired.NotePages, repaired.Media)
	}
	if !repaired.NotePages[2].GIF || !repaired.Media[2].GIF {
		t.Fatalf("genuine multi-frame GIF slot 3 must receive GIF=true: pages=%+v media=%+v", repaired.NotePages, repaired.Media)
	}
	// Placeholder on disk must trigger weiboNeedsQualityBackfill even at std == v6 and removeWM == false!
	if !weiboNeedsQualityBackfill(phItem, false) || !weiboNeedsQualityBackfill(phItem, true) {
		t.Fatal("placeholder GIF on disk must trigger weiboNeedsQualityBackfill even at std=v6 and removeWM=false")
	}
	if weiboCanStampV4Tier0(phItem, true, 0) {
		t.Fatal("weiboCanStampV4Tier0 must refuse items with placeholder GIF on disk")
	}

	// 2. WB-3: Single-video v5 item with 480x853 cover MUST trigger inspectEnqueue (not Tier-0 v6 stamp).
	cov480 := makeServiceTestJPEG(t, 480, 853, color.RGBA{R: 180, G: 90, B: 50, A: 255})
	realMP4 := makeServiceSyntheticMP4(t, 90, 30) // 3s @ 30fps
	vidCovDir := filepath.Join(b.lib.CacheDir(), "weibo", "100201", "posts", "5099700000000002")
	vidMF := writeVerifiedLocalFile(t, vidCovDir, "video.mp4", realMP4, "video", 160, 120, 3)
	covMF := writeVerifiedLocalFile(t, vidCovDir, "cover.jpg", cov480, "cover", 0, 0, 0)
	localVidCov, err := b.lib.SaveItem(vidCovDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:5099700000000002", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "低清视频封面回归", Text: "低清视频封面回归", CacheStandardVersion: 5, Duration: 3,
		Author: library.ItemAuthor{Site: "weibo", UID: "100201", Name: "合成博主"},
		Media:  []library.MediaFile{covMF, vidMF},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "1034:5099700000000002", File: "video.mp4",
			Width: 160, Height: 120, FPS: 30, Bitrate: 100000,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	effVid, _, probed := download.ProbeWeiboLocalVideoInfo(vidCovDir, *localVidCov.DouyinVideo)
	if !probed || effVid.Bitrate <= 0 || effVid.FPS != 30 {
		t.Fatalf("ProbeWeiboLocalVideoInfo failed on 3s synthetic MP4: eff=%+v probed=%v", effVid, probed)
	}
	localVidCov.DouyinVideo.Bitrate = effVid.Bitrate
	remoteSameVidBetterCov := weibo.Post{
		Mid: "5099700000000002", Text: "低清视频封面回归",
		Author: weibo.AuthorSummary{UID: "100201", ScreenName: "合成博主"},
		Video: &weibo.VideoAsset{
			ObjectID: "1034:5099700000000002", DurationSec: 3,
			CoverURL: "https://wx2.sinaimg.cn/large/hd_cover_1080.jpg",
			Selected: &weibo.VideoStream{
				Width: effVid.Width, Height: effVid.Height, FPS: 30, Bitrate: effVid.Bitrate,
				URL: "https://f.video.weibocdn.com/same.mp4",
			},
		},
	}
	if dec := b.inspectWeiboCachedPostDeferred(remoteSameVidBetterCov, localVidCov, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("v5 video with 480x853 cover must return inspectEnqueue (never Tier-0 stamp v6), got %+v", dec)
	}
	// Once stamped v6, even if remote only had a 480px cover, it must converge to inspectSkipNoOp (anti-loop).
	v6VidCov := localVidCov
	v6VidCov.CacheStandardVersion = library.WeiboCacheStandardVersion
	if dec := b.inspectWeiboCachedPostDeferred(remoteSameVidBetterCov, v6VidCov, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("v6 video cover must converge to inspectSkipNoOp, got %+v", dec)
	}

	// 3. WB-4: canReuseWeiboPostPlan rejects LegacyFallback (root + retweeted);
	// mymblog list-cache inspection of LegacyFallback && !TVComponentChecked returns inspectEnqueue when < v6.
	if canReuseWeiboPostPlan(&weibo.Post{
		Mid: "5099700000000003", Author: weibo.AuthorSummary{UID: "100201"},
		Video: &weibo.VideoAsset{ObjectID: "1034:5099700000000003", LegacyFallback: true, Selected: &weibo.VideoStream{URL: "https://f.us.sinaimg.cn/legacy.mp4"}},
	}) {
		t.Fatal("canReuseWeiboPostPlan must reject root Video.LegacyFallback")
	}
	if canReuseWeiboPostPlan(&weibo.Post{
		Mid: "5099700000000004", Author: weibo.AuthorSummary{UID: "100201"}, IsRetweet: true,
		Retweeted: &weibo.Post{
			Mid:   "5099700000000003",
			Video: &weibo.VideoAsset{ObjectID: "1034:5099700000000003", LegacyFallback: true, Selected: &weibo.VideoStream{URL: "https://f.us.sinaimg.cn/legacy.mp4"}},
		},
	}) {
		t.Fatal("canReuseWeiboPostPlan must reject Retweeted.Video.LegacyFallback")
	}
	legacyListPost := remoteSameVidBetterCov
	legacyListPost.Video = &weibo.VideoAsset{
		ObjectID: "1034:5099700000000002", DurationSec: 3, LegacyFallback: true, TVComponentChecked: false,
		Selected: &weibo.VideoStream{Width: 640, Height: 360, FPS: 30, Bitrate: 10000, URL: "https://f.us.sinaimg.cn/legacy_360.mp4"},
	}
	if dec := b.inspectWeiboCachedPostDeferred(legacyListPost, localVidCov, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("mymblog LegacyFallback (!TVComponentChecked) on < v6 must return inspectEnqueue, got %+v", dec)
	}
	if dec := b.inspectWeiboCachedPostDeferred(legacyListPost, v6VidCov, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("mymblog LegacyFallback on already-v6 item must return inspectSkipNoOp, got %+v", dec)
	}

	// 4. WB-5: Inflated bitrate (meta_br > measured*1.5), Bitrate==0, FPS==0, SDR->HDR same-res upgrade,
	// plus CheckedBitrate anti-loop convergence.
	inflated := v6VidCov
	dvInf := *v6VidCov.DouyinVideo
	dvInf.Bitrate = effVid.Bitrate * 5
	inflated.DouyinVideo = &dvInf
	if up, down := compareWeiboVideoQualityInDir(vidCovDir, inflated.DouyinVideo, &weibo.VideoStream{
		Width: effVid.Width, Height: effVid.Height, FPS: 30, Bitrate: effVid.Bitrate * 2,
	}); !up || down {
		t.Fatalf("inflated manifest bitrate (%d vs disk %d) must upgrade to %d, got up=%v down=%v", dvInf.Bitrate, effVid.Bitrate, effVid.Bitrate*2, up, down)
	}
	// CheckedBitrate ceiling stops re-upgrade loop when remote still advertises 5x bitrate.
	dvInf.CheckedBitrate = effVid.Bitrate * 5
	dvInf.CheckedReason = library.WeiboCheckedReasonVerifiedCeiling
	if up, down := compareWeiboVideoQualityInDir(vidCovDir, &dvInf, &weibo.VideoStream{
		Width: effVid.Width, Height: effVid.Height, FPS: 30, Bitrate: effVid.Bitrate * 5,
	}); up || down {
		t.Fatalf("CheckedBitrate ceiling must converge to (false, false), got up=%v down=%v", up, down)
	}
	// Bitrate==0, FPS==0, and SDR->HDR same-res upgrades:
	if up, _ := compareWeiboVideoQuality(&library.DouyinVideoInfo{Width: 1920, Height: 1080, FPS: 30, Bitrate: 0}, &weibo.VideoStream{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2500000}); !up {
		t.Fatal("Bitrate==0 must upgrade when remote has Bitrate>0")
	}
	if up, _ := compareWeiboVideoQuality(&library.DouyinVideoInfo{Width: 1920, Height: 1080, FPS: 0, Bitrate: 2500000}, &weibo.VideoStream{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2500000}); !up {
		t.Fatal("FPS==0 must upgrade when remote has FPS>0")
	}
	if up, down := compareWeiboVideoQuality(&library.DouyinVideoInfo{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2500000}, &weibo.VideoStream{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2000000, DynamicRange: "HDR10"}); !up || down {
		t.Fatalf("SDR->HDR10 same-res must upgrade (not downgrade), got up=%v down=%v", up, down)
	}
	if up, down := compareWeiboVideoQuality(&library.DouyinVideoInfo{Width: 1920, Height: 1080, FPS: 30, Bitrate: 2500000, DynamicRange: "HDR10"}, &weibo.VideoStream{Width: 1920, Height: 1080, FPS: 30, Bitrate: 3000000}); up || !down {
		t.Fatalf("HDR10->SDR same-res must be treated as downgrade, got up=%v down=%v", up, down)
	}

	// 5. WB-1 + DEC-078: Disk-decoded 720x1280 under lied 2048x3640 manifest triggers backfill & inspectEnqueue,
	// while a clean DEC-078 690px image_nowm companion alongside a full-res primary image is NOT flagged!
	liedDir := filepath.Join(b.lib.CacheDir(), "weibo", "100201", "posts", "5099700000000005")
	jpg720 := makeServiceTestJPEG(t, 720, 1280, color.RGBA{R: 90, G: 90, B: 110, A: 255})
	liedMF := writeVerifiedLocalFile(t, liedDir, "images/01.jpg", jpg720, "image", 2048, 3640, 0)
	liedItem, err := b.lib.SaveItem(liedDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:5099700000000005", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "虚标静态图检测", Text: "虚标静态图检测", CacheStandardVersion: 5,
		Author:    library.ItemAuthor{Site: "weibo", UID: "100201", Name: "合成博主"},
		Media:     []library.MediaFile{liedMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "lied01", Image: "images/01.jpg", Width: 2048, Height: 3640}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !weiboNeedsQualityBackfill(liedItem, true) {
		t.Fatal("disk 720x1280 under lied 2048x3640 manifest must trigger weiboNeedsQualityBackfill")
	}
	if dec := b.inspectWeiboCachedPostDeferred(weibo.Post{
		Mid: "5099700000000005", Text: "虚标静态图检测",
		Images: []weibo.ImageAsset{{Index: 1, PicID: "lied01", Kind: weibo.MediaKindImage, Width: 2048, Height: 3640, URL: "https://wx1.sinaimg.cn/large/lied01.jpg"}},
	}, liedItem, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("inspectWeiboCachedPostDeferred must inspect real disk 720x1280 vs 2048x3640 and enqueue, got %+v", dec)
	}

	nowmDir := filepath.Join(b.lib.CacheDir(), "weibo", "100201", "posts", "5099700000000006")
	jpgFull := makeServiceTestJPEG(t, 1200, 1600, color.RGBA{R: 40, G: 140, B: 200, A: 255})
	jpg690 := makeServiceTestJPEG(t, 690, 920, color.RGBA{R: 40, G: 140, B: 200, A: 255})
	fullMF := writeVerifiedLocalFile(t, nowmDir, "images/01.jpg", jpgFull, "image", 1200, 1600, 0)
	nowmMF := writeVerifiedLocalFile(t, nowmDir, "images/01_nowm.jpg", jpg690, "image_nowm", 690, 920, 0)
	cleanNoWMItem, err := b.lib.SaveItem(nowmDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:5099700000000006", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "DEC078无水印690免误报", Text: "DEC078无水印690免误报", CacheStandardVersion: 5,
		Author:    library.ItemAuthor{Site: "weibo", UID: "100201", Name: "合成博主"},
		Media:     []library.MediaFile{fullMF, nowmMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "nowm01", Image: "images/01.jpg", NoWatermark: "images/01_nowm.jpg", Width: 1200, Height: 1600}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if weiboNeedsQualityBackfill(cleanNoWMItem, true) {
		t.Fatal("DEC-078 690px image_nowm companion alongside 1200x1600 primary image MUST NOT be flagged as low-res defect")
	}
}

func TestWeiboV6E2EBackfillRepairsDefectsAndConvergesWithoutLoop(t *testing.T) {
	t.Parallel()
	portraitPH := makeServiceGrayPlaceholderGIF(t, 360, 480, 1)
	cov480 := makeServiceTestJPEG(t, 480, 853, color.RGBA{R: 150, G: 80, B: 40, A: 255})
	cov1080 := makeServiceTestJPEG(t, 1080, 1920, color.RGBA{R: 50, G: 180, B: 110, A: 255})
	jpg720 := makeServiceTestJPEG(t, 720, 1280, color.RGBA{R: 110, G: 110, B: 140, A: 255})
	mp4Base := makeServiceSyntheticMP4(t, 90, 30)

	const (
		uid       = "100299"
		midPH     = "5099800000000001"
		midCov    = "5099800000000002"
		midLocked = "5099800000000003"
	)

	mPH, _ := weibo.MidToMblogID(midPH)
	mCov, _ := weibo.MidToMblogID(midCov)
	mLocked, _ := weibo.MidToMblogID(midLocked)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"screen_name":"合成博主"}}`))
			return
		case "/ajax/profile/info":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"user":{"idstr":"` + uid + `","screen_name":"合成博主","statuses_count":10}}}`))
			return
		case "/ajax/statuses/show":
			switch r.URL.Query().Get("id") {
			case midPH, mPH:
				_, _ = w.Write([]byte(`{
					"ok": 1, "idstr": "` + midPH + `", "mblogid": "` + mPH + `",
					"text_raw": "全占位图待清理", "user": {"idstr": "` + uid + `", "screen_name": "合成博主"},
					"pic_ids": ["ph_dead_01"],
					"pic_infos": {
						"ph_dead_01": {
							"pic_id": "ph_dead_01", "type": "pic",
							"largest": {"url": "https://wx1.sinaimg.cn/large/ph_dead_01.jpg", "width": 1080, "height": 1440}
						}
					}
				}`))
			case midCov, mCov:
				_, _ = w.Write([]byte(`{
					"ok": 1, "idstr": "` + midCov + `", "mblogid": "` + mCov + `",
					"text_raw": "视频封面补全升级", "user": {"idstr": "` + uid + `", "screen_name": "合成博主"},
					"page_info": {
						"object_type": "video", "object_id": "1034:` + midCov + `",
						"page_pic": {"url": "https://wx1.sinaimg.cn/orj480/old_thumb_480.jpg"},
						"media_info": {
							"duration": 3,
							"big_pic_info": {"largest": {"url": "https://wx2.sinaimg.cn/large/hd_cov_1080.jpg"}},
							"playback_list": [{
								"meta": {"label": "mp4_1080p", "quality_index": 1080, "quality_label": "1080P"},
								"play_info": {"mime": "video/mp4", "url": "https://f.video.weibocdn.com/cov_vid_1080.mp4", "width": 640, "height": 360, "fps": 30, "bitrate": 8000000}
							}]
						}
					}
				}`))
			case midLocked, mLocked:
				_, _ = w.Write([]byte(`{
					"ok": 1, "idstr": "` + midLocked + `", "mblogid": "` + mLocked + `",
					"text_raw": "锁定720防循环图", "user": {"idstr": "` + uid + `", "screen_name": "合成博主"},
					"pic_ids": ["locked_720_01"],
					"pic_infos": {
						"locked_720_01": {
							"pic_id": "locked_720_01", "type": "pic",
							"largest": {"url": "https://wx1.sinaimg.cn/large/locked_720_01.jpg", "width": 1080, "height": 1920}
						}
					}
				}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer apiSrv.Close()

	mediaRT := serviceRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/large/ph_dead_01.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(portraitPH)),
				Header:        http.Header{"Content-Type": []string{"image/gif"}},
				Body:          io.NopCloser(bytes.NewReader(portraitPH)),
			}, nil
		case "/large/hd_cov_1080.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(cov1080)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(bytes.NewReader(cov1080)),
			}, nil
		case "/cov_vid_1080.mp4":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(mp4Base)),
				Header:        http.Header{"Content-Type": []string{"video/mp4"}},
				Body:          io.NopCloser(bytes.NewReader(mp4Base)),
			}, nil
		case "/large/locked_720_01.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(jpg720)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(bytes.NewReader(jpg720)),
			}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader("404"))}, nil
		}
	})

	loc := testLocations(t)
	clock := newFakeQueueClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(n int) int { return n / 2 },
		CacheQueuePacing: &CacheQueuePacing{
			ItemMinDelay: 2 * time.Second, ItemMaxDelay: 2 * time.Second,
			FastCDNMinDelay: time.Second, FastCDNMaxDelay: time.Second,
			LongRestMinItems: 10, LongRestMaxItems: 10,
			LongRestMinDelay: time.Minute, LongRestMaxDelay: time.Minute,
			BackoffCoolMinDelay: time.Minute, BackoffCoolMaxDelay: time.Minute,
		},
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:  apiSrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo:  apiSrv.URL + "/ajax/profile/info",
				StatusesShow: apiSrv.URL + "/ajax/statuses/show",
			},
			MinInterval:    -1,
			JitterMax:      -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	ctx := context.Background()
	if _, err := b.LoginWithCookie(ctx, "weibo", "SUB=SYNTH_E2E_V6; SUBP=SYNTH_SUBP_V6", ""); err != nil {
		t.Fatal(err)
	}
	b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return mediaRT })
	b.dl.SetImageCDNFallbackProviders(nil)

	// Seed Item 1 (WB-2): portrait 360x480 placeholder GIF as the ONLY file on a v5 complete item.
	dirPH := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", midPH)
	mfPH := writeVerifiedLocalFile(t, dirPH, "images/01.gif", portraitPH, "image", 1080, 1440, 0)
	if _, err := b.lib.SaveItem(dirPH, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midPH, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "全占位图待清理", Text: "全占位图待清理", CacheStandardVersion: 5,
		Author:    library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		Media:     []library.MediaFile{mfPH},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "ph_dead_01", Image: "images/01.gif", Width: 1080, Height: 1440}},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed Item 2 (WB-3 + WB-5): v5 single-video with 480x853 cover and Bitrate=0, FPS=0.
	dirCov := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", midCov)
	mfCovOld := writeVerifiedLocalFile(t, dirCov, "cover.jpg", cov480, "cover", 0, 0, 0)
	mfVidOld := writeVerifiedLocalFile(t, dirCov, "video.mp4", mp4Base, "video", 640, 360, 3)
	if _, err := b.lib.SaveItem(dirCov, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midCov, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "视频封面补全升级", Text: "视频封面补全升级", CacheStandardVersion: 5, Duration: 3,
		Author:      library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		Media:       []library.MediaFile{mfCovOld, mfVidOld},
		DouyinVideo: &library.DouyinVideoInfo{MediaID: "1034:" + midCov, File: "video.mp4", Width: 640, Height: 360, FPS: 0, Bitrate: 0},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed Item 3 (WB-1 anti-loop): v5 static image with lied 1080x1920 manifest over 720x1280 JPEG.
	dirLocked := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", midLocked)
	mfLocked := writeVerifiedLocalFile(t, dirLocked, "images/01.jpg", jpg720, "image", 1080, 1920, 0)
	if _, err := b.lib.SaveItem(dirLocked, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midLocked, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "锁定720防循环图", Text: "锁定720防循环图", CacheStandardVersion: 5,
		Author:    library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		Media:     []library.MediaFile{mfLocked},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "locked_720_01", Image: "images/01.jpg", Width: 1080, Height: 1920}},
	}); err != nil {
		t.Fatal(err)
	}

	sumBefore, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary before: %v", err)
	}
	if sumBefore.WeiboQualityItems != 3 || sumBefore.TotalItems != 3 {
		t.Fatalf("expected 3 WeiboQualityItems before backfill, got %+v", sumBefore)
	}

	// Run StartWeiboBackfill to completion!
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b.queue.Start(ctx)
	if _, err := b.StartWeiboBackfill(ctx); err != nil {
		t.Fatalf("StartWeiboBackfill: %v", err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for {
		list := b.ListCacheQueue()
		if len(list) == 1 && list[0].Status == CacheQueueCompleted {
			break
		}
		if len(list) == 1 && (list[0].Status == CacheQueueStopped || list[0].Status == CacheQueuePaused) {
			t.Fatalf("backfill halted unexpectedly: %+v", list[0])
		}
		if time.Now().After(deadline) {
			raw, _ := json.Marshal(list)
			t.Fatalf("timed out waiting for Weibo v6 backfill; queues=%s", string(raw))
		}
		if _, ok := clock.AdvanceToNextTimer(); !ok {
			time.Sleep(15 * time.Millisecond)
		}
	}

	// Verify Item 1 (WB-2 + #293): refetch returned placeholder again -> marked partial with
	// WeiboImageUnavailableReason, while original images/01.gif and its manifest entry are
	// preserved on disk (never deleted before a verified replacement succeeds) AND anti-loop still converges!
	afterPH, ok, _ := b.lib.GetItem("weibo:dynamic:" + midPH)
	if !ok || afterPH.Status != "partial" || len(afterPH.Missing) != 1 || !allMissingAreWeiboUnavailable(afterPH.Missing) {
		t.Fatalf("placeholder item must be marked partial + WeiboImageUnavailableReason, got status=%q missing=%+v", afterPH.Status, afterPH.Missing)
	}
	gotPHBytes, readErr := os.ReadFile(filepath.Join(afterPH.ItemDir, "images", "01.gif"))
	if readErr != nil || !bytes.Equal(gotPHBytes, portraitPH) {
		t.Fatalf("original suspected placeholder images/01.gif must be preserved on refetch failure (err=%v len=%d)", readErr, len(gotPHBytes))
	}
	if len(afterPH.NotePages) != 1 || afterPH.NotePages[0].Image != "images/01.gif" {
		t.Fatalf("preserved placeholder manifest registration must remain intact, got pages=%+v", afterPH.NotePages)
	}

	// Verify Item 2 (WB-3 + WB-5): cover upgraded to 1080x1920, video measured bitrate & FPS=30 + CheckedBitrate=8Mbps + v6!
	afterCov, ok, _ := b.lib.GetItem("weibo:dynamic:" + midCov)
	if !ok || afterCov.CacheStandardVersion != library.WeiboCacheStandardVersion {
		t.Fatalf("video cover item must reach v6, got std=%d", afterCov.CacheStandardVersion)
	}
	gotCovMF, hasCov := weiboFindMediaFileByRole(afterCov.Media, "cover")
	if !hasCov || gotCovMF.Width != 1080 || gotCovMF.Height != 1920 {
		t.Fatalf("video cover did not upgrade to 1080x1920, got %+v", gotCovMF)
	}
	if afterCov.DouyinVideo == nil || afterCov.DouyinVideo.FPS != 30 || afterCov.DouyinVideo.Bitrate <= 0 || afterCov.DouyinVideo.CheckedBitrate != 8000000 {
		t.Fatalf("video metrics / CheckedBitrate mismatch: %+v", afterCov.DouyinVideo)
	}

	// Verify Item 3 (WB-1 anti-loop): real disk 720x1280 persisted + CheckedWidth=1080/CheckedHeight=1920 + v6!
	afterLocked, ok, _ := b.lib.GetItem("weibo:dynamic:" + midLocked)
	if !ok || afterLocked.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		len(afterLocked.NotePages) != 1 || afterLocked.NotePages[0].Width != 720 || afterLocked.NotePages[0].Height != 1280 ||
		afterLocked.NotePages[0].CheckedWidth != 1080 || afterLocked.NotePages[0].CheckedHeight != 1920 {
		t.Fatalf("locked 720p item unexpected after backfill: std=%d pages=%+v", afterLocked.CacheStandardVersion, afterLocked.NotePages)
	}

	// Anti-loop proof: BackfillSummary MUST converge to 0 items AND second inspectWeiboCachedPostDeferred MUST be inspectSkipNoOp for all 3 items!
	sumAfter, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary after: %v", err)
	}
	if sumAfter.TotalItems != 0 {
		t.Fatalf("anti-loop violated: BackfillSummary after v6 backfill = %+v, want TotalItems=0", sumAfter)
	}
	for _, tc := range []struct {
		name string
		mid  string
		item library.ItemMetadata
	}{
		{"placeholder-removed", midPH, afterPH},
		{"video-cover-and-checked-br", midCov, afterCov},
		{"locked-720-image", midLocked, afterLocked},
	} {
		post, gErr := b.weibo.GetPost(context.Background(), tc.mid)
		if gErr != nil {
			t.Fatalf("GetPost(%s): %v", tc.name, gErr)
		}
		if dec := b.inspectWeiboCachedPostDeferred(*post, tc.item, QueueOriginFullCache); dec.action != inspectSkipNoOp {
			t.Fatalf("anti-loop violated for %s: second inspect = %+v, want inspectSkipNoOp", tc.name, dec)
		}
	}
}

func TestWeiboNoWMDecoupledRemoveWMFalseQualityBackfillThenToggleTrueFastCDN(t *testing.T) {
	t.Parallel()
	const (
		uid       = "100252"
		midLowImg = "5099850000000001"
		midMixCov = "5099850000000002"
		midLegV5  = "5099850000000003"
		midTierA  = "5099850000000004"
	)
	mblogLowImg, _ := weibo.MidToMblogID(midLowImg)
	mblogMixCov, _ := weibo.MidToMblogID(midMixCov)
	mblogLegV5, _ := weibo.MidToMblogID(midLegV5)

	jpg720 := makeServiceTestJPEG(t, 720, 1280, color.RGBA{R: 120, G: 110, B: 90, A: 255})
	jpg1080 := makeServiceTestJPEG(t, 1080, 1920, color.RGBA{R: 40, G: 140, B: 210, A: 255})
	jpg1200 := makeServiceTestJPEG(t, 1200, 1600, color.RGBA{R: 50, G: 150, B: 110, A: 255})
	nowm1080 := makeServiceTestJPEG(t, 1080, 1920, color.RGBA{R: 200, G: 90, B: 60, A: 255})
	nowm1200 := makeServiceTestJPEG(t, 1200, 1600, color.RGBA{R: 210, G: 130, B: 40, A: 255})
	cov480 := makeServiceTestJPEG(t, 480, 853, color.RGBA{R: 160, G: 100, B: 50, A: 255})
	cov1080 := makeServiceTestJPEG(t, 1080, 1920, color.RGBA{R: 70, G: 190, B: 100, A: 255})
	mp4Base := makeServiceSyntheticMP4(t, 90, 30)

	var (
		showCalls   atomic.Int32
		osLargeHits atomic.Int32
		legV5Hits   atomic.Int32
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"screen_name":"合成账号"}}`))
		case "/ajax/profile/info":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"user":{"idstr":"100252","screen_name":"合成账号","statuses_count":4}}}`))
		case "/ajax/statuses/show":
			showCalls.Add(1)
			id := strings.TrimSpace(r.URL.Query().Get("id"))
			switch id {
			case midLowImg, mblogLowImg:
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok":1,"idstr":%q,"mblogid":%q,"text_raw":"关闭无水印低清静图升级",
					"user":{"idstr":%q,"screen_name":"合成博主"},
					"pic_ids":["decouple_img_01"],
					"pic_infos":{"decouple_img_01":{"pic_id":"decouple_img_01","type":"pic","largest":{"url":"https://wx1.sinaimg.cn/large/decouple_img_01.jpg","width":1080,"height":1920}}}
				}`, midLowImg, mblogLowImg, uid)))
			case midMixCov, mblogMixCov:
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok":1,"idstr":%q,"mblogid":%q,"text_raw":"关闭无水印混排封面升级",
					"user":{"idstr":%q,"screen_name":"合成博主"},
					"mix_media_info":{"items":[
						{
							"type":"pic","id":"decouple_mix_img",
							"data":{"pic_id":"decouple_mix_img","largest":{"url":"https://wx1.sinaimg.cn/large/decouple_mix_img.jpg","width":1200,"height":1600}}
						},
						{
							"type":"video","id":"1034:%s",
							"data":{
								"object_id":"1034:%s",
								"media_info":{
									"duration":3,
									"big_pic_info":{"largest":{"url":"https://wx2.sinaimg.cn/large/decouple_mix_hd_cov.jpg","width":1080,"height":1920}},
									"playback_list":[{"meta":{"label":"mp4_720p","quality_index":720,"quality_label":"720P"},"play_info":{"mime":"video/mp4","url":"https://f.video.weibocdn.com/decouple_mix_vid.mp4","width":640,"height":360,"fps":30,"bitrate":8000000,"duration":3}}]
								}
							}
						}
					]}
				}`, midMixCov, mblogMixCov, uid, midMixCov, midMixCov)))
			case midLegV5, mblogLegV5:
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok":1,"idstr":%q,"mblogid":%q,"text_raw":"旧v5已检404不重复抓",
					"user":{"idstr":%q,"screen_name":"合成博主"},
					"pic_ids":["legacy_v5_404_pic"],
					"pic_infos":{"legacy_v5_404_pic":{"pic_id":"legacy_v5_404_pic","type":"pic","largest":{"url":"https://wx1.sinaimg.cn/large/legacy_v5_404_pic.jpg","width":1200,"height":1600}}}
				}`, midLegV5, mblogLegV5, uid)))
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	mediaRT := serviceRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		p := r.URL.Path
		if strings.Contains(p, "legacy_v5_404_pic") {
			legV5Hits.Add(1)
		}
		if strings.Contains(p, "/oslarge/") {
			osLargeHits.Add(1)
		}
		switch {
		case strings.Contains(p, "/oslarge/decouple_img_01.jpg"):
			return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(nowm1080)), Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(bytes.NewReader(nowm1080))}, nil
		case strings.Contains(p, "/oslarge/decouple_tiera_01.jpg"):
			return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(nowm1200)), Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(bytes.NewReader(nowm1200))}, nil
		case strings.Contains(p, "/oslarge/"):
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader("404"))}, nil
		case strings.Contains(p, "decouple_img_01.jpg"):
			return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(jpg1080)), Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(bytes.NewReader(jpg1080))}, nil
		case strings.Contains(p, "decouple_mix_img.jpg"):
			return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(jpg1200)), Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(bytes.NewReader(jpg1200))}, nil
		case strings.Contains(p, "decouple_mix_hd_cov.jpg"):
			return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(cov1080)), Header: http.Header{"Content-Type": []string{"image/jpeg"}}, Body: io.NopCloser(bytes.NewReader(cov1080))}, nil
		case strings.Contains(p, "decouple_mix_vid.mp4"):
			return &http.Response{StatusCode: http.StatusOK, ContentLength: int64(len(mp4Base)), Header: http.Header{"Content-Type": []string{"video/mp4"}}, Body: io.NopCloser(bytes.NewReader(mp4Base))}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader("404"))}, nil
		}
	})

	clock := newFakeQueueClock(time.Date(2026, 11, 29, 15, 0, 0, 0, time.UTC))
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(n int) int { return n / 2 },
		CacheQueuePacing: &CacheQueuePacing{
			ItemMinDelay: 2 * time.Second, ItemMaxDelay: 2 * time.Second,
			FastCDNMinDelay: time.Second, FastCDNMaxDelay: time.Second,
			LongRestMinItems: 10, LongRestMaxItems: 10,
			LongRestMinDelay: time.Minute, LongRestMaxDelay: time.Minute,
			BackoffCoolMinDelay: time.Minute, BackoffCoolMaxDelay: time.Minute,
		},
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:  apiSrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo:  apiSrv.URL + "/ajax/profile/info",
				StatusesShow: apiSrv.URL + "/ajax/statuses/show",
			},
			MinInterval:    -1,
			JitterMax:      -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	ctx := context.Background()
	if _, err := b.LoginWithCookie(ctx, "weibo", "SUB=SYNTH_DEC252; SUBP=SYNTH_SUBP252", ""); err != nil {
		t.Fatal(err)
	}
	b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return mediaRT })
	b.dl.SetImageCDNFallbackProviders(nil)

	// Start with WeiboRemoveWatermark = false!
	cfg := b.GetSettings()
	cfg.WeiboRemoveWatermark = false
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}

	// Item 1: v2 static-image post with low-res 720x1280 image (missing NoWM).
	dirLow := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", midLowImg)
	mfLow := writeVerifiedLocalFile(t, dirLow, "images/01.jpg", jpg720, "image", 720, 1280, 0)
	if _, err := b.lib.SaveItem(dirLow, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midLowImg, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "关闭无水印低清静图升级", Text: "关闭无水印低清静图升级", CacheStandardVersion: 2,
		Author:    library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		AssetIDs:  []string{"decouple_img_01"},
		Media:     []library.MediaFile{mfLow},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "decouple_img_01", Image: "images/01.jpg", Width: 720, Height: 1280}},
	}); err != nil {
		t.Fatal(err)
	}

	// Item 2: v2 mixed post (clean 1200x1600 static image missing NoWM + video with low-res 480x853 cover).
	dirMix := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", midMixCov)
	mfMixImg := writeVerifiedLocalFile(t, dirMix, "images/01.jpg", jpg1200, "image", 1200, 1600, 0)
	mfMixCov := writeVerifiedLocalFile(t, dirMix, "images/02.jpg", cov480, "cover", 480, 853, 0)
	mfMixVid := writeVerifiedLocalFile(t, dirMix, "images/02.mp4", mp4Base, "video", 640, 360, 3)
	if _, err := b.lib.SaveItem(dirMix, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midMixCov, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "关闭无水印混排封面升级", Text: "关闭无水印混排封面升级", CacheStandardVersion: 2,
		Author:   library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		AssetIDs: []string{"decouple_mix_img", "1034:" + midMixCov},
		Media:    []library.MediaFile{mfMixImg, mfMixCov, mfMixVid},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "decouple_mix_img", Image: "images/01.jpg", Width: 1200, Height: 1600},
			{
				Index: 2, Kind: "video", MediaID: "1034:" + midMixCov, Cover: "images/02.jpg", Video: "images/02.mp4",
				Width: 640, Height: 360, Duration: 3,
				VideoInfo: &library.DouyinVideoInfo{MediaID: "1034:" + midMixCov, File: "images/02.mp4", Width: 640, Height: 360, FPS: 30, Bitrate: 120000},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Item 3: legacy v5 item with WeiboNoWMState=="" and missing NN_nowm (prior 404).
	dirLeg := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", midLegV5)
	mfLeg := writeVerifiedLocalFile(t, dirLeg, "images/01.jpg", jpg1200, "image", 1200, 1600, 0)
	legItem, err := b.lib.SaveItem(dirLeg, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midLegV5, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "旧v5已检404不重复抓", Text: "旧v5已检404不重复抓", CacheStandardVersion: 5,
		WeiboNoWMState: "",
		Author:         library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		AssetIDs:       []string{"legacy_v5_404_pic"},
		Media:          []library.MediaFile{mfLeg},
		NotePages:      []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "legacy_v5_404_pic", Image: "images/01.jpg", Width: 1200, Height: 1600}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Item 4: v2 static-image post with legacy inline URL only (Tier A offline cleanup, clean 1200x1600 image).
	dirTierA := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", midTierA)
	mfTierA := writeVerifiedLocalFile(t, dirTierA, "images/01.jpg", jpg1200, "image", 1200, 1600, 0)
	if _, err := b.lib.SaveItem(dirTierA, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + midTierA, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "离线链接 (https://example.com/252)", Text: "离线链接 (https://example.com/252)", CacheStandardVersion: 2,
		Author:    library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		AssetIDs:  []string{"decouple_tiera_01"},
		Media:     []library.MediaFile{mfTierA},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "decouple_tiera_01", Image: "images/01.jpg", Width: 1200, Height: 1600}},
	}); err != nil {
		t.Fatal(err)
	}

	// Phase 1 (removeWM == false): BackfillSummary MUST catch low-res static image, mixed video cover, and Tier A link item!
	sumOffBefore, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary(removeWM=false before): %v", err)
	}
	if sumOffBefore.WeiboMissingNoWM != 0 || sumOffBefore.WeiboQualityItems != 2 || sumOffBefore.WeiboLegacyLinks != 1 || sumOffBefore.TotalItems != 3 {
		t.Fatalf("removeWM=false BackfillSummary mismatch: got %+v, want Quality=2 LegacyLinks=1 NoWM=0 Total=3", sumOffBefore)
	}

	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b.queue.Start(ctx)
	runBackfillToCompletion := func(label string) {
		t.Helper()
		started, sErr := b.StartBackfill(ctx)
		if sErr != nil || len(started) != 1 {
			t.Fatalf("%s StartBackfill: started=%+v err=%v", label, started, sErr)
		}
		deadline := time.Now().Add(20 * time.Second)
		for {
			list := b.ListCacheQueue()
			if len(list) == 1 && list[0].Status == CacheQueueCompleted {
				break
			}
			if len(list) == 1 && (list[0].Status == CacheQueueStopped || list[0].Status == CacheQueuePaused) {
				t.Fatalf("%s backfill halted unexpectedly: %+v", label, list[0])
			}
			if time.Now().After(deadline) {
				raw, _ := json.Marshal(list)
				t.Fatalf("%s timed out waiting for backfill; queues=%s", label, string(raw))
			}
			if _, ok := clock.AdvanceToNextTimer(); !ok {
				time.Sleep(15 * time.Millisecond)
			}
		}
	}

	runBackfillToCompletion("phase1-removeWM-false")

	if osLargeHits.Load() != 0 {
		t.Fatalf("Phase 1 (removeWM=false) must make 0 /oslarge/ requests, got %d", osLargeHits.Load())
	}
	afterLow1, _, _ := b.lib.GetItem("weibo:dynamic:" + midLowImg)
	if afterLow1.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		afterLow1.WeiboNoWMState != library.WeiboNoWMStatePending ||
		afterLow1.NotePages[0].Width != 1080 || afterLow1.NotePages[0].Height != 1920 ||
		afterLow1.NotePages[0].NoWatermark != "" {
		t.Fatalf("Item 1 after removeWM=false backfill unexpected: std=%d state=%q pages=%+v",
			afterLow1.CacheStandardVersion, afterLow1.WeiboNoWMState, afterLow1.NotePages)
	}
	afterMix1, _, _ := b.lib.GetItem("weibo:dynamic:" + midMixCov)
	mixCovMF, hasMixCov := weiboFindMediaFileByRole(afterMix1.Media, "cover")
	if afterMix1.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		afterMix1.WeiboNoWMState != library.WeiboNoWMStatePending ||
		!hasMixCov || mixCovMF.Width != 1080 || mixCovMF.Height != 1920 ||
		afterMix1.NotePages[0].NoWatermark != "" {
		tasks, _ := b.dl.ListTasks()
		confs, _ := b.ListCacheConflicts()
		t.Fatalf("Item 2 mixed cover after removeWM=false backfill unexpected: std=%d state=%q cov=%+v pages=%+v tasks=%+v confs=%+v",
			afterMix1.CacheStandardVersion, afterMix1.WeiboNoWMState, mixCovMF, afterMix1.NotePages, tasks, confs)
	}
	afterTierA1, _, _ := b.lib.GetItem("weibo:dynamic:" + midTierA)
	if afterTierA1.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		afterTierA1.WeiboNoWMState != library.WeiboNoWMStatePending ||
		len(afterTierA1.Links) != 1 {
		t.Fatalf("Item 4 Tier A after removeWM=false backfill unexpected: std=%d state=%q links=%+v",
			afterTierA1.CacheStandardVersion, afterTierA1.WeiboNoWMState, afterTierA1.Links)
	}

	// Convergence check under removeWM=false: 2nd BackfillSummary MUST return 0!
	sumOffAfter, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary(removeWM=false after): %v", err)
	}
	if sumOffAfter.TotalItems != 0 {
		t.Fatalf("removeWM=false did not converge to 0 after backfill: %+v", sumOffAfter)
	}

	// Phase 2: Toggle WeiboRemoveWatermark = true!
	// Must automatically catch all 3 v6+pending items via Fast CDN Bucket B (0 statuses/show calls!)
	// while NEVER catching legacy v5 item (WeiboNoWMState=="").
	cfg.WeiboRemoveWatermark = true
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}

	// Verify inspectWeiboCachedPostDeferred catches v6+pending Item 1 and skips legacy v5 Item 3.
	postLow, err := b.weibo.GetPost(ctx, midLowImg)
	if err != nil {
		t.Fatalf("GetPost(midLowImg): %v", err)
	}
	if dec := b.inspectWeiboCachedPostDeferred(*postLow, afterLow1, QueueOriginFullCache); dec.action != inspectEnqueue {
		t.Fatalf("inspectWeiboCachedPostDeferred(v6+pending, removeWM=true) = %+v, want inspectEnqueue", dec)
	}
	postLeg, err := b.weibo.GetPost(ctx, midLegV5)
	if err != nil {
		t.Fatalf("GetPost(midLegV5): %v", err)
	}
	if dec := b.inspectWeiboCachedPostDeferred(*postLeg, legItem, QueueOriginFullCache); dec.action != inspectSkipNoOp {
		t.Fatalf("inspectWeiboCachedPostDeferred(legacy v5, removeWM=true) = %+v, want inspectSkipNoOp", dec)
	}

	sumOnBefore, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary(removeWM=true before): %v", err)
	}
	if sumOnBefore.WeiboMissingNoWM != 3 || sumOnBefore.WeiboFastCDNCandidates != 3 || sumOnBefore.TotalItems != 3 {
		t.Fatalf("toggling removeWM=true must catch 3 v6+pending items in Fast CDN Bucket B (excluding legacy v5), got %+v", sumOnBefore)
	}

	showCallsBeforePhase2 := showCalls.Load()
	runBackfillToCompletion("phase2-removeWM-true")

	if showCalls.Load() != showCallsBeforePhase2 {
		t.Fatalf("Phase 2 Bucket B fast CDN must make 0 statuses/show calls, got %d new calls", showCalls.Load()-showCallsBeforePhase2)
	}
	if legV5Hits.Load() != 0 {
		t.Fatalf("legacy v5 404 item must receive 0 CDN requests, got %d", legV5Hits.Load())
	}

	afterLow2, _, _ := b.lib.GetItem("weibo:dynamic:" + midLowImg)
	if afterLow2.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		afterLow2.WeiboNoWMState != library.WeiboNoWMStateChecked ||
		afterLow2.NotePages[0].NoWatermark != "images/01_nowm.jpg" {
		t.Fatalf("Item 1 after Phase 2 unexpected: std=%d state=%q pages=%+v",
			afterLow2.CacheStandardVersion, afterLow2.WeiboNoWMState, afterLow2.NotePages)
	}
	afterMix2, _, _ := b.lib.GetItem("weibo:dynamic:" + midMixCov)
	if afterMix2.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		afterMix2.WeiboNoWMState != library.WeiboNoWMStateChecked ||
		afterMix2.NotePages[0].NoWatermark != "" {
		t.Fatalf("Item 2 (404 /oslarge/) after Phase 2 must preserve v6 and mark checked, got std=%d state=%q pages=%+v",
			afterMix2.CacheStandardVersion, afterMix2.WeiboNoWMState, afterMix2.NotePages)
	}
	afterTierA2, _, _ := b.lib.GetItem("weibo:dynamic:" + midTierA)
	if afterTierA2.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		afterTierA2.WeiboNoWMState != library.WeiboNoWMStateChecked ||
		afterTierA2.NotePages[0].NoWatermark != "images/01_nowm.jpg" {
		t.Fatalf("Item 4 after Phase 2 unexpected: std=%d state=%q pages=%+v",
			afterTierA2.CacheStandardVersion, afterTierA2.WeiboNoWMState, afterTierA2.NotePages)
	}

	// Final convergence under removeWM=true: BackfillSummary MUST return 0!
	sumOnAfter, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary(removeWM=true after): %v", err)
	}
	if sumOnAfter.TotalItems != 0 {
		t.Fatalf("removeWM=true did not converge to 0 after Fast CDN backfill: %+v", sumOnAfter)
	}
}

func TestWeiboTier0SkipAutoRecheckAndOfflineStampNeverFabricatesChecked(t *testing.T) {
	t.Parallel()
	// 1. weiboCanStampV4Tier0 MUST refuse items with active versioned SkipAutoRecheck regardless of removeWM,
	//    while allowing version-released items (older SkipAutoRecheckVersion < current standard) when removeWM == false.
	skipMeta := library.ItemMetadata{
		Version:                1,
		ID:                     "dynamic:5099800000000031",
		Site:                   "weibo",
		Kind:                   "dynamic",
		Status:                 "complete",
		CacheStandardVersion:   2,
		SkipAutoRecheck:        true,
		SkipAutoRecheckVersion: library.WeiboCacheStandardVersion,
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "skip_pic_01", Image: "images/01.jpg", Width: 1200, Height: 1600},
		},
	}
	if weiboCanStampV4Tier0(skipMeta, false, 0) || weiboCanStampV4Tier0(skipMeta, true, 0) {
		t.Fatal("weiboCanStampV4Tier0 must return false when versioned SkipAutoRecheck is active")
	}
	releasedMeta := skipMeta
	releasedMeta.SkipAutoRecheckVersion = library.WeiboCacheStandardVersion - 1
	if !weiboCanStampV4Tier0(releasedMeta, false, 0) {
		t.Fatal("weiboCanStampV4Tier0 must allow version-released item when removeWM=false")
	}
	if weiboCanStampV4Tier0(releasedMeta, true, 0) {
		t.Fatal("weiboCanStampV4Tier0 must still refuse version-released item missing NoWM when removeWM=true")
	}

	// 2. stampWeiboStandardAndNoWMState on a < v3 static-image item missing NoWM NEVER fabricates "checked";
	//    it MUST stamp v6 + "pending" so toggling WeiboRemoveWatermark=true later still catches it.
	v2Missing := skipMeta
	v2Missing.SkipAutoRecheck = false
	v2Missing.SkipAutoRecheckVersion = 0
	stampWeiboStandardAndNoWMState(&v2Missing)
	if v2Missing.CacheStandardVersion != library.WeiboCacheStandardVersion || v2Missing.WeiboNoWMState != library.WeiboNoWMStatePending {
		t.Fatalf("offline stamp on <v3 missing-NoWM static post must produce v6+pending, got std=%d state=%q",
			v2Missing.CacheStandardVersion, v2Missing.WeiboNoWMState)
	}
	if !library.WeiboNeedsNoWMBackfill(v2Missing, true) {
		t.Fatal("offline-stamped v6+pending item must still need NoWM backfill when removeWM=true")
	}

	// 3. stampWeiboStandardAndNoWMState on a legacy v5 static-image item (WeiboNoWMAlreadyEvaluated==true)
	//    preserves evaluated status by stamping v6 + "checked".
	v5Legacy := v2Missing
	v5Legacy.CacheStandardVersion = 5
	v5Legacy.WeiboNoWMState = ""
	stampWeiboStandardAndNoWMState(&v5Legacy)
	if v5Legacy.CacheStandardVersion != library.WeiboCacheStandardVersion || v5Legacy.WeiboNoWMState != library.WeiboNoWMStateChecked {
		t.Fatalf("offline stamp on legacy v5 static post must produce v6+checked, got std=%d state=%q",
			v5Legacy.CacheStandardVersion, v5Legacy.WeiboNoWMState)
	}

	// 4. stampWeiboStandardAndNoWMState on a < v3 static-image item whose slots already have NoWM stamps v6 + "checked".
	v2HasNoWM := skipMeta
	v2HasNoWM.SkipAutoRecheck = false
	v2HasNoWM.SkipAutoRecheckVersion = 0
	v2HasNoWM.NotePages = []library.NotePageRecord{
		{Index: 1, Kind: "image", MediaID: "has_nowm_01", Image: "images/01.jpg", NoWatermark: "images/01_nowm.jpg", Width: 1200, Height: 1600},
	}
	stampWeiboStandardAndNoWMState(&v2HasNoWM)
	if v2HasNoWM.CacheStandardVersion != library.WeiboCacheStandardVersion || v2HasNoWM.WeiboNoWMState != library.WeiboNoWMStateChecked {
		t.Fatalf("offline stamp on <v3 static post with existing NoWM must produce v6+checked, got std=%d state=%q",
			v2HasNoWM.CacheStandardVersion, v2HasNoWM.WeiboNoWMState)
	}

	// 5. stampWeiboStandardAndNoWMState on a pure video post (zero static slots) stamps v6 and leaves WeiboNoWMState == "".
	v2Video := library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:5099800000000032",
		Site:                 "weibo",
		Kind:                 "dynamic",
		Status:               "complete",
		CacheStandardVersion: 2,
		DouyinVideo:          &library.DouyinVideoInfo{MediaID: "1034:5099800000000032", File: "video.mp4", Width: 1920, Height: 1080},
	}
	stampWeiboStandardAndNoWMState(&v2Video)
	if v2Video.CacheStandardVersion != library.WeiboCacheStandardVersion || v2Video.WeiboNoWMState != "" {
		t.Fatalf("offline stamp on pure video post must produce v6+\"\", got std=%d state=%q",
			v2Video.CacheStandardVersion, v2Video.WeiboNoWMState)
	}
}

// TestWeiboQualityScanBoundedDirChecksAndBackfillSummaryMemoization verifies
// Issue #258:
//  1. Multi-image Weibo backfill scanning validates each itemDir at most once
//     via the read-path ancestor cache (O(items), never O(images * path_depth)).
//  2. Zero-I/O manifest fast triggers catch compressed URLs and known low-res
//     manifest widths without touching disk, while lied-dim high-res manifests
//     and v6 placeholder GIFs are still 100% caught.
//  3. BackfillSummary memoizes unchanged scans (0 extra disk dir checks) and
//     invalidates immediately on MutationSeq, WeiboRemoveWatermark, subscription
//     membership, or clock TTL changes.
func TestWeiboQualityScanBoundedDirChecksAndBackfillSummaryMemoization(t *testing.T) {
	const uid = "100258"
	clock := newFakeQueueClock(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC))
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	cfg := b.GetSettings()
	cfg.WeiboRemoveWatermark = false
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}

	jpg1200 := makeServiceTestJPEG(t, 1200, 1600, color.RGBA{R: 50, G: 130, B: 200, A: 255})
	jpg720 := makeServiceTestJPEG(t, 720, 1280, color.RGBA{R: 130, G: 90, B: 60, A: 255})
	portraitPH := makeServiceGrayPlaceholderGIF(t, 360, 480, 1)

	// Seed 6 clean < v6 items each with 9 high-res 1200x1600 images (54 images total).
	var firstDir string
	for idx := 1; idx <= 6; idx++ {
		mid := fmt.Sprintf("50998600000000%02d", idx)
		dir := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", mid)
		if firstDir == "" {
			firstDir = dir
		}
		var media []library.MediaFile
		var pages []library.NotePageRecord
		for img := 1; img <= 9; img++ {
			rel := fmt.Sprintf("images/%02d.jpg", img)
			mf := writeVerifiedLocalFile(t, dir, rel, jpg1200, "image", 1200, 1600, 0)
			mf.Source = fmt.Sprintf("https://wx1.sinaimg.cn/large/clean_%02d_%02d.jpg", idx, img)
			media = append(media, mf)
			pages = append(pages, library.NotePageRecord{
				Index: img, Kind: "image", MediaID: fmt.Sprintf("clean_%02d_%02d", idx, img),
				Image: rel, Width: 1200, Height: 1600,
			})
		}
		if _, err := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, ID: "dynamic:" + mid, Site: "weibo", Kind: "dynamic", Status: "complete",
			Title: fmt.Sprintf("多图洁净样本 #%d", idx), Text: fmt.Sprintf("多图洁净样本 #%d", idx),
			CacheStandardVersion: 5,
			Author:               library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
			Media:                media,
			NotePages:            pages,
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Seed 1 lied-dim item: manifest claims 2048x3640, disk JPEG is actually 720x1280.
	liedMid := "5099860000000101"
	liedDir := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", liedMid)
	liedMF := writeVerifiedLocalFile(t, liedDir, "images/01.jpg", jpg720, "image", 2048, 3640, 0)
	liedMF.Source = "https://wx1.sinaimg.cn/large/lied_258.jpg"
	if _, err := b.lib.SaveItem(liedDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + liedMid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "虚标高宽低清图", Text: "虚标高宽低清图", CacheStandardVersion: 5,
		Author:    library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		Media:     []library.MediaFile{liedMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "lied_258", Image: "images/01.jpg", Width: 2048, Height: 3640}},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed 1 manifest-fast-trigger item: manifest width 720 (should trigger with 0 disk dir checks!).
	fastMid := "5099860000000102"
	fastDir := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", fastMid)
	fastMF := writeVerifiedLocalFile(t, fastDir, "images/01.jpg", jpg720, "image", 720, 1280, 0)
	fastMF.Source = "https://wx1.sinaimg.cn/large/fast_720.jpg"
	fastItem, err := b.lib.SaveItem(fastDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + fastMid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "清单快筛720图", Text: "清单快筛720图", CacheStandardVersion: 5,
		Author:    library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		Media:     []library.MediaFile{fastMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "fast_720", Image: "images/01.jpg", Width: 720, Height: 1280}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed 1 v6 portrait 360x480 placeholder GIF item (must still be caught even at v6!).
	phMid := "5099860000000103"
	phDir := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", phMid)
	phMF := writeVerifiedLocalFile(t, phDir, "images/01.gif", portraitPH, "image", 1080, 1440, 0)
	if _, err := b.lib.SaveItem(phDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + phMid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "v6占位动图检测", Text: "v6占位动图检测", CacheStandardVersion: library.WeiboCacheStandardVersion,
		Author:    library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		Media:     []library.MediaFile{phMF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "ph_258", Image: "images/01.gif", Width: 1080, Height: 1440}},
	}); err != nil {
		t.Fatal(err)
	}

	// Verify manifest-fast-trigger item needs 0 dir-link checks!
	beforeFast := library.DirLinkCheckCount()
	if !weiboNeedsQualityBackfill(fastItem, false) {
		t.Fatal("manifest 720px item must trigger weiboNeedsQualityBackfill")
	}
	if checks := library.DirLinkCheckCount() - beforeFast; checks != 0 {
		t.Fatalf("manifest fast-trigger item ran %d dir-link checks, want 0", checks)
	}

	// Warm shared parent directory (posts/) via one read validation, then run BackfillSummary.
	if _, err := library.ValidateItemDirRead(firstDir); err != nil {
		t.Fatalf("warm parent dir cache: %v", err)
	}
	beforeScan := library.DirLinkCheckCount()
	sum1, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary #1: %v", err)
	}
	scanChecks := library.DirLinkCheckCount() - beforeScan
	if sum1.WeiboQualityItems != 3 || sum1.TotalItems != 3 {
		t.Fatalf("BackfillSummary #1 = %+v, want WeiboQualityItems=3 TotalItems=3", sum1)
	}
	// 6 clean 9-image items + 1 lied-dim item + 1 v6 placeholder GIF item = 8 disk-inspected items
	// (fastMid = 0 checks); previously 57 images * ~9 ancestor levels = 500+ checks!
	if scanChecks != 8 {
		t.Fatalf("BackfillSummary #1 performed %d dir-link checks across 9 items (57 images), want 8 (1 per disk-inspected item)", scanChecks)
	}

	// Immediate repeat BackfillSummary hits memoized cache -> 0 dir-link checks!
	beforeCached := library.DirLinkCheckCount()
	sum2, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary #2: %v", err)
	}
	if sum2 != sum1 {
		t.Fatalf("memoized BackfillSummary mismatch: got %+v, want %+v", sum2, sum1)
	}
	if checks := library.DirLinkCheckCount() - beforeCached; checks != 0 {
		t.Fatalf("memoized BackfillSummary ran %d dir-link checks, want 0", checks)
	}

	// Toggling WeiboRemoveWatermark immediately invalidates memoization!
	cfg.WeiboRemoveWatermark = true
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}
	sumOn, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary(removeWM=true): %v", err)
	}
	// Turning removeWM=true keeps quality=3 (none of these v5 items had Pending NoWM;
	// add a v2 item missing NoWM below to verify MutationSeq invalidation too).
	if sumOn.WeiboQualityItems != 3 {
		t.Fatalf("BackfillSummary(removeWM=true) = %+v, want WeiboQualityItems=3", sumOn)
	}

	// Adding a new v2 item bumps MutationSeq -> immediately invalidates cache!
	v2Mid := "5099860000000104"
	v2Dir := filepath.Join(b.lib.CacheDir(), "weibo", uid, "posts", v2Mid)
	v2MF := writeVerifiedLocalFile(t, v2Dir, "images/01.jpg", jpg1200, "image", 1200, 1600, 0)
	if _, err := b.lib.SaveItem(v2Dir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + v2Mid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "新入库v2缺无水印", Text: "新入库v2缺无水印", CacheStandardVersion: 2,
		Author:    library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成博主"},
		Media:     []library.MediaFile{v2MF},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 1200, Height: 1600}},
	}); err != nil {
		t.Fatal(err)
	}
	sumAfterSave, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary(after SaveItem): %v", err)
	}
	if sumAfterSave.WeiboMissingNoWM != 1 || sumAfterSave.TotalItems != 4 {
		t.Fatalf("MutationSeq did not invalidate BackfillSummary cache: got %+v, want MissingNoWM=1 Total=4", sumAfterSave)
	}

	// Subscribing to the author changes subscribedWeiboUIDFingerprint -> immediately invalidates cache!
	if _, err := b.subs.Create("合成博主", "", []subscription.AccountRef{{Site: "weibo", UID: uid, Name: "合成博主"}}, subscription.SubRules{}); err != nil {
		t.Fatal(err)
	}
	sumAfterSub, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary(after subscribe): %v", err)
	}
	if sumAfterSub.WeiboSubscribedCount != 1 {
		t.Fatalf("subscription change did not invalidate BackfillSummary cache: got %+v, want WeiboSubscribedCount=1", sumAfterSub)
	}

	// Advancing clock past backfillSummaryCacheTTL forces fresh re-scan.
	clock.Advance(backfillSummaryCacheTTL + time.Second)
	beforeTTL := library.DirLinkCheckCount()
	if _, err := b.BackfillSummary(); err != nil {
		t.Fatalf("BackfillSummary(after TTL): %v", err)
	}
	if checks := library.DirLinkCheckCount() - beforeTTL; checks == 0 {
		t.Fatal("expected BackfillSummary after TTL expiry to re-scan instead of serving stale cache")
	}
}
