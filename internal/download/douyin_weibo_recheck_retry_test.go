package download

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func makeTestJPEGBytesForRetry(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode(%dx%d): %v", w, h, err)
	}
	return buf.Bytes()
}

func TestDouyinOriginal403BackoffUpgradePreflightPermanentAndRetryCap(t *testing.T) {
	t.Parallel()
	mp4_1080 := buildDouyinMP4WithDims(t, 1080, 1920, false, 180*1024)
	mp4_720 := buildDouyinMP4WithDims(t, 720, 1280, false, 120*1024)
	mp4_4k := buildDouyinMP4WithDims(t, 2160, 3840, false, 260*1024)

	var (
		orig403Mode   atomic.Int32 // 0=403, 1=200 4K
		origCapStatus atomic.Int32 // 404, 200-html(schema), 403
		preflightHits atomic.Int32
	)
	origCapStatus.Store(http.StatusNotFound)

	mux := http.NewServeMux()
	mux.HandleFunc("/orig/flaky-403.mp4", func(w http.ResponseWriter, r *http.Request) {
		if orig403Mode.Load() == 0 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "orig.mp4", time.Time{}, bytes.NewReader(mp4_4k))
	})
	mux.HandleFunc("/orig/always-fail.mp4", func(w http.ResponseWriter, r *http.Request) {
		switch origCapStatus.Load() {
		case http.StatusNotFound:
			w.WriteHeader(http.StatusNotFound)
		case http.StatusOK:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html><body>not a video</body></html>"))
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	})
	mux.HandleFunc("/orig/lower-720.mp4", func(w http.ResponseWriter, r *http.Request) {
		preflightHits.Add(1)
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "lower.mp4", time.Time{}, bytes.NewReader(mp4_720))
	})
	mux.HandleFunc("/cdn/1080.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "1080.mp4", time.Time{}, bytes.NewReader(mp4_1080))
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	var mu sync.Mutex
	curNow := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	})
	advanceNow := func(d time.Duration) {
		mu.Lock()
		curNow = curNow.Add(d)
		mu.Unlock()
	}

	ctx := context.Background()
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)

	// 1. Douyin original 403 first -> persists http_403 + retryCount=1 -> waits 7d -> next recheck upgrades losslessly to 4K original!
	plan403 := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "video",
		TargetID:     "7699000000000001",
		Title:        "抖音原画403后退避升级",
		DurationSec:  2,
		AuthorUID:    "MS4wLjABAAAA_SYNTH_299_DY01",
		AuthorName:   "合成作者",
		MediaID:      "v_299_403",
		OriginalURLs: []string{srv.URL + "/orig/flaky-403.mp4"},
		VideoURLs:    []string{srv.URL + "/cdn/1080.mp4"},
		VideoGear:    "normal_1080_0",
		QualityName:  "1080P",
		Codec:        "avc",
		Width:        1080,
		Height:       1920,
		Bitrate:      2500000,
		ExpectedSize: int64(len(mp4_1080)),
		Transport:    transport,
	}
	tk1, err := mgr.EnqueueDouyinWork(ctx, DouyinWorkEnqueueRequest{AwemeID: plan403.TargetID, Plan: &plan403, Source: "queue"})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork 403 pass 1: %v", err)
	}
	waitForTaskStatus(t, mgr, tk1.TaskID, "completed", 8*time.Second)

	got1, ok, err := libStore.GetItem("douyin:video:" + plan403.TargetID)
	if err != nil || !ok || got1.DouyinVideo == nil {
		t.Fatalf("GetItem pass 1: ok=%v err=%v", ok, err)
	}
	if got1.DouyinVideo.Gear != "normal_1080_0" ||
		got1.DouyinVideo.OriginalState != "unavailable" ||
		got1.DouyinVideo.OriginalStateReason != library.DouyinOriginalReasonHTTP403 ||
		got1.DouyinVideo.OriginalStateAt == "" ||
		got1.DouyinVideo.OriginalRetryCount != 1 {
		t.Fatalf("pass 1 expected unavailable/http_403/retryCount=1, got %+v", got1.DouyinVideo)
	}

	// Before 7d backoff -> must NOT retry.
	advanceNow(6 * 24 * time.Hour)
	if planUpgradesSingleVideoOptsAt(got1, plan403, true, curNow) {
		t.Fatal("must not retry Douyin original http_403 before 7d backoff")
	}

	// After 7d backoff -> server now serves 4K original -> upgrades losslessly & clears all 4 fields!
	advanceNow(24 * time.Hour)
	if !planUpgradesSingleVideoOptsAt(got1, plan403, true, curNow) {
		t.Fatal("must retry Douyin original http_403 once 7d backoff elapses")
	}
	orig403Mode.Store(1)
	tk2, err := mgr.EnqueueDouyinWork(ctx, DouyinWorkEnqueueRequest{AwemeID: plan403.TargetID, Plan: &plan403, Source: "queue"})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork 403 pass 2: %v", err)
	}
	waitForTaskStatus(t, mgr, tk2.TaskID, "completed", 8*time.Second)

	got2, ok, err := libStore.GetItem("douyin:video:" + plan403.TargetID)
	if err != nil || !ok || got2.DouyinVideo == nil {
		t.Fatalf("GetItem pass 2: ok=%v err=%v", ok, err)
	}
	if got2.DouyinVideo.Gear != douyinOriginalGear ||
		got2.DouyinVideo.Width != 2160 || got2.DouyinVideo.Height != 3840 ||
		got2.DouyinVideo.OriginalState != "" ||
		got2.DouyinVideo.OriginalStateReason != "" ||
		got2.DouyinVideo.OriginalStateAt != "" ||
		got2.DouyinVideo.OriginalRetryCount != 0 {
		t.Fatalf("pass 2 expected upgraded 4K original with cleared OriginalState*, got %+v", got2.DouyinVideo)
	}

	// 2. 64 KiB preflight proves original not better -> preflight_not_better (PERMANENT, never retried).
	planPreflight := plan403
	planPreflight.TargetID = "7699000000000002"
	planPreflight.MediaID = "v_299_preflight"
	planPreflight.OriginalURLs = []string{srv.URL + "/orig/lower-720.mp4"}
	tkPre, err := mgr.EnqueueDouyinWork(ctx, DouyinWorkEnqueueRequest{AwemeID: planPreflight.TargetID, Plan: &planPreflight, Source: "queue"})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork preflight: %v", err)
	}
	waitForTaskStatus(t, mgr, tkPre.TaskID, "completed", 8*time.Second)

	gotPre, ok, err := libStore.GetItem("douyin:video:" + planPreflight.TargetID)
	if err != nil || !ok || gotPre.DouyinVideo == nil {
		t.Fatalf("GetItem preflight: ok=%v err=%v", ok, err)
	}
	if gotPre.DouyinVideo.OriginalState != "unavailable" ||
		gotPre.DouyinVideo.OriginalStateReason != library.DouyinOriginalReasonPreflightNotBetter ||
		gotPre.DouyinVideo.OriginalStateAt == "" ||
		gotPre.DouyinVideo.OriginalRetryCount != 0 {
		t.Fatalf("expected permanent preflight_not_better with retryCount=0, got %+v", gotPre.DouyinVideo)
	}
	if planUpgradesSingleVideoOptsAt(gotPre, planPreflight, true, curNow.Add(365*24*time.Hour)) {
		t.Fatal("preflight_not_better must NEVER retry even after 365 days")
	}

	// 3. Retry cap test across http_404 -> schema -> http_403 (retryCount 1 -> 2 -> 3 -> stop).
	planCap := plan403
	planCap.TargetID = "7699000000000003"
	planCap.MediaID = "v_299_cap"
	planCap.OriginalURLs = []string{srv.URL + "/orig/always-fail.mp4"}

	// Failure 1: HTTP 404 -> retryCount=1
	origCapStatus.Store(http.StatusNotFound)
	tkCap1, err := mgr.EnqueueDouyinWork(ctx, DouyinWorkEnqueueRequest{AwemeID: planCap.TargetID, Plan: &planCap, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkCap1.TaskID, "completed", 8*time.Second)
	gotCap1, _, _ := libStore.GetItem("douyin:video:" + planCap.TargetID)
	if gotCap1.DouyinVideo.OriginalStateReason != library.DouyinOriginalReasonHTTP404 || gotCap1.DouyinVideo.OriginalRetryCount != 1 {
		t.Fatalf("cap failure 1 = %+v, want http_404 retryCount=1", gotCap1.DouyinVideo)
	}

	// Failure 2 (after 7d): HTML 200 -> schema, retryCount=2
	advanceNow(7 * 24 * time.Hour)
	origCapStatus.Store(http.StatusOK)
	tkCap2, err := mgr.EnqueueDouyinWork(ctx, DouyinWorkEnqueueRequest{AwemeID: planCap.TargetID, Plan: &planCap, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkCap2.TaskID, "completed", 8*time.Second)
	gotCap2, _, _ := libStore.GetItem("douyin:video:" + planCap.TargetID)
	if gotCap2.DouyinVideo.OriginalStateReason != library.DouyinOriginalReasonSchema || gotCap2.DouyinVideo.OriginalRetryCount != 2 {
		t.Fatalf("cap failure 2 = %+v, want schema retryCount=2", gotCap2.DouyinVideo)
	}
	if planUpgradesSingleVideoOptsAt(gotCap2, planCap, true, curNow.Add(29*24*time.Hour)) {
		t.Fatal("retryCount=2 must wait full 30d")
	}

	// Failure 3 (after 30d): HTTP 403 -> http_403, retryCount=3 (cap reached!)
	advanceNow(30 * 24 * time.Hour)
	origCapStatus.Store(http.StatusForbidden)
	tkCap3, err := mgr.EnqueueDouyinWork(ctx, DouyinWorkEnqueueRequest{AwemeID: planCap.TargetID, Plan: &planCap, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkCap3.TaskID, "completed", 8*time.Second)
	gotCap3, _, _ := libStore.GetItem("douyin:video:" + planCap.TargetID)
	if gotCap3.DouyinVideo.OriginalStateReason != library.DouyinOriginalReasonHTTP403 || gotCap3.DouyinVideo.OriginalRetryCount != library.RecheckRetryMaxCount {
		t.Fatalf("cap failure 3 = %+v, want http_403 retryCount=%d", gotCap3.DouyinVideo, library.RecheckRetryMaxCount)
	}
	if planUpgradesSingleVideoOptsAt(gotCap3, planCap, true, curNow.Add(365*24*time.Hour)) {
		t.Fatal("must stop retrying once OriginalRetryCount reaches cap")
	}

	// 4. Douyin note video page (douyin_note.go): 403 -> http_403 retryCount=1 -> waits 7d -> upgrades to 4K original!
	orig403Mode.Store(0)
	planNote := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "dynamic",
		TargetID:     "7699000000000004",
		Title:        "抖音图集视频页原画403后退避升级",
		Desc:         "抖音图集视频页原画403后退避升级",
		CanonicalURL: "https://www.douyin.com/note/7699000000000004",
		AuthorUID:    "MS4wLjABAAAA_SYNTH_299_DY01",
		AuthorName:   "合成作者",
		AssetIDs:     []string{"np_v1"},
		Transport:    transport,
		Pages: []PlannedNotePage{{
			Index:        1,
			Kind:         "video",
			MediaID:      "np_v1",
			OriginalURLs: []string{srv.URL + "/orig/flaky-403.mp4"},
			VideoURLs:    []string{srv.URL + "/cdn/1080.mp4"},
			Gear:         "normal_1080_0",
			QualityName:  "1080P",
			Codec:        "avc",
			VideoWidth:   1080,
			VideoHeight:  1920,
			FPS:          30,
			Bitrate:      2500000,
			DurationSec:  2,
			ExpectedSize: int64(len(mp4_1080)),
		}},
	}
	tkNote1, err := mgr.EnqueueDouyinWork(ctx, DouyinWorkEnqueueRequest{AwemeID: planNote.TargetID, Plan: &planNote, Source: "queue"})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork note pass 1: %v", err)
	}
	waitForTaskStatus(t, mgr, tkNote1.TaskID, "completed", 8*time.Second)
	gotNote1, ok, err := libStore.GetItem("douyin:dynamic:" + planNote.TargetID)
	if err != nil || !ok || len(gotNote1.NotePages) != 1 || gotNote1.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem note pass 1: ok=%v err=%v", ok, err)
	}
	nvi1 := gotNote1.NotePages[0].VideoInfo
	if nvi1.OriginalState != "unavailable" || nvi1.OriginalStateReason != library.DouyinOriginalReasonHTTP403 || nvi1.OriginalRetryCount != 1 {
		t.Fatalf("note pass 1 expected unavailable/http_403/retryCount=1, got %+v", nvi1)
	}
	if notePageVideoNeedsUpgradeAt(site.Douyin, gotNote1.ItemDir, gotNote1.NotePages[0].VideoInfo, planNote.Pages[0], true, curNow.Add(6*24*time.Hour)) {
		t.Fatal("note page http_403 must not retry before 7d backoff")
	}
	advanceNow(7 * 24 * time.Hour)
	if !notePageVideoNeedsUpgradeAt(site.Douyin, gotNote1.ItemDir, gotNote1.NotePages[0].VideoInfo, planNote.Pages[0], true, curNow) {
		t.Fatal("note page http_403 must retry once 7d backoff elapses")
	}
	orig403Mode.Store(1)
	tkNote2, err := mgr.EnqueueDouyinWork(ctx, DouyinWorkEnqueueRequest{AwemeID: planNote.TargetID, Plan: &planNote, Source: "queue"})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork note pass 2: %v", err)
	}
	waitForTaskStatus(t, mgr, tkNote2.TaskID, "completed", 8*time.Second)
	gotNote2, ok, err := libStore.GetItem("douyin:dynamic:" + planNote.TargetID)
	if err != nil || !ok || len(gotNote2.NotePages) != 1 || gotNote2.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem note pass 2: ok=%v err=%v", ok, err)
	}
	nvi2 := gotNote2.NotePages[0].VideoInfo
	if nvi2.Gear != douyinOriginalGear || nvi2.Width != 2160 || nvi2.Height != 3840 ||
		nvi2.OriginalState != "" || nvi2.OriginalStateReason != "" || nvi2.OriginalStateAt != "" || nvi2.OriginalRetryCount != 0 {
		t.Fatalf("note pass 2 expected upgraded 4K original with cleared OriginalState*, got %+v", nvi2)
	}
}

func TestWeiboCheckedVerifiedCeilingPermanentAndFetchFailedRetryAndCap(t *testing.T) {
	t.Parallel()
	img720 := makeTestJPEGBytesForRetry(t, 720, 1280, color.RGBA{30, 80, 150, 255})
	img1080 := makeTestJPEGBytesForRetry(t, 1080, 1920, color.RGBA{40, 180, 90, 255})
	mp4Low := buildDouyinMP4WithDims(t, 720, 1280, false, 120*1024)
	mp4High := buildDouyinMP4WithDims(t, 1080, 1920, false, 240*1024)

	var (
		imgUpgradeMode atomic.Int32 // 0=720, 1=500 fail, 2=1080 real
		vidUpgradeMode atomic.Int32 // 0=720, 1=404 fail, 2=1080 real
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/large/wb_verified.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(img720)))
			_, _ = w.Write(img720)
		case "/large/wb_flaky.jpg":
			switch imgUpgradeMode.Load() {
			case 0:
				w.Header().Set("Content-Type", "image/jpeg")
				w.Header().Set("Content-Length", strconv.Itoa(len(img720)))
				_, _ = w.Write(img720)
			case 1:
				w.WriteHeader(http.StatusNotFound)
			default:
				w.Header().Set("Content-Type", "image/jpeg")
				w.Header().Set("Content-Length", strconv.Itoa(len(img1080)))
				_, _ = w.Write(img1080)
			}
		case "/vid/wb_flaky.mp4":
			switch vidUpgradeMode.Load() {
			case 0:
				w.Header().Set("Content-Type", "video/mp4")
				http.ServeContent(w, r, "low.mp4", time.Time{}, bytes.NewReader(mp4Low))
			case 1:
				w.WriteHeader(http.StatusNotFound)
			default:
				w.Header().Set("Content-Type", "video/mp4")
				http.ServeContent(w, r, "high.mp4", time.Time{}, bytes.NewReader(mp4High))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	var mu sync.Mutex
	curNow := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	mgr.SetNowFunc(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curNow
	})
	advanceNow := func(d time.Duration) {
		mu.Lock()
		curNow = curNow.Add(d)
		mu.Unlock()
	}

	ctx := context.Background()
	wbTransport := site.WeiboMediaTransport("Mozilla/5.0 Test", true)

	// 1. Weibo verified_ceiling (image server claims 1080x1920, real decoded JPEG is 720x1280) -> permanent!
	planVerImg := WorkDownloadPlan{
		Site:       site.Weibo,
		Kind:       "dynamic",
		TargetID:   "5099299000000001",
		Title:      "微博已证实上限图片",
		Desc:       "微博已证实上限图片",
		AuthorUID:  "1000299001",
		AuthorName: "合成微博博主",
		Transport:  wbTransport,
		Pages: []PlannedNotePage{{
			Index:     1,
			Kind:      "image",
			MediaID:   "wb_verified",
			ImageURLs: []string{srv.URL + "/large/wb_verified.jpg"},
			Width:     1080,
			Height:    1920,
		}},
	}
	tkVer, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: planVerImg.TargetID, Kind: "dynamic", Plan: &planVerImg, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkVer.TaskID, "completed", 8*time.Second)

	gotVer, ok, err := libStore.GetItem("weibo:dynamic:" + planVerImg.TargetID)
	if err != nil || !ok || len(gotVer.NotePages) != 1 {
		t.Fatalf("GetItem verified image: ok=%v err=%v", ok, err)
	}
	pgVer := gotVer.NotePages[0]
	if pgVer.Width != 720 || pgVer.Height != 1280 ||
		pgVer.CheckedWidth != 1080 || pgVer.CheckedHeight != 1920 ||
		pgVer.CheckedReason != library.WeiboCheckedReasonVerifiedCeiling ||
		pgVer.CheckedAt == "" || pgVer.CheckedRetryCount != 0 {
		t.Fatalf("expected verified_ceiling on real-decoded 720x1280 image, got %+v", pgVer)
	}
	mfVer, _ := findMediaFileByPath(gotVer.Media, pgVer.Image)
	if weiboImageSlotShouldAttemptUpgradeOpts(gotVer, mfVer, pgVer.Image, pgVer.Width, pgVer.Height, pgVer.CheckedWidth, pgVer.CheckedHeight, pgVer.CheckedReason, pgVer.CheckedAt, pgVer.CheckedRetryCount, planVerImg.Pages[0].ImageURLs, 1080, 1920, false, true, curNow.Add(365*24*time.Hour)) {
		t.Fatal("verified_ceiling image must NEVER retry even after 365 days")
	}

	// 2. Weibo fetch_failed on image upgrade -> retryable under 7d backoff -> succeeds & clears Checked*!
	imgUpgradeMode.Store(0)
	planFlakyImg := WorkDownloadPlan{
		Site:       site.Weibo,
		Kind:       "dynamic",
		TargetID:   "5099299000000002",
		Title:      "微博图片抓取失败退避重试",
		Desc:       "微博图片抓取失败退避重试",
		AuthorUID:  "1000299001",
		AuthorName: "合成微博博主",
		Transport:  wbTransport,
		Pages: []PlannedNotePage{{
			Index:     1,
			Kind:      "image",
			MediaID:   "wb_flaky",
			ImageURLs: []string{srv.URL + "/large/wb_flaky.jpg"},
			Width:     720,
			Height:    1280,
		}},
	}
	tkImgInit, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: planFlakyImg.TargetID, Kind: "dynamic", Plan: &planFlakyImg, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkImgInit.TaskID, "completed", 8*time.Second)

	// Upgrade attempt fails (404) -> preserves local 720x1280, stamps fetch_failed + CheckedAt + retryCount=1!
	imgUpgradeMode.Store(1)
	planFlakyImgUp := planFlakyImg
	planFlakyImgUp.Pages = []PlannedNotePage{{
		Index:     1,
		Kind:      "image",
		MediaID:   "wb_flaky",
		ImageURLs: []string{srv.URL + "/large/wb_flaky.jpg"},
		Width:     1080,
		Height:    1920,
	}}
	tkImgFail, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: planFlakyImgUp.TargetID, Kind: "dynamic", Plan: &planFlakyImgUp, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkImgFail.TaskID, "completed", 8*time.Second)

	gotImgFail, _, _ := libStore.GetItem("weibo:dynamic:" + planFlakyImgUp.TargetID)
	pgFail := gotImgFail.NotePages[0]
	if pgFail.Width != 720 || pgFail.Height != 1280 ||
		pgFail.CheckedWidth != 1080 || pgFail.CheckedHeight != 1920 ||
		pgFail.CheckedReason != library.WeiboCheckedReasonFetchFailed ||
		pgFail.CheckedAt == "" || pgFail.CheckedRetryCount != 1 {
		t.Fatalf("expected fetch_failed retryCount=1 preserving 720x1280, got %+v", pgFail)
	}
	mfFail, _ := findMediaFileByPath(gotImgFail.Media, pgFail.Image)
	if weiboImageSlotShouldAttemptUpgradeOpts(gotImgFail, mfFail, pgFail.Image, pgFail.Width, pgFail.Height, pgFail.CheckedWidth, pgFail.CheckedHeight, pgFail.CheckedReason, pgFail.CheckedAt, pgFail.CheckedRetryCount, planFlakyImgUp.Pages[0].ImageURLs, 1080, 1920, false, true, curNow.Add(6*24*time.Hour)) {
		t.Fatal("fetch_failed image must not retry before 7d backoff")
	}

	// After 7d, server returns real 1080x1920 -> upgrades losslessly and clears Checked*!
	advanceNow(7 * 24 * time.Hour)
	imgUpgradeMode.Store(2)
	tkImgOk, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: planFlakyImgUp.TargetID, Kind: "dynamic", Plan: &planFlakyImgUp, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkImgOk.TaskID, "completed", 8*time.Second)

	gotImgOk, _, _ := libStore.GetItem("weibo:dynamic:" + planFlakyImgUp.TargetID)
	pgOk := gotImgOk.NotePages[0]
	if pgOk.Width != 1080 || pgOk.Height != 1920 ||
		pgOk.CheckedWidth != 0 || pgOk.CheckedHeight != 0 ||
		pgOk.CheckedReason != "" || pgOk.CheckedAt != "" || pgOk.CheckedRetryCount != 0 {
		t.Fatalf("expected upgraded 1080x1920 with cleared Checked*, got %+v", pgOk)
	}

	// 3. Weibo single video fetch_failed -> retry cap (1 -> 2 -> 3 -> stop) vs verified_ceiling.
	vidUpgradeMode.Store(0)
	planVid := WorkDownloadPlan{
		Site:        site.Weibo,
		Kind:        "dynamic",
		TargetID:    "5099299000000003",
		Title:       "微博视频抓取失败次数上限",
		Desc:        "微博视频抓取失败次数上限",
		AuthorUID:   "1000299001",
		AuthorName:  "合成微博博主",
		DurationSec: 2,
		MediaID:     "1034:5099299000000003",
		VideoURLs:   []string{srv.URL + "/vid/wb_flaky.mp4"},
		VideoGear:   "720P",
		QualityName: "720P",
		Width:       720,
		Height:      1280,
		FPS:         30,
		Transport:   wbTransport,
	}
	tkVidInit, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: planVid.TargetID, Kind: "dynamic", Plan: &planVid, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkVidInit.TaskID, "completed", 8*time.Second)

	vidUpgradeMode.Store(1)
	planVidUp := planVid
	planVidUp.VideoGear = "1080P"
	planVidUp.QualityName = "1080P"
	planVidUp.Width = 1080
	planVidUp.Height = 1920

	// Failure 1 -> retryCount=1
	tkVF1, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: planVidUp.TargetID, Kind: "dynamic", Plan: &planVidUp, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkVF1.TaskID, "completed", 8*time.Second)
	gotVF1, _, _ := libStore.GetItem("weibo:dynamic:" + planVidUp.TargetID)
	if gotVF1.DouyinVideo.CheckedReason != library.WeiboCheckedReasonFetchFailed || gotVF1.DouyinVideo.CheckedRetryCount != 1 {
		t.Fatalf("video fetch failure 1 = %+v, want fetch_failed retryCount=1", gotVF1.DouyinVideo)
	}
	if planUpgradesSingleVideoOptsAt(gotVF1, planVidUp, true, curNow.Add(6*24*time.Hour)) {
		t.Fatal("video fetch_failed retryCount=1 must not retry before 7d")
	}

	// Failure 2 (after 7d) -> retryCount=2
	advanceNow(7 * 24 * time.Hour)
	tkVF2, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: planVidUp.TargetID, Kind: "dynamic", Plan: &planVidUp, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkVF2.TaskID, "completed", 8*time.Second)
	gotVF2, _, _ := libStore.GetItem("weibo:dynamic:" + planVidUp.TargetID)
	if gotVF2.DouyinVideo.CheckedReason != library.WeiboCheckedReasonFetchFailed || gotVF2.DouyinVideo.CheckedRetryCount != 2 {
		t.Fatalf("video fetch failure 2 = %+v, want fetch_failed retryCount=2", gotVF2.DouyinVideo)
	}
	if planUpgradesSingleVideoOptsAt(gotVF2, planVidUp, true, curNow.Add(29*24*time.Hour)) {
		t.Fatal("video fetch_failed retryCount=2 must not retry before 30d")
	}

	// Failure 3 (after 30d) -> retryCount=3 (cap reached!)
	advanceNow(30 * 24 * time.Hour)
	tkVF3, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: planVidUp.TargetID, Kind: "dynamic", Plan: &planVidUp, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkVF3.TaskID, "completed", 8*time.Second)
	gotVF3, _, _ := libStore.GetItem("weibo:dynamic:" + planVidUp.TargetID)
	if gotVF3.DouyinVideo.CheckedReason != library.WeiboCheckedReasonFetchFailed || gotVF3.DouyinVideo.CheckedRetryCount != library.RecheckRetryMaxCount {
		t.Fatalf("video fetch failure 3 = %+v, want fetch_failed retryCount=%d", gotVF3.DouyinVideo, library.RecheckRetryMaxCount)
	}
	if planUpgradesSingleVideoOptsAt(gotVF3, planVidUp, true, curNow.Add(365*24*time.Hour)) {
		t.Fatal("video fetch_failed must stop retrying once cap is reached")
	}

	// 4. Weibo single video verified_ceiling (server claims 1080P, real decoded MP4 is 720P) -> permanent!
	vidUpgradeMode.Store(0)
	planVidVer := planVidUp
	planVidVer.TargetID = "5099299000000004"
	planVidVer.Title = "微博视频已证实上限"
	planVidVer.Desc = "微博视频已证实上限"
	planVidVer.MediaID = "1034:5099299000000004"
	tkVidVer, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: planVidVer.TargetID, Kind: "dynamic", Plan: &planVidVer, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkVidVer.TaskID, "completed", 8*time.Second)
	gotVidVer, _, _ := libStore.GetItem("weibo:dynamic:" + planVidVer.TargetID)
	if gotVidVer.DouyinVideo == nil ||
		gotVidVer.DouyinVideo.Width != 720 || gotVidVer.DouyinVideo.Height != 1280 ||
		gotVidVer.DouyinVideo.CheckedWidth != 1080 || gotVidVer.DouyinVideo.CheckedHeight != 1920 ||
		gotVidVer.DouyinVideo.CheckedReason != library.WeiboCheckedReasonVerifiedCeiling ||
		gotVidVer.DouyinVideo.CheckedAt == "" || gotVidVer.DouyinVideo.CheckedRetryCount != 0 {
		t.Fatalf("expected video verified_ceiling with retryCount=0, got %+v", gotVidVer.DouyinVideo)
	}
	if planUpgradesSingleVideoOptsAt(gotVidVer, planVidVer, true, curNow.Add(365*24*time.Hour)) {
		t.Fatal("video verified_ceiling must NEVER retry even after 365 days")
	}
}
