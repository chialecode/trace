package weibo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestWeiboVideoMirrorContractOnlySelectedStream(t *testing.T) {
	t.Parallel()
	rawJSON := `{
		"ok": 1,
		"idstr": "5099000000000001",
		"mblogid": "O00009001",
		"text_raw": "多档视频镜像契约测试",
		"user": {"idstr": "1000000001", "screen_name": "合成视频博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:5099000000000001",
			"page_title": "多档演示视频",
			"page_pic": {"url": "https://wx1.sinaimg.cn/orj960/vid_cover_01.jpg"},
			"media_info": {
				"duration": 30,
				"playback_list": [
					{"meta": {"label": "mp4_2k", "quality_index": 1440, "quality_label": "2K"}, "play_info": {"url": "https://f.video.weibocdn.com/top_2k.mp4?Expires=1900000000&ssig=syn2k", "mime": "video/mp4", "protocol": "general", "width": 2560, "height": 1440, "fps": 60, "bitrate": 6000000, "video_codecs": "avc1.640032", "audio_codecs": "mp4a.40.2", "audio_sample_rate": 48000, "audio_channels": 2}},
					{"meta": {"label": "mp4_1080p", "quality_index": 1080, "quality_label": "1080P"}, "play_info": {"url": "https://f.video.weibocdn.com/mid_1080.mp4?Expires=1900000000&ssig=syn1080", "mime": "video/mp4", "protocol": "general", "width": 1920, "height": 1080, "fps": 30, "bitrate": 2800000, "video_codecs": "avc1.640028"}},
					{"meta": {"label": "mp4_720p", "quality_index": 720, "quality_label": "720P"}, "play_info": {"url": "https://f.video.weibocdn.com/low_720.mp4?Expires=1900000000&ssig=syn720", "mime": "video/mp4", "protocol": "general", "width": 1280, "height": 720, "fps": 30, "bitrate": 1200000, "video_codecs": "avc1.64001f"}}
				]
			}
		}
	}`

	client := newFastTestClient(t, "http://127.0.0.1:1", nil)
	post, err := client.ParseRawPostJSON([]byte(rawJSON))
	if err != nil {
		t.Fatalf("ParseRawPostJSON: %v", err)
	}
	if post.Video == nil || post.Video.Selected == nil || len(post.Video.Streams) != 3 {
		t.Fatalf("unexpected video: %+v", post.Video)
	}
	if post.Video.Selected.AudioSampleRate != 48000 || post.Video.Selected.AudioChannels != 2 {
		t.Fatalf("audio metadata not parsed: rate=%d ch=%d", post.Video.Selected.AudioSampleRate, post.Video.Selected.AudioChannels)
	}
	// Video cover carrying /orj960/ must be promoted to /large/.
	if post.Video.CoverURL != "https://wx1.sinaimg.cn/large/vid_cover_01.jpg" {
		t.Fatalf("video cover not promoted from orj960: %q", post.Video.CoverURL)
	}

	adapter := NewAdapter(client)
	plan, err := adapter.PlanDownloadFromPost(post)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost: %v", err)
	}
	if len(plan.VideoURLs) != 1 || !strings.Contains(plan.VideoURLs[0], "top_2k.mp4") {
		t.Fatalf("PlanDownloadFromPost VideoURLs must contain ONLY selected top stream, got %v", plan.VideoURLs)
	}

	// Standalone video planning must likewise exclude lower-resolution streams.
	vr := &VideoPageResult{
		ObjectID:     "1034:5099000000000001",
		Title:        "独立视频",
		CanonicalURL: "https://weibo.com/tv/show/1034:5099000000000001",
		Video:        post.Video,
	}
	standalonePlan, err := adapter.planDownloadFromStandaloneVideo(vr)
	if err != nil {
		t.Fatalf("planDownloadFromStandaloneVideo: %v", err)
	}
	if len(standalonePlan.VideoURLs) != 1 || !strings.Contains(standalonePlan.VideoURLs[0], "top_2k.mp4") {
		t.Fatalf("standalone VideoURLs must contain ONLY selected top stream, got %v", standalonePlan.VideoURLs)
	}
}

func TestWeiboVideoRankingHDRFPSUltrawideAndComponentStreams(t *testing.T) {
	t.Parallel()
	client := newFastTestClient(t, "http://127.0.0.1:1", nil)

	// 1. Within same resolution/quality_index: HDR > SDR, and 60fps HEVC > 30fps AVC even when prefCodec="avc".
	hdrFPSJSON := `{
		"ok": 1,
		"idstr": "5099000000000002",
		"mblogid": "O00009002",
		"text_raw": "HDR与帧率排序测试",
		"user": {"idstr": "1000000001", "screen_name": "合成视频博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:5099000000000002",
			"media_info": {
				"duration": 20,
				"playback_list": [
					{"meta": {"label": "mp4_1080p_avc30", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/avc30.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 30, "bitrate": 4000000, "video_codecs": "avc1.640028", "extension": {"transcode_info": {"origin_video_dr": "SDR"}}}},
					{"meta": {"label": "hevc_1080p_60", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/hevc60.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 60, "bitrate": 3200000, "video_codecs": "hev1.1.6.L120", "extension": {"transcode_info": {"origin_video_dr": "SDR"}}}},
					{"meta": {"label": "hevc_1080p_hdr", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/hdr30.mp4", "mime": "video/mp4", "width": 1920, "height": 1080, "fps": 30, "bitrate": 3000000, "video_codecs": "hev1.2.4.L120", "extension": {"transcode_info": {"origin_video_dr": "HDR"}}}}
				]
			}
		}
	}`
	pHDR, err := client.ParseRawPostJSON([]byte(hdrFPSJSON), PostOptions{StreamOptions: StreamSelectOptions{PreferredCodec: "avc"}})
	if err != nil || pHDR.Video == nil || pHDR.Video.Selected == nil {
		t.Fatalf("ParseRawPostJSON(hdr): err=%v video=%+v", err, pHDR)
	}
	if pHDR.Video.Selected.Label != "hevc_1080p_hdr" {
		t.Fatalf("expected HDR stream to win over SDR, got %+v", pHDR.Video.Selected)
	}
	if len(pHDR.Video.Streams) != 3 || pHDR.Video.Streams[1].Label != "hevc_1080p_60" || pHDR.Video.Streams[2].Label != "mp4_1080p_avc30" {
		t.Fatalf("expected order [hdr, hevc60, avc30], got %+v", pHDR.Video.Streams)
	}

	// 2. Ultrawide cinema resolution tier bucketing (1920x816 -> 1080, 3840x1600 -> 2160, 2560x1080 -> 1440, 1080x2400 -> 1080).
	if got := normalizeResolutionTier(1920, 816, 0, "", ""); got != 1080 {
		t.Fatalf("normalizeResolutionTier(1920x816) = %d, want 1080", got)
	}
	if got := normalizeResolutionTier(3840, 1600, 0, "", ""); got != 2160 {
		t.Fatalf("normalizeResolutionTier(3840x1600) = %d, want 2160", got)
	}
	if got := normalizeResolutionTier(2560, 1080, 0, "", ""); got != 1440 {
		t.Fatalf("normalizeResolutionTier(2560x1080) = %d, want 1440", got)
	}
	if got := normalizeResolutionTier(1080, 2400, 0, "", ""); got != 1080 {
		t.Fatalf("normalizeResolutionTier(1080x2400) = %d, want 1080", got)
	}

	// 3. parseComponentVideoStreams: 2K60 beats 2K, 1080P60 beats 1080P, URL query ?label/?template parsed, 蓝光/原画 -> 1080.
	compStreams := parseComponentVideoStreams(map[string]string{
		"超清 2K":    "//f.video.weibocdn.com/comp_2k30.mp4?label=mp4_2k&template=2560x1440.25.0",
		"超清 2K60":  "//f.video.weibocdn.com/comp_2k60.mp4?label=hevc_2k_60fps&template=2560x1440.25.0",
		"高清 1080P": "//f.video.weibocdn.com/comp_1080.mp4",
		"蓝光":       "//f.video.weibocdn.com/comp_bluray.mp4",
	}, "", "", 25, StreamSelectOptions{PreferredCodec: "avc"}, false)
	if len(compStreams) != 4 {
		t.Fatalf("len(compStreams) = %d, want 4", len(compStreams))
	}
	if compStreams[0].Label != "超清 2K60" || compStreams[0].ShortEdge != 1440 || compStreams[0].FPS != 60 || compStreams[0].Codec != "hevc" || compStreams[0].Width != 2560 || compStreams[0].Height != 1440 {
		t.Fatalf("expected 超清 2K60 (HEVC 60fps 2560x1440) first, got %+v", compStreams[0])
	}
	if compStreams[1].Label != "超清 2K" {
		t.Fatalf("expected 超清 2K second, got %+v", compStreams[1])
	}
	for _, s := range compStreams {
		if s.Label == "蓝光" && s.ShortEdge != 1080 {
			t.Fatalf("expected 蓝光 tier 1080, got %+v", s)
		}
	}

	// 4. Legacy fallback merges mp4_1080p_mp4, mi.URLs, page_info.urls, and video_details instead of short-circuiting on stream_url.
	legacyMergeJSON := `{
		"ok": 1,
		"idstr": "5099000000000003",
		"mblogid": "O00009003",
		"text_raw": "遗留回退合并测试",
		"user": {"idstr": "1000000001", "screen_name": "合成视频博主"},
		"page_info": {
			"type": "11",
			"urls": {
				"超清 2K60": "https://f.video.weibocdn.com/page_2k60.mp4?template=2560x1440.25.0"
			},
			"media_info": {
				"duration": 18,
				"stream_url": "https://f.us.sinaimg.cn/legacy_480.mp4?label=mp4_sd",
				"mp4_1080p_mp4": "https://f.us.sinaimg.cn/legacy_1080.mp4?template=1920x1080.25.0",
				"video_details": [
					{"label": "mp4_4k", "url": "https://f.video.weibocdn.com/details_4k.mp4", "width": 3840, "height": 2160, "fps": 30, "bitrate": 9000000}
				]
			}
		}
	}`
	pLegacy, err := client.ParseRawPostJSON([]byte(legacyMergeJSON))
	if err != nil || pLegacy.Video == nil || pLegacy.Video.Selected == nil {
		t.Fatalf("ParseRawPostJSON(legacy merge): err=%v video=%+v", err, pLegacy)
	}
	if pLegacy.Video.Selected.ShortEdge != 2160 || !strings.Contains(pLegacy.Video.Selected.URL, "details_4k.mp4") {
		t.Fatalf("expected 4K from video_details over low-res stream_url, got %+v", pLegacy.Video.Selected)
	}
	if len(pLegacy.Video.Streams) != 4 {
		t.Fatalf("expected all 4 merged legacy streams, got %d: %+v", len(pLegacy.Video.Streams), pLegacy.Video.Streams)
	}
}

func TestWeiboGetVideoKeepsRicherComponentAndGetPostFallback(t *testing.T) {
	t.Parallel()
	var compHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/api/component":
			compHits.Add(1)
			_, _ = w.Write([]byte(`{
				"code": "100000",
				"data": {
					"Component_Play_Playinfo": {
						"mid": "5099000000000010",
						"title": "独立组件高清视频",
						"author": "合成博主",
						"author_id": "1000000001",
						"cover_image": "//wx1.sinaimg.cn/orj960/comp_cover.jpg",
						"duration": 22,
						"urls": {
							"超清 2K60": "//f.video.weibocdn.com/comp_2k60.mp4?template=2560x1440.25.0",
							"高清 1080P": "//f.video.weibocdn.com/comp_1080.mp4?template=1920x1080.25.0"
						}
					}
				}
			}`))
		case "/ajax/statuses/show":
			// Host post only has a 720p legacy fallback stream (empty playback_list).
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"idstr": "5099000000000010",
				"mblogid": "O00009010",
				"text_raw": "宿主低清遗留视频",
				"user": {"idstr": "1000000001", "screen_name": "合成博主"},
				"page_info": {
					"object_type": "video",
					"object_id": "1034:5099000000000010",
					"page_pic": {"url": "https://wx1.sinaimg.cn/large/host_cover.jpg"},
					"media_info": {
						"duration": 22,
						"mp4_720p_mp4": "https://f.us.sinaimg.cn/host_720.mp4?template=1280x720.25.0"
					}
				}
			}`))
		}
	}))
	defer srv.Close()

	client := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTH_COMP_TEST"))

	// 1. GetVideo: component has 2K60 while hostPost has 720p legacy -> MUST keep 2K60 and never recurse!
	vr, err := client.GetVideo(context.Background(), "1034:5099000000000010")
	if err != nil {
		t.Fatalf("GetVideo: %v", err)
	}
	if compHits.Load() != 1 {
		t.Fatalf("GetVideo component calls = %d, want 1 (no recursion)", compHits.Load())
	}
	if vr.HostPost == nil || vr.HostPost.Video == nil || vr.HostPost.Video.Selected == nil ||
		vr.HostPost.Video.Selected.ShortEdge != 1440 || vr.HostPost.Video.Selected.FPS != 60 {
		t.Fatalf("GetVideo did not preserve richer 2K60 component stream on HostPost: %+v", vr.HostPost)
	}
	if vr.Video == nil || vr.Video.CoverURL != "https://wx1.sinaimg.cn/large/comp_cover.jpg" {
		t.Fatalf("GetVideo did not promote cover_image from /orj960/ to /large/: %+v", vr.Video)
	}

	// 2. GetPost: statuses/show returns LegacyFallback 720p with 1034: oid -> bounded 1-shot /tv/api/component upgrades to 2K60!
	compHits.Store(0)
	post, err := client.GetPost(context.Background(), "5099000000000010")
	if err != nil {
		t.Fatalf("GetPost: %v", err)
	}
	if compHits.Load() != 1 {
		t.Fatalf("GetPost component fallback calls = %d, want 1", compHits.Load())
	}
	if post.Video == nil || post.Video.Selected == nil || post.Video.Selected.ShortEdge != 1440 || post.Video.Selected.FPS != 60 {
		t.Fatalf("GetPost did not upgrade LegacyFallback video via /tv/api/component: %+v", post.Video)
	}
}

func TestWeiboStaticImageWOriginalAreaZeroCardCoversInlinePicsLivePhotosAndGIFs(t *testing.T) {
	t.Parallel()
	client := newFastTestClient(t, "http://127.0.0.1:1", nil)

	// 1. WOriginal > BMiddle; dim-less /orj960/ original promotes to mw2000 & excludes /orj960/ from FallbackURLs;
	// dim-less /large/ largest is NOT downgraded by populated /orj960/; livephotos type recognized; GIF excludes non-.gif fallbacks.
	rawJSON := `{
		"ok": 1,
		"idstr": "5099000000000020",
		"mblogid": "O00009020",
		"text_raw": "图片与动图与实况与行内图测试 查看图片 http://t.cn/A6INLPIC",
		"user": {"idstr": "1000000001", "screen_name": "合成图文博主"},
		"pic_ids": ["p_worig", "p_orj960_dimless", "p_large_dimless", "p_lp_plural", "p_gif_mix"],
		"pic_infos": {
			"p_worig": {
				"pic_id": "p_worig",
				"type": "pic",
				"bmiddle": {"url": "https://wx1.sinaimg.cn/bmiddle/p_worig.jpg", "width": 440, "height": 330},
				"woriginal": {"url": "https://wx1.sinaimg.cn/woriginal/p_worig.jpg"}
			},
			"p_orj960_dimless": {
				"pic_id": "p_orj960_dimless",
				"type": "pic",
				"original": {"url": "https://wx1.sinaimg.cn/orj960/p_orj960_dimless.jpg"},
				"mw2000": {"url": "https://wx1.sinaimg.cn/mw2000/p_orj960_dimless.jpg", "width": 2000, "height": 1500}
			},
			"p_large_dimless": {
				"pic_id": "p_large_dimless",
				"type": "pic",
				"largest": {"url": "https://wx1.sinaimg.cn/large/p_large_dimless.jpg"},
				"original": {"url": "https://wx1.sinaimg.cn/orj960/p_large_dimless.jpg", "width": 960, "height": 720}
			},
			"p_lp_plural": {
				"pic_id": "p_lp_plural",
				"type": "livephotos",
				"largest": {"url": "https://wx2.sinaimg.cn/large/p_lp_plural.jpg", "width": 1440, "height": 1920},
				"video": "https://video.weibo.com/media/play?livephoto=syn_plural"
			},
			"p_gif_mix": {
				"pic_id": "p_gif_mix",
				"type": "gif",
				"largest": {"url": "https://wx1.sinaimg.cn/large/p_gif_mix.gif", "width": 600, "height": 400},
				"original": {"url": "https://wx1.sinaimg.cn/large/p_gif_mix_poster.jpg", "width": 600, "height": 400},
				"video": "https://g.us.sinaimg.cn/p_gif_mix.mp4?Expires=1900000000&ssig=syngif"
			}
		},
		"url_struct": [
			{
				"short_url": "http://t.cn/A6INLPIC",
				"url_title": "查看图片",
				"pic_infos": {
					"p_worig": {
						"pic_id": "p_worig",
						"largest": {"url": "https://wx1.sinaimg.cn/large/p_worig.jpg"}
					},
					"p_inline_extra": {
						"pic_id": "p_inline_extra",
						"type": "pic",
						"original": {"url": "https://wx3.sinaimg.cn/orj960/p_inline_extra.jpg", "width": 960, "height": 720}
					}
				}
			}
		]
	}`

	post, err := client.ParseRawPostJSON([]byte(rawJSON))
	if err != nil {
		t.Fatalf("ParseRawPostJSON: %v", err)
	}
	// 5 pic_ids + 1 deduplicated inline pic (p_worig deduped, p_inline_extra appended).
	if len(post.Images) != 6 {
		t.Fatalf("len(Images) = %d, want 6: %+v", len(post.Images), post.Images)
	}
	if !strings.Contains(post.Images[0].URL, "/woriginal/") {
		t.Fatalf("WOriginal must beat BMiddle, got %+v", post.Images[0])
	}
	if !strings.Contains(post.Images[1].URL, "/mw2000/") || post.Images[1].Width != 2000 {
		t.Fatalf("dim-less /orj960/ must promote to mw2000, got %+v", post.Images[1])
	}
	for _, fb := range post.Images[1].FallbackURLs {
		if strings.Contains(fb, "/orj960/") {
			t.Fatalf("/orj960/ must be excluded from full-res FallbackURLs: %v", post.Images[1].FallbackURLs)
		}
	}
	if !strings.Contains(post.Images[2].URL, "/large/") {
		t.Fatalf("dim-less /large/ must NOT downgrade to /orj960/, got %+v", post.Images[2])
	}
	for _, fb := range post.Images[2].FallbackURLs {
		if strings.Contains(fb, "/orj960/") {
			t.Fatalf("/orj960/ must be excluded from dim-less /large/ FallbackURLs: %v", post.Images[2].FallbackURLs)
		}
	}
	if post.Images[3].Kind != MediaKindLivePhoto || !post.Images[3].NeedsLivePhotoHop || post.Images[3].MotionURL == "" {
		t.Fatalf("livephotos plural type not recognized: %+v", post.Images[3])
	}
	if post.Images[4].Kind != MediaKindGIF || !strings.HasSuffix(post.Images[4].URL, ".gif") || post.Images[4].GIFVideoURL == "" {
		t.Fatalf("GIF asset unexpected: %+v", post.Images[4])
	}
	for _, fb := range post.Images[4].FallbackURLs {
		if !strings.HasSuffix(strings.ToLower(fb), ".gif") {
			t.Fatalf("non-.gif URL must be excluded from GIF FallbackURLs: %v", post.Images[4].FallbackURLs)
		}
	}
	// InlinePicURL deduplicated & promoted from /orj960/ to /large/ with old compressed dims cleared.
	if post.Images[5].PicID != "p_inline_extra" || post.Images[5].URL != "https://wx3.sinaimg.cn/large/p_inline_extra.jpg" || post.Images[5].Width != 0 || post.Images[5].Height != 0 {
		t.Fatalf("inline pic not extracted/promoted with cleared dims: %+v", post.Images[5])
	}
	// Adapter wires GIFVideoURL onto asset.VideoURLs for MediaKindGIF.
	adapter := NewAdapter(client)
	dlPlan, err := adapter.PlanDownloadFromPost(post)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost: %v", err)
	}
	if len(dlPlan.Images[4].VideoURLs) != 1 || !strings.Contains(dlPlan.Images[4].VideoURLs[0], "p_gif_mix.mp4") {
		t.Fatalf("adapter must wire GIFVideoURL into GIF VideoURLs, got %+v", dlPlan.Images[4].VideoURLs)
	}

	// 2. Outer mix_media_info item.Type == "livephoto" + orj1080/orj960 promotion + card covers promotion.
	mixLPJSON := `{
		"ok": 1,
		"idstr": "5099000000000021",
		"mblogid": "O00009021",
		"text_raw": "外层混排实况与卡片封面提升",
		"user": {"idstr": "1000000001", "screen_name": "合成图文博主"},
		"mix_media_info": {
			"items": [
				{
					"id": "mix_outer_lp_1",
					"type": "livephoto",
					"data": {
						"pic_id": "mix_outer_lp_1",
						"largest": {"url": "https://wx2.sinaimg.cn/large/mix_outer_lp_1.jpg", "width": 1200, "height": 1600},
						"video_src": "https://video.weibo.com/media/play?livephoto=syn_outer_lp"
					}
				}
			]
		},
		"page_info": {
			"object_type": "article",
			"page_title": "合成文章",
			"page_url": "https://weibo.com/ttarticle/p/show?id=2309400000000001",
			"page_pic": {"url": "https://wx1.sinaimg.cn/orj1080/article_cover.jpg"}
		}
	}`
	pMixLP, err := client.ParseRawPostJSON([]byte(mixLPJSON))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(mix outer livephoto): %v", err)
	}
	if len(pMixLP.Images) != 1 || pMixLP.Images[0].Kind != MediaKindLivePhoto || !pMixLP.Images[0].NeedsLivePhotoHop {
		t.Fatalf("outer mix_media_info livephoto dropped or misparsed: %+v", pMixLP.Images)
	}
	if pMixLP.Card == nil || pMixLP.Card.CoverURL != "https://wx1.sinaimg.cn/large/article_cover.jpg" {
		t.Fatalf("article card cover not promoted to /large/: %+v", pMixLP.Card)
	}

	// Verify live & music card covers also promote from /bmiddle/ and /orj960/ to /large/.
	for _, tc := range []struct {
		name    string
		objType string
		picURL  string
	}{
		{"live", "live", "https://wx1.sinaimg.cn/bmiddle/live_cov.jpg"},
		{"music", "music", "https://wx2.sinaimg.cn/orj960/music_cov.jpg"},
		{"webpage", "webpage", "https://wx3.sinaimg.cn/orj1080/web_cov.jpg"},
	} {
		cardJSON := `{"ok":1,"idstr":"5099000000000022","mblogid":"O00009022","text_raw":"卡","user":{"idstr":"1000000001","screen_name":"合成"},"page_info":{"object_type":"` + tc.objType + `","page_title":"T","page_url":"https://weibo.com/p/1","page_pic":"` + tc.picURL + `"}}`
		cp, err := client.ParseRawPostJSON([]byte(cardJSON))
		if err != nil || cp.Card == nil || !strings.Contains(cp.Card.CoverURL, "/large/") {
			t.Fatalf("card %s cover not promoted: card=%+v err=%v", tc.name, cp, err)
		}
	}
}

func TestWeiboExtractPagePicPrefersBigPicInfoAndGetPostMarksTVComponentChecked(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/statuses/show":
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"idstr": "5099000000000031",
				"mblogid": "O00009031",
				"text_raw": "封面优选与组件检查标记测试",
				"user": {"idstr": "1000000001", "screen_name": "合成博主"},
				"page_info": {
					"object_type": "video",
					"object_id": "1034:5099000000000031",
					"page_pic": {"url": "https://wx1.sinaimg.cn/orj480/thumb_cover_480.jpg"},
					"media_info": {
						"duration": 18,
						"mp4_720p_mp4": "https://f.us.sinaimg.cn/legacy_720.mp4?template=1280x720.25.0",
						"big_pic_info": {
							"original": {"url": "https://wx2.sinaimg.cn/large/big_pic_hd.jpg"},
							"large": {"url": "https://wx2.sinaimg.cn/large/large_pic_hd.jpg"}
						}
					}
				}
			}`))
		case "/tv/api/component":
			// Return no streams so LegacyFallback remains true, while TVComponentChecked becomes true.
			_, _ = w.Write([]byte(`{"code":"100000","data":{"Component_Play_Playinfo":{}}}`))
		case "/ajax/statuses/mymblog":
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"data": {
					"list": [{
						"idstr": "5099000000000031",
						"mblogid": "O00009031",
						"text_raw": "封面优选与组件检查标记测试",
						"user": {"idstr": "1000000001", "screen_name": "合成博主"},
						"page_info": {
							"object_type": "video",
							"object_id": "1034:5099000000000031",
							"page_pic": {"url": "https://wx1.sinaimg.cn/orj480/thumb_cover_480.jpg"},
							"media_info": {
								"duration": 18,
								"mp4_720p_mp4": "https://f.us.sinaimg.cn/legacy_720.mp4?template=1280x720.25.0",
								"big_pic_info": {
									"largest": {"url": "https://wx3.sinaimg.cn/large/largest_cover_hd.jpg"}
								}
							}
						}
					}]
				}
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTH_COVER_TEST"))

	// 1. GetUserPosts (mymblog): prefers big_pic_info.largest over page_pic, and leaves TVComponentChecked == false.
	pg, err := client.GetUserPosts(context.Background(), UserPostsRequest{UID: "1000000001", Page: 1})
	if err != nil || len(pg.Posts) != 1 {
		t.Fatalf("GetUserPosts: err=%v posts=%+v", err, pg)
	}
	listVid := pg.Posts[0].Video
	if listVid == nil || listVid.CoverURL != "https://wx3.sinaimg.cn/large/largest_cover_hd.jpg" {
		t.Fatalf("mymblog CoverURL = %+v, want big_pic_info.largest", listVid)
	}
	if !listVid.LegacyFallback || listVid.TVComponentChecked {
		t.Fatalf("mymblog video must have LegacyFallback=true && TVComponentChecked=false, got %+v", listVid)
	}

	// 2. GetPost: prefers big_pic_info.pic_big over page_pic AND sets TVComponentChecked = true after component attempt.
	post, err := client.GetPost(context.Background(), "5099000000000031")
	if err != nil || post.Video == nil {
		t.Fatalf("GetPost: err=%v post=%+v", err, post)
	}
	if post.Video.CoverURL != "https://wx2.sinaimg.cn/large/big_pic_hd.jpg" {
		t.Fatalf("GetPost CoverURL = %q, want big_pic_info.pic_big", post.Video.CoverURL)
	}
	if !post.Video.TVComponentChecked {
		t.Fatalf("GetPost must mark TVComponentChecked=true after component check, got %+v", post.Video)
	}
}
