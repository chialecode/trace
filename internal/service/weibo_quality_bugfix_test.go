package service

import (
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site/weibo"
)

func TestCanReuseWeiboPostMediaRejectsMixedMediaLegacyFallbackAndResolvesAV1CodecOrder(t *testing.T) {
	t.Parallel()

	// 1. Root post mixed-media video with LegacyFallback=true must NOT be reused from mymblog cache.
	rootLegacyMix := &weibo.Post{
		Mid:    "5099830000000001",
		Author: weibo.AuthorSummary{UID: "100201"},
		Images: []weibo.ImageAsset{
			{Index: 1, Kind: weibo.MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic1.jpg"},
			{
				Index:          2,
				Kind:           weibo.MediaKindVideo,
				ObjectID:       "1034:5099830000000001",
				LegacyFallback: true,
				VideoStream:    &weibo.VideoStream{URL: "https://f.us.sinaimg.cn/legacy_mix.mp4"},
			},
		},
	}
	if canReuseWeiboPostMedia(rootLegacyMix) {
		t.Fatal("canReuseWeiboPostMedia must reject root mixed-media video with LegacyFallback=true")
	}
	rootLegacyMix.Images[1].LegacyFallback = false
	if !canReuseWeiboPostMedia(rootLegacyMix) {
		t.Fatal("canReuseWeiboPostMedia must accept complete root mixed-media video once LegacyFallback=false")
	}

	// 2. Retweeted post mixed-media video with LegacyFallback=true must NOT be reused either.
	rtLegacyMix := &weibo.Post{
		Mid:       "5099830000000002",
		Author:    weibo.AuthorSummary{UID: "100201"},
		IsRetweet: true,
		Retweeted: &weibo.Post{
			Mid:    "5099830000000001",
			Author: weibo.AuthorSummary{UID: "100202"},
			Images: []weibo.ImageAsset{
				{
					Index:          1,
					Kind:           weibo.MediaKindVideo,
					ObjectID:       "1034:5099830000000001",
					LegacyFallback: true,
					VideoStream:    &weibo.VideoStream{URL: "https://f.us.sinaimg.cn/legacy_rt_mix.mp4"},
				},
			},
		},
	}
	if canReuseWeiboPostMedia(rtLegacyMix) {
		t.Fatal("canReuseWeiboPostMedia must reject retweeted mixed-media video with LegacyFallback=true")
	}
	rtLegacyMix.Retweeted.Images[0].LegacyFallback = false
	if !canReuseWeiboPostMedia(rtLegacyMix) {
		t.Fatal("canReuseWeiboPostMedia must accept complete retweeted mixed-media video once LegacyFallback=false")
	}

	// 3. resolveWeiboCodecFromOrder and Backend.preferredWeiboCodec honor av1/av01 alongside hevc/avc.
	if got := resolveWeiboCodecFromOrder([]string{"av1", "hevc", "avc"}, "avc"); got != "av1" {
		t.Fatalf("resolveWeiboCodecFromOrder([av1,hevc,avc]) = %q, want av1", got)
	}
	if got := resolveWeiboCodecFromOrder([]string{"av01", "avc"}, "hevc"); got != "av1" {
		t.Fatalf("resolveWeiboCodecFromOrder([av01,avc]) = %q, want av1", got)
	}
	if got := resolveWeiboCodecFromOrder(nil, "av1"); got != "av1" {
		t.Fatalf("resolveWeiboCodecFromOrder(nil, av1) = %q, want av1", got)
	}
	tmp := t.TempDir()
	setStore, _, _, err := settings.Open(filepath.Join(tmp, "settings.json"), filepath.Join(tmp, "cache"))
	if err != nil {
		t.Fatalf("settings.Open: %v", err)
	}
	cfg := setStore.Get()
	cfg.CodecOrder = []string{"av1", "hevc", "avc"}
	if _, err := setStore.Update(cfg); err != nil {
		t.Fatalf("settings.Update(av1 CodecOrder): %v", err)
	}
	b := &Backend{settings: setStore}
	if got := b.preferredWeiboCodec(); got != "av1" {
		t.Fatalf("preferredWeiboCodec([av1,hevc,avc]) = %q, want av1", got)
	}
}
