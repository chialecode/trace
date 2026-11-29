package service

import (
	"fmt"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/site"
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
// SkipAutoRecheck (while pruning recovered IgnoredMissing records) when an
// explicitly manual cache/recache/retry task finishes successfully.
func (b *Backend) reconcileManualTaskCompletion(t download.Task) {
	if b == nil {
		return
	}
	switch t.Status {
	case "completed", "partial", "failed", "canceled":
	default:
		return
	}
	wasExplicitManual := b.consumeExplicitManualRecacheTask(t.TaskID)
	if t.Status != "completed" {
		return
	}
	if !isManualTaskSource(t.Source) && !wasExplicitManual {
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
	if !fresh.SkipAutoRecheck && len(fresh.IgnoredMissing) == 0 {
		return
	}
	fresh.SkipAutoRecheck = false
	fresh.IgnoredMissing = pruneRecoveredIgnoredMissing(fresh)
	if _, err := b.lib.SaveItemMetadataOnly(fresh.ItemDir, fresh); err != nil {
		b.logError("reconcileManualTaskCompletion", err)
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

func applyKeepLocalToMeta(meta *library.ItemMetadata, nowRFC3339 string) {
	meta.SkipAutoRecheck = true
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
	if err := b.dl.Remove(cleanID); err != nil {
		return err
	}
	b.events.PublishSite(EventTaskUpdated, task.Site, "excluded:"+cleanID)
	return nil
}
