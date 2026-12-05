package ui

import (
	"context"
	"fmt"
	"strings"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/service"
)

func (a *App) refreshBackfillSummary() {
	if a.backend == nil {
		a.BackfillSummary = service.BackfillSummaryDTO{}
		a.backfillSummaryDirty = false
		a.backfillSummaryRequestedGen = a.backfillSummaryDirtyGen
		a.collapsePausedAutoRecheckViewerIfEmpty()
		return
	}
	if sum, err := a.backend.BackfillSummary(); err == nil {
		a.BackfillSummary = sum
		a.backfillSummaryDirty = false
		a.backfillSummaryRequestedGen = a.backfillSummaryDirtyGen
		if sum.PausedAutoRecheckItems == 0 {
			a.collapsePausedAutoRecheckViewerIfEmpty()
		}
	}
}

func isBackfillQueueTask(q service.CacheQueueTask) bool {
	return q.Kind == service.CacheQueueKindWeiboBackfill ||
		q.List == service.CacheQueueListWeiboBackfill ||
		q.Kind == service.CacheQueueKindSiteBackfill ||
		q.List == service.CacheQueueListSiteBackfill
}

func (a *App) activeBackfillQueues() []service.CacheQueueTask {
	var out []service.CacheQueueTask
	for _, q := range a.CacheQueue {
		if isBackfillQueueTask(q) && isUnfinishedCacheQueueStatus(q.Status) {
			out = append(out, q)
		}
	}
	return out
}

func (a *App) activeBackfillQueue() (service.CacheQueueTask, bool) {
	active := a.activeBackfillQueues()
	if len(active) == 0 {
		return service.CacheQueueTask{}, false
	}
	for _, q := range active {
		if q.Status == service.CacheQueueRunning {
			return q, true
		}
	}
	return active[0], true
}

func backfillQueueSiteLabel(siteID string) string {
	switch normalizeSiteIDUI(siteID) {
	case "bilibili":
		return "B站"
	case "douyin":
		return "抖音"
	case "weibo":
		return "微博"
	case "x":
		return "X"
	default:
		return "全部站点"
	}
}

func backfillQueueCardTitle(siteID string) string {
	return "历史缓存补全 · " + backfillQueueSiteLabel(siteID)
}

func isQualityRecheckQueueTask(q service.CacheQueueTask) bool {
	return q.Kind == service.CacheQueueKindQualityRecheck || q.List == service.CacheQueueListQualityRecheck
}

func qualityRecheckQueueCardTitle(q service.CacheQueueTask, siteID string) string {
	prefix := "画质延迟复查"
	if q.Origin == service.CacheQueueOriginStockRecheck {
		prefix = "存量画质复查"
	}
	return prefix + " · " + backfillQueueSiteLabel(siteID)
}

func (a *App) startBackfill() {
	if a.backend == nil {
		return
	}
	backend := a.backend
	requestGuarded(a, "start-backfill", nil, func(ctx context.Context) ([]service.CacheQueueTask, error) {
		return backend.StartBackfill(ctx)
	}, func(tasks []service.CacheQueueTask) {
		a.CacheQueue = a.backend.ListCacheQueue()
		a.markBackfillSummaryDirty()
		a.ensureBackfillSummaryFresh()
		if len(tasks) > 1 {
			a.notifyInfo(fmt.Sprintf("已启动 %d 个站点的历史缓存补全队列", len(tasks)))
		} else {
			a.notifyInfo("已启动历史缓存补全队列")
		}
		if len(tasks) > 0 && tasks[0].ID != "" {
			a.OpenCacheQueueTask(tasks[0].ID)
		}
	}, func(err error) {
		a.showError(err)
	})
}

func (a *App) openForceRecacheConfirm(itemKey, title string) {
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" {
		return
	}
	a.ForceRecacheConfirm = ForceRecacheConfirmState{
		Open:    true,
		ItemKey: itemKey,
		Title:   strings.TrimSpace(title),
	}
}

func (a *App) confirmForceRecache() {
	if a.backend == nil {
		return
	}
	itemKey := strings.TrimSpace(a.ForceRecacheConfirm.ItemKey)
	if itemKey == "" {
		return
	}
	backend := a.backend
	requestGuarded(a, "force-recache:"+itemKey, nil, func(ctx context.Context) (struct{}, error) {
		_, err := backend.ForceRecacheItem(ctx, itemKey)
		return struct{}{}, err
	}, func(struct{}) {
		a.notifyInfo("已加入强制重新下载任务")
		a.RefreshData()
	}, func(err error) {
		a.showError(err)
	})
}

func formatBackfillSummaryHeadline(sum service.BackfillSummaryDTO) string {
	return fmt.Sprintf("发现 %d 条历史缓存可补全", sum.TotalItems)
}

func formatBackfillSummaryBreakdown(sum service.BackfillSummaryDTO) string {
	var parts []string
	if sum.BilibiliItems > 0 {
		parts = append(parts, fmt.Sprintf("B站 %d 条", sum.BilibiliItems))
	}
	if sum.DouyinItems > 0 {
		parts = append(parts, fmt.Sprintf("抖音 %d 条", sum.DouyinItems))
	}
	if sum.WeiboMissingNoWM > 0 {
		parts = append(parts, fmt.Sprintf("微博缺无水印伴侣图 %d 条", sum.WeiboMissingNoWM))
	}
	if sum.WeiboLegacyLinks > 0 {
		parts = append(parts, fmt.Sprintf("微博旧格式链接 %d 条", sum.WeiboLegacyLinks))
	}
	if sum.WeiboMissingEditHistory > 0 {
		parts = append(parts, fmt.Sprintf("微博缺编辑历史 %d 条", sum.WeiboMissingEditHistory))
	}
	if sum.WeiboQualityItems > 0 {
		parts = append(parts, fmt.Sprintf("微博画质与完整度 %d 条", sum.WeiboQualityItems))
	}
	if sum.XItems > 0 {
		parts = append(parts, fmt.Sprintf("X %d 条", sum.XItems))
	}
	if sum.WeiboFastCDNCandidates > 0 {
		parts = append(parts, fmt.Sprintf("%d 条可快速直连补齐", sum.WeiboFastCDNCandidates))
	}
	return strings.Join(parts, "，")
}

func formatBackfillSummaryDetail(sum service.BackfillSummaryDTO) string {
	headline := formatBackfillSummaryHeadline(sum)
	detail := formatBackfillSummaryBreakdown(sum)
	if detail == "" {
		return headline
	}
	return fmt.Sprintf("%s（%s）", headline, detail)
}

const pausedAutoRecheckListLimit = 200

func (a *App) isPausedAutoRecheckViewerVisible() bool {
	return a.fs().pausedRecheckOpen && a.isTasksQueueVisible()
}

func (a *App) markPausedAutoRecheckDirty() {
	st := a.fs()
	st.pausedRecheckDirty = true
	st.pausedRecheckDirtyGen++
}

func (a *App) collapsePausedAutoRecheckViewerIfEmpty() {
	st := a.fs()
	st.pausedRecheckOpen = false
	st.pausedRecheckLoaded = false
	st.pausedRecheckItems = nil
	st.pausedRecheckErr = ""
}

func (a *App) resetPausedAutoRecheckViewer() {
	st := a.fs()
	st.pausedRecheckOpen = false
	st.pausedRecheckLoaded = false
	st.pausedRecheckItems = nil
	st.pausedRecheckErr = ""
	a.markPausedAutoRecheckDirty()
}

func (a *App) removePausedAutoRecheckItemInMemory(itemKey string) {
	st := a.fs()
	if len(st.pausedRecheckItems) == 0 {
		return
	}
	filtered := st.pausedRecheckItems[:0]
	for _, it := range st.pausedRecheckItems {
		if it.ItemKey != itemKey {
			filtered = append(filtered, it)
		}
	}
	st.pausedRecheckItems = filtered
}

func (a *App) togglePausedAutoRecheckList() {
	st := a.fs()
	st.pausedRecheckOpen = !st.pausedRecheckOpen
	if st.pausedRecheckOpen {
		if st.pausedRecheckErr != "" {
			a.markPausedAutoRecheckDirty()
		}
		a.ensurePausedAutoRecheckItemsFresh()
	}
}

func (a *App) ensurePausedAutoRecheckItemsFresh() {
	st := a.fs()
	if !st.pausedRecheckOpen || a.backend == nil || !a.isTasksQueueVisible() {
		return
	}
	if st.pausedRecheckBackend != a.backend {
		st.pausedRecheckBackend = a.backend
		st.pausedRecheckLoaded = false
		st.pausedRecheckDirty = true
		st.pausedRecheckItems = nil
		st.pausedRecheckErr = ""
	}
	if st.pausedRecheckLoaded && !st.pausedRecheckDirty {
		return
	}
	a.loadPausedAutoRecheckItems()
}

func (a *App) loadPausedAutoRecheckItems() {
	if a.backend == nil || a.isPending("paused-recheck-list") {
		return
	}
	st := a.fs()
	st.pausedRecheckBackend = a.backend
	backend := a.backend
	reqGen := st.pausedRecheckDirtyGen
	requestGuarded(a, "paused-recheck-list", func() bool {
		return a.backend == backend
	}, func(context.Context) ([]library.ItemMetadata, error) {
		return backend.ListLibraryItems(library.FeedFilter{
			PausedAutoRecheckOnly: true,
			Limit:                 pausedAutoRecheckListLimit,
		})
	}, func(items []library.ItemMetadata) {
		st.pausedRecheckItems = items
		st.pausedRecheckErr = ""
		st.pausedRecheckLoaded = true
		if st.pausedRecheckDirtyGen == reqGen {
			st.pausedRecheckDirty = false
		} else if a.isPausedAutoRecheckViewerVisible() {
			a.loadPausedAutoRecheckItems()
		}
	}, func(err error) {
		st.pausedRecheckErr = userErrorText(err)
		st.pausedRecheckLoaded = true
		if st.pausedRecheckDirtyGen == reqGen {
			st.pausedRecheckDirty = false
		}
	})
}

func (a *App) openPausedAutoRecheckItem(item library.ItemMetadata) {
	if a.backend != nil && strings.TrimSpace(item.ItemKey) != "" {
		if full, ok, err := a.backend.GetLibraryItem(item.ItemKey); err == nil && ok {
			a.OpenLibraryItemDetail(full)
			return
		}
	}
	a.OpenLibraryItemDetail(item)
}

func (a *App) refreshBackfillSummaryAfterRecheckMutation() {
	a.markBackfillSummaryDirty()
	if !a.hasDispatcher() {
		a.refreshBackfillSummary()
		return
	}
	a.backfillSummaryRequestedGen = a.backfillSummaryDirtyGen
	a.scheduleAsyncRefresh(bgRefreshSpec{
		wantBackfill:     true,
		backfillDirtyGen: a.backfillSummaryDirtyGen,
	})
}

func (a *App) resumeItemAutoRecheck(itemKey string) {
	if a.backend == nil {
		return
	}
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" {
		return
	}
	backend := a.backend
	requestGuarded(a, "resume-recheck:"+itemKey, nil, func(context.Context) (library.ItemMetadata, error) {
		return backend.ResumeItemAutoRecheck(itemKey)
	}, func(updated library.ItemMetadata) {
		if a.CurrentLibraryDetail != nil && a.CurrentLibraryDetail.ItemKey == updated.ItemKey {
			cp := updated
			a.CurrentLibraryDetail = &cp
		}
		a.libraryRev++
		a.cacheStateRev++
		a.postCards = nil
		a.compactLibCacheRev = -1
		if a.CurrentRoute == RouteLibrary {
			a.libraryItemsDirty = false
			a.reloadLibraryItemsInPlace()
		} else {
			for i := range a.LibraryItems {
				if a.LibraryItems[i].ItemKey == updated.ItemKey {
					a.LibraryItems[i] = updated
					break
				}
			}
			a.libraryItemsDirty = true
		}
		a.removePausedAutoRecheckItemInMemory(updated.ItemKey)
		a.markPausedAutoRecheckDirty()
		a.refreshBackfillSummaryAfterRecheckMutation()
		a.ensurePausedAutoRecheckItemsFresh()
		a.notifyInfo("已恢复该条目的自动补全")
	}, func(err error) {
		a.showError(err)
	})
}

func (a *App) resumeAllAutoRecheck() {
	if a.backend == nil {
		return
	}
	backend := a.backend
	requestGuarded(a, "resume-all-recheck", nil, func(context.Context) (int, error) {
		return backend.ResumeAllAutoRecheck()
	}, func(resumed int) {
		if a.CurrentLibraryDetail != nil && library.IsAutoRecheckSkipped(*a.CurrentLibraryDetail) {
			if fresh, ok, err := a.backend.GetLibraryItem(a.CurrentLibraryDetail.ItemKey); err == nil && ok {
				cp := fresh
				a.CurrentLibraryDetail = &cp
			}
		}
		a.libraryRev++
		a.cacheStateRev++
		a.postCards = nil
		a.compactLibCacheRev = -1
		if a.CurrentRoute == RouteLibrary {
			a.libraryItemsDirty = false
			a.reloadLibraryItems()
		} else {
			a.libraryItemsDirty = true
		}
		a.resetPausedAutoRecheckViewer()
		a.refreshBackfillSummaryAfterRecheckMutation()
		if resumed > 0 {
			a.notifyInfo(fmt.Sprintf("已恢复 %d 条内容的自动补全", resumed))
		} else {
			a.notifyInfo("当前没有已暂停自动补全的条目")
		}
	}, func(err error) {
		a.showError(err)
	})
}
