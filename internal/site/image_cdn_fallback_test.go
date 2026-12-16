package site

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func buildSyntheticGrayPlaceholderGIF480x360(t *testing.T, frames int) []byte {
	t.Helper()
	palette := color.Palette{
		color.RGBA{R: 240, G: 240, B: 240, A: 255},
		color.RGBA{R: 180, G: 180, B: 180, A: 255},
		color.RGBA{R: 120, G: 120, B: 120, A: 255},
	}
	if frames <= 1 {
		img := image.NewPaletted(image.Rect(0, 0, 480, 360), palette)
		for y := 150; y < 210; y++ {
			for x := 180; x < 300; x++ {
				img.SetColorIndex(x, y, 2)
			}
		}
		var buf bytes.Buffer
		if err := gif.Encode(&buf, img, nil); err != nil {
			t.Fatalf("encode single-frame placeholder gif: %v", err)
		}
		return buf.Bytes()
	}

	anim := &gif.GIF{
		Image: make([]*image.Paletted, frames),
		Delay: make([]int, frames),
	}
	for i := 0; i < frames; i++ {
		frame := image.NewPaletted(image.Rect(0, 0, 480, 360), palette)
		frame.SetColorIndex(10+i, 10+i, 2)
		anim.Image[i] = frame
		anim.Delay[i] = 8
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("encode multi-frame gif: %v", err)
	}
	return buf.Bytes()
}

func buildSyntheticColorPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 32, G: 128, B: 220, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func TestPublicImageCDNFallbackEligibilityAndBuilders(t *testing.T) {
	allowed := []struct {
		name      string
		rawURL    string
		wantClean string
		wantPhot  string
	}{
		{
			name:      "Weibo unsigned static large jpg",
			rawURL:    "https://wx1.sinaimg.cn/large/001SynthPic01.jpg",
			wantClean: "https://wx1.sinaimg.cn/large/001SynthPic01.jpg",
			wantPhot:  "https://i0.wp.com/wx1.sinaimg.cn/large/001SynthPic01.jpg?ssl=1",
		},
		{
			name:      "Weibo unsigned static gif",
			rawURL:    "https://wx3.sinaimg.cn/large/001SynthAnim02.gif",
			wantClean: "https://wx3.sinaimg.cn/large/001SynthAnim02.gif",
			wantPhot:  "", // Photon skipped on GIF to avoid stripping animation
		},
		{
			name:      "X unsigned pbs.twimg.com with format and name=orig",
			rawURL:    "https://pbs.twimg.com/media/SynthImg01?name=orig&format=JPG",
			wantClean: "https://pbs.twimg.com/media/SynthImg01?format=jpg&name=orig",
			wantPhot:  "", // Photon skipped when origin carries query parameters
		},
		{
			name:      "X queryless legacy :orig path",
			rawURL:    "https://pbs.twimg.com/media/SynthImg02.png:orig",
			wantClean: "https://pbs.twimg.com/media/SynthImg02.png:orig",
			wantPhot:  "https://i0.wp.com/pbs.twimg.com/media/SynthImg02.png:orig?ssl=1",
		},
		{
			name:      "Bilibili public album image strips @ size suffix",
			rawURL:    "https://i0.hdslb.com/bfs/album/synth_cover_01.png@640w_400h.webp",
			wantClean: "https://i0.hdslb.com/bfs/album/synth_cover_01.png",
			wantPhot:  "https://i0.wp.com/i0.hdslb.com/bfs/album/synth_cover_01.png?ssl=1",
		},
	}

	for _, tc := range allowed {
		t.Run(tc.name, func(t *testing.T) {
			clean, parsed, ok := IsEligibleForPublicImageCDNFallback(tc.rawURL, false)
			if !ok {
				t.Fatalf("IsEligibleForPublicImageCDNFallback(%q) = false, want true", tc.rawURL)
			}
			if clean != tc.wantClean {
				t.Fatalf("clean URL = %q, want %q", clean, tc.wantClean)
			}
			phot, photOK := BuildPhotonCacheURL(parsed, clean)
			if tc.wantPhot == "" {
				if photOK {
					t.Fatalf("BuildPhotonCacheURL(%q) = %q, want skipped", clean, phot)
				}
			} else if !photOK || phot != tc.wantPhot {
				t.Fatalf("BuildPhotonCacheURL(%q) = (%q, %v), want (%q, true)", clean, phot, photOK, tc.wantPhot)
			}
			wsrv, wsrvOK := BuildWsrvCacheURL(parsed, clean)
			if !wsrvOK || wsrv != "https://wsrv.nl/?url="+url.QueryEscape(clean)+"&n=-1&q=100" {
				t.Fatalf("BuildWsrvCacheURL(%q) = (%q, %v)", clean, wsrv, wsrvOK)
			}
			wb, wbOK := BuildWaybackRawEarliestURL(parsed, clean)
			if !wbOK || wb != "https://web.archive.org/web/0id_/"+clean {
				t.Fatalf("BuildWaybackRawEarliestURL(%q) = (%q, %v)", clean, wb, wbOK)
			}
		})
	}

	rejected := []string{
		"",
		"http://wx1.sinaimg.cn/large/001SynthPic.jpg",
		"https://wx1.sinaimg.cn:8443/large/001SynthPic.jpg",
		"https://user:pass@wx1.sinaimg.cn/large/001SynthPic.jpg",
		"https://wx1.sinaimg.cn/large/001SynthPic.jpg?ssig=SynthSig&Expires=1763700000&KID=unistore",
		"https://wx1.sinaimg.cn/large/001SynthPic.jpg?SUB=SynthSubCookie",
		"https://wx1.sinaimg.cn/large/001SynthPic.jpg?extra=1",
		"https://livephoto.us.sinaimg.cn/001SynthLive.jpg",
		"https://f.video.weibocdn.com/o0/001SynthVid.mp4?ssig=SynthSig",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-0813/cover.jpeg?x-expires=1763099999&x-signature=SynthSig",
		"https://p3-pc.douyinpic.com/img/tos-cn-i-0813/note.jpeg?a_bogus=SynthBogus",
		"https://ton.x.com/i/ton/data/dm/1001/private.jpg",
		"https://ton.twitter.com/i/ton/data/dm/1001/private.jpg",
		"https://video.twimg.com/ext_tw_video/1/pu/vid/clip.mp4",
		"https://pbs.twimg.com/media/SynthImg01?format=jpg&token=SynthSecret",
		"https://pbs.twimg.com/media/SynthImg01?format=jpg&auth_token=SynthAuth",
		"https://pbs.twimg.com/media/SynthImg01?format=jpg&ct0=SynthCsrf",
		"https://pbs.twimg.com/media/SynthImg01?format=jpg;token=SynthSemi",
		"https://i0.hdslb.com/bfs/subtitle/synth.json",
		"https://i0.hdslb.com/bfs/album/synth.jpg?auth_key=1763700000-0-0-synth",
		"https://evil.example.com/large/001SynthPic.jpg",
	}
	for _, raw := range rejected {
		if clean, _, ok := IsEligibleForPublicImageCDNFallback(raw, false); ok {
			t.Fatalf("IsEligibleForPublicImageCDNFallback(%q) unexpectedly allowed (%q)", raw, clean)
		}
	}
}

func TestShouldAttemptImageCDNFallbackRespectsRiskAndRateLimits(t *testing.T) {
	if !ShouldAttemptImageCDNFallback(nil, true) {
		t.Fatal("expected sawPlaceholder=true to allow fallback")
	}
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound, http.StatusGone} {
		err := &Error{Site: Weibo, Kind: ErrKindUnavailable, HTTPStatus: status}
		if !ShouldAttemptImageCDNFallback(err, false) {
			t.Fatalf("expected HTTP %d to allow fallback", status)
		}
	}
	disallowed := []error{
		nil,
		context.Canceled,
		context.DeadlineExceeded,
		&Error{Site: Weibo, Kind: ErrKindRateLimited, HTTPStatus: http.StatusTooManyRequests},
		&Error{Site: Weibo, Kind: ErrKindRiskControl, HTTPStatus: 432},
		&Error{Site: Bilibili, Kind: ErrKindRiskControl, HTTPStatus: http.StatusPreconditionFailed},
		&Error{Site: X, Kind: ErrKindAuthRequired, HTTPStatus: http.StatusUnauthorized},
		&Error{Site: X, Kind: ErrKindBlocked, Message: "图片体积超出安全上限"},
		&Error{Site: Weibo, Kind: ErrKindNetwork, HTTPStatus: http.StatusBadGateway},
	}
	for _, err := range disallowed {
		if ShouldAttemptImageCDNFallback(err, false) {
			t.Fatalf("ShouldAttemptImageCDNFallback(%v) = true, want false", err)
		}
	}
}

func TestPlaceholderDetectionAndExistingImageValidation(t *testing.T) {
	placeholder480 := buildSyntheticGrayPlaceholderGIF480x360(t, 1)
	anim480 := buildSyntheticGrayPlaceholderGIF480x360(t, 2)
	realPNG := buildSyntheticColorPNG(t, 64, 64)

	// Signal 3 catches 1-frame 480x360 grayscale GIF on Weibo non-GIF slots (even when expected dimensions are unknown).
	if !LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, placeholder480, "", 0, 0, false) {
		t.Fatal("expected 1-frame 480x360 grayscale GIF to be flagged as expired placeholder on Weibo non-GIF slot")
	}
	if !LooksLikeExpiredPlaceholderImageBytes(placeholder480, "https://wx1.sinaimg.cn/large/001.jpg", 0, 0, false) {
		t.Fatal("expected 1-frame 480x360 grayscale GIF to be flagged as expired placeholder on Weibo .jpg URL")
	}
	// Signal 3 MUST NOT apply to Weibo GIF slots (isGIFSlot=true or .gif source URL) or non-Weibo sites.
	if LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, placeholder480, "https://wx1.sinaimg.cn/large/001.gif", 0, 0, true) {
		t.Fatal("Signal 3 must not flag 1-frame 480x360 grayscale GIF on Weibo GIF slot")
	}
	if LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, placeholder480, "https://wx1.sinaimg.cn/large/001.gif", 0, 0, false) {
		t.Fatal("Signal 3 must not flag 1-frame 480x360 grayscale GIF when source URL explicitly names .gif")
	}
	for _, otherSite := range []ID{Bilibili, Douyin, X} {
		if LooksLikeExpiredPlaceholderImageBytesForSite(otherSite, placeholder480, "", 0, 0, false) {
			t.Fatalf("Signal 3 must not flag 1-frame 480x360 grayscale GIF on non-Weibo site %q", otherSite)
		}
		if LooksLikeExpiredPlaceholderImageBytesForSite(otherSite, placeholder480, "https://cdn.example.com/001.gif", 480, 360, false) {
			t.Fatalf("Signal 3 must not flag matching-dim 480x360 GIF on non-Weibo site %q", otherSite)
		}
		// Signal 1 (non-GIF URL) and Signal 2 (dimension mismatch) remain active for non-GIF slots.
		if !LooksLikeExpiredPlaceholderImageBytesForSite(otherSite, placeholder480, "https://cdn.example.com/001.jpg", 480, 360, false) {
			t.Fatalf("Signal 1 must remain active for .jpg URL on site %q", otherSite)
		}
		if !LooksLikeExpiredPlaceholderImageBytesForSite(otherSite, placeholder480, "", 1080, 1440, false) {
			t.Fatalf("Signal 2 must remain active for dimension mismatch on site %q", otherSite)
		}
	}
	// Multi-frame 480x360 grayscale animated GIF is NEVER misclassified as placeholder.
	if LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, anim480, "https://wx1.sinaimg.cn/large/001.gif", 480, 360, true) {
		t.Fatal("genuine multi-frame animated GIF must never be flagged as placeholder")
	}

	tmpDir := t.TempDir()
	validPath := filepath.Join(tmpDir, "valid.png")
	if err := os.WriteFile(validPath, realPNG, 0o600); err != nil {
		t.Fatal(err)
	}
	if ext, sz, shaHex, ok := ValidateExistingImageFile(validPath, "", 64, 64, false); !ok || shaHex == "" || ext != ".png" || sz != int64(len(realPNG)) {
		t.Fatalf("ValidateExistingImageFile(valid.png) = (%q, %d, %q, %v)", ext, sz, shaHex, ok)
	}

	phPath := filepath.Join(tmpDir, "placeholder.gif")
	if err := os.WriteFile(phPath, placeholder480, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := ValidateExistingImageFile(phPath, "https://wx1.sinaimg.cn/large/001.jpg", 1080, 1440, false); ok {
		t.Fatal("ValidateExistingImageFile(placeholder.gif) = ok, want false")
	}

	htmlPath := filepath.Join(tmpDir, "fake.jpg")
	if err := os.WriteFile(htmlPath, []byte("<!DOCTYPE html><html>404</html>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, ok := ValidateExistingImageFile(htmlPath, "", 0, 0, false); ok {
		t.Fatal("ValidateExistingImageFile accepted disguised HTML")
	}
}

func buildSyntheticGIF(t *testing.T, w, h, frames int, palette color.Palette) []byte {
	t.Helper()
	if frames <= 1 {
		img := image.NewPaletted(image.Rect(0, 0, w, h), palette)
		for y := h / 3; y < (h*2)/3; y++ {
			for x := w / 3; x < (w*2)/3; x++ {
				img.SetColorIndex(x, y, uint8(len(palette)-1))
			}
		}
		var buf bytes.Buffer
		if err := gif.Encode(&buf, img, nil); err != nil {
			t.Fatalf("encode single-frame %dx%d gif: %v", w, h, err)
		}
		return buf.Bytes()
	}
	anim := &gif.GIF{
		Image: make([]*image.Paletted, frames),
		Delay: make([]int, frames),
	}
	for i := 0; i < frames; i++ {
		frame := image.NewPaletted(image.Rect(0, 0, w, h), palette)
		frame.SetColorIndex(10+i, 10+i, uint8(len(palette)-1))
		anim.Image[i] = frame
		anim.Delay[i] = 8
	}
	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, anim); err != nil {
		t.Fatalf("encode multi-frame %dx%d gif: %v", w, h, err)
	}
	return buf.Bytes()
}

func TestPortrait360x480PlaceholderGIFDetection(t *testing.T) {
	grayPalette := color.Palette{
		color.RGBA{R: 240, G: 240, B: 240, A: 255},
		color.RGBA{R: 180, G: 180, B: 180, A: 255},
		color.RGBA{R: 120, G: 120, B: 120, A: 255},
	}
	colorPalette := color.Palette{
		color.RGBA{R: 220, G: 40, B: 40, A: 255},
		color.RGBA{R: 40, G: 180, B: 60, A: 255},
		color.RGBA{R: 30, G: 90, B: 230, A: 255},
	}

	portraitPlaceholder := buildSyntheticGIF(t, 360, 480, 1, grayPalette)
	portraitMultiFrame := buildSyntheticGIF(t, 360, 480, 2, grayPalette)
	portraitColorful := buildSyntheticGIF(t, 360, 480, 1, colorPalette)

	// Portrait 360x480 single-frame grayscale GIF is caught ONLY on Weibo non-GIF slots.
	if !LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, portraitPlaceholder, "https://wx1.sinaimg.cn/large/001.jpg", 0, 0, false) {
		t.Fatal("expected 1-frame 360x480 grayscale GIF to be flagged as expired placeholder on Weibo static slot")
	}
	if !LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, portraitPlaceholder, "", 0, 0, false) {
		t.Fatal("expected 1-frame 360x480 grayscale GIF to be flagged as expired placeholder on Weibo static slot with empty URL")
	}
	if LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, portraitPlaceholder, "https://wx1.sinaimg.cn/large/001.gif", 0, 0, true) {
		t.Fatal("Signal 3 must NOT flag 1-frame 360x480 grayscale GIF on Weibo GIF slot")
	}
	if LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, portraitPlaceholder, "https://wx1.sinaimg.cn/large/001.gif", 0, 0, false) {
		t.Fatal("Signal 3 must NOT flag 1-frame 360x480 grayscale GIF when URL explicitly names .gif")
	}
	for _, otherSite := range []ID{Bilibili, Douyin, X} {
		if LooksLikeExpiredPlaceholderImageBytesForSite(otherSite, portraitPlaceholder, "", 0, 0, false) {
			t.Fatalf("Signal 3 must NOT flag 1-frame 360x480 grayscale GIF on non-Weibo site %q", otherSite)
		}
	}
	// Multi-frame 360x480 grayscale GIF must NOT be misclassified.
	if LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, portraitMultiFrame, "https://wx1.sinaimg.cn/large/001.gif", 360, 480, true) {
		t.Fatal("genuine multi-frame 360x480 GIF must not be flagged as placeholder")
	}
	// Colorful 1-frame 360x480 GIF must NOT be misclassified by Signal 3.
	if LooksLikeExpiredPlaceholderImageBytesForSite(Weibo, portraitColorful, "", 0, 0, false) {
		t.Fatal("colorful 1-frame 360x480 GIF must not be flagged as grayscale placeholder")
	}
}

func TestFetchPublicImageCDNFallbackRecoversViaWaybackAndStripsHeaders(t *testing.T) {
	placeholderGIF := buildSyntheticGrayPlaceholderGIF480x360(t, 1)
	genuinePNG := buildSyntheticColorPNG(t, 120, 90)

	var (
		p1Hits       atomic.Int32
		p2Hits       atomic.Int32
		p3InitHits   atomic.Int32
		p3SnapHits   atomic.Int32
		headerLeaked atomic.Bool
	)

	checkCleanHeaders := func(r *http.Request) {
		for _, h := range []string{"Cookie", "Authorization", "X-Csrf-Token", "X-XSRF-TOKEN", "Referer", "Origin"} {
			if r.Header.Get(h) != "" {
				headerLeaked.Store(true)
			}
		}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		checkCleanHeaders(r)
		switch {
		case r.URL.Path == "/wsrv":
			p1Hits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"status":"error","code":404,"message":"The requested URL returned error: 404"}`))
		case r.URL.Path == "/photon":
			p2Hits.Add(1)
			// Provider 2 cached Sina's 480x360 deleted placeholder GIF -> must be rejected!
			w.Header().Set("Content-Type", "image/gif")
			_, _ = w.Write(placeholderGIF)
		case strings.HasPrefix(r.URL.Path, "/web/0id_/"):
			p3InitHits.Add(1)
			http.Redirect(w, r, "/web/20250101000000id_/https://wx1.sinaimg.cn/large/001SynthRecovered.png", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/web/20250101000000id_/"):
			p3SnapHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(genuinePNG)
		case r.URL.Path == "/escape":
			http.Redirect(w, r, "https://evil.example.com/hijack.png", http.StatusFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Without explicit Providers in AllowLocalhost mode, zero requests must be issued.
	if _, _, _, ok := FetchPublicImageCDNFallback(
		context.Background(),
		PublicImageCDNFallbackConfig{AllowLocalhost: true},
		"https://wx1.sinaimg.cn/large/001SynthRecovered.png",
		DefaultMaxImageBytes,
		0, 0, false,
	); ok || p1Hits.Load() != 0 {
		t.Fatalf("AllowLocalhost with empty Providers must make 0 calls, got ok=%v hits=%d", ok, p1Hits.Load())
	}

	providers := []PublicImageCDNProvider{
		{
			Name:           "wsrv-local",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL: func(_ *url.URL, clean string) (string, bool) {
				return srv.URL + "/wsrv?url=" + url.QueryEscape(clean) + "&n=-1", true
			},
		},
		{
			Name:           "photon-local",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL: func(_ *url.URL, _ string) (string, bool) {
				return srv.URL + "/photon", true
			},
		},
		{
			Name:           "escape-local",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   2,
			BuildURL: func(_ *url.URL, _ string) (string, bool) {
				return srv.URL + "/escape", true
			},
		},
		{
			Name:           "wayback-local",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   3,
			BuildURL: func(_ *url.URL, clean string) (string, bool) {
				return srv.URL + "/web/0id_/" + clean, true
			},
		},
	}

	got, ct, provName, ok := FetchPublicImageCDNFallback(
		context.Background(),
		PublicImageCDNFallbackConfig{
			Providers:      providers,
			AllowLocalhost: true,
			UserAgent:      "TRACE-Test-Fallback-UA",
		},
		"https://wx1.sinaimg.cn/large/001SynthRecovered.png",
		DefaultMaxImageBytes,
		120, 90, false,
	)
	if !ok {
		t.Fatal("expected FetchPublicImageCDNFallback to recover image from wayback-local")
	}
	if provName != "wayback-local" || ct != "image/png" || !bytes.Equal(got, genuinePNG) {
		t.Fatalf("recovered (%q, %q, %d bytes), want (wayback-local, image/png, %d bytes)", provName, ct, len(got), len(genuinePNG))
	}
	if headerLeaked.Load() {
		t.Fatal("sensitive header leaked to public CDN fallback provider")
	}
	if p1Hits.Load() != 1 || p2Hits.Load() != 1 || p3InitHits.Load() != 1 || p3SnapHits.Load() != 1 {
		t.Fatalf("unexpected provider hit counts: p1=%d p2=%d p3Init=%d p3Snap=%d",
			p1Hits.Load(), p2Hits.Load(), p3InitHits.Load(), p3SnapHits.Load())
	}
}

func TestDefaultPublicImageCDNProvidersOrderLosslessFirst(t *testing.T) {
	provs := DefaultPublicImageCDNProviders()
	want := []string{"wayback", "wsrv", "photon"}
	if len(provs) != len(want) {
		t.Fatalf("len(DefaultPublicImageCDNProviders()) = %d, want %d", len(provs), len(want))
	}
	for i, w := range want {
		if provs[i].Name != w {
			t.Fatalf("provider[%d].Name = %q, want %q", i, provs[i].Name, w)
		}
	}
}

func TestFetchPublicImageCDNFallbackSkipsPhotonForGIFSlots(t *testing.T) {
	animGIF := buildSyntheticGrayPlaceholderGIF480x360(t, 2)
	var photonHits, wsrvHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/photon":
			photonHits.Add(1)
			w.Header().Set("Content-Type", "image/gif")
			_, _ = w.Write(animGIF)
		case "/wsrv":
			wsrvHits.Add(1)
			w.Header().Set("Content-Type", "image/gif")
			_, _ = w.Write(animGIF)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	providers := []PublicImageCDNProvider{
		{
			Name:           "photon",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL: func(_ *url.URL, _ string) (string, bool) {
				return srv.URL + "/photon", true
			},
		},
		{
			Name:           "wsrv",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL: func(_ *url.URL, _ string) (string, bool) {
				return srv.URL + "/wsrv", true
			},
		},
	}

	// Case 1: isGIFSlot == true on non-.gif URL must skip photon.
	got, ct, prov, ok := FetchPublicImageCDNFallback(
		context.Background(),
		PublicImageCDNFallbackConfig{Providers: providers, AllowLocalhost: true},
		"https://wx1.sinaimg.cn/large/001SynthAnimSlot.png",
		DefaultMaxImageBytes, 480, 360, true,
	)
	if !ok || prov != "wsrv" || ct != "image/gif" || !bytes.Equal(got, animGIF) {
		t.Fatalf("case 1 got (ok=%v prov=%q ct=%q len=%d), want wsrv image/gif", ok, prov, ct, len(got))
	}
	if photonHits.Load() != 0 || wsrvHits.Load() != 1 {
		t.Fatalf("case 1 hits: photon=%d wsrv=%d, want 0 and 1", photonHits.Load(), wsrvHits.Load())
	}

	// Case 2: .gif URL even with isGIFSlot == false must skip photon.
	got, ct, prov, ok = FetchPublicImageCDNFallback(
		context.Background(),
		PublicImageCDNFallbackConfig{Providers: providers, AllowLocalhost: true},
		"https://wx1.sinaimg.cn/large/001SynthAnimExt.gif",
		DefaultMaxImageBytes, 480, 360, false,
	)
	if !ok || prov != "wsrv" || ct != "image/gif" || !bytes.Equal(got, animGIF) {
		t.Fatalf("case 2 got (ok=%v prov=%q ct=%q len=%d), want wsrv image/gif", ok, prov, ct, len(got))
	}
	if photonHits.Load() != 0 || wsrvHits.Load() != 2 {
		t.Fatalf("case 2 hits: photon=%d wsrv=%d, want 0 and 2", photonHits.Load(), wsrvHits.Load())
	}
}

func TestFetchPublicImageCDNFallbackPerProviderTimeoutMovesToNextProvider(t *testing.T) {
	t.Parallel()
	genuinePNG := buildSyntheticColorPNG(t, 64, 64)
	var slowHits, fastHits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			slowHits.Add(1)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		case "/fast":
			fastHits.Add(1)
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(genuinePNG)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	providers := []PublicImageCDNProvider{
		{
			Name:           "slow-prov",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/slow", true },
		},
		{
			Name:           "fast-prov",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/fast", true },
		},
	}

	start := time.Now()
	got, ct, prov, ok := FetchPublicImageCDNFallback(
		context.Background(),
		PublicImageCDNFallbackConfig{
			Providers:       providers,
			AllowLocalhost:  true,
			ProviderTimeout: 80 * time.Millisecond,
			TotalTimeout:    2 * time.Second,
		},
		"https://wx1.sinaimg.cn/large/001SynthSlowTimeout.png",
		DefaultMaxImageBytes, 64, 64, false,
	)
	elapsed := time.Since(start)
	if !ok || prov != "fast-prov" || ct != "image/png" || !bytes.Equal(got, genuinePNG) {
		t.Fatalf("got (ok=%v prov=%q ct=%q len=%d), want fast-prov image/png", ok, prov, ct, len(got))
	}
	if slowHits.Load() != 1 || fastHits.Load() != 1 {
		t.Fatalf("hits slow=%d fast=%d, want 1 and 1", slowHits.Load(), fastHits.Load())
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("per-provider timeout took %s, expected fast failover well under 1.5s", elapsed)
	}
}

func TestFetchPublicImageCDNFallbackTotalBudgetStopsRemainingProviders(t *testing.T) {
	t.Parallel()
	var p1Hits, p2Hits, p3Hits atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/p1":
			p1Hits.Add(1)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		case "/p2":
			p2Hits.Add(1)
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		case "/p3":
			p3Hits.Add(1)
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	providers := []PublicImageCDNProvider{
		{
			Name:           "slow-1",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/p1", true },
		},
		{
			Name:           "slow-2",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/p2", true },
		},
		{
			Name:           "never-reached",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/p3", true },
		},
	}

	start := time.Now()
	_, _, _, ok := FetchPublicImageCDNFallback(
		context.Background(),
		PublicImageCDNFallbackConfig{
			Providers:       providers,
			AllowLocalhost:  true,
			ProviderTimeout: 80 * time.Millisecond,
			TotalTimeout:    150 * time.Millisecond,
		},
		"https://wx1.sinaimg.cn/large/001SynthTotalBudget.png",
		DefaultMaxImageBytes, 64, 64, false,
	)
	elapsed := time.Since(start)
	if ok {
		t.Fatal("expected fallback to fail once total budget expired")
	}
	if p1Hits.Load() != 1 || p3Hits.Load() != 0 {
		t.Fatalf("hits p1=%d p2=%d p3=%d, want p1=1 and p3=0", p1Hits.Load(), p2Hits.Load(), p3Hits.Load())
	}
	if elapsed > 1500*time.Millisecond {
		t.Fatalf("total budget took %s, expected bounded exit", elapsed)
	}
}

func TestFetchPublicImageCDNFallbackProviderCooldownLifecycle(t *testing.T) {
	genuinePNG := buildSyntheticColorPNG(t, 48, 48)
	var (
		flakyHits    atomic.Int32
		flakyHang    atomic.Bool
		backupHits   atomic.Int32
		backupServe  atomic.Bool
		resetHits    atomic.Int32
		resetHang    atomic.Bool
		clockMu      sync.Mutex
		fakeNow      = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		cooldownMu   sync.Mutex
		cooldownLogs []string
	)
	flakyHang.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/flaky":
			flakyHits.Add(1)
			if flakyHang.Load() {
				select {
				case <-r.Context().Done():
				case <-time.After(3 * time.Second):
				}
				return
			}
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(genuinePNG)
		case "/backup":
			backupHits.Add(1)
			if backupServe.Load() {
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(genuinePNG)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		case "/reset":
			resetHits.Add(1)
			if resetHang.Load() {
				select {
				case <-r.Context().Done():
				case <-time.After(3 * time.Second):
				}
				return
			}
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}

	tracker := newFallbackProviderCooldown(2, 10*time.Minute, nowFn)
	providers := []PublicImageCDNProvider{
		{
			Name:           "flaky-prov",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/flaky", true },
		},
		{
			Name:           "backup-prov",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/backup", true },
		},
	}

	cfg := PublicImageCDNFallbackConfig{
		Providers:       providers,
		AllowLocalhost:  true,
		ProviderTimeout: 60 * time.Millisecond,
		TotalTimeout:    2 * time.Second,
		cooldown:        tracker,
		OnProviderCooldown: func(provider string, cooldown time.Duration) {
			cooldownMu.Lock()
			cooldownLogs = append(cooldownLogs, provider+":"+cooldown.String())
			cooldownMu.Unlock()
		},
	}

	// Failure #1: flaky-prov times out once -> below threshold, no cooldown yet.
	if _, _, _, ok := FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthCD1.png", DefaultMaxImageBytes, 48, 48, false); ok {
		t.Fatal("call 1 unexpectedly succeeded")
	}
	if flakyHits.Load() != 1 || backupHits.Load() != 1 {
		t.Fatalf("after call 1: flaky=%d backup=%d, want 1 and 1", flakyHits.Load(), backupHits.Load())
	}
	cooldownMu.Lock()
	if len(cooldownLogs) != 0 {
		t.Fatalf("unexpected early cooldown after 1 failure: %v", cooldownLogs)
	}
	cooldownMu.Unlock()

	// Failure #2: flaky-prov times out a second consecutive time -> enters 10m cooldown and fires callback once.
	if _, _, _, ok := FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthCD2.png", DefaultMaxImageBytes, 48, 48, false); ok {
		t.Fatal("call 2 unexpectedly succeeded")
	}
	if flakyHits.Load() != 2 || backupHits.Load() != 2 {
		t.Fatalf("after call 2: flaky=%d backup=%d, want 2 and 2", flakyHits.Load(), backupHits.Load())
	}
	cooldownMu.Lock()
	if len(cooldownLogs) != 1 || cooldownLogs[0] != "flaky-prov:10m0s" {
		t.Fatalf("cooldown callback logs = %v, want [flaky-prov:10m0s]", cooldownLogs)
	}
	cooldownMu.Unlock()

	// Call #3 during cooldown: flaky-prov is skipped with 0 requests; backup-prov recovers immediately.
	backupServe.Store(true)
	got, ct, prov, ok := FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthCD3.png", DefaultMaxImageBytes, 48, 48, false)
	if !ok || prov != "backup-prov" || ct != "image/png" || !bytes.Equal(got, genuinePNG) {
		t.Fatalf("call 3 got (ok=%v prov=%q ct=%q), want backup-prov image/png", ok, prov, ct)
	}
	if flakyHits.Load() != 2 || backupHits.Load() != 3 {
		t.Fatalf("during cooldown: flaky=%d backup=%d, want 2 (skipped!) and 3", flakyHits.Load(), backupHits.Load())
	}

	// Non-timeout HTTP 404 resets consecutive failure streak (timeout -> 404 -> timeout must NOT trigger cooldown).
	resetCfg := PublicImageCDNFallbackConfig{
		Providers: []PublicImageCDNProvider{{
			Name:           "reset-prov",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/reset", true },
		}},
		AllowLocalhost:  true,
		ProviderTimeout: 60 * time.Millisecond,
		TotalTimeout:    2 * time.Second,
		cooldown:        tracker,
		OnProviderCooldown: func(provider string, cooldown time.Duration) {
			cooldownMu.Lock()
			cooldownLogs = append(cooldownLogs, provider+":"+cooldown.String())
			cooldownMu.Unlock()
		},
	}
	resetHang.Store(true)
	_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), resetCfg, "https://wx1.sinaimg.cn/large/001SynthReset1.png", DefaultMaxImageBytes, 48, 48, false)
	resetHang.Store(false) // Fast 404 resets failure streak!
	_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), resetCfg, "https://wx1.sinaimg.cn/large/001SynthReset2.png", DefaultMaxImageBytes, 48, 48, false)
	resetHang.Store(true)
	_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), resetCfg, "https://wx1.sinaimg.cn/large/001SynthReset3.png", DefaultMaxImageBytes, 48, 48, false)
	if tracker.inCooldown("reset-prov") {
		t.Fatal("reset-prov entered cooldown despite intervening non-timeout 404 response")
	}
	if resetHits.Load() != 3 {
		t.Fatalf("resetHits = %d, want 3", resetHits.Load())
	}

	// Caller cancellation must NOT increment provider failure streak or trigger cooldown.
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, _ = FetchPublicImageCDNFallback(cancelCtx, resetCfg, "https://wx1.sinaimg.cn/large/001SynthCancel.png", DefaultMaxImageBytes, 48, 48, false)
	if tracker.inCooldown("reset-prov") {
		t.Fatal("caller context cancellation must not trigger provider cooldown")
	}

	// Advance clock past cooldown expiry -> flaky-prov is probed again and recovers cleanly.
	advance(11 * time.Minute)
	flakyHang.Store(false)
	backupServe.Store(false)
	got, ct, prov, ok = FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthCD4.png", DefaultMaxImageBytes, 48, 48, false)
	if !ok || prov != "flaky-prov" || ct != "image/png" || !bytes.Equal(got, genuinePNG) {
		t.Fatalf("post-cooldown call got (ok=%v prov=%q ct=%q), want flaky-prov image/png", ok, prov, ct)
	}
	if flakyHits.Load() != 3 {
		t.Fatalf("post-cooldown flakyHits = %d, want 3", flakyHits.Load())
	}

	// Proxy setting change (proxyGen bump) immediately clears an active cooldown.
	flakyHang.Store(true)
	_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthPG1.png", DefaultMaxImageBytes, 48, 48, false)
	_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthPG2.png", DefaultMaxImageBytes, 48, 48, false)
	if !tracker.inCooldown("flaky-prov") {
		t.Fatal("expected flaky-prov back in cooldown after 2 fresh timeouts")
	}
	proxyGen.Add(1)
	if tracker.inCooldown("flaky-prov") {
		t.Fatal("expected proxyGen bump to clear provider cooldown immediately")
	}

	// Default behavior in unit test mode (AllowLocalhost: true, cfg.cooldown == nil):
	// process-level cooldown is disabled so custom loopback tests stay deterministic.
	var localHits atomic.Int32
	localSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		localHits.Add(1)
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer localSrv.Close()
	localCfg := PublicImageCDNFallbackConfig{
		Providers: []PublicImageCDNProvider{{
			Name:           "wayback",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return localSrv.URL + "/hang", true },
		}},
		AllowLocalhost:  true,
		ProviderTimeout: 40 * time.Millisecond,
		TotalTimeout:    500 * time.Millisecond,
	}
	for i := 0; i < 3; i++ {
		_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), localCfg, "https://wx1.sinaimg.cn/large/001SynthLocalNoCD.png", DefaultMaxImageBytes, 48, 48, false)
	}
	if localHits.Load() != 3 {
		t.Fatalf("AllowLocalhost custom-provider mode should disable process cooldown, got %d hits, want 3", localHits.Load())
	}
	if defaultFallbackCooldown.inCooldown("wayback") {
		t.Fatal("AllowLocalhost test polluted process-level defaultFallbackCooldown")
	}

	// Body-read stall after 200 OK headers must also time out within ProviderTimeout and count toward cooldown.
	var bodyStallHits atomic.Int32
	stallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyStallHits.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer stallSrv.Close()

	bodyTracker := newFallbackProviderCooldown(2, 10*time.Minute, nowFn)
	var bodyCooldownCount atomic.Int32
	bodyCfg := PublicImageCDNFallbackConfig{
		Providers: []PublicImageCDNProvider{{
			Name:           "body-stall-prov",
			AllowedDomains: []string{"127.0.0.1"},
			MaxRedirects:   1,
			BuildURL:       func(_ *url.URL, _ string) (string, bool) { return stallSrv.URL + "/stall", true },
		}},
		AllowLocalhost:  true,
		ProviderTimeout: 60 * time.Millisecond,
		TotalTimeout:    2 * time.Second,
		cooldown:        bodyTracker,
		OnProviderCooldown: func(provider string, cooldown time.Duration) {
			if provider == "body-stall-prov" && cooldown == 10*time.Minute {
				bodyCooldownCount.Add(1)
			}
		},
	}
	for i := 0; i < 3; i++ {
		_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), bodyCfg, "https://wx1.sinaimg.cn/large/001SynthBodyStall.png", DefaultMaxImageBytes, 48, 48, false)
	}
	if bodyStallHits.Load() != 2 || bodyCooldownCount.Load() != 1 || !bodyTracker.inCooldown("body-stall-prov") {
		t.Fatalf("body-stall cooldown state: hits=%d callbacks=%d inCooldown=%v, want 2, 1, true",
			bodyStallHits.Load(), bodyCooldownCount.Load(), bodyTracker.inCooldown("body-stall-prov"))
	}

	// Shared pooled transport is reused across calls when proxyGen is unchanged.
	tr1 := getSharedFallbackTransport()
	tr2 := getSharedFallbackTransport()
	if tr1 == nil || tr1 != tr2 {
		t.Fatalf("expected getSharedFallbackTransport to reuse pooled *http.Transport instance (tr1=%p tr2=%p)", tr1, tr2)
	}
}

func TestFetchPublicImageCDNFallbackConcurrentResponseDoesNotClearActiveCooldown(t *testing.T) {
	genuinePNG := buildSyntheticColorPNG(t, 48, 48)

	runConcurrentCooldownCase := func(t *testing.T, inflightStatus int, inflightBody []byte, wantInflightOK bool) {
		t.Helper()
		var (
			primaryHits atomic.Int32
			backupHits  atomic.Int32
			enteredCh   = make(chan struct{})
			releaseCh   = make(chan struct{})
			enterOnce   sync.Once
			releaseOnce sync.Once
			cdCount     atomic.Int32
		)
		release := func() { releaseOnce.Do(func() { close(releaseCh) }) }

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/primary":
				primaryHits.Add(1)
				if strings.Contains(strings.ToLower(r.URL.RawQuery), "inflight") {
					enterOnce.Do(func() { close(enteredCh) })
					select {
					case <-releaseCh:
					case <-r.Context().Done():
						return
					}
					if inflightStatus == http.StatusOK {
						w.Header().Set("Content-Type", "image/png")
					}
					w.WriteHeader(inflightStatus)
					if len(inflightBody) > 0 {
						_, _ = w.Write(inflightBody)
					}
					return
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			case "/backup":
				backupHits.Add(1)
				w.Header().Set("Content-Type", "image/png")
				_, _ = w.Write(genuinePNG)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()
		defer release()

		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		tracker := newFallbackProviderCooldown(2, 10*time.Minute, func() time.Time { return now })
		cfg := PublicImageCDNFallbackConfig{
			Providers: []PublicImageCDNProvider{
				{
					Name:           "wayback-local",
					AllowedDomains: []string{"127.0.0.1"},
					MaxRedirects:   1,
					BuildURL: func(_ *url.URL, clean string) (string, bool) {
						return srv.URL + "/primary?src=" + url.QueryEscape(clean), true
					},
				},
				{
					Name:           "backup-local",
					AllowedDomains: []string{"127.0.0.1"},
					MaxRedirects:   1,
					BuildURL: func(_ *url.URL, _ string) (string, bool) {
						return srv.URL + "/backup", true
					},
				},
			},
			AllowLocalhost:  true,
			ProviderTimeout: 2 * time.Second,
			TotalTimeout:    4 * time.Second,
			cooldown:        tracker,
			OnProviderCooldown: func(provider string, cooldown time.Duration) {
				if provider == "wayback-local" && cooldown == 10*time.Minute {
					cdCount.Add(1)
				}
			},
		}

		// Launch Worker A before any failures occur and wait until it is in flight.
		type result struct {
			prov string
			ok   bool
		}
		resCh := make(chan result, 1)
		go func() {
			_, _, prov, ok := FetchPublicImageCDNFallback(
				context.Background(), cfg,
				"https://wx1.sinaimg.cn/large/001SynthInflight.png",
				DefaultMaxImageBytes, 48, 48, false,
			)
			resCh <- result{prov: prov, ok: ok}
		}()

		select {
		case <-enteredCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for in-flight worker to reach server")
		}

		// While Worker A is in flight, two 503 failures trip the 10m cooldown.
		for i := 0; i < 2; i++ {
			_, _, prov, ok := FetchPublicImageCDNFallback(
				context.Background(), cfg,
				"https://wx1.sinaimg.cn/large/001SynthFail.png",
				DefaultMaxImageBytes, 48, 48, false,
			)
			if !ok || prov != "backup-local" {
				t.Fatalf("failing call %d = (ok=%v prov=%q), want backup-local", i+1, ok, prov)
			}
		}
		if !tracker.inCooldown("wayback-local") || cdCount.Load() != 1 {
			t.Fatalf("before release: inCooldown=%v callbacks=%d, want true and 1", tracker.inCooldown("wayback-local"), cdCount.Load())
		}

		// Release Worker A so its response completes during the active cooldown.
		release()
		var gotA result
		select {
		case gotA = <-resCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for in-flight worker completion")
		}
		if wantInflightOK && (!gotA.ok || gotA.prov != "wayback-local") {
			t.Fatalf("in-flight 200 worker got %+v, want ok from wayback-local", gotA)
		}

		// Active cooldown MUST still hold and the next request MUST skip primary with 0 hits.
		if !tracker.inCooldown("wayback-local") {
			t.Fatal("concurrent in-flight response cleared active provider cooldown")
		}
		hitsBefore := primaryHits.Load()
		_, _, prov, ok := FetchPublicImageCDNFallback(
			context.Background(), cfg,
			"https://wx1.sinaimg.cn/large/001SynthAfter.png",
			DefaultMaxImageBytes, 48, 48, false,
		)
		if !ok || prov != "backup-local" {
			t.Fatalf("post-release call = (ok=%v prov=%q), want backup-local", ok, prov)
		}
		if primaryHits.Load() != hitsBefore {
			t.Fatalf("primary was hit during active cooldown: hits %d -> %d", hitsBefore, primaryHits.Load())
		}
		if cdCount.Load() != 1 {
			t.Fatalf("cooldown callback count = %d, want 1", cdCount.Load())
		}
	}

	t.Run("in-flight 404 miss does not clear active cooldown", func(t *testing.T) {
		runConcurrentCooldownCase(t, http.StatusNotFound, nil, false)
	})

	t.Run("in-flight 200 recovery does not clear active cooldown", func(t *testing.T) {
		runConcurrentCooldownCase(t, http.StatusOK, genuinePNG, true)
	})

	t.Run("concurrent 404 started before failure #1 does not erase failure streak", func(t *testing.T) {
		var (
			enteredCh   = make(chan struct{})
			releaseCh   = make(chan struct{})
			enterOnce   sync.Once
			releaseOnce sync.Once
			cdCount     atomic.Int32
		)
		release := func() { releaseOnce.Do(func() { close(releaseCh) }) }

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(strings.ToLower(r.URL.RawQuery), "inflight") {
				enterOnce.Do(func() { close(enteredCh) })
				select {
				case <-releaseCh:
				case <-r.Context().Done():
					return
				}
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		}))
		defer srv.Close()
		defer release()

		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		tracker := newFallbackProviderCooldown(2, 10*time.Minute, func() time.Time { return now })
		cfg := PublicImageCDNFallbackConfig{
			Providers: []PublicImageCDNProvider{{
				Name:           "wayback-local",
				AllowedDomains: []string{"127.0.0.1"},
				MaxRedirects:   1,
				BuildURL: func(_ *url.URL, clean string) (string, bool) {
					return srv.URL + "/primary?src=" + url.QueryEscape(clean), true
				},
			}},
			AllowLocalhost:  true,
			ProviderTimeout: 2 * time.Second,
			TotalTimeout:    4 * time.Second,
			cooldown:        tracker,
			OnProviderCooldown: func(provider string, cooldown time.Duration) {
				cdCount.Add(1)
			},
		}

		doneA := make(chan struct{})
		go func() {
			defer close(doneA)
			_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthInflight.png", DefaultMaxImageBytes, 48, 48, false)
		}()
		select {
		case <-enteredCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Worker A")
		}

		// Failure #1 happens while Worker A is in flight.
		_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthFail1.png", DefaultMaxImageBytes, 48, 48, false)
		if tracker.inCooldown("wayback-local") {
			t.Fatal("unexpected cooldown after 1 failure")
		}

		// Worker A (started before Failure #1) returns 404; must NOT wipe out Failure #1.
		release()
		select {
		case <-doneA:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for Worker A")
		}

		// Failure #2 must now immediately enter cooldown.
		_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthFail2.png", DefaultMaxImageBytes, 48, 48, false)
		if !tracker.inCooldown("wayback-local") || cdCount.Load() != 1 {
			t.Fatalf("after 2nd failure: inCooldown=%v callbacks=%d, want true and 1", tracker.inCooldown("wayback-local"), cdCount.Load())
		}
	})
}

func TestFetchPublicImageCDNFallback429And5xxTriggerCooldown(t *testing.T) {
	genuinePNG := buildSyntheticColorPNG(t, 48, 48)

	cases := []struct {
		name     string
		statuses []int
	}{
		{name: "HTTP 429 rate limits", statuses: []int{http.StatusTooManyRequests, http.StatusTooManyRequests}},
		{name: "HTTP 502 and 503 outage", statuses: []int{http.StatusBadGateway, http.StatusServiceUnavailable}},
		{name: "HTTP 500 and 522 edge timeout", statuses: []int{http.StatusInternalServerError, 522}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var (
				primaryHits atomic.Int32
				backupHits  atomic.Int32
				cdCount     atomic.Int32
			)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/primary":
					idx := int(primaryHits.Add(1)) - 1
					status := tc.statuses[len(tc.statuses)-1]
					if idx < len(tc.statuses) {
						status = tc.statuses[idx]
					}
					w.WriteHeader(status)
					_, _ = w.Write([]byte("transient provider error"))
				case "/backup":
					backupHits.Add(1)
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write(genuinePNG)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
			tracker := newFallbackProviderCooldown(2, 10*time.Minute, func() time.Time { return now })
			cfg := PublicImageCDNFallbackConfig{
				Providers: []PublicImageCDNProvider{
					{
						Name:           "wayback-local",
						AllowedDomains: []string{"127.0.0.1"},
						MaxRedirects:   1,
						BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/primary", true },
					},
					{
						Name:           "backup-local",
						AllowedDomains: []string{"127.0.0.1"},
						MaxRedirects:   1,
						BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/backup", true },
					},
				},
				AllowLocalhost:  true,
				ProviderTimeout: 2 * time.Second,
				TotalTimeout:    4 * time.Second,
				cooldown:        tracker,
				OnProviderCooldown: func(provider string, cooldown time.Duration) {
					if provider == "wayback-local" && cooldown == 10*time.Minute {
						cdCount.Add(1)
					}
				},
			}

			for i := 0; i < 3; i++ {
				got, ct, prov, ok := FetchPublicImageCDNFallback(
					context.Background(), cfg,
					"https://wx1.sinaimg.cn/large/001SynthErrStatus.png",
					DefaultMaxImageBytes, 48, 48, false,
				)
				if !ok || prov != "backup-local" || ct != "image/png" || !bytes.Equal(got, genuinePNG) {
					t.Fatalf("call %d = (ok=%v prov=%q ct=%q), want backup-local image/png", i+1, ok, prov, ct)
				}
			}

			if primaryHits.Load() != 2 || backupHits.Load() != 3 || cdCount.Load() != 1 || !tracker.inCooldown("wayback-local") {
				t.Fatalf("state after 3 calls: primaryHits=%d backupHits=%d callbacks=%d inCooldown=%v, want 2, 3, 1, true",
					primaryHits.Load(), backupHits.Load(), cdCount.Load(), tracker.inCooldown("wayback-local"))
			}
		})
	}

	t.Run("timeout followed by 429 enters cooldown instead of resetting streak", func(t *testing.T) {
		var (
			hits    atomic.Int32
			cdCount atomic.Int32
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if hits.Add(1) == 1 {
				select {
				case <-r.Context().Done():
				case <-time.After(3 * time.Second):
				}
				return
			}
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
		tracker := newFallbackProviderCooldown(2, 10*time.Minute, func() time.Time { return now })
		cfg := PublicImageCDNFallbackConfig{
			Providers: []PublicImageCDNProvider{{
				Name:           "wayback-local",
				AllowedDomains: []string{"127.0.0.1"},
				MaxRedirects:   1,
				BuildURL:       func(_ *url.URL, _ string) (string, bool) { return srv.URL + "/primary", true },
			}},
			AllowLocalhost:  true,
			ProviderTimeout: 60 * time.Millisecond,
			TotalTimeout:    2 * time.Second,
			cooldown:        tracker,
			OnProviderCooldown: func(provider string, cooldown time.Duration) {
				cdCount.Add(1)
			},
		}

		_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthMix1.png", DefaultMaxImageBytes, 48, 48, false)
		_, _, _, _ = FetchPublicImageCDNFallback(context.Background(), cfg, "https://wx1.sinaimg.cn/large/001SynthMix2.png", DefaultMaxImageBytes, 48, 48, false)
		if !tracker.inCooldown("wayback-local") || cdCount.Load() != 1 {
			t.Fatalf("timeout + 429: inCooldown=%v callbacks=%d, want true and 1", tracker.inCooldown("wayback-local"), cdCount.Load())
		}
	})
}

func TestFallbackProviderCooldownStaleGenerationAndProxyBump(t *testing.T) {
	var clockMu sync.Mutex
	fakeNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return fakeNow
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		fakeNow = fakeNow.Add(d)
		clockMu.Unlock()
	}

	tracker := newFallbackProviderCooldown(2, 10*time.Minute, nowFn)

	// Start stale attempt before cooldown (cooldownGen=0, failureGen=0).
	staleAttempt, skip := tracker.beginAttempt("wayback")
	if skip {
		t.Fatal("initial beginAttempt unexpectedly skipped")
	}

	// Trigger cooldown with two failures.
	if entered, _ := tracker.recordFailure("wayback", staleAttempt); entered {
		t.Fatal("first failure should not enter cooldown")
	}
	if entered, cd := tracker.recordFailure("wayback", staleAttempt); !entered || cd != 10*time.Minute {
		t.Fatalf("second failure = (%v, %v), want (true, 10m)", entered, cd)
	}

	// Stale success during active cooldown must be ignored.
	tracker.recordSuccess("wayback", staleAttempt)
	if !tracker.inCooldown("wayback") {
		t.Fatal("stale recordSuccess cleared active cooldown")
	}

	// Advance past cooldown expiry; start fresh post-cooldown attempt (cooldownGen=1).
	advance(11 * time.Minute)
	freshAttempt, skip := tracker.beginAttempt("wayback")
	if skip {
		t.Fatal("post-cooldown beginAttempt should not skip")
	}

	// Record 1 fresh failure.
	if entered, _ := tracker.recordFailure("wayback", freshAttempt); entered {
		t.Fatal("single post-cooldown failure should not enter cooldown")
	}

	// Stale pre-cooldown success must NOT clear the fresh failure streak,
	// and stale pre-cooldown failure must NOT push the fresh streak to threshold.
	tracker.recordSuccess("wayback", staleAttempt)
	if entered, _ := tracker.recordFailure("wayback", staleAttempt); entered {
		t.Fatal("stale pre-cooldown failure should not trigger post-cooldown cooldown")
	}
	if tracker.inCooldown("wayback") {
		t.Fatal("stale pre-cooldown failure put provider into cooldown")
	}

	// One more fresh failure must immediately enter cooldown (proving stale success did not reset streak).
	if entered, _ := tracker.recordFailure("wayback", freshAttempt); !entered || !tracker.inCooldown("wayback") {
		t.Fatal("second fresh failure should enter cooldown")
	}

	// Proxy generation bump clears cooldown and ignores attempts started before the bump.
	advance(11 * time.Minute)
	preProxyAttempt, skip := tracker.beginAttempt("wayback")
	if skip {
		t.Fatal("expected provider ready after second cooldown expiry")
	}
	proxyGen.Add(1)
	if entered, _ := tracker.recordFailure("wayback", preProxyAttempt); entered {
		t.Fatal("pre-proxy-bump failure should be ignored")
	}
	if entered, _ := tracker.recordFailure("wayback", preProxyAttempt); entered || tracker.inCooldown("wayback") {
		t.Fatal("pre-proxy-bump failures should not trigger cooldown after proxy change")
	}
}
