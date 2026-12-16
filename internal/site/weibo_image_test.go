package site

import (
	"net/url"
	"slices"
	"testing"
)

func TestIsRewritableWeiboSinaimgPhotoHost(t *testing.T) {
	t.Parallel()

	for _, fam := range []string{"wx", "ww", "ws", "wt"} {
		for _, num := range []string{"1", "2", "3", "4"} {
			host := fam + num + ".sinaimg.cn"
			if !IsRewritableWeiboSinaimgPhotoHost(host) {
				t.Errorf("IsRewritableWeiboSinaimgPhotoHost(%q) = false, want true", host)
			}
			if !IsRewritableWeiboSinaimgPhotoHost(" " + host + ". ") {
				t.Errorf("IsRewritableWeiboSinaimgPhotoHost(%q with dot/spaces) = false, want true", host)
			}
		}
	}

	denied := []string{
		"",
		"sinaimg.cn",
		"zzx.sinaimg.cn",
		"us.sinaimg.cn",
		"f.us.sinaimg.cn",
		"livephoto.us.sinaimg.cn",
		"tva1.sinaimg.cn",
		"tvax2.sinaimg.cn",
		"eva1.sinaimg.cn",
		"s1.sinaimg.cn",
		"s16.sinaimg.cn",
		"n.sinaimg.cn",
		"k.sinaimg.cn",
		"wx0.sinaimg.cn",
		"wx5.sinaimg.cn",
		"wz1.sinaimg.cn",
		"sub.wx1.sinaimg.cn",
		"wx1.sinaimg.cn.evil.invalid",
	}
	for _, host := range denied {
		if IsRewritableWeiboSinaimgPhotoHost(host) {
			t.Errorf("IsRewritableWeiboSinaimgPhotoHost(%q) = true, want false", host)
		}
	}
}

func TestWeiboSignedQueryGuardAndOSLargeRewrite(t *testing.T) {
	t.Parallel()

	// Unsigned allowlisted static photo rewrites cleanly to /oslarge/ and back to /large/.
	got, ok := RewriteWeiboWatermarkFreeImageURL("https://wx1.sinaimg.cn/mw2000/001SynPic.jpg")
	if !ok || got != "https://wx1.sinaimg.cn/oslarge/001SynPic.jpg" {
		t.Fatalf("RewriteWeiboWatermarkFreeImageURL = (%q, %v), want (/oslarge/, true)", got, ok)
	}
	fb, ok := FallbackWeiboOSLargeToLargeURL(got)
	if !ok || fb != "https://wx1.sinaimg.cn/large/001SynPic.jpg" {
		t.Fatalf("FallbackWeiboOSLargeToLargeURL = (%q, %v), want (/large/, true)", fb, ok)
	}

	// GIFs and already-/oslarge/ URLs never rewrite via RewriteWeiboWatermarkFreeImageURL.
	for _, untouched := range []string{
		"https://wx1.sinaimg.cn/large/001SynAnim.gif",
		"https://wx1.sinaimg.cn/mw2000/001SynAnim.GIF?foo=1",
		"https://wx1.sinaimg.cn/oslarge/001SynAlready.jpg",
	} {
		if rw, ok := RewriteWeiboWatermarkFreeImageURL(untouched); ok || rw != "" {
			t.Fatalf("RewriteWeiboWatermarkFreeImageURL(%q) = (%q, %v), want empty/false", untouched, rw, ok)
		}
	}

	// LESSONS.md #450/#464: signed/query URLs and non-allowlisted hosts must never be rewritten.
	blocked := []string{
		"https://wx1.sinaimg.cn/mw2000/001SynSigned.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG",
		"https://wx1.sinaimg.cn/large/001SynParam.jpg?token=syn1",
		"https://wx1.sinaimg.cn/large/001SynBare.jpg?",
		"https://wx1.sinaimg.cn/large/001SynEnc.jpg#ssig%3DSYNTH",
		"https://zzx.sinaimg.cn/large/001SynZzx.jpg",
		"https://livephoto.us.sinaimg.cn/large/001SynLP.jpg",
		"https://f.us.sinaimg.cn/mw2000/001SynVid.jpg",
		"https://tvax1.sinaimg.cn/large/001SynAva.jpg",
		"https://s1.sinaimg.cn/mw690/001SynBlog.jpg",
		"https://wx1.sinaimg.cn:8443/large/001SynPort.jpg",
	}
	for _, raw := range blocked {
		if rw, ok := RewriteWeiboWatermarkFreeImageURL(raw); ok || rw != "" {
			t.Errorf("RewriteWeiboWatermarkFreeImageURL(%q) = (%q, %v), want empty/false", raw, rw, ok)
		}
		if rw, ok := RewriteWeiboSinaimgPath(raw, "large"); ok || rw != "" {
			t.Errorf("RewriteWeiboSinaimgPath(%q, large) = (%q, %v), want empty/false", raw, rw, ok)
		}
		if alts := WeiboAlternateEdgeImageURLs(raw); len(alts) != 0 {
			t.Errorf("WeiboAlternateEdgeImageURLs(%q) = %v, want empty", raw, alts)
		}
		if expanded := ExpandWeiboImageCandidates([]string{raw}); !slices.Equal(expanded, []string{raw}) {
			t.Errorf("ExpandWeiboImageCandidates([%q]) = %v, want exact untouched input", raw, expanded)
		}
	}

	// IsWeiboOSLargeSinaimgURL detects /oslarge/ even on non-rewritable/signed sinaimg hosts,
	// while FallbackWeiboOSLargeToLargeURL refuses to rewrite them.
	for _, raw := range []string{
		"https://zzx.sinaimg.cn/oslarge/001SynZzx.jpg",
		"https://wx1.sinaimg.cn/oslarge/001SynSigned.jpg?KID=imgbed,tva&Expires=1900000000&ssig=SYNTH_SIG",
		"https://livephoto.us.sinaimg.cn/oslarge/001SynUs.jpg",
	} {
		if !IsWeiboOSLargeSinaimgURL(raw) {
			t.Errorf("IsWeiboOSLargeSinaimgURL(%q) = false, want true", raw)
		}
		if fb, ok := FallbackWeiboOSLargeToLargeURL(raw); ok || fb != "" {
			t.Errorf("FallbackWeiboOSLargeToLargeURL(%q) = (%q, %v), want empty/false", raw, fb, ok)
		}
	}
}

func TestWeiboCompressedTiersExpansionAndDedupKey(t *testing.T) {
	t.Parallel()

	for _, compressed := range []string{
		"https://wx1.sinaimg.cn/orj960/001Syn.jpg",
		"https://wx2.sinaimg.cn/orj1080/001Syn.jpg",
		"https://wx3.sinaimg.cn/bmiddle/001Syn.jpg",
		"https://wx4.sinaimg.cn/mw690/001Syn.jpg",
		"https://tvax1.sinaimg.cn/crop.0.0.180.180.180/001Syn.jpg",
		"http://127.0.0.1:18080/thumbnail/001Syn.jpg",
	} {
		if !WeiboImageURLLooksCompressed(compressed) {
			t.Errorf("WeiboImageURLLooksCompressed(%q) = false, want true", compressed)
		}
	}
	for _, uncompressed := range []string{
		"https://wx1.sinaimg.cn/large/001Syn.jpg",
		"https://wx1.sinaimg.cn/mw2000/001Syn.jpg",
		"https://wx1.sinaimg.cn/oslarge/001Syn.jpg",
		"https://wx1.sinaimg.cn/woriginal/001Syn.jpg",
		"https://example.invalid/orj960/001Syn.jpg",
	} {
		if WeiboImageURLLooksCompressed(uncompressed) {
			t.Errorf("WeiboImageURLLooksCompressed(%q) = true, want false", uncompressed)
		}
	}

	// ExpandWeiboImageCandidates preserves order, adds 3 same-family mirrors + /large/ upgrade.
	gotExpanded := ExpandWeiboImageCandidates([]string{"https://wx2.sinaimg.cn/mw2000/001Syn.jpg"})
	wantExpanded := []string{
		"https://wx2.sinaimg.cn/mw2000/001Syn.jpg",
		"https://wx1.sinaimg.cn/mw2000/001Syn.jpg",
		"https://wx3.sinaimg.cn/mw2000/001Syn.jpg",
		"https://wx4.sinaimg.cn/mw2000/001Syn.jpg",
		"https://wx2.sinaimg.cn/large/001Syn.jpg",
	}
	if !slices.Equal(gotExpanded, wantExpanded) {
		t.Fatalf("ExpandWeiboImageCandidates = %v, want %v", gotExpanded, wantExpanded)
	}

	// AppendWeiboFallbackImageCandidates adds same-host /large/ upgrade without multiplying mirrors.
	gotFallback := AppendWeiboFallbackImageCandidates(nil, []string{
		"https://wx2.sinaimg.cn/mw2000/001Syn.jpg",
		"https://zzx.sinaimg.cn/mw2000/001SynZzx.jpg",
	})
	wantFallback := []string{
		"https://wx2.sinaimg.cn/mw2000/001Syn.jpg",
		"https://zzx.sinaimg.cn/mw2000/001SynZzx.jpg",
		"https://wx2.sinaimg.cn/large/001Syn.jpg",
	}
	if !slices.Equal(gotFallback, wantFallback) {
		t.Fatalf("AppendWeiboFallbackImageCandidates = %v, want %v", gotFallback, wantFallback)
	}

	// Canonical dedup key collapses wx1..wx4/ww3 unsigned mirrors but preserves signed & zzx URLs.
	k1 := WeiboCanonicalImageDedupKey("https://wx1.sinaimg.cn/large/001Syn.jpg")
	k2 := WeiboCanonicalImageDedupKey("https://ww3.sinaimg.cn/large/001Syn.jpg")
	if k1 != "https://w*.sinaimg.cn/large/001Syn.jpg" || k1 != k2 {
		t.Fatalf("mirror dedup keys = (%q, %q), want identical w*.sinaimg.cn key", k1, k2)
	}
	zzxURL := "https://zzx.sinaimg.cn/large/001Syn.jpg"
	if k := WeiboCanonicalImageDedupKey(zzxURL); k != zzxURL {
		t.Fatalf("zzx dedup key = %q, want unchanged %q", k, zzxURL)
	}
	signedURL := "https://wx1.sinaimg.cn/large/001Syn.jpg?ssig=SYNTH_SIG"
	u, _ := url.Parse(signedURL)
	if k := WeiboPublicImageCDNFallbackDedupKey(u, signedURL); k != signedURL {
		t.Fatalf("signed dedup key = %q, want unchanged %q", k, signedURL)
	}
}
