package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/storage"
)

func TestDouyinOriginalRetryBackoffPreflightAndCapInService(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	t0 := pubAt.Add(10 * 24 * time.Hour) // Well after #297 delayed window; item also already has QualityRecheckedAt.
	clock := newFakeQueueClock(t0)

	mp4_1080 := synthDouyinMP4WithDims(t, 1080, 1920, 0)
	h1080 := sha256.Sum256(mp4_1080)
	h1080Hex := hex.EncodeToString(h1080[:])
	mp4_4k := synthDouyinMP4WithDims(t, 2160, 3840, 0)

	const (
		secUID     = "MS4wLjABAAAA_SYNTH_299_SVC_DY"
		idRetry403 = "7699100000000001"
		idPermPre  = "7699100000000002"
		idCap3     = "7699100000000003"
	)

	var detailHits atomic.Int32
	var origHits atomic.Int32
	var dySrv *httptest.Server
	dySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status_code":0,"user":{"uid":"29901","sec_uid":"` + secUID + `","nickname":"合成测试"}}`))
		case "/aweme/v1/web/aweme/detail/":
			detailHits.Add(1)
			awemeID := r.URL.Query().Get("aweme_id")
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": %q,
					"desc": "抖音原画重试测试",
					"create_time": %d,
					"author": {"sec_uid": %q, "nickname": "合成作者"},
					"video": {
						"duration": 2000,
						"play_addr": {"uri": "vid_%s", "width": 1080, "height": 1920, "url_list": [%q]},
						"bit_rate": [{
							"gear_name": "normal_1080_0",
							"quality_type": 10,
							"FPS": 30,
							"bit_rate": 2500000,
							"play_addr": {"uri": "vid_%s", "width": 1080, "height": 1920, "data_size": %d, "url_list": [%q]}
						}]
					}
				}
			}`, awemeID, pubAt.Unix(), secUID, awemeID, dySrv.URL+"/cdn/1080.mp4", awemeID, len(mp4_1080), dySrv.URL+"/cdn/1080.mp4")
		case "/aweme/v1/play/":
			origHits.Add(1)
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "orig4k.mp4", time.Time{}, bytes.NewReader(mp4_4k))
		case "/cdn/1080.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "1080.mp4", time.Time{}, bytes.NewReader(mp4_1080))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer dySrv.Close()

	fastPacing := CacheQueuePacing{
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
	if _, err := b.LoginWithCookie(ctx, "douyin", "sessionid=synth_299; ttwid=t299; msToken=m299", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.VideoQuality = "best"
	curSet.Download.VideoQuality = "best"
	curSet.Download.SaveCover = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	seedDY := func(rawID, reason, at string, retryCount int) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(b.GetSettings().CacheDir, "douyin", site.DouyinAuthorDir(secUID), "works", rawID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "video.mp4"), mp4_1080, 0o600); err != nil {
			t.Fatal(err)
		}
		saved, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version:              1,
			ID:                   "video:" + rawID,
			Site:                 "douyin",
			Kind:                 "video",
			Status:               "complete",
			Title:                "抖音原画重试测试",
			Desc:                 "抖音原画重试测试",
			Duration:             2,
			DirectCached:         true,
			PubTs:                pubAt.Unix(),
			CachedAt:             pubAt.Add(5 * 24 * time.Hour).Format(time.RFC3339),
			QualityRecheckedAt:   pubAt.Add(6 * 24 * time.Hour).Format(time.RFC3339),
			CacheStandardVersion: library.DouyinCacheStandardVersion,
			Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
			AssetIDs:             []string{"vid_" + rawID},
			DouyinVideo: &library.DouyinVideoInfo{
				MediaID:             "vid_" + rawID,
				File:                "video.mp4",
				Gear:                "normal_1080_0",
				QualityName:         "1080P",
				Width:               1080,
				Height:              1920,
				FPS:                 30,
				Bitrate:             2500000,
				OriginalState:       "unavailable",
				OriginalStateReason: reason,
				OriginalStateAt:     at,
				OriginalRetryCount:  retryCount,
			},
			Media: []library.MediaFile{{
				Role: "video", Path: "video.mp4", Bytes: int64(len(mp4_1080)),
				SHA256: h1080Hex, Width: 1080, Height: 1920, Duration: 2,
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		return saved
	}

	atStr := t0.Format(time.RFC3339)
	meta403 := seedDY(idRetry403, library.DouyinOriginalReasonHTTP403, atStr, 1)
	_ = seedDY(idPermPre, library.DouyinOriginalReasonPreflightNotBetter, atStr, 0)
	_ = seedDY(idCap3, library.DouyinOriginalReasonHTTP403, atStr, library.RecheckRetryMaxCount)

	// Before 7d backoff (t0 + 3d): nothing is due!
	clock.Advance(3 * 24 * time.Hour)
	if started := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now()); len(started) != 0 {
		t.Fatalf("expected 0 tasks before 7d backoff, got %v", started)
	}

	// After 7d backoff (t0 + 8d): ONLY idRetry403 is due (NOT preflight_not_better, NOT cap=3)!
	clock.Advance(5 * 24 * time.Hour)
	// First verify site backoff pauses the queue with 0 site requests!
	b.subs.RecordSiteAutomaticStop(string(site.Douyin), site.ErrKindRiskControl)
	b.queue.Start(ctx)
	started := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now())
	if len(started) != 1 {
		t.Fatalf("expected 1 quality_recheck task for due Douyin 403 retry, got %v", started)
	}
	waitUntil := time.Now().Add(5 * time.Second)
	backoffSeen := false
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
	if !backoffSeen || detailHits.Load() != 0 || origHits.Load() != 0 {
		t.Fatalf("expected waiting_backoff with 0 requests, backoffSeen=%v detailHits=%d origHits=%d",
			backoffSeen, detailHits.Load(), origHits.Load())
	}

	// Clear backoff -> queue runs via source="queue", consumes Douyin hourly quota, and upgrades ONLY idRetry403 to 4K original!
	usedBefore, _, _ := b.subs.SiteQuotaUsage(string(site.Douyin))
	b.subs.ClearSiteBackoff(string(site.Douyin))

	deadline := time.Now().Add(15 * time.Second)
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

	usedAfter, _, _ := b.subs.SiteQuotaUsage(string(site.Douyin))
	if usedAfter <= usedBefore {
		t.Fatalf("expected Douyin automatic quota usage to increase: before=%d after=%d", usedBefore, usedAfter)
	}
	if detailHits.Load() != 1 || origHits.Load() < 1 {
		t.Fatalf("expected exactly 1 detail hit (only idRetry403) and >=1 orig hit, got detail=%d orig=%d", detailHits.Load(), origHits.Load())
	}

	after403, ok, err := b.lib.GetItem(meta403.ItemKey)
	if err != nil || !ok || after403.DouyinVideo == nil {
		t.Fatalf("GetItem after upgrade: ok=%v err=%v", ok, err)
	}
	if after403.DouyinVideo.Gear != "original" ||
		after403.DouyinVideo.Width != 2160 || after403.DouyinVideo.Height != 3840 ||
		after403.DouyinVideo.OriginalState != "" ||
		after403.DouyinVideo.OriginalStateReason != "" ||
		after403.DouyinVideo.OriginalStateAt != "" ||
		after403.DouyinVideo.OriginalRetryCount != 0 {
		t.Fatalf("expected 4K original with cleared OriginalState*, got %+v", after403.DouyinVideo)
	}

	// Even +365d later: preflight_not_better and cap=3 MUST NEVER schedule!
	clock.Advance(365 * 24 * time.Hour)
	if again := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now()); len(again) != 0 {
		t.Fatalf("expected 0 tasks after upgrade/permanent/cap, got %v", again)
	}
}

func TestWeiboCheckedRetryBackoffVerifiedCeilingAndCapInService(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	t0 := pubAt.Add(10 * 24 * time.Hour)
	clock := newFakeQueueClock(t0)

	jpg720 := synthJPEGBytes(t, 720, 1280)
	h720 := sha256.Sum256(jpg720)
	h720Hex := hex.EncodeToString(h720[:])
	jpg1080 := synthJPEGBytes(t, 1080, 1920)

	const (
		uid          = "1000299010"
		midRetryImg  = "5099299010000001"
		midVerified  = "5099299010000002"
		midCapImg    = "5099299010000003"
		midNoOpRetry = "5099299010000004"
	)

	mRetryImg, _ := weibo.MidToMblogID(midRetryImg)
	mNoOpRetry, _ := weibo.MidToMblogID(midNoOpRetry)

	var showHits atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"screen_name":"合成微博"}}`))
		case "/ajax/profile/info":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"user":{"idstr":"` + uid + `","screen_name":"合成微博","statuses_count":10}}}`))
		case "/ajax/statuses/show":
			showHits.Add(1)
			id := r.URL.Query().Get("id")
			switch id {
			case midRetryImg, mRetryImg:
				_, _ = w.Write([]byte(`{
					"ok": 1, "idstr": "` + midRetryImg + `", "mblogid": "` + mRetryImg + `",
					"text_raw": "微博抓取失败退避升级图", "user": {"idstr": "` + uid + `", "screen_name": "合成微博"},
					"pic_ids": ["wb299_retry_01"],
					"pic_infos": {
						"wb299_retry_01": {
							"pic_id": "wb299_retry_01", "type": "pic",
							"largest": {"url": "https://wx1.sinaimg.cn/large/wb299_retry_01.jpg", "width": 1080, "height": 1920}
						}
					}
				}`))
			case midNoOpRetry, mNoOpRetry:
				// Remote returns 404/unavailable -> recordRecheckRetryNoOpOutcome must bump retryCount so it hits cap and never loops!
				w.WriteHeader(http.StatusNotFound)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()

	mediaRT := serviceRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == "/large/wb299_retry_01.jpg" {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(jpg1080)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(bytes.NewReader(jpg1080)),
			}, nil
		}
		return &http.Response{
			StatusCode: http.StatusNotFound,
			Header:     http.Header{"Content-Type": []string{"text/plain"}},
			Body:       io.NopCloser(strings.NewReader("404")),
		}, nil
	})

	fastPacing := CacheQueuePacing{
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
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	b.dl.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper { return mediaRT })
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	b.queue.Start(ctx)
	if _, err := b.LoginWithCookie(ctx, "weibo", "SUB=synth_wb_299; SUBP=synth_subp", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.WeiboRemoveWatermark = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	seedWB := func(mid, picID, title, reason, at string, retryCount int) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(b.GetSettings().CacheDir, "weibo", uid, "posts", mid)
		if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "images", "01.jpg"), jpg720, 0o600); err != nil {
			t.Fatal(err)
		}
		saved, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version:              1,
			ID:                   "dynamic:" + mid,
			Site:                 "weibo",
			Kind:                 "dynamic",
			Status:               "complete",
			Title:                title,
			Text:                 title,
			PubTs:                pubAt.Unix(),
			CachedAt:             pubAt.Add(5 * 24 * time.Hour).Format(time.RFC3339),
			QualityRecheckedAt:   pubAt.Add(6 * 24 * time.Hour).Format(time.RFC3339),
			CacheStandardVersion: library.WeiboCacheStandardVersion,
			WeiboNoWMState:       library.WeiboNoWMStateChecked,
			Author:               library.ItemAuthor{Site: "weibo", UID: uid, Name: "合成微博"},
			AssetIDs:             []string{picID},
			NotePages: []library.NotePageRecord{{
				Index:             1,
				Kind:              "image",
				MediaID:           picID,
				Image:             "images/01.jpg",
				Width:             720,
				Height:            1280,
				CheckedWidth:      1080,
				CheckedHeight:     1920,
				CheckedReason:     reason,
				CheckedAt:         at,
				CheckedRetryCount: retryCount,
			}},
			Media: []library.MediaFile{{
				Role: "image", Path: "images/01.jpg", Bytes: int64(len(jpg720)),
				SHA256: h720Hex, Width: 720, Height: 1280,
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		return saved
	}

	atStr := t0.Format(time.RFC3339)
	metaRetry := seedWB(midRetryImg, "wb299_retry_01", "微博抓取失败退避升级图", library.WeiboCheckedReasonFetchFailed, atStr, 1)
	_ = seedWB(midVerified, "wb299_ver_01", "微博已证实上限图", library.WeiboCheckedReasonVerifiedCeiling, atStr, 0)
	_ = seedWB(midCapImg, "wb299_cap_01", "微博已达次数上限图", library.WeiboCheckedReasonFetchFailed, atStr, library.RecheckRetryMaxCount)
	metaNoOp := seedWB(midNoOpRetry, "wb299_noop_01", "微博远端404防循环图", library.WeiboCheckedReasonFetchFailed, atStr, 2)

	// Before 7d -> 0 tasks.
	clock.Advance(6 * 24 * time.Hour)
	if started := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now()); len(started) != 0 {
		t.Fatalf("expected 0 Weibo tasks before 7d backoff, got %v", started)
	}

	// Advance to +31d so both midRetryImg (retryCount=1, 7d) and midNoOpRetry (retryCount=2, 30d) are due;
	// midVerified (verified_ceiling) and midCapImg (retryCount=3) MUST stay skipped!
	clock.Advance(25 * 24 * time.Hour)
	started := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now())
	if len(started) != 1 {
		t.Fatalf("expected 1 Weibo quality_recheck task, got %v", started)
	}

	deadline := time.Now().Add(15 * time.Second)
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

	if showHits.Load() != 2 {
		t.Fatalf("expected exactly 2 statuses/show hits (midRetryImg + midNoOpRetry), got %d", showHits.Load())
	}

	// midRetryImg upgraded to 1080x1920 and cleared Checked*!
	afterRetry, ok, err := b.lib.GetItem(metaRetry.ItemKey)
	if err != nil || !ok || len(afterRetry.NotePages) != 1 {
		t.Fatalf("GetItem midRetryImg: ok=%v err=%v", ok, err)
	}
	pg := afterRetry.NotePages[0]
	if pg.Width != 1080 || pg.Height != 1920 ||
		pg.CheckedWidth != 0 || pg.CheckedHeight != 0 ||
		pg.CheckedReason != "" || pg.CheckedAt != "" || pg.CheckedRetryCount != 0 {
		t.Fatalf("midRetryImg expected upgraded 1080x1920 with cleared Checked*, got %+v", pg)
	}

	// midNoOpRetry hit 404 -> bumped CheckedRetryCount 2 -> 3 (cap reached), local 720x1280 preserved!
	afterNoOp, ok, err := b.lib.GetItem(metaNoOp.ItemKey)
	if err != nil || !ok || len(afterNoOp.NotePages) != 1 {
		t.Fatalf("GetItem midNoOpRetry: ok=%v err=%v", ok, err)
	}
	if afterNoOp.NotePages[0].CheckedRetryCount != library.RecheckRetryMaxCount || afterNoOp.NotePages[0].Width != 720 {
		t.Fatalf("midNoOpRetry expected retryCount=%d and local 720 preserved, got %+v", library.RecheckRetryMaxCount, afterNoOp.NotePages[0])
	}

	// +365d later: NOTHING schedules (0 infinite loop)!
	clock.Advance(365 * 24 * time.Hour)
	if again := b.scheduleDueDelayedQualityRechecks(ctx, clock.Now()); len(again) != 0 {
		t.Fatalf("expected 0 Weibo tasks after convergence/cap, got %v", again)
	}
}

func TestStockSelfHealDouyinWeiboRetryRecheckSeedOnceAndOffline(t *testing.T) {
	t.Parallel()
	pubAt := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	nowStart := pubAt.Add(20 * 24 * time.Hour)
	clock := newFakeQueueClock(nowStart)
	loc := testLocations(t)

	mp4_1080 := synthDouyinMP4WithDims(t, 1080, 1920, 0)
	h1080 := sha256.Sum256(mp4_1080)
	h1080Hex := hex.EncodeToString(h1080[:])
	mp4_720 := synthDouyinMP4WithDims(t, 720, 1280, 0)
	h720 := sha256.Sum256(mp4_720)
	h720Hex := hex.EncodeToString(h720[:])
	mp4_4k := synthDouyinMP4WithDims(t, 2160, 3840, 0)
	jpg720 := synthJPEGBytes(t, 720, 1280)
	hJpg720 := sha256.Sum256(jpg720)
	hJpg720Hex := hex.EncodeToString(hJpg720[:])
	jpg1080 := synthJPEGBytes(t, 1080, 1920)

	if err := os.MkdirAll(loc.DataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(loc.DefaultCacheDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Pre-mark prior self-heal passes so only #299's stock_dy_wb_retry_recheck_seed_v1 runs!
	preSH := selfHealFile{
		Version: selfHealSchemaVersion,
		Markers: map[string]SelfHealMarkerRecord{
			selfHealMarkerSwapV1:                         {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerHashMismatchLocalModifiedV1:    {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerMediaIDOfflineBackfillV2:       {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerBiliVideoTextHistoryBackfillV1: {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerStockQualityRecheckSeedV1:      {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerStockBiliProbedRecheckSeedV1:   {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
			selfHealMarkerVideoQualityMetadataBackfillV1: {CompletedAt: nowStart.Add(-48 * time.Hour).Format(time.RFC3339)},
		},
	}
	if err := storage.WriteJSONAtomic(filepath.Join(loc.DataDir, selfHealFileName), preSH, 0o600); err != nil {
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
	saveStock := func(relDir, relFile string, body []byte, meta library.ItemMetadata) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(loc.DefaultCacheDir, relDir)
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, relFile)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, relFile), body, 0o600); err != nil {
			t.Fatal(err)
		}
		saved, sErr := libStore.SaveItem(dir, meta)
		if sErr != nil {
			t.Fatal(sErr)
		}
		return saved
	}

	const (
		dySecUID = "MS4wLjABAAAA_SYNTH_299_STOCK_DY"
		wbUID    = "1000299099"
		dyVidID  = "7699200000000001"
		dyNoteID = "7699200000000002"
		wbImgID  = "5099299099000001"
		wbVidID  = "5099299099000002"
	)

	// Eligible 1: Legacy Douyin single video (OriginalState="unavailable", OriginalStateReason="").
	saveStock(filepath.Join("douyin", site.DouyinAuthorDir(dySecUID), "works", dyVidID), "video.mp4", mp4_1080, library.ItemMetadata{
		Version: 1, ID: "video:" + dyVidID, Site: "douyin", Kind: "video", Status: "complete",
		Title: "存量未知抖音原画单视频", Desc: "存量未知抖音原画单视频", Duration: 2,
		PubTs: pubAt.Unix(), CachedAt: pubAt.Add(5 * 24 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: dySecUID, Name: "合成抖音"},
		AssetIDs:             []string{"v_stock_dy_1"},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "v_stock_dy_1", File: "video.mp4", Gear: "normal_1080_0", QualityName: "1080P",
			Width: 1080, Height: 1920, FPS: 30, Bitrate: 2500000,
			OriginalState: "unavailable",
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4_1080)), SHA256: h1080Hex, Width: 1080, Height: 1920, Duration: 2}},
	})
	// Eligible 2: Legacy Douyin note video page (VideoInfo.OriginalState="unavailable", reason="").
	saveStock(filepath.Join("douyin", site.DouyinAuthorDir(dySecUID), "works", dyNoteID), filepath.Join("images", "01.mp4"), mp4_1080, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + dyNoteID, Site: "douyin", Kind: "dynamic", Status: "complete",
		Title: "存量未知抖音图文视频", Desc: "存量未知抖音图文视频",
		PubTs: pubAt.Add(time.Minute).Unix(), CachedAt: pubAt.Add(5 * 24 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: dySecUID, Name: "合成抖音"},
		AssetIDs:             []string{"v_stock_dy_note_1"},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", MediaID: "v_stock_dy_note_1", Video: "images/01.mp4", Width: 1080, Height: 1920, Duration: 2,
			VideoInfo: &library.DouyinVideoInfo{
				MediaID: "v_stock_dy_note_1", File: "images/01.mp4", Gear: "normal_1080_0", QualityName: "1080P",
				Width: 1080, Height: 1920, FPS: 30, Bitrate: 2500000,
				OriginalState: "unavailable",
			},
		}},
		Media: []library.MediaFile{{Role: "video", Path: "images/01.mp4", Bytes: int64(len(mp4_1080)), SHA256: h1080Hex, Width: 1080, Height: 1920, Duration: 2}},
	})
	// Eligible 3: Legacy Weibo image (CheckedWidth/Height set, CheckedReason="", CheckedAt="").
	saveStock(filepath.Join("weibo", wbUID, "posts", wbImgID), filepath.Join("images", "01.jpg"), jpg720, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + wbImgID, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "存量未知微博图上限", Text: "存量未知微博图上限",
		PubTs: pubAt.Unix(), CachedAt: pubAt.Add(5 * 24 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		WeiboNoWMState:       library.WeiboNoWMStateChecked,
		Author:               library.ItemAuthor{Site: "weibo", UID: wbUID, Name: "合成微博"},
		AssetIDs:             []string{"wb_stock_img_01"},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "image", MediaID: "wb_stock_img_01", Image: "images/01.jpg",
			Width: 720, Height: 1280, CheckedWidth: 1080, CheckedHeight: 1920,
		}},
		Media: []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(jpg720)), SHA256: hJpg720Hex, Width: 720, Height: 1280}},
	})
	// Eligible 4: Legacy Weibo video (CheckedBitrate set, CheckedReason="", CheckedAt="").
	saveStock(filepath.Join("weibo", wbUID, "posts", wbVidID), "video.mp4", mp4_720, library.ItemMetadata{
		Version: 1, ID: "dynamic:" + wbVidID, Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "存量未知微博视频上限", Text: "存量未知微博视频上限", Duration: 2,
		PubTs: pubAt.Add(time.Minute).Unix(), CachedAt: pubAt.Add(5 * 24 * time.Hour).Format(time.RFC3339),
		CacheStandardVersion: library.WeiboCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "weibo", UID: wbUID, Name: "合成微博"},
		AssetIDs:             []string{"1034:" + wbVidID},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID: "1034:" + wbVidID, File: "video.mp4", Gear: "720P", QualityName: "720P",
			Width: 720, Height: 1280, FPS: 30, Bitrate: 1500000,
			CheckedBitrate: 8000000,
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4_720)), SHA256: h720Hex, Width: 720, Height: 1280, Duration: 2}},
	})

	// Ineligible items that MUST be excluded:
	// - Douyin already preflight_not_better
	saveStock(filepath.Join("douyin", site.DouyinAuthorDir(dySecUID), "works", "7699200000000091"), "video.mp4", mp4_1080, library.ItemMetadata{
		Version: 1, ID: "video:7699200000000091", Site: "douyin", Kind: "video", Status: "complete",
		Title: "已预检永久跳过", PubTs: pubAt.Unix(), CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author: library.ItemAuthor{Site: "douyin", UID: dySecUID, Name: "合成抖音"},
		DouyinVideo: &library.DouyinVideoInfo{
			File: "video.mp4", Width: 1080, Height: 1920,
			OriginalState: "unavailable", OriginalStateReason: library.DouyinOriginalReasonPreflightNotBetter,
			OriginalStateAt: nowStart.Add(-24 * time.Hour).Format(time.RFC3339),
		},
		Media: []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4_1080)), SHA256: h1080Hex}},
	})
	// - Douyin SkipAutoRecheck
	saveStock(filepath.Join("douyin", site.DouyinAuthorDir(dySecUID), "works", "7699200000000092"), "video.mp4", mp4_1080, library.ItemMetadata{
		Version: 1, ID: "video:7699200000000092", Site: "douyin", Kind: "video", Status: "complete",
		Title: "已暂停自动复查", PubTs: pubAt.Unix(), CacheStandardVersion: library.DouyinCacheStandardVersion,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: library.DouyinCacheStandardVersion,
		Author:      library.ItemAuthor{Site: "douyin", UID: dySecUID, Name: "合成抖音"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 1080, Height: 1920, OriginalState: "unavailable"},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4_1080)), SHA256: h1080Hex}},
	})
	// - Douyin ArchivedOf
	saveStock(filepath.Join("douyin", site.DouyinAuthorDir(dySecUID), "works", "7699200000000001__v1-1760000000"), "video.mp4", mp4_1080, library.ItemMetadata{
		Version: 1, ID: "video:7699200000000001__v1-1760000000", Site: "douyin", Kind: "video", Status: "complete",
		Title: "归档快照", PubTs: pubAt.Unix(), ArchivedOf: "douyin:video:" + dyVidID,
		Author:      library.ItemAuthor{Site: "douyin", UID: dySecUID, Name: "合成抖音"},
		DouyinVideo: &library.DouyinVideoInfo{File: "video.mp4", Width: 1080, Height: 1920, OriginalState: "unavailable"},
		Media:       []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4_1080)), SHA256: h1080Hex}},
	})
	// - Weibo verified_ceiling with timestamp
	saveStock(filepath.Join("weibo", wbUID, "posts", "5099299099000091"), filepath.Join("images", "01.jpg"), jpg720, library.ItemMetadata{
		Version: 1, ID: "dynamic:5099299099000091", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "微博已证实永久上限", PubTs: pubAt.Unix(), CacheStandardVersion: library.WeiboCacheStandardVersion,
		Author: library.ItemAuthor{Site: "weibo", UID: wbUID, Name: "合成微博"},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "image", Image: "images/01.jpg", Width: 720, Height: 1280,
			CheckedWidth: 1080, CheckedHeight: 1920,
			CheckedReason: library.WeiboCheckedReasonVerifiedCeiling,
			CheckedAt:     nowStart.Add(-24 * time.Hour).Format(time.RFC3339),
		}},
		Media: []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(jpg720)), SHA256: hJpg720Hex}},
	})
	// - Weibo SkipAutoRecheck
	saveStock(filepath.Join("weibo", wbUID, "posts", "5099299099000092"), filepath.Join("images", "01.jpg"), jpg720, library.ItemMetadata{
		Version: 1, ID: "dynamic:5099299099000092", Site: "weibo", Kind: "dynamic", Status: "complete",
		Title: "微博暂停复查", PubTs: pubAt.Unix(), CacheStandardVersion: library.WeiboCacheStandardVersion,
		SkipAutoRecheck: true, SkipAutoRecheckVersion: library.WeiboCacheStandardVersion,
		Author:    library.ItemAuthor{Site: "weibo", UID: wbUID, Name: "合成微博"},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 720, Height: 1280, CheckedWidth: 1080, CheckedHeight: 1920}},
		Media:     []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(jpg720)), SHA256: hJpg720Hex}},
	})
	_ = db.Close()

	// Step 1: Launch Backend completely offline (NO site endpoints configured -> 0 network requests!).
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
		t.Fatalf("WaitBackgroundSelfHeal b1: %v", err)
	}
	marker, ok := b1.selfHeal.marker(selfHealMarkerStockDyWbRetryRecheckSeedV1)
	if !ok {
		_ = b1.Close()
		t.Fatalf("missing %s marker in self-heal.json", selfHealMarkerStockDyWbRetryRecheckSeedV1)
	}
	if marker.Stats["total"] != 4 || marker.Stats["douyin"] != 2 || marker.Stats["weibo"] != 2 {
		t.Fatalf("unexpected stock_dy_wb_retry_recheck_seed_v1 stats: %+v", marker.Stats)
	}

	rawQueue, err := os.ReadFile(filepath.Join(loc.DataDir, cacheQueueFileName))
	if err != nil {
		t.Fatalf("read cache-queue.json: %v", err)
	}
	var qFile cacheQueueFile
	if err := json.Unmarshal(rawQueue, &qFile); err != nil {
		t.Fatalf("unmarshal cache-queue.json: %v", err)
	}
	dyKeys := map[string]bool{}
	wbKeys := map[string]bool{}
	for _, rec := range qFile.Tasks {
		if !isQualityRecheckRecord(rec) || rec.Origin != CacheQueueOriginStockRecheck {
			continue
		}
		if rec.Site == "douyin" {
			for _, k := range rec.RecheckItemKeys {
				dyKeys[k] = true
			}
		} else if rec.Site == "weibo" {
			for _, k := range rec.RecheckItemKeys {
				wbKeys[k] = true
			}
		}
	}
	if len(dyKeys) != 2 || !dyKeys["douyin:video:"+dyVidID] || !dyKeys["douyin:dynamic:"+dyNoteID] {
		t.Fatalf("unexpected seeded Douyin keys: %+v", dyKeys)
	}
	if len(wbKeys) != 2 || !wbKeys["weibo:dynamic:"+wbImgID] || !wbKeys["weibo:dynamic:"+wbVidID] {
		t.Fatalf("unexpected seeded Weibo keys: %+v", wbKeys)
	}
	_ = b1.Close()

	// Step 2: Restart with loopback servers and execute the seeded stock_recheck tasks!
	var dySrv *httptest.Server
	dySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status_code":0,"user":{"uid":"29902","sec_uid":"` + dySecUID + `","nickname":"合成抖音"}}`))
		case "/aweme/v1/web/aweme/detail/":
			awemeID := r.URL.Query().Get("aweme_id")
			w.Header().Set("Content-Type", "application/json")
			if awemeID == dyVidID {
				_, _ = fmt.Fprintf(w, `{
					"status_code": 0,
					"aweme_detail": {
						"aweme_id": %q, "desc": "存量未知抖音原画单视频", "create_time": %d,
						"author": {"sec_uid": %q, "nickname": "合成抖音"},
						"video": {
							"duration": 2000,
							"play_addr": {"uri": "v_stock_dy_1", "width": 1080, "height": 1920, "url_list": [%q]},
							"bit_rate": [{"gear_name": "normal_1080_0", "quality_type": 10, "FPS": 30, "bit_rate": 2500000, "play_addr": {"uri": "v_stock_dy_1", "width": 1080, "height": 1920, "data_size": %d, "url_list": [%q]}}]
						}
					}
				}`, dyVidID, pubAt.Unix(), dySecUID, dySrv.URL+"/cdn/1080.mp4", len(mp4_1080), dySrv.URL+"/cdn/1080.mp4")
				return
			}
			// dyNoteID: note video whose original preflights as 720p (not better than local 1080p) -> stamps preflight_not_better!
			_, _ = fmt.Fprintf(w, `{
				"status_code": 0,
				"aweme_detail": {
					"aweme_id": %q, "aweme_type": 68, "desc": "存量未知抖音图文视频", "create_time": %d,
					"author": {"sec_uid": %q, "nickname": "合成抖音"},
					"images": [{
						"clip_type": 4,
						"video": {
							"duration": 2000,
							"play_addr": {"uri": "v_stock_dy_note_1", "width": 1080, "height": 1920, "url_list": [%q]},
							"bit_rate": [{"gear_name": "normal_1080_0", "quality_type": 10, "FPS": 30, "bit_rate": 2500000, "play_addr": {"uri": "v_stock_dy_note_1", "width": 1080, "height": 1920, "data_size": %d, "url_list": [%q]}}]
						}
					}]
				}
			}`, dyNoteID, pubAt.Add(time.Minute).Unix(), dySecUID, dySrv.URL+"/cdn/1080.mp4", len(mp4_1080), dySrv.URL+"/cdn/1080.mp4")
		case "/aweme/v1/play/":
			if r.URL.Query().Get("video_id") == "v_stock_dy_note_1" {
				w.Header().Set("Content-Type", "video/mp4")
				http.ServeContent(w, r, "orig720.mp4", time.Time{}, bytes.NewReader(mp4_720))
				return
			}
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "orig4k.mp4", time.Time{}, bytes.NewReader(mp4_4k))
		case "/cdn/1080.mp4":
			w.Header().Set("Content-Type", "video/mp4")
			http.ServeContent(w, r, "1080.mp4", time.Time{}, bytes.NewReader(mp4_1080))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer dySrv.Close()

	mWbImg, _ := weibo.MidToMblogID(wbImgID)
	mWbVid, _ := weibo.MidToMblogID(wbVidID)

	wbAPISrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/setting/getBasicInfo":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"screen_name":"合成微博"}}`))
		case "/ajax/profile/info":
			_, _ = w.Write([]byte(`{"ok":1,"data":{"user":{"idstr":"` + wbUID + `","screen_name":"合成微博","statuses_count":10}}}`))
		case "/ajax/statuses/show":
			switch r.URL.Query().Get("id") {
			case wbImgID, mWbImg:
				_, _ = w.Write([]byte(`{
					"ok": 1, "idstr": "` + wbImgID + `", "mblogid": "` + mWbImg + `",
					"text_raw": "存量未知微博图上限", "user": {"idstr": "` + wbUID + `", "screen_name": "合成微博"},
					"pic_ids": ["wb_stock_img_01"],
					"pic_infos": {"wb_stock_img_01": {"pic_id": "wb_stock_img_01", "type": "pic", "largest": {"url": "https://wx1.sinaimg.cn/large/wb_stock_img_01.jpg", "width": 1080, "height": 1920}}}
				}`))
			case wbVidID, mWbVid:
				_, _ = w.Write([]byte(`{
					"ok": 1, "idstr": "` + wbVidID + `", "mblogid": "` + mWbVid + `",
					"text_raw": "存量未知微博视频上限", "user": {"idstr": "` + wbUID + `", "screen_name": "合成微博"},
					"page_info": {
						"object_type": "video", "object_id": "1034:` + wbVidID + `",
						"media_info": {
							"duration": 2,
							"playback_list": [{
								"meta": {"label": "mp4_720p", "quality_index": 720, "quality_label": "720P"},
								"play_info": {"mime": "video/mp4", "url": "https://f.video.weibocdn.com/wb_stock_vid_01.mp4", "width": 720, "height": 1280, "fps": 30, "bitrate": 8000000}
							}]
						}
					}
				}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer wbAPISrv.Close()

	wbMediaRT := serviceRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.Path {
		case "/large/wb_stock_img_01.jpg":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(jpg1080)),
				Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
				Body:          io.NopCloser(bytes.NewReader(jpg1080)),
			}, nil
		case "/wb_stock_vid_01.mp4":
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: int64(len(mp4_720)),
				Header:        http.Header{"Content-Type": []string{"video/mp4"}},
				Body:          io.NopCloser(bytes.NewReader(mp4_720)),
			}, nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Header: http.Header{"Content-Type": []string{"text/plain"}}, Body: io.NopCloser(strings.NewReader("404"))}, nil
		}
	})

	fastPacing := CacheQueuePacing{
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
	b2, err := NewBackend(Options{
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
		WeiboOpts: weibo.ClientOptions{
			Endpoints: weibo.Endpoints{
				PCBasicInfo:  wbAPISrv.URL + "/ajax/setting/getBasicInfo",
				ProfileInfo:  wbAPISrv.URL + "/ajax/profile/info",
				StatusesShow: wbAPISrv.URL + "/ajax/statuses/show",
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
		_ = b2.Close()
	}()
	b2.dl.SetMediaTransportWrap(func(base http.RoundTripper) http.RoundTripper {
		return serviceRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Host, "sinaimg.cn") || strings.Contains(req.URL.Host, "weibocdn.com") {
				return wbMediaRT.RoundTrip(req)
			}
			return base.RoundTrip(req)
		})
	})
	if err := b2.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b2.LoginWithCookie(ctx, "douyin", "sessionid=s299; ttwid=t299; msToken=m299", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := b2.LoginWithCookie(ctx, "weibo", "SUB=wb299; SUBP=wb299p", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b2.GetSettings()
	curSet.VideoQuality = "best"
	curSet.Download.VideoQuality = "best"
	curSet.Download.SaveCover = false
	curSet.WeiboRemoveWatermark = false
	if _, err := b2.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}
	b2.queue.Start(ctx)

	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		clock.Advance(10 * time.Second)
		allDone := true
		seen := 0
		for _, qt := range b2.ListCacheQueue() {
			if isQualityRecheckTask(qt) {
				seen++
				if qt.Status != CacheQueueCompleted {
					allDone = false
				}
			}
		}
		if seen == 2 && allDone {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Verify all 4 legacy items resolved concretely:
	gotDY1, _, _ := b2.lib.GetItem("douyin:video:" + dyVidID)
	if gotDY1.DouyinVideo == nil || gotDY1.DouyinVideo.Gear != "original" || gotDY1.DouyinVideo.OriginalState != "" {
		t.Fatalf("legacy Douyin video expected upgrade to original, got %+v", gotDY1.DouyinVideo)
	}
	gotDY2, _, _ := b2.lib.GetItem("douyin:dynamic:" + dyNoteID)
	if len(gotDY2.NotePages) != 1 || gotDY2.NotePages[0].VideoInfo == nil ||
		gotDY2.NotePages[0].VideoInfo.OriginalState != "unavailable" ||
		gotDY2.NotePages[0].VideoInfo.OriginalStateReason != library.DouyinOriginalReasonPreflightNotBetter {
		t.Fatalf("legacy Douyin note video expected permanent preflight_not_better, got %+v", gotDY2.NotePages)
	}
	gotWB1, _, _ := b2.lib.GetItem("weibo:dynamic:" + wbImgID)
	if len(gotWB1.NotePages) != 1 || gotWB1.NotePages[0].Width != 1080 || gotWB1.NotePages[0].CheckedWidth != 0 || gotWB1.NotePages[0].CheckedReason != "" {
		t.Fatalf("legacy Weibo image expected upgrade to 1080x1920 with cleared Checked*, got %+v", gotWB1.NotePages)
	}
	gotWB2, _, _ := b2.lib.GetItem("weibo:dynamic:" + wbVidID)
	if gotWB2.DouyinVideo == nil || gotWB2.DouyinVideo.CheckedReason != library.WeiboCheckedReasonVerifiedCeiling || gotWB2.DouyinVideo.CheckedAt == "" {
		t.Fatalf("legacy Weibo video expected verified_ceiling + CheckedAt, got %+v", gotWB2.DouyinVideo)
	}

	// Step 3: Restart a third time -> marker prevents re-seeding (legacy unknown released ONCE only!).
	cancel()
	_ = b2.Close()
	b3, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b3.Close() }()
	if err := b3.WaitBackgroundSelfHeal(context.Background()); err != nil {
		t.Fatalf("WaitBackgroundSelfHeal b3: %v", err)
	}
	for _, qt := range b3.ListCacheQueue() {
		if isQualityRecheckTask(qt) && qt.Status != CacheQueueCompleted {
			t.Fatalf("stock self-heal must NOT re-seed on subsequent restart, got %+v", qt)
		}
	}
}
