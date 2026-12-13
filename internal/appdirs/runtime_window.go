package appdirs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// RuntimeWindowFile is an ephemeral marker inside DataDir recording whether
// the running TRACE process currently has a user-visible window open.
// tools/package -install reads it when cross-desktop Win32 EnumWindows cannot
// observe the interactive desktop (for example, from an isolated sandbox desktop).
const RuntimeWindowFile = "runtime-window.json"

const (
	runtimeWindowTempPrefix = ".trace-runtime-window-"
	runtimeWindowTempSuffix = ".tmp"
)

var (
	runtimeWindowMu             sync.Mutex
	runtimeWindowRenameBackoffs = []time.Duration{
		10 * time.Millisecond,
		25 * time.Millisecond,
		50 * time.Millisecond,
		100 * time.Millisecond,
	}
)

// RuntimeWindowState is the JSON payload stored in RuntimeWindowFile.
type RuntimeWindowState struct {
	PID        int    `json:"pid"`
	WindowOpen bool   `json:"windowOpen"`
	UpdatedAt  string `json:"updatedAt"`
}

// WriteRuntimeWindowState atomically writes the running instance's window
// visibility marker inside dataDir. Empty dataDir or non-positive pid is a no-op.
// It retries transient Windows sharing violations briefly and sweeps stale
// .trace-runtime-window-*.tmp files left behind by prior crashes or forced exits.
func WriteRuntimeWindowState(dataDir string, pid int, windowOpen bool) error {
	return writeRuntimeWindowState(dataDir, pid, windowOpen, os.Rename, isTransientRuntimeWindowRenameErr, time.Sleep)
}

func writeRuntimeWindowState(
	dataDir string,
	pid int,
	windowOpen bool,
	renameFn func(oldpath, newpath string) error,
	isRetryable func(error) bool,
	sleepFn func(time.Duration),
) error {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" || pid <= 0 {
		return nil
	}
	payload, err := json.Marshal(RuntimeWindowState{
		PID:        pid,
		WindowOpen: windowOpen,
		UpdatedAt:  time.Now().UTC().Format(time.RFC3339),
	})
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	runtimeWindowMu.Lock()
	defer runtimeWindowMu.Unlock()

	sweepStaleRuntimeWindowTemps(dataDir, "")

	tmp, err := os.CreateTemp(dataDir, runtimeWindowTempPrefix+"*"+runtimeWindowTempSuffix)
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	keepTmp := false
	defer func() {
		if !keepTmp {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(payload); err != nil {
		_ = tmp.Close()
		return err
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	target := filepath.Join(dataDir, RuntimeWindowFile)
	if err := renameWithRetry(tmpPath, target, renameFn, isRetryable, sleepFn); err != nil {
		return err
	}
	keepTmp = true
	return nil
}

func renameWithRetry(
	src, dst string,
	renameFn func(oldpath, newpath string) error,
	isRetryable func(error) bool,
	sleepFn func(time.Duration),
) error {
	var err error
	for attempt := 0; attempt <= len(runtimeWindowRenameBackoffs); attempt++ {
		err = renameFn(src, dst)
		if err == nil {
			return nil
		}
		if isRetryable == nil || !isRetryable(err) || attempt == len(runtimeWindowRenameBackoffs) {
			return err
		}
		if sleepFn != nil {
			sleepFn(runtimeWindowRenameBackoffs[attempt])
		}
	}
	return err
}

func isRuntimeWindowTempName(name string) bool {
	return strings.HasPrefix(name, runtimeWindowTempPrefix) &&
		strings.HasSuffix(name, runtimeWindowTempSuffix) &&
		len(name) > len(runtimeWindowTempPrefix)+len(runtimeWindowTempSuffix)
}

func sweepStaleRuntimeWindowTemps(dataDir, excludeBase string) {
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == excludeBase || !isRuntimeWindowTempName(name) {
			continue
		}
		if !entry.Type().IsRegular() {
			continue
		}
		_ = os.Remove(filepath.Join(dataDir, name))
	}
}

// ReadRuntimeWindowState reads and parses RuntimeWindowFile from dataDir.
// It returns ok=false when the file is absent, malformed, or lacks a valid PID.
func ReadRuntimeWindowState(dataDir string) (RuntimeWindowState, bool) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return RuntimeWindowState{}, false
	}
	raw, err := os.ReadFile(filepath.Join(dataDir, RuntimeWindowFile))
	if err != nil {
		return RuntimeWindowState{}, false
	}
	var st RuntimeWindowState
	if err := json.Unmarshal(raw, &st); err != nil || st.PID <= 0 {
		return RuntimeWindowState{}, false
	}
	return st, true
}

// RemoveRuntimeWindowState removes RuntimeWindowFile if it belongs to pid
// and sweeps any stale .trace-runtime-window-*.tmp files in dataDir.
func RemoveRuntimeWindowState(dataDir string, pid int) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" || pid <= 0 {
		return
	}
	runtimeWindowMu.Lock()
	defer runtimeWindowMu.Unlock()
	st, ok := ReadRuntimeWindowState(dataDir)
	if !ok || st.PID != pid {
		return
	}
	_ = os.Remove(filepath.Join(dataDir, RuntimeWindowFile))
	sweepStaleRuntimeWindowTemps(dataDir, "")
}
