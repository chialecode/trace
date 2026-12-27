package ui

import (
	"fmt"
	"math"
	"strings"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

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

func (a *App) renderWatchLaterTaskActions(c *ui.Context, entry service.WatchLaterTaskEntry) {
	id := entry.TaskID
	key := firstNonEmptyStrUI(id, entry.ItemKey)
	busy := a.isPending("wl-disposition:"+entry.ItemKey) || a.isPending("wl-task-ctl:"+id) || a.isPending("wl-retry:"+entry.ItemKey)
	ui.Row(c).FillWidth().Gap(6).AlignItems(ui.Center).Wrap().ClipX().Children(func() {
		switch entry.Status {
		case "failed", "partial":
			if AccentPillButton(c, "重试", "重试稍后再看任务："+key).Disabled(busy).Clicked() {
				a.retryWatchLaterTaskEntry(entry)
			}
			if entry.Status == "partial" && entry.ItemKey != "" {
				label := "保留已下载"
				if entry.Page > 0 {
					label = "保留整条已下载内容"
				}
				if OutlinePillButton(c, label, "保留稍后再看已下载："+key).Disabled(busy || a.isPending("wl-keep:"+entry.ItemKey)).Clicked() {
					a.keepWatchLaterDownload(entry.ItemKey)
				}
			}
		case "paused":
			if AccentPillButton(c, "继续", "继续稍后再看任务："+id).Disabled(busy).Clicked() {
				a.resumeWatchLaterTask(id)
			}
		default:
			if id == "" {
				if AccentOutlinePillButton(c, "立即缓存", "立即缓存稍后再看条目："+entry.ItemKey).Disabled(busy).Clicked() {
					a.retryWatchLaterCache([]string{entry.ItemKey})
				}
			} else if OutlinePillButton(c, "暂停", "暂停稍后再看任务："+id).Disabled(busy).Clicked() {
				a.pauseWatchLaterTask(id)
			}
		}
		if id != "" {
			if entry.Status != "failed" && entry.Status != "partial" && DangerOutlinePillButton(c, "取消", "取消稍后再看任务："+id).Disabled(busy).Clicked() {
				a.cancelWatchLaterTask(id)
			}
			label := "展开详情"
			if a.WatchLater.ExpandedTaskID == id {
				label = "收起详情"
			}
			if OutlinePillButton(c, label, "展开稍后再看任务详情："+id).Clicked() {
				a.toggleWatchLaterTaskDetail(id)
			}
		}
		if id == "" || entry.Status == "failed" || entry.Status == "partial" {
			if entry.URL != "" && OutlinePillButton(c, "打开原链接", "打开稍后再看原链接："+entry.ItemKey).Clicked() {
				a.openExternalURL(entry.URL)
			}
			if entry.ItemKey != "" && (entry.Status == "failed" || entry.Status == "partial") {
				if OutlinePillButton(c, "移除任务", "移除稍后再看任务："+key).Tooltip("保留条目和已有文件，下次同步识别到收藏后重新缓存").Disabled(busy).Clicked() {
					a.setWatchLaterTaskAction(entry.ItemKey, service.WatchLaterRetryOnSync)
				}
				if OutlinePillButton(c, "忽略", "忽略稍后再看任务："+key).Tooltip("保留在待整理，标记为需要去原站清理").Disabled(busy).Clicked() {
					a.setWatchLaterTaskAction(entry.ItemKey, service.WatchLaterIgnored)
				}
			}
		}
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
