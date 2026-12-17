package service

import (
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

const (
	maxWatchLaterNoteRunes  = 2000
	maxWatchLaterErrorRunes = 400
)

type watchLaterStore struct {
	mu  sync.RWMutex
	db  *sql.DB
	now func() time.Time
}

func newWatchLaterStore(db *sql.DB, nowFn func() time.Time) (*watchLaterStore, error) {
	if db == nil {
		return nil, errors.New("watchlater: nil database")
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	s := &watchLaterStore{
		db:  db,
		now: nowFn,
	}
	if err := s.initSchema(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *watchLaterStore) nowRFC3339() string {
	return s.now().UTC().Format(time.RFC3339)
}

func (s *watchLaterStore) initSchema() error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS wl_items (
			item_key TEXT PRIMARY KEY,
			site TEXT NOT NULL,
			kind TEXT NOT NULL,
			raw_id TEXT NOT NULL,
			alt_id TEXT NOT NULL DEFAULT '',
			author_uid TEXT NOT NULL DEFAULT '',
			author_name TEXT NOT NULL DEFAULT '',
			author_unique_id TEXT NOT NULL DEFAULT '',
			title TEXT NOT NULL DEFAULT '',
			canonical_url TEXT NOT NULL DEFAULT '',
			media_kind TEXT NOT NULL DEFAULT '',
			cover_rel TEXT NOT NULL DEFAULT '',
			bookmarked_at INTEGER NOT NULL DEFAULT 0,
			pub_ts INTEGER NOT NULL DEFAULT 0,
			inbox_state TEXT NOT NULL DEFAULT 'unread',
			cache_state TEXT NOT NULL DEFAULT 'queued',
			remote_state TEXT NOT NULL DEFAULT 'active',
			resume_sec REAL NOT NULL DEFAULT 0,
			resume_part INTEGER NOT NULL DEFAULT 0,
			resume_page INTEGER NOT NULL DEFAULT 0,
			pinned INTEGER NOT NULL DEFAULT 0,
			note TEXT NOT NULL DEFAULT '',
			size_bytes INTEGER NOT NULL DEFAULT 0,
			duration_sec INTEGER NOT NULL DEFAULT 0,
			missing_strikes INTEGER NOT NULL DEFAULT 0,
			library_ref_key TEXT NOT NULL DEFAULT '',
			last_error TEXT NOT NULL DEFAULT '',
			discovered_at TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE INDEX IF NOT EXISTS idx_wl_items_site_remote ON wl_items(site, remote_state);`,
		`CREATE INDEX IF NOT EXISTS idx_wl_items_site_author ON wl_items(site, author_uid);`,
		`CREATE INDEX IF NOT EXISTS idx_wl_items_site_alt_id ON wl_items(site, alt_id);`,
		`CREATE INDEX IF NOT EXISTS idx_wl_items_inbox_bookmarked ON wl_items(inbox_state, pinned DESC, bookmarked_at DESC);`,
		`CREATE INDEX IF NOT EXISTS idx_wl_items_cache_state ON wl_items(cache_state);`,
		`CREATE INDEX IF NOT EXISTS idx_wl_items_library_ref ON wl_items(library_ref_key);`,
		`CREATE TABLE IF NOT EXISTS wl_sync_state (
			site TEXT PRIMARY KEY,
			last_incremental_at TEXT NOT NULL DEFAULT '',
			last_full_sync_at TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'idle',
			last_error TEXT NOT NULL DEFAULT '',
			last_seen_count INTEGER NOT NULL DEFAULT 0,
			last_new_count INTEGER NOT NULL DEFAULT 0,
			sudden_empty_count INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS wl_dismissed (
			item_key TEXT PRIMARY KEY,
			site TEXT NOT NULL,
			raw_id TEXT NOT NULL DEFAULT '',
			alt_id TEXT NOT NULL DEFAULT '',
			reason TEXT NOT NULL DEFAULT 'dismissed',
			dismissed_at TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE INDEX IF NOT EXISTS idx_wl_dismissed_site_alt ON wl_dismissed(site, alt_id);`,
		`CREATE TABLE IF NOT EXISTS wl_verify_tasks (
			task_id TEXT PRIMARY KEY,
			site TEXT NOT NULL DEFAULT '',
			state TEXT NOT NULL DEFAULT 'idle',
			total_count INTEGER NOT NULL DEFAULT 0,
			checked_count INTEGER NOT NULL DEFAULT 0,
			removed_count INTEGER NOT NULL DEFAULT 0,
			deleted_count INTEGER NOT NULL DEFAULT 0,
			unavailable_count INTEGER NOT NULL DEFAULT 0,
			current_item_key TEXT NOT NULL DEFAULT '',
			current_title TEXT NOT NULL DEFAULT '',
			current_site TEXT NOT NULL DEFAULT '',
			pause_reason TEXT NOT NULL DEFAULT '',
			started_at TEXT NOT NULL DEFAULT '',
			updated_at TEXT NOT NULL DEFAULT '',
			finished_at TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE TABLE IF NOT EXISTS wl_verify_items (
			task_id TEXT NOT NULL,
			item_key TEXT NOT NULL,
			site TEXT NOT NULL,
			kind TEXT NOT NULL,
			raw_id TEXT NOT NULL,
			title TEXT NOT NULL DEFAULT '',
			status TEXT NOT NULL DEFAULT 'pending',
			result_remote_state TEXT NOT NULL DEFAULT '',
			error_message TEXT NOT NULL DEFAULT '',
			sort_order INTEGER NOT NULL DEFAULT 0,
			updated_at TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (task_id, item_key)
		);`,
		`CREATE INDEX IF NOT EXISTS idx_wl_verify_items_task_status ON wl_verify_items(task_id, status, sort_order);`,
	}
	for _, q := range stmts {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("watchlater: init schema: %w", err)
		}
	}
	return nil
}

const wlItemSelectCols = `
	item_key, site, kind, raw_id, alt_id,
	author_uid, author_name, author_unique_id,
	title, canonical_url, media_kind, cover_rel,
	bookmarked_at, pub_ts,
	inbox_state, cache_state, remote_state,
	resume_sec, resume_part, resume_page,
	pinned, note, size_bytes, duration_sec,
	missing_strikes, library_ref_key, last_error,
	discovered_at, updated_at
`

func scanWatchLaterItem(scanner interface{ Scan(dest ...any) error }) (WatchLaterItemDTO, error) {
	var (
		it     WatchLaterItemDTO
		pinned int
	)
	err := scanner.Scan(
		&it.ItemKey, &it.Site, &it.Kind, &it.RawID, &it.AltID,
		&it.AuthorUID, &it.AuthorName, &it.AuthorUniqueID,
		&it.Title, &it.CanonicalURL, &it.MediaKind, &it.CoverRel,
		&it.BookmarkedAt, &it.PubTs,
		&it.InboxState, &it.CacheState, &it.RemoteState,
		&it.ResumeSec, &it.ResumePart, &it.ResumePage,
		&pinned, &it.Note, &it.SizeBytes, &it.DurationSec,
		&it.MissingStrikes, &it.LibraryRefKey, &it.LastError,
		&it.DiscoveredAt, &it.UpdatedAt,
	)
	if err != nil {
		return WatchLaterItemDTO{}, err
	}
	it.Pinned = pinned != 0
	it.RescuedOffline = IsWatchLaterRescuedOffline(it.CacheState, it.RemoteState)
	return it, nil
}

func sanitizeWatchLaterCanonicalURL(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	allowed := false
	for _, h := range accountBrowserHosts {
		if host == h || strings.HasSuffix(host, "."+h) {
			allowed = true
			break
		}
	}
	if !allowed {
		return ""
	}
	u.Scheme = "https"
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func sanitizeWatchLaterCoverRel(rel string) string {
	rel = strings.TrimSpace(filepath.ToSlash(rel))
	if rel == "" || strings.Contains(rel, "://") || strings.ContainsAny(rel, "\\:\x00?") || filepath.IsAbs(rel) {
		return ""
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return ""
		}
	}
	return rel
}

func sanitizeWatchLaterNote(note string) string {
	note = strings.TrimSpace(note)
	if utf8.RuneCountInString(note) <= maxWatchLaterNoteRunes {
		return note
	}
	runes := []rune(note)
	return string(runes[:maxWatchLaterNoteRunes])
}

func sanitizeWatchLaterError(raw string) string {
	s := site.SanitizeTombstoneReason(raw)
	if s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) > maxWatchLaterErrorRunes {
		runes := []rune(s)
		s = string(runes[:maxWatchLaterErrorRunes])
	}
	return s
}

func normalizeWatchLaterItemForWrite(in WatchLaterItemDTO, nowStr string) (WatchLaterItemDTO, error) {
	in.Site = strings.ToLower(strings.TrimSpace(in.Site))
	in.Kind = strings.ToLower(strings.TrimSpace(in.Kind))
	if in.Site == string(site.Douyin) && in.Kind == "note" {
		in.Kind = "dynamic"
	}
	in.RawID = library.NormalizeRawID(in.Kind, strings.TrimSpace(in.RawID))
	if in.Site == string(site.Weibo) && in.Kind == "video" {
		in.RawID = strings.ReplaceAll(in.RawID, ":", "_")
	}
	if in.ItemKey == "" {
		in.ItemKey = library.CanonicalItemKey(in.Site, in.Kind, in.RawID)
	}
	if canon, ok := library.ValidateCanonicalItemKey(in.ItemKey); ok {
		in.ItemKey = canon
	} else {
		return WatchLaterItemDTO{}, fmt.Errorf("watchlater: invalid item key %q", in.ItemKey)
	}
	in.AltID = strings.TrimSpace(in.AltID)
	_, normUID := library.NormalizeAuthorUID(in.Site, in.AuthorUID, 0)
	in.AuthorUID = normUID
	in.AuthorName = strings.TrimSpace(in.AuthorName)
	in.AuthorUniqueID = strings.TrimSpace(in.AuthorUniqueID)
	in.Title = strings.TrimSpace(in.Title)
	in.CanonicalURL = sanitizeWatchLaterCanonicalURL(in.CanonicalURL)
	in.MediaKind = strings.ToLower(strings.TrimSpace(in.MediaKind))
	in.CoverRel = sanitizeWatchLaterCoverRel(in.CoverRel)
	if in.InboxState == "" {
		in.InboxState = WatchLaterInboxUnread
	}
	if in.CacheState == "" {
		in.CacheState = WatchLaterCacheQueued
	}
	if in.RemoteState == "" {
		in.RemoteState = WatchLaterRemoteActive
	}
	if in.ResumeSec < 0 {
		in.ResumeSec = 0
	}
	if in.ResumePart < 0 {
		in.ResumePart = 0
	}
	if in.ResumePage < 0 {
		in.ResumePage = 0
	}
	if in.SizeBytes < 0 {
		in.SizeBytes = 0
	}
	if in.DurationSec < 0 {
		in.DurationSec = 0
	}
	if in.MissingStrikes < 0 {
		in.MissingStrikes = 0
	}
	in.Note = sanitizeWatchLaterNote(in.Note)
	in.LastError = sanitizeWatchLaterError(in.LastError)
	if in.DiscoveredAt == "" {
		in.DiscoveredAt = nowStr
	}
	in.UpdatedAt = nowStr
	in.RescuedOffline = IsWatchLaterRescuedOffline(in.CacheState, in.RemoteState)
	return in, nil
}

func (s *watchLaterStore) GetItem(itemKey string) (WatchLaterItemDTO, bool, error) {
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" {
		return WatchLaterItemDTO{}, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	row := s.db.QueryRow(`SELECT `+wlItemSelectCols+` FROM wl_items WHERE item_key = ?`, itemKey)
	it, err := scanWatchLaterItem(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return WatchLaterItemDTO{}, false, nil
		}
		return WatchLaterItemDTO{}, false, err
	}
	return it, true, nil
}

// FindItemBySiteAndID looks up a Watch-Later item by item_key, raw_id, or alt_id (e.g. Bilibili aid).
func (s *watchLaterStore) FindItemBySiteAndID(siteID, rawID, altID string) (WatchLaterItemDTO, bool, error) {
	siteID = strings.ToLower(strings.TrimSpace(siteID))
	rawID = strings.TrimSpace(rawID)
	altID = strings.TrimSpace(altID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if rawID != "" {
		row := s.db.QueryRow(`SELECT `+wlItemSelectCols+` FROM wl_items WHERE site = ? AND raw_id = ? LIMIT 1`, siteID, rawID)
		if it, err := scanWatchLaterItem(row); err == nil {
			return it, true, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return WatchLaterItemDTO{}, false, err
		}
	}
	if altID != "" {
		row := s.db.QueryRow(`SELECT `+wlItemSelectCols+` FROM wl_items WHERE site = ? AND alt_id = ? LIMIT 1`, siteID, altID)
		if it, err := scanWatchLaterItem(row); err == nil {
			return it, true, nil
		} else if !errors.Is(err, sql.ErrNoRows) {
			return WatchLaterItemDTO{}, false, err
		}
	}
	return WatchLaterItemDTO{}, false, nil
}

// UpsertDiscovered inserts a newly discovered item or refreshes an existing active
// item's remote metadata without clobbering user inbox_state, resume progress, note,
// pin, or local cache state. Returns (item, isNew, err).
func (s *watchLaterStore) UpsertDiscovered(in WatchLaterItemDTO) (WatchLaterItemDTO, bool, error) {
	nowStr := s.nowRFC3339()
	norm, err := normalizeWatchLaterItemForWrite(in, nowStr)
	if err != nil {
		return WatchLaterItemDTO{}, false, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	existing, exists, err := s.getItemLocked(norm.ItemKey)
	if err != nil {
		return WatchLaterItemDTO{}, false, err
	}
	if !exists {
		pinnedInt := 0
		if norm.Pinned {
			pinnedInt = 1
		}
		_, err := s.db.Exec(`
			INSERT INTO wl_items (
				item_key, site, kind, raw_id, alt_id,
				author_uid, author_name, author_unique_id,
				title, canonical_url, media_kind, cover_rel,
				bookmarked_at, pub_ts,
				inbox_state, cache_state, remote_state,
				resume_sec, resume_part, resume_page,
				pinned, note, size_bytes, duration_sec,
				missing_strikes, library_ref_key, last_error,
				discovered_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			norm.ItemKey, norm.Site, norm.Kind, norm.RawID, norm.AltID,
			norm.AuthorUID, norm.AuthorName, norm.AuthorUniqueID,
			norm.Title, norm.CanonicalURL, norm.MediaKind, norm.CoverRel,
			norm.BookmarkedAt, norm.PubTs,
			norm.InboxState, norm.CacheState, norm.RemoteState,
			norm.ResumeSec, norm.ResumePart, norm.ResumePage,
			pinnedInt, norm.Note, norm.SizeBytes, norm.DurationSec,
			norm.MissingStrikes, norm.LibraryRefKey, norm.LastError,
			norm.DiscoveredAt, norm.UpdatedAt,
		)
		if err != nil {
			return WatchLaterItemDTO{}, false, err
		}
		return norm, true, nil
	}

	// Merge fresh remote metadata while preserving local inbox/resume/note/pin/cache fields.
	merged := existing
	if norm.AltID != "" && merged.AltID == "" {
		merged.AltID = norm.AltID
	}
	if norm.AuthorUID != "" && merged.AuthorUID == "" {
		merged.AuthorUID = norm.AuthorUID
	}
	if norm.AuthorName != "" && (merged.AuthorName == "" || library.IsPlaceholderAuthorName(merged.Site, merged.AuthorUID, 0, merged.AuthorName)) {
		merged.AuthorName = norm.AuthorName
	}
	if norm.AuthorUniqueID != "" && merged.AuthorUniqueID == "" {
		merged.AuthorUniqueID = norm.AuthorUniqueID
	}
	if norm.Title != "" && (merged.Title == "" || merged.Title == "已失效视频" || merged.Title == "已失效") {
		merged.Title = norm.Title
	}
	if norm.CanonicalURL != "" && merged.CanonicalURL == "" {
		merged.CanonicalURL = norm.CanonicalURL
	}
	if norm.MediaKind != "" && merged.MediaKind == "" {
		merged.MediaKind = norm.MediaKind
	}
	if norm.CoverRel != "" && merged.CoverRel == "" {
		merged.CoverRel = norm.CoverRel
	}
	if norm.BookmarkedAt > 0 && (merged.BookmarkedAt == 0 || norm.BookmarkedAt > merged.BookmarkedAt) {
		merged.BookmarkedAt = norm.BookmarkedAt
	}
	if norm.PubTs > 0 && merged.PubTs == 0 {
		merged.PubTs = norm.PubTs
	}
	if norm.DurationSec > 0 && merged.DurationSec == 0 {
		merged.DurationSec = norm.DurationSec
	}
	if norm.RemoteState == WatchLaterRemoteActive {
		if merged.InboxState == WatchLaterInboxDismissed && merged.RemoteState == WatchLaterRemoteLocalOnly {
			// A previously deleted local_only entry is now bookmarked remotely (and not in wl_dismissed):
			// restore it as an active unread item instead of leaving it invisibly dismissed.
			merged.InboxState = WatchLaterInboxUnread
			merged.RemoteState = WatchLaterRemoteActive
			merged.MissingStrikes = 0
			merged.LastError = ""
			if norm.CacheState == WatchLaterCacheLibraryRef && norm.LibraryRefKey != "" {
				merged.CacheState = WatchLaterCacheLibraryRef
				merged.LibraryRefKey = norm.LibraryRefKey
				merged.SizeBytes = 0
			} else if merged.CacheState != WatchLaterCacheCached && merged.CacheState != WatchLaterCachePartial {
				merged.CacheState = WatchLaterCacheQueued
				merged.LibraryRefKey = ""
			}
		} else if merged.RemoteState != WatchLaterRemoteLocalOnly {
			merged.RemoteState = WatchLaterRemoteActive
			merged.MissingStrikes = 0
		}
	}
	if norm.CacheState == WatchLaterCacheLibraryRef && norm.LibraryRefKey != "" &&
		merged.CacheState != WatchLaterCacheCached && merged.CacheState != WatchLaterCachePartial {
		merged.CacheState = WatchLaterCacheLibraryRef
		merged.LibraryRefKey = norm.LibraryRefKey
		merged.SizeBytes = 0
		merged.LastError = ""
	}
	merged.UpdatedAt = nowStr
	merged.RescuedOffline = IsWatchLaterRescuedOffline(merged.CacheState, merged.RemoteState)

	if err := s.updateItemLocked(merged); err != nil {
		return WatchLaterItemDTO{}, false, err
	}
	return merged, false, nil
}

func (s *watchLaterStore) getItemLocked(itemKey string) (WatchLaterItemDTO, bool, error) {
	row := s.db.QueryRow(`SELECT `+wlItemSelectCols+` FROM wl_items WHERE item_key = ?`, itemKey)
	it, err := scanWatchLaterItem(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return WatchLaterItemDTO{}, false, nil
		}
		return WatchLaterItemDTO{}, false, err
	}
	return it, true, nil
}

func (s *watchLaterStore) updateItemLocked(it WatchLaterItemDTO) error {
	pinnedInt := 0
	if it.Pinned {
		pinnedInt = 1
	}
	_, err := s.db.Exec(`
		UPDATE wl_items SET
			alt_id = ?, author_uid = ?, author_name = ?, author_unique_id = ?,
			title = ?, canonical_url = ?, media_kind = ?, cover_rel = ?,
			bookmarked_at = ?, pub_ts = ?,
			inbox_state = ?, cache_state = ?, remote_state = ?,
			resume_sec = ?, resume_part = ?, resume_page = ?,
			pinned = ?, note = ?, size_bytes = ?, duration_sec = ?,
			missing_strikes = ?, library_ref_key = ?, last_error = ?,
			updated_at = ?
		WHERE item_key = ?
	`,
		it.AltID, it.AuthorUID, it.AuthorName, it.AuthorUniqueID,
		it.Title, it.CanonicalURL, it.MediaKind, it.CoverRel,
		it.BookmarkedAt, it.PubTs,
		it.InboxState, it.CacheState, it.RemoteState,
		it.ResumeSec, it.ResumePart, it.ResumePage,
		pinnedInt, it.Note, it.SizeBytes, it.DurationSec,
		it.MissingStrikes, it.LibraryRefKey, it.LastError,
		it.UpdatedAt, it.ItemKey,
	)
	return err
}

func (s *watchLaterStore) UpdateItem(itemKey string, mutate func(it *WatchLaterItemDTO) error) (WatchLaterItemDTO, bool, error) {
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" {
		return WatchLaterItemDTO{}, false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	it, ok, err := s.getItemLocked(itemKey)
	if err != nil || !ok {
		return WatchLaterItemDTO{}, ok, err
	}
	if err := mutate(&it); err != nil {
		return WatchLaterItemDTO{}, true, err
	}
	it.Note = sanitizeWatchLaterNote(it.Note)
	it.LastError = sanitizeWatchLaterError(it.LastError)
	it.CoverRel = sanitizeWatchLaterCoverRel(it.CoverRel)
	it.UpdatedAt = s.nowRFC3339()
	it.RescuedOffline = IsWatchLaterRescuedOffline(it.CacheState, it.RemoteState)
	if err := s.updateItemLocked(it); err != nil {
		return WatchLaterItemDTO{}, true, err
	}
	return it, true, nil
}

func (s *watchLaterStore) IsDismissed(itemKey, siteID, altID string) (bool, error) {
	itemKey = strings.TrimSpace(itemKey)
	siteID = strings.ToLower(strings.TrimSpace(siteID))
	altID = strings.TrimSpace(altID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	if itemKey != "" {
		var dummy int
		err := s.db.QueryRow(`SELECT 1 FROM wl_dismissed WHERE item_key = ? LIMIT 1`, itemKey).Scan(&dummy)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	if siteID != "" && altID != "" {
		var dummy int
		err := s.db.QueryRow(`SELECT 1 FROM wl_dismissed WHERE site = ? AND alt_id = ? LIMIT 1`, siteID, altID).Scan(&dummy)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	return false, nil
}

func (s *watchLaterStore) AddDismissed(itemKey, siteID, rawID, altID, reason string) error {
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" {
		return nil
	}
	if reason == "" {
		reason = WatchLaterInboxDismissed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`
		INSERT INTO wl_dismissed (item_key, site, raw_id, alt_id, reason, dismissed_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(item_key) DO UPDATE SET
			alt_id = CASE WHEN excluded.alt_id != '' THEN excluded.alt_id ELSE wl_dismissed.alt_id END,
			reason = excluded.reason,
			dismissed_at = excluded.dismissed_at
	`, itemKey, strings.ToLower(strings.TrimSpace(siteID)), strings.TrimSpace(rawID), strings.TrimSpace(altID), reason, s.nowRFC3339())
	return err
}

func (s *watchLaterStore) RemoveDismissed(itemKey string) error {
	itemKey = strings.TrimSpace(itemKey)
	if itemKey == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM wl_dismissed WHERE item_key = ?`, itemKey)
	return err
}

// ListItems queries Watch-Later items matching filter with pagination and sorting.
func (s *watchLaterStore) ListItems(filter WatchLaterListFilter) (WatchLaterListResult, error) {
	where, args := buildWatchLaterFilterSQL(filter)
	orderSQL := buildWatchLaterOrderSQL(filter.Sort)

	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var total int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM wl_items WHERE `+where, args...).Scan(&total); err != nil {
		return WatchLaterListResult{}, err
	}
	if total == 0 || offset >= total {
		return WatchLaterListResult{Items: []WatchLaterItemDTO{}, Total: total, HasMore: false}, nil
	}

	qArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.db.Query(`SELECT `+wlItemSelectCols+` FROM wl_items WHERE `+where+` ORDER BY `+orderSQL+` LIMIT ? OFFSET ?`, qArgs...)
	if err != nil {
		return WatchLaterListResult{}, err
	}
	defer rows.Close()

	items := make([]WatchLaterItemDTO, 0, min(limit, total-offset))
	for rows.Next() {
		it, sErr := scanWatchLaterItem(rows)
		if sErr != nil {
			return WatchLaterListResult{}, sErr
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return WatchLaterListResult{}, err
	}
	return WatchLaterListResult{
		Items:   items,
		Total:   total,
		HasMore: offset+len(items) < total,
	}, nil
}

func buildWatchLaterFilterSQL(f WatchLaterListFilter) (string, []any) {
	clauses := make([]string, 0, 8)
	args := make([]any, 0, 8)

	group := strings.ToLower(strings.TrimSpace(f.Group))
	switch group {
	case "", WatchLaterGroupAll, WatchLaterGroupTodo:
		// Include any legacy inbox_state='done' rows in "待整理" so previously
		// marked items never become hidden or unreachable.
		clauses = append(clauses, `inbox_state NOT IN ('dismissed', 'promoted')`)
	case WatchLaterGroupUnread:
		clauses = append(clauses, `inbox_state = 'unread'`)
	case WatchLaterGroupInProgress:
		clauses = append(clauses, `inbox_state = 'in_progress'`)
	case WatchLaterGroupPromoted:
		clauses = append(clauses, `inbox_state = 'promoted'`)
	case WatchLaterGroupDismissed:
		clauses = append(clauses, `inbox_state = 'dismissed'`)
	case WatchLaterGroupRescued:
		clauses = append(clauses, `inbox_state NOT IN ('dismissed', 'promoted') AND cache_state IN ('cached', 'partial') AND remote_state IN ('upstream_deleted', 'upstream_private_or_unavailable')`)
	case WatchLaterGroupRemoved:
		clauses = append(clauses, `inbox_state NOT IN ('dismissed', 'promoted') AND remote_state = 'removed_from_account'`)
	case WatchLaterGroupUnconfirmed:
		clauses = append(clauses, `inbox_state NOT IN ('dismissed', 'promoted') AND remote_state = 'missing_unconfirmed'`)
	case WatchLaterGroupCaching:
		clauses = append(clauses, `inbox_state NOT IN ('dismissed', 'promoted') AND cache_state IN ('queued', 'downloading', 'failed', 'partial')`)
	default:
		clauses = append(clauses, `inbox_state NOT IN ('dismissed', 'promoted')`)
	}

	if siteStr := strings.ToLower(strings.TrimSpace(f.Site)); siteStr != "" && siteStr != "all" {
		clauses = append(clauses, `site = ?`)
		args = append(args, siteStr)
	}
	if mk := strings.ToLower(strings.TrimSpace(f.MediaKind)); mk != "" && mk != "all" {
		switch mk {
		case "video":
			clauses = append(clauses, `(media_kind = 'video' OR kind = 'video')`)
		case "image":
			clauses = append(clauses, `media_kind IN ('image', 'mixed')`)
		case "text":
			clauses = append(clauses, `media_kind IN ('text', 'article')`)
		default:
			clauses = append(clauses, `media_kind = ?`)
			args = append(args, mk)
		}
	}
	switch strings.ToLower(strings.TrimSpace(f.DurationBucket)) {
	case "short":
		clauses = append(clauses, `duration_sec > 0 AND duration_sec < 300`)
	case "medium":
		clauses = append(clauses, `duration_sec >= 300 AND duration_sec <= 1800`)
	case "long":
		clauses = append(clauses, `duration_sec > 1800`)
	}
	if au := strings.TrimSpace(f.AuthorUID); au != "" {
		clauses = append(clauses, `author_uid = ?`)
		args = append(args, au)
	}
	if kw := strings.TrimSpace(f.Keyword); kw != "" {
		like := "%" + kw + "%"
		clauses = append(clauses, `(title LIKE ? OR author_name LIKE ? OR note LIKE ? OR raw_id LIKE ?)`)
		args = append(args, like, like, like, like)
	}
	return strings.Join(clauses, " AND "), args
}

func buildWatchLaterOrderSQL(sortBy string) string {
	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case "bookmarked_asc":
		return `pinned DESC, bookmarked_at ASC, discovered_at ASC, item_key ASC`
	case "size_desc":
		return `size_bytes DESC, bookmarked_at DESC, item_key ASC`
	case "duration_asc":
		return `CASE WHEN duration_sec > 0 THEN 0 ELSE 1 END ASC, duration_sec ASC, bookmarked_at DESC, item_key ASC`
	case "duration_desc":
		return `duration_sec DESC, bookmarked_at DESC, item_key ASC`
	case "updated_desc":
		return `updated_at DESC, item_key ASC`
	default:
		return `pinned DESC, bookmarked_at DESC, discovered_at DESC, item_key ASC`
	}
}

// ListAuthors aggregates active Watch-Later items grouped by (site, author_uid).
func (s *watchLaterStore) ListAuthors(siteID string) ([]WatchLaterAuthorDTO, error) {
	siteID = strings.ToLower(strings.TrimSpace(siteID))
	var (
		where = `inbox_state NOT IN ('dismissed', 'promoted') AND author_uid != ''`
		args  []any
	)
	if siteID != "" && siteID != "all" {
		where += ` AND site = ?`
		args = append(args, siteID)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`
		SELECT
			site,
			author_uid,
			MAX(author_name),
			MAX(author_unique_id),
			COUNT(*),
			SUM(CASE WHEN cache_state IN ('cached', 'partial') THEN 1 ELSE 0 END),
			SUM(CASE WHEN cache_state IN ('cached', 'partial') AND remote_state IN ('upstream_deleted', 'upstream_private_or_unavailable') THEN 1 ELSE 0 END),
			COALESCE(SUM(CASE WHEN cache_state != 'library_ref' THEN size_bytes ELSE 0 END), 0),
			COALESCE(MAX(bookmarked_at), 0)
		FROM wl_items
		WHERE `+where+`
		GROUP BY site, author_uid
		ORDER BY COUNT(*) DESC, MAX(bookmarked_at) DESC, site ASC, author_uid ASC
	`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []WatchLaterAuthorDTO
	for rows.Next() {
		var a WatchLaterAuthorDTO
		if err := rows.Scan(
			&a.Site, &a.AuthorUID, &a.AuthorName, &a.AuthorUniqueID,
			&a.TotalCount, &a.CachedCount, &a.RescuedCount, &a.TotalBytes, &a.LatestBookmarkedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// CountByAuthor returns a fast (<1ms) indexed count of active Watch-Later items for (site, authorUID).
func (s *watchLaterStore) CountByAuthor(siteID, authorUID string) (WatchLaterAuthorCountDTO, error) {
	normSite, normUID := library.NormalizeAuthorUID(siteID, authorUID, 0)
	res := WatchLaterAuthorCountDTO{Site: normSite, AuthorUID: normUID}
	if normSite == "" || normUID == "" {
		return res, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	err := s.db.QueryRow(`
		SELECT
			COUNT(*),
			COALESCE(SUM(CASE WHEN cache_state IN ('cached', 'partial') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN cache_state IN ('cached', 'partial') AND remote_state IN ('upstream_deleted', 'upstream_private_or_unavailable') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN cache_state != 'library_ref' THEN size_bytes ELSE 0 END), 0)
		FROM wl_items
		WHERE site = ? AND author_uid = ? AND inbox_state NOT IN ('dismissed', 'promoted')
	`, normSite, normUID).Scan(&res.TotalCount, &res.CachedCount, &res.RescuedCount, &res.TotalBytes)
	return res, err
}

// ListPromotableKeysByAuthor returns cached/partial active Watch-Later item keys owned by (site, authorUID).
func (s *watchLaterStore) ListPromotableKeysByAuthor(siteID, authorUID string) ([]string, error) {
	normSite, normUID := library.NormalizeAuthorUID(siteID, authorUID, 0)
	if normSite == "" || normUID == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`
		SELECT item_key
		FROM wl_items
		WHERE site = ? AND author_uid = ?
		  AND inbox_state NOT IN ('dismissed', 'promoted')
		  AND cache_state IN ('cached', 'partial')
		ORDER BY bookmarked_at DESC, item_key ASC
	`, normSite, normUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// ListActiveRemoteItemsBySite returns all non-dismissed, non-promoted, non-local-only
// items for a site ordered newest-bookmarked first (used by full reconciliation).
func (s *watchLaterStore) ListActiveRemoteItemsBySite(siteID string) ([]WatchLaterItemDTO, error) {
	siteID = strings.ToLower(strings.TrimSpace(siteID))
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`
		SELECT `+wlItemSelectCols+`
		FROM wl_items
		WHERE site = ?
		  AND inbox_state NOT IN ('dismissed', 'promoted')
		  AND remote_state != 'local_only'
		ORDER BY bookmarked_at DESC, discovered_at DESC, item_key ASC
	`, siteID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WatchLaterItemDTO
	for rows.Next() {
		it, err := scanWatchLaterItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ListByLibraryRefKey returns Watch-Later items currently referencing libKey via library_ref.
func (s *watchLaterStore) ListByLibraryRefKey(libKey string) ([]WatchLaterItemDTO, error) {
	libKey = strings.TrimSpace(libKey)
	if libKey == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT `+wlItemSelectCols+` FROM wl_items WHERE library_ref_key = ? AND cache_state = 'library_ref'`, libKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WatchLaterItemDTO
	for rows.Next() {
		it, err := scanWatchLaterItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ListUnconfirmedForVerify lists non-dismissed, non-promoted items with remote_state='missing_unconfirmed'.
func (s *watchLaterStore) ListUnconfirmedForVerify(siteID string) ([]WatchLaterItemDTO, error) {
	siteID = strings.ToLower(strings.TrimSpace(siteID))
	where := `inbox_state NOT IN ('dismissed', 'promoted') AND remote_state = 'missing_unconfirmed'`
	var args []any
	if siteID != "" && siteID != "all" {
		where += ` AND site = ?`
		args = append(args, siteID)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT `+wlItemSelectCols+` FROM wl_items WHERE `+where+` ORDER BY bookmarked_at DESC, item_key ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WatchLaterItemDTO
	for rows.Next() {
		it, err := scanWatchLaterItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ListBatchCleanCandidates lists active items matching CleanWatchLaterBatch options.
func (s *watchLaterStore) ListBatchCleanCandidates(mode, siteID string) ([]WatchLaterItemDTO, error) {
	var where string
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case WatchLaterCleanModeRemovedFromAccount:
		where = `inbox_state NOT IN ('dismissed', 'promoted') AND remote_state = 'removed_from_account'`
	default:
		return nil, fmt.Errorf("watchlater: unsupported clean mode %q", mode)
	}
	var args []any
	siteID = strings.ToLower(strings.TrimSpace(siteID))
	if siteID != "" && siteID != "all" {
		where += ` AND site = ?`
		args = append(args, siteID)
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT `+wlItemSelectCols+` FROM wl_items WHERE `+where+` ORDER BY bookmarked_at ASC, item_key ASC`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WatchLaterItemDTO
	for rows.Next() {
		it, err := scanWatchLaterItem(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// ListCachingAndFailedItems returns all active (non-dismissed, non-promoted)
// Watch-Later items whose cache_state is queued, downloading, partial, or failed.
func (s *watchLaterStore) ListCachingAndFailedItems() ([]WatchLaterItemDTO, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`
		SELECT ` + wlItemSelectCols + `
		FROM wl_items
		WHERE inbox_state NOT IN ('dismissed', 'promoted')
		  AND cache_state IN ('queued', 'downloading', 'partial', 'failed')
		ORDER BY updated_at DESC, bookmarked_at DESC, item_key ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WatchLaterItemDTO
	for rows.Next() {
		it, sErr := scanWatchLaterItem(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// Stats returns aggregate Watch-Later counts and total Watch-Later-owned bytes.
func (s *watchLaterStore) Stats() (WatchLaterStatsDTO, error) {
	st := WatchLaterStatsDTO{
		BySite: make(map[string]int, 4),
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	err := s.db.QueryRow(`
		SELECT
			COUNT(*),
			COUNT(*),
			0,
			COALESCE(SUM(CASE WHEN cache_state IN ('cached', 'partial') AND remote_state IN ('upstream_deleted', 'upstream_private_or_unavailable') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN remote_state = 'removed_from_account' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN remote_state = 'missing_unconfirmed' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN cache_state IN ('queued', 'downloading') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN cache_state IN ('failed', 'partial') THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN cache_state = 'library_ref' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN cache_state != 'library_ref' THEN size_bytes ELSE 0 END), 0)
		FROM wl_items
		WHERE inbox_state NOT IN ('dismissed', 'promoted')
	`).Scan(
		&st.TotalActive,
		&st.TodoCount,
		&st.DoneCount,
		&st.RescuedOrphanCount,
		&st.RemovedFromAccountCount,
		&st.UnconfirmedCount,
		&st.CachingCount,
		&st.FailedCount,
		&st.LibraryRefCount,
		&st.TotalBytes,
	)
	if err != nil {
		return WatchLaterStatsDTO{}, err
	}

	rows, err := s.db.Query(`
		SELECT site, COUNT(*)
		FROM wl_items
		WHERE inbox_state NOT IN ('dismissed', 'promoted')
		GROUP BY site
	`)
	if err != nil {
		return WatchLaterStatsDTO{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var sid string
		var cnt int
		if err := rows.Scan(&sid, &cnt); err != nil {
			return WatchLaterStatsDTO{}, err
		}
		st.BySite[sid] = cnt
	}
	return st, rows.Err()
}

// DistinctAuthorRefs returns distinct (site, author_uid) pairs present in active wl_items
// so pruneAccountAvatars preserves Watch-Later creator avatars.
func (s *watchLaterStore) DistinctAuthorRefs() ([]library.AuthorRef, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`
		SELECT DISTINCT site, author_uid
		FROM wl_items
		WHERE inbox_state NOT IN ('dismissed', 'promoted') AND author_uid != ''
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []library.AuthorRef
	for rows.Next() {
		var r library.AuthorRef
		if err := rows.Scan(&r.Site, &r.UID); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetSyncState loads one site's wl_sync_state row.
func (s *watchLaterStore) GetSyncState(siteID string) (WatchLaterSyncSiteState, error) {
	siteID = strings.ToLower(strings.TrimSpace(siteID))
	st := WatchLaterSyncSiteState{Site: siteID, Status: WatchLaterSyncIdle}
	s.mu.RLock()
	defer s.mu.RUnlock()
	err := s.db.QueryRow(`
		SELECT last_incremental_at, last_full_sync_at, status, last_error,
		       last_seen_count, last_new_count, sudden_empty_count, updated_at
		FROM wl_sync_state WHERE site = ?
	`, siteID).Scan(
		&st.LastIncrementalAt, &st.LastFullSyncAt, &st.Status, &st.LastError,
		&st.LastSeenCount, &st.LastNewCount, &st.SuddenEmptyCount, &st.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return st, nil
	}
	return st, err
}

// SaveSyncState upserts one site's wl_sync_state row.
func (s *watchLaterStore) SaveSyncState(st WatchLaterSyncSiteState) error {
	st.Site = strings.ToLower(strings.TrimSpace(st.Site))
	if st.Status == "" {
		st.Status = WatchLaterSyncIdle
	}
	st.LastError = sanitizeWatchLaterError(st.LastError)
	st.UpdatedAt = s.nowRFC3339()
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`
		INSERT INTO wl_sync_state (
			site, last_incremental_at, last_full_sync_at, status, last_error,
			last_seen_count, last_new_count, sudden_empty_count, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(site) DO UPDATE SET
			last_incremental_at = excluded.last_incremental_at,
			last_full_sync_at = excluded.last_full_sync_at,
			status = excluded.status,
			last_error = excluded.last_error,
			last_seen_count = excluded.last_seen_count,
			last_new_count = excluded.last_new_count,
			sudden_empty_count = excluded.sudden_empty_count,
			updated_at = excluded.updated_at
	`,
		st.Site, st.LastIncrementalAt, st.LastFullSyncAt, st.Status, st.LastError,
		st.LastSeenCount, st.LastNewCount, st.SuddenEmptyCount, st.UpdatedAt,
	)
	return err
}

// Verification persistence helpers (wl_verify_tasks & wl_verify_items).

type wlVerifyItemRow struct {
	TaskID            string
	ItemKey           string
	Site              string
	Kind              string
	RawID             string
	Title             string
	Status            string
	ResultRemoteState string
	ErrorMessage      string
	SortOrder         int
	UpdatedAt         string
}

func (s *watchLaterStore) CreateVerifyTask(task WatchLaterVerifyStatusDTO, items []wlVerifyItemRow) error {
	nowStr := s.nowRFC3339()
	if task.StartedAt == "" {
		task.StartedAt = nowStr
	}
	task.UpdatedAt = nowStr
	task.PauseReason = sanitizeWatchLaterError(task.PauseReason)

	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()

	_, err = tx.Exec(`
		INSERT INTO wl_verify_tasks (
			task_id, site, state, total_count, checked_count,
			removed_count, deleted_count, unavailable_count,
			current_item_key, current_title, current_site,
			pause_reason, started_at, updated_at, finished_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`,
		task.TaskID, task.Site, task.State, task.Total, task.Checked,
		task.RemovedFromAccount, task.UpstreamDeleted, task.UpstreamUnavailable,
		task.CurrentItemKey, task.CurrentTitle, task.CurrentSite,
		task.PauseReason, task.StartedAt, task.UpdatedAt, task.FinishedAt,
	)
	if err != nil {
		return err
	}
	for i, it := range items {
		_, err = tx.Exec(`
			INSERT OR IGNORE INTO wl_verify_items (
				task_id, item_key, site, kind, raw_id, title,
				status, result_remote_state, error_message, sort_order, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			task.TaskID, it.ItemKey, it.Site, it.Kind, it.RawID, it.Title,
			WatchLaterVerifyItemPending, "", "", i, nowStr,
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *watchLaterStore) AppendVerifyItems(taskID string, items []wlVerifyItemRow) (int, error) {
	if len(items) == 0 {
		return 0, nil
	}
	nowStr := s.nowRFC3339()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var maxOrder int
	_ = tx.QueryRow(`SELECT COALESCE(MAX(sort_order), -1) FROM wl_verify_items WHERE task_id = ?`, taskID).Scan(&maxOrder)
	added := 0
	for _, it := range items {
		maxOrder++
		res, err := tx.Exec(`
			INSERT OR IGNORE INTO wl_verify_items (
				task_id, item_key, site, kind, raw_id, title,
				status, result_remote_state, error_message, sort_order, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			taskID, it.ItemKey, it.Site, it.Kind, it.RawID, it.Title,
			WatchLaterVerifyItemPending, "", "", maxOrder, nowStr,
		)
		if err != nil {
			return 0, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added++
		}
	}
	if added > 0 {
		if _, err := tx.Exec(`
			UPDATE wl_verify_tasks
			SET total_count = (SELECT COUNT(*) FROM wl_verify_items WHERE task_id = ?),
			    updated_at = ?
			WHERE task_id = ?
		`, taskID, nowStr, taskID); err != nil {
			return 0, err
		}
	}
	return added, tx.Commit()
}

func (s *watchLaterStore) LatestVerifyTask() (WatchLaterVerifyStatusDTO, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var st WatchLaterVerifyStatusDTO
	err := s.db.QueryRow(`
		SELECT task_id, site, state, total_count, checked_count,
		       removed_count, deleted_count, unavailable_count,
		       current_item_key, current_title, current_site,
		       pause_reason, started_at, updated_at, finished_at
		FROM wl_verify_tasks
		ORDER BY rowid DESC
		LIMIT 1
	`).Scan(
		&st.TaskID, &st.Site, &st.State, &st.Total, &st.Checked,
		&st.RemovedFromAccount, &st.UpstreamDeleted, &st.UpstreamUnavailable,
		&st.CurrentItemKey, &st.CurrentTitle, &st.CurrentSite,
		&st.PauseReason, &st.StartedAt, &st.UpdatedAt, &st.FinishedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return WatchLaterVerifyStatusDTO{State: WatchLaterVerifyIdle}, false, nil
		}
		return WatchLaterVerifyStatusDTO{}, false, err
	}
	st.Pending = max(0, st.Total-st.Checked)
	return st, true, nil
}

func (s *watchLaterStore) UpdateVerifyTask(st WatchLaterVerifyStatusDTO) error {
	st.UpdatedAt = s.nowRFC3339()
	st.PauseReason = sanitizeWatchLaterError(st.PauseReason)
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`
		UPDATE wl_verify_tasks SET
			state = ?, total_count = ?, checked_count = ?,
			removed_count = ?, deleted_count = ?, unavailable_count = ?,
			current_item_key = ?, current_title = ?, current_site = ?,
			pause_reason = ?, updated_at = ?, finished_at = ?
		WHERE task_id = ?
	`,
		st.State, st.Total, st.Checked,
		st.RemovedFromAccount, st.UpstreamDeleted, st.UpstreamUnavailable,
		st.CurrentItemKey, st.CurrentTitle, st.CurrentSite,
		st.PauseReason, st.UpdatedAt, st.FinishedAt, st.TaskID,
	)
	return err
}

func (s *watchLaterStore) NextPendingVerifyItem(taskID string) (wlVerifyItemRow, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var row wlVerifyItemRow
	err := s.db.QueryRow(`
		SELECT task_id, item_key, site, kind, raw_id, title,
		       status, result_remote_state, error_message, sort_order, updated_at
		FROM wl_verify_items
		WHERE task_id = ? AND status IN ('pending', 'checking')
		ORDER BY sort_order ASC
		LIMIT 1
	`, taskID).Scan(
		&row.TaskID, &row.ItemKey, &row.Site, &row.Kind, &row.RawID, &row.Title,
		&row.Status, &row.ResultRemoteState, &row.ErrorMessage, &row.SortOrder, &row.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return wlVerifyItemRow{}, false, nil
		}
		return wlVerifyItemRow{}, false, err
	}
	return row, true, nil
}

func (s *watchLaterStore) UpdateVerifyItem(taskID, itemKey, status, resultRemote, errMsg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`
		UPDATE wl_verify_items
		SET status = ?, result_remote_state = ?, error_message = ?, updated_at = ?
		WHERE task_id = ? AND item_key = ?
	`, status, resultRemote, sanitizeWatchLaterError(errMsg), s.nowRFC3339(), taskID, itemKey)
	return err
}

// PauseInterruptedVerifyTasksOnStartup transitions any leftover running verify tasks
// from a previous process session back to paused so users can inspect/resume cleanly.
func (s *watchLaterStore) PauseInterruptedVerifyTasksOnStartup() error {
	nowStr := s.nowRFC3339()
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.db.Exec(`
		UPDATE wl_verify_items
		SET status = 'pending', updated_at = ?
		WHERE status = 'checking'
	`, nowStr); err != nil {
		return err
	}
	_, err := s.db.Exec(`
		UPDATE wl_verify_tasks
		SET state = 'paused',
		    current_item_key = '',
		    current_title = '',
		    current_site = '',
		    pause_reason = '应用上次关闭时已暂停，可继续检查',
		    updated_at = ?
		WHERE state = 'running'
	`, nowStr)
	return err
}
