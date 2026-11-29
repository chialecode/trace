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
	"sync/atomic"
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
	if library.DouyinCacheStandardVersion != 5 {
		t.Fatalf("DouyinCacheStandardVersion = %d, want 5", library.DouyinCacheStandardVersion)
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
	if !ok || stamped.CacheStandardVersion != library.DouyinCacheStandardVersion {
		t.Fatalf("expected Tier-0 stamped v%d, got ok=%v std=%d", library.DouyinCacheStandardVersion, ok, stamped.CacheStandardVersion)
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
							dySrv.URL + "/img/p1~tplv-dy-aweme-images:q75.jpeg",
						},
					}},
				},
			})
		case "/img/p1~tplv-dy-aweme-images:q75.jpeg":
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

func TestDouyinMixedNoteVideoSmallerCoverAtV4AntiLoopAndWidescreenCompare(t *testing.T) {
	loc := testLocations(t)
	b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	const secUID = "MS4wLjABAAAA_SYNTH_DY_MIX_COVER01"
	const awemeID = "7630000000000000955"
	cover32 := synthJPEGBytes(t, 32, 32)
	webp32 := synthVP8LWebPBytes(32, 32)

	// 1. v4 mixed-note video page (1080x1920 video + smaller 32x32 on-disk cover, simulating
	//    1080x1920 video + 720x1280 cover): must return inspectSkipNoOp with ZERO infinite loop!
	itemDir := filepath.Join(b.lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)
	covMF := writeVerifiedLocalFile(t, itemDir, "images/01.jpg", cover32, "image", 32, 32, 0)
	vidMF := writeVerifiedLocalFile(t, itemDir, "images/01.mp4", []byte("synth-mp4-placeholder"), "video", 1080, 1920, 8)
	savedV4, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + awemeID,
		Site:                 "douyin",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "混排视频小封面防循环",
		Desc:                 "混排视频小封面防循环",
		URL:                  "https://www.douyin.com/note/" + awemeID,
		PubTs:                1763002000,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
		AssetIDs:             []string{"vid_mix_01"},
		Media:                []library.MediaFile{covMF, vidMF},
		NotePages: []library.NotePageRecord{{
			Index:     1,
			Kind:      "video",
			MediaID:   "vid_mix_01",
			Cover:     "images/01.jpg",
			Video:     "images/01.mp4",
			Width:     1080,
			Height:    1920,
			VideoInfo: &library.DouyinVideoInfo{MediaID: "vid_mix_01", File: "images/01.mp4", Width: 1080, Height: 1920, FPS: 30, Bitrate: 2500000, OriginalState: "unavailable"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteMix := douyin.WorkDetail{
		ID:     awemeID,
		Kind:   douyin.WorkKindNote,
		Desc:   savedV4.Desc,
		Author: douyin.AuthorSummary{SecUID: secUID, Nickname: "合成作者"},
		Pages: []douyin.NotePage{{
			Index:     1,
			Kind:      douyin.NotePageVideo,
			URI:       "vid_mix_01",
			Width:     1080, // even if API reported video container dims on the slide node
			Height:    1920,
			ImageURLs: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/mix_cover.jpeg"},
			VideoStream: &douyin.SelectedVODStream{
				URI: "vid_mix_01", Tier: 1080, Width: 1080, Height: 1920, FPS: 30, BitRate: 2500000,
				URLs: []string{"https://v26-web.douyinvod.com/synth/mix_vid.mp4"},
			},
			OriginalURLs: []string{"https://aweme.snssdk.com/aweme/v1/play/?video_id=vid_mix_01&ratio=default&watermark=0"},
		}},
	}
	decV4 := b.inspectDouyinCachedWorkDeferred(remoteMix, savedV4, CacheQueueOriginBackfill, secUID, "合成作者")
	if decV4.action != inspectSkipNoOp {
		t.Fatalf("v4 mixed-note video with smaller cover must NOT loop inspectEnqueue, got %+v", decV4)
	}

	// 2. Same mixed-note video at v3 with .webp cover -> MUST still enqueue to upgrade .webp -> .jpeg!
	v3Dir := filepath.Join(b.lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", "7630000000000000956")
	webpCovMF := writeVerifiedLocalFile(t, v3Dir, "images/01.webp", webp32, "image", 32, 32, 0)
	v3VidMF := writeVerifiedLocalFile(t, v3Dir, "images/01.mp4", []byte("synth-mp4-placeholder"), "video", 1080, 1920, 8)
	savedV3, err := b.lib.SaveItem(v3Dir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:7630000000000000956",
		Site:                 "douyin",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "混排视频WebP封面升级",
		Desc:                 "混排视频WebP封面升级",
		URL:                  "https://www.douyin.com/note/7630000000000000956",
		PubTs:                1763002100,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
		AssetIDs:             []string{"vid_mix_01"},
		Media:                []library.MediaFile{webpCovMF, v3VidMF},
		NotePages: []library.NotePageRecord{{
			Index:     1,
			Kind:      "video",
			MediaID:   "vid_mix_01",
			Cover:     "images/01.webp",
			Video:     "images/01.mp4",
			Width:     1080,
			Height:    1920,
			VideoInfo: &library.DouyinVideoInfo{MediaID: "vid_mix_01", File: "images/01.mp4", Width: 1080, Height: 1920, FPS: 30, Bitrate: 2500000, OriginalState: "unavailable"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	remoteV3 := remoteMix
	remoteV3.ID = "7630000000000000956"
	remoteV3.Desc = savedV3.Desc
	decV3 := b.inspectDouyinCachedWorkDeferred(remoteV3, savedV3, CacheQueueOriginBackfill, secUID, "合成作者")
	if decV3.action != inspectEnqueue {
		t.Fatalf("v3 mixed-note video with .webp cover must still trigger inspectEnqueue, got %+v", decV3)
	}

	// 3. Cinema-widescreen resolution comparison stays aligned with ClassifyResolutionTier & pixel area.
	if cmp := compareDouyinVideoResolution(1280, 720, "normal_720", 1920, 816, 1080, "normal_816"); cmp <= 0 {
		t.Fatalf("expected 1920x816 cinema 1080P > 1280x720 720P, got %d", cmp)
	}
	if cmp := compareDouyinVideoResolution(1280, 960, "", 1920, 816, 1080, ""); cmp <= 0 {
		t.Fatalf("expected 1920x816 (1.57M px, 1080P) > 1280x960 (1.23M px, 1080P) instead of false short-edge downgrade, got %d", cmp)
	}
	if cmp := compareDouyinVideoResolution(1920, 816, "", 1280, 960, 1080, ""); cmp >= 0 {
		t.Fatalf("expected 1280x960 (fewer pixels) treated as degraded vs 1920x816, got %d", cmp)
	}
}

func TestDouyinBackfillV5LivePhotoLyingDimsUpgradeDowngradeGuardAndTier0Sync(t *testing.T) {
	clock := newFakeQueueClock(time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC))
	// 128x224 on disk vs lying API 64x112 (exact 2:1 ratio matching real 2160x3840 vs 1080x1920).
	hiResWebP := synthVP8LWebPBytes(128, 224)
	hiResJPEG := synthJPEGBytes(t, 128, 224)
	lowResJPEG := synthJPEGBytes(t, 64, 112)
	motionMP4 := synthWeiboMP4Bytes(t)

	const (
		secUID     = "MS4wLjABAAAA_SYNTH_DY_E2E_V5"
		idUpgrade  = "7630000000000001001" // v4 LivePhoto .webp (128x224) + real 128x224 .jpeg -> upgrades to .jpg + v5
		idRollback = "7630000000000001002" // v4 LivePhoto .webp (128x224) + downgraded 64x112 .jpeg -> keeps .webp + true dims + v5
		idTier0    = "7630000000000001003" // v4 LivePhoto already .jpg (128x224) with stale 64x112 dims -> Tier-0 fixes dims + v5 (0 img fetches)
	)

	var tier0ImgHits atomic.Int32
	var dySrv *httptest.Server
	makeLivePhotoDetail := func(awemeID, jpegPath, desc string) map[string]any {
		return map[string]any{
			"status_code": 0,
			"aweme_detail": map[string]any{
				"aweme_id":    awemeID,
				"aweme_type":  68,
				"desc":        desc,
				"create_time": 1763003000,
				"author":      map[string]any{"uid": "8805", "sec_uid": secUID, "nickname": "合成作者"},
				"images": []map[string]any{{
					"uri":             "tos_v5_" + awemeID,
					"width":           64,  // lying API preview width
					"height":          112, // lying API preview height
					"live_photo_type": 1,
					"clip_type":       5,
					"url_list": []string{
						dySrv.URL + "/img/" + awemeID + "~tplv-dy-aweme-images:q75.webp",
						dySrv.URL + jpegPath,
					},
					"video": map[string]any{
						"duration": 2000,
						"play_addr": map[string]any{
							"uri":      "vid_lp_" + awemeID,
							"width":    640,
							"height":   360,
							"url_list": []string{dySrv.URL + "/live/" + awemeID + ".mp4"},
						},
					},
				}},
			},
		}
	}
	dySrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status_code":0,"user":{"uid":"8805","sec_uid":%q,"nickname":"抖音测试号"}}`, secUID)
		case "/aweme/v1/web/aweme/detail/":
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("aweme_id") {
			case idUpgrade:
				_ = json.NewEncoder(w).Encode(makeLivePhotoDetail(idUpgrade, "/img/upgrade~tplv-dy-aweme-images:q75.jpeg", "实况v4升v5升级"))
			case idRollback:
				_ = json.NewEncoder(w).Encode(makeLivePhotoDetail(idRollback, "/img/downgrade~tplv-dy-aweme-images:q75.jpeg", "实况v4升v5防降级"))
			case idTier0:
				_ = json.NewEncoder(w).Encode(makeLivePhotoDetail(idTier0, "/img/tier0~tplv-dy-aweme-images:q75.jpeg", "实况v4升v5纯尺寸修复"))
			default:
				http.NotFound(w, r)
			}
		case "/img/upgrade~tplv-dy-aweme-images:q75.jpeg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(hiResJPEG)
		case "/img/downgrade~tplv-dy-aweme-images:q75.jpeg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(lowResJPEG)
		case "/img/tier0~tplv-dy-aweme-images:q75.jpeg":
			tier0ImgHits.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(hiResJPEG)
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
	if _, err := b.LoginWithCookie(ctx, "douyin", "sessionid=synth_dy_e2e_v5; ttwid=ttwid_e2e_v5", ""); err != nil {
		t.Fatal(err)
	}

	seedV4LivePhoto := func(awemeID, desc, imgRel string, imgBytes []byte) string {
		t.Helper()
		dir := filepath.Join(b.lib.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)
		covMF := writeVerifiedLocalFile(t, dir, "cover.jpg", hiResJPEG, "cover", 64, 112, 0) // stale lying API dims!
		imgMF := writeVerifiedLocalFile(t, dir, imgRel, imgBytes, "image", 64, 112, 0)       // stale lying API dims!
		imgMF.Motion = "images/01_live.mp4"
		motMF := writeVerifiedLocalFile(t, dir, "images/01_live.mp4", motionMP4, "motion", 640, 360, 2)
		mediaID := "tos_v5_" + awemeID + ":vid_lp_" + awemeID
		if _, err := b.lib.SaveItem(dir, library.ItemMetadata{
			Version:              1,
			ID:                   "dynamic:" + awemeID,
			Site:                 "douyin",
			Kind:                 "dynamic",
			Status:               "complete",
			Title:                desc,
			Desc:                 desc,
			URL:                  "https://www.douyin.com/note/" + awemeID,
			PubTs:                1763003000,
			CacheStandardVersion: 4,
			Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
			AssetIDs:             []string{mediaID},
			Media:                []library.MediaFile{covMF, imgMF, motMF},
			NotePages: []library.NotePageRecord{{
				Index: 1, Kind: "motion", MediaID: mediaID, Image: imgRel, Motion: "images/01_live.mp4", Width: 64, Height: 112, Duration: 2,
				VideoInfo: &library.DouyinVideoInfo{MediaID: mediaID, File: "images/01_live.mp4", Width: 640, Height: 360, FPS: 30, Bitrate: 1200000, OriginalState: "unavailable"},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	dirUpgrade := seedV4LivePhoto(idUpgrade, "实况v4升v5升级", "images/01.webp", hiResWebP)
	dirRollback := seedV4LivePhoto(idRollback, "实况v4升v5防降级", "images/01.webp", hiResWebP)
	_ = seedV4LivePhoto(idTier0, "实况v4升v5纯尺寸修复", "images/01.jpg", hiResJPEG)

	// Offline scan immediately picks up all 3 v4 Live Photo items.
	cands, err := b.scanSiteBackfillCandidates(site.Douyin, nil)
	if err != nil || len(cands) != 3 {
		t.Fatalf("scanSiteBackfillCandidates(douyin) = %d items (err=%v), want 3", len(cands), err)
	}

	b.queue.Start(ctx)
	tasks, err := b.StartBackfill(ctx)
	if err != nil || len(tasks) != 1 || tasks[0].Site != "douyin" {
		t.Fatalf("StartBackfill = %+v, err=%v; want 1 douyin task", tasks, err)
	}
	// Advance fake clock until the single douyin site_backfill queue completes all 3 items.
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var done bool
		for _, qt := range b.ListCacheQueue() {
			if qt.ID == tasks[0].ID && qt.Status == CacheQueueCompleted {
				done = true
				break
			}
		}
		if done {
			break
		}
		if clock.ActiveTimerCount() > 0 {
			dur, _ := clock.WaitForPendingTimer(t, 2*time.Second)
			clock.Advance(dur)
		} else {
			time.Sleep(15 * time.Millisecond)
		}
	}
	waitQueuePredicate(t, b, tasks[0].ID, "douyin v5 backfill completed", func(qt CacheQueueTask) bool {
		return qt.Status == CacheQueueCompleted
	})

	// 1. Upgraded Live Photo: .webp -> .jpg, true 128x224 in Media & NotePages, v5, old .webp removed.
	gotUpg, ok, err := b.GetLibraryItem("douyin:dynamic:" + idUpgrade)
	if err != nil || !ok || len(gotUpg.NotePages) != 1 {
		t.Fatalf("GetLibraryItem(upgrade): ok=%v err=%v", ok, err)
	}
	if gotUpg.Version != 1 || gotUpg.CacheStandardVersion != 5 || gotUpg.NotePages[0].Image != "images/01.jpg" || gotUpg.NotePages[0].Width != 128 || gotUpg.NotePages[0].Height != 224 {
		t.Fatalf("upgraded LivePhoto mismatch: ver=%d std=%d page=%+v", gotUpg.Version, gotUpg.CacheStandardVersion, gotUpg.NotePages[0])
	}
	if mf, found := findMediaPathFile(gotUpg.Media, "images/01.jpg"); !found || mf.Width != 128 || mf.Height != 224 {
		t.Fatalf("upgraded MediaFile expected 128x224, got found=%v mf=%+v", found, mf)
	}
	if _, statErr := os.Stat(filepath.Join(dirUpgrade, "images", "01.webp")); !os.IsNotExist(statErr) {
		t.Fatalf("expected old images/01.webp removed, statErr=%v", statErr)
	}

	// 2. Downgrade-protected Live Photo: keeps local 128x224 .webp, true 128x224 in Media & NotePages, stamped v5.
	gotRB, ok, err := b.GetLibraryItem("douyin:dynamic:" + idRollback)
	if err != nil || !ok || len(gotRB.NotePages) != 1 {
		t.Fatalf("GetLibraryItem(rollback): ok=%v err=%v", ok, err)
	}
	if gotRB.CacheStandardVersion != 5 || gotRB.NotePages[0].Image != "images/01.webp" || gotRB.NotePages[0].Width != 128 || gotRB.NotePages[0].Height != 224 {
		t.Fatalf("rollback LivePhoto mismatch: std=%d page=%+v", gotRB.CacheStandardVersion, gotRB.NotePages[0])
	}
	if raw, rErr := os.ReadFile(filepath.Join(dirRollback, "images", "01.webp")); rErr != nil || !bytes.Equal(raw, hiResWebP) {
		t.Fatalf("rollback local .webp bytes altered: err=%v len=%d", rErr, len(raw))
	}

	// 3. Tier-0 already-.jpg Live Photo: 0 image downloads, true 128x224 synced, stamped v5.
	gotT0, ok, err := b.GetLibraryItem("douyin:dynamic:" + idTier0)
	if err != nil || !ok || len(gotT0.NotePages) != 1 {
		t.Fatalf("GetLibraryItem(tier0): ok=%v err=%v", ok, err)
	}
	if gotT0.CacheStandardVersion != 5 || gotT0.NotePages[0].Image != "images/01.jpg" || gotT0.NotePages[0].Width != 128 || gotT0.NotePages[0].Height != 224 {
		t.Fatalf("tier0 LivePhoto mismatch: std=%d page=%+v", gotT0.CacheStandardVersion, gotT0.NotePages[0])
	}
	if covMF, found := findMediaPathFile(gotT0.Media, "cover.jpg"); !found || covMF.Width != 128 || covMF.Height != 224 {
		t.Fatalf("tier0 cover.jpg expected synced 128x224, got found=%v mf=%+v", found, covMF)
	}
	if tier0ImgHits.Load() != 0 {
		t.Fatalf("expected 0 image downloads for already-.jpg Tier-0 item, got %d", tier0ImgHits.Load())
	}

	// Zero false conflicts & zero remaining backfill candidates.
	if conflicts, cErr := b.ListCacheConflicts(); cErr != nil || len(conflicts) != 0 {
		t.Fatalf("expected 0 conflicts after v5 backfill, got conflicts=%+v err=%v", conflicts, cErr)
	}
	if sum, sErr := b.BackfillSummary(); sErr != nil || sum.DouyinItems != 0 {
		t.Fatalf("expected 0 remaining Douyin backfill candidates at v5, got sum=%+v err=%v", sum, sErr)
	}

	// Re-inspecting both upgraded .jpg AND rollback-retained .webp at v5 MUST return inspectSkipNoOp (zero loop!).
	for _, item := range []library.ItemMetadata{gotUpg, gotRB} {
		dec := b.inspectDouyinCachedWorkDeferred(douyin.WorkDetail{
			ID:     item.RawID,
			Kind:   douyin.WorkKindNote,
			Desc:   item.Desc,
			Author: douyin.AuthorSummary{SecUID: secUID, Nickname: "合成作者"},
			Pages: []douyin.NotePage{{
				Index:  1,
				Kind:   douyin.NotePageLivePhoto,
				URI:    "tos_v5_" + item.RawID,
				Width:  64,
				Height: 112,
				ImageURLs: []string{
					dySrv.URL + "/img/upgrade~tplv-dy-aweme-images:q75.jpeg",
					dySrv.URL + "/img/" + item.RawID + "~tplv-dy-aweme-images:q75.webp",
				},
				VideoStream: &douyin.SelectedVODStream{
					URI: "vid_lp_" + item.RawID, Width: 640, Height: 360, FPS: 30, BitRate: 1200000,
					URLs: []string{dySrv.URL + "/live/" + item.RawID + ".mp4"},
				},
			}},
		}, item, CacheQueueOriginBackfill, secUID, "合成作者")
		if dec.action != inspectSkipNoOp || dec.postInspect != nil {
			t.Fatalf("v5 item %s must converge to inspectSkipNoOp with nil postInspect, got action=%v postInspect=%v", item.RawID, dec.action, dec.postInspect != nil)
		}
	}
}
