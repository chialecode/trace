package ui

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"trace.invalid/trace/internal/credential"
	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

type dec089StubBackend struct {
	service.BackendAPI
	mu            sync.Mutex
	schedulers    map[string]service.SiteSchedulerStatus
	queues        []service.CacheQueueTask
	probedSites   []string
	resumedQueues []string
	probeErr      error
}

func (s *dec089StubBackend) SchedulerStatuses() map[string]service.SiteSchedulerStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make(map[string]service.SiteSchedulerStatus, len(s.schedulers))
	for k, v := range s.schedulers {
		out[k] = v
	}
	return out
}

func (s *dec089StubBackend) ProbeSiteBackoff(_ context.Context, siteID string) (service.SiteSchedulerStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.probedSites = append(s.probedSites, siteID)
	if s.probeErr != nil {
		return s.schedulers[siteID], s.probeErr
	}
	st := s.schedulers[siteID]
	st.BackingOff = false
	st.BackoffSummary = ""
	st.BackoffUntil = ""
	s.schedulers[siteID] = st
	return st, nil
}

func (s *dec089StubBackend) ListCacheQueue() []service.CacheQueueTask {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]service.CacheQueueTask(nil), s.queues...)
}

func (s *dec089StubBackend) ResumeCacheQueue(id string) (service.CacheQueueTask, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resumedQueues = append(s.resumedQueues, id)
	for i := range s.queues {
		if s.queues[i].ID == id {
			s.queues[i].Status = service.CacheQueueRunning
			s.queues[i].StopReason = ""
			s.queues[i].NextRunAt = ""
			return s.queues[i], nil
		}
	}
	return service.CacheQueueTask{}, nil
}

func (s *dec089StubBackend) StatusOf(siteID string) credential.Status {
	if siteID == "weibo" {
		return credential.Status{Site: "weibo", LoggedIn: true, State: "logged_in", UID: "500000100", Uname: "微博测试号"}
	}
	return s.BackendAPI.StatusOf(siteID)
}

func (s *dec089StubBackend) HasAnyLogin() bool { return true }

type backfillProfileStub struct {
	service.BackendAPI
	checked bool
}

func (s *backfillProfileStub) DouyinUser(ctx context.Context, uid string) (*service.DouyinUserView, error) {
	if s.checked {
		return nil, context.DeadlineExceeded
	}
	s.checked = true
	return &service.DouyinUserView{SecUID: uid, IsBanned: true}, nil
}

func TestBackfillIssueControls(t *testing.T) {
	app, _, cleanup := newTestUIApp(t)
	defer cleanup()
	issue := service.BackfillIssue{Title: "样例图文", ItemKey: "item1", Local: "图片 × 2", Missing: "第 1、2 页缺少媒体标识", Response: "HTTP 200 · 165 字节 · 作品详情为空", CanDefer: true}
	q := service.CacheQueueTask{ID: "cq_empty", Site: "douyin", List: service.CacheQueueListSiteBackfill, User: service.CacheQueueBackfillUser, Status: service.CacheQueueWaitingBackoff, StopReason: "作品详情为空，未确认风控，仅此补全任务退避", BackfillIssues: []service.BackfillIssue{issue}}
	meta := library.ItemMetadata{ItemKey: "item1", Site: "douyin", Kind: "dynamic", RawID: "7600000000000090001", Author: library.ItemAuthor{UID: "MS4wLjABAAAA_SYNTH_CREATOR_POSTS_01", Name: "合成作者"}}
	actions := &manualTaskBackendStub{BackendAPI: app.backend, metaByKey: map[string]library.ItemMetadata{"item1": meta},
		tasks: []download.Task{{TaskID: "ordinary", Status: "failed", ErrorMessage: "连接超时"}}}
	app.backend = &dec089StubBackend{BackendAPI: &backfillProfileStub{BackendAPI: actions}, queues: []service.CacheQueueTask{q}}
	posted := make(chan func(), 32)
	app.dispatch = func(fn func()) { posted <- fn }
	app.Tasks, app.CacheQueue = actions.tasks, []service.CacheQueueTask{q}
	app.OpenCacheQueueTask(q.ID)
	tt := newTestTester(app.View, 720, 960)
	const id = "backfill:cq_empty:item1"
	const more = "任务更多：" + id
	for _, label := range []string{"查看任务本地标题：" + id, "暂存：" + id, "展开任务详情：" + id, more} {
		rect, ok := tt.Find(label)
		if !ok || rect.X < 0 || rect.X+rect.W > 720.5 || rect.W <= 0 {
			t.Fatalf("control %s: %+v", label, rect)
		}
	}
	app.selectTasksAttentionDownloads()
	tt.Frame()
	if app.attentionDownloadTaskCount() != 2 || !tt.HasText("失败 / 未完成的下载任务（2）") || !tt.HasText("批量重试（1）") || tt.HasText("历史补全失败（1）") {
		t.Fatalf("expected single mixed list: %v", tt.Texts())
	}
	items := menuItems(t, tt, more)
	if !slices.Contains(items, "本轮跳过该作者") || slices.Contains(items, "移除任务记录") {
		t.Fatal(items)
	}
	clickMust(t, tt, "展开任务详情："+id)
	tt.Frame()
	if !tt.HasText("待补："+issue.Missing) || tt.HasText(issue.Response) {
		t.Fatal(tt.Texts())
	}
	clickMust(t, tt, "站点响应："+id)
	tt.Frame()
	if !tt.HasText(issue.Response) {
		t.Fatal(tt.Texts())
	}
	for _, item := range []string{"在浏览器中打开", "在浏览器中打开作者主页", "在资源管理器中显示"} {
		chooseMenuItem(t, tt, more, item)
	}
	if len(actions.openedExtURLs) != 2 || actions.openedExtURLs[0] != "https://www.douyin.com/note/"+meta.RawID || actions.openedExtURLs[1] != "https://www.douyin.com/user/"+meta.Author.UID || len(actions.openedFolders) != 1 || actions.openedFolders[0] != meta.ItemKey {
		t.Fatalf("urls=%v folders=%v", actions.openedExtURLs, actions.openedFolders)
	}
	for _, banned := range []bool{true, false} {
		chooseMenuItem(t, tt, more, "重新检查作者状态")
		waitUIIdle(t, app, posted)
		tt.Frame()
		if tt.HasText("原因：未获取到作品详情，作者主页显示该账号已被封禁。") != banned {
			t.Fatal(tt.Texts())
		}
	}
}

func TestDEC089SettingsProbeQueueRetryAndWeiboMutedBanner(t *testing.T) {
	t.Parallel()
	baseApp, rawStub, cleanup := newWeiboUITestHarness(t)
	defer cleanup()

	if _, err := rawStub.raw.ImportCookie(context.Background(), "SESSDATA=synth_bili; bili_jct=csrf; DedeUserID=12345", ""); err != nil {
		t.Fatal(err)
	}

	stub := &dec089StubBackend{
		BackendAPI: baseApp.backend,
		schedulers: map[string]service.SiteSchedulerStatus{
			"weibo": {
				Site:            "weibo",
				DisplayName:     "微博",
				BackingOff:      true,
				CurrentInterval: "15 分钟",
				BackoffUntil:    time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
				BackoffSummary:  "微博：因风控放慢到 15 分钟，12:15 恢复",
			},
		},
		queues: []service.CacheQueueTask{
			{
				ID:          "cq_wb_backoff",
				Site:        "weibo",
				User:        "500000001",
				UserName:    "退避队列测试博主",
				List:        "posts",
				ListLabel:   "微博",
				Status:      service.CacheQueueWaitingBackoff,
				StatusText:  "遇到站点风控，等待退避结束",
				StopReason:  "遇到站点风控，等待退避结束",
				NextRunAt:   time.Now().Add(15 * time.Minute).UTC().Format(time.RFC3339),
				CachedCount: 3,
			},
			{
				ID:          "cq_wb_queued",
				Site:        "weibo",
				User:        "500000002",
				UserName:    "排队队列测试博主",
				List:        "posts",
				ListLabel:   "微博",
				Status:      service.CacheQueueQueued,
				StatusText:  "排队中",
				CachedCount: 0,
			},
		},
	}

	app := NewApp(stub, nil)
	posted := make(chan func(), 32)
	app.dispatch = func(fn func()) { posted <- fn }
	app.CompleteLogin()
	waitUIIdle(t, app, posted)

	tt := newTestTester(app.View, 1280, 860)

	// 1. Settings › 订阅与直播 shows backoff status + "重试恢复" button, clicking triggers ProbeSiteBackoff("weibo").
	app.SettingsCategory = "subscription"
	app.Navigate(RouteSettings)
	tt.Frame()
	if _, ok := tt.Find("退避状态：weibo"); !ok {
		t.Fatalf("settings subscription view missing 退避状态：weibo")
	}
	if _, ok := tt.Find("探测恢复退避：weibo"); !ok {
		t.Fatalf("settings subscription view missing 探测恢复退避：weibo")
	}
	if err := tt.Click("探测恢复退避：weibo"); err != nil {
		t.Fatalf("failed to click 探测恢复退避：weibo: %v", err)
	}
	nextPosted(t, posted)()
	tt.Frame()
	stub.mu.Lock()
	probed := append([]string(nil), stub.probedSites...)
	stub.mu.Unlock()
	if len(probed) != 1 || probed[0] != "weibo" {
		t.Fatalf("probedSites = %v, want [weibo]", probed)
	}
	if _, ok := tt.Find("探测恢复退避：weibo"); ok {
		t.Fatalf("probe button should disappear after backoff cleared")
	}

	// 2. Tasks › 缓存队列 shows "立即重试" on waiting_backoff card (including 720px narrow window with 2 same-site queues) and calls ResumeCacheQueue.
	app.OpenCacheQueueTask("cq_wb_backoff")
	narrowTT := newTestTester(app.View, 720, 860)
	narrowTT.Frame()
	for _, lbl := range []string{"立即重试缓存队列：cq_wb_backoff", "置顶缓存队列：cq_wb_backoff", "下移缓存队列：cq_wb_backoff"} {
		r, ok := narrowTT.Find(lbl)
		if !ok {
			t.Fatalf("720px narrow tasks queue view missing %q", lbl)
		}
		if r.X < -0.5 || r.X+r.W > 720.5 || r.W <= 0 || r.H <= 0 {
			t.Fatalf("720px narrow tasks queue control %q overflowed: %+v", lbl, r)
		}
	}
	tt.Frame()
	if _, ok := tt.Find("立即重试缓存队列：cq_wb_backoff"); !ok {
		t.Fatalf("tasks queue waiting_backoff card missing 立即重试 button")
	}
	if err := tt.Click("立即重试缓存队列：cq_wb_backoff"); err != nil {
		t.Fatalf("failed to click 立即重试缓存队列：cq_wb_backoff: %v", err)
	}
	tt.Frame()
	stub.mu.Lock()
	resumed := append([]string(nil), stub.resumedQueues...)
	stub.mu.Unlock()
	if len(resumed) != 1 || resumed[0] != "cq_wb_backoff" {
		t.Fatalf("resumedQueues = %v, want [cq_wb_backoff]", resumed)
	}

	// 3. Weibo user page with IsMuteUser=true shows warm muted banner & calm empty hint without empty-shell/retry error.
	app.Opening = nil
	app.CurrentWeiboUser = &service.WeiboUserView{
		UID:           "500000010",
		ScreenName:    "禁言测试博主",
		StatusesCount: 200,
		IsMuteUser:    true,
		CanonicalURL:  "https://weibo.com/u/500000010",
	}
	app.CurrentWeiboPosts = nil
	app.WeiboPostsHasMore = false
	app.WeiboPostsAuthExpired = false
	app.WeiboPostsUncertainEmpty = false
	app.WeiboPostsError = ""
	app.WeiboUserListState = &ui.ListState{}
	app.CurrentRoute = RouteWeiboUser
	tt.Frame()
	if _, ok := tt.Find("微博禁言提示"); !ok {
		t.Fatalf("muted Weibo user page missing 微博禁言提示")
	}
	if _, ok := tt.Find("微博禁言空态提示"); !ok {
		t.Fatalf("muted Weibo user page missing 微博禁言空态提示")
	}
	if _, ok := tt.Find("微博空壳提示"); ok {
		t.Fatalf("muted Weibo user page must not render empty-shell error")
	}
	if _, ok := tt.Find("重试加载微博"); ok {
		t.Fatalf("muted Weibo user page must not render retry button")
	}
}
