package ui

import (
	"time"

	"github.com/egoist/mygo/ui"
)

func toolIcon(c *ui.Context, icon, label, tip string, active bool) ui.Element {
	button := ui.ButtonBase(c).Label(label).Tooltip(tip).Size(32, 32).Radius(7).Center().Shrink(0)
	ink := ColorTextMuted
	if active {
		button.Background(ColorAccentBg)
		ink = ColorAccent
	}
	if button.Hovered() {
		button.Background(ColorHover)
		if !active {
			ink = ColorTextMain
		}
	}
	button.Children(func() { DrawIcon(c, icon, 19, ink, 1.55) })
	return button
}

// The upper bound is the next local midnight, including on DST transitions.
type publicationDates struct{ since, until int64 }

func (d publicationDates) active() bool { return d.since != 0 || d.until != 0 }

func (d publicationDates) label() string {
	start, end := "不限", "不限"
	if d.since != 0 {
		start = time.Unix(d.since, 0).Format("2006/01/02")
	}
	if d.until != 0 {
		end = time.Unix(d.until-1, 0).Format("2006/01/02")
	}
	if start == end {
		return start
	}
	return start + " – " + end
}

type datePicker struct {
	open             bool
	start, end       time.Time
	useStart, useEnd bool
	target           *publicationDates
}

func (a *App) dateButton(c *ui.Context, dates *publicationDates, label string) {
	tip := "按发布日期筛选"
	if dates.active() {
		tip = dates.label()
	}
	if toolIcon(c, "calendar", label, tip, dates.active()).Clicked() {
		now := time.Now()
		p := datePicker{open: true, start: now, end: now, target: dates, useStart: dates.since != 0, useEnd: dates.until != 0}
		if p.useStart {
			p.start = time.Unix(dates.since, 0)
		}
		if p.useEnd {
			p.end = time.Unix(dates.until-1, 0)
		}
		if !dates.active() {
			p.useStart = true
			p.useEnd = true
		}
		a.calendar = p
	}
}

func midnight(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.Local)
}

func (a *App) applyPublicationDates(d publicationDates) {
	p := &a.calendar
	p.open = false
	if *p.target == d {
		return
	}
	*p.target = d
	switch p.target {
	case &a.libraryDates:
		a.LibraryItems = nil
		a.LibraryHasMore = false
		a.selectLibraryFilter()
	case &a.homeDates:
		a.flushHomePosition()
		a.homePosSeenSite = ""
		if !d.active() {
			a.homePosRestored = nil
		}
		a.homeFilterViews = nil
		a.savedMain = nil
		a.FeedItems = nil
		a.FeedScroll = ui.ScrollState{}
		a.resetFeedListState()
		a.loadInitialFeed()
	case &a.subFilter.publicationDates:
		a.SubFeedItems = nil
		a.SubFeedMoreAfter = false
		a.subFeedDirty = true
		a.resetSubFeedListState()
	}
}

func (a *App) renderDatePicker(c *ui.Context) {
	p := &a.calendar
	renderDialog(c, &p.open, "取消日期选择", "发布日期范围", 672, 0, nil, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, "发布日期").FontSize(16).FontWeight(600)
			if toolIcon(c, "close", "关闭日历", "取消", false).Clicked() {
				p.open = false
			}
		})
		ui.Row(c).FillWidth().Justify(ui.SpaceBetween).Children(func() {
			for _, field := range []struct {
				label   string
				date    *time.Time
				enabled *bool
			}{{"开始", &p.start, &p.useStart}, {"结束", &p.end, &p.useEnd}} {
				ui.Column(c).Width(294).Gap(14).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						ui.Switch(c, field.enabled).Label("启用" + field.label + "日期")
						value := "不限"
						if *field.enabled {
							value = field.date.Format("2006/01/02")
						}
						ui.Text(c, field.label+"  "+value).FontSize(13).TextColor(ColorTextMuted)
					})
					// Calendar cells use eight spacing units across and seven down.
					calendarTheme := *c.Theme()
					calendarTheme.Spacing = 5.25
					ui.Themed(c, &calendarTheme).Children(func() {
						if ui.Calendar(c, field.date).Browse().Label(field.label + "日历").Changed() {
							*field.enabled = true
						}
					})
				})
			}
		})
		var dates publicationDates
		if p.useStart {
			dates.since = midnight(p.start).Unix()
		}
		if p.useEnd {
			dates.until = midnight(p.end).AddDate(0, 0, 1).Unix()
		}
		invalid := p.useStart && p.useEnd && dates.since >= dates.until
		ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
			if OutlinePillButton(c, "清除", "清除日期范围").Clicked() {
				a.applyPublicationDates(publicationDates{})
				return
			}
			ui.Box(c).Grow(1)
			if invalid {
				ui.Text(c, "结束日期早于开始日期").FontSize(13).TextColor(ColorError)
			}
			if AccentPillButton(c, "应用", "应用日期范围").Disabled(invalid).Clicked() && !invalid {
				a.applyPublicationDates(dates)
			}
		})
	})
}

func (a *App) renderLibraryKinds(c *ui.Context) {
	ui.Row(c).AlignItems(ui.Center).Gap(4).Children(func() {
		for _, kind := range libraryPanelKinds {
			if toolIcon(c, kind.icon, kind.label, kind.text, a.LibraryKindFilter == kind.key).Clicked() {
				a.LibraryKindFilter = kind.key
				a.selectLibraryFilter()
			}
		}
	})
}

func (a *App) renderLibraryTools(c *ui.Context) {
	bySize := a.LibrarySort == "size"
	sortTip := "按占用大小排序"
	if bySize {
		sortTip = "按发布时间排序"
	}
	if toolIcon(c, "sort", "媒体库按占用大小排序", sortTip, bySize).Clicked() {
		a.LibrarySort = "size"
		if bySize {
			a.LibrarySort = "pub_ts"
		}
		a.ExpandedItemKey = ""
		a.selectLibraryFilter()
	}
	groupTip := "按条目合并"
	if a.libraryGrouped {
		groupTip = "按单个媒体显示"
	}
	if toolIcon(c, "layers", "媒体库按条目合并", groupTip, a.libraryGrouped).Clicked() {
		a.libraryGrouped = !a.libraryGrouped
		a.ExpandedItemKey = ""
		a.selectLibraryFilter()
	}
	a.dateButton(c, &a.libraryDates, "媒体库日期筛选")
	if !a.LibrarySelectMode && toolIcon(c, "text-only", "全部仅文字条目", "仅文字", a.textArchive.open).Clicked() {
		a.textArchive = textArchiveState{open: true, dirty: true}
	}
	if !a.panelShown && toolIcon(c, "filter", "媒体库来源筛选", "筛选来源", a.LibraryAuthorMenu || a.LibraryCreatorMid != 0 || a.LibraryAuthorKey != "" || a.LibrarySubFilter != "").Clicked() {
		a.LibraryAuthorMenu = !a.LibraryAuthorMenu
	}
	a.renderLibraryRefreshButton(c)
}
