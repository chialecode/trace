package download

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

// RecoverInterruptedItemSwap delegates to library.RecoverInterruptedItemSwap so
// callers in either package can recover interrupted ".trace-prev-*" swaps.
func RecoverInterruptedItemSwap(itemDir string, meta library.ItemMetadata) error {
	return library.RecoverInterruptedItemSwap(itemDir, meta)
}

// testSwapHook is an optional unit-test fault-injection hook invoked at critical
// rename/commit steps ("backup_v1", "place_v2", "save_manifest") during staged swaps.
var testSwapHook func(step, src, dst string) error

func newSwapToken() string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%d-%s", os.Getpid(), hex.EncodeToString(b[:]))
}

func stagedRelPath(rel string) string {
	return filepath.ToSlash(strings.TrimSpace(rel)) + storage.TempSuffix
}

func isSwapStageDir(dir string) bool {
	base := filepath.Base(filepath.Clean(dir))
	if strings.HasPrefix(base, library.SwapStageDirPrefix) || strings.HasPrefix(base, library.ConflictStageDirPrefix) {
		return true
	}
	// Staged linked videos live under "<itemDir>/.trace-conflict-stage-<id>-<fp>/linked/<bvid>".
	clean := filepath.ToSlash(filepath.Clean(dir))
	return strings.Contains(clean, "/"+library.ConflictStageDirPrefix)
}

func stagedFullPath(stageDir, rel string) (string, error) {
	return library.ResolveItemPath(stageDir, stagedRelPath(rel))
}

func stagedMetaHasPrimaryMedia(meta library.ItemMetadata, stageDir string) bool {
	for _, mf := range meta.Media {
		switch mf.Role {
		case "video", "image", "motion", "audio":
			if p, err := stagedFullPath(stageDir, mf.Path); err == nil {
				if info, sErr := os.Stat(p); sErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
					return true
				}
			}
		}
	}
	return false
}

func copyVerifiedFileToStage(srcItemDir, rel, wantSHA, stageDir string) (int64, string, error) {
	return copyVerifiedFileToStageFromDstRel(srcItemDir, rel, wantSHA, stageDir, rel)
}

func copyVerifiedFileToStageFromDstRel(srcItemDir, srcRel, wantSHA, stageDir, dstRel string) (int64, string, error) {
	srcFull, err := library.ResolveItemPath(srcItemDir, srcRel)
	if err != nil {
		return 0, "", err
	}
	dstFull, err := stagedFullPath(stageDir, dstRel)
	if err != nil {
		return 0, "", err
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return 0, "", err
	}
	in, err := os.Open(srcFull)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()

	tmp := storage.TempSiblingPath(dstFull)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, "", err
	}
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(tmp)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil {
		cleanup()
		return 0, "", err
	}
	if n <= 0 {
		cleanup()
		return 0, "", fmt.Errorf("download: 本地缓存文件为空 (%s)", srcRel)
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return 0, "", err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(tmp)
		return 0, "", fmt.Errorf("download: 本地缓存文件校验不匹配 (%s)", srcRel)
	}
	if err := os.Rename(tmp, dstFull); err != nil {
		_ = os.Remove(tmp)
		return 0, "", err
	}
	return n, gotSHA, nil
}

func writeBytesToStage(stageDir, rel string, data []byte) (int64, string, error) {
	dstFull, err := stagedFullPath(stageDir, rel)
	if err != nil {
		return 0, "", err
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return 0, "", err
	}
	if err := storage.WriteFileAtomic(dstFull, data, 0o600); err != nil {
		return 0, "", err
	}
	sum := sha256.Sum256(data)
	return int64(len(data)), hex.EncodeToString(sum[:]), nil
}

func moveLiveStageOutputToSwapStage(srcPath, stageDir, rel string) error {
	dstFull, err := stagedFullPath(stageDir, rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return err
	}
	return os.Rename(srcPath, dstFull)
}

func cloneStageSubtask(parent *Task, stageDir string) Task {
	var sub Task
	if parent != nil {
		sub = *parent
		sub.TaskID = ""
		sub.Files = nil
		sub.ProgressOwner = parent
		sub.Attempts = parent.Attempts
	}
	sub.ItemDir = stageDir
	return sub
}

// commitStagedItemSwap verifies 100% of v2Meta's registered files inside stageDir
// ("<stageDir>/<rel>.part"), optionally archives V1 via ArchiveItemSnapshot when
// mode == ConflictResolveKeepBoth, moves replaced V1 files to ".trace-prev-<token>/",
// renames staged V2 files into itemDir, applies the unified automatic-mode fallback
// (preserving any un-replaced V1 file via restore+registration or quarantine, and
// quarantining locally-modified files before replacement), commits SaveItem(itemDir, v2Meta),
// and cleans up ".trace-prev-*". On ANY failure (including a Windows file sharing
// violation), it immediately rolls back V1 from ".trace-prev-*".
func (m *Manager) commitStagedItemSwap(
	itemDir string,
	v1Meta library.ItemMetadata,
	existsV1 bool,
	v2Meta library.ItemMetadata,
	stageDir string,
	mode string,
	forceOverwrite bool,
	relocatedV1Rels ...map[string]bool,
) (library.ItemMetadata, error) {
	itemDir = filepath.Clean(itemDir)
	stageDir = filepath.Clean(stageDir)
	normMode := normalizeConflictResolution(mode)
	autoPreserve := existsV1 && normMode == "" && !forceOverwrite
	untrackStage := m.trackActiveStageDir(stageDir)
	defer func() {
		untrackStage()
		_ = library.RemoveTempSubdirSafe(itemDir, stageDir)
	}()

	if err := library.RejectDirectoryLinks(itemDir); err != nil {
		return library.ItemMetadata{}, err
	}
	if err := library.RejectDirectoryLinks(stageDir); err != nil {
		return library.ItemMetadata{}, err
	}

	if existsV1 && localHasValidMedia(v1Meta) && !stagedMetaHasPrimaryMedia(v2Meta, stageDir) {
		return library.ItemMetadata{}, wrapRemoteDegradedMsg("源站未返回可用媒体文件，已保留本地原文件")
	}

	v2Files := library.RegisteredFiles(v2Meta)
	hasOrigSnap := false
	for _, mf := range v2Files {
		if strings.EqualFold(mf.Path, "orig.json") {
			hasOrigSnap = true
			break
		}
	}
	if !hasOrigSnap {
		if snapPath, sErr := stagedFullPath(stageDir, "orig.json"); sErr == nil {
			if info, stErr := os.Lstat(snapPath); stErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				v2Files = append(v2Files, library.ManifestFile{Path: "orig.json", Role: "snapshot"})
			}
		}
	}

	type verifiedStaged struct {
		rel        string
		role       string
		stagedFull string
		liveFull   string
		bytes      int64
		sha256     string
	}
	stagedList := make([]verifiedStaged, 0, len(v2Files))
	digests := make(map[string]verifiedStaged, len(v2Files))
	v2Slots := make(map[string]verifiedStaged, len(v2Files))
	v2GIFVideoStems := make(map[string]verifiedStaged)
	v2ContentSet := make(map[string]bool, len(v2Files))
	for _, mf := range v2Files {
		sFull, err := stagedFullPath(stageDir, mf.Path)
		if err != nil {
			return library.ItemMetadata{}, err
		}
		lFull, err := library.ResolveItemPath(itemDir, mf.Path)
		if err != nil {
			return library.ItemMetadata{}, err
		}
		info, err := os.Lstat(sFull)
		if err != nil {
			return library.ItemMetadata{}, fmt.Errorf("download: 暂存文件缺失 (%s): %w", mf.Path, err)
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			return library.ItemMetadata{}, fmt.Errorf("download: 暂存文件无效 (%s)", mf.Path)
		}
		shaHex, actualSize, err := hashFileSHA256(sFull)
		if err != nil {
			return library.ItemMetadata{}, err
		}
		if mf.Bytes > 0 && actualSize != mf.Bytes {
			return library.ItemMetadata{}, fmt.Errorf("download: 暂存文件大小不一致 (%s)", mf.Path)
		}
		if mf.SHA256 != "" && !strings.EqualFold(shaHex, mf.SHA256) {
			return library.ItemMetadata{}, fmt.Errorf("download: 暂存文件哈希不一致 (%s)", mf.Path)
		}
		vs := verifiedStaged{
			rel:        mf.Path,
			role:       mf.Role,
			stagedFull: sFull,
			liveFull:   lFull,
			bytes:      actualSize,
			sha256:     shaHex,
		}
		stagedList = append(stagedList, vs)
		lowerRel := strings.ToLower(filepath.ToSlash(mf.Path))
		digests[lowerRel] = vs
		if sk := mediaSlotKey(mf.Role, mf.Path); sk != "" {
			v2Slots[sk] = vs
		}
		if shaHex != "" && actualSize > 0 {
			v2ContentSet[strings.ToLower(strings.TrimSpace(mf.Role))+"|"+strings.ToLower(shaHex)+"|"+strconv.FormatInt(actualSize, 10)] = true
		}
	}

	for i := range v2Meta.Media {
		key := strings.ToLower(filepath.ToSlash(strings.TrimSpace(v2Meta.Media[i].Path)))
		if vs, ok := digests[key]; ok {
			v2Meta.Media[i].Bytes = vs.bytes
			v2Meta.Media[i].SHA256 = vs.sha256
			if strings.EqualFold(v2Meta.Media[i].Role, "video") && v2Meta.Media[i].GIF {
				if stem := trimKnownMediaExtForRole("video", key); stem != "" {
					v2GIFVideoStems[stem] = vs
				}
			}
		}
	}

	// Refuse to clobber any unregistered user-placed file at a new V2 target path.
	v1RegSet := make(map[string]bool)
	v1ManifestByPath := make(map[string]library.ManifestFile)
	v1MediaByPath := make(map[string]library.MediaFile)
	var v1Rels []string
	if existsV1 {
		for _, mf := range v1Meta.Media {
			if k := strings.ToLower(filepath.ToSlash(strings.TrimSpace(mf.Path))); k != "" {
				v1MediaByPath[k] = mf
			}
		}
		for _, mf := range library.RegisteredFiles(v1Meta) {
			k := strings.ToLower(filepath.ToSlash(mf.Path))
			if !v1RegSet[k] {
				v1RegSet[k] = true
				v1Rels = append(v1Rels, mf.Path)
				v1ManifestByPath[k] = mf
			}
		}
		if !v1RegSet["orig.json"] {
			if origSnap, err := library.ResolveItemPath(itemDir, "orig.json"); err == nil {
				if info, sErr := os.Lstat(origSnap); sErr == nil && info.Mode().IsRegular() {
					v1RegSet["orig.json"] = true
					v1Rels = append(v1Rels, "orig.json")
					v1ManifestByPath["orig.json"] = library.ManifestFile{Path: "orig.json", Role: "snapshot"}
				}
			}
		}
	}
	for _, vs := range stagedList {
		k := strings.ToLower(filepath.ToSlash(vs.rel))
		if !v1RegSet[k] {
			if _, statErr := os.Lstat(vs.liveFull); statErr == nil {
				return library.ItemMetadata{}, &site.Error{
					Site:    site.ID(v2Meta.Site),
					Kind:    site.ErrKindStorage,
					Message: "目标文件已存在且未由本地清单登记，已保留原文件",
				}
			}
		}
	}

	var archivedMeta library.ItemMetadata
	var didArchive bool
	if existsV1 && normMode == ConflictResolveKeepBoth {
		arch, err := m.lib.ArchiveItemSnapshot(v1Meta.ItemKey, time.Now().UTC())
		if err != nil {
			return library.ItemMetadata{}, err
		}
		archivedMeta = arch
		didArchive = true
	}

	token := strings.TrimPrefix(filepath.Base(stageDir), library.SwapStageDirPrefix)
	if token == "" || token == filepath.Base(stageDir) {
		token = newSwapToken()
	}
	prevDir := filepath.Join(itemDir, library.SwapPrevDirPrefix+token)
	if err := os.MkdirAll(prevDir, 0o700); err != nil {
		if didArchive {
			_, _ = m.lib.Delete(archivedMeta.ItemKey)
		}
		return library.ItemMetadata{}, err
	}
	if err := library.RejectDirectoryLinks(prevDir); err != nil {
		_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
		if didArchive {
			_, _ = m.lib.Delete(archivedMeta.ItemKey)
		}
		return library.ItemMetadata{}, err
	}

	type movedBackup struct {
		rel      string
		liveFull string
		prevFull string
		restored bool
	}
	type placedSwapFile struct {
		liveFull string
		bytes    int64
		sha256   string
	}
	var movedV1 []movedBackup
	movedV1ByLive := make(map[string]movedBackup)
	var placedV2 []placedSwapFile
	kindFlipped := existsV1 && v1Meta.ItemKey != "" &&
		library.CanonicalItemKey(v2Meta.Site, v2Meta.Kind, library.NormalizeRawID(v2Meta.Kind, v2Meta.ID)) != v1Meta.ItemKey

	rollback := func() {
		for i := len(placedV2) - 1; i >= 0; i-- {
			pf := placedV2[i]
			// Guard against deleting a file at liveFull that is NOT the V2
			// file placed by this swap (or when V1 backup no longer exists).
			if !fileMatchesExpectedIdentity(pf.liveFull, pf.bytes, pf.sha256) {
				continue
			}
			if mb, hadV1 := movedV1ByLive[canonicalStageDirKey(pf.liveFull)]; hadV1 {
				if _, pErr := os.Lstat(mb.prevFull); pErr != nil {
					continue
				}
			}
			_ = os.Remove(pf.liveFull)
		}
		allRestored := true
		for i := len(movedV1) - 1; i >= 0; i-- {
			mb := movedV1[i]
			if mb.restored {
				continue
			}
			if _, lErr := os.Lstat(mb.liveFull); lErr == nil {
				if filesHaveSameSHA256(mb.liveFull, mb.prevFull) {
					_ = os.Remove(mb.prevFull)
				} else {
					allRestored = false
				}
				continue
			} else if !os.IsNotExist(lErr) {
				allRestored = false
				continue
			}
			_ = os.MkdirAll(filepath.Dir(mb.liveFull), 0o700)
			if rErr := os.Rename(mb.prevFull, mb.liveFull); rErr != nil {
				allRestored = false
			}
		}
		if allRestored {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
		}
		if didArchive {
			_, _ = m.lib.Delete(archivedMeta.ItemKey)
		}
	}

	// Move existing V1 registered files (and item.json if Kind flipped) into prevDir.
	for _, rel := range v1Rels {
		liveFull, err := library.ResolveItemPath(itemDir, rel)
		if err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if _, statErr := os.Lstat(liveFull); os.IsNotExist(statErr) {
			continue
		} else if statErr != nil {
			rollback()
			return library.ItemMetadata{}, statErr
		}
		prevFull, err := library.ResolveItemPath(prevDir, stagedRelPath(rel))
		if err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if err := os.MkdirAll(filepath.Dir(prevFull), 0o700); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if hook := testSwapHook; hook != nil {
			if hErr := hook("backup_v1", liveFull, prevFull); hErr != nil {
				rollback()
				return library.ItemMetadata{}, hErr
			}
		}
		if err := os.Rename(liveFull, prevFull); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		mb := movedBackup{rel: rel, liveFull: liveFull, prevFull: prevFull}
		movedV1 = append(movedV1, mb)
		movedV1ByLive[canonicalStageDirKey(liveFull)] = mb
	}

	manifestName := m.manifestFileName()
	if kindFlipped {
		liveManifest := filepath.Join(itemDir, manifestName)
		if _, statErr := os.Lstat(liveManifest); statErr == nil {
			prevManifest := filepath.Join(prevDir, manifestName+storage.TempSuffix)
			if err := os.Rename(liveManifest, prevManifest); err != nil {
				rollback()
				return library.ItemMetadata{}, err
			}
			mb := movedBackup{rel: manifestName, liveFull: liveManifest, prevFull: prevManifest}
			movedV1 = append(movedV1, mb)
			movedV1ByLive[canonicalStageDirKey(liveManifest)] = mb
		}
	}

	// Place verified V2 files into itemDir.
	for _, vs := range stagedList {
		if err := os.MkdirAll(filepath.Dir(vs.liveFull), 0o700); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if err := library.RejectDirectoryLinks(filepath.Dir(vs.liveFull)); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		if hook := testSwapHook; hook != nil {
			if hErr := hook("place_v2", vs.stagedFull, vs.liveFull); hErr != nil {
				rollback()
				return library.ItemMetadata{}, hErr
			}
		}
		if err := os.Rename(vs.stagedFull, vs.liveFull); err != nil {
			rollback()
			return library.ItemMetadata{}, err
		}
		placedV2 = append(placedV2, placedSwapFile{
			liveFull: vs.liveFull,
			bytes:    vs.bytes,
			sha256:   vs.sha256,
		})
	}

	var toQuarantineAfterSave []swapQuarantinePending
	if autoPreserve {
		var restoredAny bool
		for i := range movedV1 {
			mb := &movedV1[i]
			if strings.EqualFold(mb.rel, manifestName) {
				continue
			}
			lowerRel := strings.ToLower(filepath.ToSlash(mb.rel))
			v1MF, hasV1MF := v1MediaByPath[lowerRel]
			v1Reg := v1ManifestByPath[lowerRel]
			role := firstNonEmptyStr(v1MF.Role, v1Reg.Role)
			if v1Reg.Path == "" {
				v1Reg.Path = mb.rel
			}
			if v1Reg.Role == "" {
				v1Reg.Role = role
			}

			prevSHA, prevBytes, hErr := hashFileSHA256(mb.prevFull)
			if hErr != nil {
				toQuarantineAfterSave = append(toQuarantineAfterSave, swapQuarantinePending{
					rel:      mb.rel,
					prevFull: mb.prevFull,
					source:   QuarantineNoticeSourceAutoSwapFallback,
					reason:   "自动替换时无法校验旧文件，已原样移入条目隔离目录（未删除）",
				})
				continue
			}

			replacingVS, replaced := digests[lowerRel]
			if !replaced {
				if sk := mediaSlotKey(role, mb.rel); sk != "" {
					if vs, ok := v2Slots[sk]; ok {
						replacingVS = vs
						replaced = true
					}
				}
			}
			if !replaced && strings.EqualFold(role, "image") && strings.EqualFold(path.Ext(lowerRel), ".gif") {
				if stem := trimKnownMediaExtForRole("image", lowerRel); stem != "" {
					if vs, ok := v2GIFVideoStems[stem]; ok {
						replacingVS = vs
						replaced = true
					}
				}
			}
			relocatedVerified := false
			if !replaced && isRelocatedV1Rel(relocatedV1Rels, mb.rel) && prevSHA != "" && prevBytes > 0 {
				contentKey := strings.ToLower(strings.TrimSpace(role)) + "|" + strings.ToLower(prevSHA) + "|" + strconv.FormatInt(prevBytes, 10)
				relocatedVerified = v2ContentSet[contentKey]
			}

			if replaced {
				if strings.EqualFold(prevSHA, replacingVS.sha256) {
					// Same exact bytes kept in V2: preserve LocallyModified flag if V1 had it.
					if v1MF.LocallyModified {
						markV2MediaLocallyModified(&v2Meta, replacingVS.rel, prevSHA)
					}
					continue
				}
				// V2 explicitly replaced this slot with different content.
				// If the old V1 file was locally modified (hash/size diverged yet valid
				// decodable media, or already flagged LocallyModified), quarantine it
				// before removing prevDir so the user's edited copy is never deleted.
				if isPrevFileLocallyModifiedValid(v1Meta, v1MF, v1Reg, mb.prevFull, prevBytes, prevSHA) {
					toQuarantineAfterSave = append(toQuarantineAfterSave, swapQuarantinePending{
						rel:      mb.rel,
						prevFull: mb.prevFull,
						source:   QuarantineNoticeSourceLocallyModified,
						reason:   "本地已改动的旧文件在被新版替换前已移入条目隔离目录（未删除）",
					})
				}
				continue
			}
			if relocatedVerified {
				continue
			}

			// Automatic-mode unified fallback: V1 registered file was NOT explicitly
			// replaced by V2 -> NEVER delete! Prefer restoring to formal path and
			// registering in v2Meta.Media (PreservedFromV1: true); fall back to
			// quarantine + notice whenever clean restoration/registration is impossible.
			contentMismatch := (v1MF.SHA256 != "" && !strings.EqualFold(prevSHA, v1MF.SHA256)) ||
				(v1MF.Bytes > 0 && prevBytes != v1MF.Bytes)
			isPlaceholder := isWeiboPlaceholderPrevFile(v1Meta, v1MF, mb.prevFull)
			var probe LocalMediaProbe
			probeOK := false
			if contentMismatch && !isPlaceholder && prevBytes > 0 {
				probe, probeOK = ProbeOnDiskMedia(context.Background(), v1Meta, v1Reg, mb.prevFull, prevBytes, prevSHA)
			}
			_, liveStatErr := os.Lstat(mb.liveFull)
			canRestore := !isPlaceholder && os.IsNotExist(liveStatErr) && prevBytes > 0 && (!contentMismatch || probeOK)
			if canRestore {
				if hook := testSwapHook; hook != nil {
					if hErr := hook("restore_v1_fallback", mb.prevFull, mb.liveFull); hErr != nil {
						canRestore = false
					}
				}
			}
			if canRestore {
				if mkErr := os.MkdirAll(filepath.Dir(mb.liveFull), 0o700); mkErr == nil {
					if lkErr := library.RejectDirectoryLinks(filepath.Dir(mb.liveFull)); lkErr == nil {
						if rnErr := os.Rename(mb.prevFull, mb.liveFull); rnErr == nil {
							mb.restored = true
							restoredAny = true
							preserved := library.MediaFile{
								Role:            role,
								Path:            mb.rel,
								Bytes:           prevBytes,
								SHA256:          prevSHA,
								PreservedFromV1: true,
							}
							if hasV1MF {
								preserved = v1MF
								preserved.Role = role
								preserved.Path = mb.rel
								preserved.Bytes = prevBytes
								preserved.SHA256 = prevSHA
								preserved.PreservedFromV1 = true
							}
							var probePtr *LocalMediaProbe
							if contentMismatch {
								preserved.LocallyModified = true
								if probeOK {
									pCopy := probe
									probePtr = &pCopy
								}
								if probe.Width > 0 {
									preserved.Width = probe.Width
								}
								if probe.Height > 0 {
									preserved.Height = probe.Height
								}
								if d := int(math.Round(probe.DurationSec)); d > 0 {
									preserved.Duration = d
								}
							}
							v2Meta.Media = append(v2Meta.Media, preserved)
							syncPreservedV1References(&v2Meta, v1Meta, preserved, probePtr)
							continue
						}
					}
				}
			}
			toQuarantineAfterSave = append(toQuarantineAfterSave, swapQuarantinePending{
				rel:      mb.rel,
				prevFull: mb.prevFull,
				source:   QuarantineNoticeSourceAutoSwapFallback,
				reason:   "自动替换时旧文件未包含在新版清单且无法直接沿用，已移入条目隔离目录（未删除）",
			})
		}
		if restoredAny {
			pruneDanglingPreservedMotionRefs(&v2Meta)
			if len(v2Meta.Missing) == 0 && v2Meta.Status == "partial" {
				v2Meta.Status = "complete"
			}
		}
	}

	preserveUserRecheckDecisions(&v2Meta, v1Meta, existsV1, mode)

	swapTargetStd := library.SiteCacheStandardVersion(v2Meta.Site, v2Meta.Kind)
	if strings.EqualFold(v2Meta.Site, "weibo") {
		swapTargetStd = library.CurrentCacheStandardVersion
	}
	if v2Meta.Status == "complete" && len(v2Meta.Missing) == 0 && v2Meta.CacheStandardVersion < swapTargetStd {
		v2Meta.CacheStandardVersion = swapTargetStd
	}
	if hook := testSwapHook; hook != nil {
		if hErr := hook("save_manifest", itemDir, filepath.Join(itemDir, manifestName)); hErr != nil {
			rollback()
			return library.ItemMetadata{}, hErr
		}
	}
	saved, err := m.lib.SaveItem(itemDir, v2Meta)
	if err != nil {
		rollback()
		return library.ItemMetadata{}, err
	}
	if kindFlipped {
		_ = m.lib.DeleteItem(v1Meta.ItemKey, false)
	}

	canCleanPrev := true
	if len(toQuarantineAfterSave) > 0 {
		canCleanPrev = m.quarantineSwapLeftovers(itemDir, saved, toQuarantineAfterSave)
	}
	if canCleanPrev {
		_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
	}
	removeEmptyItemSubdirs(itemDir)
	return saved, nil
}

type swapQuarantinePending struct {
	rel      string
	prevFull string
	source   string
	reason   string
}

func (m *Manager) quarantineSwapLeftovers(itemDir string, meta library.ItemMetadata, items []swapQuarantinePending) bool {
	if len(items) == 0 {
		return true
	}
	qDir, err := library.CreateQuarantineDir(itemDir, time.Now().UTC())
	if err != nil {
		return false
	}
	qDirBase := filepath.Base(qDir)
	type noticeGroup struct {
		source string
		reason string
		files  []string
	}
	groups := make(map[string]*noticeGroup)
	var groupOrder []string
	allMoved := true
	for _, it := range items {
		qRel, qErr := library.QuarantineFile(itemDir, qDir, it.prevFull, it.rel)
		if qErr != nil {
			allMoved = false
			continue
		}
		gKey := it.source + "\x00" + it.reason
		g, ok := groups[gKey]
		if !ok {
			g = &noticeGroup{source: it.source, reason: it.reason}
			groups[gKey] = g
			groupOrder = append(groupOrder, gKey)
		}
		g.files = append(g.files, qRel)
	}
	if len(groupOrder) == 0 {
		_ = os.Remove(qDir)
		return allMoved
	}
	itemKey := meta.ItemKey
	if itemKey == "" {
		itemKey = library.CanonicalItemKey(meta.Site, meta.Kind, library.NormalizeRawID(meta.Kind, meta.ID))
	}
	title := firstNonEmptyStr(meta.Title, meta.Desc, meta.Text, meta.Kind)
	for _, gKey := range groupOrder {
		g := groups[gKey]
		m.emitQuarantineNotice(QuarantineNotice{
			ItemKey:       itemKey,
			Site:          meta.Site,
			Kind:          meta.Kind,
			Title:         title,
			QuarantineDir: qDirBase,
			Files:         g.files,
			Reason:        g.reason,
			Source:        g.source,
		})
	}
	return allMoved
}

// quarantineLocallyModifiedBeforeInPlaceReplace checks whether finalFull on disk
// is a locally-modified registered file in previous whose bytes differ from
// newSHA. If so, it moves finalFull into ".trace-quarantine-*" BEFORE overwrite
// so the user's edited copy is never deleted; on error the caller must abort the
// overwrite and leave finalFull untouched. On success, the caller invokes commit
// after os.Rename succeeds (to emit the Tasks › 待处理 notice) or rollback if
// os.Rename fails (to restore finalFull from quarantine).
func (m *Manager) quarantineLocallyModifiedBeforeInPlaceReplace(
	itemDir string,
	previous library.ItemMetadata,
	exists bool,
	role, finalRel, finalFull, newSHA string,
	forceOverwrite bool,
) (commit func(), rollback func(), err error) {
	if !exists || forceOverwrite || strings.TrimSpace(finalFull) == "" || strings.TrimSpace(newSHA) == "" {
		return nil, nil, nil
	}
	info, sErr := os.Lstat(finalFull)
	if sErr != nil || info.IsDir() || library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() {
		return nil, nil, nil
	}
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(finalRel)))
	var prevMF library.MediaFile
	hasPrevMF := false
	for _, mf := range previous.Media {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(mf.Path))) == norm {
			prevMF = mf
			hasPrevMF = true
			break
		}
	}
	if !hasPrevMF {
		return nil, nil, nil
	}
	oldSHA, oldBytes, hErr := hashFileSHA256(finalFull)
	if hErr != nil || strings.EqualFold(oldSHA, newSHA) {
		return nil, nil, nil
	}
	prevMeta := previous
	if strings.TrimSpace(prevMeta.ItemDir) == "" {
		prevMeta.ItemDir = itemDir
	}
	v1Reg := library.ManifestFile{
		Path:   prevMF.Path,
		Role:   firstNonEmptyStr(prevMF.Role, role),
		Bytes:  prevMF.Bytes,
		SHA256: prevMF.SHA256,
	}
	if !isPrevFileLocallyModifiedValid(prevMeta, prevMF, v1Reg, finalFull, oldBytes, oldSHA) {
		return nil, nil, nil
	}
	if hook := testSwapHook; hook != nil {
		if hErr := hook("quarantine_locally_modified", finalFull, itemDir); hErr != nil {
			return nil, nil, hErr
		}
	}
	qDir, qErr := library.CreateQuarantineDir(itemDir, time.Now().UTC())
	if qErr != nil {
		return nil, nil, qErr
	}
	qRel, qErr := library.QuarantineFile(itemDir, qDir, finalFull, finalRel)
	if qErr != nil {
		_ = os.Remove(qDir)
		return nil, nil, qErr
	}
	qFull := filepath.Join(qDir, filepath.FromSlash(qRel))
	qDirBase := filepath.Base(qDir)
	reason := "本地已改动的旧文件在被新版替换前已移入条目隔离目录（未删除）"
	if strings.EqualFold(role, "cover") {
		reason = "本地已改动的旧封面在被新版替换前已移入条目隔离目录（未删除）"
	}
	commit = func() {
		itemKey := prevMeta.ItemKey
		if itemKey == "" {
			itemKey = library.CanonicalItemKey(prevMeta.Site, prevMeta.Kind, library.NormalizeRawID(prevMeta.Kind, prevMeta.ID))
		}
		m.emitQuarantineNotice(QuarantineNotice{
			ItemKey:       itemKey,
			Site:          prevMeta.Site,
			Kind:          prevMeta.Kind,
			Title:         firstNonEmptyStr(prevMeta.Title, prevMeta.Desc, prevMeta.Text, prevMeta.Kind),
			QuarantineDir: qDirBase,
			Files:         []string{qRel},
			Reason:        reason,
			Source:        QuarantineNoticeSourceLocallyModified,
		})
	}
	rollback = func() {
		if _, lErr := os.Lstat(finalFull); os.IsNotExist(lErr) {
			if rErr := os.Rename(qFull, finalFull); rErr == nil {
				for dir := filepath.Dir(qFull); dir != qDir && strings.HasPrefix(dir, qDir+string(filepath.Separator)); dir = filepath.Dir(dir) {
					if os.Remove(dir) != nil {
						break
					}
				}
				_ = os.Remove(qDir)
			}
		}
	}
	return commit, rollback, nil
}

func isRelocatedV1Rel(relocatedSets []map[string]bool, rel string) bool {
	for _, set := range relocatedSets {
		if len(set) == 0 {
			continue
		}
		if set[rel] {
			return true
		}
		norm := filepath.ToSlash(strings.TrimSpace(rel))
		for k, v := range set {
			if v && strings.EqualFold(filepath.ToSlash(strings.TrimSpace(k)), norm) {
				return true
			}
		}
	}
	return false
}

func isWeiboPlaceholderPrevFile(meta library.ItemMetadata, mf library.MediaFile, prevFull string) bool {
	if !strings.EqualFold(meta.Site, string(site.Weibo)) {
		return false
	}
	if !strings.EqualFold(filepath.Ext(mf.Path), ".gif") && !strings.EqualFold(filepath.Ext(strings.TrimSuffix(prevFull, storage.TempSuffix)), ".gif") {
		return false
	}
	effectiveGIF := (mf.GIF || notePageGIFForPath(meta, mf.Path) || site.URLExplicitlyNamesGIFImage(mf.Source)) && !urlHasStaticImageExt(mf.Source)
	return site.LooksLikeExpiredPlaceholderImageFileForSite(site.Weibo, prevFull, mf.Source, mf.Width, mf.Height, effectiveGIF)
}

func isPrevFileLocallyModifiedValid(
	v1Meta library.ItemMetadata,
	v1MF library.MediaFile,
	v1Reg library.ManifestFile,
	prevFull string,
	prevBytes int64,
	prevSHA string,
) bool {
	if prevBytes <= 0 || prevSHA == "" {
		return false
	}
	if isWeiboPlaceholderPrevFile(v1Meta, v1MF, prevFull) {
		return false
	}
	if v1MF.LocallyModified {
		return true
	}
	contentMismatch := (v1MF.SHA256 != "" && !strings.EqualFold(prevSHA, v1MF.SHA256)) ||
		(v1MF.Bytes > 0 && prevBytes != v1MF.Bytes)
	if !contentMismatch {
		return false
	}
	_, valid := ProbeOnDiskMedia(context.Background(), v1Meta, v1Reg, prevFull, prevBytes, prevSHA)
	return valid
}

func markV2MediaLocallyModified(v2Meta *library.ItemMetadata, relPath, shaHex string) {
	if v2Meta == nil {
		return
	}
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(relPath)))
	for i := range v2Meta.Media {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(v2Meta.Media[i].Path))) == norm &&
			strings.EqualFold(v2Meta.Media[i].SHA256, shaHex) {
			v2Meta.Media[i].LocallyModified = true
		}
	}
}

func syncPreservedV1References(v2Meta *library.ItemMetadata, v1Meta library.ItemMetadata, preserved library.MediaFile, probe *LocalMediaProbe) {
	if v2Meta == nil || preserved.Path == "" {
		return
	}
	norm := strings.ToLower(filepath.ToSlash(strings.TrimSpace(preserved.Path)))
	clearMissingByRelOrRole(v2Meta, preserved)
	syncVideoInfoFromPreserved := func(vi *library.DouyinVideoInfo) {
		if vi == nil {
			return
		}
		if preserved.LocallyModified || vi.Width == 0 {
			if preserved.Width > 0 {
				vi.Width = preserved.Width
			}
		}
		if preserved.LocallyModified || vi.Height == 0 {
			if preserved.Height > 0 {
				vi.Height = preserved.Height
			}
		}
		if probe != nil {
			if probe.Width > 0 {
				vi.Width = probe.Width
			}
			if probe.Height > 0 {
				vi.Height = probe.Height
			}
			if probe.Bitrate > 0 {
				vi.Bitrate = probe.Bitrate
			}
			if probe.FPS > 0 {
				vi.FPS = probe.FPS
			}
			if probe.Codec != "" {
				vi.Codec = probe.Codec
			}
		}
	}

	if v1Meta.Music != nil && strings.ToLower(filepath.ToSlash(strings.TrimSpace(v1Meta.Music.File))) == norm {
		if v2Meta.Music == nil {
			cp := *v1Meta.Music
			v2Meta.Music = &cp
		} else if v2Meta.Music.File == "" {
			v2Meta.Music.File = preserved.Path
		}
	}
	if v1Meta.DouyinVideo != nil && strings.ToLower(filepath.ToSlash(strings.TrimSpace(v1Meta.DouyinVideo.File))) == norm {
		if v2Meta.DouyinVideo == nil {
			cp := *v1Meta.DouyinVideo
			syncVideoInfoFromPreserved(&cp)
			v2Meta.DouyinVideo = &cp
		} else if v2Meta.DouyinVideo.File == "" {
			v2Meta.DouyinVideo.File = preserved.Path
			syncVideoInfoFromPreserved(v2Meta.DouyinVideo)
		}
	}

	for _, oldPage := range v1Meta.NotePages {
		matchImage := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.Image))) == norm
		matchNoWM := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.NoWatermark))) == norm
		matchCover := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.Cover))) == norm
		matchMotion := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.Motion))) == norm
		matchVideo := strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPage.Video))) == norm
		if !matchImage && !matchNoWM && !matchCover && !matchMotion && !matchVideo {
			continue
		}
		// Match #291/#292 primary-slot dimension semantics:
		//   - mixed video page (oldPage.Video != ""): video resolution, NOT cover dims
		//   - live photo page (oldPage.Image != "" && oldPage.Motion != ""): still image dims,
		//     while motion clip dims live in VideoInfo
		//   - cover-only / motion-only pages use cover / motion dims as primary.
		oldHasVideo := strings.TrimSpace(oldPage.Video) != ""
		oldHasImage := strings.TrimSpace(oldPage.Image) != ""
		foundIdx := -1
		for i := range v2Meta.NotePages {
			if v2Meta.NotePages[i].Index == oldPage.Index {
				foundIdx = i
				break
			}
		}
		if foundIdx >= 0 {
			dst := &v2Meta.NotePages[foundIdx]
			if matchImage && dst.Image == "" {
				dst.Image = preserved.Path
				if w := firstPositiveInt(preserved.Width, oldPage.Width); w > 0 {
					dst.Width = w
				}
				if h := firstPositiveInt(preserved.Height, oldPage.Height); h > 0 {
					dst.Height = h
				}
			}
			if matchNoWM && dst.NoWatermark == "" {
				dst.NoWatermark = preserved.Path
			}
			if matchCover && dst.Cover == "" {
				dst.Cover = preserved.Path
				if strings.TrimSpace(dst.Video) == "" && strings.TrimSpace(dst.Image) == "" && !oldHasVideo && !oldHasImage {
					if preserved.Width > 0 {
						dst.Width = preserved.Width
					}
					if preserved.Height > 0 {
						dst.Height = preserved.Height
					}
				}
			}
			if matchMotion && dst.Motion == "" {
				dst.Motion = preserved.Path
				if strings.TrimSpace(dst.Image) == "" && !oldHasImage {
					if w := firstPositiveInt(preserved.Width, oldPage.Width); w > 0 {
						dst.Width = w
					}
					if h := firstPositiveInt(preserved.Height, oldPage.Height); h > 0 {
						dst.Height = h
					}
				}
				if d := firstPositiveInt(preserved.Duration, oldPage.Duration); d > 0 {
					dst.Duration = d
				}
				if oldPage.VideoInfo != nil && strings.EqualFold(filepath.ToSlash(strings.TrimSpace(oldPage.VideoInfo.File)), norm) {
					if dst.VideoInfo == nil {
						vi := *oldPage.VideoInfo
						dst.VideoInfo = &vi
					}
					syncVideoInfoFromPreserved(dst.VideoInfo)
				}
			}
			if matchVideo && dst.Video == "" {
				dst.Video = preserved.Path
				if w := firstPositiveInt(preserved.Width, oldPage.Width); w > 0 {
					dst.Width = w
				}
				if h := firstPositiveInt(preserved.Height, oldPage.Height); h > 0 {
					dst.Height = h
				}
				if d := firstPositiveInt(preserved.Duration, oldPage.Duration); d > 0 {
					dst.Duration = d
				}
				if oldPage.VideoInfo != nil {
					if dst.VideoInfo == nil {
						vi := *oldPage.VideoInfo
						dst.VideoInfo = &vi
					}
					syncVideoInfoFromPreserved(dst.VideoInfo)
				}
			}
		} else {
			isPrimaryDims := matchImage || matchVideo ||
				(matchCover && !oldHasVideo && !oldHasImage) ||
				(matchMotion && !oldHasImage)
			cpWidth, cpHeight := oldPage.Width, oldPage.Height
			if isPrimaryDims {
				cpWidth = firstPositiveInt(preserved.Width, oldPage.Width)
				cpHeight = firstPositiveInt(preserved.Height, oldPage.Height)
			}
			cpDuration := oldPage.Duration
			if matchVideo || matchMotion {
				cpDuration = firstPositiveInt(preserved.Duration, oldPage.Duration)
			}
			cp := library.NotePageRecord{
				Index:            oldPage.Index,
				Kind:             oldPage.Kind,
				GIF:              oldPage.GIF,
				MediaID:          oldPage.MediaID,
				FromOrigin:       oldPage.FromOrigin,
				FromNestedOrigin: oldPage.FromNestedOrigin,
				Width:            cpWidth,
				Height:           cpHeight,
				Duration:         cpDuration,
			}
			if matchImage {
				cp.Image = preserved.Path
			}
			if matchNoWM {
				cp.NoWatermark = preserved.Path
			}
			if matchCover {
				cp.Cover = preserved.Path
			}
			if matchMotion {
				cp.Motion = preserved.Path
				if oldPage.VideoInfo != nil && strings.EqualFold(filepath.ToSlash(strings.TrimSpace(oldPage.VideoInfo.File)), norm) {
					vi := *oldPage.VideoInfo
					syncVideoInfoFromPreserved(&vi)
					cp.VideoInfo = &vi
				}
			}
			if matchVideo {
				cp.Video = preserved.Path
				if oldPage.VideoInfo != nil {
					vi := *oldPage.VideoInfo
					syncVideoInfoFromPreserved(&vi)
					cp.VideoInfo = &vi
				}
			}
			v2Meta.NotePages = append(v2Meta.NotePages, cp)
			sort.SliceStable(v2Meta.NotePages, func(a, b int) bool {
				return v2Meta.NotePages[a].Index < v2Meta.NotePages[b].Index
			})
		}
	}

	for _, oldPart := range v1Meta.Parts {
		if strings.ToLower(filepath.ToSlash(strings.TrimSpace(oldPart.File))) == norm {
			hasPart := false
			for i := range v2Meta.Parts {
				if v2Meta.Parts[i].Page == oldPart.Page || (oldPart.CID > 0 && v2Meta.Parts[i].CID == oldPart.CID) {
					hasPart = true
					if v2Meta.Parts[i].File == "" {
						v2Meta.Parts[i].File = preserved.Path
					}
					break
				}
			}
			if !hasPart {
				cp := oldPart
				cp.Subtitles = nil
				cp.SubtitleTracks = nil
				cp.Danmaku = ""
				if cp.Audio.SavedAs != cp.File {
					cp.Audio.SavedAs = ""
				}
				v2Meta.Parts = append(v2Meta.Parts, cp)
				sort.SliceStable(v2Meta.Parts, func(a, b int) bool {
					return v2Meta.Parts[a].Page < v2Meta.Parts[b].Page
				})
			}
		}
	}
}

func clearMissingByRelOrRole(meta *library.ItemMetadata, preserved library.MediaFile) {
	if meta == nil || len(meta.Missing) == 0 {
		return
	}
	normPath := strings.ToLower(filepath.ToSlash(strings.TrimSpace(preserved.Path)))
	role := strings.ToLower(strings.TrimSpace(preserved.Role))
	pageItem := ""
	if role == "image" {
		if idx := parseDynamicImageSlotIndex(preserved.Path, -1); idx >= 0 {
			pageItem = fmt.Sprintf("page_%02d", idx+1)
		}
	}
	kept := make([]library.MissingRecord, 0, len(meta.Missing))
	for _, rec := range meta.Missing {
		itemLower := strings.ToLower(filepath.ToSlash(strings.TrimSpace(rec.Item)))
		if itemLower == normPath {
			continue
		}
		if role == "cover" && itemLower == "cover" {
			continue
		}
		if role == "audio" && strings.HasPrefix(strings.ToLower(path.Base(normPath)), "music.") && itemLower == "music" {
			continue
		}
		if pageItem != "" && itemLower == pageItem {
			continue
		}
		kept = append(kept, rec)
	}
	if len(kept) == 0 {
		meta.Missing = nil
	} else {
		meta.Missing = kept
	}
}

func pruneDanglingPreservedMotionRefs(meta *library.ItemMetadata) {
	if meta == nil || len(meta.Media) == 0 {
		return
	}
	have := make(map[string]bool, len(meta.Media))
	for _, mf := range meta.Media {
		if k := strings.ToLower(filepath.ToSlash(strings.TrimSpace(mf.Path))); k != "" {
			have[k] = true
		}
	}
	for i := range meta.Media {
		if meta.Media[i].PreservedFromV1 && meta.Media[i].Motion != "" {
			mk := strings.ToLower(filepath.ToSlash(strings.TrimSpace(meta.Media[i].Motion)))
			if !have[mk] {
				meta.Media[i].Motion = ""
			}
		}
	}
}

// preserveUserRecheckDecisions carries forward user-set IgnoredMissing and
// versioned SkipAutoRecheck metadata across non-conflict in-place updates so
// service-layer task completion reconciliation can clear version-released
// pauses, prune recovered IgnoredMissing entries, and preserve still-missing
// ones without losing user decisions during download manifest reconstruction.
func preserveUserRecheckDecisions(dst *library.ItemMetadata, prev library.ItemMetadata, exists bool, mode string) {
	if !exists || mode != "" || dst == nil {
		return
	}
	if len(dst.IgnoredMissing) == 0 && len(prev.IgnoredMissing) > 0 {
		dst.IgnoredMissing = append([]library.MissingRecord(nil), prev.IgnoredMissing...)
	}
	if !dst.SkipAutoRecheck && prev.SkipAutoRecheck {
		dst.SkipAutoRecheck = true
		dst.SkipAutoRecheckVersion = prev.SkipAutoRecheckVersion
	}
	if strings.TrimSpace(dst.QualityRecheckedAt) == "" && strings.TrimSpace(prev.QualityRecheckedAt) != "" {
		dst.QualityRecheckedAt = prev.QualityRecheckedAt
	}
}

func removeEmptyItemSubdirs(itemDir string) {
	itemDir = filepath.Clean(itemDir)
	entries, err := os.ReadDir(itemDir)
	if err != nil {
		return
	}
	for _, d := range entries {
		if !d.IsDir() || storage.IsTempName(d.Name()) || library.IsLinkLike(d.Type()) {
			continue
		}
		sub := filepath.Join(itemDir, d.Name())
		subEntries, sErr := os.ReadDir(sub)
		if sErr == nil && len(subEntries) == 0 {
			_ = os.Remove(sub)
		}
	}
}

func fileMatchesExpectedIdentity(path string, expectedBytes int64, expectedSHA string) bool {
	if strings.TrimSpace(expectedSHA) == "" || expectedBytes <= 0 {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() {
		return false
	}
	if info.Size() != expectedBytes {
		return false
	}
	gotSHA, gotBytes, err := hashFileSHA256(path)
	if err != nil {
		return false
	}
	return gotBytes == expectedBytes && strings.EqualFold(gotSHA, expectedSHA)
}

func filesHaveSameSHA256(a, b string) bool {
	ia, err := os.Lstat(a)
	if err != nil || library.IsLinkLike(ia.Mode()) || !ia.Mode().IsRegular() {
		return false
	}
	ib, err := os.Lstat(b)
	if err != nil || library.IsLinkLike(ib.Mode()) || !ib.Mode().IsRegular() {
		return false
	}
	if ia.Size() != ib.Size() {
		return false
	}
	ha, _, err := hashFileSHA256(a)
	if err != nil || ha == "" {
		return false
	}
	hb, _, err := hashFileSHA256(b)
	if err != nil || hb == "" {
		return false
	}
	return strings.EqualFold(ha, hb)
}

// swapVerifiedFileInPlace atomically swaps a verified new file (currently at
// stagedReadyPath, e.g. mp4Path+".part") over liveRel inside itemDir by moving
// any existing live file into ".trace-prev-<token>/<liveRel>.part" first,
// running commitManifest, and rolling back immediately if any rename or manifest
// write fails.
func swapVerifiedFileInPlace(itemDir, liveRel, stagedReadyPath string, commitManifest func() error) error {
	return swapVerifiedFileInPlaceInternal(itemDir, liveRel, stagedReadyPath, commitManifest, nil)
}

func swapVerifiedFileInPlaceInternal(
	itemDir, liveRel, stagedReadyPath string,
	commitManifest func() error,
	beforeCleanPrev func(prevFull, v2SHA string) bool,
) error {
	itemDir = filepath.Clean(itemDir)
	liveFull, err := library.ResolveItemPath(itemDir, liveRel)
	if err != nil {
		return err
	}
	v2SHA, v2Bytes, err := hashFileSHA256(stagedReadyPath)
	if err != nil {
		return err
	}
	hasOld := false
	if info, sErr := os.Lstat(liveFull); sErr == nil && !info.IsDir() {
		hasOld = true
	} else if sErr != nil && !os.IsNotExist(sErr) {
		return sErr
	}

	var prevDir, prevFull string
	if hasOld {
		prevDir = filepath.Join(itemDir, library.SwapPrevDirPrefix+newSwapToken())
		if err := os.MkdirAll(prevDir, 0o700); err != nil {
			return err
		}
		prevFull, err = library.ResolveItemPath(prevDir, stagedRelPath(liveRel))
		if err != nil {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
			return err
		}
		if err := os.MkdirAll(filepath.Dir(prevFull), 0o700); err != nil {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
			return err
		}
		if hook := testSwapHook; hook != nil {
			if hErr := hook("backup_v1", liveFull, prevFull); hErr != nil {
				_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
				return hErr
			}
		}
		if err := os.Rename(liveFull, prevFull); err != nil {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
			return err
		}
	}

	v2Placed := false
	restoreOld := func() {
		// Only remove liveFull if this swap actually placed V2 there, its
		// current content still matches this swap's V2 identity, and (when an
		// old V1 existed) the V1 backup is still present on disk.
		if v2Placed && fileMatchesExpectedIdentity(liveFull, v2Bytes, v2SHA) {
			canRemove := true
			if hasOld && prevFull != "" {
				if _, pErr := os.Lstat(prevFull); pErr != nil {
					canRemove = false
				}
			}
			if canRemove {
				_ = os.Remove(liveFull)
			}
		}
		if hasOld && prevFull != "" {
			if _, lErr := os.Lstat(liveFull); os.IsNotExist(lErr) {
				if rErr := os.Rename(prevFull, liveFull); rErr == nil {
					_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
				}
			} else if lErr == nil && filesHaveSameSHA256(liveFull, prevFull) {
				_ = os.Remove(prevFull)
				_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
			}
		}
	}

	if hook := testSwapHook; hook != nil {
		if hErr := hook("place_v2", stagedReadyPath, liveFull); hErr != nil {
			_ = os.Remove(stagedReadyPath)
			restoreOld()
			return hErr
		}
	}
	if err := os.Rename(stagedReadyPath, liveFull); err != nil {
		restoreOld()
		return err
	}
	v2Placed = true

	if commitManifest != nil {
		if hook := testSwapHook; hook != nil {
			if hErr := hook("save_manifest", itemDir, filepath.Join(itemDir, library.DefaultManifestFileName)); hErr != nil {
				restoreOld()
				return hErr
			}
		}
		if err := commitManifest(); err != nil {
			restoreOld()
			return err
		}
	}

	if prevDir != "" {
		canCleanPrev := true
		if prevFull != "" && beforeCleanPrev != nil {
			canCleanPrev = beforeCleanPrev(prevFull, v2SHA)
		}
		if canCleanPrev {
			_ = library.RemoveTempSubdirSafe(itemDir, prevDir)
		}
	}
	return nil
}

// swapVerifiedFileInPlaceWithGuard wraps swapVerifiedFileInPlaceInternal so that
// when the replaced live file was locally modified (hash-mismatched valid
// decodable media or LocallyModified=true) and differs from the newly staged V2
// file, the old file is quarantined into ".trace-quarantine-*" with a
// Tasks › 待处理 notice before removing ".trace-prev-*".
func (m *Manager) swapVerifiedFileInPlaceWithGuard(
	itemDir string,
	prevMeta library.ItemMetadata,
	liveRel string,
	stagedReadyPath string,
	commitManifest func() error,
) error {
	return swapVerifiedFileInPlaceInternal(itemDir, liveRel, stagedReadyPath, commitManifest, func(prevFull, v2SHA string) bool {
		if prevSHA, prevBytes, hErr := hashFileSHA256(prevFull); hErr == nil && !strings.EqualFold(prevSHA, v2SHA) {
			var v1MF library.MediaFile
			for _, mf := range prevMeta.Media {
				if strings.EqualFold(filepath.ToSlash(mf.Path), filepath.ToSlash(liveRel)) {
					v1MF = mf
					break
				}
			}
			v1Reg := library.ManifestFile{Path: liveRel, Role: firstNonEmptyStr(v1MF.Role, "video"), Bytes: v1MF.Bytes, SHA256: v1MF.SHA256}
			if isPrevFileLocallyModifiedValid(prevMeta, v1MF, v1Reg, prevFull, prevBytes, prevSHA) {
				return m.quarantineSwapLeftovers(itemDir, prevMeta, []swapQuarantinePending{{
					rel:      liveRel,
					prevFull: prevFull,
					source:   QuarantineNoticeSourceLocallyModified,
					reason:   "本地已改动的旧文件在被新版替换前已移入条目隔离目录（未删除）",
				}})
			}
		}
		return true
	})
}

func copyLocalMediaToStageAs(localMeta library.ItemMetadata, srcRel, dstStem, role, stageDir string) (*library.MediaFile, error) {
	return copyLocalMediaToStageInternal(localMeta, srcRel, dstStem, role, stageDir, false)
}

// copyLocalMediaToStageAllowModified copies either an exact-match local file or
// a hash-mismatched file that probes as valid decodable non-placeholder media
// into stageDir. When copying a hash-mismatched file, it records the real
// on-disk Bytes/SHA256/dimensions and marks LocallyModified + PreservedFromV1.
func copyLocalMediaToStageAllowModified(localMeta library.ItemMetadata, srcRel, dstStem, role, stageDir string) (*library.MediaFile, error) {
	return copyLocalMediaToStageInternal(localMeta, srcRel, dstStem, role, stageDir, true)
}

func copyLocalMediaToStageInternal(localMeta library.ItemMetadata, srcRel, dstStem, role, stageDir string, allowModified bool) (*library.MediaFile, error) {
	if srcRel == "" {
		return nil, fmt.Errorf("local media %q not valid", srcRel)
	}
	var srcMF library.MediaFile
	found := false
	for _, mf := range localMeta.Media {
		if mf.Path == srcRel {
			srcMF = mf
			found = true
			break
		}
	}
	if !found {
		return nil, fmt.Errorf("local media %q not in manifest", srcRel)
	}
	full, actualSize, status := library.InspectMediaFile(localMeta.ItemDir, srcMF, true)
	wantSHA := srcMF.SHA256
	modified := false
	var probe LocalMediaProbe
	switch status {
	case library.MediaFileExactMatch:
		// Exact manifest-verified copy: callers that must refetch suspected
		// placeholders already check LooksLikeExpiredPlaceholderImageFileForSite
		// before reusing, whereas preserveValidPreviousImagesForStage (#293)
		// intentionally stages unreplaced local files when refetch fails.
	case library.MediaFileContentMismatch:
		if !allowModified {
			return nil, fmt.Errorf("local media %q not valid", srcRel)
		}
		mf := library.ManifestFile{Path: srcMF.Path, Role: firstNonEmptyStr(role, srcMF.Role), Bytes: srcMF.Bytes, SHA256: srcMF.SHA256}
		p, ok := ProbeOnDiskMedia(context.Background(), localMeta, mf, full, actualSize, "")
		if !ok {
			return nil, fmt.Errorf("local media %q failed decode probe", srcRel)
		}
		probe = p
		wantSHA = p.SHA256
		modified = true
	default:
		return nil, fmt.Errorf("local media %q not valid", srcRel)
	}
	ext := filepath.Ext(srcRel)
	if ext == "" {
		ext = ".jpg"
	}
	dstRel := dstStem
	if filepath.Ext(dstStem) == "" {
		dstRel = dstStem + ext
	}
	n, sha, err := copyVerifiedFileToStageFromDstRel(localMeta.ItemDir, srcRel, wantSHA, stageDir, dstRel)
	if err != nil {
		return nil, err
	}
	out := srcMF
	if role != "" {
		out.Role = role
	}
	out.Path = dstRel
	out.Bytes = n
	out.SHA256 = sha
	if modified {
		out.LocallyModified = true
		out.PreservedFromV1 = true
		if probe.Width > 0 {
			out.Width = probe.Width
		}
		if probe.Height > 0 {
			out.Height = probe.Height
		}
		if d := int(math.Round(probe.DurationSec)); d > 0 {
			out.Duration = d
		}
	}
	if localMeta.Site == string(site.Douyin) || localMeta.Site == string(site.Weibo) {
		switch out.Role {
		case "image", "cover", "image_nowm", "edit_image":
			if srcFull, rErr := library.ResolveItemPath(localMeta.ItemDir, srcRel); rErr == nil {
				if dw, dh, ok := DecodeImageDimensions(srcFull); ok {
					out.Width = dw
					out.Height = dh
				}
			}
		}
	}
	return &out, nil
}
