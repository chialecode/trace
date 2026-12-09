package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/player"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/storage"
)

func bindTestMainQueue(app *App) func() {
	mainQueue := make(chan func(), 256)
	app.BindEventLoop(func(fn func()) {
		select {
		case mainQueue <- fn:
		default:
		}
	})
	return func() {
		for {
			select {
			case fn := <-mainQueue:
				fn()
			default:
				return
			}
		}
	}
}

func drainTestMainQueueUntilIdle(t *testing.T, app *App, drain func()) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		drain()
		app.bgRefreshMu.Lock()
		running := app.bgRefreshRunning
		app.bgRefreshMu.Unlock()
		if !running && !app.isPending("storage-migrate-start") && !app.isPending("storage-migrate-cancel") {
			drain()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("timed out waiting for UI async refresh and migration request callbacks to settle")
}

func seedUICachedVideoOnDisk(t *testing.T, b service.BackendAPI, bvid string) {
	t.Helper()
	cacheDir := b.GetSettings().CacheDir
	itemDir := filepath.Join(cacheDir, "bilibili", "1001", "videos", bvid)
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), []byte("synthetic-ui-mig-mp4-"+bvid), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := `{"version":1,"site":"bilibili","kind":"video","id":"` + bvid + `","title":"UI 迁移测试","status":"complete","pubTs":1710000000,"directCached":true,"author":{"site":"bilibili","mid":1001,"uid":"1001","name":"UP"},"media":[{"role":"video","path":"P01.mp4"}],"parts":[{"cid":1,"page":1,"file":"P01.mp4"}]}`
	if err := storage.WriteFileAtomic(filepath.Join(itemDir, "item.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.RebuildLibraryIndex(); err != nil {
		t.Fatalf("RebuildLibraryIndex: %v", err)
	}
}

func TestUICacheMigrationSurvivesCloseToTrayAndReopenShowsProgressAndToast(t *testing.T) {
	// Kept serial: installs process-global library.SetCacheMigrationHookForTest.
	app1, _, cleanup := newTestUIApp(t)
	defer cleanup()
	drain1 := bindTestMainQueue(app1)

	seedUIFeed(t, app1, 0)
	b := app1.backend
	seedUICachedVideoOnDisk(t, b, "BV1uiMigTray1")
	dest := filepath.Join(t.TempDir(), "ui-migrated-cache")

	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	var blockedOnce atomic.Bool
	restore := library.SetCacheMigrationHookForTest(func(ctx context.Context, src, dst string) error {
		if blockedOnce.CompareAndSwap(false, true) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	t.Cleanup(restore)

	// 1. Navigate to Settings > Storage and click "应用缓存目录" with MoveExistingFiles=true.
	app1.Navigate(RouteSettings)
	app1.SettingsCategory = "storage"
	app1.CacheDirInput = dest
	app1.MoveExistingFiles = true

	tt1 := newTestTester(app1.View, 1280, 860)
	tt1.Frame()
	if _, ok := tt1.Find("应用缓存目录"); !ok {
		t.Fatal("missing 应用缓存目录 button")
	}
	tt1.Click("应用缓存目录")
	tt1.Frame()

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("backend migration did not reach file copy hook after clicking 应用缓存目录")
	}

	// Drain queued UI callbacks and verify live progress UI + zero horizontal overflow across 720/1000/1280.
	drainTestMainQueueUntilIdle(t, app1, drain1)
	app1.syncCacheMigrationStatus(false)
	for _, w := range []int{720, 1000, 1280} {
		tt1.SetSize(w, 860)
		box, ok := tt1.Find("缓存迁移进度区")
		if !ok {
			t.Fatalf("width=%d: missing 缓存迁移进度区 while migrating", w)
		}
		if box.X < -0.5 || box.X+box.W > float32(w)+0.5 {
			t.Fatalf("width=%d: 缓存迁移进度区 overflows viewport (x=%.1f w=%.1f)", w, box.X, box.W)
		}
		cancelBtn, ok := tt1.Find("取消缓存位置迁移")
		if !ok {
			t.Fatalf("width=%d: missing 取消缓存位置迁移 button while migrating", w)
		}
		if cancelBtn.X < -0.5 || cancelBtn.X+cancelBtn.W > float32(w)+0.5 {
			t.Fatalf("width=%d: 取消缓存位置迁移 overflows viewport (x=%.1f w=%.1f)", w, cancelBtn.X, cancelBtn.W)
		}
	}

	// 2. Simulate closing the window to tray (destroys app1 and cancels app1.ctx).
	app1.Close()

	// Backend migration MUST keep running after app1.Close()!
	if !b.CacheRootMigrationStatus().Running {
		t.Fatal("App.Close() stopped an ongoing cache root migration")
	}

	// 3. Reopen window from tray WHILE migration is still running (NewAppDeferred path).
	app2 := NewAppDeferred(b, player.NewNullAudioSink())
	app2.Navigate(RouteSettings)
	app2.SettingsCategory = "storage"
	drain2 := bindTestMainQueue(app2)
	app2.StartInitialAsyncRefresh()
	drainTestMainQueueUntilIdle(t, app2, drain2)

	tt2 := newTestTester(app2.View, 1280, 860)
	tt2.Frame()
	if _, ok := tt2.Find("缓存迁移进度区"); !ok {
		t.Fatal("reopened window while migrating did not immediately show 缓存迁移进度区")
	}
	if _, ok := tt2.Find("取消缓存位置迁移"); !ok {
		t.Fatal("reopened window while migrating did not immediately show 取消缓存位置迁移")
	}

	// 4. Close app2 to tray again, then unblock migration so it completes WHILE HIDDEN!
	app2.Close()
	unblock()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := b.CacheRootMigrationStatus()
		if !st.Running && st.Status == service.CacheMigrationCompleted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st := b.CacheRootMigrationStatus(); st.Running || st.Status != service.CacheMigrationCompleted {
		t.Fatalf("migration did not complete cleanly in tray: %+v", st)
	}
	if !strings.EqualFold(filepath.Clean(b.GetSettings().CacheDir), filepath.Clean(dest)) {
		t.Fatalf("CacheDir = %q, want %q", b.GetSettings().CacheDir, dest)
	}

	// 5. Reopen window AFTER migration finished in tray: completion toast & updated CacheDir appear immediately.
	app3 := NewAppDeferred(b, player.NewNullAudioSink())
	defer app3.Close()
	app3.Navigate(RouteSettings)
	app3.SettingsCategory = "storage"
	drain3 := bindTestMainQueue(app3)
	app3.StartInitialAsyncRefresh()
	drainTestMainQueueUntilIdle(t, app3, drain3)

	if !strings.Contains(app3.BannerInfo, "已切换缓存目录") {
		t.Fatalf("reopened window after tray completion BannerInfo = %q, want completion toast", app3.BannerInfo)
	}
	if !strings.EqualFold(filepath.Clean(app3.CacheDirInput), filepath.Clean(dest)) {
		t.Fatalf("app3.CacheDirInput = %q, want %q", app3.CacheDirInput, dest)
	}
	tt3 := newTestTester(app3.View, 1280, 860)
	tt3.Frame()
	if _, ok := tt3.Find("缓存迁移结果行"); !ok {
		t.Fatal("reopened window after completion missing 缓存迁移结果行")
	}

	// 6. Reopening a fourth time must NOT show a duplicate completion toast.
	app4 := NewAppDeferred(b, player.NewNullAudioSink())
	defer app4.Close()
	drain4 := bindTestMainQueue(app4)
	app4.StartInitialAsyncRefresh()
	drainTestMainQueueUntilIdle(t, app4, drain4)
	if app4.BannerInfo != "" {
		t.Fatalf("expected no duplicate toast on subsequent reopen, got %q", app4.BannerInfo)
	}
}

func TestUICacheMigrationFailureInTrayShowsErrorToastOnReopenAndCancelWorks(t *testing.T) {
	// Kept serial: installs process-global library.SetCacheMigrationHookForTest.
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	_ = bindTestMainQueue(app)

	seedUIFeed(t, app, 0)
	b := app.backend
	seedUICachedVideoOnDisk(t, b, "BV1uiMigFail1")
	oldDir := b.GetSettings().CacheDir
	destFail := filepath.Join(t.TempDir(), "ui-fail-dest")

	// Inject failure during copy while window is closed to tray.
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	restore := library.SetCacheMigrationHookForTest(func(ctx context.Context, src, dst string) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return errors.New("synthetic disk full")
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	t.Cleanup(restore)

	st, err := b.StartCacheRootMigration(destFail, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for copy hook")
	}
	app.Close()
	unblock()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur := b.CacheRootMigrationStatus()
		if cur.RunID == st.RunID && !cur.Running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	reopened := NewAppDeferred(b, player.NewNullAudioSink())
	defer reopened.Close()
	reopened.Navigate(RouteSettings)
	reopened.SettingsCategory = "storage"
	drainReopened := bindTestMainQueue(reopened)
	reopened.StartInitialAsyncRefresh()
	drainTestMainQueueUntilIdle(t, reopened, drainReopened)

	if !strings.Contains(reopened.BannerError, "缓存位置迁移失败") || !strings.Contains(reopened.BannerError, "synthetic disk full") {
		t.Fatalf("reopened BannerError = %q, want failure toast", reopened.BannerError)
	}
	if !strings.EqualFold(filepath.Clean(b.GetSettings().CacheDir), filepath.Clean(oldDir)) {
		t.Fatalf("CacheDir changed after failed migration: got %q, want %q", b.GetSettings().CacheDir, oldDir)
	}

	// Now test clicking "取消缓存位置迁移" directly from the UI cancels and rolls back cleanly.
	enteredCancel := make(chan struct{}, 2)
	restoreCancel := library.SetCacheMigrationHookForTest(func(ctx context.Context, src, dst string) error {
		select {
		case enteredCancel <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	})
	t.Cleanup(restoreCancel)

	destCancel := filepath.Join(t.TempDir(), "ui-cancel-dest")
	reopened.CacheDirInput = destCancel
	reopened.MoveExistingFiles = true
	tt := newTestTester(reopened.View, 1280, 860)
	tt.Frame()
	tt.Click("应用缓存目录")
	tt.Frame()

	select {
	case <-enteredCancel:
	case <-time.After(3 * time.Second):
		t.Fatal("second migration did not reach copy hook")
	}
	drainTestMainQueueUntilIdle(t, reopened, drainReopened)
	reopened.syncCacheMigrationStatus(false)
	tt.Frame()
	if _, ok := tt.Find("取消缓存位置迁移"); !ok {
		t.Fatal("missing 取消缓存位置迁移 button during active migration")
	}
	tt.Click("取消缓存位置迁移")
	tt.Frame()

	cancelDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(cancelDeadline) {
		drainReopened()
		if cur := b.CacheRootMigrationStatus(); !cur.Running && cur.Status == service.CacheMigrationCanceled {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	drainTestMainQueueUntilIdle(t, reopened, drainReopened)
	if cur := b.CacheRootMigrationStatus(); cur.Running || cur.Status != service.CacheMigrationCanceled {
		t.Fatalf("expected canceled migration after UI cancel click, got %+v", cur)
	}
	if !strings.EqualFold(filepath.Clean(b.GetSettings().CacheDir), filepath.Clean(oldDir)) {
		t.Fatalf("CacheDir changed after UI cancel: got %q, want %q", b.GetSettings().CacheDir, oldDir)
	}
	if entries, err := os.ReadDir(destCancel); err != nil || len(entries) != 0 {
		t.Fatalf("expected destCancel rolled back empty, entries=%d err=%v", len(entries), err)
	}
}

type committedFailMigrationStub struct {
	service.BackendAPI
	mu     sync.Mutex
	status service.CacheRootMigrationStatus
	newDir string
}

func (s *committedFailMigrationStub) CacheRootMigrationStatus() service.CacheRootMigrationStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *committedFailMigrationStub) AckCacheRootMigrationNotice(runID uint64) {
	s.mu.Lock()
	if runID == 0 || s.status.RunID == runID {
		s.status.NoticePending = false
	}
	s.mu.Unlock()
}

func (s *committedFailMigrationStub) GetSettings() settings.Settings {
	cfg := s.BackendAPI.GetSettings()
	cfg.CacheDir = s.newDir
	cfg.CacheRoot = s.newDir
	return cfg
}

func TestUICacheMigrationDeferredCleanupCommittedFailureSyncAndDisabledStorageButtons(t *testing.T) {
	// Kept serial: installs process-global library.SetCacheMigrationHookForTest/RemoveHookForTest.
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	drain1 := bindTestMainQueue(app)

	seedUIFeed(t, app, 0)
	b := app.backend
	seedUICachedVideoOnDisk(t, b, "BV1uiDefer01")
	oldDir := b.GetSettings().CacheDir
	lockedOrig := filepath.Join(oldDir, "bilibili", "1001", "videos", "BV1uiDefer01", "P01.mp4")

	// 1. Verify storage mutation buttons are disabled during an active migration.
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblock)

	var blockedOnce atomic.Bool
	restoreCopy := library.SetCacheMigrationHookForTest(func(ctx context.Context, src, dst string) error {
		if blockedOnce.CompareAndSwap(false, true) {
			entered <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})
	t.Cleanup(restoreCopy)

	restoreRemove := library.SetCacheMigrationRemoveHookForTest(func(path string) error {
		if strings.EqualFold(filepath.Clean(path), filepath.Clean(lockedOrig)) {
			return os.ErrPermission
		}
		return os.Remove(path)
	})
	t.Cleanup(restoreRemove)

	dest := filepath.Join(t.TempDir(), "ui-deferred-dest")
	st, err := b.StartCacheRootMigration(dest, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for copy hook")
	}

	app.Navigate(RouteSettings)
	app.SettingsCategory = "storage"
	app.AddLibraryRootInput = filepath.Join(t.TempDir(), "existing-root")
	drainTestMainQueueUntilIdle(t, app, drain1)
	app.syncCacheMigrationStatus(false)

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	if _, ok := tt.Find("重建索引"); !ok {
		t.Fatal("missing 重建索引 button")
	}
	if _, ok := tt.Find("从已有文件夹添加"); !ok {
		t.Fatal("missing 从已有文件夹添加 button")
	}
	tt.Click("重建索引")
	tt.Click("从已有文件夹添加")
	tt.Frame()
	if app.isPending("storage-rebuild") || app.isPending("storage-add-root") {
		t.Fatal("storage mutation buttons must stay disabled while cache migration is running")
	}
	drainTestMainQueueUntilIdle(t, app, drain1)

	// 2. Close to tray and finish with locked original file -> reopened window shows truthful deferred-cleanup toast.
	app.Close()
	unblock()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		cur := b.CacheRootMigrationStatus()
		if cur.RunID == st.RunID && !cur.Running {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	reopened := NewAppDeferred(b, player.NewNullAudioSink())
	defer reopened.Close()
	reopened.Navigate(RouteSettings)
	reopened.SettingsCategory = "storage"
	drainReopened := bindTestMainQueue(reopened)
	reopened.StartInitialAsyncRefresh()
	drainTestMainQueueUntilIdle(t, reopened, drainReopened)

	if reopened.BannerError != "" {
		t.Fatalf("expected no error toast on deferred cleanup, got %q", reopened.BannerError)
	}
	if !strings.Contains(reopened.BannerInfo, "将在下次启动时自动清理") {
		t.Fatalf("BannerInfo = %q, want deferred cleanup summary", reopened.BannerInfo)
	}
	if !strings.EqualFold(filepath.Clean(reopened.CacheDirInput), filepath.Clean(dest)) {
		t.Fatalf("reopened.CacheDirInput = %q, want %q", reopened.CacheDirInput, dest)
	}

	// 3. When a post-commit indexing failure reports SettingsCommitted=true,
	//    UI still syncs DraftSettings and CacheDirInput before showing the error toast.
	committedDir := filepath.Join(t.TempDir(), "committed-index-fail-dest")
	stub := &committedFailMigrationStub{
		BackendAPI: b,
		newDir:     committedDir,
		status: service.CacheRootMigrationStatus{
			RunID:             99,
			Running:           false,
			Status:            service.CacheMigrationFailed,
			SettingsCommitted: true,
			LastError:         "synthetic index error",
			NoticePending:     true,
		},
	}
	appFail := NewAppDeferred(stub, player.NewNullAudioSink())
	defer appFail.Close()
	appFail.CacheDirInput = oldDir
	appFail.DraftSettings.CacheDir = oldDir
	drainFail := bindTestMainQueue(appFail)
	appFail.syncCacheMigrationStatus(true)
	drainTestMainQueueUntilIdle(t, appFail, drainFail)

	if !strings.EqualFold(filepath.Clean(appFail.CacheDirInput), filepath.Clean(committedDir)) {
		t.Fatalf("appFail.CacheDirInput = %q, want %q", appFail.CacheDirInput, committedDir)
	}
	if !strings.EqualFold(filepath.Clean(appFail.DraftSettings.CacheDir), filepath.Clean(committedDir)) {
		t.Fatalf("appFail.DraftSettings.CacheDir = %q, want %q", appFail.DraftSettings.CacheDir, committedDir)
	}
	if !strings.Contains(appFail.BannerError, "synthetic index error") {
		t.Fatalf("appFail.BannerError = %q, want committed failure toast", appFail.BannerError)
	}
	headline := formatCacheMigrationHeadline(service.CacheRootMigrationStatus{
		Stage:       "copying",
		DoneItems:   1,
		TotalItems:  2,
		CopiedFiles: 3,
		TotalFiles:  6,
		CopiedBytes: 512,
		TotalBytes:  1024,
	})
	if !strings.Contains(headline, "50%") {
		t.Fatalf("formatCacheMigrationHeadline = %q, want integer percentage 50%%", headline)
	}
}
