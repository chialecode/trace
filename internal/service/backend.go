package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/credential"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/live"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/uistate"
	"trace.invalid/trace/internal/update"
)

// Backend coordinates all TRACE domain packages without importing any UI framework.
type Backend struct {
	textModeMu                  sync.Mutex
	loc                         appdirs.Locations
	db                          *sql.DB
	updatesDB                   *sql.DB
	settings                    *settings.Store
	uiState                     *uistate.Store
	history                     *storage.HistoryStore
	credMgr                     *credential.Manager
	cred                        *credential.Store
	douyinCred                  *credential.Store
	weiboCred                   *credential.Store
	xCred                       *credential.Store
	bili                        *bilibili.Client
	douyin                      *douyin.Client
	weibo                       *weibo.Client
	x                           *x.Client
	xLinkOnce                   sync.Once
	xLinkExp                    *xLinkExpander
	biliAdapter                 *bilibili.Adapter
	douyinAdapter               *douyin.Adapter
	weiboAdapter                *weibo.Adapter
	xAdapter                    *x.Adapter
	douyinWorkCache             *douyinWorkPlanCache
	douyinMemMu                 sync.Mutex
	douyinMemGen                uint64
	douyinFollowingSeen         map[string]map[string]bool
	douyinFollowingCursors      map[int]string
	weiboPostCache              *weiboPostPlanCache
	weiboMemMu                  sync.Mutex
	weiboMemGen                 uint64
	accountWeiboSeen            map[string]map[string]bool
	weiboFollowingSeen          map[string]map[string]bool
	weiboPreviewRT              http.RoundTripper
	weiboPreviewWrap            func(http.RoundTripper) http.RoundTripper
	weiboPreviewMu              sync.Mutex
	weiboPreviewClients         map[bool]*http.Client
	weiboPreviewTransports      map[bool]*http.Transport
	xPostCache                  *xPostPlanCache
	xMemMu                      sync.Mutex
	xMemGen                     uint64
	accountXSeen                map[string]map[string]bool
	xFollowingSeen              map[string]map[string]bool
	xFollowingCursors           map[int]string
	fullCacheUseFeatureOriginal bool
	registry                    *site.Registry
	lib                         *library.Store
	dl                          *download.Manager
	queue                       *cacheQueueManager
	conflicts                   *cacheConflictStore
	selfHeal                    *selfHealStore
	bgSelfHealMu                sync.Mutex
	bgSelfHealCancel            context.CancelFunc
	bgSwapRecoveryDone          chan struct{}
	bgSelfHealDone              chan struct{}
	subs                        *subscription.Manager
	live                        *live.Manager
	desktop                     Desktop
	events                      *eventBus
	profiles                    *profileStore
	linkMu                      sync.Mutex
	bgCtx                       context.Context
	bgCancel                    context.CancelFunc
	renewalWake                 chan struct{}
	bgMu                        sync.Mutex
	bgClosing                   bool
	bgWg                        sync.WaitGroup
	logMu                       sync.Mutex
	lastUserError               string
	lastUserErrorAt             time.Time
	settingsMu                  sync.Mutex
	syncStateMu                 sync.Mutex
	manualRecacheMu             sync.Mutex
	manualRecacheTasks          map[string]bool
	silentDismissTasks          map[string]bool
	avatarInflight              sync.Map
	avatarInflightSeq           atomic.Uint64
	avatarValidCache            sync.Map
	logPath                     string
	previewDir                  string
	maxPreviewBytes             int64
	corruptFiles                []string
	updateHistory               *update.HistoryStore
	autostartReg                AutostartRegistry
	autostartExePath            string
	autostartVersion            string
	autostartGOOS               string
	heartbeatInterval           time.Duration
	profile                     Profile
	logMirror                   io.Writer
	recentErrors                []RecentError
	startedAt                   time.Time
	remote                      *remoteLink
	cacheGate                   func() error
	frameExtractor              func(ctx context.Context, videoPath, outJPEGPath string, atSec float64) error
	transferOnce                sync.Once
	transferState               *transferJobs
	backfillSummaryMu           sync.Mutex
	backfillSummaryCache        backfillSummaryCacheEntry
	cacheMigMu                  sync.Mutex
	cacheMig                    cacheMigrationState
	conflictPrefetch            *conflictPrefetchCache
	conflictStager              *conflictStageScheduler
	wl                          *watchLaterRuntime

	// xSearchMinInterval is the extra spacing between manual search backfill
	// SearchTimeline requests (0 = xSearchBackfillMinInterval, <0 disables; tests).
	xSearchMinInterval time.Duration
	xSearchMu          sync.Mutex
	xSearchLastRequest time.Time
}

// NewBackend initializes all storage, credential, site, library, download, subscription, and live components.
var errIncompleteLocations = errors.New("service: Locations must set LogsDir, CredentialsDir and DefaultCacheDir")

func NewBackend(opts Options) (*Backend, error) {
	loc := opts.Locations
	if loc.DataDir == "" {
		var err error
		loc, err = appdirs.Resolve()
		if err != nil {
			return nil, err
		}
	}
	// Empty directories would resolve to relative paths and put logs,
	// credentials or the library into the current working directory.
	if loc.LogsDir == "" || loc.CredentialsDir == "" || loc.DefaultCacheDir == "" {
		return nil, errIncompleteLocations
	}
	if err := appdirs.EnsureDirectories(loc); err != nil {
		return nil, err
	}

	var corruptBackups []string

	// Data written by a newer TRACE is refused before anything is opened
	// or rewritten; data of an older structure is backed up before it is
	// migrated.
	if err := update.GuardHistorySchema(loc.DataDir); err != nil {
		return nil, err
	}
	allSchemas := append(append([]storage.SchemaFile(nil), storage.DataSchemas...),
		storage.SchemaFile{
			Name:    cacheQueueFileName,
			Kind:    storage.SchemaJSON,
			Current: cacheQueueSchemaVersion,
		},
		storage.SchemaFile{
			Name:    cacheConflictsFileName,
			Kind:    storage.SchemaJSON,
			Current: cacheConflictsSchemaVersion,
		},
		storage.SchemaFile{
			Name:    selfHealFileName,
			Kind:    storage.SchemaJSON,
			Current: selfHealSchemaVersion,
		},
		storage.SchemaFile{
			Name:    "companion.json",
			Kind:    storage.SchemaJSON,
			Current: 1,
		},
		storage.SchemaFile{
			Name:    watchLaterDBFileName,
			Kind:    storage.SchemaSQLite,
			Current: watchLaterDBSchemaVersion,
		},
	)
	if _, err := storage.GuardDataSchemas(loc.DataDir, allSchemas); err != nil {
		return nil, err
	}

	settingsPath := filepath.Join(loc.DataDir, "settings.json")
	setStore, setRec, setBackup, err := settings.Open(settingsPath, loc.DefaultCacheDir)
	if err != nil {
		return nil, err
	}
	if setRec && setBackup != "" {
		corruptBackups = append(corruptBackups, setBackup)
	}
	curSettings := setStore.Get()
	if opts.Profile == ProfileRemote {
		if forced, changed := remoteSettings(curSettings, loc.DefaultCacheDir); changed {
			if updated, uErr := setStore.Update(forced); uErr == nil {
				curSettings = updated
			}
		}
	}
	// Every site request follows Settings → 网络 (DEC-046 ⑤); an unusable
	// stored address falls back to the system's proxy.
	if err := site.SetProxy(curSettings.Network.ProxyMode, curSettings.Network.ProxyURL); err != nil {
		_ = site.SetProxy(site.ProxySystem, "")
	}
	if err := os.MkdirAll(curSettings.CacheDir, 0o700); err != nil {
		return nil, fmt.Errorf("service: mkdir cacheDir: %w", err)
	}

	uiStatePath := filepath.Join(loc.DataDir, "ui-state.json")
	uiStore, uiRec, uiBackup, err := uistate.Open(uiStatePath)
	if err != nil {
		return nil, err
	}
	if uiRec && uiBackup != "" {
		corruptBackups = append(corruptBackups, uiBackup)
	}

	historyPath := filepath.Join(loc.DataDir, "history.json")
	histStore, histBackup, err := storage.OpenHistory(historyPath)
	if err != nil {
		return nil, err
	}
	if histBackup != "" {
		corruptBackups = append(corruptBackups, histBackup)
	}

	// Preserve migration from legacy bilibili.dpapi to bilibili.bin before opening the multi-site manager.
	credPath := filepath.Join(loc.CredentialsDir, "bilibili.bin")
	legacyCredPath := filepath.Join(loc.CredentialsDir, "bilibili.dpapi")
	if _, err := os.Stat(credPath); os.IsNotExist(err) {
		if rawLegacy, lErr := os.ReadFile(legacyCredPath); lErr == nil {
			_ = storage.WriteFileAtomic(credPath, rawLegacy, 0o600)
		}
	}
	credMgr, credBackups, err := credential.OpenManager(loc.CredentialsDir)
	if err != nil {
		return nil, err
	}
	if len(credBackups) > 0 {
		corruptBackups = append(corruptBackups, credBackups...)
	}
	credStore := credMgr.Store(credential.SiteBilibili)
	douyinCredStore := credMgr.Store(credential.SiteDouyin)
	weiboCredStore := credMgr.Weibo()
	xCredStore := credMgr.X()

	var (
		db        *sql.DB
		updatesDB *sql.DB
		wlRT      *watchLaterRuntime
		bgCancel  context.CancelFunc
		initOK    bool
	)
	defer func() {
		if initOK {
			return
		}
		if bgCancel != nil {
			bgCancel()
		}
		if wlRT != nil {
			_ = wlRT.Stop()
		}
		if updatesDB != nil {
			_ = updatesDB.Close()
		}
		if db != nil {
			_ = db.Close()
		}
	}()

	dbPath := filepath.Join(loc.DataDir, "library.db")
	_, dbStatErr := os.Stat(dbPath)
	dbWasMissing := os.IsNotExist(dbStatErr)
	var dbRec bool
	var dbBackup string
	db, dbRec, dbBackup, err = storage.OpenSQLite(dbPath)
	if err != nil {
		return nil, err
	}
	if dbRec && dbBackup != "" {
		corruptBackups = append(corruptBackups, dbBackup)
	}
	if _, err := storage.CheckSQLiteSchema(db, "library.db", schemaVersion("library.db")); err != nil {
		return nil, err
	}

	updatesDBPath := filepath.Join(loc.DataDir, "updates.db")
	var updatesRec bool
	var updatesBackup string
	updatesDB, updatesRec, updatesBackup, err = storage.OpenSQLite(updatesDBPath)
	if err != nil {
		return nil, err
	}
	if updatesRec && updatesBackup != "" {
		corruptBackups = append(corruptBackups, updatesBackup)
	}
	if _, err := storage.CheckSQLiteSchema(updatesDB, "updates.db", schemaVersion("updates.db")); err != nil {
		return nil, err
	}

	needsRebuild := dbRec || dbWasMissing
	libStore, err := library.OpenWithOptions(db, curSettings.CacheDir, loc.DataDir, library.OpenOptions{
		DeferPendingDeletes: needsRebuild,
		DeferSwapRecovery:   true,
		StageDirProtector: func(itemDir, stageDir string) bool {
			return download.IsStageDirOwnedInDB(db, itemDir, stageDir)
		},
	})
	if err != nil {
		return nil, err
	}
	if opts.Profile == ProfileRemote {
		// On the remote, completed items are uploaded and deleted from the
		// export folder; keep their index rows so auto-cache never re-downloads them.
		libStore.SetAllowMovedFiles(true)
	}
	if node, nErr := library.LoadOrCreateNode(loc.DataDir, nodeName(opts.NodeName)); nErr == nil {
		libStore.SetNode(node)
	}

	// If SQLite was recreated or did not exist on disk before startup, scan CacheDir to rebuild index from item.json files.
	// Pending-delete cleanup was deferred on open and runs automatically only after RebuildIndex succeeds (#296).
	var (
		prunedExtraRoots   int
		pruneExtraRootsErr error
		libraryHealthy     = true
	)
	if needsRebuild {
		rep, rebuildErr := libStore.RebuildIndex()
		if len(rep.CorruptBackedUp) > 0 {
			corruptBackups = append(corruptBackups, rep.CorruptBackedUp...)
		}
		if rebuildErr != nil {
			libraryHealthy = false
		} else {
			prunedExtraRoots, pruneExtraRootsErr = libStore.PruneEmptyMigratedExtraRoots()
		}
	} else {
		prunedExtraRoots, pruneExtraRootsErr = libStore.PruneEmptyMigratedExtraRoots()
	}

	desk := opts.Desktop
	if desk == nil {
		desk = NewDefaultDesktop()
	}

	previewDir := filepath.Join(loc.DataDir, "cache", "preview")
	sweepPreviewDir(previewDir)
	_ = os.MkdirAll(previewDir, 0o700)

	evBus := newEventBus()
	var bgCtx context.Context
	bgCtx, bgCancel = context.WithCancel(context.Background())

	b := &Backend{
		profile:                     opts.Profile,
		logMirror:                   opts.LogMirror,
		startedAt:                   time.Now(),
		loc:                         loc,
		db:                          db,
		updatesDB:                   updatesDB,
		settings:                    setStore,
		uiState:                     uiStore,
		history:                     histStore,
		credMgr:                     credMgr,
		cred:                        credStore,
		douyinCred:                  douyinCredStore,
		weiboCred:                   weiboCredStore,
		xCred:                       xCredStore,
		douyinWorkCache:             newDouyinWorkPlanCache(nil),
		douyinFollowingSeen:         make(map[string]map[string]bool),
		douyinFollowingCursors:      make(map[int]string),
		weiboPostCache:              newWeiboPostPlanCache(nil),
		accountWeiboSeen:            make(map[string]map[string]bool),
		weiboFollowingSeen:          make(map[string]map[string]bool),
		xPostCache:                  newXPostPlanCache(nil),
		accountXSeen:                make(map[string]map[string]bool),
		xFollowingSeen:              make(map[string]map[string]bool),
		xFollowingCursors:           make(map[int]string),
		fullCacheUseFeatureOriginal: opts.FullCacheUseFeatureOriginal,
		lib:                         libStore,
		desktop:                     desk,
		events:                      evBus,
		bgCtx:                       bgCtx,
		bgCancel:                    bgCancel,
		renewalWake:                 make(chan struct{}, 1),
		remote:                      &remoteLink{},
		logPath:                     filepath.Join(loc.LogsDir, "trace.log"),
		previewDir:                  previewDir,
		maxPreviewBytes:             maxPreviewMediaBytes,
		corruptFiles:                corruptBackups,
		autostartReg:                opts.AutostartRegistry,
		autostartExePath:            opts.AutostartExePath,
		autostartVersion:            opts.AutostartVersion,
		autostartGOOS:               opts.AutostartGOOS,
		heartbeatInterval:           opts.HeartbeatInterval,
		frameExtractor:              opts.FrameExtractor,
	}
	if err := b.initUpdateHistory(opts); err != nil {
		return nil, err
	}
	if prunedExtraRoots > 0 {
		b.logInfo(fmt.Sprintf("pruned %d empty migrated library root(s)", prunedExtraRoots))
	}
	if pruneExtraRootsErr != nil {
		b.logError("PruneEmptyMigratedExtraRoots", pruneExtraRootsErr)
	}

	biliOpts := opts.BilibiliOpts
	biliOpts.CredStore = credStore
	biliClient := bilibili.NewClient(biliOpts)
	biliAdapter := bilibili.NewAdapter(biliClient)

	dyOpts := opts.DouyinOpts
	dyOpts.CredStore = douyinCredStore
	if strings.TrimSpace(dyOpts.WebID) == "" && douyinCredStore != nil {
		if persistedWebID, wErr := douyinCredStore.EnsureDouyinWebID(douyin.GenerateWebID); wErr == nil && persistedWebID != "" {
			dyOpts.WebID = persistedWebID
		}
	}
	if dyOpts.PreferredCodec == nil {
		dyOpts.PreferredCodec = b.preferredDouyinCodec
	}
	dyClient := douyin.NewClient(dyOpts)
	dyAdapter := douyin.NewAdapter(dyClient)

	wbOpts := opts.WeiboOpts
	wbOpts.CredStore = weiboCredStore
	if wbOpts.PreferredCodec == nil {
		wbOpts.PreferredCodec = b.preferredWeiboCodec
	}
	if wbOpts.ImageURLRewriter == nil {
		wbOpts.ImageURLRewriter = b.rewriteWeiboImageURL
	}
	wbClient := weibo.NewClient(wbOpts)
	wbAdapter := weibo.NewAdapter(wbClient)

	xOpts := opts.XOpts
	xOpts.CredStore = xCredStore
	xClient := x.NewClient(xOpts)
	xAdapter := x.NewAdapter(xClient)

	b.bili = biliClient
	b.douyin = dyClient
	b.weibo = wbClient
	b.x = xClient
	b.weiboPreviewRT = wbOpts.Transport
	b.weiboPreviewWrap = wbOpts.WrapTransport
	b.biliAdapter = biliAdapter
	b.douyinAdapter = dyAdapter
	b.weiboAdapter = wbAdapter
	b.xAdapter = xAdapter
	dyAdapter.SetOnListWorksFetched(func(works []douyin.WorkDetail) {
		if b.douyinWorkCache == nil || len(works) == 0 {
			return
		}
		codec := b.preferredDouyinCodec()
		for i := range works {
			b.douyinWorkCache.put(&works[i], codec)
		}
	})
	wbAdapter.SetOnListPostsFetched(func(posts []weibo.Post) {
		if b.weiboPostCache == nil || len(posts) == 0 {
			return
		}
		codec := b.preferredWeiboCodec()
		maxRes := b.currentWeiboMaxResolution()
		removeWM := b.weiboRemoveWatermarkEnabled()
		for i := range posts {
			b.weiboPostCache.put(&posts[i], codec, maxRes, removeWM)
		}
	})
	xAdapter.SetOnListPostsFetched(func(posts []x.Post) {
		if b.xPostCache == nil || len(posts) == 0 {
			return
		}
		for i := range posts {
			b.xPostCache.put(&posts[i], false)
		}
	})
	b.registry = site.NewRegistry(biliAdapter, dyAdapter, wbAdapter, xAdapter)

	taskLog := newTaskStatusLog()
	dlMgr, err := download.NewManager(db, libStore, biliClient, curSettings.Download, func(t download.Task) {
		if taskLog.changed(t.TaskID, t.Status) {
			b.logInfo(b.formatDownloadTaskTransitionLog(t))
		}
		b.reconcileManualTaskCompletion(t)
		message := t.TaskID + ":" + t.Status
		if t.ErrorKind == "storage" {
			message += ":storage"
		}
		evBus.PublishSite(EventTaskUpdated, t.Site, message)
		if t.Status == "completed" || t.Status == "partial" {
			evBus.PublishSite(EventLibraryChanged, t.Site, t.ItemKey)
		}
		if b.queue != nil {
			b.queue.onDownloadUpdated(t.Site)
		}
		if b.wl != nil && b.wl.dl != nil && (t.Status == "completed" || t.Status == "failed" || t.Status == "canceled" || t.Status == "partial" || t.Status == "paused") {
			b.wl.dl.Wake()
		}
	})
	if err != nil {
		return nil, err
	}
	b.dl = dlMgr
	dlMgr.SetOnTaskBatchUpdate(func(action string, tasks []download.Task) {
		if len(tasks) == 0 {
			return
		}
		var firstSite string
		singleSite := true
		seenSites := make(map[string]struct{}, 4)
		for _, t := range tasks {
			taskLog.changed(t.TaskID, t.Status)
			if t.Site != "" {
				seenSites[t.Site] = struct{}{}
				if firstSite == "" {
					firstSite = t.Site
				} else if firstSite != t.Site {
					singleSite = false
				}
			}
		}
		b.logInfo(fmt.Sprintf("download batch %s: %d tasks", action, len(tasks)))
		msg := "batch:" + action + ":" + strconv.Itoa(len(tasks))
		if action == "retry_batch" {
			msg = "retried:all"
		}
		if singleSite && firstSite != "" && action != "retry_batch" {
			evBus.PublishSite(EventTaskUpdated, firstSite, msg)
		} else {
			evBus.Publish(EventTaskUpdated, msg)
		}
		if b.queue != nil {
			for s := range seenSites {
				b.queue.onDownloadUpdated(s)
			}
		}
	})
	dlMgr.RegisterWorkPlanner(&douyinWorkPlanner{backend: b})
	dlMgr.RegisterWorkPlanner(&weiboWorkPlanner{backend: b})
	dlMgr.RegisterWorkPlanner(&xWorkPlanner{backend: b})

	subsPath := filepath.Join(loc.DataDir, "subscriptions.json")
	subMgr, err := subscription.NewManagerWithUpdatesDB(db, updatesDB, subsPath, libStore, dlMgr, biliClient, curSettings.Subscription, func(sum subscription.CheckSummary) {
		if sum.FinishedAt == "" {
			evBus.Publish(EventSubscriptionChecked, fmt.Sprintf("progress:%d/%d", sum.CheckedCreators, sum.TotalCreators))
			return
		}
		b.logInfo(fmt.Sprintf("subscription check finished: creators=%d newVideos=%d newDynamics=%d", sum.CheckedCreators, sum.NewVideos, sum.NewDynamics))
		evBus.Publish(EventSubscriptionChecked, fmt.Sprintf("checked=%d", sum.CheckedCreators))
	})
	if err != nil {
		return nil, err
	}
	b.subs = subMgr
	if opts.CacheQueueClock != nil {
		subMgr.SetNowFunc(opts.CacheQueueClock.Now)
	}
	queuePath := filepath.Join(loc.DataDir, cacheQueueFileName)
	queueMgr, queueLoadBackup, err := newCacheQueueManager(b, queuePath, opts.CacheQueueClock, opts.CacheQueueRand, opts.CacheQueuePacing)
	if err != nil {
		return nil, err
	}
	if queueLoadBackup != "" {
		b.corruptFiles = append(b.corruptFiles, queueLoadBackup)
	}
	b.queue = queueMgr
	dlMgr.SetTextCheck(subMgr.IsTextTarget)
	dlMgr.SetNowFunc(b.currentQualityRecheckNow)
	b.applySitePoliciesLocked(nil, curSettings.SitePolicies, true, &opts)
	selfHealPath := filepath.Join(loc.DataDir, selfHealFileName)
	selfHeal, selfHealBackup, shErr := newSelfHealStore(b, selfHealPath, opts.CacheQueueClock)
	if shErr != nil {
		return nil, shErr
	}
	if selfHealBackup != "" {
		b.corruptFiles = append(b.corruptFiles, selfHealBackup)
	}
	b.selfHeal = selfHeal
	dlMgr.SetQuarantineNoticeHandler(b.recordDownloadQuarantineNotice)
	if opts.Profile != ProfileRemote {
		conflictsPath := filepath.Join(loc.DataDir, cacheConflictsFileName)
		conflictStore, conflictBackup, cErr := newCacheConflictStore(b, conflictsPath, opts.CacheQueueClock)
		if cErr != nil {
			return nil, cErr
		}
		if conflictBackup != "" {
			b.corruptFiles = append(b.corruptFiles, conflictBackup)
		}
		b.conflicts = conflictStore
		b.conflictPrefetch = newConflictPrefetchCache(opts.CacheQueueClock)
		b.conflictStager = newConflictStageScheduler(b, opts.CacheQueueClock)
		b.reconcileLegacyInlineURLConflicts()
		b.reconcileOrphanConflictTasks()
		dlMgr.SetConflictHandler(b.recordDownloadConflictNotice)
	}
	// Every table of both databases now has the layout of this build.
	if err := storage.StampSQLiteSchema(db, schemaVersion("library.db")); err != nil {
		return nil, err
	}
	if err := storage.StampSQLiteSchema(updatesDB, schemaVersion("updates.db")); err != nil {
		return nil, err
	}

	liveMgr := live.NewManager(libStore, subMgr, biliClient, curSettings.Live, func(n live.Notification) {
		nSite := firstNonEmpty(n.Site, string(site.Bilibili))
		roomLabel := firstNonEmpty(n.RoomIDStr, strconv.FormatInt(n.RoomID, 10))
		b.logInfo(fmt.Sprintf("live started: site=%s room=%s uname=%s", nSite, roomLabel, n.Uname))
		evBus.PublishSite(EventLiveUpdated, nSite, "live:"+roomLabel)
	}, func(st live.RoomState) {
		stSite := firstNonEmpty(st.Site, string(site.Bilibili))
		roomLabel := firstNonEmpty(st.RoomKey, strconv.FormatInt(st.RoomID, 10))
		evBus.PublishSite(EventLiveUpdated, stSite, fmt.Sprintf("room:%s:%d", roomLabel, st.LiveStatus))
	})
	liveMgr.RegisterSiteProvider(dyAdapter)
	liveMgr.SetSiteBackoffChecker(func(siteID site.ID) (bool, time.Time) {
		return subMgr.IsSiteLiveInBackoff(string(siteID))
	})
	dlMgr.SetSiteBackoffChecker(func(siteID site.ID) (bool, time.Time) {
		return subMgr.IsSiteInBackoff(string(siteID))
	})
	dlMgr.SetManualProbeResultHandler(func(siteID site.ID, err error) {
		if err == nil {
			b.onManualSiteRequestSuccess(siteID)
			return
		}
		k := site.KindOf(err)
		if k == site.ErrKindRiskControl || k == site.ErrKindRateLimited {
			b.recordManualSiteProbeFailure(siteID, err)
		}
	})
	subMgr.SetOnBackoffCleared(func(siteID site.ID) {
		b.logInfo(fmt.Sprintf("backoff.cleared site=%s", siteID))
		if siteID == site.X && b.x != nil {
			b.x.ClearRateLimits()
		}
		if b.dl != nil {
			b.dl.Wake()
		}
		if b.queue != nil {
			b.queue.onSiteBackoffCleared(siteID)
		}
		if b.conflictStager != nil {
			b.conflictStager.NotifySite(siteID)
		}
		if b.wl != nil {
			b.wl.onBackoffCleared(siteID)
		}
		if b.events != nil {
			b.events.PublishSite(EventSubscriptionChecked, string(siteID), "backoff_cleared")
		}
	})
	liveMgr.SetWebRIDSyncFunc(func(siteID site.ID, uid, webRID string, _ bool) {
		if siteID == site.Douyin && uid != "" {
			_ = subMgr.UpdateAccountWebRID(string(site.Douyin), uid, webRID)
		}
	})
	dlMgr.SetLogFunc(func(level, msg string) {
		switch level {
		case "ERROR":
			b.writeLogLine("ERROR", msg)
		case "WARN":
			b.writeLogLine("WARN", msg)
		default:
			b.writeLogLine("INFO", msg)
		}
	})
	liveMgr.SetLogFunc(func(level, msg string) {
		switch level {
		case "ERROR":
			b.writeLogLine("ERROR", msg)
		case "WARN":
			b.writeLogLine("WARN", msg)
		default:
			b.writeLogLine("INFO", msg)
		}
	})
	if loc.DataDir != "" {
		liveMgr.SetStagingRoot(live.LiveStagingRoot(loc.DataDir))
		liveMgr.SetStagingSweepAllowed(libraryHealthy)
		libStore.OnDeleted(func(meta library.ItemMetadata, deleteFiles bool) {
			if deleteFiles && meta.Kind == "live" {
				liveMgr.CleanupStagingForItem(meta.ItemKey)
			}
		})
	}
	b.live = liveMgr

	if opts.Profile != ProfileRemote {
		var wlCorrupt []string
		wlRT, wlCorrupt, err = newWatchLaterRuntime(b, opts)
		if err != nil {
			return nil, err
		}
		if len(wlCorrupt) > 0 {
			b.corruptFiles = append(b.corruptFiles, wlCorrupt...)
		}
		b.wl = wlRT
	}

	biliClient.SetAccountReplacingHandler(func() {
		b.pauseSiteActiveWorkAsync(site.Bilibili, "auth_required", "哔哩哔哩登录账号已变更，任务已暂停")
	})
	biliClient.SetAutomaticRequestHandlersFor(
		func(source string) error {
			return b.siteAutomaticRequestAllowedFor(site.Bilibili, source)
		},
		func(source, kind string) {
			if source == "cache_queue" && kind == site.ErrKindRiskControl && b.queue != nil && b.queue.isRunningSiteBackfill(site.Bilibili) {
				return
			}
			subMgr.RecordSiteAutomaticStopFor(string(site.Bilibili), source, kind)
		},
	)
	dyClient.SetAutomaticRequestHandlers(
		func(_ context.Context, source string, _ string) error {
			return b.siteAutomaticRequestAllowedFor(site.Douyin, source)
		},
		func(source string, err error) {
			kind := site.KindOf(err)
			if source == "cache_queue" && kind == site.ErrKindRiskControl && b.queue != nil && b.queue.isRunningSiteBackfill(site.Douyin) {
				return
			}
			subMgr.RecordSiteAutomaticStopFor(string(site.Douyin), source, kind)
		},
	)
	wbClient.SetAutomaticRequestHandlers(
		func(_ context.Context, source string, _ string) error {
			return b.siteAutomaticRequestAllowedFor(site.Weibo, source)
		},
		func(source string, err error) {
			kind := site.KindOf(err)
			if source == "cache_queue" && kind == site.ErrKindRiskControl && b.queue != nil && b.queue.isRunningSiteBackfill(site.Weibo) {
				return
			}
			subMgr.RecordSiteAutomaticStopFor(string(site.Weibo), source, kind)
		},
	)
	xClient.SetAutomaticRequestHandlers(
		func(_ context.Context, source string, _ string) error {
			return b.siteAutomaticRequestAllowedFor(site.X, source)
		},
		func(source string, err error) {
			if source == x.AutomaticSourceLinkExpand {
				// A t.co page without a redirect or a network blip says nothing
				// about X's health; only site refusals stop X automatic work.
				switch site.KindOf(err) {
				case site.ErrKindRateLimited, site.ErrKindRiskControl, site.ErrKindAuthRequired:
				default:
					return
				}
			}
			b.recordXAutomaticStop(err)
		},
	)
	userCT0Handler := opts.XOpts.OnCT0Updated
	xClient.SetCT0UpdatedHandler(func(newCT0 string) {
		b.logInfo("x ct0 synced")
		if userCT0Handler != nil {
			userCT0Handler(newCT0)
		}
	})
	subMgr.RegisterFetcher(dyAdapter)
	subMgr.RegisterFetcher(wbAdapter)
	subMgr.RegisterFetcher(xAdapter)
	subMgr.SetSiteAuthCheck(func(siteID site.ID) bool {
		return b.credMgr.HasActiveCredential(string(siteID))
	})
	subMgr.SetPreAutoCacheAdopt(func(ctx context.Context, siteID, kind, rawID string) bool {
		return b.TryAdoptWatchLaterForMain(ctx, library.CanonicalItemKey(siteID, kind, rawID), nil)
	})
	subMgr.RegisterAutoCacheEnqueuer(site.Douyin, func(ctx context.Context, item subscription.UpdateItem) (string, error) {
		if b.TryAdoptWatchLaterForMain(ctx, library.CanonicalItemKey(string(site.Douyin), "video", item.DynID), nil) ||
			b.TryAdoptWatchLaterForMain(ctx, library.CanonicalItemKey(string(site.Douyin), "dynamic", item.DynID), nil) {
			return "", nil
		}
		// The update came from the subscribed account's works list: a
		// co-creation by someone else goes to that account's folder.
		t, err := b.enqueueDouyinWorkWithSource(ctx, item.DynID, "auto", item.UID, b.subscribedAccountName(site.Douyin, item.UID))
		return t.TaskID, err
	})
	subMgr.RegisterAutoCacheEnqueuer(site.Weibo, func(ctx context.Context, item subscription.UpdateItem) (string, error) {
		var via *library.ItemVia
		if strings.EqualFold(strings.TrimSpace(item.Type), weibo.RuleTypeForward) {
			via = &library.ItemVia{
				Reason:    library.ViaForward,
				Site:      string(site.Weibo),
				UID:       strings.TrimSpace(item.UID),
				Name:      b.subscribedAccountName(site.Weibo, item.UID),
				DynamicID: strings.TrimSpace(item.DynID),
			}
		}
		if b.TryAdoptWatchLaterForMain(ctx, library.CanonicalItemKey(string(site.Weibo), "dynamic", item.DynID), via) {
			return "", nil
		}
		t, err := b.enqueueWeiboPostWithSource(ctx, item.DynID, "auto", via, nil)
		return t.TaskID, err
	})
	subMgr.RegisterAutoCacheEnqueuer(site.X, func(ctx context.Context, item subscription.UpdateItem) (string, error) {
		var via *library.ItemVia
		if strings.EqualFold(strings.TrimSpace(item.Type), x.RuleTypeForward) || isXQuoteUpdateSnapshot(item.Snapshot) {
			via = &library.ItemVia{
				Reason:    library.ViaForward,
				Site:      string(site.X),
				UID:       strings.TrimSpace(item.UID),
				Name:      b.subscribedAccountName(site.X, item.UID),
				DynamicID: strings.TrimSpace(item.DynID),
			}
		}
		if b.TryAdoptWatchLaterForMain(ctx, library.CanonicalItemKey(string(site.X), "dynamic", item.DynID), via) {
			return "", nil
		}
		t, err := b.enqueueXPostWithSource(ctx, item.DynID, "auto", via, nil)
		return t.TaskID, err
	})
	if opts.Profile != ProfileRemote {
		subMgr.SetOnAuthorAvatar(b.rememberAccountAvatar)
	} else {
		// No new cache task starts while the export folder is almost full
		// (remote.md §6.2); the remote has no avatars or recent parses.
		subMgr.SetAutoCacheGate(b.remoteCacheGate)
	}
	subMgr.SetOnLiveHint(func(acc subscription.AccountRef, roomID string, webRID string) {
		if strings.EqualFold(acc.Site, string(site.Douyin)) {
			liveMgr.ObserveAccountLiveHint(site.Douyin, acc.UID, webRID, roomID)
			if webRID != "" {
				_ = subMgr.UpdateAccountWebRID(acc.Site, acc.UID, webRID)
			}
		}
	})
	subMgr.SetLiveCheck(func(ctx context.Context, uids []int64) error {
		_, err := liveMgr.RefreshForAccounts(ctx, uids)
		return err
	})
	subMgr.SetSiteLiveCheck(func(ctx context.Context, accounts []subscription.AccountRef) error {
		keys := make([]string, 0, len(accounts))
		for _, acc := range accounts {
			if k := formatAccountKey(site.ID(acc.Site), acc.UID); k != "" {
				keys = append(keys, k)
			}
		}
		_, err := b.LiveStatuses(ctx, keys)
		return err
	})
	biliClient.SetAuthExpiredHandler(func() {
		b.pauseSiteActiveWorkAsync(site.Bilibili, "auth_required", "哔哩哔哩登录已失效，任务已暂停")
		evBus.PublishSite(EventAccountChanged, string(site.Bilibili), "expired")
	})
	dyClient.SetAuthExpiredHandler(func(reason string) {
		msg := firstNonEmpty(reason, "抖音登录已失效，任务已暂停")
		b.clearDouyinMemoryCaches()
		b.pauseSiteActiveWorkAsync(site.Douyin, "auth_required", msg)
		evBus.PublishSite(EventAccountChanged, string(site.Douyin), "expired")
	})
	wbClient.SetAuthExpiredHandler(func(reason string) {
		msg := firstNonEmpty(reason, "微博登录已失效，任务已暂停")
		b.clearWeiboMemoryCaches()
		b.pauseSiteActiveWorkAsync(site.Weibo, "auth_required", msg)
		evBus.PublishSite(EventAccountChanged, string(site.Weibo), "expired")
	})
	xClient.SetAuthExpiredHandler(func(reason string) {
		msg := firstNonEmpty(reason, "X 登录已失效，任务已暂停")
		b.clearXMemoryCaches()
		b.pauseSiteActiveWorkAsync(site.X, "auth_required", msg)
		evBus.PublishSite(EventAccountChanged, string(site.X), "expired")
	})

	build := appdirs.BuildInfo()
	b.logInfo(fmt.Sprintf("backend initialized: app=%s version=%s commit=%s built=%s mode=%s channel=%s", loc.AppName, build.Version, firstNonEmpty(build.Commit, "-"), firstNonEmpty(build.BuildTime, "-"), loc.Mode, loc.Channel))

	if opts.Profile != ProfileRemote {
		b.profiles = openProfileStore(loc.DataDir)
	}
	swapRecoveryReady := make(chan struct{})
	if !opts.DisableBgWorkers {
		// Pause leftover tasks in SQLite (<1ms) and gate ONLY download worker
		// dispatch on background Phase 1 swap-dir recovery. Start liveMgr
		// immediately so live recordings never wait on library disk scans or
		// one-time stock self-heal migrations.
		if err := dlMgr.StartWithGate(bgCtx, swapRecoveryReady); err != nil {
			return nil, err
		}
		liveMgr.Start(bgCtx)
		subMgr.Start(bgCtx)
		if opts.Profile != ProfileRemote {
			// The remote never renews (Cookies are renewed only by the
			// desktop, DEC-062 ③) and never runs 全部缓存 (remote.md §4).
			queueMgr.Start(bgCtx)
			if b.conflictStager != nil {
				b.conflictStager.StartWithGate(bgCtx, swapRecoveryReady)
			}
			if b.wl != nil {
				if err := b.wl.Start(bgCtx); err != nil {
					return nil, err
				}
			}
			b.pruneAccountAvatars()
			b.bgWg.Add(1)
			go b.runRenewalLoop(bgCtx)
			b.bgWg.Add(1)
			go b.runFullCacheLoop(bgCtx)
			b.bgWg.Add(1)
			go b.runRemoteCookieRetry(bgCtx)
			b.bgWg.Add(1)
			go b.runRuntimeHeartbeat(bgCtx)
			if b.profiles != nil {
				b.goBg(b.runProfileSync)
			}
		}
		b.repairPlaceholderAuthorNamesAsync()
		b.bgWg.Add(1)
		go func() { defer b.bgWg.Done(); _, _ = b.BootstrapAuth(bgCtx) }()
	}

	// Launch cancellable background startup self-heal:
	//   Phase 1: interrupted swap-dir recovery (.trace-prev-* / .trace-stage-*),
	//            closing swapRecoveryReady once finished to unblock dlMgr dispatch.
	//   Phase 2: one-time offline stock metadata heals and combined single-pass
	//            stock hash audit (skips live items, holds per-item dl.LockItem).
	// Neither phase ever blocks NewBackend(), UI/tray startup, or liveMgr.Start().
	b.startBackgroundStartupSelfHeal(swapRecoveryReady)

	initOK = true
	return b, nil
}

func schemaVersion(name string) int {
	if sf, ok := storage.SchemaFor(name); ok {
		return sf.Current
	}
	return 1
}

// goBg spawns a tracked background goroutine bound to b.bgCtx.
// Returns false without spawning once Close has begun.
func (b *Backend) goBg(fn func(ctx context.Context)) bool {
	b.bgMu.Lock()
	if b.bgClosing || b.bgCtx == nil || b.bgCtx.Err() != nil {
		b.bgMu.Unlock()
		return false
	}
	b.bgWg.Add(1)
	ctx := b.bgCtx
	b.bgMu.Unlock()
	go func() {
		defer b.bgWg.Done()
		fn(ctx)
	}()
	return true
}

// pauseSiteActiveWork pauses active download tasks, cache queues, and stops active
// live recordings belonging ONLY to targetSite, leaving other sites untouched.
func (b *Backend) pauseSiteActiveWork(targetSite site.ID, reasonCode, reasonMsg string) {
	b.pauseConflictPreCacheForSite(targetSite)
	if b.dl != nil {
		b.dl.PauseForSite(targetSite, reasonCode, reasonMsg)
	}
	if b.queue != nil {
		b.queue.pauseForSite(targetSite, reasonCode, reasonMsg)
	}
	if b.live != nil {
		b.live.StopForSite(targetSite, reasonCode)
	}
	if b.wl != nil {
		b.wl.pauseForSite(targetSite, reasonCode, reasonMsg)
	}
}

// pauseSiteActiveWorkAsync pauses downloads and cache queues synchronously, and
// stops active live recordings for targetSite asynchronously on a tracked goroutine.
// Used from site client callbacks (auth expiry / account replacement) where the
// caller may hold a site client lock or run on a recording goroutine itself.
func (b *Backend) pauseSiteActiveWorkAsync(targetSite site.ID, reasonCode, reasonMsg string) {
	b.pauseConflictPreCacheForSite(targetSite)
	if b.dl != nil {
		b.dl.PauseForSite(targetSite, reasonCode, reasonMsg)
	}
	if b.queue != nil {
		b.queue.pauseForSite(targetSite, reasonCode, reasonMsg)
	}
	if b.wl != nil {
		b.wl.pauseForSite(targetSite, reasonCode, reasonMsg)
	}
	if b.live != nil {
		liveMgr := b.live
		b.goBg(func(context.Context) {
			liveMgr.StopForSite(targetSite, reasonCode)
		})
	}
}

// Close stops background workers, removes temporary media previews, and closes SQLite databases.
func (b *Backend) Close() error {
	b.bgMu.Lock()
	b.bgClosing = true
	b.bgMu.Unlock()
	if b.bgCancel != nil {
		b.bgCancel()
	}
	b.bgWg.Wait()
	if b.live != nil {
		b.live.Stop()
	}
	if b.queue != nil {
		b.queue.Stop()
	}
	if b.conflictStager != nil {
		b.conflictStager.Stop()
	}
	if b.conflictPrefetch != nil {
		b.conflictPrefetch.ClearAll()
	}
	if b.subs != nil {
		b.subs.Stop()
	}
	if b.dl != nil {
		b.dl.Stop()
	}
	if b.remote != nil {
		b.remote.closeClient()
	}
	b.closeWeiboPreviewHTTPClients()
	if b.previewDir != "" {
		_ = os.RemoveAll(b.previewDir)
	}
	var errs []error
	if b.wl != nil {
		if err := b.wl.Stop(); err != nil {
			errs = append(errs, err)
		}
	}
	if b.updatesDB != nil {
		if err := b.updatesDB.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if b.db != nil {
		if err := b.db.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// SubscribeEvents registers an event listener and returns an unsubscribe function.
func (b *Backend) SubscribeEvents(fn func(Event)) func() {
	return b.events.Subscribe(fn)
}

// Locations returns the resolved runtime directories.
func (b *Backend) Locations() appdirs.Locations {
	return b.loc
}

// Desktop returns the configured OS desktop shell adapter.
func (b *Backend) Desktop() Desktop {
	return b.desktop
}

// BilibiliClient returns the underlying Bilibili site client.
func (b *Backend) BilibiliClient() *bilibili.Client {
	return b.bili
}

// DouyinClient returns the underlying Douyin site client.
func (b *Backend) DouyinClient() *douyin.Client {
	return b.douyin
}

// WeiboClient returns the underlying Weibo site client.
func (b *Backend) WeiboClient() *weibo.Client {
	return b.weibo
}

// XClient returns the underlying X site client.
func (b *Backend) XClient() *x.Client {
	return b.x
}

func (b *Backend) recordXAutomaticStop(err error) {
	if b == nil || b.subs == nil || err == nil {
		return
	}
	if subscription.IsLocalRateLimitError(err) {
		return
	}
	if b.x != nil {
		b.x.ClearProfileCache()
	}
	kind := site.KindOf(err)
	if until := extractManualProbeResetAt(site.X, kind, err); !until.IsZero() {
		b.subs.RecordSiteAutomaticStopUntil(string(site.X), kind, until)
		return
	}
	b.subs.RecordSiteAutomaticStop(string(site.X), kind)
}

func extractManualProbeResetAt(sid site.ID, kind string, err error) time.Time {
	if kind != site.ErrKindRateLimited || err == nil {
		return time.Time{}
	}
	if sid == site.X {
		if rl, ok := x.RateLimitDetails(err); ok {
			if !rl.BlockedUntil.IsZero() {
				return rl.BlockedUntil
			}
			if !rl.ResetAt.IsZero() {
				return rl.ResetAt
			}
		}
	}
	return subscription.ExtractRateLimitResetAt(err)
}

func wrapStillInBackoffProbeError(sid site.ID, kind string, err error) error {
	if err == nil {
		return nil
	}
	prefix := "探测仍处于风控中，已保持退避："
	if kind == site.ErrKindRateLimited {
		prefix = "探测仍处于限流中，已保持退避："
	}
	msg := strings.TrimSpace(err.Error())
	if strings.HasPrefix(msg, "探测仍处于") {
		return err
	}
	return &site.Error{
		Site:    sid,
		Kind:    kind,
		Message: prefix + msg,
		Err:     err,
	}
}

func (b *Backend) manualProbeContext(ctx context.Context) context.Context {
	if site.AutomaticRequestSource(ctx) != "" {
		return ctx
	}
	return site.WithManualProbe(ctx)
}

func (b *Backend) onManualSiteRequestSuccess(sid site.ID) {
	if b == nil || b.subs == nil || !sid.Valid() {
		return
	}
	active, _ := b.subs.IsSiteInBackoff(string(sid))
	liveActive, _ := b.subs.IsSiteLiveInBackoff(string(sid))
	if active || liveActive {
		b.subs.ClearSiteBackoff(string(sid))
	}
}

func (b *Backend) recordManualSiteProbeFailure(sid site.ID, err error) {
	if b == nil || b.subs == nil || !sid.Valid() || err == nil {
		return
	}
	kind := site.KindOf(err)
	if kind != site.ErrKindRiskControl && kind != site.ErrKindRateLimited {
		return
	}
	if sid == site.X && b.x != nil {
		b.x.ClearProfileCache()
	}
	resetAt := extractManualProbeResetAt(sid, kind, err)
	b.subs.RecordSiteManualProbeFailure(string(sid), kind, resetAt)
}

func (b *Backend) finishManualSiteRequest(ctx context.Context, sid site.ID, err error) error {
	if site.AutomaticRequestSource(ctx) != "" {
		return err
	}
	if err == nil {
		b.onManualSiteRequestSuccess(sid)
		return nil
	}
	kind := site.KindOf(err)
	if kind == site.ErrKindRiskControl || kind == site.ErrKindRateLimited {
		wasActive := false
		if b != nil && b.subs != nil {
			wasActive, _ = b.subs.IsSiteInBackoff(string(sid))
		}
		b.recordManualSiteProbeFailure(sid, err)
		if wasActive {
			return wrapStillInBackoffProbeError(sid, kind, err)
		}
	}
	return err
}

// ProbeSiteBackoff executes a single explicit user-initiated read-only probe for siteID
// to test whether backoff can be cleared immediately (DEC-089).
func (b *Backend) ProbeSiteBackoff(ctx context.Context, siteID string) (SiteSchedulerStatus, error) {
	sid, err := normalizeSiteID(siteID)
	if err != nil {
		return SiteSchedulerStatus{}, err
	}
	if err := b.requireSiteLogin(sid); err != nil {
		return b.SchedulerStatuses()[string(sid)], err
	}
	probeCtx := site.WithManualProbe(ctx)
	var probeErr error
	switch sid {
	case site.Bilibili:
		_, probeErr = b.bili.VerifyCredential(probeCtx)
	case site.Douyin:
		_, probeErr = b.douyin.GetSelfProfile(probeCtx)
	case site.Weibo:
		_, probeErr = b.weibo.GetSelfProfile(probeCtx)
	case site.X:
		_, probeErr = b.x.GetSelfProfile(probeCtx)
	default:
		probeErr = &site.Error{Site: sid, Kind: site.ErrKindBadRequest, Message: "不支持的站点"}
	}
	if probeErr != nil {
		kind := site.KindOf(probeErr)
		b.Logf("manual_probe.%s error=%s", sid, kind)
		if kind == site.ErrKindRiskControl || kind == site.ErrKindRateLimited {
			b.recordManualSiteProbeFailure(sid, probeErr)
			return b.SchedulerStatuses()[string(sid)], wrapStillInBackoffProbeError(sid, kind, probeErr)
		}
		return b.SchedulerStatuses()[string(sid)], probeErr
	}
	if b.subs != nil {
		b.subs.ClearSiteBackoff(string(sid))
	}
	b.recordSiteVerifiedAt(sid, "")
	b.Logf("manual_probe.%s recovered=true", sid)
	return b.SchedulerStatuses()[string(sid)], nil
}

// SetWeiboFullCacheUseFeatureOriginal toggles whether Weibo full-cache queues
// request feature=1 (server-side original filter) instead of feature=0 with local filtering.
func (b *Backend) SetWeiboFullCacheUseFeatureOriginal(enabled bool) {
	b.weiboMemMu.Lock()
	b.fullCacheUseFeatureOriginal = enabled
	b.weiboMemMu.Unlock()
}

func (b *Backend) weiboFullCacheUseFeatureOriginal() bool {
	b.weiboMemMu.Lock()
	defer b.weiboMemMu.Unlock()
	return b.fullCacheUseFeatureOriginal
}

func (b *Backend) clearDouyinMemoryCaches() {
	if b == nil {
		return
	}
	if b.douyinWorkCache != nil {
		b.douyinWorkCache.clear()
	}
	b.douyinMemMu.Lock()
	b.douyinMemGen++
	clear(b.douyinFollowingSeen)
	clear(b.douyinFollowingCursors)
	b.douyinMemMu.Unlock()
}

func (b *Backend) snapshotDouyinSeenMap(store *map[string]map[string]bool, bucket string, reset bool) (map[string]bool, uint64) {
	b.douyinMemMu.Lock()
	defer b.douyinMemMu.Unlock()
	gen := b.douyinMemGen
	if reset {
		if *store != nil {
			delete(*store, bucket)
		}
		return make(map[string]bool), gen
	}
	if *store == nil || (*store)[bucket] == nil {
		return make(map[string]bool), gen
	}
	src := (*store)[bucket]
	cp := make(map[string]bool, len(src))
	for k, v := range src {
		if v {
			cp[k] = true
		}
	}
	return cp, gen
}

func (b *Backend) mergeDouyinSeenMap(store *map[string]map[string]bool, bucket string, gen uint64, seen map[string]bool) {
	if len(seen) == 0 {
		return
	}
	b.douyinMemMu.Lock()
	defer b.douyinMemMu.Unlock()
	if b.douyinMemGen != gen {
		return
	}
	if *store == nil {
		*store = make(map[string]map[string]bool)
	}
	dst := (*store)[bucket]
	if dst == nil {
		dst = make(map[string]bool, len(seen))
		(*store)[bucket] = dst
	}
	for k, v := range seen {
		if v {
			dst[k] = true
		}
	}
}

func (b *Backend) getDouyinFollowingCursor(page int) string {
	b.douyinMemMu.Lock()
	defer b.douyinMemMu.Unlock()
	if page <= 1 || b.douyinFollowingCursors == nil {
		return ""
	}
	return b.douyinFollowingCursors[page]
}

func (b *Backend) setDouyinFollowingCursor(page int, cursor string, gen uint64, reset bool) {
	b.douyinMemMu.Lock()
	defer b.douyinMemMu.Unlock()
	if b.douyinMemGen != gen {
		return
	}
	if b.douyinFollowingCursors == nil || reset {
		b.douyinFollowingCursors = make(map[int]string)
	}
	if strings.TrimSpace(cursor) != "" {
		b.douyinFollowingCursors[page] = strings.TrimSpace(cursor)
	}
}

func (b *Backend) clearWeiboMemoryCaches() {
	if b.weiboPostCache != nil {
		b.weiboPostCache.clear()
	}
	b.weiboMemMu.Lock()
	b.weiboMemGen++
	clear(b.accountWeiboSeen)
	clear(b.weiboFollowingSeen)
	b.weiboMemMu.Unlock()
}

func (b *Backend) snapshotWeiboSeenMap(store *map[string]map[string]bool, bucket string, reset bool) (map[string]bool, uint64) {
	b.weiboMemMu.Lock()
	defer b.weiboMemMu.Unlock()
	gen := b.weiboMemGen
	if reset {
		if *store != nil {
			delete(*store, bucket)
		}
		return make(map[string]bool), gen
	}
	if *store == nil || (*store)[bucket] == nil {
		return make(map[string]bool), gen
	}
	src := (*store)[bucket]
	cp := make(map[string]bool, len(src))
	for k, v := range src {
		if v {
			cp[k] = true
		}
	}
	return cp, gen
}

func (b *Backend) mergeWeiboSeenMap(store *map[string]map[string]bool, bucket string, gen uint64, seen map[string]bool) {
	if len(seen) == 0 {
		return
	}
	b.weiboMemMu.Lock()
	defer b.weiboMemMu.Unlock()
	if b.weiboMemGen != gen {
		return
	}
	if *store == nil {
		*store = make(map[string]map[string]bool)
	}
	dst := (*store)[bucket]
	if dst == nil {
		dst = make(map[string]bool, len(seen))
		(*store)[bucket] = dst
	}
	for k, v := range seen {
		if v {
			dst[k] = true
		}
	}
}

func (b *Backend) clearXMemoryCaches() {
	if b.xPostCache != nil {
		b.xPostCache.clear()
	}
	b.xMemMu.Lock()
	b.xMemGen++
	clear(b.accountXSeen)
	clear(b.xFollowingSeen)
	clear(b.xFollowingCursors)
	b.xMemMu.Unlock()
}

func (b *Backend) snapshotXSeenMap(store *map[string]map[string]bool, bucket string, reset bool) (map[string]bool, uint64) {
	b.xMemMu.Lock()
	defer b.xMemMu.Unlock()
	gen := b.xMemGen
	if reset {
		if *store != nil {
			delete(*store, bucket)
		}
		return make(map[string]bool), gen
	}
	if *store == nil || (*store)[bucket] == nil {
		return make(map[string]bool), gen
	}
	src := (*store)[bucket]
	cp := make(map[string]bool, len(src))
	for k, v := range src {
		if v {
			cp[k] = true
		}
	}
	return cp, gen
}

func (b *Backend) mergeXSeenMap(store *map[string]map[string]bool, bucket string, gen uint64, seen map[string]bool) {
	if len(seen) == 0 {
		return
	}
	b.xMemMu.Lock()
	defer b.xMemMu.Unlock()
	if b.xMemGen != gen {
		return
	}
	if *store == nil {
		*store = make(map[string]map[string]bool)
	}
	dst := (*store)[bucket]
	if dst == nil {
		dst = make(map[string]bool, len(seen))
		(*store)[bucket] = dst
	}
	for k, v := range seen {
		if v {
			dst[k] = true
		}
	}
}

func (b *Backend) getXFollowingCursor(page int) string {
	b.xMemMu.Lock()
	defer b.xMemMu.Unlock()
	if page <= 1 || b.xFollowingCursors == nil {
		return ""
	}
	return b.xFollowingCursors[page]
}

func (b *Backend) setXFollowingCursor(page int, cursor string, gen uint64, reset bool) {
	b.xMemMu.Lock()
	defer b.xMemMu.Unlock()
	if b.xMemGen != gen {
		return
	}
	if b.xFollowingCursors == nil || reset {
		b.xFollowingCursors = make(map[int]string)
	}
	if strings.TrimSpace(cursor) != "" {
		b.xFollowingCursors[page] = strings.TrimSpace(cursor)
	}
}

// CredentialManager returns the multi-site credential manager.
func (b *Backend) CredentialManager() *credential.Manager {
	return b.credMgr
}

// SiteRegistry returns the multi-site link resolver registry.
func (b *Backend) SiteRegistry() *site.Registry {
	return b.registry
}

// LibraryStore returns the underlying library store.
func (b *Backend) LibraryStore() *library.Store {
	return b.lib
}

// HistoryStore returns the underlying history store.
func (b *Backend) HistoryStore() *storage.HistoryStore {
	return b.history
}

// DownloadManager returns the underlying download manager.
func (b *Backend) DownloadManager() *download.Manager {
	return b.dl
}

// SubscriptionManager returns the underlying subscription manager.
func (b *Backend) SubscriptionManager() *subscription.Manager {
	return b.subs
}

// LiveManager returns the underlying live manager.
func (b *Backend) LiveManager() *live.Manager {
	return b.live
}

// GetSettings returns a copy of the current settings.
func (b *Backend) GetSettings() settings.Settings {
	return b.settings.Get()
}

// UpdateSettings validates and persists settings, propagating changes to managers.
func (b *Backend) UpdateSettings(next settings.Settings) (settings.Settings, error) {
	b.settingsMu.Lock()
	prev := b.settings.Get()
	if b.profile == ProfileRemote {
		next, _ = remoteSettings(next, prev.CacheDir)
	}
	preview, err := b.settings.PreviewUpdate(next)
	if err != nil {
		b.settingsMu.Unlock()
		return prev, err
	}
	if preview.Network.ProxyMode == site.ProxyCustom {
		if _, err := site.ParseProxyURL(preview.Network.ProxyURL); err != nil {
			b.settingsMu.Unlock()
			return prev, &site.Error{Kind: site.ErrKindBadRequest, Message: err.Error()}
		}
	}
	if strings.TrimSpace(preview.WatchLater.Dir) != "" {
		cleanWLDir, wlErr := library.ValidateCacheDirPath(preview.WatchLater.Dir)
		if wlErr != nil {
			b.settingsMu.Unlock()
			return prev, &site.Error{Kind: site.ErrKindBadRequest, Message: wlErr.Error(), Err: wlErr}
		}
		if samePath(cleanWLDir, preview.CacheDir) {
			b.settingsMu.Unlock()
			return prev, &site.Error{Kind: site.ErrKindBadRequest, Message: "稍后再看目录不能与主媒体库缓存根目录相同"}
		}
		preview.WatchLater.Dir = cleanWLDir
	}
	var rollbackAutostart func()
	if b.profile != ProfileRemote && preview.Window.AutoStart != prev.Window.AutoStart {
		rollbackAutostart, err = b.applyAutostartToggle(preview.Window.AutoStart)
		if err != nil {
			b.settingsMu.Unlock()
			return prev, err
		}
	}
	var updated settings.Settings
	persist := func() error {
		var err error
		updated, err = b.settings.Update(preview)
		return err
	}
	if !samePath(prev.CacheDir, preview.CacheDir) {
		if err := b.cacheMigrationBlockErr(); err != nil {
			if rollbackAutostart != nil {
				rollbackAutostart()
			}
			b.settingsMu.Unlock()
			return prev, err
		}
		err = b.lib.ChangeCacheDir(preview.CacheDir, persist)
	} else {
		err = persist()
	}
	if err != nil {
		if rollbackAutostart != nil {
			rollbackAutostart()
		}
		b.settingsMu.Unlock()
		return prev, err
	}
	_ = site.SetProxy(updated.Network.ProxyMode, updated.Network.ProxyURL) // checked above; applies at once
	if prev.WeiboRemoveWatermark != updated.WeiboRemoveWatermark && b.weiboPostCache != nil {
		b.weiboPostCache.clear()
	}
	b.dl.UpdateSettings(updated.Download)
	b.subs.UpdateSettings(updated.Subscription)
	b.live.UpdateSettings(updated.Live)
	wakeQuotaSites := b.applySitePoliciesLocked(prev.SitePolicies, updated.SitePolicies, false, nil)
	b.settingsMu.Unlock()

	if b.queue != nil {
		if prev.DelayedQualityRecheck && !updated.DelayedQualityRecheck {
			b.queue.pauseDelayedRechecksForSettingDisabled()
		} else if !prev.DelayedQualityRecheck && updated.DelayedQualityRecheck {
			b.queue.resumeDelayedRechecksForSettingEnabled()
		}
		for _, sid := range wakeQuotaSites {
			b.queue.onSiteQuotaAvailable(sid)
		}
	}
	if b.conflictStager != nil {
		for _, sid := range wakeQuotaSites {
			b.conflictStager.NotifySite(sid)
		}
	}
	if b.wl != nil {
		b.wl.onSettingsUpdated(prev, updated)
	}
	b.events.Publish(EventSettingsChanged, "updated")
	return updated, nil
}

func (b *Backend) applySitePoliciesLocked(prev, next map[string]settings.SiteRequestPolicy, initial bool, opts *Options) []site.ID {
	if b.subs != nil {
		b.subs.SetSitePolicies(next)
	}
	if b.queue != nil {
		b.queue.UpdateSitePolicies(next)
	}
	var wakeQuotaSites []site.ID
	for _, sid := range site.All() {
		key := string(sid)
		np, err := settings.NormalizeSiteRequestPolicy(sid, next[key])
		if err != nil {
			np = settings.DefaultSiteRequestPolicy(sid)
		}
		minInt := time.Duration(np.APIMinIntervalMs) * time.Millisecond
		jitterMax := time.Duration(np.APIJitterMaxMs) * time.Millisecond
		if initial {
			// On startup, preserve explicit non-zero pacing overrides passed in test Options
			// (such as MinInterval: -1 or PacingInterval: time.Millisecond).
			switch sid {
			case site.Bilibili:
				if b.bili != nil && (opts == nil || opts.BilibiliOpts.PacingInterval == 0) {
					b.bili.SetPacing(minInt, jitterMax)
				}
			case site.Douyin:
				if b.douyin != nil && (opts == nil || opts.DouyinOpts.MinInterval == 0) {
					b.douyin.SetPacing(minInt, jitterMax)
				}
			case site.Weibo:
				if b.weibo != nil && (opts == nil || opts.WeiboOpts.MinInterval == 0) {
					b.weibo.SetPacing(minInt, jitterMax)
				}
			case site.X:
				if b.x != nil && (opts == nil || opts.XOpts.MinInterval == 0) {
					b.x.SetPacing(minInt, jitterMax)
				}
			}
			continue
		}
		pp := prev[key]
		if pp != np {
			switch sid {
			case site.Bilibili:
				if b.bili != nil {
					b.bili.SetPacing(minInt, jitterMax)
				}
			case site.Douyin:
				if b.douyin != nil {
					b.douyin.SetPacing(minInt, jitterMax)
				}
			case site.Weibo:
				if b.weibo != nil {
					b.weibo.SetPacing(minInt, jitterMax)
				}
			case site.X:
				if b.x != nil {
					b.x.SetPacing(minInt, jitterMax)
				}
			}
			if np.HourlyQuota > pp.HourlyQuota {
				wakeQuotaSites = append(wakeQuotaSites, sid)
			}
		}
	}
	return wakeQuotaSites
}

// GetUIState returns the current UI state.
func (b *Backend) GetUIState() uistate.State {
	return b.uiState.Get()
}

// UpdateUIState persists the UI state atomically.
func (b *Backend) UpdateUIState(next uistate.State) (uistate.State, error) {
	return b.uiState.Update(next)
}

// MutateUIState changes fields of ui-state.json under its lock.
func (b *Backend) MutateUIState(fn func(*uistate.State)) (uistate.State, error) {
	return b.uiState.Mutate(fn)
}

// ActiveWork counts the queued and running cache tasks (including an active
// cache root migration) and the live recordings that quitting would pause or end.
func (b *Backend) ActiveWork() (tasks, recordings int) {
	if b.dl != nil {
		if list, err := b.dl.ListNonTerminalTasks(); err == nil {
			for _, t := range list {
				if t.Status == "running" || t.Status == "queued" {
					tasks++
				}
			}
		}
	}
	if b.isCacheMigrationRunning() {
		tasks++
	}
	if b.live != nil {
		for _, r := range b.live.ListRooms() {
			if r.Recording {
				recordings++
			}
		}
	}
	return tasks, recordings
}

// PauseForExit cancels any active cache root migration (rolling back incomplete
// copies), pauses queued and running cache tasks for restart, and finalizes
// active live recordings.
func (b *Backend) PauseForExit() {
	b.pauseForExit(0, false)
}

func (b *Backend) exitWithTimeout(timeout time.Duration, deferLiveFinalize bool) bool {
	done := make(chan bool, 1)
	go func() {
		done <- b.pauseForExit(timeout, deferLiveFinalize)
	}()
	if timeout <= 0 {
		return <-done
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case ok := <-done:
		return ok
	case <-timer.C:
		return false
	}
}

func (b *Backend) pauseForExit(timeout time.Duration, deferLiveFinalize bool) bool {
	var deadline time.Time
	if timeout > 0 {
		deadline = time.Now().Add(timeout)
	}
	b.cancelBackgroundSelfHeal()
	b.cancelCacheMigrationAndWait(true)
	if b.queue != nil {
		b.queue.pauseForExit()
	}
	if b.dl != nil {
		b.dl.PauseAll("app_closed", "已暂停（应用关闭）")
	}
	completed := true
	if b.live != nil {
		liveTimeout := timeout
		if !deadline.IsZero() {
			liveTimeout = time.Until(deadline)
			if liveTimeout <= 0 {
				liveTimeout = time.Millisecond
			}
		}
		var stopErr error
		if deferLiveFinalize {
			stopErr = b.live.StopRecordingsForRestart(liveTimeout)
		} else {
			stopErr = b.live.StopRecordingsForExit(liveTimeout)
		}
		if stopErr != nil {
			completed = false
			if deferLiveFinalize {
				b.logError("PauseForExit.StopRecordingsForRestart", stopErr)
			} else {
				b.logError("PauseForExit.StopRecordingsForExit", stopErr)
			}
		}
	}
	if b.profile != ProfileRemote {
		_ = b.RecordLastActiveAt(time.Now().UTC())
	}
	if deferLiveFinalize {
		b.logInfo("work paused for restart")
	} else {
		b.logInfo("work paused for exit")
	}
	return completed
}

// PauseAllActiveWork pauses active download tasks, cache queues, and live
// recordings for sites that currently have no active credential, leaving
// still-authenticated sites running undisturbed.
func (b *Backend) PauseAllActiveWork() {
	for _, sid := range site.All() {
		if b.credMgr == nil || !b.credMgr.HasActiveCredential(string(sid)) {
			b.pauseSiteActiveWork(sid, "auth_required", "登录状态已变更，任务已暂停")
		}
	}
}

// PublishFeedSeen notifies desktop UI subscribers that a subscription's shared
// read timestamp was updated (e.g. from the mobile companion app, DEC-085 ⑥).
func (b *Backend) PublishFeedSeen(subID string) {
	if b.events != nil {
		b.events.Publish(EventLibraryChanged, "feed_seen:sub:"+strings.TrimSpace(subID))
	}
}

// DataDir returns the resolved channel-isolated application data directory.
func (b *Backend) DataDir() string {
	return b.loc.DataDir
}

// OpenDataFolder opens the DataDir, CacheDir, or LogsDir via Desktop.
func (b *Backend) OpenDataFolder(target string) error {
	switch target {
	case "cache":
		return b.desktop.OpenPath(b.lib.CacheDir())
	case "logs":
		return b.desktop.OpenPath(b.loc.LogsDir)
	default:
		return b.desktop.OpenPath(b.loc.DataDir)
	}
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func samePath(a, b string) bool {
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}
