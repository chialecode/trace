package live

import "trace.invalid/trace/internal/diskspace"

func getFreeDiskBytes(dir string) (uint64, error) {
	return diskspace.Available(dir, "live")
}
