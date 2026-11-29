package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

func buildPatternedSynthJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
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
	return buf.Bytes()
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
	// Still photo 1024x768 > motion 640x360 (same asymmetry as real 3024x4032 still + 1080x1440 motion),
	// and smaller still 160x120 < motion 640x360 (same asymmetry as 720x960 still + 1080x1440 motion).
	largeStill := buildPatternedSynthJPEG(t, 1024, 768)
	smallStill := buildPatternedSynthJPEG(t, 160, 120)
	origMotion := buildProgressiveWithoutElst(t, true, false, 32768) // 640x360 MP4

	var origHits, fallbackHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/img/still_large.jpeg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, largeStill, "image/jpeg", 0, nil)
	})
	mux.HandleFunc("/img/still_small.jpeg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, smallStill, "image/jpeg", 0, nil)
	})
	mux.HandleFunc("/orig/lp_motion.mp4", func(w http.ResponseWriter, r *http.Request) {
		origHits.Add(1)
		serveRangeBytes(w, r, origMotion, "video/mp4", 0, nil)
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
	if origHits.Load() != 1 || fallbackHits.Load() != 0 {
		t.Fatalf("expected 1 original fetch and 0 fallback fetches, got orig=%d fallback=%d", origHits.Load(), fallbackHits.Load())
	}

	// Re-cache exact same LivePhoto -> must reuse local motion with ZERO extra fetches (no re-download loop).
	planLarge2 := planLarge
	tk2, err := mgr.EnqueueDouyinWork(context.Background(), DouyinWorkEnqueueRequest{AwemeID: idLarge, Plan: &planLarge2})
	if err != nil {
		t.Fatalf("EnqueueDouyinWork large-still LivePhoto re-cache: %v", err)
	}
	waitForTaskStatus(t, mgr, tk2.TaskID, "completed", 8*time.Second)
	if origHits.Load() != 1 || fallbackHits.Load() != 0 {
		t.Fatalf("expected local motion reused on re-cache without loop, got orig=%d fallback=%d", origHits.Load(), fallbackHits.Load())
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
