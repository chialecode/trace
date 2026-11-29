package site

import "testing"

func TestDouyinImageURLRankingAndUpgradeDetection(t *testing.T) {
	urls := []string{
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.heic?x-signature=sig1",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.webp?x-signature=sig2",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-resize-origshort-autoq-80:330:330.jpeg?x-signature=sig3",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.jpeg?x-signature=sig4",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:720:1307:q80.jpeg?x-signature=sig5",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.jpeg?x-signature=sig6",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0:q80.jpeg?x-signature=sig7",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:0:0.jpeg?x-signature=sig8",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~noop.jpeg?x-signature=sig9",
	}

	// Verify strict total-order monotonicity across the ladder.
	for i := 0; i+1 < len(urls); i++ {
		if i == len(urls)-2 {
			// :0:0.jpeg (no qNN) and ~noop.jpeg are both uncompressed full-res.
			continue
		}
		if got := CompareDouyinImageURLQuality(urls[i+1], urls[i]); got <= 0 {
			t.Fatalf("expected %q to rank strictly above %q, got %d", urls[i+1], urls[i], got)
		}
		if got := CompareDouyinImageURLQuality(urls[i], urls[i+1]); got >= 0 {
			t.Fatalf("expected %q to rank strictly below %q, got %d", urls[i], urls[i+1], got)
		}
	}

	if !IsDouyinWatermarkedImageURL("https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img~tplv-dy-water-v2:q80.jpeg") {
		t.Fatal("expected tplv-dy-water URL to be flagged as watermarked")
	}
	if !IsDouyinWatermarkedImageURL("https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/watermark_img.jpeg") {
		t.Fatal("expected watermark URL to be flagged as watermarked")
	}
	if IsDouyinWatermarkedImageURL(urls[5]) {
		t.Fatal("clean ds-rs-v1 JPEG URL must not be flagged as watermarked")
	}

	// Upgrade detection checks.
	jpegCands := []string{
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.jpeg",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.webp",
	}
	if !DouyinImageSlotHasUpgrade("images/01.webp", "", jpegCands) {
		t.Fatal("local .webp with remote .jpeg candidate must trigger upgrade")
	}
	if !DouyinImageSlotHasUpgrade("images/01.heic", "", []string{urls[1]}) {
		t.Fatal("local .heic with remote .webp candidate must trigger upgrade")
	}
	if DouyinImageSlotHasUpgrade("images/01.jpg", "", []string{urls[1]}) {
		t.Fatal("local .jpg with only remote .webp candidate must not trigger upgrade")
	}
	if !DouyinImageSlotHasUpgrade("images/01.jpg", "https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-aweme-images:q75.jpeg", jpegCands) {
		t.Fatal("local .jpg from q75 template with remote q80 template must trigger upgrade")
	}
	if DouyinImageSlotHasUpgrade("images/01.webp", "", []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/img1~tplv-dy-water:q80.jpeg"}) {
		t.Fatal("watermarked candidate must never trigger upgrade")
	}
}
