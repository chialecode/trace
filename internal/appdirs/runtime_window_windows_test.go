//go:build windows

package appdirs

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestIsTransientRuntimeWindowRenameErrWindows(t *testing.T) {
	t.Parallel()

	for _, err := range []error{
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		windows.ERROR_ACCESS_DENIED,
		&os.LinkError{Op: "rename", Old: "a", New: "b", Err: windows.ERROR_SHARING_VIOLATION},
	} {
		if !isTransientRuntimeWindowRenameErr(err) {
			t.Fatalf("isTransientRuntimeWindowRenameErr(%v) = false, want true", err)
		}
	}
	for _, err := range []error{
		nil,
		os.ErrNotExist,
		windows.ERROR_FILE_NOT_FOUND,
	} {
		if isTransientRuntimeWindowRenameErr(err) {
			t.Fatalf("isTransientRuntimeWindowRenameErr(%v) = true, want false", err)
		}
	}
}

func TestRuntimeWindowWriteSurvivesBriefWindowsSharingLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	if err := WriteRuntimeWindowState(dir, 7777, false); err != nil {
		t.Fatalf("initial WriteRuntimeWindowState: %v", err)
	}
	target := filepath.Join(dir, RuntimeWindowFile)
	targetUTF16, err := windows.UTF16PtrFromString(target)
	if err != nil {
		t.Fatalf("UTF16PtrFromString: %v", err)
	}
	// Hold target open without FILE_SHARE_DELETE (matching Go's os.Open/os.ReadFile on Windows)
	// so the first real os.Rename fails with a transient Windows sharing/access error.
	h, err := windows.CreateFile(
		targetUTF16,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile(%s): %v", target, err)
	}
	defer func() {
		if h != 0 {
			_ = windows.CloseHandle(h)
		}
	}()

	var firstErr error
	attempts := 0
	err = writeRuntimeWindowState(
		dir,
		7777,
		true,
		func(src, dst string) error {
			attempts++
			rErr := os.Rename(src, dst)
			if attempts == 1 {
				firstErr = rErr
				_ = windows.CloseHandle(h)
				h = 0
			}
			return rErr
		},
		isTransientRuntimeWindowRenameErr,
		func(time.Duration) {},
	)
	if err != nil {
		t.Fatalf("writeRuntimeWindowState failed under brief Windows reader lock: %v", err)
	}
	if firstErr == nil || !isTransientRuntimeWindowRenameErr(firstErr) {
		t.Fatalf("first real Windows os.Rename err = %v, want transient sharing/access error", firstErr)
	}
	if attempts != 2 {
		t.Fatalf("rename attempts = %d, want 2", attempts)
	}

	st, ok := ReadRuntimeWindowState(dir)
	if !ok || st.PID != 7777 || !st.WindowOpen {
		t.Fatalf("ReadRuntimeWindowState = (%+v, %v), want pid=7777 open=true", st, ok)
	}
	if temps := listRuntimeWindowTemps(t, dir); len(temps) != 0 {
		t.Fatalf("leftover temp files after Windows sharing-lock retry: %v", temps)
	}
}
