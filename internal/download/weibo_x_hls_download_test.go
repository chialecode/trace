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
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

type hlsTestWorkPlanner struct {
	siteID site.ID
	planFn func(ctx context.Context, targetID string, opts WorkPlanOptions) (WorkDownloadPlan, error)
}

func (p *hlsTestWorkPlanner) SiteID() site.ID { return p.siteID }
func (p *hlsTestWorkPlanner) PlanWorkDownload(ctx context.Context, targetID string, opts WorkPlanOptions) (WorkDownloadPlan, error) {
	return p.planFn(ctx, targetID, opts)
}

func httpBytesResp(status int, ct string, data []byte) *http.Response {
	hdr := make(http.Header)
	if ct != "" {
		hdr.Set("Content-Type", ct)
	}
	return &http.Response{
		StatusCode:    status,
		ContentLength: int64(len(data)),
		Header:        hdr,
		Body:          io.NopCloser(bytes.NewReader(data)),
	}
}

func TestWeiboHLSVODDownloadPartialRecoveryAndMonotonicProtection(t *testing.T) {
	t.Parallel()

	coverJPG := makeWatermarkTestJPEG(t, 1280, 720, color.RGBA{R: 30, G: 110, B: 190, A: 255})
	seg0 := buildSynthHLSTSH264Segment(t, 135000, 30, 44100)
	seg1 := buildSynthHLSTSH264Segment(t, 225000, 30, 44100)
	seg2 := buildSynthHLSTSH264Segment(t, 9000, 30, 44100) // after discontinuity

	const (
		secretTokenV1 = "WEIBO_HLS_SECRET_V1_999"
		secretTokenV2 = "WEIBO_HLS_SECRET_V2_888"
		midReplay     = "5099880000000011"
		midMixed      = "5099880000000012"
	)

	var expiredOnce atomic.Bool
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != "" {
			return httpBytesResp(http.StatusBadRequest, "text/plain", []byte("cookie leaked")), nil
		}
		switch r.URL.Path {
		case "/large/replay_cov.jpg":
			return httpBytesResp(http.StatusOK, "image/jpeg", coverJPG), nil
		case "/large/mix_photo.jpg":
			return httpBytesResp(http.StatusOK, "image/jpeg", coverJPG), nil
		case "/replay/v1.m3u8":
			return httpBytesResp(http.StatusOK, "application/vnd.apple.mpegurl", []byte(
				"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"+
					"#EXTINF:1.000,\ns0.ts?ssig="+secretTokenV1+"\n"+
					"#EXTINF:1.000,\ns1.ts?ssig="+secretTokenV1+"\n"+
					"#EXT-X-DISCONTINUITY\n"+
					"#EXTINF:1.000,\ns2.ts?ssig="+secretTokenV1+"\n"+
					"#EXT-X-ENDLIST\n",
			)), nil
		case "/replay/v2.m3u8":
			return httpBytesResp(http.StatusOK, "application/vnd.apple.mpegurl", []byte(
				"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"+
					"#EXTINF:1.000,\ns0.ts?ssig="+secretTokenV2+"\n"+
					"#EXTINF:1.000,\ns1.ts?ssig="+secretTokenV2+"\n"+
					"#EXT-X-DISCONTINUITY\n"+
					"#EXTINF:1.000,\ns2.ts?ssig="+secretTokenV2+"\n"+
					"#EXT-X-ENDLIST\n",
			)), nil
		case "/replay/s0.ts":
			return httpBytesResp(http.StatusOK, "video/mp2t", seg0), nil
		case "/replay/s1.ts":
			if r.URL.Query().Get("ssig") == secretTokenV1 && expiredOnce.CompareAndSwap(false, true) {
				return httpBytesResp(http.StatusForbidden, "text/plain", []byte("expired")), nil
			}
			return httpBytesResp(http.StatusOK, "video/mp2t", seg1), nil
		case "/replay/s2.ts":
			return httpBytesResp(http.StatusOK, "video/mp2t", seg2), nil
		default:
			return httpBytesResp(http.StatusNotFound, "text/plain", []byte("not found")), nil
		}
	})

	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(http.RoundTripper) http.RoundTripper { return rt })
	mgr.SetBackoffScale(time.Millisecond)
	transport := site.WeiboMediaTransport("", false)

	// Wire a Weibo WorkPlanner so 403 token expiry mid-download refreshes to v2.m3u8.
	var refreshCount atomic.Int32
	mgr.RegisterWorkPlanner(&hlsTestWorkPlanner{
		siteID: site.Weibo,
		planFn: func(_ context.Context, targetID string, _ WorkPlanOptions) (WorkDownloadPlan, error) {
			refreshCount.Add(1)
			if targetID == midReplay {
				return WorkDownloadPlan{
					Site:         site.Weibo,
					ItemKey:      "weibo:dynamic:" + midReplay,
					TargetID:     midReplay,
					Kind:         "dynamic",
					CanonicalURL: "https://weibo.com/detail/" + midReplay,
					AuthorUID:    "1000000011",
					AuthorName:   "合成主播",
					Title:        "直播回放补全测试",
					Desc:         "直播回放补全测试",
					DurationSec:  3,
					MediaID:      "1042211:synth11",
					HLSOnly:      true,
					HLSURLs:      []string{"https://live.video.weibocdn.com/replay/v2.m3u8?ssig=" + secretTokenV2},
					CoverURLs:    []string{"https://wx1.sinaimg.cn/large/replay_cov.jpg"},
					Transport:    transport,
				}, nil
			}
			return WorkDownloadPlan{}, nil
		},
	})

	// 1. Seed a pre-existing partial item (cover cached, video.mp4 missing with WeiboHLSOnlyMissingReason),
	//    mirroring an existing cached Weibo live replay like 4709319297209011.
	planUncacheable := WorkDownloadPlanFromSite(site.DownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midReplay,
		TargetID:     midReplay,
		Kind:         "hls_only",
		CanonicalURL: "https://weibo.com/detail/" + midReplay,
		AuthorUID:    "1000000011",
		AuthorName:   "合成主播",
		Title:        "直播回放补全测试",
		Desc:         "直播回放补全测试",
		DurationSec:  3,
		CoverURLs:    []string{"https://wx1.sinaimg.cn/large/replay_cov.jpg"},
		Media:        transport,
	})
	planUncacheable.MediaID = "1042211:synth11"
	tkPartial, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midReplay, Plan: &planUncacheable})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(partial seed): %v", err)
	}
	donePartial := waitForTaskTerminal(t, mgr, tkPartial.TaskID, 10*time.Second)
	if donePartial.Status != "partial" {
		t.Fatalf("seeded partial status = %q, want partial", donePartial.Status)
	}
	localPartial, ok, err := lib.GetItem("weibo:dynamic:" + midReplay)
	if err != nil || !ok || len(localPartial.Missing) == 0 || localPartial.Missing[0].Reason != WeiboHLSOnlyMissingReason {
		t.Fatalf("seeded partial item = %+v ok=%v err=%v", localPartial, ok, err)
	}

	// Verify EvaluateWorkPlan (inspect mode TrustManifestMedia:true):
	//  (a) uncacheable HLSOnly (HLSURLs == nil) -> WorkVerdictNoOp (anti-loop!)
	//  (b) downloadable HLSOnly (HLSURLs non-empty) -> WorkVerdictSafeUpgrade!
	repNoOp := EvaluateWorkPlan(localPartial, planUncacheable, WorkEvalOptions{ItemKey: localPartial.ItemKey, RawID: midReplay, TrustManifestMedia: true})
	if repNoOp.Verdict != WorkVerdictNoOp {
		t.Fatalf("EvaluateWorkPlan(partial + uncacheable HLS) = %v, want no_op", repNoOp.Verdict)
	}

	planDownloadable := planUncacheable
	planDownloadable.HLSURLs = []string{"https://live.video.weibocdn.com/replay/v1.m3u8?ssig=" + secretTokenV1}
	repUpgrade := EvaluateWorkPlan(localPartial, planDownloadable, WorkEvalOptions{ItemKey: localPartial.ItemKey, RawID: midReplay, TrustManifestMedia: true})
	if repUpgrade.Verdict != WorkVerdictSafeUpgrade {
		t.Fatalf("EvaluateWorkPlan(partial + downloadable HLS) = %v, want safe_upgrade (conflict=%+v downgrades=%+v)", repUpgrade.Verdict, repUpgrade.Conflict, repUpgrade.Downgrades)
	}

	// 2. Execute recovery -> preserves cover.jpg, refreshes on 403, downloads & finalizes video.mp4!
	tkRecover, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midReplay, Plan: &planDownloadable})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(recover): %v", err)
	}
	doneRecover := waitForTaskTerminal(t, mgr, tkRecover.TaskID, 15*time.Second)
	if doneRecover.Status != "completed" {
		t.Fatalf("recovered HLS task status = %q (%s), want completed", doneRecover.Status, doneRecover.ErrorMessage)
	}
	if refreshCount.Load() != 1 {
		t.Fatalf("expected 1 URL refresh on 403, got %d", refreshCount.Load())
	}

	recovered, ok, err := lib.GetItem("weibo:dynamic:" + midReplay)
	if err != nil || !ok {
		t.Fatalf("GetItem(recovered): ok=%v err=%v", ok, err)
	}
	if recovered.Status != "complete" || len(recovered.Missing) != 0 {
		t.Fatalf("recovered item = status=%q missing=%+v, want complete with 0 missing", recovered.Status, recovered.Missing)
	}
	if recovered.DouyinVideo == nil || recovered.DouyinVideo.Gear != hlsCachedGear {
		t.Fatalf("recovered DouyinVideo = %+v, want Gear=%q", recovered.DouyinVideo, hlsCachedGear)
	}
	vidSummary, err := InspectMP4StructureContext(context.Background(), filepath.Join(recovered.ItemDir, "video.mp4"))
	if err != nil || !vidSummary.MoovBeforeMdat || vidSummary.VideoDurSec < 2.5 {
		t.Fatalf("recovered video.mp4 inspect = %+v err=%v", vidSummary, err)
	}
	// Zero URL/secret persistence sentinel on item.json!
	itemRaw, err := os.ReadFile(filepath.Join(recovered.ItemDir, "item.json"))
	if err != nil {
		t.Fatalf("ReadFile(item.json): %v", err)
	}
	for _, secret := range []string{secretTokenV1, secretTokenV2, ".m3u8", "live.video.weibocdn.com"} {
		if strings.Contains(string(itemRaw), secret) {
			t.Fatalf("item.json leaked HLS secret/URL %q", secret)
		}
	}

	// 3. Recheck already HLS-cached item against HLS-only remote -> WorkVerdictNoOp (zero false degradation!).
	repRecheckHLS := EvaluateWorkPlan(recovered, planDownloadable, WorkEvalOptions{ItemKey: recovered.ItemKey, RawID: midReplay})
	if repRecheckHLS.Verdict != WorkVerdictNoOp {
		t.Fatalf("EvaluateWorkPlan(HLS-cached vs HLS remote) = %v, want no_op (downgrades=%+v)", repRecheckHLS.Verdict, repRecheckHLS.Downgrades)
	}

	// 4. Recheck already HLS-cached item when remote now offers progressive MP4 -> WorkVerdictSafeUpgrade!
	planProgressive := planDownloadable
	planProgressive.HLSOnly = false
	planProgressive.HLSURLs = nil
	planProgressive.VideoURLs = []string{"https://f.video.weibocdn.com/synth/upgraded_720p.mp4"}
	planProgressive.Width = 640
	planProgressive.Height = 360
	planProgressive.QualityName = "720P"
	repUpgradeToMP4 := EvaluateWorkPlan(recovered, planProgressive, WorkEvalOptions{ItemKey: recovered.ItemKey, RawID: midReplay})
	if repUpgradeToMP4.Verdict != WorkVerdictSafeUpgrade {
		t.Fatalf("EvaluateWorkPlan(HLS-cached vs progressive MP4) = %v, want safe_upgrade", repUpgradeToMP4.Verdict)
	}

	// 5. Monotonic protection: local progressive MP4 (Gear != "hls") vs HLS-only remote (even with HLSURLs!) -> WorkVerdictDegraded
	//    AND actual execution refuses to downgrade, preserving the local MP4 SHA-256 bit-for-bit!
	localProgMP4 := recovered
	progDV := *recovered.DouyinVideo
	progDV.Gear = "mp4_720p_mp4"
	localProgMP4.DouyinVideo = &progDV
	repMonotonic := EvaluateWorkPlan(localProgMP4, planDownloadable, WorkEvalOptions{ItemKey: localProgMP4.ItemKey, RawID: midReplay})
	if repMonotonic.Verdict != WorkVerdictDegraded {
		t.Fatalf("EvaluateWorkPlan(progressive MP4 vs HLS remote) = %v, want degraded", repMonotonic.Verdict)
	}
	if _, err := lib.SaveItem(localProgMP4.ItemDir, localProgMP4); err != nil {
		t.Fatalf("SaveItem(localProgMP4): %v", err)
	}
	tkDeg, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midReplay, Plan: &planDownloadable})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(degraded monotonic): %v", err)
	}
	doneDeg := waitForTaskTerminal(t, mgr, tkDeg.TaskID, 15*time.Second)
	if doneDeg.Status != "failed" || !strings.Contains(doneDeg.ErrorMessage, "已保留本地 MP4") {
		t.Fatalf("expected degraded refusal preserving local MP4, got status=%q err=%q", doneDeg.Status, doneDeg.ErrorMessage)
	}
	afterDeg, ok, err := lib.GetItem("weibo:dynamic:" + midReplay)
	if err != nil || !ok || afterDeg.DouyinVideo == nil || afterDeg.DouyinVideo.Gear != "mp4_720p_mp4" {
		t.Fatalf("local progressive MP4 was mutated on HLS-only recheck: %+v ok=%v err=%v", afterDeg, ok, err)
	}

	// 6. Weibo mixed-media post (photo + HLS-only video page) -> complete with images/01.jpg + images/02.mp4.
	planMixed := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midMixed,
		TargetID:     midMixed,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/detail/" + midMixed,
		AuthorUID:    "1000000011",
		AuthorName:   "合成主播",
		Title:        "混排HLS视频帖",
		Desc:         "混排HLS视频帖",
		Transport:    transport,
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "mix_img_1", ImageURLs: []string{"https://wx1.sinaimg.cn/large/mix_photo.jpg"}},
			{Index: 2, Kind: "video", MediaID: "1042211:mix_vid_2", HLSOnly: true, DurationSec: 3, ImageURLs: []string{"https://wx1.sinaimg.cn/large/replay_cov.jpg"}, HLSURLs: []string{"https://live.video.weibocdn.com/replay/v2.m3u8?ssig=" + secretTokenV2}},
		},
	}
	tkMix, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midMixed, Plan: &planMixed})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(mixed hls): %v", err)
	}
	doneMix := waitForTaskTerminal(t, mgr, tkMix.TaskID, 15*time.Second)
	if doneMix.Status != "completed" {
		t.Fatalf("mixed HLS status = %q (%s), want completed", doneMix.Status, doneMix.ErrorMessage)
	}
	savedMix, ok, err := lib.GetItem("weibo:dynamic:" + midMixed)
	if err != nil || !ok || savedMix.Status != "complete" || len(savedMix.NotePages) != 2 || savedMix.NotePages[1].Video != "images/02.mp4" {
		t.Fatalf("saved mixed HLS item = %+v ok=%v err=%v", savedMix, ok, err)
	}
	if savedMix.NotePages[1].VideoInfo == nil || savedMix.NotePages[1].VideoInfo.Gear != hlsCachedGear {
		t.Fatalf("mixed HLS VideoInfo = %+v, want Gear=%q", savedMix.NotePages[1].VideoInfo, hlsCachedGear)
	}
}

func TestXHLSVODDownloadSingleMixedAndEncryptedPartial(t *testing.T) {
	t.Parallel()

	coverJPG := makeWatermarkTestJPEG(t, 640, 360, color.RGBA{R: 20, G: 160, B: 90, A: 255})
	seg0 := buildSynthHLSTSH264Segment(t, 0, 30, 48000)
	seg1 := buildSynthHLSTSH264Segment(t, 90000, 30, 48000)

	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Cookie") != "" || r.Header.Get("Referer") != "" {
			return httpBytesResp(http.StatusBadRequest, "text/plain", []byte("x header violation")), nil
		}
		switch r.URL.Path {
		case "/media/x_cov.jpg", "/media/x_cov":
			return httpBytesResp(http.StatusOK, "image/jpeg", coverJPG), nil
		case "/ext_tw_video/1/pl/master.m3u8":
			return httpBytesResp(http.StatusOK, "application/x-mpegURL", []byte(
				"#EXTM3U\n#EXT-X-VERSION:3\n"+
					"#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=640x360,CODECS=\"avc1.64001e,mp4a.40.2\"\n"+
					"720p.m3u8\n",
			)), nil
		case "/ext_tw_video/1/pl/720p.m3u8":
			return httpBytesResp(http.StatusOK, "application/x-mpegURL", []byte(
				"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"+
					"#EXTINF:1.000,\ns0.ts\n#EXTINF:1.000,\ns1.ts\n#EXT-X-ENDLIST\n",
			)), nil
		case "/ext_tw_video/1/pl/s0.ts":
			return httpBytesResp(http.StatusOK, "video/mp2t", seg0), nil
		case "/ext_tw_video/1/pl/s1.ts":
			return httpBytesResp(http.StatusOK, "video/mp2t", seg1), nil
		case "/ext_tw_video/enc/pl/master.m3u8":
			return httpBytesResp(http.StatusOK, "application/x-mpegURL", []byte(
				"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"+
					"#EXT-X-KEY:METHOD=AES-128,URI=\"https://video.twimg.com/key.bin\"\n"+
					"#EXTINF:1.000,\ns0.ts\n#EXT-X-ENDLIST\n",
			)), nil
		default:
			return httpBytesResp(http.StatusNotFound, "text/plain", []byte("not found")), nil
		}
	})

	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(http.RoundTripper) http.RoundTripper { return rt })
	mgr.SetBackoffScale(time.Millisecond)
	transport := site.XMediaTransport("", false)

	// 1. Single X HLS-only video -> completes to valid progressive video.mp4 (Gear == "hls").
	const xSingleID = "1900000000000040001"
	planSingle := WorkDownloadPlan{
		Site:         site.X,
		ItemKey:      "x:dynamic:" + xSingleID,
		TargetID:     xSingleID,
		Kind:         "dynamic",
		CanonicalURL: "https://x.com/i/web/status/" + xSingleID,
		AuthorUID:    "900040",
		AuthorName:   "X HLS Creator",
		Title:        "X HLS single video",
		Desc:         "X HLS single video",
		DurationSec:  2,
		MediaID:      "7_40001",
		HLSOnly:      true,
		HLSURLs:      []string{"https://video.twimg.com/ext_tw_video/1/pl/master.m3u8?tag=X_HLS_SECRET"},
		CoverURLs:    []string{"https://pbs.twimg.com/media/x_cov.jpg"},
		Transport:    transport,
	}
	tk1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: xSingleID, Plan: &planSingle})
	if err != nil {
		t.Fatalf("EnqueueXWork(single hls): %v", err)
	}
	done1 := waitForTaskTerminal(t, mgr, tk1.TaskID, 15*time.Second)
	if done1.Status != "completed" {
		t.Fatalf("X single HLS status = %q (%s), want completed", done1.Status, done1.ErrorMessage)
	}
	saved1, ok, err := lib.GetItem("x:dynamic:" + xSingleID)
	if err != nil || !ok || saved1.Status != "complete" || saved1.DouyinVideo == nil || saved1.DouyinVideo.Gear != hlsCachedGear {
		t.Fatalf("saved X single HLS = %+v ok=%v err=%v", saved1, ok, err)
	}
	xSum, err := InspectMP4StructureContext(context.Background(), filepath.Join(saved1.ItemDir, "video.mp4"))
	if err != nil || !xSum.MoovBeforeMdat {
		t.Fatalf("X HLS video.mp4 inspect = %+v err=%v", xSum, err)
	}
	// Recheck no_op & monotonic MP4 protection.
	if rep := EvaluateWorkPlan(saved1, planSingle, WorkEvalOptions{ItemKey: saved1.ItemKey, RawID: xSingleID}); rep.Verdict != WorkVerdictNoOp {
		t.Fatalf("X HLS recheck verdict = %v, want no_op", rep.Verdict)
	}
	progX := saved1
	dvX := *saved1.DouyinVideo
	dvX.Gear = ""
	progX.DouyinVideo = &dvX
	if rep := EvaluateWorkPlan(progX, planSingle, WorkEvalOptions{ItemKey: progX.ItemKey, RawID: xSingleID}); rep.Verdict != WorkVerdictDegraded {
		t.Fatalf("X progressive MP4 vs HLS verdict = %v, want degraded", rep.Verdict)
	}

	// 2. X encrypted HLS (#EXT-X-KEY:METHOD=AES-128) -> partial with unsupported reason, never fabricates video.mp4.
	const xEncID = "1900000000000040002"
	planEnc := planSingle
	planEnc.ItemKey = "x:dynamic:" + xEncID
	planEnc.TargetID = xEncID
	planEnc.CanonicalURL = "https://x.com/i/web/status/" + xEncID
	planEnc.HLSURLs = []string{"https://video.twimg.com/ext_tw_video/enc/pl/master.m3u8"}
	tk2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: xEncID, Plan: &planEnc})
	if err != nil {
		t.Fatalf("EnqueueXWork(enc hls): %v", err)
	}
	done2 := waitForTaskTerminal(t, mgr, tk2.TaskID, 15*time.Second)
	if done2.Status != "partial" {
		t.Fatalf("X encrypted HLS status = %q (%s), want partial", done2.Status, done2.ErrorMessage)
	}
	saved2, ok, err := lib.GetItem("x:dynamic:" + xEncID)
	if err != nil || !ok || len(saved2.Missing) == 0 || !strings.Contains(saved2.Missing[0].Reason, "加密") {
		t.Fatalf("X encrypted HLS saved item = %+v ok=%v err=%v", saved2, ok, err)
	}

	// 3. X mixed-media post (photo + HLS-only video page) -> completed with images/02.mp4.
	const xMixID = "1900000000000040003"
	planMix := WorkDownloadPlan{
		Site:         site.X,
		ItemKey:      "x:dynamic:" + xMixID,
		TargetID:     xMixID,
		Kind:         "dynamic",
		CanonicalURL: "https://x.com/i/web/status/" + xMixID,
		AuthorUID:    "900040",
		AuthorName:   "X HLS Creator",
		Title:        "X mixed HLS",
		Desc:         "X mixed HLS",
		Transport:    transport,
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "3_40003_1", ImageURLs: []string{"https://pbs.twimg.com/media/x_cov.jpg"}},
			{Index: 2, Kind: "video", MediaID: "7_40003_2", HLSOnly: true, DurationSec: 2, ImageURLs: []string{"https://pbs.twimg.com/media/x_cov.jpg"}, HLSURLs: []string{"https://video.twimg.com/ext_tw_video/1/pl/master.m3u8"}},
		},
	}
	tk3, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: xMixID, Plan: &planMix})
	if err != nil {
		t.Fatalf("EnqueueXWork(mixed hls): %v", err)
	}
	done3 := waitForTaskTerminal(t, mgr, tk3.TaskID, 15*time.Second)
	if done3.Status != "completed" {
		t.Fatalf("X mixed HLS status = %q (%s), want completed", done3.Status, done3.ErrorMessage)
	}
	saved3, ok, err := lib.GetItem("x:dynamic:" + xMixID)
	if err != nil || !ok || saved3.Status != "complete" || len(saved3.NotePages) != 2 || saved3.NotePages[1].Video != "images/02.mp4" {
		t.Fatalf("X mixed HLS saved = %+v ok=%v err=%v", saved3, ok, err)
	}
}

func TestHLSVODReviewRegressions_ProtectedLocalPreservationMultiRefreshPromoteAndEncryptedAntiLoop(t *testing.T) {
	t.Parallel()

	// 1. promoteSingleVideoPlanToSinglePage preserves HLSURLs on promoted page and clears top-level HLSURLs.
	origSingle := WorkDownloadPlan{
		Site:    site.Weibo,
		Kind:    "dynamic",
		HLSOnly: true,
		HLSURLs: []string{"https://live.video.weibocdn.com/synth/promoted.m3u8"},
	}
	promoted := promoteSingleVideoPlanToSinglePage(origSingle)
	if len(promoted.Pages) != 1 || len(promoted.Pages[0].HLSURLs) != 1 || promoted.Pages[0].HLSURLs[0] != origSingle.HLSURLs[0] || len(promoted.HLSURLs) != 0 {
		t.Fatalf("promoteSingleVideoPlanToSinglePage lost HLSURLs: pages=%+v top=%+v", promoted.Pages, promoted.HLSURLs)
	}

	coverJPG := makeWatermarkTestJPEG(t, 640, 360, color.RGBA{R: 50, G: 90, B: 180, A: 255})
	seg0 := buildSynthHLSTSH264Segment(t, 0, 30, 44100)
	seg1 := buildSynthHLSTSH264Segment(t, 90000, 30, 44100)
	seg2 := buildSynthHLSTSH264Segment(t, 180000, 30, 44100)

	var seg0Hits atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		tok := r.URL.Query().Get("tok")
		switch r.URL.Path {
		case "/large/stale_cov.jpg":
			return httpBytesResp(http.StatusForbidden, "text/plain", []byte("cover expired")), nil
		case "/large/fresh_cov.jpg":
			return httpBytesResp(http.StatusOK, "image/jpeg", coverJPG), nil
		case "/replay/v1.m3u8":
			return httpBytesResp(http.StatusOK, "application/vnd.apple.mpegurl", []byte(
				"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"+
					"#EXTINF:1.000,\ns0.ts?tok=v1\n#EXTINF:1.000,\ns1.ts?tok=v1\n#EXTINF:1.000,\ns2.ts?tok=v1\n#EXT-X-ENDLIST\n",
			)), nil
		case "/replay/v2.m3u8":
			return httpBytesResp(http.StatusOK, "application/vnd.apple.mpegurl", []byte(
				"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"+
					"#EXTINF:1.000,\ns0.ts?tok=v2\n#EXTINF:1.000,\ns1.ts?tok=v2\n#EXTINF:1.000,\ns2.ts?tok=v2\n#EXT-X-ENDLIST\n",
			)), nil
		case "/replay/v3.m3u8":
			return httpBytesResp(http.StatusOK, "application/vnd.apple.mpegurl", []byte(
				"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"+
					"#EXTINF:1.000,\ns0.ts?tok=v3\n#EXTINF:1.000,\ns1.ts?tok=v3\n#EXTINF:1.000,\ns2.ts?tok=v3\n#EXT-X-ENDLIST\n",
			)), nil
		case "/replay/enc.m3u8":
			return httpBytesResp(http.StatusOK, "application/vnd.apple.mpegurl", []byte(
				"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n"+
					"#EXT-X-KEY:METHOD=AES-128,URI=\"https://live.video.weibocdn.com/k.bin\"\n"+
					"#EXTINF:1.000,\ns0.ts\n#EXT-X-ENDLIST\n",
			)), nil
		case "/replay/s0.ts":
			seg0Hits.Add(1)
			return httpBytesResp(http.StatusOK, "video/mp2t", seg0), nil
		case "/replay/s1.ts":
			if tok != "v2" && tok != "v3" {
				return httpBytesResp(http.StatusForbidden, "text/plain", []byte("v1 expired")), nil
			}
			return httpBytesResp(http.StatusOK, "video/mp2t", seg1), nil
		case "/replay/s2.ts":
			if tok != "v3" {
				return httpBytesResp(http.StatusForbidden, "text/plain", []byte("v2 expired")), nil
			}
			return httpBytesResp(http.StatusOK, "video/mp2t", seg2), nil
		default:
			return httpBytesResp(http.StatusNotFound, "text/plain", []byte("not found")), nil
		}
	})

	mgr, lib, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(http.RoundTripper) http.RoundTripper { return rt })
	mgr.SetBackoffScale(time.Millisecond)
	wbTransport := site.WeiboMediaTransport("", false)

	// 2. Multi-hour refresh isolation: cover.jpg hits 403 at t=0 (consuming refreshOncePlan),
	//    then HLS hits 2 consecutive 403 expiries (v1 -> v2 -> v3) -> MUST succeed without
	//    restarting segment 0!
	const midMulti = "5099880000000021"
	var wbPlanCalls atomic.Int32
	mgr.RegisterWorkPlanner(&hlsTestWorkPlanner{
		siteID: site.Weibo,
		planFn: func(_ context.Context, targetID string, _ WorkPlanOptions) (WorkDownloadPlan, error) {
			n := wbPlanCalls.Add(1)
			hlsURL := "https://live.video.weibocdn.com/replay/v1.m3u8"
			switch n {
			case 1:
				// Call 1 is cover refresh (returns fresh cover + still-v1 HLS URL!).
				hlsURL = "https://live.video.weibocdn.com/replay/v1.m3u8"
			case 2:
				// Call 2 is HLS refresh #1 (v1 -> v2).
				hlsURL = "https://live.video.weibocdn.com/replay/v2.m3u8"
			default:
				// Call 3 is HLS refresh #2 (v2 -> v3).
				hlsURL = "https://live.video.weibocdn.com/replay/v3.m3u8"
			}
			return WorkDownloadPlan{
				Site:         site.Weibo,
				ItemKey:      "weibo:dynamic:" + targetID,
				TargetID:     targetID,
				Kind:         "dynamic",
				CanonicalURL: "https://weibo.com/detail/" + targetID,
				AuthorUID:    "1000000021",
				AuthorName:   "长回放测试",
				Title:        "多次续签测试",
				Desc:         "多次续签测试",
				DurationSec:  3,
				MediaID:      "1042211:multi21",
				HLSOnly:      true,
				HLSURLs:      []string{hlsURL},
				CoverURLs:    []string{"https://wx1.sinaimg.cn/large/fresh_cov.jpg"},
				Transport:    wbTransport,
			}, nil
		},
	})

	planMulti := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midMulti,
		TargetID:     midMulti,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/detail/" + midMulti,
		AuthorUID:    "1000000021",
		AuthorName:   "长回放测试",
		Title:        "多次续签测试",
		Desc:         "多次续签测试",
		DurationSec:  3,
		MediaID:      "1042211:multi21",
		HLSOnly:      true,
		HLSURLs:      []string{"https://live.video.weibocdn.com/replay/v1.m3u8"},
		CoverURLs:    []string{"https://wx1.sinaimg.cn/large/stale_cov.jpg"},
		Transport:    wbTransport,
	}
	tkMulti, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midMulti, Plan: &planMulti})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(multi refresh): %v", err)
	}
	doneMulti := waitForTaskTerminal(t, mgr, tkMulti.TaskID, 15*time.Second)
	if doneMulti.Status != "completed" {
		t.Fatalf("multi-refresh HLS status = %q (%s), want completed", doneMulti.Status, doneMulti.ErrorMessage)
	}
	if wbPlanCalls.Load() != 3 {
		t.Fatalf("expected 3 planner calls (1 cover + 2 HLS refreshes), got %d", wbPlanCalls.Load())
	}
	if seg0Hits.Load() != 1 {
		t.Fatalf("segment 0 re-fetched across refreshes: hits=%d, want 1", seg0Hits.Load())
	}
	cachedMulti, ok, err := lib.GetItem("weibo:dynamic:" + midMulti)
	if err != nil || !ok || cachedMulti.Status != "complete" || !mediaIsValid(cachedMulti, "video.mp4") {
		t.Fatalf("cached multi-refresh item = %+v ok=%v err=%v", cachedMulti, ok, err)
	}

	// 3. P0 Data Loss guard (a): recheck of HLS-cached local video.mp4 when remote returns
	//    HLSOnly=true, HLSURLs=nil (both normal and ForceOverwrite) MUST refuse degradation
	//    and preserve local video.mp4 intact (never delete it!).
	for _, force := range []bool{false, true} {
		planNoURLs := planMulti
		planNoURLs.CoverURLs = []string{"https://wx1.sinaimg.cn/large/fresh_cov.jpg"}
		planNoURLs.HLSURLs = nil
		planNoURLs.ForceOverwrite = force
		tkKeep, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midMulti, Plan: &planNoURLs})
		if err != nil {
			t.Fatalf("EnqueueWeiboWork(recheck no HLSURLs force=%v): %v", force, err)
		}
		doneKeep := waitForTaskTerminal(t, mgr, tkKeep.TaskID, 15*time.Second)
		if doneKeep.Status != "failed" {
			t.Fatalf("recheck HLS-cached item with HLSURLs=nil (force=%v) status = %q (%s), want failed degraded preserving local video", force, doneKeep.Status, doneKeep.ErrorMessage)
		}
		afterKeep, ok, err := lib.GetItem("weibo:dynamic:" + midMulti)
		if err != nil || !ok || afterKeep.Status != "complete" || !mediaIsValid(afterKeep, "video.mp4") {
			t.Fatalf("local HLS-cached video.mp4 was lost on HLSURLs=nil recheck (force=%v): %+v ok=%v err=%v", force, afterKeep, ok, err)
		}
	}

	// 4. P0 Data Loss guard (b): ForceOverwrite on protected local HLS-cached video.mp4 when
	//    remote returns encrypted HLS (or HLSURLs=nil) MUST abort degraded & preserve local video.mp4!
	planForceEnc := planMulti
	planForceEnc.CoverURLs = []string{"https://wx1.sinaimg.cn/large/fresh_cov.jpg"}
	planForceEnc.HLSURLs = []string{"https://live.video.weibocdn.com/replay/enc.m3u8"}
	planForceEnc.ForceOverwrite = true
	tkForceEnc, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midMulti, Plan: &planForceEnc})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(force enc): %v", err)
	}
	doneForceEnc := waitForTaskTerminal(t, mgr, tkForceEnc.TaskID, 15*time.Second)
	if doneForceEnc.Status != "failed" {
		t.Fatalf("ForceOverwrite with encrypted HLS should fail degraded, got %q", doneForceEnc.Status)
	}
	afterForceEnc, ok, err := lib.GetItem("weibo:dynamic:" + midMulti)
	if err != nil || !ok || afterForceEnc.Status != "complete" || !mediaIsValid(afterForceEnc, "video.mp4") {
		t.Fatalf("local video.mp4 lost after ForceOverwrite encrypted HLS: %+v ok=%v err=%v", afterForceEnc, ok, err)
	}

	// 5. P0 Data Loss guard (c) + P2 post-page encrypted reason & anti-loop:
	//    (a) New Weibo mixed post with encrypted HLS page records explicit encrypted reason (not "(blocked)").
	const midEncMix = "5099880000000022"
	planEncMix := WorkDownloadPlan{
		Site:         site.Weibo,
		ItemKey:      "weibo:dynamic:" + midEncMix,
		TargetID:     midEncMix,
		Kind:         "dynamic",
		CanonicalURL: "https://weibo.com/detail/" + midEncMix,
		AuthorUID:    "1000000021",
		AuthorName:   "混排加密测试",
		Title:        "混排加密HLS",
		Desc:         "混排加密HLS",
		Transport:    wbTransport,
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "enc_img_1", ImageURLs: []string{"https://wx1.sinaimg.cn/large/fresh_cov.jpg"}},
			{Index: 2, Kind: "video", MediaID: "1042211:enc_vid_2", HLSOnly: true, DurationSec: 3, ImageURLs: []string{"https://wx1.sinaimg.cn/large/fresh_cov.jpg"}, HLSURLs: []string{"https://live.video.weibocdn.com/replay/enc.m3u8"}},
		},
	}
	tkEncMix, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midEncMix, Plan: &planEncMix})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(enc mix): %v", err)
	}
	doneEncMix := waitForTaskTerminal(t, mgr, tkEncMix.TaskID, 15*time.Second)
	if doneEncMix.Status != "partial" {
		t.Fatalf("mixed encrypted HLS status = %q, want partial", doneEncMix.Status)
	}
	savedEncMix, ok, err := lib.GetItem("weibo:dynamic:" + midEncMix)
	if err != nil || !ok || len(savedEncMix.Missing) == 0 || !strings.Contains(savedEncMix.Missing[0].Reason, "不支持加密的 HLS") {
		t.Fatalf("mixed encrypted HLS missing reason = %+v, want explicit encrypted notice", savedEncMix.Missing)
	}
	// Anti-loop: re-evaluating encrypted HLS partial against HLS remote MUST NOT trigger safe_upgrade!
	if localNeedsRecoverableCompletion(savedEncMix, planEncMix) {
		t.Fatalf("localNeedsRecoverableCompletion(encrypted HLS vs HLS remote) = true, want false")
	}
	if rep := EvaluateWorkPlan(savedEncMix, planEncMix, WorkEvalOptions{ItemKey: savedEncMix.ItemKey, RawID: midEncMix, TrustManifestMedia: true}); (rep.Verdict != WorkVerdictNoOp && rep.Verdict != WorkVerdictTier0MetaOnly) || len(rep.SafeWorkReasons) != 0 {
		t.Fatalf("encrypted HLS partial recheck verdict = %v (safeWork=%v), want no_op/tier0_meta_only with 0 safeWork", rep.Verdict, rep.SafeWorkReasons)
	}
	// Contrast: once remote provides progressive MP4, encrypted HLS partial recovers via safe_upgrade!
	planEncRecoveredMP4 := planEncMix
	planEncRecoveredMP4.Pages = append([]PlannedNotePage(nil), planEncMix.Pages...)
	planEncRecoveredMP4.Pages[1].HLSOnly = false
	planEncRecoveredMP4.Pages[1].HLSURLs = nil
	planEncRecoveredMP4.Pages[1].VideoURLs = []string{"https://f.video.weibocdn.com/synth/recovered_enc.mp4"}
	if rep := EvaluateWorkPlan(savedEncMix, planEncRecoveredMP4, WorkEvalOptions{ItemKey: savedEncMix.ItemKey, RawID: midEncMix, TrustManifestMedia: true}); rep.Verdict != WorkVerdictSafeUpgrade {
		t.Fatalf("encrypted HLS partial with progressive MP4 verdict = %v, want safe_upgrade", rep.Verdict)
	}
	// Contrast: active-live missing (missing #EXT-X-ENDLIST) remains retryable via safe_upgrade!
	activeLivePartial := savedEncMix
	activeLivePartial.Missing = []library.MissingRecord{{Item: "images/02.mp4", Reason: "该分段流仍在直播中（缺少结束标记），不支持按点播视频缓存"}}
	if rep := EvaluateWorkPlan(activeLivePartial, planEncMix, WorkEvalOptions{ItemKey: activeLivePartial.ItemKey, RawID: midEncMix, TrustManifestMedia: true}); rep.Verdict != WorkVerdictSafeUpgrade {
		t.Fatalf("active-live partial recheck verdict = %v, want safe_upgrade", rep.Verdict)
	}

	//    (b) ForceOverwrite on a complete HLS-cached Weibo mixed post with HLSURLs=nil MUST abort
	//        degraded (never invoke empty-URL MP4 download or delete images/02.mp4!).
	const midMixProtect = "5099880000000023"
	planMixGood := planEncMix
	planMixGood.ItemKey = "weibo:dynamic:" + midMixProtect
	planMixGood.TargetID = midMixProtect
	planMixGood.CanonicalURL = "https://weibo.com/detail/" + midMixProtect
	planMixGood.Pages = append([]PlannedNotePage(nil), planEncMix.Pages...)
	planMixGood.Pages[1].HLSURLs = []string{"https://live.video.weibocdn.com/replay/v3.m3u8"}
	tkMixGood, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midMixProtect, Plan: &planMixGood})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(mix protect seed): %v", err)
	}
	if d := waitForTaskTerminal(t, mgr, tkMixGood.TaskID, 15*time.Second); d.Status != "completed" {
		t.Fatalf("seed mix protect status = %q (%s)", d.Status, d.ErrorMessage)
	}
	planMixForceEmpty := planMixGood
	planMixForceEmpty.ForceOverwrite = true
	planMixForceEmpty.Pages = append([]PlannedNotePage(nil), planMixGood.Pages...)
	planMixForceEmpty.Pages[1].HLSURLs = nil
	tkMixForceEmpty, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: midMixProtect, Plan: &planMixForceEmpty})
	if err != nil {
		t.Fatalf("EnqueueWeiboWork(mix force empty): %v", err)
	}
	if d := waitForTaskTerminal(t, mgr, tkMixForceEmpty.TaskID, 15*time.Second); d.Status != "failed" {
		t.Fatalf("ForceOverwrite mixed HLS with HLSURLs=nil should fail degraded, got %q", d.Status)
	}
	afterMixProtect, ok, err := lib.GetItem("weibo:dynamic:" + midMixProtect)
	if err != nil || !ok || afterMixProtect.Status != "complete" || !mediaIsValid(afterMixProtect, "images/02.mp4") {
		t.Fatalf("mixed HLS images/02.mp4 lost after ForceOverwrite with HLSURLs=nil: %+v ok=%v err=%v", afterMixProtect, ok, err)
	}
}
