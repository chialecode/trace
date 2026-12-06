package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/chialecode/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

func (a *App) isCacheMigrating() bool {
	return a.CacheMigration.Running || a.isPending("storage-migrate-start")
}

func (a *App) syncCacheMigrationStatus(notify bool) {
	if a.backend == nil {
		return
	}
	prev := a.CacheMigration
	st := a.backend.CacheRootMigrationStatus()
	a.CacheMigration = st
	if st.Running && strings.TrimSpace(st.TargetDir) != "" && strings.TrimSpace(a.CacheDirInput) == "" {
		a.CacheDirInput = st.TargetDir
	}
	if !st.Running && st.RunID > 0 && st.NoticePending && notify {
		a.backend.AckCacheRootMigrationNotice(st.RunID)
		a.CacheMigration.NoticePending = false
		switch st.Status {
		case service.CacheMigrationCompleted:
			s := a.backend.GetSettings()
			a.DraftSettings = s
			if strings.TrimSpace(s.CacheDir) != "" {
				a.CacheDirInput = s.CacheDir
			}
			a.cachedDiagAt = time.Time{}
			a.RefreshData()
			msg := strings.TrimSpace(st.LastSummary)
			if msg == "" {
				msg = fmt.Sprintf("已切换缓存目录，索引 %d 项", st.IndexedItems)
			}
			a.notifyInfo(msg)
		case service.CacheMigrationFailed:
			if st.SettingsCommitted {
				s := a.backend.GetSettings()
				a.DraftSettings = s
				if strings.TrimSpace(s.CacheDir) != "" {
					a.CacheDirInput = s.CacheDir
				}
				a.cachedDiagAt = time.Time{}
				a.RefreshData()
			}
			msg := strings.TrimSpace(st.LastError)
			if msg == "" {
				msg = "未知错误"
			}
			a.notifyError("缓存位置迁移失败："+msg, "")
		case service.CacheMigrationCanceled:
			msg := strings.TrimSpace(st.LastSummary)
			if msg == "" {
				msg = "已取消缓存位置迁移，原缓存文件已保留"
			}
			a.notifyInfo(msg)
		}
		return
	}
	if prev.Running && !st.Running && (st.Status == service.CacheMigrationCompleted || st.SettingsCommitted) {
		s := a.backend.GetSettings()
		a.DraftSettings = s
		if strings.TrimSpace(s.CacheDir) != "" {
			a.CacheDirInput = s.CacheDir
		}
		a.cachedDiagAt = time.Time{}
	}
}

func (a *App) startCacheRootMigration() {
	if a.backend == nil || a.isCacheMigrating() {
		return
	}
	targetDir := a.CacheDirInput
	moveFiles := a.MoveExistingFiles
	backend := a.backend
	requestGuarded(a, "storage-migrate-start", nil, func(context.Context) (service.CacheRootMigrationStatus, error) {
		return backend.StartCacheRootMigration(targetDir, moveFiles)
	}, func(st service.CacheRootMigrationStatus) {
		a.CacheMigration = st
		a.cachedDiagAt = time.Time{}
		if !st.Running {
			a.syncCacheMigrationStatus(true)
		}
	}, func(err error) {
		a.showError(err)
	})
}

func (a *App) cancelCacheRootMigration() {
	if a.backend == nil || !a.CacheMigration.Running || a.isPending("storage-migrate-cancel") {
		return
	}
	backend := a.backend
	requestGuarded(a, "storage-migrate-cancel", nil, func(context.Context) (service.CacheRootMigrationStatus, error) {
		return backend.CancelCacheRootMigration()
	}, func(st service.CacheRootMigrationStatus) {
		a.CacheMigration = st
		if !st.Running {
			a.syncCacheMigrationStatus(true)
		}
	}, func(err error) {
		a.showError(err)
	})
}

func formatCacheMigrationHeadline(st service.CacheRootMigrationStatus) string {
	switch strings.TrimSpace(st.Stage) {
	case "scanning":
		return "正在扫描待迁移的缓存文件…"
	case "copying":
		pct := min(100, max(0, int(cacheMigrationProgressFraction(st)*100+0.5)))
		if st.TotalItems > 0 && st.TotalBytes > 0 {
			return fmt.Sprintf("正在迁移缓存文件 · %d%%（%d / %d 项 · %d / %d 个文件 · %s / %s）",
				pct,
				st.DoneItems, st.TotalItems,
				st.CopiedFiles, st.TotalFiles,
				FormatBytes(st.CopiedBytes), FormatBytes(st.TotalBytes))
		}
		if st.TotalItems > 0 {
			return fmt.Sprintf("正在迁移缓存文件 · %d%%（%d / %d 项 · %d / %d 个文件）",
				pct,
				st.DoneItems, st.TotalItems, st.CopiedFiles, st.TotalFiles)
		}
		return "正在迁移缓存文件…"
	case "indexing":
		return "正在保存设置并更新媒体库索引…"
	case "cleaning":
		return "正在清理已迁移的原缓存文件…"
	default:
		return "正在迁移缓存位置…"
	}
}

func cacheMigrationProgressFraction(st service.CacheRootMigrationStatus) float32 {
	if st.TotalBytes > 0 {
		frac := float64(st.CopiedBytes) / float64(st.TotalBytes)
		return float32(max(0.0, min(1.0, frac)))
	}
	if st.TotalFiles > 0 {
		frac := float64(st.CopiedFiles) / float64(st.TotalFiles)
		return float32(max(0.0, min(1.0, frac)))
	}
	if st.TotalItems > 0 {
		frac := float64(st.DoneItems) / float64(st.TotalItems)
		return float32(max(0.0, min(1.0, frac)))
	}
	return 0
}

func (a *App) renderCacheMigrationStatusRow(c *ui.Context) {
	mig := a.CacheMigration
	if mig.Running {
		canceling := a.isPending("storage-migrate-cancel")
		headline := formatCacheMigrationHeadline(mig)
		frac := cacheMigrationProgressFraction(mig)
		ui.Column(c).
			Label("缓存迁移进度区").
			FillWidth().
			Padding(10, 12).
			Radius(10).
			Background(ColorAccentBg).
			Border(1, ColorBorder).
			Gap(6).
			ClipX().
			Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).Wrap().ClipX().Children(func() {
					ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
						ui.Text(c, headline).Label("缓存迁移进度文案").FontSize(13).FontWeight(600).TextColor(ColorAccent).MaxLines(2)
						ui.Text(c, "关闭窗口到托盘会继续迁移；迁移期间暂不启动新下载或录制。").FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
					})
					cancelText := "取消迁移"
					if canceling {
						cancelText = "正在取消…"
					}
					if OutlinePillButton(c, cancelText, "取消缓存位置迁移").Shrink(0).Disabled(canceling).Clicked() && !canceling {
						a.cancelCacheRootMigration()
					}
				})
				if mig.Stage == "copying" && (mig.TotalBytes > 0 || mig.TotalFiles > 0) {
					ui.Box(c).FillWidth().Height(6).Radius(3).Background(ColorBorder).Clip().Draw(func(p *ui.Painter, r ui.Rect) {
						if frac > 0 {
							p.Fill(ui.Rect{X: r.X, Y: r.Y, W: r.W * frac, H: r.H}, ColorAccent, 3)
						}
					})
				}
			})
		return
	}
	if mig.RunID == 0 {
		return
	}
	switch mig.Status {
	case service.CacheMigrationCompleted:
		msg := firstNonEmptyStrUI(mig.LastSummary, fmt.Sprintf("已切换缓存目录，索引 %d 项", mig.IndexedItems))
		ui.Text(c, msg).Label("缓存迁移结果行").FontSize(12).TextColor(ColorDotGreen).MaxLines(2)
	case service.CacheMigrationFailed:
		msg := "上次迁移失败：" + firstNonEmptyStrUI(mig.LastError, "未知错误")
		ui.Text(c, msg).Label("缓存迁移结果行").FontSize(12).TextColor(ColorError).MaxLines(2)
	case service.CacheMigrationCanceled:
		msg := firstNonEmptyStrUI(mig.LastSummary, "已取消缓存位置迁移，原缓存文件已保留")
		ui.Text(c, msg).Label("缓存迁移结果行").FontSize(12).TextColor(ColorTextMuted).MaxLines(2)
	}
}
