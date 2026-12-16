package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

var patternedSynthJPEGCache sync.Map

func buildPatternedSynthJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	key := [2]int{w, h}
	if cached, ok := patternedSynthJPEGCache.Load(key); ok {
		return bytes.Clone(cached.([]byte))
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x*7 + y*3) & 0xFF),
				G: uint8((x*5 + y*11) & 0xFF),
				B: uint8((x*13 + y*17) & 0xFF),
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := buf.Bytes()
	patternedSynthJPEGCache.Store(key, bytes.Clone(raw))
	return raw
}

// buildSynthVP8LWebP constructs a minimal valid lossless WebP (VP8L) whose header
// encodes exact pixel dimensions (w x h) readable by golang.org/x/image/webp.DecodeConfig
// and passes site.ValidateExistingImageFile magic-byte checks.
func buildSynthVP8LWebP(w, h int) []byte {
	// VP8L bitstream header: 0x2f + 4-byte packed (width-1, height-1, alpha=0, version=0) + padding.
	packed := uint32((w-1)&0x3FFF) | (uint32((h-1)&0x3FFF) << 14)
	vp8l := make([]byte, 12)
	vp8l[0] = 0x2f
	binary.LittleEndian.PutUint32(vp8l[1:5], packed)
	var buf bytes.Buffer
	buf.WriteString("RIFF")
	var sz [4]byte
	binary.LittleEndian.PutUint32(sz[:], uint32(4+8+len(vp8l)))
	buf.Write(sz[:])
	buf.WriteString("WEBP")
	buf.WriteString("VP8L")
	binary.LittleEndian.PutUint32(sz[:], uint32(len(vp8l)))
	buf.Write(sz[:])
	buf.Write(vp8l)
	return buf.Bytes()
}

func TestDouyinNoteWebPToJPEGUpgradeAtomicCleanupAndDowngradeFallback(t *testing.T) {
	t.Parallel()
	webp32 := buildSynthVP8LWebP(32, 32)
	jpeg32 := buildSynthJPEG(t, 32, 32)
	jpeg16 := buildSynthJPEG(t, 16, 16) // lower resolution than local 32x32 WebP -> must be rejected!

	var jpegMode atomic.Int32 // 0 = serve 32x32 JPEG, 1 = serve downgraded 16x16 JPEG, 2 = HTTP 500
	mux := http.NewServeMux()
	mux.HandleFunc("/img/page1.jpeg", func(w http.ResponseWriter, r *http.Request) {
		switch jpegMode.Load() {
		case 1:
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpeg16)
		case 2:
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(jpeg32)
		}
	})
	mux.HandleFunc("/img/cover.jpeg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(jpeg32)
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_WEBP_UPG01"
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)

	seedV3WebPNote := func(awemeID string) string {
		t.Helper()
		itemDir := filepath.Join(libStore.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)
		if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		imgRel := "images/01.webp"
		covRel := "cover.webp"
		if err := os.WriteFile(filepath.Join(itemDir, filepath.FromSlash(imgRel)), webp32, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, covRel), webp32, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(webp32)
		shaHex := hex.EncodeToString(sum[:])
		meta := library.ItemMetadata{
			Version:              1,
			ID:                   "dynamic:" + awemeID,
			Site:                 "douyin",
			Kind:                 "dynamic",
			Status:               "complete",
			Title:                "历史WebP图文",
			Desc:                 "历史WebP图文",
			URL:                  "https://www.douyin.com/note/" + awemeID,
			PubTs:                1763000100,
			CacheStandardVersion: 3, // older v3 baseline
			Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
			AssetIDs:             []string{"tos_synth_p1"},
			Media: []library.MediaFile{
				{Role: "cover", Path: covRel, Bytes: int64(len(webp32)), SHA256: shaHex, Width: 32, Height: 32},
				{Role: "image", Path: imgRel, Bytes: int64(len(webp32)), SHA256: shaHex, Width: 32, Height: 32},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "tos_synth_p1", Image: imgRel, Width: 32, Height: 32},
			},
		}
		if _, err := libStore.SaveItem(itemDir, meta); err != nil {
			t.Fatal(err)
		}
		return itemDir
	}

	makePlan := func(awemeID string) WorkDownloadPlan {
		return WorkDownloadPlan{
			Site:         site.Douyin,
			Kind:         "dynamic",
			TargetID:     awemeID,
			Title:        "历史WebP图文",
			Desc:         "历史WebP图文",
			CanonicalURL: "https://www.douyin.com/note/" + awemeID,
			PubTs:        1763000100,
			AuthorUID:    secUID,
			AuthorName:   "合成作者",
			CoverURLs:    []string{srv.URL + "/img/cover.jpeg"},
			AssetIDs:     []string{"tos_synth_p1"},
			Pages: []PlannedNotePage{
				{
					Index:     1,
					Kind:      "image",
					MediaID:   "tos_synth_p1",
					Width:     32,
					Height:    32,
					ImageURLs: []string{srv.URL + "/img/page1.jpeg"},
				},
			},
			Transport: transport,
		}
	}

	// 1. Clean .webp -> .jpg upgrade with atomic cleanup of old .webp files and zero conflicts.
	jpegMode.Store(0)
	dir1 := seedV3WebPNote("7620000000000000001")
	p1 := makePlan("7620000000000000001")
	tk1, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: p1.TargetID, Plan: &p1})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork upgrade: %v", err)
	}
	waitForTaskStatus(t, mgr, tk1.TaskID, "completed", 8*time.Second)

	got1, ok, err := libStore.GetItem("douyin:dynamic:7620000000000000001")
	if err != nil || !ok {
		t.Fatalf("GetItem after upgrade: ok=%v err=%v", ok, err)
	}
	if got1.CacheStandardVersion != library.DouyinCacheStandardVersion {
		t.Fatalf("CacheStandardVersion = %d, want %d", got1.CacheStandardVersion, library.DouyinCacheStandardVersion)
	}
	if len(got1.NotePages) != 1 || got1.NotePages[0].Image != "images/01.jpg" {
		t.Fatalf("expected upgraded NotePages[0].Image = images/01.jpg, got %+v", got1.NotePages)
	}
	if _, statErr := os.Stat(filepath.Join(dir1, "images", "01.webp")); !os.IsNotExist(statErr) {
		t.Fatalf("expected old images/01.webp to be atomically cleaned up, statErr=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir1, "cover.webp")); !os.IsNotExist(statErr) {
		t.Fatalf("expected old cover.webp to be atomically cleaned up, statErr=%v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir1, "images", "01.jpg")); statErr != nil {
		t.Fatalf("expected upgraded images/01.jpg on disk: %v", statErr)
	}
	if _, statErr := os.Stat(filepath.Join(dir1, "cover.jpg")); statErr != nil {
		t.Fatalf("expected upgraded cover.jpg on disk: %v", statErr)
	}

	// 2. Downgraded remote JPEG (16x16 < local 32x32 WebP) -> must reject downgrade and retain local .webp!
	jpegMode.Store(1)
	dir2 := seedV3WebPNote("7620000000000000002")
	p2 := makePlan("7620000000000000002")
	tk2, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: p2.TargetID, Plan: &p2})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork downgrade guard: %v", err)
	}
	waitForTaskStatus(t, mgr, tk2.TaskID, "completed", 8*time.Second)

	got2, ok, err := libStore.GetItem("douyin:dynamic:7620000000000000002")
	if err != nil || !ok {
		t.Fatalf("GetItem after downgrade rejection: ok=%v err=%v", ok, err)
	}
	if len(got2.NotePages) != 1 || got2.NotePages[0].Image != "images/01.webp" {
		t.Fatalf("expected local images/01.webp preserved when remote JPEG downgraded resolution, got %+v", got2.NotePages)
	}
	if raw, rErr := os.ReadFile(filepath.Join(dir2, "images", "01.webp")); rErr != nil || !bytes.Equal(raw, webp32) {
		t.Fatalf("local 32x32 webp bytes altered on downgrade fallback: err=%v len=%d", rErr, len(raw))
	}

	// 3. Remote JPEG HTTP 500 error -> falls back cleanly to verified local .webp!
	jpegMode.Store(2)
	dir3 := seedV3WebPNote("7620000000000000003")
	p3 := makePlan("7620000000000000003")
	tk3, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: p3.TargetID, Plan: &p3})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork 500 fallback: %v", err)
	}
	waitForTaskStatus(t, mgr, tk3.TaskID, "completed", 15*time.Second)

	got3, ok, err := libStore.GetItem("douyin:dynamic:7620000000000000003")
	if err != nil || !ok || len(got3.NotePages) != 1 || got3.NotePages[0].Image != "images/01.webp" {
		t.Fatalf("expected local images/01.webp preserved on HTTP 500 fallback, got %+v (err=%v)", got3.NotePages, err)
	}
	if raw, rErr := os.ReadFile(filepath.Join(dir3, "images", "01.webp")); rErr != nil || !bytes.Equal(raw, webp32) {
		t.Fatalf("local webp corrupted on error fallback: err=%v", rErr)
	}
}

func TestDouyinOriginalRegressionGuardAndLivePhotoQuickTimeRepackage(t *testing.T) {
	t.Parallel()
	smallMP4 := buildProgressiveWithoutElst(t, true, false, 0)
	bigMP4 := buildProgressiveWithoutElst(t, true, false, 65536)
	qtMOV, _ := buildSyntheticQuickTimeLivePhotoMov(t, true, true)
	stillJPEG := buildSynthJPEG(t, 64, 64)

	var fallbackHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/orig/regressed-size.mp4", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, smallMP4, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/orig/regressed-res.mp4", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, bigMP4, "video/mp4", 0, nil) // 640x360 vs planned 1080x1920!
	})
	mux.HandleFunc("/cdn/best-bitrate.mp4", func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		serveRangeBytes(w, r, bigMP4, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/img/still.jpeg", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(stillJPEG)
	})
	mux.HandleFunc("/live/motion.mov", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, qtMOV, "video/quicktime", 0, nil)
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_ORIG_LP01"
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)

	// 1. Same resolution (640x360) but OriginalURLs returns smaller byte size than bit_rate[] ExpectedSize ->
	//    rejects regressed original, falls back to VideoURLs, and marks OriginalState="unavailable".
	planSizeReg := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "video",
		TargetID:     "7620000000000000101",
		Title:        "原画体积退化防护",
		DurationSec:  2,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		MediaID:      "v_reg_size",
		OriginalURLs: []string{srv.URL + "/orig/regressed-size.mp4"},
		VideoURLs:    []string{srv.URL + "/cdn/best-bitrate.mp4"},
		VideoGear:    "normal_1080_0",
		QualityName:  "1080P",
		Codec:        "avc",
		Width:        640,
		Height:       360,
		ExpectedSize: int64(len(bigMP4)),
		Transport:    transport,
	}
	tk1, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: planSizeReg.TargetID, Plan: &planSizeReg})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork size regression: %v", err)
	}
	waitForTaskStatus(t, mgr, tk1.TaskID, "completed", 8*time.Second)

	got1, ok, err := libStore.GetItem("douyin:video:" + planSizeReg.TargetID)
	if err != nil || !ok || got1.DouyinVideo == nil {
		t.Fatalf("GetItem size regression: ok=%v err=%v", ok, err)
	}
	if got1.DouyinVideo.Gear != "normal_1080_0" || got1.DouyinVideo.OriginalState != "unavailable" {
		t.Fatalf("expected fallback to normal_1080_0 + OriginalState=unavailable, got %+v", got1.DouyinVideo)
	}
	if fallbackHits.Load() < 1 {
		t.Fatal("expected fallback VideoURLs to be downloaded after original size regression")
	}

	// 2. Smaller resolution (640x360 original vs 1080x1920 bit_rate[]) -> rejects regressed original!
	beforeHits := fallbackHits.Load()
	planResReg := planSizeReg
	planResReg.TargetID = "7620000000000000102"
	planResReg.MediaID = "v_reg_res"
	planResReg.OriginalURLs = []string{srv.URL + "/orig/regressed-res.mp4"}
	planResReg.Width = 1080
	planResReg.Height = 1920
	planResReg.ExpectedSize = 0
	tk2, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: planResReg.TargetID, Plan: &planResReg})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork res regression: %v", err)
	}
	waitForTaskStatus(t, mgr, tk2.TaskID, "completed", 8*time.Second)

	got2, ok, err := libStore.GetItem("douyin:video:" + planResReg.TargetID)
	if err != nil || !ok || got2.DouyinVideo == nil {
		t.Fatalf("GetItem res regression: ok=%v err=%v", ok, err)
	}
	if got2.DouyinVideo.Gear != "normal_1080_0" || got2.DouyinVideo.OriginalState != "unavailable" || fallbackHits.Load() <= beforeHits {
		t.Fatalf("expected resolution regression fallback, got video=%+v hits=%d->%d", got2.DouyinVideo, beforeHits, fallbackHits.Load())
	}

	// 3. Live Photo with QuickTime .mov motion clip -> EnsureLivePhotoMP4Context losslessly repackages
	//    to standard ISO BMFF MP4 AND populates NotePageRecord.VideoInfo; then FPS upgrade replaces motion clip!
	noteID := "7620000000000000103"
	planLP := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "dynamic",
		TargetID:     noteID,
		Title:        "实况QuickTime改封装测试",
		Desc:         "实况QuickTime改封装测试",
		CanonicalURL: "https://www.douyin.com/note/" + noteID,
		PubTs:        1763000500,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		AssetIDs:     []string{"lp_media_01"},
		Pages: []PlannedNotePage{
			{
				Index:       1,
				Kind:        "live_photo",
				MediaID:     "lp_media_01",
				Width:       64,
				Height:      64,
				VideoWidth:  640,
				VideoHeight: 360,
				DurationSec: 2,
				ImageURLs:   []string{srv.URL + "/img/still.jpeg"},
				VideoURLs:   []string{srv.URL + "/live/motion.mov"},
				Gear:        "normal_720_0",
				QualityName: "720P",
				Codec:       "avc",
				FPS:         30,
				Bitrate:     1500000,
			},
		},
		Transport: transport,
	}
	tk3, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: noteID, Plan: &planLP})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork live_photo: %v", err)
	}
	waitForTaskStatus(t, mgr, tk3.TaskID, "completed", 8*time.Second)

	gotLP, ok, err := libStore.GetItem("douyin:dynamic:" + noteID)
	if err != nil || !ok || len(gotLP.NotePages) != 1 {
		t.Fatalf("GetItem live_photo: ok=%v err=%v pages=%+v", ok, err, gotLP.NotePages)
	}
	lpRec := gotLP.NotePages[0]
	if lpRec.Motion != "images/01_live.mp4" || lpRec.VideoInfo == nil || lpRec.VideoInfo.FPS != 30 || lpRec.VideoInfo.Bitrate != 1500000 {
		t.Fatalf("expected LivePhoto NotePageRecord.VideoInfo populated, got %+v (videoInfo=%+v)", lpRec, lpRec.VideoInfo)
	}
	// Verify the saved motion clip was repackaged from ftyp="qt  " to standard ISO BMFF MP4 (mp42/isom).
	motionFull := filepath.Join(gotLP.ItemDir, filepath.FromSlash(lpRec.Motion))
	f, err := os.Open(motionFull)
	if err != nil {
		t.Fatalf("open motion clip: %v", err)
	}
	parsed, err := mp4.DecodeFile(f, mp4.WithDecodeMode(mp4.DecModeLazyMdat))
	_ = f.Close()
	if err != nil || parsed == nil || parsed.Ftyp == nil || strings.TrimSpace(parsed.Ftyp.MajorBrand()) == "qt" {
		t.Fatalf("expected repackaged ISO MP4 ftyp (not qt), got err=%v ftyp=%+v", err, parsed)
	}

	// Now upgrade the LivePhoto motion clip via higher FPS (30 -> 60) using unified notePageVideoNeedsUpgrade!
	planLPUpgrade := planLP
	planLPUpgrade.Pages = []PlannedNotePage{planLP.Pages[0]}
	planLPUpgrade.Pages[0].FPS = 60
	planLPUpgrade.Pages[0].Bitrate = 2500000
	planLPUpgrade.Pages[0].VideoURLs = []string{srv.URL + "/cdn/best-bitrate.mp4"}
	tk4, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: noteID, Plan: &planLPUpgrade})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork live_photo upgrade: %v", err)
	}
	waitForTaskStatus(t, mgr, tk4.TaskID, "completed", 8*time.Second)

	gotLP2, ok, err := libStore.GetItem("douyin:dynamic:" + noteID)
	if err != nil || !ok || len(gotLP2.NotePages) != 1 || gotLP2.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem after live_photo upgrade: ok=%v err=%v", ok, err)
	}
	if gotLP2.NotePages[0].VideoInfo.FPS != 60 || gotLP2.NotePages[0].VideoInfo.Bitrate != 2500000 {
		t.Fatalf("expected LivePhoto motion upgraded to 60fps/2.5Mbps, got %+v", gotLP2.NotePages[0].VideoInfo)
	}
}

func TestDouyinLivePhotoDimensionSeparationOriginalGuardAndDegradeCheck(t *testing.T) {
	t.Parallel()
	// Still photo 1024x768 > motion 640x360 (same asymmetry as real 3024x4032 still + 1080x1440 motion),
	// and smaller still 160x120 < motion 640x360 (same asymmetry as 720x960 still + 1080x1440 motion).
	largeStill := buildPatternedSynthJPEG(t, 1024, 768)
	smallStill := buildPatternedSynthJPEG(t, 160, 120)
	origMotion := buildProgressiveWithoutElst(t, true, false, 32768) // 640x360 MP4

	var origHits, fallbackHits atomic.Int32
	var origBytesServed atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("/img/still_large.jpeg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, largeStill, "image/jpeg", 0, nil)
	})
	mux.HandleFunc("/img/still_small.jpeg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, smallStill, "image/jpeg", 0, nil)
	})
	mux.HandleFunc("/orig/lp_motion.mp4", func(w http.ResponseWriter, r *http.Request) {
		origHits.Add(1)
		cw := &countingResponseWriter{ResponseWriter: w, count: &origBytesServed}
		serveRangeBytes(cw, r, origMotion, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/cdn/lp_motion_fallback.mp4", func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		serveRangeBytes(w, r, origMotion, "video/mp4", 0, nil)
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_LP_DIMS01"
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)

	// 1. Larger still (1024x768) + smaller motion (640x360):
	//    OriginalURLs (640x360) must PASS regression guard (comparing against VideoWidth/VideoHeight,
	//    NOT still Width/Height), and second re-cache must reuse local motion with 0 extra fetches.
	idLarge := "7620000000000000201"
	planLarge := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "dynamic",
		TargetID:     idLarge,
		Title:        "高像素静帧实况原画测试",
		Desc:         "高像素静帧实况原画测试",
		CanonicalURL: "https://www.douyin.com/note/" + idLarge,
		PubTs:        1763000600,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		AssetIDs:     []string{"lp_large_still:lp_motion_1"},
		Pages: []PlannedNotePage{
			{
				Index:        1,
				Kind:         "live_photo",
				MediaID:      "lp_large_still:lp_motion_1",
				Width:        1024,
				Height:       768,
				VideoWidth:   640,
				VideoHeight:  360,
				DurationSec:  2,
				ImageURLs:    []string{srv.URL + "/img/still_large.jpeg"},
				OriginalURLs: []string{srv.URL + "/orig/lp_motion.mp4"},
				VideoURLs:    []string{srv.URL + "/cdn/lp_motion_fallback.mp4"},
				Gear:         "normal_720_0",
				QualityName:  "720P",
				Codec:        "avc",
				FPS:          30,
				Bitrate:      1000000,
				ExpectedSize: int64(len(origMotion) - 1024),
			},
		},
		Transport: transport,
	}
	tk1, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idLarge, Plan: &planLarge})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork large-still LivePhoto: %v", err)
	}
	waitForTaskStatus(t, mgr, tk1.TaskID, "completed", 8*time.Second)

	got1, ok, err := libStore.GetItem("douyin:dynamic:" + idLarge)
	if err != nil || !ok || len(got1.NotePages) != 1 || got1.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem large-still LivePhoto: ok=%v err=%v pages=%+v", ok, err, got1.NotePages)
	}
	vi1 := got1.NotePages[0].VideoInfo
	if vi1.Gear != douyinOriginalGear || vi1.OriginalState != "" || vi1.Width != 640 || vi1.Height != 360 {
		t.Fatalf("expected original 640x360 motion accepted without false regression, got %+v", vi1)
	}
	if got1.NotePages[0].Width != 1024 || got1.NotePages[0].Height != 768 {
		t.Fatalf("expected NotePageRecord still dims 1024x768 preserved, got %dx%d", got1.NotePages[0].Width, got1.NotePages[0].Height)
	}
	// origMotion is >64 KiB, so 64 KiB Range pre-probe + remainder Range chunk = 2 requests with zero duplicate bytes.
	firstOrigHits := origHits.Load()
	if firstOrigHits != 2 || fallbackHits.Load() != 0 || origBytesServed.Load() != int64(len(origMotion)) {
		t.Fatalf("expected 2 original Range fetches (pre-probe + remainder, exact %d bytes) and 0 fallback fetches, got orig=%d bytes=%d fallback=%d", len(origMotion), firstOrigHits, origBytesServed.Load(), fallbackHits.Load())
	}

	// Re-cache exact same LivePhoto -> must reuse local motion with ZERO extra fetches (no re-download loop).
	planLarge2 := planLarge
	tk2, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idLarge, Plan: &planLarge2})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork large-still LivePhoto re-cache: %v", err)
	}
	waitForTaskStatus(t, mgr, tk2.TaskID, "completed", 8*time.Second)
	if origHits.Load() != firstOrigHits || fallbackHits.Load() != 0 {
		t.Fatalf("expected local motion reused on re-cache without loop, got orig=%d (want %d) fallback=%d", origHits.Load(), firstOrigHits, fallbackHits.Load())
	}

	// 2. Smaller still (160x120) + larger motion (640x360):
	//    Re-cache must NOT falsely trigger ErrRemoteDegradedRefused in checkWorkPlanDegradedVsLocal!
	idSmall := "7620000000000000202"
	planSmall := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "dynamic",
		TargetID:     idSmall,
		Title:        "小静帧大动态实况防误拒测试",
		Desc:         "小静帧大动态实况防误拒测试",
		CanonicalURL: "https://www.douyin.com/note/" + idSmall,
		PubTs:        1763000700,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		AssetIDs:     []string{"lp_small_still:lp_motion_2"},
		Pages: []PlannedNotePage{
			{
				Index:       1,
				Kind:        "live_photo",
				MediaID:     "lp_small_still:lp_motion_2",
				Width:       160,
				Height:      120,
				VideoWidth:  640,
				VideoHeight: 360,
				DurationSec: 2,
				ImageURLs:   []string{srv.URL + "/img/still_small.jpeg"},
				VideoURLs:   []string{srv.URL + "/cdn/lp_motion_fallback.mp4"},
				Gear:        "normal_720_0",
				QualityName: "720P",
				Codec:       "avc",
				FPS:         30,
				Bitrate:     1200000,
			},
		},
		Transport: transport,
	}
	tk3, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idSmall, Plan: &planSmall})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork small-still LivePhoto: %v", err)
	}
	waitForTaskStatus(t, mgr, tk3.TaskID, "completed", 8*time.Second)

	gotSmall, ok, err := libStore.GetItem("douyin:dynamic:" + idSmall)
	if err != nil || !ok || len(gotSmall.NotePages) != 1 || gotSmall.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem small-still LivePhoto: ok=%v err=%v", ok, err)
	}
	if err := checkWorkPlanDegradedVsLocal(gotSmall, planSmall); err != nil {
		t.Fatalf("small-still LivePhoto falsely refused as degraded: %v", err)
	}
	planSmall2 := planSmall
	tk4, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idSmall, Plan: &planSmall2})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork small-still LivePhoto re-cache: %v", err)
	}
	waitForTaskStatus(t, mgr, tk4.TaskID, "completed", 8*time.Second)
}

func TestDouyinLivePhotoLyingAPIDimsWebPToJPEGUpgradeAndDowngradeGuard(t *testing.T) {
	t.Parallel()
	// Emulate Douyin Live Photo where API reports 1:2 preview/video dims (64x112, analogous to 1080x1920)
	// while the real CDN still image on disk is 128x224 (analogous to 2160x3840).
	hiResWebP := buildSynthVP8LWebP(128, 224)
	hiResJPEG := buildPatternedSynthJPEG(t, 128, 224)
	lowResJPEG := buildPatternedSynthJPEG(t, 64, 112)
	motionMP4 := buildProgressiveWithoutElst(t, true, false, 16384)

	var p1Hits, p2Hits, motionHits atomic.Int32
	var p2ServeDowngraded atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("/img/p1~tplv-dy-aweme-images:q75.jpeg", func(w http.ResponseWriter, r *http.Request) {
		p1Hits.Add(1)
		serveRangeBytes(w, r, hiResJPEG, "image/jpeg", 0, nil)
	})
	mux.HandleFunc("/img/p2~tplv-dy-aweme-images:q75.jpeg", func(w http.ResponseWriter, r *http.Request) {
		p2Hits.Add(1)
		if p2ServeDowngraded.Load() {
			serveRangeBytes(w, r, lowResJPEG, "image/jpeg", 0, nil)
			return
		}
		serveRangeBytes(w, r, hiResJPEG, "image/jpeg", 0, nil)
	})
	mux.HandleFunc("/live/motion.mp4", func(w http.ResponseWriter, r *http.Request) {
		motionHits.Add(1)
		serveRangeBytes(w, r, motionMP4, "video/mp4", 0, nil)
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_LP_LYING01"
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)

	seedV4LivePhoto := func(awemeID string) string {
		t.Helper()
		itemDir := filepath.Join(libStore.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", awemeID)
		if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		p1Rel := "images/01.jpg"
		p2Rel := "images/02.webp"
		m1Rel := "images/01_live.mp4"
		m2Rel := "images/02_live.mp4"
		for rel, data := range map[string][]byte{
			p1Rel: hiResJPEG,
			p2Rel: hiResWebP,
			m1Rel: motionMP4,
			m2Rel: motionMP4,
		} {
			if err := os.WriteFile(filepath.Join(itemDir, filepath.FromSlash(rel)), data, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		sumHex := func(b []byte) string {
			s := sha256.Sum256(b)
			return hex.EncodeToString(s[:])
		}
		meta := library.ItemMetadata{
			Version:              1,
			ID:                   "dynamic:" + awemeID,
			Site:                 "douyin",
			Kind:                 "dynamic",
			Status:               "complete",
			Title:                "实况虚报低尺寸测试",
			Desc:                 "实况虚报低尺寸测试",
			URL:                  "https://www.douyin.com/note/" + awemeID,
			PubTs:                1763000900,
			CacheStandardVersion: 4, // stuck at v4
			Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
			AssetIDs:             []string{"lp_p1:m1", "lp_p2:m2"},
			Media: []library.MediaFile{
				// Stale lying API dimensions (64x112) in manifest while actual files on disk are 128x224!
				{Role: "image", Path: p1Rel, Bytes: int64(len(hiResJPEG)), SHA256: sumHex(hiResJPEG), Width: 64, Height: 112, Motion: m1Rel},
				{Role: "motion", Path: m1Rel, Bytes: int64(len(motionMP4)), SHA256: sumHex(motionMP4), Width: 640, Height: 360, Duration: 2},
				{Role: "image", Path: p2Rel, Bytes: int64(len(hiResWebP)), SHA256: sumHex(hiResWebP), Width: 64, Height: 112, Motion: m2Rel},
				{Role: "motion", Path: m2Rel, Bytes: int64(len(motionMP4)), SHA256: sumHex(motionMP4), Width: 640, Height: 360, Duration: 2},
			},
			NotePages: []library.NotePageRecord{
				{
					Index: 1, Kind: "motion", MediaID: "lp_p1:m1", Image: p1Rel, Motion: m1Rel, Width: 64, Height: 112, Duration: 2,
					VideoInfo: &library.DouyinVideoInfo{MediaID: "lp_p1:m1", File: m1Rel, Gear: "normal_720_0", Width: 640, Height: 360, FPS: 30, Bitrate: 1200000, OriginalState: "unavailable"},
				},
				{
					Index: 2, Kind: "motion", MediaID: "lp_p2:m2", Image: p2Rel, Motion: m2Rel, Width: 64, Height: 112, Duration: 2,
					VideoInfo: &library.DouyinVideoInfo{MediaID: "lp_p2:m2", File: m2Rel, Gear: "normal_720_0", Width: 640, Height: 360, FPS: 30, Bitrate: 1200000, OriginalState: "unavailable"},
				},
			},
		}
		if _, err := libStore.SaveItem(itemDir, meta); err != nil {
			t.Fatal(err)
		}
		return itemDir
	}

	makeLyingPlan := func(awemeID string) WorkDownloadPlan {
		return WorkDownloadPlan{
			Site:         site.Douyin,
			Kind:         "dynamic",
			TargetID:     awemeID,
			Title:        "实况虚报低尺寸测试",
			Desc:         "实况虚报低尺寸测试",
			CanonicalURL: "https://www.douyin.com/note/" + awemeID,
			PubTs:        1763000900,
			AuthorUID:    secUID,
			AuthorName:   "合成作者",
			AssetIDs:     []string{"lp_p1:m1", "lp_p2:m2"},
			Pages: []PlannedNotePage{
				{
					Index: 1, Kind: "live_photo", MediaID: "lp_p1:m1",
					Width: 64, Height: 112, VideoWidth: 640, VideoHeight: 360, DurationSec: 2,
					ImageURLs: []string{srv.URL + "/img/p1~tplv-dy-aweme-images:q75.jpeg", srv.URL + "/img/p1~tplv-dy-aweme-images:q75.webp"},
					VideoURLs: []string{srv.URL + "/live/motion.mp4"},
					Gear:      "normal_720_0", QualityName: "720P", Codec: "avc", FPS: 30, Bitrate: 1200000,
				},
				{
					Index: 2, Kind: "live_photo", MediaID: "lp_p2:m2",
					Width: 64, Height: 112, VideoWidth: 640, VideoHeight: 360, DurationSec: 2,
					ImageURLs: []string{srv.URL + "/img/p2~tplv-dy-aweme-images:q75.jpeg", srv.URL + "/img/p2~tplv-dy-aweme-images:q75.webp"},
					VideoURLs: []string{srv.URL + "/live/motion.mp4"},
					Gear:      "normal_720_0", QualityName: "720P", Codec: "avc", FPS: 30, Bitrate: 1200000,
				},
			},
			Transport: transport,
		}
	}

	// 1. Real 128x224 JPEG served while API lies 64x112:
	//    p1 (.jpg) is reused without re-download and refreshed to true 128x224;
	//    p2 (.webp) upgrades to 128x224 .jpg, old .webp removed, true 128x224 persisted, stamped v5.
	p2ServeDowngraded.Store(false)
	id1 := "7620000000000000301"
	dir1 := seedV4LivePhoto(id1)
	plan1 := makeLyingPlan(id1)
	tk1, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id1, Plan: &plan1})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork lying-dims upgrade: %v", err)
	}
	waitForTaskStatus(t, mgr, tk1.TaskID, "completed", 8*time.Second)

	got1, ok, err := libStore.GetItem("douyin:dynamic:" + id1)
	if err != nil || !ok || len(got1.NotePages) != 2 {
		t.Fatalf("GetItem after lying-dims upgrade: ok=%v err=%v pages=%+v", ok, err, got1.NotePages)
	}
	if got1.Version != 1 || got1.CacheStandardVersion != library.DouyinCacheStandardVersion {
		t.Fatalf("version=%d std=%d, want version=1 std=%d", got1.Version, got1.CacheStandardVersion, library.DouyinCacheStandardVersion)
	}
	if got1.NotePages[0].Image != "images/01.jpg" || got1.NotePages[0].Width != 128 || got1.NotePages[0].Height != 224 {
		t.Fatalf("page 1 expected reused images/01.jpg with true 128x224, got %+v", got1.NotePages[0])
	}
	if got1.NotePages[1].Image != "images/02.jpg" || got1.NotePages[1].Width != 128 || got1.NotePages[1].Height != 224 {
		t.Fatalf("page 2 expected upgraded images/02.jpg with true 128x224, got %+v (hits p1=%d p2=%d motion=%d)", got1.NotePages[1], p1Hits.Load(), p2Hits.Load(), motionHits.Load())
	}
	for _, rel := range []string{"images/01.jpg", "images/02.jpg"} {
		mf, found := findMediaFileByPath(got1.Media, rel)
		if !found || mf.Width != 128 || mf.Height != 224 {
			t.Fatalf("MediaFile %s expected true 128x224, got found=%v mf=%+v", rel, found, mf)
		}
	}
	if _, statErr := os.Stat(filepath.Join(dir1, "images", "02.webp")); !os.IsNotExist(statErr) {
		t.Fatalf("expected old images/02.webp removed after upgrade, statErr=%v", statErr)
	}
	if p1Hits.Load() != 0 || p2Hits.Load() != 1 || motionHits.Load() != 0 {
		t.Fatalf("expected p1=0, p2=1, motion=0 fetches, got p1=%d p2=%d motion=%d", p1Hits.Load(), p2Hits.Load(), motionHits.Load())
	}

	// Re-enqueue at v5 -> 0 fetches (converges cleanly with no retry loop).
	plan1Again := makeLyingPlan(id1)
	tk1Again, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id1, Plan: &plan1Again})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork v5 convergence: %v", err)
	}
	waitForTaskStatus(t, mgr, tk1Again.TaskID, "completed", 8*time.Second)
	if p1Hits.Load() != 0 || p2Hits.Load() != 1 || motionHits.Load() != 0 {
		t.Fatalf("expected 0 extra fetches at v5, got p1=%d p2=%d motion=%d", p1Hits.Load(), p2Hits.Load(), motionHits.Load())
	}

	// 2. Lying API 64x112 where remote JPEG ACTUALLY IS 64x112 (< local 128x224 .webp):
	//    VerifyUpgradedImageNotDowngraded rejects downgrade, preserves local 128x224 .webp with
	//    true 128x224 recorded in item.json, stamps v5, and subsequent v5 re-run does 0 fetches!
	p2ServeDowngraded.Store(true)
	beforeP2 := p2Hits.Load()
	id2 := "7620000000000000302"
	dir2 := seedV4LivePhoto(id2)
	plan2 := makeLyingPlan(id2)
	tk2, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id2, Plan: &plan2})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork lying-dims downgrade guard: %v", err)
	}
	waitForTaskStatus(t, mgr, tk2.TaskID, "completed", 8*time.Second)

	got2, ok, err := libStore.GetItem("douyin:dynamic:" + id2)
	if err != nil || !ok || len(got2.NotePages) != 2 {
		t.Fatalf("GetItem after downgrade rejection: ok=%v err=%v", ok, err)
	}
	if got2.CacheStandardVersion != library.DouyinCacheStandardVersion {
		t.Fatalf("CacheStandardVersion = %d, want %d", got2.CacheStandardVersion, library.DouyinCacheStandardVersion)
	}
	if got2.NotePages[1].Image != "images/02.webp" || got2.NotePages[1].Width != 128 || got2.NotePages[1].Height != 224 {
		t.Fatalf("expected local images/02.webp preserved with true 128x224, got %+v", got2.NotePages[1])
	}
	if mf2, found := findMediaFileByPath(got2.Media, "images/02.webp"); !found || mf2.Width != 128 || mf2.Height != 224 {
		t.Fatalf("expected MediaFile images/02.webp with true 128x224, got found=%v mf=%+v", found, mf2)
	}
	if raw, rErr := os.ReadFile(filepath.Join(dir2, "images", "02.webp")); rErr != nil || !bytes.Equal(raw, hiResWebP) {
		t.Fatalf("local 128x224 webp bytes altered on downgrade rollback: err=%v len=%d", rErr, len(raw))
	}
	if p2Hits.Load() != beforeP2+1 {
		t.Fatalf("expected exactly 1 probe fetch for p2, got %d -> %d", beforeP2, p2Hits.Load())
	}

	// Re-enqueue at v5 -> 0 fetches (no infinite retry loop after rejected downgrade!).
	plan2Again := makeLyingPlan(id2)
	tk2Again, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id2, Plan: &plan2Again})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork v5 post-reject anti-loop: %v", err)
	}
	waitForTaskStatus(t, mgr, tk2Again.TaskID, "completed", 8*time.Second)
	if p2Hits.Load() != beforeP2+1 {
		t.Fatalf("expected 0 extra fetches at v5 after rejected downgrade, got %d (want %d)", p2Hits.Load(), beforeP2+1)
	}
}

type countingResponseWriter struct {
	http.ResponseWriter
	count *atomic.Int64
}

func (w *countingResponseWriter) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if n > 0 && w.count != nil {
		w.count.Add(int64(n))
	}
	return n, err
}

// buildDouyinMP4WithDims builds a valid synthetic progressive MP4 with exact
// tkhd & visual stsd dimensions (e.g. 720x1280, 1080x1920, 2160x3840) in either
// fast-start (moov before mdat) or moov-at-EOF (mdat before moov) layout.
func buildDouyinMP4WithDims(t *testing.T, width, height int, mdatBeforeMoov bool, extraMdatPad int) []byte {
	t.Helper()
	base := buildProgressiveWithoutElst(t, true, mdatBeforeMoov, extraMdatPad)
	parsed, err := mp4.DecodeFile(bytes.NewReader(base))
	if err != nil || parsed == nil || parsed.Moov == nil {
		t.Fatalf("DecodeFile base MP4: %v", err)
	}
	origMoovSize := parsed.Moov.Size()
	for _, trak := range parsed.Moov.Traks {
		if trak == nil || trak.Mdia == nil || trak.Mdia.Hdlr == nil || trak.Mdia.Hdlr.HandlerType != "vide" {
			continue
		}
		if trak.Tkhd != nil {
			trak.Tkhd.Width = mp4.Fixed32(uint32(width) << 16)
			trak.Tkhd.Height = mp4.Fixed32(uint32(height) << 16)
		}
		if trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil && trak.Mdia.Minf.Stbl.Stsd != nil {
			for _, ch := range trak.Mdia.Minf.Stbl.Stsd.Children {
				if vse, ok := ch.(*mp4.VisualSampleEntryBox); ok {
					vse.Width = uint16(width)
					vse.Height = uint16(height)
				}
			}
		}
	}
	if parsed.Moov.Size() != origMoovSize {
		t.Fatalf("moov size changed after rewriting dims: %d -> %d", origMoovSize, parsed.Moov.Size())
	}
	var out bytes.Buffer
	if err := parsed.Encode(&out); err != nil {
		t.Fatalf("Encode rewritten MP4: %v", err)
	}
	return out.Bytes()
}

func TestDouyinOriginalUpgradeAndDowngradeGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vidPath := filepath.Join(dir, "video.mp4")
	vidBytes := []byte("synth-local-video-payload")
	if err := os.WriteFile(vidPath, vidBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(vidBytes)
	shaHex := hex.EncodeToString(sum[:])

	makeLocalMeta := func(gear, qualityName string, w, h, fps int, br int64, origState string) library.ItemMetadata {
		return library.ItemMetadata{
			Version: 1,
			ID:      "video:7620000000000000401",
			Site:    "douyin",
			Kind:    "video",
			Status:  "complete",
			ItemDir: dir,
			Media: []library.MediaFile{
				{Role: "video", Path: "video.mp4", Bytes: int64(len(vidBytes)), SHA256: shaHex, Width: w, Height: h, Duration: 10},
			},
			DouyinVideo: &library.DouyinVideoInfo{
				MediaID:       "v_orig_guard_01",
				File:          "video.mp4",
				Gear:          gear,
				QualityName:   qualityName,
				Width:         w,
				Height:        h,
				FPS:           fps,
				Bitrate:       br,
				OriginalState: origState,
			},
		}
	}

	local720Orig := makeLocalMeta(douyinOriginalGear, douyinOriginalQuality, 720, 1280, 0, 3300000, "")
	local1080Orig := makeLocalMeta(douyinOriginalGear, douyinOriginalQuality, 1080, 1920, 0, 3800000, "")
	local4KOrig := makeLocalMeta(douyinOriginalGear, douyinOriginalQuality, 2160, 3840, 0, 28000000, "")
	local1080Upgraded := makeLocalMeta("normal_1080_0", "1080P", 1080, 1920, 30, 3900000, "unavailable")
	local1080Upgraded.DouyinVideo.OriginalStateReason = library.DouyinOriginalReasonPreflightNotBetter

	plan1080WithOrig := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "video",
		MediaID:      "v_orig_guard_01",
		VideoGear:    "normal_1080_0",
		QualityName:  "1080P",
		Width:        1080,
		Height:       1920,
		FPS:          30,
		Bitrate:      3900000,
		OriginalURLs: []string{"https://aweme.snssdk.com/aweme/v1/play/?video_id=v_orig_guard_01&ratio=default&watermark=0"},
		VideoURLs:    []string{"https://v26-web.douyinvod.com/synth/1080p.mp4"},
	}
	plan1080NoOrig := plan1080WithOrig
	plan1080NoOrig.OriginalURLs = nil

	// 1. Historical 720P "original" MUST upgrade to 1080P (with or without OriginalURLs) and MUST NOT be blocked as downgrade!
	if !planUpgradesSingleVideo(local720Orig, plan1080WithOrig) {
		t.Fatal("planUpgradesSingleVideo must return true for local 720x1280 original vs remote 1080x1920")
	}
	if !planUpgradesSingleVideo(local720Orig, plan1080NoOrig) {
		t.Fatal("planUpgradesSingleVideo must return true for local 720x1280 original vs remote 1080x1920 even without OriginalURLs")
	}
	if singleVideoIsDowngraded(local720Orig, plan1080NoOrig) {
		t.Fatal("singleVideoIsDowngraded must NOT classify strictly higher-pixel 1080x1920 stream as downgrade of 720x1280 original")
	}
	if err := checkWorkPlanDegradedVsLocal(local720Orig, plan1080NoOrig); err != nil {
		t.Fatalf("checkWorkPlanDegradedVsLocal falsely refused 720x1280 original -> 1080x1920 upgrade: %v", err)
	}

	// 2. Genuine 1080P & 4K "original" MUST NOT upgrade/loop against equal-or-lower resolution bit_rate[] metadata,
	//    and MUST still be protected as downgrade when OriginalURLs is absent or remote pixels are lower!
	if planUpgradesSingleVideo(local1080Orig, plan1080WithOrig) {
		t.Fatal("genuine 1080x1920 original must NOT loop against nominal 1080x1920 bit_rate[] FPS/bitrate")
	}
	if planUpgradesSingleVideo(local4KOrig, plan1080WithOrig) {
		t.Fatal("genuine 4K original must NOT trigger upgrade against 1080x1920 bit_rate[]")
	}
	if !singleVideoIsDowngraded(local1080Orig, plan1080NoOrig) {
		t.Fatal("same-res transcoded stream without OriginalURLs must still be classified as downgrade of genuine 1080P original")
	}
	if !singleVideoIsDowngraded(local4KOrig, plan1080WithOrig) {
		t.Fatal("lower-res 1080P stream must still be classified as downgrade of genuine 4K original")
	}
	if err := checkWorkPlanDegradedVsLocal(local4KOrig, plan1080WithOrig); !errors.Is(err, ErrRemoteDegradedRefused) {
		t.Fatalf("expected ErrRemoteDegradedRefused for 4K original -> 1080P, got %v", err)
	}

	// 3. Convergence after 720P original upgrades to 1080P with OriginalState="unavailable".
	if planUpgradesSingleVideo(local1080Upgraded, plan1080WithOrig) {
		t.Fatal("upgraded 1080P with OriginalState=unavailable must converge to planUpgradesSingleVideo=false")
	}

	// 4. Note video / LivePhoto motion equivalents (notePageVideoNeedsUpgrade & videoPageDowngradesLocalInfo).
	page1080NoOrig := PlannedNotePage{
		Index:       1,
		Kind:        "video",
		VideoWidth:  1080,
		VideoHeight: 1920,
		Gear:        "normal_1080_0",
		QualityName: "1080P",
		FPS:         30,
		Bitrate:     3900000,
	}
	if !notePageVideoNeedsUpgrade(local720Orig.DouyinVideo, page1080NoOrig) {
		t.Fatal("notePageVideoNeedsUpgrade must return true for 720x1280 original vs 1080x1920 page")
	}
	if videoPageDowngradesLocalInfo(site.Douyin, local720Orig.DouyinVideo, page1080NoOrig) {
		t.Fatal("videoPageDowngradesLocalInfo must NOT classify 1080x1920 as downgrade of 720x1280 original")
	}
	if notePageVideoNeedsUpgrade(local1080Orig.DouyinVideo, page1080NoOrig) {
		t.Fatal("notePageVideoNeedsUpgrade must return false for genuine 1080x1920 original vs 1080x1920 page")
	}
	if !videoPageDowngradesLocalInfo(site.Douyin, local1080Orig.DouyinVideo, page1080NoOrig) {
		t.Fatal("videoPageDowngradesLocalInfo must protect genuine 1080x1920 original when OriginalURLs is absent")
	}
	if notePageVideoNeedsUpgrade(local4KOrig.DouyinVideo, page1080NoOrig) {
		t.Fatal("notePageVideoNeedsUpgrade must return false for genuine 4K original vs 1080x1920 page")
	}
	if !videoPageDowngradesLocalInfo(site.Douyin, local4KOrig.DouyinVideo, page1080NoOrig) {
		t.Fatal("videoPageDowngradesLocalInfo must classify 1080x1920 as downgrade of genuine 4K original")
	}
}

func TestDouyinOriginal64KiBRangePreProbeEarlyAbortAndMoovAtEOF(t *testing.T) {
	t.Parallel()
	// Multi-hundred-KiB synthetic progressive MP4 fixtures (> 64 KiB pre-probe window):
	//   - regressed720: fast-start 720x1280 (~320 KiB)
	//   - best1080: fast-start 1080x1920 (~420 KiB)
	//   - sameResSmaller1080: fast-start 1080x1920 (~260 KiB <= best1080)
	//   - moovAtEOF4K: mdat-before-moov 2160x3840 (~220 KiB < best1080, simulating 4K HEVC < 1080P AVC!)
	regressed720 := buildDouyinMP4WithDims(t, 720, 1280, false, 220<<10)
	best1080 := buildDouyinMP4WithDims(t, 1080, 1920, false, 320<<10)
	sameResSmaller1080 := buildDouyinMP4WithDims(t, 1080, 1920, false, 160<<10)
	moovAtEOF4K := buildDouyinMP4WithDims(t, 2160, 3840, true, 120<<10)
	if len(regressed720) <= 200<<10 || len(moovAtEOF4K) >= len(best1080) {
		t.Fatalf("unexpected fixture sizes: reg720=%d best1080=%d eof4k=%d", len(regressed720), len(best1080), len(moovAtEOF4K))
	}

	var mu sync.Mutex
	rangesByPath := make(map[string][]string)
	bytesByPath := make(map[string]int64)
	recordReq := func(path string, r *http.Request) *atomic.Int64 {
		mu.Lock()
		rangesByPath[path] = append(rangesByPath[path], r.Header.Get("Range"))
		mu.Unlock()
		return &atomic.Int64{}
	}
	addBytes := func(path string, n int64) {
		mu.Lock()
		bytesByPath[path] += n
		mu.Unlock()
	}

	var fallbackHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/orig/regressed-720p.mp4", func(w http.ResponseWriter, r *http.Request) {
		c := recordReq(r.URL.Path, r)
		cw := &countingResponseWriter{ResponseWriter: w, count: c}
		serveRangeBytes(cw, r, regressed720, "video/mp4", 0, nil)
		addBytes(r.URL.Path, c.Load())
	})
	mux.HandleFunc("/orig/regressed-same-res.mp4", func(w http.ResponseWriter, r *http.Request) {
		c := recordReq(r.URL.Path, r)
		cw := &countingResponseWriter{ResponseWriter: w, count: c}
		serveRangeBytes(cw, r, sameResSmaller1080, "video/mp4", 0, nil)
		addBytes(r.URL.Path, c.Load())
	})
	mux.HandleFunc("/orig/eof-4k-hevc.mp4", func(w http.ResponseWriter, r *http.Request) {
		c := recordReq(r.URL.Path, r)
		cw := &countingResponseWriter{ResponseWriter: w, count: c}
		serveRangeBytes(cw, r, moovAtEOF4K, "video/mp4", 0, nil)
		addBytes(r.URL.Path, c.Load())
	})
	mux.HandleFunc("/orig/forbidden-403.mp4", func(w http.ResponseWriter, r *http.Request) {
		_ = recordReq(r.URL.Path, r)
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("/orig/html-200.mp4", func(w http.ResponseWriter, r *http.Request) {
		_ = recordReq(r.URL.Path, r)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte("<!DOCTYPE html><html><body>blocked</body></html>"))
	})
	mux.HandleFunc("/orig/challenge-bdturing.mp4", func(w http.ResponseWriter, r *http.Request) {
		_ = recordReq(r.URL.Path, r)
		w.Header().Set("x-vc-bdturing-parameters", `{"code":"10000","type":"verify"}`)
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/orig/rate-limit-429.mp4", func(w http.ResponseWriter, r *http.Request) {
		_ = recordReq(r.URL.Path, r)
		w.WriteHeader(http.StatusTooManyRequests)
	})
	mux.HandleFunc("/cdn/best-1080p.mp4", func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		serveRangeBytes(w, r, best1080, "video/mp4", 0, nil)
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_PREPROBE01"
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)

	makePlan := func(id, origPath string) WorkDownloadPlan {
		return WorkDownloadPlan{
			Site:         site.Douyin,
			Kind:         "video",
			TargetID:     id,
			Title:        "预检测试 " + id,
			DurationSec:  2,
			AuthorUID:    secUID,
			AuthorName:   "合成作者",
			MediaID:      "v_preprobe_" + id,
			OriginalURLs: []string{srv.URL + origPath},
			VideoURLs:    []string{srv.URL + "/cdn/best-1080p.mp4"},
			VideoGear:    "normal_1080_0",
			QualityName:  "1080P",
			Codec:        "avc",
			Width:        1080,
			Height:       1920,
			ExpectedSize: int64(len(best1080)),
			Transport:    transport,
		}
	}

	// 1. Fast-start regressed 720P OriginalURLs (~320 KiB) MUST abort after ONLY Range: bytes=0-65535
	//    and download bit_rate[0] (1080x1920) directly with OriginalState="unavailable".
	id1 := "7620000000000000501"
	p1 := makePlan(id1, "/orig/regressed-720p.mp4")
	tk1, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id1, Plan: &p1})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tk1.TaskID, "completed", 8*time.Second)

	mu.Lock()
	r1 := append([]string(nil), rangesByPath["/orig/regressed-720p.mp4"]...)
	b1 := bytesByPath["/orig/regressed-720p.mp4"]
	mu.Unlock()
	if len(r1) != 1 || r1[0] != "bytes=0-65535" {
		t.Fatalf("expected exactly 1 pre-probe Range=bytes=0-65535 request on regressed 720P, got %v", r1)
	}
	if b1 != douyinOriginalPreProbeBytes {
		t.Fatalf("expected exactly %d bytes served before early abort, got %d (full file=%d)", douyinOriginalPreProbeBytes, b1, len(regressed720))
	}
	got1, ok, err := libStore.GetItem("douyin:video:" + id1)
	if err != nil || !ok || got1.DouyinVideo == nil {
		t.Fatalf("GetItem(id1): ok=%v err=%v", ok, err)
	}
	if got1.DouyinVideo.Gear != "normal_1080_0" || got1.DouyinVideo.Width != 1080 || got1.DouyinVideo.Height != 1920 || got1.DouyinVideo.OriginalState != "unavailable" {
		t.Fatalf("expected fallback 1080x1920 + OriginalState=unavailable, got %+v", got1.DouyinVideo)
	}

	// 2. Fast-start same-resolution smaller OriginalURLs (~260 KiB <= 420 KiB bit_rate[0]) also aborts in <=64 KiB!
	id2 := "7620000000000000502"
	p2 := makePlan(id2, "/orig/regressed-same-res.mp4")
	tk2, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id2, Plan: &p2})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tk2.TaskID, "completed", 8*time.Second)

	mu.Lock()
	r2 := append([]string(nil), rangesByPath["/orig/regressed-same-res.mp4"]...)
	b2 := bytesByPath["/orig/regressed-same-res.mp4"]
	mu.Unlock()
	if len(r2) != 1 || r2[0] != "bytes=0-65535" || b2 != douyinOriginalPreProbeBytes {
		t.Fatalf("same-res smaller original must abort in 1 pre-probe request (%d B), got ranges=%v bytes=%d", douyinOriginalPreProbeBytes, r2, b2)
	}
	got2, ok, err := libStore.GetItem("douyin:video:" + id2)
	if err != nil || !ok || got2.DouyinVideo == nil || got2.DouyinVideo.OriginalState != "unavailable" || got2.DouyinVideo.Gear != "normal_1080_0" {
		t.Fatalf("expected same-res regression fallback + OriginalState=unavailable, got ok=%v err=%v video=%+v", ok, err, got2.DouyinVideo)
	}

	// 3. moov-at-EOF 4K HEVC OriginalURLs (~220 KiB < 420 KiB 1080P AVC bit_rate[0]):
	//    pre-probe MUST NOT falsely abort on smaller totalBytes when moov is at EOF;
	//    it resumes seamlessly from byte 65536, relocates moov, detects 2160x3840, and keeps "original"!
	beforeFallback := fallbackHits.Load()
	id3 := "7620000000000000503"
	p3 := makePlan(id3, "/orig/eof-4k-hevc.mp4")
	tk3, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id3, Plan: &p3})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tk3.TaskID, "completed", 8*time.Second)

	mu.Lock()
	r3 := append([]string(nil), rangesByPath["/orig/eof-4k-hevc.mp4"]...)
	b3 := bytesByPath["/orig/eof-4k-hevc.mp4"]
	mu.Unlock()
	if len(r3) != 2 || r3[0] != "bytes=0-65535" || !strings.HasPrefix(r3[1], "bytes=65536-") {
		t.Fatalf("expected moov-at-EOF 4K pre-probe + seamless remainder resume from 65536, got ranges=%v", r3)
	}
	if b3 != int64(len(moovAtEOF4K)) {
		t.Fatalf("expected exact %d bytes served with zero duplicate transfer, got %d", len(moovAtEOF4K), b3)
	}
	if fallbackHits.Load() != beforeFallback {
		t.Fatalf("moov-at-EOF 4K HEVC must NOT fall back to 1080P AVC, fallbackHits=%d->%d", beforeFallback, fallbackHits.Load())
	}
	got3, ok, err := libStore.GetItem("douyin:video:" + id3)
	if err != nil || !ok || got3.DouyinVideo == nil {
		t.Fatalf("GetItem(id3): ok=%v err=%v", ok, err)
	}
	if got3.DouyinVideo.Gear != douyinOriginalGear || got3.DouyinVideo.Width != 2160 || got3.DouyinVideo.Height != 3840 || got3.DouyinVideo.OriginalState != "" {
		t.Fatalf("expected 4K moov-at-EOF original preserved, got %+v", got3.DouyinVideo)
	}

	// 4. Zero retries on HTTP 403 and HTML 200 -> immediate fallback + OriginalState="unavailable".
	for _, tc := range []struct {
		id   string
		path string
	}{
		{"7620000000000000504", "/orig/forbidden-403.mp4"},
		{"7620000000000000505", "/orig/html-200.mp4"},
	} {
		pl := makePlan(tc.id, tc.path)
		tk, eErr := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: tc.id, Plan: &pl})
		if eErr != nil {
			t.Fatal(eErr)
		}
		waitForTaskStatus(t, mgr, tk.TaskID, "completed", 8*time.Second)
		mu.Lock()
		reqs := append([]string(nil), rangesByPath[tc.path]...)
		mu.Unlock()
		if len(reqs) != 1 {
			t.Fatalf("%s expected 0 retries (exactly 1 pre-probe request), got %d: %v", tc.path, len(reqs), reqs)
		}
		item, ok, gErr := libStore.GetItem("douyin:video:" + tc.id)
		if gErr != nil || !ok || item.DouyinVideo == nil || item.DouyinVideo.Gear != "normal_1080_0" || item.DouyinVideo.OriginalState != "unavailable" {
			t.Fatalf("%s expected fallback + OriginalState=unavailable, got ok=%v err=%v video=%+v", tc.path, ok, gErr, item.DouyinVideo)
		}
	}

	// 5. Challenge header (x-vc-bdturing-parameters) stops immediately with 0 retries, does NOT touch fallback.
	beforeChallengeFB := fallbackHits.Load()
	id6 := "7620000000000000506"
	p6 := makePlan(id6, "/orig/challenge-bdturing.mp4")
	tk6, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id6, Plan: &p6})
	if err != nil {
		t.Fatal(err)
	}
	paused := waitForTaskStatus(t, mgr, tk6.TaskID, "paused", 8*time.Second)
	if paused.ErrorKind != string(site.ErrKindRiskControl) {
		t.Fatalf("expected risk_control pause on bdturing challenge header, got %+v", paused)
	}
	mu.Lock()
	r6 := append([]string(nil), rangesByPath["/orig/challenge-bdturing.mp4"]...)
	mu.Unlock()
	if len(r6) != 1 {
		t.Fatalf("challenge header must abort with 0 retries (1 request), got %d", len(r6))
	}
	if fallbackHits.Load() != beforeChallengeFB {
		t.Fatalf("challenge stop must not continue to fallback VideoURLs: %d -> %d", beforeChallengeFB, fallbackHits.Load())
	}

	// 6. HTTP 429 stops immediately with 0 retries, pauses as rate_limited, and does NOT touch fallback.
	before429FB := fallbackHits.Load()
	id7 := "7620000000000000507"
	p7 := makePlan(id7, "/orig/rate-limit-429.mp4")
	tk7, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id7, Plan: &p7})
	if err != nil {
		t.Fatal(err)
	}
	paused429 := waitForTaskStatus(t, mgr, tk7.TaskID, "paused", 8*time.Second)
	if paused429.ErrorKind != string(site.ErrKindRateLimited) {
		t.Fatalf("expected rate_limited pause on HTTP 429, got %+v", paused429)
	}
	mu.Lock()
	r7 := append([]string(nil), rangesByPath["/orig/rate-limit-429.mp4"]...)
	mu.Unlock()
	if len(r7) != 1 {
		t.Fatalf("HTTP 429 must abort with 0 retries (1 request), got %d", len(r7))
	}
	if fallbackHits.Load() != before429FB {
		t.Fatalf("HTTP 429 stop must not continue to fallback VideoURLs: %d -> %d", before429FB, fallbackHits.Load())
	}
}

// buildDouyinMP4WithSpecs builds a valid progressive MP4 with exact dimensions,
// frame rate (via stts/mdhd), and visual sample-entry 4CC (e.g. "avc1", "hvc1").
func buildDouyinMP4WithSpecs(t *testing.T, width, height, fps int, codec4CC string, mdatBeforeMoov bool, extraMdatPad int) []byte {
	t.Helper()
	if fps <= 0 {
		fps = 30
	}
	if codec4CC == "" {
		codec4CC = "avc1"
	}
	var parsed *mp4.File
	var err error
	if fps == 30 {
		base := buildDouyinMP4WithDims(t, width, height, mdatBeforeMoov, extraMdatPad)
		parsed, err = mp4.DecodeFile(bytes.NewReader(base))
		if err != nil || parsed == nil || parsed.Moov == nil {
			t.Fatalf("DecodeFile base MP4: %v", err)
		}
	} else {
		// Build at exact requested fps (2.0s = 2*fps frames) so audio/video durations stay aligned.
		dir := t.TempDir()
		vBytes, vErr := BuildSyntheticVideoM4S(fps*2, fps)
		if vErr != nil {
			t.Fatalf("BuildSyntheticVideoM4S(%d,%d): %v", fps*2, fps, vErr)
		}
		aBytes, aErr := BuildSyntheticAudioM4S(94)
		if aErr != nil {
			t.Fatalf("BuildSyntheticAudioM4S: %v", aErr)
		}
		vPath := filepath.Join(dir, "v.m4s")
		aPath := filepath.Join(dir, "a.m4s")
		outPath := filepath.Join(dir, "prog.mp4")
		if err := os.WriteFile(vPath, vBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(aPath, aBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := MuxDASHFiles(vPath, aPath, outPath); err != nil {
			t.Fatalf("MuxDASHFiles: %v", err)
		}
		raw, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err = mp4.DecodeFile(bytes.NewReader(raw))
		if err != nil || parsed == nil || parsed.Moov == nil {
			t.Fatalf("DecodeFile fps MP4: %v", err)
		}
		if extraMdatPad > 0 {
			parsed.Mdat.AddSampleData(bytes.Repeat([]byte{0x5A}, extraMdatPad))
		}
	}
	origMoovSize := parsed.Moov.Size()
	for _, trak := range parsed.Moov.Traks {
		if trak == nil || trak.Mdia == nil || trak.Mdia.Hdlr == nil || trak.Mdia.Hdlr.HandlerType != "vide" {
			continue
		}
		if trak.Tkhd != nil {
			trak.Tkhd.Width = mp4.Fixed32(uint32(width) << 16)
			trak.Tkhd.Height = mp4.Fixed32(uint32(height) << 16)
		}
		if trak.Mdia.Minf != nil && trak.Mdia.Minf.Stbl != nil && trak.Mdia.Minf.Stbl.Stsd != nil {
			for _, ch := range trak.Mdia.Minf.Stbl.Stsd.Children {
				if vse, ok := ch.(*mp4.VisualSampleEntryBox); ok {
					vse.Width = uint16(width)
					vse.Height = uint16(height)
					vse.SetType(codec4CC)
				}
			}
		}
	}
	if parsed.Moov.Size() != origMoovSize {
		t.Fatalf("moov size changed after rewriting specs: %d -> %d", origMoovSize, parsed.Moov.Size())
	}
	var out bytes.Buffer
	if err := parsed.Encode(&out); err != nil {
		t.Fatalf("Encode rewritten MP4: %v", err)
	}
	return out.Bytes()
}

func TestDouyinOriginalCodecFPSPreflightAndNoFakeDynamicRange(t *testing.T) {
	t.Parallel()
	// Fast-start 1080x1920 fixtures (> 64 KiB pre-probe window):
	// - origHEVC1080: 1080x1920 hvc1 30fps (~220 KiB < 420 KiB AVC fallback)
	// - origAVC60: 1080x1920 avc1 60fps (~260 KiB < 420 KiB 30fps AVC fallback)
	// - fallbackAVC1080: 1080x1920 avc1 30fps (~420 KiB)
	// - regressed720HEVC: 720x1280 hvc1 60fps (~220 KiB) -> strictly lower pixels must still abort!
	origHEVC1080 := buildDouyinMP4WithSpecs(t, 1080, 1920, 30, "hvc1", false, 120<<10)
	origAVC60 := buildDouyinMP4WithSpecs(t, 1080, 1920, 60, "avc1", false, 60<<10)
	fallbackAVC1080 := buildDouyinMP4WithSpecs(t, 1080, 1920, 30, "avc1", false, 320<<10)
	regressed720HEVC := buildDouyinMP4WithSpecs(t, 720, 1280, 60, "hvc1", false, 120<<10)
	if len(origHEVC1080) >= len(fallbackAVC1080) || len(origAVC60) >= len(fallbackAVC1080) {
		t.Fatalf("unexpected fixture sizes: hevc=%d avc60=%d fb=%d", len(origHEVC1080), len(origAVC60), len(fallbackAVC1080))
	}

	// 1. Direct pre-probe unit checks: parseMP4PrefixFromBytes extracts codec & FPS,
	//    and douyinOriginalPreProbeRegresses preserves equal-res HEVC and higher-FPS originals
	//    while still rejecting same-codec smaller originals and strictly lower-pixel HEVC originals.
	pHEVC := parseMP4PrefixFromBytes(origHEVC1080[:douyinOriginalPreProbeBytes], false)
	if !pHEVC.hasMoov || pHEVC.width != 1080 || pHEVC.height != 1920 || pHEVC.codec != "hevc" || pHEVC.fps != 30 {
		t.Fatalf("unexpected HEVC pre-probe: %+v", pHEVC)
	}
	fbAVC30 := douyinOriginalFallbackSpec{width: 1080, height: 1920, fps: 30, codec: "avc", size: int64(len(fallbackAVC1080)), bitrate: 4000000}
	if douyinOriginalPreProbeRegresses(pHEVC, int64(len(origHEVC1080)), true, fbAVC30) {
		t.Fatal("equal-res HEVC original must NOT be rejected against larger AVC fallback")
	}
	fbHEVC30 := douyinOriginalFallbackSpec{width: 1080, height: 1920, fps: 30, codec: "hevc", size: int64(len(fallbackAVC1080)), bitrate: 4000000}
	if !douyinOriginalPreProbeRegresses(pHEVC, int64(len(origHEVC1080)), true, fbHEVC30) {
		t.Fatal("equal-res smaller HEVC original MUST still regress against larger HEVC fallback")
	}

	pAVC60 := parseMP4PrefixFromBytes(origAVC60[:douyinOriginalPreProbeBytes], false)
	if !pAVC60.hasMoov || pAVC60.codec != "avc" || pAVC60.fps != 60 {
		t.Fatalf("unexpected 60fps AVC pre-probe: %+v", pAVC60)
	}
	if douyinOriginalPreProbeRegresses(pAVC60, int64(len(origAVC60)), true, fbAVC30) {
		t.Fatal("equal-res 60fps original must NOT be rejected against larger 30fps fallback")
	}

	p720HEVC := parseMP4PrefixFromBytes(regressed720HEVC[:douyinOriginalPreProbeBytes], false)
	if !douyinOriginalPreProbeRegresses(p720HEVC, int64(len(regressed720HEVC)), true, fbAVC30) {
		t.Fatal("strictly lower-resolution 720p HEVC 60fps original MUST still regress against 1080p AVC fallback")
	}

	// 2. End-to-end single-video and note-video download tests:
	//    - Equal-res smaller HEVC original is accepted (0 fallback fetches) AND does NOT inherit fallback plan.DynamicRange="HDR".
	//    - Equal-res smaller 60fps AVC original is accepted (0 fallback fetches) with FPS=60.
	var fallbackHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/orig/hevc1080.mp4", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, origHEVC1080, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/orig/avc60.mp4", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, origAVC60, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/cdn/fallback1080.mp4", func(w http.ResponseWriter, r *http.Request) {
		fallbackHits.Add(1)
		serveRangeBytes(w, r, fallbackAVC1080, "video/mp4", 0, nil)
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_CODEC_PRE"
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)

	// Single video: HEVC original vs larger AVC HDR fallback.
	idHEVC := "7620000000000000601"
	planHEVC := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "video",
		TargetID:     idHEVC,
		Title:        "HEVC原画防误拒",
		DurationSec:  2,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		MediaID:      "v_orig_hevc_01",
		OriginalURLs: []string{srv.URL + "/orig/hevc1080.mp4"},
		VideoURLs:    []string{srv.URL + "/cdn/fallback1080.mp4"},
		VideoGear:    "normal_1080_0",
		QualityName:  "1080P",
		Codec:        "avc",
		DynamicRange: "HDR",
		Width:        1080,
		Height:       1920,
		FPS:          30,
		Bitrate:      4000000,
		ExpectedSize: int64(len(fallbackAVC1080)),
		Transport:    transport,
	}
	tk1, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idHEVC, Plan: &planHEVC})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tk1.TaskID, "completed", 8*time.Second)

	gotHEVC, ok, err := libStore.GetItem("douyin:video:" + idHEVC)
	if err != nil || !ok || gotHEVC.DouyinVideo == nil {
		t.Fatalf("GetItem(hevc): ok=%v err=%v", ok, err)
	}
	if gotHEVC.DouyinVideo.Gear != douyinOriginalGear || gotHEVC.DouyinVideo.Codec != "hevc" || gotHEVC.DouyinVideo.OriginalState != "" {
		t.Fatalf("expected HEVC original accepted, got %+v", gotHEVC.DouyinVideo)
	}
	if gotHEVC.DouyinVideo.DynamicRange != "" {
		t.Fatalf("original must NOT blindly copy fallback plan.DynamicRange, got %q", gotHEVC.DouyinVideo.DynamicRange)
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("expected 0 fallback fetches for accepted HEVC original, got %d", fallbackHits.Load())
	}

	// Single video: 60fps AVC original vs larger 30fps AVC fallback.
	id60 := "7620000000000000602"
	plan60 := planHEVC
	plan60.TargetID = id60
	plan60.MediaID = "v_orig_fps60_02"
	plan60.OriginalURLs = []string{srv.URL + "/orig/avc60.mp4"}
	plan60.DynamicRange = ""
	tk2, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: id60, Plan: &plan60})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tk2.TaskID, "completed", 8*time.Second)

	got60, ok, err := libStore.GetItem("douyin:video:" + id60)
	if err != nil || !ok || got60.DouyinVideo == nil {
		t.Fatalf("GetItem(60fps): ok=%v err=%v", ok, err)
	}
	if got60.DouyinVideo.Gear != douyinOriginalGear || got60.DouyinVideo.FPS != 60 || got60.DouyinVideo.OriginalState != "" {
		t.Fatalf("expected 60fps original accepted, got %+v", got60.DouyinVideo)
	}
	if fallbackHits.Load() != 0 {
		t.Fatalf("expected 0 fallback fetches for accepted 60fps original, got %d", fallbackHits.Load())
	}

	// Mixed-note video page: HEVC original vs larger AVC HDR fallback.
	idNote := "7620000000000000603"
	planNote := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "dynamic",
		TargetID:     idNote,
		Title:        "图文HEVC原画防误拒",
		Desc:         "图文HEVC原画防误拒",
		CanonicalURL: "https://www.douyin.com/note/" + idNote,
		PubTs:        1763001200,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		AssetIDs:     []string{"note_orig_hevc_01"},
		Pages: []PlannedNotePage{
			{
				Index:        1,
				Kind:         "video",
				MediaID:      "note_orig_hevc_01",
				VideoWidth:   1080,
				VideoHeight:  1920,
				DurationSec:  2,
				OriginalURLs: []string{srv.URL + "/orig/hevc1080.mp4"},
				VideoURLs:    []string{srv.URL + "/cdn/fallback1080.mp4"},
				Gear:         "normal_1080_0",
				QualityName:  "1080P",
				Codec:        "avc",
				DynamicRange: "HDR",
				FPS:          30,
				Bitrate:      4000000,
				ExpectedSize: int64(len(fallbackAVC1080)),
			},
		},
		Transport: transport,
	}
	tk3, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idNote, Plan: &planNote})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tk3.TaskID, "completed", 8*time.Second)

	gotNote, ok, err := libStore.GetItem("douyin:dynamic:" + idNote)
	if err != nil || !ok || len(gotNote.NotePages) != 1 || gotNote.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem(note hevc): ok=%v err=%v pages=%+v", ok, err, gotNote.NotePages)
	}
	nvi := gotNote.NotePages[0].VideoInfo
	if nvi.Gear != douyinOriginalGear || nvi.Codec != "hevc" || nvi.DynamicRange != "" || nvi.OriginalState != "" {
		t.Fatalf("expected note HEVC original accepted without fake DynamicRange, got %+v", nvi)
	}
}

func TestDouyinTranscodeUpgradeSameOrLowerNilVideoInfoAndProbedMetadata(t *testing.T) {
	t.Parallel()
	// 1. Unit checks for douyinVideoIsSameOrLowerTranscode (Bug #5):
	//    SDR->HDR, FPS 0->30, and Bitrate 0->2.5M must return false (allow upgrade).
	baseLocal := &library.DouyinVideoInfo{
		Gear:        "normal_1080_0",
		QualityName: "1080P",
		Width:       1080,
		Height:      1920,
		FPS:         30,
		Bitrate:     3000000,
	}
	basePlan := WorkDownloadPlan{
		VideoGear:   "normal_1080_0",
		QualityName: "1080P",
		Width:       1080,
		Height:      1920,
		FPS:         30,
		Bitrate:     3000000,
	}
	if !douyinVideoIsSameOrLowerTranscode(baseLocal, basePlan) {
		t.Fatal("identical transcode should be treated as same-or-lower")
	}
	hdrPlan := basePlan
	hdrPlan.DynamicRange = "HDR"
	hdrPlan.Bitrate = 2500000
	if douyinVideoIsSameOrLowerTranscode(baseLocal, hdrPlan) {
		t.Fatal("SDR -> HDR transcode must NOT be treated as same-or-lower")
	}
	zeroFPSLocal := *baseLocal
	zeroFPSLocal.FPS = 0
	if douyinVideoIsSameOrLowerTranscode(&zeroFPSLocal, basePlan) {
		t.Fatal("local FPS=0 -> remote FPS=30 must NOT be treated as same-or-lower")
	}
	zeroBitrateLocal := *baseLocal
	zeroBitrateLocal.Bitrate = 0
	if douyinVideoIsSameOrLowerTranscode(&zeroBitrateLocal, basePlan) {
		t.Fatal("local Bitrate=0 -> remote Bitrate=3M must NOT be treated as same-or-lower")
	}

	// 2. End-to-end checks for Bug #5 (HDR & 0-FPS upgrade when OriginalURLs fails),
	//    Bug #10 (mixed-note VideoInfo==nil && localPixels==0 upgrades),
	//    and Bug #11 (probed summary.FPS / Bitrate / Codec persisted when plan omits them).
	mp4Old := buildDouyinMP4WithSpecs(t, 640, 360, 30, "avc1", false, 8<<10)
	mp4New := buildDouyinMP4WithSpecs(t, 1080, 1920, 30, "avc1", false, 32<<10)
	mp4HDR := buildDouyinMP4WithSpecs(t, 1080, 1920, 30, "hvc1", false, 40<<10)

	var hdrHits, noteNilHits, probedVidHits, probedNoteHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/orig/403.mp4", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	mux.HandleFunc("/cdn/hdr.mp4", func(w http.ResponseWriter, r *http.Request) {
		hdrHits.Add(1)
		serveRangeBytes(w, r, mp4HDR, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/cdn/note_nil_upgrade.mp4", func(w http.ResponseWriter, r *http.Request) {
		noteNilHits.Add(1)
		serveRangeBytes(w, r, mp4New, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/cdn/probed_single.mp4", func(w http.ResponseWriter, r *http.Request) {
		probedVidHits.Add(1)
		serveRangeBytes(w, r, mp4New, "video/mp4", 0, nil)
	})
	mux.HandleFunc("/cdn/probed_note.mp4", func(w http.ResponseWriter, r *http.Request) {
		probedNoteHits.Add(1)
		serveRangeBytes(w, r, mp4New, "video/mp4", 0, nil)
	})

	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, mux, 1)
	const secUID = "MS4wLjABAAAA_SYNTH_DY_UPG_META"
	transport := site.DouyinVODTransport("Mozilla/5.0 Test", true)
	sumHex := func(b []byte) string {
		s := sha256.Sum256(b)
		return hex.EncodeToString(s[:])
	}

	// 2a. Bug #5 E2E: local 1080p SDR single video upgraded to 1080p HDR even when OriginalURLs returns 403.
	idHDR := "7620000000000000701"
	dirHDR := filepath.Join(libStore.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", idHDR)
	if err := os.MkdirAll(dirHDR, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirHDR, "video.mp4"), mp4New, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(dirHDR, library.ItemMetadata{
		Version:              1,
		ID:                   "video:" + idHDR,
		Site:                 "douyin",
		Kind:                 "video",
		Status:               "complete",
		Title:                "HDR升级测试",
		URL:                  "https://www.douyin.com/video/" + idHDR,
		PubTs:                1763002000,
		Duration:             2,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
		AssetIDs:             []string{"v_hdr_01"},
		Media:                []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4New)), SHA256: sumHex(mp4New), Width: 1080, Height: 1920, Duration: 2}},
		DouyinVideo: &library.DouyinVideoInfo{
			MediaID:     "v_hdr_01",
			File:        "video.mp4",
			Gear:        "normal_1080_0",
			QualityName: "1080P",
			Codec:       "avc",
			Width:       1080,
			Height:      1920,
			FPS:         30,
			Bitrate:     3000000,
		},
	}); err != nil {
		t.Fatal(err)
	}
	planHDR := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "video",
		TargetID:     idHDR,
		Title:        "HDR升级测试",
		CanonicalURL: "https://www.douyin.com/video/" + idHDR,
		PubTs:        1763002000,
		DurationSec:  2,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		MediaID:      "v_hdr_01",
		AssetIDs:     []string{"v_hdr_01"},
		OriginalURLs: []string{srv.URL + "/orig/403.mp4"},
		VideoURLs:    []string{srv.URL + "/cdn/hdr.mp4"},
		VideoGear:    "hdr_1080_30",
		QualityName:  "1080P",
		Codec:        "hevc",
		DynamicRange: "HDR",
		Width:        1080,
		Height:       1920,
		FPS:          30,
		Bitrate:      2600000,
		Transport:    transport,
	}
	tkHDR, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idHDR, Plan: &planHDR})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkHDR.TaskID, "completed", 8*time.Second)

	gotHDR, ok, err := libStore.GetItem("douyin:video:" + idHDR)
	if err != nil || !ok || gotHDR.DouyinVideo == nil {
		t.Fatalf("GetItem(hdr): ok=%v err=%v", ok, err)
	}
	if hdrHits.Load() != 1 || gotHDR.DouyinVideo.DynamicRange != "HDR" || gotHDR.DouyinVideo.Codec != "hevc" {
		t.Fatalf("expected SDR -> HDR transcode upgrade after original 403, hits=%d vi=%+v", hdrHits.Load(), gotHDR.DouyinVideo)
	}

	// 2a-ii. Bug #5 E2E (note video page): local FPS=0 SDR note video upgraded to HDR/30fps even when OriginalURLs returns 403.
	idNoteHDR := "7620000000000000705"
	dirNoteHDR := filepath.Join(libStore.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", idNoteHDR)
	if err := os.MkdirAll(filepath.Join(dirNoteHDR, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirNoteHDR, "images", "01.mp4"), mp4New, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(dirNoteHDR, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + idNoteHDR,
		Site:                 "douyin",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "图文视频HDR与0FPS升级",
		Desc:                 "图文视频HDR与0FPS升级",
		URL:                  "https://www.douyin.com/note/" + idNoteHDR,
		PubTs:                1763002050,
		CacheStandardVersion: library.DouyinCacheStandardVersion,
		Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
		AssetIDs:             []string{"note_hdr_01"},
		Media:                []library.MediaFile{{Role: "video", Path: "images/01.mp4", Bytes: int64(len(mp4New)), SHA256: sumHex(mp4New), Width: 1080, Height: 1920, Duration: 2}},
		NotePages: []library.NotePageRecord{{
			Index: 1, Kind: "video", MediaID: "note_hdr_01", Video: "images/01.mp4", Width: 1080, Height: 1920,
			VideoInfo: &library.DouyinVideoInfo{MediaID: "note_hdr_01", File: "images/01.mp4", Gear: "normal_1080_0", QualityName: "1080P", Codec: "avc", Width: 1080, Height: 1920, FPS: 0, Bitrate: 3000000},
		}},
	}); err != nil {
		t.Fatal(err)
	}
	beforeNoteHDRHits := hdrHits.Load()
	planNoteHDR := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "dynamic",
		TargetID:     idNoteHDR,
		Title:        "图文视频HDR与0FPS升级",
		Desc:         "图文视频HDR与0FPS升级",
		CanonicalURL: "https://www.douyin.com/note/" + idNoteHDR,
		PubTs:        1763002050,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		AssetIDs:     []string{"note_hdr_01"},
		Pages: []PlannedNotePage{
			{
				Index:        1,
				Kind:         "video",
				MediaID:      "note_hdr_01",
				VideoWidth:   1080,
				VideoHeight:  1920,
				DurationSec:  2,
				OriginalURLs: []string{srv.URL + "/orig/403.mp4"},
				VideoURLs:    []string{srv.URL + "/cdn/hdr.mp4"},
				Gear:         "hdr_1080_30",
				QualityName:  "1080P",
				Codec:        "hevc",
				DynamicRange: "HDR",
				FPS:          30,
				Bitrate:      2600000,
			},
		},
		Transport: transport,
	}
	tkNoteHDR, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idNoteHDR, Plan: &planNoteHDR})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkNoteHDR.TaskID, "completed", 8*time.Second)

	gotNoteHDR, ok, err := libStore.GetItem("douyin:dynamic:" + idNoteHDR)
	if err != nil || !ok || len(gotNoteHDR.NotePages) != 1 || gotNoteHDR.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem(note hdr): ok=%v err=%v", ok, err)
	}
	if hdrHits.Load() != beforeNoteHDRHits+1 || gotNoteHDR.NotePages[0].VideoInfo.DynamicRange != "HDR" || gotNoteHDR.NotePages[0].VideoInfo.FPS != 30 {
		t.Fatalf("expected note video SDR/0-FPS -> HDR/30fps upgrade after original 403, hits=%d->%d vi=%+v", beforeNoteHDRHits, hdrHits.Load(), gotNoteHDR.NotePages[0].VideoInfo)
	}

	// 2b. Bug #10 E2E: legacy mixed-note video page with VideoInfo==nil && localPixels==0 upgrades
	//     when OriginalURLs is absent and VideoURLs is present.
	idNil := "7620000000000000702"
	dirNil := filepath.Join(libStore.CacheDir(), "douyin", site.DouyinAuthorDir(secUID), "works", idNil)
	if err := os.MkdirAll(filepath.Join(dirNil, "images"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirNil, "images", "01.mp4"), mp4Old, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := libStore.SaveItem(dirNil, library.ItemMetadata{
		Version:              1,
		ID:                   "dynamic:" + idNil,
		Site:                 "douyin",
		Kind:                 "dynamic",
		Status:               "complete",
		Title:                "历史无VideoInfo视频页升级",
		Desc:                 "历史无VideoInfo视频页升级",
		URL:                  "https://www.douyin.com/note/" + idNil,
		PubTs:                1763002100,
		CacheStandardVersion: 3,
		Author:               library.ItemAuthor{Site: "douyin", UID: secUID, Name: "合成作者"},
		AssetIDs:             []string{"note_nil_vi_01"},
		Media:                []library.MediaFile{{Role: "video", Path: "images/01.mp4", Bytes: int64(len(mp4Old)), SHA256: sumHex(mp4Old), Width: 0, Height: 0, Duration: 2}},
		NotePages:            []library.NotePageRecord{{Index: 1, Kind: "video", MediaID: "note_nil_vi_01", Video: "images/01.mp4", Width: 0, Height: 0, VideoInfo: nil}},
	}); err != nil {
		t.Fatal(err)
	}
	planNil := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "dynamic",
		TargetID:     idNil,
		Title:        "历史无VideoInfo视频页升级",
		Desc:         "历史无VideoInfo视频页升级",
		CanonicalURL: "https://www.douyin.com/note/" + idNil,
		PubTs:        1763002100,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		AssetIDs:     []string{"note_nil_vi_01"},
		Pages: []PlannedNotePage{
			{
				Index:       1,
				Kind:        "video",
				MediaID:     "note_nil_vi_01",
				VideoWidth:  1080,
				VideoHeight: 1920,
				DurationSec: 2,
				VideoURLs:   []string{srv.URL + "/cdn/note_nil_upgrade.mp4"},
				Gear:        "normal_1080_0",
				QualityName: "1080P",
				Codec:       "avc",
				FPS:         30,
				Bitrate:     3000000,
			},
		},
		Transport: transport,
	}
	tkNil, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idNil, Plan: &planNil})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkNil.TaskID, "completed", 8*time.Second)

	gotNil, ok, err := libStore.GetItem("douyin:dynamic:" + idNil)
	if err != nil || !ok || len(gotNil.NotePages) != 1 || gotNil.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem(nil VideoInfo): ok=%v err=%v pages=%+v", ok, err, gotNil.NotePages)
	}
	if noteNilHits.Load() != 1 || gotNil.NotePages[0].VideoInfo.Width != 1080 || gotNil.NotePages[0].VideoInfo.Height != 1920 {
		t.Fatalf("expected VideoInfo==nil && localPixels==0 note video to upgrade, hits=%d vi=%+v", noteNilHits.Load(), gotNil.NotePages[0].VideoInfo)
	}

	// 2c. Bug #11 E2E: single video & note video with plan FPS/Bitrate/Codec == 0/"" persist probed MP4 metadata.
	idProbeSingle := "7620000000000000703"
	planProbeSingle := WorkDownloadPlan{
		Site:        site.Douyin,
		Kind:        "video",
		TargetID:    idProbeSingle,
		Title:       "单视频探测元信息回填",
		DurationSec: 2,
		AuthorUID:   secUID,
		AuthorName:  "合成作者",
		MediaID:     "v_probe_single_01",
		VideoURLs:   []string{srv.URL + "/cdn/probed_single.mp4"},
		QualityName: "1080P",
		Width:       1080,
		Height:      1920,
		Transport:   transport,
	}
	tkPS, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idProbeSingle, Plan: &planProbeSingle})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkPS.TaskID, "completed", 8*time.Second)

	gotPS, ok, err := libStore.GetItem("douyin:video:" + idProbeSingle)
	if err != nil || !ok || gotPS.DouyinVideo == nil {
		t.Fatalf("GetItem(probe single): ok=%v err=%v", ok, err)
	}
	if probedVidHits.Load() != 1 || gotPS.DouyinVideo.FPS != 30 || gotPS.DouyinVideo.Bitrate <= 0 || gotPS.DouyinVideo.Codec != "avc" {
		t.Fatalf("expected single video probed FPS=30, Bitrate>0, Codec=avc, got %+v", gotPS.DouyinVideo)
	}

	idProbeNote := "7620000000000000704"
	planProbeNote := WorkDownloadPlan{
		Site:         site.Douyin,
		Kind:         "dynamic",
		TargetID:     idProbeNote,
		Title:        "图文视频探测元信息回填",
		Desc:         "图文视频探测元信息回填",
		CanonicalURL: "https://www.douyin.com/note/" + idProbeNote,
		PubTs:        1763002200,
		AuthorUID:    secUID,
		AuthorName:   "合成作者",
		AssetIDs:     []string{"v_probe_note_01"},
		Pages: []PlannedNotePage{
			{
				Index:       1,
				Kind:        "video",
				MediaID:     "v_probe_note_01",
				VideoWidth:  1080,
				VideoHeight: 1920,
				DurationSec: 2,
				VideoURLs:   []string{srv.URL + "/cdn/probed_note.mp4"},
				QualityName: "1080P",
			},
		},
		Transport: transport,
	}
	tkPN, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idProbeNote, Plan: &planProbeNote})
	if err != nil {
		t.Fatal(err)
	}
	waitForTaskStatus(t, mgr, tkPN.TaskID, "completed", 8*time.Second)

	gotPN, ok, err := libStore.GetItem("douyin:dynamic:" + idProbeNote)
	if err != nil || !ok || len(gotPN.NotePages) != 1 || gotPN.NotePages[0].VideoInfo == nil {
		t.Fatalf("GetItem(probe note): ok=%v err=%v pages=%+v", ok, err, gotPN.NotePages)
	}
	nviPN := gotPN.NotePages[0].VideoInfo
	if probedNoteHits.Load() != 1 || nviPN.FPS != 30 || nviPN.Bitrate <= 0 || nviPN.Codec != "avc" {
		t.Fatalf("expected note video probed FPS=30, Bitrate>0, Codec=avc, got %+v", nviPN)
	}
}
