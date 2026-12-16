package ui

import (
	"context"
	"strings"
	"sync"
	"testing"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/site/bilibili"
)

type detailIOCounterBackend struct {
	service.BackendAPI
	mu          sync.Mutex
	statesCalls int
	itemCalls   int
	items       map[string]library.ItemMetadata
	dots        map[string]library.DotState
}

func (b *detailIOCounterBackend) States(keys []string) map[string]library.DotState {
	b.mu.Lock()
	b.statesCalls++
	out := make(map[string]library.DotState, len(keys))
	for _, k := range keys {
		if ds, ok := b.dots[k]; ok {
			out[k] = ds
		} else {
			out[k] = library.DotState{Key: k, Dot: "none", Label: "未缓存"}
		}
	}
	b.mu.Unlock()
	return out
}

func (b *detailIOCounterBackend) GetLibraryItem(itemKey string) (library.ItemMetadata, bool, error) {
	b.mu.Lock()
	b.itemCalls++
	it, ok := b.items[itemKey]
	b.mu.Unlock()
	if ok {
		return it, true, nil
	}
	return library.ItemMetadata{}, false, nil
}

func (b *detailIOCounterBackend) OpenLink(_ context.Context, input string) (*service.OpenLinkResult, error) {
	return &service.OpenLinkResult{Site: "bilibili"}, nil
}

func (b *detailIOCounterBackend) counts() (statesCalls, itemCalls int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.statesCalls, b.itemCalls
}

func (b *detailIOCounterBackend) resetCounts() {
	b.mu.Lock()
	b.statesCalls = 0
	b.itemCalls = 0
	b.mu.Unlock()
}

func TestDetailRoutesZeroSteadyFrameLibraryIO(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		itemKey        string
		wantStateCalls int
		setup          func(app *App, it library.ItemMetadata)
	}{
		{
			name:           "weibo_post_detail",
			itemKey:        "weibo:dynamic:5099000000000101",
			wantStateCalls: 1,
			setup: func(app *App, it library.ItemMetadata) {
				app.CurrentRoute = RouteWeiboPost
				app.CurrentLibraryDetail = nil
				app.CurrentWeiboVideo = nil
				app.CurrentWeiboPost = &service.WeiboPostView{
					Mid:      "5099000000000101",
					Text:     "微博详情缓存帧测试正文",
					CacheKey: it.ItemKey,
					Author:   service.WeiboAuthorDTO{UID: "100101", ScreenName: "微博测试博主"},
				}
			},
		},
		{
			name:           "weibo_standalone_video",
			itemKey:        "weibo:video:1034:5099000000000102",
			wantStateCalls: 1,
			setup: func(app *App, it library.ItemMetadata) {
				app.CurrentRoute = RouteWeiboPost
				app.CurrentLibraryDetail = nil
				app.CurrentWeiboPost = nil
				app.CurrentWeiboVideo = &service.WeiboVideoView{
					ObjectID:   "1034:5099000000000102",
					Title:      "微博独立视频帧测试",
					AuthorUID:  "100102",
					AuthorName: "微博视频作者",
					CacheKey:   it.ItemKey,
				}
			},
		},
		{
			name:           "x_post_detail",
			itemKey:        "x:dynamic:1899000000000000103",
			wantStateCalls: 1,
			setup: func(app *App, it library.ItemMetadata) {
				app.CurrentRoute = RouteXPost
				app.CurrentLibraryDetail = nil
				app.CurrentXPost = &service.XPostDTO{
					ID:       "1899000000000000103",
					Text:     "X 详情缓存帧测试正文",
					CacheKey: it.ItemKey,
					Author:   service.XAuthorDTO{RestID: "190103", Name: "X测试作者", ScreenName: "x_cache_test"},
				}
			},
		},
		{
			name:           "douyin_work_detail",
			itemKey:        "douyin:video:7399000000000000104",
			wantStateCalls: 1,
			setup: func(app *App, it library.ItemMetadata) {
				app.CurrentRoute = RouteDouyinWork
				app.CurrentLibraryDetail = nil
				app.CurrentDouyinWork = &service.DouyinWorkView{
					ID:       "7399000000000000104",
					Kind:     "video",
					Title:    "抖音作品帧测试",
					CacheKey: it.ItemKey,
					Author:   service.DouyinAuthorDTO{SecUID: "MS4w_cache_104", Nickname: "抖音测试作者"},
				}
			},
		},
		{
			name:           "bilibili_video_detail",
			itemKey:        "bilibili:video:BV1cache000105",
			wantStateCalls: 0,
			setup: func(app *App, it library.ItemMetadata) {
				app.CurrentRoute = RouteVideo
				app.CurrentLibraryDetail = nil
				app.CurrentVideoItemKey = it.ItemKey
				app.CurrentVideo = &bilibili.VideoDetail{
					BVID:   "BV1cache000105",
					Title:  "B站视频详情帧测试",
					Author: bilibili.AuthorInfo{Mid: 20105, Name: "B站测试UP"},
				}
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, _, cleanup := newTestUIApp(t)
			defer cleanup()

			item := library.ItemMetadata{
				Version: 1,
				ItemKey: tc.itemKey,
				Status:  "complete",
				Title:   "已缓存条目 " + tc.name,
			}
			counter := &detailIOCounterBackend{
				BackendAPI: app.backend,
				items:      map[string]library.ItemMetadata{tc.itemKey: item},
				dots:       map[string]library.DotState{tc.itemKey: {Key: tc.itemKey, Dot: "green", Label: "已缓存"}},
			}
			app.backend = counter
			tc.setup(app, item)

			tt := newTestTester(app.View, 1280, 860)
			tt.Frame()

			states1, items1 := counter.counts()
			if states1 != tc.wantStateCalls || items1 != 1 {
				t.Fatalf("first frame I/O = (states=%d, items=%d), want (states=%d, items=1)",
					states1, items1, tc.wantStateCalls)
			}

			// Steady frames on the same cacheStateRev must perform zero DB/disk reads.
			counter.resetCounts()
			for range 5 {
				tt.Frame()
			}
			if s, it := counter.counts(); s != 0 || it != 0 {
				t.Fatalf("steady frames performed DB/disk I/O: states=%d items=%d, want 0/0", s, it)
			}

			// Bumping cacheStateRev invalidates caches cleanly and re-reads once.
			counter.mu.Lock()
			counter.dots[tc.itemKey] = library.DotState{Key: tc.itemKey, Dot: "yellow", Label: "部分缓存"}
			counter.mu.Unlock()
			app.cacheStateRev++
			tt.Frame()
			if s, it := counter.counts(); s != tc.wantStateCalls || it != 1 {
				t.Fatalf("post-invalidation frame I/O = (states=%d, items=%d), want (states=%d, items=1)",
					s, it, tc.wantStateCalls)
			}

			counter.resetCounts()
			for range 3 {
				tt.Frame()
			}
			if s, it := counter.counts(); s != 0 || it != 0 {
				t.Fatalf("post-invalidation steady frames read backend: states=%d items=%d, want 0/0", s, it)
			}
		})
	}
}

func TestDetailRoutesSnapshotCurrentLibraryDetailAcrossAllSites(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		item           library.ItemMetadata
		extraSetup     func(app *App)
		wantParseSub   string
		forbidOnNavLbl string
	}{
		{
			name: "douyin_work_offline_clears_detail_without_stats_leak",
			item: library.ItemMetadata{
				Version:                1,
				ItemKey:                "douyin:video:7399000000000000201",
				ID:                     "7399000000000000201",
				RawID:                  "7399000000000000201",
				Site:                   "douyin",
				Kind:                   "video",
				Status:                 "partial",
				Title:                  "合成离线抖音作品",
				PubTs:                  1710001000,
				CachedAt:               "2026-12-15T10:00:00Z",
				URL:                    "https://www.douyin.com/video/7399000000000000201",
				Author:                 library.ItemAuthor{Site: "douyin", UID: "MS4w_synth_201", Name: "合成抖音作者"},
				SkipAutoRecheck:        true,
				SkipAutoRecheckVersion: library.SiteCacheStandardVersion("douyin", "video"),
				IgnoredMissing:         []library.MissingRecord{{Item: "video.mp4", Reason: "资源失效"}},
			},
			extraSetup: func(app *App) {
				// Keep an online work pointer populated so any mid-frame re-read of
				// a.CurrentLibraryDetail == nil && work != nil would leak the online stats row.
				app.CurrentDouyinWork = &service.DouyinWorkView{
					ID:     "7399000000000000201",
					Kind:   "video",
					Title:  "合成离线抖音作品",
					Author: service.DouyinAuthorDTO{SecUID: "MS4w_synth_201", Nickname: "合成抖音作者"},
					Stats:  service.DouyinStatsDTO{DiggCount: 123, CommentCount: 45},
				}
			},
			wantParseSub:   "douyin.com/video/7399000000000000201",
			forbidOnNavLbl: "抖音作品统计行",
		},
		{
			name: "weibo_post_offline_open_in_parse",
			item: library.ItemMetadata{
				Version:                1,
				ItemKey:                "weibo:dynamic:5099000000000202",
				ID:                     "5099000000000202",
				RawID:                  "5099000000000202",
				Site:                   "weibo",
				Kind:                   "dynamic",
				Status:                 "partial",
				Title:                  "合成离线微博",
				Text:                   "合成离线微博正文",
				PubTs:                  1710001100,
				CachedAt:               "2026-12-15T10:05:00Z",
				URL:                    "https://weibo.com/100202/P00000202",
				Author:                 library.ItemAuthor{Site: "weibo", UID: "100202", Name: "合成微博博主"},
				SkipAutoRecheck:        true,
				SkipAutoRecheckVersion: library.SiteCacheStandardVersion("weibo", "dynamic"),
				IgnoredMissing:         []library.MissingRecord{{Item: "images/01.jpg", Reason: "原图失效"}},
			},
			wantParseSub: "weibo.com/100202/P00000202",
		},
		{
			name: "x_post_offline_single_open_in_parse",
			item: library.ItemMetadata{
				Version:                1,
				ItemKey:                "x:dynamic:1899000000000000203",
				ID:                     "1899000000000000203",
				RawID:                  "1899000000000000203",
				Site:                   "x",
				Kind:                   "dynamic",
				Status:                 "partial",
				Title:                  "合成离线 X 单帖",
				Text:                   "合成离线 X 单帖正文",
				PubTs:                  1710001200,
				CachedAt:               "2026-12-15T10:10:00Z",
				URL:                    "https://x.com/synth_x_203/status/1899000000000000203",
				Author:                 library.ItemAuthor{Site: "x", UID: "190203", UniqueID: "synth_x_203", Name: "合成 X 作者"},
				SkipAutoRecheck:        true,
				SkipAutoRecheckVersion: library.SiteCacheStandardVersion("x", "dynamic"),
				IgnoredMissing:         []library.MissingRecord{{Item: "video.mp4", Reason: "仅分段流"}},
			},
			wantParseSub: "x.com/synth_x_203/status/1899000000000000203",
		},
		{
			name: "x_post_offline_thread_open_in_parse",
			item: library.ItemMetadata{
				Version:                1,
				ItemKey:                "x:dynamic:1899000000000000204",
				ID:                     "1899000000000000204",
				RawID:                  "1899000000000000204",
				Site:                   "x",
				Kind:                   "dynamic",
				Status:                 "partial",
				Title:                  "合成离线 X 串首帖",
				Text:                   "合成离线 X 串首帖正文",
				PubTs:                  1710001300,
				CachedAt:               "2026-12-15T10:15:00Z",
				URL:                    "https://x.com/synth_x_204/status/1899000000000000204",
				Author:                 library.ItemAuthor{Site: "x", UID: "190204", UniqueID: "synth_x_204", Name: "合成 X 串作者"},
				Thread:                 []library.ItemThreadPart{{ID: "1899000000000000205", PubTs: 1710001360, Text: "合成串续帖"}},
				SkipAutoRecheck:        true,
				SkipAutoRecheckVersion: library.SiteCacheStandardVersion("x", "dynamic"),
				IgnoredMissing:         []library.MissingRecord{{Item: "media/02.jpg", Reason: "附件不可用"}},
			},
			wantParseSub: "x.com/synth_x_204/status/1899000000000000204",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, _, cleanup := newTestUIApp(t)
			defer cleanup()

			app.backend = &videoRouteNilDetailStub{BackendAPI: app.backend}
			app.OpenLibraryItemDetail(tc.item)
			if tc.extraSetup != nil {
				tc.extraSetup(app)
			}

			tt := newTestTester(app.View, 1280, 860)
			tt.Frame()

			if _, ok := tt.Find("离线缓存忽略与自动补全提示"); !ok {
				t.Fatalf("expected offline cache decision strip before navigation for %s", tc.name)
			}
			if tc.forbidOnNavLbl != "" {
				if _, ok := tt.Find(tc.forbidOnNavLbl); ok {
					t.Fatalf("did not expect %q on offline detail before navigation", tc.forbidOnNavLbl)
				}
			}

			if err := tt.Click("本机详情更多"); err != nil {
				t.Fatalf("open detail menu: %v", err)
			}
			tt.Frame()
			if err := tt.ChooseMenuItem("在解析页打开"); err != nil {
				t.Fatalf("choose 在解析页打开: %v", err)
			}
			if tc.forbidOnNavLbl != "" {
				if _, ok := tt.Find(tc.forbidOnNavLbl); ok {
					t.Fatalf("unexpected %q rendered mid-frame after CurrentLibraryDetail cleared", tc.forbidOnNavLbl)
				}
			}
			tt.Frame()

			if app.CurrentLibraryDetail != nil {
				t.Fatalf("CurrentLibraryDetail = %+v, want nil after navigating via 在解析页打开", app.CurrentLibraryDetail)
			}
			if !strings.Contains(app.ParsePageInput, tc.wantParseSub) {
				t.Fatalf("ParsePageInput = %q, want substring %q", app.ParsePageInput, tc.wantParseSub)
			}
			if _, ok := tt.Find("离线缓存忽略与自动补全提示"); ok {
				t.Fatal("offline cache decision strip must not remain after navigating away")
			}
		})
	}
}

func TestSnapshotAndIsSameLibraryDetailHelpers(t *testing.T) {
	t.Parallel()
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()

	if _, ok := app.snapshotLibraryDetail(); ok {
		t.Fatal("expected snapshotLibraryDetail=false when CurrentLibraryDetail is nil")
	}
	if _, ok := app.isSameLibraryDetail("weibo:dynamic:1"); ok {
		t.Fatal("expected isSameLibraryDetail=false when CurrentLibraryDetail is nil")
	}

	orig := library.ItemMetadata{ItemKey: "weibo:dynamic:1", Title: "原条目"}
	app.CurrentLibraryDetail = &orig
	snap, ok := app.snapshotLibraryDetail()
	if !ok || snap.ItemKey != orig.ItemKey || snap.Title != orig.Title {
		t.Fatalf("unexpected snapshot: ok=%v snap=%+v", ok, snap)
	}

	// Mutating CurrentLibraryDetail after snapshotting must not affect snap.
	other := library.ItemMetadata{ItemKey: "weibo:dynamic:2", Title: "另一条目"}
	app.CurrentLibraryDetail = &other
	if snap.ItemKey != "weibo:dynamic:1" {
		t.Fatalf("snapshot was aliased to CurrentLibraryDetail: %+v", snap)
	}
	if _, ok := app.isSameLibraryDetail("weibo:dynamic:1"); ok {
		t.Fatal("expected isSameLibraryDetail=false after CurrentLibraryDetail switched to another item")
	}
	cur, ok := app.isSameLibraryDetail("weibo:dynamic:2")
	if !ok || cur.Title != "另一条目" {
		t.Fatalf("expected isSameLibraryDetail=true for active item, got ok=%v cur=%+v", ok, cur)
	}

	app.CurrentLibraryDetail = nil
	if _, ok := app.isSameLibraryDetail("weibo:dynamic:2"); ok {
		t.Fatal("expected isSameLibraryDetail=false after clearing CurrentLibraryDetail")
	}
}
