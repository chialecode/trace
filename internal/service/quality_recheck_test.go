package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/subscription"
)

func TestDelayedQualityRecheckWindowEligibilityAndFullCacheCoordination(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	pubTs := pubAt.Unix()

	baseDouyin := func(cachedAt time.Time) library.ItemMetadata {
		return library.ItemMetadata{
			Version:              1,
			ID:                   "video:7630000000000009001",
			ItemKey:              "douyin:video:7630000000000009001",
			RawID:                "7630000000000009001",
			Site:                 "douyin",
			Kind:                 "video",
			Status:               "complete",
			PubTs:                pubTs,
			CachedAt:             cachedAt.Format(time.RFC3339),
			CacheStandardVersion: library.DouyinCacheStandardVersion,
			DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280},
		}
	}

	// Cached 1h after publish -> due at PubTs+24h.
	dyEarly := baseDouyin(pubAt.Add(1 * time.Hour))
	if itemDelayedQualityRecheckDue(dyEarly, pubAt.Add(23*time.Hour)) {
		t.Fatal("Douyin item should NOT be due at PubTs+23h")
	}
	if !itemDelayedQualityRecheckDue(dyEarly, pubAt.Add(24*time.Hour)) {
		t.Fatal("Douyin item MUST be due at PubTs+24h")
	}

	// Cached 30h after publish (between 24h and 72h) -> due at PubTs+72h (not immediately).
	dyMid := baseDouyin(pubAt.Add(30 * time.Hour))
	if itemDelayedQualityRecheckDue(dyMid, pubAt.Add(31*time.Hour)) {
		t.Fatal("item cached at PubTs+30h should wait until PubTs+72h")
	}
	if !itemDelayedQualityRecheckDue(dyMid, pubAt.Add(72*time.Hour)) {
		t.Fatal("item cached at PubTs+30h MUST be due at PubTs+72h")
	}

	// Cached > 72h after publish -> never eligible.
	dyLate := baseDouyin(pubAt.Add(73 * time.Hour))
	if itemDelayedQualityRecheckDue(dyLate, pubAt.Add(120*time.Hour)) {
		t.Fatal("item cached >72h after publish must NOT be eligible")
	}

	// Already stamped QualityRecheckedAt -> not due.
	dyStamped := dyEarly
	dyStamped.QualityRecheckedAt = pubAt.Add(25 * time.Hour).Format(time.RFC3339)
	if itemDelayedQualityRecheckDue(dyStamped, pubAt.Add(48*time.Hour)) {
		t.Fatal("item with QualityRecheckedAt must NOT be due again")
	}

	// Skipped / archived / synthetic / live / pure-text -> not due.
	dySkipped := dyEarly
	dySkipped.SkipAutoRecheck = true
	dySkipped.SkipAutoRecheckVersion = library.DouyinCacheStandardVersion
	if itemDelayedQualityRecheckDue(dySkipped, pubAt.Add(48*time.Hour)) {
		t.Fatal("SkipAutoRecheck item must NOT be due")
	}
	dyArchived := dyEarly
	dyArchived.ArchivedOf = "douyin:video:7630000000000009001"
	if itemDelayedQualityRecheckDue(dyArchived, pubAt.Add(48*time.Hour)) {
		t.Fatal("Archived snapshot must NOT be due")
	}
	pureText := library.ItemMetadata{
		Version: 1, ID: "dynamic:5000000000009001", ItemKey: "weibo:dynamic:5000000000009001",
		Site: "weibo", Kind: "dynamic", Status: "complete", Text: "纯文字测试",
		PubTs: pubTs, CachedAt: pubAt.Add(1 * time.Hour).Format(time.RFC3339),
	}
	if itemDelayedQualityRecheckDue(pureText, pubAt.Add(48*time.Hour)) {
		t.Fatal("pure text item without media must NOT be due")
	}

	// Bilibili video coordinates with #298: waits until PubTs+72h and skips if ProbedAt >= PubTs+72h.
	biliVid := library.ItemMetadata{
		Version: 1, ID: "video:BV1delay000001", ItemKey: "bilibili:video:BV1delay000001",
		RawID: "BV1delay000001", Site: "bilibili", Kind: "video", Status: "complete",
		PubTs: pubTs, CachedAt: pubAt.Add(1 * time.Hour).Format(time.RFC3339),
		Parts: []library.VideoPartRecord{{
			Page: 1, CID: 1001, File: "P01.mp4",
			Video:     library.PartVideoInfo{Quality: 80},
			Available: library.PartAvailableInfo{ProbedAt: pubAt.Add(1 * time.Hour).Format(time.RFC3339)},
		}},
	}
	if itemDelayedQualityRecheckDue(biliVid, pubAt.Add(48*time.Hour)) {
		t.Fatal("Bilibili video must wait until PubTs+72h")
	}
	if !itemDelayedQualityRecheckDue(biliVid, pubAt.Add(72*time.Hour)) {
		t.Fatal("Bilibili video with ProbedAt=PubTs+1h MUST be due at PubTs+72h")
	}
	biliProbedAfter72h := biliVid
	biliProbedAfter72h.Parts = []library.VideoPartRecord{{
		Page: 1, CID: 1001, File: "P01.mp4",
		Video:     library.PartVideoInfo{Quality: 80},
		Available: library.PartAvailableInfo{ProbedAt: pubAt.Add(73 * time.Hour).Format(time.RFC3339)},
	}}
	if itemDelayedQualityRecheckDue(biliProbedAfter72h, pubAt.Add(96*time.Hour)) {
		t.Fatal("Bilibili video already probed at >= PubTs+72h must NOT be due")
	}

	// Full-cache coordination: inspectDouyinCachedWorkDeferred with QueueOriginFullCache
	// stamps QualityRecheckedAt after the delayed window, and does NOT stamp before it.
	clock := newFakeQueueClock(pubAt.Add(10 * time.Hour))
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	mp41080 := synthDouyinMP4WithDims(t, 1080, 1920, 0)
	h1080 := sha256.Sum256(mp41080)
	secUID := "MS4wLjABAAAA_SYNTH_DY_FC_COORD"
	itemDir := filepath.Join(b.GetSettings().CacheDir, "douyin", "coord001", "works", "7630000000000009010")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "video.mp4"), mp41080, 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Version:              1,
		ID:                   "video:7630000000000009010",
		Site:                 "douyin",
		Kind:                 "video",
		Status:               "complete",
		Title:                "full_cache 协调测试",
		Desc:                 "full_cache 协调测试",
		Duration:             2,
		PubTs:                pubTs,
		CachedAt:             pubAt.Add(1 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
		AssetIDs:             []string{"v_coord_01"},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "v_coord_01", File: "video.mp4", Width: 1080, Height: 1920,
			FPS: 30, Bitrate: 3900000, Gear: "normal_1080_0", OriginalState: "unavailable",
		},
		Media: []library.MediaFile{{
			Role: "video", Path: "video.mp4", Bytes: int64(len(mp41080)),
			SHA256: hex.EncodeToString(h1080[:]), Width: 1080, Height: 1920, Duration: 2,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sameDetail := douyin.WorkDetail{
		ID: "7630000000000009010", Kind: douyin.WorkKindVideo, Desc: "full_cache 协调测试", DurationSec: 2,
		Author: douyin.AuthorSummary{SecUID: secUID, Nickname: "合成作者"},
		Video: &douyin.SelectedVODStream{
			URI: "v_coord_01", Tier: 1080, GearName: "normal_1080_0", Width: 1080, Height: 1920, FPS: 30, BitRate: 3900000,
			URLs: []string{"http://127.0.0.1/v.mp4"},
		},
	}

	// Before delayed window (PubTs+10h): full_cache must NOT stamp QualityRecheckedAt.
	decBefore := b.inspectDouyinCachedWorkDeferred(sameDetail, saved, QueueOriginFullCache, secUID, "合成作者")
	if decBefore.action != inspectSkipNoOp {
		t.Fatalf("before window action = %v, want inspectSkipNoOp", decBefore.action)
	}
	if decBefore.postInspect != nil {
		decBefore.postInspect()
	}
	afterBefore, _, _ := b.lib.GetItem(saved.ItemKey)
	if afterBefore.QualityRecheckedAt != "" {
		t.Fatalf("full_cache stamped QualityRecheckedAt prematurely before delayed window: %q", afterBefore.QualityRecheckedAt)
	}

	// After delayed window (PubTs+30h): full_cache stamps QualityRecheckedAt cleanly.
	clock.Advance(20 * time.Hour)
	decAfter := b.inspectDouyinCachedWorkDeferred(sameDetail, afterBefore, QueueOriginFullCache, secUID, "合成作者")
	if decAfter.action != inspectSkipNoOp || decAfter.postInspect == nil {
		t.Fatalf("after window expected inspectSkipNoOp + postInspect stamp, got action=%v postInspect=%v",
			decAfter.action, decAfter.postInspect != nil)
	}
	decAfter.postInspect()
	afterFullCache, _, _ := b.lib.GetItem(saved.ItemKey)
	if afterFullCache.QualityRecheckedAt == "" {
		t.Fatal("full_cache postInspect did not stamp QualityRecheckedAt after delayed window")
	}
	if itemDelayedQualityRecheckDue(afterFullCache, clock.Now()) {
		t.Fatal("item stamped by full_cache should no longer be due for delayed quality recheck")
	}

	// Weibo LegacyFallback timeline payload during full_cache must NOT falsely stamp QualityRecheckedAt.
	wbDir := filepath.Join(b.GetSettings().CacheDir, "weibo", "100009001", "posts", "5000000000009011")
	if err := os.MkdirAll(wbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbDir, "video.mp4"), mp41080, 0o600); err != nil {
		t.Fatal(err)
	}
	wbSaved, err := b.lib.SaveItem(wbDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:5000000000009011", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "微博视频测试", Text: "微博视频测试", Duration: 2, PubTs: pubTs,
		CachedAt: pubAt.Add(1 * time.Hour).Format(time.RFC3339), CacheStandardVersion: library.WeiboCacheStandardVersion,
		Author:      library.ItemAuthor{Site: "weibo", UID: "100009001", Name: "合成博主"},
		AssetIDs:    []string{"1034:5000000000009011"},
		DouyinVideo: &library.DouyinVideoInfo{MediaID: "1034:5000000000009011", File: "video.mp4", Width: 720, Height: 1280},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp41080)), SHA256: hex.EncodeToString(h1080[:]), Width: 720, Height: 1280, Duration: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	legacyPost := weibo.Post{
		Mid: "5000000000009011", Text: "微博视频测试",
		Video: &weibo.VideoAsset{
			ObjectID: "1034:5000000000009011", DurationSec: 2, LegacyFallback: true, TVComponentChecked: false,
			Selected: &weibo.VideoStream{Width: 720, Height: 1280, URL: "http://127.0.0.1/wb.mp4"},
		},
	}
	wbDec := b.inspectWeiboCachedPostDeferred(legacyPost, wbSaved, QueueOriginFullCache)
	if wbDec.postInspect != nil {
		wbDec.postInspect()
	}
	wbAfter, _, _ := b.lib.GetItem(wbSaved.ItemKey)
	if wbAfter.QualityRecheckedAt != "" {
		t.Fatalf("LegacyFallback Weibo list payload must NOT stamp QualityRecheckedAt, got %q", wbAfter.QualityRecheckedAt)
	}

	// X post inspected by full_cache after delayed window stamps QualityRecheckedAt cleanly.
	xDir := filepath.Join(b.GetSettings().CacheDir, "x", "100009002", "posts", "1900000000000009012")
	if err := os.MkdirAll(xDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xDir, "video.mp4"), mp41080, 0o600); err != nil {
		t.Fatal(err)
	}
	xSaved, err := b.lib.SaveItem(xDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:1900000000000009012", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "X视频测试", Text: "X视频测试", Duration: 2, PubTs: pubTs,
		CachedAt: pubAt.Add(1 * time.Hour).Format(time.RFC3339), CacheStandardVersion: library.XCacheStandardVersion,
		Author:      library.ItemAuthor{Site: "x", UID: "100009002", Name: "合成X作者"},
		AssetIDs:    []string{"7_1900000000000009012"},
		DouyinVideo: &library.DouyinVideoInfo{MediaID: "7_1900000000000009012", File: "video.mp4", Width: 1080, Height: 1920, Bitrate: 2500000},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp41080)), SHA256: hex.EncodeToString(h1080[:]), Width: 1080, Height: 1920, Duration: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	xRemote := x.Post{
		ID: "1900000000000009012", Text: "X视频测试",
		Media: []x.MediaItem{{
			Index: 1, Kind: x.MediaKindVideo, MediaKey: "7_1900000000000009012",
			Width: 1080, Height: 1920, DurationSec: 2, VideoBitrate: 2500000, VideoURL: "http://127.0.0.1/x.mp4",
		}},
	}
	xDec := b.inspectXCachedPostDeferred(xRemote, xSaved, QueueOriginFullCache)
	if xDec.action != inspectSkipNoOp || xDec.postInspect == nil {
		t.Fatalf("expected X full_cache after window to stamp QualityRecheckedAt, got action=%v post=%v", xDec.action, xDec.postInspect != nil)
	}
	xDec.postInspect()
	xAfter, _, _ := b.lib.GetItem(xSaved.ItemKey)
	if xAfter.QualityRecheckedAt == "" {
		t.Fatal("X full_cache postInspect did not stamp QualityRecheckedAt")
	}
}

func TestDelayedQualityRecheckE2EUpgradeNoOpAndDegradedProtection(t *testing.T) {
	t.Parallel()
	// Published 20 days ago, cached 1h after publish (covers Bilibili >14d ceiling trap too!).
	pubAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	nowStart := pubAt.Add(20 * 24 * time.Hour)
	clock := newFakeQueueClock(nowStart)

	biliVideoM4S, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	biliAudioM4S, err := download.BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	dy720 := synthDouyinMP4WithDims(t, 720, 1280, 0)
	dy1080 := synthDouyinMP4WithDims(t, 1080, 1920, 128<<10)
	h720 := sha256.Sum256(dy720)
	h720Hex := hex.EncodeToString(h720[:])

	const (
		biliBVID      = "BV1dqrc000001"
		dySecUID      = "MS4wLjABAAAA_SYNTH_DY_DQRC"
		dyUpgradeID   = "7630000000000009101"
		dyNoOpID      = "7630000000000009102"
		dyDegradedID  = "7630000000000009103"
		dyUnsubSecUID = "MS4wLjABAAAA_SYNTH_DY_UNSUB"
	)

	var (
		biliPlayHits atomic.Int32
		dyDetailHits atomic.Int32
	)
	var biliSrv *httptest.Server
	biliSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":9101,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     biliBVID,
					"aid":      910101,
					"title":    "刚发布1080P延迟升级4K测试",
					"desc":     "简介",
					"pubdate":  pubAt.Unix(),
					"duration": 1,
					"owner":    map[string]any{"mid": 9101, "name": "合成UP"},
					"pages":    []map[string]any{{"cid": 91010101, "page": 1, "part": "P1", "duration": 1}},
				},
			})
		case "/x/player/wbi/playurl":
			biliPlayHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality":        120,
					"accept_quality": []int{120, 80, 64},
					"dash": map[string]any{
						"duration": 1,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": biliSrv.URL + "/bili4k.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": biliSrv.URL + "/biliaac.m4s"}},
					},
				},
			})
		case "/x/player/wbi/v2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"bvid": biliBVID, "cid": 91010101, "view_points": []any{}},
			})
		case "/bili4k.m4s":
			w.Header().Set("Content-Length", strconv.Itoa(len(biliVideoM4S)))
			_, _ = w.Write(biliVideoM4S)
		case "/biliaac.m4s":
			w.Header().Set("Content-Length", strconv.Itoa(len(biliAudioM4S)))
			_, _ = w.Write(biliAudioM4S)
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	var dySrv *httptest.Server
	dySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status_code":0,"user":{"uid":"9102","sec_uid":%q,"nickname":"抖音测试号"}}`, dySecUID)
		case "/aweme/v1/web/aweme/detail/":
			dyDetailHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("aweme_id") {
			case dyUpgradeID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status_code": 0,
					"aweme_detail": map[string]any{
						"aweme_id": dyUpgradeID, "aweme_type": 0, "desc": "抖音延迟升级1080P",
						"create_time": pubAt.Unix(), "duration": 2000,
						"author": map[string]any{"uid": "91020", "sec_uid": dyUnsubSecUID, "nickname": "未开全量作者"},
						"video": map[string]any{
							"width": 1080, "height": 1920, "duration": 2000,
							"play_addr": map[string]any{"uri": "vid_dy_upg", "width": 1080, "height": 1920, "url_list": []string{dySrv.URL + "/dy1080.mp4"}},
							"bit_rate": []map[string]any{{
								"gear_name": "normal_1080_0", "quality_type": 1, "bit_rate": 3900000, "is_bytevc1": 0, "FPS": 30, "format": "mp4",
								"play_addr": map[string]any{"uri": "vid_dy_upg", "width": 1080, "height": 1920, "data_size": len(dy1080), "url_list": []string{dySrv.URL + "/dy1080.mp4"}},
							}},
						},
					},
				})
			case dyNoOpID:
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status_code": 0,
					"aweme_detail": map[string]any{
						"aweme_id": dyNoOpID, "aweme_type": 0, "desc": "抖音仍为720P无升级",
						"create_time": pubAt.Unix() + 10, "duration": 2000,
						"author": map[string]any{"uid": "91020", "sec_uid": dyUnsubSecUID, "nickname": "未开全量作者"},
						"video": map[string]any{
							"width": 720, "height": 1280, "duration": 2000,
							"play_addr": map[string]any{"uri": "vid_dy_noop", "width": 720, "height": 1280, "url_list": []string{dySrv.URL + "/dy720.mp4"}},
							"bit_rate": []map[string]any{{
								"gear_name": "normal_720_0", "quality_type": 10, "bit_rate": 1800000, "is_bytevc1": 0, "FPS": 30, "format": "mp4",
								"play_addr": map[string]any{"uri": "vid_dy_noop", "width": 720, "height": 1280, "data_size": len(dy720), "url_list": []string{dySrv.URL + "/dy720.mp4"}},
							}},
						},
					},
				})
			case dyDegradedID:
				// Remote deleted/unavailable -> local V1 must stay completely untouched!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status_code": 0,
					"filter_detail": map[string]any{
						"aweme_id":      dyDegradedID,
						"filter_reason": "deleted",
						"notice":        "该作品已删除",
					},
				})
			default:
				http.NotFound(w, r)
			}
		case "/dy1080.mp4":
			serveSynthRangeMP4(w, r, dy1080)
		case "/dy720.mp4":
			serveSynthRangeMP4(w, r, dy720)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dySrv.Close()

	fastPacing := CacheQueuePacing{
		StartupMinDelay:     time.Millisecond,
		StartupMaxDelay:     time.Millisecond,
		ItemMinDelay:        time.Millisecond,
		ItemMaxDelay:        time.Millisecond,
		ZeroAPIItemMinDelay: time.Millisecond,
		ZeroAPIItemMaxDelay: time.Millisecond,
		LongRestMinItems:    100,
		LongRestMaxItems:    100,
		LongRestMinDelay:    time.Millisecond,
		LongRestMaxDelay:    time.Millisecond,
		BackoffCoolMinDelay: time.Millisecond,
		BackoffCoolMaxDelay: time.Millisecond,
	}

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		CacheQueuePacing: &fastPacing,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
				ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
				AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
				AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
				PlayOriginal: dySrv.URL + "/aweme/v1/play/",
			},
			MinInterval:    -1,
			JitterMax:      -1,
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
	b.queue.Start(ctx)

	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_dq; bili_jct=csrf_dq; DedeUserID=9101", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.LoginWithCookie(ctx, "douyin", "sessionid=synth_dy_dq; ttwid=t1; msToken=m1", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.VideoQuality = "best"
	curSet.Download.VideoQuality = "best"
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.PreferLosslessAudio = false
	curSet.Download.PreferDolbyAudio = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Seed 1 Bilibili video cached at PubTs+1h in 1080P (with ProbedAt=PubTs+1h, BestVideo=80)
	// and NO full_cache subscription (manual cache).
	biliDir := filepath.Join(b.GetSettings().CacheDir, "bilibili", "9101", "videos", biliBVID)
	if err := os.MkdirAll(biliDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(biliDir, "P01.mp4"), dy720, 0o600); err != nil {
		t.Fatal(err)
	}
	biliMeta, err := b.lib.SaveItem(biliDir, library.ItemMetadata{
		Version: 1, ID: "video:" + biliBVID, Site: "bilibili", Kind: "video", Status: "complete",
		Title: "刚发布1080P延迟升级4K测试", Desc: "简介", Duration: 1, DirectCached: true,
		PubTs:                pubAt.Unix(),
		CachedAt:             pubAt.Add(1 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		RemotePartCount:      1,
		Author:               library.ItemAuthor{Site: "bilibili", UID: "9101", Mid: 9101, Name: "合成UP"},
		Parts: []library.VideoPartRecord{{
			Page: 1, CID: 91010101, Title: "P1", Duration: 1, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P", Width: 1920, Height: 1080},
			Audio: library.PartAudioInfo{Quality: 30280},
			Available: library.PartAvailableInfo{
				AcceptQuality: []int{80, 64},
				Returned:      []int{80, 64},
				BestVideo:     80,
				BestAudio:     30280,
				ProbedAt:      pubAt.Add(1 * time.Hour).Format(time.RFC3339),
			},
		}},
		Media: []library.MediaFile{{
			Role: "video", Path: "P01.mp4", Bytes: int64(len(dy720)), SHA256: h720Hex, Width: 1920, Height: 1080, Duration: 1,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed 3 Douyin videos (manual cache, no full_cache subscription): upgrade, no-op, deleted/degraded.
	seedDouyin := func(rawID, desc, mediaID string, pubOffset time.Duration) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(b.GetSettings().CacheDir, "douyin", "unsub001", "works", rawID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "video.mp4"), dy720, 0o600); err != nil {
			t.Fatal(err)
		}
		saved, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, ID: "video:" + rawID, Site: "douyin", Kind: "video", Status: "complete",
			Title: desc, Desc: desc, Duration: 2, DirectCached: true,
			PubTs:                pubAt.Add(pubOffset).Unix(),
			CachedAt:             pubAt.Add(pubOffset + time.Hour).Format(time.RFC3339),
			CacheStandardVersion: library.DouyinCacheStandardVersion,
			Author:               library.ItemAuthor{Site: "douyin", UID: dyUnsubSecUID, Name: "未开全量作者"},
			AssetIDs:             []string{mediaID},
			DouyinVideo: &library.DouyinVideoInfo{
				MediaID: mediaID, File: "video.mp4", Width: 720, Height: 1280, FPS: 30,
				Bitrate: 1800000, Gear: "normal_720_0", OriginalState: "unavailable",
			},
			Media: []library.MediaFile{{
				Role: "video", Path: "video.mp4", Bytes: int64(len(dy720)), SHA256: h720Hex, Width: 720, Height: 1280, Duration: 2,
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		return saved
	}
	dyUpgMeta := seedDouyin(dyUpgradeID, "抖音延迟升级1080P", "vid_dy_upg", 0)
	dyNoOpMeta := seedDouyin(dyNoOpID, "抖音仍为720P无升级", "vid_dy_noop", 10*time.Second)
	dyDegMeta := seedDouyin(dyDegradedID, "抖音远端已删保护V1", "vid_dy_deg", 20*time.Second)

	// Schedule due delayed quality rechecks (NO full_cache enabled anywhere!).
	started := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now())
	if len(started) != 2 {
		t.Fatalf("scheduleDueDelayedQualityRechecks started %d queues (%v), want 2 (bilibili + douyin)", len(started), started)
	}

	// Drive fake clock until both quality_recheck tasks complete.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		clock.Advance(5 * time.Second)
		allDone := true
		for _, qt := range b.ListCacheQueue() {
			if isQualityRecheckTask(qt) && qt.Status != CacheQueueCompleted {
				allDone = false
				break
			}
		}
		if allDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, qt := range b.ListCacheQueue() {
		if isQualityRecheckTask(qt) && qt.Status != CacheQueueCompleted {
			t.Fatalf("quality_recheck task %s did not complete: status=%s stop=%q", qt.ID, qt.Status, qt.StopReason)
		}
	}

	// Verify Bilibili video upgraded 1080P -> 4K (120) despite >14d age, and stamped QualityRecheckedAt.
	if biliPlayHits.Load() == 0 {
		t.Fatal("expected PlayURL probe for early-cached >14d Bilibili video")
	}
	gotBili, ok, err := b.lib.GetItem(biliMeta.ItemKey)
	if err != nil || !ok {
		t.Fatalf("GetItem(bili): %v ok=%v", err, ok)
	}
	if len(gotBili.Parts) == 0 || gotBili.Parts[0].Video.Quality != 120 {
		t.Fatalf("Bilibili video did not upgrade to 4K (120): parts=%+v", gotBili.Parts)
	}
	if gotBili.QualityRecheckedAt == "" {
		t.Fatal("Bilibili video missing QualityRecheckedAt after delayed upgrade")
	}

	// Verify Douyin upgrade item upgraded 720 -> 1080 and stamped QualityRecheckedAt.
	gotDyUpg, _, _ := b.lib.GetItem(dyUpgMeta.ItemKey)
	if gotDyUpg.DouyinVideo == nil || gotDyUpg.DouyinVideo.Width != 1080 || gotDyUpg.DouyinVideo.Height != 1920 {
		t.Fatalf("Douyin video did not upgrade to 1080x1920: %+v", gotDyUpg.DouyinVideo)
	}
	if gotDyUpg.QualityRecheckedAt == "" {
		t.Fatal("Douyin upgraded video missing QualityRecheckedAt")
	}

	// Verify Douyin no-op item remained 720p, stamped QualityRecheckedAt, and will not loop.
	gotDyNoOp, _, _ := b.lib.GetItem(dyNoOpMeta.ItemKey)
	if gotDyNoOp.DouyinVideo == nil || gotDyNoOp.DouyinVideo.Width != 720 {
		t.Fatalf("Douyin no-op video unexpectedly changed: %+v", gotDyNoOp.DouyinVideo)
	}
	if gotDyNoOp.QualityRecheckedAt == "" {
		t.Fatal("Douyin no-op video missing QualityRecheckedAt")
	}

	// Verify Douyin deleted/unavailable item preserved local V1 file byte-for-byte and stamped QualityRecheckedAt.
	gotDyDeg, _, _ := b.lib.GetItem(dyDegMeta.ItemKey)
	if gotDyDeg.QualityRecheckedAt == "" {
		t.Fatal("Douyin deleted/unavailable item missing QualityRecheckedAt")
	}
	diskBytes, rErr := os.ReadFile(filepath.Join(gotDyDeg.ItemDir, "video.mp4"))
	if rErr != nil {
		t.Fatalf("local V1 video missing after deleted remote recheck: %v", rErr)
	}
	diskSum := sha256.Sum256(diskBytes)
	if hex.EncodeToString(diskSum[:]) != h720Hex {
		t.Fatalf("local V1 video bytes mutated on deleted remote recheck!")
	}

	// Anti-loop proof: re-running scheduleDueDelayedQualityRechecks schedules ZERO tasks!
	beforeBiliHits := biliPlayHits.Load()
	beforeDyHits := dyDetailHits.Load()
	if again := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now().Add(24*time.Hour)); len(again) != 0 {
		t.Fatalf("expected 0 delayed recheck tasks on second schedule, got %v", again)
	}
	if biliPlayHits.Load() != beforeBiliHits || dyDetailHits.Load() != beforeDyHits {
		t.Fatal("unexpected extra site requests after all items stamped QualityRecheckedAt")
	}
}

func TestDelayedQualityRecheckSettingToggleDisablesAndPauses(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(pubAt.Add(48 * time.Hour))
	loc := testLocations(t)

	dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/aweme/v1/web/user/profile/self/" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status_code":0,"user":{"uid":"9201","sec_uid":"MS4wLjABAAAA_SYNTH_TOGGLE","nickname":"测试"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer dySrv.Close()

	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
				ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
				AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
				AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
				PlayOriginal: dySrv.URL + "/aweme/v1/play/",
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
	if _, err := b.LoginWithCookie(ctx, "douyin", "sessionid=synth_tog; ttwid=t1; msToken=m1", ""); err != nil {
		t.Fatal(err)
	}

	mp4Bytes := synthDouyinMP4WithDims(t, 720, 1280, 0)
	dir := filepath.Join(b.GetSettings().CacheDir, "douyin", "tog001", "works", "7630000000000009201")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "video.mp4"), mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = b.lib.SaveItem(dir, library.ItemMetadata{
		Version: 1, ID: "video:7630000000000009201", Site: "douyin", Kind: "video", Status: "complete",
		PubTs: pubAt.Unix(), CachedAt: pubAt.Add(1 * time.Hour).Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_SYNTH_TOGGLE", Name: "作者"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes))}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Disable DelayedQualityRecheck -> scheduler must enqueue nothing.
	cfg := b.GetSettings()
	cfg.DelayedQualityRecheck = false
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}
	if got := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now()); len(got) != 0 {
		t.Fatalf("expected 0 tasks when DelayedQualityRecheck=false, got %v", got)
	}

	// Re-enable -> scheduler enqueues task; turning off again pauses it with PauseReason="setting_disabled".
	cfg.DelayedQualityRecheck = true
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}
	got := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now())
	if len(got) != 1 {
		t.Fatalf("expected 1 task when DelayedQualityRecheck=true, got %v", got)
	}
	cfg.DelayedQualityRecheck = false
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}
	tasks := b.ListCacheQueue()
	if len(tasks) != 1 || tasks[0].Status != CacheQueuePaused || tasks[0].PauseReason != "setting_disabled" {
		t.Fatalf("disabling DelayedQualityRecheck must pause delayed_recheck task, got %+v", tasks)
	}
	cfg.DelayedQualityRecheck = true
	if _, err := b.UpdateSettings(cfg); err != nil {
		t.Fatal(err)
	}
	tasks = b.ListCacheQueue()
	if len(tasks) != 1 || tasks[0].Status != CacheQueueQueued {
		t.Fatalf("re-enabling DelayedQualityRecheck must re-queue paused task, got %+v", tasks)
	}
}

func TestDelayedQualityRecheckQuotaBackoffAndSubscribedTimelineReuse(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)
	nowStart := pubAt.Add(48 * time.Hour)
	clock := newFakeQueueClock(nowStart)

	dy720 := synthDouyinMP4WithDims(t, 720, 1280, 0)
	h720 := sha256.Sum256(dy720)
	h720Hex := hex.EncodeToString(h720[:])

	const (
		subSecUID = "MS4wLjABAAAA_SYNTH_DY_SUB_BATCH"
		id1       = "7630000000000009301"
		id2       = "7630000000000009302"
	)

	var (
		postListHits atomic.Int32
		detailHits   atomic.Int32
	)
	var dySrv *httptest.Server
	dySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status_code":0,"user":{"uid":"9301","sec_uid":%q,"nickname":"抖音测试号"}}`, subSecUID)
		case "/aweme/v1/web/aweme/post/":
			postListHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 0,
				"has_more":    0,
				"max_cursor":  0,
				"aweme_list": []map[string]any{
					{
						"aweme_id": id1, "aweme_type": 0, "desc": "已订阅批量作品1",
						"create_time": pubAt.Unix(), "duration": 2000,
						"author": map[string]any{"uid": "9301", "sec_uid": subSecUID, "nickname": "已订阅作者"},
						"video": map[string]any{
							"width": 720, "height": 1280, "duration": 2000,
							"play_addr": map[string]any{"uri": "vid_sub_1", "width": 720, "height": 1280, "url_list": []string{dySrv.URL + "/dy720.mp4"}},
							"bit_rate": []map[string]any{{
								"gear_name": "normal_720_0", "quality_type": 10, "bit_rate": 1800000, "is_bytevc1": 0, "FPS": 30, "format": "mp4",
								"play_addr": map[string]any{"uri": "vid_sub_1", "width": 720, "height": 1280, "data_size": len(dy720), "url_list": []string{dySrv.URL + "/dy720.mp4"}},
							}},
						},
					},
					{
						"aweme_id": id2, "aweme_type": 0, "desc": "已订阅批量作品2",
						"create_time": pubAt.Unix() + 60, "duration": 2000,
						"author": map[string]any{"uid": "9301", "sec_uid": subSecUID, "nickname": "已订阅作者"},
						"video": map[string]any{
							"width": 720, "height": 1280, "duration": 2000,
							"play_addr": map[string]any{"uri": "vid_sub_2", "width": 720, "height": 1280, "url_list": []string{dySrv.URL + "/dy720.mp4"}},
							"bit_rate": []map[string]any{{
								"gear_name": "normal_720_0", "quality_type": 10, "bit_rate": 1800000, "is_bytevc1": 0, "FPS": 30, "format": "mp4",
								"play_addr": map[string]any{"uri": "vid_sub_2", "width": 720, "height": 1280, "data_size": len(dy720), "url_list": []string{dySrv.URL + "/dy720.mp4"}},
							}},
						},
					},
				},
			})
		case "/aweme/v1/web/aweme/detail/":
			detailHits.Add(1)
			http.NotFound(w, r)
		case "/dy720.mp4":
			serveSynthRangeMP4(w, r, dy720)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dySrv.Close()

	fastPacing := CacheQueuePacing{
		StartupMinDelay:     time.Millisecond,
		StartupMaxDelay:     time.Millisecond,
		ItemMinDelay:        time.Millisecond,
		ItemMaxDelay:        time.Millisecond,
		ZeroAPIItemMinDelay: time.Millisecond,
		ZeroAPIItemMaxDelay: time.Millisecond,
		LongRestMinItems:    100,
		LongRestMaxItems:    100,
		LongRestMinDelay:    time.Millisecond,
		LongRestMaxDelay:    time.Millisecond,
		BackoffCoolMinDelay: time.Millisecond,
		BackoffCoolMaxDelay: time.Millisecond,
	}

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		CacheQueuePacing: &fastPacing,
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
				ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
				AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
				AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
				PlayOriginal: dySrv.URL + "/aweme/v1/play/",
			},
			MinInterval:    -1,
			JitterMax:      -1,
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
	if _, err := b.LoginWithCookie(ctx, "douyin", "sessionid=synth_sub; ttwid=t1; msToken=m1", ""); err != nil {
		t.Fatal(err)
	}

	// Create a follow_cache subscription (NO full_cache!) for subSecUID.
	if _, err := b.subs.Create("追更作者", "", []subscription.AccountRef{
		{Site: string(site.Douyin), UID: subSecUID, Name: "已订阅作者"},
	}, subscription.SubRules{
		ScheduledCheck: true,
		AutoCache:      subscription.AutoCacheRule{Enabled: true, Types: []string{"video"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed 2 items owned by subSecUID.
	for i, rawID := range []string{id1, id2} {
		dir := filepath.Join(b.GetSettings().CacheDir, "douyin", "subbatch", "works", rawID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "video.mp4"), dy720, 0o600); err != nil {
			t.Fatal(err)
		}
		_, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, ID: "video:" + rawID, Site: "douyin", Kind: "video", Status: "complete",
			Title: fmt.Sprintf("已订阅批量作品%d", i+1), Desc: fmt.Sprintf("已订阅批量作品%d", i+1), Duration: 2,
			PubTs:                pubAt.Unix() + int64(i*60),
			CachedAt:             pubAt.Add(time.Hour).Format(time.RFC3339),
			CacheStandardVersion: library.DouyinCacheStandardVersion,
			Author:               library.ItemAuthor{Site: "douyin", UID: subSecUID, Name: "已订阅作者"},
			AssetIDs:             []string{fmt.Sprintf("vid_sub_%d", i+1)},
			DouyinVideo: &library.DouyinVideoInfo{
				MediaID: fmt.Sprintf("vid_sub_%d", i+1), File: "video.mp4", Width: 720, Height: 1280, FPS: 30,
				Bitrate: 1800000, Gear: "normal_720_0", OriginalState: "unavailable",
			},
			Media: []library.MediaFile{{
				Role: "video", Path: "video.mp4", Bytes: int64(len(dy720)), SHA256: h720Hex, Width: 720, Height: 1280, Duration: 2,
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
	}

	// Part 1: Put Douyin in backoff -> quality_recheck MUST enter waiting_backoff with 0 site requests!
	b.subs.RecordSiteAutomaticStop(string(site.Douyin), site.ErrKindRiskControl)
	b.queue.Start(ctx)
	if started := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now()); len(started) != 1 {
		t.Fatalf("expected 1 delayed recheck task, got %v", started)
	}
	waitUntil := time.Now().Add(5 * time.Second)
	var backoffSeen bool
	for time.Now().Before(waitUntil) {
		for _, qt := range b.ListCacheQueue() {
			if isQualityRecheckTask(qt) && qt.Status == CacheQueueWaitingBackoff {
				backoffSeen = true
				break
			}
		}
		if backoffSeen {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !backoffSeen {
		t.Fatalf("expected quality_recheck to enter waiting_backoff during site backoff, got %+v", b.ListCacheQueue())
	}
	if postListHits.Load() != 0 || detailHits.Load() != 0 {
		t.Fatalf("quality_recheck sent requests while site was in backoff: postList=%d detail=%d",
			postListHits.Load(), detailHits.Load())
	}

	// Part 2: Clear backoff -> Tier 1 timeline batching hits aweme/post ONCE for both items (0 detail calls!)
	// and consumes hourly automatic quota!
	usedBefore, _, _ := b.subs.SiteQuotaUsage(string(site.Douyin))
	b.subs.ClearSiteBackoff(string(site.Douyin))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		clock.Advance(5 * time.Second)
		done := false
		for _, qt := range b.ListCacheQueue() {
			if isQualityRecheckTask(qt) && qt.Status == CacheQueueCompleted {
				done = true
				break
			}
		}
		if done {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if postListHits.Load() != 1 {
		t.Fatalf("expected exactly 1 subscribed timeline request for 2 items, got %d", postListHits.Load())
	}
	if detailHits.Load() != 0 {
		t.Fatalf("expected 0 per-item detail requests when timeline matched both items, got %d", detailHits.Load())
	}
	usedAfter, _, _ := b.subs.SiteQuotaUsage(string(site.Douyin))
	if usedAfter <= usedBefore {
		t.Fatalf("expected quality_recheck to count against hourly automatic quota: before=%d after=%d", usedBefore, usedAfter)
	}
	for _, rawID := range []string{id1, id2} {
		it, _, _ := b.lib.GetItem("douyin:video:" + rawID)
		if it.QualityRecheckedAt == "" {
			t.Fatalf("item %s missing QualityRecheckedAt after timeline batch recheck", rawID)
		}
	}

	// Part 3: Exhaust background quota (respecting 25% scheduled-check reserve) ->
	// a newly enqueued quality_recheck enters waiting_backoff with 0 requests!
	polSet := b.GetSettings()
	dyPol := polSet.SitePolicies[string(site.Douyin)]
	dyPol.HourlyQuota = 10
	polSet.SitePolicies[string(site.Douyin)] = dyPol
	if _, err := b.UpdateSettings(polSet); err != nil {
		t.Fatal(err)
	}
	// Reserve for 1 scheduled Douyin account is <= 25% of 10 (2 tokens), leaving 8 background tokens.
	// Consume tokens up to the background cap.
	for i := 0; i < 10; i++ {
		if ok, _ := b.subs.SiteBackgroundQuotaStatus(string(site.Douyin), 1); !ok {
			break
		}
		if !b.subs.ConsumeSiteQuotaTokens(string(site.Douyin), 1) {
			break
		}
	}
	if ok, _ := b.subs.SiteBackgroundQuotaStatus(string(site.Douyin), 1); ok {
		t.Fatal("expected Douyin background quota to be exhausted before re-enqueuing")
	}
	hitsBeforeQuotaTest := postListHits.Load() + detailHits.Load()
	if _, err := b.EnqueueQualityRecheckKeys(site.Douyin, []string{"douyin:video:" + id1}, CacheQueueOriginStockRecheck); err != nil {
		t.Fatalf("EnqueueQualityRecheckKeys(quota test): %v", err)
	}
	quotaWait := time.Now().Add(5 * time.Second)
	quotaBackoffSeen := false
	for time.Now().Before(quotaWait) {
		for _, qt := range b.ListCacheQueue() {
			if isQualityRecheckTask(qt) && qt.Status == CacheQueueWaitingBackoff {
				quotaBackoffSeen = true
				break
			}
		}
		if quotaBackoffSeen {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !quotaBackoffSeen {
		t.Fatalf("expected quality_recheck to enter waiting_backoff when hourly automatic quota / 25%% reserve exhausted, got %+v", b.ListCacheQueue())
	}
	if postListHits.Load()+detailHits.Load() != hitsBeforeQuotaTest {
		t.Fatal("quality_recheck sent requests despite exhausted background quota")
	}
}

func TestStockQualityRecheckSelfHealSelectionMarkerAndRestartResume(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	nowStart := pubAt.Add(15 * 24 * time.Hour)
	clock := newFakeQueueClock(nowStart)
	loc := testLocations(t)

	// Step 1: Bootstrap an empty backend, pre-mark earlier self-heal markers or let all run,
	// then close and seed stock items on disk before restarting with stock_quality_recheck_seed_v1 unset.
	mp4Bytes := synthDouyinMP4WithDims(t, 720, 1280, 0)
	hMP4 := sha256.Sum256(mp4Bytes)
	hHex := hex.EncodeToString(hMP4[:])
	imgBytes := synthJPEGBytes(t, 64, 64)
	hImg := sha256.Sum256(imgBytes)
	hImgHex := hex.EncodeToString(hImg[:])

	if err := os.MkdirAll(loc.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(loc.DefaultCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, _, _, err := storage.OpenSQLite(filepath.Join(loc.DataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, loc.DefaultCacheDir, loc.DataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	saveStock := func(relDir string, fileName string, content []byte, meta library.ItemMetadata) {
		t.Helper()
		fullDir := filepath.Join(loc.DefaultCacheDir, relDir)
		if fileName != "" {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(fullDir, fileName)), 0o700); err != nil {
				t.Fatal(err)
			}
			if len(content) > 0 {
				if err := os.WriteFile(filepath.Join(fullDir, fileName), content, 0o600); err != nil {
					t.Fatal(err)
				}
			}
		} else {
			if err := os.MkdirAll(fullDir, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := libStore.SaveItem(fullDir, meta); err != nil {
			t.Fatal(err)
		}
	}

	// Eligible stock items (all 4 sites, cached <= 72h after publish, never rechecked):
	// 1) Bilibili video (ProbedAt = PubTs+1h < PubTs+72h)
	saveStock(filepath.Join("bilibili", "7001", "videos", "BV1stock00001"), "P01.mp4", mp4Bytes, library.ItemMetadata{
		Version: 1, ID: "video:BV1stock00001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "存量B站视频", PubTs: pubAt.Unix(), CachedAt: pubAt.Add(2 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "bilibili", UID: "7001", Mid: 7001, Name: "UP"},
		Parts: []library.VideoPartRecord{{
			Page: 1, CID: 700101, File: "P01.mp4",
			Video:     library.PartVideoInfo{Quality: 80},
			Available: library.PartAvailableInfo{ProbedAt: pubAt.Add(2 * time.Hour).Format(time.RFC3339)},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex}},
	})
	const stockDySecUID = "MS4wLjABAAAA_SYNTH_STOCK_DY_0001"
	// 2) Two Douyin videos (for restart shrink/resume check too!)
	for i, rawID := range []string{"7630000000000009401", "7630000000000009402"} {
		saveStock(filepath.Join("douyin", "stockdy", "works", rawID), "video.mp4", mp4Bytes, library.ItemMetadata{
			Version: 1, ID: "video:" + rawID, Site: "douyin", Kind: "video", Status: "complete",
			Title: fmt.Sprintf("存量抖音%d", i+1), PubTs: pubAt.Unix() + int64(i*60),
			CachedAt:    pubAt.Add(3 * time.Hour).Format(time.RFC3339),
			Author:      library.ItemAuthor{Site: "douyin", UID: stockDySecUID, Name: "抖音作者"},
			DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280},
			Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex}},
		})
	}
	// 3) Weibo image post
	saveStock(filepath.Join("weibo", "7003", "posts", "5000000000009401"), filepath.Join("images", "01.jpg"), imgBytes, library.ItemMetadata{
		Version: 1, ID: "dynamic:5000000000009401", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "存量微博图文", PubTs: pubAt.Unix(), CachedAt: pubAt.Add(4 * time.Hour).Format(time.RFC3339),
		Author:    library.ItemAuthor{Site: "weibo", UID: "7003", Name: "微博作者"},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 64, Height: 64}},
		Media:     []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes)), SHA256: hImgHex, Width: 64, Height: 64}},
	})
	// 4) X video post
	saveStock(filepath.Join("x", "7004", "posts", "1900000000000009401"), "video.mp4", mp4Bytes, library.ItemMetadata{
		Version: 1, ID: "dynamic:1900000000000009401", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "存量X视频", PubTs: pubAt.Unix(), CachedAt: pubAt.Add(5 * time.Hour).Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "x", UID: "7004", Name: "X作者"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex}},
	})

	// Ineligible items that MUST be excluded:
	// - Cached > 72h after publish
	saveStock(filepath.Join("douyin", "stockdy", "works", "7630000000000009490"), "video.mp4", mp4Bytes, library.ItemMetadata{
		Version: 1, ID: "video:7630000000000009490", Site: "douyin", Kind: "video", Status: "complete",
		Title: "超过72小时缓存", PubTs: pubAt.Unix(), CachedAt: pubAt.Add(80 * time.Hour).Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_STOCK_DY", Name: "抖音作者"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex}},
	})
	// - SkipAutoRecheck
	saveStock(filepath.Join("douyin", "stockdy", "works", "7630000000000009491"), "video.mp4", mp4Bytes, library.ItemMetadata{
		Version: 1, ID: "video:7630000000000009491", Site: "douyin", Kind: "video", Status: "complete",
		Title: "已暂停自动复查", PubTs: pubAt.Unix(), CachedAt: pubAt.Add(2 * time.Hour).Format(time.RFC3339),
		SkipAutoRecheck: true, SkipAutoRecheckVersion: library.DouyinCacheStandardVersion,
		Author:      library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_STOCK_DY", Name: "抖音作者"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex}},
	})
	// - Archived snapshot
	saveStock(filepath.Join("douyin", "stockdy", "works", "7630000000000009401__v1-1760000000"), "video.mp4", mp4Bytes, library.ItemMetadata{
		Version: 1, ID: "video:7630000000000009401__v1-1760000000", Site: "douyin", Kind: "video", Status: "complete",
		Title: "归档快照", PubTs: pubAt.Unix(), CachedAt: pubAt.Add(2 * time.Hour).Format(time.RFC3339),
		ArchivedOf:  "douyin:video:7630000000000009401",
		Author:      library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_STOCK_DY", Name: "抖音作者"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex}},
	})
	// - Bilibili video already probed at >= PubTs+72h
	saveStock(filepath.Join("bilibili", "7001", "videos", "BV1stock00099"), "P01.mp4", mp4Bytes, library.ItemMetadata{
		Version: 1, ID: "video:BV1stock00099", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "已满72小时探测", PubTs: pubAt.Unix(), CachedAt: pubAt.Add(2 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "bilibili", UID: "7001", Mid: 7001, Name: "UP"},
		Parts: []library.VideoPartRecord{{
			Page: 1, CID: 700199, File: "P01.mp4",
			Video:     library.PartVideoInfo{Quality: 80},
			Available: library.PartAvailableInfo{ProbedAt: pubAt.Add(75 * time.Hour).Format(time.RFC3339)},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex}},
	})
	// - Pure text Weibo post (no media)
	saveStock(filepath.Join("weibo", "7003", "posts", "5000000000009499"), "", nil, library.ItemMetadata{
		Version: 1, ID: "dynamic:5000000000009499", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "纯文字微博", Text: "纯文字微博", PubTs: pubAt.Unix(), CachedAt: pubAt.Add(1 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "weibo", UID: "7003", Name: "微博作者"},
	})
	// - Brand-new item (published 6h ago -> window not due yet!)
	saveStock(filepath.Join("x", "7004", "posts", "1900000000000009499"), "video.mp4", mp4Bytes, library.ItemMetadata{
		Version: 1, ID: "dynamic:1900000000000009499", Site: "x", Kind: "dynamic", Status: "complete",
		Title: "6小时前新帖", PubTs: nowStart.Add(-6 * time.Hour).Unix(), CachedAt: nowStart.Add(-5 * time.Hour).Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "x", UID: "7004", Name: "X作者"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 720, Height: 1280},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex}},
	})
	_ = db.Close()

	// Step 2: Launch Backend offline (NO site endpoints configured -> 0 network requests!).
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
	if err := b1.WaitBackgroundSelfHeal(context.Background()); err != nil {
		_ = b1.Close()
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}

	// Verify self-heal.json marker and counts.
	marker, ok := b1.selfHeal.marker(selfHealMarkerStockQualityRecheckSeedV1)
	if !ok {
		_ = b1.Close()
		t.Fatal("expected stock_quality_recheck_seed_v1 marker in self-heal.json")
	}
	if marker.Stats["total"] != 5 || marker.Stats["bilibili"] != 1 || marker.Stats["douyin"] != 2 || marker.Stats["weibo"] != 1 || marker.Stats["x"] != 1 {
		t.Fatalf("unexpected stock_quality_recheck_seed_v1 stats: %+v", marker.Stats)
	}

	// Verify persisted cache-queue.json (v3) has exact keys per site.
	rawQueue, err := os.ReadFile(filepath.Join(loc.DataDir, cacheQueueFileName))
	if err != nil {
		t.Fatalf("read cache-queue.json: %v", err)
	}
	var qFile cacheQueueFile
	if err := json.Unmarshal(rawQueue, &qFile); err != nil {
		t.Fatalf("unmarshal cache-queue.json: %v", err)
	}
	if qFile.Version != cacheQueueSchemaVersion {
		t.Fatalf("cache-queue.json version = %d, want %d", qFile.Version, cacheQueueSchemaVersion)
	}
	bySite := make(map[string]cacheQueueRecord)
	for _, r := range qFile.Tasks {
		bySite[r.Site] = r
	}
	if len(bySite) != 4 {
		t.Fatalf("expected 4 per-site stock quality_recheck tasks, got %d (%+v)", len(bySite), qFile.Tasks)
	}
	if got := strings.Join(bySite["bilibili"].RecheckItemKeys, ","); got != "bilibili:video:BV1stock00001" {
		t.Fatalf("bilibili RecheckItemKeys = %q", got)
	}
	if got := strings.Join(bySite["douyin"].RecheckItemKeys, ","); got != "douyin:video:7630000000000009401,douyin:video:7630000000000009402" {
		t.Fatalf("douyin RecheckItemKeys = %q", got)
	}
	if got := strings.Join(bySite["weibo"].RecheckItemKeys, ","); got != "weibo:dynamic:5000000000009401" {
		t.Fatalf("weibo RecheckItemKeys = %q", got)
	}
	if got := strings.Join(bySite["x"].RecheckItemKeys, ","); got != "x:dynamic:1900000000000009401" {
		t.Fatalf("x RecheckItemKeys = %q", got)
	}

	// Verify EnqueueQualityRecheckKeys deduplicates existing keys and merges new ones cleanly (#298/#299 API).
	mergedTask, err := b1.EnqueueQualityRecheckKeys(site.X, []string{
		"x:dynamic:1900000000000009401",    // duplicate -> ignored
		"x:dynamic:1900000000000009499",    // new -> appended
		"douyin:video:7630000000000009401", // wrong site -> ignored
	}, CacheQueueOriginStockRecheck)
	if err != nil {
		t.Fatalf("EnqueueQualityRecheckKeys merge: %v", err)
	}
	if mergedTask.BackfillTotal != 2 {
		t.Fatalf("merged BackfillTotal = %d, want 2", mergedTask.BackfillTotal)
	}
	_ = b1.Close()

	// Step 3: Restart Backend -> marker prevents re-seeding; simulate completing 1 of 2 Douyin keys
	// and restarting again to prove RecheckItemKeys strictly shrinks & resumes cleanly across restarts.
	var detailServed []string
	var dySrv *httptest.Server
	dySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status_code":0,"user":{"uid":"9401","sec_uid":%q,"nickname":"测试"}}`, stockDySecUID)
		case "/aweme/v1/web/aweme/detail/":
			awemeID := r.URL.Query().Get("aweme_id")
			detailServed = append(detailServed, awemeID)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 0,
				"aweme_detail": map[string]any{
					"aweme_id": awemeID, "aweme_type": 0, "desc": "存量抖音",
					"create_time": pubAt.Unix(), "duration": 2000,
					"author": map[string]any{"uid": "9401", "sec_uid": stockDySecUID, "nickname": "抖音作者"},
					"video": map[string]any{
						"width": 720, "height": 1280, "duration": 2000,
						"play_addr": map[string]any{"uri": "vid_" + awemeID, "width": 720, "height": 1280, "url_list": []string{dySrv.URL + "/dy720.mp4"}},
						"bit_rate": []map[string]any{{
							"gear_name": "normal_720_0", "quality_type": 10, "bit_rate": 1800000, "is_bytevc1": 0, "FPS": 30, "format": "mp4",
							"play_addr": map[string]any{"uri": "vid_" + awemeID, "width": 720, "height": 1280, "data_size": len(mp4Bytes), "url_list": []string{dySrv.URL + "/dy720.mp4"}},
						}},
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer dySrv.Close()

	// Use a long item wait so after item #1 finishes, the queue pauses in waiting before item #2 runs,
	// letting us close cleanly and prove persistence of the shrunk RecheckItemKeys slice!
	pauseBetweenItems := CacheQueuePacing{
		StartupMinDelay:     time.Millisecond,
		StartupMaxDelay:     time.Millisecond,
		ItemMinDelay:        10 * time.Minute,
		ItemMaxDelay:        10 * time.Minute,
		ZeroAPIItemMinDelay: 10 * time.Minute,
		ZeroAPIItemMaxDelay: 10 * time.Minute,
		LongRestMinItems:    100,
		LongRestMaxItems:    100,
		LongRestMinDelay:    10 * time.Minute,
		LongRestMaxDelay:    10 * time.Minute,
		BackoffCoolMinDelay: time.Millisecond,
		BackoffCoolMaxDelay: time.Millisecond,
	}

	b2, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		CacheQueuePacing: &pauseBetweenItems,
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
				ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
				AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
				AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
				PlayOriginal: dySrv.URL + "/aweme/v1/play/",
			},
			MinInterval:    -1,
			JitterMax:      -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	if _, err := b2.LoginWithCookie(ctx2, "douyin", "sessionid=synth_resume; ttwid=t1; msToken=m1", ""); err != nil {
		cancel2()
		_ = b2.Close()
		t.Fatal(err)
	}
	b2.queue.Start(ctx2)
	// Wait for item #1 to finish and queue to enter CacheQueueWaiting (before item #2).
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		clock.Advance(2 * time.Millisecond)
		var waiting bool
		for _, qt := range b2.ListCacheQueue() {
			if qt.Site == "douyin" && isQualityRecheckTask(qt) && qt.Status == CacheQueueWaiting && qt.SkippedCount >= 1 {
				waiting = true
				break
			}
		}
		if waiting {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancel2()
	_ = b2.Close()

	// Verify persisted cache-queue.json shrunk Douyin RecheckItemKeys to ONLY item #2!
	rawAfter1, err := os.ReadFile(filepath.Join(loc.DataDir, cacheQueueFileName))
	if err != nil {
		t.Fatal(err)
	}
	var qAfter1 cacheQueueFile
	if err := json.Unmarshal(rawAfter1, &qAfter1); err != nil {
		t.Fatal(err)
	}
	var dyRecAfter1 cacheQueueRecord
	for _, r := range qAfter1.Tasks {
		if r.Site == "douyin" && isQualityRecheckRecord(r) {
			dyRecAfter1 = r
			break
		}
	}
	if len(dyRecAfter1.RecheckItemKeys) != 1 || dyRecAfter1.RecheckItemKeys[0] != "douyin:video:7630000000000009402" {
		t.Fatalf("after 1 item + close, Douyin RecheckItemKeys = %v, want only item #2", dyRecAfter1.RecheckItemKeys)
	}

	// Step 4: Restart Backend #3 -> resumes ONLY item #2 without re-fetching item #1, and completes!
	b3, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		CacheQueuePacing: &CacheQueuePacing{
			StartupMinDelay: time.Millisecond, StartupMaxDelay: time.Millisecond,
			ItemMinDelay: time.Millisecond, ItemMaxDelay: time.Millisecond,
			ZeroAPIItemMinDelay: time.Millisecond, ZeroAPIItemMaxDelay: time.Millisecond,
			LongRestMinItems: 100, LongRestMaxItems: 100,
			LongRestMinDelay: time.Millisecond, LongRestMaxDelay: time.Millisecond,
			BackoffCoolMinDelay: time.Millisecond, BackoffCoolMaxDelay: time.Millisecond,
		},
		DouyinOpts: douyin.ClientOptions{
			Endpoints: douyin.Endpoints{
				ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
				ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
				AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
				AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
				PlayOriginal: dySrv.URL + "/aweme/v1/play/",
			},
			MinInterval:    -1,
			JitterMax:      -1,
			AllowLocalhost: true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer func() {
		cancel3()
		_ = b3.Close()
	}()
	b3.queue.Start(ctx3)
	deadline3 := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline3) {
		clock.Advance(15 * time.Minute)
		var completed bool
		for _, qt := range b3.ListCacheQueue() {
			if qt.Site == "douyin" && isQualityRecheckTask(qt) && qt.Status == CacheQueueCompleted {
				completed = true
				break
			}
		}
		if completed {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(detailServed) != 2 || detailServed[0] != "7630000000000009401" || detailServed[1] != "7630000000000009402" {
		t.Fatalf("expected each stock item fetched exactly once across restart, got %v", detailServed)
	}
	for _, rawID := range []string{"7630000000000009401", "7630000000000009402"} {
		it, _, _ := b3.lib.GetItem("douyin:video:" + rawID)
		if it.QualityRecheckedAt == "" {
			t.Fatalf("stock item %s missing QualityRecheckedAt after restart resume", rawID)
		}
	}
}

func TestDelayedQualityRecheckBilibiliPre72hProbedAtGuard(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	nowStart := pubAt.Add(20 * 24 * time.Hour)
	clock := newFakeQueueClock(nowStart)

	biliVideoM4S, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	biliAudioM4S, err := download.BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	mp4Bytes := synthDouyinMP4WithDims(t, 720, 1280, 0)
	hMP4 := sha256.Sum256(mp4Bytes)
	hHex := hex.EncodeToString(hMP4[:])

	const (
		bvidStock    = "BV1pre7200001"
		bvidPre72h   = "BV1pre7200002"
		bvidPost72hA = "BV1post720001"
		bvidPost72hB = "BV1post720002"
	)

	var playHits atomic.Int32
	var biliSrv *httptest.Server
	biliSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":9601,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			bvid := r.URL.Query().Get("bvid")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      960101,
					"title":    "B站72小时探测守卫测试",
					"desc":     "简介",
					"pubdate":  pubAt.Unix(),
					"duration": 1,
					"owner":    map[string]any{"mid": 9601, "name": "合成UP"},
					"pages":    []map[string]any{{"cid": 96010101, "page": 1, "part": "P1", "duration": 1}},
				},
			})
		case "/x/player/wbi/playurl":
			playHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality":        120,
					"accept_quality": []int{120, 80, 64},
					"dash": map[string]any{
						"duration": 1,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": biliSrv.URL + "/bili4k.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": biliSrv.URL + "/biliaac.m4s"}},
					},
				},
			})
		case "/x/player/wbi/v2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"bvid": r.URL.Query().Get("bvid"), "cid": 96010101, "view_points": []any{}},
			})
		case "/bili4k.m4s":
			w.Header().Set("Content-Length", strconv.Itoa(len(biliVideoM4S)))
			_, _ = w.Write(biliVideoM4S)
		case "/biliaac.m4s":
			w.Header().Set("Content-Length", strconv.Itoa(len(biliAudioM4S)))
			_, _ = w.Write(biliAudioM4S)
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	// Scenario A: Seed a >14d Bilibili video cached at PubTs+1h (ProbedAt=PubTs+1h, BestVideo=80)
	// whose RecheckedAt & UpgradeCheckedAt were already written at PubTs+15d by an older 0-PlayURL
	// full_cache sweep. Startup stock_quality_recheck_seed_v1 MUST still select it and upgrade to 4K.
	loc := testLocations(t)
	if err := os.MkdirAll(loc.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(loc.DefaultCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, _, _, err := storage.OpenSQLite(filepath.Join(loc.DataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, loc.DefaultCacheDir, loc.DataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	makeBiliMeta := func(bvid string, probedAt time.Time, recheckedAt string) library.ItemMetadata {
		return library.ItemMetadata{
			Version:              1,
			ID:                   "video:" + bvid,
			Site:                 "bilibili",
			Kind:                 "video",
			Status:               "complete",
			Title:                "B站72小时探测守卫测试",
			Desc:                 "简介",
			Duration:             1,
			PubTs:                pubAt.Unix(),
			CachedAt:             pubAt.Add(1 * time.Hour).Format(time.RFC3339),
			RecheckedAt:          recheckedAt,
			UpgradeCheckedAt:     recheckedAt,
			CacheStandardVersion: library.BilibiliVideoStandardVersion,
			RemotePartCount:      1,
			Author:               library.ItemAuthor{Site: "bilibili", UID: "9601", Mid: 9601, Name: "合成UP"},
			Parts: []library.VideoPartRecord{{
				Page: 1, CID: 96010101, Title: "P1", Duration: 1, File: "P01.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
				Video: library.PartVideoInfo{Quality: 80, QualityName: "1080P", Width: 1920, Height: 1080},
				Audio: library.PartAudioInfo{Quality: 30280},
				Available: library.PartAvailableInfo{
					AcceptQuality: []int{80, 64},
					Returned:      []int{80, 64},
					BestVideo:     80,
					BestAudio:     30280,
					ProbedAt:      probedAt.Format(time.RFC3339),
				},
			}},
			Media: []library.MediaFile{{
				Role: "video", Path: "P01.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex, Width: 1920, Height: 1080, Duration: 1,
			}},
		}
	}
	stockDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "9601", "videos", bvidStock)
	if err := os.MkdirAll(stockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stockDir, "P01.mp4"), mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sweptAt := pubAt.Add(15 * 24 * time.Hour).Format(time.RFC3339)
	stockSaved, err := libStore.SaveItem(stockDir, makeBiliMeta(bvidStock, pubAt.Add(1*time.Hour), sweptAt))
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if !itemDelayedQualityRecheckDue(stockSaved, nowStart) {
		t.Fatal("Bilibili video with ProbedAt=PubTs+1h and old 0-PlayURL RecheckedAt=PubTs+15d MUST still be due")
	}

	fastPacing := CacheQueuePacing{
		StartupMinDelay:     time.Millisecond,
		StartupMaxDelay:     time.Millisecond,
		ItemMinDelay:        time.Millisecond,
		ItemMaxDelay:        time.Millisecond,
		ZeroAPIItemMinDelay: time.Millisecond,
		ZeroAPIItemMaxDelay: time.Millisecond,
		LongRestMinItems:    100,
		LongRestMaxItems:    100,
		LongRestMinDelay:    time.Millisecond,
		LongRestMaxDelay:    time.Millisecond,
		BackoffCoolMinDelay: time.Millisecond,
		BackoffCoolMaxDelay: time.Millisecond,
	}
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		CacheQueuePacing: &fastPacing,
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
	if err := b.WaitBackgroundSelfHeal(ctx); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal: %v", err)
	}
	if marker, ok := b.selfHeal.marker(selfHealMarkerStockQualityRecheckSeedV1); !ok || marker.Stats["bilibili"] != 1 {
		t.Fatalf("expected stock_quality_recheck_seed_v1 to seed pre-72h Bilibili item despite old RecheckedAt, ok=%v stats=%+v", ok, marker.Stats)
	}
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_pre72; bili_jct=csrf_pre72; DedeUserID=9601", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.VideoQuality = "best"
	curSet.Download.VideoQuality = "best"
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.PreferLosslessAudio = false
	curSet.Download.PreferDolbyAudio = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}
	b.queue.Start(ctx)
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		clock.Advance(5 * time.Second)
		done := false
		for _, qt := range b.ListCacheQueue() {
			if qt.Site == "bilibili" && isQualityRecheckTask(qt) && qt.Status == CacheQueueCompleted {
				done = true
				break
			}
		}
		if done {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	gotStock, _, _ := b.lib.GetItem(stockSaved.ItemKey)
	if playHits.Load() == 0 || len(gotStock.Parts) == 0 || gotStock.Parts[0].Video.Quality != 120 || gotStock.QualityRecheckedAt == "" {
		t.Fatalf("expected stock pre-72h Bilibili item to call PlayURL, upgrade to 4K, and stamp QualityRecheckedAt; playHits=%d parts=%+v stamped=%q",
			playHits.Load(), gotStock.Parts, gotStock.QualityRecheckedAt)
	}

	// Scenario B: full_cache 0-PlayURL paths (Gate B AND probeBilibiliCachedVideo ceiling shortcut)
	// MUST NOT stamp QualityRecheckedAt when ProbedAt < PubTs+72h, and MUST stamp when ProbedAt >= PubTs+72h.
	saveBili := func(bvid string, probedAt time.Time) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(b.GetSettings().CacheDir, "bilibili", "9601", "videos", bvid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "P01.mp4"), mp4Bytes, 0o600); err != nil {
			t.Fatal(err)
		}
		saved, sErr := b.lib.SaveItem(dir, makeBiliMeta(bvid, probedAt, ""))
		if sErr != nil {
			t.Fatal(sErr)
		}
		return saved
	}
	pre72hMeta := saveBili(bvidPre72h, pubAt.Add(1*time.Hour))
	post72hGateB := saveBili(bvidPost72hA, pubAt.Add(75*time.Hour))
	post72hProbe := saveBili(bvidPost72hB, pubAt.Add(75*time.Hour))

	// 1) Gate B on pre-72h ProbedAt under full_cache: under #298 Gate B MUST NOT
	// skip (requires ProbedAt >= PubTs+72h) and shouldStampQualityRecheckedAt MUST
	// remain false so QualityRecheckedAt is never stamped without a post-72h probe.
	vPre := bilibili.UserVideoItem{BVID: bvidPre72h, Title: "B站72小时探测守卫测试", Description: "简介", DurationSec: 1}
	if shouldStampQualityRecheckedAt(pre72hMeta, clock.Now()) {
		t.Fatal("shouldStampQualityRecheckedAt must return false when Bilibili ProbedAt < PubTs+72h")
	}
	decGateBPre := b.inspectBilibiliCachedVideo(vPre, pre72hMeta, QueueOriginFullCache, 9601)
	if decGateBPre.action != inspectProbePaced {
		t.Fatalf("Gate B pre-72h action = %v, want inspectProbePaced (#298)", decGateBPre.action)
	}
	if decGateBPre.postInspect != nil {
		decGateBPre.postInspect()
	}
	afterGateBPre, _, _ := b.lib.GetItem(pre72hMeta.ItemKey)
	if afterGateBPre.QualityRecheckedAt != "" {
		t.Fatalf("full_cache Gate B falsely stamped QualityRecheckedAt on pre-72h ProbedAt video: %q", afterGateBPre.QualityRecheckedAt)
	}

	// 2) probeBilibiliCachedVideo on pre-72h ProbedAt under full_cache: under #298
	// MUST NOT take the 0-PlayURL ceiling shortcut; instead probes PlayURL, detects
	// 4K upgrade, enqueues upgrade without prematurely stamping QualityRecheckedAt,
	// and keeps itemDelayedQualityRecheckDue true until upgrade completes.
	hitsBeforeProbe := playHits.Load()
	enqPre, err := b.probeBilibiliCachedVideo(ctx, vPre, afterGateBPre, QueueOriginFullCache, 9601)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(pre-72h full_cache): %v", err)
	}
	if playHits.Load() != hitsBeforeProbe+1 {
		t.Fatalf("expected 1 PlayURL call on pre-72h ProbedAt video under #298, got +%d", playHits.Load()-hitsBeforeProbe)
	}
	if len(enqPre.taskIDs) != 1 {
		t.Fatalf("expected pre-72h full_cache probe to enqueue 4K upgrade task, got taskIDs=%v", enqPre.taskIDs)
	}
	afterProbePre, _, _ := b.lib.GetItem(pre72hMeta.ItemKey)
	if afterProbePre.RecheckedAt == "" {
		t.Fatal("expected genuine full_cache PlayURL probe to update RecheckedAt")
	}
	if afterProbePre.QualityRecheckedAt != "" {
		t.Fatalf("full_cache PlayURL probe must NOT prematurely stamp QualityRecheckedAt before upgrade completes: %q", afterProbePre.QualityRecheckedAt)
	}
	if !itemDelayedQualityRecheckDue(afterProbePre, clock.Now()) {
		t.Fatal("pre-72h ProbedAt video with pending UpgradeAvailable must remain due until upgrade completes")
	}
	if err := b.dl.WaitTasks(ctx, enqPre.taskIDs...); err != nil {
		t.Fatalf("WaitTasks(pre-72h 4K upgrade): %v", err)
	}
	upgradedPre, _, _ := b.lib.GetItem(pre72hMeta.ItemKey)
	if len(upgradedPre.Parts) == 0 || upgradedPre.Parts[0].Video.Quality != 120 || !library.BilibiliAllPartsProbedAfterPublishWindow(upgradedPre) {
		t.Fatalf("expected pre-72h video upgraded to 4K with post-72h ProbedAt, got parts=%+v", upgradedPre.Parts)
	}

	// 3) Gate B & probeBilibiliCachedVideo on post-72h ProbedAt under full_cache:
	// BOTH skip with 0 PlayURL calls and stamp QualityRecheckedAt.
	hitsBeforePost := playHits.Load()
	vPostA := bilibili.UserVideoItem{BVID: bvidPost72hA, Title: "B站72小时探测守卫测试", Description: "简介", DurationSec: 1}
	decGateBPost := b.inspectBilibiliCachedVideo(vPostA, post72hGateB, QueueOriginFullCache, 9601)
	if decGateBPost.action != inspectSkipNoOp {
		t.Fatalf("Gate B post-72h action = %v, want inspectSkipNoOp", decGateBPost.action)
	}
	if decGateBPost.postInspect != nil {
		decGateBPost.postInspect()
	}
	afterGateBPost, _, _ := b.lib.GetItem(post72hGateB.ItemKey)
	if afterGateBPost.QualityRecheckedAt == "" {
		t.Fatal("expected full_cache Gate B to stamp QualityRecheckedAt when ProbedAt >= PubTs+72h")
	}
	vPostB := bilibili.UserVideoItem{BVID: bvidPost72hB, Title: "B站72小时探测守卫测试", Description: "简介", DurationSec: 1}
	if _, err := b.probeBilibiliCachedVideo(ctx, vPostB, post72hProbe, QueueOriginFullCache, 9601); err != nil {
		t.Fatalf("probeBilibiliCachedVideo(post-72h full_cache): %v", err)
	}
	if playHits.Load() != hitsBeforePost {
		t.Fatalf("expected 0 PlayURL calls on post-72h ceiling shortcut, got +%d", playHits.Load()-hitsBeforePost)
	}
	afterProbePost, _, _ := b.lib.GetItem(post72hProbe.ItemKey)
	if afterProbePost.QualityRecheckedAt == "" {
		t.Fatal("expected full_cache ceiling probe to stamp QualityRecheckedAt when ProbedAt >= PubTs+72h")
	}
}

func TestDelayedQualityRecheckTier1FallbackWeiboRetweetXAndBiliDyn(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	nowStart := pubAt.Add(5 * 24 * time.Hour)
	clock := newFakeQueueClock(nowStart)

	dy720 := synthDouyinMP4WithDims(t, 720, 1280, 0)
	dy1080 := synthDouyinMP4WithDims(t, 1080, 1920, 128<<10)
	h720 := sha256.Sum256(dy720)
	h720Hex := hex.EncodeToString(h720[:])
	imgBytes := synthJPEGBytes(t, 64, 64)
	hImg := sha256.Sum256(imgBytes)
	hImgHex := hex.EncodeToString(hImg[:])

	const (
		wbUID      = "5100009501"
		wbRetMid   = "5000000000009501"
		wbOrigMid  = "5000000000009500"
		wbOrigOID  = "1034:5000000000009500"
		xPostID    = "1900000000000009502"
		biliMid    = int64(9503)
		biliDynID  = "950300000000000001"
		biliImgTok = "synth_bili_dyn_9503"
	)

	var (
		wbMymblogHits atomic.Int32
		wbShowHits    atomic.Int32
		wbTVCompHits  atomic.Int32
		xTweetsHits   atomic.Int32
		xDetailHits   atomic.Int32
		biliSpaceHits atomic.Int32
		biliDetHits   atomic.Int32
	)

	var wbSrv *httptest.Server
	wbSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"screen_name":"合成测试号"}}`)
		case "/ajax/profile/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"user":{"idstr":%q,"screen_name":"合成测试号"}}}`, wbUID)
		case "/ajax/statuses/mymblog":
			wbMymblogHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			// Retweeted video with legacy fallback ONLY (no playback_list -> LegacyFallback=true, TVComponentChecked=false).
			_, _ = fmt.Fprintf(w, `{"ok":1,"data":{"since_id":"","total":1,"list":[{
				"idstr":%q,"mblogid":"Ret9501","created_at":"Sun Nov 01 00:00:00 +0800 2026",
				"text_raw":"转发测试视频","user":{"idstr":%q,"screen_name":"合成微博博主"},
				"retweeted_status":{
					"idstr":%q,"mblogid":"Orig9500","created_at":"Sun Nov 01 00:00:00 +0800 2026",
					"text_raw":"原博视频","user":{"idstr":"5100009599","screen_name":"原博主"},
					"page_info":{
						"object_type":"video","object_id":%q,
						"media_info":{"duration":2,"mp4_720p_mp4":%q}
					}
				}
			}]}}`, wbRetMid, wbUID, wbOrigMid, wbOrigOID, wbSrv.URL+"/wb720.mp4")
		case "/ajax/statuses/show":
			wbShowHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"ok":1,"idstr":%q,"mblogid":"Ret9501","created_at":"Sun Nov 01 00:00:00 +0800 2026",
				"text_raw":"转发测试视频","user":{"idstr":%q,"screen_name":"合成微博博主"},
				"retweeted_status":{
					"idstr":%q,"mblogid":"Orig9500","created_at":"Sun Nov 01 00:00:00 +0800 2026",
					"text_raw":"原博视频","user":{"idstr":"5100009599","screen_name":"原博主"},
					"page_info":{
						"object_type":"video","object_id":%q,
						"media_info":{"duration":2,"mp4_720p_mp4":%q}
					}
				}
			}`, wbRetMid, wbUID, wbOrigMid, wbOrigOID, wbSrv.URL+"/wb720.mp4")
		case "/tv/api/component":
			wbTVCompHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"code":"100000","data":{"Component_Play_Playinfo":{"mid":%q,"title":"原博视频","author":"原博主","author_id":"5100009599","duration":2,"urls":{"高清 1080P":%q}}}}`,
				wbOrigMid, wbSrv.URL+"/wb1080.mp4")
		case "/wb720.mp4":
			serveSynthRangeMP4(w, r, dy720)
		case "/wb1080.mp4":
			serveSynthRangeMP4(w, r, dy1080)
		default:
			http.NotFound(w, r)
		}
	}))
	defer wbSrv.Close()

	homeBytes := readXSiteTestdata(t, "webpack_home.html")
	mainBytes := readXSiteTestdata(t, "webpack_main.js")
	ondemandBytes := readXSiteTestdata(t, "webpack_ondemand.js")
	var xSrv *httptest.Server
	xSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/home":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write(homeBytes)
			return
		case "/responsive-web/client-web/main.synth01a.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write(mainBytes)
			return
		case "/responsive-web/client-web/ondemand.s.synth02a.js":
			w.Header().Set("Content-Type", "application/javascript")
			_, _ = w.Write(ondemandBytes)
			return
		case "/xcdn/video720.mp4":
			serveSynthRangeMP4(w, r, dy720)
			return
		case "/xcdn/video1080.mp4":
			serveSynthRangeMP4(w, r, dy1080)
			return
		case "/xcdn/poster.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(imgBytes)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/i/api/1.1/account/settings.json":
			_, _ = w.Write([]byte(`{"screen_name":"` + synthXSelfScreenName + `","protected":false,"language":"en"}`))
		case strings.HasSuffix(r.URL.Path, "/"+x.OpUserByScreenName):
			_, _ = w.Write([]byte(synthXUserResultEnvelope(
				synthXSelfRestID, synthXSelfScreenName, synthXSelfName,
				xSrv.URL+"/xcdn/self.png", "Self bio", 10,
			)))
		case strings.HasSuffix(r.URL.Path, "/"+x.OpUserTweets):
			xTweetsHits.Add(1)
			// Return TweetPreviewDisplay (IsPreviewDisplay=true) so Tier 1 MUST skip it and fall back to TweetDetail!
			previewJSON := fmt.Sprintf(`{
				"__typename":"TweetPreviewDisplay",
				"tweet":{
					"rest_id":%q,
					"text":"预览态占位",
					"created_at":"Sun Nov 01 00:00:00 +0000 2026",
					"core":{"user_results":{"result":%s}}
				}
			}`, xPostID, synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, xSrv.URL+"/xcdn/creator.png", "Creator bio", 10))
			_, _ = w.Write([]byte(synthXUserTimelineEnvelope(synthXTweetEntry("tweet-"+xPostID, previewJSON))))
		case strings.HasSuffix(r.URL.Path, "/"+x.OpTweetDetail):
			xDetailHits.Add(1)
			fullJSON := fmt.Sprintf(`{
				"__typename":"Tweet",
				"rest_id":%q,
				"core":{"user_results":{"result":%s}},
				"legacy":{
					"id_str":%q,
					"created_at":"Sun Nov 01 00:00:00 +0000 2026",
					"full_text":"X完整视频帖",
					"extended_entities":{"media":[{
						"id_str":"9502",
						"media_key":"7_9502",
						"type":"video",
						"media_url_https":%q,
						"original_info":{"width":1080,"height":1920},
						"video_info":{
							"duration_millis":2000,
							"variants":[{"bitrate":3900000,"content_type":"video/mp4","url":%q}]
						}
					}]}
				}
			}`, xPostID, synthXUserCoreJSON(synthXCreatorRestID, synthXCreatorHandle, synthXCreatorName, xSrv.URL+"/xcdn/creator.png", "Creator bio", 10),
				xPostID, xSrv.URL+"/xcdn/poster.jpg", xSrv.URL+"/xcdn/video1080.mp4")
			_, _ = w.Write([]byte(synthXTweetDetailEnvelope(synthXTweetEntry("tweet-"+xPostID, fullJSON))))
		default:
			http.NotFound(w, r)
		}
	}))
	defer xSrv.Close()

	var biliSrv *httptest.Server
	biliSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":9503,"uname":"合成B站测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/polymer/web-dynamic/v1/feed/space":
			biliSpaceHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			// Return unsupported dynamic type so parser marks Degraded=true -> Tier 1 MUST skip and fall back to DynamicDetail!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"has_more": false,
					"offset":   "",
					"items": []map[string]any{{
						"id_str": biliDynID,
						"type":   "DYNAMIC_TYPE_UNKNOWN_FUTURE",
						"modules": map[string]any{
							"module_author": map[string]any{"mid": biliMid, "name": "合成B站UP", "pub_ts": pubAt.Unix()},
						},
					}},
				},
			})
		case "/x/polymer/web-dynamic/v1/detail":
			biliDetHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"item": map[string]any{
						"id_str": biliDynID,
						"type":   "DYNAMIC_TYPE_DRAW",
						"modules": map[string]any{
							"module_author": map[string]any{"mid": biliMid, "name": "合成B站UP", "pub_ts": pubAt.Unix()},
							"module_dynamic": map[string]any{
								"desc": map[string]any{"text": "完整动态图文"},
								"major": map[string]any{
									"type": "MAJOR_TYPE_DRAW",
									"draw": map[string]any{
										"items": []map[string]any{{
											"src":    biliSrv.URL + "/" + biliImgTok + ".jpg",
											"width":  64,
											"height": 64,
										}},
									},
								},
							},
						},
					},
				},
			})
		case "/" + biliImgTok + ".jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(imgBytes)
		default:
			http.NotFound(w, r)
		}
	}))
	defer biliSrv.Close()

	fastPacing := CacheQueuePacing{
		StartupMinDelay:     time.Millisecond,
		StartupMaxDelay:     time.Millisecond,
		ItemMinDelay:        time.Millisecond,
		ItemMaxDelay:        time.Millisecond,
		ZeroAPIItemMinDelay: time.Millisecond,
		ZeroAPIItemMaxDelay: time.Millisecond,
		LongRestMinItems:    100,
		LongRestMaxItems:    100,
		LongRestMinDelay:    time.Millisecond,
		LongRestMaxDelay:    time.Millisecond,
		BackoffCoolMinDelay: time.Millisecond,
		BackoffCoolMaxDelay: time.Millisecond,
	}

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
		CacheQueuePacing: &fastPacing,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: biliSrv.URL, PassportBase: biliSrv.URL, WWWBase: biliSrv.URL,
				SpaceBase: biliSrv.URL, DynamicBase: biliSrv.URL, LiveAPIBase: biliSrv.URL, LiveWebBase: biliSrv.URL,
			},
			PacingInterval: -1,
			AllowLocalhost: true,
		},
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:     wbSrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo:     wbSrv.URL + "/ajax/profile/info",
				StatusesMyMblog: wbSrv.URL + "/ajax/statuses/mymblog",
				StatusesShow:    wbSrv.URL + "/ajax/statuses/show",
				TVComponent:     wbSrv.URL + "/tv/api/component",
			},
			MinInterval:    -1,
			JitterMax:      -1,
			AllowLocalhost: true,
		},
		XOpts: x.ClientOptions{
			Endpoints: x.Endpoints{
				HomeURL:         xSrv.URL + "/home",
				AccountSettings: xSrv.URL + "/i/api/1.1/account/settings.json",
				GraphQLBase:     xSrv.URL + "/i/api/graphql",
			},
			MinInterval:        -1,
			RateLimitJitterMax: -1,
			AllowLocalhost:     true,
			AssetTransport:     newXAbsRewriteTransport(t, xSrv),
			Now:                func() time.Time { return nowStart },
			Sleep:              func(context.Context, time.Duration) error { return nil },
			TxIDOptions: []x.TxIDOption{
				x.WithTxIDClock(func() time.Time { return nowStart }),
				x.WithTxIDRandByte(func() (byte, error) { return 0x42, nil }),
			},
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
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_t1fb; bili_jct=csrf_t1fb; DedeUserID=9503", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.LoginWithCookie(ctx, "weibo", synthWeiboCookie(), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b.LoginWithCookie(ctx, "x", "auth_token=SYNTH_X_T1FB; ct0=SynthCT0T1FB", ""); err != nil {
		t.Fatal(err)
	}

	// Subscribe to all 3 creators (follow_cache, NO full_cache) so Tier 1 timeline batching runs!
	if _, err := b.subs.Create("三站Tier1回退测试", "", []subscription.AccountRef{
		{Site: string(site.Weibo), UID: wbUID, Name: "合成微博博主"},
		{Site: string(site.X), UID: synthXCreatorRestID, Name: synthXCreatorName},
		{Site: string(site.Bilibili), UID: strconv.FormatInt(biliMid, 10), Name: "合成B站UP"},
	}, subscription.SubRules{
		ScheduledCheck: true,
		AutoCache:      subscription.AutoCacheRule{Enabled: true, Types: []string{"video", "dynamic"}},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed 1) Weibo retweeted 720p video
	wbDir := filepath.Join(b.GetSettings().CacheDir, "weibo", wbUID, "posts", wbRetMid)
	if err := os.MkdirAll(wbDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wbDir, "video.mp4"), dy720, 0o600); err != nil {
		t.Fatal(err)
	}
	wbSaved, err := b.lib.SaveItem(wbDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + wbRetMid, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "转发测试视频", Text: "转发测试视频", Duration: 2, PubTs: pubAt.Unix(),
		CachedAt: pubAt.Add(time.Hour).Format(time.RFC3339), CacheStandardVersion: library.WeiboCacheStandardVersion,
		Author:   library.ItemAuthor{Site: "weibo", UID: wbUID, Name: "合成微博博主"},
		Origin:   &library.ItemOrigin{ID: wbOrigMid, Author: library.ItemAuthor{Site: "weibo", UID: "5100009599", Name: "原博主"}, Text: "原博视频"},
		AssetIDs: []string{wbOrigOID},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: wbOrigOID, File: "video.mp4", Width: 720, Height: 1280, Bitrate: 1800000,
		},
		Media: []library.MediaFile{{
			Role: "video", Path: "video.mp4", Bytes: int64(len(dy720)), SHA256: h720Hex, Width: 720, Height: 1280, Duration: 2,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed 2) X 720p video post
	xDir := filepath.Join(b.GetSettings().CacheDir, "x", synthXCreatorRestID, "posts", xPostID)
	if err := os.MkdirAll(xDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(xDir, "video.mp4"), dy720, 0o600); err != nil {
		t.Fatal(err)
	}
	xSaved, err := b.lib.SaveItem(xDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + xPostID, Site: "x", Kind: "dynamic", Status: "complete",
		Title: "X完整视频帖", Text: "X完整视频帖", Duration: 2, PubTs: pubAt.Unix(),
		CachedAt: pubAt.Add(time.Hour).Format(time.RFC3339), CacheStandardVersion: library.XCacheStandardVersion,
		Author:   library.ItemAuthor{Site: "x", UID: synthXCreatorRestID, Name: synthXCreatorName},
		AssetIDs: []string{"7_9502"},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "7_9502", File: "video.mp4", Width: 720, Height: 1280, Bitrate: 1800000,
		},
		Media: []library.MediaFile{{
			Role: "video", Path: "video.mp4", Bytes: int64(len(dy720)), SHA256: h720Hex, Width: 720, Height: 1280, Duration: 2,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Seed 3) Bilibili image dynamic
	biliDynDir := filepath.Join(b.GetSettings().CacheDir, "bilibili", "9503", "dynamics", biliDynID)
	if err := os.MkdirAll(filepath.Join(biliDynDir, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(biliDynDir, "images", "01.jpg"), imgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	biliDynSaved, err := b.lib.SaveItem(biliDynDir, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + biliDynID, Site: "bilibili", Kind: "dynamic", Status: "complete",
		Title: "完整动态图文", Text: "完整动态图文", PubTs: pubAt.Unix(),
		CachedAt: pubAt.Add(time.Hour).Format(time.RFC3339), CacheStandardVersion: library.BilibiliDynamicStandardVersion,
		Author:   library.ItemAuthor{Site: "bilibili", UID: "9503", Mid: biliMid, Name: "合成B站UP"},
		AssetIDs: []string{biliImgTok},
		Media: []library.MediaFile{{
			Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes)), SHA256: hImgHex, Width: 64, Height: 64,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Defense-in-depth unit assertions on executeMatchedQualityRecheckItem:
	// unverified payloads MUST return verified=false without stamping QualityRecheckedAt.
	if _, _, _, verified, err := b.executeMatchedQualityRecheckItem(ctx, site.Douyin, CacheQueueOriginDelayedRecheck, qualityRecheckMatchedItem{
		itemKey: "douyin:video:7630000000000009599",
		meta:    library.ItemMetadata{ItemKey: "douyin:video:7630000000000009599", Site: "douyin", Kind: "video"},
		douyin:  &douyin.WorkDetail{ID: "7630000000000009599", Uncacheable: true},
	}); err != nil || verified {
		t.Fatalf("expected Douyin Uncacheable to return verified=false, got verified=%v err=%v", verified, err)
	}
	if _, _, _, verified, err := b.executeMatchedQualityRecheckItem(ctx, site.Weibo, CacheQueueOriginDelayedRecheck, qualityRecheckMatchedItem{
		itemKey: wbSaved.ItemKey,
		meta:    wbSaved,
		weibo: &weibo.Post{
			Mid: wbRetMid, Text: "转发测试视频",
			Retweeted: &weibo.Post{
				Mid: wbOrigMid,
				Video: &weibo.VideoAsset{
					ObjectID: wbOrigOID, DurationSec: 2, LegacyFallback: true, TVComponentChecked: false,
					Selected: &weibo.VideoStream{Width: 720, Height: 1280, URL: wbSrv.URL + "/wb720.mp4"},
				},
			},
		},
	}); err != nil || verified {
		t.Fatalf("expected Weibo retweet LegacyFallback to return verified=false, got verified=%v err=%v", verified, err)
	}
	if _, _, _, verified, err := b.executeMatchedQualityRecheckItem(ctx, site.X, CacheQueueOriginDelayedRecheck, qualityRecheckMatchedItem{
		itemKey: xSaved.ItemKey,
		meta:    xSaved,
		xPost:   &x.Post{ID: xPostID, IsPreviewDisplay: true},
	}); err != nil || verified {
		t.Fatalf("expected X IsPreviewDisplay to return verified=false, got verified=%v err=%v", verified, err)
	}
	if _, _, _, verified, err := b.executeMatchedQualityRecheckItem(ctx, site.Bilibili, CacheQueueOriginDelayedRecheck, qualityRecheckMatchedItem{
		itemKey: biliDynSaved.ItemKey,
		meta:    biliDynSaved,
		biliDyn: &bilibili.DynamicItem{ID: biliDynID, Degraded: true},
	}); err != nil || verified {
		t.Fatalf("expected Bilibili Degraded dynamic to return verified=false, got verified=%v err=%v", verified, err)
	}

	// E2E queue execution across all 3 sites: Tier 1 skips degraded/preview/legacy items,
	// falls back to Tier 2 detail endpoints, upgrades Weibo retweeted video to 1080p, and stamps all 3!
	b.queue.Start(ctx)
	started := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now())
	if len(started) != 3 {
		t.Fatalf("expected 3 delayed quality_recheck queues (weibo + x + bilibili), got %v", started)
	}
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		clock.Advance(5 * time.Second)
		allDone := true
		for _, qt := range b.ListCacheQueue() {
			if isQualityRecheckTask(qt) && qt.Status != CacheQueueCompleted {
				allDone = false
				break
			}
		}
		if allDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	for _, qt := range b.ListCacheQueue() {
		if isQualityRecheckTask(qt) && qt.Status != CacheQueueCompleted {
			t.Fatalf("queue %s (%s) did not complete: status=%s stop=%q", qt.ID, qt.Site, qt.Status, qt.StopReason)
		}
	}

	// Assert Weibo fell back from mymblog -> statuses/show + /tv/api/component and upgraded 720 -> 1080!
	if wbMymblogHits.Load() != 1 || wbShowHits.Load() != 1 || wbTVCompHits.Load() < 1 {
		t.Fatalf("Weibo retweet fallback hits: mymblog=%d show=%d tvComp=%d, want 1/1/>=1",
			wbMymblogHits.Load(), wbShowHits.Load(), wbTVCompHits.Load())
	}
	gotWB, _, _ := b.lib.GetItem(wbSaved.ItemKey)
	if gotWB.DouyinVideo == nil || gotWB.DouyinVideo.Width != 1080 || gotWB.QualityRecheckedAt == "" {
		t.Fatalf("Weibo retweeted video did not upgrade via Tier 2 fallback: video=%+v stamped=%q", gotWB.DouyinVideo, gotWB.QualityRecheckedAt)
	}

	// Assert X fell back from UserTweets (TweetPreviewDisplay) -> TweetDetail, upgraded 720 -> 1080, and stamped QualityRecheckedAt!
	if xTweetsHits.Load() != 1 || xDetailHits.Load() != 1 {
		t.Fatalf("X preview fallback hits: UserTweets=%d TweetDetail=%d, want 1/1", xTweetsHits.Load(), xDetailHits.Load())
	}
	gotX, _, _ := b.lib.GetItem(xSaved.ItemKey)
	if gotX.DouyinVideo == nil || gotX.DouyinVideo.Width != 1080 || gotX.QualityRecheckedAt == "" {
		t.Fatalf("X post did not upgrade via Tier 2 TweetDetail fallback: video=%+v stamped=%q", gotX.DouyinVideo, gotX.QualityRecheckedAt)
	}

	// Assert Bilibili dynamic fell back from UserDynamics (Degraded) -> DynamicDetail and stamped QualityRecheckedAt!
	if biliSpaceHits.Load() != 1 || biliDetHits.Load() != 1 {
		t.Fatalf("Bilibili degraded dynamic fallback hits: feed/space=%d detail=%d, want 1/1", biliSpaceHits.Load(), biliDetHits.Load())
	}
	gotBiliDyn, _, _ := b.lib.GetItem(biliDynSaved.ItemKey)
	if gotBiliDyn.QualityRecheckedAt == "" {
		t.Fatal("Bilibili dynamic missing QualityRecheckedAt after Tier 2 DynamicDetail fallback")
	}
}

func TestDelayedQualityRecheckSettingDisabledPersistsAcrossRestartAndPauseForSite(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(pubAt.Add(48 * time.Hour))
	loc := testLocations(t)

	dySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/aweme/v1/web/user/profile/self/" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"status_code":0,"user":{"uid":"9701","sec_uid":"MS4wLjABAAAA_SYNTH_SETDIS","nickname":"测试"}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer dySrv.Close()

	newOpts := func() Options {
		return Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
			CacheQueueClock:  clock,
			CacheQueueRand:   func(int) int { return 0 },
			CacheQueuePacing: &CacheQueuePacing{
				StartupMinDelay: 10 * time.Minute, StartupMaxDelay: 10 * time.Minute,
				ItemMinDelay: 10 * time.Minute, ItemMaxDelay: 10 * time.Minute,
			},
			DouyinOpts: douyin.ClientOptions{
				Endpoints: douyin.Endpoints{
					ProfileSelf:  dySrv.URL + "/aweme/v1/web/user/profile/self/",
					ProfileOther: dySrv.URL + "/aweme/v1/web/user/profile/other/",
					AwemeDetail:  dySrv.URL + "/aweme/v1/web/aweme/detail/",
					AwemePost:    dySrv.URL + "/aweme/v1/web/aweme/post/",
					PlayOriginal: dySrv.URL + "/aweme/v1/play/",
				},
				MinInterval:    -1,
				JitterMax:      -1,
				AllowLocalhost: true,
			},
		}
	}

	b1, err := NewBackend(newOpts())
	if err != nil {
		t.Fatal(err)
	}
	ctx1 := context.Background()
	if _, err := b1.LoginWithCookie(ctx1, "douyin", "sessionid=synth_sd; ttwid=t1; msToken=m1", ""); err != nil {
		_ = b1.Close()
		t.Fatal(err)
	}

	// Enqueue 1 delayed_recheck task AND 1 separate stock_recheck task (different queue entries via EnqueueQualityRecheckKeys + manual batch).
	delayedTask, err := b1.EnqueueQualityRecheckKeys(site.Douyin, []string{"douyin:video:7630000000000009701"}, CacheQueueOriginDelayedRecheck)
	if err != nil {
		_ = b1.Close()
		t.Fatal(err)
	}
	// Add a normal user cache queue task on the same site and move delayed_recheck to index 0
	// so Start() visits the setting_disabled entry BEFORE otherTask.
	otherTask, err := b1.EnqueueCacheQueue(ctx1, CacheQueueRequest{
		Site:     "douyin",
		List:     "works",
		User:     "MS4wLjABAAAA_SYNTH_SETDIS",
		UserName: "测试",
		Origin:   "user",
	})
	if err != nil {
		_ = b1.Close()
		t.Fatal(err)
	}
	if _, err := b1.MoveCacheQueue(delayedTask.ID, "top"); err != nil {
		_ = b1.Close()
		t.Fatal(err)
	}

	// Turn off DelayedQualityRecheck -> delayed_recheck pauses with PauseReason="setting_disabled".
	cfg := b1.GetSettings()
	cfg.DelayedQualityRecheck = false
	if _, err := b1.UpdateSettings(cfg); err != nil {
		_ = b1.Close()
		t.Fatal(err)
	}

	// pauseForSite("auth_required") MUST preserve PauseReason="setting_disabled" instead of overwriting it!
	b1.queue.pauseForSite(site.Douyin, "auth_required", "登录已失效")
	for _, qt := range b1.ListCacheQueue() {
		if qt.ID == delayedTask.ID {
			if qt.Status != CacheQueuePaused || qt.PauseReason != "setting_disabled" {
				_ = b1.Close()
				t.Fatalf("pauseForSite overwrote setting_disabled: status=%s reason=%q", qt.Status, qt.PauseReason)
			}
		}
	}
	// Restore otherTask to queued (simulating re-login before restart), then close & restart!
	b1.queue.resumeAuthPausedForSite(site.Douyin)
	_ = b1.Close()

	b2, err := NewBackend(newOpts())
	if err != nil {
		t.Fatal(err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer func() {
		cancel2()
		_ = b2.Close()
	}()
	b2.queue.Start(ctx2)

	var gotDelayed, gotOther CacheQueueTask
	for _, qt := range b2.ListCacheQueue() {
		if qt.ID == delayedTask.ID {
			gotDelayed = qt
		}
		if qt.ID == otherTask.ID {
			gotOther = qt
		}
	}
	if gotDelayed.Status != CacheQueuePaused || gotDelayed.PauseReason != "setting_disabled" {
		t.Fatalf("after restart, delayed_recheck lost setting_disabled pause: status=%s reason=%q", gotDelayed.Status, gotDelayed.PauseReason)
	}
	if gotOther.Status != CacheQueueWaiting {
		t.Fatalf("setting_disabled delayed_recheck must NOT occupy assignedActive; expected other task waiting, got status=%s", gotOther.Status)
	}
}

func TestDelayedQualityRecheckWeiboStandaloneVideoConflictHasFingerprint(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(pubAt.Add(48 * time.Hour))
	mp4Bytes := synthDouyinMP4WithDims(t, 720, 1280, 0)
	hMP4 := sha256.Sum256(mp4Bytes)
	hHex := hex.EncodeToString(hMP4[:])

	const (
		rawOID = "1034_5099000000000099"
		apiOID = "1034:5099000000000099"
	)

	var wbSrv *httptest.Server
	wbSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"screen_name":"合成测试号"}}`)
		case "/ajax/profile/info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"ok":1,"data":{"user":{"idstr":"5100009801","screen_name":"合成测试号"}}}`)
		case "/tv/api/component":
			w.Header().Set("Content-Type", "application/json")
			// Standalone video (mid == "") whose duration changed from 2s -> 60s (triggers durationDiffExceeds conflict).
			_, _ = fmt.Fprintf(w, `{"code":"100000","data":{"Component_Play_Playinfo":{"mid":"","title":"独立合成微博视频","author":"合成作者","author_id":"5100009801","duration":60,"urls":{"高清 1080P":%q}}}}`,
				wbSrv.URL+"/alone1080.mp4")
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
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo: wbSrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo: wbSrv.URL + "/ajax/profile/info",
				TVComponent: wbSrv.URL + "/tv/api/component",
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
	if _, err := b.LoginWithCookie(ctx, "weibo", synthWeiboCookie(), ""); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(b.GetSettings().CacheDir, "weibo", "5100009801", "videos", rawOID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "video.mp4"), mp4Bytes, 0o600); err != nil {
		t.Fatal(err)
	}
	saved, err := b.lib.SaveItem(dir, library.ItemMetadata{
		Version: 1, ID: "video:" + rawOID, Site: "weibo", Kind: "video", Status: "complete",
		Title: "独立合成微博视频", Duration: 2, PubTs: pubAt.Unix(),
		CachedAt:    pubAt.Add(time.Hour).Format(time.RFC3339),
		Author:      library.ItemAuthor{Site: "weibo", UID: "5100009801", Name: "合成作者"},
		AssetIDs:    []string{apiOID},
		DouyinVideo: &library.DouyinVideoInfo{MediaID: apiOID, File: "video.mp4", Width: 720, Height: 1280},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: hHex, Width: 720, Height: 1280, Duration: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}

	_, _, conflictRec, err := b.executeOneQualityRecheckItem(ctx, site.Weibo, CacheQueueOriginDelayedRecheck, saved)
	if err != nil {
		t.Fatalf("executeOneQualityRecheckItem(weibo standalone video): %v", err)
	}
	if conflictRec == nil {
		t.Fatal("expected duration-change conflict for standalone Weibo video")
	}
	if conflictRec.ReasonKind != ConflictReasonMedia {
		t.Fatalf("ReasonKind = %q, want %q", conflictRec.ReasonKind, ConflictReasonMedia)
	}
	if strings.TrimSpace(conflictRec.RemoteFingerprint) == "" {
		t.Fatalf("standalone Weibo video conflict MUST populate RemoteFingerprint, got %+v", *conflictRec)
	}
}

// TestScheduleDueDelayedQualityRechecksPreFilterParityWithFullScan proves that
// ListDelayedQualityRecheckCandidatesBySite produces the exact same due item
// set as scanning every item via ListItemsMetaOnlyBySite across all four sites
// (under both allowDouyinOriginal=true and allowDouyinOriginal=false) while
// pruning ineligible stock rows in SQL before JSON deserialization.
func TestScheduleDueDelayedQualityRechecksPreFilterParityWithFullScan(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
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

	cacheDir := b.GetSettings().CacheDir
	save := func(subPath string, meta library.ItemMetadata) {
		t.Helper()
		dir := filepath.Join(cacheDir, filepath.FromSlash(subPath))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, mf := range meta.Media {
			full := filepath.Join(dir, filepath.FromSlash(mf.Path))
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(full, []byte("synth-"+meta.ID), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := b.lib.SaveItem(dir, meta); err != nil {
			t.Fatalf("SaveItem(%s): %v", meta.ID, err)
		}
	}

	// Bilibili: 1 due video, 1 due dynamic, 1 already-stamped, 1 old stock, 1 too-recent, 1 live, 1 archived.
	save("bilibili/2001/videos/BV1par0000001", library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1par0000001", Status: "complete",
		PubTs: now.Add(-80 * time.Hour).Unix(), CachedAt: now.Add(-78 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "bilibili", Mid: 2001, Name: "UP"},
		Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	save("bilibili/2001/dynamics/8100000001", library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "8100000001", Status: "complete",
		PubTs: now.Add(-30 * time.Hour).Unix(), CachedAt: now.Add(-28 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "bilibili", Mid: 2001, Name: "UP"},
		Media:  []library.MediaFile{{Role: "image", Path: "01.jpg"}},
	})
	save("bilibili/2001/videos/BV1par0000002", library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1par0000002", Status: "complete",
		PubTs: now.Add(-80 * time.Hour).Unix(), CachedAt: now.Add(-78 * time.Hour).Format(time.RFC3339),
		QualityRecheckedAt: now.Add(-1 * time.Hour).Format(time.RFC3339),
		Author:             library.ItemAuthor{Site: "bilibili", Mid: 2001, Name: "UP"},
		Media:              []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	save("bilibili/2001/videos/BV1par0000003", library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1par0000003", Status: "complete",
		PubTs: now.Add(-20 * 24 * time.Hour).Unix(), CachedAt: now.Add(-5 * 24 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "bilibili", Mid: 2001, Name: "UP"},
		Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
	})
	save("bilibili/2001/videos/BV1par0000004", library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1par0000004", Status: "complete",
		PubTs: now.Add(-10 * time.Hour).Unix(), CachedAt: now.Add(-9 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "bilibili", Mid: 2001, Name: "UP"},
		Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
	})

	// Douyin: 1 delayed due, 1 retryable 403 due, 1 retryable 404 still in 7d backoff, 1 permanent preflight_not_better, 1 old stock.
	save("douyin/secP/works/7600000000000001", library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7600000000000001", Status: "complete",
		PubTs: now.Add(-36 * time.Hour).Unix(), CachedAt: now.Add(-35 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "douyin", UID: "secP", Name: "D"},
		Media:  []library.MediaFile{{Role: "video", Path: "video.mp4"}},
	})
	save("douyin/secP/works/7600000000000002", library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7600000000000002", Status: "complete",
		PubTs: now.Add(-30 * 24 * time.Hour).Unix(), CachedAt: now.Add(-15 * 24 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "douyin", UID: "secP", Name: "D"},
		DouyinVideo: &library.DouyinVideoInfo{
			OriginalState: "unavailable", OriginalStateReason: library.DouyinOriginalReasonHTTP403,
			OriginalStateAt: now.Add(-8 * 24 * time.Hour).Format(time.RFC3339), OriginalRetryCount: 1,
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4"}},
	})
	save("douyin/secP/works/7600000000000003", library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7600000000000003", Status: "complete",
		PubTs: now.Add(-30 * 24 * time.Hour).Unix(), CachedAt: now.Add(-15 * 24 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "douyin", UID: "secP", Name: "D"},
		DouyinVideo: &library.DouyinVideoInfo{
			OriginalState: "unavailable", OriginalStateReason: library.DouyinOriginalReasonHTTP404,
			OriginalStateAt: now.Add(-2 * 24 * time.Hour).Format(time.RFC3339), OriginalRetryCount: 1,
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4"}},
	})
	save("douyin/secP/works/7600000000000004", library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7600000000000004", Status: "complete",
		PubTs: now.Add(-30 * 24 * time.Hour).Unix(), CachedAt: now.Add(-15 * 24 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "douyin", UID: "secP", Name: "D"},
		DouyinVideo: &library.DouyinVideoInfo{
			OriginalState: "unavailable", OriginalStateReason: library.DouyinOriginalReasonPreflightNotBetter,
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4"}},
	})
	save("douyin/secP/works/7600000000000005", library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7600000000000005", Status: "complete",
		PubTs: now.Add(-60 * 24 * time.Hour).Unix(), CachedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "douyin", UID: "secP", Name: "D"},
		Media:  []library.MediaFile{{Role: "video", Path: "video.mp4"}},
	})

	// Weibo: 1 delayed due, 1 fetch_failed retry due, 1 verified_ceiling, 2 old stock.
	save("weibo/520001/posts/5100000000000001", library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5100000000000001", Status: "complete",
		PubTs: now.Add(-36 * time.Hour).Unix(), CachedAt: now.Add(-35 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "weibo", UID: "520001", Name: "W"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	save("weibo/520001/posts/5100000000000002", library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5100000000000002", Status: "complete",
		PubTs: now.Add(-60 * 24 * time.Hour).Unix(), CachedAt: now.Add(-20 * 24 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "weibo", UID: "520001", Name: "W"},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "image", Image: "images/01.jpg",
			CheckedWidth: 2048, CheckedHeight: 1536,
			CheckedReason: library.WeiboCheckedReasonFetchFailed,
			CheckedAt:     now.Add(-9 * 24 * time.Hour).Format(time.RFC3339), CheckedRetryCount: 1,
		}},
		Media: []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	save("weibo/520001/posts/5100000000000003", library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5100000000000003", Status: "complete",
		PubTs: now.Add(-60 * 24 * time.Hour).Unix(), CachedAt: now.Add(-20 * 24 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "weibo", UID: "520001", Name: "W"},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "image", Image: "images/01.jpg",
			CheckedWidth: 2048, CheckedHeight: 1536,
			CheckedReason: library.WeiboCheckedReasonVerifiedCeiling,
		}},
		Media: []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	save("weibo/520001/posts/5100000000000004", library.ItemMetadata{
		Version: 1, Site: "weibo", Kind: "dynamic", ID: "5100000000000004", Status: "complete",
		PubTs: now.Add(-90 * 24 * time.Hour).Unix(), CachedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "weibo", UID: "520001", Name: "W"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})

	// X: 1 delayed due, 1 old stock, 1 pure-text (returned by SQL superset, filtered out by Go itemHasQualityMedia).
	save("x/920001/posts/1900000000000000001", library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "1900000000000000001", Status: "complete",
		PubTs: now.Add(-36 * time.Hour).Unix(), CachedAt: now.Add(-35 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "x", UID: "920001", Name: "X"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	save("x/920001/posts/1900000000000000002", library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "1900000000000000002", Status: "complete",
		PubTs: now.Add(-60 * 24 * time.Hour).Unix(), CachedAt: now.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		Author: library.ItemAuthor{Site: "x", UID: "920001", Name: "X"},
		Media:  []library.MediaFile{{Role: "image", Path: "images/01.jpg"}},
	})
	save("x/920001/posts/1900000000000000003", library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "1900000000000000003", Status: "complete",
		PubTs: now.Add(-36 * time.Hour).Unix(), CachedAt: now.Add(-35 * time.Hour).Format(time.RFC3339),
		Text:   "纯文字无媒体",
		Author: library.ItemAuthor{Site: "x", UID: "920001", Name: "X"},
	})

	collectDue := func(items []library.ItemMetadata, allowDouyinOriginal bool) []string {
		var keys []string
		for _, meta := range items {
			if itemDelayedQualityRecheckDue(meta, now) || itemNeedsDouyinOrWeiboRecheckRetry(meta, now, allowDouyinOriginal) {
				keys = append(keys, meta.ItemKey)
			}
		}
		sort.Strings(keys)
		return keys
	}

	for _, allowDouyinOriginal := range []bool{true, false} {
		for _, sid := range []site.ID{site.Bilibili, site.Douyin, site.Weibo, site.X} {
			allItems, err := b.lib.ListItemsMetaOnlyBySite(string(sid))
			if err != nil {
				t.Fatalf("ListItemsMetaOnlyBySite(%s): %v", sid, err)
			}
			includeRetries := sid == site.Weibo || (sid == site.Douyin && allowDouyinOriginal)
			candItems, err := b.lib.ListDelayedQualityRecheckCandidatesBySite(library.DelayedQualityRecheckFilter{
				Site:                   string(sid),
				Now:                    now,
				MaxCacheDelay:          delayedQualityCacheWindow,
				MinPublishAge:          delayedQualityWaitDefault,
				IncludeRetryCandidates: includeRetries,
			})
			if err != nil {
				t.Fatalf("ListDelayedQualityRecheckCandidatesBySite(%s): %v", sid, err)
			}
			if len(candItems) >= len(allItems) {
				t.Fatalf("site=%s allowDouyinOriginal=%v: pre-filter returned %d/%d rows, expected strict reduction", sid, allowDouyinOriginal, len(candItems), len(allItems))
			}
			wantDue := collectDue(allItems, allowDouyinOriginal)
			gotDue := collectDue(candItems, allowDouyinOriginal)
			if !slices.Equal(gotDue, wantDue) {
				t.Fatalf("site=%s allowDouyinOriginal=%v: pre-filter due=%v, full-scan due=%v", sid, allowDouyinOriginal, gotDue, wantDue)
			}
			if len(gotDue) == 0 {
				t.Fatalf("site=%s allowDouyinOriginal=%v: expected at least 1 due item in parity fixture", sid, allowDouyinOriginal)
			}
		}
	}
}
