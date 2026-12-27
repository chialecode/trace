package ui

import (
	"context"
	"fmt"
	"iter"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/site"
	"github.com/egoist/mygo/ui"
)

// Queue issues share the download presentation, but only the owning queue
// can retry or skip them. Their display IDs never reach the downloader.
type taskCard struct {
	task      download.Task
	later     *service.WatchLaterTaskEntry
	queue     *service.CacheQueueTask
	issue     service.BackfillIssue
	authorUID string
	response  string
}

type authorCheck struct {
	at     string
	banned bool
}

func backfillCard(q *service.CacheQueueTask, issue service.BackfillIssue) taskCard {
	reason := issue.Reason()
	return taskCard{queue: q, issue: issue, response: issue.Response, task: download.Task{
		TaskID: "backfill:" + q.ID + ":" + issue.ItemKey, Site: q.Site, ItemKey: issue.ItemKey,
		Title: firstNonEmptyStrUI(issue.Title, issue.ItemKey), Status: "failed", UpdatedAt: issue.CheckedAt,
		ErrorMessage: firstNonEmptyStrUI(reason, q.StopReason, "未能核对源站内容"),
	}}
}

func (card *taskCard) addAuthorCheck(a *App, meta library.ItemMetadata) {
	uid, err := site.NormalizeUID(site.Douyin, meta.Author.UID)
	if card.task.Site != "douyin" || err != nil || !strings.HasPrefix(uid, "MS4") {
		return
	}
	card.authorUID = uid
	check, ok := a.backfillAuthorStatus[card.queue.ID+":"+uid]
	if !ok || !card.issue.CanDefer {
		return
	}
	result := "未返回明确封禁标记"
	if check.banned {
		card.task.ErrorMessage = "未获取到作品详情，作者主页显示该账号已被封禁。"
		result = `{"is_ban":true}`
	}
	card.response += "\n作者主页 · " + check.at + " · " + result
}

func (a *App) checkBackfillAuthor(queueID, uid string) {
	key := queueID + ":" + uid
	delete(a.backfillAuthorStatus, key)
	request(a, "backfill-profile", func(ctx context.Context) (*service.DouyinUserView, error) {
		return a.backend.DouyinUser(ctx, uid)
	}, func(profile *service.DouyinUserView) {
		if profile == nil || profile.SecUID != uid {
			return
		}
		if a.backfillAuthorStatus == nil {
			a.backfillAuthorStatus = map[string]authorCheck{}
		}
		a.backfillAuthorStatus[key] = authorCheck{at: time.Now().Format("01-02 15:04:05"), banned: profile.IsBanned}
	})
}

func (card taskCard) metadata(local library.ItemMetadata) string {
	var parts []string
	if name := firstNonEmptyStrUI(card.task.AuthorName, local.Author.Name); name != "" {
		parts = append(parts, name)
	}
	switch {
	case card.later != nil:
		if card.later.RescuedOffline {
			parts = append(parts, "源站已失效 · 仅本地可用")
		}
	case card.queue != nil:
		parts = append(parts, "历史补全")
	case card.task.Source == "auto":
		parts = append(parts, "自动缓存")
	case card.task.Source == "manual":
		parts = append(parts, "手动缓存")
	case card.task.Source == "queue":
		parts = append(parts, "缓存队列")
	}
	if when := formatRFC3339Clock(card.task.UpdatedAt, true); when != "" {
		parts = append(parts, when)
	}
	return strings.Join(parts, " · ")
}

func (card taskCard) backfillAction() string {
	if card.issue.Deferred && card.queue.ReviewingDeferred() {
		return "复查这条"
	}
	if !card.issue.Deferred && card.issue.CanDefer && card.queue.CanDeferBackfill() {
		return "暂存"
	}
	return ""
}

func (a *App) renderBackfillAction(c *ui.Context, card taskCard) {
	if label := card.backfillAction(); label != "" {
		if AccentPillButton(c, label, label+"："+card.task.TaskID).Clicked() {
			_, err := a.backend.SetBackfillDeferred(card.queue.ID, card.issue.ItemKey, !card.issue.Deferred)
			a.finishCacheQueueAction(err)
		}
	} else if a.effectiveTasksSection() == TasksSectionAttention && AccentPillButton(c, "查看队列", "查看队列："+card.task.TaskID).Clicked() {
		a.OpenCacheQueueTask(card.queue.ID)
	}
}

func (a *App) renderTaskMenu(c *ui.Context, card taskCard, meta library.ItemMetadata, local, keep bool) {
	t := card.task
	if card.queue != nil && !local && (a.effectiveTasksSection() != TasksSectionAttention || card.backfillAction() == "") {
		return
	}
	input, url := taskParseInputAndURL(t, meta, local)
	key := "task-card:" + t.TaskID
	open := a.PostMenuKey == key
	MoreMenuButton(c, "任务更多："+t.TaskID, 30, &open, func(m *ui.Menu) {
		if local && m.Item("查看本地").Chosen() {
			a.openTaskLocalItem(meta.ItemKey)
		}
		if input != "" && m.Item("在解析页打开").Chosen() {
			a.openTaskInParse(input)
		}
		if url != "" && m.Item("在浏览器中打开").Chosen() {
			a.showError(a.backend.OpenExternalLink(url))
		}
		if card.authorUID != "" && m.Item("在浏览器中打开作者主页").Chosen() {
			a.showError(a.backend.OpenExternalLink("https://www.douyin.com/user/" + card.authorUID))
		}
		if local && m.Item("在资源管理器中显示").Chosen() {
			a.showError(a.backend.OpenItemFolder(meta.ItemKey))
		}
		if q := card.queue; q != nil {
			if card.authorUID != "" && card.issue.CanDefer && isUnfinishedCacheQueueStatus(q.Status) {
				if m.Item("重新检查作者状态").Disabled(a.isPending("backfill-profile")).Chosen() {
					a.checkBackfillAuthor(q.ID, card.authorUID)
				}
				skipKey := "skip-author:" + q.ID
				if m.Item("本轮跳过该作者").Disabled(!q.CanSkipBackfillAuthor() || a.isPending(skipKey)).Chosen() {
					request(a, skipKey, func(context.Context) (int, error) {
						return a.backend.SkipBackfillAuthor(q.ID, t.ItemKey, card.authorUID)
					}, func(int) { a.finishCacheQueueAction(nil) })
				}
			}
			if a.effectiveTasksSection() == TasksSectionAttention && card.backfillAction() != "" && m.Item("查看补全队列").Chosen() {
				a.OpenCacheQueueTask(q.ID)
			}
			return
		}
		if t.Status == "paused" || strings.HasPrefix(t.Status, "paused_") {
			if m.Item("取消").Danger().Chosen() {
				a.clearTaskInlineConfirms()
				_, err := a.backend.CancelTask(t.TaskID)
				a.finishTaskAction(err)
			}
			return
		}
		if !download.IsConflictTask(t) {
			switch {
			case download.IsDegradedTask(t) && keep:
				if m.Item("重试").Chosen() {
					a.retryTask(t.TaskID)
				}
			case t.Status == "partial":
				if keep && m.Item("保留已下载").Chosen() {
					a.openTaskAcceptConfirm(t.TaskID)
				}
				if local && meta.ItemKey != "" && meta.Kind != "live" && !meta.IsArchivedSnapshot() && m.Item("强制重新下载").Chosen() {
					a.openForceRecacheConfirm(meta.ItemKey, firstNonEmptyStrUI(t.Title, meta.Title, t.TargetID))
				}
			case keep:
				if m.Item("保留本地缓存").Chosen() {
					a.keepLocalAndDismissTaskAction(t.TaskID)
				}
			case canonicalTaskItemKeyUI(t) != "":
				if m.Item("不再自动缓存并移除").Chosen() {
					a.openTaskExcludeConfirm(t.TaskID)
				}
			}
		}
		if m.Item("移除任务记录").Chosen() {
			a.openTaskRemoveConfirm(t.TaskID)
		}
		if local && !download.IsConflictTask(t) {
			m.Separator()
			if m.Item("删除本地缓存").Danger().Chosen() {
				a.requestLibraryDelete(meta)
			}
		}
	})
	keyedMenuOpen(&a.PostMenuKey, key, open)
}

func (a *App) retryTask(id string) {
	a.clearTaskInlineConfirms()
	_, err := a.backend.RetryTask(id)
	a.finishTaskAction(err)
}

func (a *App) renderTaskResponse(c *ui.Context, card taskCard, attempts []download.TaskAttempt) {
	var lines []string
	if card.response != "" {
		lines = append(lines, card.response)
	}
	for i := len(attempts) - 1; i >= 0; i-- {
		att := attempts[i]
		if att.HTTPStatus > 0 {
			lines = append(lines, fmt.Sprintf("%s · %s · 第 %d 次 · HTTP %d", att.Time, att.File, att.Attempt, att.HTTPStatus))
		}
	}
	if len(lines) == 0 {
		return
	}
	id := card.task.TaskID
	label := "查看站点响应"
	if a.taskResponseID == id {
		label = "收起站点响应"
	}
	ui.Row(c).FillWidth().Gap(6).Wrap().Children(func() {
		if OutlinePillButton(c, label, "站点响应："+id).Clicked() {
			if a.taskResponseID == id {
				a.taskResponseID = ""
			} else {
				a.taskResponseID = id
			}
		}
		if a.taskResponseID == id && OutlinePillButton(c, "复制诊断信息", "复制诊断信息："+id).Clicked() {
			c.WriteClipboard(strings.Join(lines, "\n"))
			a.notifyInfo("已复制诊断信息")
		}
	})
	if a.taskResponseID == id {
		ui.Text(c, "站点响应摘要（已脱敏）").FontSize(12).FontWeight(600).TextColor(ColorTextMain)
		for _, line := range lines {
			ui.Text(c, line).FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted)
		}
	}
}

func (card taskCard) advice(keep bool) string {
	t := card.task
	if q := card.queue; q != nil {
		var tips []string
		switch {
		case q.ReviewingDeferred():
			tips = append(tips, "可复查这条作品，或从队列复查全部暂存作品。")
		case card.issue.Deferred:
			tips = append(tips, "其余作品处理完后，可回到队列复查。")
		case card.issue.CanDefer && q.CanDeferBackfill():
			tips = append(tips, "暂存后先处理其余作品。")
		default:
			tips = append(tips, q.StopReason)
		}
		if q.Status == service.CacheQueueWaitingBackoff && q.NextRunAt != "" {
			tips = append(tips, "队列将在 "+formatRFC3339Clock(q.NextRunAt, true)+" 后继续。")
		}
		if card.authorUID != "" && card.issue.CanDefer && q.CanSkipBackfillAuthor() {
			tips = append(tips, "也可从更多菜单跳过该作者本轮待补作品，保留本地缓存。")
		}
		return strings.Join(tips, "")
	}
	switch {
	case download.IsConflictTask(t):
		return "对比本地和源站版本后选择保留方式。"
	case download.IsDegradedTask(t) && keep:
		return "保留本地缓存会移除这条失败记录，并暂停自动复查。"
	case t.Status == "partial" && keep:
		return "可重试补全，或在更多菜单选择保留已下载，忽略缺失项并标记完成。"
	case t.Status == "partial":
		return "可重试补全，或从更多菜单移除任务记录。"
	case t.Status == "paused" || strings.HasPrefix(t.Status, "paused_"):
		return ""
	case t.ErrorKind == "auth_required":
		return "请在设置中重新登录该站点后再试。"
	case t.ErrorKind == "network":
		return "检查网络连接后重试。"
	case t.ErrorKind == "rate_limited" || t.ErrorKind == "risk_control":
		return "等待站点恢复后再继续。"
	case keep:
		return "可重试，或在更多菜单保留本地缓存并移除失败记录。"
	}
	return ""
}

func (card taskCard) sourceLabel() string {
	if card.later != nil {
		return "稍后再看"
	}
	if card.queue != nil || card.task.Source == "auto" || card.task.Source == "queue" {
		return "自动缓存"
	}
	return "手动下载"
}

func watchLaterCard(e *service.WatchLaterTaskEntry) taskCard {
	return taskCard{later: e, task: download.Task{
		TaskID: "wl:" + firstNonEmptyStrUI(e.TaskID, e.ItemKey), ItemKey: e.ItemKey, Site: e.Site, Kind: e.Kind,
		Title: formatWatchLaterTaskDisplayTitle(*e), AuthorName: e.AuthorName, Status: e.Status, Source: e.Source,
		Progress: e.Progress, BytesDownloaded: e.Bytes, TotalBytes: e.TotalBytes, SpeedBps: e.SpeedBps,
		PhaseHint: e.PhaseHint, QualityHint: e.QualityHint, PauseReason: e.PauseReason,
		ErrorKind: e.ErrorKind, ErrorMessage: e.ErrorMessage, UpdatedAt: e.UpdatedAt,
	}}
}

func (a *App) openWatchLaterTask(item service.WatchLaterItemDTO) {
	a.Navigate(RouteTasks)

	a.TasksListState = ui.ListState{}
	a.attentionDownloadsScroll = ui.ScrollState{}
	if item.CacheState == service.WatchLaterCacheFailed || item.CacheState == service.WatchLaterCachePartial {
		a.selectTasksAttentionDownloads()
	} else {
		a.selectTasksDownloads()
	}
	a.taskFocusKey = item.ItemKey
	a.taskSource = "稍后再看"
	a.followWatchLaterTask()
}

func (a *App) followWatchLaterTask() {
	if a.taskFocusKey == "" || a.CurrentRoute != RouteTasks {
		return
	}
	for _, entries := range [][]service.WatchLaterTaskEntry{a.WatchLater.TasksSnapshot.Active, a.WatchLater.TasksSnapshot.Failed} {
		for _, e := range entries {
			if e.ItemKey != a.taskFocusKey {
				continue
			}
			key := a.taskFocusKey
			if laterNeedsAttention(e) {
				if a.TasksSection != TasksSectionAttention {
					a.selectTasksAttentionDownloads()
				}
			} else if a.TasksSection != TasksSectionActive {
				a.selectTasksDownloads()
			}
			a.taskFocusKey, a.taskSource = key, "稍后再看"
			return
		}
	}
}

func (a *App) matchesTaskSource(card taskCard) bool {
	if a.taskFocusKey != "" {
		return card.later != nil && card.task.ItemKey == a.taskFocusKey
	}
	return a.taskSource == "" || a.taskSource == card.sourceLabel()
}

func (a *App) renderTaskSourceFilter(c *ui.Context) {
	if a.taskFocusKey != "" {
		if OutlinePillButton(c, "查看全部任务", "清除条目筛选").Clicked() {
			a.taskFocusKey, a.taskSource = "", ""
		}
		return
	}
	if a.effectiveTasksSection() == TasksSectionAttention {
		source := firstNonEmptyStrUI(a.taskSource, "全部来源")
		if ui.Select(c, &source, []string{"全部来源", "稍后再看", "手动下载", "自动缓存"}).Label("失败下载来源").Changed() {
			if source == "全部来源" {
				source = ""
			}
			a.taskSource = source
			a.TasksListState = ui.ListState{}
			a.attentionDownloadsScroll = ui.ScrollState{}
		}
		return
	}
	renderSegmentedPills(c, a.taskSource, []segmentedChoice{
		{Key: "", Text: "全部", Label: "下载来源：全部"},
		{Key: "稍后再看", Text: "稍后再看", Label: "下载来源：稍后再看"},
		{Key: "手动下载", Text: "手动下载", Label: "下载来源：手动下载"},
		{Key: "自动缓存", Text: "自动缓存", Label: "下载来源：自动缓存"},
	}, func(next string) {
		a.taskSource = next
		a.TasksListState = ui.ListState{}
		a.attentionDownloadsScroll = ui.ScrollState{}
	})
}

func laterNeedsAttention(e service.WatchLaterTaskEntry) bool {
	return download.IsAttentionTask(download.Task{Status: e.Status, PauseReason: e.PauseReason})
}

func (a *App) laterTasks(attention bool) iter.Seq[*service.WatchLaterTaskEntry] {
	return func(yield func(*service.WatchLaterTaskEntry) bool) {
		snap := a.WatchLater.TasksSnapshot
		for _, entries := range [][]service.WatchLaterTaskEntry{snap.Active, snap.Failed} {
			for i := range entries {
				if laterNeedsAttention(entries[i]) == attention && !yield(&entries[i]) {
					return
				}
			}
		}
	}
}

func (a *App) renderWatchLaterTaskStatus(c *ui.Context, empty bool) bool {
	if a.taskSource != "" && a.taskSource != "稍后再看" {
		return false
	}
	if empty && a.WatchLater.TasksLoading {
		ui.Text(c, "正在加载稍后再看任务…").Padding(12).TextColor(ColorTextMuted)
		return true
	}
	if msg := a.WatchLater.TasksLoadError; msg != "" {
		renderErrorBanner(c, "稍后再看任务加载失败", "稍后再看任务加载失败："+msg, func() {
			if OutlinePillButton(c, "重新加载", "重新加载稍后再看任务").Clicked() {
				a.scheduleWatchLaterTasksRefresh()
			}
		})
		return empty
	}
	return false
}
