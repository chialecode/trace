package ui

import (
	"fmt"
	"strings"

	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

func (a *App) renderWatchLaterModals(c *ui.Context, w, h float32) {
	if a.WatchLater.OrphanDelete.Open {
		a.renderWatchLaterOrphanDeleteModal(c, w, h)
	}
	if a.WatchLater.CleanModal.Open {
		a.renderWatchLaterCleanModal(c, w, h)
	}
	if a.WatchLater.AddLinkModal.Open {
		a.renderWatchLaterAddLinkModal(c, w, h)
	}
	if a.WatchLater.NoteModal.Open {
		a.renderWatchLaterNoteModal(c, w, h)
	}
	if a.WatchLater.AuthorClean.Open {
		a.renderWatchLaterAuthorCleanModal(c, w, h)
	}
	if a.WatchLater.ReaderModal.Open {
		a.renderWatchLaterReaderModal(c, w, h)
	}
	if a.WatchLater.ForceContinueConfirmOpen {
		renderConfirmDialog(c, &a.WatchLater.ForceContinueConfirmOpen,
			"关闭全部继续缓存确认弹窗（点击空白处）",
			"全部继续缓存确认弹窗",
			"全部继续缓存？",
			"稍后再看默认只在同一站点正在录制直播或主下载队列运行时让步，其他站点照常缓存。全部继续后，正在直播的站点也会同时缓存，可能与直播录制争抢带宽和磁盘，导致录制卡顿或丢片。限流退避、额度预留与存储上限仍然生效；本设置只在本次运行有效，重启后恢复自动让步。",
			"取消", "取消全部继续缓存",
			"全部继续", "确认全部继续缓存",
			false,
			func() { a.setWatchLaterForceContinue(true) })
	}
}

func (a *App) renderWatchLaterOrphanDeleteModal(c *ui.Context, w, _ float32) {
	cardW := min(float32(520), max(float32(300), w-40))
	renderDialog(c, &a.WatchLater.OrphanDelete.Open,
		"关闭孤本保护删除弹窗（点击空白处）",
		"孤本保护删除弹窗",
		cardW, 0,
		func() {
			a.WatchLater.OrphanDelete.Error = ""
		},
		func() {
			items := a.WatchLater.OrphanDelete.Items
			allKeys := a.WatchLater.OrphanDelete.AllKeys
			promoting := a.isPending("wl-orphan-promote")
			deleting := len(allKeys) > 0 && a.isPending("wl-delete:"+allKeys[0])
			busy := promoting || deleting

			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				DrawIcon(c, "shield", 20, ColorWarnText, 2.0)
				ui.Text(c, "源站已失效 · 本机孤本保护").FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine().Grow(1)
			})

			ui.Column(c).
				Label("孤本删除警告说明").
				FillWidth().
				Padding(10, 12).
				Radius(10).
				Background(ColorWarnBg).
				Border(1, ColorWarnBorder).
				Gap(4).
				ClipX().
				Children(func() {
					ui.Text(c, fmt.Sprintf("检测到 %d 条源站已删除或设为私密的已缓存内容，本地文件是全网仅存孤本。", max(1, len(items)))).
						FontSize(13).FontWeight(600).LineHeight(LineHeightCompact).TextColor(ColorWarnText).MaxLines(3)
					ui.Text(c, "建议优先「转入媒体库永久归档」（免重新下载、100% 离线保全）；若直接删除将永久丢失且无法从源站重下。").
						FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorWarnText).MaxLines(3)
				})

			if len(items) > 0 {
				ui.Column(c).FillWidth().Padding(8, 10).Radius(10).Background(ColorBgPanel).Border(1, ColorBorder).Gap(6).ClipX().Children(func() {
					limit := min(len(items), 4)
					for i := 0; i < limit; i++ {
						it := items[i]
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(8).ClipX().Children(func() {
							ui.Text(c, firstNonEmptyStrUI(it.Title, it.RawID)).
								FontSize(13).FontWeight(500).TextColor(ColorTextMain).SingleLine().Grow(1).Shrink(1)
							ui.Row(c).Shrink(0).AlignItems(ui.Center).Gap(6).Children(func() {
								renderSiteSmallBadge(c, it.Site, "")
								if it.SizeBytes > 0 {
									ui.Text(c, FormatBytes(it.SizeBytes)).FontSize(12).TextColor(ColorTextMuted).SingleLine()
								}
							})
						})
					}
					if len(items) > limit {
						ui.Text(c, fmt.Sprintf("以及其余 %d 条孤本…", len(items)-limit)).FontSize(12).TextColor(ColorTextMuted).SingleLine()
					}
				})
			}

			if a.WatchLater.OrphanDelete.Error != "" {
				renderErrorBanner(c, "孤本删除错误", a.WatchLater.OrphanDelete.Error, nil)
			}

			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Wrap().ClipX().Children(func() {
				if OutlinePillButton(c, "取消", "取消孤本删除").Disabled(busy).Clicked() {
					a.WatchLater.OrphanDelete.Open = false
					a.WatchLater.OrphanDelete.Error = ""
				}
				delText := "确认永久删除且无法重下"
				if deleting {
					delText = "正在删除…"
				}
				if DangerOutlinePillButton(c, delText, "确认永久删除孤本").Disabled(busy).Clicked() && !busy {
					a.executeDeleteWatchLaterItems(allKeys, true)
				}
				promoteText := "转入媒体库永久归档"
				if promoting {
					promoteText = "正在归档…"
				}
				if AccentPillButton(c, promoteText, "孤本转入媒体库永久归档").Disabled(busy).Clicked() && !busy {
					a.promoteOrphansFromDeleteModal()
				}
			})
		})
}

func (a *App) renderWatchLaterCleanModal(c *ui.Context, w, _ float32) {
	cardW := min(float32(480), max(float32(300), w-40))
	renderDialog(c, &a.WatchLater.CleanModal.Open,
		"关闭稍后再看批量清理弹窗（点击空白处）",
		"稍后再看批量清理弹窗",
		cardW, 0,
		func() {
			a.WatchLater.CleanModal.Error = ""
		},
		func() {
			st := &a.WatchLater.CleanModal
			title := "清理账号已取消收藏的条目"
			desc := "清理已核验在原平台账号取消收藏的本机缓存副本，仅移除本机稍后再看列表与独立缓存文件，绝不向原平台发起取消收藏请求。"
			scopeText := "全部站点"
			if st.Site != "" {
				scopeText = siteDisplayNameUI(st.Site)
			}

			ui.Text(c, title).FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			ui.Text(c, desc+"（范围："+scopeText+"）").FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(3)

			ui.Column(c).
				Label("批量清理预览摘要").
				FillWidth().
				Padding(12).
				Radius(10).
				Background(ColorBgPanel).
				Border(1, ColorBorder).
				Gap(6).
				ClipX().
				Children(func() {
					if st.Loading {
						ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
							ui.Spinner(c).Size(14, 14)
							ui.Text(c, "正在计算可清理条目与可释放空间…").FontSize(13).TextColor(ColorTextMuted).SingleLine()
						})
					} else if st.HasPreview {
						ui.Text(c, fmt.Sprintf("预计清理：%d 条 · 可释放 %s", st.Preview.MatchedCount, FormatBytes(st.Preview.ReclaimableBytes))).
							FontSize(14).FontWeight(600).TextColor(ColorTextMain).SingleLine()
						if st.Preview.SkippedOrphanCount > 0 {
							ui.Box(c).FillWidth().Padding(8, 10).Radius(8).Background(ColorWarnBg).Border(1, ColorWarnBorder).Children(func() {
								ui.Text(c, fmt.Sprintf("默认安全保护：将自动跳过 %d 条源站已失效的本机孤本，不删除其本地文件。", st.Preview.SkippedOrphanCount)).
									FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorWarnText).MaxLines(2)
							})
						} else if st.Preview.MatchedCount == 0 {
							ui.Text(c, "当前范围内没有符合条件的条目可清理。").FontSize(12).TextColor(ColorTextMuted).SingleLine()
						}
					}
				})

			includeOrphans := st.IncludeOrphans
			ui.Row(c).
				FillWidth().
				Padding(10, 12).
				Radius(10).
				Background(ColorBgMain).
				Border(1, ColorBorder).
				AlignItems(ui.Center).
				Justify(ui.SpaceBetween).
				Gap(8).
				ClipX().
				Children(func() {
					ui.Column(c).Grow(1).Shrink(1).Gap(2).ClipX().Children(func() {
						ui.Text(c, "同时清理已抢救孤本").FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
						ui.Text(c, "关闭时自动跳过源站已失效孤本；开启后将永久删除且无法重下。").FontSize(11).TextColor(ColorTextMuted).MaxLines(2)
					})
					if ui.Switch(c, &includeOrphans).Label("批量清理包含孤本开关").Changed() {
						st.IncludeOrphans = includeOrphans
						a.previewWatchLaterClean()
					}
				})

			if st.Error != "" {
				renderErrorBanner(c, "批量清理错误", st.Error, nil)
			}

			executing := a.isPending("wl-clean-exec")
			canExec := !st.Loading && !executing && st.HasPreview && st.Preview.MatchedCount > 0
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Wrap().Children(func() {
				if OutlinePillButton(c, "取消", "取消批量清理").Disabled(executing).Clicked() {
					st.Open = false
					st.Error = ""
				}
				btnText := fmt.Sprintf("确认清理 %d 条", st.Preview.MatchedCount)
				if executing {
					btnText = "正在清理…"
				}
				var btn ui.Element
				if st.IncludeOrphans {
					btn = DangerOutlinePillButton(c, btnText, "确认批量清理稍后再看")
				} else {
					btn = AccentPillButton(c, btnText, "确认批量清理稍后再看")
				}
				if btn.Disabled(!canExec).Clicked() && canExec {
					a.executeWatchLaterClean()
				}
			})
		})
}

func (a *App) renderWatchLaterAddLinkModal(c *ui.Context, w, _ float32) {
	cardW := min(float32(500), max(float32(300), w-40))
	renderDialog(c, &a.WatchLater.AddLinkModal.Open,
		"关闭添加稍后再看链接弹窗（点击空白处）",
		"添加稍后再看链接弹窗",
		cardW, 0,
		func() {
			a.WatchLater.AddLinkModal.Error = ""
			a.WatchLater.AddLinkModal.Composing = false
		},
		func() {
			st := &a.WatchLater.AddLinkModal
			busy := a.isPending("wl-add-link")

			ui.Text(c, "添加链接到稍后再看").FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			ui.Text(c, "支持粘贴哔哩哔哩视频/动态、抖音视频/图文、微博单条/视频或 X 帖子链接；将作为独立本地条目离线缓存，不污染主媒体库。").
				FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(3)

			inp := ui.TextInput(c, &st.Input).
				Placeholder("粘贴四站内容链接或分享文本…").
				Label("稍后再看添加链接输入框").
				FillWidth()
			wasComposing := st.Composing
			st.Composing = inp.Composing()
			if inp.Submitted() && !inp.Composing() && !wasComposing && !busy {
				a.submitWatchLaterAddLink()
			}

			if st.Error != "" {
				renderErrorBanner(c, "添加稍后再看链接错误", st.Error, nil)
			}

			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				if OutlinePillButton(c, "取消", "取消添加稍后再看链接").Disabled(busy).Clicked() {
					st.Open = false
					st.Error = ""
				}
				btnText := "加入稍后再看"
				if busy {
					btnText = "正在解析加入…"
				}
				if AccentPillButton(c, btnText, "确认加入稍后再看").Disabled(busy || strings.TrimSpace(st.Input) == "").Clicked() && !busy {
					a.submitWatchLaterAddLink()
				}
			})
		})
}

func (a *App) renderWatchLaterNoteModal(c *ui.Context, w, _ float32) {
	cardW := min(float32(460), max(float32(300), w-40))
	renderDialog(c, &a.WatchLater.NoteModal.Open,
		"关闭编辑稍后再看备注弹窗（点击空白处）",
		"编辑稍后再看备注弹窗",
		cardW, 0,
		func() {
			a.WatchLater.NoteModal.Error = ""
			a.WatchLater.NoteModal.Composing = false
		},
		func() {
			st := &a.WatchLater.NoteModal
			busy := st.ItemKey != "" && a.isPending("wl-note:"+st.ItemKey)

			ui.Text(c, "编辑稍后再看备注").FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine()
			if st.Title != "" {
				ui.Text(c, st.Title).FontSize(13).TextColor(ColorTextMuted).MaxLines(2)
			}
			inp := ui.TextInput(c, &st.Input).
				Placeholder("写一句短备注（留空可清除）…").
				Label("稍后再看备注输入框").
				FillWidth()
			wasComposing := st.Composing
			st.Composing = inp.Composing()
			if inp.Submitted() && !inp.Composing() && !wasComposing && !busy {
				a.submitWatchLaterNote()
			}
			if st.Error != "" {
				renderErrorBanner(c, "保存稍后再看备注错误", st.Error, nil)
			}
			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
				if OutlinePillButton(c, "取消", "取消编辑备注").Disabled(busy).Clicked() {
					st.Open = false
				}
				if AccentPillButton(c, "保存备注", "确认保存稍后再看备注").Disabled(busy).Clicked() && !busy {
					a.submitWatchLaterNote()
				}
			})
		})
}

func (a *App) renderWatchLaterAuthorCleanModal(c *ui.Context, w, _ float32) {
	cardW := min(float32(500), max(float32(300), w-40))
	renderDialog(c, &a.WatchLater.AuthorClean.Open,
		"关闭清空作者稍后再看弹窗（点击空白处）",
		"清空作者稍后再看弹窗",
		cardW, 0,
		func() {
			a.WatchLater.AuthorClean.Error = ""
		},
		func() {
			st := &a.WatchLater.AuthorClean
			author := st.Author
			busy := a.isPending("wl-author-clean")
			name := firstNonEmptyStrUI(author.AuthorName, author.AuthorUID)

			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				ui.Text(c, "清空该作者的稍后再看").FontSize(18).FontWeight(600).TextColor(ColorTextMain).SingleLine()
				renderSiteSmallBadgeWithDot(c, author.Site, "")
			})
			ui.Text(c, fmt.Sprintf("作者「%s」当前在稍后再看中有 %d 条内容（占用 %s）。操作仅影响本机稍后再看，不会在原平台取消收藏。",
				name, author.TotalCount, FormatBytes(author.TotalBytes))).
				FontSize(13).LineHeight(LineHeightCompact).TextColor(ColorTextMuted).MaxLines(3)

			if author.RescuedCount > 0 {
				ui.Column(c).
					FillWidth().
					Padding(10, 12).
					Radius(10).
					Background(ColorWarnBg).
					Border(1, ColorWarnBorder).
					Gap(4).
					ClipX().
					Children(func() {
						ui.Text(c, fmt.Sprintf("包含 %d 条源站已失效的本机孤本！", author.RescuedCount)).
							FontSize(13).FontWeight(600).TextColor(ColorWarnText).SingleLine()
						ui.Text(c, "建议先将孤本归档至主媒体库永久保存，再清空该作者其余条目；默认不会删除孤本。").
							FontSize(12).LineHeight(LineHeightCompact).TextColor(ColorWarnText).MaxLines(2)
					})
				ui.Row(c).
					FillWidth().
					Padding(8, 12).
					Radius(10).
					Background(ColorBgMain).
					Border(1, ColorBorder).
					AlignItems(ui.Center).
					Justify(ui.SpaceBetween).
					Gap(8).
					ClipX().
					Children(func() {
						ui.Text(c, fmt.Sprintf("同时永久删除这 %d 条孤本（无法重下）", author.RescuedCount)).
							FontSize(12).FontWeight(500).TextColor(ColorError).MaxLines(2).Grow(1).Shrink(1)
						ui.Switch(c, &st.IncludeOrphans).Label("清空作者包含孤本开关")
					})
			}

			if st.Error != "" {
				renderErrorBanner(c, "清空作者错误", st.Error, nil)
			}

			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Wrap().ClipX().Children(func() {
				if OutlinePillButton(c, "取消", "取消清空作者").Disabled(busy).Clicked() {
					st.Open = false
					st.Error = ""
				}
				if author.RescuedCount > 0 {
					if st.IncludeOrphans {
						if DangerOutlinePillButton(c, "连同孤本永久删除", "确认连同孤本清空作者").Disabled(busy).Clicked() && !busy {
							a.executeWatchLaterAuthorClean(false)
						}
					} else {
						if OutlinePillButton(c, "仅清空非孤本", "仅清空该作者非孤本").Disabled(busy).Clicked() && !busy {
							a.executeWatchLaterAuthorClean(false)
						}
					}
					if AccentPillButton(c, "孤本归档并清空其余", "归档孤本并清空作者").Disabled(busy).Clicked() && !busy {
						a.executeWatchLaterAuthorClean(true)
					}
				} else {
					btnText := "确认清空"
					if busy {
						btnText = "正在清空…"
					}
					if DangerOutlinePillButton(c, btnText, "确认清空该作者").Disabled(busy).Clicked() && !busy {
						a.executeWatchLaterAuthorClean(false)
					}
				}
			})
		})
}

func (a *App) renderWatchLaterReaderModal(c *ui.Context, w, h float32) {
	// Snapshot mutable modal state by value before rendering child widgets (LESSONS.md L54).
	item := a.WatchLater.ReaderModal.Item
	cardW := min(float32(580), max(float32(320), w-40))
	cardH := min(float32(600), max(float32(340), h-80))
	renderDialog(c, &a.WatchLater.ReaderModal.Open,
		"关闭稍后再看离线阅读弹窗（点击空白处）",
		"稍后再看离线阅读弹窗",
		cardW, cardH, nil,
		func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).ClipX().Children(func() {
				ui.Text(c, firstNonEmptyStrUI(item.Title, item.RawID)).
					FontSize(17).FontWeight(600).TextColor(ColorTextMain).MaxLines(2).Grow(1).Shrink(1)
				renderSiteSmallBadge(c, item.Site, "")
			})
			meta := firstNonEmptyStrUI(item.AuthorName, item.AuthorUID, "未知作者")
			if item.BookmarkedAt > 0 {
				meta += " · 收藏于 " + FormatTimestamp(item.BookmarkedAt)
			}
			ui.Text(c, meta).FontSize(12).TextColor(ColorTextMuted).SingleLine()

			bodyText := ""
			if item.CachedItem != nil {
				bodyText = firstNonEmptyStrUI(strings.TrimSpace(item.CachedItem.Text), strings.TrimSpace(item.CachedItem.Desc), strings.TrimSpace(item.CachedItem.Title))
			}
			if bodyText == "" {
				bodyText = firstNonEmptyStrUI(item.Title, "（该条离线存档没有正文内容）")
			}
			ui.Scroll(c).Grow(1).FillWidth().ClipX().Children(func() {
				ui.Column(c).FillWidth().Padding(10, 12).Radius(10).Background(ColorBgPanel).Border(1, ColorBorder).Gap(8).Children(func() {
					ui.Text(c, bodyText).FontSize(14).LineHeight(LineHeightBody).TextColor(ColorTextMain)
					if strings.TrimSpace(item.Note) != "" {
						ui.Text(c, "备注："+strings.TrimSpace(item.Note)).FontSize(12).TextColor(ColorAccent)
					}
				})
			})

			ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Wrap().Children(func() {
				if item.CanonicalURL != "" && OutlinePillButton(c, "浏览器打开原链接", "离线阅读打开原链接").Clicked() {
					a.openExternalURL(item.CanonicalURL)
				}
				if item.CacheState == service.WatchLaterCacheCached || item.CacheState == service.WatchLaterCachePartial {
					if AccentPillButton(c, "移入媒体库", "离线阅读移入媒体库").Clicked() {
						a.WatchLater.ReaderModal.Open = false
						a.promoteWatchLaterItems([]string{item.ItemKey}, item.Title)
					}
				}
				if OutlinePillButton(c, "关闭", "关闭离线阅读弹窗").Clicked() {
					a.WatchLater.ReaderModal.Open = false
				}
			})
		})
}
