//go:build windows

package library

import "golang.org/x/sys/windows"

// longPathName expands the 8.3 short names in an existing path, such as
// RUNNER~1 in C:\Users\RUNNER~1\AppData\Local\Temp, as filepath.EvalSymlinks
// does; unlike it, it does not follow links or junctions. It returns the
// path unchanged when it cannot be expanded.
func longPathName(p string) string {
	in, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return p
	}
	var stackBuf [windows.MAX_PATH]uint16
	n, err := windows.GetLongPathName(in, &stackBuf[0], uint32(len(stackBuf)))
	if err != nil || n == 0 {
		return p
	}
	if int(n) < len(stackBuf) {
		return windows.UTF16ToString(stackBuf[:n])
	}
	size := int(n)
	if size > windows.MAX_LONG_PATH {
		return p
	}
	buf := make([]uint16, size)
	n, err = windows.GetLongPathName(in, &buf[0], uint32(len(buf)))
	if err != nil || n == 0 || int(n) >= len(buf) {
		return p
	}
	return windows.UTF16ToString(buf[:n])
}
