package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"trace.invalid/trace/internal/download"
	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/settings"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/bilibili"
	"trace.invalid/trace/internal/site/douyin"
	"trace.invalid/trace/internal/site/weibo"
	"trace.invalid/trace/internal/site/x"
)

const (
	wlIncrementalStopKnownActive = 5
	wlIncrementalMaxPagesDefault = 5
	wlIncrementalMaxPagesX       = 2
	wlFullSyncMaxPages           = 200
	wlXBookmarkWindowThreshold   = 750
	wlAutoLoopTickInterval       = time.Minute
)

// wlRemoteEntry is the normalized 4-site bookmark/favorite item produced by
// read-only list fetchers (including remote tombstone placeholders).
type wlRemoteEntry struct {
	ItemKey              string
	Site                 string
	Kind                 string // "video" or "dynamic"
	RawID                string
	AltID                string // Bilibili numeric aid for dual-key tombstone match
	AuthorUID            string
	AuthorName           string
	AuthorUniqueID       string
	AuthorFace           string // memory-only avatar hint; never persisted to watchlater.db
	Title                string
	CanonicalURL         string
	MediaKind            string
	BookmarkedAt         int64
	PubTs                int64
	DurationSec          int
	TombstoneRemoteState string // "", WatchLaterRemoteUpstreamDeleted, WatchLaterRemoteUpstreamUnavailable
	DouyinWork           *douyin.WorkDetail
	WeiboPost            *weibo.Post
	XPost                *x.Post
}

type wlRemotePage struct {
	Entries    []wlRemoteEntry
	NextCursor string
	HasMore    bool
	Total      int
}

func (rt *watchLaterRuntime) runAutoSyncLoop(ctx context.Context) {
	rt.repairQueue(ctx)
	ticker := time.NewTicker(wlAutoLoopTickInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			rt.runAutoSyncTick(ctx)
		case <-rt.wakeAutoSync:
			rt.runAutoSyncTick(ctx)
		}
	}
}

func (rt *watchLaterRuntime) runAutoSyncTick(ctx context.Context) {
	if rt == nil || rt.b == nil || rt.b.settings == nil || rt.store == nil {
		return
	}
	cfg := rt.b.settings.Get()
	if !cfg.WatchLater.Enabled {
		return
	}
	rt.repairQueue(ctx)
	now := rt.clock.Now().UTC()
	for _, sid := range site.All() {
		if ctx.Err() != nil {
			return
		}
		siteName := string(sid)
		if !cfg.WatchLater.SiteEnabled(siteName) {
			continue
		}
		if rt.isPrimaryWorkBusyForSite(sid) {
			continue
		}
		if rt.b.requireSiteLogin(sid) != nil {
			continue
		}
		intervalMin := cfg.WatchLater.AutoSyncIntervalMin
		if sid == site.X {
			intervalMin = cfg.WatchLater.XAutoSyncIntervalMin
		}
		if intervalMin <= 0 {
			intervalMin = 60
		}
		st, err := rt.store.GetSyncState(siteName)
		if err != nil {
			continue
		}
		if st.LastIncrementalAt != "" {
			if lastAt, pErr := time.Parse(time.RFC3339, st.LastIncrementalAt); pErr == nil {
				if now.Sub(lastAt) < time.Duration(intervalMin)*time.Minute {
					continue
				}
			}
		}
		if allowed, reason := rt.canDispatch(sid); !allowed {
			st.Status = reason
			_ = rt.store.SaveSyncState(st)
			continue
		}
		_, _ = rt.syncSite(ctx, sid, false, true)
		if rt.b.events != nil {
			rt.b.events.PublishSite(EventWatchLaterUpdated, siteName, "sync_finished")
		}
	}
}

// SyncWatchLaterNow runs an explicit user-triggered Watch-Later sync across
// siteID ("", "all", or one specific site). When full == true ("同步最新状态"),
// it performs Complete-Sync-Gate reconciliation and enqueues disappeared items
// into the dedicated paced background verification task.
func (b *Backend) SyncWatchLaterNow(ctx context.Context, siteID string, full bool) (WatchLaterSyncResult, error) {
	rt, err := b.requireWatchLater()
	if err != nil {
		return WatchLaterSyncResult{}, err
	}
	if err := b.requireAnyLogin(); err != nil {
		return WatchLaterSyncResult{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	var targetSites []site.ID
	cleanSite := strings.ToLower(strings.TrimSpace(siteID))
	if cleanSite == "" || cleanSite == "all" {
		for _, sid := range site.All() {
			if b.requireSiteLogin(sid) == nil {
				targetSites = append(targetSites, sid)
			}
		}
		if len(targetSites) == 0 {
			return WatchLaterSyncResult{}, &site.Error{Kind: site.ErrKindAuthRequired, Message: "请先登录至少一个站点"}
		}
	} else {
		sid, sErr := normalizeSiteID(cleanSite)
		if sErr != nil {
			return WatchLaterSyncResult{}, sErr
		}
		if err := b.requireSiteLogin(sid); err != nil {
			return WatchLaterSyncResult{}, err
		}
		targetSites = []site.ID{sid}
	}

	var out WatchLaterSyncResult
	var verifyCandidates []WatchLaterItemDTO
	for _, sid := range targetSites {
		if ctx.Err() != nil {
			break
		}
		siteRes, disappeared := rt.syncSite(ctx, sid, full, false)
		out.Sites = append(out.Sites, siteRes)
		out.TotalNew += siteRes.NewCount
		out.TotalTombstones += siteRes.TombstoneDeletedCount + siteRes.TombstoneUnavailableCount
		verifyCandidates = append(verifyCandidates, disappeared...)
	}

	if full && len(verifyCandidates) > 0 {
		keys := make([]string, 0, len(verifyCandidates))
		for _, it := range verifyCandidates {
			keys = append(keys, it.ItemKey)
		}
		verifyScope := cleanSite
		if verifyScope == "" {
			verifyScope = "all"
		}
		vst, vErr := rt.startVerifyForItems(verifyScope, verifyCandidates)
		if vErr == nil {
			out.TotalQueuedVerify = len(keys)
			out.VerifyTask = &vst
		}
	}

	if b.events != nil {
		b.events.Publish(EventWatchLaterUpdated, "sync_finished")
	}
	return out, nil
}

// syncSite runs either incremental (full=false) or full-reconciliation (full=true)
// read-only sync for one site. Returns per-site summary and any newly disappeared
// items that should be queued for paced verification.
func (rt *watchLaterRuntime) syncSite(
	ctx context.Context,
	sid site.ID,
	full bool,
	automatic bool,
) (WatchLaterSyncSiteResult, []WatchLaterItemDTO) {
	siteName := string(sid)
	res := WatchLaterSyncSiteResult{
		Site: siteName,
		Full: full,
	}
	if !rt.tryMarkSyncing(siteName) {
		res.Error = "该站点正在同步中"
		return res, nil
	}
	defer rt.unmarkSyncing(siteName)

	syncState, _ := rt.store.GetSyncState(siteName)
	syncState.Site = siteName
	syncState.Status = WatchLaterSyncSyncing
	syncState.LastError = ""
	_ = rt.store.SaveSyncState(syncState)

	reqCtx := ctx
	if automatic {
		reqCtx = site.WithAutomaticRequests(ctx, "watchlater")
	} else {
		reqCtx = site.WithManualTask(ctx)
	}

	// Prepare site-specific session state (e.g. Bilibili default favorites folder ID, Weibo/X seen sets).
	var (
		biliDefaultFolderID string
		weiboSelfUID        string
		seenRemoteSet       = make(map[string]bool)
	)
	switch sid {
	case site.Bilibili:
		if automatic {
			if allowed, reason := rt.canDispatch(sid); !allowed {
				syncState.Status = reason
				_ = rt.store.SaveSyncState(syncState)
				res.Error = "等待站点额度或退避恢复"
				return res, nil
			}
		}
		folderID, fErr := rt.resolveBilibiliDefaultFavFolder(reqCtx)
		if fErr != nil {
			if !automatic {
				fErr = rt.b.finishManualSiteRequest(ctx, sid, fErr)
			}
			res.Error = sanitizeWatchLaterError(fErr.Error())
			syncState.Status = syncStatusForError(fErr)
			syncState.LastError = res.Error
			_ = rt.store.SaveSyncState(syncState)
			return res, nil
		}
		if folderID == "" {
			// Account has no default favorites folder at all -> empty list.
			nowStr := rt.clock.Now().UTC().Format(time.RFC3339)
			syncState.Status = WatchLaterSyncOK
			syncState.LastError = ""
			syncState.LastSeenCount = 0
			syncState.LastNewCount = 0
			syncState.LastIncrementalAt = nowStr
			if full {
				syncState.LastFullSyncAt = nowStr
			}
			_ = rt.store.SaveSyncState(syncState)
			return res, nil
		}
		biliDefaultFolderID = folderID
	case site.Weibo:
		if rt.b.weiboCred != nil {
			weiboSelfUID = strings.TrimSpace(rt.b.weiboCred.Status().UID)
		}
		if weiboSelfUID == "" {
			res.Error = "缺少登录账号的微博 UID，请重新登录微博"
			syncState.Status = WatchLaterSyncError
			syncState.LastError = res.Error
			_ = rt.store.SaveSyncState(syncState)
			return res, nil
		}
	}

	maxPages := wlFullSyncMaxPages
	if !full {
		maxPages = wlIncrementalMaxPagesDefault
		if sid == site.X {
			maxPages = wlIncrementalMaxPagesX
		}
	}

	var (
		cursor                 string
		pageNo                 = 1
		consecutiveKnownActive = 0
		seenKeys               = make(map[string]bool)
		seenAltIDs             = make(map[string]bool)
		tombstoneMatchedKeys   = make(map[string]bool)
		oldestSeenBookmarkedAt int64
		oldestSeenPubTs        int64
		hitPageCap             bool
		hadError               bool
		lastHasMore            bool
	)

	for {
		if reqCtx.Err() != nil {
			hadError = true
			res.Error = "同步已取消"
			break
		}
		if automatic {
			if rt.isPrimaryWorkBusyForSite(sid) {
				hadError = true
				res.Error = "本站点主任务忙碌，已暂停自动同步"
				break
			}
			if allowed, reason := rt.canDispatch(sid); !allowed {
				hadError = true
				syncState.Status = reason
				res.Error = "等待站点额度或退避恢复"
				break
			}
		}

		page, pErr := rt.fetchWatchLaterPage(reqCtx, sid, biliDefaultFolderID, weiboSelfUID, pageNo, cursor, seenRemoteSet)
		if pErr != nil {
			if !automatic {
				pErr = rt.b.finishManualSiteRequest(ctx, sid, pErr)
			}
			hadError = true
			res.Error = sanitizeWatchLaterError(pErr.Error())
			syncState.Status = syncStatusForError(pErr)
			syncState.LastError = res.Error
			break
		}
		if !automatic && pageNo == 1 {
			_ = rt.b.finishManualSiteRequest(ctx, sid, nil)
		}

		res.PagesFetched++
		lastHasMore = page.HasMore

		for _, entry := range page.Entries {
			// Case 1: Remote list directly returned a tombstone -> 0 extra API calls!
			if entry.TombstoneRemoteState != "" {
				matchedKey := rt.applyRemoteTombstone(sid, entry)
				if matchedKey != "" {
					tombstoneMatchedKeys[matchedKey] = true
				}
				if entry.ItemKey != "" {
					tombstoneMatchedKeys[entry.ItemKey] = true
				}
				if entry.AltID != "" {
					seenAltIDs[entry.AltID] = true
				}
				if entry.TombstoneRemoteState == WatchLaterRemoteUpstreamDeleted {
					res.TombstoneDeletedCount++
				} else {
					res.TombstoneUnavailableCount++
				}
				continue
			}

			if entry.ItemKey == "" {
				continue
			}
			if seenKeys[entry.ItemKey] {
				continue
			}
			seenKeys[entry.ItemKey] = true
			if entry.AltID != "" {
				seenAltIDs[entry.AltID] = true
			}
			res.SeenCount++

			if entry.BookmarkedAt > 0 && (oldestSeenBookmarkedAt == 0 || entry.BookmarkedAt < oldestSeenBookmarkedAt) {
				oldestSeenBookmarkedAt = entry.BookmarkedAt
			}
			if entry.PubTs > 0 && (oldestSeenPubTs == 0 || entry.PubTs < oldestSeenPubTs) {
				oldestSeenPubTs = entry.PubTs
			}

			// Check if already known active for incremental early-stop.
			prevItem, existed, _ := rt.store.GetItem(entry.ItemKey)
			if existed && prevItem.TaskAction != WatchLaterRetryOnSync && prevItem.RemoteState == WatchLaterRemoteActive &&
				prevItem.InboxState != WatchLaterInboxDismissed && prevItem.InboxState != WatchLaterInboxPromoted {
				consecutiveKnownActive++
			} else {
				consecutiveKnownActive = 0
			}

			// Cache author avatar locally (memory-only URL, never stored in watchlater.db).
			if entry.AuthorUID != "" && entry.AuthorFace != "" {
				rt.b.rememberAccountAvatar(siteName, entry.AuthorUID, entry.AuthorFace)
			}

			// Bidirectional dedup (Scenario A): if complete in main Media Library, zero download!
			cacheState := WatchLaterCacheQueued
			libRefKey := ""
			coverRel := ""
			if rt.b.lib != nil {
				if libMeta, hasLib, lErr := rt.b.lib.GetItemMetaOnly(entry.ItemKey); lErr == nil && hasLib && libMeta.Status == "complete" {
					cacheState = WatchLaterCacheLibraryRef
					libRefKey = libMeta.ItemKey
					coverRel = extractWatchLaterCoverRel(libMeta)
					res.LibraryRefDedupCount++
				}
			}

			// Populate in-memory work/post plan caches so wlDL reuses payloads with 0 extra API calls!
			if entry.DouyinWork != nil && rt.b.douyinWorkCache != nil {
				rt.b.douyinWorkCache.put(entry.DouyinWork, rt.b.preferredDouyinCodec())
			}
			if entry.WeiboPost != nil && rt.b.weiboPostCache != nil {
				rt.b.weiboPostCache.put(entry.WeiboPost, rt.b.preferredWeiboCodec(), rt.b.currentWeiboMaxResolution(), rt.b.weiboRemoveWatermarkEnabled())
			}
			if entry.XPost != nil && rt.b.xPostCache != nil {
				rt.b.xPostCache.put(entry.XPost, false)
			}

			upserted, isNew, uErr := rt.store.UpsertDiscovered(WatchLaterItemDTO{
				ItemKey:        entry.ItemKey,
				Site:           entry.Site,
				Kind:           entry.Kind,
				RawID:          entry.RawID,
				AltID:          entry.AltID,
				AuthorUID:      entry.AuthorUID,
				AuthorName:     entry.AuthorName,
				AuthorUniqueID: entry.AuthorUniqueID,
				Title:          entry.Title,
				CanonicalURL:   entry.CanonicalURL,
				MediaKind:      entry.MediaKind,
				CoverRel:       coverRel,
				BookmarkedAt:   entry.BookmarkedAt,
				PubTs:          entry.PubTs,
				DurationSec:    entry.DurationSec,
				InboxState:     WatchLaterInboxUnread,
				CacheState:     cacheState,
				RemoteState:    WatchLaterRemoteActive,
				LibraryRefKey:  libRefKey,
			})
			if uErr != nil {
				rt.b.logError("watchlater save discovered bookmark", uErr)
				hadError = true
				res.Error = "保存收藏失败"
				continue
			}
			if isNew {
				res.NewCount++
			}

			// Auto-enqueue active bookmarks against the shared site budget.
			needsCache := upserted.CacheState == WatchLaterCacheQueued || upserted.TaskAction == WatchLaterRetryOnSync
			if needsCache && upserted.TaskAction != WatchLaterIgnored && upserted.LibraryRefKey == "" {
				if allowed, _ := rt.canDispatch(sid); allowed {
					// Always use non-manual Watch-Later automatic context for auto-enqueued cache tasks
					// so enqueue-time lookups and downloads charge the same site budget.
					enqCtx := site.WithAutomaticRequests(ctx, "watchlater")
					if rt.enqueueDiscovered(enqCtx, upserted, entry) {
						res.AutoEnqueuedCount++
					}
				}
			}
		}

		// Process every bookmark already returned before stopping pagination.
		if !full && consecutiveKnownActive >= wlIncrementalStopKnownActive {
			res.StoppedEarly = true
			break
		}
		if !page.HasMore {
			break
		}
		if pageNo >= maxPages {
			hitPageCap = true
			break
		}
		if sid == site.Douyin || sid == site.X {
			if strings.TrimSpace(page.NextCursor) == "" || page.NextCursor == cursor {
				break
			}
			cursor = page.NextCursor
		}
		pageNo++
	}

	nowStr := rt.clock.Now().UTC().Format(time.RFC3339)
	if hadError {
		if syncState.Status == WatchLaterSyncSyncing || syncState.Status == "" {
			syncState.Status = WatchLaterSyncError
		}
		_ = rt.store.SaveSyncState(syncState)
		return res, nil
	}

	syncState.LastIncrementalAt = nowStr
	syncState.LastSeenCount = res.SeenCount
	syncState.LastNewCount = res.NewCount
	syncState.Status = WatchLaterSyncOK
	syncState.LastError = ""

	var disappearedForVerify []WatchLaterItemDTO

	// Complete-Sync Gate (strictly required before classifying any disappeared item!).
	if full && !lastHasMore && !hitPageCap && reqCtx.Err() == nil {
		prevItems, lErr := rt.store.ListActiveRemoteItemsBySite(siteName)
		if lErr == nil {
			prevActiveCount := 0
			for _, it := range prevItems {
				if it.RemoteState == WatchLaterRemoteActive || it.RemoteState == WatchLaterRemoteMissingUnconfirmed {
					prevActiveCount++
				}
			}
			// Non-sudden-empty guard: never treat a sudden empty list as mass removal on first occurrence.
			if prevActiveCount > 0 && res.SeenCount == 0 && len(tombstoneMatchedKeys) == 0 {
				syncState.SuddenEmptyCount++
				if syncState.SuddenEmptyCount < 2 {
					syncState.LastError = "本次同步返回空列表，为防误判暂未标记取消收藏，请再次同步确认"
					_ = rt.store.SaveSyncState(syncState)
					return res, nil
				}
			} else {
				syncState.SuddenEmptyCount = 0
			}

			res.CompleteSyncGatePassed = true
			syncState.LastFullSyncAt = nowStr

			xWindowReached := sid == site.X && res.SeenCount >= wlXBookmarkWindowThreshold
			for _, it := range prevItems {
				if seenKeys[it.ItemKey] || (it.AltID != "" && seenAltIDs[it.AltID]) {
					continue
				}
				if tombstoneMatchedKeys[it.ItemKey] {
					continue
				}
				// Already classified terminal remote states stay untouched.
				switch it.RemoteState {
				case WatchLaterRemoteUpstreamDeleted,
					WatchLaterRemoteUpstreamUnavailable,
					WatchLaterRemoteRemovedFromAccount,
					WatchLaterRemoteLocalOnly:
					continue
				}

				// Respect X ~800-item bookmark sliding window: items older than the window tail become beyond_window.
				if xWindowReached {
					olderThanWindow := false
					if it.BookmarkedAt > 0 && oldestSeenBookmarkedAt > 0 && it.BookmarkedAt < oldestSeenBookmarkedAt {
						olderThanWindow = true
					} else if it.PubTs > 0 && oldestSeenPubTs > 0 && it.PubTs < oldestSeenPubTs {
						olderThanWindow = true
					}
					if olderThanWindow {
						_, _, _ = rt.store.UpdateItem(it.ItemKey, func(cur *WatchLaterItemDTO) error {
							cur.RemoteState = WatchLaterRemoteBeyondWindow
							return nil
						})
						res.BeyondWindowCount++
						continue
					}
				}

				// Item disappeared within the reachable window -> mark missing_unconfirmed
				// and enqueue into the dedicated paced verification task!
				updatedItem, ok, uErr := rt.store.UpdateItem(it.ItemKey, func(cur *WatchLaterItemDTO) error {
					cur.MissingStrikes++
					cur.RemoteState = WatchLaterRemoteMissingUnconfirmed
					return nil
				})
				if uErr == nil && ok {
					res.DisappearedCount++
					disappearedForVerify = append(disappearedForVerify, updatedItem)
				}
			}
		}
	}

	_ = rt.store.SaveSyncState(syncState)
	return res, disappearedForVerify
}

func (rt *watchLaterRuntime) applyRemoteTombstone(sid site.ID, entry wlRemoteEntry) string {
	siteName := string(sid)
	var target WatchLaterItemDTO
	var found bool
	if entry.ItemKey != "" {
		if it, ok, err := rt.store.GetItem(entry.ItemKey); err == nil && ok {
			target, found = it, true
		}
	}
	if !found && (entry.RawID != "" || entry.AltID != "") {
		if it, ok, err := rt.store.FindItemBySiteAndID(siteName, entry.RawID, entry.AltID); err == nil && ok {
			target, found = it, true
		}
	}
	if !found {
		return ""
	}
	_, _, _ = rt.store.UpdateItem(target.ItemKey, func(cur *WatchLaterItemDTO) error {
		if cur.InboxState == WatchLaterInboxDismissed || cur.InboxState == WatchLaterInboxPromoted {
			cur.InboxState = WatchLaterInboxUnread
			cur.CacheState = WatchLaterCacheNeverCachedDead
			cur.LibraryRefKey = ""
		}
		cur.RemoteState = entry.TombstoneRemoteState
		if cur.CacheState == WatchLaterCacheQueued || cur.CacheState == WatchLaterCacheFailed {
			cur.CacheState = WatchLaterCacheNeverCachedDead
		}
		return nil
	})
	return target.ItemKey
}

func (rt *watchLaterRuntime) resolveBilibiliDefaultFavFolder(ctx context.Context) (string, error) {
	if rt.b.bili == nil || rt.b.cred == nil {
		return "", &site.Error{Site: site.Bilibili, Kind: site.ErrKindAuthRequired, Message: "请先登录哔哩哔哩"}
	}
	folders, err := rt.b.bili.FavFolders(ctx, rt.b.cred.Status().Mid)
	if err != nil {
		return "", err
	}
	if def, ok := bilibili.FindDefaultFavFolder(folders); ok {
		return def.ID, nil
	}
	return "", nil
}

func accountTombstoneToWLEntry(tb site.AccountTombstone) wlRemoteEntry {
	remoteState := WatchLaterRemoteUpstreamDeleted
	if tb.Kind == site.AccountTombstonePrivateOrUnavailable || tb.UnavailableKind == site.ErrKindForbidden {
		remoteState = WatchLaterRemoteUpstreamUnavailable
	}
	id := strings.TrimSpace(tb.ID)
	altID := strings.TrimSpace(tb.AltID)
	entry := wlRemoteEntry{
		Site:                 string(tb.Site),
		RawID:                id,
		AltID:                altID,
		Title:                tb.Reason,
		BookmarkedAt:         tb.BookmarkedAt,
		TombstoneRemoteState: remoteState,
	}
	switch tb.Site {
	case site.Bilibili:
		entry.Kind = "video"
		if strings.HasPrefix(strings.ToUpper(id), "BV1") {
			entry.ItemKey = library.CanonicalItemKey(string(site.Bilibili), "video", id)
		} else {
			// AID-only tombstone (Bilibili cleared bvid): match via alt_id in wl_items.
			entry.RawID = ""
			if altID == "" {
				entry.AltID = id
			}
		}
	case site.Douyin:
		// Douyin tombstones may correspond to either video or note (kind="dynamic");
		// leave ItemKey empty so applyRemoteTombstone matches by (site, raw_id).
		entry.Kind = "video"
	case site.Weibo:
		entry.Kind = "dynamic"
		if id != "" {
			entry.ItemKey = weibo.PostItemKey(id)
		}
	case site.X:
		entry.Kind = "dynamic"
		if id != "" {
			entry.ItemKey = x.PostItemKey(id)
		}
	}
	return entry
}

func (rt *watchLaterRuntime) fetchWatchLaterPage(
	ctx context.Context,
	sid site.ID,
	biliFolderID string,
	weiboSelfUID string,
	pageNo int,
	cursor string,
	seen map[string]bool,
) (wlRemotePage, error) {
	switch sid {
	case site.Bilibili:
		p, err := rt.b.bili.FavResources(ctx, biliFolderID, pageNo)
		if err != nil {
			return wlRemotePage{}, err
		}
		out := wlRemotePage{HasMore: p.HasMore, Total: p.Total, Entries: make([]wlRemoteEntry, 0, len(p.Items)+len(p.Tombstones))}
		for _, tb := range p.Tombstones {
			out.Entries = append(out.Entries, accountTombstoneToWLEntry(tb))
		}
		for _, f := range p.Items {
			if f.Invalid {
				// Already normalized into p.Tombstones by bilibili.FavResources; skip to avoid double-counting.
				continue
			}
			if f.Kind != bilibili.FavKindVideo || strings.TrimSpace(f.BVID) == "" {
				continue
			}
			bvid := strings.TrimSpace(f.BVID)
			altAID := strings.TrimSpace(f.ID)
			if altAID == "" && f.AID > 0 {
				altAID = midString(f.AID)
			}
			out.Entries = append(out.Entries, wlRemoteEntry{
				ItemKey:      library.CanonicalItemKey(string(site.Bilibili), "video", bvid),
				Site:         string(site.Bilibili),
				Kind:         "video",
				RawID:        bvid,
				AltID:        altAID,
				AuthorUID:    midString(f.UpperMid),
				AuthorName:   f.UpperName,
				Title:        f.Title,
				CanonicalURL: "https://www.bilibili.com/video/" + bvid,
				MediaKind:    "video",
				BookmarkedAt: f.FavAt,
				DurationSec:  f.Duration,
			})
		}
		return out, nil

	case site.Douyin:
		// Strictly Collections (aweme/listcollection), NEVER Likes (aweme/favorite).
		p, err := rt.b.douyin.Collection(ctx, cursor)
		if err != nil {
			return wlRemotePage{}, err
		}
		out := wlRemotePage{HasMore: p.HasMore, NextCursor: p.NextCursor, Entries: make([]wlRemoteEntry, 0, len(p.Works)+len(p.Tombstones))}
		for _, tb := range p.Tombstones {
			out.Entries = append(out.Entries, accountTombstoneToWLEntry(tb))
		}
		for i := range p.Works {
			w := p.Works[i]
			if strings.TrimSpace(w.ID) == "" || w.Kind == douyin.WorkKindUnsupported {
				continue
			}
			kind := "video"
			mediaKind := "video"
			if w.Kind == douyin.WorkKindNote || len(w.Pages) > 0 {
				kind = "dynamic"
				mediaKind = "image"
			}
			wCopy := w
			out.Entries = append(out.Entries, wlRemoteEntry{
				ItemKey:        library.CanonicalItemKey(string(site.Douyin), kind, w.ID),
				Site:           string(site.Douyin),
				Kind:           kind,
				RawID:          w.ID,
				AuthorUID:      w.Author.SecUID,
				AuthorName:     w.Author.Nickname,
				AuthorUniqueID: firstNonEmpty(w.Author.UniqueID, w.Author.ShortID),
				AuthorFace:     w.Author.AvatarURL,
				Title:          firstNonEmpty(w.Title, w.Desc, "抖音作品 "+w.ID),
				CanonicalURL:   firstNonEmpty(w.CanonicalURL, "https://www.douyin.com/video/"+w.ID),
				MediaKind:      mediaKind,
				PubTs:          w.CreateTime,
				DurationSec:    w.DurationSec,
				DouyinWork:     &wCopy,
			})
		}
		return out, nil

	case site.Weibo:
		// Strictly Favorites (all_fav).
		p, err := rt.b.weibo.ListFavorites(ctx, weiboSelfUID, pageNo, seen)
		if err != nil {
			return wlRemotePage{}, err
		}
		out := wlRemotePage{HasMore: p.HasMore, Total: p.Total, Entries: make([]wlRemoteEntry, 0, len(p.Posts)+len(p.Tombstones))}
		for _, tb := range p.Tombstones {
			out.Entries = append(out.Entries, accountTombstoneToWLEntry(tb))
		}
		for i := range p.Posts {
			post := p.Posts[i]
			mid := strings.TrimSpace(post.Mid)
			if mid == "" {
				continue
			}
			itemKey := weibo.PostItemKey(mid)
			if post.Unavailable {
				out.Entries = append(out.Entries, wlRemoteEntry{
					ItemKey:              itemKey,
					Site:                 string(site.Weibo),
					Kind:                 "dynamic",
					RawID:                mid,
					Title:                post.UnavailableReason,
					TombstoneRemoteState: classifyWeiboUnavailableReason(post.UnavailableReason),
				})
				continue
			}
			pCopy := post
			mediaKind := "text"
			imgs, vid := post.EffectiveMedia()
			switch {
			case vid != nil && len(imgs) > 0:
				mediaKind = "mixed"
			case vid != nil:
				mediaKind = "video"
			case len(imgs) > 0:
				mediaKind = "image"
			}
			dur := 0
			if vid != nil && vid.DurationSec > 0 {
				dur = vid.DurationSec
			}
			title := firstLine(firstNonEmpty(post.Text, "微博 "+mid))
			out.Entries = append(out.Entries, wlRemoteEntry{
				ItemKey:      itemKey,
				Site:         string(site.Weibo),
				Kind:         "dynamic",
				RawID:        mid,
				AltID:        strings.TrimSpace(post.MblogID),
				AuthorUID:    post.Author.UID,
				AuthorName:   post.Author.ScreenName,
				AuthorFace:   post.Author.AvatarURL,
				Title:        title,
				CanonicalURL: firstNonEmpty(post.CanonicalURL, "https://weibo.com/detail/"+mid),
				MediaKind:    mediaKind,
				PubTs:        post.CreatedAt,
				DurationSec:  dur,
				WeiboPost:    &pCopy,
			})
		}
		return out, nil

	case site.X:
		// Strictly Bookmarks sub-tab (ListBookmarks), NEVER Likes/Videos/Articles.
		p, err := rt.b.x.ListBookmarks(ctx, cursor, seen)
		if err != nil {
			return wlRemotePage{}, err
		}
		out := wlRemotePage{
			HasMore:    p.HasMore && strings.TrimSpace(p.NextCursor) != "",
			NextCursor: p.NextCursor,
			Entries:    make([]wlRemoteEntry, 0, len(p.Posts)+len(p.Tombstones)),
		}
		for _, tb := range p.Tombstones {
			out.Entries = append(out.Entries, accountTombstoneToWLEntry(tb))
		}
		for i := range p.Posts {
			post := p.Posts[i]
			id := strings.TrimSpace(post.ID)
			if id == "" {
				continue
			}
			itemKey := x.PostItemKey(id)
			if post.Unavailable {
				out.Entries = append(out.Entries, wlRemoteEntry{
					ItemKey:              itemKey,
					Site:                 string(site.X),
					Kind:                 "dynamic",
					RawID:                id,
					Title:                post.UnavailableReason,
					TombstoneRemoteState: classifyXUnavailableReason(post.UnavailableReason),
				})
				continue
			}
			pCopy := post
			mediaKind := inferXPostMediaKind(&post)
			dur := inferXPostDurationSec(&post)
			title := firstLine(firstNonEmpty(post.Text, "X 帖子 "+id))
			if post.Article != nil && strings.TrimSpace(post.Article.Title) != "" {
				title = post.Article.Title
			}
			out.Entries = append(out.Entries, wlRemoteEntry{
				ItemKey:        itemKey,
				Site:           string(site.X),
				Kind:           "dynamic",
				RawID:          id,
				AuthorUID:      post.Author.RestID,
				AuthorName:     firstNonEmpty(post.Author.Name, post.Author.ScreenName, post.Author.RestID),
				AuthorUniqueID: post.Author.ScreenName,
				AuthorFace:     post.Author.AvatarURL,
				Title:          title,
				CanonicalURL:   firstNonEmpty(post.CanonicalURL, "https://x.com/i/web/status/"+id),
				MediaKind:      mediaKind,
				PubTs:          post.CreatedAt,
				DurationSec:    dur,
				XPost:          &pCopy,
			})
		}
		return out, nil

	default:
		return wlRemotePage{}, &site.Error{Site: sid, Kind: site.ErrKindBadRequest, Message: "不支持的站点"}
	}
}

func inferXPostMediaKind(post *x.Post) string {
	if post == nil {
		return "text"
	}
	if post.Article != nil && post.Article.HasFullContent() {
		return "article"
	}
	hasVid := false
	hasImg := false
	checkMedia := func(items []x.MediaItem) {
		for _, m := range items {
			switch m.Kind {
			case x.MediaKindVideo, x.MediaKindGIF:
				hasVid = true
			case x.MediaKindPhoto:
				hasImg = true
			}
		}
	}
	checkMedia(post.Media)
	if post.Retweeted != nil {
		checkMedia(post.Retweeted.Media)
	}
	if post.Quoted != nil {
		checkMedia(post.Quoted.Media)
	}
	switch {
	case hasVid && hasImg:
		return "mixed"
	case hasVid:
		return "video"
	case hasImg:
		return "image"
	default:
		return "text"
	}
}

func inferXPostDurationSec(post *x.Post) int {
	if post == nil {
		return 0
	}
	for _, m := range post.Media {
		if m.DurationMS > 0 {
			return int(m.DurationMS / 1000)
		}
	}
	if post.Retweeted != nil {
		for _, m := range post.Retweeted.Media {
			if m.DurationMS > 0 {
				return int(m.DurationMS / 1000)
			}
		}
	}
	return 0
}

func classifyWeiboUnavailableReason(reason string) string {
	r := strings.ToLower(strings.TrimSpace(reason))
	if strings.Contains(r, "删除") || strings.Contains(r, "不存在") || strings.Contains(r, "deleted") {
		return WatchLaterRemoteUpstreamDeleted
	}
	if strings.Contains(r, "半年") || strings.Contains(r, "仅展示") || strings.Contains(r, "权限") || strings.Contains(r, "私密") || strings.Contains(r, "可见") || strings.Contains(r, "不可见") {
		return WatchLaterRemoteUpstreamUnavailable
	}
	return WatchLaterRemoteUpstreamDeleted
}

func classifyXUnavailableReason(reason string) string {
	r := strings.ToLower(strings.TrimSpace(reason))
	if strings.Contains(r, "protected") || strings.Contains(r, "私密") || strings.Contains(r, "受保护") ||
		strings.Contains(r, "权限") || strings.Contains(r, "suspended") || strings.Contains(r, "封禁") ||
		strings.Contains(r, "blocked") || strings.Contains(r, "拉黑") || strings.Contains(r, "不可见") {
		return WatchLaterRemoteUpstreamUnavailable
	}
	return WatchLaterRemoteUpstreamDeleted
}

func syncStatusForError(err error) string {
	switch site.KindOf(err) {
	case site.ErrKindQuota:
		return WatchLaterSyncPausedQuota
	case site.ErrKindBackoff, site.ErrKindRateLimited, site.ErrKindRiskControl:
		return WatchLaterSyncPausedBackoff
	default:
		return WatchLaterSyncError
	}
}

// The snapshot and the repair loop share the same dispatch checks. Only the
// loop claims the site, and the actual API call charges the shared quota.
func (rt *watchLaterRuntime) queueWaitReason(cfg settings.WatchLaterSettings, sid site.ID) string {
	switch {
	case !cfg.Enabled || !cfg.SiteEnabled(string(sid)):
		return "同步已关闭"
	case rt.b.isCacheMigrationRunning():
		return "目录迁移中"
	case rt.isPrimaryWorkBusyForSite(sid):
		return "等待直播录制结束"
	case rt.b.requireSiteLogin(sid) != nil:
		return "等待登录"
	}
	if ok, reason := rt.canDispatch(sid); !ok {
		if reason == WatchLaterSyncPausedBackoff {
			return "等待站点退避结束"
		}
		return "等待共享额度恢复"
	}
	rt.syncMu.Lock()
	defer rt.syncMu.Unlock()
	if rt.syncing[string(sid)] {
		return "站点同步中"
	}
	return ""
}

// Recover one missing task per site per tick. Prefer untried items, then
// rotate failures oldest first, so a bad bookmark cannot starve its peers.
func (rt *watchLaterRuntime) repairQueue(ctx context.Context) {
	if rt.dl == nil {
		return
	}
	snap, err := rt.b.ListWatchLaterTasks(ctx)
	if err != nil {
		if ctx.Err() == nil {
			rt.b.logError("watchlater queue snapshot", err)
		}
		return
	}
	pending := make(map[string]int)
	next := make(map[string]WatchLaterTaskEntry)
	for _, e := range snap.Active {
		if e.TaskID != "" || e.Source != "auto" {
			continue
		}
		pending[e.Site]++
		prev, ok := next[e.Site]
		if !ok || repairBefore(e, prev) {
			next[e.Site] = e
		}
	}
	current := make(map[string]string)
	for _, id := range site.All() {
		name := string(id)
		entry, ok := next[name]
		if !ok || ctx.Err() != nil {
			continue
		}
		reason := entry.PhaseHint
		if reason == "" {
			if rt.tryMarkSyncing(name) {
				reason = rt.repairEntry(ctx, entry)
				rt.unmarkSyncing(name)
			} else {
				reason = "站点同步中"
			}
		}
		current[name] = fmt.Sprintf("pending=%d reason=%s", pending[name], reason)
		if current[name] != rt.lastRepair[name] {
			rt.b.logInfo("[watchlater] queue site=" + name + " " + current[name])
		}
	}
	rt.lastRepair = current
}

func repairBefore(a, b WatchLaterTaskEntry) bool {
	if (a.ErrorMessage == "") != (b.ErrorMessage == "") {
		return a.ErrorMessage == ""
	}
	return a.UpdatedAt < b.UpdatedAt
}

func (rt *watchLaterRuntime) repairEntry(ctx context.Context, entry WatchLaterTaskEntry) string {
	it, found, err := rt.store.GetItem(entry.ItemKey)
	if err != nil {
		return "lookup_failed"
	}
	if !found || it.RemoteState != WatchLaterRemoteActive || it.LibraryRefKey != "" || it.InboxState == WatchLaterInboxDismissed || it.InboxState == WatchLaterInboxPromoted || (it.CacheState != WatchLaterCacheQueued && it.CacheState != WatchLaterCacheDownloading) || rt.hasActiveDownloadTaskForItem(it.ItemKey) {
		return "state_changed"
	}
	if rt.enqueueAutomatic(site.WithAutomaticRequests(ctx, "watchlater"), it, wlRemoteEntry{}) {
		return "enqueued"
	}
	return "enqueue_failed"
}

// Reuse failed task rows so a retry keeps its checkpoints and file ownership.
func (rt *watchLaterRuntime) enqueueDiscovered(ctx context.Context, it WatchLaterItemDTO, remote wlRemoteEntry) bool {
	if it.TaskAction != WatchLaterRetryOnSync {
		return rt.enqueueAutomatic(ctx, it, remote)
	}
	tasks, err := rt.dl.ListFailedOrPartialTasksBySite(site.ID(it.Site))
	if err != nil {
		rt.b.logError("watchlater list retry tasks", err)
		return false
	}
	matched, resumed := false, false
	for _, task := range tasks {
		if watchLaterTaskItemKey(task) != it.ItemKey {
			continue
		}
		matched = true
		queued, err := rt.dl.RequeueSelfHealTask(task.TaskID)
		if err != nil {
			rt.b.logError("watchlater retry on sync", err)
			continue
		}
		resumed = resumed || queued
	}
	if matched {
		return resumed
	}
	return rt.enqueueAutomatic(ctx, it, remote)
}

func (rt *watchLaterRuntime) enqueueAutomatic(ctx context.Context, item WatchLaterItemDTO, remote wlRemoteEntry) bool {
	err := rt.enqueueWatchLaterDownload(ctx, item, "auto", remote)
	if err == nil {
		return true
	}
	if ctx.Err() != nil {
		return false
	}
	// A site-wide stop does not consume the bookmark's retry. Its dispatch
	// guard will reopen when the site recovers.
	switch site.KindOf(err) {
	case site.ErrKindQuota, site.ErrKindBackoff, site.ErrKindRateLimited, site.ErrKindRiskControl, site.ErrKindAuthRequired:
		return false
	}
	rt.recordEnqueueFailure(item, "auto", err)
	return false
}

// A queued item with a previous error already had one attempt, even across
// restarts. Only transient reads get one automatic retry. A refusal to cache
// is not proof that the bookmark disappeared from the remote collection.
func (rt *watchLaterRuntime) recordEnqueueFailure(item WatchLaterItemDTO, source string, err error) WatchLaterItemDTO {
	kind := site.KindOf(err)
	retry := source == "auto" && item.CacheState == WatchLaterCacheQueued && item.LastError == "" && (kind == site.ErrKindNetwork || kind == site.ErrKindSchemaChanged)
	if source == "manual" {
		rt.b.recordManualSiteProbeFailure(site.ID(item.Site), err)
	}
	message := sanitizeWatchLaterError(err.Error())
	if retry {
		message = "缓存排队失败，等待重试：" + message
	}
	updated, found, saveErr := rt.store.UpdateItem(item.ItemKey, func(cur *WatchLaterItemDTO) error {
		if cur.CacheState != item.CacheState || cur.InboxState != item.InboxState || cur.RemoteState != item.RemoteState || cur.LastError != item.LastError || cur.TaskAction != item.TaskAction {
			return nil
		}
		cur.TaskAction = ""
		if !retry && cur.CacheState != WatchLaterCachePartial {
			cur.CacheState = WatchLaterCacheFailed
		}
		cur.LastError = message
		return nil
	})
	rt.b.logInfo(fmt.Sprintf("[watchlater] enqueue site=%s source=%s kind=%s auto_retry=%t err=%s", rt.b.sanitizeDownloadTaskLogToken("site", item.Site), source, kind, retry, rt.b.sanitizeDownloadTaskLogError(err.Error())))
	if saveErr != nil {
		rt.b.logError("watchlater save enqueue failure", saveErr)
		return item
	}
	if !found {
		return item
	}
	if rt.b.events != nil {
		rt.b.events.PublishSite(EventWatchLaterUpdated, item.Site, "enqueue-failed")
	}
	return updated
}

// enqueueWatchLaterDownload enqueues an uncached Watch-Later item into the isolated wlDL manager.
func (rt *watchLaterRuntime) enqueueWatchLaterDownload(
	ctx context.Context,
	item WatchLaterItemDTO,
	source string,
	remote wlRemoteEntry,
) error {
	if rt == nil || rt.dl == nil || rt.b == nil {
		return errWatchLaterUnavailable
	}
	sid := site.ID(item.Site)
	if err := rt.b.requireSiteLogin(sid); err != nil {
		return err
	}
	switch sid {
	case site.Bilibili:
		if item.Kind == "dynamic" {
			_, err := rt.dl.EnqueueDynamic(ctx, download.DynamicEnqueueRequest{
				DynamicID: item.RawID,
				Source:    source,
			})
			return err
		}
		_, err := rt.dl.EnqueueVideo(ctx, download.VideoEnqueueRequest{
			BVID:   item.RawID,
			Source: source,
		})
		return err

	case site.Douyin:
		var plan *download.WorkDownloadPlan
		if remote.DouyinWork != nil && canReuseDouyinWorkPlan(remote.DouyinWork) {
			if built, bErr := rt.b.buildDouyinWorkPlanFromDetail(ctx, remote.DouyinWork, rt.b.currentWorkPlanOptions()); bErr == nil {
				plan = &built
			}
		} else if rt.b.douyinWorkCache != nil {
			if cached, ok := rt.b.douyinWorkCache.get(item.RawID, rt.b.preferredDouyinCodec()); ok {
				if built, bErr := rt.b.buildDouyinWorkPlanFromDetail(ctx, cached, rt.b.currentWorkPlanOptions()); bErr == nil {
					plan = &built
				}
			}
		}
		_, err := rt.dl.EnqueueDouyinWork(ctx, download.DouyinWorkEnqueueRequest{
			AwemeID: item.RawID,
			Source:  source,
			Plan:    plan,
		})
		return err

	case site.Weibo:
		if item.Kind == "video" {
			oid := item.RawID
			if strings.HasPrefix(oid, "1034_") {
				oid = "1034:" + strings.TrimPrefix(oid, "1034_")
			}
			_, err := rt.dl.EnqueueWeiboWork(ctx, download.WeiboWorkEnqueueRequest{
				TargetID: oid,
				Kind:     "video",
				Source:   source,
			})
			return err
		}
		var plan *download.WorkDownloadPlan
		if remote.WeiboPost != nil && canReuseWeiboPostPlan(remote.WeiboPost) {
			if built, bErr := rt.b.buildWeiboWorkPlanFromPost(remote.WeiboPost); bErr == nil {
				plan = &built
			}
		} else if rt.b.weiboPostCache != nil {
			if cached, ok := rt.b.weiboPostCache.get(item.RawID, rt.b.preferredWeiboCodec(), rt.b.currentWeiboMaxResolution(), rt.b.weiboRemoveWatermarkEnabled()); ok {
				if built, bErr := rt.b.buildWeiboWorkPlanFromPost(cached); bErr == nil {
					plan = &built
				}
			}
		}
		_, err := rt.dl.EnqueueWeiboWork(ctx, download.WeiboWorkEnqueueRequest{
			TargetID: item.RawID,
			Kind:     "dynamic",
			Source:   source,
			Plan:     plan,
		})
		return err

	case site.X:
		var plan *download.WorkDownloadPlan
		if remote.XPost != nil && canReuseXPostPlan(remote.XPost, false) {
			if built, bErr := rt.b.buildXWorkPlanFromPost(remote.XPost); bErr == nil {
				plan = &built
			}
		} else if rt.b.xPostCache != nil {
			if cached, ok := rt.b.xPostCache.get(item.RawID); ok {
				if built, bErr := rt.b.buildXWorkPlanFromPost(cached); bErr == nil {
					plan = &built
				}
			}
		}
		_, err := rt.dl.EnqueueXWork(ctx, download.XWorkEnqueueRequest{
			TargetID: item.RawID,
			Source:   source,
			Plan:     plan,
		})
		return err

	default:
		return fmt.Errorf("watchlater: unsupported site %q", item.Site)
	}
}
