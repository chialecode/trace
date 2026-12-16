package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/storage"
)

func serveSyntheticBiliMedia(w http.ResponseWriter, r *http.Request, contentType string, data []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Accept-Ranges", "bytes")
	if r.Header.Get("Range") != "" {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-%d/%d", len(data)-1, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data)
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

func TestBilibiliFullCacheDay15ProbesEarlyCachedVideoAndSkipsPost72hCeiling(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	videoM4S, err := download.BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatal(err)
	}
	audioM4S, err := download.BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatal(err)
	}

	pubDay15 := nowStart.Add(-15 * 24 * time.Hour)
	pubDay5 := nowStart.Add(-5 * 24 * time.Hour)

	var (
		srvURL       string
		mu           sync.Mutex
		viewHits     = make(map[string]int)
		playURLHits  = make(map[int64]int)
		totalViews   atomic.Int32
		totalPlayURL atomic.Int32
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":29810,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/space/wbi/arc/search":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"list": map[string]any{
						"vlist": []map[string]any{
							{"bvid": "BV1d15prb0001", "title": "第15天升级4K", "description": "简介", "length": "00:02", "created": pubDay15.Unix()},
							{"bvid": "BV1d15ceil002", "title": "72h后已达上限15d", "description": "简介", "length": "00:02", "created": pubDay15.Unix()},
							{"bvid": "BV1d05ceil003", "title": "72h后已达上限5d", "description": "简介", "length": "00:02", "created": pubDay5.Unix()},
							{"bvid": "BV1d15same004", "title": "第15天探测确认上限", "description": "简介", "length": "00:02", "created": pubDay15.Unix()},
						},
					},
					"page": map[string]any{"pn": 1, "ps": 30, "count": 4},
				},
			})
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			bvid := r.URL.Query().Get("bvid")
			totalViews.Add(1)
			mu.Lock()
			viewHits[bvid]++
			mu.Unlock()
			cid := int64(298101)
			title := "第15天升级4K"
			pubTs := pubDay15.Unix()
			switch bvid {
			case "BV1d15ceil002":
				cid = 298102
				title = "72h后已达上限15d"
			case "BV1d05ceil003":
				cid = 298103
				title = "72h后已达上限5d"
				pubTs = pubDay5.Unix()
			case "BV1d15same004":
				cid = 298104
				title = "第15天探测确认上限"
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      cid,
					"title":    title,
					"desc":     "简介",
					"pubdate":  pubTs,
					"duration": 2,
					"owner":    map[string]any{"mid": 29810, "name": "UP298"},
					"pages":    []map[string]any{{"cid": cid, "page": 1, "part": "P1", "duration": 2}},
				},
			})
		case "/x/player/wbi/playurl":
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			totalPlayURL.Add(1)
			mu.Lock()
			playURLHits[cid]++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			videos := []map[string]any{
				{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 3000000, "baseUrl": srvURL + "/stream/v.m4s"},
			}
			acceptQn := []int{80}
			if cid == 298101 {
				// Delayed 4K transcode arrived after initial cache!
				videos = append([]map[string]any{
					{"id": 120, "codecid": 12, "codecs": "hev1", "width": 3840, "height": 2160, "bandwidth": 12000000, "baseUrl": srvURL + "/stream/v.m4s"},
				}, videos...)
				acceptQn = []int{120, 80}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": acceptQn,
					"dash": map[string]any{
						"duration": 2,
						"video":    videos,
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": srvURL + "/stream/a.m4s"}},
					},
				},
			})
		case "/x/player/wbi/v2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"subtitle": map[string]any{"subtitles": []any{}}, "view_points": []any{}},
			})
		case "/stream/v.m4s":
			serveSyntheticBiliMedia(w, r, "video/mp4", videoM4S)
		case "/stream/a.m4s":
			serveSyntheticBiliMedia(w, r, "audio/mp4", audioM4S)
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
			NowFunc:        clock.Now,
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
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_298; bili_jct=csrf_298; DedeUserID=29810", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.DelayedQualityRecheck = false
	curSet.Download.VideoQuality = "best"
	curSet.VideoQuality = "best"
	curSet.Download.PreferLosslessAudio = false
	curSet.Download.PreferDolbyAudio = false
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	seed := func(bvid, title string, cid int64, pubAt, cachedAt, probedAt time.Time) {
		t.Helper()
		dir := filepath.Join(b.lib.CacheDir(), "bilibili", "29810", "videos", bvid)
		mf := writeVerifiedLocalFile(t, dir, "P01.mp4", []byte("LOCAL_1080P_"+bvid), "video", 1920, 1080, 2)
		if _, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version:              1,
			ID:                   "video:" + bvid,
			Site:                 "bilibili",
			Kind:                 "video",
			Status:               "complete",
			Title:                title,
			Desc:                 "简介",
			PubTs:                pubAt.Unix(),
			CachedAt:             cachedAt.Format(time.RFC3339),
			Duration:             2,
			RemotePartCount:      1,
			CacheStandardVersion: library.BilibiliVideoStandardVersion,
			Author:               library.ItemAuthor{Site: "bilibili", Mid: 29810, UID: "29810", Name: "UP298"},
			Media:                []library.MediaFile{mf},
			Parts: []library.VideoPartRecord{{
				CID:             cid,
				Page:            1,
				Title:           "P1",
				Duration:        2,
				File:            "P01.mp4",
				DanmakuState:    "skipped",
				SubtitleState:   "skipped",
				ChaptersChecked: true,
				Video:           library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080, QualityName: "1080P 高清"},
				Audio:           library.PartAudioInfo{Quality: 30280, Name: "192K 高音质"},
				Available: library.PartAvailableInfo{
					AcceptQuality: []int{80},
					Returned:      []int{80},
					BestVideo:     80,
					BestAudio:     30280,
					ProbedAt:      probedAt.Format(time.RFC3339),
				},
			}},
		}); sErr != nil {
			t.Fatal(sErr)
		}
	}

	// 1. Cached 1h after publish, now day 15 -> MUST probe once and upgrade 1080P -> 4K!
	seed("BV1d15prb0001", "第15天升级4K", 298101, pubDay15, pubDay15.Add(1*time.Hour), pubDay15.Add(1*time.Hour))
	// 2. Probed >= 72h after publish (day 15) -> Gate B MUST skip with 0 requests!
	seed("BV1d15ceil002", "72h后已达上限15d", 298102, pubDay15, pubDay15.Add(1*time.Hour), pubDay15.Add(75*time.Hour))
	// 3. Probed >= 72h after publish (day 5, < 14d!) -> Gate B MUST skip with 0 requests!
	seed("BV1d05ceil003", "72h后已达上限5d", 298103, pubDay5, pubDay5.Add(1*time.Hour), pubDay5.Add(75*time.Hour))
	// 4. Cached 1h after publish, now day 15, remote still 1080P -> MUST probe once and then converge!
	seed("BV1d15same004", "第15天探测确认上限", 298104, pubDay15, pubDay15.Add(1*time.Hour), pubDay15.Add(1*time.Hour))

	b.queue.Start(ctx)
	q1, err := b.EnqueueCacheQueue(ctx, CacheQueueRequest{
		Site:   "bilibili",
		List:   "videos",
		User:   "29810",
		Origin: QueueOriginFullCache,
	})
	if err != nil {
		t.Fatalf("EnqueueCacheQueue sweep 1: %v", err)
	}
	waitBackfillCompleteWithFakeClock(t, b, clock, q1.ID, "day 15 full_cache sweep 1 completed")

	mu.Lock()
	if viewHits["BV1d15ceil002"] != 0 || playURLHits[298102] != 0 {
		mu.Unlock()
		t.Fatalf("BV1d15ceil002 (ProbedAt>=PubTs+72h at day 15) must skip with 0 requests, got view=%d playurl=%d",
			viewHits["BV1d15ceil002"], playURLHits[298102])
	}
	if viewHits["BV1d05ceil003"] != 0 || playURLHits[298103] != 0 {
		mu.Unlock()
		t.Fatalf("BV1d05ceil003 (ProbedAt>=PubTs+72h at day 5) must skip with 0 requests, got view=%d playurl=%d",
			viewHits["BV1d05ceil003"], playURLHits[298103])
	}
	if viewHits["BV1d15prb0001"] == 0 || playURLHits[298101] == 0 {
		mu.Unlock()
		t.Fatalf("BV1d15prb0001 (ProbedAt=PubTs+1h at day 15) MUST be probed, got view=%d playurl=%d",
			viewHits["BV1d15prb0001"], playURLHits[298101])
	}
	if viewHits["BV1d15same004"] != 1 || playURLHits[298104] != 1 {
		mu.Unlock()
		t.Fatalf("BV1d15same004 (ProbedAt=PubTs+1h at day 15) MUST be probed once, got view=%d playurl=%d",
			viewHits["BV1d15same004"], playURLHits[298104])
	}
	mu.Unlock()

	gotUp, ok, err := b.GetLibraryItem("bilibili:video:BV1d15prb0001")
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem BV1d15prb0001: ok=%v err=%v", ok, err)
	}
	if len(gotUp.Parts) != 1 || gotUp.Parts[0].Video.Quality != 120 {
		t.Fatalf("BV1d15prb0001 expected upgrade to 4K (120), got %+v", gotUp.Parts)
	}
	if !library.BilibiliAllPartsProbedAfterPublishWindow(gotUp) {
		t.Fatalf("BV1d15prb0001 ProbedAt must be >= PubTs+72h after upgrade, got %+v", gotUp.Parts[0].Available)
	}
	if gotUp.QualityRecheckedAt == "" {
		t.Fatal("BV1d15prb0001 expected QualityRecheckedAt stamped after post-72h full_cache upgrade")
	}

	gotSame, ok, err := b.GetLibraryItem("bilibili:video:BV1d15same004")
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem BV1d15same004: ok=%v err=%v", ok, err)
	}
	if !library.BilibiliAllPartsProbedAfterPublishWindow(gotSame) || gotSame.RecheckedAt == "" || gotSame.QualityRecheckedAt == "" {
		t.Fatalf("BV1d15same004 must update ProbedAt>=PubTs+72h + RecheckedAt + QualityRecheckedAt, got probed=%q rec=%q qrec=%q",
			gotSame.Parts[0].Available.ProbedAt, gotSame.RecheckedAt, gotSame.QualityRecheckedAt)
	}

	// Sweep #2: advance 10 days (past Gate C 7-day cooldown!) -> ALL 4 items skip at Gate B with 0 API calls!
	clock.Advance(10 * 24 * time.Hour)
	viewsBefore := totalViews.Load()
	playBefore := totalPlayURL.Load()
	q2, err := b.EnqueueCacheQueue(ctx, CacheQueueRequest{
		Site:   "bilibili",
		List:   "videos",
		User:   "29810",
		Origin: QueueOriginFullCache,
	})
	if err != nil {
		t.Fatalf("EnqueueCacheQueue sweep 2: %v", err)
	}
	waitBackfillCompleteWithFakeClock(t, b, clock, q2.ID, "sweep 2 completed")

	if totalViews.Load() != viewsBefore || totalPlayURL.Load() != playBefore {
		t.Fatalf("sweep 2 after post-72h probes MUST skip all 4 videos with 0 calls, got delta view=%d playurl=%d",
			totalViews.Load()-viewsBefore, totalPlayURL.Load()-playBefore)
	}
}

func TestBilibiliRecheckWindowMultiPartAndGateCGenuineRecheckOnly(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)
	pubDay15 := nowStart.Add(-15 * 24 * time.Hour)

	var (
		mu          sync.Mutex
		playURLCIDs []int64
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":29811,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			bvid := r.URL.Query().Get("bvid")
			if bvid == "BV1dead298001" {
				_, _ = fmt.Fprint(w, `{"code":-404,"message":"稿件不见了"}`)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      298110,
					"title":    "多P部分早期探测",
					"desc":     "简介",
					"pubdate":  pubDay15.Unix(),
					"duration": 120,
					"owner":    map[string]any{"mid": 29811, "name": "UP298"},
					"pages": []map[string]any{
						{"cid": 298201, "page": 1, "part": "P1", "duration": 60},
						{"cid": 298202, "page": 2, "part": "P2", "duration": 60},
					},
				},
			})
		case "/x/player/wbi/playurl":
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			mu.Lock()
			playURLCIDs = append(playURLCIDs, cid)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{80},
					"dash": map[string]any{
						"duration": 60,
						"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v80.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/a192.m4s"}},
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
			NowFunc:        clock.Now,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	defer func() { _ = b.Close() }()
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_mp; bili_jct=csrf_mp; DedeUserID=29811", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.PreferLosslessAudio = false
	curSet.Download.PreferDolbyAudio = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Subcase A: 2-part video where P1 has ProbedAt >= PubTs+72h, but P2 only has ProbedAt = PubTs+1h.
	mpDir := filepath.Join(b.lib.CacheDir(), "bilibili", "29811", "videos", "BV1mp29800001")
	mf1 := writeVerifiedLocalFile(t, mpDir, "P01.mp4", []byte("P1_DATA"), "video", 1920, 1080, 60)
	mf2 := writeVerifiedLocalFile(t, mpDir, "P02.mp4", []byte("P2_DATA"), "video", 1920, 1080, 60)
	mpMeta, err := b.lib.SaveItem(mpDir, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1mp29800001",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "多P部分早期探测",
		Desc:                 "简介",
		PubTs:                pubDay15.Unix(),
		Duration:             120,
		RemotePartCount:      2,
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 29811, UID: "29811", Name: "UP298"},
		Media:                []library.MediaFile{mf1, mf2},
		Parts: []library.VideoPartRecord{
			{
				CID: 298201, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
				Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
				Audio:     library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{AcceptQuality: []int{80}, Returned: []int{80}, BestVideo: 80, BestAudio: 30280, ProbedAt: pubDay15.Add(80 * time.Hour).Format(time.RFC3339)},
			},
			{
				CID: 298202, Page: 2, Title: "P2", Duration: 60, File: "P02.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
				Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
				Audio:     library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{AcceptQuality: []int{80}, Returned: []int{80}, BestVideo: 80, BestAudio: 30280, ProbedAt: pubDay15.Add(1 * time.Hour).Format(time.RFC3339)},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	vItem := bilibili.UserVideoItem{BVID: "BV1mp29800001", Title: "多P部分早期探测", Description: "简介", DurationSec: 120}
	dec1 := b.inspectBilibiliCachedVideo(vItem, mpMeta, QueueOriginFullCache, 29811)
	if dec1.action != inspectProbePaced {
		t.Fatalf("2P video with P2 ProbedAt < PubTs+72h must NOT skip Gate B, got action=%v", dec1.action)
	}
	if _, err := b.probeBilibiliCachedVideo(ctx, vItem, mpMeta, QueueOriginFullCache, 29811); err != nil {
		t.Fatalf("probeBilibiliCachedVideo 2P: %v", err)
	}
	mu.Lock()
	probedP1 := false
	probedP2 := false
	for _, cid := range playURLCIDs {
		if cid == 298201 {
			probedP1 = true
		}
		if cid == 298202 {
			probedP2 = true
		}
	}
	mu.Unlock()
	if probedP1 || !probedP2 {
		t.Fatalf("expected only P2 (CID 298202) with pre-72h ProbedAt to be probed (P1 already >=72h at ceiling), got cids=%v", playURLCIDs)
	}
	afterMP, _, err := b.GetLibraryItem(mpMeta.ItemKey)
	if err != nil {
		t.Fatal(err)
	}
	if !library.BilibiliAllPartsProbedAfterPublishWindow(afterMP) {
		t.Fatalf("expected all parts ProbedAt >= PubTs+72h after probe, got %+v", afterMP.Parts)
	}
	clock.Advance(10 * 24 * time.Hour)
	if dec2 := b.inspectBilibiliCachedVideo(vItem, afterMP, QueueOriginFullCache, 29811); dec2.action != inspectSkipNoOp {
		t.Fatalf("expected 2P video to skip at Gate B once all parts probed >= PubTs+72h, got action=%v", dec2.action)
	}

	// Subcase B: Genuine recheck yielding -404 arms Gate C 7-day cooldown and preserves V1 untouched.
	deadDir := filepath.Join(b.lib.CacheDir(), "bilibili", "29811", "videos", "BV1dead298001")
	deadMF := writeVerifiedLocalFile(t, deadDir, "P01.mp4", []byte("KEEP_V1_DEAD"), "video", 1920, 1080, 60)
	deadMeta, err := b.lib.SaveItem(deadDir, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1dead298001",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "已下架视频",
		Desc:                 "简介",
		PubTs:                pubDay15.Unix(),
		Duration:             60,
		RemotePartCount:      1,
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 29811, UID: "29811", Name: "UP298"},
		Media:                []library.MediaFile{deadMF},
		Parts: []library.VideoPartRecord{{
			CID: 298299, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
			Audio:     library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280, ProbedAt: pubDay15.Add(1 * time.Hour).Format(time.RFC3339)},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	deadV := bilibili.UserVideoItem{BVID: "BV1dead298001", Title: "已下架视频", Description: "简介", DurationSec: 60}
	if _, err := b.probeBilibiliCachedVideo(ctx, deadV, deadMeta, QueueOriginFullCache, 29811); err != nil {
		t.Fatalf("probeBilibiliCachedVideo(-404): %v", err)
	}
	deadAfter, _, _ := b.GetLibraryItem(deadMeta.ItemKey)
	if deadAfter.RecheckedAt == "" || deadAfter.RecheckedStandardVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("genuine -404 recheck must arm Gate C cooldown, got rechecked=%q std=%d",
			deadAfter.RecheckedAt, deadAfter.RecheckedStandardVersion)
	}
	if decCool := b.inspectBilibiliCachedVideo(deadV, deadAfter, QueueOriginFullCache, 29811); decCool.action != inspectSkipNoOp {
		t.Fatalf("Gate C must skip genuine -404 video within 7d cooldown, got action=%v", decCool.action)
	}
	if raw, _ := os.ReadFile(filepath.Join(deadDir, "P01.mp4")); string(raw) != "KEEP_V1_DEAD" {
		t.Fatalf("V1 file altered on -404 probe: %q", string(raw))
	}
}

func TestBilibiliRecheckCoordinationWithDelayedQualityRecheckZeroDuplicateProbes(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(pubAt.Add(75 * time.Hour)) // Day 3+ (post-72h)

	var (
		mu          sync.Mutex
		viewHits    = make(map[string]int)
		playURLHits = make(map[int64]int)
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":29812,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/space/wbi/arc/search":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"list": map[string]any{
						"vlist": []map[string]any{
							{"bvid": "BV1crd2980001", "title": "协同测试A", "description": "简介", "length": "01:00", "created": pubAt.Unix()},
							{"bvid": "BV1crd2980002", "title": "协同测试B", "description": "简介", "length": "01:00", "created": pubAt.Unix()},
						},
					},
					"page": map[string]any{"pn": 1, "ps": 30, "count": 2},
				},
			})
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			bvid := r.URL.Query().Get("bvid")
			mu.Lock()
			viewHits[bvid]++
			mu.Unlock()
			cid := int64(298301)
			title := "协同测试A"
			if bvid == "BV1crd2980002" {
				cid = 298302
				title = "协同测试B"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      cid,
					"title":    title,
					"desc":     "简介",
					"pubdate":  pubAt.Unix(),
					"duration": 60,
					"owner":    map[string]any{"mid": 29812, "name": "UP298"},
					"pages":    []map[string]any{{"cid": cid, "page": 1, "part": "P1", "duration": 60}},
				},
			})
		case "/x/player/wbi/playurl":
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			mu.Lock()
			playURLHits[cid]++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{80},
					"dash": map[string]any{
						"duration": 60,
						"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/v80.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": "https://upos-sz-mirrorcos.bilivideo.com/a192.m4s"}},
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
			NowFunc:        clock.Now,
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
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_crd; bili_jct=csrf_crd; DedeUserID=29812", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.DelayedQualityRecheck = true
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.PreferLosslessAudio = false
	curSet.Download.PreferDolbyAudio = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	seedEarly := func(bvid, title string, cid int64) library.ItemMetadata {
		dir := filepath.Join(b.lib.CacheDir(), "bilibili", "29812", "videos", bvid)
		mf := writeVerifiedLocalFile(t, dir, "P01.mp4", []byte("EARLY_"+bvid), "video", 1920, 1080, 60)
		saved, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version:              1,
			ID:                   "video:" + bvid,
			Site:                 "bilibili",
			Kind:                 "video",
			Status:               "complete",
			Title:                title,
			Desc:                 "简介",
			PubTs:                pubAt.Unix(),
			CachedAt:             pubAt.Add(1 * time.Hour).Format(time.RFC3339),
			Duration:             60,
			RemotePartCount:      1,
			CacheStandardVersion: library.BilibiliVideoStandardVersion,
			Author:               library.ItemAuthor{Site: "bilibili", Mid: 29812, UID: "29812", Name: "UP298"},
			Media:                []library.MediaFile{mf},
			Parts: []library.VideoPartRecord{{
				CID: 298301, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
				Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
				Audio:     library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{AcceptQuality: []int{80}, Returned: []int{80}, BestVideo: 80, BestAudio: 30280, ProbedAt: pubAt.Add(1 * time.Hour).Format(time.RFC3339)},
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		if saved.Parts[0].CID != cid {
			saved.Parts[0].CID = cid
			saved, sErr = b.lib.SaveItem(dir, saved)
			if sErr != nil {
				t.Fatal(sErr)
			}
		}
		return saved
	}

	// Order A: #297 delayed quality_recheck probes BV1crd2980001 first at PubTs+75h ->
	// then full_cache runs 10 days later (past Gate C 7d cooldown) and skips with 0 requests!
	itemA := seedEarly("BV1crd2980001", "协同测试A", 298301)
	b.queue.Start(ctx)
	started := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now())
	if len(started) != 1 {
		t.Fatalf("expected 1 delayed quality_recheck task for itemA, got %v", started)
	}
	waitBackfillCompleteWithFakeClock(t, b, clock, started[0], "delayed quality_recheck for itemA completed")

	// Order B: Seed itemB, enqueue into quality_recheck (stock_recheck) BEFORE full_cache runs,
	// let full_cache probe itemB first at PubTs+10d, then verify quality_recheck drops itemB with 0 duplicate calls!
	clock.Advance(10 * 24 * time.Hour)
	itemB := seedEarly("BV1crd2980002", "协同测试B", 298302)
	// First run full_cache (covers BOTH itemA from Order A and itemB from Order B).
	qFC, err := b.EnqueueCacheQueue(ctx, CacheQueueRequest{
		Site:   "bilibili",
		List:   "videos",
		User:   "29812",
		Origin: QueueOriginFullCache,
	})
	if err != nil {
		t.Fatalf("EnqueueCacheQueue full_cache: %v", err)
	}
	waitBackfillCompleteWithFakeClock(t, b, clock, qFC.ID, "full_cache sweep completed")

	// Verify #297 scheduler does NOT enqueue itemB after full_cache already probed it >= 72h.
	if extra := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now()); len(extra) != 0 {
		t.Fatalf("scheduleDueDelayedQualityRechecks must NOT re-enqueue itemB after full_cache post-72h probe, got %v", extra)
	}
	// Even if itemA/itemB were already queued in stock_recheck before full_cache ran,
	// quality_recheck must drop both with 0 duplicate API calls!
	qStock, err := b.EnqueueQualityRecheckKeys(site.Bilibili, []string{itemA.ItemKey, itemB.ItemKey}, CacheQueueOriginStockRecheck)
	if err != nil {
		t.Fatalf("EnqueueQualityRecheckKeys(stock_recheck): %v", err)
	}
	waitBackfillCompleteWithFakeClock(t, b, clock, qStock.ID, "stock_recheck drop completed")

	mu.Lock()
	defer mu.Unlock()
	if viewHits["BV1crd2980001"] != 1 || playURLHits[298301] != 1 {
		t.Fatalf("Order A (delayed recheck -> full_cache -> stock_recheck) expected exactly 1 view & 1 PlayURL, got view=%d playurl=%d",
			viewHits["BV1crd2980001"], playURLHits[298301])
	}
	if viewHits["BV1crd2980002"] != 1 || playURLHits[298302] != 1 {
		t.Fatalf("Order B (full_cache -> delayed/stock_recheck) expected exactly 1 view & 1 PlayURL, got view=%d playurl=%d",
			viewHits["BV1crd2980002"], playURLHits[298302])
	}
}

func TestBilibiliStockSelfHealSelectionGateReleaseAndExecution(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	videoM4S, err := download.BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatal(err)
	}
	audioM4S, err := download.BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatal(err)
	}

	loc := testLocations(t)
	if err := os.MkdirAll(loc.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(loc.DefaultCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Disable DelayedQualityRecheck in settings.json AND mark #297's stock seed already completed
	// to prove #298's stock_bili_probed_recheck_seed_v1 runs independently and offline!
	setStore, _, _, err := settings.Open(filepath.Join(loc.DataDir, "settings.json"), loc.DefaultCacheDir)
	if err != nil {
		t.Fatal(err)
	}
	initSet := setStore.Get()
	initSet.DelayedQualityRecheck = false
	initSet.Download.VideoQuality = "best"
	initSet.VideoQuality = "best"
	initSet.Download.PreferLosslessAudio = false
	initSet.Download.PreferDolbyAudio = false
	initSet.Download.SaveCover = false
	initSet.Download.SaveDanmaku = false
	initSet.Download.SaveSubtitles = false
	if _, err := setStore.Update(initSet); err != nil {
		t.Fatal(err)
	}

	preMarkers := selfHealFile{
		Version: selfHealSchemaVersion,
		Markers: map[string]SelfHealMarkerRecord{
			selfHealMarkerSwapV1:                         {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerHashMismatchLocalModifiedV1:    {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerMediaIDOfflineBackfillV2:       {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerBiliVideoTextHistoryBackfillV1: {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerStockQualityRecheckSeedV1:      {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerVideoQualityMetadataBackfillV1: {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
		},
	}
	if err := storage.WriteJSONAtomic(filepath.Join(loc.DataDir, selfHealFileName), preMarkers, 0o600); err != nil {
		t.Fatal(err)
	}

	// Pre-seed stock items directly into library.db + item.json BEFORE Backend startup.
	db, _, _, err := storage.OpenSQLite(filepath.Join(loc.DataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithDataDir(db, loc.DefaultCacheDir, loc.DataDir)
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	pubDay20 := nowStart.Add(-20 * 24 * time.Hour)
	pubDay5 := nowStart.Add(-5 * 24 * time.Hour)
	pubDay2 := nowStart.Add(-48 * time.Hour)

	saveStockVid := func(bvid string, meta library.ItemMetadata, fileNames ...string) string {
		t.Helper()
		dir := filepath.Join(loc.DefaultCacheDir, "bilibili", "29820", "videos", bvid)
		var mfs []library.MediaFile
		for _, fn := range fileNames {
			mfs = append(mfs, writeVerifiedLocalFile(t, dir, fn, []byte("STOCK_V1_"+bvid+"_"+fn), "video", 1920, 1080, 2))
		}
		meta.Media = mfs
		if _, sErr := libStore.SaveItem(dir, meta); sErr != nil {
			t.Fatal(sErr)
		}
		return dir
	}

	// Eligible #1: PubTs=now-5d, ProbedAt=PubTs+1h, stale pre-72h RecheckedAt/UpgradeCheckedAt inside 7d Gate C!
	dirElig1 := saveStockVid("BV1s298ok0001", library.ItemMetadata{
		Version: 1, ID: "video:BV1s298ok0001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "存量1-早期探测带旧冷却", Desc: "简介", PubTs: pubDay5.Unix(), Duration: 2, RemotePartCount: 1,
		CachedAt:                 pubDay5.Add(1 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion:     library.BilibiliVideoStandardVersion,
		RecheckedAt:              pubDay5.Add(2 * time.Hour).Format(time.RFC3339),
		UpgradeCheckedAt:         pubDay5.Add(2 * time.Hour).Format(time.RFC3339),
		RecheckedStandardVersion: library.BilibiliVideoStandardVersion,
		Author:                   library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
		Parts: []library.VideoPartRecord{{
			CID: 298401, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
			Audio:     library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{AcceptQuality: []int{80}, Returned: []int{80}, BestVideo: 80, BestAudio: 30280, ProbedAt: pubDay5.Add(1 * time.Hour).Format(time.RFC3339)},
		}},
	}, "P01.mp4")

	// Eligible #2: PubTs=now-20d, CachedAt=PubTs+10d (outside #297's 72h cache window), ProbedAt="" (missing!).
	dirElig2 := saveStockVid("BV1s298miss02", library.ItemMetadata{
		Version: 1, ID: "video:BV1s298miss02", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "存量2-缺ProbedAt", Desc: "简介", PubTs: pubDay20.Unix(), Duration: 2, RemotePartCount: 1,
		CachedAt:             pubDay20.Add(10 * 24 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
		Parts: []library.VideoPartRecord{{
			CID: 298402, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
			Audio:     library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280},
		}},
	}, "P01.mp4")

	// Eligible #3: 2P video where P1 ProbedAt >= 72h, but P2 ProbedAt < 72h.
	saveStockVid("BV1s298mp0003", library.ItemMetadata{
		Version: 1, ID: "video:BV1s298mp0003", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "存量3-多P缺P2探测", Desc: "简介", PubTs: pubDay20.Unix() + 60, Duration: 4, RemotePartCount: 2,
		CachedAt:             pubDay20.Add(1 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
		Parts: []library.VideoPartRecord{
			{
				CID: 298403, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
				Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
				Audio:     library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{AcceptQuality: []int{80}, Returned: []int{80}, BestVideo: 80, BestAudio: 30280, ProbedAt: pubDay20.Add(90 * time.Hour).Format(time.RFC3339)},
			},
			{
				CID: 298404, Page: 2, Title: "P2", Duration: 2, File: "P02.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
				Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
				Audio:     library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{AcceptQuality: []int{80}, Returned: []int{80}, BestVideo: 80, BestAudio: 30280, ProbedAt: pubDay20.Add(2 * time.Hour).Format(time.RFC3339)},
			},
		},
	}, "P01.mp4", "P02.mp4")

	// Excluded #1: ProbedAt == PubTs + 72h (exact boundary -> already satisfied).
	saveStockVid("BV1s298post72", library.ItemMetadata{
		Version: 1, ID: "video:BV1s298post72", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "排除-已满72h探测", PubTs: pubDay20.Unix(), Duration: 2, CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
		Parts: []library.VideoPartRecord{{
			CID: 298411, Page: 1, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 80}, Audio: library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280, ProbedAt: pubDay20.Add(72 * time.Hour).Format(time.RFC3339)},
		}},
	}, "P01.mp4")

	// Excluded #2: QualityRecheckedAt >= PubTs + 72h.
	saveStockVid("BV1s298qrec02", library.ItemMetadata{
		Version: 1, ID: "video:BV1s298qrec02", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "排除-已QualityRecheckedAt", PubTs: pubDay20.Unix(), Duration: 2,
		QualityRecheckedAt: pubDay20.Add(80 * time.Hour).Format(time.RFC3339),
		Author:             library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
		Parts: []library.VideoPartRecord{{
			CID: 298412, Page: 1, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 80}, Audio: library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{ProbedAt: pubDay20.Add(1 * time.Hour).Format(time.RFC3339)},
		}},
	}, "P01.mp4")

	// Eligible #4: Legacy 0-PlayURL >=14d full_cache sweep stamped RecheckedAt=PubTs+15d
	// while ProbedAt stayed < PubTs+72h and QualityRecheckedAt is empty (also outside
	// #297's 72h CachedAt window) -> MUST STILL be selected & have Gate C released!
	saveStockVid("BV1s298swp004", library.ItemMetadata{
		Version: 1, ID: "video:BV1s298swp004", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "存量4-旧0PlayURL扫库冷却", Desc: "简介", PubTs: pubDay20.Unix() + 120, Duration: 2, RemotePartCount: 1,
		CachedAt:                 pubDay20.Add(10 * 24 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion:     library.BilibiliVideoStandardVersion,
		RecheckedAt:              pubDay20.Add(15 * 24 * time.Hour).Format(time.RFC3339),
		UpgradeCheckedAt:         pubDay20.Add(15 * 24 * time.Hour).Format(time.RFC3339),
		RecheckedStandardVersion: library.BilibiliVideoStandardVersion,
		Author:                   library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
		Parts: []library.VideoPartRecord{{
			CID: 298413, Page: 1, Title: "P1", Duration: 2, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video:     library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
			Audio:     library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{AcceptQuality: []int{80}, Returned: []int{80}, BestVideo: 80, BestAudio: 30280, ProbedAt: pubDay20.Add(1 * time.Hour).Format(time.RFC3339)},
		}},
	}, "P01.mp4")

	// Excluded #4: now - PubTs < 72h (48h old).
	saveStockVid("BV1s298young4", library.ItemMetadata{
		Version: 1, ID: "video:BV1s298young4", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "排除-未满72h", PubTs: pubDay2.Unix(), Duration: 2,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
		Parts: []library.VideoPartRecord{{
			CID: 298414, Page: 1, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 80}, Audio: library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{ProbedAt: pubDay2.Add(1 * time.Hour).Format(time.RFC3339)},
		}},
	}, "P01.mp4")

	// Excluded #5: SkipAutoRecheck at current standard.
	saveStockVid("BV1s298skip05", library.ItemMetadata{
		Version: 1, ID: "video:BV1s298skip05", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "排除-SkipAutoRecheck", PubTs: pubDay20.Unix(), Duration: 2,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: library.BilibiliVideoStandardVersion,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
		Parts: []library.VideoPartRecord{{
			CID: 298415, Page: 1, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 80}, Audio: library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{ProbedAt: pubDay20.Add(1 * time.Hour).Format(time.RFC3339)},
		}},
	}, "P01.mp4")

	// Excluded #6: Archived snapshot.
	saveStockVid("BV1s298ok0001__v1-1760000000", library.ItemMetadata{
		Version: 1, ID: "video:BV1s298ok0001__v1-1760000000", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "排除-归档快照", PubTs: pubDay20.Unix(), Duration: 2,
		ArchivedOf: "bilibili:video:BV1s298ok0001",
		Author:     library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
		Parts: []library.VideoPartRecord{{
			CID: 298416, Page: 1, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 80}, Audio: library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{ProbedAt: pubDay20.Add(1 * time.Hour).Format(time.RFC3339)},
		}},
	}, "P01.mp4")

	// Excluded #7: Bilibili dynamic (not video).
	dynDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "29820", "dynamics", "92980001")
	if err := os.MkdirAll(dynDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(dynDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:92980001", Site: "bilibili", Kind: "dynamic", Status: "complete",
		Title: "排除-B站动态", Text: "正文", PubTs: pubDay20.Unix(),
		Author: library.ItemAuthor{Site: "bilibili", Mid: 29820, UID: "29820", Name: "UP298"},
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	// Step 1: Boot Backend completely offline (NO site endpoints -> guarantees 0 network requests).
	b1, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	b1Closed := false
	defer func() {
		if !b1Closed {
			_ = b1.Close()
		}
	}()
	if err := b1.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	// Verify marker in self-heal.json has accurate counts and zero leaked paths/IDs.
	rawSH, err := os.ReadFile(filepath.Join(loc.DataDir, selfHealFileName))
	if err != nil {
		t.Fatalf("read self-heal.json: %v", err)
	}
	if strings.Contains(string(rawSH), "BV1s298") || strings.Contains(string(rawSH), loc.DefaultCacheDir) {
		t.Fatalf("self-heal.json leaked BVID or path:\n%s", string(rawSH))
	}
	marker, ok := b1.selfHeal.marker(selfHealMarkerStockBiliProbedRecheckSeedV1)
	if !ok {
		t.Fatal("missing stock_bili_probed_recheck_seed_v1 marker in self-heal.json")
	}
	if marker.Stats["total"] != 4 || marker.Stats["releasedGateC"] != 2 {
		t.Fatalf("unexpected stock_bili_probed_recheck_seed_v1 stats: %+v", marker.Stats)
	}

	// Verify Gate B & Gate C are both released on Eligible #1 (stale pre-72h RecheckedAt)
	// AND Eligible #4 (stale legacy 0-PlayURL >=14d RecheckedAt cleared offline).
	elig1After, ok, err := b1.lib.GetItem("bilibili:video:BV1s298ok0001")
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem BV1s298ok0001: ok=%v err=%v", ok, err)
	}
	if elig1After.RecheckedAt != "" || elig1After.UpgradeCheckedAt != "" || elig1After.RecheckedStandardVersion != 0 {
		t.Fatalf("stale pre-72h Gate C cooldown was not cleared on BV1s298ok0001: rec=%q upg=%q std=%d",
			elig1After.RecheckedAt, elig1After.UpgradeCheckedAt, elig1After.RecheckedStandardVersion)
	}
	elig4After, ok, err := b1.lib.GetItem("bilibili:video:BV1s298swp004")
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem BV1s298swp004: ok=%v err=%v", ok, err)
	}
	if elig4After.RecheckedAt != "" || elig4After.UpgradeCheckedAt != "" || elig4After.RecheckedStandardVersion != 0 {
		t.Fatalf("stale legacy 0-PlayURL Gate C cooldown was not cleared on BV1s298swp004: rec=%q upg=%q std=%d",
			elig4After.RecheckedAt, elig4After.UpgradeCheckedAt, elig4After.RecheckedStandardVersion)
	}
	decElig1 := b1.inspectBilibiliCachedVideo(bilibili.UserVideoItem{
		BVID: "BV1s298ok0001", Title: "存量1-早期探测带旧冷却", Description: "简介", DurationSec: 2,
	}, elig1After, QueueOriginFullCache, 29820)
	if decElig1.action != inspectProbePaced {
		t.Fatalf("expected Gate B & Gate C released on BV1s298ok0001, got action=%v", decElig1.action)
	}

	// Verify cache-queue.json (v3) contains ONLY the 3 eligible Bilibili videos in (PubTs, ItemKey) order.
	rawQ, err := os.ReadFile(filepath.Join(loc.DataDir, cacheQueueFileName))
	if err != nil {
		t.Fatalf("read cache-queue.json: %v", err)
	}
	var qFile cacheQueueFile
	if err := json.Unmarshal(rawQ, &qFile); err != nil {
		t.Fatalf("unmarshal cache-queue.json: %v", err)
	}
	if qFile.Version != cacheQueueSchemaVersion || len(qFile.Tasks) != 1 {
		t.Fatalf("unexpected cache-queue.json: version=%d tasks=%+v", qFile.Version, qFile.Tasks)
	}
	wantKeys := "bilibili:video:BV1s298miss02,bilibili:video:BV1s298mp0003,bilibili:video:BV1s298swp004,bilibili:video:BV1s298ok0001"
	if got := strings.Join(qFile.Tasks[0].RecheckItemKeys, ","); got != wantKeys {
		t.Fatalf("seeded Bilibili RecheckItemKeys = %q, want %q", got, wantKeys)
	}
	if qFile.Tasks[0].Origin != CacheQueueOriginStockRecheck {
		t.Fatalf("seeded origin = %q, want %q", qFile.Tasks[0].Origin, CacheQueueOriginStockRecheck)
	}
	b1Closed = true
	if err := b1.Close(); err != nil {
		t.Fatal(err)
	}

	// Step 2: Reboot with loopback server -> verify marker prevents duplicate seeding,
	// and running the seeded queue upgrades #1 (1080P->4K), preserves V1 on degraded #2,
	// and probes P2 on #3!
	var srvURL string
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":29820,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			bvid := r.URL.Query().Get("bvid")
			w.Header().Set("Content-Type", "application/json")
			switch bvid {
			case "BV1s298ok0001":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid": bvid, "aid": 298401, "title": "存量1-早期探测带旧冷却", "desc": "简介",
						"pubdate": pubDay5.Unix(), "duration": 2,
						"owner": map[string]any{"mid": 29820, "name": "UP298"},
						"pages": []map[string]any{{"cid": 298401, "page": 1, "part": "P1", "duration": 2}},
					},
				})
			case "BV1s298miss02":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid": bvid, "aid": 298402, "title": "存量2-缺ProbedAt", "desc": "简介",
						"pubdate": pubDay20.Unix(), "duration": 2,
						"owner": map[string]any{"mid": 29820, "name": "UP298"},
						"pages": []map[string]any{{"cid": 298402, "page": 1, "part": "P1", "duration": 2}},
					},
				})
			case "BV1s298mp0003":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid": bvid, "aid": 298403, "title": "存量3-多P缺P2探测", "desc": "简介",
						"pubdate": pubDay20.Unix() + 60, "duration": 4,
						"owner": map[string]any{"mid": 29820, "name": "UP298"},
						"pages": []map[string]any{
							{"cid": 298403, "page": 1, "part": "P1", "duration": 2},
							{"cid": 298404, "page": 2, "part": "P2", "duration": 2},
						},
					},
				})
			case "BV1s298swp004":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid": bvid, "aid": 298413, "title": "存量4-旧0PlayURL扫库冷却", "desc": "简介",
						"pubdate": pubDay20.Unix() + 120, "duration": 2,
						"owner": map[string]any{"mid": 29820, "name": "UP298"},
						"pages": []map[string]any{{"cid": 298413, "page": 1, "part": "P1", "duration": 2}},
					},
				})
			default:
				http.NotFound(w, r)
			}
		case "/x/player/wbi/playurl":
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			w.Header().Set("Content-Type", "application/json")
			switch cid {
			case 298401:
				// Remote upgraded to 4K (120)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"accept_quality": []int{120, 80},
						"dash": map[string]any{
							"duration": 2,
							"video": []map[string]any{
								{"id": 120, "codecid": 12, "codecs": "hev1", "width": 3840, "height": 2160, "bandwidth": 12000000, "baseUrl": srvURL + "/stream/v.m4s"},
								{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 3000000, "baseUrl": srvURL + "/stream/v.m4s"},
							},
							"audio": []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": srvURL + "/stream/a.m4s"}},
						},
					},
				})
			case 298402:
				// Remote degraded to 480P (32) -> MUST preserve local 1080P V1 untouched!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"accept_quality": []int{32},
						"dash": map[string]any{
							"duration": 2,
							"video":    []map[string]any{{"id": 32, "codecid": 7, "codecs": "avc1", "width": 852, "height": 480, "bandwidth": 800000, "baseUrl": srvURL + "/stream/v.m4s"}},
							"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": srvURL + "/stream/a.m4s"}},
						},
					},
				})
			default:
				// Ceiling 1080P (80)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"accept_quality": []int{80},
						"dash": map[string]any{
							"duration": 2,
							"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 3000000, "baseUrl": srvURL + "/stream/v.m4s"}},
							"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "bandwidth": 192000, "baseUrl": srvURL + "/stream/a.m4s"}},
						},
					},
				})
			}
		case "/x/player/wbi/v2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"subtitle": map[string]any{"subtitles": []any{}}, "view_points": []any{}},
			})
		case "/stream/v.m4s":
			serveSyntheticBiliMedia(w, r, "video/mp4", videoM4S)
		case "/stream/a.m4s":
			serveSyntheticBiliMedia(w, r, "audio/mp4", audioM4S)
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()
	srvURL = biliSrv.URL

	b2, err := NewBackend(Options{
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
			NowFunc:        clock.Now,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b2.Close()
	}()
	if err := b2.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b2.ImportCookie(ctx, "SESSDATA=synth_sh2; bili_jct=csrf_sh2; DedeUserID=29820", ""); err != nil {
		t.Fatal(err)
	}

	tasks := b2.ListCacheQueue()
	if len(tasks) != 1 || tasks[0].BackfillTotal != 4 {
		t.Fatalf("expected 1 persisted stock_recheck task with BackfillTotal=4 after reboot (no duplicate seed), got %+v", tasks)
	}
	b2.queue.Start(ctx)
	waitBackfillCompleteWithFakeClock(t, b2, clock, tasks[0].ID, "seeded stock_recheck queue completed")

	// Verify #1 upgraded to 4K + ProbedAt >= PubTs+72h + QualityRecheckedAt!
	got1, _, _ := b2.GetLibraryItem("bilibili:video:BV1s298ok0001")
	if got1.Parts[0].Video.Quality != 120 || !library.BilibiliAllPartsProbedAfterPublishWindow(got1) || got1.QualityRecheckedAt == "" {
		t.Fatalf("BV1s298ok0001 expected 4K upgrade + post-72h ProbedAt + QualityRecheckedAt, got %+v", got1)
	}
	if _, err := os.Stat(filepath.Join(dirElig1, "P01.mp4")); err != nil {
		t.Fatalf("BV1s298ok0001 P01.mp4 missing: %v", err)
	}

	// Verify #2 (remote degraded 480P) preserved local V1 file byte-for-byte + armed Gate C + QualityRecheckedAt!
	got2, _, _ := b2.GetLibraryItem("bilibili:video:BV1s298miss02")
	if got2.Parts[0].Video.Quality != 80 || got2.RecheckedAt == "" || got2.QualityRecheckedAt == "" {
		t.Fatalf("BV1s298miss02 degraded must keep qn=80 and stamp RecheckedAt+QualityRecheckedAt, got %+v", got2)
	}
	if raw2, _ := os.ReadFile(filepath.Join(dirElig2, "P01.mp4")); string(raw2) != "STOCK_V1_BV1s298miss02_P01.mp4" {
		t.Fatalf("BV1s298miss02 V1 file modified on degraded remote: %q", string(raw2))
	}

	// Verify #3 (2P) updated P2 ProbedAt >= PubTs+72h + QualityRecheckedAt!
	got3, _, _ := b2.GetLibraryItem("bilibili:video:BV1s298mp0003")
	if !library.BilibiliAllPartsProbedAfterPublishWindow(got3) || got3.QualityRecheckedAt == "" {
		t.Fatalf("BV1s298mp0003 expected all parts post-72h ProbedAt + QualityRecheckedAt, got %+v", got3)
	}

	// Verify #4 (legacy 0-PlayURL >=14d swept item) now has post-72h ProbedAt + QualityRecheckedAt!
	got4, _, _ := b2.GetLibraryItem("bilibili:video:BV1s298swp004")
	if !library.BilibiliAllPartsProbedAfterPublishWindow(got4) || got4.QualityRecheckedAt == "" {
		t.Fatalf("BV1s298swp004 expected post-72h ProbedAt + QualityRecheckedAt, got %+v", got4)
	}
}
