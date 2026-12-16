package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/storage"
	"trace.invalid/trace/internal/subscription"
)

const (
	conflictPrefetchTTL    = 15 * time.Minute
	conflictPrefetchMax    = 64
	conflictStagePaceDelay = 1 * time.Second
)

type conflictPrefetchedPayload struct {
	Site     site.ID
	WorkPlan *download.WorkDownloadPlan
	Video    *site.VideoDetail
	Dynamic  *site.DynamicItem
	StoredAt time.Time
}

type conflictPrefetchCache struct {
	mu    sync.Mutex
	clock CacheQueueClock
	items map[string]conflictPrefetchedPayload
}

func newConflictPrefetchCache(clock CacheQueueClock) *conflictPrefetchCache {
	if clock == nil {
		clock = realCacheQueueClock{}
	}
	return &conflictPrefetchCache{
		clock: clock,
		items: make(map[string]conflictPrefetchedPayload),
	}
}

func conflictPrefetchKey(itemKey, fp string) string {
	return strings.TrimSpace(itemKey) + "|" + strings.TrimSpace(fp)
}

func (c *conflictPrefetchCache) Put(itemKey, fp string, p conflictPrefetchedPayload) {
	if c == nil || strings.TrimSpace(itemKey) == "" {
		return
	}
	if p.WorkPlan == nil && p.Video == nil && p.Dynamic == nil {
		return
	}
	now := c.clock.Now().UTC()
	p.StoredAt = now
	key := conflictPrefetchKey(itemKey, fp)

	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.items {
		if now.Sub(v.StoredAt) > conflictPrefetchTTL {
			delete(c.items, k)
		}
	}
	if len(c.items) >= conflictPrefetchMax {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range c.items {
			if oldestKey == "" || v.StoredAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.StoredAt
			}
		}
		if oldestKey != "" {
			delete(c.items, oldestKey)
		}
	}
	c.items[key] = p
}

func (c *conflictPrefetchCache) Take(itemKey, fp string) (conflictPrefetchedPayload, bool) {
	if c == nil || strings.TrimSpace(itemKey) == "" {
		return conflictPrefetchedPayload{}, false
	}
	now := c.clock.Now().UTC()
	key := conflictPrefetchKey(itemKey, fp)

	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok := c.items[key]
	if !ok && fp != "" {
		// Fallback to empty-fp entry if caller stashed before fingerprint normalization.
		key = conflictPrefetchKey(itemKey, "")
		p, ok = c.items[key]
	}
	if !ok {
		return conflictPrefetchedPayload{}, false
	}
	delete(c.items, key)
	if now.Sub(p.StoredAt) > conflictPrefetchTTL {
		return conflictPrefetchedPayload{}, false
	}
	return p, true
}

func (c *conflictPrefetchCache) DeleteItemKey(itemKey string) {
	if c == nil || strings.TrimSpace(itemKey) == "" {
		return
	}
	prefix := strings.TrimSpace(itemKey) + "|"
	c.mu.Lock()
	defer c.mu.Unlock()
	for k := range c.items {
		if strings.HasPrefix(k, prefix) {
			delete(c.items, k)
		}
	}
}

func (c *conflictPrefetchCache) ClearSite(siteID site.ID) {
	if c == nil || siteID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.items {
		if v.Site == siteID {
			delete(c.items, k)
		}
	}
}

func (c *conflictPrefetchCache) ClearAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.items)
}

type conflictStageInFlight struct {
	conflictID string
	itemKey    string
	site       site.ID
	cancel     context.CancelFunc
	done       chan struct{}
}

// conflictStageScheduler coordinates background detection-time pre-caching of
// V2 conflict snapshots with strict per-site concurrency=1, respecting login,
// per-site backoff, quota/rate-limit stops, and cache migration barriers (DEC-108).
type conflictStageScheduler struct {
	b     *Backend
	clock CacheQueueClock

	wakeCh map[site.ID]chan struct{}

	mu        sync.Mutex
	started   bool
	stopped   bool
	ctx       context.Context
	cancel    context.CancelFunc
	inFlight  map[string]*conflictStageInFlight
	sitePause map[site.ID]bool
	wg        sync.WaitGroup
}

var conflictStageSites = []site.ID{site.Bilibili, site.Douyin, site.Weibo, site.X}

func newConflictStageScheduler(b *Backend, clock CacheQueueClock) *conflictStageScheduler {
	if clock == nil {
		clock = realCacheQueueClock{}
	}
	wakes := make(map[site.ID]chan struct{}, len(conflictStageSites))
	for _, s := range conflictStageSites {
		wakes[s] = make(chan struct{}, 1)
	}
	return &conflictStageScheduler{
		b:         b,
		clock:     clock,
		wakeCh:    wakes,
		inFlight:  make(map[string]*conflictStageInFlight),
		sitePause: make(map[site.ID]bool),
	}
}

func (s *conflictStageScheduler) StartWithGate(parent context.Context, ready <-chan struct{}) {
	if s == nil {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	s.mu.Lock()
	if s.started || s.stopped {
		s.mu.Unlock()
		return
	}
	s.started = true
	s.ctx, s.cancel = context.WithCancel(parent)
	runCtx := s.ctx
	for _, siteID := range conflictStageSites {
		sid := siteID
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.runSiteWorker(runCtx, sid, ready)
		}()
	}
	s.mu.Unlock()
	s.NotifyAll()
}

func (s *conflictStageScheduler) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	cancel := s.cancel
	cancels := make([]context.CancelFunc, 0, len(s.inFlight))
	for _, f := range s.inFlight {
		if f.cancel != nil {
			cancels = append(cancels, f.cancel)
		}
	}
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	for _, fn := range cancels {
		fn()
	}
	s.wg.Wait()
}

func (s *conflictStageScheduler) NotifySite(siteID site.ID) {
	if s == nil || siteID == "" {
		return
	}
	s.mu.Lock()
	s.sitePause[siteID] = false
	ch := s.wakeCh[siteID]
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *conflictStageScheduler) NotifyAll() {
	if s == nil {
		return
	}
	for _, sid := range conflictStageSites {
		s.NotifySite(sid)
	}
}

// WakeUnpausedSites nudges each site worker without clearing sitePause, so
// background startup reconciliation never overrides an active quota/auth/risk
// stop triggered before reconciliation finished.
func (s *conflictStageScheduler) WakeUnpausedSites() {
	if s == nil {
		return
	}
	for _, sid := range conflictStageSites {
		s.mu.Lock()
		paused := s.sitePause[sid]
		ch := s.wakeCh[sid]
		s.mu.Unlock()
		if paused || ch == nil {
			continue
		}
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *conflictStageScheduler) PauseSite(siteID site.ID) {
	if s == nil || siteID == "" {
		return
	}
	s.mu.Lock()
	s.sitePause[siteID] = true
	var cancels []context.CancelFunc
	for _, f := range s.inFlight {
		if f.site == siteID && f.cancel != nil {
			cancels = append(cancels, f.cancel)
		}
	}
	s.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (s *conflictStageScheduler) CancelConflictAndWait(conflictID string) {
	if s == nil || strings.TrimSpace(conflictID) == "" {
		return
	}
	s.mu.Lock()
	f := s.inFlight[conflictID]
	s.mu.Unlock()
	if f == nil {
		return
	}
	if f.cancel != nil {
		f.cancel()
	}
	<-f.done
}

func (s *conflictStageScheduler) CancelItemKeysAndWait(itemKeys []string) {
	if s == nil || len(itemKeys) == 0 {
		return
	}
	keySet := make(map[string]bool, len(itemKeys))
	for _, k := range itemKeys {
		if ck := strings.TrimSpace(k); ck != "" {
			keySet[ck] = true
		}
	}
	if len(keySet) == 0 {
		return
	}
	s.mu.Lock()
	var targets []*conflictStageInFlight
	for _, f := range s.inFlight {
		if keySet[f.itemKey] {
			targets = append(targets, f)
		}
	}
	s.mu.Unlock()
	for _, f := range targets {
		if f.cancel != nil {
			f.cancel()
		}
		<-f.done
	}
}

func (s *conflictStageScheduler) AwaitConflict(ctx context.Context, conflictID string) error {
	if s == nil || strings.TrimSpace(conflictID) == "" {
		return nil
	}
	s.mu.Lock()
	f := s.inFlight[conflictID]
	s.mu.Unlock()
	if f == nil {
		return nil
	}
	if ctx == nil {
		<-f.done
		return nil
	}
	select {
	case <-f.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *conflictStageScheduler) HasActiveWork() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.inFlight) > 0
}

func (s *conflictStageScheduler) IsConflictActive(conflictID string) bool {
	if s == nil || strings.TrimSpace(conflictID) == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.inFlight[conflictID]
	return ok
}

func (s *conflictStageScheduler) IsItemKeyActive(itemKey string) bool {
	if s == nil {
		return false
	}
	cleanKey := strings.TrimSpace(itemKey)
	if cleanKey == "" {
		return false
	}
	wantLock := download.ItemLockKeyForItemKey(cleanKey)
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, f := range s.inFlight {
		if f.itemKey == cleanKey || (wantLock != "" && download.ItemLockKeyForItemKey(f.itemKey) == wantLock) {
			return true
		}
	}
	return false
}

func (s *conflictStageScheduler) runSiteWorker(ctx context.Context, siteID site.ID, ready <-chan struct{}) {
	if ready != nil {
		select {
		case <-ready:
		case <-ctx.Done():
			return
		}
	}

	wake := s.wakeCh[siteID]
	for {
		if ctx.Err() != nil {
			return
		}
		didWork, waitDur := s.stepSite(ctx, siteID)
		if ctx.Err() != nil {
			return
		}
		if didWork {
			if conflictStagePaceDelay > 0 {
				t := s.clock.NewTimer(conflictStagePaceDelay)
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-t.C():
				}
			}
			continue
		}
		if waitDur > 0 {
			t := s.clock.NewTimer(waitDur)
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-wake:
				t.Stop()
			case <-t.C():
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		}
	}
}

func (s *conflictStageScheduler) stepSite(ctx context.Context, siteID site.ID) (bool, time.Duration) {
	b := s.b
	if b == nil || b.conflicts == nil || b.dl == nil || b.lib == nil {
		return false, 0
	}
	if b.cacheMigrationBlockErr() != nil {
		return false, 5 * time.Second
	}
	s.mu.Lock()
	paused := s.sitePause[siteID]
	s.mu.Unlock()
	if paused {
		return false, 0
	}
	if b.requireSiteLogin(siteID) != nil {
		return false, 0
	}
	if b.subs != nil {
		if inBackoff, until := b.subs.IsSiteInBackoff(string(siteID)); inBackoff {
			now := s.clock.Now().UTC()
			if until.After(now) {
				wait := until.Sub(now)
				if wait > 30*time.Second {
					wait = 30 * time.Second
				}
				return false, wait
			}
		}
	}

	rec, ok := b.conflicts.nextPendingStageForSite(siteID)
	if !ok {
		return false, 0
	}

	err := b.executeConflictStage(ctx, rec, false)
	if err != nil && isConflictStageDeferError(err) {
		// Stop immediately with zero automatic retry on risk_control/rate_limited/quota/auth_required.
		s.mu.Lock()
		s.sitePause[siteID] = true
		s.mu.Unlock()
		return false, 0
	}
	return true, 0
}

func isConflictStageDeferError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if subscription.IsLocalRateLimitError(err) {
		return true
	}
	k := site.KindOf(err)
	switch k {
	case site.ErrKindAuthRequired, site.ErrKindRiskControl, site.ErrKindRateLimited, site.ErrKindQuota, site.ErrKindBackoff:
		return true
	}
	if bilibili.IsKind(err, bilibili.ErrKindAuthRequired) ||
		bilibili.IsKind(err, bilibili.ErrKindRiskControl) ||
		bilibili.IsKind(err, bilibili.ErrKindRateLimited) ||
		bilibili.IsKind(err, bilibili.ErrKindQuota) ||
		bilibili.IsKind(err, bilibili.ErrKindBackoff) {
		return true
	}
	return false
}

func isConflictStageDegradedError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrRemoteDegradedRefused) || errors.Is(err, download.ErrRemoteDegradedRefused) {
		return true
	}
	return site.IsKind(err, site.ErrKindUnavailable) ||
		site.IsKind(err, site.ErrKindForbidden) ||
		site.IsKind(err, site.ErrKindBlocked) ||
		bilibili.IsKind(err, bilibili.ErrKindUnavailable) ||
		bilibili.IsKind(err, bilibili.ErrKindForbidden)
}

func (b *Backend) stashConflictPrefetch(itemKey, fp string, payload conflictPrefetchedPayload) {
	if b == nil || b.conflictPrefetch == nil {
		return
	}
	b.conflictPrefetch.Put(itemKey, fp, payload)
}

func (b *Backend) notifyConflictPreCache(siteName string) {
	if b == nil || b.conflictStager == nil {
		return
	}
	if sid, err := normalizeExplicitSiteID(siteName); err == nil {
		b.conflictStager.NotifySite(sid)
	}
}

func (b *Backend) pauseConflictPreCacheForSite(siteID site.ID) {
	if b == nil {
		return
	}
	if b.conflictPrefetch != nil {
		b.conflictPrefetch.ClearSite(siteID)
	}
	if b.conflictStager != nil {
		b.conflictStager.PauseSite(siteID)
	}
}

func (b *Backend) removeConflictStageDirForItem(itemKey, stageDirName string) {
	if b == nil || b.lib == nil || strings.TrimSpace(itemKey) == "" || strings.TrimSpace(stageDirName) == "" {
		return
	}
	validName, err := library.ValidateConflictStageDirName(stageDirName)
	if err != nil {
		return
	}
	meta, ok, err := b.lib.GetItemMetaOnly(itemKey)
	if err != nil || !ok || strings.TrimSpace(meta.ItemDir) == "" {
		return
	}
	stageDir := filepath.Join(meta.ItemDir, validName)
	if rErr := library.RemoveConflictStageDirSafe(meta.ItemDir, stageDir); rErr != nil {
		b.logError("conflicts.remove_stage_dir", rErr)
	}
}

func (b *Backend) removeAllConflictStageDirsInItemDir(itemDir string) {
	itemDir = strings.TrimSpace(itemDir)
	if itemDir == "" {
		return
	}
	entries, err := os.ReadDir(itemDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && library.IsConflictStageDirName(e.Name()) {
			_ = library.RemoveConflictStageDirSafe(itemDir, filepath.Join(itemDir, e.Name()))
		}
	}
}

func (b *Backend) executeConflictStage(ctx context.Context, rec cacheConflictRecord, manual bool) error {
	if b == nil || b.conflicts == nil || b.dl == nil || b.lib == nil {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "内容冲突预缓存服务未就绪"}
	}
	if err := b.cacheMigrationBlockErr(); err != nil {
		return err
	}
	siteID, err := normalizeExplicitSiteID(rec.Site)
	if err != nil {
		return err
	}
	if authErr := b.requireSiteLogin(siteID); authErr != nil {
		return authErr
	}

	if ctx == nil {
		ctx = context.Background()
	}
	runCtx, runCancel := context.WithCancel(ctx)
	var flight *conflictStageInFlight
	if b.conflictStager != nil {
		b.conflictStager.mu.Lock()
		if existing, ok := b.conflictStager.inFlight[rec.ID]; ok {
			b.conflictStager.mu.Unlock()
			runCancel()
			select {
			case <-existing.done:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		flight = &conflictStageInFlight{
			conflictID: rec.ID,
			itemKey:    rec.ItemKey,
			site:       siteID,
			cancel:     runCancel,
			done:       make(chan struct{}),
		}
		b.conflictStager.inFlight[rec.ID] = flight
		b.conflictStager.mu.Unlock()
		defer func() {
			runCancel()
			b.conflictStager.mu.Lock()
			if b.conflictStager.inFlight[rec.ID] == flight {
				delete(b.conflictStager.inFlight, rec.ID)
			}
			b.conflictStager.mu.Unlock()
			close(flight.done)
		}()
	} else {
		defer runCancel()
	}

	// Capture prior verified V2 stage dir (if V3 is superseding V2) before downloading.
	prevFallbackState := ""
	prevFallbackDegraded := false
	if rec.StageDirName != "" && rec.StagedFingerprint != "" && rec.StagedFingerprint != rec.RemoteFingerprint {
		if meta, ok, mErr := b.lib.GetItemMetaOnly(rec.ItemKey); mErr == nil && ok && meta.ItemDir != "" {
			if m, _, _, vErr := download.VerifyConflictStage(meta.ItemDir, rec.StageDirName, rec.StagedFingerprint); vErr == nil {
				prevFallbackState = m.Status
				prevFallbackDegraded = m.Degraded
			}
		}
	}

	updatedRec, marked, mErr := b.conflicts.markStageDownloading(rec.ID)
	if mErr != nil {
		return mErr
	}
	if !marked {
		return nil
	}
	rec = updatedRec
	if b.events != nil {
		b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
	}

	stageCtx := runCtx
	source := "auto"
	if manual {
		stageCtx = site.WithManualProbe(stageCtx)
		source = "manual"
	} else {
		stageCtx = site.WithAutomaticRequests(stageCtx, "conflict_precache")
	}

	var prefetched conflictPrefetchedPayload
	var hasPrefetched bool
	if b.conflictPrefetch != nil {
		prefetched, hasPrefetched = b.conflictPrefetch.Take(rec.ItemKey, rec.RemoteFingerprint)
	}
	if !hasPrefetched {
		var prepErr error
		prefetched, prepErr = b.prepareConflictStagePayload(stageCtx, rec, siteID)
		if prepErr != nil {
			return b.handleConflictStageError(runCtx, rec, siteID, manual, prevFallbackState, prevFallbackDegraded, prepErr)
		}
	}

	res, stageErr := b.dl.StageConflictSnapshot(stageCtx, download.ConflictStageRequest{
		ConflictID:        rec.ID,
		ItemKey:           rec.ItemKey,
		Site:              siteID,
		Kind:              rec.Kind,
		TargetID:          rec.TargetID,
		RemoteFingerprint: rec.RemoteFingerprint,
		Via:               rec.Via,
		Source:            source,
		WorkPlan:          prefetched.WorkPlan,
		Video:             prefetched.Video,
		Dynamic:           prefetched.Dynamic,
	})
	if stageErr == nil {
		prevStageDir, savedRec, ok, sErr := b.conflicts.applyStageSuccess(rec.ID, rec.RemoteFingerprint, res)
		if sErr != nil {
			b.removeConflictStageDirForItem(rec.ItemKey, res.StageDirName)
			return sErr
		}
		if !ok {
			// Conflict was removed or superseded by a newer fingerprint while staging.
			b.removeConflictStageDirForItem(rec.ItemKey, res.StageDirName)
			return nil
		}
		if prevStageDir != "" && prevStageDir != res.StageDirName {
			b.removeConflictStageDirForItem(rec.ItemKey, prevStageDir)
		}
		if manual {
			b.onManualSiteRequestSuccess(siteID)
		}
		b.logInfo(fmt.Sprintf("conflicts.stage_ready site=%s id=%s status=%s degraded=%v files=%d bytes=%d missing=%d manual=%v",
			savedRec.Site, savedRec.ID, savedRec.StageState, savedRec.StageDegraded,
			savedRec.StageFileCount, savedRec.StageTotalBytes, savedRec.StageMissingCount, manual))
		if b.events != nil {
			b.events.PublishSite(EventCacheConflictsChanged, savedRec.Site, savedRec.ItemKey)
		}
		return nil
	}

	return b.handleConflictStageError(runCtx, rec, siteID, manual, prevFallbackState, prevFallbackDegraded, stageErr)
}

func (b *Backend) handleConflictStageError(
	runCtx context.Context,
	rec cacheConflictRecord,
	siteID site.ID,
	manual bool,
	prevFallbackState string,
	prevFallbackDegraded bool,
	stageErr error,
) error {
	// Handle stop/defer errors without marking failed (keeps StageState="pending").
	if runCtx.Err() != nil || isConflictStageDeferError(stageErr) {
		_, _, _ = b.conflicts.applyStageDeferredPending(rec.ID)
		deferKind := string(site.KindOf(stageErr))
		if deferKind == "" {
			if runCtx.Err() != nil {
				deferKind = "canceled"
			} else {
				deferKind = "deferred"
			}
		}
		b.logInfo(fmt.Sprintf("conflicts.stage_deferred site=%s id=%s errKind=%s manual=%v",
			rec.Site, rec.ID, deferKind, manual))
		if !manual && b.subs != nil && !subscription.IsLocalRateLimitError(stageErr) {
			k := site.KindOf(stageErr)
			if k == site.ErrKindRiskControl || k == site.ErrKindRateLimited {
				if siteID == site.X {
					b.recordXAutomaticStop(stageErr)
				} else if until := extractManualProbeResetAt(siteID, k, stageErr); !until.IsZero() {
					b.subs.RecordSiteAutomaticStopUntil(string(siteID), k, until)
				} else {
					b.subs.RecordSiteAutomaticStop(string(siteID), k)
				}
			}
		} else if manual {
			k := site.KindOf(stageErr)
			if k == site.ErrKindRiskControl || k == site.ErrKindRateLimited {
				b.recordManualSiteProbeFailure(siteID, stageErr)
			}
		}
		if b.events != nil {
			b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
		}
		return stageErr
	}

	failKind := string(site.KindOf(stageErr))
	if failKind == "" {
		failKind = "unknown"
	}
	stageErr = wrapDegradedIfRemoteInvalid(stageErr)
	degraded := isConflictStageDegradedError(stageErr)
	errMsg := stageErr.Error()
	if prevFallbackState != "" {
		errMsg = "检测到更新的版本（V3）暂存失败，继续保留已预缓存的新版：" + errMsg
	}
	_, _, _ = b.conflicts.applyStageFailed(rec.ID, degraded, errMsg, prevFallbackState, prevFallbackDegraded)
	b.logInfo(fmt.Sprintf("conflicts.stage_failed site=%s id=%s errKind=%s degraded=%v fallback=%v manual=%v",
		rec.Site, rec.ID, failKind, degraded, prevFallbackState != "", manual))
	if b.events != nil {
		b.events.PublishSite(EventCacheConflictsChanged, rec.Site, rec.ItemKey)
	}
	return stageErr
}

func (b *Backend) prepareConflictStagePayload(ctx context.Context, rec cacheConflictRecord, siteID site.ID) (conflictPrefetchedPayload, error) {
	var localMeta library.ItemMetadata
	var hasLocal bool
	if b.lib != nil {
		localMeta, hasLocal, _ = b.lib.GetItem(rec.ItemKey)
	}
	localHadMedia := hasLocal && hasValidLocalMedia(localMeta)

	switch siteID {
	case site.Bilibili:
		if rec.Kind == "video" {
			vd, err := b.bili.VideoDetail(ctx, rec.TargetID)
			if err != nil {
				return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
			}
			if vd.IsUpowerLocked() {
				return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(bilibili.NewUpowerLockedError("/x/web-interface/wbi/view"))
			}
			if len(vd.Pages) == 0 {
				return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站视频已无可用分P", ErrRemoteDegradedRefused)
			}
			if !localMetaHasVerifiedPartCID(localMeta, vd.Pages[0].CID) {
				probeOpts := b.bilibiliPlaySelectionOpts()
				probeOpts.ExpectedDurationSec = vd.Pages[0].Duration
				playPlan, pErr := b.bili.PlayURL(ctx, vd.BVID, vd.Pages[0].CID, probeOpts)
				if pErr != nil {
					return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(pErr)
				}
				b.cacheBilibiliPlayPlan(vd.BVID, vd.Pages[0].CID, probeOpts, &playPlan)
			}
			return conflictPrefetchedPayload{Site: site.Bilibili, Video: &vd}, nil
		}

		dyn, err := b.bili.DynamicDetail(ctx, rec.TargetID)
		if err != nil {
			return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
		}
		if dyn.Degraded || dyn.Blocked {
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站动态已不可用或受限", ErrRemoteDegradedRefused)
		}
		if hasLocal && hasSnapshotMedia(localMeta, "orig.json") && dyn.Origin == nil {
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：转发原动态已在源站失效", ErrRemoteDegradedRefused)
		}
		effImgs, effVids := effectiveBiliDynamicMedia(dyn)
		if localHadMedia && len(effImgs) == 0 && len(effVids) == 0 {
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站动态已无有效媒体附件", ErrRemoteDegradedRefused)
		}
		return conflictPrefetchedPayload{Site: site.Bilibili, Dynamic: &dyn}, nil

	case site.Douyin:
		detail, err := b.douyin.GetWorkDetail(ctx, rec.TargetID, douyin.StreamSelectOptions{
			PreferredCodec: b.preferredDouyinCodec(),
		})
		if err != nil {
			return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
		}
		if detail == nil || detail.Uncacheable || detail.Kind == douyin.WorkKindUnsupported {
			reason := "源站作品当前受限或不可缓存"
			if detail != nil && strings.TrimSpace(detail.UncacheableReason) != "" {
				reason = detail.UncacheableReason
			}
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, reason)
		}
		if localHadMedia {
			if detail.Kind == douyin.WorkKindNote && len(detail.Pages) == 0 {
				return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站图文已无有效页面", ErrRemoteDegradedRefused)
			}
			if detail.Kind == douyin.WorkKindVideo && (detail.Video == nil || len(detail.Video.URLs) == 0) {
				return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站视频已无可用播放流", ErrRemoteDegradedRefused)
			}
		}
		plan, err := b.buildDouyinWorkPlanFromDetail(ctx, detail, b.currentWorkPlanOptions())
		if err != nil {
			return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
		}
		return conflictPrefetchedPayload{Site: site.Douyin, WorkPlan: &plan}, nil

	case site.Weibo:
		postOpt := weibo.PostOptions{
			StreamOptions: weibo.StreamSelectOptions{
				PreferredCodec: b.preferredWeiboCodec(),
				MaxResolution:  b.currentWeiboMaxResolution(),
			},
		}
		if rec.Kind == "video" {
			oid := rec.TargetID
			if strings.HasPrefix(oid, "1034_") {
				oid = "1034:" + strings.TrimPrefix(oid, "1034_")
			}
			vr, err := b.weibo.GetVideo(ctx, oid, postOpt)
			if err != nil {
				return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
			}
			if vr == nil || (vr.HostPost == nil && (vr.Video == nil || vr.Video.Selected == nil || strings.TrimSpace(vr.Video.Selected.URL) == "")) {
				return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站微博视频已失效", ErrRemoteDegradedRefused)
			}
			var plan download.WorkDownloadPlan
			if vr.HostPost != nil {
				plan, err = b.buildWeiboWorkPlanFromPost(vr.HostPost)
				if err == nil {
					_, _, _ = b.attachWeiboEditHistoryBestEffort(ctx, vr.HostPost, &plan)
				}
			} else {
				plan, err = b.buildWeiboWorkPlanFromStandaloneVideo(vr)
			}
			if err != nil {
				return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
			}
			return conflictPrefetchedPayload{Site: site.Weibo, WorkPlan: &plan}, nil
		}

		post, err := b.weibo.GetPost(ctx, rec.TargetID, postOpt)
		if err != nil {
			return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
		}
		if post == nil || post.Unavailable {
			reason := "源站微博已不可见或已删除"
			if post != nil && strings.TrimSpace(post.UnavailableReason) != "" {
				reason = post.UnavailableReason
			}
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, reason)
		}
		if post.Retweeted != nil && post.Retweeted.Unavailable && hasLocal && localMeta.Origin != nil && !localMeta.Origin.Unavailable {
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站转发原帖已失效", ErrRemoteDegradedRefused)
		}
		imgs, vid := post.EffectiveMedia()
		if localHadMedia && len(imgs) == 0 && (vid == nil || vid.Selected == nil || strings.TrimSpace(vid.Selected.URL) == "") {
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站微博已无有效媒体附件", ErrRemoteDegradedRefused)
		}
		plan, err := b.buildWeiboWorkPlanFromPost(post)
		if err != nil {
			return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
		}
		_, _, _ = b.attachWeiboEditHistoryBestEffort(ctx, post, &plan)
		return conflictPrefetchedPayload{Site: site.Weibo, WorkPlan: &plan}, nil

	case site.X:
		post, err := b.x.GetPost(ctx, rec.TargetID)
		if err != nil {
			return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
		}
		if post == nil || post.Unavailable || post.IsPreviewDisplay {
			reason := "源站帖子已不可用或仅展示付费预览"
			if post != nil && strings.TrimSpace(post.UnavailableReason) != "" {
				reason = post.UnavailableReason
			}
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：%s", ErrRemoteDegradedRefused, reason)
		}
		if post.OriginUnavailable && hasLocal && localMeta.Origin != nil && !localMeta.Origin.Unavailable {
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站引用或转推原帖已失效", ErrRemoteDegradedRefused)
		}
		if localHadMedia && !xPostHasValidDownloadableMedia(post) {
			return conflictPrefetchedPayload{}, fmt.Errorf("%w：源站帖子已无有效可下载媒体", ErrRemoteDegradedRefused)
		}
		plan, err := b.buildXWorkPlanFromPost(post)
		if err != nil {
			return conflictPrefetchedPayload{}, wrapDegradedIfRemoteInvalid(err)
		}
		return conflictPrefetchedPayload{Site: site.X, WorkPlan: &plan}, nil

	default:
		return conflictPrefetchedPayload{}, &site.Error{Site: siteID, Kind: site.ErrKindBadRequest, Message: "不支持的站点"}
	}
}

func (b *Backend) verifyOfflineConflictStage(rec cacheConflictRecord) (download.ConflictStageManifest, bool) {
	if b == nil || b.lib == nil || strings.TrimSpace(rec.StageDirName) == "" {
		return download.ConflictStageManifest{}, false
	}
	if rec.StageState != ConflictStageStateReady && rec.StageState != ConflictStageStatePartial {
		return download.ConflictStageManifest{}, false
	}
	meta, ok, err := b.lib.GetItemMetaOnly(rec.ItemKey)
	if err != nil || !ok || strings.TrimSpace(meta.ItemDir) == "" {
		return download.ConflictStageManifest{}, false
	}
	manifest, _, _, vErr := download.VerifyConflictStage(meta.ItemDir, rec.StageDirName, rec.StagedFingerprint)
	if vErr != nil {
		return download.ConflictStageManifest{}, false
	}
	return manifest, true
}

func (b *Backend) hasOfflineCommittableStage(rec cacheConflictRecord, choice string) bool {
	manifest, ok := b.verifyOfflineConflictStage(rec)
	if !ok {
		return false
	}
	if manifest.Status == download.ConflictStageStatusPartial && manifest.Degraded && choice == ConflictUseRemote {
		return false
	}
	return true
}

// PreCacheConflict manually triggers V2 pre-caching/staging for conflict id
// using manual-probe semantics (DEC-108).
func (b *Backend) PreCacheConflict(ctx context.Context, id string) error {
	if b == nil {
		return nil
	}
	if err := b.requireDesktop(); err != nil {
		return err
	}
	if b.conflicts == nil {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该内容冲突记录"}
	}
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return &site.Error{Kind: site.ErrKindBadRequest, Message: "冲突记录编号不能为空"}
	}
	rec, ok := b.conflicts.recordByID(cleanID)
	if !ok {
		return &site.Error{Kind: site.ErrKindUnavailable, Message: "未找到该内容冲突记录"}
	}
	if rec.State == ConflictStateResolving {
		return fmt.Errorf("%w", errConflictBusy)
	}
	return b.executeConflictStage(ctx, rec, true)
}

// ConflictStageMediaPath resolves a whitelisted staged V2 media relative path
// inside the conflict's ".trace-conflict-stage-*" directory for offline preview.
func (b *Backend) ConflictStageMediaPath(conflictID, relPath string) (string, error) {
	if b == nil {
		return "", &site.Error{Kind: site.ErrKindUnavailable, Message: "后端未初始化"}
	}
	if err := b.requireDesktop(); err != nil {
		return "", err
	}
	if b.conflicts == nil || b.lib == nil {
		return "", &site.Error{Kind: site.ErrKindUnavailable, Message: "内容冲突记录不可用"}
	}
	rec, ok := b.conflicts.recordByID(strings.TrimSpace(conflictID))
	if !ok || strings.TrimSpace(rec.StageDirName) == "" {
		return "", &site.Error{Kind: site.ErrKindUnavailable, Message: "该内容冲突暂无可用预缓存暂存"}
	}
	meta, ok, err := b.lib.GetItemMetaOnly(rec.ItemKey)
	if err != nil || !ok || strings.TrimSpace(meta.ItemDir) == "" {
		return "", &site.Error{Kind: site.ErrKindUnavailable, Message: "本地已缓存条目不存在"}
	}
	return download.ResolveConflictStageMediaPath(meta.ItemDir, rec.StageDirName, relPath)
}

// reconcileConflictStagesStartup runs in Phase 2 of background startup self-heal
// (never blocking NewBackend or liveMgr.Start). It verifies existing staged
// snapshots on disk under per-item download.Manager.LockItem, upgrades legacy
// pending conflicts to StageState="pending" (leaving failed records manual),
// and safely sweeps orphan ".trace-conflict-stage-*" directories after
// re-checking live conflict and scheduler state under the item lock.
func (b *Backend) reconcileConflictStagesStartup(ctx context.Context, nonLiveItems []library.ItemMetadata) {
	if b == nil || b.profile == ProfileRemote || b.conflicts == nil || b.lib == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return
	}

	recs := b.conflicts.snapshotSorted()
	anyPending := false
	anyChanged := false

	for _, rec := range recs {
		if ctx.Err() != nil {
			return
		}
		switch rec.StageState {
		case ConflictStageStateReady, ConflictStageStatePartial:
			unlock := func() {}
			if b.dl != nil {
				u, lErr := b.dl.LockItem(ctx, rec.ItemKey)
				if lErr != nil {
					return
				}
				unlock = u
			}
			func() {
				defer unlock()
				liveRec, ok := b.conflicts.recordByID(rec.ID)
				if !ok {
					return
				}
				if liveRec.State == ConflictStateResolving || liveRec.StageState == ConflictStageStateDownloading {
					return
				}
				if b.conflictStager != nil && (b.conflictStager.IsConflictActive(liveRec.ID) || b.conflictStager.IsItemKeyActive(liveRec.ItemKey)) {
					return
				}
				if liveRec.StageState != ConflictStageStateReady && liveRec.StageState != ConflictStageStatePartial {
					if liveRec.StageState == ConflictStageStatePending {
						anyPending = true
					}
					return
				}
				meta, mOK, err := b.lib.GetItemMetaOnly(liveRec.ItemKey)
				valid := false
				if err == nil && mOK && strings.TrimSpace(meta.ItemDir) != "" && liveRec.StageDirName != "" {
					if _, _, _, vErr := download.VerifyConflictStage(meta.ItemDir, liveRec.StageDirName, liveRec.StagedFingerprint); vErr == nil {
						valid = true
					}
				}
				if !valid {
					oldDir, changed := b.conflicts.resetStageForStartup(liveRec.ID, true, liveRec.StageDirName)
					if oldDir != "" {
						b.removeConflictStageDirForItem(liveRec.ItemKey, oldDir)
					}
					if changed {
						anyChanged = true
						anyPending = true
					}
				}
			}()
		case ConflictStageStateNone:
			// Upgrade legacy pending conflicts to paced pre-caching; keep failed records manual.
			if rec.State == ConflictStatePending {
				if b.conflictStager != nil && (b.conflictStager.IsConflictActive(rec.ID) || b.conflictStager.IsItemKeyActive(rec.ItemKey)) {
					continue
				}
				_, changed := b.conflicts.resetStageForStartup(rec.ID, false, "")
				if changed {
					anyChanged = true
					anyPending = true
				}
			}
		case ConflictStageStatePending:
			anyPending = true
		}
	}

	// Sweep orphan ".trace-conflict-stage-*" dirs across non-live items.
	// Items with zero stage dirs stay on a zero-lock fast path; candidate
	// directories are verified and removed only under dl.LockItem after
	// re-reading live conflict records and active scheduler state.
	for _, meta := range nonLiveItems {
		if ctx.Err() != nil {
			return
		}
		itemDir := strings.TrimSpace(meta.ItemDir)
		if itemDir == "" {
			continue
		}
		entries, err := os.ReadDir(itemDir)
		if err != nil {
			continue
		}
		hasStageCandidate := false
		for _, e := range entries {
			if e.IsDir() && library.IsConflictStageDirName(e.Name()) {
				hasStageCandidate = true
				break
			}
		}
		if !hasStageCandidate {
			continue
		}

		unlock := func() {}
		if b.dl != nil {
			u, lErr := b.dl.LockItem(ctx, meta.ItemKey)
			if lErr != nil {
				return
			}
			unlock = u
		}
		func() {
			defer unlock()
			if b.conflictStager != nil && b.conflictStager.IsItemKeyActive(meta.ItemKey) {
				return
			}
			liveRecs := b.conflicts.recordsForItemKey(meta.ItemKey)
			protected := make(map[string]bool, len(liveRecs))
			for _, lr := range liveRecs {
				if lr.State == ConflictStateResolving || lr.StageState == ConflictStageStateDownloading {
					return
				}
				if b.conflictStager != nil && b.conflictStager.IsConflictActive(lr.ID) {
					return
				}
				if name := strings.TrimSpace(lr.StageDirName); name != "" {
					protected[strings.ToLower(name)] = true
				}
			}
			curEntries, rErr := os.ReadDir(itemDir)
			if rErr != nil {
				return
			}
			for _, e := range curEntries {
				if !e.IsDir() || !library.IsConflictStageDirName(e.Name()) {
					continue
				}
				if protected[strings.ToLower(e.Name())] {
					continue
				}
				_ = library.RemoveConflictStageDirSafe(itemDir, filepath.Join(itemDir, e.Name()))
			}
		}()
	}

	if anyChanged && b.events != nil {
		b.events.Publish(EventCacheConflictsChanged, "startup_reconcile")
	}
	if anyPending && b.conflictStager != nil {
		b.conflictStager.WakeUnpausedSites()
	}
}

// cleanupConflictStagesForDeletedItems cancels any in-flight staging, removes
// conflict records, and deletes ".trace-conflict-stage-*" directories for
// items about to be deleted via DeleteLibraryItem / DeleteLibraryItems.
func (b *Backend) cleanupConflictStagesForDeletedItems(itemKeys []string, deleteFiles bool) {
	if b == nil || b.profile == ProfileRemote || len(itemKeys) == 0 {
		return
	}
	expanded := make([]string, 0, len(itemKeys)*2)
	seen := make(map[string]bool, len(itemKeys)*2)
	itemDirs := make([]string, 0, len(itemKeys))
	addKey := func(k string) {
		k = strings.TrimSpace(k)
		if k != "" && !seen[k] {
			seen[k] = true
			expanded = append(expanded, k)
		}
	}
	for _, rawKey := range itemKeys {
		addKey(rawKey)
		if b.lib != nil {
			if meta, ok, err := b.lib.GetItemMetaOnly(rawKey); err == nil && ok {
				addKey(meta.ItemKey)
				if strings.TrimSpace(meta.ItemDir) != "" {
					itemDirs = append(itemDirs, meta.ItemDir)
				}
			}
		}
	}
	if b.conflictStager != nil {
		b.conflictStager.CancelItemKeysAndWait(expanded)
	}
	if b.conflictPrefetch != nil {
		for _, k := range expanded {
			b.conflictPrefetch.DeleteItemKey(k)
		}
	}
	var removedRecs []cacheConflictRecord
	if b.conflicts != nil {
		removedRecs = b.conflicts.removeByItemKeys(expanded)
	}
	if deleteFiles {
		for _, dir := range itemDirs {
			b.removeAllConflictStageDirsInItemDir(dir)
		}
	} else {
		for _, r := range removedRecs {
			if r.StageDirName != "" {
				b.removeConflictStageDirForItem(r.ItemKey, r.StageDirName)
			}
		}
	}
	if len(removedRecs) > 0 && b.events != nil {
		b.events.Publish(EventCacheConflictsChanged, "items_deleted")
	}
}

// migrateConflictStagesOnRootMove runs inside CacheMigrationOptions.OnPostCommitCleanup
// after library items have moved to newDir and before oldDir empty-dir cleanup.
// It copies verified ".trace-conflict-stage-*" directories into their new item
// folders and safely removes the old copies without ever failing migration.
func (b *Backend) migrateConflictStagesOnRootMove(oldDir, newDir string) {
	if b == nil || b.profile == ProfileRemote || b.conflicts == nil || b.lib == nil {
		return
	}
	oldRoot := filepath.Clean(strings.TrimSpace(oldDir))
	newRoot := filepath.Clean(strings.TrimSpace(newDir))
	if oldRoot == "" || newRoot == "" {
		return
	}
	recs := b.conflicts.snapshotSorted()
	changed := false
	for _, rec := range recs {
		if strings.TrimSpace(rec.StageDirName) == "" {
			continue
		}
		validName, err := library.ValidateConflictStageDirName(rec.StageDirName)
		if err != nil {
			continue
		}
		meta, ok, err := b.lib.GetItemMetaOnly(rec.ItemKey)
		if err != nil || !ok || strings.TrimSpace(meta.ItemDir) == "" {
			continue
		}
		newItemDir := filepath.Clean(meta.ItemDir)
		rel, err := filepath.Rel(newRoot, newItemDir)
		if err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
			continue
		}
		oldItemDir := filepath.Join(oldRoot, rel)
		oldStageDir := filepath.Join(oldItemDir, validName)
		if _, statErr := os.Lstat(oldStageDir); os.IsNotExist(statErr) {
			continue
		}
		newStageDir := filepath.Join(newItemDir, validName)
		copyErr := copyConflictStageDirSafe(oldItemDir, oldStageDir, newItemDir, newStageDir)
		if copyErr == nil {
			_, _, _, copyErr = download.VerifyConflictStage(newItemDir, validName, rec.StagedFingerprint)
		}
		// Always remove old stage copy so cleanupMigratedOldRoot can prune oldItemDir cleanly.
		_ = library.RemoveConflictStageDirSafe(oldItemDir, oldStageDir)
		if copyErr != nil {
			_ = library.RemoveConflictStageDirSafe(newItemDir, newStageDir)
			_, reset := b.conflicts.resetStageForStartup(rec.ID, true, rec.StageDirName)
			if reset {
				changed = true
			}
			b.logError("conflicts.migrate_stage_dir", copyErr)
		}
	}
	if changed && b.events != nil {
		b.events.Publish(EventCacheConflictsChanged, "cache_migrated")
	}
}

func copyConflictStageDirSafe(oldItemDir, oldStageDir, newItemDir, newStageDir string) error {
	if _, err := library.EnsureWithinRoot(oldItemDir, oldStageDir); err != nil {
		return err
	}
	if _, err := library.EnsureWithinRoot(newItemDir, newStageDir); err != nil {
		return err
	}
	if err := library.RejectDirectoryLinks(oldStageDir); err != nil {
		return err
	}
	if err := library.RejectDirectoryLinks(newItemDir); err != nil {
		return err
	}
	_ = library.RemoveConflictStageDirSafe(newItemDir, newStageDir)
	if err := os.MkdirAll(newStageDir, 0o700); err != nil {
		return err
	}
	return filepath.WalkDir(oldStageDir, func(src string, d fs.DirEntry, wErr error) error {
		if wErr != nil {
			return wErr
		}
		if d.Type()&(os.ModeSymlink|os.ModeIrregular) != 0 {
			return fmt.Errorf("service: symlink or irregular entry rejected during conflict stage migration")
		}
		rel, err := filepath.Rel(oldStageDir, src)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		dst := filepath.Join(newStageDir, rel)
		if _, err := library.EnsureWithinRoot(newStageDir, dst); err != nil {
			return err
		}
		if d.IsDir() {
			if err := library.RejectDirectoryLinks(src); err != nil {
				return err
			}
			return os.MkdirAll(dst, 0o700)
		}
		info, err := os.Lstat(src)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("service: non-regular file rejected during conflict stage migration")
		}
		return copyRegularFileAtomic(src, dst)
	})
}

func copyRegularFileAtomic(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := storage.TempSiblingPath(dst)
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Sync(); err != nil {
		_ = out.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
