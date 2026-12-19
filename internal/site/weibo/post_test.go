package weibo

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

func TestGetPostLongTextInlinedAndFetchedAndURLStructRestore(t *testing.T) {
	t.Parallel()
	var longTextHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/statuses/show":
			id := r.URL.Query().Get("id")
			switch id {
			case "O00000001": // Inlined longText -> 0 extra longtext requests.
				_, _ = w.Write([]byte(`{
					"ok": 1,
					"idstr": "5000000000000001",
					"mblogid": "O00000001",
					"created_at": "Sat Nov 21 15:00:00 +0800 2026",
					"isLongText": true,
					"text_raw": "截断预览...",
					"longText": {
						"longTextContent": "这是内联的完整长微博正文，参考链接 http://t.cn/A6SYNTHETIC 结束。",
						"url_struct": [
							{
								"short_url": "http://t.cn/A6SYNTHETIC",
								"long_url": "https://weibo.com/u/1000000001",
								"url_title": "合成主页"
							}
						]
					},
					"user": {"idstr": "1000000001", "screen_name": "合成示例用户"},
					"visible": {"type": 0, "list_id": 0}
				}`))
			case "P03d70010": // Truncated outer AND truncated retweeted_status -> 2 longtext requests!
				_, _ = w.Write([]byte(`{
					"ok": 1,
					"idstr": "5100123450000062",
					"mblogid": "P03d70010",
					"created_at": "Sat Nov 21 16:00:00 +0800 2026",
					"isLongText": true,
					"text_raw": "外层长评语...",
					"text": "外层长评语...<span class=\"expand\">展开</span>",
					"user": {"idstr": "1000000001", "screen_name": "转发者"},
					"retweeted_status": {
						"idstr": "4999999999999999",
						"mblogid": "NFXsjFXsj",
						"isLongText": true,
						"text_raw": "内层长原博...",
						"text": "内层长原博...<span class=\"expand\">展开</span>",
						"user": {"idstr": "1000000002", "screen_name": "原作者"}
					}
				}`))
			case "Q48VUdt4l": // Mismatched returned idstr -> schema_changed!
				_, _ = w.Write([]byte(`{
					"ok": 1,
					"idstr": "5000000000000099",
					"mblogid": "O0000001B",
					"text_raw": "错误的微博",
					"user": {"idstr": "1000000001", "screen_name": "合成示例用户"}
				}`))
			}
		case "/ajax/statuses/longtext":
			longTextHits.Add(1)
			switch r.URL.Query().Get("id") {
			case "P03d70010":
				_, _ = w.Write([]byte(`{"ok":1,"data":{"longTextContent":"外层补全后的完整转发长评语。"}}`))
			case "NFXsjFXsj":
				_, _ = w.Write([]byte(`{"ok":1,"data":{"longTextContent":"内层补全后的完整原博长正文。"}}`))
			}
		}
	}))
	defer srv.Close()

	client := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_POST"))

	// 1. Inlined longText + url_struct restoration without any extra network calls.
	p1, err := client.GetPost(context.Background(), "5000000000000001")
	if err != nil {
		t.Fatalf("GetPost(inlined) failed: %v", err)
	}
	if longTextHits.Load() != 0 {
		t.Fatalf("inlined longText triggered %d extra calls, want 0", longTextHits.Load())
	}
	if !p1.LongTextFetched || !strings.Contains(p1.Text, "合成主页") || strings.Contains(p1.Text, "https://weibo.com/u/1000000001") {
		t.Fatalf("unexpected restored long text: %q", p1.Text)
	}
	if len(p1.Links) != 1 || p1.Links[0].Label != "合成主页" || p1.Links[0].URL != "https://weibo.com/u/1000000001" {
		t.Fatalf("unexpected extracted links: %+v", p1.Links)
	}
	if p1.RuleType != RuleTypeWord || p1.Visible.Label != "公开" {
		t.Fatalf("RuleType=%q Visible=%+v", p1.RuleType, p1.Visible)
	}

	// 2. Non-inlined outer + retweeted longText fetched separately.
	p2, err := client.GetPost(context.Background(), "P03d70010")
	if err != nil {
		t.Fatalf("GetPost(retweet long) failed: %v", err)
	}
	if longTextHits.Load() != 2 {
		t.Fatalf("longtext calls = %d, want 2", longTextHits.Load())
	}
	if p2.Text != "外层补全后的完整转发长评语。" || p2.Retweeted == nil || p2.Retweeted.Text != "内层补全后的完整原博长正文。" {
		t.Fatalf("longtext expansion mismatch: outer=%q inner=%+v", p2.Text, p2.Retweeted)
	}
	if p2.RuleType != RuleTypeForward || !p2.IsRetweet {
		t.Fatalf("expected forward ruleType, got %q isRetweet=%v", p2.RuleType, p2.IsRetweet)
	}

	// 3. Returned idstr mismatch -> schema_changed!
	if _, err := client.GetPost(context.Background(), "5209876543210009"); !site.IsKind(err, site.ErrKindSchemaChanged) {
		t.Fatalf("mismatched mid err = %v, want schema_changed", err)
	}

	// 4. UnauthenticatedCall:true skips GetLongText and never sends stored Cookie (ACT-022 V-09).
	var unauthLongHits atomic.Int32
	var unauthSawCookie atomic.Bool
	srvUnauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Cookie") != "" {
			unauthSawCookie.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/ajax/statuses/longtext" {
			unauthLongHits.Add(1)
			_, _ = w.Write([]byte(`{"ok":-100}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"ok": 1,
			"idstr": "5100123450000062",
			"mblogid": "P03d70010",
			"isLongText": true,
			"text_raw": "截断正文...",
			"text": "截断正文...<span class=\"expand\">展开</span>",
			"user": {"idstr": "1000000001", "screen_name": "博主"}
		}`))
	}))
	defer srvUnauth.Close()

	unauthClient := newFastTestClient(t, srvUnauth.URL, newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_MUST_NOT_SEND"))
	pUnauth, err := unauthClient.GetPost(context.Background(), "5100123450000062", PostOptions{UnauthenticatedCall: true})
	if err != nil || pUnauth.Mid != "5100123450000062" {
		t.Fatalf("GetPost(UnauthenticatedCall) = (%+v, %v)", pUnauth, err)
	}
	if unauthSawCookie.Load() {
		t.Fatalf("UnauthenticatedCall unexpectedly sent Cookie header")
	}
	if unauthLongHits.Load() != 0 {
		t.Fatalf("UnauthenticatedCall issued %d longtext calls, want 0", unauthLongHits.Load())
	}
}

func TestPostOver9ImagesOrderGIFLivePhotoMixedAndWatermarkHook(t *testing.T) {
	t.Parallel()
	// Build 12 images in deliberate non-lexicographic pic_ids order to guarantee map iteration is NEVER used.
	picOrder := []string{
		"001SynPic_12", "001SynPic_03", "001SynPic_11", "001SynPic_01",
		"001SynPic_10", "001SynPic_05", "001SynPic_09", "001SynPic_02",
		"001SynPic_08", "001SynPic_04", "001SynPic_07", "001SynPic_06",
	}
	var picInfoParts []string
	var picIDParts []string
	for i, pid := range picOrder {
		picIDParts = append(picIDParts, fmt.Sprintf("%q", pid))
		picType := "pic"
		extra := ""
		if i == 1 {
			picType = "gif"
			extra = fmt.Sprintf(`,"video":"https://g.us.sinaimg.cn/%s.mp4?Expires=1800000000&ssig=syn12345&KID=unistore,video"`, pid)
		} else if i == 2 {
			picType = "livephoto"
			extra = `,"video":"https://video.weibo.com/media/play?livephoto=syn0001"`
		}
		ext := "jpg"
		if picType == "gif" {
			ext = "gif"
		}
		picInfoParts = append(picInfoParts, fmt.Sprintf(`%q:{
			"pic_id":%q,
			"type":%q,
			"bmiddle":{"url":"https://wx1.sinaimg.cn/bmiddle/%s.%s","width":440,"height":330},
			"large":{"url":"https://wx1.sinaimg.cn/large/%s.%s","width":1024,"height":768},
			"mw2000":{"url":"https://wx1.sinaimg.cn/mw2000/%s.%s","width":2000,"height":1500},
			"original":{"url":"https://wx1.sinaimg.cn/orj960/%s.%s","width":960,"height":720},
			"largest":{"url":"https://wx1.sinaimg.cn/mw2000/%s.%s","width":2400,"height":1800}%s
		}`, pid, pid, picType, pid, ext, pid, ext, pid, ext, pid, ext, pid, ext, extra))
	}

	rawJSON := fmt.Sprintf(`{
		"ok": 1,
		"idstr": "5000000000000001",
		"mblogid": "O00000001",
		"text_raw": "十二张合成配图测试",
		"user": {"idstr": "1000000001", "screen_name": "合成示例用户"},
		"pic_ids": [%s],
		"pic_infos": {%s},
		"visible": {"type": 1, "list_id": 0}
	}`, strings.Join(picIDParts, ","), strings.Join(picInfoParts, ","))

	client := newFastTestClient(t, "http://127.0.0.1:1", nil)
	post, err := client.ParseRawPostJSON([]byte(rawJSON), PostOptions{
		ImageURLRewriter: func(_ string, rawURL string) (string, bool) {
			if strings.HasSuffix(rawURL, ".gif") {
				return "", false
			}
			return RewriteSinaimgPath(rawURL, "oslarge")
		},
	})
	if err != nil {
		t.Fatalf("ParseRawPostJSON(12 pics) failed: %v", err)
	}
	if len(post.Images) != 12 {
		t.Fatalf("len(Images) = %d, want 12", len(post.Images))
	}
	for i, wantID := range picOrder {
		if post.Images[i].PicID != wantID || post.Images[i].Index != i+1 {
			t.Fatalf("image[%d] = (%q, idx=%d), want (%q, idx=%d)", i, post.Images[i].PicID, post.Images[i].Index, wantID, i+1)
		}
	}
	// Image 0: primary URL stays official original /mw2000/, watermark hook populates companion WatermarkFreeURL (/oslarge/).
	if !strings.Contains(post.Images[0].URL, "/mw2000/") || !strings.Contains(post.Images[0].WatermarkFreeURL, "/oslarge/") {
		t.Fatalf("watermark hook URL/companion = (%q, %q)", post.Images[0].URL, post.Images[0].WatermarkFreeURL)
	}
	// Image 1: GIF takes original .gif largest.url and never sets WatermarkFreeURL.
	if post.Images[1].Kind != MediaKindGIF || !strings.HasSuffix(post.Images[1].URL, ".gif") || post.Images[1].WatermarkFreeURL != "" {
		t.Fatalf("GIF image = (%q, %q, wmFree=%q)", post.Images[1].Kind, post.Images[1].URL, post.Images[1].WatermarkFreeURL)
	}
	// Image 2: LivePhoto has still URL + motion video + NeedsLivePhotoHop=true for video.weibo.com/media/play.
	if post.Images[2].Kind != MediaKindLivePhoto || !post.Images[2].NeedsLivePhotoHop || !strings.Contains(post.Images[2].MotionURL, "video.weibo.com/media/play") {
		t.Fatalf("LivePhoto image = %+v", post.Images[2])
	}
	if post.RuleType != RuleTypeDraw || post.Visible.Type != 1 || post.Visible.Label != "仅自己可见" {
		t.Fatalf("RuleType=%q Visible=%+v", post.RuleType, post.Visible)
	}

	// Mixed media (mix_media_info.items[]) takes priority over pic_ids and keeps exact order (pic -> video -> livephoto).
	mixedJSON := `{
		"ok": 1,
		"idstr": "5000000000000002",
		"mblogid": "O00000002",
		"text_raw": "图文视频混排",
		"user": {"idstr": "1000000001", "screen_name": "合成示例用户"},
		"mix_media_info": {
			"items": [
				{
					"id": "mix_pic_1",
					"type": "pic",
					"data": {"pic_id": "mix_pic_1", "type": "pic", "largest": {"url": "https://wx2.sinaimg.cn/large/mix_pic_1.jpg", "width": 1200, "height": 900}}
				},
				{
					"id": "1034:5000000000000010",
					"type": "video",
					"data": {
						"object_id": "1034:5000000000000010",
						"page_pic": "https://wx2.sinaimg.cn/large/mix_vid_cover.jpg",
						"media_info": {
							"duration": 12.4,
							"playback_list": [
								{"meta": {"label": "scrubber_hd", "quality_index": 0}, "play_info": {"url": "https://wx2.sinaimg.cn/sprite.jpg", "mime": "image/jpeg"}},
								{"meta": {"label": "mp4_1080p", "quality_index": 1080, "quality_label": "1080p"}, "play_info": {"url": "https://f.video.weibocdn.com/mix1080.mp4?Expires=1800000000&ssig=syn12345&KID=unistore,video", "mime": "video/mp4", "protocol": "general", "width": 1920, "height": 1080, "fps": 30, "bitrate": 2500000, "video_codecs": "avc1.640028"}}
							]
						}
					}
				},
				{
					"id": "mix_lp_3",
					"type": "pic",
					"data": {"pic_id": "mix_lp_3", "type": "livephoto", "largest": {"url": "https://wx2.sinaimg.cn/large/mix_lp_3.jpg", "width": 1080, "height": 1440}, "video": "https://livephoto.us.sinaimg.cn/mix_lp_3.mov?Expires=1800000000&ssig=syn12345&KID=unistore,video"}
				}
			]
		},
		"visible": {"type": 10, "list_id": 4000000000000001}
	}`
	mixed, err := client.ParseRawPostJSON([]byte(mixedJSON))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(mixed) failed: %v", err)
	}
	if len(mixed.Images) != 3 || mixed.Images[0].Kind != MediaKindImage || mixed.Images[1].Kind != MediaKindVideo || mixed.Images[2].Kind != MediaKindLivePhoto {
		t.Fatalf("unexpected mixed items: %+v", mixed.Images)
	}
	if mixed.Images[1].VideoStream == nil || mixed.Images[1].VideoStream.ShortEdge != 1080 || mixed.RuleType != RuleTypeDraw {
		t.Fatalf("mixed video item = %+v, ruleType=%q", mixed.Images[1], mixed.RuleType)
	}
	if mixed.Visible.Type != 10 || mixed.Visible.ListID != "4000000000000001" || !strings.Contains(mixed.Visible.Label, "受限可见") {
		t.Fatalf("restricted visibility = %+v", mixed.Visible)
	}
}

func TestPostVideoPlaybackSelectionLegacyFallbackAndTVComponentNormalization(t *testing.T) {
	t.Parallel()
	playbackJSON := `{
		"ok": 1,
		"idstr": "5000000000000001",
		"mblogid": "O00000001",
		"text_raw": "视频选流测试",
		"user": {"idstr": "1000000001", "screen_name": "视频博主"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:5000000000000001",
			"page_title": "高清演示视频",
			"page_pic": {"url": "https://wx1.sinaimg.cn/large/video_cover.jpg"},
			"media_info": {
				"duration": 25.2,
				"playback_list": [
					{"meta": {"label": "scrubber_hd", "quality_index": 9999}, "play_info": {"url": "https://wx1.sinaimg.cn/sprite.jpg", "mime": "image/jpeg", "width": 4000, "height": 4000}},
					{"meta": {"label": "mp4_4k_hidden", "quality_index": 2160, "is_hidden": true}, "play_info": {"url": "https://f.video.weibocdn.com/hidden4k.mp4", "mime": "video/mp4", "width": 3840, "height": 2160}},
					{"meta": {"label": "mp4_720p", "quality_index": 720, "quality_label": "720p"}, "play_info": {"url": "https://f.video.weibocdn.com/720.mp4", "mime": "video/mp4", "protocol": "general", "width": 1280, "height": 720, "fps": 30, "bitrate": 1200000, "video_codecs": "avc1.64001f"}},
					{"meta": {"label": "hevc_mp4_1080p", "quality_index": 1080, "quality_label": "1080p"}, "play_info": {"url": "https://f.video.weibocdn.com/1080_hevc.mp4", "mime": "video/mp4", "protocol": "general", "width": 1920, "height": 1080, "fps": 60, "bitrate": 3200000, "video_codecs": "hev1.1.6.L120"}},
					{"meta": {"label": "mp4_1080p_30", "quality_index": 1080, "quality_label": "1080p"}, "play_info": {"url": "https://f.video.weibocdn.com/1080_avc_30.mp4", "mime": "video/mp4", "protocol": "general", "width": 1920, "height": 1080, "fps": 30, "bitrate": 3000000, "video_codecs": "avc1.640028"}},
					{"meta": {"label": "mp4_1080p_60", "quality_index": 1080, "quality_label": "1080p"}, "play_info": {"url": "https://f.video.weibocdn.com/1080_avc_60.mp4", "mime": "video/mp4", "protocol": "general", "width": 1920, "height": 1080, "fps": 60, "bitrate": 4500000, "video_codecs": "avc1.64002a"}}
				]
			}
		}
	}`

	client := newFastTestClient(t, "http://127.0.0.1:1", nil)

	// Prefer AVC -> selects 1080p 60fps AVC over 30fps AVC and HEVC, filtering out scrubber_hd and is_hidden.
	pAVC, err := client.ParseRawPostJSON([]byte(playbackJSON), PostOptions{StreamOptions: StreamSelectOptions{PreferredCodec: "avc"}})
	if err != nil {
		t.Fatalf("ParseRawPostJSON(avc) failed: %v", err)
	}
	if pAVC.RuleType != RuleTypeVideo || pAVC.Video == nil || pAVC.Video.Selected == nil {
		t.Fatalf("expected video post, got ruleType=%q video=%+v", pAVC.RuleType, pAVC.Video)
	}
	if len(pAVC.Video.Streams) != 4 {
		t.Fatalf("filtered stream count = %d, want 4 (scrubber & hidden excluded)", len(pAVC.Video.Streams))
	}
	if pAVC.Video.Selected.Label != "mp4_1080p_60" || pAVC.Video.Selected.Codec != "avc" {
		t.Fatalf("AVC selected = %+v, want mp4_1080p_60", pAVC.Video.Selected)
	}

	// Prefer HEVC -> selects 1080p HEVC!
	pHEVC, err := client.ParseRawPostJSON([]byte(playbackJSON), PostOptions{StreamOptions: StreamSelectOptions{PreferredCodec: "hevc"}})
	if err != nil || pHEVC.Video.Selected.Label != "hevc_mp4_1080p" || pHEVC.Video.Selected.Codec != "hevc" {
		t.Fatalf("HEVC selected = %+v, err=%v", pHEVC.Video.Selected, err)
	}

	// Legacy media_info fallback when playback_list is empty.
	legacyJSON := `{
		"ok": 1,
		"idstr": "5000000000000003",
		"mblogid": "O00000003",
		"text_raw": "老视频兜底",
		"user": {"idstr": "1000000001", "screen_name": "视频博主"},
		"page_info": {
			"type": "11",
			"media_info": {
				"duration": 15,
				"mp4_hd_url": "https://f.us.sinaimg.cn/legacy_hd.mp4?label=mp4_720p&template=1280x720.25.0",
				"mp4_sd_url": "https://f.us.sinaimg.cn/legacy_sd.mp4?label=mp4_ld&template=640x360.25.0"
			}
		}
	}`
	pLegacy, err := client.ParseRawPostJSON([]byte(legacyJSON))
	if err != nil || pLegacy.Video == nil || !pLegacy.Video.LegacyFallback || pLegacy.Video.Selected.ShortEdge != 720 {
		t.Fatalf("legacy fallback = (%+v, err=%v)", pLegacy.Video, err)
	}

	// GetVideo via POST /tv/api/component checking Page-Referer header & host mid normalization.
	var gotPageReferer string
	var gotMethod string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/tv/api/component":
			gotMethod = r.Method
			gotPageReferer = r.Header.Get("Page-Referer")
			pageParam := r.URL.Query().Get("page")
			if strings.HasSuffix(pageParam, "1034:5000000000000001") {
				_, _ = w.Write([]byte(`{
					"code": "100000",
					"data": {
						"Component_Play_Playinfo": {
							"mid": "5000000000000001",
							"title": "宿主微博视频",
							"author": "视频博主",
							"author_id": 1000000001,
							"cover_image": "//wx1.sinaimg.cn/large/cover.jpg",
							"duration": 25,
							"urls": {
								"高清 1080P": "//f.video.weibocdn.com/comp_1080.mp4",
								"标清 480P": "//f.video.weibocdn.com/comp_480.mp4"
							}
						}
					}
				}`))
				return
			}
			// Standalone video with no host mid.
			_, _ = w.Write([]byte(`{
				"code": "100000",
				"data": {
					"Component_Play_Playinfo": {
						"mid": "",
						"title": "无宿主独立视频",
						"author": "视频博主",
						"author_id": "1000000001",
						"cover_image": "//wx1.sinaimg.cn/large/standalone.jpg",
						"duration": 18,
						"urls": {
							"高清 1080P": "//f.video.weibocdn.com/standalone_1080.mp4"
						}
					}
				}
			}`))
		case "/ajax/statuses/show":
			_, _ = w.Write([]byte(playbackJSON))
		}
	}))
	defer srv.Close()

	tvClient := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_TV"))
	vr, err := tvClient.GetVideo(context.Background(), "1034:5000000000000001")
	if err != nil {
		t.Fatalf("GetVideo(with host mid) failed: %v", err)
	}
	if gotMethod != http.MethodPost || gotPageReferer != "/tv/show/1034:5000000000000001" {
		t.Fatalf("tv/api/component method=%q Page-Referer=%q", gotMethod, gotPageReferer)
	}
	if vr.HostPost == nil || vr.HostPost.Mid != "5000000000000001" {
		t.Fatalf("expected normalization to host post 5000000000000001, got %+v", vr)
	}

	vrStandalone, err := tvClient.GetVideo(context.Background(), "1034:5000000000000099")
	if err != nil || vrStandalone.HostPost != nil || vrStandalone.Video == nil || vrStandalone.Video.Selected.URL != "https://f.video.weibocdn.com/standalone_1080.mp4" {
		t.Fatalf("standalone GetVideo = (%+v, err=%v)", vrStandalone, err)
	}
}

func TestPostRetweetDeletedOriginMediaDedupAndRichCardDegradation(t *testing.T) {
	t.Parallel()
	client := newFastTestClient(t, "http://127.0.0.1:1", nil)

	// 1. Deleted origin variants (deleted:"1", user:null, system prompt) degrade cleanly without schema_changed!
	deletedOrigins := []struct {
		name string
		body string
	}{
		{
			name: "deleted_string_1",
			body: `{"ok":1,"idstr":"5000000000000010","mblogid":"O0000000a","text_raw":"转发评语","user":{"idstr":"1000000001","screen_name":"用户甲"},"retweeted_status":{"deleted":"1","text":"抱歉，此微博已被作者删除"}}`,
		},
		{
			name: "user_null",
			body: `{"ok":1,"idstr":"5000000000000011","mblogid":"O0000000b","text_raw":"转发评语2","user":{"idstr":"1000000001","screen_name":"用户甲"},"retweeted_status":{"idstr":"5000000000000098","user":null,"text_raw":"由于作者设置，你暂时没有这条微博的查看权限"}}`,
		},
		{
			name: "system_prompt",
			body: `{"ok":1,"idstr":"5000000000000012","mblogid":"O0000000c","text_raw":"转发评语3","user":{"idstr":"1000000001","screen_name":"用户甲"},"retweeted_status":{"idstr":"5000000000000097","user":{"idstr":"1000000002","screen_name":"原博"},"text_raw":"目前内容暂不可见"}}`,
		},
	}
	for _, tc := range deletedOrigins {
		p, err := client.ParseRawPostJSON([]byte(tc.body))
		if err != nil {
			t.Fatalf("%s: unexpected error %v", tc.name, err)
		}
		if p.Retweeted == nil || !p.Retweeted.Unavailable || p.RuleType != RuleTypeForward {
			t.Fatalf("%s: expected unavailable retweeted origin, got %+v", tc.name, p.Retweeted)
		}
	}

	// 2. Retweet media attached on outer (video) + inner (images + duplicate video) deduplicated cleanly!
	retweetMediaJSON := `{
		"ok": 1,
		"idstr": "5000000000000020",
		"mblogid": "O0000000k",
		"text_raw": "看这个视频",
		"user": {"idstr": "1000000001", "screen_name": "转发者"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:5000000000000020",
			"media_info": {
				"playback_list": [
					{"meta": {"label": "mp4_720p", "quality_index": 720}, "play_info": {"url": "https://f.video.weibocdn.com/rt_outer.mp4", "mime": "video/mp4", "width": 1280, "height": 720}}
				]
			}
		},
		"retweeted_status": {
			"idstr": "5000000000000019",
			"mblogid": "O0000000j",
			"text_raw": "原视频微博",
			"user": {"idstr": "1000000002", "screen_name": "原作者"},
			"page_info": {
				"object_type": "video",
				"object_id": "1034:5000000000000020",
				"media_info": {
					"playback_list": [
						{"meta": {"label": "mp4_720p", "quality_index": 720}, "play_info": {"url": "https://f.video.weibocdn.com/rt_outer.mp4", "mime": "video/mp4", "width": 1280, "height": 720}}
					]
				}
			}
		}
	}`
	rtPost, err := client.ParseRawPostJSON([]byte(retweetMediaJSON))
	if err != nil {
		t.Fatalf("retweet media parse failed: %v", err)
	}
	effImgs, effVid := rtPost.EffectiveMedia()
	if len(effImgs) != 0 || effVid == nil || effVid.ObjectID != "1034:5000000000000020" {
		t.Fatalf("EffectiveMedia(retweet video) = (%d imgs, %+v)", len(effImgs), effVid)
	}

	// 3. Rich card degradation: article, vote, music, topic (no cover leak!), movie (no MP4!), live card (no MP4!).
	cards := []struct {
		name      string
		pageInfo  string
		wantKind  string
		wantCover bool
	}{
		{
			name:      "article",
			pageInfo:  `{"object_type":"article","page_title":"合成头条文章","page_desc":"摘要","page_url":"https://weibo.com/ttarticle/p/show?id=1","page_pic":"https://wx1.sinaimg.cn/large/art.jpg"}`,
			wantKind:  CardKindArticle,
			wantCover: true,
		},
		{
			name:      "vote",
			pageInfo:  `{"object_type":"vote","page_title":"合成投票","page_url":"https://vote.weibo.com/h5/index?vote_id=1"}`,
			wantKind:  CardKindVote,
			wantCover: false,
		},
		{
			name:      "music",
			pageInfo:  `{"object_type":"audio","page_title":"合成曲目","page_url":"https://weibo.com/music/1","page_pic":"https://wx1.sinaimg.cn/large/music.jpg"}`,
			wantKind:  CardKindMusic,
			wantCover: true,
		},
		{
			name:      "topic_no_cover_leak",
			pageInfo:  `{"object_type":"topic","page_title":"#合成超话#","page_url":"https://weibo.com/p/1008081","page_pic":"https://wx1.sinaimg.cn/large/topic_icon.jpg"}`,
			wantKind:  CardKindWebpage,
			wantCover: false,
		},
		{
			name:      "movie_not_mp4",
			pageInfo:  `{"type":"5","object_type":"movie","page_title":"合成电影","media_info":{"stream_url":"https://f.video.weibocdn.com/trailer.mp4"}}`,
			wantKind:  CardKindWebpage,
			wantCover: false,
		},
		{
			name:      "live_card_not_mp4",
			pageInfo:  `{"object_type":"live","object_id":"1022:2321325000000000000001","page_title":"合成直播间","page_url":"https://weibo.com/l/wblive/p/show/1022:2321325000000000000001","media_info":{"live_status":1,"stream_url":"https://live.video.weibocdn.com/live.flv"}}`,
			wantKind:  CardKindLive,
			wantCover: false,
		},
	}
	for _, tc := range cards {
		raw := fmt.Sprintf(`{"ok":1,"idstr":"5000000000000030","mblogid":"O0000000u","text_raw":"卡片测试","user":{"idstr":"1000000001","screen_name":"用户"},"page_info":%s}`, tc.pageInfo)
		p, err := client.ParseRawPostJSON([]byte(raw))
		if err != nil {
			t.Fatalf("%s parse error: %v", tc.name, err)
		}
		if p.Video != nil {
			t.Fatalf("%s MUST NOT populate Video (got %+v)", tc.name, p.Video)
		}
		if p.Card == nil || p.Card.Kind != tc.wantKind || !p.Card.Unsupported {
			t.Fatalf("%s card = %+v, want kind=%q unsupported=true", tc.name, p.Card, tc.wantKind)
		}
		if p.RuleType != RuleTypeWord {
			t.Fatalf("%s ruleType = %q, want word", tc.name, p.RuleType)
		}
		if tc.wantCover && p.Card.CoverURL == "" {
			t.Fatalf("%s expected CoverURL, got empty", tc.name)
		}
		if !tc.wantCover && p.Card.CoverURL != "" {
			t.Fatalf("%s leaked CoverURL: %q", tc.name, p.Card.CoverURL)
		}
	}
}

func TestGetPostRetweetOriginEnrichmentHoistedVideoDegradationAndHintUID(t *testing.T) {
	t.Parallel()
	var (
		showHits     atomic.Int32
		originShow   atomic.Int32
		nestedShow   atomic.Int32
		longTextHits atomic.Int32
	)
	mustMB := func(mid string) string {
		mb, err := MidToMblogID(mid)
		if err != nil {
			t.Fatalf("MidToMblogID(%q): %v", mid, err)
		}
		return mb
	}
	const (
		mid101 = "5000000000000101"
		mid201 = "5000000000000201"
		mid999 = "5000000000000999"
		mid102 = "5000000000000102"
		mid202 = "5000000000000202"
		mid103 = "5000000000000103"
		mid203 = "5000000000000203"
		mid104 = "5000000000000104"
		mid204 = "5000000000000204"
	)
	mb101, mb201, mb999 := mustMB(mid101), mustMB(mid201), mustMB(mid999)
	mb102, mb202 := mustMB(mid102), mustMB(mid202)
	mb103, mb203 := mustMB(mid103), mustMB(mid203)
	mb104, mb204 := mustMB(mid104), mustMB(mid204)

	longOver140 := strings.Repeat("这是一段超过一百四十字符但仍被微博截断的转发原微博正文内容测试，含话题与说明。", 4)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/statuses/show":
			showHits.Add(1)
			id := r.URL.Query().Get("id")
			switch id {
			case mb101: // Abbreviated retweet: missing pic_infos + pic_num=2 + isLongText (>140 runes), plus outer comment pic!
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1,
					"idstr": %q,
					"mblogid": %q,
					"created_at": "Sat Nov 21 16:00:00 +0800 2026",
					"text_raw": "外层转发评语",
					"user": {"idstr": "1000000001", "screen_name": "转发博主"},
					"pic_ids": ["outerpic1"],
					"pic_infos": {
						"outerpic1": {"pic_id": "outerpic1", "type": "pic", "largest": {"url": "https://wx1.sinaimg.cn/large/outerpic1.jpg", "width": 600, "height": 600}}
					},
					"retweeted_status": {
						"idstr": %q,
						"mblogid": %q,
						"created_at": "Sat Nov 21 12:00:00 +0800 2026",
						"isLongText": true,
						"text_raw": %q,
						"pic_num": 2,
						"pic_ids": ["origpic1", "origpic2"],
						"user": {"idstr": "1000000002", "screen_name": "原作者"}
					}
				}`, mid101, mb101, mid201, mb201, longOver140)))
			case mb201: // Full origin post (also has nested retweeted_status to prove SkipOriginFetch stops recursion!)
				originShow.Add(1)
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1,
					"idstr": %q,
					"mblogid": %q,
					"created_at": "Sat Nov 21 12:00:00 +0800 2026",
					"isLongText": true,
					"text_raw": "截断...",
					"longText": {"longTextContent": "补全后的完整原博长正文，包含全部细节。"},
					"user": {"idstr": "1000000002", "screen_name": "原作者", "avatar_hd": "https://tvax1.sinaimg.cn/public/orig.jpg"},
					"pic_num": 2,
					"pic_ids": ["origpic1", "origpic2"],
					"pic_infos": {
						"origpic1": {"pic_id": "origpic1", "type": "pic", "largest": {"url": "https://wx1.sinaimg.cn/large/origpic1.jpg", "width": 1200, "height": 900}},
						"origpic2": {"pic_id": "origpic2", "type": "livephoto", "largest": {"url": "https://wx1.sinaimg.cn/large/origpic2.jpg", "width": 1080, "height": 1440}, "video": "https://livephoto.us.sinaimg.cn/origpic2.mov?Expires=1999999999&ssig=SYNTHLP&KID=unistore,video"}
					},
					"retweeted_status": {
						"idstr": %q,
						"mblogid": %q,
						"pic_num": 3,
						"pic_ids": ["deep1", "deep2", "deep3"],
						"user": {"idstr": "1000000009", "screen_name": "更深层作者"}
					}
				}`, mid201, mb201, mid999, mb999)))
			case mb999:
				nestedShow.Add(1)
				_, _ = w.Write([]byte(fmt.Sprintf(`{"ok":1,"idstr":%q,"mblogid":%q,"text_raw":"deep","user":{"idstr":"1000000009","screen_name":"更深层作者"}}`, mid999, mb999)))
			case mb102: // Abbreviated video retweet (page_info without playback_list) -> fetches origin video post
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1,
					"idstr": %q,
					"mblogid": %q,
					"created_at": "Sat Nov 21 16:05:00 +0800 2026",
					"text_raw": "转发微博",
					"user": {"idstr": "1000000001", "screen_name": "转发博主"},
					"retweeted_status": {
						"idstr": %q,
						"mblogid": %q,
						"created_at": "Sat Nov 21 13:00:00 +0800 2026",
						"text_raw": "原视频简介",
						"user": {"idstr": "1000000003", "screen_name": "视频原作者"},
						"page_info": {"object_type": "video", "object_id": "1034:5000000000000202", "page_title": "原视频标题"}
					}
				}`, mid102, mb102, mid202, mb202)))
			case mb202:
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1,
					"idstr": %q,
					"mblogid": %q,
					"created_at": "Sat Nov 21 13:00:00 +0800 2026",
					"text_raw": "原视频完整说明文字",
					"user": {"idstr": "1000000003", "screen_name": "视频原作者"},
					"page_info": {
						"object_type": "video",
						"object_id": "1034:5000000000000202",
						"page_title": "高清原视频标题",
						"page_pic": "https://wx1.sinaimg.cn/large/vcover.jpg",
						"media_info": {
							"duration": 42,
							"playback_list": [
								{"meta": {"label": "mp4_1080p", "quality_index": 1080, "quality_label": "1080P"}, "play_info": {"url": "https://f.video.weibocdn.com/orig1080.mp4?Expires=1999999999&ssig=SYNTHVID&KID=unistore,video", "mime": "video/mp4", "width": 1920, "height": 1080, "video_codecs": "avc1.640028"}}
							]
						}
					}
				}`, mid202, mb202)))
			case mb103: // Longtext >140 runes on retweeted_status without inlined longText -> GetLongText called!
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1,
					"idstr": %q,
					"mblogid": %q,
					"text_raw": "转发长文",
					"user": {"idstr": "1000000001", "screen_name": "转发博主"},
					"retweeted_status": {
						"idstr": %q,
						"mblogid": %q,
						"isLongText": true,
						"text_raw": %q,
						"user": {"idstr": "1000000004", "screen_name": "长文原作者"}
					}
				}`, mid103, mb103, mid203, mb203, longOver140)))
			case mb104: // Abbreviated origin whose statuses/show returns unavailable (20101) -> graceful degrade!
				_, _ = w.Write([]byte(fmt.Sprintf(`{
					"ok": 1,
					"idstr": %q,
					"mblogid": %q,
					"text_raw": "转发不可拉取的原博",
					"user": {"idstr": "1000000001", "screen_name": "转发博主"},
					"retweeted_status": {
						"idstr": %q,
						"mblogid": %q,
						"text_raw": "内嵌简略原博文字",
						"pic_num": 2,
						"pic_ids": ["miss1", "miss2"],
						"user": {"idstr": "1000000005", "screen_name": "原博"}
					}
				}`, mid104, mb104, mid204, mb204)))
			case mb204:
				_, _ = w.Write([]byte(`{"ok": 0, "error_code": 20101, "msg": "抱歉，此微博已被作者删除"}`))
			}
		case "/ajax/statuses/longtext":
			longTextHits.Add(1)
			if r.URL.Query().Get("id") == mb203 {
				_, _ = w.Write([]byte(`{"ok":1,"data":{"longTextContent":"超过140字符截断后补全的完整原博长正文。"}}`))
			}
		case "/ajax/statuses/mymblog":
			_, _ = w.Write([]byte(fmt.Sprintf(`{
				"ok": 1,
				"data": {
					"total": 1,
					"since_id": "",
					"list": [{
						"idstr": %q,
						"mblogid": %q,
						"text_raw": "时间线里的简略转发",
						"user": {"idstr": "1000000001", "screen_name": "转发博主"},
						"retweeted_status": {
							"idstr": %q,
							"mblogid": %q,
							"text_raw": "简略原博",
							"mix_media_ids": ["m1", "m2"],
							"user": {"idstr": "1000000002", "screen_name": "原作者"}
						}
					}]
				}
			}`, mid101, mb101, mid201, mb201)))
		}
	}))
	defer srv.Close()

	client := newFastTestClient(t, srv.URL, newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_RT"))
	adapter := NewAdapter(client)

	// 1. Abbreviated retweet with missing pic_infos + >140 rune longtext -> enriched in 1 origin GetPost call, 0 nested recursion.
	p1, err := client.GetPost(context.Background(), mb101)
	if err != nil {
		t.Fatalf("GetPost(%s): %v", mb101, err)
	}
	if originShow.Load() != 1 || nestedShow.Load() != 0 {
		t.Fatalf("originShow=%d nestedShow=%d, want 1 and 0", originShow.Load(), nestedShow.Load())
	}
	if p1.OriginIncomplete || p1.Retweeted == nil || p1.Retweeted.Text != "补全后的完整原博长正文，包含全部细节。" || len(p1.Retweeted.Images) != 2 {
		t.Fatalf("unexpected enriched p1: incomplete=%v rt=%+v", p1.OriginIncomplete, p1.Retweeted)
	}
	effImgs, effVid, vidFromOrig := p1.EffectiveMediaWithOrigin()
	if len(effImgs) != 3 || effVid != nil || vidFromOrig {
		t.Fatalf("EffectiveMediaWithOrigin(p1) = (%d imgs, %+v, %v)", len(effImgs), effVid, vidFromOrig)
	}
	if effImgs[0].FromOrigin || !effImgs[1].FromOrigin || !effImgs[2].FromOrigin {
		t.Fatalf("FromOrigin flags = [%v, %v, %v], want [false, true, true]", effImgs[0].FromOrigin, effImgs[1].FromOrigin, effImgs[2].FromOrigin)
	}
	plan1, err := adapter.PlanDownloadFromPost(p1)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(p1): %v", err)
	}
	if plan1.OriginText != p1.Retweeted.Text || plan1.OriginAuthorUID != "1000000002" || len(plan1.Images) != 3 || plan1.Images[0].FromOrigin || !plan1.Images[1].FromOrigin {
		t.Fatalf("unexpected plan1 origin/media: %+v", plan1)
	}

	// 2. Abbreviated video retweet -> enriched origin video + VideoFromOrigin=true.
	p2, err := client.GetPost(context.Background(), mb102)
	if err != nil {
		t.Fatalf("GetPost(%s): %v", mb102, err)
	}
	if p2.Video != nil || p2.Retweeted == nil || p2.Retweeted.Video == nil || p2.Retweeted.Video.Selected == nil || p2.Retweeted.Video.Selected.ShortEdge != 1080 {
		t.Fatalf("expected enriched 1080P video on Retweeted only: outer=%+v rt=%+v", p2.Video, p2.Retweeted)
	}
	plan2, err := adapter.PlanDownloadFromPost(p2)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(p2): %v", err)
	}
	if plan2.Kind != "single_mp4" || !plan2.VideoFromOrigin || plan2.OriginVideoTitle != "高清原视频标题" || plan2.OriginText != "原视频完整说明文字" {
		t.Fatalf("unexpected plan2: kind=%q videoFromOrigin=%v originTitle=%q originText=%q", plan2.Kind, plan2.VideoFromOrigin, plan2.OriginVideoTitle, plan2.OriginText)
	}

	// 3. Longtext >140 runes on retweeted_status without inlined longText -> GetLongText expands it.
	p3, err := client.GetPost(context.Background(), mb103)
	if err != nil {
		t.Fatalf("GetPost(%s): %v", mb103, err)
	}
	if longTextHits.Load() != 1 || p3.Retweeted == nil || p3.Retweeted.Text != "超过140字符截断后补全的完整原博长正文。" || p3.OriginIncomplete {
		t.Fatalf("unexpected p3 longtext expansion: hits=%d incomplete=%v rt=%+v", longTextHits.Load(), p3.OriginIncomplete, p3.Retweeted)
	}

	// 4. Outer-hoisted retweet video normalized onto Retweeted.Video (never duplicated on outer).
	hoistedJSON := `{
		"ok": 1,
		"idstr": "5000000000000105",
		"mblogid": "O00000105",
		"text_raw": "外层挂了原视频",
		"user": {"idstr": "1000000001", "screen_name": "转发者"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:5000000000000105",
			"page_title": "挂在外层的原视频",
			"media_info": {"playback_list": [{"meta": {"label": "mp4_1080p", "quality_index": 1080}, "play_info": {"url": "https://f.video.weibocdn.com/hoisted.mp4", "mime": "video/mp4", "width": 1920, "height": 1080}}]}
		},
		"retweeted_status": {
			"idstr": "5000000000000205",
			"mblogid": "O00000205",
			"text_raw": "原微博正文",
			"user": {"idstr": "1000000002", "screen_name": "原作者"}
		}
	}`
	pHoist, err := client.ParseRawPostJSON([]byte(hoistedJSON))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(hoisted): %v", err)
	}
	if pHoist.Video != nil || pHoist.Retweeted == nil || pHoist.Retweeted.Video == nil || pHoist.Retweeted.Video.ObjectID != "1034:5000000000000105" {
		t.Fatalf("expected outer-hoisted video moved to Retweeted.Video: outer=%+v rt=%+v", pHoist.Video, pHoist.Retweeted)
	}

	// 5. Unavailable origin during enrichment degrades gracefully without failing outer GetPost.
	p4, err := client.GetPost(context.Background(), mb104)
	if err != nil {
		t.Fatalf("GetPost(%s) should degrade gracefully: %v", mb104, err)
	}
	if p4.Retweeted == nil || p4.Retweeted.Text != "内嵌简略原博文字" {
		t.Fatalf("degraded p4 lost embedded origin: %+v", p4.Retweeted)
	}

	// 6. GetUserPosts marks incomplete retweet OriginIncomplete=true with zero extra statuses/show calls.
	showsBefore := showHits.Load()
	page, err := client.GetUserPosts(context.Background(), UserPostsRequest{UID: "1000000001", Page: 1})
	if err != nil || len(page.Posts) != 1 {
		t.Fatalf("GetUserPosts = %+v err=%v", page, err)
	}
	if !page.Posts[0].OriginIncomplete || showHits.Load() != showsBefore {
		t.Fatalf("mymblog retweet OriginIncomplete=%v extraShows=%d", page.Posts[0].OriginIncomplete, showHits.Load()-showsBefore)
	}

	// 7. ResolveLink preserves HintAuthorUID from /<uid>/<mblogid>.
	resolved, err := client.ResolveLink(context.Background(), "https://weibo.com/1000000001/"+mb101)
	if err != nil {
		t.Fatalf("ResolveLink: %v", err)
	}
	if resolved.HintAuthorUID != "1000000001" || resolved.AuthorUID != "1000000001" {
		t.Fatalf("ResolveLink HintAuthorUID=%q AuthorUID=%q, want 1000000001", resolved.HintAuthorUID, resolved.AuthorUID)
	}
}

// Originals only (user request 2026-11-24): when the original fails, the
// recompressed bmiddle preview, the thumbnail and smaller tiers must never be
// offered as fallbacks.
func TestBuildImageAssetFallbacksAreFullResolutionOnly(t *testing.T) {
	t.Parallel()
	v := func(tier string, w, h int) *rawPicVariant {
		return &rawPicVariant{
			URL:    "https://wx1.sinaimg.cn/" + tier + "/SynthPid0001.jpg",
			Width:  json.RawMessage(strconv.Itoa(w)),
			Height: json.RawMessage(strconv.Itoa(h)),
		}
	}
	pi := &rawPicInfo{
		PicID:     "SynthPid0001",
		Type:      "pic",
		Thumbnail: v("orj360", 360, 540),
		BMiddle:   v("bmiddle", 440, 660),
		MW2000:    v("mw2000", 1333, 2000),
		Large:     v("large", 2048, 3072),
		Largest:   v("largest", 2048, 3072),
	}
	asset, ok := (&Client{}).buildImageAsset(1, "SynthPid0001", pi, nil)
	if !ok {
		t.Fatal("buildImageAsset returned !ok")
	}
	if !strings.Contains(asset.URL, "/largest/") {
		t.Fatalf("primary = %q, want the largest tier", asset.URL)
	}
	for _, fb := range asset.FallbackURLs {
		for _, bad := range []string{"/bmiddle/", "/orj360/", "/mw2000/"} {
			if strings.Contains(fb, bad) {
				t.Fatalf("fallback %q is a compressed or smaller tier; fallbacks=%v", fb, asset.FallbackURLs)
			}
		}
	}
	if len(asset.FallbackURLs) != 1 || !strings.Contains(asset.FallbackURLs[0], "/large/") {
		t.Fatalf("fallbacks = %v, want only the same-size /large/ tier", asset.FallbackURLs)
	}
}

func TestParseWeiboExternalLinkCardContentPromotionCoverAndZeroSignedSerialization(t *testing.T) {
	t.Parallel()
	client := NewClient(ClientOptions{MinInterval: -1, JitterMax: -1})
	adapter := NewAdapter(client)

	// 1. User profile card: empty page_title, content1->Title, content2->Desc,
	// pic_info signed avatar cover stays runtime-only (never serialized), label="微博主页".
	rawUserCard := `{
		"ok": 1,
		"idstr": "5000000000000301",
		"mblogid": "O00000301",
		"text_raw": "快来看看他的主页",
		"user": {"idstr": "1000000001", "screen_name": "测试用户"},
		"page_info": {
			"object_type": "webpage",
			"page_title": "",
			"page_desc": "",
			"content1": "合成博主昵称",
			"content2": "微博原创视频博主",
			"page_url": "https://weibo.com/u/7788990011",
			"pic_info": {
				"pic_big": {"url": "https://tvax3.sinaimg.cn/crop.0.0.100.100/synthavatar.jpg?KID=imgbed,tva&Expires=1800000000&ssig=synthsig"}
			}
		}
	}`
	p, err := client.ParseRawPostJSON([]byte(rawUserCard))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(user card): %v", err)
	}
	if p.Card == nil {
		t.Fatal("expected parsed RichCard")
	}
	if p.Card.Title != "合成博主昵称" || p.Card.Desc != "微博原创视频博主" || p.Card.Label != "微博主页" {
		t.Fatalf("unexpected user card fields: %+v", p.Card)
	}
	const wantSignedAvatar = "https://tvax3.sinaimg.cn/crop.0.0.100.100/synthavatar.jpg?KID=imgbed,tva&Expires=1800000000&ssig=synthsig"
	if p.Card.CoverURL != "" {
		t.Fatalf("signed avatar URL must NOT populate serialized CoverURL: %q", p.Card.CoverURL)
	}
	if p.Card.EffectiveCoverURL() != wantSignedAvatar {
		t.Fatalf("EffectiveCoverURL mutated signed cover path:\ngot:  %q\nwant: %q", p.Card.EffectiveCoverURL(), wantSignedAvatar)
	}
	// JSON serialization and post snapshot MUST NEVER contain signed query parameters.
	marshaled, err := json.Marshal(p.Card)
	testutil.NoError(t, err)
	if strings.Contains(string(marshaled), "ssig=") || strings.Contains(string(marshaled), "Expires=") {
		t.Fatalf("RichCard JSON leaked signed cover URL: %s", string(marshaled))
	}
	snap := buildPostSnapshot(p)
	if snap == nil || snap.Card == nil || snap.Card.CoverURL != "" || snap.Card.RuntimeCoverURL != "" {
		t.Fatalf("buildPostSnapshot must clear runtime/signed card cover: %+v", snap)
	}
	plan, err := adapter.PlanDownloadFromPost(p)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost: %v", err)
	}
	if len(plan.CoverURLs) != 1 || plan.CoverURLs[0] != wantSignedAvatar {
		t.Fatalf("PlanDownloadFromPost cover = %+v, want exact signed URL %q", plan.CoverURLs, wantSignedAvatar)
	}
	// Signed /orj480/ cover on wx*.sinaimg.cn must also preserve exact path without breaking signature.
	const signedOrj = "https://wx1.sinaimg.cn/orj480/synthsigned.jpg?Expires=1800000000&ssig=abc123"
	if got := promoteSinaimgPreviewToLarge(signedOrj, false); got != signedOrj {
		t.Fatalf("promoteSinaimgPreviewToLarge mutated signed /orj480/ URL:\ngot:  %q\nwant: %q", got, signedOrj)
	}

	// 2. Duplicate page_title == content1 falls back desc to content2; unsigned pic_info populates CoverURL.
	rawDup := `{
		"ok": 1,
		"idstr": "5000000000000302",
		"mblogid": "O00000302",
		"text_raw": "外链卡片",
		"user": {"idstr": "1000000001", "screen_name": "测试用户"},
		"page_info": {
			"object_type": "webpage",
			"page_title": "精选专栏",
			"content1": "精选专栏",
			"content2": "每日更新技术观察",
			"page_url": "https://example.com/column/1",
			"pic_info": {
				"pic_middle": {"url": "https://wx1.sinaimg.cn/orj480/synthcol.jpg"}
			}
		}
	}`
	p2, err := client.ParseRawPostJSON([]byte(rawDup))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(dup title): %v", err)
	}
	if p2.Card == nil || p2.Card.Title != "精选专栏" || p2.Card.Desc != "每日更新技术观察" || p2.Card.Label != "网页链接" {
		t.Fatalf("unexpected webpage card: %+v", p2.Card)
	}
	if p2.Card.CoverURL != "https://wx1.sinaimg.cn/large/synthcol.jpg" {
		t.Fatalf("unsigned pic_info cover = %q, want promoted large URL", p2.Card.CoverURL)
	}

	// 3. Topic card still NEVER leaks cover URL via page_pic or pic_info.
	rawTopic := `{
		"ok": 1,
		"idstr": "5000000000000303",
		"mblogid": "O00000303",
		"text_raw": "超话测试",
		"user": {"idstr": "1000000001", "screen_name": "测试用户"},
		"page_info": {
			"object_type": "topic",
			"page_title": "#合成超话#",
			"page_url": "https://weibo.com/p/1008081",
			"pic_info": {"pic_big": {"url": "https://wx1.sinaimg.cn/large/topic.jpg"}}
		}
	}`
	p3, err := client.ParseRawPostJSON([]byte(rawTopic))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(topic): %v", err)
	}
	if p3.Card == nil || p3.Card.CoverURL != "" || p3.Card.EffectiveCoverURL() != "" {
		t.Fatalf("topic card must never leak cover: %+v", p3.Card)
	}
}

func TestParseWeiboCardOffAllowlistCoverBlockedAndFallback(t *testing.T) {
	t.Parallel()
	client := NewClient(ClientOptions{MinInterval: -1, JitterMax: -1})
	adapter := NewAdapter(client)

	// Guardrail: DefaultWeiboMediaHosts must remain strictly sinaimg.cn + weibocdn.com with PublicRedirects=false.
	hosts := site.DefaultWeiboMediaHosts()
	if len(hosts) != 2 || hosts[0] != "sinaimg.cn" || hosts[1] != "weibocdn.com" {
		t.Fatalf("DefaultWeiboMediaHosts() = %v, want [sinaimg.cn weibocdn.com]", hosts)
	}
	if site.WeiboMediaTransport("", false).PublicRedirects {
		t.Fatal("WeiboMediaTransport.PublicRedirects must remain false")
	}

	// 1. Off-allowlist page_pic across webpage/article/music/live cards yields empty CoverURL,
	// empty RuntimeCoverURL, and empty PlanDownloadFromPost().CoverURLs.
	offAllowlistCases := []struct {
		name     string
		objType  string
		pageURL  string
		pagePic  string
		wantKind string
	}{
		{
			name:     "webpage_sinajs_face_icon",
			objType:  "webpage",
			pageURL:  "https://example.com/article/1",
			pagePic:  "https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png",
			wantKind: CardKindWebpage,
		},
		{
			name:     "webpage_conchfairy_default_gif",
			objType:  "webpage",
			pageURL:  "https://example.com/article/2",
			pagePic:  "https://conchfairy.sinajs.cn/chat/img/card_default.synth.gif",
			wantKind: CardKindWebpage,
		},
		{
			name:     "webpage_search_subcdn",
			objType:  "webpage",
			pageURL:  "https://example.com/article/3",
			pagePic:  "https://simg.s.weibo.com/zhisou/synth01.png",
			wantKind: CardKindWebpage,
		},
		{
			name:     "article_thirdparty_zhimg",
			objType:  "article",
			pageURL:  "https://card.weibo.com/article/m/show/id/2309400000000001",
			pagePic:  "https://pic1.zhimg.com/v2-synth_article.jpg",
			wantKind: CardKindArticle,
		},
		{
			name:     "music_thirdparty_hdslb",
			objType:  "music",
			pageURL:  "https://example.com/music/1",
			pagePic:  "https://i0.hdslb.com/bfs/article/synth_music.jpg",
			wantKind: CardKindMusic,
		},
		{
			name:     "live_thirdparty_host",
			objType:  "live",
			pageURL:  "https://weibo.com/l/wblive/p/show/1022:2321325000000000000001",
			pagePic:  "https://cdn.example.org/live_placeholder.jpg",
			wantKind: CardKindLive,
		},
	}
	for i, tc := range offAllowlistCases {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{
				"ok": 1,
				"idstr": "50000000000004%02d",
				"mblogid": "O000004%02d",
				"text_raw": "分享卡片 %s",
				"user": {"idstr": "1000000001", "screen_name": "测试用户"},
				"page_info": {
					"object_type": %q,
					"page_title": "合成外链标题",
					"page_desc": "合成摘要",
					"page_url": %q,
					"page_pic": %q
				}
			}`, i+1, i+1, tc.name, tc.objType, tc.pageURL, tc.pagePic)
			post, err := client.ParseRawPostJSON([]byte(raw))
			if err != nil {
				t.Fatalf("ParseRawPostJSON: %v", err)
			}
			if post.Card == nil || post.Card.Kind != tc.wantKind {
				t.Fatalf("card = %+v, want kind %q", post.Card, tc.wantKind)
			}
			if post.Card.CoverURL != "" || post.Card.RuntimeCoverURL != "" || post.Card.EffectiveCoverURL() != "" {
				t.Fatalf("off-allowlist page_pic leaked into card cover: %+v", post.Card)
			}
			plan, err := adapter.PlanDownloadFromPost(post)
			if err != nil {
				t.Fatalf("PlanDownloadFromPost: %v", err)
			}
			if len(plan.CoverURLs) != 0 {
				t.Fatalf("PlanDownloadFromPost.CoverURLs = %v, want empty", plan.CoverURLs)
			}
		})
	}

	// 2. Off-allowlist page_pic skips and falls through to valid sinaimg.cn pic_info.pic_big.
	rawFallbackPicInfo := `{
		"ok": 1,
		"idstr": "5000000000000420",
		"mblogid": "O00000420",
		"text_raw": "回退到合法 sinaimg 封面",
		"user": {"idstr": "1000000001", "screen_name": "测试用户"},
		"page_info": {
			"object_type": "webpage",
			"page_title": "合成文章",
			"page_url": "https://example.com/col/20",
			"page_pic": {"url": "https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png"},
			"pic_info": {
				"pic_big": {"url": "http://wx1.sinaimg.cn/orj480/synth_fallback.jpg"}
			}
		}
	}`
	pFallback, err := client.ParseRawPostJSON([]byte(rawFallbackPicInfo))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(fallback): %v", err)
	}
	const wantFallback = "https://wx1.sinaimg.cn/large/synth_fallback.jpg"
	if pFallback.Card == nil || pFallback.Card.CoverURL != wantFallback || pFallback.Card.RuntimeCoverURL != wantFallback {
		t.Fatalf("expected fallback to promoted sinaimg cover %q, got %+v", wantFallback, pFallback.Card)
	}
	planFB, err := adapter.PlanDownloadFromPost(pFallback)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(fallback): %v", err)
	}
	if len(planFB.CoverURLs) != 1 || planFB.CoverURLs[0] != wantFallback {
		t.Fatalf("fallback plan CoverURLs = %v, want [%q]", planFB.CoverURLs, wantFallback)
	}

	// 3. Off-allowlist page_pic falls through to signed tvax*.sinaimg.cn avatar cover
	//    (populates RuntimeCoverURL only, never serialized CoverURL).
	const wantSigned = "https://tvax3.sinaimg.cn/crop.0.0.100.100/synthfallback.jpg?KID=imgbed,tva&Expires=1800000000&ssig=synthsig2"
	rawFallbackSigned := `{
		"ok": 1,
		"idstr": "5000000000000421",
		"mblogid": "O00000421",
		"text_raw": "主页卡片回退到签名头像",
		"user": {"idstr": "1000000001", "screen_name": "测试用户"},
		"page_info": {
			"object_type": "webpage",
			"content1": "合成主页",
			"page_url": "https://weibo.com/u/7788990022",
			"page_pic": "https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png",
			"pic_info": {
				"pic_big": {"url": "` + wantSigned + `"}
			}
		}
	}`
	pSigned, err := client.ParseRawPostJSON([]byte(rawFallbackSigned))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(fallback signed): %v", err)
	}
	if pSigned.Card == nil || pSigned.Card.CoverURL != "" || pSigned.Card.EffectiveCoverURL() != wantSigned {
		t.Fatalf("signed fallback card cover mismatch: %+v", pSigned.Card)
	}
	planSigned, err := adapter.PlanDownloadFromPost(pSigned)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(fallback signed): %v", err)
	}
	if len(planSigned.CoverURLs) != 1 || planSigned.CoverURLs[0] != wantSigned {
		t.Fatalf("signed fallback plan CoverURLs = %v, want [%q]", planSigned.CoverURLs, wantSigned)
	}

	// 4. Adapter defense-in-depth: manually constructed Post with off-allowlist outer card cover
	//    must NOT populate CoverURLs, and should fall through to an allowed retweeted card cover.
	manualPost := &Post{
		Mid:          "5000000000000422",
		MblogID:      "O00000422",
		Author:       AuthorSummary{UID: "1000000001", ScreenName: "测试用户"},
		Text:         "手动构造转发卡片",
		CanonicalURL: "https://weibo.com/1000000001/O00000422",
		IsRetweet:    true,
		Card: &RichCard{
			Kind:            CardKindWebpage,
			Label:           "网页链接",
			Title:           "外层卡片",
			RuntimeCoverURL: "https://pic1.zhimg.com/v2-blocked.jpg",
		},
		Retweeted: &Post{
			Mid:    "5000000000000423",
			Author: AuthorSummary{UID: "1000000002", ScreenName: "原作者"},
			Card: &RichCard{
				Kind:            CardKindWebpage,
				Label:           "网页链接",
				Title:           "原博卡片",
				RuntimeCoverURL: "https://wx2.sinaimg.cn/large/synth_origin_ok.jpg",
			},
		},
	}
	planManual, err := adapter.PlanDownloadFromPost(manualPost)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(manual): %v", err)
	}
	if len(planManual.CoverURLs) != 1 || planManual.CoverURLs[0] != "https://wx2.sinaimg.cn/large/synth_origin_ok.jpg" {
		t.Fatalf("manual plan CoverURLs = %v, want origin sinaimg cover only", planManual.CoverURLs)
	}
	manualPost.Retweeted.Card.RuntimeCoverURL = "https://img.t.sinajs.cn/t6/style/images/face/face_card_longwb.png"
	planManualNone, err := adapter.PlanDownloadFromPost(manualPost)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(manual none): %v", err)
	}
	if len(planManualNone.CoverURLs) != 0 {
		t.Fatalf("manual plan with only off-allowlist covers = %v, want empty", planManualNone.CoverURLs)
	}
}

func TestGetPostLegacyMidAndShortMblogID(t *testing.T) {
	t.Parallel()
	const (
		legacyMid10       = "2010123456"
		legacyMB10        = "3f0w7e"
		legacyMid11       = "20110123456"
		legacyMB11        = "wr0w7e"
		legacyMidAllDigit = "1240000001" // MidToMblogID == "200001" (all digits)
		modernMid16       = "5000000000000001"
		modernMB9         = "O00000001"
		videoOID          = "1034:5000000000000111"
	)

	var lastShowID atomic.Value
	var lastLongTextID atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/statuses/show":
			id := r.URL.Query().Get("id")
			lastShowID.Store(id)
			switch id {
			case legacyMB10:
				_, _ = w.Write([]byte(`{"ok":1,"idstr":"` + legacyMid10 + `","mid":"` + legacyMid10 + `","mblogid":"` + legacyMB10 + `","created_at":"Mon Oct 18 12:00:00 +0800 2010","text_raw":"十位历史微博","user":{"idstr":"1000000001","screen_name":"合成博主"}}`))
			case legacyMB11:
				_, _ = w.Write([]byte(`{"ok":1,"idstr":"` + legacyMid11 + `","mid":"` + legacyMid11 + `","mblogid":"` + legacyMB11 + `","created_at":"Tue Jan 11 12:00:00 +0800 2011","text_raw":"十一位历史微博","user":{"idstr":"1000000001","screen_name":"合成博主"}}`))
			case legacyMidAllDigit:
				_, _ = w.Write([]byte(`{"ok":1,"idstr":"` + legacyMidAllDigit + `","mid":"` + legacyMidAllDigit + `","mblogid":"200001","created_at":"Tue Jan 12 12:00:00 +0800 2011","text_raw":"全数字编码历史微博","user":{"idstr":"1000000001","screen_name":"合成博主"}}`))
			case modernMB9:
				_, _ = w.Write([]byte(`{"ok":1,"idstr":"` + modernMid16 + `","mid":"` + modernMid16 + `","mblogid":"` + modernMB9 + `","created_at":"Sat Nov 21 15:00:00 +0800 2026","text_raw":"现代十六位微博","user":{"idstr":"1000000001","screen_name":"合成博主"}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "/ajax/statuses/longtext":
			lastLongTextID.Store(r.URL.Query().Get("id"))
			_, _ = w.Write([]byte(`{"ok":1,"data":{"longTextContent":"历史长微博全文"}}`))
		case "/tv/api/component":
			_, _ = w.Write([]byte(`{"code":"100000","data":{"Component_Play_Playinfo":{"mid":"` + legacyMid11 + `","title":"历史宿主视频","author":"合成博主","author_id":"1000000001","stream_url":"https://f.video.weibocdn.com/o0/legacy_host.mp4"}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	store := newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_LEGACY")
	client := newFastTestClient(t, srv.URL, store)

	cases := []struct {
		name         string
		input        string
		wantMid      string
		wantMblog    string
		wantShowID   string
		wantCanonURL string
	}{
		{name: "10_digit_mid", input: legacyMid10, wantMid: legacyMid10, wantMblog: legacyMB10, wantShowID: legacyMB10, wantCanonURL: "https://weibo.com/1000000001/" + legacyMB10},
		{name: "6_char_mblogid_10", input: legacyMB10, wantMid: legacyMid10, wantMblog: legacyMB10, wantShowID: legacyMB10, wantCanonURL: "https://weibo.com/1000000001/" + legacyMB10},
		{name: "11_digit_mid", input: legacyMid11, wantMid: legacyMid11, wantMblog: legacyMB11, wantShowID: legacyMB11, wantCanonURL: "https://weibo.com/1000000001/" + legacyMB11},
		{name: "6_char_mblogid_11", input: legacyMB11, wantMid: legacyMid11, wantMblog: legacyMB11, wantShowID: legacyMB11, wantCanonURL: "https://weibo.com/1000000001/" + legacyMB11},
		{name: "all_digit_mblogid_uses_numeric_mid", input: legacyMidAllDigit, wantMid: legacyMidAllDigit, wantMblog: "200001", wantShowID: legacyMidAllDigit, wantCanonURL: "https://weibo.com/1000000001/" + legacyMidAllDigit},
		{name: "16_digit_mid", input: modernMid16, wantMid: modernMid16, wantMblog: modernMB9, wantShowID: modernMB9, wantCanonURL: "https://weibo.com/1000000001/" + modernMB9},
		{name: "9_char_mblogid", input: modernMB9, wantMid: modernMid16, wantMblog: modernMB9, wantShowID: modernMB9, wantCanonURL: "https://weibo.com/1000000001/" + modernMB9},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lastShowID.Store("")
			post, err := client.GetPost(context.Background(), tc.input)
			if err != nil {
				t.Fatalf("GetPost(%q) unexpected error: %v", tc.input, err)
			}
			gotShowID, _ := lastShowID.Load().(string)
			if gotShowID != tc.wantShowID {
				t.Fatalf("statuses/show id = %q, want %q", gotShowID, tc.wantShowID)
			}
			if post.Mid != tc.wantMid || post.MblogID != tc.wantMblog {
				t.Fatalf("post = (mid=%q, mblogid=%q), want (%q, %q)", post.Mid, post.MblogID, tc.wantMid, tc.wantMblog)
			}
			if post.CanonicalURL != tc.wantCanonURL {
				t.Fatalf("CanonicalURL = %q, want %q", post.CanonicalURL, tc.wantCanonURL)
			}
		})
	}

	// GetLongText converts 11-digit legacy mid to its 6-char mblogid.
	lastLongTextID.Store("")
	lt, err := client.GetLongText(context.Background(), legacyMid11)
	if err != nil {
		t.Fatalf("GetLongText(%q) unexpected error: %v", legacyMid11, err)
	}
	gotLongTextID, _ := lastLongTextID.Load().(string)
	if gotLongTextID != legacyMB11 || lt.LongTextContent != "历史长微博全文" {
		t.Fatalf("GetLongText = (id=%q, text=%q), want (%q, 历史长微博全文)", gotLongTextID, lt.LongTextContent, legacyMB11)
	}

	// GetVideo preserves an 11-digit legacy host mid and resolves its host post.
	vr, err := client.GetVideo(context.Background(), videoOID)
	if err != nil {
		t.Fatalf("GetVideo(%q) unexpected error: %v", videoOID, err)
	}
	if vr.HostMid != legacyMid11 || vr.HostPost == nil || vr.HostPost.Mid != legacyMid11 {
		t.Fatalf("GetVideo host resolution = (HostMid=%q, HostPost=%+v), want %q", vr.HostMid, vr.HostPost, legacyMid11)
	}

	// Numeric UIDs / <10-digit pure numbers must be rejected locally as bad_request.
	for _, bad := range []string{"123456", "123456789", "0123456789", "0w0001", "FXsk0001"} {
		lastShowID.Store("")
		if _, err := client.GetPost(context.Background(), bad); !site.IsKind(err, site.ErrKindBadRequest) {
			t.Fatalf("GetPost(%q) err = %v, want bad_request", bad, err)
		}
		if got, _ := lastShowID.Load().(string); got != "" {
			t.Fatalf("GetPost(%q) unexpectedly called statuses/show with id=%q", bad, got)
		}
	}
}

func TestAllDigitMblogIDRetweetOriginAndLongTextSafety(t *testing.T) {
	t.Parallel()
	const (
		// 10-digit legacy mid whose canonical Base62 mblogid is 6 all-digit chars ("200001").
		mid6DigitMB = "1240000001"
		mb6Digits   = "200001"
		// 16-digit future mid whose canonical Base62 mblogid is 10 all-digit chars ("1000010001").
		mid10DigitMB = "6200000010000001"
		mb10Digits   = "1000010001"
		// Distinct outer retweet posts referencing the two all-digit-mblogid origins above.
		outerMidA = "5000000000000901"
		outerMidB = "5000000000000902"
	)
	outerMBA, err := MidToMblogID(outerMidA)
	if err != nil {
		t.Fatalf("MidToMblogID(outerMidA): %v", err)
	}
	outerMBB, err := MidToMblogID(outerMidB)
	if err != nil {
		t.Fatalf("MidToMblogID(outerMidB): %v", err)
	}

	var (
		mu           sync.Mutex
		showQueries  []string
		longQueries  []string
		longReferers []string
		showReferers []string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		id := r.URL.Query().Get("id")
		mu.Lock()
		switch r.URL.Path {
		case "/ajax/statuses/show":
			showQueries = append(showQueries, id)
			showReferers = append(showReferers, r.Header.Get("Referer"))
		case "/ajax/statuses/longtext":
			longQueries = append(longQueries, id)
			longReferers = append(longReferers, r.Header.Get("Referer"))
		}
		mu.Unlock()

		switch r.URL.Path {
		case "/ajax/statuses/show":
			switch id {
			case outerMBA:
				// Retweet of mid6DigitMB with missing pic_infos -> triggers origin GetPost.
				_, _ = w.Write([]byte(`{
					"ok": 1,
					"idstr": "` + outerMidA + `",
					"mblogid": "` + outerMBA + `",
					"created_at": "Sat Nov 21 15:00:00 +0800 2026",
					"text_raw": "转发6位全数字mblogid原博",
					"user": {"idstr": "1000000001", "screen_name": "外层博主"},
					"retweeted_status": {
						"idstr": "` + mid6DigitMB + `",
						"mblogid": "` + mb6Digits + `",
						"created_at": "Tue Jan 12 12:00:00 +0800 2011",
						"text_raw": "原博6位全数字编码",
						"pic_num": 1,
						"pic_ids": ["orig_6dig_pic"],
						"user": {"idstr": "1000000002", "screen_name": "原作者A"}
					}
				}`))
			case mid6DigitMB:
				_, _ = w.Write([]byte(`{
					"ok": 1,
					"idstr": "` + mid6DigitMB + `",
					"mblogid": "` + mb6Digits + `",
					"created_at": "Tue Jan 12 12:00:00 +0800 2011",
					"text_raw": "原博6位全数字编码完整版",
					"user": {"idstr": "1000000002", "screen_name": "原作者A"},
					"pic_ids": ["orig_6dig_pic"],
					"pic_infos": {
						"orig_6dig_pic": {"pic_id": "orig_6dig_pic", "type": "pic", "largest": {"url": "https://wx1.sinaimg.cn/large/orig_6dig_pic.jpg", "width": 800, "height": 600}}
					}
				}`))
			case outerMBB:
				// Retweet of mid10DigitMB with missing pic_infos -> must fetch mid10DigitMB, NEVER 1000010001!
				_, _ = w.Write([]byte(`{
					"ok": 1,
					"idstr": "` + outerMidB + `",
					"mblogid": "` + outerMBB + `",
					"created_at": "Sat Nov 21 15:05:00 +0800 2026",
					"text_raw": "转发10位全数字mblogid原博",
					"user": {"idstr": "1000000001", "screen_name": "外层博主"},
					"retweeted_status": {
						"idstr": "` + mid10DigitMB + `",
						"mblogid": "` + mb10Digits + `",
						"created_at": "Sat Nov 21 12:00:00 +0800 2026",
						"text_raw": "原博10位全数字编码",
						"pic_num": 1,
						"pic_ids": ["orig_10dig_pic"],
						"user": {"idstr": "1000000003", "screen_name": "原作者B"}
					}
				}`))
			case mid10DigitMB:
				// Also truncated longtext so direct GetPost(mid10DigitMB) exercises outer longtext fetch.
				_, _ = w.Write([]byte(`{
					"ok": 1,
					"idstr": "` + mid10DigitMB + `",
					"mblogid": "` + mb10Digits + `",
					"created_at": "Sat Nov 21 12:00:00 +0800 2026",
					"isLongText": true,
					"text_raw": "截断正文...全文",
					"user": {"idstr": "1000000003", "screen_name": "原作者B"},
					"pic_ids": ["orig_10dig_pic"],
					"pic_infos": {
						"orig_10dig_pic": {"pic_id": "orig_10dig_pic", "type": "pic", "largest": {"url": "https://wx1.sinaimg.cn/large/orig_10dig_pic.jpg", "width": 1000, "height": 800}}
					}
				}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		case "/ajax/statuses/longtext":
			switch id {
			case mid6DigitMB:
				_, _ = w.Write([]byte(`{"ok":1,"data":{"longTextContent":"6位全数字mblogid完整长文"}}`))
			case mid10DigitMB:
				_, _ = w.Write([]byte(`{"ok":1,"data":{"longTextContent":"10位全数字mblogid完整长文"}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	store := newTestWeiboStore(t, "SUB=SYNTHETIC_SUB_ALLDIGIT_MB")
	client := newFastTestClient(t, srv.URL, store)

	// 1. Retweet origin with 6-digit all-digit mblogid ("200001") enriches via numeric mid ("1240000001").
	postA, err := client.GetPost(context.Background(), outerMidA)
	if err != nil {
		t.Fatalf("GetPost(outerMidA): %v", err)
	}
	if postA.OriginIncomplete || postA.Retweeted == nil || postA.Retweeted.Mid != mid6DigitMB || len(postA.Retweeted.Images) != 1 {
		t.Fatalf("postA origin enrichment failed: incomplete=%v rt=%+v", postA.OriginIncomplete, postA.Retweeted)
	}

	// 2. Retweet origin with 10-digit all-digit mblogid ("1000010001") enriches via 16-digit mid ("6200000010000001"),
	//    NEVER misresolving "1000010001" as a different 10-digit legacy post, and expands longtext without double-encoding!
	postB, err := client.GetPost(context.Background(), outerMidB)
	if err != nil {
		t.Fatalf("GetPost(outerMidB): %v", err)
	}
	if postB.OriginIncomplete || postB.Retweeted == nil || postB.Retweeted.Mid != mid10DigitMB ||
		len(postB.Retweeted.Images) != 1 || postB.Retweeted.Text != "10位全数字mblogid完整长文" {
		t.Fatalf("postB origin enrichment failed: incomplete=%v rt=%+v", postB.OriginIncomplete, postB.Retweeted)
	}

	// 3. Direct GetLongText with all-digit-mblogid mids sends numeric mid (never "200001", "1000010001", or "1C02Bj").
	lt6, err := client.GetLongText(context.Background(), mid6DigitMB)
	if err != nil || lt6.LongTextContent != "6位全数字mblogid完整长文" {
		t.Fatalf("GetLongText(mid6DigitMB) = (%+v, %v)", lt6, err)
	}
	lt10, err := client.GetLongText(context.Background(), mid10DigitMB)
	if err != nil || lt10.LongTextContent != "10位全数字mblogid完整长文" {
		t.Fatalf("GetLongText(mid10DigitMB) = (%+v, %v)", lt10, err)
	}
	if _, err := client.GetLongText(context.Background(), "123456"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("GetLongText(123456) err = %v, want bad_request", err)
	}

	// 4. EnrichLongText with all-digit mblogids on both outer & retweet posts sends numeric mids and safe referers.
	mu.Lock()
	longQueries = nil
	longReferers = nil
	mu.Unlock()
	enriched, err := client.EnrichLongText(context.Background(), Post{
		Mid:        mid10DigitMB,
		MblogID:    mb10Digits,
		Author:     AuthorSummary{UID: "1000000003"},
		IsLongText: true,
		Retweeted: &Post{
			Mid:        mid6DigitMB,
			MblogID:    mb6Digits,
			Author:     AuthorSummary{UID: "1000000002"},
			IsLongText: true,
		},
	})
	if err != nil {
		t.Fatalf("EnrichLongText: %v", err)
	}
	if enriched.Text != "10位全数字mblogid完整长文" || enriched.Retweeted == nil || enriched.Retweeted.Text != "6位全数字mblogid完整长文" {
		t.Fatalf("EnrichLongText result mismatch: outer=%q rt=%+v", enriched.Text, enriched.Retweeted)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(longQueries) != 2 || longQueries[0] != mid10DigitMB || longQueries[1] != mid6DigitMB {
		t.Fatalf("EnrichLongText query ids = %v, want [%s %s]", longQueries, mid10DigitMB, mid6DigitMB)
	}
	wantRef0 := "https://weibo.com/1000000003/" + mid10DigitMB
	wantRef1 := "https://weibo.com/1000000002/" + mid6DigitMB
	if len(longReferers) != 2 || longReferers[0] != wantRef0 || longReferers[1] != wantRef1 {
		t.Fatalf("EnrichLongText referers = %v, want [%s %s]", longReferers, wantRef0, wantRef1)
	}
	for _, qid := range showQueries {
		if qid == mb6Digits || qid == mb10Digits || qid == "1C02Bj" {
			t.Fatalf("statuses/show received ambiguous/double-encoded id %q (all=%v)", qid, showQueries)
		}
	}
	for _, ref := range showReferers {
		if strings.HasSuffix(ref, "/"+mb6Digits) || strings.HasSuffix(ref, "/"+mb10Digits) {
			t.Fatalf("statuses/show Referer used ambiguous all-digit mblogid: %q", ref)
		}
	}
}

func TestParseWeiboHLSOnlyLiveReplayStreams(t *testing.T) {
	t.Parallel()
	client := NewClient(ClientOptions{MinInterval: -1, JitterMax: -1})
	adapter := NewAdapter(client)

	// 1. Ended wblive live replay exposing only .m3u8 in replay_hd / stream_url / stream_url_hd
	//    must NOT select any progressive stream; it marks Video.HLSOnly=true and emits Kind="hls_only".
	rawLiveReplay := `{
		"ok": 1,
		"idstr": "5000000000000901",
		"mblogid": "O00000901",
		"text_raw": "直播回放测试正文",
		"user": {"idstr": "1000000001", "screen_name": "合成主播"},
		"page_info": {
			"object_type": "video",
			"type": "11",
			"object_id": "1022:2321325000000000000901",
			"page_title": "合成直播回放标题",
			"page_pic": "https://wx1.sinaimg.cn/orj480/synth_replay_cover.jpg",
			"media_info": {
				"live_status": 2,
				"duration": 6240,
				"replay_hd": "https://live.video.weibocdn.com/synth/replay_hd.m3u8",
				"stream_url_hd": "https://live.video.weibocdn.com/synth/live?format=hls",
				"stream_url": "https://live.video.weibocdn.com/synth/replay_sd.m3u"
			}
		}
	}`
	pReplay, err := client.ParseRawPostJSON([]byte(rawLiveReplay))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(live replay): %v", err)
	}
	if pReplay.Card != nil {
		t.Fatalf("live replay should produce VideoAsset(HLSOnly), not RichCard: %+v", pReplay.Card)
	}
	if pReplay.Video == nil || !pReplay.Video.HLSOnly || pReplay.Video.Selected != nil || len(pReplay.Video.Streams) != 0 {
		t.Fatalf("live replay Video = %+v, want HLSOnly=true with Selected=nil and 0 streams", pReplay.Video)
	}
	if pReplay.MediaIncomplete {
		t.Fatalf("HLS-only live replay must not be marked MediaIncomplete")
	}
	if pReplay.RuleType != RuleTypeVideo || pReplay.Video.DurationSec != 6240 || pReplay.Video.CoverURL != "https://wx1.sinaimg.cn/large/synth_replay_cover.jpg" {
		t.Fatalf("live replay metadata mismatch: rule=%q video=%+v", pReplay.RuleType, pReplay.Video)
	}
	effImgs, effVid, vidFromOrig := pReplay.EffectiveMediaWithOrigin()
	if len(effImgs) != 0 || effVid == nil || !effVid.HLSOnly || vidFromOrig {
		t.Fatalf("EffectiveMediaWithOrigin(live replay) = (%d imgs, %+v, fromOrig=%v)", len(effImgs), effVid, vidFromOrig)
	}
	planReplay, err := adapter.PlanDownloadFromPost(pReplay)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(live replay): %v", err)
	}
	if planReplay.Kind != "hls_only" || len(planReplay.VideoURLs) != 0 || len(planReplay.CoverURLs) != 1 || planReplay.DurationSec != 6240 {
		t.Fatalf("PlanDownloadFromPost(live replay) = (kind=%q vids=%v covers=%v dur=%d)", planReplay.Kind, planReplay.VideoURLs, planReplay.CoverURLs, planReplay.DurationSec)
	}

	// 2. playback_list / urls / video_details with only .m3u8 / .flv / HLS MIME or protocol -> HLSOnly.
	rawPlaybackHLS := `{
		"ok": 1,
		"idstr": "5000000000000902",
		"mblogid": "O00000902",
		"text_raw": "仅分段流列表",
		"user": {"idstr": "1000000001", "screen_name": "合成主播"},
		"page_info": {
			"object_type": "video",
			"object_id": "1022:2321325000000000000902",
			"page_pic": "https://wx2.sinaimg.cn/large/synth_hls_pb.jpg",
			"urls": {
				"hls_hd": "https://f.video.weibocdn.com/synth/list_hd.m3u8",
				"flv_sd": "https://f.video.weibocdn.com/synth/list_sd.flv"
			},
			"media_info": {
				"duration": 120,
				"playback_list": [
					{
						"meta": {"label": "hls_1080p", "quality_index": 1080},
						"play_info": {
							"mime": "application/vnd.apple.mpegurl",
							"protocol": "hls",
							"url": "https://f.video.weibocdn.com/synth/pb_1080p.m3u8"
						}
					},
					{
						"meta": {"label": "mp4_disguised_m3u8", "quality_index": 720},
						"play_info": {
							"mime": "video/mp4",
							"protocol": "general",
							"url": "https://f.video.weibocdn.com/synth/pb_720p.m3u8?variant=1"
						}
					}
				],
				"video_details": [
					{
						"label": "detail_flv",
						"url": "https://f.video.weibocdn.com/synth/detail.flv"
					}
				]
			}
		}
	}`
	pPBHLS, err := client.ParseRawPostJSON([]byte(rawPlaybackHLS))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(playback HLS): %v", err)
	}
	if pPBHLS.Video == nil || !pPBHLS.Video.HLSOnly || pPBHLS.Video.Selected != nil {
		t.Fatalf("playback HLS Video = %+v, want HLSOnly=true and Selected=nil", pPBHLS.Video)
	}
	planPBHLS, err := adapter.PlanDownloadFromPost(pPBHLS)
	if err != nil || planPBHLS.Kind != "hls_only" || len(planPBHLS.VideoURLs) != 0 {
		t.Fatalf("PlanDownloadFromPost(playback HLS) = (kind=%q vids=%v, err=%v)", planPBHLS.Kind, planPBHLS.VideoURLs, err)
	}

	// 3. Mixed .m3u8 + progressive .mp4 -> rejects .m3u8 and selects progressive .mp4.
	rawMixed := `{
		"ok": 1,
		"idstr": "5000000000000903",
		"mblogid": "O00000903",
		"text_raw": "混合流优先 MP4",
		"user": {"idstr": "1000000001", "screen_name": "合成主播"},
		"page_info": {
			"object_type": "video",
			"object_id": "1034:5000000000000903",
			"media_info": {
				"duration": 65,
				"replay_hd": "https://live.video.weibocdn.com/synth/mixed_replay.m3u8",
				"mp4_720p_mp4": "https://f.video.weibocdn.com/synth/mixed_720p.mp4"
			}
		}
	}`
	pMixed, err := client.ParseRawPostJSON([]byte(rawMixed))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(mixed): %v", err)
	}
	if pMixed.Video == nil || pMixed.Video.HLSOnly || pMixed.Video.Selected == nil || pMixed.Video.Selected.URL != "https://f.video.weibocdn.com/synth/mixed_720p.mp4" {
		t.Fatalf("mixed stream Video = %+v, want progressive mp4 selected", pMixed.Video)
	}
	if len(pMixed.Video.Streams) != 1 {
		t.Fatalf("expected .m3u8 filtered leaving 1 MP4 stream, got %+v", pMixed.Video.Streams)
	}
	planMixed, err := adapter.PlanDownloadFromPost(pMixed)
	if err != nil || planMixed.Kind != "single_mp4" || len(planMixed.VideoURLs) != 1 {
		t.Fatalf("PlanDownloadFromPost(mixed) = (kind=%q vids=%v err=%v)", planMixed.Kind, planMixed.VideoURLs, err)
	}

	// 4. mix_media_info with image + HLS-only video -> emits MediaRole="hls_only" with 0 VideoURLs.
	rawMixMedia := `{
		"ok": 1,
		"idstr": "5000000000000904",
		"mblogid": "O00000904",
		"text_raw": "图文混排含仅 HLS 视频",
		"user": {"idstr": "1000000001", "screen_name": "合成博主"},
		"mix_media_info": {
			"items": [
				{
					"type": "pic",
					"id": "pic_mix_01",
					"data": {
						"pic_id": "pic_mix_01",
						"largest": {"url": "https://wx1.sinaimg.cn/large/pic_mix_01.jpg", "width": 800, "height": 600}
					}
				},
				{
					"type": "video",
					"id": "1022:2321325000000000000904",
					"data": {
						"object_id": "1022:2321325000000000000904",
						"page_pic": "https://wx2.sinaimg.cn/large/mix_vid_cover.jpg",
						"media_info": {
							"duration": 90,
							"replay_hd": "https://live.video.weibocdn.com/synth/mix_only.m3u8"
						}
					}
				}
			]
		}
	}`
	pMixMedia, err := client.ParseRawPostJSON([]byte(rawMixMedia))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(mix_media HLS): %v", err)
	}
	if pMixMedia.MediaIncomplete || len(pMixMedia.Images) != 2 || !pMixMedia.Images[1].HLSOnly || pMixMedia.Images[1].Kind != MediaKindVideo {
		t.Fatalf("mix_media HLS parsed = (incomplete=%v imgs=%+v)", pMixMedia.MediaIncomplete, pMixMedia.Images)
	}
	planMixMedia, err := adapter.PlanDownloadFromPost(pMixMedia)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(mix_media HLS): %v", err)
	}
	if planMixMedia.Kind != "image_note" || len(planMixMedia.Images) != 2 ||
		planMixMedia.Images[1].MediaRole != "hls_only" || len(planMixMedia.Images[1].VideoURLs) != 0 || len(planMixMedia.Images[1].ImageURLs) != 1 {
		t.Fatalf("planMixMedia = (kind=%q imgs=%+v)", planMixMedia.Kind, planMixMedia.Images)
	}

	// 5. Retweet of an HLS-only live replay preserves OriginIncomplete=false and emits Kind="hls_only" with VideoFromOrigin=true.
	rawRTHLS := `{
		"ok": 1,
		"idstr": "5000000000000905",
		"mblogid": "O00000905",
		"text_raw": "转发直播回放",
		"user": {"idstr": "1000000002", "screen_name": "合成转发者"},
		"retweeted_status": {
			"idstr": "5000000000000901",
			"mblogid": "O00000901",
			"text_raw": "原帖直播回放",
			"user": {"idstr": "1000000001", "screen_name": "合成主播"},
			"page_info": {
				"object_type": "video",
				"object_id": "1022:2321325000000000000901",
				"page_pic": "https://wx1.sinaimg.cn/large/synth_rt_replay.jpg",
				"media_info": {
					"duration": 3600,
					"replay_hd": "https://live.video.weibocdn.com/synth/rt_replay.m3u8"
				}
			}
		}
	}`
	pRTHLS, err := client.ParseRawPostJSON([]byte(rawRTHLS))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(retweet HLS): %v", err)
	}
	if pRTHLS.OriginIncomplete {
		t.Fatalf("retweet of HLS-only replay must not set OriginIncomplete=true")
	}
	planRTHLS, err := adapter.PlanDownloadFromPost(pRTHLS)
	if err != nil || planRTHLS.Kind != "hls_only" || !planRTHLS.VideoFromOrigin || len(planRTHLS.VideoURLs) != 0 {
		t.Fatalf("PlanDownloadFromPost(retweet HLS) = (kind=%q fromOrig=%v vids=%v err=%v)", planRTHLS.Kind, planRTHLS.VideoFromOrigin, planRTHLS.VideoURLs, err)
	}

	// 6. Direct component / video_details helpers reject .m3u8/.m3u/.flv and query markers while keeping MP4.
	comp := parseComponentVideoStreams(map[string]string{
		"1080P HLS": "https://f.video.weibocdn.com/synth/comp_1080.m3u8",
		"720P FLV":  "https://f.video.weibocdn.com/synth/comp_720.flv",
		"720P QRY":  "https://f.video.weibocdn.com/synth/play?format=m3u8",
		"480P MP4":  "https://f.video.weibocdn.com/synth/comp_480.mp4",
	}, "https://f.video.weibocdn.com/synth/fallback_hd.m3u8", "https://f.video.weibocdn.com/synth/fallback_sd.flv", 30, StreamSelectOptions{}, false)
	if len(comp) != 1 || comp[0].URL != "https://f.video.weibocdn.com/synth/comp_480.mp4" {
		t.Fatalf("parseComponentVideoStreams = %+v, want only comp_480.mp4", comp)
	}
	compHLSOnly, compSkipped := parseComponentVideoStreamsWithStatus(
		map[string]string{"HD": "https://f.video.weibocdn.com/synth/only.m3u8"},
		"https://f.video.weibocdn.com/synth/only_hd.m3u",
		"https://f.video.weibocdn.com/synth/only_sd.flv",
		30, StreamSelectOptions{}, false,
	)
	if len(compHLSOnly) != 0 || !compSkipped {
		t.Fatalf("parseComponentVideoStreamsWithStatus(HLS-only) = (%+v, skipped=%v), want (nil, true)", compHLSOnly, compSkipped)
	}

	// 7. Off-allowlist external .flv/.m3u8 video embed still degrades to external link RichCard (not HLSOnly).
	rawExternal := `{
		"ok": 1,
		"idstr": "5000000000000906",
		"mblogid": "O00000906",
		"text_raw": "外站视频卡片",
		"user": {"idstr": "1000000001", "screen_name": "合成用户"},
		"page_info": {
			"object_type": "video",
			"object_id": "2017607:external906",
			"page_title": "外站旧视频",
			"page_url": "https://example.org/watch/906",
			"media_info": {
				"stream_url": "https://video.example.org/legacy/906.flv"
			}
		}
	}`
	pExt, err := client.ParseRawPostJSON([]byte(rawExternal))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(external flv): %v", err)
	}
	if pExt.Video != nil || pExt.Card == nil || pExt.Card.Kind != CardKindWebpage || pExt.Card.Label != "外部视频链接" {
		t.Fatalf("external flv should degrade to external webpage card, got video=%+v card=%+v", pExt.Video, pExt.Card)
	}
}

func TestParseWeiboLiveReplayVideoMP2TAndHLSURLRankingZeroJSONLeak(t *testing.T) {
	t.Parallel()
	client := NewClient(ClientOptions{MinInterval: -1, JitterMax: -1})
	adapter := NewAdapter(client)

	// Shape observed in ACT-035: object_id 1042211: replay with playback_list[0] carrying
	// mime="video/mp2t", protocol="general", HTTPS .m3u8 on live.video.weibocdn.com, plus
	// http:// legacy media_info .m3u8 fields and an .flv entry that must be excluded from HLSURLs.
	raw := `{
		"ok": 1,
		"idstr": "5000000000000911",
		"mblogid": "O00000911",
		"text_raw": "直播回放实测结构测试",
		"user": {"idstr": "1000000001", "screen_name": "合成主播"},
		"page_info": {
			"object_type": "video",
			"type": "11",
			"object_id": "1042211:synth911",
			"page_title": "合成直播回放",
			"page_pic": "https://wx1.sinaimg.cn/orj480/synth_911.jpg",
			"media_info": {
				"duration": 6243,
				"mp4_720p_mp4": "http://live.video.weibocdn.com/synth/legacy_720p.m3u8?Expires=1900000000&ssig=LEGACY_SECRET",
				"stream_url": "http://live.video.weibocdn.com/synth/legacy_sd.m3u8?Expires=1900000000&ssig=SD_SECRET",
				"h265_mp4_ld": "http://live.video.weibocdn.com/synth/legacy_flv.flv?ssig=FLV_SECRET",
				"playback_list": [
					{
						"meta": {"label": "mp4_720p", "quality_index": 720, "quality_label": "720p"},
						"play_info": {
							"mime": "video/mp2t",
							"protocol": "general",
							"width": 720,
							"height": 1280,
							"duration": 6243,
							"url": "https://live.video.weibocdn.com/synth/pb_720p.m3u8?Expires=1900000000&ssig=PB_SECRET_TOKEN"
						}
					}
				]
			}
		}
	}`
	post, err := client.ParseRawPostJSON([]byte(raw))
	if err != nil {
		t.Fatalf("ParseRawPostJSON(1042211 replay): %v", err)
	}
	if post.Video == nil || !post.Video.HLSOnly || post.Video.Selected != nil {
		t.Fatalf("Video = %+v, want HLSOnly=true Selected=nil", post.Video)
	}
	if len(post.Video.HLSURLs) < 3 {
		t.Fatalf("expected >=3 ranked HLSURLs, got %+v", post.Video.HLSURLs)
	}
	if !strings.HasPrefix(post.Video.HLSURLs[0], "https://live.video.weibocdn.com/synth/pb_720p.m3u8") {
		t.Fatalf("expected playback_list video/mp2t .m3u8 ranked first, got %+v", post.Video.HLSURLs)
	}
	for _, u := range post.Video.HLSURLs {
		if !strings.HasPrefix(u, "https://") {
			t.Fatalf("expected http:// legacy .m3u8 upgraded to https://, got %q", u)
		}
		if strings.Contains(u, ".flv") {
			t.Fatalf("FLV URL must not enter HLSURLs: %q", u)
		}
	}

	// Zero URL/secret persistence sentinel on JSON serialization.
	marshaled, err := json.Marshal(post)
	if err != nil {
		t.Fatalf("json.Marshal(post): %v", err)
	}
	if strings.Contains(string(marshaled), "PB_SECRET_TOKEN") || strings.Contains(string(marshaled), "LEGACY_SECRET") || strings.Contains(string(marshaled), ".m3u8") {
		t.Fatalf("signed HLS URL leaked into marshaled Post JSON: %s", string(marshaled))
	}

	plan, err := adapter.PlanDownloadFromPost(post)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(1042211 replay): %v", err)
	}
	if plan.Kind != "hls_only" || len(plan.VideoURLs) != 0 || len(plan.HLSURLs) != len(post.Video.HLSURLs) {
		t.Fatalf("plan = (kind=%q vids=%v hls=%v)", plan.Kind, plan.VideoURLs, plan.HLSURLs)
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		t.Fatalf("json.Marshal(plan): %v", err)
	}
	if strings.Contains(string(planJSON), "PB_SECRET_TOKEN") || strings.Contains(string(planJSON), ".m3u8") {
		t.Fatalf("signed HLS URL leaked into marshaled DownloadPlan JSON: %s", string(planJSON))
	}
}
