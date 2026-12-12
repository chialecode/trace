package service

import (
	"errors"
	"path/filepath"
	"testing"

	"github.com/chialecode/trace/internal/appdirs"
)

func TestNewBackendRejectsLocationsWithoutLogsCredentialsOrCacheDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	cacheDir := filepath.Join(dir, "cache")
	logsDir := filepath.Join(dataDir, "logs")
	credDir := filepath.Join(dataDir, "credentials")
	for name, loc := range map[string]appdirs.Locations{
		"logs dir missing":        {DataDir: dataDir, DefaultCacheDir: cacheDir, CredentialsDir: credDir},
		"credentials dir missing": {DataDir: dataDir, DefaultCacheDir: cacheDir, LogsDir: logsDir},
		"cache dir missing":       {DataDir: dataDir, LogsDir: logsDir, CredentialsDir: credDir},
	} {
		b, err := NewBackend(Options{Locations: loc, Desktop: NewMockDesktop(), DisableBgWorkers: true})
		if !errors.Is(err, errIncompleteLocations) {
			if err == nil {
				_ = b.Close()
			}
			t.Fatalf("%s: NewBackend err = %v, want errIncompleteLocations", name, err)
		}
	}
}
