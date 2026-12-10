package weibo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/site"
)

func TestWeiboBitrateUnitNormalizationAndPropagation(t *testing.T) {
	t.Parallel()
	c := NewClient(ClientOptions{})

	// Synthetic playback_list matching Weibo kbps reporting (794 kbps on ~12.1MB / 156s metadata,
	// 604 kbps on ~9.2MB) plus a separate bps fixture (2500000 bps).
	rawKbps := []byte(`{
		"idstr": "5000000000009001",
		"mblogid": "O00000901",
		"created_at": "Sun Nov 05 12:00:00 +0800 2017",
		"text_raw": "合成码率单位测试微博",
		"user": {"idstr": "1000000001", "screen_name": "合成测试博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "2017607:synthetic001",
			"page_title": "合成视频",
			"media_info": {
				"duration": 156,
				"playback_list": [
					{
						"meta": {"label": "mp4_720p", "quality_index": 720, "quality_label": "720p"},
						"play_info": {
							"url": "https://f.video.weibocdn.com/syn_kbps_720.mp4?Expires=1900000000&ssig=syn1&KID=unistore,video",
							"mime": "video/mp4",
							"protocol": "general",
							"width": 1280,
							"height": 720,
							"fps": 25,
							"bitrate": 794,
							"size": 12114506,
							"duration": 156,
							"video_codecs": "avc1.64001f",
							"audio_codecs": "mp4a.40.2"
						}
					},
					{
						"meta": {"label": "mp4_hd", "quality_index": 480, "quality_label": "480p"},
						"play_info": {
							"url": "https://f.video.weibocdn.com/syn_kbps_480.mp4?Expires=1900000000&ssig=syn2&KID=unistore,video",
							"mime": "video/mp4",
							"protocol": "general",
							"width": 853,
							"height": 480,
							"fps": 25,
							"bitrate": 604,
							"size": 9209671,
							"duration": 156,
							"video_codecs": "avc1.64001e",
							"audio_codecs": "mp4a.40.2"
						}
					}
				]
			}
		}
	}`)

	post, err := c.ParseRawPostJSON(rawKbps)
	if err != nil {
		t.Fatalf("ParseRawPostJSON(kbps): %v", err)
	}
	if post.Video == nil || post.Video.Selected == nil {
		t.Fatalf("expected Video with Selected stream, got %+v", post.Video)
	}
	if post.Video.AudioOnly || post.Video.Selected.AudioOnly {
		t.Fatalf("expected normal video stream, got AudioOnly=true")
	}
	if post.Video.Selected.Bitrate != 794000 {
		t.Fatalf("normalized Bitrate = %d, want 794000 bps", post.Video.Selected.Bitrate)
	}
	if post.Video.Selected.Size != 12114506 {
		t.Fatalf("Size = %d, want 12114506", post.Video.Selected.Size)
	}

	adapter := NewAdapter(c)
	plan, err := adapter.PlanDownloadFromPost(post)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost: %v", err)
	}
	if plan.Kind != "single_mp4" || plan.AudioOnly {
		t.Fatalf("plan kind=%q audioOnly=%v, want single_mp4/false", plan.Kind, plan.AudioOnly)
	}
	if plan.ExpectedSize != 12114506 || plan.Bitrate != 794000 {
		t.Fatalf("plan size=%d bitrate=%d, want 12114506/794000", plan.ExpectedSize, plan.Bitrate)
	}

	// Verify already-bps values stay unchanged.
	if got := normalizeWeiboBitrateToBps(2500000, 7500000, 24, true); got != 2500000 {
		t.Fatalf("bps bitrate mutated: got %d, want 2500000", got)
	}
	if got := normalizeWeiboBitrateToBps(23, 217843, 70.1, false); got != 23000 {
		t.Fatalf("audio kbps bitrate = %d, want 23000", got)
	}
	if got := normalizeWeiboBitrateToBps(24000, 210000, 70, false); got != 24000 {
		t.Fatalf("audio bps bitrate mutated: got %d, want 24000", got)
	}
}

func TestWeiboAudioOnly1034DetectionPreferenceAndTVComponentPreservation(t *testing.T) {
	t.Parallel()
	c := NewClient(ClientOptions{})

	// 1. All allowlisted streams explicitly audio-only -> marked AudioOnly, picks higher-size stream.
	rawAudioOnly := []byte(`{
		"ok": 1,
		"idstr": "5000000000009002",
		"mblogid": "O00000902",
		"created_at": "Fri May 26 12:00:00 +0800 2017",
		"text_raw": "合成电台纯音频微博",
		"user": {"idstr": "1000000002", "screen_name": "合成电台博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:syn_audio_0001",
			"page_title": "合成电台音频",
			"page_pic": {"url": "https://wx1.sinaimg.cn/orj960/syn_audio_cover.jpg"},
			"media_info": {
				"duration": 70.1,
				"playback_list": [
					{
						"meta": {"label": "mp4_ld", "quality_index": 360, "quality_label": "360p"},
						"play_info": {
							"url": "https://us.sinaimg.cn/syn_audio_low.mp4?Expires=1900000000&ssig=synlow&KID=unistore,video",
							"mime": "video/mp4",
							"protocol": "general",
							"width": 0,
							"height": 0,
							"fps": 0,
							"bitrate": 23,
							"size": 217843,
							"duration": 70.1,
							"video_codecs": "",
							"audio_codecs": "mp4a.40.5",
							"audio_channels": 2
						}
					},
					{
						"meta": {"label": "mp4_hd", "quality_index": 480, "quality_label": "480p"},
						"play_info": {
							"url": "https://us.sinaimg.cn/syn_audio_high.mp4?Expires=1900000000&ssig=synhigh&KID=unistore,video",
							"mime": "video/mp4",
							"protocol": "general",
							"width": 0,
							"height": 0,
							"fps": 0,
							"bitrate": 0,
							"size": 427760,
							"duration": 70.1,
							"video_codecs": "",
							"audio_codecs": "mp4a.40.5",
							"audio_channels": 2
						}
					}
				]
			}
		}
	}`)
	post, err := c.ParseRawPostJSON(rawAudioOnly)
	if err != nil {
		t.Fatalf("ParseRawPostJSON(audioOnly): %v", err)
	}
	if post.Video == nil || post.Video.Selected == nil {
		t.Fatalf("expected VideoAsset for audio-only 1034, got nil")
	}
	if !post.Video.AudioOnly || !post.Video.Selected.AudioOnly {
		t.Fatalf("expected AudioOnly=true, got video=%+v selected=%+v", post.Video, post.Video.Selected)
	}
	if !strings.Contains(post.Video.Selected.URL, "syn_audio_high.mp4") || post.Video.Selected.Size != 427760 {
		t.Fatalf("expected higher-size audio stream selected, got %+v", post.Video.Selected)
	}
	if post.Video.Selected.Codec != "aac" || post.Video.Selected.QualityLabel != "音频" {
		t.Fatalf("expected codec=aac label=音频, got codec=%q label=%q", post.Video.Selected.Codec, post.Video.Selected.QualityLabel)
	}

	adapter := NewAdapter(c)
	plan, err := adapter.PlanDownloadFromPost(post)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(audioOnly): %v", err)
	}
	if plan.Kind != "single_audio" || !plan.AudioOnly {
		t.Fatalf("plan kind=%q audioOnly=%v, want single_audio/true", plan.Kind, plan.AudioOnly)
	}
	if len(plan.VideoURLs) != 0 || len(plan.AudioURLs) != 1 || !strings.Contains(plan.AudioURLs[0], "syn_audio_high.mp4") {
		t.Fatalf("unexpected plan URLs: video=%v audio=%v", plan.VideoURLs, plan.AudioURLs)
	}
	if plan.ExpectedSize != 427760 || len(plan.CoverURLs) != 1 {
		t.Fatalf("unexpected plan size=%d covers=%v", plan.ExpectedSize, plan.CoverURLs)
	}

	// 2. When both video and audio-only streams exist, video stream always wins.
	rawMixedStreams := []byte(`{
		"idstr": "5000000000009003",
		"mblogid": "O00000903",
		"created_at": "Fri May 26 12:00:00 +0800 2017",
		"text_raw": "含视频与纯音频流对照",
		"user": {"idstr": "1000000002", "screen_name": "合成测试博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:syn_mixed_0002",
			"media_info": {
				"duration": 60,
				"playback_list": [
					{
						"meta": {"label": "mp4_hd", "quality_index": 1080},
						"play_info": {
							"url": "https://us.sinaimg.cn/syn_only_audio.mp4",
							"mime": "video/mp4",
							"width": 0, "height": 0, "fps": 0,
							"size": 9999999,
							"video_codecs": "", "audio_codecs": "mp4a.40.5"
						}
					},
					{
						"meta": {"label": "mp4_720p", "quality_index": 720},
						"play_info": {
							"url": "https://f.video.weibocdn.com/syn_real_video.mp4",
							"mime": "video/mp4",
							"width": 1280, "height": 720, "fps": 30,
							"size": 5000000,
							"video_codecs": "avc1.64001f", "audio_codecs": "mp4a.40.2"
						}
					}
				]
			}
		}
	}`)
	postMix, err := c.ParseRawPostJSON(rawMixedStreams)
	if err != nil {
		t.Fatalf("ParseRawPostJSON(mixed): %v", err)
	}
	if postMix.Video == nil || postMix.Video.AudioOnly || postMix.Video.Selected == nil || !strings.Contains(postMix.Video.Selected.URL, "syn_real_video.mp4") {
		t.Fatalf("video stream must beat audio-only stream: %+v", postMix.Video)
	}

	// 3. GetVideo must not let /tv/api/component (lacking codec metadata) overwrite
	// statuses/show's playback_list AudioOnly=true metadata.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/tv/api/component"):
			_, _ = w.Write([]byte(`{"code":"100000","data":{"Component_Play_Playinfo":{"mid":"5000000000009002","title":"合成电台音频","author":"合成电台博主","author_id":"1000000002","duration":70.1,"urls":{"标清 480P":"https://us.sinaimg.cn/syn_audio_high.mp4","流畅 360P":"https://us.sinaimg.cn/syn_audio_low.mp4"}}}}`))
		case strings.Contains(r.URL.Path, "/ajax/statuses/show"):
			_, _ = w.Write(rawAudioOnly)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cl := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_TOKEN"))
	vr, err := cl.GetVideo(context.Background(), "1034:syn_audio_0001")
	if err != nil {
		t.Fatalf("GetVideo: %v", err)
	}
	if vr.HostPost == nil || vr.HostPost.Video == nil || !vr.HostPost.Video.AudioOnly {
		t.Fatalf("GetVideo must preserve hostPost playback_list AudioOnly=true, got %+v", vr)
	}
	if vr.Video == nil || !vr.Video.AudioOnly {
		t.Fatalf("GetVideo result.Video must reflect AudioOnly=true, got %+v", vr.Video)
	}
}

func TestWeiboOffAllowlistLegacyVideoStreamsFilteredAndDegradedCleanly(t *testing.T) {
	t.Parallel()
	// Confirm DefaultWeiboMediaHosts stays strictly sinaimg.cn + weibocdn.com.
	hosts := site.DefaultWeiboMediaHosts()
	if len(hosts) != 2 || hosts[0] != "sinaimg.cn" || hosts[1] != "weibocdn.com" {
		t.Fatalf("DefaultWeiboMediaHosts must not expand: got %v", hosts)
	}

	c := NewClient(ClientOptions{})
	adapter := NewAdapter(c)

	// 1. Off-allowlist high-res URL must NEVER shadow an allowlisted Weibo CDN stream.
	rawMixedHosts := []byte(`{
		"idstr": "5000000000009004",
		"mblogid": "O00000904",
		"created_at": "Tue Apr 21 12:00:00 +0800 2015",
		"text_raw": "混合白名单与非白名单流",
		"user": {"idstr": "1000000003", "screen_name": "合成测试博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "2017607:syn_mixed_host",
			"media_info": {
				"duration": 60,
				"mp4_1080p_mp4": "http://legacy-offlist.example.invalid/high.mp4",
				"mp4_hd_url": "https://f.video.weibocdn.com/allowlisted_720.mp4?Expires=1900000000&ssig=synok&KID=unistore,video"
			}
		}
	}`)
	pMixed, err := c.ParseRawPostJSON(rawMixedHosts)
	if err != nil {
		t.Fatalf("ParseRawPostJSON(mixed hosts): %v", err)
	}
	if pMixed.Video == nil || pMixed.Video.Selected == nil || !strings.Contains(pMixed.Video.Selected.URL, "weibocdn.com") {
		t.Fatalf("expected allowlisted weibocdn stream selected over off-allowlist host, got %+v", pMixed.Video)
	}
	if len(pMixed.Video.Streams) != 1 {
		t.Fatalf("expected off-allowlist stream filtered out, got %d streams: %+v", len(pMixed.Video.Streams), pMixed.Video.Streams)
	}

	// 2. Non-1034: post with ONLY off-allowlist legacy streams degrades cleanly to an external link card.
	rawLegacyExternal := []byte(`{
		"idstr": "5000000000009005",
		"mblogid": "O00000905",
		"created_at": "Sat Nov 04 12:00:00 +0800 2017",
		"text_raw": "早期外链视频分享",
		"user": {"idstr": "1000000003", "screen_name": "合成测试博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "1038003:syn_legacy_ext",
			"page_title": "合成外部视频标题",
			"page_pic": {"url": "https://wx2.sinaimg.cn/orj960/syn_ext_cover.png"},
			"media_info": {
				"duration": 135,
				"h5_url": "http://video.sina.com.cn/v/b/synthetic_legacy.html",
				"stream_url": "http://v.iask.com/v_play_ipad.php?vid=123456",
				"mp4_sd_url": "http://ask.ivideo.sina.com.cn/v_play_ipad.php?vid=123456",
				"mp4_hd_url": "http://gslb.miaopai.com/stream/synthetic.mp4?ssig=syn"
			}
		}
	}`)
	pExt, err := c.ParseRawPostJSON(rawLegacyExternal)
	if err != nil {
		t.Fatalf("ParseRawPostJSON(legacy external): %v", err)
	}
	if pExt.Video != nil {
		t.Fatalf("expected nil Video for off-allowlist-only external video, got %+v", pExt.Video)
	}
	if pExt.Card == nil || pExt.Card.Kind != CardKindWebpage || pExt.Card.Label != "外部视频链接" || !pExt.Card.Unsupported {
		t.Fatalf("expected degraded external video RichCard, got %+v", pExt.Card)
	}
	if pExt.Card.URL != "http://video.sina.com.cn/v/b/synthetic_legacy.html" {
		t.Fatalf("Card.URL = %q, want h5_url jump link", pExt.Card.URL)
	}
	if !strings.Contains(pExt.Card.CoverURL, "sinaimg.cn/large/syn_ext_cover.png") {
		t.Fatalf("expected allowlisted cover promoted to /large/, got %q", pExt.Card.CoverURL)
	}
	if pExt.RuleType != RuleTypeWord || pExt.MediaIncomplete {
		t.Fatalf("RuleType=%q MediaIncomplete=%v, want word/false", pExt.RuleType, pExt.MediaIncomplete)
	}

	planExt, err := adapter.PlanDownloadFromPost(pExt)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(legacy external): %v", err)
	}
	if planExt.Kind != "image_note" || len(planExt.VideoURLs) != 0 || len(planExt.AudioURLs) != 0 {
		t.Fatalf("expected non-video card plan, got kind=%q video=%v audio=%v", planExt.Kind, planExt.VideoURLs, planExt.AudioURLs)
	}
	if planExt.Card == nil || planExt.Card.Kind != CardKindWebpage || planExt.Card.URL != "http://video.sina.com.cn/v/b/synthetic_legacy.html" {
		t.Fatalf("planExt.Card = %+v", planExt.Card)
	}
	if len(planExt.CoverURLs) != 1 || !strings.Contains(planExt.CoverURLs[0], "sinaimg.cn") {
		t.Fatalf("expected allowlisted cover URL in planExt, got %v", planExt.CoverURLs)
	}

	// 3. Abbreviated video page_info with zero raw stream URLs (e.g. all_fav) still stays incomplete VideoAsset.
	rawAbbrev := []byte(`{
		"idstr": "5000000000009006",
		"mblogid": "O00000906",
		"created_at": "Sat Nov 04 12:00:00 +0800 2017",
		"text_raw": "简略收藏视频条目",
		"user": {"idstr": "1000000003", "screen_name": "合成测试博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:syn_abbrev_001",
			"page_title": "简略视频标题",
			"page_pic": {"url": "https://wx1.sinaimg.cn/large/syn_abbrev_cover.jpg"}
		}
	}`)
	pAbbrev, err := c.ParseRawPostJSON(rawAbbrev)
	if err != nil {
		t.Fatalf("ParseRawPostJSON(abbrev): %v", err)
	}
	if pAbbrev.Video == nil || pAbbrev.Video.Selected != nil || !pAbbrev.MediaIncomplete || pAbbrev.Card != nil {
		t.Fatalf("abbreviated video must stay incomplete VideoAsset: video=%+v incomplete=%v card=%+v", pAbbrev.Video, pAbbrev.MediaIncomplete, pAbbrev.Card)
	}
}
