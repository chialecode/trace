//go:build windows

package library

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// Lstat reports some reparse tags (including deduplication) as regular files.
// Reuse the returned attributes instead of asking Windows twice per file.
func regularMediaFile(info os.FileInfo) bool {
	attrs, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return ok && attrs.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT == 0 && info.Mode().IsRegular()
}

// inspectPathNoFollow inspects p without following symlinks or Windows
// directory junctions. Using GetFileAttributes directly avoids Go's
// filepath.EvalSymlinks O(depth^2) ancestor re-walking and keeps Go's testlog
// from recording hundreds of thousands of redundant temp-dir stat entries.
func inspectPathNoFollow(p string) (exists, isDir, isLink bool, err error) {
	if len(p) >= 248 && filepath.IsAbs(p) && !strings.HasPrefix(p, `\\?\`) {
		info, lErr := os.Lstat(p)
		if lErr != nil {
			if os.IsNotExist(lErr) {
				return false, false, false, nil
			}
			return false, false, false, lErr
		}
		return true, info.IsDir(), isLinkLike(info.Mode()), nil
	}
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return false, false, false, err
	}
	attrs, err := windows.GetFileAttributes(ptr)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_NOT_FOUND) || errors.Is(err, windows.ERROR_PATH_NOT_FOUND) {
			return false, false, false, nil
		}
		return false, false, false, err
	}
	return true, attrs&windows.FILE_ATTRIBUTE_DIRECTORY != 0, attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0, nil
}

// verifyResolvedDirNotLink is a no-op on Windows because every directory
// segment has already been checked directly for FILE_ATTRIBUTE_REPARSE_POINT
// via GetFileAttributes (which rejects symlinks and junctions while permitting
// 8.3 short directory names such as RUNNER~1).
func verifyResolvedDirNotLink(_ string) error {
	return nil
}

// verifyMediaTargetNoLink checks that itemDir is a real non-reparse directory
// and fullPath is a real non-reparse regular file (safeRegisteredPathRead has
// already verified every ancestor and relative segment).
func verifyMediaTargetNoLink(itemDir, fullPath string) error {
	dirExists, dirIsDir, dirIsLink, err := inspectPathNoFollow(itemDir)
	if err != nil {
		return err
	}
	if !dirExists {
		return os.ErrNotExist
	}
	if dirIsLink || !dirIsDir {
		return fmt.Errorf("library: item directory is a symlink")
	}
	fileExists, fileIsDir, fileIsLink, err := inspectPathNoFollow(fullPath)
	if err != nil {
		return err
	}
	if !fileExists {
		return os.ErrNotExist
	}
	if fileIsLink || fileIsDir {
		return fmt.Errorf("library: media target is a symlink or directory")
	}
	return nil
}
