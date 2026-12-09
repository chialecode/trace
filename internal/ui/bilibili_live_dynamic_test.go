package ui

import (
	"context"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/live"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

type spyBiliLiveDynamicBackend struct {
	service.BackendAPI
	mu           sync.Mutex
	startedRooms []int64
	stoppedRooms []int64
	rooms        map[int64]live.RoomState
	shortToReal  map[int64]int64
}

func newSpyBiliLiveDynamicBackend(base service.BackendAPI) *spyBiliLiveDynamicBackend {
	return &spyBiliLiveDynamicBackend{
		BackendAPI:  base,
		rooms:       make(map[int64]live.RoomState),
		shortToReal: make(map[int64]int64),
	}
}

func (b *spyBiliLiveDynamicBackend) StartLiveRecording(_ context.Context, roomID int64) (live.RoomState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.startedRooms = append(b.startedRooms, roomID)
	canonicalID := roomID
	shortID := int64(0)
	if realID, ok := b.shortToReal[roomID]; ok {
		canonicalID = realID
		shortID = roomID
	}
	st := b.rooms[canonicalID]
	st.Site = "bilibili"
	st.RoomID = canonicalID
	if shortID > 0 {
		st.ShortID = shortID
	}
	st.LiveStatus = 1
	st.Recording = true
	st.QualityName = "原画"
	st.Codec = "avc"
	b.rooms[canonicalID] = st
	return st, nil
}

func (b *spyBiliLiveDynamicBackend) StopLiveRecording(roomID int64) (live.RoomState, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.stoppedRooms = append(b.stoppedRooms, roomID)
	st := b.rooms[roomID]
	st.Site = "bilibili"
	st.RoomID = roomID
	st.LiveStatus = 1
	st.Recording = false
	b.rooms[roomID] = st
	return st, nil
}

func (b *spyBiliLiveDynamicBackend) ListLiveRooms() []live.RoomState {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]live.RoomState, 0, len(b.rooms))
	for _, rm := range b.rooms {
		out = append(out, rm)
	}
	return out
}

func (b *spyBiliLiveDynamicBackend) counts() (started, stopped []int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.startedRooms), slices.Clone(b.stoppedRooms)
}

func TestBilibiliLiveDynamicOnlineCardMenuAndRecording(t *testing.T) {
	t.Parallel()
	app, desk, cleanup := newTestUIApp(t)
	defer cleanup()

	spy := newSpyBiliLiveDynamicBackend(app.backend)
	spy.rooms[990011] = live.RoomState{
		Site:       "bilibili",
		UID:        50001,
		RoomID:     990011,
		Title:      "合成开播直播间",
		LiveStatus: 1,
	}
	app.backend = spy
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()

	liveRcmdDyn := bilibili.DynamicItem{
		ID:           "900000000000009001",
		Type:         "DYNAMIC_TYPE_LIVE_RCMD",
		TypeLabel:    "直播动态",
		Author:       bilibili.AuthorInfo{Mid: 50001, Name: "合成主播A"},
		PubTs:        1710000600,
		PubAction:    "直播了",
		Title:        "合成开播直播间",
		Links:        []site.TextLink{{Label: "合成开播直播间", URL: "https://live.bilibili.com/990011?live_from=85002"}},
		Images:       []bilibili.DynamicMedia{{URL: "https://i0.hdslb.com/bfs/live/synth_cover.jpg"}},
		CanonicalURL: "https://t.bilibili.com/900000000000009001",
		Card: &site.RichCardSummary{
			Kind:  "live",
			Label: "直播中",
			Title: "合成开播直播间",
			Desc:  "音乐 · 1214人看过",
			URL:   "https://live.bilibili.com/990011?live_from=85002",
		},
		Live: &bilibili.DynamicLiveInfo{
			RoomID:        990011,
			Title:         "合成开播直播间",
			Cover:         "https://i0.hdslb.com/bfs/live/synth_cover.jpg",
			AreaName:      "音乐",
			WatchedText:   "1214人看过",
			LiveStatus:    1,
			LiveStartTime: 1710000000,
			URL:           "https://live.bilibili.com/990011?live_from=85002",
		},
	}

	// 1. Online /user › 动态 view with DYNAMIC_TYPE_LIVE_RCMD (live_status == 1).
	app.CurrentUser = &bilibili.UserSpace{Mid: 50001, Name: "合成主播A"}
	app.UserTab = "dynamics"
	app.UserDynamics = []bilibili.DynamicItem{liveRcmdDyn}
	app.CurrentRoute = RouteUser

	tt := newTestTester(app.View, 1280, 960)
	tt.Frame()

	if _, ok := tt.Find("B站直播动态卡片：900000000000009001"); !ok {
		t.Fatal("expected native Bilibili live card on /user dynamics")
	}
	if !tt.HasText("直播中") || !tt.HasText("合成开播直播间") || !tt.HasText("音乐 · 1214人看过") {
		t.Fatal("expected live badge, title, and area · watched subtitle on /user dynamics")
	}
	if tt.HasText("TRACE 暂不支持完整展示") {
		t.Fatal("LIVE_RCMD must not show degraded banner")
	}
	if tt.HasText("微博直播暂不支持录制") {
		t.Fatal("Bilibili live card must never show Weibo live unsupported copy")
	}
	if _, ok := tt.Find("打开链接：合成开播直播间"); ok {
		t.Fatal("LIVE_RCMD must suppress duplicate bare-link title above card")
	}
	if _, ok := tt.Find("查看图片 1"); ok {
		t.Fatal("LIVE_RCMD must suppress duplicate raw image grid")
	}

	// "⋯" menu must hide "缓存" for DYNAMIC_TYPE_LIVE_RCMD while keeping browser & copy actions.
	items := menuItems(t, tt, "帖子更多：dyn:900000000000009001")
	if slices.Contains(items, "缓存") {
		t.Fatalf("DYNAMIC_TYPE_LIVE_RCMD menu must hide 缓存, got %v", items)
	}
	if !slices.Contains(items, "在浏览器中打开") || !slices.Contains(items, "复制链接") {
		t.Fatalf("DYNAMIC_TYPE_LIVE_RCMD menu missing browser/copy items: %v", items)
	}

	// Open live room in browser button works via safe URL validation.
	if err := tt.Click("直播动态在浏览器中打开：900000000000009001"); err != nil {
		t.Fatalf("click live card open-in-browser: %v", err)
	}
	wantOpen := service.RecordedAction{Kind: "url", Target: "https://live.bilibili.com/990011?live_from=85002"}
	if !slices.Contains(desk.Actions(), wantOpen) {
		t.Fatalf("expected openExternalURL %+v, got %+v", wantOpen, desk.Actions())
	}

	// Direct "录制" -> "停止录制" toggle reuses startLiveRecording / stopLiveRecording.
	if err := tt.Click("直播动态开始录制：900000000000009001"); err != nil {
		t.Fatalf("click live card start recording: %v", err)
	}
	settle(tt, 3)
	started, stopped := spy.counts()
	if !slices.Equal(started, []int64{990011}) || len(stopped) != 0 {
		t.Fatalf("after start recording: started=%v stopped=%v", started, stopped)
	}
	if _, ok := tt.Find("直播动态停止录制：900000000000009001"); !ok {
		t.Fatal("expected stop recording button once room is recording")
	}

	if err := tt.Click("直播动态停止录制：900000000000009001"); err != nil {
		t.Fatalf("click live card stop recording: %v", err)
	}
	settle(tt, 3)
	started, stopped = spy.counts()
	if !slices.Equal(started, []int64{990011}) || !slices.Equal(stopped, []int64{990011}) {
		t.Fatalf("after stop recording: started=%v stopped=%v", started, stopped)
	}
	if _, ok := tt.Find("直播动态开始录制：900000000000009001"); !ok {
		t.Fatal("expected start recording button restored after stopping")
	}
}

func TestBilibiliLiveDynamicDetailOfflineShareAndForwardedOrigin(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()

	// 1. Parse/Detail (/video) with offline LIVE_RCMD (live_status == 0): no record button, no "缓存" in menu.
	offlineRcmd := bilibili.DynamicItem{
		ID:           "900000000000009002",
		Type:         "DYNAMIC_TYPE_LIVE_RCMD",
		TypeLabel:    "直播动态",
		Author:       bilibili.AuthorInfo{Mid: 50002, Name: "合成主播B"},
		PubTs:        1710001000,
		Title:        "合成已下播动态",
		Images:       []bilibili.DynamicMedia{{URL: "https://i0.hdslb.com/bfs/live/offline.jpg"}},
		CanonicalURL: "https://t.bilibili.com/900000000000009002",
		Card: &site.RichCardSummary{
			Kind:  "live",
			Label: "直播",
			Title: "合成已下播动态",
			Desc:  "绘画 · 320人看过",
			URL:   "https://live.bilibili.com/990022",
		},
		Live: &bilibili.DynamicLiveInfo{
			RoomID:      990022,
			Title:       "合成已下播动态",
			Cover:       "https://i0.hdslb.com/bfs/live/offline.jpg",
			AreaName:    "绘画",
			WatchedText: "320人看过",
			LiveStatus:  0,
			URL:         "https://live.bilibili.com/990022",
		},
	}
	app.CurrentVideo = nil
	app.CurrentLibraryDetail = nil
	app.CurrentDynamic = &offlineRcmd
	app.CurrentRoute = RouteVideo

	tt := newTestTester(app.View, 720, 900)
	tt.Frame()
	if _, ok := tt.Find("B站直播动态卡片：900000000000009002"); !ok {
		t.Fatal("expected native live card on /video detail")
	}
	if !tt.HasText("绘画 · 320人看过") || !tt.HasText("直播") {
		t.Fatal("expected subtitle and 直播 badge for offline live_rcmd")
	}
	if _, ok := tt.Find("直播动态开始录制：900000000000009002"); ok {
		t.Fatal("offline live_rcmd (live_status==0) must not show record button")
	}
	if items := menuItems(t, tt, "帖子更多：dyn:900000000000009002"); slices.Contains(items, "缓存") {
		t.Fatalf("/video detail LIVE_RCMD must hide 缓存 in menu, got %v", items)
	}

	// 2. DYNAMIC_TYPE_LIVE share with commentary: keeps commentary text, record button, AND "缓存" in menu.
	liveShare := bilibili.DynamicItem{
		ID:           "900000000000009003",
		Type:         "DYNAMIC_TYPE_LIVE",
		TypeLabel:    "直播分享",
		Author:       bilibili.AuthorInfo{Mid: 50003, Name: "合成分享UP"},
		PubTs:        1710002000,
		Title:        "合成直播分享间",
		Text:         "今晚来听歌吧",
		Images:       []bilibili.DynamicMedia{{URL: "https://i0.hdslb.com/bfs/live/share.jpg"}},
		CanonicalURL: "https://t.bilibili.com/900000000000009003",
		Card: &site.RichCardSummary{
			Kind:  "live",
			Label: "直播中",
			Title: "合成直播分享间",
			Desc:  "唱见电台 · 888人看过",
			URL:   "https://live.bilibili.com/990033",
		},
		Live: &bilibili.DynamicLiveInfo{
			RoomID:      990033,
			Title:       "合成直播分享间",
			Cover:       "https://i0.hdslb.com/bfs/live/share.jpg",
			AreaName:    "唱见电台",
			WatchedText: "888人看过",
			BadgeText:   "直播中",
			LiveStatus:  1,
			URL:         "https://live.bilibili.com/990033",
		},
	}
	app.CurrentDynamic = &liveShare
	clear(app.postCards)
	tt.Frame()
	if !tt.HasText("今晚来听歌吧") || !tt.HasText("唱见电台 · 888人看过") {
		t.Fatal("expected commentary and subtitle on DYNAMIC_TYPE_LIVE detail")
	}
	if _, ok := tt.Find("直播动态开始录制：900000000000009003"); !ok {
		t.Fatal("expected record button on live DYNAMIC_TYPE_LIVE detail")
	}
	if _, ok := tt.Find("查看图片 1"); ok {
		t.Fatal("DYNAMIC_TYPE_LIVE must not duplicate cover in raw image grid")
	}
	if items := menuItems(t, tt, "帖子更多：dyn:900000000000009003"); !slices.Contains(items, "缓存") {
		t.Fatalf("DYNAMIC_TYPE_LIVE share should still allow 缓存, got %v", items)
	}

	// 3. Forwarded DYNAMIC_TYPE_LIVE_RCMD origin renders native live card inside origin without duplicate raw image grid.
	origRcmd := bilibili.DynamicItem{
		ID:           "900000000000009005",
		Type:         "DYNAMIC_TYPE_LIVE_RCMD",
		TypeLabel:    "直播动态",
		Author:       bilibili.AuthorInfo{Mid: 50005, Name: "合成开播原UP"},
		PubTs:        1710002500,
		Title:        "合成转发原直播",
		Images:       []bilibili.DynamicMedia{{URL: "https://i0.hdslb.com/bfs/live/fwd_cover.jpg"}},
		CanonicalURL: "https://t.bilibili.com/900000000000009005",
		Card: &site.RichCardSummary{
			Kind:  "live",
			Label: "直播中",
			Title: "合成转发原直播",
			Desc:  "单机游戏 · 512人看过",
			URL:   "https://live.bilibili.com/990055",
		},
		Live: &bilibili.DynamicLiveInfo{
			RoomID:      990055,
			Title:       "合成转发原直播",
			Cover:       "https://i0.hdslb.com/bfs/live/fwd_cover.jpg",
			AreaName:    "单机游戏",
			WatchedText: "512人看过",
			LiveStatus:  1,
			URL:         "https://live.bilibili.com/990055",
		},
	}
	fwd := bilibili.DynamicItem{
		ID:           "900000000000009004",
		Type:         "DYNAMIC_TYPE_FORWARD",
		TypeLabel:    "转发动态",
		Author:       bilibili.AuthorInfo{Mid: 50004, Name: "合成转发者"},
		PubTs:        1710002600,
		Text:         "转发围观直播",
		Images:       []bilibili.DynamicMedia{{URL: "https://i0.hdslb.com/bfs/live/fwd_cover.jpg"}},
		CanonicalURL: "https://t.bilibili.com/900000000000009004",
		Origin:       &origRcmd,
	}
	app.CurrentDynamic = &fwd
	clear(app.postCards)
	tt.Frame()
	if _, ok := tt.Find("转发原内容：dyn:900000000000009004"); !ok {
		t.Fatal("expected origin quote box for forwarded live_rcmd")
	}
	if _, ok := tt.Find("B站直播动态卡片：900000000000009005"); !ok {
		t.Fatal("expected native live card inside forwarded origin")
	}
	if _, ok := tt.Find("查看图片 1"); ok {
		t.Fatal("forwarded live_rcmd must not duplicate hoisted cover as outer raw image grid")
	}
	if tt.HasText("微博直播暂不支持录制") || tt.HasText("TRACE 暂不支持完整展示") {
		t.Fatal("forwarded live_rcmd must not show Weibo copy or degraded banner")
	}
}

func TestCachedBilibiliLiveCardNeverShowsWeiboUnsupportedCopy(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newXUITestHarness(t)
	defer cleanup()

	cacheDir := stub.raw.LibraryStore().CacheDir()
	saved, err := stub.raw.LibraryStore().SaveItem(filepath.Join(cacheDir, "bilibili", "60001", "dynamics", "900000000000009100"), library.ItemMetadata{
		Version:     1,
		Site:        "bilibili",
		Kind:        "dynamic",
		ID:          "dynamic:900000000000009100",
		RawID:       "900000000000009100",
		DynamicType: "DYNAMIC_TYPE_LIVE",
		TypeLabel:   "直播分享",
		Status:      "complete",
		Title:       "合成已缓存B站直播分享",
		Text:        "精彩回看记录",
		URL:         "https://t.bilibili.com/900000000000009100",
		PubTs:       1710050000,
		CachedAt:    "2026-03-05T10:00:00Z",
		Author:      library.ItemAuthor{Site: "bilibili", UID: "60001", Mid: 60001, Name: "合成B站UP"},
		Card: &library.ItemRichCard{
			Kind:  "live",
			Label: "直播",
			Title: "合成已缓存B站直播分享",
			Desc:  "娱乐 · 999人看过",
			URL:   "https://live.bilibili.com/667788",
		},
	})
	if err != nil {
		t.Fatalf("SaveItem: %v", err)
	}
	if _, err := stub.raw.CreateSubscription("合成B站UP", "", []subscription.AccountRef{
		{Site: "bilibili", UID: "60001", Name: "合成B站UP"},
	}, subscription.SubRules{ScheduledCheck: true}); err != nil {
		t.Fatalf("CreateSubscription: %v", err)
	}

	card := app.buildFeedPostCard(library.FeedEntry{
		FeedKey: saved.ItemKey, ItemKey: saved.ItemKey, Site: "bilibili", Kind: "dynamic",
		RawID: "900000000000009100", Mid: 60001, AuthorName: "合成B站UP",
		Title: saved.Title, Summary: saved.Text, CanonicalURL: saved.URL,
		PubTs: saved.PubTs, Cached: true, CacheStatus: "green",
	})
	if card.WeiboCard != nil {
		t.Fatalf("Bilibili cached live card must NOT route to WeiboCard: %+v", card.WeiboCard)
	}
	if card.BiliLive == nil || card.BiliLive.RoomID != 667788 || card.BiliLive.Desc != "娱乐 · 999人看过" {
		t.Fatalf("expected BiliLive populated from cached ItemRichCard, got %+v", card.BiliLive)
	}

	app.CompleteLogin()
	app.Navigate(RouteHome)
	tt := newTestTester(app.View, 1280, 960)
	tt.Frame()
	if _, ok := tt.Find("B站直播动态卡片：900000000000009100"); !ok {
		t.Fatal("expected native Bilibili live card rendered on Home for cached live share")
	}
	if tt.HasText("微博直播暂不支持录制") {
		t.Fatal("Home cached Bilibili live card must NEVER show Weibo unsupported copy")
	}
	if _, ok := tt.Find("直播动态开始录制：900000000000009100"); ok {
		t.Fatal("cached Home live share must not show online live record button")
	}

	// Direct defensive check on renderRichCardForSite: Bilibili omits Weibo live copy while Weibo keeps it.
	biliCardTester := newTestTester(func(c *ui.Context) {
		app.renderRichCardForSite(c, "bilibili", &service.WeiboRichCardDTO{
			Kind:  "live",
			Title: "B站兜底测试",
			URL:   "https://live.bilibili.com/667788",
		}, false)
	}, 720, 400)
	biliCardTester.Frame()
	if biliCardTester.HasText("微博直播暂不支持录制") || biliCardTester.HasText("微博直播") {
		t.Fatal("renderRichCardForSite(bilibili, live) leaked Weibo copy")
	}

	wbCardTester := newTestTester(func(c *ui.Context) {
		app.renderWeiboRichCard(c, &service.WeiboRichCardDTO{
			Kind:  "live",
			Title: "微博直播测试",
			URL:   "https://weibo.com/l/wblive/p/show/1022:2321325000000000000001",
		}, false)
	}, 720, 400)
	wbCardTester.Frame()
	if !wbCardTester.HasText("微博直播暂不支持录制，可以在浏览器中打开") {
		t.Fatal("renderWeiboRichCard(weibo, live) should keep Weibo live unsupported notice")
	}
}

func TestBilibiliLiveDynamicShortRoomIDResolvesCanonicalStop(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	spy := newSpyBiliLiveDynamicBackend(app.backend)
	spy.shortToReal[100] = 21452505
	app.backend = spy
	if _, err := app.backend.ImportCookie(context.Background(), "SESSDATA=fixture; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}
	app.CompleteLogin()
	app.LiveRooms = nil

	shortLiveDyn := bilibili.DynamicItem{
		ID:           "900000000000009099",
		Type:         "DYNAMIC_TYPE_LIVE_RCMD",
		TypeLabel:    "直播动态",
		Author:       bilibili.AuthorInfo{Mid: 50099, Name: "合成短号主播"},
		PubTs:        1710009000,
		Title:        "短号直播间",
		CanonicalURL: "https://t.bilibili.com/900000000000009099",
		Card: &site.RichCardSummary{
			Kind:  "live",
			Label: "直播中",
			Title: "短号直播间",
			Desc:  "娱乐 · 500人看过",
			URL:   "https://live.bilibili.com/100",
		},
		Live: &bilibili.DynamicLiveInfo{
			RoomID:      100,
			Title:       "短号直播间",
			AreaName:    "娱乐",
			WatchedText: "500人看过",
			LiveStatus:  1,
			URL:         "https://live.bilibili.com/100",
		},
	}

	app.CurrentVideo = nil
	app.CurrentLibraryDetail = nil
	app.CurrentDynamic = &shortLiveDyn
	app.CurrentRoute = RouteVideo

	tt := newTestTester(app.View, 1000, 800)
	tt.Frame()

	// Start with short ID 100; backend resolves canonical RoomID 21452505 with ShortID 100.
	if err := tt.Click("直播动态开始录制：900000000000009099"); err != nil {
		t.Fatalf("click start recording for short room ID: %v", err)
	}
	settle(tt, 3)

	// Card must match rm.ShortID == 100 and flip to "停止录制".
	if _, ok := tt.Find("直播动态停止录制：900000000000009099"); !ok {
		t.Fatalf("expected short-ID live card to flip to 停止录制; LiveRooms=%+v", app.LiveRooms)
	}

	// Clicking "停止录制" must pass canonical RoomID 21452505 (not short ID 100) to StopLiveRecording.
	if err := tt.Click("直播动态停止录制：900000000000009099"); err != nil {
		t.Fatalf("click stop recording for short room ID: %v", err)
	}
	settle(tt, 3)

	started, stopped := spy.counts()
	if !slices.Equal(started, []int64{100}) {
		t.Fatalf("expected StartLiveRecording called with [100], got %v", started)
	}
	if !slices.Equal(stopped, []int64{21452505}) {
		t.Fatalf("expected StopLiveRecording called with canonical [21452505], got %v", stopped)
	}
	if _, ok := tt.Find("直播动态开始录制：900000000000009099"); !ok {
		t.Fatal("expected card to flip back to 录制 after stopping canonical room")
	}

	// Second start with known ShortID->RoomID mapping uses canonical RoomID 21452505 directly.
	if err := tt.Click("直播动态开始录制：900000000000009099"); err != nil {
		t.Fatalf("click second start recording for short room ID: %v", err)
	}
	settle(tt, 3)
	started, stopped = spy.counts()
	if !slices.Equal(started, []int64{100, 21452505}) || !slices.Equal(stopped, []int64{21452505}) {
		t.Fatalf("after warm restart: started=%v stopped=%v", started, stopped)
	}
}
