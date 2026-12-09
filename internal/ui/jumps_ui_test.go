package ui

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/chialecode/trace/internal/credential"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/live"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/storage"
	"github.com/egoist/mygo/ui"
)

func TestJumpURLBuildersAndValidation(t *testing.T) {
	t.Parallel()
	if u, ok := bilibiliSpaceURL(20001); !ok || u != "https://space.bilibili.com/20001" {
		t.Fatalf("bilibiliSpaceURL(20001) = (%q, %v)", u, ok)
	}
	if _, ok := bilibiliSpaceURL(0); ok {
		t.Fatal("bilibiliSpaceURL(0) should fail")
	}
	if u, ok := bilibiliLiveRoomURL(8801, ""); !ok || u != "https://live.bilibili.com/8801" {
		t.Fatalf("bilibiliLiveRoomURL(8801) = (%q, %v)", u, ok)
	}
	if u, ok := bilibiliLiveRoomURL(0, "8802"); !ok || u != "https://live.bilibili.com/8802" {
		t.Fatalf("bilibiliLiveRoomURL(raw) = (%q, %v)", u, ok)
	}
	if _, ok := bilibiliLiveRoomURL(0, "../evil"); ok {
		t.Fatal("bilibiliLiveRoomURL should reject path traversal")
	}
	if u, ok := douyinUserURL("MS4wLjABAAAA_synth_uid"); !ok || u != "https://www.douyin.com/user/MS4wLjABAAAA_synth_uid" {
		t.Fatalf("douyinUserURL = (%q, %v)", u, ok)
	}
	if _, ok := douyinUserURL("bad/path?token=1"); ok {
		t.Fatal("douyinUserURL should reject slash/query")
	}
	if u, ok := douyinMusicURL("7388001999"); !ok || u != "https://www.douyin.com/music/7388001999" {
		t.Fatalf("douyinMusicURL = (%q, %v)", u, ok)
	}
	if _, ok := douyinMusicURL("..//secret"); ok {
		t.Fatal("douyinMusicURL should reject traversal")
	}
	if u, ok := douyinLiveRoomURL("99012345"); !ok || u != "https://live.douyin.com/99012345" {
		t.Fatalf("douyinLiveRoomURL = (%q, %v)", u, ok)
	}
	if u, ok := weiboUserURL("500000001"); !ok || u != "https://weibo.com/u/500000001" {
		t.Fatalf("weiboUserURL = (%q, %v)", u, ok)
	}
	if u, ok := weiboPostURL("", "5000000000008001"); !ok || u != "https://weibo.com/detail/5000000000008001" {
		t.Fatalf("weiboPostURL = (%q, %v)", u, ok)
	}
	if u, ok := xStatusURL("", "synth_dev", "190000000000001"); !ok || u != "https://x.com/synth_dev/status/190000000000001" {
		t.Fatalf("xStatusURL(handle) = (%q, %v)", u, ok)
	}
	if u, ok := xStatusURL("", "", "190000000000001"); !ok || u != "https://x.com/i/web/status/190000000000001" {
		t.Fatalf("xStatusURL(no handle) = (%q, %v)", u, ok)
	}
	if u, ok := originPostBrowserURL("bilibili", "", "99001122", ""); !ok || u != "https://t.bilibili.com/99001122" {
		t.Fatalf("originPostBrowserURL(bili dyn) = (%q, %v)", u, ok)
	}
	if u, ok := originPostBrowserURL("bilibili", "", "BV1xx411c7mD", ""); !ok || u != "https://www.bilibili.com/video/BV1xx411c7mD" {
		t.Fatalf("originPostBrowserURL(bili vid) = (%q, %v)", u, ok)
	}
	if _, ok := originPostBrowserURL("x", "javascript:alert(1)", "", ""); ok {
		t.Fatal("originPostBrowserURL must reject javascript:")
	}
}

func TestNoDirectOpenExternalURLOutsideRichTextHelper(t *testing.T) {
	t.Parallel()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "rich_text.go" {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", name, err)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if ok && sel.Sel != nil && sel.Sel.Name == "OpenExternalURL" {
				pos := fset.Position(sel.Pos())
				t.Errorf("%s:%d calls OpenExternalURL directly; must route through a.openExternalURL (ValidateSafeJumpURL)", pos.Filename, pos.Line)
			}
			return true
		})
	}
}

func TestBilibiliOriginAuthorStaffLiveBannerAndOfflineJumps(t *testing.T) {
	t.Parallel()
	app, desk, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 0)

	// 1. Online Bilibili forwarded dynamic: clicking origin author navigates to RouteUser (OpenUser).
	app.CurrentUser = &bilibili.UserSpace{
		Mid:   20001,
		Name:  "转发UP主",
		Level: 6,
	}
	app.UserTab = "dynamics"
	app.UserDynamics = []bilibili.DynamicItem{{
		ID:           "880000001",
		Type:         "DYNAMIC_TYPE_FORWARD",
		TypeLabel:    "转发",
		Author:       bilibili.AuthorInfo{Mid: 20001, Name: "转发UP主"},
		PubTs:        1710010000,
		Text:         "转发一条技术动态",
		CanonicalURL: "https://t.bilibili.com/880000001",
		Origin: &bilibili.DynamicItem{
			ID:           "880000000",
			Type:         "DYNAMIC_TYPE_DRAW",
			TypeLabel:    "图文",
			Author:       bilibili.AuthorInfo{Mid: 20099, Name: "原UP主"},
			PubTs:        1710009000,
			Text:         "原动态正文内容",
			CanonicalURL: "https://t.bilibili.com/880000000",
		},
	}}
	app.LiveRooms = []live.RoomState{{
		UID:         20001,
		Uname:       "转发UP主",
		RoomID:      8801,
		LiveStatus:  1,
		Title:       "合成直播间标题",
		QualityName: "原画",
		Codec:       "avc",
	}}
	app.CurrentRoute = RouteUser

	tt := newTestTester(app.View, 1280, 960)
	tt.Frame()

	// Clicking Bilibili /user live banner opens https://live.bilibili.com/8801 in browser.
	if err := tt.Click("空间直播横幅跳转"); err != nil {
		t.Fatalf("click Bilibili /user live banner: %v", err)
	}
	if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: "https://live.bilibili.com/8801"}) {
		t.Fatalf("expected live banner click to open https://live.bilibili.com/8801, got %+v", desk.Actions())
	}

	// Clicking online Bilibili origin "原内容" opens https://t.bilibili.com/880000000.
	if err := tt.Click("打开原内容：dyn:880000001"); err != nil {
		t.Fatalf("click Bilibili origin post jump: %v", err)
	}
	if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: "https://t.bilibili.com/880000000"}) {
		t.Fatalf("expected Bilibili origin post jump URL, got %+v", desk.Actions())
	}

	// Clicking online Bilibili origin author navigates in-app to RouteUser for mid=20099.
	if err := tt.Click("原帖作者：dyn:880000001"); err != nil {
		t.Fatalf("click online Bilibili origin author: %v", err)
	}
	if app.CurrentRoute != RouteUser || app.Opening == nil || app.Opening.Mid != 20099 {
		t.Fatalf("expected OpenUser(20099), got route=%s opening=%+v", app.CurrentRoute, app.Opening)
	}
	app.Opening = nil

	// 2. Cached Bilibili forwarded dynamic on Home & Offline /library/item:
	//    buildCachedOriginCard populates Mid, clicks open browser URLs with zero API calls.
	cachedFwd := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version:     1,
		Site:        "bilibili",
		Kind:        "dynamic",
		ID:          "880000002",
		RawID:       "880000002",
		DynamicType: "DYNAMIC_TYPE_FORWARD",
		TypeLabel:   "转发",
		Status:      "complete",
		Title:       "缓存转发动态",
		Text:        "缓存转发动态正文",
		URL:         "https://t.bilibili.com/880000002",
		PubTs:       1710011000,
		Author:      library.ItemAuthor{Site: "bilibili", UID: "20001", Mid: 20001, Name: "转发UP主"},
		Origin: &library.ItemOrigin{
			Site:         "bilibili",
			ID:           "880000003",
			CanonicalURL: "https://t.bilibili.com/880000003",
			Author:       library.ItemAuthor{Site: "bilibili", UID: "20088", Mid: 20088, Name: "缓存原UP主"},
			PubTs:        1710010500,
			Text:         "缓存原动态内容",
		},
	})
	app.OpenLibraryItemDetail(cachedFwd)
	tt.Frame()
	if err := tt.Click("原帖作者：" + cachedFwd.ItemKey); err != nil {
		t.Fatalf("click offline Bilibili origin author: %v", err)
	}
	if err := tt.Click("打开原内容：" + cachedFwd.ItemKey); err != nil {
		t.Fatalf("click offline Bilibili origin post: %v", err)
	}
	if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: "https://space.bilibili.com/20088"}) ||
		!slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: "https://t.bilibili.com/880000003"}) {
		t.Fatalf("expected offline Bilibili origin author & post browser URLs, got %+v", desk.Actions())
	}

	// 3. VideoDetail.Staff (联合投稿共创者) chips on online /video route + offline author click.
	app.CurrentLibraryDetail = nil
	app.CurrentVideo = &bilibili.VideoDetail{
		BVID:         "BV1StaffTest1",
		Title:        "联合投稿测试视频",
		Author:       bilibili.AuthorInfo{Mid: 20001, Name: "主创UP"},
		CanonicalURL: "https://www.bilibili.com/video/BV1StaffTest1",
		Staff: []bilibili.AuthorInfo{
			{Mid: 20001, Name: "主创UP"},
			{Mid: 20002, Name: "共创成员乙"},
			{Mid: 20003, Name: "共创成员丙"},
		},
		Pages: []bilibili.VideoPage{{CID: 1, Page: 1, Title: "P1", Duration: 60}},
	}
	app.CurrentRoute = RouteVideo
	for _, w := range []int{720, 1000, 1280} {
		tt.SetSize(w, 960)
		tt.Frame()
		assertRectsNoHorizontalOverflow(t, tt, w, []string{
			"联合投稿成员列表",
			"联合投稿成员：20001",
			"联合投稿成员：20002",
			"联合投稿成员：20003",
		})
	}
	if err := tt.Click("联合投稿成员：20002"); err != nil {
		t.Fatalf("click staff member chip: %v", err)
	}
	if app.CurrentRoute != RouteUser || app.Opening == nil || app.Opening.Mid != 20002 {
		t.Fatalf("expected clicking staff chip to open user 20002, got route=%s opening=%+v", app.CurrentRoute, app.Opening)
	}
	app.Opening = nil

	// 4. Offline Bilibili video author + offline live recording room + /library/item ⋯ menu.
	offlineVid := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "video", ID: "BV1OfflineAuth", RawID: "BV1OfflineAuth",
		Title:  "离线视频作者测试",
		URL:    "https://www.bilibili.com/video/BV1OfflineAuth",
		Author: library.ItemAuthor{Site: "bilibili", UID: "20077", Mid: 20077, Name: "离线UP主"},
		Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
		Parts:  []library.VideoPartRecord{{Page: 1, CID: 1, File: "P01.mp4"}},
	})
	app.OpenLibraryItemDetail(offlineVid)
	tt.Frame()
	if err := tt.Click("在浏览器打开UP主空间"); err != nil {
		t.Fatalf("click offline Bilibili author: %v", err)
	}
	chooseMenuItem(t, tt, "本机详情更多", "在浏览器中打开")
	chooseMenuItem(t, tt, "本机详情更多", "复制链接")
	if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: "https://space.bilibili.com/20077"}) ||
		!slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: "https://www.bilibili.com/video/BV1OfflineAuth"}) {
		t.Fatalf("expected offline Bilibili author & menu browser URLs, got %+v", desk.Actions())
	}

	offlineLive := seedLibraryControlItem(t, app, library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "live", ID: "5501-100", RawID: "5501-100",
		Title:  "B站离线录像",
		Author: library.ItemAuthor{Site: "bilibili", UID: "20077", Mid: 20077, Name: "离线UP主"},
		Media:  []library.MediaFile{{Role: "live_segment", Path: "seg01.mp4", Duration: 10}},
		Live:   &library.LiveRecordingInfo{RoomID: 5501, Quality: 10000, Codec: "avc", Segments: []library.LiveSegmentInfo{{File: "seg01.mp4", DurationSec: 10}}},
	})
	app.OpenLibraryItemDetail(offlineLive)
	tt.Frame()
	if err := tt.Click("打开直播间：5501"); err != nil {
		t.Fatalf("click offline Bilibili live room: %v", err)
	}
	if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: "https://live.bilibili.com/5501"}) {
		t.Fatalf("expected https://live.bilibili.com/5501, got %+v", desk.Actions())
	}
}

func TestDouyinMusicOfflineAuthorLiveRoomAndUserLiveBannerJumps(t *testing.T) {
	t.Parallel()
	app, stub, _, cleanup := newDouyinUITestHarness(t)
	defer cleanup()
	desk := stub.raw.Desktop().(*service.MockDesktop)

	if _, err := stub.raw.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	stub.mu.Lock()
	stub.dyStatus = credential.Status{Site: string(site.Douyin), LoggedIn: true, State: "logged_in", UID: "MS4wLjABAAAA_self"}
	stub.mu.Unlock()

	// 1. Douyin /douyin/user live banner click -> https://live.douyin.com/<web_rid>.
	secUID := "MS4wLjABAAAA_dy_creator_01"
	app.CurrentDouyinUser = &service.DouyinUserView{
		SecUID:   secUID,
		Nickname: "抖音合成作者",
		WebRID:   "77889900",
	}
	app.LiveAccounts = []service.LiveAccountState{{
		Site:        "douyin",
		UID:         secUID,
		WebRID:      "77889900",
		LiveStatus:  1,
		Title:       "抖音合成直播间",
		QualityName: "原画",
	}}
	app.CurrentRoute = RouteDouyinUser
	tt := newTestTester(app.View, 1280, 960)
	tt.Frame()
	if err := tt.Click("抖音主页直播横幅跳转"); err != nil {
		t.Fatalf("click Douyin user live banner: %v", err)
	}
	if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: "https://live.douyin.com/77889900"}) {
		t.Fatalf("expected https://live.douyin.com/77889900, got %+v", desk.Actions())
	}

	// 2. Offline Douyin video detail: author click + Music.ID click + ⋯ menu browser open (zero API calls).
	callsBefore := stub.douyinNetCalls.Load()
	vidDir := filepath.Join(stub.raw.LibraryStore().CacheDir(), "douyin", "dy_author", "works", "7388002001")
	savedVid, err := stub.raw.LibraryStore().SaveItem(vidDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "video", ID: "7388002001", RawID: "7388002001",
		Title:  "抖音离线视频配乐测试",
		URL:    "https://www.douyin.com/video/7388002001",
		Author: library.ItemAuthor{Site: "douyin", UID: secUID, Name: "抖音合成作者"},
		Music:  &library.MusicInfo{ID: "7388009991", Title: "合成BGM视频曲", Author: "曲作者"},
	})
	if err != nil {
		t.Fatalf("SaveItem douyin video: %v", err)
	}
	app.OpenLibraryItemDetail(savedVid)
	tt.Frame()
	if err := tt.Click("在浏览器打开抖音作者主页"); err != nil {
		t.Fatalf("click offline Douyin author: %v", err)
	}
	if err := tt.Click("打开抖音音乐：7388009991"); err != nil {
		t.Fatalf("click offline Douyin video music: %v", err)
	}
	chooseMenuItem(t, tt, "本机详情更多", "在浏览器中打开")

	// 3. Offline Douyin note detail: BGM bar title click -> https://www.douyin.com/music/<id>.
	noteDir := filepath.Join(stub.raw.LibraryStore().CacheDir(), "douyin", "dy_author", "works", "7388002002")
	savedNote, err := stub.raw.LibraryStore().SaveItem(noteDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "dynamic", ID: "7388002002", RawID: "7388002002",
		Title:  "抖音离线图文配乐测试",
		URL:    "https://www.douyin.com/note/7388002002",
		Author: library.ItemAuthor{Site: "douyin", UID: secUID, Name: "抖音合成作者"},
		NotePages: []library.NotePageRecord{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 400, Height: 400},
		},
		Music: &library.MusicInfo{ID: "7388009992", Title: "合成图文配乐", Author: "图文音乐人", Duration: 30},
	})
	if err != nil {
		t.Fatalf("SaveItem douyin note: %v", err)
	}
	app.OpenLibraryItemDetail(savedNote)
	tt.Frame()
	if err := tt.Click("打开配乐链接：douyin-note:7388002002"); err != nil {
		t.Fatalf("click offline Douyin note BGM link: %v", err)
	}

	// 4. Offline Douyin live recording room (web_rid) click -> https://live.douyin.com/<web_rid>.
	liveDir := filepath.Join(stub.raw.LibraryStore().CacheDir(), "douyin", "dy_author", "live", "77889901-100")
	savedLive, err := stub.raw.LibraryStore().SaveItem(liveDir, library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "live", ID: "77889901-100", RawID: "77889901-100",
		Title:  "抖音离线录像",
		Author: library.ItemAuthor{Site: "douyin", UID: secUID, Name: "抖音合成作者"},
		Live:   &library.LiveRecordingInfo{WebRID: "77889901", QualityName: "原画", Codec: "avc"},
	})
	if err != nil {
		t.Fatalf("SaveItem douyin live: %v", err)
	}
	app.OpenLibraryItemDetail(savedLive)
	tt.Frame()
	if err := tt.Click("打开直播间：77889901"); err != nil {
		t.Fatalf("click offline Douyin live room: %v", err)
	}

	if stub.douyinNetCalls.Load() != callsBefore {
		t.Fatalf("offline Douyin jumps triggered %d unexpected API calls", stub.douyinNetCalls.Load()-callsBefore)
	}
	for _, want := range []string{
		"https://www.douyin.com/user/" + secUID,
		"https://www.douyin.com/music/7388009991",
		"https://www.douyin.com/video/7388002001",
		"https://www.douyin.com/music/7388009992",
		"https://live.douyin.com/77889901",
	} {
		if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: want}) {
			t.Fatalf("expected MockDesktop URL %q, got %+v", want, desk.Actions())
		}
	}
}

func TestWeiboStandaloneAuthorAndOfflineDetailJumps(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWeiboUITestHarness(t)
	defer cleanup()
	desk := stub.raw.Desktop().(*service.MockDesktop)

	if _, err := stub.raw.ImportCookie(context.Background(), "SESSDATA=synth; bili_jct=csrf; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	stub.mu.Lock()
	stub.wbStatus = credential.Status{Site: string(site.Weibo), LoggedIn: true, State: "logged_in", UID: "100000001"}
	stub.wbUsers["500000011"] = &service.WeiboUserView{UID: "500000011", ScreenName: "独立视频博主"}
	stub.mu.Unlock()

	// 1. Standalone Weibo video author name opens user page (matching avatar).
	app.CurrentLibraryDetail = nil
	app.CurrentWeiboPost = nil
	app.CurrentWeiboVideo = &service.WeiboVideoView{
		ObjectID:     "1034:5000000000000099",
		Title:        "独立视频测试标题",
		AuthorUID:    "500000011",
		AuthorName:   "独立视频博主",
		CanonicalURL: "https://weibo.com/tv/show/1034:5000000000000099",
	}
	app.CurrentRoute = RouteWeiboPost
	tt := newTestTester(app.View, 1280, 960)
	tt.Frame()
	if err := tt.Click("打开微博视频作者"); err != nil {
		t.Fatalf("click standalone Weibo video author name: %v", err)
	}
	if app.CurrentRoute != RouteWeiboUser {
		t.Fatalf("expected clicking standalone Weibo video author name to navigate to RouteWeiboUser, got %s", app.CurrentRoute)
	}

	// 2. Offline /library/item Weibo detail: author, Via forwarder, origin author, origin post all open canonical browser URLs (zero API).
	callsBefore := stub.wbCalls.Load()
	wbDir := filepath.Join(stub.raw.LibraryStore().CacheDir(), "weibo", "500000022", "forwards", "5000000000008100")
	savedWB, err := stub.raw.LibraryStore().SaveItem(wbDir, library.ItemMetadata{
		Version:     1,
		Site:        "weibo",
		Kind:        "dynamic",
		ID:          "5000000000008100",
		RawID:       "5000000000008100",
		DynamicType: "forward",
		TypeLabel:   "转发微博",
		Status:      "complete",
		Text:        "离线转发评语",
		URL:         "https://weibo.com/detail/5000000000008100",
		PubTs:       1710020000,
		Author:      library.ItemAuthor{Site: "weibo", UID: "500000021", Name: "外层微博作者"},
		Via:         &library.ItemVia{Reason: library.ViaForward, Site: "weibo", UID: "500000022", Name: "转发来源博主"},
		Origin: &library.ItemOrigin{
			Site:         "weibo",
			ID:           "5000000000008099",
			CanonicalURL: "https://weibo.com/detail/5000000000008099",
			Author:       library.ItemAuthor{Site: "weibo", UID: "500000023", Name: "原微博作者"},
			PubTs:        1710019000,
			Text:         "原微博离线正文",
		},
	})
	if err != nil {
		t.Fatalf("SaveItem weibo offline: %v", err)
	}
	app.OpenLibraryItemDetail(savedWB)
	tt.Frame()
	if _, ok := tt.Find("打开原微博"); ok {
		t.Fatal("offline Weibo detail must NOT show online in-app 打开原微博 button")
	}
	for _, lbl := range []string{
		"在浏览器打开微博博主",
		"在浏览器打开转发者主页",
		"在浏览器打开原微博博主",
		"在浏览器打开原微博：5000000000008099",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("click offline Weibo target %q: %v", lbl, err)
		}
	}
	if stub.wbCalls.Load() != callsBefore {
		t.Fatalf("offline Weibo jumps issued %d unexpected API calls", stub.wbCalls.Load()-callsBefore)
	}
	for _, want := range []string{
		"https://weibo.com/u/500000021",
		"https://weibo.com/u/500000022",
		"https://weibo.com/u/500000023",
		"https://weibo.com/detail/5000000000008099",
	} {
		if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: want}) {
			t.Fatalf("expected MockDesktop URL %q, got %+v", want, desk.Actions())
		}
	}
}

func TestXOriginReplyArticlePollHLSAndMineOriginJumps(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()
	desk := stub.raw.Desktop().(*service.MockDesktop)

	if _, err := stub.LoginWithCookie(context.Background(), string(site.X), "auth_token=a; ct0=b", ""); err != nil {
		t.Fatal(err)
	}
	stub.mu.Lock()
	stub.wbStatus = credential.Status{Site: string(site.Weibo), LoggedIn: true, State: "logged_in", UID: "100000001"}
	stub.xPosts["1900000000000090001"] = &service.XPostDTO{ID: "1900000000000090001", Text: "父推文详情"}
	stub.xPosts["1900000000000090003"] = &service.XPostDTO{ID: "1900000000000090003", Text: "内层引用推文"}
	stub.xPosts["1900000000000090009"] = &service.XPostDTO{ID: "1900000000000090009", Text: "无句柄父推文"}
	stub.mu.Unlock()

	tt := newTestTester(app.View, 1280, 1200)

	// 1. Online X Post Detail:
	//    - nested depth-1 quote has clickable "打开原帖"
	//    - InReplyTo with StatusID has clickable "回复原帖：<sid>" opening parent tweet in-app
	//    - InReplyTo without ScreenName ("回复一条帖子") is also clickable!
	app.CurrentLibraryDetail = nil
	app.CurrentXPost = &service.XPostDTO{
		ID:                  "1900000000000090010",
		Author:              service.XAuthorDTO{RestID: "9001", ScreenName: "outer_dev", Name: "外层作者"},
		CreatedAt:           1710030000,
		InReplyToStatusID:   "1900000000000090001",
		InReplyToScreenName: "parent_dev",
		Text:                "在线回复并引用嵌套推文",
		IsQuote:             true,
		Quoted: &service.XPostDTO{
			ID:        "1900000000000090002",
			Author:    service.XAuthorDTO{RestID: "9002", ScreenName: "mid_dev", Name: "中层作者"},
			CreatedAt: 1710029000,
			Text:      "中层引用正文",
			Quoted: &service.XPostDTO{
				ID:        "1900000000000090003",
				Author:    service.XAuthorDTO{RestID: "9003", ScreenName: "inner_dev", Name: "内层作者"},
				CreatedAt: 1710028000,
				Text:      "内层嵌套正文",
			},
		},
		CanonicalURL: "https://x.com/outer_dev/status/1900000000000090010",
	}
	app.CurrentRoute = RouteXPost
	tt.Frame()
	// Click depth-1 nested quote "打开X原帖：1900000000000090003".
	if err := tt.Click("打开X原帖：1900000000000090003"); err != nil {
		t.Fatalf("click depth-1 nested X quote 打开原帖: %v", err)
	}
	if app.Opening == nil && (app.CurrentXPost == nil || app.CurrentXPost.ID != "1900000000000090003") {
		t.Fatalf("expected clicking depth-1 quote to open 1900000000000090003, got opening=%+v post=%+v", app.Opening, app.CurrentXPost)
	}

	// Restore and test online InReplyTo without ScreenName ("回复一条帖子").
	app.Opening = nil
	app.CurrentXPost = &service.XPostDTO{
		ID:                "1900000000000090011",
		Author:            service.XAuthorDTO{RestID: "9001", ScreenName: "outer_dev", Name: "外层作者"},
		CreatedAt:         1710030000,
		InReplyToStatusID: "1900000000000090009",
		Text:              "无句柄回复正文",
		CanonicalURL:      "https://x.com/outer_dev/status/1900000000000090011",
	}
	app.CurrentRoute = RouteXPost
	tt.Frame()
	if err := tt.Click("回复原帖：1900000000000090009"); err != nil {
		t.Fatalf("click online 回复一条帖子 (StatusID): %v", err)
	}
	if app.Opening == nil && (app.CurrentXPost == nil || app.CurrentXPost.ID != "1900000000000090009") {
		t.Fatalf("expected clicking 回复一条帖子 online to open parent tweet 1900000000000090009")
	}

	// 2. Offline X detail: depth-0 & depth-1 origin jumps, InReplyTo parent-tweet jumps (with & without handle),
	//    HLS-only browser button, offline X Article TweetID browser button — ALL zero API calls!
	callsBeforeOffline := stub.xCalls.Load()
	app.Opening = nil
	app.OpenLibraryItemDetail(library.ItemMetadata{
		ItemKey: "x:dynamic:1900000000000091000",
		Site:    "x",
		Kind:    "dynamic",
		ID:      "1900000000000091000",
		RawID:   "1900000000000091000",
		Text:    "离线主帖正文",
		URL:     "https://x.com/off_author/status/1900000000000091000",
		PubTs:   1710031000,
		Author:  library.ItemAuthor{Site: "x", UID: "9001", UniqueID: "off_author", Name: "离线X作者"},
		InReplyTo: &library.ItemReplyTarget{
			StatusID:   "1900000000000091001",
			ScreenName: "off_parent",
		},
		Missing: []library.MissingRecord{
			{Item: "hls_video_1", Reason: "这条视频只有分段流，暂不支持缓存"},
		},
		Origin: &library.ItemOrigin{
			Site:   "x",
			ID:     "1900000000000091002",
			Author: library.ItemAuthor{Site: "x", UID: "9002", UniqueID: "off_mid", Name: "离线中层"},
			Text:   "离线中层正文",
			InReplyTo: &library.ItemReplyTarget{
				StatusID: "1900000000000091003",
			},
			Origin: &library.ItemOrigin{
				Site:   "x",
				ID:     "1900000000000091004",
				Author: library.ItemAuthor{Site: "x", UID: "9003", UniqueID: "off_inner", Name: "离线内层"},
				Text:   "离线内层正文",
			},
		},
	})
	tt.Frame()
	for _, lbl := range []string{
		"回复原帖：1900000000000091001",
		"回复原帖：1900000000000091003",
		"X分段流浏览器打开",
		"浏览器打开X离线原帖：1900000000000091002",
		"浏览器打开X离线内层原帖：1900000000000091004",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("offline X detail Click(%q) failed: %v", lbl, err)
		}
	}

	// Offline X Article embedded TweetID browser jump.
	app.OpenLibraryItemDetail(library.ItemMetadata{
		ItemKey: "x:dynamic:1900000000000091050",
		Site:    "x",
		Kind:    "dynamic",
		ID:      "1900000000000091050",
		RawID:   "1900000000000091050",
		URL:     "https://x.com/off_author/status/1900000000000091050",
		PubTs:   1710031500,
		Author:  library.ItemAuthor{Site: "x", UID: "9001", UniqueID: "off_author", Name: "离线X作者"},
		Article: &library.ItemArticle{
			Title: "离线文章嵌入推文跳转",
			Blocks: []library.ItemArticleBlock{
				{Type: "atomic", TweetID: "1900000000000091099"},
			},
		},
	})
	tt.Frame()
	if _, ok := tt.Find("打开文章引用帖子：1900000000000091099"); ok {
		t.Fatal("offline X article must keep online in-app button hidden")
	}
	if err := tt.Click("浏览器打开文章引用帖子：1900000000000091099"); err != nil {
		t.Fatalf("click offline X article TweetID browser jump: %v", err)
	}

	// Offline X Poll & HLS-only cards in renderXPollCard / renderXHLSOnlyNotice.
	pollTester := newTestTester(func(c *ui.Context) {
		ui.Column(c).FillWidth().Gap(8).Children(func() {
			app.renderXPollCard(c, &service.XPollSummaryDTO{
				TotalVotes: 10,
				Options:    []service.XPollOptionDTO{{Label: "选项A", Votes: 10}},
			}, "https://x.com/off_author/status/1900000000000091077", true)
			app.renderXHLSOnlyNotice(c, "这条视频只有分段流，暂不支持缓存", "https://x.com/off_author/status/1900000000000091078", true)
		})
	}, 720, 480)
	pollTester.Frame()
	if err := pollTester.Click("X投票浏览器打开"); err != nil {
		t.Fatalf("offline XPollCard click failed: %v", err)
	}
	if err := pollTester.Click("X分段流浏览器打开"); err != nil {
		t.Fatalf("offline XHLSOnlyNotice click failed: %v", err)
	}

	if stub.xCalls.Load() != callsBeforeOffline {
		t.Fatalf("offline X jumps issued %d unexpected API calls", stub.xCalls.Load()-callsBeforeOffline)
	}
	for _, want := range []string{
		"https://x.com/off_parent/status/1900000000000091001",
		"https://x.com/i/web/status/1900000000000091003",
		"https://x.com/off_author/status/1900000000000091000",
		"https://x.com/off_mid/status/1900000000000091002",
		"https://x.com/off_inner/status/1900000000000091004",
		"https://x.com/i/web/status/1900000000000091099",
		"https://x.com/off_author/status/1900000000000091077",
		"https://x.com/off_author/status/1900000000000091078",
	} {
		if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: want}) {
			t.Fatalf("expected MockDesktop URL %q, got %+v", want, desk.Actions())
		}
	}

	// 3. Mine Weibo & X origin post jumps open the origin post directly (not outer post).
	mineApp, mStub, mCleanup := newMineApp(t)
	defer mCleanup()
	mStub.mu.Lock()
	mStub.logged["weibo"] = true
	mStub.logged["x"] = true
	mStub.pages["weibo/favorites//"] = service.AccountPage{
		Items: []service.AccountItem{{
			Kind: service.AccountItemPost,
			Site: "weibo",
			ID:   "5000000000009200",
			Post: &service.WeiboPostView{
				Mid:       "5000000000009200",
				Author:    service.WeiboAuthorDTO{UID: "501", ScreenName: "收藏外层"},
				Text:      "收藏转发",
				IsRetweet: true,
				Retweeted: &service.WeiboPostView{
					Mid:          "5000000000009201",
					Author:       service.WeiboAuthorDTO{UID: "502", ScreenName: "原微博作者"},
					Text:         "原微博正文",
					CanonicalURL: "https://weibo.com/detail/5000000000009201",
				},
			},
		}},
	}
	mStub.pages["x/bookmarks//"] = service.AccountPage{
		Items: []service.AccountItem{{
			Kind: service.AccountItemPost,
			Site: "x",
			ID:   "1900000000000092000",
			XPost: &service.XPostDTO{
				ID:      "1900000000000092000",
				Author:  service.XAuthorDTO{RestID: "901", ScreenName: "bm_outer", Name: "书签外层"},
				Text:    "书签引用",
				IsQuote: true,
				Quoted: &service.XPostDTO{
					ID:           "1900000000000092001",
					Author:       service.XAuthorDTO{RestID: "902", ScreenName: "bm_orig", Name: "书签原帖"},
					Text:         "书签原帖正文",
					CanonicalURL: "https://x.com/bm_orig/status/1900000000000092001",
				},
			},
		}},
	}
	mStub.mu.Unlock()

	mtt := newTestTester(mineApp.View, 1280, 960)
	mineApp.OpenMine("weibo", service.AccountFavorites)
	mtt.Frame()
	mtt.Frame()
	if err := mtt.Click("我的打开原微博：5000000000009200"); err != nil {
		t.Fatalf("click Mine Weibo origin post jump: %v", err)
	}
	if mineApp.CurrentRoute != RouteWeiboPost {
		t.Fatalf("expected RouteWeiboPost after clicking Mine Weibo origin jump, got %s", mineApp.CurrentRoute)
	}

	mineApp.OpenMine("x", service.AccountBookmarks)
	mtt.Frame()
	mtt.Frame()
	if err := mtt.Click("我的打开X原帖：1900000000000092000"); err != nil {
		t.Fatalf("click Mine X origin post jump: %v", err)
	}
	if mineApp.CurrentRoute != RouteXPost {
		t.Fatalf("expected RouteXPost after clicking Mine X origin jump, got %s", mineApp.CurrentRoute)
	}
}

func TestHardenedExternalJumpRejectsUnsafeURLsAcrossViews(t *testing.T) {
	t.Parallel()
	app, desk, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 0)

	// History sidebar "在浏览器中打开" (shell.go:923) must reject unsafe scheme via openExternalURL.
	app.HistoryItems = []storage.HistoryEntry{{
		Site:         "bilibili",
		Kind:         "video",
		ID:           "BV1UnsafeHist",
		Title:        "恶意历史条目",
		CanonicalURL: "javascript:alert(1)",
	}}
	app.Navigate(RouteParse)
	tt := newTestTester(app.View, 1280, 960)
	tt.Frame()
	before := len(desk.Actions())
	chooseMenuItem(t, tt, "历史更多：BV1UnsafeHist", "在浏览器中打开")
	if len(desk.Actions()) != before {
		t.Fatalf("unsafe history URL reached MockDesktop: %+v", desk.Actions())
	}
	if app.BannerError == "" {
		t.Fatal("expected BannerError when rejecting unsafe history URL")
	}

	// Weibo rich card (weibo_post_view.go:521) must reject media CDN / signed URL via openExternalURL.
	app.BannerError = ""
	cardTester := newTestTester(func(c *ui.Context) {
		app.renderWeiboRichCard(c, &service.WeiboRichCardDTO{
			Kind:  "webpage",
			Title: "恶意卡片",
			URL:   "https://example.com/view?token=leak_secret",
		}, false)
	}, 720, 400)
	cardTester.Frame()
	if err := cardTester.Click("微博卡片在浏览器中打开：webpage"); err != nil {
		t.Fatalf("click unsafe Weibo rich card button: %v", err)
	}
	if len(desk.Actions()) != before {
		t.Fatalf("signed/secret Weibo card URL reached MockDesktop: %+v", desk.Actions())
	}
	if app.BannerError == "" {
		t.Fatal("expected BannerError when rejecting secret-bearing card URL")
	}
}

func TestHomeFeedAndOnlinePostCardOriginReplyMusicJumps(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()
	desk := stub.raw.Desktop().(*service.MockDesktop)

	if _, err := stub.LoginWithCookie(context.Background(), string(site.X), "auth_token=a; ct0=b", ""); err != nil {
		t.Fatal(err)
	}
	cacheDir := stub.raw.LibraryStore().CacheDir()

	// 1. Seed cached Bilibili forwarded dynamic, Douyin note with Music.ID, and X nested quote + reply on Home feed.
	biliSaved, err := stub.raw.LibraryStore().SaveItem(filepath.Join(cacheDir, "bilibili", "20001", "forwards", "880000101"), library.ItemMetadata{
		Version: 1, Site: "bilibili", Kind: "dynamic", ID: "880000101", RawID: "880000101",
		DynamicType: "DYNAMIC_TYPE_FORWARD", TypeLabel: "转发", Status: "complete",
		Title: "主页B站转发", Text: "主页B站转发评语", URL: "https://t.bilibili.com/880000101", PubTs: 1710050300,
		Author: library.ItemAuthor{Site: "bilibili", UID: "20001", Mid: 20001, Name: "B站转发者"},
		Origin: &library.ItemOrigin{
			Site: "bilibili", ID: "880000100", CanonicalURL: "https://t.bilibili.com/880000100",
			Author: library.ItemAuthor{Site: "bilibili", UID: "20055", Mid: 20055, Name: "B站原动态UP"},
			PubTs:  1710050000, Text: "主页B站原动态内容",
		},
	})
	if err != nil {
		t.Fatalf("SaveItem bili home: %v", err)
	}
	dySaved, err := stub.raw.LibraryStore().SaveItem(filepath.Join(cacheDir, "douyin", "dy_home", "works", "7388008101"), library.ItemMetadata{
		Version: 1, Site: "douyin", Kind: "dynamic", ID: "7388008101", RawID: "7388008101",
		TypeLabel: "图文", Status: "complete", Title: "主页抖音图文", Text: "主页抖音图文正文",
		URL: "https://www.douyin.com/note/7388008101", PubTs: 1710050200,
		Author:    library.ItemAuthor{Site: "douyin", UID: "MS4wLjABAAAA_home_dy", Name: "主页抖音作者"},
		NotePages: []library.NotePageRecord{{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 300, Height: 300}},
		Music:     &library.MusicInfo{ID: "7388009666", Title: "主页配乐曲", Author: "主页音乐人", Duration: 25},
	})
	if err != nil {
		t.Fatalf("SaveItem douyin home: %v", err)
	}
	xSaved, err := stub.raw.LibraryStore().SaveItem(filepath.Join(cacheDir, "x", "9001", "forwards", "1900000000000097001"), library.ItemMetadata{
		Version: 1, Site: "x", Kind: "dynamic", ID: "1900000000000097001", RawID: "1900000000000097001",
		DynamicType: "forward", TypeLabel: "引用帖子", Status: "complete",
		Text: "主页X引用主帖", URL: "https://x.com/home_x_u/status/1900000000000097001", PubTs: 1710050100,
		Author:    library.ItemAuthor{Site: "x", UID: "9001", UniqueID: "home_x_u", Name: "主页X作者"},
		InReplyTo: &library.ItemReplyTarget{StatusID: "1900000000000097000", ScreenName: "home_x_parent"},
		Origin: &library.ItemOrigin{
			Site: "x", ID: "1900000000000097002",
			Author: library.ItemAuthor{Site: "x", UID: "9002", UniqueID: "home_x_outer", Name: "主页X外层"},
			PubTs:  1710049900, Text: "主页X外层正文",
			Origin: &library.ItemOrigin{
				Site: "x", ID: "1900000000000097003",
				Author: library.ItemAuthor{Site: "x", UID: "9003", UniqueID: "home_x_inner", Name: "主页X内层"},
				PubTs:  1710049800, Text: "主页X内层正文",
			},
		},
	})
	if err != nil {
		t.Fatalf("SaveItem x home: %v", err)
	}

	app.CompleteLogin()
	app.Navigate(RouteHome)
	callsBefore := stub.xCalls.Load()
	tt := newTestTester(app.View, 1280, 1800)
	tt.Frame()

	for _, lbl := range []string{
		"原帖作者：" + biliSaved.ItemKey,
		"打开原内容：" + biliSaved.ItemKey,
		"打开配乐链接：feed-bgm:" + dySaved.ItemKey,
		"回复原帖：1900000000000097000",
		"打开原内容：" + xSaved.ItemKey,
		"打开内层原内容：" + xSaved.ItemKey,
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Home feed Click(%q) failed: %v", lbl, err)
		}
	}
	if stub.xCalls.Load() != callsBefore {
		t.Fatalf("Home feed jumps issued %d unexpected API calls", stub.xCalls.Load()-callsBefore)
	}
	for _, want := range []string{
		"https://space.bilibili.com/20055",
		"https://t.bilibili.com/880000100",
		"https://www.douyin.com/music/7388009666",
		"https://x.com/home_x_parent/status/1900000000000097000",
		"https://x.com/i/web/status/1900000000000097002",
		"https://x.com/i/web/status/1900000000000097003",
	} {
		if !slices.Contains(desk.Actions(), service.RecordedAction{Kind: "url", Target: want}) {
			t.Fatalf("expected Home feed MockDesktop URL %q, got %+v", want, desk.Actions())
		}
	}

	// 2. Online X User PostCard: clicking origin "打开原帖" navigates in-app to RouteXPost.
	app.CurrentXUser = &service.XUserDTO{RestID: "9001", ScreenName: "home_x_u", Name: "主页X作者"}
	app.XUserTab = "posts"
	app.XUserTabs = nil
	app.CurrentXPosts = []service.XPostDTO{{
		ID:      "1900000000000097100",
		Author:  service.XAuthorDTO{RestID: "9001", ScreenName: "home_x_u", Name: "主页X作者"},
		Text:    "在线X列表引用帖",
		IsQuote: true,
		Quoted: &service.XPostDTO{
			ID:           "1900000000000097101",
			Author:       service.XAuthorDTO{RestID: "9002", ScreenName: "home_x_outer", Name: "被引作者"},
			Text:         "被引原帖正文",
			CanonicalURL: "https://x.com/home_x_outer/status/1900000000000097101",
		},
	}}
	app.CurrentRoute = RouteXUser
	tt.Frame()
	if err := tt.Click("打开原帖：x:1900000000000097100"); err != nil {
		t.Fatalf("online X user PostCard origin click failed: %v", err)
	}
	if app.CurrentRoute != RouteXPost {
		t.Fatalf("expected RouteXPost after clicking online X PostCard origin jump, got %s", app.CurrentRoute)
	}
}
