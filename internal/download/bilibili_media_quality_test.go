package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site/bilibili"
)

func TestBilibiliHighTierAudioSidecarsDefragmentedAndVerified(t *testing.T) {
	t.Parallel()
	videoM4S, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	fallbackM4S, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	flacM4S := buildSynthFragmentedAudioM4SWithCodec(t, "fLaC", 24)
	dolbyM4S := buildSynthFragmentedAudioM4SWithCodec(t, "ec-3", 24)

	t.Run("flac_and_dolby_defragmented", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			bvid         string
			prefLossless bool
			prefDolby    bool
			wantSidecar  string
			wantQuality  int
		}{
			{
				name:         "flac_30251",
				bvid:         "BV1flac000001",
				prefLossless: true,
				prefDolby:    true,
				wantSidecar:  "P01.audio-30251.m4a",
				wantQuality:  30251,
			},
			{
				name:         "dolby_30250",
				bvid:         "BV1dolby00002",
				prefLossless: false,
				prefDolby:    true,
				wantSidecar:  "P01.audio-30250.m4a",
				wantQuality:  30250,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var base string
				mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					switch r.URL.Path {
					case "/x/web-interface/wbi/view":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"code": 0,
							"data": map[string]any{
								"bvid":  tc.bvid,
								"title": "synthetic high audio",
								"owner": map[string]any{"mid": 2001, "name": "synth"},
								"pages": []map[string]any{{"cid": 11, "page": 1, "duration": 1}},
							},
						})
					case "/x/player/wbi/playurl":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"code": 0,
							"data": map[string]any{
								"dash": map[string]any{
									"video": []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": base + "/video"}},
									"audio": []map[string]any{{"id": 30280, "codecs": "mp4a", "baseUrl": base + "/aac"}},
									"flac":  map[string]any{"display": true, "audio": map[string]any{"id": 30251, "codecs": "fLaC", "baseUrl": base + "/flac"}},
									"dolby": map[string]any{"type": 2, "audio": []map[string]any{{"id": 30250, "codecs": "ec-3", "bandwidth": 384000, "baseUrl": base + "/dolby"}}},
								},
							},
						})
					case "/x/player/wbi/v2":
						_ = json.NewEncoder(w).Encode(map[string]any{
							"code": 0,
							"data": map[string]any{"bvid": tc.bvid, "cid": 11, "view_points": []any{}},
						})
					case "/video":
						w.Header().Set("Content-Length", strconv.Itoa(len(videoM4S)))
						_, _ = w.Write(videoM4S)
					case "/aac":
						w.Header().Set("Content-Length", strconv.Itoa(len(fallbackM4S)))
						_, _ = w.Write(fallbackM4S)
					case "/flac":
						w.Header().Set("Content-Length", strconv.Itoa(len(flacM4S)))
						_, _ = w.Write(flacM4S)
					case "/dolby":
						w.Header().Set("Content-Length", strconv.Itoa(len(dolbyM4S)))
						_, _ = w.Write(dolbyM4S)
					default:
						http.NotFound(w, r)
					}
				}), 1)
				base = server.URL
				cfg := mgr.dlSettings
				cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
				cfg.PreferLosslessAudio = tc.prefLossless
				cfg.PreferDolbyAudio = tc.prefDolby
				mgr.UpdateSettings(cfg)

				task := Task{Kind: "video", TargetID: tc.bvid, CID: 11, Page: 1}
				if err := mgr.executeVideoTask(context.Background(), &task); err != nil {
					t.Fatalf("executeVideoTask: %v", err)
				}
				item, ok, err := lib.GetItem(tc.bvid)
				if err != nil || !ok || item.Status != "complete" {
					t.Fatalf("expected complete item, got ok=%v err=%v item=%+v", ok, err, item)
				}
				if item.CacheStandardVersion != library.BilibiliVideoStandardVersion {
					t.Fatalf("CacheStandardVersion=%d, want %d", item.CacheStandardVersion, library.BilibiliVideoStandardVersion)
				}
				if len(item.Parts) != 1 || item.Parts[0].Audio.Quality != tc.wantQuality || item.Parts[0].Audio.SavedAs != tc.wantSidecar {
					t.Fatalf("unexpected audio record: %+v", item.Parts)
				}
				sidePath := filepath.Join(item.ItemDir, tc.wantSidecar)
				needs, err := NeedsAudioM4SDefragment(sidePath)
				if err != nil || needs {
					t.Fatalf("sidecar %s must be defragmented: needs=%v err=%v", tc.wantSidecar, needs, err)
				}
				summary, err := InspectMP4File(sidePath)
				if err != nil || !summary.MoovBeforeMdat || summary.TrackCount != 1 {
					t.Fatalf("sidecar %s summary=%+v err=%v", tc.wantSidecar, summary, err)
				}
				mainSummary, err := InspectMP4File(filepath.Join(item.ItemDir, "P01.mp4"))
				if err != nil || !mainSummary.MoovBeforeMdat || mainSummary.TrackCount != 2 {
					t.Fatalf("main MP4 summary=%+v err=%v", mainSummary, err)
				}
			})
		}
	})

	t.Run("corrupt_sidecar_rejected_without_corrupting_main_mp4", func(t *testing.T) {
		var base string
		mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/x/web-interface/wbi/view":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"bvid":  "BV1bad0000003",
						"title": "corrupt sidecar test",
						"owner": map[string]any{"mid": 2001, "name": "synth"},
						"pages": []map[string]any{{"cid": 12, "page": 1, "duration": 1}},
					},
				})
			case "/x/player/wbi/playurl":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"dash": map[string]any{
							"video": []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": base + "/video"}},
							"audio": []map[string]any{{"id": 30280, "codecs": "mp4a", "baseUrl": base + "/aac"}},
							"flac":  map[string]any{"display": true, "audio": map[string]any{"id": 30251, "codecs": "fLaC", "baseUrl": base + "/corrupt-flac"}},
						},
					},
				})
			case "/video":
				w.Header().Set("Content-Length", strconv.Itoa(len(videoM4S)))
				_, _ = w.Write(videoM4S)
			case "/aac":
				w.Header().Set("Content-Length", strconv.Itoa(len(fallbackM4S)))
				_, _ = w.Write(fallbackM4S)
			case "/corrupt-flac":
				bad := []byte("not-a-valid-mp4-or-m4s-payload")
				w.Header().Set("Content-Length", strconv.Itoa(len(bad)))
				_, _ = w.Write(bad)
			default:
				http.NotFound(w, r)
			}
		}), 1)
		base = server.URL
		cfg := mgr.dlSettings
		cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
		cfg.PreferLosslessAudio = true
		mgr.UpdateSettings(cfg)

		task := Task{Kind: "video", TargetID: "BV1bad0000003", CID: 12, Page: 1}
		if err := mgr.executeVideoTask(context.Background(), &task); err == nil {
			t.Fatal("expected error for corrupt non-MP4 high-tier sidecar")
		}
		item, ok, err := lib.GetItem("BV1bad0000003")
		if err != nil {
			t.Fatal(err)
		}
		if ok {
			if _, statErr := os.Stat(filepath.Join(item.ItemDir, "P01.audio-30251.m4a")); !os.IsNotExist(statErr) {
				t.Fatalf("corrupt sidecar must not be committed to final path, statErr=%v", statErr)
			}
		}
	})
}

func TestBilibiliVideoConflictReplaceCoverSniffSidecarDefragAndMissingFallback(t *testing.T) {
	t.Parallel()
	videoM4S, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	highAudioM4S, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	pngCover := buildSynthPNG(t, 160, 120)

	var base string
	var gotCoverPath string
	mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/player/wbi/playurl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"dash": map[string]any{
						"video": []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": base + "/video"}},
						// Intentionally omit dash.audio (FallbackAudio == nil) to verify primary mux fallback.
						"flac": map[string]any{"display": true, "audio": map[string]any{"id": 30251, "codecs": "fLaC", "baseUrl": base + "/flac"}},
					},
				},
			})
		case "/video":
			w.Header().Set("Content-Length", strconv.Itoa(len(videoM4S)))
			_, _ = w.Write(videoM4S)
		case "/flac":
			w.Header().Set("Content-Length", strconv.Itoa(len(highAudioM4S)))
			_, _ = w.Write(highAudioM4S)
		case "/bfs/archive/cover01.jpg":
			gotCoverPath = r.URL.Path
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(pngCover)))
			_, _ = w.Write(pngCover)
		default:
			http.NotFound(w, r)
		}
	}), 1)
	base = server.URL
	cfg := mgr.dlSettings
	cfg.SaveCover = true
	cfg.SaveDanmaku, cfg.SaveSubtitles = false, false
	cfg.PreferLosslessAudio = true
	mgr.UpdateSettings(cfg)

	bvid := "BV1repl000001"
	itemDir := filepath.Join(lib.CacheDir(), "bilibili", "2002", "videos", bvid)
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldCover := buildSynthJPEG(t, 64, 48)
	oldCoverSum := sha256.Sum256(oldCover)
	if err := os.WriteFile(filepath.Join(itemDir, "cover.jpg"), oldCover, 0o600); err != nil {
		t.Fatal(err)
	}
	localMeta, err := lib.SaveItem(itemDir, library.ItemMetadata{
		Version:              1,
		ID:                   bvid,
		Site:                 "bilibili",
		Kind:                 "video",
		Status:               "complete",
		Title:                "old title",
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "bilibili", Mid: 2002, UID: "2002", Name: "synth"},
		Media: []library.MediaFile{{
			Role:   "cover",
			Path:   "cover.jpg",
			Bytes:  int64(len(oldCover)),
			SHA256: hex.EncodeToString(oldCoverSum[:]),
			Source: base + "/bfs/archive/cover01.jpg@100w.webp",
		}},
		Parts: []library.VideoPartRecord{{CID: 99, Page: 1, File: "P01.mp4"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	detail := bilibili.VideoDetail{
		BVID:   bvid,
		Title:  "new title",
		Cover:  base + "/bfs/archive/cover01.jpg@100w.webp",
		Author: bilibili.AuthorInfo{Mid: 2002, Name: "synth"},
		Pages:  []bilibili.VideoPage{{CID: 100, Page: 1, Title: "P1", Duration: 1}},
	}
	task := Task{Kind: "video", TargetID: bvid, CID: 100, Page: 1, ConflictResolution: ConflictResolveUseRemote}
	if err := mgr.executeBilibiliVideoConflictReplace(context.Background(), &task, detail, localMeta, ConflictResolveUseRemote, nil); err != nil {
		t.Fatalf("executeBilibiliVideoConflictReplace: %v", err)
	}
	if gotCoverPath != "/bfs/archive/cover01.jpg" {
		t.Fatalf("cover request did not strip @ suffix: got path %q", gotCoverPath)
	}
	got, ok, err := lib.GetItem(bvid)
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if got.CacheStandardVersion != library.BilibiliVideoStandardVersion {
		t.Fatalf("CacheStandardVersion=%d, want %d", got.CacheStandardVersion, library.BilibiliVideoStandardVersion)
	}
	foundPNGCover := false
	for _, mf := range got.Media {
		if mf.Role == "cover" {
			if mf.Path != "cover.png" {
				t.Fatalf("expected sniffed cover.png, got %q", mf.Path)
			}
			if strings.Contains(mf.Source, "@") {
				t.Fatalf("cover source should strip @ suffix, got %q", mf.Source)
			}
			foundPNGCover = true
		}
	}
	if !foundPNGCover {
		t.Fatalf("missing cover.png in metadata: %+v", got.Media)
	}
	if _, err := os.Stat(filepath.Join(got.ItemDir, "cover.jpg")); !os.IsNotExist(err) {
		t.Fatalf("stale cover.jpg should be removed after replace, err=%v", err)
	}
	sidePath := filepath.Join(got.ItemDir, "P01.audio-30251.m4a")
	if needs, err := NeedsAudioM4SDefragment(sidePath); err != nil || needs {
		t.Fatalf("sidecar must be defragmented after replace: needs=%v err=%v", needs, err)
	}
	mp4Sum, err := InspectMP4File(filepath.Join(got.ItemDir, "P01.mp4"))
	if err != nil || !mp4Sum.MoovBeforeMdat || mp4Sum.TrackCount != 2 {
		t.Fatalf("expected 2-track non-silent progressive MP4 when FallbackAudio==nil, got summary=%+v err=%v", mp4Sum, err)
	}
}

func TestBilibiliDynamicStagedUpgradeAtSuffixLivePhotoMOVAndDowngradeGuard(t *testing.T) {
	t.Parallel()
	smallJPG := buildSynthJPEG(t, 64, 64)
	largePNG := buildSynthPNG(t, 256, 192)
	v1HighPNG := buildSynthPNG(t, 128, 128)
	downgradedJPG := buildSynthJPEG(t, 32, 32)
	movBytes, _ := buildSyntheticQuickTimeLivePhotoMov(t, true, true)

	t.Run("dedupe_preserves_live_url_across_at_suffix", func(t *testing.T) {
		in := []bilibili.DynamicMedia{
			{URL: "https://i0.hdslb.com/bfs/new_dyn/pic01.jpg@320w.webp"},
			{URL: "https://i0.hdslb.com/bfs/new_dyn/pic01.jpg", LiveURL: "https://i0.hdslb.com/bfs/new_dyn/pic01.mov", Width: 1080, Height: 1440},
		}
		got := dedupeDynamicImages(in)
		if len(got) != 1 {
			t.Fatalf("expected 1 deduped image, got %d (%+v)", len(got), got)
		}
		if got[0].LiveURL != "https://i0.hdslb.com/bfs/new_dyn/pic01.mov" || got[0].Width != 1080 || got[0].Height != 1440 {
			t.Fatalf("dedupeDynamicImages lost LiveURL or dimensions: %+v", got[0])
		}
	})

	t.Run("upgrade_at_suffix_repackage_mov_and_reject_downgrade", func(t *testing.T) {
		var base string
		mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/bfs/dyn/img1.jpg":
				w.Header().Set("Content-Type", "image/png")
				w.Header().Set("Content-Length", strconv.Itoa(len(largePNG)))
				_, _ = w.Write(largePNG)
			case "/bfs/dyn/img1.mov":
				w.Header().Set("Content-Type", "video/quicktime")
				w.Header().Set("Content-Length", strconv.Itoa(len(movBytes)))
				_, _ = w.Write(movBytes)
			case "/bfs/dyn/img2.png":
				w.Header().Set("Content-Type", "image/jpeg")
				w.Header().Set("Content-Length", strconv.Itoa(len(downgradedJPG)))
				_, _ = w.Write(downgradedJPG)
			default:
				http.NotFound(w, r)
			}
		}), 1)
		base = server.URL

		dynID := "9001001"
		itemDir := filepath.Join(lib.CacheDir(), "bilibili", "2003", "dynamics", dynID)
		imgDir := filepath.Join(itemDir, "images")
		if err := os.MkdirAll(imgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(imgDir, "01.jpg"), smallJPG, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(imgDir, "02.png"), v1HighPNG, 0o600); err != nil {
			t.Fatal(err)
		}
		sum1 := sha256.Sum256(smallJPG)
		sum2 := sha256.Sum256(v1HighPNG)
		prev, err := lib.SaveItem(itemDir, library.ItemMetadata{
			Version:              1,
			ID:                   "dynamic:" + dynID,
			Site:                 "bilibili",
			Kind:                 "dynamic",
			Status:               "complete",
			Title:                "dyn upgrade",
			CacheStandardVersion: 3,
			Author:               library.ItemAuthor{Site: "bilibili", Mid: 2003, UID: "2003", Name: "synth"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: int64(len(smallJPG)), SHA256: hex.EncodeToString(sum1[:]), Source: base + "/bfs/dyn/img1.jpg@320w.webp"},
				{Role: "image", Path: "images/02.png", Bytes: int64(len(v1HighPNG)), SHA256: hex.EncodeToString(sum2[:]), Source: base + "/bfs/dyn/img2.png@640w.webp"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		dyn := bilibili.DynamicItem{
			ID:        dynID,
			Type:      "DYNAMIC_TYPE_DRAW",
			TypeLabel: "图文动态",
			Text:      "dyn upgrade",
			Author:    bilibili.AuthorInfo{Mid: 2003, Name: "synth"},
			Images: []bilibili.DynamicMedia{
				{URL: base + "/bfs/dyn/img1.jpg", LiveURL: base + "/bfs/dyn/img1.mov"},
				{URL: base + "/bfs/dyn/img2.png"},
			},
		}
		task := Task{Kind: "dynamic", TargetID: dynID}
		err = mgr.executeBilibiliDynamicStaged(
			context.Background(), &task, dyn, prev,
			itemDir, filepath.Join(lib.CacheDir(), "bilibili", "2003"), lib.CacheDir(),
			false, "all", nil, nil, ConflictResolveUseRemote, false,
		)
		if err != nil {
			t.Fatalf("executeBilibiliDynamicStaged: %v", err)
		}

		got, ok, err := lib.GetItem("dynamic:" + dynID)
		if err != nil || !ok {
			t.Fatalf("GetItem: ok=%v err=%v", ok, err)
		}
		if got.CacheStandardVersion != library.BilibiliDynamicStandardVersion {
			t.Fatalf("CacheStandardVersion=%d, want %d", got.CacheStandardVersion, library.BilibiliDynamicStandardVersion)
		}
		byPath := make(map[string]library.MediaFile, len(got.Media))
		for _, mf := range got.Media {
			byPath[mf.Path] = mf
		}
		// Slot 1: upgraded from 64x64 images/01.jpg -> 256x192 images/01.png!
		if mf, ok := byPath["images/01.png"]; !ok || mf.Bytes != int64(len(largePNG)) {
			t.Fatalf("expected upgraded images/01.png, media=%+v", got.Media)
		}
		if _, err := os.Stat(filepath.Join(itemDir, "images", "01.jpg")); !os.IsNotExist(err) {
			t.Fatalf("old images/01.jpg must be cleaned up after upgrade, err=%v", err)
		}
		// Live Photo QuickTime .mov repackaged losslessly to images/01_live.mp4!
		if _, ok := byPath["images/01_live.mp4"]; !ok {
			t.Fatalf("expected repackaged live photo images/01_live.mp4, media=%+v", got.Media)
		}
		if byPath["images/01.png"].Motion != "images/01_live.mp4" {
			t.Fatalf("expected images/01.png Motion=images/01_live.mp4, got %q", byPath["images/01.png"].Motion)
		}
		mp4Sum, err := InspectMP4File(filepath.Join(itemDir, "images", "01_live.mp4"))
		if err != nil || !mp4Sum.MoovBeforeMdat || mp4Sum.TrackCount < 1 {
			t.Fatalf("live photo MP4 summary=%+v err=%v", mp4Sum, err)
		}
		// Slot 2: remote returned 32x32 downgrade -> rejected, V1 128x128 images/02.png preserved!
		if mf, ok := byPath["images/02.png"]; !ok || mf.SHA256 != hex.EncodeToString(sum2[:]) {
			t.Fatalf("downgrade guard should preserve V1 images/02.png (sha=%s), got media=%+v", hex.EncodeToString(sum2[:]), got.Media)
		}
	})
}

func TestBilibiliVideoCoverV4UpgradeAndDowngradeProtection(t *testing.T) {
	t.Parallel()
	smallJPG := buildSynthJPEG(t, 64, 48)
	largePNG := buildSynthPNG(t, 240, 160)
	v1HighPNG := buildSynthPNG(t, 200, 150)
	tinyJPG := buildSynthJPEG(t, 32, 24)

	var base string
	mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/bfs/archive/good.jpg":
			w.Header().Set("Content-Type", "image/png")
			w.Header().Set("Content-Length", strconv.Itoa(len(largePNG)))
			_, _ = w.Write(largePNG)
		case "/bfs/archive/downgrade.png":
			w.Header().Set("Content-Type", "image/jpeg")
			w.Header().Set("Content-Length", strconv.Itoa(len(tinyJPG)))
			_, _ = w.Write(tinyJPG)
		default:
			http.NotFound(w, r)
		}
	}), 1)
	base = server.URL
	cfg := mgr.dlSettings
	cfg.SaveCover = true

	t.Run("upgrade_at_suffix_and_ext_mismatch", func(t *testing.T) {
		dir := filepath.Join(lib.CacheDir(), "bilibili", "2004", "videos", "BV1cov0000001")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cover.jpg"), smallJPG, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(smallJPG)
		meta := library.ItemMetadata{
			Site:                 "bilibili",
			Kind:                 "video",
			ItemDir:              dir,
			CacheStandardVersion: 3,
			Media: []library.MediaFile{{
				Role:   "cover",
				Path:   "cover.jpg",
				Bytes:  int64(len(smallJPG)),
				SHA256: hex.EncodeToString(sum[:]),
				Source: base + "/bfs/archive/good.jpg@200w.webp",
			}},
		}
		task := Task{Kind: "video", TargetID: "BV1cov0000001"}
		if err := mgr.saveVideoCover(context.Background(), &task, &meta, base+"/bfs/archive/good.jpg@200w.webp", cfg); err != nil {
			t.Fatalf("saveVideoCover: %v", err)
		}
		if len(meta.Media) != 1 || meta.Media[0].Path != "cover.png" || strings.Contains(meta.Media[0].Source, "@") {
			t.Fatalf("expected upgraded cover.png with normalized source, got %+v", meta.Media)
		}
		if _, err := os.Stat(filepath.Join(dir, "cover.jpg")); !os.IsNotExist(err) {
			t.Fatalf("old cover.jpg should be removed after upgrade, err=%v", err)
		}
	})

	t.Run("reject_pixel_downgrade_keep_verified_v1", func(t *testing.T) {
		dir := filepath.Join(lib.CacheDir(), "bilibili", "2004", "videos", "BV1cov0000002")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "cover.png"), v1HighPNG, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(v1HighPNG)
		meta := library.ItemMetadata{
			Site:                 "bilibili",
			Kind:                 "video",
			ItemDir:              dir,
			CacheStandardVersion: 3,
			Media: []library.MediaFile{{
				Role:   "cover",
				Path:   "cover.png",
				Bytes:  int64(len(v1HighPNG)),
				SHA256: hex.EncodeToString(sum[:]),
				Source: base + "/bfs/archive/downgrade.png@200w.webp",
			}},
		}
		task := Task{Kind: "video", TargetID: "BV1cov0000002"}
		if err := mgr.saveVideoCover(context.Background(), &task, &meta, base+"/bfs/archive/downgrade.png", cfg); err != nil {
			t.Fatalf("saveVideoCover should retain verified V1 cover instead of failing, got err=%v", err)
		}
		if len(meta.Media) != 1 || meta.Media[0].Path != "cover.png" || meta.Media[0].SHA256 != hex.EncodeToString(sum[:]) {
			t.Fatalf("verified V1 cover.png must be retained on downgrade, got %+v", meta.Media)
		}
	})
}

func TestBilibiliAudioQuality192kDoesNotSetPermanentUpgradeAvailable(t *testing.T) {
	t.Parallel()
	videoM4S, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	aacM4S, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	flacM4S := buildSynthFragmentedAudioM4SWithCodec(t, "fLaC", 24)

	var base string
	mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/web-interface/wbi/view":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"bvid":  "BV1aud192k001",
					"title": "audio 192k cap",
					"owner": map[string]any{"mid": 2005, "name": "synth"},
					"pages": []map[string]any{{"cid": 15, "page": 1, "duration": 1}},
				},
			})
		case "/x/player/wbi/playurl":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"dash": map[string]any{
						"video": []map[string]any{{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": base + "/video"}},
						"audio": []map[string]any{{"id": 30280, "codecs": "mp4a", "baseUrl": base + "/aac"}},
						"flac":  map[string]any{"display": true, "audio": map[string]any{"id": 30251, "codecs": "fLaC", "baseUrl": base + "/flac"}},
						"dolby": map[string]any{"type": 2, "audio": []map[string]any{{"id": 30250, "codecs": "ec-3", "baseUrl": base + "/flac"}}},
					},
				},
			})
		case "/video":
			w.Header().Set("Content-Length", strconv.Itoa(len(videoM4S)))
			_, _ = w.Write(videoM4S)
		case "/aac":
			w.Header().Set("Content-Length", strconv.Itoa(len(aacM4S)))
			_, _ = w.Write(aacM4S)
		case "/flac":
			w.Header().Set("Content-Length", strconv.Itoa(len(flacM4S)))
			_, _ = w.Write(flacM4S)
		default:
			http.NotFound(w, r)
		}
	}), 1)
	base = server.URL
	cfg := mgr.dlSettings
	cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
	cfg.PreferLosslessAudio = false
	cfg.PreferDolbyAudio = false
	mgr.UpdateSettings(cfg)

	task := Task{Kind: "video", TargetID: "BV1aud192k001", CID: 15, Page: 1}
	if err := mgr.executeVideoTask(context.Background(), &task); err != nil {
		t.Fatalf("executeVideoTask: %v", err)
	}
	item, ok, err := lib.GetItem("BV1aud192k001")
	if err != nil || !ok {
		t.Fatalf("GetItem: ok=%v err=%v", ok, err)
	}
	if len(item.Parts) != 1 || item.Parts[0].Audio.Quality != 30280 {
		t.Fatalf("expected 30280 audio under 192k setting, got %+v", item.Parts)
	}
	if !item.Parts[0].Available.HasFlac || !item.Parts[0].Available.HasDolby {
		t.Fatalf("expected Available.HasFlac && HasDolby recorded for transparency, got %+v", item.Parts[0].Available)
	}
	if item.UpgradeAvailable {
		t.Fatalf("AudioQuality=192k must NOT set permanent UpgradeAvailable=true (avail=%+v)", item.Parts[0].Available)
	}
}

func TestBilibiliDynamicStagedUpgradePropagatesStopAndCancelWithoutStampingV4(t *testing.T) {
	t.Parallel()
	smallJPG := buildSynthJPEG(t, 64, 64)
	sum := sha256.Sum256(smallJPG)
	origSHA := hex.EncodeToString(sum[:])

	for _, tc := range []struct {
		name         string
		statusCode   int
		cancelCtx    bool
		wantErrKind  string
		wantCanceled bool
	}{
		{name: "http_412_risk_control", statusCode: http.StatusPreconditionFailed, wantErrKind: bilibili.ErrKindRiskControl},
		{name: "http_429_rate_limited", statusCode: http.StatusTooManyRequests, wantErrKind: bilibili.ErrKindRateLimited},
		{name: "context_canceled", statusCode: http.StatusOK, cancelCtx: true, wantCanceled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var base string
			mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/bfs/dyn/stop.jpg" {
					w.WriteHeader(tc.statusCode)
					return
				}
				http.NotFound(w, r)
			}), 1)
			base = server.URL

			dynID := "9009001"
			itemDir := filepath.Join(lib.CacheDir(), "bilibili", "2009", "dynamics", dynID)
			imgDir := filepath.Join(itemDir, "images")
			if err := os.MkdirAll(imgDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(imgDir, "01.jpg"), smallJPG, 0o600); err != nil {
				t.Fatal(err)
			}
			prev, err := lib.SaveItem(itemDir, library.ItemMetadata{
				Version:              1,
				ID:                   "dynamic:" + dynID,
				Site:                 "bilibili",
				Kind:                 "dynamic",
				Status:               "complete",
				Title:                "stop error guard",
				CacheStandardVersion: 3,
				Author:               library.ItemAuthor{Site: "bilibili", Mid: 2009, UID: "2009", Name: "synth"},
				Media: []library.MediaFile{{
					Role:   "image",
					Path:   "images/01.jpg",
					Bytes:  int64(len(smallJPG)),
					SHA256: origSHA,
					Source: base + "/bfs/dyn/stop.jpg@320w.webp",
				}},
			})
			if err != nil {
				t.Fatal(err)
			}

			dyn := bilibili.DynamicItem{
				ID:        dynID,
				Type:      "DYNAMIC_TYPE_DRAW",
				TypeLabel: "图文动态",
				Text:      "stop error guard",
				Author:    bilibili.AuthorInfo{Mid: 2009, Name: "synth"},
				Images:    []bilibili.DynamicMedia{{URL: base + "/bfs/dyn/stop.jpg"}},
			}
			ctx := context.Background()
			if tc.cancelCtx {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			task := Task{Kind: "dynamic", TargetID: dynID}
			err = mgr.executeBilibiliDynamicStaged(
				ctx, &task, dyn, prev,
				itemDir, filepath.Join(lib.CacheDir(), "bilibili", "2009"), lib.CacheDir(),
				false, "all", nil, nil, ConflictResolveUseRemote, false,
			)
			if err == nil {
				t.Fatal("expected stop/cancel error to propagate instead of swallowing and stamping v4")
			}
			if tc.wantErrKind != "" && !bilibili.IsKind(err, tc.wantErrKind) {
				t.Fatalf("got err=%v, want kind=%q", err, tc.wantErrKind)
			}
			if tc.wantCanceled && !errors.Is(err, context.Canceled) {
				t.Fatalf("got err=%v, want context.Canceled", err)
			}

			got, ok, gErr := lib.GetItem("dynamic:" + dynID)
			if gErr != nil || !ok {
				t.Fatalf("GetItem: ok=%v err=%v", ok, gErr)
			}
			if got.CacheStandardVersion != 3 {
				t.Fatalf("CacheStandardVersion=%d, must remain 3 when upgrade aborted by stop/cancel error", got.CacheStandardVersion)
			}
			if len(got.Media) != 1 || got.Media[0].SHA256 != origSHA {
				t.Fatalf("existing V1 image must remain intact, got %+v", got.Media)
			}
		})
	}
}

func TestBilibiliUpgradeAudioPreferenceToggleAndDegradationProtection(t *testing.T) {
	t.Parallel()
	videoM4S, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	aacM4S, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}
	flacFrag := buildSynthFragmentedAudioM4SWithCodec(t, "fLaC", 24)
	dolbyFrag := buildSynthFragmentedAudioM4SWithCodec(t, "ec-3", 24)

	buildProgressiveSidecar := func(t *testing.T, raw []byte) []byte {
		t.Helper()
		tmpDir := t.TempDir()
		src := filepath.Join(tmpDir, "src.m4s")
		dst := filepath.Join(tmpDir, "dst.m4a")
		if err := os.WriteFile(src, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := DefragmentAudioM4SContext(context.Background(), src, dst); err != nil {
			t.Fatal(err)
		}
		out, err := os.ReadFile(dst)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	flacProg := buildProgressiveSidecar(t, flacFrag)
	dolbyProg := buildProgressiveSidecar(t, dolbyFrag)

	cases := []struct {
		name                string
		bvid                string
		localAudioQuality   int
		localSidecarRel     string
		localSidecarBytes   []byte
		preferLossless      bool
		preferDolby         bool
		remoteAudioID       int
		remoteHasFlac       bool
		remoteHasDolby      bool
		wantDegradedRefused bool
		wantFinalVideoQ     int
		wantFinalAudioQ     int
		wantStdStamped      bool
	}{
		{
			name:                "flac_disabled_allows_1080p_to_4k_and_preserves_flac_sidecar",
			bvid:                "BV1atog000001",
			localAudioQuality:   30251,
			localSidecarRel:     "P01.audio-30251.m4a",
			localSidecarBytes:   flacProg,
			preferLossless:      false,
			preferDolby:         false,
			remoteAudioID:       30280,
			remoteHasFlac:       true,
			remoteHasDolby:      true,
			wantDegradedRefused: false,
			wantFinalVideoQ:     120,
			wantFinalAudioQ:     30251,
			wantStdStamped:      true,
		},
		{
			name:                "dolby_disabled_allows_1080p_to_4k_and_preserves_dolby_sidecar",
			bvid:                "BV1atog000002",
			localAudioQuality:   30250,
			localSidecarRel:     "P01.audio-30250.m4a",
			localSidecarBytes:   dolbyProg,
			preferLossless:      false,
			preferDolby:         false,
			remoteAudioID:       30280,
			remoteHasFlac:       false,
			remoteHasDolby:      true,
			wantDegradedRefused: false,
			wantFinalVideoQ:     120,
			wantFinalAudioQ:     30250,
			wantStdStamped:      true,
		},
		{
			name:                "flac_disabled_dolby_enabled_no_dolby_allows_4k",
			bvid:                "BV1atog000003",
			localAudioQuality:   30251,
			localSidecarRel:     "P01.audio-30251.m4a",
			localSidecarBytes:   flacProg,
			preferLossless:      false,
			preferDolby:         true,
			remoteAudioID:       30280,
			remoteHasFlac:       true,
			remoteHasDolby:      false,
			wantDegradedRefused: false,
			wantFinalVideoQ:     120,
			wantFinalAudioQ:     30251,
			wantStdStamped:      true,
		},
		{
			name:                "flac_still_enabled_remote_drops_flac_refused",
			bvid:                "BV1atog000004",
			localAudioQuality:   30251,
			localSidecarRel:     "P01.audio-30251.m4a",
			localSidecarBytes:   flacProg,
			preferLossless:      true,
			preferDolby:         true,
			remoteAudioID:       30280,
			remoteHasFlac:       false,
			remoteHasDolby:      false,
			wantDegradedRefused: true,
			wantFinalVideoQ:     80,
			wantFinalAudioQ:     30251,
			wantStdStamped:      false,
		},
		{
			name:                "dolby_still_enabled_remote_drops_dolby_refused",
			bvid:                "BV1atog000005",
			localAudioQuality:   30250,
			localSidecarRel:     "P01.audio-30250.m4a",
			localSidecarBytes:   dolbyProg,
			preferLossless:      false,
			preferDolby:         true,
			remoteAudioID:       30280,
			remoteHasFlac:       false,
			remoteHasDolby:      false,
			wantDegradedRefused: true,
			wantFinalVideoQ:     80,
			wantFinalAudioQ:     30250,
			wantStdStamped:      false,
		},
		{
			name:                "flac_disabled_remote_degrades_to_64k_still_refused",
			bvid:                "BV1atog000006",
			localAudioQuality:   30251,
			localSidecarRel:     "P01.audio-30251.m4a",
			localSidecarBytes:   flacProg,
			preferLossless:      false,
			preferDolby:         false,
			remoteAudioID:       30216,
			remoteHasFlac:       false,
			remoteHasDolby:      false,
			wantDegradedRefused: true,
			wantFinalVideoQ:     80,
			wantFinalAudioQ:     30251,
			wantStdStamped:      false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var base string
			mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/x/web-interface/wbi/view":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{
							"bvid":  tc.bvid,
							"title": "audio pref toggle test",
							"owner": map[string]any{"mid": 2101, "name": "synth"},
							"pages": []map[string]any{{"cid": 211, "page": 1, "part": "P1", "duration": 1}},
						},
					})
				case "/x/player/wbi/playurl":
					dash := map[string]any{
						"duration": 1,
						"video": []map[string]any{
							{"id": 120, "codecid": 7, "codecs": "avc1", "baseUrl": base + "/video"},
							{"id": 80, "codecid": 7, "codecs": "avc1", "baseUrl": base + "/video"},
						},
						"audio": []map[string]any{
							{"id": tc.remoteAudioID, "codecs": "mp4a.40.2", "baseUrl": base + "/aac"},
						},
					}
					if tc.remoteHasFlac {
						dash["flac"] = map[string]any{"display": true, "audio": map[string]any{"id": 30251, "codecs": "fLaC", "baseUrl": base + "/flac"}}
					}
					if tc.remoteHasDolby {
						dash["dolby"] = map[string]any{"type": 2, "audio": []map[string]any{{"id": 30250, "codecs": "ec-3", "baseUrl": base + "/dolby"}}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{
							"quality":        120,
							"accept_quality": []int{120, 80},
							"dash":           dash,
						},
					})
				case "/x/player/wbi/v2":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{"bvid": tc.bvid, "cid": 211, "view_points": []any{}},
					})
				case "/video":
					w.Header().Set("Content-Length", strconv.Itoa(len(videoM4S)))
					_, _ = w.Write(videoM4S)
				case "/aac":
					w.Header().Set("Content-Length", strconv.Itoa(len(aacM4S)))
					_, _ = w.Write(aacM4S)
				case "/flac":
					w.Header().Set("Content-Length", strconv.Itoa(len(flacFrag)))
					_, _ = w.Write(flacFrag)
				case "/dolby":
					w.Header().Set("Content-Length", strconv.Itoa(len(dolbyFrag)))
					_, _ = w.Write(dolbyFrag)
				default:
					http.NotFound(w, r)
				}
			}), 1)
			base = server.URL
			cfg := mgr.dlSettings
			cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
			cfg.VideoQuality = "best"
			cfg.PreferLosslessAudio = tc.preferLossless
			cfg.PreferDolbyAudio = tc.preferDolby
			mgr.UpdateSettings(cfg)

			itemDir := filepath.Join(lib.CacheDir(), "bilibili", "2101", "videos", tc.bvid)
			if err := os.MkdirAll(itemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			oldMP4Bytes := []byte("ORIGINAL_LOCAL_1080P_MP4_" + tc.bvid)
			oldMP4Sum := sha256.Sum256(oldMP4Bytes)
			if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), oldMP4Bytes, 0o600); err != nil {
				t.Fatal(err)
			}
			sideSum := sha256.Sum256(tc.localSidecarBytes)
			if err := os.WriteFile(filepath.Join(itemDir, tc.localSidecarRel), tc.localSidecarBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			audioName, _ := bilibili.AudioQualityInfo(tc.localAudioQuality)
			if _, err := lib.SaveItem(itemDir, library.ItemMetadata{
				Version:              1,
				ID:                   "video:" + tc.bvid,
				Site:                 "bilibili",
				Kind:                 "video",
				Status:               "complete",
				Title:                "audio pref toggle test",
				CacheStandardVersion: 3,
				Author:               library.ItemAuthor{Site: "bilibili", Mid: 2101, UID: "2101", Name: "synth"},
				Media: []library.MediaFile{
					{Role: "video", Path: "P01.mp4", Bytes: int64(len(oldMP4Bytes)), SHA256: hex.EncodeToString(oldMP4Sum[:])},
					{Role: "audio", Path: tc.localSidecarRel, Bytes: int64(len(tc.localSidecarBytes)), SHA256: hex.EncodeToString(sideSum[:])},
				},
				Parts: []library.VideoPartRecord{{
					CID:             211,
					Page:            1,
					Title:           "P1",
					Duration:        1,
					File:            "P01.mp4",
					DanmakuState:    "skipped",
					SubtitleState:   "skipped",
					ChaptersChecked: true,
					Video:           library.PartVideoInfo{Quality: 80, QualityName: bilibili.QualityName(80)},
					Audio:           library.PartAudioInfo{Quality: tc.localAudioQuality, Name: audioName, SavedAs: tc.localSidecarRel},
				}},
			}); err != nil {
				t.Fatal(err)
			}

			task := Task{Site: "bilibili", Kind: "upgrade", TargetID: tc.bvid}
			err := mgr.executeUpgradeTask(context.Background(), &task)
			if tc.wantDegradedRefused {
				if !errors.Is(err, ErrRemoteDegradedRefused) {
					t.Fatalf("expected ErrRemoteDegradedRefused, got err=%v", err)
				}
				rawAfter, rErr := os.ReadFile(filepath.Join(itemDir, "P01.mp4"))
				if rErr != nil || string(rawAfter) != string(oldMP4Bytes) {
					t.Fatalf("P01.mp4 must stay untouched on refusal, got err=%v len=%d", rErr, len(rawAfter))
				}
			} else {
				if err != nil {
					t.Fatalf("executeUpgradeTask unexpected error: %v", err)
				}
				mp4Sum, iErr := InspectMP4File(filepath.Join(itemDir, "P01.mp4"))
				if iErr != nil || !mp4Sum.MoovBeforeMdat || mp4Sum.TrackCount != 2 {
					t.Fatalf("upgraded P01.mp4 must be valid 2-track progressive MP4: sum=%+v err=%v", mp4Sum, iErr)
				}
			}

			sideAfter, sErr := os.ReadFile(filepath.Join(itemDir, tc.localSidecarRel))
			if sErr != nil || string(sideAfter) != string(tc.localSidecarBytes) {
				t.Fatalf("existing verified sidecar %s must remain intact, err=%v", tc.localSidecarRel, sErr)
			}

			got, ok, gErr := lib.GetItem(tc.bvid)
			if gErr != nil || !ok {
				t.Fatalf("GetItem: ok=%v err=%v", ok, gErr)
			}
			if got.Parts[0].Video.Quality != tc.wantFinalVideoQ || got.Parts[0].Audio.Quality != tc.wantFinalAudioQ {
				t.Fatalf("got part video=%d audio=%d, want video=%d audio=%d", got.Parts[0].Video.Quality, got.Parts[0].Audio.Quality, tc.wantFinalVideoQ, tc.wantFinalAudioQ)
			}
			if tc.wantStdStamped && got.CacheStandardVersion != library.BilibiliVideoStandardVersion {
				t.Fatalf("CacheStandardVersion=%d, want %d", got.CacheStandardVersion, library.BilibiliVideoStandardVersion)
			}
			if !tc.wantStdStamped && got.CacheStandardVersion != 3 {
				t.Fatalf("CacheStandardVersion=%d, want unchanged 3", got.CacheStandardVersion)
			}
		})
	}
}

func TestBilibiliMultiPartUpgradeSkipsDowngradedPartAndUpgradesBetterPart(t *testing.T) {
	t.Parallel()
	videoM4S, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatal(err)
	}
	aacM4S, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name                string
		bvid                string
		p1LocalQ, p1RemoteQ int
		p2LocalQ, p2RemoteQ int
		wantErrDegraded     bool
		wantP1FinalQ        int
		wantP2FinalQ        int
		wantP1Untouched     bool
		wantP2Untouched     bool
	}{
		{
			name:            "p1_downgraded_p2_upgraded",
			bvid:            "BV1mpdg000001",
			p1LocalQ:        120,
			p1RemoteQ:       64,
			p2LocalQ:        80,
			p2RemoteQ:       120,
			wantErrDegraded: false,
			wantP1FinalQ:    120,
			wantP2FinalQ:    120,
			wantP1Untouched: true,
			wantP2Untouched: false,
		},
		{
			name:            "p1_upgraded_p2_downgraded",
			bvid:            "BV1mpdg000002",
			p1LocalQ:        80,
			p1RemoteQ:       120,
			p2LocalQ:        120,
			p2RemoteQ:       64,
			wantErrDegraded: false,
			wantP1FinalQ:    120,
			wantP2FinalQ:    120,
			wantP1Untouched: false,
			wantP2Untouched: true,
		},
		{
			name:            "p1_downgraded_p2_unchanged_still_refused",
			bvid:            "BV1mpdg000003",
			p1LocalQ:        120,
			p1RemoteQ:       64,
			p2LocalQ:        80,
			p2RemoteQ:       80,
			wantErrDegraded: true,
			wantP1FinalQ:    120,
			wantP2FinalQ:    80,
			wantP1Untouched: true,
			wantP2Untouched: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var base string
			mgr, lib, server := setupDownloadEnv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/x/web-interface/wbi/view":
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{
							"bvid":  tc.bvid,
							"title": "multi-part partial downgrade",
							"owner": map[string]any{"mid": 2102, "name": "synth"},
							"pages": []map[string]any{
								{"cid": 301, "page": 1, "part": "P1", "duration": 1},
								{"cid": 302, "page": 2, "part": "P2", "duration": 1},
							},
						},
					})
				case "/x/player/wbi/playurl":
					cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
					qn := tc.p1RemoteQ
					if cid == 302 {
						qn = tc.p2RemoteQ
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{
							"quality":        qn,
							"accept_quality": []int{120, 80, 64},
							"dash": map[string]any{
								"duration": 1,
								"video":    []map[string]any{{"id": qn, "codecid": 7, "codecs": "avc1", "baseUrl": base + "/video"}},
								"audio":    []map[string]any{{"id": 30280, "codecs": "mp4a.40.2", "baseUrl": base + "/aac"}},
							},
						},
					})
				case "/x/player/wbi/v2":
					cid, _ := strconv.ParseInt(r.URL.Query().Get("cid"), 10, 64)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"code": 0,
						"data": map[string]any{"bvid": tc.bvid, "cid": cid, "view_points": []any{}},
					})
				case "/video":
					w.Header().Set("Content-Length", strconv.Itoa(len(videoM4S)))
					_, _ = w.Write(videoM4S)
				case "/aac":
					w.Header().Set("Content-Length", strconv.Itoa(len(aacM4S)))
					_, _ = w.Write(aacM4S)
				default:
					http.NotFound(w, r)
				}
			}), 1)
			base = server.URL
			cfg := mgr.dlSettings
			cfg.SaveCover, cfg.SaveDanmaku, cfg.SaveSubtitles = false, false, false
			cfg.VideoQuality = "best"
			cfg.PreferLosslessAudio = false
			cfg.PreferDolbyAudio = false
			mgr.UpdateSettings(cfg)

			itemDir := filepath.Join(lib.CacheDir(), "bilibili", "2102", "videos", tc.bvid)
			if err := os.MkdirAll(itemDir, 0o700); err != nil {
				t.Fatal(err)
			}
			p1Orig := []byte("LOCAL_P1_BYTES_" + tc.bvid)
			p2Orig := []byte("LOCAL_P2_BYTES_" + tc.bvid)
			p1Sum := sha256.Sum256(p1Orig)
			p2Sum := sha256.Sum256(p2Orig)
			if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), p1Orig, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(itemDir, "P02.mp4"), p2Orig, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := lib.SaveItem(itemDir, library.ItemMetadata{
				Version:              1,
				ID:                   "video:" + tc.bvid,
				Site:                 "bilibili",
				Kind:                 "video",
				Status:               "complete",
				Title:                "multi-part partial downgrade",
				CacheStandardVersion: 3,
				RemotePartCount:      2,
				ExpectedPages:        []int{1, 2},
				Author:               library.ItemAuthor{Site: "bilibili", Mid: 2102, UID: "2102", Name: "synth"},
				Media: []library.MediaFile{
					{Role: "video", Path: "P01.mp4", Bytes: int64(len(p1Orig)), SHA256: hex.EncodeToString(p1Sum[:])},
					{Role: "video", Path: "P02.mp4", Bytes: int64(len(p2Orig)), SHA256: hex.EncodeToString(p2Sum[:])},
				},
				Parts: []library.VideoPartRecord{
					{
						CID: 301, Page: 1, Title: "P1", Duration: 1, File: "P01.mp4",
						DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
						Video:     library.PartVideoInfo{Quality: tc.p1LocalQ, QualityName: bilibili.QualityName(tc.p1LocalQ)},
						Audio:     library.PartAudioInfo{Quality: 30280, Name: "192K 高音质", SavedAs: "P01.mp4"},
						Available: library.PartAvailableInfo{BestVideo: tc.p1LocalQ, BestAudio: 30280},
					},
					{
						CID: 302, Page: 2, Title: "P2", Duration: 1, File: "P02.mp4",
						DanmakuState: "skipped", SubtitleState: "skipped", ChaptersChecked: true,
						Video:     library.PartVideoInfo{Quality: tc.p2LocalQ, QualityName: bilibili.QualityName(tc.p2LocalQ)},
						Audio:     library.PartAudioInfo{Quality: 30280, Name: "192K 高音质", SavedAs: "P02.mp4"},
						Available: library.PartAvailableInfo{BestVideo: tc.p2LocalQ, BestAudio: 30280},
					},
				},
			}); err != nil {
				t.Fatal(err)
			}

			task := Task{Site: "bilibili", Kind: "upgrade", TargetID: tc.bvid}
			err := mgr.executeUpgradeTask(context.Background(), &task)
			if tc.wantErrDegraded {
				if !errors.Is(err, ErrRemoteDegradedRefused) {
					t.Fatalf("expected ErrRemoteDegradedRefused when no part upgraded, got err=%v", err)
				}
			} else if err != nil {
				t.Fatalf("executeUpgradeTask unexpected error: %v", err)
			}

			p1After, err := os.ReadFile(filepath.Join(itemDir, "P01.mp4"))
			if err != nil {
				t.Fatal(err)
			}
			p2After, err := os.ReadFile(filepath.Join(itemDir, "P02.mp4"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantP1Untouched {
				if string(p1After) != string(p1Orig) {
					t.Fatal("downgraded P1 media file was modified")
				}
			} else {
				if mp4Sum, iErr := InspectMP4File(filepath.Join(itemDir, "P01.mp4")); iErr != nil || !mp4Sum.MoovBeforeMdat || mp4Sum.TrackCount != 2 {
					t.Fatalf("upgraded P1 MP4 invalid: sum=%+v err=%v", mp4Sum, iErr)
				}
			}
			if tc.wantP2Untouched {
				if string(p2After) != string(p2Orig) {
					t.Fatal("downgraded P2 media file was modified")
				}
			} else {
				if mp4Sum, iErr := InspectMP4File(filepath.Join(itemDir, "P02.mp4")); iErr != nil || !mp4Sum.MoovBeforeMdat || mp4Sum.TrackCount != 2 {
					t.Fatalf("upgraded P2 MP4 invalid: sum=%+v err=%v", mp4Sum, iErr)
				}
			}

			got, ok, gErr := lib.GetItem(tc.bvid)
			if gErr != nil || !ok {
				t.Fatalf("GetItem: ok=%v err=%v", ok, gErr)
			}
			if len(got.Parts) != 2 || got.Parts[0].Video.Quality != tc.wantP1FinalQ || got.Parts[1].Video.Quality != tc.wantP2FinalQ {
				t.Fatalf("unexpected part qualities: P1=%d P2=%d (want P1=%d P2=%d)", got.Parts[0].Video.Quality, got.Parts[1].Video.Quality, tc.wantP1FinalQ, tc.wantP2FinalQ)
			}
			if got.CacheStandardVersion != 3 {
				t.Fatalf("CacheStandardVersion=%d, must NOT falsely stamp v4 when any part was downgraded", got.CacheStandardVersion)
			}
		})
	}
}
