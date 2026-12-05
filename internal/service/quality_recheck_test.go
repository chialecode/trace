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
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
	"github.com/chialecode/trace/internal/storage"
	"github.com/chialecode/trace/internal/subscription"
)

func TestDelayedQualityRecheckWindowEligibilityAndFullCacheCoordination(t *testing.T) {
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

	// Verify self-heal.json marker and counts.
	marker, ok := b1.selfHeal.marker(selfHealMarkerStockQualityRecheckSeedV1)
	if !ok {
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
