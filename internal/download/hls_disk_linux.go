//go:build linux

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
	var blockSize uint64
	if stat.Frsize > 0 {
		blockSize = uint64(stat.Frsize)
	} else if stat.Bsize > 0 {
		blockSize = uint64(stat.Bsize)
	} else {
		return 0, fmt.Errorf("download: invalid statfs block size for %s", target)
	}
	return uint64(stat.Bavail) * blockSize, nil
}
