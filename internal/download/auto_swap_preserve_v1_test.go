package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
)

func sha256HexBytes292(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func makeSyntheticMP4Bytes292(t *testing.T, frames int) []byte {
	t.Helper()
	vBytes, err := BuildSyntheticVideoM4S(frames, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aBytes, err := BuildSyntheticAudioM4S(94)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	tmp := t.TempDir()
	vp := filepath.Join(tmp, "v.m4s")
	ap := filepath.Join(tmp, "a.m4s")
	out := filepath.Join(tmp, "out.mp4")
	if err := os.WriteFile(vp, vBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ap, aBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MuxDASHFiles(vp, ap, out); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestAutoSwapFallbackPreservesUnreplacedV1Files(t *testing.T) {
	t.Run("preferred_restore_and_register_with_PreservedFromV1", func(t *testing.T) {
		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
		v1A := makeSyntheticJPEG(t, 40, 30, color.RGBA{R: 200, G: 20, B: 20, A: 255})
		v1B := makeSyntheticJPEG(t, 48, 36, color.RGBA{R: 20, G: 200, B: 20, A: 255})
		v2A := makeSyntheticJPEG(t, 64, 48, color.RGBA{R: 20, G: 20, B: 200, A: 255})

		itemDir, v1Meta := setupTwoImageBilibiliDynamicItem(t, libStore, "920101", v1A, v1B)
		stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"auto292a")
		writeSwapTestFile(t, filepath.Join(stageDir, "images", "01.jpg.part"), v2A)

		// V2 manifest intentionally contains ONLY A (missing B!).
		v2Meta := v1Meta
		v2Meta.Media = []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(v2A)), SHA256: sha256HexBytes292(v2A), Width: 64, Height: 48},
		}

		saved, err := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, "", false)
		if err != nil {
			t.Fatalf("commitStagedItemSwap: %v", err)
		}

		// File A was upgraded to V2; file B MUST still exist on disk and be registered with PreservedFromV1=true.
		gotA, err := os.ReadFile(filepath.Join(itemDir, "images", "01.jpg"))
		if err != nil || !bytes.Equal(gotA, v2A) {
			t.Fatalf("images/01.jpg did not update to V2: err=%v", err)
		}
		gotB, err := os.ReadFile(filepath.Join(itemDir, "images", "02.jpg"))
		if err != nil || !bytes.Equal(gotB, v1B) {
			t.Fatalf("un-replaced V1 file images/02.jpg was deleted or altered: err=%v", err)
		}
		var mfB *library.MediaFile
		for i := range saved.Media {
			if saved.Media[i].Path == "images/02.jpg" {
				mfB = &saved.Media[i]
				break
			}
		}
		if mfB == nil {
			t.Fatalf("images/02.jpg not registered in saved.Media: %+v", saved.Media)
		}
		if !mfB.PreservedFromV1 || mfB.SHA256 != sha256HexBytes292(v1B) || mfB.Bytes != int64(len(v1B)) {
			t.Fatalf("unexpected preserved MediaFile B: %+v", *mfB)
		}
		if library.HasInterruptedSwapDirs(itemDir) {
			t.Fatalf("leftover swap temp dirs remain in %s", itemDir)
		}
	})

	t.Run("fallback_quarantine_and_notice_when_restore_fails", func(t *testing.T) {
		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
		var noticeMu sync.Mutex
		var notices []QuarantineNotice
		mgr.SetQuarantineNoticeHandler(func(n QuarantineNotice) {
			noticeMu.Lock()
			notices = append(notices, n)
			noticeMu.Unlock()
		})

		v1A := makeSyntheticJPEG(t, 40, 30, color.RGBA{R: 180, G: 40, B: 40, A: 255})
		v1B := makeSyntheticJPEG(t, 48, 36, color.RGBA{R: 40, G: 180, B: 40, A: 255})
		v2A := makeSyntheticJPEG(t, 64, 48, color.RGBA{R: 40, G: 40, B: 180, A: 255})

		itemDir, v1Meta := setupTwoImageBilibiliDynamicItem(t, libStore, "920102", v1A, v1B)
		stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"auto292b")
		writeSwapTestFile(t, filepath.Join(stageDir, "images", "01.jpg.part"), v2A)

		v2Meta := v1Meta
		v2Meta.Media = []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(v2A)), SHA256: sha256HexBytes292(v2A), Width: 64, Height: 48},
		}

		// Deterministically force restore fallback -> quarantine path (cross-platform).
		testSwapHook = func(step, src, dst string) error {
			if step == "restore_v1_fallback" && strings.HasSuffix(filepath.ToSlash(dst), "/images/02.jpg") {
				return fmt.Errorf("injected restore collision for %s", dst)
			}
			return nil
		}
		t.Cleanup(func() { testSwapHook = nil })

		_, err := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, "", false)
		testSwapHook = nil
		if err != nil {
			t.Fatalf("commitStagedItemSwap: %v", err)
		}

		noticeMu.Lock()
		gotNotices := append([]QuarantineNotice(nil), notices...)
		noticeMu.Unlock()
		if len(gotNotices) != 1 {
			t.Fatalf("expected 1 quarantine notice, got %+v", gotNotices)
		}
		n := gotNotices[0]
		if n.Source != QuarantineNoticeSourceAutoSwapFallback || !library.IsQuarantineDirName(n.QuarantineDir) ||
			len(n.Files) != 1 || n.Files[0] != "images/02.jpg" {
			t.Fatalf("unexpected quarantine notice: %+v", n)
		}
		qBytes, err := os.ReadFile(filepath.Join(itemDir, n.QuarantineDir, "images", "02.jpg"))
		if err != nil || !bytes.Equal(qBytes, v1B) {
			t.Fatalf("quarantined B bytes missing or corrupted: err=%v", err)
		}
	})

	t.Run("rollback_after_restore_preserves_both_V1_files", func(t *testing.T) {
		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
		v1A := makeSyntheticJPEG(t, 40, 30, color.RGBA{R: 120, G: 20, B: 20, A: 255})
		v1B := makeSyntheticJPEG(t, 48, 36, color.RGBA{R: 20, G: 120, B: 20, A: 255})
		v2A := makeSyntheticJPEG(t, 64, 48, color.RGBA{R: 20, G: 20, B: 120, A: 255})

		itemDir, v1Meta := setupTwoImageBilibiliDynamicItem(t, libStore, "920103", v1A, v1B)
		stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"auto292c")
		writeSwapTestFile(t, filepath.Join(stageDir, "images", "01.jpg.part"), v2A)

		v2Meta := v1Meta
		v2Meta.Media = []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(v2A)), SHA256: sha256HexBytes292(v2A), Width: 64, Height: 48},
		}

		testSwapHook = func(step, src, dst string) error {
			if step == "save_manifest" {
				return fmt.Errorf("injected SaveItem failure")
			}
			return nil
		}
		t.Cleanup(func() { testSwapHook = nil })

		if _, err := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, "", false); err == nil {
			t.Fatal("expected SaveItem failure error")
		}
		testSwapHook = nil

		gotA, err := os.ReadFile(filepath.Join(itemDir, "images", "01.jpg"))
		if err != nil || !bytes.Equal(gotA, v1A) {
			t.Fatalf("rollback failed to restore V1 A: err=%v", err)
		}
		gotB, err := os.ReadFile(filepath.Join(itemDir, "images", "02.jpg"))
		if err != nil || !bytes.Equal(gotB, v1B) {
			t.Fatalf("rollback failed to keep V1 B: err=%v", err)
		}
		if library.HasInterruptedSwapDirs(itemDir) {
			t.Fatalf("rollback left temp swap dirs in %s", itemDir)
		}
	})
}

func TestAutoSwapSameSlotFormatUpgradeCleansOldExtension(t *testing.T) {
	t.Parallel()
	mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
	var notices []QuarantineNotice
	mgr.SetQuarantineNoticeHandler(func(n QuarantineNotice) {
		notices = append(notices, n)
	})

	itemDir := filepath.Join(libStore.CacheDir(), "douyin", "aabbccddeeff", "works", "72920001")
	oldWebp := []byte("RIFF\x18\x00\x00\x00WEBPVP8 \x0c\x00\x00\x00syntheticwebp1")
	oldCoverWebp := []byte("RIFF\x18\x00\x00\x00WEBPVP8 \x0c\x00\x00\x00syntheticcov01")
	newJPG := makeSyntheticJPEG(t, 96, 72, color.RGBA{R: 50, G: 130, B: 210, A: 255})
	newCoverJPG := makeSyntheticJPEG(t, 80, 60, color.RGBA{R: 210, G: 130, B: 50, A: 255})
	vttBytes := []byte("WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nhello\n")
	srtBytes := []byte("1\n00:00:00,000 --> 00:00:01,000\nhello\n")

	writeSwapTestFile(t, filepath.Join(itemDir, "images", "01.webp"), oldWebp)
	writeSwapTestFile(t, filepath.Join(itemDir, "cover.webp"), oldCoverWebp)
	writeSwapTestFile(t, filepath.Join(itemDir, "P01.zh-CN.vtt"), vttBytes)
	writeSwapTestFile(t, filepath.Join(itemDir, "P01.zh-CN.srt"), srtBytes)

	v1Meta, err := libStore.SaveItem(itemDir, library.ItemMetadata{
		Version:  1,
		Site:     "douyin",
		Kind:     "dynamic",
		ID:       "dynamic:72920001",
		Status:   "complete",
		Title:    "Webp upgrade test",
		PubTs:    1700002920,
		CachedAt: "2026-12-01T00:00:00Z",
		Author:   library.ItemAuthor{Site: "douyin", UID: "sec_292_1", Name: "Creator"},
		Media: []library.MediaFile{
			{Role: "cover", Path: "cover.webp", Bytes: int64(len(oldCoverWebp)), SHA256: sha256HexBytes292(oldCoverWebp)},
			{Role: "image", Path: "images/01.webp", Bytes: int64(len(oldWebp)), SHA256: sha256HexBytes292(oldWebp)},
			{Role: "subtitle", Path: "P01.zh-CN.vtt", Bytes: int64(len(vttBytes)), SHA256: sha256HexBytes292(vttBytes)},
			{Role: "subtitle", Path: "P01.zh-CN.srt", Bytes: int64(len(srtBytes)), SHA256: sha256HexBytes292(srtBytes)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"fmtup292")
	writeSwapTestFile(t, filepath.Join(stageDir, "cover.jpg.part"), newCoverJPG)
	writeSwapTestFile(t, filepath.Join(stageDir, "images", "01.jpg.part"), newJPG)
	writeSwapTestFile(t, filepath.Join(stageDir, "P01.zh-CN.vtt.part"), vttBytes)

	// V2 upgrades .webp -> .jpg for cover & image, and omits .srt subtitle.
	v2Meta := v1Meta
	v2Meta.Media = []library.MediaFile{
		{Role: "cover", Path: "cover.jpg", Bytes: int64(len(newCoverJPG)), SHA256: sha256HexBytes292(newCoverJPG), Width: 80, Height: 60},
		{Role: "image", Path: "images/01.jpg", Bytes: int64(len(newJPG)), SHA256: sha256HexBytes292(newJPG), Width: 96, Height: 72},
		{Role: "subtitle", Path: "P01.zh-CN.vtt", Bytes: int64(len(vttBytes)), SHA256: sha256HexBytes292(vttBytes)},
	}

	saved, err := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, "", false)
	if err != nil {
		t.Fatalf("commitStagedItemSwap: %v", err)
	}

	// Old .webp files MUST be cleaned up (same slot upgraded to .jpg), zero quarantine notices.
	if _, err := os.Stat(filepath.Join(itemDir, "images", "01.webp")); !os.IsNotExist(err) {
		t.Fatalf("expected old images/01.webp removed after .webp->.jpg upgrade, stat=%v", err)
	}
	if _, err := os.Stat(filepath.Join(itemDir, "cover.webp")); !os.IsNotExist(err) {
		t.Fatalf("expected old cover.webp removed after .webp->.jpg upgrade, stat=%v", err)
	}
	if len(notices) != 0 {
		t.Fatalf("expected 0 quarantine notices for clean .webp->.jpg upgrade, got %+v", notices)
	}

	// New .jpg files MUST exist.
	if got, err := os.ReadFile(filepath.Join(itemDir, "images", "01.jpg")); err != nil || !bytes.Equal(got, newJPG) {
		t.Fatalf("upgraded images/01.jpg mismatch: err=%v", err)
	}
	// Distinct subtitle extension (.srt vs .vtt) MUST NOT be conflated and MUST be preserved!
	if got, err := os.ReadFile(filepath.Join(itemDir, "P01.zh-CN.srt")); err != nil || !bytes.Equal(got, srtBytes) {
		t.Fatalf("distinct subtitle P01.zh-CN.srt should have been preserved: err=%v", err)
	}
	foundSRT := false
	for _, mf := range saved.Media {
		if mf.Path == "P01.zh-CN.srt" && mf.PreservedFromV1 {
			foundSRT = true
		}
		if mf.Path == "images/01.webp" || mf.Path == "cover.webp" {
			t.Fatalf("old .webp should not remain in saved.Media: %+v", saved.Media)
		}
	}
	if !foundSRT {
		t.Fatalf("expected P01.zh-CN.srt preserved with PreservedFromV1=true: %+v", saved.Media)
	}

	// GIF slot replacement (images/02.gif -> images/02.mp4 with GIF:true) cleans up old .gif,
	// whereas a regular non-GIF video (images/03.mp4) does NOT erase a distinct images/03.jpg.
	t.Run("gif_slot_replaced_by_gif_mp4_cleans_gif_without_affecting_non_gif_roles", func(t *testing.T) {
		gifItemDir := filepath.Join(libStore.CacheDir(), "weibo", "2920099", "posts", "5929200000000099")
		oldGIF := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\x00\x00\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
		keepJPG := makeSyntheticJPEG(t, 40, 30, color.RGBA{R: 100, G: 200, B: 50, A: 255})
		gifMP4 := makeSyntheticMP4Bytes292(t, 30)
		regMP4 := makeSyntheticMP4Bytes292(t, 30)

		writeSwapTestFile(t, filepath.Join(gifItemDir, "images", "02.gif"), oldGIF)
		writeSwapTestFile(t, filepath.Join(gifItemDir, "images", "03.jpg"), keepJPG)
		v1, err := libStore.SaveItem(gifItemDir, library.ItemMetadata{
			Version: 1, Site: "weibo", Kind: "dynamic", ID: "dynamic:5929200000000099", Status: "complete",
			Title: "GIF MP4 slot swap", PubTs: 1763802999, CachedAt: "2026-12-01T00:00:00Z",
			Author: library.ItemAuthor{Site: "weibo", UID: "2920099", Name: "SynthGIF"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/02.gif", GIF: true, Bytes: int64(len(oldGIF)), SHA256: sha256HexBytes292(oldGIF)},
				{Role: "image", Path: "images/03.jpg", Bytes: int64(len(keepJPG)), SHA256: sha256HexBytes292(keepJPG), Width: 40, Height: 30},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		stDir := filepath.Join(gifItemDir, library.SwapStageDirPrefix+"gifmp4")
		writeSwapTestFile(t, filepath.Join(stDir, "images", "02.mp4.part"), gifMP4)
		writeSwapTestFile(t, filepath.Join(stDir, "images", "03.mp4.part"), regMP4)
		v2 := v1
		v2.Media = []library.MediaFile{
			{Role: "video", Path: "images/02.mp4", GIF: true, Bytes: int64(len(gifMP4)), SHA256: sha256HexBytes292(gifMP4)},
			{Role: "video", Path: "images/03.mp4", GIF: false, Bytes: int64(len(regMP4)), SHA256: sha256HexBytes292(regMP4)},
		}

		got, err := mgr.commitStagedItemSwap(gifItemDir, v1, true, v2, stDir, "", false)
		if err != nil {
			t.Fatalf("commitStagedItemSwap: %v", err)
		}
		if _, err := os.Stat(filepath.Join(gifItemDir, "images", "02.gif")); !os.IsNotExist(err) {
			t.Fatalf("replaced images/02.gif should be removed when replaced by GIF MP4, stat=%v", err)
		}
		if raw3, err := os.ReadFile(filepath.Join(gifItemDir, "images", "03.jpg")); err != nil || !bytes.Equal(raw3, keepJPG) {
			t.Fatalf("non-GIF images/03.jpg must NOT be deleted when only non-GIF video images/03.mp4 is staged: err=%v", err)
		}
		found03 := false
		for _, mf := range got.Media {
			if mf.Path == "images/02.gif" {
				t.Fatalf("replaced images/02.gif should not remain in manifest: %+v", got.Media)
			}
			if mf.Path == "images/03.jpg" && mf.PreservedFromV1 {
				found03 = true
			}
		}
		if !found03 {
			t.Fatalf("expected images/03.jpg preserved with PreservedFromV1=true: %+v", got.Media)
		}
	})
}

func TestAutoSwapManualModesAndForceOverwriteUnchanged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name           string
		mode           string
		forceOverwrite bool
		wantArchive    bool
	}{
		{name: "use_remote", mode: ConflictResolveUseRemote, forceOverwrite: false, wantArchive: false},
		{name: "keep_both", mode: ConflictResolveKeepBoth, forceOverwrite: false, wantArchive: true},
		{name: "force_overwrite", mode: "", forceOverwrite: true, wantArchive: false},
	}

	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
			v1A := makeSyntheticJPEG(t, 40, 30, color.RGBA{R: 200, G: 40, B: 40, A: 255})
			v1B := makeSyntheticJPEG(t, 40, 30, color.RGBA{R: 40, G: 200, B: 40, A: 255})
			v2A := makeSyntheticJPEG(t, 64, 48, color.RGBA{R: 40, G: 40, B: 200, A: 255})

			itemDir, v1Meta := setupTwoImageBilibiliDynamicItem(t, libStore, fmt.Sprintf("92030%d", idx), v1A, v1B)
			stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"manual292")
			writeSwapTestFile(t, filepath.Join(stageDir, "images", "01.jpg.part"), v2A)

			v2Meta := v1Meta
			v2Meta.Media = []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: int64(len(v2A)), SHA256: sha256HexBytes292(v2A), Width: 64, Height: 48},
			}

			saved, err := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, tc.mode, tc.forceOverwrite)
			if err != nil {
				t.Fatalf("commitStagedItemSwap(%s): %v", tc.name, err)
			}
			if len(saved.Media) != 1 || saved.Media[0].Path != "images/01.jpg" {
				t.Fatalf("%s: expected only V2 images/01.jpg in saved.Media, got %+v", tc.name, saved.Media)
			}
			if _, err := os.Stat(filepath.Join(itemDir, "images", "02.jpg")); !os.IsNotExist(err) {
				t.Fatalf("%s: expected V1-only images/02.jpg removed from live dir, stat=%v", tc.name, err)
			}
			if tc.wantArchive {
				allKeys, _ := libStore.AllItemKeys()
				foundArch := false
				for _, k := range allKeys {
					if strings.Contains(k, "__v1-") {
						archItem, ok, _ := libStore.GetItem(k)
						if ok && archItem.ArchivedOf == v1Meta.ItemKey {
							gotB, bErr := os.ReadFile(filepath.Join(archItem.ItemDir, "images", "02.jpg"))
							if bErr != nil || !bytes.Equal(gotB, v1B) {
								t.Fatalf("keep_both archive missing V1 B: err=%v", bErr)
							}
							foundArch = true
						}
					}
				}
				if !foundArch {
					t.Fatalf("keep_both did not create independent V1 archive (keys=%v)", allKeys)
				}
			}
		})
	}
}

func TestHashMismatchedValidLocalMediaProtectedAcrossRemoteFailureAndReplacement(t *testing.T) {
	t.Parallel()
	validImgA := makeSyntheticJPEG(t, 80, 60, color.RGBA{R: 30, G: 110, B: 220, A: 255})
	origImgB := makeSyntheticJPEG(t, 80, 60, color.RGBA{R: 220, G: 110, B: 30, A: 255})
	editedImgB := makeSyntheticJPEG(t, 60, 80, color.RGBA{R: 90, G: 210, B: 90, A: 255}) // user rotated/edited B!
	remoteNewB := makeSyntheticJPEG(t, 120, 90, color.RGBA{R: 180, G: 30, B: 180, A: 255})
	placeholderGIF := syntheticWeiboPlaceholderGIF480x360(t)

	var remoteModeMu sync.Mutex
	remoteBMode := "404" // "404" | "placeholder" | "valid"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/a.jpg":
			serveRangeBytes(w, r, validImgA, "image/jpeg", 0, nil)
		case "/media/b.jpg":
			remoteModeMu.Lock()
			mode := remoteBMode
			remoteModeMu.Unlock()
			switch mode {
			case "404":
				http.NotFound(w, r)
			case "placeholder":
				serveRangeBytes(w, r, placeholderGIF, "image/gif", 0, nil)
			case "valid":
				serveRangeBytes(w, r, remoteNewB, "image/jpeg", 0, nil)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	setRemoteMode := func(mode string) {
		remoteModeMu.Lock()
		remoteBMode = mode
		remoteModeMu.Unlock()
	}

	seedTwoImageWeiboWithEditedB := func(t *testing.T, libStore *library.Store, postID string) string {
		t.Helper()
		dir := filepath.Join(libStore.CacheDir(), "weibo", "2920001", "posts", postID)
		writeSwapTestFile(t, filepath.Join(dir, "images", "01.jpg"), validImgA)
		writeSwapTestFile(t, filepath.Join(dir, "images", "02.jpg"), origImgB)
		_, err := libStore.SaveItem(dir, library.ItemMetadata{
			Version:  1,
			Site:     "weibo",
			Kind:     "dynamic",
			ID:       "dynamic:" + postID,
			Status:   "complete",
			Title:    "Edited B post " + postID,
			PubTs:    1763802920,
			CachedAt: "2026-12-01T00:00:00Z",
			Author:   library.ItemAuthor{Site: "weibo", UID: "2920001", Name: "Synth292"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: int64(len(validImgA)), SHA256: sha256HexBytes292(validImgA), Width: 80, Height: 60},
				{Role: "image", Path: "images/02.jpg", Bytes: int64(len(origImgB)), SHA256: sha256HexBytes292(origImgB), Width: 80, Height: 60},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "wb_a_01", Image: "images/01.jpg", Width: 80, Height: 60},
				{Index: 2, Kind: "image", MediaID: "wb_b_02", Image: "images/02.jpg", Width: 80, Height: 60},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		// User edits/rotates images/02.jpg in place -> SHA-256 now mismatches item.json!
		writeSwapTestFile(t, filepath.Join(dir, "images", "02.jpg"), editedImgB)
		return dir
	}

	makeWeiboTwoPagePlan := func(postID string) WorkDownloadPlan {
		return WorkDownloadPlan{
			Site:       site.Weibo,
			Kind:       "dynamic",
			TargetID:   postID,
			AuthorUID:  "2920001",
			AuthorName: "Synth292",
			Title:      "Edited B post " + postID,
			Transport:  localhostTransport(site.Weibo),
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "wb_a_01", Width: 80, Height: 60, ImageURLs: []string{srv.URL + "/media/a.jpg"}},
				{Index: 2, Kind: "image", MediaID: "wb_b_02", Width: 80, Height: 60, ImageURLs: []string{srv.URL + "/media/b.jpg"}},
			},
		}
	}

	t.Run("edited_B_remote_404_preserves_B_untouched", func(t *testing.T) {
		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
		mgr.SetImageCDNFallbackProviders(nil)
		planner := newFakeGenericWorkPlanner(site.Weibo)
		mgr.RegisterWorkPlanner(planner)
		startCtx, startCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer startCancel()
		if err := mgr.Start(startCtx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		const postID = "5929200000000001"
		dir := seedTwoImageWeiboWithEditedB(t, libStore, postID)
		setRemoteMode("404")
		planner.setPlan(postID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
			return makeWeiboTwoPagePlan(postID), nil
		})

		ctx := context.Background()
		tk, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: postID, Source: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		_ = waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)

		gotB, err := os.ReadFile(filepath.Join(dir, "images", "02.jpg"))
		if err != nil || !bytes.Equal(gotB, editedImgB) {
			t.Fatalf("edited images/02.jpg was deleted or overwritten on 404: err=%v", err)
		}
		meta, ok, _ := libStore.GetItem("weibo:dynamic:" + postID)
		if !ok {
			t.Fatal("item missing after recache")
		}
		foundB := false
		for _, mf := range meta.Media {
			if mf.Path == "images/02.jpg" {
				foundB = true
				if mf.SHA256 != sha256HexBytes292(editedImgB) || !mf.LocallyModified {
					t.Fatalf("expected preserved B with real SHA256 & LocallyModified=true, got %+v", mf)
				}
			}
		}
		if !foundB {
			t.Fatalf("images/02.jpg missing from manifest: %+v", meta.Media)
		}
	})

	t.Run("edited_B_remote_placeholder_preserves_B_untouched", func(t *testing.T) {
		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
		mgr.SetImageCDNFallbackProviders(nil)
		planner := newFakeGenericWorkPlanner(site.Weibo)
		mgr.RegisterWorkPlanner(planner)
		startCtx, startCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer startCancel()
		if err := mgr.Start(startCtx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		const postID = "5929200000000002"
		dir := seedTwoImageWeiboWithEditedB(t, libStore, postID)
		setRemoteMode("placeholder")
		planner.setPlan(postID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
			return makeWeiboTwoPagePlan(postID), nil
		})

		ctx := context.Background()
		tk, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: postID, Source: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		_ = waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)

		gotB, err := os.ReadFile(filepath.Join(dir, "images", "02.jpg"))
		if err != nil || !bytes.Equal(gotB, editedImgB) {
			t.Fatalf("edited images/02.jpg was deleted or overwritten on placeholder GIF: err=%v", err)
		}
	})

	t.Run("edited_B_remote_valid_replacement_quarantines_old_B_before_replace", func(t *testing.T) {
		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
		mgr.SetImageCDNFallbackProviders(nil)
		planner := newFakeGenericWorkPlanner(site.Weibo)
		mgr.RegisterWorkPlanner(planner)
		startCtx, startCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer startCancel()
		if err := mgr.Start(startCtx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		var noticeMu sync.Mutex
		var notices []QuarantineNotice
		mgr.SetQuarantineNoticeHandler(func(n QuarantineNotice) {
			noticeMu.Lock()
			notices = append(notices, n)
			noticeMu.Unlock()
		})

		const postID = "5929200000000003"
		dir := seedTwoImageWeiboWithEditedB(t, libStore, postID)
		setRemoteMode("valid")
		planner.setPlan(postID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
			return makeWeiboTwoPagePlan(postID), nil
		})

		ctx := context.Background()
		tk, err := mgr.EnqueueWeiboWork(ctx, WeiboWorkEnqueueRequest{TargetID: postID, Source: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
		if done.Status != "completed" {
			t.Fatalf("expected completed task, got %q (%q)", done.Status, done.ErrorMessage)
		}

		// Live images/02.jpg should now be the valid remote replacement.
		gotLiveB, err := os.ReadFile(filepath.Join(dir, "images", "02.jpg"))
		if err != nil || !bytes.Equal(gotLiveB, remoteNewB) {
			t.Fatalf("live images/02.jpg did not update to remoteNewB: err=%v", err)
		}

		// Old edited B MUST have been quarantined (NOT deleted) with a notice!
		noticeMu.Lock()
		gotNotices := append([]QuarantineNotice(nil), notices...)
		noticeMu.Unlock()
		if len(gotNotices) != 1 {
			t.Fatalf("expected 1 quarantine notice for locally-modified B, got %+v", gotNotices)
		}
		n := gotNotices[0]
		if n.Source != QuarantineNoticeSourceLocallyModified || !library.IsQuarantineDirName(n.QuarantineDir) ||
			len(n.Files) != 1 || n.Files[0] != "images/02.jpg" {
			t.Fatalf("unexpected quarantine notice: %+v", n)
		}
		qBytes, err := os.ReadFile(filepath.Join(dir, n.QuarantineDir, "images", "02.jpg"))
		if err != nil || !bytes.Equal(qBytes, editedImgB) {
			t.Fatalf("quarantined edited B missing or corrupted: err=%v", err)
		}
	})

	t.Run("single_edited_MP4_remote_404_and_valid_replacement", func(t *testing.T) {
		mp4Orig := makeSyntheticMP4Bytes292(t, 30)
		mp4Edited := makeSyntheticMP4Bytes292(t, 45)
		mp4New := makeSyntheticMP4Bytes292(t, 60)

		var vidModeMu sync.Mutex
		vidMode := "404"
		vidSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			vidModeMu.Lock()
			mode := vidMode
			vidModeMu.Unlock()
			if mode == "valid" {
				serveRangeBytes(w, r, mp4New, "video/mp4", 0, nil)
				return
			}
			http.NotFound(w, r)
		}))
		defer vidSrv.Close()

		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
		var noticeMu sync.Mutex
		var notices []QuarantineNotice
		mgr.SetQuarantineNoticeHandler(func(n QuarantineNotice) {
			noticeMu.Lock()
			notices = append(notices, n)
			noticeMu.Unlock()
		})
		planner := newFakeGenericWorkPlanner(site.Weibo)
		mgr.RegisterWorkPlanner(planner)
		startCtx, startCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer startCancel()
		if err := mgr.Start(startCtx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		const vidID = "5929200000000004"
		dir := filepath.Join(libStore.CacheDir(), "weibo", "2920001", "posts", vidID)
		writeSwapTestFile(t, filepath.Join(dir, "video.mp4"), mp4Orig)
		_, err := libStore.SaveItem(dir, library.ItemMetadata{
			Version:  1,
			Site:     "weibo",
			Kind:     "dynamic",
			ID:       "dynamic:" + vidID,
			Status:   "complete",
			Title:    "Edited single MP4",
			PubTs:    1763802924,
			CachedAt: "2026-12-01T00:00:00Z",
			Author:   library.ItemAuthor{Site: "weibo", UID: "2920001", Name: "Synth292"},
			Media: []library.MediaFile{
				{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Orig)), SHA256: sha256HexBytes292(mp4Orig), Width: 640, Height: 360, Duration: 1},
			},
			DouyinVideo: &library.DouyinVideoInfo{
				MediaID: "wb_vid_292", File: "video.mp4", Width: 640, Height: 360, Codec: "avc", FPS: 30,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		// User edits video.mp4 on disk -> valid MP4 with different SHA-256!
		writeSwapTestFile(t, filepath.Join(dir, "video.mp4"), mp4Edited)

		planner.setPlan(vidID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
			return WorkDownloadPlan{
				Site: site.Weibo, Kind: "video", TargetID: vidID, MediaID: "wb_vid_292",
				AuthorUID: "2920001", AuthorName: "Synth292", Title: "Edited single MP4",
				DurationSec: 2, Width: 640, Height: 360, Codec: "avc", FPS: 30,
				VideoURLs: []string{vidSrv.URL + "/vid.mp4"},
				Transport: localhostTransport(site.Weibo),
			}, nil
		})

		// First: remote returns 404 -> edited video.mp4 MUST NOT be deleted!
		tk1, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: vidID, Source: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		_ = waitForTaskTerminal(t, mgr, tk1.TaskID, 10*time.Second)
		gotAfter404, err := os.ReadFile(filepath.Join(dir, "video.mp4"))
		if err != nil || !bytes.Equal(gotAfter404, mp4Edited) {
			t.Fatalf("edited video.mp4 lost on remote 404: err=%v", err)
		}

		// Reset item.json SHA-256 to mp4Orig so remote valid replacement triggers quarantine.
		vidModeMu.Lock()
		vidMode = "valid"
		vidModeMu.Unlock()
		metaBeforeReplace, _, _ := libStore.GetItem("weibo:dynamic:" + vidID)
		metaBeforeReplace.Media[0].SHA256 = sha256HexBytes292(mp4Orig)
		metaBeforeReplace.Media[0].Bytes = int64(len(mp4Orig))
		metaBeforeReplace.Media[0].LocallyModified = false
		if _, err := libStore.SaveItem(dir, metaBeforeReplace); err != nil {
			t.Fatal(err)
		}
		writeSwapTestFile(t, filepath.Join(dir, "video.mp4"), mp4Edited)

		tk2, err := mgr.EnqueueWeiboWork(context.Background(), WeiboWorkEnqueueRequest{TargetID: vidID, Source: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		done2 := waitForTaskTerminal(t, mgr, tk2.TaskID, 10*time.Second)
		if done2.Status != "completed" {
			t.Fatalf("expected completed MP4 replace, got %q (%q)", done2.Status, done2.ErrorMessage)
		}
		gotLive, err := os.ReadFile(filepath.Join(dir, "video.mp4"))
		if err != nil || !bytes.Equal(gotLive, mp4New) {
			t.Fatalf("video.mp4 not updated to mp4New: err=%v", err)
		}
		noticeMu.Lock()
		gotNotices := append([]QuarantineNotice(nil), notices...)
		noticeMu.Unlock()
		if len(gotNotices) != 1 || gotNotices[0].Source != QuarantineNoticeSourceLocallyModified {
			t.Fatalf("expected 1 locally_modified_replace notice for MP4, got %+v", gotNotices)
		}
		qMP4, err := os.ReadFile(filepath.Join(dir, gotNotices[0].QuarantineDir, "video.mp4"))
		if err != nil || !bytes.Equal(qMP4, mp4Edited) {
			t.Fatalf("quarantined edited MP4 missing or corrupted: err=%v", err)
		}
	})

	t.Run("douyin_video_cover_never_silently_dropped_when_edited_and_no_remote_cover", func(t *testing.T) {
		mp4Bytes := makeSyntheticMP4Bytes292(t, 30)
		origCover := makeSyntheticJPEG(t, 48, 36, color.RGBA{R: 150, G: 50, B: 50, A: 255})
		editedCover := makeSyntheticJPEG(t, 36, 48, color.RGBA{R: 50, G: 150, B: 200, A: 255})

		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
		const awemeID = "7292000000000009"
		dir := filepath.Join(libStore.CacheDir(), "douyin", "112233445566", "works", awemeID)
		writeSwapTestFile(t, filepath.Join(dir, "cover.jpg"), origCover)
		writeSwapTestFile(t, filepath.Join(dir, "video.mp4"), mp4Bytes)

		v1Meta, err := libStore.SaveItem(dir, library.ItemMetadata{
			Version:  1,
			Site:     "douyin",
			Kind:     "video",
			ID:       "video:" + awemeID,
			Status:   "complete",
			Title:    "Douyin edited cover",
			PubTs:    1763802929,
			CachedAt: "2026-12-01T00:00:00Z",
			Author:   library.ItemAuthor{Site: "douyin", UID: "sec_dy_292", Name: "DyCreator"},
			Media: []library.MediaFile{
				{Role: "cover", Path: "cover.jpg", Bytes: int64(len(origCover)), SHA256: sha256HexBytes292(origCover), Width: 48, Height: 36},
				{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: sha256HexBytes292(mp4Bytes), Width: 640, Height: 360, Duration: 1},
			},
			DouyinVideo: &library.DouyinVideoInfo{
				MediaID: "dy_vid_292", File: "video.mp4", Width: 640, Height: 360, Codec: "avc", FPS: 30,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		// User edits cover.jpg in place -> hash mismatch!
		writeSwapTestFile(t, filepath.Join(dir, "cover.jpg"), editedCover)

		// Stage ONLY video.mp4 (simulating copyLocalMediaToStageAs skipped/failed for cover.jpg).
		stageDir := filepath.Join(dir, library.SwapStageDirPrefix+"dycov292")
		writeSwapTestFile(t, filepath.Join(stageDir, "video.mp4.part"), mp4Bytes)
		v2Meta := v1Meta
		v2Meta.Media = []library.MediaFile{
			{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: sha256HexBytes292(mp4Bytes), Width: 640, Height: 360, Duration: 1},
		}

		saved, err := mgr.commitStagedItemSwap(dir, v1Meta, true, v2Meta, stageDir, "", false)
		if err != nil {
			t.Fatalf("commitStagedItemSwap: %v", err)
		}
		gotCov, err := os.ReadFile(filepath.Join(dir, "cover.jpg"))
		if err != nil || !bytes.Equal(gotCov, editedCover) {
			t.Fatalf("edited cover.jpg was dropped: err=%v", err)
		}
		foundCov := false
		for _, mf := range saved.Media {
			if mf.Path == "cover.jpg" {
				foundCov = true
				if !mf.PreservedFromV1 || !mf.LocallyModified || mf.SHA256 != sha256HexBytes292(editedCover) || mf.Width != 36 || mf.Height != 48 {
					t.Fatalf("unexpected preserved cover MediaFile: %+v", mf)
				}
			}
		}
		if !foundCov {
			t.Fatalf("cover.jpg not registered in saved.Media: %+v", saved.Media)
		}
	})

	t.Run("already_flagged_LocallyModified_quarantined_on_auto_replace", func(t *testing.T) {
		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 2)
		var notices []QuarantineNotice
		mgr.SetQuarantineNoticeHandler(func(n QuarantineNotice) {
			notices = append(notices, n)
		})

		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "1001", "dynamics", "920401")
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "01.jpg"), editedImgB)
		v1Meta, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "dynamic", ID: "920401", Status: "complete",
			Title: "Flagged LocallyModified item", PubTs: 1700004001, CachedAt: "2026-12-01T00:00:00Z",
			Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "Creator"},
			Media: []library.MediaFile{
				{
					Role: "image", Path: "images/01.jpg",
					Bytes: int64(len(editedImgB)), SHA256: sha256HexBytes292(editedImgB),
					Width: 60, Height: 80, LocallyModified: true,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"lmrep292")
		writeSwapTestFile(t, filepath.Join(stageDir, "images", "01.jpg.part"), remoteNewB)
		v2Meta := v1Meta
		v2Meta.Media = []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Bytes: int64(len(remoteNewB)), SHA256: sha256HexBytes292(remoteNewB), Width: 120, Height: 90},
		}

		if _, err := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, "", false); err != nil {
			t.Fatalf("commitStagedItemSwap: %v", err)
		}
		if len(notices) != 1 || notices[0].Source != QuarantineNoticeSourceLocallyModified {
			t.Fatalf("expected locally_modified_replace notice, got %+v", notices)
		}
		qBytes, err := os.ReadFile(filepath.Join(itemDir, notices[0].QuarantineDir, "images", "01.jpg"))
		if err != nil || !bytes.Equal(qBytes, editedImgB) {
			t.Fatalf("quarantined edited image missing: err=%v", err)
		}
	})

	t.Run("single_edited_image_only_item_remote_404_refused", func(t *testing.T) {
		mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 1)
		mgr.SetImageCDNFallbackProviders(nil)
		planner := newFakeGenericWorkPlanner(site.Weibo)
		mgr.RegisterWorkPlanner(planner)
		startCtx, startCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer startCancel()
		if err := mgr.Start(startCtx); err != nil {
			t.Fatal(err)
		}
		defer mgr.Stop()

		const postID = "5929200000000005"
		dir := filepath.Join(libStore.CacheDir(), "weibo", "2920001", "posts", postID)
		writeSwapTestFile(t, filepath.Join(dir, "images", "01.jpg"), origImgB)
		_, err := libStore.SaveItem(dir, library.ItemMetadata{
			Version: 1, Site: "weibo", Kind: "dynamic", ID: "dynamic:" + postID, Status: "complete",
			Title: "Single edited image", PubTs: 1763802925, CachedAt: "2026-12-01T00:00:00Z",
			Author: library.ItemAuthor{Site: "weibo", UID: "2920001", Name: "Synth292"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: int64(len(origImgB)), SHA256: sha256HexBytes292(origImgB), Width: 80, Height: 60},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "wb_only_01", Image: "images/01.jpg", Width: 80, Height: 60},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		writeSwapTestFile(t, filepath.Join(dir, "images", "01.jpg"), editedImgB)

		// Remote returns empty/unavailable media -> must trigger ErrRemoteDegradedRefused!
		planner.setPlan(postID, func(_ context.Context, _ int) (WorkDownloadPlan, error) {
			return WorkDownloadPlan{
				Site: site.Weibo, Kind: "dynamic", TargetID: postID,
				AuthorUID: "2920001", AuthorName: "Synth292", Title: "Single edited image",
				Transport: localhostTransport(site.Weibo),
			}, nil
		})
		tk, err := mgr.EnqueueWeiboWork(startCtx, WeiboWorkEnqueueRequest{TargetID: postID, Source: "manual"})
		if err != nil {
			t.Fatal(err)
		}
		waitErr := mgr.WaitTasks(startCtx, tk.TaskID)
		if !errors.Is(waitErr, ErrRemoteDegradedRefused) {
			t.Fatalf("WaitTasks err = %v, want ErrRemoteDegradedRefused", waitErr)
		}
		got, err := os.ReadFile(filepath.Join(dir, "images", "01.jpg"))
		if err != nil || !bytes.Equal(got, editedImgB) {
			t.Fatalf("single edited image was modified/deleted: err=%v", err)
		}
	})
}

// TestSaveVideoCoverSameExtLocallyModifiedQuarantinesBeforeReplace verifies
// that an in-place same-extension Bilibili cover upgrade (cover.jpg -> cover.jpg)
// quarantines a LocallyModified cover into .trace-quarantine-* with a
// locally_modified_replace notice before overwriting, and aborts overwrite
// leaving the original cover untouched when quarantine fails.
func TestSaveVideoCoverSameExtLocallyModifiedQuarantinesBeforeReplace(t *testing.T) {
	oldCover := makeSyntheticJPEG(t, 480, 270, color.RGBA{R: 180, G: 60, B: 40, A: 255})
	newCover := makeSyntheticJPEG(t, 1280, 720, color.RGBA{R: 40, G: 120, B: 220, A: 255})

	mux := http.NewServeMux()
	mux.HandleFunc("/bfs/archive/cover292.jpg", func(w http.ResponseWriter, r *http.Request) {
		serveRangeBytes(w, r, newCover, "image/jpeg", 0, nil)
	})

	t.Run("same_ext_upgrade_quarantines_locally_modified_cover", func(t *testing.T) {
		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		var notices []QuarantineNotice
		mgr.SetQuarantineNoticeHandler(func(n QuarantineNotice) {
			notices = append(notices, n)
		})

		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "1001", "videos", "BV1Cov292AA1")
		writeSwapTestFile(t, filepath.Join(itemDir, "cover.jpg"), oldCover)
		meta, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "video", ID: "BV1Cov292AA1", Status: "complete",
			Title: "LocallyModified cover upgrade", PubTs: 1700005001, CachedAt: "2026-12-01T00:00:00Z",
			Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "Creator"},
			Media: []library.MediaFile{
				{
					Role: "cover", Path: "cover.jpg",
					Bytes: int64(len(oldCover)), SHA256: sha256HexBytes292(oldCover),
					Source: srv.URL + "/bfs/archive/cover292.jpg@480w_270h.jpg",
					Width:  480, Height: 270, LocallyModified: true,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		tk := &Task{
			Site:     "bilibili",
			Kind:     "video",
			TargetID: "BV1Cov292AA1",
			ItemKey:  meta.ItemKey,
			ItemDir:  itemDir,
			Source:   "manual",
		}
		cfg := settings.DownloadSettings{SaveCover: true}
		if err := mgr.saveVideoCover(context.Background(), tk, &meta, srv.URL+"/bfs/archive/cover292.jpg", cfg); err != nil {
			t.Fatalf("saveVideoCover: %v", err)
		}

		// Live cover.jpg is now the upgraded full-res cover.
		gotLive, err := os.ReadFile(filepath.Join(itemDir, "cover.jpg"))
		if err != nil || !bytes.Equal(gotLive, newCover) {
			t.Fatalf("upgraded cover.jpg mismatch: err=%v len=%d want=%d", err, len(gotLive), len(newCover))
		}
		// Old LocallyModified cover was quarantined (NEVER deleted) with notice.
		if len(notices) != 1 || notices[0].Source != QuarantineNoticeSourceLocallyModified {
			t.Fatalf("expected 1 locally_modified_replace notice, got %+v", notices)
		}
		if len(notices[0].Files) != 1 || notices[0].Files[0] != "cover.jpg" {
			t.Fatalf("unexpected quarantined files in notice: %+v", notices[0])
		}
		qBytes, err := os.ReadFile(filepath.Join(itemDir, notices[0].QuarantineDir, "cover.jpg"))
		if err != nil || !bytes.Equal(qBytes, oldCover) {
			t.Fatalf("quarantined old cover missing or corrupted: err=%v", err)
		}
	})

	t.Run("same_ext_upgrade_aborts_overwrite_when_quarantine_fails", func(t *testing.T) {
		mgr, libStore, srv := setupDownloadEnv(t, mux, 1)
		var notices []QuarantineNotice
		mgr.SetQuarantineNoticeHandler(func(n QuarantineNotice) {
			notices = append(notices, n)
		})

		itemDir := filepath.Join(libStore.CacheDir(), "bilibili", "1001", "videos", "BV1Cov292AA2")
		writeSwapTestFile(t, filepath.Join(itemDir, "cover.jpg"), oldCover)
		meta, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "video", ID: "BV1Cov292AA2", Status: "complete",
			Title: "Quarantine failure keeps cover", PubTs: 1700005002, CachedAt: "2026-12-01T00:00:00Z",
			Author: library.ItemAuthor{Mid: 1001, UID: "1001", Name: "Creator"},
			Media: []library.MediaFile{
				{
					Role: "cover", Path: "cover.jpg",
					Bytes: int64(len(oldCover)), SHA256: sha256HexBytes292(oldCover),
					Source: srv.URL + "/bfs/archive/cover292.jpg@480w_270h.jpg",
					Width:  480, Height: 270, LocallyModified: true,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		prevHook := testSwapHook
		testSwapHook = func(stage, _, _ string) error {
			if stage == "quarantine_locally_modified" {
				return errors.New("simulated quarantine failure")
			}
			return nil
		}
		defer func() { testSwapHook = prevHook }()

		tk := &Task{
			Site:     "bilibili",
			Kind:     "video",
			TargetID: "BV1Cov292AA2",
			ItemKey:  meta.ItemKey,
			ItemDir:  itemDir,
			Source:   "manual",
		}
		cfg := settings.DownloadSettings{SaveCover: true}
		if err := mgr.saveVideoCover(context.Background(), tk, &meta, srv.URL+"/bfs/archive/cover292.jpg", cfg); err != nil {
			t.Fatalf("saveVideoCover should retain existing cover cleanly on upgrade quarantine failure, got err=%v", err)
		}

		gotLive, err := os.ReadFile(filepath.Join(itemDir, "cover.jpg"))
		if err != nil || !bytes.Equal(gotLive, oldCover) {
			t.Fatalf("original locally-modified cover was overwritten despite quarantine failure: err=%v len=%d", err, len(gotLive))
		}
		if len(notices) != 0 {
			t.Fatalf("expected 0 notices when quarantine failed, got %+v", notices)
		}
	})
}

// TestAutoSwapFallbackPreservesMixedVideoNotePagePrimaryDimensions verifies that
// when V2 omits a mixed video NotePage (or live photo NotePage) and v1Meta.Media
// lists cover before video (or motion before still image), commitStagedItemSwap's
// automatic fallback restores both files while preserving primary-slot dimensions
// on NotePageRecord.Width/Height (and syncing VideoInfo for locally modified video).
func TestAutoSwapFallbackPreservesMixedVideoNotePagePrimaryDimensions(t *testing.T) {
	t.Parallel()
	mgr, libStore, _ := setupDownloadEnv(t, http.NewServeMux(), 1)

	imgA := makeSyntheticJPEG(t, 100, 80, color.RGBA{R: 30, G: 90, B: 180, A: 255})
	vidCover := makeSyntheticJPEG(t, 640, 360, color.RGBA{R: 100, G: 100, B: 100, A: 255})
	vidMP4 := makeSyntheticMP4Bytes292(t, 30)
	editedVidMP4 := makeSyntheticMP4Bytes292(t, 45)
	liveStill := makeSyntheticJPEG(t, 300, 400, color.RGBA{R: 80, G: 180, B: 120, A: 255})
	liveMotion := makeSyntheticMP4Bytes292(t, 20)

	t.Run("cover_before_video_preserves_video_dims_and_live_motion_before_still_preserves_still_dims", func(t *testing.T) {
		itemDir := filepath.Join(libStore.CacheDir(), "weibo", "2920050", "posts", "5929200000000050")
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "01.jpg"), imgA)
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "02.jpg"), vidCover)
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "02.mp4"), vidMP4)
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "03_live.mp4"), liveMotion)
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "03.jpg"), liveStill)

		v1Meta, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, Site: "weibo", Kind: "dynamic", ID: "dynamic:5929200000000050", Status: "complete",
			Title: "Mixed video + live photo fallback", PubTs: 1763802950, CachedAt: "2026-12-01T00:00:00Z",
			Author: library.ItemAuthor{Site: "weibo", UID: "2920050", Name: "Synth292"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgA)), SHA256: sha256HexBytes292(imgA), Width: 100, Height: 80},
				// Cover intentionally precedes video, matching real site download order.
				{Role: "cover", Path: "images/02.jpg", Bytes: int64(len(vidCover)), SHA256: sha256HexBytes292(vidCover), Width: 640, Height: 360},
				{Role: "video", Path: "images/02.mp4", Bytes: int64(len(vidMP4)), SHA256: sha256HexBytes292(vidMP4), Width: 1920, Height: 1080, Duration: 10},
				// Motion intentionally precedes still image.
				{Role: "motion", Path: "images/03_live.mp4", Bytes: int64(len(liveMotion)), SHA256: sha256HexBytes292(liveMotion), Width: 720, Height: 960, Duration: 2},
				{Role: "image", Path: "images/03.jpg", Bytes: int64(len(liveStill)), SHA256: sha256HexBytes292(liveStill), Width: 300, Height: 400},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "m1", Image: "images/01.jpg", Width: 100, Height: 80},
				{
					Index: 2, Kind: "video", MediaID: "m2",
					Cover: "images/02.jpg", Video: "images/02.mp4",
					Width: 1920, Height: 1080, Duration: 10,
					VideoInfo: &library.DouyinVideoInfo{File: "images/02.mp4", Width: 1920, Height: 1080, Codec: "avc"},
				},
				{
					Index: 3, Kind: "live", MediaID: "m3",
					Image: "images/03.jpg", Motion: "images/03_live.mp4",
					Width: 300, Height: 400, Duration: 2,
					VideoInfo: &library.DouyinVideoInfo{File: "images/03_live.mp4", Width: 720, Height: 960, Codec: "avc"},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}

		// V2 stages ONLY page 1, omitting mixed video page 2 and live photo page 3.
		stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"mixeddims292")
		writeSwapTestFile(t, filepath.Join(stageDir, "images", "01.jpg.part"), imgA)
		v2Meta := v1Meta
		v2Meta.Media = []library.MediaFile{v1Meta.Media[0]}
		v2Meta.NotePages = []library.NotePageRecord{v1Meta.NotePages[0]}

		saved, err := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, "", false)
		if err != nil {
			t.Fatalf("commitStagedItemSwap: %v", err)
		}
		if len(saved.NotePages) != 3 {
			t.Fatalf("expected 3 NotePages after fallback, got %d: %+v", len(saved.NotePages), saved.NotePages)
		}
		p2 := saved.NotePages[1]
		if p2.Index != 2 || p2.Cover != "images/02.jpg" || p2.Video != "images/02.mp4" {
			t.Fatalf("unexpected page 2 refs: %+v", p2)
		}
		if p2.Width != 1920 || p2.Height != 1080 {
			t.Fatalf("mixed video page 2 primary dims polluted by cover: got %dx%d, want 1920x1080", p2.Width, p2.Height)
		}
		if p2.VideoInfo == nil || p2.VideoInfo.Width != 1920 || p2.VideoInfo.Height != 1080 {
			t.Fatalf("mixed video page 2 VideoInfo wrong: %+v", p2.VideoInfo)
		}
		p3 := saved.NotePages[2]
		if p3.Index != 3 || p3.Image != "images/03.jpg" || p3.Motion != "images/03_live.mp4" {
			t.Fatalf("unexpected page 3 refs: %+v", p3)
		}
		if p3.Width != 300 || p3.Height != 400 {
			t.Fatalf("live photo page 3 still dims polluted by motion: got %dx%d, want 300x400", p3.Width, p3.Height)
		}
		if p3.VideoInfo == nil || p3.VideoInfo.Width != 720 || p3.VideoInfo.Height != 960 {
			t.Fatalf("live photo page 3 VideoInfo wrong: %+v", p3.VideoInfo)
		}
	})

	t.Run("locally_modified_mixed_video_syncs_probed_dims_and_videoinfo", func(t *testing.T) {
		itemDir := filepath.Join(libStore.CacheDir(), "weibo", "2920051", "posts", "5929200000000051")
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "01.jpg"), imgA)
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "02.jpg"), vidCover)
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "02.mp4"), vidMP4)

		v1Meta, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, Site: "weibo", Kind: "dynamic", ID: "dynamic:5929200000000051", Status: "complete",
			Title: "Locally modified mixed video fallback", PubTs: 1763802951, CachedAt: "2026-12-01T00:00:00Z",
			Author: library.ItemAuthor{Site: "weibo", UID: "2920051", Name: "Synth292"},
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgA)), SHA256: sha256HexBytes292(imgA), Width: 100, Height: 80},
				{Role: "cover", Path: "images/02.jpg", Bytes: int64(len(vidCover)), SHA256: sha256HexBytes292(vidCover), Width: 640, Height: 360},
				{Role: "video", Path: "images/02.mp4", Bytes: int64(len(vidMP4)), SHA256: sha256HexBytes292(vidMP4), Width: 1920, Height: 1080, Duration: 1},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "m1", Image: "images/01.jpg", Width: 100, Height: 80},
				{
					Index: 2, Kind: "video", MediaID: "m2",
					Cover: "images/02.jpg", Video: "images/02.mp4",
					Width: 1920, Height: 1080, Duration: 1,
					VideoInfo: &library.DouyinVideoInfo{File: "images/02.mp4", Width: 1920, Height: 1080, Codec: "avc"},
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		// Replace images/02.mp4 on disk with a different valid MP4 (hash mismatch -> probed on fallback).
		writeSwapTestFile(t, filepath.Join(itemDir, "images", "02.mp4"), editedVidMP4)
		editedSummary, err := InspectMP4StructureContext(context.Background(), filepath.Join(itemDir, "images", "02.mp4"))
		if err != nil || editedSummary.Width <= 0 || editedSummary.Height <= 0 {
			t.Fatalf("InspectMP4StructureContext(editedVidMP4): summary=%+v err=%v", editedSummary, err)
		}

		stageDir := filepath.Join(itemDir, library.SwapStageDirPrefix+"mixededit292")
		writeSwapTestFile(t, filepath.Join(stageDir, "images", "01.jpg.part"), imgA)
		v2Meta := v1Meta
		v2Meta.Media = []library.MediaFile{v1Meta.Media[0]}
		v2Meta.NotePages = []library.NotePageRecord{v1Meta.NotePages[0]}

		saved, err := mgr.commitStagedItemSwap(itemDir, v1Meta, true, v2Meta, stageDir, "", false)
		if err != nil {
			t.Fatalf("commitStagedItemSwap: %v", err)
		}
		if len(saved.NotePages) != 2 {
			t.Fatalf("expected 2 NotePages, got %+v", saved.NotePages)
		}
		p2 := saved.NotePages[1]
		if p2.Width != editedSummary.Width || p2.Height != editedSummary.Height {
			t.Fatalf("locally-modified video page 2 dims = %dx%d, want probed %dx%d (cover was 640x360)", p2.Width, p2.Height, editedSummary.Width, editedSummary.Height)
		}
		if p2.VideoInfo == nil || p2.VideoInfo.Width != editedSummary.Width || p2.VideoInfo.Height != editedSummary.Height {
			t.Fatalf("locally-modified video VideoInfo dims = %+v, want %dx%d", p2.VideoInfo, editedSummary.Width, editedSummary.Height)
		}
	})
}
