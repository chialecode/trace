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

	"github.com/chialecode/trace/cmd/trace-mobile/internal/codeccheck"
	"github.com/chialecode/trace/cmd/trace-mobile/internal/pagekit"
	"github.com/chialecode/trace/cmd/trace-mobile/internal/theme"
	"github.com/chialecode/trace/internal/companionapi"
	"github.com/chialecode/trace/internal/companionclient"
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

func newFakeHost(t *testing.T, handler http.HandlerFunc) (*fakeHost, func()) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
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
		t.Fatal(err)
	}
	fp := companionclient.Fingerprint(der)

	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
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
	mu        sync.Mutex
	source    string
	opts      videoplayer.Options
	state     videoplayer.State
	onState   func(videoplayer.State)
	destroyed bool
	paused    bool
	volume    float64
	lastSeek  time.Duration
}

func (m *mockPlaybackHandle) Play() {
	m.mu.Lock()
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
	m.mu.Unlock()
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
	body := "感谢@cjk_user分享 出镜/@model_x 联名 @alpha_1 和 ＠full_u 以及 @alpha_1 重复，忽略 foo@bar.com 联系@example.com @abcdefghijklmnop @_ @types/node @fed@host https://youtube.com/@yt_chan youtube.com/@yt_bare 链接 https://docs.example.dev/spec"
	got := ExtractLinksForSite("x", body, nil)
	want := []companionapi.TextLink{
		{Label: "youtube.com/@yt_chan", URL: "https://youtube.com/@yt_chan"},
		{Label: "docs.example.dev/spec", URL: "https://docs.example.dev/spec"},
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
	body := "新作 #ExampleTag #tag_2026 #コスプレ #アニメー #アニメ・漫画 #中文话题 ＃全角话题 ＃中文话题 " +
		"#pair1/#pair2 #sep1、#sep2 #first#second ❤️#heart_tag @synth_u " +
		"https://example.com/p#section example.com/#bare " +
		"忽略 #123 #2026 #___ #1_2 foo#bar C# &#39; &#x27; ##double #️⃣tag"
	got := ExtractLinksForSite("x", body, nil)
	want := []companionapi.TextLink{
		{Label: "example.com/p#section", URL: "https://example.com/p#section"},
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

	for _, siteID := range []string{"", "bilibili", "douyin", "weibo"} {
		if nonX := ExtractLinksForSite(siteID, "普通文本 #ExampleTag #中文话题 ＃全角话题", nil); len(nonX) != 0 {
			t.Fatalf("ExtractLinksForSite(%q) unexpectedly extracted X hashtags: %+v", siteID, nonX)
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

	tt := ui.NewTester(view, 412, 915)
	notify := make(chan struct{}, 16)
	fh.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}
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

	ttAV1 := ui.NewTester(func(c *ui.Context) {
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
	ttDrop := ui.NewTester(func(c *ui.Context) {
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

	ttLive := ui.NewTester(func(c *ui.Context) {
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
	ttLive.Advance(400 * time.Millisecond)
	ttLive.Frame()
	if err := ttLive.Click("分段 1 · 第 1 段"); err != nil {
		t.Fatal(err)
	}
	ttLive.Advance(400 * time.Millisecond)
	ttLive.Frame()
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
	fh.onUpdate = func() {
		select {
		case notify <- struct{}{}:
		default:
		}
	}

	tt := ui.NewTester(func(c *ui.Context) {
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
	tt.Advance(350 * time.Millisecond)
	tt.Frame()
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
	tt.Frame()
	tt.Advance(400 * time.Millisecond)
	tt.Frame()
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
	if handle.lastSeek != 60*time.Second {
		t.Fatalf("expected seek to 60s on chapter tap, got %v", handle.lastSeek)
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
	ttPrev := ui.NewTester(func(c *ui.Context) {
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
	if !revoked || !previewHandle.destroyed {
		t.Fatalf("expected CloseAllActive to destroy live preview handle and close window")
	}
}
