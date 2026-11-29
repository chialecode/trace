package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestBilibiliPartStreamAtCeilingResolutionAwareCaps(t *testing.T) {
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
