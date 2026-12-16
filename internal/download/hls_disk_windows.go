//go:build windows

package download

import "golang.org/x/sys/windows"

func getFreeDiskBytesForHLS(dir string) (uint64, error) {
	target := nearestExistingDirForDisk(dir)
	ptr, err := windows.UTF16PtrFromString(target)
	if err != nil {
		return 0, err
	}
	var freeBytesAvailable, totalBytes, totalFreeBytes uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeBytesAvailable, &totalBytes, &totalFreeBytes); err != nil {
		return 0, err
	}
	return freeBytesAvailable, nil
}
