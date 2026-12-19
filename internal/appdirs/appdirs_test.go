package appdirs

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestResolvePortableAndInstalledPaths(t *testing.T) {
	tmp := t.TempDir()
	localAppData := filepath.Join(tmp, "LocalAppData")
	docsDir := filepath.Join(tmp, "Documents")
	exeDir := filepath.Join(tmp, "bin", "TRACE")
	if err := os.MkdirAll(exeDir, 0o700); err != nil {
		t.Fatalf("mkdir exeDir: %v", err)
	}
	exePath := filepath.Join(exeDir, "TRACE.exe")

	// 1. Installed stable
	stableLoc, err := ResolveWithOptions(Options{
		Channel:      "stable",
		ExePath:      exePath,
		ForceMode:    "installed",
		LocalAppData: localAppData,
		DocumentsDir: docsDir,
	})
	if err != nil {
		t.Fatalf("ResolveWithOptions(stable): %v", err)
	}
	if stableLoc.AppName != "trace" {
		t.Fatalf("expected AppName=trace, got %q", stableLoc.AppName)
	}
	if stableLoc.DisplayName != "TRACE" {
		t.Fatalf("expected DisplayName=TRACE, got %q", stableLoc.DisplayName)
	}
	if stableLoc.Identifier != "app.desktop.trace" {
		t.Fatalf("expected Identifier=app.desktop.trace, got %q", stableLoc.Identifier)
	}
	wantStableData := filepath.Join(localAppData, "TRACE")
	if stableLoc.DataDir != wantStableData {
		t.Fatalf("DataDir = %q, want %q", stableLoc.DataDir, wantStableData)
	}
	wantStableCache := filepath.Join(docsDir, "TRACE")
	if stableLoc.DefaultCacheDir != wantStableCache {
		t.Fatalf("DefaultCacheDir = %q, want %q", stableLoc.DefaultCacheDir, wantStableCache)
	}

	for _, path := range []string{stableLoc.CredentialsDir, stableLoc.LogsDir, stableLoc.TempDir, stableLoc.LockFile} {
		assertRelativeLowercase(t, stableLoc.DataDir, path)
	}
	isolated, err := ResolveWithOptions(Options{Channel: "test", LocalAppData: localAppData, DocumentsDir: docsDir, ExePath: exePath, ForceMode: "installed"})
	if err != nil || isolated.DataDir != filepath.Join(localAppData, "trace-test") || isolated.DefaultCacheDir != filepath.Join(docsDir, "trace-test") || isolated.AppName != "trace-test" || isolated.DisplayName != "TRACE Test" || isolated.Identifier != "app.desktop.trace-test" || isolated.LockFile == stableLoc.LockFile {
		t.Fatalf("test identity: %+v, %v", isolated, err)
	}

	// 3. Portable detected via portable.flag
	flagPath := filepath.Join(exeDir, "portable.flag")
	if err := os.WriteFile(flagPath, []byte("1\n"), 0o600); err != nil {
		t.Fatalf("write portable.flag: %v", err)
	}
	portableLoc, err := ResolveWithOptions(Options{
		Channel:      "stable",
		ExePath:      filepath.Join(exeDir, "TRACE.exe"),
		LocalAppData: localAppData,
		DocumentsDir: docsDir,
	})
	if err != nil {
		t.Fatalf("ResolveWithOptions(portable): %v", err)
	}
	if portableLoc.Mode != "portable" {
		t.Fatalf("expected Mode=portable, got %q", portableLoc.Mode)
	}
	wantPortableData := filepath.Join(exeDir, "trace-data")
	if portableLoc.DataDir != wantPortableData {
		t.Fatalf("portable DataDir = %q, want %q", portableLoc.DataDir, wantPortableData)
	}
	wantPortableCache := filepath.Join(exeDir, "trace-data", "library")
	if portableLoc.DefaultCacheDir != wantPortableCache {
		t.Fatalf("portable DefaultCacheDir = %q, want %q", portableLoc.DefaultCacheDir, wantPortableCache)
	}
	assertRelativeLowercase(t, exeDir, portableLoc.DataDir)
	assertRelativeLowercase(t, exeDir, portableLoc.DefaultCacheDir)
	assertRelativeLowercase(t, exeDir, portableLoc.CredentialsDir)
	assertRelativeLowercase(t, exeDir, portableLoc.LogsDir)
	assertRelativeLowercase(t, exeDir, portableLoc.TempDir)
	assertRelativeLowercase(t, exeDir, portableLoc.LockFile)
}

func TestLockDataDirExclusive(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "trace-data")
	lock1, err := LockDataDir(dataDir)
	if err != nil {
		t.Fatalf("first LockDataDir failed: %v", err)
	}
	defer func() { _ = lock1.Release() }()

	if _, err := LockDataDir(dataDir); !errors.Is(err, ErrAlreadyLocked) {
		t.Fatalf("second LockDataDir error = %v, want ErrAlreadyLocked", err)
	}

	if err := lock1.Release(); err != nil {
		t.Fatalf("Release lock1: %v", err)
	}

	lock2, err := LockDataDir(dataDir)
	if err != nil {
		t.Fatalf("re-acquire LockDataDir failed: %v", err)
	}
	_ = lock2.Release()
}

func TestDocumentsKnownFolderRedirect(t *testing.T) {
	tmp := t.TempDir()
	redirectedDocs := filepath.Join(tmp, "OneDrive", "Documents")
	loc, err := ResolveWithOptions(Options{
		Channel:      "stable",
		ForceMode:    "installed",
		LocalAppData: filepath.Join(tmp, "LocalAppData"),
		DocumentsDir: redirectedDocs,
	})
	if err != nil {
		t.Fatalf("ResolveWithOptions: %v", err)
	}
	want := filepath.Join(redirectedDocs, "TRACE")
	if loc.DefaultCacheDir != want {
		t.Fatalf("DefaultCacheDir = %q, want %q", loc.DefaultCacheDir, want)
	}
}

func assertRelativeLowercase(t *testing.T, base, target string) {
	t.Helper()
	rel, err := filepath.Rel(base, target)
	if err != nil {
		t.Fatalf("filepath.Rel(%q, %q): %v", base, target, err)
	}
	if rel != strings.ToLower(rel) {
		t.Fatalf("TRACE-owned path segment %q contains uppercase characters", rel)
	}
}

func TestAutostartValueNameChannelIsolation(t *testing.T) {
	for ch, want := range map[string]string{"stable": "app.desktop.trace", "test": "app.desktop.trace-test", "dev": "app.desktop.trace"} {
		if got := AutostartValueNameForChannel(ch); got != want {
			t.Fatalf("%s Run value = %q, want %q", ch, got, want)
		}
	}
}

func TestStoredBrandSpellingAndCustomRoots(t *testing.T) {
	root := t.TempDir()
	opts := Options{Channel: "stable", ForceMode: "installed", LocalAppData: filepath.Join(root, "local"), DocumentsDir: filepath.Join(root, "docs")}
	for _, parent := range []string{opts.LocalAppData, opts.DocumentsDir} {
		old := filepath.Join(parent, "trace")
		if err := os.MkdirAll(old, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(old, "keep"), []byte("existing"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	loc, err := ResolveWithOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	_, statErr := os.Stat(loc.DefaultCacheDir)
	caseSensitive := os.IsNotExist(statErr)
	for range 2 {
		if err := EnsureDirectories(loc); err != nil {
			t.Fatal(err)
		}
	}
	check := func(path string) {
		t.Helper()
		entries, err := os.ReadDir(filepath.Dir(path))
		if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
			t.Fatalf("disk spelling for %s: %v, %v", path, entries, err)
		}
	}
	for _, path := range []string{loc.DataDir, loc.DefaultCacheDir} {
		if caseSensitive && path == loc.DefaultCacheDir {
			if _, err := os.Stat(path); err != nil {
				t.Fatal(err)
			}
			path = filepath.Join(opts.DocumentsDir, "trace")
		} else {
			check(path)
		}
		if data, err := os.ReadFile(filepath.Join(path, "keep")); err != nil || string(data) != "existing" {
			t.Fatalf("lost existing data in %s", path)
		}
	}
	opts.DataDir = filepath.Join(root, "custom", "trace")
	opts.CacheDir = filepath.Join(root, "custom-media", "TrAcE")
	custom, err := ResolveWithOptions(opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := EnsureDirectories(custom); err != nil {
		t.Fatal(err)
	}
	check(opts.DataDir)
	check(opts.CacheDir)
}
