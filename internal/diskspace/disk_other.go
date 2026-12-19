//go:build !windows && !linux

package diskspace

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func Available(dir, caller string) (uint64, error) {
	target := NearestExistingDir(dir)
	var stat unix.Statfs_t
	if err := unix.Statfs(target, &stat); err != nil {
		return 0, err
	}
	if stat.Bsize <= 0 {
		return 0, fmt.Errorf("%s: invalid statfs block size for %s", caller, target)
	}
	return uint64(stat.Bavail) * uint64(stat.Bsize), nil
}

func IsFull(error) bool {
	return false
}
