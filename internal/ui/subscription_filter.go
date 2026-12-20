package ui

import (
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/subscription"
	"github.com/egoist/mygo/ui"
)

type subscriptionFilter struct {
	publicationDates
	weibo    string
	textOnly bool
}

func (f subscriptionFilter) active() bool {
	return f.textOnly || f.weibo != "" || f.publicationDates.active()
}

func (a *App) renderSubscriptionFilters(c *ui.Context, sub *subscription.Subscription) {
	f := &a.subFilter
	previous := *f
	refs := subscriptionActiveFeedRefs(*sub, a.SubFeedAccountKey)
	weibo := false
	for _, ref := range refs {
		if ref.Site == "weibo" {
			weibo = true
			break
		}
	}
	if !weibo {
		f.weibo = ""
	}
	ui.Row(c).FillWidth().AlignItems(ui.Center).Padding(4, 16).Gap(4).Children(func() {
		if f.publicationDates.active() {
			ui.Text(c, f.label()).FontSize(12).TextColor(ColorTextMuted).SingleLine().Shrink(1)
		}
		ui.Box(c).Grow(1)
		if f.active() && toolIcon(c, "close", "重置内容筛选", "清除筛选", false).Clicked() {
			*f = subscriptionFilter{}
		}
		if weibo {
			label := "微博原创与转发"
			if f.weibo == "original" {
				label = "微博原创"
			} else if f.weibo == "forward" {
				label = "微博转发"
			}
			if f.weibo != "" {
				ui.Text(c, label).FontSize(12).TextColor(ColorAccent)
			}
			toolIcon(c, "filter", "微博类型筛选", label, f.weibo != "").PopoverMenuButton(func(m *ui.Menu) {
				for _, option := range []struct{ key, title string }{{"", "全部"}, {"original", "微博原创"}, {"forward", "微博转发"}} {
					if m.Item(option.title).Checked(f.weibo == option.key).Chosen() {
						f.weibo = option.key
					}
				}
			}, ui.PopoverMenuButtonOptions{At: ui.AnchorBottomEnd, Self: ui.AnchorTopEnd})
		}
		a.dateButton(c, &f.publicationDates, "按发布日期筛选")
		if toolIcon(c, "text-only", "仅文字", "仅文字", f.textOnly).Clicked() {
			f.textOnly = !f.textOnly
		}
	})
	if previous != *f {
		a.loadSubscriptionFeed(sub, refs, subscriptionAuthorRefsKey(refs), true)
	}
}

func (a *App) textModeMenu(m *ui.Menu, item library.ItemMetadata) {
	if item.Kind == "live" || item.IsArchivedSnapshot() || item.IsSyntheticLocal() {
		return
	}
	if m.Item("仅保留文字和元信息").Chosen() {
		a.requestLibraryDelete(item)
		a.DeleteConfirm.TextOnly = a.DeleteConfirm.Open
	}
}

func (a *App) renderTextEntry(c *ui.Context, e library.FeedEntry) {
	ui.Column(c).FillWidth().Padding(14, 16).Gap(8).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			label := "仅文字"
			if e.CacheStatus != "text_only" {
				label = "已恢复规则"
			}
			ui.Text(c, e.AuthorName+" · "+FormatTimestamp(e.PubTs)+" · "+label).Grow(1).SingleLine().FontSize(13).TextColor(ColorTextMuted)
			if e.CacheStatus == "text_only" && OutlinePillButton(c, "恢复订阅规则", "恢复订阅规则："+e.ItemKey).Clicked() {
				if err := a.backend.RestoreAutoCache(e.ItemKey); err != nil {
					a.showError(err)
					return
				}
				a.textArchive.dirty = true
				a.subFeedDirty = true
				a.notifyInfo("已恢复订阅规则，可手动重新缓存媒体")
			}
		})
		if e.Title != "" {
			ui.Text(c, e.Title).FontWeight(600).FontSize(15)
		}
		if e.Summary != "" {
			ui.Text(c, e.Summary).FontSize(14).LineHeight(LineHeightBody)
		}
		if e.CanonicalURL != "" {
			if OutlinePillButton(c, "复制链接", "复制链接："+e.ItemKey).Clicked() {
				c.WriteClipboard(e.CanonicalURL)
				a.notifyInfo("已复制链接")
			}
		}
	})
}

type textArchiveState struct {
	open, dirty bool
	entries     []library.FeedEntry
	more        bool
}

func (a *App) renderTextArchive(c *ui.Context, w, h float32) {
	archive := &a.textArchive
	load := func() {
		req := library.FeedPageRequest{TextOnly: true, Limit: 30}
		if n := len(archive.entries); n > 0 {
			last := archive.entries[n-1]
			req.Cursor = &library.FeedCursor{PubTs: last.PubTs, Key: last.FeedKey}
		}
		page, err := a.backend.FeedPage(req)
		if err != nil {
			a.showError(err)
			archive.open = false
			return
		}
		archive.entries = append(archive.entries, page.Items...)
		archive.more = page.HasMore
	}
	if archive.dirty {
		*archive = textArchiveState{open: true}
		load()
	}
	renderDialog(c, &archive.open, "关闭仅文字列表", "仅文字列表", min(w-40, 640), min(h-50, 640), nil, func() {
		ui.Text(c, "全部仅文字条目").FontSize(18).FontWeight(600)
		ui.Scroll(c).FillWidth().Grow(1).Children(func() {
			if len(archive.entries) == 0 {
				ui.Text(c, "还没有仅保留文字的条目")
			}
			for _, e := range archive.entries {
				a.renderTextEntry(c, e)
			}
			if archive.more && OutlinePillButton(c, "加载更多", "加载更早的仅文字条目").Clicked() {
				load()
			}
		})
		if OutlinePillButton(c, "关闭", "关闭仅文字列表按钮").Clicked() {
			archive.open = false
		}
	})
}
