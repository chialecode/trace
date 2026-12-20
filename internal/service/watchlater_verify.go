package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
)

func newWatchLaterVerifyTaskID() string {
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return "wlv-" + hex.EncodeToString(buf[:])
	}
	return fmt.Sprintf("wlv-%d", time.Now().UTC().UnixNano())
}

// WatchLaterVerifyStatus returns the live snapshot of the paced verification task.
func (b *Backend) WatchLaterVerifyStatus() WatchLaterVerifyStatusDTO {
	if b == nil || b.wl == nil {
		return WatchLaterVerifyStatusDTO{State: WatchLaterVerifyIdle}
	}
	return b.wl.getVerifyStatus()
}

func (rt *watchLaterRuntime) getVerifyStatus() WatchLaterVerifyStatusDTO {
	rt.verifyMu.Lock()
	st := rt.verifyStatus
	rt.verifyMu.Unlock()
	if st.State == "" {
		st.State = WatchLaterVerifyIdle
	}
	st.Pending = max(0, st.Total-st.Checked)
	return st
}

// Acknowledgement belongs to the persisted task, not the lifetime of a window.
func (b *Backend) DismissWatchLaterVerify(taskID string) error {
	rt, err := b.requireWatchLater()
	if err != nil {
		return err
	}
	rt.verifyMu.Lock()
	defer rt.verifyMu.Unlock()
	st := rt.verifyStatus
	if st.TaskID != taskID || st.State != WatchLaterVerifyCompleted {
		return nil
	}
	st.State = WatchLaterVerifyIdle
	if err := rt.store.UpdateVerifyTask(st); err != nil {
		return err
	}
	rt.verifyStatus = st
	return nil
}

// StartWatchLaterVerify starts (or appends to / resumes) the dedicated paced
// background verification task ("逐个检查是否失效") for either the specified itemKeys
// or all missing_unconfirmed items for siteID ("", "all", or a specific site).
func (b *Backend) StartWatchLaterVerify(ctx context.Context, siteID string, itemKeys []string) (WatchLaterVerifyStatusDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterVerifyStatusDTO{State: WatchLaterVerifyIdle}, err
	}
	if err := b.requireAnyLogin(); err != nil {
		return WatchLaterVerifyStatusDTO{State: WatchLaterVerifyIdle}, err
	}

	cleanSite := strings.ToLower(strings.TrimSpace(siteID))
	if cleanSite != "" && cleanSite != "all" {
		if _, err := normalizeSiteID(cleanSite); err != nil {
			return rt.getVerifyStatus(), err
		}
	}

	var candidates []WatchLaterItemDTO
	cleanKeys := uniqueNonEmptyStrings(itemKeys)
	if len(cleanKeys) > 0 {
		for _, k := range cleanKeys {
			it, ok, gErr := rt.store.GetItem(k)
			if gErr != nil {
				return rt.getVerifyStatus(), gErr
			}
			if !ok || it.RemoteState == WatchLaterRemoteLocalOnly {
				continue
			}
			if cleanSite != "" && cleanSite != "all" && it.Site != cleanSite {
				continue
			}
			candidates = append(candidates, it)
		}
	} else {
		list, lErr := rt.store.ListUnconfirmedForVerify(cleanSite)
		if lErr != nil {
			return rt.getVerifyStatus(), lErr
		}
		candidates = list
	}

	if len(candidates) == 0 {
		// If a paused task already exists with pending items, resume it cleanly.
		cur := rt.getVerifyStatus()
		if cur.State == WatchLaterVerifyPaused && cur.Pending > 0 {
			return b.ResumeWatchLaterVerify()
		}
		return cur, nil
	}

	scope := cleanSite
	if scope == "" {
		scope = "all"
	}
	return rt.startVerifyForItems(scope, candidates)
}

func (rt *watchLaterRuntime) startVerifyForItems(scope string, items []WatchLaterItemDTO) (WatchLaterVerifyStatusDTO, error) {
	if len(items) == 0 {
		return rt.getVerifyStatus(), nil
	}
	rows := make([]wlVerifyItemRow, 0, len(items))
	for i, it := range items {
		rows = append(rows, wlVerifyItemRow{
			ItemKey:   it.ItemKey,
			Site:      it.Site,
			Kind:      it.Kind,
			RawID:     it.RawID,
			Title:     it.Title,
			Status:    WatchLaterVerifyItemPending,
			SortOrder: i,
		})
	}

	rt.verifyMu.Lock()
	if rt.verifyStatus.State == WatchLaterVerifyRunning && rt.verifyStatus.TaskID != "" {
		taskID := rt.verifyStatus.TaskID
		rt.verifyMu.Unlock()
		if added, err := rt.store.AppendVerifyItems(taskID, rows); err == nil && added > 0 {
			rt.verifyMu.Lock()
			if rt.verifyStatus.TaskID == taskID {
				rt.verifyStatus.Total += added
				rt.verifyStatus.Pending = max(0, rt.verifyStatus.Total-rt.verifyStatus.Checked)
				if rt.verifyStatus.Site != "" && scope != "" && !strings.EqualFold(rt.verifyStatus.Site, scope) {
					rt.verifyStatus.Site = "all"
				}
			}
			snap := rt.verifyStatus
			rt.verifyMu.Unlock()
			_ = rt.store.UpdateVerifyTask(snap)
			rt.publishVerifyEvent("updated")
			return snap, nil
		}
		return rt.getVerifyStatus(), nil
	}

	// Merge into an existing paused verification task instead of discarding unfinished progress.
	existingPaused := rt.verifyStatus.State == WatchLaterVerifyPaused && rt.verifyStatus.TaskID != ""
	pausedSnap := rt.verifyStatus
	// Ensure any prior worker has fully exited.
	oldDone := rt.verifyDone
	rt.verifyMu.Unlock()
	if oldDone != nil {
		<-oldDone
	}

	rt.b.bgMu.Lock()
	closing := rt.b.bgClosing || rt.b.bgCtx == nil || rt.b.bgCtx.Err() != nil
	parentCtx := rt.b.bgCtx
	rt.b.bgMu.Unlock()
	if closing {
		return rt.getVerifyStatus(), &site.Error{Kind: site.ErrKindUnavailable, Message: "后端正在关闭，无法启动核验任务"}
	}

	if existingPaused {
		added, aErr := rt.store.AppendVerifyItems(pausedSnap.TaskID, rows)
		if aErr != nil {
			return rt.getVerifyStatus(), aErr
		}
		pausedSnap.Total += added
		pausedSnap.Pending = max(0, pausedSnap.Total-pausedSnap.Checked)
		if pausedSnap.Site != "" && scope != "" && !strings.EqualFold(pausedSnap.Site, scope) {
			pausedSnap.Site = "all"
		}
		pausedSnap.State = WatchLaterVerifyRunning
		pausedSnap.PauseReason = ""
		pausedSnap.FinishedAt = ""
		if err := rt.store.UpdateVerifyTask(pausedSnap); err != nil {
			return rt.getVerifyStatus(), err
		}
		return rt.launchVerifyWorker(parentCtx, pausedSnap)
	}

	nowStr := rt.clock.Now().UTC().Format(time.RFC3339)
	task := WatchLaterVerifyStatusDTO{
		TaskID:    newWatchLaterVerifyTaskID(),
		State:     WatchLaterVerifyRunning,
		Site:      scope,
		Total:     len(rows),
		Pending:   len(rows),
		StartedAt: nowStr,
		UpdatedAt: nowStr,
	}
	if err := rt.store.CreateVerifyTask(task, rows); err != nil {
		return rt.getVerifyStatus(), err
	}

	return rt.launchVerifyWorker(parentCtx, task)
}

func (rt *watchLaterRuntime) launchVerifyWorker(parentCtx context.Context, task WatchLaterVerifyStatusDTO) (WatchLaterVerifyStatusDTO, error) {
	vCtx, vCancel := context.WithCancel(parentCtx)
	doneCh := make(chan struct{})

	rt.verifyMu.Lock()
	rt.verifyStatus = task
	rt.verifyCancel = vCancel
	rt.verifyDone = doneCh
	rt.verifyMu.Unlock()

	rt.publishVerifyEvent("started")
	go func() {
		defer close(doneCh)
		defer vCancel()
		rt.runVerifyLoop(vCtx, task.TaskID)
	}()
	return task, nil
}

// PauseWatchLaterVerify pauses the running paced verification task safely, preserving progress.
func (b *Backend) PauseWatchLaterVerify() (WatchLaterVerifyStatusDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterVerifyStatusDTO{State: WatchLaterVerifyIdle}, err
	}
	return rt.pauseVerify("已手动暂停"), nil
}

func (rt *watchLaterRuntime) pauseVerify(reason string) WatchLaterVerifyStatusDTO {
	rt.verifyMu.Lock()
	if rt.verifyStatus.State != WatchLaterVerifyRunning {
		st := rt.verifyStatus
		rt.verifyMu.Unlock()
		return st
	}
	cancel := rt.verifyCancel
	done := rt.verifyDone
	rt.verifyStatus.State = WatchLaterVerifyPaused
	rt.verifyStatus.PauseReason = sanitizeWatchLaterError(reason)
	rt.verifyStatus.CurrentItemKey = ""
	rt.verifyStatus.CurrentTitle = ""
	rt.verifyStatus.CurrentSite = ""
	rt.verifyMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}

	rt.verifyMu.Lock()
	st := rt.verifyStatus
	if st.TaskID != "" && st.State != WatchLaterVerifyCompleted && st.State != WatchLaterVerifyCanceled {
		st.State = WatchLaterVerifyPaused
		st.PauseReason = sanitizeWatchLaterError(reason)
		st.CurrentItemKey = ""
		st.CurrentTitle = ""
		st.CurrentSite = ""
		st.Pending = max(0, st.Total-st.Checked)
		rt.verifyStatus = st
	}
	rt.verifyMu.Unlock()
	if st.TaskID != "" {
		_ = rt.store.UpdateVerifyTask(st)
	}
	rt.publishVerifyEvent("paused")
	return st
}

func (rt *watchLaterRuntime) pauseVerifyForSite(targetSite site.ID, reason string) {
	if rt == nil {
		return
	}
	rt.verifyMu.Lock()
	running := rt.verifyStatus.State == WatchLaterVerifyRunning
	match := rt.verifyStatus.Site == "" || rt.verifyStatus.Site == "all" ||
		strings.EqualFold(rt.verifyStatus.Site, string(targetSite)) ||
		strings.EqualFold(rt.verifyStatus.CurrentSite, string(targetSite))
	rt.verifyMu.Unlock()
	if running && match {
		msg := firstNonEmpty(reason, "站点登录已失效或暂停")
		rt.b.goBg(func(_ context.Context) {
			rt.pauseVerify(msg)
		})
	}
}

// ResumeWatchLaterVerify resumes a paused paced verification task from the next pending item.
func (b *Backend) ResumeWatchLaterVerify() (WatchLaterVerifyStatusDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterVerifyStatusDTO{State: WatchLaterVerifyIdle}, err
	}
	if err := b.requireAnyLogin(); err != nil {
		return rt.getVerifyStatus(), err
	}

	rt.verifyMu.Lock()
	cur := rt.verifyStatus
	oldDone := rt.verifyDone
	rt.verifyMu.Unlock()

	if cur.State == WatchLaterVerifyRunning {
		return cur, nil
	}
	if cur.TaskID == "" || cur.State != WatchLaterVerifyPaused {
		return cur, &site.Error{Kind: site.ErrKindBadRequest, Message: "当前没有可继续的核验任务"}
	}
	if oldDone != nil {
		<-oldDone
	}

	rt.b.bgMu.Lock()
	closing := rt.b.bgClosing || rt.b.bgCtx == nil || rt.b.bgCtx.Err() != nil
	parentCtx := rt.b.bgCtx
	rt.b.bgMu.Unlock()
	if closing {
		return cur, &site.Error{Kind: site.ErrKindUnavailable, Message: "后端正在关闭，无法恢复核验任务"}
	}

	cur.State = WatchLaterVerifyRunning
	cur.PauseReason = ""
	cur.FinishedAt = ""
	if err := rt.store.UpdateVerifyTask(cur); err != nil {
		return cur, err
	}
	return rt.launchVerifyWorker(parentCtx, cur)
}

// CancelWatchLaterVerify cancels the active or paused verification task.
// Items not yet checked remain safely in missing_unconfirmed without misclassification.
func (b *Backend) CancelWatchLaterVerify() (WatchLaterVerifyStatusDTO, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterVerifyStatusDTO{State: WatchLaterVerifyIdle}, err
	}

	rt.verifyMu.Lock()
	cancel := rt.verifyCancel
	done := rt.verifyDone
	taskID := rt.verifyStatus.TaskID
	if taskID == "" || rt.verifyStatus.State == WatchLaterVerifyIdle || rt.verifyStatus.State == WatchLaterVerifyCompleted {
		st := rt.verifyStatus
		rt.verifyMu.Unlock()
		return st, nil
	}
	rt.verifyStatus.State = WatchLaterVerifyCanceled
	rt.verifyStatus.CurrentItemKey = ""
	rt.verifyStatus.CurrentTitle = ""
	rt.verifyStatus.CurrentSite = ""
	rt.verifyStatus.PauseReason = "已取消检查"
	rt.verifyStatus.FinishedAt = rt.clock.Now().UTC().Format(time.RFC3339)
	rt.verifyMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}

	rt.verifyMu.Lock()
	st := rt.verifyStatus
	st.State = WatchLaterVerifyCanceled
	st.CurrentItemKey = ""
	st.CurrentTitle = ""
	st.CurrentSite = ""
	st.FinishedAt = rt.clock.Now().UTC().Format(time.RFC3339)
	st.Pending = max(0, st.Total-st.Checked)
	rt.verifyStatus = st
	rt.verifyMu.Unlock()

	_ = rt.store.UpdateVerifyTask(st)
	rt.publishVerifyEvent("canceled")
	return st, nil
}

func (rt *watchLaterRuntime) cancelVerifyWorkerForShutdown() {
	if rt == nil {
		return
	}
	rt.verifyMu.Lock()
	cancel := rt.verifyCancel
	done := rt.verifyDone
	wasRunning := rt.verifyStatus.State == WatchLaterVerifyRunning
	rt.verifyMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	if wasRunning {
		rt.verifyMu.Lock()
		if rt.verifyStatus.TaskID != "" && rt.verifyStatus.State == WatchLaterVerifyRunning {
			rt.verifyStatus.State = WatchLaterVerifyPaused
			rt.verifyStatus.CurrentItemKey = ""
			rt.verifyStatus.CurrentTitle = ""
			rt.verifyStatus.CurrentSite = ""
			rt.verifyStatus.PauseReason = "应用关闭时已暂停，可继续检查"
			st := rt.verifyStatus
			rt.verifyMu.Unlock()
			_ = rt.store.UpdateVerifyTask(st)
			return
		}
		rt.verifyMu.Unlock()
	}
}

func (rt *watchLaterRuntime) verifyDelayForSite(sid site.ID) time.Duration {
	if rt != nil && rt.verifyPacing != nil {
		p := rt.verifyPacing
		switch sid {
		case site.Bilibili:
			return rt.randomDurationBetween(p.BilibiliMin, p.BilibiliMax)
		case site.Douyin:
			return rt.randomDurationBetween(p.DouyinMin, p.DouyinMax)
		case site.Weibo:
			return rt.randomDurationBetween(p.WeiboMin, p.WeiboMax)
		case site.X:
			return rt.randomDurationBetween(p.XMin, p.XMax)
		}
	}
	switch sid {
	case site.Bilibili:
		return rt.randomDurationBetween(1500*time.Millisecond, 3000*time.Millisecond)
	case site.Douyin:
		return rt.randomDurationBetween(2500*time.Millisecond, 4500*time.Millisecond)
	case site.Weibo:
		return rt.randomDurationBetween(2000*time.Millisecond, 4000*time.Millisecond)
	case site.X:
		return rt.randomDurationBetween(5000*time.Millisecond, 8000*time.Millisecond)
	default:
		return 2 * time.Second
	}
}

func (rt *watchLaterRuntime) runVerifyLoop(ctx context.Context, taskID string) {
	firstProbe := true
	for {
		if ctx.Err() != nil {
			return
		}
		item, hasNext, err := rt.store.NextPendingVerifyItem(taskID)
		if err != nil {
			rt.pauseVerifyFromWorker(taskID, "读取待检查列表失败："+err.Error())
			return
		}
		if !hasNext {
			nowStr := rt.clock.Now().UTC().Format(time.RFC3339)
			rt.verifyMu.Lock()
			if rt.verifyStatus.TaskID == taskID {
				rt.verifyStatus.State = WatchLaterVerifyCompleted
				rt.verifyStatus.CurrentItemKey = ""
				rt.verifyStatus.CurrentTitle = ""
				rt.verifyStatus.CurrentSite = ""
				rt.verifyStatus.PauseReason = ""
				rt.verifyStatus.FinishedAt = nowStr
				rt.verifyStatus.Pending = 0
				st := rt.verifyStatus
				rt.verifyMu.Unlock()
				_ = rt.store.UpdateVerifyTask(st)
				rt.publishVerifyEvent("completed")
				return
			}
			rt.verifyMu.Unlock()
			return
		}

		sid := site.ID(item.Site)
		if !firstProbe {
			if d := rt.verifyDelayForSite(sid); d > 0 {
				if err := rt.sleepContext(ctx, d); err != nil {
					return
				}
			}
		}
		firstProbe = false

		// Check site login and backoff before probing.
		if lErr := rt.b.requireSiteLogin(sid); lErr != nil {
			_ = rt.store.UpdateVerifyItem(taskID, item.ItemKey, WatchLaterVerifyItemPending, "", "")
			rt.pauseVerifyFromWorker(taskID, "站点登录已失效，请重新登录后继续检查")
			return
		}
		if rt.b.subs != nil {
			if inBackoff, _ := rt.b.subs.IsSiteInBackoff(item.Site); inBackoff {
				_ = rt.store.UpdateVerifyItem(taskID, item.ItemKey, WatchLaterVerifyItemPending, "", "")
				rt.pauseVerifyFromWorker(taskID, fmt.Sprintf("%s 处于风控/限流退避期，已暂停核验", sid.DisplayName()))
				return
			}
		}

		_ = rt.store.UpdateVerifyItem(taskID, item.ItemKey, WatchLaterVerifyItemChecking, "", "")
		rt.verifyMu.Lock()
		if rt.verifyStatus.TaskID == taskID {
			rt.verifyStatus.CurrentItemKey = item.ItemKey
			rt.verifyStatus.CurrentTitle = item.Title
			rt.verifyStatus.CurrentSite = item.Site
			st := rt.verifyStatus
			rt.verifyMu.Unlock()
			_ = rt.store.UpdateVerifyTask(st)
			rt.publishVerifyEvent("progress")
		} else {
			rt.verifyMu.Unlock()
			return
		}

		resultState, skipReason, transientErr := rt.probeWatchLaterItemRemoteState(ctx, item)
		if ctx.Err() != nil {
			_ = rt.store.UpdateVerifyItem(taskID, item.ItemKey, WatchLaterVerifyItemPending, "", "")
			return
		}
		if transientErr != nil {
			// Never misclassify on transient/rate-limit/risk-control/network error!
			k := site.KindOf(transientErr)
			if k == site.ErrKindRateLimited || k == site.ErrKindRiskControl {
				rt.b.recordManualSiteProbeFailure(sid, transientErr)
			}
			_ = rt.store.UpdateVerifyItem(taskID, item.ItemKey, WatchLaterVerifyItemPending, "", transientErr.Error())
			rt.pauseVerifyFromWorker(taskID, sanitizeWatchLaterError(transientErr.Error()))
			return
		}

		if skipReason != "" {
			_ = rt.store.UpdateVerifyItem(taskID, item.ItemKey, WatchLaterVerifyItemSkipped, "", skipReason)
			rt.verifyMu.Lock()
			if rt.verifyStatus.TaskID == taskID {
				rt.verifyStatus.Checked++
				rt.verifyStatus.Pending = max(0, rt.verifyStatus.Total-rt.verifyStatus.Checked)
				st := rt.verifyStatus
				rt.verifyMu.Unlock()
				_ = rt.store.UpdateVerifyTask(st)
				rt.publishVerifyEvent("progress")
			} else {
				rt.verifyMu.Unlock()
			}
			continue
		}

		// Commit verified classification to wl_items!
		_, _, _ = rt.store.UpdateItem(item.ItemKey, func(cur *WatchLaterItemDTO) error {
			if cur.RemoteState == WatchLaterRemoteLocalOnly {
				return nil
			}
			cur.RemoteState = resultState
			if resultState == WatchLaterRemoteUpstreamDeleted || resultState == WatchLaterRemoteUpstreamUnavailable {
				if cur.CacheState == WatchLaterCacheQueued || cur.CacheState == WatchLaterCacheFailed {
					cur.CacheState = WatchLaterCacheNeverCachedDead
				}
			}
			return nil
		})
		_ = rt.store.UpdateVerifyItem(taskID, item.ItemKey, WatchLaterVerifyItemDone, resultState, "")

		rt.verifyMu.Lock()
		if rt.verifyStatus.TaskID == taskID {
			rt.verifyStatus.Checked++
			switch resultState {
			case WatchLaterRemoteRemovedFromAccount:
				rt.verifyStatus.RemovedFromAccount++
			case WatchLaterRemoteUpstreamDeleted:
				rt.verifyStatus.UpstreamDeleted++
			case WatchLaterRemoteUpstreamUnavailable:
				rt.verifyStatus.UpstreamUnavailable++
			}
			rt.verifyStatus.Pending = max(0, rt.verifyStatus.Total-rt.verifyStatus.Checked)
			st := rt.verifyStatus
			rt.verifyMu.Unlock()
			_ = rt.store.UpdateVerifyTask(st)
			rt.publishVerifyEvent("progress")
		} else {
			rt.verifyMu.Unlock()
		}
	}
}

func (rt *watchLaterRuntime) pauseVerifyFromWorker(taskID, reason string) {
	rt.verifyMu.Lock()
	if rt.verifyStatus.TaskID == taskID && rt.verifyStatus.State == WatchLaterVerifyRunning {
		rt.verifyStatus.State = WatchLaterVerifyPaused
		rt.verifyStatus.CurrentItemKey = ""
		rt.verifyStatus.CurrentTitle = ""
		rt.verifyStatus.CurrentSite = ""
		rt.verifyStatus.PauseReason = sanitizeWatchLaterError(reason)
		rt.verifyStatus.Pending = max(0, rt.verifyStatus.Total-rt.verifyStatus.Checked)
		st := rt.verifyStatus
		rt.verifyMu.Unlock()
		_ = rt.store.UpdateVerifyTask(st)
		rt.publishVerifyEvent("paused")
		return
	}
	rt.verifyMu.Unlock()
}

func (rt *watchLaterRuntime) publishVerifyEvent(action string) {
	if rt != nil && rt.b != nil && rt.b.events != nil {
		rt.b.events.Publish(EventWatchLaterUpdated, "verify:"+action)
	}
}

// probeWatchLaterItemRemoteState performs a single read-only detail lookup to
// distinguish removed_from_account vs upstream_deleted vs upstream_private_or_unavailable.
// Returns (remoteState, skipReason, transientErr).
func (rt *watchLaterRuntime) probeWatchLaterItemRemoteState(ctx context.Context, item wlVerifyItemRow) (string, string, error) {
	probeCtx := rt.b.manualProbeContext(ctx)
	sid := site.ID(item.Site)

	switch sid {
	case site.Bilibili:
		if item.Kind == "dynamic" {
			dyn, err := rt.b.bili.DynamicDetail(probeCtx, item.RawID)
			if err != nil {
				return classifySiteProbeError(ctx, err)
			}
			if dyn.Blocked {
				return WatchLaterRemoteUpstreamUnavailable, "", nil
			}
			if dyn.Degraded {
				return WatchLaterRemoteUpstreamDeleted, "", nil
			}
			return WatchLaterRemoteRemovedFromAccount, "", nil
		}
		vd, err := rt.b.bili.VideoDetail(probeCtx, item.RawID)
		if err != nil {
			var se *site.Error
			if errors.As(err, &se) && se != nil {
				switch se.Code {
				case -404, 62002:
					return WatchLaterRemoteUpstreamDeleted, "", nil
				case 62012:
					return WatchLaterRemoteUpstreamUnavailable, "", nil
				case 62004:
					return "", "稿件审核中，暂不判定", nil
				}
			}
			return classifySiteProbeError(ctx, err)
		}
		if vd.IsUpowerLocked() {
			return WatchLaterRemoteUpstreamUnavailable, "", nil
		}
		return WatchLaterRemoteRemovedFromAccount, "", nil

	case site.Douyin:
		detail, err := rt.b.douyin.GetWorkDetail(probeCtx, item.RawID, douyin.StreamSelectOptions{
			PreferredCodec: rt.b.preferredDouyinCodec(),
		})
		if err != nil {
			if isWatchLaterUnderReviewMsg(err.Error()) {
				return "", "作品审核中，暂不判定", nil
			}
			return classifySiteProbeError(ctx, err)
		}
		if detail == nil {
			return WatchLaterRemoteUpstreamDeleted, "", nil
		}
		if detail.Uncacheable {
			reason := strings.ToLower(strings.TrimSpace(detail.UncacheableReason))
			if strings.Contains(reason, "审核") {
				return "", "作品审核中，暂不判定", nil
			}
			if strings.Contains(reason, "私密") || strings.Contains(reason, "仅自己") || strings.Contains(reason, "好友") || strings.Contains(reason, "权限") {
				return WatchLaterRemoteUpstreamUnavailable, "", nil
			}
			return WatchLaterRemoteUpstreamDeleted, "", nil
		}
		if detail.PrivateStatus != 0 {
			selfSecUID := ""
			if rt.b.douyinCred != nil {
				selfSecUID = strings.TrimSpace(rt.b.douyinCred.Status().SecUID)
			}
			isOtherSelfPrivate := detail.PrivateStatus == 1 &&
				detail.Author.SecUID != "" &&
				selfSecUID != "" &&
				detail.Author.SecUID != selfSecUID
			if isOtherSelfPrivate || detail.Kind == douyin.WorkKindUnsupported {
				return WatchLaterRemoteUpstreamUnavailable, "", nil
			}
		}
		return WatchLaterRemoteRemovedFromAccount, "", nil

	case site.Weibo:
		opt := weibo.PostOptions{
			StreamOptions: weibo.StreamSelectOptions{
				PreferredCodec: rt.b.preferredWeiboCodec(),
				MaxResolution:  rt.b.currentWeiboMaxResolution(),
			},
		}
		if item.Kind == "video" {
			oid := item.RawID
			if strings.HasPrefix(oid, "1034_") {
				oid = "1034:" + strings.TrimPrefix(oid, "1034_")
			}
			vr, err := rt.b.weibo.GetVideo(probeCtx, oid, opt)
			if err != nil {
				return classifySiteProbeError(ctx, err)
			}
			if vr == nil || (vr.Video == nil && (vr.HostPost == nil || vr.HostPost.Unavailable)) {
				if vr != nil && vr.HostPost != nil && vr.HostPost.Unavailable {
					return classifyWeiboUnavailableReason(vr.HostPost.UnavailableReason), "", nil
				}
				return WatchLaterRemoteUpstreamDeleted, "", nil
			}
			return WatchLaterRemoteRemovedFromAccount, "", nil
		}
		post, err := rt.b.weibo.GetPost(probeCtx, item.RawID, opt)
		if err != nil {
			var se *site.Error
			if errors.As(err, &se) && se != nil {
				switch se.Code {
				case 20101:
					return WatchLaterRemoteUpstreamDeleted, "", nil
				case 20112:
					return WatchLaterRemoteUpstreamUnavailable, "", nil
				}
			}
			return classifySiteProbeError(ctx, err)
		}
		if post == nil {
			return WatchLaterRemoteUpstreamDeleted, "", nil
		}
		if post.Unavailable {
			if post.UnavailableKind == site.ErrKindForbidden {
				return WatchLaterRemoteUpstreamUnavailable, "", nil
			}
			if post.UnavailableKind == site.ErrKindUnavailable {
				return WatchLaterRemoteUpstreamDeleted, "", nil
			}
			return classifyWeiboUnavailableReason(post.UnavailableReason), "", nil
		}
		return WatchLaterRemoteRemovedFromAccount, "", nil

	case site.X:
		post, err := rt.b.x.GetPost(probeCtx, item.RawID)
		if err != nil {
			return classifySiteProbeError(ctx, err)
		}
		if post == nil {
			return WatchLaterRemoteUpstreamDeleted, "", nil
		}
		if post.Unavailable {
			if post.UnavailableKind == site.ErrKindForbidden {
				return WatchLaterRemoteUpstreamUnavailable, "", nil
			}
			if post.UnavailableKind == site.ErrKindUnavailable {
				return WatchLaterRemoteUpstreamDeleted, "", nil
			}
			return classifyXUnavailableReason(post.UnavailableReason), "", nil
		}
		return WatchLaterRemoteRemovedFromAccount, "", nil

	default:
		return "", "不支持的站点", nil
	}
}

func classifySiteProbeError(ctx context.Context, err error) (string, string, error) {
	if isWatchLaterTransientOrStopErr(ctx, err) {
		return "", "", err
	}
	switch site.KindOf(err) {
	case site.ErrKindUnavailable:
		return WatchLaterRemoteUpstreamDeleted, "", nil
	case site.ErrKindForbidden:
		return WatchLaterRemoteUpstreamUnavailable, "", nil
	default:
		return "", "", err
	}
}
