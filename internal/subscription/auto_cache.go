package subscription

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/site"
)

const autoCachePerSiteRoundCap = 20

type transientUnavailableMarker interface {
	IsTransientUnavailable() bool
}

// IsTransientUnavailableError reports whether err represents a temporary
// unavailable condition (such as a newly published Douyin work still under
// platform review) that should be deferred to backlog rather than permanently
// stamped unavailable.
func IsTransientUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	var marker transientUnavailableMarker
	return errors.As(err, &marker) && marker != nil && marker.IsTransientUnavailable()
}

func (m *Manager) evaluateAutoCacheRulesForSites(ctx context.Context, abortedSites map[string]string) (createdTasks int, totalBacklog int, result error) {
	created, backlogBySub, backlog, _, err := m.evaluateAutoCacheCandidates(ctx, "", abortedSites)
	if err != nil {
		return created, backlog, err
	}
	if err := m.persistAutoCacheBacklogs(backlogBySub); err != nil {
		return created, backlog, err
	}
	return created, backlog, nil
}

func (m *Manager) evaluateAutoCacheCandidates(
	ctx context.Context,
	onlySite string,
	abortedSites map[string]string,
) (createdTasks int, backlogBySub map[string]int, totalBacklog int, siteHalts map[string]string, result error) {
	m.mu.Lock()
	subs, err := m.listSubsOnlyLocked()
	hasEnqueuers := len(m.autoCacheEnqueuers) > 0
	preAdopt := m.preAutoCacheAdopt
	dl := m.dl
	globalAutoCacheScope := m.subSettings.AutoCacheScope
	gate := m.autoCacheGate
	m.mu.Unlock()
	backlogBySub = make(map[string]int)
	if err != nil {
		return 0, backlogBySub, 0, nil, err
	}
	if dl == nil && !hasEnqueuers {
		return 0, backlogBySub, 0, nil, nil
	}

	type candidate struct {
		subID    string
		site     string
		uid      string
		dynID    string
		pubTs    int64
		typ      string
		snapshot string
	}
	var allCandidates []candidate

	for _, s := range subs {
		sinceUnix := int64(0)
		typeAllowed := make(map[string]bool, len(s.Rules.AutoCache.Types))
		legacy := !s.Rules.AutoCache.Enabled
		if legacy {
			effective := s.AutoCache
			if effective == "inherit" || effective == "" {
				effective = globalAutoCacheScope
			}
			if effective == "none" || effective == "" {
				continue
			}
			if effective == "video" || effective == "both" {
				typeAllowed["video"] = true
			}
			if effective == "dynamic" || effective == "both" {
				for _, typ := range []string{"video", "draw", "word", "forward"} {
					typeAllowed[typ] = true
				}
			}
		} else {
			sinceTime, err := time.Parse(time.RFC3339, s.Rules.AutoCache.Since)
			if err != nil {
				continue
			}
			sinceUnix = sinceTime.Unix()
			for _, typ := range s.Rules.AutoCache.Types {
				typeAllowed[strings.ToLower(strings.TrimSpace(typ))] = true
			}
		}

		for _, acc := range s.Accounts {
			accSite := normalizeLegacyAccountSite(acc.Site)
			if !site.ID(accSite).Valid() {
				continue
			}
			if onlySite != "" && accSite != onlySite {
				continue
			}
			if abortedSites != nil && abortedSites[accSite] != "" {
				continue
			}
			m.mu.Lock()
			rows, qErr := m.updatesDB.Query(`
				SELECT dyn_id, pub_ts, type, snapshot
				FROM update_item
				WHERE site = ? AND uid = ? AND pub_ts >= ? AND auto_task_id = '' AND baseline_snapshot = 0
				ORDER BY pub_ts ASC, dyn_id ASC
			`, accSite, acc.UID, sinceUnix)
			if qErr == nil {
				for rows.Next() {
					var dynID, typ, snap string
					var pubTs int64
					if err := rows.Scan(&dynID, &pubTs, &typ, &snap); err == nil {
						if matchesAutoCacheRule(accSite, typ, snap, typeAllowed) {
							allCandidates = append(allCandidates, candidate{
								subID:    s.SubID,
								site:     accSite,
								uid:      acc.UID,
								dynID:    dynID,
								pubTs:    pubTs,
								typ:      typ,
								snapshot: snap,
							})
						}
					}
				}
				if rErr := rows.Err(); rErr != nil {
					qErr = rErr
				}
				_ = rows.Close()
			}
			m.mu.Unlock()
			if qErr != nil {
				return createdTasks, backlogBySub, totalBacklog, siteHalts, qErr
			}
		}
	}

	sort.SliceStable(allCandidates, func(i, j int) bool {
		if allCandidates[i].pubTs != allCandidates[j].pubTs {
			return allCandidates[i].pubTs < allCandidates[j].pubTs
		}
		return allCandidates[i].dynID < allCandidates[j].dynID
	})

	haltedSites := make(map[string]string, len(abortedSites))
	for k, v := range abortedSites {
		if v != "" {
			haltedSites[k] = v
		}
	}
	siteHalts = make(map[string]string)
	createdBySite := make(map[string]int, 4)
	gateClosed := gate != nil && gate() != nil

	handleEnqueueErr := func(c candidate, enqErr error) error {
		if enqErr == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		kind := site.KindOf(enqErr)
		switch kind {
		case site.ErrKindRiskControl, site.ErrKindRateLimited, site.ErrKindAuthRequired, site.ErrKindQuota, site.ErrKindBackoff:
			// INV-10: halt automatic caching for this site immediately. Only
			// circuit-breaker / auth stops persist automatic stop state (quota
			// exhaustion, existing backoff, and local proactive single-op
			// rate limits must not escalate site-wide backoff).
			if haltedSites[c.site] == "" {
				haltedSites[c.site] = kind
				siteHalts[c.site] = kind
				if abortedSites != nil && abortedSites[c.site] == "" {
					abortedSites[c.site] = kind
				}
				if (kind == site.ErrKindRiskControl || kind == site.ErrKindRateLimited || kind == site.ErrKindAuthRequired) && !IsLocalRateLimitError(enqErr) {
					m.RecordSiteAutomaticStopForUntil(c.site, "auto", kind, extractRateLimitResetAt(enqErr))
				}
			}
			backlogBySub[c.subID]++
			totalBacklog++
		case site.ErrKindSchemaChanged:
			if c.site == string(site.X) && haltedSites[c.site] == "" {
				haltedSites[c.site] = kind
				siteHalts[c.site] = kind
				if abortedSites != nil && abortedSites[c.site] == "" {
					abortedSites[c.site] = kind
				}
				m.RecordSiteAutomaticStopFor(c.site, "auto", kind)
			}
			backlogBySub[c.subID]++
			totalBacklog++
		case site.ErrKindUnavailable:
			if IsTransientUnavailableError(enqErr) {
				// Transiently unavailable (e.g. newly published work still under review):
				// leave auto_task_id empty in backlog so later rounds retry cleanly.
				backlogBySub[c.subID]++
				totalBacklog++
				return nil
			}
			// Permanently unavailable item: mark so it is not retried forever.
			return m.setUpdateItemTaskID(c.site, c.uid, c.dynID, "unavailable")
		case site.ErrKindForbidden:
			// Access-restricted item (e.g. unpurchased Bilibili upower-exclusive video/dynamic):
			// record skip so automatic caching does not retry repeatedly.
			return m.setUpdateItemTaskID(c.site, c.uid, c.dynID, "forbidden")
		default:
			backlogBySub[c.subID]++
			totalBacklog++
		}
		return nil
	}

	for _, c := range allCandidates {
		if err := ctx.Err(); err != nil {
			return createdTasks, backlogBySub, totalBacklog, siteHalts, err
		}
		if cachedKey := m.findCachedLibraryKey(c.site, c.dynID); cachedKey != "" {
			if err := m.setUpdateItemTaskID(c.site, c.uid, c.dynID, "cached:"+cachedKey); err != nil {
				return createdTasks, backlogBySub, totalBacklog, siteHalts, err
			}
			continue
		}
		if excluded, exErr := m.isUpdateItemCacheExcluded(c.site, c.dynID); exErr == nil && excluded {
			continue
		}

		// A closed gate (remote export folder nearly full), per-site per-round
		// 20-task cap, or a halted site defers remaining items to backlog.
		if createdBySite[c.site] >= autoCachePerSiteRoundCap || gateClosed || haltedSites[c.site] != "" {
			backlogBySub[c.subID]++
			totalBacklog++
			continue
		}

		m.mu.Lock()
		enq := m.autoCacheEnqueuers[site.ID(c.site)]
		m.mu.Unlock()

		if enq != nil {
			taskID, err := enq(ctx, UpdateItem{
				Site:     c.site,
				UID:      c.uid,
				DynID:    c.dynID,
				PubTs:    c.pubTs,
				Type:     c.typ,
				Snapshot: c.snapshot,
			})
			if err != nil {
				if hErr := handleEnqueueErr(c, err); hErr != nil {
					return createdTasks, backlogBySub, totalBacklog, siteHalts, hErr
				}
				continue
			}
			if taskID != "" {
				createdTasks++
				createdBySite[c.site]++
				if err := m.setUpdateItemTaskID(c.site, c.uid, c.dynID, taskID); err != nil {
					return createdTasks, backlogBySub, totalBacklog, siteHalts, err
				}
			}
			continue
		}

		if c.site == string(site.Bilibili) && dl != nil {
			if strings.HasPrefix(strings.ToUpper(c.dynID), "BV1") {
				if preAdopt != nil && preAdopt(ctx, c.site, "video", c.dynID) {
					continue
				}
				tasks, err := dl.EnqueueVideo(ctx, download.VideoEnqueueRequest{BVID: c.dynID, Source: "auto", ForMid: parseBiliMid(c.uid)})
				if err != nil {
					if hErr := handleEnqueueErr(c, err); hErr != nil {
						return createdTasks, backlogBySub, totalBacklog, siteHalts, hErr
					}
					continue
				}
				if len(tasks) > 0 {
					createdTasks++
					createdBySite[c.site]++
					if err := m.setUpdateItemTaskID(c.site, c.uid, c.dynID, tasks[0].TaskID); err != nil {
						return createdTasks, backlogBySub, totalBacklog, siteHalts, err
					}
				}
			} else {
				var dynItem site.DynamicItem
				var itemPtr *site.DynamicItem
				if c.snapshot != "" && json.Unmarshal([]byte(c.snapshot), &dynItem) == nil && dynItem.ID != "" {
					itemPtr = &dynItem
				}
				if itemPtr != nil && itemPtr.Blocked {
					if err := m.setUpdateItemTaskID(c.site, c.uid, c.dynID, "forbidden"); err != nil {
						return createdTasks, backlogBySub, totalBacklog, siteHalts, err
					}
					continue
				}
				if preAdopt != nil && preAdopt(ctx, c.site, "dynamic", c.dynID) {
					continue
				}
				task, err := dl.EnqueueDynamic(ctx, download.DynamicEnqueueRequest{
					DynamicID:         c.dynID,
					CacheLinkedVideos: true,
					Source:            "auto",
					Item:              itemPtr,
				})
				if err != nil {
					if hErr := handleEnqueueErr(c, err); hErr != nil {
						return createdTasks, backlogBySub, totalBacklog, siteHalts, hErr
					}
					continue
				}
				createdTasks++
				createdBySite[c.site]++
				if err := m.setUpdateItemTaskID(c.site, c.uid, c.dynID, task.TaskID); err != nil {
					return createdTasks, backlogBySub, totalBacklog, siteHalts, err
				}
			}
		}
	}

	return createdTasks, backlogBySub, totalBacklog, siteHalts, nil
}

func (m *Manager) persistAutoCacheBacklogs(backlogBySub map[string]int) error {
	m.mu.Lock()
	current, listErr := m.listSubsOnlyLocked()
	if listErr != nil {
		m.mu.Unlock()
		return listErr
	}
	backlogChanged := false
	for i := range current {
		want := backlogBySub[current[i].SubID]
		if current[i].AutoCacheBacklog != want {
			current[i].AutoCacheBacklog = want
			backlogChanged = true
			if err := m.upsertRowLocked(current[i]); err != nil {
				m.mu.Unlock()
				return err
			}
		}
	}
	var writeErr error
	if backlogChanged {
		writeErr = m.writeSubscriptionsToDiskLocked()
	}
	m.mu.Unlock()
	return writeErr
}

func (m *Manager) findCachedLibraryKey(siteName, dynID string) string {
	if m.lib == nil {
		return ""
	}
	var keys []string
	switch normalizeSchedulerSite(siteName) {
	case string(site.Bilibili):
		keys = []string{"bilibili:dynamic:" + dynID, "bilibili:video:" + dynID, dynID}
	case string(site.Douyin):
		keys = []string{"douyin:video:" + dynID, "douyin:dynamic:" + dynID}
	case string(site.Weibo):
		keys = []string{"weibo:dynamic:" + dynID, "weibo:video:" + dynID}
	case string(site.X):
		keys = []string{"x:dynamic:" + dynID}
	default:
		return ""
	}
	for _, k := range keys {
		if _, ok, _ := m.lib.GetItem(k); ok {
			return k
		}
	}
	return ""
}

// matchesAutoCacheRule checks whether an update_item row matches the
// subscription's enabled auto-cache capability types. For X quote posts
// (IsQuote && !IsRetweet, DEC-091), both the post's own content type
// ("video"/"draw"/"word") and "forward" (when explicitly enabled) match so
// self-quotes and regular quotes work consistently across presets and legacy rows.
func matchesAutoCacheRule(siteName, typ, snapshot string, typeAllowed map[string]bool) bool {
	if typeAllowed[typ] {
		return true
	}
	if siteName != string(site.X) || strings.TrimSpace(snapshot) == "" {
		return false
	}
	var xSnap struct {
		IsRetweet bool `json:"isRetweet"`
		IsQuote   bool `json:"isQuote"`
		Media     []struct {
			Kind string `json:"kind"`
			GIF  bool   `json:"gif"`
		} `json:"media"`
	}
	if err := json.Unmarshal([]byte(snapshot), &xSnap); err != nil {
		return false
	}
	if !xSnap.IsQuote || xSnap.IsRetweet {
		return false
	}
	if typeAllowed["forward"] {
		return true
	}
	contentType := "word"
	if len(xSnap.Media) == 1 && strings.EqualFold(strings.TrimSpace(xSnap.Media[0].Kind), "video") && !xSnap.Media[0].GIF {
		contentType = "video"
	} else if len(xSnap.Media) > 0 {
		contentType = "draw"
	}
	return typeAllowed[contentType]
}

// ResetUnavailableSiteUpdateItems clears the terminal "unavailable" auto_task_id
// stamp on non-baseline update_item rows for siteID belonging to subscriptions
// with auto-cache enabled, skipping items already cached, present in
// cache_exclusions, or listed in skipDynIDs. This allows a one-time stock
// recovery pass to re-evaluate previously unavailable items on the regular
// rate-limited subscription auto-cache schedule without making network requests
// or bypassing per-round caps.
func (m *Manager) ResetUnavailableSiteUpdateItems(siteID site.ID, skipDynIDs map[string]bool) (int, error) {
	if m == nil || !siteID.Valid() {
		return 0, nil
	}
	normSite := normalizeSchedulerSite(string(siteID))
	if normSite == "" {
		return 0, nil
	}

	m.mu.Lock()
	if m.updatesDB == nil {
		m.mu.Unlock()
		return 0, nil
	}
	subs, err := m.listSubsOnlyLocked()
	globalAutoCacheScope := m.subSettings.AutoCacheScope
	m.mu.Unlock()
	if err != nil {
		return 0, err
	}

	type resetCandidate struct {
		uid   string
		dynID string
	}
	var cands []resetCandidate
	seen := make(map[string]bool)

	for _, s := range subs {
		sinceUnix := int64(0)
		typeAllowed := make(map[string]bool, len(s.Rules.AutoCache.Types))
		legacy := !s.Rules.AutoCache.Enabled
		if legacy {
			effective := s.AutoCache
			if effective == "inherit" || effective == "" {
				effective = globalAutoCacheScope
			}
			if effective == "none" || effective == "" {
				continue
			}
			if effective == "video" || effective == "both" {
				typeAllowed["video"] = true
			}
			if effective == "dynamic" || effective == "both" {
				for _, typ := range []string{"video", "draw", "word", "forward"} {
					typeAllowed[typ] = true
				}
			}
		} else {
			sinceTime, pErr := time.Parse(time.RFC3339, s.Rules.AutoCache.Since)
			if pErr != nil {
				continue
			}
			sinceUnix = sinceTime.Unix()
			for _, typ := range s.Rules.AutoCache.Types {
				typeAllowed[strings.ToLower(strings.TrimSpace(typ))] = true
			}
		}

		for _, acc := range s.Accounts {
			accSite := normalizeLegacyAccountSite(acc.Site)
			if accSite != normSite {
				continue
			}
			m.mu.Lock()
			rows, qErr := m.updatesDB.Query(`
				SELECT dyn_id, pub_ts, type, snapshot
				FROM update_item
				WHERE site = ? AND uid = ? AND pub_ts >= ? AND auto_task_id = 'unavailable' AND baseline_snapshot = 0
				ORDER BY pub_ts ASC, dyn_id ASC
			`, normSite, acc.UID, sinceUnix)
			if qErr == nil {
				for rows.Next() {
					var dynID, typ, snap string
					var pubTs int64
					if sErr := rows.Scan(&dynID, &pubTs, &typ, &snap); sErr == nil {
						if !matchesAutoCacheRule(normSite, typ, snap, typeAllowed) {
							continue
						}
						dedupe := acc.UID + "\x00" + dynID
						if !seen[dedupe] {
							seen[dedupe] = true
							cands = append(cands, resetCandidate{uid: acc.UID, dynID: dynID})
						}
					}
				}
				if rErr := rows.Err(); rErr != nil {
					qErr = rErr
				}
				_ = rows.Close()
			}
			m.mu.Unlock()
			if qErr != nil {
				return 0, qErr
			}
		}
	}

	resetCount := 0
	for _, c := range cands {
		cleanID := strings.TrimSpace(c.dynID)
		if cleanID == "" || skipDynIDs[cleanID] {
			continue
		}
		if m.findCachedLibraryKey(normSite, cleanID) != "" {
			continue
		}
		excluded, exErr := m.isUpdateItemCacheExcluded(normSite, cleanID)
		if exErr != nil {
			return resetCount, exErr
		}
		if excluded {
			continue
		}
		m.mu.Lock()
		res, uErr := m.updatesDB.Exec(`
			UPDATE update_item
			SET auto_task_id = ''
			WHERE site = ? AND uid = ? AND dyn_id = ? AND auto_task_id = 'unavailable'
		`, normSite, c.uid, cleanID)
		m.mu.Unlock()
		if uErr != nil {
			return resetCount, uErr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			resetCount++
		}
	}
	return resetCount, nil
}

// parseBiliMid is the subscription account a video is cached for (DEC-056).
func parseBiliMid(uid string) int64 {
	mid, err := strconv.ParseInt(strings.TrimSpace(uid), 10, 64)
	if err != nil || mid <= 0 {
		return 0
	}
	return mid
}
