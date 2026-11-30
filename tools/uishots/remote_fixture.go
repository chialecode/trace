package main

import (
	"context"
	"time"

	"github.com/chialecode/trace/internal/library"
	"github.com/chialecode/trace/internal/remote"
	"github.com/chialecode/trace/internal/service"
	"github.com/chialecode/trace/internal/subscription"
	"github.com/chialecode/trace/internal/transfer"
	"github.com/chialecode/trace/internal/ui"
)

// 设置 › 远程, 导入导出 and 导入订阅 screenshot fixtures: a synthetic remote
// and synthetic scans answered from memory; nothing connects anywhere.

type remoteFixture struct {
	conn         *service.RemoteConnectionInfo
	view         *service.RemoteView
	err          error
	jobs         []service.TransferJob
	plan         *transfer.Plan
	planJob      string
	localPlan    *service.LocalBilibiliScanPlan
	localPlanJob string
}

func (b *screenshotBackend) RemoteConnection() (service.RemoteConnectionInfo, bool) {
	if b.remote.conn != nil {
		return *b.remote.conn, true
	}
	return service.RemoteConnectionInfo{}, false
}

func (b *screenshotBackend) RemoteStatus(context.Context) (service.RemoteView, error) {
	if b.remote.err != nil {
		return service.RemoteView{}, b.remote.err
	}
	if b.remote.view != nil {
		return *b.remote.view, nil
	}
	return service.RemoteView{}, service.ErrNoRemote
}

func (b *screenshotBackend) TransferJobs() []service.TransferJob {
	return append([]service.TransferJob(nil), b.remote.jobs...)
}

func (b *screenshotBackend) ImportPlan(jobID string) (transfer.Plan, bool) {
	if b.remote.plan != nil && jobID == b.remote.planJob {
		return *b.remote.plan, true
	}
	return transfer.Plan{}, false
}

func (b *screenshotBackend) LocalBilibiliScanPlan(jobID string) (service.LocalBilibiliScanPlan, bool) {
	if b.remote.localPlan != nil && jobID == b.remote.localPlanJob {
		return *b.remote.localPlan, true
	}
	return service.LocalBilibiliScanPlan{}, false
}

func shotRemoteConn() *service.RemoteConnectionInfo {
	return &service.RemoteConnectionInfo{ID: "remote-shot", Name: "东京 VPS", URL: "https://203.0.113.10:47380",
		Fingerprint: "3f9a1c0e5b7d2468ace013579bdf2468ace013579bdf2468ace013579bdf2468"}
}

func shotRemoteView() *service.RemoteView {
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(-d).Format(time.RFC3339) }
	return &service.RemoteView{
		Connection: *shotRemoteConn(),
		LocalHash:  "a1b2c3", InSync: true, FetchedAt: at(0),
		Status: remote.Status{
			Version: "0.5.0", Protocol: remote.ProtocolVersion,
			Node:      remote.Node{ID: "node-shot", Name: "东京 VPS"},
			StartedAt: at(52 * time.Hour), Now: at(0),
			Disk: remote.DiskStatus{Free: 38 << 30, Total: 80 << 30},
			Sites: []remote.SiteStatus{
				{Site: "bilibili", State: remote.SiteValid, Uname: "TRACE演示账号", CookieSyncedAt: at(26 * time.Hour)},
				{Site: "douyin", State: remote.SiteNone},
				{Site: "weibo", State: remote.SiteValid, Uname: "TRACE微博演示账号", CookieSyncedAt: at(12 * time.Hour)},
				{Site: "x", State: remote.SiteNone},
			},
			Subscriptions: remote.SubscriptionsInfo{Subscriptions: 4, Accounts: 9, SyncedAt: at(3 * time.Hour), Hash: "a1b2c3"},
			Checks: []remote.CheckRow{
				{Site: "bilibili", UID: "20001", Name: "影视飓风", Subscription: "科技", LastCheckedAt: at(20 * time.Minute), LastResult: "2 条新内容", NextAt: now.Add(40 * time.Minute).Format(time.RFC3339), Scheduled: true},
			},
			Cache: remote.CacheStatus{Running: 1, Queued: 3, Recent: []remote.TaskRow{
				{Site: "bilibili", Title: "合成视频：城市夜景延时", Status: "completed", At: at(30 * time.Minute)},
			}},
			Recordings: []remote.RecordingRow{
				{Site: "bilibili", Name: "数字影像志", Title: "周末直播", StartedAt: at(75 * time.Minute), DurationSec: 4500, Bytes: 1800 << 20, Segments: 3},
			},
			Upload: remote.UploadStatus{Mode: remote.UploadRclone, Target: "gdrive:trace", DeleteAfter: true, QueuedItems: 2, QueuedBytes: 900 << 20,
				Uploading: "bilibili/20001/video/BV1shot", UploadingSize: 420 << 20, TodayBytes: 12 << 30, TodayFiles: 37},
		},
	}
}

func shotImportPlan() *transfer.Plan {
	e := func(cat transfer.Category, title, key string) transfer.Entry {
		return transfer.Entry{Category: cat, ItemKey: key, Site: "bilibili", Kind: "video", Title: title, Author: "影视飓风", CachedBy: "东京 VPS",
			SourceDir: `D:\Downloads\trace\library\bilibili\20001\video\` + key, CopyFiles: 2, CopyBytes: 640 << 20}
	}
	conflict := e(transfer.CategoryConflict, "合成视频：同一条目两边内容不同", "bilibili:video:BV1conf")
	conflict.Conflicts = []string{"P01.mp4"}
	other := e(transfer.CategoryConflict, "合成视频：本地在另一个作者文件夹", "bilibili:video:BV1other")
	other.OtherFolder = true
	partial := e(transfer.CategoryIncomplete, "合成直播：网盘还没传完", "bilibili:live:42:100")
	partial.Unverified = 1
	same := e(transfer.CategorySame, "合成视频：已经在媒体库", "bilibili:video:BV1same")
	same.CopyFiles, same.CopyBytes = 0, 0
	bad := transfer.Entry{Category: transfer.CategoryUnrecognized, SourceDir: `D:\Downloads\trace\misc`, Reason: "没有 item.json"}
	entries := []transfer.Entry{
		e(transfer.CategoryNew, "合成视频：城市夜景延时", "bilibili:video:BV1new1"),
		e(transfer.CategorySupplement, "合成直播：补上新录的段", "bilibili:live:43:200"),
		conflict, other, partial, same, bad,
	}
	counts := map[transfer.Category]int{}
	for _, x := range entries {
		counts[x.Category]++
	}
	return &transfer.Plan{Root: `D:\Downloads\trace`, ScannedAt: time.Now().UTC().Format(time.RFC3339), Entries: entries, Counts: counts}
}

func shotTransferJobs() []service.TransferJob {
	now := time.Now().UTC().Format(time.RFC3339)
	return []service.TransferJob{
		{ID: "import-run", Kind: "import", Status: service.TransferRunning, Source: `D:\Downloads\trace`, Target: `D:\TRACE\cache`, StartedAt: now,
			Progress: transfer.Progress{Phase: "copy", Done: 3, Total: 7, Bytes: 1200 << 20, TotalBytes: 3 << 30, Current: "合成视频：城市夜景延时"}, SpeedBps: 85 << 20},
		{ID: "import-ready", Kind: "import", Status: service.TransferReady, Source: `E:\网盘下载\trace`, StartedAt: now,
			Counts: map[transfer.Category]int{transfer.CategoryNew: 12, transfer.CategoryConflict: 2}},
		{ID: "import-done", Kind: "import", Status: service.TransferDone, Source: `D:\Downloads\trace-1118`, StartedAt: now, FinishedAt: now,
			Summary: &transfer.Summary{Imported: 18, Supplemented: 3, Skipped: 5, Conflicts: 1, Incomplete: 1, Files: 64, Bytes: 9 << 30}},
		{ID: "export-done", Kind: "export", Status: service.TransferDone, Source: `D:\TRACE\cache`, Target: `F:\trace-export`, StartedAt: now, FinishedAt: now,
			Export: &transfer.ExportSummary{Items: 40, Files: 132, Bytes: 21 << 30}},
	}
}

func shotSubPreview() *subscription.ImportPreview {
	return &subscription.ImportPreview{
		New: []subscription.ImportSub{{
			ID:          "s-new",
			Name:        "纪录片",
			Accounts:    []string{"bilibili:30001", "bilibili:30002"},
			Tags:        []string{subscription.TagScheduledCheck, subscription.TagCacheVideo, subscription.TagCacheDraw},
			TagsSummary: "定时检查 · 自动缓存视频 · 自动缓存图文",
		}},
		Existing: []subscription.ImportExistingAccount{{Site: "bilibili", UID: "20001", Name: "影视飓风", ImportedSubID: "s-tech", ImportedSub: "科技",
			LocalSubID: "s-local", LocalSub: "数码"}},
		Unchanged: 2,
	}
}

func shotLocalImportPlan() *service.LocalBilibiliScanPlan {
	return &service.LocalBilibiliScanPlan{
		Root:                  `D:\Videos\local-archive`,
		Layout:                service.LocalImportLayoutMultiAuthor,
		ScannedAt:             time.Now().UTC().Format(time.RFC3339),
		ReadyCount:            4,
		PendingAutoCacheCount: 1,
		SilentM4SCount:        1,
		AlreadyCachedCount:    1,
		EmptyDirCount:         1,
		ReadyBytes:            920 << 20,
		Subscriptions: []service.LocalBilibiliSubscriptionSummary{
			{
				Key:                "sub:sub-tech",
				SubscriptionID:     "sub-tech",
				Name:               "科技观察",
				AuthorCount:        2,
				TotalCount:         4,
				ReadyCount:         3,
				SilentM4SCount:     1,
				AlreadyCachedCount: 1,
				TotalBytes:         660 << 20,
			},
			{
				Key:                   "sub:sub-new",
				SubscriptionID:        "sub-new",
				Name:                  "新番追踪",
				PendingAutoCache:      true,
				AuthorCount:           1,
				TotalCount:            1,
				PendingAutoCacheCount: 1,
				TotalBytes:            180 << 20,
			},
			{
				Key:           service.LocalImportUnsubscribedFilterKey,
				Name:          "未订阅",
				Unsubscribed:  true,
				AuthorCount:   1,
				TotalCount:    2,
				ReadyCount:    1,
				EmptyDirCount: 1,
				TotalBytes:    260 << 20,
			},
		},
		Authors: []service.LocalBilibiliAuthorSummary{
			{
				FolderName:         "旧昵称频道",
				ResolvedUID:        "20001",
				ResolvedMid:        20001,
				ResolvedName:       "科技演示频道",
				UIDSource:          service.LocalUIDSourceLibrarySibling,
				SubscriptionID:     "sub-tech",
				SubscriptionName:   "科技观察",
				ReadyCount:         2,
				SilentM4SCount:     1,
				AlreadyCachedCount: 1,
				TotalBytes:         520 << 20,
			},
			{
				FolderName:       "科技副号",
				ResolvedUID:      "20003",
				ResolvedMid:      20003,
				ResolvedName:     "科技副号",
				UIDSource:        service.LocalUIDSourceSubscription,
				SubscriptionID:   "sub-tech",
				SubscriptionName: "科技观察",
				ReadyCount:       1,
				TotalBytes:       140 << 20,
			},
			{
				FolderName:    "本地存档作者",
				ResolvedUID:   "local_8f3a12bc",
				ResolvedMid:   0,
				ResolvedName:  "本地存档作者",
				UIDSource:     service.LocalUIDSourceSynthetic,
				ReadyCount:    1,
				EmptyDirCount: 1,
				TotalBytes:    260 << 20,
			},
			{
				FolderName:             "新订阅待扫频道",
				ResolvedUID:            "20002",
				ResolvedMid:            20002,
				ResolvedName:           "新订阅待扫频道",
				UIDSource:              service.LocalUIDSourceSubscription,
				SubscriptionID:         "sub-new",
				SubscriptionName:       "新番追踪",
				PendingAutoCache:       true,
				PendingAutoCacheReason: "待自动缓存（默认不勾选，尚未完成首次全部缓存扫描，等待 TRACE 自动下载）",
				PendingAutoCacheCount:  1,
				TotalBytes:             180 << 20,
			},
		},
		Candidates: []service.LocalBilibiliCandidate{
			{
				ID:               "bilibili:video:legacy_a1b2c3d4e5f6",
				Status:           service.LocalImportStatusReady,
				Selected:         true,
				SourceDir:        `D:\Videos\local-archive\旧昵称频道\2024-08-12 城市延时合集`,
				RelDir:           "旧昵称频道/2024-08-12 城市延时合集",
				FolderAuthor:     "旧昵称频道",
				AuthorUID:        "20001",
				AuthorMid:        20001,
				AuthorName:       "科技演示频道",
				UIDSource:        service.LocalUIDSourceLibrarySibling,
				SubscriptionID:   "sub-tech",
				SubscriptionName: "科技观察",
				RawID:            "legacy_a1b2c3d4e5f6",
				ItemKey:          "bilibili:video:legacy_a1b2c3d4e5f6",
				Title:            "合成视频：城市延时合集",
				PubDate:          "2024-08-12",
				Duration:         320,
				TotalBytes:       360 << 20,
				NeedsFastStart:   true,
				SubtitleCount:    1,
				Parts:            []service.LocalBilibiliPart{{Page: 1, Title: "上篇"}, {Page: 3, Title: "下篇"}},
			},
			{
				ID:                "bilibili:video:legacy_112233445566",
				Status:            service.LocalImportStatusReady,
				Selected:          true,
				SourceDir:         `D:\Videos\local-archive\旧昵称频道\2024-08-15 仅视频流片段`,
				RelDir:            "旧昵称频道/2024-08-15 仅视频流片段",
				FolderAuthor:      "旧昵称频道",
				AuthorUID:         "20001",
				AuthorMid:         20001,
				AuthorName:        "科技演示频道",
				UIDSource:         service.LocalUIDSourceLibrarySibling,
				SubscriptionID:    "sub-tech",
				SubscriptionName:  "科技观察",
				RawID:             "legacy_112233445566",
				ItemKey:           "bilibili:video:legacy_112233445566",
				Title:             "合成视频：纯视频 .m4s 静音封装示例",
				PubDate:           "2024-08-15",
				Duration:          145,
				TotalBytes:        160 << 20,
				SilentM4S:         true,
				NeedsFrameExtract: true,
				Reason:            "无音频流，将无损封装为静音 MP4",
				Parts:             []service.LocalBilibiliPart{{Page: 1, Title: "仅视频流", IsSilentM4S: true}},
			},
			{
				ID:               "bilibili:video:legacy_334455667788",
				Status:           service.LocalImportStatusReady,
				Selected:         true,
				SourceDir:        `D:\Videos\local-archive\科技副号\2024-08-18 多账号订阅示例`,
				RelDir:           "科技副号/2024-08-18 多账号订阅示例",
				FolderAuthor:     "科技副号",
				AuthorUID:        "20003",
				AuthorMid:        20003,
				AuthorName:       "科技副号",
				UIDSource:        service.LocalUIDSourceSubscription,
				SubscriptionID:   "sub-tech",
				SubscriptionName: "科技观察",
				RawID:            "legacy_334455667788",
				ItemKey:          "bilibili:video:legacy_334455667788",
				Title:            "合成视频：同订阅第二个账号示例",
				PubDate:          "2024-08-18",
				Duration:         185,
				TotalBytes:       140 << 20,
				Parts:            []service.LocalBilibiliPart{{Page: 1, Title: "正片"}},
			},
			{
				ID:               "bilibili:video:legacy_77889900aabb",
				Status:           service.LocalImportStatusPendingAutoCache,
				Selected:         false,
				PendingAutoCache: true,
				SourceDir:        `D:\Videos\local-archive\新订阅待扫频道\2024-09-01 新订阅待缓存示例`,
				RelDir:           "新订阅待扫频道/2024-09-01 新订阅待缓存示例",
				FolderAuthor:     "新订阅待扫频道",
				AuthorUID:        "20002",
				AuthorMid:        20002,
				AuthorName:       "新订阅待扫频道",
				UIDSource:        service.LocalUIDSourceSubscription,
				SubscriptionID:   "sub-new",
				SubscriptionName: "新番追踪",
				RawID:            "legacy_77889900aabb",
				ItemKey:          "bilibili:video:legacy_77889900aabb",
				Title:            "合成视频：待自动缓存示例（默认不勾选）",
				PubDate:          "2024-09-01",
				Duration:         210,
				TotalBytes:       180 << 20,
				Reason:           "待自动缓存（默认不勾选，尚未完成首次全部缓存扫描，等待 TRACE 自动下载）",
				Parts:            []service.LocalBilibiliPart{{Page: 1, Title: "正片"}},
			},
			{
				ID:           "bilibili:video:legacy_ccddeeff0011",
				Status:       service.LocalImportStatusReady,
				Selected:     true,
				SourceDir:    `D:\Videos\local-archive\本地存档作者\2024-07-02 本地独立存档`,
				RelDir:       "本地存档作者/2024-07-02 本地独立存档",
				FolderAuthor: "本地存档作者",
				AuthorUID:    "local_8f3a12bc",
				AuthorMid:    0,
				AuthorName:   "本地存档作者",
				UIDSource:    service.LocalUIDSourceSynthetic,
				RawID:        "legacy_ccddeeff0011",
				ItemKey:      "bilibili:video:legacy_ccddeeff0011",
				Title:        "合成视频：本地分组归属示例",
				PubDate:      "2024-07-02",
				Duration:     190,
				TotalBytes:   260 << 20,
				Parts:        []service.LocalBilibiliPart{{Page: 1, Title: "正片"}},
			},
			{
				ID:               "bilibili:video:BV1same12345",
				Status:           service.LocalImportStatusAlreadyCached,
				Selected:         false,
				SourceDir:        `D:\Videos\local-archive\旧昵称频道\2024-08-01 已缓存示例`,
				RelDir:           "旧昵称频道/2024-08-01 已缓存示例",
				FolderAuthor:     "旧昵称频道",
				AuthorUID:        "20001",
				AuthorMid:        20001,
				AuthorName:       "科技演示频道",
				UIDSource:        service.LocalUIDSourceLibrarySibling,
				SubscriptionID:   "sub-tech",
				SubscriptionName: "科技观察",
				Title:            "合成视频：已在媒体库中的视频",
				PubDate:          "2024-08-01",
				Reason:           "媒体库已存在相同视频",
			},
			{
				ID:           "dir_empty001",
				Status:       service.LocalImportStatusEmptyDir,
				Selected:     false,
				SourceDir:    `D:\Videos\local-archive\本地存档作者\2024-07-03 空目录`,
				RelDir:       "本地存档作者/2024-07-03 空目录",
				FolderAuthor: "本地存档作者",
				AuthorUID:    "local_8f3a12bc",
				AuthorMid:    0,
				AuthorName:   "本地存档作者",
				UIDSource:    service.LocalUIDSourceSynthetic,
				Title:        "2024-07-03 空目录",
				Reason:       "目录内无可导入的 .mp4/.m4s 视频文件",
			},
		},
	}
}

func remoteShotScenes(app *ui.App, fb *screenshotBackend) []sceneSpec {
	reset := func() {
		fb.remote = remoteFixture{}
		app.PlayerOverlay.Open, app.ImageViewer.Open = false, false
		app.ConflictDiff.Open = false
		app.Remote = ui.RemoteUIState{}
		app.Transfer = ui.TransferUIState{}
		app.LocalImport = ui.LocalImportUIState{}
		app.SubFile = ui.SubFileUIState{}
	}
	settings := func() {
		app.SettingsCategory = "remote"
		app.Navigate(ui.RouteSettings)
	}
	return []sceneSpec{
		{Name: "settings-remote", Setup: func() {
			reset()
			settings()
		}, RequiredLabels: []string{"连接远程", "远程连接码", "切换远程连接方式"}},
		{Name: "settings-remote-connected", Setup: func() {
			reset()
			fb.remote.conn, fb.remote.view = shotRemoteConn(), shotRemoteView()
			app.Remote.View, app.Remote.FetchedAt = fb.remote.view, time.Now()
			settings()
		}, RequiredLabels: []string{"同步订阅", "远程站点：x", "同步Cookie到远程：x"}, ForbiddenLabels: []string{"远程错误"}},
		{Name: "settings-remote-push-x-confirm", Setup: func() {
			reset()
			fb.remote.conn, fb.remote.view = shotRemoteConn(), shotRemoteView()
			app.Remote.View, app.Remote.FetchedAt = fb.remote.view, time.Now()
			app.Remote.ConfirmPushXOpen = true
			settings()
		}, RequiredLabels: []string{"同步XCookie风险确认对话框", "取消同步XCookie到远程", "确认同步XCookie到远程"},
			RequiredTexts: []string{"确认同步 X Cookie 到远程？", "在云服务器的网络上用网页 Cookie 访问 X", "本次确认仅对这一次同步生效"},
		},
		{Name: "settings-remote-unreachable", Setup: func() {
			reset()
			fb.remote.conn = shotRemoteConn()
			fb.remote.err = &remote.Error{Kind: remote.KindUnreachable, Message: "连接超时，请确认 VPS 正在运行、端口已放行"}
			app.Remote.Err, app.Remote.FetchedAt = fb.remote.err.Error(), time.Now()
			settings()
		}, RequiredLabels: []string{"远程错误"}},
		{Name: "library-import-preview", Setup: func() {
			reset()
			fb.remote.plan, fb.remote.planJob = shotImportPlan(), "import-shot"
			fb.remote.jobs = []service.TransferJob{{ID: "import-shot", Kind: "import", Status: service.TransferReady, Source: `D:\Downloads\trace`, Counts: fb.remote.plan.Counts}}
			app.Navigate(ui.RouteLibrary)
			app.Transfer.ImportPath = `D:\Downloads\trace`
			app.Transfer.JobID = "import-shot"
			app.Transfer.Jobs = fb.remote.jobs
			app.Transfer.Choices = map[string]string{"bilibili:video:BV1conf": library.MergeUnion}
			app.Transfer.ImportPage = true
			p, _ := fb.ImportPlan("import-shot")
			app.Transfer.Plan = &p
		}, RequiredLabels: []string{"返回媒体库", "导入文件夹路径", "选择导入文件夹", "全部冲突的处理", "冲突处理：bilibili:video:BV1conf", "导入后删除来源开关", "开始导入"}},
		{Name: "library-local-import-preview", Setup: func() {
			reset()
			lp := shotLocalImportPlan()
			fb.remote.localPlan, fb.remote.localPlanJob = lp, "local-import-shot"
			fb.remote.jobs = []service.TransferJob{{
				ID:     "local-import-shot",
				Kind:   service.TransferKindLocalImport,
				Status: service.TransferReady,
				Source: lp.Root,
				LocalScan: &service.LocalBilibiliScanSummary{
					ReadyCount:            lp.ReadyCount,
					PendingAutoCacheCount: lp.PendingAutoCacheCount,
					SilentM4SCount:        lp.SilentM4SCount,
					AlreadyCachedCount:    lp.AlreadyCachedCount,
					EmptyDirCount:         lp.EmptyDirCount,
					ReadyBytes:            lp.ReadyBytes,
				},
			}}
			app.Navigate(ui.RouteLibrary)
			app.Transfer.Jobs = fb.remote.jobs
			sel := make(map[string]bool, lp.ReadyCount)
			for _, c := range lp.Candidates {
				if c.Status == service.LocalImportStatusReady && c.Selected {
					sel[c.ID] = true
				}
			}
			app.LocalImport = ui.LocalImportUIState{
				Open:     true,
				Path:     lp.Root,
				JobID:    "local-import-shot",
				Plan:     lp,
				Selected: sel,
			}
		}, RequiredLabels: []string{"导入本地视频对话框", "本地视频文件夹路径", "选择本地视频文件夹", "扫描本地视频文件夹", "本地导入扫描摘要", "本地导入按订阅筛选栏", "本地导入订阅筛选：全部订阅", "本地导入订阅筛选：科技观察", "本地导入订阅筛选：未订阅", "本地导入作者归属汇总", "开始导入本地视频"},
			RequiredTexts: []string{"导入本地视频", "按订阅筛选", "订阅：科技观察", "静音 .m4s", "待自动缓存（默认不勾选）", "源目录只读：绝不修改或删除原始文件"},
		},
		{Name: "library-export-dialog", Setup: func() {
			reset()
			app.Navigate(ui.RouteLibrary)
			app.Transfer = ui.TransferUIState{ExportOpen: true, ExportPath: `E:\trace-export`, ExportScope: "all"}
		}, RequiredLabels: []string{"导出媒体库对话框", "导出到的文件夹", "选择导出文件夹", "开始导出"}},
		{Name: "tasks-transfers", Setup: func() {
			reset()
			fb.remote.jobs = shotTransferJobs()
			app.Navigate(ui.RouteTasks)
			app.Transfer.Jobs = fb.remote.jobs
			app.TasksSection = ui.TasksSectionRecords
		}, RequiredLabels: []string{"导入导出任务：import-run", "取消导入导出：import-run", "查看导入预览：import-ready", "导入导出任务：export-done"},
			PanelRequiredLabels:  []string{"任务侧栏：进行中", "任务侧栏：直播", "任务侧栏：待处理", "任务侧栏：记录"},
			NarrowRequiredLabels: []string{"任务分段：进行中", "任务分段：直播", "任务分段：待处理", "任务分段：记录"},
		},
		{Name: "subscriptions-export-dialog", Setup: func() {
			reset()
			app.Navigate(ui.RouteSubscriptions)
			app.SubDetailOpen = false
			app.SubFile = ui.SubFileUIState{ExportOpen: true, ExportPath: `D:\backup\trace-subscriptions.json`}
		}, RequiredLabels: []string{"导出订阅对话框", "订阅导出位置", "选择订阅导出位置", "确认导出订阅"}},
		{Name: "subscriptions-import-preview", Setup: func() {
			reset()
			app.Navigate(ui.RouteSubscriptions)
			app.SubDetailOpen = false
			app.SubFile = ui.SubFileUIState{ImportOpen: true, ImportPath: `D:\backup\trace-subscriptions.json`, Preview: shotSubPreview()}
		}, RequiredLabels: []string{"导入订阅对话框", "订阅文件路径", "选择订阅文件", "合并进已有订阅开关", "合并导入缓存标签开关", "确认导入订阅"}},
	}
}
