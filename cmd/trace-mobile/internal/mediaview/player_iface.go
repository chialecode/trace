package mediaview

import (
	"errors"
	"sync"
	"time"

	"trace.invalid/trace/internal/companionclient"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/videoplayer"
	"github.com/egoist/mygo/ui"
)

// PlaybackHandle abstracts plugins/videoplayer.Player so unit tests can drive
// playback state transitions without requiring an Android device.
type PlaybackHandle interface {
	Play()
	Pause()
	Seek(to time.Duration)
	SetVolume(v float64)
	State() videoplayer.State
	OnState(fn func(videoplayer.State))
	Destroy()
	NativeView() ui.NativeWebView
}

type realPlayer struct {
	p *videoplayer.Player
}

func (r realPlayer) Play()                              { r.p.Play() }
func (r realPlayer) Pause()                             { r.p.Pause() }
func (r realPlayer) Seek(to time.Duration)              { r.p.Seek(to) }
func (r realPlayer) SetVolume(v float64)                { r.p.SetVolume(v) }
func (r realPlayer) State() videoplayer.State           { return r.p.State() }
func (r realPlayer) OnState(fn func(videoplayer.State)) { r.p.OnState(fn) }
func (r realPlayer) Destroy()                           { r.p.Destroy() }
func (r realPlayer) NativeView() ui.NativeWebView       { return r.p }

// PlayerFactory constructs a PlaybackHandle for a window, source URL, and options.
type PlayerFactory func(w *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error)

// LivePreviewTicketIssuer mints a loopback URL + ticket for an active live recording preview.
type LivePreviewTicketIssuer func(proxy *companionclient.MediaProxy, recordingKey string) (string, string, error)

type activeMediaHooks struct {
	closeFn  func()
	pauseFn  func()
	resumeFn func()
}

var (
	factoryMu         sync.RWMutex
	customFactory     PlayerFactory
	customOrientation func(mygo.Orientation)
	customSystemBars  func(immersive bool)
	customLivePreview LivePreviewTicketIssuer

	activeMu      sync.Mutex
	activeEntries = map[any]activeMediaHooks{}
)

// SetLivePreviewTicketIssuerForTest overrides live preview ticket minting for tests (pass nil to restore).
func SetLivePreviewTicketIssuerForTest(fn LivePreviewTicketIssuer) {
	factoryMu.Lock()
	customLivePreview = fn
	factoryMu.Unlock()
}

func issueLivePreviewTicket(proxy *companionclient.MediaProxy, recordingKey string) (string, string, error) {
	factoryMu.RLock()
	fn := customLivePreview
	factoryMu.RUnlock()
	if fn != nil {
		return fn(proxy, recordingKey)
	}
	if proxy == nil || recordingKey == "" {
		return "", "", errors.New("当前无法建立直播实时预览通道")
	}
	if u, tk, err := proxy.IssueLivePreviewHLSTicket(recordingKey); err == nil {
		return u, tk, nil
	}
	return proxy.IssueLivePreviewTicket(recordingKey)
}

// SetPlayerFactoryForTest replaces videoplayer.New for unit testing (pass nil to restore).
func SetPlayerFactoryForTest(fn PlayerFactory) {
	factoryMu.Lock()
	customFactory = fn
	factoryMu.Unlock()
}

// SetOrientationSetterForTest replaces mygo.SetOrientations for unit testing (pass nil to restore).
func SetOrientationSetterForTest(fn func(mygo.Orientation)) {
	factoryMu.Lock()
	customOrientation = fn
	factoryMu.Unlock()
}

// SetSystemBarsSetterForTest replaces the immersive system-bar switch used by
// the video player for unit testing (pass nil to restore).
func SetSystemBarsSetterForTest(fn func(immersive bool)) {
	factoryMu.Lock()
	customSystemBars = fn
	factoryMu.Unlock()
}

// setPlayerSystemBars hides the phone's status and navigation bars with light
// icons while the immersive video player is open, and restores the app-wide
// visible bars with dark icons (app.setupWindows uses mygo.BarStyleDark) when
// it closes. Desktops have no system bars, so this is a no-op there.
func setPlayerSystemBars(immersive bool) {
	factoryMu.RLock()
	fn := customSystemBars
	factoryMu.RUnlock()
	if fn != nil {
		fn(immersive)
		return
	}
	if immersive {
		mygo.SystemBars.SetStyle(mygo.BarStyleLight)
		mygo.SystemBars.SetHidden(true)
		return
	}
	mygo.SystemBars.SetHidden(false)
	mygo.SystemBars.SetStyle(mygo.BarStyleDark)
}

func newPlaybackHandle(w *mygo.Window, source string, opts videoplayer.Options) (PlaybackHandle, error) {
	factoryMu.RLock()
	fn := customFactory
	factoryMu.RUnlock()
	if fn != nil {
		return fn(w, source, opts)
	}
	if w == nil {
		return nil, errors.ErrUnsupported
	}
	p, err := videoplayer.New(w, source, opts)
	if err != nil {
		return nil, err
	}
	return realPlayer{p: p}, nil
}

func setOrientations(o mygo.Orientation) {
	factoryMu.RLock()
	fn := customOrientation
	factoryMu.RUnlock()
	if fn != nil {
		fn(o)
		return
	}
	mygo.SetOrientations(o)
}

func teardownPlaybackHandle(p PlaybackHandle) {
	if p == nil {
		return
	}
	// Mute before pausing and destroying so a still-preparing Android MediaPlayer
	// (where MyGo's VideoPlayerPlugin ignores "pause" until OnPrepared) cannot
	// emit any audio tail before the async "dispose" call reaches the UI thread.
	p.SetVolume(0)
	p.Pause()
	p.Destroy()
}

func registerActive(key any, hooks activeMediaHooks) {
	activeMu.Lock()
	activeEntries[key] = hooks
	activeMu.Unlock()
}

func unregisterActive(key any) {
	activeMu.Lock()
	delete(activeEntries, key)
	activeMu.Unlock()
}

// ActiveCount returns the number of currently open media viewers and video players.
func ActiveCount() int {
	activeMu.Lock()
	defer activeMu.Unlock()
	return len(activeEntries)
}

// PauseAllActive pauses all active video playback (and stops active live-photo
// motion clips) when the app resigns active focus (e.g. Android onPause: Recents,
// split-screen, incoming call, screen lock). Windows stay open so returning
// directly to the app preserves context until full background suspend closes them.
func PauseAllActive() {
	activeMu.Lock()
	fns := make([]func(), 0, len(activeEntries))
	for _, h := range activeEntries {
		if h.pauseFn != nil {
			fns = append(fns, h.pauseFn)
		}
	}
	activeMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// ResumeLifecycleActive notifies open players that the app regained active focus
// after a transient pause (Android onResume). Playback remains paused until the
// user explicitly taps Play.
func ResumeLifecycleActive() {
	activeMu.Lock()
	fns := make([]func(), 0, len(activeEntries))
	for _, h := range activeEntries {
		if h.resumeFn != nil {
			fns = append(fns, h.resumeFn)
		}
	}
	activeMu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

// CloseAllActive immediately stops and closes every open image viewer and video
// player, revoking loopback tickets and resetting screen orientation (FR-MOB-006).
func CloseAllActive() {
	activeMu.Lock()
	closers := make([]func(), 0, len(activeEntries))
	for k, h := range activeEntries {
		if h.closeFn != nil {
			closers = append(closers, h.closeFn)
		}
		delete(activeEntries, k)
	}
	activeMu.Unlock()
	for _, fn := range closers {
		fn()
	}
}
