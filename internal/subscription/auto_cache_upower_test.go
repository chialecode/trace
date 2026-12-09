package subscription

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/settings"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/storage"
)

func TestAutoCacheSkipsUpowerLockedAndOnlyFansBlockedWithoutRetry(t *testing.T) {
	t.Parallel()
	var step atomic.Int32
	var viewCalls atomic.Int32
	var playurlCalls atomic.Int32
	var dynDetailCalls atomic.Int32

	client := &fakeBiliClient{
		authed:         true,
		allowLocalhost: true,
		userVideos: func(_ context.Context, _ int64, _, _ int, _, _ string, _ ...int) (site.UserVideosPage, error) {
			if step.Load() == 1 {
				return site.UserVideosPage{
					Total: 1,
					Items: []site.UserVideoItem{
						{BVID: "BV1base000001", AID: 1, Title: "Baseline", PubTs: 1700000100},
					},
				}, nil
			}
			return site.UserVideosPage{
				Total: 2,
				Items: []site.UserVideoItem{
					{BVID: "BV1upLock0001", AID: 2, Title: "充电专属视频", PubTs: 1700000500},
					{BVID: "BV1base000001", AID: 1, Title: "Baseline", PubTs: 1700000100},
				},
			}, nil
		},
		userDynamics: func(_ context.Context, _ int64, _ string) (site.UserDynamicsPage, error) {
			if step.Load() == 1 {
				return site.UserDynamicsPage{
					Items: []site.DynamicItem{
						{
							ID:           "10000001",
							Type:         "DYNAMIC_TYPE_WORD",
							Text:         "基线动态",
							PubTs:        1700000100,
							CanonicalURL: "https://t.bilibili.com/10000001",
							Author:       site.AuthorInfo{Mid: 1002, Name: "UP1002"},
						},
					},
				}, nil
			}
			return site.UserDynamicsPage{
				Items: []site.DynamicItem{
					{
						ID:           "10000002",
						Type:         "DYNAMIC_TYPE_DRAW",
						Text:         "充电专属图文动态",
						PubTs:        1700000600,
						CanonicalURL: "https://t.bilibili.com/10000002",
						Author:       site.AuthorInfo{Mid: 1002, Name: "UP1002"},
						IsOnlyFans:   true,
						Blocked:      true,
						BlockedHint:  "成为充电会员后查看",
					},
					{
						ID:           "10000001",
						Type:         "DYNAMIC_TYPE_WORD",
						Text:         "基线动态",
						PubTs:        1700000100,
						CanonicalURL: "https://t.bilibili.com/10000001",
						Author:       site.AuthorInfo{Mid: 1002, Name: "UP1002"},
					},
				},
			}, nil
		},
		videoDetail: func(_ context.Context, bvid string) (site.VideoDetail, error) {
			viewCalls.Add(1)
			return site.VideoDetail{
				BVID:              bvid,
				AID:               2,
				Title:             "充电专属视频",
				CanonicalURL:      "https://www.bilibili.com/video/" + bvid,
				IsUpowerExclusive: true,
				IsUpowerPlay:      false,
				Author:            site.AuthorInfo{Mid: 1001, Name: "UP1001"},
				Pages:             []site.VideoPage{{CID: 2001, Page: 1, Title: "P1", Duration: 60}},
			}, nil
		},
		playURL: func(_ context.Context, _ string, _ int64, _ site.PlaySelectionOptions) (site.PlayPlan, error) {
			playurlCalls.Add(1)
			t.Errorf("unexpected playurl request for locked upower video in auto-cache")
			return site.PlayPlan{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindForbidden}
		},
		dynamicDetail: func(_ context.Context, _ string) (site.DynamicItem, error) {
			dynDetailCalls.Add(1)
			t.Errorf("unexpected dynamic detail request for blocked onlyfans snapshot")
			return site.DynamicItem{}, &site.Error{Site: site.Bilibili, Kind: site.ErrKindForbidden}
		},
	}

	tmp := t.TempDir()
	db, _, _, err := storage.OpenSQLite(filepath.Join(tmp, "library.db"))
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cacheDir := filepath.Join(tmp, "cache")
	lib, err := library.Open(db, cacheDir)
	if err != nil {
		t.Fatalf("library.Open: %v", err)
	}

	dlMgr, err := download.NewManager(db, lib, client, settings.Default(cacheDir).Download, nil)
	if err != nil {
		t.Fatalf("download.NewManager: %v", err)
	}
	subCfg := settings.Default(cacheDir).Subscription
	subCfg.AutoCacheScope = "both"
	mgr, err := NewManager(db, lib, dlMgr, client, subCfg, nil)
	if err != nil {
		t.Fatalf("subscription.NewManager: %v", err)
	}
	mgr.SetAccountInterval(0)

	if _, err := mgr.Upsert(Subscription{Mid: 1001, Uname: "UP1001", Enabled: true, Scope: "video", AutoCache: "video"}); err != nil {
		t.Fatalf("Upsert video sub: %v", err)
	}
	if _, err := mgr.Upsert(Subscription{Mid: 1002, Uname: "UP1002", Enabled: true, Scope: "dynamic", AutoCache: "dynamic"}); err != nil {
		t.Fatalf("Upsert dynamic sub: %v", err)
	}

	ctx := context.Background()
	step.Store(1)
	if _, err := mgr.CheckNow(ctx, 0); err != nil {
		t.Fatalf("CheckNow baseline: %v", err)
	}

	// Second check detects the locked upower video and blocked onlyfans dynamic.
	step.Store(2)
	sum2, err := mgr.CheckNow(ctx, 0)
	if err != nil {
		t.Fatalf("CheckNow incremental: %v", err)
	}
	if sum2.AutoCacheTasks != 0 {
		t.Fatalf("expected 0 auto-cache tasks created for locked items, got %+v", sum2)
	}
	if playurlCalls.Load() != 0 || dynDetailCalls.Load() != 0 {
		t.Fatalf("expected 0 playurl and 0 dynamic detail calls, got playurl=%d detail=%d", playurlCalls.Load(), dynDetailCalls.Load())
	}
	if viewCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 view call for upower check, got %d", viewCalls.Load())
	}

	// Verify both items were marked "forbidden" so subsequent auto-cache evaluations do not retry them.
	created, backlog, err := mgr.evaluateAutoCacheRulesForSites(ctx, nil)
	if err != nil {
		t.Fatalf("re-evaluate auto-cache: %v", err)
	}
	if created != 0 || backlog != 0 {
		t.Fatalf("expected 0 created and 0 backlog on re-eval, got created=%d backlog=%d", created, backlog)
	}
	if viewCalls.Load() != 1 {
		t.Fatalf("expected locked upower video not to be retried on re-eval, got viewCalls=%d", viewCalls.Load())
	}
}
