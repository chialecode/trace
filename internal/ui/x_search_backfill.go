package ui

import (
	"context"
	"fmt"
	"strings"
	"time"

	"trace.invalid/trace/internal/service"
	"github.com/egoist/mygo/ui"
)

// XSearchBackfillDialogState holds the X user page manual search backfill confirmation (DEC-111).
type XSearchBackfillDialogState struct {
	Open      bool
	RestID    string
	Name      string
	AvatarURL string
	Plan      service.XSearchBackfillPlan
}

// xSearchBackfillMenu renders the X "帖子" tab "⋯" entry for the purely manual
// SearchTimeline date-range backfill: "按日期搜索补全更早帖子…" opens a confirmation
// (never auto-started); an unfinished run shows "在缓存队列中查看搜索补全".
func (a *App) xSearchBackfillMenu(m *ui.Menu) {
	u := a.CurrentXUser
	if u == nil || a.activeXUserTab() != "posts" || u.Protected {
		return
	}
	restID := strings.TrimSpace(u.RestID)
	if restID == "" {
		return
	}
	if task, exists := a.findUnfinishedQueueTask("x", restID, service.CacheQueueListXSearchBackfill); exists {
		if m.Item("在缓存队列中查看搜索补全").Chosen() {
			a.OpenCacheQueueTask(task.ID)
		}
		return
	}
	if m.Item("按日期搜索补全更早帖子…").Chosen() {
		a.openXSearchBackfillDialog(restID, firstNonEmptyStrUI(u.Name, u.ScreenName, restID), u.AvatarURL)
	}
}

func (a *App) openXSearchBackfillDialog(restID, name, avatarURL string) {
	if a.backend == nil {
		return
	}
	plan, err := a.backend.PlanXSearchBackfill(restID)
	if err != nil {
		a.notifyError(userErrorText(err), "")
		return
	}
	a.XSearchBackfill = XSearchBackfillDialogState{Open: true, RestID: restID, Name: name, AvatarURL: avatarURL, Plan: plan}
}

func xSearchBackfillDialogText(plan service.XSearchBackfillPlan) (rangeText, detail string) {
	start := "今天"
	if plan.StartsFromCached {
		start = "已缓存的最早帖子"
		if until, err := time.Parse(time.DateOnly, plan.Until); err == nil {
			start += "（" + until.AddDate(0, 0, -1).Format(time.DateOnly) + "）"
		}
	}
	rangeText = fmt.Sprintf("从%s往前，每 30 天一个日期窗口，一直搜索到 %s（约 %d 个窗口）。", start, plan.Floor, plan.Windows)
	detail = "这是手动操作，只在你点开始时运行一次，不会定期自动执行。用于补全 X 时间线约 3,200 条可见上限之前的原创帖子与引用帖；" +
		"搜索结果不含转帖，个别帖子可能搜不到。每次搜索计入 X 每小时请求额度、两次之间至少间隔 30 秒，整个过程可能需要数小时；" +
		"遇到限流、风控或登录失效会立即停下等待，可在任务页暂停或取消，重启后从保存的进度继续。"
	return rangeText, detail
}

func (a *App) renderXSearchBackfillOverlay(c *ui.Context, winW float32) {
	st := &a.XSearchBackfill
	w := min(float32(500), max(float32(320), winW-40))
	renderDialog(c, &st.Open, "关闭搜索补全确认对话框（点击空白处）", "X搜索补全确认对话框", w, 0, nil, func() {
		rangeText, detail := xSearchBackfillDialogText(st.Plan)
		ui.Text(c, "按日期搜索补全更早帖子？").FontSize(18).FontWeight(600).TextColor(ColorTextMain)
		ui.Text(c, st.Name).FontSize(13).FontWeight(600).TextColor(ColorTextMain).SingleLine()
		ui.Text(c, rangeText).FontSize(13).TextColor(ColorTextMain)
		ui.Text(c, detail).FontSize(13).TextColor(ColorTextMuted)
		ui.Row(c).FillWidth().Justify(ui.End).Gap(8).Children(func() {
			if OutlinePillButton(c, "取消", "取消搜索补全").Clicked() {
				st.Open = false
			}
			busy := a.isPending("cache-queue-x-" + service.CacheQueueListXSearchBackfill + "-" + st.RestID)
			if AccentPillButton(c, "开始搜索补全", "确认开始搜索补全").Disabled(busy).Clicked() && !busy {
				st.Open = false
				a.enqueueXSearchBackfill(st.RestID, st.Name, st.AvatarURL)
			}
		})
	})
}

func (a *App) enqueueXSearchBackfill(restID, name, avatarURL string) {
	req := service.CacheQueueRequest{
		Site:      "x",
		List:      service.CacheQueueListXSearchBackfill,
		User:      restID,
		UserName:  name,
		AvatarURL: avatarURL,
	}
	request(a, "cache-queue-x-"+service.CacheQueueListXSearchBackfill+"-"+restID, func(ctx context.Context) (service.CacheQueueTask, error) {
		return a.backend.EnqueueCacheQueue(ctx, req)
	}, func(service.CacheQueueTask) {
		a.notifyInfo("已加入缓存队列：按日期搜索补全会在后台慢慢进行")
		a.RefreshData()
	})
}
