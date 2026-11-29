package service

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/douyin"
)

func synthJPEGBytes(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 60, G: 150, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func synthVP8LWebPBytes(w, h int) []byte {
	packed := uint32((w-1)&0x3FFF) | (uint32((h-1)&0x3FFF) << 14)
	vp8l := make([]byte, 12)
	vp8l[0] = 0x2f
	binary.LittleEndian.PutUint32(vp8l[1:5], packed)
	out := make([]byte, 0, 20+len(vp8l))
	out = append(out, 'R', 'I', 'F', 'F', 0, 0, 0, 0, 'W', 'E', 'B', 'P', 'V', 'P', '8', 'L', 0, 0, 0, 0)
	binary.LittleEndian.PutUint32(out[4:8], uint32(4+8+len(vp8l)))
	binary.LittleEndian.PutUint32(out[16:20], uint32(len(vp8l)))
	out = append(out, vp8l...)
	return out
}

func TestDouyinPlanner4KOriginalCapAndUnifiedStreamRanking(t *testing.T) {
	detail := &douyin.WorkDetail{
		ID:           "7630000000000000001",
		Kind:         douyin.WorkKindVideo,
		Title:        "4K原画与统一选流测试",
		Desc:         "4K原画与统一选流测试",
		Author:       douyin.AuthorSummary{SecUID: "MS4wLjABAAAA_SYNTH_PLANNER_01", Nickname: "合成作者"},
		OriginalURLs: []string{"https://aweme.snssdk.com/aweme/v1/play/?video_id=v0200fg10000plan001&ratio=default&watermark=0"},
		AvailableStreams: []douyin.SelectedVODStream{
			{
				URI: "v0200fg10000plan001", Tier: 1080, QualityLabel: "1080P", GearName: "normal_1080_30",
				Codec: "avc", Width: 1080, Height: 1920, FPS: 30, BitRate: 3500000, DataSize: 6000000,
				URLs: []string{"https://v26-web.douyinvod.com/synth/1080p30_avc.mp4"},
			},
			{
				URI: "v0200fg10000plan001", Tier: 1080, QualityLabel: "1080P", GearName: "adapt_1080_60",
				Codec: "hevc", Width: 1080, Height: 1920, FPS: 60, BitRate: 2800000, DataSize: 5200000,
				URLs: []string{"https://v26-web.douyinvod.com/synth/1080p60_hevc.mp4"},
			},
			{
				URI: "v0200fg10000plan001", Tier: 1080, QualityLabel: "1080P", GearName: "hdr_1080_30",
				Codec: "hevc", HDR: true, Width: 1080, Height: 1920, FPS: 30, BitRate: 2600000, DataSize: 4900000,
				URLs: []string{"https://v26-web.douyinvod.com/synth/1080p30_hdr.mp4"},
			},
		},
	}
	detail.Video = &detail.AvailableStreams[2]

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
	ctx := context.Background()

	// 1. VideoQuality == "best" enables OriginalURLs and picks HDR over 60fps SDR over 30fps AVC.
	planBest, err := b.buildDouyinWorkPlanFromDetail(ctx, detail, download.WorkPlanOptions{
		VideoQuality: "best",
		CodecOrder:   []string{"avc", "hevc"},
	})
	if err != nil {
		t.Fatalf("buildDouyinWorkPlanFromDetail(best): %v", err)
	}
	if len(planBest.OriginalURLs) != 1 {
		t.Fatalf("expected OriginalURLs enabled for best, got %v", planBest.OriginalURLs)
	}
	if planBest.VideoGear != "hdr_1080_30" || planBest.ExpectedSize != 4900000 {
		t.Fatalf("expected HDR stream + ExpectedSize=4900000, got gear=%q size=%d", planBest.VideoGear, planBest.ExpectedSize)
	}

	// 2. Explicit 4K cap ("2160") ALSO enables OriginalURLs so 4K cap doesn't lose 4K原画.
	plan4K, err := b.buildDouyinWorkPlanFromDetail(ctx, detail, download.WorkPlanOptions{
		VideoQuality: "2160",
		CodecOrder:   []string{"avc"},
	})
	if err != nil {
		t.Fatalf("buildDouyinWorkPlanFromDetail(2160): %v", err)
	}
	if len(plan4K.OriginalURLs) != 1 {
		t.Fatalf("expected OriginalURLs enabled for 2160 cap, got %v", plan4K.OriginalURLs)
	}

	// 3. Explicit 1080P cap still disables uncapped OriginalURLs.
	plan1080, err := b.buildDouyinWorkPlanFromDetail(ctx, detail, download.WorkPlanOptions{
		VideoQuality: "1080",
		CodecOrder:   []string{"avc"},
	})
	if err != nil {
		t.Fatalf("buildDouyinWorkPlanFromDetail(1080): %v", err)
	}
	if len(plan1080.OriginalURLs) != 0 {
		t.Fatalf("expected OriginalURLs disabled for 1080 cap, got %v", plan1080.OriginalURLs)
	}

	// 4. Without HDR, 1080p60 HEVC beats 1080p30 AVC in pickBestDouyinStream even when prefCodec == "avc".
	sdrStreams := detail.AvailableStreams[:2]
	bestSDR := pickBestDouyinStream(sdrStreams, "avc", false)
	if bestSDR.FPS != 60 || bestSDR.Codec != "hevc" {
		t.Fatalf("pickBestDouyinStream expected 1080p60 HEVC over 1080p30 AVC, got %+v", bestSDR)
	}
}

func TestDouyinBackfillV4OfflineScanInspectAndTier0AntiLoop(t *testing.T) {
	if library.DouyinCacheStandardVersion != 4 {
		t.Fatalf("DouyinCacheStandardVersion = %d, want 4", library.DouyinCacheStandardVersion)
	}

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

	const secUID = "MS4wLjABAAAA_SYNTH_DY_BF_V4_01"
	webp32 := synthVP8LWebPBytes(32, 32)
	jpg32 := historyThumbnailPNG(t, 32, 32)

	// Seed 4 v3 Douyin items:
	//   1) v3 .webp image note -> offline scan detects, inspectDouyinCachedWorkDeferred returns inspectEnqueue
	//   2) v3 already-.jpg complete note -> offline scan detects, inspectDouyinCachedWorkDeferred Tier-0 stamps v4 (no download!)
	//   3) v3 LivePhoto without VideoInfo -> inspectDouyinCachedWorkDeferred returns inspectEnqueue
	//   4) v3 partial note missing BGM -> when detail.Music.PlayURLs recovered via music.extra, returns inspectEnqueue
	saveNote := func(id string, stdVer int, imgRel string, imgBytes []byte, extraMotion bool, pages []library.NotePageRecord, missing []library.MissingRecord) library.ItemMetadata {
		t.Helper()
		dir := filepath.Join(b.lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", id)
		mf := writeVerifiedLocalFile(t, dir, imgRel, imgBytes, "image", 32, 32, 0)
		cov := writeVerifiedLocalFile(t, dir, "cover.jpg", jpg32, "cover", 32, 32, 0)
		media := []library.MediaFile{cov, mf}
		if extraMotion {
			mot := writeVerifiedLocalFile(t, dir, "images/01_live.mp4", synthWeiboMP4Bytes(t), "motion", 640, 360, 2)
			media = append(media, mot)
		}
		status := "complete"
		if len(missing) > 0 {
			status = "partial"
		}
		meta := library.ItemMetadata{
			Version:              1,
			ID:                   "dynamic:" + id,
			Site:                 "douyin",
			Kind:                 "dynamic",
			Status:               status,
			Title:                "图文 " + id,
			Desc:                 "图文 " + id,
			URL:                  "https://www.douyin.com/note/" + id,
			PubTs:                1763001000,
			CacheStandardVersion: stdVer,
			Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
			AssetIDs:             []string{"img_" + id},
			Media:                media,
			NotePages:            pages,
			Missing:              missing,
		}
		saved, sErr := b.lib.SaveItem(dir, meta)
		if sErr != nil {
			t.Fatal(sErr)
		}
		return saved
	}

	webpItem := saveNote("7630000000000000101", 3, "images/01.webp", webp32, false,
		[]library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "img_7630000000000000101", Image: "images/01.webp", Width: 32, Height: 32}}, nil)
	alreadyOKItem := saveNote("7630000000000000102", 3, "images/01.jpg", jpg32, false,
		[]library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "img_7630000000000000102", Image: "images/01.jpg", Width: 32, Height: 32}}, nil)
	livePhotoItem := saveNote("7630000000000000103", 3, "images/01.jpg", jpg32, true,
		[]library.NotePageRecord{{Index: 1, Kind: "motion", MediaID: "img_7630000000000000103:v_lp_03", Image: "images/01.jpg", Motion: "images/01_live.mp4", Width: 32, Height: 32}}, nil)
	missingBGMItem := saveNote("7630000000000000104", 3, "images/01.jpg", jpg32, false,
		[]library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "img_7630000000000000104", Image: "images/01.jpg", Width: 32, Height: 32}},
		[]library.MissingRecord{{Item: "music", Reason: "配乐无可用地址（版权或地区限制）"}})

	// Offline scan must detect all 4 < v4 Douyin items with zero network requests.
	cands, err := b.scanSiteBackfillCandidates(site.Douyin, nil)
	if err != nil {
		t.Fatalf("scanSiteBackfillCandidates: %v", err)
	}
	if len(cands) != 4 {
		t.Fatalf("scanSiteBackfillCandidates(douyin) = %d items, want 4", len(cands))
	}

	// 1. .webp local image + remote .jpeg -> inspectEnqueue!
	decWebP := b.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID:        webpItem.RawID,
		Kind:      douyin.WorkKindNote,
		Desc:      webpItem.Desc,
		Author:    douyin.AuthorSummary{SecUID: secUID, Nickname: "合成作者"},
		CoverURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/cov.jpeg"},
		Pages: []douyin.NotePage{{
			Index:     1,
			Kind:      douyin.NotePageImage,
			URI:       "img_7630000000000000101",
			Width:     32,
			Height:    32,
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p1~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.jpeg"},
		}},
	}, webpItem, CacheQueueOriginBackfill, secUID, "合成作者")
	if decWebP.action != inspectEnqueue {
		t.Fatalf("expected inspectEnqueue for v3 .webp -> .jpeg upgrade, got %v", decWebP.action)
	}

	// 2. Already-at-standard v3 .jpg note -> inspectSkipNoOp with Tier-0 postInspect stamping v4!
	decTier0 := b.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID:        alreadyOKItem.RawID,
		Kind:      douyin.WorkKindNote,
		Desc:      alreadyOKItem.Desc,
		Author:    douyin.AuthorSummary{SecUID: secUID, Nickname: "合成作者"},
		CoverURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/cov.jpeg"},
		Pages: []douyin.NotePage{{
			Index:     1,
			Kind:      douyin.NotePageImage,
			URI:       "img_7630000000000000102",
			Width:     32,
			Height:    32,
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p2.jpeg"},
		}},
	}, alreadyOKItem, CacheQueueOriginBackfill, secUID, "合成作者")
	if decTier0.action != inspectSkipNoOp || decTier0.postInspect == nil {
		t.Fatalf("expected Tier-0 stamp (inspectSkipNoOp + postInspect), got action=%v postInspect=%v", decTier0.action, decTier0.postInspect != nil)
	}
	decTier0.postInspect()
	stamped, ok, _ := b.lib.GetItem(alreadyOKItem.ItemKey)
	if !ok || stamped.CacheStandardVersion != 4 {
		t.Fatalf("expected Tier-0 stamped v4, got ok=%v std=%d", ok, stamped.CacheStandardVersion)
	}

	// Once stamped v4, even a .webp item that couldn't upgrade must NOT loop forever on re-inspection!
	v4WebP := webpItem
	v4WebP.CacheStandardVersion = library.DouyinCacheStandardVersion
	decV4AntiLoop := b.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID:        v4WebP.RawID,
		Kind:      douyin.WorkKindNote,
		Desc:      v4WebP.Desc,
		Author:    douyin.AuthorSummary{SecUID: secUID, Nickname: "合成作者"},
		CoverURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/cov.jpeg"},
		Pages: []douyin.NotePage{{
			Index:     1,
			Kind:      douyin.NotePageImage,
			URI:       "img_7630000000000000101",
			Width:     32,
			Height:    32,
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p1.jpeg"},
		}},
	}, v4WebP, CacheQueueOriginBackfill, secUID, "合成作者")
	if decV4AntiLoop.action != inspectSkipNoOp {
		t.Fatalf("expected v4 item not to loop on same-resolution re-inspect, got %v", decV4AntiLoop.action)
	}

	// 3. v3 LivePhoto with nil VideoInfo -> inspectEnqueue!
	decLP := b.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID:        livePhotoItem.RawID,
		Kind:      douyin.WorkKindNote,
		Desc:      livePhotoItem.Desc,
		Author:    douyin.AuthorSummary{SecUID: secUID, Nickname: "合成作者"},
		CoverURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/cov.jpeg"},
		Pages: []douyin.NotePage{{
			Index:     1,
			Kind:      douyin.NotePageLivePhoto,
			URI:       "img_7630000000000000103",
			Width:     32,
			Height:    32,
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p3.jpeg"},
			VideoStream: &douyin.SelectedVODStream{
				URI: "v_lp_03", Width: 1080, Height: 1440, FPS: 30, BitRate: 2000000,
				URLs: []string{"https://v26-web.douyinvod.com/synth/lp3.mp4"},
			},
			OriginalURLs: []string{"https://aweme.snssdk.com/aweme/v1/play/?video_id=v0200fg10000lp0003&ratio=default&watermark=0"},
		}},
	}, livePhotoItem, CacheQueueOriginBackfill, secUID, "合成作者")
	if decLP.action != inspectEnqueue {
		t.Fatalf("expected inspectEnqueue for v3 LivePhoto without VideoInfo, got %v", decLP.action)
	}

	// 4. Missing BGM now recoverable (e.g. via music.extra) -> inspectEnqueue!
	decBGM := b.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
		ID:        missingBGMItem.RawID,
		Kind:      douyin.WorkKindNote,
		Desc:      missingBGMItem.Desc,
		Author:    douyin.AuthorSummary{SecUID: secUID, Nickname: "合成作者"},
		CoverURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/cov.jpeg"},
		Pages: []douyin.NotePage{{
			Index:     1,
			Kind:      douyin.NotePageImage,
			URI:       "img_7630000000000000104",
			Width:     32,
			Height:    32,
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p4.jpeg"},
		}},
		Music: &douyin.MusicInfo{
			ID:       "7630000000000000999",
			Title:    "补全配乐",
			PlayURLs: []string{"https://sf3-cdn-tos.douyinstatic.com/obj/ies-music/extra_bgm.m4a"},
		},
	}, missingBGMItem, CacheQueueOriginBackfill, secUID, "合成作者")
	if decBGM.action != inspectEnqueue {
		t.Fatalf("expected inspectEnqueue for recoverable missing BGM, got %v", decBGM.action)
	}

	// Re-scan after Tier-0 stamped item #2: only 3 items remain < v4!
	candsAfter, err := b.scanSiteBackfillCandidates(site.Douyin, nil)
	if err != nil {
		t.Fatalf("scanSiteBackfillCandidates after Tier-0: %v", err)
	}
	if len(candsAfter) != 3 {
		t.Fatalf("expected 3 remaining < v4 candidates after Tier-0 stamp, got %d", len(candsAfter))
	}
}

func TestDouyinBackfillV4EndToEndWebPNoteUpgradesToJPEGAndStops(t *testing.T) {
	clock := newFakeQueueClock(time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC))
	webp32 := synthVP8LWebPBytes(32, 32)
	jpeg32 := synthJPEGBytes(t, 32, 32)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_E2E_V4"
	const awemeID = "7630000000000000901"

	var dySrv *httptest.Server
	dySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status_code":0,"user":{"uid":"8801","sec_uid":%q,"nickname":"抖音测试号"}}`, secUID)
		case "/aweme/v1/web/aweme/detail/":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status_code": 0,
				"aweme_detail": map[string]any{
					"aweme_id":    awemeID,
					"aweme_type":  68,
					"desc":        "历史WebP图集E2E补全",
					"create_time": 1763001000,
					"author":      map[string]any{"uid": "8801", "sec_uid": secUID, "nickname": "合成作者"},
					"images": []map[string]any{{
						"uri":    "tos_e2e_p1",
						"width":  32,
						"height": 32,
						"url_list": []string{
							dySrv.URL + "/img/p1~tplv-dy-aweme-images:q75.webp",
							dySrv.URL + "/img/p1~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.jpeg",
						},
					}},
				},
			})
		case "/img/p1~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.jpeg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpeg32)
		default:
			http.NotFound(w, r)
		}
	}))
	defer dySrv.Close()

	loc := testLocations(t)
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
			},
			MinInterval: -1, JitterMax: -1, AllowLocalhost: true,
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
	if _, err := b.LoginWithCookie(ctx, "douyin", "sessionid=synth_dy_e2e; ttwid=ttwid_e2e", ""); err != nil {
		t.Fatal(err)
	}

	// Seed a historical v3 Douyin image note with images/01.webp and cover.webp.
	itemDir := filepath.Join(b.lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)
	imgMF := writeVerifiedLocalFile(t, itemDir, "images/01.webp", webp32, "image", 32, 32, 0)
	covMF := writeVerifiedLocalFile(t, itemDir, "cover.webp", webp32, "cover", 32, 32, 0)
	if _, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + awemeID,
		Site:                 "douyin",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "历史WebP图集E2E补全",
		Desc:                 "历史WebP图集E2E补全",
		URL:                  "https://www.douyin.com/note/" + awemeID,
		PubTs:                1763001000,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
		AssetIDs:             []string{"tos_e2e_p1"},
		Media:                []library.MediaFile{covMF, imgMF},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "image", MediaID: "tos_e2e_p1", Image: "images/01.webp", Width: 32, Height: 32}},
	}); err != nil {
		t.Fatal(err)
	}

	b.queue.Start(ctx)
	tasks, err := b.StartBackfill(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].Site != "douyin" {
		t.Fatalf("StartBackfill = %+v, err=%v; want 1 douyin task", tasks, err)
	}
	dur, _ := clock.WaitForPendingTimer(t, 10*time.Second)
	clock.Advance(dur)
	waitQueuePredicate(t, b, tasks[0].ID, "douyin v4 backfill completed", func(qt CacheQueueTask) bool {
		return qt.Status == CacheQueueCompleted
	})

	after, ok, err := b.GetLibraryItem("douyin:dynamic:" + awemeID)
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem after backfill: ok=%v err=%v", ok, err)
	}
	if after.CacheStandardVersion != library.DouyinCacheStandardVersion {
		t.Fatalf("CacheStandardVersion = %d, want %d", after.CacheStandardVersion, library.DouyinCacheStandardVersion)
	}
	if len(after.NotePages) != 1 || after.NotePages[0].Image != "images/01.jpg" {
		t.Fatalf("expected upgraded images/01.jpg, got %+v", after.NotePages)
	}
	if _, statErr := os.Stat(filepath.Join(itemDir, "images", "01.webp")); !os.IsNotExist(statErr) {
		t.Fatalf("expected old images/01.webp removed atomically, statErr=%v", statErr)
	}
	if sum, sErr := b.BackfillSummary(); sErr != nil || sum.DouyinItems != 0 {
		t.Fatalf("expected 0 remaining Douyin backfill candidates after v4 upgrade, got sum=%+v err=%v", sum, sErr)
	}
}
