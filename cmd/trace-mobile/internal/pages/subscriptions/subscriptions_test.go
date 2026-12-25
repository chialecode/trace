package subscriptions

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/companionclient"
	"trace.invalid/trace/internal/testutil"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/videoplayer"
	"github.com/egoist/mygo/ui"
)

type fakeHost struct {
	mu         sync.Mutex
	connState  pagekit.ConnState
	desktop    pagekit.DesktopSnapshot
	client     *companionclient.Client
	proxy      *companionclient.MediaProxy
	imgCache   *companionclient.MemoryImageCache
	router     *ui.Router
	invalidate func()
	pending    []func()
	openedURLs []string
	pushedWins []pushedWinRecord
	tasksBadge int
}

type pushedWinRecord struct {
	title string
	view  func(c *ui.Context)
}

func newFakeHost(cli *companionclient.Client, proxy *companionclient.MediaProxy) *fakeHost {
	r := ui.NewRouter("/")
	r.SystemStack = true
	r.Transition = ui.TransitionNone
	return &fakeHost{
		connState: pagekit.ConnConnected,
		desktop: pagekit.DesktopSnapshot{
			ComputerName: "Studio-PC",
			Version:      "0.1.0-dev",
			Channel:      "stable",
			ChannelLabel: "正式版",
			LoggedIn:     true,
		},
		client:   cli,
		proxy:    proxy,
		imgCache: companionclient.NewMemoryImageCache(8 << 20),
		router:   r,
	}
}

func (h *fakeHost) ConnState() pagekit.ConnState                  { return h.connState }
func (h *fakeHost) Desktop() pagekit.DesktopSnapshot              { return h.desktop }
func (h *fakeHost) Client() *companionclient.Client               { return h.client }
func (h *fakeHost) MediaProxy() *companionclient.MediaProxy       { return h.proxy }
func (h *fakeHost) ImageCache() *companionclient.MemoryImageCache { return h.imgCache }
func (h *fakeHost) Window() *mygo.Window                          { return nil }
func (h *fakeHost) Router() *ui.Router                            { return h.router }
func (h *fakeHost) PushRoute(path string)                         { h.router.Push(path) }
func (h *fakeHost) Back()                                         { h.router.Back() }
func (h *fakeHost) SelectTab(pagekit.TabID)                       {}
func (h *fakeHost) RefreshStatus()                                {}
func (h *fakeHost) Unpair()                                       {}

func (h *fakeHost) FetchImage(ctx context.Context, path string) ([]byte, error) {
	if raw, ok := h.imgCache.Get(path); ok {
		return raw, nil
	}
	if h.client == nil {
		return nil, &companionclient.Error{Kind: companionclient.KindUnreachable}
	}
	raw, err := h.client.FetchBytes(ctx, path)
	if err != nil {
		return nil, err
	}
	h.imgCache.Put(path, raw)
	return raw, nil
}

func (h *fakeHost) PushWindow(title string, view func(c *ui.Context)) *mygo.Window {
	h.mu.Lock()
	h.pushedWins = append(h.pushedWins, pushedWinRecord{title: title, view: view})
	h.mu.Unlock()
	return nil
}

func (h *fakeHost) Update(fn func()) {
	if fn != nil {
		h.mu.Lock()
		h.pending = append(h.pending, fn)
		h.mu.Unlock()
	}
	if h.invalidate != nil {
		h.invalidate()
	}
}

func (h *fakeHost) drainUpdates() {
	for {
		h.mu.Lock()
		if len(h.pending) == 0 {
			h.mu.Unlock()
			return
		}
		batch := h.pending
		h.pending = nil
		h.mu.Unlock()
		for _, fn := range batch {
			fn()
		}
	}
}

func (h *fakeHost) SetTasksBadge(count int) {
	h.mu.Lock()
	h.tasksBadge = count
	h.mu.Unlock()
}

func (h *fakeHost) OpenExternal(rawURL string) error {
	h.mu.Lock()
	h.openedURLs = append(h.openedURLs, rawURL)
	h.mu.Unlock()
	return nil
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

func startFakeCompanionServer(t *testing.T, handler http.HandlerFunc) (*companionclient.Client, *companionclient.MediaProxy, func()) {
	t.Helper()
	cert, fp := sharedSyntheticTLSCert(t)

	srv := httptest.NewUnstartedServer(handler)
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
	cli, err := companionclient.NewClient(rec, "tok-test-12345678901234567890", "0.1.0-dev", "stable")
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
	cleanup := func() {
		_ = proxy.Close()
		cli.Close()
		srv.Close()
	}
	return cli, proxy, cleanup
}

func tinyPNG(col color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for y := 0; y < 16; y++ {
		for x := 0; x < 16; x++ {
			img.SetRGBA(x, y, col)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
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

func assertNoForbiddenEntries(t *testing.T, tt *ui.Tester) {
	t.Helper()
	forbidden := []string{"退出登录", "粘贴 Cookie", "删除订阅", "删除媒体", "退出电脑", "导入订阅", "导出订阅", "修改设置"}
	for _, txt := range tt.Texts() {
		for _, bad := range forbidden {
			if strings.Contains(txt, bad) {
				t.Fatalf("FR-MOB-025 violation: forbidden entry %q found in text %q", bad, txt)
			}
		}
	}
}

func saveShotIfRequested(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	dir := strings.TrimSpace(os.Getenv("TRACE_OPS_SHOTS_DIR"))
	if dir == "" {
		return
	}
	testutil.NoError(t, os.MkdirAll(dir, 0o755))
	f, err := os.Create(filepath.Join(dir, name+".png"))
	testutil.NoError(t, err)
	defer f.Close()
	testutil.NoError(t, png.Encode(f, tt.Image()))
}

func sampleSubscriptionsFixture() ([]companionapi.SubscriptionDTO, []companionapi.CheckPlanRowDTO, []companionapi.FeedItem) {
	subs := []companionapi.SubscriptionDTO{
		{
			ID:          "sub-1",
			Name:        "科技评测组",
			Note:        "数码与摄影双平台创作者",
			AvatarPath:  "/api/v1/avatars/bilibili/1001",
			PresetLabel: "完整存档",
			Tags:        []string{"scheduled_check", "cache_video", "cache_draw", "auto_record"},
			TagLabels:   []string{"定时检查", "自动缓存视频", "自动缓存图文", "开播录制"},
			CanAddLink:  true,
			Links: []companionapi.CustomLinkDTO{
				{Label: "个人主页", URL: "https://example.com/creator"},
			},
			Live:      true,
			Recording: false,
			Accounts: []companionapi.SubscriptionAccountDTO{
				// Deliberately unsorted to verify fixed site order (B站 -> 抖音 -> 微博 -> X).
				{
					SubID: "sub-1", SubName: "科技评测组", Site: "x", UID: "x-9", UniqueID: "tech_x",
					Name: "TechX", TotalWorks: 42, CachedWorks: 10, LiveSupported: false,
				},
				{
					SubID: "sub-1", SubName: "科技评测组", Site: "weibo", UID: "wb-7",
					Name: "科技评测微博", TotalWorks: 88, CachedWorks: 20, LiveSupported: false,
				},
				{
					SubID: "sub-1", SubName: "科技评测组", Site: "douyin", UID: "dy-5", UniqueID: "tech_dy",
					Name: "科技评测抖音", TotalWorks: 64, CachedWorks: 30,
					LiveSupported: true, LiveStatus: 1, LiveTitle: "新品开箱直播", Recording: true, RecordingKey: "rec-dy-5",
					QualityName: "原画", Codec: "AVC",
				},
				{
					SubID: "sub-1", SubName: "科技评测组", Site: "bilibili", UID: "1001",
					Name: "科技评测B站", TotalWorks: 120, CachedWorks: 95,
					LiveSupported: true, LiveStatus: 1, LiveTitle: "周末答疑直播", Recording: false,
				},
			},
		},
		{
			ID:          "sub-2",
			Name:        "插画记录",
			PresetLabel: "追更并保存",
			TagLabels:   []string{"定时检查", "自动缓存图文"},
			Live:        true,
			Recording:   true,
			Accounts: []companionapi.SubscriptionAccountDTO{
				{
					SubID: "sub-2", SubName: "插画记录", Site: "bilibili", UID: "2002",
					Name: "插画师B站", TotalWorks: 50, CachedWorks: 40,
					LiveSupported: true, LiveStatus: 1, Recording: true, RecordingKey: "rec-b-2002",
				},
			},
		},
	}

	now := time.Now().UTC()
	plan := []companionapi.CheckPlanRowDTO{
		{
			SubID: "sub-1", SubName: "科技评测组", Site: "bilibili", UID: "1001", Name: "科技评测B站",
			AutoRecord: true, LastCheckedAt: now.Add(-20 * time.Minute).Format(time.RFC3339),
			LastKind: "ok", Plan: "每小时", NextAt: now.Add(40 * time.Minute).Format(time.RFC3339),
			LiveCheckedAt: now.Add(-2 * time.Minute).Format(time.RFC3339), LiveEverySec: 180,
		},
		{
			SubID: "sub-1", SubName: "科技评测组", Site: "weibo", UID: "wb-7", Name: "科技评测微博",
			LastCheckedAt: now.Add(-30 * time.Minute).Format(time.RFC3339),
			LastKind:      "ok", Plan: "每 2 小时", NextAt: now.Add(90 * time.Minute).Format(time.RFC3339),
			LiveNote: "微博直播暂不支持录制",
		},
		{
			SubID: "sub-1", SubName: "科技评测组", Site: "x", UID: "x-9", Name: "TechX",
			Plan: "每 2 小时", AfterBackoff: true, NextAt: now.Add(2 * time.Hour).Format(time.RFC3339),
			LiveNote: "X 直播与 Spaces 暂不支持录制",
		},
	}

	feed := []companionapi.FeedItem{
		{
			FeedKey:        "f-1",
			ItemKey:        "bilibili:video:BV1TEST",
			Site:           "bilibili",
			Kind:           "video",
			AuthorUID:      "1001",
			AuthorName:     "科技评测B站",
			SubID:          "sub-1",
			SubName:        "科技评测组",
			Title:          "旗舰相机夜拍实测",
			Text:           "对比三款机型夜景动态范围与防抖表现。",
			PubTs:          now.Add(-2 * time.Hour).Unix(),
			Duration:       625,
			CoverRelPath:   "cover.jpg",
			VideoRelPath:   "video.mp4",
			QualitySummary: "4K · AVC",
		},
		{
			FeedKey:    "f-2",
			ItemKey:    "weibo:dynamic:500001",
			Site:       "weibo",
			Kind:       "dynamic",
			AuthorUID:  "wb-7",
			AuthorName: "科技评测微博",
			SubID:      "sub-1",
			SubName:    "科技评测组",
			Title:      "实拍样张合集",
			Text:       "附带无水印原图，点开可双指缩放查看。",
			PubTs:      now.Add(-5 * time.Hour).Unix(),
			Images: []companionapi.FeedImage{
				{Path: "images/01.jpg", NoWatermark: "images/01_nowm.jpg"},
				{Path: "images/02.jpg"},
			},
		},
	}
	return subs, plan, feed
}

func TestSubscriptionsAllSegmentsDetailControlsAndErrors(t *testing.T) {
	subs, plan, feed := sampleSubscriptionsFixture()
	pngData := tinyPNG(color.RGBA{R: 26, G: 115, B: 232, A: 255})

	var (
		mu              sync.Mutex
		checkAllCalls   int
		checkSubIDs     []string
		checkAcctReqs   []companionapi.CheckAccountRequest
		checkCancelHit  int
		liveStartReqs   []string
		liveStopKeys    []string
		extraLiveChecks atomic.Int32
		nextCheckErr    *companionapi.ErrorDetail
		nextCheckStatus int
	)

	cli, proxy, cleanup := startFakeCompanionServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == companionapi.PathSubscriptions:
			_ = json.NewEncoder(w).Encode(companionapi.SubscriptionsResponse{Items: subs})
		case r.Method == http.MethodGet && r.URL.Path == companionapi.PathSubscriptionsAccounts:
			var all []companionapi.SubscriptionAccountDTO
			for _, s := range subs {
				all = append(all, s.Accounts...)
			}
			_ = json.NewEncoder(w).Encode(companionapi.AllAccountsResponse{Items: all})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, companionapi.PathSubscriptionsPrefix):
			id := strings.TrimPrefix(r.URL.Path, companionapi.PathSubscriptionsPrefix)
			for _, s := range subs {
				if s.ID == id {
					_ = json.NewEncoder(w).Encode(companionapi.SubscriptionDetailResponse{Subscription: s})
					return
				}
			}
			http.NotFound(w, r)
		case r.Method == http.MethodGet && r.URL.Path == companionapi.PathFeed:
			_ = json.NewEncoder(w).Encode(companionapi.FeedPageResponse{Items: feed})
		case r.Method == http.MethodGet && r.URL.Path == companionapi.PathChecksPlan:
			_ = json.NewEncoder(w).Encode(companionapi.CheckPlanResponse{Items: plan, Status: "下一轮定时检查：今天 22:00"})
		case r.Method == http.MethodPost && r.URL.Path == companionapi.PathChecks:
			var req companionapi.CheckRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if nextCheckErr != nil {
				st := nextCheckStatus
				ed := *nextCheckErr
				nextCheckErr = nil
				mu.Unlock()
				w.WriteHeader(st)
				_ = json.NewEncoder(w).Encode(companionapi.ErrorBody{Error: ed})
				return
			}
			if len(req.SubIDs) == 0 {
				checkAllCalls++
			} else {
				checkSubIDs = append(checkSubIDs, req.SubIDs...)
			}
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true, Message: "正在检查 1 / 3"})
		case r.Method == http.MethodPost && r.URL.Path == companionapi.PathChecksAccount:
			var req companionapi.CheckAccountRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			if nextCheckErr != nil {
				st := nextCheckStatus
				ed := *nextCheckErr
				nextCheckErr = nil
				mu.Unlock()
				w.WriteHeader(st)
				_ = json.NewEncoder(w).Encode(companionapi.ErrorBody{Error: ed})
				return
			}
			checkAcctReqs = append(checkAcctReqs, req)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true, Message: "已开始检查该账号"})
		case r.Method == http.MethodPost && r.URL.Path == companionapi.PathChecksCancel:
			mu.Lock()
			checkCancelHit++
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(companionapi.ActionResponse{OK: true, Message: "已取消检查更新"})
		case r.Method == http.MethodPost && r.URL.Path == companionapi.PathLiveStart:
			var req companionapi.StartLiveRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			liveStartReqs = append(liveStartReqs, req.AccountKey)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(companionapi.LiveRecordingDTO{RecordingKey: "rec-new-1", AccountKey: req.AccountKey, Recording: true})
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, companionapi.PathLiveRecordingsPrefix) && strings.HasSuffix(r.URL.Path, "/stop"):
			key := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, companionapi.PathLiveRecordingsPrefix), "/stop")
			mu.Lock()
			liveStopKeys = append(liveStopKeys, key)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(companionapi.LiveRecordingDTO{RecordingKey: key, Recording: false})
		case strings.HasPrefix(r.URL.Path, companionapi.PathAvatarPrefix), strings.HasPrefix(r.URL.Path, companionapi.PathMediaPrefix):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write(pngData)
		default:
			if strings.Contains(r.URL.Path, "live/status") {
				extraLiveChecks.Add(1)
			}
			http.NotFound(w, r)
		}
	})
	defer cleanup()

	host := newFakeHost(cli, proxy)
	pg := New()
	pg.RefreshThrottle = 20 * time.Millisecond

	notify := make(chan struct{}, 64)
	host.invalidate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	viewFn := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		pg.View(c, host)
	}
	tt := newMobileTester(viewFn, 412, 915)
	pumpUntil := func(cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			host.drainUpdates()
			tt.Frame()
			if cond() {
				host.drainUpdates()
				tt.Frame()
				return
			}
			select {
			case <-notify:
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatalf("condition timed out; texts=%v", tt.Texts())
	}

	pg.OnConnected(host)
	pumpUntil(func() bool { return pg.subsLoaded && pg.accountsLoaded && pg.planLoaded })

	// 1. 全部订阅 segment: avatar grid + live/recording badges.
	for _, want := range []string{"全部订阅", "全部账号", "检查计划", "科技评测组", "插画记录", "直播", "录制中"} {
		if !tt.HasText(want) {
			t.Fatalf("全部订阅 missing %q; got %v", want, tt.Texts())
		}
	}
	assertNoHorizontalOverflow(t, tt, 412)
	assertNoForbiddenEntries(t, tt)
	saveShotIfRequested(t, tt, "subs-grid-412x915")

	// 2. 全部账号 segment: fixed site order B站 -> 抖音 -> 微博 -> X & works/cached counts.
	pg.activeSeg = segAllAccounts
	tt.Frame()
	texts := tt.Texts()
	idxB := indexContaining(texts, "B 站（2）")
	idxD := indexContaining(texts, "抖音（1）")
	idxW := indexContaining(texts, "微博（1）")
	idxX := indexContaining(texts, "X（1）")
	if !(idxB >= 0 && idxB < idxD && idxD < idxW && idxW < idxX) {
		t.Fatalf("expected fixed site order B站->抖音->微博->X, got indices B=%d D=%d W=%d X=%d texts=%v", idxB, idxD, idxW, idxX, texts)
	}
	for _, want := range []string{"作品 120 · 已缓存 95", "微博 88 · 已缓存 20", "帖子 42 · 已缓存 10"} {
		if !tt.HasText(want) {
			t.Fatalf("全部账号 missing works count %q", want)
		}
	}
	assertNoHorizontalOverflow(t, tt, 412)
	assertNoForbiddenEntries(t, tt)
	saveShotIfRequested(t, tt, "subs-accounts-412x915")
	testutil.NoError(t, tt.Click("筛选站点：微博"))
	tt.Frame()
	if !tt.HasText("1 个账号") || !tt.HasText("微博（1）") || tt.HasText("B 站（2）") {
		t.Fatalf("account rows did not follow the site filter: %v", tt.Texts())
	}
	testutil.NoError(t, tt.Click("筛选站点：全部"))
	tt.Frame()
	if !tt.HasText("5 个账号") || !tt.HasText("B 站（2）") {
		t.Fatal("clearing account filter did not restore all rows")
	}

	// 3. 检查计划 segment: schedule, "检查全部", per-row "检查", top summary states Weibo/X unsupported without repeating per-card notices (DEC-100).
	pg.activeSeg = segCheckPlan
	tt.Frame()
	for _, want := range []string{"检查全部", "微博与 X 暂不支持直播录制", "退避后"} {
		if !tt.HasText(want) {
			t.Fatalf("检查计划 missing %q; got %v", want, tt.Texts())
		}
	}
	for _, redundant := range []string{"微博直播暂不支持录制", "X 直播与 Spaces 暂不支持录制"} {
		if tt.HasText(redundant) {
			t.Fatalf("检查计划 should not repeat per-card %q (DEC-100); got %v", redundant, tt.Texts())
		}
	}
	assertNoHorizontalOverflow(t, tt, 412)
	saveShotIfRequested(t, tt, "subs-plan-412x915")

	// Click "检查全部" -> starts check + shows live progress banner with "取消".
	testutil.NoError(t, tt.Click("检查全部订阅"))
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return checkAllCalls == 1
	})
	pg.OnEvent(host, companionclient.EventFrame{
		Type:    companionapi.EventSubsCheck,
		Message: "progress:正在检查 2 / 3（科技评测B站）",
	})
	tt.Frame()
	if !tt.HasText("正在检查 2 / 3") {
		t.Fatalf("expected live check progress banner, got %v", tt.Texts())
	}
	testutil.NoError(t, tt.Click("取消检查更新"))
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return checkCancelHit == 1 && !pg.checking
	})

	// Per-row "检查" + honest auth_required error ("请先在电脑上登录微博").
	mu.Lock()
	nextCheckStatus = http.StatusPreconditionFailed
	nextCheckErr = &companionapi.ErrorDetail{Code: companionapi.CodeAuthRequired, Site: "weibo", Message: "请先在电脑上登录微博"}
	mu.Unlock()
	testutil.NoError(t, tt.Click("检查账号：科技评测微博"))
	pumpUntil(func() bool { return strings.Contains(pg.actionErr, "请先在电脑上登录微博") })
	if !tt.HasText("请先在电脑上登录微博") {
		t.Fatalf("expected auth_required message on screen, got %v", tt.Texts())
	}

	// Verify risk_control and rate_limited via WS subs:check events.
	pg.OnEvent(host, companionclient.EventFrame{
		Type:    companionapi.EventSubsCheck,
		Site:    "douyin",
		State:   companionapi.CodeRiskControl,
		Message: "触发抖音风控，已暂停检查",
	})
	tt.Frame()
	if !tt.HasText("触发抖音风控") {
		t.Fatalf("expected risk_control error, got %v", tt.Texts())
	}
	pg.OnEvent(host, companionclient.EventFrame{
		Type:    companionapi.EventSubsCheck,
		Site:    "x",
		State:   companionapi.CodeRateLimited,
		Message: "X 触发限流，请稍后再试",
	})
	tt.Frame()
	if !tt.HasText("X 触发限流") {
		t.Fatalf("expected rate_limited error, got %v", tt.Texts())
	}

	// Normal per-row account check succeeds.
	testutil.NoError(t, tt.Click("检查账号：科技评测B站"))
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(checkAcctReqs) == 1
	})
	pg.OnEvent(host, companionclient.EventFrame{Type: companionapi.EventSubsCheck, State: "done", Message: "检查完成"})
	tt.Frame()

	// 4. Open Subscription Detail from 全部订阅 grid.
	pg.activeSeg = segAllSubs
	tt.Frame()
	testutil.NoError(t, tt.Click("打开订阅：科技评测组"))
	pumpUntil(func() bool { return pg.detailSub != nil && len(pg.detailFeed) == 2 })
	settleAnim(tt)

	// Verify header: preset, read-only capability tags, clickable custom link, content feed.
	for _, want := range []string{"追踪：完整存档", "定时检查", "自动缓存视频", "开播录制", "个人主页", "旗舰相机夜拍实测", "实拍样张合集"} {
		if !tt.HasText(want) {
			t.Fatalf("detail content missing %q; got %v", want, tt.Texts())
		}
	}
	assertNoHorizontalOverflow(t, tt, 412)
	assertNoForbiddenEntries(t, tt)
	saveShotIfRequested(t, tt, "subs-detail-content-412x915")

	testutil.NoError(t, tt.Click("添加自定义链接"))
	settleAnim(tt)
	if _, ok := tt.Find("链接地址"); !ok {
		t.Fatal("missing URL input")
	}
	saveShotIfRequested(t, tt, "subs-add-link-412x915")
	testutil.NoError(t, tt.Click("取消添加链接"))
	settleAnim(tt)
	// Tap custom external link -> calls Host.OpenExternal.
	testutil.NoError(t, tt.Click("打开外部链接：个人主页"))
	host.mu.Lock()
	gotURLs := append([]string(nil), host.openedURLs...)
	host.mu.Unlock()
	if len(gotURLs) != 1 || gotURLs[0] != "https://example.com/creator" {
		t.Fatalf("expected OpenExternal(https://example.com/creator), got %v", gotURLs)
	}

	// Tap "⋯" -> "检查更新" calls POST /api/v1/checks with subIds:[sub-1].
	testutil.NoError(t, tt.Click("订阅更多操作"))
	settleAnim(tt)
	testutil.NoError(t, tt.Click("检查更新"))
	settleAnim(tt)
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(checkSubIDs) == 1 && checkSubIDs[0] == "sub-1"
	})
	pg.OnEvent(host, companionclient.EventFrame{Type: companionapi.EventSubsCheck, State: "done"})
	tt.Frame()

	// Tap video & image in detail Content tab -> calls Host.PushWindow.
	testutil.NoError(t, tt.Click("播放视频：旗舰相机夜拍实测"))
	testutil.NoError(t, tt.Click("查看大图 1/2"))
	host.mu.Lock()
	winCount := len(host.pushedWins)
	imgWin := host.pushedWins[winCount-1]
	host.mu.Unlock()
	if winCount != 2 {
		t.Fatalf("expected 2 PushWindow calls (video + image), got %d", winCount)
	}
	imgTT := newMobileTester(imgWin.view, 412, 915)
	if !imgTT.HasText("1 / 2") || !imgTT.HasText("查看原图") || !imgTT.HasText("无水印") {
		t.Fatalf("expected zoomable image viewer controls, got %v", imgTT.Texts())
	}
	closeInfo, ok := imgTT.Access("关闭看图")
	if !ok {
		t.Fatalf("expected 关闭看图 button in image viewer")
	}
	// Guard against blank close-button icon regression: the inner center of the
	// circular dark glass button must contain bright white vector strokes.
	imgFrame := imgTT.Image()
	inset := 10
	x0 := int(closeInfo.Bounds.X) + inset
	y0 := int(closeInfo.Bounds.Y) + inset
	x1 := int(closeInfo.Bounds.X+closeInfo.Bounds.W) - inset
	y1 := int(closeInfo.Bounds.Y+closeInfo.Bounds.H) - inset
	brightClosePx := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			r, g, b, _ := imgFrame.At(x, y).RGBA()
			if r>>8 > 170 && g>>8 > 170 && b>>8 > 170 {
				brightClosePx++
			}
		}
	}
	if brightClosePx < 10 {
		t.Fatalf("expected visible close icon strokes inside 关闭看图 button bounds %+v, got %d bright pixels", closeInfo.Bounds, brightClosePx)
	}
	// Hardware Back closes the subscriptions image viewer and unregisters its child window.
	imgTT.Key(0, ui.KeyBack)
	imgTT.Frame()
	if imgTT.HasText("1 / 2") {
		t.Fatalf("expected subscriptions image viewer closed after KeyBack")
	}
	pg.childMu.Lock()
	remainingChildWins := len(pg.activeChildClosers)
	pg.childMu.Unlock()
	if remainingChildWins != 0 {
		t.Fatalf("expected 0 remaining activeChildClosers after KeyBack, got %d", remainingChildWins)
	}

	// 5. Switch detail to "账号": verify last-known live status (zero extra queries),
	// "开始录制" on B站, "停止录制" on 抖音, and ZERO recording buttons on Weibo & X!
	pg.detailTab = detailTabAccounts
	tt.Frame()
	if extraLiveChecks.Load() != 0 {
		t.Fatalf("expected zero extra live status queries, got %d", extraLiveChecks.Load())
	}
	if _, ok := tt.Find("开始录制：科技评测B站"); !ok {
		t.Fatalf("expected 开始录制 button for live B站 account")
	}
	if _, ok := tt.Find("停止录制：科技评测抖音"); !ok {
		t.Fatalf("expected 停止录制 button for recording 抖音 account")
	}
	for _, forbiddenBtn := range []string{"开始录制：科技评测微博", "停止录制：科技评测微博", "开始录制：TechX", "停止录制：TechX"} {
		if _, ok := tt.Find(forbiddenBtn); ok {
			t.Fatalf("FR-MOB-021 violation: Weibo/X must NOT show recording button %q", forbiddenBtn)
		}
	}
	assertNoHorizontalOverflow(t, tt, 412)
	assertNoForbiddenEntries(t, tt)
	saveShotIfRequested(t, tt, "subs-detail-accounts-412x915")

	// Trigger live start on B站 and live stop on 抖音.
	testutil.NoError(t, tt.Click("开始录制：科技评测B站"))
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(liveStartReqs) == 1 && liveStartReqs[0] == "bilibili:1001" && pg.busyLiveKey == ""
	})
	testutil.NoError(t, tt.Click("停止录制：科技评测抖音"))
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(liveStopKeys) == 1 && liveStopKeys[0] == "rec-dy-5" && pg.busyLiveKey == ""
	})

	// 6. Responsive widths 360x800, 412x915, 800x1280 with zero overflow.
	rTT := newMobileTester(viewFn, 360, 800)
	for _, sz := range [][2]int{{360, 800}, {412, 915}, {800, 1280}} {
		host.router = ui.NewRouter("/")
		host.router.SystemStack = true
		host.router.Transition = ui.TransitionNone
		for _, seg := range []int{segAllSubs, segAllAccounts, segCheckPlan} {
			pg.activeSeg = seg
			rTT.SetSize(sz[0], sz[1])
			settleAnim(rTT)
			assertNoHorizontalOverflow(t, rTT, sz[0])
			assertNoForbiddenEntries(t, rTT)
		}
		host.router = ui.NewRouter("/sub/sub-1")
		host.router.SystemStack = true
		host.router.Transition = ui.TransitionNone
		pg.detailTab = detailTabContent
		rTT.SetSize(sz[0], sz[1])
		settleAnim(rTT)
		assertNoHorizontalOverflow(t, rTT, sz[0])
		if sz[0] == 360 {
			saveShotIfRequested(t, rTT, "subs-detail-360x800")
		}
		if sz[0] == 800 {
			saveShotIfRequested(t, rTT, "subs-detail-800x1280")
		}
		pg.detailTab = detailTabAccounts
		rTT.Frame()
		assertNoHorizontalOverflow(t, rTT, sz[0])
	}

	// 7. OnDisconnected clears all in-memory state & bitmaps.
	pg.OnDisconnected()
	if len(pg.subs) != 0 || len(pg.accounts) != 0 || len(pg.plan) != 0 || pg.detailSub != nil || len(pg.detailFeed) != 0 {
		t.Fatal("expected OnDisconnected to clear all in-memory subscription data")
	}
	pg.imgMu.Lock()
	bmLen := len(pg.bitmaps)
	pg.imgMu.Unlock()
	if bmLen != 0 {
		t.Fatalf("expected OnDisconnected to clear all bitmaps, got %d", bmLen)
	}
}

func TestLookupBitmapFailureCooldownNoRequestStorm(t *testing.T) {
	var hits atomic.Int32
	cli, proxy, cleanup := startFakeCompanionServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case companionapi.PathSubscriptions:
			_ = json.NewEncoder(w).Encode(companionapi.SubscriptionsResponse{
				Items: []companionapi.SubscriptionDTO{
					{ID: "sub-404", Name: "缺失头像订阅", AvatarPath: "/api/v1/avatars/bilibili/missing"},
				},
			})
		case companionapi.PathSubscriptionsAccounts:
			_ = json.NewEncoder(w).Encode(companionapi.AllAccountsResponse{})
		case companionapi.PathChecksPlan:
			_ = json.NewEncoder(w).Encode(companionapi.CheckPlanResponse{})
		case "/api/v1/avatars/bilibili/missing":
			hits.Add(1)
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	defer cleanup()

	host := newFakeHost(cli, proxy)
	pg := New()
	viewFn := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		pg.View(c, host)
	}
	tt := newMobileTester(viewFn, 412, 915)
	pg.OnConnected(host)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		host.drainUpdates()
		tt.Frame()
		if pg.subsLoaded && hits.Load() >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Render 10 consecutive frames after the 404 failure: cooldown must prevent any storm.
	time.Sleep(40 * time.Millisecond)
	host.drainUpdates()
	for i := 0; i < 10; i++ {
		tt.Frame()
	}
	time.Sleep(40 * time.Millisecond)
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected exactly 1 HTTP request for 404 avatar under failure cooldown, got %d", got)
	}
	pg.OnDisconnected()
	pg.imgMu.Lock()
	failLen := len(pg.imgFailUntil)
	pg.imgMu.Unlock()
	if failLen != 0 {
		t.Fatalf("expected OnDisconnected to clear imgFailUntil, got %d", failLen)
	}
}

func TestVideoPlaybackErrorClassificationAndChildWindowCleanup(t *testing.T) {
	t.Parallel()
	// Network/stream error must NOT be mislabeled as unsupported codec.
	unsup, playErr := classifyVideoPlaybackError("AVC", videoplayer.State{Error: "network timeout reading stream"})
	if unsup != "" || !strings.Contains(playErr, "network timeout") {
		t.Fatalf("expected honest playback error for network timeout, got unsup=%q playErr=%q", unsup, playErr)
	}

	// Codec/decoder error reports unsupported codec honestly.
	unsup, playErr = classifyVideoPlaybackError("AV1", videoplayer.State{Error: "MediaCodec decoder unsupported"})
	if unsup != "这台手机不能播放 AV1 视频" || playErr != "" {
		t.Fatalf("expected AV1 unsupported codec message, got unsup=%q playErr=%q", unsup, playErr)
	}

	// Ready with Width==0 && Height==0 (Android MediaPlayer silent video drop) reports unsupported codec.
	unsup, playErr = classifyVideoPlaybackError("HEVC", videoplayer.State{Ready: true, Width: 0, Height: 0})
	if unsup != "这台手机不能播放 HEVC 视频" || playErr != "" {
		t.Fatalf("expected HEVC unsupported codec message on 0x0 ready, got unsup=%q playErr=%q", unsup, playErr)
	}

	// Multiple open child windows (image viewer + video player) are all tracked and cleaned up on OnDisconnected.
	pg := New()
	var cleaned atomic.Int32
	id1 := pg.registerChildWindow(func() { cleaned.Add(1) })
	id2 := pg.registerChildWindow(func() { cleaned.Add(1) })
	if id1 == 0 || id2 == 0 || id1 == id2 {
		t.Fatalf("expected distinct child window IDs, got %d and %d", id1, id2)
	}
	pg.OnDisconnected()
	if cleaned.Load() != 2 {
		t.Fatalf("expected OnDisconnected to close all 2 child windows, got %d", cleaned.Load())
	}
	pg.childMu.Lock()
	remaining := len(pg.activeChildClosers)
	pg.childMu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected empty activeChildClosers after disconnect, got %d", remaining)
	}
}

func TestLeavingDetailClearsStateAndStopsStalePollingAndPreservesSameSiteOrder(t *testing.T) {
	var detailSubHits, feedHits atomic.Int32
	sub := companionapi.SubscriptionDTO{
		ID:   "sub-order",
		Name: "双B站号测试",
		Accounts: []companionapi.SubscriptionAccountDTO{
			{SubID: "sub-order", Site: "weibo", UID: "w1", Name: "微博号"},
			{SubID: "sub-order", Site: "bilibili", UID: "b2", Name: "Zebra主号", LiveSupported: true},
			{SubID: "sub-order", Site: "bilibili", UID: "b1", Name: "Alpha小号", LiveSupported: true},
		},
	}

	cli, proxy, cleanup := startFakeCompanionServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == companionapi.PathSubscriptions:
			_ = json.NewEncoder(w).Encode(companionapi.SubscriptionsResponse{Items: []companionapi.SubscriptionDTO{sub}})
		case r.URL.Path == companionapi.PathSubscriptionsAccounts:
			_ = json.NewEncoder(w).Encode(companionapi.AllAccountsResponse{Items: sub.Accounts})
		case r.URL.Path == companionapi.PathChecksPlan:
			_ = json.NewEncoder(w).Encode(companionapi.CheckPlanResponse{})
		case r.URL.Path == companionapi.SubscriptionPath("sub-order"):
			detailSubHits.Add(1)
			_ = json.NewEncoder(w).Encode(companionapi.SubscriptionDetailResponse{Subscription: sub})
		case r.URL.Path == companionapi.PathFeed:
			feedHits.Add(1)
			_ = json.NewEncoder(w).Encode(companionapi.FeedPageResponse{})
		default:
			http.NotFound(w, r)
		}
	})
	defer cleanup()

	host := newFakeHost(cli, proxy)
	pg := New()
	pg.RefreshThrottle = 10 * time.Millisecond
	viewFn := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		pg.View(c, host)
	}
	tt := newMobileTester(viewFn, 412, 915)
	pg.OnConnected(host)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		host.drainUpdates()
		tt.Frame()
		if pg.subsLoaded {
			host.drainUpdates()
			tt.Frame()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Open detail and verify same-site accounts preserve original order [Zebra主号, Alpha小号] (DEC-071).
	testutil.NoError(t, tt.Click("打开订阅：双B站号测试"))
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		host.drainUpdates()
		tt.Frame()
		if detailSubHits.Load() >= 1 && pg.detailSub != nil && len(pg.detailSub.Accounts) == 3 {
			host.drainUpdates()
			tt.Frame()
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	settleAnim(tt)
	if pg.detailSub.Accounts[0].Name != "Zebra主号" || pg.detailSub.Accounts[1].Name != "Alpha小号" || pg.detailSub.Accounts[2].Site != "weibo" {
		t.Fatalf("expected B站 original order preserved before Weibo, got %+v", pg.detailSub.Accounts)
	}

	// Navigate back and settle transition -> detailSubID must be cleared.
	host.Back()
	settleAnim(tt)
	host.drainUpdates()
	tt.Frame()
	if pg.detailSubID != "" || pg.detailSub != nil {
		t.Fatalf("expected detail state cleared after returning to root, got id=%q sub=%v", pg.detailSubID, pg.detailSub)
	}

	beforeSub := detailSubHits.Load()
	beforeFeed := feedHits.Load()
	// Fire WS events after returning to root: ZERO stale detail/feed fetches must occur.
	pg.OnEvent(host, companionclient.EventFrame{Type: companionapi.EventSubsChanged})
	pg.OnEvent(host, companionclient.EventFrame{Type: companionapi.EventFeedChanged})
	time.Sleep(60 * time.Millisecond)
	host.drainUpdates()
	if detailSubHits.Load() != beforeSub || feedHits.Load() != beforeFeed {
		t.Fatalf("stale detail polling occurred after leaving detail: subHits %d->%d feedHits %d->%d",
			beforeSub, detailSubHits.Load(), beforeFeed, feedHits.Load())
	}
	pg.OnDisconnected()
}

// UI tests in this package run serially because pages/subscriptions uses
// MyGo v0.10.0 PullToRefresh, which writes an unprotected package-global hook
// (ui/refresh.go:45 refreshPainter).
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

func indexContaining(items []string, sub string) int {
	for i, s := range items {
		if strings.Contains(s, sub) {
			return i
		}
	}
	return -1
}

func TestSubscriptionTagsEditorPresetsDependencyWarningAndSave(t *testing.T) {
	subs, plan, feed := sampleSubscriptionsFixture()
	var (
		mu         sync.Mutex
		savedSubID string
		savedTags  []string
		putCalls   int
	)
	cli, proxy, cleanup := startFakeCompanionServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == companionapi.PathSubscriptions:
			_ = json.NewEncoder(w).Encode(companionapi.SubscriptionsResponse{Items: subs})
		case r.Method == http.MethodGet && r.URL.Path == companionapi.PathSubscriptionsAccounts:
			_ = json.NewEncoder(w).Encode(companionapi.AllAccountsResponse{})
		case r.Method == http.MethodGet && r.URL.Path == companionapi.PathChecksPlan:
			_ = json.NewEncoder(w).Encode(companionapi.CheckPlanResponse{Items: plan})
		case r.Method == http.MethodGet && r.URL.Path == companionapi.SubscriptionPath("sub-1"):
			_ = json.NewEncoder(w).Encode(companionapi.SubscriptionDetailResponse{Subscription: subs[0]})
		case r.Method == http.MethodGet && r.URL.Path == companionapi.PathFeed:
			_ = json.NewEncoder(w).Encode(companionapi.FeedPageResponse{Items: feed})
		case r.Method == http.MethodPut && r.URL.Path == companionapi.SubscriptionTagsPath("sub-1"):
			var req companionapi.UpdateSubscriptionTagsRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			putCalls++
			savedSubID = "sub-1"
			savedTags = append([]string(nil), req.Tags...)
			updated := subs[0]
			updated.Tags = savedTags
			updated.PresetLabel = mobilePresetLabelForTags(savedTags)
			updated.TagLabels = mobileTagLabels(savedTags)
			subs[0] = updated
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(companionapi.SubscriptionDetailResponse{Subscription: updated})
		default:
			http.NotFound(w, r)
		}
	})
	defer cleanup()

	host := newFakeHost(cli, proxy)
	pg := New()
	notify := make(chan struct{}, 32)
	host.invalidate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}
	viewFn := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		pg.View(c, host)
	}
	tt := newMobileTester(viewFn, 412, 915)
	pumpUntil := func(cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			host.drainUpdates()
			tt.Frame()
			if cond() {
				host.drainUpdates()
				tt.Frame()
				return
			}
			select {
			case <-notify:
			case <-time.After(10 * time.Millisecond):
			}
		}
		t.Fatalf("condition timed out; texts=%v", tt.Texts())
	}

	pg.OnConnected(host)
	pumpUntil(func() bool { return pg.subsLoaded })
	testutil.NoError(t, tt.Click("打开订阅：科技评测组"))
	pumpUntil(func() bool { return pg.detailSub != nil })
	settleAnim(tt)

	// Open tags editor sheet (DEC-100: no standalone 开播录制 overlay toggle; full_archive includes auto_record).
	if err := tt.Click("编辑订阅缓存标签"); err != nil {
		t.Fatalf("click edit tags: %v", err)
	}
	settleAnim(tt)
	for _, want := range []string{"编辑缓存标签", "完整存档", "追更并保存", "只看新动态", "仅手动"} {
		if !tt.HasText(want) {
			t.Fatalf("tags sheet missing %q; texts=%v", want, tt.Texts())
		}
	}
	if _, ok := tt.Find("开关开播录制"); ok {
		t.Fatal("standalone 开播录制 overlay switch should be removed (DEC-100)")
	}
	assertNoHorizontalOverflow(t, tt, 412)
	assertNoForbiddenEntries(t, tt)

	// Switching preset to 追更并保存 replaces all 7 tags cleanly (auto_record off).
	if err := tt.Click("选择追踪预设：追更并保存"); err != nil {
		t.Fatalf("click follow_cache preset: %v", err)
	}
	tt.Frame()
	if hasMobileTag(pg.tagsDraft, tagAutoRecord) {
		t.Fatalf("switching preset to follow_cache must drop auto_record (DEC-100), got %v", pg.tagsDraft)
	}

	// Expanding the 7 atomic tags exposes 开播录制 alongside all other capability tags.
	if err := tt.Click("展开或收起缓存能力细调"); err != nil {
		t.Fatalf("expand atomic tags: %v", err)
	}
	tt.Frame()
	if _, ok := tt.Find("切换标签：开播录制"); !ok {
		t.Fatal("expected 开播录制 toggle inside expanded 7 atomic tags")
	}
	if err := tt.Click("展开或收起缓存能力细调"); err != nil {
		t.Fatalf("collapse atomic tags: %v", err)
	}
	tt.Frame()

	// Simulate turning off scheduled_check while auto-cache is on -> gentle dependency warning + 1-tap fix!
	pg.tagsDraft = setMobileTag(pg.tagsDraft, tagScheduledCheck, false)
	tt.Frame()
	if !tt.HasText("仅在手动检查更新时才会自动缓存") {
		t.Fatalf("expected gentle dependency warning, texts=%v", tt.Texts())
	}
	saveShotIfRequested(t, tt, "subs-tags-editor-412x915")

	// Tap 1-tap fix "开启定时检查".
	if err := tt.Click("开启定时检查"); err != nil {
		t.Fatalf("click fix scheduled_check: %v", err)
	}
	tt.Frame()
	if hasAutoCacheWithoutScheduledCheck(pg.tagsDraft) {
		t.Fatalf("expected scheduled_check restored, got %v", pg.tagsDraft)
	}

	// Responsive check at 360x800 and 800x1280 while sheet open.
	for _, sz := range [][2]int{{360, 800}, {800, 1280}} {
		tt.SetSize(sz[0], sz[1])
		settleAnim(tt)
		assertNoHorizontalOverflow(t, tt, sz[0])
		assertNoForbiddenEntries(t, tt)
	}
	tt.SetSize(412, 915)
	settleAnim(tt)

	// Save changes -> PUT /api/v1/subscriptions/sub-1/tags.
	if err := tt.Click("保存订阅缓存标签"); err != nil {
		t.Fatalf("click save tags: %v", err)
	}
	pumpUntil(func() bool {
		mu.Lock()
		defer mu.Unlock()
		return putCalls == 1 && !pg.tagsSheetOpen
	})
	mu.Lock()
	gotID, gotTags := savedSubID, append([]string(nil), savedTags...)
	mu.Unlock()
	if gotID != "sub-1" || strings.Join(gotTags, ",") != "scheduled_check,cache_video,cache_draw" {
		t.Fatalf("unexpected PUT tags payload: id=%q tags=%v", gotID, gotTags)
	}
	if !tt.HasText("追踪：追更并保存") {
		t.Fatalf("expected detail header updated to 追更并保存, texts=%v", tt.Texts())
	}
	pg.OnDisconnected()
}

func TestSubscriptionsDetailSiteRichLinksAndOriginLinks(t *testing.T) {
	now := time.Now().Unix()
	cli, proxy, cleanup := startFakeCompanionServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	defer cleanup()

	host := newFakeHost(cli, proxy)
	pg := New()
	pg.detailSubID = "sub-rich"
	pg.detailSub = &companionapi.SubscriptionDTO{
		ID:   "sub-rich",
		Name: "多站富文本订阅",
		Accounts: []companionapi.SubscriptionAccountDTO{
			{Site: "weibo", UID: "500000101", Name: "合成微博博主"},
		},
	}
	pg.detailFeed = []companionapi.FeedItem{
		{
			ItemKey:    "weibo:dynamic:5009901",
			Site:       "weibo",
			Kind:       "dynamic",
			IsForward:  true,
			Title:      "外层长微博 #系统工程# //@合成转发者:赞同 $英伟达 NVDA$",
			Text:       "外层长微博 #系统工程# //@合成转发者:赞同 $英伟达 NVDA$ 参考 demo.ai 忽略 $10 to $20 a@b.com",
			PubTs:      now - 60,
			AuthorUID:  "500000101",
			AuthorName: "合成微博博主",
			Origin: &companionapi.ItemOriginDTO{
				Site:       "x",
				ID:         "1900000000000011",
				AuthorName: "原帖X作者",
				Text:       "原帖分析 $NVDA 与 @synth_origin #SynthTopic 忽略 $HOME/bin",
			},
		},
	}

	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		pg.renderDetailView(c, host, host.Router(), "多站富文本订阅")
	}, 412, 1200)
	tt.Frame()

	for _, forbidden := range []string{"打开正文链接：@b", "打开原内容链接：$HOME"} {
		if _, ok := tt.Find(forbidden); ok {
			t.Fatalf("subscription detail must not linkify negative boundary %q", forbidden)
		}
	}
	for _, lbl := range []string{
		"打开正文链接：demo.ai",
		"打开正文链接：#系统工程#",
		"打开正文链接：$英伟达 NVDA$",
		"打开正文链接：@合成转发者",
		"打开原内容链接：@synth_origin",
		"打开原内容链接：#SynthTopic",
		"打开原内容链接：$NVDA",
	} {
		if err := tt.Click(lbl); err != nil {
			t.Fatalf("Mobile subscription detail Click(%q) failed: %v", lbl, err)
		}
	}

	for _, sz := range [][2]int{{360, 1200}, {412, 1200}} {
		tt.SetSize(sz[0], sz[1])
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, sz[0])
	}

	host.mu.Lock()
	opened := append([]string(nil), host.openedURLs...)
	host.mu.Unlock()
	for _, wantURL := range []string{
		"https://demo.ai",
		"https://s.weibo.com/weibo?q=%23%E7%B3%BB%E7%BB%9F%E5%B7%A5%E7%A8%8B%23",
		"https://s.weibo.com/weibo?q=%24%E8%8B%B1%E4%BC%9F%E8%BE%BE+NVDA%24",
		"https://weibo.com/n/%E5%90%88%E6%88%90%E8%BD%AC%E5%8F%91%E8%80%85",
		"https://x.com/synth_origin",
		"https://x.com/hashtag/SynthTopic",
		"https://x.com/search?q=%24NVDA&src=cashtag_click",
	} {
		found := false
		for _, u := range opened {
			if u == wantURL {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("expected OpenExternal(%q), got %v", wantURL, opened)
		}
	}
	pg.OnDisconnected()
}

func assertSubRectInside(t *testing.T, childLabel string, child, parent ui.Rect) {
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

func TestSubscriptionsDetailNestedOriginMediaAndDepthCap(t *testing.T) {
	cli, proxy, cleanup := startFakeCompanionServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})
	defer cleanup()
	host := newFakeHost(cli, proxy)

	now := time.Date(2026, 12, 13, 13, 0, 0, 0, time.UTC).Unix()

	rtNestedImg := companionapi.FeedItem{
		ItemKey:      "x:dynamic:1900000000000422201",
		Site:         "x",
		Kind:         "dynamic",
		IsForward:    true,
		Title:        "RT @sub_mid: 订阅中间评语",
		Text:         "RT @sub_mid: 订阅中间评语",
		PubTs:        now - 60,
		AuthorUID:    "u-sub-rt",
		AuthorName:   "订阅转发者",
		VideoRelPath: "images/02.mp4", // GIF NotePage video; must not create duplicate video card
		NotePages: []companionapi.NotePageDTO{
			{Index: 1, Kind: "image", FromOrigin: true, FromNestedOrigin: true, Image: "images/01.png", Width: 600, Height: 800},
			{Index: 2, Kind: "video", GIF: true, FromOrigin: true, FromNestedOrigin: true, Image: "images/02.png", Video: "images/02.mp4", Width: 360, Height: 360, Duration: 3},
		},
		Images: []companionapi.FeedImage{
			{Path: "images/01.png", FromOrigin: true, FromNestedOrigin: true},
			{Path: "images/02.png", Motion: "images/02.mp4", GIF: true, FromOrigin: true, FromNestedOrigin: true},
		},
		Origin: &companionapi.ItemOriginDTO{
			Site:           "x",
			ID:             "1900000000000422202",
			AuthorName:     "订阅中间作者",
			AuthorUniqueID: "sub_mid",
			Text:           "订阅中间评语",
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000422203",
				AuthorName:     "订阅最内层作者",
				AuthorUniqueID: "sub_inner",
				Text:           "订阅最内层正文",
				Card: &companionapi.ItemRichCardDTO{
					Kind:  "link",
					Label: "外链卡片",
					Title: "订阅内层卡片",
					URL:   "https://example.com/sub-nested-card",
				},
				Origin: &companionapi.ItemOriginDTO{
					Site:       "x",
					ID:         "1900000000000422204",
					AuthorName: "订阅超深层",
					Text:       "订阅第三层不应展示",
				},
			},
		},
	}

	rtNestedVid := companionapi.FeedItem{
		ItemKey:        "x:dynamic:1900000000000422211",
		Site:           "x",
		Kind:           "dynamic",
		IsForward:      true,
		Title:          "RT @sub_mid: 订阅视频转发",
		Text:           "RT @sub_mid: 订阅视频转发",
		PubTs:          now - 45,
		AuthorUID:      "u-sub-rt",
		AuthorName:     "订阅转发者",
		CoverRelPath:   "cover.png",
		VideoRelPath:   "video.mp4",
		Duration:       36,
		QualitySummary: "1080P",
		Origin: &companionapi.ItemOriginDTO{
			Site:                  "x",
			ID:                    "1900000000000422212",
			AuthorName:            "订阅中间作者",
			AuthorUniqueID:        "sub_mid",
			Text:                  "订阅视频转发",
			VideoFromOrigin:       true,
			VideoFromNestedOrigin: true,
			Origin: &companionapi.ItemOriginDTO{
				Site:           "x",
				ID:             "1900000000000422213",
				AuthorName:     "订阅内层视频作者",
				AuthorUniqueID: "sub_inner_vid",
				Title:          "订阅内层短视频",
				Text:           "订阅内层短视频正文",
			},
		},
	}

	// Unit checks on splitSubFeedMediaByOrigin (including non-drop fallback).
	sOuter, sOrig, sNested := splitSubFeedMediaByOrigin(rtNestedImg)
	if len(sOuter.Images) != 0 || len(sOuter.Videos) != 0 || len(sOrig.Images) != 0 || len(sOrig.Videos) != 0 ||
		len(sNested.Images) != 2 || len(sNested.Videos) != 0 || !sNested.Images[1].GIF {
		t.Fatalf("sub nested image split wrong: outer=%+v orig=%+v nested=%+v", sOuter, sOrig, sNested)
	}
	vOuter, vOrig, vNested := splitSubFeedMediaByOrigin(rtNestedVid)
	if len(vOuter.Videos) != 0 || len(vOrig.Videos) != 0 || len(vNested.Videos) != 1 || vNested.Videos[0].RelPath != "video.mp4" {
		t.Fatalf("sub nested video split wrong: outer=%+v orig=%+v nested=%+v", vOuter, vOrig, vNested)
	}
	fbItem := rtNestedImg
	fbItem.Origin = &companionapi.ItemOriginDTO{
		Site:       "x",
		ID:         "1900000000000422222",
		AuthorName: "订阅中层",
		Origin:     &companionapi.ItemOriginDTO{Site: "x", Unavailable: true},
	}
	_, fbOrig, fbNested := splitSubFeedMediaByOrigin(fbItem)
	if len(fbOrig.Images) != 2 || len(fbNested.Images) != 0 {
		t.Fatalf("sub unavailable nested origin must fallback to middle, got orig=%d nested=%d", len(fbOrig.Images), len(fbNested.Images))
	}

	// Widget rendering & geometric containment across 360 / 412 / 800dp.
	pg := New()
	pg.detailSubID = "sub-nested-422"
	pg.detailSub = &companionapi.SubscriptionDTO{
		ID:   "sub-nested-422",
		Name: "嵌套引用订阅",
		Accounts: []companionapi.SubscriptionAccountDTO{
			{Site: "x", UID: "u-sub-rt", Name: "订阅转发者"},
		},
	}
	pg.detailFeed = []companionapi.FeedItem{rtNestedImg, rtNestedVid}

	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		pg.renderDetailView(c, host, host.Router(), "嵌套引用订阅")
	}, 412, 1800)
	tt.Frame()

	if tt.HasText("订阅第三层不应展示") {
		t.Fatalf("subscriptions detail rendered depth-3 nested origin; texts=%v", tt.Texts())
	}
	if !tt.HasText("订阅内层卡片") || !tt.HasText("订阅最内层正文") {
		t.Fatalf("subscriptions detail missing nested text/card; texts=%v", tt.Texts())
	}
	if !tt.HasText("GIF") || tt.HasText("实况") {
		t.Fatalf("subscriptions detail nested GIF badge mismatch; texts=%v", tt.Texts())
	}

	nestedImgBox, ok := tt.Find("内层引用卡片 1900000000000422203")
	if !ok {
		t.Fatalf("missing sub nested image box")
	}
	tile1, ok := tt.Find("查看大图 1/2")
	if !ok {
		t.Fatalf("missing sub nested tile 1/2")
	}
	tile2, ok := tt.Find("查看大图 2/2")
	if !ok {
		t.Fatalf("missing sub nested tile 2/2")
	}
	assertSubRectInside(t, "查看大图 1/2", tile1, nestedImgBox)
	assertSubRectInside(t, "查看大图 2/2", tile2, nestedImgBox)

	nestedVidBox, ok := tt.Find("内层引用卡片 1900000000000422213")
	if !ok {
		t.Fatalf("missing sub nested video box")
	}
	vidBtn, ok := tt.Find("播放视频：订阅内层短视频")
	if !ok {
		t.Fatalf("missing sub nested video button; texts=%v", tt.Texts())
	}
	assertSubRectInside(t, "播放视频：订阅内层短视频", vidBtn, nestedVidBox)

	for _, w := range []int{360, 412, 800} {
		tt.SetSize(w, 1800)
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, w)
	}
	pg.OnDisconnected()
}
