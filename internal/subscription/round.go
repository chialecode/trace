package subscription

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"trace.invalid/trace/internal/site"
)

const (
	// DefaultBilibiliRoundAccountCap is the maximum Bilibili accounts checked in one scheduled round.
	DefaultBilibiliRoundAccountCap = 30
	// DefaultDouyinRoundAccountCap is the maximum Douyin accounts checked in one scheduled round.
	DefaultDouyinRoundAccountCap = 20
	// DefaultWeiboRoundAccountCap is the maximum Weibo accounts checked in one scheduled round (DEC-089).
	DefaultWeiboRoundAccountCap = 25
	// DefaultXRoundAccountCap is the maximum X accounts checked in one scheduled round.
	DefaultXRoundAccountCap = 15

	// DefaultBilibiliAccountInterval is the minimum spacing between two Bilibili accounts in a check round.
	DefaultBilibiliAccountInterval = 2 * time.Second
	// DefaultDouyinAccountInterval is the minimum spacing between two Douyin accounts in a check round.
	DefaultDouyinAccountInterval = 2500 * time.Millisecond
	// DefaultWeiboAccountInterval is the minimum spacing between two Weibo accounts in a check round (DEC-089).
	DefaultWeiboAccountInterval = 1500 * time.Millisecond
	// DefaultXAccountInterval is the minimum spacing between two X accounts in a check round.
	DefaultXAccountInterval = 5 * time.Second
)

// AutoCacheEnqueueFunc enqueues an automatic cache task (with source="auto") for a discovered update item
// and returns the created download task ID.
type AutoCacheEnqueueFunc func(ctx context.Context, item UpdateItem) (taskID string, err error)

type accountCheckOutcome struct {
	newVideos      int
	newDynamics    int
	autoCacheTasks int
	gapDetected    bool
	incomplete     bool
	incompleteNote string
}

func defaultSubscriptionSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// SiteScheduledRoundCap returns the per-round scheduled account limit for siteName.
// Unknown or empty site names return 0 rather than falling back to Bilibili.
func SiteScheduledRoundCap(siteName string) int {
	switch normalizeSchedulerSite(siteName) {
	case string(site.Bilibili):
		return DefaultBilibiliRoundAccountCap
	case string(site.Douyin):
		return DefaultDouyinRoundAccountCap
	case string(site.Weibo):
		return DefaultWeiboRoundAccountCap
	case string(site.X):
		return DefaultXRoundAccountCap
	default:
		return 0
	}
}

// RegisterFetcher registers a cross-site SubscriptionFetcher (such as Douyin's adapter) for update checks.
func (m *Manager) RegisterFetcher(fetcher site.SubscriptionFetcher) {
	if fetcher == nil {
		return
	}
	m.mu.Lock()
	if m.fetchers == nil {
		m.fetchers = make(map[site.ID]site.SubscriptionFetcher)
	}
	m.fetchers[fetcher.SiteID()] = fetcher
	m.mu.Unlock()
}

// SetAutoCacheGate installs a check run before automatic caching starts
// tasks; while it returns an error no new task starts (remote.md §6.2).
func (m *Manager) SetAutoCacheGate(fn func() error) {
	m.mu.Lock()
	m.autoCacheGate = fn
	m.mu.Unlock()
}

// SetSiteAuthCheck registers a callback reporting whether a given site currently has an active login session.
func (m *Manager) SetSiteAuthCheck(fn func(siteID site.ID) bool) {
	m.mu.Lock()
	m.siteAuthCheck = fn
	m.mu.Unlock()
}

// RegisterAutoCacheEnqueuer registers a per-site automatic cache task enqueuer (used for Douyin video/note works,
// or overriding Bilibili in tests).
func (m *Manager) RegisterAutoCacheEnqueuer(siteID site.ID, fn AutoCacheEnqueueFunc) {
	m.mu.Lock()
	if m.autoCacheEnqueuers == nil {
		m.autoCacheEnqueuers = make(map[site.ID]AutoCacheEnqueueFunc)
	}
	if fn == nil {
		delete(m.autoCacheEnqueuers, siteID)
	} else {
		m.autoCacheEnqueuers[siteID] = fn
	}
	m.mu.Unlock()
}

// SetPreAutoCacheAdopt registers an optional hook called before enqueuing a
// Bilibili automatic download task so already-cached Watch-Later items can be
// adopted atomically with zero re-downloading (DEC-109).
func (m *Manager) SetPreAutoCacheAdopt(fn func(ctx context.Context, siteID, kind, rawID string) bool) {
	m.mu.Lock()
	m.preAutoCacheAdopt = fn
	m.mu.Unlock()
}

// SetOnAuthorAvatar registers a callback with the avatar URL a check saw for
// an account, before it is sanitized: Douyin avatar URLs carry query strings
// and are never stored, so the caller can keep a local copy of the image.
func (m *Manager) SetOnAuthorAvatar(fn func(siteID, uid, rawFace string)) {
	m.mu.Lock()
	m.onAuthorAvatar = fn
	m.mu.Unlock()
}

// SetOnLiveHint registers a callback invoked with 0 extra network requests when Douyin's page-1
// creator posts response carries an active LiveRoomID or LiveWebRID.
func (m *Manager) SetOnLiveHint(fn func(acc AccountRef, roomID, webRID string)) {
	m.mu.Lock()
	m.onLiveHint = fn
	m.mu.Unlock()
}

// SetSiteLiveCheck registers a multi-site live status check hook invoked at the end of a round for non-aborted sites.
func (m *Manager) SetSiteLiveCheck(fn func(ctx context.Context, accounts []AccountRef) error) {
	m.mu.Lock()
	m.siteLiveCheck = fn
	m.mu.Unlock()
}

// SetSiteAccountInterval overrides the inter-account check spacing for a specific site.
func (m *Manager) SetSiteAccountInterval(siteName string, d time.Duration) {
	norm := normalizeSchedulerSite(siteName)
	if norm == "" {
		return
	}
	m.mu.Lock()
	if m.siteIntervals == nil {
		m.siteIntervals = make(map[string]time.Duration)
	}
	m.siteIntervals[norm] = d
	if norm == string(site.Bilibili) {
		m.accountInterval = d
	}
	m.mu.Unlock()
}

// SiteAccountInterval returns the effective inter-account check spacing for siteName.
func (m *Manager) SiteAccountInterval(siteName string) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.siteAccountIntervalLocked(siteName)
}

func (m *Manager) siteAccountIntervalLocked(siteName string) time.Duration {
	norm := normalizeSchedulerSite(siteName)
	if norm == "" {
		return 0
	}
	if m.siteIntervals != nil {
		if d, ok := m.siteIntervals[norm]; ok {
			return d
		}
	}
	if m.accountIntervalTouched && m.accountInterval == 0 {
		return 0
	}
	if site.ID(norm) == site.Bilibili && m.accountIntervalTouched {
		return m.accountInterval
	}
	if p := m.sitePolicyLocked(norm); p.AccountIntervalMs > 0 {
		return time.Duration(p.AccountIntervalMs) * time.Millisecond
	}
	switch site.ID(norm) {
	case site.Bilibili:
		return m.accountInterval
	case site.Douyin:
		return DefaultDouyinAccountInterval
	case site.Weibo:
		return DefaultWeiboAccountInterval
	case site.X:
		return DefaultXAccountInterval
	default:
		return 0
	}
}

// SetSleepFunc overrides the inter-account pacing sleep function (for deterministic tests).
func (m *Manager) SetSleepFunc(fn func(ctx context.Context, d time.Duration) error) {
	m.mu.Lock()
	if fn == nil {
		m.sleepFunc = defaultSubscriptionSleep
	} else {
		m.sleepFunc = fn
	}
	m.mu.Unlock()
}

// PreviewResolvedAccount validates and normalizes a resolved AccountRef and reports its current owning Subscription, if any.
func (m *Manager) PreviewResolvedAccount(acc AccountRef) (AccountRef, *Subscription, error) {
	norm, err := NormalizeAndValidateAccount(acc)
	if err != nil {
		return AccountRef{}, nil, err
	}
	if owner, ok := m.OwnerOf(norm.Site, norm.UID); ok {
		ownerCopy := owner
		return norm, &ownerCopy, nil
	}
	return norm, nil, nil
}

// GetAccount looks up an AccountRef and its owning Subscription by <site, uid>.
func (m *Manager) GetAccount(siteName, uid string) (Subscription, AccountRef, bool) {
	siteID, ok := site.ParseID(siteName)
	if !ok {
		return Subscription{}, AccountRef{}, false
	}
	normSite := string(siteID)
	if normUID, err := site.NormalizeUID(siteID, uid); err == nil {
		uid = normUID
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	owner, ok := m.ownerOfLocked(normSite, uid)
	if !ok {
		return Subscription{}, AccountRef{}, false
	}
	for _, a := range owner.Accounts {
		if a.Site == normSite && a.UID == uid {
			return owner, a, true
		}
	}
	return owner, AccountRef{Site: normSite, UID: uid, Name: owner.Uname, Face: owner.Face}, true
}

// UpdateAccountSnapshot updates opportunistic profile snapshot fields (name, face, uniqueId) for an existing account
// without altering ownership or clearing webRid.
func (m *Manager) UpdateAccountSnapshot(siteName, uid, name, face, uniqueID string) (resultErr error) {
	normAcc, err := NormalizeAndValidateAccount(AccountRef{
		Site:     siteName,
		UID:      uid,
		Name:     name,
		Face:     face,
		UniqueID: uniqueID,
	})
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	before, snapshotErr := m.listSubsOnlyLocked()
	if snapshotErr != nil {
		return snapshotErr
	}
	defer func() {
		if resultErr != nil {
			resultErr = joinRestoreErr(resultErr, m.restoreSubscriptionViewLocked(before))
		}
	}()

	owner, ok := m.ownerOfLocked(normAcc.Site, normAcc.UID)
	if !ok {
		return nil
	}
	changed := false
	for i := range owner.Accounts {
		if owner.Accounts[i].Site == normAcc.Site && owner.Accounts[i].UID == normAcc.UID {
			if normAcc.Name != "" && owner.Accounts[i].Name != normAcc.Name {
				owner.Accounts[i].Name = normAcc.Name
				changed = true
			}
			if normAcc.Face != "" && owner.Accounts[i].Face != normAcc.Face {
				owner.Accounts[i].Face = normAcc.Face
				changed = true
			}
			if (normAcc.Site == string(site.Douyin) || normAcc.Site == string(site.X)) && normAcc.UniqueID != "" && owner.Accounts[i].UniqueID != normAcc.UniqueID {
				owner.Accounts[i].UniqueID = normAcc.UniqueID
				changed = true
			}
		}
	}
	if !changed {
		return nil
	}
	owner.UpdatedAt = m.nowFunc().UTC().Format(time.RFC3339)
	syncSubFields(&owner, m.nowFunc())
	if err := m.upsertRowLocked(owner); err != nil {
		return err
	}
	return m.writeSubscriptionsToDiskLocked()
}

// ListAutoRecordAccounts returns all linked accounts on subscriptions that have Rules.AutoRecord enabled,
// optionally filtered by siteName (empty siteName returns all live-capable sites; Weibo and X are always excluded).
func (m *Manager) ListAutoRecordAccounts(siteName string) []AccountRef {
	rawFilter := strings.ToLower(strings.TrimSpace(siteName))
	var filterSite string
	if rawFilter != "" {
		id, ok := site.ParseID(rawFilter)
		if !ok || id == site.Weibo || id == site.X {
			return nil
		}
		filterSite = string(id)
	}
	m.mu.Lock()
	subs, err := m.listSubsOnlyLocked()
	m.mu.Unlock()
	if err != nil {
		return nil
	}
	var out []AccountRef
	for _, s := range subs {
		if !s.Rules.AutoRecord && !s.LiveAutoRecord {
			continue
		}
		for _, a := range s.Accounts {
			accSite := normalizeLegacyAccountSite(a.Site)
			if accSite == string(site.Weibo) || accSite == string(site.X) || !site.ID(accSite).Valid() {
				continue
			}
			if filterSite != "" && accSite != filterSite {
				continue
			}
			cp := a
			cp.Site = accSite
			out = append(out, cp)
		}
	}
	return out
}

// ListSiteSchedulerStates returns the persisted scheduler backoff and quota states for all supported sites.
func (m *Manager) ListSiteSchedulerStates() map[string]SchedulerState {
	m.mu.Lock()
	defer m.mu.Unlock()
	all := site.All()
	out := make(map[string]SchedulerState, len(all))
	for _, s := range all {
		key := string(s)
		out[key] = m.getSiteSchedulerStateLocked(key)
	}
	return out
}

func (m *Manager) isSiteAuthenticated(siteID site.ID) bool {
	m.mu.Lock()
	authFn := m.siteAuthCheck
	hasFetcher := m.fetchers != nil && m.fetchers[siteID] != nil
	client := m.client
	m.mu.Unlock()

	if authFn != nil {
		return authFn(siteID)
	}
	if siteID == site.Bilibili {
		if client != nil {
			return client.HasAuth()
		}
		return hasFetcher
	}
	return hasFetcher
}

func (m *Manager) hasAnySiteAuth() bool {
	for _, s := range site.All() {
		if m.isSiteAuthenticated(s) {
			return true
		}
	}
	m.mu.Lock()
	var extraSites []site.ID
	for s := range m.fetchers {
		if !s.Valid() {
			extraSites = append(extraSites, s)
		}
	}
	m.mu.Unlock()
	for _, s := range extraSites {
		if m.isSiteAuthenticated(s) {
			return true
		}
	}
	return false
}

func unloggedSiteSkipMessage(siteName string) string {
	switch normalizeSchedulerSite(siteName) {
	case string(site.Bilibili):
		return "未登录哔哩哔哩，已跳过"
	case string(site.Douyin):
		return "未登录抖音，已跳过"
	case string(site.Weibo):
		return "未登录微博，已跳过"
	case string(site.X):
		return "未登录 X，已跳过"
	default:
		return "未登录" + strings.TrimSpace(siteName) + "，已跳过"
	}
}

func orderedSiteNames(bySite map[string][]roundAccountTarget) []string {
	var out []string
	all := site.All()
	seen := make(map[string]bool, len(all))
	for _, preferred := range all {
		key := string(preferred)
		seen[key] = true
		if len(bySite[key]) > 0 {
			out = append(out, key)
		}
	}
	var extras []string
	for k, v := range bySite {
		if len(v) == 0 || seen[k] {
			continue
		}
		extras = append(extras, k)
	}
	sort.Strings(extras)
	return append(out, extras...)
}

type roundAccountTarget struct {
	subIndex      int
	acc           AccountRef
	lastCheckedAt string
}

type roundKind int

const (
	manualRound roundKind = iota
	scheduledRound
	startupRound
)

// executeMultiSiteRound checks the accounts of all subscriptions, of subID
// only, of the subscriptions with Bilibili account targetMid only, or (with
// accSite and accUID) one account of subID.
func (m *Manager) executeMultiSiteRound(ctx context.Context, targetMid int64, kind roundKind, subID, accSite, accUID string) (CheckSummary, error) {
	isScheduled := kind != manualRound
	if !m.hasAnySiteAuth() {
		if isScheduled {
			return CheckSummary{}, nil
		}
		if accSite != "" {
			targetSite := site.ID(accSite)
			msg := "请先登录" + targetSite.DisplayName()
			if targetSite == site.X {
				msg = "请先登录 X"
			}
			return CheckSummary{}, &site.Error{
				Site:    targetSite,
				Kind:    site.ErrKindAuthRequired,
				Message: msg,
			}
		}
		if m.client != nil {
			if err := m.client.RequireAuth("subscription:check"); err != nil {
				return CheckSummary{}, err
			}
		}
		return CheckSummary{}, &site.Error{
			Site:    site.Bilibili,
			Kind:    site.ErrKindAuthRequired,
			Message: "请先登录账号",
		}
	}

	m.mu.Lock()
	var cutoff time.Time
	if kind == startupRound {
		cfg := m.subSettings
		mode := strings.ToLower(strings.TrimSpace(cfg.Mode))
		if mode == "manual" || mode == "" || (!cfg.CheckOnStartup && mode != "interval") || !m.hasScheduledSubscriptionLocked() {
			m.mu.Unlock()
			return CheckSummary{}, nil
		}
		if !cfg.CheckOnStartup {
			now := m.nowFunc()
			next, _ := NextRunTime(cfg, now)
			cutoff = now.Add(-next.Sub(now))
		}
	}
	if m.checking {
		var prev CheckSummary
		if m.lastSummary != nil {
			prev = cloneCheckSummary(*m.lastSummary)
		}
		m.mu.Unlock()
		return prev, nil
	}
	roundCtx, roundCancel := context.WithCancel(ctx)
	m.checking = true
	m.checkCancel = roundCancel
	m.lastSummary = nil
	globalAutoCache := m.subSettings.AutoCacheScope
	sleepFn := m.sleepFunc
	if sleepFn == nil {
		sleepFn = defaultSubscriptionSleep
	}
	subs, err := m.listSubsOnlyLocked()
	accStates, _ := m.listAccountStatesLocked()
	m.mu.Unlock()

	defer func() {
		roundCancel()
		m.mu.Lock()
		m.checking = false
		m.checkCancel = nil
		m.mu.Unlock()
	}()

	if err != nil {
		return CheckSummary{}, err
	}

	roundStart := m.nowFunc().UTC()
	bySite := make(map[string][]roundAccountTarget)
	targetMidStr := ""
	if targetMid > 0 {
		targetMidStr = strconv.FormatInt(targetMid, 10)
	}

	onlySite := accSite
	for i := range subs {
		sub := &subs[i]
		if subID != "" && sub.ID != subID && sub.SubID != subID {
			continue
		}
		if targetMid > 0 && sub.Mid != targetMid {
			hasTarget := false
			for _, a := range sub.Accounts {
				if normalizeLegacyAccountSite(a.Site) == string(site.Bilibili) && a.UID == targetMidStr {
					hasTarget = true
					break
				}
			}
			if !hasTarget {
				continue
			}
		}
		if isScheduled && !sub.Rules.ScheduledCheck {
			continue
		}
		for _, a := range sub.Accounts {
			accSite := normalizeLegacyAccountSite(a.Site)
			if !site.ID(accSite).Valid() {
				continue
			}
			a.Site = accSite
			if targetMid > 0 && (accSite != string(site.Bilibili) || a.UID != targetMidStr) {
				continue
			}
			if accUID != "" && (accSite != onlySite || a.UID != accUID) {
				continue
			}
			st := accStates[accSite+":"+a.UID]
			if !cutoff.IsZero() {
				if last, err := time.Parse(time.RFC3339, st.LastCheckedAt); err == nil && last.After(cutoff) {
					continue
				}
			}
			bySite[accSite] = append(bySite[accSite], roundAccountTarget{
				subIndex:      i,
				acc:           a,
				lastCheckedAt: st.LastCheckedAt,
			})
		}
	}

	siteOrder := orderedSiteNames(bySite)
	if isScheduled && len(siteOrder) == 0 {
		for _, s := range site.All() {
			if m.isSiteAuthenticated(s) {
				if inBackoff, _ := m.IsSiteInBackoff(string(s)); inBackoff {
					return CheckSummary{
						DeferredByBackoff:     true,
						SiteDeferredByBackoff: []string{string(s)},
					}, nil
				}
			}
		}
		return CheckSummary{
			StartedAt:  roundStart.Format(time.RFC3339),
			FinishedAt: roundStart.Format(time.RFC3339),
		}, nil
	}

	summary := CheckSummary{
		StartedAt: roundStart.Format(time.RFC3339),
	}

	abortedSites := make(map[string]string)
	activeBySite := make(map[string][]roundAccountTarget)

	for _, siteName := range siteOrder {
		candidates := bySite[siteName]
		if isScheduled {
			sort.SliceStable(candidates, func(i, j int) bool {
				return candidates[i].lastCheckedAt < candidates[j].lastCheckedAt
			})
			capN := m.SiteRoundAccountCap(siteName)
			if capN <= 0 {
				continue
			}
			if len(candidates) > capN {
				candidates = candidates[:capN]
			}
		}

		if !m.isSiteAuthenticated(site.ID(siteName)) {
			skipMsg := unloggedSiteSkipMessage(siteName)
			summary.SkippedUnauthSites = append(summary.SkippedUnauthSites, siteName)
			abortedSites[siteName] = "skipped_unauth"
			for _, tgt := range candidates {
				m.mu.Lock()
				st, _, stErr := m.getAccountStateLocked(siteName, tgt.acc.UID)
				if stErr == nil {
					st.LastKind = "skipped_unauth"
					st.Note = skipMsg
					if _, owned := m.ownerOfLocked(siteName, tgt.acc.UID); owned {
						st.UnlinkedAt = ""
					}
					_ = m.saveAccountStateLocked(st)
				}
				m.mu.Unlock()
			}
			continue
		}

		if isScheduled {
			if inBackoff, _ := m.IsSiteInBackoff(siteName); inBackoff {
				summary.DeferredByBackoff = true
				summary.SiteDeferredByBackoff = append(summary.SiteDeferredByBackoff, siteName)
				abortedSites[siteName] = site.ErrKindBackoff
				continue
			}
		}
		if isScheduled {
			used, hourlyLimit, _ := m.SiteQuotaUsage(siteName)
			avail := 0
			if hourlyLimit > 0 {
				avail = hourlyLimit - used
				if avail < 0 {
					avail = 0
				}
			}
			fit := 0
			for n := len(candidates); n >= 1; n-- {
				req := scheduledRoundTokensRequired(site.ID(siteName), n)
				if hourlyLimit > 0 && req > hourlyLimit {
					req = hourlyLimit
				}
				if req <= avail {
					fit = n
					break
				}
			}
			if fit == 0 {
				summary.DeferredByQuota = true
				summary.SiteDeferredByQuota = append(summary.SiteDeferredByQuota, siteName)
				abortedSites[siteName] = site.ErrKindQuota
				continue
			}
			if fit < len(candidates) {
				candidates = candidates[:fit]
			}
		}

		activeBySite[siteName] = candidates
		summary.TotalCreators += len(candidates)
	}

	if summary.TotalCreators == 0 && (summary.DeferredByBackoff || summary.DeferredByQuota) {
		summary.FinishedAt = m.nowFunc().UTC().Format(time.RFC3339)
		m.publishProgress(cloneCheckSummary(summary))
		return summary, nil
	}

	m.publishProgress(cloneCheckSummary(summary))

	var (
		roundMu            sync.Mutex
		wholeRoundAborted  bool
		subsDirtyDisk      bool
		firstFatalErr      error
		evaluatedAutoSites = make(map[string]bool, len(siteOrder))
		mergedBacklogBySub = make(map[string]int)
		touchedSubIDs      = make(map[string]bool)
		roundFailuresBySub = make(map[string]int)
		roundAccountErrors = make(map[string]string)
	)
	prevFailuresBySub := make(map[string]int, len(subs))
	for _, s := range subs {
		if s.ID != "" {
			prevFailuresBySub[s.ID] = s.ConsecutiveFailures
		}
	}

	flushSubsDisk := func() error {
		roundMu.Lock()
		dirty := subsDirtyDisk
		roundMu.Unlock()
		if !dirty {
			return nil
		}
		m.mu.Lock()
		err := m.writeSubscriptionsToDiskLocked()
		m.mu.Unlock()
		if err == nil {
			roundMu.Lock()
			subsDirtyDisk = false
			roundMu.Unlock()
		}
		return err
	}

	siteCheckCtx := roundCtx
	if !isScheduled {
		siteCheckCtx = site.WithManualTask(roundCtx)
	}
	manualWasBackedOff := make(map[string]bool)
	if !isScheduled {
		for _, siteName := range siteOrder {
			if len(activeBySite[siteName]) > 0 {
				if inBackoff, _ := m.IsSiteInBackoff(siteName); inBackoff {
					manualWasBackedOff[siteName] = true
				}
			}
		}
	}

	applyAutoCacheHaltsLocked := func(halts map[string]string) {
		for sName, reason := range halts {
			if reason == "" {
				continue
			}
			if abortedSites[sName] == "" {
				abortedSites[sName] = reason
			}
			switch reason {
			case site.ErrKindRiskControl, site.ErrKindRateLimited, site.ErrKindAuthRequired:
				summary.StoppedByRiskControl = true
				if summary.SiteStopped == nil {
					summary.SiteStopped = make(map[string]string)
				}
				if summary.SiteStopped[sName] == "" {
					summary.SiteStopped[sName] = reason
				}
			case site.ErrKindSchemaChanged:
				if summary.SiteStopped == nil {
					summary.SiteStopped = make(map[string]string)
				}
				if summary.SiteStopped[sName] == "" {
					summary.SiteStopped[sName] = reason
				}
			case site.ErrKindQuota:
				summary.DeferredByQuota = true
				summary.SiteDeferredByQuota = appendUniqueString(summary.SiteDeferredByQuota, sName)
			case site.ErrKindBackoff:
				summary.DeferredByBackoff = true
				summary.SiteDeferredByBackoff = appendUniqueString(summary.SiteDeferredByBackoff, sName)
			}
		}
	}

	// Execute all active sites in parallel so slow-paced sites (e.g. X 5s interval)
	// never delay fast sites (e.g. Weibo/Bilibili) or their immediate auto-cache pass.
	var siteWG sync.WaitGroup
	for _, sName := range siteOrder {
		targets := activeBySite[sName]
		if len(targets) == 0 {
			continue
		}
		siteWG.Add(1)
		go func(siteName string, targets []roundAccountTarget) {
			defer siteWG.Done()
			siteInterval := m.SiteAccountInterval(siteName)
			consecutiveNetFailures := 0
			var siteCheckedAccounts []AccountRef
			siteCheckedCount := 0
			siteStopKind := ""
			var siteResetAt time.Time
			siteStopLocalRL := false
			wasManualBackoff := manualWasBackedOff[siteName]

			recordFatal := func(err error) {
				roundMu.Lock()
				if firstFatalErr == nil {
					firstFatalErr = err
				}
				wholeRoundAborted = true
				roundMu.Unlock()
			}

			for idx, tgt := range targets {
				roundMu.Lock()
				aborted := wholeRoundAborted
				roundMu.Unlock()
				if aborted {
					break
				}
				if roundCtx.Err() != nil {
					roundMu.Lock()
					wholeRoundAborted = true
					summary.Canceled = true
					roundMu.Unlock()
					break
				}
				if idx > 0 && siteInterval > 0 {
					if err := sleepFn(roundCtx, siteInterval); err != nil {
						roundMu.Lock()
						wholeRoundAborted = true
						summary.Canceled = true
						roundMu.Unlock()
						break
					}
				}
				if roundCtx.Err() != nil {
					roundMu.Lock()
					wholeRoundAborted = true
					summary.Canceled = true
					roundMu.Unlock()
					break
				}

				roundMu.Lock()
				summary.CurrentUID = tgt.acc.UID
				progSnap := cloneCheckSummary(summary)
				roundMu.Unlock()
				m.publishProgress(progSnap)

				subCopy := cloneSubscriptionForRound(subs[tgt.subIndex])
				m.mu.Lock()
				accState, _, stateErr := m.getAccountStateLocked(siteName, tgt.acc.UID)
				m.mu.Unlock()
				if stateErr != nil {
					recordFatal(stateErr)
					return
				}

				roundMu.Lock()
				summary.CheckedCreators++
				roundMu.Unlock()
				siteCheckedCount++
				isBaseline := accState.BaselineAt == ""

				outcome, checkErr := m.checkAccountBySite(siteCheckCtx, &subCopy, tgt.acc, &accState, isBaseline, globalAutoCache)
				if roundCtx.Err() != nil {
					roundMu.Lock()
					wholeRoundAborted = true
					summary.Canceled = true
					roundMu.Unlock()
					break
				}

				nowStr := m.nowFunc().UTC().Format(time.RFC3339)
				subCopy.LastCheckedAt = nowStr
				accState.LastCheckedAt = nowStr

				if checkErr != nil {
					errKind := site.KindOf(checkErr)
					accState.LastKind = errKind
					accState.Note = ""
					subCopy.ConsecutiveFailures++
					subCopy.LastError = checkErr.Error()

					roundMu.Lock()
					summary.FailedCreators++
					summary.Errors = append(summary.Errors, fmt.Sprintf("%s:%s (%s): %v", siteName, tgt.acc.UID, tgt.acc.Name, checkErr))
					roundMu.Unlock()

					m.mu.Lock()
					if _, owned := m.ownerOfLocked(siteName, tgt.acc.UID); owned {
						accState.UnlinkedAt = ""
					}
					persistErr := m.saveAccountStateLocked(accState)
					m.mu.Unlock()
					if persistErr != nil {
						recordFatal(persistErr)
						return
					}
					if err := m.saveSubStateDBForAccount(subCopy, siteName, tgt.acc.UID, subCheckSaveFailure); err != nil {
						recordFatal(err)
						return
					}
					roundMu.Lock()
					touchedSubIDs[subCopy.ID] = true
					roundFailuresBySub[subCopy.ID]++
					roundAccountErrors[siteName+":"+tgt.acc.UID] = checkErr.Error()
					subsDirtyDisk = true
					roundMu.Unlock()

					if errKind == site.ErrKindRiskControl || errKind == site.ErrKindRateLimited || errKind == site.ErrKindAuthRequired {
						isLocalRL := IsLocalRateLimitError(checkErr)
						siteStopKind = errKind
						siteStopLocalRL = isLocalRL
						if resetAt := extractRateLimitResetAt(checkErr); !resetAt.IsZero() {
							siteResetAt = resetAt
						}
						roundMu.Lock()
						abortedSites[siteName] = errKind
						if !isLocalRL {
							summary.StoppedByRiskControl = true
							if summary.SiteStopped == nil {
								summary.SiteStopped = make(map[string]string)
							}
							summary.SiteStopped[siteName] = errKind
						}
						roundMu.Unlock()
						break
					}
					if siteName == string(site.X) && errKind == site.ErrKindSchemaChanged {
						siteStopKind = errKind
						roundMu.Lock()
						if summary.SiteStopped == nil {
							summary.SiteStopped = make(map[string]string)
						}
						summary.SiteStopped[siteName] = errKind
						abortedSites[siteName] = errKind
						roundMu.Unlock()
						break
					}
					if errKind == site.ErrKindQuota || errKind == site.ErrKindBackoff {
						siteStopKind = errKind
						roundMu.Lock()
						abortedSites[siteName] = errKind
						if errKind == site.ErrKindQuota {
							summary.DeferredByQuota = true
							summary.SiteDeferredByQuota = appendUniqueString(summary.SiteDeferredByQuota, siteName)
						} else {
							summary.DeferredByBackoff = true
							summary.SiteDeferredByBackoff = appendUniqueString(summary.SiteDeferredByBackoff, siteName)
						}
						roundMu.Unlock()
						break
					}
					if errKind == site.ErrKindNetwork {
						consecutiveNetFailures++
						if consecutiveNetFailures >= 3 {
							siteStopKind = site.ErrKindNetwork
							roundMu.Lock()
							wholeRoundAborted = true
							abortedSites[siteName] = site.ErrKindNetwork
							roundMu.Unlock()
							break
						}
					} else {
						consecutiveNetFailures = 0
					}
					continue
				}

				consecutiveNetFailures = 0
				siteCheckedAccounts = append(siteCheckedAccounts, tgt.acc)
				if !isScheduled && wasManualBackoff && !outcome.incomplete {
					m.ClearSiteBackoff(siteName)
					wasManualBackoff = false
				} else if isScheduled && !outcome.incomplete {
					m.RecordSiteAutomaticSuccessByPolicy(siteName)
				}

				if outcome.incomplete {
					accState.LastKind = "incomplete"
					accState.Note = outcome.incompleteNote
					m.mu.Lock()
					if _, owned := m.ownerOfLocked(siteName, tgt.acc.UID); owned {
						accState.UnlinkedAt = ""
					}
					persistErr := m.saveAccountStateLocked(accState)
					m.mu.Unlock()
					if persistErr != nil {
						recordFatal(persistErr)
						return
					}
					if err := m.saveSubStateDBForAccount(subCopy, siteName, tgt.acc.UID, subCheckSaveIncomplete); err != nil {
						recordFatal(err)
						return
					}
					roundMu.Lock()
					touchedSubIDs[subCopy.ID] = true
					delete(roundAccountErrors, siteName+":"+tgt.acc.UID)
					summary.IncompleteAccounts = append(summary.IncompleteAccounts, siteName+":"+tgt.acc.UID)
					subsDirtyDisk = true
					progSnap := cloneCheckSummary(summary)
					roundMu.Unlock()
					m.publishProgress(progSnap)
					continue
				}

				accState.LastKind = "ok"
				if outcome.gapDetected {
					accState.Note = "可能还有更早的更新没有拿到"
				} else {
					accState.Note = ""
				}
				if isBaseline && accState.BaselineAt == "" {
					accState.BaselineAt = nowStr
				}
				m.mu.Lock()
				if _, owned := m.ownerOfLocked(siteName, tgt.acc.UID); owned {
					accState.UnlinkedAt = ""
				}
				persistErr := m.saveAccountStateLocked(accState)
				m.mu.Unlock()
				if persistErr != nil {
					recordFatal(persistErr)
					return
				}

				subCopy.LastSuccessAt = nowStr
				subCopy.ConsecutiveFailures = 0
				subCopy.LastError = ""
				if err := m.saveSubStateDBForAccount(subCopy, siteName, tgt.acc.UID, subCheckSaveSuccess); err != nil {
					recordFatal(err)
					return
				}

				roundMu.Lock()
				touchedSubIDs[subCopy.ID] = true
				delete(roundAccountErrors, siteName+":"+tgt.acc.UID)
				if !isBaseline {
					summary.NewVideos += outcome.newVideos
					summary.NewDynamics += outcome.newDynamics
					summary.AutoCacheTasks += outcome.autoCacheTasks
				}
				if outcome.gapDetected {
					summary.GapAccounts = append(summary.GapAccounts, siteName+":"+tgt.acc.UID)
				}
				if isBaseline {
					summary.BaselineInitialized++
				}
				subsDirtyDisk = true
				progSnap = cloneCheckSummary(summary)
				roundMu.Unlock()
				m.publishProgress(progSnap)
			}

			// Per-site post-round live check (Bilibili only; Douyin/Weibo/X excluded).
			roundMu.Lock()
			abortedNow := wholeRoundAborted
			roundMu.Unlock()
			if !abortedNow && roundCtx.Err() == nil && siteStopKind == "" && len(siteCheckedAccounts) > 0 {
				liveAborted := make(map[string]string)
				var liveSummary CheckSummary
				m.runPostRoundLiveCheck(siteCheckCtx, siteCheckedAccounts, liveAborted, &liveSummary)
				if liveAborted[siteName] != "" {
					siteStopKind = liveAborted[siteName]
				}
				roundMu.Lock()
				if len(liveSummary.Errors) > 0 {
					summary.Errors = append(summary.Errors, liveSummary.Errors...)
				}
				if liveSummary.StoppedByRiskControl {
					summary.StoppedByRiskControl = true
				}
				for s, k := range liveSummary.SiteStopped {
					if summary.SiteStopped == nil {
						summary.SiteStopped = make(map[string]string)
					}
					summary.SiteStopped[s] = k
				}
				for s, k := range liveAborted {
					abortedSites[s] = k
				}
				roundMu.Unlock()
			}

			// Finalize this site's scheduler state immediately (skipping escalation for local proactive rate limits).
			roundMu.Lock()
			abortedNow = wholeRoundAborted
			roundMu.Unlock()
			if !siteStopLocalRL {
				if err := m.finalizeSiteRoundSchedulerState(siteName, roundStart, siteStopKind, siteResetAt, siteCheckedCount, abortedNow, isScheduled); err != nil {
					recordFatal(err)
					return
				}
			}

			// Immediately trigger auto-cache for this site without waiting on slower sites.
			if !abortedNow && roundCtx.Err() == nil && siteStopKind == "" {
				addedTasks, siteBacklogBySub, siteBacklogTotal, siteHalts, acErr := m.evaluateAutoCacheCandidates(roundCtx, siteName, nil)
				if acErr != nil {
					recordFatal(acErr)
					return
				}
				roundMu.Lock()
				evaluatedAutoSites[siteName] = true
				summary.AutoCacheTasks += addedTasks
				summary.AutoCacheBacklog += siteBacklogTotal
				for subKey, cnt := range siteBacklogBySub {
					mergedBacklogBySub[subKey] += cnt
				}
				applyAutoCacheHaltsLocked(siteHalts)
				roundMu.Unlock()
			}
		}(sName, targets)
	}
	siteWG.Wait()

	// Derive creator-level ConsecutiveFailures and LastError deterministically from
	// updates.db account_state so parallel site completion order never clobbers or
	// hides another site's persistent account failure.
	if reconciledChanged, recErr := m.reconcileRoundSubscriptionsErrorState(
		touchedSubIDs,
		prevFailuresBySub,
		roundFailuresBySub,
		roundAccountErrors,
	); recErr != nil {
		if firstFatalErr == nil {
			firstFatalErr = recErr
		}
	} else if reconciledChanged {
		subsDirtyDisk = true
	}

	if firstFatalErr != nil {
		_ = flushSubsDisk()
		return summary, firstFatalErr
	}

	// Flush accumulated subscription profile/status changes to subscriptions.json once per round.
	if err := flushSubsDisk(); err != nil {
		return summary, err
	}

	if !wholeRoundAborted && roundCtx.Err() == nil {
		// Evaluate any non-aborted sites not yet evaluated (for example when a round had
		// 0 active sites, or a single-site manual check leaves other sites' backlog).
		skipSites := make(map[string]string, len(abortedSites)+len(evaluatedAutoSites))
		for k, v := range abortedSites {
			if v != "" {
				skipSites[k] = v
			}
		}
		for k, done := range evaluatedAutoSites {
			if done {
				skipSites[k] = "evaluated"
			}
		}
		hasNonAbortedSite := len(evaluatedAutoSites) > 0 || len(siteOrder) == 0
		if hasNonAbortedSite {
			addedTasks, extraBacklogBySub, extraBacklogTotal, extraHalts, err := m.evaluateAutoCacheCandidates(roundCtx, "", skipSites)
			if err != nil {
				return summary, err
			}
			summary.AutoCacheTasks += addedTasks
			summary.AutoCacheBacklog += extraBacklogTotal
			for subKey, cnt := range extraBacklogBySub {
				mergedBacklogBySub[subKey] += cnt
			}
			applyAutoCacheHaltsLocked(extraHalts)
			if err := m.persistAutoCacheBacklogs(mergedBacklogBySub); err != nil {
				return summary, err
			}
		}
	}

	summary.CurrentUID = ""
	summary.FinishedAt = m.nowFunc().UTC().Format(time.RFC3339)
	m.publishProgress(cloneCheckSummary(summary))
	return summary, nil
}

func cloneSubscriptionForRound(sub Subscription) Subscription {
	cp := sub
	cp.Accounts = append([]AccountRef(nil), sub.Accounts...)
	cp.Tags = append([]string(nil), sub.Tags...)
	cp.Rules.AutoCache.Types = append([]string(nil), sub.Rules.AutoCache.Types...)
	return cp
}

type subCheckSaveOutcome int

const (
	subCheckSaveLegacy subCheckSaveOutcome = iota
	subCheckSaveSuccess
	subCheckSaveIncomplete
	subCheckSaveFailure
)

func (m *Manager) saveSubStateDB(sub Subscription) error {
	return m.saveSubStateDBForAccount(sub, "", "", subCheckSaveLegacy)
}

func (m *Manager) saveSubStateDBForAccount(sub Subscription, onlySite, onlyUID string, outcome subCheckSaveOutcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.nowFunc()
	current, ok, err := m.findByIDOrSubIDLocked(sub.ID)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	for i := range current.Accounts {
		curSite := normalizeLegacyAccountSite(current.Accounts[i].Site)
		if onlySite != "" && curSite != onlySite {
			continue
		}
		if onlyUID != "" && current.Accounts[i].UID != onlyUID {
			continue
		}
		for _, account := range sub.Accounts {
			if normalizeLegacyAccountSite(account.Site) == curSite && current.Accounts[i].UID == account.UID {
				if account.Name != "" {
					current.Accounts[i].Name = account.Name
				}
				if account.Face != "" {
					current.Accounts[i].Face = account.Face
				}
				if account.UniqueID != "" {
					current.Accounts[i].UniqueID = account.UniqueID
				}
				// Preserve concurrent UpdateAccountWebRID updates if this round snapshot
				// has no newer webRid.
				if account.WebRID != "" {
					current.Accounts[i].WebRID = account.WebRID
				}
			}
		}
	}
	switch outcome {
	case subCheckSaveFailure:
		current.LastCheckedAt = maxRFC3339(current.LastCheckedAt, sub.LastCheckedAt)
		current.ConsecutiveFailures++
		var overrideErrors map[string]string
		if onlySite != "" && onlyUID != "" && strings.TrimSpace(sub.LastError) != "" {
			overrideErrors = map[string]string{
				normalizeLegacyAccountSite(onlySite) + ":" + onlyUID: strings.TrimSpace(sub.LastError),
			}
		}
		if failingCount, derivedErr := m.deriveSubscriptionErrorLocked(current, overrideErrors, false); failingCount > 0 {
			current.LastError = derivedErr
			if current.ConsecutiveFailures < failingCount {
				current.ConsecutiveFailures = failingCount
			}
		} else {
			current.LastError = sub.LastError
		}
	case subCheckSaveIncomplete:
		current.LastCheckedAt = maxRFC3339(current.LastCheckedAt, sub.LastCheckedAt)
	case subCheckSaveSuccess:
		current.LastCheckedAt = maxRFC3339(current.LastCheckedAt, sub.LastCheckedAt)
		current.LastSuccessAt = maxRFC3339(current.LastSuccessAt, sub.LastSuccessAt)
		if failingCount, derivedErr := m.deriveSubscriptionErrorLocked(current, nil, true); failingCount > 0 {
			current.LastError = derivedErr
			if current.ConsecutiveFailures < failingCount {
				current.ConsecutiveFailures = failingCount
			}
		} else {
			current.ConsecutiveFailures = 0
			current.LastError = ""
		}
	default:
		current.LastCheckedAt, current.LastSuccessAt, current.LastError, current.ConsecutiveFailures = sub.LastCheckedAt, sub.LastSuccessAt, sub.LastError, sub.ConsecutiveFailures
	}
	if onlySite == "" || onlySite == string(site.Bilibili) {
		if outcome == subCheckSaveLegacy {
			current.LastDynamicID, current.LastDynamicPubTs, current.LastVideoBVID, current.LastVideoPubTs = sub.LastDynamicID, sub.LastDynamicPubTs, sub.LastVideoBVID, sub.LastVideoPubTs
		} else {
			if sub.LastDynamicID != "" {
				advanceDyn := current.LastDynamicID == "" ||
					sub.LastDynamicPubTs > current.LastDynamicPubTs ||
					(sub.LastDynamicPubTs == current.LastDynamicPubTs && compareNumericID(sub.LastDynamicID, current.LastDynamicID) > 0)
				if advanceDyn {
					current.LastDynamicID = sub.LastDynamicID
					current.LastDynamicPubTs = sub.LastDynamicPubTs
				}
			}
			if sub.LastVideoBVID != "" {
				advanceVid := current.LastVideoBVID == "" ||
					sub.LastVideoPubTs > current.LastVideoPubTs ||
					(sub.LastVideoPubTs == current.LastVideoPubTs && current.LastVideoPubTs == 0 && sub.LastVideoBVID != current.LastVideoBVID)
				if advanceVid {
					current.LastVideoBVID = sub.LastVideoBVID
					current.LastVideoPubTs = sub.LastVideoPubTs
				}
			}
		}
	}
	current.UpdatedAt = now.UTC().Format(time.RFC3339)
	syncSubFields(&current, now)
	return m.upsertRowLocked(current)
}

func isAccountStateErrorKind(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "", "ok", "incomplete", "skipped_unauth":
		return false
	default:
		return true
	}
}

func formatAccountStateFallbackError(siteName, errKind string) string {
	siteName = normalizeLegacyAccountSite(siteName)
	errKind = strings.TrimSpace(errKind)
	if errKind == "" {
		return ""
	}
	if siteName == "" {
		return fmt.Sprintf("[%s]", errKind)
	}
	return fmt.Sprintf("%s [%s]", siteName, errKind)
}

func hasAnySiteErrorPrefix(msg string) bool {
	for _, id := range site.All() {
		if strings.HasPrefix(msg, string(id)+" [") {
			return true
		}
	}
	return false
}

func matchExistingSiteErrorSegment(existingLastError, siteName, errKind string) string {
	existingLastError = strings.TrimSpace(existingLastError)
	siteName = normalizeLegacyAccountSite(siteName)
	errKind = strings.TrimSpace(errKind)
	if existingLastError == "" || siteName == "" || errKind == "" {
		return ""
	}
	prefixBracket := siteName + " [" + errKind + "]"
	prefixSpace := siteName + " [" + errKind + " "
	matched := ""
	for _, part := range strings.Split(existingLastError, "; ") {
		seg := strings.TrimSpace(part)
		if strings.HasPrefix(seg, prefixBracket) || strings.HasPrefix(seg, prefixSpace) {
			if matched != "" && matched != seg {
				return ""
			}
			matched = seg
		}
	}
	return matched
}

func deriveSubscriptionErrorFromStates(
	sub Subscription,
	accStates map[string]AccountState,
	overrideErrors map[string]string,
	siblingCleared bool,
) (int, string) {
	type failingAcc struct {
		site string
		kind string
		key  string
	}
	var failing []failingAcc
	seenKeys := make(map[string]bool, len(sub.Accounts))
	for _, acc := range sub.Accounts {
		accSite := normalizeLegacyAccountSite(acc.Site)
		if accSite == "" || acc.UID == "" {
			continue
		}
		key := accSite + ":" + acc.UID
		if seenKeys[key] {
			continue
		}
		seenKeys[key] = true
		st, ok := accStates[key]
		if !ok || !isAccountStateErrorKind(st.LastKind) {
			continue
		}
		failing = append(failing, failingAcc{
			site: accSite,
			kind: strings.TrimSpace(st.LastKind),
			key:  key,
		})
	}
	if len(failing) == 0 {
		return 0, ""
	}
	existing := strings.TrimSpace(sub.LastError)
	var msgs []string
	seenMsgs := make(map[string]bool, len(failing))
	for _, f := range failing {
		msg := strings.TrimSpace(overrideErrors[f.key])
		if msg == "" {
			msg = matchExistingSiteErrorSegment(existing, f.site, f.kind)
		}
		if msg == "" && !siblingCleared && len(failing) == 1 && f.kind == site.ErrKindNetwork &&
			existing != "" && !strings.Contains(existing, "; ") && !hasAnySiteErrorPrefix(existing) {
			msg = existing
		}
		if msg == "" {
			msg = formatAccountStateFallbackError(f.site, f.kind)
		}
		if msg != "" && !seenMsgs[msg] {
			seenMsgs[msg] = true
			msgs = append(msgs, msg)
		}
	}
	return len(failing), strings.Join(msgs, "; ")
}

func (m *Manager) deriveSubscriptionErrorLocked(
	sub Subscription,
	overrideErrors map[string]string,
	siblingCleared bool,
) (int, string) {
	if m.updatesDB == nil || len(sub.Accounts) == 0 {
		return 0, ""
	}
	accStates := make(map[string]AccountState, len(sub.Accounts))
	for _, acc := range sub.Accounts {
		accSite := normalizeLegacyAccountSite(acc.Site)
		if accSite == "" || acc.UID == "" {
			continue
		}
		st, found, err := m.getAccountStateLocked(accSite, acc.UID)
		if err != nil || !found {
			continue
		}
		accStates[accSite+":"+acc.UID] = st
	}
	return deriveSubscriptionErrorFromStates(sub, accStates, overrideErrors, siblingCleared)
}

func (m *Manager) reconcileRoundSubscriptionsErrorState(
	touchedSubIDs map[string]bool,
	prevFailuresBySub map[string]int,
	roundFailuresBySub map[string]int,
	roundAccountErrors map[string]string,
) (bool, error) {
	if len(touchedSubIDs) == 0 || m.updatesDB == nil {
		return false, nil
	}
	subIDs := make([]string, 0, len(touchedSubIDs))
	for id := range touchedSubIDs {
		if id != "" {
			subIDs = append(subIDs, id)
		}
	}
	sort.Strings(subIDs)

	m.mu.Lock()
	defer m.mu.Unlock()

	accStates, err := m.listAccountStatesLocked()
	if err != nil {
		return false, err
	}
	now := m.nowFunc()
	nowStr := now.UTC().Format(time.RFC3339)
	changed := false
	for _, subID := range subIDs {
		current, ok, err := m.findByIDOrSubIDLocked(subID)
		if err != nil {
			return changed, err
		}
		if !ok {
			continue
		}
		failingCount, derivedErr := deriveSubscriptionErrorFromStates(current, accStates, roundAccountErrors, false)
		var desiredFailures int
		var desiredErr string
		if failingCount > 0 {
			prev := prevFailuresBySub[subID]
			roundFailed := roundFailuresBySub[subID]
			if roundFailed > 0 {
				desiredFailures = prev + roundFailed
			} else {
				desiredFailures = prev
			}
			if desiredFailures < failingCount {
				desiredFailures = failingCount
			}
			desiredErr = derivedErr
		}
		if current.ConsecutiveFailures == desiredFailures && current.LastError == desiredErr {
			continue
		}
		current.ConsecutiveFailures = desiredFailures
		current.LastError = desiredErr
		current.UpdatedAt = nowStr
		syncSubFields(&current, now)
		if err := m.upsertRowLocked(current); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

func maxRFC3339(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	ta, errA := time.Parse(time.RFC3339, a)
	tb, errB := time.Parse(time.RFC3339, b)
	if errA != nil {
		return b
	}
	if errB != nil {
		return a
	}
	if tb.After(ta) {
		return b
	}
	return a
}

func (m *Manager) runPostRoundLiveCheck(
	ctx context.Context,
	checkedAccounts []AccountRef,
	abortedSites map[string]string,
	summary *CheckSummary,
) {
	m.mu.Lock()
	siteLiveFn := m.siteLiveCheck
	legacyLiveFn := m.liveCheck
	m.mu.Unlock()

	var eligible []AccountRef
	for _, a := range checkedAccounts {
		s := normalizeLegacyAccountSite(a.Site)
		if s == string(site.Douyin) || s == string(site.Weibo) || s == string(site.X) || !site.ID(s).Valid() {
			continue // Douyin relies on aweme/post room_id hints + auto_record poller (live.md); Weibo/X unsupported.
		}
		if abortedSites[s] != "" {
			continue
		}
		cp := a
		cp.Site = s
		eligible = append(eligible, cp)
	}
	if len(eligible) == 0 {
		return
	}

	ctx = site.WithAutomaticRequests(ctx, "live")
	if siteLiveFn != nil {
		if err := siteLiveFn(ctx, eligible); err != nil {
			summary.Errors = append(summary.Errors, err.Error())
			if isRoundStop(err) {
				errSite := normalizeSchedulerSite(string(site.SiteOf(err)))
				if errSite != "" {
					kind := site.KindOf(err)
					abortedSites[errSite] = kind
					if kind == site.ErrKindRiskControl || kind == site.ErrKindRateLimited || kind == site.ErrKindAuthRequired {
						summary.StoppedByRiskControl = true
						if summary.SiteStopped == nil {
							summary.SiteStopped = make(map[string]string)
						}
						summary.SiteStopped[errSite] = kind
					}
				}
			}
		}
		return
	}

	if legacyLiveFn != nil && abortedSites[string(site.Bilibili)] == "" {
		var uids []int64
		for _, a := range eligible {
			if a.Site != string(site.Bilibili) {
				continue
			}
			if uid, err := strconv.ParseInt(a.UID, 10, 64); err == nil && uid > 0 {
				uids = append(uids, uid)
			}
		}
		if len(uids) > 0 {
			if err := legacyLiveFn(ctx, uids); err != nil {
				summary.Errors = append(summary.Errors, err.Error())
				if isRoundStop(err) {
					kind := site.KindOf(err)
					abortedSites[string(site.Bilibili)] = kind
					if kind == site.ErrKindRiskControl || kind == site.ErrKindRateLimited || kind == site.ErrKindAuthRequired {
						summary.StoppedByRiskControl = true
						if summary.SiteStopped == nil {
							summary.SiteStopped = make(map[string]string)
						}
						summary.SiteStopped[string(site.Bilibili)] = kind
					}
				}
			}
		}
	}
}

func (m *Manager) finalizeSiteRoundSchedulerState(
	siteName string,
	roundStart time.Time,
	stopKind string,
	resetAt time.Time,
	checkedCount int,
	wholeRoundAborted bool,
	isScheduled bool,
) error {
	var (
		wakeSite bool
		wakeCB   func(site.ID)
	)
	err := func() error {
		m.mu.Lock()
		defer m.mu.Unlock()

		schedSt := m.getSiteSchedulerStateLocked(siteName)
		now := m.nowFunc().UTC()

		// Backoff applies only to risk_control and rate_limited (subscriptions.md §3).
		// Manual probe failures preserve an active backoff window without escalating
		// BackoffLevel (DEC-089); scheduled stops advance the per-site backoff ladder.
		if stopKind == site.ErrKindRiskControl || stopKind == site.ErrKindRateLimited {
			if !isScheduled {
				m.recordSiteManualProbeFailureLocked(siteName, stopKind, resetAt)
				return nil
			}
			m.maybeDecaySiteBackoffLocked(siteName, &schedSt, now)
			if stopKind == site.ErrKindRateLimited && !resetAt.IsZero() {
				if prevAt, err := time.Parse(time.RFC3339, schedSt.LastStopAt); err == nil && !prevAt.Before(roundStart.Truncate(time.Second)) && schedSt.LastStopReason == stopKind {
					if curUntil, uErr := time.Parse(time.RFC3339, schedSt.BackoffUntil); uErr == nil && !curUntil.Before(resetAt.UTC()) {
						return nil
					}
				}
				jitter := m.nextRateLimitJitterLocked()
				until := resetAt.UTC().Add(jitter)
				if !until.After(now) {
					until = now.Add(max(jitter, time.Second))
				}
				if maxUntil := now.Add(24 * time.Hour); until.After(maxUntil) {
					until = maxUntil
				}
				if curUntil, uErr := time.Parse(time.RFC3339, schedSt.BackoffUntil); uErr == nil && curUntil.After(until) {
					until = curUntil
				}
				if schedSt.ConsecutiveFailures < 1 {
					schedSt.ConsecutiveFailures = 1
				}
				if schedSt.BackoffLevel < 1 {
					schedSt.BackoffLevel = 1
				}
				schedSt.LastStopReason = stopKind
				schedSt.LastStopAt = now.Format(time.RFC3339)
				schedSt.BackoffUntil = until.Format(time.RFC3339)
				m.setExplicitResetUntilLocked(normalizeSchedulerSite(siteName), until)
				return m.saveSiteSchedulerStateLocked(siteName, schedSt)
			}
			// Avoid double-incrementing if the site client's automatic breaker already recorded this stop during the round.
			if prevAt, err := time.Parse(time.RFC3339, schedSt.LastStopAt); err == nil && !prevAt.Before(roundStart.Truncate(time.Second)) && schedSt.LastStopReason == stopKind && schedSt.BackoffUntil != "" {
				return nil
			}
			schedSt.ConsecutiveFailures++
			schedSt.BackoffLevel = schedSt.ConsecutiveFailures
			schedSt.LastStopReason = stopKind
			schedSt.LastStopAt = now.Format(time.RFC3339)
			backoffDur := m.siteBackoffDurationLocked(siteName, schedSt.BackoffLevel)
			schedSt.BackoffUntil = now.Add(backoffDur).Format(time.RFC3339)
			m.setExplicitResetUntilLocked(normalizeSchedulerSite(siteName), time.Time{})
			return m.saveSiteSchedulerStateLocked(siteName, schedSt)
		}

		if stopKind == site.ErrKindAuthRequired || stopKind == site.ErrKindSchemaChanged {
			schedSt.LastStopReason = stopKind
			schedSt.LastStopAt = now.Format(time.RFC3339)
			return m.saveSiteSchedulerStateLocked(siteName, schedSt)
		}

		if stopKind == "" && !wholeRoundAborted && checkedCount > 0 {
			wasActive, _ := m.isSiteInBackoffLocked(siteName)
			schedSt.ConsecutiveFailures = 0
			schedSt.BackoffLevel = 0
			schedSt.BackoffUntil = ""
			m.setExplicitResetUntilLocked(normalizeSchedulerSite(siteName), time.Time{})
			if err := m.saveSiteSchedulerStateLocked(siteName, schedSt); err != nil {
				return err
			}
			if wasActive && m.onBackoffCleared != nil {
				wakeSite = true
				wakeCB = m.onBackoffCleared
			}
		}
		return nil
	}()
	if err == nil && wakeSite && wakeCB != nil {
		wakeCB(site.ID(normalizeSchedulerSite(siteName)))
	}
	return err
}

func appendUniqueString(slice []string, val string) []string {
	for _, s := range slice {
		if s == val {
			return slice
		}
	}
	return append(slice, val)
}
