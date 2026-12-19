package ui

import (
	"fmt"
	"math"
	"strings"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

type watchLaterProgressRowKind int

const (
	wlProgressRowSectionActive watchLaterProgressRowKind = iota + 1
	wlProgressRowActiveCard
	wlProgressRowSectionFailed
	wlProgressRowFailedCard
)

type watchLaterProgressRow struct {
	kind  watchLaterProgressRowKind
	count int
	entry service.WatchLaterTaskEntry
}

func (a *App) filterWatchLaterTaskEntries(entries []service.WatchLaterTaskEntry) []service.WatchLaterTaskEntry {
	siteParam := watchLaterSiteParam(a.WatchLater.SiteFilter)
	if a.WatchLater.AuthorFilter != "" {
		siteParam = a.WatchLater.AuthorFilterSite
	}
	if siteParam == "" || len(entries) == 0 {
		return entries
	}
	out := make([]service.WatchLaterTaskEntry, 0, len(entries))
	for _, e := range entries {
		if strings.EqualFold(strings.TrimSpace(e.Site), siteParam) && (a.WatchLater.AuthorFilter == "" || e.AuthorUID == a.WatchLater.AuthorFilter) {
			out = append(out, e)
		}
	}
	return out
}

func buildWatchLaterProgressRows(active, failed []service.WatchLaterTaskEntry) []watchLaterProgressRow {
	rows := make([]watchLaterProgressRow, 0, len(active)+len(failed)+2)
	if len(active) > 0 {
		rows = append(rows, watchLaterProgressRow{
			kind:  wlProgressRowSectionActive,
			count: len(active),
		})
		for _, e := range active {
			rows = append(rows, watchLaterProgressRow{
				kind:  wlProgressRowActiveCard,
				entry: e,
			})
		}
	}
	if len(failed) > 0 {
		rows = append(rows, watchLaterProgressRow{
			kind:  wlProgressRowSectionFailed,
			count: len(failed),
		})
		for _, e := range failed {
			rows = append(rows, watchLaterProgressRow{
				kind:  wlProgressRowFailedCard,
				entry: e,
			})
		}
	}
	return rows
}

func watchLaterTaskRowKey(prefix string, e service.WatchLaterTaskEntry) string {
	id := strings.TrimSpace(e.TaskID)
	if id == "" {
		id = strings.TrimSpace(e.ItemKey)
	}
	return prefix + ":" + id
}

func watchLaterActiveStatusPill(e service.WatchLaterTaskEntry) (label string, bg, border, fg ui.Color) {
	switch e.Status {
	case "running":
		if strings.Contains(e.PhaseHint, "合并") || strings.Contains(e.PhaseHint, "校验") {
			return "合并校验中", ColorInfoBlueBg, ColorAccent.Alpha(0.32), ColorInfoBlue
		}
		return "下载中", ColorInfoBlueBg, ColorAccent.Alpha(0.32), ColorInfoBlue
	case "paused":
		return "已暂停", ColorWarnBg, ColorWarnBorder, ColorWarnText
	default:
		return "排队中", ColorBgSecondary, ColorBorderStrong, ColorTextMuted
	}
}

func formatWatchLaterTaskMetrics(e service.WatchLaterTaskEntry) string {
	pct := int(math.Round(max(0.0, min(1.0, e.Progress)) * 100))
	var parts []string
	switch e.Status {
	case "running":
		parts = append(parts, fmt.Sprintf("%d%%", pct))
		if e.TotalBytes > 0 {
			parts = append(parts, fmt.Sprintf("%s / %s", FormatBytes(e.Bytes), FormatBytes(e.TotalBytes)))
		} else if e.Bytes > 0 {
			parts = append(parts, FormatBytes(e.Bytes))
		}
		if e.SpeedBps > 0 {
			parts = append(parts, FormatBytes(e.SpeedBps)+"/s")
		}
		if hint := strings.TrimSpace(e.PhaseHint); hint != "" {
			parts = append(parts, hint)
		}
	case "paused":
		if e.TotalBytes > 0 || e.Progress > 0 {
			parts = append(parts, fmt.Sprintf("%d%%", pct))
		}
		if e.TotalBytes > 0 {
			parts = append(parts, fmt.Sprintf("%s / %s", FormatBytes(e.Bytes), FormatBytes(e.TotalBytes)))
		} else if e.Bytes > 0 {
			parts = append(parts, FormatBytes(e.Bytes))
		}
		if len(parts) == 0 {
			parts = append(parts, "任务已暂停")
		}
	default:
		if e.TotalBytes > 0 && e.Bytes > 0 {
			parts = append(parts, fmt.Sprintf("%d%%", pct))
			parts = append(parts, fmt.Sprintf("%s / %s", FormatBytes(e.Bytes), FormatBytes(e.TotalBytes)))
			parts = append(parts, "等待继续")
		} else if e.TaskID == "" {
			parts = append(parts, "等待后台入队缓存")
		} else {
			parts = append(parts, "排队等待下载")
		}
	}
	return strings.Join(parts, " · ")
}

func (a *App) renderWatchLaterTaskThumb(c *ui.Context, entry service.WatchLaterTaskEntry, w, h float32) {
	var bmp *ui.Bitmap
	if strings.TrimSpace(entry.CoverPath) != "" {
		bmp = a.lookupWatchLaterBitmapEdge(entry.ItemKey, entry.CoverPath, avatarThumbEdge)
	}
	if bmp == nil && strings.TrimSpace(entry.AuthorUID) != "" {
		bmp = a.lookupAccountAvatarBitmap(normalizeSiteIDUI(entry.Site), strings.TrimSpace(entry.AuthorUID))
	}
	displayTitle := firstNonEmptyStrUI(entry.Title, entry.RawID, entry.ItemKey)
	a.renderMediaThumbWithBitmap(c, bmp, entry.ItemKey, "", displayTitle, "", "", false, w, h)
}

func (a *App) renderWatchLaterProgressView(c *ui.Context, width float32) {
	snap := a.WatchLater.TasksSnapshot
	siteParam := watchLaterSiteParam(a.WatchLater.SiteFilter)
	active := a.filterWatchLaterTaskEntries(snap.Active)
	failed := a.filterWatchLaterTaskEntries(snap.Failed)

	downloadingN, queuedN, pausedN := 0, 0, 0
	for _, e := range active {
		switch e.Status {
		case "running":
			downloadingN++
		case "paused":
			pausedN++
		default:
			queuedN++
		}
	}
	failedN := len(failed)

	ui.Column(c).Label("稍后再看缓存进度视图").Grow(1).FillWidth().ClipX().Children(func() {
		// Top summary & action bar (no irrelevant time/author/duration/media/sort controls).
		ui.Column(c).
			Label("稍后再看缓存进度汇总栏").
			FillWidth().
			Padding(10, 16).
			Gap(8).
			BorderWidth(0, 0, 1, 0).
			BorderColor(ColorBorder).
			Background(ColorBgMain).
			Shrink(0).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Wrap().Grow(1).Shrink(1).ClipX().Children(func() {
						ui.Text(c, "缓存中 / 失败").FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
						summary := fmt.Sprintf("下载中 %d · 排队中 %d · 失败/部分完成 %d", downloadingN, queuedN, failedN)
						if pausedN > 0 {
							summary = fmt.Sprintf("下载中 %d · 排队中 %d · 已暂停 %d · 失败/部分完成 %d", downloadingN, queuedN, pausedN, failedN)
						}
						ui.Text(c, summary).FontSize(12).FontWeight(500).TextColor(ColorTextMuted).SingleLine().Shrink(1)
						if a.WatchLater.AuthorFilter != "" {
							a.renderWatchLaterSourceChip(c)
						} else if siteParam != "" {
							renderWatchLaterPillBadge(c, "站点："+siteDisplayNameUI(siteParam), ColorBgSecondary, ColorBorder, ColorTextMuted)
						}
					})

					ui.Row(c).AlignItems(ui.Center).Gap(6).Wrap().Shrink(0).Children(func() {
						if pausedN > 0 && a.WatchLater.AuthorFilter == "" {
							resuming := a.isPending("wl-resume-all-paused")
							btnTxt := fmt.Sprintf("全部继续 (%d)", pausedN)
							if resuming {
								btnTxt = "继续中…"
							}
							if AccentPillButton(c, btnTxt, "全部继续已暂停的稍后再看").Padding(5, 12).Disabled(resuming).Clicked() && !resuming {
								a.resumeAllPausedWatchLater()
							}
						}
						if failedN > 0 && a.WatchLater.AuthorFilter == "" {
							retrying := a.isPending("wl-retry-all-failed")
							btnTxt := fmt.Sprintf("全部重试失败 (%d)", failedN)
							if retrying {
								btnTxt = "重试中…"
							}
							if AccentPillButton(c, btnTxt, "全部重试失败的稍后再看").Padding(5, 12).Disabled(retrying).Clicked() && !retrying {
								a.retryAllFailedWatchLater()
							}
						}
						forcePending := a.isPending("wl-force-continue")
						if snap.ForceContinue {
							if OutlinePillButton(c, "恢复自动让步", "恢复稍后再看自动让步").Padding(5, 12).Disabled(forcePending).Clicked() && !forcePending {
								a.setWatchLaterForceContinue(false)
							}
						} else if len(active) > 0 && a.WatchLater.AuthorFilter == "" {
							if OutlinePillButton(c, "全部继续缓存", "全部继续缓存稍后再看（包括正在直播的站点）").Padding(5, 12).Disabled(forcePending).Clicked() && !forcePending {
								a.WatchLater.ForceContinueConfirmOpen = true
							}
						}
						if OutlinePillButton(c, "刷新", "刷新稍后再看缓存进度").Padding(5, 12).Clicked() {
							a.refreshWatchLaterProgressNow()
						}
					})
				})

				if hint := strings.TrimSpace(snap.SchedulerHint); hint != "" {
					ui.Row(c).
						Label("稍后再看调度让步提示").
						FillWidth().
						Padding(8, 12).
						Radius(10).
						Background(ColorWarnBg).
						Border(1, ColorWarnBorder).
						AlignItems(ui.Center).
						Gap(8).
						ClipX().
						Children(func() {
							DrawIcon(c, "alert-circle", 15, ColorWarnText, 1.8)
							ui.Text(c, hint).
								FontSize(12).
								LineHeight(LineHeightCompact).
								TextColor(ColorWarnText).
								MaxLines(3).
								Grow(1).
								Shrink(1)
						})
				}

				if a.WatchLater.TasksLoadError != "" {
					renderErrorBanner(c, "稍后再看缓存进度加载错误", a.WatchLater.TasksLoadError, func() {
						if OutlinePillButton(c, "重试", "重试加载稍后再看缓存进度").Clicked() {
							a.refreshWatchLaterProgressNow()
						}
					})
				}
			})

		// Empty state.
		if len(active) == 0 && len(failed) == 0 {
			ui.Column(c).Label("稍后再看缓存进度空状态").Grow(1).FillWidth().Center().Padding(36, 20).Gap(10).ClipX().Children(func() {
				if a.WatchLater.TasksLoading {
					ui.Spinner(c).Size(20, 20)
					ui.Text(c, "正在加载稍后再看缓存进度…").FontSize(13).TextColor(ColorTextMuted).SingleLine()
					return
				}
				DrawIcon(c, "download", 34, ColorTextFaint, 1.5)
				emptyTitle := "当前没有正在缓存或失败的稍后再看条目"
				if a.WatchLater.AuthorFilter != "" {
					emptyTitle = "该来源没有正在缓存或失败的稍后再看条目"
				} else if siteParam != "" {
					emptyTitle = fmt.Sprintf("当前站点（%s）没有正在缓存或失败的稍后再看条目", siteDisplayNameUI(siteParam))
				}
				ui.Text(c, emptyTitle).FontSize(15).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				ui.Text(c, "新同步或手动添加的稍后再看会在后台低优先级自动缓存，下载进度、速度与逐文件状态会实时展示在这里。").
					FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(3)
				if OutlinePillButton(c, "刷新", "空状态刷新稍后再看缓存进度").Clicked() {
					a.refreshWatchLaterProgressNow()
				}
			})
			return
		}

		rows := buildWatchLaterProgressRows(active, failed)
		listState := a.WatchLater.ensureProgressListState()
		listState.Key = func(i int) any {
			if i < 0 || i >= len(rows) {
				return i
			}
			r := rows[i]
			switch r.kind {
			case wlProgressRowSectionActive:
				return "wl-sec-active"
			case wlProgressRowSectionFailed:
				return "wl-sec-failed"
			case wlProgressRowActiveCard:
				return watchLaterTaskRowKey("wl-active", r.entry)
			default:
				return watchLaterTaskRowKey("wl-failed", r.entry)
			}
		}

		compact := width < 720
		ui.List(c, listState, len(rows), func(i int) {
			if i < 0 || i >= len(rows) {
				return
			}
			row := rows[i]
			switch row.kind {
			case wlProgressRowSectionActive:
				ui.Row(c).
					Label("稍后再看正在缓存分组标题").
					FillWidth().
					Padding(14, 16, 4, 16).
					AlignItems(ui.Center).
					Gap(6).
					ClipX().
					Children(func() {
						ui.Text(c, fmt.Sprintf("正在缓存 / 排队中（%d）", row.count)).
							FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					})
			case wlProgressRowSectionFailed:
				topPad := float32(14)
				if len(active) > 0 {
					topPad = 18
				}
				ui.Row(c).
					Label("稍后再看失败分组标题").
					FillWidth().
					Padding(topPad, 16, 4, 16).
					AlignItems(ui.Center).
					Gap(6).
					ClipX().
					Children(func() {
						ui.Text(c, fmt.Sprintf("失败 / 部分完成（%d）", row.count)).
							FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
					})
			case wlProgressRowActiveCard:
				a.renderWatchLaterActiveTaskCard(c, row.entry, compact)
			case wlProgressRowFailedCard:
				a.renderWatchLaterFailedTaskCard(c, row.entry, compact)
			}
		}).Label("稍后再看缓存进度列表").Grow(1).FillWidth()
	})
}

func formatWatchLaterTaskDisplayTitle(entry service.WatchLaterTaskEntry) string {
	displayTitle := firstNonEmptyStrUI(entry.Title, entry.RawID, entry.ItemKey)
	if entry.Page > 1 && strings.TrimSpace(entry.PartTitle) != "" {
		return fmt.Sprintf("%s · P%d %s", displayTitle, entry.Page, strings.TrimSpace(entry.PartTitle))
	}
	if entry.Page > 1 {
		return fmt.Sprintf("%s · P%d", displayTitle, entry.Page)
	}
	return displayTitle
}

func (a *App) renderWatchLaterActiveTaskCard(c *ui.Context, entry service.WatchLaterTaskEntry, compact bool) {
	isPaused := entry.Status == "paused"
	isRunning := entry.Status == "running"
	statusLabel, pillBg, pillBorder, pillFg := watchLaterActiveStatusPill(entry)
	displayTitle := formatWatchLaterTaskDisplayTitle(entry)
	authorName := firstNonEmptyStrUI(entry.AuthorName, entry.AuthorUniqueID, entry.AuthorUID, "未知作者")

	barCol := ColorInfoBlue
	if isPaused {
		barCol = ColorDotYellow
	} else if !isRunning {
		barCol = ColorTextFaint
	}

	thumbW, thumbH := float32(96), float32(58)
	if compact {
		thumbW, thumbH = 76, 46
	}

	taskID := strings.TrimSpace(entry.TaskID)
	ctlKey := "wl-task-ctl:" + taskID
	ctlBusy := taskID != "" && a.isPending(ctlKey)
	isExpanded := taskID != "" && a.WatchLater.ExpandedTaskID == taskID
	cardKey := firstNonEmptyStrUI(taskID, entry.ItemKey)

	ui.Box(c).FillWidth().Padding(6, 16).ClipX().Children(func() {
		ui.Column(c).
			Label("稍后再看活跃任务卡片："+cardKey).
			FillWidth().
			Padding(14).
			Radius(14).
			Background(ColorBgMain).
			Border(1, ColorBorder).
			Gap(8).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(12).ClipX().Children(func() {
					a.renderWatchLaterTaskThumb(c, entry, thumbW, thumbH)

					ui.Column(c).Grow(1).Shrink(1).Gap(6).ClipX().Children(func() {
						// Title + localized status pill.
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(6).Grow(1).Shrink(1).ClipX().Children(func() {
								DrawStatusDotFull(c, entry.Status, entry.Progress, isPaused, "任务状态："+statusLabel)
								ui.Text(c, displayTitle).
									FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine().Shrink(1)
							})
							renderWatchLaterPillBadge(c, statusLabel, pillBg, pillBorder, pillFg)
						})

						// Author + Site pill + optional Auto / QualityHint tags.
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
							ui.Text(c, authorName).FontSize(12).FontWeight(500).TextColor(ColorTextMain).SingleLine().Shrink(1)
							renderSiteSmallBadgeWithDot(c, entry.Site, "稍后再看任务站点："+cardKey)
							if entry.Source == "auto" {
								ui.Box(c).Shrink(0).Padding(1, 6).Radius(4).Background(ColorBgMain).Border(1, ColorBorder).Children(func() {
									ui.Text(c, "自动").FontSize(11).FontWeight(600).TextColor(ColorTextMuted).SingleLine()
								})
							}
							if entry.QualityHint != "" {
								ui.Text(c, "· "+entry.QualityHint).FontSize(11).FontWeight(500).TextColor(ColorInfoBlue).SingleLine().Shrink(1)
							}
						})

						// Progress bar.
						frac := float32(max(0.0, min(1.0, entry.Progress)))
						ui.Box(c).
							Label("稍后再看任务进度条：" + cardKey).
							FillWidth().
							Height(6).
							Radius(3).
							Background(ColorBorder).
							Clip().
							Draw(func(p *ui.Painter, r ui.Rect) {
								if frac > 0 {
									w := r.W * frac
									if isRunning && w < 4 {
										w = 4
									}
									p.Fill(ui.Rect{X: r.X, Y: r.Y, W: w, H: r.H}, barCol, 3)
								}
							})

						// Live metrics: percentage · bytes / total · speed · phase hint.
						metricsLine := formatWatchLaterTaskMetrics(entry)
						ui.Text(c, metricsLine).
							FontSize(12).
							FontWeight(500).
							TextColor(ColorTextMuted).
							MaxLines(2)

						// Pause reason banner (when paused with explicit non-user reason or message).
						if isPaused {
							pauseMsg := strings.TrimSpace(entry.ErrorMessage)
							if pauseMsg == "" && entry.PauseReason != "" && entry.PauseReason != "user" {
								pauseMsg = taskPauseReasonText(entry.PauseReason)
							}
							if pauseMsg != "" {
								ui.Row(c).FillWidth().Padding(6, 10).Radius(8).Background(ColorWarnBg).AlignItems(ui.Center).Gap(6).ClipX().Children(func() {
									DrawIcon(c, "alert-circle", 14, ColorWarnText, 1.8)
									ui.Text(c, "暂停原因："+pauseMsg).
										FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorWarnText).MaxLines(2).Grow(1).Shrink(1)
								})
							}
						}

						// Action buttons.
						ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().ClipX().Children(func() {
							if taskID != "" {
								if isRunning || entry.Status == "queued" {
									if OutlinePillButton(c, "暂停", "暂停稍后再看任务："+taskID).Padding(4, 12).Disabled(ctlBusy).Clicked() && !ctlBusy {
										a.pauseWatchLaterTask(taskID)
									}
								}
								if isPaused {
									if AccentPillButton(c, "继续", "继续稍后再看任务："+taskID).Padding(4, 12).Disabled(ctlBusy).Clicked() && !ctlBusy {
										a.resumeWatchLaterTask(taskID)
									}
								}
								if DangerOutlinePillButton(c, "取消", "取消稍后再看任务："+taskID).Padding(4, 12).Disabled(ctlBusy).Clicked() && !ctlBusy {
									a.cancelWatchLaterTask(taskID)
								}
								expandLabel := "展开详情"
								if isExpanded {
									expandLabel = "收起详情"
								}
								if OutlinePillButton(c, expandLabel, "展开稍后再看任务详情："+taskID).Padding(4, 12).Clicked() {
									a.toggleWatchLaterTaskDetail(taskID)
								}
							} else {
								if AccentOutlinePillButton(c, "立即缓存", "立即缓存稍后再看条目："+entry.ItemKey).Padding(4, 12).Clicked() {
									a.retryWatchLaterCache([]string{entry.ItemKey})
								}
								if entry.URL != "" {
									if OutlinePillButton(c, "打开原链接", "打开稍后再看原链接："+entry.ItemKey).Padding(4, 12).Clicked() {
										a.openExternalURL(entry.URL)
									}
								}
								if DangerOutlinePillButton(c, "移出", "移出稍后再看条目："+entry.ItemKey).Padding(4, 12).Clicked() {
									a.requestDeleteWatchLaterTaskEntry(entry)
								}
							}
						})
					})
				})

				if isExpanded {
					a.renderWatchLaterTaskDetailPanel(c, entry)
				}
			})
	})
}

func (a *App) renderWatchLaterFailedTaskCard(c *ui.Context, entry service.WatchLaterTaskEntry, compact bool) {
	isPartial := entry.Status == "partial"
	displayTitle := formatWatchLaterTaskDisplayTitle(entry)
	authorName := firstNonEmptyStrUI(entry.AuthorName, entry.AuthorUniqueID, entry.AuthorUID, "未知作者")

	statusLabel := "失败"
	pillBg, pillBorder, pillFg := ColorErrorBg, ColorErrorBorder, ColorError
	cardBorder := ColorErrorBorder
	calloutBg, calloutFg := ColorErrorBg, ColorError
	if isPartial {
		statusLabel = "部分完成"
		pillBg, pillBorder, pillFg = ColorWarnBg, ColorWarnBorder, ColorWarnText
		cardBorder = ColorWarnBorder
		calloutBg, calloutFg = ColorWarnBg, ColorWarnText
	}
	if entry.RescuedOffline {
		cardBorder = ColorWarnBorder
	}

	thumbW, thumbH := float32(96), float32(58)
	if compact {
		thumbW, thumbH = 76, 46
	}

	taskID := strings.TrimSpace(entry.TaskID)
	cardKey := firstNonEmptyStrUI(taskID, entry.ItemKey)
	ctlBusy := (taskID != "" && a.isPending("wl-task-ctl:"+taskID)) || a.isPending("wl-retry:"+entry.ItemKey)
	isExpanded := taskID != "" && a.WatchLater.ExpandedTaskID == taskID

	reasonText := strings.TrimSpace(entry.ErrorMessage)
	if reasonText == "" {
		if isPartial {
			reasonText = "部分媒体文件未完成缓存，可点击重试补全缺失附件"
		} else {
			reasonText = "缓存失败，请检查登录状态或网络后点击重试"
		}
	}

	ui.Box(c).FillWidth().Padding(6, 16).ClipX().Children(func() {
		ui.Column(c).
			Label("稍后再看失败任务卡片："+cardKey).
			FillWidth().
			Padding(14).
			Radius(14).
			Background(ColorBgMain).
			Border(1, cardBorder).
			Gap(8).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Start).Gap(12).ClipX().Children(func() {
					a.renderWatchLaterTaskThumb(c, entry, thumbW, thumbH)

					ui.Column(c).Grow(1).Shrink(1).Gap(6).ClipX().Children(func() {
						// Title + status pill + rescued orphan shield badge.
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
							ui.Row(c).AlignItems(ui.Center).Gap(6).Grow(1).Shrink(1).ClipX().Children(func() {
								DrawStatusDotFull(c, entry.Status, entry.Progress, false, "任务状态："+statusLabel)
								ui.Text(c, displayTitle).
									FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine().Shrink(1)
							})
							ui.Row(c).AlignItems(ui.Center).Gap(6).Shrink(0).Children(func() {
								if entry.RescuedOffline {
									ui.Row(c).
										Label("稍后再看孤本标记："+entry.ItemKey).
										Padding(2, 8).
										Radius(999).
										Background(ColorWarnBg).
										Border(1, ColorWarnBorder).
										AlignItems(ui.Center).
										Gap(4).
										Shrink(0).
										Children(func() {
											DrawIcon(c, "shield", 12, ColorWarnText, 1.9)
											ui.Text(c, "源站已失效 · 仅本地可用").FontSize(11).FontWeight(600).TextColor(ColorWarnText).SingleLine()
										})
								}
								renderWatchLaterPillBadge(c, statusLabel, pillBg, pillBorder, pillFg)
							})
						})

						// Author + Site pill + optional downloaded byte summary.
						ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(6).Wrap().ClipX().Children(func() {
							ui.Text(c, authorName).FontSize(12).FontWeight(500).TextColor(ColorTextMain).SingleLine().Shrink(1)
							renderSiteSmallBadgeWithDot(c, entry.Site, "稍后再看任务站点："+cardKey)
							if entry.TotalBytes > 0 {
								pct := int(math.Round(max(0.0, min(1.0, entry.Progress)) * 100))
								ui.Text(c, fmt.Sprintf("· %d%% (%s / %s)", pct, FormatBytes(entry.Bytes), FormatBytes(entry.TotalBytes))).
									FontSize(12).TextColor(ColorTextMuted).SingleLine()
							} else if entry.Bytes > 0 {
								ui.Text(c, "· 已下载 "+FormatBytes(entry.Bytes)).FontSize(12).TextColor(ColorTextMuted).SingleLine()
							}
						})

						// Warm amber / red failure reason callout.
						ui.Row(c).
							Label("稍后再看失败原因："+cardKey).
							FillWidth().
							Padding(6, 10).
							Radius(8).
							Background(calloutBg).
							AlignItems(ui.Center).
							Gap(6).
							ClipX().
							Children(func() {
								DrawIcon(c, "alert-circle", 14, calloutFg, 1.8)
								ui.Text(c, "原因："+reasonText).
									FontSize(12).
									LineHeight(LineHeightCompact).
									TextColor(calloutFg).
									MaxLines(3).
									Grow(1).
									Shrink(1)
							})

						// Action buttons: 重试 / 展开详情 / 打开原链接 / 移出 (preserving orphan protection!).
						ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().ClipX().Children(func() {
							if AccentPillButton(c, "重试", "重试稍后再看任务："+cardKey).Padding(4, 12).Disabled(ctlBusy).Clicked() && !ctlBusy {
								a.retryWatchLaterTaskEntry(entry)
							}
							if taskID != "" {
								expandLabel := "展开详情"
								if isExpanded {
									expandLabel = "收起详情"
								}
								if OutlinePillButton(c, expandLabel, "展开稍后再看任务详情："+taskID).Padding(4, 12).Clicked() {
									a.toggleWatchLaterTaskDetail(taskID)
								}
							}
							if strings.TrimSpace(entry.URL) != "" {
								if OutlinePillButton(c, "打开原链接", "打开稍后再看原链接："+entry.ItemKey).Padding(4, 12).Clicked() {
									a.openExternalURL(entry.URL)
								}
							}
							if strings.TrimSpace(entry.ItemKey) != "" {
								if DangerOutlinePillButton(c, "移出", "移出稍后再看条目："+entry.ItemKey).Padding(4, 12).Clicked() {
									a.requestDeleteWatchLaterTaskEntry(entry)
								}
							}
						})
					})
				})

				if isExpanded {
					a.renderWatchLaterTaskDetailPanel(c, entry)
				}
			})
	})
}

func (a *App) renderWatchLaterTaskDetailPanel(c *ui.Context, entry service.WatchLaterTaskEntry) {
	taskID := strings.TrimSpace(entry.TaskID)
	if taskID == "" {
		return
	}
	// Snapshot detail pointer before rendering child widgets (LESSONS.md L54).
	detailPtr := a.WatchLater.TaskDetail
	detailLoaded := detailPtr != nil && a.WatchLater.TaskDetailID == taskID
	var detail download.Task
	if detailLoaded {
		detail = *detailPtr
	}

	ui.Column(c).
		Label("稍后再看任务详情面板："+taskID).
		FillWidth().
		Padding(10, 12).
		Radius(10).
		Background(ColorBgPanel).
		Border(1, ColorBorder).
		Gap(6).
		ClipX().
		Children(func() {
			if a.WatchLater.TaskDetailLoading && !detailLoaded {
				ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
					ui.Spinner(c).Size(14, 14)
					ui.Text(c, "正在加载逐文件进度…").FontSize(12).TextColor(ColorTextMuted).SingleLine()
				})
				return
			}
			if a.WatchLater.TaskDetailError != "" && !detailLoaded {
				ui.Text(c, "加载任务详情失败："+a.WatchLater.TaskDetailError).
					FontSize(12).TextColor(ColorError).MaxLines(2)
				return
			}

			files := detail.Files
			ui.Text(c, fmt.Sprintf("逐文件进度清单（%d 个文件）", len(files))).
				FontSize(12).FontWeight(600).TextColor(ColorTextMain).SingleLine()

			if len(files) == 0 {
				emptyMsg := "正在准备文件清单…"
				if entry.Status == "failed" || entry.Status == "partial" {
					emptyMsg = "暂无逐文件明细"
				}
				ui.Text(c, emptyMsg).FontSize(12).TextColor(ColorTextMuted).SingleLine()
			} else {
				for idx, f := range files {
					fl := f
					a.renderWatchLaterTaskFileRow(c.Key(idx), fl)
				}
			}

			if len(detail.Attempts) > 0 {
				ui.Text(c, fmt.Sprintf("最近分段重试记录（已脱敏，共 %d 条）", len(detail.Attempts))).
					FontSize(12).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				limit := min(len(detail.Attempts), 5)
				for i := 0; i < limit; i++ {
					att := detail.Attempts[i]
					errKind := firstNonEmptyStrUI(downloadErrorKindLabel(att.ErrorKind), "异常")
					ui.Text(c, fmt.Sprintf("%s · 文件 %s · 节点 %s · 偏移 %s · %s (第 %d 次)",
						att.Time, att.File, att.Host, FormatBytes(att.Offset), errKind, att.Attempt)).
						FontSize(11).TextColor(ColorTextMuted).SingleLine()
				}
			}
		})
}

func (a *App) renderWatchLaterTaskFileRow(c *ui.Context, fl download.TaskFileProgress) {
	statusLabel := taskFileStatusLabel(fl.Status)
	statusCol := ColorTextMuted
	barCol := ColorInfoBlue
	switch fl.Status {
	case "completed", "done":
		statusCol = ColorSuccessText
		barCol = ColorDotGreen
	case "downloading", "running", "verifying":
		statusCol = ColorInfoBlue
		barCol = ColorInfoBlue
	case "failed", "error":
		statusCol = ColorError
		barCol = ColorDotRed
	}

	var summaryParts []string
	summaryParts = append(summaryParts, statusLabel)
	if fl.TotalBytes > 0 {
		pct := int(math.Round(max(0.0, min(1.0, float64(fl.DownloadedBytes)/float64(fl.TotalBytes))) * 100))
		summaryParts = append(summaryParts, fmt.Sprintf("%d%% (%s / %s)", pct, FormatBytes(fl.DownloadedBytes), FormatBytes(fl.TotalBytes)))
	} else if fl.DownloadedBytes > 0 {
		summaryParts = append(summaryParts, FormatBytes(fl.DownloadedBytes))
	}
	if (fl.Status == "downloading" || fl.Status == "verifying") && fl.SpeedBps > 0 {
		summaryParts = append(summaryParts, FormatBytes(fl.SpeedBps)+"/s")
	}

	ui.Column(c).FillWidth().Gap(3).ClipX().Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
			ui.Text(c, fmt.Sprintf("[%s] %s", taskFileRoleLabel(fl.Role), fl.Path)).
				FontSize(12).FontWeight(500).TextColor(ColorTextMain).SingleLine().Grow(1).Shrink(1)
			ui.Text(c, strings.Join(summaryParts, " · ")).
				FontSize(11).FontWeight(600).TextColor(statusCol).SingleLine().Shrink(0)
		})
		if fl.TotalBytes > 0 {
			frac := float32(max(0.0, min(1.0, float64(fl.DownloadedBytes)/float64(fl.TotalBytes))))
			if fl.Status == "completed" {
				frac = 1
			}
			ui.Box(c).FillWidth().Height(3).Radius(2).Background(ColorBorder).Clip().Draw(func(p *ui.Painter, r ui.Rect) {
				if frac > 0 {
					p.Fill(ui.Rect{X: r.X, Y: r.Y, W: r.W * frac, H: r.H}, barCol, 2)
				}
			})
		}
		if errTxt := strings.TrimSpace(fl.Error); errTxt != "" {
			ui.Text(c, "失败原因："+errTxt).
				FontSize(11).LineHeight(LineHeightCompact).TextColor(ColorError).MaxLines(2)
		}
	})
}
