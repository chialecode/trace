package transfer

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/testutil"
)

func TestScanSkipsRootLevelWatchLaterDir(t *testing.T) {
	t.Parallel()
	lib := newLib(t)
	src := t.TempDir()

	// Normal main library item at root.
	writeItem(t, filepath.Join(src, "bilibili", "1001", "videos", "BV1scanMain01"),
		video("BV1scanMain01", "主库视频"),
		file{path: "P01.mp4", role: "video", data: []byte("main-video-data")},
	)

	// Root-level watchlater/ containing both wl-item.json and a rogue item.json + media files.
	wlItemDir := filepath.Join(src, library.WatchLaterRootDirName, "bilibili", "2002", "videos", "BV1scanWL0001")
	writeItem(t, wlItemDir,
		video("BV1scanWL0001", "稍后再看隔离条目"),
		file{path: "P01.mp4", role: "video", data: []byte("wl-video-data")},
	)
	testutil.NoError(t, os.WriteFile(filepath.Join(wlItemDir, library.WatchLaterManifestName), []byte(`{"version":1}`), 0o600))

	plan, err := Scan(context.Background(), src, lib, nil)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if len(plan.Entries) != 1 {
		t.Fatalf("len(plan.Entries) = %d, want 1 (entries=%+v)", len(plan.Entries), plan.Entries)
	}
	if plan.Entries[0].ItemKey != "bilibili:video:BV1scanMain01" {
		t.Fatalf("entry ItemKey = %q, want bilibili:video:BV1scanMain01", plan.Entries[0].ItemKey)
	}
	if plan.Counts[CategoryUnrecognized] != 0 {
		t.Fatalf("plan.Counts[CategoryUnrecognized] = %d, want 0 (watchlater/ must be skipped cleanly)", plan.Counts[CategoryUnrecognized])
	}
}
