package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/storage"
)

// WatchLaterVerifyPacing optionally overrides per-site delays in the paced
// verification task (used by deterministic tests). Nil uses production defaults.
type WatchLaterVerifyPacing struct {
	BilibiliMin time.Duration
	BilibiliMax time.Duration
	DouyinMin   time.Duration
	DouyinMax   time.Duration
	WeiboMin    time.Duration
	WeiboMax    time.Duration
	XMin        time.Duration
	XMax        time.Duration
}

type watchLaterRuntime struct {
	b            *Backend
	db           *sql.DB
	store        *watchLaterStore
	libStore     *library.Store
	dl           *download.Manager
	clock        CacheQueueClock
	rand         CacheQueueRand
	verifyPacing *WatchLaterVerifyPacing

	autoQuotaMu     sync.Mutex
	autoQuotaStamps map[string][]int64

	syncMu  sync.Mutex
	syncing map[string]bool

	promoteMu sync.Mutex
	promoting int

	// forceContinue is the user's session-only "全部继续缓存" override: while set,
	// Watch-Later automatic work no longer yields to same-site live recordings or
	// main-queue downloads. Migration, backoff and quota guards still apply.
	forceContinue atomic.Bool
	// primaryWorkFn optionally overrides same-site primary-work detection (tests only).
	primaryWorkFn func(site.ID) string

	verifyMu     sync.Mutex
	verifyStatus WatchLaterVerifyStatusDTO
	verifyCancel context.CancelFunc
	verifyDone   chan struct{}

	liveProgressMu  sync.RWMutex
	liveProgress    map[string]float64
	liveTelemetry   map[string]wlLiveTaskTelemetry
	lastTaskStatus  map[string]string
	lastTaskEventAt map[string]time.Time

	wakeAutoSync chan struct{}

	stopMu   sync.Mutex
	stopped  bool
	autoDone chan struct{}
}

type wlLiveTaskTelemetry struct {
	speedBps  int64
	phaseHint string
}

func effectiveWatchLaterDir(cfg settings.Settings) string {
	if dir := strings.TrimSpace(cfg.WatchLater.Dir); dir != "" {
		return filepath.Clean(dir)
	}
	return filepath.Join(filepath.Clean(cfg.CacheDir), library.WatchLaterRootDirName)
}

func watchLaterDownloadSettings(base settings.DownloadSettings) settings.DownloadSettings {
	base.MaxConcurrentTasks = 1
	return base
}

func newWatchLaterRuntime(b *Backend, opts Options) (*watchLaterRuntime, []string, error) {
	if b == nil || opts.Profile == ProfileRemote {
		return nil, nil, nil
	}
	clock := opts.CacheQueueClock
	if clock == nil {
		clock = realCacheQueueClock{}
	}
	curSettings := b.settings.Get()
	wlDir := effectiveWatchLaterDir(curSettings)

	var corruptBackups []string
	wlDBPath := filepath.Join(b.loc.DataDir, watchLaterDBFileName)
	_, dbStatErr := os.Stat(wlDBPath)
	dbWasMissing := os.IsNotExist(dbStatErr)
	wlDB, dbRec, dbBackup, err := storage.OpenSQLite(wlDBPath)
	if err != nil {
		return nil, nil, err
	}
	initOK := false
	defer func() {
		if !initOK && wlDB != nil {
			_ = wlDB.Close()
		}
	}()
	if dbRec && dbBackup != "" {
		corruptBackups = append(corruptBackups, dbBackup)
	}
	if _, err := storage.CheckSQLiteSchema(wlDB, watchLaterDBFileName, watchLaterDBSchemaVersion); err != nil {
		return nil, nil, err
	}

	needsRebuild := dbRec || dbWasMissing
	shouldRebuildDisk := needsRebuild && watchLaterHasExistingMediaRoot(wlDir, b.loc.DataDir)
	wlLibStore, err := library.OpenWithOptions(wlDB, wlDir, b.loc.DataDir, library.OpenOptions{
		ManifestFileName:       library.WatchLaterManifestName,
		RootsFileName:          watchLaterRootsFileName,
		PendingDeletesFileName: watchLaterPendingDeletesFileName,
		SchemaDBName:           watchLaterDBFileName,
		SchemaVersion:          watchLaterDBSchemaVersion,
		SkipSchemaVersionStamp: true,
		DeferPendingDeletes:    shouldRebuildDisk,
		StageDirProtector: func(itemDir, stageDir string) bool {
			return download.IsStageDirOwnedInDB(wlDB, itemDir, stageDir)
		},
	})
	if err != nil {
		return nil, nil, err
	}
	if node, nErr := library.LoadOrCreateNode(b.loc.DataDir, nodeName(opts.NodeName)); nErr == nil {
		wlLibStore.SetNode(node)
	}

	wlStore, err := newWatchLaterStore(wlDB, clock.Now)
	if err != nil {
		return nil, nil, err
	}
	if err := wlStore.PauseInterruptedVerifyTasksOnStartup(); err != nil {
		return nil, nil, err
	}

	if shouldRebuildDisk {
		rep, rErr := wlLibStore.RebuildIndex()
		if len(rep.CorruptBackedUp) > 0 {
			corruptBackups = append(corruptBackups, rep.CorruptBackedUp...)
		}
		if rErr != nil {
			b.logError("WatchLater.RebuildIndex", rErr)
		}
		if bfErr := backfillWatchLaterItemsFromLibStore(wlLibStore, wlStore); bfErr != nil {
			b.logError("WatchLater.BackfillItems", bfErr)
		}
	}

	rt := &watchLaterRuntime{
		b:               b,
		db:              wlDB,
		store:           wlStore,
		libStore:        wlLibStore,
		clock:           clock,
		rand:            opts.CacheQueueRand,
		verifyPacing:    opts.WatchLaterVerifyPacing,
		autoQuotaStamps: make(map[string][]int64, 4),
		syncing:         make(map[string]bool, 4),
		liveProgress:    make(map[string]float64),
		liveTelemetry:   make(map[string]wlLiveTaskTelemetry),
		lastTaskStatus:  make(map[string]string),
		lastTaskEventAt: make(map[string]time.Time),
		wakeAutoSync:    make(chan struct{}, 1),
	}

	if latest, ok, lErr := wlStore.LatestVerifyTask(); lErr == nil && ok {
		rt.verifyStatus = latest
	} else {
		rt.verifyStatus = WatchLaterVerifyStatusDTO{State: WatchLaterVerifyIdle}
	}

	wlDL, err := download.NewManager(wlDB, wlLibStore, b.bili, watchLaterDownloadSettings(curSettings.Download), rt.onDownloadTaskUpdated)
	if err != nil {
		return nil, nil, err
	}
	wlDL.RegisterWorkPlanner(&douyinWorkPlanner{backend: b})
	wlDL.RegisterWorkPlanner(&weiboWorkPlanner{backend: b})
	wlDL.RegisterWorkPlanner(&xWorkPlanner{backend: b})
	wlDL.SetNowFunc(clock.Now)
	wlDL.SetSiteBackoffChecker(func(siteID site.ID) (bool, time.Time) {
		if b.subs == nil {
			return false, time.Time{}
		}
		return b.subs.IsSiteInBackoff(string(siteID))
	})
	wlDL.SetDispatchYieldChecker(rt.shouldYieldDownloadTask)
	wlDL.SetAutomaticRequestSource("watchlater")
	wlDL.SetLogFunc(func(level, msg string) {
		switch level {
		case "ERROR":
			b.writeLogLine("ERROR", "[watchlater] "+msg)
		case "WARN":
			b.writeLogLine("WARN", "[watchlater] "+msg)
		default:
			b.writeLogLine("INFO", "[watchlater] "+msg)
		}
	})
	rt.dl = wlDL

	// Stamp watchlater.db user_version = 1 once all library + download + watchlater tables exist.
	if err := storage.StampSQLiteSchema(wlDB, watchLaterDBSchemaVersion); err != nil {
		wlDL.Stop()
		return nil, nil, err
	}

	wlLibStore.OnSaved(rt.onWatchLaterItemSaved)
	if b.lib != nil {
		b.lib.OnSaved(rt.onMainLibraryItemSaved)
		b.lib.OnDeleted(rt.onMainLibraryItemDeleted)
	}

	initOK = true
	return rt, corruptBackups, nil
}

func (rt *watchLaterRuntime) Start(ctx context.Context) error {
	if rt == nil {
		return nil
	}
	rt.stopMu.Lock()
	if rt.stopped || rt.autoDone != nil {
		rt.stopMu.Unlock()
		return nil
	}
	// Normalize interrupted tasks first, then restore only exit pauses before dispatch.
	ready := make(chan struct{})
	if err := rt.dl.StartWithGate(ctx, ready); err != nil {
		rt.stopMu.Unlock()
		return err
	}
	if err := rt.resumeExitDownloads(ctx); err != nil {
		rt.stopMu.Unlock()
		rt.dl.Stop()
		return err
	}
	close(ready)
	done := make(chan struct{})
	rt.autoDone = done
	rt.stopMu.Unlock()

	go func() {
		defer close(done)
		rt.runAutoSyncLoop(ctx)
	}()
	return nil
}

// resumeExitDownloads runs once before any Watch-Later worker starts. Keep file
// checkpoints and use ordinary dispatch, never the manual one-shot probe.
func (rt *watchLaterRuntime) resumeExitDownloads(ctx context.Context) error {
	tasks, err := rt.dl.ListNonTerminalTasks()
	if err != nil {
		return err
	}
	loggedIn := make(map[string]bool)
	for _, sid := range []site.ID{site.Bilibili, site.Douyin, site.Weibo, site.X} {
		loggedIn[string(sid)] = rt.b.requireSiteLogin(sid) == nil
	}
	tx, err := rt.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := rt.store.nowRFC3339()
	resumed := 0
	for _, t := range tasks {
		if t.Status != "paused" || t.PauseReason != "app_closed" || !loggedIn[t.Site] {
			continue
		}
		key := watchLaterTaskItemKey(t)
		result, err := tx.ExecContext(ctx, `
			UPDATE download_tasks SET status='queued', pause_reason='', error_kind='', error_message='',
			 source=CASE WHEN source='queue' THEN 'queue' ELSE 'auto' END, updated_at=?
			WHERE task_id=? AND status='paused' AND pause_reason='app_closed'
			 AND EXISTS (SELECT 1 FROM wl_items WHERE item_key=? AND site=?
			  AND inbox_state NOT IN (?,?) AND cache_state NOT IN (?,?))`,
			now, t.TaskID, key, t.Site, WatchLaterInboxDismissed, WatchLaterInboxPromoted, WatchLaterCacheLibraryRef, WatchLaterCacheNeverCachedDead)
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			continue
		}
		// Multi-part tasks can share a cached item; retain its offline state.
		if _, err := tx.ExecContext(ctx, `
			UPDATE wl_items SET cache_state=CASE WHEN cache_state IN (?,?) THEN cache_state ELSE ? END,
			 last_error='', updated_at=? WHERE item_key=?`, WatchLaterCacheCached, WatchLaterCachePartial, WatchLaterCacheQueued, now, key); err != nil {
			return err
		}
		resumed++
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if resumed > 0 {
		rt.b.logInfo(fmt.Sprintf("watchlater.resume_on_start count=%d", resumed))
	}
	return nil
}

func (rt *watchLaterRuntime) Stop() error {
	if rt == nil {
		return nil
	}
	rt.stopMu.Lock()
	rt.stopped = true
	autoDone := rt.autoDone
	rt.stopMu.Unlock()

	rt.cancelVerifyWorkerForShutdown()
	if autoDone != nil {
		<-autoDone
	}
	if rt.dl != nil {
		rt.dl.Stop()
	}
	if rt.db != nil {
		return rt.db.Close()
	}
	return nil
}

func (rt *watchLaterRuntime) wakeAutoLoop() {
	if rt == nil {
		return
	}
	select {
	case rt.wakeAutoSync <- struct{}{}:
	default:
	}
}

func (rt *watchLaterRuntime) isPromoting() bool {
	if rt == nil {
		return false
	}
	rt.promoteMu.Lock()
	busy := rt.promoting > 0
	rt.promoteMu.Unlock()
	return busy
}

func (rt *watchLaterRuntime) beginPromote() func() {
	rt.promoteMu.Lock()
	rt.promoting++
	rt.promoteMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			rt.promoteMu.Lock()
			if rt.promoting > 0 {
				rt.promoting--
			}
			rt.promoteMu.Unlock()
		})
	}
}

// isPrimaryWorkBusyForSite reports whether Watch-Later automatic work for sid
// must yield. Live recordings and main-queue downloads only block the SAME site
// (a Douyin recording never pauses Bilibili / Weibo / X Watch-Later caching);
// a cache-root migration blocks every site. The user's force-continue override
// lifts the live / main-queue yielding but never the migration guard.
func (rt *watchLaterRuntime) isPrimaryWorkBusyForSite(sid site.ID) bool {
	if rt == nil || rt.b == nil {
		return false
	}
	if rt.b.isCacheMigrationRunning() {
		return true
	}
	if rt.forceContinue.Load() {
		return false
	}
	return rt.primaryWorkReasonForSite(sid) != ""
}

// primaryWorkReasonForSite returns "live" or "main" when same-site primary work
// is active (ignoring the force-continue override), or "".
func (rt *watchLaterRuntime) primaryWorkReasonForSite(sid site.ID) string {
	if rt == nil || rt.b == nil {
		return ""
	}
	if rt.primaryWorkFn != nil {
		return rt.primaryWorkFn(sid)
	}
	if rt.b.live != nil && rt.b.live.HasActiveRecordingsForSite(sid) {
		return "live"
	}
	if rt.b.dl != nil && rt.b.dl.HasActiveTasksForSite(sid) {
		return "main"
	}
	return ""
}

// setForceContinue toggles the session-only "全部继续缓存" override and wakes
// the dispatcher and auto-sync loop so yielded work resumes immediately.
func (rt *watchLaterRuntime) setForceContinue(on bool) {
	if rt == nil {
		return
	}
	if rt.forceContinue.Swap(on) == on {
		return
	}
	if rt.dl != nil {
		rt.dl.Wake()
	}
	rt.wakeAutoLoop()
}

func (rt *watchLaterRuntime) shouldYieldDownloadTask(t download.Task) (bool, time.Duration) {
	if rt == nil || rt.b == nil {
		return false, 0
	}
	if rt.b.isCacheMigrationRunning() {
		return true, 5 * time.Second
	}
	if strings.EqualFold(strings.TrimSpace(t.Source), "auto") {
		if rt.isPrimaryWorkBusyForSite(site.ID(strings.ToLower(strings.TrimSpace(t.Site)))) {
			return true, 5 * time.Second
		}
		if sid := site.ID(strings.ToLower(strings.TrimSpace(t.Site))); sid.Valid() {
			if allowed, _ := rt.canUseAutoQuotaSubBudget(sid); !allowed {
				return true, 60 * time.Second
			}
		}
	}
	return false, 0
}

func (rt *watchLaterRuntime) pauseForSite(targetSite site.ID, reasonCode, reasonMsg string) {
	if rt == nil {
		return
	}
	if rt.dl != nil {
		rt.dl.PauseForSite(targetSite, reasonCode, reasonMsg)
	}
	rt.pauseVerifyForSite(targetSite, reasonMsg)
}

func (rt *watchLaterRuntime) onBackoffCleared(siteID site.ID) {
	if rt == nil {
		return
	}
	if rt.dl != nil {
		rt.dl.Wake()
	}
	rt.wakeAutoLoop()
}

func (rt *watchLaterRuntime) onSettingsUpdated(prev, updated settings.Settings) {
	if rt == nil {
		return
	}
	if rt.dl != nil {
		rt.dl.UpdateSettings(watchLaterDownloadSettings(updated.Download))
	}
	prevDir := effectiveWatchLaterDir(prev)
	nextDir := effectiveWatchLaterDir(updated)
	if !samePath(prevDir, nextDir) && rt.libStore != nil {
		if err := rt.libStore.ChangeCacheDir(nextDir, nil); err != nil {
			rt.b.logError("WatchLater.ChangeCacheDir", err)
		}
	}
	rt.wakeAutoLoop()
	if rt.dl != nil {
		rt.dl.Wake()
	}
}

func (rt *watchLaterRuntime) handleMainCacheRootChanged(newCacheDir string) {
	if rt == nil || rt.b == nil || rt.b.settings == nil || rt.libStore == nil {
		return
	}
	cfg := rt.b.settings.Get()
	if strings.TrimSpace(cfg.WatchLater.Dir) != "" {
		return
	}
	prevWLDir := rt.libStore.CacheDir()
	nextWLDir := filepath.Join(filepath.Clean(newCacheDir), library.WatchLaterRootDirName)
	if !samePath(prevWLDir, nextWLDir) {
		if err := rt.libStore.ChangeCacheDir(nextWLDir, nil); err != nil {
			rt.b.logError("WatchLater.FollowMainCacheRoot", err)
			return
		}
		// If the previous default watchlater directory exists and is completely empty,
		// remove it non-recursively (INV-09) so empty migrated main roots can prune cleanly.
		if info, sErr := os.Lstat(prevWLDir); sErr == nil && info.IsDir() && !library.IsLinkLike(info.Mode()) {
			if library.RejectDirectoryLinks(prevWLDir) == nil {
				_ = os.Remove(prevWLDir)
			}
		}
		_, _ = rt.libStore.PruneEmptyMigratedExtraRoots()
	}
}

func extractWatchLaterCoverRel(meta library.ItemMetadata) string {
	for _, m := range meta.Media {
		if m.Role == "cover" && strings.TrimSpace(m.Path) != "" {
			return sanitizeWatchLaterCoverRel(m.Path)
		}
	}
	for _, m := range meta.Media {
		if m.Role == "image" && strings.TrimSpace(m.Path) != "" {
			return sanitizeWatchLaterCoverRel(m.Path)
		}
	}
	for _, np := range meta.NotePages {
		if strings.TrimSpace(np.Image) != "" {
			return sanitizeWatchLaterCoverRel(np.Image)
		}
		if strings.TrimSpace(np.Cover) != "" {
			return sanitizeWatchLaterCoverRel(np.Cover)
		}
	}
	return ""
}

func inferWatchLaterMediaKind(meta library.ItemMetadata) string {
	if meta.Article != nil && meta.Article.Title != "" {
		return "article"
	}
	if meta.Kind == "video" {
		return "video"
	}
	hasVid := meta.DouyinVideo != nil && meta.DouyinVideo.File != ""
	hasImg := false
	for _, m := range meta.Media {
		switch m.Role {
		case "video":
			hasVid = true
		case "image", "image_nowm":
			hasImg = true
		}
	}
	switch {
	case hasVid && hasImg:
		return "mixed"
	case hasVid:
		return "video"
	case hasImg:
		return "image"
	default:
		return "text"
	}
}

func inferWatchLaterDurationSec(meta library.ItemMetadata) int {
	if meta.Duration > 0 {
		return meta.Duration
	}
	total := 0
	for _, p := range meta.Parts {
		if p.Duration > 0 {
			total += p.Duration
		}
	}
	if total > 0 {
		return total
	}
	for _, m := range meta.Media {
		if m.Role == "video" && m.Duration > 0 {
			return m.Duration
		}
	}
	return 0
}

func (rt *watchLaterRuntime) onWatchLaterItemSaved(meta library.ItemMetadata) {
	if rt == nil || rt.store == nil || meta.ItemKey == "" {
		return
	}
	cacheState := WatchLaterCacheCached
	switch meta.Status {
	case "partial":
		cacheState = WatchLaterCachePartial
	case "missing_files", "failed":
		cacheState = WatchLaterCacheFailed
	}
	coverRel := extractWatchLaterCoverRel(meta)
	mediaKind := inferWatchLaterMediaKind(meta)
	dur := inferWatchLaterDurationSec(meta)
	_, authorUID := library.NormalizeAuthorUID(meta.Site, meta.Author.UID, meta.Author.Mid)

	_, updated, err := rt.store.UpdateItem(meta.ItemKey, func(it *WatchLaterItemDTO) error {
		if it.CacheState == WatchLaterCacheLibraryRef {
			return nil
		}
		it.CacheState = cacheState
		it.SizeBytes = meta.TotalBytes
		if coverRel != "" {
			it.CoverRel = coverRel
		}
		if mediaKind != "" {
			it.MediaKind = mediaKind
		}
		if dur > 0 {
			it.DurationSec = dur
		}
		if authorUID != "" && it.AuthorUID == "" {
			it.AuthorUID = authorUID
		}
		if meta.Author.Name != "" && (it.AuthorName == "" || library.IsPlaceholderAuthorName(it.Site, it.AuthorUID, 0, it.AuthorName)) {
			it.AuthorName = meta.Author.Name
		}
		if meta.Title != "" && it.Title == "" {
			it.Title = meta.Title
		}
		if meta.PubTs > 0 && it.PubTs == 0 {
			it.PubTs = meta.PubTs
		}
		if cacheState == WatchLaterCacheCached {
			it.LastError = ""
		}
		return nil
	})
	if err == nil && updated && rt.b != nil && rt.b.events != nil {
		rt.b.events.PublishSite(EventWatchLaterUpdated, meta.Site, "saved:"+meta.ItemKey)
	}
}

const watchLaterProgressEventThrottle = 850 * time.Millisecond

func (rt *watchLaterRuntime) onDownloadTaskUpdated(t download.Task) {
	if rt == nil || rt.store == nil {
		return
	}
	itemKey := watchLaterTaskItemKey(t)
	if itemKey == "" {
		return
	}

	now := rt.clock.Now()
	rt.liveProgressMu.Lock()
	if rt.liveProgress == nil {
		rt.liveProgress = make(map[string]float64)
	}
	if rt.liveTelemetry == nil {
		rt.liveTelemetry = make(map[string]wlLiveTaskTelemetry)
	}
	if rt.lastTaskStatus == nil {
		rt.lastTaskStatus = make(map[string]string)
	}
	if rt.lastTaskEventAt == nil {
		rt.lastTaskEventAt = make(map[string]time.Time)
	}
	prevStatus := rt.lastTaskStatus[t.TaskID]
	if t.TaskID != "" {
		switch t.Status {
		case "completed", "failed", "canceled", "partial":
			delete(rt.lastTaskStatus, t.TaskID)
			delete(rt.lastTaskEventAt, t.TaskID)
			delete(rt.liveTelemetry, t.TaskID)
		case "running":
			rt.lastTaskStatus[t.TaskID] = t.Status
			if t.SpeedBps > 0 || strings.TrimSpace(t.PhaseHint) != "" {
				rt.liveTelemetry[t.TaskID] = wlLiveTaskTelemetry{
					speedBps:  t.SpeedBps,
					phaseHint: strings.TrimSpace(t.PhaseHint),
				}
			} else {
				delete(rt.liveTelemetry, t.TaskID)
			}
		default:
			rt.lastTaskStatus[t.TaskID] = t.Status
			delete(rt.liveTelemetry, t.TaskID)
		}
	}
	switch t.Status {
	case "queued", "running":
		rt.liveProgress[itemKey] = t.Progress
	default:
		delete(rt.liveProgress, itemKey)
	}
	isRunningProgressTick := t.TaskID != "" && t.Status == "running" && prevStatus == "running"
	shouldEmitProgressTick := false
	if isRunningProgressTick {
		lastAt := rt.lastTaskEventAt[t.TaskID]
		if lastAt.IsZero() || now.Sub(lastAt) >= watchLaterProgressEventThrottle {
			rt.lastTaskEventAt[t.TaskID] = now
			shouldEmitProgressTick = true
		}
	} else if t.TaskID != "" && (t.Status == "running" || t.Status == "queued" || t.Status == "paused") {
		rt.lastTaskEventAt[t.TaskID] = now
	}
	rt.liveProgressMu.Unlock()

	// Repeated "running" byte-progress ticks skip redundant SQLite UPDATEs on wl_items
	// and broadcast a throttled task-progress event so the UI animates smoothly.
	if isRunningProgressTick {
		if shouldEmitProgressTick && rt.b != nil && rt.b.events != nil {
			rt.b.events.PublishSite(EventWatchLaterTasksUpdated, t.Site, "progress:"+t.TaskID)
		}
		return
	}

	var wlMeta *library.ItemMetadata
	if (t.Status == "completed" || t.Status == "partial") && rt.libStore != nil {
		if m, ok, err := rt.libStore.GetItemMetaOnly(itemKey); err == nil && ok {
			wlMeta = &m
		}
	}

	_, updated, err := rt.store.UpdateItem(itemKey, func(it *WatchLaterItemDTO) error {
		if it.CacheState == WatchLaterCacheLibraryRef || it.InboxState == WatchLaterInboxDismissed || it.InboxState == WatchLaterInboxPromoted {
			return nil
		}
		switch t.Status {
		case "queued":
			if it.CacheState != WatchLaterCacheCached && it.CacheState != WatchLaterCachePartial {
				it.CacheState = WatchLaterCacheQueued
			}
			it.LastError = ""
		case "running":
			if it.CacheState != WatchLaterCacheCached {
				it.CacheState = WatchLaterCacheDownloading
			}
			it.LastError = ""
		case "completed":
			it.CacheState = WatchLaterCacheCached
			it.LastError = ""
			if wlMeta != nil {
				it.SizeBytes = wlMeta.TotalBytes
				if c := extractWatchLaterCoverRel(*wlMeta); c != "" {
					it.CoverRel = c
				}
				if mk := inferWatchLaterMediaKind(*wlMeta); mk != "" {
					it.MediaKind = mk
				}
				if d := inferWatchLaterDurationSec(*wlMeta); d > 0 {
					it.DurationSec = d
				}
			}
		case "partial":
			it.CacheState = WatchLaterCachePartial
			it.LastError = sanitizeWatchLaterError(t.ErrorMessage)
			if wlMeta != nil {
				it.SizeBytes = wlMeta.TotalBytes
				if c := extractWatchLaterCoverRel(*wlMeta); c != "" {
					it.CoverRel = c
				}
			}
		case "failed":
			hasLocalCache := it.CacheState == WatchLaterCacheCached || it.CacheState == WatchLaterCachePartial
			if !hasLocalCache && wlMeta == nil && rt.libStore != nil {
				if m, ok, mErr := rt.libStore.GetItemMetaOnly(itemKey); mErr == nil && ok && (m.Status == "complete" || m.Status == "partial") {
					hasLocalCache = true
				}
			}
			if isWatchLaterUnderReviewMsg(t.ErrorMessage) {
				if !hasLocalCache {
					it.CacheState = WatchLaterCacheFailed
				}
			} else {
				switch t.ErrorKind {
				case site.ErrKindUnavailable:
					it.RemoteState = WatchLaterRemoteUpstreamDeleted
					if !hasLocalCache {
						it.CacheState = WatchLaterCacheNeverCachedDead
					}
				case site.ErrKindForbidden:
					it.RemoteState = WatchLaterRemoteUpstreamUnavailable
					if !hasLocalCache {
						it.CacheState = WatchLaterCacheNeverCachedDead
					}
				default:
					if !hasLocalCache {
						it.CacheState = WatchLaterCacheFailed
					}
				}
			}
			it.LastError = sanitizeWatchLaterError(t.ErrorMessage)
		case "paused":
			if it.CacheState == WatchLaterCacheDownloading {
				it.CacheState = WatchLaterCacheQueued
			}
			if t.ErrorMessage != "" {
				it.LastError = sanitizeWatchLaterError(t.ErrorMessage)
			}
		case "canceled":
			if it.CacheState == WatchLaterCacheDownloading {
				it.CacheState = WatchLaterCacheQueued
			}
		}
		return nil
	})
	if rt.b != nil && rt.b.events != nil {
		if err == nil && updated {
			rt.b.events.PublishSite(EventWatchLaterUpdated, t.Site, "task:"+t.Status+":"+itemKey)
		}
		rt.b.events.PublishSite(EventWatchLaterTasksUpdated, t.Site, "task:"+t.Status+":"+firstNonEmpty(t.TaskID, itemKey))
	}
}

func (rt *watchLaterRuntime) hasActiveDownloadTaskForItem(itemKey string) bool {
	if rt == nil || rt.dl == nil || strings.TrimSpace(itemKey) == "" {
		return false
	}
	tasks, err := rt.dl.ListNonTerminalTasks()
	if err != nil {
		return false
	}
	for _, t := range tasks {
		if !strings.EqualFold(watchLaterTaskItemKey(t), itemKey) {
			continue
		}
		if t.Status == "running" || t.Status == "queued" || t.Status == "paused" || strings.HasPrefix(t.Status, "paused_") {
			return true
		}
	}
	return false
}

func (rt *watchLaterRuntime) computeSchedulerHint(active []WatchLaterTaskEntry) string {
	if rt == nil || rt.b == nil {
		return ""
	}
	hasQueuedAny := false
	hasQueuedAuto := false
	autoQueuedSites := make([]site.ID, 0, 4)
	seenSite := make(map[site.ID]bool, 4)

	for _, e := range active {
		if e.Status != "queued" {
			continue
		}
		hasQueuedAny = true
		if e.Source == "" || strings.EqualFold(e.Source, "auto") {
			hasQueuedAuto = true
			if sid, ok := site.ParseID(e.Site); ok && !seenSite[sid] {
				seenSite[sid] = true
				autoQueuedSites = append(autoQueuedSites, sid)
			}
		}
	}

	if hasQueuedAny && rt.b.isCacheMigrationRunning() {
		return "缓存目录迁移进行中，稍后再看下载已暂停等待"
	}
	if !hasQueuedAuto {
		return ""
	}
	if !rt.forceContinue.Load() {
		var liveSites, mainSites []string
		for _, sid := range autoQueuedSites {
			label := site.DisplayName(string(sid))
			if label == "" {
				label = string(sid)
			}
			switch rt.primaryWorkReasonForSite(sid) {
			case "live":
				liveSites = append(liveSites, label)
			case "main":
				mainSites = append(mainSites, label)
			}
		}
		var parts []string
		if len(liveSites) > 0 {
			parts = append(parts, fmt.Sprintf("%s正在录制直播", strings.Join(liveSites, "、")))
		}
		if len(mainSites) > 0 {
			parts = append(parts, fmt.Sprintf("%s主下载队列正在运行", strings.Join(mainSites, "、")))
		}
		if len(parts) > 0 {
			return strings.Join(parts, "，") + "，这些站点的稍后再看自动缓存已让步，结束后自动继续；其他站点照常缓存"
		}
	}
	if rt.b.subs != nil && len(autoQueuedSites) > 0 {
		var backoffSites, reserveSites, budgetSites []string
		for _, sid := range autoQueuedSites {
			siteName := string(sid)
			label := site.DisplayName(siteName)
			if label == "" {
				label = siteName
			}
			if inBackoff, _ := rt.b.subs.IsSiteInBackoff(siteName); inBackoff {
				backoffSites = append(backoffSites, label)
				continue
			}
			if allowed, _ := rt.b.subs.SiteBackgroundQuotaStatus(siteName, 1); !allowed {
				reserveSites = append(reserveSites, label)
				continue
			}
			if allowed, _ := rt.canUseAutoQuotaSubBudget(sid); !allowed {
				budgetSites = append(budgetSites, label)
			}
		}
		if len(backoffSites) > 0 {
			return fmt.Sprintf("%s正处于限流或风控退避期，稍后再看自动缓存已让步等待恢复", strings.Join(backoffSites, "、"))
		}
		if len(reserveSites) > 0 {
			return fmt.Sprintf("%s已触及订阅定时检查 25%% 额度预留线，稍后再看自动缓存已让步", strings.Join(reserveSites, "、"))
		}
		if len(budgetSites) > 0 {
			return fmt.Sprintf("%s本小时稍后再看自动缓存已达 20%% 子预算上限，额度窗口恢复后自动继续", strings.Join(budgetSites, "、"))
		}
	}
	return ""
}

// onMainLibraryItemSaved implements bidirectional deduplication (Scenario B):
// when an item is saved as complete in the main Media Library, any matching active
// Watch-Later entry converts to library_ref and releases its duplicate Watch-Later files
// while preserving the user's inbox_state.
func (rt *watchLaterRuntime) onMainLibraryItemSaved(meta library.ItemMetadata) {
	if rt == nil || rt.store == nil || rt.b == nil || meta.Status != "complete" || meta.IsArchivedSnapshot() {
		return
	}
	existing, ok, err := rt.store.GetItem(meta.ItemKey)
	if err != nil || !ok {
		return
	}
	if existing.InboxState == WatchLaterInboxDismissed || existing.InboxState == WatchLaterInboxPromoted {
		return
	}
	if existing.CacheState == WatchLaterCacheLibraryRef && existing.LibraryRefKey == meta.ItemKey {
		return
	}

	itemKey := meta.ItemKey
	coverRel := extractWatchLaterCoverRel(meta)
	mediaKind := inferWatchLaterMediaKind(meta)
	dur := inferWatchLaterDurationSec(meta)

	rt.b.goBg(func(ctx context.Context) {
		unlockMain, err := rt.b.dl.LockItem(ctx, itemKey)
		if err != nil {
			return
		}
		defer unlockMain()
		unlockWL, err := rt.dl.LockItem(ctx, itemKey)
		if err != nil {
			return
		}
		defer unlockWL()

		// Re-check main library truth under lock.
		if m, mOK, mErr := rt.b.lib.GetItemMetaOnly(itemKey); mErr != nil || !mOK || m.Status != "complete" {
			return
		}
		rt.cancelDownloadTasksForItem(itemKey)
		_, changed, uErr := rt.store.UpdateItem(itemKey, func(it *WatchLaterItemDTO) error {
			if it.InboxState == WatchLaterInboxDismissed || it.InboxState == WatchLaterInboxPromoted {
				return nil
			}
			it.CacheState = WatchLaterCacheLibraryRef
			it.LibraryRefKey = itemKey
			it.SizeBytes = 0
			it.LastError = ""
			if coverRel != "" {
				it.CoverRel = coverRel
			}
			if mediaKind != "" {
				it.MediaKind = mediaKind
			}
			if dur > 0 && it.DurationSec == 0 {
				it.DurationSec = dur
			}
			return nil
		})
		if uErr != nil || !changed {
			return
		}
		// Safely delete duplicate Watch-Later disk copy (never touches main library!).
		if _, hasWL, _ := rt.libStore.GetItemMetaOnly(itemKey); hasWL {
			_ = rt.libStore.DeleteItem(itemKey, true)
		}
		if rt.b.events != nil {
			rt.b.events.PublishSite(EventWatchLaterUpdated, meta.Site, "dedup:"+itemKey)
		}
	})
}

// onMainLibraryItemDeleted handles a main Media Library deletion for any Watch-Later
// item referencing it via library_ref: downgrades cache_state cleanly without touching
// user inbox_state.
func (rt *watchLaterRuntime) onMainLibraryItemDeleted(meta library.ItemMetadata, deleteFiles bool) {
	if rt == nil || rt.store == nil || !deleteFiles || meta.ItemKey == "" {
		return
	}
	refs, err := rt.store.ListByLibraryRefKey(meta.ItemKey)
	if err != nil || len(refs) == 0 {
		return
	}
	for _, ref := range refs {
		_, _, _ = rt.store.UpdateItem(ref.ItemKey, func(it *WatchLaterItemDTO) error {
			if it.CacheState != WatchLaterCacheLibraryRef || it.LibraryRefKey != meta.ItemKey {
				return nil
			}
			it.LibraryRefKey = ""
			if it.RemoteState == WatchLaterRemoteUpstreamDeleted || it.RemoteState == WatchLaterRemoteUpstreamUnavailable {
				it.CacheState = WatchLaterCacheNeverCachedDead
			} else {
				it.CacheState = WatchLaterCacheQueued
			}
			return nil
		})
	}
	if rt.b != nil && rt.b.events != nil {
		rt.b.events.PublishSite(EventWatchLaterUpdated, meta.Site, "lib_deleted:"+meta.ItemKey)
	}
}

func (rt *watchLaterRuntime) cancelDownloadTasksForItem(itemKey string) {
	if rt == nil || rt.dl == nil || strings.TrimSpace(itemKey) == "" {
		return
	}
	tasks, err := rt.dl.ListNonTerminalTasks()
	if err != nil {
		return
	}
	for _, t := range tasks {
		tKey := strings.TrimSpace(t.ItemKey)
		if tKey == "" {
			tKey = library.CanonicalItemKey(t.Site, t.Kind, t.TargetID)
		}
		if strings.EqualFold(tKey, itemKey) {
			_, _ = rt.dl.Cancel(t.TaskID)
		}
	}
}

func (rt *watchLaterRuntime) liveProgressFor(itemKey string) float64 {
	if rt == nil {
		return 0
	}
	rt.liveProgressMu.RLock()
	p := rt.liveProgress[itemKey]
	rt.liveProgressMu.RUnlock()
	return p
}

func (rt *watchLaterRuntime) liveTelemetryFor(taskID string) wlLiveTaskTelemetry {
	if rt == nil || taskID == "" {
		return wlLiveTaskTelemetry{}
	}
	rt.liveProgressMu.RLock()
	tel := rt.liveTelemetry[taskID]
	rt.liveProgressMu.RUnlock()
	return tel
}

// canUseAutoQuotaSubBudget enforces Watch-Later's strict 20% rolling-hour automatic
// quota sub-budget per site AND yields whenever remaining site quota hits the
// subscription scheduler's 25% scheduled-check reserve.
func (rt *watchLaterRuntime) canUseAutoQuotaSubBudget(sid site.ID) (bool, string) {
	if rt == nil || rt.b == nil || rt.b.subs == nil {
		return true, ""
	}
	siteName := string(sid)
	if active, _ := rt.b.subs.IsSiteInBackoff(siteName); active {
		return false, WatchLaterSyncPausedBackoff
	}
	// Check 25% scheduled-check reserve first.
	if allowed, _ := rt.b.subs.SiteBackgroundQuotaStatus(siteName, 1); !allowed {
		return false, WatchLaterSyncPausedQuota
	}
	// Enforce strict 20% hourly sub-budget for Watch-Later automatic requests.
	hourlyLimit := rt.b.subs.SiteHourlyQuota(siteName)
	subBudget := hourlyLimit / 5
	if subBudget < 1 {
		subBudget = 1
	}
	now := rt.clock.Now().UTC()
	cutoff := now.Add(-time.Hour).Unix()

	rt.autoQuotaMu.Lock()
	defer rt.autoQuotaMu.Unlock()
	stamps := rt.autoQuotaStamps[siteName]
	kept := stamps[:0]
	for _, ts := range stamps {
		if ts > cutoff {
			kept = append(kept, ts)
		}
	}
	rt.autoQuotaStamps[siteName] = kept
	if len(kept) >= subBudget {
		return false, WatchLaterSyncPausedQuota
	}
	return true, ""
}

func (rt *watchLaterRuntime) consumeAutoQuotaSubBudget(sid site.ID) error {
	if rt == nil || rt.b == nil || rt.b.subs == nil {
		return nil
	}
	siteName := string(sid)
	if active, _ := rt.b.subs.IsSiteInBackoff(siteName); active {
		return &site.Error{Site: sid, Kind: site.ErrKindBackoff, Message: "自动请求仍在退避期"}
	}
	if allowed, _ := rt.b.subs.SiteBackgroundQuotaStatus(siteName, 1); !allowed {
		return &site.Error{Site: sid, Kind: site.ErrKindQuota, Message: "已触及订阅定时检查 25% 额度预留线，稍后再看自动请求已让步"}
	}
	hourlyLimit := rt.b.subs.SiteHourlyQuota(siteName)
	subBudget := hourlyLimit / 5
	if subBudget < 1 {
		subBudget = 1
	}
	now := rt.clock.Now().UTC()
	cutoff := now.Add(-time.Hour).Unix()

	rt.autoQuotaMu.Lock()
	defer rt.autoQuotaMu.Unlock()
	stamps := rt.autoQuotaStamps[siteName]
	kept := stamps[:0]
	for _, ts := range stamps {
		if ts > cutoff {
			kept = append(kept, ts)
		}
	}
	if len(kept) >= subBudget {
		rt.autoQuotaStamps[siteName] = kept
		return &site.Error{Site: sid, Kind: site.ErrKindQuota, Message: "稍后再看本小时自动请求已达 20% 子预算上限"}
	}
	kept = append(kept, now.Unix())
	rt.autoQuotaStamps[siteName] = kept
	return nil
}

func (b *Backend) siteAutomaticRequestAllowedFor(sid site.ID, source string) error {
	if b == nil || b.subs == nil {
		return nil
	}
	if source == "watchlater" && b.wl != nil {
		if err := b.wl.consumeAutoQuotaSubBudget(sid); err != nil {
			return err
		}
	}
	if source == x.AutomaticSourceLinkExpand {
		if err := b.consumeXLinkSubBudget(sid); err != nil {
			return err
		}
	}
	return b.subs.SiteAutomaticRequestAllowedFor(string(sid), source)
}

func watchLaterHasExistingMediaRoot(wlDir, dataDir string) bool {
	if _, err := os.Stat(wlDir); err == nil {
		return true
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, watchLaterRootsFileName))
	if err != nil {
		return false
	}
	var payload struct {
		Roots []string `json:"roots"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return false
	}
	for _, r := range payload.Roots {
		if clean := strings.TrimSpace(r); clean != "" {
			if _, err := os.Stat(clean); err == nil {
				return true
			}
		}
	}
	return false
}

func backfillWatchLaterItemsFromLibStore(wlLibStore *library.Store, wlStore *watchLaterStore) error {
	if wlLibStore == nil || wlStore == nil {
		return nil
	}
	items, err := wlLibStore.ListItems(library.FeedFilter{})
	if err != nil {
		return err
	}
	for _, meta := range items {
		if strings.TrimSpace(meta.ItemKey) == "" {
			continue
		}
		if _, exists, gErr := wlStore.GetItem(meta.ItemKey); gErr == nil && exists {
			continue
		}
		cacheState := WatchLaterCacheCached
		switch meta.Status {
		case "partial":
			cacheState = WatchLaterCachePartial
		case "missing_files", "failed":
			cacheState = WatchLaterCacheFailed
		}
		rawID := strings.TrimSpace(meta.RawID)
		if rawID == "" {
			rawID = library.NormalizeRawID(meta.Kind, meta.ID)
		}
		_, authorUID := library.NormalizeAuthorUID(meta.Site, meta.Author.UID, meta.Author.Mid)
		bookmarkedAt := meta.PubTs
		if meta.CachedAt != "" {
			if t, pErr := time.Parse(time.RFC3339, meta.CachedAt); pErr == nil && t.Unix() > 0 {
				bookmarkedAt = t.Unix()
			}
		}
		_, _, _ = wlStore.UpsertDiscovered(WatchLaterItemDTO{
			ItemKey:        meta.ItemKey,
			Site:           meta.Site,
			Kind:           meta.Kind,
			RawID:          rawID,
			AuthorUID:      authorUID,
			AuthorName:     meta.Author.Name,
			AuthorUniqueID: meta.Author.UniqueID,
			Title:          meta.Title,
			CanonicalURL:   meta.URL,
			MediaKind:      inferWatchLaterMediaKind(meta),
			CoverRel:       extractWatchLaterCoverRel(meta),
			BookmarkedAt:   bookmarkedAt,
			PubTs:          meta.PubTs,
			InboxState:     WatchLaterInboxUnread,
			CacheState:     cacheState,
			RemoteState:    WatchLaterRemoteActive,
			SizeBytes:      meta.TotalBytes,
			DurationSec:    inferWatchLaterDurationSec(meta),
		})
	}
	return nil
}

func isWatchLaterUnderReviewMsg(msg string) bool {
	s := strings.TrimSpace(msg)
	if s == "" {
		return false
	}
	return strings.Contains(s, "审核中") || strings.Contains(s, "62004")
}

func (rt *watchLaterRuntime) recordAutoQuotaToken(sid site.ID) {
	if rt == nil {
		return
	}
	siteName := string(sid)
	now := rt.clock.Now().UTC()
	cutoff := now.Add(-time.Hour).Unix()
	rt.autoQuotaMu.Lock()
	stamps := rt.autoQuotaStamps[siteName]
	kept := stamps[:0]
	for _, ts := range stamps {
		if ts > cutoff {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now.Unix())
	rt.autoQuotaStamps[siteName] = kept
	rt.autoQuotaMu.Unlock()
}

func (rt *watchLaterRuntime) distinctAuthorRefs() []library.AuthorRef {
	if rt == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var out []library.AuthorRef
	add := func(refs []library.AuthorRef) {
		for _, r := range refs {
			k := r.Site + ":" + r.UID
			if _, ok := seen[k]; !ok && r.Site != "" && r.UID != "" {
				seen[k] = struct{}{}
				out = append(out, r)
			}
		}
	}
	if rt.libStore != nil {
		if refs, err := rt.libStore.DistinctAuthorRefs(); err == nil {
			add(refs)
		}
	}
	if rt.store != nil {
		if refs, err := rt.store.DistinctAuthorRefs(); err == nil {
			add(refs)
		}
	}
	return out
}

func (rt *watchLaterRuntime) randomDurationBetween(minD, maxD time.Duration) time.Duration {
	if minD <= 0 && maxD <= 0 {
		return 0
	}
	if maxD <= minD {
		return minD
	}
	span := maxD - minD
	if rt != nil && rt.rand != nil {
		spanMs := int(span / time.Millisecond)
		if spanMs <= 0 {
			return minD
		}
		return minD + time.Duration(rt.rand(spanMs+1))*time.Millisecond
	}
	// Deterministic fallback midpoint when no rand source injected; real runtime uses time jitter.
	n := time.Now().UnixNano() % (int64(span) + 1)
	if n < 0 {
		n = -n
	}
	return minD + time.Duration(n)
}

func (rt *watchLaterRuntime) sleepContext(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (rt *watchLaterRuntime) tryMarkSyncing(siteName string) bool {
	rt.syncMu.Lock()
	defer rt.syncMu.Unlock()
	if rt.syncing[siteName] {
		return false
	}
	rt.syncing[siteName] = true
	return true
}

func (rt *watchLaterRuntime) unmarkSyncing(siteName string) {
	rt.syncMu.Lock()
	delete(rt.syncing, siteName)
	rt.syncMu.Unlock()
}

// WatchLaterStore returns the isolated Watch-Later library store (used in tests and diagnostics).
func (b *Backend) WatchLaterLibraryStore() *library.Store {
	if b == nil || b.wl == nil {
		return nil
	}
	return b.wl.libStore
}

// WatchLaterDownloadManager returns the isolated Watch-Later download manager (used in tests).
func (b *Backend) WatchLaterDownloadManager() *download.Manager {
	if b == nil || b.wl == nil {
		return nil
	}
	return b.wl.dl
}

// helper used by sync/verify when slicing keys safely.
func uniqueNonEmptyStrings(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// errWatchLaterNotInitialized is returned on remote profile or uninitialized backend.
var errWatchLaterUnavailable = &site.Error{
	Kind:    site.ErrKindUnavailable,
	Message: "稍后再看功能仅在桌面端可用",
}

func (b *Backend) requireWatchLater() (*watchLaterRuntime, error) {
	if err := b.requireDesktop(); err != nil {
		return nil, err
	}
	if b == nil || b.wl == nil || b.wl.store == nil {
		return nil, errWatchLaterUnavailable
	}
	return b.wl, nil
}

// Check if error indicates a site-level stop (never misclassify item!).
func isWatchLaterTransientOrStopErr(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch site.KindOf(err) {
	case site.ErrKindRateLimited,
		site.ErrKindRiskControl,
		site.ErrKindAuthRequired,
		site.ErrKindQuota,
		site.ErrKindBackoff,
		site.ErrKindNetwork,
		site.ErrKindSchemaChanged:
		return true
	default:
		return false
	}
}
