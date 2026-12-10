package douyin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/douyin/sign"
)

func syntheticStory25VideoPayload(awemeID string) string {
	return `{
		"status_code": 0,
		"aweme_detail": {
			"aweme_id": "` + awemeID + `",
			"aweme_type": 122,
			"is_story": 1,
			"story_ttl": 86400,
			"desc": "合成日常视频 #日常测试",
			"create_time": 1764300000,
			"duration": 15000,
			"author": {
				"uid": "1000000000000099",
				"sec_uid": "MS4wLjABAAAA_SYNTHETIC_STORY_USER_01",
				"unique_id": "synth_story_creator",
				"nickname": "合成日常作者",
				"avatar_larger": {
					"url_list": ["https://p3-pc.douyinpic.com/aweme/1080x1080/synth_avatar.jpeg"]
				}
			},
			"video": {
				"width": 1080,
				"height": 1920,
				"duration": 15000,
				"play_addr": {
					"uri": "v0d00fg10000syntheticstoryvid01",
					"width": 1080,
					"height": 1920,
					"data_size": 2400000,
					"url_list": [
						"http://v26-web.douyinvod.com/synthetic/story_1080p.mp4"
					]
				},
				"bit_rate": [
					{
						"gear_name": "normal_1080_0",
						"quality_type": 2,
						"bit_rate": 2500000,
						"is_h265": 0,
						"FPS": 30,
						"format": "mp4",
						"play_addr": {
							"uri": "v0d00fg10000syntheticstoryvid01",
							"width": 1080,
							"height": 1920,
							"data_size": 2400000,
							"url_list": [
								"https://v26-web.douyinvod.com/synthetic/story_1080p.mp4"
							]
						}
					}
				],
				"origin_cover": {
					"url_list": ["https://p3-pc.douyinpic.com/tos-cn-p-0015/synth_cover.jpeg"]
				}
			},
			"music": {
				"id_str": "7300000000000009901",
				"title": "合成日常原声",
				"author": "合成日常作者",
				"duration": 15,
				"is_original_sound": true,
				"play_url": {
					"url_list": ["https://sf3-cdn-tos.douyinstatic.com/obj/ies-music/synth_story.mp3"]
				}
			},
			"statistics": {
				"digg_count": 42,
				"comment_count": 3,
				"collect_count": 5,
				"share_count": 2,
				"play_count": 0
			},
			"text_extra": [
				{"type": 1, "hashtag_name": "日常测试", "hashtag_id": "1600000000000001"}
			]
		}
	}`
}

func syntheticStory25NotePayload(awemeID string) string {
	return `{
		"status_code": 0,
		"aweme_detail": {
			"aweme_id": "` + awemeID + `",
			"aweme_type": 68,
			"is_story": 1,
			"story_ttl": 86400,
			"desc": "合成日常图文",
			"create_time": 1764300100,
			"author": {
				"uid": "1000000000000099",
				"sec_uid": "MS4wLjABAAAA_SYNTHETIC_STORY_USER_01",
				"nickname": "合成日常作者"
			},
			"images": [
				{
					"uri": "tos-cn-i-0813/synth_story_img_01",
					"width": 1080,
					"height": 1440,
					"url_list": [
						"http://p3-sign.douyinpic.com/tos-cn-i-0813/synth_story_img_01~tplv-dy-aweme-images:q75.heic",
						"https://p3-sign.douyinpic.com/tos-cn-i-0813/synth_story_img_01~tplv-dy-aweme-images:q75.jpeg"
					]
				}
			],
			"music": {
				"id_str": "7300000000000009902",
				"title": "合成日常图文配乐",
				"author": "配乐作者",
				"duration": 20,
				"is_original_sound": false,
				"play_url": {
					"url_list": ["https://sf3-cdn-tos.douyinstatic.com/obj/ies-music/synth_story_note.mp3"]
				}
			}
		}
	}`
}

func syntheticStory25FilterPayload(awemeID string) string {
	return `{"status_code":0,"aweme_detail":null,"filter_detail":{"aweme_id":"` + awemeID + `","filter_reason":"story_25_filter","notice":"","detail_msg":""}}`
}

func TestStory25FallbackVideoAndNoteSuccessWithStrictZeroCookieIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openTestDouyinCredStore(t, true)
	const fixedNowSec = int64(1764300000)

	// Collect all active user secrets from the logged-in store to prove zero leakage.
	userSecrets := []string{
		store.CookieValue("sessionid"),
		store.CookieValue("sessionid_ss"),
		store.CookieValue("ttwid"),
		store.CookieValue("uifid"),
		store.CookieValue("msToken"),
		store.CookieValue("s_v_web_id"),
	}

	var (
		webCalls       atomic.Int32
		regCalls       atomic.Int32
		appDetailCalls atomic.Int32
		mu             sync.Mutex
		registeredDev  string
		registeredIID  string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/aweme/detail/":
			webCalls.Add(1)
			if r.Header.Get("Cookie") == "" {
				t.Errorf("web aweme/detail unexpectedly lacked user Cookie")
			}
			awemeID := r.URL.Query().Get("aweme_id")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(syntheticStory25FilterPayload(awemeID)))

		case "/service/2/device_register/":
			regCalls.Add(1)
			bodyBytes, _ := io.ReadAll(r.Body)
			bodyStr := string(bodyBytes)

			// STRICT ZERO USER COOKIE ISOLATION assertions.
			assertZeroUserCookieRequest(t, r, bodyStr, userSecrets)
			if r.Method != http.MethodPost {
				t.Errorf("device_register method = %s, want POST", r.Method)
			}
			if r.URL.Query().Get("aid") != "1128" {
				t.Errorf("device_register aid = %q, want 1128", r.URL.Query().Get("aid"))
			}
			if !strings.Contains(r.Header.Get("User-Agent"), "com.ss.android.ugc.aweme/") {
				t.Errorf("device_register UA = %q, want Android App UA", r.Header.Get("User-Agent"))
			}
			kh, err := strconv.ParseInt(r.Header.Get(sign.HeaderXKhronos), 10, 64)
			if err != nil || kh != fixedNowSec {
				t.Errorf("device_register X-Khronos = %q, want %d", r.Header.Get(sign.HeaderXKhronos), fixedNowSec)
			}
			wantXG := sign.XGorgon(r.URL.RawQuery, bodyStr, "", kh)
			if gotXG := r.Header.Get(sign.HeaderXGorgon); gotXG != wantXG {
				t.Errorf("device_register X-Gorgon = %q, want %q", gotXG, wantXG)
			}
			wantStub := sign.XSSStub(bodyStr)
			if gotStub := r.Header.Get(sign.HeaderXSSStub); gotStub != wantStub {
				t.Errorf("device_register X-SS-STUB = %q, want %q", gotStub, wantStub)
			}

			mu.Lock()
			registeredDev = "70000000000000011"
			registeredIID = "70000000000000022"
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_id_str":"70000000000000011","install_id_str":"70000000000000022","new_user":1}`))

		case "/aweme/v1/aweme/detail/":
			appDetailCalls.Add(1)
			assertZeroUserCookieRequest(t, r, "", userSecrets)
			if r.Method != http.MethodGet {
				t.Errorf("app detail method = %s, want GET", r.Method)
			}
			if r.URL.Query().Get("aid") != "1128" {
				t.Errorf("app detail aid = %q, want 1128", r.URL.Query().Get("aid"))
			}
			mu.Lock()
			wantDev, wantIID := registeredDev, registeredIID
			mu.Unlock()
			if r.URL.Query().Get("device_id") != wantDev || r.URL.Query().Get("iid") != wantIID {
				t.Errorf("app detail device_id/iid mismatch: got (%q,%q), want (%q,%q)",
					r.URL.Query().Get("device_id"), r.URL.Query().Get("iid"), wantDev, wantIID)
			}
			kh, err := strconv.ParseInt(r.Header.Get(sign.HeaderXKhronos), 10, 64)
			if err != nil || kh != fixedNowSec {
				t.Errorf("app detail X-Khronos = %q, want %d", r.Header.Get(sign.HeaderXKhronos), fixedNowSec)
			}
			wantXG := sign.XGorgon(r.URL.RawQuery, "", "", kh)
			if gotXG := r.Header.Get(sign.HeaderXGorgon); gotXG != wantXG {
				t.Errorf("app detail X-Gorgon = %q, want %q", gotXG, wantXG)
			}
			if r.Header.Get(sign.HeaderXSSStub) != "" {
				t.Errorf("app detail GET must not carry X-SS-STUB")
			}

			awemeID := r.URL.Query().Get("aweme_id")
			w.Header().Set("Content-Type", "application/json")
			if awemeID == "7300000000000000011" {
				_, _ = w.Write([]byte(syntheticStory25VideoPayload(awemeID)))
			} else {
				_, _ = w.Write([]byte(syntheticStory25NotePayload(awemeID)))
			}

		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(ClientOptions{
		CredStore: store,
		Endpoints: Endpoints{
			AwemeDetail:       srv.URL + "/aweme/v1/web/aweme/detail/",
			AppDeviceRegister: srv.URL + "/service/2/device_register/",
			AppAwemeDetail:    srv.URL + "/aweme/v1/aweme/detail/",
			PlayOriginal:      srv.URL + "/aweme/v1/play/",
		},
		AllowLocalhost: true,
		MinInterval:    -1,
		Now:            func() time.Time { return time.Unix(fixedNowSec, 0).UTC() },
		Entropy:        newDeterministicEntropy(0x41),
	})

	// 1. Story25 video: registers anonymous device once, fetches App detail, parses full WorkDetail.
	vid, err := client.GetWorkDetail(ctx, "7300000000000000011", StreamSelectOptions{PreferredCodec: "avc"})
	if err != nil {
		t.Fatalf("GetWorkDetail(story25 video) failed: %v", err)
	}
	if vid.Kind != WorkKindVideo || !vid.IsStory {
		t.Fatalf("vid.Kind=%q IsStory=%v, want video + true", vid.Kind, vid.IsStory)
	}
	if vid.Video == nil || vid.Video.Width != 1080 || vid.Video.Height != 1920 || len(vid.OriginalURLs) == 0 {
		t.Fatalf("unexpected Story25 video stream/originals: video=%+v orig=%v", vid.Video, vid.OriginalURLs)
	}
	if vid.Author.SecUID != "MS4wLjABAAAA_SYNTHETIC_STORY_USER_01" || vid.CreateTime != 1764300000 {
		t.Fatalf("unexpected Story25 author/time: %+v %d", vid.Author, vid.CreateTime)
	}
	if vid.Music == nil || !vid.Music.IsOriginalSound || len(vid.Music.PlayURLs) != 1 {
		t.Fatalf("unexpected Story25 music: %+v", vid.Music)
	}
	if regCalls.Load() != 1 || appDetailCalls.Load() != 1 {
		t.Fatalf("calls = reg:%d detail:%d, want 1/1", regCalls.Load(), appDetailCalls.Load())
	}

	// 2. Story25 note: reuses cached in-memory anonymous device (regCalls stays 1!) and ranks .jpeg over .heic.
	note, err := client.GetWorkDetail(ctx, "7300000000000000012", StreamSelectOptions{PreferredCodec: "avc"})
	if err != nil {
		t.Fatalf("GetWorkDetail(story25 note) failed: %v", err)
	}
	if note.Kind != WorkKindNote || !note.IsStory || len(note.Pages) != 1 {
		t.Fatalf("unexpected Story25 note: kind=%q isStory=%v pages=%d", note.Kind, note.IsStory, len(note.Pages))
	}
	if len(note.Pages[0].ImageURLs) != 2 || !strings.HasSuffix(note.Pages[0].ImageURLs[0], ".jpeg") {
		t.Fatalf("expected .jpeg ranked before .heic, got %v", note.Pages[0].ImageURLs)
	}
	if regCalls.Load() != 1 || appDetailCalls.Load() != 2 {
		t.Fatalf("expected cached device reuse: reg:%d detail:%d, want 1/2", regCalls.Load(), appDetailCalls.Load())
	}

	// 3. Adapter.PlanDownload works end-to-end on Story25 works.
	adapter := NewAdapter(client)
	plan, err := adapter.PlanDownload(ctx, "7300000000000000011", 1)
	if err != nil {
		t.Fatalf("Adapter.PlanDownload(story25) failed: %v", err)
	}
	if plan.Kind != "single_mp4" || plan.TargetID != "7300000000000000011" || len(plan.VideoURLs) == 0 {
		t.Fatalf("unexpected Story25 download plan: %+v", plan)
	}

	// 4. Verify credential.Store was never polluted with anonymous device credentials.
	if store.CookieValue("device_id") != "" || store.CookieValue("iid") != "" {
		t.Fatal("credential.Store must never store anonymous App device identifiers")
	}
}

func assertZeroUserCookieRequest(t *testing.T, r *http.Request, bodyStr string, userSecrets []string) {
	t.Helper()
	if ck := r.Header.Get("Cookie"); ck != "" {
		t.Errorf("%s leaked non-empty Cookie header", r.URL.Path)
	}
	for _, forbidden := range []string{"Referer", "Origin", "uifid", "x-secsdk-web-signature", "x-secsdk-web-expire", "Sec-Ch-Ua"} {
		if v := r.Header.Get(forbidden); v != "" {
			t.Errorf("%s must not carry web header %s=%q", r.URL.Path, forbidden, v)
		}
	}
	q := r.URL.RawQuery
	for _, secret := range userSecrets {
		s := strings.TrimSpace(secret)
		if s == "" {
			continue
		}
		if strings.Contains(q, s) || strings.Contains(bodyStr, s) {
			t.Errorf("%s leaked user credential material in query/body", r.URL.Path)
		}
		for k, vals := range r.Header {
			for _, v := range vals {
				if strings.Contains(v, s) {
					t.Errorf("%s leaked user credential material in header %s", r.URL.Path, k)
				}
			}
		}
	}
}

func TestStory25DeviceRegisterSingleFlight(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openTestDouyinCredStore(t, true)

	var regCalls atomic.Int32
	regStarted := make(chan struct{})
	regRelease := make(chan struct{})
	var closeOnce sync.Once
	releaseGate := func() {
		closeOnce.Do(func() { close(regRelease) })
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/aweme/detail/":
			awemeID := r.URL.Query().Get("aweme_id")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(syntheticStory25FilterPayload(awemeID)))
		case "/service/2/device_register/":
			if regCalls.Add(1) == 1 {
				close(regStarted)
			}
			select {
			case <-regRelease:
			case <-r.Context().Done():
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_id_str":"70000000000000055","install_id_str":"70000000000000066"}`))
		case "/aweme/v1/aweme/detail/":
			awemeID := r.URL.Query().Get("aweme_id")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(syntheticStory25VideoPayload(awemeID)))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		releaseGate()
		srv.Close()
	})

	client := NewClient(ClientOptions{
		CredStore: store,
		Endpoints: Endpoints{
			AwemeDetail:       srv.URL + "/aweme/v1/web/aweme/detail/",
			AppDeviceRegister: srv.URL + "/service/2/device_register/",
			AppAwemeDetail:    srv.URL + "/aweme/v1/aweme/detail/",
		},
		AllowLocalhost: true,
		MinInterval:    -1,
		Now:            func() time.Time { return time.Unix(1764300000, 0).UTC() },
	})

	const workers = 5
	errs := make(chan error, workers)
	var wg sync.WaitGroup
	// Launch 1 worker first to enter device_register, then release once others are queued on singleflight.
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, err := client.GetWorkDetail(ctx, "7300000000000000100", StreamSelectOptions{})
		errs <- err
	}()
	select {
	case <-regStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for device_register start")
	}

	// Because serialGate is held by registerAnonymousAppDevice, test direct ensureAppDevice singleflight concurrency.
	for i := 1; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dev, err := client.ensureAppDevice(ctx)
			if err == nil && dev.deviceID != "70000000000000055" {
				err = io.ErrUnexpectedEOF
			}
			errs <- err
		}()
	}

	// Give concurrent waiters a moment to attach to the singleflight call before releasing.
	time.Sleep(30 * time.Millisecond)
	releaseGate()
	wg.Wait()
	close(errs)

	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Story25 singleflight call failed: %v", err)
		}
	}
	if got := regCalls.Load(); got != 1 {
		t.Fatalf("device_register calls = %d, want exactly 1 (singleflight)", got)
	}
}

func TestNonStory25FilterReasonsNeverTriggerAppFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openTestDouyinCredStore(t, true)

	cases := []struct {
		name     string
		body     string
		wantKind string
	}{
		{
			name:     "status_self_see_under_review",
			body:     `{"status_code":0,"aweme_detail":null,"filter_detail":{"aweme_id":"7300000000000000021","filter_reason":"status_self_see"}}`,
			wantKind: site.ErrKindUnavailable,
		},
		{
			name:     "images_base",
			body:     `{"status_code":0,"aweme_detail":null,"filter_detail":{"aweme_id":"7300000000000000022","filter_reason":"images_base"}}`,
			wantKind: site.ErrKindUnavailable,
		},
		{
			name:     "deleted_notice",
			body:     `{"status_code":0,"aweme_detail":null,"filter_detail":{"aweme_id":"7300000000000000023","filter_reason":"deleted","notice":"作品已删除"}}`,
			wantKind: site.ErrKindUnavailable,
		},
		{
			name:     "empty_aweme_detail_without_filter_detail_is_risk",
			body:     `{"status_code":0,"aweme_detail":null}`,
			wantKind: site.ErrKindRiskControl,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var appCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/aweme/v1/web/aweme/detail/" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(tc.body))
					return
				}
				appCalls.Add(1)
				http.Error(w, "app fallback must not be called", http.StatusInternalServerError)
			}))
			defer srv.Close()

			client := NewClient(ClientOptions{
				CredStore: store,
				Endpoints: Endpoints{
					AwemeDetail:       srv.URL + "/aweme/v1/web/aweme/detail/",
					AppDeviceRegister: srv.URL + "/service/2/device_register/",
					AppAwemeDetail:    srv.URL + "/aweme/v1/aweme/detail/",
				},
				AllowLocalhost: true,
				MinInterval:    -1,
			})

			_, err := client.GetWorkDetail(ctx, "7300000000000000021", StreamSelectOptions{})
			if !site.IsKind(err, tc.wantKind) {
				t.Fatalf("GetWorkDetail(%s) err = %v, want kind %q", tc.name, err, tc.wantKind)
			}
			if appCalls.Load() != 0 {
				t.Fatalf("non-Story25 case %s triggered %d App calls, want 0", tc.name, appCalls.Load())
			}
		})
	}
}

func TestStory25AntiRiskStopZeroRetryAndCooldown(t *testing.T) {
	t.Parallel()

	riskCases := []struct {
		name       string
		status     int
		headers    map[string]string
		body       string
		wantKind   string
		expectEvic bool
	}{
		{
			name:     "http_403_blocked",
			status:   http.StatusForbidden,
			body:     `Forbidden`,
			wantKind: site.ErrKindRateLimited,
		},
		{
			name:       "http_403_captcha_evicts_and_cools_down",
			status:     http.StatusForbidden,
			body:       `please complete verify captcha`,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:     "http_429_rate_limited",
			status:   http.StatusTooManyRequests,
			body:     `too many requests`,
			wantKind: site.ErrKindRateLimited,
		},
		{
			name:     "http_444_rate_limited",
			status:   444,
			body:     ``,
			wantKind: site.ErrKindRateLimited,
		},
		{
			name:       "http_302_redirect_stopped",
			status:     http.StatusFound,
			headers:    map[string]string{"Location": "https://verify.example/captcha"},
			body:       ``,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:       "http_200_empty_body_evicts_and_cools_down",
			status:     http.StatusOK,
			body:       ``,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:       "http_200_bdturing_header",
			status:     http.StatusOK,
			headers:    map[string]string{"x-vc-bdturing-parameters": "synthetic_challenge"},
			body:       `{}`,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:       "http_200_captcha_json",
			status:     http.StatusOK,
			body:       `{"status_code":0,"verify_center_decision_conf":{"type":"slide"}}`,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:       "status_code_8_risk_control",
			status:     http.StatusOK,
			body:       `{"status_code":8,"status_msg":"risk"}`,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:       "status_code_2154_risk_control",
			status:     http.StatusOK,
			body:       `{"status_code":2154,"status_msg":"rate limit"}`,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:       "status_code_2156_risk_control",
			status:     http.StatusOK,
			body:       `{"status_code":2156,"status_msg":"verify required"}`,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:       "status_code_2483_anonymous_reject_risk_control",
			status:     http.StatusOK,
			body:       `{"status_code":2483,"status_msg":"anonymous rejected"}`,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:       "status_code_10000_risk_control",
			status:     http.StatusOK,
			body:       `{"status_code":10000,"status_msg":"gateway verify"}`,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
		{
			name:       "status_code_10001_risk_control",
			status:     http.StatusOK,
			body:       `{"status_code":10001,"status_msg":"gateway verify"}`,
			wantKind:   site.ErrKindRiskControl,
			expectEvic: true,
		},
	}

	for _, tc := range riskCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := openTestDouyinCredStore(t, true)
			var nowMu sync.Mutex
			now := time.Unix(1764300000, 0).UTC()
			getNow := func() time.Time {
				nowMu.Lock()
				defer nowMu.Unlock()
				return now
			}

			var (
				regCalls       atomic.Int32
				appDetailCalls atomic.Int32
				breakerHits    atomic.Int32
				authExpired    atomic.Bool
				failAppDetail  atomic.Bool
			)
			failAppDetail.Store(true)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/aweme/v1/web/aweme/detail/":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(syntheticStory25FilterPayload(r.URL.Query().Get("aweme_id"))))
				case "/service/2/device_register/":
					n := regCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					resp, _ := json.Marshal(map[string]string{
						"device_id_str":  "7000000000000010" + strconv.Itoa(int(n)),
						"install_id_str": "7000000000000020" + strconv.Itoa(int(n)),
					})
					_, _ = w.Write(resp)
				case "/aweme/v1/aweme/detail/":
					appDetailCalls.Add(1)
					if failAppDetail.Load() {
						for k, v := range tc.headers {
							w.Header().Set(k, v)
						}
						w.WriteHeader(tc.status)
						_, _ = w.Write([]byte(tc.body))
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(syntheticStory25VideoPayload(r.URL.Query().Get("aweme_id"))))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			client := NewClient(ClientOptions{
				CredStore: store,
				Endpoints: Endpoints{
					AwemeDetail:       srv.URL + "/aweme/v1/web/aweme/detail/",
					AppDeviceRegister: srv.URL + "/service/2/device_register/",
					AppAwemeDetail:    srv.URL + "/aweme/v1/aweme/detail/",
				},
				AllowLocalhost: true,
				MinInterval:    -1,
				Now:            getNow,
			})
			client.SetAutomaticRequestHandlers(nil, func(_ string, _ error) {
				breakerHits.Add(1)
			})
			client.SetAuthExpiredHandler(func(_ string) {
				authExpired.Store(true)
			})

			autoCtx := site.WithAutomaticRequests(context.Background(), "subscription")
			_, err := client.GetWorkDetail(autoCtx, "7300000000000000031", StreamSelectOptions{})
			if !site.IsKind(err, tc.wantKind) {
				t.Fatalf("%s: err = %v, want kind %q", tc.name, err, tc.wantKind)
			}
			if appDetailCalls.Load() != 1 {
				t.Fatalf("%s: appDetailCalls = %d, want 1 (zero retries on risk/rate limit)", tc.name, appDetailCalls.Load())
			}
			if breakerHits.Load() == 0 {
				t.Fatalf("%s: expected automatic circuit breaker notification", tc.name)
			}
			if authExpired.Load() || !store.HasActiveCredential() {
				t.Fatalf("%s: cookieless App failure must NEVER expire user credentials", tc.name)
			}
			if strings.Contains(err.Error(), "7000000000000010") || strings.Contains(err.Error(), "7000000000000020") {
				t.Fatalf("%s: error leaked ephemeral device identifiers: %q", tc.name, err.Error())
			}

			// During cooldown: must NOT send any App HTTP requests.
			_, coolErr := client.GetWorkDetail(context.Background(), "7300000000000000031", StreamSelectOptions{})
			if !site.IsKind(coolErr, site.ErrKindRateLimited) {
				t.Fatalf("%s: cooldown call err = %v, want rate_limited", tc.name, coolErr)
			}
			if appDetailCalls.Load() != 1 {
				t.Fatalf("%s: cooldown call unexpectedly hit App endpoint (%d calls)", tc.name, appDetailCalls.Load())
			}

			// After cooldown expires: succeeds cleanly (re-registering if device was evicted).
			failAppDetail.Store(false)
			nowMu.Lock()
			now = now.Add(appFallbackCooldownDuration + time.Second)
			nowMu.Unlock()
			work, err := client.GetWorkDetail(context.Background(), "7300000000000000031", StreamSelectOptions{})
			if err != nil {
				t.Fatalf("%s: post-cooldown GetWorkDetail failed: %v", tc.name, err)
			}
			if work.ID != "7300000000000000031" || !work.IsStory {
				t.Fatalf("%s: unexpected post-cooldown work: %+v", tc.name, work)
			}
			wantRegs := int32(1)
			if tc.expectEvic {
				wantRegs = 2
			}
			if regCalls.Load() != wantRegs {
				t.Fatalf("%s: post-cooldown regCalls = %d, want %d", tc.name, regCalls.Load(), wantRegs)
			}
		})
	}
}

func TestStory25AppUnavailableDoesNotTriggerCooldownOrAuthExpiry(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openTestDouyinCredStore(t, true)
	var regCalls, appCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/aweme/v1/web/aweme/detail/":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(syntheticStory25FilterPayload(r.URL.Query().Get("aweme_id"))))
		case "/service/2/device_register/":
			regCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_id_str":"70000000000000088","install_id_str":"70000000000000099"}`))
		case "/aweme/v1/aweme/detail/":
			appCalls.Add(1)
			awemeID := r.URL.Query().Get("aweme_id")
			w.Header().Set("Content-Type", "application/json")
			if awemeID == "7300000000000000041" {
				_, _ = w.Write([]byte(`{"status_code":0,"aweme_detail":null}`))
				return
			}
			_, _ = w.Write([]byte(syntheticStory25VideoPayload(awemeID)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(ClientOptions{
		CredStore: store,
		Endpoints: Endpoints{
			AwemeDetail:       srv.URL + "/aweme/v1/web/aweme/detail/",
			AppDeviceRegister: srv.URL + "/service/2/device_register/",
			AppAwemeDetail:    srv.URL + "/aweme/v1/aweme/detail/",
		},
		AllowLocalhost: true,
		MinInterval:    -1,
	})

	_, err := client.GetWorkDetail(ctx, "7300000000000000041", StreamSelectOptions{})
	if !site.IsKind(err, site.ErrKindUnavailable) {
		t.Fatalf("expired story err = %v, want unavailable", err)
	}
	if strings.Contains(err.Error(), "登录") {
		t.Fatalf("unavailable Story25 message must not ask user to re-login: %q", err.Error())
	}
	if !store.HasActiveCredential() {
		t.Fatal("user credential must stay active")
	}

	// Next valid Story25 succeeds immediately with the same cached anonymous device (no cooldown, no re-register).
	work, err := client.GetWorkDetail(ctx, "7300000000000000042", StreamSelectOptions{})
	if err != nil {
		t.Fatalf("subsequent Story25 failed: %v", err)
	}
	if work.ID != "7300000000000000042" || regCalls.Load() != 1 || appCalls.Load() != 2 {
		t.Fatalf("unexpected subsequent Story25 state: id=%q reg=%d app=%d", work.ID, regCalls.Load(), appCalls.Load())
	}
}

func TestStory25AppEndpointHostAllowlistBlocked(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openTestDouyinCredStore(t, true)

	client := NewClient(ClientOptions{
		CredStore: store,
		Endpoints: Endpoints{
			AwemeDetail:       "https://www.douyin.com/aweme/v1/web/aweme/detail/",
			AppDeviceRegister: "https://evil.example/service/2/device_register/",
			AppAwemeDetail:    "https://api.amemv.com/aweme/v1/aweme/detail/",
		},
		MinInterval: -1,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Hostname() == "www.douyin.com" {
				return jsonHTTPResponse(http.StatusOK, syntheticStory25FilterPayload("7300000000000000051"), nil), nil
			}
			t.Fatalf("unexpected outbound request to disallowed host %s", req.URL.Host)
			return nil, io.EOF
		}),
	})

	_, err := client.GetWorkDetail(ctx, "7300000000000000051", StreamSelectOptions{})
	if !site.IsKind(err, site.ErrKindBlocked) {
		t.Fatalf("disallowed App host err = %v, want blocked", err)
	}
}

func TestResolveLinkStoryPathAndUserPostsStoryMetadata(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := openTestDouyinCredStore(t, true)

	client := NewClient(ClientOptions{
		CredStore:   store,
		MinInterval: -1,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/aweme/post/") {
				return jsonHTTPResponse(http.StatusOK, `{
					"status_code": 0,
					"has_more": 0,
					"max_cursor": 0,
					"aweme_list": [{
						"aweme_id": "7300000000000000061",
						"aweme_type": 122,
						"is_story": 1,
						"story_ttl": 86400,
						"desc": "列表里的日常作品",
						"create_time": 1764300200,
						"author": {
							"uid": "1000000000000099",
							"sec_uid": "MS4wLjABAAAA_SYNTHETIC_STORY_USER_01",
							"nickname": "合成日常作者"
						},
						"video": {
							"width": 1080,
							"height": 1920,
							"duration": 10000,
							"play_addr": {
								"uri": "v0d00fg10000syntheticstorylist01",
								"width": 1080,
								"height": 1920,
								"url_list": ["https://v26-web.douyinvod.com/synthetic/list_story.mp4"]
							}
						}
					}]
				}`, nil), nil
			}
			return nil, io.EOF
		}),
	})

	for _, rawURL := range []string{
		"https://www.douyin.com/story/7300000000000000061",
		"https://www.iesdouyin.com/share/story/7300000000000000061/?region=CN",
	} {
		target, err := client.ResolveLink(ctx, rawURL)
		if err != nil {
			t.Fatalf("ResolveLink(%q) failed: %v", rawURL, err)
		}
		if target.Kind != "video" || target.ID != "7300000000000000061" {
			t.Fatalf("ResolveLink(%q) = %+v, want video 7300000000000000061", rawURL, target)
		}
	}

	page, err := client.ListUserPosts(ctx, UserPostsRequest{
		SecUID: "MS4wLjABAAAA_SYNTHETIC_STORY_USER_01",
	})
	if err != nil {
		t.Fatalf("ListUserPosts failed: %v", err)
	}
	if len(page.Works) != 1 || !page.Works[0].IsStory || page.Works[0].ID != "7300000000000000061" {
		t.Fatalf("unexpected ListUserPosts story item: %+v", page.Works)
	}
}

func TestStory25DeviceRegisterSingleflightIsolatesAutoQuotaFromManual(t *testing.T) {
	t.Parallel()
	store := openTestDouyinCredStore(t, true)
	budgetEntered := make(chan struct{})
	releaseBudget := make(chan struct{})
	var regCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/service/2/device_register/":
			regCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"device_id_str":"70000000000000077","install_id_str":"70000000000000078"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(ClientOptions{
		CredStore: store,
		Endpoints: Endpoints{
			AppDeviceRegister: srv.URL + "/service/2/device_register/",
			AppAwemeDetail:    srv.URL + "/aweme/v1/aweme/detail/",
		},
		AllowLocalhost: true,
		MinInterval:    -1,
	})
	client.SetAutomaticRequestHandlers(func(_ context.Context, _ string, endpoint string) error {
		close(budgetEntered)
		<-releaseBudget
		return &site.Error{
			Site:     site.Douyin,
			Kind:     site.ErrKindQuota,
			Endpoint: endpoint,
			Message:  "automatic quota reached",
		}
	}, nil)

	autoErrCh := make(chan error, 1)
	go func() {
		_, err := client.ensureAppDevice(site.WithAutomaticRequests(context.Background(), "subscription"))
		autoErrCh <- err
	}()
	<-budgetEntered

	manualResCh := make(chan struct {
		dev appDeviceIdentity
		err error
	}, 1)
	go func() {
		dev, err := client.ensureAppDevice(context.Background())
		manualResCh <- struct {
			dev appDeviceIdentity
			err error
		}{dev: dev, err: err}
	}()

	// Let the manual goroutine park on the automatic leader's in-flight call.
	time.Sleep(25 * time.Millisecond)
	close(releaseBudget)

	if err := <-autoErrCh; !site.IsKind(err, site.ErrKindQuota) {
		t.Fatalf("automatic leader err = %v, want quota", err)
	}
	res := <-manualResCh
	if res.err != nil {
		t.Fatalf("manual waiter must not fail with automatic quota error: %v", res.err)
	}
	if res.dev.deviceID != "70000000000000077" || regCalls.Load() != 1 {
		t.Fatalf("unexpected manual registration result: dev=%+v regCalls=%d", res.dev, regCalls.Load())
	}
}

func TestStory25AppBadRequestStatusCodesDoNotTriggerCooldownOrUnavailable(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	for _, statusCode := range []int{2, 5} {
		statusCode := statusCode
		t.Run("status_"+strconv.Itoa(statusCode), func(t *testing.T) {
			t.Parallel()
			store := openTestDouyinCredStore(t, true)
			var regCalls, appCalls atomic.Int32

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/aweme/v1/web/aweme/detail/":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(syntheticStory25FilterPayload(r.URL.Query().Get("aweme_id"))))
				case "/service/2/device_register/":
					regCalls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"device_id_str":"70000000000000066","install_id_str":"70000000000000067"}`))
				case "/aweme/v1/aweme/detail/":
					appCalls.Add(1)
					awemeID := r.URL.Query().Get("aweme_id")
					w.Header().Set("Content-Type", "application/json")
					if awemeID == "7300000000000000081" {
						_, _ = w.Write([]byte(`{"status_code":` + strconv.Itoa(statusCode) + `,"status_msg":"invalid parameter"}`))
						return
					}
					_, _ = w.Write([]byte(syntheticStory25VideoPayload(awemeID)))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()

			client := NewClient(ClientOptions{
				CredStore: store,
				Endpoints: Endpoints{
					AwemeDetail:       srv.URL + "/aweme/v1/web/aweme/detail/",
					AppDeviceRegister: srv.URL + "/service/2/device_register/",
					AppAwemeDetail:    srv.URL + "/aweme/v1/aweme/detail/",
				},
				AllowLocalhost: true,
				MinInterval:    -1,
			})

			_, err := client.GetWorkDetail(ctx, "7300000000000000081", StreamSelectOptions{})
			if !site.IsKind(err, site.ErrKindBadRequest) {
				t.Fatalf("status_code=%d err = %v, want bad_request", statusCode, err)
			}
			// Subsequent Story25 succeeds immediately without cooldown or device re-registration.
			work, err := client.GetWorkDetail(ctx, "7300000000000000082", StreamSelectOptions{})
			if err != nil {
				t.Fatalf("subsequent Story25 after status_code=%d failed: %v", statusCode, err)
			}
			if work.ID != "7300000000000000082" || regCalls.Load() != 1 || appCalls.Load() != 2 {
				t.Fatalf("unexpected post-bad-request state: id=%q reg=%d app=%d", work.ID, regCalls.Load(), appCalls.Load())
			}
		})
	}
}
