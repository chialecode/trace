package bilibili

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/testutil"
)

func TestMediaClientCheckRedirectReturnsStructuredBlockedError(t *testing.T) {
	t.Parallel()
	prod := NewClient(ClientOptions{AllowLocalhost: false})
	mediaClient, _ := prod.MediaHTTPClient()
	if mediaClient == nil || mediaClient.CheckRedirect == nil {
		t.Fatal("MediaHTTPClient missing CheckRedirect policy")
	}

	// Off-allowlist VOD redirect must return structured *site.Error{Kind: ErrKindBlocked}
	// and strip Cookie, Authorization, and X-Csrf-Token.
	offAllowReq, err := http.NewRequest(http.MethodGet, "https://edge-vendor.example.net/v.m4s?deadline=1", nil)
	testutil.NoError(t, err)
	offAllowReq.Header.Set("Cookie", "SESSDATA=secret")
	offAllowReq.Header.Set("Authorization", "Bearer secret")
	offAllowReq.Header.Set("X-Csrf-Token", "csrf_secret")

	rErr := mediaClient.CheckRedirect(offAllowReq, []*http.Request{offAllowReq})
	if !IsKind(rErr, ErrKindBlocked) {
		t.Fatalf("CheckRedirect(off-allowlist) = %T (%v), want *site.Error{Kind: blocked}", rErr, rErr)
	}
	if offAllowReq.Header.Get("Cookie") != "" || offAllowReq.Header.Get("Authorization") != "" || offAllowReq.Header.Get("X-Csrf-Token") != "" {
		t.Fatalf("CheckRedirect leaked sensitive headers: %+v", offAllowReq.Header)
	}

	// Allowed official CDN redirect still succeeds with sensitive headers stripped.
	okReq, _ := http.NewRequest(http.MethodGet, "https://cn-edge-01.bilivideo.com/v.m4s", nil)
	okReq.Header.Set("Cookie", "SESSDATA=secret")
	okReq.Header.Set("X-Csrf-Token", "csrf_secret")
	if err := mediaClient.CheckRedirect(okReq, []*http.Request{okReq}); err != nil {
		t.Fatalf("CheckRedirect(official CDN) rejected: %v", err)
	}
	if okReq.Header.Get("Cookie") != "" || okReq.Header.Get("X-Csrf-Token") != "" {
		t.Fatalf("CheckRedirect(official CDN) leaked sensitive headers: %+v", okReq.Header)
	}

	testutil.NoError(t, prod.ValidateMediaURL("https://album.biliimg.com/bfs/test.jpg"))
	for _, host := range []string{"zz10.yirujs.com", "zz12.yirujs.com", "zz13.yirujs.com", "zz123.yirujs.com"} {
		edge, _ := http.NewRequest(http.MethodGet, "https://"+host+"/v.m4s", nil)
		edge.Header.Set("Cookie", "secret")
		testutil.NoError(t, mediaClient.CheckRedirect(edge, []*http.Request{okReq}))
		if edge.Header.Get("Cookie") != "" || prod.ValidateMediaURL(edge.URL.String()) == nil || mediaClient.CheckRedirect(edge, []*http.Request{offAllowReq}) == nil {
			t.Fatal("unexpected vendor access")
		}
		edge.URL.Scheme = "http"
		if mediaClient.CheckRedirect(edge, []*http.Request{okReq}) == nil {
			t.Fatal("accepted insecure redirect")
		}
	}
	for _, host := range []string{"zz.yirujs.com", "zz13.yirujs.com.example", "other.yirujs.com", "zz13.yirujs.com:8080"} {
		edge, _ := http.NewRequest(http.MethodGet, "https://"+host+"/v.m4s", nil)
		if mediaClient.CheckRedirect(edge, []*http.Request{okReq}) == nil {
			t.Fatal("unexpected redirect to " + host)
		}
	}
	// Redirect hop limit (>=3) must also return structured ErrKindBlocked.
	threeHops := []*http.Request{okReq, okReq, okReq}
	if err := mediaClient.CheckRedirect(okReq, threeHops); !IsKind(err, ErrKindBlocked) {
		t.Fatalf("CheckRedirect(3 hops) = %T (%v), want *site.Error{Kind: blocked}", err, err)
	}
	if got := site.SiteOf(rErr); got != site.Bilibili {
		t.Fatalf("SiteOf(CheckRedirect err) = %q, want %q", got, site.Bilibili)
	}
}

func TestPlayURLPopulatesSameRankFallbackVideosAndMatches(t *testing.T) {
	t.Parallel()
	client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/x/player/wbi/playurl" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        120,
				"timelength":     15000,
				"accept_format":  "dash",
				"accept_quality": []int{120, 116, 80},
				"dash": map[string]any{
					"duration": 15,
					"video": []map[string]any{
						{
							"id":        120,
							"codecid":   7,
							"codecs":    "avc1.640034",
							"width":     2160,
							"height":    3840,
							"bandwidth": 13000000,
							"frameRate": "60.000",
							"baseUrl":   "https://upos-sz-mirrorhw.bilivideo.com/v120-avc-hi.m4s",
						},
						{
							// Duplicate same-codec lower bitrate at qn=120 must NOT appear in FallbackVideos.
							"id":        120,
							"codecid":   7,
							"codecs":    "avc1.640034",
							"width":     2160,
							"height":    3840,
							"bandwidth": 9000000,
							"frameRate": "60.000",
							"baseUrl":   "https://upos-sz-mirrorhw.bilivideo.com/v120-avc-lo.m4s",
						},
						{
							"id":        120,
							"codecid":   12,
							"codecs":    "hvc1.1.6.L153.90",
							"width":     2160,
							"height":    3840,
							"bandwidth": 5200000,
							"frameRate": "60.000",
							"baseUrl":   "https://cn-edge-01.bilivideo.com/v120-hevc.m4s",
						},
						{
							"id":        120,
							"codecid":   13,
							"codecs":    "av01.0.13M.08",
							"width":     2160,
							"height":    3840,
							"bandwidth": 2800000,
							"frameRate": "60.000",
							"baseUrl":   "https://cn-edge-03.bilivideo.com/v120-av1.m4s",
						},
						{
							// Lower quality tier must NOT be included in same-rank FallbackVideos.
							"id":        116,
							"codecid":   7,
							"codecs":    "avc1.640032",
							"width":     1080,
							"height":    1920,
							"bandwidth": 4000000,
							"frameRate": "60.000",
							"baseUrl":   "https://cn-edge-02.bilivideo.com/v116-avc.m4s",
						},
					},
					"audio": []map[string]any{
						{
							"id":        30280,
							"codecs":    "mp4a.40.2",
							"bandwidth": 192000,
							"baseUrl":   "https://cn-edge-01.bilivideo.com/a192.m4s",
						},
					},
				},
			},
		})
	}), -1)

	plan, err := client.PlayURL(context.Background(), "BV1synth0001", 10001, PlaySelectionOptions{
		PreferredCodec: "avc",
		CodecOrder:     []string{"avc", "av1", "hevc"},
		TargetQn:       127,
	})
	if err != nil {
		t.Fatalf("PlayURL: %v", err)
	}
	if plan.Video.Quality != 120 || plan.Video.CodecID != 7 {
		t.Fatalf("primary Video = (qn=%d codec=%d), want (120, 7)", plan.Video.Quality, plan.Video.CodecID)
	}
	if len(plan.FallbackVideos) != 2 {
		t.Fatalf("len(FallbackVideos) = %d, want 2: %+v", len(plan.FallbackVideos), plan.FallbackVideos)
	}
	if plan.FallbackVideos[0].Quality != 120 || plan.FallbackVideos[0].CodecID != 13 {
		t.Fatalf("FallbackVideos[0] = (qn=%d codec=%d), want (120, 13 av1)", plan.FallbackVideos[0].Quality, plan.FallbackVideos[0].CodecID)
	}
	if plan.FallbackVideos[1].Quality != 120 || plan.FallbackVideos[1].CodecID != 12 {
		t.Fatalf("FallbackVideos[1] = (qn=%d codec=%d), want (120, 12 hevc)", plan.FallbackVideos[1].Quality, plan.FallbackVideos[1].CodecID)
	}

	if m, ok := plan.VideoStreamMatching(120, 13, "av01.0.13M.08"); !ok || len(m.URLs) != 1 {
		t.Fatalf("VideoStreamMatching(120, 13) = (%+v, %v), want matched", m, ok)
	}
	if m, ok := plan.VideoStreamMatching(120, 12, "hvc1.1.6.L153.90"); !ok || len(m.URLs) != 1 {
		t.Fatalf("VideoStreamMatching(120, 12) = (%+v, %v), want matched", m, ok)
	}
	if _, ok := plan.VideoStreamMatching(116, 7, "avc1.640032"); ok {
		t.Fatal("VideoStreamMatching(116, 7) unexpectedly matched lower-rank track")
	}
}

func TestPlayURLPopulatesFallbackAudiosAndMatches(t *testing.T) {
	t.Parallel()
	dashPayload := map[string]any{
		"duration": 15,
		"video": []map[string]any{
			{
				"id":        80,
				"codecid":   7,
				"codecs":    "avc1.640032",
				"width":     1920,
				"height":    1080,
				"bandwidth": 3500000,
				"baseUrl":   "https://cn-edge-01.bilivideo.com/v80.m4s",
			},
		},
		"flac": map[string]any{
			"display": true,
			"audio": map[string]any{
				"id":        30251,
				"codecs":    "fLaC",
				"bandwidth": 900000,
				"baseUrl":   "https://cn-edge-01.bilivideo.com/a-flac.m4s",
			},
		},
		"audio": []map[string]any{
			{
				"id":        30216,
				"codecs":    "mp4a.40.2",
				"bandwidth": 64000,
				"baseUrl":   "https://cn-edge-03.bilivideo.com/a64.m4s",
			},
			{
				"id":        30280,
				"codecs":    "mp4a.40.2",
				"bandwidth": 192000,
				"baseUrl":   "https://upos-sz-mirrorhw.bilivideo.com/a192-hi.m4s",
			},
			{
				// Duplicate 30280 with lower bandwidth must be deduplicated out of FallbackAudios.
				"id":        30280,
				"codecs":    "mp4a.40.2",
				"bandwidth": 160000,
				"baseUrl":   "https://upos-sz-mirrorhw.bilivideo.com/a192-lo.m4s",
			},
			{
				"id":        30232,
				"codecs":    "mp4a.40.2",
				"bandwidth": 132000,
				"baseUrl":   "https://cn-edge-02.bilivideo.com/a132.m4s",
			},
		},
	}

	client, _, _ := newTestLoggedClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/x/player/wbi/playurl" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"data": map[string]any{
				"quality":        80,
				"timelength":     15000,
				"accept_format":  "dash",
				"accept_quality": []int{80},
				"dash":           dashPayload,
			},
		})
	}), -1)

	// 1. Standard AAC mode: Audio=30280, FallbackAudio=nil, FallbackAudios=[30232, 30216].
	planStd, err := client.PlayURL(context.Background(), "BV1aud000001", 10002, PlaySelectionOptions{
		PreferredCodec:      "avc",
		TargetQn:            80,
		PreferLosslessAudio: false,
		PreferDolbyAudio:    false,
	})
	if err != nil {
		t.Fatalf("PlayURL(standard): %v", err)
	}
	if planStd.Audio == nil || planStd.Audio.Quality != 30280 {
		t.Fatalf("standard Audio = %+v, want 30280", planStd.Audio)
	}
	if planStd.FallbackAudio != nil {
		t.Fatalf("standard FallbackAudio = %+v, want nil", planStd.FallbackAudio)
	}
	if len(planStd.FallbackAudios) != 2 || planStd.FallbackAudios[0].Quality != 30232 || planStd.FallbackAudios[1].Quality != 30216 {
		t.Fatalf("standard FallbackAudios = %+v, want [30232, 30216]", planStd.FallbackAudios)
	}
	for _, q := range []int{30280, 30232, 30216} {
		if m, ok := planStd.AudioStreamMatching(q, "mp4a.40.2"); !ok || len(m.URLs) != 1 {
			t.Fatalf("AudioStreamMatching(%d) = (%+v, %v), want matched", q, m, ok)
		}
	}
	if _, ok := planStd.AudioStreamMatching(30251, "fLaC"); ok {
		t.Fatal("standard plan unexpectedly matched excluded 30251 stream")
	}

	// 2. Lossless mode: Audio=30251, FallbackAudio=30280, FallbackAudios=[30232, 30216].
	planHi, err := client.PlayURL(context.Background(), "BV1aud000001", 10002, PlaySelectionOptions{
		PreferredCodec:      "avc",
		TargetQn:            80,
		PreferLosslessAudio: true,
		PreferDolbyAudio:    true,
	})
	if err != nil {
		t.Fatalf("PlayURL(lossless): %v", err)
	}
	if planHi.Audio == nil || planHi.Audio.Quality != 30251 {
		t.Fatalf("lossless Audio = %+v, want 30251", planHi.Audio)
	}
	if planHi.FallbackAudio == nil || planHi.FallbackAudio.Quality != 30280 {
		t.Fatalf("lossless FallbackAudio = %+v, want 30280", planHi.FallbackAudio)
	}
	if len(planHi.FallbackAudios) != 2 || planHi.FallbackAudios[0].Quality != 30232 || planHi.FallbackAudios[1].Quality != 30216 {
		t.Fatalf("lossless FallbackAudios = %+v, want [30232, 30216]", planHi.FallbackAudios)
	}
	for _, tc := range []struct {
		q      int
		codecs string
	}{
		{30251, "fLaC"},
		{30280, "mp4a.40.2"},
		{30232, "mp4a.40.2"},
		{30216, "mp4a.40.2"},
	} {
		if m, ok := planHi.AudioStreamMatching(tc.q, tc.codecs); !ok || len(m.URLs) != 1 {
			t.Fatalf("lossless AudioStreamMatching(%d, %s) = (%+v, %v), want matched", tc.q, tc.codecs, m, ok)
		}
	}
}
