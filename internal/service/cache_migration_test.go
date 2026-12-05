package service

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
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

	evMu.Lock()
	hasCompletedEvt := false
	for _, m := range migEvents {
		if m == CacheMigrationCompleted {
			hasCompletedEvt = true
		}
	}
	evMu.Unlock()
	if !hasCompletedEvt {
		t.Fatalf("expected EventCacheMigrationUpdated(completed), got %v", migEvents)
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
