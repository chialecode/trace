package service

import (
	"context"
	"encoding/json"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/testutil"
)

func TestDEC096BilibiliOldVideoChaptersBackfillZeroPlayURLAndUnavailableAntiLoop(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	var (
		viewCalls         atomic.Int32
		playURLCalls      atomic.Int32
		playerV2Calls     atomic.Int32
		subtitleBodyCalls atomic.Int32
		srvURL            string
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/3001":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, `<html><script id="__RENDER_DATA__" type="application/json">%7B%22access_id%22%3A%22synth_webid%22%7D</script></html>`)
		case "/x/space/wbi/arc/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"page": map[string]any{"pn": 1, "ps": 30, "count": 2},
					"list": map[string]any{
						"vlist": []map[string]any{
							{"bvid": "BV1chap000001", "aid": 101, "title": "旧视频补分段跳转", "description": "简介", "length": "02:00", "created": nowStart.Add(-30 * 24 * time.Hour).Unix(), "mid": 3001, "author": "UP"},
							{"bvid": "BV1dead000002", "aid": 102, "title": "已失效视频防循环", "description": "简介", "length": "01:00", "created": nowStart.Add(-30 * 24 * time.Hour).Unix(), "mid": 3001, "author": "UP"},
						},
					},
				},
			})
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			viewCalls.Add(1)
			bvid := r.URL.Query().Get("bvid")
			if bvid == "BV1dead000002" {
				_, _ = fmt.Fprint(w, `{"code":-404,"message":"啥都木有"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      101,
					"title":    "旧视频补分段跳转",
					"desc":     "简介",
					"pubdate":  nowStart.Add(-30 * 24 * time.Hour).Unix(),
					"duration": 120,
					"owner":    map[string]any{"mid": 3001, "name": "UP"},
					"pages": []map[string]any{
						{"cid": 30101, "page": 1, "part": "P1", "duration": 60},
						{"cid": 30102, "page": 2, "part": "P2", "duration": 60},
					},
				},
			})
		case "/x/player/wbi/playurl":
			playURLCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"code":-404,"message":"unexpected PlayURL call"}`)
		case "/x/player/wbi/v2":
			playerV2Calls.Add(1)
			bvid := r.URL.Query().Get("bvid")
			cidVal, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			chTitle := "P1 核心分段"
			if cidVal == 30102 {
				chTitle = "P2 结尾总结"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": bvid,
					"cid":  cidVal,
					"subtitle": map[string]any{
						"subtitles": []map[string]any{
							{"lan": "zh-CN", "lan_doc": "中文", "subtitle_url": srvURL + "/sub/zh.json"},
						},
					},
					"view_points": []map[string]any{
						{"type": 2, "from": 0, "to": 60, "content": chTitle},
					},
				},
			})
		case "/sub/zh.json":
			subtitleBodyCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"body":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()
	srvURL = biliSrv.URL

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
	testutil.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	testutil.NoError(t, b.dl.Start(ctx))
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_096; bili_jct=csrf_096; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.SaveCover = false
	curSet.Download.VideoQuality = "best"
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Verify 116 (1080P60) with unprobed BestVideo is NOT falsely treated as ceiling under "best".
	meta116 := library.ItemMetadata{
		Site: "bilibili", Kind: "video", Status: "complete",
		PubTs:                nowStart.Add(-30 * 24 * time.Hour).Unix(),
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Parts: []library.VideoPartRecord{{
			CID: 9901, Page: 1, File: "P01.mp4",
			Video: library.PartVideoInfo{Quality: 116, QualityName: "1080P60"},
			Audio: library.PartAudioInfo{Quality: 30280},
		}},
	}
	if bilibiliVideoAtCeiling(meta116, curSet.Download, nowStart) {
		t.Fatal("qn=116 (1080P60) with unprobed BestVideo must NOT be treated as ceiling under VideoQuality=best")
	}

	// Seed v2 2P video at probed stream ceiling (BestVideo=80, ProbedAt set) lacking chapters.
	dir1 := filepath.Join(b.lib.CacheDir(), "bilibili", "3001", "videos", "BV1chap000001")
	p1mf := writeVerifiedLocalFile(t, dir1, "P01.mp4", []byte("OLD_V2_P1"), "video", 1920, 1080, 60)
	p2mf := writeVerifiedLocalFile(t, dir1, "P02.mp4", []byte("OLD_V2_P2"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(dir1, library.ItemMetadata{
		Version: 1, ID: "video:BV1chap000001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "旧视频补分段跳转", Desc: "简介", PubTs: nowStart.Add(-30 * 24 * time.Hour).Unix(), Duration: 120,
		CacheStandardVersion: 2,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 3001, UID: "3001", Name: "UP"},
		Media:                []library.MediaFile{p1mf, p2mf},
		Parts: []library.VideoPartRecord{
			{
				CID: 30101, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped",
				Video:     library.PartVideoInfo{Quality: 80},
				Audio:     library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280, ProbedAt: nowStart.Add(-15 * 24 * time.Hour).Format(time.RFC3339)},
			},
			{
				CID: 30102, Page: 2, Title: "P2", Duration: 60, File: "P02.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped",
				Video:     library.PartVideoInfo{Quality: 80},
				Audio:     library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280, ProbedAt: nowStart.Add(-15 * 24 * time.Hour).Format(time.RFC3339)},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed v2 unavailable (-404) video with no RecheckedAt yet.
	dir2 := filepath.Join(b.lib.CacheDir(), "bilibili", "3001", "videos", "BV1dead000002")
	deadMF := writeVerifiedLocalFile(t, dir2, "P01.mp4", []byte("DEAD_V1_KEEP"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(dir2, library.ItemMetadata{
		Version: 1, ID: "video:BV1dead000002", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "已失效视频防循环", Desc: "简介", PubTs: nowStart.Add(-30 * 24 * time.Hour).Unix(), Duration: 60,
		CacheStandardVersion: 2,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 3001, UID: "3001", Name: "UP"},
		Media:                []library.MediaFile{deadMF},
		Parts: []library.VideoPartRecord{{
			CID: 30201, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped",
			Video: library.PartVideoInfo{Quality: 80}, Audio: library.PartAudioInfo{Quality: 30280},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	b.queue.Start(ctx)
	q1, err := b.EnqueueCacheQueue(ctx, CacheQueueRequest{Site: "bilibili", List: "videos", User: "3001", Origin: QueueOriginFullCache})
	testutil.NoError(t, err)
	d1, _ := clock.WaitForPendingTimer(t, 20*time.Second)
	clock.Advance(d1)
	waitQueuePredicate(t, b, q1.ID, "sweep 1 completed", func(qt CacheQueueTask) bool {
		return qt.Status == CacheQueueCompleted
	})

	if playURLCalls.Load() != 0 {
		t.Fatalf("expected 0 PlayURL calls for ceiling chapters-only backfill, got %d", playURLCalls.Load())
	}
	if subtitleBodyCalls.Load() != 0 {
		t.Fatalf("expected 0 subtitle body downloads when SaveSubtitles=false, got %d", subtitleBodyCalls.Load())
	}
	if viewCalls.Load() != 2 || playerV2Calls.Load() != 2 {
		t.Fatalf("expected viewCalls=2 and playerV2Calls=2 (P1+P2), got view=%d v2=%d", viewCalls.Load(), playerV2Calls.Load())
	}

	gotChap, _, err := b.GetLibraryItem("bilibili:video:BV1chap000001")
	testutil.NoError(t, err)
	if gotChap.CacheStandardVersion != library.BilibiliVideoStandardVersion || gotChap.RemotePartCount != 2 ||
		len(gotChap.Parts) != 2 || len(gotChap.Parts[0].Chapters) != 1 || len(gotChap.Parts[1].Chapters) != 1 {
		t.Fatalf("expected v3 + chapters on P1 & P2, got %+v", gotChap)
	}
	gotDead, _, err := b.GetLibraryItem("bilibili:video:BV1dead000002")
	testutil.NoError(t, err)
	if gotDead.RecheckedAt == "" || gotDead.CacheStandardVersion != 2 {
		t.Fatalf("unavailable video must stamp RecheckedAt while keeping v2 untouched, got std=%d rechecked=%q",
			gotDead.CacheStandardVersion, gotDead.RecheckedAt)
	}
	if rawDead, _ := os.ReadFile(filepath.Join(dir2, "P01.mp4")); string(rawDead) != "DEAD_V1_KEEP" {
		t.Fatalf("unavailable video local file was modified: %q", string(rawDead))
	}

	// Second sweep 1 hour later: BV1chap000001 skips at Gate B (v3 + ceiling) and BV1dead000002 skips at Gate C (7d cooldown) -> ZERO API probes!
	clock.Advance(1 * time.Hour)
	viewBefore := viewCalls.Load()
	v2Before := playerV2Calls.Load()
	q2, err := b.EnqueueCacheQueue(ctx, CacheQueueRequest{Site: "bilibili", List: "videos", User: "3001", Origin: QueueOriginFullCache})
	testutil.NoError(t, err)
	waitQueuePredicate(t, b, q2.ID, "sweep 2 completed", func(qt CacheQueueTask) bool {
		return qt.Status == CacheQueueCompleted
	})
	if viewCalls.Load() != viewBefore || playURLCalls.Load() != 0 || playerV2Calls.Load() != v2Before {
		t.Fatalf("second sweep must make 0 probes (Gate B + Gate C anti-loop), got +view=%d playurl=%d +v2=%d",
			viewCalls.Load()-viewBefore, playURLCalls.Load(), playerV2Calls.Load()-v2Before)
	}
}

func TestDEC096BilibiliPeriodicFullCacheAutoIncludesDynamicsAndInspect(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/x/web-interface/nav" {
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试用户"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer biliSrv.Close()

	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1, AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	defer func() { _ = b.Close() }()
	ctx := context.Background()
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_dyn; bili_jct=csrf_dyn; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}

	// Sub A (mid=2001): has dynamic auto-cache tag (TagCacheDraw) + full_cache -> should enqueue videos + dynamics.
	if _, err := b.subs.Create("UP动态标签", "", []subscription.AccountRef{{Site: "bilibili", UID: "2001", Name: "UP1"}},
		subscription.SubRules{FullCache: true, AutoCache: subscription.AutoCacheRule{Enabled: true, Types: []string{"draw"}}}); err != nil {
		t.Fatal(err)
	}
	// Sub B (mid=2002): video-only tags, BUT has local cached dynamic -> should enqueue videos + dynamics.
	if _, err := b.subs.Create("UP本地动态", "", []subscription.AccountRef{{Site: "bilibili", UID: "2002", Name: "UP2"}},
		subscription.SubRules{FullCache: true, AutoCache: subscription.AutoCacheRule{Enabled: true, Types: []string{"video"}}}); err != nil {
		t.Fatal(err)
	}
	dynDir := filepath.Join(b.lib.CacheDir(), "bilibili", "2002", "dynamics", "9200201")
	dynImgMF := writeVerifiedLocalFile(t, dynDir, "images/01.jpg", makeServiceTestJPEG(t, 16, 16, color.RGBA{10, 80, 120, 255}), "image", 16, 16, 0)
	dynImgMF.Source = "https://i0.hdslb.com/bfs/new_dyn/picA.jpg"
	if _, err := b.lib.SaveItem(dynDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:9200201", Site: "bilibili", Kind: "dynamic", Status: "complete",
		Title: "旧动态", Text: "查看链接 (https://example.com/old)",
		CacheStandardVersion: 2,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 2002, UID: "2002", Name: "UP2"},
		Media:                []library.MediaFile{dynImgMF},
	}); err != nil {
		t.Fatal(err)
	}
	// Sub C (mid=2003): video-only tags AND no local cached dynamic -> should enqueue videos ONLY.
	if _, err := b.subs.Create("UP仅视频", "", []subscription.AccountRef{{Site: "bilibili", UID: "2003", Name: "UP3"}},
		subscription.SubRules{FullCache: true, AutoCache: subscription.AutoCacheRule{Enabled: true, Types: []string{"video"}}}); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC()
	// Run 3 sweeps (clearing queue between accounts since Bilibili allows 1 active account per sweep).
	seenLists := map[string][]string{}
	for range 3 {
		started := b.startDueFullCacheSweeps(ctx, now)
		if len(started) == 0 {
			break
		}
		tasks := b.ListCacheQueue()
		for _, tk := range tasks {
			if tk.Status == CacheQueueCompleted || tk.Status == CacheQueueStopped {
				continue
			}
			seenLists[tk.User] = append(seenLists[tk.User], tk.List)
			_, _ = b.CancelCacheQueue(tk.ID)
			_ = b.RemoveCacheQueue(tk.ID)
		}
	}
	if strings.Join(seenLists["2001"], ",") != "videos,dynamics" {
		t.Fatalf("UP 2001 (TagCacheDraw) lists = %v, want [videos dynamics]", seenLists["2001"])
	}
	if strings.Join(seenLists["2002"], ",") != "videos,dynamics" {
		t.Fatalf("UP 2002 (existing local dynamic) lists = %v, want [videos dynamics]", seenLists["2002"])
	}
	if strings.Join(seenLists["2003"], ",") != "videos" {
		t.Fatalf("UP 2003 (video-only, no local dynamic) lists = %v, want [videos]", seenLists["2003"])
	}

	// Verify Bilibili dynamic deferred lock-free Tier 0 postInspect + missing orig.json + path-aligned motion + linked video check.
	savedDyn, _, _ := b.GetLibraryItem("bilibili:dynamic:9200201")
	remoteDyn := bilibili.DynamicItem{
		ID: "9200201", Title: "旧动态", Text: "查看链接",
		Images: []bilibili.DynamicMedia{{URL: "https://i0.hdslb.com/bfs/new_dyn/picA.jpg"}},
	}
	dec := b.inspectBilibiliCachedDynamicDeferred(remoteDyn, savedDyn, QueueOriginFullCache)
	if dec.action != inspectSkipNoOp || dec.postInspect == nil {
		t.Fatalf("expected inspectSkipNoOp with deferred postInspect for Tier 0 Bilibili dynamic, got %+v", dec)
	}
	// Before calling postInspect, disk manifest must still be v2 with empty AssetIDs (lock-free guarantee).
	before, _, _ := b.GetLibraryItem("bilibili:dynamic:9200201")
	if before.CacheStandardVersion != 2 || len(before.AssetIDs) != 0 {
		t.Fatalf("Tier 0 must NOT write before postInspect runs, got std=%d assets=%v", before.CacheStandardVersion, before.AssetIDs)
	}
	dec.postInspect()
	after, _, _ := b.GetLibraryItem("bilibili:dynamic:9200201")
	if after.CacheStandardVersion != library.BilibiliDynamicStandardVersion || len(after.AssetIDs) != 1 || len(after.Links) == 0 {
		t.Fatalf("postInspect did not backfill v3/AssetIDs/Links, got std=%d assets=%v links=%+v",
			after.CacheStandardVersion, after.AssetIDs, after.Links)
	}

	// Missing orig.json -> inspectEnqueue.
	remoteWithOrig := remoteDyn
	remoteWithOrig.Origin = &bilibili.DynamicItem{ID: "888001", Text: "原动态"}
	if dOrig := b.inspectBilibiliCachedDynamicDeferred(remoteWithOrig, after, QueueOriginFullCache); dOrig.action != inspectEnqueue {
		t.Fatalf("missing orig.json must trigger inspectEnqueue, got %+v", dOrig)
	}

	// Linked video below BilibiliVideoStandardVersion -> inspectEnqueue with CacheLinkedVideos=true.
	vidDir := filepath.Join(b.lib.CacheDir(), "bilibili", "2002", "videos", "BV1link000001")
	vmf := writeVerifiedLocalFile(t, vidDir, "P01.mp4", []byte("LINKED_VID"), "video", 1920, 1080, 10)
	if _, err := b.lib.SaveItem(vidDir, library.ItemMetadata{
		Version: 1, ID: "video:BV1link000001", Site: "bilibili", Kind: "video", Status: "complete",
		CacheStandardVersion: 2,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 2002, UID: "2002", Name: "UP2"},
		Media:                []library.MediaFile{vmf},
		Parts:                []library.VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
	}); err != nil {
		t.Fatal(err)
	}
	afterWithVid := after
	afterWithVid.Videos = []string{"video:BV1link000001"}
	remoteWithLinked := remoteDyn
	remoteWithLinked.Videos = []bilibili.DynamicVideoRef{{BVID: "BV1link000001"}}
	if dLink := b.inspectBilibiliCachedDynamicDeferred(remoteWithLinked, afterWithVid, QueueOriginFullCache); dLink.action != inspectProbePaced || dLink.enqueue == nil {
		t.Fatalf("linked video < v3 must trigger inspectProbePaced with probe enqueue, got %+v", dLink)
	}
}

func TestDEC096DouyinInspectionAntiLoopBitrateAndLockFreePostInspect(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	testutil.NoError(t, err)
	defer func() { _ = b.Close() }()

	// 1. OriginalState="unavailable" stops infinite original retry + Tier 0 postInspect runs lock-free.
	dyDir := filepath.Join(b.lib.CacheDir(), "douyin", "abc123456789", "works", "7509600000000001")
	vmf := writeVerifiedLocalFile(t, dyDir, "video.mp4", []byte("DY_MP4"), "video", 1080, 1920, 10)
	covMF := writeVerifiedLocalFile(t, dyDir, "cover.jpg", makeServiceTestJPEG(t, 16, 16, color.RGBA{10, 20, 30, 255}), "cover", 16, 16, 0)
	savedDY, err := b.lib.SaveItem(dyDir, library.ItemMetadata{
		Version: 1, ID: "video:7509600000000001", Site: "douyin", Kind: "video", Status: "complete",
		Title: "原画不可用抖音视频", Desc: "原画不可用抖音视频", Duration: 10, CacheStandardVersion: 2,
		Author: library.ItemAuthor{Site: "douyin", UID: "MS4wLjAB_dy1", Name: "合成抖音"},
		Media:  []library.MediaFile{vmf, covMF},
		DouyinVideo: &library.DouyinVideoInfo{
			File: "video.mp4", Gear: "normal_1080_0",
			OriginalState: "unavailable", OriginalStateReason: library.DouyinOriginalReasonPreflightNotBetter,
			Width: 1080, Height: 1920, Bitrate: 2000000,
		},
	})
	testutil.NoError(t, err)
	remoteDY := douyin.WorkDetail{
		ID: "7509600000000001", Kind: douyin.WorkKindVideo, Desc: "原画不可用抖音视频", DurationSec: 10,
		Author:       douyin.AuthorSummary{SecUID: "MS4wLjAB_dy1", Nickname: "合成抖音"},
		CoverURLs:    []string{"https://p3.douyinpic.com/cov.jpg"},
		OriginalURLs: []string{"https://v3.douyinvod.com/orig.mp4"},
		MediaID:      "v_dy_media_1",
		Video: &douyin.SelectedVODStream{
			URI: "v_dy_media_1", GearName: "normal_1080_0", Width: 1080, Height: 1920, BitRate: 2000000,
			URLs: []string{"https://v3.douyinvod.com/v1080.mp4"},
		},
	}
	dec := b.inspectDouyinCachedWorkDeferred(remoteDY, savedDY, QueueOriginFullCache, "", "")
	if dec.action != inspectSkipNoOp || dec.postInspect == nil {
		t.Fatalf("OriginalState=unavailable must stop original retry loop (with Tier 0 postInspect), got %+v", dec)
	}
	before, _, _ := b.lib.GetItem(savedDY.ItemKey)
	if before.CacheStandardVersion != 2 || before.DouyinVideo == nil || before.DouyinVideo.MediaID != "" {
		t.Fatalf("Douyin Tier 0 must NOT write before postInspect, got std=%d video=%+v", before.CacheStandardVersion, before.DouyinVideo)
	}
	dec.postInspect()
	after, _, _ := b.lib.GetItem(savedDY.ItemKey)
	if after.CacheStandardVersion != library.DouyinCacheStandardVersion || after.DouyinVideo == nil || after.DouyinVideo.MediaID != "v_dy_media_1" || len(after.AssetIDs) != 1 {
		t.Fatalf("Douyin postInspect did not write v3/MediaID/AssetIDs, got std=%d video=%+v assets=%v",
			after.CacheStandardVersion, after.DouyinVideo, after.AssetIDs)
	}

	// 2. Same-resolution higher BitRate -> inspectEnqueue.
	higherBR := remoteDY
	higherBR.Video = &douyin.SelectedVODStream{
		URI: "v_dy_media_1", GearName: "normal_1080_0", Width: 1080, Height: 1920, BitRate: 4000000,
		URLs: []string{"https://v3.douyinvod.com/v1080_hi.mp4"},
	}
	if decHi := b.inspectDouyinCachedWorkDeferred(higherBR, after, QueueOriginFullCache, "", ""); decHi.action != inspectEnqueue {
		t.Fatalf("same-res higher BitRate must trigger inspectEnqueue, got %+v", decHi)
	}

	// 3. Copyright-restricted empty music exempt from NeedsCompletion retry loop!
	noteDir := filepath.Join(b.lib.CacheDir(), "douyin", "abc123456789", "works", "7509600000000002")
	imgMF := writeVerifiedLocalFile(t, noteDir, "images/01.jpg", makeServiceTestJPEG(t, 16, 16, color.RGBA{40, 50, 60, 255}), "image", 16, 16, 0)
	noteCov := writeVerifiedLocalFile(t, noteDir, "cover.jpg", makeServiceTestJPEG(t, 16, 16, color.RGBA{40, 50, 60, 255}), "cover", 16, 16, 0)
	savedNote, err := b.lib.SaveItem(noteDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:7509600000000002", Site: "douyin", Kind: "dynamic", Status: "partial",
		Title: "版权空配乐图文", Desc: "版权空配乐图文", CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:    library.ItemAuthor{Site: "douyin", UID: "MS4wLjAB_dy1", Name: "合成抖音"},
		Media:     []library.MediaFile{imgMF, noteCov},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", MediaID: "img_uri_1"}},
		Missing:   []library.MissingRecord{{Item: "music", Reason: "配乐因版权限制暂无可下载链接"}},
	})
	testutil.NoError(t, err)
	remoteNote := douyin.WorkDetail{
		ID: "7509600000000002", Kind: douyin.WorkKindNote, Desc: "版权空配乐图文",
		Author:    douyin.AuthorSummary{SecUID: "MS4wLjAB_dy1", Nickname: "合成抖音"},
		CoverURLs: []string{"https://p3.douyinpic.com/cov2.jpg"},
		Pages:     []douyin.NotePage{{Index: 1, Kind: douyin.NotePageImage, URI: "img_uri_1", ImageURLs: []string{"https://p3.douyinpic.com/1.jpg"}}},
		Music:     &douyin.MusicInfo{ID: "m1", Title: "受限配乐", PlayURLs: nil},
	}
	if decMusic := b.inspectDouyinCachedWorkDeferred(remoteNote, savedNote, QueueOriginFullCache, "", ""); decMusic.action != inspectSkipNoOp {
		t.Fatalf("copyright-restricted empty music must NOT loop NeedsCompletion, got %+v", decMusic)
	}

	// 4. Mixed note video page upgrade on higher FPS / BitRate.
	mixNote := savedNote
	mixNote.Status = "complete"
	mixNote.Missing = nil
	mixNote.NotePages = []library.NotePageRecord{{
		Index: 1, Kind: "video", Video: "images/01.mp4", MediaID: "vid_uri_1",
		VideoInfo: &library.DouyinVideoInfo{Width: 1080, Height: 1920, Bitrate: 1500000, FPS: 30},
	}}
	remoteMix := remoteNote
	remoteMix.Pages = []douyin.NotePage{{
		Index: 1, Kind: douyin.NotePageVideo, URI: "vid_uri_1",
		VideoStream: &douyin.SelectedVODStream{
			URI: "vid_uri_1", Width: 1080, Height: 1920, BitRate: 3000000, FPS: 60,
			URLs: []string{"https://v3.douyinvod.com/mix60.mp4"},
		},
	}}
	if decMix := b.inspectDouyinCachedWorkDeferred(remoteMix, mixNote, QueueOriginFullCache, "", ""); decMix.action != inspectEnqueue {
		t.Fatalf("mixed note higher bitrate/FPS video page must trigger inspectEnqueue, got %+v", decMix)
	}
}

func TestDEC096WeiboV4InspectionMediaIncompleteTruncationEditHistoryAndPostInspect(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	testutil.NoError(t, err)
	defer func() { _ = b.Close() }()

	// 1. Pure text Weibo post at v2 -> Tier 0 lock-free postInspect syncs EditCount, structured Links, and stamps v4.
	wbDir := filepath.Join(b.lib.CacheDir(), "weibo", "100001", "posts", "5096100000000001")
	testutil.NoError(t, os.MkdirAll(wbDir, 0o700))
	savedText, err := b.lib.SaveItem(wbDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:5096100000000001", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "纯文字微博看详情", Text: "纯文字微博看详情", CacheStandardVersion: 2,
		Author: library.ItemAuthor{Site: "weibo", UID: "100001", Name: "合成博主"},
	})
	testutil.NoError(t, err)
	remoteText := weibo.Post{
		Mid: "5096100000000001", Author: weibo.AuthorSummary{UID: "100001", ScreenName: "合成博主"},
		Text:  "纯文字微博看详情",
		Links: []site.TextLink{{Label: "详情链接", URL: "https://example.com/wb-detail"}},
	}
	decText := b.inspectWeiboCachedPostDeferred(remoteText, savedText, QueueOriginFullCache)
	if decText.action != inspectSkipNoOp || decText.postInspect == nil {
		t.Fatalf("pure text Weibo v2 must return inspectSkipNoOp + deferred postInspect, got %+v", decText)
	}
	beforeText, _, _ := b.lib.GetItem(savedText.ItemKey)
	if beforeText.CacheStandardVersion != 2 || len(beforeText.Links) != 0 {
		t.Fatalf("Weibo Tier 0 must NOT write before postInspect, got std=%d links=%+v", beforeText.CacheStandardVersion, beforeText.Links)
	}
	decText.postInspect()
	afterText, _, _ := b.lib.GetItem(savedText.ItemKey)
	if afterText.CacheStandardVersion != library.WeiboCacheStandardVersion || len(afterText.Links) != 1 {
		t.Fatalf("Weibo Tier 0 postInspect did not stamp v4 + structured Links, got std=%d links=%+v",
			afterText.CacheStandardVersion, afterText.Links)
	}

	// 2. EditCount > 0 without EditHistory at v3 -> triggers inspectEnqueue for DEC-094 EditHistory backfill!
	editedLocal := afterText
	editedLocal.CacheStandardVersion = library.WeiboNoWMStandardVersion
	editedLocal.EditCount = 2
	remoteEdited := remoteText
	remoteEdited.EditCount = 2
	if decEdit := b.inspectWeiboCachedPostDeferred(remoteEdited, editedLocal, QueueOriginFullCache); decEdit.action != inspectEnqueue {
		t.Fatalf("Weibo v3 EditCount>0 missing EditHistory must trigger inspectEnqueue, got %+v", decEdit)
	}

	// 3. MediaIncomplete=true must NOT raise false ConflictReasonMedia!
	imgLocal := seedWeiboStaticItemForBackfill(t, b, "100001", "5096100000000002", "001picA",
		makeServiceTestJPEG(t, 24, 24, color.RGBA{100, 100, 100, 255}), library.WeiboCacheStandardVersion, nil, "完整正文内容第一句和第二句", nil, nil)
	remoteIncomplete := weibo.Post{
		Mid: "5096100000000002", Author: weibo.AuthorSummary{UID: "100001", ScreenName: "合成博主"},
		Text:            "完整正文内容第一句和第二句",
		MediaIncomplete: true,
		Images:          nil, // list omitted >9 pics / incomplete media
	}
	if decInc := b.inspectWeiboCachedPostDeferred(remoteIncomplete, imgLocal, QueueOriginFullCache); decInc.action == inspectConflict {
		t.Fatalf("MediaIncomplete=true must NOT raise false media conflict, got %+v", decInc)
	}

	// 4. Expanded long-text truncation markers ("...全文", "展开全文") must NOT raise ConflictReasonText and should enqueue when local is truncated!
	truncLocal := seedWeiboStaticItemForBackfill(t, b, "100001", "5096100000000003", "", nil, 2, nil, "长微博开头片段...全文", nil, nil)
	remoteFull := weibo.Post{
		Mid: "5096100000000003", Author: weibo.AuthorSummary{UID: "100001", ScreenName: "合成博主"},
		Text: "长微博开头片段以及后续非常完整的全文正文内容",
	}
	if decLong := b.inspectWeiboCachedPostDeferred(remoteFull, truncLocal, QueueOriginFullCache); decLong.action != inspectEnqueue {
		t.Fatalf("local truncated '...全文' with full remote must trigger inspectEnqueue (not conflict), got %+v", decLong)
	}
}

func TestDEC096XV3InspectionArticleMetadataNoteTweetSelfThreadAndPostInspect(t *testing.T) {
	t.Parallel()
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	testutil.NoError(t, err)
	defer func() { _ = b.Close() }()

	// 1. DEC-093 CardKindArticle -> ItemArticle upgrade trigger at stdVer < 3.
	artDir := filepath.Join(b.lib.CacheDir(), "x", "9001", "posts", "1909600000000000001")
	testutil.NoError(t, os.MkdirAll(artDir, 0o700))
	savedArt, err := b.lib.SaveItem(artDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909600000000000001", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "旧文章卡片", Text: "https://t.co/articleStub", CacheStandardVersion: 2,
		Author: library.ItemAuthor{Site: "x", UID: "9001", UniqueID: "xauthor", Name: "XAuthor"},
		Card:   &library.ItemRichCard{Kind: "article", Title: "旧文章卡片"},
	})
	testutil.NoError(t, err)
	remoteArt := x.Post{
		ID: "1909600000000000001", Author: x.AuthorSummary{RestID: "9001", ScreenName: "xauthor", Name: "XAuthor"},
		Text: "https://t.co/articleStub",
		Card: &x.RichCard{Kind: x.CardKindArticle, Title: "旧文章卡片"},
	}
	if decArt := b.inspectXCachedPostDeferred(remoteArt, savedArt, QueueOriginFullCache); decArt.action != inspectEnqueue {
		t.Fatalf("CardKindArticle stub < v3 must trigger inspectEnqueue for ItemArticle upgrade, got %+v", decArt)
	}

	// 2. DEC-091 Tier 0 metadata backfill (InReplyTo, Origin, TypeLabel "转发"->"引用帖子", Links, v3) runs lock-free via postInspect.
	quoteDir := filepath.Join(b.lib.CacheDir(), "x", "9001", "forwards", "1909600000000000002")
	testutil.NoError(t, os.MkdirAll(quoteDir, 0o700))
	savedQuote, err := b.lib.SaveItem(quoteDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:1909600000000000002", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "引用一条推文 example.com/post", Text: "引用一条推文 example.com/post", TypeLabel: "转发", CacheStandardVersion: 2,
		Author: library.ItemAuthor{Site: "x", UID: "9001", UniqueID: "xauthor", Name: "XAuthor"},
		Via:    &library.ItemVia{Reason: library.ViaForward, Site: "x", UID: "9001", Name: "XAuthor"},
	})
	testutil.NoError(t, err)
	remoteQuote := x.Post{
		ID: "1909600000000000002", Author: x.AuthorSummary{RestID: "9001", ScreenName: "xauthor", Name: "XAuthor"},
		Text:                "引用一条推文 example.com/post",
		IsQuote:             true,
		InReplyToStatusID:   "1909600000000000000",
		InReplyToUserID:     "8001",
		InReplyToScreenName: "parentuser",
		URLs:                []x.URLEntity{{ShortURL: "https://t.co/synthPost", ExpandedURL: "https://example.com/post", DisplayURL: "example.com/post"}},
		Quoted: &x.Post{
			ID: "1909600000000000099", Author: x.AuthorSummary{RestID: "8002", ScreenName: "origuser", Name: "OrigUser"},
			Text: "原帖正文",
		},
	}
	decQuote := b.inspectXCachedPostDeferred(remoteQuote, savedQuote, QueueOriginFullCache)
	if decQuote.action != inspectSkipNoOp || decQuote.postInspect == nil {
		t.Fatalf("DEC-091 quote metadata backfill must return inspectSkipNoOp + postInspect, got %+v", decQuote)
	}
	beforeQ, _, _ := b.lib.GetItem(savedQuote.ItemKey)
	if beforeQ.CacheStandardVersion != 2 || beforeQ.InReplyTo != nil || beforeQ.TypeLabel != "转发" {
		t.Fatalf("X Tier 0 must NOT write before postInspect, got std=%d reply=%+v type=%q",
			beforeQ.CacheStandardVersion, beforeQ.InReplyTo, beforeQ.TypeLabel)
	}
	decQuote.postInspect()
	afterQ, _, _ := b.lib.GetItem(savedQuote.ItemKey)
	if afterQ.CacheStandardVersion != library.XCacheStandardVersion ||
		afterQ.InReplyTo == nil || afterQ.InReplyTo.ScreenName != "parentuser" ||
		afterQ.Origin == nil || afterQ.Origin.ID != "1909600000000000099" ||
		afterQ.TypeLabel != "引用帖子" || len(afterQ.Links) != 1 {
		t.Fatalf("X Tier 0 postInspect incomplete: %+v", afterQ)
	}

	// 3. note_tweet truncated prefix expansion must NOT raise ConflictReasonText!
	noteLocal := savedArt
	noteLocal.ItemKey = "x:dynamic:1909600000000000003"
	noteLocal.Card = nil
	noteLocal.Text = "这是一段很长的推文开头被时间线截断了..."
	noteLocal.CacheStandardVersion = library.XCacheStandardVersion
	remoteNoteFull := x.Post{
		ID: "1909600000000000003", Author: x.AuthorSummary{RestID: "9001", ScreenName: "xauthor"},
		Text: "这是一段很长的推文开头被时间线截断了，但是 note_tweet 返回了完整正文！",
	}
	if decNT := b.inspectXCachedPostDeferred(remoteNoteFull, noteLocal, QueueOriginFullCache); decNT.action != inspectEnqueue {
		t.Fatalf("note_tweet prefix expansion must trigger inspectEnqueue (not conflict), got %+v", decNT)
	}

	// 4. SelfThreadID dead-code fix: single tweet with SelfThreadID != "" at stdVer < 3 triggers inspectEnqueue!
	selfLocal := afterQ
	selfLocal.ItemKey = "x:dynamic:1909600000000000004"
	selfLocal.CacheStandardVersion = 2
	selfLocal.Thread = nil
	remoteSelf := x.Post{
		ID: "1909600000000000004", Author: x.AuthorSummary{RestID: "9001", ScreenName: "xauthor"},
		Text: "引用一条推文 example.com/post", SelfThreadID: "1909600000000000004",
	}
	if decSelf := b.inspectXCachedPostDeferred(remoteSelf, selfLocal, QueueOriginFullCache); decSelf.action != inspectEnqueue {
		t.Fatalf("SelfThreadID != '' at stdVer < 3 must trigger inspectEnqueue, got %+v", decSelf)
	}
}

func TestDEC096CrossSiteFirstPageCacheMissCachedForwardsAndStartBackfill(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 9, 2, 10, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	var (
		biliPlayURLCalls atomic.Int32
		biliV2Calls      atomic.Int32
		wbEditHistCalls  atomic.Int32
	)

	// Synthetic Bilibili server (for StartBackfill historical unsubscribed v2 video -> chapters + v3).
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			bvid := r.URL.Query().Get("bvid")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": bvid, "aid": 999, "title": "未订阅旧视频", "desc": "简介", "pubdate": nowStart.Add(-40 * 24 * time.Hour).Unix(), "duration": 60,
					"owner": map[string]any{"mid": 8888, "name": "未订阅UP"},
					"pages": []map[string]any{{"cid": 88801, "page": 1, "part": "P1", "duration": 60}},
				},
			})
		case "/x/player/wbi/playurl":
			biliPlayURLCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"code":-404}`)
		case "/x/player/wbi/v2":
			biliV2Calls.Add(1)
			cidVal, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":        r.URL.Query().Get("bvid"),
					"cid":         cidVal,
					"subtitle":    map[string]any{"subtitles": []any{}},
					"view_points": []map[string]any{{"type": 2, "from": 0, "to": 60, "content": "历史视频章节"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	// Synthetic Weibo server (for StartBackfill historical unsubscribed forward post missing EditHistory).
	wbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"screen_name":"合成登录用户"}}`)
		case "/ajax/profile/info":
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"user":{"idstr":"777001","screen_name":"合成登录用户","statuses_count":5}}}`)
		case "/ajax/statuses/show":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":         1,
				"idstr":      "5096200000000001",
				"mblogid":    "OtestFwd1",
				"text_raw":   "历史转发已编辑微博",
				"created_at": "Mon Jan 01 12:00:00 +0800 2024",
				"edit_count": 1,
				"user":       map[string]any{"idstr": "777001", "screen_name": "未订阅微博博主"},
			})
		case "/ajax/statuses/editHistory":
			wbEditHistCalls.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":    1,
				"total": 1,
				"statuses": []map[string]any{
					{"idstr": "5096200000000001", "text_raw": "历史第1版原稿", "created_at": "Mon Jan 01 11:00:00 +0800 2024"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer wbSrv.Close()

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
			PacingInterval: -1, AllowLocalhost: true,
		},
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:         wbSrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo:         wbSrv.URL + "/ajax/profile/info",
				StatusesShow:        wbSrv.URL + "/ajax/statuses/show",
				StatusesEditHistory: wbSrv.URL + "/ajax/statuses/editHistory",
			},
			MinInterval: -1, JitterMax: -1, AllowLocalhost: true,
		},
		DouyinOpts: douyin.ClientOptions{AllowLocalhost: true},
		XOpts:      x.ClientOptions{AllowLocalhost: true},
	})
	testutil.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	testutil.NoError(t, b.dl.Start(ctx))
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_bf; bili_jct=csrf_bf; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.LoginWithCookie(ctx, "weibo", "SUB=synth_wb_sub; SUBP=synth_wb_subp; XSRF-TOKEN=synth_xsrf", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// 1. First-page DTO cache-miss fallback: stale WeiboPosts NOT in memory cache -> resets Cursor="" and HasMore=true!
	qMiss, err := b.EnqueueCacheQueue(ctx, CacheQueueRequest{
		Site: "weibo", List: "posts", User: "100001", UserName: "合成博主",
		WeiboPosts:     []WeiboPostView{{Mid: "5096999999999999", Text: "过期快照"}},
		Cursor:         "2:5096999999999999",
		HasMore:        false,
		CompletionNote: "旧提示",
	})
	if err != nil {
		t.Fatalf("EnqueueCacheQueue with cache-miss DTO: %v", err)
	}
	if qMiss.Cursor != "" || !qMiss.HasMore || qMiss.Note != "" {
		t.Fatalf("expected stale first-page DTO cache miss to reset Cursor='' HasMore=true Note='', got cursor=%q hasMore=%v note=%q",
			qMiss.Cursor, qMiss.HasMore, qMiss.Note)
	}
	_, _ = b.CancelCacheQueue(qMiss.ID)
	_ = b.RemoveCacheQueue(qMiss.ID)

	// 2. Scope Decision #2 (lists): uncached forwards stay uncacheable, while ALREADY-CACHED forwards populate inspectCached!
	wbFwdPost := weibo.Post{
		Mid: "5096200000000009", IsRetweet: true, Text: "转发正文",
		Author: weibo.AuthorSummary{UID: "100001", ScreenName: "转发者"},
		Retweeted: &weibo.Post{
			Mid: "5096200000000099", Text: "原微博正文",
			Author: weibo.AuthorSummary{UID: "200001", ScreenName: "原作者"},
		},
	}
	b.weiboPostCache.put(&wbFwdPost, b.preferredWeiboCodec(), b.currentWeiboMaxResolution(), b.weiboRemoveWatermarkEnabled())
	candWB, hitWB := b.weiboPostViewQueueCandidateWithHit(WeiboPostView{Mid: wbFwdPost.Mid, IsRetweet: true, Text: "转发正文"})
	if !hitWB || !candWB.uncacheable || candWB.inspectCached == nil {
		t.Fatalf("Weibo forward candidate must have uncacheable=true (for uncached) AND inspectCached!=nil (for cached), got hit=%v uncacheable=%v inspect=%v",
			hitWB, candWB.uncacheable, candWB.inspectCached != nil)
	}
	xFwdPost := x.Post{
		ID: "1909620000000000009", IsRetweet: true, Text: "RT 原帖",
		Author: x.AuthorSummary{RestID: "9001", ScreenName: "rtuser"},
		Retweeted: &x.Post{
			ID: "1909620000000000099", Text: "原帖正文",
			Author: x.AuthorSummary{RestID: "9002", ScreenName: "origuser"},
		},
	}
	b.xPostCache.put(&xFwdPost, false)
	candX, hitX := b.xPostDTOQueueCandidateWithHit(XPostDTO{ID: xFwdPost.ID, IsRetweet: true, Text: "RT 原帖"})
	if !hitX || !candX.uncacheable || candX.inspectCached == nil {
		t.Fatalf("X retweet candidate must have uncacheable=true AND inspectCached!=nil, got hit=%v uncacheable=%v inspect=%v",
			hitX, candX.uncacheable, candX.inspectCached != nil)
	}

	// 3. Scope Decision #2 (StartBackfill): covers historical unsubscribed Bilibili video (< v3) + historical unsubscribed Weibo forward (< v4, EditCount=1)!
	biliDir := filepath.Join(b.lib.CacheDir(), "bilibili", "8888", "videos", "BV1hist000001")
	bmf := writeVerifiedLocalFile(t, biliDir, "P01.mp4", []byte("UNSUB_BILI_MP4"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(biliDir, library.ItemMetadata{
		Version: 1, ID: "video:BV1hist000001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "未订阅旧视频", Desc: "简介", PubTs: nowStart.Add(-40 * 24 * time.Hour).Unix(), Duration: 60,
		CacheStandardVersion: 2,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 8888, UID: "8888", Name: "未订阅UP"},
		Media:                []library.MediaFile{bmf},
		Parts: []library.VideoPartRecord{{
			CID: 88801, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped",
			Video:     library.PartVideoInfo{Quality: 80},
			Audio:     library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280, ProbedAt: nowStart.Add(-20 * 24 * time.Hour).Format(time.RFC3339)},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	fwdVia := &library.ItemVia{Reason: library.ViaForward, Site: "weibo", UID: "777001", Name: "转发订阅者"}
	wbFwdItem := seedWeiboStaticItemForBackfill(t, b, "777001", "5096200000000001", "", nil, library.WeiboNoWMStandardVersion, fwdVia, "历史转发已编辑微博", nil, nil)
	wbFwdItem.EditCount = 1
	if _, err := b.lib.SaveItem(wbFwdItem.ItemDir, wbFwdItem); err != nil {
		t.Fatal(err)
	}

	summary, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary: %v", err)
	}
	if summary.BilibiliItems != 1 || summary.WeiboMissingEditHistory != 1 || summary.TotalItems != 2 {
		t.Fatalf("BackfillSummary mismatch: %+v", summary)
	}

	b.queue.Start(ctx)
	startedTasks, err := b.StartBackfill(ctx)
	if err != nil {
		t.Fatalf("StartBackfill: %v", err)
	}
	if len(startedTasks) != 2 {
		t.Fatalf("expected 2 backfill tasks (weibo + bilibili), got %+v", startedTasks)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		allDone := true
		for _, tk := range startedTasks {
			cur := b.ListCacheQueue()
			for _, qt := range cur {
				if qt.ID == tk.ID && qt.Status != CacheQueueCompleted {
					allDone = false
					if qt.Status == CacheQueueStopped || qt.Status == CacheQueuePaused {
						t.Fatalf("backfill task %s (%s) stopped unexpectedly: %+v", qt.ID, qt.Site, qt)
					}
				}
			}
		}
		if allDone {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for StartBackfill tasks; current=%+v", b.ListCacheQueue())
		}
		if _, ok := clock.AdvanceToNextTimer(); !ok {
			time.Sleep(20 * time.Millisecond)
		}
	}

	if biliPlayURLCalls.Load() != 0 || biliV2Calls.Load() != 1 {
		t.Fatalf("Bilibili site_backfill expected 0 PlayURL and 1 player/wbi/v2, got playurl=%d v2=%d", biliPlayURLCalls.Load(), biliV2Calls.Load())
	}
	biliAfter, _, _ := b.GetLibraryItem("bilibili:video:BV1hist000001")
	if biliAfter.CacheStandardVersion != library.BilibiliVideoStandardVersion || len(biliAfter.Parts[0].Chapters) != 1 {
		t.Fatalf("unsubscribed historical Bilibili video not upgraded to v3 + chapters: %+v", biliAfter)
	}

	wbAfter, _, _ := b.GetLibraryItem("weibo:dynamic:5096200000000001")
	if wbEditHistCalls.Load() != 1 || wbAfter.CacheStandardVersion != library.WeiboCacheStandardVersion ||
		len(wbAfter.EditHistory) != 1 || wbAfter.Via == nil || wbAfter.Via.Reason != library.ViaForward {
		t.Fatalf("historical Weibo forward not upgraded to v4 with EditHistory & preserved Via: calls=%d meta=%+v", wbEditHistCalls.Load(), wbAfter)
	}

	// Verify cache-queue.json remains at schema version 3!
	rawQueue, err := os.ReadFile(filepath.Join(loc.DataDir, "cache-queue.json"))
	testutil.NoError(t, err)
	var env struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(rawQueue, &env); err != nil || env.Version != 3 {
		t.Fatalf("cache-queue.json must remain version 3, got %d (err=%v)", env.Version, err)
	}
}

func TestDEC096BilibiliManualProbeDuringBackoffRecoversAndForbiddenDoesNotClearBackoff(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 9, 3, 10, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	var (
		viewCalls   atomic.Int32
		return403   atomic.Bool
		playerV2Cnt atomic.Int32
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			viewCalls.Add(1)
			if return403.Load() {
				_, _ = fmt.Fprint(w, `{"code":-403,"message":"访问权限不足"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": r.URL.Query().Get("bvid"), "aid": 555, "title": "退避探针恢复视频", "desc": "简介",
					"pubdate": nowStart.Add(-30 * 24 * time.Hour).Unix(), "duration": 60,
					"owner": map[string]any{"mid": 4001, "name": "UP"},
					"pages": []map[string]any{{"cid": 40101, "page": 1, "part": "P1", "duration": 60}},
				},
			})
		case "/x/player/wbi/v2":
			playerV2Cnt.Add(1)
			cidVal, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":        r.URL.Query().Get("bvid"),
					"cid":         cidVal,
					"subtitle":    map[string]any{"subtitles": []any{}},
					"view_points": []map[string]any{{"type": 2, "from": 0, "to": 60, "content": "探针恢复章节"}},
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
			PacingInterval: -1, AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	testutil.NoError(t, b.dl.Start(ctx))
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_probe; bili_jct=csrf_probe; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Seed two v2 Bilibili videos at stream ceiling.
	seedVid := func(bvid string) library.ItemMetadata {
		dir := filepath.Join(b.lib.CacheDir(), "bilibili", "4001", "videos", bvid)
		mf := writeVerifiedLocalFile(t, dir, "P01.mp4", []byte("PROBE_V2_"+bvid), "video", 1920, 1080, 60)
		saved, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, ID: "video:" + bvid, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "退避探针恢复视频", Desc: "简介", PubTs: nowStart.Add(-30 * 24 * time.Hour).Unix(), Duration: 60,
			CacheStandardVersion: 2,
			Author:               library.ItemAuthor{Site: "bilibili", Mid: 4001, UID: "4001", Name: "UP"},
			Media:                []library.MediaFile{mf},
			Parts: []library.VideoPartRecord{{
				CID: 40101, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped",
				Video:     library.PartVideoInfo{Quality: 80},
				Audio:     library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280, ProbedAt: nowStart.Add(-20 * 24 * time.Hour).Format(time.RFC3339)},
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		return saved
	}

	// 1. Subcase A: Put Bilibili into backoff and return -403 (ErrKindForbidden) on VideoDetail.
	// Manual probe MUST pass through WithManualProbe (viewCalls==1) and set probeRejected=true so backoff stays active!
	vForbidden := seedVid("BV1forb000001")
	return403.Store(true)
	b.subs.RecordSiteAutomaticStop(string(site.Bilibili), site.ErrKindRiskControl)
	enqForb, _, _, errForb := b.executeOneSiteBackfillItem(site.WithManualProbe(ctx), site.Bilibili, vForbidden)
	if errForb != nil || viewCalls.Load() != 1 || !enqForb.probeRejected {
		t.Fatalf("expected manual probe to reach VideoDetail and set probeRejected=true on -403, got enq=%+v calls=%d err=%v",
			enqForb, viewCalls.Load(), errForb)
	}
	if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.Bilibili)); !inBackoff {
		t.Fatal("ErrKindForbidden during manual probe must NOT clear Bilibili backoff")
	}

	// 2. Subcase B: Switch remote back to 200 OK and trigger ResumeCacheQueue on a waiting_backoff site_backfill task!
	// WithManualProbe(ctx) must NOT be clobbered by probeBilibiliCachedVideo, so VideoDetail succeeds and clears backoff!
	vRecover := seedVid("BV1recov00002")
	_ = vRecover
	return403.Store(false)
	b.queue.Start(ctx)
	started, err := b.StartBackfill(ctx)
	if err != nil || len(started) != 1 {
		t.Fatalf("StartBackfill during backoff: started=%+v err=%v", started, err)
	}
	waitQueuePredicate(t, b, started[0].ID, "enters waiting_backoff", func(qt CacheQueueTask) bool {
		return qt.Status == CacheQueueWaitingBackoff
	})
	if _, err := b.ResumeCacheQueue(started[0].ID); err != nil {
		t.Fatalf("ResumeCacheQueue manual probe: %v", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		cur := b.ListCacheQueue()
		done := false
		for _, qt := range cur {
			if qt.ID == started[0].ID && qt.Status == CacheQueueCompleted {
				done = true
			}
		}
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for manual probe recovery; queue=%+v", cur)
		}
		if _, ok := clock.AdvanceToNextTimer(); !ok {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.Bilibili)); inBackoff {
		t.Fatal("successful Bilibili manual probe via ResumeCacheQueue must clear Bilibili backoff")
	}
	if playerV2Cnt.Load() != 1 {
		t.Fatalf("expected 1 player/wbi/v2 chapter backfill call after probe recovery, got %d", playerV2Cnt.Load())
	}
}

func TestDEC096WeiboBackfillTierC2BackoffClearOrderAndRemoveWatermarkFalseNoLoop(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 9, 4, 10, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	var (
		editHist429   atomic.Bool
		editHistCalls atomic.Int32
		oslargeHits   atomic.Int32
	)
	wbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"screen_name":"合成登录用户"}}`)
		case "/ajax/profile/info":
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"user":{"idstr":"888001","screen_name":"合成登录用户","statuses_count":5}}}`)
		case "/ajax/statuses/show":
			reqID := strings.TrimSpace(r.URL.Query().Get("id"))
			mblogID1, _ := weibo.MidToMblogID("5096300000000001")
			mblogID2, _ := weibo.MidToMblogID("5096300000000002")
			if reqID == "5096300000000002" || reqID == mblogID2 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"ok": 1, "idstr": "5096300000000002", "mblogid": mblogID2,
					"text_raw": "普通静态图转发微博", "created_at": "Mon Jan 01 12:00:00 +0800 2024",
					"user": map[string]any{"idstr": "888001", "screen_name": "未订阅博主"},
					"retweeted_status": map[string]any{
						"idstr": "5096300000000098", "text_raw": "原博正文2",
						"user":    map[string]any{"idstr": "888098", "screen_name": "原博主"},
						"pic_ids": []string{"picStaticC2"},
						"pic_infos": map[string]any{
							"picStaticC2": map[string]any{
								"pic_id": "picStaticC2", "type": "pic",
								"largest": map[string]any{"url": "https://wx1.sinaimg.cn/large/picStaticC2.jpg", "width": 48, "height": 36},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": 1, "idstr": "5096300000000001", "mblogid": mblogID1,
				"text_raw": "带静态图已编辑转发微博", "created_at": "Mon Jan 01 12:00:00 +0800 2024",
				"edit_count": 1,
				"user":       map[string]any{"idstr": "888001", "screen_name": "未订阅博主"},
				"pic_ids":    []string{"picStaticC2"},
				"pic_infos": map[string]any{
					"picStaticC2": map[string]any{
						"pic_id": "picStaticC2", "type": "pic",
						"largest": map[string]any{"url": "https://wx1.sinaimg.cn/large/picStaticC2.jpg", "width": 48, "height": 36},
					},
				},
			})
		case "/ajax/statuses/editHistory":
			editHistCalls.Add(1)
			if editHist429.Load() {
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprint(w, `{"ok":0,"msg":"rate limited"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": 1, "total": 1,
				"statuses": []map[string]any{
					{"idstr": "5096300000000001", "text_raw": "历史第1版正文", "created_at": "Mon Jan 01 11:00:00 +0800 2024"},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer wbSrv.Close()

	cdnRT := serviceRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/oslarge/") {
			oslargeHits.Add(1)
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       http.NoBody,
		}, nil
	})

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:         wbSrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo:         wbSrv.URL + "/ajax/profile/info",
				StatusesShow:        wbSrv.URL + "/ajax/statuses/show",
				StatusesEditHistory: wbSrv.URL + "/ajax/statuses/editHistory",
			},
			MinInterval: -1, JitterMax: -1, AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return cdnRT })
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	testutil.NoError(t, b.dl.Start(ctx))
	if _, err := b.LoginWithCookie(ctx, "weibo", "SUB=synth_c2; SUBP=synth_c2p; XSRF-TOKEN=synth_c2x", ""); err != nil {
		t.Fatal(err)
	}
	// Disable WeiboRemoveWatermark to verify zero /oslarge/ downloads AND zero infinite loop!
	curSet := b.GetSettings()
	curSet.WeiboRemoveWatermark = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	origJPG := makeServiceTestJPEG(t, 48, 36, color.RGBA{R: 150, G: 80, B: 40, A: 255})
	fwdVia := &library.ItemVia{Reason: library.ViaForward, Site: "weibo", UID: "888001", Name: "转发者"}
	// Item 1: Edited static-image forward post (newer PubTs so Tier C2 processes it first for Subcase A).
	item1 := seedWeiboStaticItemForBackfill(t, b, "888001", "5096300000000001", "picStaticC2", origJPG, 2, fwdVia, "带静态图已编辑转发微博", nil, nil)
	item1.PubTs = 1700000100
	item1.EditCount = 1
	item1.Origin = &library.ItemOrigin{ID: "5096300000000099", Text: "原博正文"}
	if _, err := b.lib.SaveItem(item1.ItemDir, item1); err != nil {
		t.Fatal(err)
	}
	// Item 2: Non-edited static-image forward post (under Issue #252 decoupled WeiboNoWMState,
	// removeWM=false still backfills historical forwards, stamps v6 + pending, and converges without looping).
	item2 := seedWeiboStaticItemForBackfill(t, b, "888001", "5096300000000002", "picStaticC2", origJPG, 2, fwdVia, "普通静态图转发微博", nil, nil)
	item2.PubTs = 1700000000
	item2.Origin = &library.ItemOrigin{ID: "5096300000000098", Text: "原博正文2"}
	if _, err := b.lib.SaveItem(item2.ItemDir, item2); err != nil {
		t.Fatal(err)
	}

	sumBefore, err := b.BackfillSummary()
	testutil.NoError(t, err)
	if sumBefore.TotalItems != 2 || sumBefore.WeiboMissingEditHistory != 1 || sumBefore.WeiboMissingNoWM != 0 {
		t.Fatalf("with removeWM=false and decoupled WeiboNoWMState, both v2 forwards (1 edited + 1 historical) should enter backfill without NoWM count, got %+v", sumBefore)
	}

	// Subcase A: Put Weibo into backoff (level 1), fail GetEditHistory with 429 during manual probe.
	// BackoffLevel MUST NOT be prematurely cleared after GetPost!
	b.subs.RecordSiteAutomaticStop(string(site.Weibo), site.ErrKindRiskControl)
	levelBefore := b.subs.GetSiteSchedulerState(string(site.Weibo)).BackoffLevel
	editHist429.Store(true)

	b.queue.Start(ctx)
	started, err := b.StartBackfill(ctx)
	if err != nil || len(started) != 1 {
		t.Fatalf("StartBackfill: started=%+v err=%v", started, err)
	}
	waitQueuePredicate(t, b, started[0].ID, "waiting_backoff initially", func(qt CacheQueueTask) bool {
		return qt.Status == CacheQueueWaitingBackoff
	})
	if _, err := b.ResumeCacheQueue(started[0].ID); err != nil {
		t.Fatal(err)
	}
	waitQueuePredicate(t, b, started[0].ID, "returns to waiting_backoff on GetEditHistory 429", func(qt CacheQueueTask) bool {
		return qt.Status == CacheQueueWaitingBackoff && editHistCalls.Load() >= 1
	})
	stAfter429 := b.subs.GetSiteSchedulerState(string(site.Weibo))
	if stAfter429.BackoffLevel < levelBefore {
		t.Fatalf("BackoffLevel was prematurely cleared before GetEditHistory 429: before=%d after=%d", levelBefore, stAfter429.BackoffLevel)
	}

	// Subcase B: Let GetEditHistory succeed on next manual probe -> clears backoff, backfills EditHistory,
	// stamps v6 + pending on both forwards with ZERO /oslarge/ requests, and subsequent BackfillSummary().TotalItems == 0 (no infinite loop!).
	editHist429.Store(false)
	if _, err := b.ResumeCacheQueue(started[0].ID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		list := b.ListCacheQueue()
		if len(list) == 1 && list[0].Status == CacheQueueCompleted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for weibo backfill completion; queues=%+v", list)
		}
		if _, ok := clock.AdvanceToNextTimer(); !ok {
			time.Sleep(15 * time.Millisecond)
		}
	}
	if oslargeHits.Load() != 0 {
		t.Fatalf("removeWM=false must make 0 /oslarge/ downloads, got %d", oslargeHits.Load())
	}
	got1, _, _ := b.lib.GetItem(item1.ItemKey)
	if len(got1.EditHistory) != 1 || got1.CacheStandardVersion != library.WeiboCacheStandardVersion || got1.WeiboNoWMState != library.WeiboNoWMStatePending {
		t.Fatalf("expected item1 EditHistory backfilled + v6 + pending, got std=%d state=%q hist=%+v", got1.CacheStandardVersion, got1.WeiboNoWMState, got1.EditHistory)
	}
	got2, _, _ := b.lib.GetItem(item2.ItemKey)
	if got2.CacheStandardVersion != library.WeiboCacheStandardVersion || got2.WeiboNoWMState != library.WeiboNoWMStatePending {
		t.Fatalf("expected item2 stamped v6 + pending, got std=%d state=%q", got2.CacheStandardVersion, got2.WeiboNoWMState)
	}
	if inBackoff, _ := b.subs.IsSiteInBackoff(string(site.Weibo)); inBackoff {
		t.Fatal("Weibo backoff should be cleared after GetPost + GetEditHistory both succeeded")
	}
	sumAfter, err := b.BackfillSummary()
	testutil.NoError(t, err)
	if sumAfter.TotalItems != 0 {
		t.Fatalf("subsequent BackfillSummary must be 0 (no infinite loop when removeWM=false), got %+v", sumAfter)
	}
	// Toggling removeWM=true immediately exposes both v6+pending forwards via Fast CDN Bucket B!
	curSet.WeiboRemoveWatermark = true
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}
	sumReEnabled, err := b.BackfillSummary()
	testutil.NoError(t, err)
	if sumReEnabled.WeiboMissingNoWM != 2 || sumReEnabled.WeiboFastCDNCandidates != 2 || sumReEnabled.TotalItems != 2 {
		t.Fatalf("toggling removeWM=true must catch both v6+pending items via Fast CDN, got %+v", sumReEnabled)
	}
}

func TestDEC096BilibiliDynamicLinkedVideoReusesProbeAndArmsGateCCooldown(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 9, 5, 10, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	var transient atomic.Bool
	var (
		viewCalls    atomic.Int32
		playURLCalls atomic.Int32
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"测试用户","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			viewCalls.Add(1)
			if transient.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			bvid := r.URL.Query().Get("bvid")
			if bvid == "BV1dynDead001" {
				_, _ = fmt.Fprint(w, `{"code":-404,"message":"啥都木有"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid": bvid, "aid": 666, "title": "充电锁定视频",
					"is_upower_exclusive": true, "is_upower_play": false, "is_upower_preview": true,
					"owner": map[string]any{"mid": 6001, "name": "UP"},
					"pages": []map[string]any{{"cid": 60101, "page": 1, "part": "P1", "duration": 60}},
				},
			})
		case "/x/player/wbi/playurl":
			playURLCalls.Add(1)
			_, _ = fmt.Fprint(w, `{"code":-404}`)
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
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1, AllowLocalhost: true,
		},
	})
	testutil.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_dlv; bili_jct=csrf_dlv; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}

	// Seed complete dynamic + local v2 linked video that is deleted on remote (-404).
	dynDir := filepath.Join(b.lib.CacheDir(), "bilibili", "6001", "dynamics", "9600101")
	testutil.NoError(t, os.MkdirAll(dynDir, 0o700))
	savedDyn, err := b.lib.SaveItem(dynDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:9600101", Site: "bilibili", Kind: "dynamic", Status: "complete",
		Title: "完整动态", Text: "关联已删视频的完整动态", CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 6001, UID: "6001", Name: "UP"},
		Videos: []string{"video:BV1dynDead001"},
	})
	testutil.NoError(t, err)
	vidDir := filepath.Join(b.lib.CacheDir(), "bilibili", "6001", "videos", "BV1dynDead001")
	vmf := writeVerifiedLocalFile(t, vidDir, "P01.mp4", []byte("LOCAL_DEAD_LINKED"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(vidDir, library.ItemMetadata{
		Version: 1, ID: "video:BV1dynDead001", Site: "bilibili", Kind: "video", Status: "complete",
		CacheStandardVersion: 2,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 6001, UID: "6001", Name: "UP"},
		Media:                []library.MediaFile{vmf},
		Parts:                []library.VideoPartRecord{{CID: 60101, Page: 1, File: "P01.mp4"}},
	}); err != nil {
		t.Fatal(err)
	}

	remoteDyn := bilibili.DynamicItem{
		ID: "9600101", Title: "完整动态", Text: "关联已删视频的完整动态",
		Author: bilibili.AuthorInfo{Mid: 6001, Name: "UP"},
		Videos: []bilibili.DynamicVideoRef{{BVID: "BV1dynDead001"}},
	}
	dec := b.inspectBilibiliCachedDynamicDeferred(remoteDyn, savedDyn, QueueOriginFullCache)
	if dec.action != inspectProbePaced || dec.enqueue == nil {
		t.Fatalf("existing linked video < v3 must reuse inspectProbePaced (probeBilibiliCachedVideo), got %+v", dec)
	}
	enq, err := dec.enqueue(ctx)
	if err != nil || !enq.probedNoTask || playURLCalls.Load() != 0 || viewCalls.Load() != 1 {
		t.Fatalf("probe on deleted linked video must stamp RecheckedAt with 0 PlayURL calls, got enq=%+v view=%d playurl=%d err=%v",
			enq, viewCalls.Load(), playURLCalls.Load(), err)
	}
	// Dynamic remains complete (never downgraded to partial!), and linked video now has RecheckedAt set.
	dynAfter, _, _ := b.lib.GetItem(savedDyn.ItemKey)
	if dynAfter.Status != "complete" || len(dynAfter.Missing) != 0 {
		t.Fatalf("complete dynamic was modified/degraded: status=%q missing=%+v", dynAfter.Status, dynAfter.Missing)
	}
	vidAfter, _, _ := b.lib.GetItem("bilibili:video:BV1dynDead001")
	if vidAfter.RecheckedAt == "" {
		t.Fatal("deleted linked video must have RecheckedAt stamped to arm Gate C 7-day cooldown")
	}
	// Second inspection immediately skips due to Gate C cooldown!
	dec2 := b.inspectBilibiliCachedDynamicDeferred(remoteDyn, dynAfter, QueueOriginFullCache)
	if dec2.action != inspectSkipNoOp {
		t.Fatalf("second inspection within 7d Gate C cooldown must skip (no loop), got %+v", dec2)
	}
	vidAfter.Status = "partial"
	vidAfter.Missing = []library.MissingRecord{{Item: "P02.mp4", Reason: "network"}}
	_, err = b.lib.SaveItemMetadataOnly(vidDir, vidAfter)
	testutil.NoError(t, err)
	if dec := b.inspectBilibiliCachedDynamicDeferred(remoteDyn, dynAfter, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp {
		t.Fatal("linked partial bypassed cooldown")
	}
	vidAfter.RecheckedAt = ""
	_, err = b.lib.SaveItemMetadataOnly(vidDir, vidAfter)
	testutil.NoError(t, err)
	dynAfter.CacheStandardVersion--
	_, err = b.lib.SaveItemMetadataOnly(dynDir, dynAfter)
	testutil.NoError(t, err)
	retry := b.inspectBilibiliCachedDynamicDeferred(remoteDyn, dynAfter, CacheQueueOriginBackfill)
	if retry.enqueue == nil || retry.postInspect == nil {
		t.Fatal("missing independent linked video and dynamic handling")
	}
	transient.Store(true)
	failed, probeErr := retry.enqueue(ctx)
	if probeErr == nil || failed.itemKey != vidAfter.ItemKey {
		t.Fatalf("lost linked key: %q %v", failed.itemKey, probeErr)
	}
	retry.postInspect()
	env := &queueStepEnv{m: b.queue, siteID: site.Bilibili, entry: &cacheQueueEntry{rec: cacheQueueRecord{Site: "bilibili", List: CacheQueueListSiteBackfill}}}
	out := (&siteBackfillJob{}).finalizeSiteBackfillItemLocked(ctx, env, dynAfter.ItemKey, "", failed, retry.postInspect, nil, probeErr, false, false, false)
	if out.afterUnlock == nil {
		t.Fatalf("unexpected queue outcome: %v", out.kind)
	}
	out.afterUnlock()
	if dec := b.inspectBilibiliCachedDynamicDeferred(remoteDyn, dynAfter, CacheQueueOriginBackfill); dec.action != inspectSkipNoOp {
		t.Fatal("second dynamic reprobed the same failed video")
	}
	transient.Store(false)
	clock.Advance(8 * 24 * time.Hour)
	retry = b.inspectBilibiliCachedDynamicDeferred(remoteDyn, dynAfter, CacheQueueOriginBackfill)
	if retry.enqueue == nil {
		t.Fatal("linked video cooldown never expired")
	}
	_, err = retry.enqueue(ctx)
	testutil.NoError(t, err)
	video, _, _ := b.lib.GetItemMetaOnly(vidAfter.ItemKey)
	dynamic, _, _ := b.lib.GetItemMetaOnly(savedDyn.ItemKey)
	if !library.IsAutoRecheckSkipped(video) || dynamic.CacheStandardVersion != library.BilibiliDynamicStandardVersion {
		t.Fatal("deleted video not paused or dynamic not upgraded")
	}
}
