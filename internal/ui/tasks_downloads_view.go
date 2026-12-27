package ui

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

func (a *App) lookupTaskDetailCached(task download.Task) (download.TaskDetail, bool) {
	if a.backend == nil || task.TaskID == "" {
		return download.TaskDetail{}, false
	}
	st := a.fs()
	revMatch := task.UpdatedAt != "" || st.taskDetailRev == a.cacheStateRev
	if st.taskDetailID == task.TaskID &&
		revMatch &&
		st.taskDetailUpdatedAt == task.UpdatedAt &&
		st.taskDetailStatus == task.Status &&
		st.taskDetailBytes == task.BytesDownloaded &&
		st.taskDetailFileN == len(task.Files) &&
		st.taskDetailPhase == task.PhaseHint &&
		st.taskDetailSpeed == task.SpeedBps {
		return st.taskDetail, st.taskDetailOK
	}
	detail, ok, _ := a.backend.TaskDetail(task.TaskID)
	st.taskDetailID = task.TaskID
	st.taskDetailRev = a.cacheStateRev
	st.taskDetailUpdatedAt = task.UpdatedAt
	st.taskDetailStatus = task.Status
	st.taskDetailBytes = task.BytesDownloaded
	st.taskDetailFileN = len(task.Files)
	st.taskDetailPhase = task.PhaseHint
	st.taskDetailSpeed = task.SpeedBps
	st.taskDetail = detail
	st.taskDetailOK = ok
	return detail, ok
}

func (a *App) startUpgradeCandidate(it library.ItemMetadata) {
	if a.backend == nil {
		return
	}
	reqKey := "upgrade-cand:" + firstNonEmptyStrUI(it.ItemKey, it.RawID)
	if a.isPending(reqKey) {
		return
	}
	backend := a.backend
	itemKey := it.ItemKey
	rawID := it.RawID
	requestGuarded(a, reqKey, nil, func(ctx context.Context) (struct{}, error) {
		var err error
		if itemKey != "" {
			_, err = backend.Upgrade(ctx, itemKey)
		} else {
			_, err = backend.EnqueueVideoCache(ctx, download.VideoEnqueueRequest{
				BVID: rawID,
			})
		}
		return struct{}{}, err
	}, func(struct{}) {
		a.TaskActionError = ""
		filtered := a.UpgradeCandidates[:0]
		for _, c := range a.UpgradeCandidates {
			if (itemKey != "" && c.ItemKey == itemKey) || (itemKey == "" && c.RawID == rawID) {
				continue
			}
			filtered = append(filtered, c)
		}
		a.UpgradeCandidates = filtered
		a.RefreshData()
	}, func(err error) {
		a.finishTaskAction(err)
		a.showError(err)
	})
}

func (a *App) clearTaskInlineConfirms() {
	a.TaskRemoveConfirmID = ""
	a.TaskAcceptConfirmID = ""
	a.TaskExcludeConfirmID = ""
}

func (a *App) openTaskRemoveConfirm(taskID string) {
	a.clearTaskInlineConfirms()
	a.TaskRemoveConfirmID = taskID
}

func (a *App) openTaskAcceptConfirm(taskID string) {
	a.clearTaskInlineConfirms()
	a.TaskAcceptConfirmID = taskID
}

func (a *App) openTaskExcludeConfirm(taskID string) {
	a.clearTaskInlineConfirms()
	a.TaskExcludeConfirmID = taskID
}

func (a *App) invalidateTaskItemMetaCache() {
	st := a.fs()
	st.taskItemMeta = nil
}

func canonicalTaskItemKeyUI(t download.Task) string {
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
	siteName := normalizeSiteIDUI(t.Site)
	kind := strings.ToLower(strings.TrimSpace(t.Kind))
	switch kind {
	case "video", "upgrade", "supplement":
		kind = "video"
	case "note":
		kind = "dynamic"
	case "dynamic", "live":
	default:
		switch siteName {
		case "weibo", "x":
			if strings.HasPrefix(target, "1034:") || strings.HasPrefix(target, "1034_") {
				kind = "video"
			} else {
				kind = "dynamic"
			}
		case "bilibili":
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

func taskCandidateItemKeys(t download.Task) []string {
	seen := make(map[string]bool, 5)
	var out []string
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, k)
	}
	add(t.ItemKey)
	add(canonicalTaskItemKeyUI(t))
	for _, k := range append([]string(nil), out...) {
		if strings.HasPrefix(k, "douyin:video:") {
			add("douyin:dynamic:" + strings.TrimPrefix(k, "douyin:video:"))
		} else if strings.HasPrefix(k, "douyin:dynamic:") {
			add("douyin:video:" + strings.TrimPrefix(k, "douyin:dynamic:"))
		}
	}
	add(t.TargetID)
	return out
}

func taskItemMetaCacheKey(t download.Task) string {
	return strings.TrimSpace(t.ItemKey) + "|" + normalizeSiteIDUI(t.Site) + "|" + strings.ToLower(strings.TrimSpace(t.Kind)) + "|" + strings.TrimSpace(t.TargetID)
}

// lookupTaskLocalItemMeta resolves local item metadata for a download task via
// GetLibraryItemMetaOnly (zero disk syscalls) and caches both hits and misses
// for the current libraryRev.
func (a *App) lookupTaskLocalItemMeta(task download.Task) (library.ItemMetadata, bool) {
	if a.backend == nil {
		return library.ItemMetadata{}, false
	}
	st := a.fs()
	if st.taskItemMetaRev != a.libraryRev || st.taskItemMetaBackend != a.backend {
		st.taskItemMeta = nil
		st.taskItemMetaRev = a.libraryRev
		st.taskItemMetaBackend = a.backend
	}
	cacheKey := taskItemMetaCacheKey(task)
	if cacheKey == "|||" {
		return library.ItemMetadata{}, false
	}
	if st.taskItemMeta != nil {
		if cached, seen := st.taskItemMeta[cacheKey]; seen {
			if cached == nil {
				return library.ItemMetadata{}, false
			}
			return *cached, true
		}
	}
	if st.taskItemMeta == nil {
		st.taskItemMeta = make(map[string]*library.ItemMetadata)
	} else if len(st.taskItemMeta) >= 500 {
		clear(st.taskItemMeta)
	}
	for _, cand := range taskCandidateItemKeys(task) {
		if meta, ok, err := a.backend.GetLibraryItemMetaOnly(cand); err == nil && ok {
			cp := meta
			st.taskItemMeta[cacheKey] = &cp
			return meta, true
		}
	}
	st.taskItemMeta[cacheKey] = nil
	return library.ItemMetadata{}, false
}

func taskItemHasMediaFiles(meta library.ItemMetadata) bool {
	for _, p := range meta.Parts {
		if strings.TrimSpace(p.File) != "" {
			return true
		}
	}
	if meta.DouyinVideo != nil && strings.TrimSpace(meta.DouyinVideo.File) != "" {
		return true
	}
	if meta.Music != nil && strings.TrimSpace(meta.Music.File) != "" {
		return true
	}
	for _, np := range meta.NotePages {
		if strings.TrimSpace(np.Image) != "" || strings.TrimSpace(np.Video) != "" || strings.TrimSpace(np.Motion) != "" {
			return true
		}
	}
	for _, m := range meta.Media {
		if strings.TrimSpace(m.Path) == "" {
			continue
		}
		switch strings.ToLower(strings.TrimSpace(m.Role)) {
		case "video", "image", "image_nowm", "motion", "edit_image", "audio", "bgm", "live_segment", "live_photo":
			return true
		}
	}
	return false
}

func taskParseInputAndURL(task download.Task, localMeta library.ItemMetadata, hasLocal bool) (parseInput, browserURL string) {
	if hasLocal {
		parseInput = strings.TrimSpace(libraryItemParseInput(localMeta))
	}
	if parseInput == "" {
		siteID := normalizeSiteIDUI(task.Site)
		kind := strings.ToLower(strings.TrimSpace(task.Kind))
		targetID := strings.TrimSpace(task.TargetID)
		if targetID != "" {
			switch siteID {
			case "douyin":
				if kind == "dynamic" || kind == "note" {
					parseInput = "https://www.douyin.com/note/" + targetID
				} else {
					parseInput = "https://www.douyin.com/video/" + targetID
				}
			case "weibo":
				if kind == "video" || strings.HasPrefix(targetID, "1034:") || strings.HasPrefix(targetID, "1034_") {
					oid := strings.Replace(targetID, "1034_", "1034:", 1)
					parseInput = "https://weibo.com/tv/show/" + oid
				} else {
					parseInput = "https://weibo.com/detail/" + targetID
				}
			case "x":
				parseInput = "https://x.com/i/web/status/" + targetID
			default:
				if kind == "dynamic" || (kind == "" && !strings.HasPrefix(strings.ToUpper(targetID), "BV1")) {
					parseInput = "https://t.bilibili.com/" + targetID
				} else {
					parseInput = "https://www.bilibili.com/video/" + targetID
				}
			}
		}
	}
	if strings.HasPrefix(parseInput, "https://") || strings.HasPrefix(parseInput, "http://") {
		browserURL = parseInput
	}
	return parseInput, browserURL
}

func formatAcceptPartialConfirmText(meta library.ItemMetadata) string {
	n := len(meta.Missing)
	if taskItemHasMediaFiles(meta) {
		if n > 0 {
			return fmt.Sprintf("确认接受当前已下载内容？将忽略 %d 项缺失附件并标记为已完成，后续全部缓存不再自动重试。已下载文件会保留。", n)
		}
		return "确认接受当前已下载内容？将忽略缺失附件并标记为已完成，后续全部缓存不再自动重试。已下载文件会保留。"
	}
	if n > 0 {
		return fmt.Sprintf("确认保留已保存的正文与信息？将忽略 %d 项缺失附件并标记为已完成，后续全部缓存不再自动重试。", n)
	}
	return "确认保留已保存的正文与信息？将忽略缺失附件并标记为已完成，后续全部缓存不再自动重试。"
}

func (a *App) openTaskLocalItem(itemKey string) {
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" || a.backend == nil {
		return
	}
	item, ok, err := a.backend.GetLibraryItem(itemKey)
	if err != nil {
		a.backend.LogUserError(err)
		a.TaskActionError = "无法打开本地条目：" + userErrorText(err)
		return
	}
	if !ok {
		if meta, metaOK, metaErr := a.backend.GetLibraryItemMetaOnly(itemKey); metaErr == nil && metaOK {
			item = meta
			ok = true
		}
	}
	if !ok {
		a.TaskActionError = "未找到对应的本地已缓存条目"
		return
	}
	a.TaskActionError = ""
	a.OpenLibraryItemDetail(item)
}

func (a *App) openTaskInParse(input string) {
	input = strings.TrimSpace(input)
	if input == "" {
		return
	}
	a.Navigate(RouteParse)
	a.ParsePageInput = input
	a.SubmitParse(input)
}

func (a *App) openConflictForTask(task download.Task) {
	refreshed := false
	if a.backend != nil && len(a.CacheConflicts) == 0 {
		a.refreshCacheConflicts()
		refreshed = true
	}
	cands := taskCandidateItemKeys(task)
	candSet := make(map[string]bool, len(cands))
	for _, k := range cands {
		candSet[k] = true
	}
	taskSite := normalizeSiteIDUI(task.Site)
	taskTarget := strings.TrimSpace(task.TargetID)
	findMatch := func() (service.CacheConflictDTO, bool) {
		for _, conf := range a.CacheConflicts {
			if candSet[strings.TrimSpace(conf.ItemKey)] ||
				(taskTarget != "" && normalizeSiteIDUI(conf.Site) == taskSite && strings.TrimSpace(conf.TargetID) == taskTarget) {
				return conf, true
			}
		}
		return service.CacheConflictDTO{}, false
	}
	if conf, ok := findMatch(); ok {
		if a.effectiveTasksSection() != TasksSectionAttention {
			a.selectTasksConflicts()
		}
		a.OpenConflictDiffModal(conf)
		return
	}
	if a.backend != nil && !refreshed {
		a.refreshCacheConflicts()
		if conf, ok := findMatch(); ok {
			if a.effectiveTasksSection() != TasksSectionAttention {
				a.selectTasksConflicts()
			}
			a.OpenConflictDiffModal(conf)
			return
		}
	}
	if len(a.CacheConflicts) > 0 {
		a.selectTasksConflicts()
		a.notifyInfo("已切换到「内容冲突」，请查看对应条目")
		return
	}
	if a.effectiveTasksSection() != TasksSectionAttention {
		a.selectTasksAttentionDownloads()
	}
	a.notifyInfo("未找到对应的待处理内容冲突，可能已处理；可移除该失败记录")
}

func (a *App) retryAllTasksAction() {
	a.clearTaskInlineConfirms()
	res, err := a.backend.RetryAllTasks()
	a.finishTaskAction(err)
	if err != nil {
		a.clearInfoNotifications()
	} else {
		a.notifyInfo(formatBatchRetryInfo(res))
	}
}

func (a *App) keepLocalAndDismissTaskAction(taskID string) {
	a.clearTaskInlineConfirms()
	err := a.backend.KeepLocalAndDismissTask(taskID)
	if err == nil {
		a.libraryRev++
		a.invalidateTaskItemMetaCache()
		a.notifyInfo("已保留本地缓存并移除失败记录")
	}
	a.finishTaskAction(err)
}

func (a *App) keepLocalAllDegradedTasksAction() {
	a.clearTaskInlineConfirms()
	n, err := a.backend.KeepLocalAllDegradedTasks()
	if n > 0 {
		a.libraryRev++
		a.invalidateTaskItemMetaCache()
	}
	a.finishTaskAction(err)
	if err != nil {
		if n > 0 {
			a.notifyInfo(fmt.Sprintf("已保留 %d 项本地缓存并移除失败记录", n))
		} else {
			a.clearInfoNotifications()
		}
		return
	}
	if n > 0 {
		a.notifyInfo(fmt.Sprintf("已保留 %d 项本地缓存并移除失败记录", n))
	} else {
		a.notifyInfo("当前没有可保留本地的失败任务")
	}
}

func (a *App) acceptPartialTaskAction(taskID string) {
	a.clearTaskInlineConfirms()
	err := a.backend.AcceptPartialTask(taskID)
	if err == nil {
		a.libraryRev++
		a.invalidateTaskItemMetaCache()
		a.notifyInfo("已保留已下载内容并标记为已完成")
	}
	a.finishTaskAction(err)
}

func (a *App) ignoreTaskAndExcludeAction(taskID string) {
	a.clearTaskInlineConfirms()
	err := a.backend.IgnoreTaskAndExcludeAutoCache(taskID)
	if err == nil {
		a.notifyInfo("已加入自动缓存忽略列表并移除任务记录")
	}
	a.finishTaskAction(err)
}

// activeDownloadTasks returns download tasks shown in Tasks › 进行中 › 下载任务:
// strictly mutually exclusive with download.IsAttentionTask (待处理), keeping
// running, queued, user-paused, completed, and canceled tasks so no task is
// duplicated across 进行中 and 待处理 or dropped from the UI.
func (a *App) activeDownloadTasks() []download.Task {
	var out []download.Task
	for _, t := range a.Tasks {
		if !download.IsAttentionTask(t) {
			out = append(out, t)
		}
	}
	return out
}

func (a *App) attentionDownloadTaskCount() int {
	n := a.backfillIssueCount()
	for range a.laterTasks(true) {
		n++
	}
	for _, t := range a.Tasks {
		if download.IsAttentionTask(t) {
			n++
		}
	}
	return n
}

func (a *App) renderTasksDownloadsView(c *ui.Context) {
	ui.Column(c).Grow(1).FillWidth().ClipX().Children(func() {
		var tasks []taskCard
		snap := a.WatchLater.TasksSnapshot
		for e := range a.laterTasks(false) {
			card := watchLaterCard(e)
			if a.matchesTaskSource(card) {
				tasks = append(tasks, card)
			}
		}
		for _, t := range a.activeDownloadTasks() {
			card := taskCard{task: t}
			if a.matchesTaskSource(card) {
				tasks = append(tasks, card)
			}
		}
		rank := func(t download.Task) int {
			switch t.Status {
			case "running":
				return 0
			case "queued":
				return 1
			case "paused":
				return 2
			default:
				return 3
			}
		}
		sort.SliceStable(tasks, func(i, j int) bool { return rank(tasks[i].task) < rank(tasks[j].task) })
		ui.Row(c).FillWidth().Padding(10, 16, 4, 16).Gap(8).AlignItems(ui.Center).Wrap().ClipX().Children(func() {
			a.renderTaskSourceFilter(c)
			if a.taskFocusKey != "" || (a.taskSource != "" && a.taskSource != "稍后再看") {
				return
			}
			for _, entry := range snap.Active {
				if entry.Status == "paused" {
					if OutlinePillButton(c, "继续所有暂停的稍后再看", "全部继续已暂停的稍后再看").Disabled(a.isPending("wl-resume-all-paused")).Clicked() {
						a.resumeAllPausedWatchLater()
					}
					break
				}
			}
			if snap.ForceContinue {
				if OutlinePillButton(c, "恢复自动让步", "恢复稍后再看自动让步").Clicked() {
					a.setWatchLaterForceContinue(false)
				}
			} else if strings.Contains(snap.SchedulerHint, "录制直播") {
				if OutlinePillButton(c, "录制时继续缓存", "全部继续缓存稍后再看（包括正在直播的站点）").Clicked() {
					a.WatchLater.ForceContinueConfirmOpen = true
				}
			}
		})
		if snap.SchedulerHint != "" && (a.taskSource == "" || a.taskSource == "稍后再看") {
			ui.Box(c).Label("稍后再看调度让步提示").FillWidth().Padding(6, 16).ClipX().Children(func() { ui.Text(c, snap.SchedulerHint).FontSize(12).TextColor(ColorTextMuted).MaxLines(3).Shrink(1) })
		}
		finished := 0
		for _, card := range tasks {
			t := card.task
			if t.Status == "completed" || t.Status == "canceled" {
				finished++
			}
		}
		hasToolbar := len(a.UpgradeCandidates) > 0 || a.TaskActionError != "" || finished > 0
		if hasToolbar {
			ui.Column(c).FillWidth().Padding(16, 16, 8, 16).Gap(10).Shrink(0).ClipX().Children(func() {
				if len(a.UpgradeCandidates) > 0 {
					ui.Scroll(c).FillWidth().MaxHeight(220).ClipX().Children(func() {
						ui.Column(c).FillWidth().Padding(14).Radius(16).Background(ColorInfoBlueBg).Border(1, ColorInfoBlue).Gap(8).ClipX().Children(func() {
							ui.Text(c, fmt.Sprintf("可升级画质视频（%d）", len(a.UpgradeCandidates))).FontSize(14).FontWeight(600).TextColor(ColorInfoBlue).SingleLine()
							for _, cand := range a.UpgradeCandidates {
								it := cand
								reqKey := "upgrade-cand:" + firstNonEmptyStrUI(it.ItemKey, it.RawID)
								busy := a.isPending(reqKey)
								ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
									ui.Text(c, fmt.Sprintf("%s（%s）", it.Title, it.UpgradeHint)).
										FontSize(13).TextColor(ColorTextMain).SingleLine().Grow(1).Shrink(1)
									btnText := "升级缓存"
									if busy {
										btnText = "提交中…"
									}
									if AccentPillButton(c, btnText, "升级缓存："+it.RawID).Disabled(busy).Clicked() && !busy {
										a.startUpgradeCandidate(it)
									}
								})
							}
						})
					})
				}

				if a.TaskActionError != "" {
					renderErrorBanner(c, "", a.TaskActionError, nil)
				}
				if finished > 0 && a.taskSource == "" {
					ui.Row(c).FillWidth().Justify(ui.End).AlignItems(ui.Center).Gap(8).Wrap().ClipX().Children(func() {
						if OutlinePillButton(c, fmt.Sprintf("清除已结束（%d）", finished), "清除已结束的任务").Clicked() {
							a.clearTaskInlineConfirms()
							_, err := a.backend.RemoveFinishedTasks()
							a.finishTaskAction(err)
						}
					})
				}
			})
		}

		if a.renderWatchLaterTaskStatus(c) && len(tasks) == 0 {
			return
		}
		if len(tasks) == 0 && a.taskSource != "" {
			ui.Text(c, "当前筛选下没有下载任务").Padding(16).TextColor(ColorTextMuted)
			return
		}
		if len(tasks) == 0 {
			attentionDL := a.attentionDownloadTaskCount()
			emptyTitle := "当前没有进行中的下载任务"
			if attentionDL == 0 && len(a.CacheQueue) == 0 {
				emptyTitle = "当前没有缓存任务"
			}
			emptySub := "在动态、帖子或视频详情上点「缓存」后，下载进度与子文件详情会显示在这里。"
			if attentionDL > 0 {
				emptySub = fmt.Sprintf("另有 %d 个失败或未完成的下载任务等待处理", attentionDL)
			}
			ui.Column(c).Label("下载任务空状态").FillWidth().Padding(40, 16).AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				ui.Text(c, emptyTitle).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				ui.Text(c, emptySub).FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
				if attentionDL > 0 || len(a.CacheQueue) > 0 {
					ui.Row(c).FillWidth().Justify(ui.Center).AlignItems(ui.Center).Gap(8).Wrap().ClipX().Children(func() {
						if attentionDL > 0 {
							if OutlinePillButton(c, fmt.Sprintf("前往「待处理」（%d）", attentionDL), "下载空态跳转待处理").Clicked() {
								a.selectTasksAttentionDownloads()
							}
						}
						if len(a.CacheQueue) > 0 {
							if OutlinePillButton(c, fmt.Sprintf("查看缓存队列（%d）", len(a.CacheQueue)), "下载空态跳转缓存队列").Clicked() {
								a.selectTasksQueue("")
							}
						}
					})
				}
			})
			return
		}

		queuedOrderPos := make(map[string]int)
		queuedTotal := 0
		for _, card := range tasks {
			tk := card.task
			if tk.Status == "queued" && card.later == nil && a.taskSource == "" {
				queuedOrderPos[tk.TaskID] = queuedTotal
				queuedTotal++
			}
		}
		a.TasksListState.Key = func(i int) any {
			if i >= 0 && i < len(tasks) {
				return tasks[i].task.TaskID
			}
			return i
		}
		topPad := float32(16)
		if hasToolbar {
			topPad = 4
		}
		ui.List(c, &a.TasksListState, len(tasks), func(i int) {
			if i < 0 || i >= len(tasks) {
				return
			}
			card := tasks[i]
			padTop := float32(0)
			if i == 0 {
				padTop = topPad
			}
			padBottom := float32(12)
			if i == len(tasks)-1 {
				padBottom = 16
			}
			qPos := -1
			if p, ok := queuedOrderPos[card.task.TaskID]; ok {
				qPos = p
			}
			ui.Column(c).FillWidth().Padding(padTop, 16, padBottom, 16).ClipX().Children(func() {
				a.renderTaskCard(c, card, qPos, queuedTotal)
			})
		}).Label("下载任务列表").Grow(1).FillWidth()
	})
}

func formatBatchRetrySites(sites []string) string {
	var labels []string
	seen := make(map[string]bool, len(sites))
	for _, s := range sites {
		label := siteFullLabel(s)
		if label == "" || seen[label] {
			continue
		}
		seen[label] = true
		labels = append(labels, label)
	}
	if len(labels) == 0 {
		return "对应站点"
	}
	return strings.Join(labels, "、")
}

func formatBatchRetryInfo(res download.BatchRetryResult) string {
	switch {
	case res.Retried > 0 && res.SkippedAuth > 0:
		return fmt.Sprintf("已重新排队 %d 个任务；另有 %d 个任务需先登录%s", res.Retried, res.SkippedAuth, formatBatchRetrySites(res.MissingAuthSites))
	case res.Retried > 0 && res.SkippedDuplicate > 0:
		return fmt.Sprintf("已重新排队 %d 个任务（跳过 %d 个已在队列中的重复任务）", res.Retried, res.SkippedDuplicate)
	case res.Retried > 0:
		return fmt.Sprintf("已重新排队 %d 个任务", res.Retried)
	case res.Retried == 0 && res.SkippedDuplicate > 0:
		return fmt.Sprintf("对应作品已在队列中（跳过 %d 个重复任务）", res.SkippedDuplicate)
	default:
		return ""
	}
}

func (a *App) renderTaskCard(c *ui.Context, card taskCard, queuedPos, queuedTotal int) {
	var localMeta library.ItemMetadata
	hasLocal := false
	if card.later == nil {
		localMeta, hasLocal = a.lookupTaskLocalItemMeta(card.task)
	}
	if card.queue != nil && hasLocal {
		card.addAuthorCheck(a, localMeta)
	}
	task := card.task
	attention := download.IsAttentionTask(task)
	showProgress := !attention || task.TotalBytes > 0 || task.BytesDownloaded > 0
	taskSite := normalizeSiteIDUI(task.Site)
	statusLabel := taskStatusText(task.Status)
	if card.queue != nil {
		statusLabel = "补全失败"
		if card.issue.Deferred {
			statusLabel = "已暂存"
		}
	}
	isPaused := task.Status == "paused" || strings.HasPrefix(task.Status, "paused_")
	canKeepLocal := hasLocal && service.CanKeepLocalItemMeta(localMeta, task.Kind)
	isDegraded := download.IsDegradedTask(task)
	isConflict := download.IsConflictTask(task)
	isPartial := task.Status == "partial"
	isDegradedLocal := isDegraded && canKeepLocal
	isOtherFailed := task.Status == "failed" && !isDegradedLocal && !isConflict

	barCol := ColorInfoBlue
	switch {
	case task.Status == "completed":
		barCol = ColorDotGreen
	case isPaused || isPartial || isDegradedLocal:
		barCol = ColorDotYellow
	case task.Status == "failed":
		barCol = ColorDotRed
	}
	isExpanded := a.ExpandedTaskID == task.TaskID
	if card.later != nil {
		isExpanded = card.later.TaskID != "" && a.WatchLater.ExpandedTaskID == card.later.TaskID
	}

	coverLookupKey := task.ItemKey
	if hasLocal && localMeta.ItemKey != "" {
		coverLookupKey = localMeta.ItemKey
	}

	ui.Column(c).
		FillWidth().
		Padding(14).
		Radius(16).
		Background(ColorBgMain).
		Border(1, ColorBorder).
		Gap(8).
		ClipX().
		Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(12).ClipX().Children(func() {
				if card.later != nil {
					a.renderWatchLaterTaskThumb(c, *card.later, 96, 58)
				} else {
					coverKey, coverRel := a.queueRecentCover(coverLookupKey)
					if hasLocal {
						thumbBtn := ui.ButtonBase(c).
							Label("查看任务本地缩略图：" + task.TaskID).
							Tooltip("查看本地详情").
							Padding(0).
							Radius(10).
							Shrink(0).
							Clip()
						thumbBtn.Children(func() {
							a.renderMediaThumbEdge(c, coverKey, coverRel, avatarThumbEdge, task.Title, "", task.Status, false, 96, 58)
						})
						if thumbBtn.Clicked() {
							a.openTaskLocalItem(localMeta.ItemKey)
						}
					} else {
						a.renderMediaThumbEdge(c, coverKey, coverRel, avatarThumbEdge, task.Title, "", task.Status, false, 96, 58)
					}

				}
				ui.Column(c).Grow(1).Shrink(1).Basis(0).Gap(6).ClipX().Children(func() {
					header := ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX()
					if !attention {
						header = header.Wrap()
					}
					header.Children(func() {
						ui.Row(c).AlignItems(ui.Center).Gap(6).Grow(1).Shrink(1).ClipX().Children(func() {
							DrawStatusDotFull(c, task.Status, task.Progress, isPaused, "任务状态："+statusLabel)
							titleText := task.Title
							if task.TargetID != "" {
								titleText += " (" + task.TargetID + ")"
							}
							if hasLocal {
								titleBtn := ui.ButtonBase(c).
									Label("查看任务本地标题：" + task.TaskID).
									Tooltip("查看本地详情").
									Padding(0).
									Shrink(1).
									ClipX()
								titleBtn.Children(func() {
									titleCol := ColorTextMain
									if titleBtn.Hovered() {
										titleCol = ColorAccent
									}
									ui.Text(c, titleText).
										FontSize(14).FontWeight(600).TextColor(titleCol).SingleLine().Shrink(1)
								})
								if titleBtn.Clicked() {
									a.openTaskLocalItem(localMeta.ItemKey)
								}
							} else {
								ui.Text(c, titleText).
									FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine().Shrink(1)
							}
							renderSiteSmallBadgeWithDot(c, taskSite, "任务站点："+task.TaskID)
							if !attention || card.later != nil {
								ui.Box(c).Shrink(0).Padding(1, 6).Radius(4).Background(ColorBgMain).Border(1, ColorBorder).Children(func() {
									ui.Text(c, card.sourceLabel()).FontSize(11).FontWeight(600).TextColor(ColorTextMuted).SingleLine()
								})
							}
							if task.Status == "queued" && queuedPos >= 0 && queuedTotal >= 2 {
								ui.Box(c).Shrink(0).Padding(1, 6).Radius(4).Background(ColorBgSecondary).Border(1, ColorBorder).Children(func() {
									ui.Text(c, fmt.Sprintf("排队第 %d 位", queuedPos+1)).FontSize(11).FontWeight(500).TextColor(ColorTextMuted).SingleLine()
								})
							}
						})
						headerStatus := statusLabel
						if task.Status == "running" && strings.TrimSpace(task.PhaseHint) != "" {
							headerStatus = strings.TrimSpace(task.PhaseHint)
						}
						if card.later != nil && card.later.TaskID == "" && task.Status == "queued" {
							headerStatus = firstNonEmptyStrUI(task.PhaseHint, "等待入队")
						}
						if task.TotalBytes <= 0 && task.BytesDownloaded > 0 {
							headerStatus += " · 已下载 " + FormatBytes(task.BytesDownloaded)
						}
						if !showProgress || task.TotalBytes <= 0 && task.Progress == 0 {
							ui.Text(c, headerStatus).FontSize(12).FontWeight(600).TextColor(ColorTextMuted).SingleLine().Shrink(1)
							return
						}
						progressSummary := fmt.Sprintf("%s · %.0f%% (%s / %s)",
							headerStatus,
							task.Progress*100,
							FormatBytes(task.BytesDownloaded),
							FormatBytes(task.TotalBytes))
						if task.Status == "running" && task.SpeedBps > 0 {
							progressSummary += " · " + FormatBytes(task.SpeedBps) + "/s"
						}
						ui.Text(c, progressSummary).FontSize(12).FontWeight(600).TextColor(ColorTextMuted).SingleLine().Shrink(1)
					})

					if attention {
						line := card.metadata(localMeta)
						if line != "" || isDegradedLocal {
							ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).ClipX().Children(func() {
								if line != "" {
									ui.Text(c, line).FontSize(12).TextColor(ColorTextMuted).SingleLine().Shrink(1)
								}
								if isDegradedLocal {
									ui.Box(c).Label("任务本地已保留标记：" + task.TaskID).Shrink(0).Children(func() {
										ui.Text(c, "本地缓存已保留").FontSize(12).TextColor(ColorTextMuted).SingleLine()
									})
								}
							})
						}
					}
					if showProgress {
						ui.Box(c).FillWidth().Height(6).Radius(3).Background(ColorBorder).Clip().Draw(func(p *ui.Painter, r ui.Rect) {
							frac := float32(max(0.0, min(1.0, task.Progress)))
							if frac > 0 {
								p.Fill(ui.Rect{X: r.X, Y: r.Y, W: r.W * frac, H: r.H}, barCol, 3)
							}
						})
					}
					if task.QualityHint != "" {
						ui.Text(c, "画质与音轨："+task.QualityHint).FontSize(12).FontWeight(600).TextColor(ColorInfoBlue).SingleLine()
					}
					bannerErr, bannerDetails := formatTaskErrorDisplayUI(task, isPaused)
					if bannerErr != "" {
						isDegradedBanner := isDegraded || strings.EqualFold(strings.TrimSpace(task.ErrorKind), "degraded")
						isLegacyDegradedBanner := isDegradedBanner && download.IsLegacyBareDegradedQualityMessage(bannerErr, bannerDetails)
						if isLegacyDegradedBanner {
							bannerErr += "（旧版记录未保存源站参数，展开可重新检查）"
						}
						bannerBg := ColorErrorBg
						bannerIconCol := ColorError
						bannerTextCol := ColorError
						if isPartial || isPaused || isDegradedLocal {
							bannerBg = ColorWarnBg
							bannerIconCol = ColorDotYellow
							bannerTextCol = ColorTextMain
						}
						ui.Row(c).FillWidth().Padding(6, 10).Radius(8).Background(bannerBg).AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
							DrawIcon(c, "alert-circle", 14, bannerIconCol, 1.8)
							errLine := "原因：" + bannerErr
							maxLines := 2
							if isLegacyDegradedBanner {
								maxLines = 3
							}
							message := ui.Text(c, errLine).FontSize(12).TextColor(bannerTextCol).Grow(1).Shrink(1)
							if !isExpanded || isDegradedBanner {
								message.MaxLines(maxLines)
							}
						})
					}

					if card.later != nil {
						a.renderWatchLaterTaskActions(c, *card.later)
						return
					}
					if a.TaskRemoveConfirmID == task.TaskID {
						ui.Row(c).
							Label("确认移除任务栏："+task.TaskID).
							FillWidth().
							Padding(8, 12).
							Radius(10).
							Background(ColorWarnBg).
							Border(1, ColorDotYellow).
							AlignItems(ui.Center).
							Justify(ui.SpaceBetween).
							Gap(8).
							Wrap().
							ClipX().
							Children(func() {
								ui.Text(c, "确认移除该任务？会删除未完成的临时文件，已缓存完成的文件会保留。").
									FontSize(12).FontWeight(600).TextColor(ColorTextMain).MaxLines(2).Grow(1).Shrink(1)
								ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
									if OutlinePillButton(c, "取消", "取消移除任务："+task.TaskID).Clicked() {
										a.TaskRemoveConfirmID = ""
									}
									if DangerOutlinePillButton(c, "确认移除", "确认移除任务："+task.TaskID).Clicked() {
										a.TaskRemoveConfirmID = ""
										a.finishTaskAction(a.backend.RemoveTask(task.TaskID))
									}
								})
							})
					}

					if a.TaskAcceptConfirmID == task.TaskID && isPartial && canKeepLocal {
						ui.Row(c).
							Label("确认保留已下载栏："+task.TaskID).
							FillWidth().
							Padding(8, 12).
							Radius(10).
							Background(ColorWarnBg).
							Border(1, ColorDotYellow).
							AlignItems(ui.Center).
							Justify(ui.SpaceBetween).
							Gap(8).
							Wrap().
							ClipX().
							Children(func() {
								ui.Text(c, formatAcceptPartialConfirmText(localMeta)).
									FontSize(12).FontWeight(600).TextColor(ColorTextMain).MaxLines(3).Grow(1).Shrink(1)
								ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
									if OutlinePillButton(c, "取消", "取消保留已下载："+task.TaskID).Clicked() {
										a.TaskAcceptConfirmID = ""
									}
									if AccentOutlinePillButton(c, "确认保留", "确认保留已下载："+task.TaskID).Clicked() {
										a.acceptPartialTaskAction(task.TaskID)
									}
								})
							})
					}

					if a.TaskExcludeConfirmID == task.TaskID && isOtherFailed && !canKeepLocal {
						ui.Row(c).
							Label("确认排除自动缓存栏："+task.TaskID).
							FillWidth().
							Padding(8, 12).
							Radius(10).
							Background(ColorWarnBg).
							Border(1, ColorDotYellow).
							AlignItems(ui.Center).
							Justify(ui.SpaceBetween).
							Gap(8).
							Wrap().
							ClipX().
							Children(func() {
								ui.Text(c, "确认不再自动缓存该条目并移除任务记录？后续定时/全部缓存将跳过此条目，手动缓存仍可恢复。").
									FontSize(12).FontWeight(600).TextColor(ColorTextMain).MaxLines(3).Grow(1).Shrink(1)
								ui.Row(c).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
									if OutlinePillButton(c, "取消", "取消排除自动缓存："+task.TaskID).Clicked() {
										a.TaskExcludeConfirmID = ""
									}
									if DangerOutlinePillButton(c, "确认并移除", "确认排除自动缓存："+task.TaskID).Clicked() {
										a.ignoreTaskAndExcludeAction(task.TaskID)
									}
								})
							})
					}

					ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().ClipX().Children(func() {
						switch {
						case card.queue != nil:
							a.renderBackfillAction(c, card)
						case isDegradedLocal:
							if AccentPillButton(c, "保留本地缓存", "保留本地缓存："+task.TaskID).Clicked() {
								a.keepLocalAndDismissTaskAction(task.TaskID)
							}
						case isConflict:
							if AccentPillButton(c, "查看内容冲突", "查看内容冲突："+task.TaskID).Clicked() {
								a.clearTaskInlineConfirms()
								a.openConflictForTask(task)
							}
						case isPartial || isOtherFailed:
							label := "重试"
							if isPartial {
								label = "重试补全"
							}
							if AccentPillButton(c, label, "重试任务："+task.TaskID).Clicked() {
								a.retryTask(task.TaskID)
							}
							if task.CanKeepAudioTail() && OutlinePillButton(c, "仍缓存（末段仅音频）", "保留完整音频和较短画面："+task.TaskID).Clicked() {
								a.clearTaskInlineConfirms()
								_, err := a.backend.RetryWithAudioTail(task.TaskID)
								a.finishTaskAction(err)
							}
						default:
							if task.Status == "running" || task.Status == "queued" {
								if OutlinePillButton(c, "暂停", "暂停任务："+task.TaskID).Clicked() {
									a.clearTaskInlineConfirms()
									_, err := a.backend.PauseTask(task.TaskID)
									a.finishTaskAction(err)
								}
							}
							if isPaused {
								if AccentPillButton(c, "继续", "继续任务："+task.TaskID).Clicked() {
									a.clearTaskInlineConfirms()
									_, err := a.backend.ResumeTask(task.TaskID)
									a.finishTaskAction(err)
								}
							}
							if task.Status == "completed" || task.Status == "canceled" {
								if OutlinePillButton(c, "移除", "移除任务："+task.TaskID).Clicked() {
									a.clearTaskInlineConfirms()
									a.finishTaskAction(a.backend.RemoveTask(task.TaskID))
								}
							} else {
								if !attention && DangerOutlinePillButton(c, "取消", "取消任务："+task.TaskID).Clicked() {
									a.clearTaskInlineConfirms()
									_, err := a.backend.CancelTask(task.TaskID)
									a.finishTaskAction(err)
								}
							}
						}

						expandLabel := "展开详情"
						if isExpanded {
							expandLabel = "收起详情"
						}
						if OutlinePillButton(c, expandLabel, "展开任务详情："+task.TaskID).Clicked() {
							a.taskResponseID = ""
							if isExpanded {
								a.ExpandedTaskID = ""
							} else {
								a.ExpandedTaskID = task.TaskID
							}
						}

						if attention {
							a.renderTaskMenu(c, card, localMeta, hasLocal, canKeepLocal)
						}

						if task.Status == "queued" && queuedPos >= 0 && queuedTotal >= 2 {
							if compactOrderButton(c, "置顶", "置顶下载任务："+task.TaskID, queuedPos == 0) {
								_, err := a.backend.MoveDownloadTask(task.TaskID, service.QueueMoveTop)
								a.finishTaskAction(err)
							}
							if compactOrderButton(c, "上移", "上移下载任务："+task.TaskID, queuedPos == 0) {
								_, err := a.backend.MoveDownloadTask(task.TaskID, service.QueueMoveUp)
								a.finishTaskAction(err)
							}
							if compactOrderButton(c, "下移", "下移下载任务："+task.TaskID, queuedPos >= queuedTotal-1) {
								_, err := a.backend.MoveDownloadTask(task.TaskID, service.QueueMoveDown)
								a.finishTaskAction(err)
							}
						}
					})
				})
			})

			if isExpanded && card.later != nil {
				a.renderWatchLaterTaskDetailPanel(c, *card.later)
			} else if isExpanded {
				a.renderDownloadTaskDetail(c, card, localMeta, hasLocal)
			}
		})
}

func formatTaskErrorDisplayUI(task download.Task, isPaused bool) (summary string, details []string) {
	raw := firstNonEmptyStrUI(task.LastError, task.ErrorMessage)
	if raw == "" && isPaused && strings.TrimSpace(task.PauseReason) != "" && strings.TrimSpace(task.PauseReason) != "user" {
		raw = taskPauseReasonText(task.PauseReason)
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return downloadErrorKindLabel(task.ErrorKind), nil
	}
	// Older partial records lost the HTTP classification during aggregation.
	if task.Status == "partial" && strings.Contains(raw, "部分媒体下载失败 (img_") && strings.Contains(raw, ": bilibili [unavailable http=404]") {
		return "部分图片地址已失效（HTTP 404），已保存可用内容。", []string{raw}
	}
	if download.IsDegradedTask(task) || strings.EqualFold(strings.TrimSpace(task.ErrorKind), "degraded") {
		return download.TrimRemoteDegradedPrefix(raw)
	}
	rawLines := strings.Split(raw, "\n")
	lines := make([]string, 0, len(rawLines))
	for _, ln := range rawLines {
		if trimmed := strings.TrimSpace(ln); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	if len(lines) == 0 {
		return "", nil
	}
	return lines[0], lines[1:]
}

func renderTaskDiffDetailRowUI(
	c *ui.Context,
	barCol, badgeFg, badgeBg, badgeBorder, bodyCol ui.Color,
	badgeText, bodyText string,
	boldBody bool,
) {
	ui.Row(c).
		FillWidth().
		Padding(2, 0, 2, 8).
		BorderWidth(0, 0, 0, 2).
		BorderColor(barCol).
		AlignItems(ui.Start).
		Gap(6).
		ClipX().
		Children(func() {
			ui.Box(c).
				Shrink(0).
				Padding(1, 6).
				Radius(4).
				Background(badgeBg).
				Border(1, badgeBorder).
				Children(func() {
					ui.Text(c, badgeText).
						FontSize(11).
						FontWeight(600).
						TextColor(badgeFg).
						SingleLine()
				})
			txt := ui.Text(c, bodyText).
				FontSize(12).
				LineHeight(LineHeightCompact).
				TextColor(bodyCol).
				Grow(1).
				Shrink(1)
			if boldBody {
				txt.FontWeight(600)
			}
		})
}

func renderTaskReasonDetailLineUI(c *ui.Context, line string, idx int) {
	switch {
	case strings.HasPrefix(line, "[更低] "):
		renderTaskDiffDetailRowUI(
			c,
			ColorDotRed,
			ColorError, ColorErrorBg, ColorErrorBorder,
			ColorTextMain,
			"更低", strings.TrimSpace(strings.TrimPrefix(line, "[更低] ")),
			true,
		)
	case strings.HasPrefix(line, "[不同] "):
		renderTaskDiffDetailRowUI(
			c,
			ColorDotYellow,
			ColorWarnText, ColorWarnBg, ColorWarnBorder,
			ColorTextMain,
			"不同", strings.TrimSpace(strings.TrimPrefix(line, "[不同] ")),
			false,
		)
	case strings.HasPrefix(line, "[更高] "):
		renderTaskDiffDetailRowUI(
			c,
			ColorDotGreen,
			ColorSuccessText, ColorSuccessBg, ColorSuccessBorder,
			ColorTextMain,
			"更高", strings.TrimSpace(strings.TrimPrefix(line, "[更高] ")),
			false,
		)
	case strings.HasPrefix(line, "相同参数："):
		renderTaskDiffDetailRowUI(
			c,
			ColorBorderStrong,
			ColorTextMuted, ColorBgMain, ColorBorderStrong,
			ColorTextMuted,
			"相同", strings.TrimSpace(strings.TrimPrefix(line, "相同参数：")),
			false,
		)
	case strings.HasPrefix(line, "补充参数："):
		renderTaskDiffDetailRowUI(
			c,
			ColorBorder,
			ColorTextMuted, ColorBgMain, ColorBorder,
			ColorTextMuted,
			"补充", strings.TrimSpace(strings.TrimPrefix(line, "补充参数：")),
			false,
		)
	case strings.HasPrefix(line, "本地参数："):
		ui.Box(c).
			FillWidth().
			Padding(1, 0, 1, 8).
			BorderWidth(0, 0, 0, 2).
			BorderColor(ColorDotGreen).
			ClipX().
			Children(func() {
				ui.Text(c, line).
					FontSize(12).
					LineHeight(LineHeightCompact).
					TextColor(ColorTextMain)
			})
	case strings.HasPrefix(line, "源站参数："):
		ui.Box(c).
			FillWidth().
			Padding(1, 0, 1, 8).
			BorderWidth(0, 0, 0, 2).
			BorderColor(ColorDotYellow).
			ClipX().
			Children(func() {
				ui.Text(c, line).
					FontSize(12).
					LineHeight(LineHeightCompact).
					TextColor(ColorTextMuted)
			})
	case strings.HasPrefix(line, "· ") && !strings.HasPrefix(line, "· …"):
		box := ui.Box(c).FillWidth().ClipX()
		if idx > 0 {
			box.Padding(4, 0, 0, 0)
		}
		box.Children(func() {
			ui.Text(c, line).
				FontSize(12).
				FontWeight(600).
				LineHeight(LineHeightCompact).
				TextColor(ColorTextMain)
		})
	default:
		ui.Text(c, line).
			FontSize(12).
			LineHeight(LineHeightCompact).
			TextColor(ColorTextMuted)
	}
}

func (a *App) renderDownloadTaskDetail(c *ui.Context, card taskCard, localMeta library.ItemMetadata, hasLocal bool) {
	task := card.task
	files := task.Files
	attempts := task.Attempts
	if card.queue == nil {
		if detail, ok := a.lookupTaskDetailCached(task); ok {
			if len(detail.Files) > 0 {
				files = detail.Files
			}
			if len(detail.Attempts) > 0 {
				attempts = detail.Attempts
			}
		}
	}
	isPaused := task.Status == "paused" || strings.HasPrefix(task.Status, "paused_")
	reasonSummary, reasonDetails := formatTaskErrorDisplayUI(task, isPaused)

	ui.Column(c).
		FillWidth().
		Padding(10, 12).
		Radius(12).
		Background(ColorBgMain).
		Border(1, ColorBorder).
		Gap(6).
		ClipX().
		Children(func() {
			isDegraded := strings.EqualFold(strings.TrimSpace(task.ErrorKind), "degraded")
			if reasonSummary != "" && (isDegraded || len(reasonDetails) != 0) {
				heading := "失败原因详情"
				switch {
				case isDegraded:
					heading = "降级保护原因详情"
				case isPaused:
					heading = "暂停原因详情"
				case task.Status == "partial":
					heading = "未完成原因详情"
				}
				legacyBareDegraded := isDegraded && download.IsLegacyBareDegradedQualityMessage(reasonSummary, reasonDetails)
				ui.Column(c).
					Label("任务原因详情："+task.TaskID).
					FillWidth().
					Padding(8, 10).
					Radius(8).
					Background(ColorBgSecondary).
					Gap(4).
					ClipX().
					Children(func() {
						ui.Text(c, heading).
							FontSize(12).FontWeight(600).TextColor(ColorTextMain).SingleLine()
						if legacyBareDegraded {
							renderAutoCacheDependencyWarning(
								c,
								"旧版降级记录提示："+task.TaskID,
								"旧版本记录未保存源站参数，暂无可对比的源站差异；点击「重新检查」将向源站重新拉取参数并生成逐项对比（不会覆盖本地缓存）。",
								func() {
									btn := OutlinePillButton(c, "重新检查", "旧版降级重新检查："+task.TaskID)
									btn.Shrink(0)
									if btn.Clicked() {
										a.clearTaskInlineConfirms()
										_, err := a.backend.RetryTask(task.TaskID)
										a.finishTaskAction(err)
									}
								},
							)
						}
						summaryCol := ColorTextMain
						if legacyBareDegraded {
							summaryCol = ColorTextMuted
						}
						if isDegraded {
							ui.Text(c, reasonSummary).FontSize(12).LineHeight(LineHeightCompact).TextColor(summaryCol)
						}
						for idx, line := range reasonDetails {
							renderTaskReasonDetailLineUI(c.Key(idx), line, idx)
						}
						if legacyBareDegraded && hasLocal {
							if cachedLines := download.FormatLocalCachedQualityLines(localMeta); len(cachedLines) > 0 {
								ui.Column(c).
									Label("任务本地已缓存参数："+task.TaskID).
									FillWidth().
									Padding(4, 0, 0, 0).
									Gap(3).
									ClipX().
									Children(func() {
										ui.Text(c, "仅本地已缓存参数（未记录当时源站值，无法直接对比）").
											FontSize(12).FontWeight(600).LineHeight(LineHeightCompact).TextColor(ColorTextMuted)
										for idx, line := range cachedLines {
											ui.Box(c.Key(idx)).
												FillWidth().
												Padding(1, 0, 1, 8).
												BorderWidth(0, 0, 0, 2).
												BorderColor(ColorBorderStrong).
												ClipX().
												Children(func() {
													ui.Text(c, line).
														FontSize(12).
														LineHeight(LineHeightCompact).
														TextColor(ColorTextMuted)
												})
										}
									})
							}
						}
					})
			}

			if download.IsAttentionTask(task) {
				if card.issue.Local != "" {
					ui.Text(c, "本地清单："+card.issue.Local).FontSize(12).TextColor(ColorTextMain)
				}
				if card.issue.Missing != "" {
					ui.Text(c, "待补："+card.issue.Missing).FontSize(12).TextColor(ColorTextMain)
				}
				if tip := card.advice(hasLocal && service.CanKeepLocalItemMeta(localMeta, task.Kind)); tip != "" {
					ui.Text(c, "处理建议："+tip).FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMain)
				}
				a.renderTaskResponse(c, card, attempts)
				if card.queue != nil {
					return
				}
			}
			if hasLocal && len(localMeta.Missing) > 0 {
				ui.Column(c).
					Label("任务缺失项明细："+task.TaskID).
					FillWidth().
					Padding(8, 10).
					Radius(8).
					Background(ColorBgSecondary).
					Gap(4).
					ClipX().
					Children(func() {
						ui.Text(c, fmt.Sprintf("缺失项明细（%d 项）", len(localMeta.Missing))).
							FontSize(12).FontWeight(600).TextColor(ColorTextMain).SingleLine()
						for _, miss := range localMeta.Missing {
							target := strings.TrimSpace(miss.Item)
							reason := strings.TrimSpace(miss.Reason)
							line := ""
							switch {
							case target != "" && reason != "":
								line = fmt.Sprintf("· %s：%s", target, reason)
							case reason != "":
								line = "· " + reason
							case target != "":
								line = "· " + target
							}
							if line != "" {
								ui.Text(c, line).
									FontSize(12).
									LineHeight(LineHeightCompact).
									TextColor(ColorTextMuted).
									MaxLines(3)
							}
						}
					})
			}

			ui.Text(c, fmt.Sprintf("逐文件进度清单（%d 个文件）", len(files))).
				FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			if len(files) == 0 {
				emptyMsg := "正在准备文件清单…"
				if task.Status == "completed" || task.Status == "canceled" || task.Status == "failed" {
					emptyMsg = "暂无逐文件明细"
				}
				ui.Text(c, emptyMsg).FontSize(12).TextColor(ColorTextMuted).SingleLine()
			}
			for _, f := range files {
				fl := f
				fileErr := strings.TrimSpace(fl.Error)
				ui.Column(c).FillWidth().Gap(2).ClipX().Children(func() {
					ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
						ui.Text(c, fmt.Sprintf("[%s] %s", taskFileRoleLabel(fl.Role), fl.Path)).
							FontSize(12).FontWeight(600).TextColor(ColorTextMain).SingleLine().Grow(1).Shrink(1)
						fileSummary := fmt.Sprintf("%s · %s / %s",
							taskFileStatusLabel(fl.Status),
							FormatBytes(fl.DownloadedBytes),
							FormatBytes(fl.TotalBytes))
						if (fl.Status == "downloading" || fl.Status == "verifying") && fl.SpeedBps > 0 {
							fileSummary += " · " + FormatBytes(fl.SpeedBps) + "/s"
						}
						ui.Text(c, fileSummary).FontSize(12).TextColor(ColorTextMuted).SingleLine().Shrink(0)
					})
					if fileErr != "" {
						ui.Box(c).FillWidth().Padding(0, 0, 2, 10).ClipX().Children(func() {
							ui.Text(c, "失败原因："+fileErr).
								FontSize(11).
								LineHeight(LineHeightCompact).
								TextColor(ColorError).
								MaxLines(2)
						})
					}
				})
			}
			if len(attempts) > 0 {
				ui.Text(c, fmt.Sprintf("最近分段重试记录（已脱敏，共 %d 条）", len(attempts))).
					FontSize(12).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				limit := min(len(attempts), 5)
				for i := 0; i < limit; i++ {
					att := attempts[len(attempts)-1-i]
					errKind := firstNonEmptyStrUI(downloadErrorKindLabel(att.ErrorKind), "异常")
					ui.Text(c, fmt.Sprintf("%s · 文件 %s · 节点 %s · 偏移 %s · %s (第 %d 次)",
						att.Time, att.File, att.Host, FormatBytes(att.Offset), errKind, att.Attempt)).
						FontSize(11).TextColor(ColorTextMuted).SingleLine()
				}
			}
		})
}
