package download

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/storage"
)

// ConflictStageDirName returns the bounded, validated conflict stage directory
// name ".trace-conflict-stage-<conflictID>-<fp8>" for a conflict record.
func ConflictStageDirName(conflictID, remoteFingerprint string) (string, error) {
	safeID := sanitizeStageToken(conflictID, 48)
	if safeID == "" {
		safeID = "item"
	}
	fpHex := sanitizeStageHexToken(remoteFingerprint, 8)
	if len(fpHex) < 8 {
		sum := sha256.Sum256([]byte(strings.TrimSpace(conflictID) + "|" + strings.TrimSpace(remoteFingerprint)))
		fpHex = hex.EncodeToString(sum[:])[:8]
	}
	name := library.ConflictStageDirPrefix + safeID + "-" + fpHex
	validName, err := library.ValidateConflictStageDirName(name)
	if err != nil {
		return "", err
	}
	return validName, nil
}

func sanitizeStageToken(raw string, maxLen int) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(raw) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' || r == '-':
			b.WriteRune(r)
		}
		if maxLen > 0 && b.Len() >= maxLen {
			break
		}
	}
	return b.String()
}

func sanitizeStageHexToken(raw string, maxLen int) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
		if maxLen > 0 && b.Len() >= maxLen {
			break
		}
	}
	return b.String()
}

func conflictItemLockKey(siteID site.ID, kind, targetID string) string {
	tid := strings.TrimSpace(targetID)
	switch siteID {
	case site.Bilibili:
		if strings.EqualFold(strings.TrimSpace(kind), "dynamic") {
			return "dynamic:" + tid
		}
		return tid
	case site.Douyin:
		return "douyin:" + tid
	case site.Weibo:
		return "weibo:" + strings.ReplaceAll(tid, ":", "_")
	case site.X:
		return "x:" + tid
	default:
		return library.CanonicalItemKey(string(siteID), kind, tid)
	}
}

// ReadConflictStageManifest reads and validates "<itemDir>/<stageDirName>/stage-manifest.json".
func ReadConflictStageManifest(itemDir, stageDirName string) (ConflictStageManifest, error) {
	stageDir, err := library.ResolveConflictStageDir(itemDir, stageDirName)
	if err != nil {
		return ConflictStageManifest{}, err
	}
	manifestPath, err := library.ResolveItemPath(stageDir, ConflictStageManifestFile)
	if err != nil {
		return ConflictStageManifest{}, err
	}
	info, err := os.Lstat(manifestPath)
	if err != nil {
		return ConflictStageManifest{}, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return ConflictStageManifest{}, fmt.Errorf("download: 暂存清单文件无效")
	}
	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		return ConflictStageManifest{}, err
	}
	var manifest ConflictStageManifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return ConflictStageManifest{}, fmt.Errorf("download: 解析暂存清单失败: %w", err)
	}
	if manifest.Version != ConflictStageManifestVer {
		return ConflictStageManifest{}, fmt.Errorf("download: 不支持的暂存清单版本 %d", manifest.Version)
	}
	switch manifest.Status {
	case ConflictStageStatusReady, ConflictStageStatusPartial:
	default:
		return ConflictStageManifest{}, fmt.Errorf("download: 无效的暂存状态 %q", manifest.Status)
	}
	manifest.Meta.ItemDir = ""
	library.SanitizeItemMetadata(&manifest.Meta)
	for i := range manifest.LinkedVideos {
		manifest.LinkedVideos[i].Meta.ItemDir = ""
		library.SanitizeItemMetadata(&manifest.LinkedVideos[i].Meta)
	}
	return manifest, nil
}

func collectStagedManifestFiles(stageDir string, meta library.ItemMetadata) []library.ManifestFile {
	files := library.RegisteredFiles(meta)
	hasOrig := false
	for _, mf := range files {
		if strings.EqualFold(filepath.ToSlash(strings.TrimSpace(mf.Path)), "orig.json") {
			hasOrig = true
			break
		}
	}
	if !hasOrig {
		if snapPath, err := stagedFullPath(stageDir, "orig.json"); err == nil {
			if info, sErr := os.Lstat(snapPath); sErr == nil && info.Mode().IsRegular() && info.Size() > 0 {
				files = append(files, library.ManifestFile{Path: "orig.json", Role: "snapshot"})
			}
		}
	}
	return files
}

func verifyStagedFilesInDir(stageDir string, meta library.ItemMetadata) (int, int64, error) {
	if err := library.RejectDirectoryLinks(stageDir); err != nil {
		return 0, 0, err
	}
	files := collectStagedManifestFiles(stageDir, meta)
	var fileCount int
	var totalBytes int64
	for _, mf := range files {
		sFull, err := stagedFullPath(stageDir, mf.Path)
		if err != nil {
			return 0, 0, err
		}
		if err := library.RejectDirectoryLinks(filepath.Dir(sFull)); err != nil {
			return 0, 0, err
		}
		info, err := os.Lstat(sFull)
		if err != nil {
			return 0, 0, fmt.Errorf("download: 暂存文件缺失 (%s): %w", mf.Path, err)
		}
		if !info.Mode().IsRegular() || info.Size() <= 0 {
			return 0, 0, fmt.Errorf("download: 暂存文件无效 (%s)", mf.Path)
		}
		shaHex, actualSize, err := hashFileSHA256(sFull)
		if err != nil {
			return 0, 0, err
		}
		if mf.Bytes > 0 && actualSize != mf.Bytes {
			return 0, 0, fmt.Errorf("download: 暂存文件大小不一致 (%s)", mf.Path)
		}
		if mf.SHA256 != "" && !strings.EqualFold(shaHex, mf.SHA256) {
			return 0, 0, fmt.Errorf("download: 暂存文件哈希不一致 (%s)", mf.Path)
		}
		fileCount++
		totalBytes += actualSize
	}
	return fileCount, totalBytes, nil
}

// VerifyConflictStage performs full 100% SHA-256 verification of a persistent
// conflict stage directory ("<itemDir>/<stageDirName>/") and any staged linked
// Bilibili videos under "<stageDir>/linked/<bvid>/".
func VerifyConflictStage(itemDir, stageDirName, expectedFingerprint string) (ConflictStageManifest, int, int64, error) {
	stageDir, err := library.ResolveConflictStageDir(itemDir, stageDirName)
	if err != nil {
		return ConflictStageManifest{}, 0, 0, err
	}
	manifest, err := ReadConflictStageManifest(itemDir, stageDirName)
	if err != nil {
		return ConflictStageManifest{}, 0, 0, err
	}
	if wantFP := strings.TrimSpace(expectedFingerprint); wantFP != "" && !strings.EqualFold(strings.TrimSpace(manifest.RemoteFingerprint), wantFP) {
		return ConflictStageManifest{}, 0, 0, fmt.Errorf("download: 暂存版本指纹不匹配")
	}

	fileCount, totalBytes, err := verifyStagedFilesInDir(stageDir, manifest.Meta)
	if err != nil {
		return ConflictStageManifest{}, 0, 0, err
	}

	for _, lv := range manifest.LinkedVideos {
		if lv.AlreadyIn {
			continue
		}
		subDir := strings.TrimSpace(filepath.ToSlash(lv.SubDir))
		if !strings.HasPrefix(subDir, "linked/") {
			return ConflictStageManifest{}, 0, 0, fmt.Errorf("download: 无效的关联视频暂存子目录")
		}
		lvStageDir, err := library.ResolveItemPath(stageDir, subDir)
		if err != nil {
			return ConflictStageManifest{}, 0, 0, err
		}
		lvCount, lvBytes, err := verifyStagedFilesInDir(lvStageDir, lv.Meta)
		if err != nil {
			return ConflictStageManifest{}, 0, 0, err
		}
		fileCount += lvCount
		totalBytes += lvBytes
	}

	return manifest, fileCount, totalBytes, nil
}

// ResolveConflictStageMediaPath resolves a whitelisted media relative path
// inside "<itemDir>/<stageDirName>/" to its regular "<rel>.part" file on disk.
// Only paths registered in manifest.Meta.Media (or staged LinkedVideos' Media
// prefixed by "<lv.SubDir>/") are permitted.
func ResolveConflictStageMediaPath(itemDir, stageDirName, relPath string) (string, error) {
	relPath = strings.TrimSpace(filepath.ToSlash(relPath))
	if relPath == "" {
		return "", fmt.Errorf("download: 暂存媒体路径为空")
	}
	stageDir, err := library.ResolveConflictStageDir(itemDir, stageDirName)
	if err != nil {
		return "", err
	}
	manifest, err := ReadConflictStageManifest(itemDir, stageDirName)
	if err != nil {
		return "", err
	}

	var targetDir string
	var matchedRel string
	lowerRel := strings.ToLower(relPath)

	for _, mf := range manifest.Meta.Media {
		p := filepath.ToSlash(strings.TrimSpace(mf.Path))
		if p != "" && strings.ToLower(p) == lowerRel {
			targetDir = stageDir
			matchedRel = p
			break
		}
	}
	if matchedRel == "" && strings.HasPrefix(lowerRel, "linked/") {
		for _, lv := range manifest.LinkedVideos {
			if lv.AlreadyIn {
				continue
			}
			subDir := filepath.ToSlash(strings.TrimSpace(lv.SubDir))
			if subDir == "" || !strings.HasPrefix(subDir, "linked/") {
				continue
			}
			prefix := strings.ToLower(subDir) + "/"
			if !strings.HasPrefix(lowerRel, prefix) {
				continue
			}
			innerLower := strings.TrimPrefix(lowerRel, prefix)
			for _, mf := range lv.Meta.Media {
				p := filepath.ToSlash(strings.TrimSpace(mf.Path))
				if p != "" && strings.ToLower(p) == innerLower {
					resolvedSub, sErr := library.ResolveItemPath(stageDir, subDir)
					if sErr != nil {
						return "", sErr
					}
					targetDir = resolvedSub
					matchedRel = p
					break
				}
			}
			if matchedRel != "" {
				break
			}
		}
	}
	if matchedRel == "" || targetDir == "" {
		return "", fmt.Errorf("download: 未登记的暂存媒体路径")
	}

	full, err := stagedFullPath(targetDir, matchedRel)
	if err != nil {
		return "", err
	}
	if _, err := library.EnsureWithinRoot(stageDir, full); err != nil {
		return "", err
	}
	if err := library.RejectDirectoryLinks(filepath.Dir(full)); err != nil {
		return "", err
	}
	info, err := os.Lstat(full)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 {
		return "", fmt.Errorf("download: 暂存媒体文件无效")
	}
	return full, nil
}

// StageConflictSnapshot pre-caches a conflict's remote V2 snapshot into
// "<itemDir>/.trace-conflict-stage-<conflictID>-<fp8>/" without mutating V1's
// live files, item.json, library.db, or download_tasks (DEC-108).
func (m *Manager) StageConflictSnapshot(ctx context.Context, req ConflictStageRequest) (ConflictStageResult, error) {
	if m == nil || m.lib == nil {
		return ConflictStageResult{}, fmt.Errorf("download: 管理器未初始化")
	}
	if m.isMigrationBlocked() {
		return ConflictStageResult{}, errCacheMigrationBlocked
	}
	if err := ctx.Err(); err != nil {
		return ConflictStageResult{}, err
	}

	itemKey := strings.TrimSpace(req.ItemKey)
	if itemKey == "" && req.Site != "" && req.TargetID != "" {
		itemKey = library.CanonicalItemKey(string(req.Site), req.Kind, req.TargetID)
	}
	localMeta, exists, err := m.fetchExistingAnyKind(itemKey)
	if err != nil {
		return ConflictStageResult{}, err
	}
	if !exists || strings.TrimSpace(localMeta.ItemDir) == "" {
		return ConflictStageResult{}, fmt.Errorf("download: 本地已缓存条目不存在")
	}

	siteID := req.Site
	if siteID == "" {
		siteID = site.ID(strings.TrimSpace(localMeta.Site))
	}
	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		kind = strings.TrimSpace(localMeta.Kind)
	}
	targetID := strings.TrimSpace(req.TargetID)
	if targetID == "" {
		targetID = library.NormalizeRawID(kind, localMeta.ID)
	}
	if siteID == "" || targetID == "" {
		return ConflictStageResult{}, fmt.Errorf("download: 冲突暂存缺少有效站点或目标标识")
	}

	unlock, err := m.lockItem(ctx, conflictItemLockKey(siteID, kind, targetID))
	if err != nil {
		return ConflictStageResult{}, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return ConflictStageResult{}, err
	}

	// Re-read V1 under lock and recover any interrupted swap first.
	localMeta, exists, err = m.fetchExistingAnyKind(firstNonEmptyStr(localMeta.ItemKey, itemKey))
	if err != nil {
		return ConflictStageResult{}, err
	}
	if !exists || strings.TrimSpace(localMeta.ItemDir) == "" {
		return ConflictStageResult{}, fmt.Errorf("download: 本地已缓存条目不存在")
	}
	_, _ = m.recoverItemSwapLocked(localMeta.ItemDir, localMeta)
	localMeta, exists, err = m.fetchExistingAnyKind(localMeta.ItemKey)
	if err != nil || !exists {
		if err != nil {
			return ConflictStageResult{}, err
		}
		return ConflictStageResult{}, fmt.Errorf("download: 本地已缓存条目不存在")
	}

	stageDirName, err := ConflictStageDirName(req.ConflictID, req.RemoteFingerprint)
	if err != nil {
		return ConflictStageResult{}, err
	}
	stageDir := filepath.Join(localMeta.ItemDir, stageDirName)
	if _, err := library.EnsureWithinRoot(localMeta.ItemDir, stageDir); err != nil {
		return ConflictStageResult{}, err
	}
	_ = library.RemoveConflictStageDirSafe(localMeta.ItemDir, stageDir)

	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return ConflictStageResult{}, err
	}
	if err := library.RejectDirectoryLinks(stageDir); err != nil {
		_ = library.RemoveConflictStageDirSafe(localMeta.ItemDir, stageDir)
		return ConflictStageResult{}, err
	}

	untrackStage := m.trackActiveStageDir(stageDir)
	defer untrackStage()

	cleanupOnErr := true
	defer func() {
		if cleanupOnErr {
			_ = library.RemoveConflictStageDirSafe(localMeta.ItemDir, stageDir)
		}
	}()

	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = "auto"
	}
	via := req.Via
	if via == nil && localMeta.Via != nil {
		cp := *localMeta.Via
		via = &cp
	}

	capture := &conflictStageCapture{stageDir: stageDir}
	stageCtx := withConflictStageCapture(WithConflictResolution(ctx, ConflictResolveKeepBoth), capture)

	synTask := Task{
		TaskID:             "",
		Site:               string(siteID),
		Kind:               kind,
		Source:             source,
		TargetID:           targetID,
		Page:               1,
		Title:              localMeta.Title,
		AuthorUID:          localMeta.Author.UID,
		AuthorName:         localMeta.Author.Name,
		AuthorFace:         localMeta.Author.Face,
		CacheLinkedVideos:  true,
		ConflictResolution: ConflictResolveKeepBoth,
		ItemKey:            localMeta.ItemKey,
		ItemDir:            localMeta.ItemDir,
		Via:                via,
	}

	var runErr error
	switch siteID {
	case site.Bilibili:
		if strings.EqualFold(kind, "dynamic") {
			runErr = m.stageBilibiliDynamicConflict(stageCtx, &synTask, localMeta, req.Dynamic)
		} else {
			runErr = m.stageBilibiliVideoConflict(stageCtx, &synTask, localMeta, req.Video)
		}
	case site.Douyin:
		runErr = m.stageDouyinConflict(stageCtx, &synTask, localMeta, req.WorkPlan)
	case site.Weibo:
		runErr = m.stageWeiboConflict(stageCtx, &synTask, localMeta, req.WorkPlan)
	case site.X:
		runErr = m.stageXConflict(stageCtx, &synTask, localMeta, req.WorkPlan)
	default:
		runErr = fmt.Errorf("download: 不支持的站点 %q", siteID)
	}
	if runErr != nil {
		return ConflictStageResult{}, runErr
	}
	if !capture.hasMeta {
		return ConflictStageResult{}, fmt.Errorf("download: 暂存新版未产出有效元数据")
	}

	meta := capture.meta
	if meta.Site == "" {
		meta.Site = string(siteID)
	}
	if meta.Kind == "" {
		meta.Kind = kind
	}
	if meta.ItemKey == "" {
		meta.ItemKey = library.CanonicalItemKey(meta.Site, meta.Kind, library.NormalizeRawID(meta.Kind, meta.ID))
	}
	meta.ItemDir = ""
	library.SanitizeItemMetadata(&meta)

	linked := make([]StagedLinkedVideo, len(capture.linkedVideos))
	anyLinkedPartial := false
	for i, lv := range capture.linkedVideos {
		lv.Meta.ItemDir = ""
		library.SanitizeItemMetadata(&lv.Meta)
		if lv.Status != ConflictStageStatusReady {
			anyLinkedPartial = true
		}
		linked[i] = lv
	}

	status := ConflictStageStatusReady
	if meta.Status == "partial" || len(meta.Missing) > 0 || capture.degraded || anyLinkedPartial {
		status = ConflictStageStatusPartial
	}
	stagedAt := m.nowUTC().Format(time.RFC3339)
	manifest := ConflictStageManifest{
		Version:           ConflictStageManifestVer,
		ConflictID:        strings.TrimSpace(req.ConflictID),
		ItemKey:           localMeta.ItemKey,
		RemoteFingerprint: strings.TrimSpace(req.RemoteFingerprint),
		StagedAt:          stagedAt,
		Status:            status,
		Degraded:          capture.degraded,
		DegradedReason:    sanitizeConflictText(capture.degradedMsg, 200),
		Meta:              meta,
		LinkedVideos:      linked,
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return ConflictStageResult{}, err
	}
	manifestPath, err := library.ResolveItemPath(stageDir, ConflictStageManifestFile)
	if err != nil {
		return ConflictStageResult{}, err
	}
	if err := storage.WriteFileAtomic(manifestPath, manifestBytes, 0o600); err != nil {
		return ConflictStageResult{}, err
	}

	verifiedManifest, fileCount, totalBytes, err := VerifyConflictStage(localMeta.ItemDir, stageDirName, req.RemoteFingerprint)
	if err != nil {
		return ConflictStageResult{}, err
	}

	cleanupOnErr = false
	return ConflictStageResult{
		StageDirName:      stageDirName,
		StagedFingerprint: verifiedManifest.RemoteFingerprint,
		StagedAt:          verifiedManifest.StagedAt,
		Status:            verifiedManifest.Status,
		Degraded:          verifiedManifest.Degraded,
		DegradedReason:    verifiedManifest.DegradedReason,
		MissingCount:      len(verifiedManifest.Meta.Missing),
		FileCount:         fileCount,
		TotalBytes:        totalBytes,
		Manifest:          verifiedManifest,
	}, nil
}

func (m *Manager) stageBilibiliVideoConflict(ctx context.Context, t *Task, localMeta library.ItemMetadata, prefetched *site.VideoDetail) error {
	var detail site.VideoDetail
	if prefetched != nil {
		detail = *prefetched
	} else {
		if m.client == nil {
			return m.requireBiliAuth("download:video")
		}
		var err error
		detail, err = m.client.VideoDetail(ctx, t.TargetID)
		if err != nil {
			if localHasProtectedContent(localMeta) && isDegradedSiteError(err) {
				return wrapRemoteDegraded(err)
			}
			return err
		}
	}
	if detail.IsUpowerLocked() {
		return wrapRemoteDegradedMsg(site.UpowerLockedMessage)
	}
	if len(detail.Pages) == 0 {
		return wrapRemoteDegradedMsg("源站投稿无可用分 P")
	}
	return m.executeBilibiliVideoConflictReplace(ctx, t, detail, localMeta, ConflictResolveKeepBoth, nil)
}

func (m *Manager) stageBilibiliDynamicConflict(ctx context.Context, t *Task, localMeta library.ItemMetadata, prefetched *site.DynamicItem) error {
	var dyn site.DynamicItem
	if prefetched != nil {
		dyn = *prefetched
		// Deep-copy slice headers so dedupe never mutates caller's prefetched copy.
		dyn.Images = append([]site.DynamicMedia(nil), dyn.Images...)
		dyn.Videos = append([]site.DynamicVideoRef(nil), dyn.Videos...)
	} else {
		if m.client == nil {
			return m.requireBiliAuth("download:dynamic")
		}
		var err error
		dyn, err = m.client.DynamicDetail(ctx, t.TargetID)
		if err != nil {
			if localHasProtectedContent(localMeta) && isDegradedSiteError(err) {
				return wrapRemoteDegraded(err)
			}
			return err
		}
	}
	if dyn.Blocked {
		msg := strings.TrimSpace(dyn.BlockedHint)
		if msg == "" {
			msg = "充电专属动态：当前登录账号未开通该 UP 主充电权益，暂不支持缓存"
		}
		blockedErr := &site.Error{
			Site:     site.Bilibili,
			Kind:     site.ErrKindForbidden,
			Endpoint: "/x/polymer/web-dynamic/v1/detail",
			Message:  msg,
		}
		if localHasProtectedContent(localMeta) {
			return wrapRemoteDegraded(blockedErr)
		}
		return blockedErr
	}
	if strings.EqualFold(strings.TrimSpace(dyn.Type), "DYNAMIC_TYPE_LIVE_RCMD") {
		return &site.Error{
			Site:        site.Bilibili,
			Kind:        site.ErrKindUnsupportedLink,
			Unsupported: true,
			Endpoint:    "/x/polymer/web-dynamic/v1/detail",
			Message:     "直播推送动态不支持作为内容缓存",
		}
	}

	forward := dyn.Origin != nil || strings.EqualFold(dyn.Type, "DYNAMIC_TYPE_FORWARD")
	for origin := dyn.Origin; origin != nil; origin = origin.Origin {
		dyn.Images = append(dyn.Images, origin.Images...)
		dyn.Videos = append(dyn.Videos, origin.Videos...)
	}
	dyn.Images = dedupeDynamicImages(dyn.Images)
	dyn.Videos = dedupeDynamicVideos(dyn.Videos)
	t.Title = dyn.Title
	t.Mid = dyn.Author.Mid
	t.AuthorName = dyn.Author.Name
	t.AuthorFace = dyn.Author.Face

	cacheRoot := m.lib.CacheDir()
	authorDir := filepath.Join(cacheRoot, "bilibili", strconv.FormatInt(dyn.Author.Mid, 10))
	var videoRefs []string
	var dynAssets []string
	for _, video := range dyn.Videos {
		if video.BVID != "" {
			videoRefs = append(videoRefs, "video:"+video.BVID)
			if tok := library.SanitizeMediaToken(video.BVID); tok != "" {
				dynAssets = append(dynAssets, tok)
			}
		}
	}
	for _, img := range dyn.Images {
		if tok := cleanBilibiliImageIdentity(img.URL); tok != "" {
			dynAssets = append(dynAssets, tok)
		}
	}
	return m.executeBilibiliDynamicStaged(ctx, t, dyn, localMeta, localMeta.ItemDir, authorDir, cacheRoot, forward, videoRefs, dynAssets, ConflictResolveKeepBoth, true)
}

func (m *Manager) stageLinkedBilibiliVideoForConflict(
	ctx context.Context,
	t *Task,
	dyn site.DynamicItem,
	bvid string,
	stageDir string,
	forward bool,
) (StagedLinkedVideo, error) {
	bvid = strings.TrimSpace(bvid)
	if bvid == "" || strings.ContainsAny(bvid, `/\`) || library.SanitizeFileName(bvid) != bvid {
		return StagedLinkedVideo{}, fmt.Errorf("download: 无效的关联视频 BVID")
	}

	// Fast path: if the linked video is already cached complete with valid media, reuse it directly.
	existing, exists, err := m.lib.GetItem(bvid)
	if err == nil && exists && existing.Status == "complete" && localHasValidMedia(existing) {
		metaCopy := existing
		metaCopy.ItemDir = ""
		library.SanitizeItemMetadata(&metaCopy)
		return StagedLinkedVideo{
			BVID:      bvid,
			ItemKey:   existing.ItemKey,
			Status:    ConflictStageStatusReady,
			Meta:      metaCopy,
			AlreadyIn: true,
		}, nil
	}

	if m.client == nil {
		return StagedLinkedVideo{}, m.requireBiliAuth("download:video")
	}
	detail, err := m.client.VideoDetail(ctx, bvid)
	if err != nil {
		return StagedLinkedVideo{}, err
	}
	if detail.IsUpowerLocked() {
		return StagedLinkedVideo{}, wrapRemoteDegradedMsg(site.UpowerLockedMessage)
	}
	if len(detail.Pages) == 0 {
		return StagedLinkedVideo{}, wrapRemoteDegradedMsg("源站关联视频无可用分 P")
	}

	subRel := "linked/" + bvid
	linkedStageDir, err := library.ResolveItemPath(stageDir, subRel)
	if err != nil {
		return StagedLinkedVideo{}, err
	}
	if err := os.MkdirAll(linkedStageDir, 0o700); err != nil {
		return StagedLinkedVideo{}, err
	}
	if err := library.RejectDirectoryLinks(linkedStageDir); err != nil {
		return StagedLinkedVideo{}, err
	}

	m.mu.Lock()
	cfg := m.dlSettings
	m.mu.Unlock()

	localByCID := make(map[int64]library.VideoPartRecord)
	localMediaByPath := make(map[string]library.MediaFile)
	if exists {
		for _, lp := range existing.Parts {
			if lp.CID > 0 && lp.File != "" && mediaIsValid(existing, lp.File) {
				localByCID[lp.CID] = lp
			}
		}
		for _, mf := range existing.Media {
			localMediaByPath[mf.Path] = mf
		}
	}

	var v2Media []library.MediaFile
	var v2Parts []library.VideoPartRecord
	var v2Missing []library.MissingRecord
	expectedPages := make([]int, 0, len(detail.Pages))
	for _, vp := range detail.Pages {
		expectedPages = append(expectedPages, vp.Page)
	}

	if cfg.SaveCover && detail.Cover != "" {
		coverURL := site.NormalizeBilibiliImageURL(detail.Cover)
		guessedExt := guessImageExt(coverURL)
		coverRel := "cover" + guessedExt
		isGIFSlot := strings.EqualFold(guessedExt, ".gif")
		stageTask := cloneStageSubtask(t, linkedStageDir)
		savedCover, cErr := m.downloadBilibiliImageStaged(ctx, &stageTask, linkedStageDir, existing, false, "cover", coverRel, coverURL, 0, 0, isGIFSlot)
		if cErr == nil && savedCover != nil {
			v2Media = append(v2Media, *savedCover)
		} else if isStopError(cErr) || isStorageError(cErr) || ctx.Err() != nil {
			return StagedLinkedVideo{}, cErr
		} else {
			v2Missing = append(v2Missing, library.MissingRecord{Item: "cover", Reason: "封面保存失败 (" + site.KindOf(cErr) + ")"})
		}
	}

	opts := site.PlaySelectionOptions{
		PreferredCodec:      cfg.PreferredVideoCodec,
		CodecOrder:          cfg.CodecOrder,
		PreferLosslessAudio: cfg.PreferLosslessAudio,
		PreferDolbyAudio:    cfg.PreferDolbyAudio,
		TargetQn:            targetQuality(cfg.VideoQuality),
	}

	for _, vp := range detail.Pages {
		if err := ctx.Err(); err != nil {
			return StagedLinkedVideo{}, err
		}
		lp, hasSameCID := localByCID[vp.CID]
		if exists && hasSameCID && !bilibiliPartHasUpgradeAvailable(lp, cfg) {
			mp4Rel := fmt.Sprintf("P%02d.mp4", vp.Page)
			srcMF := localMediaByPath[lp.File]
			if n, sha, rErr := copyVerifiedFileToStageFromDstRel(existing.ItemDir, lp.File, srcMF.SHA256, linkedStageDir, mp4Rel); rErr == nil {
				outPart := lp
				outPart.Page = vp.Page
				outPart.Title = firstNonEmptyStr(vp.Title, lp.Title)
				outPart.File = mp4Rel
				vidMF := srcMF
				vidMF.Role = "video"
				vidMF.Path = mp4Rel
				vidMF.Bytes = n
				vidMF.SHA256 = sha
				v2Parts = append(v2Parts, outPart)
				v2Media = append(v2Media, vidMF)
				continue
			}
		}
		partRec, partFiles, dlErr := m.stageSingleBilibiliPart(ctx, t, detail.BVID, detail.AID, vp, opts, cfg, linkedStageDir, hasSameCID, lp, existing.ItemDir, existing)
		if dlErr != nil {
			if isStopError(dlErr) || isStorageError(dlErr) || ctx.Err() != nil {
				return StagedLinkedVideo{}, dlErr
			}
			v2Missing = append(v2Missing, library.MissingRecord{
				Item:   fmt.Sprintf("P%02d.mp4", vp.Page),
				Reason: sanitizeConflictText(dlErr.Error(), 120),
			})
			continue
		}
		v2Parts = append(v2Parts, partRec)
		v2Media = append(v2Media, partFiles...)
	}

	if len(v2Parts) == 0 {
		return StagedLinkedVideo{}, wrapRemoteDegradedMsg("关联视频无可用分 P 媒体")
	}

	var via *library.ItemVia
	if detail.Author.Mid != dyn.Author.Mid {
		if forward {
			via = &library.ItemVia{
				Reason:    library.ViaForward,
				Site:      "bilibili",
				UID:       strconv.FormatInt(dyn.Author.Mid, 10),
				Name:      dyn.Author.Name,
				DynamicID: dyn.ID,
			}
		} else if member, ok := detail.StaffMember(dyn.Author.Mid); ok {
			via = &library.ItemVia{
				Reason: library.ViaCollab,
				Site:   "bilibili",
				UID:    strconv.FormatInt(dyn.Author.Mid, 10),
				Name:   member.Name,
			}
		}
	}

	metaStatus := "complete"
	stageStatus := ConflictStageStatusReady
	if len(v2Missing) > 0 {
		metaStatus = "partial"
		stageStatus = ConflictStageStatusPartial
	}
	v2Meta := library.ItemMetadata{
		Version:         1,
		ID:              "video:" + detail.BVID,
		Site:            "bilibili",
		Kind:            "video",
		Status:          metaStatus,
		Title:           detail.Title,
		Desc:            detail.Desc,
		Links:           buildSiteItemLinks(detail.Links, nil),
		URL:             detail.CanonicalURL,
		PubTs:           detail.PubTs,
		Duration:        detail.Duration,
		Author:          library.ItemAuthor{Mid: detail.Author.Mid, Name: detail.Author.Name, Face: detail.Author.Face},
		Media:           v2Media,
		Parts:           v2Parts,
		ExpectedPages:   expectedPages,
		RemotePartCount: len(detail.Pages),
		Missing:         v2Missing,
		DirectCached:    false,
		Via:             via,
		AssetIDs:        bilibiliVideoAssetIDsFromParts(v2Parts),
	}
	library.SanitizeItemMetadata(&v2Meta)
	return StagedLinkedVideo{
		BVID:    detail.BVID,
		ItemKey: library.CanonicalItemKey("bilibili", "video", detail.BVID),
		SubDir:  subRel,
		Status:  stageStatus,
		Meta:    v2Meta,
	}, nil
}

func (m *Manager) resolveWorkPlanForConflictStage(
	ctx context.Context,
	siteID site.ID,
	authAction string,
	targetID string,
	source string,
	noPlannerMsg string,
	fallbackItemKey string,
	prefetched *WorkDownloadPlan,
	normalize func(*WorkDownloadPlan, bool),
) (WorkDownloadPlan, WorkPlanner, error) {
	planner, _ := m.getWorkPlanner(siteID)
	if prefetched != nil {
		plan := *prefetched
		plan.Site = siteID
		if strings.TrimSpace(plan.TargetID) == "" {
			plan.TargetID = targetID
		}
		plan.ConflictResolution = ConflictResolveKeepBoth
		plan.ForceOverwrite = false
		if normalize != nil {
			normalize(&plan, false)
		}
		return plan, planner, nil
	}
	if planner == nil {
		return WorkDownloadPlan{}, nil, &site.Error{
			Site:    siteID,
			Kind:    site.ErrKindUnavailable,
			Message: noPlannerMsg,
		}
	}
	if checker, ok := planner.(SiteAuthChecker); ok {
		if err := checker.RequireAuth(authAction); err != nil {
			return WorkDownloadPlan{}, planner, err
		}
	}
	plan, err := planner.PlanWorkDownload(ctx, targetID, m.workPlanOptions(source))
	if err != nil {
		return WorkDownloadPlan{}, planner, m.wrapDegradedIfLocalProtected(fallbackItemKey, ConflictResolveKeepBoth, err)
	}
	plan.Site = siteID
	if strings.TrimSpace(plan.TargetID) == "" {
		plan.TargetID = targetID
	}
	plan.ConflictResolution = ConflictResolveKeepBoth
	plan.ForceOverwrite = false
	if normalize != nil {
		normalize(&plan, true)
	}
	return plan, planner, nil
}

func (m *Manager) stageDouyinConflict(ctx context.Context, t *Task, localMeta library.ItemMetadata, prefetched *WorkDownloadPlan) error {
	plan, planner, err := m.resolveWorkPlanForConflictStage(
		ctx, site.Douyin, "download:douyin", t.TargetID, t.Source,
		"抖音下载规划器尚未初始化",
		firstNonEmptyStr(localMeta.ItemKey, "douyin:video:"+t.TargetID),
		prefetched,
		func(p *WorkDownloadPlan, fetchedFresh bool) {
			if fetchedFresh && len(p.Transport.AllowedDomains) == 0 {
				p.Transport = site.DouyinVODTransport("", false)
			}
		},
	)
	if err != nil {
		return err
	}
	normUID, err := site.NormalizeUID(site.Douyin, firstNonEmptyStr(plan.AuthorUID, t.AuthorUID, localMeta.Author.UID))
	if err != nil {
		return &site.Error{Site: site.Douyin, Kind: site.ErrKindSchemaChanged, Message: "抖音作品缺少有效作者标识"}
	}
	plan.AuthorUID = normUID
	t.AuthorUID = normUID
	kind := normalizeDouyinTaskKind(firstNonEmptyStr(plan.Kind, t.Kind), len(plan.Pages) > 0)
	plan.Kind = kind
	t.Kind = kind
	if kind == "dynamic" {
		return m.executeDouyinNoteTask(ctx, t, plan, planner)
	}
	return m.executeDouyinVideoTask(ctx, t, plan, planner)
}

func (m *Manager) stageWeiboConflict(ctx context.Context, t *Task, localMeta library.ItemMetadata, prefetched *WorkDownloadPlan) error {
	lockTarget := strings.ReplaceAll(strings.TrimSpace(t.TargetID), ":", "_")
	plan, planner, err := m.resolveWorkPlanForConflictStage(
		ctx, site.Weibo, "download:weibo", t.TargetID, t.Source,
		"微博下载规划器尚未初始化",
		firstNonEmptyStr(localMeta.ItemKey, "weibo:dynamic:"+lockTarget),
		prefetched,
		func(p *WorkDownloadPlan, _ bool) {
			p.Site = site.Weibo
			p.Transport = normalizeWeiboMediaTransport(p.Transport)
		},
	)
	if err != nil {
		return err
	}
	normUID, err := site.NormalizeUID(site.Weibo, firstNonEmptyStr(plan.AuthorUID, t.AuthorUID, localMeta.Author.UID))
	if err != nil {
		return &site.Error{Site: site.Weibo, Kind: site.ErrKindSchemaChanged, Message: "微博内容缺少有效作者 UID"}
	}
	plan.AuthorUID = normUID
	t.AuthorUID = normUID
	plan.Transport = normalizeWeiboMediaTransport(plan.Transport)

	itemKind, rawID, itemKey, plannerTarget, err := resolveWeiboIdentity(t.Kind, firstNonEmptyStr(plan.ItemKey, t.ItemKey), firstNonEmptyStr(plan.TargetID, t.TargetID))
	if err != nil {
		return err
	}
	t.Kind = itemKind
	t.ItemKey = itemKey
	t.TargetID = plannerTarget
	plan.Kind = itemKind
	plan.ItemKey = itemKey
	plan.TargetID = plannerTarget

	forward, via, folderUID, err := resolveWeiboPlacement(plan, t.Via, rawID)
	if err != nil {
		return err
	}
	defaultDir, err := library.WeiboPostDir(m.lib.CacheDir(), folderUID, rawID, forward)
	if err != nil {
		return err
	}
	previous, exists, itemDir, resolvedForward, resolvedVia, err := m.resolveWorkItemDirWithForward(t, itemKey, defaultDir, forward, via)
	if err != nil {
		return err
	}
	if !exists {
		previous, exists, itemDir = localMeta, true, localMeta.ItemDir
	}

	if len(plan.Pages) == 0 && plan.AudioOnly && len(plan.AudioURLs) > 0 {
		return m.executeWeiboSingleAudioTask(ctx, t, plan, planner, itemKind, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
	}
	if len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || isWeiboPlanHLSOnly(plan)) {
		return m.executeWeiboSingleVideoTask(ctx, t, plan, planner, itemKind, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
	}
	return m.executeWeiboPostTask(ctx, t, plan, planner, itemKind, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
}

func (m *Manager) stageXConflict(ctx context.Context, t *Task, localMeta library.ItemMetadata, prefetched *WorkDownloadPlan) error {
	plan, planner, err := m.resolveWorkPlanForConflictStage(
		ctx, site.X, "download:x", t.TargetID, t.Source,
		"X 下载规划器尚未初始化",
		firstNonEmptyStr(localMeta.ItemKey, "x:dynamic:"+strings.TrimSpace(t.TargetID)),
		prefetched,
		func(p *WorkDownloadPlan, fetchedFresh bool) {
			p.Site = site.X
			if fetchedFresh {
				p.Kind = "dynamic"
			}
			p.Transport = normalizeXMediaTransport(p.Transport)
		},
	)
	if err != nil {
		return err
	}
	normUID, err := site.NormalizeUID(site.X, firstNonEmptyStr(plan.AuthorUID, t.AuthorUID, localMeta.Author.UID))
	if err != nil {
		return &site.Error{Site: site.X, Kind: site.ErrKindSchemaChanged, Message: "X 帖子缺少有效作者 ID"}
	}
	plan.AuthorUID = normUID
	t.AuthorUID = normUID
	plan.Transport = normalizeXMediaTransport(plan.Transport)

	itemKind, rawID, itemKey, plannerTarget, err := resolveXIdentity(firstNonEmptyStr(plan.ItemKey, t.ItemKey), firstNonEmptyStr(plan.TargetID, t.TargetID))
	if err != nil {
		return err
	}
	t.Kind = itemKind
	t.ItemKey = itemKey
	t.TargetID = plannerTarget
	plan.Kind = itemKind
	plan.ItemKey = itemKey
	plan.TargetID = plannerTarget

	forward, via, folderUID, err := resolveXPlacement(plan, t.Via, rawID)
	if err != nil {
		return err
	}
	defaultDir, err := library.XPostDir(m.lib.CacheDir(), folderUID, rawID, forward)
	if err != nil {
		return err
	}
	previous, exists, itemDir, resolvedForward, resolvedVia, err := m.resolveWorkItemDirWithForward(t, itemKey, defaultDir, forward, via)
	if err != nil {
		return err
	}
	if !exists {
		previous, exists, itemDir = localMeta, true, localMeta.ItemDir
	}

	if len(plan.Pages) == 0 && (len(plan.VideoURLs) > 0 || isXPlanHLSOnly(plan)) {
		return m.executeXSingleVideoTask(ctx, t, plan, planner, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
	}
	return m.executeXPostTask(ctx, t, plan, planner, rawID, previous, exists, itemDir, resolvedForward, resolvedVia)
}

// cloneStagedPartFile clones a verified "<srcDir>/<rel>.part" into
// "<dstDir>/<rel>.part" using os.Link (zero-copy hardlink on same volume) with
// a verified streaming-copy fallback. Leaving the source untouched guarantees
// that persistent ".trace-conflict-stage-*" survives Windows file-lock rollbacks.
func cloneStagedPartFile(srcFull, dstFull, wantSHA string, wantBytes int64) error {
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o700); err != nil {
		return err
	}
	if err := os.Link(srcFull, dstFull); err == nil {
		return nil
	}
	in, err := os.Open(srcFull)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp := storage.TempSiblingPath(dstFull)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	cleanup := func() {
		_ = out.Close()
		_ = os.Remove(tmp)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, h), in)
	if err != nil {
		cleanup()
		return err
	}
	if n <= 0 || (wantBytes > 0 && n != wantBytes) {
		cleanup()
		return fmt.Errorf("download: 暂存克隆文件大小异常")
	}
	if err := out.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if wantSHA != "" && !strings.EqualFold(gotSHA, wantSHA) {
		_ = os.Remove(tmp)
		return fmt.Errorf("download: 暂存克隆文件哈希不一致")
	}
	if err := os.Rename(tmp, dstFull); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func cloneStagedDirToTransient(srcStageDir, dstTransientDir string, meta library.ItemMetadata) error {
	files := collectStagedManifestFiles(srcStageDir, meta)
	for _, mf := range files {
		srcFull, err := stagedFullPath(srcStageDir, mf.Path)
		if err != nil {
			return err
		}
		dstFull, err := stagedFullPath(dstTransientDir, mf.Path)
		if err != nil {
			return err
		}
		if err := cloneStagedPartFile(srcFull, dstFull, mf.SHA256, mf.Bytes); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) commitStagedLinkedBilibiliVideo(
	ctx context.Context,
	persistentStageDir string,
	lv StagedLinkedVideo,
	mode string,
) error {
	if lv.AlreadyIn || strings.TrimSpace(lv.SubDir) == "" || strings.TrimSpace(lv.BVID) == "" {
		return nil
	}
	unlock, err := m.lockItem(ctx, lv.BVID)
	if err != nil {
		return err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	lvStageDir, err := library.ResolveItemPath(persistentStageDir, lv.SubDir)
	if err != nil {
		return err
	}

	existing, exists, err := m.lib.GetItem(lv.BVID)
	if err != nil {
		return err
	}
	if exists && existing.Status == "complete" && localHasValidMedia(existing) {
		return nil
	}

	var targetDir string
	if exists && existing.ItemDir != "" {
		targetDir = existing.ItemDir
	} else {
		cacheRoot := m.lib.CacheDir()
		folderMid := strconv.FormatInt(lv.Meta.Author.Mid, 10)
		subKind := "videos"
		if lv.Meta.Via != nil && lv.Meta.Via.UID != "" {
			folderMid = lv.Meta.Via.UID
			if lv.Meta.Via.Reason == library.ViaForward {
				subKind = "forwards"
			}
		}
		targetDir, err = library.EnsureWithinRoot(cacheRoot, filepath.Join(cacheRoot, "bilibili", folderMid, subKind, lv.BVID))
		if err != nil {
			return err
		}
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			return err
		}
	}

	transientDir := filepath.Join(targetDir, library.SwapStageDirPrefix+newSwapToken())
	if err := os.MkdirAll(transientDir, 0o700); err != nil {
		return err
	}
	if err := cloneStagedDirToTransient(lvStageDir, transientDir, lv.Meta); err != nil {
		_ = library.RemoveTempSubdirSafe(targetDir, transientDir)
		return err
	}
	_, err = m.commitStagedItemSwap(targetDir, existing, exists, lv.Meta, transientDir, mode, false)
	return err
}

// CommitStagedConflictSwap commits a verified persistent conflict stage
// (".trace-conflict-stage-*") offline via a transient ".trace-stage-*" clone
// (hardlink first, verified copy fallback) into commitStagedItemSwap.
//
// Persistent ".trace-conflict-stage-*" is NEVER deleted here: on Windows file
// locks or swap rollback, V1 is rolled back AND persistent ".trace-conflict-stage-*"
// remains 100% intact for immediate offline retry. Callers (service) delete the
// persistent stage dir ONLY after both CommitStagedConflictSwap and conflict
// store removal succeed.
func (m *Manager) CommitStagedConflictSwap(
	ctx context.Context,
	itemKey string,
	stageDirName string,
	expectedFingerprint string,
	mode string,
) (library.ItemMetadata, error) {
	if m == nil || m.lib == nil {
		return library.ItemMetadata{}, fmt.Errorf("download: 管理器未初始化")
	}
	if m.isMigrationBlocked() {
		return library.ItemMetadata{}, errCacheMigrationBlocked
	}
	if err := ctx.Err(); err != nil {
		return library.ItemMetadata{}, err
	}
	normMode := normalizeConflictResolution(mode)
	if normMode != ConflictResolveKeepBoth && normMode != ConflictResolveUseRemote {
		return library.ItemMetadata{}, fmt.Errorf("download: 无效的冲突处理模式 %q", mode)
	}

	localMeta, exists, err := m.fetchExistingAnyKind(itemKey)
	if err != nil {
		return library.ItemMetadata{}, err
	}
	if !exists || strings.TrimSpace(localMeta.ItemDir) == "" {
		return library.ItemMetadata{}, fmt.Errorf("download: 本地已缓存条目不存在")
	}

	lockKey := conflictItemLockKey(
		site.ID(strings.TrimSpace(localMeta.Site)),
		strings.TrimSpace(localMeta.Kind),
		library.NormalizeRawID(localMeta.Kind, localMeta.ID),
	)
	unlock, err := m.lockItem(ctx, lockKey)
	if err != nil {
		return library.ItemMetadata{}, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return library.ItemMetadata{}, err
	}

	// Re-read V1 under lock and recover any interrupted swap first.
	localMeta, exists, err = m.fetchExistingAnyKind(firstNonEmptyStr(localMeta.ItemKey, itemKey))
	if err != nil {
		return library.ItemMetadata{}, err
	}
	if !exists || strings.TrimSpace(localMeta.ItemDir) == "" {
		return library.ItemMetadata{}, fmt.Errorf("download: 本地已缓存条目不存在")
	}
	_, _ = m.recoverItemSwapLocked(localMeta.ItemDir, localMeta)
	localMeta, exists, err = m.fetchExistingAnyKind(localMeta.ItemKey)
	if err != nil || !exists {
		if err != nil {
			return library.ItemMetadata{}, err
		}
		return library.ItemMetadata{}, fmt.Errorf("download: 本地已缓存条目不存在")
	}

	manifest, _, _, err := VerifyConflictStage(localMeta.ItemDir, stageDirName, expectedFingerprint)
	if err != nil {
		return library.ItemMetadata{}, err
	}
	if manifest.Status == ConflictStageStatusPartial && manifest.Degraded && normMode == ConflictResolveUseRemote {
		return library.ItemMetadata{}, wrapRemoteDegradedMsg(firstNonEmptyStr(manifest.DegradedReason, "新版部分媒体已失效或降级，已拒绝覆盖本地缓存"))
	}

	persistentStageDir, err := library.ResolveConflictStageDir(localMeta.ItemDir, stageDirName)
	if err != nil {
		return library.ItemMetadata{}, err
	}

	hasReadyLinked := false
	for _, lv := range manifest.LinkedVideos {
		if lv.AlreadyIn || lv.Status == ConflictStageStatusReady || len(lv.Meta.Parts) > 0 {
			hasReadyLinked = true
			break
		}
	}
	if localHasValidMedia(localMeta) && !stagedMetaHasPrimaryMedia(manifest.Meta, persistentStageDir) && !hasReadyLinked {
		return library.ItemMetadata{}, wrapRemoteDegradedMsg("源站未返回可用媒体文件，已保留本地原文件")
	}

	// Commit any staged linked Bilibili videos into their library directories before
	// swapping the host dynamic so video references resolve immediately.
	for _, lv := range manifest.LinkedVideos {
		if err := m.commitStagedLinkedBilibiliVideo(ctx, persistentStageDir, lv, normMode); err != nil {
			if errors.Is(err, ErrRemoteDegradedRefused) || isStopError(err) || isStorageError(err) || ctx.Err() != nil {
				return library.ItemMetadata{}, err
			}
			return library.ItemMetadata{}, err
		}
	}

	transientStageDir := filepath.Join(localMeta.ItemDir, library.SwapStageDirPrefix+newSwapToken())
	if err := os.MkdirAll(transientStageDir, 0o700); err != nil {
		return library.ItemMetadata{}, err
	}
	if err := cloneStagedDirToTransient(persistentStageDir, transientStageDir, manifest.Meta); err != nil {
		_ = library.RemoveTempSubdirSafe(localMeta.ItemDir, transientStageDir)
		return library.ItemMetadata{}, err
	}

	return m.commitStagedItemSwap(localMeta.ItemDir, localMeta, true, manifest.Meta, transientStageDir, normMode, false)
}
