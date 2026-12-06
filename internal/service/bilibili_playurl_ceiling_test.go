package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestBilibiliPartStreamAtCeilingResolutionAwareCaps(t *testing.T) {
	t.Parallel()
	probed := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC).Format(time.RFC3339)
	cfg2160 := settings.DownloadSettings{VideoQuality: "2160"}
	cfg1080 := settings.DownloadSettings{VideoQuality: "1080"}
	cfgBest := settings.DownloadSettings{VideoQuality: "best"}

	// 1. 4K DoVi cached under 2160 cap when 8K exists -> at ceiling under 2160, NOT under best.
	p4kDoVi := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 126, Width: 3840, Height: 2160},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 127, BestAudio: 30280, Returned: []int{127, 126, 120, 116, 80}, ProbedAt: probed},
	}
	if !bilibiliPartStreamAtCeiling(p4kDoVi, cfg2160) {
		t.Fatal("4K DoVi must be at ceiling under VideoQuality=2160 even when 8K exists")
	}
	if bilibiliPartStreamAtCeiling(p4kDoVi, cfgBest) {
		t.Fatal("4K DoVi must NOT be at ceiling under VideoQuality=best when 8K exists")
	}

	// 2. 4K SDR cached under 2160 cap when 4K DoVi exists -> NOT at ceiling (can upgrade to 4K DoVi).
	p4kSDR := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 120, Width: 3840, Height: 2160},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 126, BestAudio: 30280, Returned: []int{126, 120, 116, 80}, ProbedAt: probed},
	}
	if bilibiliPartStreamAtCeiling(p4kSDR, cfg2160) {
		t.Fatal("4K SDR must NOT be at ceiling under VideoQuality=2160 when 4K DoVi exists")
	}

	// 3. 1080p DoVi unprobed under 2160 cap -> NOT at ceiling (only 1080p, might have 4K).
	p1080DoViUnprobed := library.VideoPartRecord{
		Video: library.PartVideoInfo{Quality: 126, Width: 1920, Height: 1080},
		Audio: library.PartAudioInfo{Quality: 30280},
	}
	if bilibiliPartStreamAtCeiling(p1080DoViUnprobed, cfg2160) {
		t.Fatal("unprobed 1080p DoVi must NOT be treated as 2160 ceiling")
	}
	if !bilibiliPartStreamAtCeiling(p1080DoViUnprobed, cfg1080) {
		t.Fatal("1080p DoVi MUST satisfy 1080 ceiling")
	}

	// 4. 1080P60 under 1080 cap: at ceiling on 4K DoVi video, NOT at ceiling on 1080p DoVi video.
	p1080On4kDoVi := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 116, Width: 1920, Height: 1080},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 126, BestAudio: 30280, Returned: []int{126, 120, 116, 80}, ProbedAt: probed},
	}
	if !bilibiliPartStreamAtCeiling(p1080On4kDoVi, cfg1080) {
		t.Fatal("1080P60 on a 4K DoVi video must be at ceiling under VideoQuality=1080")
	}
	p1080On1080DoVi := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 116, Width: 1920, Height: 1080},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 126, BestAudio: 30280, Returned: []int{126, 116, 80}, ProbedAt: probed},
	}
	if bilibiliPartStreamAtCeiling(p1080On1080DoVi, cfg1080) {
		t.Fatal("1080P60 on a 1080p DoVi video must NOT be at ceiling under VideoQuality=1080")
	}

	// 5. 4K SDR cached under best when PlayURL ranked 4K SDR above 1080p HDR -> at ceiling.
	p4kBeat1080HDR := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 120, Width: 3840, Height: 2160},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 120, BestAudio: 30280, Returned: []int{125, 120, 116, 80}, ProbedAt: probed},
	}
	if !bilibiliPartStreamAtCeiling(p4kBeat1080HDR, cfgBest) {
		t.Fatal("4K SDR with BestVideo=120 must be at ceiling under VideoQuality=best")
	}
}

func TestBackendCheckUpgradeKeysResolutionAware2160CapAnd4KOver1080HDR(t *testing.T) {
	t.Parallel()
	var srvURL string
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/player/wbi/playurl":
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			switch cid {
			case 601, 602:
				// Video offers 8K (127) + 4K DoVi (126) + 4K SDR (120)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"accept_quality": []int{127, 126, 120},
						"dash": map[string]any{
							"duration": 60,
							"video": []map[string]any{
								{"id": 127, "codecid": 13, "codecs": "av01", "width": 7680, "height": 4320, "baseUrl": srvURL + "/v127"},
								{"id": 126, "codecid": 12, "codecs": "dvh1", "width": 3840, "height": 2160, "baseUrl": srvURL + "/v126"},
								{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": srvURL + "/v120"},
							},
							"audio": []map[string]any{{"id": 30280, "codecs": "mp4a", "baseUrl": srvURL + "/a"}},
						},
					},
				})
			case 603:
				// Video offers 4K SDR (120, 3840x2160) + 1080p HDR (125, 1920x1080)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"accept_quality": []int{125, 120},
						"dash": map[string]any{
							"duration": 60,
							"video": []map[string]any{
								{"id": 125, "codecid": 12, "codecs": "hev1", "width": 1920, "height": 1080, "baseUrl": srvURL + "/v125"},
								{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": srvURL + "/v120"},
							},
							"audio": []map[string]any{{"id": 30280, "codecs": "mp4a", "baseUrl": srvURL + "/a"}},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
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
	ctx := context.Background()
	defer func() { _ = b.Close() }()
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_2160; bili_jct=csrf_2160; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}

	curSet := b.GetSettings()
	curSet.VideoQuality = "2160"
	curSet.Download.VideoQuality = "2160"
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Video 1: cached 4K SDR -> MUST upgrade to 4K DoVi under 2160 cap.
	dir1 := filepath.Join(b.lib.CacheDir(), "bilibili", "3201", "videos", "BV1resCap0001")
	mf1 := writeVerifiedLocalFile(t, dir1, "P01.mp4", []byte("P1"), "video", 3840, 2160, 60)
	if _, err := b.lib.SaveItem(dir1, library.ItemMetadata{
		Version: 1, ID: "video:BV1resCap0001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "4K SDR 可升 4K DoVi", CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 3201, UID: "3201", Name: "合成UP"},
		Media:  []library.MediaFile{mf1},
		Parts: []library.VideoPartRecord{{
			CID: 601, Page: 1, Duration: 60, File: "P01.mp4",
			Video: library.PartVideoInfo{Quality: 120, Width: 3840, Height: 2160},
			Audio: library.PartAudioInfo{Quality: 30280},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Video 2: cached 4K DoVi -> MUST NOT upgrade to 8K under 2160 cap.
	dir2 := filepath.Join(b.lib.CacheDir(), "bilibili", "3201", "videos", "BV1resCap0002")
	mf2 := writeVerifiedLocalFile(t, dir2, "P01.mp4", []byte("P2"), "video", 3840, 2160, 60)
	if _, err := b.lib.SaveItem(dir2, library.ItemMetadata{
		Version: 1, ID: "video:BV1resCap0002", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "4K DoVi 已达 2160 上限", CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 3201, UID: "3201", Name: "合成UP"},
		Media:  []library.MediaFile{mf2},
		Parts: []library.VideoPartRecord{{
			CID: 602, Page: 1, Duration: 60, File: "P01.mp4",
			Video: library.PartVideoInfo{Quality: 126, Width: 3840, Height: 2160},
			Audio: library.PartAudioInfo{Quality: 30280},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Video 3: cached 1080p HDR -> MUST upgrade to 4K SDR under 2160 cap (and best).
	dir3 := filepath.Join(b.lib.CacheDir(), "bilibili", "3201", "videos", "BV1resCap0003")
	mf3 := writeVerifiedLocalFile(t, dir3, "P01.mp4", []byte("P3"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(dir3, library.ItemMetadata{
		Version: 1, ID: "video:BV1resCap0003", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "1080p HDR 升级至 4K SDR", CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author: library.ItemAuthor{Site: "bilibili", Mid: 3201, UID: "3201", Name: "合成UP"},
		Media:  []library.MediaFile{mf3},
		Parts: []library.VideoPartRecord{{
			CID: 603, Page: 1, Duration: 60, File: "P01.mp4",
			Video: library.PartVideoInfo{Quality: 125, Width: 1920, Height: 1080},
			Audio: library.PartAudioInfo{Quality: 30280},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	updated, err := b.CheckUpgradeKeys(ctx, []string{
		"bilibili:video:BV1resCap0001",
		"bilibili:video:BV1resCap0002",
		"bilibili:video:BV1resCap0003",
	}, true)
	if err != nil {
		t.Fatalf("CheckUpgradeKeys: %v", err)
	}
	byID := make(map[string]library.ItemMetadata, len(updated))
	for _, it := range updated {
		byID[it.ID] = it
	}
	if !byID["video:BV1resCap0001"].UpgradeAvailable {
		t.Fatalf("expected 4K SDR -> 4K DoVi upgrade available under 2160 cap, got %+v", byID["video:BV1resCap0001"])
	}
	if byID["video:BV1resCap0002"].UpgradeAvailable {
		t.Fatalf("expected 4K DoVi NOT upgradeable to 8K under 2160 cap, got %+v", byID["video:BV1resCap0002"])
	}
	if !byID["video:BV1resCap0003"].UpgradeAvailable {
		t.Fatalf("expected 1080p HDR -> 4K SDR upgrade available, got %+v", byID["video:BV1resCap0003"])
	}
}

func TestProbeBilibiliCachedVideoPreservesLocalVideoAboveCap(t *testing.T) {
	t.Parallel()
	var srvURL string
	var playURLCalls atomic.Int32
	recentPubTs := time.Now().Add(-24 * time.Hour).Unix()
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778900,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view":
			bvid := r.URL.Query().Get("bvid")
			cid := int64(701)
			switch bvid {
			case "BV1prbCap0002":
				cid = 702
			case "BV1prbCap0003":
				cid = 703
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      770001,
					"title":    "超上限探测测试",
					"pubdate":  recentPubTs,
					"duration": 60,
					"owner":    map[string]any{"mid": 3202, "name": "合成UP"},
					"pages": []map[string]any{
						{"cid": cid, "page": 1, "part": "P1", "duration": 60, "dimension": map[string]any{"width": 1920, "height": 1080}},
					},
				},
			})
		case "/x/player/wbi/playurl":
			playURLCalls.Add(1)
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			dash := map[string]any{
				"duration": 60,
				"video": []map[string]any{
					{"id": 126, "codecid": 12, "codecs": "dvh1", "width": 3840, "height": 2160, "baseUrl": srvURL + "/v126"},
					{"id": 120, "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "baseUrl": srvURL + "/v120"},
					{"id": 116, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "baseUrl": srvURL + "/v116"},
					{"id": 80, "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "baseUrl": srvURL + "/v80"},
					{"id": 64, "codecid": 7, "codecs": "avc1", "width": 1280, "height": 720, "baseUrl": srvURL + "/v64"},
				},
				"audio": []map[string]any{{"id": 30280, "codecs": "mp4a", "baseUrl": srvURL + "/a"}},
			}
			if cid == 702 {
				dash["flac"] = map[string]any{
					"display": true,
					"audio":   map[string]any{"id": 30251, "codecs": "fLaC", "baseUrl": srvURL + "/flac"},
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accept_quality": []int{126, 120, 116, 80, 64},
					"dash":           dash,
				},
			})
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
	ctx := context.Background()
	defer func() { _ = b.Close() }()
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_prb; bili_jct=csrf_prb; DedeUserID=778900", ""); err != nil {
		t.Fatal(err)
	}

	seed := func(bvid string, cid int64, qn, w, h int) library.ItemMetadata {
		dir := filepath.Join(b.lib.CacheDir(), "bilibili", "3202", "videos", bvid)
		mf := writeVerifiedLocalFile(t, dir, "P01.mp4", []byte("V_"+bvid), "video", w, h, 60)
		saved, sErr := b.lib.SaveItem(dir, library.ItemMetadata{
			Version: 1, ID: "video:" + bvid, Site: "bilibili", Kind: "video", Status: "complete",
			Title: "超上限探测测试", Duration: 60, PubTs: recentPubTs, CacheStandardVersion: library.BilibiliVideoStandardVersion,
			Author: library.ItemAuthor{Site: "bilibili", Mid: 3202, UID: "3202", Name: "合成UP"},
			Media:  []library.MediaFile{mf},
			Parts: []library.VideoPartRecord{{
				CID: cid, Page: 1, Duration: 60, File: "P01.mp4", ChaptersChecked: true,
				Video: library.PartVideoInfo{Quality: qn, Width: w, Height: h},
				Audio: library.PartAudioInfo{Quality: 30280},
			}},
		})
		if sErr != nil {
			t.Fatal(sErr)
		}
		return saved
	}

	// 1. Cached 1080P (80) under VideoQuality="720", no audio upgrade -> probes PlayURL, must NOT enqueue upgrade to 116/126.
	curSet := b.GetSettings()
	curSet.VideoQuality = "720"
	curSet.Download.VideoQuality = "720"
	curSet.Download.PreferLosslessAudio = false
	curSet.Download.PreferDolbyAudio = false
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}
	saved1 := seed("BV1prbCap0001", 701, 80, 1920, 1080)
	enq1, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{BVID: "BV1prbCap0001", Title: "超上限探测测试", DurationSec: 60}, saved1, QueueOriginFullCache, 3202)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(80 under 720): %v", err)
	}
	if playURLCalls.Load() != 1 {
		t.Fatalf("expected 1 PlayURL probe for subcase 1, got %d", playURLCalls.Load())
	}
	if !enq1.probedNoTask || len(enq1.taskIDs) != 0 {
		t.Fatalf("expected no upgrade task when 1080P (80) already exceeds 720 cap and audio unchanged, got %+v", enq1)
	}
	after1, ok, err := b.lib.GetItem(saved1.ItemKey)
	if err != nil || !ok || len(after1.Parts) != 1 || after1.Parts[0].Available.Downgraded {
		t.Fatalf("expected Downgraded=false saved on item, got ok=%v err=%v item=%+v", ok, err, after1)
	}

	// 2. Cached 1080P (80) under VideoQuality="720", PreferLosslessAudio=true with FLAC 30251 -> DOES enqueue audio upgrade.
	curSet.Download.PreferLosslessAudio = true
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}
	saved2 := seed("BV1prbCap0002", 702, 80, 1920, 1080)
	enq2, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{BVID: "BV1prbCap0002", Title: "超上限探测测试", DurationSec: 60}, saved2, QueueOriginFullCache, 3202)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(80 under 720 + FLAC): %v", err)
	}
	if playURLCalls.Load() != 2 {
		t.Fatalf("expected 2 PlayURL probes after subcase 2, got %d", playURLCalls.Load())
	}
	if len(enq2.taskIDs) != 1 {
		t.Fatalf("expected 1 audio upgrade task when FLAC is available while keeping local 1080P (80), got %+v", enq2)
	}

	// 3. Cached 4K SDR (120) under VideoQuality="1080", no audio upgrade -> probes PlayURL, must NOT enqueue video upgrade to 4K DoVi (126).
	curSet.VideoQuality = "1080"
	curSet.Download.VideoQuality = "1080"
	curSet.Download.PreferLosslessAudio = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}
	saved3 := seed("BV1prbCap0003", 703, 120, 3840, 2160)
	enq3, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{BVID: "BV1prbCap0003", Title: "超上限探测测试", DurationSec: 60}, saved3, QueueOriginFullCache, 3202)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(120 under 1080): %v", err)
	}
	if playURLCalls.Load() != 3 {
		t.Fatalf("expected 3 PlayURL probes after subcase 3, got %d", playURLCalls.Load())
	}
	if !enq3.probedNoTask || len(enq3.taskIDs) != 0 {
		t.Fatalf("expected no upgrade task when 4K SDR (120) already exceeds 1080 cap, got %+v", enq3)
	}
}
