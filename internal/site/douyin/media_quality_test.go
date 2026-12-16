package douyin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"trace.invalid/trace/internal/site"
)

func TestDouyinStaticImagesRankingAndWatermarkFreeAltFields(t *testing.T) {
	t.Parallel()
	// 1. filterNoteImageURLs orders non-thumb & uncapped/larger explicit :W:H caps
	//    ahead of smaller caps/thumbs, and at equal/uncapped resolution ranks
	//    .jpeg/.png > .webp/.avif/.image > .heic and ~noop > higher qNN > implicit :0:0 > q75,
	//    while strictly excluding watermark URLs.
	raw := []string{
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~tplv-dy-water-v2:q90.jpeg",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~tplv-dy-resize-origshort-autoq-80:330:330.jpeg",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~tplv-dy-aweme-images:q75.webp",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~tplv-dy-aweme-images:q75.heic",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~tplv-dy-aweme-images-ds-rs-v1:720:1280:q80.jpeg",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.jpeg",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~tplv-dy-aweme-images:q75.jpeg",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~tplv-dy-aweme-images:0:0.jpeg",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~tplv-dy-aweme-images:0:0:q80.jpeg",
		"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/a~noop.jpeg",
	}
	got := filterNoteImageURLs(raw, false)
	if len(got) != 9 {
		t.Fatalf("len(got) = %d, want 9 (watermark excluded): %v", len(got), got)
	}
	wantSubstrs := []string{
		"~noop.jpeg",
		":0:0:q80.jpeg",
		":0:0.jpeg",
		":q75.jpeg",
		":q75.webp",
		":q75.heic",
		":1440:2614:q80.jpeg",
		":720:1280:q80.jpeg",
		":330:330.jpeg",
	}
	for i, want := range wantSubstrs {
		if !strings.Contains(got[i], want) {
			t.Fatalf("got[%d] = %q, want substring %q (full=%v)", i, got[i], want, got)
		}
	}

	// 2. Watermark-free alternative fields: image_post_info.image_list,
	//    watermark_free_download_url_list, origin_image, display_image, bitrate_images,
	//    while strictly excluding watermarked download_url_list.
	rawJSON := `{
		"aweme_id": "7610000000000000001",
		"aweme_type": 68,
		"desc": "合成多字段无水印图文测试",
		"author": {"uid": "1001", "sec_uid": "MS4wLjABAAAA_SYNTH_IMG_ALT_01", "nickname": "合成作者"},
		"image_post_info": {
			"image_list": [
				{
					"width": 1080,
					"height": 1440,
					"url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p1_fallback~tplv-dy-aweme-images:q75.webp"],
					"download_url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p1_watermarked.jpeg"],
					"origin_image": {
						"uri": "tos-cn-i-synth/p1_origin",
						"width": 1440,
						"height": 2614,
						"url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p1_origin~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.jpeg"]
					},
					"display_image": {
						"width": 720,
						"height": 1280,
						"url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p1_display.jpeg"]
					}
				},
				{
					"uri": "tos-cn-i-synth/p2_bitrate",
					"width": 1080,
					"height": 1440,
					"url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p2_base.webp"],
					"download_url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p2_wm.jpeg"],
					"watermark_free_download_url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p2_nowm.jpeg"],
					"bitrate_images": [
						{
							"name": "high_2k",
							"bitrate_image": {
								"width": 2160,
								"height": 2880,
								"data_size": 900000,
								"url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p2_2k.jpeg"]
							}
						}
					]
				}
			]
		}
	}`
	var node rawAwemeNode
	if err := json.Unmarshal([]byte(rawJSON), &node); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	work, err := parseAwemeWork(&node, StreamSelectOptions{}, false, true)
	if err != nil {
		t.Fatalf("parseAwemeWork: %v", err)
	}
	if work.Kind != WorkKindNote || len(work.Pages) != 2 {
		t.Fatalf("unexpected note parse: kind=%q pages=%d", work.Kind, len(work.Pages))
	}
	if work.Pages[0].Width != 1440 || work.Pages[0].Height != 2614 || !strings.Contains(work.Pages[0].ImageURLs[0], "p1_origin") {
		t.Fatalf("page 1 did not prefer higher-res origin_image: %+v", work.Pages[0])
	}
	if work.Pages[1].Width != 2160 || work.Pages[1].Height != 2880 || !strings.Contains(work.Pages[1].ImageURLs[0], "p2_2k.jpeg") {
		t.Fatalf("page 2 did not prefer higher-res bitrate_images: %+v", work.Pages[1])
	}
	for _, pg := range work.Pages {
		for _, u := range pg.ImageURLs {
			if strings.Contains(u, "p1_watermarked") || strings.Contains(u, "p2_wm") {
				t.Fatalf("download_url_list watermarked URL leaked: %s", u)
			}
		}
	}

	// 3. Dimension-less origin_image / watermark_free_download_url_list must NEVER be
	//    demoted behind smaller preview dims on display_image when top-level width/height == 0.
	dimlessImg := rawNoteImage{
		URI:                          "tos-cn-i-synth/dimless_p3",
		WatermarkFreeDownloadURLList: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p3_nowm~noop.jpeg"},
		OriginImage: &rawURLContainer{
			URLList: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p3_origin~tplv-dy-aweme-images-ds-rs-v1:1440:2614:q80.jpeg"},
		},
		DisplayImage: &rawURLContainer{
			Width:   720,
			Height:  960,
			URLList: []string{"https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/p3_display~tplv-dy-aweme-images:q75.webp"},
		},
	}
	gotURLs, gotW, gotH, _ := extractNoteImageCandidates(dimlessImg, false)
	if len(gotURLs) != 3 || !strings.Contains(gotURLs[0], "p3_nowm~noop.jpeg") || !strings.Contains(gotURLs[1], "p3_origin") {
		t.Fatalf("dimension-less origin/watermark_free source demoted behind display_image: %v", gotURLs)
	}
	if gotW != 0 || gotH != 0 {
		t.Fatalf("expected unknown dims (0x0) rather than display_image preview dims, got %dx%d", gotW, gotH)
	}
}

func TestDouyinVideoResolutionTierAndUnifiedRanking(t *testing.T) {
	t.Parallel()
	// 1. Pixel-first classifyResolutionTier: 720p with quality_type=10 stays 720P;
	//    cinema-widescreen 1920x816 -> 1080P, 3840x1600 -> 4K; tall portrait 1080x2400 -> 1080P;
	//    shortEdge == 0 falls back to gear_name / corrected quality_type.
	cases := []struct {
		name      string
		w, h      int
		gear      string
		qt        int
		wantTier  int
		wantLabel string
	}{
		{"720p_with_qt10_never_promoted", 720, 1280, "normal_720_0", 10, 720, "720P"},
		{"1080p_portrait", 1080, 1920, "adapt_lowest_1080_1", 2, 1080, "1080P"},
		{"cinema_widescreen_1080p", 1920, 816, "normal_816", 0, 1080, "1080P"},
		{"cinema_widescreen_4k", 3840, 1600, "", 0, 2160, "4K"},
		{"tall_phone_1080p_not_2k", 1080, 2400, "", 0, 1080, "1080P"},
		{"fallback_qt1_1080p", 0, 0, "", 1, 1080, "1080P"},
		{"fallback_qt2_1080p", 0, 0, "", 2, 1080, "1080P"},
		{"fallback_qt10_720p", 0, 0, "", 10, 720, "720P"},
		{"fallback_qt20_540p", 0, 0, "", 20, 540, "540P"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotTier, gotLabel := classifyResolutionTier(tc.w, tc.h, tc.gear, tc.qt)
			if gotTier != tc.wantTier || gotLabel != tc.wantLabel {
				t.Fatalf("classifyResolutionTier(%d,%d,%q,%d) = (%d,%q), want (%d,%q)",
					tc.w, tc.h, tc.gear, tc.qt, gotTier, gotLabel, tc.wantTier, tc.wantLabel)
			}
		})
	}

	// 2. 720P AVC (quality_type: 10) must NEVER beat real 1080P HEVC even when PreferredCodec == "avc".
	v720vs1080 := &rawVideoNode{
		BitRate: []rawBitRateEntry{
			{
				GearName: "normal_720_0", QualityType: 10, BitRate: 3000000, IsBytevc1: 0, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 720, Height: 1280, URLList: []string{"https://v26-web.douyinvod.com/synth/720_avc.mp4"}},
			},
			{
				GearName: "adapt_lowest_1080_1", QualityType: 2, BitRate: 2200000, IsBytevc1: 1, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, URLList: []string{"https://v26-web.douyinvod.com/synth/1080_hevc.mp4"}},
			},
		},
	}
	best, err := SelectStreamFromVideoNode(v720vs1080, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if err != nil || best.Tier != 1080 || best.Codec != "hevc" {
		t.Fatalf("expected real 1080P HEVC to beat 720P AVC (qt=10), got %+v err=%v", best, err)
	}

	// 3. Tier > HDR > FPS > PreferredCodec > BitRate > DataSize:
	//    - 1080p60 HEVC beats 1080p30 AVC even when PreferredCodec == "avc"
	//    - 1080p30 HDR HEVC beats 1080p60 SDR AVC
	//    - 1080p30 SDR AVC still beats 1080p30 SDR HEVC when PreferredCodec == "avc" (DEC-043)
	//    - DataSize breaks ties when all higher keys match
	vFPS := &rawVideoNode{
		BitRate: []rawBitRateEntry{
			{
				GearName: "normal_1080_0", BitRate: 3500000, IsBytevc1: 0, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, DataSize: json.Number("6000000"), URLList: []string{"https://v26-web.douyinvod.com/synth/1080p30_avc.mp4"}},
			},
			{
				GearName: "adapt_1080_60", BitRate: 2800000, IsBytevc1: 1, FPS: 60,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, DataSize: json.Number("5000000"), URLList: []string{"https://v26-web.douyinvod.com/synth/1080p60_hevc.mp4"}},
			},
		},
	}
	bestFPS, err := SelectStreamFromVideoNode(vFPS, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if err != nil || bestFPS.FPS != 60 || bestFPS.Codec != "hevc" {
		t.Fatalf("expected 1080p60 HEVC to beat 1080p30 AVC, got %+v err=%v", bestFPS, err)
	}

	vHDR := &rawVideoNode{
		BitRate: []rawBitRateEntry{
			{
				GearName: "normal_1080_60", BitRate: 4000000, IsBytevc1: 0, FPS: 60,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, URLList: []string{"https://v26-web.douyinvod.com/synth/1080p60_sdr_avc.mp4"}},
			},
			{
				GearName: "hdr_1080_30", BitRate: 3000000, IsBytevc1: 1, HDRType: json.RawMessage(`1`), HDRBit: json.RawMessage(`10`), FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, URLList: []string{"https://v26-web.douyinvod.com/synth/1080p30_hdr_hevc.mp4"}},
			},
		},
	}
	bestHDR, err := SelectStreamFromVideoNode(vHDR, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if err != nil || !bestHDR.HDR || bestHDR.Codec != "hevc" {
		t.Fatalf("expected 1080p HDR HEVC to beat 1080p SDR AVC, got %+v err=%v", bestHDR, err)
	}

	vSizeTie := &rawVideoNode{
		BitRate: []rawBitRateEntry{
			{
				GearName: "a", BitRate: 3000000, IsBytevc1: 0, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, DataSize: json.Number("4000000"), URLList: []string{"https://v26-web.douyinvod.com/synth/small.mp4"}},
			},
			{
				GearName: "b", BitRate: 3000000, IsBytevc1: 0, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, DataSize: json.Number("5500000"), URLList: []string{"https://v26-web.douyinvod.com/synth/big.mp4"}},
			},
		},
	}
	bestTie, err := SelectStreamFromVideoNode(vSizeTie, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if err != nil || bestTie.DataSize != 5500000 {
		t.Fatalf("expected DataSize tie-breaker to pick 5500000, got %+v err=%v", bestTie, err)
	}
}

func TestDouyinOriginalSourceFallbackAndNotePagesOriginalURLs(t *testing.T) {
	t.Parallel()
	// 1. originalSourceURLs falls back to play_addr_h264 / play_addr_265 / bit_rate[].play_addr.uri.
	ep := DefaultEndpoints().PlayOriginal
	for _, tc := range []struct {
		name string
		node *rawVideoNode
		want string
	}{
		{
			name: "play_addr_h264_fallback",
			node: &rawVideoNode{PlayAddrH264: &rawURLContainer{URI: "v0200fg10000h264uri001"}},
			want: "v0200fg10000h264uri001",
		},
		{
			name: "play_addr_265_fallback",
			node: &rawVideoNode{PlayAddr: &rawURLContainer{URI: ""}, PlayAddr265: &rawURLContainer{URI: "v0200fg10000h265uri002"}},
			want: "v0200fg10000h265uri002",
		},
		{
			name: "bit_rate_uri_fallback",
			node: &rawVideoNode{
				BitRate: []rawBitRateEntry{{PlayAddr: &rawURLContainer{URI: "v0200fg10000bruri00003"}}},
			},
			want: "v0200fg10000bruri00003",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := originalSourceURLs(ep, tc.node)
			if len(got) != 1 {
				t.Fatalf("got %v, want 1 URL", got)
			}
			u, err := url.Parse(got[0])
			if err != nil || u.Query().Get("video_id") != tc.want || u.Query().Get("ratio") != "default" {
				t.Fatalf("unexpected URL %q", got[0])
			}
		})
	}

	// 2. GetWorkDetail populates OriginalURLs on NotePageLivePhoto and NotePageVideo.
	store := openTestDouyinCredStore(t, true)
	noteBody := `{
		"status_code": 0,
		"aweme_detail": {
			"aweme_id": "7610000000000000009",
			"aweme_type": 68,
			"desc": "实况与视频页原画测试",
			"author": {"uid": "1001", "sec_uid": "MS4wLjABAAAA_SYNTH_ORIG_NOTE01", "nickname": "作者"},
			"images": [
				{
					"uri": "tos-cn-i-synth/lp_still",
					"width": 3024,
					"height": 4032,
					"live_photo_type": 1,
					"clip_type": 5,
					"url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/lp_still.jpeg"],
					"video": {
						"width": 1080,
						"height": 1440,
						"duration": 3000,
						"play_addr_h264": {
							"uri": "v0200fg10000liveorig01",
							"width": 1080,
							"height": 1440,
							"url_list": ["https://v26-web.douyinvod.com/synth/lp_motion.mp4"]
						}
					}
				},
				{
					"uri": "tos-cn-i-synth/vid_cover",
					"live_photo_type": 0,
					"clip_type": 4,
					"video": {
						"width": 1080,
						"height": 1920,
						"duration": 8000,
						"origin_cover": {
							"url_list": ["https://p3-pc-sign.douyinpic.com/tos-cn-i-synth/vid_cover.jpeg"]
						},
						"bit_rate": [{
							"gear_name": "normal_1080_0",
							"bit_rate": 2500000,
							"FPS": 30,
							"play_addr": {
								"uri": "v0200fg10000notevid02",
								"width": 1080,
								"height": 1920,
								"url_list": ["https://v26-web.douyinvod.com/synth/note_vid.mp4"]
							}
						}]
					}
				}
			]
		}
	}`
	client := NewClient(ClientOptions{
		CredStore:   store,
		MinInterval: -1,
		Entropy:     newDeterministicEntropy(0x51),
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(http.StatusOK, noteBody, nil), nil
		}),
	})
	work, err := client.GetWorkDetail(context.Background(), "7610000000000000009", StreamSelectOptions{})
	if err != nil {
		t.Fatalf("GetWorkDetail: %v", err)
	}
	if len(work.Pages) != 2 {
		t.Fatalf("len(Pages) = %d, want 2", len(work.Pages))
	}
	if len(work.Pages[0].OriginalURLs) != 1 || !strings.Contains(work.Pages[0].OriginalURLs[0], "video_id=v0200fg10000liveorig01") {
		t.Fatalf("expected OriginalURLs on LivePhoto page, got %v", work.Pages[0].OriginalURLs)
	}
	if work.Pages[0].Width != 3024 || work.Pages[0].Height != 4032 || work.Pages[0].VideoStream.Width != 1080 || work.Pages[0].VideoStream.Height != 1440 {
		t.Fatalf("LivePhoto still vs motion dims conflated: page=%dx%d stream=%+v", work.Pages[0].Width, work.Pages[0].Height, work.Pages[0].VideoStream)
	}
	if len(work.Pages[1].OriginalURLs) != 1 || !strings.Contains(work.Pages[1].OriginalURLs[0], "video_id=v0200fg10000notevid02") {
		t.Fatalf("expected OriginalURLs on NotePageVideo, got %v", work.Pages[1].OriginalURLs)
	}
	if work.Pages[1].Width != 0 || work.Pages[1].Height != 0 || work.Pages[1].VideoStream.Width != 1080 || work.Pages[1].VideoStream.Height != 1920 {
		t.Fatalf("NotePageVideo cover dims must stay 0x0 when derived from video.origin_cover: page=%dx%d stream=%+v", work.Pages[1].Width, work.Pages[1].Height, work.Pages[1].VideoStream)
	}
	plan, err := NewAdapter(client).PlanDownload(context.Background(), "7610000000000000009", 1)
	if err != nil || len(plan.Images) != 2 {
		t.Fatalf("Adapter.PlanDownload: err=%v images=%+v", err, plan.Images)
	}
	if plan.Images[0].Width != 3024 || plan.Images[0].Height != 4032 || plan.Images[0].VideoWidth != 1080 || plan.Images[0].VideoHeight != 1440 {
		t.Fatalf("Adapter MediaImageAsset LivePhoto dims conflated: %+v", plan.Images[0])
	}
	if plan.Images[1].Width != 0 || plan.Images[1].Height != 0 || plan.Images[1].VideoWidth != 1080 || plan.Images[1].VideoHeight != 1920 {
		t.Fatalf("Adapter MediaImageAsset NotePageVideo dims conflated: %+v", plan.Images[1])
	}
}

func TestDouyinLivePullDatasNon5KeysAndHLSOnlyOriginDowngradeHint(t *testing.T) {
	t.Parallel()
	mediaSpec := site.DouyinLiveTransport("", false)

	// 1. pull_datas fallback + options.qualities ranking non-5 sdk_keys (or4, origin_60, uhd_60).
	pullDatasJSON := `{
		"live_core_sdk_data": {"pull_data": {"stream_data": ""}},
		"pull_datas": {
			"1": {
				"options": {
					"qualities": [
						{"name": "蓝光60帧", "sdk_key": "uhd_60", "level": 4, "v_bit_rate": 6000},
						{"name": "原画", "sdk_key": "origin", "level": 5, "v_bit_rate": 8000},
						{"name": "原画4K", "sdk_key": "or4", "level": 6, "v_bit_rate": 12000}
					]
				},
				"stream_data": "{\"data\":{\"uhd_60\":{\"main\":{\"flv\":\"https://pull-flv-f1.douyincdn.com/stage/uhd60.flv\"}},\"origin\":{\"main\":{\"flv\":\"https://pull-flv-f1.douyincdn.com/stage/origin.flv\"}},\"or4\":{\"main\":{\"flv\":\"https://pull-flv-f1.douyincdn.com/stage/or4.flv\",\"sdk_params\":\"{\\\"VCodec\\\":\\\"h265\\\"}\"}}}}"
			}
		}
	}`
	var stream1 rawLiveStreamURL
	if err := json.Unmarshal([]byte(pullDatasJSON), &stream1); err != nil {
		t.Fatalf("unmarshal stream1: %v", err)
	}
	plan1, err := selectFLVFromStreamURL(&stream1, []string{"avc", "hevc"}, mediaSpec, false)
	if err != nil {
		t.Fatalf("selectFLVFromStreamURL(pull_datas): %v", err)
	}
	if len(plan1.URLs) == 0 || !strings.HasSuffix(plan1.URLs[0], "/or4.flv") || plan1.QualityName != "原画4K" || plan1.BitrateBps != 12_000_000 {
		t.Fatalf("expected or4 from pull_datas with level=6 & 12Mbps, got %+v", plan1)
	}
	if plan1.DowngradeHint != "" {
		t.Fatalf("unexpected DowngradeHint when highest tier has FLV: %q", plan1.DowngradeHint)
	}

	// 2. origin is HLS-only while uhd has FLV -> selects uhd FLV and surfaces explicit DowngradeHint!
	hlsOnlyOriginJSON := `{
		"live_core_sdk_data": {
			"pull_data": {
				"options": {
					"qualities": [
						{"name": "原画", "sdk_key": "origin", "level": 5, "v_bit_rate": 8000},
						{"name": "蓝光", "sdk_key": "uhd", "level": 4, "v_bit_rate": 4000}
					]
				},
				"stream_data": "{\"data\":{\"origin\":{\"main\":{\"flv\":\"\",\"hls\":\"https://pull-hls-f1.douyincdn.com/stage/origin.m3u8\"}},\"uhd\":{\"main\":{\"flv\":\"https://pull-flv-f1.douyincdn.com/stage/uhd.flv\",\"sdk_params\":\"{\\\"VCodec\\\":\\\"h264\\\"}\"}}}}"
			}
		}
	}`
	var stream2 rawLiveStreamURL
	if err := json.Unmarshal([]byte(hlsOnlyOriginJSON), &stream2); err != nil {
		t.Fatalf("unmarshal stream2: %v", err)
	}
	plan2, err := selectFLVFromStreamURL(&stream2, []string{"avc"}, mediaSpec, false)
	if err != nil {
		t.Fatalf("selectFLVFromStreamURL(hls-only origin): %v", err)
	}
	if plan2.Quality != 400 || !strings.HasSuffix(plan2.URLs[0], "/uhd.flv") {
		t.Fatalf("expected uhd FLV fallback, got %+v", plan2)
	}
	if plan2.DowngradeHint == "" || !strings.Contains(plan2.DowngradeHint, "HLS") || !strings.Contains(plan2.DowngradeHint, "原画") {
		t.Fatalf("expected explicit DowngradeHint mentioning 原画 and HLS, got %q", plan2.DowngradeHint)
	}

	// 3. options.qualities assigns origin level < 5 (e.g. level=4) WITH a valid origin FLV
	//    AND legacy hls_pull_url_map["ORIGIN"] is also populated -> must NOT emit a false DowngradeHint!
	originLevel4WithHLSMapJSON := `{
		"live_core_sdk_data": {
			"pull_data": {
				"options": {
					"qualities": [
						{"name": "原画", "sdk_key": "origin", "level": 4, "v_bit_rate": 6000},
						{"name": "蓝光", "sdk_key": "uhd", "level": 3, "v_bit_rate": 3500}
					]
				},
				"stream_data": "{\"data\":{\"origin\":{\"main\":{\"flv\":\"https://pull-flv-f1.douyincdn.com/stage/origin_l4.flv\",\"hls\":\"https://pull-hls-f1.douyincdn.com/stage/origin_l4.m3u8\"}},\"uhd\":{\"main\":{\"flv\":\"https://pull-flv-f1.douyincdn.com/stage/uhd_l3.flv\"}}}}"
			}
		},
		"hls_pull_url_map": {
			"ORIGIN": "https://pull-hls-f1.douyincdn.com/stage/origin_l4.m3u8",
			"FULL_HD1": "https://pull-hls-f1.douyincdn.com/stage/uhd_l3.m3u8"
		}
	}`
	var stream3 rawLiveStreamURL
	if err := json.Unmarshal([]byte(originLevel4WithHLSMapJSON), &stream3); err != nil {
		t.Fatalf("unmarshal stream3: %v", err)
	}
	plan3, err := selectFLVFromStreamURL(&stream3, []string{"avc"}, mediaSpec, false)
	if err != nil {
		t.Fatalf("selectFLVFromStreamURL(origin level=4 + hls_pull_url_map): %v", err)
	}
	if len(plan3.URLs) == 0 || !strings.HasSuffix(plan3.URLs[0], "/origin_l4.flv") {
		t.Fatalf("expected origin_l4.flv selected, got %+v", plan3)
	}
	if plan3.DowngradeHint != "" {
		t.Fatalf("expected NO DowngradeHint when origin FLV is already selected, got %q", plan3.DowngradeHint)
	}

	// 4. Higher non-5 tier (origin_60, level=6) is HLS-only while origin (level=5) has FLV ->
	//    still surfaces DowngradeHint (not suppressed by origin's legacyKey="ORIGIN"!).
	origin60HLSOnlyJSON := `{
		"live_core_sdk_data": {
			"pull_data": {
				"options": {
					"qualities": [
						{"name": "原画60帧", "sdk_key": "origin_60", "level": 6, "v_bit_rate": 10000},
						{"name": "原画", "sdk_key": "origin", "level": 5, "v_bit_rate": 6000}
					]
				},
				"stream_data": "{\"data\":{\"origin_60\":{\"main\":{\"flv\":\"\",\"hls\":\"https://pull-hls-f1.douyincdn.com/stage/origin60.m3u8\"}},\"origin\":{\"main\":{\"flv\":\"https://pull-flv-f1.douyincdn.com/stage/origin.flv\"}}}}"
			}
		}
	}`
	var stream4 rawLiveStreamURL
	if err := json.Unmarshal([]byte(origin60HLSOnlyJSON), &stream4); err != nil {
		t.Fatalf("unmarshal stream4: %v", err)
	}
	plan4, err := selectFLVFromStreamURL(&stream4, []string{"avc"}, mediaSpec, false)
	if err != nil {
		t.Fatalf("selectFLVFromStreamURL(origin_60 hls-only): %v", err)
	}
	if len(plan4.URLs) == 0 || !strings.HasSuffix(plan4.URLs[0], "/origin.flv") {
		t.Fatalf("expected origin.flv fallback, got %+v", plan4)
	}
	if plan4.DowngradeHint == "" || !strings.Contains(plan4.DowngradeHint, "原画60帧") {
		t.Fatalf("expected DowngradeHint mentioning 原画60帧, got %q", plan4.DowngradeHint)
	}
}

func TestDouyinSelectFLVMergesMatchingTierBackupURLs(t *testing.T) {
	t.Parallel()
	mediaSpec := site.DouyinLiveTransport("Mozilla/5.0 Test", false)

	// stream_data yields origin main on edge-f11; pull_datas yields matching origin edge-l1 (plus a duplicate of f11
	// and an explicit HEVC variant that must NOT merge into AVC origin); flv_pull_url yields matching ORIGIN on edge-f26
	// (http -> upgraded https) and lower FULL_HD1 tier that must NOT merge into origin.
	mergedJSON := `{
		"live_core_sdk_data": {
			"pull_data": {
				"options": {
					"qualities": [
						{"name": "原画", "sdk_key": "origin", "level": 5, "v_bit_rate": 8000},
						{"name": "蓝光", "sdk_key": "uhd", "level": 4, "v_bit_rate": 4000}
					]
				},
				"stream_data": "{\"data\":{\"origin\":{\"main\":{\"flv\":\"https://pull-flv-f11.douyincdn.com/stage/stream-1.flv\",\"sdk_params\":\"{\\\"VCodec\\\":\\\"h264\\\"}\"}},\"uhd\":{\"main\":{\"flv\":\"https://pull-flv-f11.douyincdn.com/stage/stream-uhd.flv\",\"sdk_params\":\"{\\\"VCodec\\\":\\\"h264\\\"}\"}}}}"
			}
		},
		"pull_datas": {
			"1": {
				"stream_data": "{\"data\":{\"origin\":{\"main\":{\"flv\":\"http://pull-flv-f11.douyincdn.com/stage/stream-1.flv\"},\"backup\":{\"flv\":\"https://pull-flv-l1.douyincdn.com/stage/stream-1.flv\",\"sdk_params\":\"{\\\"VCodec\\\":\\\"h264\\\"}\"}}}}"
			},
			"2": {
				"stream_data": "{\"data\":{\"origin\":{\"main\":{\"flv\":\"https://pull-flv-l2.douyincdn.com/stage/stream-h265.flv\",\"sdk_params\":\"{\\\"VCodec\\\":\\\"h265\\\"}\"}}}}"
			}
		},
		"flv_pull_url": {
			"ORIGIN": "http://pull-flv-f26.douyincdn.com/stage/stream-1.flv",
			"FULL_HD1": "https://pull-flv-f26.douyincdn.com/stage/stream-uhd.flv"
		}
	}`
	var stream rawLiveStreamURL
	if err := json.Unmarshal([]byte(mergedJSON), &stream); err != nil {
		t.Fatalf("unmarshal mergedJSON: %v", err)
	}
	plan, err := selectFLVFromStreamURL(&stream, []string{"avc", "hevc"}, mediaSpec, false)
	if err != nil {
		t.Fatalf("selectFLVFromStreamURL: %v", err)
	}
	wantURLs := []string{
		"https://pull-flv-f11.douyincdn.com/stage/stream-1.flv",
		"https://pull-flv-l1.douyincdn.com/stage/stream-1.flv",
		"https://pull-flv-f26.douyincdn.com/stage/stream-1.flv",
	}
	if len(plan.URLs) != len(wantURLs) {
		t.Fatalf("plan.URLs = %v (len=%d), want %v (len=%d)", plan.URLs, len(plan.URLs), wantURLs, len(wantURLs))
	}
	for i := range wantURLs {
		if plan.URLs[i] != wantURLs[i] {
			t.Fatalf("plan.URLs[%d] = %q, want %q (all=%v)", i, plan.URLs[i], wantURLs[i], plan.URLs)
		}
	}

	// Duplicate http:// URL in flv_pull_url matching https:// main must deduplicate to 1 URL.
	dupJSON := `{
		"live_core_sdk_data": {
			"pull_data": {
				"stream_data": "{\"data\":{\"origin\":{\"main\":{\"flv\":\"https://pull-flv-f11.douyincdn.com/stage/same.flv\"}}}}"
			}
		},
		"flv_pull_url": {
			"ORIGIN": "http://pull-flv-f11.douyincdn.com/stage/same.flv"
		}
	}`
	var dupStream rawLiveStreamURL
	if err := json.Unmarshal([]byte(dupJSON), &dupStream); err != nil {
		t.Fatalf("unmarshal dupJSON: %v", err)
	}
	dupPlan, err := selectFLVFromStreamURL(&dupStream, []string{"avc"}, mediaSpec, false)
	if err != nil {
		t.Fatalf("selectFLVFromStreamURL(dup): %v", err)
	}
	if len(dupPlan.URLs) != 1 || dupPlan.URLs[0] != "https://pull-flv-f11.douyincdn.com/stage/same.flv" {
		t.Fatalf("expected deduplicated single URL, got %v", dupPlan.URLs)
	}
}

func TestDouyinAudioExtraURIFallbackAndFormatRanking(t *testing.T) {
	t.Parallel()
	// 1. music.extra original_song_url / original_sound_url fallback & format ranking (.flac > .m4a > .mp3).
	nodeExtra := &rawMusicNode{
		IDStr: "7610000000000000081",
		Title: "扩展原声配乐",
		PlayURL: &rawURLContainer{
			URLList: []string{},
		},
		Extra: `{"original_song_url":"http://sf3-cdn-tos.douyinstatic.com/obj/ies-music/extra_track.mp3","original_sound_url":"https://sf3-cdn-tos.douyinstatic.com/obj/ies-music/extra_track.flac"}`,
	}
	gotExtra := parseMusicNode(nodeExtra, false)
	if gotExtra == nil || len(gotExtra.PlayURLs) != 2 {
		t.Fatalf("unexpected music.extra parse: %+v", gotExtra)
	}
	if !strings.HasSuffix(gotExtra.PlayURLs[0], ".flac") || !strings.HasPrefix(gotExtra.PlayURLs[1], "https://") || !strings.HasSuffix(gotExtra.PlayURLs[1], ".mp3") {
		t.Fatalf("expected .flac ranked before upgraded https .mp3, got %v", gotExtra.PlayURLs)
	}

	// 2. Direct HTTP play_url.uri fallback when url_list is empty.
	nodeURI := &rawMusicNode{
		IDStr: "7610000000000000082",
		Title: "URI直链配乐",
		PlayURL: &rawURLContainer{
			URI:     "http://sf3-cdn-tos.douyinstatic.com/obj/ies-music/uri_direct.m4a",
			URLList: nil,
		},
	}
	gotURI := parseMusicNode(nodeURI, false)
	if gotURI == nil || len(gotURI.PlayURLs) != 1 || gotURI.PlayURLs[0] != "https://sf3-cdn-tos.douyinstatic.com/obj/ies-music/uri_direct.m4a" {
		t.Fatalf("expected direct HTTP play_url.uri fallback, got %+v", gotURI)
	}

	// 3. play_url.url_list ranks .wav/.flac > .m4a/.aac > .mp3.
	nodeRank := &rawMusicNode{
		IDStr: "7610000000000000083",
		Title: "多格式排序配乐",
		PlayURL: &rawURLContainer{
			URLList: []string{
				"https://sf3-cdn-tos.douyinstatic.com/obj/ies-music/track.mp3",
				"https://sf3-cdn-tos.douyinstatic.com/obj/ies-music/track.m4a",
				"https://sf3-cdn-tos.douyinstatic.com/obj/ies-music/track.wav",
			},
		},
	}
	gotRank := parseMusicNode(nodeRank, false)
	if gotRank == nil || len(gotRank.PlayURLs) != 3 ||
		!strings.HasSuffix(gotRank.PlayURLs[0], ".wav") ||
		!strings.HasSuffix(gotRank.PlayURLs[1], ".m4a") ||
		!strings.HasSuffix(gotRank.PlayURLs[2], ".mp3") {
		t.Fatalf("unexpected audio format ranking: %+v", gotRank)
	}
}

func TestDouyinDimensionlessBitRateNeverInheritsTopLevelDims(t *testing.T) {
	t.Parallel()
	// Regression: when a lower bit_rate[] entry (e.g. normal_720_0 AVC) omits
	// play_addr.width/height, it must NOT inherit top-level v.Width/v.Height (1080x1920)
	// and beat a real 1080P HEVC stream under PreferredCodec="avc".
	node := &rawVideoNode{
		Width:  1080,
		Height: 1920,
		BitRate: []rawBitRateEntry{
			{
				GearName:    "normal_720_0",
				QualityType: 10,
				BitRate:     3500000,
				IsBytevc1:   0,
				FPS:         30,
				PlayAddr: &rawURLContainer{
					URI:      "v_synth_dimless_720",
					Width:    0,
					Height:   0,
					DataSize: json.Number("6000000"),
					URLList:  []string{"https://v26-web.douyinvod.com/synth/normal_720_dimless.mp4"},
				},
			},
			{
				GearName:    "adapt_lowest_1080_1",
				QualityType: 2,
				BitRate:     2200000,
				IsBytevc1:   1,
				FPS:         30,
				PlayAddr: &rawURLContainer{
					URI:      "v_synth_real_1080_hevc",
					Width:    1080,
					Height:   1920,
					DataSize: json.Number("4200000"),
					URLList:  []string{"https://v26-web.douyinvod.com/synth/real_1080_hevc.mp4"},
				},
			},
		},
	}

	streams := collectVODStreams(node, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if len(streams) != 2 {
		t.Fatalf("len(streams) = %d, want 2", len(streams))
	}
	if streams[0].GearName != "adapt_lowest_1080_1" || streams[0].Tier != 1080 || streams[0].Codec != "hevc" || streams[0].Width != 1080 || streams[0].Height != 1920 {
		t.Fatalf("expected real 1080P HEVC ranked first, got %+v", streams[0])
	}
	if streams[1].GearName != "normal_720_0" || streams[1].Tier != 720 || streams[1].QualityLabel != "720P" || streams[1].Width != 0 || streams[1].Height != 0 {
		t.Fatalf("expected dimensionless normal_720_0 to keep 0x0 and classify as 720P, got %+v", streams[1])
	}

	// Partial dimension (only width or only height) must also avoid inheriting v.Width/v.Height.
	node540 := &rawVideoNode{
		Width:  720,
		Height: 1280,
		BitRate: []rawBitRateEntry{
			{
				GearName:    "normal_540_0",
				QualityType: 20,
				BitRate:     1200000,
				PlayAddr: &rawURLContainer{
					Width:   0,
					Height:  1280,
					URLList: []string{"https://v26-web.douyinvod.com/synth/normal_540_partial.mp4"},
				},
			},
		},
	}
	best540, err := SelectStreamFromVideoNode(node540, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if err != nil {
		t.Fatalf("SelectStreamFromVideoNode(540): %v", err)
	}
	if best540.Tier != 540 || best540.QualityLabel != "540P" || best540.Width != 0 || best540.Height != 0 {
		t.Fatalf("expected normal_540_0 classified as 540P with 0x0 dims, got %+v", best540)
	}

	// gear_name resolution hint takes precedence over conflicting quality_type when dims are 0x0.
	if tier, label := classifyResolutionTier(0, 0, "normal_720_0", 2); tier != 720 || label != "720P" {
		t.Fatalf("classifyResolutionTier(0,0,normal_720_0,2) = (%d,%q), want (720,720P)", tier, label)
	}
	if tier, label := classifyResolutionTier(0, 0, "normal_1080_0", 10); tier != 1080 || label != "1080P" {
		t.Fatalf("classifyResolutionTier(0,0,normal_1080_0,10) = (%d,%q), want (1080,1080P)", tier, label)
	}
}

func TestDouyinSameTierExactPixelRankingBeforeCodec(t *testing.T) {
	t.Parallel()
	// 1. 960x1706 AVC (Tier=1080) must NEVER beat 1080x1920 HEVC (Tier=1080).
	v960vs1080 := &rawVideoNode{
		BitRate: []rawBitRateEntry{
			{
				GearName: "normal_1080_0", BitRate: 4200000, IsBytevc1: 0, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 960, Height: 1706, DataSize: json.Number("7000000"), URLList: []string{"https://v26-web.douyinvod.com/synth/960_avc.mp4"}},
			},
			{
				GearName: "adapt_lowest_1080_1", BitRate: 2800000, IsBytevc1: 1, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, DataSize: json.Number("5000000"), URLList: []string{"https://v26-web.douyinvod.com/synth/1080_hevc.mp4"}},
			},
		},
	}
	best1080, err := SelectStreamFromVideoNode(v960vs1080, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if err != nil || best1080.Width != 1080 || best1080.Height != 1920 || best1080.Codec != "hevc" {
		t.Fatalf("expected 1080x1920 HEVC to beat 960x1706 AVC within Tier=1080, got %+v err=%v", best1080, err)
	}

	// 2. 1080x1920 AVC (Tier=1080) must NEVER beat 1320x2346 HEVC (Tier=1080).
	v1080vs1320 := &rawVideoNode{
		BitRate: []rawBitRateEntry{
			{
				GearName: "normal_1080_0", BitRate: 4000000, IsBytevc1: 0, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, URLList: []string{"https://v26-web.douyinvod.com/synth/1080_avc.mp4"}},
			},
			{
				GearName: "adapt_1320_1", BitRate: 3000000, IsBytevc1: 1, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1320, Height: 2346, URLList: []string{"https://v26-web.douyinvod.com/synth/1320_hevc.mp4"}},
			},
		},
	}
	best1320, err := SelectStreamFromVideoNode(v1080vs1320, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if err != nil || best1320.Width != 1320 || best1320.Height != 2346 || best1320.Codec != "hevc" {
		t.Fatalf("expected 1320x2346 HEVC to beat 1080x1920 AVC within Tier=1080, got %+v err=%v", best1320, err)
	}

	// 3. Equal exact pixels STILL prefer PreferredCodec="avc" (DEC-043).
	vEqualPixels := &rawVideoNode{
		BitRate: []rawBitRateEntry{
			{
				GearName: "adapt_1080_hevc", BitRate: 3500000, IsBytevc1: 1, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, URLList: []string{"https://v26-web.douyinvod.com/synth/eq_hevc.mp4"}},
			},
			{
				GearName: "normal_1080_avc", BitRate: 3000000, IsBytevc1: 0, FPS: 30,
				PlayAddr: &rawURLContainer{Width: 1080, Height: 1920, URLList: []string{"https://v26-web.douyinvod.com/synth/eq_avc.mp4"}},
			},
		},
	}
	bestEq, err := SelectStreamFromVideoNode(vEqualPixels, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if err != nil || bestEq.Codec != "avc" {
		t.Fatalf("expected equal-pixel AVC to remain preferred under DEC-043, got %+v err=%v", bestEq, err)
	}

	// 4. Verify strict weak ordering across mixed dimensioned & dimensionless same-tier streams.
	samples := []SelectedVODStream{
		{Tier: 1080, Width: 1080, Height: 1920, Codec: "hevc", FPS: 30, BitRate: 2500000},
		{Tier: 1080, Width: 960, Height: 1706, Codec: "avc", FPS: 30, BitRate: 3000000},
		{Tier: 1080, Width: 0, Height: 0, Codec: "avc", FPS: 30, BitRate: 4000000},
	}
	for i := range samples {
		if CompareVODStreamRank(samples[i], samples[i], "avc", false) {
			t.Fatalf("CompareVODStreamRank not irreflexive for index %d", i)
		}
		for j := range samples {
			if CompareVODStreamRank(samples[i], samples[j], "avc", false) && CompareVODStreamRank(samples[j], samples[i], "avc", false) {
				t.Fatalf("CompareVODStreamRank not asymmetric for (%d,%d)", i, j)
			}
			for k := range samples {
				if CompareVODStreamRank(samples[i], samples[j], "avc", false) &&
					CompareVODStreamRank(samples[j], samples[k], "avc", false) &&
					!CompareVODStreamRank(samples[i], samples[k], "avc", false) {
					t.Fatalf("CompareVODStreamRank violated transitivity for (%d,%d,%d)", i, j, k)
				}
			}
		}
	}
}
