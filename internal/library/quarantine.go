package library

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/storage"
)

// QuarantineDirPrefix prefixes item-internal quarantine directories used by
// offline self-heal and guard flows to preserve unmatched or suspect files
// without deleting user data. Because it starts with storage.TempPrefix
// (".trace-"), storage.IsTempName, RebuildIndex, transfer, and remote upload
// automatically ignore it.
const QuarantineDirPrefix = ".trace-quarantine-"

// IsQuarantineDirName reports whether a directory basename is an item-internal
// TRACE quarantine directory.
func IsQuarantineDirName(name string) bool {
	return strings.HasPrefix(name, QuarantineDirPrefix)
}

// NewQuarantineDirName returns a unique quarantine directory basename formatted
// as ".trace-quarantine-YYYYMMDD-HHMMSS-<8hex>" in UTC.
func NewQuarantineDirName(now time.Time) string {
	if now.IsZero() {
		now = time.Now()
	}
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%s%s-%s", QuarantineDirPrefix, now.UTC().Format("20060102-150405"), hex.EncodeToString(rnd[:]))
}

// CreateQuarantineDir creates a new ".trace-quarantine-<ts>-<8hex>" directory
// directly inside itemDir after validating itemDir against symlinks/junctions
// (INV-08).
func CreateQuarantineDir(itemDir string, now time.Time) (string, error) {
	itemDir = filepath.Clean(strings.TrimSpace(itemDir))
	if itemDir == "" || itemDir == "." {
		return "", fmt.Errorf("library: empty item directory")
	}
	info, err := os.Lstat(itemDir)
	if err != nil {
		return "", err
	}
	if isLinkLike(info.Mode()) || !info.IsDir() {
		return "", fmt.Errorf("library: item directory is not a regular directory")
	}
	if err := RejectDirectoryLinks(itemDir); err != nil {
		return "", err
	}

	for attempt := 0; attempt < 8; attempt++ {
		name := NewQuarantineDirName(now)
		qDir := filepath.Join(itemDir, name)
		if _, err := EnsureWithinRoot(itemDir, qDir); err != nil {
			return "", err
		}
		if err := os.Mkdir(qDir, 0o700); err != nil {
			if os.IsExist(err) {
				continue
			}
			return "", err
		}
		if err := RejectDirectoryLinks(qDir); err != nil {
			_ = os.Remove(qDir)
			return "", err
		}
		return qDir, nil
	}
	return "", fmt.Errorf("library: unable to allocate unique quarantine directory")
}

// QuarantineFile moves regular file srcFull (which must reside inside itemDir)
// into quarantineDir (a ".trace-quarantine-*" child of itemDir) preserving its
// cleaned item-relative path. Trailing ".part" suffixes from temp swap backups
// are stripped, bare "item.json" is renamed to "item.json.bak" so it can never
// be mistaken for an active manifest, and filename collisions receive "-2", "-3"
// suffixes so existing quarantined files are never overwritten or deleted.
func QuarantineFile(itemDir, quarantineDir, srcFull, relPath string) (string, error) {
	itemDir = filepath.Clean(strings.TrimSpace(itemDir))
	quarantineDir = filepath.Clean(strings.TrimSpace(quarantineDir))
	srcFull = filepath.Clean(strings.TrimSpace(srcFull))
	if itemDir == "" || itemDir == "." || quarantineDir == "" || quarantineDir == "." || srcFull == "" || srcFull == "." {
		return "", fmt.Errorf("library: invalid quarantine arguments")
	}
	if !IsQuarantineDirName(filepath.Base(quarantineDir)) {
		return "", fmt.Errorf("library: target directory %q is not a quarantine directory", filepath.Base(quarantineDir))
	}
	if !samePath(filepath.Dir(quarantineDir), itemDir) {
		return "", fmt.Errorf("library: quarantine directory must be a direct child of item directory")
	}
	if _, err := EnsureWithinRoot(itemDir, quarantineDir); err != nil {
		return "", err
	}
	if _, err := EnsureWithinRoot(itemDir, srcFull); err != nil {
		return "", err
	}
	if err := RejectDirectoryLinks(itemDir); err != nil {
		return "", err
	}
	qInfo, err := os.Lstat(quarantineDir)
	if err != nil {
		return "", err
	}
	if isLinkLike(qInfo.Mode()) || !qInfo.IsDir() {
		return "", fmt.Errorf("library: quarantine directory is not a regular directory")
	}
	if err := RejectDirectoryLinks(quarantineDir); err != nil {
		return "", err
	}
	srcInfo, err := os.Lstat(srcFull)
	if err != nil {
		return "", err
	}
	if isLinkLike(srcInfo.Mode()) || !srcInfo.Mode().IsRegular() {
		return "", fmt.Errorf("library: refusing to quarantine non-regular file")
	}
	if err := RejectDirectoryLinks(filepath.Dir(srcFull)); err != nil {
		return "", err
	}

	targetRel := sanitizeQuarantineRelPath(relPath, filepath.Base(srcFull))
	if targetRel == "" {
		return "", fmt.Errorf("library: unsafe quarantine relative path")
	}

	chosenRel, dstFull, err := chooseQuarantineDestination(quarantineDir, targetRel)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return "", err
	}
	if err := RejectDirectoryLinks(filepath.Dir(dstFull)); err != nil {
		return "", err
	}
	if err := os.Rename(srcFull, dstFull); err != nil {
		return "", err
	}
	return chosenRel, nil
}

// RestoreQuarantinedFile moves a regular file from quarantineDir/quarantinedRel
// back to itemDir/targetRel without overwriting an existing live file, then
// removes any empty parent subdirectories inside quarantineDir (and
// quarantineDir itself only when completely empty).
func RestoreQuarantinedFile(itemDir, quarantineDir, quarantinedRel, targetRel string) error {
	itemDir = filepath.Clean(strings.TrimSpace(itemDir))
	quarantineDir = filepath.Clean(strings.TrimSpace(quarantineDir))
	if !IsQuarantineDirName(filepath.Base(quarantineDir)) {
		return fmt.Errorf("library: %q is not a quarantine directory", filepath.Base(quarantineDir))
	}
	if !samePath(filepath.Dir(quarantineDir), itemDir) {
		return fmt.Errorf("library: quarantine directory must be a direct child of item directory")
	}
	if err := RejectDirectoryLinks(itemDir); err != nil {
		return err
	}
	if err := RejectDirectoryLinks(quarantineDir); err != nil {
		return err
	}
	srcFull, err := ResolveItemPath(quarantineDir, quarantinedRel)
	if err != nil {
		return err
	}
	srcInfo, err := os.Lstat(srcFull)
	if err != nil {
		return err
	}
	if isLinkLike(srcInfo.Mode()) || !srcInfo.Mode().IsRegular() {
		return fmt.Errorf("library: quarantined path is not a regular file")
	}
	dstFull, err := ResolveItemPath(itemDir, targetRel)
	if err != nil {
		return err
	}
	if _, statErr := os.Lstat(dstFull); statErr == nil {
		return fmt.Errorf("library: refusing to overwrite existing live file %q during quarantine restore", targetRel)
	} else if !os.IsNotExist(statErr) {
		return statErr
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return err
	}
	if err := RejectDirectoryLinks(filepath.Dir(dstFull)); err != nil {
		return err
	}
	if err := os.Rename(srcFull, dstFull); err != nil {
		return err
	}
	pruneEmptyDirsUpTo(filepath.Dir(srcFull), quarantineDir)
	return nil
}

func sanitizeQuarantineRelPath(relPath, fallbackBase string) string {
	raw := strings.TrimSpace(filepath.ToSlash(relPath))
	if raw == "" {
		raw = strings.TrimSpace(filepath.ToSlash(fallbackBase))
	}
	for strings.HasSuffix(strings.ToLower(raw), storage.TempSuffix) {
		raw = raw[:len(raw)-len(storage.TempSuffix)]
	}
	raw = strings.TrimLeft(raw, "/")
	if raw == "" || strings.ContainsAny(raw, "\\:\x00") {
		raw = strings.TrimSpace(filepath.Base(fallbackBase))
		for strings.HasSuffix(strings.ToLower(raw), storage.TempSuffix) {
			raw = raw[:len(raw)-len(storage.TempSuffix)]
		}
	}
	clean := cleanManifestRel(raw)
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") || strings.ContainsAny(clean, "\\:\x00") {
		return ""
	}
	segs := strings.Split(clean, "/")
	for _, seg := range segs {
		if seg == "" || seg == "." || seg == ".." {
			return ""
		}
	}
	if strings.EqualFold(clean, "item.json") {
		return "item.json.bak"
	}
	if strings.EqualFold(segs[len(segs)-1], "item.json") {
		segs[len(segs)-1] = "item.json.bak"
		return strings.Join(segs, "/")
	}
	return clean
}

func chooseQuarantineDestination(quarantineDir, rel string) (string, string, error) {
	dirPart := path.Dir(rel)
	base := path.Base(rel)
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		stem = base
		ext = ""
	}
	for idx := 1; idx <= 1000; idx++ {
		candBase := base
		if idx > 1 {
			candBase = fmt.Sprintf("%s-%d%s", stem, idx, ext)
		}
		candRel := candBase
		if dirPart != "" && dirPart != "." {
			candRel = dirPart + "/" + candBase
		}
		full, err := ResolveItemPath(quarantineDir, candRel)
		if err != nil {
			return "", "", err
		}
		if _, statErr := os.Lstat(full); os.IsNotExist(statErr) {
			return candRel, full, nil
		} else if statErr != nil {
			return "", "", statErr
		}
	}
	return "", "", fmt.Errorf("library: too many quarantine filename collisions for %q", rel)
}

func pruneEmptyDirsUpTo(startDir, stopDir string) {
	cur := filepath.Clean(startDir)
	stop := filepath.Clean(stopDir)
	for {
		if _, err := EnsureWithinRoot(stop, cur); err != nil {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		if samePath(cur, stop) {
			return
		}
		parent := filepath.Dir(cur)
		if samePath(parent, cur) {
			return
		}
		cur = parent
	}
}
