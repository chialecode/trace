package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func makeServiceTestPNG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func waitBackfillCompleteWithFakeClock(t *testing.T, b *Backend, clock *fakeQueueClock, taskID, desc string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for {
		var cur CacheQueueTask
		found := false
		for _, qt := range b.ListCacheQueue() {
			if qt.ID == taskID {
				cur = qt
				found = true
				if qt.Status == CacheQueueCompleted {
					return
				}
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s on task %s; found=%v last=%+v", desc, taskID, found, cur)
		}
		if _, ok := clock.AdvanceToNextTimer(); !ok {
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestBilibiliOfflineZeroAPIAudioSidecarDefragBackfill(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	var totalHTTPCalls atomic.Int32
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalHTTPCalls.Add(1)
		http.Error(w, "offline zero-API pass must not hit remote", http.StatusInternalServerError)
	}))
	defer biliSrv.Close()

	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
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
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}

	// Intentionally DO NOT log in to Bilibili — pure offline pass must work while logged out!
	curSet := b.GetSettings()
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.VideoQuality = "best"
	curSet.Download.PreferLosslessAudio = true
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Seed a v3 video already at stream ceiling with a fragmented P01.audio-30251.m4a sidecar.
	fragAudio, err := download.BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(b.lib.CacheDir(), "bilibili", "3101", "videos", "BV1off0000001")
	p1mf := writeVerifiedLocalFile(t, dir, "P01.mp4", []byte("EXISTING_MAIN_MP4"), "video", 1920, 1080, 60)
	sideMF := writeVerifiedLocalFile(t, dir, "P01.audio-30251.m4a", fragAudio, "audio", 0, 0, 1)
	if needs, err := download.NeedsAudioM4SDefragment(filepath.Join(dir, "P01.audio-30251.m4a")); err != nil || !needs {
		t.Fatalf("precondition failed: seeded sidecar must be fragmented, needs=%v err=%v", needs, err)
	}
	if _, err := b.lib.SaveItem(dir, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1off0000001",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "离线无损音轨反分片测试",
		PubTs:                nowStart.Add(-30 * 24 * time.Hour).Unix(),
		Duration:             60,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 3101, UID: "3101", Name: "合成UP"},
		Media:                []library.MediaFile{p1mf, sideMF},
		Parts: []library.VideoPartRecord{{
			CID:             31101,
			Page:            1,
			Title:           "P1",
			Duration:        60,
			File:            "P01.mp4",
			DanmakuState:    "skipped",
			SubtitleState:   "skipped",
			ChaptersChecked: true,
			Video:           library.PartVideoInfo{Quality: 80},
			Audio:           library.PartAudioInfo{Quality: 30251, SavedAs: "P01.audio-30251.m4a"},
			Available:       library.PartAvailableInfo{BestVideo: 80, BestAudio: 30251, HasFlac: true, ProbedAt: nowStart.Add(-24 * time.Hour).Format(time.RFC3339)},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	sumBefore, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary(before): %v", err)
	}
	if sumBefore.BilibiliItems != 1 || sumBefore.TotalItems != 1 {
		t.Fatalf("expected 1 bilibili backfill candidate before offline defrag, got %+v", sumBefore)
	}

	b.queue.Start(ctx)
	started, err := b.StartBackfill(ctx)
	if err != nil {
		t.Fatalf("StartBackfill(logged out offline defrag): %v", err)
	}
	if len(started) != 1 {
		t.Fatalf("expected 1 started backfill task, got %+v", started)
	}
	waitBackfillCompleteWithFakeClock(t, b, clock, started[0].ID, "offline audio defrag completed")

	if totalHTTPCalls.Load() != 0 {
		t.Fatalf("offline audio sidecar defrag made %d HTTP calls, want 0", totalHTTPCalls.Load())
	}

	sidePath := filepath.Join(dir, "P01.audio-30251.m4a")
	if needs, err := download.NeedsAudioM4SDefragment(sidePath); err != nil || needs {
		t.Fatalf("sidecar should be defragmented in place, needs=%v err=%v", needs, err)
	}
	mp4Sum, err := download.InspectMP4File(sidePath)
	if err != nil || !mp4Sum.MoovBeforeMdat || mp4Sum.TrackCount != 1 {
		t.Fatalf("defragmented sidecar inspection failed: summary=%+v err=%v", mp4Sum, err)
	}

	got, ok, err := b.lib.GetItem("bilibili:video:BV1off0000001")
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem: ok=%v err=%v", ok, err)
	}
	if got.CacheStandardVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("expected CacheStandardVersion=%d after offline pass, got %d", library.BilibiliVideoStandardVersion, got.CacheStandardVersion)
	}
	verifiedAudio := false
	for _, mf := range got.Media {
		if mf.Path == "P01.audio-30251.m4a" {
			if !library.VerifyMediaFile(dir, mf, true) {
				t.Fatalf("updated item.json SHA256/Bytes failed VerifyMediaFile: %+v", mf)
			}
			if mf.SHA256 == sideMF.SHA256 {
				t.Fatalf("expected sidecar SHA256 to change after defragmenting, stayed %q", mf.SHA256)
			}
			verifiedAudio = true
		}
	}
	if !verifiedAudio {
		t.Fatalf("missing audio sidecar media entry after offline defrag: %+v", got.Media)
	}

	sumAfter, err := b.BackfillSummary()
	if err != nil {
		t.Fatalf("BackfillSummary(after): %v", err)
	}
	if sumAfter.TotalItems != 0 {
		t.Fatalf("expected 0 remaining backfill items after offline v4 stamp, got %+v", sumAfter)
	}
}

func TestBilibiliBackfillCooldownBypassForLegacyV3AndRespectGateCAtV4(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC()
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

	// Video A: legacy v3 item rechecked 2 days ago BEFORE v4 (RecheckedStandardVersion == 0)
	// -> MUST NOT be hidden behind 7-day cooldown for v4 backfill!
	dirA := filepath.Join(b.lib.CacheDir(), "bilibili", "3102", "videos", "BV1coolA00001")
	mfA := writeVerifiedLocalFile(t, dirA, "P01.mp4", []byte("MP4_A"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(dirA, library.ItemMetadata{
		Version:                  1,
		ID:                       "video:BV1coolA00001",
		Site:                     "bilibili",
		Kind:                     "video",
		Status:                   "complete",
		Title:                    "旧 v3 回查项不应被 v4 冷却遮蔽",
		CacheStandardVersion:     3,
		RecheckedAt:              now.Add(-48 * time.Hour).Format(time.RFC3339),
		RecheckedStandardVersion: 0,
		Author:                   library.ItemAuthor{Site: "bilibili", Mid: 3102, UID: "3102", Name: "合成UP"},
		Media:                    []library.MediaFile{mfA},
		Parts:                    []library.VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 80}, Audio: library.PartAudioInfo{Quality: 30280}}},
	}); err != nil {
		t.Fatal(err)
	}

	// Video B: v3 item already probed at v4 2 days ago (e.g., -403/-404 under Gate C)
	// -> MUST stay on 7-day cooldown so backfill does not loop on unavailable items!
	dirB := filepath.Join(b.lib.CacheDir(), "bilibili", "3102", "videos", "BV1coolB00002")
	mfB := writeVerifiedLocalFile(t, dirB, "P01.mp4", []byte("MP4_B"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(dirB, library.ItemMetadata{
		Version:                  1,
		ID:                       "video:BV1coolB00002",
		Site:                     "bilibili",
		Kind:                     "video",
		Status:                   "complete",
		Title:                    "已在 v4 探测失败项保持 7 天冷却",
		CacheStandardVersion:     3,
		RecheckedAt:              now.Add(-48 * time.Hour).Format(time.RFC3339),
		RecheckedStandardVersion: library.BilibiliVideoStandardVersion,
		Author:                   library.ItemAuthor{Site: "bilibili", Mid: 3102, UID: "3102", Name: "合成UP"},
		Media:                    []library.MediaFile{mfB},
		Parts:                    []library.VideoPartRecord{{CID: 2, Page: 1, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 80}, Audio: library.PartAudioInfo{Quality: 30280}}},
	}); err != nil {
		t.Fatal(err)
	}

	cands, err := b.scanSiteBackfillCandidates(site.Bilibili, nil)
	if err != nil {
		t.Fatalf("scanSiteBackfillCandidates: %v", err)
	}
	if len(cands) != 1 || cands[0].ID != "video:BV1coolA00001" {
		t.Fatalf("expected only legacy v3 item BV1coolA00001 (bypassing v3 cooldown) and excluding v4-probed BV1coolB00002, got %+v", cands)
	}
}

func TestBilibiliBackfillV4CoverAtSuffixUpgradeZeroPlayURL(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 9, 11, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	smallCover := makeServiceTestJPEG(t, 64, 48, color.RGBA{R: 120, G: 80, B: 60, A: 255})
	highPNGCover := makeServiceTestPNG(t, 240, 160, color.RGBA{R: 40, G: 140, B: 220, A: 255})

	var (
		playURLCalls atomic.Int32
		coverHits    atomic.Int32
		srvURL       string
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     "BV1covbf00001",
					"aid":      3103,
					"title":    "封面 @ 后缀升级测试",
					"desc":     "简介",
					"pic":      srvURL + "/bfs/archive/cov1.jpg@200w.webp",
					"pubdate":  nowStart.Add(-30 * 24 * time.Hour).Unix(),
					"duration": 60,
					"owner":    map[string]any{"mid": 3103, "name": "合成UP"},
					"pages":    []map[string]any{{"cid": 31301, "page": 1, "part": "P1", "duration": 60}},
				},
			})
		case "/x/player/wbi/playurl":
			playURLCalls.Add(1)
			http.Error(w, "unexpected playurl call", http.StatusInternalServerError)
		case "/bfs/archive/cov1.jpg":
			coverHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(highPNGCover)))
			_, _ = w.Write(highPNGCover)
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
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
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
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_cov; bili_jct=csrf_cov; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.Download.SaveCover = true
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.VideoQuality = "best"
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	dir := filepath.Join(b.lib.CacheDir(), "bilibili", "3103", "videos", "BV1covbf00001")
	p1mf := writeVerifiedLocalFile(t, dir, "P01.mp4", []byte("CEILING_VIDEO_MP4"), "video", 1920, 1080, 60)
	covMF := writeVerifiedLocalFile(t, dir, "cover.jpg", smallCover, "cover", 64, 48, 0)
	covMF.Source = srvURL + "/bfs/archive/cov1.jpg@200w.webp"
	if _, err := b.lib.SaveItem(dir, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1covbf00001",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "封面 @ 后缀升级测试",
		Desc:                 "简介",
		PubTs:                nowStart.Add(-30 * 24 * time.Hour).Unix(),
		Duration:             60,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 3103, UID: "3103", Name: "合成UP"},
		Media:                []library.MediaFile{p1mf, covMF},
		Parts: []library.VideoPartRecord{{
			CID:             31301,
			Page:            1,
			Title:           "P1",
			Duration:        60,
			File:            "P01.mp4",
			DanmakuState:    "skipped",
			SubtitleState:   "skipped",
			ChaptersChecked: true,
			Video:           library.PartVideoInfo{Quality: 80},
			Audio:           library.PartAudioInfo{Quality: 30280},
			Available:       library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280, ProbedAt: nowStart.Add(-24 * time.Hour).Format(time.RFC3339)},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	b.queue.Start(ctx)
	started, err := b.StartBackfill(ctx)
	if err != nil || len(started) != 1 {
		t.Fatalf("StartBackfill: started=%+v err=%v", started, err)
	}
	waitBackfillCompleteWithFakeClock(t, b, clock, started[0].ID, "cover v4 backfill completed")

	if playURLCalls.Load() != 0 {
		t.Fatalf("expected 0 PlayURL calls for cover-only v4 backfill, got %d", playURLCalls.Load())
	}
	if coverHits.Load() == 0 {
		t.Fatal("expected normalized cover URL (without @ suffix) to be fetched")
	}

	got, ok, err := b.GetLibraryItem("bilibili:video:BV1covbf00001")
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem: ok=%v err=%v", ok, err)
	}
	if got.CacheStandardVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("expected CacheStandardVersion=%d, got %d", library.BilibiliVideoStandardVersion, got.CacheStandardVersion)
	}
	foundPNG := false
	for _, mf := range got.Media {
		if mf.Role == "cover" {
			if mf.Path != "cover.png" || strings.Contains(mf.Source, "@") {
				t.Fatalf("expected upgraded cover.png without @ suffix, got %+v", mf)
			}
			foundPNG = true
		}
	}
	if !foundPNG {
		t.Fatalf("missing upgraded cover.png in %+v", got.Media)
	}
	if _, err := os.Stat(filepath.Join(dir, "cover.jpg")); !os.IsNotExist(err) {
		t.Fatalf("old cover.jpg should be removed after upgrade, err=%v", err)
	}
}

func TestBilibiliBackfillV4DynamicAtSuffixRichTextPicsAndUGCSeasonNoFalseConflict(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	oldSmallJPG := makeServiceTestJPEG(t, 64, 64, color.RGBA{R: 100, G: 100, B: 100, A: 255})
	upgradedPNG := makeServiceTestPNG(t, 200, 150, color.RGBA{R: 50, G: 180, B: 90, A: 255})
	richTextJPG := makeServiceTestJPEG(t, 180, 120, color.RGBA{R: 210, G: 120, B: 40, A: 255})
	ugcCoverJPG := makeServiceTestJPEG(t, 160, 100, color.RGBA{R: 60, G: 90, B: 200, A: 255})

	var srvURL string
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/polymer/web-dynamic/v1/detail":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"item": map[string]any{
						"id_str": "9102001",
						"type":   "DYNAMIC_TYPE_UGC_SEASON",
						"modules": map[string]any{
							"module_author": map[string]any{
								"mid":    3104,
								"name":   "合成UP",
								"pub_ts": nowStart.Add(-48 * time.Hour).Unix(),
								"face":   srvURL + "/bfs/face/u.jpg@96w.webp",
							},
							"module_dynamic": map[string]any{
								"desc": map[string]any{
									"text": "合集动态测试文本",
									"rich_text_nodes": []map[string]any{
										{"type": "RICH_TEXT_NODE_TYPE_TEXT", "text": "合集动态测试文本"},
										{
											"type": "RICH_TEXT_NODE_TYPE_VIEW_PICTURE",
											"pics": []map[string]any{
												{"src": srvURL + "/bfs/dyn/rich01.jpg@320w.webp", "width": 180, "height": 120},
											},
										},
									},
								},
								"major": map[string]any{
									"type": "MAJOR_TYPE_UGC_SEASON",
									"ugc_season": map[string]any{
										"aid":      88801,
										"bvid":     "BV1ugc0000001",
										"title":    "合集视频标题",
										"cover":    srvURL + "/bfs/dyn/cover01.jpg@320w.webp",
										"jump_url": "//www.bilibili.com/video/BV1ugc0000001",
									},
								},
							},
						},
					},
				},
			})
		case "/bfs/dyn/cover01.jpg":
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(upgradedPNG)))
			_, _ = w.Write(upgradedPNG)
		case "/bfs/dyn/rich01.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(richTextJPG)))
			_, _ = w.Write(richTextJPG)
		case "/bfs/archive/ugc_cov.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(ugcCoverJPG)))
			_, _ = w.Write(ugcCoverJPG)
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
		CacheQueueClock:  clock,
		CacheQueueRand:   func(int) int { return 0 },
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
	ctx, cancel := context.WithCancel(context.Background())
	defer func() {
		cancel()
		_ = b.Close()
	}()
	if err := b.dl.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_dyn; bili_jct=csrf_dyn; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}

	// Pre-seed the linked UGC_SEASON video as already complete at v4 so dynamic backfill
	// focuses purely on verifying safe superset dynamic enrichment + zero false conflict.
	vidDir := filepath.Join(b.lib.CacheDir(), "bilibili", "3104", "videos", "BV1ugc0000001")
	vidMF := writeVerifiedLocalFile(t, vidDir, "P01.mp4", []byte("LINKED_UGC_VIDEO"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(vidDir, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1ugc0000001",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "合集视频标题",
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 3104, UID: "3104", Name: "合成UP"},
		Media:                []library.MediaFile{vidMF},
		Parts: []library.VideoPartRecord{{
			CID:             31401,
			Page:            1,
			File:            "P01.mp4",
			DanmakuState:    "skipped",
			SubtitleState:   "skipped",
			ChaptersChecked: true,
			Video:           library.PartVideoInfo{Quality: 80},
			Audio:           library.PartAudioInfo{Quality: 30280},
			Available:       library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280, ProbedAt: nowStart.Format(time.RFC3339)},
		}},
	}); err != nil {
		t.Fatal(err)
	}

	// Seed legacy v3 dynamic with only 1 @-suffixed image and missing rich_text pic + UGC_SEASON videoRef.
	dynDir := filepath.Join(b.lib.CacheDir(), "bilibili", "3104", "dynamics", "9102001")
	img1MF := writeVerifiedLocalFile(t, dynDir, "images/01.jpg", oldSmallJPG, "image", 64, 64, 0)
	img1MF.Source = srvURL + "/bfs/dyn/cover01.jpg@320w.webp"
	if _, err := b.lib.SaveItem(dynDir, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:9102001",
		Site:                 "bilibili",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "合集动态测试文本",
		Text:                 "合集动态测试文本",
		PubTs:                nowStart.Add(-48 * time.Hour).Unix(),
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 3104, UID: "3104", Name: "合成UP"},
		Media:                []library.MediaFile{img1MF},
	}); err != nil {
		t.Fatal(err)
	}

	b.queue.Start(ctx)
	started, err := b.StartBackfill(ctx)
	if err != nil || len(started) != 1 {
		t.Fatalf("StartBackfill: started=%+v err=%v", started, err)
	}
	waitBackfillCompleteWithFakeClock(t, b, clock, started[0].ID, "dynamic v4 backfill completed")

	// Zero conflicts must be recorded!
	if conflicts, cErr := b.ListCacheConflicts(); cErr != nil || len(conflicts) != 0 {
		t.Fatalf("expected 0 false conflicts during v3->v4 dynamic superset enrichment, got %+v err=%v", conflicts, cErr)
	}

	got, ok, err := b.GetLibraryItem("bilibili:dynamic:9102001")
	if err != nil || !ok {
		t.Fatalf("GetLibraryItem: ok=%v err=%v", ok, err)
	}
	if got.CacheStandardVersion != library.BilibiliDynamicStandardVersion {
		t.Fatalf("expected CacheStandardVersion=%d, got %d", library.BilibiliDynamicStandardVersion, got.CacheStandardVersion)
	}
	if len(got.Videos) != 1 || got.Videos[0] != "video:BV1ugc0000001" {
		t.Fatalf("expected UGC_SEASON videoRef video:BV1ugc0000001, got %+v", got.Videos)
	}
	byPath := make(map[string]library.MediaFile, len(got.Media))
	for _, mf := range got.Media {
		byPath[mf.Path] = mf
	}
	if mf, ok := byPath["images/01.png"]; !ok || strings.Contains(mf.Source, "@") {
		t.Fatalf("expected upgraded images/01.png without @ suffix, media=%+v", got.Media)
	}
	if mf, ok := byPath["images/02.jpg"]; !ok || strings.Contains(mf.Source, "@") {
		t.Fatalf("expected newly extracted rich_text pic images/02.jpg, media=%+v", got.Media)
	}
}

func TestBackendCheckUpgradeKeysRespectsVideoQualityCapAndProbesAllParts(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		probedCIDs  []int64
		probedQnMap = map[int64]int{}
		srvURL      string
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":778899,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/player/wbi/playurl":
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			qn, _ := strconv.Atoi(r.URL.Query().Get("qn"))
			mu.Lock()
			probedCIDs = append(probedCIDs, cid)
			probedQnMap[cid] = qn
			mu.Unlock()
			switch cid {
			case 501, 503:
				// Offers 4K (120) + 1080P60 (116) + 1080P (80)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"dash": map[string]any{
							"video": []map[string]any{
								{"id": 120, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/v120"},
								{"id": 116, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/v116"},
								{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/v80"},
							},
							"audio": []map[string]any{{"id": 30280, "codecs": "mp4a", "baseUrl": srvURL + "/a"}},
						},
					},
				})
			case 502:
				// Offers 1080P60 (116) + 1080P (80) while local P2 is only 80!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"dash": map[string]any{
							"video": []map[string]any{
								{"id": 116, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/v116"},
								{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/v80"},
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
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_cap; bili_jct=csrf_cap; DedeUserID=778899", ""); err != nil {
		t.Fatal(err)
	}

	// Cap video quality at "1080" (TargetQn = 116) and audio at 192k.
	curSet := b.GetSettings()
	curSet.VideoQuality = "1080"
	curSet.Download.VideoQuality = "1080"
	curSet.AudioQuality = "192k"
	curSet.Download.PreferLosslessAudio = false
	curSet.Download.PreferDolbyAudio = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Video 1 (2P): P1 at 116 (capped ceiling), P2 at 80 (upgradeable to 116!).
	dir1 := filepath.Join(b.lib.CacheDir(), "bilibili", "3105", "videos", "BV1cap2p00001")
	p1mf := writeVerifiedLocalFile(t, dir1, "P01.mp4", []byte("P1"), "video", 1920, 1080, 60)
	p2mf := writeVerifiedLocalFile(t, dir1, "P02.mp4", []byte("P2"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(dir1, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1cap2p00001",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "2P 上限探测测试",
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 3105, UID: "3105", Name: "合成UP"},
		Media:                []library.MediaFile{p1mf, p2mf},
		Parts: []library.VideoPartRecord{
			{CID: 501, Page: 1, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 116}, Audio: library.PartAudioInfo{Quality: 30280}},
			{CID: 502, Page: 2, File: "P02.mp4", Video: library.PartVideoInfo{Quality: 80}, Audio: library.PartAudioInfo{Quality: 30280}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Video 2 (1P): P1 already at 116 while remote offers 120 (4K) -> must NOT flag upgrade under 1080 cap!
	dir2 := filepath.Join(b.lib.CacheDir(), "bilibili", "3105", "videos", "BV1cap1p00002")
	p3mf := writeVerifiedLocalFile(t, dir2, "P01.mp4", []byte("P3"), "video", 1920, 1080, 60)
	if _, err := b.lib.SaveItem(dir2, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1cap1p00002",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "1P 已被 1080 上限满足",
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 3105, UID: "3105", Name: "合成UP"},
		Media:                []library.MediaFile{p3mf},
		Parts: []library.VideoPartRecord{
			{CID: 503, Page: 1, File: "P01.mp4", Video: library.PartVideoInfo{Quality: 116}, Audio: library.PartAudioInfo{Quality: 30280}},
		},
	}); err != nil {
		t.Fatal(err)
	}

	updated, err := b.CheckUpgradeKeys(ctx, []string{"bilibili:video:BV1cap2p00001", "bilibili:video:BV1cap1p00002"}, true)
	if err != nil {
		t.Fatalf("CheckUpgradeKeys: %v", err)
	}
	byID := make(map[string]library.ItemMetadata, len(updated))
	for _, it := range updated {
		byID[it.ID] = it
	}
	if !byID["video:BV1cap2p00001"].UpgradeAvailable {
		t.Fatalf("expected UpgradeAvailable=true for 2P video because P2 (80->116) can upgrade, got %+v", byID["video:BV1cap2p00001"])
	}
	if byID["video:BV1cap1p00002"].UpgradeAvailable {
		t.Fatalf("expected UpgradeAvailable=false for 1P video already at 116 under VideoQuality=1080 cap, got %+v", byID["video:BV1cap1p00002"])
	}

	mu.Lock()
	defer mu.Unlock()
	if probedQnMap[501] != 116 || probedQnMap[502] != 116 || probedQnMap[503] != 116 {
		t.Fatalf("expected all 3 parts (501, 502, 503) to be probed with TargetQn=116, got %+v (cids=%v)", probedQnMap, probedCIDs)
	}
}

func TestBilibiliFullCacheGateCDoesNotSkipRecentLegacyV3AndEnforcesV4Cooldown(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(now)
	loc := testLocations(t)
	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
		CacheQueueClock:  clock,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()

	recentRecheck := now.Add(-48 * time.Hour).Format(time.RFC3339)
	pubTs := now.Add(-30 * 24 * time.Hour).Unix()

	// 1. Legacy v3 video rechecked 2 days ago under an older standard (RecheckedStandardVersion=0)
	// must NOT be hidden behind Gate C 7-day cooldown during full_cache.
	legacyV3 := library.ItemMetadata{
		Version:                  1,
		ID:                       "video:BV1gateC00001",
		RawID:                    "BV1gateC00001",
		ItemKey:                  "bilibili:video:BV1gateC00001",
		Site:                     "bilibili",
		Kind:                     "video",
		Status:                   "complete",
		Title:                    "旧标准视频",
		Desc:                     "简介",
		Duration:                 60,
		PubTs:                    pubTs,
		CacheStandardVersion:     3,
		RecheckedAt:              recentRecheck,
		RecheckedStandardVersion: 0,
		Parts: []library.VideoPartRecord{{
			CID:             1,
			Page:            1,
			File:            "P01.mp4",
			DanmakuState:    "skipped",
			SubtitleState:   "skipped",
			ChaptersChecked: true,
			Video:           library.PartVideoInfo{Quality: 80},
			Audio:           library.PartAudioInfo{Quality: 30280},
			Available:       library.PartAvailableInfo{BestVideo: 80, BestAudio: 30280, ProbedAt: recentRecheck},
		}},
	}
	vItem := bilibili.UserVideoItem{BVID: "BV1gateC00001", Title: "旧标准视频", Description: "简介", DurationSec: 60}
	if dec := b.inspectBilibiliCachedVideo(vItem, legacyV3, QueueOriginFullCache, 3106); dec.action != inspectProbePaced {
		t.Fatalf("Gate C must NOT skip legacy v3 video rechecked under older standard: got action=%v, want inspectProbePaced", dec.action)
	}

	// 2. Same v3 video already probed at v4 (e.g. -403/-404 under Gate C) within 7 days
	// MUST be skipped by Gate C cooldown to prevent infinite re-probing.
	probedAtV4 := legacyV3
	probedAtV4.RecheckedStandardVersion = library.BilibiliVideoStandardVersion
	if dec := b.inspectBilibiliCachedVideo(vItem, probedAtV4, QueueOriginFullCache, 3106); dec.action != inspectSkipNoOp {
		t.Fatalf("Gate C must enforce 7-day cooldown once probed at v4: got action=%v, want inspectSkipNoOp", dec.action)
	}

	// 3. Video flagged UpgradeAvailable=true must NOT be skipped by Gate C even within 7 days at v4.
	upgradeReady := probedAtV4
	upgradeReady.CacheStandardVersion = library.BilibiliVideoStandardVersion
	upgradeReady.UpgradeAvailable = true
	if dec := b.inspectBilibiliCachedVideo(vItem, upgradeReady, QueueOriginFullCache, 3106); dec.action != inspectProbePaced {
		t.Fatalf("Gate C must NOT skip item with UpgradeAvailable=true: got action=%v, want inspectProbePaced", dec.action)
	}
}
