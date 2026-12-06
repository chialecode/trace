package download

import (
	"context"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/site"
)

func TestDouyinOriginalPreProbeReusesResolvedCDNURLAndFallsBack(t *testing.T) {
	t.Parallel()
	origVideo := buildProgressiveWithoutElst(t, true, false, 96*1024)
	fallbackVideo := buildProgressiveWithoutElst(t, true, false, 16*1024)
	coverJPEG := buildSynthJPEG(t, 32, 32)

	var redirectHits atomic.Int32
	var cdnHits atomic.Int32
	var cdnBytesServed atomic.Int64
	var failSecondCDNHit atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("/aweme/v1/play/", func(w http.ResponseWriter, r *http.Request) {
		redirectHits.Add(1)
		target := "/cdn/resolved-original.mp4"
		if failSecondCDNHit.Load() {
			target = "/cdn/flaky-original.mp4"
		}
		http.Redirect(w, r, target, http.StatusFound)
	})
	mux.HandleFunc("/cdn/resolved-original.mp4", func(w http.ResponseWriter, r *http.Request) {
		cdnHits.Add(1)
		cw := &countingResponseWriter{ResponseWriter: w, count: &cdnBytesServed}
		serveRangeBytes(cw, r, origVideo, "video/mp4", 0, nil)
	})
	var flakyCDNHits atomic.Int32
	mux.HandleFunc("/cdn/flaky-original.mp4", func(w http.ResponseWriter, r *http.Request) {
		n := flakyCDNHits.Add(1)
		// Hit 1: 64 KiB pre-probe succeeds via 302.
		// Hit 2: direct continuation on resolved CDN returns 403 -> forces fallback to /aweme/v1/play/ -> hit 3 succeeds!
		if n == 2 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		serveRangeBytes(w, r, origVideo, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/cdn/fallback.mp4", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, fallbackVideo, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/img/cover.jpeg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(coverJPEG)
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_REUSE_01"
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)

	// 1. Happy path: 64 KiB pre-probe follows 302 once and byte-65536 continuation hits resolved CDN directly.
	id1 := "7630000000000000101"
	plan1 := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "video",
		TargetID:     id1,
		Title:        "原画302复测视频",
		Desc:         "原画302复测视频",
		CanonicalURL: "https://www.douyin.com/video/" + id1,
		PubTs:        1763001100,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		CoverURLs:    []string{srv.URL + "/img/cover.jpeg"},
		OriginalURLs: []string{srv.URL + "/aweme/v1/play/?video_id=synth_reuse_1"},
		VideoURLs:    []string{srv.URL + "/cdn/fallback.mp4"},
		VideoGear:    "normal_720_0",
		QualityName:  "720P",
		Codec:        "avc",
		Width:        640,
		Height:       360,
		DurationSec:  3,
		ExpectedSize: int64(len(origVideo) - 1024),
		Transport:    transport,
	}
	tk1, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id1, Plan: &plan1})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork reuse case: %v", err)
	}
	waitForTaskStatus(t, mgr, tk1.TaskID, "completed", 8*time.Second)

	if got := redirectHits.Load(); got != 1 {
		t.Fatalf("expected play redirector hit ONCE (reusing 302 CDN URL for byte-65536 continuation), got %d", got)
	}
	if got := cdnHits.Load(); got != 2 {
		t.Fatalf("expected resolved CDN hit twice (64 KiB pre-probe + remainder), got %d", got)
	}
	if got := cdnBytesServed.Load(); got != int64(len(origVideo)) {
		t.Fatalf("cdnBytesServed = %d, want exact %d (zero duplicate bytes)", got, len(origVideo))
	}
	item1, ok, err := libStore.GetItem("douyin:video:" + id1)
	if err != nil || !ok || item1.DouyinVideo == nil || item1.DouyinVideo.Gear != douyinOriginalGear {
		t.Fatalf("expected completed original video metadata, got ok=%v err=%v vi=%+v", ok, err, item1.DouyinVideo)
	}

	// 2. Fallback path: if the resolved CDN URL rejects the continuation (HTTP 403),
	//    downloader cleanly falls back to the original redirector URL and succeeds.
	redirectHits.Store(0)
	failSecondCDNHit.Store(true)

	id2 := "7630000000000000102"
	plan2 := plan1
	plan2.TargetID = id2
	plan2.CanonicalURL = "https://www.douyin.com/video/" + id2
	plan2.OriginalURLs = []string{srv.URL + "/aweme/v1/play/?video_id=synth_reuse_2"}

	tk2, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id2, Plan: &plan2})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork fallback case: %v", err)
	}
	waitForTaskStatus(t, mgr, tk2.TaskID, "completed", 8*time.Second)

	if got := redirectHits.Load(); got != 2 {
		t.Fatalf("expected 2 redirector hits on CDN fallback (pre-probe + fallback continuation), got %d", got)
	}
	item2, ok, err := libStore.GetItem("douyin:video:" + id2)
	if err != nil || !ok || item2.DouyinVideo == nil || item2.DouyinVideo.Gear != douyinOriginalGear {
		t.Fatalf("expected completed original video via fallback, got ok=%v err=%v vi=%+v", ok, err, item2.DouyinVideo)
	}
}
