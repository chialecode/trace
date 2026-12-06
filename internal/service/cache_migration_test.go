package service

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/appdirs"
	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
)

func seedSyntheticCachedVideo(t *testing.T, b *Backend, bvid string) library.ItemMetadata {
	t.Helper()
	itemDir := filepath.Join(b.lib.CacheDir(), "bilibili", "1001", "videos", bvid)
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	mediaPath := filepath.Join(itemDir, "P01.mp4")
	if err := os.WriteFile(mediaPath, []byte("synthetic-mp4-payload-"+bvid), 0o600); err != nil {
		t.Fatal(err)
	}
	meta, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "video",
		ID:           bvid,
		Title:        "合成视频 " + bvid,
		Status:       "complete",
		PubTs:        1710000000,
		DirectCached: true,
		Author:       library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成作者"},
		Media:        []library.MediaFile{{Role: "video", Path: "P01.mp4"}},
		Parts:        []library.VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func waitMigrationFinished(t *testing.T, b *Backend, runID uint64, timeout time.Duration) CacheRootMigrationStatus {
	t.Helper()
	b.cacheMigMu.Lock()
	var doneCh chan struct{}
	if b.cacheMig.status.RunID == runID {
		doneCh = b.cacheMig.doneCh
	}
	b.cacheMigMu.Unlock()
	if doneCh != nil {
		select {
		case <-doneCh:
			return b.CacheRootMigrationStatus()
		case <-time.After(timeout):
			t.Fatalf("cache root migration run %d did not finish within %s: %+v", runID, timeout, b.CacheRootMigrationStatus())
			return CacheRootMigrationStatus{}
		}
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		st := b.CacheRootMigrationStatus()
		if st.RunID == runID && !st.Running {
			return st
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("cache root migration run %d did not finish within %s: %+v", runID, timeout, b.CacheRootMigrationStatus())
	return CacheRootMigrationStatus{}
}

func TestCacheRootMigrationSingleFlightBarrierProgressAndCompletion(t *testing.T) {
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedBiliLogin(t, b)
	item := seedSyntheticCachedVideo(t, b, "BV1migSvc0001")
	oldDir := b.lib.CacheDir()
	newDir := filepath.Join(t.TempDir(), "new-cache-root")

	entered := make(chan struct{}, 4)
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

	var (
		evMu      sync.Mutex
		migEvents []string
	)
	unsub := b.SubscribeEvents(func(ev Event) {
		if ev.Type == EventCacheMigrationUpdated {
			evMu.Lock()
			migEvents = append(migEvents, ev.Message)
			evMu.Unlock()
		}
	})
	defer unsub()

	st, err := b.StartCacheRootMigration(newDir, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	if !st.Running || st.Status != CacheMigrationRunning || st.RunID == 0 {
		t.Fatalf("unexpected initial migration status: %+v", st)
	}

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for migration worker to reach file copy hook")
	}

	// 1. ActiveWork reflects active migration and read APIs never deadlock.
	tasks, recs := b.ActiveWork()
	if tasks != 1 || recs != 0 {
		t.Fatalf("ActiveWork during migration = (%d, %d), want (1, 0)", tasks, recs)
	}
	if diag := b.DiagnosticsSnapshot(); !strings.Contains(diag.IndexStatus, "正在迁移缓存位置") {
		t.Fatalf("DiagnosticsSnapshot.IndexStatus = %q, want migration status", diag.IndexStatus)
	}
	if _, err := b.ListDownloadTasks(); err != nil {
		t.Fatalf("ListDownloadTasks during migration: %v", err)
	}

	// 2. Single-flight rejects a second concurrent migration.
	if _, err := b.StartCacheRootMigration(filepath.Join(t.TempDir(), "second"), true); !site.IsKind(err, site.ErrKindConflict) {
		t.Fatalf("second StartCacheRootMigration err = %v, want ErrKindConflict", err)
	}

	// 3. New downloads, cache queues, transfers, deletions, and cacheDir edits are blocked during migration.
	if _, err := b.EnqueueDynamicCache(context.Background(), download.DynamicEnqueueRequest{DynamicID: "990011"}); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("EnqueueDynamicCache during migration err = %v, want ErrKindBadRequest", err)
	}
	if _, err := b.EnqueueCacheQueue(context.Background(), CacheQueueRequest{Site: "bilibili", User: "1001", List: "videos"}); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("EnqueueCacheQueue during migration err = %v, want ErrKindBadRequest", err)
	}
	if _, err := b.StartExport(t.TempDir(), library.FeedFilter{}); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("StartExport during migration err = %v, want ErrKindBadRequest", err)
	}
	if err := b.DeleteLibraryItem(item.ItemKey, true); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("DeleteLibraryItem during migration err = %v, want ErrKindBadRequest", err)
	}
	nextCfg := b.GetSettings()
	nextCfg.CacheDir = filepath.Join(t.TempDir(), "other-cache")
	nextCfg.CacheRoot = nextCfg.CacheDir
	if _, err := b.UpdateSettings(nextCfg); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("UpdateSettings(cacheDir) during migration err = %v, want ErrKindBadRequest", err)
	}
	// Unrelated settings update must NOT block or fail during migration!
	unrelatedCfg := b.GetSettings()
	unrelatedCfg.Download.SaveDanmaku = !unrelatedCfg.Download.SaveDanmaku
	if _, err := b.UpdateSettings(unrelatedCfg); err != nil {
		t.Fatalf("unrelated UpdateSettings during migration failed: %v", err)
	}

	// 4. Unblock and wait for completion.
	unblock()
	doneSt := waitMigrationFinished(t, b, st.RunID, 5*time.Second)
	if doneSt.Status != CacheMigrationCompleted || doneSt.Running || !doneSt.NoticePending || doneSt.IndexedItems != 1 {
		t.Fatalf("unexpected completed migration status: %+v", doneSt)
	}
	if !samePath(b.GetSettings().CacheDir, newDir) {
		t.Fatalf("settings CacheDir = %q, want %q", b.GetSettings().CacheDir, newDir)
	}
	// Verify unrelated settings update made mid-migration was preserved on commit!
	if b.GetSettings().Download.SaveDanmaku != unrelatedCfg.Download.SaveDanmaku {
		t.Fatal("unrelated settings update made during migration was overwritten on commit")
	}
	if gotTasks, gotRecs := b.ActiveWork(); gotTasks != 0 || gotRecs != 0 {
		t.Fatalf("ActiveWork after migration = (%d, %d), want (0, 0)", gotTasks, gotRecs)
	}
	moved, ok, err := b.GetLibraryItem(item.ItemKey)
	if err != nil || !ok || !strings.HasPrefix(moved.ItemDir, newDir) {
		t.Fatalf("moved item = %+v ok=%v err=%v (old=%q new=%q)", moved, ok, err, oldDir, newDir)
	}

	evtDeadline := time.Now().Add(3 * time.Second)
	hasCompletedEvt := false
	for time.Now().Before(evtDeadline) {
		evMu.Lock()
		for _, m := range migEvents {
			if m == CacheMigrationCompleted {
				hasCompletedEvt = true
				break
			}
		}
		evMu.Unlock()
		if hasCompletedEvt {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !hasCompletedEvt {
		evMu.Lock()
		gotEvts := append([]string(nil), migEvents...)
		evMu.Unlock()
		t.Fatalf("expected EventCacheMigrationUpdated(completed), got %v", gotEvts)
	}
}

func TestCacheRootMigrationExplicitCancelRollsBackCleanly(t *testing.T) {
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedBiliLogin(t, b)
	item := seedSyntheticCachedVideo(t, b, "BV1migCan0001")
	oldDir := b.lib.CacheDir()
	newDir := filepath.Join(t.TempDir(), "canceled-dest")

	entered := make(chan struct{}, 2)
	restore := library.SetCacheMigrationHookForTest(func(ctx context.Context, src, dst string) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	})
	t.Cleanup(restore)

	st, err := b.StartCacheRootMigration(newDir, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("migration did not enter copy hook")
	}

	if _, err := b.CancelCacheRootMigration(); err != nil {
		t.Fatalf("CancelCacheRootMigration: %v", err)
	}
	doneSt := waitMigrationFinished(t, b, st.RunID, 5*time.Second)
	if doneSt.Status != CacheMigrationCanceled || doneSt.Running || !doneSt.NoticePending {
		t.Fatalf("unexpected canceled status: %+v", doneSt)
	}
	if !samePath(b.GetSettings().CacheDir, oldDir) {
		t.Fatalf("settings CacheDir changed on cancel: got %q, want %q", b.GetSettings().CacheDir, oldDir)
	}
	if _, err := os.Stat(filepath.Join(item.ItemDir, "P01.mp4")); err != nil {
		t.Fatalf("original media lost after cancel: %v", err)
	}
	entries, err := os.ReadDir(newDir)
	if err != nil {
		t.Fatalf("ReadDir(newDir): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected destination empty after cancel rollback, found %d entries", len(entries))
	}
	if tasks, recs := b.ActiveWork(); tasks != 0 || recs != 0 {
		t.Fatalf("ActiveWork after cancel = (%d, %d), want (0, 0)", tasks, recs)
	}
}

func TestCacheRootMigrationExitGracefullyAndCloseRollBackWithoutDeadlock(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(b *Backend)
	}{
		{
			name: "ExitGracefully",
			stop: func(b *Backend) {
				if !b.ExitGracefully(5 * time.Second) {
					t.Fatal("ExitGracefully timed out while cache migration was running")
				}
			},
		},
		{
			name: "BackendClose",
			stop: func(b *Backend) {
				if err := b.Close(); err != nil {
					t.Fatalf("Backend.Close: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := NewBackend(Options{
				Locations:        testLocations(t),
				Desktop:          NewMockDesktop(),
				DisableBgWorkers: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.name != "BackendClose" {
				defer b.Close()
			}
			seedBiliLogin(t, b)
			item := seedSyntheticCachedVideo(t, b, "BV1migExit001")
			oldDir := b.lib.CacheDir()
			newDir := filepath.Join(t.TempDir(), "exit-dest")

			entered := make(chan struct{}, 2)
			restore := library.SetCacheMigrationHookForTest(func(ctx context.Context, src, dst string) error {
				select {
				case entered <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return ctx.Err()
			})
			t.Cleanup(restore)

			if _, err := b.StartCacheRootMigration(newDir, true); err != nil {
				t.Fatalf("StartCacheRootMigration: %v", err)
			}
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("migration did not enter copy hook")
			}

			tc.stop(b)

			if b.CacheRootMigrationStatus().Running {
				t.Fatal("migration still marked Running after stop")
			}
			if !samePath(b.GetSettings().CacheDir, oldDir) {
				t.Fatalf("CacheDir changed on %s: got %q, want %q", tc.name, b.GetSettings().CacheDir, oldDir)
			}
			if _, err := os.Stat(filepath.Join(item.ItemDir, "P01.mp4")); err != nil {
				t.Fatalf("original media missing after %s: %v", tc.name, err)
			}
			if entries, err := os.ReadDir(newDir); err != nil || len(entries) != 0 {
				t.Fatalf("destination not rolled back after %s: entries=%d err=%v", tc.name, len(entries), err)
			}
		})
	}
}

func TestCacheRootMigrationCancelsBackgroundSelfHealBeforeCopying(t *testing.T) {
	loc := testLocations(t)
	if err := appdirs.EnsureDirectories(loc); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := settings.Open(filepath.Join(loc.DataDir, "settings.json"), loc.DefaultCacheDir); err != nil {
		t.Fatal(err)
	}
	db, _, _, err := storage.OpenSQLite(filepath.Join(loc.DataDir, "library.db"))
	if err != nil {
		t.Fatal(err)
	}
	libStore, err := library.OpenWithOptions(db, loc.DefaultCacheDir, loc.DataDir, library.OpenOptions{DeferSwapRecovery: true})
	if err != nil {
		_ = db.Close()
		t.Fatal(err)
	}

	itemDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "1001", "videos", "BV1migHeal001")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	payload := []byte("synthetic-selfheal-race-payload")
	if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), payload, 0o600); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	item, err := libStore.SaveItem(itemDir, library.ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "video",
		ID:           "BV1migHeal001",
		Title:        "自愈并发迁移测试",
		Status:       "complete",
		PubTs:        1710000001,
		DirectCached: true,
		Author:       library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成作者"},
		Media:        []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(payload)), SHA256: sha256HexSelfHealTest(payload)}},
		Parts:        []library.VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
	})
	_ = db.Close()
	if err != nil {
		t.Fatal(err)
	}

	selfHealEntered := make(chan struct{}, 2)
	var selfHealExited atomic.Bool
	restoreHash := setSelfHealHashHookForTest(func(ctx context.Context, itemKey, relPath, fullPath string) (string, error) {
		select {
		case selfHealEntered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		selfHealExited.Store(true)
		return "", ctx.Err()
	})
	t.Cleanup(restoreHash)

	b, err := NewBackend(Options{
		Locations:        loc,
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer b.Close()
	seedBiliLogin(t, b)

	select {
	case <-selfHealEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("background stock hash self-heal did not enter hash hook")
	}

	var sawSelfHealStillRunning atomic.Bool
	restoreMig := library.SetCacheMigrationHookForTest(func(ctx context.Context, src, dst string) error {
		if !selfHealExited.Load() {
			sawSelfHealStillRunning.Store(true)
		}
		return nil
	})
	t.Cleanup(restoreMig)

	newDir := filepath.Join(t.TempDir(), "migrated-after-selfheal")
	st, err := b.StartCacheRootMigration(newDir, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	doneSt := waitMigrationFinished(t, b, st.RunID, 5*time.Second)
	if doneSt.Status != CacheMigrationCompleted || doneSt.IndexedItems != 1 {
		t.Fatalf("unexpected migration status: %+v", doneSt)
	}
	if sawSelfHealStillRunning.Load() {
		t.Fatal("cache migration began copying before background self-heal exited")
	}
	if b.selfHeal.hasMarker(selfHealMarkerSwapV1) || b.selfHeal.hasMarker(selfHealMarkerHashMismatchLocalModifiedV1) {
		t.Fatal("cancelled background self-heal must not stamp completion markers prematurely")
	}
	moved, ok, err := b.GetLibraryItem(item.ItemKey)
	if err != nil || !ok || !strings.HasPrefix(moved.ItemDir, newDir) || moved.Status != "complete" {
		t.Fatalf("moved item = %+v ok=%v err=%v", moved, ok, err)
	}
}

func TestCacheRootMigrationBlocksLibraryMutatorsAndConcurrentConflicts(t *testing.T) {
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedBiliLogin(t, b)
	item := seedSyntheticCachedVideo(t, b, "BV1migGuard01")

	// Active conflict resolution must prevent migration from starting.
	b.conflicts.mu.Lock()
	b.conflicts.records = append(b.conflicts.records, cacheConflictRecord{
		ID:         "cf-active-1",
		ItemKey:    item.ItemKey,
		Site:       "bilibili",
		Kind:       "video",
		TargetID:   "BV1migGuard01",
		State:      ConflictStateResolving,
		DetectedAt: "2026-12-05T00:00:00Z",
	})
	b.conflicts.mu.Unlock()
	if _, err := b.StartCacheRootMigration(filepath.Join(t.TempDir(), "blocked-by-conflict"), true); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("StartCacheRootMigration while conflict resolving err = %v, want ErrKindBadRequest", err)
	}
	b.conflicts.mu.Lock()
	b.conflicts.records[0].State = ConflictStatePending
	b.conflicts.mu.Unlock()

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

	newDir := filepath.Join(t.TempDir(), "guard-dest")
	st, err := b.StartCacheRootMigration(newDir, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("migration did not enter copy hook")
	}

	if _, err := b.StartImportScan(t.TempDir()); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("StartImportScan err = %v, want ErrKindBadRequest", err)
	}
	if _, err := b.StartLocalBilibiliScan(t.TempDir(), LocalBilibiliScanOptions{}); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("StartLocalBilibiliScan err = %v, want ErrKindBadRequest", err)
	}
	if _, err := b.RefreshLibrary(); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("RefreshLibrary err = %v, want ErrKindBadRequest", err)
	}
	if err := b.ClearLiveIncidents(item.ItemKey, "bilibili", "", "1001"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("ClearLiveIncidents err = %v, want ErrKindBadRequest", err)
	}
	if err := b.ResolveCacheConflict(context.Background(), "cf-active-1", ConflictKeepBoth); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("ResolveCacheConflict(keep_both) err = %v, want ErrKindBadRequest", err)
	}
	if _, err := b.ResolveAllCacheConflicts(context.Background(), ConflictUseRemote); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("ResolveAllCacheConflicts(use_remote) err = %v, want ErrKindBadRequest", err)
	}
	if err := b.KeepLocalAndDismissTask("task-1"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("KeepLocalAndDismissTask err = %v, want ErrKindBadRequest", err)
	}
	if _, err := b.KeepLocalAllDegradedTasks(); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("KeepLocalAllDegradedTasks err = %v, want ErrKindBadRequest", err)
	}
	if err := b.AcceptPartialTask("task-1"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("AcceptPartialTask err = %v, want ErrKindBadRequest", err)
	}
	if err := b.IgnoreTaskAndExcludeAutoCache("task-1"); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("IgnoreTaskAndExcludeAutoCache err = %v, want ErrKindBadRequest", err)
	}
	if _, err := b.ResumeItemAutoRecheck(item.ItemKey); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("ResumeItemAutoRecheck err = %v, want ErrKindBadRequest", err)
	}
	if _, err := b.ResumeAllAutoRecheck(); !site.IsKind(err, site.ErrKindBadRequest) {
		t.Fatalf("ResumeAllAutoRecheck err = %v, want ErrKindBadRequest", err)
	}

	unblock()
	doneSt := waitMigrationFinished(t, b, st.RunID, 5*time.Second)
	if doneSt.Status != CacheMigrationCompleted {
		t.Fatalf("expected completed migration, got %+v", doneSt)
	}
}

func TestCacheRootMigrationDeferredCleanupReportsCompletedAndPublishesEvents(t *testing.T) {
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedBiliLogin(t, b)
	item := seedSyntheticCachedVideo(t, b, "BV1migDefer01")
	lockedOrig := filepath.Join(item.ItemDir, "P01.mp4")

	restoreRemove := library.SetCacheMigrationRemoveHookForTest(func(path string) error {
		if samePath(path, lockedOrig) {
			return os.ErrPermission
		}
		return os.Remove(path)
	})
	t.Cleanup(restoreRemove)

	var (
		evMu         sync.Mutex
		sawSettings  bool
		sawLibrary   bool
		sawCompleted bool
	)
	unsub := b.SubscribeEvents(func(ev Event) {
		evMu.Lock()
		defer evMu.Unlock()
		switch ev.Type {
		case EventSettingsChanged:
			sawSettings = true
		case EventLibraryChanged:
			sawLibrary = true
		case EventCacheMigrationUpdated:
			if ev.Message == CacheMigrationCompleted {
				sawCompleted = true
			}
		}
	})
	defer unsub()

	newDir := filepath.Join(t.TempDir(), "deferred-dest")
	st, err := b.StartCacheRootMigration(newDir, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	doneSt := waitMigrationFinished(t, b, st.RunID, 5*time.Second)
	if doneSt.Status != CacheMigrationCompleted || doneSt.Running || !doneSt.NoticePending {
		t.Fatalf("expected completed status on deferred cleanup, got %+v", doneSt)
	}
	if !doneSt.SettingsCommitted || doneSt.DeferredCleanupFiles != 1 || doneSt.LastError != "" {
		t.Fatalf("unexpected deferred cleanup fields: %+v", doneSt)
	}
	if !strings.Contains(doneSt.LastSummary, "将在下次启动时自动清理") {
		t.Fatalf("LastSummary = %q, want deferred cleanup note", doneSt.LastSummary)
	}
	if !samePath(b.GetSettings().CacheDir, newDir) {
		t.Fatalf("settings CacheDir = %q, want %q", b.GetSettings().CacheDir, newDir)
	}
	if tasks, recs := b.ActiveWork(); tasks != 0 || recs != 0 {
		t.Fatalf("ActiveWork after deferred cleanup = (%d, %d), want (0, 0)", tasks, recs)
	}
	evtDeadline := time.Now().Add(3 * time.Second)
	var okEvents, gotSettings, gotLibrary, gotCompleted bool
	for time.Now().Before(evtDeadline) {
		evMu.Lock()
		gotSettings, gotLibrary, gotCompleted = sawSettings, sawLibrary, sawCompleted
		okEvents = gotSettings && gotLibrary && gotCompleted
		evMu.Unlock()
		if okEvents {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !okEvents {
		t.Fatalf("missing terminal events: settings=%v library=%v completed=%v", gotSettings, gotLibrary, gotCompleted)
	}
}

func TestCacheRootMigrationConcurrentUpdateSettingsNoDeadlock(t *testing.T) {
	t.Parallel()
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedBiliLogin(t, b)
	seedSyntheticCachedVideo(t, b, "BV1migRace001")

	newDir := filepath.Join(t.TempDir(), "race-dest")
	otherDir := filepath.Join(t.TempDir(), "other-race-dest")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			select {
			case <-stop:
				return
			default:
			}
			cfg := b.GetSettings()
			cfg.Download.SaveDanmaku = (i % 2) == 0
			_, _ = b.UpdateSettings(cfg)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			select {
			case <-stop:
				return
			default:
			}
			cfg := b.GetSettings()
			cfg.CacheDir = otherDir
			cfg.CacheRoot = otherDir
			_, _ = b.UpdateSettings(cfg)
		}
	}()

	st, err := b.StartCacheRootMigration(newDir, true)
	if err != nil {
		close(stop)
		wg.Wait()
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	doneSt := waitMigrationFinished(t, b, st.RunID, 5*time.Second)
	close(stop)
	wg.Wait()

	if doneSt.Status != CacheMigrationCompleted {
		t.Fatalf("expected completed migration under concurrent UpdateSettings, got %+v", doneSt)
	}
	if !samePath(b.GetSettings().CacheDir, newDir) && !samePath(b.GetSettings().CacheDir, otherDir) {
		t.Fatalf("unexpected final CacheDir %q", b.GetSettings().CacheDir)
	}
}

func seedSyntheticHashedVideo(t *testing.T, b *Backend, bvid string) library.ItemMetadata {
	t.Helper()
	itemDir := filepath.Join(b.lib.CacheDir(), "bilibili", "1001", "videos", bvid)
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	payload := []byte("synthetic-hashed-mp4-payload-" + bvid)
	if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), payload, 0o600); err != nil {
		t.Fatal(err)
	}
	meta, err := b.lib.SaveItem(itemDir, library.ItemMetadata{
		Version:      1,
		Site:         "bilibili",
		Kind:         "video",
		ID:           bvid,
		Title:        "合成校验视频 " + bvid,
		Status:       "complete",
		PubTs:        1710000000,
		DirectCached: true,
		Author:       library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成作者"},
		Media: []library.MediaFile{{
			Role:   "video",
			Path:   "P01.mp4",
			Bytes:  int64(len(payload)),
			SHA256: sha256HexSelfHealTest(payload),
		}},
		Parts: []library.VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return meta
}

func TestCacheRootMigrationSkipsPostCommitRehashWhileRebuildLibraryIndexHashes(t *testing.T) {
	b, err := NewBackend(Options{
		Locations:        testLocations(t),
		Desktop:          NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	seedBiliLogin(t, b)

	// Wait for any startup background self-heal on the empty library to exit before installing hook.
	if err := b.cancelBackgroundSelfHealAndWait(context.Background()); err != nil {
		t.Fatalf("cancelBackgroundSelfHealAndWait: %v", err)
	}

	item1 := seedSyntheticHashedVideo(t, b, "BV1migHash001")

	var hashCalls atomic.Int32
	restoreHash := library.SetVerifySHA256HookForTest(func(full string) {
		hashCalls.Add(1)
	})
	t.Cleanup(restoreHash)

	// 1. changeCacheRootOnly (moveExisting=false) switches active root with 0 SHA-256 re-hashes.
	dirNoMove := filepath.Join(t.TempDir(), "svc-no-move-root")
	stNoMove, err := b.StartCacheRootMigration(dirNoMove, false)
	if err != nil {
		t.Fatalf("StartCacheRootMigration(moveExisting=false): %v", err)
	}
	if stNoMove.Status != CacheMigrationCompleted || stNoMove.Running || !stNoMove.SettingsCommitted {
		t.Fatalf("unexpected moveExisting=false status: %+v", stNoMove)
	}
	if hashCalls.Load() != 0 {
		t.Fatalf("changeCacheRootOnly triggered %d verifyFileSHA256 calls, want 0", hashCalls.Load())
	}
	if !samePath(b.GetSettings().CacheDir, dirNoMove) {
		t.Fatalf("settings CacheDir = %q, want %q", b.GetSettings().CacheDir, dirNoMove)
	}
	if got1, ok, err := b.GetLibraryItem(item1.ItemKey); err != nil || !ok || !samePath(got1.ItemDir, item1.ItemDir) {
		t.Fatalf("item1 not preserved at original root: got=%+v ok=%v err=%v", got1, ok, err)
	}
	if p1, err := b.MediaPath(item1.ItemKey, "P01.mp4"); err != nil || !samePath(p1, filepath.Join(item1.ItemDir, "P01.mp4")) {
		t.Fatalf("MediaPath(item1) = %q err=%v", p1, err)
	}

	// 2. Seed a second hashed item under dirNoMove, then migrate with moveExisting=true.
	//    SaveItem hashes item2 once; reset counter right after SaveItem.
	item2 := seedSyntheticHashedVideo(t, b, "BV1migHash002")
	hashCalls.Store(0)

	dirMoved := filepath.Join(t.TempDir(), "svc-moved-root")
	stMove, err := b.StartCacheRootMigration(dirMoved, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration(moveExisting=true): %v", err)
	}
	doneMove := waitMigrationFinished(t, b, stMove.RunID, 5*time.Second)
	if doneMove.Status != CacheMigrationCompleted || doneMove.IndexedItems != 2 {
		t.Fatalf("unexpected moveExisting=true final status: %+v", doneMove)
	}
	if hashCalls.Load() != 0 {
		t.Fatalf("StartCacheRootMigration(moveExisting=true) triggered %d post-commit verifyFileSHA256 calls, want 0", hashCalls.Load())
	}
	wantItem2Dir := filepath.Join(dirMoved, "bilibili", "1001", "videos", "BV1migHash002")
	if got2, ok, err := b.GetLibraryItem(item2.ItemKey); err != nil || !ok || !samePath(got2.ItemDir, wantItem2Dir) {
		t.Fatalf("moved item2 = %+v ok=%v err=%v, want dir %q", got2, ok, err, wantItem2Dir)
	}
	if p2, err := b.MediaPath(item2.ItemKey, "P01.mp4"); err != nil || !samePath(p2, filepath.Join(wantItem2Dir, "P01.mp4")) {
		t.Fatalf("MediaPath(item2) = %q err=%v", p2, err)
	}

	// 3. samePath with moveExisting=true also skips full SHA-256 re-hashing.
	stSame, err := b.StartCacheRootMigration(dirMoved, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration(samePath): %v", err)
	}
	doneSame := waitMigrationFinished(t, b, stSame.RunID, 5*time.Second)
	if doneSame.Status != CacheMigrationCompleted || doneSame.IndexedItems != 2 {
		t.Fatalf("unexpected samePath status: %+v", doneSame)
	}
	if hashCalls.Load() != 0 {
		t.Fatalf("samePath migration triggered %d verifyFileSHA256 calls, want 0", hashCalls.Load())
	}

	// 4. Explicit RebuildLibraryIndex ("设置 › 存储 › 重建索引") strictly retains SHA-256 hashing.
	rep, err := b.RebuildLibraryIndex()
	if err != nil || rep.Indexed != 2 {
		t.Fatalf("RebuildLibraryIndex = %+v err=%v, want Indexed=2", rep, err)
	}
	if hashCalls.Load() < 2 {
		t.Fatalf("explicit RebuildLibraryIndex invoked verifyFileSHA256 %d times, want >= 2", hashCalls.Load())
	}
}

func TestBackendStartupPrunesEmptyMigratedExtraRootsAndDeferredMigrationShell(t *testing.T) {
	t.Run("startup_heals_preexisting_empty_shell_and_vanished_root", func(t *testing.T) {
		loc := testLocations(t)
		if err := appdirs.EnsureDirectories(loc); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := settings.Open(filepath.Join(loc.DataDir, "settings.json"), loc.DefaultCacheDir); err != nil {
			t.Fatal(err)
		}

		// Plant a healthy item in active cacheDir + a pre-existing 4-site empty shell + a vanished empty root.
		legacyShell := filepath.Join(t.TempDir(), "legacy-migrated-shell")
		for _, siteDir := range []string{"bilibili", "douyin", "weibo", "x"} {
			if err := os.MkdirAll(filepath.Join(legacyShell, siteDir), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		vanishedRoot := filepath.Join(t.TempDir(), "manually-deleted-old-root")

		db, _, _, err := storage.OpenSQLite(filepath.Join(loc.DataDir, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		libStore, err := library.OpenWithDataDir(db, loc.DefaultCacheDir, loc.DataDir)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		itemDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "1001", "videos", "BV1healRoot01")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		payload := []byte("synthetic-startup-prune-video")
		if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), payload, 0o600); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "video", ID: "BV1healRoot01",
			Title: "启动自愈测试视频", Status: "complete", PubTs: 1710000900, DirectCached: true,
			Author: library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成作者"},
			Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(payload)), SHA256: sha256HexSelfHealTest(payload)}},
			Parts:  []library.VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
		}); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()

		rootsBytes, err := json.Marshal(struct {
			Version int      `json:"version"`
			Roots   []string `json:"roots"`
		}{
			Version: 1,
			Roots:   []string{loc.DefaultCacheDir, legacyShell, vanishedRoot},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loc.DataDir, "library-roots.json"), rootsBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		b, err := NewBackend(Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
		})
		if err != nil {
			t.Fatalf("NewBackend: %v", err)
		}
		defer b.Close()
		seedBiliLogin(t, b)

		roots := b.lib.LibraryRoots()
		if len(roots) != 1 || !samePath(roots[0], loc.DefaultCacheDir) {
			t.Fatalf("LibraryRoots after startup self-heal = %v, want only [%s]", roots, loc.DefaultCacheDir)
		}
		if _, statErr := os.Lstat(legacyShell); !os.IsNotExist(statErr) {
			t.Fatalf("expected legacyShell removed on startup, stat err=%v", statErr)
		}
		if rep, err := b.RefreshLibrary(); err != nil || rep.Indexed != 1 {
			t.Fatalf("RefreshLibrary after startup self-heal = %+v err=%v", rep, err)
		}
		if rep, err := b.RebuildLibraryIndex(); err != nil || rep.Indexed != 1 {
			t.Fatalf("RebuildLibraryIndex after startup self-heal = %+v err=%v", rep, err)
		}
	})

	t.Run("restart_clears_deferred_migration_file_and_prunes_old_root", func(t *testing.T) {
		loc := testLocations(t)
		b, err := NewBackend(Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		seedBiliLogin(t, b)
		item := seedSyntheticCachedVideo(t, b, "BV1migRestart")
		oldDir := b.lib.CacheDir()
		lockedOrig := filepath.Join(item.ItemDir, "P01.mp4")

		restoreRemove := library.SetCacheMigrationRemoveHookForTest(func(path string) error {
			if samePath(path, lockedOrig) {
				return os.ErrPermission
			}
			return os.Remove(path)
		})
		t.Cleanup(restoreRemove)

		newDir := filepath.Join(t.TempDir(), "restart-migrated-dest")
		st, err := b.StartCacheRootMigration(newDir, true)
		if err != nil {
			_ = b.Close()
			t.Fatalf("StartCacheRootMigration: %v", err)
		}
		doneSt := waitMigrationFinished(t, b, st.RunID, 5*time.Second)
		if doneSt.Status != CacheMigrationCompleted || doneSt.DeferredCleanupFiles != 1 {
			_ = b.Close()
			t.Fatalf("unexpected deferred migration status: %+v", doneSt)
		}
		if len(b.lib.LibraryRoots()) != 2 {
			_ = b.Close()
			t.Fatalf("expected oldDir retained while pending delete exists, roots=%v", b.lib.LibraryRoots())
		}
		if err := b.Close(); err != nil {
			t.Fatalf("first Backend.Close: %v", err)
		}

		// Unlock original file before next startup.
		restoreRemove()

		b2, err := NewBackend(Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
		})
		if err != nil {
			t.Fatalf("second NewBackend: %v", err)
		}
		defer b2.Close()
		seedBiliLogin(t, b2)

		roots := b2.lib.LibraryRoots()
		if len(roots) != 1 || !samePath(roots[0], newDir) {
			t.Fatalf("LibraryRoots after restart = %v, want only [%s]", roots, newDir)
		}
		if _, statErr := os.Lstat(oldDir); !os.IsNotExist(statErr) {
			t.Fatalf("expected oldDir cleaned on restart after deferred delete finished, stat err=%v", statErr)
		}
		if rep, err := b2.RefreshLibrary(); err != nil || rep.Indexed != 1 {
			t.Fatalf("RefreshLibrary after restart = %+v err=%v", rep, err)
		}
	})

	t.Run("corrupt_db_rebuild_then_prunes_empty_migration_shell", func(t *testing.T) {
		loc := testLocations(t)
		if err := appdirs.EnsureDirectories(loc); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := settings.Open(filepath.Join(loc.DataDir, "settings.json"), loc.DefaultCacheDir); err != nil {
			t.Fatal(err)
		}

		// Write an item directly on disk in activeDir and a leftover empty shell in extraRoots.
		itemDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "1001", "videos", "BV1corruptRec")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			t.Fatal(err)
		}
		payload := []byte("synthetic-corrupt-db-video")
		if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), payload, 0o600); err != nil {
			t.Fatal(err)
		}
		manifest := `{"version":1,"site":"bilibili","kind":"video","id":"BV1corruptRec","title":"损坏库恢复测试","status":"complete","pubTs":1710000910,"directCached":true,"author":{"site":"bilibili","mid":1001,"uid":"1001","name":"合成作者"},"media":[{"role":"video","path":"P01.mp4"}],"parts":[{"cid":1,"page":1,"file":"P01.mp4"}]}`
		if err := os.WriteFile(filepath.Join(itemDir, "item.json"), []byte(manifest), 0o600); err != nil {
			t.Fatal(err)
		}

		legacyShell := filepath.Join(t.TempDir(), "corrupt-db-empty-shell")
		if err := os.MkdirAll(filepath.Join(legacyShell, "bilibili"), 0o700); err != nil {
			t.Fatal(err)
		}
		rootsBytes, err := json.Marshal(struct {
			Version int      `json:"version"`
			Roots   []string `json:"roots"`
		}{
			Version: 1,
			Roots:   []string{loc.DefaultCacheDir, legacyShell},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loc.DataDir, "library-roots.json"), rootsBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		// Plant corrupt library.db to force needsRebuild=true.
		if err := os.WriteFile(filepath.Join(loc.DataDir, "library.db"), []byte("corrupt-sqlite-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}

		b, err := NewBackend(Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
		})
		if err != nil {
			t.Fatalf("NewBackend with corrupt db: %v", err)
		}
		defer b.Close()

		got, ok, err := b.lib.GetItem("bilibili:video:BV1corruptRec")
		if err != nil || !ok || got.Status != "complete" {
			t.Fatalf("rebuilt item = %+v ok=%v err=%v", got, ok, err)
		}
		roots := b.lib.LibraryRoots()
		if len(roots) != 1 || !samePath(roots[0], loc.DefaultCacheDir) {
			t.Fatalf("LibraryRoots after corrupt db rebuild + prune = %v, want only [%s]", roots, loc.DefaultCacheDir)
		}
		if _, statErr := os.Lstat(legacyShell); !os.IsNotExist(statErr) {
			t.Fatalf("expected legacyShell removed after corrupt db rebuild, stat err=%v", statErr)
		}
	})

	t.Run("startup_heals_nested_author_lives_shell_and_preserves_custom_or_nonempty", func(t *testing.T) {
		loc := testLocations(t)
		if err := appdirs.EnsureDirectories(loc); err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := settings.Open(filepath.Join(loc.DataDir, "settings.json"), loc.DefaultCacheDir); err != nil {
			t.Fatal(err)
		}

		// 1. Pre-existing migrated shell with 4 site dirs plus nested empty bilibili/<author>/lives/ -> MUST be pruned.
		nestedShell := filepath.Join(t.TempDir(), "legacy-nested-lives-shell")
		for _, siteDir := range []string{"bilibili", "douyin", "weibo", "x"} {
			if err := os.MkdirAll(filepath.Join(nestedShell, siteDir), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(nestedShell, "bilibili", "70001", "lives"), 0o700); err != nil {
			t.Fatal(err)
		}

		// 2. Extra root with user-created empty folder directly under bilibili/ (no known <kind>) -> MUST stay.
		customEmptyShell := filepath.Join(t.TempDir(), "custom-empty-folder-root")
		if err := os.MkdirAll(filepath.Join(customEmptyShell, "bilibili", "custom_empty"), 0o700); err != nil {
			t.Fatal(err)
		}

		// 3. Extra root with a user file inside bilibili/<author>/lives/note.txt -> MUST stay.
		livesNoteShell := filepath.Join(t.TempDir(), "lives-note-root")
		livesNotePath := filepath.Join(livesNoteShell, "bilibili", "70002", "lives", "note.txt")
		if err := os.MkdirAll(filepath.Dir(livesNotePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(livesNotePath, []byte("keep-user-live-note"), 0o600); err != nil {
			t.Fatal(err)
		}

		db, _, _, err := storage.OpenSQLite(filepath.Join(loc.DataDir, "library.db"))
		if err != nil {
			t.Fatal(err)
		}
		libStore, err := library.OpenWithDataDir(db, loc.DefaultCacheDir, loc.DataDir)
		if err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		itemDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "1001", "videos", "BV1nestedHeal")
		if err := os.MkdirAll(itemDir, 0o700); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		payload := []byte("synthetic-nested-shell-startup-video")
		if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), payload, 0o600); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		if _, err := libStore.SaveItem(itemDir, library.ItemMetadata{
			Version: 1, Site: "bilibili", Kind: "video", ID: "BV1nestedHeal",
			Title: "嵌套空壳启动自愈测试", Status: "complete", PubTs: 1710000920, DirectCached: true,
			Author: library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成作者"},
			Media:  []library.MediaFile{{Role: "video", Path: "P01.mp4", Bytes: int64(len(payload)), SHA256: sha256HexSelfHealTest(payload)}},
			Parts:  []library.VideoPartRecord{{CID: 1, Page: 1, File: "P01.mp4"}},
		}); err != nil {
			_ = db.Close()
			t.Fatal(err)
		}
		_ = db.Close()

		rootsBytes, err := json.Marshal(struct {
			Version int      `json:"version"`
			Roots   []string `json:"roots"`
		}{
			Version: 1,
			Roots:   []string{loc.DefaultCacheDir, nestedShell, customEmptyShell, livesNoteShell},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(loc.DataDir, "library-roots.json"), rootsBytes, 0o600); err != nil {
			t.Fatal(err)
		}

		b, err := NewBackend(Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
		})
		if err != nil {
			t.Fatalf("NewBackend: %v", err)
		}
		seedBiliLogin(t, b)

		roots := b.lib.LibraryRoots()
		hasRoot := func(target string) bool {
			for _, r := range roots {
				if samePath(r, target) {
					return true
				}
			}
			return false
		}
		if hasRoot(nestedShell) {
			_ = b.Close()
			t.Fatalf("expected nestedShell pruned from LibraryRoots, got %v", roots)
		}
		if _, statErr := os.Lstat(nestedShell); !os.IsNotExist(statErr) {
			_ = b.Close()
			t.Fatalf("expected nestedShell removed from disk, stat err=%v", statErr)
		}
		if !hasRoot(loc.DefaultCacheDir) || !hasRoot(customEmptyShell) || !hasRoot(livesNoteShell) {
			_ = b.Close()
			t.Fatalf("expected active + customEmpty + livesNote roots preserved, got %v", roots)
		}
		if _, statErr := os.Stat(filepath.Join(customEmptyShell, "bilibili", "custom_empty")); statErr != nil {
			_ = b.Close()
			t.Fatalf("custom_empty folder was modified: %v", statErr)
		}
		if raw, rErr := os.ReadFile(livesNotePath); rErr != nil || string(raw) != "keep-user-live-note" {
			_ = b.Close()
			t.Fatalf("lives/note.txt damaged: raw=%q err=%v", string(raw), rErr)
		}
		if rep, err := b.RefreshLibrary(); err != nil || rep.Indexed != 1 {
			_ = b.Close()
			t.Fatalf("RefreshLibrary = %+v err=%v", rep, err)
		}
		if err := b.Close(); err != nil {
			t.Fatalf("first Backend.Close: %v", err)
		}

		// Restart Backend to verify startup self-heal is idempotent.
		b2, err := NewBackend(Options{
			Locations:        loc,
			Desktop:          NewMockDesktop(),
			DisableBgWorkers: true,
		})
		if err != nil {
			t.Fatalf("second NewBackend: %v", err)
		}
		defer b2.Close()
		seedBiliLogin(t, b2)
		if len(b2.lib.LibraryRoots()) != 3 {
			t.Fatalf("LibraryRoots after idempotent restart = %v, want 3 preserved roots", b2.lib.LibraryRoots())
		}
		if rep, err := b2.RebuildLibraryIndex(); err != nil || rep.Indexed != 1 {
			t.Fatalf("RebuildLibraryIndex after restart = %+v err=%v", rep, err)
		}
	})
}
