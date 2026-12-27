package ui

import (
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/player"
	"trace.invalid/trace/internal/service"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/subscription"
	"trace.invalid/trace/internal/testutil"
	"github.com/egoist/mygo/ui"
)

type watchLaterTestStub struct {
	service.BackendAPI
	mu sync.Mutex

	items        []service.WatchLaterItemDTO
	authors      []service.WatchLaterAuthorDTO
	authorsErr   error
	stats        service.WatchLaterStatsDTO
	syncStates   []service.WatchLaterSyncSiteState
	verifyStatus service.WatchLaterVerifyStatusDTO
	mediaPaths   map[string]string
	authorCounts map[string]service.WatchLaterAuthorCountDTO

	listCalls         []service.WatchLaterListFilter
	syncCalls         []bool
	pauseCalls        int
	resumeCalls       int
	cancelCalls       int
	addLinkCalls      []string
	statePatches      map[string]service.WatchLaterStatePatch
	stateCalls        map[string][]service.WatchLaterStatePatch
	progressUpdates   map[string]service.WatchLaterProgressUpdate
	progressCalls     map[string][]service.WatchLaterProgressUpdate
	promoteKeys       [][]string
	promoteAuthors    []string
	promoteItemsResp  *service.WatchLaterPromoteResult
	promoteAuthorResp *service.WatchLaterPromoteResult
	deleteCalls       []struct {
		keys         []string
		allowOrphans bool
	}
	cleanCalls []service.WatchLaterCleanBatchOptions

	tasksSnapshot        service.WatchLaterTasksSnapshot
	taskDetails          map[string]*download.Task
	listTasksCalls       int
	detailCalls          []string
	pauseTaskCalls       []string
	resumeTaskCalls      []string
	cancelTaskCalls      []string
	retryAllFailedSites  []string
	forceContinueCalls   []bool
	resumeAllPausedSites []string
}

func newWatchLaterTestStub(t *testing.T, base service.BackendAPI) *watchLaterTestStub {
	t.Helper()
	imgDir := t.TempDir()
	img1 := filepath.Join(imgDir, "img1.png")
	img2 := filepath.Join(imgDir, "img2.png")
	for _, p := range []string{img1, img2} {
		im := image.NewRGBA(image.Rect(0, 0, 16, 16))
		for y := 0; y < 16; y++ {
			for x := 0; x < 16; x++ {
				im.Set(x, y, color.RGBA{R: 50, G: 120, B: 210, A: 255})
			}
		}
		f, err := os.Create(p)
		testutil.NoError(t, err)
		_ = png.Encode(f, im)
		_ = f.Close()
	}

	now := time.Now().Unix()
	stub := &watchLaterTestStub{
		BackendAPI:      base,
		statePatches:    make(map[string]service.WatchLaterStatePatch),
		stateCalls:      make(map[string][]service.WatchLaterStatePatch),
		progressUpdates: make(map[string]service.WatchLaterProgressUpdate),
		progressCalls:   make(map[string][]service.WatchLaterProgressUpdate),
		mediaPaths: map[string]string{
			"bilibili:video:BV1wlOrphan01::cover.png":  img1,
			"weibo:dynamic:wb_wl_img_01::images/1.png": img1,
			"weibo:dynamic:wb_wl_img_01::images/2.png": img2,
		},
		items: []service.WatchLaterItemDTO{
			{
				ItemKey:        "bilibili:video:BV1wlOrphan01",
				Site:           "bilibili",
				Kind:           "video",
				RawID:          "BV1wlOrphan01",
				AuthorUID:      "88001",
				AuthorName:     "抢救创作者A",
				Title:          "源站已删除的深度技术讲座",
				CanonicalURL:   "https://www.bilibili.com/video/BV1wlOrphan01",
				MediaKind:      "video",
				CoverRel:       "cover.png",
				BookmarkedAt:   now - 3600,
				InboxState:     service.WatchLaterInboxInProgress,
				CacheState:     service.WatchLaterCacheCached,
				RemoteState:    service.WatchLaterRemoteUpstreamDeleted,
				RescuedOffline: true,
				ResumeSec:      185,
				DurationSec:    620,
				Pinned:         true,
				Note:           "周末精看",
				SizeBytes:      148 << 20,
				CachedItem: &library.ItemMetadata{
					ItemKey: "bilibili:video:BV1wlOrphan01",
					Site:    "bilibili",
					Kind:    "video",
					Title:   "源站已删除的深度技术讲座",
				},
			},
			{
				ItemKey:      "weibo:dynamic:wb_wl_img_01",
				Site:         "weibo",
				Kind:         "dynamic",
				RawID:        "wb_wl_img_01",
				AuthorUID:    "55002",
				AuthorName:   "摄影博主B",
				Title:        "城市夜景实拍图集（2P）",
				CanonicalURL: "https://weibo.com/detail/wb_wl_img_01",
				MediaKind:    "image",
				BookmarkedAt: now - 7200,
				InboxState:   service.WatchLaterInboxUnread,
				CacheState:   service.WatchLaterCacheCached,
				RemoteState:  service.WatchLaterRemoteRemovedFromAccount,
				SizeBytes:    24 << 20,
				CachedItem: &library.ItemMetadata{
					ItemKey: "weibo:dynamic:wb_wl_img_01",
					Site:    "weibo",
					Kind:    "dynamic",
					Title:   "城市夜景实拍图集（2P）",
					Media: []library.MediaFile{
						{Role: "image", Path: "images/1.png"},
						{Role: "image", Path: "images/2.png"},
					},
				},
			},
			{
				ItemKey:       "douyin:video:7390001",
				Site:          "douyin",
				Kind:          "video",
				RawID:         "7390001",
				AuthorUID:     "MS4wLjABAAAA_wl_author_c",
				AuthorName:    "剪辑师C",
				Title:         "已经在主媒体库中的教程",
				CanonicalURL:  "https://www.douyin.com/video/7390001",
				MediaKind:     "video",
				BookmarkedAt:  now - 10800,
				InboxState:    service.WatchLaterInboxUnread,
				CacheState:    service.WatchLaterCacheLibraryRef,
				RemoteState:   service.WatchLaterRemoteActive,
				LibraryRefKey: "douyin:video:7390001",
				DurationSec:   180,
			},
		},
		authors: []service.WatchLaterAuthorDTO{
			{
				Site:               "bilibili",
				AuthorUID:          "88001",
				AuthorName:         "抢救创作者A",
				TotalCount:         3,
				CachedCount:        3,
				RescuedCount:       1,
				TotalBytes:         320 << 20,
				LatestBookmarkedAt: now - 3600,
			},
			{
				Site:               "weibo",
				AuthorUID:          "55002",
				AuthorName:         "摄影博主B",
				TotalCount:         2,
				CachedCount:        2,
				RescuedCount:       0,
				TotalBytes:         48 << 20,
				LatestBookmarkedAt: now - 7200,
			},
		},
		stats: service.WatchLaterStatsDTO{
			TotalActive:             4,
			TodoCount:               4,
			DoneCount:               0,
			RescuedOrphanCount:      1,
			RemovedFromAccountCount: 1,
			CachingCount:            1,
			FailedCount:             0,
			LibraryRefCount:         1,
			TotalBytes:              368 << 20,
			Dir:                     filepath.Join(imgDir, "watchlater"),
		},
		authorCounts: map[string]service.WatchLaterAuthorCountDTO{
			"bilibili:88001": {
				Site:         "bilibili",
				AuthorUID:    "88001",
				TotalCount:   3,
				CachedCount:  3,
				RescuedCount: 1,
				TotalBytes:   320 << 20,
			},
		},
		tasksSnapshot: service.WatchLaterTasksSnapshot{
			Active: []service.WatchLaterTaskEntry{
				{
					TaskID:      "dl-wl-active-1",
					ItemKey:     "bilibili:video:BV1wlOrphan01",
					Site:        "bilibili",
					Kind:        "video",
					RawID:       "BV1wlOrphan01",
					Title:       "正在缓存的 4K60 深度解析",
					AuthorUID:   "88001",
					AuthorName:  "抢救创作者A",
					CoverPath:   "cover.png",
					URL:         "https://www.bilibili.com/video/BV1wlOrphan01",
					Source:      "auto",
					Status:      "running",
					Progress:    0.42,
					Bytes:       128 << 20,
					TotalBytes:  304 << 20,
					SpeedBps:    4_194_304,
					PhaseHint:   "分片 120/616",
					QualityHint: "4K HEVC + FLAC",
				},
				{
					TaskID:     "dl-wl-queued-2",
					ItemKey:    "douyin:video:7390001",
					Site:       "douyin",
					Kind:       "video",
					RawID:      "7390001",
					Title:      "排队中的抖音建筑延时",
					AuthorUID:  "MS4wLjABAAAA_wl_author_c",
					AuthorName: "剪辑师C",
					URL:        "https://www.douyin.com/video/7390001",
					Source:     "auto",
					Status:     "queued",
				},
				{
					TaskID:      "dl-wl-paused-3",
					ItemKey:     "weibo:dynamic:wb_wl_img_01",
					Site:        "weibo",
					Kind:        "dynamic",
					RawID:       "wb_wl_img_01",
					Title:       "已暂停的微博实拍图集",
					AuthorUID:   "55002",
					AuthorName:  "摄影博主B",
					URL:         "https://weibo.com/detail/wb_wl_img_01",
					Source:      "manual",
					Status:      "paused",
					PauseReason: "network",
					Progress:    0.35,
					Bytes:       14 << 20,
					TotalBytes:  40 << 20,
				},
			},
			Failed: []service.WatchLaterTaskEntry{
				{
					TaskID:       "dl-wl-failed-4",
					ItemKey:      "bilibili:video:BV1wlFail004",
					Site:         "bilibili",
					Kind:         "video",
					RawID:        "BV1wlFail004",
					Title:        "触发限流失败的教程视频",
					AuthorUID:    "88002",
					AuthorName:   "工程实践坊",
					URL:          "https://www.bilibili.com/video/BV1wlFail004",
					Status:       "failed",
					Progress:     0.15,
					Bytes:        15 << 20,
					TotalBytes:   100 << 20,
					ErrorMessage: "源站返回 HTTP 412 限流，请稍后重试",
				},
				{
					TaskID:         "dl-wl-partial-5",
					ItemKey:        "weibo:dynamic:5090000005",
					Site:           "weibo",
					Kind:           "dynamic",
					RawID:          "5090000005",
					Title:          "部分完成的源站失效孤本图集",
					AuthorUID:      "55005",
					AuthorName:     "胶片暗房笔记",
					URL:            "https://weibo.com/detail/5090000005",
					RescuedOffline: true,
					CacheState:     service.WatchLaterCachePartial,
					Status:         "partial",
					Progress:       0.66,
					Bytes:          18 << 20,
					TotalBytes:     27 << 20,
					ErrorMessage:   "第 3 张原图请求超时（已缓存前 2 张）",
				},
			},
			SchedulerHint: "抖音正在录制直播，这些站点的稍后再看自动缓存已让步，结束后自动继续；其他站点照常缓存",
		},
		taskDetails: map[string]*download.Task{
			"dl-wl-active-1": {
				TaskID:          "dl-wl-active-1",
				Site:            "bilibili",
				Kind:            "video",
				Status:          "running",
				Progress:        0.42,
				BytesDownloaded: 128 << 20,
				TotalBytes:      304 << 20,
				SpeedBps:        4_194_304,
				PhaseHint:       "分片 120/616",
				Files: []download.TaskFileProgress{
					{Role: "cover", Path: "cover.png", Status: "completed", DownloadedBytes: 256 << 10, TotalBytes: 256 << 10},
					{Role: "video_stream", Path: "video.m4s", Status: "downloading", DownloadedBytes: 120 << 20, TotalBytes: 280 << 20, SpeedBps: 4_194_304},
					{Role: "audio_stream", Path: "audio.m4s", Status: "verifying", DownloadedBytes: 8 << 20, TotalBytes: 24 << 20},
				},
				Attempts: []download.TaskAttempt{
					{Time: "2026-12-17T06:00:00Z", File: "video.m4s", Offset: 64 << 20, Host: "upos-sz-mirror.bilivideo.com", Attempt: 1, ErrorKind: "network", HTTPStatus: 503},
				},
			},
			"dl-wl-failed-4": {
				TaskID:       "dl-wl-failed-4",
				Site:         "bilibili",
				Kind:         "video",
				Status:       "failed",
				ErrorMessage: "源站返回 HTTP 412 限流，请稍后重试",
				Files: []download.TaskFileProgress{
					{Role: "video_stream", Path: "video.m4s", Status: "failed", DownloadedBytes: 15 << 20, TotalBytes: 100 << 20, Error: "HTTP 412 风控拦截"},
				},
			},
		},
	}
	return stub
}

func (s *watchLaterTestStub) ListWatchLater(filter service.WatchLaterListFilter) (service.WatchLaterListResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listCalls = append(s.listCalls, filter)
	var out []service.WatchLaterItemDTO
	for _, it := range s.items {
		if filter.Site != "" && it.Site != filter.Site {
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
		}
		if filter.Keyword != "" && !strings.Contains(strings.ToLower(it.Title+it.AuthorName+it.Note), strings.ToLower(filter.Keyword)) {
			continue
		}
		out = append(out, it)
	}
	return service.WatchLaterListResult{Items: out, Total: len(out), HasMore: false}, nil
}

func (s *watchLaterTestStub) ListWatchLaterAuthors(siteID string) ([]service.WatchLaterAuthorDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.authorsErr != nil {
		return nil, s.authorsErr
	}
	var out []service.WatchLaterAuthorDTO
	for _, a := range s.authors {
		if siteID != "" && a.Site != siteID {
			continue
		}
		out = append(out, a)
	}
	return out, nil
}

func (s *watchLaterTestStub) GetWatchLaterItem(key string) (service.WatchLaterItemDTO, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, it := range s.items {
		if it.ItemKey == key {
			return it, true, nil
		}
	}
	return service.WatchLaterItemDTO{}, false, nil
}

func (s *watchLaterTestStub) WatchLaterMediaPath(key, relPath string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p, ok := s.mediaPaths[key+"::"+relPath]; ok {
		return p, nil
	}
	return "", os.ErrNotExist
}

func (s *watchLaterTestStub) WatchLaterStats() (service.WatchLaterStatsDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats, nil
}

func (s *watchLaterTestStub) WatchLaterSyncStates() ([]service.WatchLaterSyncSiteState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]service.WatchLaterSyncSiteState(nil), s.syncStates...), nil
}

func (s *watchLaterTestStub) SyncWatchLaterNow(_ context.Context, _ string, full bool) (service.WatchLaterSyncResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.syncCalls = append(s.syncCalls, full)
	res := service.WatchLaterSyncResult{TotalNew: 2}
	if full {
		res.TotalQueuedVerify = 4
		vt := service.WatchLaterVerifyStatusDTO{
			TaskID: "wl_verify_1",
			State:  service.WatchLaterVerifyRunning,
			Total:  4,
		}
		s.verifyStatus = vt
		res.VerifyTask = &vt
	}
	return res, nil
}

func (s *watchLaterTestStub) PauseWatchLaterVerify() (service.WatchLaterVerifyStatusDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pauseCalls++
	s.verifyStatus.State = service.WatchLaterVerifyPaused
	s.verifyStatus.PauseReason = "用户已暂停"
	return s.verifyStatus, nil
}

func (s *watchLaterTestStub) ResumeWatchLaterVerify() (service.WatchLaterVerifyStatusDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumeCalls++
	s.verifyStatus.State = service.WatchLaterVerifyRunning
	s.verifyStatus.PauseReason = ""
	return s.verifyStatus, nil
}

func (s *watchLaterTestStub) CancelWatchLaterVerify() (service.WatchLaterVerifyStatusDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelCalls++
	s.verifyStatus.State = service.WatchLaterVerifyCanceled
	return s.verifyStatus, nil
}

func (s *watchLaterTestStub) WatchLaterVerifyStatus() service.WatchLaterVerifyStatusDTO {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.verifyStatus
}

func (s *watchLaterTestStub) AddLinkToWatchLater(_ context.Context, rawInput string) (service.WatchLaterItemDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.addLinkCalls = append(s.addLinkCalls, rawInput)
	return service.WatchLaterItemDTO{
		ItemKey:    "bilibili:video:BV1added001",
		Site:       "bilibili",
		Kind:       "video",
		RawID:      "BV1added001",
		Title:      "手动添加的视频",
		CacheState: service.WatchLaterCacheQueued,
	}, nil
}

func (s *watchLaterTestStub) UpdateWatchLaterProgress(key string, req service.WatchLaterProgressUpdate) (service.WatchLaterItemDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.progressUpdates[key] = req
	s.progressCalls[key] = append(s.progressCalls[key], req)
	for i := range s.items {
		if s.items[i].ItemKey == key {
			if req.ResumePage != nil {
				s.items[i].ResumePage = *req.ResumePage
			}
			if req.ResumePart != nil {
				s.items[i].ResumePart = *req.ResumePart
			}
			if req.ResumeSec != nil {
				s.items[i].ResumeSec = *req.ResumeSec
			}
			if req.DurationSec != nil && *req.DurationSec > 0 {
				s.items[i].DurationSec = *req.DurationSec
			}
			if s.items[i].InboxState == service.WatchLaterInboxUnread &&
				(s.items[i].ResumeSec > 0 || s.items[i].ResumePart > 1 || s.items[i].ResumePage > 1) {
				s.items[i].InboxState = service.WatchLaterInboxInProgress
			}
			return s.items[i], nil
		}
	}
	return service.WatchLaterItemDTO{ItemKey: key}, nil
}

func (s *watchLaterTestStub) SetWatchLaterState(key string, patch service.WatchLaterStatePatch) (service.WatchLaterItemDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statePatches[key] = patch
	s.stateCalls[key] = append(s.stateCalls[key], patch)
	for i := range s.items {
		if s.items[i].ItemKey == key {
			if patch.InboxState != nil {
				s.items[i].InboxState = *patch.InboxState
			}
			if patch.TaskAction != nil {
				s.items[i].TaskAction = *patch.TaskAction
			}
			if patch.Pinned != nil {
				s.items[i].Pinned = *patch.Pinned
			}
			if patch.Note != nil {
				s.items[i].Note = *patch.Note
			}
			return s.items[i], nil
		}
	}
	return service.WatchLaterItemDTO{ItemKey: key}, nil
}

func (s *watchLaterTestStub) DeleteWatchLaterItems(keys []string, allowDeleteOrphans bool) (service.WatchLaterDeleteResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteCalls = append(s.deleteCalls, struct {
		keys         []string
		allowOrphans bool
	}{keys: append([]string(nil), keys...), allowOrphans: allowDeleteOrphans})
	return service.WatchLaterDeleteResult{
		DeletedKeys: keys,
		FreedBytes:  24 << 20,
	}, nil
}

func (s *watchLaterTestStub) CleanWatchLaterBatch(opts service.WatchLaterCleanBatchOptions) (service.WatchLaterCleanBatchResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanCalls = append(s.cleanCalls, opts)
	skipped := 1
	matched := 2
	if opts.IncludeOrphans {
		skipped = 0
		matched = 3
	}
	return service.WatchLaterCleanBatchResult{
		Mode:               opts.Mode,
		DryRun:             opts.DryRun,
		MatchedCount:       matched,
		DeletedCount:       matched,
		SkippedOrphanCount: skipped,
		ReclaimableBytes:   120 << 20,
		FreedBytes:         120 << 20,
	}, nil
}

func (s *watchLaterTestStub) PromoteWatchLaterItems(_ context.Context, keys []string, _ service.WatchLaterPromoteOptions) (service.WatchLaterPromoteResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.promoteKeys = append(s.promoteKeys, append([]string(nil), keys...))
	if s.promoteItemsResp != nil {
		return *s.promoteItemsResp, nil
	}
	return service.WatchLaterPromoteResult{
		Promoted:   len(keys),
		TotalBytes: 148 << 20,
	}, nil
}

func (s *watchLaterTestStub) PromoteWatchLaterByAuthor(_ context.Context, siteID, authorUID string, _ service.WatchLaterPromoteOptions) (service.WatchLaterPromoteResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.promoteAuthors = append(s.promoteAuthors, siteID+":"+authorUID)
	if s.promoteAuthorResp != nil {
		return *s.promoteAuthorResp, nil
	}
	return service.WatchLaterPromoteResult{
		Promoted:   3,
		TotalBytes: 320 << 20,
	}, nil
}

func (s *watchLaterTestStub) CountWatchLaterByAuthor(siteID, authorUID string) (service.WatchLaterAuthorCountDTO, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if dto, ok := s.authorCounts[siteID+":"+authorUID]; ok {
		return dto, nil
	}
	return service.WatchLaterAuthorCountDTO{Site: siteID, AuthorUID: authorUID}, nil
}

func (s *watchLaterTestStub) ListWatchLaterTasks(_ context.Context) (service.WatchLaterTasksSnapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.listTasksCalls++
	out := service.WatchLaterTasksSnapshot{
		Active:        append([]service.WatchLaterTaskEntry(nil), s.tasksSnapshot.Active...),
		Failed:        append([]service.WatchLaterTaskEntry(nil), s.tasksSnapshot.Failed...),
		SchedulerHint: s.tasksSnapshot.SchedulerHint,
		ForceContinue: s.tasksSnapshot.ForceContinue,
	}
	return out, nil
}

func (s *watchLaterTestStub) GetWatchLaterTaskDetail(_ context.Context, taskID string) (*download.Task, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.detailCalls = append(s.detailCalls, taskID)
	if det, ok := s.taskDetails[taskID]; ok && det != nil {
		cp := *det
		cp.Files = append([]download.TaskFileProgress(nil), det.Files...)
		cp.Attempts = append([]download.TaskAttempt(nil), det.Attempts...)
		return &cp, nil
	}
	return &download.Task{TaskID: taskID}, nil
}

func (s *watchLaterTestStub) PauseWatchLaterTask(_ context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pauseTaskCalls = append(s.pauseTaskCalls, taskID)
	for i := range s.tasksSnapshot.Active {
		if s.tasksSnapshot.Active[i].TaskID == taskID {
			s.tasksSnapshot.Active[i].Status = "paused"
			s.tasksSnapshot.Active[i].PauseReason = "user"
			s.tasksSnapshot.Active[i].SpeedBps = 0
		}
	}
	return nil
}

func (s *watchLaterTestStub) ResumeWatchLaterTask(_ context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumeTaskCalls = append(s.resumeTaskCalls, taskID)
	for i := range s.tasksSnapshot.Active {
		if s.tasksSnapshot.Active[i].TaskID == taskID {
			s.tasksSnapshot.Active[i].Status = "queued"
			s.tasksSnapshot.Active[i].PauseReason = ""
		}
	}
	for i := range s.tasksSnapshot.Failed {
		if s.tasksSnapshot.Failed[i].TaskID == taskID {
			e := s.tasksSnapshot.Failed[i]
			e.Status = "queued"
			e.ErrorMessage = ""
			s.tasksSnapshot.Failed = append(s.tasksSnapshot.Failed[:i], s.tasksSnapshot.Failed[i+1:]...)
			s.tasksSnapshot.Active = append(s.tasksSnapshot.Active, e)
			break
		}
	}
	return nil
}

func (s *watchLaterTestStub) CancelWatchLaterTask(_ context.Context, taskID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cancelTaskCalls = append(s.cancelTaskCalls, taskID)
	for i := range s.tasksSnapshot.Active {
		if s.tasksSnapshot.Active[i].TaskID == taskID {
			e := s.tasksSnapshot.Active[i]
			e.Status = "failed"
			e.TaskID = ""
			e.ErrorMessage = "已手动取消缓存"
			s.tasksSnapshot.Active = append(s.tasksSnapshot.Active[:i], s.tasksSnapshot.Active[i+1:]...)
			s.tasksSnapshot.Failed = append(s.tasksSnapshot.Failed, e)
			break
		}
	}
	return nil
}

func (s *watchLaterTestStub) ResumeAllPausedWatchLater(_ context.Context, siteID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumeAllPausedSites = append(s.resumeAllPausedSites, siteID)
	n := 0
	for i := range s.tasksSnapshot.Active {
		e := &s.tasksSnapshot.Active[i]
		if e.Status == "paused" && (siteID == "" || e.Site == siteID) {
			e.Status = "queued"
			n++
		}
	}
	return n, nil
}

func (s *watchLaterTestStub) SetWatchLaterForceContinue(on bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forceContinueCalls = append(s.forceContinueCalls, on)
	s.tasksSnapshot.ForceContinue = on
	return nil
}

func (s *watchLaterTestStub) RetryAllFailedWatchLater(_ context.Context, siteID string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	siteFilter := strings.ToLower(strings.TrimSpace(siteID))
	if siteFilter == "all" {
		siteFilter = ""
	}
	s.retryAllFailedSites = append(s.retryAllFailedSites, siteFilter)
	var kept []service.WatchLaterTaskEntry
	n := 0
	for _, e := range s.tasksSnapshot.Failed {
		if siteFilter != "" && !strings.EqualFold(e.Site, siteFilter) {
			kept = append(kept, e)
			continue
		}
		e.Status = "queued"
		e.ErrorMessage = ""
		s.tasksSnapshot.Active = append(s.tasksSnapshot.Active, e)
		n++
	}
	s.tasksSnapshot.Failed = kept
	return n, nil
}

func newWatchLaterTestApp(t *testing.T) (*App, *watchLaterTestStub, func()) {
	t.Helper()
	baseApp, _, cleanup := newTestUIApp(t)
	seedUIFeed(t, baseApp, 1)
	stub := newWatchLaterTestStub(t, baseApp.backend)
	app := NewApp(stub, player.NewNullAudioSink())
	app.BindEventLoop(nil)
	return app, stub, func() {
		app.Close()
		cleanup()
	}
}

func TestWatchLaterRailIconZeroBadgeAndResponsive(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()

	// Start with 0 counts on Home and snapshot left-rail "稍后再看" button pixels.
	stub.mu.Lock()
	stub.stats.TodoCount = 0
	stub.stats.RescuedOrphanCount = 0
	stub.mu.Unlock()
	app.Navigate(RouteHome)
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	for _, existing := range []string{"主页", "订阅", "我的", "解析", "媒体库", "任务", "稍后再看"} {
		if _, ok := tt.Find(existing); !ok {
			t.Fatalf("missing left-rail nav icon %q", existing)
		}
	}
	wlRectIdle, _ := tt.Find("稍后再看")
	idlePixels := subImageBytes(tt.Image(), wlRectIdle)

	// Raise unread + orphan counts sharply; icon-rail button pixels and tooltip must NOT show any badge/dot (DEC-072).
	stub.mu.Lock()
	stub.stats.TodoCount = 42
	stub.stats.RescuedOrphanCount = 7
	stub.mu.Unlock()
	app.WatchLater.Stats.TodoCount = 42
	app.WatchLater.Stats.RescuedOrphanCount = 7
	tt.Frame()

	wlRectBusy, ok := tt.Find("稍后再看")
	if !ok {
		t.Fatal("missing 稍后再看 rail button")
	}
	busyPixels := subImageBytes(tt.Image(), wlRectBusy)
	if len(idlePixels) != len(busyPixels) {
		t.Fatalf("稍后再看 rail rect changed: %d vs %d", len(idlePixels), len(busyPixels))
	}
	for i := range idlePixels {
		if idlePixels[i] != busyPixels[i] {
			t.Fatal("left-rail 稍后再看 button changed pixels when unread/orphan counts increased (must have ZERO badge/dot)")
		}
	}
	tt.Move(wlRectBusy.X+wlRectBusy.W/2, wlRectBusy.Y+wlRectBusy.H/2)
	tt.Advance(2 * time.Second)
	tt.Frame()
	if tt.HasText("42") {
		t.Fatal("left-rail 稍后再看 tooltip leaked unread count")
	}

	// Click 7th icon-rail item -> /watchlater and verify responsive widths 1280 / 1000 / 720.
	testutil.NoError(t, tt.Click("稍后再看"))
	tt.Frame()
	if app.CurrentRoute != RouteWatchLater {
		t.Fatalf("route = %s, want %s", app.CurrentRoute, RouteWatchLater)
	}
	for _, lbl := range []string{
		"稍后再看分组：待整理",
		"稍后再看分组：仅本地可用",
		"稍后再看分组：已取消收藏",
		"稍后再看全部来源",
		"稍后再看来源：bilibili:88001",
		"稍后再看占用空间",
		"同步最新状态",
		"拉取新收藏",
		"稍后再看添加链接",
		"稍后再看孤本标记：bilibili:video:BV1wlOrphan01",
	} {
		if _, ok := tt.Find(lbl); !ok {
			t.Fatalf("1280px Watch-Later view missing %q", lbl)
		}
	}
	for _, absent := range []string{
		"稍后再看分组：已看完",
		"清理已看完",
		"清理已取消收藏",
		"已取消收藏操作栏",
		"一键清理已取消收藏",
		"稍后再看视图切换",
		"稍后再看窄窗：按作者聚合",
		"稍后再看侧栏：按作者聚合",
	} {
		if _, ok := tt.Find(absent); ok {
			t.Fatalf("1280px Watch-Later default view must not show %q", absent)
		}
	}
	if !tt.HasText("源站已失效 · 仅本地可用") || !tt.HasText("已取消收藏") || !tt.HasText("已在媒体库") {
		t.Fatal("expected Watch-Later semantic status badges to render")
	}

	// Switching to "已取消收藏" reveals the contextual action bar & "一键清理已取消收藏" button.
	testutil.NoError(t, tt.Click("稍后再看分组：已取消收藏"))
	tt.Frame()
	for _, lbl := range []string{"已取消收藏操作栏", "一键清理已取消收藏"} {
		if _, ok := tt.Find(lbl); !ok {
			t.Fatalf("1280px removed_from_account view missing %q", lbl)
		}
	}

	// Narrow 720px on "已取消收藏": no context panel, zero horizontal overflow, clean button visible.
	narrow := newTestTester(app.View, 720, 860)
	narrow.Frame()
	if _, ok := narrow.Find("上下文侧栏"); ok {
		t.Fatal("720px narrow Watch-Later should hide context sidebar")
	}
	center, okC := narrow.Find("中栏内容")
	if !okC || center.X+center.W > 720.5 {
		t.Fatalf("720px Watch-Later overflowed horizontally: %+v", center)
	}
	for _, lbl := range []string{"稍后再看窄窗筛选区", "稍后再看分组：仅本地可用", "稍后再看来源筛选", "已取消收藏操作栏", "一键清理已取消收藏", "同步最新状态"} {
		r, ok := narrow.Find(lbl)
		if !ok || r.X+r.W > 720.5 {
			t.Fatalf("720px narrow Watch-Later missing or clipped %q: ok=%v rect=%+v", lbl, ok, r)
		}
	}
	for _, absent := range []string{"稍后再看分组：已看完", "清理已看完", "清理已取消收藏", "稍后再看视图切换", "稍后再看窄窗：按作者聚合", "稍后再看侧栏：按作者聚合"} {
		if _, ok := narrow.Find(absent); ok {
			t.Fatalf("720px narrow Watch-Later must not show %q", absent)
		}
	}

	// Returning to "待整理" hides "一键清理已取消收藏".
	testutil.NoError(t, tt.Click("稍后再看分组：待整理"))
	tt.Frame()
	if _, ok := tt.Find("一键清理已取消收藏"); ok {
		t.Fatal("一键清理已取消收藏 must be hidden outside 已取消收藏 bucket")
	}
}

func TestWatchLaterAuthorPanelRetryPreservesItems(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()
	app.Navigate(RouteWatchLater)
	stub.authorsErr = os.ErrPermission
	app.filterWatchLaterByAuthor("bilibili", "88001", "")
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	if len(app.WatchLater.Items) != 1 || !strings.Contains(app.WatchLater.LoadError, "来源加载失败") {
		t.Fatal("expected author error alongside loaded items")
	}
	stub.authorsErr = nil
	testutil.NoError(t, tt.Click("重试加载稍后再看"))
	tt.Frame()
	if _, ok := tt.Find("稍后再看来源：bilibili:88001"); !ok || app.WatchLater.LoadError != "" {
		t.Fatal("retry did not restore author list")
	}
}

func TestWatchLaterSiteAndSourceFilters(t *testing.T) {
	t.Parallel()
	for _, width := range []int{720, 1000, 1280} {
		app, _, cleanup := newWatchLaterTestApp(t)
		defer cleanup()
		app.Navigate(RouteWatchLater)
		tt := newTestTester(app.View, width, 860)
		tt.Frame()
		click := func(label string) {
			t.Helper()
			if err := tt.Click(label); err != nil {
				t.Fatalf("width %d: %v", width, err)
			}
			tt.Frame()
		}
		if width >= 1000 {
			if _, ok := tt.Find("稍后再看来源：weibo:55002"); !ok {
				t.Fatal("missing permanent source list")
			}
		}
		click("稍后再看站点筛选：B 站")
		if _, ok := tt.Find("稍后再看来源：weibo:55002"); ok {
			t.Fatal("other site still visible")
		}
		for _, label := range []string{"稍后再看切换：按作者", "稍后再看切换：时间线"} {
			if _, ok := tt.Find(label); ok {
				t.Fatalf("unexpected view toggle %s", label)
			}
		}
		if width < 1000 {
			click("稍后再看来源筛选")
		}
		click("稍后再看来源：bilibili:88001")
		if app.WatchLater.AuthorFilter != "88001" || app.WatchLater.AuthorFilterSite != "bilibili" {
			t.Fatal("source did not filter author")
		}
		if width >= 1000 {
			click("稍后再看全部来源")
		} else {
			click("清除来源筛选")
		}
		if app.WatchLater.AuthorFilter != "" || app.WatchLater.SiteFilter != "bilibili" {
			t.Fatal("clearing source should retain site")
		}
	}
}

func TestWatchLaterSourceActions(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()
	app.Navigate(RouteWatchLater)

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	testutil.NoError(t, tt.Click("稍后再看来源：bilibili:88001"))
	tt.Frame()
	for _, absent := range []string{"稍后再看视图切换", "稍后再看窄窗：按作者聚合", "稍后再看侧栏：按作者聚合"} {
		if _, ok := tt.Find(absent); ok {
			t.Fatalf("source filter toolbar must not show %q", absent)
		}
	}

	authorKey := "bilibili:88001"
	for _, lbl := range []string{
		"稍后再看来源操作：" + authorKey,
		"查看作者主页：" + authorKey,
		"订阅并转入作者：" + authorKey,
		"清空该作者：" + authorKey,
	} {
		if _, ok := tt.Find(lbl); !ok {
			t.Fatalf("source filter missing %q", lbl)
		}
	}
	if !tt.HasText("1 条仅本地可用") {
		t.Fatal("expected orphan count pill for filtered source")
	}

	// Clicking "订阅并转入全部 N 条" opens Subscribe Picker pre-checked for Watch-Later import.
	testutil.NoError(t, tt.Click("订阅并转入作者："+authorKey))
	tt.Frame()
	if !app.SubscribePicker.Open || !app.SubscribePicker.WatchLaterPromote || app.SubscribePicker.WatchLaterCount.CachedCount != 3 {
		t.Fatalf("subscribe picker state = %+v, want open + WatchLaterPromote=true + CachedCount=3", app.SubscribePicker)
	}
	if _, ok := tt.Find("加入订阅同时导入稍后再看复选框"); !ok {
		t.Fatal("subscribe picker missing Watch-Later auto-import checkbox")
	}
	app.closeSubscribePicker()
	tt.Frame()

	// Clicking "清空该作者" for an author with orphans opens the orphan-aware modal.
	testutil.NoError(t, tt.Click("清空该作者："+authorKey))
	tt.Frame()
	if !app.WatchLater.AuthorClean.Open {
		t.Fatal("expected AuthorClean modal to open")
	}
	if _, ok := tt.Find("归档孤本并清空作者"); !ok {
		t.Fatal("expected safe orphan-archive primary CTA in AuthorClean modal")
	}
	_ = stub
}

func TestWatchLaterOrphanProtectionDeleteModal(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()
	app.Navigate(RouteWatchLater)

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	// Request deleting the rescued orphan: must NOT call DeleteWatchLaterItems directly; must open modal.
	app.requestDeleteWatchLaterItem(stub.items[0])
	tt.Frame()
	if len(stub.deleteCalls) != 0 {
		t.Fatalf("expected 0 direct delete calls for orphan, got %d", len(stub.deleteCalls))
	}
	if !app.WatchLater.OrphanDelete.Open {
		t.Fatal("expected OrphanDelete modal to open")
	}
	for _, lbl := range []string{"孤本保护删除弹窗", "孤本转入媒体库永久归档", "确认永久删除孤本"} {
		if _, ok := tt.Find(lbl); !ok {
			t.Fatalf("orphan delete modal missing %q", lbl)
		}
	}

	// Primary safe CTA: promote to permanent Media Library without deleting.
	testutil.NoError(t, tt.Click("孤本转入媒体库永久归档"))
	tt.Frame()
	if len(stub.promoteKeys) != 1 || len(stub.deleteCalls) != 0 {
		t.Fatalf("promoteKeys=%v deleteCalls=%v, want 1 promote and 0 deletes", stub.promoteKeys, stub.deleteCalls)
	}

	// Re-open and explicitly confirm permanent delete -> allowDeleteOrphans MUST be true.
	app.requestDeleteWatchLaterItem(stub.items[0])
	tt.Frame()
	testutil.NoError(t, tt.Click("确认永久删除孤本"))
	tt.Frame()
	if len(stub.deleteCalls) != 1 || !stub.deleteCalls[0].allowOrphans {
		t.Fatalf("expected explicit orphan delete with allowOrphans=true, got %+v", stub.deleteCalls)
	}
}

func TestWatchLaterBatchCleanAndVerifyBanner(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()

	stub.mu.Lock()
	stub.verifyStatus = service.WatchLaterVerifyStatusDTO{
		TaskID:             "wl_verify_42",
		State:              service.WatchLaterVerifyRunning,
		Checked:            3,
		Total:              12,
		CurrentSite:        "bilibili",
		CurrentTitle:       "核验中的视频",
		RemovedFromAccount: 2,
		UpstreamDeleted:    1,
	}
	stub.mu.Unlock()
	app.Navigate(RouteWatchLater)

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	if !tt.HasText("正在逐条核验失效状态 (3/12)") {
		t.Fatal("expected running verification progress banner")
	}
	testutil.NoError(t, tt.Click("暂停逐条核验"))
	tt.Frame()
	if stub.pauseCalls != 1 || app.WatchLater.VerifyStatus.State != service.WatchLaterVerifyPaused {
		t.Fatalf("pauseCalls=%d state=%s", stub.pauseCalls, app.WatchLater.VerifyStatus.State)
	}
	testutil.NoError(t, tt.Click("继续逐条核验"))
	tt.Frame()
	if stub.resumeCalls != 1 || app.WatchLater.VerifyStatus.State != service.WatchLaterVerifyRunning {
		t.Fatalf("resumeCalls=%d state=%s", stub.resumeCalls, app.WatchLater.VerifyStatus.State)
	}
	testutil.NoError(t, tt.Click("取消逐条核验"))
	tt.Frame()
	if stub.cancelCalls != 1 {
		t.Fatalf("cancelCalls=%d, want 1", stub.cancelCalls)
	}

	// Switch to "已取消收藏" and open batch clean modal ("一键清理已取消收藏"):
	// dry-run preview skips orphans by default.
	testutil.NoError(t, tt.Click("稍后再看分组：已取消收藏"))
	tt.Frame()
	testutil.NoError(t, tt.Click("一键清理已取消收藏"))
	tt.Frame()
	if !app.WatchLater.CleanModal.Open || app.WatchLater.CleanModal.IncludeOrphans {
		t.Fatalf("clean modal state = %+v", app.WatchLater.CleanModal)
	}
	if !tt.HasText("清理已取消收藏的条目") {
		t.Fatal("expected clean modal title for removed_from_account")
	}
	if !tt.HasText("自动跳过 1 条源站已失效的本机孤本") {
		t.Fatal("expected clean modal to show skipped orphan protection notice")
	}
	testutil.NoError(t, tt.Click("确认批量清理稍后再看"))
	tt.Frame()
	if len(stub.cleanCalls) < 2 {
		t.Fatalf("expected dry-run + execute clean calls, got %+v", stub.cleanCalls)
	}
	last := stub.cleanCalls[len(stub.cleanCalls)-1]
	if last.DryRun || last.IncludeOrphans || last.Mode != service.WatchLaterCleanModeRemovedFromAccount {
		t.Fatalf("unexpected execute clean opts: %+v", last)
	}
}

func TestWatchLaterSubscribePickerAutoImportAndUserPagePill(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()

	// 1. User Page for unsubscribed creator with cached Watch-Later items shows subtle hint pill.
	app.CurrentUser = &bilibili.UserSpace{
		Mid:   88001,
		Name:  "抢救创作者A",
		Level: 6,
	}
	app.Navigate(RouteUser)
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	pillLabel := "用户页稍后再看提示：bilibili:88001"
	if _, ok := tt.Find(pillLabel); !ok {
		t.Fatalf("expected Watch-Later hint pill %q on unsubscribed User Page", pillLabel)
	}

	// Clicking the pill opens Subscribe Picker with auto-import checked by default.
	testutil.NoError(t, tt.Click(pillLabel))
	tt.Frame()
	if !app.SubscribePicker.Open || !app.SubscribePicker.WatchLaterPromote {
		t.Fatalf("expected SubscribePicker open + WatchLaterPromote=true, got %+v", app.SubscribePicker)
	}
	if !tt.HasText("同时导入稍后再看中该作者的 3 条已缓存内容（免重下，约 320 MB）") {
		t.Fatal("expected exact Watch-Later auto-import checkbox copy in Subscribe Picker")
	}

	// Confirming "新建订阅" promotes all cached Watch-Later items for that author.
	testutil.NoError(t, tt.Click("新建订阅"))
	tt.Frame()
	if len(stub.promoteAuthors) != 1 || stub.promoteAuthors[0] != "bilibili:88001" {
		t.Fatalf("expected PromoteWatchLaterByAuthor(bilibili:88001), got %v", stub.promoteAuthors)
	}

	// Once subscribed, User Page hint pill disappears.
	if _, ok := tt.Find(pillLabel); ok {
		t.Fatal("subscribed creator User Page must not show Watch-Later unsubscribed hint pill")
	}

	// Unchecking the checkbox skips promotion on subscribe.
	stub.mu.Lock()
	stub.authorCounts["weibo:55002"] = service.WatchLaterAuthorCountDTO{Site: "weibo", AuthorUID: "55002", TotalCount: 2, CachedCount: 2, TotalBytes: 48 << 20}
	stub.mu.Unlock()
	app.OpenSubscribePicker(subscription.AccountRef{Site: "weibo", UID: "55002", Name: "摄影博主B"})
	app.SubscribePicker.WatchLaterPromote = false
	tt.Frame()
	testutil.NoError(t, tt.Click("新建订阅"))
	tt.Frame()
	if len(stub.promoteAuthors) != 1 {
		t.Fatalf("expected no promotion when checkbox unchecked, got %v", stub.promoteAuthors)
	}
}

func TestWatchLaterNoListShortcutsAndIMESafety(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()
	app.Navigate(RouteWatchLater)

	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()

	for _, key := range []ui.Key{ui.KeyJ, ui.KeyK, ui.KeyDown, ui.KeyUp, ui.KeyEnter, ui.KeyE, ui.KeyP, ui.KeyL, ui.KeyS, ui.KeyDelete} {
		tt.Key(0, key)
		tt.Frame()
		if app.WatchLater.SelectedKey != "" || len(stub.statePatches) != 0 || len(stub.promoteKeys) != 0 ||
			app.WatchLater.OrphanDelete.Open || app.SubscribePicker.Open || app.PlayerOverlay.Open || app.ImageViewer.Open {
			t.Fatalf("key %v triggered a watch-later list action", key)
		}
	}

	// IME composition / focused search input MUST suppress all single-key shortcuts!
	prevPromote := len(stub.promoteKeys)
	prevSelected := app.WatchLater.SelectedKey
	testutil.NoError(t, tt.Click("稍后再看搜索框"))
	tt.Frame()
	tt.Compose("j", 1)
	tt.Key(0, ui.KeyJ)
	tt.Key(0, ui.KeyL)
	tt.Key(0, ui.KeyDelete)
	tt.Frame()
	if app.WatchLater.SelectedKey != prevSelected || len(stub.promoteKeys) != prevPromote || app.WatchLater.OrphanDelete.Open {
		t.Fatal("keyboard shortcuts fired while search input was focused/composing!")
	}
}

func TestWatchLaterSettingsEventCoalescingAndOfflineProgress(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()

	// 1. Event coalescing key for EventWatchLaterUpdated and burst collapsing.
	ev := service.Event{Type: service.EventWatchLaterUpdated, Site: "bilibili", Message: "progress:1"}
	if got := backendEventCoalesceKey(ev); got != "watchlater" {
		t.Fatalf("backendEventCoalesceKey(EventWatchLaterUpdated) = %q, want watchlater", got)
	}
	var flushCount int
	var flushed []func()
	app.enqueueBackendEvent(ev, func(fn func()) {
		flushCount++
		flushed = append(flushed, fn)
	})
	app.enqueueBackendEvent(service.Event{Type: service.EventWatchLaterUpdated, Site: "weibo", Message: "progress:2"}, func(fn func()) {
		flushCount++
		flushed = append(flushed, fn)
	})
	if flushCount != 1 {
		t.Fatalf("expected burst of EventWatchLaterUpdated to coalesce into 1 queued flush, got %d", flushCount)
	}
	for _, fn := range flushed {
		fn()
	}

	// 2. Settings › 稍后再看 renders & persists toggles + rejects relative dir.
	app.Navigate(RouteSettings)
	app.SettingsCategory = "watchlater"
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	for _, lbl := range []string{
		"开关稍后再看后台同步",
		"稍后再看开关哔哩哔哩",
		"稍后再看开关抖音",
		"稍后再看开关微博",
		"稍后再看开关X",
		"选择稍后再看同步间隔",
		"稍后再看缓存目录输入框",
	} {
		if _, ok := tt.Find(lbl); !ok {
			t.Fatalf("Settings › 稍后再看 missing %q", lbl)
		}
	}
	if _, ok := tt.Find("选择稍后再看软上限"); ok {
		t.Fatal("obsolete cache limit still visible")
	}
	if _, ok := tt.Find("开关90%自动标为已看完"); ok {
		t.Fatal("Settings › 稍后再看 must not show removed 90% auto-done toggle")
	}
	app.WatchLater.DirInput = "relative/not-abs"
	app.applyWatchLaterDirSetting()
	if app.WatchLater.DirError == "" {
		t.Fatal("expected relative WatchLater.Dir to be rejected with inline error")
	}

	// 3. Offline Watch-Later multi-page image viewer resolves via WatchLaterMediaPath & persists ResumePage.
	app.openWatchLaterMedia(stub.items[1])
	if !app.ImageViewer.Open || app.ImageViewer.WatchLaterKey != stub.items[1].ItemKey {
		t.Fatalf("expected offline Watch-Later image viewer open, got %+v", app.ImageViewer)
	}
	app.ImageViewer.Index = 1
	app.onImageViewerPageChanged(1)
	if upd, ok := stub.progressUpdates[stub.items[1].ItemKey]; !ok || upd.ResumePage == nil || *upd.ResumePage != 2 {
		t.Fatalf("expected ResumePage=2 persisted via UpdateWatchLaterProgress, got %+v", stub.progressUpdates)
	}
	app.closeImageViewer()
	if app.ImageViewer.WatchLaterKey != "" {
		t.Fatal("closeImageViewer did not clear WatchLaterKey")
	}
}

func TestWatchLaterPlayerEndOfPlaybackDedupeAndMultiPProgress(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()

	// Part A: Holding at playback end across repeated View() frames must persist
	// progress only once (no infinite SQLite write / redraw storm) and dedupe on close.
	singleKey := stub.items[0].ItemKey
	if err := app.player.LoadDecoder("single.mp4", player.NewSynthDecoder(320, 180, 10*time.Second, 30)); err != nil {
		t.Fatalf("LoadDecoder: %v", err)
	}
	if err := app.player.Seek(10.0); err != nil {
		t.Fatalf("Seek to end: %v", err)
	}
	app.player.Pause()
	app.PlayerOverlay.Open = true
	app.PlayerOverlay.ItemKey = singleKey
	app.PlayerOverlay.WatchLaterKey = singleKey
	app.PlayerOverlay.WatchLaterDurationSec = 10
	app.PlayerOverlay.Segments = []string{"single.mp4"}
	app.PlayerOverlay.Segment = 0
	app.PlayerOverlay.LoopPaused = false

	tt := newTestTester(app.View, 1280, 860)
	for i := 0; i < 5; i++ {
		tt.Frame()
	}
	stub.mu.Lock()
	singleCalls := len(stub.progressCalls[singleKey])
	stub.mu.Unlock()
	if singleCalls != 1 {
		t.Fatalf("expected end-of-playback View() loop to persist once, got %d writes", singleCalls)
	}
	app.closePlayerOverlay()
	stub.mu.Lock()
	afterCloseCalls := len(stub.progressCalls[singleKey])
	stub.mu.Unlock()
	if afterCloseCalls != 1 {
		t.Fatalf("expected closePlayerOverlay at same end position to dedupe, got %d writes", afterCloseCalls)
	}

	// Part B: Multi-P video resume near-end uses part duration (not total), and reaching
	// >=90% on P1 or final part P3 persists resume position without overwriting DurationSec
	// or auto-marking done.
	multiKey := "bilibili:video:BV1wlMultiP03"
	multiItem := service.WatchLaterItemDTO{
		ItemKey:     multiKey,
		Site:        "bilibili",
		Kind:        "video",
		RawID:       "BV1wlMultiP03",
		AuthorUID:   "88001",
		AuthorName:  "抢救创作者A",
		Title:       "三集系列课程",
		MediaKind:   "video",
		InboxState:  service.WatchLaterInboxUnread,
		CacheState:  service.WatchLaterCacheCached,
		RemoteState: service.WatchLaterRemoteActive,
		ResumePart:  2,
		ResumeSec:   599,
		DurationSec: 1800,
		CachedItem: &library.ItemMetadata{
			ItemKey: multiKey,
			Site:    "bilibili",
			Kind:    "video",
			Title:   "三集系列课程",
			Parts: []library.VideoPartRecord{
				{Page: 1, Title: "P1", File: "p1.mp4", Duration: 600},
				{Page: 2, Title: "P2", File: "p2.mp4", Duration: 600},
				{Page: 3, Title: "P3", File: "p3.mp4", Duration: 600},
			},
		},
	}
	stub.mu.Lock()
	stub.items = append(stub.items, multiItem)
	stub.mediaPaths[multiKey+"::p1.mp4"] = filepath.Join(t.TempDir(), "missing-p1.mp4")
	stub.mediaPaths[multiKey+"::p2.mp4"] = filepath.Join(t.TempDir(), "missing-p2.mp4")
	stub.mediaPaths[multiKey+"::p3.mp4"] = filepath.Join(t.TempDir(), "missing-p3.mp4")
	stub.mu.Unlock()

	app.openWatchLaterResolvedMedia(multiItem)
	if app.PlayerOverlay.Segment != 1 {
		t.Fatalf("expected multi-P resume on P2 (index 1), got %d", app.PlayerOverlay.Segment)
	}
	if app.PlayerOverlay.PendingSeekSec != 0 {
		t.Fatalf("expected P2 resume at 599s/600s to reset PendingSeekSec to 0 (using part duration), got %.1f", app.PlayerOverlay.PendingSeekSec)
	}

	app.PlayerOverlay.Open = true
	app.PlayerOverlay.WatchLaterKey = multiKey
	app.PlayerOverlay.WatchLaterDurationSec = 1800
	app.PlayerOverlay.Segments = []string{"p1.mp4", "p2.mp4", "p3.mp4"}
	app.PlayerOverlay.Segment = 0
	app.PlayerOverlay.watchLaterLastSavedAt = time.Time{}
	app.PlayerOverlay.watchLaterLastSavedPart = 0

	app.maybePersistWatchLaterPlayerProgress(player.StateSnapshot{
		Open:        true,
		PositionSec: 570,
		DurationSec: 600,
	}, true)

	stub.mu.Lock()
	p1Calls := append([]service.WatchLaterProgressUpdate(nil), stub.progressCalls[multiKey]...)
	p1States := append([]service.WatchLaterStatePatch(nil), stub.stateCalls[multiKey]...)
	stub.mu.Unlock()
	if len(p1Calls) != 1 {
		t.Fatalf("expected 1 progress write for P1, got %d", len(p1Calls))
	}
	if p1Calls[0].DurationSec != nil {
		t.Fatalf("multi-P P1 must NOT overwrite DurationSec, got %d", *p1Calls[0].DurationSec)
	}
	if len(p1States) != 0 {
		t.Fatalf("multi-P P1 at 95%% must NOT mark done, got state calls %+v", p1States)
	}

	// Advance to final segment P3: reaching >=90% persists ResumePart/ResumeSec and NEVER marks done.
	app.PlayerOverlay.Segment = 2
	app.PlayerOverlay.watchLaterLastSavedAt = time.Time{}
	app.PlayerOverlay.watchLaterLastSavedPart = 0
	app.maybePersistWatchLaterPlayerProgress(player.StateSnapshot{
		Open:        true,
		PositionSec: 570,
		DurationSec: 600,
	}, true)
	app.maybePersistWatchLaterPlayerProgress(player.StateSnapshot{
		Open:        true,
		PositionSec: 595,
		DurationSec: 600,
	}, true)

	stub.mu.Lock()
	p3Calls := append([]service.WatchLaterProgressUpdate(nil), stub.progressCalls[multiKey]...)
	p3States := append([]service.WatchLaterStatePatch(nil), stub.stateCalls[multiKey]...)
	stub.mu.Unlock()
	if len(p3Calls) != 3 || p3Calls[2].ResumePart == nil || *p3Calls[2].ResumePart != 3 || p3Calls[2].ResumeSec == nil || *p3Calls[2].ResumeSec != 595 {
		t.Fatalf("expected P3 progress writes preserved, got %+v", p3Calls)
	}
	if len(p3States) != 0 {
		t.Fatalf("final P3 >=90%% must NOT auto-mark done, got %+v", p3States)
	}

	// Part C: Legacy item with InboxState='done' still renders cleanly in 待整理 without "已看完" badge/text.
	legacyItem := service.WatchLaterItemDTO{
		ItemKey:     "bilibili:video:BV1wlLegacyDone",
		Site:        "bilibili",
		Kind:        "video",
		RawID:       "BV1wlLegacyDone",
		AuthorUID:   "88001",
		AuthorName:  "抢救创作者A",
		Title:       "旧数据已看完兼容展示条目",
		MediaKind:   "video",
		InboxState:  service.WatchLaterInboxDone,
		CacheState:  service.WatchLaterCacheCached,
		RemoteState: service.WatchLaterRemoteActive,
		ResumeSec:   125,
		DurationSec: 300,
	}
	stub.mu.Lock()
	stub.items = []service.WatchLaterItemDTO{legacyItem}
	stub.mu.Unlock()
	app.WatchLater.Group = normalizeWatchLaterGroup(service.WatchLaterGroupDone)
	if app.WatchLater.Group != service.WatchLaterGroupTodo {
		t.Fatalf("legacy group 'done' must normalize to 'todo', got %q", app.WatchLater.Group)
	}
	app.Navigate(RouteWatchLater)
	tt.Frame()
	if !tt.HasText("旧数据已看完兼容展示条目") {
		t.Fatal("legacy done item must still render in 待整理")
	}
	if !tt.HasText("看到 02:05") {
		t.Fatal("legacy done item must render resume time rather than 已看完")
	}
	if tt.HasText("· 已看完") {
		t.Fatal("legacy done item must not render 已看完 resume label")
	}
}

func TestWatchLaterPromotePartialAndFullFailureHandling(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()

	orphan1 := stub.items[0]
	nonOrphan := stub.items[1]

	// 1. Orphan delete modal total failure (err == nil, res.Failed == 1):
	//    must keep modal open with error, NOT delete non-orphans, and NOT show success toast.
	stub.mu.Lock()
	stub.promoteItemsResp = &service.WatchLaterPromoteResult{
		Failed: 1,
		Items: []service.WatchLaterPromoteItemResult{
			{ItemKey: orphan1.ItemKey, Status: "failed", Error: "SHA-256 校验失败"},
		},
	}
	stub.mu.Unlock()

	app.Navigate(RouteWatchLater)
	app.BannerInfo = ""
	app.BannerError = ""
	app.WatchLater.OrphanDelete = WatchLaterOrphanDeleteState{
		Open:    true,
		Items:   []service.WatchLaterItemDTO{orphan1},
		AllKeys: []string{orphan1.ItemKey, nonOrphan.ItemKey},
	}
	tt := newTestTester(app.View, 1280, 860)
	tt.Frame()
	testutil.NoError(t, tt.Click("孤本转入媒体库永久归档"))
	tt.Frame()

	if !app.WatchLater.OrphanDelete.Open {
		t.Fatal("OrphanDelete modal closed despite total promote failure")
	}
	if !strings.Contains(app.WatchLater.OrphanDelete.Error, "SHA-256 校验失败") {
		t.Fatalf("expected OrphanDelete.Error to contain failure reason, got %q", app.WatchLater.OrphanDelete.Error)
	}
	if len(stub.deleteCalls) != 0 {
		t.Fatalf("non-orphan items must not be deleted when orphan promote fails, got %+v", stub.deleteCalls)
	}
	if app.BannerInfo != "" {
		t.Fatalf("unexpected success toast on promote failure: %q", app.BannerInfo)
	}

	// 2. Orphan delete modal partial failure (1 archived, 1 failed):
	//    must keep failed orphan open, report error notification, and not delete non-orphans.
	orphan2 := orphan1
	orphan2.ItemKey = "bilibili:video:BV1wlOrphan02"
	orphan2.RawID = "BV1wlOrphan02"
	stub.mu.Lock()
	stub.promoteItemsResp = &service.WatchLaterPromoteResult{
		Promoted: 1,
		Failed:   1,
		Items: []service.WatchLaterPromoteItemResult{
			{ItemKey: orphan1.ItemKey, Status: "promoted"},
			{ItemKey: orphan2.ItemKey, Status: "failed", Error: "源文件缺失"},
		},
	}
	stub.mu.Unlock()

	app.BannerInfo = ""
	app.BannerError = ""
	app.WatchLater.OrphanDelete = WatchLaterOrphanDeleteState{
		Open:    true,
		Items:   []service.WatchLaterItemDTO{orphan1, orphan2},
		AllKeys: []string{orphan1.ItemKey, orphan2.ItemKey, nonOrphan.ItemKey},
	}
	app.promoteOrphansFromDeleteModal()
	if !app.WatchLater.OrphanDelete.Open {
		t.Fatal("OrphanDelete modal closed despite partial promote failure")
	}
	if len(app.WatchLater.OrphanDelete.Items) != 1 || app.WatchLater.OrphanDelete.Items[0].ItemKey != orphan2.ItemKey {
		t.Fatalf("expected only failed orphan to remain in modal, got %+v", app.WatchLater.OrphanDelete.Items)
	}
	if !strings.Contains(app.WatchLater.OrphanDelete.Error, "源文件缺失") || !strings.Contains(app.BannerError, "源文件缺失") {
		t.Fatalf("expected partial failure error in modal (%q) and banner (%q)", app.WatchLater.OrphanDelete.Error, app.BannerError)
	}
	if len(stub.deleteCalls) != 0 {
		t.Fatalf("non-orphan items must not be deleted on partial orphan failure, got %+v", stub.deleteCalls)
	}

	// 3. Author clean (promoteOrphansFirst=true) with total orphan failure must keep modal open and not delete.
	stub.mu.Lock()
	stub.promoteItemsResp = &service.WatchLaterPromoteResult{
		Failed: 1,
		Items: []service.WatchLaterPromoteItemResult{
			{ItemKey: orphan1.ItemKey, Status: "failed", Error: "符号链接被拒绝"},
		},
	}
	stub.mu.Unlock()
	app.BannerInfo = ""
	app.BannerError = ""
	app.openWatchLaterAuthorCleanModal(stub.authors[0])
	app.executeWatchLaterAuthorClean(true)
	if !app.WatchLater.AuthorClean.Open {
		t.Fatal("AuthorClean modal closed despite total orphan promote failure")
	}
	if !strings.Contains(app.WatchLater.AuthorClean.Error, "符号链接被拒绝") {
		t.Fatalf("expected AuthorClean.Error to surface reason, got %q", app.WatchLater.AuthorClean.Error)
	}
	if len(stub.deleteCalls) != 0 {
		t.Fatalf("AuthorClean must not delete when all orphans failed promotion, got %+v", stub.deleteCalls)
	}

	// 4. promoteWatchLaterByAuthor and promoteWatchLaterAfterSubscribe surface res.Failed > 0 via notifyError.
	stub.mu.Lock()
	stub.promoteAuthorResp = &service.WatchLaterPromoteResult{
		Promoted: 1,
		Failed:   1,
		Items: []service.WatchLaterPromoteItemResult{
			{ItemKey: orphan1.ItemKey, Status: "failed", Error: "目标目录冲突"},
		},
	}
	stub.mu.Unlock()
	app.BannerInfo = ""
	app.BannerError = ""
	app.promoteWatchLaterByAuthor(stub.authors[0])
	if !strings.Contains(app.BannerError, "目标目录冲突") || app.BannerInfo != "" {
		t.Fatalf("promoteWatchLaterByAuthor did not surface failure: err=%q info=%q", app.BannerError, app.BannerInfo)
	}
	app.BannerInfo = ""
	app.BannerError = ""
	app.promoteWatchLaterAfterSubscribe(subscription.AccountRef{Site: "bilibili", UID: "88001", Name: "抢救创作者A"}, "已新建订阅：抢救创作者A")
	if !strings.Contains(app.BannerError, "目标目录冲突") || app.BannerInfo != "" {
		t.Fatalf("promoteWatchLaterAfterSubscribe did not surface failure: err=%q info=%q", app.BannerError, app.BannerInfo)
	}

	// 5. Opening a text-only unread Watch-Later item transitions state via SetWatchLaterState(in_progress).
	textKey := "weibo:dynamic:wb_text_only_01"
	textItem := service.WatchLaterItemDTO{
		ItemKey:     textKey,
		Site:        "weibo",
		Kind:        "dynamic",
		RawID:       "wb_text_only_01",
		Title:       "纯文本长文笔记",
		InboxState:  service.WatchLaterInboxUnread,
		CacheState:  service.WatchLaterCacheCached,
		RemoteState: service.WatchLaterRemoteActive,
		CachedItem: &library.ItemMetadata{
			ItemKey: textKey,
			Site:    "weibo",
			Kind:    "dynamic",
			Title:   "纯文本长文笔记",
			Text:    "这是一条纯文本稍后再看内容。",
		},
	}
	app.openWatchLaterResolvedMedia(textItem)
	if !app.WatchLater.ReaderModal.Open {
		t.Fatal("expected text-only Watch-Later item to open ReaderModal")
	}
	stub.mu.Lock()
	textPatch, patched := stub.statePatches[textKey]
	textProgCalls := len(stub.progressCalls[textKey])
	stub.mu.Unlock()
	if !patched || textPatch.InboxState == nil || *textPatch.InboxState != service.WatchLaterInboxInProgress {
		t.Fatalf("expected text-only unread item to mark in_progress via SetWatchLaterState, got %+v", textPatch)
	}
	if textProgCalls != 0 {
		t.Fatalf("expected text-only unread item not to send no-op UpdateWatchLaterProgress, got %d calls", textProgCalls)
	}
}

func TestWatchLaterAuthorFilterClickDoesNotPanicMidList(t *testing.T) {
	t.Parallel()

	t.Run("source sidebar multi-row click builds remaining rows without panic", func(t *testing.T) {
		t.Parallel()
		app, stub, cleanup := newWatchLaterTestApp(t)
		defer cleanup()

		// Populate >=10 authors so clicking row 0 still has subsequent rows in the
		// same mygo/ui.buildList loop (reproducing the live list.go:912 nil panic).
		now := time.Now().Unix()
		authors := make([]service.WatchLaterAuthorDTO, 0, 10)
		authors = append(authors, stub.authors...)
		for i := 0; i < 8; i++ {
			authors = append(authors, service.WatchLaterAuthorDTO{
				Site:               "bilibili",
				AuthorUID:          "9900" + string(rune('1'+i)),
				AuthorName:         "测试作者" + string(rune('A'+i)),
				TotalCount:         2,
				CachedCount:        2,
				TotalBytes:         16 << 20,
				LatestBookmarkedAt: now - int64((i+3)*3600),
			})
		}
		stub.mu.Lock()
		stub.authors = authors
		stub.mu.Unlock()

		app.Navigate(RouteWatchLater)

		tt := newTestTester(app.View, 1280, 900)
		tt.Frame()
		prevAuthorsList := app.WatchLater.AuthorsListState
		prevList := app.WatchLater.ListState

		if err := tt.Click("稍后再看来源：bilibili:88001"); err != nil {
			t.Fatalf("click source row failed: %v", err)
		}
		tt.Frame()

		if app.WatchLater.AuthorsListState == nil || app.WatchLater.AuthorsListState != prevAuthorsList {
			t.Fatalf("expected sidebar to keep its scroll state")
		}
		if app.WatchLater.ListState == nil || app.WatchLater.ListState == prevList {
			t.Fatalf("expected ListState to be replaced by a fresh pointer")
		}
		if app.WatchLater.AuthorFilter != "88001" || app.WatchLater.AuthorFilterSite != "bilibili" {
			t.Fatalf("unexpected author filter: site=%q uid=%q", app.WatchLater.AuthorFilterSite, app.WatchLater.AuthorFilter)
		}
		if len(app.WatchLater.Items) != 1 || app.WatchLater.Items[0].ItemKey != "bilibili:video:BV1wlOrphan01" {
			t.Fatalf("expected filtered items for author 88001, got %+v", app.WatchLater.Items)
		}
	})

	t.Run("source sidebar single-row click finishes layout without panic", func(t *testing.T) {
		t.Parallel()
		app, stub, cleanup := newWatchLaterTestApp(t)
		defer cleanup()

		stub.mu.Lock()
		stub.authors = stub.authors[:1]
		stub.mu.Unlock()

		app.Navigate(RouteWatchLater)

		tt := newTestTester(app.View, 1280, 900)
		tt.Frame()

		if err := tt.Click("稍后再看来源：bilibili:88001"); err != nil {
			t.Fatalf("click sole source row failed: %v", err)
		}
		tt.Frame()

		if app.WatchLater.AuthorFilter != "88001" {
			t.Fatalf("expected AuthorFilter=88001, got %q", app.WatchLater.AuthorFilter)
		}
	})

	t.Run("time view multi-row author click builds remaining rows without panic", func(t *testing.T) {
		t.Parallel()
		app, stub, cleanup := newWatchLaterTestApp(t)
		defer cleanup()

		now := time.Now().Unix()
		extra := make([]service.WatchLaterItemDTO, 0, 10)
		extra = append(extra, stub.items...)
		for i := 0; i < 7; i++ {
			id := "BV1extra00" + string(rune('1'+i))
			extra = append(extra, service.WatchLaterItemDTO{
				ItemKey:      "bilibili:video:" + id,
				Site:         "bilibili",
				Kind:         "video",
				RawID:        id,
				AuthorUID:    "7700" + string(rune('1'+i)),
				AuthorName:   "其余创作者" + string(rune('A'+i)),
				Title:        "测试视频 " + id,
				MediaKind:    "video",
				BookmarkedAt: now - int64((i+4)*3600),
				InboxState:   service.WatchLaterInboxUnread,
				CacheState:   service.WatchLaterCacheCached,
				RemoteState:  service.WatchLaterRemoteActive,
			})
		}
		stub.mu.Lock()
		stub.items = extra
		stub.mu.Unlock()

		app.Navigate(RouteWatchLater)

		tt := newTestTester(app.View, 1280, 900)
		tt.Frame()

		if err := tt.Click("稍后再看作者：bilibili:video:BV1wlOrphan01"); err != nil {
			t.Fatalf("click item author button failed: %v", err)
		}
		tt.Frame()

		if app.WatchLater.AuthorFilter != "88001" || app.WatchLater.AuthorFilterSite != "bilibili" {
			t.Fatalf("unexpected author filter: site=%q uid=%q", app.WatchLater.AuthorFilterSite, app.WatchLater.AuthorFilter)
		}
		if len(app.WatchLater.Items) != 1 || app.WatchLater.Items[0].ItemKey != "bilibili:video:BV1wlOrphan01" {
			t.Fatalf("expected 1 filtered item for author 88001, got %+v", app.WatchLater.Items)
		}
	})

	t.Run("time view single-row author click finishes footer and layout without panic", func(t *testing.T) {
		t.Parallel()
		app, stub, cleanup := newWatchLaterTestApp(t)
		defer cleanup()

		stub.mu.Lock()
		stub.items = stub.items[:1]
		stub.mu.Unlock()

		app.Navigate(RouteWatchLater)

		tt := newTestTester(app.View, 1280, 900)
		tt.Frame()

		if err := tt.Click("稍后再看作者：bilibili:video:BV1wlOrphan01"); err != nil {
			t.Fatalf("click sole item author button failed: %v", err)
		}
		tt.Frame()

		if app.WatchLater.AuthorFilter != "88001" {
			t.Fatalf("expected AuthorFilter=88001, got %q", app.WatchLater.AuthorFilter)
		}
	})

	t.Run("nil list states initialize lazily without panic", func(t *testing.T) {
		t.Parallel()
		app, _, cleanup := newWatchLaterTestApp(t)
		defer cleanup()

		app.Navigate(RouteWatchLater)
		app.WatchLater.ListState = nil
		app.WatchLater.AuthorsListState = nil

		tt := newTestTester(app.View, 1280, 900)
		tt.Frame()
		if app.WatchLater.ListState == nil {
			t.Fatal("expected ListState to initialize lazily in time view")
		}

		app.WatchLater.AuthorsListState = nil
		app.refreshWatchLaterSync()
		tt.Frame()
		if app.WatchLater.AuthorsListState == nil {
			t.Fatal("expected AuthorsListState to initialize lazily in source sidebar")
		}

	})
}

func TestWatchLaterCachingProgressViewAndActions(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()
	stub.items[1].CacheState = service.WatchLaterCacheDownloading
	app.Navigate(RouteWatchLater)

	tt := newTestTester(app.View, 1280, 900)
	tt.Frame()
	if _, ok := tt.Find("稍后再看分组：缓存中 / 失败"); ok {
		t.Fatal("duplicate queue")
	}
	testutil.NoError(t, tt.Click("查看稍后再看任务：weibo:dynamic:wb_wl_img_01"))
	tt.Frame()
	if _, ok := tt.Find("待处理下载卡片：wl:dl-wl-paused-3"); !ok || app.CurrentRoute != RouteTasks {
		t.Fatal("network pause should open the matching attention card")
	}
	app.selectTasksLive()
	app.refreshWatchLaterTasksSync()
	if app.TasksSection != TasksSectionLive || app.taskFocusKey != "" {
		t.Fatal("refresh stole focus")
	}
	app.selectTasksDownloads()
	app.Tasks = []download.Task{{TaskID: "main", Status: "running", Source: "manual", Title: "普通下载"}}
	tt.Frame()
	for _, label := range []string{"下载任务列表", "下载来源：稍后再看", "暂停稍后再看任务：dl-wl-active-1", "取消稍后再看任务：dl-wl-queued-2", "暂停任务：main"} {
		if _, ok := tt.Find(label); !ok {
			t.Fatalf("missing %s", label)
		}
	}
	if app.activeWorkCount() != 3 || app.attentionDownloadTaskCount() != 3 {
		t.Fatal("incorrect active/attention partition")
	}
	testutil.NoError(t, tt.Click("下载来源：稍后再看"))
	tt.Frame()
	if tt.HasText("普通下载") {
		t.Fatal("filter did not apply")
	}
	for _, wantText := range []string{
		"42%",
		"128 MB / 304 MB",
		"4 MB/s",
		"分片 120/616",
	} {
		if !tt.HasText(wantText) {
			t.Fatalf("Watch-Later caching progress view missing text %q", wantText)
		}
	}

	// Expand per-file detail on downloading task and verify file breakdown renders.
	testutil.NoError(t, tt.Click("展开稍后再看任务详情：dl-wl-active-1"))
	tt.Frame()
	if _, ok := tt.Find("稍后再看任务详情面板：dl-wl-active-1"); !ok {
		t.Fatal("expected expanded task detail panel")
	}
	for _, wantFileText := range []string{"逐文件进度清单（3 个文件）", "已完成", "下载中", "合并校验中", "upos-sz-mirror.bilivideo.com"} {
		if !tt.HasText(wantFileText) {
			t.Fatalf("expanded detail missing %q", wantFileText)
		}
	}
	// Collapse detail cleanly.
	testutil.NoError(t, tt.Click("展开稍后再看任务详情：dl-wl-active-1"))
	tt.Frame()
	if _, ok := tt.Find("稍后再看任务详情面板：dl-wl-active-1"); ok {
		t.Fatal("expected task detail panel to collapse")
	}

	// Pause active task, resume paused task, cancel queued task, retry single failed task.
	testutil.NoError(t, tt.Click("暂停稍后再看任务：dl-wl-active-1"))
	tt.Frame()
	app.selectTasksAttentionDownloads()
	tt.Frame()
	testutil.NoError(t, tt.Click("继续稍后再看任务：dl-wl-paused-3"))
	app.selectTasksDownloads()
	tt.Frame()
	testutil.NoError(t, tt.Click("取消稍后再看任务：dl-wl-queued-2"))
	tt.Frame()
	if _, ok := tt.Find("待处理下载卡片：wl:dl-wl-failed-4"); ok {
		t.Fatal("failed card visible on active tab")
	}
	app.selectTasksAttentionDownloads()
	tt.Frame()
	for _, label := range []string{"待处理下载卡片：wl:dl-wl-failed-4", "待处理下载卡片：wl:dl-wl-partial-5"} {
		if _, ok := tt.Find(label); !ok {
			t.Fatalf("missing %s", label)
		}
	}
	if !tt.HasText("源站返回 HTTP 412 限流，请稍后重试") || !tt.HasText("源站已失效 · 仅本地可用") {
		t.Fatal("missing failed task details")
	}
	testutil.NoError(t, tt.Click("重试稍后再看任务：dl-wl-failed-4"))
	tt.Frame()

	stub.mu.Lock()
	gotPause := append([]string(nil), stub.pauseTaskCalls...)
	gotResume := append([]string(nil), stub.resumeTaskCalls...)
	gotCancel := append([]string(nil), stub.cancelTaskCalls...)
	stub.mu.Unlock()
	if len(gotPause) != 1 || gotPause[0] != "dl-wl-active-1" {
		t.Fatalf("pauseTaskCalls = %v, want [dl-wl-active-1]", gotPause)
	}
	if len(gotResume) != 2 || gotResume[0] != "dl-wl-paused-3" || gotResume[1] != "dl-wl-failed-4" {
		t.Fatalf("resumeTaskCalls = %v, want [dl-wl-paused-3 dl-wl-failed-4]", gotResume)
	}
	if len(gotCancel) != 1 || gotCancel[0] != "dl-wl-queued-2" {
		t.Fatalf("cancelTaskCalls = %v, want [dl-wl-queued-2]", gotCancel)
	}

	for label, want := range map[string]string{"移除": service.WatchLaterRetryOnSync, "忽略": service.WatchLaterIgnored} {
		testutil.NoError(t, tt.Click(label+"稍后再看任务：dl-wl-partial-5"))
		tt.Frame()
		action := stub.statePatches["weibo:dynamic:5090000005"].TaskAction
		if action == nil || *action != want || app.WatchLater.OrphanDelete.Open || len(stub.deleteCalls) > 0 {
			t.Fatalf("%s should only change the task action", label)
		}
	}

	// Item-only partial entry (TotalBytes == 0, Bytes > 0) renders "已下载 18 MB" rather than "0% (18 MB / 18 MB)".
	stub.mu.Lock()
	stub.tasksSnapshot.Failed = append(stub.tasksSnapshot.Failed, service.WatchLaterTaskEntry{
		ItemKey:      "x:dynamic:1890009999",
		Site:         "x",
		Kind:         "dynamic",
		RawID:        "1890009999",
		Title:        "无下载任务的本地部分缓存",
		Status:       "partial",
		Bytes:        18 << 20,
		TotalBytes:   0,
		ErrorMessage: "部分附件缺失",
	})
	stub.mu.Unlock()
	app.refreshWatchLaterTasksSync()
	tt.Frame()
	if !tt.HasText("已下载 18 MB") || tt.HasText("0% (18 MB / 18 MB)") {
		t.Fatal("item-only partial entry should render 已下载 18 MB without fabricating 0% (18 MB / 18 MB)")
	}

	testutil.NoError(t, tt.Click("全部重试失败的稍后再看"))
	tt.Frame()
	if len(stub.retryAllFailedSites) != 1 || stub.retryAllFailedSites[0] != "" {
		t.Fatal("task page inherited inbox filter")
	}
	app.selectTasksDownloads()
	tt.Frame()
	// "全部继续 (N)" resumes every paused task in one click (no per-task clicking).
	testutil.NoError(t, tt.Click("全部继续已暂停的稍后再看"))
	tt.Frame()
	app.refreshWatchLaterTasksSync()
	tt.Frame()
	stub.mu.Lock()
	resumeSites := append([]string(nil), stub.resumeAllPausedSites...)
	stillPaused := 0
	for _, e := range stub.tasksSnapshot.Active {
		if e.Status == "paused" {
			stillPaused++
		}
	}
	stub.mu.Unlock()
	if len(resumeSites) != 1 || resumeSites[0] != "" || stillPaused != 0 {
		t.Fatalf("resumeAllPaused sites=%v stillPaused=%d, want one all-site call and none paused", resumeSites, stillPaused)
	}
	if _, ok := tt.Find("全部继续已暂停的稍后再看"); ok {
		t.Fatal("全部继续 button should disappear once nothing is paused")
	}

	// "全部继续缓存" asks for confirmation first, then turns on the force-continue
	// override; the button flips to "恢复自动让步" which turns it back off.
	testutil.NoError(t, tt.Click("全部继续缓存稍后再看（包括正在直播的站点）"))
	tt.Frame()
	if _, ok := tt.Find("全部继续缓存确认弹窗"); !ok {
		t.Fatal("全部继续缓存 should open a confirmation dialog before changing anything")
	}
	stub.mu.Lock()
	callsBeforeConfirm := len(stub.forceContinueCalls)
	stub.mu.Unlock()
	if callsBeforeConfirm != 0 {
		t.Fatalf("force-continue called before confirmation: %d calls", callsBeforeConfirm)
	}
	testutil.NoError(t, tt.Click("确认全部继续缓存"))
	tt.Frame()
	app.refreshWatchLaterTasksSync()
	tt.Frame()
	if !tt.HasText("恢复自动让步") {
		t.Fatal("after confirming, the progress bar should offer 恢复自动让步")
	}
	testutil.NoError(t, tt.Click("恢复稍后再看自动让步"))
	tt.Frame()
	stub.mu.Lock()
	forceCalls := append([]bool(nil), stub.forceContinueCalls...)
	stub.mu.Unlock()
	if len(forceCalls) != 2 || !forceCalls[0] || forceCalls[1] {
		t.Fatalf("forceContinueCalls = %v, want [true false]", forceCalls)
	}
	app.refreshWatchLaterTasksSync()
	tt.Frame()

	// Empty state when no tasks remain.
	stub.mu.Lock()
	stub.tasksSnapshot = service.WatchLaterTasksSnapshot{}
	stub.mu.Unlock()
	app.refreshWatchLaterTasksSync()
	tt.Frame()
	if !tt.HasText("当前筛选下没有下载任务") {
		t.Fatal("expected clean empty state when no caching/failed tasks exist")
	}
}

func TestWatchLaterCachingProgressResponsiveAndMidFrameSafety(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()
	app.Navigate(RouteTasks)

	// Verify 1280, 1000, and 720 narrow widths render with zero horizontal overflow.
	for _, w := range []int{1280, 1000, 720} {
		wf := float32(w)
		tt := newTestTester(app.View, w, 860)
		tt.Frame()
		center, ok := tt.Find("中栏内容")
		if !ok || center.X+center.W > wf+0.5 {
			t.Fatalf("width %d caching progress view overflowed: ok=%v rect=%+v", w, ok, center)
		}
		for _, lbl := range []string{"下载任务列表", "下载来源：稍后再看", "稍后再看调度让步提示", "暂停稍后再看任务：dl-wl-active-1"} {
			r, ok := tt.Find(lbl)
			if !ok || r.X+r.W > wf+0.5 {
				t.Fatalf("width %d missing or clipped %q: ok=%v rect=%+v", w, lbl, ok, r)
			}
		}
		if _, ok := tt.Find("下载页稍后再看任务"); ok {
			t.Fatal("nested scroll area")
		}
	}

	// Verify EventWatchLaterTasksUpdated coalesces cleanly and refreshes live tasks
	// without busting watchLaterRev or running DB reads inside View().
	if key := backendEventCoalesceKey(service.Event{Type: service.EventWatchLaterTasksUpdated}); key != "watchlater:tasks" {
		t.Fatalf("coalesce key = %q, want watchlater:tasks", key)
	}
	if key := backendEventCoalesceKey(service.Event{Type: service.EventWatchLaterUpdated}); key != "watchlater" {
		t.Fatalf("coalesce key = %q, want watchlater", key)
	}
	revBefore := app.watchLaterRev
	stub.mu.Lock()
	beforeCalls := stub.listTasksCalls
	stub.tasksSnapshot.Active[0].Progress = 0.78
	stub.tasksSnapshot.Active[0].PhaseHint = "分片 480/616"
	stub.mu.Unlock()
	app.handleBackendEvent(service.Event{Type: service.EventWatchLaterTasksUpdated, Site: "bilibili", Message: "progress:dl-wl-active-1"})
	if app.watchLaterRev != revBefore {
		t.Fatalf("EventWatchLaterTasksUpdated unexpectedly invalidated watchLaterRev (%d -> %d)", revBefore, app.watchLaterRev)
	}
	stub.mu.Lock()
	afterCalls := stub.listTasksCalls
	stub.mu.Unlock()
	if afterCalls <= beforeCalls {
		t.Fatalf("expected EventWatchLaterTasksUpdated to refresh ListWatchLaterTasks: before=%d after=%d", beforeCalls, afterCalls)
	}
	if app.WatchLater.TasksSnapshot.Active[0].Progress != 0.78 || app.WatchLater.TasksSnapshot.Active[0].PhaseHint != "分片 480/616" {
		t.Fatalf("live progress not applied: %+v", app.WatchLater.TasksSnapshot.Active[0])
	}
}

func TestWatchLaterProgressLastActionsVisible(t *testing.T) {
	for _, width := range []int{720, 1280} {
		app, stub, cleanup := newWatchLaterTestApp(t)
		defer cleanup()
		for i := 0; i < 86; i++ {
			row := stub.tasksSnapshot.Failed[1]
			row.TaskID = fmt.Sprintf("partial-%d", i)
			row.ItemKey = row.TaskID
			stub.tasksSnapshot.Failed = append(stub.tasksSnapshot.Failed, row)
		}
		app.Navigate(RouteTasks)
		app.selectTasksAttentionDownloads()
		tt := newTestTester(app.View, width, 650)
		tt.Frame()
		list, ok := tt.Find("待处理列表")
		if !ok {
			t.Fatal("missing list")
		}
		for i := 0; i < 15; i++ {
			tt.Scroll(list.X+list.W/2, list.Y+list.H/2, 0, 3000)
			tt.Frame()
		}

		scroll := app.attentionDownloadsScroll
		if scroll.MaxY <= 0 || scroll.Y != scroll.MaxY || scroll.MaxX != 0 {
			t.Fatalf("width %d: scroll %+v", width, scroll)
		}
		last, ok := tt.Find("保留稍后再看已下载：partial-85")
		if !ok || last.H <= 0 || last.Y < list.Y || last.X < list.X || last.X+last.W > list.X+list.W || last.Y+last.H > 650 || last.Y+last.H > list.Y+list.H {
			t.Errorf("width %d list %+v last %+v found %v", width, list, last, ok)
		}
	}
}

func TestWatchLaterIgnoredBookmarkCanBeRestoredFromInbox(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()
	item := &stub.items[0]
	item.CacheState = service.WatchLaterCachePartial
	item.TaskAction = service.WatchLaterIgnored
	app.Navigate(RouteWatchLater)
	tt := newTestTester(app.View, 720, 560)
	tt.Frame()
	if !tt.HasText("已忽略缓存") || !tt.HasText("请到原站网页取消这条收藏") {
		t.Fatal("ignored bookmark missing cleanup reminder")
	}
	testutil.NoError(t, tt.Click("恢复稍后再看任务："+item.ItemKey))
	tt.Frame()
	if item.TaskAction != "" || !tt.HasText("部分缓存") || tt.HasText("已忽略缓存") {
		t.Fatal("undo did not restore partial bookmark")
	}
}

func TestWatchLaterEmptySnapshotRefreshStaysSilent(t *testing.T) {
	t.Parallel()
	app, stub, cleanup := newWatchLaterTestApp(t)
	defer cleanup()
	stub.tasksSnapshot = service.WatchLaterTasksSnapshot{}
	app.Navigate(RouteTasks)
	app.selectTasksDownloads()
	app.refreshWatchLaterTasksSync()
	tt := newTestTester(app.View, 1080, 720)
	tt.Frame()
	mainQueue := make(chan func(), 64)
	app.BindEventLoop(func(fn func()) { mainQueue <- fn })
	defer app.BindEventLoop(nil)
	before := app.watchLaterTasksDirtyGen
	app.handleBackendEvent(service.Event{Type: service.EventLiveUpdated, Site: "bilibili"})
	if app.watchLaterTasksDirtyGen != before {
		t.Fatal("live tick unnecessarily reloaded an empty download queue")
	}
	app.scheduleWatchLaterTasksRefresh()
	tt.Frame()
	if app.WatchLater.TasksLoading || tt.HasText("正在加载稍后再看任务…") || tt.HasText("正在加载…") {
		t.Fatal("background refresh replaced the empty snapshot")
	}
}
