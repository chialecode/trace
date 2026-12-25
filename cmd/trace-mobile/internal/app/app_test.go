package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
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

	"trace.invalid/trace/cmd/trace-mobile/internal/mediaview"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/companionclient"
	"trace.invalid/trace/internal/testutil"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/videoplayer"
	"github.com/egoist/mygo/ui"
)

// testerInitMu serializes ui.NewTesterWith calls across parallel app tests so
// MyGo v0.10.0 newRuntime (frameStatsOn/frameStatsThreshold) and Linux
// Fontconfig app-font initialization never race.
var testerInitMu sync.Mutex

func newMobileTester(view func(*ui.Context), width, height int) *ui.Tester {
	testerInitMu.Lock()
	defer testerInitMu.Unlock()
	_ = theme.TraceTheme()
	return ui.NewTesterWith(view, width, height, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
}

type cachedCert struct {
	once sync.Once
	cert tls.Certificate
	fp   string
	err  error
}

func (c *cachedCert) get(t *testing.T) (tls.Certificate, string) {
	t.Helper()
	c.once.Do(func() {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			c.err = err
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
			c.err = err
			return
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			c.err = err
			return
		}
		c.cert = tls.Certificate{
			Certificate: [][]byte{der},
			PrivateKey:  key,
			Leaf:        leaf,
		}
		c.fp = companionclient.Fingerprint(der)
	})
	if c.err != nil {
		t.Fatal(c.err)
	}
	return c.cert, c.fp
}

var (
	primaryTestCert cachedCert
	rogueTestCert   cachedCert
)

func newTestApp(store Store) *App {
	if store == nil {
		store = NewMemoryStore()
	}
	return New(Options{
		Store:       store,
		Channel:     "stable",
		AppVersion:  "0.1.0-dev",
		DeviceName:  "Pixel Test",
		DeviceModel: "Pixel 9",
		OnlineFn:    func() bool { return true },
		OpenURLFn:   func(string) error { return nil },
	})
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

func writeTestShot(t *testing.T, tt *ui.Tester, name string) {
	t.Helper()
	if os.Getenv("TRACE_MOBILE_UISHOTS") != "1" {
		return
	}
	// Write under repo-root/artifacts/mobile-uishots/ (gitignored).
	dir := filepath.Join("..", "..", "..", "..", "artifacts", "mobile-uishots")
	testutil.NoError(t, os.MkdirAll(dir, 0o755))
	f, err := os.Create(filepath.Join(dir, name+".png"))
	testutil.NoError(t, err)
	defer f.Close()
	testutil.NoError(t, png.Encode(f, tt.Image()))
}

type testUpdateQueue struct {
	mu     sync.Mutex
	fns    []func()
	notify chan struct{}
}

func newTestUpdateQueue() *testUpdateQueue {
	return &testUpdateQueue{notify: make(chan struct{}, 1)}
}

func (q *testUpdateQueue) post(fn func()) {
	q.mu.Lock()
	if fn != nil {
		q.fns = append(q.fns, fn)
	}
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *testUpdateQueue) drain() {
	for {
		q.mu.Lock()
		batch := q.fns
		q.fns = nil
		q.mu.Unlock()
		if len(batch) == 0 {
			return
		}
		for _, fn := range batch {
			fn()
		}
	}
}

func TestPairingGuideManualIdentityConfirmAndIMEGuard(t *testing.T) {
	t.Parallel()
	cert, fp := primaryTestCert.get(t)
	wantIDCode := companionclient.IdentityCode(fp)

	var pairHits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/pair":
			pairHits.Add(1)
			_ = json.NewEncoder(w).Encode(companionapi.PairStartResponse{PairID: "pair-1", Status: "pending"})
		case "/api/v1/pair/pair-1":
			_ = json.NewEncoder(w).Encode(companionapi.PairPollResponse{
				Status:  "approved",
				Token:   "tok-32-bytes-secret-abcdef123456",
				Node:    "node-pc-1",
				Name:    "Desk-PC",
				Channel: "stable",
			})
		}
	}))
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}
	srv.StartTLS()
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "https://")

	store := NewMemoryStore()
	a := newTestApp(store)
	tt := newMobileTester(a.View, 412, 915)
	q := newTestUpdateQueue()
	a.postUpdate = q.post
	pumpUntil := func(cond func() bool) {
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			q.drain()
			tt.Frame()
			if cond() {
				return
			}
			select {
			case <-q.notify:
			case <-time.After(10 * time.Millisecond):
			}
		}
	}

	if !tt.HasText("连接你的电脑") {
		t.Fatal("expected pairing guide title")
	}
	assertNoHorizontalOverflow(t, tt, 412)
	if logo, ok := tt.Find("TRACE 标志"); !ok || logo.W != 74 || logo.H != 74 {
		t.Fatalf("missing pairing logo: %+v", logo)
	}
	writeTestShot(t, tt, "pairing-guide-412x915")

	// Open manual input form.
	testutil.NoError(t, tt.Click("手动输入"))
	tt.Frame()
	if !tt.HasText("8 位配对码") {
		t.Fatal("expected manual pairing form")
	}

	// Verify IME composition + Enter does NOT submit (NFR-MOB-UI-001).
	_ = tt.Click("配对码输入框")
	tt.Compose("3F7K", 4)
	tt.Key(0, ui.KeyEnter)
	tt.Frame()
	if a.pair.step != pairStepManualForm {
		t.Fatalf("Enter during IME composition must not submit; step=%v", a.pair.step)
	}
	tt.Compose("", 0)

	// Fill valid address and 8-char code.
	a.pair.manualAddr = addr
	a.pair.manualCode = "3F7K-9Q2M"
	tt.Frame()
	writeTestShot(t, tt, "pairing-manual-412x915")

	// Click 下一步 -> probes identity WITHOUT sending POST /api/v1/pair.
	testutil.NoError(t, tt.Click("下一步核对身份码"))
	pumpUntil(func() bool { return a.pair.step == pairStepIdentityConfirm })
	if a.pair.step != pairStepIdentityConfirm {
		t.Fatalf("expected identity confirm step, got %v (err=%q)", a.pair.step, a.pair.errMsg)
	}
	if pairHits.Load() != 0 {
		t.Fatalf("POST /pair must NOT be sent before identity confirmation, got %d", pairHits.Load())
	}
	if !tt.HasText(wantIDCode) {
		t.Fatalf("expected identity code %q on screen", wantIDCode)
	}
	writeTestShot(t, tt, "pairing-identity-confirm-412x915")

	// Abort on mismatch ("不一致，取消") -> zero /pair hits.
	testutil.NoError(t, tt.Click("不一致，取消配对"))
	tt.Frame()
	if a.pair.step != pairStepManualForm || pairHits.Load() != 0 {
		t.Fatalf("abort should return to manual form with 0 pair hits; step=%v hits=%d", a.pair.step, pairHits.Load())
	}

	// Re-probe and confirm ("一致，继续").
	testutil.NoError(t, tt.Click("下一步核对身份码"))
	pumpUntil(func() bool { return a.pair.step == pairStepIdentityConfirm })
	testutil.NoError(t, tt.Click("一致，继续配对"))
	pumpUntil(func() bool {
		_, ok := store.LoadPairing()
		return ok
	})
	rec, ok := store.LoadPairing()
	if !ok {
		t.Fatalf("expected pairing record saved after approval (err=%q)", a.pair.errMsg)
	}
	if rec.FP != fp || rec.Node != "node-pc-1" {
		t.Fatalf("unexpected saved pairing record: %+v", rec)
	}
	tok, err := store.LoadToken()
	if err != nil || tok != "tok-32-bytes-secret-abcdef123456" {
		t.Fatalf("unexpected saved token: %q (%v)", tok, err)
	}
	a.SetForeground(false)
}

func TestConnectionGateAllReasonsAndResponsiveSizes(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	_ = store.SavePairing(companionclient.PairingRecord{
		Node:     "node-1",
		Name:     "Studio-PC",
		Channel:  "stable",
		FP:       strings.Repeat("a", 64),
		Addrs:    []string{"192.168.1.20:47382"},
		LastAddr: "192.168.1.20:47382",
	})
	_ = store.SaveToken("tok-123456789012345678901234567890")

	cases := []struct {
		name     string
		state    pagekit.ConnState
		err      *companionclient.Error
		wantText string
		wantBtns []string
		noBtns   []string
	}{
		{
			name:     "connecting",
			state:    pagekit.ConnConnecting,
			wantText: "正在连接 192.168.1.20:47382…",
			wantBtns: []string{"取消连接"},
		},
		{
			name:     "tcp_refused",
			state:    pagekit.ConnError,
			err:      &companionclient.Error{Kind: companionclient.KindConnRefused},
			wantText: "电脑上的 TRACE 没有运行",
			wantBtns: []string{"重试连接", "重新扫码"},
		},
		{
			name:     "unreachable",
			state:    pagekit.ConnError,
			err:      &companionclient.Error{Kind: companionclient.KindUnreachable},
			wantText: "找不到电脑",
			wantBtns: []string{"重试连接", "重新扫码"},
		},
		{
			name:     "phone_offline",
			state:    pagekit.ConnError,
			err:      &companionclient.Error{Kind: companionclient.KindPhoneOffline},
			wantText: "手机没有连接网络",
			noBtns:   []string{"重试连接", "重新扫码"},
		},
		{
			name:     "cert_changed",
			state:    pagekit.ConnError,
			err:      &companionclient.Error{Kind: companionclient.KindCertChanged},
			wantText: "电脑的身份变了",
			wantBtns: []string{"重新扫码"},
			noBtns:   []string{"重试连接"},
		},
		{
			name:     "unauthorized_401",
			state:    pagekit.ConnError,
			err:      &companionclient.Error{Kind: companionclient.KindUnauthorized},
			wantText: "这台电脑已移除本机",
			wantBtns: []string{"重新扫码"},
			noBtns:   []string{"重试连接"},
		},
		{
			name:     "forbidden_source_403",
			state:    pagekit.ConnError,
			err:      &companionclient.Error{Kind: companionclient.KindForbiddenSource},
			wantText: "同一局域网或 VPN",
			wantBtns: []string{"重试连接"},
			noBtns:   []string{"重新扫码"},
		},
		{
			name:  "protocol_mismatch_409",
			state: pagekit.ConnError,
			err: &companionclient.Error{
				Kind:           companionclient.KindProtocolMismatch,
				ServerVersion:  "0.2.0",
				ServerProtocol: "2",
				ClientVersion:  "0.1.0",
				ClientProtocol: "1",
				UpdateSide:     "mobile",
			},
			wantText: "请更新手机上的 TRACE",
			wantBtns: []string{"打开下载页"},
		},
		{
			name:     "rate_limited_429",
			state:    pagekit.ConnError,
			err:      &companionclient.Error{Kind: companionclient.KindRateLimited},
			wantText: "尝试次数过多",
			noBtns:   []string{"重试连接", "重新扫码"},
		},
		{
			name:     "desktop_logged_out",
			state:    pagekit.ConnError,
			err:      &companionclient.Error{Kind: companionclient.KindDesktopLoggedOut},
			wantText: "请先在电脑上登录一个站点",
			wantBtns: []string{"重试连接"},
		},
		{
			name:     "bye_exit",
			state:    pagekit.ConnError,
			err:      companionclient.ByeError("exit"),
			wantText: "电脑上的 TRACE 已退出",
			wantBtns: []string{"重试连接", "重新扫码"},
		},
		{
			name:     "bye_update",
			state:    pagekit.ConnError,
			err:      companionclient.ByeError("update"),
			wantText: "电脑上的 TRACE 正在更新",
			wantBtns: []string{"重试连接", "重新扫码"},
		},
		{
			name:     "bye_disabled",
			state:    pagekit.ConnError,
			err:      companionclient.ByeError("disabled"),
			wantText: "电脑上的 TRACE 已关闭手机连接",
			wantBtns: []string{"重试连接", "重新扫码"},
		},
		{
			name:     "bye_revoked",
			state:    pagekit.ConnError,
			err:      companionclient.ByeError("revoked"),
			wantText: "电脑上的 TRACE 已移除本机",
			wantBtns: []string{"重试连接", "重新扫码"},
		},
	}

	sizes := [][2]int{{360, 800}, {412, 915}, {800, 1280}}
	a := newTestApp(store)
	tt := newMobileTester(a.View, sizes[0][0], sizes[0][1])
	for _, tc := range cases {
		a.connState = tc.state
		a.lastErr = tc.err
		for _, sz := range sizes {
			tt.SetSize(sz[0], sz[1])
			tt.Frame()
			if !tt.HasText(tc.wantText) {
				t.Fatalf("%s (%dx%d): missing text %q; got %v", tc.name, sz[0], sz[1], tc.wantText, tt.Texts())
			}
			for _, b := range tc.wantBtns {
				if _, ok := tt.Find(b); !ok {
					t.Fatalf("%s (%dx%d): expected button %q", tc.name, sz[0], sz[1], b)
				}
			}
			for _, nb := range tc.noBtns {
				if _, ok := tt.Find(nb); ok {
					t.Fatalf("%s (%dx%d): unexpected button %q", tc.name, sz[0], sz[1], nb)
				}
			}
			assertNoHorizontalOverflow(t, tt, sz[0])
			if sz[0] == 412 && (tc.name == "tcp_refused" || tc.name == "protocol_mismatch_409") {
				writeTestShot(t, tt, "conn-"+tc.name+"-412x915")
			}
		}
	}
}

func TestComputerTabRevealsControls(t *testing.T) {
	a := makePairedConnectedTestApp()
	a.activeTab = int(pagekit.TabComputer)
	tt := ui.NewTester(a.View, 360, 600)
	tt.SetInsets(20, 0, 12, 0)
	check := func(label string, mods ui.Modifiers) {
		t.Helper()
		for range 10 {
			tt.Key(mods, ui.KeyTab)
			if tt.Focused(label) {
				b, ok := tt.Find(label)
				if !ok || b.Y < 60 || b.Y+b.H > 600-12-theme.FloatingTabBarClearance {
					t.Fatalf("%s outside viewport: %+v", label, b)
				}
				return
			}
		}
		t.Fatalf("never focused %s", label)
	}
	check("检查手机端更新", 0)
	check("解除配对", 0)
	check("检查手机端更新", ui.Shift)
}

func TestComputerTouchReversesImmediatelyAtBothEdges(t *testing.T) {
	a := makePairedConnectedTestApp()
	a.activeTab = int(pagekit.TabComputer)
	tt := ui.NewTester(a.View, 360, 600)
	tt.SetInsets(20, 0, 12, 0)
	label := "当前连接地址"
	row := func() ui.Rect {
		box, ok := tt.Find(label)
		if !ok || box.H == 0 {
			t.Fatal("missing computer details")
		}
		return box
	}
	move := func(y float32) {
		tt.Advance(time.Second / 120)
		tt.FingerMove(180, y)
	}
	top := row()
	tt.FingerDown(180, 260)
	move(280)
	move(430)
	move(410)
	if got := row(); got.Y != top.Y-20 || got.H != top.H {
		t.Fatalf("reversing at top should immediately move 20dp: %+v -> %+v", top, got)
	}
	move(80)
	tt.FingerUp(180, 80)
	for range 16 {
		tt.Advance(time.Second / 120)
	}
	label = "站点登录状态（仅电脑端管理）"
	bottom := row()
	tt.FingerDown(180, 440)
	move(420)
	move(220)
	move(244)
	if got := row(); got.Y != bottom.Y+24 || got.H != bottom.H {
		t.Fatalf("reversing at bottom should immediately move 24dp: %+v -> %+v", bottom, got)
	}
	tt.FingerCancel()
}

func BenchmarkComputerScroll(b *testing.B) {
	a := newTestApp(nil)
	a.connState = pagekit.ConnConnected
	a.activeTab = int(pagekit.TabComputer)
	a.desktop = pagekit.DesktopSnapshot{
		ComputerName: "Workstation-PC", Version: "0.1.0", ChannelLabel: "正式版",
		CurrentAddr: "192.168.1.20:47382", UptimeText: "2 小时 15 分钟",
		DiskFree: 128 << 30, DiskTotal: 512 << 30, MDNSActive: true, PreventSleep: true,
	}
	a.upd.state = pagekit.UpdateReadyToInstall
	a.upd.remote = companionapi.MobileUpdateResponse{Available: true, VersionName: "0.1.1"}
	tt := newMobileTester(a.View, 360, 720)
	tt.Frame()
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		delta := float32(10)
		if i%60 >= 30 {
			delta = -delta
		}
		tt.Scroll(180, 400, 0, delta)
	}
}

func TestConnectedTabsComputerPageAndUnpair(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	_ = store.SavePairing(companionclient.PairingRecord{
		Node:     "node-1",
		Name:     "Workstation-PC",
		Channel:  "stable",
		FP:       strings.Repeat("b", 64),
		Addrs:    []string{"192.168.1.20:47382"},
		LastAddr: "192.168.1.20:47382",
	})
	_ = store.SaveToken("tok-123456789012345678901234567890")

	a := newTestApp(store)
	a.connState = pagekit.ConnConnected
	a.tasksBadge = 3
	a.desktop = pagekit.DesktopSnapshot{
		NodeID:       "node-1",
		ComputerName: "Workstation-PC",
		Version:      "0.1.0-dev",
		Channel:      "stable",
		ChannelLabel: "正式版",
		UptimeText:   "2 小时 15 分钟",
		CurrentAddr:  "192.168.1.20:47382",
		DiskFree:     128 << 30,
		DiskTotal:    512 << 30,
		LoggedIn:     true,
		Sites: []pagekit.SiteAuthStatus{
			{Site: "bilibili", Label: "B 站", State: "logged_in", Nickname: "Alice"},
			{Site: "douyin", Label: "抖音", State: "logged_out"},
			{Site: "weibo", Label: "微博", State: "expired", Nickname: "Bob"},
			{Site: "x", Label: "X", State: "logged_in", Nickname: "Carol"},
		},
	}

	tt := newMobileTester(a.View, 360, 800)
	a.invalidate = tt.Frame
	for _, sz := range [][2]int{{360, 800}, {412, 915}, {800, 1280}} {
		a.activeTab = int(pagekit.TabHome)
		tt.SetSize(sz[0], sz[1])
		tt.Frame()
		if !tt.HasText("主页信息流") {
			t.Fatalf("%dx%d: expected 主页 placeholder", sz[0], sz[1])
		}
		assertNoHorizontalOverflow(t, tt, sz[0])
		writeTestShot(t, tt, "tab-home-"+itoa(sz[0])+"x"+itoa(sz[1]))

		// Switch to 我的电脑 tab
		a.activeTab = int(pagekit.TabComputer)
		tt.Frame()
		for _, want := range []string{"Workstation-PC", "0.1.0-dev（正式版）", "2 小时 15 分钟", "192.168.1.20:47382", "B 站", "抖音", "微博", "X", "已登录 · Alice", "未登录", "已失效 · Bob", "解除配对"} {
			if !tt.HasText(want) {
				t.Fatalf("%dx%d 我的电脑 missing %q", sz[0], sz[1], want)
			}
		}
		assertNoHorizontalOverflow(t, tt, sz[0])
		writeTestShot(t, tt, "tab-computer-"+itoa(sz[0])+"x"+itoa(sz[1]))
	}

	// A short viewport forces scrolling even without optional update rows.
	tt.SetSize(360, 600)
	tt.Frame()
	left, leftOK := tt.Find("当前连接地址")
	right, rightOK := tt.Find("128.0 GB / 512.0 GB 可用")
	if !leftOK || !rightOK {
		t.Fatal("missing computer details")
	}
	for i := 0; i < 12; i++ {
		tt.Scroll(180, 400, 0, 8)
		key, ok := tt.Find("当前连接地址")
		value, found := tt.Find("128.0 GB / 512.0 GB 可用")
		if !ok || !found || key.Y >= left.Y || key.X != left.X || value.X+value.W != right.X+right.W {
			t.Fatalf("computer rows shifted while scrolling: %+v %+v -> %+v %+v", left, right, key, value)
		}
	}
	tt.Scroll(180, 400, 0, -96)

	// Confirm two-step Unpair clears store and returns to pairing guide.
	a.activeTab = int(pagekit.TabComputer)
	tt.SetSize(412, 915)
	tt.Frame()
	tt.Scroll(200, 450, 0, 500)
	tt.Frame()
	testutil.NoError(t, tt.Click("解除配对"))
	tt.Frame()
	tt.Scroll(200, 450, 0, 500)
	tt.Frame()
	testutil.NoError(t, tt.Click("确认解除配对"))
	tt.Frame()
	if a.connState != pagekit.ConnUnpaired {
		t.Fatalf("expected ConnUnpaired after unpair, got %v", a.connState)
	}
	if _, ok := store.LoadPairing(); ok {
		t.Fatal("expected pairing record cleared after unpair")
	}
	if _, err := store.LoadToken(); err == nil {
		t.Fatal("expected token cleared after unpair")
	}
}

func TestForegroundBackgroundAndNetworkLifecycle(t *testing.T) {
	t.Parallel()
	store := NewMemoryStore()
	_ = store.SavePairing(companionclient.PairingRecord{
		Node:     "node-1",
		Name:     "Desk-PC",
		Channel:  "stable",
		FP:       strings.Repeat("c", 64),
		Addrs:    []string{"127.0.0.1:47382"},
		LastAddr: "127.0.0.1:47382",
	})
	_ = store.SaveToken("tok-123456789012345678901234567890")

	online := true
	a := New(Options{
		Store:      store,
		Channel:    "stable",
		AppVersion: "0.1.0-dev",
		OnlineFn:   func() bool { return online },
	})
	a.imgCache.Put("k", []byte("img-bytes"))
	if a.imgCache.Bytes() == 0 {
		t.Fatal("expected cached bytes")
	}

	// Entering background clears in-memory image cache and prevents connecting.
	a.SetForeground(false)
	if a.imgCache.Bytes() != 0 {
		t.Fatalf("expected image cache cleared on suspend, got %d bytes", a.imgCache.Bytes())
	}

	// Going offline reports KindPhoneOffline.
	a.SetForeground(true)
	online = false
	a.OnNetworkChanged(false)
	if a.lastErr == nil || a.lastErr.Kind != companionclient.KindPhoneOffline {
		t.Fatalf("expected KindPhoneOffline, got %+v", a.lastErr)
	}
	a.SetForeground(false)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b [12]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func makeSelfSignedTLSServerWith(t *testing.T, cache *cachedCert, handler http.HandlerFunc) (*httptest.Server, string, string) {
	t.Helper()
	cert, fp := cache.get(t)
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}
	srv.StartTLS()
	return srv, strings.TrimPrefix(srv.URL, "https://"), fp
}

func makeSelfSignedTLSServer(t *testing.T, handler http.HandlerFunc) (*httptest.Server, string, string) {
	t.Helper()
	return makeSelfSignedTLSServerWith(t, &primaryTestCert, handler)
}

func TestReconnectWithoutLANDiscoveryKeepsPairingAndRetries(t *testing.T) {
	// A closed local listener simulates a temporarily unreachable VPN address.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.NoError(t, err)
	addr := ln.Addr().String()
	testutil.NoError(t, ln.Close())
	rec := companionclient.PairingRecord{
		Node: "desktop", Channel: "stable", FP: strings.Repeat("c", 64),
		LastAddr: addr, Addrs: []string{addr},
	}
	store := NewMemoryStore()
	testutil.NoError(t, store.SavePairing(rec))
	a := newTestApp(store)
	defer a.SetForeground(false)
	a.activeTab = int(pagekit.TabComputer)
	a.upd.state = pagekit.UpdateReadyToInstall
	a.OnResignActive()
	a.OnBecomeActive()
	discovered := false
	a.mdnsDiscoverFn = func(context.Context, string, string) ([]string, error) {
		discovered = true
		return nil, nil
	}
	a.runConnectionSession(t.Context(), rec, "synthetic-token")
	if !discovered || a.connState != pagekit.ConnError || a.lastErr == nil || a.retryTimer == nil {
		t.Fatalf("expected a retry after empty discovery, state=%v error=%v", a.connState, a.lastErr)
	}
	if a.lastErr.Kind != companionclient.KindConnRefused && a.lastErr.Kind != companionclient.KindUnreachable {
		t.Fatalf("lost original connection failure: %v", a.lastErr)
	}
	saved, ok := store.LoadPairing()
	if !ok || saved.LastAddr != addr || a.client != nil || a.proxy != nil {
		t.Fatal("empty discovery changed the paired address or installed a session")
	}
	if a.AppUpdateSnapshot().State != pagekit.UpdateReadyToInstall {
		t.Fatal("reconnect discarded the ready update after returning from installer")
	}
	a.SetForeground(false)
	if a.retryTimer != nil {
		t.Fatal("suspending did not cancel pending retry")
	}
}

func TestCanceledDiscoveryCannotDisconnectReplacementSession(t *testing.T) {
	a := newTestApp(nil)
	old, cancel := context.WithCancel(t.Context())
	defer cancel()
	a.mdnsDiscoverFn = func(context.Context, string, string) ([]string, error) {
		cancel()
		return nil, nil
	}
	cli, _, _, _, err := a.tryMDNSReconnect(old, companionclient.PairingRecord{}, "")
	if cli != nil || err != context.Canceled {
		t.Fatalf("expected canceled discovery, got %v", err)
	}
	a.connState = pagekit.ConnConnected
	a.handleDisconnect(old, &companionclient.Error{Kind: companionclient.KindUnreachable})
	if a.connState != pagekit.ConnConnected || a.retryTimer != nil {
		t.Fatal("stale disconnect disturbed the replacement connection")
	}
}

func TestMDNSAutoDiscoveryPinnedCertSuccessAndRogueRejection(t *testing.T) {
	t.Parallel()
	// 1. Legitimate desktop moved to a new address with SAME pinned TLS cert fingerprint.
	goodSrv, goodAddr, goodFP := makeSelfSignedTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case companionapi.PathStatus:
			_ = json.NewEncoder(w).Encode(companionapi.StatusResponse{
				Node:     "node-mdns-1",
				Name:     "Moved-PC",
				Version:  "0.1.0-dev",
				Channel:  "stable",
				Protocol: companionapi.ProtocolVersion,
				LoggedIn: true,
			})
		default:
			http.NotFound(w, r)
		}
	})
	defer goodSrv.Close()

	// Spin up a decoy TCP listener representing the stale pre-IP-change LastAddr
	// so we can assert tryMDNSReconnect NEVER re-dials the stale LastAddr first.
	oldLn, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.NoError(t, err)
	defer oldLn.Close()
	var oldDialHits atomic.Int32
	go func() {
		for {
			c, acceptErr := oldLn.Accept()
			if acceptErr != nil {
				return
			}
			oldDialHits.Add(1)
			_ = c.Close()
		}
	}()
	oldAddr := oldLn.Addr().String()

	store := NewMemoryStore()
	_ = store.SavePairing(companionclient.PairingRecord{
		Node:     "node-mdns-1",
		Name:     "Moved-PC",
		Channel:  "stable",
		FP:       goodFP,
		Addrs:    []string{oldAddr}, // stale old IP/port
		LastAddr: oldAddr,
	})
	_ = store.SaveToken("tok-mdns-secret-1234567890123456")

	a := newTestApp(store)
	a.mdnsDiscoverFn = func(_ context.Context, nodeID, channel string) ([]string, error) {
		if nodeID != "node-mdns-1" || channel != "stable" {
			t.Fatalf("unexpected mDNS query: node=%q channel=%q", nodeID, channel)
		}
		return []string{goodAddr}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec, _ := store.LoadPairing()
	tok, _ := store.LoadToken()
	cli, st, activeAddr, found, err := a.tryMDNSReconnect(ctx, rec, tok)
	if err != nil {
		t.Fatalf("expected mDNS reconnect with matching pinned cert to succeed, got %v", err)
	}
	cli.Close()
	if hits := oldDialHits.Load(); hits != 0 {
		t.Fatalf("tryMDNSReconnect must not re-dial stale LastAddr %q, got %d dial(s)", oldAddr, hits)
	}
	if activeAddr != goodAddr || st.Name != "Moved-PC" || len(found) != 1 {
		t.Fatalf("unexpected mDNS reconnect result: addr=%q name=%q found=%v", activeAddr, st.Name, found)
	}
	merged := mergeUniqueAddrs(found, rec.Addrs)
	if len(merged) != 2 || merged[0] != goodAddr || merged[1] != oldAddr {
		t.Fatalf("unexpected merged addrs: %v", merged)
	}

	// 2. Rogue mDNS advertiser presenting a DIFFERENT certificate MUST be rejected with KindCertChanged!
	rogueSrv, rogueAddr, rogueFP := makeSelfSignedTLSServerWith(t, &rogueTestCert, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(companionapi.StatusResponse{
			Node:     "node-mdns-1",
			Name:     "Evil-PC",
			Channel:  "stable",
			Protocol: companionapi.ProtocolVersion,
			LoggedIn: true,
		})
	})
	defer rogueSrv.Close()
	if rogueFP == goodFP {
		t.Fatal("expected distinct cert fingerprint for rogue server")
	}

	aRogue := newTestApp(store)
	aRogue.mdnsDiscoverFn = func(context.Context, string, string) ([]string, error) {
		return []string{rogueAddr}, nil
	}
	_, _, _, _, err = aRogue.tryMDNSReconnect(ctx, rec, tok)
	if err == nil {
		t.Fatal("SECURITY FAILURE: rogue mDNS server with unpinned cert was trusted!")
	}
	if companionclient.KindOf(err) != companionclient.KindCertChanged {
		t.Fatalf("expected KindCertChanged for rogue cert, got %v (%v)", companionclient.KindOf(err), err)
	}
	// Stored fingerprint must remain completely unchanged.
	afterRec, _ := store.LoadPairing()
	if afterRec.FP != goodFP {
		t.Fatalf("stored fingerprint mutated from %q to %q", goodFP, afterRec.FP)
	}
}

func TestShareIntentDisconnectedBannerAndConnectedAutoSubmit(t *testing.T) {
	t.Parallel()
	var (
		mu          sync.Mutex
		parsedTexts []string
	)
	srv, addr, fp := makeSelfSignedTLSServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/parse-and-cache":
			var req struct {
				Input string `json:"input"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			parsedTexts = append(parsedTexts, req.Input)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "taskId": "dl-share-1", "site": "bilibili", "title": "分享测试视频",
			})
		default:
			http.NotFound(w, r)
		}
	})
	defer srv.Close()

	store := NewMemoryStore()
	rec := companionclient.PairingRecord{
		Node: "node-share", Name: "Desk-PC", Channel: "stable", FP: fp, Addrs: []string{addr}, LastAddr: addr,
	}
	_ = store.SavePairing(rec)
	_ = store.SaveToken("tok-share-secret-123456789012345")

	a := newTestApp(store)
	a.connState = pagekit.ConnError
	a.lastErr = &companionclient.Error{Kind: companionclient.KindConnRefused}

	// 1. Receive Android ACTION_SEND share while disconnected -> shows pending share banner on connection gate.
	a.HandleSharedText("【分享】https://www.bilibili.com/video/BV1SHARE")
	tt := newMobileTester(a.View, 360, 800)
	if !tt.HasText("已收到分享链接，连接电脑后将自动发送缓存") {
		t.Fatalf("expected pending share banner on connection gate, texts=%v", tt.Texts())
	}
	assertNoHorizontalOverflow(t, tt, 360)

	// Dismiss pending share banner.
	testutil.NoError(t, tt.Click("取消待发送的分享链接"))
	tt.Frame()
	if a.pendingShareSnapshot() != "" {
		t.Fatal("expected pending share text cleared after dismiss")
	}

	// 2. Connected state -> HandleSharedText immediately submits to POST /api/v1/parse-and-cache!
	cli, err := companionclient.NewClient(rec, "tok-share-secret-123456789012345", "0.1.0-dev", "stable")
	testutil.NoError(t, err)
	defer cli.Close()
	a.client = cli
	a.connState = pagekit.ConnConnected

	q := newTestUpdateQueue()
	a.postUpdate = q.post
	a.HandleSharedText("https://www.bilibili.com/video/BV1LIVE")
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		q.drain()
		tt.Frame()
		mu.Lock()
		n := len(parsedTexts)
		mu.Unlock()
		if n == 1 && tt.HasText("已加入电脑缓存队列") {
			break
		}
		select {
		case <-q.notify:
		case <-time.After(10 * time.Millisecond):
		}
	}
	q.drain()
	tt.Frame()
	if tt.FramePending() {
		tt.Advance(200 * time.Millisecond)
		q.drain()
		tt.Frame()
	}
	mu.Lock()
	got := append([]string(nil), parsedTexts...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "https://www.bilibili.com/video/BV1LIVE" {
		t.Fatalf("expected share text auto-submitted to desktop, got %v", got)
	}
	if !tt.HasText("已加入电脑缓存队列") || !tt.HasText("分享测试视频") {
		t.Fatalf("expected share sheet result card, texts=%v", tt.Texts())
	}
	assertNoHorizontalOverflow(t, tt, 360)
}

type appMockPlaybackHandle struct {
	mu        sync.Mutex
	source    string
	paused    bool
	playCount int
	destroyed bool
	volume    float64
	state     videoplayer.State
	onState   func(videoplayer.State)
}

func (m *appMockPlaybackHandle) Play() {
	m.mu.Lock()
	m.playCount++
	m.paused = false
	m.state.Playing = true
	m.mu.Unlock()
}
func (m *appMockPlaybackHandle) Pause() {
	m.mu.Lock()
	m.paused = true
	m.state.Playing = false
	m.mu.Unlock()
}
func (m *appMockPlaybackHandle) Seek(time.Duration) {}
func (m *appMockPlaybackHandle) SetVolume(v float64) {
	m.mu.Lock()
	m.volume = v
	m.mu.Unlock()
}
func (m *appMockPlaybackHandle) State() videoplayer.State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}
func (m *appMockPlaybackHandle) OnState(fn func(videoplayer.State)) {
	m.mu.Lock()
	m.onState = fn
	m.mu.Unlock()
}
func (m *appMockPlaybackHandle) Destroy() {
	m.mu.Lock()
	m.destroyed = true
	m.mu.Unlock()
}
func (m *appMockPlaybackHandle) NativeView() ui.NativeWebView { return nil }

func TestAppLifecycleRoutesAndTabsStopActiveMedia(t *testing.T) {
	defer mediaview.SetPlayerFactoryForTest(nil)
	defer mediaview.CloseAllActive()

	mediaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("synthetic-mp4"))
	}))
	defer mediaSrv.Close()

	newProxy := func() *companionclient.MediaProxy {
		t.Helper()
		p, err := companionclient.NewMediaProxy(mediaSrv.Client(), func() (string, string, string, string, bool) {
			return mediaSrv.URL, "tok-app-media", "0.1.0-dev", "stable", true
		})
		testutil.NoError(t, err)
		t.Cleanup(func() { _ = p.Close() })
		return p
	}

	a := newTestApp(NewMemoryStore())
	a.connState = pagekit.ConnConnected
	a.proxy = newProxy()
	host := a.tabHost(int(pagekit.TabLibrary))

	startPlayer := func() (*mediaview.VideoPlayer, *appMockPlaybackHandle) {
		t.Helper()
		if a.proxy == nil {
			a.proxy = newProxy()
		}
		var h *appMockPlaybackHandle
		mediaview.SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (mediaview.PlaybackHandle, error) {
			h = &appMockPlaybackHandle{source: source, volume: 1, state: videoplayer.State{Ready: true, Playing: true, Width: 1280, Height: 720}}
			return h, nil
		})
		vp := mediaview.NewVideoPlayer(host, mediaview.VideoRequest{
			ItemKey: "k-app",
			Title:   "生命周期测试",
			Tracks:  []mediaview.VideoTrack{{Label: "P1", RelPath: "P01.mp4", CodecHint: "AVC"}},
		}, nil)
		vp.StartTrack(0)
		if h == nil {
			t.Fatal("expected mock playback handle created")
		}
		return vp, h
	}

	// 1. OnResignActive (Android onPause) pauses without destroying; OnBecomeActive does not auto-play.
	vp, h := startPlayer()
	a.OnResignActive()
	h.mu.Lock()
	paused, destroyed := h.paused, h.destroyed
	h.mu.Unlock()
	if !paused || destroyed || vp.IsClosed() {
		t.Fatalf("OnResignActive should pause without closing: paused=%v destroyed=%v closed=%v", paused, destroyed, vp.IsClosed())
	}
	a.OnBecomeActive()
	h.mu.Lock()
	plays := h.playCount
	h.mu.Unlock()
	if plays != 0 {
		t.Fatalf("OnBecomeActive must not auto-restart playback, got playCount=%d", plays)
	}

	// 2. SetForeground(false) (Android onStop) closes & destroys player; redundant false call still closes newly opened player.
	a.SetForeground(false)
	if !vp.IsClosed() || !h.destroyed || mediaview.ActiveCount() != 0 {
		t.Fatalf("SetForeground(false) must close & destroy active video player")
	}
	// Even if foreground is already false, a redundant SetForeground(false) must still close active players.
	a.proxy = newProxy()
	vp2, h2 := startPlayer()
	a.SetForeground(false)
	if !vp2.IsClosed() || !h2.destroyed {
		t.Fatalf("redundant SetForeground(false) must still close active video player")
	}

	// 3. Shutdown closes active video player cleanly.
	a.foreground = true
	a.proxy = newProxy()
	vp3, h3 := startPlayer()
	a.Shutdown()
	if !vp3.IsClosed() || !h3.destroyed || mediaview.ActiveCount() != 0 {
		t.Fatalf("Shutdown must close & destroy active video player")
	}

	// 4. StartRescan closes active video player cleanly.
	a.foreground = true
	a.connState = pagekit.ConnConnected
	a.proxy = newProxy()
	vp4, h4 := startPlayer()
	a.StartRescan()
	if !vp4.IsClosed() || !h4.destroyed {
		t.Fatalf("StartRescan must close active video player")
	}

	// 5. Tab switch (SelectTab) closes active video player cleanly.
	a.pair.rescanning = false
	a.activeTab = int(pagekit.TabLibrary)
	vp5, h5 := startPlayer()
	host.SelectTab(pagekit.TabHome)
	if !vp5.IsClosed() || !h5.destroyed {
		t.Fatalf("SelectTab must close active video player")
	}

	// 6. PushRoute and Back close active video player cleanly.
	vp6, h6 := startPlayer()
	host.PushRoute("/library/item/k-app")
	if !vp6.IsClosed() || !h6.destroyed {
		t.Fatalf("PushRoute must close active video player")
	}
	vp7, h7 := startPlayer()
	host.Back()
	if !vp7.IsClosed() || !h7.destroyed {
		t.Fatalf("Back must close active video player")
	}
}
