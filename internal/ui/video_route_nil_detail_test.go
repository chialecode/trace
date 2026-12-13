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

type videoRouteNilDetailStub struct {
	service.BackendAPI
	mu     sync.Mutex
	opened []string
}

func (b *videoRouteNilDetailStub) OpenLink(_ context.Context, input string) (*service.OpenLinkResult, error) {
	b.mu.Lock()
	b.opened = append(b.opened, input)
	b.mu.Unlock()
	if strings.Contains(input, "douyin.com") {
		return &service.OpenLinkResult{
			Site:       "douyin",
			DouyinUser: &service.DouyinUserView{SecUID: "MS4w_synth_dy", Nickname: "合成抖音主播"},
		}, nil
	}
	return &service.OpenLinkResult{
		Site:   "bilibili",
		Target: bilibili.ResolveTarget{Kind: "user", Mid: 1001},
		User:   &bilibili.UserSpace{Mid: 1001, Name: "合成主播"},
	}, nil
}

func (b *videoRouteNilDetailStub) openedInputs() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.opened...)
}

func TestRenderVideoRouteNilCurrentLibraryDetailAfterCardNavigation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		item         library.ItemMetadata
		wantParseSub string
	}{
		{
			name: "bilibili_live_offline_open_in_parse",
			item: library.ItemMetadata{
				Version:                1,
				ItemKey:                "bilibili:live:900101",
				ID:                     "900101",
				RawID:                  "900101",
				Site:                   "bilibili",
				Kind:                   "live",
				Status:                 "partial",
				Title:                  "合成哔哩哔哩直播录像",
				PubTs:                  1710000100,
				CachedAt:               "2026-12-12T10:00:00Z",
				URL:                    "https://live.bilibili.com/900101",
				Author:                 library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成主播A"},
				Live:                   &library.LiveRecordingInfo{RoomID: 900101, QualityName: "原画", Codec: "avc"},
				Media:                  []library.MediaFile{{Role: "live_segment", Path: "part-001.mp4", Duration: 120}},
				SkipAutoRecheck:        true,
				SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "live"),
				IgnoredMissing:         []library.MissingRecord{{Item: "part-002.mp4", Reason: "直播中断"}},
			},
			wantParseSub: "live.bilibili.com/900101",
		},
		{
			name: "douyin_live_offline_open_in_parse",
			item: library.ItemMetadata{
				Version:        1,
				ItemKey:        "douyin:live:700202",
				ID:             "700202",
				RawID:          "700202",
				Site:           "douyin",
				Kind:           "live",
				Status:         "complete",
				Title:          "合成抖音直播录像",
				PubTs:          1710000200,
				CachedAt:       "2026-12-12T10:05:00Z",
				URL:            "https://live.douyin.com/700202",
				Author:         library.ItemAuthor{Site: "douyin", UID: "MS4w_synth_dy", Name: "合成抖音主播"},
				Live:           &library.LiveRecordingInfo{RoomIDStr: "700202", WebRID: "700202", QualityName: "原画"},
				Media:          []library.MediaFile{{Role: "live_segment", Path: "part-001.mp4", Duration: 90}},
				IgnoredMissing: []library.MissingRecord{{Item: "part-002.mp4", Reason: "网络中断"}},
			},
			wantParseSub: "live.douyin.com/700202",
		},
		{
			name: "bilibili_dynamic_offline_open_in_parse",
			item: library.ItemMetadata{
				Version:                1,
				ItemKey:                "bilibili:dynamic:88001122",
				ID:                     "88001122",
				RawID:                  "88001122",
				Site:                   "bilibili",
				Kind:                   "dynamic",
				Status:                 "partial",
				Title:                  "合成动态标题",
				Text:                   "合成动态正文",
				PubTs:                  1710000300,
				CachedAt:               "2026-12-12T10:10:00Z",
				URL:                    "https://t.bilibili.com/88001122",
				Author:                 library.ItemAuthor{Site: "bilibili", Mid: 1002, UID: "1002", Name: "合成UP主B"},
				SkipAutoRecheck:        true,
				SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "dynamic"),
			},
			wantParseSub: "t.bilibili.com/88001122",
		},
		{
			name: "bilibili_video_offline_open_in_parse",
			item: library.ItemMetadata{
				Version:                1,
				ItemKey:                "bilibili:video:BV1xx411c7mD",
				ID:                     "BV1xx411c7mD",
				RawID:                  "BV1xx411c7mD",
				Site:                   "bilibili",
				Kind:                   "video",
				Status:                 "partial",
				Title:                  "合成离线视频详情",
				Desc:                   "合成离线视频简介",
				PubTs:                  1710000350,
				CachedAt:               "2026-12-12T10:12:00Z",
				URL:                    "https://www.bilibili.com/video/BV1xx411c7mD",
				Author:                 library.ItemAuthor{Site: "bilibili", Mid: 1003, UID: "1003", Name: "合成UP主C"},
				Parts:                  []library.VideoPartRecord{{Page: 1, Title: "P1", File: "P01.mp4", Duration: 0}},
				SkipAutoRecheck:        true,
				SkipAutoRecheckVersion: library.SiteCacheStandardVersion("bilibili", "video"),
			},
			wantParseSub: "bilibili.com/video/BV1xx411c7mD",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, _, cleanup := newTestUIApp(t)
			defer cleanup()

			stub := &videoRouteNilDetailStub{BackendAPI: app.backend}
			app.backend = stub

			app.OpenLibraryItemDetail(tc.item)
			tt := newTestTester(app.View, 1280, 860)
			tt.Frame()

			// While staying on /library/item, the offline cache decision strip renders normally.
			if _, ok := tt.Find("离线缓存忽略与自动补全提示"); !ok {
				t.Fatalf("expected offline cache decision strip before navigation for %s", tc.name)
			}

			// Clicking "在解析页打开" inside renderPostCard -> renderLibraryItemMoreMenu calls
			// openInParseFromLibrary -> Navigate(RouteParse), which clears CurrentLibraryDetail mid-frame.
			// renderVideoRoute must NOT panic dereferencing *a.CurrentLibraryDetail afterward.
			if err := tt.Click("本机详情更多"); err != nil {
				t.Fatalf("open detail menu: %v", err)
			}
			tt.Frame()
			if err := tt.ChooseMenuItem("在解析页打开"); err != nil {
				t.Fatalf("choose 在解析页打开: %v", err)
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

func TestRenderVideoRouteNilCurrentLibraryDetailAfterAuthorClick(t *testing.T) {
	t.Parallel()

	for _, kind := range []string{"live", "dynamic"} {
		kind := kind
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			app, _, cleanup := newTestUIApp(t)
			defer cleanup()

			stub := &videoRouteNilDetailStub{BackendAPI: app.backend}
			app.backend = stub

			item := library.ItemMetadata{
				Version:         1,
				ItemKey:         "bilibili:" + kind + ":770011",
				ID:              "770011",
				RawID:           "770011",
				Site:            "bilibili",
				Kind:            kind,
				Status:          "complete",
				Title:           "合成条目",
				Text:            "合成正文",
				PubTs:           1710000400,
				CachedAt:        "2026-12-12T10:15:00Z",
				Author:          library.ItemAuthor{Site: "bilibili", Mid: 1001, UID: "1001", Name: "合成作者头像点击"},
				Live:            &library.LiveRecordingInfo{RoomID: 770011},
				SkipAutoRecheck: true,
			}
			// Simulate RouteVideo with CurrentLibraryDetail set so renderPostCard's author
			// button invokes OpenUser and clears a.CurrentLibraryDetail in the middle of the frame.
			app.CurrentRoute = RouteVideo
			cp := item
			app.CurrentLibraryDetail = &cp

			tt := newTestTester(app.View, 1280, 860)
			tt.Frame()
			if err := tt.Click("合成作者头像点击"); err != nil {
				t.Fatalf("click author name: %v", err)
			}
			tt.Frame()

			if app.CurrentLibraryDetail != nil {
				t.Fatalf("CurrentLibraryDetail = %+v, want nil after author navigation", app.CurrentLibraryDetail)
			}
			if app.CurrentRoute != RouteUser {
				t.Fatalf("CurrentRoute = %q, want %q", app.CurrentRoute, RouteUser)
			}
			if len(stub.openedInputs()) == 0 {
				t.Fatal("expected OpenLink to be triggered when clicking author")
			}
		})
	}
}
