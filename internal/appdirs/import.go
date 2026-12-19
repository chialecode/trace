package appdirs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// LegacyStartupPending is removed once startup registration has transferred.
const LegacyStartupPending = ".legacy-startup-pending"

// normalizeBrandDir changes just the stored spelling of an existing default
// directory. Stat on Windows can echo the caller's spelling, so read the
// parent entry. Never merge separate roots on a case-sensitive volume.
func normalizeBrandDir(path string, media bool) error {
	if filepath.Base(path) != BrandDir {
		return nil
	}
	parent := filepath.Dir(path)
	entries, err := os.ReadDir(parent)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var previous string
	for _, entry := range entries {
		if !strings.EqualFold(entry.Name(), BrandDir) {
			continue
		}
		if entry.Name() == BrandDir {
			return nil
		}
		if previous != "" {
			return fmt.Errorf("ambiguous TRACE directories in %s", parent)
		}
		previous = entry.Name()
	}
	if previous == "" {
		return nil
	}
	old := filepath.Join(parent, previous)
	info, err := os.Lstat(old)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid TRACE directory %s", old)
	}
	target, err := os.Lstat(path)
	if media && errors.Is(err, fs.ErrNotExist) {
		// Absolute paths in profiles and item manifests must keep resolving
		// on case-sensitive volumes. Create a separate default for new media.
		return nil
	}
	if err == nil && !os.SameFile(info, target) {
		return fmt.Errorf("occupied TRACE directory %s", path)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return os.Rename(old, path)
}

// LegacyDataPending only considers the two default per-user installation
// directories. An existing TRACE profile always wins, even on a retry.
func LegacyDataPending(local string) (bool, error) {
	if !filepath.IsAbs(local) {
		return false, errors.New("missing absolute LOCALAPPDATA directory")
	}
	for _, existing := range []string{BrandDir, Slug} {
		if _, err := os.Lstat(filepath.Join(local, existing)); !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	src := filepath.Join(local, "trace-dev")
	info, err := os.Lstat(src)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !info.IsDir() {
		return false, errors.New("invalid legacy profile directory")
	}
	return true, nil
}

// ImportLegacyData takes a cold copy under the same exclusive lock as the old
// app. Keep the old profile and absolute media roots intact. Publishing the
// directory in one rename keeps a partial copy out of the startup path.
func ImportLegacyData(local string) error {
	if pending, err := LegacyDataPending(local); err != nil || !pending {
		return err
	}
	src := filepath.Join(local, "trace-dev")
	lock, err := LockDataDir(src)
	if err != nil {
		return fmt.Errorf("请先退出 TRACE Dev 再导入数据：%w", err)
	}
	defer lock.Release()
	staging, err := os.MkdirTemp(local, ".trace-import-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(staging)
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		switch name {
		case "companion.json":
			// Old Android package registrations cannot update a different package.
			// They stay in the source profile and don't consume new pairing slots.
			return nil
		case "mobile-updates":
			if entry.IsDir() {
				return fs.SkipDir
			}
		case ".", "app.lock", RuntimeWindowFile, LegacyStartupPending:
			return nil
		}
		dst := filepath.Join(staging, name)
		if entry.IsDir() {
			return os.Mkdir(dst, 0700)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("unsupported legacy data entry: %s", name)
		}
		in, err := root.Open(name)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		return errors.Join(err, out.Close())
	})
	if err != nil {
		return fmt.Errorf("导入 TRACE Dev 数据失败：%w", err)
	}
	if err := os.WriteFile(filepath.Join(staging, LegacyStartupPending), nil, 0600); err != nil {
		return err
	}
	return os.Rename(staging, filepath.Join(local, BrandDir))
}
