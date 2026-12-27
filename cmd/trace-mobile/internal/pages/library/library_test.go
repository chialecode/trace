package library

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
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

type libTestHost struct {
	mu         sync.Mutex
	client     *companionclient.Client
	proxy      *companionclient.MediaProxy
	imgCache   *companionclient.MemoryImageCache
	router     *ui.Router
	connState  pagekit.ConnState
	connSet    bool
	onUpdate   func()
	postUpdate func(func())
	openedURLs []string
	samplePNG  []byte
}

func (h *libTestHost) ConnState() pagekit.ConnState {
	h.mu.Lock()
	set, st := h.connSet, h.connState
	h.mu.Unlock()
	if set {
		return st
	}
	return pagekit.ConnConnected
}
func (h *libTestHost) Desktop() pagekit.DesktopSnapshot {
	return pagekit.DesktopSnapshot{ComputerName: "Studio-PC"}
}
func (h *libTestHost) Client() *companionclient.Client                   { return h.client }
func (h *libTestHost) MediaProxy() *companionclient.MediaProxy           { return h.proxy }
func (h *libTestHost) ImageCache() *companionclient.MemoryImageCache     { return h.imgCache }
func (h *libTestHost) Window() *mygo.Window                              { return nil }
func (h *libTestHost) Router() *ui.Router                                { return h.router }
func (h *libTestHost) PushRoute(path string)                             { h.router.Push(path) }
func (h *libTestHost) Back()                                             { h.router.Back() }
func (h *libTestHost) PushWindow(string, func(*ui.Context)) *mygo.Window { return nil }
func (h *libTestHost) SetTasksBadge(int)                                 {}
func (h *libTestHost) SelectTab(pagekit.TabID)                           {}
func (h *libTestHost) OpenExternal(rawURL string) error {
	h.mu.Lock()
	h.openedURLs = append(h.openedURLs, rawURL)
	h.mu.Unlock()
	return nil
}
func (h *libTestHost) RefreshStatus() {}
func (h *libTestHost) Unpair()        {}

func (h *libTestHost) Update(fn func()) {
	h.mu.Lock()
	post := h.postUpdate
	cb := h.onUpdate
	h.mu.Unlock()
	if post != nil {
		post(fn)
		return
	}
	if fn != nil {
		fn()
	}
	if cb != nil {
		cb()
	}
}

func (h *libTestHost) FetchImage(_ context.Context, _ string) ([]byte, error) {
	return h.samplePNG, nil
}

type syntheticLibServer struct {
	mu            sync.Mutex
	items         []companionapi.LibraryItemSummary
	details       map[string]companionapi.LibraryItemDetail
	authors       []companionapi.LibraryAuthorSummary
	authorsBySite map[string][]companionapi.LibraryAuthorSummary
	queries       []url.Values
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

// UI tests in this package run serially because pages/library uses MyGo v0.10.0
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

func newSyntheticLibServer(t *testing.T, count int) (*syntheticLibServer, *libTestHost, func()) {
	t.Helper()
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC).Unix()
	sites := []string{"bilibili", "douyin", "weibo", "x"}
	kinds := []string{"video", "dynamic", "live", "dynamic"}

	items := make([]companionapi.LibraryItemSummary, count)
	details := make(map[string]companionapi.LibraryItemDetail, 16)
	for i := 0; i < count; i++ {
		site := sites[i%len(sites)]
		kind := kinds[i%len(kinds)]
		key := fmt.Sprintf("%s_lib_%05d", site, i)
		sum := companionapi.LibraryItemSummary{
			ItemKey:      key,
			Site:         site,
			Kind:         kind,
			Status:       "complete",
			Title:        fmt.Sprintf("媒体库条目 #%d", i),
			AuthorUID:    fmt.Sprintf("u-%d", i%3),
			AuthorName:   fmt.Sprintf("作者 %d", i%3),
			SubID:        fmt.Sprintf("sub-%d", i%2),
			SubName:      fmt.Sprintf("订阅 %d", i%2),
			PubTs:        now - int64(i*120),
			CoverRelPath: "cover.jpg",
			TotalBytes:   12 << 20,
		}
		switch kind {
		case "video":
			sum.Duration = 420
			sum.PrimaryRelPath = "p1.mp4"
			sum.PrimaryKind = "video"
			sum.PartCount = 2
			sum.QualitySummary = "1080P · AVC"
		case "live":
			sum.Duration = 3600
			sum.PrimaryRelPath = "seg_01.mp4"
			sum.PrimaryKind = "live"
			sum.QualitySummary = "原画 · AVC"
		default:
			sum.PrimaryRelPath = "images/01.jpg"
			sum.PrimaryKind = "image"
			sum.ImageCount = 3
		}
		items[i] = sum

		if i < 12 {
			det := companionapi.LibraryItemDetail{
				ItemKey:    key,
				ID:         key,
				Site:       site,
				Kind:       kind,
				Status:     "complete",
				Title:      sum.Title,
				Text:       fmt.Sprintf("这是 %s 的离线只读详情正文。", sum.Title),
				PubTs:      sum.PubTs,
				Duration:   sum.Duration,
				AuthorUID:  sum.AuthorUID,
				AuthorName: sum.AuthorName,
				SubID:      sum.SubID,
				SubName:    sum.SubName,
				TotalBytes: sum.TotalBytes,
			}
			if kind == "video" {
				det.Parts = []companionapi.VideoPartDTO{
					{Page: 1, Title: "上集", Duration: 200, File: "p1.mp4", QualityName: "1080P", Codecs: "AVC"},
					{Page: 2, Title: "下集", Duration: 220, File: "p2.mp4", QualityName: "1080P", Codecs: "AVC"},
				}
			} else if kind == "live" {
				det.Live = &companionapi.LiveInfoDTO{
					RoomID:      "9999",
					QualityName: "原画",
					Codec:       "AVC",
					Segments: []companionapi.LiveSegmentDTO{
						{File: "seg_01.mp4", DurationSec: 1800, Bytes: 500 << 20, Codec: "AVC", QualityName: "原画"},
						{File: "seg_02.mp4", DurationSec: 1800, Bytes: 480 << 20, Codec: "AVC", QualityName: "原画"},
					},
				}
			} else {
				det.Media = []companionapi.MediaFileDTO{
					{Role: "image", Path: "images/01.jpg", Width: 1000, Height: 1200},
					{Role: "image_nowm", Path: "images/01_nowm.jpg"},
					{Role: "image", Path: "images/02.jpg", Motion: "images/02_live.mp4"},
				}
			}
			details[key] = det
		}
	}

	s := &syntheticLibServer{
		items:   items,
		details: details,
		authors: []companionapi.LibraryAuthorSummary{
			{Kind: "subscription", SubID: "sub-0", Name: "订阅 0", ItemCount: count / 2, TotalBytes: 2 << 30},
			{Kind: "subscription", SubID: "sub-1", Name: "订阅 1", ItemCount: count / 2, TotalBytes: 1 << 30},
		},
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
	cli, err := companionclient.NewClient(rec, "tok-secret-lib", "0.1.0-dev", "stable")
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
	host := &libTestHost{
		client:    cli,
		proxy:     proxy,
		imgCache:  companionclient.NewMemoryImageCache(companionclient.DefaultImageCacheBytes),
		router:    router,
		samplePNG: makeTinyPNG(color.RGBA{R: 90, G: 150, B: 190, A: 255}),
	}
	cleanup := func() {
		_ = proxy.Close()
		cli.Close()
		srv.Close()
	}
	return s, host, cleanup
}

func (s *syntheticLibServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	switch {
	case r.URL.Path == companionapi.PathLibrary && r.Method == http.MethodGet:
		q := r.URL.Query()
		s.mu.Lock()
		s.queries = append(s.queries, q)
		s.mu.Unlock()

		limit := 40
		if l, err := strconv.Atoi(q.Get("limit")); err == nil && l > 0 {
			limit = l
		}
		offset, _ := strconv.Atoi(q.Get("offset"))
		typ := q.Get("type")
		site := q.Get("site")
		subID := q.Get("subId")

		matched := make([]companionapi.LibraryItemSummary, 0, len(s.items))
		for _, it := range s.items {
			if site != "" && site != "all" && it.Site != site {
				continue
			}
			if subID != "" && it.SubID != subID {
				continue
			}
			if typ == "video" && it.Kind != "video" {
				continue
			}
			if typ == "live" && it.Kind != "live" {
				continue
			}
			if typ == "image" && it.PrimaryKind != "image" {
				continue
			}
			matched = append(matched, it)
		}
		if offset > len(matched) {
			offset = len(matched)
		}
		end := offset + limit
		hasMore := end < len(matched)
		if end > len(matched) {
			end = len(matched)
		}
		var respAuthors []companionapi.LibraryAuthorSummary
		incAuthors := strings.ToLower(strings.TrimSpace(q.Get("includeAuthors")))
		if incAuthors == "1" || incAuthors == "true" {
			s.mu.Lock()
			if s.authorsBySite != nil {
				siteKey := site
				if siteKey == "" {
					siteKey = "all"
				}
				if list, ok := s.authorsBySite[siteKey]; ok {
					respAuthors = append([]companionapi.LibraryAuthorSummary(nil), list...)
				} else {
					respAuthors = []companionapi.LibraryAuthorSummary{}
				}
			} else {
				respAuthors = append([]companionapi.LibraryAuthorSummary(nil), s.authors...)
			}
			s.mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(companionapi.LibraryListResponse{
			Items:      matched[offset:end],
			Total:      len(matched),
			HasMore:    hasMore,
			NextOffset: end,
			Authors:    respAuthors,
		})

	case strings.HasPrefix(r.URL.Path, companionapi.PathLibraryItemsPrefix) && r.Method == http.MethodGet:
		key, _ := url.PathUnescape(strings.TrimPrefix(r.URL.Path, companionapi.PathLibraryItemsPrefix))
		det, ok := s.details[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(det)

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

func TestColumnsForWidthBreakpoints(t *testing.T) {
	t.Parallel()
	cases := []struct {
		w    float32
		want int
	}{
		{360, 2},
		{412, 2},
		{599, 2},
		{600, 3},
		{800, 3},
		{900, 3},
		{901, 4},
		{1280, 4},
	}
	for _, tc := range cases {
		if got := ColumnsForWidth(tc.w); got != tc.want {
			t.Fatalf("ColumnsForWidth(%v) = %d, want %d", tc.w, got, tc.want)
		}
	}
}

func TestLibrary5000ItemsGridFilterSheetViewerAndReadOnlyDetail(t *testing.T) {
	srv, host, cleanup := newSyntheticLibServer(t, 5000)
	defer cleanup()

	p := New()
	p.nowFn = func() time.Time { return time.Date(2026, 11, 26, 12, 5, 0, 0, time.UTC) }

	var openedImages []mediaview.ImageItem
	var openedVideo mediaview.VideoRequest
	p.openImageFn = func(_ pagekit.Host, items []mediaview.ImageItem, _ int) { openedImages = items }
	p.openVideoFn = func(_ pagekit.Host, req mediaview.VideoRequest) { openedVideo = req }

	var qMu sync.Mutex
	var qFns []func()
	notify := make(chan struct{}, 1)
	host.postUpdate = func(fn func()) {
		qMu.Lock()
		if fn != nil {
			qFns = append(qFns, fn)
		}
		qMu.Unlock()
		select {
		case notify <- struct{}{}:
		default:
		}
	}
	drainPosted := func() {
		for {
			qMu.Lock()
			batch := qFns
			qFns = nil
			qMu.Unlock()
			if len(batch) == 0 {
				return
			}
			for _, fn := range batch {
				fn()
			}
		}
	}

	view := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
	}

	start := time.Now()
	p.OnConnected(host)
	tt := newMobileTester(view, 412, 915)
	pumpBudget := 2 * time.Second
	if raceDetectorEnabled {
		pumpBudget = 10 * time.Second
	}
	pumpUntil := func(cond func() bool) {
		deadline := time.Now().Add(pumpBudget)
		for time.Now().Before(deadline) {
			drainPosted()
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

	pumpUntil(func() bool { return tt.HasText("媒体库条目 #0") })
	if !tt.HasText("媒体库条目 #0") {
		t.Fatalf("expected library grid loaded; texts=%v", tt.Texts())
	}
	if elapsed := time.Since(start); elapsed > pumpBudget {
		t.Fatalf("NFR-MOB-PERF-001 violation: library first screen took %s (>%s)", elapsed, pumpBudget)
	}

	// Verify responsive layout (2-col on 360/412, 3-col on 800) with zero horizontal overflow.
	assertNoHorizontalOverflow(t, tt, 412)

	tt.SetSize(360, 800)
	tt.Frame()
	assertNoHorizontalOverflow(t, tt, 360)

	tt.SetSize(800, 1280)
	tt.Frame()
	assertNoHorizontalOverflow(t, tt, 800)

	tt.SetSize(412, 915)
	tt.Frame()

	// Tap video card #0 -> opens VideoPlayer with 2 parts.
	if err := tt.Click("打开 媒体库条目 #0"); err != nil {
		t.Fatalf("click video card: %v", err)
	}
	pumpUntil(func() bool { return openedVideo.ItemKey == "bilibili_lib_00000" })
	if openedVideo.ItemKey != "bilibili_lib_00000" || len(openedVideo.Tracks) != 2 {
		t.Fatalf("expected 2-part video opened, got %+v", openedVideo)
	}

	// Tap image card #1 -> opens ImageViewer with Weibo image_nowm and live photo motion.
	if err := tt.Click("打开 媒体库条目 #1"); err != nil {
		t.Fatalf("click image card: %v", err)
	}
	pumpUntil(func() bool { return len(openedImages) == 2 })
	if len(openedImages) != 2 || openedImages[0].NoWatermarkRelPath != "images/01_nowm.jpg" || openedImages[1].MotionRelPath != "images/02_live.mp4" {
		t.Fatalf("expected image viewer with noWatermark + motion, got %+v", openedImages)
	}

	// Tap "⋯" on item #0 -> opens read-only offline /library/item detail (zero delete/export entries).
	if err := tt.Click("详情 媒体库条目 #0"); err != nil {
		t.Fatalf("click detail button: %v", err)
	}
	settleAnim(tt)
	pumpUntil(func() bool { return tt.HasText("这是 媒体库条目 #0 的离线只读详情正文。") })
	if !tt.HasText("分 P 列表（2）") || !tt.HasText("本机只读详情") {
		t.Fatalf("expected multi-P list and read-only footer on detail; texts=%v", tt.Texts())
	}
	// Losing the client must not replace the current detail or grid snapshot.
	offline := &libTestHost{router: host.router, connSet: true, connState: pagekit.ConnConnecting, imgCache: host.imgCache}
	offlineView := newMobileTester(func(c *ui.Context) { p.View(c, offline) }, 412, 915)
	offlineView.Frame()
	if !offlineView.HasText("这是 媒体库条目 #0 的离线只读详情正文。") {
		t.Fatal("lost cached library detail during reconnect")
	}
	p.OnConnected(host)
	tt.Frame()
	if !tt.HasText("这是 媒体库条目 #0 的离线只读详情正文。") {
		t.Fatal("lost detail after reconnect")
	}
	// Strictly verify FR-MOB-025: no delete, export, import, or online parse actions.
	for _, forbidden := range []string{"删除", "导出", "导入", "在解析页打开"} {
		if _, found := tt.Find(forbidden); found {
			t.Fatalf("FR-MOB-025 violation: forbidden action %q found on library detail", forbidden)
		}
	}
	assertNoHorizontalOverflow(t, tt, 412)

	// Return to grid.
	if err := tt.Click("返回媒体库"); err != nil {
		t.Fatalf("click back to library: %v", err)
	}
	settleAnim(tt)
	tt.Frame()

	offlineView.Frame()
	if !offlineView.HasText("媒体库条目 #0") {
		t.Fatal("lost cached library grid during reconnect")
	}
	// Open filter bottom sheet and apply type=video + site=bilibili + source=sub-0.
	if err := tt.Click("打开筛选"); err != nil {
		t.Fatalf("open filter sheet: %v", err)
	}
	settleAnim(tt)
	tt.Frame()

	if err := tt.Click("类型 视频"); err != nil {
		t.Fatalf("select type video: %v", err)
	}
	tt.Frame()
	if err := tt.Click("站点 B 站"); err != nil {
		t.Fatalf("select site bilibili: %v", err)
	}
	tt.Frame()
	if err := tt.Click("来源 订阅 0"); err != nil {
		t.Fatalf("select sub-0: %v", err)
	}
	tt.Frame()
	if err := tt.Click("完成筛选"); err != nil {
		t.Fatalf("close filter sheet: %v", err)
	}
	pumpUntil(func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if len(srv.queries) == 0 {
			return false
		}
		last := srv.queries[len(srv.queries)-1]
		return last.Get("type") == "video" && last.Get("site") == "bilibili" && last.Get("subId") == "sub-0"
	})
	srv.mu.Lock()
	lastQ := srv.queries[len(srv.queries)-1]
	srv.mu.Unlock()
	if lastQ.Get("type") != "video" || lastQ.Get("site") != "bilibili" || lastQ.Get("subId") != "sub-0" {
		t.Fatalf("unexpected filter query: %v", lastQ)
	}

	// Ending a pairing clears all in-memory data, including source filters.
	p.OnDisconnected()
	if p.filter != defaultFilter() {
		t.Fatalf("filter survived unpair: %+v", p.filter)
	}
	p.mu.Lock()
	remItems := len(p.items)
	remDetail := p.detail
	p.mu.Unlock()
	if remItems != 0 || remDetail != nil || p.loader.Len() != 0 {
		t.Fatalf("expected all in-memory library data cleared on disconnect, got items=%d detail=%v imgs=%d", remItems, remDetail, p.loader.Len())
	}
}

func TestLibraryIncludeAuthorsClearOnEmptySiteScrollableSheetAndPartialMultiP(t *testing.T) {
	srv, host, cleanup := newSyntheticLibServer(t, 20)
	defer cleanup()

	// Seed 35 authors on "all" and empty authors on "x" to verify scrollable sheet
	// and stale-author clearing when switching to a site with zero authors.
	manyAuthors := make([]companionapi.LibraryAuthorSummary, 35)
	for i := range manyAuthors {
		manyAuthors[i] = companionapi.LibraryAuthorSummary{
			Kind:       "subscription",
			SubID:      fmt.Sprintf("sub-%02d", i),
			Name:       fmt.Sprintf("大量来源 #%02d", i),
			ItemCount:  i + 1,
			TotalBytes: int64(i+1) * (10 << 20),
		}
	}
	srv.mu.Lock()
	srv.authorsBySite = map[string][]companionapi.LibraryAuthorSummary{
		"all": manyAuthors,
		"x":   {},
	}
	// Seed a partial multi-P video where P1 is uncached (File == "") and P2 is cached ("p2.mp4"),
	// and a partial live recording where segment 1 is uncached (File == "") and segment 2 is cached.
	srv.details["partial_multip"] = companionapi.LibraryItemDetail{
		ItemKey:    "partial_multip",
		ID:         "partial_multip",
		Site:       "bilibili",
		Kind:       "video",
		Status:     "partial",
		Title:      "部分缓存多P视频",
		AuthorUID:  "u1",
		AuthorName: "测试UP",
		Parts: []companionapi.VideoPartDTO{
			{Page: 1, Title: "缺失第一P", Duration: 100, File: ""},
			{Page: 2, Title: "已缓存第二P", Duration: 200, File: "p2.mp4", QualityName: "1080P", Codecs: "AVC"},
		},
	}
	srv.details["partial_live"] = companionapi.LibraryItemDetail{
		ItemKey:    "partial_live",
		ID:         "partial_live",
		Site:       "bilibili",
		Kind:       "live",
		Status:     "partial",
		Title:      "部分缓存直播录像",
		AuthorUID:  "u1",
		AuthorName: "测试主播",
		Live: &companionapi.LiveInfoDTO{
			RoomID:      "7777",
			QualityName: "原画",
			Codec:       "AVC",
			Segments: []companionapi.LiveSegmentDTO{
				{File: "", DurationSec: 600},
				{File: "seg_02.mp4", DurationSec: 900, Bytes: 120 << 20, Codec: "AVC", QualityName: "原画"},
			},
		},
	}
	srv.mu.Unlock()

	p := New()
	var openedVideo mediaview.VideoRequest
	p.openVideoFn = func(_ pagekit.Host, req mediaview.VideoRequest) { openedVideo = req }

	notify := make(chan struct{}, 64)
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

	// 1. Verify includeAuthors=1 was sent and 35 authors loaded.
	pumpUntil(func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return len(p.authors) == 35
	})
	srv.mu.Lock()
	firstQ := srv.queries[0]
	srv.mu.Unlock()
	if firstQ.Get("includeAuthors") != "1" {
		t.Fatalf("expected includeAuthors=1 on initial load, got %v", firstQ)
	}

	// 2. Open filter sheet with 35 authors -> scrollable, zero overflow, header 完成 button stays clickable!
	testutil.NoError(t, tt.Click("打开筛选"))
	settleAnim(tt)
	tt.Frame()
	assertNoHorizontalOverflow(t, tt, 412)
	if !tt.HasText("大量来源 #00") {
		t.Fatalf("expected authors in filter sheet; texts=%v", tt.Texts())
	}

	// 3. Switch to site "x" (which returns empty authors) -> stale authors MUST clear!
	testutil.NoError(t, tt.Click("站点 X"))
	pumpUntil(func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		return p.filter.Site == "x" && !p.loading && len(p.authors) == 0
	})
	p.mu.Lock()
	remAuthors := len(p.authors)
	p.mu.Unlock()
	if remAuthors != 0 {
		t.Fatalf("expected stale authors cleared on site with zero authors, got %d", remAuthors)
	}
	if err := tt.Click("完成筛选"); err != nil {
		t.Fatalf("header 完成 button must stay reachable inside scrollable sheet: %v", err)
	}
	settleAnim(tt)
	tt.Frame()

	// 4. Verify partial multi-P detail maps P2 to StartIndex=0 (p2.mp4) and marks P1 未缓存.
	p.openItemDetail(host, "partial_multip")
	settleAnim(tt)
	pumpUntil(func() bool { return tt.HasText("已缓存第二P") })
	if !tt.HasText("未缓存") {
		t.Fatalf("expected uncached P1 marked 未缓存; texts=%v", tt.Texts())
	}
	if err := tt.Click("播放 P2 · 已缓存第二P"); err != nil {
		t.Fatalf("click cached P2: %v", err)
	}
	if openedVideo.StartIndex != 0 || len(openedVideo.Tracks) != 1 || openedVideo.Tracks[0].RelPath != "p2.mp4" {
		t.Fatalf("expected P2 mapped to StartIndex=0 (p2.mp4), got %+v", openedVideo)
	}

	// 5. Verify partial live recording detail maps segment 2 to StartIndex=0 (seg_02.mp4).
	openedVideo = mediaview.VideoRequest{}
	p.openItemDetail(host, "partial_live")
	settleAnim(tt)
	pumpUntil(func() bool { return tt.HasText("录像分段（2）") })
	if err := tt.Click("播放 分段 2"); err != nil {
		t.Fatalf("click cached live segment 2: %v", err)
	}
	if openedVideo.StartIndex != 0 || len(openedVideo.Tracks) != 1 || openedVideo.Tracks[0].RelPath != "seg_02.mp4" {
		t.Fatalf("expected live segment 2 mapped to StartIndex=0 (seg_02.mp4), got %+v", openedVideo)
	}
	p.OnDisconnected()
}

func TestLibraryDetailXThreadDedupMediaAnd360dpNoOverflow(t *testing.T) {
	srv, host, cleanup := newSyntheticLibServer(t, 2)
	defer cleanup()

	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC).Unix()

	// 1. Real cached form (concatenated Text + 1-based MediaIndexes + FromOrigin quote).
	realKey := "x:dynamic:1900000000000060001"
	realDet := companionapi.LibraryItemDetail{
		ItemKey:        realKey,
		ID:             "1900000000000060001",
		Site:           "x",
		Kind:           "dynamic",
		Status:         "complete",
		Title:          "详情串第一段",
		Text:           "详情串第一段正文\n\n详情串第二段正文\n\n详情串第三段收尾",
		PubTs:          now - 180,
		AuthorUID:      "u-x-det",
		AuthorName:     "离线详情作者",
		AuthorUniqueID: "offline_x_detail",
		SubName:        "离线X订阅",
		TotalBytes:     4 << 20,
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", Image: "images/01.jpg", Width: 900, Height: 600},
			{Index: 2, Kind: "image", FromOrigin: true, Image: "images/02_orig.jpg", Width: 900, Height: 600},
			{Index: 3, Kind: "video", Video: "images/03.mp4", Cover: "images/03.jpg", Duration: 19, Width: 1280, Height: 720},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:       "x",
			ID:         "1900000000000060099",
			AuthorName: "详情原帖作者",
			Text:       "详情引用原帖文案",
		},
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000060001", PubTs: now - 180, Text: "详情串第一段正文", MediaIndexes: []int{1, 2}},
			{ID: "1900000000000060002", PubTs: now - 120, Text: "详情串第二段正文", MediaIndexes: []int{3}},
			{ID: "1900000000000060003", PubTs: now - 60, Text: "详情串第三段收尾"},
		},
	}

	// 2. Synthetic form (omits focal ID) with single-video focal.
	synthKey := "x:dynamic:1900000000000060010"
	synthDet := companionapi.LibraryItemDetail{
		ItemKey:        synthKey,
		ID:             "1900000000000060010",
		Site:           "x",
		Kind:           "dynamic",
		Status:         "complete",
		Title:          "合成单视频首帖",
		Text:           "合成单视频首帖正文",
		PubTs:          now - 300,
		Duration:       33,
		AuthorUID:      "u-x-det",
		AuthorName:     "离线详情作者",
		AuthorUniqueID: "offline_x_detail",
		Media: []companionapi.MediaFileDTO{
			{Role: "cover", Path: "cover.jpg"},
			{Role: "video", Path: "video.mp4", Duration: 33},
		},
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000060011", PubTs: now - 250, Text: "合成单视频续帖正文"},
		},
	}

	// Verify synthetic resolver maps single video to focal without losing media.
	sParts, sFocal, _, sOK := resolveMobileDetailThread(synthDet)
	if !sOK || len(sParts) != 2 || sFocal != 0 || len(sParts[0].Videos) != 1 || sParts[0].Videos[0].Req.Tracks[0].RelPath != "video.mp4" {
		t.Fatalf("synthetic single-video detail thread resolution mismatch: parts=%+v focal=%d ok=%v", sParts, sFocal, sOK)
	}

	srv.mu.Lock()
	srv.details[realKey] = realDet
	srv.details[synthKey] = synthDet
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
	}, 360, 1200)

	p.openItemDetail(host, realKey)
	settleAnim(tt)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("详情串第三段收尾") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Verify zero duplicate text rendering (det.Text NOT rendered above det.Thread).
	texts := tt.Texts()
	for _, seg := range []string{"详情串第一段正文", "详情串第二段正文", "详情串第三段收尾", "详情引用原帖文案"} {
		count := 0
		for _, s := range texts {
			if strings.Contains(s, seg) {
				count++
			}
		}
		if count != 1 {
			t.Fatalf("mobile detail rendered %q %d times (want 1); texts=%v", seg, count, texts)
		}
	}
	if _, ok := tt.Find("X离线串连线 1"); !ok {
		t.Fatal("mobile detail missing connector line 1")
	}
	if _, ok := tt.Find("X离线串连线 2"); !ok {
		t.Fatal("mobile detail missing connector line 2")
	}
	if _, ok := tt.Find("X离线串连线 3"); ok {
		t.Fatal("mobile detail must NOT draw connector line under final tweet")
	}
	if !tt.HasText("本机只读详情") {
		t.Fatal("mobile detail missing read-only footer")
	}
	for _, forbidden := range []string{"删除", "导出", "导入", "在解析页打开"} {
		if _, found := tt.Find(forbidden); found {
			t.Fatalf("FR-MOB-025 violation: forbidden action %q found on mobile thread detail", forbidden)
		}
	}

	if err := tt.Click("查看图片 1 / 1"); err != nil {
		t.Fatalf("click focal image on mobile detail: %v", err)
	}
	if len(openedImages) != 1 || openedImages[0].RelPath != "images/01.jpg" {
		t.Fatalf("expected focal image opened on mobile detail, got %+v", openedImages)
	}
	if err := tt.Click("播放 X 视频"); err != nil {
		t.Fatalf("click reply 2 video on mobile detail: %v", err)
	}
	if len(openedVideo.Tracks) != 1 || openedVideo.Tracks[0].RelPath != "images/03.mp4" {
		t.Fatalf("expected reply 2 video opened on mobile detail, got %+v", openedVideo)
	}

	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1200)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}

	// Regression: quote-only origin media (all NotePages have FromOrigin=true + mirrored Media)
	// must NOT duplicate origin images in library detail.
	quoteOnlyKey := "x:dynamic:1900000000000060020"
	quoteOnlyDet := companionapi.LibraryItemDetail{
		ItemKey:        quoteOnlyKey,
		ID:             "1900000000000060020",
		Site:           "x",
		Kind:           "dynamic",
		Status:         "complete",
		Title:          "仅引用媒体详情首帖",
		Text:           "仅引用媒体详情首帖",
		PubTs:          now - 40,
		AuthorUID:      "u-x-det",
		AuthorName:     "离线详情作者",
		AuthorUniqueID: "offline_x_detail",
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", FromOrigin: true, Image: "images/01.png", Width: 320, Height: 200},
			{Index: 2, Kind: "video", GIF: true, FromOrigin: true, Image: "images/02.png", Video: "images/02.mp4", Width: 270, Height: 360, Duration: 3},
		},
		Media: []companionapi.MediaFileDTO{
			{Role: "image", Path: "images/01.png", FromOrigin: true, Width: 320, Height: 200},
			{Role: "cover", Path: "images/02.png", FromOrigin: true, Width: 270, Height: 360},
			{Role: "video", Path: "images/02.mp4", GIF: true, FromOrigin: true, Duration: 3},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:       "x",
			ID:         "1900000000000060098",
			AuthorName: "详情原帖作者",
			Text:       "仅引用媒体原帖正文",
		},
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000060021", PubTs: now - 20, Text: "仅引用媒体详情自回复"},
		},
	}
	qParts, qFocal, qOrigImgs, qOK := resolveMobileDetailThread(quoteOnlyDet)
	if !qOK || len(qParts) != 2 || qFocal != 0 {
		t.Fatalf("resolveMobileDetailThread(quote-only origin) = (len=%d, focal=%d, ok=%v), want (2, 0, true)", len(qParts), qFocal, qOK)
	}
	if len(qParts[0].Images) != 0 || len(qParts[0].Videos) != 0 || len(qParts[1].Images) != 0 {
		t.Fatalf("quote-only origin detail outer parts must stay media-free, got parts=%+v", qParts)
	}
	if len(qOrigImgs) != 2 || qOrigImgs[0].RelPath != "images/01.png" || qOrigImgs[1].RelPath != "images/02.png" || !qOrigImgs[1].GIF || qOrigImgs[1].MotionRelPath != "images/02.mp4" {
		t.Fatalf("quote-only origin detail images must not duplicate and must keep GIF+MotionRelPath, got %+v", qOrigImgs)
	}

	srv.mu.Lock()
	srv.details[quoteOnlyKey] = quoteOnlyDet
	srv.mu.Unlock()
	p.openItemDetail(host, quoteOnlyKey)
	settleAnim(tt)
	deadline2 := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline2) {
		tt.Frame()
		if tt.HasText("仅引用媒体详情自回复") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, ok := tt.Find("查看图片 1 / 2"); !ok {
		t.Fatalf("expected 2 origin image tiles (1 / 2) in detail; texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("查看图片 2 / 2"); !ok {
		t.Fatalf("expected 2 origin image tiles (2 / 2) in detail; texts=%v", tt.Texts())
	}
	if _, ok := tt.Find("查看图片 3 / 4"); ok {
		t.Fatal("detail origin images were duplicated (found 3 / 4)")
	}
	if !tt.HasText("GIF") || tt.HasText("实况") {
		t.Fatalf("expected detail GIF badge without '实况'; texts=%v", tt.Texts())
	}
	tt.SetSize(360, 1200)
	tt.Frame()
	assertNoHorizontalOverflow(t, tt, 360)
	p.OnDisconnected()
}

func TestLibraryDetailXReplyHintThreadPartOriginAndNestedQuoteDepthCap(t *testing.T) {
	srv, host, cleanup := newSyntheticLibServer(t, 1)
	defer cleanup()

	now := time.Date(2026, 11, 27, 15, 30, 0, 0, time.UTC).Unix()
	key := "x:dynamic:1900000000000092001"
	det := companionapi.LibraryItemDetail{
		ItemKey:        key,
		ID:             "1900000000000092001",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "引用帖子",
		Status:         "complete",
		Title:          "详情回复串首帖",
		Text:           "详情回复串首帖\n\n详情回复串续帖",
		PubTs:          now - 180,
		AuthorUID:      "u-x-det-92",
		AuthorName:     "离线详情串作者",
		AuthorUniqueID: "detail_threader",
		InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000091999", ScreenName: "external_root"},
		Origin: &companionapi.ItemOriginDTO{
			Site:           "x",
			ID:             "1900000000000092050",
			AuthorName:     "详情外层被引作者",
			AuthorUniqueID: "det_outer",
			Text:           "详情外层引用正文",
			InReplyTo:      &companionapi.ItemReplyTargetDTO{StatusID: "1900000000000092040"},
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000092051",
				AuthorName:     "详情内层被引作者",
				AuthorUniqueID: "det_inner",
				Text:           "详情内层嵌套正文",
				Origin: &companionapi.ItemOriginDTO{
					Site:       "x",
					ID:         "1900000000000092052",
					AuthorName: "详情超深层作者",
					Text:       "详情第三层不应展示",
				},
			},
		},
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000092001", PubTs: now - 180, Text: "详情回复串首帖"},
			{
				ID:    "1900000000000092002",
				PubTs: now - 120,
				Text:  "详情回复串续帖",
				Origin: &companionapi.ItemOriginDTO{
					Site:           "x",
					ID:             "1900000000000092060",
					AuthorName:     "详情续帖引用作者",
					AuthorUniqueID: "det_part_q",
					Text:           "详情续帖内嵌引用正文",
				},
			},
		},
	}

	srv.mu.Lock()
	srv.details[key] = det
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

	p.openItemDetail(host, key)
	settleAnim(tt)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("详情续帖内嵌引用正文") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}

	for _, want := range []string{
		"回复 @external_root",
		"回复一条帖子",
		"详情外层引用正文",
		"详情内层嵌套正文",
		"详情续帖内嵌引用正文",
	} {
		if !tt.HasText(want) {
			t.Fatalf("mobile library detail missing %q; texts=%v", want, tt.Texts())
		}
	}
	if tt.HasText("详情第三层不应展示") {
		t.Fatalf("mobile library detail rendered depth-3 nested origin; texts=%v", tt.Texts())
	}

	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1600)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}
	p.OnDisconnected()
}

func TestLibraryDetailXArticleRichBlocksAndOfflineViewer(t *testing.T) {
	srv, host, cleanup := newSyntheticLibServer(t, 1)
	defer cleanup()

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC).Unix()
	key := "x:dynamic:1900000000000093001"
	det := companionapi.LibraryItemDetail{
		ItemKey:        key,
		ID:             "1900000000000093001",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "文章",
		Status:         "complete",
		Title:          "移动端 X 文章离线富文本测试",
		Text:           "纯文本回退正文",
		PubTs:          now - 300,
		AuthorUID:      "u-x-art-93",
		AuthorName:     "移动文章作者",
		AuthorUniqueID: "mobile_x_writer",
		Media: []companionapi.MediaFileDTO{
			{Role: "cover", Path: "cover.png", Width: 640, Height: 360},
			{Role: "image", Path: "images/01.png", Width: 640, Height: 400},
		},
		Article: &companionapi.ItemArticleDTO{
			Title:     "移动端 X 文章离线富文本测试",
			CoverRel:  "cover.png",
			PlainText: "纯文本回退正文",
			Blocks: []companionapi.ItemArticleBlockDTO{
				{Type: "header-one", Text: "一、移动离线架构"},
				{Type: "header-two", Text: "1.1 零站点请求"},
				{Type: "unstyled", Text: "阅读规格说明。", Links: []companionapi.TextLink{{Label: "规格说明", URL: "https://example.com/mobile-spec"}}},
				{Type: "blockquote", Text: "全部封面与内嵌图均经局域网电脑端代理读取。"},
				{Type: "ordered-list-item", Text: "有序项一"},
				{Type: "unordered-list-item", Text: "无序项一"},
				{Type: "atomic", MediaRel: "images/01.png"},
				{Type: "atomic", TweetID: "1791257321273778888"},
			},
		},
	}

	srv.mu.Lock()
	srv.details[key] = det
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

	p.openItemDetail(host, key)
	settleAnim(tt)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("一、移动离线架构") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}

	for _, want := range []string{
		"X 文章",
		"移动端 X 文章离线富文本测试",
		"一、移动离线架构",
		"1.1 零站点请求",
		"全部封面与内嵌图均经局域网电脑端代理读取。",
		"有序项一",
		"无序项一",
		"引用帖子 · ID 1791257321273778888",
	} {
		if !tt.HasText(want) {
			t.Fatalf("mobile article detail missing %q; texts=%v", want, tt.Texts())
		}
	}
	var openedItems []mediaview.ImageItem
	openedIdx := -1
	p.openImageFn = func(_ pagekit.Host, items []mediaview.ImageItem, startIdx int) {
		openedItems = append([]mediaview.ImageItem(nil), items...)
		openedIdx = startIdx
	}
	if _, ok := tt.Find("查看文章封面"); !ok {
		t.Fatalf("expected clickable article cover button")
	}
	if _, ok := tt.Find("查看文章图片 1"); !ok {
		t.Fatalf("expected clickable article inline image button")
	}
	tt.Click("查看文章图片 1")
	tt.Frame()
	if len(openedItems) != 2 || openedIdx != 1 || openedItems[0].RelPath != "cover.png" || openedItems[1].RelPath != "images/01.png" {
		t.Fatalf("tapping mobile article inline image opened (%+v, idx=%d), want 2 items at idx 1", openedItems, openedIdx)
	}

	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1600)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}
	p.OnDisconnected()
}

func assertDetailRectInside(t *testing.T, childLabel string, child, parent ui.Rect) {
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

func TestLibraryDetailNestedOriginMediaAttributionAndPrimaryFallback(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 30, 0, 0, time.UTC).Unix()

	// 1. Non-thread offline detail: RT -> Quote -> Nested Quote (image + GIF, mirrored Media, nested Card, depth-3 cap).
	imgKey := "x:dynamic:1900000000000422101"
	imgDet := companionapi.LibraryItemDetail{
		ItemKey:        imgKey,
		ID:             "1900000000000422101",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "转发帖子",
		Status:         "complete",
		Title:          "RT @mid_det: 详情中间评语",
		Text:           "RT @mid_det: 详情中间评语",
		PubTs:          now - 60,
		AuthorUID:      "u-det-rt",
		AuthorName:     "详情转发者",
		AuthorUniqueID: "det_rt",
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/01.png", Width: 640, Height: 800},
			{Index: 2, Kind: "video", GIF: true, FromOrigin: true, FromNestedOrigin: true, Image: "images/02.png", Video: "images/02.mp4", Width: 360, Height: 360, Duration: 3},
		},
		Media: []companionapi.MediaFileDTO{
			{Role: "image", Path: "images/01.png", FromOrigin: true, FromNestedOrigin: true, Width: 640, Height: 800},
			{Role: "cover", Path: "images/02.png", FromOrigin: true, FromNestedOrigin: true, Width: 360, Height: 360},
			{Role: "video", Path: "images/02.mp4", GIF: true, FromOrigin: true, FromNestedOrigin: true, Duration: 3},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:           "x",
			ID:             "1900000000000422102",
			AuthorName:     "详情中间作者",
			AuthorUniqueID: "mid_det",
			Text:           "详情中间评语",
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000422103",
				AuthorName:     "详情最内层画师",
				AuthorUniqueID: "inner_det_art",
				Card: &companionapi.ItemRichCardDTO{
					Kind:  "link",
					Label: "详情卡片",
					Title: "详情内层附带卡片",
					URL:   "https://example.com/detail-nested-card",
				},
				Origin: &companionapi.ItemOriginDTO{
					Site:       "x",
					ID:         "1900000000000422104",
					AuthorName: "详情超深层",
					Text:       "详情第三层不应展示",
				},
			},
		},
	}

	dOuter, dOrig, dNested, _, _, dHasOuterVid := splitDetailMediaByOrigin(imgDet)
	if len(dOuter.Images) != 0 || len(dOuter.Videos) != 0 || dHasOuterVid {
		t.Fatalf("detail outer media must be empty, got imgs=%+v vids=%+v hasOuter=%v", dOuter.Images, dOuter.Videos, dHasOuterVid)
	}
	if len(dOrig.Images) != 0 || len(dOrig.Videos) != 0 {
		t.Fatalf("detail middle origin media must be empty, got %+v", dOrig)
	}
	if len(dNested.Images) != 2 || len(dNested.Videos) != 0 ||
		dNested.Images[0].RelPath != "images/01.png" ||
		dNested.Images[1].RelPath != "images/02.png" || !dNested.Images[1].GIF || dNested.Images[1].MotionRelPath != "images/02.mp4" {
		t.Fatalf("detail nested media mismatch: %+v", dNested)
	}

	// 2. Standalone nested video in offline detail.
	vidKey := "x:dynamic:1900000000000422111"
	vidDet := companionapi.LibraryItemDetail{
		ItemKey:        vidKey,
		ID:             "1900000000000422111",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "转发帖子",
		Status:         "complete",
		Title:          "RT @mid_det: 详情视频引用",
		Text:           "RT @mid_det: 详情视频引用",
		PubTs:          now - 50,
		Duration:       28,
		AuthorUID:      "u-det-rt",
		AuthorName:     "详情转发者",
		AuthorUniqueID: "det_rt",
		Media: []companionapi.MediaFileDTO{
			{Role: "cover", Path: "cover.png", FromOrigin: true, FromNestedOrigin: true, Width: 640, Height: 360},
			{Role: "video", Path: "video.mp4", FromOrigin: true, FromNestedOrigin: true, Duration: 28, Width: 640, Height: 360},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:                  "x",
			ID:                    "1900000000000422112",
			AuthorName:            "详情中间作者",
			AuthorUniqueID:        "mid_det",
			Text:                  "详情视频引用",
			VideoFromOrigin:       true,
			VideoFromNestedOrigin: true,
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000422113",
				AuthorName:     "详情最内层视频作者",
				AuthorUniqueID: "inner_det_vid",
				Title:          "详情内层嵌套视频",
				Text:           "详情内层嵌套视频正文",
			},
		},
	}
	vOuter, vOrig, vNested, _, _, vHasOuter := splitDetailMediaByOrigin(vidDet)
	if vHasOuter || len(vOuter.Videos) != 0 || len(vOrig.Videos) != 0 || len(vNested.Videos) != 1 || vNested.Videos[0].Req.Tracks[0].RelPath != "video.mp4" {
		t.Fatalf("detail standalone nested video split wrong: outer=%+v hasOuter=%v orig=%+v nested=%+v", vOuter, vHasOuter, vOrig, vNested)
	}

	// 3. Non-drop fallback when nested origin is unavailable.
	fbDet := imgDet
	fbDet.Origin = &companionapi.ItemOriginDTO{
		Site:       "x",
		ID:         "1900000000000422122",
		AuthorName: "详情中间层",
		Text:       "内层不可用回退",
		Origin:     &companionapi.ItemOriginDTO{Site: "x", Unavailable: true},
	}
	_, fbOrig, fbNested, _, _, _ := splitDetailMediaByOrigin(fbDet)
	if len(fbOrig.Images) != 2 || len(fbNested.Images) != 0 {
		t.Fatalf("detail unavailable nested origin must fallback to middle, got orig=%d nested=%d", len(fbOrig.Images), len(fbNested.Images))
	}

	// 4. Thread offline detail with outer + middle + nested media.
	threadKey := "x:dynamic:1900000000000422131"
	threadDet := companionapi.LibraryItemDetail{
		ItemKey:        threadKey,
		ID:             "1900000000000422131",
		Site:           "x",
		Kind:           "dynamic",
		TypeLabel:      "引用帖子",
		Status:         "complete",
		Text:           "详情串一\n\n详情串二",
		PubTs:          now - 40,
		AuthorUID:      "u-det-t",
		AuthorName:     "详情串作者",
		AuthorUniqueID: "det_t_422",
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", Image: "images/01_outer.png", Width: 400, Height: 300},
			{Index: 2, Kind: "image", FromOrigin: true, Image: "images/02_mid.png", Width: 400, Height: 300},
			{Index: 3, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/03_inner.png", Width: 400, Height: 300},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:       "x",
			ID:         "1900000000000422132",
			AuthorName: "详情串中层",
			Text:       "详情串中层正文",
			Origin: &companionapi.ItemOriginDTO{
				Site:       "x",
				ID:         "1900000000000422133",
				AuthorName: "详情串内层",
				Text:       "详情串内层正文",
			},
		},
		Thread: []companionapi.ThreadPartDTO{
			{ID: "1900000000000422131", PubTs: now - 40, Text: "详情串一", MediaIndexes: []int{1}},
			{ID: "1900000000000422139", PubTs: now - 30, Text: "详情串二"},
		},
	}
	tParts, tFocal, tOrig, tNested, tOK := resolveMobileDetailThreadMedia(threadDet)
	if !tOK || len(tParts) != 2 || tFocal != 0 ||
		len(tParts[0].Images) != 1 || tParts[0].Images[0].RelPath != "images/01_outer.png" ||
		len(tOrig.Images) != 1 || tOrig.Images[0].RelPath != "images/02_mid.png" ||
		len(tNested.Images) != 1 || tNested.Images[0].RelPath != "images/03_inner.png" {
		t.Fatalf("detail thread nested split mismatch: ok=%v focal=%d orig=%+v nested=%+v", tOK, tFocal, tOrig, tNested)
	}

	// 5. Widget render + openDetailPrimaryMedia fallback + geometric containment across 360/412/800dp.
	srv, host, cleanup := newSyntheticLibServer(t, 1)
	defer cleanup()
	srv.mu.Lock()
	srv.details[imgKey] = imgDet
	srv.details[vidKey] = vidDet
	srv.details[threadKey] = threadDet
	srv.mu.Unlock()

	p := New()
	p.nowFn = func() time.Time { return time.Unix(now, 0).UTC() }
	var openedImgs []mediaview.ImageItem
	openedIdx := -1
	p.openImageFn = func(_ pagekit.Host, items []mediaview.ImageItem, idx int) {
		openedImgs = append([]mediaview.ImageItem(nil), items...)
		openedIdx = idx
	}
	var openedVid mediaview.VideoRequest
	p.openVideoFn = func(_ pagekit.Host, req mediaview.VideoRequest) {
		openedVid = req
	}

	// Grid-tap primary media opener must still locate nested images and nested video.
	p.openDetailPrimaryMedia(host, imgDet)
	if len(openedImgs) != 2 || openedImgs[0].RelPath != "images/01.png" {
		t.Fatalf("openDetailPrimaryMedia(imgDet) = %+v, want 2 nested images", openedImgs)
	}
	p.openDetailPrimaryMedia(host, vidDet)
	if len(openedVid.Tracks) != 1 || openedVid.Tracks[0].RelPath != "video.mp4" {
		t.Fatalf("openDetailPrimaryMedia(vidDet) = %+v, want video.mp4", openedVid)
	}
	openedImgs, openedIdx, openedVid = nil, -1, mediaview.VideoRequest{}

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
	}, 412, 1800)

	waitText := func(target string) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			tt.Frame()
			if tt.HasText(target) {
				return
			}
			select {
			case <-notify:
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatalf("timed out waiting for %q; texts=%v", target, tt.Texts())
	}

	// Render imgDet and verify nested containment + GIF badge + click.
	p.openItemDetail(host, imgKey)
	settleAnim(tt)
	waitText("详情内层附带卡片")
	if tt.HasText("详情第三层不应展示") {
		t.Fatalf("detail rendered depth-3 nested origin; texts=%v", tt.Texts())
	}
	if tt.HasText("图片（2）") {
		t.Fatalf("detail must NOT render nested-only images under outer 图片（2） header; texts=%v", tt.Texts())
	}
	if !tt.HasText("GIF") || tt.HasText("实况") {
		t.Fatalf("detail nested GIF badge mismatch; texts=%v", tt.Texts())
	}
	nestedImgBox, ok := tt.Find("内层引用卡片 1900000000000422103")
	if !ok {
		t.Fatalf("missing detail nested image box")
	}
	tile1, ok := tt.Find("查看图片 1 / 2")
	if !ok {
		t.Fatalf("missing detail tile 1 / 2")
	}
	tile2, ok := tt.Find("查看图片 2 / 2")
	if !ok {
		t.Fatalf("missing detail tile 2 / 2")
	}
	assertDetailRectInside(t, "查看图片 1 / 2", tile1, nestedImgBox)
	assertDetailRectInside(t, "查看图片 2 / 2", tile2, nestedImgBox)
	if err := tt.Click("查看图片 2 / 2"); err != nil {
		t.Fatalf("click detail nested GIF tile failed: %v", err)
	}
	if len(openedImgs) != 2 || openedIdx != 1 || !openedImgs[1].GIF {
		t.Fatalf("detail nested image click opened (%+v, idx=%d), want 2 nested images at idx 1", openedImgs, openedIdx)
	}
	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1800)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}

	// Render vidDet and verify nested video containment + click.
	host.Back()
	settleAnim(tt)
	p.openItemDetail(host, vidKey)
	settleAnim(tt)
	waitText("详情内层嵌套视频正文")
	nestedVidBox, ok := tt.Find("内层引用卡片 1900000000000422113")
	if !ok {
		t.Fatalf("missing detail nested video box")
	}
	vidBtn, ok := tt.Find("播放 详情内层嵌套视频")
	if !ok {
		t.Fatalf("missing detail nested video button; texts=%v", tt.Texts())
	}
	assertDetailRectInside(t, "播放 详情内层嵌套视频", vidBtn, nestedVidBox)
	if err := tt.Click("播放 详情内层嵌套视频"); err != nil {
		t.Fatalf("click detail nested video failed: %v", err)
	}
	if len(openedVid.Tracks) != 1 || openedVid.Tracks[0].RelPath != "video.mp4" {
		t.Fatalf("detail nested video opened %+v, want video.mp4", openedVid)
	}
	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1800)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}

	// Render threadDet and verify zero overflow at 360/412/800dp.
	host.Back()
	settleAnim(tt)
	p.openItemDetail(host, threadKey)
	settleAnim(tt)
	waitText("详情串内层正文")
	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1800)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}
	p.OnDisconnected()
}

func TestLibraryOpenItemMediaDoubleTapAndDisconnectSuppression(t *testing.T) {
	gate1 := make(chan struct{})
	req1Started := make(chan struct{}, 1)
	req2Started := make(chan struct{}, 1)
	var reqCount atomic.Int32

	cert, fp := sharedSyntheticTLSCert(t)
	upSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/library/") {
			n := reqCount.Add(1)
			if n == 1 {
				select {
				case req1Started <- struct{}{}:
				default:
				}
				<-gate1
			} else if n == 2 {
				select {
				case req2Started <- struct{}{}:
				default:
				}
			}
			_ = json.NewEncoder(w).Encode(companionapi.LibraryItemDetail{
				ItemKey: "k-tap",
				Kind:    "video",
				Title:   fmt.Sprintf("Video #%d", n),
				Parts: []companionapi.VideoPartDTO{{
					Page: 1, Title: "P1", File: fmt.Sprintf("P%02d.mp4", n), Duration: 30,
				}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	upSrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	upSrv.StartTLS()
	defer upSrv.Close()

	addr := strings.TrimPrefix(upSrv.URL, "https://")
	cli, err := companionclient.NewClient(companionclient.PairingRecord{
		Node: "node-lib-tap", Name: "Studio-PC", Channel: "stable", FP: fp, Addrs: []string{addr}, LastAddr: addr,
	}, "tok-secret-lib", "0.1.0-dev", "stable")
	testutil.NoError(t, err)
	defer cli.Close()

	host := &libTestHost{
		connState: pagekit.ConnConnected,
		client:    cli,
		router:    ui.NewRouter("/"),
	}
	var (
		mu      sync.Mutex
		updates []func()
		opened  []mediaview.VideoRequest
	)
	updateCh := make(chan struct{}, 8)
	host.postUpdate = func(fn func()) {
		if fn != nil {
			mu.Lock()
			updates = append(updates, fn)
			mu.Unlock()
		}
		select {
		case updateCh <- struct{}{}:
		default:
		}
	}
	drainUpdates := func() {
		for {
			mu.Lock()
			batch := updates
			updates = nil
			mu.Unlock()
			if len(batch) == 0 {
				return
			}
			for _, fn := range batch {
				fn()
			}
		}
	}

	p := New()
	p.openVideoFn = func(_ pagekit.Host, req mediaview.VideoRequest) {
		mu.Lock()
		opened = append(opened, req)
		mu.Unlock()
	}
	item := companionapi.LibraryItemSummary{ItemKey: "k-tap", Kind: "video", Title: "Double Tap Video", PrimaryRelPath: "P01.mp4"}

	// Rapid double tap: request #1 stays blocked while request #2 completes first.
	p.openItemMedia(host, item)
	<-req1Started
	p.openItemMedia(host, item)
	<-req2Started

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		drainUpdates()
		mu.Lock()
		n := len(opened)
		mu.Unlock()
		if n >= 1 {
			break
		}
		select {
		case <-updateCh:
		case <-time.After(10 * time.Millisecond):
		}
	}
	// Release request #1 (stale): it MUST NOT trigger a second player open!
	close(gate1)
	time.Sleep(60 * time.Millisecond)
	drainUpdates()

	mu.Lock()
	gotOpened := append([]mediaview.VideoRequest(nil), opened...)
	opened = nil
	mu.Unlock()
	if len(gotOpened) != 1 || gotOpened[0].Title != "Video #2" {
		t.Fatalf("double-tap must open only latest request once, got %+v", gotOpened)
	}

	// Disconnect while openItemMedia is in flight suppresses stale open inside h.Update too.
	gate3 := make(chan struct{})
	req3Started := make(chan struct{}, 1)
	discSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case req3Started <- struct{}{}:
		default:
		}
		<-gate3
		_ = json.NewEncoder(w).Encode(companionapi.LibraryItemDetail{
			ItemKey: "k-disc",
			Kind:    "video",
			Title:   "Post Disconnect Video",
			Parts:   []companionapi.VideoPartDTO{{Page: 1, Title: "P1", File: "P01.mp4"}},
		})
	}))
	discSrv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	discSrv.StartTLS()
	defer discSrv.Close()

	addr3 := strings.TrimPrefix(discSrv.URL, "https://")
	cli3, err := companionclient.NewClient(companionclient.PairingRecord{
		Node: "node-lib-disc", Name: "Studio-PC", Channel: "stable", FP: fp, Addrs: []string{addr3}, LastAddr: addr3,
	}, "tok-secret-lib", "0.1.0-dev", "stable")
	testutil.NoError(t, err)
	defer cli3.Close()
	host.client = cli3

	p.openItemMedia(host, companionapi.LibraryItemSummary{ItemKey: "k-disc", Kind: "video", PrimaryRelPath: "P01.mp4"})
	<-req3Started
	p.OnDisconnected()
	host.mu.Lock()
	host.connSet = true
	host.connState = pagekit.ConnError
	host.mu.Unlock()
	close(gate3)
	time.Sleep(60 * time.Millisecond)
	drainUpdates()

	mu.Lock()
	afterDisc := len(opened)
	mu.Unlock()
	if afterDisc != 0 {
		t.Fatalf("expected 0 video opens after OnDisconnected, got %d", afterDisc)
	}
}

func TestLibraryApplyFilterMidFrameDoesNotPanicLayoutList(t *testing.T) {
	srv, host, cleanup := newSyntheticLibServer(t, 24)
	defer cleanup()

	p := New()
	notify := make(chan struct{}, 16)
	host.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	triggerPostListFilter := false
	view := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		p.View(c, host)
		if triggerPostListFilter {
			// Reproduce applyFilter running after renderVirtualizedGrid built
			// ui.List in the final build pass and before mygo/ui.layoutList
			// runs (the exact window hit by renderFilterSheet on a final pass).
			triggerPostListFilter = false
			p.applyFilter(host, filterState{Type: "video", Site: "all"})
		}
	}

	p.OnConnected(host)
	tt := newMobileTester(view, 412, 915)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		if tt.HasText("媒体库条目 #0") {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}
	if !tt.HasText("媒体库条目 #0") {
		t.Fatalf("expected library items loaded before filter test")
	}

	// 1. Trigger applyFilter right after ui.List built in the same frame before layoutList.
	p.mu.Lock()
	prevListState := p.listState
	p.mu.Unlock()
	triggerPostListFilter = true
	tt.Frame()
	p.mu.Lock()
	afterPostListState := p.listState
	p.mu.Unlock()
	if afterPostListState == nil || afterPostListState == prevListState {
		t.Fatalf("expected applyFilter to swap listState to a fresh pointer")
	}

	// Wait for filtered video results to arrive and render cleanly.
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		p.mu.Lock()
		loaded := p.loadedOnce && !p.loading && p.filter.Type == "video"
		p.mu.Unlock()
		if loaded {
			break
		}
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}

	// 2. Open the real filter sheet and exercise interactive site/reset clicks.
	if err := tt.Click("打开筛选"); err != nil {
		t.Fatalf("open filter sheet: %v", err)
	}
	settleAnim(tt)
	tt.Frame()

	if err := tt.Click("站点 B 站"); err != nil {
		t.Fatalf("select site filter in sheet: %v", err)
	}
	tt.Frame()
	if err := tt.Click("重置筛选"); err != nil {
		t.Fatalf("reset filter in sheet: %v", err)
	}
	tt.Frame()

	srv.mu.Lock()
	sawVideoQuery := false
	for _, q := range srv.queries {
		if q.Get("type") == "video" {
			sawVideoQuery = true
			break
		}
	}
	srv.mu.Unlock()
	if !sawVideoQuery {
		t.Fatalf("expected type=video query after mid-frame applyFilter")
	}

	// 3. Nil listState initializes lazily without panic.
	p.mu.Lock()
	p.listState = nil
	p.mu.Unlock()
	tt.Frame()
	p.mu.Lock()
	reinitListState := p.listState
	p.mu.Unlock()
	if reinitListState == nil {
		t.Fatalf("expected nil listState to initialize lazily")
	}
}
