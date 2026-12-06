package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestBilibiliPreDownloadPreviewDurationGuardInVideoAndReplace(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var srvURL string
	var mediaHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     bvid,
				"aid":      170901,
				"title":    "长视频试看预检测试",
				"pic":      srvURL + "/media/cover.jpg",
				"pubdate":  1700000000,
				"duration": 600,
				"owner":    map[string]any{"mid": 901, "name": "Creator901"},
				"pages": []map[string]any{
					{"cid": 90101, "page": 1, "part": "P1", "duration": 600, "dimension": map[string]any{"width": 1920, "height": 1080}},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		// is_preview is intentionally false, but timelength is 60s (< 50% of 600s and <= 390s).
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"is_preview":     false,
				"timelength":     60000,
				"quality":        80,
				"accept_quality": []int{80},
				"dash": map[string]any{
					"duration": 60,
					"video": []map[string]any{
						{"id": 80, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 500000},
					},
					"audio": []map[string]any{
						{"id": 30280, "baseUrl": srvURL + "/media/audio.m4s", "codecs": "mp4a.40.2", "bandwidth": 192000},
					},
				},
			},
		})
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		mediaHits.Add(1)
		http.ServeContent(w, r, "video.m4s", time.Unix(0, 0), bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
		mediaHits.Add(1)
		http.ServeContent(w, r, "audio.m4s", time.Unix(0, 0), bytes.NewReader(aBytes))
	})
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "cover.jpg", time.Unix(0, 0), bytes.NewReader(syntheticJPEG))
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL
	ctx := context.Background()

	// 1. Fresh cacheVideoPart rejects truncated preview before fetching any video/audio stream.
	freshTask := Task{TaskID: "preview-fresh", Kind: "video", Site: "bilibili", TargetID: "BV1prev000001"}
	err = mgr.executeVideoTask(ctx, &freshTask)
	if !bilibili.IsKind(err, bilibili.ErrKindUnavailable) && site.KindOf(err) != site.ErrKindUnavailable {
		t.Fatalf("expected ErrKindUnavailable for truncated preview in executeVideoTask, got %v", err)
	}
	if mediaHits.Load() != 0 {
		t.Fatalf("expected 0 media segment downloads on preview rejection, got %d", mediaHits.Load())
	}

	// 2. Replace path (executeBilibiliVideoConflictReplace) also rejects truncated preview before downloading
	//    and keeps the verified local V1 file intact.
	itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "901", "videos", "BV1prev000002")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	v1Path := filepath.Join(itemDir, "P01.mp4")
	v1Body := []byte("VERIFIED_FULL_V1_MP4")
	if err := os.WriteFile(v1Path, v1Body, 0o600); err != nil {
		t.Fatal(err)
	}
	v1Sum := sha256.Sum256(v1Body)
	v1Meta := library.ItemMetadata{
		Version:  1,
		Site:     "bilibili",
		Kind:     "video",
		ID:       "video:BV1prev000002",
		Status:   "complete",
		Title:    "旧完整版",
		Duration: 600,
		Author:   library.ItemAuthor{Mid: 901, Name: "Creator901"},
		Media:    []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(v1Body)), SHA256: hex.EncodeToString(v1Sum[:])}},
		Parts: []library.VideoPartRecord{{
			CID:      90100, // distinct CID triggers conflict replace staging
			Page:     1,
			Duration: 600,
			File:     "P01.mp4",
			Video:    library.PartVideoInfo{Quality: 80, Width: 1920, Height: 1080},
			Audio:    library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
		}},
	}
	if _, err := libStore.SaveItem(itemDir, v1Meta); err != nil {
		t.Fatal(err)
	}

	repTask := Task{
		TaskID:             "preview-replace",
		Kind:               "video",
		Site:               "bilibili",
		TargetID:           "BV1prev000002",
		ConflictResolution: ConflictResolveUseRemote,
		Source:             "manual",
	}
	err = mgr.executeVideoTask(ctx, &repTask)
	if !errors.Is(err, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused in replace path on truncated preview, got %v", err)
	}
	if mediaHits.Load() != 0 {
		t.Fatalf("expected 0 media segment downloads on replace preview rejection, got %d", mediaHits.Load())
	}
	gotBody, rErr := os.ReadFile(v1Path)
	if rErr != nil || !bytes.Equal(gotBody, v1Body) {
		t.Fatalf("local V1 MP4 was modified on preview refusal: err=%v body=%q", rErr, string(gotBody))
	}
}

func TestBilibiliDanmakuPIDAndWBIFallbackDuringVideoCache(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var srvURL string
	var gotUnsignedPID atomic.Value
	var gotWBIPID atomic.Value
	var wbiHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     "BV1dmWbi00001",
				"aid":      55667788,
				"title":    "弹幕 WBI 回退测试",
				"pic":      srvURL + "/media/cover.jpg",
				"pubdate":  1700000000,
				"duration": 2,
				"owner":    map[string]any{"mid": 902, "name": "Creator902"},
				"pages": []map[string]any{
					{"cid": 90201, "page": 1, "part": "P1", "duration": 2, "dimension": map[string]any{"width": 16, "height": 16}},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        80,
				"accept_quality": []int{80},
				"dash": map[string]any{
					"duration": 2,
					"video": []map[string]any{
						{"id": 80, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1", "width": 16, "height": 16, "bandwidth": 500000},
					},
					"audio": []map[string]any{
						{"id": 30280, "baseUrl": srvURL + "/media/audio.m4s", "codecs": "mp4a.40.2", "bandwidth": 192000},
					},
				},
			},
		})
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		gotUnsignedPID.Store(r.URL.Query().Get("pid"))
		_, _ = w.Write([]byte(`{"code":-352,"message":"风控校验失败"}`))
	})
	mux.HandleFunc("/x/v2/dm/wbi/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		wbiHits.Add(1)
		gotWBIPID.Store(r.URL.Query().Get("pid"))
		_, _ = w.Write(bilibili.EncodeDmSegMobileReply([]bilibili.DanmakuElem{
			{ID: 7, IDStr: "7", Progress: 500, Content: "wbi-fallback-ok"},
		}))
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": "BV1dmWbi00001", "cid": 90201, "subtitle": map[string]any{"subtitles": []any{}}}})
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "video.m4s", time.Unix(0, 0), bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "audio.m4s", time.Unix(0, 0), bytes.NewReader(aBytes))
	})
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "cover.jpg", time.Unix(0, 0), bytes.NewReader(syntheticJPEG))
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL

	task := Task{TaskID: "dm-wbi-1", Kind: "video", Site: "bilibili", TargetID: "BV1dmWbi00001"}
	if err := mgr.executeVideoTask(context.Background(), &task); err != nil {
		t.Fatalf("executeVideoTask: %v", err)
	}
	if wbiHits.Load() != 1 {
		t.Fatalf("expected 1 WBI danmaku fallback hit, got %d", wbiHits.Load())
	}
	if got, _ := gotUnsignedPID.Load().(string); got != "55667788" {
		t.Fatalf("unsigned danmaku pid = %q, want 55667788", got)
	}
	if got, _ := gotWBIPID.Load().(string); got != "55667788" {
		t.Fatalf("WBI danmaku pid = %q, want 55667788", got)
	}
	got, ok, err := libStore.GetItem(library.CanonicalItemKey("bilibili", "video", "BV1dmWbi00001"))
	if err != nil || !ok || len(got.Parts) != 1 || got.Parts[0].DanmakuState != "saved" {
		t.Fatalf("expected danmaku saved after WBI fallback, got ok=%v err=%v item=%+v", ok, err, got)
	}
	dmRaw, err := os.ReadFile(filepath.Join(got.ItemDir, got.Parts[0].Danmaku))
	if err != nil || !strings.Contains(string(dmRaw), "wbi-fallback-ok") {
		t.Fatalf("saved danmaku missing expected content: err=%v raw=%q", err, string(dmRaw))
	}
}

func TestBilibiliPartHasUpgradeAvailableResolutionAwareCaps(t *testing.T) {
	t.Parallel()
	cfg2160 := settings.DownloadSettings{VideoQuality: "2160"}
	cfg1080 := settings.DownloadSettings{VideoQuality: "1080"}
	cfgBest := settings.DownloadSettings{VideoQuality: "best"}

	// 1. 4K DoVi cached under 2160 cap when 8K exists -> NOT upgradeable.
	p4kDoVi := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 126, Width: 3840, Height: 2160},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 127, BestAudio: 30280, Returned: []int{127, 126, 120, 116, 80}},
	}
	if bilibiliPartHasUpgradeAvailable(p4kDoVi, cfg2160) {
		t.Fatal("4K DoVi under 2160 cap must NOT report upgrade available for 8K")
	}
	if !bilibiliPartHasUpgradeAvailable(p4kDoVi, cfgBest) {
		t.Fatal("4K DoVi under best MUST report upgrade available when 8K exists")
	}

	// 2. 4K SDR cached under 2160 cap when 4K DoVi exists -> upgradeable!
	p4kSDR := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 120, Width: 3840, Height: 2160},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 126, BestAudio: 30280, Returned: []int{126, 120, 116, 80}},
	}
	if !bilibiliPartHasUpgradeAvailable(p4kSDR, cfg2160) {
		t.Fatal("4K SDR under 2160 cap MUST report upgrade available when 4K DoVi exists")
	}

	// 3. 1080P60 cached under 1080 cap:
	//    (a) on a 4K DoVi video ([126,120,116,80]) -> NOT upgradeable!
	p1080On4k := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 116, Width: 1920, Height: 1080},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 126, BestAudio: 30280, Returned: []int{126, 120, 116, 80}},
	}
	if bilibiliPartHasUpgradeAvailable(p1080On4k, cfg1080) {
		t.Fatal("1080P60 on a 4K DoVi video must NOT report upgrade available under 1080 cap")
	}
	//    (b) on a 1080p HDR video ([125,116,80]) -> upgradeable!
	p1080On1080HDR := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 116, Width: 1920, Height: 1080},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 125, BestAudio: 30280, Returned: []int{125, 116, 80}},
	}
	if !bilibiliPartHasUpgradeAvailable(p1080On1080HDR, cfg1080) {
		t.Fatal("1080P60 on a 1080p HDR video MUST report upgrade available under 1080 cap")
	}

	// 4. 1080p DoVi cached when 4K SDR is BestVideo under best -> upgradeable!
	p1080DoViOn4kSDR := library.VideoPartRecord{
		Video:     library.PartVideoInfo{Quality: 126, Width: 1920, Height: 1080},
		Audio:     library.PartAudioInfo{Quality: 30280},
		Available: library.PartAvailableInfo{BestVideo: 120, BestAudio: 30280, Returned: []int{126, 120, 116, 80}},
	}
	if !bilibiliPartHasUpgradeAvailable(p1080DoViOn4kSDR, cfgBest) {
		t.Fatal("1080p DoVi MUST report upgrade available when 4K SDR is BestVideo")
	}
}

func TestBilibiliUpgrade4KSDRBeats1080pHDRAndRefusesDowngrade(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     bvid,
				"aid":      170903,
				"title":    "4K 与 1080p HDR 升级防降级测试",
				"pic":      srvURL + "/media/cover.jpg",
				"pubdate":  1700000000,
				"duration": 2,
				"owner":    map[string]any{"mid": 903, "name": "Creator903"},
				"pages": []map[string]any{
					{"cid": 90301, "page": 1, "part": "P1", "duration": 2, "dimension": map[string]any{"width": 3840, "height": 2160}},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		var tracks []map[string]any
		var accept []int
		if bvid == "BV1up4k000001" {
			// Remote offers 4K SDR (120) + 1080p HDR (125); local is 1080p HDR -> upgrade to 4K SDR.
			accept = []int{125, 120}
			tracks = []map[string]any{
				{"id": 125, "baseUrl": srvURL + "/media/video.m4s", "codecid": 12, "codecs": "hev1", "width": 1920, "height": 1080, "bandwidth": 5000000},
				{"id": 120, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "bandwidth": 15000000},
			}
		} else {
			// Remote only offers 1080p HDR (125); local is 4K SDR -> MUST refuse downgrade!
			accept = []int{125}
			tracks = []map[string]any{
				{"id": 125, "baseUrl": srvURL + "/media/video.m4s", "codecid": 12, "codecs": "hev1", "width": 1920, "height": 1080, "bandwidth": 5000000},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        tracks[len(tracks)-1]["id"],
				"accept_quality": accept,
				"dash": map[string]any{
					"duration": 2,
					"video":    tracks,
					"audio": []map[string]any{
						{"id": 30280, "baseUrl": srvURL + "/media/audio.m4s", "codecs": "mp4a.40.2", "bandwidth": 192000},
					},
				},
			},
		})
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bilibili.EncodeDmSegMobileReply([]bilibili.DanmakuElem{{ID: 1, IDStr: "1", Progress: 100, Content: "ok"}}))
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": r.URL.Query().Get("bvid"), "cid": 90301, "subtitle": map[string]any{"subtitles": []any{}}}})
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "video.m4s", time.Unix(0, 0), bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "audio.m4s", time.Unix(0, 0), bytes.NewReader(aBytes))
	})
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "cover.jpg", time.Unix(0, 0), bytes.NewReader(syntheticJPEG))
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL
	ctx := context.Background()

	seedLocal := func(bvid string, qn, w, h int) string {
		dir := filepath.Join(libStore.CacheDir(), "bilibili", "903", "videos", bvid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		body := []byte("SEED_" + bvid)
		if err := os.WriteFile(filepath.Join(dir, "P01.mp4"), body, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		if _, err := libStore.SaveItem(dir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "video", ID: "video:" + bvid, Status: "complete",
			Title: "4K 与 1080p HDR 升级防降级测试", Duration: 2,
			Author: library.ItemAuthor{Mid: 903, Name: "Creator903"},
			Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}},
			Parts: []library.VideoPartRecord{{
				CID: 90301, Page: 1, Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: qn, Width: w, Height: h},
				Audio: library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// 1. Local 1080p HDR (125) upgrades to 4K SDR (120).
	seedLocal("BV1up4k000001", 125, 1920, 1080)
	upTask := Task{TaskID: "up-4k", Site: "bilibili", Kind: "video", TargetID: "BV1up4k000001", CID: 90301, Page: 1}
	if err := mgr.cacheVideoPart(ctx, &upTask, true, true, nil); err != nil {
		t.Fatalf("expected 1080p HDR -> 4K SDR upgrade to succeed, got %v", err)
	}
	got1, ok, err := libStore.GetItem(library.CanonicalItemKey("bilibili", "video", "BV1up4k000001"))
	if err != nil || !ok || len(got1.Parts) != 1 || got1.Parts[0].Video.Quality != 120 {
		t.Fatalf("expected upgraded part quality=120, got ok=%v err=%v item=%+v", ok, err, got1)
	}

	// 2. Local 4K SDR (120) refuses downgrade to 1080p HDR (125).
	dir2 := seedLocal("BV1dn4k000002", 120, 3840, 2160)
	dnTask := Task{TaskID: "dn-4k", Site: "bilibili", Kind: "video", TargetID: "BV1dn4k000002", CID: 90301, Page: 1}
	if err := mgr.cacheVideoPart(ctx, &dnTask, true, true, nil); !errors.Is(err, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused when remote downgrades 4K SDR to 1080p HDR, got %v", err)
	}
	raw2, rErr := os.ReadFile(filepath.Join(dir2, "P01.mp4"))
	if rErr != nil || string(raw2) != "SEED_BV1dn4k000002" {
		t.Fatalf("local 4K SDR file must remain intact on downgrade refusal, err=%v raw=%q", rErr, string(raw2))
	}
}

func TestBilibiliUpgradePreservesLocalVideoAboveCapWithoutUnwantedVideoUpgrade(t *testing.T) {
	t.Parallel()
	vBytes, err := BuildSyntheticVideoM4S(60, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	flacBytes := buildSynthFragmentedAudioM4SWithCodec(t, "fLaC", 24)

	var srvURL string
	var videoHits atomic.Int32
	var flacHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/x/web-interface/wbi/view", func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"bvid":     bvid,
				"aid":      170904,
				"title":    "超上限保留原画质测试",
				"pic":      srvURL + "/media/cover.jpg",
				"pubdate":  1700000000,
				"duration": 2,
				"owner":    map[string]any{"mid": 904, "name": "Creator904"},
				"pages": []map[string]any{
					{"cid": 90401, "page": 1, "part": "P1", "duration": 2, "dimension": map[string]any{"width": 1920, "height": 1080}},
				},
			},
		})
	})
	mux.HandleFunc("/x/player/wbi/playurl", func(w http.ResponseWriter, r *http.Request) {
		bvid := r.URL.Query().Get("bvid")
		dash := map[string]any{
			"duration": 2,
			"video": []map[string]any{
				{"id": 126, "baseUrl": srvURL + "/media/video.m4s", "codecid": 12, "codecs": "dvh1", "width": 3840, "height": 2160, "bandwidth": 20000000},
				{"id": 120, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1", "width": 3840, "height": 2160, "bandwidth": 15000000},
				{"id": 116, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 6000000},
				{"id": 80, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1", "width": 1920, "height": 1080, "bandwidth": 3000000},
				{"id": 64, "baseUrl": srvURL + "/media/video.m4s", "codecid": 7, "codecs": "avc1", "width": 1280, "height": 720, "bandwidth": 1500000},
			},
			"audio": []map[string]any{
				{"id": 30280, "baseUrl": srvURL + "/media/audio.m4s", "codecs": "mp4a.40.2", "bandwidth": 192000},
			},
		}
		if bvid == "BV1capAud0002" {
			dash["flac"] = map[string]any{
				"display": true,
				"audio":   map[string]any{"id": 30251, "baseUrl": srvURL + "/media/flac.m4s", "codecs": "fLaC", "bandwidth": 900000},
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        126,
				"accept_quality": []int{126, 120, 116, 80, 64},
				"dash":           dash,
			},
		})
	})
	mux.HandleFunc("/x/v2/dm/web/seg.so", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(bilibili.EncodeDmSegMobileReply([]bilibili.DanmakuElem{{ID: 1, IDStr: "1", Progress: 100, Content: "ok"}}))
	})
	mux.HandleFunc("/x/player/wbi/v2", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"bvid": r.URL.Query().Get("bvid"), "cid": 90401, "subtitle": map[string]any{"subtitles": []any{}}}})
	})
	mux.HandleFunc("/media/video.m4s", func(w http.ResponseWriter, r *http.Request) {
		videoHits.Add(1)
		http.ServeContent(w, r, "video.m4s", time.Unix(0, 0), bytes.NewReader(vBytes))
	})
	mux.HandleFunc("/media/audio.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "audio.m4s", time.Unix(0, 0), bytes.NewReader(aBytes))
	})
	mux.HandleFunc("/media/flac.m4s", func(w http.ResponseWriter, r *http.Request) {
		flacHits.Add(1)
		http.ServeContent(w, r, "flac.m4s", time.Unix(0, 0), bytes.NewReader(flacBytes))
	})
	mux.HandleFunc("/media/cover.jpg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		http.ServeContent(w, r, "cover.jpg", time.Unix(0, 0), bytes.NewReader(syntheticJPEG))
	})

	mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
	srvURL = srv.URL
	ctx := context.Background()

	seedLocal := func(bvid string, qn, w, h int) string {
		dir := filepath.Join(libStore.CacheDir(), "bilibili", "904", "videos", bvid)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		body := []byte("SEED_" + bvid)
		if err := os.WriteFile(filepath.Join(dir, "P01.mp4"), body, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(body)
		if _, err := libStore.SaveItem(dir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "video", ID: "video:" + bvid, Status: "complete",
			Title: "超上限保留原画质测试", Duration: 2,
			Author: library.ItemAuthor{Mid: 904, Name: "Creator904"},
			Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}},
			Parts: []library.VideoPartRecord{{
				CID: 90401, Page: 1, Duration: 2, File: "P01.mp4",
				Video: library.PartVideoInfo{Quality: qn, Width: w, Height: h},
				Audio: library.PartAudioInfo{Quality: 30280, SavedAs: "P01.mp4"},
			}},
		}); err != nil {
			t.Fatal(err)
		}
		return dir
	}

	// 1. Cached 1080P (80) under VideoQuality="720" with no audio upgrade:
	//    must NOT upgrade video to 116/126 and must NOT fail with ErrRemoteDegradedRefused.
	cfg := settings.Default(libStore.CacheDir()).Download
	cfg.VideoQuality = "720"
	cfg.PreferLosslessAudio = false
	cfg.PreferDolbyAudio = false
	mgr.UpdateSettings(cfg)

	dir1 := seedLocal("BV1capKeep001", 80, 1920, 1080)
	t1 := Task{TaskID: "cap-keep-80", Site: "bilibili", Kind: "video", TargetID: "BV1capKeep001", CID: 90401, Page: 1}
	if err := mgr.cacheVideoPart(ctx, &t1, true, true, nil); err != nil {
		t.Fatalf("cacheVideoPart(80 under 720 cap, no audio upgrade): %v", err)
	}
	if videoHits.Load() != 0 {
		t.Fatalf("expected 0 video redownloads when keeping 80 under 720 cap, got %d", videoHits.Load())
	}
	raw1, rErr := os.ReadFile(filepath.Join(dir1, "P01.mp4"))
	if rErr != nil || string(raw1) != "SEED_BV1capKeep001" {
		t.Fatalf("local 1080P file must stay untouched, err=%v raw=%q", rErr, string(raw1))
	}

	// 2. Cached 1080P (80) under VideoQuality="720" with PreferLosslessAudio=true and remote FLAC 30251:
	//    upgrades audio to 30251 while keeping video at exact local tier 80 (not 116/126).
	cfg.PreferLosslessAudio = true
	mgr.UpdateSettings(cfg)

	seedLocal("BV1capAud0002", 80, 1920, 1080)
	t2 := Task{TaskID: "cap-audio-80", Site: "bilibili", Kind: "video", TargetID: "BV1capAud0002", CID: 90401, Page: 1}
	if err := mgr.cacheVideoPart(ctx, &t2, true, true, nil); err != nil {
		t.Fatalf("cacheVideoPart(80 under 720 cap, FLAC audio upgrade): %v", err)
	}
	if flacHits.Load() != 1 {
		t.Fatalf("expected 1 FLAC download during audio upgrade, got %d", flacHits.Load())
	}
	got2, ok, err := libStore.GetItem(library.CanonicalItemKey("bilibili", "video", "BV1capAud0002"))
	if err != nil || !ok || len(got2.Parts) != 1 {
		t.Fatalf("GetItem(BV1capAud0002): ok=%v err=%v", ok, err)
	}
	if got2.Parts[0].Video.Quality != 80 {
		t.Fatalf("expected video to remain at exact tier 80 (not upgraded above 720 cap), got %+v", got2.Parts[0].Video)
	}
	if got2.Parts[0].Audio.Quality != 30251 {
		t.Fatalf("expected audio upgraded to FLAC 30251, got %+v", got2.Parts[0].Audio)
	}

	// 3. Cached 4K SDR (120) under VideoQuality="1080" when remote offers 4K DoVi (126) + 4K SDR (120):
	//    must stay at 120 (must NOT upgrade to 126).
	videoHits.Store(0)
	cfg.VideoQuality = "1080"
	cfg.PreferLosslessAudio = false
	mgr.UpdateSettings(cfg)

	dir3 := seedLocal("BV1cap4k00003", 120, 3840, 2160)
	t3 := Task{TaskID: "cap-keep-120", Site: "bilibili", Kind: "video", TargetID: "BV1cap4k00003", CID: 90401, Page: 1}
	if err := mgr.cacheVideoPart(ctx, &t3, true, true, nil); err != nil {
		t.Fatalf("cacheVideoPart(120 under 1080 cap): %v", err)
	}
	if videoHits.Load() != 0 {
		t.Fatalf("expected 0 video redownloads when keeping 4K SDR under 1080 cap, got %d", videoHits.Load())
	}
	raw3, rErr := os.ReadFile(filepath.Join(dir3, "P01.mp4"))
	if rErr != nil || string(raw3) != "SEED_BV1cap4k00003" {
		t.Fatalf("local 4K SDR file must stay untouched, err=%v raw=%q", rErr, string(raw3))
	}
}
