package ui

import "trace.invalid/trace/internal/library"

type cachedDetailDotState struct {
	state library.DotState
	found bool
}

type detailCachedItem struct {
	itemKey   string
	item      *library.ItemMetadata
	dotStatus string
	dotLabel  string
	relCover  string
}

type detailCacheOptions struct {
	// IncludeLiveState queries backend.States() (cached per cacheStateRev) so
	// active download tasks ("ring"), failed/paused states, and sign-out state
	// reflect immediately without per-frame DB/disk I/O.
	IncludeLiveState bool
	// IgnoreNoneLiveState keeps the fallback/library dot when backend.States()
	// returns "none" (used by Douyin work detail when rendering a fallback
	// CachedItem snapshot).
	IgnoreNoneLiveState bool
	// ComputeFallbackMeta computes dotStatus/dotLabel/relCover from
	// fallbackItem when the library lookup misses.
	ComputeFallbackMeta bool
	// ViewObj identifies the active detail view struct pointer (e.g.
	// *service.WeiboPostView). When it changes to a different non-nil object,
	// that itemKey's cached entry is refreshed once on open while steady-state
	// frames remain zero-I/O.
	ViewObj any
}

// snapshotLibraryDetail returns a value copy of a.CurrentLibraryDetail when set,
// isolating the current frame from interactive child callbacks (e.g. "在解析页打开"
// or author navigation) that may clear or replace a.CurrentLibraryDetail mid-frame.
func (a *App) snapshotLibraryDetail() (library.ItemMetadata, bool) {
	if a.CurrentLibraryDetail == nil {
		return library.ItemMetadata{}, false
	}
	return *a.CurrentLibraryDetail, true
}

// isSameLibraryDetail reports whether a.CurrentLibraryDetail is still non-nil
// and refers to itemKey after rendering interactive child widgets, returning a
// fresh value snapshot when it does.
func (a *App) isSameLibraryDetail(itemKey string) (library.ItemMetadata, bool) {
	if a.CurrentLibraryDetail == nil {
		return library.ItemMetadata{}, false
	}
	cur := *a.CurrentLibraryDetail
	if cur.ItemKey != itemKey {
		return library.ItemMetadata{}, false
	}
	return cur, true
}

func firstItemCoverPath(item library.ItemMetadata) string {
	for _, m := range item.Media {
		if m.Role == "cover" && m.Path != "" {
			return m.Path
		}
	}
	return ""
}

func (a *App) lookupCompactLibEntry(itemKey string) (compactLibEntry, bool) {
	if itemKey == "" {
		return compactLibEntry{}, false
	}
	if a.compactLibCache == nil || a.compactLibCacheRev != a.cacheStateRev || len(a.compactLibCache) > 600 {
		a.compactLibCache = make(map[string]compactLibEntry)
		a.compactLibCacheRev = a.cacheStateRev
	}
	if e, ok := a.compactLibCache[itemKey]; ok {
		return e, e.item != nil
	}
	if a.backend == nil {
		return compactLibEntry{}, false
	}
	var entry compactLibEntry
	if it, ok, err := a.backend.GetLibraryItem(itemKey); err == nil && ok {
		ds := library.ComputeDotState(it)
		itemCopy := it
		entry = compactLibEntry{
			dotStatus: ds.Dot,
			dotLabel:  ds.Label,
			relCover:  firstItemCoverPath(it),
			item:      &itemCopy,
		}
	}
	a.compactLibCache[itemKey] = entry
	return entry, entry.item != nil
}

func (a *App) lookupDetailDotStateCached(itemKey string) (library.DotState, bool) {
	if itemKey == "" || a.backend == nil {
		return library.DotState{}, false
	}
	st := a.fs()
	if st.detailStates == nil || st.detailStateRev != a.cacheStateRev || st.detailStateBackend != a.backend || len(st.detailStates) > 600 {
		st.detailStates = make(map[string]cachedDetailDotState)
		st.detailStateRev = a.cacheStateRev
		st.detailStateBackend = a.backend
	}
	if cached, ok := st.detailStates[itemKey]; ok {
		return cached.state, cached.found
	}
	stMap := a.backend.States([]string{itemKey})
	ds, found := stMap[itemKey]
	st.detailStates[itemKey] = cachedDetailDotState{state: ds, found: found}
	return ds, found
}

// resolveDetailCachedItem resolves cached library metadata and cache status dot
// for detail views using cacheStateRev-keyed caches (compactLibCache and
// featureState.detailStates) so immediate-mode render frames perform zero
// steady-state SQLite/disk reads.
func (a *App) resolveDetailCachedItem(
	itemKey string,
	fallbackItem *library.ItemMetadata,
	fallbackDot string,
	opts detailCacheOptions,
) detailCachedItem {
	res := detailCachedItem{
		itemKey:   itemKey,
		dotStatus: fallbackDot,
	}
	if fallbackItem != nil {
		cp := *fallbackItem
		res.item = &cp
	}

	if opts.ViewObj != nil {
		st := a.fs()
		if st.detailViewPtr != nil && st.detailViewPtr != opts.ViewObj && itemKey != "" {
			delete(a.compactLibCache, itemKey)
			delete(st.detailStates, itemKey)
		}
		st.detailViewPtr = opts.ViewObj
	}

	var libEntry compactLibEntry
	var libFound bool
	if itemKey != "" {
		libEntry, libFound = a.lookupCompactLibEntry(itemKey)
	}
	if libFound {
		res.item = libEntry.item
		if libEntry.item != nil && libEntry.item.ItemKey != "" {
			res.itemKey = libEntry.item.ItemKey
		}
		res.relCover = libEntry.relCover
		res.dotLabel = libEntry.dotLabel
		if !opts.IncludeLiveState || res.dotStatus == "" {
			res.dotStatus = libEntry.dotStatus
		}
	} else if res.item != nil && opts.ComputeFallbackMeta {
		ds := library.ComputeDotState(*res.item)
		res.dotStatus = ds.Dot
		res.dotLabel = ds.Label
		res.relCover = firstItemCoverPath(*res.item)
	}

	if res.itemKey == "" && res.item != nil {
		res.itemKey = res.item.ItemKey
	}

	if opts.IncludeLiveState && res.itemKey != "" {
		if st, found := a.lookupDetailDotStateCached(res.itemKey); found && st.Dot != "" {
			if !opts.IgnoreNoneLiveState || st.Dot != "none" {
				res.dotStatus = st.Dot
				if st.Label != "" {
					res.dotLabel = st.Label
				}
			}
		}
	}
	if libFound && res.dotStatus == "" {
		res.dotStatus = libEntry.dotStatus
	}

	return res
}
