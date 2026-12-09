package library

import (
	"testing"
	"time"

	"github.com/chialecode/trace/cmd/trace-mobile/internal/theme"
	"github.com/chialecode/trace/internal/companionapi"
	"github.com/egoist/mygo/ui"
)

func TestMobileLibraryDetail_AutoRecheckMutedNotice(t *testing.T) {
	t.Parallel()
	_, host, cleanup := newSyntheticLibServer(t, 2)
	defer cleanup()

	now := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)

	t.Run("ignored_missing_and_skip_recheck", func(t *testing.T) {
		det := companionapi.LibraryItemDetail{
			ItemKey:         "weibo:dynamic:5009001002003101",
			ID:              "5009001002003101",
			Site:            "weibo",
			Kind:            "dynamic",
			Status:          "complete",
			Title:           "已接受部分缓存的合成微博",
			Text:            "正文内容",
			PubTs:           now.Add(-time.Hour).Unix(),
			AuthorUID:       "500000010",
			AuthorName:      "合成博主",
			SkipAutoRecheck: true,
			IgnoredMissing: []companionapi.MissingItemDTO{
				{Item: "images/02.jpg", Reason: "图片已在源站失效"},
				{Item: "images/02_live.mp4", Reason: "实况片段下载失败 (unavailable)"},
			},
		}
		page := New()
		page.nowFn = func() time.Time { return now }
		tt := newMobileTester(func(c *ui.Context) {
			c.SetTheme(theme.TraceTheme())
			page.renderDetailBody(c, host, det)
		}, 360, 800)
		tt.Frame()

		if !tt.HasText("已忽略 2 项失效/受限附件 · 已暂停自动补全") {
			t.Fatalf("expected ignored-missing muted notice; texts=%v", tt.Texts())
		}
		assertNoHorizontalOverflow(t, tt, 360)
	})

	t.Run("skip_recheck_only_kept_local", func(t *testing.T) {
		det := companionapi.LibraryItemDetail{
			ItemKey:         "bilibili:video:BV1KEPTLOCAL",
			ID:              "BV1KEPTLOCAL",
			Site:            "bilibili",
			Kind:            "video",
			Status:          "complete",
			Title:           "已保留本地缓存的合成视频",
			PubTs:           now.Add(-2 * time.Hour).Unix(),
			AuthorUID:       "10001",
			AuthorName:      "合成UP主",
			SkipAutoRecheck: true,
		}
		page := New()
		page.nowFn = func() time.Time { return now }
		tt := newMobileTester(func(c *ui.Context) {
			c.SetTheme(theme.TraceTheme())
			page.renderDetailBody(c, host, det)
		}, 360, 800)
		tt.Frame()

		if !tt.HasText("已保留本地缓存 · 已暂停自动补全") {
			t.Fatalf("expected kept-local muted notice; texts=%v", tt.Texts())
		}
		assertNoHorizontalOverflow(t, tt, 360)
	})

	t.Run("x_thread_detail_notice", func(t *testing.T) {
		det := companionapi.LibraryItemDetail{
			ItemKey:         "x:dynamic:1900000000000070001",
			ID:              "1900000000000070001",
			Site:            "x",
			Kind:            "dynamic",
			Status:          "complete",
			Title:           "合成线程首帖",
			Text:            "第一条正文\n\n第二条续帖",
			PubTs:           now.Add(-time.Hour).Unix(),
			AuthorUID:       "90001",
			AuthorName:      "合成X作者",
			AuthorUniqueID:  "synth_x",
			SkipAutoRecheck: true,
			IgnoredMissing: []companionapi.MissingItemDTO{
				{Item: "images/02.mp4", Reason: "这条视频只有分段流，暂不支持缓存"},
			},
			Thread: []companionapi.ThreadPartDTO{
				{ID: "1900000000000070001", PubTs: now.Add(-time.Hour).Unix(), Text: "第一条正文"},
				{ID: "1900000000000070002", PubTs: now.Add(-30 * time.Minute).Unix(), Text: "第二条续帖"},
			},
		}
		page := New()
		page.nowFn = func() time.Time { return now }
		tt := newMobileTester(func(c *ui.Context) {
			c.SetTheme(theme.TraceTheme())
			page.renderDetailBody(c, host, det)
		}, 360, 800)
		tt.Frame()

		if !tt.HasText("已忽略 1 项失效/受限附件 · 已暂停自动补全") {
			t.Fatalf("expected X thread detail muted notice; texts=%v", tt.Texts())
		}
		assertNoHorizontalOverflow(t, tt, 360)
	})

	t.Run("clean_item_hides_notice", func(t *testing.T) {
		det := companionapi.LibraryItemDetail{
			ItemKey:    "douyin:video:7000000000000000001",
			ID:         "7000000000000000001",
			Site:       "douyin",
			Kind:       "video",
			Status:     "complete",
			Title:      "正常已缓存的合成作品",
			PubTs:      now.Add(-time.Hour).Unix(),
			AuthorUID:  "sec_synth_1",
			AuthorName: "合成作者",
		}
		page := New()
		page.nowFn = func() time.Time { return now }
		tt := newMobileTester(func(c *ui.Context) {
			c.SetTheme(theme.TraceTheme())
			page.renderDetailBody(c, host, det)
		}, 360, 800)
		tt.Frame()

		if _, found := tt.Find("离线自动补全状态提示"); found {
			t.Fatal("clean item must not render auto-recheck muted notice")
		}
		if tt.HasText("已暂停自动补全") {
			t.Fatalf("clean item must not show 已暂停自动补全; texts=%v", tt.Texts())
		}
	})
}
