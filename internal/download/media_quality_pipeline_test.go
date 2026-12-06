package download

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
)

var (
	synthPNGCache            sync.Map // [2]int{w,h} -> []byte
	synthJPEGCache           sync.Map // [2]int{w,h} -> []byte
	synthAnimGIFCache        sync.Map // [3]int{w,h,frames} -> []byte
	synthPlaceholderGIFOnce  sync.Once
	synthPlaceholderGIFBytes []byte
)

func buildSynthPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	key := [2]int{w, h}
	if cached, ok := synthPNGCache.Load(key); ok {
		return bytes.Clone(cached.([]byte))
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 40, G: 140, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	raw := buf.Bytes()
	synthPNGCache.Store(key, bytes.Clone(raw))
	return raw
}

func buildSynthJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	key := [2]int{w, h}
	if cached, ok := synthJPEGCache.Load(key); ok {
		return bytes.Clone(cached.([]byte))
	}
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 200, G: 90, B: 60, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := buf.Bytes()
	synthJPEGCache.Store(key, bytes.Clone(raw))
	return raw
}

func buildSynthAnimatedGIF(t *testing.T, w, h, frames int) []byte {
	t.Helper()
	key := [3]int{w, h, frames}
	if cached, ok := synthAnimGIFCache.Load(key); ok {
		return bytes.Clone(cached.([]byte))
	}
	pal := color.Palette{
		color.RGBA{R: 240, G: 240, B: 240, A: 255},
		color.RGBA{R: 30, G: 120, B: 210, A: 255},
	}
	anim := &gif.GIF{
		Image: make([]*image.Paletted, frames),
		Delay: make([]int, frames),
	}
	for i := 0; i < frames; i++ {
		fr := image.NewPaletted(image.Rect(0, 0, w, h), pal)
		fr.SetColorIndex(i%w, i%h, 1)
		anim.Image[i] = fr
		anim.Delay[i] = 10
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("gif.EncodeAll: %v", err)
	}
	raw := buf.Bytes()
	synthAnimGIFCache.Store(key, bytes.Clone(raw))
	return raw
}

func buildSynthPlaceholderGrayGIF(t *testing.T) []byte {
	t.Helper()
	var encErr error
	synthPlaceholderGIFOnce.Do(func() {
		pal := color.Palette{
			color.RGBA{R: 240, G: 240, B: 240, A: 255},
			color.RGBA{R: 160, G: 160, B: 160, A: 255},
		}
		fr := image.NewPaletted(image.Rect(0, 0, 480, 360), pal)
		for y := 150; y < 200; y++ {
			for x := 180; x < 280; x++ {
				fr.SetColorIndex(x, y, 1)
			}
		}
		var buf bytes.Buffer
		if err := gif.Encode(&buf, fr, nil); err != nil {
			encErr = err
			return
		}
		synthPlaceholderGIFBytes = buf.Bytes()
	})
	if encErr != nil {
		t.Fatalf("gif.Encode: %v", encErr)
	}
	return bytes.Clone(synthPlaceholderGIFBytes)
}

func buildSynthFragmentedAudioM4SWithCodec(t *testing.T, codec string, frameCount int) []byte {
	t.Helper()
	timescale := uint32(48000)
	sampleDur := uint32(1024)
	payload := []byte{0x21, 0x10, 0x04, 0x60, 0x8c, 0x1c, 0x01, 0x02}

	init := mp4.CreateEmptyInit()
	init.Moov.Mvhd.Timescale = timescale
	aTrak := init.AddEmptyTrack(timescale, "audio", "und")
	stsd := aTrak.Mdia.Minf.Stbl.Stsd
	ase := mp4.CreateAudioSampleEntryBox(codec, 2, 16, uint16(timescale), nil)
	stsd.AddChild(ase)

	var buf bytes.Buffer
	if err := init.Encode(&buf); err != nil {
		t.Fatalf("init.Encode(%s): %v", codec, err)
	}
	for segIdx := 0; segIdx < 2; segIdx++ {
		frag, err := mp4.CreateFragment(uint32(segIdx+1), 1)
		if err != nil {
			t.Fatalf("CreateFragment: %v", err)
		}
		syncFlags := mp4.SampleFlags{SampleDependsOn: 2}.Encode()
		baseFrame := segIdx * frameCount
		for i := 0; i < frameCount; i++ {
			frag.AddFullSample(mp4.FullSample{
				Sample: mp4.Sample{
					Flags: syncFlags,
					Dur:   sampleDur,
					Size:  uint32(len(payload)),
				},
				DecodeTime: uint64(baseFrame+i) * uint64(sampleDur),
				Data:       payload,
			})
		}
		if err := frag.Encode(&buf); err != nil {
			t.Fatalf("frag.Encode(%s): %v", codec, err)
		}
	}
	return buf.Bytes()
}

func TestDownloadBilibiliImageStagedSniffsExtAndSkipsPhotonOnGIF(t *testing.T) {
	t.Parallel()
	pngBytes := buildSynthPNG(t, 64, 48)
	animGIF := buildSynthAnimatedGIF(t, 32, 32, 3)

	var photonHits, wsrvHits atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/bfs/album/pic_real_png.jpg", func(w http.ResponseWriter, r *http.Request) {
		// Origin lies with .jpg URL while serving PNG bytes.
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	})
	mux.HandleFunc("/bfs/album/expired_anim.gif", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	mux.HandleFunc("/cdn-photon", func(w http.ResponseWriter, r *http.Request) {
		photonHits.Add(1)
		w.Header().Set("Content-Type", "image/gif")
		_, _ = w.Write(animGIF)
	})
	mux.HandleFunc("/cdn-wsrv", func(w http.ResponseWriter, r *http.Request) {
		wsrvHits.Add(1)
		w.Header().Set("Content-Type", "image/gif")
		_, _ = w.Write(animGIF)
	})

	mgr, lib, srv := setupDownloadEnv(t, mux, 1)
	mgr.SetImageCDNFallbackProviders([]site.PublicImageCDNProvider{
		{
			Name:           "photon",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/cdn-photon", true },
		},
		{
			Name:           "wsrv",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/cdn-wsrv", true },
		},
	})

	itemDir := filepath.Join(lib.CacheDir(), "bilibili", "9001", "dynamics", "dyn_sniff_test")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	task := Task{TaskID: "t_bili_sniff", Site: "bilibili", Kind: "dynamic", TargetID: "dyn_sniff_test", ItemDir: itemDir}

	// 1. PNG bytes on a .jpg URL must be saved as cover.png (not discarded into cover.jpg).
	savedPNG, err := mgr.downloadBilibiliImageStaged(
		context.Background(), &task, itemDir, library.ItemMetadata{}, false,
		"cover", "cover.jpg", srv.URL+"/bfs/album/pic_real_png.jpg", 64, 48, false,
	)
	if err != nil {
		t.Fatalf("downloadBilibiliImageStaged PNG: %v", err)
	}
	if savedPNG.Path != "cover.png" || savedPNG.GIF {
		t.Fatalf("savedPNG = %+v, want Path=cover.png GIF=false", savedPNG)
	}
	if _, err := os.Stat(filepath.Join(itemDir, "cover.png")); err != nil {
		t.Fatalf("expected cover.png on disk: %v", err)
	}
	if _, err := os.Stat(filepath.Join(itemDir, "cover.jpg")); !os.IsNotExist(err) {
		t.Fatalf("must not write cover.jpg when sniffed extension is .png")
	}

	// 2. GIF slot returning 404 from origin triggers CDN fallback while skipping photon (isGIFSlot=true).
	savedGIF, err := mgr.downloadBilibiliImageStaged(
		context.Background(), &task, itemDir, library.ItemMetadata{}, false,
		"image", "images/01.gif", srv.URL+"/bfs/album/expired_anim.gif", 32, 32, true,
	)
	if err != nil {
		t.Fatalf("downloadBilibiliImageStaged GIF fallback: %v", err)
	}
	if savedGIF.Path != "images/01.gif" || !savedGIF.GIF {
		t.Fatalf("savedGIF = %+v, want Path=images/01.gif GIF=true", savedGIF)
	}
	if photonHits.Load() != 0 || wsrvHits.Load() != 1 {
		t.Fatalf("CDN fallback hits photon=%d wsrv=%d, want 0 and 1", photonHits.Load(), wsrvHits.Load())
	}

	// 3. Pre-existing unowned cover.png must be rejected without overwrite (INV-09).
	unownedDir := filepath.Join(lib.CacheDir(), "bilibili", "9001", "dynamics", "dyn_unowned")
	if err := os.MkdirAll(unownedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	unownedFile := filepath.Join(unownedDir, "cover.png")
	if err := os.WriteFile(unownedFile, []byte("USER_FILE_KEEP"), 0o600); err != nil {
		t.Fatal(err)
	}
	task2 := Task{TaskID: "t_bili_unowned", Site: "bilibili", Kind: "dynamic", TargetID: "dyn_unowned", ItemDir: unownedDir}
	if _, err := mgr.downloadBilibiliImageStaged(
		context.Background(), &task2, unownedDir, library.ItemMetadata{}, false,
		"cover", "cover.jpg", srv.URL+"/bfs/album/pic_real_png.jpg", 64, 48, false,
	); err == nil {
		t.Fatal("expected storage error when unowned cover.png already exists")
	}
	if got, _ := os.ReadFile(unownedFile); string(got) != "USER_FILE_KEEP" {
		t.Fatalf("unowned cover.png overwritten: %q", string(got))
	}
}

func TestRangeDownloadAllowsOctetStreamImagesWithMagicSniff(t *testing.T) {
	t.Parallel()
	pngBytes := buildSynthPNG(t, 40, 40)
	mux := http.NewServeMux()
	mux.HandleFunc("/img/octet-valid", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(pngBytes)
	})
	mux.HandleFunc("/img/octet-html", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("<!DOCTYPE html><html><body>blocked</body></html>"))
	})
	mux.HandleFunc("/img/octet-junk", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte("NOT_AN_IMAGE_PAYLOAD_1234567890"))
	})

	mgr, lib, srv := setupDownloadEnv(t, mux, 1)
	itemDir := filepath.Join(lib.CacheDir(), "bilibili", "9002", "dynamics", "octet_test")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	task := Task{TaskID: "t_octet", Site: "bilibili", Kind: "dynamic", TargetID: "octet_test", ItemDir: itemDir}
	spec := mgr.bilibiliRangeSpec()
	spec.role = "image"
	spec.checkDisguised = false
	spec.reuseVerified = false

	okPath := filepath.Join(itemDir, "valid.png")
	n, sha, _, err := mgr.downloadRange(context.Background(), spec, []string{srv.URL + "/img/octet-valid"}, okPath, &task)
	if err != nil || n != int64(len(pngBytes)) || sha == "" {
		t.Fatalf("octet-stream valid PNG failed: n=%d sha=%q err=%v", n, sha, err)
	}

	htmlPath := filepath.Join(itemDir, "html.png")
	if _, _, _, err := mgr.downloadRange(context.Background(), spec, []string{srv.URL + "/img/octet-html"}, htmlPath, &task); err == nil {
		t.Fatal("octet-stream disguised HTML must be rejected")
	}
	junkPath := filepath.Join(itemDir, "junk.png")
	if _, _, _, err := mgr.downloadRange(context.Background(), spec, []string{srv.URL + "/img/octet-junk"}, junkPath, &task); err == nil {
		t.Fatal("octet-stream non-image bytes must be rejected")
	}
}

func TestDefragmentAudioM4SContextAndNeedsDefragment(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// 1. AAC (mp4a), Hi-Res FLAC (fLaC), and Dolby (ec-3) fragmented audio streams.
	codecs := []struct {
		name      string
		codec     string
		buildRaw  func() []byte
		wantCodec string
	}{
		{
			name: "aac",
			buildRaw: func() []byte {
				b, err := BuildSyntheticAudioM4S(48)
				if err != nil {
					t.Fatal(err)
				}
				return b
			},
			wantCodec: "mp4a",
		},
		{
			name: "flac",
			buildRaw: func() []byte {
				return buildSynthFragmentedAudioM4SWithCodec(t, "fLaC", 24)
			},
			wantCodec: "fLaC",
		},
		{
			name: "ec3",
			buildRaw: func() []byte {
				return buildSynthFragmentedAudioM4SWithCodec(t, "ec-3", 24)
			},
			wantCodec: "ec-3",
		},
	}

	for _, tc := range codecs {
		t.Run(tc.name, func(t *testing.T) {
			raw := tc.buildRaw()
			src := filepath.Join(dir, tc.name+"_frag.m4s")
			dst := filepath.Join(dir, tc.name+"_prog.m4a")
			if err := os.WriteFile(src, raw, 0o600); err != nil {
				t.Fatal(err)
			}

			needs, err := NeedsAudioM4SDefragment(src)
			if err != nil || !needs {
				t.Fatalf("NeedsAudioM4SDefragment(frag) = (%v, %v), want (true, nil)", needs, err)
			}

			summary, err := DefragmentAudioM4SContext(context.Background(), src, dst)
			if err != nil {
				t.Fatalf("DefragmentAudioM4SContext(%s): %v", tc.name, err)
			}
			if !summary.MoovBeforeMdat || !summary.HasElst || summary.DurationSec <= 0 || summary.SHA256 == "" {
				t.Fatalf("unexpected defrag summary: %+v", summary)
			}
			if !hasAudioHandler(summary.Handlers) {
				t.Fatalf("missing soun handler in %+v", summary.Handlers)
			}
			foundCodec := false
			for _, c := range summary.Codecs {
				if c == tc.wantCodec {
					foundCodec = true
				}
			}
			if !foundCodec {
				t.Fatalf("codecs = %v, want %q preserved", summary.Codecs, tc.wantCodec)
			}

			needsAfter, err := NeedsAudioM4SDefragment(dst)
			if err != nil || needsAfter {
				t.Fatalf("NeedsAudioM4SDefragment(prog) = (%v, %v), want (false, nil)", needsAfter, err)
			}

			// Idempotent call on already-progressive file (in-place).
			idem, err := DefragmentAudioM4SContext(context.Background(), dst, dst)
			if err != nil || !idem.MoovBeforeMdat || idem.SHA256 != summary.SHA256 {
				t.Fatalf("idempotent in-place defrag failed: summary=%+v err=%v", idem, err)
			}

			// In-place defragmentation of fragmented file (src == outPath, verifies Windows handle close before rename).
			inPlace := filepath.Join(dir, tc.name+"_inplace.m4a")
			if err := os.WriteFile(inPlace, raw, 0o600); err != nil {
				t.Fatal(err)
			}
			inPlaceSum, err := DefragmentAudioM4SContext(context.Background(), inPlace, inPlace)
			if err != nil || !inPlaceSum.MoovBeforeMdat {
				t.Fatalf("in-place defrag(%s) failed: summary=%+v err=%v", tc.name, inPlaceSum, err)
			}
			if stillNeeds, err := NeedsAudioM4SDefragment(inPlace); err != nil || stillNeeds {
				t.Fatalf("in-place file still needs defrag: (%v, %v)", stillNeeds, err)
			}
		})
	}

	// 2. Video-only fragmented .m4s (no soun track) must be rejected.
	vidRaw, err := BuildSyntheticVideoM4S(15, 30)
	if err != nil {
		t.Fatal(err)
	}
	vidPath := filepath.Join(dir, "video_only.m4s")
	if err := os.WriteFile(vidPath, vidRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DefragmentAudioM4SContext(context.Background(), vidPath, filepath.Join(dir, "bad.m4a")); err == nil {
		t.Fatal("video-only m4s without soun track must be rejected")
	}

	// 3. Encrypted (enca) audio .m4s must be rejected with EncryptedMediaError.
	encRaw := buildSynthFragmentedAudioM4SWithCodec(t, "enca", 12)
	encPath := filepath.Join(dir, "encrypted.m4s")
	if err := os.WriteFile(encPath, encRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := DefragmentAudioM4SContext(context.Background(), encPath, filepath.Join(dir, "enc_out.m4a")); !IsEncryptedMedia(err) {
		t.Fatalf("expected EncryptedMediaError for enca audio, got %v", err)
	}
}

func TestBuildISOBMFFFtypRecognizesAV1AndDolbyVision(t *testing.T) {
	t.Parallel()
	makeMoov := func(entryType string) *mp4.MoovBox {
		init := mp4.CreateEmptyInit()
		trak := init.AddEmptyTrack(90000, "video", "und")
		trak.Mdia.Minf.Stbl.Stsd.AddChild(mp4.CreateVisualSampleEntryBox(entryType, 1920, 1080, nil))
		return init.Moov
	}

	cases := []struct {
		entry      string
		wantBrands []string
	}{
		{"avc1", []string{"mp42", "isom", "avc1", "mp41"}},
		{"hvc1", []string{"mp42", "isom", "hvc1", "mp41"}},
		{"hev1", []string{"mp42", "isom", "hvc1", "mp41"}},
		{"av01", []string{"mp42", "isom", "av01", "mp41"}},
		{"dvh1", []string{"mp42", "isom", "dvh1", "dby1", "hvc1", "mp41"}},
		{"dvhe", []string{"mp42", "isom", "dvhe", "dby1", "hvc1", "mp41"}},
	}
	for _, tc := range cases {
		t.Run(tc.entry, func(t *testing.T) {
			ftyp := buildISOBMFFFtyp(makeMoov(tc.entry))
			if !reflect.DeepEqual(ftyp.CompatibleBrands(), tc.wantBrands) {
				t.Fatalf("CompatibleBrands(%s) = %v, want %v", tc.entry, ftyp.CompatibleBrands(), tc.wantBrands)
			}
		})
	}

	// Combined dvh1 + hvc1 tracks must not emit duplicate "hvc1" brand.
	initDual := mp4.CreateEmptyInit()
	trakDV := initDual.AddEmptyTrack(90000, "video", "und")
	trakDV.Mdia.Minf.Stbl.Stsd.AddChild(mp4.CreateVisualSampleEntryBox("dvh1", 1920, 1080, nil))
	trakDV.Mdia.Minf.Stbl.Stsd.AddChild(mp4.CreateVisualSampleEntryBox("hvc1", 1920, 1080, nil))
	wantDual := []string{"mp42", "isom", "dvh1", "dby1", "hvc1", "mp41"}
	if got := buildISOBMFFFtyp(initDual.Moov).CompatibleBrands(); !reflect.DeepEqual(got, wantDual) {
		t.Fatalf("dual dvh1+hvc1 CompatibleBrands = %v, want %v", got, wantDual)
	}
}

func TestPlanUpgradesSingleVideoFPSAndPixelGuard(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	vidPath := filepath.Join(dir, "video.mp4")
	if err := os.WriteFile(vidPath, []byte("synthetic-mp4-placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	meta := library.ItemMetadata{
		Site:    "douyin",
		Kind:    "video",
		ItemDir: dir,
		Media:   []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: 25}},
		DouyinVideo: &library.DouyinVideoInfo{
			File:    "video.mp4",
			Width:   1080,
			Height:  1920,
			FPS:     30,
			Bitrate: 2000000,
		},
	}

	// Same resolution, higher FPS (30 -> 60): must upgrade.
	if !planUpgradesSingleVideo(meta, WorkDownloadPlan{Site: site.Douyin, Width: 1080, Height: 1920, FPS: 60, Bitrate: 1800000}) {
		t.Fatal("expected 1080p@30 -> 1080p@60 to trigger upgrade")
	}
	// Lower resolution (720p) with higher FPS and higher bitrate: must NOT downgrade resolution!
	if planUpgradesSingleVideo(meta, WorkDownloadPlan{Site: site.Douyin, Width: 720, Height: 1280, FPS: 60, Bitrate: 5000000}) {
		t.Fatal("720p@60/5Mbps must NOT downgrade local 1080p@30/2Mbps")
	}
	// Same resolution, same FPS, same bitrate: no upgrade.
	if planUpgradesSingleVideo(meta, WorkDownloadPlan{Site: site.Douyin, Width: 1080, Height: 1920, FPS: 30, Bitrate: 2000000}) {
		t.Fatal("identical tier must not trigger upgrade")
	}
	// notePageVideoNeedsUpgrade: higher bitrate at lower resolution must NOT downgrade!
	if notePageVideoNeedsUpgrade(meta.DouyinVideo, PlannedNotePage{Width: 720, Height: 1280, FPS: 60, Bitrate: 5000000}) {
		t.Fatal("notePageVideoNeedsUpgrade must reject lower-resolution higher-bitrate/FPS downgrade")
	}
}

func TestShouldUpgradeAndVerifyLocalImageSlotGuards(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	local1200 := filepath.Join(dir, "local_1200.jpg")
	new1200 := filepath.Join(dir, "new_1200.jpg")
	new600 := filepath.Join(dir, "new_600.jpg")
	badHTML := filepath.Join(dir, "bad.jpg")
	badPlaceholder := filepath.Join(dir, "placeholder.gif")
	newAVIF := filepath.Join(dir, "new.avif")

	if err := os.WriteFile(local1200, buildSynthJPEG(t, 120, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(new1200, buildSynthPNG(t, 120, 100), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(new600, buildSynthJPEG(t, 60, 50), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badHTML, []byte("<!DOCTYPE html><html>403</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badPlaceholder, buildSynthPlaceholderGrayGIF(t), 0o600); err != nil {
		t.Fatal(err)
	}
	avifHeader := []byte{0x00, 0x00, 0x00, 0x14, 'f', 't', 'y', 'p', 'a', 'v', 'i', 'f', 0, 0, 0, 0, 'm', 'i', 'f', '1'}
	if err := os.WriteFile(newAVIF, avifHeader, 0o600); err != nil {
		t.Fatal(err)
	}

	w, h, ok := DecodeImageDimensions(local1200)
	if !ok || w != 120 || h != 100 {
		t.Fatalf("DecodeImageDimensions = (%d,%d,%v), want (120,100,true)", w, h, ok)
	}

	alwaysCand := func(_, _ string) bool { return true }
	neverCand := func(_, _ string) bool { return false }
	optsBelow := ImageSlotUpgradeOptions{UpgradeCandidate: alwaysCand, LocalCacheStandardVersion: 2, TargetCacheStandardVersion: 4}
	optsAt := ImageSlotUpgradeOptions{UpgradeCandidate: alwaysCand, LocalCacheStandardVersion: 4, TargetCacheStandardVersion: 4}
	optsNoCand := ImageSlotUpgradeOptions{UpgradeCandidate: nil, LocalCacheStandardVersion: 2, TargetCacheStandardVersion: 4}
	optsFalseCand := ImageSlotUpgradeOptions{UpgradeCandidate: neverCand, LocalCacheStandardVersion: 2, TargetCacheStandardVersion: 4}

	// Lower planned pixels with no active format/template upgrade (nil/false UpgradeCandidate or already at target std) -> MUST return false.
	if ShouldUpgradeLocalImageSlot(local1200, "images/01.jpg", "https://cdn.example.com/a.jpg", 0, 0, []string{"https://cdn.example.com/b.jpg"}, 60, 50, optsNoCand) {
		t.Fatal("ShouldUpgradeLocalImageSlot must block planned pixel downgrade when UpgradeCandidate is nil")
	}
	if ShouldUpgradeLocalImageSlot(local1200, "images/01.jpg", "https://cdn.example.com/a.jpg", 0, 0, []string{"https://cdn.example.com/b.jpg"}, 60, 50, optsFalseCand) {
		t.Fatal("ShouldUpgradeLocalImageSlot must block planned pixel downgrade when UpgradeCandidate returns false")
	}
	if ShouldUpgradeLocalImageSlot(local1200, "images/01.jpg", "https://cdn.example.com/a.jpg", 0, 0, []string{"https://cdn.example.com/b.jpg"}, 60, 50, optsAt) {
		t.Fatal("ShouldUpgradeLocalImageSlot must block planned pixel downgrade once at target standard version")
	}
	// Lower API-advisory planned pixels WITH active UpgradeCandidate below target std (e.g. Douyin Live Photo
	// API reporting 1080x1920 preview dims while on-disk & CDN stills are 2160x3840) -> MUST allow download
	// attempt and rely on VerifyUpgradedImageNotDowngraded to enforce real decoded pixel count!
	if !ShouldUpgradeLocalImageSlot(local1200, "images/01.webp", "https://cdn.example.com/a.webp", 0, 0, []string{"https://cdn.example.com/b.jpg"}, 60, 50, optsBelow) {
		t.Fatal("ShouldUpgradeLocalImageSlot must allow format/template UpgradeCandidate despite lower API-advisory planned pixels")
	}
	// Higher planned pixels -> true even at target standard version.
	if !ShouldUpgradeLocalImageSlot(local1200, "images/01.jpg", "https://cdn.example.com/a.jpg", 0, 0, []string{"https://cdn.example.com/b.jpg"}, 240, 200, optsAt) {
		t.Fatal("ShouldUpgradeLocalImageSlot must allow strictly higher planned pixels")
	}
	// Equal pixels with UpgradeCandidate: true below target std, false once at target std.
	if !ShouldUpgradeLocalImageSlot(local1200, "images/01.jpg", "https://cdn.example.com/a.jpg", 0, 0, []string{"https://cdn.example.com/b.jpg"}, 120, 100, optsBelow) {
		t.Fatal("expected equal-pixel upgrade candidate below target std to return true")
	}
	if ShouldUpgradeLocalImageSlot(local1200, "images/01.jpg", "https://cdn.example.com/a.jpg", 0, 0, []string{"https://cdn.example.com/b.jpg"}, 120, 100, optsAt) {
		t.Fatal("expected equal-pixel item already at target std to return false")
	}

	// VerifyUpgradedImageNotDowngraded checks.
	if ext, _, _, nw, nh, ok := VerifyUpgradedImageNotDowngraded(local1200, 0, 0, new1200, "https://cdn.example.com/b.png", 0, 0, false); !ok || ext != ".png" || nw != 120 || nh != 100 {
		t.Fatalf("equal-res PNG upgrade rejected: ext=%q (%dx%d) ok=%v", ext, nw, nh, ok)
	}
	if _, _, _, _, _, ok := VerifyUpgradedImageNotDowngraded(local1200, 0, 0, new600, "https://cdn.example.com/small.jpg", 0, 0, false); ok {
		t.Fatal("smaller replacement image must be rejected")
	}
	if _, _, _, _, _, ok := VerifyUpgradedImageNotDowngraded(local1200, 0, 0, badHTML, "https://cdn.example.com/bad.jpg", 0, 0, false); ok {
		t.Fatal("disguised HTML replacement must be rejected")
	}
	if _, _, _, _, _, ok := VerifyUpgradedImageNotDowngraded(local1200, 0, 0, badPlaceholder, "https://wx1.sinaimg.cn/large/001.jpg", 120, 100, false); ok {
		t.Fatal("Sina 480x360 placeholder replacement must be rejected")
	}
	if ext, _, _, _, _, ok := VerifyUpgradedImageNotDowngraded(local1200, 0, 0, newAVIF, "https://cdn.example.com/new.avif", 120, 100, false); !ok || ext != ".avif" {
		t.Fatalf("valid AVIF upgrade unexpectedly rejected: ext=%q ok=%v", ext, ok)
	}

	// Mismatched manifest vs on-disk dimensions: on-disk header dimensions MUST win over stale manifest dims.
	// Case A: Manifest claims 200x100, but disk holds a 60x50 thumbnail; planned is 200x100 even at target std & nil UpgradeCandidate -> MUST allow upgrade.
	if !ShouldUpgradeLocalImageSlot(new600, "images/01.jpg", "", 200, 100, []string{"https://cdn.example.com/orig.jpg"}, 200, 100, ImageSlotUpgradeOptions{
		LocalCacheStandardVersion:  4,
		TargetCacheStandardVersion: 4,
	}) {
		t.Fatal("on-disk 60x50 < planned 200x100 must trigger upgrade even when stale manifest claims 200x100")
	}
	// Case B: Manifest claims 60x50, but disk actually holds 120x100; planned is 100x80 with no active format upgrade -> MUST use on-disk 120x100 and return false.
	if ShouldUpgradeLocalImageSlot(local1200, "images/01.jpg", "https://cdn.example.com/a.jpg", 60, 50, []string{"https://cdn.example.com/small.jpg"}, 100, 80, optsFalseCand) {
		t.Fatal("on-disk 120x100 > planned 100x80 must reject downgrade even when stale manifest claims 60x50")
	}
	if ShouldUpgradeLocalImageSlot(local1200, "images/01.jpg", "https://cdn.example.com/a.jpg", 60, 50, []string{"https://cdn.example.com/small.jpg"}, 100, 80, optsAt) {
		t.Fatal("on-disk 120x100 > planned 100x80 must reject downgrade at target std even when stale manifest claims 60x50")
	}
	// Case C: Non-decodable AVIF on disk falls back cleanly to manifest dims (200x100 > planned 100x50 -> false without active upgrade).
	if ShouldUpgradeLocalImageSlot(newAVIF, "images/01.avif", "", 200, 100, []string{"https://cdn.example.com/small.avif"}, 100, 50, optsFalseCand) {
		t.Fatal("AVIF fallback to manifest 200x100 > planned 100x50 must reject downgrade without active UpgradeCandidate")
	}
	if !ShouldUpgradeLocalImageSlot(newAVIF, "images/01.avif", "", 200, 100, []string{"https://cdn.example.com/orig.jpg"}, 100, 50, optsBelow) {
		t.Fatal("AVIF below target std with active UpgradeCandidate must allow attempt for VerifyUpgradedImageNotDowngraded")
	}
}

func TestBilibiliAtSuffixStripAndSafeSupersetEnrichment(t *testing.T) {
	t.Parallel()
	withAt := "https://i0.hdslb.com/bfs/new_dyn/synth01abc.jpg@1000w_1000h.webp"
	clean := "https://i0.hdslb.com/bfs/new_dyn/synth01abc.jpg"
	if bilibiliSourceKey(withAt) != bilibiliSourceKey(clean) {
		t.Fatalf("bilibiliSourceKey mismatch: %q vs %q", bilibiliSourceKey(withAt), bilibiliSourceKey(clean))
	}
	if cleanBilibiliImageIdentity(withAt) != cleanBilibiliImageIdentity(clean) {
		t.Fatalf("cleanBilibiliImageIdentity mismatch: %q vs %q", cleanBilibiliImageIdentity(withAt), cleanBilibiliImageIdentity(clean))
	}
	if BilibiliDynamicConflictFingerprint("9901", []string{withAt}, nil, "t", "body") !=
		BilibiliDynamicConflictFingerprint("9901", []string{clean}, nil, "t", "body") {
		t.Fatal("BilibiliDynamicConflictFingerprint must be invariant to @... suffix")
	}

	dir := t.TempDir()
	imgBytes := buildSynthJPEG(t, 32, 32)
	imgPath := filepath.Join(dir, "images", "01.jpg")
	if err := os.MkdirAll(filepath.Dir(imgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgPath, imgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	localDyn := library.ItemMetadata{
		Site:                 "bilibili",
		Kind:                 "dynamic",
		ID:                   "dynamic:9901",
		Status:               "complete",
		Title:                "动态标题",
		Text:                 "动态正文",
		ItemDir:              dir,
		CacheStandardVersion: 2,
		Media: []library.MediaFile{
			{Role: "image", Path: "images/01.jpg", Source: withAt, Bytes: int64(len(imgBytes))},
		},
	}

	// 1. Same image with @... stripped must NOT emit ConflictReasonMedia.
	dynClean := bilibili.DynamicItem{
		ID: "9901", Title: "动态标题", Text: "动态正文",
		Images: []bilibili.DynamicMedia{{URL: clean}},
	}
	if notice, isConflict, err := classifyBilibiliDynamicVsLocal(localDyn, dynClean, nil, nil); err != nil || isConflict {
		t.Fatalf("stripping @... caused false conflict: notice=%+v err=%v", notice, err)
	}

	// 2. Below BilibiliDynamicStandardVersion: adding newly extracted 2nd image preserving 1st is safe superset enrichment.
	dynSuperset := bilibili.DynamicItem{
		ID: "9901", Title: "动态标题", Text: "动态正文",
		Images: []bilibili.DynamicMedia{{URL: clean}, {URL: "https://i0.hdslb.com/bfs/new_dyn/synth02def.png"}},
	}
	if notice, isConflict, err := classifyBilibiliDynamicVsLocal(localDyn, dynSuperset, nil, nil); err != nil || isConflict {
		t.Fatalf("safe Bilibili dynamic superset caused false conflict: notice=%+v err=%v", notice, err)
	}

	// 3. Replacing image 1 while adding image 2 STILL triggers ConflictReasonMedia.
	dynReplaced := bilibili.DynamicItem{
		ID: "9901", Title: "动态标题", Text: "动态正文",
		Images: []bilibili.DynamicMedia{{URL: "https://i0.hdslb.com/bfs/new_dyn/replaced99.jpg"}, {URL: "https://i0.hdslb.com/bfs/new_dyn/synth02def.png"}},
	}
	if notice, isConflict, err := classifyBilibiliDynamicVsLocal(localDyn, dynReplaced, nil, nil); err != nil || !isConflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("replaced Bilibili dynamic image must trigger ConflictReasonMedia: conflict=%v notice=%+v err=%v", isConflict, notice, err)
	}

	// 4. DEC-102: Pure addition (Local ⊂ Remote with unchanged existing items) is
	// NOT a conflict even at BilibiliDynamicStandardVersion, whereas replacement still is.
	localDynAtStd := localDyn
	localDynAtStd.CacheStandardVersion = library.BilibiliDynamicStandardVersion
	if notice, isConflict, err := classifyBilibiliDynamicVsLocal(localDynAtStd, dynSuperset, nil, nil); err != nil || isConflict {
		t.Fatalf("DEC-102: at-std pure addition must not trigger conflict: conflict=%v notice=%+v err=%v", isConflict, notice, err)
	}
	if notice, isConflict, err := classifyBilibiliDynamicVsLocal(localDynAtStd, dynReplaced, nil, nil); err != nil || !isConflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("DEC-102: at-std replacement must still trigger ConflictReasonMedia: conflict=%v notice=%+v err=%v", isConflict, notice, err)
	}
}

func TestWorkPlanSupersetEnrichmentAndRTQuoteXArticleUpgrade(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	imgBytes := buildSynthJPEG(t, 40, 40)
	imgPath := filepath.Join(dir, "images", "01.jpg")
	if err := os.MkdirAll(filepath.Dir(imgPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(imgPath, imgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "item.json"), []byte(`{"version":1}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Work plan superset enrichment below XCacheStandardVersion (preserving existing media IDs in order).
	localX := library.ItemMetadata{
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:80001",
		RawID:                "80001",
		Status:               "complete",
		Text:                 "Quoted media post",
		ItemDir:              dir,
		CacheStandardVersion: 2,
		AssetIDs:             []string{"3_1001"},
		Media:                []library.MediaFile{{Role: "image", Path: "images/01.jpg", Bytes: int64(len(imgBytes))}},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", MediaID: "3_1001", Image: "images/01.jpg"},
		},
	}
	planSuperset := WorkDownloadPlan{
		Site: site.X, Kind: "dynamic", Desc: "Quoted media post",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "3_1001", ImageURLs: []string{"https://pbs.twimg.com/media/A?format=jpg&name=orig"}},
			{Index: 2, Kind: "image", MediaID: "3_2002", ImageURLs: []string{"https://pbs.twimg.com/media/B?format=jpg&name=orig"}},
		},
	}
	if notice, isConflict, err := classifyWorkPlanVsLocal(localX, planSuperset, "x:dynamic:80001", "80001", nil); err != nil || isConflict {
		t.Fatalf("safe X superset enrichment triggered false conflict: notice=%+v err=%v", notice, err)
	}

	// Replacing 3_1001 with 3_9999 must STILL trigger ConflictReasonMedia.
	planReplaced := planSuperset
	planReplaced.Pages = []PlannedNotePage{
		{Index: 1, Kind: "image", MediaID: "3_9999", ImageURLs: []string{"https://pbs.twimg.com/media/X?format=jpg&name=orig"}},
		{Index: 2, Kind: "image", MediaID: "3_2002", ImageURLs: []string{"https://pbs.twimg.com/media/B?format=jpg&name=orig"}},
	}
	if notice, isConflict, err := classifyWorkPlanVsLocal(localX, planReplaced, "x:dynamic:80001", "80001", nil); err != nil || !isConflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("replaced media must trigger ConflictReasonMedia: conflict=%v notice=%+v err=%v", isConflict, notice, err)
	}

	// DEC-102: Pure addition at XCacheStandardVersion is NOT a conflict; replacement still is.
	localXAtStd := localX
	localXAtStd.CacheStandardVersion = library.XCacheStandardVersion
	if notice, isConflict, err := classifyWorkPlanVsLocal(localXAtStd, planSuperset, "x:dynamic:80001", "80001", nil); err != nil || isConflict {
		t.Fatalf("DEC-102: at-std pure addition must not trigger conflict: conflict=%v notice=%+v err=%v", isConflict, notice, err)
	}
	if notice, isConflict, err := classifyWorkPlanVsLocal(localXAtStd, planReplaced, "x:dynamic:80001", "80001", nil); err != nil || !isConflict || notice.ReasonKind != ConflictReasonMedia {
		t.Fatalf("DEC-102: at-std replacement must still trigger ConflictReasonMedia: conflict=%v notice=%+v err=%v", isConflict, notice, err)
	}

	// 2. Single-video -> multi-page superset containing exact same video MediaID.
	vidPath := filepath.Join(dir, "video.mp4")
	if err := os.WriteFile(vidPath, []byte("synth-mp4"), 0o600); err != nil {
		t.Fatal(err)
	}
	localSingleVid := library.ItemMetadata{
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:80002",
		RawID:                "80002",
		Status:               "complete",
		Text:                 "Quote with video",
		ItemDir:              dir,
		CacheStandardVersion: 2,
		Duration:             15,
		AssetIDs:             []string{"7_555"},
		Media:                []library.MediaFile{{Role: "video", Path: "video.mp4", Bytes: 9}},
		DouyinVideo:          &library.DouyinVideoInfo{File: "video.mp4", MediaID: "7_555", Width: 1280, Height: 720},
	}
	planExpandedFromVid := WorkDownloadPlan{
		Site: site.X, Kind: "dynamic", Desc: "Quote with video",
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "video", MediaID: "7_555", DurationSec: 15, VideoURLs: []string{"https://video.twimg.com/v.mp4"}},
			{Index: 2, Kind: "image", MediaID: "3_888", ImageURLs: []string{"https://pbs.twimg.com/media/C?format=jpg&name=orig"}},
		},
	}
	if notice, isConflict, err := classifyWorkPlanVsLocal(localSingleVid, planExpandedFromVid, "x:dynamic:80002", "80002", nil); err != nil || isConflict {
		t.Fatalf("single-video -> multi-page superset triggered false conflict: notice=%+v err=%v", notice, err)
	}

	// 3. RT / Quote of an X Article (outer tweet has commentary text, local.Article == nil, plan.Article != nil).
	localQuoteArticle := library.ItemMetadata{
		Site:                 "x",
		Kind:                 "dynamic",
		ID:                   "dynamic:80003",
		RawID:                "80003",
		DynamicType:          "DYNAMIC_TYPE_FORWARD",
		Status:               "complete",
		Text:                 "Worth reading this long essay!",
		ItemDir:              dir,
		CacheStandardVersion: 2,
		Origin: &library.ItemOrigin{
			Site: "x",
			ID:   "79999",
			Card: &library.ItemRichCard{Kind: "article", Title: "Essay Title"},
		},
	}
	planQuoteArticle := WorkDownloadPlan{
		Site:    site.X,
		Kind:    "dynamic",
		Desc:    "Worth reading this long essay!\n\nFull article excerpt...",
		Article: &PlannedArticle{Title: "Essay Title", PlainText: "Body text"},
		Pages: []PlannedNotePage{
			{Index: 1, Kind: "image", MediaID: "3_art1", ImageURLs: []string{"https://pbs.twimg.com/media/Art?format=jpg&name=orig"}},
		},
	}
	if !isSafeXArticleUpgrade(localQuoteArticle, planQuoteArticle) {
		t.Fatal("expected isSafeXArticleUpgrade=true for Quote/RT of X Article")
	}
	if notice, isConflict, err := classifyWorkPlanVsLocal(localQuoteArticle, planQuoteArticle, "x:dynamic:80003", "80003", nil); err != nil || isConflict {
		t.Fatalf("Quote/RT of X Article triggered false conflict: notice=%+v err=%v", notice, err)
	}
}

func buildSynthProgressiveMP4Bytes(t *testing.T) []byte {
	t.Helper()
	dir := t.TempDir()
	vRaw, err := BuildSyntheticVideoM4S(30, 30)
	if err != nil {
		t.Fatalf("BuildSyntheticVideoM4S: %v", err)
	}
	aRaw, err := BuildSyntheticAudioM4S(47)
	if err != nil {
		t.Fatalf("BuildSyntheticAudioM4S: %v", err)
	}
	vPath := filepath.Join(dir, "v.m4s")
	aPath := filepath.Join(dir, "a.m4s")
	outPath := filepath.Join(dir, "prog.mp4")
	if err := os.WriteFile(vPath, vRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aPath, aRaw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := MuxDASHFiles(vPath, aPath, outPath); err != nil {
		t.Fatalf("MuxDASHFiles: %v", err)
	}
	b, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSupersetSingleVideoToMultiPagePreservesVideoOn404HLSAndDowngrade(t *testing.T) {
	t.Parallel()
	mp4Bytes := buildSynthProgressiveMP4Bytes(t)
	mp4Sum := sha256.Sum256(mp4Bytes)
	mp4SHA := hex.EncodeToString(mp4Sum[:])
	newImgBytes := buildSynthJPEG(t, 160, 120)

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/new-quote-img.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(newImgBytes)
		case "/x/expired-vid.mp4":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, handler, 2)
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)
	localTransport := site.XMediaTransport("TRACE-X-Test-UA", true)

	const authorUID = "1000000000000000091"
	seedSingleVid := func(targetID string) library.ItemMetadata {
		t.Helper()
		itemDir := filepath.Join(libStore.CacheDir(), "x", authorUID, "posts", targetID)
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(itemDir, "video.mp4"), mp4Bytes, 0o600); err != nil {
			t.Fatal(err)
		}
		saved, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version:              1,
			Site:                 "x",
			Kind:                 "dynamic",
			ID:                   "dynamic:" + targetID,
			RawID:                targetID,
			Status:               "complete",
			Title:                "Single video quote",
			Text:                 "Single video quote",
			Duration:             1,
			CacheStandardVersion: 2,
			Author:               library.ItemAuthor{Site: "x", UID: authorUID, Name: "Tester"},
			AssetIDs:             []string{"7_555"},
			Media: []library.MediaFile{
				{Role: "video", Path: "video.mp4", Bytes: int64(len(mp4Bytes)), SHA256: mp4SHA, Width: 1280, Height: 720, Duration: 1},
			},
			DouyinVideo: &library.DouyinVideoInfo{
				MediaID: "7_555",
				File:    "video.mp4",
				Width:   1280,
				Height:  720,
				Bitrate: 2500000,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return saved
	}

	// Subcase A: Single-video -> multi-page where video page degraded to HLS-only -> refused, video.mp4 intact.
	const idHLS = "1000000000000000901"
	metaHLS := seedSingleVid(idHLS)
	planner.setWorkPlan(idHLS, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idHLS, Kind: "dynamic", TargetID: idHLS,
			AuthorUID: authorUID, AuthorName: "Tester", Title: "Single video quote", Desc: "Single video quote",
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "video", MediaID: "7_555", DurationSec: 1, HLSOnly: true},
				{Index: 2, Kind: "image", MediaID: "3_888", ImageURLs: []string{srv.URL + "/x/new-quote-img.jpg"}},
			},
			Transport: localTransport,
		}, nil
	})
	tHLS, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idHLS})
	if err != nil {
		t.Fatal(err)
	}
	doneHLS := waitForTaskTerminal(t, mgr, tHLS.TaskID, 10*time.Second)
	if doneHLS.Status != "failed" {
		t.Fatalf("HLS-only single-video->multi-page should refuse downgrade (failed), got status=%s err=%s", doneHLS.Status, doneHLS.ErrorMessage)
	}
	if got, err := os.ReadFile(filepath.Join(metaHLS.ItemDir, "video.mp4")); err != nil || !bytes.Equal(got, mp4Bytes) {
		t.Fatalf("local video.mp4 was damaged on HLS-only refusal: len=%d err=%v", len(got), err)
	}

	// Subcase B: Single-video -> multi-page where video page downgraded to 640x360 -> refused, video.mp4 intact.
	const idLow = "1000000000000000902"
	metaLow := seedSingleVid(idLow)
	planner.setWorkPlan(idLow, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + idLow, Kind: "dynamic", TargetID: idLow,
			AuthorUID: authorUID, AuthorName: "Tester", Title: "Single video quote", Desc: "Single video quote",
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "video", MediaID: "7_555", DurationSec: 1, Width: 640, Height: 360, Bitrate: 900000, VideoURLs: []string{srv.URL + "/x/expired-vid.mp4"}},
				{Index: 2, Kind: "image", MediaID: "3_888", ImageURLs: []string{srv.URL + "/x/new-quote-img.jpg"}},
			},
			Transport: localTransport,
		}, nil
	})
	tLow, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: idLow})
	if err != nil {
		t.Fatal(err)
	}
	doneLow := waitForTaskTerminal(t, mgr, tLow.TaskID, 10*time.Second)
	if doneLow.Status != "failed" {
		t.Fatalf("resolution-downgraded single-video->multi-page should refuse (failed), got status=%s err=%s", doneLow.Status, doneLow.ErrorMessage)
	}
	if got, err := os.ReadFile(filepath.Join(metaLow.ItemDir, "video.mp4")); err != nil || !bytes.Equal(got, mp4Bytes) {
		t.Fatalf("local video.mp4 was damaged on quality-downgrade refusal: len=%d err=%v", len(got), err)
	}

	// Subcase C: Single-video -> multi-page where remote video advertises 1920x1080 (triggers upgrade attempt)
	// and returns 404 while new image succeeds -> MUST fall back to local video.mp4 and preserve exact bytes + VideoInfo.
	const id404 = "1000000000000000903"
	_ = seedSingleVid(id404)
	planner.setWorkPlan(id404, func(_ int) (WorkDownloadPlan, error) {
		return WorkDownloadPlan{
			Site: site.X, ItemKey: "x:dynamic:" + id404, Kind: "dynamic", TargetID: id404,
			AuthorUID: authorUID, AuthorName: "Tester", Title: "Single video quote", Desc: "Single video quote",
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "video", MediaID: "7_555", DurationSec: 1, Width: 1920, Height: 1080, Bitrate: 4000000, VideoURLs: []string{srv.URL + "/x/expired-vid.mp4"}},
				{Index: 2, Kind: "image", MediaID: "3_888", Width: 160, Height: 120, ImageURLs: []string{srv.URL + "/x/new-quote-img.jpg"}},
			},
			Transport: localTransport,
		}, nil
	})
	t404, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: id404})
	if err != nil {
		t.Fatal(err)
	}
	done404 := waitForTaskTerminal(t, mgr, t404.TaskID, 10*time.Second)
	if done404.Status != "completed" {
		t.Fatalf("404 fallback single-video->multi-page failed: status=%s err=%s", done404.Status, done404.ErrorMessage)
	}
	after404, ok, err := libStore.GetItem("x:dynamic:" + id404)
	if err != nil || !ok {
		t.Fatalf("GetItem(id404): ok=%v err=%v", ok, err)
	}
	if len(after404.NotePages) != 2 || after404.NotePages[0].Video != "images/01.mp4" || after404.NotePages[1].Image != "images/02.jpg" {
		t.Fatalf("unexpected committed NotePages: %+v", after404.NotePages)
	}
	if after404.NotePages[0].VideoInfo == nil || after404.NotePages[0].VideoInfo.Width != 1280 || after404.NotePages[0].VideoInfo.Bitrate != 2500000 {
		t.Fatalf("preserved local VideoInfo lost or overwritten: %+v", after404.NotePages[0].VideoInfo)
	}
	if gotVid, err := os.ReadFile(filepath.Join(after404.ItemDir, "images", "01.mp4")); err != nil || !bytes.Equal(gotVid, mp4Bytes) {
		t.Fatalf("committed images/01.mp4 bytes mismatch original video.mp4: len=%d err=%v", len(gotVid), err)
	}
	if gotImg, err := os.ReadFile(filepath.Join(after404.ItemDir, "images", "02.jpg")); err != nil || !bytes.Equal(gotImg, newImgBytes) {
		t.Fatalf("committed images/02.jpg bytes mismatch new image: len=%d err=%v", len(gotImg), err)
	}
}

func TestSupersetLegacyBlankMediaIDPrependDoesNotMisassignSlot(t *testing.T) {
	t.Parallel()
	m1Bytes := buildSynthJPEG(t, 110, 90)
	m2Bytes := buildSynthJPEG(t, 150, 130)
	m2Sum := sha256.Sum256(m2Bytes)
	m2SHA := hex.EncodeToString(m2Sum[:])

	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x/m1.jpg":
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(m1Bytes)
		case "/x/m2.jpg":
			// Return 404 for M2 so the test proves M2 was reused from local disk rather than re-fetched.
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mgr, libStore, srv, _, _ := setupDouyinDownloadTestEnv(t, handler, 2)
	planner := newFakeXSitePlanner()
	mgr.RegisterWorkPlanner(planner)
	localTransport := site.XMediaTransport("TRACE-X-Test-UA", true)

	const authorUID = "1000000000000000092"
	runSubcase := func(name, targetID string, assetIDs []string, localSource string) {
		t.Run(name, func(t *testing.T) {
			itemDir := filepath.Join(libStore.CacheDir(), "x", authorUID, "posts", targetID)
			if err := os.MkdirAll(filepath.Join(itemDir, "images"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(itemDir, "images", "01.jpg"), m2Bytes, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := libStore.SaveItem(itemDir, library.ItemMetadata{
				Version:              1,
				Site:                 "x",
				Kind:                 "dynamic",
				ID:                   "dynamic:" + targetID,
				RawID:                targetID,
				Status:               "complete",
				Title:                "Legacy blank MediaID prepend",
				Text:                 "Legacy blank MediaID prepend",
				CacheStandardVersion: 2,
				Author:               library.ItemAuthor{Site: "x", UID: authorUID, Name: "Tester"},
				AssetIDs:             assetIDs,
				Media: []library.MediaFile{
					{Role: "image", Path: "images/01.jpg", Bytes: int64(len(m2Bytes)), SHA256: m2SHA, Source: localSource, Width: 150, Height: 130},
				},
				NotePages: []library.NotePageRecord{
					{Index: 1, Kind: "image", MediaID: "", Image: "images/01.jpg", Width: 150, Height: 130},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			planner.setWorkPlan(targetID, func(_ int) (WorkDownloadPlan, error) {
				return WorkDownloadPlan{
					Site: site.X, ItemKey: "x:dynamic:" + targetID, Kind: "dynamic", TargetID: targetID,
					AuthorUID: authorUID, AuthorName: "Tester", Title: "Legacy blank MediaID prepend", Desc: "Legacy blank MediaID prepend",
					Pages: []PlannedNotePage{
						{Index: 1, Kind: "image", MediaID: "3_M1", Width: 110, Height: 90, ImageURLs: []string{srv.URL + "/x/m1.jpg"}},
						{Index: 2, Kind: "image", MediaID: "3_M2", Width: 150, Height: 130, ImageURLs: []string{srv.URL + "/x/m2.jpg"}},
					},
					Transport: localTransport,
				}, nil
			})
			tk, err := mgr.EnqueueXWork(context.Background(), XWorkEnqueueRequest{TargetID: targetID})
			if err != nil {
				t.Fatal(err)
			}
			done := waitForTaskTerminal(t, mgr, tk.TaskID, 10*time.Second)
			if done.Status != "completed" {
				t.Fatalf("prepend superset failed: status=%s err=%s", done.Status, done.ErrorMessage)
			}
			after, ok, err := libStore.GetItem("x:dynamic:" + targetID)
			if err != nil || !ok {
				t.Fatalf("GetItem: ok=%v err=%v", ok, err)
			}
			if len(after.NotePages) != 2 || after.NotePages[0].MediaID != "3_M1" || after.NotePages[1].MediaID != "3_M2" {
				t.Fatalf("unexpected NotePages: %+v", after.NotePages)
			}
			got1, err := os.ReadFile(filepath.Join(after.ItemDir, "images", "01.jpg"))
			if err != nil || !bytes.Equal(got1, m1Bytes) {
				t.Fatalf("images/01.jpg must contain newly downloaded M1 (not shifted M2): len=%d err=%v", len(got1), err)
			}
			got2, err := os.ReadFile(filepath.Join(after.ItemDir, "images", "02.jpg"))
			if err != nil || !bytes.Equal(got2, m2Bytes) {
				t.Fatalf("images/02.jpg must contain preserved local M2: len=%d err=%v", len(got2), err)
			}
		})
	}

	runSubcase("matched_via_AssetIDs", "1000000000000000911", []string{"3_M2"}, "")

	// Direct verification of Source-URL matching when legacy lp.MediaID == "" and AssetIDs == nil
	// (e.g. pre-normalization manifest with Media.Source populated): M1 at index 1 must NOT
	// reuse local M2, while M2 at index 2 MUST match local images/01.jpg.
	t.Run("matched_via_SourceURL_direct", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "images"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "images", "01.jpg"), m2Bytes, 0o600); err != nil {
			t.Fatal(err)
		}
		localMeta := library.ItemMetadata{
			Version: 1, Site: "weibo", Kind: "dynamic", ID: "dynamic:912", RawID: "912",
			Status: "complete", Text: "Legacy source URL prepend", ItemDir: dir,
			CacheStandardVersion: 2,
			Media: []library.MediaFile{
				{Role: "image", Path: "images/01.jpg", Bytes: int64(len(m2Bytes)), SHA256: m2SHA, Source: "https://wx1.sinaimg.cn/large/m2.jpg"},
			},
			NotePages: []library.NotePageRecord{
				{Index: 1, Kind: "image", MediaID: "", Image: "images/01.jpg"},
			},
		}
		plan := WorkDownloadPlan{
			Site: site.Weibo, Kind: "dynamic", Desc: "Legacy source URL prepend",
			Pages: []PlannedNotePage{
				{Index: 1, Kind: "image", MediaID: "m1", ImageURLs: []string{"https://wx1.sinaimg.cn/large/m1.jpg"}},
				{Index: 2, Kind: "image", MediaID: "m2", ImageURLs: []string{"https://wx1.sinaimg.cn/large/m2.jpg"}},
			},
		}
		if notice, isConflict, err := classifyWorkPlanVsLocal(localMeta, plan, "weibo:dynamic:912", "912", nil); err != nil || isConflict {
			t.Fatalf("Source-URL superset triggered false conflict: notice=%+v err=%v", notice, err)
		}
		if _, ok := findReusableLocalPage(localMeta, plan, plan.Pages[0], 1, false); ok {
			t.Fatal("prepended page M1 at index 1 must NOT reuse shifted local M2")
		}
		gotLP, ok := findReusableLocalPage(localMeta, plan, plan.Pages[1], 2, false)
		if !ok || gotLP.Image != "images/01.jpg" {
			t.Fatalf("shifted page M2 at index 2 must reuse local images/01.jpg, got (%+v, %v)", gotLP, ok)
		}
	})
}
