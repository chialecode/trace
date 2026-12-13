package x

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestXMediaQualityMirrorContractVariantSortCodecAndAvailability(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_MQ_01; ct0=SynthCT0MQ0001")

	t.Run("mirror contract excludes lower-bitrate MP4 fallbacks and parses codec from path", func(t *testing.T) {
		id := "1791257321273790001"
		tweetJSON := `{
			"__typename":"Tweet",
			"rest_id":"` + id + `",
			"core":{"user_results":{"result":` + makeUserCoreJSON("1000000000000000101", "synth_creator", "Synth", "") + `}},
			"legacy":{
				"id_str":"` + id + `",
				"full_text":"Multi variant video",
				"extended_entities":{
					"media":[{
						"media_key":"7_9001",
						"type":"video",
						"media_url_https":"https://pbs.twimg.com/ext_tw_video_thumb/9001/pu/img/thumb.jpg",
						"video_info":{
							"duration_millis":15000,
							"variants":[
								{"content_type":"application/x-mpegURL","url":"https://video.twimg.com/ext_tw_video/9001/pl/master.m3u8"},
								{"bitrate":432000,"content_type":"video/mp4","url":"https://video.twimg.com/ext_tw_video/9001/pu/vid/avc1/640x360/low.mp4"},
								{"bitrate":2176000,"content_type":"video/mp4","url":"https://video.twimg.com/ext_tw_video/9001/pu/vid/avc1/1280x720/mid.mp4"},
								{"bitrate":10368000,"content_type":"video/mp4","url":"https://video-s.twimg.com/ext_tw_video/9001/pu/vid/hevc/1920x1080/top.mp4"}
							]
						}
					}]
				}
			}
		}`

		_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(wrapTweetDetailEntries(makeTweetEntry("tweet-"+id, tweetJSON))))
		}, store, nil)

		post, err := client.GetPost(context.Background(), id)
		if err != nil {
			t.Fatalf("GetPost failed: %v", err)
		}
		if len(post.Media) != 1 {
			t.Fatalf("media len = %d, want 1", len(post.Media))
		}
		m := post.Media[0]
		if m.VideoURL != "https://video-s.twimg.com/ext_tw_video/9001/pu/vid/hevc/1920x1080/top.mp4" {
			t.Fatalf("VideoURL = %q", m.VideoURL)
		}
		if len(m.VideoFallbackURLs) != 0 {
			t.Fatalf("VideoFallbackURLs must be empty (mirror contract), got %v", m.VideoFallbackURLs)
		}
		if m.VideoCodec != "hevc" {
			t.Fatalf("VideoCodec = %q, want hevc", m.VideoCodec)
		}
		// Non-/media/ thumb path must keep its .jpg extension untouched.
		if m.ImageURL != "https://pbs.twimg.com/ext_tw_video_thumb/9001/pu/img/thumb.jpg" {
			t.Fatalf("non-/media/ thumb was rewritten unexpectedly: %q", m.ImageURL)
		}
		// Adapter PlanDownloadFromPost must expose ONLY the single top VideoURL.
		adapter := NewAdapter(client)
		plan, err := adapter.PlanDownloadFromPost(post)
		if err != nil {
			t.Fatalf("PlanDownloadFromPost failed: %v", err)
		}
		if plan.Kind != "single_mp4" || len(plan.VideoURLs) != 1 || plan.VideoURLs[0] != m.VideoURL {
			t.Fatalf("plan VideoURLs = %v (kind=%q), want single top URL", plan.VideoURLs, plan.Kind)
		}
		if plan.VideoCodec != "hevc" || plan.QualityLabel != "1080P" {
			t.Fatalf("plan codec/quality = (%q, %q), want (hevc, 1080P)", plan.VideoCodec, plan.QualityLabel)
		}
	})

	t.Run("bitrate-less higher-res MP4 beats lower-res MP4 with bitrate", func(t *testing.T) {
		item := MediaItem{Kind: MediaKindVideo}
		populateVideoVariants(&item, &rawVideoInfo{
			DurationMillis: json.RawMessage(`8000`),
			Variants: []rawVideoVariant{
				{Bitrate: json.RawMessage(`832000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/1/pu/vid/avc1/640x360/low.mp4"},
				{Bitrate: json.RawMessage(`2176000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/1/pu/vid/avc1/1280x720/mid.mp4"},
				{ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/1/pu/vid/av01/3840x2160/uhd.mp4"},
			},
		}, false)

		if item.Width != 3840 || item.Height != 2160 || item.VideoCodec != "av1" {
			t.Fatalf("selected = %dx%d codec=%q url=%q, want 3840x2160 av1", item.Width, item.Height, item.VideoCodec, item.VideoURL)
		}
		if len(item.VideoFallbackURLs) != 0 {
			t.Fatalf("VideoFallbackURLs = %v, want empty", item.VideoFallbackURLs)
		}

		// When all dimensioned variants have bitrates and a dimensionless variant has
		// strictly higher bitrate than EVERY dimensioned variant, the dimensionless variant wins.
		itemNoDims := MediaItem{Kind: MediaKindVideo}
		populateVideoVariants(&itemNoDims, &rawVideoInfo{
			Variants: []rawVideoVariant{
				{Bitrate: json.RawMessage(`832000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/2/pu/vid/640x360/low.mp4"},
				{Bitrate: json.RawMessage(`10368000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/2/pu/vid/top.mp4"},
			},
		}, false)
		if itemNoDims.VideoBitrate != 10368000 || itemNoDims.VideoCodec != "" {
			t.Fatalf("dimensionless high-bitrate pick = bitrate=%d codec=%q", itemNoDims.VideoBitrate, itemNoDims.VideoCodec)
		}

		// X-5: A single low-bitrate dimensionless variant must NOT flip dimensioned
		// variants to bitrate-first and let high-bitrate 720p AVC beat lower-bitrate 1080p HEVC.
		itemMixedNoDim := MediaItem{Kind: MediaKindVideo}
		populateVideoVariants(&itemMixedNoDim, &rawVideoInfo{
			Variants: []rawVideoVariant{
				{Bitrate: json.RawMessage(`432000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/3/pu/vid/nodim_low.mp4"},
				{Bitrate: json.RawMessage(`4000000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/3/pu/vid/avc1/1280x720/avc720.mp4"},
				{Bitrate: json.RawMessage(`2800000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/3/pu/vid/hevc/1920x1080/hevc1080.mp4"},
			},
		}, false)
		if itemMixedNoDim.Width != 1920 || itemMixedNoDim.Height != 1080 || itemMixedNoDim.VideoCodec != "hevc" || itemMixedNoDim.VideoBitrate != 2800000 {
			t.Fatalf("dimensionless low-res poisoned sort: got %dx%d codec=%q br=%d url=%q, want 1920x1080 hevc 2800000",
				itemMixedNoDim.Width, itemMixedNoDim.Height, itemMixedNoDim.VideoCodec, itemMixedNoDim.VideoBitrate, itemMixedNoDim.VideoURL)
		}

		// X-5: A mid-bitrate dimensionless variant (3M, above 1080p HEVC 2.8M but below 720p AVC 4M)
		// must NOT beat the highest-resolution 1080p HEVC dimensioned variant either.
		itemMidNoDim := MediaItem{Kind: MediaKindVideo}
		populateVideoVariants(&itemMidNoDim, &rawVideoInfo{
			Variants: []rawVideoVariant{
				{Bitrate: json.RawMessage(`3000000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/4/pu/vid/nodim_mid.mp4"},
				{Bitrate: json.RawMessage(`4000000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/4/pu/vid/avc1/1280x720/avc720.mp4"},
				{Bitrate: json.RawMessage(`2800000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/4/pu/vid/hevc/1920x1080/hevc1080.mp4"},
			},
		}, false)
		if itemMidNoDim.Width != 1920 || itemMidNoDim.Height != 1080 || itemMidNoDim.VideoCodec != "hevc" {
			t.Fatalf("mid-bitrate dimensionless beat 1080p HEVC: got %dx%d codec=%q br=%d",
				itemMidNoDim.Width, itemMidNoDim.Height, itemMidNoDim.VideoCodec, itemMidNoDim.VideoBitrate)
		}

		// X-5: A dimensionless high-bitrate variant must NOT shadow a bitrate-less 4K AV1 dimensioned variant.
		itemNoDimVsBitrateless4K := MediaItem{Kind: MediaKindVideo}
		populateVideoVariants(&itemNoDimVsBitrateless4K, &rawVideoInfo{
			Variants: []rawVideoVariant{
				{Bitrate: json.RawMessage(`10368000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/5/pu/vid/nodim_hi.mp4"},
				{Bitrate: json.RawMessage(`2176000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/5/pu/vid/avc1/1280x720/mid.mp4"},
				{ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/5/pu/vid/av01/3840x2160/uhd.mp4"},
			},
		}, false)
		if itemNoDimVsBitrateless4K.Width != 3840 || itemNoDimVsBitrateless4K.Height != 2160 || itemNoDimVsBitrateless4K.VideoCodec != "av1" {
			t.Fatalf("dimensionless shadowed bitrate-less 4K: got %dx%d codec=%q br=%d",
				itemNoDimVsBitrateless4K.Width, itemNoDimVsBitrateless4K.Height, itemNoDimVsBitrateless4K.VideoCodec, itemNoDimVsBitrateless4K.VideoBitrate)
		}

		// X-5: Pure dimensionless variants still rank by bitrate descending.
		itemAllNoDim := MediaItem{Kind: MediaKindVideo}
		populateVideoVariants(&itemAllNoDim, &rawVideoInfo{
			Variants: []rawVideoVariant{
				{Bitrate: json.RawMessage(`832000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/6/pu/vid/low.mp4"},
				{Bitrate: json.RawMessage(`2176000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/6/pu/vid/hi.mp4"},
			},
		}, false)
		if itemAllNoDim.VideoBitrate != 2176000 {
			t.Fatalf("all-dimensionless pick = %d, want 2176000", itemAllNoDim.VideoBitrate)
		}
	})

	t.Run("ext_media_availability and HLS-only animated_gif", func(t *testing.T) {
		items, _, hasHLS := parseMediaEntities([]rawMediaEntity{
			{
				MediaKey:      "7_dmca",
				Type:          "video",
				MediaURLHTTPS: "https://pbs.twimg.com/ext_tw_video_thumb/dmca/pu/img/p.jpg",
				ExtMediaAvailability: &rawMediaAvailability{
					Status: "Unavailable",
					Reason: "Dmcaed",
				},
			},
			{
				MediaKey:      "16_hlsgif",
				Type:          "animated_gif",
				MediaURLHTTPS: "https://pbs.twimg.com/tweet_video_thumb/SynthGif.jpg",
				VideoInfo: &rawVideoInfo{
					Variants: []rawVideoVariant{
						{ContentType: "application/x-mpegURL", URL: "https://video.twimg.com/tweet_video/SynthGif.m3u8"},
					},
				},
			},
		}, false)

		if len(items) != 2 {
			t.Fatalf("items len = %d, want 2", len(items))
		}
		if !items[0].Unavailable || !strings.Contains(items[0].UnavailableReason, "版权") {
			t.Fatalf("dmca item = %+v", items[0])
		}
		if !items[1].GIF || !items[1].HLSOnly || !hasHLS || items[1].VideoURL != "" {
			t.Fatalf("hls-only gif item = %+v (hasHLS=%v)", items[1], hasHLS)
		}
		if items[1].ImageURL != "https://pbs.twimg.com/tweet_video_thumb/SynthGif.jpg" {
			t.Fatalf("tweet_video_thumb rewritten unexpectedly: %q", items[1].ImageURL)
		}
	})

	t.Run("FormatVideoQualityLabel unifies landscape, portrait, ultrawide, and bitrate fallback", func(t *testing.T) {
		cases := []struct {
			w, h int
			br   int64
			want string
		}{
			{1920, 1080, 5000000, "1080P"},
			{1080, 1920, 5000000, "1080P"},
			{1900, 3378, 8000000, "1440P"},
			{3840, 2160, 20000000, "2160P"},
			{3840, 1600, 15000000, "2160P"},
			{1280, 720, 2176000, "720P"},
			{640, 360, 832000, "360P"},
			{0, 0, 2176000, "2176kbps"},
			{0, 0, 0, ""},
		}
		for _, tc := range cases {
			if got := FormatVideoQualityLabel(tc.w, tc.h, tc.br); got != tc.want {
				t.Errorf("FormatVideoQualityLabel(%d, %d, %d) = %q, want %q", tc.w, tc.h, tc.br, got, tc.want)
			}
		}
	})
}

func TestXMediaQualityPhotoCardsUnifiedCardNoteTweetRTQuoteAndArticles(t *testing.T) {
	t.Parallel()
	store := newTestXStore(t, "auth_token=SYNTH_MQ_02; ct0=SynthCT0MQ0002")

	t.Run("buildPhotoURLs rewrites /media/ only and preserves format=png/webp", func(t *testing.T) {
		origPNG, _ := buildPhotoURLs("https://pbs.twimg.com/media/SynthImg01.png", false)
		if origPNG != "https://pbs.twimg.com/media/SynthImg01?format=png&name=orig" {
			t.Fatalf("origPNG = %q", origPNG)
		}
		origColon, _ := buildPhotoURLs("https://pbs.twimg.com/media/SynthImg02.webp:large", false)
		if origColon != "https://pbs.twimg.com/media/SynthImg02?format=webp&name=orig" {
			t.Fatalf("origColon = %q", origColon)
		}
		for _, nonMedia := range []string{
			"https://pbs.twimg.com/ext_tw_video_thumb/1/pu/img/cover.jpg",
			"https://pbs.twimg.com/amplify_video_thumb/2/img/cover.png",
			"https://pbs.twimg.com/tweet_video_thumb/SynthGif.jpg",
			"https://pbs.twimg.com/card_img/100/card?format=jpg&name=orig",
		} {
			got, _ := buildPhotoURLs(nonMedia, false)
			if got != nonMedia {
				t.Fatalf("buildPhotoURLs(%q) = %q, want unchanged", nonMedia, got)
			}
		}
	})

	t.Run("card covers prefer *_original over *_large and normalize /media/ article stubs", func(t *testing.T) {
		// Standard webpage card with both _large and _original.
		var webWrap rawCardWrapper
		if err := json.Unmarshal([]byte(`{
			"legacy":{
				"name":"summary_large_image",
				"binding_values":[
					{"key":"title","value":{"string_value":"Web Title"}},
					{"key":"card_url","value":{"string_value":"https://example.org/post"}},
					{"key":"summary_photo_image_large","value":{"image_value":{"url":"https://pbs.twimg.com/card_img/10/cover?format=jpg&name=800x419"}}},
					{"key":"summary_photo_image_original","value":{"image_value":{"url":"https://pbs.twimg.com/card_img/10/cover?format=jpg&name=orig"}}}
				]
			}
		}`), &webWrap); err != nil {
			t.Fatal(err)
		}
		_, webCard, _, _ := parseDegradedCardAndPoll(nil, &webWrap, "https://x.com/u/status/1", nil, false)
		if webCard == nil || webCard.CoverURL != "https://pbs.twimg.com/card_img/10/cover?format=jpg&name=orig" {
			t.Fatalf("webCard CoverURL = %+v, want _original", webCard)
		}

		// Broadcast card prefers broadcast_thumbnail_original over broadcast_thumbnail_large.
		var liveWrap rawCardWrapper
		if err := json.Unmarshal([]byte(`{
			"legacy":{
				"name":"745291183405076480:broadcast",
				"binding_values":[
					{"key":"broadcast_title","value":{"string_value":"Live Stream"}},
					{"key":"broadcast_id","value":{"string_value":"1abc"}},
					{"key":"broadcast_thumbnail_large","value":{"image_value":{"url":"https://pbs.twimg.com/card_img/20/live?format=jpg&name=large"}}},
					{"key":"broadcast_thumbnail_original","value":{"image_value":{"url":"https://pbs.twimg.com/card_img/20/live?format=jpg&name=orig"}}}
				]
			}
		}`), &liveWrap); err != nil {
			t.Fatal(err)
		}
		_, liveCard, _, _ := parseDegradedCardAndPoll(nil, &liveWrap, "https://x.com/u/status/3", nil, false)
		if liveCard == nil || liveCard.CoverURL != "https://pbs.twimg.com/card_img/20/live?format=jpg&name=orig" {
			t.Fatalf("liveCard CoverURL = %+v, want _original", liveCard)
		}

		// Article stub fallback cover on /media/ normalizes to name=orig.
		_, stubCard, _, _ := parseDegradedCardAndPoll(&rawArticleWrap{
			ArticleResults: &struct {
				Result *rawArticleResult `json:"result"`
			}{
				Result: &rawArticleResult{
					RestID:           "9990001",
					Title:            "Stub Article",
					CoverMediaImgURL: "https://pbs.twimg.com/media/SynthArtCover.png",
				},
			},
		}, nil, "https://x.com/u/status/2", nil, false)
		if stubCard == nil || stubCard.CoverURL != "https://pbs.twimg.com/media/SynthArtCover?format=png&name=orig" {
			t.Fatalf("stubCard CoverURL = %+v", stubCard)
		}
	})

	t.Run("RT-of-Quote preserves both Retweeted and Retweeted.Quoted media", func(t *testing.T) {
		post := &Post{
			ID:        "1791257321273790010",
			IsRetweet: true,
			Retweeted: &Post{
				ID:      "1791257321273790011",
				IsQuote: true,
				Media: []MediaItem{
					{Index: 1, MediaKey: "3_rt1", Kind: MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/RT1?format=jpg&name=orig"},
				},
				Quoted: &Post{
					ID: "1791257321273790012",
					Media: []MediaItem{
						{Index: 1, MediaKey: "3_qt1", Kind: MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/QT1?format=png&name=orig"},
					},
				},
			},
		}
		items, singleVid, _ := post.EffectiveMediaWithOrigin()
		if singleVid != nil || len(items) != 2 {
			t.Fatalf("EffectiveMediaWithOrigin = (len=%d, singleVid=%v), want 2 items", len(items), singleVid)
		}
		if items[0].MediaKey != "3_rt1" || items[1].MediaKey != "3_qt1" || !items[0].FromOrigin || items[0].FromNestedOrigin || !items[1].FromOrigin || !items[1].FromNestedOrigin {
			t.Fatalf("RT-of-Quote items = %+v", items)
		}
	})

	t.Run("unified_card media_entities and note_tweet.media.inline_media parsing", func(t *testing.T) {
		id := "1791257321273790020"
		ucInner := `{
			"type":"image_carousel_website",
			"layout":{"type":"swipeable","data":{"components":["media_1","media_2","details_1"]}},
			"component_objects":{
				"media_1":{"type":"media","data":{"id":"3_uc1"}},
				"media_2":{"type":"media","data":{"id":"7_uc2"}},
				"details_1":{"type":"details","data":{"title":{"content":"Unified Title"},"subtitle":{"content":"Unified Desc"}}}
			},
			"destination_objects":{
				"dest_1":{"type":"browser","data":{"url_data":{"url":"https://example.org/uc"}}}
			},
			"media_entities":{
				"3_uc1":{"id_str":"uc1","media_key":"3_uc1","type":"photo","media_url_https":"https://pbs.twimg.com/media/SynthUC1.png","original_info":{"width":1600,"height":900}},
				"7_uc2":{"id_str":"uc2","media_key":"7_uc2","type":"video","media_url_https":"https://pbs.twimg.com/ext_tw_video_thumb/uc2/pu/img/uc2.jpg","video_info":{"duration_millis":6000,"variants":[{"bitrate":2176000,"content_type":"video/mp4","url":"https://video.twimg.com/ext_tw_video/uc2/pu/vid/avc1/1280x720/uc2.mp4"}]}}
			}
		}`
		ucEscaped, _ := json.Marshal(ucInner)

		tweetJSON := `{
			"__typename":"Tweet",
			"rest_id":"` + id + `",
			"core":{"user_results":{"result":` + makeUserCoreJSON("1000000000000000101", "synth_creator", "Synth", "") + `}},
			"note_tweet":{
				"is_expandable":true,
				"note_tweet_results":{
					"result":{
						"id":"nt_1",
						"text":"Long note with inline photo",
						"media":{
							"inline_media":[
								{"media_id":"1001","index":10},
								{"media_id":"1002","index":20,"media_info":{"__typename":"ApiImage","original_img_url":"https://pbs.twimg.com/media/SynthInline2.png","original_img_width":1400,"original_img_height":900}}
							]
						}
					}
				}
			},
			"card":{
				"legacy":{
					"name":"unified_card",
					"binding_values":[
						{"key":"unified_card","value":{"type":"STRING","string_value":` + string(ucEscaped) + `}}
					]
				}
			},
			"legacy":{
				"id_str":"` + id + `",
				"full_text":"Short text",
				"extended_entities":{
					"media":[
						{"id_str":"1001","media_key":"3_1001","type":"photo","media_url_https":"https://pbs.twimg.com/media/SynthBase1.jpg","original_info":{"width":1200,"height":800}}
					]
				}
			}
		}`

		_, client := newSynthFrontendHarnessWithOpts(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(wrapTweetDetailEntries(makeTweetEntry("tweet-"+id, tweetJSON))))
		}, store, nil)

		post, err := client.GetPost(context.Background(), id)
		if err != nil {
			t.Fatalf("GetPost failed: %v", err)
		}
		if len(post.Media) != 4 {
			t.Fatalf("post.Media len = %d, want 4 (base + inline + 2 unified_card): %+v", len(post.Media), post.Media)
		}
		if post.Media[0].MediaKey != "3_1001" ||
			post.Media[1].MediaKey != "3_1002" || post.Media[1].ImageURL != "https://pbs.twimg.com/media/SynthInline2?format=png&name=orig" ||
			post.Media[2].MediaKey != "3_uc1" || post.Media[2].ImageURL != "https://pbs.twimg.com/media/SynthUC1?format=png&name=orig" ||
			post.Media[3].MediaKey != "7_uc2" || post.Media[3].Kind != MediaKindVideo || post.Media[3].VideoCodec != "avc" {
			t.Fatalf("unexpected merged media order/content: %+v", post.Media)
		}
		if post.Card == nil || post.Card.CoverURL != "https://pbs.twimg.com/media/SynthUC1?format=png&name=orig" {
			t.Fatalf("unified card CoverURL = %+v", post.Card)
		}

		// Broadcast unified_card must remain degraded CardKindLive and NEVER emit downloadable videos.
		liveUC := `{
			"type":"broadcast_video",
			"component_objects":{"details_1":{"type":"details","data":{"title":{"content":"Live UC"}}}},
			"media_entities":{"7_live1":{"id_str":"live1","media_key":"7_live1","type":"video","media_url_https":"https://pbs.twimg.com/ext_tw_video_thumb/live1/pu/img/l.jpg","video_info":{"variants":[{"bitrate":2176000,"content_type":"video/mp4","url":"https://video.twimg.com/ext_tw_video/live1/pu/vid/1280x720/l.mp4"}]}}}
		}`
		rcLive, mediaLive, _ := parseUnifiedCardJSON(liveUC, "https://x.com/u/status/5", nil, false)
		if rcLive == nil || rcLive.Kind != CardKindLive || len(mediaLive) != 0 {
			t.Fatalf("broadcast unified_card must stay degraded with 0 media, got card=%+v media=%+v", rcLive, mediaLive)
		}
	})

	t.Run("X Article preserves unreferenced media_entities and models ApiVideo/ApiGif", func(t *testing.T) {
		rawWrap := &rawArticleWrap{
			ArticleResults: &struct {
				Result *rawArticleResult `json:"result"`
			}{
				Result: &rawArticleResult{
					ID:        "art_1",
					RestID:    "2000001",
					Title:     "Rich Media Article",
					PlainText: "Intro paragraph.",
					CoverMedia: &rawArticleMediaEntity{
						MediaID:  json.RawMessage(`"cov1"`),
						MediaKey: "3_cov1",
						MediaInfo: &rawArticleMediaInfo{
							Typename:          "ApiImage",
							OriginalImgURL:    "https://pbs.twimg.com/media/SynthArtCov.jpg",
							OriginalImgWidth:  json.RawMessage(`1600`),
							OriginalImgHeight: json.RawMessage(`900`),
						},
					},
					ContentState: &rawDraftContentState{
						Blocks: []rawDraftBlock{
							{Key: "b1", Type: "unstyled", Text: "Intro paragraph."},
							{Key: "b2", Type: "atomic", EntityRanges: []rawDraftEntityRange{{Key: json.RawMessage(`"0"`), Offset: 0, Length: 1}}},
						},
						EntityMap: json.RawMessage(`[{"key":"0","value":{"type":"MEDIA","data":{"mediaItems":[{"mediaId":"img1"}]}}}]`),
					},
					MediaEntities: []rawArticleMediaEntity{
						{
							MediaID:  json.RawMessage(`"img1"`),
							MediaKey: "3_img1",
							MediaInfo: &rawArticleMediaInfo{
								Typename:          "ApiImage",
								OriginalImgURL:    "https://pbs.twimg.com/media/SynthArt1.png",
								OriginalImgWidth:  json.RawMessage(`1200`),
								OriginalImgHeight: json.RawMessage(`800`),
							},
						},
						{
							MediaID:  json.RawMessage(`"img_unref"`),
							MediaKey: "3_img_unref",
							MediaInfo: &rawArticleMediaInfo{
								Typename:          "ApiImage",
								OriginalImgURL:    "https://pbs.twimg.com/media/SynthArtUnref.jpg",
								OriginalImgWidth:  json.RawMessage(`1000`),
								OriginalImgHeight: json.RawMessage(`700`),
							},
						},
						{
							MediaID:  json.RawMessage(`"vid1"`),
							MediaKey: "7_vid1",
							MediaInfo: &rawArticleMediaInfo{
								Typename: "ApiVideo",
								PreviewImage: &rawArticlePreviewImage{
									OriginalImgURL:    "https://pbs.twimg.com/ext_tw_video_thumb/vid1/pu/img/p.jpg",
									OriginalImgWidth:  json.RawMessage(`1920`),
									OriginalImgHeight: json.RawMessage(`1080`),
								},
								DurationMillis: json.RawMessage(`9000`),
								Variants: []rawVideoVariant{
									{Bitrate: json.RawMessage(`832000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/vid1/pu/vid/avc1/640x360/low.mp4"},
									{Bitrate: json.RawMessage(`5000000`), ContentType: "video/mp4", URL: "https://video.twimg.com/ext_tw_video/vid1/pu/vid/hevc/1920x1080/hi.mp4"},
								},
							},
						},
						{
							MediaID:  json.RawMessage(`"gif1"`),
							MediaKey: "16_gif1",
							MediaInfo: &rawArticleMediaInfo{
								Typename:       "ApiGif",
								PosterImageURL: "https://pbs.twimg.com/tweet_video_thumb/SynthArtGif.jpg",
								Variants: []rawVideoVariant{
									{Bitrate: json.RawMessage(`0`), ContentType: "video/mp4", URL: "https://video.twimg.com/tweet_video/SynthArtGif.mp4"},
								},
							},
						},
					},
				},
			},
		}

		art := parseArticle(rawWrap, "https://x.com/u/status/99", false)
		if art == nil {
			t.Fatal("parseArticle returned nil")
		}
		if len(art.Images) != 2 {
			t.Fatalf("art.Images len = %d, want 2 (referenced + unreferenced)", len(art.Images))
		}
		if art.Images[1].MediaID != "img_unref" {
			t.Fatalf("second image = %+v, want img_unref", art.Images[1])
		}
		if len(art.Videos) != 2 {
			t.Fatalf("art.Videos len = %d, want 2 (ApiVideo + ApiGif)", len(art.Videos))
		}
		if art.Videos[0].Kind != MediaKindVideo || art.Videos[0].VideoCodec != "hevc" || len(art.Videos[0].VideoFallbackURLs) != 0 {
			t.Fatalf("art.Videos[0] = %+v", art.Videos[0])
		}
		if art.Videos[1].Kind != MediaKindGIF || !art.Videos[1].GIF || art.Videos[1].VideoURL != "https://video.twimg.com/tweet_video/SynthArtGif.mp4" {
			t.Fatalf("art.Videos[1] = %+v", art.Videos[1])
		}

		post := &Post{ID: "99", Article: art}
		effItems, singleVid, _ := post.EffectiveMediaWithOrigin()
		if singleVid != nil || len(effItems) != 2 {
			t.Fatalf("EffectiveMediaWithOrigin on article = (len=%d, single=%v), want 2 items and nil singleVid", len(effItems), singleVid)
		}
	})
}

func TestEffectiveMediaWithOriginAndPlanNestedOrigin(t *testing.T) {
	t.Parallel()
	adapter := NewAdapter(nil)

	// 1. RT -> Quote (no own media) -> Nested Quote with photo + GIF: both FromOrigin & FromNestedOrigin.
	rtNestedMixed := &Post{
		ID:        "1791257321273790101",
		Author:    AuthorSummary{RestID: "10001", ScreenName: "rt_user", Name: "RT User"},
		Text:      "RT @mid_user: commentary",
		IsRetweet: true,
		Media: []MediaItem{
			// Outer RT mirrored media must be ignored when Retweeted is present.
			{Index: 1, MediaKey: "3_outer_dup", Kind: MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/OuterDup?format=jpg&name=orig"},
		},
		Retweeted: &Post{
			ID:      "1791257321273790102",
			Author:  AuthorSummary{RestID: "10002", ScreenName: "mid_user", Name: "Mid User"},
			Text:    "commentary",
			IsQuote: true,
			Quoted: &Post{
				ID:     "1791257321273790103",
				Author: AuthorSummary{RestID: "10003", ScreenName: "inner_user", Name: "Inner User"},
				Text:   "inner text",
				Media: []MediaItem{
					{Index: 1, MediaKey: "3_in_img", Kind: MediaKindPhoto, Width: 1000, Height: 800, ImageURL: "https://pbs.twimg.com/media/InnerImg?format=jpg&name=orig"},
					{Index: 2, MediaKey: "16_in_gif", Kind: MediaKindGIF, GIF: true, Width: 480, Height: 360, ImageURL: "https://pbs.twimg.com/tweet_video_thumb/InnerGif.jpg", VideoURL: "https://video.twimg.com/tweet_video/InnerGif.mp4"},
				},
			},
		},
	}
	items, singleVid, vidFromOrig := rtNestedMixed.EffectiveMediaWithOrigin()
	if singleVid != nil || vidFromOrig || len(items) != 2 {
		t.Fatalf("rtNestedMixed EffectiveMediaWithOrigin = (len=%d, single=%v, vidOrig=%v)", len(items), singleVid, vidFromOrig)
	}
	for i, m := range items {
		if !m.FromOrigin || !m.FromNestedOrigin {
			t.Fatalf("rtNestedMixed item[%d] = %+v, want FromOrigin=true FromNestedOrigin=true", i, m)
		}
	}
	planMixed, err := adapter.PlanDownloadFromPost(rtNestedMixed)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(rtNestedMixed): %v", err)
	}
	if planMixed.Kind != "image_note" || planMixed.VideoFromOrigin || planMixed.VideoFromNestedOrigin || len(planMixed.Images) != 2 {
		t.Fatalf("planMixed = (kind=%q vidOrig=%v vidNested=%v imgs=%d)", planMixed.Kind, planMixed.VideoFromOrigin, planMixed.VideoFromNestedOrigin, len(planMixed.Images))
	}
	for i, img := range planMixed.Images {
		if !img.FromOrigin || !img.FromNestedOrigin {
			t.Fatalf("planMixed.Images[%d] = %+v, want FromOrigin=true FromNestedOrigin=true", i, img)
		}
	}

	// 2. RT -> Quote (no own media) -> Nested Quote with single progressive MP4 video.
	rtNestedSingleVid := &Post{
		ID:        "1791257321273790111",
		Author:    AuthorSummary{RestID: "10001", ScreenName: "rt_user", Name: "RT User"},
		IsRetweet: true,
		Retweeted: &Post{
			ID:      "1791257321273790112",
			Author:  AuthorSummary{RestID: "10002", ScreenName: "mid_user", Name: "Mid User"},
			Text:    "quoting a video",
			IsQuote: true,
			Quoted: &Post{
				ID:     "1791257321273790113",
				Author: AuthorSummary{RestID: "10003", ScreenName: "inner_user", Name: "Inner User"},
				Media: []MediaItem{{
					Index:        1,
					MediaKey:     "7_in_vid",
					Kind:         MediaKindVideo,
					Width:        1280,
					Height:       720,
					DurationSec:  12,
					ImageURL:     "https://pbs.twimg.com/ext_tw_video_thumb/in_vid/pu/img/thumb.jpg",
					VideoURL:     "https://video.twimg.com/ext_tw_video/in_vid/pu/vid/avc1/1280x720/hi.mp4",
					VideoBitrate: 2176000,
					VideoCodec:   "avc",
				}},
			},
		},
	}
	items, singleVid, vidFromOrig = rtNestedSingleVid.EffectiveMediaWithOrigin()
	if len(items) != 0 || singleVid == nil || !vidFromOrig || !singleVid.FromOrigin || !singleVid.FromNestedOrigin {
		t.Fatalf("rtNestedSingleVid EffectiveMediaWithOrigin = (len=%d, single=%+v, vidOrig=%v)", len(items), singleVid, vidFromOrig)
	}
	planSingleVid, err := adapter.PlanDownloadFromPost(rtNestedSingleVid)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(rtNestedSingleVid): %v", err)
	}
	if planSingleVid.Kind != "single_mp4" || !planSingleVid.VideoFromOrigin || !planSingleVid.VideoFromNestedOrigin {
		t.Fatalf("planSingleVid = (kind=%q vidOrig=%v vidNested=%v), want single_mp4 true/true", planSingleVid.Kind, planSingleVid.VideoFromOrigin, planSingleVid.VideoFromNestedOrigin)
	}

	// 3. RT -> Quote with media on BOTH middle and inner (plus duplicate MediaKey dedup favors middle).
	rtBothLayers := &Post{
		ID:        "1791257321273790121",
		Author:    AuthorSummary{RestID: "10001", ScreenName: "rt_user", Name: "RT User"},
		IsRetweet: true,
		Retweeted: &Post{
			ID:      "1791257321273790122",
			Author:  AuthorSummary{RestID: "10002", ScreenName: "mid_user", Name: "Mid User"},
			IsQuote: true,
			Media: []MediaItem{
				{Index: 1, MediaKey: "3_mid_1", Kind: MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/Mid1?format=jpg&name=orig"},
				{Index: 2, MediaKey: "3_shared", Kind: MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/Shared?format=jpg&name=orig"},
			},
			Quoted: &Post{
				ID:     "1791257321273790123",
				Author: AuthorSummary{RestID: "10003", ScreenName: "inner_user", Name: "Inner User"},
				Media: []MediaItem{
					{Index: 1, MediaKey: "3_shared", Kind: MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/Shared?format=jpg&name=orig"},
					{Index: 2, MediaKey: "3_inner_1", Kind: MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/Inner1?format=png&name=orig"},
				},
			},
		},
	}
	items, singleVid, _ = rtBothLayers.EffectiveMediaWithOrigin()
	if singleVid != nil || len(items) != 3 {
		t.Fatalf("rtBothLayers len=%d single=%v, want 3/nil", len(items), singleVid)
	}
	if !items[0].FromOrigin || items[0].FromNestedOrigin ||
		!items[1].FromOrigin || items[1].FromNestedOrigin ||
		!items[2].FromOrigin || !items[2].FromNestedOrigin {
		t.Fatalf("rtBothLayers flags mismatch: %+v", items)
	}

	// 4. Direct Quote (!IsRetweet): Quoted media is 1 origin level, NEVER FromNestedOrigin.
	directQuotePhoto := &Post{
		ID:      "1791257321273790131",
		Author:  AuthorSummary{RestID: "10002", ScreenName: "mid_user", Name: "Mid User"},
		IsQuote: true,
		Media: []MediaItem{
			{Index: 1, MediaKey: "3_q_outer", Kind: MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/QOuter?format=jpg&name=orig"},
		},
		Quoted: &Post{
			ID:     "1791257321273790132",
			Author: AuthorSummary{RestID: "10003", ScreenName: "inner_user", Name: "Inner User"},
			Media: []MediaItem{
				{Index: 1, MediaKey: "3_q_inner", Kind: MediaKindPhoto, ImageURL: "https://pbs.twimg.com/media/QInner?format=jpg&name=orig"},
			},
		},
	}
	items, singleVid, _ = directQuotePhoto.EffectiveMediaWithOrigin()
	if singleVid != nil || len(items) != 2 ||
		items[0].FromOrigin || items[0].FromNestedOrigin ||
		!items[1].FromOrigin || items[1].FromNestedOrigin {
		t.Fatalf("directQuotePhoto flags mismatch: %+v", items)
	}
	directQuoteSingleVid := &Post{
		ID:      "1791257321273790133",
		Author:  AuthorSummary{RestID: "10002", ScreenName: "mid_user", Name: "Mid User"},
		IsQuote: true,
		Quoted: &Post{
			ID:     "1791257321273790134",
			Author: AuthorSummary{RestID: "10003", ScreenName: "inner_user", Name: "Inner User"},
			Media: []MediaItem{{
				Index:    1,
				MediaKey: "7_q_vid",
				Kind:     MediaKindVideo,
				VideoURL: "https://video.twimg.com/ext_tw_video/q_vid/pu/vid/avc1/1280x720/hi.mp4",
			}},
		},
	}
	planDirectVid, err := adapter.PlanDownloadFromPost(directQuoteSingleVid)
	if err != nil {
		t.Fatalf("PlanDownloadFromPost(directQuoteSingleVid): %v", err)
	}
	if planDirectVid.Kind != "single_mp4" || !planDirectVid.VideoFromOrigin || planDirectVid.VideoFromNestedOrigin {
		t.Fatalf("directQuoteSingleVid = (kind=%q vidOrig=%v vidNested=%v), want single_mp4 true/false", planDirectVid.Kind, planDirectVid.VideoFromOrigin, planDirectVid.VideoFromNestedOrigin)
	}

	// 5. RT -> Quote -> Nested Article embedded video carries FromOrigin=true, FromNestedOrigin=true.
	rtNestedArt := &Post{
		ID:        "1791257321273790141",
		Author:    AuthorSummary{RestID: "10001", ScreenName: "rt_user", Name: "RT User"},
		IsRetweet: true,
		Retweeted: &Post{
			ID:      "1791257321273790142",
			Author:  AuthorSummary{RestID: "10002", ScreenName: "mid_user", Name: "Mid User"},
			IsQuote: true,
			Quoted: &Post{
				ID:     "1791257321273790143",
				Author: AuthorSummary{RestID: "10003", ScreenName: "inner_user", Name: "Inner User"},
				Article: &Article{
					Title:     "Nested Article",
					PlainText: "Body text",
					Videos: []MediaItem{{
						Index:    1,
						MediaKey: "7_art_vid",
						Kind:     MediaKindVideo,
						VideoURL: "https://video.twimg.com/ext_tw_video/art_vid/pu/vid/avc1/1280x720/hi.mp4",
					}},
				},
			},
		},
	}
	items, singleVid, _ = rtNestedArt.EffectiveMediaWithOrigin()
	if singleVid != nil || len(items) != 1 || !items[0].FromOrigin || !items[0].FromNestedOrigin {
		t.Fatalf("rtNestedArt EffectiveMediaWithOrigin = (single=%v items=%+v)", singleVid, items)
	}
}
