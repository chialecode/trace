package douyin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/credential"
	"github.com/chialecode/trace/internal/site"
)

func TestAdapterSetOnListWorksFetchedCallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const secUID = "MS4wLjABAAAA_SYNTH_CB_AUTHOR001"
	var returnEmpty atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if returnEmpty.Load() {
			_, _ = w.Write([]byte(`{"status_code":0,"aweme_list":[],"has_more":0,"max_cursor":0}`))
			return
		}
		b, _ := json.Marshal(map[string]any{
			"status_code": 0,
			"has_more":    0,
			"max_cursor":  0,
			"aweme_list": []any{
				map[string]any{
					"aweme_id":    "7610000000000000101",
					"aweme_type":  0,
					"desc":        "合成作品回调一",
					"create_time": 1763000100,
					"author": map[string]any{
						"uid":      "10001",
						"sec_uid":  secUID,
						"nickname": "回调合成作者",
					},
					"video": map[string]any{
						"width":    1920,
						"height":   1080,
						"duration": 12000,
						"play_addr": map[string]any{
							"url_list": []string{"https://v3-web.douyinvod.com/synth/cb101.mp4"},
						},
					},
				},
			},
		})
		_, _ = w.Write(b)
	}))
	defer srv.Close()

	store := openTestDouyinCredStore(t, true)
	client := NewClient(ClientOptions{
		CredStore:      store,
		AllowLocalhost: true,
		MinInterval:    -1,
		JitterMax:      -1,
		Entropy:        newDeterministicEntropy(0x71),
		Endpoints: Endpoints{
			AwemePost: srv.URL + "/aweme/v1/web/aweme/post/",
		},
	})
	adapter := NewAdapter(client)

	// Nil-safe when callback is unset.
	if _, err := adapter.FetchCreatorPosts(ctx, secUID, ""); err != nil {
		t.Fatalf("FetchCreatorPosts without callback failed: %v", err)
	}

	var mu sync.Mutex
	var captured [][]WorkDetail
	adapter.SetOnListWorksFetched(func(works []WorkDetail) {
		mu.Lock()
		cp := append([]WorkDetail(nil), works...)
		captured = append(captured, cp)
		mu.Unlock()
	})

	page, err := adapter.FetchCreatorPosts(ctx, secUID, "")
	if err != nil {
		t.Fatalf("FetchCreatorPosts with callback failed: %v", err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("len(page.Posts) = %d, want 1", len(page.Posts))
	}
	mu.Lock()
	if len(captured) != 1 || len(captured[0]) != 1 || captured[0][0].ID != "7610000000000000101" {
		t.Fatalf("captured callback works = %+v, want 1 work 7610000000000000101", captured)
	}
	mu.Unlock()

	// Empty works page must NOT invoke callback.
	returnEmpty.Store(true)
	if _, err := adapter.FetchCreatorPosts(ctx, secUID, ""); err != nil {
		t.Fatalf("empty FetchCreatorPosts failed: %v", err)
	}
	mu.Lock()
	if len(captured) != 1 {
		t.Fatalf("callback invoked on empty page: count = %d, want 1", len(captured))
	}
	mu.Unlock()

	// Resetting callback to nil is safe.
	adapter.SetOnListWorksFetched(nil)
	returnEmpty.Store(false)
	if _, err := adapter.FetchCreatorPosts(ctx, secUID, ""); err != nil {
		t.Fatalf("FetchCreatorPosts after clearing callback failed: %v", err)
	}
}

func TestDouyinWebIDPersistenceTTWIDBindingAndSingleFlightWarmup(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const secUID = "MS4wLjABAAAA_SYNTH_WEBID_AUTH1"
	const webID1 = "7555111122223333444"
	const webID2 = "7555999988887777666"

	var profileHits atomic.Int32
	var postWebIDsMu sync.Mutex
	var postWebIDs []string
	var activeTTWID atomic.Value
	activeTTWID.Store("ttwid_session_one")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/aweme/v1/web/user/profile/self/":
			profileHits.Add(1)
			// Brief pause so concurrent callers reliably coalesce onto single-flight warmup.
			time.Sleep(25 * time.Millisecond)
			if activeTTWID.Load().(string) == "ttwid_session_one" {
				w.Header().Set("cookie_ttwidinfo_webid", webID1)
			} else {
				w.Header().Set("cookie_ttwidinfo_webid", webID2)
			}
			_, _ = w.Write([]byte(`{"status_code":0,"user":{"uid":"10001","sec_uid":"MS4wLjABAAAA_SYNTH_SELF000001","nickname":"合成账号"}}`))
		case "/aweme/v1/web/aweme/post/":
			postWebIDsMu.Lock()
			postWebIDs = append(postWebIDs, r.URL.Query().Get("webid"))
			postWebIDsMu.Unlock()
			_, _ = w.Write([]byte(`{"status_code":0,"aweme_list":[],"has_more":0,"max_cursor":0}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	credPath := filepath.Join(t.TempDir(), "douyin_cred.json")
	store, _, err := credential.OpenSite(credential.SiteDouyin, credPath)
	if err != nil {
		t.Fatalf("OpenSite: %v", err)
	}
	if _, err := store.SaveVerifiedDouyinManual(map[string]string{
		"sessionid": "synth_sess_webid_1",
		"ttwid":     "ttwid_session_one",
		"msToken":   "SYNTH_MSTOKEN_WEBID_01==",
	}, credential.DouyinProfile{
		UID:    "10001",
		SecUID: "MS4wLjABAAAA_SYNTH_SELF000001",
		Uname:  "合成账号",
	}); err != nil {
		t.Fatalf("SaveVerifiedDouyinManual: %v", err)
	}

	enableWarmup := true
	client := NewClient(ClientOptions{
		CredStore:         store,
		AllowLocalhost:    true,
		MinInterval:       -1,
		JitterMax:         -1,
		WarmupServerWebID: &enableWarmup,
		Entropy:           newDeterministicEntropy(0x72),
		Endpoints: Endpoints{
			ProfileSelf: srv.URL + "/aweme/v1/web/user/profile/self/",
			AwemePost:   srv.URL + "/aweme/v1/web/aweme/post/",
		},
	})

	// 1. Concurrent ListUserPosts calls share ONE single-flight profile/self warmup and both send webID1.
	var wg sync.WaitGroup
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, callErr := client.ListUserPosts(ctx, UserPostsRequest{SecUID: secUID, MaxCursor: "0"})
			errs <- callErr
		}()
	}
	wg.Wait()
	close(errs)
	for callErr := range errs {
		if callErr != nil {
			t.Fatalf("concurrent ListUserPosts failed: %v", callErr)
		}
	}
	if got := profileHits.Load(); got != 1 {
		t.Fatalf("profile/self warmup hits for ttwid_1 = %d, want 1", got)
	}
	postWebIDsMu.Lock()
	if len(postWebIDs) != 3 {
		t.Fatalf("post calls = %d, want 3", len(postWebIDs))
	}
	for i, wid := range postWebIDs {
		if wid != webID1 {
			t.Fatalf("post[%d] webid = %q, want synced %q", i, wid, webID1)
		}
	}
	postWebIDs = nil
	postWebIDsMu.Unlock()

	// 2. recordSyncedWebID persisted webID1 to credential store -> survives client restart!
	if persisted := store.DouyinWebID(); persisted != webID1 {
		t.Fatalf("store.DouyinWebID() = %q, want %q", persisted, webID1)
	}
	restartedStore, _, err := credential.OpenSite(credential.SiteDouyin, credPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	if persisted := restartedStore.DouyinWebID(); persisted != webID1 {
		t.Fatalf("reopened store.DouyinWebID() = %q, want %q", persisted, webID1)
	}
	restartedClient := NewClient(ClientOptions{
		CredStore:      restartedStore,
		AllowLocalhost: true,
		MinInterval:    -1,
		JitterMax:      -1,
		Entropy:        newDeterministicEntropy(0x73),
	})
	if restartedClient.WebID() != webID1 {
		t.Fatalf("restartedClient.WebID() = %q, want persisted %q", restartedClient.WebID(), webID1)
	}

	// 3. Rotating ttwid invalidates prior ttwid's syncedWebID and triggers one fresh warmup -> webID2.
	activeTTWID.Store("ttwid_session_two")
	if _, err := store.SaveVerifiedDouyinManual(map[string]string{
		"sessionid": "synth_sess_webid_1",
		"ttwid":     "ttwid_session_two",
		"msToken":   "SYNTH_MSTOKEN_WEBID_01==",
	}, credential.DouyinProfile{
		UID:    "10001",
		SecUID: "MS4wLjABAAAA_SYNTH_SELF000001",
		Uname:  "合成账号",
	}); err != nil {
		t.Fatalf("rotate ttwid: %v", err)
	}
	if _, err := client.ListUserPosts(ctx, UserPostsRequest{SecUID: secUID, MaxCursor: "0"}); err != nil {
		t.Fatalf("ListUserPosts after ttwid rotation failed: %v", err)
	}
	if got := profileHits.Load(); got != 2 {
		t.Fatalf("profile/self warmup hits after ttwid rotation = %d, want 2", got)
	}
	postWebIDsMu.Lock()
	if len(postWebIDs) != 1 || postWebIDs[0] != webID2 {
		t.Fatalf("post webids after rotation = %v, want [%q]", postWebIDs, webID2)
	}
	postWebIDsMu.Unlock()
	if persisted := store.DouyinWebID(); persisted != webID2 {
		t.Fatalf("store.DouyinWebID() after rotation = %q, want %q", persisted, webID2)
	}

	// 4. LoginWithCookie with a brand-new ttwid where server omits cookie_ttwidinfo_webid
	//    must NOT carry over webID2; it generates and persists a fresh webid.
	srvNoHeader := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status_code":0,"user":{"uid":"10002","sec_uid":"MS4wLjABAAAA_SYNTH_SELF000002","nickname":"新登录账号"}}`))
	}))
	defer srvNoHeader.Close()

	loginClient := NewClient(ClientOptions{
		CredStore:      store,
		AllowLocalhost: true,
		MinInterval:    -1,
		JitterMax:      -1,
		Entropy:        newDeterministicEntropy(0x74),
		Endpoints: Endpoints{
			ProfileSelf: srvNoHeader.URL + "/aweme/v1/web/user/profile/self/",
		},
	})
	if _, err := loginClient.LoginWithCookie(ctx, "sessionid=synth_sess_new_3; ttwid=ttwid_session_three; msToken=SYNTH_MSTOKEN_NEW_03=="); err != nil {
		t.Fatalf("LoginWithCookie failed: %v", err)
	}
	afterLoginWebID := store.DouyinWebID()
	if afterLoginWebID == "" || afterLoginWebID == webID2 {
		t.Fatalf("LoginWithCookie on new ttwid carried over stale webid: got %q, stale %q", afterLoginWebID, webID2)
	}
}

func TestDouyinCookieHardwareConsistency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const secUID = "MS4wLjABAAAA_SYNTH_HW_CONSIST1"

	// 1. Direct BrowserProfile.WithCookieHardware checks valid values and invalid fallbacks.
	base := DeriveBrowserProfile("")
	aligned := base.WithCookieHardware(func(k string) string {
		switch k {
		case "dy_swidth":
			return "2560"
		case "dy_sheight":
			return "1440"
		case "device_web_cpu_core":
			return "16"
		case "device_web_memory_size":
			return "16"
		default:
			return ""
		}
	})
	if aligned.ScreenWidth != "2560" || aligned.ScreenHeight != "1440" || aligned.CPUCoreNum != "16" || aligned.DeviceMemory != "16" {
		t.Fatalf("aligned hardware mismatch: %+v", aligned)
	}
	if aligned.BrowserInfo == base.BrowserInfo {
		t.Fatalf("expected aligned BrowserInfo to differ from 1920x1080 default, got %q", aligned.BrowserInfo)
	}

	fallback := base.WithCookieHardware(func(k string) string {
		switch k {
		case "dy_swidth":
			return "not-a-number"
		case "dy_sheight":
			return "99999"
		case "device_web_cpu_core":
			return "0"
		case "device_web_memory_size":
			return "2048"
		default:
			return ""
		}
	})
	if fallback.ScreenWidth != "1920" || fallback.ScreenHeight != "1080" || fallback.CPUCoreNum != "12" || fallback.DeviceMemory != "8" {
		t.Fatalf("invalid cookie hardware must fall back to defaults, got %+v", fallback)
	}
	if fallback.BrowserInfo != base.BrowserInfo {
		t.Fatalf("fallback BrowserInfo = %q, want default %q", fallback.BrowserInfo, base.BrowserInfo)
	}

	// 2. End-to-end signed ListUserPosts request aligns query params and a_bogus BrowserInfo with active cookie.
	var capturedQuery url.Values
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capturedQuery = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status_code":0,"aweme_list":[],"has_more":0,"max_cursor":0}`))
	}))
	defer srv.Close()

	store := openTestDouyinCredStore(t, false)
	if _, err := store.SaveVerifiedDouyinManual(map[string]string{
		"sessionid":              "synth_sess_hw",
		"ttwid":                  "synth_ttwid_hw",
		"msToken":                "SYNTH_MSTOKEN_HW_0001==",
		"dy_swidth":              "2560",
		"dy_sheight":             "1440",
		"device_web_cpu_core":    "16",
		"device_web_memory_size": "16",
	}, credential.DouyinProfile{
		UID:    "10009",
		SecUID: "MS4wLjABAAAA_SYNTH_SELF_HW001",
		Uname:  "硬件一致测试",
	}); err != nil {
		t.Fatalf("SaveVerifiedDouyinManual: %v", err)
	}

	client := NewClient(ClientOptions{
		CredStore:      store,
		AllowLocalhost: true,
		MinInterval:    -1,
		JitterMax:      -1,
		Entropy:        newDeterministicEntropy(0x75),
		Endpoints: Endpoints{
			AwemePost: srv.URL + "/aweme/v1/web/aweme/post/",
		},
	})
	if _, err := client.ListUserPosts(ctx, UserPostsRequest{SecUID: secUID, MaxCursor: "0"}); err != nil {
		t.Fatalf("ListUserPosts failed: %v", err)
	}
	if capturedQuery.Get("screen_width") != "2560" ||
		capturedQuery.Get("screen_height") != "1440" ||
		capturedQuery.Get("cpu_core_num") != "16" ||
		capturedQuery.Get("device_memory") != "16" {
		t.Fatalf("query hardware mismatch: screen=%sx%s cpu=%s mem=%s",
			capturedQuery.Get("screen_width"), capturedQuery.Get("screen_height"),
			capturedQuery.Get("cpu_core_num"), capturedQuery.Get("device_memory"))
	}
	if capturedQuery.Get("a_bogus") == "" {
		t.Fatalf("expected non-empty a_bogus signature")
	}
}

func TestDouyinLiveEnterRoomOmitsOriginAndSharesStatusStream(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const webRID = "888877776666"
	var enterHits atomic.Int32
	var sawOrigin string
	var sawReferer string
	var sawSecFetchSite string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enterHits.Add(1)
		sawOrigin = r.Header.Get("Origin")
		sawReferer = r.Header.Get("Referer")
		sawSecFetchSite = r.Header.Get("Sec-Fetch-Site")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status_code": 0,
			"data": {
				"room_status": 0,
				"data": [{
					"id_str": "7412345678901234567",
					"status": 2,
					"title": "合成同源测试直播间",
					"create_time": 1763001000,
					"cover": {"url_list": ["https://p3-webcast.douyinpic.com/synth/live_cover.jpg"]},
					"owner": {"id_str": "9001", "sec_uid": "MS4wLjABAAAA_SYNTH_LIVE_OWN1", "nickname": "合成主播"},
					"stream_url": {
						"flv_pull_url": {"FULL_HD1": "https://pull-flv-l1.douyincdn.com/stage/stream-1_hd.flv"},
						"hls_pull_url_map": {"FULL_HD1": "https://pull-hls-l1.douyincdn.com/stage/stream-1_hd/playlist.m3u8"}
					}
				}],
				"user": {"id_str": "9001", "sec_uid": "MS4wLjABAAAA_SYNTH_LIVE_OWN1", "nickname": "合成主播"}
			}
		}`))
	}))
	defer srv.Close()

	store := openTestDouyinCredStore(t, true)
	client := NewClient(ClientOptions{
		CredStore:      store,
		AllowLocalhost: true,
		MinInterval:    -1,
		JitterMax:      -1,
		Entropy:        newDeterministicEntropy(0x76),
		Endpoints: Endpoints{
			LiveWebEnter: srv.URL + "/webcast/room/web/enter/",
		},
	})
	adapter := NewAdapter(client)

	st, plan, err := adapter.CheckLiveStatusWithStream(ctx, "MS4wLjABAAAA_SYNTH_LIVE_OWN1", webRID, []string{"avc", "hevc"})
	if err != nil {
		t.Fatalf("CheckLiveStatusWithStream failed: %v", err)
	}
	if enterHits.Load() != 1 {
		t.Fatalf("enterHits = %d, want 1", enterHits.Load())
	}
	if sawOrigin != "" {
		t.Fatalf("same-origin GET EnterLiveRoom must omit Origin header, got %q", sawOrigin)
	}
	if sawReferer != DefaultLiveReferer {
		t.Fatalf("Referer = %q, want %q", sawReferer, DefaultLiveReferer)
	}
	if sawSecFetchSite != "same-origin" {
		t.Fatalf("Sec-Fetch-Site = %q, want same-origin", sawSecFetchSite)
	}
	if st.Status != site.LiveStateLive || st.RoomID != "7412345678901234567" || st.Title != "合成同源测试直播间" || st.Uname != "合成主播" || st.LiveSince != 1763001000 {
		t.Fatalf("unexpected LiveStatus: %+v", st)
	}
	if len(plan.URLs) == 0 || plan.RoomID != "7412345678901234567" {
		t.Fatalf("unexpected LiveStreamPlan: %+v", plan)
	}

	// SelectLiveStreamWithStatus also returns both status + stream plan in 1 API call.
	plan2, st2, err := adapter.SelectLiveStreamWithStatus(ctx, "MS4wLjABAAAA_SYNTH_LIVE_OWN1", webRID, []string{"avc", "hevc"})
	if err != nil {
		t.Fatalf("SelectLiveStreamWithStatus failed: %v", err)
	}
	if enterHits.Load() != 2 {
		t.Fatalf("enterHits after SelectLiveStreamWithStatus = %d, want 2", enterHits.Load())
	}
	if st2.Status != site.LiveStateLive || len(plan2.URLs) == 0 {
		t.Fatalf("SelectLiveStreamWithStatus returned st=%+v plan=%+v", st2, plan2)
	}
}
