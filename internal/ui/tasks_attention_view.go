package ui

import (
	"fmt"
	"slices"
	"strings"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

func (a *App) retryableDownloadTasks() []download.Task {
	var out []download.Task
	for _, t := range a.Tasks {
		if download.IsAttentionTask(t) {
			out = append(out, t)
		}
	}
	return out
}

func taskPauseReasonText(reason string) string {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "network", "timeout", "http", "io":
		return "因网络中断暂停，可继续下载"
	case "app_closed", "shutdown", "restart":
		return "上次关闭应用时未完成，可继续下载"
	case "auth_required", "auth", "expired":
		return "登录状态失效导致暂停，重新登录后可继续"
	case "rate_limited", "risk_control", "challenge":
		return "触发风控或限流已暂停，请稍后再试"
	case "disk_full", "no_space":
		return "磁盘空间不足导致暂停"
	default:
		if strings.TrimSpace(reason) != "" {
			return "已暂停（" + strings.TrimSpace(reason) + "），可继续下载"
		}
		return ""
	}
}

// renderTasksAttentionView organizes items requiring user action on Tasks › 待处理
// into 3 pinned category sub-tabs (matching Tasks › 进行中):
// 1. 失败下载 (retryable failed/partial/error-paused download tasks)
// 2. 内容冲突 (cache conflicts)
// 3. 录制异常 (recent 7-day & active live recording incident sessions)
func (a *App) renderTasksAttentionView(c *ui.Context) {
	conflicts := a.CacheConflicts
	retryable := a.retryableDownloadTasks()
	recentIncidents := a.recentLiveIncidentSessions()
	quarantineNotices := a.QuarantineNotices

	dlN := a.attentionDownloadTaskCount()
	confN := len(conflicts)
	incN := len(recentIncidents)
	qN := len(quarantineNotices)
	hasAny := dlN > 0 || confN > 0 || incN > 0 || qN > 0
	activeTab := a.effectiveTasksAttentionTabWithCounts(dlN, confN, incN)

	scrollState := &a.attentionDownloadsScroll
	switch activeTab {
	case TasksAttentionTabConflicts:
		scrollState = &a.attentionConflictsScroll
	case TasksAttentionTabIncidents:
		scrollState = &a.attentionIncidentsScroll
	}

	ui.Column(c).Grow(1).FillWidth().ClipX().Children(func() {
		ui.Row(c).
			Label("待处理子标签栏").
			FillWidth().
			Padding(10, 16, 8, 16).
			BorderWidth(0, 0, 1, 0).
			BorderColor(ColorBorder).
			Background(ColorBgMain).
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(8).
			Wrap().
			Shrink(0).
			ClipX().
			Children(func() {
				renderSegmentedPills(c, activeTab, []segmentedChoice{
					{Key: TasksAttentionTabDownloads, Text: fmt.Sprintf("失败下载（%d）", dlN), Label: "待处理子标签：失败下载"},
					{Key: TasksAttentionTabConflicts, Text: fmt.Sprintf("内容冲突（%d）", confN), Label: "待处理子标签：内容冲突"},
					{Key: TasksAttentionTabIncidents, Text: fmt.Sprintf("录制异常（%d）", incN), Label: "待处理子标签：录制异常"},
				}, func(next string) {
					a.selectTasksAttentionTab(next)
				})
				if activeTab == TasksAttentionTabDownloads {
					a.renderTaskSourceFilter(c)
				}
			})

		ui.Scroll(c).Label("待处理列表").TrackScroll(scrollState).Grow(1).FillWidth().ClipX().Children(func() {
			ui.Column(c).FillWidth().Padding(16).Gap(16).ClipX().Children(func() {
				if a.ConflictActionError != "" {
					renderErrorBanner(c, "冲突操作错误", a.ConflictActionError, func() {
						if OutlinePillButton(c, "关闭", "关闭冲突错误提示").Clicked() {
							a.ConflictActionError = ""
						}
					})
				}
				if a.TaskActionError != "" {
					renderErrorBanner(c, "", a.TaskActionError, nil)
				}
				if a.QuarantineActionError != "" {
					renderErrorBanner(c, "隔离文件操作错误", a.QuarantineActionError, func() {
						if OutlinePillButton(c, "关闭", "关闭隔离提醒错误提示").Clicked() {
							a.QuarantineActionError = ""
						}
					})
				}

				if activeTab == TasksAttentionTabDownloads && a.renderWatchLaterTaskStatus(c, dlN == 0 && qN == 0) {
					return
				}
				if !hasAny {
					ui.Column(c).Label("待处理空状态").FillWidth().Padding(48, 16).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Text(c, "目前没有需要处理的事项").FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
						ui.Text(c, "失败或未完成的下载任务、内容冲突，以及最近 7 天的录制异常会按分类汇总在这里。").
							FontSize(13).
							LineHeight(LineHeightCompact).
							TextColor(ColorTextMuted).
							MaxLines(2)
					})
					return
				}

				if qN > 0 {
					a.renderAttentionQuarantineNoticesGroup(c, quarantineNotices)
					if dlN == 0 && confN == 0 && incN == 0 {
						return
					}
				}

				switch activeTab {
				case TasksAttentionTabConflicts:
					if confN > 0 {
						a.renderAttentionConflictsGroup(c, conflicts)
					} else {
						a.renderAttentionTabEmptyState(c, TasksAttentionTabConflicts, dlN, confN, incN)
					}
				case TasksAttentionTabIncidents:
					if incN > 0 {
						a.renderAttentionLiveIncidentsGroup(c, recentIncidents)
					} else {
						a.renderAttentionTabEmptyState(c, TasksAttentionTabIncidents, dlN, confN, incN)
					}
				default:
					if dlN > 0 {
						a.renderAttentionFailedTasksGroup(c, retryable, dlN)
					} else {
						a.renderAttentionTabEmptyState(c, TasksAttentionTabDownloads, dlN, confN, incN)
					}
				}
			})
		})
	})
}

func (a *App) renderAttentionTabEmptyState(c *ui.Context, tab string, dlN, confN, incN int) {
	title := "当前没有失败或未完成的下载任务"
	switch tab {
	case TasksAttentionTabConflicts:
		title = "当前没有待处理的内容冲突"
	case TasksAttentionTabIncidents:
		title = "近 7 天没有录制异常"
	}

	var others []string
	if tab != TasksAttentionTabDownloads && dlN > 0 {
		others = append(others, fmt.Sprintf("%d 个失败或未完成的下载任务", dlN))
	}
	if tab != TasksAttentionTabConflicts && confN > 0 {
		others = append(others, fmt.Sprintf("%d 项内容冲突", confN))
	}
	if tab != TasksAttentionTabIncidents && incN > 0 {
		others = append(others, fmt.Sprintf("%d 场近期录制异常", incN))
	}
	subtitle := "其他待处理分类仍有事项等待处理。"
	if len(others) > 0 {
		subtitle = "另有 " + strings.Join(others, "、") + " 等待处理"
	}

	ui.Column(c).Label("待处理分类空状态").FillWidth().Padding(44, 16).AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
		ui.Text(c, title).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
		ui.Text(c, subtitle).FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(2)
		if len(others) > 0 {
			ui.Row(c).FillWidth().Justify(ui.Center).AlignItems(ui.Center).Gap(8).Wrap().ClipX().Children(func() {
				if tab != TasksAttentionTabDownloads && dlN > 0 {
					if OutlinePillButton(c, fmt.Sprintf("查看失败下载（%d）", dlN), "待处理空态跳转：失败下载").Clicked() {
						a.selectTasksAttentionTab(TasksAttentionTabDownloads)
					}
				}
				if tab != TasksAttentionTabConflicts && confN > 0 {
					if OutlinePillButton(c, fmt.Sprintf("查看内容冲突（%d）", confN), "待处理空态跳转：内容冲突").Clicked() {
						a.selectTasksAttentionTab(TasksAttentionTabConflicts)
					}
				}
				if tab != TasksAttentionTabIncidents && incN > 0 {
					if OutlinePillButton(c, fmt.Sprintf("查看录制异常（%d）", incN), "待处理空态跳转：录制异常").Clicked() {
						a.selectTasksAttentionTab(TasksAttentionTabIncidents)
					}
				}
			})
		}
	})
}

func (a *App) renderAttentionFailedTasksGroup(c *ui.Context, retryable []download.Task, total int) {
	batchRetryCount := 0
	degradedLocalCount := 0
	for _, t := range retryable {
		if download.IsBatchRetryableTask(t) {
			batchRetryCount++
		}
		if download.IsDegradedTask(t) {
			if localMeta, hasLocal := a.lookupTaskLocalItemMeta(t); hasLocal && service.CanKeepLocalItemMeta(localMeta, t.Kind) {
				degradedLocalCount++
			}
		}
	}

	ui.Column(c).Label("待处理分节：失败下载").FillWidth().Gap(10).ClipX().Children(func() {
		ui.Row(c).
			FillWidth().
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(8).
			Wrap().
			ClipX().
			Children(func() {
				ui.Text(c, fmt.Sprintf("失败 / 未完成的下载任务（%d）", total)).
					FontSize(15).
					FontWeight(600).
					TextColor(ColorTextMain).
					SingleLine()
				ui.Row(c).AlignItems(ui.Center).Gap(8).Wrap().ClipX().Children(func() {
					if a.taskFocusKey == "" && (a.taskSource == "" || a.taskSource == "稍后再看") && slices.ContainsFunc(a.WatchLater.TasksSnapshot.Failed, service.WatchLaterTaskEntry.BatchRetryable) {
						if OutlinePillButton(c, "重试全部稍后再看", "全部重试失败的稍后再看").Disabled(a.isPending("wl-retry-all-failed")).Clicked() {
							a.retryAllFailedWatchLater()
						}
					}
					if a.taskSource != "" {
						return
					}
					if degradedLocalCount > 0 {
						if OutlinePillButton(c, fmt.Sprintf("全部保留本地（%d）", degradedLocalCount), "待处理：全部保留本地").Clicked() {
							a.keepLocalAllDegradedTasksAction()
						}
					}
					batchDisabled := batchRetryCount == 0
					if AccentPillButton(c, fmt.Sprintf("批量重试（%d）", batchRetryCount), "待处理：批量重试").Disabled(batchDisabled).Clicked() && !batchDisabled {
						a.retryAllTasksAction()
					}
				})
			})

		ui.Column(c).Label("待处理失败任务列表").FillWidth().Gap(10).ClipX().Children(func() {
			shown := 0
			render := func(card taskCard) {
				if !a.matchesTaskSource(card) {
					return
				}
				shown++
				ui.Box(c).Label("待处理下载卡片：" + card.task.TaskID).FillWidth().ClipX().Children(func() {
					a.renderTaskCard(c, card, -1, 0)
				})
			}
			for e := range a.laterTasks(true) {
				render(watchLaterCard(e))
			}
			for _, q := range a.CacheQueue {
				if isUnfinishedCacheQueueStatus(q.Status) {
					for _, issue := range q.BackfillIssues {
						render(backfillCard(&q, issue))
					}
				}
			}
			for _, task := range retryable {
				render(taskCard{task: task})
			}
			if shown == 0 {
				ui.Text(c, "当前筛选下没有失败下载").TextColor(ColorTextMuted)
			}
		})
	})
}

func (a *App) renderAttentionLiveIncidentsGroup(c *ui.Context, sessions []liveIncidentSession) {
	ui.Column(c).Label("待处理分节：录制异常").FillWidth().Gap(10).ClipX().Children(func() {
		ui.Row(c).
			FillWidth().
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(8).
			ClipX().
			Children(func() {
				ui.Text(c, fmt.Sprintf("近期录制异常（%d）", len(sessions))).
					FontSize(15).
					FontWeight(600).
					TextColor(ColorTextMain).
					SingleLine()
				ui.Text(c, "最近 7 天").
					FontSize(12).
					TextColor(ColorTextMuted).
					SingleLine()
			})

		ui.Column(c).Label("待处理录制异常列表").FillWidth().Gap(10).ClipX().Children(func() {
			for _, item := range sessions {
				a.renderLiveIncidentSessionCard(c, item)
			}
		})
	})
}

func (a *App) refreshQuarantineNotices() {
	if a.backend == nil {
		a.QuarantineNotices = nil
		a.QuarantineNoticePendingCount = 0
		return
	}
	if list, err := a.backend.ListQuarantineNotices(); err == nil {
		a.QuarantineNotices = list
	}
	a.QuarantineNoticePendingCount = a.backend.PendingQuarantineNoticeCount()
}

func (a *App) effectiveQuarantineNoticeCount() int {
	if len(a.QuarantineNotices) > 0 {
		return len(a.QuarantineNotices)
	}
	return a.QuarantineNoticePendingCount
}

func (a *App) dismissQuarantineNoticeAction(id string) {
	if a.backend == nil || strings.TrimSpace(id) == "" {
		return
	}
	if err := a.backend.DismissQuarantineNotice(id); err != nil {
		a.backend.LogUserError(err)
		a.QuarantineActionError = "无法关闭隔离提醒：" + userErrorText(err)
		return
	}
	a.QuarantineActionError = ""
	a.refreshQuarantineNotices()
}

func (a *App) openQuarantineLocalItem(itemKey string) {
	a.openLocalItemWithErrorTarget(itemKey, func(msg string) {
		a.QuarantineActionError = msg
	})
}

func (a *App) revealQuarantineNoticeDirAction(id string) {
	if a.backend == nil || strings.TrimSpace(id) == "" {
		return
	}
	if err := a.backend.RevealQuarantineNoticeDir(id); err != nil {
		a.backend.LogUserError(err)
		a.QuarantineActionError = "无法打开隔离目录：" + userErrorText(err)
		return
	}
	a.QuarantineActionError = ""
}

func formatQuarantineFilesPreview(files []string) string {
	if len(files) == 0 {
		return ""
	}
	if len(files) <= 3 {
		return strings.Join(files, "、")
	}
	return fmt.Sprintf("%s 等 %d 个文件", strings.Join(files[:3], "、"), len(files))
}

func (a *App) renderAttentionQuarantineNoticesGroup(c *ui.Context, notices []service.QuarantineNoticeDTO) {
	ui.Column(c).Label("待处理分节：已隔离文件提醒").FillWidth().Gap(10).ClipX().Children(func() {
		ui.Row(c).
			FillWidth().
			AlignItems(ui.Center).
			Justify(ui.SpaceBetween).
			Gap(8).
			Wrap().
			ClipX().
			Children(func() {
				ui.Text(c, fmt.Sprintf("已隔离文件提醒（%d）", len(notices))).
					FontSize(15).
					FontWeight(600).
					TextColor(ColorTextMain).
					SingleLine()
				ui.Text(c, "仅移入条目内隔离目录，未删除任何文件；点「知道了」只关闭提醒").
					FontSize(12).
					TextColor(ColorTextMuted).
					SingleLine().
					Shrink(1)
			})

		ui.Column(c).Label("待处理隔离文件列表").FillWidth().Gap(10).ClipX().Children(func() {
			for _, item := range notices {
				notice := item
				siteID := normalizeSiteIDUI(notice.Site)
				title := firstNonEmptyStrUI(notice.Title, notice.ItemKey)
				reason := firstNonEmptyStrUI(notice.Reason, "中断替换残留未匹配文件已移入条目隔离目录（未删除）")
				filePreview := formatQuarantineFilesPreview(notice.Files)

				ui.Column(c).
					Label("隔离文件卡片："+notice.ID).
					FillWidth().
					Padding(14).
					Radius(16).
					Background(ColorBgMain).
					Border(1, ColorBorder).
					Gap(8).
					ClipX().
					Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
							ui.Box(c).
								Label("隔离标签："+notice.ID).
								Padding(2, 7).
								Radius(6).
								Background(ColorWarnBg).
								Border(1, ui.RGBA(243, 161, 21, 0.35)).
								Shrink(0).
								Children(func() {
									ui.Text(c, "已隔离").FontSize(11).FontWeight(600).TextColor(ColorTextMain).SingleLine()
								})
							ui.Text(c, title).
								FontSize(14).
								FontWeight(600).
								TextColor(ColorTextMain).
								SingleLine().
								Shrink(1)
							renderSiteSmallBadgeWithDot(c, siteID, "隔离站点："+notice.ID)
						})

						ui.Column(c).
							Label("隔离明细："+notice.ID).
							FillWidth().
							Padding(8, 10).
							Radius(10).
							Background(ColorBgSecondary).
							Gap(4).
							ClipX().
							Children(func() {
								ui.Text(c, reason).
									FontSize(12).
									LineHeight(LineHeightCompact).
									TextColor(ColorTextMain).
									MaxLines(2)
								detailLine := fmt.Sprintf("隔离目录：%s", notice.QuarantineDir)
								if filePreview != "" {
									detailLine += " · " + filePreview
								}
								if ts := formatRFC3339Clock(notice.DetectedAt, false); ts != "" {
									detailLine += " · " + ts
								}
								ui.Text(c, detailLine).
									FontSize(12).
									LineHeight(LineHeightCompact).
									TextColor(ColorTextMuted).
									MaxLines(2)
							})

						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Wrap().ClipX().Children(func() {
							if strings.TrimSpace(notice.ItemKey) != "" {
								if OutlinePillButton(c, "查看本地", "隔离提醒查看本地："+notice.ID).Clicked() {
									a.openQuarantineLocalItem(notice.ItemKey)
								}
							}
							if OutlinePillButton(c, "在资源管理器中显示", "隔离提醒显示目录："+notice.ID).Clicked() {
								a.revealQuarantineNoticeDirAction(notice.ID)
							}
							if OutlinePillButton(c, "知道了", "关闭隔离提醒："+notice.ID).Clicked() {
								a.dismissQuarantineNoticeAction(notice.ID)
							}
						})
					})
			}
		})
	})
}
