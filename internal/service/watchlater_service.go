package service

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
)

func (b *Backend) enrichWatchLaterItem(rt *watchLaterRuntime, it WatchLaterItemDTO) WatchLaterItemDTO {
	if it.CacheState == WatchLaterCacheQueued || it.CacheState == WatchLaterCacheDownloading {
		it.CacheProgress = rt.liveProgressFor(it.ItemKey)
	}
	if b.subs != nil && it.Site != "" && it.AuthorUID != "" {
		if sub, ok := b.subs.OwnerOf(it.Site, it.AuthorUID); ok {
			it.SubscribedOwnerID = sub.ID
			it.SubscribedOwnerName = sub.Name
		}
	}
	return it
}

// ListWatchLater returns a filtered, sorted, paginated slice of Watch-Later items.
func (b *Backend) ListWatchLater(filter WatchLaterListFilter) (WatchLaterListResult, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterListResult{}, err
	}
	res, err := rt.store.ListItems(filter)
	if err != nil {
		return WatchLaterListResult{}, err
	}
	for i := range res.Items {
		res.Items[i] = b.enrichWatchLaterItem(rt, res.Items[i])
	}
	return res, nil
}

// ListWatchLaterAuthors aggregates active Watch-Later items by (site, authorUid)
// and annotates whether each creator is already in Subscriptions.
func (b *Backend) ListWatchLaterAuthors(siteID string) ([]WatchLaterAuthorDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return nil, err
	}
	authors, err := rt.store.ListAuthors(siteID)
	if err != nil {
		return nil, err
	}
	if b.subs != nil {
		for i := range authors {
			if sub, ok := b.subs.OwnerOf(authors[i].Site, authors[i].AuthorUID); ok {
				authors[i].Subscribed = true
				authors[i].OwnerSubID = sub.ID
				authors[i].OwnerSubName = sub.Name
			}
		}
	}
	return authors, nil
}

// GetWatchLaterItem returns a single Watch-Later item along with its offline CachedItem
// metadata (from main Media Library when library_ref, else from isolated wlStore).
func (b *Backend) GetWatchLaterItem(key string) (WatchLaterItemDTO, bool, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterItemDTO{}, false, err
	}
	it, ok, err := rt.store.GetItem(key)
	if err != nil || !ok {
		return WatchLaterItemDTO{}, ok, err
	}
	it = b.enrichWatchLaterItem(rt, it)
	if it.CacheState == WatchLaterCacheLibraryRef && b.lib != nil {
		refKey := firstNonEmpty(it.LibraryRefKey, it.ItemKey)
		if m, mOK, mErr := b.lib.GetItem(refKey); mErr == nil && mOK {
			it.CachedItem = &m
		}
	} else if rt.libStore != nil {
		if m, mOK, mErr := rt.libStore.GetItem(it.ItemKey); mErr == nil && mOK {
			it.CachedItem = &m
		}
	}
	return it, true, nil
}

// WatchLaterMediaPath resolves an offline media path strictly within either the
// main Media Library (for library_ref entries) or the isolated Watch-Later store (INV-08).
func (b *Backend) WatchLaterMediaPath(key, relPath string) (string, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return "", err
	}
	it, ok, err := rt.store.GetItem(key)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该稍后再看条目"}
	}
	if it.CacheState == WatchLaterCacheLibraryRef {
		if b.lib == nil {
			return "", errWatchLaterUnavailable
		}
		return b.lib.MediaPath(firstNonEmpty(it.LibraryRefKey, it.ItemKey), relPath)
	}
	return rt.libStore.MediaPath(it.ItemKey, relPath)
}

// WatchLaterStats returns Watch-Later item counts and independent disk usage stats.
func (b *Backend) WatchLaterStats() (WatchLaterStatsDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterStatsDTO{}, err
	}
	st, err := rt.store.Stats()
	if err != nil {
		return WatchLaterStatsDTO{}, err
	}
	if rt.libStore != nil {
		st.Dir = rt.libStore.CacheDir()
	}
	return st, nil
}

// WatchLaterSyncStates returns per-site Watch-Later sync status across all 4 supported sites.
func (b *Backend) WatchLaterSyncStates() ([]WatchLaterSyncSiteState, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return nil, err
	}
	cfg := b.settings.Get().WatchLater
	sites := site.All()
	out := make([]WatchLaterSyncSiteState, 0, len(sites))
	for _, sid := range sites {
		siteName := string(sid)
		st, gErr := rt.store.GetSyncState(siteName)
		if gErr != nil {
			return nil, gErr
		}
		st.Enabled = cfg.SiteEnabled(siteName)
		st.LoggedIn = b.requireSiteLogin(sid) == nil
		out = append(out, st)
	}
	return out, nil
}

func watchLaterTaskItemKey(t download.Task) string {
	if raw := strings.TrimSpace(t.ItemKey); raw != "" {
		if canon, ok := library.ValidateCanonicalItemKey(raw); ok {
			return canon
		}
		return raw
	}
	target := strings.TrimSpace(t.TargetID)
	if target == "" {
		return ""
	}
	siteName := strings.ToLower(strings.TrimSpace(t.Site))
	kind := strings.ToLower(strings.TrimSpace(t.Kind))
	if siteName == string(site.Douyin) && kind == "note" {
		kind = "dynamic"
	}
	if siteName == string(site.Weibo) && kind == "video" {
		target = strings.ReplaceAll(target, ":", "_")
	}
	return library.CanonicalItemKey(siteName, kind, target)
}

func watchLaterFallbackURL(siteName, kind, rawID string) string {
	siteName = strings.ToLower(strings.TrimSpace(siteName))
	kind = strings.ToLower(strings.TrimSpace(kind))
	rawID = strings.TrimSpace(rawID)
	if rawID == "" {
		return ""
	}
	switch siteName {
	case string(site.Bilibili):
		if kind == "dynamic" {
			return "https://www.bilibili.com/opus/" + rawID
		}
		return "https://www.bilibili.com/video/" + rawID
	case string(site.Douyin):
		if kind == "dynamic" || kind == "note" {
			return "https://www.douyin.com/note/" + rawID
		}
		return "https://www.douyin.com/video/" + rawID
	case string(site.Weibo):
		if kind == "video" {
			oid := strings.Replace(rawID, "1034_", "1034:", 1)
			return "https://weibo.com/tv/show/" + oid
		}
		return "https://weibo.com/detail/" + rawID
	case string(site.X):
		return "https://x.com/i/web/status/" + rawID
	default:
		return ""
	}
}

func buildWatchLaterTaskEntry(t download.Task, it *WatchLaterItemDTO, itemKey string) WatchLaterTaskEntry {
	siteName := strings.ToLower(strings.TrimSpace(t.Site))
	kind := strings.ToLower(strings.TrimSpace(t.Kind))
	rawID := strings.TrimSpace(t.TargetID)
	title := strings.TrimSpace(t.Title)
	authorUID := strings.TrimSpace(t.AuthorUID)
	authorName := strings.TrimSpace(t.AuthorName)
	authorUniqueID := ""
	coverPath := ""
	canonicalURL := ""
	rescuedOffline := false
	cacheState := ""
	fallbackErr := ""
	updatedAt := strings.TrimSpace(t.UpdatedAt)

	if it != nil {
		if it.ItemKey != "" {
			itemKey = it.ItemKey
		}
		siteName = firstNonEmpty(it.Site, siteName)
		kind = firstNonEmpty(it.Kind, kind)
		rawID = firstNonEmpty(it.RawID, rawID)
		title = firstNonEmpty(it.Title, title)
		authorUID = firstNonEmpty(it.AuthorUID, authorUID)
		authorName = firstNonEmpty(it.AuthorName, authorName, it.AuthorUniqueID)
		authorUniqueID = it.AuthorUniqueID
		coverPath = sanitizeWatchLaterCoverRel(it.CoverRel)
		canonicalURL = strings.TrimSpace(it.CanonicalURL)
		rescuedOffline = it.RescuedOffline
		cacheState = it.CacheState
		fallbackErr = it.LastError
		if updatedAt == "" {
			updatedAt = strings.TrimSpace(it.UpdatedAt)
		}
	}
	if canonicalURL == "" {
		canonicalURL = watchLaterFallbackURL(siteName, kind, rawID)
	}
	if title == "" {
		title = firstNonEmpty(rawID, itemKey)
	}

	progress := t.Progress
	if progress <= 0 && t.TotalBytes > 0 && t.BytesDownloaded > 0 {
		progress = float64(t.BytesDownloaded) / float64(t.TotalBytes)
	}
	if progress < 0 {
		progress = 0
	} else if progress > 1 {
		progress = 1
	}

	status := strings.ToLower(strings.TrimSpace(t.Status))
	if strings.HasPrefix(status, "paused_") {
		status = "paused"
	}

	speedBps := int64(0)
	phaseHint := ""
	if status == "running" {
		speedBps = t.SpeedBps
		phaseHint = strings.TrimSpace(t.PhaseHint)
	}

	errMsg := sanitizeWatchLaterError(firstNonEmpty(t.LastError, t.ErrorMessage, fallbackErr))
	if status == "running" || status == "queued" {
		errMsg = ""
	}

	return WatchLaterTaskEntry{
		TaskID:         strings.TrimSpace(t.TaskID),
		ItemKey:        itemKey,
		Site:           siteName,
		Kind:           kind,
		RawID:          rawID,
		Title:          title,
		PartTitle:      strings.TrimSpace(t.PartTitle),
		Page:           t.Page,
		AuthorUID:      authorUID,
		AuthorName:     authorName,
		AuthorUniqueID: authorUniqueID,
		CoverPath:      coverPath,
		URL:            canonicalURL,
		RescuedOffline: rescuedOffline,
		CacheState:     cacheState,
		Source:         strings.TrimSpace(t.Source),
		Status:         status,
		Progress:       progress,
		Bytes:          t.BytesDownloaded,
		TotalBytes:     t.TotalBytes,
		SpeedBps:       speedBps,
		PhaseHint:      phaseHint,
		PauseReason:    strings.TrimSpace(t.PauseReason),
		ErrorKind:      strings.TrimSpace(t.ErrorKind),
		ErrorMessage:   errMsg,
		QualityHint:    strings.TrimSpace(t.QualityHint),
		UpdatedAt:      updatedAt,
	}
}

func buildWatchLaterItemOnlyTaskEntry(it WatchLaterItemDTO, status string) WatchLaterTaskEntry {
	canonicalURL := strings.TrimSpace(it.CanonicalURL)
	if canonicalURL == "" {
		canonicalURL = watchLaterFallbackURL(it.Site, it.Kind, it.RawID)
	}
	errMsg := ""
	if status == "queued" || status == "failed" || status == "partial" {
		errMsg = sanitizeWatchLaterError(it.LastError)
	}
	var bytes int64
	if it.SizeBytes > 0 && (status == "partial" || status == "failed") {
		bytes = it.SizeBytes
	}
	return WatchLaterTaskEntry{
		ItemKey:        it.ItemKey,
		Site:           it.Site,
		Kind:           it.Kind,
		RawID:          it.RawID,
		Title:          firstNonEmpty(it.Title, it.RawID, it.ItemKey),
		AuthorUID:      it.AuthorUID,
		AuthorName:     firstNonEmpty(it.AuthorName, it.AuthorUniqueID),
		AuthorUniqueID: it.AuthorUniqueID,
		CoverPath:      sanitizeWatchLaterCoverRel(it.CoverRel),
		URL:            canonicalURL,
		RescuedOffline: it.RescuedOffline,
		CacheState:     it.CacheState,
		Source:         "auto",
		Status:         status,
		Progress:       0,
		Bytes:          bytes,
		TotalBytes:     0,
		ErrorMessage:   errMsg,
		UpdatedAt:      it.UpdatedAt,
	}
}

func (entry WatchLaterTaskEntry) BatchRetryable() bool {
	return entry.CacheState != WatchLaterCacheNeverCachedDead && download.IsBatchRetryableTask(download.Task{Status: entry.Status, PauseReason: entry.PauseReason, ErrorKind: entry.ErrorKind, ErrorMessage: entry.ErrorMessage})
}

func watchLaterActiveSortRank(e WatchLaterTaskEntry) int {
	switch e.Status {
	case "running":
		return 0
	case "queued":
		if e.TaskID != "" {
			return 1
		}
		return 3
	case "paused":
		return 2
	default:
		return 4
	}
}

// ListWatchLaterTasks returns live Watch-Later download task telemetry merged with
// wl_items metadata, split into Active (running/queued/paused) and Failed (failed/partial),
// plus an optional human-readable SchedulerHint when Watch-Later downloads are yielding.
func (b *Backend) ListWatchLaterTasks(ctx context.Context) (WatchLaterTasksSnapshot, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterTasksSnapshot{}, err
	}
	if ctx != nil && ctx.Err() != nil {
		return WatchLaterTasksSnapshot{}, ctx.Err()
	}

	items, err := rt.store.ListCachingAndFailedItems()
	if err != nil {
		return WatchLaterTasksSnapshot{}, err
	}
	itemByKey := make(map[string]WatchLaterItemDTO, len(items))
	for _, it := range items {
		itemByKey[it.ItemKey] = it
	}

	var dlTasks []download.Task
	if rt.dl != nil {
		dlTasks, err = rt.dl.ListNonTerminalTasks()
		if err != nil {
			return WatchLaterTasksSnapshot{}, err
		}
	}

	active := make([]WatchLaterTaskEntry, 0, len(dlTasks))
	pendingFailed := make([]WatchLaterTaskEntry, 0)
	activeItemKeys := make(map[string]bool)
	coveredItemKeys := make(map[string]bool)

	lookupItem := func(itemKey string) (*WatchLaterItemDTO, bool) {
		if itemKey == "" {
			return nil, false
		}
		if it, ok := itemByKey[itemKey]; ok {
			cp := it
			return &cp, true
		}
		if it, ok, gErr := rt.store.GetItem(itemKey); gErr == nil && ok {
			itemByKey[itemKey] = it
			cp := it
			return &cp, true
		}
		return nil, false
	}

	for _, t := range dlTasks {
		itemKey := watchLaterTaskItemKey(t)
		wlItem, hasItem := lookupItem(itemKey)
		if hasItem {
			if wlItem.InboxState == WatchLaterInboxDismissed || wlItem.InboxState == WatchLaterInboxPromoted || wlItem.CacheState == WatchLaterCacheLibraryRef {
				continue
			}
			failure := t.Status == "failed" || t.Status == "partial"
			if failure && (wlItem.TaskAction != "" || wlItem.CacheState == WatchLaterCacheCached) {
				continue
			}
			if wlItem.CacheState == WatchLaterCacheNeverCachedDead && !failure {
				continue
			}
		}

		entry := buildWatchLaterTaskEntry(t, wlItem, itemKey)
		if entry.Status == "running" && entry.TaskID != "" {
			if tel := rt.liveTelemetryFor(entry.TaskID); tel.speedBps > 0 || tel.phaseHint != "" {
				if entry.SpeedBps == 0 {
					entry.SpeedBps = tel.speedBps
				}
				if entry.PhaseHint == "" {
					entry.PhaseHint = tel.phaseHint
				}
			}
		}
		switch entry.Status {
		case "running", "queued", "paused":
			active = append(active, entry)
			if entry.ItemKey != "" {
				activeItemKeys[entry.ItemKey] = true
				coveredItemKeys[entry.ItemKey] = true
			}
		case "failed", "partial":
			pendingFailed = append(pendingFailed, entry)
			if entry.ItemKey != "" {
				coveredItemKeys[entry.ItemKey] = true
			}
		}
	}

	failed := make([]WatchLaterTaskEntry, 0, len(pendingFailed))
	for _, e := range pendingFailed {
		if e.ItemKey != "" && activeItemKeys[e.ItemKey] {
			continue
		}
		failed = append(failed, e)
	}

	cfg := b.settings.Get().WatchLater
	reasons := make(map[string]string)
	for _, it := range items {
		if coveredItemKeys[it.ItemKey] || it.TaskAction != "" {
			continue
		}
		switch it.CacheState {
		case WatchLaterCacheQueued, WatchLaterCacheDownloading:
			// Without an active download_tasks row, represent as queued (never fake running 0%).
			if it.LibraryRefKey != "" {
				continue
			}
			entry := buildWatchLaterItemOnlyTaskEntry(it, "queued")
			if it.RemoteState != WatchLaterRemoteActive {
				entry.Source = "manual"
				entry.PhaseHint = "等待手动缓存"
				active = append(active, entry)
				continue
			}
			if _, ok := reasons[it.Site]; !ok {
				reasons[it.Site] = rt.queueWaitReason(cfg, site.ID(it.Site))
			}
			entry.PhaseHint = reasons[it.Site]
			active = append(active, entry)
		case WatchLaterCacheFailed, WatchLaterCachePartial:
			failed = append(failed, buildWatchLaterItemOnlyTaskEntry(it, it.CacheState))
		}
	}

	sort.SliceStable(active, func(i, j int) bool {
		ri, rj := watchLaterActiveSortRank(active[i]), watchLaterActiveSortRank(active[j])
		if ri != rj {
			return ri < rj
		}
		return false
	})
	sort.SliceStable(failed, func(i, j int) bool {
		if failed[i].UpdatedAt != failed[j].UpdatedAt {
			return failed[i].UpdatedAt > failed[j].UpdatedAt
		}
		return failed[i].ItemKey < failed[j].ItemKey
	})

	return WatchLaterTasksSnapshot{
		Active:        active,
		Failed:        failed,
		SchedulerHint: rt.computeSchedulerHint(active),
		ForceContinue: rt.forceContinue.Load(),
	}, nil
}

// SetWatchLaterForceContinue toggles the session-only "全部继续缓存" override.
// While on, Watch-Later automatic caching and sync no longer yield to same-site
// live recordings (cache-root migration,
// site backoff and quota budgets still apply). It resets to off on
// every app start.
func (b *Backend) SetWatchLaterForceContinue(on bool) error {
	rt, err := b.requireWatchLater()
	if err != nil {
		return err
	}
	rt.setForceContinue(on)
	if b.events != nil {
		b.events.Publish(EventWatchLaterTasksUpdated, "force-continue")
	}
	return nil
}

// GetWatchLaterTaskDetail returns the full download.Task (including per-file progress
// and desensitized attempt log) for an expandable Watch-Later task card.
func (b *Backend) GetWatchLaterTaskDetail(ctx context.Context, taskID string) (*download.Task, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return nil, err
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return nil, &site.Error{Kind: site.ErrKindBadRequest, Message: "缺少任务编号"}
	}
	if rt.dl == nil {
		return nil, errWatchLaterUnavailable
	}
	t, ok, err := rt.dl.GetTask(taskID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该稍后再看下载任务"}
	}
	t.ErrorMessage = sanitizeWatchLaterError(t.ErrorMessage)
	t.LastError = sanitizeWatchLaterError(firstNonEmpty(t.LastError, t.ErrorMessage))
	for i := range t.Files {
		if t.Files[i].Error != "" {
			t.Files[i].Error = sanitizeWatchLaterError(t.Files[i].Error)
		}
	}
	return &t, nil
}

// PauseWatchLaterTask pauses a running or queued Watch-Later download task.
func (b *Backend) PauseWatchLaterTask(ctx context.Context, taskID string) error {
	rt, err := b.requireWatchLater()
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "缺少任务编号"}
	}
	if rt.dl == nil {
		return errWatchLaterUnavailable
	}
	cur, ok, err := rt.dl.GetTask(taskID)
	if err != nil {
		return err
	}
	if !ok {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该稍后再看下载任务"}
	}
	t, err := rt.dl.Pause(taskID)
	if err != nil {
		return err
	}
	if b.events != nil {
		b.events.PublishSite(EventWatchLaterTasksUpdated, firstNonEmpty(t.Site, cur.Site), "pause:"+taskID)
	}
	return nil
}

// ResumeWatchLaterTask resumes a paused, failed, or partial Watch-Later download task
// as an explicit user manual probe (bypassing automatic backoff/yield gates once).
func (b *Backend) ResumeWatchLaterTask(ctx context.Context, taskID string) error {
	rt, err := b.requireWatchLater()
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "缺少任务编号"}
	}
	if rt.dl == nil {
		return errWatchLaterUnavailable
	}
	cur, ok, err := rt.dl.GetTask(taskID)
	if err != nil {
		return err
	}
	if !ok {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该稍后再看下载任务"}
	}
	if sid, ok := site.ParseID(cur.Site); ok {
		if err := b.requireSiteLogin(sid); err != nil {
			return err
		}
	}
	t, err := rt.dl.ResumeManualProbe(taskID)
	if err != nil {
		return err
	}
	if b.events != nil {
		b.events.PublishSite(EventWatchLaterTasksUpdated, firstNonEmpty(t.Site, cur.Site), "resume:"+taskID)
	}
	return nil
}

// CancelWatchLaterTask cancels an active Watch-Later download task, cleans up incomplete
// temp files, and transitions uncached wl_items out of the active queue so they can be
// retried or removed cleanly.
func (b *Backend) CancelWatchLaterTask(ctx context.Context, taskID string) error {
	rt, err := b.requireWatchLater()
	if err != nil {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "缺少任务编号"}
	}
	if rt.dl == nil {
		return errWatchLaterUnavailable
	}
	t, err := rt.dl.Cancel(taskID)
	if err != nil {
		return err
	}
	itemKey := watchLaterTaskItemKey(t)
	if itemKey != "" && !rt.hasActiveDownloadTaskForItem(itemKey) {
		_, _, _ = rt.store.UpdateItem(itemKey, func(it *WatchLaterItemDTO) error {
			if it.InboxState == WatchLaterInboxDismissed || it.InboxState == WatchLaterInboxPromoted {
				return nil
			}
			if it.CacheState == WatchLaterCacheCached ||
				it.CacheState == WatchLaterCachePartial ||
				it.CacheState == WatchLaterCacheLibraryRef ||
				it.CacheState == WatchLaterCacheNeverCachedDead {
				return nil
			}
			it.CacheState = WatchLaterCacheFailed
			it.LastError = "已手动取消缓存"
			return nil
		})
	}
	if b.events != nil {
		b.events.PublishSite(EventWatchLaterUpdated, t.Site, "cancel:"+taskID)
		b.events.PublishSite(EventWatchLaterTasksUpdated, t.Site, "cancel:"+taskID)
	}
	return nil
}

// ResumeAllPausedWatchLater re-queues every paused Watch-Later download task
// (status "paused", including user pauses) matching siteID
// (empty or "all" means every site). It uses the normal Resume path — not the
// one-shot manual probe — so tasks of a site still in risk-control backoff stay
// queued until the backoff clears instead of firing a request per task.
// Sites that are not logged in are skipped. Returns the number resumed.
func (b *Backend) ResumeAllPausedWatchLater(ctx context.Context, siteID string) (int, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return 0, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if rt.dl == nil {
		return 0, errWatchLaterUnavailable
	}
	siteFilter := strings.ToLower(strings.TrimSpace(siteID))
	if siteFilter == "all" {
		siteFilter = ""
	}
	if siteFilter != "" {
		if _, ok := site.ParseID(siteFilter); !ok {
			return 0, &site.Error{Kind: site.ErrKindBadRequest, Message: "不支持的站点筛选：" + siteID}
		}
	}
	tasks, err := rt.dl.ListNonTerminalTasks()
	if err != nil {
		return 0, err
	}
	resumed := 0
	var firstErr error
	touchedSites := make(map[string]bool)
	for _, t := range tasks {
		if err := ctx.Err(); err != nil {
			break
		}
		// Download tasks only ever persist "paused" (sync-level paused_* states
		// are not download task statuses).
		if t.Status != "paused" {
			continue
		}
		taskSite := strings.ToLower(strings.TrimSpace(t.Site))
		if siteFilter != "" && taskSite != siteFilter {
			continue
		}
		// Mirror the progress snapshot: tasks hidden there (dismissed, promoted,
		// library_ref, never_cached_dead) are not counted in the button and must
		// not be resumed into a request that is bound to fail.
		if itemKey := watchLaterTaskItemKey(t); itemKey != "" {
			if it, ok, gErr := rt.store.GetItem(itemKey); gErr == nil && ok {
				if it.InboxState == WatchLaterInboxDismissed ||
					it.InboxState == WatchLaterInboxPromoted ||
					it.CacheState == WatchLaterCacheLibraryRef ||
					it.CacheState == WatchLaterCacheNeverCachedDead {
					continue
				}
			}
		}
		if sid, ok := site.ParseID(taskSite); ok {
			if b.requireSiteLogin(sid) != nil {
				continue
			}
		}
		resumedTask, err := rt.dl.Resume(t.TaskID)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if resumedTask.Status != "queued" {
			// Started or canceled between listing and resuming: not ours to count.
			continue
		}
		resumed++
		touchedSites[taskSite] = true
	}
	if b.events != nil {
		for s := range touchedSites {
			b.events.PublishSite(EventWatchLaterTasksUpdated, s, "resume-all-paused")
		}
	}
	if resumed == 0 && firstErr != nil {
		return 0, firstErr
	}
	return resumed, nil
}

// RetryAllFailedWatchLater re-enqueues failed and partial Watch-Later items
// matching siteID (empty or "all" means all logged-in sites), reusing existing
// download_tasks rows via Resume when present to avoid synchronous
// network overhead.
func (b *Backend) RetryAllFailedWatchLater(ctx context.Context, siteID string) (int, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return 0, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	siteFilter := strings.ToLower(strings.TrimSpace(siteID))
	if siteFilter == "all" {
		siteFilter = ""
	}
	if siteFilter != "" {
		targetSite, ok := site.ParseID(siteFilter)
		if !ok {
			return 0, &site.Error{Kind: site.ErrKindBadRequest, Message: "不支持的站点筛选：" + siteID}
		}
		if err := b.requireSiteLogin(targetSite); err != nil {
			return 0, err
		}
	} else {
		if err := b.requireAnyLogin(); err != nil {
			return 0, err
		}
	}

	snap, err := b.ListWatchLaterTasks(ctx)
	if err != nil {
		return 0, err
	}
	retried := 0
	var retryErr error
	var missingAuthSites []string
	seenMissingAuth := make(map[string]bool)
	resumed := make(map[string]bool)
	for _, entry := range snap.Failed {
		if err := ctx.Err(); err != nil {
			return retried, err
		}
		if siteFilter != "" && entry.Site != siteFilter {
			continue
		}
		if !entry.BatchRetryable() {
			continue
		}
		if err := b.requireSiteLogin(site.ID(entry.Site)); err != nil {
			if !seenMissingAuth[entry.Site] {
				seenMissingAuth[entry.Site] = true
				missingAuthSites = append(missingAuthSites, entry.Site)
			}
			continue
		}
		if entry.TaskID == "" {
			if allowed, reason := rt.canDispatch(site.ID(entry.Site)); !allowed {
				retryErr = errors.New("等待站点退避结束后再重试")
				if reason == WatchLaterSyncPausedQuota {
					retryErr = errors.New("等待站点共享请求额度恢复后再重试")
				}
				continue
			}
			n, err := b.RetryWatchLaterCache(ctx, []string{entry.ItemKey})
			if err != nil {
				retryErr = err
			}
			retried += n
			continue
		}
		if reused, err := rt.reuseMainCache(entry.ItemKey); err != nil {
			retryErr = err
			continue
		} else if reused {
			continue
		}
		if _, err := rt.dl.Resume(entry.TaskID); err != nil {
			retryErr = err
			continue
		}
		// Each part has a task, but the batch result counts bookmarks.
		if !resumed[entry.ItemKey] {
			retried++
			resumed[entry.ItemKey] = true
		}
	}
	if retried > 0 && b.events != nil {
		b.events.PublishSite(EventWatchLaterUpdated, siteFilter, "retry_all_failed:"+strconv.Itoa(retried))
		b.events.PublishSite(EventWatchLaterTasksUpdated, siteFilter, "retry_all_failed:"+strconv.Itoa(retried))
	}
	if retried == 0 && retryErr != nil {
		return 0, retryErr
	}
	if retried == 0 && len(missingAuthSites) > 0 {
		if len(missingAuthSites) == 1 {
			if sid, ok := site.ParseID(missingAuthSites[0]); ok {
				return 0, b.requireSiteLogin(sid)
			}
		}
		names := make([]string, 0, len(missingAuthSites))
		for _, s := range missingAuthSites {
			if name := site.DisplayName(s); name != "" {
				names = append(names, name)
			}
		}
		msg := "请先登录对应站点后再重试"
		if len(names) > 0 {
			msg = "请先登录" + strings.Join(names, "、") + "后再重试"
		}
		return 0, &site.Error{Kind: site.ErrKindAuthRequired, Message: msg}
	}
	return retried, nil
}

// AddLinkToWatchLater resolves a user-pasted link across all 4 sites, inserts it
// into Watch-Later as remote_state="local_only", reuses main library via library_ref
// if already cached, or enqueues a manual offline download in isolated wlDL.
func (b *Backend) AddLinkToWatchLater(ctx context.Context, rawInput string) (WatchLaterItemDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterItemDTO{}, err
	}
	if err := b.requireAnyLogin(); err != nil {
		return WatchLaterItemDTO{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(rawInput)
	if trimmed == "" {
		return WatchLaterItemDTO{}, &site.Error{Kind: site.ErrKindBadRequest, Message: "请输入要加入稍后再看的链接"}
	}

	siteID, normalizedInput, err := b.registry.DetectSite(trimmed)
	if err != nil {
		return WatchLaterItemDTO{}, err
	}
	if err := b.requireSiteLogin(siteID); err != nil {
		return WatchLaterItemDTO{}, err
	}

	entry, err := b.resolveLinkForWatchLater(ctx, siteID, normalizedInput)
	if err != nil {
		return WatchLaterItemDTO{}, err
	}
	if entry.AuthorUID != "" && entry.AuthorFace != "" {
		b.rememberAccountAvatar(entry.Site, entry.AuthorUID, entry.AuthorFace)
	}

	cacheState := WatchLaterCacheQueued
	libRefKey := ""
	coverRel := ""
	if b.lib != nil {
		if libMeta, hasLib, lErr := b.lib.GetItemMetaOnly(entry.ItemKey); lErr == nil && hasLib && libMeta.Status == "complete" {
			cacheState = WatchLaterCacheLibraryRef
			libRefKey = libMeta.ItemKey
			coverRel = extractWatchLaterCoverRel(libMeta)
		}
	}

	if entry.DouyinWork != nil && b.douyinWorkCache != nil {
		b.douyinWorkCache.put(entry.DouyinWork, b.preferredDouyinCodec())
	}
	if entry.WeiboPost != nil && b.weiboPostCache != nil {
		b.weiboPostCache.put(entry.WeiboPost, b.preferredWeiboCodec(), b.currentWeiboMaxResolution(), b.weiboRemoveWatermarkEnabled())
	}
	if entry.XPost != nil && b.xPostCache != nil {
		b.xPostCache.put(entry.XPost, false)
	}

	nowUnix := rt.clock.Now().UTC().Unix()
	upserted, _, err := rt.store.UpsertDiscovered(WatchLaterItemDTO{
		ItemKey:        entry.ItemKey,
		Site:           entry.Site,
		Kind:           entry.Kind,
		RawID:          entry.RawID,
		AltID:          entry.AltID,
		AuthorUID:      entry.AuthorUID,
		AuthorName:     entry.AuthorName,
		AuthorUniqueID: entry.AuthorUniqueID,
		Title:          entry.Title,
		CanonicalURL:   entry.CanonicalURL,
		MediaKind:      entry.MediaKind,
		CoverRel:       coverRel,
		BookmarkedAt:   nowUnix,
		PubTs:          entry.PubTs,
		DurationSec:    entry.DurationSec,
		InboxState:     WatchLaterInboxUnread,
		CacheState:     cacheState,
		RemoteState:    WatchLaterRemoteLocalOnly,
		LibraryRefKey:  libRefKey,
	})
	if err != nil {
		return WatchLaterItemDTO{}, err
	}

	// If the item previously existed as dismissed or promoted, restore it as unread.
	if upserted.InboxState == WatchLaterInboxDismissed || upserted.InboxState == WatchLaterInboxPromoted {
		if restored, ok, uErr := rt.store.UpdateItem(upserted.ItemKey, func(it *WatchLaterItemDTO) error {
			it.InboxState = WatchLaterInboxUnread
			it.BookmarkedAt = nowUnix
			it.LastError = ""
			if libRefKey != "" {
				it.CacheState = WatchLaterCacheLibraryRef
				it.LibraryRefKey = libRefKey
				it.SizeBytes = 0
			} else if it.CacheState != WatchLaterCacheCached && it.CacheState != WatchLaterCachePartial {
				it.CacheState = WatchLaterCacheQueued
				it.LibraryRefKey = ""
			}
			return nil
		}); uErr == nil && ok {
			upserted = restored
		}
	}

	if upserted.CacheState == WatchLaterCacheQueued && upserted.LibraryRefKey == "" {
		if enqErr := rt.enqueueWatchLaterDownload(ctx, upserted, "manual", entry); enqErr != nil {
			if ctx.Err() == nil {
				upserted = rt.recordEnqueueFailure(upserted, "manual", enqErr)
			}
			return b.enrichWatchLaterItem(rt, upserted), enqErr
		}
	}

	if b.events != nil {
		b.events.PublishSite(EventWatchLaterUpdated, upserted.Site, "added:"+upserted.ItemKey)
	}
	return b.enrichWatchLaterItem(rt, upserted), nil
}

func (b *Backend) resolveLinkForWatchLater(ctx context.Context, siteID site.ID, normalizedInput string) (wlRemoteEntry, error) {
	probeCtx := site.WithManualTask(ctx)
	switch siteID {
	case site.Bilibili:
		target, err := b.bili.ResolveLink(probeCtx, normalizedInput)
		if err != nil {
			return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.Bilibili, err)
		}
		if target.Unsupported {
			return wlRemoteEntry{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnsupportedLink, Unsupported: true, Message: firstNonEmpty(target.Reason, "不支持将该哔哩哔哩链接加入稍后再看")}
		}
		switch target.Kind {
		case "video":
			vd, err := b.bili.VideoDetail(probeCtx, target.ID)
			if err != nil {
				return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.Bilibili, err)
			}
			_ = b.finishManualSiteRequest(ctx, site.Bilibili, nil)
			if vd.IsUpowerLocked() {
				return wlRemoteEntry{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindForbidden, Message: "该视频为充电专属内容，当前账号无法缓存"}
			}
			return wlRemoteEntry{
				ItemKey:      library.CanonicalItemKey(string(site.Bilibili), "video", vd.BVID),
				Site:         string(site.Bilibili),
				Kind:         "video",
				RawID:        vd.BVID,
				AltID:        midString(vd.AID),
				AuthorUID:    midString(vd.Author.Mid),
				AuthorName:   vd.Author.Name,
				AuthorFace:   vd.Author.Face,
				Title:        vd.Title,
				CanonicalURL: "https://www.bilibili.com/video/" + vd.BVID,
				MediaKind:    "video",
				PubTs:        vd.PubTs,
				DurationSec:  vd.Duration,
			}, nil
		case "dynamic":
			dyn, err := b.bili.DynamicDetail(probeCtx, target.ID)
			if err != nil {
				return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.Bilibili, err)
			}
			_ = b.finishManualSiteRequest(ctx, site.Bilibili, nil)
			if dyn.Blocked {
				return wlRemoteEntry{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindForbidden, Message: firstNonEmpty(dyn.BlockedHint, "该动态不可访问")}
			}
			mediaKind := "text"
			if len(dyn.Images) > 0 {
				mediaKind = "image"
			}
			return wlRemoteEntry{
				ItemKey:      library.CanonicalItemKey(string(site.Bilibili), "dynamic", dyn.ID),
				Site:         string(site.Bilibili),
				Kind:         "dynamic",
				RawID:        dyn.ID,
				AuthorUID:    midString(dyn.Author.Mid),
				AuthorName:   dyn.Author.Name,
				AuthorFace:   dyn.Author.Face,
				Title:        firstLine(firstNonEmpty(dyn.Title, dyn.Text, "哔哩哔哩动态 "+dyn.ID)),
				CanonicalURL: "https://www.bilibili.com/opus/" + dyn.ID,
				MediaKind:    mediaKind,
				PubTs:        dyn.PubTs,
			}, nil
		default:
			return wlRemoteEntry{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindUnsupportedLink, Unsupported: true, Message: "仅支持将单个视频或动态链接加入稍后再看"}
		}

	case site.Douyin:
		target, err := b.douyin.ResolveLink(probeCtx, normalizedInput)
		if err != nil {
			return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.Douyin, err)
		}
		if target.Unsupported || (target.Kind != "video" && target.Kind != "note") {
			return wlRemoteEntry{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnsupportedLink, Unsupported: true, Message: firstNonEmpty(target.Reason, "仅支持将单个抖音视频或图文作品加入稍后再看")}
		}
		detail, err := b.douyin.GetWorkDetail(probeCtx, target.ID, douyin.StreamSelectOptions{PreferredCodec: b.preferredDouyinCodec()})
		if err != nil {
			return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.Douyin, err)
		}
		_ = b.finishManualSiteRequest(ctx, site.Douyin, nil)
		if detail == nil || detail.Uncacheable || detail.Kind == douyin.WorkKindUnsupported {
			reason := "该抖音作品暂不支持缓存"
			if detail != nil && detail.UncacheableReason != "" {
				reason = detail.UncacheableReason
			}
			return wlRemoteEntry{}, &site.Error{Site: site.Douyin, Kind: site.ErrKindUnavailable, Message: reason}
		}
		kind := "video"
		mediaKind := "video"
		if detail.Kind == douyin.WorkKindNote || len(detail.Pages) > 0 {
			kind = "dynamic"
			mediaKind = "image"
		}
		dCopy := *detail
		return wlRemoteEntry{
			ItemKey:        library.CanonicalItemKey(string(site.Douyin), kind, detail.ID),
			Site:           string(site.Douyin),
			Kind:           kind,
			RawID:          detail.ID,
			AuthorUID:      detail.Author.SecUID,
			AuthorName:     detail.Author.Nickname,
			AuthorUniqueID: firstNonEmpty(detail.Author.UniqueID, detail.Author.ShortID),
			AuthorFace:     detail.Author.AvatarURL,
			Title:          firstNonEmpty(detail.Title, detail.Desc, "抖音作品 "+detail.ID),
			CanonicalURL:   firstNonEmpty(detail.CanonicalURL, "https://www.douyin.com/video/"+detail.ID),
			MediaKind:      mediaKind,
			PubTs:          detail.CreateTime,
			DurationSec:    detail.DurationSec,
			DouyinWork:     &dCopy,
		}, nil

	case site.Weibo:
		target, err := b.weibo.ResolveLink(probeCtx, normalizedInput)
		if err != nil {
			return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.Weibo, err)
		}
		if target.Unsupported {
			return wlRemoteEntry{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnsupportedLink, Unsupported: true, Message: firstNonEmpty(target.Reason, "不支持将该微博链接加入稍后再看")}
		}
		opt := weibo.PostOptions{
			StreamOptions: weibo.StreamSelectOptions{
				PreferredCodec: b.preferredWeiboCodec(),
				MaxResolution:  b.currentWeiboMaxResolution(),
			},
		}
		switch target.Kind {
		case "dynamic":
			post, err := b.weibo.GetPost(probeCtx, target.ID, opt)
			if err != nil {
				return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.Weibo, err)
			}
			_ = b.finishManualSiteRequest(ctx, site.Weibo, nil)
			if post == nil || post.Unavailable {
				reason := "该微博不可访问或已删除"
				if post != nil && post.UnavailableReason != "" {
					reason = post.UnavailableReason
				}
				return wlRemoteEntry{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: reason}
			}
			pCopy := *post
			imgs, vid := post.EffectiveMedia()
			mediaKind := "text"
			switch {
			case vid != nil && len(imgs) > 0:
				mediaKind = "mixed"
			case vid != nil:
				mediaKind = "video"
			case len(imgs) > 0:
				mediaKind = "image"
			}
			dur := 0
			if vid != nil && vid.DurationSec > 0 {
				dur = vid.DurationSec
			}
			return wlRemoteEntry{
				ItemKey:      weibo.PostItemKey(post.Mid),
				Site:         string(site.Weibo),
				Kind:         "dynamic",
				RawID:        post.Mid,
				AuthorUID:    post.Author.UID,
				AuthorName:   post.Author.ScreenName,
				AuthorFace:   post.Author.AvatarURL,
				Title:        firstLine(firstNonEmpty(post.Text, "微博 "+post.Mid)),
				CanonicalURL: firstNonEmpty(post.CanonicalURL, "https://weibo.com/detail/"+post.Mid),
				MediaKind:    mediaKind,
				PubTs:        post.CreatedAt,
				DurationSec:  dur,
				WeiboPost:    &pCopy,
			}, nil
		case "video":
			vr, err := b.weibo.GetVideo(probeCtx, target.ID, opt)
			if err != nil {
				return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.Weibo, err)
			}
			_ = b.finishManualSiteRequest(ctx, site.Weibo, nil)
			if vr == nil {
				return wlRemoteEntry{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnavailable, Message: "该微博视频不可访问"}
			}
			if vr.HostPost != nil && !vr.HostPost.Unavailable {
				post := vr.HostPost
				pCopy := *post
				dur := 0
				if vr.Video != nil && vr.Video.DurationSec > 0 {
					dur = vr.Video.DurationSec
				}
				return wlRemoteEntry{
					ItemKey:      weibo.PostItemKey(post.Mid),
					Site:         string(site.Weibo),
					Kind:         "dynamic",
					RawID:        post.Mid,
					AuthorUID:    post.Author.UID,
					AuthorName:   post.Author.ScreenName,
					AuthorFace:   post.Author.AvatarURL,
					Title:        firstLine(firstNonEmpty(post.Text, vr.Title, "微博 "+post.Mid)),
					CanonicalURL: firstNonEmpty(post.CanonicalURL, "https://weibo.com/detail/"+post.Mid),
					MediaKind:    "video",
					PubTs:        post.CreatedAt,
					DurationSec:  dur,
					WeiboPost:    &pCopy,
				}, nil
			}
			rawID := strings.ReplaceAll(strings.TrimSpace(vr.ObjectID), ":", "_")
			dur := 0
			if vr.Video != nil {
				dur = vr.Video.DurationSec
			}
			return wlRemoteEntry{
				ItemKey:      library.CanonicalItemKey(string(site.Weibo), "video", rawID),
				Site:         string(site.Weibo),
				Kind:         "video",
				RawID:        rawID,
				AuthorUID:    vr.AuthorUID,
				AuthorName:   vr.AuthorName,
				Title:        firstNonEmpty(vr.Title, "微博视频 "+vr.ObjectID),
				CanonicalURL: firstNonEmpty(vr.CanonicalURL, "https://weibo.com/tv/show/"+vr.ObjectID),
				MediaKind:    "video",
				DurationSec:  dur,
			}, nil
		default:
			return wlRemoteEntry{}, &site.Error{Site: site.Weibo, Kind: site.ErrKindUnsupportedLink, Unsupported: true, Message: "仅支持将单条微博或微博视频加入稍后再看"}
		}

	case site.X:
		target, err := b.x.ResolveLink(probeCtx, normalizedInput)
		if err != nil {
			return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.X, err)
		}
		if target.Unsupported || target.Kind != "dynamic" {
			return wlRemoteEntry{}, &site.Error{Site: site.X, Kind: site.ErrKindUnsupportedLink, Unsupported: true, Message: firstNonEmpty(target.Reason, "仅支持将单条 X 帖子加入稍后再看")}
		}
		post, err := b.x.GetPost(probeCtx, target.ID)
		if err != nil {
			return wlRemoteEntry{}, b.finishManualSiteRequest(ctx, site.X, err)
		}
		_ = b.finishManualSiteRequest(ctx, site.X, nil)
		if post == nil || post.Unavailable {
			reason := "该 X 帖子不可访问或已删除"
			if post != nil && post.UnavailableReason != "" {
				reason = post.UnavailableReason
			}
			return wlRemoteEntry{}, &site.Error{Site: site.X, Kind: site.ErrKindUnavailable, Message: reason}
		}
		pCopy := *post
		title := firstLine(firstNonEmpty(post.Text, "X 帖子 "+post.ID))
		if post.Article != nil && strings.TrimSpace(post.Article.Title) != "" {
			title = post.Article.Title
		}
		return wlRemoteEntry{
			ItemKey:        x.PostItemKey(post.ID),
			Site:           string(site.X),
			Kind:           "dynamic",
			RawID:          post.ID,
			AuthorUID:      post.Author.RestID,
			AuthorName:     firstNonEmpty(post.Author.Name, post.Author.ScreenName, post.Author.RestID),
			AuthorUniqueID: post.Author.ScreenName,
			AuthorFace:     post.Author.AvatarURL,
			Title:          title,
			CanonicalURL:   firstNonEmpty(post.CanonicalURL, "https://x.com/i/web/status/"+post.ID),
			MediaKind:      inferXPostMediaKind(post),
			PubTs:          post.CreatedAt,
			DurationSec:    inferXPostDurationSec(post),
			XPost:          &pCopy,
		}, nil

	default:
		return wlRemoteEntry{}, &site.Error{Site: siteID, Kind: site.ErrKindUnsupportedLink, Unsupported: true, Message: "不支持的站点链接"}
	}
}

// UpdateWatchLaterProgress saves playback/reading resume position and advances
// unread (or legacy done) items to in_progress. Watch Later never auto-marks
// items as done.
func (b *Backend) UpdateWatchLaterProgress(key string, req WatchLaterProgressUpdate) (WatchLaterItemDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterItemDTO{}, err
	}

	updated, ok, err := rt.store.UpdateItem(key, func(it *WatchLaterItemDTO) error {
		if req.ResumeSec != nil {
			v := *req.ResumeSec
			if v < 0 {
				v = 0
			}
			it.ResumeSec = v
		}
		if req.ResumePart != nil {
			v := *req.ResumePart
			if v < 0 {
				v = 0
			}
			it.ResumePart = v
		}
		if req.ResumePage != nil {
			v := *req.ResumePage
			if v < 0 {
				v = 0
			}
			it.ResumePage = v
		}
		if req.DurationSec != nil && *req.DurationSec > 0 {
			it.DurationSec = *req.DurationSec
		}

		if (it.InboxState == WatchLaterInboxUnread || it.InboxState == WatchLaterInboxDone) && (it.ResumeSec > 0 || it.ResumePart > 1 || it.ResumePage > 1) {
			it.InboxState = WatchLaterInboxInProgress
		}
		return nil
	})
	if err != nil {
		return WatchLaterItemDTO{}, err
	}
	if !ok {
		return WatchLaterItemDTO{}, &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该稍后再看条目"}
	}
	if b.events != nil {
		b.events.PublishSite(EventWatchLaterUpdated, updated.Site, "progress:"+updated.ItemKey)
	}
	return b.enrichWatchLaterItem(rt, updated), nil
}

// SetWatchLaterState updates inbox state, task disposition, pin or note.
func (b *Backend) SetWatchLaterState(key string, patch WatchLaterStatePatch) (WatchLaterItemDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterItemDTO{}, err
	}
	if patch.InboxState != nil && !isWatchLaterEditableInboxState(*patch.InboxState) {
		return WatchLaterItemDTO{}, &site.Error{
			Kind:    site.ErrKindBadRequest,
			Message: "无效的稍后再看状态，仅支持 unread / in_progress",
		}
	}
	if patch.TaskAction != nil && *patch.TaskAction != "" && rt.hasActiveDownloadTaskForItem(key) {
		return WatchLaterItemDTO{}, &site.Error{Kind: site.ErrKindConflict, Message: "已有进行中的任务，请刷新后再试"}
	}
	updated, ok, err := rt.store.UpdateItem(key, func(it *WatchLaterItemDTO) error {
		if patch.TaskAction != nil {
			action := *patch.TaskAction
			if action != "" && action != WatchLaterIgnored && action != WatchLaterRetryOnSync {
				return &site.Error{Kind: site.ErrKindBadRequest, Message: "无效的任务操作"}
			}
			if it.InboxState == WatchLaterInboxDismissed || it.InboxState == WatchLaterInboxPromoted || (it.CacheState != WatchLaterCachePartial && it.CacheState != WatchLaterCacheFailed && it.CacheState != WatchLaterCacheNeverCachedDead) {
				return &site.Error{Kind: site.ErrKindConflict, Message: "缓存状态已变化，请刷新后再试"}
			}
			it.TaskAction = action
		}
		if patch.InboxState != nil {
			it.InboxState = strings.ToLower(strings.TrimSpace(*patch.InboxState))
		}
		if patch.Pinned != nil {
			it.Pinned = *patch.Pinned
		}
		if patch.Note != nil {
			it.Note = *patch.Note
		}
		return nil
	})
	if err != nil {
		return WatchLaterItemDTO{}, err
	}
	if !ok {
		return WatchLaterItemDTO{}, &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该稍后再看条目"}
	}
	if b.events != nil {
		b.events.PublishSite(EventWatchLaterUpdated, updated.Site, "state:"+updated.ItemKey)
	}
	return b.enrichWatchLaterItem(rt, updated), nil
}

// KeepWatchLaterDownload accepts the whole item, preserving the manifest's missing-file details.
func (b *Backend) KeepWatchLaterDownload(ctx context.Context, itemKey string) error {
	rt, err := b.requireWatchLater()
	if err != nil {
		return err
	}
	if rt.dl == nil || rt.libStore == nil {
		return errWatchLaterUnavailable
	}
	unlock, err := rt.dl.LockItem(ctx, itemKey)
	if err != nil {
		return err
	}
	defer unlock()
	tasks, err := rt.dl.ListNonTerminalTasks()
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if watchLaterTaskItemKey(task) == itemKey && task.Status != "failed" && task.Status != "partial" {
			return errors.New("该条目还有下载任务，请先等待下载结束")
		}
	}
	meta, ok, err := rt.libStore.GetItemMetaOnly(itemKey)
	if err != nil {
		return err
	}
	if !ok || !library.CanKeepLocalOnDisk(meta, meta.Kind) {
		return errors.New("未找到可保留的本地内容")
	}
	_, found, err := rt.store.UpdateItem(itemKey, func(it *WatchLaterItemDTO) error {
		if it.InboxState == WatchLaterInboxDismissed || it.InboxState == WatchLaterInboxPromoted ||
			(it.CacheState != WatchLaterCachePartial && it.CacheState != WatchLaterCacheFailed && it.CacheState != WatchLaterCacheCached) {
			return errors.New("条目状态已变化，请刷新后重试")
		}
		it.CacheState = WatchLaterCacheCached
		it.LastError = ""
		it.SizeBytes = meta.TotalBytes
		return nil
	})
	if err != nil {
		return err
	}
	if !found {
		return errors.New("稍后再看条目已移出")
	}
	if b.events != nil {
		b.events.Publish(EventWatchLaterUpdated, "keep:"+itemKey)
		b.events.Publish(EventWatchLaterTasksUpdated, "keep:"+itemKey)
	}
	return nil
}

// A completed main-library copy takes precedence over retrying the download.
func (rt *watchLaterRuntime) reuseMainCache(key string) (bool, error) {
	if rt.b.lib == nil {
		return false, nil
	}
	meta, ok, err := rt.b.lib.GetItemMetaOnly(key)
	if err != nil || !ok || meta.Status != "complete" {
		return false, err
	}
	_, _, err = rt.store.UpdateItem(key, func(cur *WatchLaterItemDTO) error {
		cur.CacheState = WatchLaterCacheLibraryRef
		cur.LibraryRefKey = meta.ItemKey
		cur.SizeBytes = 0
		cur.LastError = ""
		return nil
	})
	return true, err
}

// RetryWatchLaterCache manually retries caching for queued/failed/partial Watch-Later items.
func (b *Backend) RetryWatchLaterCache(ctx context.Context, keys []string) (int, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return 0, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cleanKeys := uniqueNonEmptyStrings(keys)
	if len(cleanKeys) == 0 {
		return 0, nil
	}
	enqueued := 0
	var retryErr error
	for _, k := range cleanKeys {
		if err := ctx.Err(); err != nil {
			return enqueued, err
		}
		it, ok, gErr := rt.store.GetItem(k)
		if gErr != nil {
			retryErr = gErr
			continue
		}
		if !ok || it.InboxState == WatchLaterInboxDismissed || it.InboxState == WatchLaterInboxPromoted {
			continue
		}
		if it.CacheState == WatchLaterCacheCached || it.CacheState == WatchLaterCacheLibraryRef || it.CacheState == WatchLaterCacheNeverCachedDead {
			continue
		}
		if reused, err := rt.reuseMainCache(k); err != nil {
			retryErr = err
			continue
		} else if reused {
			continue
		}
		if err := rt.enqueueWatchLaterDownload(ctx, it, "manual", wlRemoteEntry{}); err == nil {
			_, _, _ = rt.store.UpdateItem(it.ItemKey, func(cur *WatchLaterItemDTO) error {
				if cur.CacheState == it.CacheState && cur.InboxState == it.InboxState && cur.CacheState != WatchLaterCachePartial {
					cur.TaskAction = ""
					cur.CacheState = WatchLaterCacheQueued
					cur.LastError = ""
				}
				return nil
			})
			enqueued++
		} else {
			if ctx.Err() == nil {
				rt.recordEnqueueFailure(it, "manual", err)
			}
			retryErr = err
		}
	}
	if enqueued > 0 && b.events != nil {
		b.events.Publish(EventWatchLaterUpdated, "retry:"+strconv.Itoa(enqueued))
	}
	if enqueued == 0 {
		return 0, retryErr
	}
	return enqueued, nil
}

// Task progress is transient. A saved copy still needs protection during a retry.
func (it *WatchLaterItemDTO) restoreLocalCache(meta library.ItemMetadata) {
	switch meta.Status {
	case "complete":
		it.CacheState = WatchLaterCacheCached
	case "partial":
		it.CacheState = WatchLaterCachePartial
	default:
		return
	}
	it.SizeBytes = meta.TotalBytes
	it.RescuedOffline = IsWatchLaterRescuedOffline(it.CacheState, it.RemoteState)
}

// Recover the state of older retries whose progress overwrote the cache state.
func (rt *watchLaterRuntime) itemForRemoval(key string) (WatchLaterItemDTO, bool, error) {
	it, ok, err := rt.store.GetItem(key)
	if err != nil || !ok || rt.libStore == nil || it.RescuedOffline || it.CacheState == WatchLaterCacheLibraryRef || it.InboxState == WatchLaterInboxDismissed || it.InboxState == WatchLaterInboxPromoted {
		return it, ok, err
	}
	if it.RemoteState != WatchLaterRemoteUpstreamDeleted && it.RemoteState != WatchLaterRemoteUpstreamUnavailable {
		return it, true, nil
	}
	meta, found, err := rt.libStore.GetItemMetaOnly(key)
	if err != nil || !found {
		return it, true, err
	}
	return rt.store.UpdateItem(key, func(cur *WatchLaterItemDTO) error {
		if cur.CacheState != WatchLaterCacheLibraryRef && cur.InboxState != WatchLaterInboxDismissed && cur.InboxState != WatchLaterInboxPromoted {
			cur.restoreLocalCache(meta)
		}
		return nil
	})
}

// DeleteWatchLaterItems deletes Watch-Later entries and their isolated offline cache files.
// Safety guard: if ANY requested item is a rescued offline orphan (RescuedOffline == true)
// and allowDeleteOrphans is false, ZERO items are deleted and ErrKindConflict is returned
// along with BlockedOrphans so the UI can prompt the user to promote or explicitly confirm.
// Deleting a library_ref entry NEVER touches files in the main Media Library.
func (b *Backend) DeleteWatchLaterItems(keys []string, allowDeleteOrphans bool) (WatchLaterDeleteResult, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterDeleteResult{}, err
	}
	cleanKeys := uniqueNonEmptyStrings(keys)
	if len(cleanKeys) == 0 {
		return WatchLaterDeleteResult{}, nil
	}

	targets := make([]WatchLaterItemDTO, 0, len(cleanKeys))
	var blockedOrphans []WatchLaterItemDTO
	for _, k := range cleanKeys {
		it, ok, gErr := rt.itemForRemoval(k)
		if gErr != nil {
			return WatchLaterDeleteResult{}, gErr
		}
		if !ok {
			continue
		}
		targets = append(targets, it)
		if it.RescuedOffline && it.InboxState != WatchLaterInboxDismissed && it.InboxState != WatchLaterInboxPromoted {
			blockedOrphans = append(blockedOrphans, it)
		}
	}

	if len(blockedOrphans) > 0 && !allowDeleteOrphans {
		return WatchLaterDeleteResult{
			BlockedOrphans: blockedOrphans,
		}, &site.Error{
			Kind:    site.ErrKindConflict,
			Message: fmt.Sprintf("包含 %d 条全网已失效但本地已抢救的孤本，删除后无法重新下载，请先转入媒体库或二次确认删除", len(blockedOrphans)),
		}
	}

	res := WatchLaterDeleteResult{
		DeletedKeys: make([]string, 0, len(targets)),
	}
	for _, it := range targets {
		unlockWL, lErr := rt.dl.LockItem(context.Background(), it.ItemKey)
		if lErr != nil {
			return res, lErr
		}
		fresh, exists, gErr := rt.itemForRemoval(it.ItemKey)
		if gErr != nil {
			unlockWL()
			return res, gErr
		}
		if !exists {
			unlockWL()
			continue
		}
		if !allowDeleteOrphans && fresh.RescuedOffline && fresh.InboxState != WatchLaterInboxDismissed && fresh.InboxState != WatchLaterInboxPromoted {
			unlockWL()
			res.BlockedOrphans = append(res.BlockedOrphans, fresh)
			return res, &site.Error{
				Kind:    site.ErrKindConflict,
				Message: "该条目已变为源站失效的本机孤本，已中止删除，请先转入媒体库或二次确认删除",
			}
		}

		rt.cancelDownloadTasksForItem(it.ItemKey)
		var freed int64
		if fresh.CacheState != WatchLaterCacheLibraryRef && rt.libStore != nil {
			freed = fresh.SizeBytes
			if wlMeta, hasWL, err := rt.libStore.GetItemMetaOnly(fresh.ItemKey); err != nil {
				unlockWL()
				return res, err
			} else if hasWL {
				if wlMeta.TotalBytes > freed {
					freed = wlMeta.TotalBytes
				}
				if err := rt.libStore.DeleteItem(fresh.ItemKey, true); err != nil {
					unlockWL()
					return res, err
				}
			}
		}

		_, _, uErr := rt.store.UpdateItem(fresh.ItemKey, func(cur *WatchLaterItemDTO) error {
			cur.InboxState = WatchLaterInboxDismissed
			cur.SizeBytes = 0
			cur.LibraryRefKey = ""
			cur.LastError = ""
			if cur.CacheState != WatchLaterCacheNeverCachedDead {
				cur.CacheState = WatchLaterCacheQueued
			}
			return nil
		})
		unlockWL()
		if uErr != nil {
			return res, uErr
		}

		res.DeletedKeys = append(res.DeletedKeys, fresh.ItemKey)
		res.FreedBytes += freed
	}

	if len(res.DeletedKeys) > 0 {
		b.pruneAccountAvatars()
		if b.events != nil {
			b.events.Publish(EventWatchLaterUpdated, "deleted")
		}
	}
	return res, nil
}

// CleanWatchLaterBatch previews (DryRun=true) or deletes Watch-Later items matching
// mode ("removed_from_account"). Rescued offline orphans are skipped by default
// unless opts.IncludeOrphans is explicitly true.
func (b *Backend) CleanWatchLaterBatch(opts WatchLaterCleanBatchOptions) (WatchLaterCleanBatchResult, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterCleanBatchResult{}, err
	}
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode != WatchLaterCleanModeRemovedFromAccount {
		return WatchLaterCleanBatchResult{}, &site.Error{
			Kind:    site.ErrKindBadRequest,
			Message: fmt.Sprintf("不支持的批量清理模式：%s", opts.Mode),
		}
	}
	candidates, err := rt.store.ListBatchCleanCandidates(mode, opts.Site)
	if err != nil {
		return WatchLaterCleanBatchResult{}, err
	}

	res := WatchLaterCleanBatchResult{
		Mode:   mode,
		DryRun: opts.DryRun,
	}
	targetKeys := make([]string, 0, len(candidates))
	for _, it := range candidates {
		if it.RescuedOffline && !opts.IncludeOrphans {
			res.SkippedOrphanCount++
			continue
		}
		targetKeys = append(targetKeys, it.ItemKey)
		res.MatchedCount++
		if it.CacheState != WatchLaterCacheLibraryRef {
			res.ReclaimableBytes += it.SizeBytes
		}
	}
	if opts.DryRun || len(targetKeys) == 0 {
		return res, nil
	}

	delRes, err := b.DeleteWatchLaterItems(targetKeys, opts.IncludeOrphans)
	res.DeletedCount = len(delRes.DeletedKeys)
	res.FreedBytes = delRes.FreedBytes
	res.DeletedKeys = delRes.DeletedKeys
	return res, err
}
