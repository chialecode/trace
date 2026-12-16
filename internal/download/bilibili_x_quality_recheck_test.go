package download

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

func TestBilibiliDurlAndZeroFieldSummaryBackfill(t *testing.T) {
	t.Parallel()

	t.Run("unit_durl_and_dash_backfill_semantics", func(t *testing.T) {
		// 1. durl mode: fills Width/Height/FrameRate/Bitrate and refines default avc1/7 when MP4 is hev1.
		durlInfo := library.PartVideoInfo{
			Quality:     80,
			QualityName: "1080P 高清",
			CodecID:     7,
			Codecs:      "avc1",
		}
		backfillBilibiliPartVideoFromSummary(&durlInfo, MuxTrackSummary{
			Width:    1920,
			Height:   1080,
			FPS:      60,
			Bitrate:  4200000,
			Handlers: []string{"vide", "soun"},
			Codecs:   []string{"hev1", "mp4a"},
		}, true)
		if durlInfo.Width != 1920 || durlInfo.Height != 1080 || durlInfo.FrameRate != "60" ||
			durlInfo.Bitrate != 4200000 || durlInfo.Codecs != "hev1" || durlInfo.CodecID != 12 {
			t.Fatalf("durl backfill mismatch: got %+v", durlInfo)
		}

		// 2. DASH mode: preserves non-empty API fields and only backfills zero/empty fields.
		dashInfo := library.PartVideoInfo{
			Quality:     120,
			QualityName: "4K 超清",
			CodecID:     7,
			Codecs:      "avc1.640033",
			Width:       3840,
			Height:      2160,
			FrameRate:   "29.97",
			Bitrate:     0,
		}
		backfillBilibiliPartVideoFromSummary(&dashInfo, MuxTrackSummary{
			Width:    1920,
			Height:   1080,
			FPS:      30,
			Bitrate:  11500000,
			Handlers: []string{"vide"},
			Codecs:   []string{"avc1"},
		}, false)
		if dashInfo.Width != 3840 || dashInfo.Height != 2160 || dashInfo.FrameRate != "29.97" ||
			dashInfo.Codecs != "avc1.640033" || dashInfo.CodecID != 7 || dashInfo.Bitrate != 11500000 {
			t.Fatalf("dash backfill altered non-empty fields or missed zero bitrate: got %+v", dashInfo)
		}
	})

	t.Run("e2e_durl_download_populates_part_video_metadata", func(t *testing.T) {
		mp4Bytes := buildProgressiveMP4WithSpecs(t, 1280, 720, 60, 4096)
		var srvURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
			bvid := r.URL.Query().Get("bvid")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      81201,
					"title":    "Bilibili durl metadata backfill",
					"pic":      srvURL + "/media/cover.jpg",
					"pubdate":  1763800000,
					"duration": 1,
					"owner":    map[string]any{"mid": 81201, "name": "DurlCreator"},
					"pages": []map[string]any{
						{"cid": 8120101, "page": 1, "part": "P1", "duration": 1},
					},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality":        80,
					"accept_quality": []int{80, 64},
					"timelength":     1000,
					"durl": []map[string]any{
						{"order": 1, "length": 1000, "size": len(mp4Bytes), "url": srvURL + "/media/durl.mp4"},
					},
				},
			})
		})
		mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		})
		mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		mux.HandleFunc("/media/durl.mp4", func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "durl.mp4", time.Unix(0, 0), bytes.NewReader(mp4Bytes))
		})
		mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "image/jpeg")
			http.ServeContent(w, r, "cover.jpg", time.Unix(0, 0), bytes.NewReader(syntheticJPEG))
		})

		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		srvURL = srv.URL

		task := Task{TaskID: "durl-backfill-1", Kind: "video", Site: "bilibili", TargetID: "BV1durl000001"}
		if err := mgr.executeVideoTask(context.Background(), &task); err != nil {
			t.Fatalf("executeVideoTask(durl): %v", err)
		}
		item, ok, err := libStore.GetItem("bilibili:video:BV1durl000001")
		if err != nil || !ok || len(item.Parts) != 1 {
			t.Fatalf("GetItem = (ok=%v, err=%v, parts=%d)", ok, err, len(item.Parts))
		}
		pv := item.Parts[0].Video
		if pv.Width != 1280 || pv.Height != 720 {
			t.Fatalf("durl PartVideo dims = %dx%d, want 1280x720", pv.Width, pv.Height)
		}
		if pv.FrameRate != "60" {
			t.Fatalf("durl PartVideo FrameRate = %q, want %q", pv.FrameRate, "60")
		}
		if pv.Bitrate <= 0 {
			t.Fatalf("durl PartVideo Bitrate = %d, want > 0", pv.Bitrate)
		}
		if pv.Codecs != "avc1" || pv.CodecID != 7 {
			t.Fatalf("durl PartVideo codec = (%q, %d), want (avc1, 7)", pv.Codecs, pv.CodecID)
		}
	})
}

func TestXVideoAndMixedPostPersistProbedFPSKeepingNominalBitrate(t *testing.T) {
	t.Parallel()
	mp460 := buildProgressiveMP4WithSpecs(t, 1920, 1080, 60, 0)
	mp424 := buildProgressiveMP4WithSpecs(t, 640, 360, 24, 0)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ext_tw_video/911/pu/vid/1920x1080/single60.mp4":
			serveRangeBytes(w, r, mp460, "video/mp4", 0, nil)
		case "/ext_tw_video/912/pu/vid/1920x1080/mixed60.mp4":
			serveRangeBytes(w, r, mp460, "video/mp4", 0, nil)
		case "/tweet_video/912_gif24.mp4":
			serveRangeBytes(w, r, mp424, "video/mp4", 0, nil)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)

	const singleID = "1791257321273799101"
	planner.setWorkPlan(singleID, func(call int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + singleID,
			TargetID:     singleID,
			Kind:         "single_mp4",
			CanonicalURL: "https://x.com/synth_u/status/" + singleID,
			AuthorUID:    "911001",
			AuthorName:   "SynthX",
			Title:        "Single 60fps X video",
			Desc:         "Single 60fps X video",
			PubTs:        1763801100,
			DurationSec:  1,
			QualityName:  "1080P",
			VideoGear:    "1080P",
			Width:        1920,
			Height:       1080,
			FPS:          0,        // X API omits FPS
			Bitrate:      10368000, // X API nominal tier-cap bitrate
			MediaID:      "7_911",
			VideoURLs:    []string{"https://video.twimg.com/ext_tw_video/911/pu/vid/1920x1080/single60.mp4"},
			Transport:    site.XMediaTransport("", false),
		}, nil
	})

	task1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: singleID, Source: "manual"})
	if err != nil {
		t.Fatalf("EnqueueXWork(single): %v", err)
	}
	got1 := waitForTaskTerminal(t, mgr, task1.TaskID, 10*time.Second)
	if got1.Status != "completed" {
		t.Fatalf("single task status = %q err=%q, want completed", got1.Status, got1.ErrorMessage)
	}
	item1, ok, err := libStore.GetItem("x:dynamic:" + singleID)
	if err != nil || !ok || item1.DouyinVideo == nil {
		t.Fatalf("single GetItem = (%v, %v, dv=%v)", ok, err, item1.DouyinVideo)
	}
	if item1.DouyinVideo.FPS != 60 {
		t.Fatalf("single DouyinVideo.FPS = %d, want 60 (probed from MP4)", item1.DouyinVideo.FPS)
	}
	if item1.DouyinVideo.Bitrate != 10368000 {
		t.Fatalf("single DouyinVideo.Bitrate = %d, want 10368000 (X nominal preserved)", item1.DouyinVideo.Bitrate)
	}

	const mixedID = "1791257321273799102"
	planner.setWorkPlan(mixedID, func(call int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + mixedID,
			TargetID:     mixedID,
			Kind:         "note",
			CanonicalURL: "https://x.com/synth_u/status/" + mixedID,
			AuthorUID:    "911001",
			AuthorName:   "SynthX",
			Title:        "Mixed video and GIF X post",
			Desc:         "Mixed video and GIF X post",
			PubTs:        1763801200,
			Transport:    site.XMediaTransport("", false),
			Pages: []PlannedNotePage{
				{
					Index:       1,
					Kind:        "video",
					MediaID:     "7_912_v",
					Width:       1920,
					Height:      1080,
					DurationSec: 1,
					QualityName: "1080P",
					Gear:        "1080P",
					FPS:         0,
					Bitrate:     2176000,
					VideoURLs:   []string{"https://video.twimg.com/ext_tw_video/912/pu/vid/1920x1080/mixed60.mp4"},
				},
				{
					Index:       2,
					Kind:        "gif",
					MediaID:     "16_912_g",
					Width:       640,
					Height:      360,
					DurationSec: 1,
					FPS:         0,
					VideoURLs:   []string{"https://video.twimg.com/tweet_video/912_gif24.mp4"},
				},
			},
		}, nil
	})

	task2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: mixedID, Source: "manual"})
	if err != nil {
		t.Fatalf("EnqueueXWork(mixed): %v", err)
	}
	got2 := waitForTaskTerminal(t, mgr, task2.TaskID, 10*time.Second)
	if got2.Status != "completed" {
		t.Fatalf("mixed task status = %q err=%q, want completed", got2.Status, got2.ErrorMessage)
	}
	item2, ok, err := libStore.GetItem("x:dynamic:" + mixedID)
	if err != nil || !ok || len(item2.NotePages) != 2 {
		t.Fatalf("mixed GetItem = (%v, %v, pages=%d)", ok, err, len(item2.NotePages))
	}
	if item2.NotePages[0].VideoInfo == nil || item2.NotePages[0].VideoInfo.FPS != 60 || item2.NotePages[0].VideoInfo.Bitrate != 2176000 {
		t.Fatalf("mixed video page VideoInfo = %+v, want FPS=60 Bitrate=2176000", item2.NotePages[0].VideoInfo)
	}
	if item2.NotePages[1].VideoInfo == nil || item2.NotePages[1].VideoInfo.FPS != 24 {
		t.Fatalf("mixed GIF page VideoInfo = %+v, want FPS=24", item2.NotePages[1].VideoInfo)
	}
}

func TestXDimensionlessHighBitrateUpgradeAndPixelNonDowngradeGuard(t *testing.T) {
	t.Parallel()

	t.Run("eval_dimensionless_high_bitrate_triggers_and_converges", func(t *testing.T) {
		localSingle := library.ItemMetadata{
			Site:                 string(site.X),
			Kind:                 "dynamic",
			RawID:                "1791257321273799201",
			ItemKey:              "x:dynamic:1791257321273799201",
			Status:               "complete",
			CacheStandardVersion: library.XCacheStandardVersion,
			Media:                []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: 1024, Width: 1280, Height: 720}},
			DouyinVideo: &library.DouyinVideoInfo{
				MediaID:     "7_9201",
				File:        "video.mp4",
				Width:       1280,
				Height:      720,
				QualityName: "720P",
				Gear:        "720P",
				Bitrate:     2176000,
			},
		}
		highDimlessPlan := WorkDownloadPlan{
			Site:        site.X,
			ItemKey:     localSingle.ItemKey,
			TargetID:    localSingle.RawID,
			Kind:        "single_mp4",
			MediaID:     "7_9201",
			Width:       0,
			Height:      0,
			QualityName: "",
			VideoGear:   "",
			Bitrate:     10368000,
			VideoURLs:   []string{"https://video.twimg.com/ext_tw_video/9201/pu/vid/opaque_high.mp4"},
		}
		if !xSingleVideoNeedsUpgradeEval(localSingle, highDimlessPlan, true, true, time.Now().UTC()) {
			t.Fatal("expected dimensionless higher-bitrate X single video to require upgrade")
		}

		equalDimlessPlan := highDimlessPlan
		equalDimlessPlan.Bitrate = 2176000
		if xSingleVideoNeedsUpgradeEval(localSingle, equalDimlessPlan, true, true, time.Now().UTC()) {
			t.Fatal("expected dimensionless equal-bitrate X single video NOT to loop")
		}

		lowerTierPlan := highDimlessPlan
		lowerTierPlan.QualityName = "480P"
		lowerTierPlan.VideoGear = "480P"
		if xSingleVideoNeedsUpgradeEval(localSingle, lowerTierPlan, true, true, time.Now().UTC()) {
			t.Fatal("expected explicit lower-tier 480P plan NOT to upgrade 720P local video")
		}

		// Mixed-post video page evaluator parity.
		localPage := &library.DouyinVideoInfo{
			MediaID:     "7_9201_p1",
			File:        "images/01.mp4",
			Width:       1280,
			Height:      720,
			QualityName: "720P",
			Gear:        "720P",
			Bitrate:     2176000,
		}
		if !xNotePageVideoNeedsUpgrade(localPage, PlannedNotePage{
			Index:     1,
			Kind:      "video",
			MediaID:   "7_9201_p1",
			Bitrate:   10368000,
			VideoURLs: []string{"https://video.twimg.com/ext_tw_video/9201/pu/vid/opaque_high.mp4"},
		}) {
			t.Fatal("expected dimensionless higher-bitrate X note video page to require upgrade")
		}
		if xNotePageVideoNeedsUpgrade(localPage, PlannedNotePage{
			Index:     1,
			Kind:      "video",
			MediaID:   "7_9201_p1",
			Bitrate:   2176000,
			VideoURLs: []string{"https://video.twimg.com/ext_tw_video/9201/pu/vid/opaque_same.mp4"},
		}) {
			t.Fatal("expected dimensionless equal-bitrate X note video page NOT to loop")
		}
	})

	t.Run("e2e_upgrade_and_post_download_pixel_guard", func(t *testing.T) {
		mp4720 := buildProgressiveMP4WithSpecs(t, 1280, 720, 30, 0)
		mp41080 := buildProgressiveMP4WithSpecs(t, 1920, 1080, 60, 0)

		handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/ext_tw_video/921/pu/vid/1280x720/v1.mp4":
				serveRangeBytes(w, r, mp4720, "video/mp4", 0, nil)
			case "/ext_tw_video/921/pu/vid/opaque_1080.mp4":
				serveRangeBytes(w, r, mp41080, "video/mp4", 0, nil)
			case "/ext_tw_video/922/pu/vid/1920x1080/v1.mp4":
				serveRangeBytes(w, r, mp41080, "video/mp4", 0, nil)
			case "/ext_tw_video/922/pu/vid/opaque_downgrade720.mp4":
				serveRangeBytes(w, r, mp4720, "video/mp4", 0, nil)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
		mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
			return roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, req)
				resp := rec.Result()
				resp.Request = req
				return resp, nil
			})
		})
		planner := newFakeXSitePlanner()
		mgr.RegisterWorkPlanner(planner)

		// Case 1: 720p local upgrades to dimensionless high-bitrate 1080p MP4 and then converges to no-op.
		const upID = "1791257321273799210"
		planner.setWorkPlan(upID, func(call int) (WorkDownloadPlan, error) {
			if call == 1 {
				return WorkDownloadPlan{
					Site:         site.X,
					ItemKey:      "x:dynamic:" + upID,
					TargetID:     upID,
					Kind:         "single_mp4",
					CanonicalURL: "https://x.com/synth_u/status/" + upID,
					AuthorUID:    "920001",
					AuthorName:   "SynthX",
					Title:        "X dimensionless upgrade",
					Desc:         "X dimensionless upgrade",
					PubTs:        1763802100,
					DurationSec:  1,
					QualityName:  "720P",
					VideoGear:    "720P",
					Width:        1280,
					Height:       720,
					Bitrate:      2176000,
					MediaID:      "7_921",
					VideoURLs:    []string{"https://video.twimg.com/ext_tw_video/921/pu/vid/1280x720/v1.mp4"},
					Transport:    site.XMediaTransport("", false),
				}, nil
			}
			return WorkDownloadPlan{
				Site:         site.X,
				ItemKey:      "x:dynamic:" + upID,
				TargetID:     upID,
				Kind:         "single_mp4",
				CanonicalURL: "https://x.com/synth_u/status/" + upID,
				AuthorUID:    "920001",
				AuthorName:   "SynthX",
				Title:        "X dimensionless upgrade",
				Desc:         "X dimensionless upgrade",
				PubTs:        1763802100,
				DurationSec:  1,
				Width:        0,
				Height:       0,
				Bitrate:      10368000,
				MediaID:      "7_921",
				VideoURLs:    []string{"https://video.twimg.com/ext_tw_video/921/pu/vid/opaque_1080.mp4"},
				Transport:    site.XMediaTransport("", false),
			}, nil
		})

		t1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: upID, Source: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		if g := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second); g.Status != "completed" {
			t.Fatalf("v1 status=%q err=%q", g.Status, g.ErrorMessage)
		}
		t2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: upID, Source: "queue"})
		if err != nil {
			t.Fatal(err)
		}
		if g := waitForTaskTerminal(t, mgr, t2.TaskID, 10*time.Second); g.Status != "completed" {
			t.Fatalf("upgrade status=%q err=%q", g.Status, g.ErrorMessage)
		}
		afterUp, ok, err := libStore.GetItem("x:dynamic:" + upID)
		if err != nil || !ok || afterUp.DouyinVideo == nil {
			t.Fatalf("afterUp GetItem=(%v, %v)", ok, err)
		}
		if afterUp.DouyinVideo.Width != 1920 || afterUp.DouyinVideo.Height != 1080 || afterUp.DouyinVideo.Bitrate != 10368000 || afterUp.DouyinVideo.FPS != 60 {
			t.Fatalf("expected upgraded 1920x1080 60fps 10368000bps, got %+v", afterUp.DouyinVideo)
		}
		dimlessPlan := WorkDownloadPlan{
			Site:        site.X,
			ItemKey:     "x:dynamic:" + upID,
			TargetID:    upID,
			Kind:        "single_mp4",
			DurationSec: 1,
			Width:       0,
			Height:      0,
			Bitrate:     10368000,
			MediaID:     "7_921",
			VideoURLs:   []string{"https://video.twimg.com/ext_tw_video/921/pu/vid/opaque_1080.mp4"},
			Transport:   site.XMediaTransport("", false),
		}
		if xSingleVideoNeedsUpgrade(afterUp, dimlessPlan) {
			t.Fatal("upgraded item must converge and NOT re-trigger upgrade on same dimensionless plan")
		}

		// Case 2: 1080p local faced with dimensionless higher-bitrate 720p MP4 preserves V1 via pixel guard.
		const guardID = "1791257321273799220"
		planner.setWorkPlan(guardID, func(call int) (WorkDownloadPlan, error) {
			if call == 1 {
				return WorkDownloadPlan{
					Site:         site.X,
					ItemKey:      "x:dynamic:" + guardID,
					TargetID:     guardID,
					Kind:         "single_mp4",
					CanonicalURL: "https://x.com/synth_u/status/" + guardID,
					AuthorUID:    "920001",
					AuthorName:   "SynthX",
					Title:        "X pixel guard",
					Desc:         "X pixel guard",
					PubTs:        1763802200,
					DurationSec:  1,
					QualityName:  "1080P",
					VideoGear:    "1080P",
					Width:        1920,
					Height:       1080,
					Bitrate:      2176000,
					MediaID:      "7_922",
					VideoURLs:    []string{"https://video.twimg.com/ext_tw_video/922/pu/vid/1920x1080/v1.mp4"},
					Transport:    site.XMediaTransport("", false),
				}, nil
			}
			return WorkDownloadPlan{
				Site:         site.X,
				ItemKey:      "x:dynamic:" + guardID,
				TargetID:     guardID,
				Kind:         "single_mp4",
				CanonicalURL: "https://x.com/synth_u/status/" + guardID,
				AuthorUID:    "920001",
				AuthorName:   "SynthX",
				Title:        "X pixel guard",
				Desc:         "X pixel guard",
				PubTs:        1763802200,
				DurationSec:  1,
				Width:        0,
				Height:       0,
				Bitrate:      8000000,
				MediaID:      "7_922",
				VideoURLs:    []string{"https://video.twimg.com/ext_tw_video/922/pu/vid/opaque_downgrade720.mp4"},
				Transport:    site.XMediaTransport("", false),
			}, nil
		})

		tg1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: guardID, Source: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		if g := waitForTaskTerminal(t, mgr, tg1.TaskID, 10*time.Second); g.Status != "completed" {
			t.Fatalf("guard v1 status=%q err=%q", g.Status, g.ErrorMessage)
		}
		v1GuardItem, _, _ := libStore.GetItem("x:dynamic:" + guardID)
		v1Bytes, err := os.ReadFile(filepath.Join(v1GuardItem.ItemDir, "video.mp4"))
		if err != nil {
			t.Fatal(err)
		}

		tg2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: guardID, Source: "queue"})
		if err != nil {
			t.Fatal(err)
		}
		if g := waitForTaskTerminal(t, mgr, tg2.TaskID, 10*time.Second); g.Status != "completed" {
			t.Fatalf("guard v2 status=%q err=%q", g.Status, g.ErrorMessage)
		}
		afterGuard, _, _ := libStore.GetItem("x:dynamic:" + guardID)
		if afterGuard.DouyinVideo == nil || afterGuard.DouyinVideo.Width != 1920 || afterGuard.DouyinVideo.Height != 1080 {
			t.Fatalf("post-download pixel non-downgrade guard failed to keep 1920x1080: %+v", afterGuard.DouyinVideo)
		}
		afterGuardBytes, err := os.ReadFile(filepath.Join(afterGuard.ItemDir, "video.mp4"))
		if err != nil || !bytes.Equal(v1Bytes, afterGuardBytes) {
			t.Fatalf("post-download pixel guard altered local V1 video.mp4 bytes (err=%v)", err)
		}
	})
}

func TestXHLSOnlySkipRecordsFailedFileErrorAndPartialProgress(t *testing.T) {
	t.Parallel()
	coverJPEG := buildSynthJPEG(t, 640, 360)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/media/cover"), strings.HasPrefix(r.URL.Path, "/media/img1"):
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(coverJPEG)))
			_, _ = w.Write(coverJPEG)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	mgr, libStore, _, _, _ := setupDouyinDownloadTestEnv(t, http.NotFoundHandler(), 1)
	mgr.SetMediaTransportWrap(func(_ http.RoundTripper) http.RoundTripper {
		return roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			resp := rec.Result()
			resp.Request = req
			return resp, nil
		})
	})
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)

	findFile := func(files []TaskFileProgress, path string) (TaskFileProgress, bool) {
		for _, f := range files {
			if f.Path == path {
				return f, true
			}
		}
		return TaskFileProgress{}, false
	}

	// 1. Single video with cover + HLS-only video -> cover completed, video.mp4 failed with XHLSOnlyMissingReason, progress == 0.5.
	const singleWithCoverID = "1791257321273799301"
	planner.setWorkPlan(singleWithCoverID, func(call int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + singleWithCoverID,
			TargetID:     singleWithCoverID,
			Kind:         "single_mp4",
			CanonicalURL: "https://x.com/synth_u/status/" + singleWithCoverID,
			AuthorUID:    "930001",
			AuthorName:   "SynthX",
			Title:        "HLS-only with cover",
			Desc:         "HLS-only with cover",
			PubTs:        1763803100,
			HLSOnly:      true,
			CoverURLs:    []string{"https://pbs.twimg.com/media/cover.jpg"},
			VideoURLs:    []string{"https://video.twimg.com/amplify_video/9301/pl/master.m3u8"},
			Transport:    site.XMediaTransport("", false),
		}, nil
	})
	t1, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: singleWithCoverID, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	got1 := waitForTaskTerminal(t, mgr, t1.TaskID, 10*time.Second)
	if got1.Status != "partial" {
		t.Fatalf("single HLS-only status = %q, want partial", got1.Status)
	}
	vidFile1, ok := findFile(got1.Files, "video.mp4")
	if !ok || vidFile1.Status != "failed" || vidFile1.Error != XHLSOnlyMissingReason {
		t.Fatalf("expected failed video.mp4 file progress with XHLSOnlyMissingReason, got ok=%v file=%+v all=%+v", ok, vidFile1, got1.Files)
	}
	if got1.Progress >= 0.99 || got1.Progress <= 0 {
		t.Fatalf("expected partial progress strictly between 0 and 0.99 (cover completed, video failed), got %v files=%+v err=%q", got1.Progress, got1.Files, got1.ErrorMessage)
	}

	// 2. Single video without cover + HLS-only video -> video.mp4 failed, progress == 0.
	const singleNoCoverID = "1791257321273799302"
	planner.setWorkPlan(singleNoCoverID, func(call int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + singleNoCoverID,
			TargetID:     singleNoCoverID,
			Kind:         "single_mp4",
			CanonicalURL: "https://x.com/synth_u/status/" + singleNoCoverID,
			AuthorUID:    "930001",
			AuthorName:   "SynthX",
			Title:        "HLS-only without cover",
			Desc:         "HLS-only without cover",
			PubTs:        1763803200,
			HLSOnly:      true,
			VideoURLs:    []string{"https://video.twimg.com/amplify_video/9302/pl/master.m3u8"},
			Transport:    site.XMediaTransport("", false),
		}, nil
	})
	t2, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: singleNoCoverID, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	got2 := waitForTaskTerminal(t, mgr, t2.TaskID, 10*time.Second)
	if got2.Status != "partial" || got2.Progress != 0 {
		t.Fatalf("no-cover HLS-only status=%q progress=%v, want partial/0", got2.Status, got2.Progress)
	}
	vidFile2, ok := findFile(got2.Files, "video.mp4")
	if !ok || vidFile2.Status != "failed" || vidFile2.Error != XHLSOnlyMissingReason {
		t.Fatalf("no-cover HLS-only missing failed video.mp4 entry: ok=%v file=%+v", ok, vidFile2)
	}

	// 3. Mixed post with image + HLS-only video + HLS-only GIF -> both video/GIF slots record failed TaskFileProgress.
	const mixedHLSID = "1791257321273799303"
	planner.setWorkPlan(mixedHLSID, func(call int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + mixedHLSID,
			TargetID:     mixedHLSID,
			Kind:         "note",
			CanonicalURL: "https://x.com/synth_u/status/" + mixedHLSID,
			AuthorUID:    "930001",
			AuthorName:   "SynthX",
			Title:        "Mixed HLS-only post",
			Desc:         "Mixed HLS-only post",
			PubTs:        1763803300,
			Transport:    site.XMediaTransport("", false),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "3_9303_1", ImageURLs: []string{"https://pbs.twimg.com/media/img1.jpg"}},
				{Index: 2, Kind: "video", MediaID: "7_9303_2", HLSOnly: true, VideoURLs: []string{"https://video.twimg.com/amplify_video/9303/pl/master.m3u8"}},
				{Index: 3, Kind: "gif", MediaID: "16_9303_3", HLSOnly: true, VideoURLs: []string{"https://video.twimg.com/tweet_video/9303_gif.m3u8"}},
			},
		}, nil
	})
	t3, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: mixedHLSID, Source: "manual"})
	if err != nil {
		t.Fatal(err)
	}
	got3 := waitForTaskTerminal(t, mgr, t3.TaskID, 10*time.Second)
	if got3.Status != "partial" {
		t.Fatalf("mixed HLS-only status = %q, want partial", got3.Status)
	}
	for _, rel := range []string{"images/02.mp4", "images/03.mp4"} {
		f, ok := findFile(got3.Files, rel)
		if !ok || f.Status != "failed" || f.Error != XHLSOnlyMissingReason {
			t.Fatalf("mixed HLS-only missing failed entry for %s: ok=%v file=%+v all=%+v", rel, ok, f, got3.Files)
		}
	}
	if got3.Progress >= 0.99 {
		t.Fatalf("mixed HLS-only progress = %v, want < 0.99", got3.Progress)
	}

	// 4. Protected local partial item (cover exists, video.mp4 missing) re-cached with HLS-only -> records failed video.mp4.
	const protHLSID = "1791257321273799304"
	itemDir := filepath.Join(libStore.CacheDir(), "x", "930001", "posts", protHLSID)
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "cover.jpg"), coverJPEG, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
		Version: 1,
		Site:    string(site.X),
		Kind:    "dynamic",
		ID:      protHLSID,
		RawID:   protHLSID,
		ItemKey: "x:dynamic:" + protHLSID,
		Status:  "partial",
		URL:     "https://x.com/synth_u/status/" + protHLSID,
		Title:   "Protected partial HLS-only",
		Author:  library.ItemAuthor{UID: "930001", Name: "SynthX"},
		Media:   []library.MediaFile{{Role: "cover", Path: "cover.jpg", Bytes: int64(len(coverJPEG)), SHA256: sha256HexBytes(coverJPEG)}},
		Missing: []library.MissingRecord{{Item: "video.mp4", Reason: XHLSOnlyMissingReason}},
	}); err != nil {
		t.Fatal(err)
	}
	planner.setWorkPlan(protHLSID, func(call int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site:         site.X,
			ItemKey:      "x:dynamic:" + protHLSID,
			TargetID:     protHLSID,
			Kind:         "single_mp4",
			CanonicalURL: "https://x.com/synth_u/status/" + protHLSID,
			AuthorUID:    "930001",
			AuthorName:   "SynthX",
			Title:        "Protected partial HLS-only",
			Desc:         "Protected partial HLS-only",
			PubTs:        1763803400,
			HLSOnly:      true,
			CoverURLs:    []string{"https://pbs.twimg.com/media/cover.jpg"},
			VideoURLs:    []string{"https://video.twimg.com/amplify_video/9304/pl/master.m3u8"},
			Transport:    site.XMediaTransport("", false),
		}, nil
	})
	t4, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: protHLSID, Source: "queue"})
	if err != nil {
		t.Fatal(err)
	}
	got4 := waitForTaskTerminal(t, mgr, t4.TaskID, 10*time.Second)
	if got4.Status != "partial" {
		t.Fatalf("protected HLS-only status = %q, want partial", got4.Status)
	}
	vidFile4, ok := findFile(got4.Files, "video.mp4")
	if !ok || vidFile4.Status != "failed" || vidFile4.Error != XHLSOnlyMissingReason {
		t.Fatalf("protected HLS-only missing failed video.mp4 entry: ok=%v file=%+v all=%+v", ok, vidFile4, got4.Files)
	}
	if got4.Progress >= 0.99 {
		t.Fatalf("protected HLS-only progress = %v, want < 0.99", got4.Progress)
	}
}
