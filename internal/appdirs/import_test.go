package appdirs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

func TestLegacyImportLockedCompleteAndIdempotent(t *testing.T) {
	local := t.TempDir()
	src, dst := filepath.Join(local, "trace-dev"), filepath.Join(local, "TRACE")
	testutil.NoError(t, ImportLegacyData(local))
	checkAbsent := func(path string) {
		t.Helper()
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("unexpected %s: %v", path, err)
		}
	}
	checkAbsent(dst)
	testutil.NoError(t, os.MkdirAll(filepath.Join(src, "credentials"), 0700))
	files := []string{"credentials/fixture.bin", "settings.json", "library.db", "library.db-wal"}
	for _, name := range files {
		testutil.NoError(t, os.WriteFile(filepath.Join(src, name), []byte(name), 0600))
	}
	oldPairs := []byte(`{"version":1,"devices":[{"id":"1"},{"id":"2"},{"id":"3"},{"id":"4"},{"id":"5"}]}`)
	testutil.NoError(t, os.WriteFile(filepath.Join(src, "companion.json"), oldPairs, 0600))
	testutil.NoError(t, os.WriteFile(filepath.Join(src, RuntimeWindowFile), nil, 0600))
	lock, err := LockDataDir(src)
	testutil.NoError(t, err)
	err = ImportLegacyData(local)
	testutil.NoError(t, lock.Release())
	if !errors.Is(err, ErrAlreadyLocked) {
		t.Fatalf("running profile: %v", err)
	}
	checkAbsent(dst)
	testutil.NoError(t, ImportLegacyData(local))
	for _, name := range files {
		for _, dir := range []string{src, dst} {
			b, err := os.ReadFile(filepath.Join(dir, name))
			testutil.NoError(t, err)
			if string(b) != name {
				t.Fatalf("changed %s", name)
			}
		}
	}
	checkAbsent(filepath.Join(dst, "companion.json"))
	if b, err := os.ReadFile(filepath.Join(src, "companion.json")); err != nil || string(b) != string(oldPairs) {
		t.Fatal("old pairs lost")
	}
	if _, err := os.Stat(filepath.Join(dst, LegacyStartupPending)); err != nil {
		t.Fatal(err)
	}
	checkAbsent(filepath.Join(dst, "app.lock"))
	checkAbsent(filepath.Join(dst, RuntimeWindowFile))
	p := filepath.Join(dst, "settings.json")
	testutil.NoError(t, os.WriteFile(p, []byte("current"), 0600))
	testutil.NoError(t, ImportLegacyData(local))
	if b, err := os.ReadFile(p); err != nil || string(b) != "current" {
		t.Fatalf("overwrote current profile: %v", err)
	}
}

func TestLegacyImportRejectsLinkAndCleansStaging(t *testing.T) {
	local := t.TempDir()
	src := filepath.Join(local, "trace-dev")
	testutil.NoError(t, os.Mkdir(src, 0700))
	testutil.NoError(t, os.WriteFile(filepath.Join(src, "settings.json"), nil, 0600))
	if err := os.Symlink(t.TempDir(), filepath.Join(src, "z-link")); err != nil {
		t.Skip(err)
	}
	if err := ImportLegacyData(local); err == nil {
		t.Fatal("accepted a link")
	}
	entries, err := os.ReadDir(local)
	testutil.NoError(t, err)
	if len(entries) != 1 || entries[0].Name() != "trace-dev" {
		t.Fatalf("partial import: %v", entries)
	}
}
