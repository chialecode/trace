package ui

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/player"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

func TestSubscriptionAccountBrowserURLConstructionAndValidation(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		acc  subscription.AccountRef
		want string
	}{
		{
			name: "bilibili normal uid",
			acc:  subscription.AccountRef{Site: "bilibili", UID: "20001"},
			want: "https://space.bilibili.com/20001",
		},
		{
			name: "bilibili leading zeros and legacy empty site",
			acc:  subscription.AccountRef{Site: "", UID: "0020001"},
			want: "https://space.bilibili.com/20001",
		},
		{
			name: "bilibili invalid uid rejected",
			acc:  subscription.AccountRef{Site: "bilibili", UID: "not-a-mid"},
			want: "",
		},
		{
			name: "bilibili zero uid rejected",
			acc:  subscription.AccountRef{Site: "bilibili", UID: "0"},
			want: "",
		},
		{
			name: "douyin valid sec_uid",
			acc:  subscription.AccountRef{Site: "douyin", UID: "MS4wLjABAAAA_synth_creator_01"},
			want: "https://www.douyin.com/user/MS4wLjABAAAA_synth_creator_01",
		},
		{
			name: "douyin empty uid rejected",
			acc:  subscription.AccountRef{Site: "douyin", UID: ""},
			want: "",
		},
		{
			name: "douyin traversal and injection rejected",
			acc:  subscription.AccountRef{Site: "douyin", UID: "../secret"},
			want: "",
		},
		{
			name: "douyin fragment injection rejected",
			acc:  subscription.AccountRef{Site: "douyin", UID: "MS4wLjABAAAA_synth#frag"},
			want: "",
		},
		{
			name: "douyin percent injection rejected",
			acc:  subscription.AccountRef{Site: "douyin", UID: "MS4wLjABAAAA%2Fevil"},
			want: "",
		},
		{
			name: "weibo valid uid",
			acc:  subscription.AccountRef{Site: "weibo", UID: "500000226"},
			want: "https://weibo.com/u/500000226",
		},
		{
			name: "weibo too short uid rejected",
			acc:  subscription.AccountRef{Site: "weibo", UID: "1234"},
			want: "",
		},
		{
			name: "x valid handle",
			acc:  subscription.AccountRef{Site: "x", UID: "1900000000000000226", UniqueID: "alpha_x"},
			want: "https://x.com/alpha_x",
		},
		{
			name: "x handle trims leading @ and spaces",
			acc:  subscription.AccountRef{Site: "x", UID: "1900000000000000226", UniqueID: "  @Alpha_01  "},
			want: "https://x.com/Alpha_01",
		},
		{
			name: "x empty handle falls back to rest_id",
			acc:  subscription.AccountRef{Site: "x", UID: "1900000000000000227", UniqueID: ""},
			want: "https://x.com/i/user/1900000000000000227",
		},
		{
			name: "x reserved root path handle falls back to rest_id",
			acc:  subscription.AccountRef{Site: "x", UID: "1900000000000000227", UniqueID: "home"},
			want: "https://x.com/i/user/1900000000000000227",
		},
		{
			name: "x dirty handle falls back to rest_id",
			acc:  subscription.AccountRef{Site: "x", UID: "1900000000000000227", UniqueID: "bad/path?q=1"},
			want: "https://x.com/i/user/1900000000000000227",
		},
		{
			name: "x overlength handle falls back to rest_id",
			acc:  subscription.AccountRef{Site: "x", UID: "1900000000000000227", UniqueID: "handle_longer_16"},
			want: "https://x.com/i/user/1900000000000000227",
		},
		{
			name: "x handle only without rest_id still usable",
			acc:  subscription.AccountRef{Site: "x", UID: "", UniqueID: "solo_handle"},
			want: "https://x.com/solo_handle",
		},
		{
			name: "x empty handle and invalid rest_id rejected",
			acc:  subscription.AccountRef{Site: "x", UID: "bad-id", UniqueID: ""},
			want: "",
		},
		{
			name: "unknown site rejected",
			acc:  subscription.AccountRef{Site: "unknown", UID: "20001"},
			want: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := subscriptionAccountBrowserURL(tc.acc)
			if got != tc.want {
				t.Fatalf("subscriptionAccountBrowserURL(%+v) = %q, want %q", tc.acc, got, tc.want)
			}
			if got != "" {
				if !strings.HasPrefix(got, "https://") {
					t.Fatalf("expected https:// URL, got %q", got)
				}
				if _, ok := ValidateSafeJumpURL(got); !ok {
					t.Fatalf("URL %q failed ValidateSafeJumpURL", got)
				}
			}
		})
	}
}

func TestXUserTabBrowserURLReusesHandleSanitizer(t *testing.T) {
	t.Parallel()
	if got := xUserTabBrowserURL(&service.XUserDTO{RestID: "1900000000000000226", ScreenName: "@alpha_x"}, "posts"); got != "https://x.com/alpha_x" {
		t.Fatalf("posts tab URL = %q", got)
	}
	if got := xUserTabBrowserURL(&service.XUserDTO{RestID: "1900000000000000226", ScreenName: "alpha_x"}, "media"); got != "https://x.com/alpha_x/media" {
		t.Fatalf("media tab URL = %q", got)
	}
	if got := xUserTabBrowserURL(&service.XUserDTO{RestID: "1900000000000000227", ScreenName: "home"}, "posts"); got != "https://x.com/i/user/1900000000000000227" {
		t.Fatalf("reserved handle fallback URL = %q", got)
	}
	if got := xUserTabBrowserURL(&service.XUserDTO{RestID: "1900000000000000227", ScreenName: "bad/path"}, "replies"); got != "https://x.com/i/user/1900000000000000227" {
		t.Fatalf("invalid handle fallback URL = %q", got)
	}
}

type browserOpenNoParseStub struct {
	service.BackendAPI
	openLinkCalls atomic.Int32
}

func (s *browserOpenNoParseStub) OpenLink(ctx context.Context, rawInput string) (*service.OpenLinkResult, error) {
	s.openLinkCalls.Add(1)
	return s.BackendAPI.OpenLink(ctx, rawInput)
}

func TestSubscriptionAccountMenusOpenDirectlyInBrowserWithoutParsing(t *testing.T) {
	t.Setenv("TRACE_QUIET", "1")
	var siteHTTP atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		siteHTTP.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/x/web-interface/nav":
			_, _ = w.Write([]byte(`{"code":0,"data":{"isLogin":true,"mid":12345,"uname":"合成测试号","face":""}}`))
		case "/room/v1/Room/get_status_info_by_uids":
			_, _ = w.Write([]byte(`{"code":0,"data":{}}`))
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"code":429,"message":"rate limited"}`))
		}
	}))
	defer srv.Close()

	base := t.TempDir()
	loc := appdirs.Locations{
		Channel:         "dev",
		Mode:            "dev",
		AppName:         "trace-dev",
		DisplayName:     "TRACE Dev",
		DataDir:         filepath.Join(base, "data"),
		DefaultCacheDir: filepath.Join(base, "cache"),
		CredentialsDir:  filepath.Join(base, "data", "credentials"),
		LogsDir:         filepath.Join(base, "data", "logs"),
		LockFile:        filepath.Join(base, "data", "app.lock"),
	}
	desk := service.NewMockDesktop()
	raw, err := service.NewBackend(service.Options{
		Locations: loc,
		BilibiliOpts: bilibili.ClientOptions{
			Endpoints: bilibili.Endpoints{
				APIBase: srv.URL, PassportBase: srv.URL, WWWBase: srv.URL,
				SpaceBase: srv.URL, DynamicBase: srv.URL, LiveAPIBase: srv.URL, LiveWebBase: srv.URL,
			},
			PacingInterval: time.Millisecond,
			AllowLocalhost: true,
		},
		Desktop:          desk,
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer raw.Close()

	if _, err := raw.ImportCookie(context.Background(), "SESSDATA=synth_sess; bili_jct=synth_csrf; DedeUserID=12345", ""); err != nil {
		t.Fatalf("ImportCookie: %v", err)
	}

	const (
		biliUID     = "20001"
		douyinUID   = "MS4wLjABAAAA_synth_browser_01"
		weiboUID    = "500000226"
		xHandleUID  = "1900000000000000226"
		xHandle     = "alpha_x"
		xFallbackID = "1900000000000000227"
	)

	sub, err := raw.CreateSubscription("四站直开测试", "", []subscription.AccountRef{
		{Site: "bilibili", UID: biliUID, Name: "B站合成号"},
		{Site: "douyin", UID: douyinUID, UniqueID: "dy_browser_01", Name: "抖音合成号"},
		{Site: "weibo", UID: weiboUID, Name: "微博合成号"},
		{Site: "x", UID: xHandleUID, UniqueID: xHandle, Name: "X带Handle号"},
		{Site: "x", UID: xFallbackID, UniqueID: "", Name: "X纯ID回退号"},
	}, subscription.EmptySubRules())
	if err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	stub := &browserOpenNoParseStub{BackendAPI: raw}
	app := NewApp(stub, player.NewNullAudioSink())
	app.CompleteLogin()
	app.RefreshData()

	expected := []struct {
		site       string
		uid        string
		detailMenu string
		allMenu    string
		wantURL    string
	}{
		{"bilibili", biliUID, "订阅账号更多：bilibili:" + biliUID, "全部账号更多：bilibili:" + biliUID, "https://space.bilibili.com/" + biliUID},
		{"douyin", douyinUID, "订阅账号更多：douyin:" + douyinUID, "全部账号更多：douyin:" + douyinUID, "https://www.douyin.com/user/" + douyinUID},
		{"weibo", weiboUID, "订阅账号更多：weibo:" + weiboUID, "全部账号更多：weibo:" + weiboUID, "https://weibo.com/u/" + weiboUID},
		{"x-handle", xHandleUID, "订阅账号更多：x:" + xHandleUID, "全部账号更多：x:" + xHandleUID, "https://x.com/" + xHandle},
		{"x-uid-fallback", xFallbackID, "订阅账号更多：x:" + xFallbackID, "全部账号更多：x:" + xFallbackID, "https://x.com/i/user/" + xFallbackID},
	}

	tt := ui.NewTester(app.View, 1280, 960)

	// 1. Subscription Detail › 账号 › 关联账号 row "⋯ -> 在浏览器中打开" across all 4 sites + X UID fallback.
	app.OpenSubscriptionDetail(sub)
	tt.Frame()
	if err := tt.Click("订阅标签：账号"); err != nil {
		t.Fatalf("click 订阅标签：账号: %v", err)
	}
	tt.Frame()

	// Reset counters after tab entry live-status check so we strictly prove 0 network calls on browser open.
	siteHTTP.Store(0)
	stub.openLinkCalls.Store(0)
	baseActions := len(desk.Actions())

	for i, tc := range expected {
		items := menuItems(t, tt, tc.detailMenu)
		if !containsString(items, "在浏览器中打开") {
			t.Fatalf("%s detail menu missing 在浏览器中打开: %v", tc.site, items)
		}
		chooseMenuItem(t, tt, tc.detailMenu, "在浏览器中打开")
		tt.Frame()

		acts := desk.Actions()
		if len(acts) != baseActions+i+1 {
			t.Fatalf("%s detail browser open recorded %d actions, want %d", tc.site, len(acts)-baseActions, i+1)
		}
		got := acts[len(acts)-1]
		if got.Kind != "url" || got.Target != tc.wantURL {
			t.Fatalf("%s detail browser open action = %+v, want {Kind:url Target:%s}", tc.site, got, tc.wantURL)
		}
		if app.CurrentRoute != RouteSubscriptions || !app.SubDetailOpen || app.SubDetailTab != "accounts" {
			t.Fatalf("%s detail browser open unexpectedly navigated away: route=%s detail=%v tab=%s",
				tc.site, app.CurrentRoute, app.SubDetailOpen, app.SubDetailTab)
		}
	}

	if got := stub.openLinkCalls.Load(); got != 0 {
		t.Fatalf("expected 0 OpenLink parse calls from detail accounts browser open, got %d", got)
	}
	if got := siteHTTP.Load(); got != 0 {
		t.Fatalf("expected 0 site HTTP requests from detail accounts browser open, got %d", got)
	}

	// 2. Subscriptions › 全部账号 row "⋯ -> 在浏览器中打开" across all 4 sites + X UID fallback.
	if err := tt.Click("订阅侧栏：全部账号"); err != nil {
		t.Fatalf("click 订阅侧栏：全部账号: %v", err)
	}
	tt.Frame()
	siteHTTP.Store(0)
	stub.openLinkCalls.Store(0)
	baseActions = len(desk.Actions())

	for i, tc := range expected {
		items := menuItems(t, tt, tc.allMenu)
		if !containsString(items, "在浏览器中打开") {
			t.Fatalf("%s all-accounts menu missing 在浏览器中打开: %v", tc.site, items)
		}
		chooseMenuItem(t, tt, tc.allMenu, "在浏览器中打开")
		tt.Frame()

		acts := desk.Actions()
		if len(acts) != baseActions+i+1 {
			t.Fatalf("%s all-accounts browser open recorded %d actions, want %d", tc.site, len(acts)-baseActions, i+1)
		}
		got := acts[len(acts)-1]
		if got.Kind != "url" || got.Target != tc.wantURL {
			t.Fatalf("%s all-accounts browser open action = %+v, want {Kind:url Target:%s}", tc.site, got, tc.wantURL)
		}
		if app.CurrentRoute != RouteSubscriptions || !app.SubAccountsOpen {
			t.Fatalf("%s all-accounts browser open unexpectedly navigated away: route=%s accounts=%v",
				tc.site, app.CurrentRoute, app.SubAccountsOpen)
		}
	}

	if got := stub.openLinkCalls.Load(); got != 0 {
		t.Fatalf("expected 0 OpenLink parse calls from all-accounts browser open, got %d", got)
	}
	if got := siteHTTP.Load(); got != 0 {
		t.Fatalf("expected 0 site HTTP requests from all-accounts browser open, got %d", got)
	}

	// 3. Unusable/empty account identifier cleanly hides "在浏览器中打开" in both menus and rejects direct calls.
	app.Subscriptions = []subscription.Subscription{{
		ID:   "sub-bad-ident",
		Name: "缺标识订阅",
		Accounts: []subscription.AccountRef{
			{Site: "x", UID: "", UniqueID: "", Name: "无标识X号"},
		},
	}}
	app.subsRev++
	app.SubAccountsOpen = true
	app.SubDetailOpen = false
	tt.Frame()
	if items := menuItems(t, tt, "全部账号更多：x:"); containsString(items, "在浏览器中打开") {
		t.Fatalf("expected 在浏览器中打开 hidden for empty identifier in all-accounts menu, got %v", items)
	}

	app.SelectedSubID = "sub-bad-ident"
	app.SubDetailOpen = true
	app.SubAccountsOpen = false
	app.SubDetailTab = "accounts"
	tt.Frame()
	if items := menuItems(t, tt, "订阅账号更多：x:"); containsString(items, "在浏览器中打开") {
		t.Fatalf("expected 在浏览器中打开 hidden for empty identifier in detail menu, got %v", items)
	}

	beforeBad := len(desk.Actions())
	app.openSubscriptionAccountInBrowser(subscription.AccountRef{Site: "x", UID: "", UniqueID: ""})
	if len(desk.Actions()) != beforeBad {
		t.Fatalf("invalid identifier triggered MockDesktop action: %+v", desk.Actions()[beforeBad:])
	}
	if app.BannerError == "" {
		t.Fatal("expected BannerError when openSubscriptionAccountInBrowser called with invalid account")
	}
}

func containsString(items []string, want string) bool {
	for _, it := range items {
		if it == want {
			return true
		}
	}
	return false
}
