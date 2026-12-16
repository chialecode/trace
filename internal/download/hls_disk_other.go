//go:build !windows && !linux

package download

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func getFreeDiskBytesForHLS(dir string) (uint64, error) {
	target := nearestExistingDirForDisk(dir)
	var stat unix.Statfs_t
	if err := unix.Statfs(target, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize <= 0 {
		return 0, fmt.Errorf("download: invalid statfs block size for %s", target)
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}
