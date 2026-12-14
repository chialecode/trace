package weibo

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func makeSyntheticValidJPEG(t *testing.T, w, h int, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeSyntheticPlaceholderGIF(t *testing.T) []byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, 480, 360), color.Palette{
		color.RGBA{R: 235, G: 235, B: 235, A: 255},
		color.RGBA{R: 160, G: 160, B: 160, A: 255},
	})
	var buf bytes.Buffer
	if err := gif.Encode(&buf, img, nil); err != nil {
		t.Fatalf("gif.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestRewriteWatermarkFreeImageURLSafetyAndGIFExclusion(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{
			name:   "mw2000_static_jpg",
			in:     "https://wx1.sinaimg.cn/mw2000/001SynPic01.jpg",
			want:   "https://wx1.sinaimg.cn/oslarge/001SynPic01.jpg",
			wantOK: true,
		},
		{
			name:   "large_static_png",
			in:     "https://wx4.sinaimg.cn/large/001SynPic02.png",
			want:   "https://wx4.sinaimg.cn/oslarge/001SynPic02.png",
			wantOK: true,
		},
		{
			name:   "orj960_and_orj1080",
			in:     "https://wx2.sinaimg.cn/orj1080/001SynPic03.jpg",
			want:   "https://wx2.sinaimg.cn/oslarge/001SynPic03.jpg",
			wantOK: true,
		},
		{
			name:   "gif_never_rewrites",
			in:     "https://wx1.sinaimg.cn/large/001SynAnim.gif",
			wantOK: false,
		},
		{
			name:   "gif_uppercase_with_query_never_rewrites",
			in:     "https://wx1.sinaimg.cn/mw2000/001SynAnim.GIF?foo=1",
			wantOK: false,
		},
		{
			name:   "already_oslarge_noop",
			in:     "https://wx1.sinaimg.cn/oslarge/001SynPic04.jpg",
			wantOK: false,
		},
		{
			name:   "non_sinaimg_never_rewrites",
			in:     "https://example.invalid/large/001SynPic05.jpg",
			wantOK: false,
		},
	}
	for _, tc := range cases {
		got, ok := RewriteWatermarkFreeImageURL(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("%s: RewriteWatermarkFreeImageURL(%q) = (%q, %v), want (%q, %v)", tc.name, tc.in, got, ok, tc.want, tc.wantOK)
		}
		if strings.Contains(got, "/osj1080/") {
			t.Errorf("%s: rewritten URL must never use /osj1080/: %q", tc.name, got)
		}
	}
}

func TestBuildImageAssetAndFallbackBuildersSkipGIFAndPreserveOriginalFallback(t *testing.T) {
	t.Parallel()
	client := NewClient(ClientOptions{
		ImageURLRewriter: func(_ string, rawURL string) (string, bool) {
			return RewriteWatermarkFreeImageURL(rawURL)
		},
	})

	// 1. Standard pic_infos: primary URL ALWAYS stays the official original (largest/mw2000/large);
	// static pic & LivePhoto still populate WatermarkFreeURL with /oslarge/;
	// GIF (even if URL omits .gif suffix) NEVER populates WatermarkFreeURL.
	rawJSON := `{
		"ok": 1,
		"idstr": "5000000000000801",
		"mblogid": "O000000cV",
		"text_raw": "去水印安全边界测试",
		"user": {"idstr": "1000000001", "screen_name": "合成博主"},
		"pic_ids": ["p_static", "p_gif_typed", "p_gif_ext", "p_live"],
		"pic_infos": {
			"p_static": {
				"pic_id": "p_static",
				"type": "pic",
				"largest": {"url": "https://wx1.sinaimg.cn/mw2000/p_static.jpg", "width": 2000, "height": 1500}
			},
			"p_gif_typed": {
				"pic_id": "p_gif_typed",
				"type": "gif",
				"largest": {"url": "https://wx1.sinaimg.cn/large/p_gif_typed.jpg", "width": 480, "height": 360}
			},
			"p_gif_ext": {
				"pic_id": "p_gif_ext",
				"type": "pic",
				"largest": {"url": "https://wx1.sinaimg.cn/large/p_gif_ext.gif", "width": 480, "height": 360}
			},
			"p_live": {
				"pic_id": "p_live",
				"type": "livephoto",
				"largest": {"url": "https://wx2.sinaimg.cn/large/p_live.jpg", "width": 1200, "height": 1600},
				"video": "https://video.weibo.com/media/play?livephoto=syn1"
			}
		},
		"retweeted_status": {
			"idstr": "5000000000000800",
			"mblogid": "O000000cU",
			"text_raw": "转发原博带图",
			"user": {"idstr": "1000000002", "screen_name": "原作者"},
			"pic_ids": ["p_orig"],
			"pic_infos": {
				"p_orig": {
					"pic_id": "p_orig",
					"type": "pic",
					"largest": {"url": "https://wx3.sinaimg.cn/mw2000/p_orig.jpg", "width": 1800, "height": 1200}
				}
			}
		}
	}`
	post, err := client.ParseRawPostJSON([]byte(rawJSON))
	if err != nil {
		t.Fatalf("ParseRawPostJSON: %v", err)
	}
	if len(post.Images) != 4 {
		t.Fatalf("len(Images) = %d, want 4", len(post.Images))
	}
	if post.Images[0].URL != "https://wx1.sinaimg.cn/mw2000/p_static.jpg" ||
		post.Images[0].WatermarkFreeURL != "https://wx1.sinaimg.cn/oslarge/p_static.jpg" {
		t.Fatalf("static pic = (url=%q, wmFree=%q)", post.Images[0].URL, post.Images[0].WatermarkFreeURL)
	}
	if post.Images[1].Kind != MediaKindGIF ||
		post.Images[1].URL != "https://wx1.sinaimg.cn/large/p_gif_typed.jpg" ||
		post.Images[1].WatermarkFreeURL != "" {
		t.Fatalf("typed GIF must not set WatermarkFreeURL: kind=%q url=%q wmFree=%q", post.Images[1].Kind, post.Images[1].URL, post.Images[1].WatermarkFreeURL)
	}
	if post.Images[2].Kind != MediaKindGIF ||
		post.Images[2].URL != "https://wx1.sinaimg.cn/large/p_gif_ext.gif" ||
		post.Images[2].WatermarkFreeURL != "" {
		t.Fatalf("ext GIF must not set WatermarkFreeURL: kind=%q url=%q wmFree=%q", post.Images[2].Kind, post.Images[2].URL, post.Images[2].WatermarkFreeURL)
	}
	if post.Images[3].Kind != MediaKindLivePhoto ||
		post.Images[3].URL != "https://wx2.sinaimg.cn/large/p_live.jpg" ||
		post.Images[3].WatermarkFreeURL != "https://wx2.sinaimg.cn/oslarge/p_live.jpg" {
		t.Fatalf("livephoto still = (url=%q, wmFree=%q)", post.Images[3].URL, post.Images[3].WatermarkFreeURL)
	}
	if post.Retweeted == nil || len(post.Retweeted.Images) != 1 ||
		post.Retweeted.Images[0].URL != "https://wx3.sinaimg.cn/mw2000/p_orig.jpg" ||
		post.Retweeted.Images[0].WatermarkFreeURL != "https://wx3.sinaimg.cn/oslarge/p_orig.jpg" {
		t.Fatalf("retweeted origin pic = %+v", post.Retweeted)
	}

	// Verify Adapter.PlanDownloadFromPost propagates WatermarkFreeURL and buildPostSnapshot strips it.
	adapter := NewAdapter(client)
	dlPlan, err := adapter.PlanDownloadFromPost(post)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost: %v", err)
	}
	if len(dlPlan.Images) != 5 {
		t.Fatalf("len(dlPlan.Images) = %d, want 5", len(dlPlan.Images))
	}
	if dlPlan.Images[0].ImageURLs[0] != "https://wx1.sinaimg.cn/mw2000/p_static.jpg" ||
		dlPlan.Images[0].WatermarkFreeURL != "https://wx1.sinaimg.cn/oslarge/p_static.jpg" {
		t.Fatalf("dlPlan.Images[0] = %+v", dlPlan.Images[0])
	}
	if dlPlan.Images[1].WatermarkFreeURL != "" || dlPlan.Images[2].WatermarkFreeURL != "" {
		t.Fatalf("dlPlan GIFs unexpectedly carry WatermarkFreeURL: %+v %+v", dlPlan.Images[1], dlPlan.Images[2])
	}
	if dlPlan.Images[3].WatermarkFreeURL != "https://wx2.sinaimg.cn/oslarge/p_live.jpg" ||
		dlPlan.Images[4].WatermarkFreeURL != "https://wx3.sinaimg.cn/oslarge/p_orig.jpg" {
		t.Fatalf("dlPlan live/origin = %+v %+v", dlPlan.Images[3], dlPlan.Images[4])
	}
	snap := buildPostSnapshot(post)
	if snap == nil || len(snap.Images) != 4 || snap.Images[0].WatermarkFreeURL != "" || snap.Images[0].URL != "" {
		t.Fatalf("buildPostSnapshot did not scrub runtime URLs: %+v", snap)
	}

	// 2. Mobile pics[] fallback builder also keeps primary at /large/ and populates WatermarkFreeURL only for non-GIF.
	mobileJSON := `{
		"ok": 1,
		"idstr": "5000000000000802",
		"mblogid": "O000000cW",
		"text_raw": "移动端 pics 夹具",
		"user": {"idstr": "1000000001", "screen_name": "合成博主"},
		"pics": [
			{"pid": "mob_pic", "type": "pic", "large": {"url": "https://wx1.sinaimg.cn/large/mob_pic.jpg"}},
			{"pid": "mob_gif", "type": "gif", "large": {"url": "https://wx1.sinaimg.cn/large/mob_gif.jpg"}}
		]
	}`
	mPost, err := client.ParseRawPostJSON([]byte(mobileJSON))
	if err != nil || len(mPost.Images) != 2 {
		t.Fatalf("mobile ParseRawPostJSON = (%+v, %v)", mPost, err)
	}
	if mPost.Images[0].URL != "https://wx1.sinaimg.cn/large/mob_pic.jpg" ||
		mPost.Images[0].WatermarkFreeURL != "https://wx1.sinaimg.cn/oslarge/mob_pic.jpg" {
		t.Fatalf("mobile static pic = (url=%q, wmFree=%q)", mPost.Images[0].URL, mPost.Images[0].WatermarkFreeURL)
	}
	if mPost.Images[1].Kind != MediaKindGIF ||
		mPost.Images[1].URL != "https://wx1.sinaimg.cn/large/mob_gif.jpg" ||
		mPost.Images[1].WatermarkFreeURL != "" {
		t.Fatalf("mobile gif pic = (kind=%q, url=%q, wmFree=%q)", mPost.Images[1].Kind, mPost.Images[1].URL, mPost.Images[1].WatermarkFreeURL)
	}

	// 3. pic_ids fallback builder keeps primary at /large/ and populates WatermarkFreeURL.
	picIDJSON := `{
		"ok": 1,
		"idstr": "5000000000000803",
		"mblogid": "O000000cX",
		"text_raw": "pic_ids 回退夹具",
		"user": {"idstr": "1000000001", "screen_name": "合成博主"},
		"pic_ids": ["pid_fallback_01"]
	}`
	pPost, err := client.ParseRawPostJSON([]byte(picIDJSON))
	if err != nil || len(pPost.Images) != 1 {
		t.Fatalf("pic_ids ParseRawPostJSON = (%+v, %v)", pPost, err)
	}
	if pPost.Images[0].URL != "https://wx1.sinaimg.cn/large/pid_fallback_01.jpg" ||
		pPost.Images[0].WatermarkFreeURL != "https://wx1.sinaimg.cn/oslarge/pid_fallback_01.jpg" {
		t.Fatalf("pic_ids fallback = (url=%q, wmFree=%q)", pPost.Images[0].URL, pPost.Images[0].WatermarkFreeURL)
	}
}

func TestFetchImageLimitedOSLargeFallbackOn404HTMLAndPlaceholder(t *testing.T) {
	t.Parallel()
	validJPG := makeSyntheticValidJPEG(t, 16, 16, color.RGBA{R: 40, G: 120, B: 200, A: 255})
	placeholderGIF := makeSyntheticPlaceholderGIF(t)

	scenarios := []struct {
		name        string
		oslargeResp func() *http.Response
	}{
		{
			name: "404_not_found",
			oslargeResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Header:     http.Header{"Content-Type": []string{"text/plain"}},
					Body:       io.NopCloser(strings.NewReader("not found")),
				}
			},
		},
		{
			name: "html_disguised_200",
			oslargeResp: func() *http.Response {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/html; charset=utf-8"}},
					Body:       io.NopCloser(strings.NewReader("<!doctype html><html><body>error</body></html>")),
				}
			},
		},
		{
			name: "placeholder_gif_200",
			oslargeResp: func() *http.Response {
				return &http.Response{
					StatusCode:    http.StatusOK,
					ContentLength: int64(len(placeholderGIF)),
					Header:        http.Header{"Content-Type": []string{"image/gif"}},
					Body:          io.NopCloser(bytes.NewReader(placeholderGIF)),
				}
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			var mu sync.Mutex
			var seenPaths []string
			var sawCookie bool
			client := NewClient(ClientOptions{
				CredStore:   newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_OSLARGE"),
				MinInterval: -1,
				Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
					mu.Lock()
					seenPaths = append(seenPaths, req.URL.Path)
					if req.Header.Get("Cookie") != "" {
						sawCookie = true
					}
					mu.Unlock()
					if strings.HasPrefix(req.URL.Path, "/oslarge/") {
						return sc.oslargeResp(), nil
					}
					if strings.HasPrefix(req.URL.Path, "/large/") {
						return &http.Response{
							StatusCode:    http.StatusOK,
							ContentLength: int64(len(validJPG)),
							Header:        http.Header{"Content-Type": []string{"image/jpeg"}},
							Body:          io.NopCloser(bytes.NewReader(validJPG)),
						}, nil
					}
					return &http.Response{
						StatusCode: http.StatusNotFound,
						Header:     http.Header{},
						Body:       io.NopCloser(strings.NewReader("")),
					}, nil
				}),
			})

			data, ct, err := client.FetchImage(context.Background(), "https://wx1.sinaimg.cn/oslarge/001SynOldPic.jpg")
			if err != nil {
				t.Fatalf("FetchImage fallback failed: %v", err)
			}
			if !bytes.Equal(data, validJPG) || !strings.HasPrefix(ct, "image/jpeg") {
				t.Fatalf("FetchImage returned len=%d ct=%q, want len=%d image/jpeg", len(data), ct, len(validJPG))
			}
			if sawCookie {
				t.Fatal("sinaimg.cn request unexpectedly carried Cookie header")
			}
			if len(seenPaths) != 2 || seenPaths[0] != "/oslarge/001SynOldPic.jpg" || seenPaths[1] != "/large/001SynOldPic.jpg" {
				t.Fatalf("seenPaths = %v, want [/oslarge/001SynOldPic.jpg, /large/001SynOldPic.jpg]", seenPaths)
			}
		})
	}
}

func TestRewriteSinaimgGuardsSignedAndNonRewritableHosts(t *testing.T) {
	t.Parallel()
	blockedURLs := []struct {
		name string
		url  string
	}{
		{name: "signed_zzx_mw2000", url: "https://zzx.sinaimg.cn/mw2000/001SynVPlus.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG"},
		{name: "signed_zzx_large", url: "https://zzx.sinaimg.cn/large/001SynVPlus.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG"},
		{name: "unsigned_zzx_large", url: "https://zzx.sinaimg.cn/large/001SynVPlus.jpg"},
		{name: "unsigned_zzx_mw2000", url: "https://zzx.sinaimg.cn/mw2000/001SynVPlus.jpg"},
		{name: "trailing_dot_zzx", url: "https://zzx.sinaimg.cn./large/001SynVPlus.jpg"},
		{name: "signed_wx1_mw2000", url: "https://wx1.sinaimg.cn/mw2000/001SynSigned.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG"},
		{name: "arbitrary_query_wx1", url: "https://wx1.sinaimg.cn/large/001SynParam.jpg?token=syn1"},
		{name: "bare_question_mark_wx1", url: "https://wx1.sinaimg.cn/large/001SynBare.jpg?"},
		{name: "percent_encoded_signed_marker", url: "https://wx1.sinaimg.cn/large/001SynEnc.jpg#ssig%3DSYNTH"},
		{name: "livephoto_us_sinaimg", url: "https://livephoto.us.sinaimg.cn/large/001SynLP.jpg"},
		{name: "video_us_sinaimg", url: "https://f.us.sinaimg.cn/mw2000/001SynVid.jpg"},
		{name: "bare_us_sinaimg", url: "https://us.sinaimg.cn/large/001SynUS.jpg"},
		{name: "avatar_tvax_sinaimg", url: "https://tvax1.sinaimg.cn/large/001SynAva.jpg"},
		{name: "avatar_eva_sinaimg", url: "https://eva1.sinaimg.cn/large/001SynEva.jpg"},
	}

	for _, tc := range blockedURLs {
		t.Run(tc.name, func(t *testing.T) {
			if got, ok := RewriteWatermarkFreeImageURL(tc.url); ok || got != "" {
				t.Fatalf("RewriteWatermarkFreeImageURL(%q) = (%q, %v), want (\"\", false)", tc.url, got, ok)
			}
			if got, ok := RewriteSinaimgPath(tc.url, "large"); ok || got != "" {
				t.Fatalf("RewriteSinaimgPath(%q, large) = (%q, %v), want (\"\", false)", tc.url, got, ok)
			}
		})
	}

	// promoteSinaimgPreviewToLarge must also leave zzx.sinaimg.cn, *.us.sinaimg.cn,
	// avatar hosts, and query-signed URLs untouched while still promoting unsigned wx*.
	for _, untouched := range []string{
		"https://zzx.sinaimg.cn/orj960/001SynZzx.jpg",
		"https://zzx.sinaimg.cn/orj960/001SynZzx.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG",
		"https://f.us.sinaimg.cn/bmiddle/001SynUs.jpg",
		"https://eva2.sinaimg.cn/orj360/001SynEva.jpg",
		"https://wx1.sinaimg.cn/orj960/001SynSigned.jpg?ssig=SYNTH_SIG",
	} {
		if got := promoteSinaimgPreviewToLarge(untouched, false); got != untouched {
			t.Fatalf("promoteSinaimgPreviewToLarge(%q) = %q, want unchanged", untouched, got)
		}
	}
	if got := promoteSinaimgPreviewToLarge("https://wx2.sinaimg.cn/orj960/001SynPub.jpg", false); got != "https://wx2.sinaimg.cn/large/001SynPub.jpg" {
		t.Fatalf("promoteSinaimgPreviewToLarge(unsigned wx2) = %q, want /large/", got)
	}

	// fallbackFromOSLargeURL must refuse signed and non-rewritable hosts while
	// isOSLargeSinaimgURL continues detecting /oslarge/ paths for magic-byte validation.
	for _, noFallback := range []string{
		"https://zzx.sinaimg.cn/oslarge/001SynZzx.jpg",
		"https://wx1.sinaimg.cn/oslarge/001SynSigned.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG",
		"https://livephoto.us.sinaimg.cn/oslarge/001SynUs.jpg",
	} {
		if got, ok := fallbackFromOSLargeURL(noFallback); ok || got != "" {
			t.Fatalf("fallbackFromOSLargeURL(%q) = (%q, %v), want (\"\", false)", noFallback, got, ok)
		}
		if !isOSLargeSinaimgURL(noFallback) {
			t.Fatalf("isOSLargeSinaimgURL(%q) = false, want true", noFallback)
		}
	}

	// alternateWeiboEdgeURLs must not swap hosts on query-signed wx1..wx4 URLs.
	if alts := alternateWeiboEdgeURLs("https://wx1.sinaimg.cn/large/001SynSigned.jpg?ssig=SYNTH_SIG"); len(alts) != 0 {
		t.Fatalf("alternateWeiboEdgeURLs(signed) = %v, want empty", alts)
	}
	if alts := alternateWeiboEdgeURLs("https://wx1.sinaimg.cn/large/001SynPub.jpg"); len(alts) != 3 {
		t.Fatalf("alternateWeiboEdgeURLs(unsigned) = %v, want 3 alternates", alts)
	}

	// End-to-end ParseRawPostJSON with RewriteWatermarkFreeImageURL enabled:
	// signed zzx/wx1 images MUST leave WatermarkFreeURL empty, while unsigned wx2 still populates /oslarge/.
	client := NewClient(ClientOptions{
		ImageURLRewriter: func(_ string, rawURL string) (string, bool) {
			return RewriteWatermarkFreeImageURL(rawURL)
		},
	})
	rawJSON := `{
		"ok": 1,
		"idstr": "5000000000000810",
		"mblogid": "O000000de",
		"text_raw": "带签名与公开图片混排测试",
		"user": {"idstr": "1000000001", "screen_name": "合成博主"},
		"pic_ids": ["p_zzx_signed", "p_wx_signed", "p_wx_public"],
		"pic_infos": {
			"p_zzx_signed": {
				"pic_id": "p_zzx_signed",
				"type": "pic",
				"largest": {"url": "https://zzx.sinaimg.cn/mw2000/p_zzx_signed.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG", "width": 1600, "height": 1200}
			},
			"p_wx_signed": {
				"pic_id": "p_wx_signed",
				"type": "pic",
				"largest": {"url": "https://wx1.sinaimg.cn/large/p_wx_signed.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG", "width": 1600, "height": 1200}
			},
			"p_wx_public": {
				"pic_id": "p_wx_public",
				"type": "pic",
				"largest": {"url": "https://wx2.sinaimg.cn/mw2000/p_wx_public.jpg", "width": 1600, "height": 1200}
			}
		}
	}`
	post, err := client.ParseRawPostJSON([]byte(rawJSON))
	if err != nil {
		t.Fatalf("ParseRawPostJSON: %v", err)
	}
	if len(post.Images) != 3 {
		t.Fatalf("len(Images) = %d, want 3", len(post.Images))
	}
	if post.Images[0].WatermarkFreeURL != "" || post.Images[0].URL != "https://zzx.sinaimg.cn/mw2000/p_zzx_signed.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG" {
		t.Fatalf("signed zzx image = (url=%q, wmFree=%q), want empty wmFree", post.Images[0].URL, post.Images[0].WatermarkFreeURL)
	}
	if post.Images[1].WatermarkFreeURL != "" || post.Images[1].URL != "https://wx1.sinaimg.cn/large/p_wx_signed.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG" {
		t.Fatalf("signed wx1 image = (url=%q, wmFree=%q), want empty wmFree", post.Images[1].URL, post.Images[1].WatermarkFreeURL)
	}
	if post.Images[2].WatermarkFreeURL != "https://wx2.sinaimg.cn/oslarge/p_wx_public.jpg" {
		t.Fatalf("unsigned wx2 image wmFree = %q, want /oslarge/", post.Images[2].WatermarkFreeURL)
	}
}

func TestWeiboPhotoHostAllowlistRewritesAndBlocksNonPhotoHosts(t *testing.T) {
	t.Parallel()

	// 1. All 16 explicit Weibo photo CDN hosts (wx/ww/ws/wt[1-4].sinaimg.cn)
	//    must allow unsigned path rewrites, /large/ promotion, /oslarge/ fallback,
	//    and same-family 1..4 edge-host swaps.
	families := []string{"wx", "ww", "ws", "wt"}
	for _, fam := range families {
		for d := 1; d <= 4; d++ {
			host := fam + string(rune('0'+d)) + ".sinaimg.cn"
			t.Run("allow_"+host, func(t *testing.T) {
				if !isRewritableSinaimgPhotoHost(host) {
					t.Fatalf("isRewritableSinaimgPhotoHost(%q) = false, want true", host)
				}
				if !isRewritableSinaimgPhotoHost(strings.ToUpper(host) + ".") {
					t.Fatalf("isRewritableSinaimgPhotoHost(upper+dot %q) = false, want true", host)
				}

				mwURL := "https://" + host + "/mw2000/001SynPhoto.jpg"
				wantOSLarge := "https://" + host + "/oslarge/001SynPhoto.jpg"
				wantLarge := "https://" + host + "/large/001SynPhoto.jpg"
				if got, ok := RewriteWatermarkFreeImageURL(mwURL); !ok || got != wantOSLarge {
					t.Fatalf("RewriteWatermarkFreeImageURL(%q) = (%q, %v), want (%q, true)", mwURL, got, ok, wantOSLarge)
				}
				if got, ok := RewriteSinaimgPath(mwURL, "large"); !ok || got != wantLarge {
					t.Fatalf("RewriteSinaimgPath(%q, large) = (%q, %v), want (%q, true)", mwURL, got, ok, wantLarge)
				}
				if got, ok := fallbackFromOSLargeURL(wantOSLarge); !ok || got != wantLarge {
					t.Fatalf("fallbackFromOSLargeURL(%q) = (%q, %v), want (%q, true)", wantOSLarge, got, ok, wantLarge)
				}

				bmidURL := "https://" + host + "/bmiddle/001SynPhoto.jpg"
				if got := promoteSinaimgPreviewToLarge(bmidURL, false); got != wantLarge {
					t.Fatalf("promoteSinaimgPreviewToLarge(%q) = %q, want %q", bmidURL, got, wantLarge)
				}
				if got := allowedWeiboMediaCoverURL("http://"+host+"/orj480/001SynPhoto.jpg", false); got != wantLarge {
					t.Fatalf("allowedWeiboMediaCoverURL(http %s) = %q, want %q", host, got, wantLarge)
				}

				alts := alternateWeiboEdgeURLs(wantLarge)
				if len(alts) != 3 {
					t.Fatalf("alternateWeiboEdgeURLs(%q) = %v, want 3 same-family alternates", wantLarge, alts)
				}
				for _, alt := range alts {
					if alt == wantLarge {
						t.Fatalf("alternateWeiboEdgeURLs(%q) repeated original host: %v", wantLarge, alts)
					}
					if !strings.HasPrefix(alt, "https://"+fam) || !strings.HasSuffix(alt, ".sinaimg.cn/large/001SynPhoto.jpg") {
						t.Fatalf("alternateWeiboEdgeURLs(%q) returned cross-family or malformed URL %q (all=%v)", wantLarge, alt, alts)
					}
				}

				// Signed URLs on allowlisted hosts must STILL never be rewritten or host-swapped.
				signedURL := mwURL + "?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG"
				if got, ok := RewriteWatermarkFreeImageURL(signedURL); ok || got != "" {
					t.Fatalf("RewriteWatermarkFreeImageURL(signed %q) = (%q, %v), want empty/false", signedURL, got, ok)
				}
				if got := promoteSinaimgPreviewToLarge("https://"+host+"/bmiddle/001SynPhoto.jpg?ssig=SYNTH_SIG", false); got != "https://"+host+"/bmiddle/001SynPhoto.jpg?ssig=SYNTH_SIG" {
					t.Fatalf("promoteSinaimgPreviewToLarge(signed) mutated URL to %q", got)
				}
				if sAlts := alternateWeiboEdgeURLs(signedURL); len(sAlts) != 0 {
					t.Fatalf("alternateWeiboEdgeURLs(signed %q) = %v, want empty", signedURL, sAlts)
				}
			})
		}
	}

	// 2. Non-Weibo-photo sinaimg.cn hosts (Sina Blog s1..s16, portal n/k/p/r*, zzx,
	//    tva*/tvax*/eva*, *.us, h5, apex, out-of-range digits, nested subdomains)
	//    must NEVER be path-rewritten to /large/ or /oslarge/ or host-swapped.
	nonPhotoHosts := []string{
		"s1.sinaimg.cn",
		"s6.sinaimg.cn",
		"s16.sinaimg.cn",
		"S6.SINAIMG.CN.",
		"n.sinaimg.cn",
		"k.sinaimg.cn",
		"p.sinaimg.cn",
		"r.sinaimg.cn",
		"r3.sinaimg.cn",
		"zzx.sinaimg.cn",
		"sub.zzx.sinaimg.cn",
		"tva1.sinaimg.cn",
		"tvax1.sinaimg.cn",
		"eva1.sinaimg.cn",
		"us.sinaimg.cn",
		"f.us.sinaimg.cn",
		"livephoto.us.sinaimg.cn",
		"h5.sinaimg.cn",
		"sinaimg.cn",
		"wx0.sinaimg.cn",
		"wx5.sinaimg.cn",
		"ww0.sinaimg.cn",
		"ws5.sinaimg.cn",
		"wt9.sinaimg.cn",
		"wz1.sinaimg.cn",
		"sub.wx1.sinaimg.cn",
	}
	for _, host := range nonPhotoHosts {
		t.Run("block_"+host, func(t *testing.T) {
			if isRewritableSinaimgPhotoHost(host) {
				t.Fatalf("isRewritableSinaimgPhotoHost(%q) = true, want false", host)
			}
			for _, seg := range []string{"small", "bmiddle", "mw690", "mw2000", "orj960", "large"} {
				raw := "https://" + host + "/" + seg + "/001SynBlogCard.jpg"
				if got, ok := RewriteWatermarkFreeImageURL(raw); ok || got != "" {
					t.Fatalf("RewriteWatermarkFreeImageURL(%q) = (%q, %v), want empty/false", raw, got, ok)
				}
				if got, ok := RewriteSinaimgPath(raw, "large"); ok || got != "" {
					t.Fatalf("RewriteSinaimgPath(%q, large) = (%q, %v), want empty/false", raw, got, ok)
				}
				if got, ok := RewriteSinaimgPath(raw, "oslarge"); ok || got != "" {
					t.Fatalf("RewriteSinaimgPath(%q, oslarge) = (%q, %v), want empty/false", raw, got, ok)
				}
				if got := promoteSinaimgPreviewToLarge(raw, false); got != raw {
					t.Fatalf("promoteSinaimgPreviewToLarge(%q) = %q, want unchanged", raw, got)
				}
				if alts := alternateWeiboEdgeURLs(raw); len(alts) != 0 {
					t.Fatalf("alternateWeiboEdgeURLs(%q) = %v, want empty", raw, alts)
				}
			}
			osRaw := "https://" + host + "/oslarge/001SynBlogCard.jpg"
			if got, ok := fallbackFromOSLargeURL(osRaw); ok || got != "" {
				t.Fatalf("fallbackFromOSLargeURL(%q) = (%q, %v), want empty/false", osRaw, got, ok)
			}
		})
	}

	// 3. Non-443 explicit port on photo host must never be rewritten or host-swapped,
	//    while loopback test servers still promote when allowLocalhost=true only.
	const oddPortURL = "https://wx1.sinaimg.cn:8443/bmiddle/001SynPort.jpg"
	if got, ok := RewriteWatermarkFreeImageURL(oddPortURL); ok || got != "" {
		t.Fatalf("RewriteWatermarkFreeImageURL(non-443) = (%q, %v), want empty/false", got, ok)
	}
	if got := promoteSinaimgPreviewToLarge(oddPortURL, false); got != oddPortURL {
		t.Fatalf("promoteSinaimgPreviewToLarge(non-443) = %q, want unchanged", got)
	}
	if alts := alternateWeiboEdgeURLs(oddPortURL); len(alts) != 0 {
		t.Fatalf("alternateWeiboEdgeURLs(non-443) = %v, want empty", alts)
	}
	const loopbackURL = "http://127.0.0.1:18080/bmiddle/001SynLoop.jpg"
	if got := promoteSinaimgPreviewToLarge(loopbackURL, true); got != "http://127.0.0.1:18080/large/001SynLoop.jpg" {
		t.Fatalf("promoteSinaimgPreviewToLarge(loopback, allowLocalhost=true) = %q, want /large/", got)
	}
	if got := promoteSinaimgPreviewToLarge(loopbackURL, false); strings.Contains(got, "/large/") {
		t.Fatalf("promoteSinaimgPreviewToLarge(loopback, allowLocalhost=false) unexpectedly promoted: %q", got)
	}

	// 4. Legacy Sina Blog article card cover on s6.sinaimg.cn:
	//    allowedWeiboMediaCoverURL keeps it as a valid UNREWRITTEN sinaimg.cn cover URL
	//    (http -> https, original /small/ or /bmiddle/ path preserved; never /large/).
	if got := allowedWeiboMediaCoverURL("http://s6.sinaimg.cn/bmiddle/001SynBlogCover", false); got != "https://s6.sinaimg.cn/bmiddle/001SynBlogCover" {
		t.Fatalf("allowedWeiboMediaCoverURL(s6 bmiddle) = %q, want unrewritten https://s6.sinaimg.cn/bmiddle/001SynBlogCover", got)
	}
	if got := allowedWeiboMediaCoverURL("https://n.sinaimg.cn/small/001SynPortalCover.jpg", false); got != "https://n.sinaimg.cn/small/001SynPortalCover.jpg" {
		t.Fatalf("allowedWeiboMediaCoverURL(n small) = %q, want unrewritten URL", got)
	}

	client := NewClient(ClientOptions{
		ImageURLRewriter: func(_ string, rawURL string) (string, bool) {
			return RewriteWatermarkFreeImageURL(rawURL)
		},
	})
	adapter := NewAdapter(client)

	blogCardJSON := `{
		"ok": 1,
		"idstr": "5000000000000811",
		"mblogid": "O000000df",
		"text_raw": "历史新浪博客文章卡片",
		"user": {"idstr": "1000000001", "screen_name": "合成博主"},
		"page_info": {
			"object_type": "article",
			"page_title": "合成历史博文",
			"page_url": "https://blog.sina.com.cn/s/blog_synth001.html",
			"page_pic": {"url": "http://s6.sinaimg.cn/bmiddle/001SynBlogCover"}
		}
	}`
	blogPost, err := client.ParseRawPostJSON([]byte(blogCardJSON))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(blog card): %v", err)
	}
	const wantBlogCover = "https://s6.sinaimg.cn/bmiddle/001SynBlogCover"
	if blogPost.Card == nil || blogPost.Card.CoverURL != wantBlogCover || blogPost.Card.RuntimeCoverURL != wantBlogCover {
		t.Fatalf("legacy Sina Blog card cover = %+v, want unrewritten %q", blogPost.Card, wantBlogCover)
	}
	blogPlan, err := adapter.PlanDownloadFromPost(blogPost)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(blog card): %v", err)
	}
	if len(blogPlan.CoverURLs) != 1 || blogPlan.CoverURLs[0] != wantBlogCover {
		t.Fatalf("blogPlan.CoverURLs = %v, want [%q]", blogPlan.CoverURLs, wantBlogCover)
	}

	// 5. buildPicIDFallbackAssets must never inherit a non-photo host (e.g. s6.sinaimg.cn)
	//    as defaultBase for synthesized /large/<pic_id>.jpg URLs, while ww[1-4] still works.
	fallbackNonPhotoJSON := `{
		"ok": 1,
		"idstr": "5000000000000812",
		"mblogid": "O000000dg",
		"text_raw": "回退主机隔离测试",
		"user": {"idstr": "1000000001", "screen_name": "合成博主"},
		"thumbnail_pic": "http://s6.sinaimg.cn/small/001SynHint.jpg",
		"pic_ids": ["001SynOtherPic"]
	}`
	fbNonPhoto, err := client.ParseRawPostJSON([]byte(fallbackNonPhotoJSON))
	if err != nil || len(fbNonPhoto.Images) != 1 {
		t.Fatalf("ParseRawPostJSON(fallback non-photo) = (%+v, %v)", fbNonPhoto, err)
	}
	if fbNonPhoto.Images[0].URL != "https://wx1.sinaimg.cn/large/001SynOtherPic.jpg" {
		t.Fatalf("fallback URL inherited non-photo host: got %q, want wx1.sinaimg.cn/large/", fbNonPhoto.Images[0].URL)
	}

	fallbackWWJSON := `{
		"ok": 1,
		"idstr": "5000000000000813",
		"mblogid": "O000000dh",
		"text_raw": "历史 ww 图床回退测试",
		"user": {"idstr": "1000000001", "screen_name": "合成博主"},
		"thumbnail_pic": "http://ww3.sinaimg.cn/bmiddle/001SynLegacyA.jpg",
		"pic_ids": ["001SynLegacyA", "001SynLegacyB"]
	}`
	fbWW, err := client.ParseRawPostJSON([]byte(fallbackWWJSON))
	if err != nil || len(fbWW.Images) != 2 {
		t.Fatalf("ParseRawPostJSON(fallback ww3) = (%+v, %v)", fbWW, err)
	}
	if fbWW.Images[0].URL != "https://ww3.sinaimg.cn/large/001SynLegacyA.jpg" ||
		fbWW.Images[0].WatermarkFreeURL != "https://ww3.sinaimg.cn/oslarge/001SynLegacyA.jpg" ||
		fbWW.Images[1].URL != "https://ww3.sinaimg.cn/large/001SynLegacyB.jpg" ||
		fbWW.Images[1].WatermarkFreeURL != "https://ww3.sinaimg.cn/oslarge/001SynLegacyB.jpg" {
		t.Fatalf("legacy ww3 fallback assets unexpected: %+v", fbWW.Images)
	}
}
