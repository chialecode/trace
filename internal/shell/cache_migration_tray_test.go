package shell

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/credential"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/storage"
	"github.com/egoist/mygo"
)

func TestShellQuitWarnsDuringCacheMigrationAndCloseToTrayContinues(t *testing.T) {
	loc, b := newTestShellBackend(t, "dev")

	// Seed synthetic Bilibili credential and one synthetic cached item on disk + library index.
	credStore, _, err := credential.Open(filepath.Join(loc.CredentialsDir, "bilibili.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := credStore.SaveManual("SESSDATA=SYNTH_SHELL_MIG_SESS; bili_jct=SYNTH_JCT; DedeUserID=1001", ""); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()

	// Reopen backend so it picks up the seeded credential cleanly.
	b, err = service.NewBackend(service.Options{
		Locations:        loc,
		Desktop:          service.NewMockDesktop(),
		DisableBgWorkers: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })

	itemDir := filepath.Join(loc.DefaultCacheDir, "bilibili", "1001", "videos", "BV1shellMig01")
	if err := os.MkdirAll(itemDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(itemDir, "P01.mp4"), []byte("synthetic-shell-video"), 0o600); err != nil {
		t.Fatal(err)
	}
	manifest := `{"version":1,"site":"bilibili","kind":"video","id":"BV1shellMig01","title":"Shell Mig","status":"complete","pubTs":1710000000,"directCached":true,"author":{"site":"bilibili","mid":1001,"uid":"1001","name":"UP"},"media":[{"role":"video","path":"P01.mp4"}],"parts":[{"cid":1,"page":1,"file":"P01.mp4"}]}`
	if err := storage.WriteFileAtomic(filepath.Join(itemDir, "item.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := b.RebuildLibraryIndex(); err != nil {
		t.Fatalf("RebuildLibraryIndex: %v", err)
	}

	dest := filepath.Join(t.TempDir(), "shell-migrated-cache")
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

	st, err := b.StartCacheRootMigration(dest, true)
	if err != nil {
		t.Fatalf("StartCacheRootMigration: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for migration copy hook")
	}

	s := NewShell(loc, b)
	s.quiet = "" // interactive mode

	// 1. ActiveWork & hasActiveWork reflect active cache migration.
	if tasks, recs := s.activeWorkCounts(); tasks != 1 || recs != 0 || !s.hasActiveWork() {
		t.Fatalf("activeWorkCounts during migration = (%d, %d), hasActiveWork=%v", tasks, recs, s.hasActiveWork())
	}

	// 2. RequestQuit(false) warns the user specifically about cache migration; cancelling keeps it running.
	prompted := make(chan mygo.MessageOptions, 1)
	s.confirmQuitDialog = func(opts mygo.MessageOptions) (mygo.MessageResult, error) {
		prompted <- opts
		return mygo.MessageResult{Button: 0}, nil // Cancel quit
	}
	s.RequestQuit(false)
	select {
	case opts := <-prompted:
		if !strings.Contains(opts.Message, "正在迁移缓存位置") {
			t.Fatalf("quit confirm message = %q, want migration warning", opts.Message)
		}
		if !strings.Contains(opts.Detail, "托盘") {
			t.Fatalf("quit confirm detail = %q, want close-to-tray guidance", opts.Detail)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RequestQuit(false) did not warn while cache migration was running")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		s.mu.Lock()
		open := s.quitConfirmOpen
		quitting := s.quitting
		s.mu.Unlock()
		if !open {
			if quitting {
				t.Fatal("canceling quit confirmation must not quit")
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 3. Update controller RestartPrompt also warns while migrating.
	upd := newUpdateController(b, func() {}, func() {})
	if prompt := upd.RestartPrompt(); !strings.Contains(prompt, "正在迁移缓存位置") {
		t.Fatalf("UpdateController.RestartPrompt() = %q, want migration warning", prompt)
	}

	// 4. Close-to-tray state persistence does NOT stop or cancel backend migration.
	_ = s.persistCloseToTrayState("settings", 1280, 860, true, false)
	if !b.CacheRootMigrationStatus().Running {
		t.Fatal("close-to-tray stopped active backend cache migration")
	}

	// 5. Unblocking completes migration cleanly while in tray!
	unblock()
	finishDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(finishDeadline) {
		cur := b.CacheRootMigrationStatus()
		if cur.RunID == st.RunID && !cur.Running {
			if cur.Status != service.CacheMigrationCompleted {
				t.Fatalf("migration ended with status %q err=%q, want completed", cur.Status, cur.LastError)
			}
			if !strings.EqualFold(filepath.Clean(b.GetSettings().CacheDir), filepath.Clean(dest)) {
				t.Fatalf("CacheDir = %q, want %q", b.GetSettings().CacheDir, dest)
			}
			if tasks, recs := s.activeWorkCounts(); tasks != 0 || recs != 0 || s.hasActiveWork() {
				t.Fatalf("activeWorkCounts after completion = (%d, %d)", tasks, recs)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("migration did not complete after unblock")
}
