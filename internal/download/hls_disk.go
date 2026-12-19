package download

import "trace.invalid/trace/internal/diskspace"

func getFreeDiskBytesForHLS(dir string) (uint64, error) {
	return diskspace.Available(dir, "download")
}
