//go:build !windows

package live

import (
	"trace.invalid/trace/internal/diskspace"

	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func probeVolumeStorage(dir string) VolumeStorageInfo {
	target := diskspace.NearestExistingDir(dir)
	var st unix.Stat_t
	if err := unix.Stat(target, &st); err != nil {
		return VolumeStorageInfo{}
	}
	return VolumeStorageInfo{
		VolumeID: fmt.Sprintf("dev:%d", uint64(st.Dev)),
	}
}

func isSafeRealDir(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.IsDir() && info.Mode()&os.ModeSymlink == 0
}

func isSafeRealRegularFile(path string) bool {
	info, err := os.Lstat(path)
	if err != nil {
		return false
	}
	return info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0
}
