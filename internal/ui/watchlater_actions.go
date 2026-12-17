package ui

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/player"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

const watchLaterPageSize = 60

func watchLaterSiteParam(siteFilter string) string {
	norm := normalizeSiteFilter(siteFilter)
	if norm == "all" {
		return ""
	}
	return norm
}

func (a *App) watchLaterInPlaceLimit() int {
	n := len(a.WatchLater.Items)
	if n < watchLaterPageSize {
		return watchLaterPageSize
	}
	if n > 600 {
		return 600
	}
	return n
}

func (a *App) currentWatchLaterFilter(limit, offset int) service.WatchLaterListFilter {
	siteParam := watchLaterSiteParam(a.WatchLater.SiteFilter)
	if a.WatchLater.AuthorFilter != "" && a.WatchLater.AuthorFilterSite != "" {
		siteParam = normalizeSiteIDUI(a.WatchLater.AuthorFilterSite)
	}
	return service.WatchLaterListFilter{
		Group:          normalizeWatchLaterGroup(a.WatchLater.Group),
		Site:           siteParam,
		MediaKind:      strings.TrimSpace(a.WatchLater.MediaKind),
		DurationBucket: strings.TrimSpace(a.WatchLater.DurationBucket),
		AuthorUID:      strings.TrimSpace(a.WatchLater.AuthorFilter),
		Keyword:        strings.TrimSpace(a.WatchLater.CommittedQuery),
		Sort:           normalizeWatchLaterSort(a.WatchLater.Sort),
		Limit:          limit,
		Offset:         offset,
	}
}

func watchLaterListFilterEqual(x, y service.WatchLaterListFilter) bool {
	return x.Group == y.Group &&
		x.Site == y.Site &&
		x.MediaKind == y.MediaKind &&
		x.DurationBucket == y.DurationBucket &&
		x.AuthorUID == y.AuthorUID &&
		x.Keyword == y.Keyword &&
		x.Sort == y.Sort &&
		x.Offset == y.Offset
}

func (a *App) isWatchLaterCachingView() bool {
	return normalizeWatchLaterViewMode(a.WatchLater.ViewMode) == WatchLaterViewTime &&
		a.WatchLater.AuthorFilter == "" &&
		normalizeWatchLaterGroup(a.WatchLater.Group) == service.WatchLaterGroupCaching
}

func watchLaterSnapshotHasTaskID(snap service.WatchLaterTasksSnapshot, taskID string) bool {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return false
	}
	for _, e := range snap.Active {
		if e.TaskID == taskID {
			return true
		}
	}
	for _, e := range snap.Failed {
		if e.TaskID == taskID {
			return true
		}
	}
	return false
}

func (a *App) applyWatchLaterTasksBgRefreshResult(res bgRefreshResult) {
	a.WatchLater.TasksLoading = false
	if res.wlTasksErr != nil {
		a.WatchLater.TasksLoadError = userErrorText(res.wlTasksErr)
	} else {
		a.WatchLater.TasksLoadError = ""
		a.WatchLater.TasksSnapshot = res.wlTasks
		if a.WatchLater.ExpandedTaskID != "" && !watchLaterSnapshotHasTaskID(res.wlTasks, a.WatchLater.ExpandedTaskID) {
			a.WatchLater.ExpandedTaskID = ""
			a.WatchLater.TaskDetailID = ""
			a.WatchLater.TaskDetail = nil
			a.WatchLater.TaskDetailLoading = false
			a.WatchLater.TaskDetailError = ""
		}
	}
	if res.wlExpandedTaskID != "" && res.wlExpandedTaskID == a.WatchLater.ExpandedTaskID {
		a.WatchLater.TaskDetailLoading = false
		if res.wlTaskDetailErr != nil {
			a.WatchLater.TaskDetailError = userErrorText(res.wlTaskDetailErr)
		} else {
			a.WatchLater.TaskDetailError = ""
			a.WatchLater.TaskDetailID = res.wlExpandedTaskID
			a.WatchLater.TaskDetail = res.wlTaskDetail
		}
	}
	if res.wlTasksDirtyGen >= a.watchLaterTasksDirtyGen {
		a.watchLaterTasksDirty = false
	}
}

func (a *App) refreshWatchLaterTasksSync() {
	if a.backend == nil {
		return
	}
	a.WatchLater.TasksLoading = false
	snap, err := a.backend.ListWatchLaterTasks(context.Background())
	if err != nil {
		a.WatchLater.TasksLoadError = userErrorText(err)
	} else {
		a.WatchLater.TasksLoadError = ""
		a.WatchLater.TasksSnapshot = snap
		if a.WatchLater.ExpandedTaskID != "" && !watchLaterSnapshotHasTaskID(snap, a.WatchLater.ExpandedTaskID) {
			a.WatchLater.ExpandedTaskID = ""
			a.WatchLater.TaskDetailID = ""
			a.WatchLater.TaskDetail = nil
			a.WatchLater.TaskDetailLoading = false
			a.WatchLater.TaskDetailError = ""
		}
	}
	if taskID := a.WatchLater.ExpandedTaskID; taskID != "" {
		a.WatchLater.TaskDetailLoading = false
		det, dErr := a.backend.GetWatchLaterTaskDetail(context.Background(), taskID)
		if dErr != nil {
			a.WatchLater.TaskDetailError = userErrorText(dErr)
		} else {
			a.WatchLater.TaskDetailError = ""
			a.WatchLater.TaskDetailID = taskID
			a.WatchLater.TaskDetail = det
		}
	}
	a.watchLaterTasksDirty = false
}

func (a *App) applyWatchLaterBgRefreshResult(res bgRefreshResult) {
	a.WatchLater.Loading = false
	if res.wlStatsErr == nil {
		a.WatchLater.Stats = res.wlStats
	}
	if res.wlSyncStates != nil {
		a.WatchLater.SyncStates = res.wlSyncStates
	}
	a.WatchLater.VerifyStatus = res.wlVerify
	if !res.wlStatsOnly && a.CurrentRoute == RouteWatchLater {
		curMode := normalizeWatchLaterViewMode(a.WatchLater.ViewMode)
		if res.wlViewMode == curMode {
			if curMode == WatchLaterViewAuthors {
				if normalizeSiteFilter(a.WatchLater.SiteFilter) == normalizeSiteFilter(res.wlSiteFilter) {
					if res.wlAuthorsErr != nil {
						a.WatchLater.LoadError = userErrorText(res.wlAuthorsErr)
					} else {
						a.WatchLater.LoadError = ""
						a.WatchLater.Authors = res.wlAuthors
					}
				}
			} else if !a.isWatchLaterCachingView() {
				curLimit := a.watchLaterInPlaceLimit()
				curFilter := a.currentWatchLaterFilter(curLimit, 0)
				if watchLaterListFilterEqual(curFilter, res.wlFilter) && res.wlFilter.Limit >= curLimit {
					if res.wlItemsErr != nil {
						a.WatchLater.LoadError = userErrorText(res.wlItemsErr)
					} else {
						a.WatchLater.LoadError = ""
						a.WatchLater.Items = res.wlItems.Items
						a.WatchLater.Total = res.wlItems.Total
						a.WatchLater.HasMore = res.wlItems.HasMore
						a.reconcileWatchLaterSelection()
					}
				}
			}
		}
	}
	if res.wlDirtyGen >= a.watchLaterDirtyGen {
		a.watchLaterDirty = false
	}
}

// refreshWatchLaterSync synchronously reloads Watch-Later data from SQLite.
// Only called in headless tests (no dispatcher bound) or explicit sync fallback.
func (a *App) refreshWatchLaterSync() {
	if a.backend == nil {
		return
	}
	a.WatchLater.Loading = false
	if stats, err := a.backend.WatchLaterStats(); err == nil {
		a.WatchLater.Stats = stats
	}
	if states, err := a.backend.WatchLaterSyncStates(); err == nil {
		a.WatchLater.SyncStates = states
	}
	a.WatchLater.VerifyStatus = a.backend.WatchLaterVerifyStatus()
	if a.CurrentRoute == RouteWatchLater {
		if normalizeWatchLaterViewMode(a.WatchLater.ViewMode) == WatchLaterViewAuthors {
			authors, err := a.backend.ListWatchLaterAuthors(watchLaterSiteParam(a.WatchLater.SiteFilter))
			if err != nil {
				a.WatchLater.LoadError = userErrorText(err)
			} else {
				a.WatchLater.LoadError = ""
				a.WatchLater.Authors = authors
			}
		} else if a.isWatchLaterCachingView() {
			a.refreshWatchLaterTasksSync()
		} else {
			filter := a.currentWatchLaterFilter(a.watchLaterInPlaceLimit(), 0)
			res, err := a.backend.ListWatchLater(filter)
			if err != nil {
				a.WatchLater.LoadError = userErrorText(err)
			} else {
				a.WatchLater.LoadError = ""
				a.WatchLater.Items = res.Items
				a.WatchLater.Total = res.Total
				a.WatchLater.HasMore = res.HasMore
				a.reconcileWatchLaterSelection()
			}
		}
	}
	a.watchLaterDirty = false
}

func (a *App) reconcileWatchLaterSelection() {
	items := a.WatchLater.Items
	if len(items) == 0 {
		a.WatchLater.SelectedKey = ""
		return
	}
	if a.WatchLater.SelectedKey == "" {
		return
	}
	for i := range items {
		if items[i].ItemKey == a.WatchLater.SelectedKey {
			return
		}
	}
	a.WatchLater.SelectedKey = items[0].ItemKey
}

func (a *App) loadMoreWatchLaterItems() {
	if a.backend == nil || !a.WatchLater.HasMore || a.isPending("wl-load-more") {
		return
	}
	offset := len(a.WatchLater.Items)
	filter := a.currentWatchLaterFilter(watchLaterPageSize, offset)
	backend := a.backend
	current := func() bool {
		return a.CurrentRoute == RouteWatchLater &&
			normalizeWatchLaterViewMode(a.WatchLater.ViewMode) == WatchLaterViewTime &&
			watchLaterListFilterEqual(a.currentWatchLaterFilter(watchLaterPageSize, offset), filter)
	}
	requestGuarded(a, "wl-load-more", current, func(context.Context) (service.WatchLaterListResult, error) {
		return backend.ListWatchLater(filter)
	}, func(res service.WatchLaterListResult) {
		seen := make(map[string]bool, len(a.WatchLater.Items))
		for _, it := range a.WatchLater.Items {
			seen[it.ItemKey] = true
		}
		for _, it := range res.Items {
			if !seen[it.ItemKey] {
				seen[it.ItemKey] = true
				a.WatchLater.Items = append(a.WatchLater.Items, it)
			}
		}
		a.WatchLater.Total = res.Total
		a.WatchLater.HasMore = res.HasMore
	}, func(err error) {
		a.WatchLater.LoadError = userErrorText(err)
	})
}

func (a *App) reloadWatchLaterForFilterChange() {
	a.WatchLater.closeMenus()
	// Replace ListState by pointer rather than zeroing in place: row click
	// handlers inside ui.List (e.g. author filter buttons) execute while
	// mygo/ui.buildList still holds f := &s.frame for remaining rows and layout.
	a.WatchLater.ListState = &ui.ListState{}
	a.WatchLater.AuthorsListState = &ui.ListState{}
	a.WatchLater.ProgressListState = &ui.ListState{}
	a.WatchLater.SelectedKey = ""
	a.scheduleWatchLaterRefresh()
}

func (a *App) setWatchLaterGroup(group string) {
	norm := normalizeWatchLaterGroup(group)
	changed := a.WatchLater.Group != norm || a.WatchLater.ViewMode != WatchLaterViewTime || a.WatchLater.AuthorFilter != ""
	a.WatchLater.Group = norm
	a.WatchLater.ViewMode = WatchLaterViewTime
	a.WatchLater.AuthorFilter = ""
	a.WatchLater.AuthorFilterSite = ""
	a.WatchLater.AuthorFilterName = ""
	if changed {
		a.reloadWatchLaterForFilterChange()
	}
}

func (a *App) setWatchLaterSiteFilter(siteFilter string) {
	norm := normalizeSiteFilter(siteFilter)
	if a.WatchLater.SiteFilter == norm {
		return
	}
	a.WatchLater.SiteFilter = norm
	a.WatchLater.AuthorFilter = ""
	a.WatchLater.AuthorFilterSite = ""
	a.WatchLater.AuthorFilterName = ""
	a.reloadWatchLaterForFilterChange()
}

func (a *App) setWatchLaterViewMode(mode string) {
	norm := normalizeWatchLaterViewMode(mode)
	if a.WatchLater.ViewMode == norm {
		return
	}
	a.WatchLater.ViewMode = norm
	if norm == WatchLaterViewAuthors {
		a.WatchLater.AuthorFilter = ""
		a.WatchLater.AuthorFilterSite = ""
		a.WatchLater.AuthorFilterName = ""
	}
	a.reloadWatchLaterForFilterChange()
}

func (a *App) setWatchLaterSort(sortKey string) {
	norm := normalizeWatchLaterSort(sortKey)
	if a.WatchLater.Sort == norm {
		return
	}
	a.WatchLater.Sort = norm
	a.reloadWatchLaterForFilterChange()
}

func (a *App) setWatchLaterMediaKind(kind string) {
	kind = strings.ToLower(strings.TrimSpace(kind))
	if a.WatchLater.MediaKind == kind {
		return
	}
	a.WatchLater.MediaKind = kind
	a.reloadWatchLaterForFilterChange()
}

func (a *App) setWatchLaterDurationBucket(bucket string) {
	bucket = strings.ToLower(strings.TrimSpace(bucket))
	if a.WatchLater.DurationBucket == bucket {
		return
	}
	a.WatchLater.DurationBucket = bucket
	a.reloadWatchLaterForFilterChange()
}

func (a *App) filterWatchLaterByAuthor(siteID, authorUID, authorName string) {
	a.WatchLater.ViewMode = WatchLaterViewTime
	a.WatchLater.Group = service.WatchLaterGroupAll
	a.WatchLater.AuthorFilterSite = normalizeSiteIDUI(siteID)
	a.WatchLater.AuthorFilter = strings.TrimSpace(authorUID)
	a.WatchLater.AuthorFilterName = firstNonEmptyStrUI(authorName, authorUID)
	a.reloadWatchLaterForFilterChange()
}

func (a *App) clearWatchLaterAuthorFilter() {
	if a.WatchLater.AuthorFilter == "" {
		return
	}
	a.WatchLater.AuthorFilter = ""
	a.WatchLater.AuthorFilterSite = ""
	a.WatchLater.AuthorFilterName = ""
	a.WatchLater.Group = service.WatchLaterGroupTodo
	a.reloadWatchLaterForFilterChange()
}

// lookupWatchLaterBitmapEdge decodes a Watch-Later local cover/thumbnail off the
// UI thread via Backend.WatchLaterMediaPath (INV-08, L53).
func (a *App) lookupWatchLaterBitmapEdge(itemKey, relPath string, maxEdge int) *ui.Bitmap {
	itemKey = strings.TrimSpace(itemKey)
	relPath = strings.TrimSpace(relPath)
	if a.backend == nil || itemKey == "" || relPath == "" {
		return nil
	}
	key := "wl::" + itemKey + "::" + relPath
	if maxEdge != thumbMaxEdge {
		key += "@" + strconv.Itoa(maxEdge)
	}
	a.mu.Lock()
	if bmp, ok := a.images.get(key); ok {
		a.mu.Unlock()
		return bmp
	}
	a.images.reserve(key)
	a.mu.Unlock()
	backend := a.backend
	requestGuarded(a, "thumb:"+key, nil, func(ctx context.Context) (*ui.Bitmap, error) {
		select {
		case a.imageQueue <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-a.imageQueue }()
		fullPath, err := backend.WatchLaterMediaPath(itemKey, relPath)
		if err != nil || fullPath == "" {
			return nil, nil
		}
		return loadThumbBitmap(fullPath, maxEdge), nil
	}, func(bmp *ui.Bitmap) {
		a.mu.Lock()
		if !a.closed {
			a.images.fill(key, bmp)
		}
		a.mu.Unlock()
	}, func(error) {})
	a.mu.Lock()
	bmp, _ := a.images.get(key)
	a.mu.Unlock()
	return bmp
}

// watchLaterAuthorCountCached returns the cached Watch-Later count for an author
// without blocking View() on SQLite (L53). When uncached, it fetches via
// background requestGuarded (synchronous in headless tests without dispatcher).
func (a *App) watchLaterAuthorCountCached(siteID, authorUID string) (service.WatchLaterAuthorCountDTO, bool) {
	siteID = normalizeSiteIDUI(siteID)
	authorUID = strings.TrimSpace(authorUID)
	if a.backend == nil || siteID == "" || authorUID == "" {
		return service.WatchLaterAuthorCountDTO{}, false
	}
	if a.wlAuthorCountCacheRev != a.watchLaterRev || a.wlAuthorCountCache == nil {
		a.wlAuthorCountCache = make(map[string]service.WatchLaterAuthorCountDTO)
		a.wlAuthorCountCacheRev = a.watchLaterRev
	}
	key := watchLaterAuthorCacheKey(siteID, authorUID)
	if dto, ok := a.wlAuthorCountCache[key]; ok {
		return dto, true
	}
	// In headless unit tests without a bound BindEventLoop (even when a test
	// injects a custom a.dispatch channel to step foreground requests), resolve
	// the indexed <1ms lookup inline so we never inject unexpected closures into
	// the test's dispatch queue. When a real event loop is bound (desktop), run
	// off the UI thread via requestGuarded (LESSONS.md L53).
	if !a.hasAsyncRefreshLoop() {
		dto, err := a.backend.CountWatchLaterByAuthor(siteID, authorUID)
		if err != nil {
			dto = service.WatchLaterAuthorCountDTO{Site: siteID, AuthorUID: authorUID}
		}
		a.wlAuthorCountCache[key] = dto
		return dto, true
	}
	rev := a.watchLaterRev
	backend := a.backend
	requestGuarded(a, "wl-author-count:"+key, func() bool {
		return a.watchLaterRev == rev
	}, func(context.Context) (service.WatchLaterAuthorCountDTO, error) {
		return backend.CountWatchLaterByAuthor(siteID, authorUID)
	}, func(dto service.WatchLaterAuthorCountDTO) {
		if a.wlAuthorCountCacheRev != rev || a.wlAuthorCountCache == nil {
			a.wlAuthorCountCache = make(map[string]service.WatchLaterAuthorCountDTO)
			a.wlAuthorCountCacheRev = rev
		}
		a.wlAuthorCountCache[key] = dto
	}, func(error) {
		if a.wlAuthorCountCacheRev == rev && a.wlAuthorCountCache != nil {
			a.wlAuthorCountCache[key] = service.WatchLaterAuthorCountDTO{Site: siteID, AuthorUID: authorUID}
		}
	})
	dto, ok := a.wlAuthorCountCache[key]
	return dto, ok
}

// watchLaterAuthorPreviewItems returns up to 3 preview Watch-Later items for an
// author card, loaded off the UI thread when a dispatcher is bound (L53).
func (a *App) watchLaterAuthorPreviewItems(siteID, authorUID string) []service.WatchLaterItemDTO {
	siteID = normalizeSiteIDUI(siteID)
	authorUID = strings.TrimSpace(authorUID)
	if a.backend == nil || siteID == "" || authorUID == "" {
		return nil
	}
	key := watchLaterAuthorCacheKey(siteID, authorUID)
	if a.WatchLater.AuthorPreviews != nil {
		if items, ok := a.WatchLater.AuthorPreviews[key]; ok {
			return items
		}
	}
	if !a.hasAsyncRefreshLoop() {
		res, err := a.backend.ListWatchLater(service.WatchLaterListFilter{
			Group:     service.WatchLaterGroupAll,
			Site:      siteID,
			AuthorUID: authorUID,
			Sort:      "bookmarked_desc",
			Limit:     3,
		})
		if a.WatchLater.AuthorPreviews == nil {
			a.WatchLater.AuthorPreviews = make(map[string][]service.WatchLaterItemDTO)
		}
		items := []service.WatchLaterItemDTO{}
		if err == nil && len(res.Items) > 0 {
			items = res.Items
		}
		a.WatchLater.AuthorPreviews[key] = items
		return items
	}
	rev := a.watchLaterRev
	backend := a.backend
	requestGuarded(a, "wl-author-preview:"+key, func() bool {
		return a.watchLaterRev == rev && a.CurrentRoute == RouteWatchLater
	}, func(context.Context) ([]service.WatchLaterItemDTO, error) {
		res, err := backend.ListWatchLater(service.WatchLaterListFilter{
			Group:     service.WatchLaterGroupAll,
			Site:      siteID,
			AuthorUID: authorUID,
			Sort:      "bookmarked_desc",
			Limit:     3,
		})
		if err != nil {
			return nil, err
		}
		return res.Items, nil
	}, func(items []service.WatchLaterItemDTO) {
		if a.WatchLater.AuthorPreviews == nil {
			a.WatchLater.AuthorPreviews = make(map[string][]service.WatchLaterItemDTO)
		}
		if items == nil {
			items = []service.WatchLaterItemDTO{}
		}
		a.WatchLater.AuthorPreviews[key] = items
	}, func(error) {
		if a.WatchLater.AuthorPreviews == nil {
			a.WatchLater.AuthorPreviews = make(map[string][]service.WatchLaterItemDTO)
		}
		a.WatchLater.AuthorPreviews[key] = []service.WatchLaterItemDTO{}
	})
	if a.WatchLater.AuthorPreviews != nil {
		return a.WatchLater.AuthorPreviews[key]
	}
	return nil
}

// syncWatchLaterNow runs manual Watch-Later sync (full=true for full reconciliation +
// paced verification task; full=false for incremental pull of new bookmarks).
func (a *App) syncWatchLaterNow(full bool) {
	if a.backend == nil || a.isPending("wl-sync") {
		return
	}
	siteParam := watchLaterSiteParam(a.WatchLater.SiteFilter)
	backend := a.backend
	requestGuarded(a, "wl-sync", nil, func(ctx context.Context) (service.WatchLaterSyncResult, error) {
		return backend.SyncWatchLaterNow(ctx, siteParam, full)
	}, func(res service.WatchLaterSyncResult) {
		if res.VerifyTask != nil {
			a.WatchLater.VerifyStatus = *res.VerifyTask
			a.WatchLater.VerifyDismissedTaskID = ""
		}
		a.invalidateWatchLaterCache()
		a.scheduleWatchLaterRefresh()
		var msg string
		if full {
			msg = fmt.Sprintf("全量状态同步完成：新增 %d 条", res.TotalNew)
			if res.TotalTombstones > 0 {
				msg += fmt.Sprintf("，发现失效 %d 条", res.TotalTombstones)
			}
			if res.TotalQueuedVerify > 0 {
				msg += fmt.Sprintf("，已启动 %d 条逐条核验", res.TotalQueuedVerify)
			}
		} else {
			msg = fmt.Sprintf("拉取新收藏完成：新增 %d 条", res.TotalNew)
		}
		a.WatchLater.LastSyncNote = msg
		a.WatchLater.LastSyncAt = time.Now()
		a.notifyInfo(msg)
	}, func(err error) {
		a.showError(err)
		a.scheduleWatchLaterRefresh()
	})
}

func (a *App) pauseWatchLaterVerify() {
	if a.backend == nil || a.isPending("wl-verify-ctl") {
		return
	}
	backend := a.backend
	requestGuarded(a, "wl-verify-ctl", nil, func(context.Context) (service.WatchLaterVerifyStatusDTO, error) {
		return backend.PauseWatchLaterVerify()
	}, func(st service.WatchLaterVerifyStatusDTO) {
		a.WatchLater.VerifyStatus = st
		a.notifyInfo("已暂停逐条核验任务")
	}, func(err error) {
		a.showError(err)
	})
}

func (a *App) resumeWatchLaterVerify() {
	if a.backend == nil || a.isPending("wl-verify-ctl") {
		return
	}
	backend := a.backend
	requestGuarded(a, "wl-verify-ctl", nil, func(context.Context) (service.WatchLaterVerifyStatusDTO, error) {
		return backend.ResumeWatchLaterVerify()
	}, func(st service.WatchLaterVerifyStatusDTO) {
		a.WatchLater.VerifyStatus = st
		a.notifyInfo("已继续逐条核验任务")
	}, func(err error) {
		a.showError(err)
	})
}

func (a *App) cancelWatchLaterVerify() {
	if a.backend == nil || a.isPending("wl-verify-ctl") {
		return
	}
	backend := a.backend
	requestGuarded(a, "wl-verify-ctl", nil, func(context.Context) (service.WatchLaterVerifyStatusDTO, error) {
		return backend.CancelWatchLaterVerify()
	}, func(st service.WatchLaterVerifyStatusDTO) {
		a.WatchLater.VerifyStatus = st
		a.notifyInfo("已取消逐条核验任务")
		a.scheduleWatchLaterRefresh()
	}, func(err error) {
		a.showError(err)
	})
}

func (a *App) openWatchLaterAddLinkModal() {
	a.WatchLater.closeMenus()
	a.WatchLater.AddLinkModal = WatchLaterAddLinkModalState{Open: true}
}

func (a *App) submitWatchLaterAddLink() {
	if a.backend == nil || a.isPending("wl-add-link") {
		return
	}
	raw := strings.TrimSpace(a.WatchLater.AddLinkModal.Input)
	if raw == "" {
		a.WatchLater.AddLinkModal.Error = "请输入要加入稍后再看的视频、动态或帖子链接"
		return
	}
	a.WatchLater.AddLinkModal.Error = ""
	backend := a.backend
	requestGuarded(a, "wl-add-link", nil, func(ctx context.Context) (service.WatchLaterItemDTO, error) {
		return backend.AddLinkToWatchLater(ctx, raw)
	}, func(item service.WatchLaterItemDTO) {
		a.WatchLater.AddLinkModal.Open = false
		a.WatchLater.AddLinkModal.Input = ""
		a.WatchLater.AddLinkModal.Error = ""
		a.invalidateWatchLaterCache()
		a.scheduleWatchLaterRefresh()
		title := firstNonEmptyStrUI(item.Title, item.RawID)
		if item.CacheState == service.WatchLaterCacheLibraryRef {
			a.notifyInfo("已加入稍后再看（已在媒体库，免重复下载）：" + clampRunes(title, 36))
		} else {
			a.notifyInfo("已加入稍后再看并排队离线缓存：" + clampRunes(title, 36))
		}
	}, func(err error) {
		a.WatchLater.AddLinkModal.Error = userErrorText(err)
	})
}

func (a *App) toggleWatchLaterPinned(item service.WatchLaterItemDTO) {
	if a.backend == nil || item.ItemKey == "" {
		return
	}
	nextPinned := !item.Pinned
	toast := "已置顶该条目"
	if !nextPinned {
		toast = "已取消置顶"
	}
	key := item.ItemKey
	backend := a.backend
	requestGuarded(a, "wl-pin:"+key, nil, func(context.Context) (service.WatchLaterItemDTO, error) {
		return backend.SetWatchLaterState(key, service.WatchLaterStatePatch{Pinned: &nextPinned})
	}, func(service.WatchLaterItemDTO) {
		a.invalidateWatchLaterCache()
		a.scheduleWatchLaterRefresh()
		a.notifyInfo(toast)
	}, func(err error) {
		a.showError(err)
	})
}

func (a *App) openWatchLaterNoteModal(item service.WatchLaterItemDTO) {
	a.WatchLater.closeMenus()
	a.WatchLater.NoteModal = WatchLaterNoteModalState{
		Open:    true,
		ItemKey: item.ItemKey,
		Title:   firstNonEmptyStrUI(item.Title, item.RawID),
		Input:   item.Note,
	}
}

func (a *App) submitWatchLaterNote() {
	if a.backend == nil || a.WatchLater.NoteModal.ItemKey == "" {
		return
	}
	key := a.WatchLater.NoteModal.ItemKey
	note := strings.TrimSpace(a.WatchLater.NoteModal.Input)
	backend := a.backend
	requestGuarded(a, "wl-note:"+key, nil, func(context.Context) (service.WatchLaterItemDTO, error) {
		return backend.SetWatchLaterState(key, service.WatchLaterStatePatch{Note: &note})
	}, func(service.WatchLaterItemDTO) {
		a.WatchLater.NoteModal.Open = false
		a.WatchLater.NoteModal.Error = ""
		a.scheduleWatchLaterRefresh()
		a.notifyInfo("已保存稍后再看备注")
	}, func(err error) {
		a.WatchLater.NoteModal.Error = userErrorText(err)
	})
}

func (a *App) retryWatchLaterCache(keys []string) {
	if a.backend == nil || len(keys) == 0 {
		return
	}
	clean := append([]string(nil), keys...)
	backend := a.backend
	requestGuarded(a, "wl-retry:"+clean[0], nil, func(ctx context.Context) (int, error) {
		return backend.RetryWatchLaterCache(ctx, clean)
	}, func(n int) {
		a.scheduleWatchLaterRefresh()
		if n > 0 {
			a.notifyInfo(fmt.Sprintf("已重新排队缓存 %d 条稍后再看内容", n))
		} else {
			a.notifyInfo("没有需要重新缓存的条目")
		}
	}, func(err error) {
		a.showError(err)
	})
}

func (a *App) toggleWatchLaterTaskDetail(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	if a.WatchLater.ExpandedTaskID == taskID {
		a.WatchLater.ExpandedTaskID = ""
		a.WatchLater.TaskDetailID = ""
		a.WatchLater.TaskDetail = nil
		a.WatchLater.TaskDetailLoading = false
		a.WatchLater.TaskDetailError = ""
		return
	}
	a.WatchLater.ExpandedTaskID = taskID
	a.WatchLater.TaskDetailID = ""
	a.WatchLater.TaskDetail = nil
	a.WatchLater.TaskDetailError = ""
	a.WatchLater.TaskDetailLoading = true
	a.fetchWatchLaterTaskDetail(taskID)
}

func (a *App) fetchWatchLaterTaskDetail(taskID string) {
	if a.backend == nil || strings.TrimSpace(taskID) == "" {
		return
	}
	backend := a.backend
	current := func() bool {
		return a.CurrentRoute == RouteWatchLater &&
			a.isWatchLaterCachingView() &&
			a.WatchLater.ExpandedTaskID == taskID
	}
	requestGuarded(a, "wl-task-detail:"+taskID, current, func(ctx context.Context) (*download.Task, error) {
		return backend.GetWatchLaterTaskDetail(ctx, taskID)
	}, func(det *download.Task) {
		a.WatchLater.TaskDetailLoading = false
		a.WatchLater.TaskDetailError = ""
		a.WatchLater.TaskDetailID = taskID
		a.WatchLater.TaskDetail = det
	}, func(err error) {
		a.WatchLater.TaskDetailLoading = false
		a.WatchLater.TaskDetailError = userErrorText(err)
	})
}

func (a *App) pauseWatchLaterTask(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if a.backend == nil || taskID == "" || a.isPending("wl-task-ctl:"+taskID) {
		return
	}
	backend := a.backend
	requestGuarded(a, "wl-task-ctl:"+taskID, nil, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, backend.PauseWatchLaterTask(ctx, taskID)
	}, func(struct{}) {
		a.notifyInfo("已暂停该稍后再看缓存任务")
		a.scheduleWatchLaterRefresh()
	}, func(err error) {
		a.showError(err)
		a.scheduleWatchLaterTasksRefresh()
	})
}

func (a *App) resumeWatchLaterTask(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if a.backend == nil || taskID == "" || a.isPending("wl-task-ctl:"+taskID) {
		return
	}
	backend := a.backend
	requestGuarded(a, "wl-task-ctl:"+taskID, nil, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, backend.ResumeWatchLaterTask(ctx, taskID)
	}, func(struct{}) {
		a.notifyInfo("已继续该稍后再看缓存任务")
		a.scheduleWatchLaterRefresh()
	}, func(err error) {
		a.showError(err)
		a.scheduleWatchLaterTasksRefresh()
	})
}

func (a *App) cancelWatchLaterTask(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if a.backend == nil || taskID == "" || a.isPending("wl-task-ctl:"+taskID) {
		return
	}
	backend := a.backend
	requestGuarded(a, "wl-task-ctl:"+taskID, nil, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, backend.CancelWatchLaterTask(ctx, taskID)
	}, func(struct{}) {
		if a.WatchLater.ExpandedTaskID == taskID {
			a.WatchLater.ExpandedTaskID = ""
			a.WatchLater.TaskDetailID = ""
			a.WatchLater.TaskDetail = nil
			a.WatchLater.TaskDetailLoading = false
			a.WatchLater.TaskDetailError = ""
		}
		a.notifyInfo("已取消该稍后再看缓存任务")
		a.scheduleWatchLaterRefresh()
	}, func(err error) {
		a.showError(err)
		a.scheduleWatchLaterTasksRefresh()
	})
}

func (a *App) retryWatchLaterTaskEntry(entry service.WatchLaterTaskEntry) {
	if strings.TrimSpace(entry.TaskID) != "" {
		a.resumeWatchLaterTask(entry.TaskID)
		return
	}
	if strings.TrimSpace(entry.ItemKey) != "" {
		a.retryWatchLaterCache([]string{entry.ItemKey})
	}
}

func (a *App) retryAllFailedWatchLater() {
	if a.backend == nil || a.isPending("wl-retry-all-failed") {
		return
	}
	siteParam := watchLaterSiteParam(a.WatchLater.SiteFilter)
	backend := a.backend
	requestGuarded(a, "wl-retry-all-failed", nil, func(ctx context.Context) (int, error) {
		return backend.RetryAllFailedWatchLater(ctx, siteParam)
	}, func(n int) {
		a.scheduleWatchLaterRefresh()
		if n > 0 {
			a.notifyInfo(fmt.Sprintf("已重新排队 %d 条失败/部分完成的稍后再看条目", n))
		} else {
			a.notifyInfo("当前没有可重试的失败条目")
		}
	}, func(err error) {
		a.showError(err)
		a.scheduleWatchLaterTasksRefresh()
	})
}

func (a *App) resumeAllPausedWatchLater() {
	if a.backend == nil || a.isPending("wl-resume-all-paused") {
		return
	}
	siteParam := watchLaterSiteParam(a.WatchLater.SiteFilter)
	backend := a.backend
	requestGuarded(a, "wl-resume-all-paused", nil, func(ctx context.Context) (int, error) {
		return backend.ResumeAllPausedWatchLater(ctx, siteParam)
	}, func(n int) {
		a.scheduleWatchLaterTasksRefresh()
		if n > 0 {
			a.notifyInfo(fmt.Sprintf("已继续 %d 个暂停的稍后再看任务", n))
		} else {
			a.notifyInfo("当前没有可继续的暂停任务（未登录站点的任务不会继续）")
		}
	}, func(err error) {
		a.showError(err)
		a.scheduleWatchLaterTasksRefresh()
	})
}

func (a *App) setWatchLaterForceContinue(on bool) {
	if a.backend == nil || a.isPending("wl-force-continue") {
		return
	}
	backend := a.backend
	requestGuarded(a, "wl-force-continue", nil, func(_ context.Context) (struct{}, error) {
		return struct{}{}, backend.SetWatchLaterForceContinue(on)
	}, func(struct{}) {
		a.scheduleWatchLaterTasksRefresh()
		if on {
			a.notifyInfo("稍后再看已全部继续缓存，包括正在直播的站点")
		} else {
			a.notifyInfo("稍后再看已恢复自动让步：同站点直播或主队列运行时暂缓")
		}
	}, func(err error) {
		a.showError(err)
		a.scheduleWatchLaterTasksRefresh()
	})
}

func (a *App) refreshWatchLaterProgressNow() {
	a.scheduleWatchLaterRefresh()
}

func (a *App) requestDeleteWatchLaterTaskEntry(entry service.WatchLaterTaskEntry) {
	if strings.TrimSpace(entry.ItemKey) == "" {
		return
	}
	dto := service.WatchLaterItemDTO{
		ItemKey:        entry.ItemKey,
		Site:           entry.Site,
		Kind:           entry.Kind,
		RawID:          entry.RawID,
		AuthorUID:      entry.AuthorUID,
		AuthorName:     entry.AuthorName,
		AuthorUniqueID: entry.AuthorUniqueID,
		Title:          entry.Title,
		CanonicalURL:   entry.URL,
		CoverRel:       entry.CoverPath,
		CacheState:     entry.CacheState,
		RescuedOffline: entry.RescuedOffline,
		SizeBytes:      entry.Bytes,
		LastError:      entry.ErrorMessage,
	}
	a.requestDeleteWatchLaterItem(dto)
}

func firstWatchLaterPromoteError(res service.WatchLaterPromoteResult) string {
	for _, it := range res.Items {
		if msg := strings.TrimSpace(it.Error); msg != "" {
			return msg
		}
	}
	return "转入失败"
}

func watchLaterFailedPromoteKeys(res service.WatchLaterPromoteResult, requested []string) map[string]bool {
	failed := make(map[string]bool)
	for _, it := range res.Items {
		if it.ItemKey != "" && (it.Status == "failed" || strings.TrimSpace(it.Error) != "") {
			failed[it.ItemKey] = true
		}
	}
	if len(failed) == 0 && res.Failed > 0 {
		for _, k := range requested {
			if k != "" {
				failed[k] = true
			}
		}
	}
	return failed
}

func (a *App) promoteWatchLaterItems(keys []string, label string) {
	if a.backend == nil || len(keys) == 0 {
		return
	}
	clean := append([]string(nil), keys...)
	backend := a.backend
	requestGuarded(a, "wl-promote:"+clean[0], nil, func(ctx context.Context) (service.WatchLaterPromoteResult, error) {
		return backend.PromoteWatchLaterItems(ctx, clean, service.WatchLaterPromoteOptions{})
	}, func(res service.WatchLaterPromoteResult) {
		a.invalidateWatchLaterCache()
		a.RefreshData()
		a.scheduleWatchLaterRefresh()
		moved := res.Promoted + res.Merged
		archived := moved + res.AlreadyInLibrary
		switch {
		case res.Failed > 0 && archived == 0:
			a.notifyError(fmt.Sprintf("转入媒体库失败（%d 条）：%s", res.Failed, firstWatchLaterPromoteError(res)), "")
		case res.Failed > 0:
			a.notifyError(fmt.Sprintf("已转入媒体库 %d 条，但 %d 条失败：%s", archived, res.Failed, firstWatchLaterPromoteError(res)), "")
		case moved > 0:
			a.notifyInfo(fmt.Sprintf("已免重下转入媒体库 %d 条（%s）", moved, FormatBytes(res.TotalBytes)))
		case res.AlreadyInLibrary > 0:
			a.notifyInfo(fmt.Sprintf("%d 条内容已在媒体库中，已自动归档", res.AlreadyInLibrary))
		default:
			if label != "" {
				a.notifyInfo(label + "：当前无可转入的已缓存文件")
			} else {
				a.notifyInfo("当前没有可转入媒体库的已缓存条目")
			}
		}
	}, func(err error) {
		a.showError(err)
	})
}

func (a *App) promoteWatchLaterByAuthor(author service.WatchLaterAuthorDTO) {
	if a.backend == nil || author.AuthorUID == "" {
		return
	}
	siteID := normalizeSiteIDUI(author.Site)
	uid := author.AuthorUID
	name := firstNonEmptyStrUI(author.AuthorName, uid)
	backend := a.backend
	requestGuarded(a, "wl-promote-author:"+siteID+":"+uid, nil, func(ctx context.Context) (service.WatchLaterPromoteResult, error) {
		return backend.PromoteWatchLaterByAuthor(ctx, siteID, uid, service.WatchLaterPromoteOptions{})
	}, func(res service.WatchLaterPromoteResult) {
		a.invalidateWatchLaterCache()
		a.RefreshData()
		a.scheduleWatchLaterRefresh()
		moved := res.Promoted + res.Merged
		archived := moved + res.AlreadyInLibrary
		switch {
		case res.Failed > 0 && archived == 0:
			a.notifyError(fmt.Sprintf("%s 的 %d 条内容转入媒体库失败：%s", name, res.Failed, firstWatchLaterPromoteError(res)), "")
		case res.Failed > 0:
			a.notifyError(fmt.Sprintf("已将 %s 的 %d 条内容转入媒体库，但 %d 条失败：%s", name, archived, res.Failed, firstWatchLaterPromoteError(res)), "")
		case moved > 0:
			a.notifyInfo(fmt.Sprintf("已将 %s 的 %d 条已缓存内容免重下转入媒体库（%s）", name, moved, FormatBytes(res.TotalBytes)))
		case res.AlreadyInLibrary > 0:
			a.notifyInfo(fmt.Sprintf("%s 的 %d 条内容已在媒体库中", name, res.AlreadyInLibrary))
		default:
			a.notifyInfo(name + " 当前没有可转入的已缓存条目")
		}
	}, func(err error) {
		a.showError(err)
	})
}

// requestDeleteWatchLaterItem guards rescued offline orphans with the mandatory
// protection modal before allowing permanent deletion.
func (a *App) requestDeleteWatchLaterItem(item service.WatchLaterItemDTO) {
	a.WatchLater.closeMenus()
	if item.ItemKey == "" {
		return
	}
	if item.RescuedOffline {
		a.WatchLater.OrphanDelete = WatchLaterOrphanDeleteState{
			Open:    true,
			Items:   []service.WatchLaterItemDTO{item},
			AllKeys: []string{item.ItemKey},
		}
		return
	}
	a.executeDeleteWatchLaterItems([]string{item.ItemKey}, false)
}

func (a *App) executeDeleteWatchLaterItems(keys []string, allowOrphans bool) {
	if a.backend == nil || len(keys) == 0 {
		return
	}
	clean := append([]string(nil), keys...)
	backend := a.backend
	requestGuarded(a, "wl-delete:"+clean[0], nil, func(context.Context) (service.WatchLaterDeleteResult, error) {
		return backend.DeleteWatchLaterItems(clean, allowOrphans)
	}, func(res service.WatchLaterDeleteResult) {
		a.WatchLater.OrphanDelete.Open = false
		a.WatchLater.OrphanDelete.Error = ""
		a.invalidateWatchLaterCache()
		a.scheduleWatchLaterRefresh()
		if len(res.DeletedKeys) > 0 {
			if res.FreedBytes > 0 {
				a.notifyInfo(fmt.Sprintf("已移出 %d 条稍后再看，释放 %s", len(res.DeletedKeys), FormatBytes(res.FreedBytes)))
			} else {
				a.notifyInfo(fmt.Sprintf("已移出 %d 条稍后再看", len(res.DeletedKeys)))
			}
		}
	}, func(err error) {
		// Backend returns ErrKindConflict when a newly-classified rescued orphan
		// is caught by the TOCTOU lock guard: upgrade into the orphan modal.
		if !allowOrphans {
			var orphans []service.WatchLaterItemDTO
			for _, k := range clean {
				if it, ok, gErr := a.backend.GetWatchLaterItem(k); gErr == nil && ok && it.RescuedOffline {
					orphans = append(orphans, it)
				}
			}
			if len(orphans) > 0 {
				a.WatchLater.OrphanDelete = WatchLaterOrphanDeleteState{
					Open:    true,
					Items:   orphans,
					AllKeys: clean,
				}
				return
			}
		}
		if a.WatchLater.OrphanDelete.Open {
			a.WatchLater.OrphanDelete.Error = userErrorText(err)
			return
		}
		a.showError(err)
	})
}

func (a *App) promoteOrphansFromDeleteModal() {
	if a.backend == nil || len(a.WatchLater.OrphanDelete.Items) == 0 {
		a.WatchLater.OrphanDelete.Open = false
		return
	}
	orphanKeys := make([]string, 0, len(a.WatchLater.OrphanDelete.Items))
	orphanSet := make(map[string]bool, len(a.WatchLater.OrphanDelete.Items))
	for _, it := range a.WatchLater.OrphanDelete.Items {
		if it.ItemKey != "" {
			orphanKeys = append(orphanKeys, it.ItemKey)
			orphanSet[it.ItemKey] = true
		}
	}
	var nonOrphanKeys []string
	for _, k := range a.WatchLater.OrphanDelete.AllKeys {
		if k != "" && !orphanSet[k] {
			nonOrphanKeys = append(nonOrphanKeys, k)
		}
	}
	backend := a.backend
	requestGuarded(a, "wl-orphan-promote", nil, func(ctx context.Context) (service.WatchLaterPromoteResult, error) {
		res, err := backend.PromoteWatchLaterItems(ctx, orphanKeys, service.WatchLaterPromoteOptions{})
		if err != nil {
			return res, err
		}
		archived := res.Promoted + res.Merged + res.AlreadyInLibrary
		if res.Failed == 0 && archived > 0 && len(nonOrphanKeys) > 0 {
			_, _ = backend.DeleteWatchLaterItems(nonOrphanKeys, false)
		}
		return res, nil
	}, func(res service.WatchLaterPromoteResult) {
		a.invalidateWatchLaterCache()
		a.RefreshData()
		a.scheduleWatchLaterRefresh()
		archived := res.Promoted + res.Merged + res.AlreadyInLibrary
		if res.Failed > 0 {
			failedSet := watchLaterFailedPromoteKeys(res, orphanKeys)
			remainingItems := make([]service.WatchLaterItemDTO, 0, len(a.WatchLater.OrphanDelete.Items))
			for _, it := range a.WatchLater.OrphanDelete.Items {
				if failedSet[it.ItemKey] {
					remainingItems = append(remainingItems, it)
				}
			}
			if len(remainingItems) > 0 {
				a.WatchLater.OrphanDelete.Items = remainingItems
			}
			remainingKeys := make([]string, 0, len(a.WatchLater.OrphanDelete.AllKeys))
			for _, k := range a.WatchLater.OrphanDelete.AllKeys {
				if !orphanSet[k] || failedSet[k] {
					remainingKeys = append(remainingKeys, k)
				}
			}
			if len(remainingKeys) > 0 {
				a.WatchLater.OrphanDelete.AllKeys = remainingKeys
			}
			reason := firstWatchLaterPromoteError(res)
			a.WatchLater.OrphanDelete.Open = true
			if archived == 0 {
				a.WatchLater.OrphanDelete.Error = fmt.Sprintf("孤本转入媒体库失败（%d 条）：%s", res.Failed, reason)
			} else {
				a.WatchLater.OrphanDelete.Error = fmt.Sprintf("已归档 %d 条孤本，但 %d 条失败：%s（未删除其余条目）", archived, res.Failed, reason)
				a.notifyError(fmt.Sprintf("已归档 %d 条孤本，但 %d 条失败：%s", archived, res.Failed, reason), "")
			}
			return
		}
		if archived == 0 {
			a.WatchLater.OrphanDelete.Open = true
			a.WatchLater.OrphanDelete.Error = "没有孤本被成功转入媒体库，请检查本地缓存文件"
			return
		}
		a.WatchLater.OrphanDelete.Open = false
		a.WatchLater.OrphanDelete.Error = ""
		a.notifyInfo(fmt.Sprintf("已将 %d 条孤本永久归档至媒体库（免重下）", archived))
	}, func(err error) {
		a.WatchLater.OrphanDelete.Error = userErrorText(err)
	})
}

func (a *App) openWatchLaterCleanModal(mode string) {
	a.WatchLater.closeMenus()
	a.WatchLater.CleanModal = WatchLaterCleanModalState{
		Open:           true,
		Mode:           mode,
		Site:           watchLaterSiteParam(a.WatchLater.SiteFilter),
		IncludeOrphans: false,
		Loading:        true,
	}
	a.previewWatchLaterClean()
}

func (a *App) previewWatchLaterClean() {
	if a.backend == nil || !a.WatchLater.CleanModal.Open {
		return
	}
	opts := service.WatchLaterCleanBatchOptions{
		Mode:           a.WatchLater.CleanModal.Mode,
		Site:           a.WatchLater.CleanModal.Site,
		IncludeOrphans: a.WatchLater.CleanModal.IncludeOrphans,
		DryRun:         true,
	}
	a.WatchLater.CleanModal.Loading = true
	a.WatchLater.CleanModal.Error = ""
	backend := a.backend
	current := func() bool {
		return a.WatchLater.CleanModal.Open &&
			a.WatchLater.CleanModal.Mode == opts.Mode &&
			a.WatchLater.CleanModal.Site == opts.Site &&
			a.WatchLater.CleanModal.IncludeOrphans == opts.IncludeOrphans
	}
	requestGuarded(a, fmt.Sprintf("wl-clean-preview:%s:%s:%v", opts.Mode, opts.Site, opts.IncludeOrphans), current, func(context.Context) (service.WatchLaterCleanBatchResult, error) {
		return backend.CleanWatchLaterBatch(opts)
	}, func(res service.WatchLaterCleanBatchResult) {
		a.WatchLater.CleanModal.Loading = false
		a.WatchLater.CleanModal.Preview = res
		a.WatchLater.CleanModal.HasPreview = true
	}, func(err error) {
		a.WatchLater.CleanModal.Loading = false
		a.WatchLater.CleanModal.Error = userErrorText(err)
	})
}

func (a *App) executeWatchLaterClean() {
	if a.backend == nil || !a.WatchLater.CleanModal.Open || a.isPending("wl-clean-exec") {
		return
	}
	opts := service.WatchLaterCleanBatchOptions{
		Mode:           a.WatchLater.CleanModal.Mode,
		Site:           a.WatchLater.CleanModal.Site,
		IncludeOrphans: a.WatchLater.CleanModal.IncludeOrphans,
		DryRun:         false,
	}
	backend := a.backend
	requestGuarded(a, "wl-clean-exec", nil, func(context.Context) (service.WatchLaterCleanBatchResult, error) {
		return backend.CleanWatchLaterBatch(opts)
	}, func(res service.WatchLaterCleanBatchResult) {
		a.WatchLater.CleanModal.Open = false
		a.WatchLater.CleanModal.Error = ""
		a.invalidateWatchLaterCache()
		a.scheduleWatchLaterRefresh()
		msg := fmt.Sprintf("已清理 %d 条，释放 %s", res.DeletedCount, FormatBytes(res.FreedBytes))
		if res.SkippedOrphanCount > 0 {
			msg += fmt.Sprintf("（安全跳过 %d 条孤本）", res.SkippedOrphanCount)
		}
		a.notifyInfo(msg)
	}, func(err error) {
		a.WatchLater.CleanModal.Error = userErrorText(err)
	})
}

func (a *App) openWatchLaterAuthorCleanModal(author service.WatchLaterAuthorDTO) {
	a.WatchLater.closeMenus()
	a.WatchLater.AuthorClean = WatchLaterAuthorCleanState{
		Open:           true,
		Author:         author,
		IncludeOrphans: false,
	}
}

func (a *App) executeWatchLaterAuthorClean(promoteOrphansFirst bool) {
	if a.backend == nil || !a.WatchLater.AuthorClean.Open || a.isPending("wl-author-clean") {
		return
	}
	author := a.WatchLater.AuthorClean.Author
	includeOrphans := a.WatchLater.AuthorClean.IncludeOrphans
	siteID := normalizeSiteIDUI(author.Site)
	uid := author.AuthorUID
	name := firstNonEmptyStrUI(author.AuthorName, uid)
	backend := a.backend

	type authorCleanOutcome struct {
		deleted       int
		promoted      int
		promoteFailed int
		promoteErr    string
		skipped       int
		freed         int64
	}
	requestGuarded(a, "wl-author-clean", nil, func(ctx context.Context) (authorCleanOutcome, error) {
		list, err := backend.ListWatchLater(service.WatchLaterListFilter{
			Group:     service.WatchLaterGroupAll,
			Site:      siteID,
			AuthorUID: uid,
			Limit:     500,
		})
		if err != nil {
			return authorCleanOutcome{}, err
		}
		var orphanKeys, nonOrphanKeys []string
		for _, it := range list.Items {
			if it.RescuedOffline {
				orphanKeys = append(orphanKeys, it.ItemKey)
			} else {
				nonOrphanKeys = append(nonOrphanKeys, it.ItemKey)
			}
		}
		var out authorCleanOutcome
		if promoteOrphansFirst && len(orphanKeys) > 0 {
			pRes, err := backend.PromoteWatchLaterItems(ctx, orphanKeys, service.WatchLaterPromoteOptions{})
			if err != nil {
				return out, err
			}
			out.promoted = pRes.Promoted + pRes.Merged + pRes.AlreadyInLibrary
			if pRes.Failed > 0 {
				out.promoteFailed = pRes.Failed
				out.promoteErr = firstWatchLaterPromoteError(pRes)
				failedSet := watchLaterFailedPromoteKeys(pRes, orphanKeys)
				var remaining []string
				for _, k := range orphanKeys {
					if failedSet[k] {
						remaining = append(remaining, k)
					}
				}
				orphanKeys = remaining
			} else {
				orphanKeys = nil
			}
		}
		var deleteKeys []string
		allowOrphans := false
		if promoteOrphansFirst {
			// Preserve any orphans that failed promotion; if all orphans failed,
			// abort deleting non-orphans so the user can inspect the failure.
			out.skipped = len(orphanKeys)
			if out.promoteFailed == 0 || out.promoted > 0 {
				deleteKeys = append(deleteKeys, nonOrphanKeys...)
			}
		} else {
			deleteKeys = append(deleteKeys, nonOrphanKeys...)
			if includeOrphans && len(orphanKeys) > 0 {
				deleteKeys = append(deleteKeys, orphanKeys...)
				allowOrphans = true
			} else {
				out.skipped = len(orphanKeys)
			}
		}
		if len(deleteKeys) > 0 {
			dRes, err := backend.DeleteWatchLaterItems(deleteKeys, allowOrphans)
			if err != nil {
				return out, err
			}
			out.deleted = len(dRes.DeletedKeys)
			out.freed = dRes.FreedBytes
		}
		return out, nil
	}, func(out authorCleanOutcome) {
		a.invalidateWatchLaterCache()
		a.RefreshData()
		a.scheduleWatchLaterRefresh()
		if out.promoteFailed > 0 {
			if out.promoted == 0 && out.deleted == 0 {
				a.WatchLater.AuthorClean.Open = true
				a.WatchLater.AuthorClean.Error = fmt.Sprintf("孤本转入媒体库失败（%d 条）：%s", out.promoteFailed, out.promoteErr)
				return
			}
			a.WatchLater.AuthorClean.Open = false
			a.WatchLater.AuthorClean.Error = ""
			var parts []string
			if out.promoted > 0 {
				parts = append(parts, fmt.Sprintf("已归档 %d 条孤本", out.promoted))
			}
			if out.deleted > 0 {
				parts = append(parts, fmt.Sprintf("清空 %d 条（释放 %s）", out.deleted, FormatBytes(out.freed)))
			}
			parts = append(parts, fmt.Sprintf("但 %d 条孤本转入失败（已安全保留）：%s", out.promoteFailed, out.promoteErr))
			a.notifyError(name+"："+strings.Join(parts, "，"), "")
			return
		}
		a.WatchLater.AuthorClean.Open = false
		a.WatchLater.AuthorClean.Error = ""
		var parts []string
		if out.promoted > 0 {
			parts = append(parts, fmt.Sprintf("已将 %d 条孤本归档至媒体库", out.promoted))
		}
		if out.deleted > 0 {
			parts = append(parts, fmt.Sprintf("清空 %d 条（释放 %s）", out.deleted, FormatBytes(out.freed)))
		}
		if out.skipped > 0 {
			parts = append(parts, fmt.Sprintf("保留 %d 条孤本", out.skipped))
		}
		if len(parts) == 0 {
			a.notifyInfo(name + " 没有可清理的条目")
		} else {
			a.notifyInfo(name + "：" + strings.Join(parts, "，"))
		}
	}, func(err error) {
		a.WatchLater.AuthorClean.Error = userErrorText(err)
	})
}

func (a *App) openWatchLaterAuthorProfile(siteID, authorUID, authorUniqueID, authorName string) {
	siteID = normalizeSiteIDUI(siteID)
	authorUID = strings.TrimSpace(authorUID)
	authorName = firstNonEmptyStrUI(authorName, authorUniqueID, authorUID)
	switch siteID {
	case "bilibili":
		mid, err := strconv.ParseInt(authorUID, 10, 64)
		if err != nil || mid <= 0 {
			a.notifyError("缺少有效的哔哩哔哩 UP 主 UID", "")
			return
		}
		a.OpenUser(mid, authorName)
	case "douyin":
		if authorUID == "" {
			a.notifyError("缺少有效的抖音作者标识", "")
			return
		}
		a.OpenDouyinUser(authorUID, authorName)
	case "weibo":
		if authorUID == "" {
			a.notifyError("缺少有效的微博博主 UID", "")
			return
		}
		a.OpenWeiboUser(authorUID, authorName)
	case "x":
		target := firstNonEmptyStrUI(strings.TrimPrefix(strings.TrimSpace(authorUniqueID), "@"), authorUID)
		if target == "" {
			a.notifyError("缺少有效的 X 用户标识", "")
			return
		}
		a.OpenXUser(target, authorName)
	default:
		a.notifyError("暂不支持打开该站点作者主页", "")
	}
}

func (a *App) openWatchLaterSubscribeForAuthor(siteID, authorUID, authorUniqueID, authorName string, preset *service.WatchLaterAuthorCountDTO) {
	siteID = normalizeSiteIDUI(siteID)
	authorUID = strings.TrimSpace(authorUID)
	if siteID == "" || authorUID == "" {
		a.notifyError("该条目缺少作者信息，无法订阅", "")
		return
	}
	if sub, owned := a.ownerOfAccountInMemory(siteID, authorUID, parseBilibiliMidUI(siteID, authorUID)); owned {
		a.OpenSubscriptionDetail(sub)
		return
	}
	acct := subscription.AccountRef{
		Site:     siteID,
		UID:      authorUID,
		UniqueID: strings.TrimSpace(authorUniqueID),
		Name:     firstNonEmptyStrUI(authorName, authorUniqueID, authorUID),
	}
	a.OpenSubscribePickerWithWatchLater(acct, preset)
}

// ============================================================================
// Offline Playback, Image Viewing, and Resume Progress Persistence
// ============================================================================

func (a *App) openWatchLaterMedia(item service.WatchLaterItemDTO) {
	if a.backend == nil || item.ItemKey == "" {
		return
	}
	a.WatchLater.closeMenus()
	if item.CacheState != service.WatchLaterCacheCached &&
		item.CacheState != service.WatchLaterCachePartial &&
		item.CacheState != service.WatchLaterCacheLibraryRef {
		switch item.CacheState {
		case service.WatchLaterCacheQueued, service.WatchLaterCacheDownloading:
			a.notifyInfo("该条目正在后台离线缓存，完成后即可直接离线观看")
		case service.WatchLaterCacheNeverCachedDead:
			a.notifyError("该条目源站已失效且未曾缓存到本地，无法播放", "")
		default:
			a.notifyInfo("该条目尚未缓存到本地，可先点击重试缓存或在浏览器打开原链接")
		}
		return
	}

	key := item.ItemKey
	backend := a.backend
	requestGuarded(a, "wl-open:"+key, nil, func(context.Context) (service.WatchLaterItemDTO, error) {
		full, ok, err := backend.GetWatchLaterItem(key)
		if err != nil {
			return service.WatchLaterItemDTO{}, err
		}
		if !ok {
			return service.WatchLaterItemDTO{}, fmt.Errorf("未找到该稍后再看条目")
		}
		return full, nil
	}, func(full service.WatchLaterItemDTO) {
		a.openWatchLaterResolvedMedia(full)
	}, func(err error) {
		a.showError(err)
	})
}

func watchLaterSegmentDurationSec(cached library.ItemMetadata, segments []string, partIdx int, fallbackTotal int) int {
	if partIdx >= 0 && partIdx < len(segments) {
		_, segItems := buildPlayerSegmentItems(cached, segments)
		if partIdx < len(segItems) && segItems[partIdx].DurationSec > 0 {
			return segItems[partIdx].DurationSec
		}
	}
	if len(segments) <= 1 && fallbackTotal > 0 {
		return fallbackTotal
	}
	return 0
}

func (a *App) resetWatchLaterPlayerState() {
	a.PlayerOverlay.WatchLaterKey = ""
	a.PlayerOverlay.WatchLaterDurationSec = 0
	a.PlayerOverlay.watchLaterLastSavedAt = time.Time{}
	a.PlayerOverlay.watchLaterLastSavedPart = 0
	a.PlayerOverlay.watchLaterLastSavedSec = 0
}

func (a *App) openWatchLaterResolvedMedia(wlItem service.WatchLaterItemDTO) {
	if wlItem.CachedItem == nil {
		a.notifyError("本地缓存清单不可用，请重试缓存", "")
		return
	}
	cached := *wlItem.CachedItem
	segments := collectPlayableSegments(cached, "")
	if len(segments) > 0 {
		partIdx := 0
		if wlItem.ResumePart > 1 && wlItem.ResumePart-1 < len(segments) {
			partIdx = wlItem.ResumePart - 1
		}
		seekSec := wlItem.ResumeSec
		segDur := watchLaterSegmentDurationSec(cached, segments, partIdx, wlItem.DurationSec)
		if segDur > 0 && seekSec >= float64(segDur)-2 {
			seekSec = 0
		}
		a.openWatchLaterPlayerSegmentAt(wlItem, cached, partIdx, seekSec)
		return
	}

	// Collect local image paths through WatchLaterMediaPath (INV-08).
	var localPaths []string
	var noWMPaths []string
	noWMByBase := make(map[string]string)
	for _, m := range cached.Media {
		if m.Role == "image_nowm" && m.Path != "" {
			if p, err := a.backend.WatchLaterMediaPath(wlItem.ItemKey, m.Path); err == nil && p != "" {
				noWMByBase[strings.TrimSuffix(filepath.Base(m.Path), filepath.Ext(m.Path))] = p
			}
		}
	}
	for _, m := range cached.Media {
		if m.Role == "image" && m.Path != "" {
			if p, err := a.backend.WatchLaterMediaPath(wlItem.ItemKey, m.Path); err == nil && p != "" {
				localPaths = append(localPaths, p)
				base := strings.TrimSuffix(filepath.Base(m.Path), filepath.Ext(m.Path))
				noWMPaths = append(noWMPaths, noWMByBase[base+"_nowm"])
			}
		}
	}
	if len(localPaths) == 0 && len(cached.NotePages) > 0 {
		for _, np := range cached.NotePages {
			if np.Image != "" {
				if p, err := a.backend.WatchLaterMediaPath(wlItem.ItemKey, np.Image); err == nil && p != "" {
					localPaths = append(localPaths, p)
					noWMPaths = append(noWMPaths, "")
				}
			}
		}
	}
	if len(localPaths) > 0 {
		startIdx := 0
		if wlItem.ResumePage > 1 && wlItem.ResumePage-1 < len(localPaths) {
			startIdx = wlItem.ResumePage - 1
		}
		a.openImageViewerSpec(imageViewerOpenSpec{
			localPaths: localPaths,
			noWMPaths:  noWMPaths,
			index:      startIdx,
		})
		a.ImageViewer.WatchLaterKey = wlItem.ItemKey
		a.ImageViewer.WatchLaterTotalPages = len(localPaths)
		a.persistWatchLaterImagePage(startIdx)
		return
	}

	// Text-only cached post: open the offline reader modal and mark in_progress.
	a.WatchLater.ReaderModal = WatchLaterReaderModalState{
		Open: true,
		Item: wlItem,
	}
	if wlItem.InboxState == service.WatchLaterInboxUnread && a.backend != nil {
		inProgress := service.WatchLaterInboxInProgress
		key := wlItem.ItemKey
		backend := a.backend
		requestGuarded(a, "wl-state:"+key, nil, func(context.Context) (service.WatchLaterItemDTO, error) {
			return backend.SetWatchLaterState(key, service.WatchLaterStatePatch{InboxState: &inProgress})
		}, func(updated service.WatchLaterItemDTO) {
			for i := range a.WatchLater.Items {
				if a.WatchLater.Items[i].ItemKey == updated.ItemKey {
					a.WatchLater.Items[i] = updated
					break
				}
			}
			a.scheduleWatchLaterRefresh()
		}, func(error) {})
	}
}

func (a *App) openWatchLaterPlayerSegmentAt(wlItem service.WatchLaterItemDTO, item library.ItemMetadata, index int, seekSec float64) {
	a.cancelPlayerPreview()
	a.clearPlayerSpeedBoost()
	a.closePlayerPopovers()
	a.pauseBGM()
	a.closeLivePreview()
	a.setPlayerFullscreen(false)
	a.playerOpenSeq++
	seq := a.playerOpenSeq
	if a.player != nil {
		_ = a.player.Close()
	}

	segments := collectPlayableSegments(item, "")
	a.PlayerOverlay.Segments = segments
	a.PlayerOverlay.SegmentKind, a.PlayerOverlay.SegmentItems = buildPlayerSegmentItems(item, segments)
	a.PlayerOverlay.Open = true
	a.PlayerOverlay.LastActiveAt = time.Time{}
	a.PlayerOverlay.ControlsHidden = false
	a.PlayerOverlay.focusCanvas = true
	a.PlayerOverlay.volumeScrubbing = false
	a.PlayerOverlay.opacityScrubbing = false
	a.PlayerOverlay.seekScrubbing = false
	a.PlayerOverlay.osdText = ""
	a.PlayerOverlay.osdUntil = time.Time{}
	a.PlayerOverlay.ItemKey = wlItem.ItemKey
	a.resetWatchLaterPlayerState()
	a.PlayerOverlay.WatchLaterKey = wlItem.ItemKey
	a.PlayerOverlay.WatchLaterDurationSec = wlItem.DurationSec
	a.PlayerOverlay.watchLaterLastSavedSec = seekSec
	a.PlayerOverlay.Title = firstNonEmptyStrUI(wlItem.Title, item.Title)
	a.PlayerOverlay.Segment = index
	a.PlayerOverlay.Chapters = nil
	a.PlayerOverlay.PendingSeekSec = max(0, seekSec)
	a.PlayerOverlay.DecoderMissing = false
	a.PlayerOverlay.MissingReason = ""
	a.PlayerOverlay.LoadError = ""
	a.PlayerOverlay.Loading = false
	a.PlayerOverlay.MediaPath = ""
	a.PlayerOverlay.SeekNormalized = 0
	a.PlayerOverlay.SubtitleOptions = []string{"关闭"}
	a.PlayerOverlay.LoopMuted = false
	a.PlayerOverlay.LoopPaused = false
	a.PlayerOverlay.PreviewMode = false
	a.PlayerOverlay.PreviewSite = ""
	a.PlayerOverlay.PreviewItemKey = ""
	a.PlayerOverlay.PreviewPendingKey = ""
	a.PlayerOverlay.PreviewCacheQueued = false
	a.PlayerOverlay.PreviewCacheError = ""
	a.PlayerOverlay.PreviewOnCache = nil

	if index < 0 || index >= len(a.PlayerOverlay.Segments) {
		a.PlayerOverlay.LoadError = "没有已登记的可播放视频，请重试缓存或检查文件。"
		return
	}
	a.PlayerOverlay.LoopMuted = isGIFLibrarySegment(item, a.PlayerOverlay.Segments[index])
	mediaPath, err := a.backend.WatchLaterMediaPath(wlItem.ItemKey, a.PlayerOverlay.Segments[index])
	if err != nil {
		a.PlayerOverlay.LoadError = "稍后再看视频文件不可访问：" + err.Error()
		return
	}
	a.PlayerOverlay.MediaPath = mediaPath

	var part library.VideoPartRecord
	for _, candidate := range item.Parts {
		if candidate.File == a.PlayerOverlay.Segments[index] {
			part = candidate
			break
		}
	}
	if len(part.Chapters) > 0 {
		a.PlayerOverlay.Chapters = append([]library.VideoChapter(nil), part.Chapters...)
	}

	a.PlayerOverlay.Loading = true
	wlKey, backend := wlItem.ItemKey, a.backend
	var danmakuPath string
	if part.Danmaku != "" {
		if path, err := backend.WatchLaterMediaPath(wlKey, part.Danmaku); err == nil {
			danmakuPath = path
		}
	}
	type subtitleFile struct{ lang, path string }
	var subtitleFiles []subtitleFile
	for _, rel := range part.Subtitles {
		if strings.ToLower(filepath.Ext(rel)) != ".vtt" {
			continue
		}
		path, err := backend.WatchLaterMediaPath(wlKey, rel)
		if err != nil {
			continue
		}
		lang := strings.TrimSuffix(filepath.Base(rel), filepath.Ext(rel))
		if i := strings.IndexByte(lang, '.'); i >= 0 {
			lang = lang[i+1:]
		}
		subtitleFiles = append(subtitleFiles, subtitleFile{lang, path})
	}
	type opened struct {
		dec     player.MediaDecoder
		danmaku *player.DanmakuEngine
		tracks  []player.SubtitleTrack
	}
	current := func() bool {
		return a.playerOpenSeq == seq && a.PlayerOverlay.Open && a.PlayerOverlay.MediaPath == mediaPath
	}
	requestGuardedCleanup(a, fmt.Sprintf("player-wl-open-%d", seq), current, func(ctx context.Context) (opened, error) {
		if err := ctx.Err(); err != nil {
			return opened{}, err
		}
		dec, err := player.OpenMediaFile(mediaPath)
		if err != nil {
			return opened{}, err
		}
		if err := ctx.Err(); err != nil {
			_ = dec.Close()
			return opened{}, err
		}
		out := opened{dec: dec}
		if danmakuPath != "" {
			if raw, err := os.ReadFile(danmakuPath); err == nil {
				if eng, err := player.ParseDanmakuXML(raw); err == nil {
					out.danmaku = eng
				}
			}
		}
		for _, f := range subtitleFiles {
			raw, err := os.ReadFile(f.path)
			if err != nil {
				continue
			}
			if cues := player.ParseWebVTT(raw); len(cues) > 0 {
				out.tracks = append(out.tracks, player.SubtitleTrack{Lang: f.lang, Label: f.lang, Cues: cues})
			}
		}
		return out, nil
	}, func(res opened) {
		a.PlayerOverlay.Loading = false
		if err := a.player.LoadDecoder(mediaPath, res.dec); err != nil {
			a.PlayerOverlay.DecoderMissing = player.IsMissingCodecError(err)
			if a.PlayerOverlay.DecoderMissing {
				a.PlayerOverlay.MissingReason = err.Error()
			}
			a.PlayerOverlay.LoadError = "无法播放此文件：" + err.Error()
			return
		}
		if res.danmaku != nil {
			a.player.SetDanmakuEngine(res.danmaku)
		}
		for _, t := range res.tracks {
			a.PlayerOverlay.SubtitleOptions = append(a.PlayerOverlay.SubtitleOptions, t.Lang)
		}
		a.player.SetSubtitles(res.tracks)
		a.applyPlayerPrefs()
		if a.PlayerOverlay.LoopMuted {
			a.player.SetMuted(true)
		}
		if a.PlayerOverlay.PendingSeekSec > 0 {
			target := a.PlayerOverlay.PendingSeekSec
			a.PlayerOverlay.PendingSeekSec = 0
			_ = a.player.Seek(target)
		}
		a.player.Play()
	}, func(err error) {
		a.PlayerOverlay.Loading = false
		a.PlayerOverlay.DecoderMissing = player.IsMissingCodecError(err)
		if a.PlayerOverlay.DecoderMissing {
			a.PlayerOverlay.MissingReason = err.Error()
		}
		a.PlayerOverlay.LoadError = "无法播放此文件：" + err.Error()
	}, func(res opened) {
		if res.dec != nil {
			_ = res.dec.Close()
		}
	})
}

func (a *App) persistWatchLaterProgressAsync(key string, req service.WatchLaterProgressUpdate) {
	if a.backend == nil || strings.TrimSpace(key) == "" {
		return
	}
	backend := a.backend
	requestGuarded(a, "wl-progress:"+key, nil, func(context.Context) (service.WatchLaterItemDTO, error) {
		return backend.UpdateWatchLaterProgress(key, req)
	}, func(updated service.WatchLaterItemDTO) {
		for i := range a.WatchLater.Items {
			if a.WatchLater.Items[i].ItemKey == updated.ItemKey {
				a.WatchLater.Items[i] = updated
				break
			}
		}
	}, func(error) {})
}

func (a *App) maybePersistWatchLaterPlayerProgress(snap player.StateSnapshot, force bool) {
	wlKey := a.PlayerOverlay.WatchLaterKey
	if wlKey == "" || a.backend == nil || !snap.Open {
		return
	}
	pos := max(0, snap.PositionSec)
	part := a.PlayerOverlay.Segment + 1
	// Dedupe identical (part, position) writes even when force=true so holding
	// on the playback-end frame or switching segments never triggers a write storm.
	if !a.PlayerOverlay.watchLaterLastSavedAt.IsZero() &&
		a.PlayerOverlay.watchLaterLastSavedPart == part &&
		math.Abs(pos-a.PlayerOverlay.watchLaterLastSavedSec) < 0.05 {
		return
	}
	now := time.Now()
	if !force {
		if !a.PlayerOverlay.watchLaterLastSavedAt.IsZero() && now.Sub(a.PlayerOverlay.watchLaterLastSavedAt) < 5*time.Second {
			return
		}
		if pos <= 0.1 && a.PlayerOverlay.watchLaterLastSavedSec <= 0.1 {
			return
		}
	}
	if a.isPending("wl-progress:" + wlKey) {
		return
	}
	a.PlayerOverlay.watchLaterLastSavedAt = now
	a.PlayerOverlay.watchLaterLastSavedPart = part
	a.PlayerOverlay.watchLaterLastSavedSec = pos
	req := service.WatchLaterProgressUpdate{
		ResumeSec:  &pos,
		ResumePart: &part,
	}
	multiPart := len(a.PlayerOverlay.Segments) > 1
	if !multiPart {
		dur := int(snap.DurationSec + 0.5)
		if dur <= 0 {
			dur = a.PlayerOverlay.WatchLaterDurationSec
		}
		if dur > 0 {
			req.DurationSec = &dur
		}
	}
	a.persistWatchLaterProgressAsync(wlKey, req)
}

func (a *App) flushWatchLaterPlayerProgress() {
	if !a.PlayerOverlay.Open || a.PlayerOverlay.WatchLaterKey == "" || a.player == nil {
		return
	}
	snap := a.player.Snapshot(1, 1)
	if !snap.Open {
		return
	}
	a.maybePersistWatchLaterPlayerProgress(snap, true)
}

func (a *App) persistWatchLaterImagePage(pageIdx int) {
	wlKey := a.ImageViewer.WatchLaterKey
	if wlKey == "" || a.backend == nil {
		return
	}
	page := pageIdx + 1
	if page < 1 {
		page = 1
	}
	a.persistWatchLaterProgressAsync(wlKey, service.WatchLaterProgressUpdate{
		ResumePage: &page,
	})
}

func (a *App) flushWatchLaterImageProgress() {
	if !a.ImageViewer.Open || a.ImageViewer.WatchLaterKey == "" {
		return
	}
	a.persistWatchLaterImagePage(a.ImageViewer.Index)
}
