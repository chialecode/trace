//go:build !windows

package library

import (
	"fmt"
	"os"
	"path/filepath"
)

func regularMediaFile(info os.FileInfo) bool {
	return info.Mode().IsRegular()
}

func inspectPathNoFollow(p string) (exists, isDir, isLink bool, err error) {
	info, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return false, false, false, nil
		}
		return false, false, false, err
	}
	return true, info.IsDir(), isLinkLike(info.Mode()), nil
}

func verifyResolvedDirNotLink(dir string) error {
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil || !samePath(resolved, longPathName(dir)) {
		return fmt.Errorf("library: 保存位置含目录联接")
	}
	return nil
}

func verifyMediaTargetNoLink(itemDir, fullPath string) error {
	dirInfo, err := os.Lstat(itemDir)
	if err != nil {
		return err
	}
	if isLinkLike(dirInfo.Mode()) {
		return fmt.Errorf("library: item directory is a symlink")
	}
	fileInfo, err := os.Lstat(fullPath)
	if err != nil {
		return err
	}
	if isLinkLike(fileInfo.Mode()) || fileInfo.IsDir() {
		return fmt.Errorf("library: media target is a symlink or directory")
	}
	evalRoot, err1 := filepath.EvalSymlinks(itemDir)
	evalTarget, err2 := filepath.EvalSymlinks(fullPath)
	if err1 != nil || err2 != nil {
		return fmt.Errorf("library: symlink evaluation failed")
	}
	if _, err := EnsureWithinRoot(evalRoot, evalTarget); err != nil {
		return fmt.Errorf("library: symlink target escapes item directory")
	}
	return nil
}
