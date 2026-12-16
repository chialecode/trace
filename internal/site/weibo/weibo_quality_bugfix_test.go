package weibo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWeiboPlaybackListRankingHDRFPSOverQualityIndexAndAV1CodecOrder(t *testing.T) {
	t.Parallel()
	client := newFastTestClient(t, "http://127.0.0.1:1", nil)

	// 1. Within the same ShortEdge tier, DynamicRange (HDR > SDR) and FPS (60 > 30)
	//    must outrank an opaque higher quality_index on SDR/30fps.
	rankJSON := `{
		"ok": 1,
		"idstr": "5099800000000001",
		"mblogid": "O00080001",
		"text_raw": "HDR帧率优先于QualityIndex排序回归测试",
		"user": {"idstr": "1000000001", "screen_name": "合成画质博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:5099800000000001",
			"media_info": {
				"duration": 20,
				"playback_list": [
					{"meta": {"label": "mp4_1080p_sdr30_hi_qi", "quality_index": 1500}, "play_info": {"url": "https://f.video.weibocdn.com/sdr30_hiqi.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 30, "bitrate": 5000000, "video_codecs": "avc1.640028", "extension": {"transcode_info": {"origin_video_dr": "SDR"}}}},
					{"meta": {"label": "hevc_1080p_sdr60_lo_qi", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/sdr60_loqi.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 60, "bitrate": 3200000, "video_codecs": "hev1.1.6.L120", "extension": {"transcode_info": {"origin_video_dr": "SDR"}}}},
					{"meta": {"label": "hevc_1080p_hdr30_lo_qi", "quality_index": 1000}, "play_info": {"url": "https://f.video.weibocdn.com/hdr30_loqi.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 30, "bitrate": 3000000, "video_codecs": "hev1.2.4.L120", "extension": {"transcode_info": {"origin_video_dr": "HDR"}}}}
				]
			}
		}
	}`
	post, err := client.ParseRawPostJSON([]byte(rankJSON), PostOptions{StreamOptions: StreamSelectOptions{PreferredCodec: "avc"}})
	if err != nil || post.Video == nil || len(post.Video.Streams) != 3 {
		t.Fatalf("ParseRawPostJSON(rank): err=%v video=%+v", err, post)
	}
	if post.Video.Streams[0].Label != "hevc_1080p_hdr30_lo_qi" ||
		post.Video.Streams[1].Label != "hevc_1080p_sdr60_lo_qi" ||
		post.Video.Streams[2].Label != "mp4_1080p_sdr30_hi_qi" {
		t.Fatalf("unexpected rank order = [%s, %s, %s], want [hdr30, sdr60, sdr30_hi_qi]",
			post.Video.Streams[0].Label, post.Video.Streams[1].Label, post.Video.Streams[2].Label)
	}

	// 2. detectWeiboVideoCodec detects AV1 (av01 / av1 token) without false positives.
	codecCases := []struct {
		vc, lbl, want string
	}{
		{"av01.0.08M.08", "mp4_1080p", "av1"},
		{"", "av1_mp4_1080p", "av1"},
		{"", "mp4_1080p_av1", "av1"},
		{"av1", "", "av1"},
		{"", "wav1_mp4_1080p", "avc"},
		{"hev1.1.6.L120", "mp4_1080p", "hevc"},
		{"avc1.640028", "mp4_1080p", "avc"},
	}
	for _, tc := range codecCases {
		if got := detectWeiboVideoCodec(tc.vc, tc.lbl); got != tc.want {
			t.Errorf("detectWeiboVideoCodec(%q, %q) = %q, want %q", tc.vc, tc.lbl, got, tc.want)
		}
	}

	// 3. CodecOrder & PreferredCodec="av1" rank AV1/HEVC/AVC at equal tier/DR/FPS/QI.
	codecJSON := `{
		"ok": 1,
		"idstr": "5099800000000002",
		"mblogid": "O00080002",
		"text_raw": "AV1与CodecOrder排序测试",
		"user": {"idstr": "1000000001", "screen_name": "合成画质博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:5099800000000002",
			"media_info": {
				"duration": 15,
				"playback_list": [
					{"meta": {"label": "mp4_1080p_hevc", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/c_hevc.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 30, "bitrate": 3500000, "video_codecs": "hev1.1.6.L120"}},
					{"meta": {"label": "mp4_1080p_av1", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/c_av1.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 30, "bitrate": 3200000, "video_codecs": "av01.0.08M.08"}},
					{"meta": {"label": "mp4_1080p_avc", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/c_avc.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 30, "bitrate": 4000000, "video_codecs": "avc1.640028"}}
				]
			}
		}
	}`
	pAV1, err := client.ParseRawPostJSON([]byte(codecJSON), PostOptions{StreamOptions: StreamSelectOptions{PreferredCodec: "av1"}})
	if err != nil || pAV1.Video == nil || pAV1.Video.Selected == nil || pAV1.Video.Selected.Codec != "av1" {
		t.Fatalf("PreferredCodec=av1 selected = %+v (err=%v), want av1", pAV1.Video, err)
	}
	pOrder, err := client.ParseRawPostJSON([]byte(codecJSON), PostOptions{
		StreamOptions: StreamSelectOptions{CodecOrder: []string{"hevc", "av1", "avc"}},
	})
	if err != nil || pOrder.Video == nil || len(pOrder.Video.Streams) != 3 {
		t.Fatalf("CodecOrder parse failed: err=%v video=%+v", err, pOrder)
	}
	if pOrder.Video.Streams[0].Codec != "hevc" || pOrder.Video.Streams[1].Codec != "av1" || pOrder.Video.Streams[2].Codec != "avc" {
		t.Fatalf("CodecOrder [hevc,av1,avc] got [%s,%s,%s]",
			pOrder.Video.Streams[0].Codec, pOrder.Video.Streams[1].Codec, pOrder.Video.Streams[2].Codec)
	}
	// Default UI order [avc, av1, hevc]: when only av1 and hevc exist, av1 must beat hevc.
	noAVCJSON := strings.Replace(codecJSON, `{"meta": {"label": "mp4_1080p_avc", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/c_avc.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 30, "bitrate": 4000000, "video_codecs": "avc1.640028"}}`, ``, 1)
	noAVCJSON = strings.Replace(noAVCJSON, ",\n\t\t\t\t\t\n", "\n", 1)
	pOrder2, err := client.ParseRawPostJSON([]byte(noAVCJSON), PostOptions{
		StreamOptions: StreamSelectOptions{CodecOrder: []string{"avc", "av1", "hevc"}},
	})
	if err != nil || pOrder2.Video == nil || pOrder2.Video.Selected == nil || pOrder2.Video.Selected.Codec != "av1" {
		t.Fatalf("CodecOrder [avc,av1,hevc] without avc selected = %+v (err=%v), want av1", pOrder2.Video, err)
	}
}

func TestWeiboMixedMediaLegacyFallbackPromotionAndTVComponentEnrichment(t *testing.T) {
	t.Parallel()

	var compCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/api/component":
			compCalls.Add(1)
			q := r.URL.Query().Get("page")
			if strings.Contains(q, "1034:5099800000000022") {
				_, _ = w.Write([]byte(`{
					"code": "100000",
					"data": {
						"Component_Play_Playinfo": {
							"oid": "1034:5099800000000022",
							"mid": "5099800000000020",
							"duration": 18,
							"cover_image": "//wx1.sinaimg.cn/orj960/comp_mix_cov.jpg",
							"urls": {
								"超清 2K60": "//f.video.weibocdn.com/mix_comp_2k60.mp4?template=2560x1440.25.0",
								"高清 1080P": "//f.video.weibocdn.com/mix_comp_1080.mp4?template=1920x1080.25.0"
							}
						}
					}
				}`))
				return
			}
			// No richer streams for un-upgradable OID.
			_, _ = w.Write([]byte(`{
				"code": "100000",
				"data": {
					"Component_Play_Playinfo": {
						"oid": "1034:5099800000000029",
						"duration": 10,
						"urls": {}
					}
				}
			}`))
		case "/ajax/statuses/show":
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"idstr": "5099800000000020",
				"mblogid": "O00080020",
				"text_raw": "混排图视频遗留回退补拉测试",
				"user": {"idstr": "1000000001", "screen_name": "合成混排博主"},
				"mix_media_info": {
					"items": [
						{
							"type": "pic",
							"id": "pic_mix_01",
							"data": {
								"pic_id": "pic_mix_01",
								"large": {"url": "https://wx1.sinaimg.cn/large/pic_mix_01.jpg", "width": 1080, "height": 1440}
							}
						},
						{
							"type": "video",
							"id": "1034:5099800000000022",
							"data": {
								"object_id": "1034:5099800000000022",
								"page_pic": {"url": "https://wx1.sinaimg.cn/large/mix_vid_cov.jpg"},
								"media_info": {
									"duration": 18,
									"mp4_720p_mp4": "https://f.us.sinaimg.cn/mix_legacy_720.mp4?template=1280x720.25.0"
								}
							}
						},
						{
							"type": "video",
							"id": "1034:5099800000000029",
							"data": {
								"object_id": "1034:5099800000000029",
								"page_pic": {"url": "https://wx1.sinaimg.cn/large/mix_vid_cov2.jpg"},
								"media_info": {
									"duration": 10,
									"mp4_720p_mp4": "https://f.us.sinaimg.cn/mix_legacy_keep720.mp4?template=1280x720.25.0"
								}
							}
						}
					]
				}
			}`))
		}
	}))
	defer srv.Close()

	client := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTH_MIX_LEGACY"))

	// 1. Single-video mix_media_info promoted to post.Video preserves LegacyFallback=true.
	singleMixJSON := `{
		"ok": 1,
		"idstr": "5099800000000019",
		"mblogid": "O00080019",
		"text_raw": "单视频混排提升保留LegacyFallback",
		"user": {"idstr": "1000000001", "screen_name": "合成混排博主"},
		"mix_media_info": {
			"items": [
				{
					"type": "video",
					"id": "1034:5099800000000019",
					"data": {
						"object_id": "1034:5099800000000019",
						"page_pic": {"url": "https://wx1.sinaimg.cn/large/single_mix_cov.jpg"},
						"media_info": {
							"duration": 12,
							"mp4_720p_mp4": "https://f.us.sinaimg.cn/single_mix_720.mp4?template=1280x720.25.0"
						}
					}
				}
			]
		}
	}`
	pSingle, err := client.ParseRawPostJSON([]byte(singleMixJSON))
	if err != nil || pSingle.Video == nil || len(pSingle.Images) != 0 {
		t.Fatalf("single-video mix promotion failed: err=%v post=%+v", err, pSingle)
	}
	if !pSingle.Video.LegacyFallback {
		t.Fatalf("promoted single-video mix_media_info must preserve LegacyFallback=true, got %+v", pSingle.Video)
	}

	// 2. Raw multi-item mix_media_info marks ImageAsset.LegacyFallback=true before /tv/api/component.
	rawMixJSON := `{
		"ok": 1,
		"idstr": "5099800000000020",
		"mblogid": "O00080020",
		"text_raw": "列表载荷混排",
		"user": {"idstr": "1000000001", "screen_name": "合成混排博主"},
		"mix_media_info": {
			"items": [
				{"type": "pic", "id": "pic_mix_01", "data": {"pic_id": "pic_mix_01", "large": {"url": "https://wx1.sinaimg.cn/large/pic_mix_01.jpg", "width": 1080, "height": 1440}}},
				{"type": "video", "id": "1034:5099800000000022", "data": {"object_id": "1034:5099800000000022", "page_pic": {"url": "https://wx1.sinaimg.cn/large/mix_vid_cov.jpg"}, "media_info": {"duration": 18, "mp4_720p_mp4": "https://f.us.sinaimg.cn/mix_legacy_720.mp4?template=1280x720.25.0"}}}
			]
		}
	}`
	pRawMix, err := client.ParseRawPostJSON([]byte(rawMixJSON))
	if err != nil || len(pRawMix.Images) != 2 {
		t.Fatalf("ParseRawPostJSON(rawMix): err=%v images=%+v", err, pRawMix)
	}
	if !pRawMix.Images[1].LegacyFallback || pRawMix.Images[1].TVComponentChecked {
		t.Fatalf("mixed video asset must have LegacyFallback=true && TVComponentChecked=false, got %+v", pRawMix.Images[1])
	}

	// 3. GetPost runs /tv/api/component for mixed-media LegacyFallback video slots,
	//    upgrades slot 2 to 2K60 (clearing LegacyFallback), and marks both video slots TVComponentChecked=true.
	compCalls.Store(0)
	post, err := client.GetPost(context.Background(), "5099800000000020")
	if err != nil {
		t.Fatalf("GetPost(mixed): %v", err)
	}
	if got := compCalls.Load(); got != 2 {
		t.Fatalf("TVComponent calls = %d, want 2 (one per mixed LegacyFallback video)", got)
	}
	if len(post.Images) != 3 {
		t.Fatalf("len(post.Images) = %d, want 3", len(post.Images))
	}
	upgraded := post.Images[1]
	if upgraded.VideoStream == nil || upgraded.VideoStream.ShortEdge != 1440 || upgraded.VideoStream.FPS != 60 ||
		upgraded.LegacyFallback || !upgraded.TVComponentChecked ||
		!strings.Contains(upgraded.MotionURL, "mix_comp_2k60.mp4") {
		t.Fatalf("mixed video slot 2 was not enriched via /tv/api/component: %+v (stream=%+v)", upgraded, upgraded.VideoStream)
	}
	kept := post.Images[2]
	if !kept.LegacyFallback || !kept.TVComponentChecked || kept.VideoStream == nil || kept.VideoStream.ShortEdge != 720 {
		t.Fatalf("un-upgradable mixed video slot 3 should preserve 720p and mark TVComponentChecked=true: %+v", kept)
	}
}
