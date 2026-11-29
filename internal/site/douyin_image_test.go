package site

import "testing"

func TestDouyinImageURLRankingAndUpgradeDetection(t *testing.T) {
	// Strict ascending quality ladder covering:
	//  1. thumb (<720px) < non-thumb (>=720px or uncapped)
	//  2. smaller explicit :W:H cap < larger explicit :W:H cap < uncapped (:0:0 or no :W:H)
	//  3. within equal cap / uncapped: .heic < .webp < .jpeg/.png
	//  4. within same cap + format: q75 < :0:0:q75 < implicit :0:0 < q80 < :0:0:q80 < q95 < ~noop
	ladder := []string{
		"https://p3-pc-sign.douyinpic.com/aweme/100x100/avatar.jpeg?x-signature=sig0",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-resize-origshort-autoq-80:330:330.jpeg?x-signature=sig1",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:720:1280:q80.webp?x-signature=sig2",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:720:1280:q80.jpeg?x-signature=sig3",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:1080:1920:q80.jpeg?x-signature=sig4",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.webp?x-signature=sig5",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.jpeg?x-signature=sig6",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:2160:3840:q75.webp?x-signature=sig7",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.heic?x-signature=sig8",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.webp?x-signature=sig9",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0:q80.webp?x-signature=sig10",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.jpeg?x-signature=sig11",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0:q75.jpeg?x-signature=sig12",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0.jpeg?x-signature=sig13",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q80.jpeg?x-signature=sig14",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0:q80.jpeg?x-signature=sig15",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q95.jpeg?x-signature=sig16",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~noop.jpeg?x-signature=sig17",
	}

	// Verify strict total-order monotonicity and transitivity across every pair (i < j).
	for i := 0; i < len(ladder); i++ {
		if got := CompareDouyinImageURLQuality(ladder[i], ladder[i]); got != 0 {
			t.Fatalf("reflexivity failed for %q: got %d", ladder[i], got)
		}
		for j := i + 1; j < len(ladder); j++ {
			if got := CompareDouyinImageURLQuality(ladder[j], ladder[i]); got <= 0 {
				t.Fatalf("expected ladder[%d] %q > ladder[%d] %q, got %d", j, ladder[j], i, ladder[i], got)
			}
			if got := CompareDouyinImageURLQuality(ladder[i], ladder[j]); got >= 0 {
				t.Fatalf("expected ladder[%d] %q < ladder[%d] %q, got %d", i, ladder[i], j, ladder[j], got)
			}
		}
	}

	// Targeted table-driven pairwise assertions for Issue #234 regression cases.
	pairCases := []struct {
		name string
		a, b string
		want int
	}{
		{
			name: "thumb_jpeg_loses_to_uncapped_webp",
			a:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-resize-origshort-autoq-80:330:330.jpeg",
			b:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.webp",
			want: -1,
		},
		{
			name: "downscaled_720x1280_jpeg_loses_to_uncapped_q75_webp",
			a:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:720:1280:q80.jpeg",
			b:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.webp",
			want: -1,
		},
		{
			name: "downscaled_1080x1920_jpeg_loses_to_2160x3840_webp",
			a:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:1080:1920:q80.jpeg",
			b:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:2160:3840:q75.webp",
			want: -1,
		},
		{
			name: "equal_uncapped_q75_jpeg_beats_q75_webp",
			a:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.jpeg",
			b:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.webp",
			want: 1,
		},
		{
			name: "uncapped_q75_jpeg_beats_uncapped_0_0_q80_webp",
			a:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.jpeg",
			b:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0:q80.webp",
			want: 1,
		},
		{
			name: "noop_jpeg_beats_q80_jpeg",
			a:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~noop.jpeg",
			b:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q80.jpeg",
			want: 1,
		},
		{
			name: "q80_jpeg_beats_implicit_0_0_jpeg",
			a:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q80.jpeg",
			b:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0.jpeg",
			want: 1,
		},
		{
			name: "implicit_0_0_jpeg_beats_q75_jpeg",
			a:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0.jpeg",
			b:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.jpeg",
			want: 1,
		},
		{
			name: "raw_object_jpeg_ties_noop_jpeg",
			a:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1.jpeg",
			b:    "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~noop.jpeg",
			want: 0,
		},
	}
	for _, tc := range pairCases {
		t.Run(tc.name, func(t *testing.T) {
			if got := CompareDouyinImageURLQuality(tc.a, tc.b); got != tc.want {
				t.Fatalf("CompareDouyinImageURLQuality(%q, %q) = %d, want %d", tc.a, tc.b, got, tc.want)
			}
			if got := CompareDouyinImageURLQuality(tc.b, tc.a); got != -tc.want {
				t.Fatalf("antisymmetry failed for (%q, %q): got %d, want %d", tc.b, tc.a, got, -tc.want)
			}
		})
	}

	if !IsDouyinWatermarkedImageURL("https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img~tplv-dy-water-v2:q80.jpeg") {
		t.Fatal("expected tplv-dy-water URL to be flagged as watermarked")
	}
	if !IsDouyinWatermarkedImageURL("https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/watermark_img.jpeg") {
		t.Fatal("expected watermark URL to be flagged as watermarked")
	}
	if IsDouyinWatermarkedImageURL(ladder[6]) {
		t.Fatal("clean ds-rs-v1 JPEG URL must not be flagged as watermarked")
	}

	// Upgrade detection checks.
	uncappedQ80Cands := []string{
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0:q80.jpeg",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.webp",
	}
	uncappedQ75Cands := []string{
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.webp",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.jpeg",
	}
	downscaledJPEGCands := []string{
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.webp",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:720:1280:q80.jpeg",
	}
	if !DouyinImageSlotHasUpgrade("images/01.webp", "", uncappedQ75Cands) {
		t.Fatal("local .webp with remote uncapped .jpeg candidate must trigger upgrade")
	}
	if DouyinImageSlotHasUpgrade("images/01.webp", "", downscaledJPEGCands) {
		t.Fatal("downscaled :720:1280.jpeg must not outrank uncapped .webp to trigger upgrade")
	}
	if DouyinImageSlotHasUpgrade("images/01.webp", "", []string{ladder[1]}) {
		t.Fatal("thumbnail-only :330:330.jpeg candidate must not trigger upgrade for local .webp")
	}
	if !DouyinImageSlotHasUpgrade("images/01.heic", "", []string{ladder[9]}) {
		t.Fatal("local .heic with remote uncapped .webp candidate must trigger upgrade")
	}
	if DouyinImageSlotHasUpgrade("images/01.jpg", "", []string{ladder[9]}) {
		t.Fatal("local .jpg with only remote .webp candidate must not trigger upgrade")
	}
	if !DouyinImageSlotHasUpgrade("images/01.jpg", "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.jpeg", uncappedQ80Cands) {
		t.Fatal("local .jpg from q75 template with remote :0:0:q80 template must trigger upgrade")
	}
	if DouyinImageSlotHasUpgrade("images/01.webp", "", []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-water:q80.jpeg"}) {
		t.Fatal("watermarked candidate must never trigger upgrade")
	}
}
