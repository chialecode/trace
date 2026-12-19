package appdirs

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/testutil"
)

func listRuntimeWindowTemps(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir(%s): %v", dir, err)
	}
	var out []string
	for _, entry := range entries {
		if isRuntimeWindowTempName(entry.Name()) && entry.Type().IsRegular() {
			out = append(out, entry.Name())
		}
	}
	return out
}

func TestRuntimeWindowStateLifecycle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	if _, ok := ReadRuntimeWindowState(dir); ok {
		t.Fatal("expected missing marker to report ok=false")
	}

	if err := WriteRuntimeWindowState(dir, 1234, true); err != nil {
		t.Fatalf("WriteRuntimeWindowState(true): %v", err)
	}
	st, ok := ReadRuntimeWindowState(dir)
	if !ok || st.PID != 1234 || !st.WindowOpen || st.UpdatedAt == "" {
		t.Fatalf("ReadRuntimeWindowState = (%+v, %v), want pid=1234 open=true", st, ok)
	}

	if err := WriteRuntimeWindowState(dir, 1234, false); err != nil {
		t.Fatalf("WriteRuntimeWindowState(false): %v", err)
	}
	st, ok = ReadRuntimeWindowState(dir)
	if !ok || st.PID != 1234 || st.WindowOpen {
		t.Fatalf("ReadRuntimeWindowState = (%+v, %v), want pid=1234 open=false", st, ok)
	}

	// Another PID must not remove this instance's marker.
	RemoveRuntimeWindowState(dir, 9999)
	if _, ok := ReadRuntimeWindowState(dir); !ok {
		t.Fatal("RemoveRuntimeWindowState removed another PID's marker")
	}

	RemoveRuntimeWindowState(dir, 1234)
	if _, ok := ReadRuntimeWindowState(dir); ok {
		t.Fatal("RemoveRuntimeWindowState failed to remove own marker")
	}

	// Corrupt or invalid PID markers are ignored safely.
	testutil.NoError(t, os.WriteFile(filepath.Join(dir, RuntimeWindowFile), []byte("{bad json"), 0o600))
	if _, ok := ReadRuntimeWindowState(dir); ok {
		t.Fatal("corrupt marker reported ok=true")
	}
}

func TestRuntimeWindowWriteRetriesTransientRenameError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	transientErr := errors.New("synthetic sharing violation")
	attempts := 0
	var sleeps []time.Duration
	err := writeRuntimeWindowState(
		dir,
		2345,
		true,
		func(src, dst string) error {
			attempts++
			if attempts <= 2 {
				return transientErr
			}
			return os.Rename(src, dst)
		},
		func(err error) bool { return errors.Is(err, transientErr) },
		func(d time.Duration) { sleeps = append(sleeps, d) },
	)
	if err != nil {
		t.Fatalf("writeRuntimeWindowState failed despite transient recovery: %v", err)
	}
	if attempts != 3 {
		t.Fatalf("rename attempts = %d, want 3", attempts)
	}
	if !slices.Equal(sleeps, runtimeWindowRenameBackoffs[:2]) {
		t.Fatalf("recorded backoff sleeps = %v, want %v", sleeps, runtimeWindowRenameBackoffs[:2])
	}
	st, ok := ReadRuntimeWindowState(dir)
	if !ok || st.PID != 2345 || !st.WindowOpen {
		t.Fatalf("ReadRuntimeWindowState = (%+v, %v), want pid=2345 open=true", st, ok)
	}
	if temps := listRuntimeWindowTemps(t, dir); len(temps) != 0 {
		t.Fatalf("unexpected leftover temp files after retry recovery: %v", temps)
	}
}

func TestRuntimeWindowWriteNonRetryableAndExhaustedRenameCleansTemp(t *testing.T) {
	t.Parallel()

	t.Run("NonRetryableFailsImmediately", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		fatalErr := errors.New("synthetic non-retryable rename failure")
		attempts := 0
		sleeps := 0
		err := writeRuntimeWindowState(
			dir,
			3456,
			true,
			func(_, _ string) error {
				attempts++
				return fatalErr
			},
			func(error) bool { return false },
			func(time.Duration) { sleeps++ },
		)
		if !errors.Is(err, fatalErr) {
			t.Fatalf("err = %v, want %v", err, fatalErr)
		}
		if attempts != 1 || sleeps != 0 {
			t.Fatalf("attempts=%d sleeps=%d, want (1, 0)", attempts, sleeps)
		}
		if temps := listRuntimeWindowTemps(t, dir); len(temps) != 0 {
			t.Fatalf("leftover temp files after non-retryable failure: %v", temps)
		}
	})

	t.Run("RetryExhaustedCleansTemp", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		transientErr := errors.New("persistent sharing violation")
		attempts := 0
		var sleeps []time.Duration
		err := writeRuntimeWindowState(
			dir,
			3457,
			false,
			func(_, _ string) error {
				attempts++
				return transientErr
			},
			func(err error) bool { return errors.Is(err, transientErr) },
			func(d time.Duration) { sleeps = append(sleeps, d) },
		)
		if !errors.Is(err, transientErr) {
			t.Fatalf("err = %v, want %v", err, transientErr)
		}
		wantAttempts := 1 + len(runtimeWindowRenameBackoffs)
		if attempts != wantAttempts {
			t.Fatalf("attempts = %d, want %d", attempts, wantAttempts)
		}
		if !slices.Equal(sleeps, runtimeWindowRenameBackoffs) {
			t.Fatalf("sleeps = %v, want %v", sleeps, runtimeWindowRenameBackoffs)
		}
		if temps := listRuntimeWindowTemps(t, dir); len(temps) != 0 {
			t.Fatalf("leftover temp files after exhausted retries: %v", temps)
		}
	})
}

func TestRuntimeWindowSweepsStaleTempsAndPreservesOtherEntries(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	stale1 := filepath.Join(dir, ".trace-runtime-window-1111.tmp")
	stale2 := filepath.Join(dir, ".trace-runtime-window-2222.tmp")
	unrelatedFile := filepath.Join(dir, "settings.json")
	otherTemp := filepath.Join(dir, ".trace-other-1234.tmp")
	emptyWildcard := filepath.Join(dir, ".trace-runtime-window-.tmp")
	matchingDir := filepath.Join(dir, ".trace-runtime-window-dir.tmp")

	for _, p := range []string{stale1, stale2, unrelatedFile, otherTemp, emptyWildcard} {
		if err := os.WriteFile(p, []byte("fixture"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", p, err)
		}
	}
	if err := os.Mkdir(matchingDir, 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", matchingDir, err)
	}

	// WriteRuntimeWindowState sweeps stale .trace-runtime-window-*.tmp files.
	if err := WriteRuntimeWindowState(dir, 5555, true); err != nil {
		t.Fatalf("WriteRuntimeWindowState: %v", err)
	}
	if temps := listRuntimeWindowTemps(t, dir); len(temps) != 0 {
		t.Fatalf("expected stale temps swept on write, remaining: %v", temps)
	}
	for _, kept := range []string{unrelatedFile, otherTemp, emptyWildcard, matchingDir} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected non-target entry %s preserved: %v", kept, err)
		}
	}

	// Seed another stale temp and verify RemoveRuntimeWindowState with another PID leaves both marker and temp intact.
	stale3 := filepath.Join(dir, ".trace-runtime-window-3333.tmp")
	if err := os.WriteFile(stale3, []byte("orphan"), 0o600); err != nil {
		t.Fatalf("seed stale3: %v", err)
	}
	RemoveRuntimeWindowState(dir, 9999)
	if _, err := os.Stat(stale3); err != nil {
		t.Fatalf("RemoveRuntimeWindowState with mismatched PID swept temp: %v", err)
	}
	if _, ok := ReadRuntimeWindowState(dir); !ok {
		t.Fatal("RemoveRuntimeWindowState with mismatched PID removed marker")
	}

	// Matching PID removes marker and sweeps stale temp.
	RemoveRuntimeWindowState(dir, 5555)
	if _, ok := ReadRuntimeWindowState(dir); ok {
		t.Fatal("RemoveRuntimeWindowState with matching PID kept marker")
	}
	if temps := listRuntimeWindowTemps(t, dir); len(temps) != 0 {
		t.Fatalf("expected stale temps swept on remove, remaining: %v", temps)
	}
	if _, err := os.Stat(unrelatedFile); err != nil {
		t.Fatalf("unrelatedFile removed unexpectedly: %v", err)
	}
}

func TestRuntimeWindowConcurrentWritesLeaveNoTemps(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	var wg sync.WaitGroup
	errs := make(chan error, 16)
	for i := range 16 {
		wg.Add(1)
		go func(open bool) {
			defer wg.Done()
			if err := WriteRuntimeWindowState(dir, 6789, open); err != nil {
				errs <- err
			}
		}(i%2 == 0)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent WriteRuntimeWindowState failed: %v", err)
	}
	if temps := listRuntimeWindowTemps(t, dir); len(temps) != 0 {
		t.Fatalf("concurrent writes left temp files: %v", temps)
	}
	st, ok := ReadRuntimeWindowState(dir)
	if !ok || st.PID != 6789 {
		t.Fatalf("ReadRuntimeWindowState = (%+v, %v), want pid=6789", st, ok)
	}
}
