package update

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"trace.invalid/trace/internal/storage"
)

const (
	backupRootDirName  = "backups"
	backupDirPrefix    = "pre-update-"
	backupManifestFile = "backup-manifest.json"
	maxRetainedBackups = 3
)

var (
	// ErrBackupFailed marks a failed pre-update data snapshot that blocks an
	// in-app update from installing.
	ErrBackupFailed = errors.New("pre-update backup failed")
	// ErrBackupSymlinkEscape marks a rejected symlink or NTFS junction/reparse
	// point along the data or backup path chain.
	ErrBackupSymlinkEscape = errors.New("symlink or reparse point rejected")
)

// BackupFileEntry records one file captured in a pre-update snapshot.
type BackupFileEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// BackupManifest is written atomically as backup-manifest.json inside each
// pre-update snapshot directory.
type BackupManifest struct {
	CreatedAt     string            `json:"createdAt"`
	TargetVersion string            `json:"targetVersion"`
	BackupDir     string            `json:"backupDir"`
	Excluded      []string          `json:"excluded"`
	Files         []BackupFileEntry `json:"files"`
}

var excludedBackupDirs = map[string]bool{
	"backups":     true,
	"cache":       true,
	"credentials": true,
	"logs":        true,
	"mygo":        true,
	"secrets":     true,
	"upload":      true,
}

func isExcludedBackupFile(relSlash string) bool {
	lower := strings.ToLower(relSlash)
	base := strings.ToLower(filepath.Base(lower))
	if base == "app.lock" || base == "runtime-window.json" || base == ".env" || strings.HasPrefix(base, ".env.") {
		return true
	}
	for _, seg := range strings.Split(lower, "/") {
		if excludedBackupDirs[seg] {
			return true
		}
	}
	for _, suffix := range []string{".key", ".pem", ".dpapi", ".lock", "-shm", "-wal", "-journal"} {
		if strings.HasSuffix(base, suffix) {
			return true
		}
	}
	for _, token := range []string{"cookie", "credential", "secret", "token"} {
		if strings.Contains(base, token) {
			return true
		}
	}
	return false
}

// ensurePathChainNoLink checks every existing component from absRoot downward
// through relParts (and absRoot itself) for symlinks or Windows reparse points
// BEFORE any directory creation or file write occurs.
func ensurePathChainNoLink(absRoot string, relParts ...string) error {
	cur := absRoot
	if st, err := os.Lstat(cur); err == nil {
		if isReparseOrSymlink(cur, st) {
			return fmt.Errorf("%w: %s", ErrBackupSymlinkEscape, cur)
		}
		if !st.IsDir() {
			return fmt.Errorf("backup root %s is not a directory", cur)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	for _, part := range relParts {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `/\`) {
			return fmt.Errorf("invalid backup path segment %q", part)
		}
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if isReparseOrSymlink(cur, st) {
			return fmt.Errorf("%w: %s", ErrBackupSymlinkEscape, cur)
		}
	}
	return nil
}

func sanitizeVersionTag(v string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(v) {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

// CreatePreUpdateBackup creates an atomic file-level snapshot of non-secret
// state/config/database files inside dataDir before an update is applied.
//
// Security invariants:
//   - Rejects symlinks and Windows NTFS junctions/reparse points BEFORE any
//     os.MkdirAll or file write, and rejects any symlink/reparse point found
//     under dataDir (even dangling symlinks).
//   - Explicitly excludes credentials/, secrets/, cookies, keys, .env*, logs/,
//     mygo/, cache/, and backups/.
//   - Stages into a temporary directory, writes a SHA-256 backup-manifest.json,
//     and atomically renames the snapshot into place. Any failure cleans up
//     the staging directory and returns ErrBackupFailed to block the update.
func CreatePreUpdateBackup(dataDir, targetVersion string, now time.Time) (BackupManifest, error) {
	if strings.TrimSpace(dataDir) == "" {
		return BackupManifest{}, fmt.Errorf("%w: empty data directory", ErrBackupFailed)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	absData, err := filepath.Abs(dataDir)
	if err != nil {
		return BackupManifest{}, fmt.Errorf("%w: resolve data dir: %w", ErrBackupFailed, err)
	}
	dataSt, err := os.Lstat(absData)
	if err != nil {
		return BackupManifest{}, fmt.Errorf("%w: stat data dir: %w", ErrBackupFailed, err)
	}
	if isReparseOrSymlink(absData, dataSt) {
		return BackupManifest{}, fmt.Errorf("%w: %w: %s", ErrBackupFailed, ErrBackupSymlinkEscape, absData)
	}
	if !dataSt.IsDir() {
		return BackupManifest{}, fmt.Errorf("%w: %s is not a directory", ErrBackupFailed, absData)
	}

	// Check backup parent path chain BEFORE mkdir/writes.
	if err := ensurePathChainNoLink(absData, backupRootDirName); err != nil {
		return BackupManifest{}, fmt.Errorf("%w: %w", ErrBackupFailed, err)
	}

	// Collect files to back up and check for symlink/reparse escape across dataDir
	// before creating any directories or writing bytes.
	var toCopy []string
	var excluded []string
	var walkData func(dir, relPrefix string) error
	walkData = func(dir, relPrefix string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, ent := range entries {
			name := ent.Name()
			full := filepath.Join(dir, name)
			rel := name
			if relPrefix != "" {
				rel = relPrefix + "/" + name
			}
			st, lerr := os.Lstat(full)
			if lerr != nil {
				return lerr
			}
			// Always reject symlinks/junctions anywhere in dataDir (including dangling).
			if isReparseOrSymlink(full, st) {
				return fmt.Errorf("%w: %s", ErrBackupSymlinkEscape, rel)
			}
			if st.IsDir() {
				if excludedBackupDirs[strings.ToLower(name)] {
					excluded = append(excluded, rel+"/")
					continue
				}
				if err := walkData(full, rel); err != nil {
					return err
				}
				continue
			}
			if !st.Mode().IsRegular() {
				continue
			}
			if isExcludedBackupFile(rel) {
				excluded = append(excluded, rel)
				continue
			}
			toCopy = append(toCopy, rel)
		}
		return nil
	}
	if err := walkData(absData, ""); err != nil {
		return BackupManifest{}, fmt.Errorf("%w: %w", ErrBackupFailed, err)
	}

	backupsDir := filepath.Join(absData, backupRootDirName)
	if err := os.MkdirAll(backupsDir, 0o700); err != nil {
		return BackupManifest{}, fmt.Errorf("%w: create backups dir: %w", ErrBackupFailed, err)
	}
	if err := ensurePathChainNoLink(absData, backupRootDirName); err != nil {
		return BackupManifest{}, fmt.Errorf("%w: %w", ErrBackupFailed, err)
	}

	ts := now.UTC().Format("20060102T150405Z")
	finalName := fmt.Sprintf("%s%s-%s", backupDirPrefix, ts, sanitizeVersionTag(targetVersion))
	finalDir := filepath.Join(backupsDir, finalName)
	for suffix := 1; suffix <= 100; suffix++ {
		if _, err := os.Lstat(finalDir); os.IsNotExist(err) {
			break
		}
		finalDir = filepath.Join(backupsDir, fmt.Sprintf("%s-%d", finalName, suffix))
	}

	stagingDir, err := os.MkdirTemp(backupsDir, ".tmp-"+ts+"-")
	if err != nil {
		return BackupManifest{}, fmt.Errorf("%w: create staging dir: %w", ErrBackupFailed, err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(stagingDir)
		}
	}()

	sort.Strings(toCopy)
	sort.Strings(excluded)
	entries := make([]BackupFileEntry, 0, len(toCopy))
	for _, rel := range toCopy {
		srcPath := filepath.Join(absData, filepath.FromSlash(rel))
		dstPath := filepath.Join(stagingDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
			return BackupManifest{}, fmt.Errorf("%w: mkdir for %s: %w", ErrBackupFailed, rel, err)
		}
		size, sum, err := snapshotBackupFile(srcPath, dstPath)
		if err != nil {
			return BackupManifest{}, fmt.Errorf("%w: copy %s: %w", ErrBackupFailed, rel, err)
		}
		entries = append(entries, BackupFileEntry{Path: rel, Size: size, SHA256: sum})
	}

	manifest := BackupManifest{
		CreatedAt:     now.UTC().Format(time.RFC3339),
		TargetVersion: strings.TrimSpace(targetVersion),
		BackupDir:     filepath.Base(finalDir),
		Excluded:      excluded,
		Files:         entries,
	}
	rawManifest, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return BackupManifest{}, fmt.Errorf("%w: marshal manifest: %w", ErrBackupFailed, err)
	}
	if err := os.WriteFile(filepath.Join(stagingDir, backupManifestFile), append(rawManifest, '\n'), 0o600); err != nil {
		return BackupManifest{}, fmt.Errorf("%w: write manifest: %w", ErrBackupFailed, err)
	}

	if err := os.Rename(stagingDir, finalDir); err != nil {
		return BackupManifest{}, fmt.Errorf("%w: finalize backup: %w", ErrBackupFailed, err)
	}
	cleanup = false
	pruneOldBackups(backupsDir, maxRetainedBackups)
	return manifest, nil
}

func snapshotBackupFile(src, dst string) (int64, string, error) {
	isSQLite, err := storage.IsSQLiteFile(src)
	if err != nil {
		return 0, "", err
	}
	if isSQLite {
		if err := storage.SnapshotSQLiteFile(src, dst); err != nil {
			return 0, "", err
		}
		return fileSizeAndSHA256(dst)
	}
	return copyFileHashed(src, dst)
}

func fileSizeAndSHA256(path string) (int64, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, "", err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func copyFileHashed(src, dst string) (int64, string, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil {
		_ = out.Close()
		return 0, "", err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		return 0, "", err
	}
	if err := out.Close(); err != nil {
		return 0, "", err
	}
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func pruneOldBackups(backupsDir string, keep int) {
	if keep < 1 {
		return
	}
	entries, err := os.ReadDir(backupsDir)
	if err != nil {
		return
	}
	var dirs []string
	for _, ent := range entries {
		if ent.IsDir() && strings.HasPrefix(ent.Name(), backupDirPrefix) {
			dirs = append(dirs, ent.Name())
		}
	}
	sort.Strings(dirs)
	for len(dirs) > keep {
		oldest := dirs[0]
		dirs = dirs[1:]
		full := filepath.Join(backupsDir, oldest)
		if st, err := os.Lstat(full); err == nil && !isReparseOrSymlink(full, st) {
			_ = os.RemoveAll(full)
		}
	}
}
