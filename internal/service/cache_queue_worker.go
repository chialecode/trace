package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/subscription"
)

func (m *cacheQueueManager) wakeSite(siteID site.ID) {
	if ch, ok := m.siteWake[siteID]; ok {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (m *cacheQueueManager) wakeAllSites() {
	if m == nil {
		return
	}
	for _, sid := range site.All() {
		m.wakeSite(sid)
	}
}

func (m *cacheQueueManager) hasRunningStep() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.tasks {
		if e.rec.Status == CacheQueueRunning {
			return true
		}
	}
	return false
}

func (m *cacheQueueManager) onSiteBackoffCleared(siteID site.ID) {
	if m == nil || !siteID.Valid() {
		return
	}
	m.mu.Lock()
	delete(m.siteCooldownUntil, siteID)
	now := m.nowRFC3339()
	quotaStillBlocked := m.b != nil && m.b.subs != nil && !m.backgroundQuotaAvailable(siteID)
	var notify []cacheQueueRecord
	changed := false
	for _, e := range m.tasks {
		if e.rec.Site != string(siteID) || e.rec.Status != CacheQueueWaitingBackoff {
			continue
		}
		if quotaStillBlocked && isQuotaWait(e.rec.StopReason) {
			continue
		}
		e.rec.Status = CacheQueueQueued
		e.rec.PauseReason = ""
		e.rec.StopReason = ""
		e.rec.NextRunAt = ""
		e.rec.UpdatedAt = now
		e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
		e.rt.resumeNonUserDownloadsOnly = len(e.rec.ActiveDownloadIDs) > 0
		changed = true
		notify = append(notify, e.rec)
	}
	if changed {
		m.saveLoggedLocked("backoff_cleared")
	}
	m.mu.Unlock()
	m.notifyStates(notify)
	m.wakeSite(siteID)
}

func (m *cacheQueueManager) onSiteQuotaAvailable(siteID site.ID) {
	if m == nil || !siteID.Valid() || m.b == nil || m.b.subs == nil {
		return
	}
	if active, _ := m.b.subs.IsSiteInBackoff(string(siteID)); active {
		return
	}
	if !m.backgroundQuotaAvailable(siteID) {
		return
	}
	m.mu.Lock()
	now := m.nowRFC3339()

	var notify []cacheQueueRecord
	changed := false
	for _, e := range m.tasks {
		if e.rec.Site != string(siteID) || e.rec.Status != CacheQueueWaitingBackoff {
			continue
		}
		if !isQuotaWait(e.rec.StopReason) {
			continue
		}
		e.rec.Status = CacheQueueQueued
		e.rec.PauseReason = ""
		e.rec.StopReason = ""
		e.rec.NextRunAt = ""
		e.rec.UpdatedAt = now
		e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
		e.rt.resumeNonUserDownloadsOnly = len(e.rec.ActiveDownloadIDs) > 0
		changed = true
		notify = append(notify, e.rec)
	}
	if changed {
		m.saveLoggedLocked("quota_increased")
	}
	m.mu.Unlock()
	if changed {
		m.notifyStates(notify)
		m.wakeSite(siteID)
	}
}

func (m *cacheQueueManager) onDownloadUpdated(siteName string) {
	if sid, err := normalizeSiteID(siteName); err == nil {
		m.wakeSite(sid)
	}
}

// isStickyQueuePauseReason reports whether a paused cache queue task must remain
// paused across app restarts (Start) and site-wide pauses (pauseForSite) until
// explicitly resumed by the user or by toggling the corresponding setting.
func isStickyQueuePauseReason(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "user", "setting_disabled", "risk_control", "storage", backfillReviewPause:
		return true
	default:
		return false
	}
}

// Start launches the independent per-site queue workers and schedules the 1–5m startup delay
// for any unfinished tasks recovered from the previous session.
func (m *cacheQueueManager) Start(ctx context.Context) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	loopCtx, cancel := context.WithCancel(ctx)
	m.stopCancel = cancel
	m.started = true

	now := m.clock.Now().UTC()
	changed := false
	for _, sid := range site.All() {
		loggedIn := m.hasSiteLogin(sid)
		assignedActive := false
		for _, e := range m.tasks {
			if e.rec.Site != string(sid) || !isUnfinishedQueueStatus(e.rec.Status) {
				continue
			}
			if (isSiteBackfillRecord(e.rec) || isWeiboBackfillRecord(e.rec)) && e.rec.BackfillStandard < library.SiteCacheStandardVersion(e.rec.Site, "dynamic") {
				// Keep active downloads, manual pauses and deferred items. The previous
				// standard's processed keys and timeline cursor cannot exclude new work.
				e.rec.BackfillStandard = library.SiteCacheStandardVersion(e.rec.Site, "dynamic")
				e.rec.BackfillFull = true
				e.rec.ProcessedKeys = nil
				clear(e.rt.seenKeys)
				e.rec.BackfillSubUIDs = nil
				e.rec.BackfillSubCursor = ""
				e.rec.BackfillSubIndex = 0
				e.rec.BackfillPhase = ""
				e.rec.CachedCount, e.rec.SkippedCount, e.rec.BackfillTotal = 0, 0, 0
				e.rec.RecentItems = nil
				changed = true
			}
			if e.rec.Status == CacheQueuePaused && isStickyQueuePauseReason(e.rec.PauseReason) {
				continue
			}
			strat := e.ensureStrategy()
			if pauseReason, stopReason, shouldPause := strat.StartupPause(m.b, e.rec); shouldPause {
				if e.rec.Status != CacheQueuePaused || e.rec.PauseReason != pauseReason {
					e.rec.Status = CacheQueuePaused
					e.rec.PauseReason = pauseReason
					e.rec.StopReason = stopReason
					e.rec.NextRunAt = ""
					e.rec.UpdatedAt = now.Format(time.RFC3339)
					e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
					changed = true
				}
				continue
			}
			if !loggedIn && strat.RequiresLogin(e.rec) {
				if e.rec.Status != CacheQueuePaused || e.rec.PauseReason != "auth_required" {
					e.rec.Status = CacheQueuePaused
					e.rec.PauseReason = "auth_required"
					e.rec.StopReason = "未登录或登录已失效，重新登录后自动继续"
					e.rec.NextRunAt = ""
					e.rec.UpdatedAt = now.Format(time.RFC3339)
					e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
					changed = true
				}
				continue
			}
			if e.rec.Status == CacheQueuePaused && e.rec.PauseReason == "auth_required" {
				// A task paused for an expired login resumes on the next login event (or by hand),
				// not merely because some credential is present at startup.
				continue
			}

			e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
			e.rt.resumeNonUserDownloadsOnly = len(e.rec.ActiveDownloadIDs) > 0
			if !assignedActive {
				assignedActive = true
				p := m.pacingForSite(sid)
				startupUntil := now.Add(m.randDurationLocked(p.StartupMinDelay, p.StartupMaxDelay))
				if e.rec.Status == CacheQueueWaitingBackoff {
					if existing, err := time.Parse(time.RFC3339, e.rec.NextRunAt); err != nil || existing.Before(startupUntil) {
						e.rec.NextRunAt = startupUntil.Format(time.RFC3339)
					}
				} else {
					if existing, err := time.Parse(time.RFC3339, e.rec.NextRunAt); err == nil && existing.After(startupUntil) {
						startupUntil = existing
					}
					e.rec.Status = CacheQueueWaiting
					e.rec.PauseReason = ""
					e.rec.StopReason = "应用启动后等待继续"
					e.rec.NextRunAt = startupUntil.Format(time.RFC3339)
				}
				e.rec.UpdatedAt = now.Format(time.RFC3339)
				changed = true
			} else if e.rec.Status != CacheQueueQueued {
				e.rec.Status = CacheQueueQueued
				e.rec.PauseReason = ""
				e.rec.StopReason = ""
				e.rec.NextRunAt = ""
				e.rec.UpdatedAt = now.Format(time.RFC3339)
				changed = true
			}
		}
	}
	if changed {
		m.saveLoggedLocked("start")
	}
	m.mu.Unlock()

	for _, sid := range site.All() {
		siteCopy := sid
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.runSiteLoop(loopCtx, siteCopy)
		}()
	}
}

// Stop halts background queue workers cleanly and flushes state to disk for restart recovery.
func (m *cacheQueueManager) Stop() {
	m.mu.Lock()
	cancel := m.stopCancel
	m.stopCancel = nil
	m.started = false
	for _, e := range m.tasks {
		if e.rt.stepCancel != nil {
			e.rt.stepCancel()
			e.rt.stepCancel = nil
		}
	}
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()

	m.mu.Lock()
	m.saveLoggedLocked("stop")
	m.mu.Unlock()
}

func (m *cacheQueueManager) pauseForExit() {
	m.Stop()
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.nowRFC3339()
	changed := false
	for _, e := range m.tasks {
		if !isUnfinishedQueueStatus(e.rec.Status) {
			continue
		}
		if e.rec.Status == CacheQueuePaused {
			continue
		}
		if e.rec.Status == CacheQueueWaitingBackoff {
			// Keep waiting_backoff intact across exit so backoff cooldown is never shortened.
			continue
		}
		e.rec.Status = CacheQueuePaused
		e.rec.PauseReason = "app_closed"
		e.rec.StopReason = "已暂停（应用关闭）"
		e.rec.UpdatedAt = now
		changed = true
	}
	if changed {
		m.saveLoggedLocked("pause_for_exit")
	}
}

func (m *cacheQueueManager) pauseForSite(siteID site.ID, reasonCode, reasonMsg string) {
	m.mu.Lock()
	now := m.nowRFC3339()
	changed := false
	var notify []cacheQueueRecord
	for _, e := range m.tasks {
		if e.rec.Site != string(siteID) || !isUnfinishedQueueStatus(e.rec.Status) {
			continue
		}
		if e.rec.Status == CacheQueuePaused && isStickyQueuePauseReason(e.rec.PauseReason) {
			continue
		}
		if e.rt.stepCancel != nil {
			e.rt.stepCancel()
			e.rt.stepCancel = nil
		}
		if reasonCode == "app_closed" && e.rec.Status == CacheQueueWaitingBackoff {
			continue
		}
		e.rec.Status = CacheQueuePaused
		e.rec.PauseReason = sanitizeCursor(reasonCode)
		e.rec.StopReason = sanitizeQueueText(reasonMsg)
		if reasonCode != "app_closed" {
			e.rec.NextRunAt = ""
		}
		e.rec.UpdatedAt = now
		e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
		e.rt.downloadNetworkRetries = 0
		changed = true
		notify = append(notify, e.rec)
	}
	if changed {
		m.saveLoggedLocked("pause_for_site")
	}
	m.mu.Unlock()
	m.notifyStates(notify)
	m.wakeSite(siteID)
}

func (m *cacheQueueManager) snapshotAuthPausedIDs(siteID site.ID) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []string
	for _, e := range m.tasks {
		if e.rec.Site == string(siteID) && e.rec.Status == CacheQueuePaused && e.rec.PauseReason == "auth_required" {
			ids = append(ids, e.rec.ID)
		}
	}
	return ids
}

func (m *cacheQueueManager) resumeAuthPausedForSite(siteID site.ID) {
	m.resumeAuthPausedFilter(siteID, nil)
}

func (m *cacheQueueManager) resumeAuthPausedIDs(siteID site.ID, allowed []string) {
	if len(allowed) == 0 {
		return
	}
	m.resumeAuthPausedFilter(siteID, allowed)
}

func (m *cacheQueueManager) resumeAuthPausedFilter(siteID site.ID, onlyIDs []string) {
	m.mu.Lock()
	now := m.nowRFC3339()
	changed := false
	var notify []cacheQueueRecord
	for _, e := range m.tasks {
		if e.rec.Site != string(siteID) || e.rec.Status != CacheQueuePaused || e.rec.PauseReason != "auth_required" {
			continue
		}
		if onlyIDs != nil && !slices.Contains(onlyIDs, e.rec.ID) {
			continue
		}
		e.rec.Status = CacheQueueQueued
		e.rec.PauseReason = ""
		e.rec.StopReason = ""
		e.rec.NextRunAt = ""
		e.rec.UpdatedAt = now
		e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
		e.rt.resumeNonUserDownloadsOnly = len(e.rec.ActiveDownloadIDs) > 0
		changed = true
		notify = append(notify, e.rec)
	}
	if changed {
		m.saveLoggedLocked("resume_auth_paused")
	}
	m.mu.Unlock()
	m.notifyStates(notify)
	if changed {
		m.wakeSite(siteID)
	}
}

func (m *cacheQueueManager) hasSiteLogin(siteID site.ID) bool {
	if m.b == nil || m.b.credMgr == nil {
		return false
	}
	return m.b.credMgr.HasActiveCredential(string(siteID))
}

func (m *cacheQueueManager) backgroundQuotaAvailable(siteID site.ID) bool {
	if m.b == nil || m.b.subs == nil {
		return true
	}
	ok, _ := m.b.subs.SiteBackgroundQuotaStatus(string(siteID), 1)
	return ok
}

const backgroundQuotaRecoveryBatch = 5

var cacheQueuePagerNetworkRetryDelays = []time.Duration{
	30 * time.Second,
	1 * time.Minute,
	2 * time.Minute,
	5 * time.Minute,
}

func (m *cacheQueueManager) formatDownloadNetworkPauseStopReason(errMsg string) string {
	detail := m.sanitizeText(errMsg)
	for _, prefix := range []string{"已暂停（网络）：", "已暂停（网络）:", "已暂停(网络)：", "已暂停(网络):"} {
		if strings.HasPrefix(detail, prefix) {
			detail = strings.TrimSpace(strings.TrimPrefix(detail, prefix))
			break
		}
	}
	if detail == "" {
		return "网络异常，已自动暂停"
	}
	if strings.HasPrefix(detail, "网络异常") {
		return detail
	}
	return "网络异常，已自动暂停：" + detail
}

func isTransientQueueNetworkError(err error) bool {
	if err == nil {
		return false
	}
	if site.IsKind(err, site.ErrKindNetwork) {
		return true
	}
	var se *site.Error
	if errors.As(err, &se) && se != nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr)
}

func (m *cacheQueueManager) isRunningSiteBackfill(siteID site.ID) bool {
	if m == nil || !siteID.Valid() {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	riskErr := &site.Error{Site: siteID, Kind: site.ErrKindRiskControl}
	for _, e := range m.tasks {
		if e.rec.Site == string(siteID) && e.rec.Status == CacheQueueRunning {
			if e.ensureStrategy().ErrorPolicy(e.rec, riskErr).isolateRiskFromSite {
				return true
			}
		}
	}
	return false
}

func (m *cacheQueueManager) siteBackoffAndQuotaEnds(siteID site.ID, now time.Time) (inBackoff bool, backoffEnd time.Time, quotaExhausted bool, quotaEnd time.Time) {
	if m.b == nil || m.b.subs == nil {
		return false, time.Time{}, false, time.Time{}
	}
	nowUTC := now.UTC()
	if active, until := m.b.subs.IsSiteInBackoff(string(siteID)); active && until.After(nowUTC) {
		inBackoff = true
		backoffEnd = until.UTC()
	}
	if ok, recoverAt := m.b.subs.SiteBackgroundQuotaRecoveryAt(string(siteID), backgroundQuotaRecoveryBatch); !ok {
		quotaExhausted = true
		if !recoverAt.IsZero() {
			quotaEnd = recoverAt.UTC()
		} else {
			quotaEnd = nowUTC.Add(time.Hour)
		}
	}
	return inBackoff, backoffEnd, quotaExhausted, quotaEnd
}

func (m *cacheQueueManager) siteBackoffOrQuotaEnd(siteID site.ID, now time.Time) (bool, time.Time) {
	inBackoff, backoffEnd, quotaExhausted, quotaEnd := m.siteBackoffAndQuotaEnds(siteID, now)
	if !inBackoff && !quotaExhausted {
		return false, time.Time{}
	}
	end := backoffEnd
	if quotaExhausted && quotaEnd.After(end) {
		end = quotaEnd
	}
	return true, end
}

func (m *cacheQueueManager) backoffResumeTimeLocked(siteID site.ID, kind string, now time.Time) time.Time {
	return m.backoffResumeTimeForErrLocked(siteID, kind, nil, now)
}

func (m *cacheQueueManager) backoffResumeTimeForErrLocked(siteID site.ID, kind string, err error, now time.Time) time.Time {
	nowUTC := now.UTC()
	inBackoff, backoffEnd, quotaExhausted, quotaEnd := m.siteBackoffAndQuotaEnds(siteID, nowUTC)
	p := m.pacingForSite(siteID)
	explicitReset := subscription.ExtractRateLimitResetAt(err)
	if subscription.IsLocalRateLimitError(err) {
		baseEnd := explicitReset.UTC()
		if baseEnd.Before(nowUTC) {
			baseEnd = nowUTC
		}
		if quotaExhausted && quotaEnd.After(baseEnd) {
			baseEnd = quotaEnd
		}
		return baseEnd.Add(m.explicitResetJitterLocked(siteID))
	}
	if kind == site.ErrKindQuota && !inBackoff {
		baseEnd := quotaEnd
		if baseEnd.Before(nowUTC) {
			baseEnd = nowUTC
		}
		coolMin, coolMax := p.QuotaCoolMinDelay, p.QuotaCoolMaxDelay
		if coolMin <= 0 && coolMax <= 0 && m.customPacing {
			coolMin, coolMax = p.BackoffCoolMinDelay, p.BackoffCoolMaxDelay
		}
		return baseEnd.Add(m.randDurationLocked(coolMin, coolMax))
	}
	baseEnd := backoffEnd
	if !explicitReset.IsZero() && explicitReset.UTC().After(baseEnd) {
		baseEnd = explicitReset.UTC()
	}
	if quotaExhausted && quotaEnd.After(baseEnd) {
		baseEnd = quotaEnd
	}
	if baseEnd.Before(nowUTC) {
		baseEnd = nowUTC
	}
	// Do NOT stack generic 10–30m BackoffCoolMinSec on top of an explicit server
	// RateLimitResetAt timestamp; wake shortly after resetAt + 5–20s jitter.
	hasExplicitReset := !explicitReset.IsZero() ||
		(m.b != nil && m.b.subs != nil && m.b.subs.HasExplicitRateLimitBackoff(string(siteID)))
	if hasExplicitReset {
		return baseEnd.Add(m.explicitResetJitterLocked(siteID))
	}
	cool := m.randDurationLocked(p.BackoffCoolMinDelay, p.BackoffCoolMaxDelay)
	return baseEnd.Add(cool)
}

// Older journals persisted the display string as the wake-up reason.
func isQuotaWait(reason string) bool {
	return reason == backoffReasonText(site.ErrKindQuota) || reason == "本小时自动请求额度已用完，等待额度恢复"
}

func backoffReasonText(kind string) string {
	switch kind {
	case site.ErrKindRiskControl:
		return "遇到站点风控，等待退避结束"
	case site.ErrKindRateLimited:
		return "遇到站点限流，等待退避结束"
	case site.ErrKindQuota:
		return "本小时共享请求额度已用完，等待额度恢复"
	default:
		return "站点处于退避期，等待退避结束"
	}
}

func isBackoffOrQuotaKind(kind string) bool {
	switch kind {
	case site.ErrKindRiskControl, site.ErrKindRateLimited, site.ErrKindQuota, site.ErrKindBackoff:
		return true
	}
	return false
}

const siteBackfillConsecRiskPauseThreshold = 2

// Keep uncertain responses under the same stop policy as an explicit challenge.
// Never persist an upstream message, endpoint, header value or response body.
func douyinBackfillEvidence(err error) string {
	var se *site.Error
	if errors.As(err, &se) && se != nil {
		if reason := backfillRequestReason(se.Kind, se.HTTPStatus); reason != "" {
			return reason
		}
		switch se.Code {
		case 10000, 10001:
			return fmt.Sprintf("抖音要求验证码（%d）", se.Code)
		case 8, 2154, 2156:
			return fmt.Sprintf("抖音返回访问限制（%d）", se.Code)
		}
	}
	diag, _ := douyin.ExtractResponseDiagnostics(err)
	switch {
	case diag.HasBDTuringParams || diag.HasBDTuringVerify:
		return "抖音明确要求安全验证"
	case diag.HasChallengeField:
		return "抖音返回验证相关字段"
	case diag.HTTPStatus == 403:
		return "抖音安全网关拒绝请求（HTTP 403）"
	case diag.MissingWorkDetail:
		return emptyDetailEvidence
	case diag.EmptyBody:
		return "抖音返回空响应，未确认风控"
	case diag.NonJSON:
		return "抖音返回非 JSON 内容，未确认风控"
	default:
		return "未取得明确风控证据"
	}
}

func backfillWaitReason(sid site.ID, err error) string {
	if sid == site.Douyin {
		return douyinBackfillEvidence(err) + "，仅此补全任务退避，连续两次将自动暂停"
	}
	return "单条作品详情触发风控保护，仅此补全任务退避，连续两次将自动暂停"
}

func (m *cacheQueueManager) enterWaitingBackoffLocked(e *cacheQueueEntry, siteID site.ID, kind string) cacheQueueRecord {
	return m.enterWaitingBackoffWithErrLocked(e, siteID, kind, nil)
}

func (m *cacheQueueManager) enterWaitingBackoffWithErrLocked(e *cacheQueueEntry, siteID site.ID, kind string, err error) cacheQueueRecord {
	isLocalRL := subscription.IsLocalRateLimitError(err)
	explicitReset := subscription.ExtractRateLimitResetAt(err)
	isolatedBackfillRisk := e.ensureStrategy().ErrorPolicy(e.rec, &site.Error{Site: siteID, Kind: kind}).isolateRiskFromSite
	if !isLocalRL && !isolatedBackfillRisk && (kind == site.ErrKindRiskControl || kind == site.ErrKindRateLimited) && m.b != nil && m.b.subs != nil {
		if inBackoff, _ := m.b.subs.IsSiteInBackoff(string(siteID)); !inBackoff {
			m.b.subs.RecordSiteAutomaticStopForUntil(string(siteID), "cache_queue", kind, explicitReset)
		}
	}
	now := m.clock.Now().UTC()
	resumeAt := m.backoffResumeTimeForErrLocked(siteID, kind, err, now)
	e.rec.Status = CacheQueueWaitingBackoff
	e.rec.PauseReason = ""
	if isLocalRL {
		e.rec.StopReason = "操作触发本地限流保护，等待窗口重置"
	} else if isolatedBackfillRisk && (siteID == site.Douyin || e.rec.BackfillPhase == backfillPhaseFallbackDetail) {
		e.rec.StopReason = backfillWaitReason(siteID, err)
	} else {
		e.rec.StopReason = backoffReasonText(kind)
	}
	e.rec.NextRunAt = resumeAt.Format(time.RFC3339)
	e.rec.UpdatedAt = now.Format(time.RFC3339)
	e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
	if m.b != nil {
		level := 0
		if m.b.subs != nil {
			level = m.b.subs.GetSiteSchedulerState(string(siteID)).BackoffLevel
		}
		m.b.logInfo(fmt.Sprintf("cache_queue.backoff site=%s id=%s kind=%s local_rl=%v isolated=%v level=%d next=%s",
			siteID, e.rec.ID, kind, isLocalRL, isolatedBackfillRisk, level, resumeAt.Format(time.RFC3339)))
	}
	m.saveLoggedLocked("enter_backoff")
	return e.rec
}

func (m *cacheQueueManager) enterWaitingBackoffFromProbeLocked(e *cacheQueueEntry, siteID site.ID, kind string, probeErr error) cacheQueueRecord {
	isLocalRL := subscription.IsLocalRateLimitError(probeErr)
	isolatedBackfillRisk := e.ensureStrategy().ErrorPolicy(e.rec, &site.Error{Site: siteID, Kind: kind}).isolateRiskFromSite
	if !isLocalRL && (kind == site.ErrKindRiskControl || kind == site.ErrKindRateLimited) && m.b != nil && probeErr != nil {
		if !isolatedBackfillRisk {
			m.b.recordManualSiteProbeFailure(siteID, probeErr)
		} else if m.b.subs != nil {
			if inBackoff, _ := m.b.subs.IsSiteInBackoff(string(siteID)); inBackoff {
				m.b.recordManualSiteProbeFailure(siteID, probeErr)
			}
		}
	}
	now := m.clock.Now().UTC()
	resumeAt := m.backoffResumeTimeForErrLocked(siteID, kind, probeErr, now)
	e.rec.Status = CacheQueueWaitingBackoff
	e.rec.PauseReason = ""
	if isLocalRL {
		e.rec.StopReason = "操作触发本地限流保护，等待窗口重置"
	} else if isolatedBackfillRisk && (siteID == site.Douyin || e.rec.BackfillPhase == backfillPhaseFallbackDetail) {
		e.rec.StopReason = backfillWaitReason(siteID, probeErr)
	} else if kind == site.ErrKindQuota {
		e.rec.StopReason = backoffReasonText(kind)
	} else {
		e.rec.StopReason = "探测仍处于风控或限流中，等待退避结束"
	}
	e.rec.NextRunAt = resumeAt.Format(time.RFC3339)
	e.rec.UpdatedAt = now.Format(time.RFC3339)
	e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
	if m.b != nil {
		level := 0
		if m.b.subs != nil {
			level = m.b.subs.GetSiteSchedulerState(string(siteID)).BackoffLevel
		}
		m.b.logInfo(fmt.Sprintf("cache_queue.backoff_probe site=%s id=%s kind=%s local_rl=%v isolated=%v level=%d next=%s",
			siteID, e.rec.ID, kind, isLocalRL, isolatedBackfillRisk, level, resumeAt.Format(time.RFC3339)))
	}
	m.saveLoggedLocked("enter_backoff_probe")
	return e.rec
}

// applyBackoffPolicyLocked applies strategy ErrorPolicy backoff rules, including
// self-pausing backfill tasks after consecutive ErrKindRiskControl stops so
// manual ClearSiteBackoff probes never immediately auto-wake them.
func (m *cacheQueueManager) applyBackoffPolicyLocked(e *cacheQueueEntry, siteID site.ID, kind string, stepErr error, isProbe bool) cacheQueueRecord {
	errForPolicy := stepErr
	if errForPolicy == nil {
		errForPolicy = &site.Error{Site: siteID, Kind: kind}
	}
	policy := e.ensureStrategy().ErrorPolicy(e.rec, errForPolicy)
	if policy.consecRiskPauseAt > 0 && kind == site.ErrKindRiskControl {
		if siteID == site.Douyin && m.b != nil {
			diag, _ := douyin.ExtractResponseDiagnostics(stepErr)
			m.b.logInfo(fmt.Sprintf("cache_queue.douyin.backfill_response http=%d bytes=%d evidence=%s", diag.HTTPStatus, diag.BodyBytes, douyinBackfillEvidence(stepErr)))
		}
		e.rec.BackfillConsecRiskStops++
		if e.rec.BackfillConsecRiskStops >= policy.consecRiskPauseAt {
			isolatedBackfillRisk := policy.isolateRiskFromSite
			if m.b != nil && m.b.subs != nil {
				if isProbe && stepErr != nil {
					if !isolatedBackfillRisk {
						m.b.recordManualSiteProbeFailure(siteID, stepErr)
					} else if inBackoff, _ := m.b.subs.IsSiteInBackoff(string(siteID)); inBackoff {
						m.b.recordManualSiteProbeFailure(siteID, stepErr)
					}
				} else if !isolatedBackfillRisk {
					if inBackoff, _ := m.b.subs.IsSiteInBackoff(string(siteID)); !inBackoff {
						m.b.subs.RecordSiteAutomaticStopFor(string(siteID), "cache_queue", kind)
					}
				}
			}
			e.rt.resumePendingDownloads = len(e.rec.ActiveDownloadIDs) > 0
			if m.b != nil {
				m.b.logInfo(fmt.Sprintf("cache_queue.backfill_risk_pause site=%s id=%s consec=%d isolated=%v",
					siteID, e.rec.ID, e.rec.BackfillConsecRiskStops, isolatedBackfillRisk))
			}
			reason := "历史补全连续触发风控，已自动暂停（避免影响定时检查与直播录制，可稍后手动恢复）"
			if siteID == site.Douyin {
				reason = douyinBackfillEvidence(stepErr) + "，连续两次触发保护，历史补全已自动暂停"
			}
			return m.pauseEntryLocked(
				e,
				"risk_control",
				reason,
				"backfill_risk_pause",
				pauseEntryOpts{clearActiveItem: true},
			)
		}
	}
	if isProbe {
		return m.enterWaitingBackoffFromProbeLocked(e, siteID, kind, stepErr)
	}
	return m.enterWaitingBackoffWithErrLocked(e, siteID, kind, stepErr)
}

func (m *cacheQueueManager) selectActiveSiteEntryLocked(siteID site.ID) (*cacheQueueEntry, []cacheQueueRecord) {
	for _, e := range m.tasks {
		if e.rec.Site != string(siteID) {
			continue
		}
		switch e.rec.Status {
		case CacheQueueRunning, CacheQueueWaiting, CacheQueueWaitingBackoff:
			return e, nil
		}
	}
	var notify []cacheQueueRecord
	// Select by descending strategy priority so user-initiated and full_cache
	// queues always run ahead of low-priority background sweeps.
	for _, wantPri := range queuePriorityOrder {
		for _, e := range m.tasks {
			if e.rec.Site != string(siteID) || e.rec.Status != CacheQueueQueued {
				continue
			}
			strat := e.ensureStrategy()
			if strat.Priority() != wantPri {
				continue
			}
			if !m.hasSiteLogin(siteID) && strat.RequiresLogin(e.rec) {
				rec := m.pauseEntryLocked(e, "auth_required", "未登录或登录已失效，重新登录后自动继续", "select_auth_pause", pauseEntryOpts{})
				notify = append(notify, rec)
				continue
			}
			if e.rec.RestThreshold <= 0 {
				e.rec.RestThreshold = m.pickRestThresholdForSiteLocked(siteID)
			}
			now := m.clock.Now().UTC()
			if cooldown := m.siteCooldownUntil[siteID]; cooldown.After(now) {
				delete(m.siteCooldownUntil, siteID)
				e.rec.Status = CacheQueueWaiting
				e.rec.PauseReason = ""
				e.rec.StopReason = "等待本站点间隔结束"
				e.rec.NextRunAt = cooldown.Format(time.RFC3339)
				e.rec.UpdatedAt = now.Format(time.RFC3339)
				m.saveLoggedLocked("select_waiting_cooldown")
				notify = append(notify, e.rec)
				return e, notify
			}
			delete(m.siteCooldownUntil, siteID)
			e.rec.Status = CacheQueueRunning
			e.rec.PauseReason = ""
			e.rec.StopReason = ""
			e.rec.NextRunAt = ""
			e.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("select_running")
			notify = append(notify, e.rec)
			return e, notify
		}
	}
	return nil, notify
}

func (m *cacheQueueManager) runSiteLoop(ctx context.Context, siteID site.ID) {
	wakeCh := m.siteWake[siteID]
	for {
		if ctx.Err() != nil {
			return
		}
		if m.b != nil && m.b.isCacheMigrationRunning() {
			select {
			case <-ctx.Done():
				return
			case <-wakeCh:
				continue
			}
		}

		m.mu.Lock()
		if m.b != nil && m.b.isCacheMigrationRunning() {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-wakeCh:
				continue
			}
		}
		entry, pendingNotify := m.selectActiveSiteEntryLocked(siteID)
		if entry == nil {
			m.mu.Unlock()
			m.notifyStates(pendingNotify)
			select {
			case <-ctx.Done():
				return
			case <-wakeCh:
				continue
			}
		}
		if len(pendingNotify) > 0 {
			m.mu.Unlock()
			m.notifyStates(pendingNotify)
			continue
		}

		// Phase A: Scheduled wait (inter-item delay, long rest, startup delay, or backoff cooldown).
		if entry.rec.Status == CacheQueueWaiting || entry.rec.Status == CacheQueueWaitingBackoff {
			nextAt, pErr := time.Parse(time.RFC3339, entry.rec.NextRunAt)
			now := m.clock.Now().UTC()
			if pErr == nil && now.Before(nextAt) {
				select {
				case <-wakeCh:
				default:
				}
				waitDur := nextAt.Sub(now)
				tm := m.clock.NewTimer(waitDur)
				m.mu.Unlock()

				select {
				case <-ctx.Done():
					tm.Stop()
					return
				case <-wakeCh:
					tm.Stop()
					continue
				case <-tm.C():
				}
				continue
			}

			strat := entry.ensureStrategy()
			if strat.RequiresLogin(entry.rec) && !m.hasSiteLogin(siteID) {
				m.mu.Unlock()
				m.pauseForSite(siteID, "auth_required", "未登录或登录已失效，重新登录后自动继续")
				continue
			}
			if !strat.BypassBackoff(entry.rec) {
				if blocked, _ := m.siteBackoffOrQuotaEnd(siteID, m.clock.Now()); blocked {
					kind := site.ErrKindBackoff
					if !m.backgroundQuotaAvailable(siteID) {
						kind = site.ErrKindQuota
					}
					rec := m.enterWaitingBackoffLocked(entry, siteID, kind)
					m.mu.Unlock()
					m.notifyState(rec)
					continue
				}
			}
			entry.rec.Status = CacheQueueRunning
			entry.rec.PauseReason = ""
			entry.rec.StopReason = ""
			entry.rec.NextRunAt = ""
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("wake_running")
			rec := entry.rec
			m.mu.Unlock()
			m.notifyState(rec)
			continue
		}

		strat := entry.ensureStrategy()
		if strat.RequiresLogin(entry.rec) && !m.hasSiteLogin(siteID) {
			m.mu.Unlock()
			m.pauseForSite(siteID, "auth_required", "未登录或登录已失效，重新登录后自动继续")
			continue
		}

		// Phase B: Monitor or resume the single active derived download item.
		if len(entry.rec.ActiveDownloadIDs) > 0 {
			if m.reconcileActiveDownloads(ctx, siteID, entry, wakeCh) {
				return
			}
			continue
		}

		// Phase C: Advance the entry's strategy by one step and apply its declarative outcome.
		m.runStrategyStepLocked(ctx, siteID, entry)
	}
}

type pauseEntryOpts struct {
	keepNextRunAt             bool
	clearActiveItem           bool
	resumePendingDownloads    bool
	clearResumeNonUserOnly    bool
	resetDownloadNetworkRetry bool
}

// pauseEntryLocked transitions entry into CacheQueuePaused with normalized reason
// fields, updates timestamp/runtime flags, persists state, and returns the record.
// Caller must hold m.mu.
func (m *cacheQueueManager) pauseEntryLocked(
	entry *cacheQueueEntry,
	pauseReason, stopReason, saveOp string,
	opts pauseEntryOpts,
) cacheQueueRecord {
	entry.rec.Status = CacheQueuePaused
	entry.rec.PauseReason = sanitizeCursor(pauseReason)
	entry.rec.StopReason = sanitizeQueueText(stopReason)
	if !opts.keepNextRunAt {
		entry.rec.NextRunAt = ""
	}
	if opts.clearActiveItem {
		entry.rec.ActiveItemKey = ""
		entry.rec.ActiveTitle = ""
	}
	if opts.resumePendingDownloads {
		entry.rt.resumePendingDownloads = true
	}
	if opts.clearResumeNonUserOnly {
		entry.rt.resumeNonUserDownloadsOnly = false
	}
	if opts.resetDownloadNetworkRetry {
		entry.rt.downloadNetworkRetries = 0
	}
	entry.rec.UpdatedAt = m.nowRFC3339()
	m.saveLoggedLocked(saveOp)
	return entry.rec
}

// activeDownloadPauseKind orders terminal/paused states across derived downloads
// in strictly increasing precedence: other < network < user < storage < backoff < auth < app_closed.
type activeDownloadPauseKind int

const (
	activePauseNone activeDownloadPauseKind = iota
	activePauseOther
	activePauseNetwork
	activePauseUser
	activePauseStorage
	activePauseBackoff
	activePauseAuth
	activePauseAppClosed
)

type activeDownloadSummary struct {
	partial                       bool
	stillRunning                  bool
	hasActiveExecution            bool
	queuedDLIDs                   []string
	allSucceeded                  bool
	terminalDegradedOrUnavailable bool

	pauseKind   activeDownloadPauseKind
	pauseReason string
	pauseMsg    string
}

func (s *activeDownloadSummary) recordPause(kind activeDownloadPauseKind, reason, msg string) {
	if kind > s.pauseKind {
		s.pauseKind = kind
		s.pauseReason = reason
		s.pauseMsg = msg
		return
	}
	if kind == s.pauseKind {
		if s.pauseReason == "" && reason != "" {
			s.pauseReason = reason
		}
		if s.pauseMsg == "" && msg != "" {
			s.pauseMsg = msg
		}
	}
}

func (m *cacheQueueManager) inspectActiveDownloads(activeIDs []string, activeItemKey string) activeDownloadSummary {
	summary := activeDownloadSummary{allSucceeded: true}
	if m.b == nil || m.b.dl == nil {
		return summary
	}
	for _, dlID := range activeIDs {
		t, ok, err := m.b.dl.GetTask(dlID)
		if err != nil || !ok {
			summary.allSucceeded = false
			continue
		}
		switch t.Status {
		case "queued":
			summary.stillRunning = true
			summary.queuedDLIDs = append(summary.queuedDLIDs, dlID)
		case "running", "downloading", "muxing":
			summary.stillRunning = true
			summary.hasActiveExecution = true
		case "completed":
			// Part succeeded.
		case "partial":
			summary.partial = true
			summary.terminalDegradedOrUnavailable = summary.terminalDegradedOrUnavailable || isRemoteDegradedOrUnavailableTaskErrorKind(t.ErrorKind)
			if m.b != nil && m.b.lib != nil {
				checkKey := firstNonEmpty(t.ItemKey, activeItemKey)
				if _, exists, lErr := m.b.lib.GetItem(checkKey); lErr != nil || !exists {
					summary.allSucceeded = false
				}
			}
		case "paused":
			summary.allSucceeded = false
			pauseReason := strings.ToLower(strings.TrimSpace(t.PauseReason))
			switch {
			case pauseReason == "user":
				summary.recordPause(activePauseUser, "user", "")
			case pauseReason == "auth_required" || t.ErrorKind == site.ErrKindAuthRequired:
				summary.recordPause(activePauseAuth, "auth_required", "")
			case pauseReason == "risk_control" || isBackoffOrQuotaKind(pauseReason) || isBackoffOrQuotaKind(t.ErrorKind):
				summary.recordPause(activePauseBackoff, firstNonEmpty(t.ErrorKind, pauseReason), "")
			case pauseReason == "app_closed":
				summary.recordPause(activePauseAppClosed, "app_closed", "")
			case pauseReason == "storage" || pauseReason == "disk_full" || pauseReason == "no_space" || t.ErrorKind == site.ErrKindStorage:
				summary.recordPause(activePauseStorage, "storage", strings.TrimSpace(t.ErrorMessage))
			case pauseReason == "network" || t.ErrorKind == site.ErrKindNetwork:
				summary.recordPause(activePauseNetwork, "network", strings.TrimSpace(t.ErrorMessage))
			case pauseReason == "" && strings.TrimSpace(t.ErrorKind) == "":
				summary.recordPause(activePauseUser, "user", "")
			default:
				summary.recordPause(
					activePauseOther,
					firstNonEmpty(pauseReason, strings.ToLower(strings.TrimSpace(t.ErrorKind))),
					strings.TrimSpace(t.ErrorMessage),
				)
			}
		default: // "failed", "canceled"
			summary.allSucceeded = false
			if t.ErrorKind == site.ErrKindAuthRequired {
				summary.recordPause(activePauseAuth, "auth_required", "")
			} else if isBackoffOrQuotaKind(t.ErrorKind) {
				summary.recordPause(activePauseBackoff, t.ErrorKind, "")
			} else if isRemoteDegradedOrUnavailableTaskErrorKind(t.ErrorKind) || t.CanKeepAudioTail() {
				summary.terminalDegradedOrUnavailable = true
			}
		}
	}
	return summary
}

// reconcileActiveDownloads handles Phase B of runSiteLoop: resuming pending derived
// downloads, polling active task states, applying pause/retry/backoff transitions,
// advancing multi-part videos, and finalizing completed items.
// Caller holds m.mu on entry; this method ALWAYS unlocks m.mu before returning.
// Returns exitLoop=true only when ctx has been canceled.
func (m *cacheQueueManager) reconcileActiveDownloads(
	ctx context.Context,
	siteID site.ID,
	entry *cacheQueueEntry,
	wakeCh <-chan struct{},
) (exitLoop bool) {
	activeIDs := append([]string(nil), entry.rec.ActiveDownloadIDs...)
	activeItemKey := entry.rec.ActiveItemKey
	needResume := entry.rt.resumePendingDownloads
	nonUserOnly := entry.rt.resumeNonUserDownloadsOnly
	isProbe := entry.rt.manualProbeOnce
	entry.rt.resumePendingDownloads = false
	entry.rt.resumeNonUserDownloadsOnly = false
	m.mu.Unlock()

	if needResume && m.b != nil && m.b.dl != nil {
		for _, dlID := range activeIDs {
			if t, ok, err := m.b.dl.GetTask(dlID); err == nil && ok {
				if isProbe && (t.Status == "paused" || t.Status == "queued" || t.Status == "failed") {
					_, _ = m.b.dl.ResumeManualProbe(dlID)
				} else if t.Status == "paused" && (!nonUserOnly || strings.ToLower(strings.TrimSpace(t.PauseReason)) != "user") {
					_, _ = m.b.dl.Resume(dlID)
				}
			}
		}
	}

	summary := m.inspectActiveDownloads(activeIDs, activeItemKey)

	// If derived download(s) are still queued (not yet running) while this site is
	// already in backoff, pause those queued tasks for backoff and transition this
	// queue entry to waiting_backoff so the UI stays accurate and other sites run freely.
	// Skip this short-circuit while a one-shot manual probe is in flight for this entry.
	if summary.stillRunning && !summary.hasActiveExecution && len(summary.queuedDLIDs) > 0 && !isProbe {
		if inBackoff, _ := m.siteRiskBackoffOnly(siteID, m.clock.Now()); inBackoff {
			if m.b != nil && m.b.dl != nil {
				for _, dlID := range summary.queuedDLIDs {
					m.b.dl.PauseQueuedForBackoff(dlID, "站点处于退避期，等待退避结束")
				}
			}
			m.mu.Lock()
			var notify *cacheQueueRecord
			if entry.rec.Status == CacheQueueRunning && slices.Equal(entry.rec.ActiveDownloadIDs, activeIDs) {
				rec := m.enterWaitingBackoffLocked(entry, siteID, site.ErrKindBackoff)
				notify = &rec
			}
			m.mu.Unlock()
			if notify != nil {
				m.notifyState(*notify)
			}
			return false
		}
	}

	if summary.stillRunning {
		select {
		case <-ctx.Done():
			return true
		case <-wakeCh:
			return false
		}
	}
	if ctx.Err() != nil {
		return true
	}
	if summary.pauseKind == activePauseAppClosed {
		m.mu.Lock()
		var notify *cacheQueueRecord
		if entry.rec.Status == CacheQueueRunning && slices.Equal(entry.rec.ActiveDownloadIDs, activeIDs) {
			rec := m.pauseEntryLocked(entry, "app_closed", "已暂停（应用关闭）", "pause_app_closed", pauseEntryOpts{
				keepNextRunAt:             true,
				resumePendingDownloads:    true,
				resetDownloadNetworkRetry: true,
			})
			notify = &rec
		}
		m.mu.Unlock()
		if notify != nil {
			m.notifyState(*notify)
		}
		return false
	}

	m.mu.Lock()
	if entry.rec.Status != CacheQueueRunning || !slices.Equal(entry.rec.ActiveDownloadIDs, activeIDs) {
		m.mu.Unlock()
		return false
	}
	wasProbe := entry.rt.manualProbeOnce
	entry.rt.manualProbeOnce = false

	dlPauseOpts := pauseEntryOpts{
		resumePendingDownloads:    true,
		clearResumeNonUserOnly:    true,
		resetDownloadNetworkRetry: true,
	}
	switch summary.pauseKind {
	case activePauseAuth:
		entry.rt.downloadNetworkRetries = 0
		m.mu.Unlock()
		m.pauseForSite(siteID, "auth_required", "登录已失效，重新登录后自动继续")
		return false
	case activePauseBackoff:
		entry.rt.downloadNetworkRetries = 0
		rec := m.applyBackoffPolicyLocked(entry, siteID, summary.pauseReason, nil, wasProbe)
		m.mu.Unlock()
		m.notifyState(rec)
		return false
	case activePauseStorage:
		rec := m.pauseEntryLocked(
			entry,
			"storage",
			firstNonEmpty(m.sanitizeText(summary.pauseMsg), "存储空间不足或写入失败，已自动暂停"),
			"pause_storage_dl",
			dlPauseOpts,
		)
		m.mu.Unlock()
		m.notifyState(rec)
		return false
	case activePauseUser:
		rec := m.pauseEntryLocked(entry, "user", "已手动暂停", "pause_user_dl", dlPauseOpts)
		m.mu.Unlock()
		m.notifyState(rec)
		return false
	case activePauseNetwork:
		if entry.rt.downloadNetworkRetries < len(cacheQueuePagerNetworkRetryDelays) {
			delay := cacheQueuePagerNetworkRetryDelays[entry.rt.downloadNetworkRetries]
			entry.rt.downloadNetworkRetries++
			now := m.clock.Now().UTC()
			nextAt := now.Add(delay)
			entry.rec.Status = CacheQueueWaiting
			entry.rec.PauseReason = ""
			entry.rec.StopReason = fmt.Sprintf("下载遇到网络异常，等待重试（第 %d/%d 次）", entry.rt.downloadNetworkRetries, len(cacheQueuePagerNetworkRetryDelays))
			entry.rec.NextRunAt = nextAt.Format(time.RFC3339)
			entry.rec.UpdatedAt = now.Format(time.RFC3339)
			entry.rt.resumePendingDownloads = true
			entry.rt.resumeNonUserDownloadsOnly = true
			if m.b != nil {
				m.b.logInfo(fmt.Sprintf("cache_queue.download_network_retry site=%s id=%s attempt=%d/%d next=%s",
					siteID, entry.rec.ID, entry.rt.downloadNetworkRetries, len(cacheQueuePagerNetworkRetryDelays), nextAt.Format(time.RFC3339)))
			}
			m.saveLoggedLocked("dl_network_retry")
			rec := entry.rec
			m.mu.Unlock()
			m.notifyState(rec)
			return false
		}
		rec := m.pauseEntryLocked(entry, "network", m.formatDownloadNetworkPauseStopReason(summary.pauseMsg), "pause_network_dl", dlPauseOpts)
		m.mu.Unlock()
		m.notifyState(rec)
		return false
	case activePauseOther:
		cleanReason := firstNonEmpty(sanitizeCursor(summary.pauseReason), "download_paused")
		rec := m.pauseEntryLocked(entry, cleanReason, firstNonEmpty(m.sanitizeText(summary.pauseMsg), "下载已暂停"), "pause_other_dl", dlPauseOpts)
		m.mu.Unlock()
		m.notifyState(rec)
		return false
	}

	// Reconstruct remaining multi-part video enqueuers across app restarts from persisted page numbers.
	if summary.allSucceeded && len(entry.rt.nextPartEnqueuers) == 0 && len(entry.rec.ActivePendingPages) > 0 && m.b != nil {
		if bvid, ok := bilibiliVideoIDFromItemKey(entry.rec.ActiveItemKey); ok {
			entry.rt.nextPartEnqueuers = m.b.buildBilibiliPartEnqueuers(bvid, entry.rec.ActivePendingPages, queueForMid(entry.rec.User))
		} else {
			entry.rec.ActivePendingPages = nil
		}
	}

	// If this was a multi-part video with remaining parts, enqueue the next part before marking the video done.
	if summary.allSucceeded && len(entry.rt.nextPartEnqueuers) > 0 {
		m.advanceMultiPartLocked(ctx, siteID, entry)
		return false
	}

	recSnapshot := entry.rec
	phaseBStrat := entry.ensureStrategy()
	m.mu.Unlock()
	silentDismissedAny := false
	if m.b != nil && m.b.dl != nil {
		for _, dlID := range activeIDs {
			// Wait for runTask (and its synchronous onTaskUpdate -> reconcileManualTaskCompletion)
			// to finish and release activeRun[dlID] BEFORE checking silentDismissTasks or removing.
			_ = m.b.dl.WaitTasks(ctx, dlID)
			if ctx.Err() != nil {
				break
			}
			if m.b.consumeSilentDismissTask(dlID) {
				silentDismissedAny = true
				_ = m.b.dl.Remove(dlID)
				if m.b.events != nil {
					m.b.events.PublishSite(EventTaskUpdated, string(siteID), "auto_refreeze:"+dlID)
				}
			}
		}
	}
	if ctx.Err() != nil {
		return true
	}
	if isSiteBackfillRecord(recSnapshot) || isWeiboBackfillRecord(recSnapshot) {
		summary.allSucceeded = summary.allSucceeded && !summary.partial && !silentDismissedAny
		if !summary.allSucceeded {
			m.b.settleBackfill(ctx, activeItemKey, summary.terminalDegradedOrUnavailable)
		}
	}
	phaseBStrat.OnPhaseBFinished(m.b, recSnapshot, queuePhaseBResult{
		itemKey:                       activeItemKey,
		allSucceeded:                  summary.allSucceeded,
		terminalDegradedOrUnavailable: summary.terminalDegradedOrUnavailable,
		silentDismissedAny:            silentDismissedAny,
		now:                           m.clock.Now().UTC(),
	})
	m.mu.Lock()
	if entry.rec.Status != CacheQueueRunning || !slices.Equal(entry.rec.ActiveDownloadIDs, activeIDs) {
		m.mu.Unlock()
		return false
	}
	rec := m.finishItemOutcomeLocked(entry, summary.allSucceeded)
	m.mu.Unlock()
	if summary.allSucceeded && wasProbe && m.b != nil {
		m.b.onManualSiteRequestSuccess(siteID)
	}
	m.notifyState(rec)
	return false
}

// advanceMultiPartLocked enqueues remaining parts of a multi-part video one by one.
// Caller holds m.mu on entry; this method unlocks m.mu before returning.
func (m *cacheQueueManager) advanceMultiPartLocked(ctx context.Context, siteID site.ID, entry *cacheQueueEntry) {
	for len(entry.rt.nextPartEnqueuers) > 0 {
		nextPart := entry.rt.nextPartEnqueuers[0]
		stepCtx, stepCancel := context.WithCancel(site.WithAutomaticRequests(ctx, "cache_queue"))
		entry.rt.stepCancel = stepCancel
		m.mu.Unlock()

		pids, pErr := nextPart(stepCtx)

		m.mu.Lock()
		stepCancel()
		if entry.rt.stepCancel != nil {
			entry.rt.stepCancel = nil
		}
		if entry.rec.Status != CacheQueueRunning || ctx.Err() != nil {
			m.mu.Unlock()
			return
		}
		if pErr != nil {
			kind := site.KindOf(pErr)
			if kind == site.ErrKindAuthRequired {
				m.mu.Unlock()
				m.pauseForSite(siteID, "auth_required", "登录已失效，重新登录后自动继续")
				return
			}
			if isBackoffOrQuotaKind(kind) {
				rec := m.enterWaitingBackoffWithErrLocked(entry, siteID, kind, pErr)
				m.mu.Unlock()
				m.notifyState(rec)
				return
			}
			entry.rt.nextPartEnqueuers = nil
			entry.rec.ActivePendingPages = nil
			rec := m.finishItemOutcomeLocked(entry, false)
			m.mu.Unlock()
			m.notifyState(rec)
			return
		}
		entry.rt.nextPartEnqueuers = entry.rt.nextPartEnqueuers[1:]
		if len(entry.rec.ActivePendingPages) > 0 {
			entry.rec.ActivePendingPages = entry.rec.ActivePendingPages[1:]
		}
		if len(pids) > 0 {
			entry.rec.ActiveDownloadIDs = pids
			entry.rt.downloadNetworkRetries = 0
			entry.rt.resumeNonUserDownloadsOnly = false
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("next_part")
			m.mu.Unlock()
			return
		}
	}
	// Every remaining part was already complete / produced zero download tasks.
	rec := m.finishItemOutcomeLocked(entry, true)
	m.mu.Unlock()
	m.notifyState(rec)
}

func (m *cacheQueueManager) finishItemOutcomeLocked(entry *cacheQueueEntry, cached bool) cacheQueueRecord {
	nowStr := m.nowRFC3339()
	itemKey := entry.rec.ActiveItemKey
	title := entry.rec.ActiveTitle
	entry.rec.ActiveDownloadIDs = nil
	entry.rec.ActivePendingPages = nil
	entry.rec.ActiveItemKey = ""
	entry.rec.ActiveTitle = ""
	entry.rt.nextPartEnqueuers = nil
	entry.rt.downloadNetworkRetries = 0
	entry.rt.resumeNonUserDownloadsOnly = false

	if itemKey != "" && !slices.Contains(entry.rec.ProcessedKeys, itemKey) {
		entry.rec.ProcessedKeys = append(entry.rec.ProcessedKeys, itemKey)
	}

	zeroAPI := entry.rt.lastItemZeroAPI
	entry.rt.lastItemZeroAPI = false

	if cached {
		entry.rec.CachedCount++
		// Only API-consuming items count toward API long rest (0-API list-reused
		// CDN downloads stay fast without triggering 10–25m API rest pauses).
		if !zeroAPI {
			entry.rec.SinceRestCount++
		}
		if itemKey != "" {
			if title == "" && m.b != nil && m.b.lib != nil {
				if meta, ok, err := m.b.lib.GetItem(itemKey); err == nil && ok && meta.Title != "" {
					title = trimQueueSummaryTitle(meta.Title)
				}
			}
			summary := CacheQueueRecentItem{
				ItemKey:  itemKey,
				Title:    sanitizeQueueText(firstNonEmpty(title, itemKey)),
				CachedAt: nowStr,
			}
			entry.rec.RecentItems = append([]CacheQueueRecentItem{summary}, entry.rec.RecentItems...)
			if len(entry.rec.RecentItems) > maxCacheQueueRecentItems {
				entry.rec.RecentItems = entry.rec.RecentItems[:maxCacheQueueRecentItems]
			}
		}
	} else {
		entry.rec.SkippedCount++
	}

	if completedRec, completed := entry.ensureStrategy().OnItemFinishedLocked(m, entry, itemKey, cached); completed {
		return completedRec
	}

	siteID := site.ID(entry.rec.Site)
	p := m.pacingForSite(siteID)
	if entry.rec.RestThreshold <= 0 {
		entry.rec.RestThreshold = m.pickRestThresholdForSiteLocked(siteID)
	}
	var delay time.Duration
	reason := "等待下一条"
	if cached && !zeroAPI && entry.rec.SinceRestCount >= entry.rec.RestThreshold {
		delay = m.randDurationLocked(p.LongRestMinDelay, p.LongRestMaxDelay)
		entry.rec.SinceRestCount = 0
		entry.rec.RestThreshold = m.pickRestThresholdForSiteLocked(siteID)
		reason = "已完成一批缓存，长歇等待中"
	} else if zeroAPI && (p.ZeroAPIItemMinDelay > 0 || p.ZeroAPIItemMaxDelay > 0) {
		delay = m.randDurationLocked(p.ZeroAPIItemMinDelay, p.ZeroAPIItemMaxDelay)
	} else {
		delay = m.randDurationLocked(p.ItemMinDelay, p.ItemMaxDelay)
	}
	nextAt := m.clock.Now().UTC().Add(delay)
	if m.hasEarlierRunnableOnSiteLocked(siteID, entry) {
		m.recordSiteCooldownLocked(siteID, nextAt)
		entry.rec.Status = CacheQueueQueued
		entry.rec.PauseReason = ""
		entry.rec.StopReason = ""
		entry.rec.NextRunAt = ""
		entry.rec.UpdatedAt = nowStr
		m.saveLoggedLocked("yield_reordered")
		return entry.rec
	}
	entry.rec.Status = CacheQueueWaiting
	entry.rec.PauseReason = ""
	entry.rec.StopReason = reason
	entry.rec.NextRunAt = nextAt.Format(time.RFC3339)
	entry.rec.UpdatedAt = nowStr
	m.saveLoggedLocked("wait_next")
	return entry.rec
}

// advanceCandidateStep delegates one Phase-C step through the entry's queueJobStrategy.
// Caller holds m.mu on entry; this method unlocks m.mu before returning.
func (m *cacheQueueManager) advanceCandidateStep(ctx context.Context, siteID site.ID, entry *cacheQueueEntry) {
	m.runStrategyStepLocked(ctx, siteID, entry)
}

// runStrategyStepLocked executes one Phase-C step for entry via its queueJobStrategy
// and applies the returned declarative stepOutcome.
// Caller holds m.mu on entry; this method ALWAYS unlocks m.mu before returning.
func (m *cacheQueueManager) runStrategyStepLocked(ctx context.Context, siteID site.ID, entry *cacheQueueEntry) {
	strat := entry.ensureStrategy()
	env := &queueStepEnv{
		m:      m,
		siteID: siteID,
		entry:  entry,
	}
	out := strat.Step(ctx, env)
	m.applyStepOutcomeLocked(siteID, entry, strat, out)
}

// applyStepOutcomeLocked applies a declarative stepOutcome under m.mu, persists state,
// unlocks m.mu, executes post-unlock side effects/conflict notifications, and notifies subscribers.
// Caller holds m.mu on entry; this method ALWAYS unlocks m.mu before returning.
func (m *cacheQueueManager) applyStepOutcomeLocked(siteID site.ID, entry *cacheQueueEntry, strat queueJobStrategy, out stepOutcome) {
	switch out.kind {
	case stepAborted:
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		return

	case stepContinue:
		var notifyRec *cacheQueueRecord
		if out.saveOp != "" {
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked(out.saveOp)
		}
		if out.notify {
			rec := entry.rec
			notifyRec = &rec
		}
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		if notifyRec != nil {
			m.notifyState(*notifyRec)
		}
		return

	case stepWait:
		if out.clearActive {
			entry.rec.ActiveItemKey = ""
			entry.rec.ActiveTitle = ""
		}
		var rec cacheQueueRecord
		if out.useSkippedPageDelay {
			rec = m.enterSkippedPageWaitLocked(entry, siteID, out.waitReason)
		} else {
			now := m.clock.Now().UTC()
			nowStr := now.Format(time.RFC3339)
			if out.waitDelay <= 0 && !out.forceWait {
				entry.rec.UpdatedAt = nowStr
				if out.saveOp != "" {
					m.saveLoggedLocked(out.saveOp)
				}
				rec = entry.rec
			} else {
				nextAt := now.Add(out.waitDelay)
				if out.yieldIfPreempted && m.hasEarlierRunnableOnSiteLocked(siteID, entry) {
					if !out.skipSiteCooldownOnYield {
						m.recordSiteCooldownLocked(siteID, nextAt)
					}
					entry.rec.Status = CacheQueueQueued
					entry.rec.PauseReason = ""
					entry.rec.StopReason = ""
					entry.rec.NextRunAt = ""
					entry.rec.UpdatedAt = nowStr
					m.saveLoggedLocked(firstNonEmpty(out.saveOp, "wait_yield_reordered"))
					rec = entry.rec
				} else {
					entry.rec.Status = CacheQueueWaiting
					entry.rec.PauseReason = ""
					entry.rec.StopReason = sanitizeQueueText(out.waitReason)
					entry.rec.NextRunAt = nextAt.Format(time.RFC3339)
					entry.rec.UpdatedAt = nowStr
					m.saveLoggedLocked(firstNonEmpty(out.saveOp, "wait"))
					rec = entry.rec
				}
			}
		}
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		m.notifyState(rec)
		return

	case stepBackoff:
		kind := out.errKind
		if kind == "" && out.err != nil {
			kind = site.KindOf(out.err)
		}
		if kind == "" {
			kind = site.ErrKindBackoff
		}
		rec := m.applyBackoffPolicyLocked(entry, siteID, kind, out.err, out.fromProbe)
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		m.notifyState(rec)
		return

	case stepPause:
		if out.siteWidePause {
			m.mu.Unlock()
			m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
			m.pauseForSite(siteID, out.pauseReason, out.stopReason)
			return
		}
		rec := m.pauseEntryLocked(entry, out.pauseReason, out.stopReason, firstNonEmpty(out.saveOp, "step_pause"), pauseEntryOpts{
			clearActiveItem:           out.clearActive,
			resetDownloadNetworkRetry: true,
		})
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		m.notifyState(rec)
		return

	case stepStop:
		entry.rec.Status = CacheQueueStopped
		entry.rec.PauseReason = ""
		entry.rec.StopReason = sanitizeQueueText(out.stopReason)
		entry.rec.NextRunAt = ""
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked(firstNonEmpty(out.saveOp, "step_stop"))
		rec := entry.rec
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		m.notifyState(rec)
		return

	case stepEnqueued:
		entry.rec.ActiveDownloadIDs = append([]string(nil), out.enqueued.taskIDs...)
		entry.rec.ActivePendingPages = append([]int(nil), out.enqueued.pendingPages...)
		entry.rt.nextPartEnqueuers = out.enqueued.nextParts
		entry.rt.lastItemZeroAPI = out.zeroAPI
		entry.rec.ActiveItemKey = sanitizeItemKey(out.itemKey)
		entry.rec.ActiveTitle = sanitizeQueueText(out.title)
		if out.keepManualProbe {
			entry.rt.manualProbeOnce = true
		}
		entry.rt.resumePendingDownloads = false
		entry.rt.resumeNonUserDownloadsOnly = false
		entry.rt.downloadNetworkRetries = 0
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked(firstNonEmpty(out.saveOp, "enqueued_item"))
		rec := entry.rec
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		m.notifyState(rec)
		return

	case stepItemDone:
		entry.rt.lastItemZeroAPI = out.zeroAPI
		if out.itemKey != "" {
			entry.rec.ActiveItemKey = sanitizeItemKey(out.itemKey)
		}
		entry.rec.ActiveTitle = sanitizeQueueText(out.title)
		rec := m.finishItemOutcomeLocked(entry, out.cached)
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		m.notifyState(rec)
		return

	case stepComplete:
		strat.OnCompleteLocked(entry)
		entry.rec.Status = CacheQueueCompleted
		entry.rec.PauseReason = ""
		entry.rec.StopReason = ""
		entry.rec.NextRunAt = ""
		if out.note != "" {
			entry.rec.Note = sanitizeQueueText(out.note)
		}
		entry.rec.UpdatedAt = m.nowRFC3339()
		m.saveLoggedLocked(firstNonEmpty(out.saveOp, "complete"))
		rec := entry.rec
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		m.notifyState(rec)
		return

	default:
		m.mu.Unlock()
		m.flushStepSideEffects(out.postActions, out.conflicts, out.afterUnlock)
		return
	}
}

// flushStepSideEffects runs deferred Tier-0 postInspect actions, publishes batched
// conflict notifications, and runs any post-unlock completion callback outside m.mu.
func (m *cacheQueueManager) flushStepSideEffects(postActions []func(), conflicts []cacheConflictRecord, afterUnlock func()) {
	for _, fn := range postActions {
		if fn != nil {
			fn()
		}
	}
	if afterUnlock != nil {
		afterUnlock()
	}
	if m.b == nil || len(conflicts) == 0 {
		return
	}
	notifiedSites := make(map[string]bool, len(conflicts))
	for _, c := range conflicts {
		if c.Site != "" && !notifiedSites[c.Site] {
			notifiedSites[c.Site] = true
			m.b.notifyConflictPreCache(c.Site)
		}
	}
	if m.b.events == nil {
		return
	}
	if len(conflicts) == 1 {
		c := conflicts[0]
		m.b.events.PublishSite(EventCacheConflictsChanged, c.Site, c.ItemKey)
		return
	}
	batchSite := conflicts[0].Site
	for _, c := range conflicts[1:] {
		if c.Site != batchSite {
			batchSite = ""
			break
		}
	}
	m.b.events.PublishSite(EventCacheConflictsChanged, batchSite, fmt.Sprintf("batch:%d", len(conflicts)))
}

func queueCursorsEqual(siteID site.ID, prevCursor, cleanNext string) bool {
	if prevCursor == "" || cleanNext == "" {
		return false
	}
	if cleanNext == prevCursor {
		return true
	}
	if siteID == site.X {
		return x.SamePaginationCursor(prevCursor, cleanNext)
	}
	return false
}

func canAdvanceQueuePageCursor(siteID site.ID, list, prevCursor, nextCursor string, nextHasMore, pageFetchedFromAPI bool) (cleanNext string, canAdvance bool) {
	cleanNext = sanitizeQueueCursorForSite(siteID, nextCursor)
	if !nextHasMore {
		return cleanNext, false
	}
	if cleanNext == "" {
		if !pageFetchedFromAPI && siteID == site.Bilibili && list == "videos" && strings.TrimSpace(nextCursor) == "" && prevCursor == "" {
			return "", true
		}
		return "", false
	}
	if queueCursorsEqual(siteID, prevCursor, cleanNext) {
		return cleanNext, false
	}
	return cleanNext, true
}

func queueCursorGuardReason(siteID site.ID, prevCursor, rawNext, cleanNext string) string {
	if cleanNext == "" {
		if strings.TrimSpace(rawNext) != "" {
			return "cursor_sanitized_empty"
		}
		return "cursor_empty"
	}
	if queueCursorsEqual(siteID, prevCursor, cleanNext) {
		return "cursor_stalled"
	}
	return "no_more"
}

// timelineMatchBuffer holds shared in-memory subscribed-timeline pagination and
// matched-item draining state for backfill and quality-recheck queue jobs.
type timelineMatchBuffer[T any] struct {
	matched        []T
	subTotal       int
	subPages       int
	subZeroPages   int
	pendingCursor  string
	pendingUIDDone bool
}

func (b *timelineMatchBuffer[T]) resetSubCounters() {
	b.subTotal = 0
	b.subPages = 0
	b.subZeroPages = 0
}

func (b *timelineMatchBuffer[T]) popMatched() (item T, remaining int) {
	item = b.matched[0]
	b.matched = b.matched[1:]
	return item, len(b.matched)
}

func (b *timelineMatchBuffer[T]) restoreMatched(item T) {
	b.matched = append([]T{item}, b.matched...)
}

func (b *timelineMatchBuffer[T]) advanceUIDLocked(entry *cacheQueueEntry) {
	entry.rec.BackfillSubIndex++
	entry.rec.BackfillSubCursor = ""
	b.resetSubCounters()
}

func (b *timelineMatchBuffer[T]) commitPendingCursorLocked(siteID site.ID, entry *cacheQueueEntry) {
	if b.pendingUIDDone {
		b.advanceUIDLocked(entry)
	} else if b.pendingCursor != "" {
		entry.rec.BackfillSubCursor = sanitizeQueueCursorForSite(siteID, b.pendingCursor)
	}
	b.pendingCursor = ""
	b.pendingUIDDone = false
}

func (b *timelineMatchBuffer[T]) selectActiveUIDLocked(
	entry *cacheQueueEntry,
	candidateUIDs []string,
	pendingByUID map[string][]library.ItemMetadata,
	skipIfFallbackPhase bool,
) (string, bool) {
	if len(entry.rec.BackfillSubUIDs) == 0 && len(candidateUIDs) > 0 &&
		(!skipIfFallbackPhase || entry.rec.BackfillPhase != backfillPhaseFallbackDetail) {
		entry.rec.BackfillSubUIDs = append([]string(nil), candidateUIDs...)
		entry.rec.BackfillSubIndex = 0
		entry.rec.BackfillSubCursor = ""
		b.resetSubCounters()
	}
	for entry.rec.BackfillSubIndex < len(entry.rec.BackfillSubUIDs) {
		uid := entry.rec.BackfillSubUIDs[entry.rec.BackfillSubIndex]
		if len(pendingByUID[uid]) > 0 {
			return uid, true
		}
		b.advanceUIDLocked(entry)
	}
	return "", false
}

type timelinePageFetchResult[T any] struct {
	matched               []T
	nextCursor            string
	hasMore               bool
	uncertainEmpty        bool
	fetchedCount          int
	pageMaxNonPinnedPubTs int64
	err                   error
}

type timelineMatchStep[T any] struct {
	strat               queueJobStrategy
	buf                 *timelineMatchBuffer[T]
	uid                 string
	uidCands            []library.ItemMetadata
	activeTitlePrefix   string
	matchedSaveOp       string
	maxPages            int
	maxZeroMatchPages   int
	timeCutoffSlack     time.Duration
	resetConsecRiskStop bool
	waitOutcome         func(reason string) stepOutcome
	skipErrReason       string
	uncertainEmptyMsg   string
	continueWaitReason  string
	fetchPage           func(stepCtx context.Context, uid, cur string, totalFetched int, pending map[string]library.ItemMetadata) timelinePageFetchResult[T]
}

func timelinePageOlderThanPendingCutoff(pending map[string]library.ItemMetadata, pageMaxNonPinnedPubTs int64, slack time.Duration) bool {
	if slack <= 0 || pageMaxNonPinnedPubTs <= 0 || len(pending) == 0 {
		return false
	}
	var minPendingPubTs int64
	for _, pm := range pending {
		if pm.PubTs <= 0 {
			return false
		}
		if minPendingPubTs == 0 || pm.PubTs < minPendingPubTs {
			minPendingPubTs = pm.PubTs
		}
	}
	return minPendingPubTs > 0 && pageMaxNonPinnedPubTs < minPendingPubTs-int64(slack/time.Second)
}

func (s timelineMatchStep[T]) runLocked(ctx context.Context, env *queueStepEnv) stepOutcome {
	m := env.m
	siteID := env.siteID
	entry := env.entry

	isProbe, blockedOut, blocked := env.acquireProbeOrBackoffLocked()
	if blocked {
		return blockedOut
	}

	cur := entry.rec.BackfillSubCursor
	totalFetched := s.buf.subTotal
	pendingForUID := make(map[string]library.ItemMetadata, len(s.uidCands))
	for _, it := range s.uidCands {
		if rawID := strings.TrimSpace(it.RawID); rawID != "" {
			pendingForUID[rawID] = it
		}
	}

	entry.rec.BackfillPhase = backfillPhaseSubscribedTimeline
	entry.rec.ActiveItemKey = ""
	entry.rec.ActiveTitle = sanitizeQueueText(s.activeTitlePrefix + s.uid)
	entry.rec.UpdatedAt = m.nowRFC3339()

	var page timelinePageFetchResult[T]
	aborted := env.runUnlockedCancellable(ctx, isProbe, nil, func(stepCtx context.Context) {
		page = s.fetchPage(stepCtx, s.uid, cur, totalFetched, pendingForUID)
		if page.err == nil && !page.uncertainEmpty {
			env.recordAPISuccess(isProbe)
		}
	})
	if aborted {
		return stepOutcome{kind: stepAborted}
	}

	if page.err != nil {
		if out, handled := env.errorOutcomeLocked(s.strat, page.err, isProbe, true, nil); handled {
			return out
		}
		s.buf.advanceUIDLocked(entry)
		return s.waitOutcome(s.skipErrReason)
	}
	if page.uncertainEmpty {
		if s.resetConsecRiskStop {
			entry.rec.BackfillConsecRiskStops = 0
		}
		s.buf.advanceUIDLocked(entry)
		return s.waitOutcome(s.uncertainEmptyMsg)
	}
	if s.resetConsecRiskStop {
		entry.rec.BackfillConsecRiskStops = 0
	}

	s.buf.subTotal += page.fetchedCount
	s.buf.subPages++
	if len(page.matched) > 0 {
		s.buf.subZeroPages = 0
	} else {
		s.buf.subZeroPages++
	}

	olderThanCutoff := timelinePageOlderThanPendingCutoff(pendingForUID, page.pageMaxNonPinnedPubTs, s.timeCutoffSlack)
	hitPageCap := (s.maxPages > 0 && s.buf.subPages >= s.maxPages) ||
		(s.maxZeroMatchPages > 0 && s.buf.subZeroPages >= s.maxZeroMatchPages)

	cleanNext, canAdvance := canAdvanceQueuePageCursor(siteID, entry.rec.List, cur, page.nextCursor, page.hasMore, true)
	if page.hasMore && !canAdvance && m.b != nil {
		m.b.logInfo(fmt.Sprintf("cache_queue.timeline_cursor_guard_stop site=%s id=%s uid=%s reason=%s",
			siteID, entry.rec.ID, s.uid, queueCursorGuardReason(siteID, cur, page.nextCursor, cleanNext)))
	}
	uidDone := !canAdvance || len(pendingForUID) == 0 || olderThanCutoff || hitPageCap

	if len(page.matched) > 0 {
		s.buf.matched = page.matched
		s.buf.pendingCursor = cleanNext
		s.buf.pendingUIDDone = uidDone
		return stepOutcome{
			kind:   stepContinue,
			saveOp: s.matchedSaveOp,
			notify: true,
		}
	}

	if uidDone {
		s.buf.advanceUIDLocked(entry)
	} else {
		entry.rec.BackfillSubCursor = cleanNext
	}
	return s.waitOutcome(s.continueWaitReason)
}

type timelineDrainStep[T any] struct {
	buf      *timelineMatchBuffer[T]
	itemMeta func(T) (itemKey, title string)
	execute  func(stepCtx context.Context, match T) error
	finalize func(match T, itemKey, title string, stepErr error) stepOutcome
}

func (s timelineDrainStep[T]) runLocked(ctx context.Context, env *queueStepEnv) stepOutcome {
	m := env.m
	siteID := env.siteID
	entry := env.entry

	match, remaining := s.buf.popMatched()
	commitCursor := remaining == 0
	itemKey, title := s.itemMeta(match)
	entry.rec.BackfillPhase = backfillPhaseSubscribedTimeline
	entry.rec.ActiveItemKey = sanitizeItemKey(itemKey)
	entry.rec.ActiveTitle = sanitizeQueueText(title)
	entry.rec.UpdatedAt = m.nowRFC3339()

	var stepErr error
	aborted := env.runUnlockedCancellable(ctx, false, nil, func(stepCtx context.Context) {
		stepErr = s.execute(stepCtx, match)
	})
	if aborted {
		if stepErr != nil && ctx.Err() == nil {
			s.buf.restoreMatched(match)
		}
		return stepOutcome{kind: stepAborted}
	}

	if commitCursor {
		s.buf.commitPendingCursorLocked(siteID, entry)
	}
	return s.finalize(match, itemKey, title, stepErr)
}

func (m *cacheQueueManager) enterSkippedPageWaitLocked(entry *cacheQueueEntry, siteID site.ID, reason string) cacheQueueRecord {
	now := m.clock.Now().UTC()
	nowStr := now.Format(time.RFC3339)
	delay := m.skippedPageDelayLocked(siteID)
	if delay <= 0 {
		entry.rec.UpdatedAt = nowStr
		m.saveLoggedLocked("advance_skipped_page")
		return entry.rec
	}
	nextAt := now.Add(delay)
	if m.hasEarlierRunnableOnSiteLocked(siteID, entry) {
		m.recordSiteCooldownLocked(siteID, nextAt)
		entry.rec.Status = CacheQueueQueued
		entry.rec.PauseReason = ""
		entry.rec.StopReason = ""
		entry.rec.NextRunAt = ""
		entry.rec.UpdatedAt = nowStr
		m.saveLoggedLocked("skip_page_yield_reordered")
		return entry.rec
	}
	entry.rec.Status = CacheQueueWaiting
	entry.rec.PauseReason = ""
	entry.rec.StopReason = sanitizeQueueText(reason)
	entry.rec.NextRunAt = nextAt.Format(time.RFC3339)
	entry.rec.UpdatedAt = nowStr
	m.saveLoggedLocked("wait_skipped_page")
	return entry.rec
}

func (m *cacheQueueManager) recordQueueAutomaticSuccess(siteID site.ID) {
	if m.b != nil && m.b.subs != nil {
		m.b.subs.RecordSiteAutomaticSuccessByPolicy(string(siteID))
	}
}

func lookupQueueExistingItem(b *Backend, key string) (library.ItemMetadata, bool) {
	if b == nil || b.lib == nil || key == "" {
		return library.ItemMetadata{}, false
	}
	if meta, ok, err := b.lib.GetItem(key); err == nil && ok {
		return meta, true
	}
	if strings.HasPrefix(key, "douyin:video:") {
		alt := "douyin:dynamic:" + strings.TrimPrefix(key, "douyin:video:")
		if meta, ok, err := b.lib.GetItem(alt); err == nil && ok {
			return meta, true
		}
	} else if strings.HasPrefix(key, "douyin:dynamic:") {
		alt := "douyin:video:" + strings.TrimPrefix(key, "douyin:dynamic:")
		if meta, ok, err := b.lib.GetItem(alt); err == nil && ok {
			return meta, true
		}
	}
	return library.ItemMetadata{}, false
}

// queueShouldCache tells whether a cache queue (全部缓存, 定期全部缓存)
// caches an item of the list: one not cached yet or failed, and one cached
// but incomplete (partial, missing records, pages without a file), whose
// missing parts caching again fills while valid files are kept. Items being
// cached, complete ones, paused tasks (continued from the task page) and
// items that only have a better quality available are skipped.
func (b *Backend) queueShouldCache(key string, st library.DotState) bool {
	if b != nil && b.subs != nil && key != "" {
		if excluded, err := b.subs.IsCacheExcluded(key); err == nil && excluded {
			return false
		}
	}
	switch st.Dot {
	case "ring", "green":
		return false
	case "yellow":
		if strings.HasPrefix(st.Label, "已暂停") || b == nil || b.lib == nil {
			return false
		}
		meta, ok, err := b.lib.GetItem(key)
		if err != nil {
			return false
		}
		if ok && (meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta)) {
			return false
		}
		// A partial task without an indexed item yet still needs caching.
		return !ok || library.NeedsCompletion(meta)
	}
	if b != nil && b.lib != nil && key != "" {
		if meta, ok, err := b.lib.GetItem(key); err == nil && ok && (meta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(meta)) {
			return false
		}
	}
	return true
}
