package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/color"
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
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/subscription"
)

func TestWeiboStandaloneVideoPlanMirrorContractAndQualityInspection(t *testing.T) {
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
