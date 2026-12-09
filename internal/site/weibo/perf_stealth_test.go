package weibo

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/chialecode/trace/internal/site"
)

func newPerfWeiboClient(t *testing.T, rawCookie string, handler http.HandlerFunc) (*Client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	store := newTestWeiboStore(t, rawCookie)
	client := NewClient(ClientOptions{
		CredStore: store,
		Endpoints: Endpoints{
			PCBasicInfo:         srv.URL + "/ajax/setting/getBasicInfo",
			ProfileInfo:         srv.URL + "/ajax/profile/info",
			StatusesMyMblog:     srv.URL + "/ajax/statuses/mymblog",
			StatusesShow:        srv.URL + "/ajax/statuses/show",
			StatusesLong:        srv.URL + "/ajax/statuses/longtext",
			StatusesEditHistory: srv.URL + "/ajax/statuses/editHistory",
			TVComponent:         srv.URL + "/tv/api/component",
			LikeList:            srv.URL + "/ajax/statuses/likelist",
			AllFavorites:        srv.URL + "/ajax/favorites/all_fav",
			QRImage:             srv.URL + "/sso/v2/qrcode/image",
			QRCheck:             srv.URL + "/sso/v2/qrcode/check",
			QRSsoLogin:          srv.URL + "/sso/login.php",
		},
		AllowLocalhost: true,
		MinInterval:    -1,
		JitterMax:      -1,
	})
	return client, srv
}

func TestAdapterSetOnListPostsFetched(t *testing.T) {
	t.Parallel()
	client, _ := newPerfWeiboClient(t, "SUB=_2A25_test_sub; SUBP=0033_test; XSRF-TOKEN=xsrf_1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/statuses/mymblog":
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"data": {
					"list": [{
						"idstr": "5100000000000001",
						"mblogid": "Q1list001",
						"created_at": "Sat Nov 21 15:00:00 +0800 2026",
						"text_raw": "列表首条合成微博",
						"user": {"idstr": "1000000001", "screen_name": "合成作者"}
					}],
					"since_id": ""
				}
			}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	adapter := NewAdapter(client)
	var mu sync.Mutex
	var captured []Post
	adapter.SetOnListPostsFetched(func(posts []Post) {
		mu.Lock()
		captured = append(captured, posts...)
		mu.Unlock()
	})

	page, err := adapter.FetchCreatorPosts(context.Background(), "1000000001", "")
	if err != nil {
		t.Fatalf("FetchCreatorPosts: %v", err)
	}
	if len(page.Posts) != 1 {
		t.Fatalf("posts = %d, want 1", len(page.Posts))
	}
	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 1 || captured[0].MblogID != "Q1list001" {
		t.Fatalf("captured callback posts = %+v, want Q1list001", captured)
	}

	// Clearing callback must be nil-safe.
	adapter.SetOnListPostsFetched(nil)
	if _, err := adapter.FetchCreatorPosts(context.Background(), "1000000001", ""); err != nil {
		t.Fatalf("FetchCreatorPosts with nil callback: %v", err)
	}
}

func TestClientEnrichLongTextSkipsShowAndEnrichesOrigin(t *testing.T) {
	t.Parallel()
	var showCalls atomic.Int32
	var longTextCalls atomic.Int32
	var gotReferers []string
	var refMu sync.Mutex

	client, _ := newPerfWeiboClient(t, "SUB=_2A25_test_sub; SUBP=0033_test; XSRF-TOKEN=xsrf_1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/statuses/show":
			showCalls.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		case "/ajax/statuses/longtext":
			longTextCalls.Add(1)
			refMu.Lock()
			gotReferers = append(gotReferers, r.Header.Get("Referer"))
			refMu.Unlock()
			id := r.URL.Query().Get("id")
			switch id {
			case "Qouter001":
				_, _ = w.Write([]byte(`{"ok":1,"data":{"longTextContent":"外层完整长文正文"}}`))
			case "Qorig0002":
				_, _ = w.Write([]byte(`{"ok":1,"data":{"longTextContent":"原博完整长文正文"}}`))
			default:
				t.Errorf("unexpected longtext id %q", id)
			}
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	post := Post{
		Mid:        "5100000000000010",
		MblogID:    "Qouter001",
		Author:     AuthorSummary{UID: "1000000001", ScreenName: "外层作者"},
		Text:       "截断外层...",
		IsLongText: true,
		Images:     []ImageAsset{{Index: 1, Kind: MediaKindImage, URL: "https://wx1.sinaimg.cn/large/pic1.jpg"}},
		Retweeted: &Post{
			Mid:        "5100000000000011",
			MblogID:    "Qorig0002",
			Author:     AuthorSummary{UID: "2000000002", ScreenName: "原作者"},
			Text:       "截断原博...",
			IsLongText: true,
		},
	}

	enriched, err := client.EnrichLongText(context.Background(), post)
	if err != nil {
		t.Fatalf("EnrichLongText: %v", err)
	}
	if showCalls.Load() != 0 {
		t.Fatalf("statuses/show calls = %d, want 0", showCalls.Load())
	}
	if longTextCalls.Load() != 2 {
		t.Fatalf("longtext calls = %d, want 2", longTextCalls.Load())
	}
	if enriched.Text != "外层完整长文正文" || !enriched.LongTextFetched {
		t.Fatalf("outer longtext not enriched: text=%q fetched=%v", enriched.Text, enriched.LongTextFetched)
	}
	if enriched.Retweeted == nil || enriched.Retweeted.Text != "原博完整长文正文" || !enriched.Retweeted.LongTextFetched {
		t.Fatalf("origin longtext not enriched: %+v", enriched.Retweeted)
	}
	if len(enriched.Images) != 1 || enriched.Images[0].URL != "https://wx1.sinaimg.cn/large/pic1.jpg" {
		t.Fatalf("existing images were lost: %+v", enriched.Images)
	}
	refMu.Lock()
	if len(gotReferers) != 2 || gotReferers[0] != "https://weibo.com/1000000001/Qouter001" || gotReferers[1] != "https://weibo.com/2000000002/Qorig0002" {
		t.Fatalf("contextual referers = %v", gotReferers)
	}
	refMu.Unlock()

	// Already fetched -> 0 additional requests.
	if _, err := client.EnrichLongText(context.Background(), enriched); err != nil {
		t.Fatalf("second EnrichLongText: %v", err)
	}
	if longTextCalls.Load() != 2 {
		t.Fatalf("already-fetched post triggered extra longtext calls: %d", longTextCalls.Load())
	}
}

func TestGetPostSkipsRedundantLongTextWhenShowReturnsFullBody(t *testing.T) {
	t.Parallel()
	var longTextCalls atomic.Int32
	var showReferer string
	fullText := strings.Repeat("这是一段超过一百四十个字符的完整微博正文内容用于验证跳过多余长文接口。", 6)

	client, _ := newPerfWeiboClient(t, "SUB=_2A25_test_sub; SUBP=0033_test; XSRF-TOKEN=xsrf_1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/ajax/statuses/show":
			showReferer = r.Header.Get("Referer")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":           1,
				"idstr":        "5236915630000001",
				"mblogid":      "Qfull0001",
				"created_at":   "Sat Nov 21 15:00:00 +0800 2026",
				"isLongText":   true,
				"text_raw":     fullText,
				"text":         fullText,
				"continue_tag": map[string]any{"title": "全文"},
				"user":         map[string]any{"idstr": "1000000001", "screen_name": "合成作者"},
			})
		case "/ajax/statuses/longtext":
			longTextCalls.Add(1)
			_, _ = w.Write([]byte(`{"ok":1,"data":{"longTextContent":"should not be needed"}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	post, err := client.GetPost(context.Background(), "Qfull0001", PostOptions{AuthorUID: "1000000001"})
	if err != nil {
		t.Fatalf("GetPost: %v", err)
	}
	if longTextCalls.Load() != 0 {
		t.Fatalf("longtext calls = %d, want 0 when statuses/show already returned full >140-rune text_raw", longTextCalls.Load())
	}
	if !post.LongTextFetched || post.Text != fullText {
		t.Fatalf("expected full text preserved with LongTextFetched=true, got fetched=%v len=%d", post.LongTextFetched, len(post.Text))
	}
	if showReferer != "https://weibo.com/1000000001/Qfull0001" {
		t.Fatalf("show Referer = %q, want contextual post URL", showReferer)
	}
}

func TestSessionCookieRotationOverlayAndLogoutReset(t *testing.T) {
	t.Parallel()
	var callNum atomic.Int32
	var secondCookieHeader string
	var secondXSRFHeader string

	client, _ := newPerfWeiboClient(t, "SUB=old_sub; SUBP=old_subp; WBPSESS=old_wbp; XSRF-TOKEN=old_xsrf", func(w http.ResponseWriter, r *http.Request) {
		n := callNum.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			w.Header().Add("Set-Cookie", "WBPSESS=new_wbp_rot; Path=/; HttpOnly")
			w.Header().Add("Set-Cookie", "SUB=new_sub_rot; Path=/; HttpOnly")
			w.Header().Add("Set-Cookie", "SUBP=new_subp_rot; Path=/")
			w.Header().Add("Set-Cookie", "XSRF-TOKEN=new_xsrf_rot; Path=/")
		} else {
			secondCookieHeader = r.Header.Get("Cookie")
			secondXSRFHeader = r.Header.Get("X-XSRF-TOKEN")
		}
		_, _ = w.Write([]byte(`{"ok":1,"data":{"user":{"idstr":"1000000001","screen_name":"测试"}}}`))
	})

	if _, err := client.GetUserProfile(context.Background(), "1000000001"); err != nil {
		t.Fatalf("first GetUserProfile: %v", err)
	}
	if _, err := client.GetUserProfile(context.Background(), "1000000001"); err != nil {
		t.Fatalf("second GetUserProfile: %v", err)
	}
	for _, want := range []string{"WBPSESS=new_wbp_rot", "SUB=new_sub_rot", "SUBP=new_subp_rot", "XSRF-TOKEN=new_xsrf_rot"} {
		if !strings.Contains(secondCookieHeader, want) {
			t.Fatalf("second Cookie header %q missing rotated cookie %q", secondCookieHeader, want)
		}
	}
	if secondXSRFHeader != "new_xsrf_rot" {
		t.Fatalf("second X-XSRF-TOKEN = %q, want new_xsrf_rot", secondXSRFHeader)
	}

	if err := client.LogoutCredential(); err != nil {
		t.Fatalf("LogoutCredential: %v", err)
	}
	client.sessionCookieMu.Lock()
	overlayCount := len(client.sessionCookieOverlay)
	client.sessionCookieMu.Unlock()
	if overlayCount != 0 {
		t.Fatalf("sessionCookieOverlay not cleared on logout: %d entries", overlayCount)
	}
}

func TestBareOKMinus100ReclassifiedWhenSessionStillAlive(t *testing.T) {
	t.Parallel()
	t.Run("alive_session_reclassified_to_risk_control", func(t *testing.T) {
		var basicInfoCalls atomic.Int32
		client, _ := newPerfWeiboClient(t, "SUB=_2A25_alive_sub; SUBP=0033_alive; XSRF-TOKEN=xsrf_alive", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/ajax/statuses/mymblog":
				_, _ = w.Write([]byte(`{"ok":-100}`))
			case "/ajax/setting/getBasicInfo":
				basicInfoCalls.Add(1)
				_, _ = w.Write([]byte(`{"ok":1,"data":{"uid":"1000000001","screen_name":"在线用户"}}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		_, err := client.GetUserPosts(context.Background(), UserPostsRequest{UID: "1000000001"})
		if err == nil {
			t.Fatal("expected error for bare ok=-100")
		}
		if site.KindOf(err) != site.ErrKindRiskControl {
			t.Fatalf("KindOf(err) = %q, want %q (err=%v)", site.KindOf(err), site.ErrKindRiskControl, err)
		}
		if basicInfoCalls.Load() != 1 {
			t.Fatalf("getBasicInfo verify calls = %d, want 1", basicInfoCalls.Load())
		}
		if !client.HasAuth() {
			t.Fatal("credential store was wrongly invalidated while getBasicInfo confirmed active session")
		}
	})

	t.Run("confirmed_expired_session_marks_auth_required", func(t *testing.T) {
		var basicInfoCalls atomic.Int32
		client, _ := newPerfWeiboClient(t, "SUB=_2A25_dead_sub; SUBP=0033_dead; XSRF-TOKEN=xsrf_dead", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/ajax/statuses/mymblog":
				_, _ = w.Write([]byte(`{"ok":-100}`))
			case "/ajax/setting/getBasicInfo":
				basicInfoCalls.Add(1)
				_, _ = w.Write([]byte(`{"ok":-100,"url":"https://passport.weibo.com/visitor/visitor"}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		_, err := client.GetUserPosts(context.Background(), UserPostsRequest{UID: "1000000001"})
		if err == nil {
			t.Fatal("expected auth_required error")
		}
		if site.KindOf(err) != site.ErrKindAuthRequired {
			t.Fatalf("KindOf(err) = %q, want %q (err=%v)", site.KindOf(err), site.ErrKindAuthRequired, err)
		}
		if basicInfoCalls.Load() != 1 {
			t.Fatalf("getBasicInfo verify calls = %d, want 1", basicInfoCalls.Load())
		}
		if client.HasAuth() {
			t.Fatal("confirmed expired credential should be marked expired")
		}
	})
}

func TestEditHistoryStopsBeforeTrailingEmptyPage2(t *testing.T) {
	t.Parallel()
	var pageCalls atomic.Int32
	var gotReferer string

	client, _ := newPerfWeiboClient(t, "SUB=_2A25_test_sub; SUBP=0033_test; XSRF-TOKEN=xsrf_1", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/ajax/statuses/editHistory" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		gotReferer = r.Header.Get("Referer")
		page := r.URL.Query().Get("page")
		pageCalls.Add(1)
		if page != "1" {
			t.Errorf("unexpected trailing page %q fetch", page)
			_, _ = w.Write([]byte(`{"ok":1,"statuses":[]}`))
			return
		}
		// total omitted, 2 revisions (< 10 page size) -> must stop after page 1!
		_, _ = w.Write([]byte(`{
			"ok": 1,
			"statuses": [
				{"id": 5100000000000099, "idstr": "5100000000000099", "mblogid": "Qedit0001", "created_at": "Sat Nov 21 15:10:00 +0800 2026", "text_raw": "修改后正文"},
				{"id": 5100000000000099, "idstr": "5100000000000099", "mblogid": "Qedit0001", "created_at": "Sat Nov 21 15:00:00 +0800 2026", "text_raw": "初始正文"}
			]
		}`))
	})

	revs, err := client.GetEditHistory(context.Background(), "5100000000000099", PostOptions{
		AuthorUID:         "1000000001",
		ExpectedEditCount: 1,
	})
	if err != nil {
		t.Fatalf("GetEditHistory: %v", err)
	}
	if pageCalls.Load() != 1 {
		t.Fatalf("editHistory calls = %d, want 1 (no trailing page 2)", pageCalls.Load())
	}
	if len(revs) != 2 {
		t.Fatalf("revs = %d, want 2", len(revs))
	}
	if gotReferer != "https://weibo.com/1000000001/P0000001B" {
		t.Fatalf("editHistory Referer = %q", gotReferer)
	}
}

func TestQRSSOSecFetchHeadersAndHomepageWarmup(t *testing.T) {
	t.Parallel()
	var ssoSite, ssoMode, ssoDest string
	var warmHits atomic.Int32

	client, srv := newPerfWeiboClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sso/login.php":
			ssoSite = r.Header.Get("Sec-Fetch-Site")
			ssoMode = r.Header.Get("Sec-Fetch-Mode")
			ssoDest = r.Header.Get("Sec-Fetch-Dest")
			w.Header().Add("Set-Cookie", "SUB=qr_sub_val; Path=/; HttpOnly")
			w.Header().Add("Set-Cookie", "SUBP=qr_subp_val; Path=/")
			_, _ = w.Write([]byte(`{"retcode":"0","crossDomainUrlList":[]}`))
		case "/ajax/setting/getBasicInfo":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":1,"data":{"uid":"1000000009","nick":"扫码用户"}}`))
		case "/":
			warmHits.Add(1)
			w.Header().Add("Set-Cookie", "WBPSESS=warmed_wbpsess; Path=/; HttpOnly")
			w.Header().Add("Set-Cookie", "XSRF-TOKEN=warmed_xsrf; Path=/")
			_, _ = w.Write([]byte(`<html>ok</html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	if _, err := client.doSSOGetAllowRedirect(context.Background(), srv.URL+"/sso/login.php", nil, ""); err != nil {
		t.Fatalf("doSSOGetAllowRedirect: %v", err)
	}
	if ssoSite != "same-origin" || ssoMode != "no-cors" || ssoDest != "script" {
		t.Fatalf("SSO Sec-Fetch headers = (%q, %q, %q), want (same-origin, no-cors, script)", ssoSite, ssoMode, ssoDest)
	}

	cookies := map[string]string{"SUB": "qr_sub_val", "SUBP": "qr_subp_val"}
	client.warmWeiboHomepageCookies(context.Background(), cookies)
	if warmHits.Load() != 1 {
		t.Fatalf("warm homepage hits = %d, want 1", warmHits.Load())
	}
	if cookies["WBPSESS"] != "warmed_wbpsess" || cookies["XSRF-TOKEN"] != "warmed_xsrf" {
		t.Fatalf("warm homepage did not populate WBPSESS/XSRF-TOKEN: %+v", cookies)
	}
}

func TestBareMinus100ProbeNonAuthDoesNotExpireAndSingleReports(t *testing.T) {
	t.Parallel()
	t.Run("quota_probe_does_not_expire_or_report_risk", func(t *testing.T) {
		var budgetCalls atomic.Int32
		var breakerCalls atomic.Int32
		client, _ := newPerfWeiboClient(t, "SUB=_2A25_quota_sub; SUBP=0033_q; XSRF-TOKEN=xsrf_q", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/ajax/statuses/mymblog" {
				_, _ = w.Write([]byte(`{"ok":-100}`))
				return
			}
			t.Errorf("unexpected HTTP call %s when quota gate denied probe", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		})
		client.SetAutomaticRequestHandlers(
			func(_ context.Context, _ string, _ string) error {
				if budgetCalls.Add(1) > 1 {
					return &site.Error{Site: site.Weibo, Kind: site.ErrKindQuota, Message: "hourly quota exhausted"}
				}
				return nil
			},
			func(_ string, _ error) {
				breakerCalls.Add(1)
			},
		)

		ctx := site.WithAutomaticRequests(context.Background(), "cache_queue")
		_, err := client.GetUserPosts(ctx, UserPostsRequest{UID: "1000000001"})
		if err == nil {
			t.Fatal("expected error when quota exhausted on bare -100 probe")
		}
		if site.KindOf(err) != site.ErrKindQuota {
			t.Fatalf("KindOf(err) = %q, want %q (err=%v)", site.KindOf(err), site.ErrKindQuota, err)
		}
		if !client.HasAuth() {
			t.Fatal("healthy Weibo cookie must NOT be marked expired when getBasicInfo probe hit quota")
		}
		if breakerCalls.Load() != 0 {
			t.Fatalf("autoBreaker calls = %d, want 0 on quota probe failure", breakerCalls.Load())
		}
	})

	t.Run("network_500_probe_does_not_expire_cookie", func(t *testing.T) {
		client, _ := newPerfWeiboClient(t, "SUB=_2A25_net_sub; SUBP=0033_n; XSRF-TOKEN=xsrf_n", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/ajax/statuses/mymblog":
				_, _ = w.Write([]byte(`{"ok":-100}`))
			case "/ajax/setting/getBasicInfo":
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"ok":0}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})

		_, err := client.GetUserPosts(context.Background(), UserPostsRequest{UID: "1000000001"})
		if err == nil {
			t.Fatal("expected error when getBasicInfo returned HTTP 500")
		}
		if site.KindOf(err) != site.ErrKindNetwork {
			t.Fatalf("KindOf(err) = %q, want %q (err=%v)", site.KindOf(err), site.ErrKindNetwork, err)
		}
		if !client.HasAuth() {
			t.Fatal("healthy Weibo cookie must NOT be marked expired when getBasicInfo probe returned HTTP 500")
		}
	})

	t.Run("risk_418_probe_reports_automatic_error_exactly_once", func(t *testing.T) {
		var breakerCalls atomic.Int32
		client, _ := newPerfWeiboClient(t, "SUB=_2A25_risk_sub; SUBP=0033_r; XSRF-TOKEN=xsrf_r", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/ajax/statuses/mymblog":
				_, _ = w.Write([]byte(`{"ok":-100}`))
			case "/ajax/setting/getBasicInfo":
				w.WriteHeader(http.StatusTeapot)
				_, _ = w.Write([]byte(`<html>waf</html>`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		})
		client.SetAutomaticRequestHandlers(
			func(_ context.Context, _ string, _ string) error { return nil },
			func(_ string, _ error) { breakerCalls.Add(1) },
		)

		ctx := site.WithAutomaticRequests(context.Background(), "scheduler")
		_, err := client.GetUserPosts(ctx, UserPostsRequest{UID: "1000000001"})
		if err == nil {
			t.Fatal("expected risk_control error")
		}
		if site.KindOf(err) != site.ErrKindRiskControl {
			t.Fatalf("KindOf(err) = %q, want %q (err=%v)", site.KindOf(err), site.ErrKindRiskControl, err)
		}
		if !client.HasAuth() {
			t.Fatal("healthy Weibo cookie must NOT be marked expired when getBasicInfo hit 418 risk control")
		}
		if got := breakerCalls.Load(); got != 1 {
			t.Fatalf("autoBreaker calls = %d, want exactly 1 (must not double-report)", got)
		}
	})
}

func TestEditHistoryExpectedEditCountDoesNotStopEarlyOnShortPage(t *testing.T) {
	t.Parallel()
	var pageCalls atomic.Int32
	client, _ := newPerfWeiboClient(t, "SUB=_2A25_edit_sub; SUBP=0033_e; XSRF-TOKEN=xsrf_e", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		pageCalls.Add(1)
		switch r.URL.Query().Get("page") {
		case "1":
			// Upstream omits total and returns 2 items per page (< defaultEditHistoryPageSize=10),
			// while ExpectedEditCount=3 implies 4 total revisions across 2 pages.
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"statuses": [
					{"id": 5100000000000100, "idstr": "5100000000000100", "mblogid": "Qedit0100", "created_at": "Sat Nov 21 15:30:00 +0800 2026", "text_raw": "v4"},
					{"id": 5100000000000100, "idstr": "5100000000000100", "mblogid": "Qedit0100", "created_at": "Sat Nov 21 15:20:00 +0800 2026", "text_raw": "v3"}
				]
			}`))
		case "2":
			_, _ = w.Write([]byte(`{
				"ok": 1,
				"statuses": [
					{"id": 5100000000000100, "idstr": "5100000000000100", "mblogid": "Qedit0100", "created_at": "Sat Nov 21 15:10:00 +0800 2026", "text_raw": "v2"},
					{"id": 5100000000000100, "idstr": "5100000000000100", "mblogid": "Qedit0100", "created_at": "Sat Nov 21 15:00:00 +0800 2026", "text_raw": "v1"}
				]
			}`))
		default:
			t.Errorf("unexpected extra page %q", r.URL.Query().Get("page"))
			_, _ = w.Write([]byte(`{"ok":1,"statuses":[]}`))
		}
	})

	revs, err := client.GetEditHistory(context.Background(), "5100000000000100", PostOptions{
		AuthorUID:         "1000000001",
		ExpectedEditCount: 3,
	})
	if err != nil {
		t.Fatalf("GetEditHistory: %v", err)
	}
	if pageCalls.Load() != 2 {
		t.Fatalf("page calls = %d, want 2", pageCalls.Load())
	}
	if len(revs) != 4 {
		t.Fatalf("revs = %d, want 4", len(revs))
	}
}
