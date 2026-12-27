package service

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// queueJobKind identifies one of the four cacheQueueManager job families.
type queueJobKind string

const (
	queueJobKindCreatorList    queueJobKind = "creator_list"
	queueJobKindQualityRecheck queueJobKind = CacheQueueKindQualityRecheck
	queueJobKindWeiboBackfill  queueJobKind = CacheQueueKindWeiboBackfill
	queueJobKindSiteBackfill   queueJobKind = CacheQueueKindSiteBackfill
)

// queueJobPriority orders per-site queue scheduling (higher priority runs first).
type queueJobPriority int

const (
	queuePriorityLow    queueJobPriority = 0
	queuePriorityNormal queueJobPriority = 10
)

// queuePriorityOrder lists scheduler selection tiers from highest to lowest priority.
var queuePriorityOrder = []queueJobPriority{
	queuePriorityNormal,
	queuePriorityLow,
}

// queueErrorAction describes the scheduler-level disposition for a step or Phase-B error.
type queueErrorAction int

const (
	queueErrorItemSkip queueErrorAction = iota
	queueErrorAuthPause
	queueErrorBackoff
	queueErrorStoragePause
	queueErrorNetworkRetry
	queueErrorStop
)

// queueErrorDecision is the policy verdict returned by queueJobStrategy.ErrorPolicy.
type queueErrorDecision struct {
	action              queueErrorAction
	errKind             string
	isolateRiskFromSite bool
	consecRiskPauseAt   int
	pauseReason         string
	stopReason          string
	saveOp              string
}

// queuePhaseBResult summarizes the terminal state of a derived download monitored in Phase B.
type queuePhaseBResult struct {
	itemKey                       string
	allSucceeded                  bool
	terminalDegradedOrUnavailable bool
	silentDismissedAny            bool
	now                           time.Time
}

// stepOutcomeKind is the declarative transition returned by queueJobStrategy.Step.
type stepOutcomeKind int

const (
	// stepAborted indicates the entry left CacheQueueRunning or ctx was canceled while unlocked.
	stepAborted stepOutcomeKind = iota
	// stepContinue keeps the entry in CacheQueueRunning for the next loop iteration.
	stepContinue
	// stepWait moves the entry into CacheQueueWaiting (or yields to queued when preempted).
	stepWait
	// stepBackoff transitions the entry into CacheQueueWaitingBackoff (or self-pauses per ErrorPolicy).
	stepBackoff
	// stepPause transitions this entry (or the whole site when siteWidePause) into CacheQueuePaused.
	stepPause
	// stepStop transitions the entry into CacheQueueStopped.
	stepStop
	// stepEnqueued attaches derived download tasks and enters Phase B monitoring.
	stepEnqueued
	// stepItemDone completes one item synchronously via finishItemOutcomeLocked.
	stepItemDone
	// stepComplete marks the entry CacheQueueCompleted via strategy cleanup.
	stepComplete
)

// stepOutcome declaratively describes the state transition and post-unlock side effects
// produced by one execution of queueJobStrategy.Step.
type stepOutcome struct {
	kind stepOutcomeKind

	saveOp      string
	notify      bool
	postActions []func()
	conflicts   []cacheConflictRecord
	afterUnlock func()

	// stepWait
	waitDelay               time.Duration
	forceWait               bool
	useSkippedPageDelay     bool
	yieldIfPreempted        bool
	skipSiteCooldownOnYield bool
	waitReason              string

	// stepBackoff
	errKind   string
	err       error
	fromProbe bool

	// stepPause / stepStop
	pauseReason   string
	stopReason    string
	siteWidePause bool
	clearActive   bool

	// stepEnqueued / stepItemDone
	enqueued        queueEnqueued
	itemKey         string
	title           string
	zeroAPI         bool
	keepManualProbe bool
	cached          bool

	// stepComplete
	note string
}

// queueStepEnv passes locked scheduler context and unlock-for-I/O helpers to queueJobStrategy.Step.
type queueStepEnv struct {
	m      *cacheQueueManager
	siteID site.ID
	entry  *cacheQueueEntry
}

// acquireProbeOrBackoffLocked consumes manualProbeOnce if armed, or checks whether
// the site is currently blocked by backoff/background quota. Caller holds m.mu.
func (env *queueStepEnv) acquireProbeOrBackoffLocked() (isProbe bool, blockedOutcome stepOutcome, blocked bool) {
	if env.entry.rt.manualProbeOnce {
		env.entry.rt.manualProbeOnce = false
		return true, stepOutcome{}, false
	}
	if isBlocked, _ := env.m.siteBackoffOrQuotaEnd(env.siteID, env.m.clock.Now()); isBlocked {
		kind := site.ErrKindBackoff
		if !env.m.backgroundQuotaAvailable(env.siteID) {
			kind = site.ErrKindQuota
		}
		return false, stepOutcome{kind: stepBackoff, errKind: kind}, true
	}
	return false, stepOutcome{}, false
}

// runUnlocked releases m.mu, runs fn without holding the queue lock, re-acquires m.mu,
// and reports whether the entry left CacheQueueRunning or ctx was canceled.
func (env *queueStepEnv) runUnlocked(ctx context.Context, fn func()) (aborted bool) {
	env.m.mu.Unlock()
	fn()
	env.m.mu.Lock()
	return env.entry.rec.Status != CacheQueueRunning || ctx.Err() != nil
}

// runUnlockedCancellableWithBase registers entry.rt.stepCancel derived from baseCtx,
// unlocks m.mu, runs beforeIO (if any) and fn(stepCtx), re-acquires m.mu, clears
// stepCancel, and reports whether the entry left CacheQueueRunning or ctx was canceled.
func (env *queueStepEnv) runUnlockedCancellableWithBase(
	ctx context.Context,
	baseCtx context.Context,
	beforeIO func(),
	fn func(stepCtx context.Context),
) (aborted bool) {
	stepCtx, stepCancel := context.WithCancel(baseCtx)
	env.entry.rt.stepCancel = stepCancel
	env.m.mu.Unlock()

	if beforeIO != nil {
		beforeIO()
	}
	fn(stepCtx)

	env.m.mu.Lock()
	stepCancel()
	if env.entry.rt.stepCancel != nil {
		env.entry.rt.stepCancel = nil
	}
	return env.entry.rec.Status != CacheQueueRunning || ctx.Err() != nil
}

// runUnlockedCancellable wraps ctx with automatic cache_queue or manual-probe request
// metadata, registers entry.rt.stepCancel, unlocks m.mu for I/O, and re-acquires m.mu.
func (env *queueStepEnv) runUnlockedCancellable(
	ctx context.Context,
	isProbe bool,
	beforeIO func(),
	fn func(stepCtx context.Context),
) (aborted bool) {
	baseStepCtx := site.WithAutomaticRequests(ctx, "cache_queue")
	if isProbe {
		baseStepCtx = site.WithManualProbe(ctx)
	}
	return env.runUnlockedCancellableWithBase(ctx, baseStepCtx, beforeIO, fn)
}

// runUnlockedRawCancellable registers entry.rt.stepCancel directly on ctx without
// attaching site.WithAutomaticRequests (used for pure-CDN fetches isolated from API quota/backoff).
func (env *queueStepEnv) runUnlockedRawCancellable(
	ctx context.Context,
	fn func(stepCtx context.Context),
) (aborted bool) {
	return env.runUnlockedCancellableWithBase(ctx, ctx, nil, fn)
}

// recordAPISuccess updates manual-probe or automatic-success backoff accounting after
// a successful site API request. Safe to call outside m.mu.
func (env *queueStepEnv) recordAPISuccess(isProbe bool) {
	if env.m == nil || env.m.b == nil {
		return
	}
	if isProbe {
		env.m.b.onManualSiteRequestSuccess(env.siteID)
	} else {
		env.m.recordQueueAutomaticSuccess(env.siteID)
	}
}

// errorOutcomeLocked maps strategy ErrorPolicy verdicts for auth, backoff/quota (when
// allowBackoff is true), and storage errors into a declarative stepOutcome.
func (env *queueStepEnv) errorOutcomeLocked(
	strat queueJobStrategy,
	err error,
	isProbe bool,
	allowBackoff bool,
	conflicts []cacheConflictRecord,
) (stepOutcome, bool) {
	policy := strat.ErrorPolicy(env.entry.rec, err)
	switch policy.action {
	case queueErrorAuthPause:
		return stepOutcome{
			kind:          stepPause,
			pauseReason:   policy.pauseReason,
			stopReason:    policy.stopReason,
			siteWidePause: true,
			conflicts:     conflicts,
		}, true
	case queueErrorBackoff:
		if !allowBackoff {
			return stepOutcome{}, false
		}
		return stepOutcome{
			kind:      stepBackoff,
			errKind:   policy.errKind,
			err:       err,
			fromProbe: isProbe,
			conflicts: conflicts,
		}, true
	case queueErrorStoragePause:
		return stepOutcome{
			kind:        stepPause,
			pauseReason: policy.pauseReason,
			stopReason:  policy.stopReason,
			saveOp:      policy.saveOp,
			conflicts:   conflicts,
		}, true
	default:
		return stepOutcome{}, false
	}
}

// refreezeOnDegradedErrorFn returns an unlocked post-step callback that advances
// SkipAutoRecheckVersion when err represents a terminal remote degraded/unavailable outcome.
func (env *queueStepEnv) refreezeOnDegradedErrorFn(ctx context.Context, itemKey string, err error) func() {
	if env.m == nil || env.m.b == nil || itemKey == "" || !isRemoteDegradedOrUnavailableError(err) {
		return nil
	}
	b := env.m.b
	return func() {
		if ctx.Err() == nil {
			b.advanceVersionReleasedSkipAutoRecheck(itemKey)
		}
	}
}

// recordConflictLocked persists or updates c in the conflict store under m.mu
// and returns the saved record when a UI notification should be published after unlock.
func (env *queueStepEnv) recordConflictLocked(c cacheConflictRecord) *cacheConflictRecord {
	if env.m.b == nil || env.m.b.conflicts == nil {
		return nil
	}
	if saved, changed, cErr := env.m.b.conflicts.recordOrUpdate(c); cErr == nil && changed {
		return &saved
	}
	return nil
}

// collectProcessedKeysLocked merges persisted ProcessedKeys and in-memory seenKeys
// into a lookup set for backfill candidate filtering.
func collectProcessedKeysLocked(entry *cacheQueueEntry) map[string]bool {
	processed := make(map[string]bool, len(entry.rec.ProcessedKeys)+len(entry.rt.seenKeys))
	for _, k := range entry.rec.ProcessedKeys {
		if k != "" {
			processed[k] = true
		}
	}
	for k := range entry.rt.seenKeys {
		processed[k] = true
	}
	return processed
}

// queueJobStrategy defines polymorphic per-job-family scheduling policy, error handling,
// step execution, and Phase-B/completion hooks while preserving cache-queue.json v3 unchanged.
type queueJobStrategy interface {
	Kind() queueJobKind
	Priority() queueJobPriority
	VisibleWhenLoggedOut(rec cacheQueueRecord) bool
	ListLabel(rec cacheQueueRecord) string
	CompletedStatusText(rec cacheQueueRecord) string
	RequiresLogin(rec cacheQueueRecord) bool
	BypassBackoff(rec cacheQueueRecord) bool
	StartupPause(b *Backend, rec cacheQueueRecord) (pauseReason, stopReason string, shouldPause bool)
	ErrorPolicy(rec cacheQueueRecord, err error) queueErrorDecision
	OnResumeLocked(rec *cacheQueueRecord)
	Step(ctx context.Context, env *queueStepEnv) stepOutcome
	OnPhaseBFinished(b *Backend, rec cacheQueueRecord, res queuePhaseBResult)
	OnItemFinishedLocked(m *cacheQueueManager, entry *cacheQueueEntry, itemKey string, cached bool) (cacheQueueRecord, bool)
	OnCompleteLocked(entry *cacheQueueEntry)
}

func newQueueJobStrategy(rec cacheQueueRecord) queueJobStrategy {
	switch {
	case isWeiboBackfillRecord(rec):
		return &weiboBackfillJob{}
	case isSiteBackfillRecord(rec):
		return &siteBackfillJob{}
	case isQualityRecheckRecord(rec):
		return &qualityRecheckJob{}
	default:
		return &creatorListJob{}
	}
}

func strategyForRecord(rec cacheQueueRecord) queueJobStrategy {
	return newQueueJobStrategy(rec)
}

func (e *cacheQueueEntry) ensureStrategy() queueJobStrategy {
	if e == nil {
		return &creatorListJob{}
	}
	if e.strategy == nil {
		e.strategy = newQueueJobStrategy(e.rec)
	}
	return e.strategy
}

// --- creatorListJob ---

// creatorListState holds typed in-memory pagination and retry state for creator-list queues.
type creatorListState struct {
	pager                 queuePager
	pageItems             []queueCandidate
	pageIdx               int
	pageNextCursor        string
	pageNextHasMore       bool
	pageCompletionNote    string
	pageLoaded            bool
	pageFetchedFromAPI    bool
	pageHadEnqueued       bool
	pageHadNewKey         bool
	pagerNetworkRetries   int
	consecutiveEmptyPages int
}

type creatorListJob struct {
	bioSampled bool
	state      creatorListState
}

func newCreatorListJob(pager queuePager, loaded []queueCandidate, nextCursor string, nextHasMore bool, completionNote string) *creatorListJob {
	st := creatorListState{
		pager: pager,
	}
	if len(loaded) > 0 {
		st.pageItems = loaded
		st.pageIdx = 0
		st.pageNextCursor = nextCursor
		st.pageNextHasMore = nextHasMore
		st.pageCompletionNote = completionNote
		st.pageLoaded = true
	}
	return &creatorListJob{state: st}
}

func (j *creatorListJob) clearPageState() {
	j.state.pageLoaded = false
	j.state.pageItems = nil
	j.state.pageIdx = 0
	j.state.pageNextCursor = ""
	j.state.pageNextHasMore = false
	j.state.pageCompletionNote = ""
	j.state.pageFetchedFromAPI = false
	j.state.pageHadEnqueued = false
	j.state.pageHadNewKey = false
}

func (j *creatorListJob) Kind() queueJobKind                         { return queueJobKindCreatorList }
func (j *creatorListJob) Priority() queueJobPriority                 { return queuePriorityNormal }
func (j *creatorListJob) VisibleWhenLoggedOut(cacheQueueRecord) bool { return false }
func (j *creatorListJob) RequiresLogin(cacheQueueRecord) bool        { return true }
func (j *creatorListJob) BypassBackoff(cacheQueueRecord) bool        { return false }
func (j *creatorListJob) StartupPause(*Backend, cacheQueueRecord) (string, string, bool) {
	return "", "", false
}

func (j *creatorListJob) ListLabel(rec cacheQueueRecord) string {
	label := cacheQueueListLabel(rec.Site, rec.List)
	if rec.Origin == QueueOriginFullCache {
		return "定期全部缓存 · " + label
	}
	return label
}

func (j *creatorListJob) CompletedStatusText(cacheQueueRecord) string {
	return "已完成（已到列表末尾）"
}

func (j *creatorListJob) ErrorPolicy(_ cacheQueueRecord, err error) queueErrorDecision {
	kind := site.KindOf(err)
	if kind == site.ErrKindAuthRequired {
		return queueErrorDecision{
			action:      queueErrorAuthPause,
			errKind:     kind,
			pauseReason: "auth_required",
			stopReason:  "登录已失效，重新登录后自动继续",
		}
	}
	if isBackoffOrQuotaKind(kind) {
		return queueErrorDecision{
			action:  queueErrorBackoff,
			errKind: kind,
		}
	}
	if isTransientQueueNetworkError(err) {
		return queueErrorDecision{
			action:  queueErrorNetworkRetry,
			errKind: kind,
		}
	}
	return queueErrorDecision{
		action:  queueErrorItemSkip,
		errKind: kind,
	}
}

func (j *creatorListJob) OnResumeLocked(rec *cacheQueueRecord) {
	rec.BackfillConsecRiskStops = 0
	j.state.pagerNetworkRetries = 0
}

func (j *creatorListJob) OnPhaseBFinished(b *Backend, rec cacheQueueRecord, res queuePhaseBResult) {
	if b == nil || res.itemKey == "" {
		return
	}
	if rec.Origin == QueueOriginFullCache && (res.allSucceeded || res.terminalDegradedOrUnavailable || res.silentDismissedAny) {
		b.stampQualityRecheckedAtIfDue(res.itemKey, res.now)
	}
}

func (j *creatorListJob) OnItemFinishedLocked(m *cacheQueueManager, entry *cacheQueueEntry, _ string, cached bool) (cacheQueueRecord, bool) {
	if cached {
		j.state.pagerNetworkRetries = 0
	}
	if j.state.pageLoaded && j.state.pageIdx >= len(j.state.pageItems) {
		prevCursor := entry.rec.Cursor
		cleanNext, canAdvance := canAdvanceQueuePageCursor(
			site.ID(entry.rec.Site), entry.rec.List, prevCursor,
			j.state.pageNextCursor, j.state.pageNextHasMore, j.state.pageFetchedFromAPI,
		)
		if !canAdvance {
			if j.state.pageNextHasMore && m.b != nil {
				m.b.logInfo(fmt.Sprintf("cache_queue.cursor_guard_stop site=%s id=%s reason=%s",
					entry.rec.Site, entry.rec.ID, queueCursorGuardReason(site.ID(entry.rec.Site), prevCursor, j.state.pageNextCursor, cleanNext)))
			}
			entry.rec.Cursor = cleanNext
			entry.rec.HasMore = false
			entry.rec.ProcessedKeys = nil
			if j.state.pageCompletionNote != "" {
				entry.rec.Note = sanitizeQueueText(j.state.pageCompletionNote)
			}
			j.clearPageState()
			entry.rec.Status = CacheQueueCompleted
			entry.rec.PauseReason = ""
			entry.rec.StopReason = ""
			entry.rec.NextRunAt = ""
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("complete_item")
			return entry.rec, true
		}
	}
	return cacheQueueRecord{}, false
}

func (j *creatorListJob) OnCompleteLocked(entry *cacheQueueEntry) {
	entry.rec.HasMore = false
	entry.rec.ProcessedKeys = nil
	j.state.consecutiveEmptyPages = 0
	j.clearPageState()
}

func (j *creatorListJob) Step(ctx context.Context, env *queueStepEnv) stepOutcome {
	m := env.m
	siteID := env.siteID
	entry := env.entry

	if entry.rt.seenKeys == nil {
		entry.rt.seenKeys = make(map[string]bool)
	}

	if j.state.pager == nil && m.b != nil {
		pager, err := m.b.buildQueuePager(siteID, entry.rec.List, entry.rec.User, entry.rec.UserName)
		if err != nil {
			return stepOutcome{
				kind:       stepStop,
				stopReason: err.Error(),
				saveOp:     "build_pager_err",
			}
		}
		j.state.pager = pager
	}

	if out, stop := j.sampleBio(ctx, env); stop {
		return out
	}

	// Exhausted current buffered page? Advance persistent cursor (with empty/stalled guard).
	if j.state.pageLoaded && j.state.pageIdx >= len(j.state.pageItems) {
		prevCursor := entry.rec.Cursor
		cleanNext, canAdvance := canAdvanceQueuePageCursor(
			siteID, entry.rec.List, prevCursor,
			j.state.pageNextCursor, j.state.pageNextHasMore, j.state.pageFetchedFromAPI,
		)
		if j.state.pageNextHasMore && !canAdvance && m.b != nil {
			m.b.logInfo(fmt.Sprintf("cache_queue.cursor_guard_stop site=%s id=%s reason=%s",
				siteID, entry.rec.ID, queueCursorGuardReason(siteID, prevCursor, j.state.pageNextCursor, cleanNext)))
		}
		entry.rec.Cursor = cleanNext
		entry.rec.HasMore = canAdvance
		entry.rec.ProcessedKeys = nil
		completionNote := j.state.pageCompletionNote
		j.clearPageState()
		entry.rec.UpdatedAt = m.nowRFC3339()
		if !entry.rec.HasMore {
			return stepOutcome{
				kind:   stepComplete,
				note:   completionNote,
				saveOp: "complete_page",
			}
		}
		m.saveLoggedLocked("advance_cursor")
	}

	// Fetch next page if no buffered page is loaded.
	if !j.state.pageLoaded {
		if out, done := j.fetchNextPageLocked(ctx, env); done {
			return out
		}
	}

	return j.scanAndEnqueuePageLocked(ctx, env)
}

func (j *creatorListJob) fetchNextPageLocked(ctx context.Context, env *queueStepEnv) (stepOutcome, bool) {
	m := env.m
	siteID := env.siteID
	entry := env.entry

	if !entry.rec.HasMore {
		return stepOutcome{kind: stepComplete, saveOp: "complete_no_more"}, true
	}
	isProbe, blockedOut, blocked := env.acquireProbeOrBackoffLocked()
	if blocked {
		return blockedOut, true
	}

	cursor := entry.rec.Cursor
	pager := j.state.pager
	var (
		items      []queueCandidate
		nextCursor string
		nextMore   bool
		stepMeta   *queueStepMeta
		err        error
	)
	aborted := env.runUnlockedCancellable(ctx, isProbe, nil, func(stepCtx context.Context) {
		stepCtx, stepMeta = withQueueStepMeta(stepCtx)
		items, nextCursor, nextMore, err = pager(stepCtx, cursor)
		if err == nil && m.b != nil {
			if isProbe {
				m.b.onManualSiteRequestSuccess(siteID)
			} else {
				m.recordQueueAutomaticSuccess(siteID)
			}
		}
	})
	if aborted {
		return stepOutcome{kind: stepAborted}, true
	}

	if err != nil {
		policy := j.ErrorPolicy(entry.rec, err)
		switch policy.action {
		case queueErrorAuthPause:
			return stepOutcome{
				kind:          stepPause,
				pauseReason:   policy.pauseReason,
				stopReason:    policy.stopReason,
				siteWidePause: true,
			}, true
		case queueErrorBackoff:
			return stepOutcome{
				kind:      stepBackoff,
				errKind:   policy.errKind,
				err:       err,
				fromProbe: isProbe,
			}, true
		case queueErrorNetworkRetry:
			if j.state.pagerNetworkRetries < len(cacheQueuePagerNetworkRetryDelays) {
				delay := cacheQueuePagerNetworkRetryDelays[j.state.pagerNetworkRetries]
				j.state.pagerNetworkRetries++
				nextAt := m.clock.Now().UTC().Add(delay)
				if m.b != nil {
					m.b.logInfo(fmt.Sprintf("cache_queue.network_retry site=%s id=%s attempt=%d/%d next=%s err=%s",
						siteID, entry.rec.ID, j.state.pagerNetworkRetries, len(cacheQueuePagerNetworkRetryDelays),
						nextAt.Format(time.RFC3339), sanitizeQueueText(err.Error())))
				}
				return stepOutcome{
					kind:       stepWait,
					waitDelay:  delay,
					waitReason: fmt.Sprintf("网络异常，等待重试（第 %d/%d 次）", j.state.pagerNetworkRetries, len(cacheQueuePagerNetworkRetryDelays)),
					saveOp:     "pager_network_retry",
				}, true
			}
		}
		j.state.pagerNetworkRetries = 0
		if xSearchBackfillPagerErrorPausable(siteID, entry.rec.List, err) {
			return stepOutcome{
				kind:        stepPause,
				pauseReason: xSearchBackfillPauseReason,
				stopReason:  "搜索补全已暂停：" + err.Error() + "（进度已保存，可点继续重试）",
				saveOp:      "pager_err_pause",
			}, true
		}
		return stepOutcome{
			kind:       stepStop,
			stopReason: "读取列表失败：" + err.Error(),
			saveOp:     "pager_err",
		}, true
	}

	j.state.pagerNetworkRetries = 0
	if len(items) == 0 {
		j.state.consecutiveEmptyPages++
		cleanNext, canAdvanceEmpty := canAdvanceQueuePageCursor(siteID, entry.rec.List, entry.rec.Cursor, nextCursor, nextMore, true)
		if canAdvanceEmpty && j.state.consecutiveEmptyPages <= maxConsecutiveEmptyPagesFor(entry.rec.List) {
			entry.rec.Cursor = cleanNext
			entry.rec.HasMore = true
			entry.rec.ProcessedKeys = nil
			return stepOutcome{
				kind:                stepWait,
				useSkippedPageDelay: true,
				waitReason:          "本页无新增条目，等待读取下一页",
			}, true
		}
		note := ""
		if stepMeta != nil {
			note = stepMeta.completionNote
		}
		if nextMore && !canAdvanceEmpty && m.b != nil {
			m.b.logInfo(fmt.Sprintf("cache_queue.cursor_guard_stop site=%s id=%s reason=%s",
				siteID, entry.rec.ID, queueCursorGuardReason(siteID, entry.rec.Cursor, nextCursor, cleanNext)))
		}
		if canAdvanceEmpty && j.state.consecutiveEmptyPages > maxConsecutiveEmptyPagesFor(entry.rec.List) {
			if m.b != nil {
				m.b.logInfo(fmt.Sprintf("cache_queue.empty_page_cap site=%s id=%s pages=%d",
					siteID, entry.rec.ID, j.state.consecutiveEmptyPages))
			}
			if note == "" {
				note = "连续多页无可缓存条目，已自动停止翻页"
			}
		}
		j.state.consecutiveEmptyPages = 0
		entry.rec.Cursor = cleanNext
		return stepOutcome{
			kind:   stepComplete,
			note:   note,
			saveOp: "complete_empty_page",
		}, true
	}

	j.state.pageItems = items
	j.state.pageIdx = 0
	j.state.pageNextCursor = nextCursor
	j.state.pageNextHasMore = nextMore
	if stepMeta != nil {
		j.state.pageCompletionNote = sanitizeQueueText(stepMeta.completionNote)
	} else {
		j.state.pageCompletionNote = ""
	}
	j.state.pageLoaded = true
	j.state.pageFetchedFromAPI = true
	j.state.pageHadEnqueued = false
	j.state.pageHadNewKey = false
	return stepOutcome{}, false
}

func (j *creatorListJob) scanAndEnqueuePageLocked(ctx context.Context, env *queueStepEnv) stepOutcome {
	m := env.m
	siteID := env.siteID
	entry := env.entry

	var keysToCheck []string
	for i := j.state.pageIdx; i < len(j.state.pageItems); i++ {
		if k := j.state.pageItems[i].key; k != "" {
			keysToCheck = append(keysToCheck, k)
		}
	}
	var states map[string]library.DotState
	var excludedKeys map[string]bool
	if m.b != nil && len(keysToCheck) > 0 {
		states = m.b.States(keysToCheck)
		if m.b.subs != nil {
			excludedKeys, _ = m.b.subs.ListCacheExcludedKeys(keysToCheck)
		}
	}

	skippedAny := false
	var conflictNotifications []cacheConflictRecord
	var postInspectActions []func()

	markSkipped := func(key string) {
		entry.rt.seenKeys[key] = true
		j.state.pageIdx++
		entry.rec.SkippedCount++
		if !slices.Contains(entry.rec.ProcessedKeys, key) {
			entry.rec.ProcessedKeys = append(entry.rec.ProcessedKeys, key)
		}
		skippedAny = true
	}

	for j.state.pageIdx < len(j.state.pageItems) {
		cand := j.state.pageItems[j.state.pageIdx]
		if cand.key == "" {
			j.state.pageIdx++
			entry.rec.SkippedCount++
			skippedAny = true
			continue
		}
		if entry.rt.seenKeys[cand.key] || slices.Contains(entry.rec.ProcessedKeys, cand.key) {
			entry.rt.seenKeys[cand.key] = true
			j.state.pageIdx++
			continue
		}
		j.state.pageHadNewKey = true
		j.state.consecutiveEmptyPages = 0

		st := states[cand.key]
		if st.Dot == "ring" || (st.Dot == "yellow" && strings.HasPrefix(st.Label, "已暂停")) {
			markSkipped(cand.key)
			continue
		}

		runEnqueue := cand.enqueue
		handledCached := false
		if cand.inspectCached != nil && m.b != nil && m.b.profile != ProfileRemote && m.b.lib != nil {
			if localMeta, exists := lookupQueueExistingItem(m.b, cand.key); exists {
				if localMeta.IsArchivedSnapshot() || library.IsAutoRecheckSkipped(localMeta) ||
					entry.rec.Origin == QueueOriginFullCache && library.NeedsCompletion(localMeta) && backfillCoolingDown(localMeta, m.clock.Now()) {
					markSkipped(cand.key)
					continue
				}
				if localMeta.Status != "failed" && localMeta.Status != "missing_files" && localMeta.Status != "corrupt" {
					dec := cand.inspectCached(localMeta, entry.rec.Origin)
					if dec.postInspect != nil {
						postInspectActions = append(postInspectActions, dec.postInspect)
					}
					switch dec.action {
					case inspectSkipNoOp:
						markSkipped(cand.key)
						continue
					case inspectConflict:
						if saved := env.recordConflictLocked(dec.conflict); saved != nil {
							conflictNotifications = append(conflictNotifications, *saved)
						}
						markSkipped(cand.key)
						continue
					case inspectEnqueue, inspectProbePaced:
						handledCached = true
						if dec.enqueue != nil {
							runEnqueue = dec.enqueue
						}
					}
				}
			}
		}

		if !handledCached && (cand.uncacheable || excludedKeys[cand.key] || !m.b.queueShouldCache(cand.key, st)) {
			markSkipped(cand.key)
			continue
		}

		// Found an actionable candidate! Check backoff/quota before calling runEnqueue.
		isProbe, blockedOut, blocked := env.acquireProbeOrBackoffLocked()
		if blocked {
			if skippedAny {
				entry.rec.UpdatedAt = m.nowRFC3339()
			}
			blockedOut.postActions = postInspectActions
			blockedOut.conflicts = conflictNotifications
			return blockedOut
		}

		j.state.pageHadEnqueued = true
		if skippedAny {
			entry.rec.UpdatedAt = m.nowRFC3339()
			m.saveLoggedLocked("skip_candidates")
			skippedAny = false
		}
		prePostActions := postInspectActions
		preConflicts := conflictNotifications
		postInspectActions = nil
		conflictNotifications = nil

		var (
			enq queueEnqueued
			err error
		)
		aborted := env.runUnlockedCancellable(ctx, isProbe, func() {
			m.flushStepSideEffects(prePostActions, preConflicts, nil)
		}, func(stepCtx context.Context) {
			enq, err = runEnqueue(stepCtx)
			if err == nil && m.b != nil {
				if isProbe && !enq.probeRejected && (!enq.reusedListPlan || len(enq.taskIDs) == 0) {
					m.b.onManualSiteRequestSuccess(siteID)
				} else if !isProbe && !enq.reusedListPlan {
					m.recordQueueAutomaticSuccess(siteID)
				}
			}
		})
		if aborted {
			return stepOutcome{kind: stepAborted}
		}

		if err != nil {
			if out, handled := env.errorOutcomeLocked(j, err, isProbe, true, nil); handled {
				return out
			}
			// Ordinary per-item failure: count as skipped and keep normal random pacing.
			entry.rt.seenKeys[cand.key] = true
			j.state.pageIdx++
			return stepOutcome{
				kind:        stepItemDone,
				itemKey:     cand.key,
				title:       "",
				cached:      false,
				zeroAPI:     false,
				afterUnlock: env.refreezeOnDegradedErrorFn(ctx, cand.key, err),
			}
		}

		// Enqueue / probe succeeded!
		entry.rt.seenKeys[cand.key] = true
		j.state.pageIdx++
		itemKey := firstNonEmpty(enq.itemKey, cand.key)
		if enq.probedNoTask {
			return stepOutcome{
				kind:    stepItemDone,
				itemKey: itemKey,
				title:   "",
				cached:  false,
				zeroAPI: enq.reusedListPlan,
			}
		}
		itemTitle := firstNonEmpty(enq.title, cand.title)
		if len(enq.taskIDs) == 0 {
			return stepOutcome{
				kind:    stepItemDone,
				itemKey: itemKey,
				title:   itemTitle,
				cached:  true,
				zeroAPI: enq.reusedListPlan,
			}
		}
		return stepOutcome{
			kind:            stepEnqueued,
			enqueued:        enq,
			itemKey:         itemKey,
			title:           itemTitle,
			zeroAPI:         enq.reusedListPlan,
			keepManualProbe: isProbe && enq.reusedListPlan,
			saveOp:          "enqueued_item",
		}
	}

	if j.state.pageLoaded && j.state.pageIdx >= len(j.state.pageItems) && j.state.pageNextHasMore && j.state.pageFetchedFromAPI && !j.state.pageHadEnqueued {
		prevCursor := entry.rec.Cursor
		rawNext := j.state.pageNextCursor
		cleanNext, canAdvance := canAdvanceQueuePageCursor(
			siteID, entry.rec.List, prevCursor,
			rawNext, j.state.pageNextHasMore, j.state.pageFetchedFromAPI,
		)
		completionNote := j.state.pageCompletionNote
		pageHadNewKey := j.state.pageHadNewKey
		entry.rec.Cursor = cleanNext
		entry.rec.HasMore = canAdvance
		entry.rec.ProcessedKeys = nil
		j.clearPageState()
		if !canAdvance {
			j.state.consecutiveEmptyPages = 0
			if m.b != nil {
				m.b.logInfo(fmt.Sprintf("cache_queue.cursor_guard_stop site=%s id=%s reason=%s",
					siteID, entry.rec.ID, queueCursorGuardReason(siteID, prevCursor, rawNext, cleanNext)))
			}
			return stepOutcome{
				kind:        stepComplete,
				note:        completionNote,
				saveOp:      "complete_skipped_page_guard",
				postActions: postInspectActions,
				conflicts:   conflictNotifications,
			}
		}
		if !pageHadNewKey {
			j.state.consecutiveEmptyPages++
			if j.state.consecutiveEmptyPages > maxConsecutiveEmptyQueuePages {
				if m.b != nil {
					m.b.logInfo(fmt.Sprintf("cache_queue.empty_page_cap site=%s id=%s pages=%d",
						siteID, entry.rec.ID, j.state.consecutiveEmptyPages))
				}
				j.state.consecutiveEmptyPages = 0
				entry.rec.HasMore = false
				if completionNote == "" {
					completionNote = "连续多页无可缓存条目，已自动停止翻页"
				}
				return stepOutcome{
					kind:        stepComplete,
					note:        completionNote,
					saveOp:      "complete_all_seen_page_cap",
					postActions: postInspectActions,
					conflicts:   conflictNotifications,
				}
			}
		}
		return stepOutcome{
			kind:                stepWait,
			useSkippedPageDelay: true,
			waitReason:          "本页条目均已处理，等待读取下一页",
			postActions:         postInspectActions,
			conflicts:           conflictNotifications,
		}
	}

	if skippedAny {
		return stepOutcome{
			kind:        stepContinue,
			saveOp:      "skip_page",
			notify:      true,
			postActions: postInspectActions,
			conflicts:   conflictNotifications,
		}
	}
	return stepOutcome{
		kind:        stepContinue,
		postActions: postInspectActions,
		conflicts:   conflictNotifications,
	}
}

// --- Shared backfill policy helpers (strategies implemented in backfill.go) ---

func backfillErrorPolicy(rec cacheQueueRecord, err error) queueErrorDecision {
	kind := site.KindOf(err)
	siteID := site.ID(strings.ToLower(strings.TrimSpace(rec.Site)))
	if kind == site.ErrKindAuthRequired {
		stopReason := "登录已失效，重新登录后自动继续"
		if siteID == site.Weibo {
			stopReason = "微博登录已失效，重新登录后自动继续"
		}
		return queueErrorDecision{
			action:      queueErrorAuthPause,
			errKind:     kind,
			pauseReason: "auth_required",
			stopReason:  stopReason,
		}
	}
	if isBackoffOrQuotaKind(kind) {
		return queueErrorDecision{
			action:              queueErrorBackoff,
			errKind:             kind,
			isolateRiskFromSite: kind == site.ErrKindRiskControl && siteID != site.X,
			consecRiskPauseAt:   siteBackfillConsecRiskPauseThreshold,
		}
	}
	if isBackfillStorageError(err) {
		return queueErrorDecision{
			action:      queueErrorStoragePause,
			errKind:     kind,
			pauseReason: "storage",
			stopReason:  "存储空间不足或写入失败，已暂停补全",
			saveOp:      "backfill_storage_pause",
		}
	}
	return queueErrorDecision{
		action:  queueErrorItemSkip,
		errKind: kind,
	}
}
