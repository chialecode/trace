package ui

import (
	"errors"
	"testing"
	"time"

	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/testutil"
)

func TestPublicationCalendar(t *testing.T) {
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 3)
	app.Navigate(RouteLibrary)
	tt := newTestTester(app.View, 720, 520)
	tt.SetLocale("zh-CN")
	tt.Frame()
	click := func(label string) {
		t.Helper()
		testutil.NoError(t, tt.Click(label))
		tt.Frame()
	}
	click("媒体库日期筛选")
	for _, label := range []string{"开始日历", "结束日历", "应用日期范围"} {
		bounds, ok := tt.Find(label)
		if !ok || bounds.X < 0 || bounds.Y < 0 || bounds.X+bounds.W > 720 || bounds.Y+bounds.H > 520 {
			t.Fatalf("%s outside minimum window: %+v", label, bounds)
		}
		if label != "应用日期范围" && bounds.W < 7*42 {
			t.Fatalf("%s too narrow: %+v", label, bounds)
		}
	}
	day := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)
	app.calendar.start = day.AddDate(0, 0, -1)
	app.calendar.end = day
	tt.Frame()
	click("2026年11月30日")
	click("应用日期范围")
	if app.libraryDates.since != day.Unix() || app.libraryDates.until != day.AddDate(0, 0, 1).Unix() || len(app.LibraryItems) != 0 {
		t.Fatal("range not applied")
	}
	click("媒体库日期筛选")
	click("清除日期范围")
	if app.libraryDates.active() || len(app.LibraryItems) != 3 {
		t.Fatal("clear failed")
	}
	tt.SetSize(1280, 760)
	tt.Frame()

	app.Navigate(RouteHome)
	tt.Frame()
	click("主页日期筛选")
	click("应用日期范围")
	if len(app.FeedItems) != 0 {
		t.Fatal("home range ignored")
	}
	click("主页日期筛选")
	click("清除日期范围")
	if len(app.FeedItems) != 3 {
		t.Fatal("home range not cleared")
	}
}

func TestSubscriptionDateFailureResetsCursor(t *testing.T) {
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	seedUIFeed(t, app, 75)
	sub := subscription.Subscription{ID: "synthetic", Accounts: []subscription.AccountRef{{Site: "bilibili", UID: "1001"}}}
	app.ensureSubscriptionFeedLoaded(&sub)
	if len(app.SubFeedItems) == 0 || !app.SubFeedMoreAfter {
		t.Fatal("expected paged timeline")
	}
	fault := &feedFaultBackend{BackendAPI: app.backend, feedErr: errors.New("synthetic read failure")}
	app.backend = fault
	app.calendar.target = &app.subFilter.publicationDates
	app.applyPublicationDates(publicationDates{since: 72})
	app.ensureSubscriptionFeedLoaded(&sub)
	if len(app.SubFeedItems) != 0 || app.SubFeedMoreAfter || app.SubFeedError == "" {
		t.Fatal("stale results after failed range query")
	}
	fault.feedErr = nil
	app.subFeedDirty = true
	app.ensureSubscriptionFeedLoaded(&sub)
	if len(app.SubFeedItems) != 4 || app.SubFeedItems[0].PubTs != 75 {
		t.Fatal("retry skipped first page")
	}
}
