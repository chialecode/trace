//go:build windows

package live

import (
	"os"
	"path/filepath"
	"testing"

	"trace.invalid/trace/internal/testutil"
)

func TestProbeVolumeStorageWindowsNonAdminSmoke(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	info := probeVolumeStorage(dir)
	if info.VolumeID == "" {
		t.Fatalf("expected non-empty VolumeID from non-admin Windows probe for temp dir, got %+v", info)
	}
	if info.DriveType == DriveTypeUnknown || info.DriveType == DriveTypeNoRootDir {
		t.Fatalf("unexpected DriveType from Windows probe: %+v", info)
	}
	// Non-existent nested subdir should resolve via nearestExistingDir to the exact same volume.
	nested := filepath.Join(dir, "not", "created", "yet")
	nestedInfo := probeVolumeStorage(nested)
	if nestedInfo.VolumeID != info.VolumeID {
		t.Fatalf("nested path resolved to different volume: nested=%+v base=%+v", nestedInfo, info)
	}
	// Safe real dir & file helpers on Windows.
	if !isSafeRealDir(dir) {
		t.Fatal("expected temp dir to pass isSafeRealDir")
	}
	f := filepath.Join(dir, "sample.part")
	testutil.NoError(t, os.WriteFile(f, []byte("ok"), 0o600))
	if !isSafeRealRegularFile(f) {
		t.Fatal("expected regular file to pass isSafeRealRegularFile")
	}
	if isSafeRealRegularFile(dir) {
		t.Fatal("expected directory to fail isSafeRealRegularFile")
	}
}
