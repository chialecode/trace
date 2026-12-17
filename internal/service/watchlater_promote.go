package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

const (
	watchLaterPromoteStagePrefix  = ".trace-promote-"
	watchLaterPromoteBackupPrefix = ".trace-promote-bak-"
)

// testPromoteBeforeSaveHook is an optional test-only hook invoked right before
// b.lib.SaveItem during promotion so rollback tests can deterministically inject
// a pre-commit failure and verify byte-identical preservation of main library files.
var (
	testPromoteBeforeSaveHookMu sync.RWMutex
	testPromoteBeforeSaveHook   func(itemKey string) error
)

func runTestPromoteBeforeSaveHook(itemKey string) error {
	testPromoteBeforeSaveHookMu.RLock()
	fn := testPromoteBeforeSaveHook
	testPromoteBeforeSaveHookMu.RUnlock()
	if fn != nil {
		return fn(itemKey)
	}
	return nil
}

func setTestPromoteBeforeSaveHook(fn func(itemKey string) error) func() {
	testPromoteBeforeSaveHookMu.Lock()
	prev := testPromoteBeforeSaveHook
	testPromoteBeforeSaveHook = fn
	testPromoteBeforeSaveHookMu.Unlock()
	return func() {
		testPromoteBeforeSaveHookMu.Lock()
		testPromoteBeforeSaveHook = prev
		testPromoteBeforeSaveHookMu.Unlock()
	}
}

// CountWatchLaterByAuthor returns an indexed <1ms count of active Watch-Later items
// belonging to (siteID, authorUID), used by the "加入订阅" dialog to offer offline promotion.
func (b *Backend) CountWatchLaterByAuthor(siteID, authorUID string) (WatchLaterAuthorCountDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterAuthorCountDTO{}, err
	}
	return rt.store.CountByAuthor(siteID, authorUID)
}

// PromoteWatchLaterByAuthor promotes all cached/partial Watch-Later items of
// (siteID, authorUID) into the main Media Library with zero re-downloading.
func (b *Backend) PromoteWatchLaterByAuthor(
	ctx context.Context,
	siteID, authorUID string,
	opts WatchLaterPromoteOptions,
) (WatchLaterPromoteResult, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterPromoteResult{}, err
	}
	keys, err := rt.store.ListPromotableKeysByAuthor(siteID, authorUID)
	if err != nil {
		return WatchLaterPromoteResult{}, err
	}
	if len(keys) == 0 {
		return WatchLaterPromoteResult{}, nil
	}
	return b.PromoteWatchLaterItems(ctx, keys, opts)
}

// TryAdoptWatchLaterForMain implements bidirectional deduplication (Scenario B):
// before starting a main Media Library download, if a complete SHA-256-verified copy
// already exists in the isolated Watch-Later store, adopt it atomically via hardlink
// (zero re-download) and convert the Watch-Later entry to library_ref while preserving
// the user's inbox_state. Returns true when adopted cleanly into main Media Library.
func (b *Backend) TryAdoptWatchLaterForMain(ctx context.Context, itemKey string, via *library.ItemVia) bool {
	if b == nil || b.wl == nil || b.wl.store == nil || b.wl.libStore == nil || b.lib == nil {
		return false
	}
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" {
		return false
	}
	if m, ok, err := b.lib.GetItemMetaOnly(itemKey); err == nil && ok && m.Status == "complete" {
		return false
	}
	wlRow, ok, err := b.wl.store.GetItem(itemKey)
	if err != nil || !ok || wlRow.CacheState != WatchLaterCacheCached {
		return false
	}
	if wlMeta, hasWL, err := b.wl.libStore.GetItemMetaOnly(itemKey); err != nil || !hasWL || wlMeta.Status != "complete" {
		return false
	}
	keepTodo := false
	res, pErr := b.PromoteWatchLaterItems(ctx, []string{itemKey}, WatchLaterPromoteOptions{
		RemoveFromWatchLater: &keepTodo,
		Via:                  via,
	})
	return pErr == nil && (res.Promoted > 0 || res.AlreadyInLibrary > 0)
}

// PromoteWatchLaterItems atomically promotes locally cached Watch-Later items
// into the main Media Library without re-downloading. Works 100% offline even
// when the upstream source has already been deleted or made private.
func (b *Backend) PromoteWatchLaterItems(
	ctx context.Context,
	keys []string,
	opts WatchLaterPromoteOptions,
) (WatchLaterPromoteResult, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterPromoteResult{}, err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return WatchLaterPromoteResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	conflictMode, err := normalizeWatchLaterPromoteConflictMode(opts.ConflictMode)
	if err != nil {
		return WatchLaterPromoteResult{}, err
	}

	cleanKeys := uniqueNonEmptyStrings(keys)
	if len(cleanKeys) == 0 {
		return WatchLaterPromoteResult{}, nil
	}

	endPromote := rt.beginPromote()
	defer endPromote()

	res := WatchLaterPromoteResult{
		Items: make([]WatchLaterPromoteItemResult, 0, len(cleanKeys)),
	}
	for _, key := range cleanKeys {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		itemRes := rt.promoteSingleItem(ctx, key, conflictMode, opts)
		res.Items = append(res.Items, itemRes)
		switch itemRes.Status {
		case "promoted":
			res.Promoted++
			res.TotalBytes += itemRes.Bytes
		case "merged":
			res.Merged++
			res.TotalBytes += itemRes.Bytes
		case "already_in_library":
			res.AlreadyInLibrary++
		case "skipped":
			res.Skipped++
		default:
			res.Failed++
		}
	}

	if b.events != nil {
		if res.Promoted > 0 || res.Merged > 0 {
			b.events.Publish(EventLibraryChanged, "watchlater_promote")
		}
		if res.Promoted > 0 || res.Merged > 0 || res.AlreadyInLibrary > 0 {
			b.events.Publish(EventWatchLaterUpdated, "promote")
		}
	}
	return res, nil
}

func normalizeWatchLaterPromoteConflictMode(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", library.MergeUnion:
		return library.MergeUnion, nil
	case library.MergeKeepLocal:
		return library.MergeKeepLocal, nil
	case library.MergeUseImported:
		return library.MergeUseImported, nil
	case "keep_both":
		return "keep_both", nil
	default:
		return "", &site.Error{
			Kind:    site.ErrKindBadRequest,
			Message: fmt.Sprintf("不支持的合并冲突策略：%s", raw),
		}
	}
}

type wlVerifiedFile struct {
	rel     string
	srcPath string
	bytes   int64
	sha256  string
	isOrig  bool
}

func (rt *watchLaterRuntime) promoteSingleItem(
	ctx context.Context,
	itemKey string,
	conflictMode string,
	opts WatchLaterPromoteOptions,
) WatchLaterPromoteItemResult {
	res := WatchLaterPromoteItemResult{ItemKey: itemKey}

	// Fixed lock order: mainDL -> wlDL (matches onMainLibraryItemSaved).
	unlockMain, err := rt.b.dl.LockItem(ctx, itemKey)
	if err != nil {
		res.Status = "failed"
		res.Error = "获取媒体库锁失败：" + sanitizeWatchLaterError(err.Error())
		return res
	}
	defer unlockMain()

	unlockWL, err := rt.dl.LockItem(ctx, itemKey)
	if err != nil {
		res.Status = "failed"
		res.Error = "获取稍后再看锁失败：" + sanitizeWatchLaterError(err.Error())
		return res
	}
	defer unlockWL()

	wlRow, hasRow, err := rt.store.GetItem(itemKey)
	if err != nil {
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(err.Error())
		return res
	}
	if !hasRow {
		res.Status = "skipped"
		res.Error = "稍后再看中未找到该条目"
		return res
	}

	if rt.hasActiveDownloadForItem(rt.dl, itemKey) || rt.hasActiveDownloadForItem(rt.b.dl, itemKey) {
		res.Status = "failed"
		res.Error = "该条目正在下载中，请等下载完成后再转入媒体库"
		return res
	}

	// Fast path: already referencing a complete item in main Media Library.
	if wlRow.CacheState == WatchLaterCacheLibraryRef {
		refKey := firstNonEmpty(wlRow.LibraryRefKey, itemKey)
		mainMeta, hasMain, mErr := rt.b.lib.GetItem(refKey)
		if mErr != nil {
			res.Status = "failed"
			res.Error = sanitizeWatchLaterError(mErr.Error())
			return res
		}
		if hasMain && mainMeta.Status == "complete" && mainMeta.ItemDir != "" {
			if err := rt.ensureMainDirectCached(mainMeta, opts.Via); err != nil {
				res.Status = "failed"
				res.Error = sanitizeWatchLaterError(err.Error())
				return res
			}
			rt.finalizePromotedWLItem(wlRow, mainMeta.ItemKey, opts, false)
			res.Status = "already_in_library"
			res.LibraryDir = mainMeta.ItemDir
			res.Bytes = mainMeta.TotalBytes
			return res
		}
		res.Status = "failed"
		res.Error = "主媒体库中的引用已失效，请重新缓存后再转入"
		return res
	}

	wlMeta, hasWLMeta, err := rt.libStore.GetItem(itemKey)
	if err != nil {
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(err.Error())
		return res
	}
	if !hasWLMeta || strings.TrimSpace(wlMeta.ItemDir) == "" {
		// Check if main library already has a complete copy anyway.
		if mainMeta, hasMain, mErr := rt.b.lib.GetItem(itemKey); mErr == nil && hasMain && mainMeta.Status == "complete" && mainMeta.ItemDir != "" {
			if err := rt.ensureMainDirectCached(mainMeta, opts.Via); err != nil {
				res.Status = "failed"
				res.Error = sanitizeWatchLaterError(err.Error())
				return res
			}
			rt.finalizePromotedWLItem(wlRow, mainMeta.ItemKey, opts, false)
			res.Status = "already_in_library"
			res.LibraryDir = mainMeta.ItemDir
			res.Bytes = mainMeta.TotalBytes
			return res
		}
		res.Status = "skipped"
		res.Error = "该条目尚未缓存到本地，请等待缓存完成"
		return res
	}
	if wlMeta.Status == "missing_files" || wlMeta.Status == "failed" {
		res.Status = "failed"
		res.Error = "稍后再看本地缓存文件缺失，无法转入媒体库"
		return res
	}

	wlItemDir := filepath.Clean(wlMeta.ItemDir)
	if err := library.RejectDirectoryLinks(wlItemDir); err != nil {
		res.Status = "failed"
		res.Error = "稍后再看缓存目录含符号链接或目录联接"
		return res
	}
	manifestFull, err := library.ResolveItemPath(wlItemDir, rt.libStore.ManifestFileName())
	if err != nil {
		res.Status = "failed"
		res.Error = "稍后再看清单路径无效"
		return res
	}
	if fi, sErr := os.Lstat(manifestFull); sErr != nil || library.IsLinkLike(fi.Mode()) || !fi.Mode().IsRegular() {
		res.Status = "failed"
		res.Error = "稍后再看清单文件缺失或无效"
		return res
	}

	// Verify EVERY registered file (size + streaming SHA-256) strictly offline before touching main library.
	verifiedFiles, digestsByRel, totalBytes, err := verifyWatchLaterSourceFiles(wlItemDir, wlMeta)
	if err != nil {
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(err.Error())
		return res
	}

	// Inspect main Media Library for existing item / dedup / merge.
	mainMeta, hasMain, err := rt.b.lib.GetItem(itemKey)
	if err != nil {
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(err.Error())
		return res
	}
	if hasMain && strings.TrimSpace(mainMeta.ItemDir) != "" {
		return rt.promoteIntoExistingMainItem(wlRow, wlMeta, mainMeta, verifiedFiles, digestsByRel, totalBytes, conflictMode, opts)
	}
	return rt.promoteAsNewMainItem(wlRow, wlMeta, wlItemDir, verifiedFiles, digestsByRel, totalBytes, opts)
}

func (rt *watchLaterRuntime) promoteIntoExistingMainItem(
	wlRow WatchLaterItemDTO,
	wlMeta library.ItemMetadata,
	mainMeta library.ItemMetadata,
	verifiedFiles []wlVerifiedFile,
	digestsByRel map[string]wlVerifiedFile,
	totalBytes int64,
	conflictMode string,
	opts WatchLaterPromoteOptions,
) WatchLaterPromoteItemResult {
	res := WatchLaterPromoteItemResult{ItemKey: wlRow.ItemKey}
	if mainMeta.Status == "recording" {
		res.Status = "failed"
		res.Error = "主媒体库正在录制该条目，请等录制结束后再操作"
		return res
	}
	mainDir := filepath.Clean(mainMeta.ItemDir)
	if err := library.RejectDirectoryLinks(mainDir); err != nil {
		res.Status = "failed"
		res.Error = "主媒体库条目目录含符号链接或目录联接"
		return res
	}

	// Compare every verified WL file against mainDir.
	const (
		relAbsent = iota
		relSame
		relDiffers
	)
	relation := make(map[string]int, len(verifiedFiles))
	allSame := true
	hasDiff := false
	for _, vf := range verifiedFiles {
		low := strings.ToLower(vf.rel)
		dstFull, rErr := library.ResolveItemPath(mainDir, vf.rel)
		if rErr != nil {
			res.Status = "failed"
			res.Error = "主媒体库目标路径不安全：" + vf.rel
			return res
		}
		info, sErr := os.Lstat(dstFull)
		if sErr != nil {
			if os.IsNotExist(sErr) {
				relation[low] = relAbsent
				allSame = false
				continue
			}
			res.Status = "failed"
			res.Error = sanitizeWatchLaterError(sErr.Error())
			return res
		}
		if library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() {
			res.Status = "failed"
			res.Error = "主媒体库目标文件为链接或非普通文件：" + vf.rel
			return res
		}
		if info.Size() == vf.bytes {
			if gotSHA, hErr := hashRegularFileSHA256(dstFull); hErr == nil && strings.EqualFold(gotSHA, vf.sha256) {
				relation[low] = relSame
				continue
			}
		}
		relation[low] = relDiffers
		allSame = false
		hasDiff = true
	}

	if allSame && mainMeta.Status == "complete" {
		if err := rt.ensureMainDirectCached(mainMeta, opts.Via); err != nil {
			res.Status = "failed"
			res.Error = sanitizeWatchLaterError(err.Error())
			return res
		}
		rt.finalizePromotedWLItem(wlRow, mainMeta.ItemKey, opts, true)
		res.Status = "already_in_library"
		res.LibraryDir = mainDir
		res.Bytes = totalBytes
		return res
	}

	effectiveMode := conflictMode
	if conflictMode == "keep_both" && hasDiff {
		if _, aErr := rt.b.lib.ArchiveItemSnapshot(wlRow.ItemKey, rt.clock.Now().UTC()); aErr != nil {
			res.Status = "failed"
			res.Error = "归档主媒体库旧版失败：" + sanitizeWatchLaterError(aErr.Error())
			return res
		}
		effectiveMode = library.MergeUseImported
	} else if conflictMode == "keep_both" {
		effectiveMode = library.MergeUnion
	}

	importedMeta := prepareWatchLaterPromoteMetadata(wlMeta, digestsByRel, opts.Via)
	sameFn := func(rel string) bool {
		return relation[strings.ToLower(cleanRelSlash(rel))] == relSame
	}
	mergedMeta, renames := library.MergeItemMetadata(mainMeta, importedMeta, effectiveMode, sameFn)
	mergedMeta.DirectCached = true
	mergedMeta.ItemDir = mainDir
	if opts.Via != nil && mergedMeta.Via == nil {
		v := *opts.Via
		mergedMeta.Via = &v
	}

	renameOf := make(map[string]string, len(renames))
	for _, r := range renames {
		renameOf[strings.ToLower(cleanRelSlash(r.From))] = cleanRelSlash(r.To)
	}

	type promoteBackupEntry struct {
		live   string
		backup string
	}
	var (
		newlyAddedPaths []string
		backedUp        []promoteBackupEntry
		backupDir       string
		usedHardLink    bool
		placedBytes     int64
	)
	ensureBackupDir := func() (string, error) {
		if backupDir != "" {
			return backupDir, nil
		}
		dir := filepath.Join(mainDir, watchLaterPromoteBackupPrefix+randomShortHex())
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		if err := library.RejectDirectoryLinks(dir); err != nil {
			_ = removePromoteTempTree(mainDir, dir)
			return "", err
		}
		backupDir = dir
		return backupDir, nil
	}
	rollbackAll := func() {
		for _, p := range newlyAddedPaths {
			_ = os.Remove(p)
			_ = os.Remove(p + storage.TempSuffix)
		}
		for i := len(backedUp) - 1; i >= 0; i-- {
			ent := backedUp[i]
			_ = os.Remove(ent.live)
			_ = os.Rename(ent.backup, ent.live)
		}
		if backupDir != "" {
			_ = removePromoteTempTree(mainDir, backupDir)
		}
	}

	for _, vf := range verifiedFiles {
		low := strings.ToLower(vf.rel)
		targetRel := vf.rel
		if renamed, ok := renameOf[low]; ok && renamed != "" {
			targetRel = renamed
		}
		relState := relation[low]
		needPlace := false
		allowOverwrite := false
		switch {
		case renameOf[low] != "":
			needPlace = true
		case relState == relAbsent:
			needPlace = true
		case relState == relDiffers && effectiveMode == library.MergeUseImported:
			needPlace = true
			allowOverwrite = true
		}
		if !needPlace {
			continue
		}
		dstFull, rErr := library.ResolveItemPath(mainDir, targetRel)
		if rErr != nil {
			rollbackAll()
			res.Status = "failed"
			res.Error = "目标文件路径不安全：" + targetRel
			return res
		}
		if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
			rollbackAll()
			res.Status = "failed"
			res.Error = sanitizeWatchLaterError(err.Error())
			return res
		}
		if err := library.RejectDirectoryLinks(filepath.Dir(dstFull)); err != nil {
			rollbackAll()
			res.Status = "failed"
			res.Error = "目标父目录含符号链接或目录联接"
			return res
		}
		if allowOverwrite {
			if _, statErr := os.Lstat(dstFull); statErr == nil {
				bDir, bErr := ensureBackupDir()
				if bErr != nil {
					rollbackAll()
					res.Status = "failed"
					res.Error = "创建主媒体库替换备份目录失败：" + sanitizeWatchLaterError(bErr.Error())
					return res
				}
				bakFull, rErr := library.ResolveItemPath(bDir, targetRel)
				if rErr != nil {
					rollbackAll()
					res.Status = "failed"
					res.Error = "备份路径无效：" + targetRel
					return res
				}
				if err := os.MkdirAll(filepath.Dir(bakFull), 0o700); err != nil {
					rollbackAll()
					res.Status = "failed"
					res.Error = sanitizeWatchLaterError(err.Error())
					return res
				}
				if err := os.Rename(dstFull, bakFull); err != nil {
					rollbackAll()
					res.Status = "failed"
					res.Error = "备份主媒体库旧文件失败：" + sanitizeWatchLaterError(err.Error())
					return res
				}
				backedUp = append(backedUp, promoteBackupEntry{live: dstFull, backup: bakFull})
			}
		}
		hl, pErr := placeVerifiedFile(vf.srcPath, dstFull, vf.sha256, false)
		if pErr != nil {
			rollbackAll()
			res.Status = "failed"
			res.Error = sanitizeWatchLaterError(pErr.Error())
			return res
		}
		newlyAddedPaths = append(newlyAddedPaths, dstFull)
		if hl {
			usedHardLink = true
		}
		placedBytes += vf.bytes
	}

	if hErr := runTestPromoteBeforeSaveHook(wlRow.ItemKey); hErr != nil {
		rollbackAll()
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(hErr.Error())
		return res
	}

	saved, err := rt.b.lib.SaveItem(mainDir, mergedMeta)
	if err != nil {
		rollbackAll()
		res.Status = "failed"
		res.Error = "写入主媒体库清单失败：" + sanitizeWatchLaterError(err.Error())
		return res
	}
	if backupDir != "" {
		_ = removePromoteTempTree(mainDir, backupDir)
	}

	// ONLY AFTER b.lib.SaveItem succeeds: update wl_items and clean Watch-Later copy.
	rt.finalizePromotedWLItem(wlRow, saved.ItemKey, opts, true)
	res.Status = "merged"
	res.LibraryDir = saved.ItemDir
	res.HardLinked = usedHardLink
	if placedBytes > 0 {
		res.Bytes = placedBytes
	} else {
		res.Bytes = totalBytes
	}
	return res
}

func (rt *watchLaterRuntime) promoteAsNewMainItem(
	wlRow WatchLaterItemDTO,
	wlMeta library.ItemMetadata,
	wlItemDir string,
	verifiedFiles []wlVerifiedFile,
	digestsByRel map[string]wlVerifiedFile,
	totalBytes int64,
	opts WatchLaterPromoteOptions,
) WatchLaterPromoteItemResult {
	res := WatchLaterPromoteItemResult{ItemKey: wlRow.ItemKey}

	targetDir, err := rt.resolveMainLibraryTargetDir(wlMeta, wlItemDir)
	if err != nil {
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(err.Error())
		return res
	}
	parentDir := filepath.Dir(targetDir)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(err.Error())
		return res
	}
	if err := library.RejectDirectoryLinks(parentDir); err != nil {
		res.Status = "failed"
		res.Error = "主媒体库父目录含符号链接或目录联接"
		return res
	}

	stageDir := filepath.Join(parentDir, watchLaterPromoteStagePrefix+randomShortHex())
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(err.Error())
		return res
	}
	if err := library.RejectDirectoryLinks(stageDir); err != nil {
		_ = removePromoteStageTree(parentDir, stageDir)
		res.Status = "failed"
		res.Error = "暂存目录含符号链接或目录联接"
		return res
	}

	var (
		usedHardLink bool
		stagedRels   []string
	)
	for _, vf := range verifiedFiles {
		dstStage, rErr := library.ResolveItemPath(stageDir, vf.rel)
		if rErr != nil {
			_ = removePromoteStageTree(parentDir, stageDir)
			res.Status = "failed"
			res.Error = "暂存路径不安全：" + vf.rel
			return res
		}
		if err := os.MkdirAll(filepath.Dir(dstStage), 0o700); err != nil {
			_ = removePromoteStageTree(parentDir, stageDir)
			res.Status = "failed"
			res.Error = sanitizeWatchLaterError(err.Error())
			return res
		}
		if err := library.RejectDirectoryLinks(filepath.Dir(dstStage)); err != nil {
			_ = removePromoteStageTree(parentDir, stageDir)
			res.Status = "failed"
			res.Error = "暂存子目录含符号链接或目录联接"
			return res
		}
		hl, pErr := placeVerifiedFile(vf.srcPath, dstStage, vf.sha256, false)
		if pErr != nil {
			_ = removePromoteStageTree(parentDir, stageDir)
			res.Status = "failed"
			res.Error = sanitizeWatchLaterError(pErr.Error())
			return res
		}
		if hl {
			usedHardLink = true
		}
		stagedRels = append(stagedRels, vf.rel)
	}

	var (
		createdTargetDir bool
		movedFiles       []string
	)
	if _, statErr := os.Lstat(targetDir); os.IsNotExist(statErr) {
		if err := os.Rename(stageDir, targetDir); err != nil {
			_ = removePromoteStageTree(parentDir, stageDir)
			res.Status = "failed"
			res.Error = "原子移入主媒体库目录失败：" + sanitizeWatchLaterError(err.Error())
			return res
		}
		createdTargetDir = true
	} else if statErr == nil {
		if err := library.RejectDirectoryLinks(targetDir); err != nil {
			_ = removePromoteStageTree(parentDir, stageDir)
			res.Status = "failed"
			res.Error = "目标目录含符号链接或目录联接"
			return res
		}
		// Refuse to pollute or overwrite a directory that already holds a foreign or corrupt item.json.
		if err := verifyExistingTargetDirSafeForPromote(targetDir, wlRow.ItemKey, stagedRels); err != nil {
			_ = removePromoteStageTree(parentDir, stageDir)
			res.Status = "failed"
			res.Error = sanitizeWatchLaterError(err.Error())
			return res
		}
		for _, rel := range stagedRels {
			srcS, err1 := library.ResolveItemPath(stageDir, rel)
			dstT, err2 := library.ResolveItemPath(targetDir, rel)
			if err1 != nil || err2 != nil {
				rollbackMovedFiles(movedFiles, targetDir, false)
				_ = removePromoteStageTree(parentDir, stageDir)
				res.Status = "failed"
				res.Error = "移入主媒体库路径无效：" + rel
				return res
			}
			if err := os.MkdirAll(filepath.Dir(dstT), 0o700); err != nil {
				rollbackMovedFiles(movedFiles, targetDir, false)
				_ = removePromoteStageTree(parentDir, stageDir)
				res.Status = "failed"
				res.Error = sanitizeWatchLaterError(err.Error())
				return res
			}
			if err := library.RejectDirectoryLinks(filepath.Dir(dstT)); err != nil {
				rollbackMovedFiles(movedFiles, targetDir, false)
				_ = removePromoteStageTree(parentDir, stageDir)
				res.Status = "failed"
				res.Error = "目标子目录含符号链接或目录联接"
				return res
			}
			if _, dstErr := os.Lstat(dstT); dstErr == nil {
				rollbackMovedFiles(movedFiles, targetDir, false)
				_ = removePromoteStageTree(parentDir, stageDir)
				res.Status = "failed"
				res.Error = "目标目录已存在同名文件，拒绝覆盖：" + rel
				return res
			} else if !os.IsNotExist(dstErr) {
				rollbackMovedFiles(movedFiles, targetDir, false)
				_ = removePromoteStageTree(parentDir, stageDir)
				res.Status = "failed"
				res.Error = sanitizeWatchLaterError(dstErr.Error())
				return res
			}
			if err := os.Rename(srcS, dstT); err != nil {
				rollbackMovedFiles(movedFiles, targetDir, false)
				_ = removePromoteStageTree(parentDir, stageDir)
				res.Status = "failed"
				res.Error = sanitizeWatchLaterError(err.Error())
				return res
			}
			movedFiles = append(movedFiles, dstT)
		}
		_ = removePromoteStageTree(parentDir, stageDir)
	} else {
		_ = removePromoteStageTree(parentDir, stageDir)
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(statErr.Error())
		return res
	}

	promoteMeta := prepareWatchLaterPromoteMetadata(wlMeta, digestsByRel, opts.Via)
	promoteMeta.DirectCached = true
	promoteMeta.ItemDir = targetDir

	if hErr := runTestPromoteBeforeSaveHook(wlRow.ItemKey); hErr != nil {
		if createdTargetDir {
			for _, rel := range stagedRels {
				if p, rErr := library.ResolveItemPath(targetDir, rel); rErr == nil {
					_ = os.Remove(p)
				}
			}
			removeEmptyDirsChain(targetDir, rt.b.lib.CacheDir())
		} else {
			rollbackMovedFiles(movedFiles, targetDir, false)
		}
		res.Status = "failed"
		res.Error = sanitizeWatchLaterError(hErr.Error())
		return res
	}

	saved, err := rt.b.lib.SaveItem(targetDir, promoteMeta)
	if err != nil {
		if createdTargetDir {
			for _, rel := range stagedRels {
				if p, rErr := library.ResolveItemPath(targetDir, rel); rErr == nil {
					_ = os.Remove(p)
				}
			}
			removeEmptyDirsChain(targetDir, rt.b.lib.CacheDir())
		} else {
			rollbackMovedFiles(movedFiles, targetDir, false)
		}
		res.Status = "failed"
		res.Error = "写入主媒体库清单失败：" + sanitizeWatchLaterError(err.Error())
		return res
	}

	// ONLY AFTER b.lib.SaveItem succeeds: mark Watch-Later state and clean Watch-Later copy.
	rt.finalizePromotedWLItem(wlRow, saved.ItemKey, opts, true)
	res.Status = "promoted"
	res.LibraryDir = saved.ItemDir
	res.HardLinked = usedHardLink
	res.Bytes = totalBytes
	return res
}

func (rt *watchLaterRuntime) ensureMainDirectCached(mainMeta library.ItemMetadata, via *library.ItemVia) error {
	needSave := !mainMeta.DirectCached
	if via != nil && mainMeta.Via == nil {
		v := *via
		mainMeta.Via = &v
		needSave = true
	}
	if !needSave {
		return nil
	}
	mainMeta.DirectCached = true
	_, err := rt.b.lib.SaveItem(mainMeta.ItemDir, mainMeta)
	return err
}

func (rt *watchLaterRuntime) finalizePromotedWLItem(
	wlRow WatchLaterItemDTO,
	mainItemKey string,
	opts WatchLaterPromoteOptions,
	deleteWLCopy bool,
) {
	if opts.shouldRemoveFromWatchLater() {
		_, _, _ = rt.store.UpdateItem(wlRow.ItemKey, func(it *WatchLaterItemDTO) error {
			it.InboxState = WatchLaterInboxPromoted
			it.CacheState = WatchLaterCacheLibraryRef
			it.LibraryRefKey = mainItemKey
			it.SizeBytes = 0
			it.LastError = ""
			return nil
		})
		_ = rt.store.AddDismissed(wlRow.ItemKey, wlRow.Site, wlRow.RawID, wlRow.AltID, WatchLaterInboxPromoted)
	} else {
		_, _, _ = rt.store.UpdateItem(wlRow.ItemKey, func(it *WatchLaterItemDTO) error {
			it.CacheState = WatchLaterCacheLibraryRef
			it.LibraryRefKey = mainItemKey
			it.SizeBytes = 0
			it.LastError = ""
			return nil
		})
	}
	if deleteWLCopy && rt.libStore != nil {
		if _, hasWL, _ := rt.libStore.GetItemMetaOnly(wlRow.ItemKey); hasWL {
			_ = rt.libStore.DeleteItem(wlRow.ItemKey, true)
		}
	}
}

func (rt *watchLaterRuntime) resolveMainLibraryTargetDir(wlMeta library.ItemMetadata, wlItemDir string) (string, error) {
	mainRoot := filepath.Clean(rt.b.lib.CacheDir())
	if mainRoot == "" || mainRoot == "." {
		return "", errors.New("主媒体库缓存目录未配置")
	}

	if rel, ok := rt.libStore.RelativeItemDir(wlItemDir); ok && rel != "" {
		rel = cleanRelSlash(rel)
		if rel != "" && !strings.EqualFold(rel, library.WatchLaterRootDirName) &&
			!strings.HasPrefix(strings.ToLower(rel), library.WatchLaterRootDirName+"/") {
			cand, err := library.EnsureWithinRoot(mainRoot, filepath.Join(mainRoot, filepath.FromSlash(rel)))
			if err == nil {
				return cand, nil
			}
		}
	}

	rawID := strings.TrimSpace(wlMeta.RawID)
	if rawID == "" {
		rawID = library.NormalizeRawID(wlMeta.Kind, wlMeta.ID)
	}
	if wlMeta.Site == string(site.Weibo) && wlMeta.Kind == "video" {
		rawID = strings.ReplaceAll(rawID, ":", "_")
	}
	if err := library.ValidateSafeIDSegment(rawID); err != nil {
		return "", err
	}

	switch wlMeta.Site {
	case string(site.Douyin):
		return library.DouyinWorkDir(mainRoot, wlMeta.Author.UID, rawID)
	case string(site.Weibo):
		return library.WeiboPostDir(mainRoot, wlMeta.Author.UID, rawID, false)
	case string(site.X):
		return library.XPostDir(mainRoot, wlMeta.Author.UID, rawID, false)
	default:
		authorSeg := strings.TrimSpace(wlMeta.Author.UID)
		if authorSeg == "" && wlMeta.Author.Mid > 0 {
			authorSeg = strconv.FormatInt(wlMeta.Author.Mid, 10)
		}
		if authorSeg == "" {
			authorSeg = "unknown"
		}
		if err := library.ValidateSafeIDSegment(authorSeg); err != nil {
			authorSeg = "unknown"
		}
		kindDir := "videos"
		if wlMeta.Kind == "dynamic" {
			kindDir = "dynamics"
		}
		return library.EnsureWithinRoot(mainRoot, filepath.Join(mainRoot, "bilibili", authorSeg, kindDir, rawID))
	}
}

func verifyWatchLaterSourceFiles(
	wlItemDir string,
	wlMeta library.ItemMetadata,
) ([]wlVerifiedFile, map[string]wlVerifiedFile, int64, error) {
	regFiles := library.RegisteredFiles(wlMeta)
	hasOrig := false
	for _, mf := range regFiles {
		if strings.EqualFold(mf.Path, "orig.json") {
			hasOrig = true
			break
		}
	}
	if !hasOrig {
		if origPath, rErr := library.ResolveItemPath(wlItemDir, "orig.json"); rErr == nil {
			if info, sErr := os.Lstat(origPath); sErr == nil && !library.IsLinkLike(info.Mode()) && info.Mode().IsRegular() && info.Size() > 0 {
				regFiles = append(regFiles, library.ManifestFile{Path: "orig.json", Role: "snapshot", Bytes: info.Size()})
			}
		}
	}

	verified := make([]wlVerifiedFile, 0, len(regFiles))
	byRel := make(map[string]wlVerifiedFile, len(regFiles))
	var totalBytes int64
	for _, mf := range regFiles {
		rel := cleanRelSlash(mf.Path)
		if rel == "" {
			continue
		}
		srcFull, err := library.ResolveItemPath(wlItemDir, rel)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("源文件安全路径校验失败 (%s): %w", rel, err)
		}
		info, err := os.Lstat(srcFull)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("本地缓存文件缺失 (%s): %w", rel, err)
		}
		if library.IsLinkLike(info.Mode()) || !info.Mode().IsRegular() || info.Size() <= 0 {
			return nil, nil, 0, fmt.Errorf("本地缓存文件无效 (%s)", rel)
		}
		if mf.Bytes > 0 && info.Size() != mf.Bytes {
			return nil, nil, 0, fmt.Errorf("本地缓存文件大小与清单不一致 (%s)", rel)
		}
		gotSHA, err := hashRegularFileSHA256(srcFull)
		if err != nil {
			return nil, nil, 0, fmt.Errorf("计算本地文件校验和失败 (%s): %w", rel, err)
		}
		if mf.SHA256 != "" && !strings.EqualFold(gotSHA, mf.SHA256) {
			return nil, nil, 0, fmt.Errorf("本地缓存文件 SHA-256 校验失败 (%s)", rel)
		}
		vf := wlVerifiedFile{
			rel:     rel,
			srcPath: srcFull,
			bytes:   info.Size(),
			sha256:  gotSHA,
			isOrig:  strings.EqualFold(rel, "orig.json"),
		}
		verified = append(verified, vf)
		byRel[strings.ToLower(rel)] = vf
		totalBytes += info.Size()
	}
	return verified, byRel, totalBytes, nil
}

func prepareWatchLaterPromoteMetadata(
	wlMeta library.ItemMetadata,
	digestsByRel map[string]wlVerifiedFile,
	via *library.ItemVia,
) library.ItemMetadata {
	out := wlMeta
	out.Media = append([]library.MediaFile(nil), wlMeta.Media...)
	for i := range out.Media {
		low := strings.ToLower(cleanRelSlash(out.Media[i].Path))
		if vf, ok := digestsByRel[low]; ok {
			out.Media[i].Bytes = vf.bytes
			if out.Media[i].SHA256 == "" {
				out.Media[i].SHA256 = vf.sha256
			}
		}
	}
	out.DirectCached = true
	if via != nil && out.Via == nil {
		v := *via
		out.Via = &v
	}
	return out
}

// placeVerifiedFile transfers srcFull to dstFull using same-volume os.Link first
// (zero-copy instant on NTFS), falling back to streaming .part copy + SHA-256
// verification + fsync + atomic rename across volumes or unsupported filesystems.
func placeVerifiedFile(srcFull, dstFull, wantSHA string, allowOverwrite bool) (bool, error) {
	if !allowOverwrite {
		if err := os.Link(srcFull, dstFull); err == nil {
			return true, nil
		}
	} else {
		tmpLink := dstFull + ".trace-link-" + randomShortHex()
		if err := os.Link(srcFull, tmpLink); err == nil {
			if rErr := os.Rename(tmpLink, dstFull); rErr == nil {
				return true, nil
			}
			_ = os.Remove(tmpLink)
		}
	}

	// Cross-volume or link-unsupported fallback: stream copy -> .part -> verify SHA-256 -> fsync -> atomic rename.
	in, err := os.Open(srcFull)
	if err != nil {
		return false, err
	}
	defer in.Close()

	partPath := dstFull + storage.TempSuffix
	_ = os.Remove(partPath)
	out, err := os.OpenFile(partPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false, err
	}
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(partPath)
	}

	h := sha256.New()
	written, err := io.CopyBuffer(io.MultiWriter(out, h), in, make([]byte, 1<<20))
	if err != nil {
		cleanup()
		return false, err
	}
	if written <= 0 {
		cleanup()
		return false, fmt.Errorf("复制后的文件为空 (%s)", filepath.Base(dstFull))
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return false, err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(partPath)
		return false, err
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(partPath)
		return false, fmt.Errorf("跨卷复制后 SHA-256 校验不一致 (%s)", filepath.Base(dstFull))
	}
	if err := os.Rename(partPath, dstFull); err != nil {
		_ = os.Remove(partPath)
		return false, err
	}
	return false, nil
}

func hashRegularFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.CopyBuffer(h, f, make([]byte, 1<<20)); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func (rt *watchLaterRuntime) hasActiveDownloadForItem(mgr *download.Manager, itemKey string) bool {
	if mgr == nil || strings.TrimSpace(itemKey) == "" {
		return false
	}
	tasks, err := mgr.ListNonTerminalTasks()
	if err != nil {
		return false
	}
	for _, t := range tasks {
		if t.Status != "running" {
			continue
		}
		tKey := strings.TrimSpace(t.ItemKey)
		if tKey == "" {
			tKey = library.CanonicalItemKey(t.Site, t.Kind, t.TargetID)
		}
		if strings.EqualFold(tKey, itemKey) {
			return true
		}
	}
	return false
}

func cleanRelSlash(p string) string {
	p = strings.TrimSpace(filepath.ToSlash(p))
	if p == "" {
		return ""
	}
	return filepath.ToSlash(filepath.Clean(filepath.FromSlash(p)))
}

func randomShortHex() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return "promote"
}

func verifyExistingTargetDirSafeForPromote(targetDir, wantItemKey string, stagedRels []string) error {
	manifestPath, err := library.ResolveItemPath(targetDir, library.DefaultManifestFileName)
	if err != nil {
		return errors.New("目标目录清单路径不安全")
	}
	if fi, sErr := os.Lstat(manifestPath); sErr == nil {
		if library.IsLinkLike(fi.Mode()) || !fi.Mode().IsRegular() {
			return errors.New("目标目录清单为符号链接或非普通文件，拒绝覆盖")
		}
		raw, rErr := os.ReadFile(manifestPath)
		if rErr != nil {
			return fmt.Errorf("目标目录已存在无法读取的清单，拒绝覆盖: %w", rErr)
		}
		var existing library.ItemMetadata
		if uErr := json.Unmarshal(raw, &existing); uErr != nil {
			return errors.New("目标目录已存在损坏的 item.json，拒绝覆盖")
		}
		existingKey := strings.TrimSpace(existing.ItemKey)
		if existingKey == "" && existing.Site != "" && existing.Kind != "" {
			rawID := strings.TrimSpace(existing.RawID)
			if rawID == "" {
				rawID = library.NormalizeRawID(existing.Kind, existing.ID)
			}
			existingKey = library.CanonicalItemKey(existing.Site, existing.Kind, rawID)
		}
		if !strings.EqualFold(existingKey, wantItemKey) {
			return fmt.Errorf("目标目录已存在其他条目的清单 (%s)，拒绝覆盖", existingKey)
		}
	} else if !os.IsNotExist(sErr) {
		return sErr
	}

	for _, rel := range stagedRels {
		dstT, rErr := library.ResolveItemPath(targetDir, rel)
		if rErr != nil {
			return fmt.Errorf("目标文件路径不安全 (%s): %w", rel, rErr)
		}
		if err := library.RejectDirectoryLinks(filepath.Dir(dstT)); err != nil {
			return fmt.Errorf("目标子目录含符号链接或目录联接 (%s)", rel)
		}
		if _, sErr := os.Lstat(dstT); sErr == nil {
			return fmt.Errorf("目标目录已存在同名文件或链接，拒绝覆盖 (%s)", rel)
		} else if !os.IsNotExist(sErr) {
			return sErr
		}
	}
	return nil
}

func removePromoteStageTree(parentDir, stageDir string) error {
	return removePromoteTempTree(parentDir, stageDir)
}

// removePromoteTempTree safely removes a ".trace-promote-*" or ".trace-promote-bak-*"
// temporary staging/backup directory inside parentDir without calling os.RemoveAll (INV-08/09).
func removePromoteTempTree(parentDir, subDir string) error {
	parentDir = filepath.Clean(parentDir)
	subDir = filepath.Clean(subDir)
	base := filepath.Base(subDir)
	if !strings.HasPrefix(base, watchLaterPromoteStagePrefix) && !strings.HasPrefix(base, watchLaterPromoteBackupPrefix) {
		return fmt.Errorf("refusing to clean non-promote directory %q", base)
	}
	if _, err := library.EnsureWithinRoot(parentDir, subDir); err != nil || samePath(parentDir, subDir) {
		return fmt.Errorf("promote temp directory escapes parent")
	}
	info, err := os.Lstat(subDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if library.IsLinkLike(info.Mode()) || !info.IsDir() {
		return fmt.Errorf("promote temp directory is not a regular directory")
	}
	if err := library.RejectDirectoryLinks(subDir); err != nil {
		return err
	}
	var dirs []string
	walkErr := filepath.WalkDir(subDir, func(path string, d os.DirEntry, wErr error) error {
		if wErr != nil {
			if os.IsNotExist(wErr) {
				return nil
			}
			return wErr
		}
		if library.IsLinkLike(d.Type()) {
			return fmt.Errorf("link detected inside promote temp directory")
		}
		if d.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		return os.Remove(path)
	})
	if walkErr != nil {
		return walkErr
	}
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		if err := os.Remove(d); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

func rollbackMovedFiles(files []string, targetDir string, removeDir bool) {
	for _, f := range files {
		_ = os.Remove(f)
	}
	if removeDir {
		removeEmptyDirsChain(targetDir, filepath.Dir(targetDir))
	}
}

func removeEmptyDirsChain(dir, stopAt string) {
	dir = filepath.Clean(dir)
	stopAt = filepath.Clean(stopAt)
	var subDirs []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			subDirs = append(subDirs, path)
		}
		return nil
	})
	sort.Slice(subDirs, func(i, j int) bool { return len(subDirs[i]) > len(subDirs[j]) })
	for _, d := range subDirs {
		_ = os.Remove(d)
	}
	for cur := dir; cur != "" && !samePath(cur, stopAt); cur = filepath.Dir(cur) {
		if err := os.Remove(cur); err != nil {
			break
		}
		if filepath.Dir(cur) == cur {
			break
		}
	}
}
