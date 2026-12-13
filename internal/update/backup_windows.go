//go:build windows

package update

import (
	"os"
	"syscall"
)

func isReparseOrSymlink(path string, st os.FileInfo) bool {
	if st != nil && st.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return true
	}
	if st != nil {
		if wad, ok := st.Sys().(*syscall.Win32FileAttributeData); ok && wad != nil {
			if wad.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
				return true
			}
		}
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return false
	}
	attrs, err := syscall.GetFileAttributes(p)
	if err != nil || attrs == syscall.INVALID_FILE_ATTRIBUTES {
		return false
	}
	return attrs&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}
