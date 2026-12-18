package mediaview

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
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
	"testing"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/codeccheck"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/companionclient"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/videoplayer"
	"github.com/egoist/mygo/ui"
)

func makeTestPNG(w, h int, col color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, col)
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

type fakeHost struct {
	mu       sync.Mutex
	client   *companionclient.Client
	proxy    *companionclient.MediaProxy
	imgCache *companionclient.MemoryImageCache
	router   *ui.Router
	onUpdate func()
	fetched  []string
	images   map[string][]byte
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

func newFakeHost(t *testing.T, handler http.HandlerFunc) (*fakeHost, func()) {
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
		Name:     "Desk-PC",
		Channel:  "dev",
		FP:       fp,
		Addrs:    []string{addr},
		LastAddr: addr,
	}
	cli, err := companionclient.NewClient(rec, "tok-test-secret", "0.1.0-dev", "dev")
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

	fh := &fakeHost{
		client:   cli,
		proxy:    proxy,
		imgCache: companionclient.NewMemoryImageCache(companionclient.DefaultImageCacheBytes),
		router:   ui.NewRouter("/"),
		images:   make(map[string][]byte),
	}
	cleanup := func() {
		_ = proxy.Close()
		cli.Close()
		srv.Close()
	}
	return fh, cleanup
}

func (f *fakeHost) ConnState() pagekit.ConnState { return pagekit.ConnConnected }
func (f *fakeHost) Desktop() pagekit.DesktopSnapshot {
	return pagekit.DesktopSnapshot{ComputerName: "Desk-PC"}
}
func (f *fakeHost) Client() *companionclient.Client                   { return f.client }
func (f *fakeHost) MediaProxy() *companionclient.MediaProxy           { return f.proxy }
func (f *fakeHost) ImageCache() *companionclient.MemoryImageCache     { return f.imgCache }
func (f *fakeHost) Window() *mygo.Window                              { return nil }
func (f *fakeHost) Router() *ui.Router                                { return f.router }
func (f *fakeHost) PushRoute(path string)                             { f.router.Push(path) }
func (f *fakeHost) Back()                                             { f.router.Back() }
func (f *fakeHost) PushWindow(string, func(*ui.Context)) *mygo.Window { return nil }
func (f *fakeHost) SetTasksBadge(int)                                 {}
func (f *fakeHost) SelectTab(pagekit.TabID)                           {}
func (f *fakeHost) OpenExternal(string) error                         { return nil }
func (f *fakeHost) RefreshStatus()                                    {}
func (f *fakeHost) Unpair()                                           {}

func (f *fakeHost) setOnUpdate(fn func()) {
	f.mu.Lock()
	f.onUpdate = fn
	f.mu.Unlock()
}

func (f *fakeHost) Update(fn func()) {
	if fn != nil {
		fn()
	}
	f.mu.Lock()
	cb := f.onUpdate
	f.mu.Unlock()
	if cb != nil {
		cb()
	}
}

func (f *fakeHost) FetchImage(_ context.Context, path string) ([]byte, error) {
	f.mu.Lock()
	f.fetched = append(f.fetched, path)
	raw, ok := f.images[path]
	f.mu.Unlock()
	if ok {
		return raw, nil
	}
	return makeTestPNG(120, 80, color.RGBA{R: 50, G: 120, B: 220, A: 255}), nil
}

type mockPlaybackHandle struct {
	mu           sync.Mutex
	source       string
	opts         videoplayer.Options
	state        videoplayer.State
	onState      func(videoplayer.State)
	destroyed    bool
	destroyCount int
	paused       bool
	pauseCount   int
	playCount    int
	volume       float64
	volumes      []float64
	lastSeek     time.Duration
}

func (m *mockPlaybackHandle) Play() {
	m.mu.Lock()
	m.playCount++
	m.paused = false
	m.state.Playing = true
	cb := m.onState
	st := m.state
	m.mu.Unlock()
	if cb != nil {
		cb(st)
	}
}

func (m *mockPlaybackHandle) Pause() {
	m.mu.Lock()
	m.pauseCount++
	m.paused = true
	m.state.Playing = false
	m.mu.Unlock()
}

func (m *mockPlaybackHandle) Seek(to time.Duration) {
	m.mu.Lock()
	m.lastSeek = to
	m.state.Position = to
	m.mu.Unlock()
}

func (m *mockPlaybackHandle) SetVolume(v float64) {
	m.mu.Lock()
	m.volume = v
	m.volumes = append(m.volumes, v)
	m.mu.Unlock()
}

func (m *mockPlaybackHandle) State() videoplayer.State {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state
}

func (m *mockPlaybackHandle) OnState(fn func(videoplayer.State)) {
	m.mu.Lock()
	m.onState = fn
	m.mu.Unlock()
}

func (m *mockPlaybackHandle) Destroy() {
	m.mu.Lock()
	m.destroyed = true
	m.destroyCount++
	m.mu.Unlock()
}

func (m *mockPlaybackHandle) isDestroyed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.destroyed
}

func (m *mockPlaybackHandle) stats() (destroyed bool, destroyCount, pauseCount, playCount int, volume float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.destroyed, m.destroyCount, m.pauseCount, m.playCount, m.volume
}

func (m *mockPlaybackHandle) getLastSeek() time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastSeek
}

func (m *mockPlaybackHandle) NativeView() ui.NativeWebView { return nil }

func (m *mockPlaybackHandle) emit(st videoplayer.State) {
	m.mu.Lock()
	m.state = st
	cb := m.onState
	m.mu.Unlock()
	if cb != nil {
		cb(st)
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
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, name+".png"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := png.Encode(f, tt.Image()); err != nil {
		t.Fatal(err)
	}
}

func TestFormatHelpersAndSafeLinks(t *testing.T) {
	t.Parallel()
	if got := SiteLabel("bilibili"); got != "B 站" {
		t.Fatalf("SiteLabel(bilibili) = %q", got)
	}
	if got := FormatDuration(0); got != "" {
		t.Fatalf("unknown duration 0 must return empty string, got %q", got)
	}
	if got := FormatDuration(125); got != "02:05" {
		t.Fatalf("FormatDuration(125) = %q", got)
	}
	if got := FormatDuration(3665); got != "1:01:05" {
		t.Fatalf("FormatDuration(3665) = %q", got)
	}
	links := ExtractLinks("看这里 https://example.com/post?a=1 和 https://en.wikipedia.org/wiki/Go_(programming_language) 及 https://zh.wikipedia.org/wiki/人工智能，跳过 https://video.twimg.com/a.mp4 和 javascript:alert(1)", []companionapi.TextLink{
		{Label: "恶意", URL: "sinaweibo://userinfo?uid=1"},
		{Label: "签名流", URL: "https://example.com/dl?auth_token=SECRET&ct0=CSRF"},
		{Label: "官网", URL: "https://trace.example.org/docs"},
	})
	if len(links) != 4 {
		t.Fatalf("expected 4 safe links, got %+v", links)
	}
	if links[0].URL != "https://trace.example.org/docs" ||
		links[1].URL != "https://example.com/post?a=1" ||
		links[2].URL != "https://en.wikipedia.org/wiki/Go_(programming_language)" ||
		links[3].URL != "https://zh.wikipedia.org/wiki/%E4%BA%BA%E5%B7%A5%E6%99%BA%E8%83%BD" {
		t.Fatalf("unexpected extracted links: %+v", links)
	}
	for _, bad := range []string{
		"http://:8080/path",
		"https://user:pass@example.com/secret",
		`https://example.com/a\b`,
		"https://video.twimg.com/ext_tw_video/1/a.mp4",
		"https://ton.x.com/i/ton/1",
		"https://f.video.weibocdn.com/a.mp4?Expires=1&ssig=abc",
		"https://example.com/file?X-Amz-Signature=deadbeef",
	} {
		if IsSafeExternalURL(bad) {
			t.Fatalf("IsSafeExternalURL(%q) = true, want false", bad)
		}
	}
}

func TestExtractLinksVariableWidthLowercaseUnicodeNoPanic(t *testing.T) {
	t.Parallel()
	// Turkish 'İ' (U+0130) expands from 2 bytes to 3 bytes under strings.ToLower;
	// scanMobileInlineURLs must use equal-byte-length ASCII lowercasing.
	links1 := ExtractLinks("İstanbul https://example.com/istanbul-ok 结束", nil)
	if len(links1) != 1 || links1[0].URL != "https://example.com/istanbul-ok" {
		t.Fatalf("ExtractLinks(İstanbul + https://) = %+v", links1)
	}

	links2 := ExtractLinks("İİİİİİİİİİİİİİİhttps://a.co", nil)
	if len(links2) != 1 || links2[0].URL != "https://a.co" {
		t.Fatalf("ExtractLinks(repeated İ + https://a.co) = %+v", links2)
	}

	links3 := ExtractLinks("İstanbul HTTP://Example.com/MixedCase 和 İİİ https://example.org/second", nil)
	if len(links3) != 2 || links3[0].URL != "http://Example.com/MixedCase" || links3[1].URL != "https://example.org/second" {
		t.Fatalf("ExtractLinks(mixed case + multiple İ) = %+v", links3)
	}
}

func TestExtractLinksForSiteXMentions(t *testing.T) {
	t.Parallel()
	body := "感谢@cjk_user分享 出镜/@model_x 联名 @alpha_1 和 ＠full_u 以及 @alpha_1 重复，忽略 foo@bar.com 联系@example.com @abcdefghijklmnop @_ @types/node @fed@host https://youtube.com/@yt_chan youtube.com/@yt_bare 链接 https://docs.example.dev/spec"
	got := ExtractLinksForSite("x", body, nil)
	want := []companionapi.TextLink{
		{Label: "youtube.com/@yt_chan", URL: "https://youtube.com/@yt_chan"},
		{Label: "docs.example.dev/spec", URL: "https://docs.example.dev/spec"},
		{Label: "youtube.com", URL: "https://youtube.com/"},
		{Label: "@cjk_user", URL: "https://x.com/cjk_user"},
		{Label: "@model_x", URL: "https://x.com/model_x"},
		{Label: "@alpha_1", URL: "https://x.com/alpha_1"},
		{Label: "@full_u", URL: "https://x.com/full_u"},
	}
	if len(got) != len(want) {
		t.Fatalf("ExtractLinksForSite(x) len=%d got=%+v, want=%+v", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ExtractLinksForSite(x)[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	nonX := ExtractLinksForSite("bilibili", "普通文本 @cjk_user 不转 X 链接", nil)
	if len(nonX) != 0 {
		t.Fatalf("ExtractLinksForSite(bilibili) unexpectedly extracted %+v", nonX)
	}
}

func TestExtractLinksForSiteXHashtags(t *testing.T) {
	t.Parallel()
	body := "新作 #ExampleTag #tag_2026 #コスプレ #アニメー #アニメ・漫画 #中文话题 ＃全角话题 ＃中文话题 " +
		"#pair1/#pair2 #sep1、#sep2 #first#second ❤️#heart_tag @synth_u " +
		"https://example.com/p#section example.com/#bare " +
		"忽略 #123 #2026 #___ #1_2 foo#bar C# &#39; &#x27; ##double #️⃣tag"
	got := ExtractLinksForSite("x", body, nil)
	want := []companionapi.TextLink{
		{Label: "example.com/p#section", URL: "https://example.com/p#section"},
		{Label: "example.com/#bare", URL: "https://example.com/#bare"},
		{Label: "@synth_u", URL: "https://x.com/synth_u"},
		{Label: "#ExampleTag", URL: "https://x.com/hashtag/ExampleTag"},
		{Label: "#tag_2026", URL: "https://x.com/hashtag/tag_2026"},
		{Label: "#コスプレ", URL: "https://x.com/hashtag/%E3%82%B3%E3%82%B9%E3%83%97%E3%83%AC"},
		{Label: "#アニメー", URL: "https://x.com/hashtag/%E3%82%A2%E3%83%8B%E3%83%A1%E3%83%BC"},
		{Label: "#アニメ", URL: "https://x.com/hashtag/%E3%82%A2%E3%83%8B%E3%83%A1"},
		{Label: "#中文话题", URL: "https://x.com/hashtag/%E4%B8%AD%E6%96%87%E8%AF%9D%E9%A2%98"},
		{Label: "#全角话题", URL: "https://x.com/hashtag/%E5%85%A8%E8%A7%92%E8%AF%9D%E9%A2%98"},
		{Label: "#pair1", URL: "https://x.com/hashtag/pair1"},
		{Label: "#pair2", URL: "https://x.com/hashtag/pair2"},
		{Label: "#sep1", URL: "https://x.com/hashtag/sep1"},
		{Label: "#sep2", URL: "https://x.com/hashtag/sep2"},
		{Label: "#first", URL: "https://x.com/hashtag/first"},
		{Label: "#heart_tag", URL: "https://x.com/hashtag/heart_tag"},
	}
	if len(got) != len(want) {
		t.Fatalf("ExtractLinksForSite(x hashtags) len=%d got=%+v, want=%+v", len(got), got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ExtractLinksForSite(x hashtags)[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	for _, siteID := range []string{"", "bilibili", "weibo"} {
		if nonX := ExtractLinksForSite(siteID, "普通文本 #ExampleTag #中文话题 ＃全角话题", nil); len(nonX) != 0 {
			t.Fatalf("ExtractLinksForSite(%q) unexpectedly extracted X hashtags: %+v", siteID, nonX)
		}
	}
	dyGot := ExtractLinksForSite("douyin", "普通文本 #ExampleTag #中文话题 ＃全角话题", nil)
	wantDy := []companionapi.TextLink{
		{Label: "#ExampleTag", URL: "https://www.douyin.com/search/ExampleTag?type=general"},
		{Label: "#中文话题", URL: "https://www.douyin.com/search/%E4%B8%AD%E6%96%87%E8%AF%9D%E9%A2%98?type=general"},
	}
	if len(dyGot) != len(wantDy) || dyGot[0] != wantDy[0] || dyGot[1] != wantDy[1] {
		t.Fatalf("ExtractLinksForSite(douyin) = %+v, want %+v", dyGot, wantDy)
	}
}

func TestExtractLinksForSiteAll4SitesAndBoundaries(t *testing.T) {
	t.Parallel()
	// 1. Weibo: paired #话题#, #名称[超话]#, @昵称 (incl. //@昵称:), paired $股票$, legacy sinaweibo:// & parenthesized labels.
	wbText := "长微博 #系统工程# #摄影[超话]# #话题1##话题2# //@测试博主:同意 @技术-频道 关注 $贵州茅台 sh600519$ 和 $英伟达 NVDA$ " +
		"旧缓存 合成超话 (sinaweibo://pageinfo?containerid=100808synth01&extparam=合成超话) 旧主页 合成博主 (sinaweibo://userinfo?uid=500000001) " +
		"旧链接 说明文档 (https://weibo.com/ttarticle/p/show?id=1001) " +
		"反例 C# 编程 # ##double# #   # a@b.com first.last@example.org a_b@c.cn a-b@d.net 联系@example.com @12345 @___ @@dup " +
		"$10 to $20 $100 $19.99$ $a$ $带逗号，无效$ $foo.bar$ BV1xx411c7mD av170001 cv12345 $BTC"
	wbGot := ExtractLinksForSite("weibo", wbText, []companionapi.TextLink{
		{Label: "#结构话题#", URL: "https://weibo.com/p/100808struct01"},
		{Label: "摄影超话", URL: "https://weibo.com/p/100808photo01"},
	})
	wantWB := []companionapi.TextLink{
		{Label: "#结构话题#", URL: "https://weibo.com/p/100808struct01"},
		{Label: "摄影超话", URL: "https://weibo.com/p/100808photo01"},
		{Label: "合成超话", URL: "https://weibo.com/p/100808synth01"},
		{Label: "合成博主", URL: "https://weibo.com/u/500000001"},
		{Label: "说明文档", URL: "https://weibo.com/ttarticle/p/show?id=1001"},
		{Label: "#系统工程#", URL: "https://s.weibo.com/weibo?q=%23%E7%B3%BB%E7%BB%9F%E5%B7%A5%E7%A8%8B%23"},
		{Label: "#话题1#", URL: "https://s.weibo.com/weibo?q=%23%E8%AF%9D%E9%A2%981%23"},
		{Label: "#话题2#", URL: "https://s.weibo.com/weibo?q=%23%E8%AF%9D%E9%A2%982%23"},
		{Label: "$贵州茅台 sh600519$", URL: "https://s.weibo.com/weibo?q=%24%E8%B4%B5%E5%B7%9E%E8%8C%85%E5%8F%B0+sh600519%24"},
		{Label: "$英伟达 NVDA$", URL: "https://s.weibo.com/weibo?q=%24%E8%8B%B1%E4%BC%9F%E8%BE%BE+NVDA%24"},
		{Label: "@测试博主", URL: "https://weibo.com/n/%E6%B5%8B%E8%AF%95%E5%8D%9A%E4%B8%BB"},
		{Label: "@技术-频道", URL: "https://weibo.com/n/%E6%8A%80%E6%9C%AF-%E9%A2%91%E9%81%93"},
	}
	if len(wbGot) != len(wantWB) {
		t.Fatalf("ExtractLinksForSite(weibo) len=%d\ngot =%+v\nwant=%+v", len(wbGot), wbGot, wantWB)
	}
	for i := range wantWB {
		if wbGot[i] != wantWB[i] {
			t.Fatalf("ExtractLinksForSite(weibo)[%d] = %+v, want %+v", i, wbGot[i], wantWB[i])
		}
	}
	// Verify fallback supertopic when NOT in explicit links strips [超话] in query!
	wbFallback := ExtractLinksForSite("weibo", "长文末尾 #极光[超话]# 打卡", nil)
	if len(wbFallback) != 1 || wbFallback[0].Label != "极光超话" || wbFallback[0].URL != "https://s.weibo.com/weibo?q=%23%E6%9E%81%E5%85%89%23" {
		t.Fatalf("ExtractLinksForSite(weibo fallback supertopic) = %+v", wbFallback)
	}

	// 2. Bilibili: BV1, av, cv, paired #话题#, bare domains with expanded TLDs, strict negative boundaries.
	biliText := "看BV1xx411c7mD和转av170001以及AV99、专栏cv12345与CV88，参与 #开源工具# 讨论，访问 demo.ai tool.sh/docs site.me app.xyz news.tw blog.jp/a radio.fm " +
		"反例 java8 have1 csv1 recv2 opencv4 my_cv1 av123_x av0 cv0 BV10OIl12345 BV1xx411c7m BV1xx411c7mDX av1234567890123 cv12345678901 C# 教程 # @synth_u $BTC"
	biliGot := ExtractLinksForSite("bilibili", biliText, []companionapi.TextLink{
		{Label: "#官方活动#", URL: "https://www.bilibili.com/blackboard/topic-synth.html"},
	})
	wantBili := []companionapi.TextLink{
		{Label: "#官方活动#", URL: "https://www.bilibili.com/blackboard/topic-synth.html"},
		{Label: "demo.ai", URL: "https://demo.ai"},
		{Label: "tool.sh/docs", URL: "https://tool.sh/docs"},
		{Label: "site.me", URL: "https://site.me"},
		{Label: "app.xyz", URL: "https://app.xyz"},
		{Label: "news.tw", URL: "https://news.tw"},
		{Label: "blog.jp/a", URL: "https://blog.jp/a"},
		{Label: "radio.fm", URL: "https://radio.fm"},
		{Label: "#开源工具#", URL: "https://search.bilibili.com/all?keyword=%E5%BC%80%E6%BA%90%E5%B7%A5%E5%85%B7"},
		{Label: "BV1xx411c7mD", URL: "https://www.bilibili.com/video/BV1xx411c7mD"},
		{Label: "av170001", URL: "https://www.bilibili.com/video/av170001"},
		{Label: "AV99", URL: "https://www.bilibili.com/video/av99"},
		{Label: "cv12345", URL: "https://www.bilibili.com/read/cv12345"},
		{Label: "CV88", URL: "https://www.bilibili.com/read/cv88"},
	}
	if len(biliGot) != len(wantBili) {
		t.Fatalf("ExtractLinksForSite(bilibili) len=%d\ngot =%+v\nwant=%+v", len(biliGot), biliGot, wantBili)
	}
	for i := range wantBili {
		if biliGot[i] != wantBili[i] {
			t.Fatalf("ExtractLinksForSite(bilibili)[%d] = %+v, want %+v", i, biliGot[i], wantBili[i])
		}
	}

	// 3. Douyin: clickable #话题 with Pass 2 structured hashtag_id override & strict negative boundaries.
	dyText := "好看#风光摄影#旅行日记 #结构话题 反例 #123 #1 #___ C# foo#bar foo_#bar ## ##double &#39; BV1xx411c7mD @synth_u $BTC"
	dyGot := ExtractLinksForSite("douyin", dyText, []companionapi.TextLink{
		{Label: "#结构话题", URL: "https://www.douyin.com/hashtag/987654321"},
	})
	wantDy2 := []companionapi.TextLink{
		{Label: "#结构话题", URL: "https://www.douyin.com/hashtag/987654321"},
		{Label: "#风光摄影", URL: "https://www.douyin.com/search/%E9%A3%8E%E5%85%89%E6%91%84%E5%BD%B1?type=general"},
		{Label: "#旅行日记", URL: "https://www.douyin.com/search/%E6%97%85%E8%A1%8C%E6%97%A5%E8%AE%B0?type=general"},
	}
	if len(dyGot) != len(wantDy2) {
		t.Fatalf("ExtractLinksForSite(douyin) len=%d\ngot =%+v\nwant=%+v", len(dyGot), dyGot, wantDy2)
	}
	for i := range wantDy2 {
		if dyGot[i] != wantDy2[i] {
			t.Fatalf("ExtractLinksForSite(douyin)[%d] = %+v, want %+v", i, dyGot[i], wantDy2[i])
		}
	}

	// 4. X: $CASHTAG + strict negative boundaries (coexisting with @handle & #hashtag).
	xText := "Watch $BTC ($NVDA) 关注$BRK_B财报 and $a. Also @synth_x #SynthTag " +
		"Reject $100 $19.99 $PATH_VAR $HOME/bin $obj.prop $fn(x) $var=1 $x$ foo$BTC \\$BTC $$BTC $ABCDEFG $BRK_1 BV1xx411c7mD"
	xGot := ExtractLinksForSite("x", xText, nil)
	wantX := []companionapi.TextLink{
		{Label: "@synth_x", URL: "https://x.com/synth_x"},
		{Label: "#SynthTag", URL: "https://x.com/hashtag/SynthTag"},
		{Label: "$BTC", URL: "https://x.com/search?q=%24BTC&src=cashtag_click"},
		{Label: "$NVDA", URL: "https://x.com/search?q=%24NVDA&src=cashtag_click"},
		{Label: "$BRK_B", URL: "https://x.com/search?q=%24BRK_B&src=cashtag_click"},
		{Label: "$a", URL: "https://x.com/search?q=%24a&src=cashtag_click"},
	}
	if len(xGot) != len(wantX) {
		t.Fatalf("ExtractLinksForSite(x cashtags) len=%d\ngot =%+v\nwant=%+v", len(xGot), xGot, wantX)
	}
	for i := range wantX {
		if xGot[i] != wantX[i] {
			t.Fatalf("ExtractLinksForSite(x cashtags)[%d] = %+v, want %+v", i, xGot[i], wantX[i])
		}
	}

	// 5. Security: Bilibili & Douyin raw media CDN hosts must be rejected everywhere.
	for _, cdnURL := range []string{
		"https://hdslb.com/a.jpg",
		"https://i0.hdslb.com/bfs/archive/synth.jpg",
		"https://bilivideo.com/v.m4s",
		"https://upos-sz-mirror.bilivideo.com/upgcxcode/v.m4s",
		"https://bilivideo.cn/v.m4s",
		"https://xy.bilivideo.cn/v.m4s",
		"https://douyinvod.com/v.mp4",
		"https://v26-web.douyinvod.com/v.mp4",
		"https://douyinpic.com/p.jpeg",
		"https://p3-pc.douyinpic.com/p.jpeg",
		"https://byteimg.com/p.webp",
		"https://p1.byteimg.com/p.webp",
		"https://ibytedtos.com/p.png",
		"https://lf3.ibytedtos.com/p.png",
		"https://snssdk.com/api",
		"https://aweme.snssdk.com/aweme/v1/play/",
	} {
		if IsSafeExternalURL(cdnURL) {
			t.Fatalf("IsSafeExternalURL(%q) = true, want false (CDN host)", cdnURL)
		}
		if got := ExtractLinksForSite("bilibili", "看 "+cdnURL, nil); len(got) != 0 {
			t.Fatalf("ExtractLinksForSite leaked CDN URL %q: %+v", cdnURL, got)
		}
	}
}

func TestImageViewerWeiboNoWatermarkOriginalAndLivePhoto(t *testing.T) {
	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
	})
	defer cleanup()

	var createdMu sync.Mutex
	var created []*mockPlaybackHandle
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		h := &mockPlaybackHandle{source: source, opts: opts}
		createdMu.Lock()
		created = append(created, h)
		createdMu.Unlock()
		return h, nil
	})
	defer SetPlayerFactoryForTest(nil)

	items := []ImageItem{
		{
			ItemKey:            "weibo_1",
			RelPath:            "images/01.jpg",
			NoWatermarkRelPath: "images/01_nowm.jpg",
		},
		{
			ItemKey:       "weibo_1",
			RelPath:       "images/02.jpg",
			MotionRelPath: "images/02_live.mp4",
		},
	}

	closed := false
	v := NewImageViewer(fh, items, 0, func() { closed = true })
	defer v.Close()

	view := func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		v.View(c)
	}

	notify := make(chan struct{}, 16)
	fh.setOnUpdate(func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	})
	tt := newMobileTester(view, 412, 915)
	// Let initial image load.
	for range 10 {
		tt.Frame()
		select {
		case <-notify:
		case <-time.After(10 * time.Millisecond):
		}
	}

	// Default uses ?w=2560 and shows Weibo 原图 / 无水印 toggle + 查看原图.
	if got := v.ActivePath(0); !strings.HasSuffix(got, "/images/01.jpg?w=2560") {
		t.Fatalf("expected default ?w=2560 path, got %q", got)
	}
	if !tt.HasText("1 / 2") || !tt.HasText("无水印") || !tt.HasText("查看原图") {
		t.Fatalf("missing expected viewer controls; texts=%v", tt.Texts())
	}
	assertNoHorizontalOverflow(t, tt, 412)
	saveOptionalShot(t, tt, "mediaview-image-weibo-412x915")

	// Toggle Weibo 无水印.
	if err := tt.Click("切换无水印"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if got := v.ActivePath(0); !strings.HasSuffix(got, "/images/01_nowm.jpg?w=2560") {
		t.Fatalf("expected no-watermark path, got %q", got)
	}

	// Click 查看原图 -> removes ?w=2560.
	if err := tt.Click("查看原图"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if got := v.ActivePath(0); strings.Contains(got, "?w=") || !strings.HasSuffix(got, "/images/01_nowm.jpg") {
		t.Fatalf("expected original full file path without ?w=, got %q", got)
	}

	// Navigate to image 2 (live photo without image_nowm): toggle hides, 实况 badge shows, clip starts!
	if err := tt.Click("下一张"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if !tt.HasText("2 / 2") || !tt.HasText("实况") {
		t.Fatalf("expected 2 / 2 and 实况 badge; texts=%v", tt.Texts())
	}
	if _, hasNoWM := tt.Find("切换无水印"); hasNoWM {
		t.Fatal("Weibo 无水印 toggle must hide on image without image_nowm")
	}
	createdMu.Lock()
	motionCount := len(created)
	var motionHandle *mockPlaybackHandle
	if motionCount > 0 {
		motionHandle = created[0]
	}
	createdMu.Unlock()
	if motionCount != 1 || !strings.Contains(motionHandle.source, "http://127.0.0.1:") || !strings.Contains(motionHandle.source, "02_live.mp4") {
		t.Fatalf("expected live photo clip auto-play over loopback proxy, got count=%d handle=%+v", motionCount, motionHandle)
	}

	// Responsive sizes 360x800 and 800x1280.
	for _, sz := range [][2]int{{360, 800}, {800, 1280}} {
		tt.SetSize(sz[0], sz[1])
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, sz[0])
	}

	// Closing revokes ticket & destroys motion player.
	v.Close()
	if !closed {
		t.Fatal("expected onClose callback")
	}
	motionHandle.mu.Lock()
	destroyed := motionHandle.destroyed
	motionHandle.mu.Unlock()
	if !destroyed {
		t.Fatal("expected motion clip player destroyed on close")
	}
}

func TestVideoPlayerTwoLayerCodecCheckMultiPAndSequentialLive(t *testing.T) {
	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
	})
	defer cleanup()

	// 1. Layer-1 MediaCodecList pre-check blocks AV1 before creating player.
	codeccheck.SetProbeForTest(func(mime string, w, h int) (bool, bool) {
		if mime == "video/av01" {
			return false, true
		}
		return true, true
	})
	defer codeccheck.SetProbeForTest(nil)

	playerStarts := 0
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		playerStarts++
		return &mockPlaybackHandle{source: source, opts: opts}, nil
	})
	defer SetPlayerFactoryForTest(nil)

	vpAV1 := NewVideoPlayer(fh, VideoRequest{
		ItemKey: "bili_av1",
		Title:   "AV1 4K 测试视频",
		Tracks: []VideoTrack{{
			Label:          "P1",
			RelPath:        "video.mp4",
			CodecHint:      "av01.0.08M.08",
			QualitySummary: "4K · AV1",
			Width:          3840,
			Height:         2160,
		}},
	}, nil)
	defer vpAV1.Close()

	ttAV1 := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		vpAV1.View(c)
	}, 412, 915)
	if playerStarts != 0 {
		t.Fatalf("Layer-1 precheck should prevent starting player for unsupported AV1, got %d starts", playerStarts)
	}
	if !ttAV1.HasText("这台手机不能播放 AV1 视频") {
		t.Fatalf("expected explicit AV1 unsupported message, got texts=%v", ttAV1.Texts())
	}
	assertNoHorizontalOverflow(t, ttAV1, 412)
	saveOptionalShot(t, ttAV1, "mediaview-video-unsupported-av1-412x915")

	// 2. Layer-2 runtime fallback: Android MediaPlayer silent video drop (Ready=true, Width=0, Height=0).
	codeccheck.SetProbeForTest(nil) // simulate unknown pre-check
	var lastHandle *mockPlaybackHandle
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		lastHandle = &mockPlaybackHandle{source: source, opts: opts}
		return lastHandle, nil
	})

	vpDrop := NewVideoPlayer(fh, VideoRequest{
		ItemKey: "bili_hevc",
		Title:   "HEVC 静默黑屏兜底",
		Tracks: []VideoTrack{{
			Label:          "P1",
			RelPath:        "video.mp4",
			CodecHint:      "HEVC",
			QualitySummary: "1080P · HEVC",
		}},
	}, nil)
	defer vpDrop.Close()
	ttDrop := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		vpDrop.View(c)
	}, 412, 915)
	if lastHandle == nil {
		t.Fatal("expected player created when pre-check is unknown")
	}
	lastHandle.emit(videoplayer.State{Ready: true, Playing: true, Width: 0, Height: 0})
	ttDrop.Frame()
	if !ttDrop.HasText("这台手机不能播放 HEVC 视频") {
		t.Fatalf("expected runtime Width=0&&Height=0 fallback message, got texts=%v", ttDrop.Texts())
	}

	// 3. Multi-P picker + landscape orientation toggle + sequential multi-part live recording.
	var orientations []mygo.Orientation
	SetOrientationSetterForTest(func(o mygo.Orientation) {
		orientations = append(orientations, o)
	})
	defer SetOrientationSetterForTest(nil)

	var handles []*mockPlaybackHandle
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		h := &mockPlaybackHandle{source: source, opts: opts}
		handles = append(handles, h)
		return h, nil
	})

	vpLive := NewVideoPlayer(fh, VideoRequest{
		ItemKey:         "live_rec_1",
		Title:           "晚间直播录像",
		IsLiveRecording: true,
		Tracks: []VideoTrack{
			{Label: "第 1 段", RelPath: "live_001.mp4", DurationSec: 600, CodecHint: "AVC", QualitySummary: "原画 · AVC"},
			{Label: "第 2 段", RelPath: "live_002.mp4", DurationSec: 420, CodecHint: "AVC", QualitySummary: "原画 · AVC"},
		},
	}, nil)
	defer vpLive.Close()

	ttLive := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		vpLive.View(c)
	}, 412, 915)

	if len(handles) != 1 || !strings.Contains(handles[0].source, "live_001.mp4") {
		t.Fatalf("expected segment 1 playing over loopback proxy, got %+v", handles)
	}
	handles[0].emit(videoplayer.State{Ready: true, Playing: true, Width: 1920, Height: 1080, Duration: 600 * time.Second, Position: 120 * time.Second})
	ttLive.Frame()
	assertNoHorizontalOverflow(t, ttLive, 412)
	saveOptionalShot(t, ttLive, "mediaview-video-player-412x915")

	// Toggle landscape fullscreen.
	if err := ttLive.Click("横屏全屏"); err != nil {
		t.Fatal(err)
	}
	ttLive.Frame()
	if len(orientations) == 0 || orientations[len(orientations)-1] != mygo.OrientationLandscape {
		t.Fatalf("expected OrientationLandscape set, got %v", orientations)
	}

	// Segment 1 ends -> automatically advances to segment 2!
	handles[0].emit(videoplayer.State{Ready: true, Ended: true, Width: 1920, Height: 1080})
	ttLive.Frame()
	if vpLive.CurrentIndex() != 1 || len(handles) != 2 || !strings.Contains(handles[1].source, "live_002.mp4") {
		t.Fatalf("expected auto-advance to segment 2, idx=%d handles=%d", vpLive.CurrentIndex(), len(handles))
	}

	// Open segment picker sheet and switch back to segment 1.
	if err := ttLive.Click("分段 (2)"); err != nil {
		t.Fatal(err)
	}
	settleAnim(ttLive)
	if err := ttLive.Click("分段 1 · 第 1 段"); err != nil {
		t.Fatal(err)
	}
	settleAnim(ttLive)
	if vpLive.CurrentIndex() != 0 {
		t.Fatalf("expected switched back to segment 0 via sheet, got %d", vpLive.CurrentIndex())
	}

	// CloseAllActive resets orientation and stops player.
	CloseAllActive()
	if orientations[len(orientations)-1] != mygo.OrientationAny {
		t.Fatalf("expected orientation restored to OrientationAny on close, got %v", orientations)
	}
}

func TestVideoPlayerDanmakuSubtitlesChaptersAndLivePreview(t *testing.T) {
	danmakuXML := `<?xml version="1.0" encoding="UTF-8"?><i>` +
		`<d p="10.0,1,25,16777215,1700000001,0,abc,1001">前方高能弹幕</d>` +
		`<d p="10.5,5,25,16711680,1700000002,0,abc,1002">顶部置顶弹幕</d>` +
		`<d p="65.0,4,25,65280,1700000003,0,abc,1003">第二章节底部弹幕</d>` +
		`</i>`
	subZH := "WEBVTT\n\n00:00:08.000 --> 00:00:15.000\n欢迎收看第一章节\n\n00:01:00.000 --> 00:01:10.000\n这里是正片内容\n"
	subEN := "1\n00:00:08,000 --> 00:00:15,000\nWelcome to chapter one\n\n2\n00:01:00,000 --> 00:01:10,000\nMain feature begins\n"

	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		switch {
		case strings.HasSuffix(r.URL.Path, "/danmaku.xml"):
			_, _ = w.Write([]byte(danmakuXML))
		case strings.HasSuffix(r.URL.Path, "/zh-CN.vtt"):
			_, _ = w.Write([]byte(subZH))
		case strings.HasSuffix(r.URL.Path, "/en-US.srt"):
			_, _ = w.Write([]byte(subEN))
		default:
			w.WriteHeader(http.StatusOK)
		}
	})
	defer cleanup()

	codeccheck.SetProbeForTest(func(string, int, int) (bool, bool) { return true, true })
	defer codeccheck.SetProbeForTest(nil)

	var handle *mockPlaybackHandle
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		handle = &mockPlaybackHandle{source: source, opts: opts}
		return handle, nil
	})
	defer SetPlayerFactoryForTest(nil)

	vp := NewVideoPlayer(fh, VideoRequest{
		ItemKey: "bili_v2_demo",
		Title:   "弹幕字幕与章节演示视频",
		Tracks: []VideoTrack{{
			Label:          "P1 正片",
			RelPath:        "video.mp4",
			DurationSec:    180,
			CodecHint:      "avc1",
			QualitySummary: "1080P · AVC",
			DanmakuRelPath: "danmaku.xml",
			Subtitles: []SubtitleSource{
				{Lang: "zh-CN", Label: "中文（简体）", RelPath: "zh-CN.vtt"},
				{Lang: "en-US", Label: "English", AI: true, RelPath: "en-US.srt"},
			},
			Chapters: []VideoChapter{
				{FromSec: 0, ToSec: 60, Title: "开场"},
				{FromSec: 60, ToSec: 180, Title: "正片"},
			},
		}},
	}, nil)
	defer vp.Close()

	notify := make(chan struct{}, 32)
	fh.setOnUpdate(func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	})

	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		vp.View(c)
	}, 412, 915)

	// Wait for async in-memory danmaku XML fetch.
	deadline := time.Now().Add(2 * time.Second)
	for vp.DanmakuCount() == 0 && time.Now().Before(deadline) {
		select {
		case <-notify:
		case <-time.After(15 * time.Millisecond):
		}
		tt.Frame()
	}
	if vp.DanmakuCount() != 3 {
		t.Fatalf("expected 3 parsed in-memory danmaku items, got %d", vp.DanmakuCount())
	}

	// Emit playback at t=11s: rolling + top danmaku visible.
	handle.emit(videoplayer.State{
		Ready:    true,
		Playing:  true,
		Width:    1920,
		Height:   1080,
		Duration: 180 * time.Second,
		Position: 11 * time.Second,
	})
	tt.Frame()
	vis := vp.VisibleDanmaku(412, 600)
	if len(vis) != 2 {
		t.Fatalf("expected 2 visible danmaku at t=11s, got %d (%+v)", len(vis), vis)
	}

	// Open "弹幕与字幕设置" sheet and select 中文（简体） subtitle + change opacity & density.
	if err := tt.Click("弹幕与字幕设置"); err != nil {
		t.Fatalf("click options sheet: %v", err)
	}
	settleAnim(tt)
	if !tt.HasText("已加载 3 条弹幕（仅内存，不落盘）") {
		t.Fatalf("expected danmaku count status in options sheet, texts=%v", tt.Texts())
	}
	if err := tt.Click("选择字幕：中文（简体）"); err != nil {
		t.Fatalf("select zh-CN subtitle: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for vp.ActiveSubtitle() == "" && time.Now().Before(deadline) {
		select {
		case <-notify:
		case <-time.After(15 * time.Millisecond):
		}
		tt.Frame()
	}
	if got := vp.ActiveSubtitle(); got != "欢迎收看第一章节" {
		t.Fatalf("expected active zh-CN subtitle at t=11s, got %q", got)
	}
	if err := tt.Click("弹幕透明度：60%"); err != nil {
		t.Fatalf("click opacity 60%%: %v", err)
	}
	if err := tt.Click("弹幕密度：低"); err != nil {
		t.Fatalf("click density low: %v", err)
	}
	// Close sheet cleanly and verify subtitle caption + chapters + zero overflow across 360/412/800.
	vp.optionsOpen = false
	settleAnim(tt)
	if !tt.HasText("欢迎收看第一章节") {
		t.Fatalf("expected rendered subtitle caption in player view, texts=%v", tt.Texts())
	}
	saveOptionalShot(t, tt, "mediaview-video-danmaku-sub-chapters-412x915")

	for _, sz := range [][2]int{{360, 800}, {412, 915}, {800, 1280}} {
		tt.SetSize(sz[0], sz[1])
		tt.Frame()
		assertNoHorizontalOverflow(t, tt, sz[0])
	}

	// Tap chapter 2 ("01:00 正片") -> seeks player to 60s and updates subtitle immediately!
	if err := tt.Click("章节跳转：01:00 正片"); err != nil {
		t.Fatalf("click chapter 2: %v", err)
	}
	tt.Frame()
	if gotSeek := handle.getLastSeek(); gotSeek != 60*time.Second {
		t.Fatalf("expected seek to 60s on chapter tap, got %v", gotSeek)
	}
	if got := vp.ActiveSubtitle(); got != "这里是正片内容" {
		t.Fatalf("expected chapter 2 subtitle after chapter seek, got %q", got)
	}

	// Switch to AI English SRT subtitle track.
	vp.SelectSubtitle("en-US")
	deadline = time.Now().Add(2 * time.Second)
	for vp.ActiveSubtitle() != "Main feature begins" && time.Now().Before(deadline) {
		select {
		case <-notify:
		case <-time.After(15 * time.Millisecond):
		}
		tt.Frame()
	}
	if got := vp.ActiveSubtitle(); got != "Main feature begins" {
		t.Fatalf("expected English SRT cue at 60s, got %q", got)
	}

	// Toggle danmaku off -> zero visible danmaku.
	vp.SetDanmakuEnabled(false)
	if visOff := vp.VisibleDanmaku(412, 600); len(visOff) != 0 {
		t.Fatalf("expected zero visible danmaku when disabled, got %d", len(visOff))
	}

	// Closing wipes in-memory danmaku & subtitle buffers.
	vp.Close()
	if vp.DanmakuCount() != 0 || vp.ActiveSubtitle() != "" {
		t.Fatalf("expected danmaku & subtitle memory buffers wiped on close")
	}

	// 2. Live recording real-time preview mode + clean teardown.
	revoked := false
	SetLivePreviewTicketIssuerForTest(func(proxy *companionclient.MediaProxy, recKey string) (string, string, error) {
		if recKey != "bilibili:1001" {
			t.Fatalf("unexpected live recording key: %q", recKey)
		}
		return "http://127.0.0.1:45678/live/preview.m3u8?ticket=t-live-1", "t-live-1", nil
	})
	defer SetLivePreviewTicketIssuerForTest(nil)

	var previewHandle *mockPlaybackHandle
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		previewHandle = &mockPlaybackHandle{source: source, opts: opts}
		return previewHandle, nil
	})
	vpPreview := NewVideoPlayer(fh, VideoRequest{
		Title:            "主播正在直播",
		IsLivePreview:    true,
		LiveRecordingKey: "bilibili:1001",
		Tracks:           []VideoTrack{{Label: "主播正在直播", CodecHint: "AVC"}},
	}, func() { revoked = true })
	ttPrev := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		vpPreview.View(c)
	}, 360, 800)
	if previewHandle == nil || !strings.Contains(previewHandle.source, "preview.m3u8") {
		t.Fatalf("expected live preview player started with HLS URL, got %+v", previewHandle)
	}
	previewHandle.emit(videoplayer.State{Ready: true, Playing: true, Width: 1280, Height: 720, Position: 18 * time.Second})
	ttPrev.Frame()
	if !ttPrev.HasText("实时预览") {
		t.Fatalf("expected 实时预览 badge in live preview player, texts=%v", ttPrev.Texts())
	}
	if _, hasSeek := ttPrev.Find("播放进度"); hasSeek {
		t.Fatal("live preview must hide progress seek slider")
	}
	assertNoHorizontalOverflow(t, ttPrev, 360)

	CloseAllActive()
	if !revoked || !previewHandle.isDestroyed() {
		t.Fatalf("expected CloseAllActive to destroy live preview handle and close window")
	}
}

func TestVideoPlayerExitBackPauseOverlapAndStreamCancel(t *testing.T) {
	codeccheck.SetProbeForTest(func(mime string, w, h int) (bool, bool) {
		return true, true
	})
	defer codeccheck.SetProbeForTest(nil)
	defer SetPlayerFactoryForTest(nil)
	defer CloseAllActive()

	danmakuStarted := make(chan struct{}, 1)
	danmakuCanceled := make(chan struct{}, 1)
	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/P01.danmaku.xml") {
			select {
			case danmakuStarted <- struct{}{}:
			default:
			}
			<-r.Context().Done()
			select {
			case danmakuCanceled <- struct{}{}:
			default:
			}
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("synthetic-mp4-bytes"))
	})
	defer cleanup()

	var (
		mu      sync.Mutex
		handles []*mockPlaybackHandle
	)
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		h := &mockPlaybackHandle{source: source, opts: opts, volume: 1}
		mu.Lock()
		handles = append(handles, h)
		mu.Unlock()
		return h, nil
	})

	// 1. Close button tap stops & destroys handle, revokes ticket, cancels danmaku fetch, and fires onClose once.
	closeCalls := 0
	vp1 := NewVideoPlayer(fh, VideoRequest{
		ItemKey: "k-exit-1",
		Title:   "关闭按钮测试",
		Tracks: []VideoTrack{{
			Label:          "P1",
			RelPath:        "P01.mp4",
			CodecHint:      "AVC",
			DanmakuRelPath: "P01.danmaku.xml",
		}},
	}, func() { closeCalls++ })
	tt1 := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		vp1.View(c)
	}, 412, 915)
	if len(handles) != 1 {
		t.Fatalf("expected 1 playback handle created, got %d", len(handles))
	}
	select {
	case <-danmakuStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for danmaku fetch to start")
	}
	h1 := handles[0]
	h1.emit(videoplayer.State{Ready: true, Playing: true, Width: 1280, Height: 720, Duration: 60 * time.Second})
	tt1.Frame()

	if err := tt1.Click("关闭播放器"); err != nil {
		t.Fatalf("click close button: %v", err)
	}
	tt1.Frame()
	// Repeated Close calls must be idempotent (single destroy, single onClose callback).
	vp1.Close()
	vp1.Close()
	destroyed, destroyCount, pauseCount, _, vol := h1.stats()
	if !destroyed || destroyCount != 1 || pauseCount < 1 || vol != 0 {
		t.Fatalf("expected single mute+pause+destroy on close, got destroyed=%v destroyCount=%d pauseCount=%d vol=%v", destroyed, destroyCount, pauseCount, vol)
	}
	if closeCalls != 1 || !vp1.IsClosed() || ActiveCount() != 0 {
		t.Fatalf("expected onClose once and ActiveCount=0, got closeCalls=%d closed=%v active=%d", closeCalls, vp1.IsClosed(), ActiveCount())
	}
	select {
	case <-danmakuCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("expected in-flight danmaku fetch canceled on video player close")
	}
	// Proxy ticket must be revoked (403 Forbidden).
	resp, err := http.Get(h1.source)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected revoked ticket to return 403, got %d", resp.StatusCode)
	}
	// Extra frame after close must not recreate playback handles.
	tt1.Frame()
	if len(handles) != 1 {
		t.Fatalf("closed player must not recreate playback handles, got %d", len(handles))
	}

	// 2. Hardware Back (ui.KeyBack) and Escape (ui.KeyEscape) both tear down playback cleanly.
	for _, tc := range []struct {
		name string
		key  ui.Key
	}{
		{name: "KeyBack", key: ui.KeyBack},
		{name: "KeyEscape", key: ui.KeyEscape},
	} {
		closedCount := 0
		before := len(handles)
		vp := NewVideoPlayer(fh, VideoRequest{
			ItemKey: "k-" + tc.name,
			Title:   tc.name,
			Tracks:  []VideoTrack{{Label: "P1", RelPath: "P01.mp4", CodecHint: "AVC"}},
		}, func() { closedCount++ })
		tt := newMobileTester(func(c *ui.Context) {
			c.SetTheme(theme.TraceTheme())
			vp.View(c)
		}, 412, 915)
		if len(handles) != before+1 {
			t.Fatalf("%s: expected new playback handle", tc.name)
		}
		h := handles[len(handles)-1]
		h.emit(videoplayer.State{Ready: true, Playing: true, Width: 1280, Height: 720})
		tt.Frame()
		tt.Key(0, tc.key)
		tt.Frame()
		if !vp.IsClosed() || !h.isDestroyed() || closedCount != 1 {
			t.Fatalf("%s: expected closed+destroyed+onClose=1, got closed=%v destroyed=%v onClose=%d", tc.name, vp.IsClosed(), h.isDestroyed(), closedCount)
		}
	}

	// 3. PauseForLifecycle (Android onPause) while still preparing (!Ready):
	// mutes + pauses immediately AND catches late OnPrepared auto-start, then
	// ResumeFromLifecycle restores volume without auto-playing until user taps Play.
	vpPause := NewVideoPlayer(fh, VideoRequest{
		ItemKey: "k-pause",
		Title:   "生命周期暂停测试",
		Tracks:  []VideoTrack{{Label: "P1", RelPath: "P01.mp4", CodecHint: "AVC"}},
	}, nil)
	ttPause := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		vpPause.View(c)
	}, 412, 915)
	hPause := handles[len(handles)-1]
	PauseAllActive()
	_, _, pausesBeforeReady, _, volBeforeReady := hPause.stats()
	if pausesBeforeReady != 1 || volBeforeReady != 0 {
		t.Fatalf("expected mute+pause while preparing, got pauses=%d vol=%v", pausesBeforeReady, volBeforeReady)
	}
	// Simulate Android MediaPlayer.OnPreparedListener auto-starting after onPause.
	hPause.emit(videoplayer.State{Ready: true, Playing: true, Width: 1280, Height: 720})
	_, _, pausesAfterLateStart, _, volAfterLateStart := hPause.stats()
	if pausesAfterLateStart < 2 || volAfterLateStart != 0 {
		t.Fatalf("expected late Playing state during lifecycle pause to be re-paused+muted, got pauses=%d vol=%v", pausesAfterLateStart, volAfterLateStart)
	}
	// Regaining focus restores volume without auto-playing.
	ResumeLifecycleActive()
	_, _, _, playsAfterResume, volAfterResume := hPause.stats()
	if playsAfterResume != 0 || volAfterResume != 1 {
		t.Fatalf("expected ResumeLifecycleActive to restore volume=1 with 0 Play calls, got plays=%d vol=%v", playsAfterResume, volAfterResume)
	}
	// Explicit user Play tap resumes playback cleanly.
	ttPause.Frame()
	if err := ttPause.Click("播放"); err != nil {
		t.Fatalf("click play after lifecycle pause: %v", err)
	}
	_, _, _, playsAfterClick, _ := hPause.stats()
	if playsAfterClick != 1 {
		t.Fatalf("expected Play button to call Play once, got %d", playsAfterClick)
	}

	// 4. Overlapping OpenVideoPlayer automatically closes previous active player.
	vpSecond := OpenVideoPlayer(fh, VideoRequest{
		ItemKey: "k-overlap",
		Title:   "重叠打开测试",
		Tracks:  []VideoTrack{{Label: "P1", RelPath: "P01.mp4", CodecHint: "AVC"}},
	})
	if vpSecond == nil || !vpPause.IsClosed() || !hPause.isDestroyed() {
		t.Fatalf("expected second OpenVideoPlayer to close & destroy previous player")
	}
	if ActiveCount() != 1 {
		t.Fatalf("expected ActiveCount=1 after overlap open, got %d", ActiveCount())
	}
	hSecond := handles[len(handles)-1]
	CloseAllActive()
	if !hSecond.isDestroyed() || ActiveCount() != 0 {
		t.Fatalf("expected CloseAllActive to destroy second player and clear registry")
	}

	// 5. Stale PlaybackHandle created concurrently with Close() is immediately torn down.
	var staleHandle *mockPlaybackHandle
	var vpRace *VideoPlayer
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		// Simulate Close() racing while native videoplayer.New is running.
		vpRace.Close()
		staleHandle = &mockPlaybackHandle{source: source, opts: opts, volume: 1}
		return staleHandle, nil
	})
	vpRace = NewVideoPlayer(fh, VideoRequest{
		ItemKey: "k-race",
		Title:   "竞态关闭测试",
		Tracks:  []VideoTrack{{Label: "P1", RelPath: "P01.mp4", CodecHint: "AVC"}},
	}, nil)
	vpRace.StartTrack(0)
	if staleHandle == nil || !staleHandle.isDestroyed() {
		t.Fatalf("expected stale handle created during Close() race to be destroyed immediately")
	}
	respRace, err := http.Get(staleHandle.source)
	if err != nil {
		t.Fatal(err)
	}
	respRace.Body.Close()
	if respRace.StatusCode != http.StatusForbidden {
		t.Fatalf("expected stale race ticket revoked (403), got %d", respRace.StatusCode)
	}

	// 6. ImageViewer live-photo motion clip stops on PauseAllActive, KeyBack, and CloseAllActive.
	var motionHandles []*mockPlaybackHandle
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		h := &mockPlaybackHandle{source: source, opts: opts, volume: 1}
		motionHandles = append(motionHandles, h)
		return h, nil
	})
	iv := NewImageViewer(fh, []ImageItem{{
		ItemKey:       "k-live-photo",
		RelPath:       "img/01.jpg",
		MotionRelPath: "img/01.mp4",
	}}, 0, nil)
	ttImg := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		iv.View(c)
	}, 412, 915)
	if len(motionHandles) != 1 || !iv.IsMotionPlaying() {
		t.Fatalf("expected live photo motion clip playing, got count=%d active=%v", len(motionHandles), iv.IsMotionPlaying())
	}
	PauseAllActive()
	if iv.IsMotionPlaying() || !motionHandles[0].isDestroyed() {
		t.Fatalf("expected PauseAllActive to stop & destroy live-photo motion clip")
	}
	// Replay motion clip, then press KeyBack -> closes viewer & destroys clip.
	ttImg.Frame()
	if err := ttImg.Click("播放实况"); err != nil {
		t.Fatalf("click replay live photo: %v", err)
	}
	ttImg.Frame()
	if len(motionHandles) != 2 || !iv.IsMotionPlaying() {
		t.Fatalf("expected replayed live photo motion clip")
	}
	ttImg.Key(0, ui.KeyBack)
	ttImg.Frame()
	if !iv.IsClosed() || !motionHandles[1].isDestroyed() || ActiveCount() != 0 {
		t.Fatalf("expected KeyBack on ImageViewer to close viewer and destroy motion handle")
	}
}

func TestPlayerControlsAutoHideDecision(t *testing.T) {
	base := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		now        time.Time
		activeAt   time.Time
		hidden     bool
		pinned     bool
		wantHidden bool
		wantAnchor time.Time
		wantWait   time.Duration
	}{
		{"pinned keeps visible and clears anchor", base.Add(10 * time.Second), base, true, true, false, time.Time{}, 0},
		{"first frame anchors countdown", base, time.Time{}, false, false, false, base, playerControlsAutoHideDelay},
		{"before delay schedules remaining wait", base.Add(1200 * time.Millisecond), base, false, false, false, base, playerControlsAutoHideDelay - 1200*time.Millisecond},
		{"at delay hides", base.Add(playerControlsAutoHideDelay), base, false, false, true, base, 0},
		{"stays hidden without interaction", base.Add(time.Minute), base, true, false, true, base, 0},
		{"future anchor clamps to now", base, base.Add(time.Hour), false, false, false, base, playerControlsAutoHideDelay},
	}
	for _, tc := range cases {
		gotHidden, gotAnchor, gotWait := playerControlsAutoHide(tc.now, tc.activeAt, tc.hidden, tc.pinned)
		if gotHidden != tc.wantHidden || !gotAnchor.Equal(tc.wantAnchor) || gotWait != tc.wantWait {
			t.Fatalf("%s: got hidden=%v anchor=%v wait=%v, want hidden=%v anchor=%v wait=%v",
				tc.name, gotHidden, gotAnchor, gotWait, tc.wantHidden, tc.wantAnchor, tc.wantWait)
		}
	}
}

func TestVideoPlayerImmersiveControlsToggleAutoHideAndSystemBars(t *testing.T) {
	fh, cleanup := newFakeHost(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
	})
	defer cleanup()
	codeccheck.SetProbeForTest(func(string, int, int) (bool, bool) { return true, true })
	defer codeccheck.SetProbeForTest(nil)
	var handle *mockPlaybackHandle
	SetPlayerFactoryForTest(func(_ *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
		handle = &mockPlaybackHandle{source: source, opts: opts, volume: 1}
		return handle, nil
	})
	defer SetPlayerFactoryForTest(nil)
	var bars []bool
	SetSystemBarsSetterForTest(func(immersive bool) { bars = append(bars, immersive) })
	defer SetSystemBarsSetterForTest(nil)
	defer CloseAllActive()

	vp := OpenVideoPlayer(fh, VideoRequest{
		ItemKey: "k-immersive",
		Title:   "沉浸式播放器测试",
		Tracks: []VideoTrack{
			{Label: "P1 正片", RelPath: "P01.mp4", DurationSec: 120, CodecHint: "AVC"},
			{Label: "P2 花絮", RelPath: "P02.mp4", DurationSec: 60, CodecHint: "AVC"},
		},
	})
	if vp == nil || handle == nil {
		t.Fatal("expected video player opened with a playback handle")
	}
	if len(bars) != 1 || !bars[0] {
		t.Fatalf("expected system bars hidden (immersive) on open, got %v", bars)
	}
	tt := newMobileTester(func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		vp.View(c)
	}, 412, 915)

	controlsShown := func() bool {
		_, hasSeek := tt.Find("播放进度")
		_, hasClose := tt.Find("关闭播放器")
		return hasSeek && hasClose && vp.ControlsVisible()
	}
	tapVideo := func() {
		t.Helper()
		if err := tt.Click("显示或隐藏播放控件"); err != nil {
			t.Fatal(err)
		}
		tt.Frame()
	}

	// Buffering (not playing yet): controls stay visible no matter how long.
	tt.Advance(5 * time.Second)
	tt.Frame()
	if !controlsShown() {
		t.Fatal("controls must stay visible while buffering")
	}

	// Playing: visible right away, still visible just before 3 s, hidden after.
	handle.emit(videoplayer.State{Ready: true, Playing: true, Width: 1920, Height: 1080, Duration: 120 * time.Second, Position: 5 * time.Second})
	tt.Frame()
	if !controlsShown() {
		t.Fatal("controls must be visible when playback starts")
	}
	assertNoHorizontalOverflow(t, tt, 412)
	saveOptionalShot(t, tt, "mediaview-video-immersive-controls-412x915")
	tt.Advance(playerControlsAutoHideDelay - 100*time.Millisecond)
	if !controlsShown() {
		t.Fatal("controls must still be visible before the auto-hide delay")
	}
	tt.Advance(200 * time.Millisecond)
	if controlsShown() {
		t.Fatal("controls must auto-hide after 3 s of playback without interaction")
	}
	if _, ok := tt.Find("暂停"); ok {
		t.Fatal("play/pause button must be hidden with the controls")
	}
	saveOptionalShot(t, tt, "mediaview-video-immersive-hidden-412x915")

	// Tap the video: controls come back, then auto-hide again after 3 s.
	tapVideo()
	if !controlsShown() {
		t.Fatal("tap on video must show the controls")
	}
	tt.Advance(playerControlsAutoHideDelay + 100*time.Millisecond)
	if controlsShown() {
		t.Fatal("controls shown by tap must auto-hide again during playback")
	}

	// Tap twice: show, then hide immediately.
	tapVideo()
	tt.Advance(time.Second)
	tapVideo()
	if controlsShown() {
		t.Fatal("second tap must hide the controls immediately")
	}

	// Interacting with a control restarts the countdown.
	tapVideo()
	tt.Advance(2 * time.Second)
	if err := tt.Click("静音"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	tt.Advance(2 * time.Second)
	if !controlsShown() {
		t.Fatal("control interaction must restart the auto-hide countdown")
	}

	// Pause: controls stay visible indefinitely.
	if err := tt.Click("暂停"); err != nil {
		t.Fatal(err)
	}
	handle.emit(videoplayer.State{Ready: true, Playing: false, Width: 1920, Height: 1080, Duration: 120 * time.Second, Position: 9 * time.Second})
	tt.Frame()
	tt.Advance(10 * time.Second)
	if !controlsShown() {
		t.Fatal("controls must stay visible while paused")
	}

	// Resuming after a long pause restarts the countdown instead of hiding at once.
	handle.emit(videoplayer.State{Ready: true, Playing: true, Width: 1920, Height: 1080, Duration: 120 * time.Second, Position: 9 * time.Second})
	tt.Frame()
	if !controlsShown() {
		t.Fatal("controls must stay visible when playback resumes after a long pause")
	}

	// An open sheet pins the controls during playback too.
	if err := tt.Click("选集 (2)"); err != nil {
		t.Fatal(err)
	}
	settleAnim(tt)
	tt.Advance(10 * time.Second)
	if !vp.ControlsVisible() {
		t.Fatal("controls must stay visible while the picker sheet is open")
	}
	vp.pickerOpen = false
	settleAnim(tt)

	// Landscape layout (controls visible right after the sheet closed) stays overflow-free.
	tt.SetSize(915, 412)
	tt.Frame()
	if !controlsShown() {
		t.Fatal("controls must be visible right after the sheet closes")
	}
	assertNoHorizontalOverflow(t, tt, 915)
	saveOptionalShot(t, tt, "mediaview-video-immersive-landscape-915x412")

	// Closing restores the system bars exactly once.
	vp.Close()
	vp.Close()
	if len(bars) != 2 || bars[1] {
		t.Fatalf("expected system bars restored once on close, got %v", bars)
	}
}
