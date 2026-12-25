package mediaview

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/cmd/trace-mobile/internal/codeccheck"
	"trace.invalid/trace/cmd/trace-mobile/internal/pagekit"
	"trace.invalid/trace/cmd/trace-mobile/internal/theme"
	"trace.invalid/trace/internal/companionapi"
	"github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/videoplayer"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/mobile"
)

// SubtitleSource identifies one downloadable WebVTT/SRT subtitle track on desktop.
type SubtitleSource struct {
	Lang    string
	Label   string
	AI      bool
	RelPath string
}

// DisplayLabel returns a user-friendly Chinese/language track title.
func (s SubtitleSource) DisplayLabel() string {
	lbl := strings.TrimSpace(s.Label)
	if lbl == "" {
		lbl = strings.TrimSpace(s.Lang)
	}
	if lbl == "" {
		lbl = "字幕"
	}
	if s.AI && !strings.Contains(strings.ToUpper(lbl), "AI") {
		lbl += " (AI)"
	}
	return lbl
}

// TrackKey returns a stable map key for caching this subtitle track in RAM.
func (s SubtitleSource) TrackKey() string {
	if k := strings.TrimSpace(s.Lang); k != "" {
		return k
	}
	return strings.TrimSpace(s.RelPath)
}

// VideoChapter marks one jumpable video chapter segment.
type VideoChapter struct {
	FromSec int
	ToSec   int
	Title   string
}

// SubtitlesFromDTO converts companionapi SubtitleTrackDTO entries into player SubtitleSource entries.
func SubtitlesFromDTO(tracks []companionapi.SubtitleTrackDTO) []SubtitleSource {
	if len(tracks) == 0 {
		return nil
	}
	out := make([]SubtitleSource, 0, len(tracks))
	for _, tr := range tracks {
		rel := strings.TrimSpace(tr.RelPath)
		if rel == "" {
			rel = strings.TrimSpace(tr.VTT)
		}
		if rel == "" {
			rel = strings.TrimSpace(tr.SRT)
		}
		if rel == "" {
			continue
		}
		out = append(out, SubtitleSource{
			Lang:    strings.TrimSpace(tr.Lang),
			Label:   strings.TrimSpace(tr.Label),
			AI:      tr.AI,
			RelPath: rel,
		})
	}
	return out
}

// ChaptersFromDTO converts companionapi ChapterDTO entries into player VideoChapter entries.
func ChaptersFromDTO(chapters []companionapi.ChapterDTO) []VideoChapter {
	if len(chapters) == 0 {
		return nil
	}
	out := make([]VideoChapter, 0, len(chapters))
	for _, ch := range chapters {
		out = append(out, VideoChapter{
			FromSec: ch.FromSec,
			ToSec:   ch.ToSec,
			Title:   strings.TrimSpace(ch.Title),
		})
	}
	return out
}

// VideoTrack describes one playable part (分 P) or live recording segment.
type VideoTrack struct {
	Label          string
	RelPath        string
	DurationSec    int
	CodecHint      string
	AudioCodecHint string
	Width          int
	Height         int
	QualitySummary string
	AudioOnly      bool
	DanmakuRelPath string
	Subtitles      []SubtitleSource
	Chapters       []VideoChapter
}

// VideoRequest configures a VideoPlayer session.
type VideoRequest struct {
	ItemKey          string
	Title            string
	IsLiveRecording  bool
	IsLivePreview    bool   // active live recording real-time preview (.part / HLS)
	LiveRecordingKey string // companionapi live recording key for preview streaming
	Tracks           []VideoTrack
	StartIndex       int
}

const (
	defaultDanmakuOpacity = 0.85
	defaultDanmakuArea    = 0.5
	defaultDanmakuDensity = "medium"

	// playerControlsAutoHideDelay is how long the floating player controls stay
	// on screen during playback without any interaction before fading out.
	playerControlsAutoHideDelay = 3 * time.Second
)

// playerControlsAutoHide decides the immersive player's control visibility.
// pinned (paused, buffering, seeking, a sheet open, or an error panel) keeps
// the controls visible and clears the anchor so the countdown restarts on the
// first unpinned frame (no frames run while paused, so a stale anchor would
// hide the controls the instant playback resumes); otherwise visible controls
// hide once playerControlsAutoHideDelay has passed since activeAt. It returns
// the new hidden flag, the new activity anchor, and how long until the next
// auto-hide check is due (0 when none is pending).
func playerControlsAutoHide(now, activeAt time.Time, hidden, pinned bool) (bool, time.Time, time.Duration) {
	if pinned {
		return false, time.Time{}, 0
	}
	if hidden {
		return true, activeAt, 0
	}
	if activeAt.IsZero() || activeAt.After(now) {
		activeAt = now
	}
	elapsed := now.Sub(activeAt)
	if elapsed >= playerControlsAutoHideDelay {
		return true, activeAt, 0
	}
	return false, activeAt, playerControlsAutoHideDelay - elapsed
}

// VideoPlayer plays cached videos (with multi-P picker, in-memory danmaku
// overlay, WebVTT/SRT subtitles, and chapter jumps), multi-segment live
// recordings (sequential auto-advance), and active live recording real-time
// previews via plugins/videoplayer + Host.MediaProxy(), with landscape
// fullscreen and two-layer unsupported-codec detection (FR-MOB-014, FR-MOB-030).
type VideoPlayer struct {
	host    pagekit.Host
	req     VideoRequest
	win     *mygo.Window
	onClose func()

	mu              sync.Mutex
	closed          bool
	onCloseCalled   bool
	lifecyclePaused bool
	trackGen        uint64
	trackCtx        context.Context
	trackCancel     context.CancelFunc
	currentIdx      int
	player          PlaybackHandle
	ticket          string
	state           videoplayer.State
	posAnchorUI     time.Time
	unsupportedMsg  string
	loadErrMsg      string
	muted           bool
	landscape       bool
	pickerOpen      bool
	optionsOpen     bool
	seekFraction    float64
	startedInitial  bool
	nativeFallback  bool

	// Immersive overlay controls (UI clock based, see playerControlsAutoHide).
	controlsHidden   bool
	controlsActiveAt time.Time
	controlsSeeking  bool
	immersiveBars    bool

	// In-memory only danmaku & subtitle buffers (zero disk writes, wiped on close/switch).
	danmaku        *DanmakuEngine
	danmakuLoading bool
	danmakuErr     string
	danmakuEnabled bool
	danmakuOpacity float64
	danmakuDensity string
	danmakuArea    float64

	subtitleTracks  map[string]*SubtitleTrackData
	subtitleKey     string // "" = closed
	subtitleLoading bool
	subtitleErr     string
}

// NewVideoPlayer constructs a testable VideoPlayer instance.
func NewVideoPlayer(h pagekit.Host, req VideoRequest, onClose func()) *VideoPlayer {
	idx := req.StartIndex
	if idx < 0 {
		idx = 0
	}
	if len(req.Tracks) > 0 && idx >= len(req.Tracks) {
		idx = len(req.Tracks) - 1
	}
	vp := &VideoPlayer{
		host:           h,
		req:            req,
		onClose:        onClose,
		currentIdx:     idx,
		danmakuEnabled: true,
		danmakuOpacity: defaultDanmakuOpacity,
		danmakuDensity: defaultDanmakuDensity,
		danmakuArea:    defaultDanmakuArea,
		subtitleTracks: make(map[string]*SubtitleTrackData),
	}
	registerActive(vp, activeMediaHooks{
		closeFn:  vp.Close,
		pauseFn:  vp.PauseForLifecycle,
		resumeFn: vp.ResumeFromLifecycle,
	})
	return vp
}

// OpenVideoPlayer opens a full-screen child window playing req.
func OpenVideoPlayer(h pagekit.Host, req VideoRequest) *VideoPlayer {
	if h == nil || (len(req.Tracks) == 0 && !req.IsLivePreview) {
		return nil
	}
	// Close any existing active video player or image viewer first so rapid taps
	// or overlapping opens can never leave a hidden MediaPlayer playing underneath.
	CloseAllActive()

	if req.IsLivePreview && len(req.Tracks) == 0 {
		req.Tracks = []VideoTrack{{
			Label: firstNonEmptyStr(req.Title, "直播实时预览"),
		}}
	}
	var vp *VideoPlayer
	vp = NewVideoPlayer(h, req, func() {
		if vp == nil {
			return
		}
		vp.mu.Lock()
		win := vp.win
		vp.mu.Unlock()
		if win != nil {
			win.Close()
		}
	})
	// Mark startedInitial before PushWindow so an immediate frame rendered during
	// child.Show() never races to create a PlaybackHandle on the main window before
	// vp.win and its OnClose/OnClosed hooks are attached.
	vp.mu.Lock()
	vp.startedInitial = true
	vp.immersiveBars = true
	vp.mu.Unlock()
	// Immersive mode: hide the status and navigation bars (swipe from an edge
	// shows them transiently) with light icons; cleanup restores them. Called
	// without holding vp.mu (MyGo posts it to the main thread).
	setPlayerSystemBars(true)

	title := req.Title
	if strings.TrimSpace(title) == "" {
		if req.IsLivePreview {
			title = "直播实时预览"
		} else {
			title = "播放视频"
		}
	}
	w := h.PushWindow(title, func(c *ui.Context) {
		c.SetTheme(theme.TraceTheme())
		// Pure black behind the edge-to-edge video, including any cutout insets.
		c.Root().Background(playerBackground)
		vp.View(c)
	})
	vp.mu.Lock()
	vp.win = w
	vp.mu.Unlock()
	if w != nil {
		// Wire BOTH OnClose and OnClosed: MyGo's Window.Destroy(), Pop(), and
		// mobile navigation Popped() destroy the window without emitting OnClose.
		w.OnClose(func(*mygo.CloseEvent) {
			vp.cleanup()
		})
		w.OnClosed(func() {
			vp.cleanup()
		})
		if w.IsDestroyed() {
			vp.cleanup()
			return vp
		}
	}
	vp.StartTrack(vp.currentIdx)
	return vp
}

// Close stops playback, revokes proxy tickets, wipes in-memory danmaku/subtitles,
// restores screen orientation, and closes the window. Safe to call repeatedly.
func (vp *VideoPlayer) Close() {
	vp.cleanup()
	vp.mu.Lock()
	if vp.onCloseCalled {
		vp.mu.Unlock()
		return
	}
	vp.onCloseCalled = true
	fn := vp.onClose
	vp.mu.Unlock()
	if fn != nil {
		fn()
	}
}

// PauseForLifecycle pauses active playback when the app resigns active focus
// (e.g. Android onPause: Recents, split-screen, incoming call, screen lock).
// Because MyGo's Android VideoPlayerPlugin ignores "pause" while MediaPlayer
// is still preparing (!ready) and auto-starts in OnPreparedListener, this also
// mutes until ready and catches late Playing callbacks in handlePlayerState.
func (vp *VideoPlayer) PauseForLifecycle() {
	vp.mu.Lock()
	if vp.closed {
		vp.mu.Unlock()
		return
	}
	vp.lifecyclePaused = true
	p := vp.player
	ready := vp.state.Ready
	vp.mu.Unlock()
	if p != nil {
		if !ready {
			p.SetVolume(0)
		}
		p.Pause()
	}
}

// ResumeFromLifecycle clears the transient lifecycle pause flag when the app
// regains active focus. Playback stays paused until the user explicitly taps Play.
func (vp *VideoPlayer) ResumeFromLifecycle() {
	vp.mu.Lock()
	if vp.closed || !vp.lifecyclePaused {
		vp.mu.Unlock()
		return
	}
	vp.lifecyclePaused = false
	p := vp.player
	muted := vp.muted
	vp.mu.Unlock()
	if p != nil && !muted {
		p.SetVolume(1)
	}
}

// IsClosed reports whether the video player has been closed and torn down.
func (vp *VideoPlayer) IsClosed() bool {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	return vp.closed
}

func (vp *VideoPlayer) cleanup() {
	unregisterActive(vp)
	vp.mu.Lock()
	if vp.closed {
		vp.mu.Unlock()
		return
	}
	vp.closed = true
	vp.lifecyclePaused = false
	wasLandscape := vp.landscape
	vp.landscape = false
	wasImmersive := vp.immersiveBars
	vp.immersiveBars = false
	vp.mu.Unlock()

	vp.stopCurrentLocked()
	if wasLandscape {
		setOrientations(mygo.OrientationAny)
	}
	if wasImmersive {
		setPlayerSystemBars(false)
	}
}

// ControlsVisible reports whether the floating immersive controls are shown.
func (vp *VideoPlayer) ControlsVisible() bool {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	return !vp.controlsHidden
}

// ToggleControls shows or hides the floating controls (a tap on the video)
// and restarts the auto-hide countdown at now (UI clock).
func (vp *VideoPlayer) ToggleControls(now time.Time) {
	vp.mu.Lock()
	vp.controlsHidden = !vp.controlsHidden
	vp.controlsActiveAt = now
	vp.mu.Unlock()
}

// touchControls keeps the controls visible after an interaction with them.
func (vp *VideoPlayer) touchControls(now time.Time) {
	vp.mu.Lock()
	vp.controlsHidden = false
	vp.controlsActiveAt = now
	vp.mu.Unlock()
}

func (vp *VideoPlayer) notifyUI() {
	vp.mu.Lock()
	closed := vp.closed
	win := vp.win
	vp.mu.Unlock()
	if !closed && win != nil {
		win.Update(func() {})
	}
	if vp.host != nil {
		vp.host.Update(nil)
	}
}

func (vp *VideoPlayer) stopCurrentLocked() {
	vp.mu.Lock()
	vp.trackGen++
	p := vp.player
	ticket := vp.ticket
	cancelFetch := vp.trackCancel
	vp.player = nil
	vp.ticket = ""
	vp.trackCtx = nil
	vp.trackCancel = nil
	vp.state = videoplayer.State{}
	vp.posAnchorUI = time.Time{}
	vp.danmaku = nil
	vp.danmakuLoading = false
	vp.danmakuErr = ""
	clear(vp.subtitleTracks)
	vp.subtitleLoading = false
	vp.subtitleErr = ""
	vp.mu.Unlock()

	if cancelFetch != nil {
		cancelFetch()
	}
	if ticket != "" && vp.host != nil && vp.host.MediaProxy() != nil {
		vp.host.MediaProxy().RevokeTicket(ticket)
	}
	teardownPlaybackHandle(p)
}

// CurrentIndex returns the active track index.
func (vp *VideoPlayer) CurrentIndex() int {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	return vp.currentIdx
}

// UnsupportedMessage returns the active unsupported-codec explanation, if any.
func (vp *VideoPlayer) UnsupportedMessage() string {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	return vp.unsupportedMsg
}

// DanmakuCount returns the count of parsed in-memory danmaku entries for the active track.
func (vp *VideoPlayer) DanmakuCount() int {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	if vp.danmaku == nil {
		return 0
	}
	return vp.danmaku.Count()
}

// VisibleDanmaku computes currently visible danmaku entries for the active playback position.
func (vp *VideoPlayer) VisibleDanmaku(viewportW, viewportH float32) []PositionedDanmaku {
	vp.mu.Lock()
	if !vp.danmakuEnabled || vp.danmaku == nil || vp.req.IsLivePreview {
		vp.mu.Unlock()
		return nil
	}
	eng := vp.danmaku
	posSec := vp.state.Position.Seconds()
	area := vp.danmakuArea
	opacity := vp.danmakuOpacity
	density := vp.danmakuDensity
	vp.mu.Unlock()
	return eng.LayoutFrame(posSec, viewportW, viewportH, area, opacity, density)
}

// ActiveSubtitle returns the active subtitle cue text at the current playback position.
func (vp *VideoPlayer) ActiveSubtitle() string {
	vp.mu.Lock()
	defer vp.mu.Unlock()
	if vp.subtitleKey == "" || vp.req.IsLivePreview {
		return ""
	}
	tr := vp.subtitleTracks[vp.subtitleKey]
	if tr == nil {
		return ""
	}
	return tr.ActiveCueAt(vp.state.Position.Seconds())
}

// SetDanmakuEnabled toggles danmaku overlay visibility.
func (vp *VideoPlayer) SetDanmakuEnabled(enabled bool) {
	vp.mu.Lock()
	vp.danmakuEnabled = enabled
	vp.mu.Unlock()
}

// SetDanmakuOpacity sets danmaku opacity in [0.2, 1.0].
func (vp *VideoPlayer) SetDanmakuOpacity(opacity float64) {
	if math.IsNaN(opacity) || math.IsInf(opacity, 0) {
		return
	}
	if opacity < 0.2 {
		opacity = 0.2
	}
	if opacity > 1.0 {
		opacity = 1.0
	}
	vp.mu.Lock()
	vp.danmakuOpacity = opacity
	vp.mu.Unlock()
}

// SetDanmakuDensity sets danmaku density ("low", "medium", "high", "unlimited").
func (vp *VideoPlayer) SetDanmakuDensity(density string) {
	vp.mu.Lock()
	vp.danmakuDensity = NormalizeDanmakuDensity(density)
	vp.mu.Unlock()
}

// SetDanmakuArea sets vertical screen area ratio (0.25, 0.5, 1.0).
func (vp *VideoPlayer) SetDanmakuArea(area float64) {
	if area <= 0 || area > 1.0 {
		area = defaultDanmakuArea
	}
	vp.mu.Lock()
	vp.danmakuArea = area
	vp.mu.Unlock()
}

// SelectSubtitle selects a subtitle track key ("" disables subtitles) and fetches
// it into memory if not yet loaded for the active track.
func (vp *VideoPlayer) SelectSubtitle(trackKey string) {
	vp.mu.Lock()
	vp.subtitleKey = strings.TrimSpace(trackKey)
	vp.subtitleErr = ""
	if vp.subtitleKey == "" {
		vp.subtitleLoading = false
		vp.mu.Unlock()
		return
	}
	if vp.subtitleTracks[vp.subtitleKey] != nil {
		vp.subtitleLoading = false
		vp.mu.Unlock()
		return
	}
	idx := vp.currentIdx
	gen := vp.trackGen
	trackCtx := vp.trackCtx
	closed := vp.closed
	vp.mu.Unlock()

	if closed || idx < 0 || idx >= len(vp.req.Tracks) {
		return
	}
	for _, src := range vp.req.Tracks[idx].Subtitles {
		if src.TrackKey() == trackKey {
			vp.fetchSubtitleAsync(trackCtx, gen, src)
			return
		}
	}
}

// StartTrack starts playback of track idx after Layer-1 MediaCodecList pre-check.
func (vp *VideoPlayer) StartTrack(idx int) {
	if idx < 0 || idx >= len(vp.req.Tracks) {
		return
	}
	vp.stopCurrentLocked()

	track := vp.req.Tracks[idx]
	vp.mu.Lock()
	if vp.closed {
		vp.mu.Unlock()
		return
	}
	trackCtx, trackCancel := context.WithCancel(context.Background())
	vp.trackCtx = trackCtx
	vp.trackCancel = trackCancel
	vp.startedInitial = true
	vp.currentIdx = idx
	gen := vp.trackGen
	vp.state = videoplayer.State{}
	vp.posAnchorUI = time.Time{}
	vp.unsupportedMsg = ""
	vp.loadErrMsg = ""
	vp.nativeFallback = false
	vp.seekFraction = 0
	muted := vp.muted
	lifecyclePaused := vp.lifecyclePaused
	wantSubKey := vp.subtitleKey
	win := vp.win
	vp.mu.Unlock()

	// Layer 1: Pre-check codec capabilities via Kotlin MediaCodecList(ALL_CODECS).
	capRes := codeccheck.CheckTrack(track.CodecHint+" "+track.QualitySummary, track.AudioCodecHint, track.Width, track.Height)
	if capRes.Known && !capRes.Supported {
		vp.mu.Lock()
		if !vp.closed && vp.trackGen == gen {
			vp.unsupportedMsg = capRes.Message
		}
		vp.mu.Unlock()
		vp.notifyUI()
		return
	}

	if vp.host == nil || vp.host.MediaProxy() == nil {
		vp.mu.Lock()
		if !vp.closed && vp.trackGen == gen {
			vp.loadErrMsg = "尚未连接到电脑端，无法读取视频流"
		}
		vp.mu.Unlock()
		return
	}

	vp.mu.Lock()
	staleBeforeTicket := vp.closed || vp.trackGen != gen
	vp.mu.Unlock()
	if staleBeforeTicket {
		return
	}

	loopURL, ticket, err := vp.issueTrackTicket(track)
	if err != nil {
		vp.mu.Lock()
		if !vp.closed && vp.trackGen == gen {
			if vp.req.IsLivePreview {
				vp.loadErrMsg = "无法准备直播实时预览地址：" + err.Error()
			} else {
				vp.loadErrMsg = "无法准备本机视频播放地址"
			}
		}
		vp.mu.Unlock()
		vp.notifyUI()
		return
	}

	vp.mu.Lock()
	staleBeforeCreate := vp.closed || vp.trackGen != gen
	lifecyclePaused = vp.lifecyclePaused
	if vp.win != nil {
		win = vp.win
	}
	vp.mu.Unlock()
	if staleBeforeCreate {
		vp.host.MediaProxy().RevokeTicket(ticket)
		return
	}

	if win == nil {
		win = vp.host.Window()
	}
	p, err := newPlaybackHandle(win, loopURL, videoplayer.Options{
		AutoPlay: !lifecyclePaused,
		Muted:    muted || lifecyclePaused,
	})
	if err != nil {
		vp.host.MediaProxy().RevokeTicket(ticket)
		vp.mu.Lock()
		if !vp.closed && vp.trackGen == gen {
			if errors.Is(err, errors.ErrUnsupported) {
				vp.nativeFallback = true
			} else {
				vp.loadErrMsg = "无法启动系统播放器：" + err.Error()
			}
		}
		vp.mu.Unlock()
		vp.notifyUI()
		return
	}

	vp.mu.Lock()
	if vp.closed || vp.trackGen != gen {
		vp.mu.Unlock()
		vp.host.MediaProxy().RevokeTicket(ticket)
		teardownPlaybackHandle(p)
		return
	}
	prevPlayer := vp.player
	prevTicket := vp.ticket
	vp.player = p
	vp.ticket = ticket
	nowPaused := vp.lifecyclePaused
	vp.mu.Unlock()

	if prevTicket != "" {
		vp.host.MediaProxy().RevokeTicket(prevTicket)
	}
	teardownPlaybackHandle(prevPlayer)
	if nowPaused {
		p.SetVolume(0)
		p.Pause()
	}

	p.OnState(func(st videoplayer.State) {
		vp.handlePlayerState(p, idx, track, st)
	})

	// Load in-memory danmaku & selected subtitle asynchronously (never persisted to phone disk).
	if !vp.req.IsLivePreview {
		if strings.TrimSpace(track.DanmakuRelPath) != "" {
			vp.fetchDanmakuAsync(trackCtx, gen, track.DanmakuRelPath)
		}
		if wantSubKey != "" {
			matched := false
			for _, src := range track.Subtitles {
				if src.TrackKey() == wantSubKey {
					matched = true
					vp.fetchSubtitleAsync(trackCtx, gen, src)
					break
				}
			}
			if !matched {
				vp.mu.Lock()
				if vp.trackGen == gen {
					vp.subtitleKey = ""
				}
				vp.mu.Unlock()
			}
		}
	}

	vp.notifyUI()
}

func (vp *VideoPlayer) issueTrackTicket(track VideoTrack) (string, string, error) {
	if vp.req.IsLivePreview {
		key := strings.TrimSpace(vp.req.LiveRecordingKey)
		if key == "" {
			key = strings.TrimSpace(vp.req.ItemKey)
		}
		return issueLivePreviewTicket(vp.host.MediaProxy(), key)
	}
	return vp.host.MediaProxy().IssueTicket(vp.req.ItemKey, track.RelPath)
}

func (vp *VideoPlayer) fetchDanmakuAsync(parent context.Context, gen uint64, relPath string) {
	cli := vp.host.Client()
	if cli == nil || strings.TrimSpace(vp.req.ItemKey) == "" || strings.TrimSpace(relPath) == "" {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	vp.mu.Lock()
	if vp.closed || vp.trackGen != gen {
		vp.mu.Unlock()
		return
	}
	vp.danmakuLoading = true
	vp.danmakuErr = ""
	vp.mu.Unlock()

	itemKey := vp.req.ItemKey
	go func() {
		ctx, cancel := context.WithTimeout(parent, 15*time.Second)
		defer cancel()
		raw, err := cli.FetchDanmaku(ctx, itemKey, relPath)
		var eng *DanmakuEngine
		if err == nil {
			eng, err = ParseDanmakuXML(raw)
		}
		vp.mu.Lock()
		if vp.closed || vp.trackGen != gen {
			vp.mu.Unlock()
			return
		}
		vp.danmakuLoading = false
		if err != nil {
			vp.danmaku = nil
			vp.danmakuErr = "弹幕加载失败"
		} else {
			vp.danmaku = eng
			vp.danmakuErr = ""
		}
		vp.mu.Unlock()
		vp.notifyUI()
	}()
}

func (vp *VideoPlayer) fetchSubtitleAsync(parent context.Context, gen uint64, src SubtitleSource) {
	cli := vp.host.Client()
	if cli == nil || strings.TrimSpace(vp.req.ItemKey) == "" || strings.TrimSpace(src.RelPath) == "" {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	key := src.TrackKey()
	vp.mu.Lock()
	if vp.closed || vp.trackGen != gen {
		vp.mu.Unlock()
		return
	}
	vp.subtitleLoading = true
	vp.subtitleErr = ""
	vp.mu.Unlock()

	itemKey := vp.req.ItemKey
	go func() {
		ctx, cancel := context.WithTimeout(parent, 15*time.Second)
		defer cancel()
		raw, err := cli.FetchSubtitle(ctx, itemKey, src.RelPath)
		vp.mu.Lock()
		if vp.closed || vp.trackGen != gen {
			vp.mu.Unlock()
			return
		}
		vp.subtitleLoading = false
		if err != nil {
			vp.subtitleErr = "字幕加载失败"
		} else {
			parsed := NewSubtitleTrack(src.Lang, src.DisplayLabel(), raw)
			vp.subtitleTracks[key] = &parsed
			vp.subtitleErr = ""
		}
		vp.mu.Unlock()
		vp.notifyUI()
	}()
}

func (vp *VideoPlayer) handlePlayerState(p PlaybackHandle, idx int, track VideoTrack, st videoplayer.State) {
	vp.mu.Lock()
	if vp.closed || vp.player != p {
		vp.mu.Unlock()
		return
	}
	lifecyclePaused := vp.lifecyclePaused
	vp.state = st
	vp.posAnchorUI = time.Time{}
	if st.Duration > 0 {
		frac := float64(st.Position) / float64(st.Duration)
		if frac < 0 {
			frac = 0
		}
		if frac > 1 {
			frac = 1
		}
		vp.seekFraction = frac
	}

	// If Android MediaPlayer auto-started in OnPreparedListener after the app
	// already resigned active focus (onPause), enforce mute+pause immediately.
	if lifecyclePaused && st.Playing {
		vp.state.Playing = false
		vp.mu.Unlock()
		p.SetVolume(0)
		p.Pause()
		vp.notifyUI()
		return
	}

	// Layer 2a: Runtime silent video-track drop detection (Android MediaPlayer
	// reports Ready=true, Error="", Width=0, Height=0 for unsupported video codecs).
	if st.Ready && !track.AudioOnly && st.Width == 0 && st.Height == 0 {
		_, vLabel, _, _ := codeccheck.ParseCodecHints(track.CodecHint, track.QualitySummary)
		vp.unsupportedMsg = codeccheck.UnsupportedMessage(vLabel, false)
		vp.mu.Unlock()
		vp.stopCurrentLocked()
		vp.notifyUI()
		return
	}

	// Layer 2b: Runtime MediaPlayer error classification (codec vs network).
	if st.Error != "" {
		if msg, isCodec := classifyRuntimeCodecError(st.Error, track); isCodec {
			vp.unsupportedMsg = msg
		} else if vp.req.IsLivePreview {
			vp.loadErrMsg = "直播实时预览中断：" + st.Error
		} else {
			vp.loadErrMsg = "视频播放失败：" + st.Error
		}
		vp.mu.Unlock()
		vp.stopCurrentLocked()
		vp.notifyUI()
		return
	}

	// Sequential multi-part live recording auto-advance (never in live preview mode or while paused by lifecycle).
	shouldAdvance := !lifecyclePaused && st.Ended && vp.req.IsLiveRecording && !vp.req.IsLivePreview && idx+1 < len(vp.req.Tracks)
	vp.mu.Unlock()

	if shouldAdvance {
		vp.StartTrack(idx + 1)
		return
	}
	vp.notifyUI()
}

func classifyRuntimeCodecError(errText string, track VideoTrack) (string, bool) {
	lower := strings.ToLower(errText)
	codecSignals := []string{
		"codec", "decoder", "unsupported", "format", "av1", "av01", "hevc", "hvc1", "h265", "flac", "media_error_unsupported",
	}
	isCodec := false
	for _, sig := range codecSignals {
		if strings.Contains(lower, sig) {
			isCodec = true
			break
		}
	}
	_, vLabel, _, aLabel := codeccheck.ParseCodecHints(track.CodecHint, track.QualitySummary, track.AudioCodecHint)
	if isCodec {
		if vLabel != "" {
			return codeccheck.UnsupportedMessage(vLabel, false), true
		}
		if aLabel != "" {
			return codeccheck.UnsupportedMessage(aLabel, true), true
		}
		return codeccheck.UnsupportedMessage("", false), true
	}
	// If error is not obviously HTTP/network and track uses a codec prone to phone incompatibility (AV1/HEVC/FLAC).
	if !strings.Contains(lower, "http") && !strings.Contains(lower, "network") && !strings.Contains(lower, "timeout") && !strings.Contains(lower, "refused") {
		if vLabel == "AV1" || vLabel == "HEVC" || vLabel == "VP9" {
			return codeccheck.UnsupportedMessage(vLabel, false), true
		}
		if aLabel == "FLAC" {
			return codeccheck.UnsupportedMessage(aLabel, true), true
		}
	}
	return "", false
}

// ToggleLandscape toggles landscape fullscreen via mygo.SetOrientations.
func (vp *VideoPlayer) ToggleLandscape() {
	vp.mu.Lock()
	vp.landscape = !vp.landscape
	land := vp.landscape
	vp.mu.Unlock()
	if land {
		setOrientations(mygo.OrientationLandscape)
	} else {
		setOrientations(mygo.OrientationAny)
	}
}

func (vp *VideoPlayer) seekTo(p PlaybackHandle, curTrack VideoTrack, target time.Duration) {
	if p == nil {
		return
	}
	if target < 0 {
		target = 0
	}
	p.Seek(target)
	vp.mu.Lock()
	vp.state.Position = target
	vp.posAnchorUI = time.Time{}
	dur := vp.state.Duration
	if dur <= 0 && curTrack.DurationSec > 0 {
		dur = time.Duration(curTrack.DurationSec) * time.Second
	}
	if dur > 0 {
		frac := float64(target) / float64(dur)
		if frac < 0 {
			frac = 0
		}
		if frac > 1 {
			frac = 1
		}
		vp.seekFraction = frac
	}
	vp.mu.Unlock()
}

// View renders the full-screen video player with in-memory danmaku overlay,
// synchronized subtitle captions, chapter jump strip, options sheet, and
// multi-P / segment picker sheet.
func (vp *VideoPlayer) View(c *ui.Context) {
	vp.mu.Lock()
	closed := vp.closed
	started := vp.startedInitial
	vp.mu.Unlock()
	if closed {
		return
	}
	if !started && len(vp.req.Tracks) > 0 {
		vp.StartTrack(vp.currentIdx)
	}

	c.OnWindowShortcut(0, ui.KeyEscape, func() { vp.Close() })
	c.OnWindowShortcut(0, ui.KeyBack, func() { vp.Close() })

	now := c.Now()
	vw, vh := c.Size()
	if vw <= 0 {
		vw = 412
	}
	if vh <= 0 {
		vh = 915
	}

	vp.mu.Lock()
	idx := vp.currentIdx
	p := vp.player
	st := vp.state
	unsupported := vp.unsupportedMsg
	loadErr := vp.loadErrMsg
	muted := vp.muted
	landscape := vp.landscape
	nativeFallback := vp.nativeFallback
	seekVal := vp.seekFraction

	dmEngine := vp.danmaku
	dmEnabled := vp.danmakuEnabled
	dmOpacity := vp.danmakuOpacity
	dmDensity := vp.danmakuDensity
	dmArea := vp.danmakuArea
	dmLoading := vp.danmakuLoading
	dmErr := vp.danmakuErr

	subKey := vp.subtitleKey
	var activeSubTrack *SubtitleTrackData
	if subKey != "" {
		activeSubTrack = vp.subtitleTracks[subKey]
	}
	subLoading := vp.subtitleLoading
	subErr := vp.subtitleErr

	// Smoothly interpolate playback position between MediaPlayer state ticks while playing.
	posSec := st.Position.Seconds()
	if st.Playing && !vp.req.IsLivePreview {
		if vp.posAnchorUI.IsZero() {
			vp.posAnchorUI = now
		} else {
			delta := now.Sub(vp.posAnchorUI)
			if delta > 0 {
				if delta > 2*time.Second {
					delta = 2 * time.Second
				}
				posSec += delta.Seconds()
				if st.Duration > 0 && posSec > st.Duration.Seconds() {
					posSec = st.Duration.Seconds()
				}
			}
		}
	} else {
		vp.posAnchorUI = time.Time{}
	}
	vp.mu.Unlock()

	var curTrack VideoTrack
	if idx >= 0 && idx < len(vp.req.Tracks) {
		curTrack = vp.req.Tracks[idx]
	}

	hasDanmaku := !vp.req.IsLivePreview && (curTrack.DanmakuRelPath != "" || dmEngine != nil)
	hasSubtitles := !vp.req.IsLivePreview && len(curTrack.Subtitles) > 0
	hasOptions := hasDanmaku || hasSubtitles
	hasChapters := !vp.req.IsLivePreview && len(curTrack.Chapters) > 0 && unsupported == "" && loadErr == ""

	// Schedule smooth overlay animation frames while playing with active danmaku or subtitles.
	if st.Playing && unsupported == "" && loadErr == "" && !vp.req.IsLivePreview &&
		((dmEnabled && dmEngine != nil && dmEngine.Count() > 0) || activeSubTrack != nil) {
		c.After(33 * time.Millisecond)
	}

	var visibleDanmaku []PositionedDanmaku
	dmTop := float32(64)
	dmHeight := vh - 210
	if dmHeight < 120 {
		dmHeight = 120
	}
	if !vp.req.IsLivePreview && unsupported == "" && loadErr == "" && dmEnabled && dmEngine != nil && dmEngine.Count() > 0 {
		visibleDanmaku = dmEngine.LayoutFrame(posSec, vw, dmHeight, dmArea, dmOpacity, dmDensity)
	}

	activeCaption := ""
	if !vp.req.IsLivePreview && unsupported == "" && loadErr == "" && activeSubTrack != nil {
		activeCaption = activeSubTrack.ActiveCueAt(posSec)
	}

	// Immersive overlay controls: a tap toggles them; while playing they hide
	// after playerControlsAutoHideDelay without interaction, and they stay
	// pinned while paused, buffering, seeking, a sheet is open, or an error /
	// fallback panel is shown.
	canToggleControls := p != nil && unsupported == "" && loadErr == ""
	vp.mu.Lock()
	seeking := vp.controlsSeeking
	vp.mu.Unlock()
	pinned := !canToggleControls || !st.Playing || seeking || vp.optionsOpen || vp.pickerOpen
	hasBottomControls := (unsupported == "" && loadErr == "") || hasChapters || (len(vp.req.Tracks) > 1 && !vp.req.IsLivePreview)

	ui.Box(c).Fill().Background(playerBackground).Children(func() {
		// Video surface (edge-to-edge; the native view keeps the aspect ratio) or state panel.
		switch {
		case unsupported != "":
			ui.Column(c).Fill().Justify(ui.Center).AlignItems(ui.Center).Padding(32, 24).Gap(12).Children(func() {
				DrawIcon(c, "alert-circle", 40, theme.ColorDotYellow, 1.8)
				ui.Text(c, unsupported).
					FontSize(16).FontWeight(600).TextColor(theme.ColorWhite).TextAlign(ui.Center)
				if curTrack.QualitySummary != "" {
					ui.Text(c, "文件规格："+curTrack.QualitySummary).
						FontSize(13).TextColor(ui.RGBA(255, 255, 255, 0.7)).TextAlign(ui.Center)
				}
				ui.Text(c, "电脑端不转码，可在电脑端 TRACE 中播放。").
					FontSize(13).LineHeight(theme.LineHeightCompact).TextColor(ui.RGBA(255, 255, 255, 0.65)).TextAlign(ui.Center)
			})
		case loadErr != "":
			ui.Column(c).Fill().Justify(ui.Center).AlignItems(ui.Center).Padding(32, 24).Gap(12).Children(func() {
				DrawIcon(c, "alert-circle", 36, theme.ColorError, 1.8)
				ui.Text(c, loadErr).FontSize(15).TextColor(theme.ColorWhite).TextAlign(ui.Center)
				retryBtn := ui.Button(c, "").
					Label("重试播放").
					MinHeight(44).Padding(8, 20).Radius(999).Background(theme.ColorAccent)
				retryBtn.Children(func() {
					ui.Text(c, "重试").FontSize(14).FontWeight(600).TextColor(theme.ColorWhite)
				})
				if retryBtn.Clicked() {
					vp.StartTrack(idx)
				}
			})
		case p != nil && p.NativeView() != nil:
			ui.WebView(c, p.NativeView()).Fill()
		case nativeFallback:
			ui.Column(c).Fill().Justify(ui.Center).AlignItems(ui.Center).Padding(32, 24).Gap(10).Children(func() {
				DrawIcon(c, "video", 36, theme.ColorWhite, 1.7)
				ui.Text(c, "系统播放器仅在手机端可用").FontSize(15).FontWeight(600).TextColor(theme.ColorWhite)
				if curTrack.Label != "" {
					ui.Text(c, curTrack.Label).FontSize(13).TextColor(ui.RGBA(255, 255, 255, 0.72))
				}
			})
		default:
			loadingText := "正在缓冲视频…"
			if vp.req.IsLivePreview {
				loadingText = "正在连接电脑端录制实时画面…"
			}
			ui.Column(c).Fill().Justify(ui.Center).AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Text(c, loadingText).FontSize(14).TextColor(ui.RGBA(255, 255, 255, 0.78))
			})
		}

		// Full-screen transparent tap target over the video that toggles the
		// controls. Painted over the native video view, it takes the taps there.
		if canToggleControls {
			tapLayer := ui.ButtonBase(c).
				Label("显示或隐藏播放控件").
				Absolute().Top(0).Left(0).Right(0).Bottom(0).ZIndex(4)
			if tapLayer.Clicked() {
				vp.ToggleControls(now)
			}
		}

		vp.mu.Lock()
		hidden, activeAt, hideWait := playerControlsAutoHide(now, vp.controlsActiveAt, vp.controlsHidden, pinned)
		vp.controlsHidden = hidden
		vp.controlsActiveAt = activeAt
		if hidden {
			vp.controlsSeeking = false
		}
		vp.mu.Unlock()
		if hideWait > 0 {
			c.After(hideWait)
		}
		controlsVisible := !hidden

		// In-memory danmaku overlay (painted directly, pass-through touch, zero overflow).
		if len(visibleDanmaku) > 0 {
			alphaF := float32(dmOpacity)
			if alphaF < 0.2 {
				alphaF = 0.2
			}
			if alphaF > 1 {
				alphaF = 1
			}
			shadowCol := ui.RGBA(0, 0, 0, alphaF*0.8)
			ui.Box(c).
				Absolute().Top(dmTop).Left(0).Right(0).Height(dmHeight).ZIndex(5).
				IgnoreInput(true).
				AccessHidden(true).
				Draw(func(painter *ui.Painter, r ui.Rect) {
					painter.Clip(r, 0, func() {
						for _, dm := range visibleDanmaku {
							x := r.X + dm.X
							y := r.Y + dm.Y
							col := ui.RGBA(dm.Color.R, dm.Color.G, dm.Color.B, alphaF)
							painter.Text(x+1, y+1, dm.Text, dm.FontSize, shadowCol)
							painter.Text(x, y, dm.Text, dm.FontSize, col)
						}
					})
				})
		}

		// Synchronized subtitle caption overlay: above the bottom controls while
		// they show, near the bottom edge while they are hidden.
		if activeCaption != "" {
			subBottom := float32(28)
			if controlsVisible && hasBottomControls {
				subBottom = 120
				if hasChapters {
					subBottom = 162
				}
			}
			ui.Row(c).
				Absolute().Bottom(subBottom).Left(16).Right(16).ZIndex(6).
				Justify(ui.Center).
				IgnoreInput(true).
				Children(func() {
					ui.Box(c).
						Label("当前字幕").
						MaxWidth(vw-32).
						Padding(6, 12).
						Radius(8).
						Background(ui.RGBA(0, 0, 0, 0.56)).
						Children(func() {
							ui.Text(c, activeCaption).
								FontSize(15).FontWeight(600).
								LineHeight(theme.LineHeightCompact).
								TextColor(theme.ColorWhite).
								TextAlign(ui.Center).
								MaxLines(3)
						})
				})
		}

		if controlsVisible {
			vp.renderTopScrim(c, idx, curTrack)
			if hasBottomControls {
				vp.renderBottomScrim(c, playerControlsFrame{
					now:          now,
					p:            p,
					st:           st,
					curTrack:     curTrack,
					posSec:       posSec,
					seekVal:      seekVal,
					unsupported:  unsupported,
					loadErr:      loadErr,
					muted:        muted,
					landscape:    landscape,
					hasChapters:  hasChapters,
					hasOptions:   hasOptions,
					hasDanmaku:   hasDanmaku,
					hasSubtitles: hasSubtitles,
					dmEnabled:    dmEnabled,
					subKey:       subKey,
				})
			} else {
				vp.mu.Lock()
				vp.controlsSeeking = false
				vp.mu.Unlock()
			}
		}

		// Danmaku & subtitle options bottom sheet (mobile.Sheet).
		if hasOptions {
			vp.renderOptionsSheet(c, curTrack, dmEngine, dmEnabled, dmOpacity, dmDensity, dmArea, dmLoading, dmErr, subKey, subLoading, subErr)
		}

		// Multi-P / live segment picker bottom sheet (mobile.Sheet).
		if len(vp.req.Tracks) > 1 && !vp.req.IsLivePreview {
			vp.renderTrackPickerSheet(c, idx)
		}
	})
}

// playerControlsFrame carries one frame's snapshot into the bottom scrim builder.
type playerControlsFrame struct {
	now          time.Time
	p            PlaybackHandle
	st           videoplayer.State
	curTrack     VideoTrack
	posSec       float64
	seekVal      float64
	unsupported  string
	loadErr      string
	muted        bool
	landscape    bool
	hasChapters  bool
	hasOptions   bool
	hasDanmaku   bool
	hasSubtitles bool
	dmEnabled    bool
	subKey       string
}

// renderTopScrim draws the top black → transparent gradient scrim with the
// back button, title, live preview badge and multi-P / segment line.
func (vp *VideoPlayer) renderTopScrim(c *ui.Context, idx int, curTrack VideoTrack) {
	ui.Column(c).
		Absolute().Top(0).Left(0).Right(0).ZIndex(10).
		Gradient(ui.RGBA(0, 0, 0, 0.72), ui.RGBA(0, 0, 0, 0), 180).
		Padding(6, 12, 30, 4).
		Children(func() {
			ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).ClipX().Children(func() {
				closeBtn := overlayIconButton(c, "关闭播放器", "chevron-left", 44, 24)
				if closeBtn.Clicked() {
					vp.Close()
				}

				ui.Column(c).Grow(1).Basis(0).Gap(2).ClipX().Children(func() {
					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).ClipX().Children(func() {
						if vp.req.IsLivePreview {
							ui.Box(c).Padding(2, 8).Radius(999).Background(theme.ColorLive).Shrink(0).Children(func() {
								ui.Text(c, "实时预览").FontSize(11).FontWeight(600).TextColor(theme.ColorWhite).SingleLine()
							})
						}
						title := vp.req.Title
						if title == "" {
							title = curTrack.Label
						}
						ui.Text(c, title).FontSize(15).FontWeight(600).TextColor(theme.ColorWhite).SingleLine().Grow(1).Shrink(1)
					})
					if len(vp.req.Tracks) > 1 && !vp.req.IsLivePreview {
						sub := fmt.Sprintf("P%d / %d", idx+1, len(vp.req.Tracks))
						if vp.req.IsLiveRecording {
							sub = fmt.Sprintf("分段 %d / %d", idx+1, len(vp.req.Tracks))
						}
						if curTrack.Label != "" {
							sub += " · " + curTrack.Label
						}
						ui.Text(c, sub).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.78)).SingleLine()
					}
				})
			})
		})
}

// renderBottomScrim draws the bottom transparent → black gradient scrim with
// the chapter strip, progress bar and times (or the live preview line), and
// the play / mute / danmaku & subtitle / picker / landscape buttons.
func (vp *VideoPlayer) renderBottomScrim(c *ui.Context, f playerControlsFrame) {
	p := f.p
	st := f.st
	curTrack := f.curTrack
	now := f.now
	ui.Column(c).
		Absolute().Bottom(0).Left(0).Right(0).ZIndex(10).
		Gradient(ui.RGBA(0, 0, 0, 0), ui.RGBA(0, 0, 0, 0.78), 180).
		Padding(36, 12, 8, 12).
		Gap(6).
		ClipX().
		Children(func() {
			// Chapter jump strip (horizontal scroll, highlighted current chapter).
			if f.hasChapters {
				ui.ScrollHorizontal(c).FillWidth().ClipX().Scrollbars(false).Children(func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						for ci, ch := range curTrack.Chapters {
							chapter := ch
							active := f.posSec >= float64(chapter.FromSec) &&
								(chapter.ToSec <= chapter.FromSec || f.posSec < float64(chapter.ToSec))
							ts := FormatDuration(chapter.FromSec)
							if ts == "" {
								ts = "00:00"
							}
							chText := ts
							if strings.TrimSpace(chapter.Title) != "" {
								chText += " " + strings.TrimSpace(chapter.Title)
							}
							chBtn := overlayPillButton(c.Key("ch-"+fmt.Sprint(ci)), fmt.Sprintf("章节跳转：%s", chText), chText, 34, active)
							if chBtn.Clicked() && p != nil {
								vp.touchControls(now)
								vp.seekTo(p, curTrack, time.Duration(chapter.FromSec)*time.Second)
							}
						}
					})
				})
			}

			// Progress slider (hidden in live preview mode) OR live stream status line.
			sliderShown := false
			if f.unsupported == "" && f.loadErr == "" {
				if vp.req.IsLivePreview {
					liveHint := "实时同步电脑端正在录制的直播画面"
					if sec := int(st.Position.Seconds()); sec > 0 {
						if d := FormatDuration(sec); d != "" {
							liveHint = "实时预览 · 已播放 " + d
						}
					}
					ui.Text(c, liveHint).FontSize(12).TextColor(ui.RGBA(255, 255, 255, 0.85)).SingleLine()
				} else {
					sliderShown = true
					durSec := int(st.Duration.Seconds())
					if durSec <= 0 {
						durSec = curTrack.DurationSec
					}
					posInt := int(f.posSec)
					ui.Row(c).FillWidth().Gap(10).AlignItems(ui.Center).Children(func() {
						posText := FormatDuration(posInt)
						if posText == "" {
							posText = "00:00"
						}
						ui.Text(c, posText).FontSize(12).FontWeight(500).TextColor(theme.ColorWhite).SingleLine().Shrink(0)

						sliderVal := f.seekVal
						sl := overlaySeekBar(c, &sliderVal)
						pressed := sl.Pressed()
						vp.mu.Lock()
						vp.controlsSeeking = pressed
						vp.mu.Unlock()
						if pressed {
							vp.touchControls(now)
						}
						if sl.Changed() && p != nil {
							vp.touchControls(now)
							targetDur := st.Duration
							if targetDur <= 0 && curTrack.DurationSec > 0 {
								targetDur = time.Duration(curTrack.DurationSec) * time.Second
							}
							if targetDur > 0 {
								vp.seekTo(p, curTrack, time.Duration(float64(targetDur)*sliderVal))
							}
						}

						durText := FormatDuration(durSec)
						if durText == "" {
							durText = "--:--"
						}
						ui.Text(c, durText).FontSize(12).FontWeight(500).TextColor(ui.RGBA(255, 255, 255, 0.82)).SingleLine().Shrink(0)
					})
				}
			}
			if !sliderShown {
				vp.mu.Lock()
				vp.controlsSeeking = false
				vp.mu.Unlock()
			}

			ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).ClipX().Children(func() {
				if f.unsupported == "" && f.loadErr == "" && p != nil {
					playLbl := "播放"
					playIcon := "play"
					if st.Playing {
						playLbl = "暂停"
						playIcon = "pause"
					}
					playBtn := overlayIconButton(c, playLbl, playIcon, 44, 22)
					if playBtn.Clicked() {
						vp.touchControls(now)
						if st.Playing {
							p.Pause()
						} else {
							vp.mu.Lock()
							vp.lifecyclePaused = false
							isMuted := vp.muted
							vp.mu.Unlock()
							if !isMuted {
								p.SetVolume(1)
							}
							p.Play()
						}
					}

					muteIcon := "volume"
					muteLbl := "静音"
					if f.muted {
						muteIcon = "volume-mute"
						muteLbl = "取消静音"
					}
					muteBtn := overlayIconButton(c, muteLbl, muteIcon, 44, 22)
					if muteBtn.Clicked() {
						vp.touchControls(now)
						vp.mu.Lock()
						vp.muted = !vp.muted
						newMuted := vp.muted
						vp.mu.Unlock()
						if newMuted {
							p.SetVolume(0)
						} else {
							p.SetVolume(1)
						}
					}
				}

				ui.Box(c).Grow(1).Basis(0)

				// Danmaku & Subtitle options sheet button.
				if f.hasOptions && f.unsupported == "" && f.loadErr == "" {
					optText := "弹幕/字幕"
					if f.hasDanmaku && !f.hasSubtitles {
						if f.dmEnabled {
							optText = "弹幕 开"
						} else {
							optText = "弹幕 关"
						}
					} else if !f.hasDanmaku && f.hasSubtitles {
						if f.subKey != "" {
							optText = "字幕 开"
						} else {
							optText = "字幕"
						}
					}
					optActive := (f.hasDanmaku && f.dmEnabled) || f.subKey != ""
					optBtn := overlayPillButton(c, "弹幕与字幕设置", optText, 40, optActive)
					if optBtn.Clicked() {
						vp.touchControls(now)
						vp.optionsOpen = true
					}
				}

				// Multi-P or multi-segment picker button.
				if len(vp.req.Tracks) > 1 && !vp.req.IsLivePreview {
					btnTitle := fmt.Sprintf("选集 (%d)", len(vp.req.Tracks))
					if vp.req.IsLiveRecording {
						btnTitle = fmt.Sprintf("分段 (%d)", len(vp.req.Tracks))
					}
					pickBtn := overlayPillButton(c, btnTitle, btnTitle, 40, false)
					if pickBtn.Clicked() {
						vp.touchControls(now)
						vp.pickerOpen = true
					}
				}

				// Landscape fullscreen toggle.
				landLabel := "横屏全屏"
				if f.landscape {
					landLabel = "退出横屏"
				}
				landBtn := overlayIconButton(c, landLabel, "fullscreen", 44, 20)
				if landBtn.Clicked() {
					vp.touchControls(now)
					vp.ToggleLandscape()
				}
			})
		})
}

// overlayIconButton is a borderless transparent icon button for the immersive
// player overlays: white icon, at least 44 dp touch target, and only a faint
// translucent circle while pressed (no solid background).
func overlayIconButton(c *ui.Context, label, icon string, size, iconSize float32) ui.Element {
	if size < 44 {
		size = 44
	}
	btn := ui.ButtonBase(c).
		Label(label).
		Size(size, size).
		Radius(size / 2).
		Center().
		Shrink(0)
	if btn.Pressed() {
		btn.Background(ui.RGBA(255, 255, 255, 0.18))
	}
	btn.Children(func() {
		DrawIcon(c, icon, iconSize, theme.ColorWhite, 2)
	})
	return btn
}

// overlaySeekBar is the immersive progress bar: a thin translucent white track,
// an accent played portion and a white thumb, readable over any video frame.
func overlaySeekBar(c *ui.Context, value *float64) ui.Element {
	const padX, thumb, trackH = float32(8), float32(14), float32(3)
	sl := ui.SliderBase(c, value, 0, 1).
		Label("播放进度").
		Grow(1).Basis(0).
		Height(32).
		PaddingX(padX)
	sl.Draw(func(pt *ui.Painter, r ui.Rect) {
		v := float32(*value)
		if v < 0 || v != v {
			v = 0
		}
		if v > 1 {
			v = 1
		}
		x0 := r.X + padX
		w := r.W - 2*padX
		if w < 0 {
			w = 0
		}
		cy := r.Y + r.H/2
		pt.Fill(ui.Rect{X: x0, Y: cy - trackH/2, W: w, H: trackH}, ui.RGBA(255, 255, 255, 0.32), trackH/2)
		pt.Fill(ui.Rect{X: x0, Y: cy - trackH/2, W: w * v, H: trackH}, theme.ColorAccent, trackH/2)
		pt.Fill(ui.Rect{X: x0 + w*v - thumb/2, Y: cy - thumb/2, W: thumb, H: thumb}, theme.ColorWhite, thumb/2)
	})
	return sl
}

// overlayPillButton is a translucent capsule text button for the immersive
// player overlays: white text with a thin light rim; active state adds a
// translucent accent tint instead of a solid fill.
func overlayPillButton(c *ui.Context, label, text string, minH float32, active bool) ui.Element {
	bg := ui.RGBA(255, 255, 255, 0.10)
	rim := ui.RGBA(255, 255, 255, 0.38)
	if active {
		bg = theme.ColorAccent.Alpha(0.42)
		rim = theme.ColorAccent.Alpha(0.9)
	}
	btn := ui.ButtonBase(c).
		Label(label).
		MinHeight(minH).
		Padding(6, 12).
		Radius(999).
		Background(bg).
		Border(1, rim).
		Center().
		Shrink(0)
	if btn.Pressed() {
		btn.Background(ui.RGBA(255, 255, 255, 0.22))
	}
	btn.Children(func() {
		ui.Text(c, text).FontSize(12).FontWeight(600).TextColor(theme.ColorWhite).SingleLine()
	})
	return btn
}

func (vp *VideoPlayer) renderOptionsSheet(
	c *ui.Context,
	curTrack VideoTrack,
	dmEngine *DanmakuEngine,
	dmEnabled bool,
	dmOpacity float64,
	dmDensity string,
	dmArea float64,
	dmLoading bool,
	dmErr string,
	subKey string,
	subLoading bool,
	subErr string,
) {
	bg := theme.ColorBgMain
	mobile.Sheet(c, &vp.optionsOpen, mobile.SheetOptions{
		Detents:    []float32{0.62, 0.88},
		Background: &bg,
		Label:      "弹幕与字幕设置面板",
	}, func() {
		theme.Scroll(c).Fill().Children(func() {
			ui.Column(c).FillWidth().Padding(10, 16, 24, 16).Gap(14).ClipX().Children(func() {
				ui.Text(c, "弹幕与字幕").FontSize(16).FontWeight(600).TextColor(theme.ColorTextMain)

				// 1. Danmaku section.
				ui.Column(c).FillWidth().Padding(12, 14).Radius(12).Background(theme.ColorBgPanel).Border(1, theme.ColorBorder).Gap(10).ClipX().Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Children(func() {
						ui.Column(c).Grow(1).Shrink(1).Gap(2).Children(func() {
							ui.Text(c, "显示弹幕").FontSize(14).FontWeight(600).TextColor(theme.ColorTextMain).SingleLine()
							statusTxt := "此视频暂无弹幕"
							switch {
							case dmLoading:
								statusTxt = "正在加载弹幕…"
							case dmErr != "":
								statusTxt = dmErr
							case dmEngine != nil && dmEngine.Count() > 0:
								statusTxt = fmt.Sprintf("已加载 %d 条弹幕（仅内存，不落盘）", dmEngine.Count())
							}
							ui.Text(c, statusTxt).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine()
						})
						enabled := dmEnabled
						canToggle := curTrack.DanmakuRelPath != "" || dmEngine != nil
						if ui.Switch(c, &enabled).Label("弹幕开关").Disabled(!canToggle).Changed() {
							vp.SetDanmakuEnabled(enabled)
						}
					})

					if curTrack.DanmakuRelPath != "" || dmEngine != nil {
						// Opacity presets.
						ui.Column(c).FillWidth().Gap(6).Children(func() {
							ui.Text(c, "透明度").FontSize(12).FontWeight(600).TextColor(theme.ColorTextMuted)
							ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
								for _, opt := range []struct {
									label string
									val   float64
								}{
									{"40%", 0.40},
									{"60%", 0.60},
									{"85%", 0.85},
									{"100%", 1.00},
								} {
									active := math.Abs(dmOpacity-opt.val) < 0.06
									if optionChipButton(c.Key("op-"+opt.label), opt.label, "弹幕透明度："+opt.label, active).Clicked() {
										vp.SetDanmakuOpacity(opt.val)
									}
								}
							})
						})

						// Density presets.
						ui.Column(c).FillWidth().Gap(6).Children(func() {
							ui.Text(c, "密度").FontSize(12).FontWeight(600).TextColor(theme.ColorTextMuted)
							ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
								for _, opt := range []struct {
									key   string
									label string
								}{
									{"low", "低"},
									{"medium", "中"},
									{"high", "高"},
									{"unlimited", "不限"},
								} {
									active := NormalizeDanmakuDensity(dmDensity) == opt.key
									if optionChipButton(c.Key("den-"+opt.key), opt.label, "弹幕密度："+opt.label, active).Clicked() {
										vp.SetDanmakuDensity(opt.key)
									}
								}
							})
						})

						// Display area presets.
						ui.Column(c).FillWidth().Gap(6).Children(func() {
							ui.Text(c, "显示区域").FontSize(12).FontWeight(600).TextColor(theme.ColorTextMuted)
							ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
								for _, opt := range []struct {
									label string
									val   float64
								}{
									{"1/4 屏", 0.25},
									{"半屏", 0.50},
									{"全屏", 1.00},
								} {
									active := math.Abs(dmArea-opt.val) < 0.08
									if optionChipButton(c.Key("area-"+opt.label), opt.label, "弹幕区域："+opt.label, active).Clicked() {
										vp.SetDanmakuArea(opt.val)
									}
								}
							})
						})
					}
				})

				// 2. Subtitle section.
				ui.Column(c).FillWidth().Padding(12, 14).Radius(12).Background(theme.ColorBgPanel).Border(1, theme.ColorBorder).Gap(10).ClipX().Children(func() {
					ui.Text(c, "字幕轨").FontSize(14).FontWeight(600).TextColor(theme.ColorTextMain)
					if len(curTrack.Subtitles) == 0 {
						ui.Text(c, "此视频暂无可用字幕").FontSize(12).TextColor(theme.ColorTextMuted)
					} else {
						if subLoading {
							ui.Text(c, "正在加载字幕…").FontSize(12).TextColor(theme.ColorAccent)
						} else if subErr != "" {
							ui.Text(c, subErr).FontSize(12).TextColor(theme.ColorError)
						}
						ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
							if optionChipButton(c.Key("sub-off"), "关闭", "关闭字幕", subKey == "").Clicked() {
								vp.SelectSubtitle("")
							}
							for si, src := range curTrack.Subtitles {
								s := src
								k := s.TrackKey()
								lbl := s.DisplayLabel()
								if optionChipButton(c.Key("sub-"+fmt.Sprint(si)), lbl, "选择字幕："+lbl, subKey == k).Clicked() {
									vp.SelectSubtitle(k)
								}
							}
						})
					}
				})
			})
		})
	})
}

func (vp *VideoPlayer) renderTrackPickerSheet(c *ui.Context, idx int) {
	sheetTitle := "选择分 P"
	if vp.req.IsLiveRecording {
		sheetTitle = "选择录像分段"
	}
	bg := theme.ColorBgMain
	mobile.Sheet(c, &vp.pickerOpen, mobile.SheetOptions{
		Detents:    []float32{0.55, 0.85},
		Background: &bg,
		Label:      sheetTitle,
	}, func() {
		ui.Column(c).Fill().Padding(8, 16).Gap(8).Children(func() {
			ui.Text(c, sheetTitle).FontSize(16).FontWeight(600).TextColor(theme.ColorTextMain)
			theme.Scroll(c).Grow(1).Basis(0).FillWidth().Children(func() {
				ui.Column(c).FillWidth().Gap(6).Children(func() {
					for i, tr := range vp.req.Tracks {
						selected := i == idx
						rowBg := theme.ColorBgMain
						borderCol := theme.ColorBorder
						titleCol := theme.ColorTextMain
						if selected {
							rowBg = theme.ColorAccentBg
							borderCol = theme.ColorAccent
							titleCol = theme.ColorAccent
						}
						prefix := fmt.Sprintf("P%d", i+1)
						if vp.req.IsLiveRecording {
							prefix = fmt.Sprintf("分段 %d", i+1)
						}
						label := prefix
						if tr.Label != "" {
							label += " · " + tr.Label
						}
						rowBtn := ui.Button(c.Key(i), "").
							Label(label).
							FillWidth().
							MinHeight(48).
							Padding(10, 12).
							Radius(10).
							Background(rowBg).
							Border(1, borderCol).
							Justify(ui.Start).
							AlignItems(ui.Center)
						rowBtn.Children(func() {
							ui.Column(c).FillWidth().Gap(2).Children(func() {
								ui.Text(c, label).FontSize(14).FontWeight(500).TextColor(titleCol).SingleLine()
								meta := make([]string, 0, 2)
								if d := FormatDuration(tr.DurationSec); d != "" {
									meta = append(meta, d)
								}
								if tr.QualitySummary != "" {
									meta = append(meta, tr.QualitySummary)
								}
								if len(meta) > 0 {
									ui.Text(c, strings.Join(meta, " · ")).FontSize(12).TextColor(theme.ColorTextMuted).SingleLine()
								}
							})
						})
						if rowBtn.Clicked() {
							vp.pickerOpen = false
							vp.StartTrack(i)
						}
					}
				})
			})
		})
	})
}

func optionChipButton(c *ui.Context, text, label string, active bool) ui.Element {
	bg := theme.ColorBgMain
	borderCol := theme.ColorBorderStrong
	txtCol := theme.ColorTextMain
	if active {
		bg = theme.ColorAccentBg
		borderCol = theme.ColorAccent
		txtCol = theme.ColorAccent
	}
	btn := ui.Button(c, "").
		Label(label).
		MinHeight(36).
		Padding(6, 12).
		Radius(999).
		Background(bg).
		Border(1, borderCol).
		Justify(ui.Center).
		AlignItems(ui.Center)
	btn.Children(func() {
		ui.Text(c, text).FontSize(12).FontWeight(600).TextColor(txtCol).SingleLine()
	})
	return btn
}

// playerBackground is the pure black behind the immersive video player.
var playerBackground = ui.Hex("#000000")

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
