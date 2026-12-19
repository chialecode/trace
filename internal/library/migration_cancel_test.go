package library

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

func TestMigrateCacheDirContextCancelRollsBackAndKeepsOriginals(t *testing.T) {
	t.Parallel()
	store := regressionStore(t)
	item1 := regressionItem(t, store, "BV1migCancel01")
	item2 := regressionItem(t, store, "BV1migCancel02")
	oldRoot := store.CacheDir()
	dest := filepath.Join(t.TempDir(), "migrated-cache")

	// Also place a user-owned file in item1's old folder to confirm it is untouched.
	userFile := filepath.Join(item1.ItemDir, "my-notes.txt")
	testutil.NoError(t, os.WriteFile(userFile, []byte("keep-user-file"), 0o600))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		mu       sync.Mutex
		stages   []string
		maxFiles int
		copyCall int
	)

	_, err := store.MigrateCacheDirContext(ctx, dest, true, CacheMigrationOptions{
		OnProgress: func(p CacheMigrationProgress) {
			mu.Lock()
			if len(stages) == 0 || stages[len(stages)-1] != p.Stage {
				stages = append(stages, p.Stage)
			}
			if p.CopiedFiles > maxFiles {
				maxFiles = p.CopiedFiles
			}
			mu.Unlock()
		},
		OnBeforeFileCopy: func(ctx context.Context, src, dst string) error {
			copyCall++
			if copyCall == 2 {
				// Cancel mid-migration after the first file has already been copied to dest.
				cancel()
				return ctx.Err()
			}
			return nil
		},
		Persist: func() error {
			t.Error("Persist must not be called when migration is canceled mid-copy")
			return nil
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("MigrateCacheDirContext err = %v, want context.Canceled", err)
	}
	if store.CacheDir() != oldRoot {
		t.Fatalf("active cache root changed on cancel: got %q, want %q", store.CacheDir(), oldRoot)
	}

	// Verify progress moved through scanning -> copying and copied at least 1 file before cancel.
	mu.Lock()
	if maxFiles < 1 || len(stages) < 2 || stages[0] != "scanning" || stages[1] != "copying" {
		t.Fatalf("unexpected progress stages=%v maxFiles=%d", stages, maxFiles)
	}
	mu.Unlock()

	// All original files & user file must remain intact.
	for _, item := range []ItemMetadata{item1, item2} {
		for _, name := range []string{"P01.mp4", "item.json"} {
			if _, statErr := os.Stat(filepath.Join(item.ItemDir, name)); statErr != nil {
				t.Fatalf("original file %s lost after cancel: %v", name, statErr)
			}
		}
	}
	if raw, err := os.ReadFile(userFile); err != nil || string(raw) != "keep-user-file" {
		t.Fatalf("user file damaged after cancel: raw=%q err=%v", string(raw), err)
	}

	// Destination must have zero leftover copied files or empty item/author subdirs.
	entries, err := os.ReadDir(dest)
	if err != nil {
		t.Fatalf("ReadDir(dest): %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("expected rolled-back destination to be empty, found %d entries", len(entries))
	}
}

func TestMigrateCacheDirContextDeferredCleanupReturnsCommittedErrorAndRecordsPendingDeletes(t *testing.T) {
	store := regressionStore(t)
	item := regressionItem(t, store, "BV1migLock001")
	dest := filepath.Join(t.TempDir(), "migrated-locked-cache")

	lockedOrig := filepath.Join(item.ItemDir, "P01.mp4")
	restoreRemove := SetCacheMigrationRemoveHookForTest(func(path string) error {
		if samePath(path, lockedOrig) {
			return os.ErrPermission
		}
		return os.Remove(path)
	})
	t.Cleanup(restoreRemove)

	persistCalled := false
	rep, err := store.MigrateCacheDirContext(context.Background(), dest, true, CacheMigrationOptions{
		Persist: func() error {
			persistCalled = true
			return nil
		},
	})
	if !persistCalled {
		t.Fatal("expected Persist to be called before post-commit cleanup")
	}
	var committedErr *CacheMigrationCommittedError
	if !errors.As(err, &committedErr) || committedErr == nil {
		t.Fatalf("expected *CacheMigrationCommittedError, got %T (%v)", err, err)
	}
	if committedErr.IndexErr != nil {
		t.Fatalf("expected nil IndexErr on deferred cleanup only, got %v", committedErr.IndexErr)
	}
	if committedErr.DeferredCleanupFiles != 1 {
		t.Fatalf("DeferredCleanupFiles = %d, want 1", committedErr.DeferredCleanupFiles)
	}
	if rep.Indexed != 1 {
		t.Fatalf("RebuildReport.Indexed = %d, want 1", rep.Indexed)
	}
	if !samePath(store.CacheDir(), dest) {
		t.Fatalf("store.CacheDir() = %q, want %q", store.CacheDir(), dest)
	}

	// Verify pending-deletes.json durably recorded the locked original file.
	store.mu.Lock()
	pending, rErr := store.readPendingDeletesLocked()
	store.mu.Unlock()
	if rErr != nil {
		t.Fatalf("readPendingDeletesLocked: %v", rErr)
	}
	found := false
	for _, rec := range pending {
		for _, p := range rec.RegisteredFiles {
			if samePath(p, lockedOrig) {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("expected locked original file recorded in pending-deletes.json, got %+v", pending)
	}
}
