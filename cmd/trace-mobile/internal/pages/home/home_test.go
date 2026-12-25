package home

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/mediaview"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/companionclient"
	"trace.invalid/trace/internal/testutil"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

func makeTinyPNG(col color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 64, 36))
	for y := 0; y < 36; y++ {
		for x := 0; x < 64; x++ {
			img.SetRGBA(x, y, col)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

type homeTestHost struct {
	mu         sync.Mutex
	client     *companionclient.Client
	proxy      *companionclient.MediaProxy
	imgCache   *companionclient.MemoryImageCache
	router     *ui.Router
	onUpdate   func()
	openedURLs []string
	samplePNG  []byte
}

func (h *homeTestHost) ConnState() pagekit.ConnState { return pagekit.ConnConnected }
func (h *homeTestHost) Desktop() pagekit.DesktopSnapshot {
	return pagekit.DesktopSnapshot{ComputerName: "Studio-PC"}
}
func (h *homeTestHost) Client() *companionclient.Client                   { return h.client }
func (h *homeTestHost) MediaProxy() *companionclient.MediaProxy           { return h.proxy }
func (h *homeTestHost) ImageCache() *companionclient.MemoryImageCache     { return h.imgCache }
func (h *homeTestHost) Window() *mygo.Window                              { return nil }
func (h *homeTestHost) Router() *ui.Router                                { return h.router }
func (h *homeTestHost) PushRoute(path string)                             { h.router.Push(path) }
func (h *homeTestHost) Back()                                             { h.router.Back() }
func (h *homeTestHost) PushWindow(string, func(*ui.Context)) *mygo.Window { return nil }
func (h *homeTestHost) SetTasksBadge(int)                                 {}
func (h *homeTestHost) SelectTab(pagekit.TabID)                           {}
func (h *homeTestHost) RefreshStatus()                                    {}
func (h *homeTestHost) Unpair()                                           {}

func (h *homeTestHost) OpenExternal(rawURL string) error {
	h.mu.Lock()
	h.openedURLs = append(h.openedURLs, rawURL)
	h.mu.Unlock()
	return nil
}

func (h *homeTestHost) Update(fn func()) {
	if fn != nil {
		fn()
	}
	h.mu.Lock()
	cb := h.onUpdate
	h.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (h *homeTestHost) FetchImage(_ context.Context, _ string) ([]byte, error) {
	return h.samplePNG, nil
}

type syntheticFeedServer struct {
	mu          sync.Mutex
	items       []companionapi.FeedItem
	subs        []companionapi.FeedSubscriptionRow
	subsBySite  map[string][]companionapi.FeedSubscriptionRow
	positions   map[string]companionapi.HomePosition
	seenReqs    []companionapi.FeedSeenRequest
	putPosReqs  []companionapi.HomePosition
	desktopSeen map[string]int64
}

var (
	sharedCertOnce sync.Once
	sharedCert     tls.Certificate
	sharedCertFP   string
	sharedCertErr  error
)

func sharedSyntheticTLSCert(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	sharedCertOnce.Do(func() {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			sharedCertErr = err
			return
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(1),
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
			KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			sharedCertErr = err
			return
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			sharedCertErr = err
			return
		}
		sharedCert = tls.Certificate{
			Certificate: [][]byte{der},
			PrivateKey:  key,
			Leaf:        leaf,
		}
		sharedCertFP = companionclient.Fingerprint(der)
	})
	if sharedCertErr != nil {
		t.Fatal(sharedCertErr)
	}
	return sharedCert, sharedCertFP
}

// UI tests in this package run serially because pages/home uses MyGo v0.10.0
// PullToRefresh and ZIndex, which write unprotected package-global hooks
// (ui/refresh.go:45 refreshPainter, ui/zindex.go:52 zPaint/zCommit).
func newMobileTester(view func(*ui.Context), width, height int) *ui.Tester {
	return ui.NewTesterWith(view, width, height, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
}

func settleAnim(tt *ui.Tester) {
	tt.Frame()
	if tt.FramePending() {
		tt.Advance(200 * time.Millisecond)
		tt.Frame()
	}
}

func newSyntheticFeedServer(t *testing.T, count int) (*syntheticFeedServer, *homeTestHost, func()) {
	t.Helper()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC).Unix()
	sites := []string{"bilibili", "douyin", "weibo", "x"}

	items := make([]companionapi.FeedItem, count)
	for i := 0; i < count; i++ {
		site := sites[i%len(sites)]
		pubTs := now - int64(i*60)
		it := companionapi.FeedItem{
			FeedKey:    fmt.Sprintf("feed-%05d", i),
			ItemKey:    fmt.Sprintf("%s_item_%05d", site, i),
			Site:       site,
			Kind:       "dynamic",
			AuthorUID:  fmt.Sprintf("uid-%d", i%10),
			AuthorName: fmt.Sprintf("创作者 %d", i%10),
			SubID:      fmt.Sprintf("sub-%d", i%4),
			SubName:    fmt.Sprintf("订阅组 %d", i%4),
			Title:      fmt.Sprintf("缓存内容标题 #%d", i),
			Text:       fmt.Sprintf("这是第 %d 条合成缓存内容，包含链接 https://example.com/item/%d 供测试。", i, i),
			PubTs:      pubTs,
		}
		switch i % 4 {
		case 0:
			it.Kind = "video"
			it.Duration = 325
			it.CoverRelPath = "cover.jpg"
			it.VideoRelPath = "video.mp4"
			it.QualitySummary = "1080P · AVC"
		case 1:
			it.Images = []companionapi.FeedImage{
				{Path: "images/01.jpg", Width: 1200, Height: 800},
				{Path: "images/02.jpg", Width: 800, Height: 800, Motion: "images/02_live.mp4"},
			}
		case 2:
			it.Images = []companionapi.FeedImage{
				{Path: "images/01.jpg", NoWatermark: "images/01_nowm.jpg", Width: 900, Height: 1200},
			}
			it.Origin = &companionapi.ItemOriginDTO{
				Site:       "weibo",
				AuthorName: "原博主",
				Text:       "被转发的原微博正文",
			}
		case 3:
			it.Kind = "live"
			it.CoverRelPath = "cover.jpg"
			it.QualitySummary = "原画 · AVC"
			it.Live = &companionapi.LiveInfoDTO{
				RoomID:      "8888",
				QualityName: "原画",
				Codec:       "AVC",
				Segments: []companionapi.LiveSegmentDTO{
					{File: "seg_01.mp4", DurationSec: 1800, Codec: "AVC"},
					{File: "seg_02.mp4", DurationSec: 1200, Codec: "AVC"},
				},
			}
		}
		items[i] = it
	}

	s := &syntheticFeedServer{
		items: items,
		subs: []companionapi.FeedSubscriptionRow{
			{SubID: "sub-0", Name: "正在直播主播", Live: true, Unread: true, LatestPubTs: now},
			{SubID: "sub-1", Name: "有更新作者", Live: false, Unread: true, LatestPubTs: now - 60},
			{SubID: "sub-2", Name: "已读订阅", Live: false, Unread: false, LatestPubTs: now - 120},
		},
		positions:   map[string]companionapi.HomePosition{},
		desktopSeen: map[string]int64{},
	}

	cert, fp := sharedSyntheticTLSCert(t)

	srv := httptest.NewUnstartedServer(http.HandlerFunc(s.serveHTTP))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}
	srv.StartTLS()

	addr := strings.TrimPrefix(srv.URL, "https://")
	rec := companionclient.PairingRecord{
		Node:     "node-1",
		Name:     "Studio-PC",
		Channel:  "stable",
		FP:       fp,
		Addrs:    []string{addr},
		LastAddr: addr,
	}
	cli, err := companionclient.NewClient(rec, "tok-secret-home", "0.1.0-dev", "stable")
	if err != nil {
		srv.Close()
		t.Fatal(err)
	}
	proxy, err := companionclient.NewMediaProxy(cli.HTTPClient(), func() (string, string, string, string, bool) {
		return cli.ActiveBaseURL(), cli.Token(), cli.AppVersion(), cli.Channel(), true
	})
	if err != nil {
		cli.Close()
		srv.Close()
		t.Fatal(err)
	}

	router := ui.NewRouter("/")
	router.Transition = ui.TransitionNone
	host := &homeTestHost{
		client:    cli,
		proxy:     proxy,
		imgCache:  companionclient.NewMemoryImageCache(companionclient.DefaultImageCacheBytes),
		router:    router,
		samplePNG: makeTinyPNG(color.RGBA{R: 70, G: 140, B: 230, A: 255}),
	}
	cleanup := func() {
		_ = proxy.Close()
		cli.Close()
		srv.Close()
	}
	return s, host, cleanup
}

func (s *syntheticFeedServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case r.URL.Path == companionapi.PathFeed && r.Method == http.MethodGet:
		q := r.URL.Query()
		site := q.Get("site")
		subID := q.Get("subId")
		limit := 30
		if l, err := strconv.Atoi(q.Get("limit")); err == nil && l > 0 {
			limit = l
		}
		cursorPubTs, _ := strconv.ParseInt(q.Get("cursorPubTs"), 10, 64)
		cursorKey := q.Get("cursorKey")

		s.mu.Lock()
		filtered := make([]companionapi.FeedItem, 0, limit+1)
		for _, it := range s.items {
			if site != "" && site != "all" && it.Site != site {
				continue
			}
			if subID != "" && it.SubID != subID {
				continue
			}
			// Match real desktop handleFeed: cursor filtering ONLY activates when cursorKey != "",
			// and skips rows >= (cursorPubTs, cursorKey) in DESC order.
			if cursorKey != "" {
				if it.PubTs > cursorPubTs || (it.PubTs == cursorPubTs && it.FeedKey >= cursorKey) {
					continue
				}
			}
			filtered = append(filtered, it)
			if len(filtered) > limit {
				break
			}
		}
		s.mu.Unlock()

		hasMore := len(filtered) > limit
		if hasMore {
			filtered = filtered[:limit]
		}
		var next *companionapi.FeedCursor
		if hasMore && len(filtered) > 0 {
			last := filtered[len(filtered)-1]
			next = &companionapi.FeedCursor{PubTs: last.PubTs, Key: last.FeedKey}
		}
		_ = json.NewEncoder(w).Encode(companionapi.FeedPageResponse{
			Items:      filtered,
			NextCursor: next,
			HasMore:    hasMore,
		})

	case r.URL.Path == companionapi.PathFeedSubscriptions && r.Method == http.MethodGet:
		site := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("site")))
		if site == "" {
			site = "all"
		}
		s.mu.Lock()
		var rows []companionapi.FeedSubscriptionRow
		if s.subsBySite != nil {
			if list, ok := s.subsBySite[site]; ok {
				rows = append([]companionapi.FeedSubscriptionRow(nil), list...)
			}
		}
		if rows == nil {
			rows = append([]companionapi.FeedSubscriptionRow(nil), s.subs...)
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(companionapi.FeedSubscriptionsResponse{Items: rows})

	case r.URL.Path == companionapi.PathFeedSeen && r.Method == http.MethodPost:
		var req companionapi.FeedSeenRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		s.mu.Lock()
		s.seenReqs = append(s.seenReqs, req)
		s.desktopSeen["sub:"+req.SubID] = req.SeenTs
		for i := range s.subs {
			if s.subs[i].SubID == req.SubID {
				s.subs[i].Unread = false
			}
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true})

	case r.URL.Path == companionapi.PathFeedPosition && r.Method == http.MethodGet:
		s.mu.Lock()
		posCopy := make(map[string]companionapi.HomePosition, len(s.positions))
		for k, v := range s.positions {
			posCopy[k] = v
		}
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(companionapi.HomePositionsResponse{Positions: posCopy})

	case r.URL.Path == companionapi.PathFeedPosition && r.Method == http.MethodPut:
		var pos companionapi.HomePosition
		_ = json.NewDecoder(r.Body).Decode(&pos)
		s.mu.Lock()
		site := pos.Site
		if site == "" {
			site = "all"
		}
		s.positions[site] = pos
		s.putPosReqs = append(s.putPosReqs, pos)
		s.mu.Unlock()
		_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true})

	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func assertNoHorizontalOverflow(t *testing.T, tt *ui.Tester, width int) {
	t.Helper()
	for _, info := range tt.AccessAll() {
		if info.Bounds.W <= 0 || info.Bounds.H <= 0 || info.Offscreen {
			continue
		}
		if info.Bounds.X < -1 || info.Bounds.X+info.Bounds.W > float32(width)+1 {
			t.Fatalf("horizontal overflow at width=%d on %q (%s): rect=%+v", width, info.Name, info.Value, info.Bounds)
		}
	}
}

func saveOptionalShot(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv("TRACE_MOBILE_SHOTS_DIR"))
	if dir == "" {
		return
	}
	testutil.NoError(t, os.MkdirAll(dir, 0o755))
	f, err := os.Create(filepath.Join(dir, name+".png"))
	testutil.NoError(t, err)
	defer f.Close()
	testutil.NoError(t, png.Encode(f, tt.Image()))
}

func populatedHome(count int) (*Page, *homeTestHost) {
	p := New()
	for i := range count {
		id := strconv.Itoa(i)
		p.subs = append(p.subs, companionapi.FeedSubscriptionRow{SubID: id, Name: "订阅" + id})
	}
	st := p.feedForLocked("all")
	st.loadedOnce = true
	for i := range 50 {
		id := strconv.Itoa(i)
		st.items = append(st.items, companionapi.FeedItem{ItemKey: id, Title: "动态" + id, Text: "合成正文"})
	}
	return p, &homeTestHost{client: &companionclient.Client{}, router: ui.NewRouter("/")}
}

func TestAvatarStripOnlyBuildsViewportAndReachesLastSubscription(t *testing.T) {
	p, host := populatedHome(300)
	tt := newMobileTester(func(c *ui.Context) { p.View(c, host) }, 360, 800)
	tt.Frame()
	first, ok := tt.Find("订阅0")
	if !ok || tt.HasText("订阅299") || p.stripScroll.MaxX < 19000 {
		t.Fatalf("unexpected initial viewport, maxX=%v", p.stripScroll.MaxX)
	}
	maxX := p.stripScroll.MaxX
	tt.Scroll(first.X+5, first.Y+5, maxX, 0)
	tt.Frame()
	last, ok := tt.Find("订阅299")
	if !ok || last.X < 0 || last.X+last.W > 360 || tt.HasText("订阅0") || p.stripScroll.MaxX != maxX {
		t.Fatalf("unexpected last avatar bounds=%+v offset=%v maxX=%v", last, p.stripScroll.X, p.stripScroll.MaxX)
	}
	p.subs = p.subs[:2]
	tt.Frame()
	if p.stripScroll.X != 0 || !tt.HasText("订阅0") || !tt.HasText("订阅1") {
		t.Fatal("shorter filtered strip did not return to the visible range")
	}
}

func BenchmarkHomeScroll(b *testing.B) {
	p, host := populatedHome(300)
	tt := newMobileTester(func(c *ui.Context) { p.View(c, host) }, 412, 915)
	tt.Frame()
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		delta := float32(16)
		if i%60 >= 30 {
			delta = -delta
		}
		tt.Scroll(200, 500, 0, delta)
	}
}

func TestHome5000ItemsPerformanceSharedSeenPositionAndResponsive(t *testing.T) {
	srv, host, cleanup := newSyntheticFeedServer(t, 5000)
	defer cleanup()

	p := New()
	p.posSaveDelay = 20 * time.Millisecond
	p.nowFn = func() time.Time { return time.Date(2026, 11, 26, 12, 5, 0, 0, time.UTC) }

	var openedImages []mediaview.ImageItem
	var openedVideo mediaview.VideoRequest
	p.openImageFn = func(_ pagekit.Host, items []mediaview.ImageItem, _ int) { openedImages = items }
	p.openVideoFn = func(_ pagekit.Host, req mediaview.VideoRequest) { openedVideo = req }

	notify := make(chan struct{}, 64)
	host.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	view := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
	}

	start := time.Now()
	p.OnConnected(host)
	tt := newMobileTester(view, 412, 915)
	pumpUntil := func(cond func() bool) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			tt.Frame()
			if cond() {
				return
			}
			select {
			case <-notify:
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	pumpUntil(func() bool {
		return tt.HasText("缓存内容标题 #0") && tt.HasText("正在直播主播")
	})
	firstScreenElapsed := time.Since(start)
	if !tt.HasText("缓存内容标题 #0") {
		t.Fatalf("expected first screen feed items within 2s; texts=%v", tt.Texts())
	}
	if firstScreenElapsed > 2*time.Second {
		t.Fatalf("NFR-MOB-PERF-001 violation: first screen took %s (>2s)", firstScreenElapsed)
	}

	// Verify responsive layout with zero overflow across 360x800, 412x915, 800x1280.
	assertNoHorizontalOverflow(t, tt, 412)
	saveOptionalShot(t, tt, "home-feed-412x915")

	tt.SetSize(360, 800)
	tt.Frame()
	assertNoHorizontalOverflow(t, tt, 360)
	saveOptionalShot(t, tt, "home-feed-360x800")

	tt.SetSize(800, 1280)
	tt.Frame()
	assertNoHorizontalOverflow(t, tt, 800)
	saveOptionalShot(t, tt, "home-feed-800x1280")

	tt.SetSize(412, 915)
	tt.Frame()

	// Verify clickable http(s) link opens via Host.OpenExternal.
	if err := tt.Click("打开链接 example.com/item/0"); err != nil {
		t.Fatalf("click external link: %v", err)
	}
	host.mu.Lock()
	gotURLs := append([]string(nil), host.openedURLs...)
	host.mu.Unlock()
	if len(gotURLs) != 1 || gotURLs[0] != "https://example.com/item/0" {
		t.Fatalf("expected OpenExternal called with item 0 link, got %v", gotURLs)
	}

	// Verify tapping video card invokes video player.
	if err := tt.Click("播放 缓存内容标题 #0"); err != nil {
		t.Fatalf("click video card: %v", err)
	}
	if openedVideo.ItemKey != "bilibili_item_00000" || len(openedVideo.Tracks) != 1 {
		t.Fatalf("expected video player opened for item 0, got %+v", openedVideo)
	}

	// Verify tapping image tile invokes image viewer with live photo metadata.
	if err := tt.Click("查看图片 1 / 2"); err != nil {
		t.Fatalf("click image tile: %v", err)
	}
	if len(openedImages) != 2 || openedImages[1].MotionRelPath != "images/02_live.mp4" {
		t.Fatalf("expected image viewer opened with 2 images including live photo, got %+v", openedImages)
	}

	// Verify shared read state via POST /api/v1/feed/seen when opening a subscription.
	if err := tt.Click("正在直播主播，直播中，有未读"); err != nil {
		t.Fatalf("click live unread sub: %v", err)
	}
	pumpUntil(func() bool {
		srv.mu.Lock()
		n := len(srv.seenReqs)
		srv.mu.Unlock()
		return n > 0 && tt.HasText("正在直播主播")
	})
	srv.mu.Lock()
	seenCount := len(srv.seenReqs)
	desktopTS := srv.desktopSeen["sub:sub-0"]
	srv.mu.Unlock()
	if seenCount == 0 || desktopTS == 0 {
		t.Fatalf("expected POST /api/v1/feed/seen shared with desktop, count=%d ts=%d", seenCount, desktopTS)
	}
	// Return to main timeline: unread dot is gone and order did not jump.
	settleAnim(tt)
	tt.Frame()
	if err := tt.Click("返回主页"); err != nil {
		t.Fatalf("click back to home: %v", err)
	}
	settleAnim(tt)
	tt.Frame()
	if _, stillUnread := tt.Find("正在直播主播，直播中，有未读"); stillUnread {
		t.Fatal("expected unread dot cleared after opening subscription")
	}

	// Verify site filter switches to 微博.
	if err := tt.Click("筛选 微博"); err != nil {
		t.Fatalf("click weibo filter: %v", err)
	}
	pumpUntil(func() bool { return tt.HasText("被转发的原微博正文") })
	if !tt.HasText("被转发的原微博正文") {
		t.Fatalf("expected weibo filtered post with origin quote, texts=%v", tt.Texts())
	}

	// Verify per-device position saved via PUT /api/v1/feed/position.
	pumpUntil(func() bool {
		srv.mu.Lock()
		n := len(srv.putPosReqs)
		srv.mu.Unlock()
		return n > 0
	})
	srv.mu.Lock()
	putCount := len(srv.putPosReqs)
	srv.mu.Unlock()
	if putCount == 0 {
		t.Fatal("expected per-device reading position saved via PUT /api/v1/feed/position")
	}

	// Verify OnDisconnected clears all in-memory data (NFR-MOB-DATA-001).
	p.OnDisconnected()
	p.mu.Lock()
	remFeeds := len(p.feeds)
	remSubs := len(p.subs)
	p.mu.Unlock()
	if remFeeds != 0 || remSubs != 0 || p.loader.Len() != 0 {
		t.Fatalf("expected all in-memory feed & image data cleared on disconnect, got feeds=%d subs=%d imgs=%d", remFeeds, remSubs, p.loader.Len())
	}
}

func TestHomeRestoresPerDevicePositionDeepIn5000Feed(t *testing.T) {
	srv, host, cleanup := newSyntheticFeedServer(t, 5000)
	defer cleanup()

	// Seed a per-device saved position at item #1200 (deep in the 5000-item feed).
	target := srv.items[1200]
	srv.mu.Lock()
	srv.positions["all"] = companionapi.HomePosition{
		Site:  "all",
		Key:   target.FeedKey,
		PubTs: target.PubTs,
	}
	srv.mu.Unlock()

	p := New()
	p.nowFn = func() time.Time { return time.Date(2026, 11, 26, 12, 5, 0, 0, time.UTC) }

	notify := make(chan struct{}, 64)
	host.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	start := time.Now()
	p.OnConnected(host)
	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
	}, 412, 915)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("缓存内容标题 #1200") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !tt.HasText("缓存内容标题 #1200") {
		t.Fatalf("expected restored saved position item #1200; texts=%v", tt.Texts())
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("restoring position in 5000-item feed took %s (>2s)", elapsed)
	}
	p.OnDisconnected()
}

func TestHomeCrossSiteSwitchRestoresLiveUnreadOrder(t *testing.T) {
	srv, host, cleanup := newSyntheticFeedServer(t, 40)
	defer cleanup()

	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC).Unix()
	srv.mu.Lock()
	srv.subsBySite = map[string][]companionapi.FeedSubscriptionRow{
		"all": {
			{SubID: "sub-wb-live", Name: "直播微博博主", Live: true, Unread: true, LatestPubTs: now},
			{SubID: "sub-bili-read", Name: "已读B站UP", Live: false, Unread: false, LatestPubTs: now - 300},
		},
		"bilibili": {
			{SubID: "sub-bili-read", Name: "已读B站UP", Live: false, Unread: false, LatestPubTs: now - 300},
		},
	}
	srv.mu.Unlock()

	p := New()
	p.nowFn = func() time.Time { return time.Date(2026, 11, 26, 12, 5, 0, 0, time.UTC) }
	notify := make(chan struct{}, 32)
	host.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	p.OnConnected(host)
	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
	}, 412, 915)
	pumpUntil := func(cond func() bool) {
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			tt.Frame()
			if cond() {
				return
			}
			select {
			case <-notify:
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	pumpUntil(func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.subs) == 2 && p.subs[0].SubID == "sub-wb-live"
	})

	// Switch to B站 (only sub-bili-read).
	testutil.NoError(t, tt.Click("筛选 B 站"))
	pumpUntil(func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.subsSiteLoaded == "bilibili" && len(p.subs) == 1 && p.subs[0].SubID == "sub-bili-read"
	})

	// Switch back to 全部 -> live Weibo sub MUST be back at index 0 ahead of read B站 sub!
	testutil.NoError(t, tt.Click("筛选 全部"))
	pumpUntil(func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.subsSiteLoaded == "all" && len(p.subs) == 2
	})
	p.mu.Lock()
	gotSubs := append([]companionapi.FeedSubscriptionRow(nil), p.subs...)
	p.mu.Unlock()
	if len(gotSubs) != 2 || gotSubs[0].SubID != "sub-wb-live" || gotSubs[1].SubID != "sub-bili-read" {
		t.Fatalf("expected live sub first after switching back to 全部, got %+v", gotSubs)
	}
	p.OnDisconnected()
}

func TestHomeXThreadDisplayDedupCollapseExpandAnd360dpNoOverflow(t *testing.T) {
	srv, host, cleanup := newSyntheticFeedServer(t, 0)
	defer cleanup()

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC).Unix()

	// Build a real-form 3-part X thread (concatenated Text + 1-based MediaIndexes + FromOrigin quote).
	thread3 := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000050001",
		ItemKey:        "x:dynamic:1900000000000050001",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "引用帖子",
		AuthorUID:      "u-x-1",
		AuthorName:     "移动串作者",
		AuthorUniqueID: "mobile_x_author",
		SubID:          "sub-x",
		SubName:        "移动X订阅",
		Title:          "移动三段首帖文案",
		Text:           "移动三段首帖文案\n\n移动三段第二条文案\n\n移动三段第三条收尾",
		PubTs:          now - 120,
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 800, Height: 600},
			{Index: 2, Kind: "image", FromOrigin: true, Image: "images/02_orig.jpg", Width: 800, Height: 600},
			{Index: 3, Kind: "video", Video: "images/03.mp4", Cover: "images/03.jpg", Duration: 24, Width: 1280, Height: 720},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:       "x",
			ID:         "1900000000000050099",
			AuthorName: "原帖作者",
			Text:       "引用框原帖内容",
		},
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000050001", PubTs: now - 120, Text: "移动三段首帖文案", MediaIndexes: []int{1, 2}},
			{ID: "1900000000000050002", PubTs: now - 90, Text: "移动三段第二条文案", MediaIndexes: []int{3}},
			{ID: "1900000000000050003", PubTs: now - 60, Text: "移动三段第三条收尾"},
		},
	}

	// Build a 6-part long X thread to verify default collapse to 3 and inline expand/collapse.
	var t6Parts []companionapi.ThreadPartDTO
	var t6Texts []string
	for i := 1; i <= 6; i++ {
		txt := fmt.Sprintf("移动长串第%d段", i)
		t6Texts = append(t6Texts, txt)
		t6Parts = append(t6Parts, companionapi.ThreadPartDTO{
			ID:    fmt.Sprintf("190000000000005010%d", i),
			PubTs: now - int64(300-i*10),
			Text:  txt,
		})
	}
	thread6 := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000050101",
		ItemKey:        "x:dynamic:1900000000000050101",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "帖子",
		AuthorUID:      "u-x-1",
		AuthorName:     "移动串作者",
		AuthorUniqueID: "mobile_x_author",
		Title:          "移动长串第1段",
		Text:           strings.Join(t6Texts, "\n\n"),
		PubTs:          now - 240,
		Thread:         t6Parts,
	}

	// Verify resolver deduplication and single-video focal assignment directly.
	parts3, focal3, origImgs3, ok3 := resolveMobileFeedThread(thread3)
	if !ok3 || len(parts3) != 3 || focal3 != 0 {
		t.Fatalf("resolveMobileFeedThread(3-part) = (len=%d, focal=%d, ok=%v), want (3, 0, true)", len(parts3), focal3, ok3)
	}
	if len(parts3[0].Images) != 1 || parts3[0].Images[0].RelPath != "images/01.jpg" {
		t.Fatalf("focal images = %+v, want [images/01.jpg] (FromOrigin excluded)", parts3[0].Images)
	}
	if len(origImgs3) != 1 || origImgs3[0].RelPath != "images/02_orig.jpg" {
		t.Fatalf("origin images = %+v, want [images/02_orig.jpg]", origImgs3)
	}
	if len(parts3[1].Videos) != 1 || parts3[1].Videos[0].Req.Tracks[0].RelPath != "images/03.mp4" {
		t.Fatalf("reply 2 videos = %+v, want [images/03.mp4]", parts3[1].Videos)
	}

	srv.mu.Lock()
	srv.items = []companionapi.FeedItem{thread3}
	srv.subs = nil
	srv.mu.Unlock()

	p := New()
	p.nowFn = func() time.Time { return time.Unix(now, 0).UTC() }
	var openedImages []mediaview.ImageItem
	var openedVideo mediaview.VideoRequest
	p.openImageFn = func(_ pagekit.Host, items []mediaview.ImageItem, _ int) { openedImages = items }
	p.openVideoFn = func(_ pagekit.Host, req mediaview.VideoRequest) { openedVideo = req }

	notify := make(chan struct{}, 32)
	host.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	p.OnConnected(host)
	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
	}, 360, 1000)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("移动三段第三条收尾") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Verify ZERO duplicate text rendering across all 3 segments.
	texts := tt.Texts()
	for _, seg := range []string{"移动三段首帖文案", "移动三段第二条文案", "移动三段第三条收尾", "引用框原帖内容"} {
		count := 0
		for _, s := range texts {
			if strings.Contains(s, seg) {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("mobile home rendered %q %d times (want 1); texts=%v", seg, count, texts)
		}
	}
	if _, ok := tt.Find("X串连线 1"); !ok {
		t.Fatal("mobile home missing vertical connector line 1")
	}
	if _, ok := tt.Find("X串连线 2"); !ok {
		t.Fatal("mobile home missing vertical connector line 2")
	}
	if _, ok := tt.Find("X串连线 3"); ok {
		t.Fatal("mobile home must NOT draw vertical connector line under final tweet")
	}

	// Tapping focal image opens only focal image; tapping reply 2 video opens reply 2 video.
	if err := tt.Click("查看图片 1 / 1"); err != nil {
		t.Fatalf("click focal thread image: %v", err)
	}
	if len(openedImages) != 1 || openedImages[0].RelPath != "images/01.jpg" {
		t.Fatalf("expected focal image opened, got %+v", openedImages)
	}
	if err := tt.Click("播放 X 视频"); err != nil {
		t.Fatalf("click reply 2 thread video: %v", err)
	}
	if len(openedVideo.Tracks) != 1 || openedVideo.Tracks[0].RelPath != "images/03.mp4" {
		t.Fatalf("expected reply 2 video opened, got %+v", openedVideo)
	}

	// Zero horizontal overflow at 360, 412, 800.
	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1000)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}

	// Switch feed to 6-part long thread and verify collapse/expand + zero overflow at 360dp.
	p.mu.Lock()
	p.feedForLocked("all").items = []companionapi.FeedItem{thread6}
	p.mu.Unlock()
	tt.SetSize(360, 1200)
	tt.Frame()
	if !tt.HasText("移动长串第1段") || !tt.HasText("移动长串第3段") || !tt.HasText("展开其余 3 条自回复") {
		t.Fatalf("collapsed mobile 6-part thread missing preview or expand toggle; texts=%v", tt.Texts())
	}
	if tt.HasText("移动长串第4段") {
		t.Fatal("collapsed mobile 6-part thread should hide segment 4 initially")
	}
	if err := tt.Click("展开自回复串 " + thread6.FeedKey); err != nil {
		t.Fatalf("click mobile thread expand: %v", err)
	}
	tt.Frame()
	if !tt.HasText("移动长串第6段") || !tt.HasText("收起自回复串") {
		t.Fatalf("expanded mobile 6-part thread missing segment 6 or collapse toggle; texts=%v", tt.Texts())
	}
	assertNoHorizontalOverflow(t, tt, 360)
	if err := tt.Click("收起自回复串 " + thread6.FeedKey); err != nil {
		t.Fatalf("click mobile thread collapse: %v", err)
	}
	tt.Frame()
	if tt.HasText("移动长串第4段") {
		t.Fatal("collapsed mobile 6-part thread still shows segment 4")
	}

	// Regression: quote-only origin media (all NotePages have FromOrigin=true + mirrored Images)
	// must NOT duplicate origin images, and X GIF with MotionRelPath must show "GIF" instead of "实况".
	quoteOnlyOrigin := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000050201",
		ItemKey:        "x:dynamic:1900000000000050201",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "引用帖子",
		AuthorUID:      "u-x-1",
		AuthorName:     "移动串作者",
		AuthorUniqueID: "mobile_x_author",
		Title:          "仅引用媒体串首帖",
		Text:           "仅引用媒体串首帖",
		PubTs:          now - 50,
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", FromOrigin: true, Image: "images/01.png", Width: 320, Height: 200},
			{Index: 2, Kind: "video", GIF: true, FromOrigin: true, Image: "images/02.png", Video: "images/02.mp4", Width: 270, Height: 360, Duration: 3},
		},
		Images: []companionapi.FeedImage{
			{Path: "images/01.png", FromOrigin: true, Width: 320, Height: 200},
			{Path: "images/02.png", Motion: "images/02.mp4", GIF: true, FromOrigin: true, Width: 270, Height: 360},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:       "x",
			ID:         "1900000000000050299",
			AuthorName: "原帖开发者",
			Text:       "原帖含静图和动图",
		},
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000050202", PubTs: now - 30, Text: "外层无图仅文字自回复"},
		},
	}
	qParts, qFocal, qOrigImgs, qOK := resolveMobileFeedThread(quoteOnlyOrigin)
	if !qOK || len(qParts) != 2 || qFocal != 0 {
		t.Fatalf("resolveMobileFeedThread(quote-only origin) = (len=%d, focal=%d, ok=%v), want (2, 0, true)", len(qParts), qFocal, qOK)
	}
	if len(qParts[0].Images) != 0 || len(qParts[0].Videos) != 0 || len(qParts[1].Images) != 0 {
		t.Fatalf("quote-only origin outer parts must stay media-free, got parts=%+v", qParts)
	}
	if len(qOrigImgs) != 2 || qOrigImgs[0].RelPath != "images/01.png" || qOrigImgs[1].RelPath != "images/02.png" || !qOrigImgs[1].GIF || qOrigImgs[1].MotionRelPath != "images/02.mp4" {
		t.Fatalf("quote-only origin images must not duplicate and must keep GIF+MotionRelPath, got %+v", qOrigImgs)
	}

	p.mu.Lock()
	p.feedForLocked("all").items = []companionapi.FeedItem{quoteOnlyOrigin}
	p.mu.Unlock()
	tt.SetSize(360, 1000)
	tt.Frame()
	if _, ok := tt.Find("查看图片 1 / 2"); !ok {
		t.Fatalf("expected 2 origin image tiles (1 / 2); access=%v", tt.Texts())
	}
	if _, ok := tt.Find("查看图片 2 / 2"); !ok {
		t.Fatalf("expected 2 origin image tiles (2 / 2); access=%v", tt.Texts())
	}
	if _, ok := tt.Find("查看图片 3 / 4"); ok {
		t.Fatal("origin images were duplicated (found 3 / 4)")
	}
	if !tt.HasText("GIF") {
		t.Fatalf("expected X GIF tile to render 'GIF' badge; texts=%v", tt.Texts())
	}
	if tt.HasText("实况") {
		t.Fatalf("X GIF tile with MotionRelPath must NOT render '实况' badge; texts=%v", tt.Texts())
	}
	assertNoHorizontalOverflow(t, tt, 360)
	p.OnDisconnected()
}

func TestHomeXReplyHintThreadPartOriginAndNestedQuoteDepthCap(t *testing.T) {
	srv, host, cleanup := newSyntheticFeedServer(t, 0)
	defer cleanup()

	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC).Unix()

	// 1. Standalone X reply with @handle + 2-level nested quote (depth 3 must be suppressed).
	replyWithHandle := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000091001",
		ItemKey:        "x:dynamic:1900000000000091001",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "引用帖子",
		AuthorUID:      "u-x-91",
		AuthorName:     "移动回复作者",
		AuthorUniqueID: "mobile_replier",
		Title:          "移动回复正文主句",
		Text:           "移动回复正文主句",
		PubTs:          now - 60,
		InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000090001", UserID: "u-target", ScreenName: "target_dev"},
		Origin: &companionapi.ItemOriginDTO{
			Site:           "x",
			ID:             "1900000000000091002",
			AuthorName:     "外层引用作者",
			AuthorUniqueID: "outer_q",
			Text:           "外层被引用正文",
			InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000090002", ScreenName: "origin_parent"},
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000091003",
				AuthorName:     "内层原帖作者",
				AuthorUniqueID: "inner_q",
				Text:           "内层嵌套被引用正文",
				Origin: &companionapi.ItemOriginDTO{
					Site:       "x",
					ID:         "1900000000000091004",
					AuthorName: "超深层作者",
					Text:       "第三层嵌套不应展示",
				},
			},
		},
	}

	// 2. Reply without screenName -> fallback "回复一条帖子".
	replyNoHandle := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000091010",
		ItemKey:        "x:dynamic:1900000000000091010",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "帖子",
		AuthorUID:      "u-x-91",
		AuthorName:     "移动回复作者",
		AuthorUniqueID: "mobile_replier",
		Title:          "无句柄回复正文",
		Text:           "无句柄回复正文",
		PubTs:          now - 120,
		InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000090010"},
	}

	// 3. Self-reply thread: internal self-reply InReplyTo suppressed, continuation embeds its own Origin.
	threadWithPartOrigin := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000091020",
		ItemKey:        "x:dynamic:1900000000000091020",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "帖子",
		AuthorUID:      "u-x-91",
		AuthorName:     "移动回复作者",
		AuthorUniqueID: "mobile_replier",
		Title:          "移动线程节点一",
		Text:           "移动线程节点一\n\n移动线程节点二",
		PubTs:          now - 180,
		InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000091020", ScreenName: "mobile_replier"},
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000091020", PubTs: now - 180, Text: "移动线程节点一"},
			{
				ID:    "1900000000000091021",
				PubTs: now - 170,
				Text:  "移动线程节点二",
				Origin: &companionapi.ItemOriginDTO{
					Site:           "x",
					ID:             "1900000000000091099",
					AuthorName:     "节点内被引作者",
					AuthorUniqueID: "part_quoted",
					Text:           "线程续帖内嵌引用正文",
				},
			},
		},
	}

	srv.mu.Lock()
	srv.items = []companionapi.FeedItem{replyWithHandle, replyNoHandle, threadWithPartOrigin}
	srv.subs = nil
	srv.mu.Unlock()

	p := New()
	p.nowFn = func() time.Time { return time.Unix(now, 0).UTC() }
	notify := make(chan struct{}, 32)
	host.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	p.OnConnected(host)
	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
	}, 412, 1600)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("线程续帖内嵌引用正文") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}

	for _, want := range []string{
		"回复 @target_dev",
		"回复 @origin_parent",
		"外层被引用正文",
		"内层嵌套被引用正文",
		"回复一条帖子",
		"线程续帖内嵌引用正文",
	} {
		if !tt.HasText(want) {
			t.Fatalf("mobile home missing %q; texts=%v", want, tt.Texts())
		}
	}
	saveOptionalShot(t, tt, "home-nested-412x1600")
	if tt.HasText("第三层嵌套不应展示") {
		t.Fatalf("mobile home rendered depth-3 nested origin; texts=%v", tt.Texts())
	}
	if tt.HasText("回复 @mobile_replier") {
		t.Fatalf("mobile home must suppress internal self-reply InReplyTo hint; texts=%v", tt.Texts())
	}

	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1600)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}
	p.OnDisconnected()
}

func assertRectInside(t *testing.T, childLabel string, child, parent ui.Rect) {
	t.Helper()
	if child.W <= 0 || child.H <= 0 || parent.W <= 0 || parent.H <= 0 {
		t.Fatalf("%s bounds empty: child=%+v parent=%+v", childLabel, child, parent)
	}
	const eps = float32(1.5)
	if child.X < parent.X-eps || child.Y < parent.Y-eps ||
		child.X+child.W > parent.X+parent.W+eps ||
		child.Y+child.H > parent.Y+parent.H+eps {
		t.Fatalf("%s rect %+v is NOT contained inside parent rect %+v", childLabel, child, parent)
	}
}

func TestHomeNestedOriginMediaAttributionAndFallback(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC).Unix()

	// 1. Issue #422 exact repro (non-thread): RT -> Quote (text only) -> Nested Quote (photo + GIF,
	// with mirrored Images and NotePage GIF VideoRelPath that must NOT create a duplicate video card).
	rtNestedImg := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000422001",
		ItemKey:        "x:dynamic:1900000000000422001",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "转发帖子",
		AuthorUID:      "u-rt-outer",
		AuthorName:     "转发者",
		AuthorUniqueID: "rt_outer",
		Text:           "RT @mid_quote: 中间引用评语",
		PubTs:          now - 60,
		VideoRelPath:   "images/02.mp4", // mirrored from GIF NotePage; must be ignored by standalone check
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/01.png", Width: 600, Height: 900},
			{Index: 2, Kind: "video", GIF: true, FromOrigin: true, FromNestedOrigin: true, Image: "images/02.png", Video: "images/02.mp4", Width: 400, Height: 400, Duration: 3},
		},
		Images: []companionapi.FeedImage{
			{Path: "images/01.png", FromOrigin: true, FromNestedOrigin: true, Width: 600, Height: 900},
			{Path: "images/02.png", Motion: "images/02.mp4", GIF: true, FromOrigin: true, FromNestedOrigin: true, Width: 400, Height: 400},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:           "x",
			ID:             "1900000000000422002",
			AuthorName:     "中间引用作者",
			AuthorUniqueID: "mid_quote",
			Text:           "中间引用评语",
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000422003",
				AuthorName:     "最内层画师",
				AuthorUniqueID: "inner_artist",
				Card: &companionapi.ItemRichCardDTO{
					Kind:  "link",
					Label: "链接卡片",
					Title: "内层附带卡片",
					URL:   "https://example.com/nested-card",
				},
				Origin: &companionapi.ItemOriginDTO{
					Site:       "x",
					ID:         "1900000000000422004",
					AuthorName: "超深层作者",
					Text:       "第三层嵌套不应渲染",
				},
			},
		},
	}

	outerM, origM, nestedM, _, hasOuterVid := splitFeedMediaByOrigin(rtNestedImg)
	if len(outerM.Images) != 0 || len(outerM.Videos) != 0 || hasOuterVid {
		t.Fatalf("outer media must be empty, got imgs=%+v vids=%+v hasOuterVid=%v", outerM.Images, outerM.Videos, hasOuterVid)
	}
	if len(origM.Images) != 0 || len(origM.Videos) != 0 {
		t.Fatalf("middle origin media must be empty, got %+v", origM)
	}
	if len(nestedM.Images) != 2 || len(nestedM.Videos) != 0 ||
		nestedM.Images[0].RelPath != "images/01.png" ||
		nestedM.Images[1].RelPath != "images/02.png" || !nestedM.Images[1].GIF || nestedM.Images[1].MotionRelPath != "images/02.mp4" {
		t.Fatalf("nested media mismatch: %+v", nestedM)
	}

	// 2. Standalone nested video via VideoFromNestedOrigin (non-NotePage).
	rtNestedVid := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000422011",
		ItemKey:        "x:dynamic:1900000000000422011",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "转发帖子",
		AuthorUID:      "u-rt-outer",
		AuthorName:     "转发者",
		AuthorUniqueID: "rt_outer",
		Text:           "RT @mid_quote: 视频引用",
		PubTs:          now - 50,
		CoverRelPath:   "cover.png",
		VideoRelPath:   "video.mp4",
		Duration:       42,
		QualitySummary: "1080P",
		Origin: &companionapi.ItemOriginDTO{
			Site:                  "x",
			ID:                    "1900000000000422012",
			AuthorName:            "中间引用作者",
			AuthorUniqueID:        "mid_quote",
			Text:                  "视频引用",
			VideoFromOrigin:       true,
			VideoFromNestedOrigin: true,
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000422013",
				AuthorName:     "最内层视频作者",
				AuthorUniqueID: "inner_vid",
				Title:          "内层嵌套短视频",
				Text:           "内层嵌套短视频正文",
			},
		},
	}
	vOuter, vOrig, vNested, _, vHasOuter := splitFeedMediaByOrigin(rtNestedVid)
	if vHasOuter || len(vOuter.Videos) != 0 || len(vOrig.Videos) != 0 || len(vNested.Videos) != 1 || vNested.Videos[0].Req.Tracks[0].RelPath != "video.mp4" {
		t.Fatalf("standalone nested video split wrong: outer=%+v hasOuter=%v orig=%+v nested=%+v", vOuter, vHasOuter, vOrig, vNested)
	}

	// 3. Both-layer media (middle has 1 photo, nested has 2 photos).
	bothLayers := companionapi.FeedItem{
		FeedKey:    "x:dynamic:1900000000000422021",
		ItemKey:    "x:dynamic:1900000000000422021",
		Site:       "x",
		Kind:       "dynamic",
		AuthorUID:  "u-rt-outer",
		AuthorName: "转发者",
		Text:       "双层附图",
		PubTs:      now - 40,
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: false, Image: "images/01_mid.png", Width: 400, Height: 300},
			{Index: 2, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/02_inner.png", Width: 400, Height: 300},
			{Index: 3, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/03_inner.png", Width: 400, Height: 300},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:       "x",
			ID:         "1900000000000422022",
			AuthorName: "中间层",
			Text:       "中间层配图",
			Origin: &companionapi.ItemOriginDTO{
				Site:       "x",
				ID:         "1900000000000422023",
				AuthorName: "最内层",
				Text:       "最内层配图",
			},
		},
	}
	bOuter, bOrig, bNested, _, _ := splitFeedMediaByOrigin(bothLayers)
	if len(bOuter.Images) != 0 || len(bOrig.Images) != 1 || bOrig.Images[0].RelPath != "images/01_mid.png" ||
		len(bNested.Images) != 2 || bNested.Images[0].RelPath != "images/02_inner.png" || bNested.Images[1].RelPath != "images/03_inner.png" {
		t.Fatalf("both-layer split wrong: outer=%+v orig=%+v nested=%+v", bOuter.Images, bOrig.Images, bNested.Images)
	}

	// 4. Non-drop fallbacks when nested or middle origin is missing/unavailable.
	fbNestedUnavail := rtNestedImg
	fbNestedUnavail.Origin = &companionapi.ItemOriginDTO{
		Site:       "x",
		ID:         "1900000000000422032",
		AuthorName: "中间层",
		Text:       "内层不可见时回退到中间层",
		Origin: &companionapi.ItemOriginDTO{
			Site:        "x",
			Unavailable: true,
		},
	}
	fOuter, fOrig, fNested, _, _ := splitFeedMediaByOrigin(fbNestedUnavail)
	if len(fOuter.Images) != 0 || len(fOrig.Images) != 2 || len(fNested.Images) != 0 {
		t.Fatalf("unavailable nested origin must fallback to middle origin, got outer=%d orig=%d nested=%d", len(fOuter.Images), len(fOrig.Images), len(fNested.Images))
	}
	fbAllMissing := rtNestedVid
	fbAllMissing.Origin = &companionapi.ItemOriginDTO{
		Site:                  "x",
		Unavailable:           true,
		VideoFromOrigin:       true,
		VideoFromNestedOrigin: true,
	}
	_, _, _, fbVidReq, fbHasOuter := splitFeedMediaByOrigin(fbAllMissing)
	if !fbHasOuter || len(fbVidReq.Tracks) != 1 || fbVidReq.Tracks[0].RelPath != "video.mp4" {
		t.Fatalf("unavailable outer origin must fallback standalone video to outer, got hasOuter=%v req=%+v", fbHasOuter, fbVidReq)
	}

	// 5. Thread post with focal RT/quote + nested-origin media.
	threadNested := companionapi.FeedItem{
		FeedKey:        "x:dynamic:1900000000000422041",
		ItemKey:        "x:dynamic:1900000000000422041",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "引用帖子",
		AuthorUID:      "u-thread-422",
		AuthorName:     "串作者",
		AuthorUniqueID: "thread_422",
		Text:           "串首帖\n\n串续帖",
		PubTs:          now - 30,
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", Image: "images/01_outer.png", Width: 400, Height: 300},
			{Index: 2, Kind: "image", FromOrigin: true, Image: "images/02_mid.png", Width: 400, Height: 300},
			{Index: 3, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/03_inner.png", Width: 400, Height: 300},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:       "x",
			ID:         "1900000000000422042",
			AuthorName: "串外层引用",
			Text:       "串外层引用正文",
			Origin: &companionapi.ItemOriginDTO{
				Site:       "x",
				ID:         "1900000000000422043",
				AuthorName: "串内层引用",
				Text:       "串内层引用正文",
			},
		},
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000422041", PubTs: now - 30, Text: "串首帖", MediaIndexes: []int{1}},
			{ID: "1900000000000422049", PubTs: now - 20, Text: "串续帖"},
		},
	}
	tParts, tFocal, tOrig, tNested, tOK := resolveMobileFeedThreadMedia(threadNested)
	if !tOK || len(tParts) != 2 || tFocal != 0 ||
		len(tParts[0].Images) != 1 || tParts[0].Images[0].RelPath != "images/01_outer.png" ||
		len(tOrig.Images) != 1 || tOrig.Images[0].RelPath != "images/02_mid.png" ||
		len(tNested.Images) != 1 || tNested.Images[0].RelPath != "images/03_inner.png" {
		t.Fatalf("thread nested split mismatch: ok=%v focal=%d p0=%+v orig=%+v nested=%+v", tOK, tFocal, tParts, tOrig, tNested)
	}

	// 6. Widget render & geometric containment + click checks across 360 / 412 / 800dp.
	srv, host, cleanup := newSyntheticFeedServer(t, 0)
	defer cleanup()
	srv.mu.Lock()
	srv.items = []companionapi.FeedItem{rtNestedImg, rtNestedVid, threadNested}
	srv.subs = nil
	srv.mu.Unlock()

	p := New()
	p.nowFn = func() time.Time { return time.Unix(now, 0).UTC() }
	var openedImgs []mediaview.ImageItem
	openedImgIdx := -1
	p.openImageFn = func(_ pagekit.Host, items []mediaview.ImageItem, idx int) {
		openedImgs = append([]mediaview.ImageItem(nil), items...)
		openedImgIdx = idx
	}
	var openedVid mediaview.VideoRequest
	p.openVideoFn = func(_ pagekit.Host, req mediaview.VideoRequest) {
		openedVid = req
	}
	notify := make(chan struct{}, 32)
	host.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	p.OnConnected(host)
	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
	}, 412, 2400)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("串内层引用正文") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}

	if tt.HasText("第三层嵌套不应渲染") {
		t.Fatalf("home rendered depth-3 nested origin; texts=%v", tt.Texts())
	}
	if !tt.HasText("内层附带卡片") {
		t.Fatalf("home missing nested rich card; texts=%v", tt.Texts())
	}
	if !tt.HasText("GIF") || tt.HasText("实况") {
		t.Fatalf("home nested GIF badge mismatch (want GIF, no 实况); texts=%v", tt.Texts())
	}

	nestedImgBox, ok := tt.Find("内层引用卡片 1900000000000422003")
	if !ok {
		t.Fatalf("missing nested image origin box; texts=%v", tt.Texts())
	}
	tile1, ok := tt.Find("查看图片 1 / 2")
	if !ok {
		t.Fatalf("missing nested image tile 1 / 2")
	}
	tile2, ok := tt.Find("查看图片 2 / 2")
	if !ok {
		t.Fatalf("missing nested image tile 2 / 2")
	}
	assertRectInside(t, "查看图片 1 / 2", tile1, nestedImgBox)
	assertRectInside(t, "查看图片 2 / 2", tile2, nestedImgBox)

	if err := tt.Click("查看图片 2 / 2"); err != nil {
		t.Fatalf("click nested GIF tile failed: %v", err)
	}
	if len(openedImgs) != 2 || openedImgIdx != 1 || openedImgs[0].RelPath != "images/01.png" || openedImgs[1].RelPath != "images/02.png" || !openedImgs[1].GIF {
		t.Fatalf("nested image viewer opened (%+v, idx=%d), want 2 nested images at idx 1", openedImgs, openedImgIdx)
	}

	nestedVidBox, ok := tt.Find("内层引用卡片 1900000000000422013")
	if !ok {
		t.Fatalf("missing nested video origin box")
	}
	vidBtn, ok := tt.Find("播放 内层嵌套短视频")
	if !ok {
		t.Fatalf("missing nested video play button; texts=%v", tt.Texts())
	}
	assertRectInside(t, "播放 内层嵌套短视频", vidBtn, nestedVidBox)
	if err := tt.Click("播放 内层嵌套短视频"); err != nil {
		t.Fatalf("click nested video failed: %v", err)
	}
	if len(openedVid.Tracks) != 1 || openedVid.Tracks[0].RelPath != "video.mp4" {
		t.Fatalf("nested video player opened %+v, want video.mp4", openedVid)
	}

	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 2400)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}
	p.OnDisconnected()
}

func TestHomeSubFeedResetMidFrameDoesNotPanicLayoutList(t *testing.T) {
	_, host, cleanup := newSyntheticFeedServer(t, 12)
	defer cleanup()

	p := New()
	notify := make(chan struct{}, 16)
	host.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	triggerPostListReset := false
	view := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
		if triggerPostListReset {
			// Reproduce resetting subFeed (e.g. openSubscription / OnDisconnected)
			// after renderSubRoute built ui.List and before layoutList runs.
			triggerPostListReset = false
			p.OnDisconnected()
		}
	}

	p.OnConnected(host)
	p.openSubscription(host, "sub-0", "订阅 0", "", 0)
	tt := newMobileTester(view, 412, 915)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("订阅 0") && tt.HasText("缓存内容标题 #0") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !tt.HasText("缓存内容标题 #0") {
		t.Fatalf("expected subFeed items loaded; texts=%v", tt.Texts())
	}

	p.mu.Lock()
	prevSubFeed := p.subFeed
	p.mu.Unlock()

	triggerPostListReset = true
	tt.Frame()

	p.mu.Lock()
	afterSubFeed := p.subFeed
	p.mu.Unlock()
	if afterSubFeed == nil || afterSubFeed == prevSubFeed {
		t.Fatalf("expected OnDisconnected to replace subFeed with a fresh pointer")
	}
}
