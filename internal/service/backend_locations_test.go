package service

import (
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/appdirs"
)

func TestNewBackendRejectsLocationsWithoutLogsOrCredentialsDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cacheDir := filepath.Join(dir, "cache")
	for name, loc := range map[string]appdirs.Locations{
		"logs dir missing":        {DataDir: dataDir, DefaultCacheDir: cacheDir, CredentialsDir: filepath.Join(dataDir, "credentials")},
		"credentials dir missing": {DataDir: dataDir, DefaultCacheDir: cacheDir, LogsDir: filepath.Join(dataDir, "logs")},
	} {
		b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
		if err == nil {
			_ = b.Close()
			t.Fatalf("%s: NewBackend accepted locations that would write into the working directory", name)
		}
	}
}
