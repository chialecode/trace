package live

import (
	"context"
	"errors"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/subscription"
)

const (
	maxM3U8PlaylistBytes                = 1024 * 1024 // 1 MiB playlist limit (live.md §2.3)
	defaultMinFreeBytes                 = 1 << 30     // 1 GiB minimum free disk space (live.md §2.8)
	statusCacheTTL                      = 60 * time.Second
	defaultCheckpointInterval           = 5 * time.Second
	defaultStagedCheckpointInterval     = 15 * time.Second
	defaultStagedBusyCheckpointInterval = 30 * time.Second
	defaultHLSPlaylistTimeout           = 8 * time.Second
	defaultHLSProbeTimeout              = 4 * time.Second
	defaultHLSSegmentTimeout            = 12 * time.Second
	defaultHLSIdleTimeout               = 8 * time.Second
	defaultHLSWriteQueueMaxBytes        = 64 << 20 // 64 MiB lazily allocated bounded in-memory HLS segment buffer
	defaultFLVWriteQueueMaxBytes        = 64 << 20 // 64 MiB lazily allocated bounded in-memory HTTP-FLV buffer
	defaultHLSMaxInFlightSegs           = 3        // max concurrent steady-state .m4s fetches
	defaultReconnectWait                = 15 * time.Second
	failedHostTTL                       = 5 * time.Minute
	defaultExitFinalizeDeferBytes       = 256 << 20 // 256 MiB: defer oversized .part to startup recovery on normal exit
	defaultExitFinalizeSerializeBytes   = 16 << 20  // 16 MiB: serialize concurrent medium .part conversions on normal exit
	defaultExitGraceTimeout             = time.Second
)

var errSegmentRollover = errors.New("live: segment rollover required")

// RoomState describes the current live status and recording state of a room/creator.
type RoomState struct {
	Site              string                 `json:"site,omitempty"`
	AccountUID        string                 `json:"accountUid,omitempty"`
	UniqueID          string                 `json:"uniqueId,omitempty"`
	UID               int64                  `json:"uid"`
	RoomID            int64                  `json:"roomId"`
	RoomIDStr         string                 `json:"roomIdStr,omitempty"`
	WebRID            string                 `json:"webRid,omitempty"`
	RoomKey           string                 `json:"roomKey,omitempty"`
	LiveState         string                 `json:"liveState,omitempty"`
	ShortID           int64                  `json:"shortId,omitempty"`
	Uname             string                 `json:"uname"`
	Face              string                 `json:"face"`
	Title             string                 `json:"title"`
	Cover             string                 `json:"cover,omitempty"`
	AreaName          string                 `json:"areaName,omitempty"`
	LiveStatus        int                    `json:"liveStatus"` // 0=offline, 1=live, 2=carousel
	LiveSince         int64                  `json:"liveSince,omitempty"`
	Source            string                 `json:"source,omitempty"`
	StatusText        string                 `json:"statusText"` // "未开播", "直播中", "轮播中"
	Quality           int                    `json:"quality,omitempty"`
	QualityName       string                 `json:"qualityName,omitempty"`
	Codec             string                 `json:"codec,omitempty"`
	Transport         string                 `json:"transport,omitempty"`
	DowngradeHint     string                 `json:"downgradeHint,omitempty"`
	AudioOnly         bool                   `json:"audioOnly,omitempty"`
	Recording         bool                   `json:"recording"`
	RecordSession     string                 `json:"recordSession,omitempty"`
	RecordDurationSec float64                `json:"recordDurationSec,omitempty"`
	RecordSpeedBps    int64                  `json:"recordSpeedBps,omitempty"`
	RecordBytes       int64                  `json:"recordBytes,omitempty"`
	RecordSegments    int                    `json:"recordSegments,omitempty"`
	RecordItemDir     string                 `json:"recordItemDir,omitempty"`
	RecordPartPath    string                 `json:"recordPartPath,omitempty"`
	RecordPartIndex   int                    `json:"recordPartIndex,omitempty"`
	RecordPartBytes   int64                  `json:"recordPartBytes,omitempty"`
	RecordPartReady   bool                   `json:"recordPartReady,omitempty"`
	PreviewSupported  bool                   `json:"previewSupported,omitempty"`
	PreviewReason     string                 `json:"previewReason,omitempty"`
	Incidents         []library.LiveIncident `json:"incidents,omitempty"`
	StopReason        string                 `json:"stopReason,omitempty"`
	LastError         string                 `json:"lastError,omitempty"`
	UpdatedAt         string                 `json:"updatedAt"`
}

// Notification represents a transition from offline/carousel (0/2) to live (1).
type Notification struct {
	Site       string `json:"site,omitempty"`
	AccountUID string `json:"accountUid,omitempty"`
	UID        int64  `json:"uid"`
	RoomID     int64  `json:"roomId"`
	RoomIDStr  string `json:"roomIdStr,omitempty"`
	WebRID     string `json:"webRid,omitempty"`
	Uname      string `json:"uname"`
	Title      string `json:"title"`
	StartedAt  string `json:"startedAt"`
}

type recordSession struct {
	siteID                   string
	accountUID               string
	roomIDStr                string
	webRID                   string
	stateKey                 string
	coverURL                 string
	transport                site.MediaTransportSpec
	sessionID                string
	roomID                   int64
	uid                      int64
	uname                    string
	face                     string
	title                    string
	itemDir                  string
	itemMeta                 library.ItemMetadata
	cancel                   context.CancelFunc
	doneCh                   chan struct{}
	startedAt                time.Time
	priorDurationSec         float64
	priorPendingFile         string
	priorPendingDur          float64
	reportAt                 time.Time
	reportBytes              int64
	bytesTotal               int64
	segments                 []string
	stopReason               string
	lastErr                  string
	nextPart                 int
	lastSequence             int64
	hasSequence              bool
	lastSequenceAt           time.Time // wall-clock anchor for HLS lastSequence (seeded on resume; cleared on transport switch)
	segmentDuration          float64
	wroteMedia               bool
	selectionWroteMedia      bool
	quality                  int
	qualityName              string
	codec                    string
	streamTransport          string
	downgradeHint            string
	audioOnly                bool
	activePartPath           string
	activePartIndex          int
	activePartBytes          int64
	activePartDur            float64
	activePartReady          bool
	lastSpeedBps             int64
	previewSupport           bool
	previewReason            string
	incidents                []library.LiveIncident
	slow                     slowDetector
	nominalByteRate          float64
	pendingReconnectAt       time.Time
	pendingReconnectHadMedia bool
	failedHosts              map[string]time.Time
	lastPartSourceURL        string
	lastPartURLCount         int
	lastPartSawSlow          bool
	lastPartDurationSec      float64
	avgExtinfSec             float64
	extinfSamples            int
	// inExternal tracks active external site-client / callback invocations on this
	// session so re-entrant StopForSite never deadlocks waiting on doneCh.
	inExternal atomic.Int32
	// saveMu serializes full manifest (item.json) writes; cpMu independently
	// serializes local SQLite index-only recording checkpoints so slow HDD/USB
	// item.json f.Sync() inside commitSessionMeta never stalls asyncPartWriter.
	// finishDone closes when the parts converting in the background are done.
	saveMu            sync.Mutex
	cpMu              sync.Mutex
	finishDone        chan struct{}
	deferExitFinalize bool
}

func (sess *recordSession) recordedDurationSec(now time.Time) float64 {
	if sess == nil {
		return 0
	}
	elapsed := now.Sub(sess.startedAt).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	return sess.priorDurationSec + elapsed
}

func isValidPositiveFloat(v float64) bool {
	return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0)
}

func seedSessionPriorProgress(sess *recordSession, savedMeta library.ItemMetadata) {
	if sess == nil {
		return
	}
	countedDur := make(map[string]bool)
	if savedMeta.Live != nil {
		for _, seg := range savedMeta.Live.Segments {
			if seg.File != "" && isValidPositiveFloat(seg.DurationSec) && !countedDur[seg.File] {
				sess.priorDurationSec += seg.DurationSec
				countedDur[seg.File] = true
			}
		}
	}
	for _, media := range savedMeta.Media {
		if media.Role == "live_segment" {
			sess.segments = mergeLiveSegmentPath(sess.segments, media.Path)
			sess.bytesTotal += media.Bytes
			if media.Duration > 0 && !countedDur[media.Path] {
				sess.priorDurationSec += float64(media.Duration)
				countedDur[media.Path] = true
			}
		}
	}
	sess.reportBytes = sess.bytesTotal
	if savedMeta.Live != nil && savedMeta.Live.PendingFile != "" && isValidPositiveFloat(savedMeta.Live.PendingDuration) {
		pendingFile := savedMeta.Live.PendingFile
		finalRel := strings.TrimSuffix(pendingFile, ".part")
		if slices.Contains(savedMeta.PendingParts, pendingFile) && !countedDur[finalRel] {
			sess.priorPendingFile = pendingFile
			sess.priorPendingDur = savedMeta.Live.PendingDuration
			sess.priorDurationSec += savedMeta.Live.PendingDuration
		}
	}
}

func (sess *recordSession) enterExternal() func() {
	if sess == nil {
		return func() {}
	}
	sess.inExternal.Add(1)
	return func() {
		sess.inExternal.Add(-1)
	}
}

type cachedStatusEntry struct {
	status    site.LiveUserStatus
	fetchedAt time.Time
}

// Manager coordinates live status polling, transition notifications, and stream recording.
type Manager struct {
	mu           sync.Mutex
	starting     map[string]chan struct{}
	lib          *library.Store
	subs         *subscription.Manager
	client       site.LiveStreamClient
	liveSettings settings.LiveSettings
	onNotify     func(Notification)
	onState      func(RoomState)
	logFunc      func(level, msg string)
	nowFunc      func() time.Time

	states            map[int64]RoomState         // keyed by RoomID (or negative UID if RoomID unknown)
	prevLive          map[int64]int               // UID -> previous LiveStatus
	statusCache       map[int64]cachedStatusEntry // UID -> cached LiveUserStatus (60s TTL)
	sessions          map[sessionKey]*recordSession
	stoppedBroadcasts map[int64]int64 // RoomID -> manually stopped live_time

	siteProviders         map[site.ID]site.LiveProvider
	webRIDSyncFn          WebRIDSyncFunc
	siteBackoffFn         SiteBackoffChecker
	migrationBlocked      bool
	douyinPollMinInterval time.Duration
	// douyinLiveGap is the least time between two Douyin live checks.
	douyinLiveGap time.Duration
	// douyinGapWait replaces the wait between live checks in tests.
	douyinGapWait      func(ctx context.Context, d time.Duration) bool
	flvIdleTimeout     time.Duration
	douyinStates       map[string]RoomState
	douyinStatusCache  map[string]douyinCachedStatusEntry
	douyinRawCovers    map[string]string
	douyinLastAutoPoll map[string]time.Time
	douyinWebRIDHints  map[string]string
	douyinRoomHints    map[string]string
	douyinPrevLive     map[string]string
	douyinStoppedRooms map[string]bool
	xStates            map[string]RoomState

	stopping                   bool
	stopDeadline               time.Time
	finalizeTimeout            time.Duration
	finalizeStallTimeout       time.Duration
	exitGraceTimeout           time.Duration
	exitFinalizeDeferBytes     int64
	exitFinalizeSerializeBytes int64
	finalizeCtx                context.Context
	finalizeCancel             context.CancelFunc
	dirCoords                  map[string]*liveDirCoord
	bgConvertSem               chan struct{}
	failedHosts                map[string]time.Time

	// Optional test hooks for deterministic concurrency regression tests.
	testBeforeStartSave      func(itemDir string)
	testInRecoveryCommit     func(itemDir string)
	testBeforeSessionEndSave func(itemDir string)

	baseCtx    context.Context
	baseCancel context.CancelFunc
	pollCancel context.CancelFunc
	pollWake   chan struct{}
	wg         sync.WaitGroup

	// Configurable intervals and thresholds for deterministic testing
	hlsPollInterval              time.Duration
	checkpointInterval           time.Duration
	stagedCheckpointInterval     time.Duration
	stagedBusyCheckpointInterval time.Duration
	hlsPlaylistTimeout           time.Duration
	hlsProbeTimeout              time.Duration
	hlsSegmentTimeout            time.Duration
	hlsIdleTimeout               time.Duration
	hlsWriteQueueMaxBytes        int64
	flvWriteQueueMaxBytes        int64
	hlsMaxInFlight               int
	diskCheckInterval            time.Duration
	reconnectWait                time.Duration
	noSegmentTimeout             time.Duration
	maxStreamLossDur             time.Duration
	minFreeBytes                 uint64
	freeBytesFunc                func(dir string) (uint64, error)
	volumeProbeFunc              func(dir string) VolumeStorageInfo
	stagingRoot                  string
	stagingSweepAllowed          bool
	stagingSweepExplicit         bool
	stagingMinEnterBytes         uint64
	stagingLowWaterBytes         uint64
	testAfterSweepDiskScan       func()
	hlsSyncFunc                  func(PartTarget) error
	flvSyncFunc                  func(PartTarget) error
	reconnectSleepFunc           func(ctx context.Context, d time.Duration) bool
}

func (m *Manager) requireBiliAuth(endpoint string) error {
	if m.client == nil {
		return &site.Error{
			Site:     site.Bilibili,
			Kind:     site.ErrKindAuthRequired,
			Endpoint: endpoint,
			Message:  "当前处于未登录状态，请先扫码或导入 Cookie 登录哔哩哔哩",
		}
	}
	return m.client.RequireAuth(endpoint)
}

// NewManager creates a live status and recording Manager.
func NewManager(
	lib *library.Store,
	subs *subscription.Manager,
	client site.LiveStreamClient,
	liveSettings settings.LiveSettings,
	onNotify func(Notification),
	onState func(RoomState),
) *Manager {
	if site.IsNilClient(client) {
		client = nil
	}
	baseCtx, baseCancel := context.WithCancel(context.Background())
	finCtx, finCancel := context.WithCancel(context.Background())
	return &Manager{
		starting:                     make(map[string]chan struct{}),
		lib:                          lib,
		subs:                         subs,
		client:                       client,
		liveSettings:                 liveSettings,
		onNotify:                     onNotify,
		onState:                      onState,
		nowFunc:                      time.Now,
		states:                       make(map[int64]RoomState),
		prevLive:                     make(map[int64]int),
		statusCache:                  make(map[int64]cachedStatusEntry),
		sessions:                     make(map[sessionKey]*recordSession),
		stoppedBroadcasts:            make(map[int64]int64),
		siteProviders:                make(map[site.ID]site.LiveProvider),
		douyinPollMinInterval:        defaultDouyinAutoPollInterval,
		douyinLiveGap:                DefaultDouyinLiveGap,
		flvIdleTimeout:               defaultFLVIdleTimeout,
		douyinStates:                 make(map[string]RoomState),
		douyinStatusCache:            make(map[string]douyinCachedStatusEntry),
		douyinRawCovers:              make(map[string]string),
		douyinLastAutoPoll:           make(map[string]time.Time),
		douyinWebRIDHints:            make(map[string]string),
		douyinRoomHints:              make(map[string]string),
		douyinPrevLive:               make(map[string]string),
		douyinStoppedRooms:           make(map[string]bool),
		xStates:                      make(map[string]RoomState),
		finalizeTimeout:              30 * time.Second,
		finalizeStallTimeout:         defaultFinalizeStallTimeout,
		exitFinalizeDeferBytes:       defaultExitFinalizeDeferBytes,
		exitFinalizeSerializeBytes:   defaultExitFinalizeSerializeBytes,
		finalizeCtx:                  finCtx,
		finalizeCancel:               finCancel,
		dirCoords:                    make(map[string]*liveDirCoord),
		bgConvertSem:                 make(chan struct{}, 1),
		failedHosts:                  make(map[string]time.Time),
		baseCtx:                      baseCtx,
		baseCancel:                   baseCancel,
		pollWake:                     make(chan struct{}, 1),
		hlsPollInterval:              0, // 0 uses min(EXT-X-TARGETDURATION, avg EXTINF)/2 clamped to [500ms, 2s]
		checkpointInterval:           defaultCheckpointInterval,
		stagedCheckpointInterval:     defaultStagedCheckpointInterval,
		stagedBusyCheckpointInterval: defaultStagedBusyCheckpointInterval,
		hlsPlaylistTimeout:           defaultHLSPlaylistTimeout,
		hlsProbeTimeout:              defaultHLSProbeTimeout,
		hlsSegmentTimeout:            defaultHLSSegmentTimeout,
		hlsIdleTimeout:               defaultHLSIdleTimeout,
		hlsWriteQueueMaxBytes:        defaultHLSWriteQueueMaxBytes,
		flvWriteQueueMaxBytes:        defaultFLVWriteQueueMaxBytes,
		hlsMaxInFlight:               defaultHLSMaxInFlightSegs,
		diskCheckInterval:            defaultDiskCheckInterval,
		reconnectWait:                defaultReconnectWait,
		noSegmentTimeout:             10 * time.Second,
		maxStreamLossDur:             5 * time.Minute,
		minFreeBytes:                 defaultMinFreeBytes,
		freeBytesFunc:                getFreeDiskBytes,
		volumeProbeFunc:              probeVolumeStorage,
		stagingMinEnterBytes:         defaultStagingMinEnterBytes,
		stagingLowWaterBytes:         defaultStagingLowWaterBytes,
	}
}

func (m *Manager) baseCtxLocked() context.Context {
	if m.baseCtx == nil {
		m.baseCtx, m.baseCancel = context.WithCancel(context.Background())
	}
	return m.baseCtx
}

func (m *Manager) finalizeCtxLocked() context.Context {
	if m.finalizeCtx == nil {
		m.finalizeCtx, m.finalizeCancel = context.WithCancel(context.Background())
	}
	return m.finalizeCtx
}

func (m *Manager) withManagerContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.Lock()
	base := m.baseCtxLocked()
	m.mu.Unlock()
	opCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(base, cancel)
	return opCtx, func() {
		stop()
		cancel()
	}
}

func errLiveMigrationBlocked(siteID site.ID) error {
	return &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "正在迁移缓存位置，请等待迁移完成后再开始录制"}
}

func (m *Manager) isMigrationBlocked() bool {
	m.mu.Lock()
	blocked := m.migrationBlocked
	m.mu.Unlock()
	return blocked
}

// HasActiveRecordings reports whether any live recording session is currently
// running, starting, or finalizing/recovering.
func (m *Manager) HasActiveRecordings() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	busy := len(m.sessions) > 0 || len(m.starting) > 0 || m.hasBusyDirCoordLocked()
	m.mu.Unlock()
	return busy
}

// HasActiveRecordingsForSite reports whether a live recording session of
// siteID is running, starting, or finalizing/recovering. Busy directory
// coordinators keep the site of their last session, so post-session MP4
// conversion stays attributed; only coordinators never bound to a session
// (startup orphan recovery) count as busy for every site.
func (m *Manager) HasActiveRecordingsForSite(siteID site.ID) bool {
	if m == nil {
		return false
	}
	want := site.ID(strings.ToLower(strings.TrimSpace(string(siteID))))
	if want == "" {
		return m.HasActiveRecordings()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for key := range m.sessions {
		if key.site == want {
			return true
		}
	}
	prefix := string(want) + ":"
	for key := range m.starting {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	for _, coord := range m.dirCoords {
		if coord == nil || coord.isIdleLocked() {
			continue
		}
		if sess := coord.activeSession; sess != nil {
			if sess.key().site == want {
				return true
			}
			continue
		}
		if coord.siteID != "" {
			// Post-session conversion / staging of a known site.
			if coord.siteID == want {
				return true
			}
			continue
		}
		return true
	}
	return false
}

// AcquireIdleBarrier atomically verifies that no live recording is active,
// starting, or recovering, then blocks new recording starts and recovery until
// the returned release function is invoked. Read queries and shutdown remain
// non-blocking.
func (m *Manager) AcquireIdleBarrier() (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.migrationBlocked {
		return nil, &site.Error{Kind: site.ErrKindConflict, Message: "缓存位置迁移正在进行中"}
	}
	if len(m.sessions) > 0 || len(m.starting) > 0 || m.hasBusyDirCoordLocked() {
		return nil, &site.Error{Kind: site.ErrKindBadRequest, Message: "有直播正在录制，请先停止录制后再迁移缓存目录"}
	}
	m.migrationBlocked = true
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			m.migrationBlocked = false
			m.mu.Unlock()
		})
	}, nil
}

// acquireStartSlot serializes concurrent start attempts for the same key without
// holding a global mutex across blocking network or storage I/O.
func (m *Manager) acquireStartSlot(ctx context.Context, siteID site.ID, key string) (func(), error) {
	for {
		m.mu.Lock()
		if m.stopping {
			m.mu.Unlock()
			return nil, &site.Error{Site: siteID, Kind: site.ErrKindUnavailable, Message: "应用正在退出，不能开始新的录制"}
		}
		if m.migrationBlocked {
			m.mu.Unlock()
			return nil, errLiveMigrationBlocked(siteID)
		}
		if m.starting == nil {
			m.starting = make(map[string]chan struct{})
		}
		waitCh, busy := m.starting[key]
		if !busy {
			ch := make(chan struct{})
			m.starting[key] = ch
			m.mu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					m.mu.Lock()
					if m.starting[key] == ch {
						delete(m.starting, key)
					}
					close(ch)
					m.mu.Unlock()
				})
			}, nil
		}
		baseDone := m.baseCtxLocked().Done()
		m.mu.Unlock()

		select {
		case <-waitCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-baseDone:
			return nil, &site.Error{Site: siteID, Kind: site.ErrKindUnavailable, Message: "应用正在退出，不能开始新的录制"}
		}
	}
}

// Start launches asynchronous recovery of registered recording parts and starts
// background status polling without blocking app startup on large conversions.
func (m *Manager) Start(parentCtx context.Context) {
	m.mu.Lock()
	if m.pollCancel != nil {
		m.mu.Unlock()
		return
	}
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	m.stopping = false
	m.stopDeadline = time.Time{}
	if m.baseCancel != nil {
		m.baseCancel()
	}
	if m.finalizeCancel != nil {
		m.finalizeCancel()
	}
	m.baseCtx, m.baseCancel = context.WithCancel(parentCtx)
	// Finalize/recovery work derives from Background (never parentCtx), because
	// Backend.Close cancels parentCtx before calling live.Stop() with its 30s hook.
	finCtx, finCancel := context.WithCancel(context.Background())
	m.finalizeCtx, m.finalizeCancel = finCtx, finCancel
	ctx, cancel := context.WithCancel(m.baseCtx)
	m.pollCancel = cancel
	m.wg.Add(2)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		m.recoverOrphanParts(finCtx)
		m.sweepOrphanStaging(finCtx)
	}()
	go m.pollLoop(ctx)
}

// Stop cancels polling and recordings, allowing a bounded finalization window.
func (m *Manager) Stop() {
	m.mu.Lock()
	m.stopping = true
	timeout := m.finalizeTimeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	m.stopDeadline = time.Now().Add(timeout)
	pollCancel := m.pollCancel
	m.pollCancel = nil
	baseCancel := m.baseCancel
	finCancel := m.finalizeCancel
	graceDur := m.exitGraceTimeoutLocked()
	m.mu.Unlock()

	if pollCancel != nil {
		pollCancel()
	}
	if baseCancel != nil {
		baseCancel()
	}
	m.CancelRecordings("app_closed")

	// Cancel in-flight background conversions and recovery before Stop returns so
	// goroutines can clean up temporary files and exit cleanly before DB close.
	finCut := timeout
	if finCut >= 2*time.Second {
		finCut -= 500 * time.Millisecond
	}
	var stopFinTimer *time.Timer
	if finCancel != nil {
		stopFinTimer = time.AfterFunc(finCut, finCancel)
	}

	done := make(chan struct{})
	go func() { m.wg.Wait(); close(done) }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		if finCancel != nil {
			finCancel()
		}
		grace := time.NewTimer(graceDur)
		select {
		case <-done:
		case <-grace.C:
		}
		grace.Stop()
	}
	if stopFinTimer != nil {
		stopFinTimer.Stop()
	}
	if finCancel != nil {
		finCancel()
	}
}

// StopRecordingsForExit stops all active Bilibili and Douyin recording sessions
// concurrently for application exit, marking stopReason="app_closed" without
// suppressing future auto-restart, finalizing small parts synchronously,
// serializing medium parts, and deferring oversized parts to next-startup recovery.
func (m *Manager) StopRecordingsForExit(timeout time.Duration) error {
	return m.stopRecordingsForExit(timeout, false)
}

// StopRecordingsForRestart performs a fast restart handoff for application updates
// (QuitForUpdate / dev-install): it stops network ingest and any in-flight background
// defragmentation immediately, flushes and fsyncs active .part files, persists
// PendingParts + checkpoint + LastSequence + stopReason="app_closed", and defers
// MP4 Defragment to post-restart background recovery without recording convert_failed.
func (m *Manager) StopRecordingsForRestart(timeout time.Duration) error {
	return m.stopRecordingsForExit(timeout, true)
}

func (m *Manager) stopRecordingsForExit(timeout time.Duration, deferFinalize bool) error {
	m.mu.Lock()
	m.stopping = true
	if timeout <= 0 {
		timeout = m.finalizeTimeout
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	finCut := timeout
	if finCut >= 2*time.Second {
		finCut -= 500 * time.Millisecond
	}
	deadline := time.Now().Add(finCut)
	if m.stopDeadline.IsZero() || deadline.Before(m.stopDeadline) {
		m.stopDeadline = deadline
	}
	pollCancel := m.pollCancel
	m.pollCancel = nil
	baseCancel := m.baseCancel
	_ = m.finalizeCtxLocked()
	finCancel := m.finalizeCancel
	graceDur := m.exitGraceTimeoutLocked()

	active := make([]*recordSession, 0, len(m.sessions))
	for _, sess := range m.sessions {
		if sess == nil {
			continue
		}
		if sess.stopReason == "" {
			sess.stopReason = "app_closed"
		}
		if deferFinalize {
			sess.deferExitFinalize = true
		}
		active = append(active, sess)
	}
	m.mu.Unlock()

	if pollCancel != nil {
		pollCancel()
	}
	if baseCancel != nil {
		baseCancel()
	}
	if deferFinalize && finCancel != nil {
		// Cancel in-flight background conversions and startup recovery immediately
		// so restart handoff never blocks up to 30s on multi-GB defrags. Both
		// finishPartWithGate and recoverSingleLiveItem preserve .part intact
		// without convert_failed whenever m.stopping is true.
		finCancel()
	}
	for _, sess := range active {
		if sess.cancel != nil {
			sess.cancel()
		}
	}
	if len(active) == 0 {
		return nil
	}

	var finCutFired atomic.Bool
	var stopFinTimer *time.Timer
	if !deferFinalize && finCancel != nil {
		stopFinTimer = time.AfterFunc(finCut, func() {
			finCutFired.Store(true)
			finCancel()
		})
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	timedOut := false
	for _, sess := range active {
		if timedOut {
			break
		}
		select {
		case <-sess.doneCh:
		case <-timer.C:
			timedOut = true
		}
	}
	if stopFinTimer != nil {
		stopFinTimer.Stop()
	}
	if timedOut {
		if finCancel != nil {
			finCutFired.Store(true)
			finCancel()
		}
		// Allow interrupted sessions a bounded grace window to flush the final
		// manifest (PendingParts + stopReason="app_closed") to item.json cleanly
		// without recording a false convert_failed incident.
		grace := time.NewTimer(graceDur)
		for _, sess := range active {
			select {
			case <-sess.doneCh:
			case <-grace.C:
				grace.Stop()
				return &site.Error{Kind: site.ErrKindStorage, Message: "录制收尾已到应用退出时间上限，临时片段会在下次启动时恢复"}
			}
		}
		grace.Stop()
	}
	if timedOut || finCutFired.Load() {
		return &site.Error{Kind: site.ErrKindStorage, Message: "录制收尾已到应用退出时间上限，临时片段会在下次启动时恢复"}
	}
	return nil
}

func (m *Manager) exitGraceTimeoutLocked() time.Duration {
	if m.exitGraceTimeout > 0 {
		return m.exitGraceTimeout
	}
	return defaultExitGraceTimeout
}

// UpdateSettings updates live polling and recording settings.
func (m *Manager) UpdateSettings(s settings.LiveSettings) {
	m.mu.Lock()
	m.liveSettings = s
	m.mu.Unlock()
	select {
	case m.pollWake <- struct{}{}:
	default:
	}
}

func (m *Manager) pollLoop(ctx context.Context) {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		cfg := m.liveSettings
		m.mu.Unlock()

		var subs []subscription.Subscription
		hasBiliAuto := false
		hasDouyinAuto := false
		var biliUIDs []int64
		seenBili := make(map[int64]bool)
		if m.subs != nil {
			if list, err := m.subs.List(); err == nil {
				subs = list
				for _, sub := range subs {
					auto := sub.Rules.AutoRecord || sub.LiveAutoRecord
					includeBili := cfg.PollEnabled || auto
					for _, acc := range sub.Accounts {
						switch site.ID(strings.ToLower(strings.TrimSpace(acc.Site))) {
						case site.Douyin:
							if auto {
								hasDouyinAuto = true
							}
						case site.Weibo, site.X:
							// Weibo and X live polling & recording are unsupported; never issue requests.
							continue
						case "", site.Bilibili:
							if auto {
								hasBiliAuto = true
							}
							if includeBili {
								if uid, err := strconv.ParseInt(acc.UID, 10, 64); err == nil && uid > 0 && !seenBili[uid] {
									seenBili[uid] = true
									biliUIDs = append(biliUIDs, uid)
								}
							}
						default:
							continue
						}
					}
					if sub.Mid > 0 && (sub.Site == "" || strings.EqualFold(strings.TrimSpace(sub.Site), string(site.Bilibili))) {
						if auto {
							hasBiliAuto = true
						}
						if includeBili && !seenBili[sub.Mid] {
							seenBili[sub.Mid] = true
							biliUIDs = append(biliUIDs, sub.Mid)
						}
					}
				}
			}
		}
		if !cfg.PollEnabled && !hasBiliAuto && !hasDouyinAuto {
			timer := time.NewTimer(time.Minute)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-m.pollWake:
				timer.Stop()
				continue
			case <-timer.C:
				continue
			}
		}

		// Rounds start an interval apart: the Douyin checks spaced through
		// the round do not push the next one back.
		roundStart := time.Now()
		sec := cfg.PollIntervalSeconds
		if sec < 60 {
			sec = 60
		}
		// Honor statusCacheTTL when pollLoop overlaps with a recent subscription-round
		// or manual refresh, while leaving a 5s margin below the poll interval so
		// scheduled 60s ticks never accidentally hit their own previous cache entry.
		pollCacheTTL := min(statusCacheTTL, max(time.Duration(sec)*time.Second-5*time.Second, 5*time.Second))
		if (cfg.PollEnabled || hasBiliAuto) && m.client != nil && m.client.HasAuth() && len(biliUIDs) > 0 {
			if !m.isSiteInBackoff(site.Bilibili) {
				_, _ = m.refreshAccountsWithTTL(site.WithAutomaticRequests(ctx, "live"), biliUIDs, true, false, true, pollCacheTTL)
			}
		}

		if hasDouyinAuto && m.subs != nil && m.hasSiteAuth(site.Douyin) {
			if !m.isSiteInBackoff(site.Douyin) {
				_, _ = m.pollDouyinAutoRecord(site.WithAutomaticRequests(ctx, "live"))
			}
		}

		timer := time.NewTimer(max(time.Duration(sec)*time.Second-time.Since(roundStart), time.Second))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-m.pollWake:
			timer.Stop()
		case <-timer.C:
		}
	}
}

// ListRooms returns all tracked live rooms ordered by LiveStatus (live first) and RoomID.
func (m *Manager) ListRooms() []RoomState {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := make([]RoomState, 0, len(m.states)+len(m.douyinStates)+len(m.xStates)+len(m.sessions))
	seenBiliRooms := make(map[int64]bool, len(m.states)+len(m.sessions))
	for mapKey, st := range m.states {
		if st.RoomID <= 0 && mapKey > 0 && m.bilibiliSessionLocked(mapKey) != nil {
			st.RoomID = mapKey
		}
		m.normalizeBilibiliRoomStateLocked(&st)
		if sess := m.bilibiliSessionLocked(st.RoomID); sess != nil {
			m.hydrateBilibiliStateFromSessionLocked(&st, sess)
			seenBiliRooms[st.RoomID] = true
		} else {
			st.Recording = false
			hydrateSessionPreviewFieldsLocked(&st, nil)
		}
		if st.QualityName == "" && st.Quality > 0 {
			st.QualityName = site.BilibiliLiveQualityFallbackName(st.Quality)
		}
		out = append(out, st)
	}
	seenDouyinRooms := make(map[string]bool, len(m.douyinStates)+len(m.sessions))
	for _, st := range m.douyinStates {
		hydrated := m.hydrateDouyinStateLocked(st)
		if hydrated.RoomIDStr != "" && m.douyinSessionLocked(hydrated.RoomIDStr) != nil {
			seenDouyinRooms[hydrated.RoomIDStr] = true
		}
		out = append(out, hydrated)
	}
	seenX := make(map[string]bool, len(m.xStates)+len(m.sessions))
	for key, st := range m.xStates {
		for sessionKey, sess := range m.sessions {
			if sessionKey.site == site.X && sess != nil && sess.stateKey == key {
				hydrateSessionPreviewFieldsLocked(&st, sess)
				seenX[key] = true
				break
			}
		}
		out = append(out, st)
	}
	for key, sess := range m.sessions {
		if sess == nil {
			continue
		}
		switch key.site {
		case site.Bilibili:
			if seenBiliRooms[sess.roomID] {
				continue
			}
			var st RoomState
			m.hydrateBilibiliStateFromSessionLocked(&st, sess)
			if st.QualityName == "" && st.Quality > 0 {
				st.QualityName = site.BilibiliLiveQualityFallbackName(st.Quality)
			}
			out = append(out, st)
		case site.Douyin:
			if seenDouyinRooms[key.roomKey] {
				continue
			}
			var st RoomState
			m.populateDouyinStateIdentityLocked(&st, sess)
			out = append(out, m.hydrateDouyinStateLocked(st))
		case site.X:
			if seenX[sess.stateKey] {
				continue
			}
			if st, ok := m.xStates[sess.stateKey]; ok {
				hydrateSessionPreviewFieldsLocked(&st, sess)
				out = append(out, st)
			}
		}
	}

	sort.SliceStable(out, func(i, j int) bool {
		pi := statusPriority(out[i].LiveStatus)
		pj := statusPriority(out[j].LiveStatus)
		if pi != pj {
			return pi > pj
		}
		if out[i].Site != out[j].Site {
			return out[i].Site < out[j].Site
		}
		if out[i].RoomID != out[j].RoomID {
			return out[i].RoomID < out[j].RoomID
		}
		return out[i].RoomIDStr < out[j].RoomIDStr
	})
	return out
}

func (m *Manager) checkStartDiskSpace(cacheRoot string, siteID site.ID) error {
	m.mu.Lock()
	freeFn := m.freeBytesFunc
	minFree := m.minFreeBytes
	m.mu.Unlock()
	if freeFn == nil || minFree == 0 {
		return nil
	}
	freeBytes, fErr := freeFn(cacheRoot)
	if fErr != nil {
		return fErr
	}
	reserved := m.stagedBytesForDir(cacheRoot)
	var effectiveFree uint64
	if freeBytes > reserved {
		effectiveFree = freeBytes - reserved
	}
	if effectiveFree < minFree {
		return &site.Error{Site: siteID, Kind: site.ErrKindStorage, Message: "磁盘可用空间不足 1 GiB，无法开始录制"}
	}
	return nil
}

func (m *Manager) addSessionBytes(sess *recordSession, delta int64) {
	m.mu.Lock()
	sess.bytesTotal += delta
	now := m.nowLocked()
	elapsed := now.Sub(sess.reportAt)
	if elapsed < time.Second {
		m.mu.Unlock()
		return
	}
	speedBps := int64(float64(sess.bytesTotal-sess.reportBytes) / elapsed.Seconds())
	sess.lastSpeedBps = speedBps
	var st RoomState
	var updated bool
	switch sess.siteID {
	case string(site.Douyin):
		st = m.douyinStates[sess.stateKey]
		m.populateDouyinStateIdentityLocked(&st, sess)
		st.RecordBytes = sess.bytesTotal
		st.RecordDurationSec = sess.recordedDurationSec(now)
		st.RecordSpeedBps = speedBps
		st.RecordSegments = len(sess.segments)
		st.Recording = true
		hydrateSessionPreviewFieldsLocked(&st, sess)
		m.douyinStates[sess.stateKey] = st
		updated = true
	case "", string(site.Bilibili):
		st = m.states[sess.roomID]
		m.populateBilibiliStateIdentityLocked(&st, sess)
		st.RecordBytes = sess.bytesTotal
		st.RecordDurationSec = sess.recordedDurationSec(now)
		st.RecordSpeedBps = speedBps
		st.RecordSegments = len(sess.segments)
		st.Recording = true
		hydrateSessionPreviewFieldsLocked(&st, sess)
		m.states[sess.roomID] = st
		updated = true
	}
	sess.reportAt = now
	sess.reportBytes = sess.bytesTotal
	m.mu.Unlock()
	if updated && m.onState != nil {
		leave := sess.enterExternal()
		m.onState(st)
		leave()
	}
}

// LiveStatusText returns the Chinese label for a Bilibili live_status code.
func LiveStatusText(status int) string {
	switch status {
	case 1:
		return "直播中"
	case 2:
		return "轮播中"
	default:
		return "未开播"
	}
}

func statusPriority(status int) int {
	switch status {
	case 1:
		return 3
	case 2:
		return 2
	default:
		return 1
	}
}

func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func isAutoStartBatchStopError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch liveStopReason(err) {
	case site.ErrKindAuthRequired, site.ErrKindRiskControl, site.ErrKindRateLimited,
		site.ErrKindQuota, site.ErrKindBackoff, site.ErrKindStorage:
		return true
	}
	return false
}

// CancelRecordings only signals sessions, so it is safe from inside a site
// request made by a recording goroutine. Existing stop reasons are preserved.
func (m *Manager) CancelRecordings(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, session := range m.sessions {
		if session == nil {
			continue
		}
		if session.stopReason == "" {
			session.stopReason = reason
		}
		if session.cancel != nil {
			session.cancel()
		}
	}
}

// CancelRecordingsForSite signals active recordings belonging to siteID without waiting.
func (m *Manager) CancelRecordingsForSite(siteID site.ID, reason string) {
	if reason == "" {
		reason = "auth_required"
	}
	if siteID != site.Bilibili && siteID != site.Douyin {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for key, session := range m.sessions {
		if key.site != siteID || session == nil {
			continue
		}
		if session.stopReason == "" {
			session.stopReason = reason
		}
		if session.cancel != nil {
			session.cancel()
		}
	}
}

// StopForSite cancels active recordings belonging to siteID without affecting other sites,
// waiting for sessions that are not currently inside an external site-client/callback
// call so re-entrant invocations from recording goroutines never self-deadlock.
func (m *Manager) StopForSite(siteID site.ID, reason string) {
	if reason == "" {
		reason = "auth_required"
	}
	if siteID != site.Bilibili && siteID != site.Douyin {
		return
	}
	var waitChs []chan struct{}
	m.mu.Lock()
	for key, session := range m.sessions {
		if key.site != siteID || session == nil {
			continue
		}
		if session.stopReason == "" {
			session.stopReason = reason
		}
		if session.cancel != nil {
			session.cancel()
		}
		if session.inExternal.Load() == 0 {
			waitChs = append(waitChs, session.doneCh)
		}
	}
	timeout := m.finalizeTimeout
	m.mu.Unlock()

	if len(waitChs) == 0 {
		return
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for _, ch := range waitChs {
		select {
		case <-ch:
		case <-deadline.C:
			return
		}
	}
}
