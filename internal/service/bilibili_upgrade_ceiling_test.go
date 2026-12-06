package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestBilibiliDurlDowngradeNeverTreatedAsCeilingAndReprobesToUpgrade(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	videoM4S, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	aacM4S, err := download.BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu        sync.Mutex
		serveDASH = false
		srvURL    string
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":6101,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     "BV1durl000010",
					"aid":      61010,
					"title":    "DURL 降级天花板回归测试",
					"desc":     "简介",
					"pubdate":  nowStart.Add(-30 * 24 * time.Hour).Unix(),
					"duration": 1,
					"owner":    map[string]any{"mid": 6101, "name": "合成UP"},
					"pages":    []map[string]any{{"cid": 610101, "page": 1, "part": "P1", "duration": 1}},
				},
			})
		case "/x/player/wbi/playurl":
			w.Header().Set("Content-Type", "application/json")
			mu.Lock()
			useDash := serveDASH
			mu.Unlock()
			if !useDash {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"quality":        64,
						"timelength":     1000,
						"accept_format":  "mp4",
						"accept_quality": []int{120, 80, 64, 32},
						"durl": []map[string]any{{
							"order":  1,
							"length": 1000,
							"size":   1024,
							"url":    srvURL + "/durl.mp4",
						}},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"quality":        120,
					"accept_quality": []int{120, 80, 64, 32},
					"dash": map[string]any{
						"duration": 1,
						"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/video.m4s"}},
						"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": srvURL + "/audio.m4s"}},
					},
				},
			})
		case "/x/player/wbi/v2":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"bvid": "BV1durl000010", "cid": 610101, "view_points": []any{}},
			})
		case "/video.m4s":
			w.Header().Set("Content-Length", strconv.Itoa(len(videoM4S)))
			_, _ = w.Write(videoM4S)
		case "/audio.m4s":
			w.Header().Set("Content-Length", strconv.Itoa(len(aacM4S)))
			_, _ = w.Write(aacM4S)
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
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_durl; bili_jct=csrf_durl; DedeUserID=6101", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.VideoQuality = "best"
	curSet.Download.VideoQuality = "best"
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.PreferLosslessAudio = false
	curSet.Download.PreferDolbyAudio = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Step 1: PlayURL returns durl qn=64 while accept_quality lists 120 -> must flag Downgraded=true.
	durlPlan, err := b.bili.PlayURL(ctx, "BV1durl000010", 610101, b.bilibiliPlaySelectionOpts())
	if err != nil {
		t.Fatalf("PlayURL(durl): %v", err)
	}
	if durlPlan.Mode != "durl" || !durlPlan.Available.Downgraded || durlPlan.Available.DowngradeHint == "" {
		t.Fatalf("durl fallback must set Downgraded=true & hint, got %+v", durlPlan.Available)
	}

	// Step 2: Seed a locally cached part from that durl plan.
	// Neither the fresh durl plan NOR a legacy durl manifest (Downgraded=false but AcceptQuality=[120,80,64])
	// may be treated as at ceiling under VideoQuality="best".
	partFromDurl := library.VideoPartRecord{
		CID: 610101, Page: 1, Title: "P1", Duration: 1, File: "P01.mp4",
		DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
		Video: library.PartVideoInfo{Quality: 64, QualityName: bilibili.QualityName(64)},
		Available: library.PartAvailableInfo{
			AcceptQuality: durlPlan.Available.AcceptQuality,
			Returned:      durlPlan.Available.Returned,
			BestVideo:     durlPlan.Available.BestVideo,
			ProbedAt:      nowStart.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
			Downgraded:    durlPlan.Available.Downgraded,
			DowngradeHint: durlPlan.Available.DowngradeHint,
		},
	}
	bestCfg := settings.DownloadSettings{VideoQuality: "best"}
	if bilibiliPartStreamAtCeiling(partFromDurl, bestCfg) {
		t.Fatal("durl-degraded part must NOT be treated as at ceiling under best quality")
	}
	legacyUnflagged := partFromDurl
	legacyUnflagged.Available.Downgraded = false
	if bilibiliPartStreamAtCeiling(legacyUnflagged, bestCfg) {
		t.Fatal("legacy durl part with AcceptQuality=[120,80,64] > cached 64 must NOT be treated as at ceiling")
	}
	if !bilibiliPartStreamAtCeiling(legacyUnflagged, settings.DownloadSettings{VideoQuality: "64"}) {
		t.Fatal("part capped at 64 should be at ceiling when user explicitly capped VideoQuality=64")
	}

	dir := filepath.Join(b.lib.CacheDir(), "bilibili", "6101", "videos", "BV1durl000010")
	p1mf := writeVerifiedLocalFile(t, dir, "P01.mp4", []byte("LOCAL_DURL_720P"), "video", 1280, 720, 1)
	saved, err := b.lib.SaveItem(dir, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1durl000010",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "DURL 降级天花板回归测试",
		Desc:                 "简介",
		PubTs:                nowStart.Add(-30 * 24 * time.Hour).Unix(),
		Duration:             1,
		CacheStandardVersion: library.BilibiliVideoStandardVersion,
		RecheckedAt:          nowStart.Add(-10 * 24 * time.Hour).Format(time.RFC3339),
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 6101, UID: "6101", Name: "合成UP"},
		Media:                []library.MediaFile{p1mf},
		Parts:                []library.VideoPartRecord{partFromDurl},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Gate B MUST NOT skip the durl-degraded item -> inspectBilibiliCachedVideo must schedule paced probe!
	dec := b.inspectBilibiliCachedVideo(bilibili.UserVideoItem{
		BVID: "BV1durl000010", Title: "DURL 降级天花板回归测试", Description: "简介", DurationSec: 1,
	}, saved, QueueOriginFullCache, 6101)
	if dec.action != inspectProbePaced {
		t.Fatalf("durl-degraded item must trigger inspectProbePaced (not Gate B skip), got action=%v", dec.action)
	}

	// Step 3: Remote recovers to DASH 4K (120) -> probe enqueues upgrade and upgrades P01.mp4 to 120!
	mu.Lock()
	serveDASH = true
	mu.Unlock()
	enq, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{
		BVID: "BV1durl000010", Title: "DURL 降级天花板回归测试", Description: "简介", DurationSec: 1,
	}, saved, QueueOriginFullCache, 6101)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo: %v", err)
	}
	if len(enq.taskIDs) != 1 {
		t.Fatalf("expected 1 enqueued upgrade task after DASH recovery, got %+v", enq)
	}
	if err := b.dl.WaitTasks(ctx, enq.taskIDs...); err != nil {
		t.Fatalf("WaitTasks upgrade after durl recovery: %v", err)
	}
	upgraded, ok, err := b.lib.GetItem("bilibili:video:BV1durl000010")
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if len(upgraded.Parts) != 1 || upgraded.Parts[0].Video.Quality != 120 || upgraded.Parts[0].Available.Downgraded {
		t.Fatalf("expected upgraded 4K part with Downgraded=false, got %+v", upgraded.Parts)
	}
}

func TestBilibiliProbeAudioToggleAndMultiPartPartialDowngradeE2E(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	videoM4S, err := download.BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	aacM4S, err := download.BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	// Create a clean progressive sidecar .m4a for audio-toggle E2E tests.
	tmpDir := t.TempDir()
	rawAudioPath := filepath.Join(tmpDir, "raw.m4s")
	progSidecarPath := filepath.Join(tmpDir, "prog.m4a")
	if err := os.WriteFile(rawAudioPath, aacM4S, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := download.DefragmentAudioM4SContext(context.Background(), rawAudioPath, progSidecarPath); err != nil {
		t.Fatal(err)
	}
	progSidecarBytes, err := os.ReadFile(progSidecarPath)
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu            sync.Mutex
		remoteHasFlac = true
		srvURL        string
	)
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/nav":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":6102,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			w.Header().Set("Content-Type", "application/json")
			bvid := r.URL.Query().Get("bvid")
			if bvid == "BV1mp2p000001" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid":     bvid,
						"aid":      61022,
						"title":    "2P 部分降级升级测试",
						"desc":     "简介",
						"pubdate":  nowStart.Add(-30 * 24 * time.Hour).Unix(),
						"duration": 2,
						"owner":    map[string]any{"mid": 6102, "name": "合成UP"},
						"pages": []map[string]any{
							{"cid": 610221, "page": 1, "part": "P1", "duration": 1},
							{"cid": 610222, "page": 2, "part": "P2", "duration": 1},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      61021,
					"title":    "音频偏好切换升级测试",
					"desc":     "简介",
					"pubdate":  nowStart.Add(-30 * 24 * time.Hour).Unix(),
					"duration": 1,
					"owner":    map[string]any{"mid": 6102, "name": "合成UP"},
					"pages":    []map[string]any{{"cid": 610211, "page": 1, "part": "P1", "duration": 1}},
				},
			})
		case "/x/player/wbi/playurl":
			w.Header().Set("Content-Type", "application/json")
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			switch cid {
			case 610211:
				mu.Lock()
				hasFlac := remoteHasFlac
				mu.Unlock()
				dash := map[string]any{
					"duration": 1,
					"video": []map[string]any{
						{"id": 120, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/video.m4s"},
						{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/video.m4s"},
					},
					"audio": []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": srvURL + "/audio.m4s"}},
				}
				if hasFlac {
					dash["flac"] = map[string]any{"display": true, "audio": map[string]any{"id": 30251, "codecs": "fLaC", "baseUrl": srvURL + "/audio.m4s"}}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"quality": 120, "accept_quality": []int{120, 80}, "dash": dash},
				})
			case 610221:
				// P1 remotely downgraded to 720P (64) while local P1 is 4K (120).
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"quality":        64,
						"accept_quality": []int{120, 80, 64},
						"dash": map[string]any{
							"duration": 1,
							"video":    []map[string]any{{"id": 64, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/video.m4s"}},
							"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": srvURL + "/audio.m4s"}},
						},
					},
				})
			case 610222:
				// P2 genuinely upgradable from 1080P (80) to 4K (120).
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"quality":        120,
						"accept_quality": []int{120, 80, 64},
						"dash": map[string]any{
							"duration": 1,
							"video":    []map[string]any{{"id": 120, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/video.m4s"}},
							"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": srvURL + "/audio.m4s"}},
						},
					},
				})
			default:
				http.NotFound(w, r)
			}
		case "/x/player/wbi/v2":
			w.Header().Set("Content-Type", "application/json")
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			bvid := r.URL.Query().Get("bvid")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"bvid": bvid, "cid": cid, "view_points": []any{}},
			})
		case "/video.m4s":
			w.Header().Set("Content-Length", strconv.Itoa(len(videoM4S)))
			_, _ = w.Write(videoM4S)
		case "/audio.m4s":
			w.Header().Set("Content-Length", strconv.Itoa(len(aacM4S)))
			_, _ = w.Write(aacM4S)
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
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_bl2; bili_jct=csrf_bl2; DedeUserID=6102", ""); err != nil {
		t.Fatal(err)
	}

	// Subcase A: User STILL has PreferLosslessAudio=true, remote dropped FLAC -> probe MUST refuse upgrade!
	curSet := b.GetSettings()
	curSet.VideoQuality = "best"
	curSet.Download.VideoQuality = "best"
	curSet.AudioQuality = "best"
	curSet.Download.PreferLosslessAudio = true
	curSet.Download.PreferDolbyAudio = true
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	remoteHasFlac = false
	mu.Unlock()

	dirA := filepath.Join(b.lib.CacheDir(), "bilibili", "6102", "videos", "BV1atogE2E001")
	p1A := writeVerifiedLocalFile(t, dirA, "P01.mp4", []byte("LOCAL_1080P_FLAC_A"), "video", 1920, 1080, 1)
	sideA := writeVerifiedLocalFile(t, dirA, "P01.audio-30251.m4a", progSidecarBytes, "audio", 0, 0, 1)
	savedA, err := b.lib.SaveItem(dirA, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1atogE2E001",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "音频偏好切换升级测试",
		Desc:                 "简介",
		PubTs:                nowStart.Add(-30 * 24 * time.Hour).Unix(),
		Duration:             1,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 6102, UID: "6102", Name: "合成UP"},
		Media:                []library.MediaFile{p1A, sideA},
		Parts: []library.VideoPartRecord{{
			CID: 610211, Page: 1, Title: "P1", Duration: 1, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video: library.PartVideoInfo{Quality: 80, QualityName: bilibili.QualityName(80)},
			Audio: library.PartAudioInfo{Quality: 30251, Name: "Hi-Res 无损", SavedAs: "P01.audio-30251.m4a"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	enqRefused, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{
		BVID: "BV1atogE2E001", Title: "音频偏好切换升级测试", Description: "简介", DurationSec: 1,
	}, savedA, QueueOriginFullCache, 6102)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(flac enabled, remote dropped flac): %v", err)
	}
	if !enqRefused.probedNoTask || len(enqRefused.taskIDs) > 0 {
		t.Fatalf("when PreferLosslessAudio=true and remote drops FLAC, must NOT enqueue upgrade, got %+v", enqRefused)
	}

	// Subcase B: User disables PreferLosslessAudio/PreferDolbyAudio (AudioQuality=192k) ->
	// probe MUST enqueue upgrade and upgrade 1080P -> 4K without ErrRemoteDegradedRefused, preserving P01.audio-30251.m4a!
	curSet = b.GetSettings()
	curSet.AudioQuality = "192k"
	curSet.Download.PreferLosslessAudio = false
	curSet.Download.PreferDolbyAudio = false
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	remoteHasFlac = true
	mu.Unlock()
	enqAllowed, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{
		BVID: "BV1atogE2E001", Title: "音频偏好切换升级测试", Description: "简介", DurationSec: 1,
	}, savedA, QueueOriginFullCache, 6102)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(audio pref lowered): %v", err)
	}
	if len(enqAllowed.taskIDs) != 1 {
		t.Fatalf("expected 1 enqueued upgrade task after disabling lossless/dolby, got %+v", enqAllowed)
	}
	if err := b.dl.WaitTasks(ctx, enqAllowed.taskIDs...); err != nil {
		t.Fatalf("WaitTasks audio-toggle upgrade: %v", err)
	}
	afterA, ok, err := b.lib.GetItem("bilibili:video:BV1atogE2E001")
	if err != nil || !ok {
		t.Fatalf("GetItem(afterA): ok=%v err=%v", ok, err)
	}
	if afterA.Parts[0].Video.Quality != 120 || afterA.Parts[0].Audio.Quality != 30251 || afterA.CacheStandardVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("unexpected metadata after audio-toggle 4K upgrade: parts=%+v std=%d", afterA.Parts, afterA.CacheStandardVersion)
	}

	// Subcase C: Multi-part E2E — P1 remotely downgraded (4K->720P), P2 upgradable (1080P->4K).
	// Probe enqueues upgrade, executeUpgradeTask skips P1 (untouched!) and upgrades P2 to 4K without stamping v4!
	dirC := filepath.Join(b.lib.CacheDir(), "bilibili", "6102", "videos", "BV1mp2p000001")
	p1OrigBytes := []byte("LOCAL_4K_P1_UNTOUCHED")
	p1C := writeVerifiedLocalFile(t, dirC, "P01.mp4", p1OrigBytes, "video", 3840, 2160, 1)
	p2C := writeVerifiedLocalFile(t, dirC, "P02.mp4", []byte("LOCAL_1080P_P2_OLD"), "video", 1920, 1080, 1)
	savedC, err := b.lib.SaveItem(dirC, library.ItemMetadata{
		Version:              1,
		ID:                   "video:BV1mp2p000001",
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "2P 部分降级升级测试",
		Desc:                 "简介",
		PubTs:                nowStart.Add(-30 * 24 * time.Hour).Unix(),
		Duration:             2,
		CacheStandardVersion: 3,
		RemotePartCount:      2,
		ExpectedPages:        []int{1, 2},
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 6102, UID: "6102", Name: "合成UP"},
		Media:                []library.MediaFile{p1C, p2C},
		Parts: []library.VideoPartRecord{
			{
				CID: 610221, Page: 1, Title: "P1", Duration: 1, File: "P01.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
				Video: library.PartVideoInfo{Quality: 120, QualityName: bilibili.QualityName(120)},
				Audio: library.PartAudioInfo{Quality: 30280, Name: "192K 高音质", SavedAs: "P01.mp4"},
			},
			{
				CID: 610222, Page: 2, Title: "P2", Duration: 1, File: "P02.mp4",
				DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
				Video: library.PartVideoInfo{Quality: 80, QualityName: bilibili.QualityName(80)},
				Audio: library.PartAudioInfo{Quality: 30280, Name: "192K 高音质", SavedAs: "P02.mp4"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	enqMP, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{
		BVID: "BV1mp2p000001", Title: "2P 部分降级升级测试", Description: "简介", DurationSec: 2,
	}, savedC, QueueOriginFullCache, 6102)
	if err != nil {
		t.Fatalf("probeBilibiliCachedVideo(multi-part): %v", err)
	}
	if len(enqMP.taskIDs) != 1 {
		t.Fatalf("expected 1 enqueued upgrade task for P2 upgrade, got %+v", enqMP)
	}
	if err := b.dl.WaitTasks(ctx, enqMP.taskIDs...); err != nil {
		t.Fatalf("WaitTasks multi-part partial-downgrade upgrade: %v", err)
	}

	gotP1Bytes, err := os.ReadFile(filepath.Join(dirC, "P01.mp4"))
	if err != nil || string(gotP1Bytes) != string(p1OrigBytes) {
		t.Fatalf("P1 local 4K file must stay untouched, err=%v got=%q", err, string(gotP1Bytes))
	}
	if sumP2, iErr := download.InspectMP4File(filepath.Join(dirC, "P02.mp4")); iErr != nil || !sumP2.MoovBeforeMdat || sumP2.TrackCount != 2 {
		t.Fatalf("P2 upgraded MP4 must be valid 2-track progressive MP4: sum=%+v err=%v", sumP2, iErr)
	}
	afterC, ok, err := b.lib.GetItem("bilibili:video:BV1mp2p000001")
	if err != nil || !ok {
		t.Fatalf("GetItem(afterC): ok=%v err=%v", ok, err)
	}
	if afterC.Parts[0].Video.Quality != 120 || afterC.Parts[1].Video.Quality != 120 {
		t.Fatalf("expected P1=120 (untouched) and P2=120 (upgraded), got P1=%d P2=%d", afterC.Parts[0].Video.Quality, afterC.Parts[1].Video.Quality)
	}
	if afterC.CacheStandardVersion != 3 {
		t.Fatalf("CacheStandardVersion=%d, must NOT falsely stamp v4 when P1 was downgraded", afterC.CacheStandardVersion)
	}
}

func TestBilibiliProbeStandardVersionStampGuardsBL3(t *testing.T) {
	t.Parallel()
	nowStart := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	clock := newFakeQueueClock(nowStart)

	fragAudio, err := download.BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}

	var srvURL string
	biliSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = fmt.Fprint(w, `{"code":0,"data":{"isLogin":true,"mid":6103,"uname":"合成测试","wbi_img":{"img_url":"https://i0.hdslb.com/bfs/wbi/7cd084941338484aae1ad9425b84077c.png","sub_url":"https://i0.hdslb.com/bfs/wbi/4932caff0ff746eab6f01bf08b70ac45.png"}}}`)
		case "/x/web-interface/wbi/view", "/x/web-interface/view":
			bvid := r.URL.Query().Get("bvid")
			cid := int64(610301)
			switch bvid {
			case "BV1bl3s000002":
				cid = 610302
			case "BV1bl3s000003":
				cid = 610303
			case "BV1bl3s000004":
				cid = 610304
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":     bvid,
					"aid":      61030,
					"title":    "BL-3 盖章守卫测试",
					"desc":     "简介",
					"pubdate":  nowStart.Add(-30 * 24 * time.Hour).Unix(),
					"duration": 60,
					"owner":    map[string]any{"mid": 6103, "name": "合成UP"},
					"pages":    []map[string]any{{"cid": cid, "page": 1, "part": "P1", "duration": 60}},
				},
			})
		case "/x/player/wbi/playurl":
			cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
			switch cid {
			case 610301:
				// Delivered 80 (matches local 80), but AcceptQuality lists 120 -> Available.Downgraded=true!
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"quality":        80,
						"accept_quality": []int{120, 80, 64},
						"dash": map[string]any{
							"duration": 60,
							"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/v"}},
							"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": srvURL + "/a"}},
						},
					},
				})
			case 610302, 610304:
				// Clean non-downgraded match at 80 + FLAC 30251 (or 192K 30280).
				dash := map[string]any{
					"duration": 60,
					"video":    []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": srvURL + "/v"}},
					"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": srvURL + "/a"}},
				}
				if cid == 610302 {
					dash["flac"] = map[string]any{"display": true, "audio": map[string]any{"id": 30251, "codecs": "fLaC", "baseUrl": srvURL + "/f"}}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"quality":        80,
						"accept_quality": []int{80, 64},
						"dash":           dash,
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
	if _, err := b.ImportCookie(ctx, "SESSDATA=synth_bl3; bili_jct=csrf_bl3; DedeUserID=6103", ""); err != nil {
		t.Fatal(err)
	}
	curSet := b.GetSettings()
	curSet.VideoQuality = "best"
	curSet.Download.VideoQuality = "best"
	curSet.Download.SaveCover = false
	curSet.Download.SaveDanmaku = false
	curSet.Download.SaveSubtitles = false
	curSet.Download.PreferLosslessAudio = true
	curSet.Download.PreferDolbyAudio = true
	if _, err := b.UpdateSettings(curSet); err != nil {
		t.Fatal(err)
	}

	// Unit checks for bilibiliVideoCanStampStandardMeta on Status != complete, len(Missing) > 0, and Downgraded part.
	if bilibiliVideoCanStampStandardMeta(library.ItemMetadata{Status: "partial"}) {
		t.Fatal("partial status must NOT pass bilibiliVideoCanStampStandardMeta")
	}
	if bilibiliVideoCanStampStandardMeta(library.ItemMetadata{
		Status:  "complete",
		Missing: []library.MissingRecord{{Item: "P01.danmaku.xml", Reason: "missing"}},
	}) {
		t.Fatal("non-empty Missing must NOT pass bilibiliVideoCanStampStandardMeta")
	}
	if bilibiliVideoCanStampStandardMeta(library.ItemMetadata{
		Status: "complete",
		Parts:  []library.VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4", Available: library.PartAvailableInfo{Downgraded: true}}},
	}) {
		t.Fatal("downgraded part must NOT pass bilibiliVideoCanStampStandardMeta")
	}

	// Case 1: Post-PlayURL no-op path where part.Available.Downgraded == true ->
	// MUST NOT stamp CacheStandardVersion = 4, while arming RecheckedStandardVersion = 4 Gate C cooldown!
	dir1 := filepath.Join(b.lib.CacheDir(), "bilibili", "6103", "videos", "BV1bl3s000001")
	p1 := writeVerifiedLocalFile(t, dir1, "P01.mp4", []byte("V1_DOWNGRADED_80"), "video", 1920, 1080, 60)
	saved1, err := b.lib.SaveItem(dir1, library.ItemMetadata{
		Version: 1, ID: "video:BV1bl3s000001", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "BL-3 盖章守卫测试", Desc: "简介", PubTs: nowStart.Add(-30 * 24 * time.Hour).Unix(), Duration: 60,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 6103, UID: "6103", Name: "合成UP"},
		Media:                []library.MediaFile{p1},
		Parts: []library.VideoPartRecord{{
			CID: 610301, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video: library.PartVideoInfo{Quality: 80},
			Audio: library.PartAudioInfo{Quality: 30280},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{BVID: "BV1bl3s000001", Title: "BL-3 盖章守卫测试", Description: "简介", DurationSec: 60}, saved1, QueueOriginFullCache, 6103); err != nil {
		t.Fatalf("probe Case 1: %v", err)
	}
	after1, ok, err := b.lib.GetItem("bilibili:video:BV1bl3s000001")
	if err != nil || !ok {
		t.Fatalf("GetItem(after1): ok=%v err=%v", ok, err)
	}
	if after1.CacheStandardVersion != 3 {
		t.Fatalf("Case 1: downgraded part MUST NOT stamp v4, got CacheStandardVersion=%d", after1.CacheStandardVersion)
	}
	if !after1.Parts[0].Available.Downgraded || after1.RecheckedAt == "" || after1.RecheckedStandardVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("Case 1: expected Downgraded=true + Gate C cooldown armed, got part=%+v rechecked=%q recheckedStd=%d", after1.Parts[0].Available, after1.RecheckedAt, after1.RecheckedStandardVersion)
	}

	// Case 2: Post-PlayURL no-op path with pending fragmented audio sidecar ->
	// MUST NOT stamp CacheStandardVersion = 4 or hide behind RecheckedStandardVersion = 4!
	dir2 := filepath.Join(b.lib.CacheDir(), "bilibili", "6103", "videos", "BV1bl3s000002")
	p2 := writeVerifiedLocalFile(t, dir2, "P01.mp4", []byte("V1_FRAG_SIDECAR"), "video", 1920, 1080, 60)
	side2 := writeVerifiedLocalFile(t, dir2, "P01.audio-30251.m4a", fragAudio, "audio", 0, 0, 1)
	saved2, err := b.lib.SaveItem(dir2, library.ItemMetadata{
		Version: 1, ID: "video:BV1bl3s000002", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "BL-3 盖章守卫测试", Desc: "简介", PubTs: nowStart.Add(-30 * 24 * time.Hour).Unix(), Duration: 60,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 6103, UID: "6103", Name: "合成UP"},
		Media:                []library.MediaFile{p2, side2},
		Parts: []library.VideoPartRecord{{
			CID: 610302, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video: library.PartVideoInfo{Quality: 80},
			Audio: library.PartAudioInfo{Quality: 30251, SavedAs: "P01.audio-30251.m4a"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{BVID: "BV1bl3s000002", Title: "BL-3 盖章守卫测试", Description: "简介", DurationSec: 60}, saved2, QueueOriginFullCache, 6103); err != nil {
		t.Fatalf("probe Case 2: %v", err)
	}
	after2, ok, err := b.lib.GetItem("bilibili:video:BV1bl3s000002")
	if err != nil || !ok {
		t.Fatalf("GetItem(after2): ok=%v err=%v", ok, err)
	}
	if after2.CacheStandardVersion != 3 || after2.RecheckedStandardVersion != 0 {
		t.Fatalf("Case 2: pending fragmented sidecar MUST NOT stamp v4 or hide behind RecheckedStandardVersion=4, got std=%d recheckedStd=%d", after2.CacheStandardVersion, after2.RecheckedStandardVersion)
	}

	// Case 3: Streams-at-ceiling shortcut path (0 PlayURL calls) with pending fragmented audio sidecar ->
	// MUST NOT stamp CacheStandardVersion = 4 either!
	dir3 := filepath.Join(b.lib.CacheDir(), "bilibili", "6103", "videos", "BV1bl3s000003")
	p3 := writeVerifiedLocalFile(t, dir3, "P01.mp4", []byte("V1_CEILING_FRAG"), "video", 1920, 1080, 60)
	side3 := writeVerifiedLocalFile(t, dir3, "P01.audio-30251.m4a", fragAudio, "audio", 0, 0, 1)
	saved3, err := b.lib.SaveItem(dir3, library.ItemMetadata{
		Version: 1, ID: "video:BV1bl3s000003", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "BL-3 盖章守卫测试", Desc: "简介", PubTs: nowStart.Add(-30 * 24 * time.Hour).Unix(), Duration: 60,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 6103, UID: "6103", Name: "合成UP"},
		Media:                []library.MediaFile{p3, side3},
		Parts: []library.VideoPartRecord{{
			CID: 610303, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video:     library.PartVideoInfo{Quality: 80},
			Audio:     library.PartAudioInfo{Quality: 30251, SavedAs: "P01.audio-30251.m4a"},
			Available: library.PartAvailableInfo{BestVideo: 80, BestAudio: 30251, HasFlac: true, ProbedAt: nowStart.Add(-24 * time.Hour).Format(time.RFC3339)},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{BVID: "BV1bl3s000003", Title: "BL-3 盖章守卫测试", Description: "简介", DurationSec: 60}, saved3, QueueOriginFullCache, 6103); err != nil {
		t.Fatalf("probe Case 3: %v", err)
	}
	after3, ok, err := b.lib.GetItem("bilibili:video:BV1bl3s000003")
	if err != nil || !ok {
		t.Fatalf("GetItem(after3): ok=%v err=%v", ok, err)
	}
	if after3.CacheStandardVersion != 3 || after3.RecheckedStandardVersion != 0 {
		t.Fatalf("Case 3: ceiling shortcut with pending fragmented sidecar MUST NOT stamp v4, got std=%d recheckedStd=%d", after3.CacheStandardVersion, after3.RecheckedStandardVersion)
	}

	// Case 4: Clean complete item (no downgrade, no missing, no pending sidecar defrag) -> DOES stamp v4!
	dir4 := filepath.Join(b.lib.CacheDir(), "bilibili", "6103", "videos", "BV1bl3s000004")
	p4 := writeVerifiedLocalFile(t, dir4, "P01.mp4", []byte("V1_CLEAN_80"), "video", 1920, 1080, 60)
	saved4, err := b.lib.SaveItem(dir4, library.ItemMetadata{
		Version: 1, ID: "video:BV1bl3s000004", Site: "bilibili", Kind: "video", Status: "complete",
		Title: "BL-3 盖章守卫测试", Desc: "简介", PubTs: nowStart.Add(-30 * 24 * time.Hour).Unix(), Duration: 60,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 6103, UID: "6103", Name: "合成UP"},
		Media:                []library.MediaFile{p4},
		Parts: []library.VideoPartRecord{{
			CID: 610304, Page: 1, Title: "P1", Duration: 60, File: "P01.mp4",
			DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
			Video: library.PartVideoInfo{Quality: 80},
			Audio: library.PartAudioInfo{Quality: 30280},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := b.probeBilibiliCachedVideo(ctx, bilibili.UserVideoItem{BVID: "BV1bl3s000004", Title: "BL-3 盖章守卫测试", Description: "简介", DurationSec: 60}, saved4, QueueOriginFullCache, 6103); err != nil {
		t.Fatalf("probe Case 4: %v", err)
	}
	after4, ok, err := b.lib.GetItem("bilibili:video:BV1bl3s000004")
	if err != nil || !ok {
		t.Fatalf("GetItem(after4): ok=%v err=%v", ok, err)
	}
	if after4.CacheStandardVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("Case 4: clean healthy item should stamp v4 (%d), got %d", library.BilibiliVideoStandardVersion, after4.CacheStandardVersion)
	}
}
