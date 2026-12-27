package download

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
)

// DefaultRangeChunkSize is the 8 MiB closed-interval segment size required by data-and-cache.md §2.4.
const DefaultRangeChunkSize int64 = 8 * 1024 * 1024

// MaxImageFileBytes is the 128 MiB per-image limit required by data-and-cache.md §2.4.
const MaxImageFileBytes int64 = site.DefaultMaxImageBytes

// TaskFileProgress tracks per-file download state within a Task.
type TaskFileProgress struct {
	Owned           bool   `json:"owned,omitempty"`
	Role            string `json:"role"`   // "cover", "image", "image_nowm", "motion", "edit_image", "video_stream", "audio_stream", "video", "audio", "danmaku", "subtitle"
	Path            string `json:"path"`   // relative path within item folder
	Status          string `json:"status"` // "waiting", "downloading", "verifying", "completed", "failed", "skipped"
	DownloadedBytes int64  `json:"downloadedBytes"`
	TotalBytes      int64  `json:"totalBytes"`
	SpeedBps        int64  `json:"speedBps"`
	SHA256          string `json:"sha256,omitempty"`
	ItemDir         string `json:"itemDir,omitempty"`
	Error           string `json:"error,omitempty"`
}

// TaskAttempt records a desensitized failed segment attempt (host only, no query string or full URL, max 200 per task).
type TaskAttempt struct {
	Time       string `json:"time"`
	File       string `json:"file"`
	Offset     int64  `json:"offset"`
	Host       string `json:"host"`
	Attempt    int    `json:"attempt"`
	ErrorKind  string `json:"errorKind"`
	HTTPStatus int    `json:"httpStatus"`
}

// TaskDetail combines a Task with its file list and attempt history (TaskDetail(id)).
type TaskDetail struct {
	Task     Task               `json:"task"`
	Files    []TaskFileProgress `json:"files"`
	Attempts []TaskAttempt      `json:"attempts"`
}

// Task represents a persistent download/cache task stored in SQLite.
type Task struct {
	allowAudioTail    bool
	quotaDeferred     bool   // claimed from a queued task that already exhausted its budget once
	TaskID            string `json:"taskId"`
	Site              string `json:"site"`
	Kind              string `json:"kind"`             // "video", "dynamic", "supplement", "upgrade"
	Source            string `json:"source,omitempty"` // "manual" or "auto"
	TargetID          string `json:"targetId"`
	CID               int64  `json:"cid,omitempty"`
	Page              int    `json:"page,omitempty"`
	Title             string `json:"title"`
	PartTitle         string `json:"partTitle,omitempty"`
	Mid               int64  `json:"mid,omitempty"`
	AuthorUID         string `json:"authorUid,omitempty"`
	AuthorName        string `json:"authorName,omitempty"`
	AuthorFace        string `json:"authorFace,omitempty"`
	CoverURL          string `json:"coverUrl,omitempty"`
	CacheLinkedVideos bool   `json:"cacheLinkedVideos,omitempty"`
	LinkedVideo       bool   `json:"-"` // a video cached as part of a dynamic
	ViaName           string `json:"-"` // forwarder name for a video cached from a forward (DEC-056)
	ViaDynamicID      string `json:"-"` // forwarding dynamic for such a video
	// Via is the creator a Douyin work is cached for when they are not its
	// author (a co-creation found in their works list): the item goes to
	// their folder with this via. Kept in via_json so a resumed task still
	// writes it.
	Via                *library.ItemVia   `json:"via,omitempty"`
	ConflictResolution string             `json:"-"` // explicit "keep_both" or "use_remote" during conflict resolution
	ForceOverwrite     bool               `json:"-"` // explicit manual-only force redownload & atomic overwrite (DEC-079)
	ProgressOwner      *Task              `json:"-"`
	ProgressPrefix     string             `json:"-"`
	Status             string             `json:"status"` // "queued", "running", "paused", "completed", "failed", "canceled", "partial"
	PauseReason        string             `json:"pauseReason,omitempty"`
	ErrorKind          string             `json:"errorKind,omitempty"`
	ErrorMessage       string             `json:"errorMessage,omitempty"`
	LastError          string             `json:"lastError,omitempty"`
	QualityHint        string             `json:"qualityHint,omitempty"`
	BytesDownloaded    int64              `json:"bytesDownloaded"`
	TotalBytes         int64              `json:"totalBytes"`
	Progress           float64            `json:"progress"`
	SpeedBps           int64              `json:"speedBps,omitempty"`
	PhaseHint          string             `json:"phaseHint,omitempty"`
	ItemKey            string             `json:"itemKey,omitempty"`
	ItemDir            string             `json:"itemDir,omitempty"`
	Files              []TaskFileProgress `json:"files,omitempty"`
	Attempts           []TaskAttempt      `json:"attempts,omitempty"`
	CreatedAt          string             `json:"createdAt"`
	UpdatedAt          string             `json:"updatedAt"`
}

// VideoEnqueueRequest specifies a video (and optional page subset) to cache.
type VideoEnqueueRequest struct {
	BVID   string            `json:"bvid"`
	Pages  []int             `json:"pages,omitempty"` // 1-based page numbers; empty means all pages
	Source string            `json:"source,omitempty"`
	Detail *site.VideoDetail `json:"-"`
	// ForMid is the creator the video is cached for (the subscription, user
	// page or cache queue). When that creator is a collaboration member but
	// not the uploader, a new item is stored under their folder (DEC-056).
	ForMid int64 `json:"forMid,omitempty"`
}

// DynamicEnqueueRequest specifies a dynamic post to cache.
type DynamicEnqueueRequest struct {
	DynamicID         string            `json:"dynamicId"`
	CacheLinkedVideos bool              `json:"cacheLinkedVideos"`
	Source            string            `json:"source,omitempty"`
	Item              *site.DynamicItem `json:"-"`
}

type keyedLock struct {
	ch   chan struct{}
	refs int
}

const (
	taskMetadataCacheTTL = 5 * time.Minute
	taskMetadataCacheMax = 128
	biliPlayPlanCacheTTL = 3 * time.Minute
	biliPlayPlanCacheMax = 64
)

type cachedBiliVideoDetail struct {
	detail   site.VideoDetail
	storedAt time.Time
}

type cachedBiliDynamicItem struct {
	item     site.DynamicItem
	storedAt time.Time
}

type biliPlayPlanKey struct {
	bvid    string
	cid     int64
	optsSig string
}

func biliPlaySelectionSignature(opts site.PlaySelectionOptions) string {
	targetQn := opts.TargetQn
	if targetQn <= 0 {
		targetQn = 127
	}
	var b strings.Builder
	b.WriteString("qn=")
	b.WriteString(strconv.Itoa(targetQn))
	b.WriteString("|pref=")
	b.WriteString(strings.ToLower(strings.TrimSpace(opts.PreferredCodec)))
	b.WriteString("|ord=")
	for i, c := range opts.CodecOrder {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strings.ToLower(strings.TrimSpace(c)))
	}
	b.WriteString("|ll=")
	if opts.PreferLosslessAudio {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	b.WriteString("|db=")
	if opts.PreferDolbyAudio {
		b.WriteByte('1')
	} else {
		b.WriteByte('0')
	}
	if opts.PreserveVideoCeiling != nil {
		b.WriteString("|ceil=")
		b.WriteString(strconv.Itoa(opts.PreserveVideoCeiling.Quality))
		b.WriteByte('x')
		b.WriteString(strconv.Itoa(opts.PreserveVideoCeiling.Width))
		b.WriteByte('x')
		b.WriteString(strconv.Itoa(opts.PreserveVideoCeiling.Height))
	}
	return b.String()
}

type cachedBiliPlayPlan struct {
	plan     site.PlayPlan
	storedAt time.Time
}

type prunedTaskCleanup struct {
	before Task
	kept   []TaskFileProgress
}

// Manager coordinates queued and active download tasks with concurrency limits and circuit breaking.
type Manager struct {
	textCheck          func(string) (bool, error)
	mu                 sync.Mutex
	itemLockMu         sync.Mutex
	itemLocks          map[string]*keyedLock
	db                 *sql.DB
	lib                *library.Store
	client             site.VideoDownloadClient
	dlSettings         settings.DownloadSettings
	onTaskUpdate       func(Task)
	onTaskBatchUpdate  func(action string, tasks []Task)
	onConflict         func(ConflictNotice)
	onQuarantineNotice func(QuarantineNotice)
	logFn              func(level, msg string)
	nowFn              func() time.Time
	notifyMu           sync.Mutex
	lastNotify         map[string]taskNotification
	taskFaults         sync.Map
	taskLive           sync.Map

	chunkSize            int64
	backoffScale         time.Duration
	mediaWrap            func(http.RoundTripper) http.RoundTripper
	cdnFallbackProviders []site.PublicImageCDNProvider
	transports           map[mediaTransportKey]*http.Transport
	hostCooldowns        *site.HostCooldown

	planners            map[site.ID]WorkPlanner
	initialPlans        map[string]WorkDownloadPlan
	supplementDetails   map[string]site.VideoDetail
	taskVideoDetails    map[string]cachedBiliVideoDetail
	taskDynamicItems    map[string]cachedBiliDynamicItem
	biliPlayPlans       map[biliPlayPlanKey]cachedBiliPlayPlan
	conflictResolutions map[string]string
	conflictPages       map[string][]int
	forceOverwrites     map[string]bool
	taskWaitMu          sync.Mutex
	taskWaitCh          chan struct{}
	taskOutcomes        map[string]error

	ctx                      context.Context
	cancel                   context.CancelFunc
	wakeCh                   chan struct{}
	activeRun                map[string]context.CancelFunc
	activeSite               map[string]string
	pendingPrunedCleanups    map[string][]prunedTaskCleanup
	testBeforeWorkerTeardown func(taskID string)
	siteBackoffFn            func(siteID site.ID) (bool, time.Time)
	slots                    *sharedSlots
	dispatchYieldFn          func(t Task) (bool, time.Duration)
	autoReqSource            string
	onManualProbeResult      func(siteID site.ID, err error)
	manualProbeTasks         map[string]bool
	audioTailRetries         map[string]bool
	activeProbeSite          map[site.ID]string
	queueOrder               []string
	activeStageMu            sync.Mutex
	activeStageDirs          map[string]int
	migrationBlocked         bool
	wg                       sync.WaitGroup
}

var errCacheMigrationBlocked = &site.Error{
	Kind:    site.ErrKindBadRequest,
	Message: "正在迁移缓存位置，请等待迁移完成后再开始缓存",
}

func (m *Manager) isMigrationBlocked() bool {
	m.mu.Lock()
	blocked := m.migrationBlocked
	m.mu.Unlock()
	return blocked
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

// NewManager creates and initializes a download Manager backed by db.
func NewManager(
	db *sql.DB,
	lib *library.Store,
	client site.VideoDownloadClient,
	dlSettings settings.DownloadSettings,
	onUpdate func(Task),
) (*Manager, error) {
	if site.IsNilClient(client) {
		client = nil
	}
	if dlSettings.MaxConcurrentTasks < 1 {
		dlSettings.MaxConcurrentTasks = 2
	}
	m := &Manager{
		itemLocks:             make(map[string]*keyedLock),
		db:                    db,
		lib:                   lib,
		client:                client,
		dlSettings:            dlSettings,
		onTaskUpdate:          onUpdate,
		lastNotify:            make(map[string]taskNotification),
		chunkSize:             DefaultRangeChunkSize,
		backoffScale:          time.Second,
		transports:            make(map[mediaTransportKey]*http.Transport),
		planners:              make(map[site.ID]WorkPlanner),
		initialPlans:          make(map[string]WorkDownloadPlan),
		taskVideoDetails:      make(map[string]cachedBiliVideoDetail),
		taskDynamicItems:      make(map[string]cachedBiliDynamicItem),
		biliPlayPlans:         make(map[biliPlayPlanKey]cachedBiliPlayPlan),
		conflictResolutions:   make(map[string]string),
		conflictPages:         make(map[string][]int),
		forceOverwrites:       make(map[string]bool),
		taskWaitCh:            make(chan struct{}),
		taskOutcomes:          make(map[string]error),
		wakeCh:                make(chan struct{}, 1),
		activeRun:             make(map[string]context.CancelFunc),
		activeSite:            make(map[string]string),
		pendingPrunedCleanups: make(map[string][]prunedTaskCleanup),
		manualProbeTasks:      make(map[string]bool),
		activeProbeSite:       make(map[site.ID]string),
		activeStageDirs:       make(map[string]int),
	}
	m.hostCooldowns = site.NewHostCooldown(site.HostCooldownOptions{
		MaxEntries: mediaHostCooldownMaxEntries,
		Now:        m.nowUTC,
	})
	if err := m.initSchema(); err != nil {
		return nil, err
	}
	if lib != nil {
		lib.SetItemLocker(func(itemKey string) (func(), error) {
			return m.LockItem(context.Background(), itemKey)
		})
		lib.SetStageDirProtector(m.IsStageDirOwnedByTask)
	}
	return m, nil
}

// SetTextCheck is configured once before workers start.
func (m *Manager) SetTextCheck(check func(string) (bool, error)) { m.textCheck = check }

func (m *Manager) skipTextMedia(key string) bool {
	if m.textCheck == nil {
		return false
	}
	skip, err := m.textCheck(key)
	return skip || err != nil
}

// SetNowFunc overrides the wall clock used for retry/backoff timestamps (e.g.
// wiring service's CacheQueueClock in tests). Passing nil restores time.Now.
func (m *Manager) SetNowFunc(fn func() time.Time) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.nowFn = fn
	m.mu.Unlock()
}

func (m *Manager) nowUTC() time.Time {
	if m != nil {
		m.mu.Lock()
		fn := m.nowFn
		m.mu.Unlock()
		if fn != nil {
			return fn().UTC()
		}
	}
	return time.Now().UTC()
}

// lockItem acquires a context-cancellable per-item lock so concurrent tasks
// targeting the same manifest do not overwrite each other while remaining
// immediately cancellable on Pause/Cancel/Stop and never leaking map entries.
func (m *Manager) lockItem(ctx context.Context, key string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.itemLockMu.Lock()
	if m.itemLocks == nil {
		m.itemLocks = make(map[string]*keyedLock)
	}
	kl, ok := m.itemLocks[key]
	if !ok {
		kl = &keyedLock{ch: make(chan struct{}, 1)}
		m.itemLocks[key] = kl
	}
	kl.refs++
	m.itemLockMu.Unlock()

	releaseRef := func() {
		m.itemLockMu.Lock()
		kl.refs--
		if kl.refs == 0 && m.itemLocks[key] == kl {
			delete(m.itemLocks, key)
		}
		m.itemLockMu.Unlock()
	}

	select {
	case kl.ch <- struct{}{}:
		return func() {
			<-kl.ch
			releaseRef()
		}, nil
	case <-ctx.Done():
		releaseRef()
		return nil, ctx.Err()
	}
}

// ItemLockKeyForItemKey maps a canonical or short library item key
// ("<site>:<kind>:<rawID>") to the exact per-item lock key used by download
// workers so startup recovery, RebuildIndex, and download swaps serialize on
// the same lock.
func ItemLockKeyForItemKey(itemKey string) string {
	k := strings.TrimSpace(itemKey)
	if k == "" {
		return ""
	}
	parts := strings.SplitN(k, ":", 3)
	if len(parts) == 3 {
		siteName := strings.ToLower(strings.TrimSpace(parts[0]))
		kind := strings.ToLower(strings.TrimSpace(parts[1]))
		rawID := strings.TrimSpace(parts[2])
		switch siteName {
		case "bilibili":
			switch kind {
			case "video":
				return library.NormalizeRawID("video", rawID)
			case "dynamic":
				return "dynamic:" + library.NormalizeRawID("dynamic", rawID)
			}
		case "douyin":
			return "douyin:" + library.NormalizeRawID(kind, rawID)
		case "weibo":
			return "weibo:" + strings.ReplaceAll(library.NormalizeRawID(kind, rawID), ":", "_")
		case "x":
			return "x:" + library.NormalizeRawID(kind, rawID)
		}
		return k
	}
	if len(parts) == 2 {
		kind := strings.ToLower(strings.TrimSpace(parts[0]))
		rawID := strings.TrimSpace(parts[1])
		switch kind {
		case "video":
			return library.NormalizeRawID("video", rawID)
		case "dynamic":
			return "dynamic:" + library.NormalizeRawID("dynamic", rawID)
		}
	}
	return k
}

// LockItem acquires the downloader's per-item lock for canonical/short itemKey.
func (m *Manager) LockItem(ctx context.Context, itemKey string) (func(), error) {
	if m == nil {
		return func() {}, nil
	}
	lockKey := ItemLockKeyForItemKey(itemKey)
	if lockKey == "" {
		return func() {}, nil
	}
	return m.lockItem(ctx, lockKey)
}

func canonicalStageDirKey(dir string) string {
	clean := filepath.Clean(strings.TrimSpace(dir))
	if clean == "" || clean == "." {
		return ""
	}
	if os.PathSeparator == '\\' {
		return strings.ToLower(clean)
	}
	return clean
}

func (m *Manager) trackActiveStageDir(stageDir string) func() {
	if m == nil {
		return func() {}
	}
	key := canonicalStageDirKey(stageDir)
	if key == "" {
		return func() {}
	}
	m.activeStageMu.Lock()
	if m.activeStageDirs == nil {
		m.activeStageDirs = make(map[string]int)
	}
	m.activeStageDirs[key]++
	m.activeStageMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.activeStageMu.Lock()
			if m.activeStageDirs[key] <= 1 {
				delete(m.activeStageDirs, key)
			} else {
				m.activeStageDirs[key]--
			}
			m.activeStageMu.Unlock()
		})
	}
}

// IsStageDirOwnedInDB reports whether stageDir inside itemDir currently belongs
// to a queued, running, or paused task recorded in download_tasks (issue #280 / #291).
// Callers running startup swap recovery before download.NewManager is attached
// can inject a closure wrapping this helper as library.OpenOptions.StageDirProtector.
func IsStageDirOwnedInDB(db *sql.DB, itemDir, stageDir string) bool {
	if db == nil {
		return false
	}
	cleanStage := filepath.Clean(strings.TrimSpace(stageDir))
	stageBase := filepath.Base(cleanStage)
	if !strings.HasPrefix(stageBase, library.SwapStageDirPrefix) {
		return false
	}
	rows, err := db.Query(`
		SELECT item_dir, files_json
		FROM download_tasks
		WHERE status IN ('queued', 'running', 'paused')
	`)
	if err != nil {
		return false
	}
	defer rows.Close()

	inOrSameStage := func(dir string) bool {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			return false
		}
		dir = filepath.Clean(dir)
		if sameTaskDir(dir, cleanStage) {
			return true
		}
		_, err := library.EnsureWithinRoot(cleanStage, dir)
		return err == nil
	}

	for rows.Next() {
		var tDir, filesJSON string
		if scanErr := rows.Scan(&tDir, &filesJSON); scanErr != nil {
			continue
		}
		if inOrSameStage(tDir) {
			return true
		}
		if strings.TrimSpace(filesJSON) == "" || filesJSON == "[]" {
			continue
		}
		var files []TaskFileProgress
		if uErr := json.Unmarshal([]byte(filesJSON), &files); uErr != nil {
			continue
		}
		for _, f := range files {
			if !taskFileOwned(f) {
				continue
			}
			if inOrSameStage(f.ItemDir) {
				return true
			}
			slashPath := strings.TrimLeft(filepath.ToSlash(strings.TrimSpace(f.Path)), "/")
			if slashPath == stageBase || strings.HasPrefix(slashPath, stageBase+"/") || strings.Contains(slashPath, "/"+stageBase+"/") {
				if tDir == "" || sameTaskDir(tDir, itemDir) || inOrSameStage(tDir) {
					return true
				}
			}
		}
	}
	return false
}

// IsStageDirOwnedByTask reports whether stageDir inside itemDir currently
// belongs to an active worker in memory or to a queued/running/paused task's
// persisted staging ownership records in download_tasks (issue #280 / #291).
func (m *Manager) IsStageDirOwnedByTask(itemDir, stageDir string) bool {
	if m == nil {
		return false
	}
	cleanStage := filepath.Clean(strings.TrimSpace(stageDir))
	stageBase := filepath.Base(cleanStage)
	if !strings.HasPrefix(stageBase, library.SwapStageDirPrefix) {
		return false
	}
	key := canonicalStageDirKey(cleanStage)
	m.activeStageMu.Lock()
	active := m.activeStageDirs[key] > 0
	m.activeStageMu.Unlock()
	if active {
		return true
	}
	return IsStageDirOwnedInDB(m.db, itemDir, cleanStage)
}

func (m *Manager) recoverItemSwapLocked(itemDir string, meta library.ItemMetadata) (library.SwapRecoveryResult, error) {
	return library.RecoverInterruptedItemSwapWithOptions(itemDir, meta, library.SwapRecoveryOptions{
		ProtectStageDir:     m.IsStageDirOwnedByTask,
		QuarantineUnmatched: true,
	})
}

// SetBackoffScale overrides the 1s base retry backoff unit (used by unit tests for fast deterministic retries).
func (m *Manager) SetBackoffScale(scale time.Duration) {
	m.mu.Lock()
	m.backoffScale = scale
	m.mu.Unlock()
}

// SetMediaTransportWrap wraps the transport of every site media client the manager
// builds. Only the bounded real-site checker uses it, to put media requests on its
// quota ledger; the app never sets it.
func (m *Manager) SetMediaTransportWrap(wrap func(http.RoundTripper) http.RoundTripper) {
	m.mu.Lock()
	m.mediaWrap = wrap
	m.mu.Unlock()
}

// SetChunkSize overrides the 8 MiB Range segment size (used by unit tests to test multi-segment boundaries on small payloads).
func (m *Manager) SetChunkSize(bytes int64) {
	m.mu.Lock()
	if bytes > 0 {
		m.chunkSize = bytes
	}
	m.mu.Unlock()
}

func (m *Manager) manifestFileName() string {
	if m != nil && m.lib != nil {
		return m.lib.ManifestFileName()
	}
	return library.DefaultManifestFileName
}

// HasActiveTasks reports whether any download worker is currently running.
func (m *Manager) HasActiveTasks() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	busy := len(m.activeRun) > 0
	m.mu.Unlock()
	return busy
}

// HasActiveTasksForSite reports whether any download worker of siteID is
// currently running.
func (m *Manager) HasActiveTasksForSite(siteID site.ID) bool {
	if m == nil {
		return false
	}
	want := strings.TrimSpace(string(siteID))
	if want == "" {
		return m.HasActiveTasks()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id := range m.activeRun {
		if strings.EqualFold(strings.TrimSpace(m.activeSite[id]), want) {
			return true
		}
	}
	return false
}

// SetDispatchYieldChecker registers an optional predicate called before
// claiming a queued task so low-priority isolated managers (e.g. Watch-Later)
// can yield when primary downloads or live recordings are active.
func (m *Manager) SetDispatchYieldChecker(fn func(t Task) (yield bool, retryAfter time.Duration)) {
	m.mu.Lock()
	m.dispatchYieldFn = fn
	m.mu.Unlock()
	m.notifyWake()
}

// SetAutomaticRequestSource overrides the automatic request source label tagged
// onto site.WithAutomaticRequests contexts for auto/queue tasks (default "download").
// Isolated low-priority managers (e.g. Watch-Later) set "watchlater" so every
// site API request obeys their dedicated quota sub-budget and subscription reserve.
func (m *Manager) SetAutomaticRequestSource(source string) {
	m.mu.Lock()
	m.autoReqSource = strings.TrimSpace(source)
	m.mu.Unlock()
}

func (m *Manager) autoRequestSource() string {
	if m == nil {
		return "download"
	}
	m.mu.Lock()
	src := m.autoReqSource
	m.mu.Unlock()
	if src == "" {
		return "download"
	}
	return src
}

// SetSiteBackoffChecker registers a per-site backoff probe so claimNextQueuedLocked
// skips backed-off sites for automatic/queue tasks and dispatches healthy sites
// without cross-site blocking (DEC-088).
func (m *Manager) SetSiteBackoffChecker(fn func(siteID site.ID) (bool, time.Time)) {
	m.mu.Lock()
	m.siteBackoffFn = fn
	m.mu.Unlock()
	m.notifyWake()
}

// SetManualProbeResultHandler registers a callback invoked when a user-initiated
// manual download or single-shot manual probe succeeds (err == nil) or hits a
// risk-control/rate-limit error (DEC-089).
func (m *Manager) SetManualProbeResultHandler(fn func(siteID site.ID, err error)) {
	m.mu.Lock()
	m.onManualProbeResult = fn
	m.mu.Unlock()
}

// SetLogFunc registers a runtime log sink for sanitized download diagnostics.
func (m *Manager) SetLogFunc(fn func(level, msg string)) {
	m.mu.Lock()
	m.logFn = fn
	m.mu.Unlock()
}

func (m *Manager) logf(level, format string, args ...any) {
	if m == nil {
		return
	}
	m.mu.Lock()
	fn := m.logFn
	m.mu.Unlock()
	if fn != nil {
		fn(level, fmt.Sprintf(format, args...))
	}
}

// Wake nudges the download dispatcher (for example right after a site's backoff
// is cleared by a manual probe, DEC-089).
func (m *Manager) Wake() {
	m.notifyWake()
}

// PauseQueuedForBackoff pauses a single queued task with reason "backoff" without
// affecting other tasks on the same or other sites. Returns true when transitioned.
func (m *Manager) PauseQueuedForBackoff(taskID, message string) bool {
	if strings.TrimSpace(taskID) == "" {
		return false
	}
	if strings.TrimSpace(message) == "" {
		message = "站点处于退避期，等待退避结束"
	}
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := m.db.Exec(`
		UPDATE download_tasks
		SET status = 'paused', pause_reason = 'backoff', error_kind = 'backoff', error_message = ?, updated_at = ?
		WHERE task_id = ? AND status = 'queued'
	`, message, now, taskID)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return false
	}
	m.mu.Lock()
	m.removeQueueOrderLocked(taskID)
	m.mu.Unlock()
	if updated, ok, gErr := m.GetTask(taskID); gErr == nil && ok {
		m.emitUpdate(updated)
	}
	m.notifyWake()
	return true
}

// MoveQueuedTask reorders a queued download task ("top", "up", or "down") in
// the dispatch queue without changing library.db schema (DEC-088).
func (m *Manager) MoveQueuedTask(taskID, direction string) (Task, error) {
	target := strings.TrimSpace(taskID)
	dir := strings.ToLower(strings.TrimSpace(direction))
	switch dir {
	case "top", "up", "down":
	default:
		return Task{}, &site.Error{Kind: site.ErrKindBadRequest, Message: "不支持的排序方向"}
	}
	if target == "" {
		return Task{}, &site.Error{Kind: site.ErrKindBadRequest, Message: "缺少下载任务标识"}
	}

	m.mu.Lock()
	queuedIDs, err := m.listQueuedIDsLocked()
	if err != nil {
		m.mu.Unlock()
		return Task{}, err
	}
	order := m.effectiveQueuedOrderLocked(queuedIDs)
	pos := -1
	for i, id := range order {
		if id == target {
			pos = i
			break
		}
	}
	if pos < 0 {
		m.mu.Unlock()
		if _, ok, gErr := m.GetTask(target); gErr != nil {
			return Task{}, gErr
		} else if !ok {
			return Task{}, &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该下载任务"}
		}
		return Task{}, &site.Error{Kind: site.ErrKindBadRequest, Message: "仅排队中的下载任务可以调整顺序"}
	}

	changed := false
	switch dir {
	case "top":
		if pos > 0 {
			picked := order[pos]
			copy(order[1:pos+1], order[0:pos])
			order[0] = picked
			changed = true
		}
	case "up":
		if pos > 0 {
			order[pos-1], order[pos] = order[pos], order[pos-1]
			changed = true
		}
	case "down":
		if pos < len(order)-1 {
			order[pos], order[pos+1] = order[pos+1], order[pos]
			changed = true
		}
	}
	if changed {
		m.queueOrder = order
	}
	m.mu.Unlock()

	updated, ok, err := m.GetTask(target)
	if err != nil {
		return Task{}, err
	}
	if !ok {
		return Task{}, &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该下载任务"}
	}
	if changed {
		m.emitBatchTasks("reorder", []string{target})
		m.notifyWake()
	}
	return updated, nil
}

// Start marks any leftover "queued" or "running" tasks from a previous session as
// "paused" ("已暂停（应用关闭）") per data-and-cache.md §2.4, and launches the worker loop.
func (m *Manager) Start(parentCtx context.Context) error {
	return m.StartWithGate(parentCtx, nil)
}

// StartWithGate marks leftover "queued" or "running" tasks from a previous
// session as "paused" immediately (pure SQLite update so newly enqueued tasks
// are never clobbered) and launches the worker loop, holding task dispatch until
// ready is closed (or immediately if ready is nil).
func (m *Manager) StartWithGate(parentCtx context.Context, ready <-chan struct{}) error {
	m.mu.Lock()
	if m.cancel != nil {
		m.mu.Unlock()
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := m.db.Exec(`
		UPDATE download_tasks
		SET status = 'paused', pause_reason = 'app_closed', error_message = '已暂停（应用关闭）', updated_at = ?
		WHERE status IN ('running', 'queued')
	`, now)
	if err != nil {
		m.mu.Unlock()
		return err
	}

	m.queueOrder = nil
	ctx, cancel := context.WithCancel(parentCtx)
	m.ctx, m.cancel = ctx, cancel
	m.mu.Unlock()

	m.wg.Add(1)
	go m.dispatchLoop(ctx, ready)
	return nil
}

// Stop cancels all active downloads, waits for background workers to exit, and
// releases idle connections on pooled media transports.
func (m *Manager) Stop() {
	m.PauseAll("app_closed", "已暂停（应用关闭）")
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	for _, fn := range m.activeRun {
		fn()
	}
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()

	m.mu.Lock()
	transports := make([]*http.Transport, 0, len(m.transports))
	for _, tr := range m.transports {
		transports = append(transports, tr)
	}
	clear(m.transports)
	m.mu.Unlock()
	for _, tr := range transports {
		tr.CloseIdleConnections()
	}
}

func (m *Manager) pauseTasksWhereLocked(reason, errKind, message, whereClause string, whereArgs ...any) ([]string, error) {
	rows, err := m.db.Query(`SELECT task_id FROM download_tasks WHERE `+whereClause, whereArgs...)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	args := make([]any, 0, 5+len(whereArgs))
	args = append(args, reason, errKind, errKind, message, now)
	args = append(args, whereArgs...)
	_, err = m.db.Exec(`
		UPDATE download_tasks
		SET status = 'paused',
			pause_reason = ?,
			error_kind = CASE WHEN ? != '' THEN ? ELSE error_kind END,
			error_message = ?,
			updated_at = ?
		WHERE `+whereClause, args...)
	if err != nil {
		return nil, err
	}
	return ids, nil
}

// SetOnTaskBatchUpdate registers a coalesced notification callback for batch
// task transitions (PauseAll, PauseForSite, RetryActionable, site circuit-breaker).
// When set, batch operations invoke fn once with all affected task summaries
// instead of emitting M separate onTaskUpdate callbacks.
func (m *Manager) SetOnTaskBatchUpdate(fn func(action string, tasks []Task)) {
	m.notifyMu.Lock()
	m.onTaskBatchUpdate = fn
	m.notifyMu.Unlock()
}

func (m *Manager) emitBatchTasks(action string, ids []string) {
	if len(ids) == 0 {
		return
	}
	m.notifyMu.Lock()
	batchFn := m.onTaskBatchUpdate
	singleFn := m.onTaskUpdate
	m.notifyMu.Unlock()
	if batchFn == nil && singleFn == nil {
		return
	}
	tasks, err := m.listTasksSummaryByIDs(ids)
	if err != nil || len(tasks) == 0 {
		return
	}
	if batchFn != nil {
		now := time.Now()
		m.notifyMu.Lock()
		if m.lastNotify == nil {
			m.lastNotify = make(map[string]taskNotification)
		}
		for i := range tasks {
			if tasks[i].ErrorMessage == "" && tasks[i].LastError != "" {
				tasks[i].ErrorMessage = tasks[i].LastError
			}
			tasks[i].LastError = tasks[i].ErrorMessage
			switch tasks[i].Status {
			case "completed", "failed", "canceled", "partial":
				delete(m.lastNotify, tasks[i].TaskID)
			default:
				m.lastNotify[tasks[i].TaskID] = taskNotification{status: tasks[i].Status, at: now}
			}
		}
		m.notifyMu.Unlock()
		batchFn(action, tasks)
		return
	}
	for _, t := range tasks {
		m.emitUpdate(t)
	}
}

// PauseAll pauses all currently running and queued tasks across all sites with the specified reason.
func (m *Manager) PauseAll(reason, message string) {
	m.mu.Lock()
	for id, fn := range m.activeRun {
		delete(m.initialPlans, id)
		m.clearTaskCachedMetadataLocked(id)
		fn()
	}
	clear(m.initialPlans)
	clear(m.taskVideoDetails)
	clear(m.taskDynamicItems)
	clear(m.biliPlayPlans)
	if reason == "" {
		reason = "user"
	}
	if message == "" {
		message = "已暂停"
	}
	ids, err := m.pauseTasksWhereLocked(reason, "", message, `status IN ('queued', 'running')`)
	if err == nil {
		m.taskFaults.Range(func(key, _ any) bool { m.taskFaults.Delete(key); return true })
		m.taskLive.Range(func(key, _ any) bool { m.taskLive.Delete(key); return true })
	}
	m.mu.Unlock()
	m.notifyTaskWaiters()
	if err == nil {
		m.emitBatchTasks("pause_all", ids)
	}
}

// PauseForSite pauses only running and queued tasks belonging to siteID without interrupting other sites.
func (m *Manager) PauseForSite(siteID site.ID, reason, message string) {
	targetSite := strings.TrimSpace(string(siteID))
	if targetSite == "" {
		return
	}
	m.mu.Lock()
	var pausedIDs []string
	for id, fn := range m.activeRun {
		if m.activeSite[id] == targetSite {
			delete(m.initialPlans, id)
			m.clearTaskCachedMetadataLocked(id)
			pausedIDs = append(pausedIDs, id)
			fn()
		}
	}
	for id, plan := range m.initialPlans {
		if string(plan.Site) == targetSite {
			delete(m.initialPlans, id)
		}
	}
	if strings.EqualFold(targetSite, string(site.Bilibili)) {
		clear(m.taskVideoDetails)
		clear(m.taskDynamicItems)
		clear(m.biliPlayPlans)
	}
	if reason == "" {
		reason = "user"
	}
	if message == "" {
		message = "已暂停"
	}
	ids, err := m.pauseTasksWhereLocked(reason, "", message, `site = ? AND status IN ('queued', 'running')`, targetSite)
	if err == nil {
		for _, id := range pausedIDs {
			m.taskFaults.Delete(id)
			m.taskLive.Delete(id)
		}
	}
	m.mu.Unlock()
	m.notifyTaskWaiters()
	if err == nil {
		m.emitBatchTasks("pause_site", ids)
	}
	m.notifyWake()
}

// UpdateSettings updates download concurrency and stream preferences dynamically.
func (m *Manager) UpdateSettings(s settings.DownloadSettings) {
	m.mu.Lock()
	if s.MaxConcurrentTasks < 1 {
		s.MaxConcurrentTasks = 2
	}
	m.dlSettings = s
	if m.slots != nil && m == m.slots.normal {
		m.slots.resize(s.MaxConcurrentTasks)
	}
	clear(m.biliPlayPlans)
	m.mu.Unlock()
	m.notifyWake()
}

// ClearBilibiliPlayPlans evicts all short-lived cached Bilibili PlayPlans
// (for example after Bilibili login, logout, cookie refresh, or account switch).
func (m *Manager) ClearBilibiliPlayPlans() {
	if m == nil {
		return
	}
	m.mu.Lock()
	clear(m.biliPlayPlans)
	m.mu.Unlock()
}

// EnqueueVideo resolves video pages and enqueues download tasks (deduplicating active/queued tasks by site+kind+targetId+cid).
func (m *Manager) EnqueueVideo(ctx context.Context, req VideoEnqueueRequest) ([]Task, error) {
	if err := m.requireBiliAuth("download:video"); err != nil {
		return nil, err
	}
	if m.isMigrationBlocked() {
		return nil, errCacheMigrationBlocked
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = "manual"
	}
	if source == "manual" {
		ctx = site.WithManualProbe(ctx)
	} else if (source == "auto" || source == "queue") && !site.IsManualProbe(ctx) && site.AutomaticRequestSource(ctx) == "" {
		ctx = site.WithAutomaticRequests(ctx, m.autoRequestSource())
	}
	mode := normalizeConflictResolution(ConflictResolutionFromContext(ctx))
	forceOverwrite := effectiveForceOverwrite(ctx, source)
	candKey := library.CanonicalItemKey("bilibili", "video", req.BVID)

	detail := req.Detail
	if detail == nil {
		vd, err := m.client.VideoDetail(ctx, req.BVID)
		if err != nil {
			return nil, m.wrapDegradedIfLocalProtected(candKey, mode, err)
		}
		detail = &vd
	}
	if detail.IsUpowerLocked() {
		upowerErr := site.NewUpowerLockedError("/x/web-interface/wbi/view")
		return nil, m.wrapDegradedIfLocalProtected(candKey, mode, upowerErr)
	}

	pageSet := make(map[int]bool, len(req.Pages))
	for _, p := range req.Pages {
		pageSet[p] = true
	}

	itemKey := library.CanonicalItemKey("bilibili", "video", detail.BVID)
	itemDir := ""
	if existing, exists, gErr := m.lib.GetItem(itemKey); gErr == nil && exists && existing.ItemDir != "" {
		itemDir = existing.ItemDir
	} else if req.ForMid > 0 && req.ForMid != detail.Author.Mid && detail.HasStaffMember(req.ForMid) {
		root := m.lib.CacheDir()
		if dir, err := library.EnsureWithinRoot(root, filepath.Join(root, "bilibili", strconv.FormatInt(req.ForMid, 10), "videos", detail.BVID)); err == nil {
			itemDir = dir
		}
	}

	var planHint *WorkDownloadPlan
	if mode != "" || forceOverwrite {
		planHint = &WorkDownloadPlan{ConflictResolution: mode, ForceOverwrite: forceOverwrite}
	}

	// When resolving a V1-vs-V2 conflict ("keep_both" or "use_remote") or manually
	// forcing a full redownload (DEC-079), enqueue a single whole-video task so all
	// target pages are staged, verified, and swapped atomically together.
	if mode == ConflictResolveKeepBoth || mode == ConflictResolveUseRemote || forceOverwrite {
		var selectedPages []int
		var firstVP site.VideoPage
		for _, vp := range detail.Pages {
			if len(pageSet) > 0 && !pageSet[vp.Page] {
				continue
			}
			if firstVP.CID == 0 {
				firstVP = vp
			}
			selectedPages = append(selectedPages, vp.Page)
		}
		if len(selectedPages) == 0 && len(detail.Pages) > 0 {
			firstVP = detail.Pages[0]
			selectedPages = []int{firstVP.Page}
		}
		t, err := m.enqueueSingleTaskWithPlan(Task{
			Site:               "bilibili",
			Kind:               "video",
			Source:             source,
			TargetID:           detail.BVID,
			CID:                firstVP.CID,
			Page:               max(1, firstVP.Page),
			Title:              detail.Title,
			PartTitle:          firstVP.Title,
			Mid:                detail.Author.Mid,
			AuthorName:         detail.Author.Name,
			AuthorFace:         detail.Author.Face,
			CoverURL:           detail.Cover,
			ItemKey:            itemKey,
			ItemDir:            itemDir,
			ConflictResolution: mode,
			ForceOverwrite:     forceOverwrite,
		}, planHint)
		if err != nil {
			return nil, err
		}
		m.storeTaskResolutionAndPages(t.TaskID, mode, selectedPages)
		if forceOverwrite {
			m.storeTaskForceOverwrite(t.TaskID, true)
		}
		if canReuseBilibiliVideoDetail(*detail) {
			m.storeTaskVideoDetail(t.TaskID, *detail)
		}
		m.markManualProbeIfBackedOff(ctx, t.TaskID, t.Site)
		m.notifyWake()
		return []Task{t}, nil
	}

	var tasks []Task
	canReuseDetail := canReuseBilibiliVideoDetail(*detail)
	for _, vp := range detail.Pages {
		if len(pageSet) > 0 && !pageSet[vp.Page] {
			continue
		}
		t, err := m.enqueueSingleTaskWithPlan(Task{
			Site:               "bilibili",
			Kind:               "video",
			Source:             source,
			TargetID:           detail.BVID,
			CID:                vp.CID,
			Page:               vp.Page,
			Title:              detail.Title,
			PartTitle:          vp.Title,
			Mid:                detail.Author.Mid,
			AuthorName:         detail.Author.Name,
			AuthorFace:         detail.Author.Face,
			CoverURL:           detail.Cover,
			ItemKey:            itemKey,
			ItemDir:            itemDir,
			ConflictResolution: mode,
		}, planHint)
		if err != nil {
			return tasks, err
		}
		if mode != "" {
			m.storeTaskResolutionAndPages(t.TaskID, mode, nil)
		}
		if canReuseDetail {
			m.storeTaskVideoDetail(t.TaskID, *detail)
		}
		tasks = append(tasks, t)
	}
	if len(tasks) > 0 {
		m.markManualProbeIfBackedOff(ctx, tasks[0].TaskID, tasks[0].Site)
	}
	m.notifyWake()
	return tasks, nil
}

// EnqueueDynamic enqueues a dynamic post for local caching (and optionally its linked videos).
func (m *Manager) EnqueueDynamic(ctx context.Context, req DynamicEnqueueRequest) (Task, error) {
	if err := m.requireBiliAuth("download:dynamic"); err != nil {
		return Task{}, err
	}
	if m.isMigrationBlocked() {
		return Task{}, errCacheMigrationBlocked
	}
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = "manual"
	}
	if source == "manual" {
		ctx = site.WithManualProbe(ctx)
	} else if (source == "auto" || source == "queue") && !site.IsManualProbe(ctx) && site.AutomaticRequestSource(ctx) == "" {
		ctx = site.WithAutomaticRequests(ctx, m.autoRequestSource())
	}
	mode := normalizeConflictResolution(ConflictResolutionFromContext(ctx))
	forceOverwrite := effectiveForceOverwrite(ctx, source)
	candKey := library.CanonicalItemKey("bilibili", "dynamic", req.DynamicID)

	dyn := req.Item
	if dyn == nil {
		fetched, err := m.client.DynamicDetail(ctx, req.DynamicID)
		if err != nil {
			return Task{}, m.wrapDegradedIfLocalProtected(candKey, mode, err)
		}
		dyn = &fetched
	}
	if dyn.Blocked {
		msg := strings.TrimSpace(dyn.BlockedHint)
		if msg == "" {
			msg = "充电专属动态：当前登录账号未开通该 UP 主充电权益，暂不支持缓存"
		}
		blockedErr := &site.Error{
			Site:     site.Bilibili,
			Kind:     site.ErrKindForbidden,
			Endpoint: "/x/polymer/web-dynamic/v1/detail",
			Message:  msg,
		}
		return Task{}, m.wrapDegradedIfLocalProtected(candKey, mode, blockedErr)
	}
	if strings.EqualFold(strings.TrimSpace(dyn.Type), "DYNAMIC_TYPE_LIVE_RCMD") {
		return Task{}, &site.Error{
			Site:        site.Bilibili,
			Kind:        site.ErrKindUnsupportedLink,
			Unsupported: true,
			Endpoint:    "/x/polymer/web-dynamic/v1/detail",
			Message:     "直播推送动态不支持作为内容缓存",
		}
	}

	var planHint *WorkDownloadPlan
	if mode != "" || forceOverwrite {
		planHint = &WorkDownloadPlan{ConflictResolution: mode, ForceOverwrite: forceOverwrite}
	}

	t, err := m.enqueueSingleTaskWithPlan(Task{
		Site:               "bilibili",
		Kind:               "dynamic",
		Source:             source,
		TargetID:           dyn.ID,
		Page:               1,
		Title:              dyn.Title,
		Mid:                dyn.Author.Mid,
		AuthorName:         dyn.Author.Name,
		AuthorFace:         dyn.Author.Face,
		CacheLinkedVideos:  true,
		ItemKey:            library.CanonicalItemKey("bilibili", "dynamic", dyn.ID),
		ConflictResolution: mode,
		ForceOverwrite:     forceOverwrite,
	}, planHint)
	if err != nil {
		return Task{}, err
	}
	if mode != "" {
		m.storeTaskResolutionAndPages(t.TaskID, mode, nil)
	}
	if forceOverwrite {
		m.storeTaskForceOverwrite(t.TaskID, true)
	}
	if canReuseBilibiliDynamicItem(*dyn) {
		m.storeTaskDynamicItem(t.TaskID, *dyn)
	}
	m.markManualProbeIfBackedOff(ctx, t.TaskID, t.Site)
	m.notifyWake()
	return t, nil
}

// CacheSupplement enqueues a task that only downloads missing/unsaved danmaku and subtitles for an existing cached video (data-and-cache.md §2.9).
func (m *Manager) CacheSupplement(ctx context.Context, bvid string) (Task, error) {
	return m.CacheSupplementWithSource(ctx, bvid, "")
}

// CacheSupplementWithSource enqueues a supplement task with an explicit source
// ("manual", "queue", or "auto") so queue-triggered supplements count against
// Bilibili's automatic hourly request quota.
func (m *Manager) CacheSupplementWithSource(ctx context.Context, bvid, source string) (Task, error) {
	return m.CacheSupplementWithDetail(ctx, bvid, source, nil)
}

// CacheSupplementWithDetail enqueues a supplement task while optionally passing
// an already-fetched VideoDetail so executeSupplementTask skips a duplicate
// VideoDetail call and only fetches per-part extras (DEC-096).
func (m *Manager) CacheSupplementWithDetail(ctx context.Context, bvid, source string, detail *site.VideoDetail) (Task, error) {
	if err := m.requireBiliAuth("download:supplement"); err != nil {
		return Task{}, err
	}
	if m.isMigrationBlocked() {
		return Task{}, errCacheMigrationBlocked
	}
	source = strings.TrimSpace(source)
	if source == "" {
		if site.AutomaticRequestSource(ctx) != "" {
			source = "queue"
		} else {
			source = "manual"
		}
	}
	mode := normalizeConflictResolution(ConflictResolutionFromContext(ctx))
	meta, ok, err := m.lib.GetItem(bvid)
	if err != nil {
		return Task{}, err
	}
	if !ok {
		return Task{}, fmt.Errorf("download: video %s is not in local library", bvid)
	}
	var planHint *WorkDownloadPlan
	if mode != "" {
		planHint = &WorkDownloadPlan{ConflictResolution: mode}
	}
	t, err := m.enqueueSingleTaskWithPlan(Task{
		Site:               "bilibili",
		Kind:               "supplement",
		Source:             source,
		TargetID:           meta.RawID,
		Page:               1,
		Title:              meta.Title,
		PartTitle:          "补存弹幕和字幕",
		Mid:                meta.Author.Mid,
		AuthorName:         meta.Author.Name,
		AuthorFace:         meta.Author.Face,
		ItemKey:            meta.ItemKey,
		ItemDir:            meta.ItemDir,
		ConflictResolution: mode,
	}, planHint)
	if err != nil {
		return Task{}, err
	}
	if mode != "" {
		m.storeTaskResolutionAndPages(t.TaskID, mode, nil)
	}
	if detail != nil && strings.TrimSpace(detail.BVID) != "" {
		m.storeSupplementDetail(t.TaskID, *detail)
	}
	m.markManualProbeIfBackedOff(ctx, t.TaskID, t.Site)
	m.notifyWake()
	return t, nil
}

func (m *Manager) storeSupplementDetail(taskID string, detail site.VideoDetail) {
	if taskID == "" {
		return
	}
	m.mu.Lock()
	if m.supplementDetails == nil {
		m.supplementDetails = make(map[string]site.VideoDetail)
	}
	m.supplementDetails[taskID] = detail
	m.mu.Unlock()
}

func (m *Manager) takeSupplementDetail(taskID string) (site.VideoDetail, bool) {
	if taskID == "" {
		return site.VideoDetail{}, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.supplementDetails == nil {
		return site.VideoDetail{}, false
	}
	d, ok := m.supplementDetails[taskID]
	delete(m.supplementDetails, taskID)
	return d, ok
}

func canReuseBilibiliVideoDetail(d site.VideoDetail) bool {
	return strings.TrimSpace(d.BVID) != "" && len(d.Pages) > 0 && strings.TrimSpace(d.CanonicalURL) != ""
}

func canReuseBilibiliDynamicItem(d site.DynamicItem) bool {
	if strings.TrimSpace(d.ID) == "" || d.Author.Mid <= 0 || d.Degraded || d.Blocked {
		return false
	}
	if strings.TrimSpace(d.Type) == "" || strings.TrimSpace(d.CanonicalURL) == "" {
		return false
	}
	if strings.EqualFold(d.Type, "DYNAMIC_TYPE_FORWARD") && d.Origin == nil {
		return false
	}
	return true
}

func cloneBilibiliDynamicItem(d site.DynamicItem) site.DynamicItem {
	cp := d
	if len(d.Links) > 0 {
		cp.Links = append([]site.TextLink(nil), d.Links...)
	}
	if len(d.Images) > 0 {
		cp.Images = append([]site.DynamicMedia(nil), d.Images...)
	}
	if len(d.Videos) > 0 {
		cp.Videos = append([]site.DynamicVideoRef(nil), d.Videos...)
	}
	if d.Card != nil {
		cardCopy := *d.Card
		cp.Card = &cardCopy
	}
	if d.Origin != nil {
		originCopy := cloneBilibiliDynamicItem(*d.Origin)
		cp.Origin = &originCopy
	}
	return cp
}

func cloneBilibiliPlayPlan(p site.PlayPlan) site.PlayPlan {
	cp := p
	if len(p.Video.URLs) > 0 {
		cp.Video.URLs = append([]string(nil), p.Video.URLs...)
	}
	if len(p.FallbackVideos) > 0 {
		cp.FallbackVideos = make([]site.SelectedVideoStream, len(p.FallbackVideos))
		for i, fv := range p.FallbackVideos {
			if len(fv.URLs) > 0 {
				fv.URLs = append([]string(nil), fv.URLs...)
			}
			cp.FallbackVideos[i] = fv
		}
	}
	if p.Audio != nil {
		audioCopy := *p.Audio
		if len(p.Audio.URLs) > 0 {
			audioCopy.URLs = append([]string(nil), p.Audio.URLs...)
		}
		cp.Audio = &audioCopy
	}
	if p.FallbackAudio != nil {
		fbCopy := *p.FallbackAudio
		if len(p.FallbackAudio.URLs) > 0 {
			fbCopy.URLs = append([]string(nil), p.FallbackAudio.URLs...)
		}
		cp.FallbackAudio = &fbCopy
	}
	if len(p.FallbackAudios) > 0 {
		cp.FallbackAudios = make([]site.SelectedAudioStream, len(p.FallbackAudios))
		for i, fa := range p.FallbackAudios {
			if len(fa.URLs) > 0 {
				fa.URLs = append([]string(nil), fa.URLs...)
			}
			cp.FallbackAudios[i] = fa
		}
	}
	if len(p.Available.AcceptQuality) > 0 {
		cp.Available.AcceptQuality = append([]int(nil), p.Available.AcceptQuality...)
	}
	if len(p.Available.Formats) > 0 {
		cp.Available.Formats = append([]string(nil), p.Available.Formats...)
	}
	return cp
}

func (m *Manager) clearTaskCachedMetadataLocked(taskID string) {
	if taskID == "" {
		return
	}
	delete(m.taskVideoDetails, taskID)
	delete(m.taskDynamicItems, taskID)
	delete(m.audioTailRetries, taskID)
}

func (m *Manager) storeTaskVideoDetail(taskID string, detail site.VideoDetail) {
	if taskID == "" {
		return
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.taskVideoDetails == nil {
		m.taskVideoDetails = make(map[string]cachedBiliVideoDetail)
	}
	for id, entry := range m.taskVideoDetails {
		if now.Sub(entry.storedAt) > taskMetadataCacheTTL {
			delete(m.taskVideoDetails, id)
		}
	}
	if len(m.taskVideoDetails) >= taskMetadataCacheMax {
		var oldestID string
		var oldestAt time.Time
		for id, entry := range m.taskVideoDetails {
			if oldestID == "" || entry.storedAt.Before(oldestAt) {
				oldestID = id
				oldestAt = entry.storedAt
			}
		}
		if oldestID != "" {
			delete(m.taskVideoDetails, oldestID)
		}
	}
	m.taskVideoDetails[taskID] = cachedBiliVideoDetail{detail: detail, storedAt: now}
}

func (m *Manager) takeTaskVideoDetail(taskID string) (site.VideoDetail, bool) {
	if taskID == "" {
		return site.VideoDetail{}, false
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.taskVideoDetails == nil {
		return site.VideoDetail{}, false
	}
	entry, ok := m.taskVideoDetails[taskID]
	delete(m.taskVideoDetails, taskID)
	if !ok || now.Sub(entry.storedAt) > taskMetadataCacheTTL {
		return site.VideoDetail{}, false
	}
	return entry.detail, true
}

func (m *Manager) storeTaskDynamicItem(taskID string, item site.DynamicItem) {
	if taskID == "" {
		return
	}
	now := time.Now()
	cloned := cloneBilibiliDynamicItem(item)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.taskDynamicItems == nil {
		m.taskDynamicItems = make(map[string]cachedBiliDynamicItem)
	}
	for id, entry := range m.taskDynamicItems {
		if now.Sub(entry.storedAt) > taskMetadataCacheTTL {
			delete(m.taskDynamicItems, id)
		}
	}
	if len(m.taskDynamicItems) >= taskMetadataCacheMax {
		var oldestID string
		var oldestAt time.Time
		for id, entry := range m.taskDynamicItems {
			if oldestID == "" || entry.storedAt.Before(oldestAt) {
				oldestID = id
				oldestAt = entry.storedAt
			}
		}
		if oldestID != "" {
			delete(m.taskDynamicItems, oldestID)
		}
	}
	m.taskDynamicItems[taskID] = cachedBiliDynamicItem{item: cloned, storedAt: now}
}

func (m *Manager) takeTaskDynamicItem(taskID string) (site.DynamicItem, bool) {
	if taskID == "" {
		return site.DynamicItem{}, false
	}
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.taskDynamicItems == nil {
		return site.DynamicItem{}, false
	}
	entry, ok := m.taskDynamicItems[taskID]
	delete(m.taskDynamicItems, taskID)
	if !ok || now.Sub(entry.storedAt) > taskMetadataCacheTTL {
		return site.DynamicItem{}, false
	}
	return cloneBilibiliDynamicItem(entry.item), true
}

// CacheBilibiliPlayPlan seeds a short-TTL (3m, max 64 entries) one-shot PlayPlan
// keyed by (bvid, cid, optsSignature) so a download/upgrade task scheduled right
// after a live quality probe reuses the probed playurl without firing a duplicate
// PlayURL request, while never serving stale stream options across settings changes.
func (m *Manager) CacheBilibiliPlayPlan(bvid string, cid int64, opts site.PlaySelectionOptions, plan *site.PlayPlan) {
	if m == nil || plan == nil {
		return
	}
	bvid = strings.TrimSpace(bvid)
	if bvid == "" || cid <= 0 || plan.Video.Quality <= 0 || len(plan.Video.URLs) == 0 {
		return
	}
	now := time.Now()
	cloned := cloneBilibiliPlayPlan(*plan)
	key := biliPlayPlanKey{bvid: bvid, cid: cid, optsSig: biliPlaySelectionSignature(opts)}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.biliPlayPlans == nil {
		m.biliPlayPlans = make(map[biliPlayPlanKey]cachedBiliPlayPlan)
	}
	for k, entry := range m.biliPlayPlans {
		if now.Sub(entry.storedAt) > biliPlayPlanCacheTTL {
			delete(m.biliPlayPlans, k)
		}
	}
	if _, exists := m.biliPlayPlans[key]; !exists && len(m.biliPlayPlans) >= biliPlayPlanCacheMax {
		var oldestKey biliPlayPlanKey
		var oldestAt time.Time
		first := true
		for k, entry := range m.biliPlayPlans {
			if first || entry.storedAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = entry.storedAt
				first = false
			}
		}
		if !first {
			delete(m.biliPlayPlans, oldestKey)
		}
	}
	m.biliPlayPlans[key] = cachedBiliPlayPlan{plan: cloned, storedAt: now}
}

func (m *Manager) takeCachedBilibiliPlayPlan(bvid string, cid int64, opts site.PlaySelectionOptions) (site.PlayPlan, bool) {
	bvid = strings.TrimSpace(bvid)
	if bvid == "" || cid <= 0 {
		return site.PlayPlan{}, false
	}
	now := time.Now()
	key := biliPlayPlanKey{bvid: bvid, cid: cid, optsSig: biliPlaySelectionSignature(opts)}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.biliPlayPlans == nil {
		return site.PlayPlan{}, false
	}
	entry, ok := m.biliPlayPlans[key]
	delete(m.biliPlayPlans, key)
	if !ok || now.Sub(entry.storedAt) > biliPlayPlanCacheTTL {
		return site.PlayPlan{}, false
	}
	return cloneBilibiliPlayPlan(entry.plan), true
}

// Upgrade enqueues a manual upgrade task for a cached item.
func (m *Manager) Upgrade(ctx context.Context, keyOrBVID string) (Task, error) {
	return m.UpgradeWithSource(ctx, keyOrBVID, "manual")
}

// UpgradeWithSource enqueues an upgrade task for a cached item across all 4
// supported sites, recording source ("manual", "queue", or "auto") for quota
// accounting and propagating any ConflictResolutionFromContext(ctx).
func (m *Manager) UpgradeWithSource(ctx context.Context, key, source string) (Task, error) {
	if m.isMigrationBlocked() {
		return Task{}, errCacheMigrationBlocked
	}
	source = strings.TrimSpace(source)
	if source == "" {
		source = "manual"
	}
	mode := normalizeConflictResolution(ConflictResolutionFromContext(ctx))

	lowerKey := strings.ToLower(strings.TrimSpace(key))
	if !strings.HasPrefix(lowerKey, "douyin:") && !strings.HasPrefix(lowerKey, "weibo:") && !strings.HasPrefix(lowerKey, "x:") {
		if err := m.requireBiliAuth("download:upgrade"); err != nil {
			return Task{}, err
		}
	}

	meta, ok, err := m.lib.GetItem(key)
	if err != nil {
		return Task{}, err
	}
	if !ok {
		return Task{}, fmt.Errorf("download: item %s is not in local library", key)
	}

	siteID := site.ID(strings.ToLower(strings.TrimSpace(meta.Site)))
	if siteID == "" {
		siteID = site.Bilibili
	}
	switch siteID {
	case site.Bilibili:
		if err := m.requireBiliAuth("download:upgrade"); err != nil {
			return Task{}, err
		}
	case site.Douyin, site.Weibo, site.X:
		planner, hasPlanner := m.getWorkPlanner(siteID)
		if !hasPlanner {
			return Task{}, &site.Error{Site: siteID, Kind: site.ErrKindUnavailable, Message: "下载规划器尚未初始化"}
		}
		if checker, ok := planner.(SiteAuthChecker); ok {
			if err := checker.RequireAuth("download:upgrade"); err != nil {
				return Task{}, err
			}
		}
	default:
		return Task{}, &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "不支持的下载站点: " + string(siteID)}
	}

	targetID := meta.RawID
	if siteID == site.Weibo && meta.Kind == "video" && strings.HasPrefix(targetID, "1034_") {
		targetID = "1034:" + strings.TrimPrefix(targetID, "1034_")
	}

	var viaCopy *library.ItemVia
	if meta.Via != nil {
		cp := *meta.Via
		viaCopy = &cp
	}
	var planHint *WorkDownloadPlan
	if mode != "" {
		planHint = &WorkDownloadPlan{ConflictResolution: mode}
	}

	t, err := m.enqueueSingleTaskWithPlan(Task{
		Site:               string(siteID),
		Kind:               "upgrade",
		Source:             source,
		TargetID:           targetID,
		Page:               1,
		Title:              meta.Title,
		PartTitle:          "画质升级",
		Mid:                meta.Author.Mid,
		AuthorUID:          meta.Author.UID,
		AuthorName:         meta.Author.Name,
		AuthorFace:         meta.Author.Face,
		ItemKey:            meta.ItemKey,
		ItemDir:            meta.ItemDir,
		Via:                viaCopy,
		ConflictResolution: mode,
	}, planHint)
	if err != nil {
		return Task{}, err
	}
	if mode != "" {
		m.storeTaskResolutionAndPages(t.TaskID, mode, nil)
	}
	m.markManualProbeIfBackedOff(ctx, t.TaskID, t.Site)
	m.notifyWake()
	return t, nil
}

// AcquireIdleBarrier verifies that no download worker is active and no task is
// queued or running, then blocks new downloads/resumes/worker launches until
// the returned release function is invoked. Unlike holding m.mu across a
// migration, read queries and shutdown paths remain non-blocking.
func (m *Manager) AcquireIdleBarrier() (func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.migrationBlocked {
		return nil, &site.Error{Kind: site.ErrKindConflict, Message: "缓存位置迁移正在进行中"}
	}
	if len(m.activeRun) > 0 {
		return nil, &site.Error{Kind: site.ErrKindBadRequest, Message: "迁移前请等待下载任务停止写入"}
	}
	var busy int
	if err := m.db.QueryRow("SELECT COUNT(*) FROM download_tasks WHERE status IN ('running', 'queued')").Scan(&busy); err != nil {
		return nil, err
	}
	if busy > 0 {
		return nil, &site.Error{Kind: site.ErrKindBadRequest, Message: "迁移前请暂停下载任务"}
	}
	m.migrationBlocked = true
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			m.migrationBlocked = false
			m.mu.Unlock()
			m.notifyWake()
		})
	}, nil
}

// WithIdleTasks keeps cache migration from overlapping a worker that is still
// exiting after Pause, or an enqueue/start while registered files are moved.
func (m *Manager) WithIdleTasks(work func() error) error {
	release, err := m.AcquireIdleBarrier()
	if err != nil {
		return err
	}
	defer release()
	return work()
}

// Pause transitions a queued or running task to "paused".
func (m *Manager) Pause(taskID string) (Task, error) {
	m.mu.Lock()
	delete(m.initialPlans, taskID)
	m.clearTaskCachedMetadataLocked(taskID)
	delete(m.manualProbeTasks, taskID)
	if cancel, ok := m.activeRun[taskID]; ok {
		cancel()
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := m.db.Exec(`
		UPDATE download_tasks
		SET status = 'paused', pause_reason = 'user', updated_at = ?
		WHERE task_id = ? AND status IN ('queued', 'running')
	`, now, taskID)
	m.mu.Unlock()
	if err != nil {
		return Task{}, err
	}
	m.taskFaults.Delete(taskID)
	m.taskLive.Delete(taskID)
	t, _, err := m.GetTask(taskID)
	m.emitUpdate(t)
	m.notifyTaskWaiters()
	m.notifyWake()
	return t, err
}

// Resume transitions a paused, failed, or partial task back to "queued".
func (m *Manager) Resume(taskID string) (Task, error) {
	return m.resumeInternal(taskID, false, false)
}

// ResumeManualProbe transitions a paused, failed, or partial task back to "queued"
// with a one-shot in-memory manual probe mark (DEC-089) so an explicit user
// retry/continue bypasses site backoff short-circuiting and automatic-request
// guards for a single attempt.
func (m *Manager) ResumeManualProbe(taskID string) (Task, error) {
	return m.resumeInternal(taskID, true, false)
}

// CanKeepAudioTail also recognizes failures persisted by older builds.
func (t Task) CanKeepAudioTail() bool {
	return t.Site == "bilibili" && t.Kind == "video" && t.Status == "failed" &&
		strings.Contains(t.ErrorMessage, "DASH 音视频源流时长不一致") && strings.Contains(t.ErrorMessage, "音频长于视频")
}

func (m *Manager) RetryWithAudioTail(taskID string) (Task, error) {
	return m.resumeInternal(taskID, true, true)
}

func (m *Manager) resumeInternal(taskID string, manualProbe, keepAudioTail bool) (Task, error) {
	m.mu.Lock()
	if m.migrationBlocked {
		m.mu.Unlock()
		return Task{}, errCacheMigrationBlocked
	}
	var (
		currentTask   Task
		hasCurrentRow bool
	)
	if row, scanErr := scanTask(m.db.QueryRow(`SELECT`+taskSelectColumns+` FROM download_tasks WHERE task_id = ?`, taskID)); scanErr == nil {
		currentTask = row
		hasCurrentRow = true
	}
	currentStatus := currentTask.Status
	if keepAudioTail && !currentTask.CanKeepAudioTail() {
		m.mu.Unlock()
		return Task{}, fmt.Errorf("该任务已变化，请刷新后重试")
	}
	if currentStatus != "queued" {
		delete(m.initialPlans, taskID)
		m.clearTaskCachedMetadataLocked(taskID)
	}
	_, storageFault := m.taskFaults.Load(taskID)
	if storageFault {
		if cancel := m.activeRun[taskID]; cancel != nil {
			cancel()
		}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var (
		res sql.Result
		err error
	)
	prevTask := currentTask
	prunedFiles, filesChanged := pruneTaskFilesForRetry(currentTask)
	if hasCurrentRow && (filesChanged || currentStatus == "failed" || currentStatus == "partial") {
		currentTask.Files = prunedFiles
		recalculateTaskProgress(&currentTask)
		filesRaw, _ := json.Marshal(currentTask.Files)
		res, err = m.db.Exec(`
			UPDATE download_tasks
			SET status = 'queued', pause_reason = '', error_kind = '', error_message = '',
				files_json = ?, bytes_downloaded = ?, total_bytes = ?, progress = ?, updated_at = ?
			WHERE task_id = ? AND (status IN ('paused', 'failed', 'partial') OR (? AND status = 'running'))
		`, string(filesRaw), currentTask.BytesDownloaded, currentTask.TotalBytes, currentTask.Progress, now, taskID, storageFault)
	} else {
		res, err = m.db.Exec(`
			UPDATE download_tasks
			SET status = 'queued', pause_reason = '', error_kind = '', error_message = '', updated_at = ?
			WHERE task_id = ? AND (status IN ('paused', 'failed', 'partial') OR (? AND status = 'running'))
		`, now, taskID, storageFault)
	}
	if err == nil {
		n, _ := res.RowsAffected()
		if n > 0 && hasCurrentRow && filesChanged {
			if _, running := m.activeRun[taskID]; !running {
				cleanPrunedTaskPartFiles(prevTask, prunedFiles)
			} else {
				m.enqueuePendingPrunedCleanupLocked(taskID, prevTask, prunedFiles)
			}
		}
		if keepAudioTail && n > 0 {
			if m.audioTailRetries == nil {
				m.audioTailRetries = make(map[string]bool)
			}
			m.audioTailRetries[taskID] = true
		}
		if manualProbe && (n > 0 || currentStatus == "queued") {
			if m.manualProbeTasks == nil {
				m.manualProbeTasks = make(map[string]bool)
			}
			m.manualProbeTasks[taskID] = true
		} else if !manualProbe {
			delete(m.manualProbeTasks, taskID)
		}
	}
	m.mu.Unlock()
	if err != nil {
		return Task{}, err
	}
	m.taskFaults.Delete(taskID)
	m.taskLive.Delete(taskID)
	m.clearTaskOutcome(taskID)
	t, _, err := m.GetTask(taskID)
	m.emitUpdate(t)
	m.notifyTaskWaiters()
	m.notifyWake()
	return t, err
}

// Retry resets a failed, partial, or paused task to "queued" so missing files are re-fetched.
func (m *Manager) Retry(taskID string) (Task, error) {
	return m.Resume(taskID)
}

// IsAttentionTask reports whether t belongs in the "待处理" attention list:
// failed (including degraded and conflict), partial, or non-user-paused tasks.
// Explicit user pauses (pause_reason == "user") and completed/canceled tasks
// return false.
func IsAttentionTask(t Task) bool {
	if t.Status == "failed" || t.Status == "partial" {
		return true
	}
	if (t.Status == "paused" || strings.HasPrefix(t.Status, "paused_")) && strings.TrimSpace(t.PauseReason) != "user" {
		return true
	}
	return false
}

// IsDegradedTask reports whether t failed because degraded-content protection
// refused to overwrite an existing local cache.
func IsDegradedTask(t Task) bool {
	return t.Status == "failed" && strings.EqualFold(strings.TrimSpace(t.ErrorKind), "degraded")
}

// IsConflictTask reports whether t failed because a V1/V2 content conflict was
// detected and routed to the content-conflict ledger.
func IsConflictTask(t Task) bool {
	return t.Status == "failed" && strings.EqualFold(strings.TrimSpace(t.ErrorKind), "conflict")
}

// IsBatchRetryableTask reports whether t is eligible for automatic batch retry
// ("批量重试"). Unlike IsAttentionTask, it excludes failed [degraded] and
// [conflict] tasks so batch retry never blindly re-runs protected local-cache
// refusals or routed conflicts.
func IsBatchRetryableTask(t Task) bool {
	if !IsAttentionTask(t) {
		return false
	}
	if IsDegradedTask(t) || IsConflictTask(t) {
		return false
	}
	// A deterministic DASH track mismatch and an unowned destination file do
	// not become valid by being retried in a tight background loop. Keep the
	// task visible for an explicit retry after the source or local file has
	// been reviewed.
	if t.Status == "failed" && (strings.Contains(t.ErrorMessage, "DASH 音视频源流时长不一致") ||
		strings.Contains(t.ErrorMessage, "目标文件已存在且未由本任务登记")) {
		return false
	}
	return true
}

// IsRetryableTask reports whether t is an actionable failed, partial, or
// non-user-paused task shown in attention lists. For batch-retry eligibility
// (excluding [degraded] and [conflict] tasks), use IsBatchRetryableTask.
func IsRetryableTask(t Task) bool {
	return IsAttentionTask(t)
}

// BatchRetryResult summarizes a batch retry operation across actionable download tasks.
type BatchRetryResult struct {
	Retried          int      `json:"retried"`
	SkippedAuth      int      `json:"skippedAuth"`
	SkippedDuplicate int      `json:"skippedDuplicate"`
	MissingAuthSites []string `json:"missingAuthSites,omitempty"`
}

func normalizeTaskSite(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return string(site.Bilibili)
	}
	if id, ok := site.ParseID(trimmed); ok {
		return string(id)
	}
	return strings.ToLower(trimmed)
}

type taskDedupKey struct {
	site     string
	kind     string
	targetID string
	cid      int64
}

// RetryActionable re-queues all actionable failed, partial, and non-user-paused
// tasks whose normalized site is permitted in allowedSites, deduplicating by
// (site, kind, target_id, cid) against active/queued tasks and within the batch.
func (m *Manager) RetryActionable(allowedSites map[string]bool) (BatchRetryResult, error) {
	type retryCandidate struct {
		taskID       string
		site         string
		storageFault bool
	}

	m.mu.Lock()
	if m.migrationBlocked {
		m.mu.Unlock()
		return BatchRetryResult{}, errCacheMigrationBlocked
	}
	rows, err := m.db.Query(`SELECT` + taskSummarySelectColumns + `
		FROM download_tasks
		WHERE status NOT IN ('completed', 'canceled')
		ORDER BY julianday(updated_at) DESC, rowid DESC
	`)
	if err != nil {
		m.mu.Unlock()
		return BatchRetryResult{}, err
	}
	var allTasks []Task
	for rows.Next() {
		t, scanErr := scanTaskSummary(rows)
		if scanErr != nil {
			_ = rows.Close()
			m.mu.Unlock()
			return BatchRetryResult{}, scanErr
		}
		allTasks = append(allTasks, t)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		m.mu.Unlock()
		return BatchRetryResult{}, err
	}

	activeKeys := make(map[taskDedupKey]bool)
	for _, raw := range allTasks {
		eff := m.withTaskFault(raw)
		if eff.Status == "queued" || eff.Status == "running" {
			dk := taskDedupKey{
				site:     normalizeTaskSite(eff.Site),
				kind:     eff.Kind,
				targetID: eff.TargetID,
				cid:      eff.CID,
			}
			activeKeys[dk] = true
		}
	}

	var (
		res        BatchRetryResult
		missingSet = make(map[string]bool)
		candidates []retryCandidate
	)
	for _, raw := range allTasks {
		eff := m.withTaskFault(raw)
		if !IsBatchRetryableTask(eff) {
			continue
		}
		normSite := normalizeTaskSite(eff.Site)
		if !allowedSites[normSite] {
			res.SkippedAuth++
			missingSet[normSite] = true
			continue
		}
		dk := taskDedupKey{
			site:     normSite,
			kind:     eff.Kind,
			targetID: eff.TargetID,
			cid:      eff.CID,
		}
		if activeKeys[dk] {
			res.SkippedDuplicate++
			continue
		}
		activeKeys[dk] = true
		_, storageFault := m.taskFaults.Load(eff.TaskID)
		candidates = append(candidates, retryCandidate{
			taskID:       eff.TaskID,
			site:         normSite,
			storageFault: storageFault,
		})
	}
	if len(missingSet) > 0 {
		res.MissingAuthSites = make([]string, 0, len(missingSet))
		for s := range missingSet {
			res.MissingAuthSites = append(res.MissingAuthSites, s)
		}
		sort.Strings(res.MissingAuthSites)
	}

	var retriedIDs []string
	if len(candidates) > 0 {
		tx, txErr := m.db.Begin()
		if txErr != nil {
			m.mu.Unlock()
			return BatchRetryResult{}, txErr
		}
		now := time.Now().UTC().Format(time.RFC3339)
		type prunedCleanup struct {
			taskID string
			before Task
			kept   []TaskFileProgress
		}
		var updated []retryCandidate
		var toClean []prunedCleanup
		for _, cand := range candidates {
			var (
				execRes sql.Result
				execErr error
			)
			candRow, scanErr := scanTask(tx.QueryRow(`SELECT`+taskSelectColumns+` FROM download_tasks WHERE task_id = ?`, cand.taskID))
			prevRow := candRow
			prunedFiles, filesChanged := pruneTaskFilesForRetry(candRow)
			if scanErr == nil && (filesChanged || candRow.Status == "failed" || candRow.Status == "partial") {
				candRow.Files = prunedFiles
				recalculateTaskProgress(&candRow)
				filesRaw, _ := json.Marshal(candRow.Files)
				execRes, execErr = tx.Exec(`
					UPDATE download_tasks
					SET status = 'queued', pause_reason = '', error_kind = '', error_message = '',
						files_json = ?, bytes_downloaded = ?, total_bytes = ?, progress = ?, updated_at = ?
					WHERE task_id = ?
					  AND (
						status = 'partial'
						OR (status = 'failed' AND LOWER(COALESCE(TRIM(error_kind), '')) NOT IN ('degraded', 'conflict'))
						OR ((status = 'paused' OR status LIKE 'paused_%') AND COALESCE(TRIM(pause_reason), '') != 'user')
						OR (? AND status = 'running')
					  )
				`, string(filesRaw), candRow.BytesDownloaded, candRow.TotalBytes, candRow.Progress, now, cand.taskID, cand.storageFault)
			} else {
				execRes, execErr = tx.Exec(`
					UPDATE download_tasks
					SET status = 'queued', pause_reason = '', error_kind = '', error_message = '', updated_at = ?
					WHERE task_id = ?
					  AND (
						status = 'partial'
						OR (status = 'failed' AND LOWER(COALESCE(TRIM(error_kind), '')) NOT IN ('degraded', 'conflict'))
						OR ((status = 'paused' OR status LIKE 'paused_%') AND COALESCE(TRIM(pause_reason), '') != 'user')
						OR (? AND status = 'running')
					  )
				`, now, cand.taskID, cand.storageFault)
			}
			if execErr != nil {
				_ = tx.Rollback()
				m.mu.Unlock()
				return BatchRetryResult{}, execErr
			}
			if n, _ := execRes.RowsAffected(); n > 0 {
				updated = append(updated, cand)
				retriedIDs = append(retriedIDs, cand.taskID)
				if scanErr == nil && filesChanged {
					toClean = append(toClean, prunedCleanup{taskID: cand.taskID, before: prevRow, kept: prunedFiles})
				}
			}
		}
		if commitErr := tx.Commit(); commitErr != nil {
			m.mu.Unlock()
			return BatchRetryResult{}, commitErr
		}
		probedBackedOffSite := make(map[site.ID]bool)
		nowCheck := time.Now().UTC()
		for _, cand := range updated {
			if cand.storageFault {
				if cancel := m.activeRun[cand.taskID]; cancel != nil {
					cancel()
				}
			}
			delete(m.initialPlans, cand.taskID)
			m.clearTaskCachedMetadataLocked(cand.taskID)
			delete(m.manualProbeTasks, cand.taskID)
			m.taskFaults.Delete(cand.taskID)
			m.taskLive.Delete(cand.taskID)
		}
		for _, cand := range updated {
			// Batch retry limits backed-off sites to at most 1 single-shot manual probe task
			// (accounting for any already active or queued probe on that site) so retrying
			// many paused/failed tasks never bursts concurrent probes (DEC-089).
			if m.siteBackoffFn != nil {
				sid := normalizeDownloadSite(cand.site)
				if _, checked := probedBackedOffSite[sid]; !checked {
					probedBackedOffSite[sid] = m.siteHasActiveOrQueuedProbeLocked(sid)
				}
				if !probedBackedOffSite[sid] {
					if inBackoff, until := m.siteBackoffFn(sid); inBackoff && until.After(nowCheck) {
						if m.manualProbeTasks == nil {
							m.manualProbeTasks = make(map[string]bool)
						}
						m.manualProbeTasks[cand.taskID] = true
						probedBackedOffSite[sid] = true
					}
				}
			}
		}
		for _, item := range toClean {
			if _, running := m.activeRun[item.taskID]; !running {
				cleanPrunedTaskPartFiles(item.before, item.kept)
			} else {
				m.enqueuePendingPrunedCleanupLocked(item.taskID, item.before, item.kept)
			}
		}
		res.Retried = len(retriedIDs)
	}
	m.mu.Unlock()

	if len(retriedIDs) > 0 {
		m.emitBatchTasks("retry_batch", retriedIDs)
		m.notifyWake()
	}
	return res, nil
}

// Cancel stops a task, marks it "canceled", and cleans up any incomplete .part files.
func (m *Manager) Cancel(taskID string) (Task, error) {
	m.mu.Lock()
	delete(m.initialPlans, taskID)
	m.clearTaskCachedMetadataLocked(taskID)
	delete(m.manualProbeTasks, taskID)
	if cancel, ok := m.activeRun[taskID]; ok {
		cancel()
	}
	_, stillRunning := m.activeRun[taskID]
	now := time.Now().UTC().Format(time.RFC3339)
	res, err := m.db.Exec(`
		UPDATE download_tasks
		SET status = 'canceled', updated_at = ?
		WHERE task_id = ? AND status NOT IN ('completed', 'canceled')
	`, now, taskID)
	if err != nil {
		m.mu.Unlock()
		return Task{}, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		m.mu.Unlock()
		t, _, _ := m.GetTask(taskID)
		return t, fmt.Errorf("任务已结束，无需取消")
	}
	m.taskFaults.Delete(taskID)
	m.taskLive.Delete(taskID)
	t, ok, readErr := m.getTaskRowLocked(taskID)
	if !stillRunning {
		m.drainPendingPrunedCleanupsLocked(taskID)
		if readErr == nil && ok {
			cleanTaskPartFiles(t)
		}
	}
	m.mu.Unlock()
	if readErr == nil {
		m.emitUpdate(t)
	}
	m.notifyTaskWaiters()
	m.notifyWake()
	return t, readErr
}

// Remove deletes a finished task record (completed, canceled, failed or
// partial). Cached files and the library entry are never touched; a failed
// task's unfinished temporary files are cleaned like a cancel.
func (m *Manager) Remove(taskID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, running := m.activeRun[taskID]; running {
		return fmt.Errorf("任务仍在进行，请先暂停或取消")
	}
	t, ok, err := m.GetTask(taskID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	switch t.Status {
	case "completed", "canceled", "failed", "partial":
	default:
		return fmt.Errorf("只有已结束的任务可以移除")
	}
	if t.Status == "failed" || t.Status == "partial" {
		m.drainPendingPrunedCleanupsLocked(taskID)
		cleanTaskPartFiles(t)
	}
	tx, err := m.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM task_attempts WHERE task_id = ?`, taskID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM download_tasks WHERE task_id = ?`, taskID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	delete(m.initialPlans, taskID)
	m.clearTaskCachedMetadataLocked(taskID)
	delete(m.manualProbeTasks, taskID)
	delete(m.pendingPrunedCleanups, taskID)
	m.clearTaskResolutionStateLocked(taskID)
	m.taskFaults.Delete(taskID)
	m.taskLive.Delete(taskID)
	m.clearTaskOutcome(taskID)
	m.notifyMu.Lock()
	delete(m.lastNotify, taskID)
	m.notifyMu.Unlock()
	m.notifyTaskWaiters()
	return nil
}

// RemoveFinished removes every completed or canceled task record and returns the count.
func (m *Manager) RemoveFinished() (int, error) {
	m.mu.Lock()
	rows, err := m.db.Query(`SELECT task_id FROM download_tasks WHERE status IN ('completed', 'canceled')`)
	if err != nil {
		m.mu.Unlock()
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			m.mu.Unlock()
			return 0, err
		}
		ids = append(ids, id)
	}
	err = errors.Join(rows.Err(), rows.Close())
	m.mu.Unlock()
	if err != nil {
		return 0, err
	}
	for _, id := range ids {
		if err := m.Remove(id); err != nil {
			return 0, err
		}
	}
	return len(ids), nil
}

func normalizeTaskItemKeyForMatch(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "douyin:note:") {
		return "douyin:dynamic:" + lower[len("douyin:note:"):]
	}
	if strings.HasPrefix(lower, "weibo:video:") {
		return "weibo:video:" + strings.ReplaceAll(lower[len("weibo:video:"):], ":", "_")
	}
	if strings.Count(lower, ":") == 1 && !strings.HasPrefix(lower, "live:") {
		return "bilibili:" + lower
	}
	return lower
}

func expandItemKeysForMatch(itemKeys []string) map[string]bool {
	keySet := make(map[string]bool, len(itemKeys)*3)
	for _, raw := range itemKeys {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" {
			continue
		}
		lower := strings.ToLower(trimmed)
		keySet[lower] = true
		if norm := normalizeTaskItemKeyForMatch(trimmed); norm != "" {
			keySet[norm] = true
			if strings.HasPrefix(norm, "douyin:video:") {
				keySet["douyin:dynamic:"+strings.TrimPrefix(norm, "douyin:video:")] = true
			} else if strings.HasPrefix(norm, "douyin:dynamic:") {
				keySet["douyin:video:"+strings.TrimPrefix(norm, "douyin:dynamic:")] = true
			}
		}
	}
	return keySet
}

func taskMatchesItemKeySet(t Task, keySet map[string]bool) bool {
	if len(keySet) == 0 {
		return false
	}
	if ik := normalizeTaskItemKeyForMatch(t.ItemKey); ik != "" && keySet[ik] {
		return true
	}
	if strings.TrimSpace(t.TargetID) != "" {
		normSite := normalizeTaskSite(t.Site)
		normKind := strings.ToLower(strings.TrimSpace(t.Kind))
		switch normKind {
		case "upgrade", "supplement":
			normKind = "video"
		case "note":
			if normSite == "douyin" {
				normKind = "dynamic"
			}
		}
		if normKind == "video" || normKind == "dynamic" || normKind == "live" {
			derived := normalizeTaskItemKeyForMatch(library.CanonicalItemKey(normSite, normKind, t.TargetID))
			if derived != "" && keySet[derived] {
				return true
			}
		}
	}
	return false
}

func (m *Manager) deleteMatchedTasksLocked(matched []Task, statusWhereClause string) (int, error) {
	if len(matched) == 0 {
		return 0, nil
	}
	for _, t := range matched {
		if t.Status == "failed" || t.Status == "partial" {
			m.drainPendingPrunedCleanupsLocked(t.TaskID)
			cleanTaskPartFiles(t)
		}
	}
	tx, err := m.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	for _, t := range matched {
		if _, err := tx.Exec(`DELETE FROM task_attempts WHERE task_id = ?`, t.TaskID); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM download_tasks WHERE task_id = ? AND `+statusWhereClause, t.TaskID); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	m.notifyMu.Lock()
	for _, t := range matched {
		delete(m.initialPlans, t.TaskID)
		m.clearTaskCachedMetadataLocked(t.TaskID)
		delete(m.manualProbeTasks, t.TaskID)
		delete(m.pendingPrunedCleanups, t.TaskID)
		m.clearTaskResolutionStateLocked(t.TaskID)
		m.taskFaults.Delete(t.TaskID)
		m.taskLive.Delete(t.TaskID)
		m.clearTaskOutcome(t.TaskID)
		delete(m.lastNotify, t.TaskID)
	}
	m.notifyMu.Unlock()
	m.notifyTaskWaiters()
	return len(matched), nil
}

// RemoveNonActiveByItemKey removes non-active (failed, partial, canceled)
// download task records associated with itemKey without touching active
// (queued, running, paused) or completed tasks.
func (m *Manager) RemoveNonActiveByItemKey(itemKey string) (int, error) {
	return m.RemoveNonActiveByItemKeys([]string{itemKey})
}

// RemoveNonActiveByItemKeys removes non-active (failed, partial, canceled)
// download task records matching any of itemKeys without touching active
// (queued, running, paused) or completed tasks.
func (m *Manager) RemoveNonActiveByItemKeys(itemKeys []string) (int, error) {
	keySet := expandItemKeysForMatch(itemKeys)
	if len(keySet) == 0 {
		return 0, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	rows, err := m.db.Query(`SELECT` + taskSelectColumns + ` FROM download_tasks WHERE status IN ('failed', 'partial', 'canceled')`)
	if err != nil {
		return 0, err
	}
	var matched []Task
	for rows.Next() {
		t, scanErr := scanTask(rows)
		if scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		if _, running := m.activeRun[t.TaskID]; running {
			continue
		}
		if taskMatchesItemKeySet(t, keySet) {
			matched = append(matched, t)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	return m.deleteMatchedTasksLocked(matched, `status IN ('failed', 'partial', 'canceled')`)
}

// RemoveConflictTasksByItemKeys removes failed [conflict] download tasks
// associated with any of itemKeys once their content conflict has been resolved
// or auto-reconciled. Non-conflict tasks and active/running tasks are untouched.
func (m *Manager) RemoveConflictTasksByItemKeys(itemKeys []string) (int, error) {
	keySet := expandItemKeysForMatch(itemKeys)
	if len(keySet) == 0 {
		return 0, nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	rows, err := m.db.Query(`SELECT` + taskSelectColumns + ` FROM download_tasks WHERE status = 'failed' AND error_kind = 'conflict'`)
	if err != nil {
		return 0, err
	}
	var matched []Task
	for rows.Next() {
		t, scanErr := scanTask(rows)
		if scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		if _, running := m.activeRun[t.TaskID]; running {
			continue
		}
		if IsConflictTask(t) && taskMatchesItemKeySet(t, keySet) {
			matched = append(matched, t)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	return m.deleteMatchedTasksLocked(matched, `status = 'failed' AND error_kind = 'conflict'`)
}

// RemoveOrphanConflictTasks removes failed [conflict] download tasks whose
// item has no active conflict in activeKeys (for example after an earlier
// version resolved the conflict without cleaning up the failed download row).
// Non-conflict tasks and active/running tasks are never touched.
func (m *Manager) RemoveOrphanConflictTasks(activeKeys []string) (int, error) {
	activeSet := expandItemKeysForMatch(activeKeys)

	m.mu.Lock()
	defer m.mu.Unlock()
	rows, err := m.db.Query(`SELECT` + taskSelectColumns + ` FROM download_tasks WHERE status = 'failed' AND error_kind = 'conflict'`)
	if err != nil {
		return 0, err
	}
	var orphans []Task
	for rows.Next() {
		t, scanErr := scanTask(rows)
		if scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		if _, running := m.activeRun[t.TaskID]; running {
			continue
		}
		if !IsConflictTask(t) {
			continue
		}
		if !taskMatchesItemKeySet(t, activeSet) {
			orphans = append(orphans, t)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	return m.deleteMatchedTasksLocked(orphans, `status = 'failed' AND error_kind = 'conflict'`)
}

func (m *Manager) notifyWake() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *Manager) dispatchLoop(ctx context.Context, ready <-chan struct{}) {
	defer m.wg.Done()
	var (
		timer  *time.Timer
		timerC <-chan time.Time
	)
	stopTimer := func() {
		if timer != nil {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer = nil
			timerC = nil
		}
	}
	armTimer := func(wakeAt time.Time) {
		stopTimer()
		if wakeAt.IsZero() {
			return
		}
		wait := time.Until(wakeAt)
		if wait < 25*time.Millisecond {
			wait = 25 * time.Millisecond
		}
		timer = time.NewTimer(wait)
		timerC = timer.C
	}
	defer stopTimer()
	if ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
			return
		}
		if ctx.Err() != nil {
			return
		}
		armTimer(m.launchAvailableWorkers())
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-m.wakeCh:
			armTimer(m.launchAvailableWorkers())
		case <-timerC:
			timer = nil
			timerC = nil
			armTimer(m.launchAvailableWorkers())
		}
	}
}

func (m *Manager) launchAvailableWorkers() time.Time {
	var earliestBackoffWake time.Time
	for {
		m.mu.Lock()
		if m.ctx == nil || m.ctx.Err() != nil || m.migrationBlocked {
			m.mu.Unlock()
			return time.Time{}
		}
		maxConc := m.dlSettings.MaxConcurrentTasks
		if maxConc < 1 {
			maxConc = 2
		}
		if len(m.activeRun) >= maxConc {
			m.mu.Unlock()
			return earliestBackoffWake
		}

		nextTask, isManualProbe, ok, skippedWake := m.claimNextQueuedLocked()
		if !skippedWake.IsZero() && (earliestBackoffWake.IsZero() || skippedWake.Before(earliestBackoffWake)) {
			earliestBackoffWake = skippedWake
		}
		if !ok {
			m.mu.Unlock()
			return earliestBackoffWake
		}

		taskCtx, taskCancel := context.WithCancel(m.ctx)
		m.activeRun[nextTask.TaskID] = taskCancel
		m.activeSite[nextTask.TaskID] = nextTask.Site
		m.wg.Add(1)
		m.mu.Unlock()

		m.emitUpdate(nextTask)
		go func(t Task, probe bool, ctx context.Context, cancel context.CancelFunc) {
			defer m.wg.Done()
			defer cancel()
			m.runTask(ctx, t, probe)
			if hook := m.workerTeardownHook(); hook != nil {
				hook(t.TaskID)
			}
			m.finishActiveWorker(t)
		}(nextTask, isManualProbe, taskCtx, taskCancel)
	}
}

func (m *Manager) workerTeardownHook() func(taskID string) {
	m.mu.Lock()
	hook := m.testBeforeWorkerTeardown
	m.mu.Unlock()
	return hook
}

func (m *Manager) enqueuePendingPrunedCleanupLocked(taskID string, before Task, kept []TaskFileProgress) {
	if taskID == "" {
		return
	}
	if m.pendingPrunedCleanups == nil {
		m.pendingPrunedCleanups = make(map[string][]prunedTaskCleanup)
	}
	beforeCopy := before
	if len(before.Files) > 0 {
		beforeCopy.Files = append([]TaskFileProgress(nil), before.Files...)
	}
	keptCopy := append([]TaskFileProgress(nil), kept...)
	m.pendingPrunedCleanups[taskID] = append(m.pendingPrunedCleanups[taskID], prunedTaskCleanup{
		before: beforeCopy,
		kept:   keptCopy,
	})
}

func (m *Manager) drainPendingPrunedCleanupsLocked(taskID string) {
	if taskID == "" || len(m.pendingPrunedCleanups) == 0 {
		return
	}
	pending := m.pendingPrunedCleanups[taskID]
	delete(m.pendingPrunedCleanups, taskID)
	for _, item := range pending {
		cleanPrunedTaskPartFiles(item.before, item.kept)
	}
}

// finishActiveWorker runs deferred temp-file cleanup and removes t from
// activeRun atomically under m.mu so Cancel/Resume/RetryActionable cannot hit
// a check-then-act window where both the caller and the exiting worker skip
// cleanup (issue #488).
func (m *Manager) finishActiveWorker(t Task) {
	sid := normalizeDownloadSite(t.Site)
	m.mu.Lock()
	m.drainPendingPrunedCleanupsLocked(t.TaskID)
	if latest, ok, err := m.getTaskRowLocked(t.TaskID); err == nil && ok && latest.Status == "canceled" {
		cleanTaskPartFiles(latest)
	}
	delete(m.activeRun, t.TaskID)
	delete(m.activeSite, t.TaskID)
	m.slots.release(t)
	delete(m.initialPlans, t.TaskID)
	m.clearTaskCachedMetadataLocked(t.TaskID)
	if m.activeProbeSite[sid] == t.TaskID {
		delete(m.activeProbeSite, sid)
	}
	m.clearTaskResolutionStateLocked(t.TaskID)
	m.mu.Unlock()
	m.notifyTaskWaiters()
	m.notifyWake()
}

func (m *Manager) notifyManualProbeResult(siteID site.ID, err error) {
	m.mu.Lock()
	cb := m.onManualProbeResult
	m.mu.Unlock()
	if cb != nil {
		cb(siteID, err)
	}
}

func (m *Manager) runTask(ctx context.Context, t Task, isManualProbe bool) {
	if isManualProbe || t.Source == "manual" {
		ctx = site.WithManualProbe(ctx)
	} else if t.Source == "auto" || t.Source == "queue" {
		if m.skipTextMedia(t.ItemKey) {
			_, _ = m.Cancel(t.TaskID)
			return
		}
		ctx = site.WithAutomaticRequests(ctx, m.autoRequestSource())
	}
	storedMode, _ := m.taskResolutionAndPages(t.TaskID)
	if mode := effectiveConflictResolution(ctx, t.ConflictResolution, storedMode); mode != "" {
		t.ConflictResolution = mode
		ctx = WithConflictResolution(ctx, mode)
	}
	if effectiveForceOverwrite(ctx, t.Source, t.ForceOverwrite, m.taskForceOverwrite(t.TaskID)) {
		t.ForceOverwrite = true
		ctx = WithForceOverwrite(ctx)
	} else {
		t.ForceOverwrite = false
	}
	var err error
	switch site.ID(strings.ToLower(strings.TrimSpace(t.Site))) {
	case site.Bilibili:
		switch t.Kind {
		case "video":
			err = m.executeVideoTask(ctx, &t)
		case "dynamic":
			err = m.executeDynamicTask(ctx, &t)
		case "supplement":
			err = m.executeSupplementTask(ctx, &t)
		case "upgrade":
			err = m.executeUpgradeTask(ctx, &t)
		default:
			err = fmt.Errorf("unsupported download task kind %q", t.Kind)
		}
	case site.Douyin:
		err = m.executeDouyinTask(ctx, &t)
	case site.Weibo:
		err = m.executeWeiboTask(ctx, &t)
	case site.X:
		err = m.executeXTask(ctx, &t)
	default:
		err = &site.Error{
			Site:    site.ID(strings.TrimSpace(t.Site)),
			Kind:    site.ErrKindBadRequest,
			Message: fmt.Sprintf("不支持的下载站点: %q", t.Site),
		}
	}

	if ctx.Err() != nil {
		// Task was paused, canceled, or Manager stopped; preserve the state set by Pause/Cancel.
		m.notifyTaskWaiters()
		return
	}

	if err != nil {
		if errors.Is(err, ErrConflictDetected) {
			t.Status = "failed"
			t.PauseReason = ""
			t.ErrorKind = "conflict"
			t.ErrorMessage = err.Error()
			sanitizeAndRecomputeTerminalTask(&t)
			m.persistTaskProgress(t)
			m.recordTaskOutcome(t.TaskID, err)
			return
		}
		if errors.Is(err, ErrRemoteDegradedRefused) {
			t.Status = "failed"
			t.PauseReason = ""
			t.ErrorKind = "degraded"
			t.ErrorMessage = err.Error()
			sanitizeAndRecomputeTerminalTask(&t)
			m.persistTaskProgress(t)
			m.recordTaskOutcome(t.TaskID, err)
			return
		}
		m.reportSiteAutomaticError(ctx, t.Site, err)
		var netPause *networkPauseError
		if errors.As(err, &netPause) {
			t.Status = "paused"
			t.PauseReason = "network"
			t.ErrorKind = site.ErrKindNetwork
			t.ErrorMessage = netPause.Error()
			m.persistTaskProgress(t)
			m.recordTaskOutcome(t.TaskID, err)
			return
		}
		errKind := classifyDownloadError(err)
		if errKind == site.ErrKindAuthRequired {
			t.Status, t.PauseReason = "paused", "auth_required"
			t.ErrorKind = errKind
			t.ErrorMessage = "已暂停（登录已失效）：" + err.Error()
			m.persistTaskProgress(t)
			m.pauseSitePeers(t.Site, t.TaskID, "auth_required", errKind, "已暂停（登录已失效）："+err.Error())
			m.recordTaskOutcome(t.TaskID, err)
			return
		}
		// Re-enter the Watch-Later dispatch gate if the rolling budget ran out mid-page.
		if errKind == site.ErrKindQuota && site.AutomaticRequestSource(ctx) == "watchlater" && t.Kind == "video" && t.Site == string(site.Bilibili) {
			t.Status, t.PauseReason = "queued", ""
			t.ErrorKind, t.ErrorMessage = errKind, err.Error()
			// A long video's segments may exceed an entire hourly budget. Never
			// consume the next window repeatedly from segment one.
			if t.quotaDeferred {
				t.Status = "failed"
				t.ErrorMessage = "自动请求额度再次用尽，请手动重试"
				if meta, ok, _ := m.lib.GetItemMetaOnly(t.TargetID); ok && library.CanKeepLocalOnDisk(meta, t.Kind) {
					t.Status = "partial"
					t.ErrorMessage = "自动请求额度再次用尽，可手动补全或保留已下载内容"
				}
				sanitizeAndRecomputeTerminalTask(&t)
				m.capTerminalPartialProgress(&t)
			}
			m.persistTaskProgress(t)
			m.recordTaskOutcome(t.TaskID, err)
			return
		}
		if errKind == site.ErrKindQuota || errKind == site.ErrKindBackoff {
			t.Status = "paused"
			t.PauseReason = errKind
			t.ErrorKind = errKind
			t.ErrorMessage = err.Error()
			m.persistTaskProgress(t)
			peerMsg := strings.TrimSpace(err.Error())
			if peerMsg == "" {
				if errKind == site.ErrKindQuota {
					peerMsg = "本小时自动请求额度已用尽，已暂停同站点排队中的自动任务"
				} else {
					peerMsg = "站点处于退避期，等待退避结束"
				}
			}
			m.pauseSiteQueuedAutoPeers(t.Site, t.TaskID, errKind, errKind, peerMsg)
			m.recordTaskOutcome(t.TaskID, err)
			return
		}
		if (errKind == site.ErrKindUnavailable || errKind == site.ErrKindBlocked) && t.Site == string(site.Bilibili) {
			t.Status = "partial"
		}
		// Risk control or rate limit pauses this task and queued/running tasks of the same site only (data-and-cache.md §2.4).
		if errKind == site.ErrKindRiskControl || errKind == site.ErrKindRateLimited {
			t.Status = "paused"
			t.PauseReason = "risk_control"
			t.ErrorKind = errKind
			if isManualProbe {
				t.ErrorMessage = "探测仍处于风控或限流中，已保持退避：" + err.Error()
				m.notifyManualProbeResult(normalizeDownloadSite(t.Site), err)
			} else {
				t.ErrorMessage = "已暂停（风控）：" + err.Error()
				if t.Source == "manual" {
					m.notifyManualProbeResult(normalizeDownloadSite(t.Site), err)
				}
			}
			m.persistTaskProgress(t)
			msg := fmt.Sprintf("检测到站点风控或频率限制 (%s)，已自动暂停同站点排队任务: %s", errKind, err.Error())
			m.pauseSitePeers(t.Site, t.TaskID, "risk_control", errKind, msg)
			m.recordTaskOutcome(t.TaskID, err)
			return
		}
		if t.Status == "paused" {
			if t.ErrorKind == "" {
				t.ErrorKind = errKind
			}
			if t.ErrorMessage == "" {
				t.ErrorMessage = err.Error()
			}
			m.persistTaskProgress(t)
			m.recordTaskOutcome(t.TaskID, err)
			return
		}
		if t.Status != "partial" {
			t.Status = "failed"
		}
		t.ErrorKind = errKind
		t.ErrorMessage = err.Error()
		sanitizeAndRecomputeTerminalTask(&t)
		m.capTerminalPartialProgress(&t)
		m.persistTaskProgress(t)
		m.recordTaskOutcome(t.TaskID, err)
		return
	}

	prevBytes, prevTotal := t.BytesDownloaded, t.TotalBytes
	if t.Status != "partial" {
		t.Status = "completed"
		t.ErrorKind = ""
		t.ErrorMessage = ""
	}
	t.PauseReason = ""
	sanitizeAndRecomputeTerminalTask(&t)
	if t.Status == "completed" {
		if t.TotalBytes == 0 && prevTotal > 0 {
			t.BytesDownloaded, t.TotalBytes = prevBytes, prevTotal
		}
		t.Progress = 1.0
	} else {
		m.capTerminalPartialProgress(&t)
	}
	m.persistTaskProgress(t)
	m.recordTaskOutcome(t.TaskID, nil)
	if isManualProbe || t.Source == "manual" {
		m.notifyManualProbeResult(normalizeDownloadSite(t.Site), nil)
	}
}

// capTerminalPartialProgress defensively caps terminal "partial" tasks below 100%
// (0.99, matching recalculateTaskProgress) whenever failed/pending files, an error
// reason, or persisted library missing items are present.
func (m *Manager) capTerminalPartialProgress(t *Task) {
	if t == nil || t.Status != "partial" || t.Progress <= 0.99 {
		return
	}
	hasIncomplete := strings.TrimSpace(t.ErrorMessage) != "" ||
		strings.TrimSpace(t.LastError) != "" ||
		strings.TrimSpace(t.ErrorKind) != ""
	if !hasIncomplete {
		for _, f := range t.Files {
			switch f.Status {
			case "failed", "waiting", "downloading", "verifying":
				hasIncomplete = true
			}
			if hasIncomplete {
				break
			}
		}
	}
	if !hasIncomplete && m != nil && m.lib != nil && strings.TrimSpace(t.ItemKey) != "" {
		if meta, ok, err := m.lib.GetItemMetaOnly(t.ItemKey); err == nil && ok && len(meta.Missing) > 0 {
			hasIncomplete = true
		}
	}
	if hasIncomplete {
		t.Progress = 0.99
	}
}

// pauseSiteQueuedAutoPeers batch-pauses remaining queued automatic (source IN ('auto', 'queue'))
// peer tasks on siteID when a task hits ErrKindQuota or ErrKindBackoff. Manual tasks, explicit
// single-shot manual probes, already-running tasks, and other sites are left untouched.
func (m *Manager) pauseSiteQueuedAutoPeers(siteID, triggeringTaskID, pauseReason, errKind, msg string) {
	siteID = strings.ToLower(strings.TrimSpace(siteID))
	if siteID == "" {
		return
	}
	m.mu.Lock()
	whereClause := `site = ? AND status = 'queued' AND LOWER(TRIM(source)) IN ('auto', 'queue') AND task_id != ?`
	whereArgs := []any{siteID, triggeringTaskID}
	if siteID == string(site.Bilibili) {
		whereClause = `(site = ? OR site = '') AND status = 'queued' AND LOWER(TRIM(source)) IN ('auto', 'queue') AND task_id != ?`
	}
	if len(m.manualProbeTasks) > 0 {
		probeIDs := make([]string, 0, len(m.manualProbeTasks))
		for id := range m.manualProbeTasks {
			probeIDs = append(probeIDs, id)
		}
		sort.Strings(probeIDs)
		whereClause += " AND task_id NOT IN (" + strings.TrimSuffix(strings.Repeat("?,", len(probeIDs)), ",") + ")"
		for _, id := range probeIDs {
			whereArgs = append(whereArgs, id)
		}
	}
	ids, err := m.pauseTasksWhereLocked(
		pauseReason,
		errKind,
		msg,
		whereClause,
		whereArgs...,
	)
	for _, id := range ids {
		m.removeQueueOrderLocked(id)
		delete(m.initialPlans, id)
		m.clearTaskCachedMetadataLocked(id)
	}
	m.mu.Unlock()
	if err == nil && len(ids) > 0 {
		m.emitBatchTasks("pause_site", ids)
	}
	m.notifyTaskWaiters()
}

func (m *Manager) pauseSitePeers(siteID, triggeringTaskID, pauseReason, errKind, msg string) {
	siteID = strings.ToLower(strings.TrimSpace(siteID))
	if siteID == "" {
		return
	}
	m.mu.Lock()
	for id, fn := range m.activeRun {
		if id != triggeringTaskID && m.activeSite[id] == siteID {
			delete(m.initialPlans, id)
			m.clearTaskCachedMetadataLocked(id)
			fn()
		}
	}
	ids, err := m.pauseTasksWhereLocked(
		pauseReason,
		errKind,
		msg,
		`site = ? AND (status = 'queued' OR (status = 'running' AND task_id != ?))`,
		siteID, triggeringTaskID,
	)
	for _, id := range ids {
		delete(m.manualProbeTasks, id)
	}
	m.mu.Unlock()
	if err == nil {
		m.emitBatchTasks("pause_site", ids)
	}
	m.notifyTaskWaiters()
}
