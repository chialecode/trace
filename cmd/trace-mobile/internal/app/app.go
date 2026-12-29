// Package app implements the TRACE mobile companion shell: pairing, foreground
// connection management, reconnect backoff, WebSocket heartbeat, loopback media
// proxy lifecycle, five bottom tabs, and the full-screen connection gate.
package app

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
	"trace.invalid/trace/cmd/trace-mobile/internal/mdns"
	"trace.invalid/trace/cmd/trace-mobile/internal/mediaview"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/pages/computer"
	"trace.invalid/trace/cmd/trace-mobile/internal/pages/home"
	"trace.invalid/trace/cmd/trace-mobile/internal/pages/library"
	"trace.invalid/trace/cmd/trace-mobile/internal/pages/subscriptions"
	"trace.invalid/trace/cmd/trace-mobile/internal/pages/tasks"
	"trace.invalid/trace/cmd/trace-mobile/internal/pastecache"
	"trace.invalid/trace/cmd/trace-mobile/internal/qrscanner"
	"trace.invalid/trace/cmd/trace-mobile/internal/shareintent"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"trace.invalid/trace/internal/companionclient"
)

// SavedUIState is persisted via mygo.App.OnSaveState across OS background kills.
type SavedUIState struct {
	Tab    int      `json:"tab"`
	Routes []string `json:"routes"`
}

// Options configures the mobile App instance.
type Options struct {
	Store       Store
	Channel     string
	AppVersion  string
	DeviceName  string
	DeviceModel string
	OnlineFn    func() bool
	OpenURLFn   func(string) error
}

// App coordinates connection state, lifecycle, and the five bottom-tab pages.
type App struct {
	store       Store
	channel     string
	appVersion  string
	deviceName  string
	deviceModel string
	onlineFn    func() bool
	openURLFn   func(string) error
	releaseURL  string

	probeFn        func(ctx context.Context, addr string) (string, string, error)
	pairFn         func(ctx context.Context, addrs []string, fp string, req companionapi.PairRequest, onWaiting func(string)) (string, string, companionapi.PairPollResponse, error)
	mdnsDiscoverFn func(ctx context.Context, nodeID, channel string) ([]string, error)

	mu            sync.Mutex
	foreground    bool
	connState     pagekit.ConnState
	everConnected bool
	tryingAddr    string
	lastErr       *companionclient.Error
	desktop       pagekit.DesktopSnapshot
	client        *companionclient.Client
	proxy         *companionclient.MediaProxy
	imgCache      *companionclient.MemoryImageCache
	backoff       *companionclient.ReconnectSchedule
	connCtx       context.Context
	connCancel    context.CancelFunc
	retryTimer    *time.Timer
	tasksBadge    int

	// Android ACTION_SEND share intent state (RAM only).
	pendingShareText string
	shareSheet       pastecache.Sheet
	shareRecv        shareintent.Receiver

	// Navigation & UI
	activeTab     int
	pages         [5]pagekit.TabPage
	routers       [5]*ui.Router
	mainWindow    *mygo.Window
	pushedWindows []*mygo.Window
	qrScanner     qrscanner.Scanner
	invalidate    func()       // optional test hook for ui.Tester
	postUpdate    func(func()) // optional test hook to marshal Update callbacks onto the test goroutine

	pair pairingState
	upd  appUpdateManager
}

// New creates an App ready to run in MyGo or ui.Tester.
func New(opts Options) *App {
	if opts.Store == nil {
		opts.Store = MyGoStore{}
	}
	ch := companionclient.NormalizeChannel(opts.Channel)
	if ch == "" {
		ch = companionapi.ChannelStable
	}
	ver := strings.TrimSpace(opts.AppVersion)
	if ver == "" {
		ver = "0.1.0-dev"
	}
	if opts.OnlineFn == nil {
		opts.OnlineFn = func() bool { return mygo.Network.Status().Online }
	}
	if opts.OpenURLFn == nil {
		opts.OpenURLFn = mygo.Shell.OpenExternal
	}
	devName := strings.TrimSpace(opts.DeviceName)
	if devName == "" {
		devName = "Android Phone"
	}
	devModel := strings.TrimSpace(opts.DeviceModel)
	if devModel == "" {
		devModel = "Android"
	}

	a := &App{
		store:          opts.Store,
		channel:        ch,
		appVersion:     ver,
		deviceName:     devName,
		deviceModel:    devModel,
		onlineFn:       opts.OnlineFn,
		openURLFn:      opts.OpenURLFn,
		releaseURL:     githubReleasesURL,
		probeFn:        companionclient.ProbeIdentity,
		pairFn:         companionclient.PairWithAddrs,
		mdnsDiscoverFn: mdns.DiscoverMatchingAddrs,
		foreground:     true,
		imgCache:       companionclient.NewMemoryImageCache(companionclient.DefaultImageCacheBytes),
		backoff:        companionclient.NewReconnectSchedule(),
	}
	a.initUpdateManager()
	a.pages = [5]pagekit.TabPage{
		home.New(),
		library.New(),
		subscriptions.New(),
		tasks.New(),
		computer.New(),
	}
	for i := range a.routers {
		a.routers[i] = ui.NewRouter("/")
	}
	if _, ok := a.store.LoadPairing(); !ok {
		a.connState = pagekit.ConnUnpaired
	} else {
		a.connState = pagekit.ConnConnecting
	}
	return a
}

// Run starts the MyGo mobile application lifecycle and windows.
func (a *App) Run() error {
	mygo.App.OnSaveState(func() []byte {
		routes := make([]string, len(a.routers))
		for i, r := range a.routers {
			routes[i] = r.Location()
		}
		b, _ := json.Marshal(SavedUIState{
			Tab:    a.activeTab,
			Routes: routes,
		})
		return b
	})

	mygo.App.OnDidResignActive(func() { a.OnResignActive() })
	mygo.App.OnDidBecomeActive(func() { a.OnBecomeActive() })
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { a.Shutdown() })
	mygo.App.OnWillQuit(func(*mygo.QuitEvent) { a.Shutdown() })
	mygo.App.OnQuit(func() { a.Shutdown() })

	mygo.Power.OnSuspend(func() { a.SetForeground(false) })
	mygo.Power.OnResume(func() { a.SetForeground(true) })
	mygo.App.OnActivate(func(bool) { a.SetForeground(true) })
	mygo.Network.OnChanged(func(st mygo.NetworkStatus) { a.OnNetworkChanged(st.Online) })

	mygo.App.WhenReady(func() {
		// Restore saved navigation route state (only routes, zero content — NFR-MOB-DATA-001).
		if raw := mygo.App.RestoredState(); len(raw) > 0 {
			var saved SavedUIState
			if json.Unmarshal(raw, &saved) == nil {
				a.mu.Lock()
				if saved.Tab >= 0 && saved.Tab < len(a.routers) {
					a.activeTab = saved.Tab
				}
				for i := 0; i < len(a.routers) && i < len(saved.Routes); i++ {
					if strings.HasPrefix(saved.Routes[i], "/") {
						a.routers[i] = ui.NewRouter(saved.Routes[i])
					}
				}
				a.mu.Unlock()
			}
		}
		a.setupWindows()
		a.startUpdaterInit()
		if recv, err := shareintent.Open(func(text string) {
			a.HandleSharedText(text)
		}); err == nil {
			a.mu.Lock()
			a.shareRecv = recv
			a.mu.Unlock()
		}
		a.StartForegroundConnect()
	})
	defer a.Shutdown()
	return mygo.App.Run()
}

func (a *App) closeShareReceiver() {
	a.mu.Lock()
	recv := a.shareRecv
	a.shareRecv = nil
	a.mu.Unlock()
	if recv != nil {
		_ = recv.Close()
	}
}

func (a *App) setupWindows() {
	mygo.SystemBars.SetStyle(mygo.BarStyleDark)
	w := mygo.NewWindow(mygo.WindowOptions{
		Title:           "TRACE",
		BackgroundColor: "#f2f4f8",
		Content: ui.View(func(c *ui.Context) {
			a.View(c)
		}),
	})
	a.mu.Lock()
	a.mainWindow = w
	a.mu.Unlock()
	if w != nil {
		w.OnClose(func(*mygo.CloseEvent) { a.closeActiveMediaAndChildren() })
		w.OnClosed(func() { a.closeActiveMediaAndChildren() })
	}
}

// View renders the edge-to-edge root view (used on Android and in ui.Tester):
// either the full-screen pairing/connection gate, or the connected tab page
// beneath the floating bottom tab bar.
func (a *App) View(c *ui.Context) {
	c.SetTheme(theme.TraceTheme())
	c.Root().Background(theme.ColorCanvas)
	a.mu.Lock()
	state := a.connState
	offline := state == pagekit.ConnError || state == pagekit.ConnConnecting
	showTabs := (state == pagekit.ConnConnected || (offline && a.everConnected)) && !a.pair.rescanning
	idx := a.activeTab
	badgeCount := a.tasksBadge
	a.mu.Unlock()

	if !showTabs {
		a.renderGate(c)
		return
	}
	if idx < 0 || idx >= len(a.pages) {
		idx = 0
	}
	host := a.tabHost(idx)
	showDock := a.routers[idx] == nil || !a.routers[idx].CanGoBack()
	updSnap := a.AppUpdateSnapshot()
	showUpdateIndicator := updSnap.ShowUpdateIndicator()
	showUpdateBanner := showUpdateIndicator && idx != int(pagekit.TabComputer) && showDock

	ui.Column(c).Fill().Background(theme.ColorCanvas).Children(func() {
		ui.Box(c).FillWidth().Grow(1).Basis(0).Children(func() {
			ui.Column(c).Fill().Children(func() {
				if showUpdateBanner {
					a.renderGlobalUpdateBanner(c, updSnap)
				}
				ui.Box(c.Key(idx)).Grow(1).Basis(0).FillWidth().Children(func() {
					a.pages[idx].View(c, host)
				})
			})

			if showDock {
				badgeStr := ""
				if badgeCount > 0 {
					badgeStr = fmt.Sprint(badgeCount)
				}
				iconNames := [5]string{"home", "library", "subscriptions", "tasks", "computer"}
				dockItems := make([]theme.FloatingTabItem, 5)
				for i, p := range a.pages {
					it := theme.FloatingTabItem{
						Label:    p.Title(),
						IconName: iconNames[i],
					}
					if i == int(pagekit.TabTasks) {
						it.Badge = badgeStr
					}
					if i == int(pagekit.TabComputer) {
						it.Dot = showUpdateIndicator
					}
					dockItems[i] = it
				}
				sel := idx
				theme.FloatingTabBar(c, &sel, dockItems...)
				if sel != idx {
					a.closeActiveMediaAndChildren()
					a.mu.Lock()
					a.activeTab = sel
					a.mu.Unlock()
				}
			}

			a.shareSheet.View(c, host)
		})
		if offline {
			a.renderOfflineBanner(c, state == pagekit.ConnConnecting)
		}
	})
}

func (a *App) renderGlobalUpdateBanner(c *ui.Context, snap pagekit.AppUpdateSnapshot) {
	ver := pagekit.DisplayVersion(snap.Remote.VersionName)
	ui.Box(c).FillWidth().Padding(8, 12, 2, 12).Shrink(0).ClipX().Children(func() {
		ui.Row(c).
			Label("手机端新版本提示条").
			FillWidth().
			Padding(7, 10, 7, 12).
			Gap(8).
			Radius(999).
			Material(glass.Glass{Style: glass.Regular, Tint: theme.ColorAccentGlassTint(0.92)}).
			Border(1, theme.ColorAccent.Alpha(0.24)).
			Shadow(0, 4, 14, -2, theme.ColorAccent.Alpha(0.12)).
			AlignItems(ui.Center).
			ClipX().
			Children(func() {
				ui.Box(c).Size(8, 8).Radius(4).Background(theme.ColorAccent).Shrink(0)
				ui.Text(c, fmt.Sprintf("发现手机端新版本 %s", ver)).
					FontSize(12.5).
					FontWeight(600).
					TextColor(theme.ColorTextMain).
					SingleLine().
					Grow(1).
					Shrink(1)
				goBtn := ui.ButtonBase(c).
					Label("去更新").
					Padding(5, 11).
					MinHeight(30).
					Radius(999).
					Background(theme.ColorAccent).
					Shrink(0).
					Center()
				goBtn.Children(func() {
					ui.Text(c, "去更新").FontSize(12).FontWeight(600).TextColor(theme.ColorWhite).SingleLine()
				})
				if goBtn.Clicked() {
					a.closeActiveMediaAndChildren()
					a.mu.Lock()
					a.activeTab = int(pagekit.TabComputer)
					a.mu.Unlock()
				}
				closeBtn := ui.ButtonBase(c).
					Label("关闭新版本提示").
					Size(30, 30).
					Radius(15).
					Background(theme.ColorHover).
					Shrink(0).
					Center()
				closeBtn.Children(func() {
					theme.DrawIcon(c, "close", 13, theme.ColorTextMuted, 1.9)
				})
				if closeBtn.Clicked() {
					a.DismissAppUpdateBanner()
				}
			})
	})
}

func (a *App) renderGate(c *ui.Context) {
	c.SetTheme(theme.TraceTheme())
	a.mu.Lock()
	showPair := a.connState == pagekit.ConnUnpaired || a.pair.rescanning
	a.mu.Unlock()
	if showPair {
		a.renderPairingGate(c)
		return
	}
	a.renderConnectionGate(c)
}

func (a *App) snapshotGateError() (pagekit.ConnState, string, *companionclient.Error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.connState, a.tryingAddr, a.lastErr
}

// OnResignActive pauses active media playback when the app loses active focus
// (e.g. Android Activity.onPause: Recents switcher, split-screen, incoming call,
// screen lock) before full background onStop/Power.OnSuspend arrives.
func (a *App) OnResignActive() {
	mediaview.PauseAllActive()
}

// OnBecomeActive notifies open media players that the app regained active focus
// (Android Activity.onResume) without auto-restarting paused playback, and
// re-checks unknown-sources install permission when an update is waiting for it.
func (a *App) OnBecomeActive() {
	mediaview.ResumeLifecycleActive()
	a.onAppBecameActiveCheckUpdate()
}

// Shutdown stops all active playback, closes pushed windows, tears down the
// companion connection and loopback media proxy, and releases receivers on app exit.
func (a *App) Shutdown() {
	a.CancelAppUpdateDownload()
	a.closeRecoveryUpdateClient()
	a.SetForeground(false)
	a.closeActiveMediaAndChildren()
	a.closeShareReceiver()
}

// SetForeground handles foreground/background transitions (design §7.4).
func (a *App) SetForeground(fg bool) {
	if !fg {
		a.closeActiveMediaAndChildren()
	}
	a.mu.Lock()
	if a.foreground == fg {
		a.mu.Unlock()
		return
	}
	a.foreground = fg
	a.mu.Unlock()

	if !fg {
		a.CancelAppUpdateDownload()
		a.closeRecoveryUpdateClient()
		if a.imgCache != nil {
			a.imgCache.Clear()
		}
		a.stopConnection(context.Background(), nil)
		a.Update(func() {
			a.stopQRScanner()
		})
		return
	}
	a.Update(func() {
		a.mu.Lock()
		inQR := a.pair.step == pairStepQRScan && (a.connState == pagekit.ConnUnpaired || a.pair.rescanning)
		a.mu.Unlock()
		if inQR {
			a.ensureQRScanner()
		}
	})
	a.RetryNow()
}

// OnNetworkChanged responds to OS connectivity changes (design §7.4 & §8).
func (a *App) OnNetworkChanged(online bool) {
	if !online {
		a.stopConnection(context.Background(), &companionclient.Error{Kind: companionclient.KindPhoneOffline})
		return
	}
	a.mu.Lock()
	reconnect := a.foreground && a.client == nil && a.connState != pagekit.ConnConnected
	a.mu.Unlock()
	if reconnect {
		a.RetryNow()
	}
}

// StartForegroundConnect initiates connection if paired and in foreground.
func (a *App) StartForegroundConnect() {
	a.startForegroundConnect(nil)
}

func (a *App) startForegroundConnect(retry *time.Timer) {
	rec, ok := a.store.LoadPairing()
	if !ok {
		a.Update(func() {
			a.mu.Lock()
			a.connState = pagekit.ConnUnpaired
			a.mu.Unlock()
			a.syncGateVisibility()
		})
		return
	}
	tok, err := a.store.LoadToken()
	if err != nil || tok == "" {
		a.stopConnection(context.Background(), &companionclient.Error{Kind: companionclient.KindUnauthorized})
		return
	}
	if !a.onlineFn() {
		a.stopConnection(context.Background(), &companionclient.Error{Kind: companionclient.KindPhoneOffline})
		return
	}

	a.mu.Lock()
	if !a.foreground || (retry != nil && retry != a.retryTimer) {
		a.mu.Unlock()
		return
	}
	if a.connCancel != nil {
		a.connCancel()
	}
	if a.retryTimer != nil {
		a.retryTimer.Stop()
		a.retryTimer = nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	a.connCtx = ctx
	a.connCancel = cancel
	a.mu.Unlock()

	a.Update(func() {
		a.mu.Lock()
		if ctx.Err() != nil {
			a.mu.Unlock()
			return
		}
		a.connState = pagekit.ConnConnecting
		a.tryingAddr = ""
		if addrs := rec.OrderedAddrs(); len(addrs) > 0 {
			a.tryingAddr = addrs[0]
		}
		a.lastErr = nil
		a.mu.Unlock()
		a.syncGateVisibility()
	})

	go a.runConnectionSession(ctx, rec, tok)
}

// RetryNow cancels any backoff sleep and reconnects immediately.
func (a *App) RetryNow() {
	a.mu.Lock()
	a.backoff.Reset()
	a.mu.Unlock()
	a.StartForegroundConnect()
}

// StartRescan opens the pairing QR screen to re-pair or update computer addresses.
func (a *App) StartRescan() {
	a.closeActiveMediaAndChildren()
	a.Update(func() {
		a.mu.Lock()
		a.pair.rescanning = true
		a.mu.Unlock()
		a.pair.errMsg = ""
		a.enterQRScan()
		a.syncGateVisibility()
	})
}

func (a *App) cancelConnect() {
	a.stopConnection(context.Background(), &companionclient.Error{Kind: companionclient.KindCanceled})
}

func (a *App) runConnectionSession(ctx context.Context, rec companionclient.PairingRecord, tok string) {
	cli, err := companionclient.NewClient(rec, tok, a.appVersion, a.channel)
	if err != nil {
		a.handleDisconnect(ctx, &companionclient.Error{Kind: companionclient.KindCertChanged, Cause: err})
		return
	}
	st, activeAddr, err := cli.ConnectStatus(ctx)
	if err != nil {
		ce := asCompanionError(err)
		if shouldTryMDNS(ce) && ctx.Err() == nil && rec.Node != "" {
			discCli, discSt, discAddr, discAddrs, discErr := a.tryMDNSReconnect(ctx, rec, tok)
			if discErr == nil {
				cli.Close()
				cli = discCli
				st = discSt
				activeAddr = discAddr
				err = nil
				rec.Addrs = mergeUniqueAddrs(discAddrs, rec.Addrs)
				rec.LastAddr = activeAddr
				_ = a.store.SavePairing(rec)
			} else if companionclient.KindOf(discErr) == companionclient.KindCertChanged {
				ce = asCompanionError(discErr)
			}
		}
		if err != nil {
			cli.Close()
			a.handleDisconnect(ctx, ce)
			return
		}
	}
	if activeAddr != "" && activeAddr != rec.LastAddr {
		rec.LastAddr = activeAddr
		_ = a.store.SavePairing(rec)
	}

	proxy, err := companionclient.NewMediaProxy(cli.HTTPClient(), func() (string, string, string, string, bool) {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.client == nil || a.connState != pagekit.ConnConnected {
			return "", "", "", "", false
		}
		return a.client.ActiveBaseURL(), a.client.Token(), a.client.AppVersion(), a.client.Channel(), true
	})
	if err != nil {
		cli.Close()
		a.handleDisconnect(ctx, asCompanionError(err))
		return
	}

	ec, err := cli.DialEvents(ctx, companionclient.DefaultHeartbeatTimeout)
	if err != nil {
		_ = proxy.Close()
		cli.Close()
		a.handleDisconnect(ctx, asCompanionError(err))
		return
	}

	a.mu.Lock()
	if ctx.Err() != nil {
		a.mu.Unlock()
		_ = ec.Close()
		_ = proxy.Close()
		cli.Close()
		return
	}
	a.backoff.Reset()
	a.client = cli
	a.proxy = proxy
	a.desktop = snapshotFromStatus(rec, activeAddr, st)
	a.tasksBadge = st.DownloadBadge
	a.mu.Unlock()

	a.Update(func() {
		a.mu.Lock()
		if ctx.Err() != nil || a.client != cli {
			a.mu.Unlock()
			return
		}
		a.connState = pagekit.ConnConnected
		a.everConnected = true
		a.lastErr = nil
		a.mu.Unlock()
		a.closeRecoveryUpdateClient()
		a.CheckAppUpdate(false)
		a.syncGateVisibility()
		for i, pg := range a.pages {
			pg.OnConnected(a.tabHost(i))
		}
		a.mu.Lock()
		pendingShare := a.pendingShareText
		a.pendingShareText = ""
		activeIdx := a.activeTab
		a.mu.Unlock()
		if pendingShare != "" {
			a.shareSheet.SubmitShared(a.tabHost(activeIdx), pendingShare)
		}
	})

	logCtx, stopLogs := context.WithCancel(ctx)
	defer stopLogs()
	go cli.UploadSessionLogs(logCtx, proxy)

	// Read WebSocket events until disconnect, bye, heartbeat timeout, or suspend.
	for {
		ev, err := ec.ReadEvent(ctx)
		if err != nil {
			_ = ec.Close()
			a.handleDisconnect(ctx, asCompanionError(err))
			return
		}
		if ev.Type == "bye" {
			_ = ec.Close()
			a.handleDisconnect(ctx, companionclient.ByeError(ev.Reason))
			return
		}
		a.dispatchEvent(ev)
	}
}

func (a *App) dispatchEvent(ev companionclient.EventFrame) {
	if ev.Type == companionapi.EventAuthChanged {
		a.RefreshStatus()
	}
	if ev.Type == companionapi.EventMobileUpdateChanged {
		a.CheckAppUpdate(false)
	}
	a.Update(func() {
		for i, pg := range a.pages {
			pg.OnEvent(a.tabHost(i), ev)
		}
	})
}

func (a *App) handleDisconnect(sessionCtx context.Context, ce *companionclient.Error) {
	if !a.stopConnection(sessionCtx, ce) {
		return
	}
	if ce != nil && ce.Kind == companionclient.KindProtocolMismatch && (ce.UpdateSide == "mobile" || ce.UpdateSide == "") {
		a.CheckAppUpdate(false)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.foreground || a.connCancel != nil || !shouldAutoReconnect(ce) {
		return
	}
	delay := a.backoff.Next()
	if a.retryTimer != nil {
		a.retryTimer.Stop()
	}
	var retry *time.Timer
	retry = time.AfterFunc(delay, func() {
		a.mu.Lock()
		current := a.retryTimer
		a.mu.Unlock()
		if current == retry {
			a.startForegroundConnect(retry)
		}
	})
	a.retryTimer = retry
}

func (a *App) stopConnection(ctx context.Context, ce *companionclient.Error) bool {
	a.mu.Lock()
	// Starting another attempt cancels its predecessor under this same lock.
	if ctx.Err() != nil {
		a.mu.Unlock()
		return false
	}
	if a.connCancel != nil {
		a.connCancel()
		a.connCtx = nil
		a.connCancel = nil
	}
	if a.retryTimer != nil {
		a.retryTimer.Stop()
		a.retryTimer = nil
	}
	cli := a.client
	proxy := a.proxy
	a.client = nil
	a.proxy = nil
	if _, ok := a.store.LoadPairing(); ok {
		a.connState = pagekit.ConnError
		a.lastErr = ce
		if ce != nil {
			switch ce.Kind {
			case companionclient.KindByeRevoked, companionclient.KindUnauthorized, companionclient.KindCertChanged, companionclient.KindProtocolMismatch:
				a.everConnected = false
			}
		}
	} else {
		a.connState = pagekit.ConnUnpaired
		a.lastErr = nil
	}
	a.mu.Unlock()

	// Keep each page's last successful snapshot when the companion link drops.
	// The shell renders it with the persistent offline banner and pages reject
	// new network work while ConnError. A deliberate Unpair still clears pages.
	a.shareSheet.Reset()
	a.Update(func() {})
	if proxy != nil {
		_ = proxy.Close()
	}
	if cli != nil {
		cli.Close()
	}
	return true
}

func (a *App) syncGateVisibility() {
	a.mu.Lock()
	w := a.mainWindow
	a.mu.Unlock()
	if w != nil {
		w.Update(func() {})
	}
}

func shouldAutoReconnect(ce *companionclient.Error) bool {
	if ce == nil {
		return true
	}
	switch ce.Kind {
	case companionclient.KindPhoneOffline,
		companionclient.KindCertChanged,
		companionclient.KindUnauthorized,
		companionclient.KindByeRevoked,
		companionclient.KindRateLimited,
		companionclient.KindProtocolMismatch,
		companionclient.KindForbiddenSource,
		companionclient.KindCanceled:
		return false
	default:
		return true
	}
}

func asCompanionError(err error) *companionclient.Error {
	if ce, ok := err.(*companionclient.Error); ok {
		return ce
	}
	return companionclient.ClassifyTransportError(err)
}

func snapshotFromStatus(rec companionclient.PairingRecord, addr string, st companionapi.StatusResponse) pagekit.DesktopSnapshot {
	name := st.Name
	if name == "" {
		name = rec.Name
	}
	ch := companionclient.NormalizeChannel(st.Channel)
	if ch == "" {
		ch = rec.Channel
	}
	sites := make([]pagekit.SiteAuthStatus, 0, len(st.Sites))
	for _, s := range st.Sites {
		sites = append(sites, pagekit.SiteAuthStatus{
			Site:     s.Site,
			Label:    s.DisplayName,
			State:    s.State,
			Nickname: s.Uname,
		})
	}
	return pagekit.DesktopSnapshot{
		NodeID:       st.Node,
		ComputerName: name,
		Version:      st.Version,
		Channel:      ch,
		ChannelLabel: "正式版",
		StartedAt:    st.StartedAt,
		UptimeText:   formatUptime(st.UptimeSec, st.StartedAt),
		CurrentAddr:  addr,
		DiskFree:     st.Disk.FreeBytes,
		DiskTotal:    st.Disk.TotalBytes,
		LoggedIn:     st.LoggedIn,
		MDNSActive:   st.MDNSActive,
		PreventSleep: st.PreventSleep,
		Sites:        sites,
	}
}

func formatUptime(uptimeSec int64, startedAt string) string {
	if uptimeSec <= 0 && startedAt != "" {
		if t, err := time.Parse(time.RFC3339, startedAt); err == nil {
			uptimeSec = int64(time.Since(t).Seconds())
		}
	}
	if uptimeSec < 0 {
		uptimeSec = 0
	}
	d := time.Duration(uptimeSec) * time.Second
	days := int(d / (24 * time.Hour))
	hours := int((d % (24 * time.Hour)) / time.Hour)
	mins := int((d % time.Hour) / time.Minute)
	switch {
	case days > 0:
		return fmt.Sprintf("%d 天 %d 小时", days, hours)
	case hours > 0:
		return fmt.Sprintf("%d 小时 %d 分钟", hours, mins)
	case mins > 0:
		return fmt.Sprintf("%d 分钟", mins)
	default:
		return "刚刚启动"
	}
}

// Update schedules fn on the UI main thread and triggers re-render.
func (a *App) Update(fn func()) {
	if a.postUpdate != nil {
		a.postUpdate(fn)
		return
	}
	if a.invalidate != nil {
		if fn != nil {
			fn()
		}
		a.invalidate()
		return
	}
	a.mu.Lock()
	pushed := append([]*mygo.Window(nil), a.pushedWindows...)
	mainWin := a.mainWindow
	a.mu.Unlock()

	if mainWin != nil {
		mainWin.Update(func() {
			if fn != nil {
				fn()
			}
		})
		for _, cw := range pushed {
			if cw != nil {
				cw.Update(func() {})
			}
		}
		return
	}
	if fn != nil {
		fn()
	}
}

func (a *App) addPushedWindow(w *mygo.Window) {
	if w == nil {
		return
	}
	a.mu.Lock()
	a.pushedWindows = append(a.pushedWindows, w)
	a.mu.Unlock()
}

func (a *App) removePushedWindow(w *mygo.Window) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	if w == nil {
		return len(a.pushedWindows)
	}
	out := a.pushedWindows[:0]
	for _, cur := range a.pushedWindows {
		if cur != w {
			out = append(out, cur)
		}
	}
	a.pushedWindows = out
	return len(a.pushedWindows)
}

func (a *App) closeAllPushedWindows() {
	a.mu.Lock()
	wins := append([]*mygo.Window(nil), a.pushedWindows...)
	a.pushedWindows = nil
	a.mu.Unlock()
	for _, cw := range wins {
		if cw != nil {
			cw.Close()
		}
	}
}

func (a *App) closeActiveMediaAndChildren() {
	mediaview.CloseAllActive()
	a.closeAllPushedWindows()
}

// OpenExternal opens an http(s) URL in the phone's system browser.
func (a *App) OpenExternal(rawURL string) error {
	if !strings.HasPrefix(rawURL, "https://") && !strings.HasPrefix(rawURL, "http://") {
		return fmt.Errorf("unsupported external URL scheme")
	}
	return a.openURLFn(rawURL)
}

// RefreshStatus reloads GET /api/v1/status on the active client.
func (a *App) RefreshStatus() {
	a.mu.Lock()
	cli := a.client
	session := a.connCtx
	a.mu.Unlock()
	if cli == nil || session == nil {
		return
	}
	rec, _ := a.store.LoadPairing()
	go func() {
		ctx, cancel := context.WithTimeout(session, 10*time.Second)
		defer cancel()
		st, addr, err := cli.ConnectStatus(ctx)
		if err != nil {
			a.handleDisconnect(ctx, asCompanionError(err))
			return
		}
		a.Update(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			if session.Err() != nil || a.client != cli {
				return
			}
			a.desktop = snapshotFromStatus(rec, addr, st)
			a.tasksBadge = st.DownloadBadge
		})
	}()
}

// resetPairedPages runs on the UI thread when a pairing ends or is replaced.
func (a *App) resetPairedPages() {
	a.mu.Lock()
	a.everConnected = false
	a.activeTab = 0
	a.desktop = pagekit.DesktopSnapshot{}
	a.tasksBadge = 0
	a.mu.Unlock()
	a.imgCache.Clear()
	for i, pg := range a.pages {
		pg.OnDisconnected()
		a.routers[i] = ui.NewRouter("/")
	}
}

// Unpair calls DELETE /api/v1/devices/self (best-effort), clears local pairing
// record and secret token, and returns to the pairing guide (design §4.6).
func (a *App) Unpair() {
	a.mu.Lock()
	cli := a.client
	a.mu.Unlock()
	if cli != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = cli.Unpair(ctx)
		cancel()
	}
	_ = a.store.ClearAll()
	a.resetUpdateOnUnpair()
	a.Update(func() {
		a.stopQRScanner()
		a.shareSheet.Reset()
		a.mu.Lock()
		a.pendingShareText = ""
		a.pair = pairingState{step: pairStepGuide}
		a.mu.Unlock()
		a.resetPairedPages()
	})
	a.stopConnection(context.Background(), nil)
}

// HandleSharedText handles plain text / URLs received from Android ACTION_SEND
// ("分享到 TRACE"). When connected, it immediately submits to the desktop's
// parse-and-cache endpoint; when disconnected/unpaired, it holds the text in
// RAM only and shows a clear prompt on the connection/pairing gate (FR-MOB-030).
func (a *App) HandleSharedText(raw string) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return
	}
	a.mu.Lock()
	connected := a.connState == pagekit.ConnConnected && a.client != nil && !a.pair.rescanning
	activeIdx := a.activeTab
	if !connected {
		a.pendingShareText = text
	} else {
		a.pendingShareText = ""
	}
	a.mu.Unlock()

	if connected {
		a.Update(func() {
			a.shareSheet.SubmitShared(a.tabHost(activeIdx), text)
		})
		return
	}
	a.Update(nil)
}

func (a *App) clearPendingShare() {
	a.mu.Lock()
	a.pendingShareText = ""
	a.mu.Unlock()
	a.Update(nil)
}

func (a *App) pendingShareSnapshot() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pendingShareText
}

func shouldTryMDNS(ce *companionclient.Error) bool {
	if ce == nil {
		return true
	}
	switch ce.Kind {
	case companionclient.KindUnreachable, companionclient.KindConnRefused, "":
		return true
	default:
		return false
	}
}

func (a *App) tryMDNSReconnect(
	ctx context.Context,
	rec companionclient.PairingRecord,
	tok string,
) (*companionclient.Client, companionapi.StatusResponse, string, []string, error) {
	discoverFn := a.mdnsDiscoverFn
	if discoverFn == nil {
		discoverFn = mdns.DiscoverMatchingAddrs
	}
	a.Update(func() {
		a.mu.Lock()
		if ctx.Err() == nil && a.connState == pagekit.ConnConnecting {
			a.tryingAddr = "正在局域网自动发现电脑新地址"
		}
		a.mu.Unlock()
	})
	discCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	found, err := discoverFn(discCtx, rec.Node, rec.Channel)
	if err != nil {
		return nil, companionapi.StatusResponse{}, "", nil, err
	}
	if ctx.Err() != nil {
		return nil, companionapi.StatusResponse{}, "", nil, ctx.Err()
	}
	// A completed browse can legitimately find no peers, especially on a VPN.
	// Only a successful pinned status probe may replace the paired client.
	if len(found) == 0 {
		return nil, companionapi.StatusResponse{}, "", nil, &companionclient.Error{Kind: companionclient.KindUnreachable}
	}
	// Build a temporary PairingRecord with ONLY the newly discovered addresses
	// (clearing stale LastAddr so OrderedAddrs dials discovered addresses directly
	// without re-dialing the dead old IP), while strictly keeping the original
	// pinned TLS 1.3 fingerprint rec.FP and node/channel identity unchanged!
	discRec := rec
	discRec.LastAddr = ""
	discRec.Addrs = append([]string(nil), found...)
	cli, err := companionclient.NewClient(discRec, tok, a.appVersion, a.channel)
	if err != nil {
		return nil, companionapi.StatusResponse{}, "", nil, err
	}
	st, activeAddr, err := cli.ConnectStatus(ctx)
	if err != nil {
		cli.Close()
		return nil, companionapi.StatusResponse{}, "", nil, err
	}
	return cli, st, activeAddr, found, nil
}

func mergeUniqueAddrs(primary, secondary []string) []string {
	seen := make(map[string]bool, len(primary)+len(secondary))
	out := make([]string, 0, len(primary)+len(secondary))
	for _, list := range [][]string{primary, secondary} {
		for _, a := range list {
			a = strings.TrimSpace(a)
			if a == "" || seen[a] {
				continue
			}
			seen[a] = true
			out = append(out, a)
		}
	}
	return out
}

func (a *App) tabHost(tabIdx int) pagekit.Host {
	return &tabHost{app: a, idx: tabIdx}
}

type tabHost struct {
	app *App
	idx int
}

func (h *tabHost) ConnState() pagekit.ConnState {
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	return h.app.connState
}

func (h *tabHost) Desktop() pagekit.DesktopSnapshot {
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	return h.app.desktop
}

func (h *tabHost) Client() *companionclient.Client {
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	return h.app.client
}

func (h *tabHost) MediaProxy() *companionclient.MediaProxy {
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	return h.app.proxy
}

func (h *tabHost) ImageCache() *companionclient.MemoryImageCache {
	return h.app.imgCache
}

func (h *tabHost) FetchImage(ctx context.Context, path string) ([]byte, error) {
	if cached, ok := h.app.imgCache.Get(path); ok {
		return cached, nil
	}
	cli := h.Client()
	if cli == nil {
		return nil, &companionclient.Error{Kind: companionclient.KindUnreachable}
	}
	requestPath := path
	if strings.HasPrefix(path, companionapi.PathAvatarPrefix) && !strings.Contains(path, "?") {
		requestPath += "?w=128"
	}
	raw, err := cli.FetchBytes(ctx, requestPath)
	if err != nil {
		return nil, err
	}
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	if h.app.client != cli {
		return nil, context.Canceled
	}
	h.app.imgCache.Put(path, raw)
	return raw, nil
}

func (h *tabHost) Window() *mygo.Window {
	h.app.mu.Lock()
	defer h.app.mu.Unlock()
	return h.app.mainWindow
}

func (h *tabHost) Router() *ui.Router {
	return h.app.routers[h.idx]
}

func (h *tabHost) PushRoute(path string) {
	h.app.closeActiveMediaAndChildren()
	h.app.routers[h.idx].Push(path)
}

func (h *tabHost) Back() {
	h.app.closeActiveMediaAndChildren()
	h.app.routers[h.idx].Back()
}

func (h *tabHost) PushWindow(title string, view func(c *ui.Context)) *mygo.Window {
	var child *mygo.Window
	child = mygo.NewWindow(mygo.WindowOptions{
		Title:           title,
		BackgroundColor: "#08080a",
		Hidden:          true,
		Content: ui.View(func(c *ui.Context) {
			c.Root().Background(ui.Hex("#08080a"))
			backPressed := c.Shortcut(0, ui.KeyBack)
			escPressed := c.Shortcut(0, ui.KeyEscape)
			if (backPressed || escPressed) && child != nil {
				child.Close()
				return
			}
			if view != nil {
				view(c)
			}
		}),
	})
	if child != nil {
		h.app.addPushedWindow(child)
		cleanup := func() {
			h.app.removePushedWindow(child)
		}
		child.OnClose(func(*mygo.CloseEvent) { cleanup() })
		child.OnClosed(cleanup)
		child.Show()
	}
	return child
}

func (h *tabHost) Update(fn func()) {
	h.app.Update(fn)
}

func (h *tabHost) SetTasksBadge(count int) {
	h.app.Update(func() {
		h.app.mu.Lock()
		h.app.tasksBadge = count
		h.app.mu.Unlock()
	})
}

func (h *tabHost) SelectTab(tab pagekit.TabID) {
	idx := int(tab)
	if idx < 0 || idx >= 5 {
		return
	}
	h.app.Update(func() {
		h.app.mu.Lock()
		changed := h.app.activeTab != idx
		h.app.activeTab = idx
		h.app.mu.Unlock()
		if changed {
			h.app.closeActiveMediaAndChildren()
		}
	})
}

func (h *tabHost) OpenExternal(rawURL string) error {
	return h.app.OpenExternal(rawURL)
}

func (h *tabHost) RefreshStatus() {
	h.app.RefreshStatus()
}

func (h *tabHost) Unpair() {
	h.app.Unpair()
}
