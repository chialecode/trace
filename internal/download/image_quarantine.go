package download

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// placeholderQuarantineDirPrefix matches TRACE's shared per-item quarantine
// directory convention (".trace-quarantine-YYYYMMDD-HHMMSS-<8hex>"). Because it
// starts with storage.TempPrefix (".trace-"), storage.IsTempName, exports,
// imports, and rclone uploads automatically skip it.
const placeholderQuarantineDirPrefix = ".trace-quarantine-"

// testQuarantineHook is an optional unit-test hook invoked during quarantine
// lifecycle transitions ("before_move", "after_move", "before_restore",
// "before_commit_delete"). Always nil in production.
var testQuarantineHook func(event, origPath, quarantinePath string) error

type suspectedLocalImage struct {
	rel         string
	full        string
	prevMeta    library.MediaFile
	hasPrevMeta bool
}

type quarantinedImageSlot struct {
	itemDir        string
	quarantineDir  string
	origRel        string
	origFull       string
	quarantineFull string
	prevMeta       library.MediaFile
	hasPrevMeta    bool
}

func newPlaceholderQuarantineDirName() string {
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	return fmt.Sprintf("%s%s-%s", placeholderQuarantineDirPrefix, time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(rnd[:]))
}

// quarantineSuspectedPlaceholderFile moves an existing local suspected
// placeholder image into an item-internal ".trace-quarantine-YYYYMMDD-HHMMSS-<8hex>/"
// directory (preserving its item-relative path) instead of deleting it before a
// replacement has been downloaded and verified.
func quarantineSuspectedPlaceholderFile(itemDir string, sus *suspectedLocalImage) (*quarantinedImageSlot, error) {
	if sus == nil {
		return nil, nil
	}
	cleanItemDir := filepath.Clean(strings.TrimSpace(itemDir))
	cleanRel := filepath.ToSlash(strings.TrimSpace(sus.rel))
	if cleanItemDir == "" || cleanItemDir == "." || cleanRel == "" {
		return nil, fmt.Errorf("download: invalid quarantine source path")
	}
	origFull, err := library.ResolveItemPath(cleanItemDir, cleanRel)
	if err != nil {
		return nil, err
	}
	info, err := os.Lstat(origFull)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, fmt.Errorf("download: refusing to quarantine non-regular file %q", cleanRel)
	}

	var quarantineDir string
	for attempt := 0; attempt < 8; attempt++ {
		cand := filepath.Join(cleanItemDir, newPlaceholderQuarantineDirName())
		if _, stErr := os.Lstat(cand); os.IsNotExist(stErr) {
			quarantineDir = cand
			break
		}
	}
	if quarantineDir == "" {
		return nil, fmt.Errorf("download: unable to allocate unique quarantine directory")
	}
	if _, err := library.EnsureWithinRoot(cleanItemDir, quarantineDir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(quarantineDir, 0o700); err != nil {
		return nil, err
	}
	if err := library.RejectDirectoryLinks(quarantineDir); err != nil {
		removeEmptyQuarantineDirsUpTo(quarantineDir, quarantineDir)
		return nil, err
	}

	dstRel := cleanQuarantineRelPath(cleanRel)
	quarantineFull, err := allocateUniqueQuarantinePath(quarantineDir, dstRel)
	if err != nil {
		removeEmptyQuarantineDirsUpTo(quarantineDir, quarantineDir)
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(quarantineFull), 0o700); err != nil {
		removeEmptyQuarantineDirsUpTo(quarantineDir, quarantineDir)
		return nil, err
	}
	if err := library.RejectDirectoryLinks(filepath.Dir(quarantineFull)); err != nil {
		removeEmptyQuarantineDirsUpTo(filepath.Dir(quarantineFull), quarantineDir)
		return nil, err
	}
	if hook := testQuarantineHook; hook != nil {
		if hErr := hook("before_move", origFull, quarantineFull); hErr != nil {
			removeEmptyQuarantineDirsUpTo(filepath.Dir(quarantineFull), quarantineDir)
			return nil, hErr
		}
	}
	if err := os.Rename(origFull, quarantineFull); err != nil {
		removeEmptyQuarantineDirsUpTo(filepath.Dir(quarantineFull), quarantineDir)
		return nil, err
	}
	if hook := testQuarantineHook; hook != nil {
		_ = hook("after_move", origFull, quarantineFull)
	}
	return &quarantinedImageSlot{
		itemDir:        cleanItemDir,
		quarantineDir:  quarantineDir,
		origRel:        cleanRel,
		origFull:       origFull,
		quarantineFull: quarantineFull,
		prevMeta:       sus.prevMeta,
		hasPrevMeta:    sus.hasPrevMeta,
	}, nil
}

// CommitReplaced deletes ONLY the quarantined copy of the replaced placeholder
// file and cleans up now-empty parent directories inside the quarantine dir.
// Callers MUST invoke this ONLY AFTER the replacement file for the same slot
// has been downloaded, verified valid, and moved to its final path.
func (q *quarantinedImageSlot) CommitReplaced() {
	if q == nil || q.quarantineFull == "" || q.quarantineDir == "" || q.itemDir == "" {
		return
	}
	if !strings.HasPrefix(filepath.Base(filepath.Clean(q.quarantineDir)), placeholderQuarantineDirPrefix) {
		return
	}
	if _, err := library.EnsureWithinRoot(q.itemDir, q.quarantineDir); err != nil {
		return
	}
	if _, err := library.EnsureWithinRoot(q.quarantineDir, q.quarantineFull); err != nil {
		return
	}
	info, err := os.Lstat(q.quarantineFull)
	if err != nil || !info.Mode().IsRegular() || info.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return
	}
	if hook := testQuarantineHook; hook != nil {
		if hErr := hook("before_commit_delete", q.origFull, q.quarantineFull); hErr != nil {
			return
		}
	}
	if err := os.Remove(q.quarantineFull); err == nil {
		removeEmptyQuarantineDirsUpTo(filepath.Dir(q.quarantineFull), q.quarantineDir)
	}
}

// Restore moves the quarantined original file back to its original path when
// refetch fails, preserving both the file on disk and its manifest metadata.
// If restoring the rename fails for any reason, the quarantined file is NEVER
// deleted and remains safely inside ".trace-quarantine-*/".
func (q *quarantinedImageSlot) Restore() (*library.MediaFile, bool) {
	if q == nil || q.quarantineFull == "" || q.origFull == "" || q.quarantineDir == "" || q.itemDir == "" {
		return nil, false
	}
	if !strings.HasPrefix(filepath.Base(filepath.Clean(q.quarantineDir)), placeholderQuarantineDirPrefix) {
		return nil, false
	}
	if _, err := library.EnsureWithinRoot(q.itemDir, q.quarantineDir); err != nil {
		return nil, false
	}
	if _, err := library.EnsureWithinRoot(q.quarantineDir, q.quarantineFull); err != nil {
		return nil, false
	}
	if _, err := library.EnsureWithinRoot(q.itemDir, q.origFull); err != nil {
		return nil, false
	}
	qInfo, err := os.Lstat(q.quarantineFull)
	if err != nil || !qInfo.Mode().IsRegular() || qInfo.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return nil, false
	}
	if _, statErr := os.Lstat(q.origFull); statErr == nil {
		// Original destination is already occupied; never delete the quarantined copy.
		return nil, false
	}
	if err := os.MkdirAll(filepath.Dir(q.origFull), 0o700); err != nil {
		return nil, false
	}
	if err := library.RejectDirectoryLinks(filepath.Dir(q.origFull)); err != nil {
		return nil, false
	}
	if hook := testQuarantineHook; hook != nil {
		if hErr := hook("before_restore", q.origFull, q.quarantineFull); hErr != nil {
			return nil, false
		}
	}
	if err := os.Rename(q.quarantineFull, q.origFull); err != nil {
		return nil, false
	}
	removeEmptyQuarantineDirsUpTo(filepath.Dir(q.quarantineFull), q.quarantineDir)

	out := q.prevMeta
	if !q.hasPrevMeta {
		out = library.MediaFile{Path: q.origRel}
	}
	if out.Path == "" {
		out.Path = q.origRel
	}
	if sha, sz, hErr := hashFileSHA256(q.origFull); hErr == nil {
		out.Bytes = sz
		out.SHA256 = sha
	}
	if dw, dh, dOK := DecodeImageDimensions(q.origFull); dOK {
		out.Width = dw
		out.Height = dh
	}
	return &out, true
}

func cleanQuarantineRelPath(rel string) string {
	clean := strings.TrimLeft(path.Clean("/"+filepath.ToSlash(strings.TrimSpace(rel))), "/")
	if strings.EqualFold(clean, library.DefaultManifestFileName) || strings.EqualFold(clean, library.WatchLaterManifestName) {
		return clean + ".bak"
	}
	return clean
}

func allocateUniqueQuarantinePath(quarantineDir, rel string) (string, error) {
	baseFull, err := library.ResolveItemPath(quarantineDir, rel)
	if err != nil {
		return "", err
	}
	if _, stErr := os.Lstat(baseFull); os.IsNotExist(stErr) {
		return baseFull, nil
	}
	ext := path.Ext(rel)
	stem := strings.TrimSuffix(rel, ext)
	for i := 2; i < 1000; i++ {
		candRel := fmt.Sprintf("%s-%d%s", stem, i, ext)
		candFull, rErr := library.ResolveItemPath(quarantineDir, candRel)
		if rErr != nil {
			return "", rErr
		}
		if _, stErr := os.Lstat(candFull); os.IsNotExist(stErr) {
			return candFull, nil
		}
	}
	return "", fmt.Errorf("download: too many quarantine filename collisions for %q", rel)
}

func removeEmptyQuarantineDirsUpTo(startDir, stopDir string) {
	cur := filepath.Clean(startDir)
	stop := filepath.Clean(stopDir)
	if !strings.HasPrefix(filepath.Base(stop), placeholderQuarantineDirPrefix) {
		return
	}
	for {
		if _, err := library.EnsureWithinRoot(stop, cur); err != nil {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		if strings.EqualFold(cur, stop) {
			return
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return
		}
		cur = parent
	}
}

func effectiveImageSiteID(t *Task, previous library.ItemMetadata) site.ID {
	if t != nil {
		if s := strings.ToLower(strings.TrimSpace(t.Site)); s != "" {
			return site.ID(s)
		}
	}
	if s := strings.ToLower(strings.TrimSpace(previous.Site)); s != "" {
		return site.ID(s)
	}
	return ""
}

func notePageGIFForPath(meta library.ItemMetadata, relPath string) bool {
	want := taskFileIdentity(relPath)
	if want == "" {
		return false
	}
	for _, pg := range meta.NotePages {
		if pg.Image != "" && taskFileIdentity(pg.Image) == want {
			return pg.GIF || strings.EqualFold(strings.TrimSpace(pg.Kind), "gif")
		}
	}
	return false
}
