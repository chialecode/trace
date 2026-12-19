package main

import (
	"context"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/ui"
)

// Watch-Later screenshot fixture (DEC-109): deterministic synthetic items,
// authors, disk stats, live caching tasks, and live verification banner served purely from memory.
type watchLaterFixture struct {
	enabled       bool
	items         []service.WatchLaterItemDTO
	authors       []service.WatchLaterAuthorDTO
	stats         service.WatchLaterStatsDTO
	syncStates    []service.WatchLaterSyncSiteState
	verifyStatus  service.WatchLaterVerifyStatusDTO
	authorCounts  map[string]service.WatchLaterAuthorCountDTO
	coverPaths    map[string]string
	tasksSnapshot service.WatchLaterTasksSnapshot
	taskDetails   map[string]*download.Task
}

func (b *screenshotBackend) ListWatchLater(filter service.WatchLaterListFilter) (service.WatchLaterListResult, error) {
	if !b.watchLater.enabled {
		return b.BackendAPI.ListWatchLater(filter)
	}
	var out []service.WatchLaterItemDTO
	for _, it := range b.watchLater.items {
		if filter.Site != "" && !strings.EqualFold(it.Site, filter.Site) {
			continue
		}
		if filter.AuthorUID != "" && it.AuthorUID != filter.AuthorUID {
			continue
		}
		switch filter.Group {
		case service.WatchLaterGroupRescued:
			if !it.RescuedOffline {
				continue
			}
		case service.WatchLaterGroupRemoved:
			if it.RemoteState != service.WatchLaterRemoteRemovedFromAccount {
				continue
			}
		case service.WatchLaterGroupCaching:
			if it.CacheState != service.WatchLaterCacheQueued &&
				it.CacheState != service.WatchLaterCacheDownloading &&
				it.CacheState != service.WatchLaterCachePartial &&
				it.CacheState != service.WatchLaterCacheFailed {
				continue
			}
		case service.WatchLaterGroupTodo:
			if it.InboxState == service.WatchLaterInboxDismissed || it.InboxState == service.WatchLaterInboxPromoted {
				continue
			}
		}
		out = append(out, it)
	}
	if filter.Limit > 0 && len(out) > filter.Limit {
		out = out[:filter.Limit]
	}
	return service.WatchLaterListResult{Items: out, Total: len(out), HasMore: false}, nil
}

func (b *screenshotBackend) ListWatchLaterAuthors(siteID string) ([]service.WatchLaterAuthorDTO, error) {
	if !b.watchLater.enabled {
		return b.BackendAPI.ListWatchLaterAuthors(siteID)
	}
	var out []service.WatchLaterAuthorDTO
	for _, a := range b.watchLater.authors {
		if siteID != "" && !strings.EqualFold(a.Site, siteID) {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func (b *screenshotBackend) GetWatchLaterItem(key string) (service.WatchLaterItemDTO, bool, error) {
	if !b.watchLater.enabled {
		return b.BackendAPI.GetWatchLaterItem(key)
	}
	for _, it := range b.watchLater.items {
		if it.ItemKey == key {
			return it, true, nil
		}
	}
	return service.WatchLaterItemDTO{}, false, nil
}

func (b *screenshotBackend) WatchLaterMediaPath(key, relPath string) (string, error) {
	if b.watchLater.enabled && b.watchLater.coverPaths != nil {
		if p, ok := b.watchLater.coverPaths[key+"::"+relPath]; ok && p != "" {
			return p, nil
		}
	}
	return b.BackendAPI.WatchLaterMediaPath(key, relPath)
}

func (b *screenshotBackend) WatchLaterStats() (service.WatchLaterStatsDTO, error) {
	if !b.watchLater.enabled {
		return b.BackendAPI.WatchLaterStats()
	}
	return b.watchLater.stats, nil
}

func (b *screenshotBackend) WatchLaterSyncStates() ([]service.WatchLaterSyncSiteState, error) {
	if !b.watchLater.enabled {
		return b.BackendAPI.WatchLaterSyncStates()
	}
	return append([]service.WatchLaterSyncSiteState(nil), b.watchLater.syncStates...), nil
}

func (b *screenshotBackend) WatchLaterVerifyStatus() service.WatchLaterVerifyStatusDTO {
	if !b.watchLater.enabled {
		return b.BackendAPI.WatchLaterVerifyStatus()
	}
	return b.watchLater.verifyStatus
}

func (b *screenshotBackend) CountWatchLaterByAuthor(siteID, authorUID string) (service.WatchLaterAuthorCountDTO, error) {
	if !b.watchLater.enabled {
		return b.BackendAPI.CountWatchLaterByAuthor(siteID, authorUID)
	}
	if dto, ok := b.watchLater.authorCounts[strings.ToLower(strings.TrimSpace(siteID))+":"+strings.TrimSpace(authorUID)]; ok {
		return dto, nil
	}
	return service.WatchLaterAuthorCountDTO{Site: siteID, AuthorUID: authorUID}, nil
}

func (b *screenshotBackend) PromoteWatchLaterItems(_ context.Context, keys []string, _ service.WatchLaterPromoteOptions) (service.WatchLaterPromoteResult, error) {
	if !b.watchLater.enabled {
		return b.BackendAPI.PromoteWatchLaterItems(context.Background(), keys, service.WatchLaterPromoteOptions{})
	}
	return service.WatchLaterPromoteResult{Promoted: len(keys), TotalBytes: 215 << 20}, nil
}

func (b *screenshotBackend) ListWatchLaterTasks(ctx context.Context) (service.WatchLaterTasksSnapshot, error) {
	if !b.watchLater.enabled {
		return b.BackendAPI.ListWatchLaterTasks(ctx)
	}
	return service.WatchLaterTasksSnapshot{
		Active:        append([]service.WatchLaterTaskEntry(nil), b.watchLater.tasksSnapshot.Active...),
		Failed:        append([]service.WatchLaterTaskEntry(nil), b.watchLater.tasksSnapshot.Failed...),
		SchedulerHint: b.watchLater.tasksSnapshot.SchedulerHint,
	}, nil
}

func (b *screenshotBackend) GetWatchLaterTaskDetail(ctx context.Context, taskID string) (*download.Task, error) {
	if !b.watchLater.enabled {
		return b.BackendAPI.GetWatchLaterTaskDetail(ctx, taskID)
	}
	if det, ok := b.watchLater.taskDetails[taskID]; ok && det != nil {
		cp := *det
		cp.Files = append([]download.TaskFileProgress(nil), det.Files...)
		cp.Attempts = append([]download.TaskAttempt(nil), det.Attempts...)
		return &cp, nil
	}
	return &download.Task{TaskID: taskID}, nil
}

func buildWatchLaterShotFixture(env *fixtureEnv) watchLaterFixture {
	now := time.Now().Unix()
	coverBili := ""
	coverDouyin := ""
	coverWeibo := ""
	if p, err := env.rawBackend.MediaPath(env.savedItem.ItemKey, "cover.png"); err == nil {
		coverBili = p
	}
	if p, err := env.rawBackend.MediaPath(env.savedDouyinVideo.ItemKey, "cover.png"); err == nil {
		coverDouyin = p
	}
	if p, err := env.rawBackend.MediaPath(env.savedWeiboPost.ItemKey, "cover.png"); err == nil {
		coverWeibo = p
	}
	if coverWeibo == "" {
		coverWeibo = coverBili
	}
	if coverDouyin == "" {
		coverDouyin = coverBili
	}

	items := []service.WatchLaterItemDTO{
		{
			ItemKey:        "bilibili:video:BV1wlRescue01",
			Site:           "bilibili",
			Kind:           "video",
			RawID:          "BV1wlRescue01",
			AuthorUID:      "91001",
			AuthorName:     "深空影像志",
			Title:          "【深度解析】现代桌面渲染管线与无损音视频封装实战",
			CanonicalURL:   "https://www.bilibili.com/video/BV1wlRescue01",
			MediaKind:      "video",
			CoverRel:       "cover.png",
			BookmarkedAt:   now - 2*3600,
			PubTs:          now - 18*3600,
			InboxState:     service.WatchLaterInboxInProgress,
			CacheState:     service.WatchLaterCacheCached,
			RemoteState:    service.WatchLaterRemoteUpstreamDeleted,
			RescuedOffline: true,
			ResumeSec:      412,
			DurationSec:    1340,
			Pinned:         true,
			Note:           "原视频已被下架，周末整理进媒体库永久归档",
			SizeBytes:      286 << 20,
			CachedItem: &library.ItemMetadata{
				ItemKey: "bilibili:video:BV1wlRescue01",
				Site:    "bilibili",
				Kind:    "video",
				Title:   "【深度解析】现代桌面渲染管线与无损音视频封装实战",
			},
		},
		{
			ItemKey:      "douyin:video:7395001122",
			Site:         "douyin",
			Kind:         "video",
			RawID:        "7395001122",
			AuthorUID:    "MS4wLjABAAAA_wl_creator_dy",
			AuthorName:   "城市建筑慢镜头",
			Title:        "雨夜霓虹延时摄影：手持微单 4K60 调色参数拆解",
			CanonicalURL: "https://www.douyin.com/video/7395001122",
			MediaKind:    "video",
			CoverRel:     "cover.png",
			BookmarkedAt: now - 5*3600,
			PubTs:        now - 24*3600,
			InboxState:   service.WatchLaterInboxUnread,
			CacheState:   service.WatchLaterCacheCached,
			RemoteState:  service.WatchLaterRemoteRemovedFromAccount,
			DurationSec:  195,
			SizeBytes:    94 << 20,
		},
		{
			ItemKey:       "weibo:dynamic:50988776611",
			Site:          "weibo",
			Kind:          "dynamic",
			RawID:         "50988776611",
			AuthorUID:     "62008811",
			AuthorName:    "胶片暗房笔记",
			Title:         "中画幅反转片扫描对比与无水印原图保存流程总结（9 图）",
			CanonicalURL:  "https://weibo.com/detail/50988776611",
			MediaKind:     "image",
			CoverRel:      "cover.png",
			BookmarkedAt:  now - 9*3600,
			PubTs:         now - 30*3600,
			InboxState:    service.WatchLaterInboxUnread,
			CacheState:    service.WatchLaterCacheLibraryRef,
			RemoteState:   service.WatchLaterRemoteActive,
			LibraryRefKey: env.savedWeiboPost.ItemKey,
		},
		{
			ItemKey:        "x:dynamic:1892200110022",
			Site:           "x",
			Kind:           "dynamic",
			RawID:          "1892200110022",
			AuthorUID:      "88442211",
			AuthorName:     "Systems Craft",
			AuthorUniqueID: "systems_craft",
			Title:          "SQLite WAL concurrency patterns for single-writer desktop apps",
			CanonicalURL:   "https://x.com/systems_craft/status/1892200110022",
			MediaKind:      "video",
			CoverRel:       "cover.png",
			BookmarkedAt:   now - 14*3600,
			InboxState:     service.WatchLaterInboxUnread,
			CacheState:     service.WatchLaterCacheDownloading,
			CacheProgress:  0.64,
			RemoteState:    service.WatchLaterRemoteActive,
			DurationSec:    480,
		},
		{
			ItemKey:      "bilibili:video:BV1wlRescue02",
			Site:         "bilibili",
			Kind:         "video",
			RawID:        "BV1wlRescue02",
			AuthorUID:    "91001",
			AuthorName:   "深空影像志",
			Title:        "AV1 vs HEVC 4K60 编码码率与观感对比测试",
			CanonicalURL: "https://www.bilibili.com/video/BV1wlRescue02",
			MediaKind:    "video",
			CoverRel:     "cover.png",
			BookmarkedAt: now - 20*3600,
			InboxState:   service.WatchLaterInboxInProgress,
			CacheState:   service.WatchLaterCacheCached,
			RemoteState:  service.WatchLaterRemoteActive,
			ResumeSec:    240,
			DurationSec:  765,
			SizeBytes:    192 << 20,
		},
		{
			ItemKey:      "bilibili:video:BV1wlRescue03",
			Site:         "bilibili",
			Kind:         "video",
			RawID:        "BV1wlRescue03",
			AuthorUID:    "91001",
			AuthorName:   "深空影像志",
			Title:        "HDR 色彩管理入门：从 Rec.709 到 PQ 曲线",
			CanonicalURL: "https://www.bilibili.com/video/BV1wlRescue03",
			MediaKind:    "video",
			CoverRel:     "cover.png",
			BookmarkedAt: now - 36*3600,
			InboxState:   service.WatchLaterInboxUnread,
			CacheState:   service.WatchLaterCacheCached,
			RemoteState:  service.WatchLaterRemoteActive,
			DurationSec:  540,
			SizeBytes:    134 << 20,
		},
	}

	authors := []service.WatchLaterAuthorDTO{
		{
			Site:               "bilibili",
			AuthorUID:          "91001",
			AuthorName:         "深空影像志",
			TotalCount:         4,
			CachedCount:        4,
			RescuedCount:       1,
			TotalBytes:         612 << 20,
			LatestBookmarkedAt: now - 2*3600,
		},
		{
			Site:               "douyin",
			AuthorUID:          "MS4wLjABAAAA_wl_creator_dy",
			AuthorName:         "城市建筑慢镜头",
			TotalCount:         3,
			CachedCount:        3,
			RescuedCount:       0,
			TotalBytes:         248 << 20,
			LatestBookmarkedAt: now - 5*3600,
		},
		{
			Site:               "x",
			AuthorUID:          "88442211",
			AuthorName:         "Systems Craft",
			AuthorUniqueID:     "systems_craft",
			TotalCount:         2,
			CachedCount:        1,
			RescuedCount:       0,
			TotalBytes:         42 << 20,
			LatestBookmarkedAt: now - 14*3600,
		},
	}

	return watchLaterFixture{
		enabled: true,
		items:   items,
		authors: authors,
		stats: service.WatchLaterStatsDTO{
			TotalActive:             6,
			TodoCount:               6,
			DoneCount:               0,
			RescuedOrphanCount:      1,
			RemovedFromAccountCount: 1,
			CachingCount:            2,
			FailedCount:             1,
			LibraryRefCount:         1,
			TotalBytes:              902 << 20,
			SoftLimitGB:             20,
			Dir:                     "",
		},
		tasksSnapshot: service.WatchLaterTasksSnapshot{
			Active: []service.WatchLaterTaskEntry{
				{
					TaskID:      "dl-wl-shot-1",
					ItemKey:     "bilibili:video:BV1wlRescue01",
					Site:        "bilibili",
					Kind:        "video",
					RawID:       "BV1wlRescue01",
					Title:       "【深度解析】现代桌面渲染管线与无损音视频封装实战",
					AuthorUID:   "91001",
					AuthorName:  "深空影像志",
					CoverPath:   "cover.png",
					URL:         "https://www.bilibili.com/video/BV1wlRescue01",
					Source:      "auto",
					Status:      "running",
					Progress:    0.42,
					Bytes:       128 << 20,
					TotalBytes:  304 << 20,
					SpeedBps:    4_404_019,
					PhaseHint:   "分片 120/616",
					QualityHint: "4K HEVC + FLAC",
				},
				{
					TaskID:      "dl-wl-shot-2",
					ItemKey:     "douyin:video:7395001122",
					Site:        "douyin",
					Kind:        "video",
					RawID:       "7395001122",
					Title:       "雨夜霓虹延时摄影：手持微单 4K60 调色参数拆解",
					AuthorUID:   "MS4wLjABAAAA_wl_creator_dy",
					AuthorName:  "城市建筑慢镜头",
					CoverPath:   "cover.png",
					URL:         "https://www.douyin.com/video/7395001122",
					Source:      "auto",
					Status:      "paused",
					PauseReason: "network",
					Progress:    0.28,
					Bytes:       26 << 20,
					TotalBytes:  94 << 20,
				},
			},
			Failed: []service.WatchLaterTaskEntry{
				{
					TaskID:       "dl-wl-shot-3",
					ItemKey:      "x:dynamic:1892200110022",
					Site:         "x",
					Kind:         "dynamic",
					RawID:        "1892200110022",
					Title:        "SQLite WAL concurrency patterns for single-writer desktop apps",
					AuthorUID:    "88442211",
					AuthorName:   "Systems Craft",
					CoverPath:    "cover.png",
					URL:          "https://x.com/systems_craft/status/1892200110022",
					Status:       "failed",
					Progress:     0.18,
					Bytes:        12 << 20,
					TotalBytes:   66 << 20,
					ErrorMessage: "源站返回 HTTP 429 限流，已停止重试以避免触发风控，可稍后手动重试",
				},
			},
			SchedulerHint: "抖音正在录制直播，这些站点的稍后再看自动缓存已让步，结束后自动继续；其他站点照常缓存",
		},
		taskDetails: map[string]*download.Task{
			"dl-wl-shot-1": {
				TaskID:          "dl-wl-shot-1",
				Site:            "bilibili",
				Kind:            "video",
				Status:          "running",
				Progress:        0.42,
				BytesDownloaded: 128 << 20,
				TotalBytes:      304 << 20,
				SpeedBps:        4_404_019,
				PhaseHint:       "分片 120/616",
				Files: []download.TaskFileProgress{
					{Role: "cover", Path: "cover.png", Status: "completed", DownloadedBytes: 312 << 10, TotalBytes: 312 << 10},
					{Role: "video_stream", Path: "video.m4s", Status: "downloading", DownloadedBytes: 120 << 20, TotalBytes: 280 << 20, SpeedBps: 4_404_019},
					{Role: "audio_stream", Path: "audio.m4s", Status: "waiting", DownloadedBytes: 0, TotalBytes: 24 << 20},
				},
			},
		},
		verifyStatus: service.WatchLaterVerifyStatusDTO{
			TaskID:              "wl_verify_shot_1",
			State:               service.WatchLaterVerifyRunning,
			Checked:             5,
			Total:               12,
			Pending:             7,
			CurrentSite:         "bilibili",
			CurrentTitle:        "【深度解析】现代桌面渲染管线与无损音视频封装实战",
			RemovedFromAccount:  3,
			UpstreamDeleted:     1,
			UpstreamUnavailable: 1,
		},
		authorCounts: map[string]service.WatchLaterAuthorCountDTO{
			"bilibili:91001": {
				Site:         "bilibili",
				AuthorUID:    "91001",
				TotalCount:   4,
				CachedCount:  4,
				RescuedCount: 1,
				TotalBytes:   612 << 20,
			},
		},
		coverPaths: map[string]string{
			"bilibili:video:BV1wlRescue01::cover.png": coverBili,
			"bilibili:video:BV1wlRescue02::cover.png": coverDouyin,
			"bilibili:video:BV1wlRescue03::cover.png": coverWeibo,
			"douyin:video:7395001122::cover.png":      coverDouyin,
			"weibo:dynamic:50988776611::cover.png":    coverWeibo,
			"x:dynamic:1892200110022::cover.png":      coverBili,
		},
	}
}

func watchLaterShotScenes(env *fixtureEnv, app *ui.App) []sceneSpec {
	fb := env.backend
	return []sceneSpec{
		{
			Name: "watchlater-time",
			Setup: func() {
				fb.watchLater = buildWatchLaterShotFixture(env)
				app.WatchLater.ViewMode = ui.WatchLaterViewTime
				app.WatchLater.Group = service.WatchLaterGroupTodo
				app.WatchLater.SiteFilter = "all"
				app.WatchLater.Sort = "bookmarked_desc"
				app.WatchLater.SearchInput = ""
				app.WatchLater.CommittedQuery = ""
				app.WatchLater.AuthorFilter = ""
				app.WatchLater.OrphanDelete.Open = false
				app.Navigate(ui.RouteWatchLater)
			},
			RequiredLabels: []string{
				"稍后再看",
				"同步最新状态",
				"稍后再看添加链接",
				"稍后再看逐条核验横幅",
				"暂停逐条核验",
				"取消逐条核验",
				"稍后再看孤本标记：bilibili:video:BV1wlRescue01",
				"稍后再看条目列表",
			},
			PanelRequiredLabels: []string{
				"稍后再看分组：待整理",
				"稍后再看分组：仅本地可用",
				"稍后再看分组：账号已取消收藏",
				"稍后再看分组：缓存中 / 失败",
				"稍后再看切换：按作者",
				"稍后再看切换：时间线",
				"稍后再看占用空间",
			},
			NarrowRequiredLabels: []string{
				"稍后再看窄窗筛选区",
				"稍后再看分组：仅本地可用",
				"稍后再看切换：按作者",
				"稍后再看切换：时间线",
			},
			ForbiddenLabels: []string{
				"稍后再看分组：已看完",
				"清理已看完",
				"清理账号已取消收藏",
				"账号已取消收藏操作栏",
				"一键清理账号已取消收藏",
				"稍后再看视图切换",
				"稍后再看窄窗：按作者聚合",
				"稍后再看侧栏：按作者聚合",
			},
			RequiredTexts: []string{
				"正在逐条核验失效状态 (5/12)",
				"源站已失效 · 仅本地可用",
				"账号已取消收藏",
				"已在媒体库",
			},
			ForbiddenTexts: []string{
				"已看完",
				"清理已看完",
				"一键清理账号已取消收藏",
			},
		},
		{
			Name: "watchlater-removed",
			Setup: func() {
				fb.watchLater = buildWatchLaterShotFixture(env)
				fb.watchLater.verifyStatus = service.WatchLaterVerifyStatusDTO{State: service.WatchLaterVerifyIdle}
				app.WatchLater.ViewMode = ui.WatchLaterViewTime
				app.WatchLater.Group = service.WatchLaterGroupRemoved
				app.WatchLater.SiteFilter = "all"
				app.WatchLater.Sort = "bookmarked_desc"
				app.WatchLater.SearchInput = ""
				app.WatchLater.CommittedQuery = ""
				app.WatchLater.AuthorFilter = ""
				app.WatchLater.OrphanDelete.Open = false
				app.Navigate(ui.RouteWatchLater)
			},
			RequiredLabels: []string{
				"稍后再看",
				"同步最新状态",
				"账号已取消收藏操作栏",
				"一键清理账号已取消收藏",
				"稍后再看条目列表",
			},
			PanelRequiredLabels: []string{
				"稍后再看分组：待整理",
				"稍后再看分组：仅本地可用",
				"稍后再看分组：账号已取消收藏",
				"稍后再看分组：缓存中 / 失败",
				"稍后再看切换：按作者",
				"稍后再看切换：时间线",
				"稍后再看占用空间",
			},
			NarrowRequiredLabels: []string{
				"稍后再看窄窗筛选区",
				"稍后再看切换：按作者",
				"稍后再看切换：时间线",
				"账号已取消收藏操作栏",
				"一键清理账号已取消收藏",
			},
			ForbiddenLabels: []string{
				"稍后再看分组：已看完",
				"清理已看完",
				"清理账号已取消收藏",
				"稍后再看视图切换",
				"稍后再看窄窗：按作者聚合",
				"稍后再看侧栏：按作者聚合",
			},
			RequiredTexts: []string{
				"一键清理账号已取消收藏",
				"账号已取消收藏",
				"雨夜霓虹延时摄影",
			},
			ForbiddenTexts: []string{
				"已看完",
				"清理已看完",
			},
		},
		{
			Name: "watchlater-caching",
			Setup: func() {
				fb.watchLater = buildWatchLaterShotFixture(env)
				fb.watchLater.verifyStatus = service.WatchLaterVerifyStatusDTO{State: service.WatchLaterVerifyIdle}
				app.WatchLater.ViewMode = ui.WatchLaterViewTime
				app.WatchLater.Group = service.WatchLaterGroupCaching
				app.WatchLater.SiteFilter = "all"
				app.WatchLater.AuthorFilter = ""
				app.WatchLater.ExpandedTaskID = ""
				app.WatchLater.TaskDetailID = ""
				app.WatchLater.TaskDetail = nil
				app.WatchLater.OrphanDelete.Open = false
				app.Navigate(ui.RouteWatchLater)
			},
			RequiredLabels: []string{
				"稍后再看",
				"稍后再看缓存进度视图",
				"稍后再看缓存进度汇总栏",
				"稍后再看调度让步提示",
				"全部重试失败的稍后再看",
				"刷新稍后再看缓存进度",
				"稍后再看正在缓存分组标题",
				"稍后再看失败分组标题",
				"稍后再看活跃任务卡片：dl-wl-shot-1",
				"稍后再看活跃任务卡片：dl-wl-shot-2",
				"稍后再看失败任务卡片：dl-wl-shot-3",
				"稍后再看缓存进度列表",
			},
			PanelRequiredLabels: []string{
				"稍后再看分组：待整理",
				"稍后再看分组：缓存中 / 失败",
				"稍后再看切换：按作者",
				"稍后再看切换：时间线",
				"稍后再看占用空间",
			},
			NarrowRequiredLabels: []string{
				"稍后再看窄窗筛选区",
				"稍后再看切换：按作者",
				"稍后再看切换：时间线",
			},
			ForbiddenLabels: []string{
				"稍后再看工具栏",
				"稍后再看视图切换",
				"稍后再看窄窗：按作者聚合",
				"稍后再看侧栏：按作者聚合",
				"稍后再看排序",
				"稍后再看时长筛选",
				"稍后再看类型筛选",
				"稍后再看搜索框",
				"稍后再看条目列表",
			},
			RequiredTexts: []string{
				"下载中 1 · 排队中 0 · 已暂停 1 · 失败/部分完成 1",
				"抖音正在录制直播，这些站点的稍后再看自动缓存已让步",
				"42% · 128 MB / 304 MB · 4.2 MB/s · 分片 120/616",
				"已暂停",
				"源站返回 HTTP 429 限流",
				"全部重试失败 (1)",
			},
		},
		{
			Name: "watchlater-authors",
			Setup: func() {
				fb.watchLater = buildWatchLaterShotFixture(env)
				fb.watchLater.verifyStatus = service.WatchLaterVerifyStatusDTO{State: service.WatchLaterVerifyIdle}
				app.WatchLater.ViewMode = ui.WatchLaterViewAuthors
				app.WatchLater.SiteFilter = "all"
				app.WatchLater.AuthorFilter = ""
				app.WatchLater.OrphanDelete.Open = false
				app.Navigate(ui.RouteWatchLater)
			},
			RequiredLabels: []string{
				"稍后再看作者聚合列表",
				"稍后再看作者卡片：bilibili:91001",
				"查看作者主页：bilibili:91001",
				"订阅并转入作者：bilibili:91001",
				"清空该作者：bilibili:91001",
			},
			PanelRequiredLabels: []string{
				"稍后再看侧栏作者：bilibili:91001",
				"稍后再看切换：按作者",
				"稍后再看切换：时间线",
			},
			NarrowRequiredLabels: []string{
				"稍后再看切换：按作者",
				"稍后再看切换：时间线",
			},
			ForbiddenLabels: []string{
				"稍后再看视图切换",
				"稍后再看窄窗：按作者聚合",
				"稍后再看侧栏：按作者聚合",
			},
			RequiredTexts: []string{
				"深空影像志",
				"1 条仅本地可用",
				"订阅并转入全部 4 条",
				"查看作者主页",
				"清空该作者",
			},
		},
		{
			Name: "watchlater-orphan-delete",
			Setup: func() {
				fb.watchLater = buildWatchLaterShotFixture(env)
				fb.watchLater.verifyStatus = service.WatchLaterVerifyStatusDTO{State: service.WatchLaterVerifyIdle}
				app.WatchLater.ViewMode = ui.WatchLaterViewTime
				app.WatchLater.Group = service.WatchLaterGroupRescued
				app.WatchLater.SiteFilter = "all"
				app.Navigate(ui.RouteWatchLater)
				app.WatchLater.OrphanDelete = ui.WatchLaterOrphanDeleteState{
					Open:    true,
					Items:   []service.WatchLaterItemDTO{fb.watchLater.items[0]},
					AllKeys: []string{fb.watchLater.items[0].ItemKey},
				}
			},
			RequiredLabels: []string{
				"孤本保护删除弹窗",
				"孤本转入媒体库永久归档",
				"确认永久删除孤本",
				"取消孤本删除",
			},
			RequiredTexts: []string{
				"转入媒体库永久归档",
				"确认永久删除且无法重下",
			},
		},
		{
			Name: "subscribe-picker-watchlater",
			Setup: func() {
				fb.watchLater = buildWatchLaterShotFixture(env)
				app.Navigate(ui.RouteWatchLater)
				app.OpenSubscribePicker(subscription.AccountRef{
					Site: "bilibili",
					UID:  "91001",
					Name: "深空影像志",
				})
			},
			RequiredLabels: []string{
				"加入订阅对话框",
				"加入订阅稍后再看转入区",
				"加入订阅同时导入稍后再看复选框",
				"新建订阅",
			},
			RequiredTexts: []string{
				"同时导入稍后再看中该作者的 4 条已缓存内容（免重下，约 612 MB）",
				"含 1 条源站已失效的本机孤本",
			},
		},
		{
			Name: "settings-watchlater",
			Setup: func() {
				fb.watchLater = buildWatchLaterShotFixture(env)
				app.Navigate(ui.RouteSettings)
				app.SettingsCategory = "watchlater"
			},
			RequiredLabels: []string{
				"开关稍后再看后台同步",
				"稍后再看开关哔哩哔哩",
				"稍后再看开关抖音",
				"稍后再看开关微博",
				"稍后再看开关X",
				"选择稍后再看同步间隔",
				"选择稍后再看软上限",
				"稍后再看缓存目录输入框",
			},
			ForbiddenLabels: []string{
				"开关90%自动标为已看完",
			},
			ForbiddenTexts: []string{
				"自动标为已看完",
			},
		},
	}
}
