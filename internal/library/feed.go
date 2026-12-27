package library

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// forwardContentSQL matches library_items rows that are forwarded posts or
// content cached because of one (media library "转发", DEC-056).
// COALESCE ensures the expression always yields a boolean (never NULL under NOT).
const forwardContentSQL = "(COALESCE(json_extract(json_data, '$.via.reason'), '') = 'forward' OR (kind = 'dynamic' AND COALESCE(json_extract(json_data, '$.dynamicType'), '') IN ('DYNAMIC_TYPE_FORWARD', 'forward')))"

// viaUIDSQL is the indexed expression for the creator an item was cached for
// (idx_library_items_via).
const viaUIDSQL = "json_extract(json_data, '$.via.uid')"

var likeEscaper = strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)

func escapeLikePattern(kw string) string {
	return "%" + likeEscaper.Replace(kw) + "%"
}

// appendLibrarySiteAndAuthorClauses is appendSiteAndAuthorClauses for
// library_items: an author filter also matches items cached for that creator
// under their folder (collaboration videos and forwarded content, DEC-056).
func appendLibrarySiteAndAuthorClauses(clauses []string, args []any, siteFilter string, mid int64, authorUID string, mids []int64, refs []AuthorRef) ([]string, []any) {
	return appendSiteAndAuthorClausesVia(clauses, args, "", siteFilter, mid, authorUID, mids, refs, true)
}

// appendSiteAndAuthorClauses is the author filter for feed_items (colPrefix
// "f."): an author's feed includes collaboration works and forwarded posts
// cached for them under their folder (DEC-056, DEC-061, DEC-063), and excludes
// items cached solely because another creator forwarded them (e.g. Weibo
// fast-retweets whose author_uid is the original author while via.uid is the
// forwarder).
func appendSiteAndAuthorClauses(clauses []string, args []any, colPrefix, siteFilter string, mid int64, authorUID string, mids []int64, refs []AuthorRef) ([]string, []any) {
	return appendSiteAndAuthorClausesVia(clauses, args, colPrefix, siteFilter, mid, authorUID, mids, refs, false)
}

// viaOwnerItemKeysSQL selects the item keys of collaboration works and
// forwarded posts cached for one of a site's creators; the site and creator
// placeholders follow.
func viaOwnerItemKeysSQL(n int) string {
	ph := strings.TrimSuffix(strings.Repeat("?,", n), ",")
	return "(SELECT item_key FROM library_items WHERE site = ? AND " + viaUIDSQL + " IN (" + ph + ") AND json_extract(json_data, '$.via.reason') IN ('" + ViaCollab + "', '" + ViaForward + "'))"
}

// feedExcludedForwardSQL excludes feed_items rows whose library item was cached
// under another creator's forwards/ folder (via.reason = 'forward' and
// via.uid != f.author_uid), so fast-retweets never leak into the original
// author's feed.
func feedExcludedForwardSQL(colPrefix string) string {
	return " AND NOT (" + colPrefix + "item_key != '' AND EXISTS (SELECT 1 FROM library_items li WHERE li.item_key = " + colPrefix + "item_key AND COALESCE(json_extract(li.json_data, '$.via.reason'), '') = '" + ViaForward + "' AND COALESCE(json_extract(li.json_data, '$.via.uid'), '') != '' AND json_extract(li.json_data, '$.via.uid') != " + colPrefix + "author_uid))"
}

func appendSiteAndAuthorClausesVia(clauses []string, args []any, colPrefix, siteFilter string, mid int64, authorUID string, mids []int64, refs []AuthorRef, withVia bool) ([]string, []any) {
	normSiteFilter := strings.ToLower(strings.TrimSpace(siteFilter))
	if normSiteFilter != "" && normSiteFilter != "all" {
		clauses = append(clauses, colPrefix+"site = ?")
		args = append(args, normSiteFilter)
	}

	var collected []AuthorRef
	seen := make(map[string]bool)
	addRef := func(site, uid string) {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			return
		}
		site = strings.ToLower(strings.TrimSpace(site))
		if site == "" {
			if normSiteFilter != "" && normSiteFilter != "all" {
				site = normSiteFilter
			} else {
				site = "bilibili"
			}
		}
		k := site + "\x00" + uid
		if !seen[k] {
			seen[k] = true
			collected = append(collected, AuthorRef{Site: site, UID: uid})
		}
	}
	if mid > 0 {
		addRef("bilibili", strconv.FormatInt(mid, 10))
	}
	if strings.TrimSpace(authorUID) != "" {
		addRef("", authorUID)
	}
	for _, m := range mids {
		if m > 0 {
			addRef("bilibili", strconv.FormatInt(m, 10))
		}
	}
	for _, r := range refs {
		addRef(r.Site, r.UID)
	}
	if len(collected) == 0 {
		return clauses, args
	}

	bySite := make(map[string][]string)
	var siteOrder []string
	for _, r := range collected {
		if _, ok := bySite[r.Site]; !ok {
			siteOrder = append(siteOrder, r.Site)
		}
		bySite[r.Site] = append(bySite[r.Site], r.UID)
	}
	var orParts []string
	for _, st := range siteOrder {
		uids := bySite[st]
		type colClause struct {
			expr  string
			extra string
		}
		cols := []colClause{{expr: colPrefix + "author_uid"}}
		if withVia {
			cols[0].extra = " AND NOT " + viaForwardSQL
			cols = append(cols, colClause{expr: viaUIDSQL})
		} else if colPrefix != "" {
			cols[0].extra = feedExcludedForwardSQL(colPrefix)
		}
		for _, col := range cols {
			if len(uids) == 1 {
				orParts = append(orParts, "("+colPrefix+"site = ? AND "+col.expr+" = ?"+col.extra+")")
				args = append(args, st, uids[0])
			} else {
				ph := make([]string, len(uids))
				args = append(args, st)
				for i, u := range uids {
					ph[i] = "?"
					args = append(args, u)
				}
				orParts = append(orParts, "("+colPrefix+"site = ? AND "+col.expr+" IN ("+strings.Join(ph, ",")+")"+col.extra+")")
			}
		}
		if !withVia && colPrefix != "" {
			orParts = append(orParts, "("+colPrefix+"item_key IN "+viaOwnerItemKeysSQL(len(uids))+")")
			args = append(args, st)
			for _, u := range uids {
				args = append(args, u)
			}
		}
	}
	if len(orParts) == 1 {
		clauses = append(clauses, orParts[0])
	} else {
		clauses = append(clauses, "("+strings.Join(orParts, " OR ")+")")
	}
	return clauses, args
}

// notSyntheticLocalSQL excludes offline local-imported synthetic legacy_* items
// that have no remote source-site entity and must never enter auto-recheck or
// upgrade candidate queries.
const notSyntheticLocalSQL = `(LOWER(TRIM(COALESCE(raw_id, ''))) NOT LIKE 'legacy\_%' ESCAPE '\' AND LOWER(TRIM(COALESCE(item_key, ''))) NOT LIKE '%:legacy\_%' ESCAPE '\')`

// pausedAutoRecheckActiveSQL matches library_items rows where automatic recheck
// is actively paused under the current SiteCacheStandardVersion(site, kind).
func pausedAutoRecheckActiveSQL() string {
	return fmt.Sprintf(`(
		COALESCE(json_extract(json_data, '$.skipAutoRecheck'), 0) = 1
		AND COALESCE(json_extract(json_data, '$.skipAutoRecheckVersion'), 0) >= CASE
			WHEN LOWER(COALESCE(NULLIF(TRIM(site), ''), 'bilibili')) = 'bilibili' AND LOWER(TRIM(kind)) = 'video' THEN %d
			WHEN LOWER(COALESCE(NULLIF(TRIM(site), ''), 'bilibili')) = 'bilibili' AND LOWER(TRIM(kind)) = 'dynamic' THEN %d
			WHEN LOWER(TRIM(site)) = 'douyin' AND LOWER(TRIM(kind)) IN ('video', 'dynamic', 'note') THEN %d
			WHEN LOWER(TRIM(site)) = 'weibo' AND LOWER(TRIM(kind)) IN ('video', 'dynamic') THEN %d
			WHEN LOWER(TRIM(site)) = 'x' AND LOWER(TRIM(kind)) IN ('dynamic', 'video') THEN %d
			ELSE %d
		END
	)`,
		BilibiliVideoStandardVersion,
		BilibiliDynamicStandardVersion,
		DouyinCacheStandardVersion,
		WeiboCacheStandardVersion,
		XCacheStandardVersion,
		CurrentCacheStandardVersion,
	)
}

// maxItemKeySQLParams caps direct IN (?,?,...) placeholders before switching to
// json_each(?) so ListItems never overflows SQLite bind-parameter limits.
const maxItemKeySQLParams = 400

// ListItems returns cached library items matching filter.
func (s *Store) ListItems(filter FeedFilter) ([]ItemMetadata, error) {
	var clauses []string
	var args []any
	if len(filter.ItemKeys) > 0 {
		cleanKeys := make([]string, 0, len(filter.ItemKeys))
		seen := make(map[string]bool, len(filter.ItemKeys))
		for _, raw := range filter.ItemKeys {
			k := strings.TrimSpace(raw)
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			cleanKeys = append(cleanKeys, k)
		}
		if len(cleanKeys) == 0 {
			return nil, nil
		}
		if len(cleanKeys) <= maxItemKeySQLParams {
			ph := strings.TrimSuffix(strings.Repeat("?,", len(cleanKeys)), ",")
			clauses = append(clauses, "item_key IN ("+ph+")")
			for _, k := range cleanKeys {
				args = append(args, k)
			}
		} else {
			rawJSON, err := json.Marshal(cleanKeys)
			if err != nil {
				return nil, err
			}
			clauses = append(clauses, "item_key IN (SELECT value FROM json_each(?))")
			args = append(args, string(rawJSON))
		}
	}
	if filter.MediaOnly {
		// Match desktop library tiles. A cover or avatar alone is not a media item.
		roles := "'image', 'video', 'live_segment'"
		switch filter.Kind {
		case "image":
			roles = "'image'"
		case "video", "live":
			roles = "'video', 'live_segment'"
		}
		clauses = append(clauses, "EXISTS (SELECT 1 FROM json_each(CASE WHEN json_valid(json_data) THEN json_data END, '$.media') WHERE json_extract(value, '$.role') IN ("+roles+"))")
	}
	switch filter.Kind {
	case "image":
		clauses = append(clauses, "(EXISTS (SELECT 1 FROM json_each(json_data, '$.media') WHERE json_extract(value, '$.role') = 'image' OR COALESCE(json_extract(value, '$.gif'), 0) = 1) OR EXISTS (SELECT 1 FROM json_each(json_data, '$.notePages') WHERE json_extract(value, '$.kind') IN ('image', 'motion') OR COALESCE(json_extract(value, '$.gif'), 0) = 1))")
		if filter.ExcludeForward {
			clauses = append(clauses, "NOT "+forwardContentSQL)
		}
	case "video":
		clauses = append(clauses, "(kind = 'video' OR EXISTS (SELECT 1 FROM json_each(json_data, '$.media') WHERE json_extract(value, '$.role') = 'video' AND COALESCE(json_extract(value, '$.gif'), 0) = 0) OR EXISTS (SELECT 1 FROM json_each(json_data, '$.notePages') WHERE json_extract(value, '$.kind') = 'video' AND COALESCE(json_extract(value, '$.gif'), 0) = 0))")
		if filter.ExcludeForward {
			clauses = append(clauses, "NOT "+forwardContentSQL)
		}
	case "forward":
		clauses = append(clauses, forwardContentSQL)
	case "", "all":
	default:
		clauses = append(clauses, "kind = ?")
		args = append(args, filter.Kind)
		if filter.ExcludeForward {
			clauses = append(clauses, "NOT "+forwardContentSQL)
		}
	}
	if filter.PausedAutoRecheckOnly {
		clauses = append(clauses, notArchivedSnapshotSQL)
		clauses = append(clauses, notSyntheticLocalSQL)
		clauses = append(clauses, pausedAutoRecheckActiveSQL())
	}
	if filter.UntilPubTs != 0 {
		clauses = append(clauses, "pub_ts < ?")
		args = append(args, filter.UntilPubTs)
	}
	if filter.SincePubTs > 0 {
		clauses = append(clauses, "pub_ts >= ?")
		args = append(args, filter.SincePubTs)
	}
	clauses, args = appendLibrarySiteAndAuthorClauses(clauses, args, filter.Site, filter.Mid, filter.AuthorUID, filter.Authors, filter.AuthorRefs)
	if kw := strings.TrimSpace(filter.Keyword); kw != "" {
		clauses = append(clauses, `(title LIKE ? ESCAPE '\' OR summary LIKE ? ESCAPE '\' OR author_name LIKE ? ESCAPE '\' OR raw_id LIKE ? ESCAPE '\')`)
		pat := escapeLikePattern(kw)
		args = append(args, pat, pat, pat, pat)
	}

	query := `SELECT json_data, item_dir, status, total_bytes, upgrade_available, upgrade_hint FROM library_items`
	if filter.Sort == "file_size" {
		// Paginate files, retaining the full manifest for playback and item actions.
		query = `SELECT json_data,item_dir,status,total_bytes,upgrade_available,upgrade_hint,media.value ->> '$.path'
 FROM library_items JOIN json_each(CASE WHEN json_valid(json_data) THEN json_data END,'$.media') media`
		roles := "'image','video','live_segment'"
		switch filter.Kind {
		case "image":
			roles = "'image'"
		case "video", "live":
			roles = "'video','live_segment'"
		}
		clauses = append(clauses, "media.value ->> '$.role' IN ("+roles+")")
	}
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	if filter.Sort == "file_size" {
		query += " ORDER BY CAST(media.value ->> '$.bytes' AS INTEGER) DESC, pub_ts DESC, item_key DESC, media.key"
	} else if filter.Sort == "size" {
		query += " ORDER BY total_bytes DESC, pub_ts DESC, item_key DESC"
	} else if strings.EqualFold(filter.Sort, "cached_at") {
		query += " ORDER BY cached_at DESC, item_key DESC"
	} else if strings.EqualFold(filter.Sort, "oldest") {
		query += " ORDER BY pub_ts ASC, item_key ASC"
	} else {
		query += " ORDER BY pub_ts DESC, item_key DESC"
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	query += fmt.Sprintf(" LIMIT %d OFFSET %d", limit, max(0, filter.Offset))

	s.mu.RLock()
	allowMoved := s.allowMovedFiles
	rows, err := s.db.Query(query, args...)
	if err != nil {
		s.mu.RUnlock()
		return nil, err
	}
	rawRows, scanErr := scanGridRows(rows, filter.Sort == "file_size")
	_ = rows.Close()
	s.mu.RUnlock()
	if scanErr != nil {
		return nil, scanErr
	}

	var out []ItemMetadata
	if len(rawRows) > 0 {
		hook := loadParseItemRowHook()
		out = make([]ItemMetadata, 0, len(rawRows))
		for i := range rawRows {
			meta, pErr := decodeRawItemRow(rawRows[i], "ListItems", hook)
			rawRows[i].jsonData = ""
			if pErr != nil {
				continue
			}
			if filter.PausedAutoRecheckOnly && (meta.IsArchivedSnapshot() || meta.IsSyntheticLocal() || !IsAutoRecheckSkipped(meta)) {
				continue
			}
			meta.GridFile = rawRows[i].gridFile
			out = append(out, meta)
		}
	}
	if !allowMoved && !filter.MetaOnly {
		for i := range out {
			refreshItemFileState(&out[i])
		}
	}
	return out, nil
}

// ListItemsMetaOnlyBySite returns all cached items for a single site directly
// from SQLite with zero disk syscalls and no row cap (used for offline backfill
// statistics and historical cache standard scans, DEC-079). SQLite scanning
// runs in bounded rowid chunks releasing Store.mu.RLock between chunks, and
// JSON unmarshaling plus final sorting run lock-free so concurrent writers
// (such as live recording checkpoints) never stall.
func (s *Store) ListItemsMetaOnlyBySite(site string) ([]ItemMetadata, error) {
	normSite := strings.ToLower(strings.TrimSpace(site))
	if normSite == "" {
		return nil, nil
	}
	rawRows, _, multiChunk, err := s.scanRawItemRowsChunked("ListItemsMetaOnlyBySite", "site = ?", []any{normSite})
	if err != nil {
		return nil, err
	}
	out := decodeRawItemRowsSkipInvalid(rawRows, "ListItemsMetaOnlyBySite", multiChunk)
	sort.Slice(out, func(i, j int) bool {
		if out[i].PubTs != out[j].PubTs {
			return out[i].PubTs > out[j].PubTs
		}
		return out[i].ItemKey > out[j].ItemKey
	})
	return out, nil
}

// DelayedQualityRecheckFilter configures conservative SQLite pre-filtering for
// ListDelayedQualityRecheckCandidatesBySite so periodic delayed quality recheck
// scans avoid pulling and unmarshaling tens of thousands of ineligible stock
// items while returning a sound superset of all due items.
type DelayedQualityRecheckFilter struct {
	// Site is the single target site ("bilibili", "douyin", "weibo", "x").
	Site string
	// Now is the reference timestamp for the periodic scan. When non-zero and
	// MinPublishAge > 0, items published more recently than Now-MinPublishAge
	// are excluded from the delayed-window branch.
	Now time.Time
	// MaxCacheDelay is the maximum cachedAt - pubAt window eligible for delayed
	// quality recheck (e.g. 72h). Non-positive values disable this pre-filter.
	MaxCacheDelay time.Duration
	// MinPublishAge is the minimum Now - pubAt publish age before any delayed
	// quality recheck can become due (e.g. 24h). Non-positive values disable
	// this pre-filter.
	MinPublishAge time.Duration
	// IncludeRetryCandidates also includes items with bounded retryable Douyin
	// original failures ("http_403"/"http_404"/"schema") or Weibo checked fetch
	// failures ("fetch_failed") outside the delayed-cache window.
	IncludeRetryCandidates bool
}

// ListDelayedQualityRecheckCandidatesBySite returns a conservative superset of
// cached items for filter.Site that may be due for delayed quality recheck or
// bounded Douyin/Weibo retry, without touching disk or holding Store.mu.RLock
// during JSON unmarshaling. Callers still apply exact Go eligibility checks.
func (s *Store) ListDelayedQualityRecheckCandidatesBySite(filter DelayedQualityRecheckFilter) ([]ItemMetadata, error) {
	normSite := strings.ToLower(strings.TrimSpace(filter.Site))
	if normSite == "" {
		return nil, nil
	}

	clauses := []string{
		"site = ?",
		"LOWER(TRIM(kind)) != 'live'",
		"status IN ('complete', 'partial')",
		notSyntheticLocalSQL,
	}
	args := []any{normSite}

	delayedClauses := []string{
		"pub_ts > 0",
		"TRIM(cached_at) != ''",
	}
	if !filter.Now.IsZero() && filter.MinPublishAge > 0 {
		maxPubTs := filter.Now.UTC().Add(-filter.MinPublishAge).Unix()
		delayedClauses = append(delayedClauses, "pub_ts <= ?")
		args = append(args, maxPubTs)
	}
	if filter.MaxCacheDelay > 0 {
		// Add 60s slack over MaxCacheDelay to cover any sub-second truncation in
		// SQLite unixepoch(); rows whose cached_at unixepoch cannot parse are
		// conservatively retained for Go-side validation.
		maxDelaySec := int64(filter.MaxCacheDelay/time.Second) + 60
		delayedClauses = append(delayedClauses, "(unixepoch(TRIM(cached_at)) IS NULL OR (unixepoch(TRIM(cached_at)) - pub_ts) <= ?)")
		args = append(args, maxDelaySec)
	}
	delayedClauses = append(delayedClauses, `(
		INSTR(json_data, '"qualityRecheckedAt"') = 0
		OR (
			NOT (typeof(json_extract(json_data, '$.qualityRecheckedAt')) = 'text' AND TRIM(json_extract(json_data, '$.qualityRecheckedAt')) != '')
			AND NOT (typeof(json_extract(json_data, '$.qualityRecheckedAt')) IN ('integer', 'real') AND json_extract(json_data, '$.qualityRecheckedAt') > 0)
		)
	)`)
	delayedSQL := "(" + strings.Join(delayedClauses, " AND ") + ")"

	var retrySQL string
	if filter.IncludeRetryCandidates {
		switch normSite {
		case "douyin":
			// SanitizeItemMetadata normalizes OriginalStateReason to exact
			// lowercase tokens before upsertItemRowTx marshals json_data, so
			// exact INSTR guards skip ineligible rows without slow LIKE scans
			// or JSON parsing.
			retrySQL = fmt.Sprintf(`(
				(
					INSTR(json_data, '"originalStateReason":"%s"') > 0
					OR INSTR(json_data, '"originalStateReason":"%s"') > 0
					OR INSTR(json_data, '"originalStateReason":"%s"') > 0
				)
				AND (
					(
						LOWER(TRIM(COALESCE(json_extract(json_data, '$.douyinVideo.originalState'), ''))) = 'unavailable'
						AND LOWER(TRIM(COALESCE(json_extract(json_data, '$.douyinVideo.originalStateReason'), ''))) IN ('%s', '%s', '%s')
						AND COALESCE(json_extract(json_data, '$.douyinVideo.originalRetryCount'), 0) < %d
					)
					OR (
						json_type(json_data, '$.notePages') = 'array'
						AND EXISTS (
							SELECT 1 FROM json_each(json_data, '$.notePages')
							WHERE LOWER(TRIM(COALESCE(json_extract(value, '$.videoInfo.originalState'), ''))) = 'unavailable'
							  AND LOWER(TRIM(COALESCE(json_extract(value, '$.videoInfo.originalStateReason'), ''))) IN ('%s', '%s', '%s')
							  AND COALESCE(json_extract(value, '$.videoInfo.originalRetryCount'), 0) < %d
						)
					)
				)
			)`,
				DouyinOriginalReasonHTTP403, DouyinOriginalReasonHTTP404, DouyinOriginalReasonSchema,
				DouyinOriginalReasonHTTP403, DouyinOriginalReasonHTTP404, DouyinOriginalReasonSchema, RecheckRetryMaxCount,
				DouyinOriginalReasonHTTP403, DouyinOriginalReasonHTTP404, DouyinOriginalReasonSchema, RecheckRetryMaxCount,
			)
		case "weibo":
			// SanitizeItemMetadata normalizes CheckedReason to exact lowercase
			// tokens before upsertItemRowTx marshals json_data, so an exact
			// INSTR guard avoids slow LIKE scans across verified_ceiling rows.
			retrySQL = fmt.Sprintf(`(
				INSTR(json_data, '"checkedReason":"%s"') > 0
				AND (
					(
						LOWER(TRIM(COALESCE(json_extract(json_data, '$.douyinVideo.checkedReason'), ''))) = '%s'
						AND COALESCE(json_extract(json_data, '$.douyinVideo.checkedRetryCount'), 0) < %d
					)
					OR (
						json_type(json_data, '$.notePages') = 'array'
						AND EXISTS (
							SELECT 1 FROM json_each(json_data, '$.notePages')
							WHERE (
								LOWER(TRIM(COALESCE(json_extract(value, '$.checkedReason'), ''))) = '%s'
								AND COALESCE(json_extract(value, '$.checkedRetryCount'), 0) < %d
							) OR (
								LOWER(TRIM(COALESCE(json_extract(value, '$.videoInfo.checkedReason'), ''))) = '%s'
								AND COALESCE(json_extract(value, '$.videoInfo.checkedRetryCount'), 0) < %d
							)
						)
					)
				)
			)`,
				WeiboCheckedReasonFetchFailed,
				WeiboCheckedReasonFetchFailed, RecheckRetryMaxCount,
				WeiboCheckedReasonFetchFailed, RecheckRetryMaxCount,
				WeiboCheckedReasonFetchFailed, RecheckRetryMaxCount,
			)
		}
	}

	if retrySQL != "" {
		clauses = append(clauses, "("+delayedSQL+" OR "+retrySQL+")")
	} else {
		clauses = append(clauses, delayedSQL)
	}
	clauses = append(clauses, notArchivedSnapshotSQL)
	clauses = append(clauses, "NOT "+pausedAutoRecheckActiveSQL())

	whereSQL := strings.Join(clauses, " AND ")
	rawRows, _, multiChunk, err := s.scanRawItemRowsChunked("ListDelayedQualityRecheckCandidatesBySite", whereSQL, args)
	if err != nil {
		return nil, err
	}
	out := decodeRawItemRowsSkipInvalid(rawRows, "ListDelayedQualityRecheckCandidatesBySite", multiChunk)
	sort.Slice(out, func(i, j int) bool {
		if out[i].PubTs != out[j].PubTs {
			return out[i].PubTs < out[j].PubTs
		}
		return out[i].ItemKey < out[j].ItemKey
	})
	return out, nil
}

// FeedPage implements bidirectional keyset pagination over (pub_ts, feed_key) for the home feed (FR-FEED-001).
// It excludes videos that are referenced by a cached dynamic item so videos referenced by dynamics do not appear twice.
func (s *Store) FeedPage(req FeedPageRequest) (FeedPageResult, error) {
	if req.Direction == "around" && req.Cursor != nil {
		pivot, err := s.feedAnchorCursor(req)
		if err != nil || pivot == nil {
			return FeedPageResult{}, err
		}
		halfLimit := req.Limit
		if halfLimit <= 0 {
			halfLimit = 30
		}
		beforeReq := req
		beforeReq.Cursor = pivot
		beforeReq.Order = "newest"
		beforeReq.Direction = "newer"
		beforeReq.Limit = halfLimit
		before, err := s.FeedPage(beforeReq)
		if err != nil {
			return FeedPageResult{}, err
		}
		afterReq := beforeReq
		afterReq.Direction = "older"
		cursor := *pivot
		cursor.Key += "\x00"
		afterReq.Cursor = &cursor
		after, err := s.FeedPage(afterReq)
		if err != nil {
			return FeedPageResult{}, err
		}
		result := after
		result.Items = append(before.Items, after.Items...)
		if req.Order == "oldest" {
			for i, j := 0, len(result.Items)-1; i < j; i, j = i+1, j-1 {
				result.Items[i], result.Items[j] = result.Items[j], result.Items[i]
			}
			result.HasMore = before.HasMore
		}
		if len(result.Items) > 0 {
			first, last := result.Items[0], result.Items[len(result.Items)-1]
			result.PrevCursor = &FeedCursor{PubTs: first.PubTs, Key: first.FeedKey}
			result.NextCursor = &FeedCursor{PubTs: last.PubTs, Key: last.FeedKey}
		}
		return result, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	order := strings.ToLower(strings.TrimSpace(req.Order))
	if order != "oldest" {
		order = "newest"
	}
	dir := strings.ToLower(strings.TrimSpace(req.Direction))
	if dir != "newer" {
		dir = "older"
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 30
	}

	clauses, args := feedPageClauses(req)

	// Determine SQL comparison and sort order for keyset cursor (pub_ts, feed_key).
	wantDesc := (order == "newest" && dir == "older") || (order == "oldest" && dir == "newer")
	reverseAfter := dir == "newer"

	if req.Cursor != nil && (req.Cursor.Key != "" || req.Cursor.PubTs > 0) {
		if wantDesc {
			clauses = append(clauses, "(f.pub_ts < ? OR (f.pub_ts = ? AND f.feed_key < ?))")
		} else {
			clauses = append(clauses, "(f.pub_ts > ? OR (f.pub_ts = ? AND f.feed_key > ?))")
		}
		args = append(args, req.Cursor.PubTs, req.Cursor.PubTs, req.Cursor.Key)
	}

	query := `
		SELECT
			f.feed_key, f.site, f.kind, f.raw_id, f.mid, f.author_uid, f.author_name, f.author_face,
			f.title, f.summary, f.cover_url, f.canonical_url, f.pub_ts, f.discovered_at,
			f.cached, f.cache_status, f.item_key,
			COALESCE(l.item_dir, ''), COALESCE(l.upgrade_available, 0), COALESCE(l.upgrade_hint, '')
		FROM feed_items f
		LEFT JOIN library_items l ON f.item_key = l.item_key
		WHERE ` + strings.Join(clauses, " AND ")

	if wantDesc {
		query += " ORDER BY f.pub_ts DESC, f.feed_key DESC"
	} else {
		query += " ORDER BY f.pub_ts ASC, f.feed_key ASC"
	}
	query += fmt.Sprintf(" LIMIT %d", limit+1)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return FeedPageResult{}, err
	}
	defer rows.Close()

	var items []FeedEntry
	for rows.Next() {
		var e FeedEntry
		var cachedInt, upAvail int
		if err := rows.Scan(
			&e.FeedKey, &e.Site, &e.Kind, &e.RawID, &e.Mid, &e.AuthorUID, &e.AuthorName, &e.AuthorFace,
			&e.Title, &e.Summary, &e.CoverURL, &e.CanonicalURL, &e.PubTs, &e.DiscoveredAt,
			&cachedInt, &e.CacheStatus, &e.ItemKey,
			&e.ItemDir, &upAvail, &e.UpgradeHint,
		); err != nil {
			return FeedPageResult{}, err
		}
		if e.AuthorUID == "" && e.Mid > 0 && e.Site == "bilibili" {
			e.AuthorUID = strconv.FormatInt(e.Mid, 10)
		}
		e.Cached = cachedInt == 1
		e.UpgradeAvailable = upAvail == 1
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return FeedPageResult{}, err
	}

	hasMore := false
	if len(items) > limit {
		hasMore = true
		items = items[:limit]
	}
	if reverseAfter && len(items) > 1 {
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
		}
	}

	var res FeedPageResult
	res.Items = items
	res.HasMore = hasMore
	if len(items) > 0 {
		first := items[0]
		last := items[len(items)-1]
		res.PrevCursor = &FeedCursor{PubTs: first.PubTs, Key: first.FeedKey}
		res.NextCursor = &FeedCursor{PubTs: last.PubTs, Key: last.FeedKey}
	}
	return res, nil
}

// Apply the same visibility predicate before paging, anchor lookup and counting.
const visibleFeedSQL = `NOT (f.kind = 'live' AND f.cache_status = 'recording') AND NOT (f.kind = 'video' AND EXISTS (SELECT 1 FROM item_refs r WHERE r.to_key = f.feed_key))`

func feedPageClauses(req FeedPageRequest) ([]string, []any) {
	clauses := []string{visibleFeedSQL}
	var args []any
	if req.Since != 0 {
		clauses = append(clauses, "f.pub_ts >= ?")
		args = append(args, req.Since)
	}
	if req.Until != 0 {
		clauses = append(clauses, "f.pub_ts < ?")
		args = append(args, req.Until)
	}
	if req.WeiboType != "" {
		predicate := forwardContentSQL
		if req.WeiboType == "original" {
			predicate = "NOT " + predicate
		}
		clauses = append(clauses, "f.site='weibo' AND EXISTS (SELECT 1 FROM library_items WHERE item_key=f.item_key AND "+predicate+")")
	}
	if req.CachedOnly {
		clauses = append(clauses, "f.cached = 1")
	}
	if req.Kind != "" && req.Kind != "all" {
		clauses = append(clauses, "f.kind = ?")
		args = append(args, req.Kind)
	}
	clauses, args = appendSiteAndAuthorClauses(clauses, args, "f.", req.Site, 0, "", req.Authors, req.AuthorRefs)
	return clauses, args
}

// Resolve a surviving key first; otherwise choose the newest item at or before
// the saved timestamp (the earliest item if everything is newer). Resolving the
// pivot before paging also handles more than one page of equal timestamps.
func (s *Store) feedAnchorCursor(req FeedPageRequest) (*FeedCursor, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	clauses, args := feedPageClauses(req)
	base := `SELECT f.feed_key, f.pub_ts FROM feed_items f WHERE ` + strings.Join(clauses, " AND ")
	var pivot FeedCursor
	if req.Cursor.Key != "" {
		keyArgs := append(append([]any(nil), args...), req.Cursor.Key)
		err := s.db.QueryRow(base+` AND f.feed_key = ?`, keyArgs...).Scan(&pivot.Key, &pivot.PubTs)
		if err == nil {
			return &pivot, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if req.Cursor.PubTs > 0 {
		tsArgs := append(append([]any(nil), args...), req.Cursor.PubTs)
		err := s.db.QueryRow(base+` AND f.pub_ts <= ? ORDER BY f.pub_ts DESC, f.feed_key DESC LIMIT 1`, tsArgs...).Scan(&pivot.Key, &pivot.PubTs)
		if err == nil {
			return &pivot, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	order := "DESC"
	if req.Cursor.PubTs > 0 {
		order = "ASC"
	}
	err := s.db.QueryRow(base+" ORDER BY f.pub_ts "+order+", f.feed_key "+order+" LIMIT 1", args...).Scan(&pivot.Key, &pivot.PubTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &pivot, err
}

// NewerCount returns the number of feed items published more recently than the given anchor (pubTs, key).
func (s *Store) NewerCount(anchorPubTs int64, anchorKey string) (int, error) {
	return s.newerCount(anchorPubTs, anchorKey, false)
}

func (s *Store) NewerCachedCount(anchorPubTs int64, anchorKey string) (int, error) {
	return s.newerCount(anchorPubTs, anchorKey, true)
}

func (s *Store) newerCount(anchorPubTs int64, anchorKey string, cachedOnly bool) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if anchorPubTs <= 0 && anchorKey == "" {
		return 0, nil
	}
	var count int
	err := s.db.QueryRow(`
		SELECT COUNT(1) FROM feed_items f
		WHERE (? = 0 OR f.cached = 1) AND `+visibleFeedSQL+`
		  AND (f.pub_ts > ? OR (f.pub_ts = ? AND f.feed_key > ?))
	`, cachedOnly, anchorPubTs, anchorPubTs, anchorKey).Scan(&count)
	return count, err
}

// QueryFeed queries the unified feed (both online-discovered and locally cached items) ordered by pub_ts DESC.
func (s *Store) QueryFeed(filter FeedFilter) ([]FeedEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var clauses []string
	var args []any
	if filter.Kind != "" && filter.Kind != "all" {
		clauses = append(clauses, "f.kind = ?")
		args = append(args, filter.Kind)
	}
	clauses, args = appendSiteAndAuthorClauses(clauses, args, "f.", filter.Site, filter.Mid, filter.AuthorUID, filter.Authors, filter.AuthorRefs)
	if filter.CachedOnly {
		clauses = append(clauses, "f.cached = 1")
	}
	if kw := strings.TrimSpace(filter.Keyword); kw != "" {
		clauses = append(clauses, `(f.title LIKE ? ESCAPE '\' OR f.summary LIKE ? ESCAPE '\' OR f.author_name LIKE ? ESCAPE '\' OR f.raw_id LIKE ? ESCAPE '\')`)
		pat := escapeLikePattern(kw)
		args = append(args, pat, pat, pat, pat)
	}

	query := `
		SELECT
			f.feed_key, f.site, f.kind, f.raw_id, f.mid, f.author_uid, f.author_name, f.author_face,
			f.title, f.summary, f.cover_url, f.canonical_url, f.pub_ts, f.discovered_at,
			f.cached, f.cache_status, f.item_key,
			COALESCE(l.item_dir, ''), COALESCE(l.upgrade_available, 0), COALESCE(l.upgrade_hint, '')
		FROM feed_items f
		LEFT JOIN library_items l ON f.item_key = l.item_key
	`
	if len(clauses) > 0 {
		query += " WHERE " + strings.Join(clauses, " AND ")
	}
	if strings.EqualFold(filter.Sort, "oldest") {
		query += " ORDER BY f.pub_ts ASC, f.feed_key ASC"
	} else {
		query += " ORDER BY f.pub_ts DESC, f.feed_key DESC"
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 200
	}
	query += fmt.Sprintf(" LIMIT %d OFFSET %d", limit, max(0, filter.Offset))

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []FeedEntry
	for rows.Next() {
		var e FeedEntry
		var cachedInt, upAvail int
		if err := rows.Scan(
			&e.FeedKey, &e.Site, &e.Kind, &e.RawID, &e.Mid, &e.AuthorUID, &e.AuthorName, &e.AuthorFace,
			&e.Title, &e.Summary, &e.CoverURL, &e.CanonicalURL, &e.PubTs, &e.DiscoveredAt,
			&cachedInt, &e.CacheStatus, &e.ItemKey,
			&e.ItemDir, &upAvail, &e.UpgradeHint,
		); err != nil {
			return nil, err
		}
		if e.AuthorUID == "" && e.Mid > 0 && e.Site == "bilibili" {
			e.AuthorUID = strconv.FormatInt(e.Mid, 10)
		}
		e.Cached = cachedInt == 1
		e.UpgradeAvailable = upAvail == 1
		out = append(out, e)
	}
	return out, rows.Err()
}

// FeedTextSnapshot holds the title and summary stored in library.db's
// feed_items table for offline self-heal backfill (zero network requests).
type FeedTextSnapshot struct {
	Title        string
	Summary      string
	DiscoveredAt string
}

// FeedTextSnapshotsBySiteKind returns all non-empty (title, summary) rows from
// feed_items for the given site and kind, keyed by canonical feed_key.
func (s *Store) FeedTextSnapshotsBySiteKind(site, kind string) (map[string]FeedTextSnapshot, error) {
	normSite := strings.ToLower(strings.TrimSpace(site))
	normKind := strings.ToLower(strings.TrimSpace(kind))
	if normSite == "" || normKind == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT feed_key, title, summary, discovered_at FROM feed_items WHERE site = ? AND kind = ? AND (title != '' OR summary != '')`,
		normSite, normKind,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make(map[string]FeedTextSnapshot)
	for rows.Next() {
		var key, title, summary, discoveredAt string
		if err := rows.Scan(&key, &title, &summary, &discoveredAt); err != nil {
			return nil, err
		}
		if strings.TrimSpace(key) == "" {
			continue
		}
		out[key] = FeedTextSnapshot{
			Title:        title,
			Summary:      summary,
			DiscoveredAt: discoveredAt,
		}
	}
	return out, rows.Err()
}
