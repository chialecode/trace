package service

import (
	"context"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
)

func (b *Backend) currentUTCRFC3339() string {
	now := time.Now().UTC()
	if b != nil && b.queue != nil && b.queue.clock != nil {
		now = b.queue.clock.Now().UTC()
	}
	return now.Format(time.RFC3339)
}

func isManualTaskSource(source string) bool {
	s := strings.TrimSpace(source)
	return s == "" || strings.EqualFold(s, "manual")
}

func isActiveDownloadStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "queued", "running", "downloading", "muxing":
		return true
	default:
		return false
	}
}

func isDismissibleDownloadStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "completed", "canceled", "failed", "partial":
		return true
	default:
		return false
	}
}

func canonicalTaskItemKey(t download.Task) string {
	if raw := strings.TrimSpace(t.ItemKey); raw != "" {
		if canon, ok := library.ValidateCanonicalItemKey(raw); ok {
			return canon
		}
		if parts := strings.SplitN(raw, ":", 3); len(parts) == 2 {
			if canon, ok := library.ValidateCanonicalItemKey("bilibili:" + raw); ok {
				return canon
			}
		}
	}
	target := strings.TrimSpace(t.TargetID)
	if target == "" {
		return ""
	}
	if canon, ok := library.ValidateCanonicalItemKey(target); ok {
		return canon
	}
	siteName := strings.ToLower(strings.TrimSpace(t.Site))
	if siteName == "" {
		siteName = string(site.Bilibili)
	}
	kind := strings.ToLower(strings.TrimSpace(t.Kind))
	switch kind {
	case "video", "upgrade", "supplement":
		kind = "video"
	case "note":
		kind = "dynamic"
	case "dynamic", "live":
	default:
		switch siteName {
		case string(site.Weibo), string(site.X):
			if strings.HasPrefix(target, "1034:") || strings.HasPrefix(target, "1034_") {
				kind = "video"
			} else {
				kind = "dynamic"
			}
		case string(site.Bilibili):
			if strings.HasPrefix(strings.ToUpper(target), "BV1") {
				kind = "video"
			} else {
				kind = "dynamic"
			}
		default:
			kind = "video"
		}
	}
	cand := library.CanonicalItemKey(siteName, kind, target)
	if canon, ok := library.ValidateCanonicalItemKey(cand); ok {
		return canon
	}
	return ""
}

func lookupLocalItemForTask(lib *library.Store, t download.Task) (library.ItemMetadata, bool, error) {
	if lib == nil {
		return library.ItemMetadata{}, false, nil
	}
	tried := make(map[string]bool, 4)
	tryLookup := func(key string) (library.ItemMetadata, bool, error) {
		key = strings.TrimSpace(key)
		if key == "" || tried[key] {
			return library.ItemMetadata{}, false, nil
		}
		tried[key] = true
		return lib.GetItem(key)
	}

	candidates := []string{
		t.ItemKey,
		canonicalTaskItemKey(t),
	}
	for _, k := range candidates {
		if strings.HasPrefix(k, "douyin:video:") {
			candidates = append(candidates, "douyin:dynamic:"+strings.TrimPrefix(k, "douyin:video:"))
		} else if strings.HasPrefix(k, "douyin:dynamic:") {
			candidates = append(candidates, "douyin:video:"+strings.TrimPrefix(k, "douyin:dynamic:"))
		}
	}
	if strings.TrimSpace(t.TargetID) != "" {
		candidates = append(candidates, t.TargetID)
	}

	for _, key := range candidates {
		meta, ok, err := tryLookup(key)
		if err != nil {
			return library.ItemMetadata{}, false, err
		}
		if ok {
			return meta, true, nil
		}
	}
	return library.ItemMetadata{}, false, nil
}

func (b *Backend) clearCacheExclusion(keys ...string) {
	if b == nil || b.subs == nil {
		return
	}
	seen := make(map[string]bool, len(keys))
	for _, raw := range keys {
		k := strings.TrimSpace(raw)
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		if err := b.subs.RemoveCacheExclusion(k); err != nil {
			b.logError("RemoveCacheExclusion", err)
		}
	}
}

func (b *Backend) markExplicitManualRecacheTask(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if b == nil || taskID == "" {
		return
	}
	b.manualRecacheMu.Lock()
	if b.manualRecacheTasks == nil {
		b.manualRecacheTasks = make(map[string]bool)
	}
	b.manualRecacheTasks[taskID] = true
	b.manualRecacheMu.Unlock()
}

func (b *Backend) consumeExplicitManualRecacheTask(taskID string) bool {
	taskID = strings.TrimSpace(taskID)
	if b == nil || taskID == "" {
		return false
	}
	b.manualRecacheMu.Lock()
	defer b.manualRecacheMu.Unlock()
	if b.manualRecacheTasks == nil {
		return false
	}
	ok := b.manualRecacheTasks[taskID]
	if ok {
		delete(b.manualRecacheTasks, taskID)
	}
	return ok
}

func (b *Backend) markSilentDismissTask(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if b == nil || taskID == "" {
		return
	}
	b.manualRecacheMu.Lock()
	if b.silentDismissTasks == nil {
		b.silentDismissTasks = make(map[string]bool)
	}
	b.silentDismissTasks[taskID] = true
	b.manualRecacheMu.Unlock()
}

func (b *Backend) consumeSilentDismissTask(taskID string) bool {
	taskID = strings.TrimSpace(taskID)
	if b == nil || taskID == "" {
		return false
	}
	b.manualRecacheMu.Lock()
	defer b.manualRecacheMu.Unlock()
	if b.silentDismissTasks == nil {
		return false
	}
	ok := b.silentDismissTasks[taskID]
	if ok {
		delete(b.silentDismissTasks, taskID)
	}
	return ok
}

func isRemoteDegradedOrUnavailableTaskErrorKind(kind string) bool {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "degraded", "conflict", site.ErrKindUnavailable, site.ErrKindForbidden, site.ErrKindBlocked:
		return true
	default:
		return false
	}
}

func isRemoteDegradedOrUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, download.ErrRemoteDegradedRefused) || errors.Is(err, download.ErrConflictDetected) {
		return true
	}
	if bilibili.IsKind(err, bilibili.ErrKindUnavailable) || bilibili.IsKind(err, bilibili.ErrKindForbidden) {
		return true
	}
	switch site.KindOf(err) {
	case site.ErrKindUnavailable, site.ErrKindForbidden, site.ErrKindBlocked:
		return true
	default:
		return false
	}
}

func allMissingCoveredByIgnored(missing, ignored []library.MissingRecord) bool {
	if len(missing) == 0 || len(ignored) == 0 {
		return false
	}
	ignoredItems := make(map[string]bool, len(ignored))
	for _, rec := range ignored {
		if k := strings.ToLower(strings.TrimSpace(rec.Item)); k != "" {
			ignoredItems[k] = true
		}
	}
	for _, rec := range missing {
		k := strings.ToLower(strings.TrimSpace(rec.Item))
		if k == "" || !ignoredItems[k] {
			return false
		}
	}
	return true
}

// advanceVersionReleasedSkipAutoRecheck silently advances SkipAutoRecheckVersion
// to the active SiteCacheStandardVersion for a version-released item
// (SkipAutoRecheck == true && SkipAutoRecheckVersion < targetStd) without
// modifying IgnoredMissing, media files, or CacheStandardVersion. This ensures
// a standard-upgrade recheck that finds no upgrade or hits remote unavailability,
// conflict, or degradation re-freezes cleanly with zero infinite loop.
func (b *Backend) advanceVersionReleasedSkipAutoRecheck(itemKey string) bool {
	if b == nil || b.lib == nil || strings.TrimSpace(itemKey) == "" {
		return false
	}
	fresh, ok, err := b.lib.GetItem(itemKey)
	if err != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return false
	}
	if !library.IsAutoRecheckVersionReleased(fresh) {
		return false
	}
	targetStd := library.SiteCacheStandardVersion(fresh.Site, fresh.Kind)
	if targetStd <= 0 || fresh.SkipAutoRecheckVersion >= targetStd {
		return false
	}
	fresh.SkipAutoRecheck = true
	fresh.SkipAutoRecheckVersion = targetStd
	fresh.RecheckedAt = b.currentUTCRFC3339()
	if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr != nil {
		b.logError("advanceVersionReleasedSkipAutoRecheck", sErr)
		return false
	}
	return true
}

// clearVersionReleasedSkipAutoRecheck clears a version-released SkipAutoRecheck
// pause and prunes recovered IgnoredMissing entries when an automatic standard-
// upgrade backfill/recache succeeds without touching same-version pauses.
func (b *Backend) clearVersionReleasedSkipAutoRecheck(itemKey string) bool {
	if b == nil || b.lib == nil || strings.TrimSpace(itemKey) == "" {
		return false
	}
	fresh, ok, err := b.lib.GetItem(itemKey)
	if err != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return false
	}
	if !library.IsAutoRecheckVersionReleased(fresh) {
		return false
	}
	fresh.SkipAutoRecheck = false
	fresh.SkipAutoRecheckVersion = 0
	fresh.IgnoredMissing = pruneRecoveredIgnoredMissing(fresh)
	if _, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); sErr != nil {
		b.logError("clearVersionReleasedSkipAutoRecheck", sErr)
		return false
	}
	return true
}

func cleanRelForMatch(rel string) string {
	trimmed := strings.TrimSpace(strings.ReplaceAll(rel, "\\", "/"))
	trimmed = strings.TrimPrefix(trimmed, "./")
	trimmed = strings.TrimPrefix(trimmed, "/")
	if trimmed == "" {
		return ""
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return ""
	}
	return strings.ToLower(cleaned)
}

func pruneRecoveredIgnoredMissing(meta library.ItemMetadata) []library.MissingRecord {
	if len(meta.IgnoredMissing) == 0 {
		return nil
	}
	presentFiles := make(map[string]bool)
	for _, mf := range library.RegisteredFiles(meta) {
		if norm := cleanRelForMatch(mf.Path); norm != "" {
			presentFiles[norm] = true
		}
	}
	presentParts := make(map[int]bool, len(meta.Parts))
	allSubtitlesReady := len(meta.Parts) > 0
	for _, p := range meta.Parts {
		if p.Page > 0 && strings.TrimSpace(p.File) != "" && presentFiles[cleanRelForMatch(p.File)] {
			presentParts[p.Page] = true
		}
		if p.SubtitleState != "saved" && p.SubtitleState != "skipped" {
			allSubtitlesReady = false
		}
	}
	presentNotePages := make(map[int]library.NotePageRecord, len(meta.NotePages))
	for i, np := range meta.NotePages {
		idx := np.Index
		if idx <= 0 {
			idx = i + 1
		}
		presentNotePages[idx] = np
	}

	out := make([]library.MissingRecord, 0, len(meta.IgnoredMissing))
	for _, rec := range meta.IgnoredMissing {
		normItem := cleanRelForMatch(rec.Item)
		if normItem != "" && presentFiles[normItem] {
			continue
		}
		lowerItem := strings.ToLower(strings.TrimSpace(rec.Item))
		if lowerItem == "subtitles" && allSubtitlesReady {
			continue
		}
		if strings.HasPrefix(lowerItem, "page_") {
			if idx, err := strconv.Atoi(strings.TrimPrefix(lowerItem, "page_")); err == nil && idx > 0 {
				if presentParts[idx] {
					continue
				}
				if np, ok := presentNotePages[idx]; ok {
					recovered := false
					switch strings.ToLower(strings.TrimSpace(np.Kind)) {
					case "video":
						recovered = strings.TrimSpace(np.Video) != "" && presentFiles[cleanRelForMatch(np.Video)]
					case "motion", "live_photo":
						recovered = strings.TrimSpace(np.Image) != "" && presentFiles[cleanRelForMatch(np.Image)] &&
							strings.TrimSpace(np.Motion) != "" && presentFiles[cleanRelForMatch(np.Motion)]
					default:
						recovered = strings.TrimSpace(np.Image) != "" && presentFiles[cleanRelForMatch(np.Image)]
					}
					if recovered {
						continue
					}
				}
			}
		}
		out = append(out, rec)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// reconcileManualTaskCompletion clears cache exclusions and resets
// SkipAutoRecheck / SkipAutoRecheckVersion (while pruning recovered
// IgnoredMissing records) when an explicitly manual task or a version-released
// automatic standard-upgrade task succeeds, and silently re-freezes a
// version-released item at targetStd when a background recheck fails with
// degradation/unavailability/conflict (without clearing same-version pauses).
func (b *Backend) reconcileManualTaskCompletion(t download.Task) {
	if b == nil {
		return
	}
	switch t.Status {
	case "completed", "partial", "failed", "canceled":
	default:
		return
	}
	if t.Status == "completed" && b.subs != nil && b.lib != nil {
		b.completeTextRecache(canonicalTaskItemKey(t))
	}
	wasExplicitManual := b.consumeExplicitManualRecacheTask(t.TaskID)
	isManual := isManualTaskSource(t.Source) || wasExplicitManual

	if isManual {
		if t.Status != "completed" {
			return
		}
		canonKey := canonicalTaskItemKey(t)
		b.clearCacheExclusion(t.ItemKey, canonKey)

		if b.lib == nil {
			return
		}
		fresh, ok, err := lookupLocalItemForTask(b.lib, t)
		if err != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
			return
		}
		if !fresh.SkipAutoRecheck && fresh.SkipAutoRecheckVersion == 0 && len(fresh.IgnoredMissing) == 0 {
			return
		}
		fresh.SkipAutoRecheck = false
		fresh.SkipAutoRecheckVersion = 0
		fresh.IgnoredMissing = pruneRecoveredIgnoredMissing(fresh)
		if _, err := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); err != nil {
			b.logError("reconcileManualTaskCompletion", err)
		}
		return
	}

	// Non-manual (queue / auto) task outcome on a version-released item:
	// never touch same-version paused items (IsAutoRecheckSkipped == true).
	if b.lib == nil {
		return
	}
	fresh, ok, err := lookupLocalItemForTask(b.lib, t)
	if err != nil || !ok || strings.TrimSpace(fresh.ItemDir) == "" {
		return
	}
	if !library.IsAutoRecheckVersionReleased(fresh) {
		return
	}
	targetStd := library.SiteCacheStandardVersion(fresh.Site, fresh.Kind)
	switch t.Status {
	case "completed":
		fresh.SkipAutoRecheck = false
		fresh.SkipAutoRecheckVersion = 0
		fresh.IgnoredMissing = pruneRecoveredIgnoredMissing(fresh)
		if _, err := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); err != nil {
			b.logError("reconcileManualTaskCompletion.versionReleasedComplete", err)
		}
	case "failed":
		if isRemoteDegradedOrUnavailableTaskErrorKind(t.ErrorKind) && targetStd > 0 {
			fresh.SkipAutoRecheck = true
			fresh.SkipAutoRecheckVersion = targetStd
			fresh.RecheckedAt = b.currentUTCRFC3339()
			if _, err := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); err != nil {
				b.logError("reconcileManualTaskCompletion.versionReleasedRefreeze", err)
				return
			}
			b.markSilentDismissTask(t.TaskID)
		}
	case "partial":
		if targetStd > 0 {
			allAlreadyIgnored := len(fresh.Missing) > 0 && allMissingCoveredByIgnored(fresh.Missing, fresh.IgnoredMissing)
			if allAlreadyIgnored {
				fresh.IgnoredMissing = library.MergeMissingRecords(fresh.IgnoredMissing, fresh.Missing)
				fresh.Missing = nil
				fresh.Status = "complete"
				fresh.IgnoredMissing = pruneRecoveredIgnoredMissing(fresh)
			}
			fresh.SkipAutoRecheck = true
			fresh.SkipAutoRecheckVersion = targetStd
			fresh.RecheckedAt = b.currentUTCRFC3339()
			if _, err := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); err != nil {
				b.logError("reconcileManualTaskCompletion.versionReleasedPartial", err)
				return
			}
			if allAlreadyIgnored {
				b.markSilentDismissTask(t.TaskID)
			}
		}
	}
}

func missingExpectedPageRecords(meta library.ItemMetadata) []library.MissingRecord {
	if len(meta.ExpectedPages) == 0 {
		return nil
	}
	cachedPages := make(map[int]bool, len(meta.Parts))
	for _, part := range meta.Parts {
		if part.Page > 0 && strings.TrimSpace(part.File) != "" {
			cachedPages[part.Page] = true
		}
	}
	var out []library.MissingRecord
	for _, page := range meta.ExpectedPages {
		if page > 0 && !cachedPages[page] {
			out = append(out, library.MissingRecord{
				Item:   fmt.Sprintf("page_%02d", page),
				Reason: "已跳过未下载分 P",
			})
		}
	}
	return out
}

// CanKeepLocalItemMeta reports whether a cached item's metadata qualifies for
// keep-local / accept-partial actions (zero disk syscalls, shared by UI and
// companion DTO mapping so presentation matches backend enforcement).
func CanKeepLocalItemMeta(meta library.ItemMetadata, taskKind string) bool {
	return library.CanKeepLocalMeta(meta, taskKind)
}

func keepLocalUnplayableError(meta library.ItemMetadata, taskKind string) error {
	if library.ItemTargetsVideo(meta, taskKind) {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "该视频尚未缓存任何可播放的本地视频文件，无法保留本地缓存"}
	}
	if strings.EqualFold(strings.TrimSpace(meta.Kind), "live") {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "该直播录像尚未保存任何可播放的分段文件，无法保留本地缓存"}
	}
	return &site.Error{Kind: site.ErrKindBadRequest, Message: "本机没有可保留的有效已缓存内容"}
}

func applyKeepLocalToMeta(meta *library.ItemMetadata, nowRFC3339 string) {
	meta.SkipAutoRecheck = true
	meta.SkipAutoRecheckVersion = library.SiteCacheStandardVersion(meta.Site, meta.Kind)
	meta.RecheckedAt = nowRFC3339
	extraMissing := missingExpectedPageRecords(*meta)
	if meta.Status == "partial" || len(meta.Missing) > 0 || len(extraMissing) > 0 {
		meta.IgnoredMissing = library.MergeMissingRecords(meta.IgnoredMissing, meta.Missing)
		if len(extraMissing) > 0 {
			meta.IgnoredMissing = library.MergeMissingRecords(meta.IgnoredMissing, extraMissing)
		}
		meta.Missing = nil
		meta.Status = "complete"
	}
}

func sanitizeTaskExclusionReason(t download.Task) string {
	raw := firstNonEmpty(t.ErrorMessage, t.LastError, t.ErrorKind, "user_excluded")
	cleaned := library.SanitizeMissingRecords([]library.MissingRecord{{
		Item:   "exclusion",
		Reason: raw,
	}})
	if len(cleaned) == 0 || strings.TrimSpace(cleaned[0].Reason) == "" {
		return "user_excluded"
	}
	return strings.TrimSpace(cleaned[0].Reason)
}

// KeepLocalAndDismissTask marks the local cached item corresponding to taskID
// with SkipAutoRecheck = true (moving any active Missing records into
// IgnoredMissing and promoting partial -> complete without touching media files),
// persists via SaveItemMetadataOnly, removes the task record, and emits one
// EventLibraryChanged plus one EventTaskUpdated.
func (b *Backend) KeepLocalAndDismissTask(taskID string) error {
	if err := b.requireAnyLogin(); err != nil {
		return err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return err
	}
	if b.dl == nil || b.lib == nil {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "下载服务尚未初始化"}
	}
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "任务编号不能为空"}
	}
	task, ok, err := b.dl.GetTask(cleanID)
	if err != nil {
		return err
	}
	if !ok {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该下载任务"}
	}
	if isActiveDownloadStatus(task.Status) {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "任务仍在进行，请先暂停或取消"}
	}
	if !isDismissibleDownloadStatus(task.Status) {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "当前任务状态不支持保留本地并移除，请先取消任务"}
	}

	meta, found, err := lookupLocalItemForTask(b.lib, task)
	if err != nil {
		return err
	}
	if !found || strings.TrimSpace(meta.ItemDir) == "" {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "本机没有对应的已缓存条目"}
	}
	if !library.CanKeepLocalOnDisk(meta, task.Kind) {
		return keepLocalUnplayableError(meta, task.Kind)
	}

	applyKeepLocalToMeta(&meta, b.currentUTCRFC3339())
	saved, err := b.lib.SaveItemMetadataOnly(meta.ItemDir, meta)
	if err != nil {
		return err
	}
	if err := b.dl.Remove(cleanID); err != nil {
		return err
	}
	b.events.PublishSite(EventLibraryChanged, saved.Site, saved.ItemKey)
	b.events.PublishSite(EventTaskUpdated, task.Site, "keep_local:"+cleanID)
	return nil
}

// KeepLocalAllDegradedTasks resolves every [degraded] download task that has a
// local cached item using the same non-destructive keep-local update, skipping
// degraded tasks with no local item cleanly. Emits at most ONE coalesced
// EventLibraryChanged and ONE coalesced EventTaskUpdated after the loop.
func (b *Backend) KeepLocalAllDegradedTasks() (int, error) {
	if err := b.requireAnyLogin(); err != nil {
		return 0, err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return 0, err
	}
	if b.dl == nil || b.lib == nil {
		return 0, &site.Error{Kind: site.ErrKindUnavailable, Message: "下载服务尚未初始化"}
	}
	tasks, err := b.dl.ListTasksSummary()
	if err != nil {
		return 0, err
	}

	now := b.currentUTCRFC3339()
	resolved := 0
	var firstErr error
	var singleSite string
	multiSite := false

	for _, task := range tasks {
		if !download.IsDegradedTask(task) {
			continue
		}
		meta, found, gErr := lookupLocalItemForTask(b.lib, task)
		if gErr != nil {
			if firstErr == nil {
				firstErr = gErr
			}
			continue
		}
		if !found || strings.TrimSpace(meta.ItemDir) == "" {
			continue
		}
		if !library.CanKeepLocalOnDisk(meta, task.Kind) {
			continue
		}
		applyKeepLocalToMeta(&meta, now)
		saved, sErr := b.lib.SaveItemMetadataOnly(meta.ItemDir, meta)
		if sErr != nil {
			if firstErr == nil {
				firstErr = sErr
			}
			continue
		}
		if rErr := b.dl.Remove(task.TaskID); rErr != nil {
			if firstErr == nil {
				firstErr = rErr
			}
			continue
		}
		resolved++
		s := firstNonEmpty(saved.Site, task.Site)
		if singleSite == "" {
			singleSite = s
		} else if singleSite != s {
			multiSite = true
		}
	}

	if resolved > 0 {
		evSite := singleSite
		if multiSite {
			evSite = ""
		}
		b.events.PublishSite(EventLibraryChanged, evSite, fmt.Sprintf("keep_local_batch:%d", resolved))
		b.events.PublishSite(EventTaskUpdated, evSite, fmt.Sprintf("keep_local_degraded:%d", resolved))
	}
	return resolved, firstErr
}

// AcceptPartialTask accepts a partial download's currently cached files (or
// zero-media text-only snapshot), merges Missing into IgnoredMissing, clears
// Missing, promotes status to "complete", sets SkipAutoRecheck = true, removes
// the task record and .part temps, and emits one EventLibraryChanged plus one
// EventTaskUpdated.
func (b *Backend) AcceptPartialTask(taskID string) error {
	if err := b.requireAnyLogin(); err != nil {
		return err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return err
	}
	if b.dl == nil || b.lib == nil {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "下载服务尚未初始化"}
	}
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "任务编号不能为空"}
	}
	task, ok, err := b.dl.GetTask(cleanID)
	if err != nil {
		return err
	}
	if !ok {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该下载任务"}
	}
	if isActiveDownloadStatus(task.Status) {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "任务仍在进行，请先暂停或取消"}
	}
	if !isDismissibleDownloadStatus(task.Status) {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "当前任务状态不支持保留已下载，请先取消任务"}
	}

	meta, found, err := lookupLocalItemForTask(b.lib, task)
	if err != nil {
		return err
	}
	if !found || strings.TrimSpace(meta.ItemDir) == "" {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "本机没有对应的已缓存条目"}
	}
	if !library.CanKeepLocalOnDisk(meta, task.Kind) {
		return keepLocalUnplayableError(meta, task.Kind)
	}
	if task.Status != "partial" && meta.Status != "partial" && len(meta.Missing) == 0 && !library.NeedsCompletion(meta) {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "当前任务不是部分完成状态"}
	}

	applyKeepLocalToMeta(&meta, b.currentUTCRFC3339())
	meta.Status = "complete"

	saved, err := b.lib.SaveItemMetadataOnly(meta.ItemDir, meta)
	if err != nil {
		return err
	}
	if err := b.dl.Remove(cleanID); err != nil {
		return err
	}
	b.events.PublishSite(EventLibraryChanged, saved.Site, saved.ItemKey)
	b.events.PublishSite(EventTaskUpdated, task.Site, "accepted_partial:"+cleanID)
	return nil
}

// IgnoreTaskAndExcludeAutoCache records the task's canonical item_key in
// updates.db cache_exclusions so automatic caching and 7-day full-cache sweeps
// stop re-queuing it, removes the task record, and emits one EventTaskUpdated.
func (b *Backend) IgnoreTaskAndExcludeAutoCache(taskID string) error {
	if err := b.requireAnyLogin(); err != nil {
		return err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return err
	}
	if b.dl == nil || b.subs == nil {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "下载或订阅服务尚未初始化"}
	}
	cleanID := strings.TrimSpace(taskID)
	if cleanID == "" {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "任务编号不能为空"}
	}
	task, ok, err := b.dl.GetTask(cleanID)
	if err != nil {
		return err
	}
	if !ok {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该下载任务"}
	}
	if isActiveDownloadStatus(task.Status) {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "任务仍在进行，请先暂停或取消"}
	}
	if !isDismissibleDownloadStatus(task.Status) {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "当前任务状态不支持忽略并移除，请先取消任务"}
	}

	itemKey := canonicalTaskItemKey(task)
	if itemKey == "" {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "无法识别该任务对应的条目键"}
	}
	reason := sanitizeTaskExclusionReason(task)
	if err := b.subs.AddCacheExclusion(itemKey, task.Site, reason); err != nil {
		return err
	}
	var savedLocal *library.ItemMetadata
	if b.lib != nil {
		meta, found, lErr := lookupLocalItemForTask(b.lib, task)
		if lErr != nil {
			return lErr
		}
		if found && strings.TrimSpace(meta.ItemDir) != "" && library.CanKeepLocalOnDisk(meta, task.Kind) {
			applyKeepLocalToMeta(&meta, b.currentUTCRFC3339())
			saved, sErr := b.lib.SaveItemMetadataOnly(meta.ItemDir, meta)
			if sErr != nil {
				return sErr
			}
			savedLocal = &saved
		}
	}
	if err := b.dl.Remove(cleanID); err != nil {
		return err
	}
	if savedLocal != nil {
		b.events.PublishSite(EventLibraryChanged, savedLocal.Site, savedLocal.ItemKey)
	}
	b.events.PublishSite(EventTaskUpdated, task.Site, "excluded:"+cleanID)
	return nil
}

func resumeBackfill(meta *library.ItemMetadata) {
	meta.SkipAutoRecheck = false
	meta.SkipAutoRecheckVersion = 0
	meta.RecheckedAt = ""
	if meta.Site == string(site.Bilibili) {
		meta.RecheckedStandardVersion = 0
	}
	if meta.Site == string(site.Weibo) {
		meta.RecheckedStandardVersion = library.WeiboCacheStandardVersion
	}
}

// ResumeItemAutoRecheck clears SkipAutoRecheck and SkipAutoRecheckVersion on a
// cached library item (plus any matching cache_exclusions entry), saves via
// SaveItemMetadataOnly, and emits EventLibraryChanged.
func (b *Backend) ResumeItemAutoRecheck(itemKey string) (library.ItemMetadata, error) {
	if err := b.requireDesktop(); err != nil {
		return library.ItemMetadata{}, err
	}
	if err := b.requireAnyLogin(); err != nil {
		return library.ItemMetadata{}, err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return library.ItemMetadata{}, err
	}
	if b.lib == nil {
		return library.ItemMetadata{}, &site.Error{Kind: site.ErrKindUnavailable, Message: "媒体库服务尚未初始化"}
	}
	cleanKey := strings.TrimSpace(itemKey)
	if cleanKey == "" {
		return library.ItemMetadata{}, &site.Error{Kind: site.ErrKindBadRequest, Message: "条目键不能为空"}
	}
	meta, ok, err := b.lib.GetItem(cleanKey)
	if err != nil {
		return library.ItemMetadata{}, err
	}
	if !ok || strings.TrimSpace(meta.ItemDir) == "" {
		return library.ItemMetadata{}, &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该已缓存条目"}
	}
	if meta.IsSyntheticLocal() {
		return library.ItemMetadata{}, &site.Error{Kind: site.ErrKindBadRequest, Message: "本地导入的离线归档条目没有原站视频编号，不参与源站自动补全"}
	}
	b.clearCacheExclusion(meta.ItemKey, cleanKey)
	if !meta.SkipAutoRecheck && meta.SkipAutoRecheckVersion == 0 {
		return meta, nil
	}
	resumeBackfill(&meta)
	saved, err := b.lib.SaveItemMetadataOnly(meta.ItemDir, meta)
	if err != nil {
		return library.ItemMetadata{}, err
	}
	b.events.PublishSite(EventLibraryChanged, saved.Site, "resume_auto_recheck:"+saved.ItemKey)
	return saved, nil
}

// ResumeAllAutoRecheck clears SkipAutoRecheck and SkipAutoRecheckVersion on
// every non-archived cached item where library.IsAutoRecheckSkipped(meta) is
// true across all 4 sites, emits at most one coalesced EventLibraryChanged,
// and returns the count of resumed items.
func (b *Backend) ResumeAllAutoRecheck() (int, error) {
	if err := b.requireDesktop(); err != nil {
		return 0, err
	}
	if err := b.requireAnyLogin(); err != nil {
		return 0, err
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return 0, err
	}
	if b.lib == nil {
		return 0, &site.Error{Kind: site.ErrKindUnavailable, Message: "媒体库服务尚未初始化"}
	}
	resumed := 0
	var firstErr error
	var singleSite string
	multiSite := false

	for _, sid := range site.All() {
		items, err := b.lib.ListItemsMetaOnlyBySite(string(sid))
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		for _, meta := range items {
			if meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || !library.IsAutoRecheckSkipped(meta) {
				continue
			}
			fresh, ok, gErr := b.lib.GetItem(meta.ItemKey)
			if gErr != nil {
				if firstErr == nil {
					firstErr = gErr
				}
				continue
			}
			if !ok || strings.TrimSpace(fresh.ItemDir) == "" || fresh.IsArchivedSnapshot() || fresh.IsSyntheticLocal() || !library.IsAutoRecheckSkipped(fresh) {
				continue
			}
			resumeBackfill(&fresh)
			saved, sErr := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh)
			if sErr != nil {
				if firstErr == nil {
					firstErr = sErr
				}
				continue
			}
			b.clearCacheExclusion(saved.ItemKey)
			resumed++
			s := firstNonEmpty(saved.Site, string(sid))
			if singleSite == "" {
				singleSite = s
			} else if singleSite != s {
				multiSite = true
			}
		}
	}
	if resumed > 0 {
		evSite := singleSite
		if multiSite {
			evSite = ""
		}
		b.events.PublishSite(EventLibraryChanged, evSite, fmt.Sprintf("resume_auto_recheck_batch:%d", resumed))
	}
	return resumed, firstErr
}
