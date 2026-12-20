package subscription

import (
	"database/sql"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
)

// CacheExclusion records an uncached item_key that the user explicitly chose
// to exclude from automatic caching and periodic full-cache sweeps (updates.db,
// zero schema bump). Explicit manual caching removes the exclusion.
type CacheExclusion struct {
	ItemKey   string `json:"itemKey"`
	Site      string `json:"site"`
	Reason    string `json:"reason,omitempty"`
	CreatedAt string `json:"createdAt,omitempty"`
}

func normalizeCacheExclusionKey(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if canon, ok := library.ValidateCanonicalItemKey(trimmed); ok {
		return canon
	}
	parts := strings.SplitN(trimmed, ":", 3)
	if len(parts) == 2 {
		kind := strings.ToLower(strings.TrimSpace(parts[0]))
		id := strings.TrimSpace(parts[1])
		if (kind == "video" || kind == "dynamic" || kind == "live") && id != "" {
			if canon, ok := library.ValidateCanonicalItemKey("bilibili:" + kind + ":" + id); ok {
				return canon
			}
		}
	}
	return ""
}

func cacheExclusionLookupKeys(canonicalKey string) []string {
	if canonicalKey == "" {
		return nil
	}
	out := []string{canonicalKey}
	if strings.HasPrefix(canonicalKey, "douyin:video:") {
		out = append(out, "douyin:dynamic:"+strings.TrimPrefix(canonicalKey, "douyin:video:"))
	} else if strings.HasPrefix(canonicalKey, "douyin:dynamic:") {
		out = append(out, "douyin:video:"+strings.TrimPrefix(canonicalKey, "douyin:dynamic:"))
	}
	return out
}

func sanitizeCacheExclusionReason(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	cleaned := library.SanitizeMissingRecords([]library.MissingRecord{{
		Item:   "exclusion",
		Reason: trimmed,
	}})
	if len(cleaned) == 0 {
		return ""
	}
	return strings.TrimSpace(cleaned[0].Reason)
}

func deriveSiteFromExclusionKey(canonicalKey, rawSite string) string {
	if norm := normalizeSchedulerSite(rawSite); norm != "" {
		return norm
	}
	if idx := strings.IndexByte(canonicalKey, ':'); idx > 0 {
		if norm := normalizeSchedulerSite(canonicalKey[:idx]); norm != "" {
			return norm
		}
	}
	return ""
}

// AddCacheExclusion records itemKey in updates.db cache_exclusions so automatic
// caching and 7-day full-cache sweeps skip it until explicitly cached manually.
func (m *Manager) AddCacheExclusion(itemKey, siteName, reason string) error {
	canonKey := normalizeCacheExclusionKey(itemKey)
	if m == nil || canonKey == "" {
		return nil
	}
	normSite := deriveSiteFromExclusionKey(canonKey, siteName)
	cleanReason := sanitizeCacheExclusionReason(reason)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updatesDB == nil {
		return nil
	}
	now := m.nowFunc().UTC().Format(time.RFC3339)
	_, err := m.updatesDB.Exec(`
		INSERT INTO cache_exclusions (item_key, site, reason, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(item_key) DO UPDATE SET
			site = excluded.site,
			reason = excluded.reason,
			created_at = excluded.created_at
	`, canonKey, normSite, cleanReason, now)
	return err
}

// RemoveCacheExclusion removes itemKey (and any alternate Douyin video/dynamic
// alias for the same work ID) from updates.db cache_exclusions.
func (m *Manager) RemoveCacheExclusion(itemKey string) error {
	canonKey := normalizeCacheExclusionKey(itemKey)
	if m == nil || canonKey == "" {
		return nil
	}
	keys := cacheExclusionLookupKeys(canonKey)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updatesDB == nil {
		return nil
	}
	for _, k := range keys {
		if _, err := m.updatesDB.Exec(`DELETE FROM cache_exclusions WHERE item_key = ?`, k); err != nil {
			return err
		}
	}
	return nil
}

// IsCacheExcluded reports whether itemKey is present in updates.db cache_exclusions.
func (m *Manager) IsCacheExcluded(itemKey string) (bool, error) {
	canonKey := normalizeCacheExclusionKey(itemKey)
	if m == nil || canonKey == "" {
		return false, nil
	}
	keys := cacheExclusionLookupKeys(canonKey)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updatesDB == nil {
		return false, nil
	}
	for _, k := range keys {
		var found string
		err := m.updatesDB.QueryRow(`SELECT item_key FROM cache_exclusions WHERE item_key = ?1 UNION ALL SELECT target FROM text_targets WHERE target=?1`, k).Scan(&found)
		if err == nil {
			return true, nil
		}
		if err != sql.ErrNoRows {
			return false, err
		}
	}
	return false, nil
}

// ListCacheExcludedKeys checks itemKeys in a single query and returns a set
// keyed by each caller-supplied key that is currently excluded in cache_exclusions.
func (m *Manager) ListCacheExcludedKeys(itemKeys []string) (map[string]bool, error) {
	out := make(map[string]bool)
	if m == nil || len(itemKeys) == 0 {
		return out, nil
	}
	lookupToOriginals := make(map[string][]string, len(itemKeys)*2)
	args := make([]any, 0, len(itemKeys)*2)
	placeholders := make([]string, 0, len(itemKeys)*2)
	for _, raw := range itemKeys {
		canon := normalizeCacheExclusionKey(raw)
		if canon == "" {
			continue
		}
		for _, k := range cacheExclusionLookupKeys(canon) {
			if _, exists := lookupToOriginals[k]; !exists {
				args = append(args, k)
				placeholders = append(placeholders, "?")
			}
			lookupToOriginals[k] = append(lookupToOriginals[k], raw)
		}
	}
	if len(args) == 0 {
		return out, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.updatesDB == nil {
		return out, nil
	}
	const chunkSize = 200
	for start := 0; start < len(args); start += chunkSize {
		end := min(start+chunkSize, len(args))
		rows, err := m.updatesDB.Query(
			`SELECT item_key FROM (SELECT item_key FROM cache_exclusions UNION ALL SELECT target AS item_key FROM text_targets) WHERE item_key IN (`+strings.Join(placeholders[start:end], ",")+`)`,
			args[start:end]...,
		)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var k string
			if err := rows.Scan(&k); err != nil {
				_ = rows.Close()
				return out, err
			}
			for _, orig := range lookupToOriginals[k] {
				out[orig] = true
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return out, err
		}
		if err := rows.Close(); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (m *Manager) isUpdateItemCacheExcluded(siteName, dynID string) (bool, error) {
	cleanID := strings.TrimSpace(dynID)
	if m == nil || cleanID == "" {
		return false, nil
	}
	var keys []string
	switch normalizeSchedulerSite(siteName) {
	case string(site.Bilibili):
		keys = []string{
			library.CanonicalItemKey("bilibili", "dynamic", cleanID),
			library.CanonicalItemKey("bilibili", "video", cleanID),
		}
	case string(site.Douyin):
		keys = []string{
			library.CanonicalItemKey("douyin", "video", cleanID),
			library.CanonicalItemKey("douyin", "dynamic", cleanID),
		}
	case string(site.Weibo):
		keys = []string{
			library.CanonicalItemKey("weibo", "dynamic", cleanID),
			library.CanonicalItemKey("weibo", "video", cleanID),
		}
	case string(site.X):
		keys = []string{
			library.CanonicalItemKey("x", "dynamic", cleanID),
		}
	default:
		return false, nil
	}
	excluded, err := m.ListCacheExcludedKeys(keys)
	if err != nil {
		return false, err
	}
	return len(excluded) > 0, nil
}
