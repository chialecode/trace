package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
)

// Cache root migration lifecycle states.
const (
	CacheMigrationIdle      = "idle"
	CacheMigrationRunning   = "running"
	CacheMigrationCompleted = "completed"
	CacheMigrationFailed    = "failed"
	CacheMigrationCanceled  = "canceled"
)

// CacheRootMigrationStatus describes the live or most recent cache root
// migration managed by Backend. All text fields are sanitized and contain no
// credentials, URLs, or secrets.
type CacheRootMigrationStatus struct {
	RunID         uint64 `json:"runId"`
	Running       bool   `json:"running"`
	Status        string `json:"status"`          // "idle", "running", "completed", "failed", "canceled"
	Stage         string `json:"stage,omitempty"` // "scanning", "copying", "indexing", "cleaning"
	MoveExisting  bool   `json:"moveExisting"`
	TargetDir     string `json:"targetDir,omitempty"`
	DoneItems     int    `json:"doneItems"`
	TotalItems    int    `json:"totalItems"`
	CopiedFiles   int    `json:"copiedFiles"`
	TotalFiles    int    `json:"totalFiles"`
	CopiedBytes   int64  `json:"copiedBytes"`
	TotalBytes    int64  `json:"totalBytes"`
	IndexedItems  int    `json:"indexedItems"`
	LastSummary   string `json:"lastSummary,omitempty"`
	LastError     string `json:"lastError,omitempty"`
	StartedAt     string `json:"startedAt,omitempty"`
	FinishedAt    string `json:"finishedAt,omitempty"`
	NoticePending bool   `json:"noticePending,omitempty"`
}

type cacheMigrationState struct {
	status        CacheRootMigrationStatus
	cancel        context.CancelFunc
	doneCh        chan struct{}
	lastReport    library.RebuildReport
	lastRawErr    error
	lastPubAt     time.Time
	shutdownAbort bool
}

var errCacheMigrationActive = &site.Error{
	Kind:    site.ErrKindBadRequest,
	Message: "正在迁移缓存位置，请等待迁移完成后再操作",
}

func (b *Backend) isCacheMigrationRunning() bool {
	if b == nil {
		return false
	}
	b.cacheMigMu.Lock()
	running := b.cacheMig.status.Running
	b.cacheMigMu.Unlock()
	return running
}

func (b *Backend) cacheMigrationBlockErr() error {
	if b.isCacheMigrationRunning() {
		return errCacheMigrationActive
	}
	return nil
}

func (b *Backend) activeLiveRecordingCount() int {
	if b == nil || b.live == nil {
		return 0
	}
	n := 0
	for _, r := range b.live.ListRooms() {
		if r.Recording {
			n++
		}
	}
	return n
}

// CacheRootMigrationStatus returns a snapshot of the active or most recent
// cache root migration.
func (b *Backend) CacheRootMigrationStatus() CacheRootMigrationStatus {
	if b == nil {
		return CacheRootMigrationStatus{Status: CacheMigrationIdle}
	}
	b.cacheMigMu.Lock()
	st := b.cacheMig.status
	b.cacheMigMu.Unlock()
	if st.Status == "" {
		st.Status = CacheMigrationIdle
	}
	return st
}

// AckCacheRootMigrationNotice marks the finished migration run's UI toast as
// presented so reopening the window from tray does not show duplicate notices.
func (b *Backend) AckCacheRootMigrationNotice(runID uint64) {
	if b == nil {
		return
	}
	b.cacheMigMu.Lock()
	if runID == 0 || b.cacheMig.status.RunID == runID {
		b.cacheMig.status.NoticePending = false
	}
	b.cacheMigMu.Unlock()
}

// StartCacheRootMigration switches the active cache root and, when moveExisting
// is true, migrates registered cache files asynchronously under Backend's
// background lifecycle context so closing the UI window to tray never stops it.
func (b *Backend) StartCacheRootMigration(newDir string, moveExisting bool) (CacheRootMigrationStatus, error) {
	if err := b.requireDesktop(); err != nil {
		return b.CacheRootMigrationStatus(), err
	}
	if err := b.requireAnyLogin(); err != nil {
		return b.CacheRootMigrationStatus(), err
	}
	cleanDir, err := library.ValidateCacheDirPath(newDir)
	if err != nil {
		return b.CacheRootMigrationStatus(), &site.Error{Kind: site.ErrKindBadRequest, Message: err.Error(), Err: err}
	}

	b.cacheMigMu.Lock()
	if b.cacheMig.status.Running {
		cur := b.cacheMig.status
		b.cacheMigMu.Unlock()
		return cur, &site.Error{Kind: site.ErrKindConflict, Message: "缓存位置迁移正在进行中"}
	}
	prevStatus := b.cacheMig.status
	// Reserve the single-flight slot before inspecting concurrent subsystems so
	// no new downloads, queue steps, transfers, or recordings can start in the race window.
	b.cacheMig.status.Running = true
	b.cacheMigMu.Unlock()

	abortReservation := func() {
		b.cacheMigMu.Lock()
		b.cacheMig.status = prevStatus
		b.cacheMigMu.Unlock()
		if b.queue != nil {
			b.queue.wakeAllSites()
		}
	}

	if !moveExisting {
		if err := b.changeCacheRootOnly(cleanDir); err != nil {
			abortReservation()
			return b.CacheRootMigrationStatus(), err
		}
		now := time.Now().UTC().Format(time.RFC3339)
		b.cacheMigMu.Lock()
		runID := prevStatus.RunID + 1
		b.cacheMig.status = CacheRootMigrationStatus{
			RunID:         runID,
			Running:       false,
			Status:        CacheMigrationCompleted,
			MoveExisting:  false,
			TargetDir:     cleanDir,
			LastSummary:   "已切换缓存保存位置（旧缓存留在原处继续访问）",
			StartedAt:     now,
			FinishedAt:    now,
			NoticePending: true,
		}
		b.cacheMig.lastReport = library.RebuildReport{}
		b.cacheMig.lastRawErr = nil
		snap := b.cacheMig.status
		b.cacheMigMu.Unlock()

		if b.queue != nil {
			b.queue.wakeAllSites()
		}
		b.events.Publish(EventSettingsChanged, "updated")
		b.events.Publish(EventLibraryChanged, "migrated")
		b.events.Publish(EventCacheMigrationUpdated, CacheMigrationCompleted)
		return snap, nil
	}

	if b.activeLiveRecordingCount() > 0 {
		abortReservation()
		return b.CacheRootMigrationStatus(), &site.Error{Kind: site.ErrKindBadRequest, Message: "有直播正在录制，请先停止录制后再迁移缓存目录"}
	}
	if b.hasActiveTransferJobs() {
		abortReservation()
		return b.CacheRootMigrationStatus(), &site.Error{Kind: site.ErrKindBadRequest, Message: "有导入或导出任务正在进行，请等待完成后再迁移缓存目录"}
	}
	if b.queue != nil && b.queue.hasRunningStep() {
		abortReservation()
		return b.CacheRootMigrationStatus(), &site.Error{Kind: site.ErrKindBadRequest, Message: "有缓存队列正在执行，请先暂停后再迁移缓存目录"}
	}

	curSettings := b.settings.Get()
	curSettings.CacheDir, curSettings.CacheRoot = cleanDir, cleanDir
	if _, err := b.settings.PreviewUpdate(curSettings); err != nil {
		abortReservation()
		return b.CacheRootMigrationStatus(), err
	}

	releaseDL, err := b.dl.AcquireIdleBarrier()
	if err != nil {
		abortReservation()
		return b.CacheRootMigrationStatus(), err
	}

	b.bgMu.Lock()
	closing := b.bgClosing || b.bgCtx == nil || b.bgCtx.Err() != nil
	parentCtx := b.bgCtx
	b.bgMu.Unlock()
	if closing {
		releaseDL()
		abortReservation()
		return b.CacheRootMigrationStatus(), &site.Error{Kind: site.ErrKindUnavailable, Message: "后端正在关闭，无法开始迁移"}
	}

	migCtx, migCancel := context.WithCancel(parentCtx)
	doneCh := make(chan struct{})
	now := time.Now().UTC().Format(time.RFC3339)

	b.cacheMigMu.Lock()
	runID := prevStatus.RunID + 1
	b.cacheMig.status = CacheRootMigrationStatus{
		RunID:        runID,
		Running:      true,
		Status:       CacheMigrationRunning,
		Stage:        "scanning",
		MoveExisting: true,
		TargetDir:    cleanDir,
		StartedAt:    now,
	}
	b.cacheMig.cancel = migCancel
	b.cacheMig.doneCh = doneCh
	b.cacheMig.lastReport = library.RebuildReport{}
	b.cacheMig.lastRawErr = nil
	b.cacheMig.lastPubAt = time.Now()
	b.cacheMig.shutdownAbort = false
	snap := b.cacheMig.status
	b.cacheMigMu.Unlock()

	started := b.goBg(func(context.Context) {
		b.runCacheRootMigration(migCtx, migCancel, doneCh, releaseDL, cleanDir)
	})
	if !started {
		migCancel()
		releaseDL()
		close(doneCh)
		b.cacheMigMu.Lock()
		b.cacheMig.status = prevStatus
		b.cacheMig.cancel = nil
		b.cacheMig.doneCh = nil
		b.cacheMigMu.Unlock()
		if b.queue != nil {
			b.queue.wakeAllSites()
		}
		return b.CacheRootMigrationStatus(), &site.Error{Kind: site.ErrKindUnavailable, Message: "后端正在关闭，无法开始迁移"}
	}

	b.logInfo("cache root migration started")
	b.events.Publish(EventCacheMigrationUpdated, "started")
	return snap, nil
}

func (b *Backend) changeCacheRootOnly(cleanDir string) error {
	b.settingsMu.Lock()
	prev := b.settings.Get()
	next := prev
	next.CacheDir, next.CacheRoot = cleanDir, cleanDir
	preview, err := b.settings.PreviewUpdate(next)
	if err != nil {
		b.settingsMu.Unlock()
		return err
	}
	persist := func() error {
		_, err := b.settings.Update(preview)
		return err
	}
	if !samePath(prev.CacheDir, preview.CacheDir) {
		err = b.lib.ChangeCacheDir(preview.CacheDir, persist)
	} else {
		err = persist()
	}
	b.settingsMu.Unlock()
	return err
}

func (b *Backend) runCacheRootMigration(
	migCtx context.Context,
	migCancel context.CancelFunc,
	doneCh chan struct{},
	releaseDL func(),
	cleanDir string,
) {
	defer close(doneCh)
	defer migCancel()
	defer releaseDL()
	defer func() {
		if b.queue != nil {
			b.queue.wakeAllSites()
		}
	}()

	opts := library.CacheMigrationOptions{
		Persist: func() error {
			b.settingsMu.Lock()
			defer b.settingsMu.Unlock()
			cur := b.settings.Get()
			cur.CacheDir, cur.CacheRoot = cleanDir, cleanDir
			preview, err := b.settings.PreviewUpdate(cur)
			if err != nil {
				return err
			}
			_, err = b.settings.Update(preview)
			return err
		},
		OnProgress: func(p library.CacheMigrationProgress) {
			b.cacheMigMu.Lock()
			stageChanged := b.cacheMig.status.Stage != p.Stage
			b.cacheMig.status.Stage = p.Stage
			b.cacheMig.status.DoneItems = p.DoneItems
			b.cacheMig.status.TotalItems = p.TotalItems
			b.cacheMig.status.CopiedFiles = p.CopiedFiles
			b.cacheMig.status.TotalFiles = p.TotalFiles
			b.cacheMig.status.CopiedBytes = p.CopiedBytes
			b.cacheMig.status.TotalBytes = p.TotalBytes
			now := time.Now()
			shouldPub := stageChanged || now.Sub(b.cacheMig.lastPubAt) >= 150*time.Millisecond
			if shouldPub {
				b.cacheMig.lastPubAt = now
			}
			b.cacheMigMu.Unlock()
			if shouldPub {
				b.events.Publish(EventCacheMigrationUpdated, "progress")
			}
		},
	}

	rep, err := b.lib.MigrateCacheDirContext(migCtx, cleanDir, true, opts)

	// Release the download idle barrier before publishing terminal events so
	// callers reacting to completion can immediately start downloads again.
	releaseDL()

	now := time.Now().UTC().Format(time.RFC3339)
	b.cacheMigMu.Lock()
	shutdownAbort := b.cacheMig.shutdownAbort
	b.cacheMig.cancel = nil
	b.cacheMig.lastReport = rep
	b.cacheMig.lastRawErr = err
	b.cacheMig.status.Running = false
	b.cacheMig.status.Stage = ""
	b.cacheMig.status.FinishedAt = now
	switch {
	case errors.Is(err, context.Canceled):
		b.cacheMig.status.Status = CacheMigrationCanceled
		b.cacheMig.status.LastSummary = "已取消缓存位置迁移，原缓存文件已保留"
		b.cacheMig.status.LastError = ""
		b.cacheMig.status.NoticePending = !shutdownAbort
	case err != nil:
		b.cacheMig.status.Status = CacheMigrationFailed
		b.cacheMig.status.LastSummary = ""
		b.cacheMig.status.LastError = b.sanitizeLogLine(err.Error())
		b.cacheMig.status.NoticePending = !shutdownAbort
	default:
		b.cacheMig.status.Status = CacheMigrationCompleted
		b.cacheMig.status.IndexedItems = rep.Indexed
		b.cacheMig.status.LastSummary = fmt.Sprintf("已切换缓存目录，索引 %d 项", rep.Indexed)
		b.cacheMig.status.LastError = ""
		b.cacheMig.status.NoticePending = true
	}
	finalStatus := b.cacheMig.status.Status
	doneItems := b.cacheMig.status.DoneItems
	copiedFiles := b.cacheMig.status.CopiedFiles
	b.cacheMigMu.Unlock()

	if b.queue != nil {
		b.queue.wakeAllSites()
	}

	switch finalStatus {
	case CacheMigrationCompleted:
		b.logInfo(fmt.Sprintf("cache root migration completed: items=%d files=%d indexed=%d", doneItems, copiedFiles, rep.Indexed))
		b.events.Publish(EventSettingsChanged, "updated")
		b.events.Publish(EventLibraryChanged, "migrated")
	case CacheMigrationCanceled:
		b.logInfo("cache root migration canceled and rolled back")
	default:
		b.logError("MigrateCacheDir", err)
	}
	b.events.Publish(EventCacheMigrationUpdated, finalStatus)
}

// CancelCacheRootMigration requests cancellation of an ongoing cache root
// migration. Incomplete destination copies are rolled back cleanly while
// leaving original files and settings untouched.
func (b *Backend) CancelCacheRootMigration() (CacheRootMigrationStatus, error) {
	if b == nil {
		return CacheRootMigrationStatus{Status: CacheMigrationIdle}, nil
	}
	b.cacheMigMu.Lock()
	cancel := b.cacheMig.cancel
	st := b.cacheMig.status
	b.cacheMigMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if st.Status == "" {
		st.Status = CacheMigrationIdle
	}
	return st, nil
}

// cancelCacheMigrationAndWait cancels any active cache root migration and waits
// for rollback and barrier release to complete before shutdown continues.
func (b *Backend) cancelCacheMigrationAndWait(shutdown bool) {
	if b == nil {
		return
	}
	b.cacheMigMu.Lock()
	if !b.cacheMig.status.Running {
		b.cacheMigMu.Unlock()
		return
	}
	if shutdown {
		b.cacheMig.shutdownAbort = true
	}
	cancel := b.cacheMig.cancel
	doneCh := b.cacheMig.doneCh
	b.cacheMigMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if doneCh != nil {
		<-doneCh
	}
}

// MigrateCacheDir changes the active cache directory, optionally moves existing
// files, and waits for completion before returning. Desktop UI callers should
// prefer StartCacheRootMigration so the migration runs asynchronously in the
// backend and survives closing the window to tray.
func (b *Backend) MigrateCacheDir(newDir string, moveExisting bool) (library.RebuildReport, error) {
	st, err := b.StartCacheRootMigration(newDir, moveExisting)
	if err != nil {
		return library.RebuildReport{}, err
	}
	if !st.Running {
		return library.RebuildReport{}, nil
	}
	b.cacheMigMu.Lock()
	var doneCh chan struct{}
	if b.cacheMig.status.RunID == st.RunID {
		doneCh = b.cacheMig.doneCh
	}
	b.cacheMigMu.Unlock()
	if doneCh != nil {
		<-doneCh
	}
	b.cacheMigMu.Lock()
	rep := b.cacheMig.lastReport
	migErr := b.cacheMig.lastRawErr
	b.cacheMigMu.Unlock()
	return rep, migErr
}

func formatCacheMigrationDiagStatus(st CacheRootMigrationStatus) string {
	if !st.Running {
		return ""
	}
	switch strings.TrimSpace(st.Stage) {
	case "copying":
		if st.TotalItems > 0 {
			return fmt.Sprintf("正在迁移缓存位置（%d / %d 项）", st.DoneItems, st.TotalItems)
		}
		return "正在迁移缓存位置"
	case "indexing":
		return "正在迁移缓存位置（更新索引）"
	case "cleaning":
		return "正在迁移缓存位置（清理原文件）"
	default:
		return "正在迁移缓存位置（扫描中）"
	}
}
