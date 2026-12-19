package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/appdirs"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/testutil"
)

func TestSeedSyntheticData(t *testing.T) {
	tmpRoot := t.TempDir()
	dataDir := filepath.Join(tmpRoot, "data")
	cacheDir := filepath.Join(tmpRoot, "cache")
	for _, d := range []string{dataDir, cacheDir} {
		testutil.NoError(t, os.MkdirAll(d, 0o700))
	}
	loc := appdirs.Locations{
		Channel:         "stable",
		AppName:         "trace",
		DisplayName:     "TRACE",
		Identifier:      "app.desktop.trace",
		DataDir:         dataDir,
		DefaultCacheDir: cacheDir,
		CredentialsDir:  filepath.Join(dataDir, "credentials"),
		LogsDir:         filepath.Join(dataDir, "logs"),
		TempDir:         filepath.Join(tmpRoot, "tmp"),
		LockFile:        filepath.Join(dataDir, "app.lock"),
	}
	backend, err := service.NewBackend(service.Options{
		Locations:        loc,
		DisableBgWorkers: true,
		NodeName:         "DevTestPC",
		BilibiliOpts: bilibili.ClientOptions{
			WrapTransport: func(http.RoundTripper) http.RoundTripper {
				return syntheticAuthRoundTripper{}
			},
		},
	})
	if err != nil {
		t.Fatalf("NewBackend: %v", err)
	}
	defer backend.Close()

	if err := seedSyntheticData(backend, dataDir, cacheDir); err != nil {
		t.Fatalf("seedSyntheticData: %v", err)
	}
	subs, err := backend.ListSubscriptions()
	if err != nil || len(subs) != 2 {
		t.Fatalf("ListSubscriptions = %d, err=%v; want 2", len(subs), err)
	}
	items, err := backend.ListLibraryItems(library.FeedFilter{Limit: 20})
	if err != nil || len(items) != 3 {
		t.Fatalf("ListLibraryItems = %d, err=%v; want 3", len(items), err)
	}
	if mp4 := makeSyntheticMP4Bytes(); len(mp4) < 1024 {
		t.Fatalf("synthetic MP4 too small: %d", len(mp4))
	}
	for _, tc := range [][2]string{
		{"bilibili", "1001"},
		{"douyin", "MS4wLjABAAAA_SynthDevDouyin001"},
		{"weibo", "500000001"},
	} {
		if got := backend.AccountAvatarPath(tc[0], tc[1]); got == "" {
			t.Fatalf("AccountAvatarPath(%q, %q) = empty, want seeded avatar PNG", tc[0], tc[1])
		}
	}
}
